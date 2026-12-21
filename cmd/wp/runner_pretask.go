package main

import (
	"bufio"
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
	// maxPreTaskPhaseBudget gives one block its full configured timeout, up to
	// 600s, without clipping (audit 2516.3). All blocks, pre_launch and
	// post_worktree together, share it, so blocks whose timeouts add up to more
	// are cut at it (audit 2540.15, .22). It stays
	// well under the server's 30m autopilotRunningJobMax ceiling alongside
	// worktree-setup (10m) and worst-case restart post-/exit waits (~8m05s:
	// gone 30s + dead/shell 20s + sweep 2m + findPaneSession 60s + worktree 10s
	// + waitRegistered 20s + waitReady 90s + wp next 2m + waitBusy 15s;
	// audit 2516.1, 2516.9).
	maxPreTaskPhaseBudget    = 11 * time.Minute
	restartPreExitMaxElapsed = 21 * time.Minute // leaves 9m for ~8m05s post-/exit waits when setup already ran
	restartPreExitMaxNoSetup = 11 * time.Minute // leaves 19m for 10m retry setup + ~8m05s post-/exit waits
	prepRefreshWaitMax       = 30 * time.Second
	prepRefreshPoll          = time.Second
)

// runnerScrubbedGitEnv returns a scrubbed environment for git operations that
// can check out or merge repository content, stripping WAYPOINT_* tokens,
// *_API_KEY secrets, and SSH_AUTH_SOCK (audit 2516.4).
func runnerScrubbedGitEnv() []string {
	return append(jobEnv(os.Environ(), nil, false), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "GIT_OPTIONAL_LOCKS=0")
}

// isRegisteredWorktree reports whether path is an actual linked git worktree
// registered under root (has a .git entry, differs from root, and appears in
// `git worktree list`), preventing stray folders from resolving git commands
// against the person's main checkout (audit 2516.2).
func isRegisteredWorktree(ctx context.Context, root, path string) bool {
	if path == "" || root == "" || tidyReal(path) == tidyReal(root) {
		return false
	}
	if _, err := os.Stat(filepath.Join(path, ".git")); err != nil { // #nosec G703 -- checking .git marker inside local worktree path
		return false
	}
	repo, err := worktreeRepoAt(ctx, root)
	if err != nil {
		return false
	}
	return repo.find(path) != nil
}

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

// readPersonLine reads what is typed at the terminal (tests replace it).
var readPersonLine = func() (string, error) { return bufio.NewReader(os.Stdin).ReadString('\n') }

// confirmPreTaskGrant lets only a person widen this machine's trust in repo:
// the variables inAgentShell reads can be unset by the agent they mark, so it
// also takes an interactive terminal and the repository name typed back
// (audit 2540.1). It raises the bar rather than walls it off: a process with
// this user's rights can fake a terminal, or write the state file itself.
func (c *cli) confirmPreTaskGrant(repo string) error {
	refused := errors.New("custom pre-task trust can only be granted by a person at an interactive terminal on this machine")
	if inAgentShell(c) || !stdinIsTerminal() {
		return refused
	}
	if c.err != nil {
		_, _ = fmt.Fprintf(c.err, "This lets custom pre-task commands saved on the Waypoint server run on this machine for %s.\nType %s to confirm: ", repo, repo)
	}
	line, err := readPersonLine()
	if err != nil && strings.TrimSpace(line) == "" {
		return refused
	}
	if core.PipelineNormalizeRepo(strings.TrimSpace(line)) != repo {
		return errors.New("not confirmed: nothing was trusted")
	}
	return nil
}

// preTaskLocalTrust says whether this machine lets digest run in repo, and by
// what: the runner's --trust-pretask-repo, or a `wp runner trust-pretask`
// grant. The runner and `wp pipeline pre-task` share it (audit 2540.2).
func preTaskLocalTrust(runnerRepos []string, grants map[string]*preTaskRepoTrust, repo, digest string) (bool, string) {
	repo = core.PipelineNormalizeRepo(repo)
	if repo == "" {
		return false, ""
	}
	for _, r := range runnerRepos {
		if core.PipelineNormalizeRepo(r) == repo {
			return true, "runner --trust-pretask-repo"
		}
	}
	tr := grants[repo]
	if tr == nil {
		return false, ""
	}
	if tr.AllCommands {
		return true, "all commands"
	}
	if digest != "" {
		if _, ok := tr.Digests[strings.ToLower(strings.TrimSpace(digest))]; ok {
			return true, "digest"
		}
	}
	return false, ""
}

