package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/codeindex"
	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

const (
	// maxPreTaskPhaseBudget is a generous outer ceiling for an entire pre-task
	// phase; individual blocks receive their own configured timeout (up to 600s)
	// so earlier slow non-blocking blocks never starve later blocking ones (2455.11).
	maxPreTaskPhaseBudget = 15 * time.Minute
	prepRefreshWaitMax    = 30 * time.Second
	prepRefreshPoll       = time.Second
)

var sha256HexRE = lazyre.New(`^[0-9a-f]{64}$`)

// inAgentShell reports whether the current process is running inside a coding
// agent shell or unattended session, ignoring WAYPOINT_AGENT=none / --agent none
// overrides so an agent can never self-approve custom pre-task trust (audit 2455.2).
func inAgentShell(c *cli) bool {
	if detectAgent(os.Getenv) != "" || os.Getenv("WAYPOINT_UNATTENDED") != "" || os.Getenv("WAYPOINT_SESSION") != "" {
		return true
	}
	return c != nil && c.agentHeader() != ""
}

// preTaskOutcome captures the results of running pre-task blocks in one phase.
type preTaskOutcome struct {
	Plan        *core.PipelinePreTaskPlan
	LocalRepo   string // normalized repo slug derived strictly from the local checkout's origin
	StackBase   string // verified remote ref like "origin/feat-base" when stack_base_detect matched
	Notes       []string
	Warnings    []string
	Blocked     bool
	BlockReason string
	HoldReason  string // "pre_task_blocked" (default) or "pre_task_error"
}

func (o preTaskOutcome) warningText() string {
	return strings.Join(o.Warnings, "; ")
}

func (o preTaskOutcome) holdReason() string {
	if o.HoldReason != "" {
		return o.HoldReason
	}
	return "pre_task_blocked"
}

// runPreTaskPreLaunch fetches the issue's pre-task plan and executes all enabled
// pre_launch blocks (git_sync, stack_base_detect, and any pre_launch custom
// commands) BEFORE worktree creation or Claude Code launch (WP-2075).
func (p *runnerProc) runPreTaskPreLaunch(ctx context.Context, root, projectKey, issueKey string, say func(string, ...any)) preTaskOutcome {
	var out preTaskOutcome
	if projectKey == "" || issueKey == "" || p.c == nil || p.c.server() == "" {
		return out
	}
	localRepo := core.PipelineNormalizeRepo(repoSlugFor(root))
	out.LocalRepo = localRepo

	q := url.Values{}
	if localRepo != "" {
		q.Set("repo", localRepo)
	}
	path := fmt.Sprintf("/api/v1/projects/%s/pipeline/pre-task/%s", url.PathEscape(projectKey), url.PathEscape(issueKey))
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var pl core.PipelinePreTaskPlan
	if err := p.c.do("GET", path, nil, &pl); err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.status == 404 {
			say("pre-task plan unavailable on server (404); continuing without pre-task steps")
			return out
		}
		// Fail closed on non-404 errors so a server outage cannot bypass
		// blocking pre-task gates; autopilot retries held starts with backoff (audit 2455.5).
		w := fmt.Sprintf("pre-task plan fetch failed: %v", err)
		say("%s", w)
		out.Warnings = append(out.Warnings, w)
		out.Blocked = true
		out.HoldReason = "pre_task_error"
		out.BlockReason = w
		return out
	}
	out.Plan = &pl
	for _, n := range pl.BaselineNotes {
		if n = strings.TrimSpace(n); n != "" {
			out.Notes = append(out.Notes, n)
		}
	}

	phaseOut := p.runPreTaskPhase(ctx, root, localRepo, &pl, "pre_launch", projectKey, issueKey, "", say)
	out.StackBase = phaseOut.StackBase
	out.Warnings = append(out.Warnings, phaseOut.Warnings...)
	out.Notes = append(out.Notes, phaseOut.Notes...)
	out.Blocked = phaseOut.Blocked
	out.BlockReason = phaseOut.BlockReason
	return out
}

