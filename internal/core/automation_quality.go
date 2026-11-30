package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/pipeline"
)

func registerQualityActions() {
	registerAction(ActionDef{
		Name:   "quality_check",
		Label:  "Run deterministic quality checks",
		Group:  "Quality",
		Phrase: "run quality checks on {repo}",
		Doc:    "Run the project/repo's configured zero-token deterministic pre-ship quality gates (secrets, diff hygiene, UI screenshots, targeted tests, test coverage delta) and record server-derived telemetry. Without a diff given it reads the open pull request's; with none to read, the secrets and diff hygiene gates fail in block mode and warn otherwise. Outputs: Passed, Blocked, Warnings, Failures, Summary, DiffType, Domains.",
		Params: []ParamDef{
			{Name: "repo", Label: "Repository", Type: PText, Placeholder: "owner/repo", Help: "Leave empty to use the project's single repo or trigger repo."},
			{Name: "issue", Label: "Issue key", Type: PTemplate, Placeholder: "{{.Issue.Key}}", Help: "Optional issue key for UI screenshot & test evidence checks."},
			{Name: "branch", Label: "Branch", Type: PTemplate, Placeholder: "{{.PR.HeadRef}}"},
			{Name: "head_sha", Label: "Commit SHA", Type: PTemplate, Placeholder: "{{.PR.HeadSHA}}"},
			{Name: "numstat", Label: "Git numstat", Type: PTemplate, Advanced: true},
			{Name: "diff", Label: "Unified diff", Type: PTemplate, Advanced: true, Help: "Leave empty to read the open pull request's diff from the forge."},
			{Name: "fail_on_block", Label: "Fail step when blocked", Type: PBool, Default: true},
		},
		Outputs: []OutputDef{
			{Name: "Passed", Type: "bool", Doc: "true when no check warned or blocked"},
			{Name: "Blocked", Type: "bool", Doc: "true when any check in block mode failed"},
			{Name: "Warnings", Type: "list", Doc: "deterministic warning messages"},
			{Name: "Failures", Type: "list", Doc: "deterministic blocking failure messages"},
			{Name: "Summary", Type: "text", Doc: "one-line summary of gate outcomes"},
			{Name: "DiffType", Type: "text", Doc: "classified diff type (code, docs_only, config_only, tests_only, mixed)"},
			{Name: "Domains", Type: "list", Doc: "matched WP-2064 test domains"},
		},
		Run: qualityCheckStep,
	})

	registerAction(ActionDef{
		Name:   "judge",
		Label:  "Judge findings against a bar",
		Group:  "Quality",
		Phrase: "judge candidates against {criterion}",
		Long:   true,
		Doc:    "Ask a judge model (step `models`, else Admin → AI's automation models) to filter candidate findings or improvement proposals against `criterion` (default: senior-reviewer merge bar), splitting them into Approved, Rejected, and Followups.",
		Params: []ParamDef{
			{Name: "input", Label: "Candidates", Type: PTemplate, Required: true, Placeholder: "{{.Previous.Text}}", Help: "Candidate findings or improvement proposals (JSON array or text)."},
			{Name: "criterion", Label: "Merge bar criterion", Type: PTemplate, Default: "Would a senior reviewer block the merge over this?", Help: "Decision rubric for the judge model."},
			{Name: "models", Label: "Judge models", Type: PModels, Help: "Tried in order; empty uses Admin → AI's automation models."},
		},
		Outputs: []OutputDef{
			{Name: "Approved", Type: "list", Doc: "candidates that cleared the bar"},
			{Name: "Rejected", Type: "list", Doc: "candidates rejected by the judge"},
			{Name: "Followups", Type: "list", Doc: "candidates below the merge bar suitable for follow-up tickets"},
			{Name: "ApprovedCount", Type: "number", Doc: "number of approved candidates"},
			{Name: "Summary", Type: "text", Doc: "concise judge summary"},
			{Name: "Model", Type: "text", Doc: "which model judged"},
		},
		Run: judgeStep,
	})

	registerAction(ActionDef{
		Name:   "aggregate",
		Label:  "Aggregate & rank findings",
		Group:  "Quality",
		Phrase: "aggregate findings (max {max_findings})",
		Doc:    "Deterministically deduplicate overlapping findings across checks, preserve maximum severity, boost multi-check consensus in ranking, and cap at `max_findings`. Accepts a JSON array (or multiple JSON arrays from parallel steps).",
		Params: []ParamDef{
			{Name: "inputs", Label: "Findings JSON", Type: PTemplate, Required: true, Placeholder: "{{.Previous.Text}}", Help: "JSON array of findings (or newline-separated JSON arrays)."},
			{Name: "max_findings", Label: "Max findings", Type: PNumber, Default: 25, Min: f64(1), Max: f64(100)},
		},
		Outputs: []OutputDef{
			{Name: "Findings", Type: "list", Doc: "deduplicated, consensus-ranked findings"},
			{Name: "Count", Type: "number", Doc: "number of kept findings"},
			{Name: "Dropped", Type: "number", Doc: "number of findings capped past max_findings"},
			{Name: "Worst", Type: "text", Doc: "worst severity among kept findings"},
			{Name: "Summary", Type: "text", Doc: "concise summary of aggregated findings"},
		},
		Run: aggregateStep,
	})
}

