package core

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/pipeline"
)

// TestMultiModelCouncilFamiliesAndIsolation verifies WP-2067 family routing,
// author-family skipping, per-family gateway exclusion globs, isolated refusal
// cooldowns (H11), and deferred-sibling relaunch once gateway slots free up.
func TestMultiModelCouncilFamiliesAndIsolation(t *testing.T) {
	a, box := auditAPEnv(t)
	gw := &taskLLM{LLM: a.s.LLM, tasks: map[string]*gatewayTask{}}
	a.s.LLM = gw
	if err := a.s.EnsureLLMGateway(a.ctx, GatewaySetup{
		BaseURL:    "https://openllms.test",
		APIKey:     "k",
		Extensions: GatewayExtensions,
	}); err != nil {
		t.Fatal(err)
	}

	// Enable multi-model council on the project with max_concurrent_gateway=3:
	// primary (grok via gateway fallback on this runner) takes slot 1, gemini
	// and mistral take slots 2 and 3, and deepseek is deferred until a slot frees.
	on := true
	maxGW := 3
	fams := []string{"grok", "claude", "gemini", "mistral", "deepseek"}
	stakes := []string{"high", "elevated"}
	if _, err := a.s.SavePipeline(a.ctx, a.admin, a.p.Key, "", pipeline.SaveOverrideInput{
		Overrides: pipeline.ConfigOverride{
			MultiModel: &pipeline.MultiModelOverride{
				Enabled:              &on,
				Families:             &fams,
				TriggerStakes:        &stakes,
				MaxConcurrentGateway: &maxGW,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "High-risk auth change", Agent: "claude", Priority: "urgent"})
	a.finish(first.Key)
	a.grokPR(first.ID, 12, "abc123")
	a.stopWith("Shipped #12.")
	st := a.step()
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET model = 'claude-opus-5-5' WHERE id = ?`, st.sessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO review_triage(round_id, issue_id, project_id, repo, head, rule, action, features, created_at)
		VALUES (?, ?, ?, 'acme/app', 'abc123', 'floor:sensitive_path', 'review', '{"files":2,"added":25,"sensitive":["internal/auth/login.go"]}', 0)`,
		st.reviewID.Int64, first.ID, a.p.ID); err != nil {
		t.Fatal(err)
	}

	roundID := st.reviewID.Int64
	a.tick(61 * time.Second)
	a.s.Wait()

	// Verify claude (author's own family) was skipped, primary covers grok, and
	// 2 gateway families launched while the 3rd (deepseek) was deferred by max_concurrent_gateway=2.
	rows, err := a.s.db.R.Query(`SELECT id, request_key, target_family, status FROM code_audits WHERE request_key LIKE ? ORDER BY id`, roundFamilyPrefix(roundID))
	if err != nil {
		t.Fatal(err)
	}
	var launchedFams []string
	for rows.Next() {
		var id int64
		var key, tf, status string
		if err := rows.Scan(&id, &key, &tf, &status); err != nil {
			t.Fatal(err)
		}
		if tf == "claude" {
			t.Fatalf("author's own family (claude) must be skipped, got %s", key)
		}
		launchedFams = append(launchedFams, tf)
	}
	_ = rows.Close()
	if !slices.Equal(launchedFams, []string{"gemini", "mistral"}) {
		t.Fatalf("expected gemini & mistral launched first under max_concurrent_gateway=3, got %v", launchedFams)
	}

	// Verify H11: isolated gateway refusal cooldowns.
	// Poll all 3 queued gateway jobs (primary + gemini + mistral) and refuse mistral with 404.
	var geminiJob, mistralJob *RunnerClaim
	for range 4 {
		w := a.poll(a.admin, box, RunnerPoll{})
		if w.Job == nil {
			break
		}
		aj := agentJobOf(t, w.Job)
		switch aj.GatewayTargetFamily {
		case "gemini":
			geminiJob = w.Job
			if !slices.Contains(aj.GatewayExclude, "*mistral*") || !slices.Contains(aj.GatewayExclude, "*deepseek*") || slices.Contains(aj.GatewayExclude, "*gemini*") {
				t.Fatalf("gemini exclude globs should exclude other families only: %v", aj.GatewayExclude)
			}
		case "mistral":
			mistralJob = w.Job
			if !slices.Contains(aj.GatewayExclude, "*gemini*") || !slices.Contains(aj.GatewayExclude, "*deepseek*") || slices.Contains(aj.GatewayExclude, "*mistral*") {
				t.Fatalf("mistral exclude globs should exclude other families only: %v", aj.GatewayExclude)
			}
		}
	}
	if geminiJob == nil || mistralJob == nil {
		t.Fatalf("expected both gemini and mistral gateway jobs to be claimed; got gemini=%v mistral=%v", geminiJob != nil, mistralJob != nil)
	}

	// Refuse mistral with 404 -> must ONLY cool down audit:family:mistral, NOT gemini, deepseek, or plain audit!
	gw.refuse = []error{&gatewayRefusal{status: http.StatusNotFound, code: "not_found", msg: "mistral unavailable"}}
	v, err := a.s.StartGatewayTask(a.ctx, a.admin, mistralJob.ID, "audit prompt", strings.NewReader("tar"), 3)
	if err != nil || v.Status != GatewayTaskRefused {
		t.Fatalf("expected mistral refusal, got v=%+v err=%v", v, err)
	}
	if why := a.s.gatewayAuditWhyFor(a.ctx, "audit", "mistral"); why == "" {
		t.Fatal("expected mistral family to be cooled down after 404 refusal")
	}
	if why := a.s.gatewayAuditWhyFor(a.ctx, "audit", "gemini"); why != "" {
		t.Fatalf("H11 violated: mistral refusal cooled down gemini: %s", why)
	}
	if why := a.s.gatewayAuditWhyFor(a.ctx, "audit", "deepseek"); why != "" {
		t.Fatalf("H11 violated: mistral refusal cooled down deepseek: %s", why)
	}
	if why := a.s.gatewayAuditWhy(a.ctx, "audit"); why != "" {
		t.Fatalf("H11 violated: mistral refusal cooled down un-targeted gateway/audit: %s", why)
	}

	// Finish mistral job as failed -> frees 1 gateway slot!
	if _, err := a.s.FinishRunnerJob(a.ctx, a.admin, mistralJob.ID, RunnerFinish{State: "failed", Error: "refused"}); err != nil {
		t.Fatal(err)
	}
	a.s.Wait()

	// Next tick MUST relaunch deferred deepseek now that a gateway slot is free (H11)!
	a.tick(time.Second)
	a.s.Wait()

	var dsID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(familyAuditKey, roundID, "deepseek")).Scan(&dsID); err != nil || dsID == 0 {
		t.Fatalf("H11 violated: deferred deepseek sibling was not relaunched after slot freed (err=%v)", err)
	}
}

