package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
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

	// 0. Before opt-in (system default expanded_checks=false): expanded checks MUST be absent.
	mkRound := func(repo string) *roundRow {
		bp := ""
		if repo != "" {
			bp = fmt.Sprintf(`{"repo":%q,"branch":"feat"}`, repo)
		}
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
	hDefault, err := e.s.roundHelpers(ctx, mkRound("org/repo-a"), "context")
	if err != nil {
		t.Fatalf("roundHelpers default: %v", err)
	}
	if slices.ContainsFunc(hDefault.Panel, func(c PanelCheck) bool { return c.Name == "security" }) {
		t.Fatalf("expected expanded check 'security' absent under default expanded_checks=false")
	}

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

	// On Repo B: "claims" AND expanded checks MUST be omitted; "design" inherits Model="sonnet".
	hB, err := e.s.roundHelpers(ctx, mkRound("Org/Repo-B"), "context")
	if err != nil {
		t.Fatalf("roundHelpers repo-b: %v", err)
	}
	if slices.ContainsFunc(hB.Panel, func(c PanelCheck) bool { return c.Name == "claims" }) {
		t.Fatalf("expected 'claims' disabled for org/repo-b, got panel: %+v", hB.Panel)
	}
	if slices.ContainsFunc(hB.Panel, func(c PanelCheck) bool {
		return c.Name == "security" || c.Name == "concurrency" || c.Name == "error_handling"
	}) {
		t.Fatalf("expected expanded checks opted out for org/repo-b, got panel: %+v", hB.Panel)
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

	// On Repo A (no repo override): "claims" AND all 3 expanded checks MUST be present.
	hA, err := e.s.roundHelpers(ctx, mkRound("org/repo-a"), "context")
	if err != nil {
		t.Fatalf("roundHelpers repo-a: %v", err)
	}
	for _, want := range []string{"claims", "security", "concurrency", "error_handling"} {
		if !slices.ContainsFunc(hA.Panel, func(c PanelCheck) bool { return c.Name == want }) {
			t.Fatalf("expected %q enabled for org/repo-a under user opt-in", want)
		}
	}

	// 3. Open-PR round with no before_pr resolves repo from the open PR (org/repo-b),
	// NOT from agent_sessions.repo (org/repo-a) (audit 2383.14).
	if _, err := e.s.db.W.ExecContext(ctx, `UPDATE agent_sessions SET repo = 'org/repo-a' WHERE id = ?`, sessID); err != nil {
		t.Fatalf("set session repo: %v", err)
	}
	fRes, err := e.s.db.W.ExecContext(ctx, `INSERT INTO forges(name, kind, base_url, created_at) VALUES ('gh-open', 'github', 'https://github.com', ?)`, now)
	if err != nil {
		t.Fatalf("insert forge: %v", err)
	}
	fid, _ := fRes.LastInsertId()
	if _, err := e.s.db.W.ExecContext(ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, state, url, head_sha, created_at, updated_at)
		VALUES (?, 'org/repo-b', 42, 'PR in B', 'open', 'https://github.com/org/repo-b/pull/42', 'deadbeef', ?, ?)`, fid, now, now); err != nil {
		t.Fatalf("insert pr: %v", err)
	}
	if _, err := e.s.db.W.ExecContext(ctx, `INSERT INTO external_links(issue_id, kind, url, repo, number, created_at)
		VALUES (?, 'pull', 'https://github.com/org/repo-b/pull/42', 'org/repo-b', 42, ?)`, iss.ID, now); err != nil {
		t.Fatalf("link pr: %v", err)
	}
	hOpenPR, err := e.s.roundHelpers(ctx, mkRound(""), "context")
	if err != nil {
		t.Fatalf("roundHelpers open PR: %v", err)
	}
	if slices.ContainsFunc(hOpenPR.Panel, func(c PanelCheck) bool { return c.Name == "claims" || c.Name == "security" }) {
		t.Fatalf("expected open-PR round to apply org/repo-b opt-out/disable, got panel: %+v", hOpenPR.Panel)
	}

	// 4. Disabling one once-per-run check ('efficacy') must NOT cause 'goals'/'design'
	// to re-run on round 2 (audit 2383.5).
	if _, err := e.s.SavePipeline(ctx, e.admin, p.Key, "", SavePipelineOverrideInput{
		Overrides: PipelineConfigOverride{
			Checks: map[string]PipelineCheckOverride{"efficacy": {Enabled: boolPtr(false)}},
		},
	}); err != nil {
		t.Fatalf("disable efficacy: %v", err)
	}
	arRes, err := e.s.db.W.ExecContext(ctx,
		`INSERT INTO agent_runs(session_id, issue_id, agent, started_at) VALUES (?, ?, 'claude', ?)`,
		sessID, iss.ID, now)
	if err != nil {
		t.Fatalf("insert agent_run: %v", err)
	}
	runID, _ := arRes.LastInsertId()
	w1Res, err := e.s.db.W.ExecContext(ctx,
		`INSERT INTO work_log(issue_id, session_id, run_id, kind, state, before_pr, created_at, updated_at) VALUES (?, ?, ?, 'review', 'done', '{"repo":"org/repo-a"}', ?, ?)`,
		iss.ID, sessID, runID, now, now)
	if err != nil {
		t.Fatalf("insert round 1: %v", err)
	}
	r1ID, _ := w1Res.LastInsertId()
	a1Res, err := e.s.db.W.ExecContext(ctx,
		`INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, status, model, request_key, purpose, created_at) VALUES (?, ?, ?, 'org/repo-a', 'branch', 'feat', 'done', 'grok', ?, 'review', ?)`,
		p.ID, fid, e.admin.ID(), fmt.Sprintf("review-round:%d", r1ID), now)
	if err != nil {
		t.Fatalf("insert audit 1: %v", err)
	}
	a1ID, _ := a1Res.LastInsertId()
	for _, chk := range []string{"goals", "design"} {
		if _, err := e.s.db.W.ExecContext(ctx,
			`INSERT INTO audit_helper_runs(audit_id, check_name, state, answered, created_at) VALUES (?, ?, 'done', 1, ?)`,
			a1ID, chk, now); err != nil {
			t.Fatalf("insert helper %s: %v", chk, err)
		}
	}
	w2Res, err := e.s.db.W.ExecContext(ctx,
		`INSERT INTO work_log(issue_id, session_id, run_id, kind, state, before_pr, created_at, updated_at) VALUES (?, ?, ?, 'review', 'pending', '{"repo":"org/repo-a"}', ?, ?)`,
		iss.ID, sessID, runID, now, now)
	if err != nil {
		t.Fatalf("insert round 2: %v", err)
	}
	r2ID, _ := w2Res.LastInsertId()
	r2 := &roundRow{id: r2ID, issueID: iss.ID}
	r2.runID.Int64, r2.runID.Valid = runID, true
	r2.sessionID.Int64, r2.sessionID.Valid = sessID, true
	hR2, err := e.s.roundHelpers(ctx, r2, "context")
	if err != nil {
		t.Fatalf("roundHelpers round 2: %v", err)
	}
	for _, onceName := range []string{"goals", "design", "efficacy"} {
		if slices.ContainsFunc(hR2.Panel, func(c PanelCheck) bool { return c.Name == onceName }) {
			t.Fatalf("expected once-check %q absent on round 2 when efficacy disabled", onceName)
		}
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
		VALUES (?, ?, ?, 'org/app', 'branch', 'feat', 'done', 'grok', 'review-round:999', 'review', ?)`, p.ID, fid, e.admin.ID(), now)
	if err != nil {
		t.Fatalf("insert audit: %v", err)
	}
	aid, _ := aRes.LastInsertId()

	// Insert answered helper run: 2 confirmed leads + 1 cutJoined confirmed lead
	// + 1 refuted lead + 1 pruned lead = 4 raised (pruned excluded), 3 confirmed (audit 2383.7).
	if err := e.s.write(ctx, e.admin, func(t *tx) error {
		return e.s.insertHelperRuns(ctx, t, aid, []AuditHelperRun{{
			Check: "tests",
			State: "done",
			Model: "claude-sonnet-5-5",
			Leads: []PanelLead{
				{ID: "tests.1", Title: "Missing error test", Severity: "high", Problem: "p1", Confirmed: true},
				{ID: "tests.2", Title: "Missing boundary test", Severity: "medium", Problem: "p2", Confirmed: true},
			},
			Cut: []PanelLead{
				{Title: "Joined lead", Why: "confirmed, the same as R1", Severity: "high", Problem: "p3"},
				{Title: "Refuted lead", Why: "refuted", Severity: "low", Problem: "p4"},
				{Title: "Pruned lead", Why: "pruned", Severity: "low", Problem: "p5"},
			},
			CostUSD: 0.012,
			MS:      1500,
		}}, true, now)
	}); err != nil {
		t.Fatalf("insertHelperRuns: %v", err)
	}

	// Insert 3 findings attributed to tests.1..tests.3 + 1 medium finding for filing check.
	for i := 1; i <= 3; i++ {
		if _, err := e.s.db.W.ExecContext(ctx,
			`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, lead) VALUES (?, ?, 'Finding', 'a.go', ?, 'high', 'p', 'open', ?)`,
			aid, i, i*10, "tests."+string(rune('0'+i))); err != nil {
			t.Fatalf("insert finding %d: %v", i, err)
		}
	}
	if _, err := e.s.db.W.ExecContext(ctx,
		`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, lead) VALUES (?, 4, 'Filed medium', 'a.go', 40, 'medium', 'p', 'open', 'tests.4')`,
		aid); err != nil {
		t.Fatalf("insert finding 4: %v", err)
	}
	followUp, err := e.s.CreateIssue(ctx, e.admin, IssueInput{Project: p.Key, Title: "Follow-up for medium finding"})
	if err != nil {
		t.Fatalf("CreateIssue followUp: %v", err)
	}

	// Mark 1 fixed, 2 confirmed (no issue -> counts as Fixed/held), 3 rejected,
	// and 4 confirmed --issue followUp (filed medium -> excluded from Fixed/Rejected; audit 2383.8).
	if _, err := e.s.MarkAuditFindings(ctx, e.admin, MarkFindings{
		IDs:   []string{fmt.Sprintf("%d.1", aid)},
		State: "fixed",
		Note:  "Added tests",
	}); err != nil {
		t.Fatalf("MarkAuditFindings fixed: %v", err)
	}
	if _, err := e.s.MarkAuditFindings(ctx, e.admin, MarkFindings{
		IDs:   []string{fmt.Sprintf("%d.2", aid)},
		State: "confirmed",
		Note:  "Will fix shortly",
	}); err != nil {
		t.Fatalf("MarkAuditFindings confirmed: %v", err)
	}
	if _, err := e.s.MarkAuditFindings(ctx, e.admin, MarkFindings{
		IDs:   []string{fmt.Sprintf("%d.3", aid)},
		State: "rejected",
		Note:  "Covered elsewhere",
	}); err != nil {
		t.Fatalf("MarkAuditFindings rejected: %v", err)
	}
	if _, err := e.s.MarkAuditFindings(ctx, e.admin, MarkFindings{
		IDs:   []string{fmt.Sprintf("%d.4", aid)},
		State: "confirmed",
		Issue: followUp.Key,
		Note:  "Filed for later",
	}); err != nil {
		t.Fatalf("MarkAuditFindings filed: %v", err)
	}

	rep, err := e.s.PipelineEfficacy(ctx, e.admin, p.Key, "org/app", 30)
	if err != nil || rep.TotalRuns != 1 || len(rep.ByCheck) != 1 {
		t.Fatalf("PipelineEfficacy: %+v %v", rep, err)
	}
	st := rep.ByCheck[0]
	if st.Findings != 4 || st.Confirmed != 3 || st.Fixed != 2 || st.Rejected != 1 {
		t.Fatalf("unexpected counts (filed medium must not inflate Fixed; unfiled confirmed must count): %+v", st)
	}
	if st.ConfirmationRate != 0.75 || st.SettledPrecision != 0.667 || st.PriorWeight != 0.6 {
		t.Fatalf("unexpected rates: %+v", st)
	}

	// reopenUnverified moves rejected high finding 3 back to open and syncs rejected_count -> 0 (audit 2383.16).
	e.s.reopenUnverified(ctx, aid)
	repReopen, err := e.s.PipelineEfficacy(ctx, e.admin, p.Key, "org/app", 30)
	if err != nil {
		t.Fatalf("PipelineEfficacy after reopenUnverified: %v", err)
	}
	if repReopen.ByCheck[0].Fixed != 2 || repReopen.ByCheck[0].Rejected != 0 {
		t.Fatalf("reopenUnverified left stale rejected count: %+v", repReopen.ByCheck[0])
	}

	// Re-mark finding 3 fixed -> Fixed=3, Rejected=0.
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

	// Reused helper run on :sonnet audit must NOT double-count, must preserve model/duration,
	// fold in re-read cost, and link issue_id via request_key (audits 2382.4, 2383.9, 2383.15).
	issReuse, err := e.s.CreateIssue(ctx, e.admin, IssueInput{Project: p.Key, Title: "Reuse test issue"})
	if err != nil {
		t.Fatalf("CreateIssue reuse: %v", err)
	}
	wRes, err := e.s.db.W.ExecContext(ctx,
		`INSERT INTO work_log(issue_id, kind, state, created_at, updated_at) VALUES (?, 'review', 'pending', ?, ?)`,
		issReuse.ID, now, now)
	if err != nil {
		t.Fatalf("insert round for reuse: %v", err)
	}
	roundID, _ := wRes.LastInsertId()
	aUnRes, err := e.s.db.W.ExecContext(ctx, `INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, status, model, request_key, purpose, created_at)
		VALUES (?, ?, ?, 'org/reuse', 'branch', 'feat', 'failed', 'grok', ?, 'review', ?)`,
		p.ID, fid, e.admin.ID(), fmt.Sprintf("review-round:%d", roundID), now)
	if err != nil {
		t.Fatalf("insert unanswered audit: %v", err)
	}
	aUnID, _ := aUnRes.LastInsertId()
	if err := e.s.write(ctx, e.admin, func(t *tx) error {
		return e.s.insertHelperRuns(ctx, t, aUnID, []AuditHelperRun{{
			Check: "security", State: "done", Model: "sonnet", CostUSD: 0.020, MS: 2400, From: "aaa", To: "bbb",
			Leads: []PanelLead{{ID: "security.1", Title: "Missing auth check", Severity: "high", Confirmed: true}},
		}}, false, now)
	}); err != nil {
		t.Fatalf("insert unanswered helper run: %v", err)
	}
	var helperRowID int64
	if err := e.s.db.R.QueryRowContext(ctx, `SELECT id FROM audit_helper_runs WHERE audit_id = ? AND check_name = 'security'`, aUnID).Scan(&helperRowID); err != nil {
		t.Fatalf("read helperRowID: %v", err)
	}
	aSonnetRes, err := e.s.db.W.ExecContext(ctx, `INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, status, model, request_key, purpose, created_at)
		VALUES (?, ?, ?, 'org/reuse', 'branch', 'feat', 'done', 'claude/sonnet', ?, 'review', ?)`,
		p.ID, fid, e.admin.ID(), fmt.Sprintf("review-round:%d:sonnet", roundID), now)
	if err != nil {
		t.Fatalf("insert sonnet audit: %v", err)
	}
	aSonnetID, _ := aSonnetRes.LastInsertId()
	if err := e.s.write(ctx, e.admin, func(t *tx) error {
		return e.s.insertHelperRuns(ctx, t, aSonnetID, []AuditHelperRun{{
			Check: "security", State: "done", Reused: true, Row: helperRowID, CostUSD: 0.002,
			Cut: []PanelLead{{Title: "Joined", Why: "confirmed, same as R1", Severity: "high"}},
		}}, true, now)
	}); err != nil {
		t.Fatalf("insert reused helper run: %v", err)
	}
	reuseRuns, err := e.s.ListCheckRuns(ctx, e.admin, p.Key, issReuse.ID, "", "security", 10)
	if err != nil {
		t.Fatalf("ListPipelineRuns reuse: %v", err)
	}
	if len(reuseRuns) != 1 {
		t.Fatalf("expected exactly 1 mirrored row (no double counting), got %d: %+v", len(reuseRuns), reuseRuns)
	}
	rr := reuseRuns[0]
	if rr.Model != "sonnet" || rr.DurationMS != 2400 || rr.ConfirmedCount != 1 || rr.FindingsCount != 1 || rr.Verdict != "fail" || rr.CostUSD < 0.0219 || rr.IssueID == nil || *rr.IssueID != issReuse.ID {
		t.Fatalf("reused row lost original attributes or issue attribution: %+v", rr)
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
	// Each branch keeps its own output: the key of the issue it created (2382.47).
	keys := map[any]bool{}
	for _, id := range []string{"b1", "b2", "b3"} {
		st := stepByID(run, id)
		if st == nil || st.Status != "succeeded" || st.Outputs["Key"] == nil || st.Outputs["Key"] == "" || keys[st.Outputs["Key"]] {
			t.Fatalf("branch %s: expected its own created issue key, got %+v", id, st)
		}
		keys[st.Outputs["Key"]] = true
	}

	// Reject on_error=retry on parallel blocks (audit 2382.21).
	retryRule := Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{
			Type:    "parallel",
			OnError: "retry",
			Retries: 2,
			Steps:   []Action{{Type: "create_issue", Title: "x"}},
		}},
	}
	if _, err := e.s.CreateAutomation(ctx, e.admin, p.Key, AutomationInput{
		Name: strPtr("Bad parallel retry"), Rule: &retryRule, Enabled: boolPtr(true),
	}); err == nil {
		t.Fatalf("expected parallel with on_error=retry to fail validation")
	}
}