// preTaskOutcome captures the results of running pre-task blocks in one phase.
type preTaskOutcome struct {
	Plan        *core.PipelinePreTaskPlan
	LocalRepo   string // normalized repo slug derived strictly from the local checkout's origin
	StackBase   string // verified remote ref like "origin/feat-base" when stack_base_detect matched
	GitSynced   bool   // true when git_sync succeeded in pre_launch (audit 2541.9)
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
	localRepo := ""
	localHost := ""
	if root != "" {
		localRepo = core.PipelineNormalizeRepo(repoSlugFor(root))
		localHost = repoHostFor(root)
	}
	out.LocalRepo = localRepo

	q := url.Values{}
	if localRepo != "" {
		q.Set("repo", localRepo)
	}
	if localHost != "" {
		q.Set("host", localHost)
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

	// Without a resolved git repository root (e.g. restart in a non-git or
	// disallowed folder), fail closed whenever any enabled pre-task step is
	// blocking instead of silently skipping gates (audit 2472.2).
	if root == "" {
		for _, blk := range pl.Blocks {
			if !blk.Enabled || !blk.Blocking {
				continue
			}
			summary := fmt.Sprintf("blocking pre-task step %q requires a git repository worktree root", blk.ID)
			say("pre-task blocked: %s", summary)
			p.recordPreTaskRun(projectKey, pl.Repo, issueKey, blk.ID, blk.EffectivePhase(), "fail", summary, blockCommandDigest(blk), "", 0, say)
			out.Warnings = append(out.Warnings, summary)
			out.Blocked = true
			out.HoldReason = "pre_task_blocked"
			out.BlockReason = summary
			return out
		}
		return out
	}

	phaseOut := p.runPreTaskPhase(ctx, root, localRepo, &pl, "pre_launch", projectKey, issueKey, "", say)
	out.StackBase = phaseOut.StackBase
	out.GitSynced = phaseOut.GitSynced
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
	return len(postWorktreeSteps(pl, true)) > 0
}

// postWorktreeSteps names pl's enabled post_worktree steps, only the blocking
// ones when blockingOnly is set.
func postWorktreeSteps(pl *core.PipelinePreTaskPlan, blockingOnly bool) []string {
	if pl == nil {
		return nil
	}
	var out []string
	for _, blk := range pl.Blocks {
		if blk.Enabled && (blk.Blocking || !blockingOnly) && blk.EffectivePhase() == "post_worktree" {
			out = append(out, cmpStr(blk.Label, blk.ID))
		}
	}
	return out
}

// hasBlockingStackBase reports whether stack_base_detect is enabled and blocking.
func hasBlockingStackBase(pl *core.PipelinePreTaskPlan) bool {
	if pl == nil {
		return false
	}
	for _, blk := range pl.Blocks {
		if blk.Enabled && blk.Blocking && blk.ID == core.PipelinePreTaskStackBase {
			return true
		}
	}
	return false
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
				out.GitSynced = true
				summary = "fetched latest origin refs"
				// A fetch leaves origin/HEAD naming the old default branch
				// after a rename (audit 2540.25); best effort.
				head := exec.CommandContext(bctx, "git", "-C", dir, "remote", "set-head", "origin", "--auto") // #nosec G204 -- fixed git subcommand
				head.Env = append(runnerGitEnv(os.Environ()), "GIT_TERMINAL_PROMPT=0")
				head.WaitDelay = 2 * time.Second
				if err := head.Run(); err != nil {
					say("pre-task %s: couldn't update origin/HEAD: %v", blk.ID, err)
				}
				say("pre-task %s: %s", blk.ID, summary)
			}

		case core.PipelinePreTaskStackBase:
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
				// A prep already pending, or lately failed, isn't redone: the
				// plan says which (audit 2540.52).
				summary = cmpStr(pl.PrepReason, "task prep is fresh")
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

// worktreePrepOpts configures prepareAutopilotWorktree.
type worktreePrepOpts struct {
	StackBase     string
	BlockingStack bool
	FetchIfNew    bool
	// Pinned is true when reusing an explicitly pinned structured stage worktree
	// across a clean-session transition (WP-2076): never fast-forward or rebase
	// its branch so unpushed stage commits and recorded SHAs stay untouched.
	Pinned bool
}

// prepareAutopilotWorktree creates (or reuses) <root>/.claude/worktrees/<name>
// BEFORE Claude Code is launched, starting from opts.StackBase when provided
// (or the default branch otherwise) and copying .worktreeinclude files
// (WP-2075, H10). stacked is true ONLY when the worktree's HEAD actually sits
// on opts.StackBase (or, for non-pinned worktrees, is a previously pushed
// stacked branch descending from opts.StackBase; audit 2455.7, 2541.4). When
// opts.FetchIfNew is true and a brand-new worktree is created, origin is
// fetched first so restarts without git_sync never branch from stale refs
// (audit 2541.9). When opts.Pinned is true and the worktree already exists,
// git history is never mutated (no ff-only merge, no rebase) so WP-2076 stage
// transitions never clobber unpushed stage commits.
func (p *runnerProc) prepareAutopilotWorktree(ctx context.Context, root, name string, opts worktreePrepOpts, say func(string, ...any)) (path string, created, stacked bool, warn string, err error) {
	stackBase := opts.StackBase
	target := filepath.Join(root, autopilotWorktrees, name)
	if dirExists(target) {
		// Never treat a stray non-worktree directory as a git worktree: running
		// git -C target would walk up to the main checkout (audit 2516.2).
		if !isRegisteredWorktree(ctx, root, target) {
			return "", false, false, "", fmt.Errorf("path %s exists but is not a registered git worktree", target)
		}
		if opts.Pinned {
			if stackBase != "" {
				stacked = gitRefIsAncestor(ctx, target, stackBase)
				if !stacked && codeindex.CheckRef(stackBase) == nil &&
					gitWorktreeDescendsFromStack(ctx, target, stackBase, defaultOriginRef(ctx, root)) {
					// Keep stacked=true so the agent still gets the --base note and
					// WP_PRETASK_BASE, while leaving unpushed stage commits untouched.
					stacked = true
					warn = fmt.Sprintf("pinned stage worktree %s has commits on an older %s (left untouched to preserve stage history; rebase onto %s before merging)", target, stackBase, stackBase)
					say("%s", warn)
				} else if !stacked {
					warn = fmt.Sprintf("pinned stage worktree %s is not based on %s (left untouched to preserve stage history)", target, stackBase)
					say("%s", warn)
				}
			}
			return target, false, stacked, warn, nil
		}
		// If a previous held attempt left behind an untouched clean worktree
		// whose HEAD is strictly behind the freshly fetched target base
		// (stackBase or origin's default branch), fast-forward it cleanly with
		// hooks disabled and a scrubbed env (audit 2481.5, 2516.4).
		defaultBase := defaultOriginRef(ctx, root)
		desiredBase := stackBase
		if desiredBase == "" {
			desiredBase = defaultBase
		}
		clean := gitWorktreeClean(ctx, target)
		if desiredBase != "" && codeindex.CheckRef(desiredBase) == nil &&
			clean && gitHeadStrictlyBehind(ctx, target, desiredBase) {
			ff := exec.CommandContext(ctx, "git", "-C", target, "-c", "core.hooksPath=/dev/null", "merge", "--ff-only", desiredBase) // #nosec G204 -- validated git ref
			ff.Env = runnerScrubbedGitEnv()
			if err := ff.Run(); err == nil {
				say("fast-forwarded clean existing worktree %s to %s", target, desiredBase)
			}
		}
		if stackBase != "" {
			stacked = gitRefIsAncestor(ctx, target, stackBase)
			// If a clean worktree was already stacked on stackBase (shares
			// commits from stackBase beyond defaultBase) and stackBase advanced:
			// - When BlockingStack is true AND the branch has no pushed commits
			//   or merge commits, cleanly rebase onto updated stackBase (2516.6).
			// - Never rewrite pushed commits, merge commits, or advisory stacks
			//   (audit 2541.4); if already stacked & pushed, preserve history
			//   and let the agent handle rebasing with a clear warning.
			if !stacked && codeindex.CheckRef(stackBase) == nil &&
				gitWorktreeDescendsFromStack(ctx, target, stackBase, defaultBase) {
				if opts.BlockingStack && clean && !gitWorktreeBranchPushed(ctx, target) && !gitWorktreeHasMergesSince(ctx, target, stackBase) {
					// A rebase writes commits, so it needs a committer: a runner
					// machine with no git identity gets the runner's own, as its
					// commits and pushes do.
					rbArgs := append(append([]string{"-C", target, "-c", "core.hooksPath=/dev/null"}, p.gitIdentity(ctx, target)...), "rebase", stackBase)
					rb := exec.CommandContext(ctx, "git", rbArgs...) // #nosec G204 -- validated git ref
					rb.Env = runnerScrubbedGitEnv()
					if out, err := rb.CombinedOutput(); err == nil {
						stacked = gitRefIsAncestor(ctx, target, stackBase)
						say("rebased unpushed stacked worktree %s onto updated %s", target, stackBase)
					} else {
						say("git rebase in %s: %s", target, firstLine(strings.TrimSpace(string(out))+" "+err.Error()))
						abort := exec.CommandContext(ctx, "git", "-C", target, "-c", "core.hooksPath=/dev/null", "rebase", "--abort") // #nosec G204 -- fixed git subcommand
						abort.Env = runnerScrubbedGitEnv()
						_ = abort.Run()
						say("couldn't cleanly rebase stacked worktree %s onto %s (aborted rebase)", target, stackBase)
					}
				} else {
					stacked = true
					warn = fmt.Sprintf("stacked worktree %s has commits on an older %s (left untouched to preserve history; rebase onto %s before merging)", target, stackBase, stackBase)
					say("%s", warn)
				}
			}
			if !stacked {
				warn = fmt.Sprintf("reused existing worktree %s is not based on %s (not rebased onto it): check its base before shipping", target, stackBase)
				say("%s", warn)
			}
		} else if defaultBase != "" && !gitRefIsAncestor(ctx, target, defaultBase) {
			// Dirty or diverged, so not fast-forwarded: say so (audit 2540.8).
			warn = fmt.Sprintf("reused existing worktree %s doesn't contain the latest %s (left as it is): update it before relying on its code", target, defaultBase)
			say("%s", warn)
		}
		return target, false, stacked, warn, nil
	}
	repo, err := worktreeRepoAt(ctx, root)
	if err != nil {
		return "", false, false, "", err
	}
	made, err := makeWorktreeScrubbed(ctx, repo, name, "", stackBase, opts.FetchIfNew, say)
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

// setupStillToRun: the repository has a worktree setup script that hasn't run
// and will after launch. A worktree not made yet is judged by the main
// checkout's script (audit 2540.20).
func setupStillToRun(root, worktree string, ran bool) bool {
	if worktree == "" || ran {
		return false
	}
	if !dirExists(worktree) {
		worktree = root
	}
	return fileExists(filepath.Join(worktree, autopilotSetupFile))
}

func gitRefIsAncestor(ctx context.Context, dir, ref string) bool {
	if ref == "" || codeindex.CheckRef(ref) != nil {
		return false
	}
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "merge-base", "--is-ancestor", ref, "HEAD") // #nosec G204 -- validated git ref
	cmd.Env = runnerGitEnv(os.Environ())
	return cmd.Run() == nil
}

func gitWorktreeClean(ctx context.Context, dir string) bool {
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "status", "--porcelain") // #nosec G204 -- fixed git subcommand
	cmd.Env = runnerGitEnv(os.Environ())
	out, err := cmd.Output()
	return err == nil && len(bytes.TrimSpace(out)) == 0
}