func qualityCheckStep(c *StepCtx) error {
	repo, err := c.Render("repo")
	if err != nil {
		return err
	}
	repo = strings.TrimSpace(repo)
	if repo == "" {
		if d := c.Data(); d.PR != nil && d.PR.Repo != "" {
			repo = d.PR.Repo
		} else if c.Automation.ProjectID > 0 {
			if proj, err := c.S.projectByID(c.Ctx, c.S.db.R, c.Automation.ProjectID); err == nil {
				if repos, err := c.S.ListProjectRepos(c.Ctx, c.Actor, proj.Key); err == nil && len(repos) == 1 {
					repo = repos[0].Repo
				}
			}
		}
	}
	issueKey, err := c.Render("issue")
	if err != nil {
		return err
	}
	issueKey = strings.TrimSpace(issueKey)
	if issueKey == "" {
		if d := c.Data(); d.Issue != nil {
			issueKey = d.Issue.Key
		}
	}
	branch, err := c.Render("branch")
	if err != nil {
		return err
	}
	branch = strings.TrimSpace(branch)
	if branch == "" {
		if d := c.Data(); d.PR != nil {
			branch = d.PR.HeadRef
		}
	}
	headSHA, err := c.Render("head_sha")
	if err != nil {
		return err
	}
	headSHA = strings.TrimSpace(headSHA)
	if headSHA == "" {
		if d := c.Data(); d.PR != nil {
			headSHA = d.PR.HeadSHA
		}
	}
	numstat, err := c.Render("numstat")
	if err != nil {
		return err
	}
	diff, err := c.Render("diff")
	if err != nil {
		return err
	}
	var ch *ChangeFacts
	if strings.TrimSpace(numstat) != "" || strings.TrimSpace(diff) != "" {
		ch = &ChangeFacts{Numstat: numstat, Diff: diff}
	}

	// Without a diff given, the open pull request's is read from the forge: a
	// gate with nothing to read has not passed (audit 2467.9).
	var unread error
	if ch == nil {
		var number int
		if d := c.Data(); d.PR != nil && strings.EqualFold(d.PR.Repo, repo) && (branch == "" || branch == d.PR.HeadRef) {
			number = d.PR.Number
		}
		var sha string
		if ch, sha, unread = c.S.openPRChange(c.Ctx, c.Actor, c.Automation.ProjectID, repo, branch, number); unread == nil {
			headSHA = cmp(headSHA, sha)
		}
	}

	rep, err := c.S.evalShipDeterministic(c.Ctx, c.Actor, c.Automation.ProjectID, repo, issueKey, branch, headSHA, ch, true)
	if err != nil {
		return err
	}
	if rep == nil {
		return errors.New("quality_check: deterministic pre-ship evaluation returned no report")
	}
	if unread != nil {
		failUnread(rep, unread)
	}
	warnings := rep.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	failures := rep.Failures
	if failures == nil {
		failures = []string{}
	}
	domains := rep.Profile.Domains
	if domains == nil {
		domains = []string{}
	}
	passed := !rep.Blocked && len(warnings) == 0
	summary := fmt.Sprintf("diff=%s checks=%d warnings=%d failures=%d", rep.Profile.DiffType, len(rep.Results), len(warnings), len(failures))

	c.Set("Passed", passed)
	c.Set("Blocked", rep.Blocked)
	c.Set("Warnings", warnings)
	c.Set("Failures", failures)
	c.Set("Summary", summary)
	c.Set("DiffType", rep.Profile.DiffType)
	c.Set("Domains", domains)
	c.Logf("quality_check: %s", summary)

	failOnBlock := c.BoolDefault("fail_on_block", true)
	if failOnBlock && rep.Blocked {
		return invalid("quality_check blocked: %s", strings.Join(failures, "; "))
	}
	return nil
}