// TestAutomationParallelCancelWaitJoinAndResume verifies:
// (1) context cancel during parallel returns errCancelled without marking failed
//
//	(even under on_error=continue; audit 2383.2),
//
// (2) mixed failing + parked/waiting branches park until wait resolves and join
//
//	cleanly (audits 2382.1, 2383.4),
//
// (3) resuming a finished parallel block restores child outputs into x.steps
//
//	for subsequent templated steps (audit 2383.6).
func TestAutomationParallelCancelWaitJoinAndResume(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	p := e.project(e.admin, "WP", "kanban")

	// 1. Cancelled context with on_error=continue MUST return errCancelled and NOT save "failed".
	cancelRule := &Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{
			Type:    "parallel",
			ID:      "p_cancel",
			OnError: "continue",
			Steps: []Action{
				{Type: "create_issue", ID: "c1", Title: "Should not run"},
				{Type: "create_issue", ID: "c2", Title: "Should not run 2"},
			},
		}},
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	n := automationBudget
	xCancel := &execution{
		s: e.s, run: &AutomationRun{ProjectID: p.ID}, a: &Automation{Name: "cancel-test", ProjectID: p.ID},
		rule: cancelRule, ev: &Event{Kind: EvManual, ProjectID: p.ID}, budget: &n,
		actor: e.admin, steps: map[string]map[string]any{}, prev: map[string]any{}, rows: map[string]*RunStep{},
	}
	if err := xCancel.walk(cctx); !errors.Is(err, errCancelled) {
		t.Fatalf("expected errCancelled on cancelled context with on_error=continue, got %v", err)
	}
	// walk stops before a block it hasn't started, so cancel under a running
	// block: it must stay "running" for resumeRuns, whatever on_error says.
	if err := xCancel.parallel(cctx, cancelRule.Actions[0], "p_cancel", 0, nil, branchScope{}); !errors.Is(err, errCancelled) {
		t.Fatalf("expected errCancelled from a parallel block whose context is cancelled, got %v", err)
	}
	if row := xCancel.rows[rowKey("p_cancel", 1)]; row == nil || row.Status != "running" {
		t.Fatalf("cancelled parallel block must stay running: %+v", row)
	}

	// 2. Mixed failing branch + waiting branch (on_error=continue) parks until wait resolves,
	// then resumes and runs downstream step referencing sibling output (audits 2382.1, 2383.4, 2383.6).
	mixRule := Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{
			{
				Type:    "parallel",
				ID:      "fan",
				OnError: "continue",
				Steps: []Action{
					{Type: "create_issue", ID: "good", Title: "Parallel created"},
					{Type: "comment", ID: "bad", Message: "No issue to comment on"},
					{Type: "delay", ID: "delay", Extra: map[string]any{"duration": "1m"}},
				},
			},
			{
				Type:  "create_issue",
				ID:    "after",
				Title: "After {{.Steps.good.Key}}",
			},
		},
	}
	auto, err := e.s.CreateAutomation(ctx, e.admin, p.Key, AutomationInput{
		Name: strPtr("Parallel wait+fail+resume"), Rule: &mixRule, Enabled: boolPtr(true),
	})
	if err != nil {
		t.Fatalf("CreateAutomation mix: %v", err)
	}
	run, err := e.s.RunAutomationNow(ctx, e.admin, auto.ID, nil, "manual")
	if err != nil {
		t.Fatalf("RunAutomationNow mix: %v", err)
	}
	e.s.DrainAutomationRuns(ctx)
	run = e.run(run.ID)
	if run.Status != RunWaiting {
		t.Fatalf("expected run to park in waiting while delay sibling is pending (not finish early on sibling failure), got %s (%s)", run.Status, run.Error)
	}
	// Resolve the wait and resume: finished parallel block must adopt child 'good' outputs.
	e.setClock(e.clockNow().Add(2 * time.Minute))
	e.s.DrainAutomationRuns(ctx)
	run = e.run(run.ID)
	if run.Status != RunSucceeded {
		t.Fatalf("expected run to succeed after wait resolved, got %s (%s)", run.Status, run.Error)
	}
	// Verify child output {{.Steps.good.Key}} was adopted on resume!
	var afterTitle string
	if err := e.s.db.R.QueryRowContext(ctx, `SELECT title FROM issues WHERE project_id = ? AND title LIKE 'After WP-%'`, p.ID).Scan(&afterTitle); err != nil {
		t.Fatalf("expected downstream step to receive adopted parallel child output {{.Steps.good.Key}}: %v", err)
	}
	// Verify no step row was abandoned in 'waiting'.
	for _, st := range run.Steps {
		if st.Status == "waiting" {
			t.Fatalf("step %s abandoned in waiting state after run finished", st.StepID)
		}
		// The branch that failed under on_error=continue counts as failed,
		// not succeeded, and the count isn't the record's Failed bool (2463.6).
		if st.StepID == "fan" {
			rec := stepRecord(st)
			if rec["Succeeded"] != float64(2) || rec["FailedBranches"] != float64(1) || rec["Failed"] != true {
				t.Fatalf("parallel block outputs: want 2 succeeded, 1 failed branch, Failed true; got %v", rec)
			}
		}
	}
}

