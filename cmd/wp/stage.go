package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/core/stages"
)

var stageCmd = &command{
	name:    "stage",
	group:   "Tasks",
	args:    "<status|start|done|abort|settle|eval|config|stats> ...",
	summary: "manage adaptive blind structured multi-stage workflows",
	about: `Inspect and drive adaptive blind structured multi-stage workflows (WP-2076):
  wp stage status KEY         show structured stage runs for an issue
  wp stage start KEY          start a structured workflow on an issue
  wp stage done KEY [-m ...]  complete the active deliverable stage
  wp stage abort KEY [-m ...] abort an active structured workflow (person only)
  wp stage settle KEY         manually settle a reviewing stage (person only)
  wp stage eval KEY           evaluate one-shot vs structured strategy for an issue
  wp stage config PROJECT     show or update structured workflow strategy config
  wp stage stats PROJECT      show measured one-shot vs structured outcomes`,
	examples: []string{
		"wp stage status WP-123",
		`wp stage done WP-123 -m "Plan written and verified against code" --plan plan.md`,
		"wp stage eval WP-123",
		"wp stage config set WP --mode adaptive --threshold 3.0",
		"wp stage stats WP --days 30",
	},
}

func init() {
	stageCmd.subs = []*command{
		{
			name:     "status",
			args:     "<KEY>",
			summary:  "show structured workflow stages for an issue",
			examples: []string{"wp stage status WP-123"},
			run:      cmdStageStatus,
		},
		{
			name:     "start",
			args:     "<KEY> [--repo OWNER/REPO] [--branch BRANCH] [--worktree DIR]",
			summary:  "start a structured workflow on an issue",
			examples: []string{"wp stage start WP-123 --repo Robin/waypoint"},
			run:      cmdStageStart,
		},
		{
			name:     "done",
			aliases:  []string{"finish"},
			args:     "<KEY> [-m SUMMARY] [--plan FILE] [--artifact REF] [--repo OWNER/REPO] [--branch BRANCH] [--worktree DIR] [--red-tests] [--no-code-change] [--no-push]",
			summary:  "complete the active deliverable stage",
			examples: []string{`wp stage done WP-123 -m "Added failing TDD tests for auth check" --red-tests`},
			run:      cmdStageDone,
		},
		{
			name:     "abort",
			args:     "<KEY> [-m REASON]",
			summary:  "abort an active structured workflow and cancel in-flight stage reviews",
			examples: []string{`wp stage abort WP-123 -m "Switching back to one-shot"`},
			run:      cmdStageAbort,
		},
		{
			name:     "settle",
			args:     "<KEY> [--finding TEXT ...]",
			summary:  "manually settle a reviewing stage (direct human only)",
			examples: []string{"wp stage settle WP-123"},
			run:      cmdStageSettle,
		},
		{
			name:     "eval",
			args:     "<KEY> [--repo OWNER/REPO] [--override oneshot|structured] [--record]",
			summary:  "evaluate adaptive strategy signals for an issue",
			examples: []string{"wp stage eval WP-123"},
			run:      cmdStageEval,
		},
		{
			name:     "config",
			args:     "<PROJECT|set PROJECT|reset PROJECT> [--repo OWNER/REPO] [--mode adaptive|oneshot|structured] [--threshold N]",
			summary:  "show, update, or reset structured workflow config for a project or repo",
			examples: []string{"wp stage config WP --repo Robin/waypoint", "wp stage config set WP --mode structured --threshold 2.5", "wp stage config reset WP"},
			run:      cmdStageConfig,
		},
		{
			name:     "stats",
			args:     "<PROJECT> [--repo OWNER/REPO] [--days N]",
			summary:  "show measured one-shot vs structured strategy outcomes",
			examples: []string{"wp stage stats WP --days 30"},
			run:      cmdStageStats,
		},
	}
}

func stageProjectKey(issueKey string) (string, string, error) {
	k := strings.ToUpper(strings.TrimSpace(issueKey))
	proj, _, ok := strings.Cut(k, "-")
	if !ok || proj == "" {
		return "", "", fmt.Errorf("expected an issue key like WP-123, got %q", issueKey)
	}
	return proj, k, nil
}