// runPreTaskPostWorktree runs all enabled post_worktree pre-task blocks
// (context_metrics_refresh, prep_refresh, and custom commands including
// default-phase ones) inside worktree BEFORE Claude Code is launched
// (WP-2075, C2, H10, 2455.8).
func (p *runnerProc) runPreTaskPostWorktree(ctx context.Context, pl *core.PipelinePreTaskPlan, localRepo, worktree, projectKey, issueKey, stackBase string, say func(string, ...any)) preTaskOutcome {
	if pl == nil || worktree == "" {
		return preTaskOutcome{}
	}
	return p.runPreTaskPhase(ctx, worktree, localRepo, pl, "post_worktree", projectKey, issueKey, stackBase, say)
}

// hasBlockingPostWorktree reports whether pl contains any enabled blocking
// post_worktree step so callers fail closed if a worktree cannot be prepared
// (audit 2455.5).
func hasBlockingPostWorktree(pl *core.PipelinePreTaskPlan) bool {
	if pl == nil {
		return false
	}
	for _, blk := range pl.Blocks {
		if blk.Enabled && blk.Blocking && blk.EffectivePhase() == "post_worktree" {
			return true
		}
	}
	return false
}

// hasBlockingStackBase reports whether stack_base_detect is enabled and blocking.
func hasBlockingStackBase(pl *core.PipelinePreTaskPlan) bool {
	if pl == nil {
		return false
	}
	for _, blk := range pl.Blocks {
		if blk.Enabled && blk.Blocking && blk.ID == "stack_base_detect" {
			return true
		}
	}
	return false
}

// preflightPostWorktreeTrust checks blocking post_worktree custom commands
// before exiting an existing session on restart, catching knowable trust or
// authorization refusals without killing the running session (audit 2455.4).
func (p *runnerProc) preflightPostWorktreeTrust(pl *core.PipelinePreTaskPlan, localRepo, projectKey, issueKey string, say func(string, ...any)) (blocked bool, reason string) {
	if pl == nil {
		return false, ""
	}
	for _, blk := range pl.Blocks {
		if !blk.Enabled || !blk.Blocking || blk.EffectivePhase() != "post_worktree" || blk.Kind != "custom_command" {
			continue
		}
		if errMsg, trustStatus, digest := p.checkCustomCommandTrust(localRepo, blk); errMsg != "" {
			say("pre-task %s: %s", blk.ID, errMsg)
			p.recordPreTaskRun(projectKey, localRepo, issueKey, blk.ID, blk.EffectivePhase(), "fail", errMsg, digest, trustStatus, 0, say)
			return true, fmt.Sprintf("blocking pre-task step %q failed: %s", blk.ID, errMsg)
		}
	}
	return false, ""
}

