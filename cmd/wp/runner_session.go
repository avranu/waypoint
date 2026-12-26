package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

type sessionJob struct {
	Dir            string `json:"dir"`
	Prompt         string `json:"prompt"`
	Model          string `json:"model"`
	PermissionMode string `json:"permission_mode"`
	Effort         string `json:"effort"`
	// Task binds the new session to tasks (WP_TASK=KEY[,KEY…]): a task session (WP-34).
	Task string `json:"task"`
	// Name is the session's name (claude attach takes it).
	Name string `json:"name"`
	// Kickoff, instead of Prompt: the project's kickoff template; the
	// runner takes Task for the session and fills it with the answer
	// (WP-1037). Title is the task's, for {title}.
	Kickoff string `json:"kickoff"`
	Title   string `json:"title"`
	// T3Provider launches a T3 Code thread in Dir instead of `claude --bg` (WP-2694).
	T3Provider          string                       `json:"t3_provider,omitempty"`
	Takeover            bool                         `json:"takeover,omitempty"`
	DowngradeID         int64                        `json:"downgrade_id,omitempty"`
	TakeoverFromSession string                       `json:"takeover_from_session,omitempty"`
	TakeoverDirective   *core.HookDowngradeDirective `json:"takeover_directive,omitempty"`
}

type messageJob struct {
	CLIID string `json:"cli_id"`
	Body  string `json:"body"`
	// IfIdle: post only when Claude Code says the session is idle (a
	// keep-warm ping, WP-192).
	IfIdle bool `json:"if_idle"`
	// Compact: type /compact into its tmux pane instead (WP-192).
	Compact bool `json:"compact"`
	// Type: type Body into its tmux pane, as autopilot does, where it runs
	// in one; the inbox otherwise (WP-534). Claude Code adds a long note
	// about peers to what comes through the inbox.
	Type bool `json:"type"`
	// FromPerson: Body carries only a person's own words (request decisions,
	// or a message no automation sent), not automated news or a follow-up's
	// message (WP-1359, c8275).
	FromPerson bool `json:"from_person,omitempty"`
	// T3ThreadID delivers Body directly to a T3 Code thread via `t3 thread send` (WP-2361).
	T3ThreadID string `json:"t3_thread_id,omitempty"`
	// TmuxPane delivers Body into a standalone tmux pane ("%<digits>") for
	// non-Claude CLI sessions (WP-2361).
	TmuxPane string `json:"tmux_pane,omitempty"`
	// Cwd is the session's working directory for standalone tmux verification.
	Cwd string `json:"cwd,omitempty"`
	// CLI is the session's harness name ("claude", "antigravity", etc.; WP-2361).
	CLI string `json:"cli,omitempty"`
}

// bgIDRE finds the id `claude --bg` prints: "backgrounded · b50893f0".
var bgIDRE = lazyre.New(`backgrounded\W+(` + core.AttachIDShape + `)`)

