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

// preTaskBudget bounds the total wall-clock time of one pre-task phase so
// autopilot can never stall indefinitely (WP-2075).
const preTaskBudget = 3 * time.Minute

var sha256HexRE = lazyre.New(`^[0-9a-f]{64}$`)

// preTaskOutcome captures the results of running pre-task blocks in one phase.
type preTaskOutcome struct {
	Plan        *core.PipelinePreTaskPlan
	StackBase   string // verified remote ref like "origin/feat-base" when stack_base_detect matched
	Notes       []string
	Warnings    []string
	Blocked     bool
	BlockReason string
}

func (o preTaskOutcome) warningText() string {
	return strings.Join(o.Warnings, "; ")
}

// runPreTaskPreLaunch fetches the issue's pre-task plan and executes all enabled
// pre_launch blocks (git_sync, stack_base_detect, prep_refresh,
// context_metrics_refresh, and any pre_launch custom commands) BEFORE worktree
// creation or Claude Code launch (WP-2075).
func (p *runnerProc) runPreTaskPreLaunch(ctx context.Context, root, projectKey, issueKey string, say func(string, ...any)) preTaskOutcome {
	var out preTaskOutcome
	if projectKey == "" || issueKey == "" || p.c == nil || p.c.server() == "" {
		return out
	}
	tctx, cancel := context.WithTimeout(ctx, preTaskBudget)
	defer cancel()

	repo := core.PipelineNormalizeRepo(repoSlugFor(root))
	q := url.Values{}
	if repo != "" {
		q.Set("repo", repo)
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
		w := fmt.Sprintf("pre-task plan fetch failed: %v", err)
		say("%s", w)
		out.Warnings = append(out.Warnings, w)
		return out
	}
	if pl.Repo == "" {
		pl.Repo = repo
	}
	out.Plan = &pl
	for _, n := range pl.BaselineNotes {
		if n = strings.TrimSpace(n); n != "" {
			out.Notes = append(out.Notes, n)
		}
	}

	for _, blk := range pl.Blocks {
		if !blk.Enabled || blk.EffectivePhase() != "pre_launch" {
			continue
		}
		bctx, bcancel := preTaskBlockCtx(tctx, blk.TimeoutSec)
		start := time.Now()
		verdict := "pass"
		summary := ""
		trustStatus := ""
		cmdDigest := ""

		switch blk.Kind {
		case "git_sync":
			cmd := exec.CommandContext(bctx, "git", "-C", root, "fetch", "origin", "--prune") // #nosec G204 -- fixed git subcommand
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
				chk := exec.CommandContext(bctx, "git", "-C", root, "rev-parse", "--verify", "--quiet", "refs/remotes/"+remoteRef) // #nosec G204 -- validated git ref
				chk.Env = runnerGitEnv(os.Environ())
				if err := chk.Run(); err != nil {
					verdict = blockFailVerdict(blk.Blocking)
					summary = fmt.Sprintf("recommended stack base %s not found on origin (%s); falling back to default branch", remoteRef, pl.StackReason)
					out.Warnings = append(out.Warnings, summary)
					say("pre-task %s: %s", blk.ID, summary)
				} else {
					out.StackBase = remoteRef
					summary = fmt.Sprintf("stacking worktree onto %s (%s)", remoteRef, pl.StackReason)
					say("pre-task %s: %s", blk.ID, summary)
				}
			}

		case "prep_refresh":
			if pl.PrepMissing || pl.PrepStale {
				if _, err := p.c.prepTask(bctx, root, issueKey); err != nil {
					verdict = blockFailVerdict(blk.Blocking)
					summary = fmt.Sprintf("prep refresh failed: %v", err)
					out.Warnings = append(out.Warnings, summary)
					say("pre-task %s: %s", blk.ID, summary)
				} else {
					summary = fmt.Sprintf("refreshed task prep (%s)", pl.PrepReason)
					say("pre-task %s: %s", blk.ID, summary)
				}
			} else {
				verdict = "skipped"
				summary = "task prep is fresh"
			}

		case "context_metrics_refresh":
			if ix, err := codeindex.Open(root, ""); err == nil {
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
				verdict = "skipped"
				summary = fmt.Sprintf("codeindex unavailable: %v", err)
			}

		case "custom_command":
			cmdDigest = blockCommandDigest(blk)
			verdict, summary, trustStatus = p.runPreTaskCustomCommand(bctx, root, &pl, blk, out.StackBase, say)
			if verdict != "pass" && verdict != "skipped" {
				out.Warnings = append(out.Warnings, summary)
			}

		default:
			bcancel()
			continue
		}

		bcancel()
		p.recordPreTaskRun(projectKey, pl.Repo, issueKey, blk.ID, blk.EffectivePhase(), verdict, summary, cmdDigest, trustStatus, time.Since(start).Milliseconds(), say)
		if blk.Blocking && (verdict == "fail" || verdict == "error") {
			out.Blocked = true
			out.BlockReason = fmt.Sprintf("blocking pre-task step %q failed: %s", blk.ID, summary)
			say("pre-task blocked: %s", out.BlockReason)
			return out
		}
	}
	return out
}