func (p *runnerProc) runPreTaskPhase(ctx context.Context, dir, localRepo string, pl *core.PipelinePreTaskPlan, phase, projectKey, issueKey, stackBase string, say func(string, ...any)) preTaskOutcome {
	var out preTaskOutcome
	out.StackBase = stackBase
	phaseCtx, phaseCancel := context.WithTimeout(ctx, maxPreTaskPhaseBudget)
	defer phaseCancel()

	for _, blk := range pl.Blocks {
		if !blk.Enabled || blk.EffectivePhase() != phase {
			continue
		}
		bctx, bcancel := preTaskBlockCtx(phaseCtx, blk.TimeoutSec)
		start := time.Now()
		verdict := "pass"
		summary := ""
		trustStatus := ""
		cmdDigest := ""

		switch blk.Kind {
		case "git_sync":
			cmd := exec.CommandContext(bctx, "git", "-C", dir, "fetch", "origin", "--prune") // #nosec G204 -- fixed git subcommand
			cmd.Env = append(runnerGitEnv(os.Environ()), "GIT_TERMINAL_PROMPT=0")
			cmd.WaitDelay = 2 * time.Second
			if raw, err := cmd.CombinedOutput(); err != nil {
				verdict = blockFailVerdict(blk.Blocking)
				summary = fmt.Sprintf("git fetch failed: %s", excerpt(strings.TrimSpace(string(raw)+" "+err.Error()), 200))
				out.Warnings = append(out.Warnings, summary)
				say("pre-task %s: %s", blk.ID, summary)
			} else {
				summary = "fetched latest origin refs"
				say("pre-task %s: %s", blk.ID, summary)
			}

		case "stack_base_detect":
			if pl.RecommendedBase == "" {
				verdict = "skipped"
				summary = "no blocking, parent, or followed open PR to stack onto"
			} else if err := codeindex.CheckRef(pl.RecommendedBase); err != nil {
				verdict = blockFailVerdict(blk.Blocking)
				summary = fmt.Sprintf("recommended stack base %q rejected: %v", pl.RecommendedBase, err)
				out.Warnings = append(out.Warnings, summary)
				say("pre-task %s: %s", blk.ID, summary)
			} else {
				remoteRef := "origin/" + pl.RecommendedBase
				chk := exec.CommandContext(bctx, "git", "-C", dir, "rev-parse", "--verify", "--quiet", "refs/remotes/"+remoteRef) // #nosec G204 -- validated git ref
				chk.Env = runnerGitEnv(os.Environ())
				if err := chk.Run(); err != nil {
					verdict = blockFailVerdict(blk.Blocking)
					summary = fmt.Sprintf("recommended stack base %s not found on origin (%s); falling back to default branch", remoteRef, pl.StackReason)
					out.Warnings = append(out.Warnings, summary)
					say("pre-task %s: %s", blk.ID, summary)
				} else {
					out.StackBase = remoteRef
					summary = fmt.Sprintf("verified stack base %s (%s)", remoteRef, pl.StackReason)
					say("pre-task %s: %s", blk.ID, summary)
				}
			}

		case "prep_refresh":
			switch {
			case p.opts.NoPrep:
				verdict = "skipped"
				summary = "skipped: runner started with --no-prep"
			case !pl.PrepMissing && !pl.PrepStale:
				verdict = "skipped"
				summary = "task prep is fresh"
			default:
				if _, err := p.c.prepTask(bctx, dir, issueKey); err != nil {
					verdict = blockFailVerdict(blk.Blocking)
					summary = fmt.Sprintf("prep refresh failed: %v", err)
					out.Warnings = append(out.Warnings, summary)
					say("pre-task %s: %s", blk.ID, summary)
				} else {
					switch p.waitPrepReady(bctx, issueKey) {
					case "failed":
						verdict = blockFailVerdict(blk.Blocking)
						summary = fmt.Sprintf("prep refresh model failed (%s); existing notes kept if present", pl.PrepReason)
						out.Warnings = append(out.Warnings, summary)
					case "ready":
						summary = fmt.Sprintf("refreshed task prep (%s)", pl.PrepReason)
					default:
						summary = fmt.Sprintf("uploaded fresh prep bundle (%s); model finishing in background", pl.PrepReason)
					}
					say("pre-task %s: %s", blk.ID, summary)
				}
			}

		case "context_metrics_refresh":
			if ix, err := codeindex.Open(dir, ""); err == nil {
				_, uerr := ix.Update(bctx)
				_ = ix.Close()
				if uerr != nil {
					verdict = blockFailVerdict(blk.Blocking)
					summary = fmt.Sprintf("codeindex update failed: %v", uerr)
					out.Warnings = append(out.Warnings, summary)
					say("pre-task %s: %s", blk.ID, summary)
				} else {
					summary = "updated local code index"
				}
			} else {
				// Respect Blocking when codeindex cannot open (audit 2455.5).
				verdict = blockFailVerdict(blk.Blocking)
				summary = fmt.Sprintf("codeindex unavailable: %v", err)
				out.Warnings = append(out.Warnings, summary)
				say("pre-task %s: %s", blk.ID, summary)
			}

		case "custom_command":
			cmdDigest = blockCommandDigest(blk)
			verdict, summary, trustStatus = p.runPreTaskCustomCommand(bctx, dir, localRepo, pl, blk, out.StackBase, say)
			if verdict != "pass" && verdict != "skipped" {
				out.Warnings = append(out.Warnings, summary)
			}

		default:
			bcancel()
			continue
		}

		bcancel()
		auditRepo := localRepo
		if auditRepo == "" {
			auditRepo = pl.Repo
		}
		p.recordPreTaskRun(projectKey, auditRepo, issueKey, blk.ID, blk.EffectivePhase(), verdict, summary, cmdDigest, trustStatus, time.Since(start).Milliseconds(), say)
		if blk.Blocking && (verdict == "fail" || verdict == "error") {
			out.Blocked = true
			out.BlockReason = fmt.Sprintf("blocking pre-task step %q failed: %s", blk.ID, summary)
			say("pre-task blocked: %s", out.BlockReason)
			return out
		}
	}
	return out
}