// execSession runs `claude --bg` in an allowed directory. The new session's
// hooks see WAYPOINT_FOLLOWUP (this job) and link it in Waypoint.
func (p *runnerProc) execSession(ctx context.Context, run *jobRun, in sessionJob) outcome {
	dir, err := resolveDir(in.Dir, p.allowed)
	if err != nil {
		return failed("%v", err)
	}
	tasks := splitKeys(in.Task)
	kickoff := in.Kickoff != "" && strings.TrimSpace(in.Prompt) == ""
	if kickoff && len(tasks) != 1 {
		return failed("a kickoff needs one task")
	}
	if !kickoff && strings.TrimSpace(in.Prompt) == "" {
		return failed("no prompt")
	}
	if in.Takeover {
		// Stop the original session locally on this machine BEFORE starting the
		// replacement agent so live PreToolUse hooks and runner messages halt
		// immediately instead of waiting for the next 30s pulse (WP-2694).
		if strings.TrimSpace(in.TakeoverFromSession) != "" {
			if p.c != nil {
				dirv := in.TakeoverDirective
				if dirv == nil {
					dirv = &core.HookDowngradeDirective{
						DowngradeID: in.DowngradeID,
						Action:      "takeover",
						Reason:      "Session stopped for trusted-model takeover",
					}
				}
				p.c.saveDowngradeStop(strings.TrimSpace(in.TakeoverFromSession), dirv)
			}
			// Best-effort stop if the original session was a background Claude process.
			if bin, err := exec.LookPath(cliBinaries["claude"]); err == nil && len(strings.TrimSpace(in.TakeoverFromSession)) >= 8 {
				backgroundStart(bin, "stop", strings.TrimSpace(in.TakeoverFromSession)[:8])
			}
		}
		in.Prompt = enrichTakeoverPromptWithLocalGit(ctx, dir, in.Prompt)
	}
	if strings.TrimSpace(in.T3Provider) != "" {
		return p.execT3Session(ctx, run, dir, in)
	}
	if c := p.cliInfo("claude"); c == nil {
		return failed("Claude Code isn't installed on this runner")
	}
	// For Claude CLI takeovers, isolate the replacement session in its own git
	// worktree built from the deterministic zero-LLM snapshot so two Claude
	// sessions never write to the same working directory. Fail closed on error
	// and always clean up the temporary snapshot anchor branch (WP-2694).
	if in.Takeover {
		snap, serr := prepareTakeoverWorktreeSnapshot(ctx, dir, in.DowngradeID)
		if snap.snapshotBranch != "" && snap.projectRoot != "" {
			defer func() {
				_, _ = tidyGit(ctx, snap.projectRoot, "update-ref", "-d", "refs/heads/"+snap.snapshotBranch)
			}()
		}
		if serr != nil || snap.projectRoot == "" || snap.snapshotRef == "" {
			return failed("cannot isolate Claude takeover worktree for %s (snapshot unavailable: %v)", dir, serr)
		}
		wtParent := filepath.Dir(snap.projectRoot)
		wtDir := filepath.Join(wtParent, filepath.Base(snap.projectRoot)+"-"+snap.branchName)
		worktreeBase := cmpStr(snap.snapshotBranch, snap.snapshotRef)
		if out, werr := tidyGit(ctx, snap.projectRoot, "worktree", "add", "-b", snap.branchName, wtDir, worktreeBase); werr != nil {
			return failed("cannot create isolated Claude takeover worktree %s: %v (%s)", wtDir, werr, strings.TrimSpace(out))
		}
		dir = wtDir
		if fileExists(filepath.Join(wtDir, autopilotSetupFile)) {
			_ = runWorktreeSetup(ctx, run, wtDir, "", "claude")
		}
	}
	l := taskLaunch{bg: true, prompt: in.Prompt, model: in.Model, permissionMode: in.PermissionMode, effort: in.Effort, tasks: tasks, name: in.Name}
	run.launch.forDir(dir).fill(&l)
	ctx, cancel := context.WithTimeout(ctx, run.timeout)
	defer cancel()
	env := l.sessionEnv(bgSessionEnv(os.Environ()))
	if kickoff {
		kenv := slices.Clip(env)
		if run.token != "" {
			kenv = append(kenv, "WAYPOINT_SERVER="+p.c.server(), "WAYPOINT_TOKEN="+run.token)
		}
		l.prompt = startKickoff(ctx, dir, kenv, tasks[0], in.Title, in.Kickoff)
		if err := p.c.noteTypedStart(ctx, l.prompt); err != nil {
			switch {
			case p.c.err != nil:
				func() {
					p.logMu.Lock()
					defer p.logMu.Unlock()
					warnTypedStart(p.c.err, err)
				}()
			case p.c.out != nil:
				p.logf("couldn't tell Waypoint what this session starts with (%v); its first prompt will read as a person's, not as Waypoint's.", err)
			}
		}
	}
	args := l.claudeArgs()
	cmd := procCommand(ctx, cliBinaries["claude"], args...)
	cmd.Dir = dir
	cmd.Env = append(env, "WAYPOINT_FOLLOWUP="+strconv.FormatInt(run.id, 10))
	if strings.TrimSpace(l.prompt) != "" {
		cmd.Env = append(cmd.Env, startPromptSumEnv+"="+promptSum(l.prompt))
	}
	tail := &tailBuffer{}
	w := &teeWriter{a: run.out, b: tail}
	cmd.Stdout, cmd.Stderr, cmd.Stdin = w, w, nil
	o := finishDetachedProcess(ctx, run, cmd, "claude --bg")
	if o.State != "done" {
		if strings.Contains(tail.String(), "not trusted") {
			o.Error = "Claude Code doesn't trust " + dir + " yet: run claude there once and accept the prompt."
		}
		return o
	}
	result, _ := o.Result.(map[string]any)
	if result == nil {
		result = map[string]any{}
	}
	if m := bgIDRE.FindStringSubmatch(tail.String()); m != nil {
		result["attach_id"] = m[1]
	}
	o.Result = result
	return o
}

type takeoverGitSnapshot struct {
	projectRoot    string // main git repository root (never a temporary worktree)
	origBranch     string
	headSHA        string
	snapshotRef    string // headSHA if clean, or zero-LLM commit-tree snapshot SHA if dirty
	snapshotBranch string // temporary local branch ref anchoring snapshotRef while T3 creates the worktree
	branchName     string
	hasDirtyState  bool
}