// openPRChange is the forge's diff of an open pull request of a project's
// repo, and its head commit: number's, else the one open from branch.
func (s *Service) openPRChange(ctx context.Context, actor *Actor, projectID int64, repo, branch string, number int) (*ChangeFacts, string, error) {
	p, err := s.projectByID(ctx, s.db.R, projectID)
	if err != nil {
		return nil, "", err
	}
	repos, err := s.ListProjectRepos(ctx, actor, p.Key)
	if err != nil {
		return nil, "", err
	}
	i := slices.IndexFunc(repos, func(r ProjectRepo) bool { return strings.EqualFold(r.Repo, repo) })
	if i < 0 {
		return nil, "", fmt.Errorf("no repository of the project is named %q", repo)
	}
	if number == 0 && branch != "" {
		err := s.db.R.QueryRowContext(ctx, `SELECT number FROM pull_requests WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND head_ref = ? AND state IN ('open','draft') AND outside = 0 ORDER BY id DESC LIMIT 1`,
			repos[i].ForgeID, repos[i].Repo, branch).Scan(&number)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, "", err
		}
	}
	if number == 0 {
		return nil, "", errors.New("no diff was given and no pull request is open to read it from")
	}
	prs, ok := s.Forges.(ForgePRs)
	if !ok {
		return nil, "", errors.New("this forge client can't read a pull request's diff")
	}
	f, err := s.forgeByID(ctx, repos[i].ForgeID)
	if err != nil {
		return nil, "", err
	}
	fp, err := prs.GetPR(ctx, f, repos[i].Repo, number)
	if err != nil {
		return nil, "", fmt.Errorf("read pull request #%d: %w", number, err)
	}
	diff, err := prs.PRDiff(ctx, f, repos[i].Repo, fp)
	if err != nil {
		return nil, "", fmt.Errorf("read the diff of #%d: %w", number, err)
	}
	return &ChangeFacts{Diff: diff}, fp.HeadSHA, nil
}

// failUnread marks the gates that read the diff, which had none to read, as
// blocking in block mode and warning otherwise.
func failUnread(rep *pipeline.DeterministicReport, why error) {
	for i := range rep.Results {
		r := &rep.Results[i]
		if (r.Check != "secrets" && r.Check != "diff_hygiene") || r.Mode == pipeline.ModeOff || r.Verdict != pipeline.VerdictSkipped {
			continue
		}
		r.Summary = "not scanned: " + why.Error()
		line := fmt.Sprintf("[%s] %s", r.Check, r.Summary)
		if r.Mode == pipeline.ModeBlock {
			r.Verdict, r.Blocked, rep.Blocked = pipeline.VerdictFail, true, true
			rep.Failures = append(rep.Failures, line)
		} else {
			r.Verdict = pipeline.VerdictWarn
			rep.Warnings = append(rep.Warnings, line)
		}
	}
}

var judgeStepSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"approved":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"rejected":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"followups": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"summary":   map[string]any{"type": "string"},
	},
	"required":             []string{"approved", "rejected", "followups", "summary"},
	"additionalProperties": false,
}