func gitHeadStrictlyBehind(ctx context.Context, dir, ref string) bool {
	if ref == "" || codeindex.CheckRef(ref) != nil {
		return false
	}
	anc := exec.CommandContext(ctx, "git", "-C", dir, "merge-base", "--is-ancestor", "HEAD", ref) // #nosec G204 -- validated git ref
	anc.Env = runnerGitEnv(os.Environ())
	if anc.Run() != nil {
		return false
	}
	hOut, err1 := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "HEAD").Output() // #nosec G204 -- fixed git subcommand
	rOut, err2 := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", ref).Output()    // #nosec G204 -- validated git ref
	if err1 != nil || err2 != nil {
		return false
	}
	return strings.TrimSpace(string(hOut)) != strings.TrimSpace(string(rOut))
}

// gitWorktreeDescendsFromStack reports whether dir's HEAD shares history with
// stackBase beyond defaultBase (meaning it was previously branched from
// stackBase before stackBase received newer commits; audit 2516.6).
func gitWorktreeDescendsFromStack(ctx context.Context, dir, stackBase, defaultBase string) bool {
	if stackBase == "" || codeindex.CheckRef(stackBase) != nil {
		return false
	}
	mbStackCmd := exec.CommandContext(ctx, "git", "-C", dir, "merge-base", "HEAD", stackBase) // #nosec G204 -- validated git ref
	mbStackCmd.Env = runnerGitEnv(os.Environ())
	mbStackOut, err := mbStackCmd.Output()
	if err != nil {
		return false
	}
	mbStack := strings.TrimSpace(string(mbStackOut))
	if mbStack == "" {
		return false
	}
	if defaultBase == "" || codeindex.CheckRef(defaultBase) != nil {
		return false
	}
	mbDefCmd := exec.CommandContext(ctx, "git", "-C", dir, "merge-base", "HEAD", defaultBase) // #nosec G204 -- validated git ref
	mbDefCmd.Env = runnerGitEnv(os.Environ())
	mbDefOut, err := mbDefCmd.Output()
	if err != nil {
		return false
	}
	mbDef := strings.TrimSpace(string(mbDefOut))
	if mbDef == "" || mbStack == mbDef {
		return false
	}
	// Confirm mbDef is an ancestor of mbStack so mbStack is genuinely ahead of defaultBase.
	anc := exec.CommandContext(ctx, "git", "-C", dir, "merge-base", "--is-ancestor", mbDef, mbStack) // #nosec G204 -- commit SHAs from merge-base
	anc.Env = runnerGitEnv(os.Environ())
	return anc.Run() == nil
}