// waitPrepReady waits briefly for a freshly uploaded prep bundle to finish
// running through the prep model so wp next sees the updated notes immediately
// (audit 2455.6).
func (p *runnerProc) waitPrepReady(ctx context.Context, issueKey string) string {
	if p.c == nil || p.c.server() == "" {
		return ""
	}
	wctx, cancel := context.WithTimeout(ctx, prepRefreshWaitMax)
	defer cancel()
	path := "/api/v1/issues/" + url.PathEscape(issueKey) + "/prep"
	for {
		var pv struct {
			State string `json:"state"`
		}
		if err := p.c.do("GET", path, nil, &pv); err == nil && pv.State != "" && pv.State != "pending" {
			return pv.State
		}
		select {
		case <-wctx.Done():
			return "pending"
		case <-time.After(prepRefreshPoll):
		}
	}
}

// prepareAutopilotWorktree creates (or reuses) <root>/.claude/worktrees/<name>
// BEFORE Claude Code is launched, starting from stackBase when provided (or the
// default branch otherwise) and copying .worktreeinclude files (WP-2075, H10).
// stacked is true ONLY when the worktree's HEAD actually sits on stackBase
// (audit 2455.7).
func (p *runnerProc) prepareAutopilotWorktree(ctx context.Context, root, name, stackBase string, say func(string, ...any)) (path string, created, stacked bool, warn string, err error) {
	target := filepath.Join(root, autopilotWorktrees, name)
	if dirExists(target) {
		if stackBase != "" {
			stacked = gitRefIsAncestor(ctx, target, stackBase)
			if !stacked {
				say("reused existing worktree %s (not rebased onto %s)", target, stackBase)
			}
		}
		return target, false, stacked, "", nil
	}
	repo, err := worktreeRepoAt(ctx, root)
	if err != nil {
		return "", false, false, "", err
	}
	made, err := makeWorktree(ctx, repo, name, "", stackBase, false, say)
	if err != nil {
		return "", false, false, "", err
	}
	if made.made == "" {
		if stackBase != "" {
			stacked = gitRefIsAncestor(ctx, made.path, stackBase)
		}
		return made.path, false, stacked, "", nil
	}
	say("prepared worktree %s (%s)", made.path, made.made)
	if n, cerr := copyWorktreeInclude(ctx, root, made.path); cerr != nil {
		warn = "copying .worktreeinclude files failed: " + cerr.Error()
		say("%s", warn)
	} else if n > 0 {
		say("copied %d ignored file(s) named in .worktreeinclude", n)
	}
	return made.path, true, stackBase != "", warn, nil
}

func gitRefIsAncestor(ctx context.Context, dir, ref string) bool {
	if ref == "" || codeindex.CheckRef(ref) != nil {
		return false
	}
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "merge-base", "--is-ancestor", ref, "HEAD") // #nosec G204 -- validated git ref
	cmd.Env = runnerGitEnv(os.Environ())
	return cmd.Run() == nil
}

// stackNoteForWorktree builds a stacking prompt note ONLY when the worktree was
// verified to sit on pl.RecommendedBase (audit 2455.7).
func stackNoteForWorktree(pl *core.PipelinePreTaskPlan, stacked bool) string {
	if !stacked || pl == nil || pl.RecommendedBase == "" {
		return ""
	}
	if pl.StackPRNumber > 0 {
		return fmt.Sprintf("Worktree is stacked on origin/%s (%s) — ship with --base %s.", pl.RecommendedBase, pl.StackReason, pl.RecommendedBase)
	}
	return fmt.Sprintf("Worktree is stacked on origin/%s — ship with --base %s.", pl.RecommendedBase, pl.RecommendedBase)
}