// prepareTakeoverWorktreeSnapshot captures a 100% deterministic, zero-LLM git
// snapshot of dir (including all committed history AND uncommitted/untracked
// edits via a temporary GIT_INDEX_FILE, without mutating dir's working tree,
// index, or branch) and resolves the parent repository root so `t3 thread start
// --worktree <snapshotRef> --branch <branchName> <projectRoot> -` creates a
// properly bound T3 worktree starting from the downgraded session's exact state.
func prepareTakeoverWorktreeSnapshot(ctx context.Context, dir string, downgradeID int64) (takeoverGitSnapshot, error) {
	var snap takeoverGitSnapshot
	gctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	top, err := tidyGit(gctx, dir, "rev-parse", "--show-toplevel")
	if err != nil || strings.TrimSpace(top) == "" {
		return snap, nil // not a git repo
	}
	top = strings.TrimSpace(top)

	// Resolve main repo root from git-common-dir so we never register a
	// temporary worktree as a permanent top-level T3 project.
	snap.projectRoot = top
	if common, err := tidyGit(gctx, dir, "rev-parse", "--git-common-dir"); err == nil {
		c := strings.TrimSpace(common)
		if c != "" {
			if !filepath.IsAbs(c) {
				c = filepath.Join(dir, c)
			}
			c = filepath.Clean(c)
			if filepath.Base(c) == ".git" {
				snap.projectRoot = filepath.Dir(c)
			}
		}
	}

	headSHA, err := tidyGit(gctx, dir, "rev-parse", "HEAD")
	if err != nil || strings.TrimSpace(headSHA) == "" {
		return snap, nil
	}
	snap.headSHA = strings.TrimSpace(headSHA)
	snap.snapshotRef = snap.headSHA

	if br, err := tidyGit(gctx, dir, "rev-parse", "--abbrev-ref", "HEAD"); err == nil {
		snap.origBranch = strings.TrimSpace(br)
	}

	// Check whether dir has any modified/deleted tracked changes. Stage ONLY
	// tracked files (`git add -u`) so untracked files (including .env, keys, or
	// local credentials) are NEVER committed into git history (WP-2694).
	st, err := tidyGit(gctx, dir, "status", "--porcelain", "--untracked-files=no")
	if err == nil && strings.TrimSpace(st) != "" {
		tmpIdx, terr := os.CreateTemp("", "wp-takeover-idx-*")
		if terr == nil {
			idxPath := tmpIdx.Name()
			_ = tmpIdx.Close()
			_ = os.Remove(idxPath) // git read-tree creates a fresh index file
			defer func() { _ = os.Remove(idxPath) }()

			gitWithIdx := func(args ...string) (string, error) {
				cmd := exec.CommandContext(gctx, "git", args...) // #nosec G204 -- fixed "git" binary with internal snapshot arguments
				cmd.Dir = top
				cmd.Env = append(os.Environ(),
					"GIT_INDEX_FILE="+idxPath,
					"GIT_AUTHOR_NAME=Waypoint Model Watch",
					"GIT_AUTHOR_EMAIL=model-watch@waypoint.local",
					"GIT_COMMITTER_NAME=Waypoint Model Watch",
					"GIT_COMMITTER_EMAIL=model-watch@waypoint.local",
				)
				out, cerr := cmd.CombinedOutput()
				return string(out), cerr
			}
			if _, rerr := gitWithIdx("read-tree", snap.headSHA); rerr == nil {
				if _, aerr := gitWithIdx("add", "-u"); aerr == nil {
					if treeOut, werr := gitWithIdx("write-tree"); werr == nil {
						treeSHA := strings.TrimSpace(treeOut)
						msg := fmt.Sprintf("WIP: zero-LLM deterministic snapshot from downgraded session (base %s)", snap.headSHA[:min(12, len(snap.headSHA))])
						if commitOut, cerr := gitWithIdx("commit-tree", treeSHA, "-p", snap.headSHA, "-m", msg); cerr == nil {
							if csha := strings.TrimSpace(commitOut); csha != "" {
								snap.snapshotRef = csha
								snap.hasDirtyState = true
							}
						}
					}
				}
			}
		}
	}

	// Build a clean, collision-free takeover branch name.
	base := snap.origBranch
	if base == "" || base == "HEAD" {
		base = "work"
	}
	base = strings.NewReplacer("/", "-", " ", "-", ":", "-").Replace(base)
	base = truncRunes(base, 36)
	suffix := strconv.FormatInt(downgradeID, 10)
	if downgradeID <= 0 {
		suffix = strconv.FormatInt(time.Now().Unix(), 10)
	}
	snap.branchName = fmt.Sprintf("takeover-%s-%s", base, suffix)
	if _, berr := tidyGit(gctx, snap.projectRoot, "rev-parse", "--verify", "refs/heads/"+snap.branchName); berr == nil {
		snap.branchName = fmt.Sprintf("%s-%d", snap.branchName, time.Now().Unix())
	}
	// Anchor a dirty commit-tree snapshot onto a real local branch ref (never a
	// dangling unreferenced SHA) so git worktree / T3 can resolve it reliably.
	if snap.hasDirtyState && snap.snapshotRef != "" {
		anchor := fmt.Sprintf("wp-takeover-snap-%s-%d", suffix, time.Now().UnixNano()%1_000_000)
		if _, uerr := tidyGit(gctx, snap.projectRoot, "update-ref", "refs/heads/"+anchor, snap.snapshotRef); uerr == nil {
			snap.snapshotBranch = anchor
		}
	}
	return snap, nil
}

