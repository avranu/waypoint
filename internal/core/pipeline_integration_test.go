package core

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core/pipeline"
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
	reuseRuns, err := e.s.ListCheckRunsFiltered(ctx, e.admin, p.Key, PipelineListCheckRunsFilter{IssueID: issReuse.ID, Phase: "", CheckName: "security", Limit: 10})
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

// TestExpandedChecksSurviveHelperRunsOfAndDoneAuditAnswer proves expanded check
// results (security, concurrency, error_handling) are NOT dropped by
// helperRunsOf or stripped by doneAuditAnswer.
func TestExpandedChecksSurviveHelperRunsOfAndDoneAuditAnswer(t *testing.T) {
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

// TestPipelineKnownChecksMatchPanelChecks keeps pipeline.KnownChecks() in lockstep
// with core's panelChecks + expandedPanelChecks (names, expanded membership, and
// EveryRound) so roundHelpers's cfg.Runs(c.name) can never silently drop a check.
func TestPipelineKnownChecksMatchPanelChecks(t *testing.T) {
	base := map[string]bool{}
	for _, c := range panelChecks {
		base[c.name] = c.every
	}
	exp := map[string]bool{}
	for _, c := range expandedPanelChecks {
		exp[c.name] = c.every
	}
	known := pipeline.KnownChecks()
	if len(known) != len(base)+len(exp) {
		t.Fatalf("KnownChecks count = %d, want %d (%d baseline + %d expanded)", len(known), len(base)+len(exp), len(base), len(exp))
	}
	for _, meta := range known {
		if meta.Expanded {
			every, ok := exp[meta.ID]
			if !ok {
				t.Fatalf("expanded check %q in KnownChecks is missing from expandedPanelChecks", meta.ID)
			}
			if meta.EveryRound != every {
				t.Fatalf("check %q EveryRound=%v != expandedPanelChecks.every=%v", meta.ID, meta.EveryRound, every)
			}
		} else {
			every, ok := base[meta.ID]
			if !ok {
				t.Fatalf("baseline check %q in KnownChecks is missing from panelChecks", meta.ID)
			}
			if meta.EveryRound != every {
				t.Fatalf("check %q EveryRound=%v != panelChecks.every=%v", meta.ID, meta.EveryRound, every)
			}
		}
	}
}

// TestInsertHelperRunsMirrorsVerdictMapping exercises insertHelperRuns ->
// quality_check_runs end-to-end across every mirrored helper run outcome
// (failed->error, stopped/skipped/unanswered->skipped, no leads->pass,
// unconfirmed or confirmed leads->fail, and verify/combine excluded) (WP-2103 / 2382.27).
func TestInsertHelperRunsMirrorsVerdictMapping(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	p := e.project(e.admin, "WP", "kanban")
	now := e.s.nowMS()

	fRes, err := e.s.db.W.ExecContext(ctx, `INSERT INTO forges(name, kind, base_url, created_at) VALUES ('gh-v', 'github', 'https://github.com', ?)`, now)
	if err != nil {
		t.Fatalf("insert forge: %v", err)
	}
	fid, _ := fRes.LastInsertId()
	aRes, err := e.s.db.W.ExecContext(ctx, `INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, status, model, request_key, purpose, created_at)
		VALUES (?, ?, ?, 'org/app', 'branch', 'feat', 'done', 'grok', 'review-round:777', 'review', ?)`, p.ID, fid, e.admin.ID(), now)
	if err != nil {
		t.Fatalf("insert audit: %v", err)
	}
	aid, _ := aRes.LastInsertId()

	// Answered audit: failed -> error, stopped -> skipped, skipped -> skipped,
	// clean done -> pass, unconfirmed lead -> fail, confirmed lead -> fail;
	// verify and combine are internal meta-helpers and must not be mirrored.
	if err := e.s.write(ctx, e.admin, func(t *tx) error {
		return e.s.insertHelperRuns(ctx, t, aid, []AuditHelperRun{
			{Check: "goals", State: "failed", Error: "runner timeout"},
			{Check: "assumptions", State: "stopped", Error: "cancelled"},
			{Check: "claims", State: "skipped", Error: "claude unavailable"},
			{Check: "regressions", State: "done"},
			{Check: "complete", State: "done", Leads: []PanelLead{{ID: "complete.1", Title: "Unconfirmed lead", Severity: "medium"}}},
			{Check: "tests", State: "done", Leads: []PanelLead{{ID: "tests.1", Title: "Confirmed lead", Severity: "high", Confirmed: true}}},
			{Check: helperVerify, State: "done"},
			{Check: helperCombine, State: "done"},
		}, true, now)
	}); err != nil {
		t.Fatalf("insertHelperRuns answered: %v", err)
	}

	// Unanswered audit: even state=done with no leads must mirror as skipped ("reviewer unanswered"), never pass.
	aUnRes, err := e.s.db.W.ExecContext(ctx, `INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, status, model, request_key, purpose, created_at)
		VALUES (?, ?, ?, 'org/app', 'branch', 'feat', 'failed', 'grok', 'review-round:778', 'review', ?)`, p.ID, fid, e.admin.ID(), now)
	if err != nil {
		t.Fatalf("insert unanswered audit: %v", err)
	}
	aUnID, _ := aUnRes.LastInsertId()
	if err := e.s.write(ctx, e.admin, func(t *tx) error {
		return e.s.insertHelperRuns(ctx, t, aUnID, []AuditHelperRun{
			{Check: "design", State: "done"},
		}, false, now)
	}); err != nil {
		t.Fatalf("insertHelperRuns unanswered: %v", err)
	}

	runs, err := e.s.ListCheckRunsFiltered(ctx, e.admin, p.Key, PipelineListCheckRunsFilter{Limit: 50})
	if err != nil {
		t.Fatalf("ListCheckRunsFiltered: %v", err)
	}
	byCheck := make(map[string]PipelineCheckRunRecord, len(runs))
	for _, r := range runs {
		byCheck[r.CheckName] = r
	}
	if _, ok := byCheck[helperVerify]; ok {
		t.Fatalf("helperVerify must not be mirrored into quality_check_runs")
	}
	if _, ok := byCheck[helperCombine]; ok {
		t.Fatalf("helperCombine must not be mirrored into quality_check_runs")
	}

	want := map[string]struct {
		verdict   string
		findings  int
		confirmed int
		summary   string
	}{
		"goals":       {pipeline.VerdictError, 0, 0, "runner timeout"},
		"assumptions": {pipeline.VerdictSkipped, 0, 0, "cancelled"},
		"claims":      {pipeline.VerdictSkipped, 0, 0, "claude unavailable"},
		"regressions": {pipeline.VerdictPass, 0, 0, ""},
		"complete":    {pipeline.VerdictFail, 1, 0, ""},
		"tests":       {pipeline.VerdictFail, 1, 1, ""},
		"design":      {pipeline.VerdictSkipped, 0, 0, "reviewer unanswered"},
	}
	if len(byCheck) != len(want) {
		t.Fatalf("mirrored run count = %d, want %d (%+v)", len(byCheck), len(want), byCheck)
	}
	for chk, w := range want {
		got, ok := byCheck[chk]
		if !ok {
			t.Fatalf("missing mirrored run for check %q", chk)
		}
		if got.Verdict != w.verdict || got.FindingsCount != w.findings || got.ConfirmedCount != w.confirmed || got.Summary != w.summary {
			t.Errorf("check %q: got verdict=%q findings=%d confirmed=%d summary=%q; want verdict=%q findings=%d confirmed=%d summary=%q",
				chk, got.Verdict, got.FindingsCount, got.ConfirmedCount, got.Summary, w.verdict, w.findings, w.confirmed, w.summary)
		}
	}
}

// TestMarkAuditFindingsConfirmedWithIssueSeverityAndCoreIssueScope verifies:
// (1) high-severity finding confirmed WITH an issue attached still counts as Fixed
// (held), while medium confirmed WITH a non-void issue is filed (excluded), and
// confirming against a canceled issue is refused (WP-2103 / 2382.32);
// (2) Service.ListCheckRunsFiltered itself enforces project scoping for IssueKey
// (returning ErrNotFound for another project's issue) without relying on API code
// (WP-2104 / 2382.44).
func TestMarkAuditFindingsConfirmedWithIssueSeverityAndCoreIssueScope(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	pA := e.project(e.admin, "WPA", "kanban")
	pB := e.project(e.admin, "WPB", "kanban")
	now := e.s.nowMS()

	issA, err := e.s.CreateIssue(ctx, e.admin, IssueInput{Project: pA.Key, Title: "Follow-up A"})
	if err != nil {
		t.Fatalf("CreateIssue A: %v", err)
	}
	issB, err := e.s.CreateIssue(ctx, e.admin, IssueInput{Project: pB.Key, Title: "Issue in B"})
	if err != nil {
		t.Fatalf("CreateIssue B: %v", err)
	}
	canceledIss, err := e.s.CreateIssue(ctx, e.admin, IssueInput{Project: pA.Key, Title: "Canceled follow-up"})
	if err != nil {
		t.Fatalf("CreateIssue canceled: %v", err)
	}
	// Move canceledIss to a canceled status.
	var cancelStatusID int64
	if err := e.s.db.R.QueryRowContext(ctx, `SELECT id FROM statuses WHERE project_id = ? AND category = 'canceled' LIMIT 1`, pA.ID).Scan(&cancelStatusID); err != nil {
		t.Fatalf("find canceled status: %v", err)
	}
	if _, err := e.s.db.W.ExecContext(ctx, `UPDATE issues SET status_id = ? WHERE id = ?`, cancelStatusID, canceledIss.ID); err != nil {
		t.Fatalf("cancel issue: %v", err)
	}

	fRes, err := e.s.db.W.ExecContext(ctx, `INSERT INTO forges(name, kind, base_url, created_at) VALUES ('gh-m', 'github', 'https://github.com', ?)`, now)
	if err != nil {
		t.Fatalf("insert forge: %v", err)
	}
	fid, _ := fRes.LastInsertId()
	aRes, err := e.s.db.W.ExecContext(ctx, `INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, status, model, request_key, purpose, created_at)
		VALUES (?, ?, ?, 'org/app', 'branch', 'feat', 'done', 'grok', 'review-round:888', 'review', ?)`, pA.ID, fid, e.admin.ID(), now)
	if err != nil {
		t.Fatalf("insert audit: %v", err)
	}
	aid, _ := aRes.LastInsertId()

	if err := e.s.write(ctx, e.admin, func(t *tx) error {
		return e.s.insertHelperRuns(ctx, t, aid, []AuditHelperRun{{
			Check: "security", State: "done", Model: "haiku",
			Leads: []PanelLead{
				{ID: "security.1", Title: "High issue", Severity: "high", Confirmed: true},
				{ID: "security.2", Title: "Medium issue", Severity: "medium", Confirmed: true},
			},
		}}, true, now)
	}); err != nil {
		t.Fatalf("insertHelperRuns: %v", err)
	}
	if _, err := e.s.db.W.ExecContext(ctx,
		`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, lead) VALUES
		 (?, 1, 'High finding', 'a.go', 10, 'high', 'p', 'open', 'security.1'),
		 (?, 2, 'Medium finding', 'a.go', 20, 'medium', 'p', 'open', 'security.2')`,
		aid, aid); err != nil {
		t.Fatalf("insert findings: %v", err)
	}

	// Confirming a finding against a canceled issue must be refused (filingVoidOfArg).
	if _, err := e.s.MarkAuditFindings(ctx, e.admin, MarkFindings{
		IDs: []string{fmt.Sprintf("%d.2", aid)}, State: "confirmed", Issue: canceledIss.Key, Note: "canceled",
	}); err == nil {
		t.Fatalf("expected confirming finding with canceled issue to fail")
	}

	// High finding confirmed WITH open issue attached: high/critical cannot be
	// handed off as filed, so syncAuditCheckRunMarks counts it as Fixed (held).
	if _, err := e.s.MarkAuditFindings(ctx, e.admin, MarkFindings{
		IDs: []string{fmt.Sprintf("%d.1", aid)}, State: "confirmed", Issue: issA.Key, Note: "tracked high",
	}); err != nil {
		t.Fatalf("MarkAuditFindings high+issue: %v", err)
	}
	// Medium finding confirmed WITH open issue attached: filed -> excluded from Fixed/Rejected.
	if _, err := e.s.MarkAuditFindings(ctx, e.admin, MarkFindings{
		IDs: []string{fmt.Sprintf("%d.2", aid)}, State: "confirmed", Issue: issA.Key, Note: "filed medium",
	}); err != nil {
		t.Fatalf("MarkAuditFindings medium+issue: %v", err)
	}

	rep, err := e.s.PipelineEfficacy(ctx, e.admin, pA.Key, "org/app", 30)
	if err != nil || len(rep.ByCheck) != 1 {
		t.Fatalf("PipelineEfficacy: %+v %v", rep, err)
	}
	if rep.ByCheck[0].Fixed != 1 || rep.ByCheck[0].Rejected != 0 {
		t.Fatalf("expected Fixed=1 (high confirmed+issue counts as held; medium confirmed+issue filed), Rejected=0; got %+v", rep.ByCheck[0])
	}

	// Core-owned IssueKey project scoping in ListCheckRunsFiltered (WP-2104 / 2382.44):
	// querying WPA with an issue key from WPB must return ErrNotFound directly from core.
	if _, err := e.s.ListCheckRunsFiltered(ctx, e.admin, pA.Key, PipelineListCheckRunsFilter{IssueKey: issB.Key}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ListCheckRunsFiltered cross-project IssueKey = %v, want ErrNotFound", err)
	}
	// Same-project IssueKey succeeds cleanly.
	if _, err := e.s.ListCheckRunsFiltered(ctx, e.admin, pA.Key, PipelineListCheckRunsFilter{IssueKey: issA.Key}); err != nil {
		t.Fatalf("ListCheckRunsFiltered same-project IssueKey: %v", err)
	}

	// refuseMarkAfterCheck hasIssue branch (code_audits.go:3644, WP-2103 / 2382.32, 2840.24):
	// once a review round's check audit exists, an agent moving a previously rejected
	// finding to confirmed is allowed ONLY when hasIssue=true AND severity is medium/low.
	if _, err := e.s.db.W.ExecContext(ctx,
		`INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, status, model, request_key, purpose, created_at)
		 VALUES (?, ?, ?, 'org/app', 'branch', 'feat', 'done', 'haiku', ?, 'check', ?)`,
		pA.ID, fid, e.admin.ID(), fmt.Sprintf(checkAuditKey, 888), now); err != nil {
		t.Fatalf("insert review-check audit: %v", err)
	}
	if _, err := e.s.db.W.ExecContext(ctx,
		`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, lead) VALUES
		 (?, 3, 'Rejected medium', 'a.go', 30, 'medium', 'p', 'rejected', 'security.3'),
		 (?, 4, 'Rejected high', 'a.go', 40, 'high', 'p', 'rejected', 'security.4')`,
		aid, aid); err != nil {
		t.Fatalf("insert post-check findings: %v", err)
	}
	agentActor := &Actor{User: e.admin.User, AgentEnv: "claude"}
	// Medium rejected -> confirmed WITHOUT issue must be refused after check.
	if _, err := e.s.MarkAuditFindings(ctx, agentActor, MarkFindings{
		IDs: []string{fmt.Sprintf("%d.3", aid)}, State: "confirmed", Note: "no issue",
	}); !IsInvalid(err) {
		t.Fatalf("post-check medium rejected->confirmed without issue: got %v, want InvalidError", err)
	}
	// High rejected -> confirmed WITH issue must still be refused after check.
	if _, err := e.s.MarkAuditFindings(ctx, agentActor, MarkFindings{
		IDs: []string{fmt.Sprintf("%d.4", aid)}, State: "confirmed", Issue: issA.Key, Note: "high cannot file",
	}); !IsInvalid(err) {
		t.Fatalf("post-check high rejected->confirmed with issue: got %v, want InvalidError", err)
	}
	// Medium rejected -> confirmed WITH issue hits the hasIssue allow branch and succeeds.
	if _, err := e.s.MarkAuditFindings(ctx, agentActor, MarkFindings{
		IDs: []string{fmt.Sprintf("%d.3", aid)}, State: "confirmed", Issue: issA.Key, Note: "filed after check",
	}); err != nil {
		t.Fatalf("post-check medium rejected->confirmed with issue should succeed: %v", err)
	}
}