// checkCustomCommandTrust validates C2 trust for blk strictly against the
// locally hashed blk.Command and the local checkout's origin repository slug
// (never trusting server-supplied digest or repo — audit 2455.1).
func (p *runnerProc) checkCustomCommandTrust(localRepo string, blk core.PipelinePreTaskBlock) (refusalReason, trustStatus, digest string) {
	digest = blockCommandDigest(blk)
	if digest == "" {
		return fmt.Sprintf("custom pre-task %q has an empty command", blk.ID), "invalid_command", ""
	}
	if blk.CommandSHA256 != "" && !strings.EqualFold(strings.TrimSpace(blk.CommandSHA256), digest) {
		return fmt.Sprintf("custom pre-task %q refused (server digest %s does not match command text digest %s)", blk.ID, blk.CommandSHA256, digest), "digest_mismatch", digest
	}
	if !blk.Authorized {
		ts := blk.TrustStatus
		if ts == "" {
			ts = "revoked_author"
		}
		reason := blk.TrustReason
		if reason == "" {
			reason = "not authorized by an active project owner"
		}
		return fmt.Sprintf("custom pre-task %q refused (%s: %s)", blk.ID, ts, reason), ts, digest
	}
	if localRepo == "" {
		return fmt.Sprintf("custom pre-task %q refused (local checkout has no origin repository slug to match local trust)", blk.ID), "local_untrusted", digest
	}
	if !p.isPreTaskCommandTrusted(localRepo, digest) {
		return fmt.Sprintf("custom pre-task %q not trusted on this machine; run `wp runner trust-pretask --repo %s --digest %s` to allow", blk.ID, localRepo, digest), "local_untrusted", digest
	}
	return "", "local_trusted", digest
}

// runPreTaskCustomCommand enforces the C2 trust model (local command digest +
// local origin repo + server owner authorization + local machine opt-in/pin +
// scrubbed jobEnv + process group timeout) before executing any custom command.
func (p *runnerProc) runPreTaskCustomCommand(ctx context.Context, dir, localRepo string, pl *core.PipelinePreTaskPlan, blk core.PipelinePreTaskBlock, stackBase string, say func(string, ...any)) (verdict, summary, trustStatus string) {
	if refusal, ts, _ := p.checkCustomCommandTrust(localRepo, blk); refusal != "" {
		verdict = "skipped"
		if blk.Blocking {
			verdict = "fail"
		}
		say("pre-task %s: %s", blk.ID, refusal)
		return verdict, refusal, ts
	}

	extra := map[string]string{
		"WP_PRETASK_ISSUE":   pl.IssueKey,
		"WP_PRETASK_PROJECT": pl.ProjectKey,
		"WP_PRETASK_REPO":    localRepo,
		"WP_PRETASK_PHASE":   blk.EffectivePhase(),
	}
	if stackBase != "" {
		extra["WP_PRETASK_BASE"] = stackBase
	}
	cmd := shellCommand(ctx, blk.Command)
	cmd.Dir = dir
	cmd.Env = jobEnv(os.Environ(), extra, false)
	cmd.Stdin = nil
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	setProcGroup(cmd)
	killOnCancel(cmd)

	err := runProc(cmd)
	if err != nil {
		verdict = blockFailVerdict(blk.Blocking)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			summary = fmt.Sprintf("custom pre-task %q timed out", blk.ID)
		} else {
			summary = fmt.Sprintf("custom pre-task %q failed: %s", blk.ID, excerpt(strings.TrimSpace(buf.String()+" "+err.Error()), 200))
		}
		say("pre-task %s: %s", blk.ID, summary)
		return verdict, summary, "local_trusted"
	}
	summary = fmt.Sprintf("custom pre-task %q succeeded", blk.ID)
	say("pre-task %s: %s", blk.ID, summary)
	return "pass", summary, "local_trusted"
}

// isPreTaskCommandTrusted checks whether this machine explicitly trusts running
// custom pre-task command digest for localRepo (via --trust-pretask-repo or
// local state set by `wp runner trust-pretask`). Default-deny (WP-2075, C2).
func (p *runnerProc) isPreTaskCommandTrusted(localRepo, digest string) bool {
	normRepo := core.PipelineNormalizeRepo(localRepo)
	if normRepo == "" {
		return false
	}
	for _, r := range p.opts.TrustPreTaskRepos {
		if core.PipelineNormalizeRepo(r) == normRepo {
			return true
		}
	}
	if p.c == nil {
		return false
	}
	st := p.c.loadState()
	tr := st.PreTaskTrust[normRepo]
	if tr == nil {
		return false
	}
	if tr.AllCommands {
		return true
	}
	if digest != "" && tr.Digests != nil {
		if _, ok := tr.Digests[strings.ToLower(strings.TrimSpace(digest))]; ok {
			return true
		}
	}
	return false
}