// originDefaultBranch resolves origin's default branch name, first from the
// local refs/remotes/origin/HEAD symbolic ref and falling back to querying
// `git ls-remote --symref origin HEAD` when origin/HEAD is unset locally (2525.11, 2542.2).
func originDefaultBranch(dir string) (string, bool) {
	if dir == "" {
		return "", false
	}
	if out, err := exec.Command("git", "-C", dir, "symbolic-ref", "--short", "refs/remotes/origin/HEAD").Output(); err == nil { // #nosec G204 -- fixed git subcommand
		if def := strings.TrimPrefix(strings.TrimSpace(string(out)), "origin/"); def != "" {
			return def, true
		}
	}
	if err := exec.Command("git", "-C", dir, "remote", "get-url", "origin").Run(); err != nil { // #nosec G204 -- fixed git subcommand
		return "", false
	}
	if out, err := exec.Command("git", "-C", dir, "ls-remote", "--symref", "origin", "HEAD").Output(); err == nil { // #nosec G204 -- fixed git subcommand
		for _, line := range strings.Split(string(out), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 3 && fields[0] == "ref:" && fields[2] == "HEAD" {
				if def, ok := strings.CutPrefix(fields[1], "refs/heads/"); ok && def != "" {
					return def, true
				}
			}
		}
	}
	return "", false
}

func isDefaultStageBranch(dir, br string) bool {
	b := strings.ToLower(strings.TrimSpace(br))
	if b == "" || b == "main" || b == "master" || b == "trunk" {
		return true
	}
	if def, ok := originDefaultBranch(dir); ok && strings.EqualFold(def, b) {
		return true
	}
	return false
}

// stageWorktreeRoot resolves the git worktree top-level directory for dir,
// falling back to dir when outside a git repo (2525.14).
func stageWorktreeRoot(dir string) string {
	if dir == "" {
		return ""
	}
	if out, err := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel").Output(); err == nil { // #nosec G204 -- fixed git subcommand
		if top := strings.TrimSpace(string(out)); top != "" {
			return top
		}
	}
	return dir
}

// stageBranchHead is the commit dir's local branch points at, "" when there is
// no such branch to compare the forge's with.
func stageBranchHead(dir, branch string) string {
	if dir == "" {
		return ""
	}
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch).Output() // #nosec G204 -- fixed git subcommand
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// stageGitPush pushes a non-default feature branch to origin before diff-based
// stage review so the independent branch audit sees the latest commits (2465.5).
// Replaced in unit tests.
var stageGitPush = defaultStageGitPush

func defaultStageGitPush(dir, branch string) error {
	if dir == "" || isDefaultStageBranch(dir, branch) {
		return nil
	}
	// Only push when origin remote exists and we can positively verify its
	// default branch does not match branch (fail closed if origin HEAD is
	// unknown so custom default branches are never pushed unreviewed, 2542.2).
	if err := exec.Command("git", "-C", dir, "remote", "get-url", "origin").Run(); err != nil { // #nosec G204 -- fixed git subcommand
		return nil
	}
	def, ok := originDefaultBranch(dir)
	if !ok {
		fmt.Fprintf(os.Stderr, "wp: not pushing %s: origin's default branch couldn't be read; push it yourself if the submission is refused\n", branch)
		return nil
	}
	if strings.EqualFold(def, strings.TrimSpace(branch)) {
		return nil
	}
	needPush := false
	// Check if origin/<branch> exists; if not, push it.
	if err := exec.Command("git", "-C", dir, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+branch).Run(); err != nil { // #nosec G204 -- fixed git subcommand
		needPush = true
	} else if out, err := exec.Command("git", "-C", dir, "rev-list", "--count", "refs/remotes/origin/"+branch+"..HEAD").Output(); err == nil && strings.TrimSpace(string(out)) != "0" { // #nosec G204 -- fixed git subcommand
		needPush = true
	}
	if !needPush {
		return nil
	}
	out, err := exec.Command("git", "-C", dir, "push", "--set-upstream", "origin", branch).CombinedOutput() // #nosec G204 -- fixed git subcommand
	if err != nil {
		return fmt.Errorf("git push origin %s failed: %s (push the branch yourself or re-run with --no-push if already pushed: %w)", branch, strings.TrimSpace(string(out)), err)
	}
	return nil
}