// A branch's templates don't see a sibling's outputs, which would be there or
// not depending on which branch got further (2463.3, 2463.7).
func TestParallelBranchDoesNotSeeSiblingOutputs(t *testing.T) {
	registerTestActions()
	e := newEnv(t)
	p := e.project(e.admin, "WP", "kanban")
	n := automationBudget
	x := &execution{
		s: e.s, run: &AutomationRun{ProjectID: p.ID}, a: &Automation{Name: "sibling-test", ProjectID: p.ID},
		rule: &Rule{Trigger: Trigger{Event: "manual"}}, ev: &Event{Kind: EvManual, ProjectID: p.ID}, budget: &n,
		actor: e.admin, prev: map[string]any{}, rows: map[string]*RunStep{},
		steps: map[string]map[string]any{"a": {"OK": true}, "before": {"OK": true}},
	}
	key := "sibling-" + t.Name()
	run := func(id, onlyIf string, siblings []string) string {
		st := Action{Type: "test_count", ID: id, OnlyIf: onlyIf, Extra: map[string]any{"key": key}}
		if err := x.stepExec(e.ctx, st, id, 1, 102, branchScope{parallel: true, hidden: siblings}); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		return x.rows[rowKey(id, 1)].Status
	}
	if got := run("b", "{{.Steps.a.OK}}", []string{"a"}); got != "skipped" {
		t.Fatalf("a branch saw its sibling's output: status %s", got)
	}
	if got := run("c", "{{.Steps.before.OK}}", []string{"a"}); got != "succeeded" {
		t.Fatalf("a branch must still see an earlier step's output: status %s", got)
	}
}

