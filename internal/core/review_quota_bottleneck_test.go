package core

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestLowClaudeQuotaHighStakesGatewayPassesExcludeClaudeAndPaidAllowed proves
// that under low Claude quota on a high-stakes pre-PR review, Waypoint
// delegates non-Claude frontier routing to OpenLLMs by sending
// routing.exclude_families=["claude"], routing.paid="allowed", and the full
// trustedAuditBar quality bar — without lowering standards or duplicating
// OpenLLMs's quota tracking (WP-3004, OPEN-966).
func TestLowClaudeQuotaHighStakesGatewayPassesExcludeClaudeAndPaidAllowed(t *testing.T) {
	a, box, g := firstEnv(t)
	g.heads["wp-offclaude-openllms-paid"] = shippedHead
	a.s.Forges = sameRepoForge{g}

	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/tasks" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"task_wp3004_1","status":"queued","served_by":"antigravity-gemini/gemini-helium-high"}`)
	}))
	defer srv.Close()
	if err := a.s.EnsureLLMGateway(a.ctx, GatewaySetup{
		BaseURL:    srv.URL,
		APIKey:     "olm_test",
		Extensions: []string{GatewayRoutes, GatewayRouting, GatewayExclude, GatewayTasks},
	}); err != nil {
		t.Fatal(err)
	}
	a.s.LLM = &httpLLM{http: srv.Client()}

	// Claude 5h quota near exhaustion (88%).
	fiveReset := a.clockNow().Add(2 * time.Hour).UTC().Truncate(time.Second)
	a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, a.clockNow().UnixMilli(), QuotaPoolClaude, "five_hour", 88.0, fiveReset.UnixMilli(), "box")

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "High stakes OpenLLMs family routing", Agent: "claude", Priority: "urgent"})
	a.take(task.Key, SessionHint{})
	if res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) {
		in.Head = "wp-offclaude-openllms-paid"
		in.Title = task.Title
	}); err != nil || res.Held == "" {
		t.Fatalf("ship = %+v, %v", res, err)
	}
	a.stopWith("Ready for high-stakes review.")
	roundID := a.step().reviewID.Int64
	a.exec2(`UPDATE review_triage SET rule = 'floor:sensitive_path', features = '{"files":1,"added":45,"sensitive":["internal/auth/login.go"]}' WHERE round_id = ?`, roundID)

	a.tick(61 * time.Second)
	a.s.Wait()

	w := a.poll(a.admin, box, RunnerPoll{})
	if w.Job == nil || w.Job.Kind != JobAudit {
		t.Fatalf("expected gateway audit job, got %+v", w.Job)
	}
	aj := agentJobOf(t, w.Job)
	if aj.CLI != GatewayCLI || aj.Model != gatewayAuditModel {
		t.Fatalf("job CLI/model = %s/%s, want gateway/audit", aj.CLI, aj.Model)
	}
	if aj.GatewayWeakest != trustedAuditBar {
		t.Fatalf("GatewayWeakest = %q, want %q", aj.GatewayWeakest, trustedAuditBar)
	}
	if aj.GatewayPaid != "allowed" {
		t.Fatalf("GatewayPaid = %q, want %q under low Claude quota", aj.GatewayPaid, "allowed")
	}
	if !slices.Contains(aj.GatewayExcludeFamilies, "claude") {
		t.Fatalf("GatewayExcludeFamilies = %v, want claude excluded", aj.GatewayExcludeFamilies)
	}
	if !slices.Contains(aj.GatewayExclude, "*claude*") {
		t.Fatalf("GatewayExclude = %v, want backward-compat *claude* glob", aj.GatewayExclude)
	}

	// Verify StartGatewayTask forwards routing.exclude_families, routing.paid,
	// and routing.weakest to OpenLLMs POST /v1/tasks.
	archive := bytes.NewReader([]byte("fake-tar-archive"))
	view, err := a.s.StartGatewayTask(a.ctx, a.admin, w.Job.ID, "Audit high-stakes change.", archive, int64(archive.Len()))
	if err != nil {
		t.Fatalf("StartGatewayTask: %v", err)
	}
	if view.ID != "task_wp3004_1" {
		t.Fatalf("view = %+v, want task_wp3004_1", view)
	}
	rt, _ := gotBody["routing"].(map[string]any)
	if rt == nil {
		t.Fatalf("POST /v1/tasks body missing routing: %+v", gotBody)
	}
	if rt["paid"] != "allowed" || !weakestMatches(rt["weakest"], trustedAuditBar) {
		t.Fatalf("POST /v1/tasks routing = %+v, want paid=allowed weakest=%q", rt, trustedAuditBar)
	}
	rawExFams, _ := rt["exclude_families"].([]any)
	if len(rawExFams) != 1 || rawExFams[0] != "claude" {
		t.Fatalf("POST /v1/tasks routing.exclude_families = %#v, want [claude]", rt["exclude_families"])
	}
}