func cmdStageStatus(c *cli, args []string) error {
	fs := c.flags()
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return c.usage("wp stage status KEY")
	}
	proj, key, err := stageProjectKey(pos[0])
	if err != nil {
		return c.usage("%v", err)
	}
	raw, err := c.call("GET", fmt.Sprintf("/api/v1/projects/%s/issues/%s/stages", esc(proj), esc(key)), nil)
	if err != nil {
		return err
	}
	var resp struct {
		Stages []core.StructuredStageRun `json:"stages"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return err
	}
	return c.emit(raw, func() string {
		if len(resp.Stages) == 0 {
			return fmt.Sprintf("%s: no structured workflow stages active (ship directly with `wp ship %s` or start one with `wp stage start %s`).", key, key, key)
		}
		var b strings.Builder
		fmt.Fprintf(&b, "%s structured stages (%d):\n", key, len(resp.Stages))
		for _, st := range resp.Stages {
			extra := ""
			if st.ReviewRound > 0 {
				extra = fmt.Sprintf(" round %d/%d", st.ReviewRound, st.MaxRounds)
			}
			if st.AuditID != nil && *st.AuditID > 0 {
				extra += fmt.Sprintf(" audit #%d", *st.AuditID)
			}
			if st.Branch != "" {
				extra += " branch:" + st.Branch
			}
			fmt.Fprintf(&b, "  %d. %-16s [%s]%s\n", st.StageIndex+1, st.StageName, st.State, extra)
			if st.LastSummary != "" {
				fmt.Fprintf(&b, "     %s\n", st.LastSummary)
			}
			if st.State == stages.StateRevising {
				for i := len(st.Reflexion) - 1; i >= 0; i-- {
					if st.Reflexion[i].Kind == stages.ReflexionKindArbiterWait || len(st.Reflexion[i].Notes) == 0 {
						continue
					}
					fmt.Fprintf(&b, "     Revision feedback:\n")
					for _, note := range st.Reflexion[i].Notes {
						fmt.Fprintf(&b, "       - %s\n", note)
					}
					break
				}
			}
		}
		if guide := stages.StatusGuidance(resp.Stages, key); guide != "" {
			fmt.Fprintf(&b, "%s\n", guide)
		}
		return b.String()
	})
}

func cmdStageStart(c *cli, args []string) error {
	fs := c.flags()
	repo := fs.String("repo", "", "repository override `OWNER/NAME`")
	branch := fs.String("branch", "", "git `BRANCH` for stage continuity")
	worktree := fs.String("worktree", "", "git worktree `PATH` for stage continuity")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return c.usage("wp stage start KEY [--repo OWNER/REPO]")
	}
	proj, key, err := stageProjectKey(pos[0])
	if err != nil {
		return c.usage("%v", err)
	}
	r, br, wt := *repo, *branch, *worktree
	if dir, derr := os.Getwd(); derr == nil {
		gr, gb, _ := gitInfo(dir)
		if r == "" {
			r = gr
		}
		if br == "" {
			br = gb
		}
		if wt == "" {
			wt = stageWorktreeRoot(dir)
		}
	}
	body := map[string]any{"repo": r, "branch": br, "worktree": wt}
	raw, err := c.call("POST", fmt.Sprintf("/api/v1/projects/%s/issues/%s/stages/start", esc(proj), esc(key)), body)
	if err != nil {
		return err
	}
	var resp struct {
		Stages []core.StructuredStageRun `json:"stages"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return err
	}
	return c.emit(raw, func() string {
		if len(resp.Stages) == 0 {
			return fmt.Sprintf("No structured stages were created for %s.", key)
		}
		first := resp.Stages[0]
		// A blind workflow shows an agent one stage, not how many there are.
		if len(resp.Stages) == 1 && first.Blind {
			return fmt.Sprintf("Started structured workflow on %s; active stage: %s [%s].", key, first.StageName, first.State)
		}
		return fmt.Sprintf("Started structured workflow on %s (%d stages); active stage: %s [%s].", key, len(resp.Stages), first.StageName, first.State)
	})
}