// TestMultiModelCouncilMergeLinksAndOpenLLMsFeedback proves end-to-end:
//   - C4: distinct findings from the same audit are NEVER linked together
//   - H11: sibling critical upgrades stored primary medium; capped findings noted
//   - H12: council settlement + quality_check_runs telemetry runs exactly once
//   - H14: OpenLLMs /feedback receives exact verified / false_positives / no_findings
//     per gateway task without polluting primary's feedback with promoted sibling rows,
//     and report_openllms=false suppresses feedback.
//   - M1: sibling marks enforce refuseMarkAfterCheck and bidirectional propagation + weighRejections.
func TestMultiModelCouncilMergeLinksAndOpenLLMsFeedback(t *testing.T) {
	a, _ := auditAPEnv(t)
	gw := &taskLLM{LLM: a.s.LLM, tasks: map[string]*gatewayTask{}}
	a.s.LLM = gw
	if err := a.s.EnsureLLMGateway(a.ctx, GatewaySetup{
		BaseURL:    "https://openllms.test",
		APIKey:     "k",
		Extensions: GatewayExtensions,
	}); err != nil {
		t.Fatal(err)
	}

	now := a.clockNow().UnixMilli()
	iss := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Council merge test", Agent: "claude"})
	a.linkPR(iss.ID, 33, "sha33")
	roundRes, err := a.s.db.W.Exec(`INSERT INTO work_log(issue_id, kind, state, created_at, updated_at) VALUES (?, 'review', 'pending', ?, ?)`, iss.ID, now, now)
	if err != nil {
		t.Fatal(err)
	}
	roundID, _ := roundRes.LastInsertId()

	// Create primary (gateway/xai/grok-4.7), gemini (gateway), deepseek (gateway), mistral (gateway, 0 findings).
	var forgeID int64
	_ = a.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&forgeID)
	mkAudit := func(reqKey, model, tf string) int64 {
		res, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, model, request_key, purpose, owner_id, target_family, created_at, finished_at)
			VALUES (?, ?, 'acme/app', 'branch', 'feat', 'done', ?, ?, 'review', ?, ?, ?, ?)`,
			a.p.ID, forgeID, model, reqKey, a.admin.User.ID, tf, now, now)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	mkGWTask := func(taskID string, auditID int64, model string, answered int, reportFB int) {
		if _, err := a.s.db.W.Exec(`INSERT INTO gateway_tasks(task_id, audit_id, job_id, model, served_by, answered, report_feedback, created_at)
			VALUES (?, ?, 1, 'audit', ?, ?, ?, ?)`, taskID, auditID, model, answered, reportFB, now); err != nil {
			t.Fatal(err)
		}
	}
	mkFinding := func(auditID int64, ord int, title, path string, line int, sev, problem string) int64 {
		res, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state)
			VALUES (?, ?, ?, ?, ?, ?, ?, 'open')`, auditID, ord, title, path, line, sev, problem)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}

	primaryID := mkAudit(fmt.Sprintf(reviewAuditKey, roundID), "gateway/xai/grok-4.7", "grok")
	geminiID := mkAudit(fmt.Sprintf(familyAuditKey, roundID, "gemini"), "gateway/google/gemini-3-pro", "gemini")
	deepseekID := mkAudit(fmt.Sprintf(familyAuditKey, roundID, "deepseek"), "gateway/deepseek/deepseek-r2", "deepseek")
	mistralID := mkAudit(fmt.Sprintf(familyAuditKey, roundID, "mistral"), "gateway/mistral/mistral-large", "mistral")

	if _, err := a.s.db.W.Exec(`UPDATE work_log SET audit_id = ? WHERE id = ?`, primaryID, roundID); err != nil {
		t.Fatal(err)
	}

	mkGWTask("gw_primary", primaryID, "xai/grok-4.7", gatewayAnswered, 1)
	mkGWTask("gw_gemini", geminiID, "google/gemini-3-pro", gatewayAnswered, 1)
	mkGWTask("gw_deepseek", deepseekID, "deepseek/deepseek-r2", gatewayAnswered, 1)
	mkGWTask("gw_mistral", mistralID, "mistral/mistral-large", gatewayAnsweredEmpty, 1)

	// C4 test: primary has TWO distinct findings on the exact same file & adjacent lines with overlapping wording.
	p1 := mkFinding(primaryID, 1, "Auth token verifier accepts expired session token", "internal/auth.go", 40, "medium", "Auth token verifier checks signature without checking expired session token timestamp.")
	p2 := mkFinding(primaryID, 2, "Auth token verifier accepts revoked session token", "internal/auth.go", 41, "medium", "Auth token verifier checks signature without checking revoked session token blocklist.")

	// H11 test: gemini corroborates p1 at CRITICAL severity -> must upgrade p1 from medium to critical!
	g1 := mkFinding(geminiID, 1, "Critical expired session token bypass in auth verifier", "internal/auth.go", 40, "critical", "Auth token verifier checks signature without checking expired session token timestamp allowing replay.")

	// Unique finding by deepseek -> must be promoted onto primary with origin_audit_id=deepseekID!
	d1 := mkFinding(deepseekID, 1, "SQL query drops transaction rollback on error", "internal/store.go", 99, "high", "Transaction rollback is skipped when statement fails.")

	// Settle council siblings!
	primary, err := a.s.auditRow(a.ctx, primaryID)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.s.loadFindings(a.ctx, primary); err != nil {
		t.Fatal(err)
	}
	review := &roundRow{id: roundID, issueID: iss.ID, key: iss.Key, createdAt: now}
	st := &stepRow{userID: a.admin.User.ID, projectID: a.p.ID}
	waitMsg, err := a.s.settleCouncilSiblings(a.ctx, st, review, nil, primary, now+1000)
	if err != nil || waitMsg != "" {
		t.Fatalf("settleCouncilSiblings = %q, %v", waitMsg, err)
	}

	// H12 idempotency: settling again must be a strict no-op (no double telemetry or duplicate rows).
	if waitMsg2, err := a.s.settleCouncilSiblings(a.ctx, st, review, nil, primary, now+2000); err != nil || waitMsg2 != "" {
		t.Fatalf("second settleCouncilSiblings = %q, %v", waitMsg2, err)
	}

	// Verify 4 telemetry rows recorded ONCE (1 per family: grok, gemini, deepseek, mistral).
	var qcrCount int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM quality_check_runs WHERE category = ? AND issue_id = ?`, pipeline.CategoryMultiModel, iss.ID).Scan(&qcrCount); err != nil || qcrCount != 4 {
		t.Fatalf("H12: expected exactly 4 multi_model quality_check_runs (no double-settle), got %d (err=%v)", qcrCount, err)
	}

	// Verify C4: p1 and p2 are NEVER linked to each other, and SQL CHECK prevents same-audit links.
	var sameAuditLinks int
	_ = a.s.db.R.QueryRow(`SELECT count(*) FROM code_audit_finding_links WHERE canonical_audit_id = sibling_audit_id`).Scan(&sameAuditLinks)
	if sameAuditLinks != 0 {
		t.Fatalf("C4 violated: found %d same-audit links", sameAuditLinks)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_finding_links(canonical_finding_id, sibling_finding_id, canonical_audit_id, sibling_audit_id, family, created_at)
		VALUES (?, ?, ?, ?, 'grok', ?)`, p1, p2, primaryID, primaryID, now); err == nil {
		t.Fatal("C4 SQL CHECK constraint failed to reject same-audit finding link")
	}

	// Verify H11: p1 was upgraded to critical with consensus prefix, p2 remains separate medium,
	// and d1 was promoted onto primary as ordinal 3 with origin_audit_id = deepseekID.
	if len(primary.Findings) != 3 {
		t.Fatalf("expected 3 findings on canonical primary (2 own + 1 promoted from deepseek), got %d: %+v", len(primary.Findings), primary.Findings)
	}
	if primary.Findings[0].Severity != "critical" || !strings.Contains(primary.Findings[0].Title, "2x consensus") {
		t.Fatalf("H11 violated: primary finding 1 not upgraded to critical with consensus: %+v", primary.Findings[0])
	}
	if primary.Findings[1].Severity != "medium" {
		t.Fatalf("C4 violated: distinct finding p2 was altered: %+v", primary.Findings[1])
	}
	if !strings.Contains(primary.Findings[2].Title, "[deepseek]") || primary.Findings[2].Severity != "high" {
		t.Fatalf("expected deepseek finding promoted as ordinal 3, got %+v", primary.Findings[2])
	}
	var originID int64
	if err := a.s.db.R.QueryRow(`SELECT coalesce(origin_audit_id, 0) FROM code_audit_findings WHERE audit_id = ? AND ordinal = 3`, primaryID).Scan(&originID); err != nil || originID != deepseekID {
		t.Fatalf("expected promoted finding origin_audit_id=%d, got %d (err=%v)", deepseekID, originID, err)
	}

	// Mark canonical findings: 1=fixed (primary + gemini), 2=fixed (primary only), 3=rejected (deepseek only).
	if _, err := a.s.MarkAuditFindings(a.ctx, a.admin, MarkFindings{
		IDs:   []string{fmt.Sprintf("%d.1", primaryID), fmt.Sprintf("%d.2", primaryID)},
		State: "fixed",
		Note:  "fixed both auth bugs",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.MarkAuditFindings(a.ctx, a.admin, MarkFindings{
		IDs:   []string{fmt.Sprintf("%d.3", primaryID)},
		State: "rejected",
		Note:  "tx rolls back via defer",
	}); err != nil {
		t.Fatal(err)
	}

	// Verify atomic propagation to sibling rows g1 and d1!
	var g1State, d1State string
	_ = a.s.db.R.QueryRow(`SELECT state FROM code_audit_findings WHERE id = ?`, g1).Scan(&g1State)
	_ = a.s.db.R.QueryRow(`SELECT state FROM code_audit_findings WHERE id = ?`, d1).Scan(&d1State)
	if g1State != "fixed" || d1State != "rejected" {
		t.Fatalf("expected sibling verdicts propagated (g1=fixed, d1=rejected), got g1=%q d1=%q", g1State, d1State)
	}

	// Verify H14: OpenLLMs /feedback reports exact per-family counts without
	// crediting primary with deepseek's promoted finding!
	a.s.ReportReviewFeedback(a.ctx)
	byReq := map[string]feedbackReport{}
	for _, r := range gw.reports {
		byReq[r.requestID] = r
	}
	if r := byReq["gw_primary"]; r.verified != 2 || r.falsePos != 0 || r.noFindings {
		t.Fatalf("H14 primary OpenLLMs feedback polluted: got %+v, want verified=2 falsePos=0", r)
	}
	if r := byReq["gw_gemini"]; r.verified != 1 || r.falsePos != 0 || r.noFindings {
		t.Fatalf("H14 gemini OpenLLMs feedback wrong: got %+v, want verified=1 falsePos=0", r)
	}
	if r := byReq["gw_deepseek"]; r.verified != 0 || r.falsePos != 1 || r.noFindings {
		t.Fatalf("H14 deepseek OpenLLMs feedback wrong: got %+v, want verified=0 falsePos=1", r)
	}
	if r := byReq["gw_mistral"]; !r.noFindings || r.verified != 0 || r.falsePos != 0 {
		t.Fatalf("H14 mistral OpenLLMs no_findings wrong: got %+v, want noFindings=true", r)
	}

	// Verify PipelineEfficacy reflects exact fixed/rejected counts on multi_model rows!
	eff, err := a.s.PipelineEfficacy(a.ctx, a.admin, a.p.Key, "acme/app", 30)
	if err != nil {
		t.Fatal(err)
	}
	statByCheck := map[string]pipeline.CheckEfficacyStat{}
	for _, st := range eff.ByCheck {
		if st.Category == pipeline.CategoryMultiModel {
			statByCheck[st.CheckName] = st
		}
	}
	if statByCheck["council_grok"].Fixed != 2 || statByCheck["council_grok"].Rejected != 0 {
		t.Fatalf("council_grok efficacy wrong: %+v", statByCheck["council_grok"])
	}
	if statByCheck["council_gemini"].Fixed != 1 || statByCheck["council_gemini"].Rejected != 0 {
		t.Fatalf("council_gemini efficacy wrong: %+v", statByCheck["council_gemini"])
	}
	if statByCheck["council_deepseek"].Fixed != 0 || statByCheck["council_deepseek"].Rejected != 1 {
		t.Fatalf("council_deepseek efficacy wrong: %+v", statByCheck["council_deepseek"])
	}

	// Verify bidirectional propagation: marking sibling g1 directly as rejected
	// by a human updates canonical p1 too!
	if _, err := a.s.MarkAuditFindings(a.ctx, a.admin, MarkFindings{
		IDs:   []string{fmt.Sprintf("%d.1", geminiID)},
		State: "rejected",
		Note:  "re-evaluated on sibling",
	}); err != nil {
		t.Fatal(err)
	}
	var p1State string
	_ = a.s.db.R.QueryRow(`SELECT state FROM code_audit_findings WHERE id = ?`, p1).Scan(&p1State)
	if p1State != "rejected" {
		t.Fatalf("bidirectional propagation failed: canonical p1 state=%q, want rejected", p1State)
	}

	// Verify reopenUnverified reopens linked sibling findings too!
	a.s.reopenUnverified(a.ctx, primaryID)
	_ = a.s.db.R.QueryRow(`SELECT state FROM code_audit_findings WHERE id = ?`, p1).Scan(&p1State)
	_ = a.s.db.R.QueryRow(`SELECT state FROM code_audit_findings WHERE id = ?`, g1).Scan(&g1State)
	if p1State != "open" || g1State != "open" {
		t.Fatalf("reopenUnverified should reopen both canonical and linked sibling: p1=%q g1=%q", p1State, g1State)
	}

	// Verify M1: after review-round:<id>:check exists, an agent CANNOT bypass
	// refuseMarkAfterCheck by marking a sibling finding directly OR canonical!
	mkAudit(fmt.Sprintf(checkAuditKey, roundID), "claude/sonnet", "")
	// Mark p1 & g1 fixed first, then try to reject via agent on sibling directly.
	if _, err := a.s.MarkAuditFindings(a.ctx, a.admin, MarkFindings{
		IDs:   []string{fmt.Sprintf("%d.1", primaryID)},
		State: "fixed",
		Note:  "fixed",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.MarkAuditFindings(a.ctx, a.ag, MarkFindings{
		IDs:      []string{fmt.Sprintf("%d.1", geminiID)},
		State:    "rejected",
		Note:     "trying to bypass check via sibling",
		Evidence: "internal/auth.go:40",
	}); err == nil {
		t.Fatal("M1 violated: agent bypassed refuseMarkAfterCheck by marking sibling finding directly")
	}
}

// TestMultiModelCouncilReportOpenLLMsDisabled verifies H14: when
// multi_model.report_openllms=false, gateway_tasks records report_feedback=0
// and ReportReviewFeedback skips sending OpenLLMs /feedback.
func TestMultiModelCouncilReportOpenLLMsDisabled(t *testing.T) {
	a, box := auditAPEnv(t)
	gw := &taskLLM{LLM: a.s.LLM, tasks: map[string]*gatewayTask{}}
	a.s.LLM = gw
	if err := a.s.EnsureLLMGateway(a.ctx, GatewaySetup{
		BaseURL:    "https://openllms.test",
		APIKey:     "k",
		Extensions: GatewayExtensions,
	}); err != nil {
		t.Fatal(err)
	}

	off := false
	on := true
	fams := []string{"grok", "gemini"}
	if _, err := a.s.SavePipeline(a.ctx, a.admin, a.p.Key, "", pipeline.SaveOverrideInput{
		Overrides: pipeline.ConfigOverride{
			MultiModel: &pipeline.MultiModelOverride{
				Enabled:        &on,
				Families:       &fams,
				ReportOpenLLMs: &off,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "High-risk no-feedback", Agent: "claude", Priority: "urgent"})
	a.finish(first.Key)
	a.grokPR(first.ID, 22, "def456")
	a.stopWith("Shipped #22.")
	st := a.step()
	if _, err := a.s.db.W.Exec(`INSERT INTO review_triage(round_id, issue_id, project_id, repo, head, rule, action, features, created_at)
		VALUES (?, ?, ?, 'acme/app', 'def456', 'floor:sensitive_path', 'review', '{"files":2,"added":25,"sensitive":["internal/auth/login.go"]}', 0)`,
		st.reviewID.Int64, first.ID, a.p.ID); err != nil {
		t.Fatal(err)
	}
	a.tick(61 * time.Second)
	a.s.Wait()

	// Claim the gemini sibling job and start its gateway task.
	var gemJob *RunnerClaim
	for range 3 {
		w := a.poll(a.admin, box, RunnerPoll{})
		if w.Job == nil {
			break
		}
		if agentJobOf(t, w.Job).GatewayTargetFamily == "gemini" {
			gemJob = w.Job
			break
		}
	}
	if gemJob == nil {
		t.Fatal("expected gemini gateway job")
	}
	if !agentJobOf(t, gemJob).GatewayNoFeedback {
		t.Fatal("H14 violated: expected GatewayNoFeedback=true when report_openllms=false")
	}
	v, err := a.s.StartGatewayTask(a.ctx, a.admin, gemJob.ID, "prompt", strings.NewReader("tar"), 3)
	if err != nil || v.ID == "" {
		t.Fatalf("StartGatewayTask = %+v, %v", v, err)
	}
	// Mark answered empty and run ReportReviewFeedback -> must send 0 reports!
	if _, err := a.s.db.W.Exec(`UPDATE gateway_tasks SET answered = ? WHERE task_id = ?`, gatewayAnsweredEmpty, v.ID); err != nil {
		t.Fatal(err)
	}
	a.s.ReportReviewFeedback(a.ctx)
	if len(gw.reports) != 0 {
		t.Fatalf("H14 violated: sent %d OpenLLMs feedback reports when report_openllms=false: %+v", len(gw.reports), gw.reports)
	}
}

// TestMultiModelCouncilRequestKeySites verifies H12 across all request_key
// helper, lifecycle, wakeup, cleanup, PR carryover, and followup sites.
func TestMultiModelCouncilRequestKeySites(t *testing.T) {
	// Key parsing helpers.
	if got := roundOfKey("review-round:42:family:gemini"); got != 42 {
		t.Fatalf("roundOfKey(family) = %d, want 42", got)
	}
	if got := roundOfKey("review-round:42:family:mistral:floor"); got != 42 {
		t.Fatalf("roundOfKey(family:floor) = %d, want 42", got)
	}
	if got := roundFamilyOfKey("review-round:42:family:deepseek"); got != "deepseek" {
		t.Fatalf("roundFamilyOfKey = %q, want deepseek", got)
	}
	if got := roundFamilyOfKey("review-round:42:family:mistral:floor"); got != "mistral" {
		t.Fatalf("roundFamilyOfKey(floor) = %q, want mistral", got)
	}
	if isFamilyAuditKey("review-round:42:sonnet") || isFamilyAuditKey("review-round:42:family:bad:extra") {
		t.Fatal("isFamilyAuditKey matched non-family key")
	}

	a, _ := auditAPEnv(t)
	now := a.clockNow().UnixMilli()
	iss := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Key sites", Agent: "claude"})
	a.linkPR(iss.ID, 55, "sha55")
	var prID, forgeID int64
	_ = a.s.db.R.QueryRow(`SELECT id, forge_id FROM pull_requests WHERE number = 55`).Scan(&prID, &forgeID)
	rRes, _ := a.s.db.W.Exec(`INSERT INTO work_log(issue_id, kind, state, created_at, updated_at) VALUES (?, 'review', 'pending', ?, ?)`, iss.ID, now, now)
	roundID, _ := rRes.LastInsertId()

	sibKey := fmt.Sprintf(familyAuditKey, roundID, "gemini")
	sRes, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, model, request_key, purpose, owner_id, created_at)
		VALUES (?, ?, 'acme/app', 'branch', 'feat', 'done', 'gateway/google/gemini-3-pro', ?, 'review', ?, ?)`,
		a.p.ID, forgeID, sibKey, a.admin.User.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	sibID, _ := sRes.LastInsertId()

	// roundHasFinishedAudit recognizes finished :family: sibling.
	if !a.s.roundHasFinishedAudit(a.ctx, roundID) {
		t.Fatal("H12: roundHasFinishedAudit failed to recognize finished :family: sibling")
	}

	// followups.go messageTask resolves issue ID for :family: sibling.
	taskID, bound := messageTask(a.ctx, a.s.db.R, fmt.Sprintf("audit:%d", sibID))
	if !bound || taskID != iss.ID {
		t.Fatalf("H12: messageTask(audit:%d) = (%d, %v), want (%d, true)", sibID, taskID, bound, iss.ID)
	}

	// carriedAudits excludes :family: sibling even if pr_id is set.
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET pr_id = ?, purpose = '' WHERE id = ?`, prID, sibID); err != nil {
		t.Fatal(err)
	}
	carried, err := a.s.carriedAudits(a.ctx, prID)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(carried, sibID) {
		t.Fatalf("H12: carriedAudits should exclude :family: sibling %d to avoid duplicate PR findings", sibID)
	}

	// cancelRoundAudits cancels queued/running :family: sibling.
	qRes, _ := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, model, request_key, purpose, owner_id, created_at)
		VALUES (?, ?, 'acme/app', 'branch', 'feat', 'queued', '', ?, 'review', ?, ?)`,
		a.p.ID, forgeID, fmt.Sprintf(familyAuditKey, roundID, "deepseek"), a.admin.User.ID, now)
	qID, _ := qRes.LastInsertId()
	a.s.cancelRoundAudits(a.ctx, roundID)
	var qStatus string
	_ = a.s.db.R.QueryRow(`SELECT status FROM code_audits WHERE id = ?`, qID).Scan(&qStatus)
	if qStatus != AuditCancelled {
		t.Fatalf("H12: cancelRoundAudits did not cancel :family: sibling (status=%q)", qStatus)
	}

	// Verify modelFamilyOf covers mistral, codestral, devstral, o1/o3/o4, grok, claude, gemini, deepseek.
	for model, want := range map[string]string{
		"mistral/codestral-2501": "mistral",
		"devstral-small":         "mistral",
		"openai/o3-mini":         "gpt",
		"deepseek/deepseek-r2":   "deepseek",
		"google/gemini-3-pro":    "gemini",
		"xai/grok-4.7-high":      "grok",
		"anthropic/claude-opus":  "claude",
	} {
		if got := modelFamilyOf(model); got != want {
			t.Errorf("modelFamilyOf(%q) = %q, want %q", model, got, want)
		}
	}
	// Verify JSON marshaling of new AgentJob fields round-trips cleanly.
	raw, _ := json.Marshal(AgentJob{CLI: GatewayCLI, Model: "audit", GatewayTargetFamily: "mistral", GatewayNoFeedback: true})
	var dec AgentJob
	if err := json.Unmarshal(raw, &dec); err != nil || dec.GatewayTargetFamily != "mistral" || !dec.GatewayNoFeedback {
		t.Fatalf("AgentJob round-trip failed: %+v (%v)", dec, err)
	}
}
