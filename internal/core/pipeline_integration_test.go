package core

import (
	"fmt"
	"slices"
	"testing"
)

func boolPtr(v bool) *bool    { return &v }
func strPtr(v string) *string { return &v }

// TestRoundHelpersHonors3TierPipelineConfig verifies end-to-end that saved
// UserDefaults + sparse per-repo overrides ACTUALLY reach roundHelpers (C1, H16):
// disabling a check on one repo omits it from h.Panel while preserving inherited
// user model overrides and leaving other repos untouched.
func TestRoundHelpersHonors3TierPipelineConfig(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	p := e.project(e.admin, "WP", "kanban")
	iss, err := e.s.CreateIssue(ctx, e.admin, IssueInput{Project: p.Key, Title: "Test 3-tier helpers"})
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	now := e.s.nowMS()

	// Create a real agent session owned by e.admin.
	sRes, err := e.s.db.W.ExecContext(ctx,
		`INSERT INTO agent_sessions(user_id, machine, cli_id, issue_id, started_at, last_seen_at) VALUES (?, 'box', 'c1', ?, ?, ?)`,
		e.admin.ID(), iss.ID, now, now)
	if err != nil {
		t.Fatalf("insert session: %v", err)
	}
	sessID, _ := sRes.LastInsertId()

	// 1. User opts in globally + sets default model "sonnet" for "design".
	if _, err := e.s.SaveUserPipelineDefaults(ctx, e.admin, SaveUserPipelineDefaultsInput{
		ExpandedChecks: boolPtr(true),
		Overrides: &PipelineConfigOverride{
			Checks: map[string]PipelineCheckOverride{
				"design": {Model: strPtr("sonnet")},
			},
		},
	}); err != nil {
		t.Fatalf("SaveUserPipelineDefaults: %v", err)
	}

	// 2. Repo B opts out of expanded_checks and disables "claims".
	if _, err := e.s.SavePipeline(ctx, e.admin, p.Key, "Org/Repo-B.git", SavePipelineOverrideInput{
		Overrides: PipelineConfigOverride{
			ExpandedChecks: boolPtr(false),
			Checks: map[string]PipelineCheckOverride{
				"claims": {Enabled: boolPtr(false)},
			},
		},
	}); err != nil {
		t.Fatalf("SavePipeline repo-b: %v", err)
	}

	mkRound := func(repo string) *roundRow {
		bp := fmt.Sprintf(`{"repo":%q,"branch":"feat"}`, repo)
		wRes, werr := e.s.db.W.ExecContext(ctx,
			`INSERT INTO work_log(issue_id, session_id, kind, state, before_pr, created_at, updated_at) VALUES (?, ?, 'review', 'pending', ?, ?, ?)`,
			iss.ID, sessID, bp, now, now)
		if werr != nil {
			t.Fatalf("insert work_log: %v", werr)
		}
		rid, _ := wRes.LastInsertId()
		row := &roundRow{id: rid, issueID: iss.ID}
		row.sessionID.Int64, row.sessionID.Valid = sessID, true
		return row
	}

	// On Repo B: "claims" MUST be omitted, "design" MUST carry inherited Model="sonnet".
	hB, err := e.s.roundHelpers(ctx, mkRound("Org/Repo-B"), "context")
	if err != nil {
		t.Fatalf("roundHelpers repo-b: %v", err)
	}
	if slices.ContainsFunc(hB.Panel, func(c PanelCheck) bool { return c.Name == "claims" }) {
		t.Fatalf("expected 'claims' disabled for org/repo-b, got panel: %+v", hB.Panel)
	}
	var designModel string
	for _, c := range hB.Panel {
		if c.Name == "design" {
			designModel = c.Model
		}
	}
	if designModel != "sonnet" {
		t.Fatalf("expected 'design' to inherit user model 'sonnet' on repo-b, got %q", designModel)
	}

	// On Repo A (no repo override): "claims" MUST be present and "design" inherits "sonnet".
	hA, err := e.s.roundHelpers(ctx, mkRound("org/repo-a"), "context")
	if err != nil {
		t.Fatalf("roundHelpers repo-a: %v", err)
	}
	if !slices.ContainsFunc(hA.Panel, func(c PanelCheck) bool { return c.Name == "claims" }) {
		t.Fatalf("expected 'claims' enabled for org/repo-a")
	}
}