// TestLowClaudeQuotaHighStakesFallsBackToAntigravityGeminiWithParallelCompanion
// reproduces the FS-41 / WP-3004 scenario: Claude quota is exhausted (88% 5h),
// Cursor is unavailable, primary gateway/audit fails at trustedAuditBar, and
// Antigravity Gemini has plenty of quota (15% week). Waypoint must:
//  1. Route :other to healthy Antigravity Gemini (meeting trustedAuditBar)
//     instead of deferring until Claude quota resets.
//  2. Automatically launch a parallel OpenLLMs cross-family companion audit
//     excluding ["claude", "gemini"] at reviewFloorBar (so OpenLLMs picks Muse
//     Ember 1.1 / DeepSeek 1214 / Qwen4 without Waypoint tracking their quota).
//  3. Merge and deduplicate findings from both reviews (consensus + unique
//     cross-family findings) and ship armed once clean.
func TestLowClaudeQuotaHighStakesFallsBackToAntigravityGeminiWithParallelCompanion(t *testing.T) {
	t.Run("merges findings from Gemini frontier and parallel OpenLLMs cross-family companion", func(t *testing.T) {
		a, box, g := firstEnv(t)
		g.heads["wp-gemini-companion-merge"] = shippedHead
		a.s.Forges = sameRepoForge{g}

		// Runner supports claude, antigravity (with discovered helium), and gateway_audit.
		a.exec2(`UPDATE runners SET clis = '[{"name":"claude"},{"name":"antigravity","models":[{"id":"gemini-helium","label":"Gemini Helium"}]}]' WHERE id = ?`, box.ID)
		// Claude 5h near exhaustion (88%); Antigravity Gemini healthy (15% week, 10% 5h).
		now := a.clockNow()
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "five_hour", 88.0, now.Add(2*time.Hour).UnixMilli(), "box")
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolAntigravityGemini, "seven_day", 15.0, now.Add(5*24*time.Hour).UnixMilli(), "box")

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "High stakes auth with Gemini + companion", Agent: "claude", Priority: "urgent"})
		a.take(task.Key, SessionHint{})
		if res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) {
			in.Head = "wp-gemini-companion-merge"
			in.Title = task.Title
		}); err != nil || res.Held == "" {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		a.stopWith("Ready for high-stakes review.")
		roundID := a.step().reviewID.Int64
		a.exec2(`UPDATE review_triage SET rule = 'floor:sensitive_path', features = '{"files":1,"added":45,"sensitive":["internal/auth/login.go"]}' WHERE round_id = ?`, roundID)

		// Step 1: Primary gateway/audit starts at trustedAuditBar and fails with no_model_at_bar.
		a.tick(61 * time.Second)
		a.s.Wait()
		w1 := a.poll(a.admin, box, RunnerPoll{})
		if w1.Job == nil || agentJobOf(t, w1.Job).CLI != GatewayCLI {
			t.Fatalf("expected primary gateway/audit job, got %+v", w1.Job)
		}
		if _, err := a.s.FinishRunnerJob(a.ctx, a.admin, w1.Job.ID, RunnerFinish{
			State:  "failed",
			Result: json.RawMessage(`{"gateway_error":"` + gatewayNoModelAtBar + `"}`),
			Error:  "HTTP 503: no model at the quality bar",
		}); err != nil {
			t.Fatal(err)
		}
		a.s.Wait()

		// Step 2: Next tick swaps to :other on healthy Antigravity Gemini (NOT deferred!)
		// AND launches the parallel OpenLLMs cross-family companion!
		a.tick(time.Second)
		a.s.Wait()

		if bp := roundBeforePR(a.ctx, a.s.db.R, roundID); bp != nil && bp.QuotaDeferred {
			t.Fatalf("round was deferred despite healthy Antigravity Gemini fallback: %+v", bp)
		}
		var otherID int64
		var otherWeakest string
		if err := a.s.db.R.QueryRow(`SELECT id, weakest FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)+":other").Scan(&otherID, &otherWeakest); err != nil {
			t.Fatalf("expected :other audit on Antigravity Gemini: %v", err)
		}
		if otherWeakest != trustedAuditBar {
			t.Fatalf(":other weakest = %q, want %q", otherWeakest, trustedAuditBar)
		}
		otherAu, err := a.s.auditRow(a.ctx, otherID)
		if err != nil {
			t.Fatal(err)
		}
		if len(otherAu.Models) == 0 || !strings.HasPrefix(otherAu.Models[0], "antigravity/gemini-") {
			t.Fatalf(":other models = %v, want antigravity/gemini-*", otherAu.Models)
		}

		// Verify parallel cross-family OpenLLMs companion launched alongside :other.
		var compID int64
		var compWeakest string
		if err := a.s.db.R.QueryRow(`SELECT id, weakest FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)+":family:cross").Scan(&compID, &compWeakest); err != nil {
			t.Fatalf("expected parallel cross-family companion audit: %v", err)
		}
		if compWeakest != reviewFloorBar {
			t.Fatalf("companion weakest = %q, want %q", compWeakest, reviewFloorBar)
		}

		// Poll both queued jobs: one is Antigravity Gemini, one is gateway/audit companion.
		jA := a.poll(a.admin, box, RunnerPoll{})
		jB := a.poll(a.admin, box, RunnerPoll{})
		if jA.Job == nil || jB.Job == nil {
			t.Fatalf("expected 2 parallel audit jobs (Gemini + OpenLLMs companion), got jA=%+v jB=%+v", jA.Job, jB.Job)
		}
		var gemJob, compJob *RunnerClaim
		if agentJobOf(t, jA.Job).CLI == assessorCLI {
			gemJob, compJob = jA.Job, jB.Job
		} else {
			gemJob, compJob = jB.Job, jA.Job
		}
		compAJ := agentJobOf(t, compJob)
		if compAJ.CLI != GatewayCLI || compAJ.Model != gatewayAuditModel {
			t.Fatalf("companion job = %s/%s, want gateway/audit", compAJ.CLI, compAJ.Model)
		}
		if !slices.Contains(compAJ.GatewayExcludeFamilies, "claude") || !slices.Contains(compAJ.GatewayExcludeFamilies, "gemini") {
			t.Fatalf("companion GatewayExcludeFamilies = %v, want both claude and gemini excluded", compAJ.GatewayExcludeFamilies)
		}
		if compAJ.GatewayPaid != "fallback" {
			t.Fatalf("companion GatewayPaid = %q, want fallback", compAJ.GatewayPaid)
		}

		// Finish Gemini frontier audit with 1 finding; companion is still running -> round waits for companion.
		gemPayload, _ := json.Marshal(map[string]any{
			"summary": "Found 1 auth issue.",
			"findings": []map[string]any{{
				"title":    "Missing token expiry check",
				"path":     "internal/auth/login.go",
				"line":     42,
				"severity": "medium",
				"problem":  "Expired session tokens are accepted when clock skew is negative.",
			}},
		})
		if _, err := a.s.FinishRunnerJob(a.ctx, a.admin, gemJob.ID, RunnerFinish{
			State: "done", Result: json.RawMessage(`{"answer":` + mustJSONStr(string(gemPayload)) + `}`),
		}); err != nil {
			t.Fatal(err)
		}
		a.s.Wait()
		a.tick(reviewAuditRecheck + time.Second)
		if st := a.step(); st.state != StepWaiting {
			t.Fatalf("step = %+v while parallel companion is still running, want StepWaiting", st)
		}

		// Finish companion as DeepSeek 1214 raising the same auth issue at HIGH + 1 unique finding.
		compPayload, _ := json.Marshal(map[string]any{
			"summary": "Found 2 issues.",
			"findings": []map[string]any{
				{
					"title":    "Missing token expiry check",
					"path":     "internal/auth/login.go",
					"line":     42,
					"severity": "high",
					"problem":  "Expired session tokens bypass expiry validation.",
				},
				{
					"title":    "Unchecked error on audit write",
					"path":     "internal/auth/login.go",
					"line":     88,
					"severity": "medium",
					"problem":  "Audit log write failure is silently ignored.",
				},
			},
		})
		// Record gateway_tasks.served_by as StartGatewayTask/GatewayTask do in production
		// so gatewayAuditAnswered sets model = "gateway/deepseek/deepseek-v4.1-flash-1214".
		a.exec2(`INSERT INTO gateway_tasks(task_id, audit_id, job_id, model, served_by, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
			"task_comp_deepseek", compID, compJob.ID, gatewayAuditModel, "deepseek/deepseek-v4.1-flash-1214", a.clockNow().UnixMilli())
		if _, err := a.s.FinishRunnerJob(a.ctx, a.admin, compJob.ID, RunnerFinish{
			State:  "done",
			Result: json.RawMessage(`{"answer":` + mustJSONStr(string(compPayload)) + `}`),
		}); err != nil {
			t.Fatal(err)
		}
		a.s.Wait()
		a.tick(reviewAuditRecheck + time.Second)

		// Verify merged findings on :other audit: consensus upgraded severity to high,
		// and unique deepseek finding was promoted with [deepseek] tag.
		merged, err := a.s.auditRow(a.ctx, otherID)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.s.loadFindings(a.ctx, merged); err != nil {
			t.Fatal(err)
		}
		if len(merged.Findings) != 2 {
			t.Fatalf("merged findings = %d (%+v), want 2 (1 consensus + 1 unique deepseek)", len(merged.Findings), merged.Findings)
		}
		if merged.Findings[0].Severity != "high" || !strings.Contains(merged.Findings[0].Title, "2x consensus") || !strings.Contains(merged.Findings[0].Title, "deepseek") {
			t.Fatalf("consensus finding = %+v, want severity=high and 2x consensus with deepseek", merged.Findings[0])
		}
		if !strings.Contains(merged.Findings[1].Title, "[deepseek]") {
			t.Fatalf("unique companion finding = %+v, want [deepseek] provenance prefix", merged.Findings[1])
		}
	})

	t.Run("clean Gemini frontier plus clean companion ships armed PR without deferral", func(t *testing.T) {
		a, box, g := firstEnv(t)
		g.heads["wp-gemini-companion-clean"] = shippedHead
		a.s.Forges = sameRepoForge{g}

		a.exec2(`UPDATE runners SET clis = '[{"name":"claude"},{"name":"antigravity"}]' WHERE id = ?`, box.ID)
		now := a.clockNow()
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "five_hour", 88.0, now.Add(2*time.Hour).UnixMilli(), "box")
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolAntigravityGemini, "seven_day", 12.0, now.Add(5*24*time.Hour).UnixMilli(), "box")

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Clean high-stakes Gemini + companion", Agent: "claude", Priority: "urgent"})
		a.take(task.Key, SessionHint{})
		if res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) {
			in.Head = "wp-gemini-companion-clean"
			in.Title = task.Title
		}); err != nil || res.Held == "" {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		a.stopWith("Ready.")
		roundID := a.step().reviewID.Int64
		a.exec2(`UPDATE review_triage SET rule = 'floor:sensitive_path', features = '{"files":1,"added":45,"sensitive":["internal/auth/login.go"]}' WHERE round_id = ?`, roundID)

		a.tick(61 * time.Second)
		a.endAudit(box, "failed")
		a.tick(time.Second)

		// Finish both parallel jobs cleanly (0 findings).
		a.endAudit(box, "done")
		a.endAudit(box, "done")
		a.tick(reviewAuditRecheck + time.Second)
		a.s.Wait()

		if created, _, _, _ := g.snapshot(); len(created) != 1 {
			t.Fatalf("opened %d PRs after clean Gemini + companion review, want 1", len(created))
		}
		var armedAt *int64
		if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&armedAt); err != nil {
			t.Fatal(err)
		}
		if armedAt == nil {
			t.Fatalf("PR opened after clean Gemini + companion review was NOT armed")
		}
	})

	t.Run("companion failure after clean Gemini primary settles cleanly and ships armed PR", func(t *testing.T) {
		a, box, g := firstEnv(t)
		g.heads["wp-gemini-companion-fail"] = shippedHead
		a.s.Forges = sameRepoForge{g}

		a.exec2(`UPDATE runners SET clis = '[{"name":"claude"},{"name":"antigravity"}]' WHERE id = ?`, box.ID)
		now := a.clockNow()
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "five_hour", 88.0, now.Add(2*time.Hour).UnixMilli(), "box")
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolAntigravityGemini, "seven_day", 12.0, now.Add(5*24*time.Hour).UnixMilli(), "box")

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Clean Gemini + failing companion", Agent: "claude", Priority: "urgent"})
		a.take(task.Key, SessionHint{})
		if res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) {
			in.Head = "wp-gemini-companion-fail"
			in.Title = task.Title
		}); err != nil || res.Held == "" {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		a.stopWith("Ready.")
		roundID := a.step().reviewID.Int64
		a.exec2(`UPDATE review_triage SET rule = 'floor:sensitive_path', features = '{"files":1,"added":45,"sensitive":["internal/auth/login.go"]}' WHERE round_id = ?`, roundID)

		// Primary gateway fails -> swaps to :other (Gemini) + parallel companion.
		a.tick(61 * time.Second)
		a.endAudit(box, "failed")
		a.tick(time.Second)

		jA := a.poll(a.admin, box, RunnerPoll{})
		jB := a.poll(a.admin, box, RunnerPoll{})
		if jA.Job == nil || jB.Job == nil {
			t.Fatalf("expected 2 parallel jobs, got jA=%+v jB=%+v", jA.Job, jB.Job)
		}
		var gemJob, compJob *RunnerClaim
		if agentJobOf(t, jA.Job).CLI == assessorCLI {
			gemJob, compJob = jA.Job, jB.Job
		} else {
			gemJob, compJob = jB.Job, jA.Job
		}

		// Gemini primary finishes clean first while companion is still running.
		a.finishAudit(gemJob, "done")
		a.s.Wait()
		a.tick(reviewAuditRecheck + time.Second)
		if st := a.step(); st.state != StepWaiting {
			t.Fatalf("step = %+v while companion still running, want StepWaiting", st)
		}

		// Companion fails (e.g. OpenLLMs 503 no_matching_family).
		if _, err := a.s.FinishRunnerJob(a.ctx, a.admin, compJob.ID, RunnerFinish{
			State:  "failed",
			Result: json.RawMessage(`{"gateway_error":"` + gatewayNoMatchingFamily + `"}`),
			Error:  "HTTP 503: no matching family",
		}); err != nil {
			t.Fatal(err)
		}
		a.s.Wait()
		a.tick(reviewAuditRecheck + time.Second)
		a.s.Wait()

		if created, _, _, _ := g.snapshot(); len(created) != 1 {
			t.Fatalf("opened %d PRs after clean Gemini primary + failed companion, want 1", len(created))
		}
		var armedAt *int64
		if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&armedAt); err != nil {
			t.Fatal(err)
		}
		if armedAt == nil {
			t.Fatalf("PR was NOT armed after clean Gemini primary settled past failed companion")
		}
	})

	t.Run("companion timeout past patience after clean Gemini primary cancels companion and ships armed PR", func(t *testing.T) {
		a, box, g := firstEnv(t)
		g.heads["wp-gemini-companion-timeout"] = shippedHead
		a.s.Forges = sameRepoForge{g}

		a.exec2(`UPDATE runners SET clis = '[{"name":"claude"},{"name":"antigravity"}]' WHERE id = ?`, box.ID)
		now := a.clockNow()
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "five_hour", 88.0, now.Add(2*time.Hour).UnixMilli(), "box")
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolAntigravityGemini, "seven_day", 12.0, now.Add(5*24*time.Hour).UnixMilli(), "box")

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Clean Gemini + timed-out companion", Agent: "claude", Priority: "urgent"})
		a.take(task.Key, SessionHint{})
		if res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) {
			in.Head = "wp-gemini-companion-timeout"
			in.Title = task.Title
		}); err != nil || res.Held == "" {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		a.stopWith("Ready.")
		roundID := a.step().reviewID.Int64
		a.exec2(`UPDATE review_triage SET rule = 'floor:sensitive_path', features = '{"files":1,"added":45,"sensitive":["internal/auth/login.go"]}' WHERE round_id = ?`, roundID)

		// Primary gateway fails -> swaps to :other (Gemini) + parallel companion.
		a.tick(61 * time.Second)
		a.endAudit(box, "failed")
		a.tick(time.Second)

		jA := a.poll(a.admin, box, RunnerPoll{})
		jB := a.poll(a.admin, box, RunnerPoll{})
		if jA.Job == nil || jB.Job == nil {
			t.Fatalf("expected 2 parallel jobs, got jA=%+v jB=%+v", jA.Job, jB.Job)
		}
		var gemJob *RunnerClaim
		if agentJobOf(t, jA.Job).CLI == assessorCLI {
			gemJob = jA.Job
		} else {
			gemJob = jB.Job
		}

		// Gemini primary finishes clean first; companion stays running and never reports back.
		a.finishAudit(gemJob, "done")
		a.s.Wait()
		a.tick(reviewAuditRecheck + time.Second)
		if st := a.step(); st.state != StepWaiting {
			t.Fatalf("step = %+v while companion still within patience, want StepWaiting", st)
		}

		// Advance past councilSettlePatience (reviewAuditPatience + post-primary grace):
		// settleCouncilSiblings must cancel the stalled companion and ship/arm the PR.
		a.tick(reviewAuditPatience + councilSettleGrace + time.Minute)
		a.s.Wait()

		var compStatus string
		if err := a.s.db.R.QueryRow(`SELECT status FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)+":family:cross").Scan(&compStatus); err != nil {
			t.Fatalf("query companion status: %v", err)
		}
		if compStatus != AuditCancelled {
			t.Fatalf("timed-out companion status = %q, want %q", compStatus, AuditCancelled)
		}
		if created, _, _, _ := g.snapshot(); len(created) != 1 {
			t.Fatalf("opened %d PRs after companion timed out past patience, want 1", len(created))
		}
		var armedAt *int64
		if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&armedAt); err != nil {
			t.Fatal(err)
		}
		if armedAt == nil {
			t.Fatalf("PR was NOT armed after timed-out companion was cancelled")
		}
	})
}