// execT3Session launches a T3 Code thread on the downgraded session's exact git
// state (commits + zero-LLM snapshot of any uncommitted edits) using a properly
// bound T3 worktree rooted at the main repository project (WP-2694).
func (p *runnerProc) execT3Session(ctx context.Context, run *jobRun, dir string, in sessionJob) outcome {
	say := func(format string, a ...any) { fmt.Fprintf(run.out, format+"\n", a...) }
	if _, err := lookPathT3(); err != nil {
		return failed("%v", errNoT3)
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = cmpStr(strings.TrimSpace(in.Task), "Takeover session")
	}

	snap, _ := prepareTakeoverWorktreeSnapshot(ctx, dir, in.DowngradeID)
	projectTarget := dir
	prompt := in.Prompt
	args := []string{
		"thread", "start",
		"--provider", strings.TrimSpace(in.T3Provider),
		"--model", strings.TrimSpace(in.Model),
		"--title", truncRunes(title, 100),
	}
	if snap.projectRoot != "" && snap.snapshotRef != "" {
		projectTarget = snap.projectRoot
		worktreeBase := cmpStr(snap.snapshotBranch, snap.snapshotRef)
		args = append(args, "--worktree", worktreeBase, "--branch", snap.branchName)
		if snap.hasDirtyState {
			prompt = strings.TrimSpace(prompt) + fmt.Sprintf(
				"\n\n## Zero-LLM Worktree Snapshot\nThis takeover worktree starts on branch `%s` from a deterministic snapshot commit `%s` capturing ALL commits and uncommitted edits from `%s` (original branch `%s`, base commit `%s`). Inspect `git show --stat` and `git diff %s` to verify every uncommitted edit before keeping or discarding it, and squash/amend the WIP snapshot commit before shipping.\n",
				snap.branchName, snap.snapshotRef[:min(12, len(snap.snapshotRef))], dir, snap.origBranch, snap.headSHA[:min(12, len(snap.headSHA))], snap.headSHA[:min(12, len(snap.headSHA))],
			)
		} else {
			prompt = strings.TrimSpace(prompt) + fmt.Sprintf(
				"\n\n## Zero-LLM Worktree Snapshot\nThis takeover worktree starts on branch `%s` at the exact commit `%s` from `%s` (original branch `%s`, clean working tree).\n",
				snap.branchName, snap.headSHA[:min(12, len(snap.headSHA))], dir, snap.origBranch,
			)
		}
	}
	args = append(args, "--json", projectTarget, "-")

	tEnv := t3Env()
	tctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	out, startErr := runT3(tctx, projectTarget, tEnv, []byte(prompt), args...)
	if startErr != nil && isT3MissingProjectError(startErr, out) {
		say("registering %s as a T3 project and retrying", projectTarget)
		if addOut, addErr := runT3(tctx, projectTarget, tEnv, nil, "project", "add", projectTarget); addErr != nil {
			return failed("couldn't register %s in T3: %v (%s)", projectTarget, addErr, strings.TrimSpace(addOut))
		}
		out, startErr = runT3(tctx, projectTarget, tEnv, []byte(prompt), args...)
	}
	if snap.snapshotBranch != "" && snap.projectRoot != "" {
		// Remove the temporary snapshot anchor branch once T3 has created the
		// takeover worktree & branch (or on failure) to avoid leaving stale refs.
		_, _ = tidyGit(tctx, snap.projectRoot, "update-ref", "-d", "refs/heads/"+snap.snapshotBranch)
	}
	if startErr != nil {
		return failed("couldn't start T3 takeover thread: %v", startErr)
	}
	threadID, wtPath, branch := parseT3ThreadStartFull(out)
	actualBranch := cmpStr(branch, snap.branchName)
	if wtPath == "" && snap.projectRoot != "" && actualBranch != "" {
		wtPath = t3WorktreeForBranch(ctx, snap.projectRoot, actualBranch)
	}
	if wtPath != "" && fileExists(filepath.Join(wtPath, autopilotSetupFile)) {
		if w := runWorktreeSetup(ctx, run, wtPath, "", cmpStr(in.T3Provider, "t3")); w != "" {
			say("worktree setup warning: %s", w)
		}
	}
	say("started T3 takeover thread %s (%s/%s) in %s (worktree=%s branch=%s)",
		cmpStr(threadID, "(unknown id)"), in.T3Provider, in.Model, projectTarget, cmpStr(wtPath, dir), actualBranch)
	res := map[string]any{
		"t3_thread_id": threadID,
		"dir":          dir,
		"project_root": projectTarget,
		"provider":     in.T3Provider,
		"model":        in.Model,
	}
	if wtPath != "" {
		res["worktree"] = wtPath
	}
	if actualBranch != "" {
		res["branch"] = actualBranch
	}
	if snap.snapshotRef != "" {
		res["snapshot_commit"] = snap.snapshotRef
	}
	if snap.headSHA != "" {
		res["base_commit"] = snap.headSHA
	}
	return outcome{State: "done", Result: res}
}