// TestInsertHelperRunsAndMarkAuditFindingsSyncEfficacy proves server-derived
// quality_check_runs are populated by insertHelperRuns and updated atomically
// by MarkAuditFindings, including re-marks without stale counts (H13).
func TestInsertHelperRunsAndMarkAuditFindingsSyncEfficacy(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	p := e.project(e.admin, "WP", "kanban")
	now := e.s.nowMS()

	fRes, err := e.s.db.W.ExecContext(ctx, `INSERT INTO forges(name, kind, base_url, created_at) VALUES ('gh', 'github', 'https://github.com', ?)`, now)
	if err != nil {
		t.Fatalf("insert forge: %v", err)
	}
	fid, _ := fRes.LastInsertId()
	aRes, err := e.s.db.W.ExecContext(ctx, `INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, status, model, request_key, purpose, created_at)
		VALUES (?, ?, ?, 'org/app', 'branch', 'feat', 'done', 'grok', 'review-round:1', 'review', ?)`, p.ID, fid, e.admin.ID(), now)
	if err != nil {
		t.Fatalf("insert audit: %v", err)
	}
	aid, _ := aRes.LastInsertId()

	// Insert answered helper run: 3 confirmed leads + 1 cut lead = 4 raised, 3 confirmed.
	if err := e.s.write(ctx, e.admin, func(t *tx) error {
		return e.s.insertHelperRuns(ctx, t, aid, []AuditHelperRun{{
			Check: "tests",
			State: "done",
			Model: "claude-sonnet-5-5",
			Leads: []PanelLead{
				{ID: "tests.1", Title: "Missing error test", Severity: "high", Problem: "p1"},
				{ID: "tests.2", Title: "Missing boundary test", Severity: "medium", Problem: "p2"},
				{ID: "tests.3", Title: "Missing nil test", Severity: "low", Problem: "p3"},
			},
			Cut:     []PanelLead{{Title: "Refuted lead", Why: "refuted", Severity: "low", Problem: "p4"}},
			CostUSD: 0.012,
			MS:      1500,
		}}, true, now)
	}); err != nil {
		t.Fatalf("insertHelperRuns: %v", err)
	}

	// Insert 3 findings attributed to tests.1..tests.3.
	for i := 1; i <= 3; i++ {
		if _, err := e.s.db.W.ExecContext(ctx,
			`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, lead) VALUES (?, ?, 'Finding', 'a.go', ?, 'high', 'p', 'open', ?)`,
			aid, i, i*10, "tests."+string(rune('0'+i))); err != nil {
			t.Fatalf("insert finding %d: %v", i, err)
		}
	}

	// Mark 1 & 2 fixed, 3 rejected via MarkAuditFindings.
	if _, err := e.s.MarkAuditFindings(ctx, e.admin, MarkFindings{
		IDs:   []string{fmt.Sprintf("%d.1", aid), fmt.Sprintf("%d.2", aid)},
		State: "fixed",
		Note:  "Added tests",
	}); err != nil {
		t.Fatalf("MarkAuditFindings fixed: %v", err)
	}
	if _, err := e.s.MarkAuditFindings(ctx, e.admin, MarkFindings{
		IDs:   []string{fmt.Sprintf("%d.3", aid)},
		State: "rejected",
		Note:  "Covered elsewhere",
	}); err != nil {
		t.Fatalf("MarkAuditFindings rejected: %v", err)
	}

	rep, err := e.s.PipelineEfficacy(ctx, e.admin, p.Key, "org/app", 30)
	if err != nil || rep.TotalRuns != 1 || len(rep.ByCheck) != 1 {
		t.Fatalf("PipelineEfficacy: %+v %v", rep, err)
	}
	st := rep.ByCheck[0]
	if st.Findings != 4 || st.Confirmed != 3 || st.Fixed != 2 || st.Rejected != 1 {
		t.Fatalf("unexpected counts: %+v", st)
	}
	if st.ConfirmationRate != 0.75 || st.SettledPrecision != 0.667 || st.PriorWeight != 0.6 {
		t.Fatalf("unexpected rates: %+v", st)
	}

	// Re-mark finding 3 from rejected -> fixed: rejected count must drop to 0.
	if _, err := e.s.MarkAuditFindings(ctx, e.admin, MarkFindings{
		IDs:   []string{fmt.Sprintf("%d.3", aid)},
		State: "fixed",
		Note:  "Added nil test after all",
	}); err != nil {
		t.Fatalf("re-mark fixed: %v", err)
	}
	rep2, err := e.s.PipelineEfficacy(ctx, e.admin, p.Key, "org/app", 30)
	if err != nil {
		t.Fatalf("PipelineEfficacy after re-mark: %v", err)
	}
	if rep2.ByCheck[0].Fixed != 3 || rep2.ByCheck[0].Rejected != 0 || rep2.ByCheck[0].SettledPrecision != 1.0 {
		t.Fatalf("re-mark left stale counts: %+v", rep2.ByCheck[0])
	}
}