// The isolation holds at any depth: a step nested in a repeat or a parallel
// inside a branch doesn't see a sibling branch's steps, nested or not, and no
// step inside a branch moves the shared Previous (2496.1).
func TestParallelBranchIsolationIsDeep(t *testing.T) {
	registerTestActions()
	e := newEnv(t)
	p := e.project(e.admin, "WP", "kanban")
	key := "deep-" + t.Name()
	count := func(id, onlyIf string) Action {
		return Action{Type: "test_count", ID: id, OnlyIf: onlyIf, Extra: map[string]any{"key": key}}
	}
	fan := Action{Type: "parallel", ID: "fan", Extra: map[string]any{"max_concurrency": 1}, Steps: []Action{
		// Branch a: a repeat whose steps look at branch b and its nested steps.
		{Type: "repeat", ID: "a_rep", Extra: map[string]any{"max": 1}, Steps: []Action{
			count("a_rep_root", "{{.Steps.b.OK}}"),
			count("a_rep_inner", "{{.Steps.b_inner.OK}}"),
			count("a_rep_before", "{{.Steps.before.OK}}"),
		}},
		// Branch b: a parallel with a nested parallel, looking at its own
		// sibling and at branch a's nested step.
		{Type: "parallel", ID: "b", Steps: []Action{
			count("b_inner", ""),
			{Type: "parallel", ID: "b_par", Steps: []Action{
				count("b_par_x", "{{.Steps.b_par_y.OK}}"),
				count("b_par_y", "{{.Steps.a_rep_root.Skipped}}"),
			}},
		}},
	}}
	n := automationBudget
	x := &execution{
		s: e.s, run: &AutomationRun{ProjectID: p.ID}, a: &Automation{Name: "deep-test", ProjectID: p.ID},
		rule: &Rule{Trigger: Trigger{Event: "manual"}, Actions: []Action{fan}}, ev: &Event{Kind: EvManual, ProjectID: p.ID}, budget: &n,
		actor: e.admin, prev: map[string]any{"Marker": "before"}, rows: map[string]*RunStep{},
		// As if the other branches had got further already: whether they have
		// is down to timing, so a step must not see them either way.
		steps: map[string]map[string]any{
			"before": {"OK": true}, "b": {"OK": true}, "b_inner": {"OK": true},
			"b_par_y": {"OK": true}, "a_rep_root": {"Skipped": true},
		},
	}
	if err := x.parallel(e.ctx, fan, "fan", 100, nil, branchScope{}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{
		"a_rep_root": "skipped", "a_rep_inner": "skipped", "a_rep_before": "succeeded",
		"b_inner": "succeeded", "b_par_x": "skipped", "b_par_y": "skipped",
	} {
		if row := x.rows[rowKey(id, 1)]; row == nil || row.Status != want {
			t.Errorf("%s: want %s, got %+v", id, want, row)
		}
	}
	// Only the block itself, joined, moves Previous.
	if x.prev["Branches"] != 2 {
		t.Errorf("Previous should be the joined block, got %v", x.prev)
	}
}

// A branch still waiting for its own event isn't run again when a sibling's
// wait ends: running it again redoes what it did before it waited (2463.1).
func TestParallelBranchStaysParkedOnSiblingWakeup(t *testing.T) {
	registerTestActions()
	e := newEnv(t)
	p := e.project(e.admin, "WP", "kanban")
	key := "parked-" + t.Name()
	rule := Rule{Trigger: Trigger{Event: "manual"}, Actions: []Action{{
		Type: "parallel", ID: "fan",
		Steps: []Action{
			{Type: "test_wait_count", ID: "slow", Extra: map[string]any{"key": key}},
			{Type: "delay", ID: "quick", Extra: map[string]any{"duration": "1m"}},
		},
	}}}
	auto, err := e.s.CreateAutomation(e.ctx, e.admin, p.Key, AutomationInput{Name: strPtr("Parked branch"), Rule: &rule, Enabled: boolPtr(true)})
	if err != nil {
		t.Fatal(err)
	}
	run, err := e.s.RunAutomationNow(e.ctx, e.admin, auto.ID, nil, "manual")
	if err != nil {
		t.Fatal(err)
	}
	calls := func() int {
		flakyMu.Lock()
		defer flakyMu.Unlock()
		return flakyCalls[key]
	}
	e.s.DrainAutomationRuns(e.ctx)
	if run = e.run(run.ID); run.Status != RunWaiting || calls() != 1 {
		t.Fatalf("first pass: want waiting after 1 call, got %s after %d (%s)", run.Status, calls(), run.Error)
	}
	e.setClock(e.clockNow().Add(2 * time.Minute))
	e.s.DrainAutomationRuns(e.ctx)
	if run = e.run(run.ID); run.Status != RunWaiting || calls() != 1 {
		t.Fatalf("after the sibling's wakeup: want still waiting after 1 call, got %s after %d (%s)", run.Status, calls(), run.Error)
	}
	e.setClock(e.clockNow().Add(2 * time.Hour))
	e.s.DrainAutomationRuns(e.ctx)
	if run = e.run(run.ID); run.Status != RunSucceeded || calls() != 2 {
		t.Fatalf("after its own wait ended: want succeeded after 2 calls, got %s after %d (%s)", run.Status, calls(), run.Error)
	}
}

// TestExpandedChecksSurviveHelperRunsOfAndDoneAuditAnswer proves expanded check
// results (security, concurrency, error_handling) are NOT dropped by
// helperRunsOf or stripped by doneAuditAnswer, and unanswered helper runs are
// recorded as skipped rather than inflating pass rates (Sonnet #1, #4).
func TestExpandedChecksSurviveHelperRunsOfAndDoneAuditAnswer(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	p := e.project(e.admin, "WP", "kanban")
	now := e.s.nowMS()

	result := map[string]any{
		"answer": `{"summary":"Found expanded defects","findings":[{"title":"Missing auth guard","path":"internal/api/x.go","line":42,"severity":"high","problem":"Unchecked endpoint","lead":"security.1","verdict":"confirmed"}]}`,
		"helpers": []map[string]any{
			{
				"check": "security",
				"state": "done",
				"model": "sonnet",
				"leads": []map[string]any{{
					"id": "security.1", "title": "Missing auth guard", "severity": "high", "confirmed": true,
				}},
			},
			{"check": "concurrency", "state": "done", "model": "haiku"},
			{"check": "error_handling", "state": "done", "model": "haiku"},
			{"check": "tests", "state": "done", "model": "haiku"},
		},
	}
	runs := helperRunsOf(result)
	if len(runs) != 4 {
		t.Fatalf("expected all 4 runs (including expanded checks) to survive helperRunsOf, got %d: %+v", len(runs), runs)
	}
	ans, err := doneAuditAnswer(result, runs)
	if err != nil {
		t.Fatalf("doneAuditAnswer: %v", err)
	}
	if len(ans.Findings) != 1 || ans.Findings[0].Lead != "security.1" || ans.Findings[0].Verdict != VerdictConfirmed {
		t.Fatalf("expanded check lead/verdict stripped by doneAuditAnswer: %+v", ans.Findings)
	}

	// Verify unanswered helper run records verdict 'skipped' (not 'pass').
	insert := func(query string, args ...any) int64 {
		t.Helper()
		res, err := e.s.db.W.ExecContext(ctx, query, args...)
		if err != nil {
			t.Fatalf("setup insert: %v", err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatalf("setup insert id: %v", err)
		}
		return id
	}
	fid := insert(`INSERT INTO forges(name, kind, base_url, created_at) VALUES ('gh-pos', 'github', 'https://github.com', ?)`, now)
	insert(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'org/app', ?)`, p.ID, fid, now)
	pr1ID := insert(`INSERT INTO pull_requests(forge_id, repo, number, title, state, url, created_at, updated_at) VALUES (?, 'org/app', 101, 'First', 'open', 'https://github.com/org/app/pull/101', ?, ?)`, fid, now, now)
	pr2ID := insert(`INSERT INTO pull_requests(forge_id, repo, number, title, state, url, created_at, updated_at) VALUES (?, 'org/app', 102, 'Second', 'open', 'https://github.com/org/app/pull/102', ?, ?)`, fid, now, now)

	// With only the parallel child's open_pr, #101 is the one picked: the
	// later step below is what makes #102 win, not #101 being unreachable.
	only1 := &execution{
		s: e.s, run: &AutomationRun{ProjectID: p.ID}, a: &Automation{Name: "pos-test", ProjectID: p.ID},
		actor: e.admin,
		order: []*RunStep{
			{StepID: "fan", Position: 0, Iteration: 1, Type: "parallel"},
			{StepID: "fan.1", Position: 1, Iteration: 1, Type: "open_pr", Outputs: map[string]any{"ID": float64(pr1ID)}},
		},
	}
	sc1 := &StepCtx{Ctx: ctx, S: e.s, Actor: e.admin, Automation: only1.a, Run: only1.run, Event: &Event{ProjectID: p.ID}, def: &ActionDef{Name: "merge_pr"}, x: only1, data: tplData{}}
	if got, err := sc1.PullRequest(""); err != nil || got == nil || got.Number != 101 {
		t.Fatalf("expected implicit PullRequest to pick the parallel child's PR #101 when it is the only one, got %+v (%v)", got, err)
	}

	x := &execution{
		s: e.s, run: &AutomationRun{ProjectID: p.ID}, a: &Automation{Name: "pos-test", ProjectID: p.ID},
		actor: e.admin,
		order: []*RunStep{
			{StepID: "fan", Position: 0, Iteration: 1, Type: "parallel"},
			{StepID: "fan.1", Position: 1, Iteration: 1, Type: "open_pr", Outputs: map[string]any{"ID": float64(pr1ID)}},
			{StepID: "s2", Position: 100, Iteration: 1, Type: "open_pr", Outputs: map[string]any{"ID": float64(pr2ID)}},
		},
	}
	sc := &StepCtx{Ctx: ctx, S: e.s, Actor: e.admin, Automation: x.a, Run: x.run, Event: &Event{ProjectID: p.ID}, def: &ActionDef{Name: "merge_pr"}, x: x, data: tplData{}}
	gotPR, err := sc.PullRequest("")
	if err != nil || gotPR == nil || gotPR.Number != 102 {
		t.Fatalf("expected implicit PullRequest to pick later top-level PR #102 (pos 100), got %+v (%v)", gotPR, err)
	}

	// A branch of a parallel block doesn't act on a sibling's pull request,
	// which it would or wouldn't see depending on which finished first, but on
	// the one an earlier step opened (2463.3).
	xSib := &execution{
		s: e.s, run: &AutomationRun{ProjectID: p.ID}, a: &Automation{Name: "pos-test", ProjectID: p.ID},
		actor: e.admin,
		order: []*RunStep{
			{StepID: "first", Position: 0, Iteration: 1, Type: "open_pr", Outputs: map[string]any{"ID": float64(pr1ID)}},
			{StepID: "fan", Position: 100, Iteration: 1, Type: "parallel"},
			{StepID: "fan.a", Position: 101, Iteration: 1, Type: "open_pr", Outputs: map[string]any{"ID": float64(pr2ID)}},
			{StepID: "fan.b.1", Position: 102, Iteration: 1, Type: "open_pr", Outputs: map[string]any{"ID": float64(pr2ID)}},
		},
	}
	scSib := &StepCtx{Ctx: ctx, S: e.s, Actor: e.admin, Automation: xSib.a, Run: xSib.run, Event: &Event{ProjectID: p.ID}, def: &ActionDef{Name: "merge_pr"}, x: xSib, data: tplData{}, hidden: []string{"fan.a", "fan.b.1"}}
	if got, err := scSib.PullRequest(""); err != nil || got == nil || got.Number != 101 {
		t.Fatalf("a parallel branch must skip its sibling's PR #102 for the earlier #101, got %+v (%v)", got, err)
	}

	// 2. stepFinished must NOT treat "cancelled" as finished, so a step interrupted
	//    by shutdown/cancel re-runs on resume instead of being skipped (Sonnet #3).
	if stepFinished("cancelled") {
		t.Fatalf("stepFinished(\"cancelled\") must be false so interrupted steps re-run on resume")
	}
	resumedRule := &Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{
			Type: "parallel", ID: "p1",
			Steps: []Action{{Type: "create_issue", ID: "b1", Title: "Re-ran after interrupt"}},
		}},
	}
	n := automationBudget
	xRes := &execution{
		s: e.s, run: &AutomationRun{ProjectID: p.ID}, a: &Automation{Name: "resume-test", ProjectID: p.ID},
		rule: resumedRule, ev: &Event{Kind: EvManual, ProjectID: p.ID}, budget: &n,
		actor: e.admin, steps: map[string]map[string]any{}, prev: map[string]any{},
		rows: map[string]*RunStep{
			rowKey("p1", 1): {StepID: "p1", Iteration: 1, Position: 0, Type: "parallel", Status: "running"},
			rowKey("b1", 1): {StepID: "b1", Iteration: 1, Position: 1, Type: "create_issue", Status: "cancelled"},
		},
	}
	if err := xRes.walk(ctx); err != nil {
		t.Fatalf("resume walk failed: %v", err)
	}
	if xRes.rows[rowKey("b1", 1)].Status != "succeeded" {
		t.Fatalf("interrupted cancelled branch was skipped instead of re-executed: %+v", xRes.rows[rowKey("b1", 1)])
	}

	// 3. budgetError is never swallowed by parallel(on_error=continue) (Sonnet #6).
	zeroBudget := 0
	xBud := &execution{
		s: e.s, run: &AutomationRun{ProjectID: p.ID}, a: &Automation{Name: "budget-test", ProjectID: p.ID},
		rule: &Rule{
			Trigger: Trigger{Event: "manual"},
			Actions: []Action{{
				Type: "parallel", ID: "pb", OnError: "continue",
				Steps: []Action{{Type: "create_issue", ID: "c1", Title: "Over budget"}},
			}},
		},
		ev: &Event{Kind: EvManual, ProjectID: p.ID}, budget: &zeroBudget,
		actor: e.admin, steps: map[string]map[string]any{}, prev: map[string]any{}, rows: map[string]*RunStep{},
	}
	var berr budgetError
	if err := xBud.walk(ctx); !errors.As(err, &berr) {
		t.Fatalf("expected budgetError not to be swallowed by parallel(on_error=continue), got %v", err)
	}
	// The run ends failed, so the block mustn't be left running (2463.9).
	if row := xBud.rows[rowKey("pb", 1)]; row == nil || row.Status != "failed" || row.FinishedAt == nil {
		t.Fatalf("parallel block over budget must end failed: %+v", row)
	}
}

// A pipeline override already stored under the name a repo moves to is
// replaced by the moved repo's: the audit log keeps what it said, and a client
// that read either one can't save over the result.
func TestRepoMoveRecordsReplacedPipelineOverride(t *testing.T) {
	e := newEnv(t)
	mem := newMemForge()
	e.s.Forges = mem
	fj := e.forge("forgejo", "https://git.example.com", true)
	p := e.project(e.admin, "Infrastructure", "")
	r, err := e.s.AddProjectRepo(e.ctx, e.admin, p.Key, fj.ID, "acme/infra", false)
	if err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	save := func(repo, check string, times int) {
		for range times {
			if _, err := e.s.SavePipeline(e.ctx, e.admin, p.Key, repo, SavePipelineOverrideInput{
				Overrides: PipelineConfigOverride{Checks: map[string]PipelineCheckOverride{check: {Enabled: boolPtr(false)}}},
			}); err != nil {
				t.Fatalf("SavePipeline %s: %v", repo, err)
			}
		}
	}
	save("acme/infra", "claims", 1)
	save("ops/infra", "design", 3)

	mem.mu.Lock()
	mem.repos[fj.ID] = []ForgeRepo{{ID: 7, Path: "ops/infra", Group: true}}
	mem.mu.Unlock()
	if _, err := e.s.MoveProjectRepo(e.ctx, e.admin, p.Key, r.ID, "ops/infra", MoveOptions{}); err != nil {
		t.Fatalf("MoveProjectRepo: %v", err)
	}
	e.s.Wait()

	got, err := e.s.GetPipeline(e.ctx, e.admin, p.Key, "ops/infra")
	if err != nil {
		t.Fatalf("GetPipeline: %v", err)
	}
	if _, ok := got.RepoOverride.Checks["claims"]; !ok || len(got.RepoOverride.Checks) != 1 {
		t.Fatalf("expected the moved repo's override under the new name, got %+v", got.RepoOverride)
	}
	if got.Version != 4 {
		t.Fatalf("expected version 4, above the replaced v3 and the moved v1, got %d", got.Version)
	}
	var detail string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT detail FROM audit_log WHERE action = 'pipeline.replaced' AND target = 'ops/infra'`).Scan(&detail); err != nil {
		t.Fatalf("no audit entry for the replaced override: %v", err)
	}
	if !strings.Contains(detail, `"design"`) {
		t.Fatalf("audit entry doesn't say what the replaced override held: %q", detail)
	}
}

// A step the hourly long-step limit stops never ran, so it gives back the
// action budget it took (c7983): parallel branches share that budget.
func TestLongStepLimitRefundsActionBudget(t *testing.T) {
	registerTestActions()
	e := newEnv(t)
	p := e.project(e.admin, "Limits", "")
	a := e.addAuto(p, "Many", Rule{Trigger: Trigger{Event: "manual"}, Actions: []Action{{Type: "test_flaky", Extra: map[string]any{"key": "refund"}}}})
	for range longStepsPerHour {
		e.manual(a, nil)
		e.s.DrainAutomationRuns(e.ctx)
	}
	n := 5
	x := &execution{
		s: e.s, run: &AutomationRun{ProjectID: p.ID}, a: &Automation{Name: "refund-test", ProjectID: p.ID},
		rule: &Rule{Trigger: Trigger{Event: "manual"}, Actions: []Action{
			{Type: "test_flaky", ID: "long", OnError: "continue", Extra: map[string]any{"key": "refund"}},
		}},
		ev: &Event{Kind: EvManual, ProjectID: p.ID}, budget: &n,
		actor: e.admin, steps: map[string]map[string]any{}, prev: map[string]any{}, rows: map[string]*RunStep{},
	}
	if err := x.walk(e.ctx); err != nil {
		t.Fatalf("walk: %v", err)
	}
	row := x.rows[rowKey("long", 1)]
	if row == nil || row.Status != "failed" || !strings.Contains(row.Error, "limit reached") {
		t.Fatalf("the long step should have hit the hourly limit: %+v", row)
	}
	if n != 5 {
		t.Fatalf("budget = %d after a step that never ran, want 5", n)
	}
}