func cmdStageDone(c *cli, args []string) error {
	fs := c.flags()
	msg := fs.String("m", "", "brief `SUMMARY` of what this stage completed")
	planFile := fs.String("plan", "", "`PATH` of a plan markdown file to attach for non-diff plan review")
	artifact := fs.String("artifact", "", "`REF`: plan page key, commit SHA, or artifact reference")
	repo := fs.String("repo", "", "repository `OWNER/NAME`")
	branch := fs.String("branch", "", "git `BRANCH` carrying this stage's commits")
	worktree := fs.String("worktree", "", "git worktree `DIR`")
	redTests := fs.Bool("red-tests", false, "mark failing TDD tests as verified red before implementation")
	noCodeChange := fs.Bool("no-code-change", false, "submit a stage with no code diff (requires rationale in -m)")
	noPush := fs.Bool("no-push", false, "skip automatically pushing the feature branch to origin")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return c.usage("wp stage done KEY [-m SUMMARY]")
	}
	proj, key, err := stageProjectKey(pos[0])
	if err != nil {
		return c.usage("%v", err)
	}
	var planText string
	if p := strings.TrimSpace(*planFile); p != "" {
		b, rerr := os.ReadFile(p) // #nosec G304 -- user-supplied plan file path
		if rerr != nil {
			return fmt.Errorf("read --plan file %q: %w", p, rerr)
		}
		if len(b) > 64*1024 {
			return fmt.Errorf("plan file %q is %d bytes (max 65536 bytes); shorten or split the plan before submitting", p, len(b))
		}
		planText = string(b)
	}
	r, br, wt := *repo, *branch, *worktree
	localBranch := ""
	if dir, derr := os.Getwd(); derr == nil {
		gr, gb, _ := gitInfo(dir)
		localBranch = gb
		if r == "" {
			r = gr
		}
		if br == "" {
			br = gb
		}
		if wt == "" {
			wt = stageWorktreeRoot(dir)
		}
	}
	// Automatically push local feature-branch commits before launching diff-based
	// review so the independent branch audit sees the current HEAD (2465.5, 2525.3, 2525.11).
	headSHA := ""
	if !*noCodeChange && planText == "" && br != "" && !isDefaultStageBranch(wt, br) {
		if !*noPush {
			if localBranch == "" || br == localBranch {
				if err := stageGitPush(wt, br); err != nil {
					return err
				}
			} else {
				fmt.Fprintf(os.Stderr, "wp: not pushing %s: it isn't the branch checked out here (%s)\n", br, localBranch)
			}
		}
		// The server refuses the review unless origin's branch is here.
		headSHA = stageBranchHead(wt, br)
	}
	in := core.StageFinishInput{
		Repo:         r,
		Branch:       br,
		Worktree:     wt,
		ArtifactRef:  *artifact,
		PlanText:     planText,
		Summary:      *msg,
		RedTestsOK:   *redTests,
		NoCodeChange: *noCodeChange,
		HeadSHA:      headSHA,
	}
	raw, err := c.call("POST", fmt.Sprintf("/api/v1/projects/%s/issues/%s/stages/finish", esc(proj), esc(key)), in)
	if err != nil {
		return err
	}
	var res core.StageFinishResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return err
	}
	return c.emit(raw, func() string { return res.Message })
}

func cmdStageAbort(c *cli, args []string) error {
	fs := c.flags()
	reason := fs.String("m", "", "`REASON` for aborting the structured workflow")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return c.usage("wp stage abort KEY [-m REASON]")
	}
	proj, key, err := stageProjectKey(pos[0])
	if err != nil {
		return c.usage("%v", err)
	}
	raw, err := c.call("POST", fmt.Sprintf("/api/v1/projects/%s/issues/%s/stages/abort", esc(proj), esc(key)), map[string]any{"reason": *reason})
	if err != nil {
		return err
	}
	var res core.StageAbortResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return err
	}
	return c.emit(raw, func() string { return res.Message })
}

func cmdStageSettle(c *cli, args []string) error {
	fs := c.flags()
	var findings listFlag
	fs.Var(&findings, "finding", "review `FINDING` (repeatable; omit to pass)")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return c.usage("wp stage settle KEY [--finding TEXT ...]")
	}
	proj, key, err := stageProjectKey(pos[0])
	if err != nil {
		return c.usage("%v", err)
	}
	raw, err := c.call("POST", fmt.Sprintf("/api/v1/projects/%s/issues/%s/stages/settle", esc(proj), esc(key)), map[string]any{"findings": []string(findings)})
	if err != nil {
		return err
	}
	var res core.StageFinishResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return err
	}
	return c.emit(raw, func() string { return res.Message })
}