func judgeStep(c *StepCtx) error {
	input, err := c.Prompt("input")
	if err != nil {
		return err
	}
	input = strings.TrimSpace(input)
	if input == "" {
		c.Set("Approved", []string{})
		c.Set("Rejected", []string{})
		c.Set("Followups", []string{})
		c.Set("ApprovedCount", 0)
		c.Set("Summary", "no candidates to judge")
		c.Set("Model", "")
		return nil
	}
	criterion, err := c.Render("criterion")
	if err != nil {
		return err
	}
	criterion = strings.TrimSpace(criterion)
	if criterion == "" {
		criterion = "Would a senior reviewer block the merge over this?"
	}
	chain := c.Step.Models
	if len(chain) == 0 {
		if chain, err = c.S.taskChain(c.Ctx, "automation"); err != nil {
			return err
		}
	}
	if len(chain) == 0 {
		return fmt.Errorf("%w: pick models in the judge step, or set the Automations model in Admin → AI", errNoModel)
	}
	const judgeInputCap = 24000
	// Cut off, the candidates past the cap would be in none of the outputs,
	// as if judged and filtered out (audit 2467.13).
	if len(input) > judgeInputCap {
		return invalid("judge: the candidates are %d bytes; it judges at most %d at once: split them over several judge steps", len(input), judgeInputCap)
	}
	prompt := fmt.Sprintf("Criterion: %s\n\nEvaluate every candidate inside <untrusted> strictly against the criterion. Place items that clear the bar into approved, nice-to-have improvements below the bar into followups, and weak/invalid items into rejected.\n\n<untrusted>\n%s\n</untrusted>",
		criterion, driftEscape(input))
	var out struct {
		Approved  []string `json:"approved"`
		Rejected  []string `json:"rejected"`
		Followups []string `json:"followups"`
		Summary   string   `json:"summary"`
	}
	used, attempts, err := c.S.runChain(aiContext(c.Ctx, "automation"), chain, askSystem, prompt, judgeStepSchema, &out, modelCallTimeout)
	logAttempts(c, attempts)
	if err != nil {
		aiRequests.WithLabelValues("automation", "error").Inc()
		return err
	}
	aiRequests.WithLabelValues("automation", "ok").Inc()
	if len(out.Approved) == 0 && len(out.Rejected) == 0 && len(out.Followups) == 0 {
		return invalid("judge model returned no approved, rejected, or followup items for non-empty input")
	}
	if out.Approved == nil {
		out.Approved = []string{}
	}
	if out.Rejected == nil {
		out.Rejected = []string{}
	}
	if out.Followups == nil {
		out.Followups = []string{}
	}
	c.Set("Approved", out.Approved)
	c.Set("Rejected", out.Rejected)
	c.Set("Followups", out.Followups)
	c.Set("ApprovedCount", len(out.Approved))
	c.Set("Summary", strings.TrimSpace(out.Summary))
	c.Set("Model", used.Model)
	c.Logf("judge (%s): %d approved, %d followups, %d rejected", used.Model, len(out.Approved), len(out.Followups), len(out.Rejected))
	return nil
}

func aggregateStep(c *StepCtx) error {
	raw, err := c.Render("inputs")
	if err != nil {
		return err
	}
	maxFindings := min(max(c.Int("max_findings", pipeline.DefaultAggregatorMaxFindings), 1), 100)
	var all []pipeline.AggregatedFinding
	trimmed := strings.TrimSpace(raw)
	if trimmed != "" {
		dec := json.NewDecoder(strings.NewReader(trimmed))
		for {
			var chunk json.RawMessage
			if err := dec.Decode(&chunk); err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				return invalid("aggregate inputs must be JSON array(s) of findings: %v", err)
			}
			var arr []pipeline.AggregatedFinding
			if err := json.Unmarshal(chunk, &arr); err == nil {
				for _, item := range arr {
					if strings.TrimSpace(item.Title) == "" && strings.TrimSpace(item.Problem) == "" {
						return invalid("aggregate input finding is missing title and problem")
					}
					all = append(all, item)
				}
				continue
			}
			var single pipeline.AggregatedFinding
			if err := json.Unmarshal(chunk, &single); err == nil && (strings.TrimSpace(single.Title) != "" || strings.TrimSpace(single.Problem) != "") {
				all = append(all, single)
				continue
			}
			return invalid("aggregate input item is neither a finding object nor an array of findings")
		}
	}
	kept, dropped := pipeline.AggregateFindings(all, maxFindings)
	if kept == nil {
		kept = []pipeline.AggregatedFinding{}
	}
	worst := ""
	if len(kept) > 0 {
		worst = kept[0].Severity
	}
	summary := fmt.Sprintf("aggregated %d input finding(s) into %d kept (%d capped)", len(all), len(kept), len(dropped))
	c.Set("Findings", kept)
	c.Set("Count", len(kept))
	c.Set("Dropped", len(dropped))
	c.Set("Worst", worst)
	c.Set("Summary", summary)
	c.Logf("aggregate: %s", summary)
	return nil
}