// gitWorktreeBranchPushed reports whether dir's current branch has a remote
// tracking ref or matching origin/<branch> ref (audit 2541.4).
func gitWorktreeBranchPushed(ctx context.Context, dir string) bool {
	up := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--verify", "--quiet", "@{u}") // #nosec G204 -- fixed git subcommand
	up.Env = runnerGitEnv(os.Environ())
	if up.Run() == nil {
		return true
	}
	brCmd := exec.CommandContext(ctx, "git", "-C", dir, "symbolic-ref", "--quiet", "--short", "HEAD") // #nosec G204 -- fixed git subcommand
	brCmd.Env = runnerGitEnv(os.Environ())
	brOut, err := brCmd.Output()
	if err != nil {
		return false
	}
	branch := strings.TrimSpace(string(brOut))
	if branch == "" || codeindex.CheckRef(branch) != nil {
		return false
	}
	rem := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+branch) // #nosec G204 -- validated branch name
	rem.Env = runnerGitEnv(os.Environ())
	return rem.Run() == nil
}

// gitWorktreeHasMergesSince reports whether dir has any merge commits ahead of stackBase.
func gitWorktreeHasMergesSince(ctx context.Context, dir, stackBase string) bool {
	if stackBase == "" || codeindex.CheckRef(stackBase) != nil {
		return false
	}
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "rev-list", "--merges", stackBase+"..HEAD") // #nosec G204 -- validated git ref
	cmd.Env = runnerGitEnv(os.Environ())
	out, err := cmd.Output()
	return err != nil || len(bytes.TrimSpace(out)) > 0
}