func cmdStageEval(c *cli, args []string) error {
	fs := c.flags()
	repo := fs.String("repo", "", "repository `OWNER/NAME`")
	override := fs.String("override", "", "explicit `OVERRIDE` (oneshot or structured)")
	record := fs.Bool("record", false, "record this decision in strategy telemetry")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return c.usage("wp stage eval KEY [--repo OWNER/REPO]")
	}
	proj, key, err := stageProjectKey(pos[0])
	if err != nil {
		return c.usage("%v", err)
	}
	body := map[string]any{"repo": *repo, "override": *override, "record": *record}
	raw, err := c.call("POST", fmt.Sprintf("/api/v1/projects/%s/issues/%s/stages/evaluate", esc(proj), esc(key)), body)
	if err != nil {
		return err
	}
	var dec core.StrategyDecision
	if err := json.Unmarshal(raw, &dec); err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var b strings.Builder
		fmt.Fprintf(&b, "%s: strategy=%s risk_score=%.1f", dec.IssueKey, dec.Strategy, dec.RiskScore)
		if dec.OverrideBy != "" {
			fmt.Fprintf(&b, " override_by=%s", dec.OverrideBy)
		}
		b.WriteByte('\n')
		for _, r := range dec.Reasons {
			fmt.Fprintf(&b, "  - %s\n", r)
		}
		if len(dec.Stages) > 0 {
			names := make([]string, len(dec.Stages))
			for i, st := range dec.Stages {
				names[i] = st.ID
			}
			fmt.Fprintf(&b, "  stages: %s\n", strings.Join(names, " -> "))
		}
		return b.String()
	})
}

func cmdStageConfig(c *cli, args []string) error {
	if len(args) > 0 && args[0] == "set" {
		return cmdStageConfigSet(c, args[1:])
	}
	if len(args) > 0 && args[0] == "reset" {
		return cmdStageConfigReset(c, args[1:])
	}
	fs := c.flags()
	repo := fs.String("repo", "", "repository `OWNER/NAME`")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return c.usage("wp stage config <PROJECT|set PROJECT|reset PROJECT> [--repo OWNER/REPO]")
	}
	q := ""
	if *repo != "" {
		q = "?repo=" + url.QueryEscape(*repo)
	}
	raw, err := c.call("GET", fmt.Sprintf("/api/v1/projects/%s/structured/config%s", esc(pos[0]), q), nil)
	if err != nil {
		return err
	}
	var cfg core.ResolvedStructuredConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return err
	}
	return c.emit(raw, func() string { return formatStageConfig(cfg) })
}

func cmdStageConfigSet(c *cli, args []string) error {
	fs := c.flags()
	repo := fs.String("repo", "", "repository `OWNER/NAME`")
	mode := fs.String("mode", "", "strategy `MODE`: adaptive, oneshot, or structured")
	threshold := fs.Float64("threshold", -1, "risk score threshold for adaptive escalation (up to 50; 0 means the default 4.0)")
	matchQuery := fs.String("match-query", "", "optional `WQL` rule to escalate matching issues")
	setMatchQuery := fs.Bool("clear-match-query", false, "clear the WQL match_query rule")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return c.usage("wp stage config set PROJECT [--repo OWNER/REPO] [--mode adaptive|oneshot|structured] [--threshold N]")
	}
	q := ""
	if *repo != "" {
		q = "?repo=" + url.QueryEscape(*repo)
	}
	curRaw, err := c.call("GET", fmt.Sprintf("/api/v1/projects/%s/structured/config%s", esc(pos[0]), q), nil)
	if err != nil {
		return err
	}
	var cur core.ResolvedStructuredConfig
	if err := json.Unmarshal(curRaw, &cur); err != nil {
		return err
	}
	cfg := cur.Config
	if *mode != "" {
		cfg.Mode = *mode
	}
	if *threshold >= 0 {
		cfg.RiskThreshold = *threshold
	}
	if *setMatchQuery {
		cfg.MatchQuery = ""
	} else if *matchQuery != "" {
		cfg.MatchQuery = *matchQuery
	}
	putURL := fmt.Sprintf("/api/v1/projects/%s/structured/config", esc(pos[0]))
	if *repo != "" {
		putURL += "?repo=" + url.QueryEscape(*repo)
	}
	// Pass expected_version only when updating an existing record at the same scope.
	var expected *int
	sameScope := (*repo == "" && cur.Source == "project") || (*repo != "" && cur.Source == "repo")
	if sameScope && cur.Version > 0 {
		v := cur.Version
		expected = &v
	}
	raw, err := c.call("PUT", putURL, core.SaveStructuredConfigIn{
		ExpectedVersion: expected,
		Config:          cfg,
	})
	if err != nil {
		return err
	}
	var saved core.ResolvedStructuredConfig
	if err := json.Unmarshal(raw, &saved); err != nil {
		return err
	}
	return c.emit(raw, func() string { return "Updated " + formatStageConfig(saved) })
}