// enrichTakeoverPromptWithLocalGit appends deterministic local git state
// (branch, status, diff stat, recent commits) to a takeover prompt right before
// launching the replacement model—zero LLM involvement.
func enrichTakeoverPromptWithLocalGit(ctx context.Context, dir, prompt string) string {
	gctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var parts []string
	if br, err := tidyGit(gctx, dir, "rev-parse", "--abbrev-ref", "HEAD"); err == nil && strings.TrimSpace(br) != "" {
		parts = append(parts, "Branch: "+strings.TrimSpace(br))
	}
	if st, err := tidyGit(gctx, dir, "status", "--short"); err == nil && strings.TrimSpace(st) != "" {
		parts = append(parts, "Uncommitted status:\n"+truncRunes(strings.TrimSpace(st), 2000))
	} else if err == nil {
		parts = append(parts, "Uncommitted status: clean working tree")
	}
	if ds, err := tidyGit(gctx, dir, "diff", "--stat"); err == nil && strings.TrimSpace(ds) != "" {
		parts = append(parts, "Diff stat:\n"+truncRunes(strings.TrimSpace(ds), 1500))
	}
	if lg, err := tidyGit(gctx, dir, "log", "-n", "5", "--oneline"); err == nil && strings.TrimSpace(lg) != "" {
		parts = append(parts, "Recent commits:\n"+truncRunes(strings.TrimSpace(lg), 800))
	}
	if len(parts) == 0 {
		return prompt
	}
	return strings.TrimSpace(prompt) + "\n\n## Live Worktree Git State (deterministic)\n" + strings.Join(parts, "\n\n") + "\n"
}

// bgSessionEnv is the runner's environment for a new session: jobEnv's,
// which already leaves out what would tie it to a Claude Code session the
// runner was started from (WAYPOINT_SESSION, CLAUDECODE, CLAUDE_CODE_*).
func bgSessionEnv(base []string) []string {
	env := jobEnv(base, nil, false)
	for _, kv := range base {
		if k, _, _ := strings.Cut(kv, "="); strings.EqualFold(k, "WAYPOINT_CONFIG_DIR") {
			env = append(env, kv)
		}
	}
	return env
}

// ccSession is what Claude Code writes about a running session in
// ~/.claude/sessions/<pid>.json.
type ccSession struct {
	PID       int    `json:"pid"`
	SessionID string `json:"sessionId"`
	Socket    string `json:"messagingSocketPath"`
	Status    string `json:"status"`
	ProcStart string `json:"procStart"`
	Tmux      string `json:"tmux"` // "session:@window.%pane" when it runs in tmux
}

// claudeConfigDir is Claude Code's config directory.
func claudeConfigDir() string {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude")
}

// findCCSession finds the running Claude Code session with that id. A file
// without a live process (pid 0 included) is left over from one that ended.
func findCCSession(dir, id string) (*ccSession, error) {
	files, err := filepath.Glob(filepath.Join(dir, "sessions", "*.json"))
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		b, err := os.ReadFile(f) // #nosec G304 -- Claude Code's own session registry
		if err != nil {
			continue
		}
		var s ccSession
		if json.Unmarshal(b, &s) != nil || s.SessionID != id {
			continue
		}
		if s.PID <= 0 || !processAlive(s.PID) {
			continue
		}
		return &s, nil
	}
	return nil, errors.New("the session isn't running on this machine (it was closed, or it runs under another user)")
}

// peerKeyRE is a key file Claude Code leaves beside a session's pid file for
// the peers that may post to its inbox: <pid>.<64 hex>.key.
var peerKeyRE = lazyre.New(`^(\d+)\.[0-9a-f]{64}\.key$`)

// ccPeerKey is a key file's content.
type ccPeerKey struct {
	Token     string `json:"peerToken"`
	ProcStart string `json:"procStart"`
}

// findPeerToken reads the token a session takes from peers, from its key
// file in the session registry; "" when there is none. A key left by an
// earlier process with the same pid (another procStart) doesn't count.
func findPeerToken(dir string, s *ccSession) string {
	if s.PID <= 0 {
		return ""
	}
	pid := strconv.Itoa(s.PID)
	files, _ := filepath.Glob(filepath.Join(dir, "sessions", pid+".*.key"))
	token, newest := "", time.Time{}
	for _, f := range files {
		if m := peerKeyRE.FindStringSubmatch(filepath.Base(f)); m == nil || m[1] != pid {
			continue
		}
		fi, err := os.Stat(f)
		if err != nil || !fi.Mode().IsRegular() || fi.Size() > 64<<10 {
			continue
		}
		b, err := os.ReadFile(f) // #nosec G304 -- Claude Code's own session registry
		if err != nil {
			continue
		}
		var k ccPeerKey
		if json.Unmarshal(b, &k) != nil || strings.TrimSpace(k.Token) == "" {
			continue
		}
		if s.ProcStart != "" && k.ProcStart != "" && k.ProcStart != s.ProcStart {
			continue
		}
		if token == "" || fi.ModTime().After(newest) {
			token, newest = k.Token, fi.ModTime()
		}
	}
	return token
}

// inboxLines frames a message for a session's inbox: one JSON object per
// line, the auth line first when there is a token (required on Windows,
// optional elsewhere).
func inboxLines(token, body string) [][]byte {
	var lines [][]byte
	if token != "" {
		auth, _ := json.Marshal(struct {
			Type  string `json:"type"`
			Token string `json:"token"`
		}{"auth", token})
		lines = append(lines, append(auth, '\n'))
	}
	msg, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": body}})
	return append(lines, append(msg, '\n'))
}