// prepareAutopilotWorktree creates (or reuses) <root>/.claude/worktrees/<name>
// BEFORE Claude Code is launched, starting from stackBase when provided (or the
// default branch otherwise) and copying .worktreeinclude files (WP-2075, H10).
func (p *runnerProc) prepareAutopilotWorktree(ctx context.Context, root, name, stackBase string, say func(string, ...any)) (path string, created bool, warn string, err error) {
	target := filepath.Join(root, autopilotWorktrees, name)
	if dirExists(target) {
		return target, false, "", nil
	}
	repo, err := worktreeRepoAt(ctx, root)
	if err != nil {
		return "", false, "", err
	}
	made, err := makeWorktree(ctx, repo, name, "", stackBase, false, say)
	if err != nil {
		return "", false, "", err
	}
	if made.made == "" {
		return made.path, false, "", nil
	}
	say("prepared worktree %s (%s)", made.path, made.made)
	if n, cerr := copyWorktreeInclude(ctx, root, made.path); cerr != nil {
		warn = "copying .worktreeinclude files failed: " + cerr.Error()
		say("%s", warn)
	} else if n > 0 {
		say("copied %d ignored file(s) named in .worktreeinclude", n)
	}
	return made.path, true, warn, nil
}

// runPreTaskPostWorktree runs all enabled post_worktree pre-task blocks
// (including default-phase custom commands) inside worktree BEFORE Claude Code
// is launched (WP-2075, C2, H10).
func (p *runnerProc) runPreTaskPostWorktree(ctx context.Context, pl *core.PipelinePreTaskPlan, worktree, projectKey, issueKey, stackBase string, say func(string, ...any)) preTaskOutcome {
	var out preTaskOutcome
	if pl == nil || worktree == "" {
		return out
	}
	tctx, cancel := context.WithTimeout(ctx, preTaskBudget)
	defer cancel()

	for _, blk := range pl.Blocks {
		if !blk.Enabled || blk.EffectivePhase() != "post_worktree" {
			continue
		}
		if blk.Kind != "custom_command" || strings.TrimSpace(blk.Command) == "" {
			continue
		}
		bctx, bcancel := preTaskBlockCtx(tctx, blk.TimeoutSec)
		start := time.Now()
		cmdDigest := blockCommandDigest(blk)
		verdict, summary, trustStatus := p.runPreTaskCustomCommand(bctx, worktree, pl, blk, stackBase, say)
		bcancel()
		if verdict != "pass" && verdict != "skipped" {
			out.Warnings = append(out.Warnings, summary)
		}
		p.recordPreTaskRun(projectKey, pl.Repo, issueKey, blk.ID, blk.EffectivePhase(), verdict, summary, cmdDigest, trustStatus, time.Since(start).Milliseconds(), say)
		if blk.Blocking && (verdict == "fail" || verdict == "error") {
			out.Blocked = true
			out.BlockReason = fmt.Sprintf("blocking pre-task step %q failed: %s", blk.ID, summary)
			say("pre-task blocked: %s", out.BlockReason)
			return out
		}
	}
	return out
}

// runPreTaskCustomCommand enforces the C2 trust model (server owner
// authorization + local machine opt-in/digest pin + scrubbed jobEnv + process
// group timeout) before executing any custom pre-task shell command.
func (p *runnerProc) runPreTaskCustomCommand(ctx context.Context, dir string, pl *core.PipelinePreTaskPlan, blk core.PipelinePreTaskBlock, stackBase string, say func(string, ...any)) (verdict, summary, trustStatus string) {
	digest := blockCommandDigest(blk)
	if !blk.Authorized {
		trustStatus = blk.TrustStatus
		if trustStatus == "" {
			trustStatus = "revoked_author"
		}
		verdict = "skipped"
		if blk.Blocking {
			verdict = "fail"
		}
		reason := blk.TrustReason
		if reason == "" {
			reason = "not authorized by an active project owner"
		}
		summary = fmt.Sprintf("custom pre-task %q refused (%s: %s)", blk.ID, trustStatus, reason)
		say("pre-task %s: %s", blk.ID, summary)
		return verdict, summary, trustStatus
	}

	if !p.isPreTaskCommandTrusted(pl.Repo, digest) {
		trustStatus = "local_untrusted"
		verdict = "skipped"
		if blk.Blocking {
			verdict = "fail"
		}
		hintRepo := pl.Repo
		if hintRepo == "" {
			hintRepo = "<owner/repo>"
		}
		summary = fmt.Sprintf("custom pre-task %q not trusted on this machine; run `wp runner trust-pretask --repo %s --digest %s` to allow", blk.ID, hintRepo, digest)
		say("pre-task %s: %s", blk.ID, summary)
		return verdict, summary, trustStatus
	}

	extra := map[string]string{
		"WP_PRETASK_ISSUE":   pl.IssueKey,
		"WP_PRETASK_PROJECT": pl.ProjectKey,
		"WP_PRETASK_REPO":    pl.Repo,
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
// custom pre-task command digest for repo (via --trust-pretask-repo or local
// state set by `wp runner trust-pretask`). Default-deny (WP-2075, C2).
func (p *runnerProc) isPreTaskCommandTrusted(repo, digest string) bool {
	normRepo := core.PipelineNormalizeRepo(repo)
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
	return context.WithTimeout(parent, time.Duration(timeoutSec)*time.Second)
}

func blockFailVerdict(blocking bool) string {
	if blocking {
		return "fail"
	}
	return "warn"
}

func blockCommandDigest(blk core.PipelinePreTaskBlock) string {
	if blk.CommandSHA256 != "" {
		return blk.CommandSHA256
	}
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
	out, err := exec.Command("git", "-C", dir, "remote", "get-url", "origin").Output() // #nosec G204 -- fixed git subcommand with local checkout directory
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
	if c.agentHeader() != "" {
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
		if err := c.updateState(func(s *State) {
			if s.PreTaskTrust == nil {
				return
			}
			tr := s.PreTaskTrust[normRepo]
			if tr == nil {
				return
			}
			if normDigest != "" {
				delete(tr.Digests, normDigest)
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
			c.println(fmt.Sprintf("Revoked local trust for digest %s in %s.", normDigest, normRepo))
		} else {
			c.println(fmt.Sprintf("Revoked all local custom pre-task trust for %s.", normRepo))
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