func cmdStageConfigReset(c *cli, args []string) error {
	fs := c.flags()
	repo := fs.String("repo", "", "repository `OWNER/NAME`")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return c.usage("wp stage config reset PROJECT [--repo OWNER/REPO]")
	}
	q := ""
	if *repo != "" {
		q = "?repo=" + url.QueryEscape(*repo)
	}
	raw, err := c.call("DELETE", fmt.Sprintf("/api/v1/projects/%s/structured/config%s", esc(pos[0]), q), nil)
	if err != nil {
		return err
	}
	var cfg core.ResolvedStructuredConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return err
	}
	return c.emit(raw, func() string { return "Reset to " + formatStageConfig(cfg) })
}

func formatStageConfig(cfg core.ResolvedStructuredConfig) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Structured config (source=%s version=%d mode=%s threshold=%.1f):\n", cfg.Source, cfg.Version, cfg.Config.Mode, cfg.Config.RiskThreshold)
	for i, st := range cfg.Config.Stages {
		status := "enabled"
		if !st.Enabled {
			status = "disabled"
		}
		fmt.Fprintf(&b, "  %d. %-14s %-8s fresh=%v blind=%v review=%v(max=%d first=%s)\n",
			i+1, st.ID, status, st.FreshSession, st.Blind, st.ReviewEnabled, st.MaxReviewRounds, cmpStr(st.FirstReviewModel, "auto"))
	}
	return b.String()
}

func cmdStageStats(c *cli, args []string) error {
	fs := c.flags()
	repo := fs.String("repo", "", "repository `OWNER/NAME`")
	days := fs.Int("days", 30, "lookback window in days")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return c.usage("wp stage stats PROJECT [--days N]")
	}
	q := fmt.Sprintf("?days=%d", *days)
	if *repo != "" {
		q += "&repo=" + url.QueryEscape(*repo)
	}
	raw, err := c.call("GET", fmt.Sprintf("/api/v1/projects/%s/structured/outcomes%s", esc(pos[0]), q), nil)
	if err != nil {
		return err
	}
	var rep core.StrategyOutcomeReport
	if err := json.Unmarshal(raw, &rep); err != nil {
		return err
	}
	return c.emit(raw, func() string {
		if rep.Total == 0 {
			return fmt.Sprintf("No strategy decisions recorded in the last %d days.", rep.Days)
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Strategy outcomes (last %d days, total=%d):\n", rep.Days, rep.Total)
		for _, bk := range rep.Buckets {
			fmt.Fprintf(&b, "  %-11s total=%d shipped=%d failed=%d aborted=%d released=%d in_flight=%d ship_rate=%.0f%% avg_risk=%.1f avg_rounds=%.1f findings=%d\n",
				bk.Strategy, bk.Total, bk.Shipped, bk.Failed, bk.Aborted, bk.Released, bk.InFlight, bk.ShipRate*100, bk.AvgRiskScore, bk.AvgReviewRounds, bk.TotalFindings)
		}
		return b.String()
	})
}

// tidyActiveStage queries Waypoint once for active structured stage worktrees
// and returns a matcher used by tidyScan so clean-session stage worktrees and
// branches are never removed while a stage is working, reviewing, or revising (H8).
// Fails closed when Waypoint is configured and the API call fails (2465.29).
func (c *cli) tidyActiveStage() func(path, branch string) string {
	var resp struct {
		Worktrees []core.ActiveStageWorktree `json:"worktrees"`
	}
	if err := c.do("GET", "/api/v1/stages/active", nil, &resp); err != nil {
		if c.server() != "" {
			return func(_, _ string) string {
				return "cannot verify active structured stages (Waypoint API unreachable); keeping worktree"
			}
		}
		return nil
	}
	if len(resp.Worktrees) == 0 {
		return nil
	}
	byPath := map[string]core.ActiveStageWorktree{}
	byBranch := map[string]core.ActiveStageWorktree{}
	for _, w := range resp.Worktrees {
		if w.Worktree != "" {
			byPath[tidyReal(w.Worktree)] = w
		}
		if w.Branch != "" {
			byBranch[w.Branch] = w
		}
	}
	return func(path, branch string) string {
		if path != "" {
			if w, ok := byPath[tidyReal(path)]; ok {
				return fmt.Sprintf("active structured stage %s (%s) for %s", w.StageID, w.State, w.IssueKey)
			}
		}
		if branch != "" {
			if w, ok := byBranch[branch]; ok {
				return fmt.Sprintf("active structured stage %s (%s) for %s", w.StageID, w.State, w.IssueKey)
			}
		}
		return ""
	}
}