// execMessage posts a prompt to a running session's inbox (a unix socket; a
// named pipe on Windows): an idle session starts a turn with it, a busy one
// reads it between tool calls.
// With if_idle a session that isn't idle is left alone; the job is done, and
// its result says nothing was posted.
func (p *runnerProc) execMessage(ctx context.Context, run *jobRun, in messageJob) outcome {
	if in.Compact {
		return p.execCompact(ctx, run, in)
	}
	if strings.TrimSpace(in.Body) == "" {
		return failed("no text")
	}
	// Do not deliver automated news to a session stopped by the quota guard:
	// UserPromptSubmit would refuse it after the runner already reported
	// delivered:true, losing the message (2902.2 / 2903.1). Failing the job
	// puts the batch back in the queue until a person resumes the session.
	if !in.FromPerson && !core.IsKeepWarmPing(in.Body) && in.CLIID != "" {
		if rule := p.c.guardStopped(in.CLIID); rule != "" {
			return failed("quota guard stopped this session (%s); holding automated message until a person resumes it", rule)
		}
		if dg := p.c.downgradeStopped(in.CLIID); dg != nil {
			return failed("model watch stopped this session due to downgrade (%s -> %s); holding automated message", dg.FromModel, dg.ToModel)
		}
	}
	cliName := strings.ToLower(strings.TrimSpace(in.CLI))
	isNonClaude := cliName != "" && cliName != "claude"
	if isNonClaude {
		// Neither T3 nor a bare tmux pane says whether its agent is idle, so
		// an idle-only post is held rather than queued as an extra turn or
		// typed into a busy pane.
		if in.IfIdle {
			return heldMessage(run, "a %s session can't be checked for idle: nothing posted", cliName)
		}
		switch {
		case strings.TrimSpace(in.T3ThreadID) != "":
			return p.execT3Message(ctx, run, in)
		case strings.TrimSpace(in.TmuxPane) != "":
			return p.execTmuxPaneMessage(ctx, run, in)
		default:
			return failed("the %s session has no T3 thread or tmux pane to deliver to", cliName)
		}
	}
	dir := claudeConfigDir()
	s, err := findCCSession(dir, in.CLIID)
	if err != nil {
		// Claude Code running inside T3 Code (Agent SDK) may have no local
		// ~/.claude/sessions/<pid>.json inbox socket; fall back to T3 push
		// delivery when the session recorded a T3 thread id (WP-2361).
		if strings.TrimSpace(in.T3ThreadID) != "" && !in.IfIdle {
			return p.execT3Message(ctx, run, in)
		}
		return failed("%v", err)
	}
	if in.IfIdle && !atPrompt(s.Status) {
		return heldMessage(run, "the session is %s, not idle: nothing posted", cmpStr(s.Status, "in an unknown state"))
	}
	if in.Type && s.Tmux != "" {
		return p.execTypeBody(ctx, run, in, s)
	}
	if s.Socket == "" {
		if strings.TrimSpace(in.T3ThreadID) != "" && !in.IfIdle {
			return p.execT3Message(ctx, run, in)
		}
		return failed("the session has no inbox socket (Claude Code too old, or messaging off)")
	}
	token := findPeerToken(dir, s)
	if token == "" && inboxNeedsAuth {
		return failed("the session published no peer key (%s), which its inbox needs here", filepath.Join(dir, "sessions", strconv.Itoa(s.PID)+".*.key"))
	}
	if !in.FromPerson {
		// Unrecorded, the session's hook would take it for a person typing
		// and lift a quota guard stop (3081.1): fail, and the batch is sent again.
		if err := p.c.noteRunnerMessage(in.CLIID, in.Body); err != nil {
			return failed("couldn't note the message as Waypoint's before sending it: %v", err)
		}
	}
	reply, err := postInbox(ctx, s.Socket, inboxLines(token, in.Body))
	if err != nil {
		if !in.FromPerson {
			p.c.unnoteRunnerMessage(in.CLIID, in.Body)
		}
		return failed("%v", err)
	}
	auth := ""
	if token != "" {
		auth = ", authenticated"
	}
	fmt.Fprintf(run.out, "posted %d bytes to session %s (%s%s)\n", len(in.Body), in.CLIID, cmpStr(s.Status, "status unknown"), auth)
	if reply != "" {
		fmt.Fprintf(run.out, "the session answered: %s\n", truncRunes(reply, 500))
	}
	return outcome{State: "done", Result: map[string]any{"delivered": true, "status": s.Status, "reply": truncRunes(reply, 500)}}
}

// heldMessage: a job done without posting anything, and why.
func heldMessage(run *jobRun, format string, a ...any) outcome {
	d := fmt.Sprintf(format, a...)
	fmt.Fprintf(run.out, "held: %s\n", d)
	return outcome{State: "done", Result: map[string]any{"delivered": false, "held": d}}
}