func (p *runnerProc) recordPreTaskRun(projectKey, repo, issueKey, blockID, phase, verdict, summary, cmdDigest, trustStatus string, ms int64, say func(string, ...any)) {
	if p.c == nil || p.c.server() == "" || projectKey == "" || issueKey == "" {
		return
	}
	in := core.RecordPreTaskRunInput{
		Repo:          repo,
		BlockID:       blockID,
		Phase:         phase,
		Verdict:       verdict,
		DurationMS:    ms,
		Summary:       summary,
		CommandSHA256: cmdDigest,
		RunnerName:    p.opts.Name,
		TrustStatus:   trustStatus,
	}
	path := fmt.Sprintf("/api/v1/projects/%s/pipeline/pre-task/%s/record", url.PathEscape(projectKey), url.PathEscape(issueKey))
	if err := p.c.do("POST", path, in, nil); err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.status == 404 {
			return
		}
		if say != nil {
			say("pre-task audit record for %s failed: %v", blockID, err)
		}
	}
}

func preTaskBlockCtx(parent context.Context, timeoutSec int) (context.Context, context.CancelFunc) {
	if timeoutSec <= 0 {
		timeoutSec = 120
	}
	if timeoutSec > 600 {
		timeoutSec = 600
	}
	return context.WithTimeout(parent, time.Duration(timeoutSec)*time.Second)
}

func blockFailVerdict(blocking bool) string {
	if blocking {
		return "fail"
	}
	return "warn"
}

// blockCommandDigest ALWAYS hashes blk.Command locally so a hostile or altered
// server response can never pair a pinned digest with a different command
// (audit 2455.1).
func blockCommandDigest(blk core.PipelinePreTaskBlock) string {
	return core.PipelineCommandDigest(blk.Command)
}