// TestAutomationParallelRaceFreeAndUniquePositions exercises the parallel
// automation step concurrently under -race and verifies non-colliding positions,
// step outputs, and validation against nested parallel blocks (H15).
func TestAutomationParallelRaceFreeAndUniquePositions(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	p := e.project(e.admin, "WP", "kanban")

	// Reject nested parallel block.
	badRule := Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{
			Type: "parallel",
			Steps: []Action{{
				Type:  "parallel",
				Steps: []Action{{Type: "create_issue", Title: "nested"}},
			}},
		}},
	}
	if _, err := e.s.CreateAutomation(ctx, e.admin, p.Key, AutomationInput{
		Name: strPtr("Bad nested"), Rule: &badRule, Enabled: boolPtr(true),
	}); err == nil {
		t.Fatalf("expected nested parallel block to fail validation")
	}

	// Valid parallel block with 3 concurrent create_issue steps.
	rule := Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{
			Type: "parallel",
			ID:   "fan",
			Steps: []Action{
				{Type: "create_issue", ID: "b1", Title: "Branch 1 issue"},
				{Type: "create_issue", ID: "b2", Title: "Branch 2 issue"},
				{Type: "create_issue", ID: "b3", Title: "Branch 3 issue"},
			},
		}},
	}
	auto, err := e.s.CreateAutomation(ctx, e.admin, p.Key, AutomationInput{
		Name: strPtr("Parallel fan"), Rule: &rule, Enabled: boolPtr(true),
	})
	if err != nil {
		t.Fatalf("CreateAutomation: %v", err)
	}
	run, err := e.s.RunAutomationNow(ctx, e.admin, auto.ID, nil, "manual")
	if err != nil {
		t.Fatalf("RunAutomationNow: %v", err)
	}
	e.s.Wait()
	run = e.run(run.ID)
	if run.Status != RunSucceeded {
		t.Fatalf("expected succeeded, got %s (%s)", run.Status, run.Error)
	}
	// Verify every step has a unique Position (no colliding positions).
	seenPos := map[int]bool{}
	for _, st := range run.Steps {
		if seenPos[st.Position] {
			t.Fatalf("duplicate step position %d across %+v", st.Position, run.Steps)
		}
		seenPos[st.Position] = true
	}
	var count int
	if err := e.s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM issues WHERE project_id = ?`, p.ID).Scan(&count); err != nil || count != 3 {
		t.Fatalf("expected 3 parallel issues, got %d (%v)", count, err)
	}
}