// TestLowClaudeQuotaHighStakesFailsClosedWhenStandardsCannotBeUpheld proves
// that Waypoint continues insisting on code quality standards:
//   - If Antigravity Gemini is ALSO quota-held while Claude is low and OpenLLMs
//     has no model at trustedAuditBar, Waypoint defers cleanly (0 PRs, never
//     runs the held pool or lowers the bar).
//   - If the high-stakes Gemini primary fails while its floor-bar OpenLLMs
//     companion finishes with findings, Waypoint NEVER promotes the below-bar
//     companion to replace the failed high-stakes primary.
//   - Tier 1 / weak local models (gemini-flash, haiku) are still rejected at
//     trustedAuditBar while Helium (Tier 2) and Neon (Tier 3) qualify.
func TestLowClaudeQuotaHighStakesFailsClosedWhenStandardsCannotBeUpheld(t *testing.T) {
	t.Run("defers when both Claude and Antigravity Gemini pools are held", func(t *testing.T) {
		a, box, g := firstEnv(t)
		g.heads["wp-both-held"] = shippedHead
		a.s.Forges = sameRepoForge{g}

		a.exec2(`UPDATE runners SET clis = '[{"name":"claude"},{"name":"antigravity"}]' WHERE id = ?`, box.ID)
		now := a.clockNow()
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "five_hour", 88.0, now.Add(2*time.Hour).UnixMilli(), "box")
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolAntigravityGemini, "seven_day", 98.0, now.Add(3*24*time.Hour).UnixMilli(), "box")

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Both pools held", Agent: "claude", Priority: "urgent"})
		a.take(task.Key, SessionHint{})
		if res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) {
			in.Head = "wp-both-held"
			in.Title = task.Title
		}); err != nil || res.Held == "" {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		a.stopWith("Ready.")
		roundID := a.step().reviewID.Int64
		a.exec2(`UPDATE review_triage SET rule = 'floor:sensitive_path', features = '{"files":1,"added":45,"sensitive":["internal/auth/login.go"]}' WHERE round_id = ?`, roundID)

		a.tick(61 * time.Second)
		a.endAudit(box, "failed")
		a.tick(time.Second)
		a.s.Wait()

		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("opened %d PRs when both pools were held, want 0", len(created))
		}
		var agAudits int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE models LIKE '%antigravity%'`).Scan(&agAudits); err != nil {
			t.Fatal(err)
		}
		if agAudits != 0 {
			t.Fatalf("launched %d antigravity audits while Antigravity Gemini pool was at 98%% week_max, want 0", agAudits)
		}
		bp := roundBeforePR(a.ctx, a.s.db.R, roundID)
		if bp == nil || bp.QuotaFollowup == "" {
			t.Fatalf("expected clean deferral follow-up task, got before_pr=%+v", bp)
		}
	})

	t.Run("floor-bar companion never substitutes for failed high-stakes primary", func(t *testing.T) {
		a, box, g := firstEnv(t)
		g.heads["wp-no-floor-promote"] = shippedHead
		a.s.Forges = sameRepoForge{g}

		a.exec2(`UPDATE runners SET clis = '[{"name":"claude"},{"name":"antigravity"}]' WHERE id = ?`, box.ID)
		now := a.clockNow()
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "five_hour", 88.0, now.Add(2*time.Hour).UnixMilli(), "box")
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolAntigravityGemini, "seven_day", 12.0, now.Add(5*24*time.Hour).UnixMilli(), "box")

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "High-stakes primary fails", Agent: "claude", Priority: "urgent"})
		a.take(task.Key, SessionHint{})
		if res, err := a.ship(task.Key, ShipAuto, func(in *OpenPRInput) {
			in.Head = "wp-no-floor-promote"
			in.Title = task.Title
		}); err != nil || res.Held == "" {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		a.stopWith("Ready.")
		roundID := a.step().reviewID.Int64
		a.exec2(`UPDATE review_triage SET rule = 'floor:sensitive_path', features = '{"files":1,"added":45,"sensitive":["internal/auth/login.go"]}' WHERE round_id = ?`, roundID)

		// Fail primary gateway/audit -> swaps to :other (Antigravity Gemini) + parallel floor companion.
		a.tick(61 * time.Second)
		a.endAudit(box, "failed")
		a.tick(time.Second)

		jA := a.poll(a.admin, box, RunnerPoll{})
		jB := a.poll(a.admin, box, RunnerPoll{})
		var gemJob, compJob *RunnerClaim
		if agentJobOf(t, jA.Job).CLI == assessorCLI {
			gemJob, compJob = jA.Job, jB.Job
		} else {
			gemJob, compJob = jB.Job, jA.Job
		}
		// Floor companion finishes with a finding, while high-stakes Gemini primary FAILS.
		a.finishAudit(compJob, "done", "Minor style issue")
		a.finishAudit(gemJob, "failed")
		// Also fail the second slot of :other (helium) if queued.
		a.s.Wait()
		for range 2 {
			w := a.poll(a.admin, box, RunnerPoll{})
			if w.Job == nil {
				break
			}
			a.finishAudit(w.Job, "failed")
			a.s.Wait()
		}

		a.tick(time.Second)
		a.s.Wait()

		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("opened %d PRs after high-stakes primary failed, want 0", len(created))
		}
		bp := roundBeforePR(a.ctx, a.s.db.R, roundID)
		if bp == nil || bp.QuotaFollowup == "" {
			t.Fatalf("expected high-stakes round to defer instead of promoting floor companion, got before_pr=%+v", bp)
		}
	})

	t.Run("nonGatewayModelMeetsBar enforces tier discipline at trustedAuditBar", func(t *testing.T) {
		accept := []AgentModel{
			{CLI: "cursor", Model: "grok-4.7-high"},
			{CLI: "cursor", Model: "grok-4.7-medium"},
			{CLI: "cursor", Model: "grok-5-medium"},
			{CLI: "claude", Model: "claude-sonnet-5-5"},
			{CLI: "claude", Model: "claude-opus-5-5"},
			{CLI: assessorCLI, Model: "gemini-4-neon-high"},
			{CLI: assessorCLI, Model: "gemini-helium-high"},
		}
		for _, m := range accept {
			if !nonGatewayModelMeetsBar(m, trustedAuditBar) {
				t.Errorf("nonGatewayModelMeetsBar(%v, trustedAuditBar) = false, want true", m)
			}
		}
		reject := []AgentModel{
			{CLI: "cursor", Model: "grok-4.6-medium"},
			{CLI: "cursor", Model: "grok-4.6-high"},
			{CLI: "cursor", Model: "grok-4.7-low"},
			{CLI: "cursor", Model: "grok-5-low"},
			{CLI: assessorCLI, Model: "gemini-flash-high"},
			{CLI: assessorCLI, Model: "gemini-helium-low"},
			{CLI: "claude", Model: "haiku"},
			{CLI: "opencode", Model: "openllms/small-local"},
			{CLI: "opencode", Model: "deepseek/deepseek-v4.1-flash:free"},
		}
		for _, m := range reject {
			if nonGatewayModelMeetsBar(m, trustedAuditBar) {
				t.Errorf("nonGatewayModelMeetsBar(%v, trustedAuditBar) = true, want false", m)
			}
		}
	})

	t.Run("offClaudeAntigravityGeminiModels resolves discovered canonical Gemini families", func(t *testing.T) {
		yes := true

		// Only Helium discovered via CLI: Helium must come first with its discovered versioned ID.
		e1 := newEnv(t)
		if _, err := e1.s.RegisterRunner(e1.ctx, e1.admin, RunnerRegistration{
			Name: "helium-only-cli",
			CLIs: []RunnerCLI{{Name: assessorCLI, SignedIn: &yes, Models: []RunnerModel{{ID: "gemini-4-helium-high"}}}},
		}); err != nil {
			t.Fatal(err)
		}
		got1 := e1.s.offClaudeAntigravityGeminiModels(e1.ctx, e1.admin.ID())
		if len(got1) != 2 || got1[0].Model != "gemini-4-helium-high" || got1[1] != antigravityAuditModel {
			t.Fatalf("helium-only CLI discovery = %+v, want [gemini-4-helium-high, %v]", got1, antigravityAuditModel)
		}

		// Both Neon and Helium discovered via CLI: versioned Neon first, versioned Helium second.
		e2 := newEnv(t)
		if _, err := e2.s.RegisterRunner(e2.ctx, e2.admin, RunnerRegistration{
			Name: "both-gemini-cli",
			CLIs: []RunnerCLI{{Name: assessorCLI, SignedIn: &yes, Models: []RunnerModel{
				{ID: "gemini-5-neon-medium"},
				{ID: "gemini-4-helium-medium"},
			}}},
		}); err != nil {
			t.Fatal(err)
		}
		got2 := e2.s.offClaudeAntigravityGeminiModels(e2.ctx, e2.admin.ID())
		if len(got2) != 2 || got2[0].Model != "gemini-5-neon-high" || got2[1].Model != "gemini-4-helium-high" {
			t.Fatalf("both CLI discovery = %+v, want [gemini-5-neon-high, gemini-4-helium-high]", got2)
		}

		// Only Helium discovered via T3 surface: T3 fallback lookup resolves it and orders Helium first.
		e3 := newEnv(t)
		if _, err := e3.s.RegisterRunner(e3.ctx, e3.admin, RunnerRegistration{
			Name:     "helium-only-t3",
			T3Models: []RunnerT3Model{{Provider: assessorCLI, ID: "gemini-4-helium", Label: "Gemini 4 Helium"}},
		}); err != nil {
			t.Fatal(err)
		}
		got3 := e3.s.offClaudeAntigravityGeminiModels(e3.ctx, e3.admin.ID())
		if len(got3) != 2 || got3[0].Model != "gemini-4-helium-high" || got3[1] != antigravityAuditModel {
			t.Fatalf("helium-only T3 discovery = %+v, want [gemini-4-helium-high, %v]", got3, antigravityAuditModel)
		}
	})
}

// TestGatewayTaskRoutingFamiliesAndNoMatchingFamilyWireContract proves the
// OPEN-966 wire contract end-to-end: routing.families, routing.exclude_families,
// qwen/helium family recognition, fail-closed post-checks in gatewayView, and
// structured 503 no_matching_family handling (outcome "model", not retry loop).
func TestGatewayTaskRoutingFamiliesAndNoMatchingFamilyWireContract(t *testing.T) {
	t.Run("modelFamilyOf short-token and qwen/gemini boundary table", func(t *testing.T) {
		for _, tc := range []struct {
			model string
			want  string
		}{
			{"ollama-eshu/qwen4-35b-a3b", "qwen"},
			{"openrouter/qwen/qwq-32b", "qwen"},
			{"vendor/qvq-72b-preview", "qwen"},
			{"antigravity-gemini/gemini-helium-high", "gemini"},
			{"helium", "gemini"},
			{"google/neon-pro", "gemini"},
			{"google/hydrogen-4-medium", "gemini"},
			{"google/carbon-4-medium", "gemini"},
			{"google/argon-4-high", "gemini"},
			{"openai/o3-mini", "gpt"},
			{"openai/o4-mini", "gpt"},
			// Short-token false-positive guards: substrings embedded in other words must not match.
			{"vendor/carbonate-7b", ""},
			{"vendor/neonic-v1", ""},
			{"vendor/heliumx-8b", ""},
			{"vendor/hydrogens-pro", ""},
			{"vendor/argonaut-12b", ""},
			{"vendor/nemo3-large", ""},
			{"vendor/qwqer-7b", ""},
			{"vendor/qvq2-7b", ""},
			{"gateway/acme/mystery-model-1", ""},
		} {
			if got := modelFamilyOf(tc.model); got != tc.want {
				t.Errorf("modelFamilyOf(%q) = %q, want %q", tc.model, got, tc.want)
			}
		}
	})

	// Verify 503 no_matching_family maps cleanly to gatewayNoMatchingFamily and outcome "model".
	ref := &gatewayRefusal{status: http.StatusServiceUnavailable, code: gatewayNoMatchingFamily, msg: "no model in family qwen"}
	rv := gatewayRefusedView(ref)
	if rv.ErrorKind != gatewayNoMatchingFamily || rv.RetryAfter != 0 {
		t.Fatalf("gatewayRefusedView(no_matching_family) = %+v, want error_kind=%q retry_after=0", rv, gatewayNoMatchingFamily)
	}
	if out := gatewayOutcome(rv.ErrorKind); out != "model" {
		t.Fatalf("gatewayOutcome(%q) = %q, want model", rv.ErrorKind, out)
	}

	// Verify StartGatewayTask sends routing.families and gatewayView fails closed
	// when a gateway ignores routing.families or routing.exclude_families.
	a, box, _ := firstEnv(t)
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"task_qwen_1","status":"succeeded","served_by":"anthropic/claude-sonnet-5-5","result":{"text":"{}"}}`)
	}))
	defer srv.Close()
	if err := a.s.EnsureLLMGateway(a.ctx, GatewaySetup{
		BaseURL:    srv.URL,
		APIKey:     "olm_test",
		Extensions: []string{GatewayRoutes, GatewayRouting, GatewayExclude, GatewayTasks},
	}); err != nil {
		t.Fatal(err)
	}
	a.s.LLM = &httpLLM{http: srv.Client()}

	off := false
	au, err := a.s.RequestAudit(a.ctx, a.admin, AuditInput{
		Project:      a.p.Key,
		Comment:      &off,
		Models:       []string{"gateway/audit"},
		targetFamily: "qwen",
	})
	if err != nil {
		t.Fatal(err)
	}
	a.s.Wait()
	w := a.poll(a.admin, box, RunnerPoll{})
	if w.Job == nil {
		t.Fatalf("expected queued audit job for audit #%d", au.ID)
	}
	aj := agentJobOf(t, w.Job)
	if !slices.Equal(aj.GatewayFamilies, []string{"qwen"}) {
		t.Fatalf("GatewayFamilies = %v, want [qwen]", aj.GatewayFamilies)
	}
	archive := bytes.NewReader([]byte("fake-tar"))
	view, err := a.s.StartGatewayTask(a.ctx, a.admin, w.Job.ID, "Audit.", archive, int64(archive.Len()))
	if err != nil {
		t.Fatal(err)
	}
	rt, _ := gotBody["routing"].(map[string]any)
	rawFams, _ := rt["families"].([]any)
	if len(rawFams) != 1 || rawFams[0] != "qwen" {
		t.Fatalf("POST /v1/tasks routing.families = %#v, want [qwen]", rt["families"])
	}
	// Gateway answered with claude despite requesting qwen -> gatewayView fails closed!
	if view.Status != GatewayTaskFailed || view.ErrorKind != gatewayExcludedModel {
		t.Fatalf("gatewayView when unrequested family served = %+v, want failed/%s", view, gatewayExcludedModel)
	}
}

func mustJSONStr(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
