package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core"
)

var stageCmd = &command{
	name:    "stage",
	group:   "Tasks",
	args:    "<status|start|done|abort|settle|eval|config|stats> ...",
	summary: "manage adaptive blind structured multi-stage workflows",
	about: `Inspect and drive adaptive blind structured multi-stage workflows (WP-2076):
  wp stage status KEY         show structured stage runs for an issue
  wp stage start KEY          start a structured workflow on an issue
  wp stage done KEY [-m ...]  complete the active stage and launch its review
  wp stage abort KEY [-m ...] abort an active structured workflow (person only)
  wp stage settle KEY         manually settle a reviewing stage (person only)
  wp stage eval KEY           evaluate one-shot vs structured strategy for an issue
  wp stage config PROJECT     show structured workflow strategy config
  wp stage stats PROJECT      show measured one-shot vs structured outcomes`,
	examples: []string{
		"wp stage status WP-123",
		`wp stage done WP-123 -m "Plan written and verified against code"`,
		"wp stage eval WP-123",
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
			examples: []string{"wp stage start WP-123 --repo Jess/waypoint"},
			run:      cmdStageStart,
		},
		{
			name:     "done",
			aliases:  []string{"finish"},
			args:     "<KEY> [-m SUMMARY] [--artifact REF] [--repo OWNER/REPO] [--branch BRANCH] [--worktree DIR] [--red-tests]",
			summary:  "complete the active stage and launch its independent adversarial review",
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
			args:     "<PROJECT> [--repo OWNER/REPO]",
			summary:  "show effective structured workflow config for a project or repo",
			examples: []string{"wp stage config WP --repo Jess/waypoint"},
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
			return fmt.Sprintf("%s: no structured workflow stages active.", key)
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
		}
		return b.String()
	})
}

func cmdStageStart(c *cli, args []string) error {
	fs := c.flags()
	repo := fs.String("repo", "", "repository override (OWNER/REPO)")
	branch := fs.String("branch", "", "git branch for stage continuity")
	worktree := fs.String("worktree", "", "git worktree path for stage continuity")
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
			wt = dir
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
		return fmt.Sprintf("Started structured workflow on %s (%d stages); active stage: %s [%s].", key, len(resp.Stages), first.StageName, first.State)
	})
}

func cmdStageDone(c *cli, args []string) error {
	fs := c.flags()
	msg := fs.String("m", "", "brief summary of what this stage completed")
	artifact := fs.String("artifact", "", "plan page key, commit SHA, or artifact reference")
	repo := fs.String("repo", "", "repository slug (OWNER/REPO)")
	branch := fs.String("branch", "", "git branch carrying this stage's commits")
	worktree := fs.String("worktree", "", "git worktree directory")
	redTests := fs.Bool("red-tests", false, "mark failing TDD tests as verified red before implementation")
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
			wt = dir
		}
	}
	in := core.StageFinishInput{
		Repo:        r,
		Branch:      br,
		Worktree:    wt,
		ArtifactRef: *artifact,
		Summary:     *msg,
		RedTestsOK:  *redTests,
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
	reason := fs.String("m", "", "reason for aborting the structured workflow")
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
	fs.Var(&findings, "finding", "review finding (repeatable; omit to pass)")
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
	repo := fs.String("repo", "", "repository slug (OWNER/REPO)")
	override := fs.String("override", "", "explicit override (oneshot or structured)")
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
	fs := c.flags()
	repo := fs.String("repo", "", "repository slug (OWNER/REPO)")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return c.usage("wp stage config PROJECT [--repo OWNER/REPO]")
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
	return c.emit(raw, func() string {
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
	})
}

func cmdStageStats(c *cli, args []string) error {
	fs := c.flags()
	repo := fs.String("repo", "", "repository slug (OWNER/REPO)")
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
func (c *cli) tidyActiveStage() func(path, branch string) string {
	var resp struct {
		Worktrees []core.ActiveStageWorktree `json:"worktrees"`
	}
	if err := c.do("GET", "/api/v1/stages/active", nil, &resp); err != nil || len(resp.Worktrees) == 0 {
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