// execCompact types /compact into an idle session's tmux pane, as a person
// would (slash commands don't run through the inbox socket), when nothing is
// typed there; the checks are autopilot's (WP-ADR9).
func (p *runnerProc) execCompact(ctx context.Context, run *jobRun, in messageJob) outcome {
	s, err := findCCSession(claudeConfigDir(), in.CLIID)
	if err != nil {
		return heldMessage(run, "%v", err)
	}
	socket, pane, held := idlePane(ctx, run, s)
	if held != nil {
		return *held
	}
	if _, err := runTmux(ctx, socket, nil, "send-keys", "-t", pane, "-l", "/compact"); err != nil {
		return failed("%v", err)
	}
	if _, err := runTmux(ctx, socket, nil, "send-keys", "-t", pane, "Enter"); err != nil {
		return failed("%v", err)
	}
	fmt.Fprintf(run.out, "typed /compact into session %s (tmux pane %s)\n", in.CLIID, pane)
	return outcome{State: "done", Result: map[string]any{"delivered": true, "compact": true}}
}

// execTypeBody pastes Body into an idle session's tmux pane and sends it,
// when nothing is typed there (WP-534), the way autopilot gives a prompt.
func (p *runnerProc) execTypeBody(ctx context.Context, run *jobRun, in messageJob, s *ccSession) outcome {
	socket, pane, held := idlePane(ctx, run, s)
	if held != nil {
		return *held
	}
	if !in.FromPerson {
		if err := p.c.noteRunnerMessage(in.CLIID, in.Body); err != nil {
			return failed("couldn't note the message as Waypoint's before typing it: %v", err)
		}
	}
	undo := func() {
		if !in.FromPerson {
			p.c.unnoteRunnerMessage(in.CLIID, in.Body)
		}
	}
	buf := fmt.Sprintf("wp-message-%d", run.id)
	if _, err := runTmux(ctx, socket, []byte(in.Body), "load-buffer", "-b", buf, "-"); err != nil {
		undo()
		return failed("the text couldn't be loaded: %v", err)
	}
	if _, err := runTmux(ctx, socket, nil, "paste-buffer", "-p", "-d", "-b", buf, "-t", pane); err != nil {
		undo()
		return failed("the text couldn't be pasted: %v", err)
	}
	sleepCtx(ctx, 400*time.Millisecond)
	if _, err := runTmux(ctx, socket, nil, "send-keys", "-t", pane, "Enter"); err != nil {
		// Keep the Posted digest: the text is already pasted into the pane, so if
		// Enter is pressed later it must still be recognised as automation (2902.6).
		return failed("the text was pasted and not sent (press Enter there): %v", err)
	}
	fmt.Fprintf(run.out, "typed %d bytes into session %s (tmux pane %s)\n", len(in.Body), in.CLIID, pane)
	return outcome{State: "done", Result: map[string]any{"delivered": true, "via": "tmux", "status": s.Status, "typed": true}}
}

// execT3Message pushes Body directly into a T3 Code thread via
// `t3 thread send <threadId> -` (WP-2361). T3 starts a new turn if the thread
// is idle or queues it as the next turn without interrupting if busy.
func (p *runnerProc) execT3Message(ctx context.Context, run *jobRun, in messageJob) outcome {
	threadID := strings.TrimSpace(in.T3ThreadID)
	if !core.ValidT3ThreadID(threadID) {
		return failed("invalid T3 thread id %q", threadID)
	}
	if _, err := lookPathT3(); err != nil {
		return failed("%v", errNoT3)
	}
	noteKey := cmpStr(in.CLIID, "t3:"+threadID)
	if !in.FromPerson && noteKey != "" {
		if err := p.c.noteRunnerMessage(noteKey, in.Body); err != nil {
			return failed("couldn't note the message as Waypoint's before sending it: %v", err)
		}
	}
	tctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	out, err := runT3(tctx, "", t3Env(), []byte(in.Body), "thread", "send", threadID, "-")
	if err != nil {
		if !in.FromPerson && noteKey != "" {
			p.c.unnoteRunnerMessage(noteKey, in.Body)
		}
		return failed("%v", err)
	}
	fmt.Fprintf(run.out, "sent %d bytes to T3 thread %s\n", len(in.Body), threadID)
	if reply := strings.TrimSpace(out); reply != "" {
		fmt.Fprintf(run.out, "t3 answered: %s\n", truncRunes(reply, 500))
	}
	return outcome{State: "done", Result: map[string]any{"delivered": true, "via": "t3", "thread_id": threadID}}
}

// tmuxShellCommands are interactive shell / login process names into which
// execTmuxPaneMessage must never paste review text + Enter (WP-2361).
var tmuxShellCommands = map[string]bool{
	"sh": true, "bash": true, "zsh": true, "dash": true, "fish": true,
	"csh": true, "tcsh": true, "ksh": true, "ash": true, "nu": true,
	"nushell": true, "pwsh": true, "xonsh": true, "elvish": true, "ion": true,
	"osh": true, "ysh": true, "oil": true, "rc": true, "login": true,
	"su": true, "sudo": true,
}