func formatPreTaskNotes(notes []string) string {
	var clean []string
	for _, n := range notes {
		if n = strings.TrimSpace(n); n != "" {
			clean = append(clean, n)
		}
	}
	if len(clean) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\nPre-task preparation:\n")
	for _, n := range clean {
		b.WriteString("  - " + n + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func repoSlugFor(dir string) string {
	// Read the configured remote.origin.url directly rather than git remote
	// get-url so local url.*.insteadOf mirrors do not obscure the repo slug.
	out, err := exec.Command("git", "-C", dir, "config", "--get", "remote.origin.url").Output() // #nosec G204 -- fixed git subcommand with local checkout directory
	if err != nil {
		return ""
	}
	return parseRepoSlug(strings.TrimSpace(string(out)))
}

func parseRepoSlug(remote string) string {
	remote = strings.TrimSuffix(strings.TrimSpace(remote), ".git")
	if i := strings.Index(remote, "://"); i >= 0 {
		rest := remote[i+3:]
		if slash := strings.Index(rest, "/"); slash >= 0 {
			return strings.TrimPrefix(rest[slash+1:], "/")
		}
	}
	if colon := strings.LastIndex(remote, ":"); colon >= 0 {
		return strings.TrimPrefix(remote[colon+1:], "/")
	}
	return ""
}

// cmdRunnerTrustPreTask manages local machine consent for running owner-defined
// custom pre-task shell commands in specific repositories (WP-2075, C2).
func cmdRunnerTrustPreTask(c *cli, args []string) error {
	if inAgentShell(c) {
		return errors.New("custom pre-task trust can only be changed directly by a person on this machine, not from an agent shell")
	}
	fs := c.flags()
	repo := fs.String("repo", "", "repository `OWNER/NAME` to trust or revoke")
	digest := fs.String("digest", "", "exact command SHA-256 `HEX` digest to allow or revoke")
	allCmds := fs.Bool("all-commands", false, "trust all owner-authorized custom pre-task commands for --repo")
	revoke := fs.Bool("revoke", false, "revoke trust for --repo (or one --digest in --repo)")
	list := fs.Bool("list", false, "list locally trusted repositories and command digests")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("unexpected %q", joinArgs(pos))
	}

	if *list || (*repo == "" && *digest == "" && !*allCmds && !*revoke) {
		st := c.loadState()
		if c.asJSON {
			return c.emitIndentedJSON(st.PreTaskTrust)
		}
		if len(st.PreTaskTrust) == 0 {
			c.println("No custom pre-task commands are trusted on this machine.")
			c.println("Trust one command: wp runner trust-pretask --repo OWNER/NAME --digest SHA256")
			return nil
		}
		repos := make([]string, 0, len(st.PreTaskTrust))
		for r := range st.PreTaskTrust {
			repos = append(repos, r)
		}
		sort.Strings(repos)
		for _, r := range repos {
			tr := st.PreTaskTrust[r]
			if tr == nil {
				continue
			}
			if tr.AllCommands {
				c.println(fmt.Sprintf("%s: all owner-authorized custom pre-task commands", r))
			}
			if len(tr.Digests) > 0 {
				ds := make([]string, 0, len(tr.Digests))
				for d := range tr.Digests {
					ds = append(ds, d)
				}
				sort.Strings(ds)
				for _, d := range ds {
					c.println(fmt.Sprintf("%s: digest %s", r, d))
				}
			}
		}
		return nil
	}

	normRepo := core.PipelineNormalizeRepo(*repo)
	if normRepo == "" || !strings.Contains(normRepo, "/") {
		return c.usage("--repo must be in OWNER/NAME form")
	}
	normDigest := strings.ToLower(strings.TrimSpace(*digest))
	if normDigest != "" && !sha256HexRE.MatchString(normDigest) {
		return c.usage("--digest must be a 64-character lowercase SHA-256 hex digest")
	}

	if *revoke {
		stillAllCommands := false
		stillRunnerFlag := false
		if err := c.updateState(func(s *State) {
			if s.Runner != nil {
				for _, r := range s.Runner.TrustPreTaskRepos {
					if core.PipelineNormalizeRepo(r) == normRepo {
						stillRunnerFlag = true
						break
					}
				}
			}
			if s.PreTaskTrust == nil {
				return
			}
			tr := s.PreTaskTrust[normRepo]
			if tr == nil {
				return
			}
			if normDigest != "" {
				delete(tr.Digests, normDigest)
				stillAllCommands = tr.AllCommands
				if !tr.AllCommands && len(tr.Digests) == 0 {
					delete(s.PreTaskTrust, normRepo)
				} else {
					tr.UpdatedAt = time.Now().UTC()
				}
				return
			}
			delete(s.PreTaskTrust, normRepo)
		}); err != nil {
			return err
		}
		if normDigest != "" {
			c.println(fmt.Sprintf("Revoked digest pin %s in %s.", normDigest, normRepo))
			if stillAllCommands {
				c.println(fmt.Sprintf("Warning: --all-commands is still enabled for %s, so commands will still run until you run: wp runner trust-pretask --revoke --repo %s", normRepo, normRepo))
			}
		} else {
			c.println(fmt.Sprintf("Revoked all local custom pre-task trust for %s.", normRepo))
		}
		if stillRunnerFlag {
			c.println(fmt.Sprintf("Warning: the installed runner still carries --trust-pretask-repo %s; clear it with: wp runner install --trust-pretask-repo none", normRepo))
		}
		return nil
	}

	if !*allCmds && normDigest == "" {
		return c.usage("specify --digest SHA256 or --all-commands (or --revoke)")
	}
	if err := c.updateState(func(s *State) {
		if s.PreTaskTrust == nil {
			s.PreTaskTrust = map[string]*preTaskRepoTrust{}
		}
		tr := s.PreTaskTrust[normRepo]
		if tr == nil {
			tr = &preTaskRepoTrust{}
			s.PreTaskTrust[normRepo] = tr
		}
		if *allCmds {
			tr.AllCommands = true
		}
		if normDigest != "" {
			if tr.Digests == nil {
				tr.Digests = map[string]time.Time{}
			}
			tr.Digests[normDigest] = time.Now().UTC()
		}
		tr.UpdatedAt = time.Now().UTC()
	}); err != nil {
		return err
	}
	if *allCmds {
		c.println(fmt.Sprintf("Trusted all owner-authorized custom pre-task commands for %s on this machine.", normRepo))
	} else {
		c.println(fmt.Sprintf("Trusted custom pre-task command digest %s for %s on this machine.", normDigest, normRepo))
	}
	return nil
}

// dedupeStrings preserves order while removing duplicates.
func dedupeStrings(in []string) []string {
	var out []string
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}