func defaultOriginRef(ctx context.Context, root string) string {
	cmd := exec.CommandContext(ctx, "git", "-C", root, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD") // #nosec G204 -- fixed git subcommand
	cmd.Env = runnerGitEnv(os.Environ())
	if out, err := cmd.Output(); err == nil {
		if ref := strings.TrimSpace(string(out)); ref != "" && codeindex.CheckRef(ref) == nil {
			return ref
		}
	}
	for _, cand := range []string{"origin/main", "origin/master"} {
		chk := exec.CommandContext(ctx, "git", "-C", root, "rev-parse", "--verify", "--quiet", "refs/remotes/"+cand) // #nosec G204 -- constant ref
		chk.Env = runnerGitEnv(os.Environ())
		if chk.Run() == nil {
			return cand
		}
	}
	return ""
}

// stackNoteForWorktree builds a stacking prompt note ONLY when the worktree was
// verified to sit on pl.RecommendedBase (audit 2455.7).
func stackNoteForWorktree(pl *core.PipelinePreTaskPlan, stacked bool) string {
	if !stacked || pl == nil || pl.RecommendedBase == "" {
		return ""
	}
	if pl.StackPRNumber > 0 {
		return fmt.Sprintf("Worktree is stacked on origin/%s (%s) — ship with --base %s.", pl.RecommendedBase, pl.StackReason, shellJoin([]string{pl.RecommendedBase}))
	}
	return fmt.Sprintf("Worktree is stacked on origin/%s — ship with --base %s.", pl.RecommendedBase, shellJoin([]string{pl.RecommendedBase}))
}

// checkCustomCommandTrust validates C2 trust for blk strictly against the
// locally hashed blk.Command and the local checkout's origin repository slug
// (never trusting server-supplied digest or repo — audit 2455.1).
func (p *runnerProc) checkCustomCommandTrust(localRepo string, blk core.PipelinePreTaskBlock) (refusalReason, trustStatus, digest string) {
	digest = blockCommandDigest(blk)
	// A caller who may not run it isn't sent its text (audit 2557.1): say why
	// it's refused rather than that it's empty.
	if digest == "" && (blk.Authorized || blk.TrustStatus == "") {
		return fmt.Sprintf("custom pre-task %q has an empty command", blk.ID), "invalid_command", ""
	}
	if !blk.Authorized {
		ts := blk.TrustStatus
		if ts == "" {
			ts = core.PipelineTrustRevokedAuthor
		}
		reason := blk.TrustReason
		if reason == "" {
			reason = "not authorized by an active project owner"
		}
		return fmt.Sprintf("custom pre-task %q refused (%s: %s)", blk.ID, ts, reason), ts, digest
	}
	if blk.CommandSHA256 != "" && !strings.EqualFold(strings.TrimSpace(blk.CommandSHA256), digest) {
		return fmt.Sprintf("custom pre-task %q refused (server digest %s does not match command text digest %s)", blk.ID, blk.CommandSHA256, digest), "digest_mismatch", digest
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
		headlessJobEnv:       "1",
	}
	if stackBase != "" {
		extra["WP_PRETASK_BASE"] = stackBase
	}
	cmd := shellCommand(ctx, blk.Command)
	cmd.Dir = dir
	cmd.Env = jobEnv(os.Environ(), extra, false)
	cmd.Stdin = nil
	// Only the end is kept: a chatty command mustn't grow the runner's memory
	// without bound (audit 2540.23).
	buf := &tailBuffer{}
	cmd.Stdout, cmd.Stderr = buf, buf
	setProcGroup(cmd)
	killOnCancel(cmd)

	err := runIsolatedProc(ctx, cmd)
	if err != nil {
		verdict = blockFailVerdict(blk.Blocking)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			summary = fmt.Sprintf("custom pre-task %q timed out", blk.ID)
		} else {
			out := []rune(strings.Join(strings.Fields(buf.String()), " "))
			out = out[max(len(out)-150, 0):]
			summary = fmt.Sprintf("custom pre-task %q failed: %s", blk.ID, excerpt(strings.TrimSpace(string(out)+" "+err.Error()), 200))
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
	var grants map[string]*preTaskRepoTrust
	if p.c != nil {
		grants = p.c.loadState().PreTaskTrust
	}
	trusted, _ := preTaskLocalTrust(p.opts.TrustPreTaskRepos, grants, localRepo, digest)
	return trusted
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
	// The server's bounds, not copies of them (audit 2540.42).
	switch {
	case timeoutSec <= 0:
		timeoutSec = core.PipelinePreTaskTimeoutDefault
	case timeoutSec < core.PipelinePreTaskTimeoutMin:
		timeoutSec = core.PipelinePreTaskTimeoutMin
	case timeoutSec > core.PipelinePreTaskTimeoutMax:
		timeoutSec = core.PipelinePreTaskTimeoutMax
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

func repoHostFor(dir string) string {
	out, err := exec.Command("git", "-C", dir, "config", "--get", "remote.origin.url").Output() // #nosec G204 -- fixed git subcommand with local checkout directory
	if err != nil {
		return ""
	}
	return parseRepoHost(strings.TrimSpace(string(out)))
}

func parseRepoHost(remote string) string {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		return ""
	}
	if strings.Contains(remote, "://") {
		if u, err := url.Parse(remote); err == nil {
			return strings.ToLower(u.Hostname())
		}
		return ""
	}
	// SCP-style git@host:owner/repo.git
	if colon := strings.Index(remote, ":"); colon > 0 {
		hostPart := remote[:colon]
		if at := strings.LastIndex(hostPart, "@"); at >= 0 {
			hostPart = hostPart[at+1:]
		}
		if !strings.Contains(hostPart, "/") {
			return strings.ToLower(strings.TrimSpace(hostPart))
		}
	}
	return ""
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
		var runnerRepos []string
		if st.Runner != nil {
			runnerRepos = st.Runner.TrustPreTaskRepos
		}
		for _, r := range runnerRepos {
			c.println(fmt.Sprintf("%s: all owner-authorized custom pre-task commands (the installed runner's --trust-pretask-repo)", core.PipelineNormalizeRepo(r)))
		}
		if len(st.PreTaskTrust) == 0 && len(runnerRepos) == 0 {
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
	if err := c.confirmPreTaskGrant(normRepo); err != nil {
		return err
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