// execTmuxPaneMessage pastes Body into a standalone tmux pane ("%<digits>")
// hosting a non-Claude CLI session (WP-2361). Refuses dead panes, copy mode,
// interactive shells, missing cwd, and panes whose working directory no longer
// matches the session's cwd.
func (p *runnerProc) execTmuxPaneMessage(ctx context.Context, run *jobRun, in messageJob) outcome {
	pane := strings.TrimSpace(in.TmuxPane)
	if !core.ValidTmuxPane(pane) {
		return failed("invalid tmux pane %q", pane)
	}
	if strings.TrimSpace(in.Cwd) == "" {
		return failed("standalone tmux message requires session cwd verification")
	}
	if o, ok := checkAgentPane(ctx, pane, in.Cwd); !ok {
		return o
	}
	if !in.FromPerson && in.CLIID != "" {
		if err := p.c.noteRunnerMessage(in.CLIID, in.Body); err != nil {
			return failed("couldn't note the message as Waypoint's before typing it: %v", err)
		}
	}
	undo := func() {
		if !in.FromPerson && in.CLIID != "" {
			p.c.unnoteRunnerMessage(in.CLIID, in.Body)
		}
	}
	buf := fmt.Sprintf("wp-message-%d", run.id)
	if _, err := runTmux(ctx, "", []byte(in.Body), "load-buffer", "-b", buf, "-"); err != nil {
		undo()
		return failed("the text couldn't be loaded: %v", err)
	}
	// The pane is checked again right before the paste: noting the message
	// went through the server, long enough for the agent to exit to a shell
	// or the pane to go to another program.
	if o, ok := checkAgentPane(ctx, pane, in.Cwd); !ok {
		_, _ = runTmux(ctx, "", nil, "delete-buffer", "-b", buf)
		undo()
		return o
	}
	if _, err := runTmux(ctx, "", nil, "paste-buffer", "-p", "-d", "-b", buf, "-t", pane); err != nil {
		undo()
		return failed("the text couldn't be pasted: %v", err)
	}
	sleepCtx(ctx, 400*time.Millisecond)
	if _, err := runTmux(ctx, "", nil, "send-keys", "-t", pane, "Enter"); err != nil {
		return failed("the text was pasted and not sent (press Enter there): %v", err)
	}
	fmt.Fprintf(run.out, "typed %d bytes into %s session %s (tmux pane %s)\n", len(in.Body), cmpStr(in.CLI, "CLI"), in.CLIID, pane)
	return outcome{State: "done", Result: map[string]any{"delivered": true, "via": "tmux", "typed": true, "pane": pane}}
}

// checkAgentPane reports whether a standalone tmux pane still hosts an agent
// CLI in cwd: alive, not in copy mode, not at a shell, in the session's
// directory. Not ok, the outcome says why.
func checkAgentPane(ctx context.Context, pane, cwd string) (outcome, bool) {
	meta, err := runTmux(ctx, "", nil, "display-message", "-p", "-t", pane, "#{pane_dead}\t#{pane_in_mode}\t#{pane_current_command}\t#{pane_current_path}")
	if err != nil {
		return failed("can't reach tmux pane %s: %v", pane, err), false
	}
	parts := strings.SplitN(strings.TrimRight(meta, "\r\n"), "\t", 4)
	if len(parts) < 4 {
		return failed("unexpected tmux pane metadata for %s: %q", pane, strings.TrimSpace(meta)), false
	}
	if parts[0] == "1" {
		return failed("tmux pane %s is dead", pane), false
	}
	if parts[1] == "1" {
		return failed("tmux pane %s is in copy/scroll mode", pane), false
	}
	cmdName := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(parts[2]), "-"))
	if cmdName == "" || tmuxShellCommands[cmdName] {
		return failed("tmux pane %s is running a shell (%q), not the agent CLI", pane, strings.TrimSpace(parts[2])), false
	}
	panePath := strings.TrimSpace(parts[3])
	if panePath == "" || realDir(panePath) != realDir(cwd) {
		return failed("tmux pane %s cwd %q does not match session cwd %q", pane, panePath, cwd), false
	}
	return outcome{}, true
}

// idlePane finds the tmux pane of session s, when s is idle with its input
// box on the screen and empty; held says why not.
func idlePane(ctx context.Context, run *jobRun, s *ccSession) (socket, pane string, held *outcome) {
	hold := func(format string, a ...any) (string, string, *outcome) {
		o := heldMessage(run, format, a...)
		return "", "", &o
	}
	if !atPrompt(s.Status) {
		return hold("the session is %s, not idle", cmpStr(s.Status, "in an unknown state"))
	}
	if s.Tmux == "" {
		return hold("it doesn't run inside tmux, so nothing can be typed into it")
	}
	pane = s.Tmux[strings.LastIndex(s.Tmux, ".")+1:]
	if !strings.HasPrefix(pane, "%") {
		return hold("Claude Code names no tmux pane for it (%q)", s.Tmux)
	}
	socket = tmuxSocketOf(s.PID)
	screen, err := runTmux(ctx, socket, nil, "capture-pane", "-p", "-e", "-t", pane)
	if err != nil {
		return hold("can't read its tmux pane: %v", err)
	}
	if draft, found := promptInput(screen); !found {
		return hold("its input box isn't on the screen (a dialog or a scrolled pane?)")
	} else if draft != "" {
		return hold("someone has typed into its input box (%q)", truncRunes(draft, 40))
	}
	return socket, pane, nil
}
