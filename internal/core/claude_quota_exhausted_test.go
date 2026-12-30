package core

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/opencode"
)

// When Claude Code quota is at 100%, audits whose gateway fails skip
// claude/sonnet, fall back to antigravity/gemini-4-neon-high (effort high),
// omit Claude Haiku helpers, and strip all appended fallbacks in askedModels
// (WP-2514).
func TestAuditFallsBackToAntigravityWhenClaudeQuotaExhausted(t *testing.T) {
	e := newBabysitEnv(t)
	taskGateway(t, e.s)
	now := e.clockNow()
	yes := true
	box := e.runner(e.admin, "dualbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{
			{Name: claudeCLI, Version: "2.1", SignedIn: &yes},
			{Name: assessorCLI, Version: "1.0", SignedIn: &yes},
		}
		r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
	})
	// Record 100% seven_day Claude Code quota.
	if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 100.0, now.Add(48*time.Hour).UnixMilli(), "dualbox"); err != nil {
		t.Fatal(err)
	}

	// 1. Default chain ending at gateway/audit falls back directly to antigravity/gemini-4-neon-high
	//    (skipping claude/sonnet) and omits Claude helpers on dispatch.
	chain := e.s.defaultAuditChain(e.ctx)
	gwOnly := []AgentModel{chain[len(chain)-1]}
	if gwOnly[0].CLI != GatewayCLI {
		t.Fatalf("defaultAuditChain tail = %+v, want gateway", gwOnly[0])
	}
	audit, err := e.s.RequestAudit(e.ctx, e.admin, AuditInput{
		Project: e.p.Key, Repo: "me/app", Target: "branch", Ref: "feat", Base: "main",
		Instructions: "find bugs", Models: auditModelNames(chain), owner: e.admin.User.ID,
		authorModel: "claude-sonnet-5-5",
	})
	if err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	got, err := e.s.GetAudit(e.ctx, e.admin, audit.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.JobID == nil {
		t.Fatalf("audit %d did not enqueue initial job: status=%s err=%q", got.ID, got.Status, got.Error)
	}
	// Initial gateway job must have omitted Claude helpers while Claude is at 100%.
	var gwInput AgentJob
	var raw string
	if err := e.s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE id = ?`, *got.JobID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(raw), &gwInput); err != nil {
		t.Fatal(err)
	}
	if gwInput.Helpers != nil {
		t.Fatalf("gateway audit attached Claude helpers at 100%% Claude quota: %+v", gwInput.Helpers)
	}

	// Claim the gateway job as the runner, then fail it with rate_limit ->
	// must fall back directly to antigravity/gemini-4-neon-high (skipping claude/sonnet).
	w := e.env.poll(e.admin, box, RunnerPoll{})
	if w.Job == nil || w.Job.ID != *got.JobID {
		t.Fatalf("claimed job = %+v, want %d", w.Job, *got.JobID)
	}
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, *got.JobID, RunnerFinish{
		State:  "failed",
		Error:  "The audit through the gateway failed (rate_limit): busy",
		Result: json.RawMessage(`{"gateway_error":"rate_limit"}`),
	}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	e.s.Wait()
	got, err = e.s.GetAudit(e.ctx, e.admin, audit.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != AuditRunning || got.JobID == nil {
		t.Fatalf("after gateway failure: status=%s job=%v attempts=%+v err=%q", got.Status, got.JobID, got.Attempts, got.Error)
	}
	if err := e.s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE id = ?`, *got.JobID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var fbInput AgentJob
	if err := json.Unmarshal([]byte(raw), &fbInput); err != nil {
		t.Fatal(err)
	}
	if fbInput.CLI != assessorCLI || fbInput.Model != assessorModel || fbInput.Effort != assessorEffort {
		t.Fatalf("fallback job = %s/%s (%s), want %s/%s (%s)", fbInput.CLI, fbInput.Model, fbInput.Effort, assessorCLI, assessorModel, assessorEffort)
	}
	if fbInput.Helpers != nil {
		t.Fatalf("antigravity fallback attached Claude helpers at 100%% Claude quota: %+v", fbInput.Helpers)
	}
	if gotAsked := askedModels(got); len(gotAsked) != len(chain) {
		t.Fatalf("askedModels = %v (len %d), want original chain len %d", gotAsked, len(gotAsked), len(chain))
	}

	// 2. Gemini-authored audit at 100% Claude Code quota falls back to
	//    antigravity/claude-sonnet-5-5-high (genuine cross-family Claude Sonnet on
	//    the antigravity:3p pool, no waiver needed).
	gemAudit, err := e.s.RequestAudit(e.ctx, e.admin, AuditInput{
		Project: e.p.Key, Repo: "me/app", Target: "branch", Ref: "feat-gem", Base: "main",
		Instructions: "find bugs", Models: auditModelNames(chain), owner: e.admin.User.ID,
		authorModel: "gemini-4-neon",
	})
	if err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	gotGem, err := e.s.GetAudit(e.ctx, e.admin, gemAudit.ID)
	if err != nil || gotGem.JobID == nil {
		t.Fatalf("gemini audit: %+v, err=%v", gotGem, err)
	}
	// Drain audit 1's fallback job first, then claim audit 2's gateway job.
	w2 := e.env.poll(e.admin, box, RunnerPoll{})
	if w2.Job != nil && w2.Job.ID != *gotGem.JobID {
		w2 = e.env.poll(e.admin, box, RunnerPoll{})
	}
	if w2.Job == nil || w2.Job.ID != *gotGem.JobID {
		t.Fatalf("claimed gemini audit job = %+v, want %d", w2.Job, *gotGem.JobID)
	}
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, *gotGem.JobID, RunnerFinish{
		State:  "failed",
		Error:  "The audit through the gateway failed (rate_limit): busy",
		Result: json.RawMessage(`{"gateway_error":"rate_limit"}`),
	}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	e.s.Wait()
	gotGem, err = e.s.GetAudit(e.ctx, e.admin, gemAudit.ID)
	if err != nil || gotGem.Status != AuditRunning || gotGem.JobID == nil {
		t.Fatalf("after gemini audit gateway failure: status=%s job=%v err=%q", gotGem.Status, gotGem.JobID, gotGem.Error)
	}
	if err := e.s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE id = ?`, *gotGem.JobID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var gemFB AgentJob
	if err := json.Unmarshal([]byte(raw), &gemFB); err != nil {
		t.Fatal(err)
	}
	if gemFB.CLI != assessorCLI || gemFB.Model != antigravitySonnetAuditModel.Model {
		t.Fatalf("gemini-authored fallback = %s/%s, want %s/%s", gemFB.CLI, gemFB.Model, assessorCLI, antigravitySonnetAuditModel.Model)
	}

	// 3. If claude/sonnet was already appended after gateway/audit and hits spent,
	//    askedModels strips all appended fallbacks cleanly.
	both := &CodeAudit{
		Models: append(auditModelNames(chain), auditModelName(claudeSonnetAuditModel), auditModelName(antigravitySonnetAuditModel), auditModelName(antigravityAuditModel)),
		Attempts: []AuditAttempt{
			{Model: "gateway/audit", Outcome: "busy", FellBackTo: auditModelName(claudeSonnetAuditModel)},
			{Model: auditModelName(claudeSonnetAuditModel), Outcome: "spent", FellBackTo: auditModelName(antigravitySonnetAuditModel)},
			{Model: auditModelName(antigravitySonnetAuditModel), Outcome: "spent", FellBackTo: auditModelName(antigravityAuditModel)},
		},
	}
	if gotAsked := askedModels(both); len(gotAsked) != len(chain) {
		t.Fatalf("askedModels with multiple fallbacks = %v (len %d), want len %d", gotAsked, len(gotAsked), len(chain))
	}
}

// localReviewFallback must skip claude when Claude Code quota is at 100% and
// fall straight through to opencode (WP-2514).
func TestLocalReviewFallbackSkipsExhaustedClaude(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "APP", "kanban")
	now := e.clockNow()
	yes := true
	e.runner(e.admin, "revbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{
			{Name: claudeCLI, Version: "2.1", SignedIn: &yes},
			{Name: "opencode", Version: "1.0", SignedIn: &yes},
		}
		r.Features = []string{FeatureConfine, FeatureOpenLLMs}
	})
	ctx := context.WithValue(e.ctx, runnerScopeKey{}, &runnerScope{owner: e.admin.User.ID, projectID: p.ID})
	pr := &PullRequest{Repo: "me/app", Number: 1}
	before, _, _ := e.s.localReviewFallback(ctx, pr, nil)
	if len(before) < 2 || before[0].CLI != claudeCLI {
		t.Fatalf("control candidates = %+v, want claude first", before)
	}
	if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 100.0, now.Add(48*time.Hour).UnixMilli(), "revbox"); err != nil {
		t.Fatal(err)
	}
	after, _, _ := e.s.localReviewFallback(ctx, pr, nil)
	if len(after) != 1 || after[0].CLI != "opencode" || after[0].Model != opencode.OpenLLMsReview {
		t.Fatalf("at 100%% claude quota: candidates = %+v, want only opencode/%s", after, opencode.OpenLLMsReview)
	}

	// A plain opencode runner lacking FeatureOpenLLMs must NOT be offered for openllms/review.
	if _, err := e.s.db.W.Exec(`UPDATE runners SET features = '["confine"]' WHERE name = 'revbox'`); err != nil {
		t.Fatal(err)
	}
	withoutOL, _, _ := e.s.localReviewFallback(ctx, pr, nil)
	if len(withoutOL) != 0 {
		t.Fatalf("opencode runner without FeatureOpenLLMs must not be offered for openllms/review: %+v", withoutOL)
	}
}

// Competence-gated routing works irrespective of quota pressure:
//   - localReviewFallback keeps claude/sonnet primary and uses barred
//     opencode/openllms/review (never unbarred openllms/free) as candidate #2
//     even when Claude 5h quota is 75% (hot, not held);
//   - resolveAuditHelpersForRunner never downgrades on hot-but-unheld quota;
//   - applyAuditHelpersForRunnerQ alternates Haiku-tier helpers onto barred
//     cross-family OpenLLMs on Claude-primary audits while preserving
//     FallbackCLI="claude" (for bidirectional failover & Sonnet judges) and
//     setting primary-family Exclude.
func TestCompetenceGatedMultiFamilyAlternationIrrespectiveOfQuota(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "APP", "kanban")
	yes := true
	r := e.runner(e.admin, "revbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{
			{Name: claudeCLI, Version: "2.1", SignedIn: &yes},
			{Name: "opencode", Version: "1.0", SignedIn: &yes},
		}
		r.Features = []string{FeatureConfine, FeatureOpenLLMs}
	})
	pr := &PullRequest{Repo: "me/app", Number: 2}

	// Simulate 5-hour Claude window at 75% (hot, not held): neither
	// localReviewFallback nor resolveAuditHelpersForRunner downgrades quality.
	now := e.clockNow()
	if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, QuotaSpanFiveHour, 75.0, now.Add(2*time.Hour).UnixMilli(), "revbox"); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(e.ctx, runnerScopeKey{}, &runnerScope{owner: e.admin.User.ID, projectID: p.ID, runID: 11})
	cands, _, _ := e.s.localReviewFallback(ctx, pr, nil)
	if len(cands) != 2 || cands[0].CLI != claudeCLI || cands[1].CLI != "opencode" || cands[1].Model != opencode.OpenLLMsReview {
		t.Fatalf("hot-but-unheld fallback = %+v, want [claude/sonnet, opencode/%s]", cands, opencode.OpenLLMsReview)
	}
	baseHelpers := &AuditHelpers{
		CLI:           helperCLI,
		Model:         helperModel,
		FallbackCLI:   helperFallbackCLI,
		FallbackModel: helperFallbackModel,
		Verify:        true,
	}
	h := e.s.resolveAuditHelpersForRunner(e.ctx, e.admin.User.ID, r, baseHelpers)
	if h == nil || h.CLI != helperCLI || h.FallbackCLI != helperFallbackCLI {
		t.Fatalf("healthy 75%% resolveAuditHelpersForRunner = %+v, want claude primary with openllms fallback", h)
	}

	// On a Claude-primary audit job, applyAuditHelpersForRunnerQ alternates
	// Haiku-tier helpers onto cross-family OpenLLMs WITH FallbackCLI="claude"
	// preserved and Claude family excluded from self-verification.
	rawIn, _ := json.Marshal(AgentJob{CLI: claudeCLI, Model: "sonnet", Helpers: baseHelpers})
	rewritten := e.s.applyAuditHelpersForRunnerQ(e.ctx, e.s.db.R, e.admin.User.ID, r, rawIn, 10)
	var gotJob AgentJob
	if err := json.Unmarshal(rewritten, &gotJob); err != nil || gotJob.Helpers == nil {
		t.Fatalf("unmarshal rewritten job: err=%v job=%+v", err, gotJob)
	}
	if gotJob.Helpers.CLI != helperFallbackCLI || gotJob.Helpers.FallbackCLI != helperCLI || gotJob.Helpers.FallbackModel != helperModel || len(gotJob.Helpers.Exclude) == 0 {
		t.Fatalf("cross-family claude-audit helpers = %+v, want primary=%s fallback=%s/%s with non-empty Exclude", gotJob.Helpers, helperFallbackCLI, helperCLI, helperModel)
	}

	// Antigravity/Cursor audits alternate odd audits onto barred OpenLLMs (with
	// Claude fallback) and even audits onto Claude Haiku (with OpenLLMs fallback).
	rawAgy, _ := json.Marshal(AgentJob{CLI: assessorCLI, Model: assessorModel, Helpers: baseHelpers})
	oddAgy := e.s.applyAuditHelpersForRunnerQ(e.ctx, e.s.db.R, e.admin.User.ID, r, rawAgy, 11)
	evenAgy := e.s.applyAuditHelpersForRunnerQ(e.ctx, e.s.db.R, e.admin.User.ID, r, rawAgy, 12)
	var gotOdd, gotEven AgentJob
	_ = json.Unmarshal(oddAgy, &gotOdd)
	_ = json.Unmarshal(evenAgy, &gotEven)
	if gotOdd.Helpers.CLI != helperFallbackCLI || gotOdd.Helpers.FallbackCLI != helperCLI {
		t.Fatalf("odd antigravity audit helpers = %+v, want primary=%s fallback=%s", gotOdd.Helpers, helperFallbackCLI, helperCLI)
	}
	if gotEven.Helpers.CLI != helperCLI || gotEven.Helpers.FallbackCLI != helperFallbackCLI {
		t.Fatalf("even antigravity audit helpers = %+v, want primary=%s fallback=%s", gotEven.Helpers, helperCLI, helperFallbackCLI)
	}

	// 3P Claude on Antigravity is recognized as Claude primary and sets Claude family Exclude.
	rawAgyClaude, _ := json.Marshal(AgentJob{CLI: assessorCLI, Model: "claude-sonnet-5-6", Helpers: baseHelpers})
	rewrittenAgyClaude := e.s.applyAuditHelpersForRunnerQ(e.ctx, e.s.db.R, e.admin.User.ID, r, rawAgyClaude, 12)
	var gotAgyClaude AgentJob
	_ = json.Unmarshal(rewrittenAgyClaude, &gotAgyClaude)
	if gotAgyClaude.Helpers.CLI != helperFallbackCLI || len(gotAgyClaude.Helpers.Exclude) == 0 {
		t.Fatalf("antigravity 3P Claude helpers = %+v, want primary=%s with non-empty Claude Exclude", gotAgyClaude.Helpers, helperFallbackCLI)
	}

	// Claude-only runner (no FeatureOpenLLMs, no gateway) MUST NOT be flipped to opencode!
	claudeOnly := e.runner(e.admin, "claude-only-box", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: claudeCLI, Version: "2.1", SignedIn: &yes}}
		r.Features = []string{FeatureConfine}
	})
	rewrittenCO := e.s.applyAuditHelpersForRunnerQ(e.ctx, e.s.db.R, e.admin.User.ID, claudeOnly, rawIn, 10)
	var gotCO AgentJob
	_ = json.Unmarshal(rewrittenCO, &gotCO)
	if gotCO.Helpers.CLI != helperCLI {
		t.Fatalf("claude-only runner helpers flipped to %+v, must stay on %s", gotCO.Helpers, helperCLI)
	}

	// sanitizeRunnerGatewayExclude expands runner display labels into real
	// family globs (*claude*) that actually match served upstream Claude models.
	san := sanitizeRunnerGatewayExclude([]string{"claude sonnet (runner)", "*/claude sonnet (runner)", "opus", "invalid\nentry"})
	if !slices.Contains(san, "*claude*") || !slices.Contains(san, "opus") {
		t.Fatalf("sanitizeRunnerGatewayExclude = %v, want *claude* and opus", san)
	}
	if !gatewayExcludes(san, "anthropic/claude-sonnet-5-6") {
		t.Fatalf("sanitized exclude %v failed to match anthropic/claude-sonnet-5-6", san)
	}
	// c12611: expanding runner labels + many cooled models must never exceed
	// maxExcludes (32) and must preserve earlier reviewer exclusions first.
	manyRaw := []string{"opencode mistral/large (runner)"}
	for i := 0; i < 40; i++ {
		manyRaw = append(manyRaw, "provider/cooled-model-"+string(rune('a'+i/26))+string(rune('a'+i%26)))
	}
	sanCapped := sanitizeRunnerGatewayExclude(manyRaw)
	if len(sanCapped) != maxExcludes {
		t.Fatalf("sanitizeRunnerGatewayExclude len = %d, want capped at %d", len(sanCapped), maxExcludes)
	}
	if _, err := cleanGatewayExclude(sanCapped); err != nil {
		t.Fatalf("cleanGatewayExclude(sanCapped) failed: %v", err)
	}
	if !slices.Contains(sanCapped, "*mistral*") {
		t.Fatalf("sanitizeRunnerGatewayExclude dropped reviewer exclusion *mistral*: %v", sanCapped)
	}

	// Untargeted gateway/audit primary inherits job.GatewayExclude onto Helpers.Exclude.
	rawUntargetedGW, _ := json.Marshal(AgentJob{
		CLI: GatewayCLI, Model: gatewayAuditModel,
		GatewayExclude: []string{"*gemini*"},
		Helpers:        baseHelpers,
	})
	rewrittenGW := e.s.applyAuditHelpersForRunnerQ(e.ctx, e.s.db.R, e.admin.User.ID, r, rawUntargetedGW, 10)
	var gotGW AgentJob
	_ = json.Unmarshal(rewrittenGW, &gotGW)
	if !slices.Contains(gotGW.Helpers.Exclude, "*gemini*") {
		t.Fatalf("untargeted gateway/audit helpers lost GatewayExclude: %+v", gotGW.Helpers)
	}

	// guardJobClaudeFields uses exact claude_cost_usd on mixed OpenLLMs+Sonnet-judge
	// runs and classifies legacy haiku+openllms/... and sonnet[1m] entries accurately.
	mixedHelpersJSON := `[
		{"check":"sec","model":"openllms/deepseek/deepseek-v4.1-flash","judge_model":"sonnet","cost_usd":0.15,"claude_cost_usd":0.12},
		{"check":"style","model":"openllms/deepseek/deepseek-v4.1-flash","cost_usd":0.05,"claude_cost_usd":0},
		{"check":"legacy_verify","model":"haiku+openllms/meta/muse-ember-1.1:free","cost_usd":0.03},
		{"check":"legacy_ctx","model":"sonnet[1m]","cost_usd":0.04}
	]`
	totCost, hCost, _, _ := guardJobClaudeFields(assessorCLI, helperFallbackCLI, 9.99, "agy-1", "", `["sess-1"]`, mixedHelpersJSON)
	wantCost := 0.12 + 0.03 + 0.04
	if math.Abs(hCost-wantCost) > 1e-6 || math.Abs(totCost-wantCost) > 1e-6 {
		t.Fatalf("guardJobClaudeFields mixed = (cost=%v, helperCost=%v), want %v", totCost, hCost, wantCost)
	}
}

// Regression test for live v0.195.0 HTTP 500 on GET /api/v1/worklog/quota-skips:
// finished work_log review rows with NULL found/fixed/rejected must scan cleanly
// via coalesce(..., 0) (WP-2514).
func TestGetReviewQuotaStatsHandlesNullWorkLogCounts(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "APP", "kanban")
	now := e.clockNow()
	resetAt := now.Add(-2 * time.Hour)
	exhaustedAt := resetAt.Add(-time.Hour)
	e.s.recordMidTurnQuotaExhaustionAt(e.ctx, e.admin.User.ID, p.ID, 0, 0, 0, 0, "me/app", "feat", "abc1234",
		QuotaTriggerBabysitRound, "seven_day", "weekly limit", resetAt.UnixMilli(), exhaustedAt.UnixMilli())
	// Finished review work_log row with NULL found/fixed/rejected inside the 24h post-reset window.
	startedAt := resetAt.Add(15 * time.Minute).UnixMilli()
	endedAt := resetAt.Add(30 * time.Minute).UnixMilli()
	if _, err := e.s.db.W.Exec(`INSERT INTO work_log(user_id, project_id, kind, state, started_at, ended_at, created_at, updated_at, found, fixed, rejected) VALUES (?, ?, 'review', 'done', ?, ?, ?, ?, NULL, NULL, NULL)`,
		e.admin.User.ID, p.ID, startedAt, endedAt, startedAt, endedAt); err != nil {
		t.Fatal(err)
	}
	stats, err := e.s.GetReviewQuotaStats(e.ctx, e.admin, p.Key, 30, true)
	if err != nil {
		t.Fatalf("GetReviewQuotaStats failed on NULL work_log counts: %v", err)
	}
	if stats == nil || stats.MidTurnExhausted.Events != 1 {
		t.Fatalf("stats = %+v, want 1 exhaustion event", stats)
	}
}

// Regression tests for WP-2514 adversarial review findings:
// 1. Quota-omitted helpers set helpers_omitted="quota" and ranWithoutPanel truthfully returns true.
// 2. auditModelSpent shares claudeCLI spent cooldown across models (sonnet -> haiku helpers).
// 3. Multi-pool Antigravity chain (AuditCheck) skips full antigravity:3p to healthy antigravity:gemini.
// 4. priorGatewayWaiver preserves earned no_model_at_bar waiver across a spent intermediate fallback.
// 5. antigravityEffortForModel respects -low/-medium/-xhigh model slugs.
func TestClaudeExhaustedAuditEdgeCases(t *testing.T) {
	e := newBabysitEnv(t)
	now := e.clockNow()
	yes := true
	e.runner(e.admin, "agbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{
			{Name: claudeCLI, Version: "2.1", SignedIn: &yes},
			{Name: assessorCLI, Version: "1.0", SignedIn: &yes},
		}
		r.Features = []string{FeatureConfine, FeatureAudit}
	})

	// 1. auditSpent on claude/sonnet alone (no quota_samples) marks claude/haiku spent too.
	e.s.auditSpent.note(now, e.admin.User.ID, claudeCLI, "sonnet")
	if !e.s.auditModelSpent(e.ctx, e.admin.User.ID, AgentModel{CLI: claudeCLI, Model: "haiku"}, now) {
		t.Fatal("claude/haiku should be treated as spent when claude/sonnet is in auditSpent")
	}
	if e.s.auditModelSpent(e.ctx, e.admin.User.ID, antigravitySonnetAuditModel, now) {
		t.Fatal("antigravity sonnet should not be marked spent by claude/sonnet auditSpent")
	}

	// 2. AuditCheck-like multi-pool Antigravity chain skips spent antigravity:3p to healthy antigravity:gemini,
	//    omits Claude helpers with helpers_omitted="quota", and ranWithoutPanel returns true.
	if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, now.UnixMilli(), QuotaPoolAntigravity3P, "seven_day", 100.0, now.Add(24*time.Hour).UnixMilli(), "agbox"); err != nil {
		t.Fatal(err)
	}
	a, err := e.s.RequestAudit(e.ctx, e.admin, AuditInput{
		Project: e.p.Key, Repo: "me/app", Target: "branch", Ref: "feat-check", Base: "main",
		Instructions: "check marks",
		chain:        []AgentModel{antigravitySonnetAuditModel, antigravityAuditModel, {CLI: claudeCLI, Model: "haiku"}},
		owner:        e.admin.User.ID,
		helpers:      &AuditHelpers{CLI: claudeCLI, Model: "haiku", Panel: []PanelCheck{{Name: "security", Ask: "check"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	got, err := e.s.GetAudit(e.ctx, e.admin, a.ID)
	if err != nil || got.JobID == nil {
		t.Fatalf("multi-pool audit: got=%+v err=%v", got, err)
	}
	var raw string
	if err := e.s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE id = ?`, *got.JobID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var in AgentJob
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		t.Fatal(err)
	}
	if in.CLI != assessorCLI || in.Model != assessorModel {
		t.Fatalf("multi-pool Antigravity job = %s/%s, want %s/%s", in.CLI, in.Model, assessorCLI, assessorModel)
	}
	if in.Helpers != nil || in.HelpersOmitted != "quota" {
		t.Fatalf("helpers = %+v, helpers_omitted = %q; want nil and \"quota\"", in.Helpers, in.HelpersOmitted)
	}
	stripped, err := e.s.ranWithoutPanel(e.ctx, got)
	if err != nil || !stripped {
		t.Fatalf("ranWithoutPanel(quota-omitted) = %v, %v; want true, nil", stripped, err)
	}

	// 3. priorGatewayWaiver recovers no_model_at_bar across an intermediate spent local fallback.
	waived := &CodeAudit{
		Retries: 0,
		Weakest: reviewFloorBar,
		Attempts: []AuditAttempt{
			{Model: "gateway/audit", Round: 0, Outcome: "unavailable", Error: "The audit through the gateway failed (no_model_at_bar): none"},
			{Model: auditModelName(antigravitySonnetAuditModel), Round: 0, Outcome: "spent", Error: "usage limit"},
		},
	}
	if gotW := priorGatewayWaiver(waived); gotW != waiverNoModelAtBar {
		t.Fatalf("priorGatewayWaiver = %q, want %q", gotW, waiverNoModelAtBar)
	}

	// 4. antigravityEffortForModel respects explicit model effort suffixes.
	for model, want := range map[string]string{
		"claude-sonnet-5-5-low":   "low",
		"gemini-4-neon-medium":    "medium",
		"gemini-4-neon-xhigh":     "xhigh",
		"claude-sonnet-5-5-high":  "high",
		"gemini-4-neon-high":      "high",
		"gemini-pro-orchestrator": "high",
	} {
		if gotE := antigravityEffortForModel(model); gotE != want {
			t.Errorf("antigravityEffortForModel(%q) = %q, want %q", model, gotE, want)
		}
	}
}

// Regression tests for round-1 audit findings 5086.4, 5086.5, 5086.8, 5086.9, 5086.12.
func TestClaudeExhaustedRound1AuditFixes(t *testing.T) {
	// 5086.4: Antigravity-only owner can start an AuditCheck without a Claude runner.
	t.Run("mark-check starts on antigravity-only runner", func(t *testing.T) {
		e := newBabysitEnv(t)
		yes := true
		e.runner(e.admin, "agonly-audit", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: assessorCLI, Version: "1.0", SignedIn: &yes}}
			r.Features = []string{FeatureConfine, FeatureAudit}
		})
		e.s.auditSpent.note(e.clockNow(), e.admin.User.ID, claudeCLI, "haiku")
		chain, err := e.s.checkChainFor(e.ctx, e.admin.User.ID)
		if err != nil || len(chain) == 0 || chain[0].CLI != assessorCLI {
			t.Fatalf("checkChainFor(antigravity-only) = (%+v, %v), want antigravity chain", chain, err)
		}
		a, err := e.s.RequestAudit(e.ctx, e.admin, AuditInput{
			Project: e.p.Key, Repo: "me/app", Target: "branch", Ref: "feat-check", Base: "main",
			Instructions: "check marks", purpose: AuditCheck, chain: chain, owner: e.admin.User.ID,
		})
		if err != nil {
			t.Fatalf("RequestAudit(AuditCheck) on antigravity-only owner failed: %v", err)
		}
		e.s.Wait()
		got, err := e.s.GetAudit(e.ctx, e.admin, a.ID)
		if err != nil || got.JobID == nil {
			t.Fatalf("AuditCheck not started: got=%+v err=%v", got, err)
		}
		var raw string
		if err := e.s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE id = ?`, *got.JobID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var in AgentJob
		if err := json.Unmarshal([]byte(raw), &in); err != nil {
			t.Fatal(err)
		}
		if in.CLI != assessorCLI {
			t.Fatalf("AuditCheck job CLI = %q, want %q", in.CLI, assessorCLI)
		}
	})

	// 5086.5: Claude-only chain [claude/sonnet] falls back to Antigravity when Claude is spent.
	t.Run("claude-only audit chain falls back to antigravity when claude is spent", func(t *testing.T) {
		e := newBabysitEnv(t)
		yes := true
		e.runner(e.admin, "agbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{
				{Name: claudeCLI, Version: "2.1", SignedIn: &yes},
				{Name: assessorCLI, Version: "1.0", SignedIn: &yes},
			}
			r.Features = []string{FeatureConfine, FeatureAudit}
		})
		e.s.auditSpent.note(e.clockNow(), e.admin.User.ID, claudeCLI, "sonnet")
		a, err := e.s.RequestAudit(e.ctx, e.admin, AuditInput{
			Project: e.p.Key, Repo: "me/app", Target: "branch", Ref: "feat-claude-only", Base: "main",
			Instructions: "audit", chain: []AgentModel{claudeSonnetAuditModel}, owner: e.admin.User.ID,
		})
		if err != nil {
			t.Fatalf("RequestAudit([claude/sonnet]) failed: %v", err)
		}
		e.s.Wait()
		got, err := e.s.GetAudit(e.ctx, e.admin, a.ID)
		if err != nil || got.Status != AuditRunning || got.JobID == nil {
			t.Fatalf("claude-only spent audit did not fall back to antigravity: status=%s err=%q job=%v (readErr=%v)", got.Status, got.Error, got.JobID, err)
		}
		var raw string
		if err := e.s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE id = ?`, *got.JobID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var in AgentJob
		if err := json.Unmarshal([]byte(raw), &in); err != nil {
			t.Fatal(err)
		}
		if in.CLI != assessorCLI {
			t.Fatalf("fallback job CLI = %q, want %q", in.CLI, assessorCLI)
		}
	})

	// 5086.8: Partial helper verify run with weekly-limit skip error notes claude/haiku spent.
	t.Run("partial verify helper limit marks claude spent for next audit", func(t *testing.T) {
		e := newBabysitEnv(t)
		yes := true
		e.runner(e.admin, "agbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{
				{Name: claudeCLI, Version: "2.1", SignedIn: &yes},
				{Name: assessorCLI, Version: "1.0", SignedIn: &yes},
			}
			r.Features = []string{FeatureConfine, FeatureAudit}
		})
		a1, err := e.s.RequestAudit(e.ctx, e.admin, AuditInput{
			Project: e.p.Key, Repo: "me/app", Target: "branch", Ref: "feat-h1", Base: "main",
			Instructions: "audit 1", chain: []AgentModel{antigravityAuditModel}, owner: e.admin.User.ID,
			helpers: &AuditHelpers{CLI: claudeCLI, Model: "haiku", Verify: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		e.s.Wait()
		got1, _ := e.s.GetAudit(e.ctx, e.admin, a1.ID)
		if got1.JobID == nil {
			t.Fatal("expected job for audit 1")
		}
		resRaw, _ := json.Marshal(map[string]any{
			"structured": map[string]any{"summary": "ok", "findings": []any{}},
			"helpers": []AuditHelperRun{{
				Check: "verify",
				State: "partial",
				Error: "2 of 4 checks skipped: skipped: Claude usage limit reached: You've hit your weekly limit",
			}},
		})
		if err := e.s.write(e.ctx, SystemActor(), func(t *tx) error {
			return t.finishRunnerJob(e.ctx, *got1.JobID, "done", nil, resRaw, "")
		}); err != nil {
			t.Fatal(err)
		}
		e.s.Wait()
		e.s.Wait()
		if !e.s.auditModelSpent(e.ctx, e.admin.User.ID, AgentModel{CLI: claudeCLI, Model: "haiku"}, e.clockNow()) {
			t.Fatal("partial helper verify limit did not mark claude/haiku spent")
		}
		// Next audit must omit Claude helpers immediately.
		a2, err := e.s.RequestAudit(e.ctx, e.admin, AuditInput{
			Project: e.p.Key, Repo: "me/app", Target: "branch", Ref: "feat-h2", Base: "main",
			Instructions: "audit 2", chain: []AgentModel{antigravityAuditModel}, owner: e.admin.User.ID,
			helpers: &AuditHelpers{CLI: claudeCLI, Model: "haiku", Verify: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		e.s.Wait()
		got2, _ := e.s.GetAudit(e.ctx, e.admin, a2.ID)
		var raw2 string
		if err := e.s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE id = ?`, *got2.JobID).Scan(&raw2); err != nil {
			t.Fatal(err)
		}
		var in2 AgentJob
		if err := json.Unmarshal([]byte(raw2), &in2); err != nil {
			t.Fatal(err)
		}
		if in2.Helpers != nil || in2.HelpersOmitted != "quota" {
			t.Fatalf("second audit helpers=%+v omitted=%q, want nil and \"quota\"", in2.Helpers, in2.HelpersOmitted)
		}
	})

	// 5086.9: Babysit weekly limit marks Claude spent so localReviewFallback omits Claude even when quota_samples < 99%.
	t.Run("babysit weekly limit makes localReviewFallback skip claude before quota_samples reach 99%", func(t *testing.T) {
		be := newBabysitEnv(t)
		yes := true
		be.online = true
		be.runner(be.admin, "revbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{
				{Name: claudeCLI, Version: "2.1", SignedIn: &yes},
				{Name: "opencode", Version: "1.0", SignedIn: &yes},
			}
			r.Features = []string{FeatureConfine, FeatureOpenLLMs}
		})
		pr := be.open()
		be.start(pr)
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\nFAIL\tapp\n"
		be.sg.sm.Unlock()
		be.ci("7777777aaaa", CheckFailed)
		b := be.babysit()
		if b.JobID == 0 {
			t.Fatal("expected initial claude babysit job")
		}
		// Keep quota_samples below 99%.
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, session) VALUES (?, ?, ?, 'seven_day', 50, ?, 's')`,
			be.admin.User.ID, be.clockNow().UnixMilli(), QuotaPoolClaude, be.clockNow().Add(48*time.Hour).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		be.failWith(b.JobID, "claude reported an error: You've hit your weekly limit · resets Dec 19, 5pm (UTC)")
		rctx := withRunnerScope(be.ctx, &runnerScope{projectID: be.p.ID, owner: be.admin.User.ID})
		cands, _, _ := be.s.localReviewFallback(rctx, pr, nil)
		if len(cands) == 0 {
			t.Fatal("expected opencode candidate from localReviewFallback")
		}
		for _, c := range cands {
			if c.CLI == claudeCLI {
				t.Fatalf("localReviewFallback still offered claude after babysit weekly limit: %+v", cands)
			}
		}
	})

	// 5086.12: Panel synthesizer falls back to Antigravity when Claude is spent and an Antigravity runner is online.
	t.Run("panel synthesizer falls back to antigravity when claude is spent", func(t *testing.T) {
		ae := newAgentEnv(t)
		taskGateway(t, ae.s)
		yes := true
		ae.runner(ae.admin, "ag-synth", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{
				{Name: claudeCLI, Version: "2.1", SignedIn: &yes},
				{Name: assessorCLI, Version: "1.0", SignedIn: &yes},
			}
			r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
		})
		ae.s.auditSpent.note(ae.s.now(), ae.admin.User.ID, claudeCLI, "sonnet")
		a := &CodeAudit{
			ID: 55, projectID: ae.p.ID, forgeID: ae.f.ID, Repo: "me/app", ownerID: ae.admin.User.ID,
			requestKey: "review-round:88", ToSHA: "oldhead",
			chain:    []AgentModel{{CLI: GatewayCLI, Model: gatewayAuditModel}},
			Attempts: []AuditAttempt{{Model: "gateway/audit", Outcome: "busy", Error: "rate_limit"}},
			HelperRuns: []AuditHelperRun{{
				Check: "claims", State: "done", From: "aaaaaaa", To: "oldhead",
				Leads: []PanelLead{{ID: "claims.1", Title: "Bug", Severity: "high", Path: "a.go", Line: 1, Problem: "p", Confirmed: true}},
			}},
		}
		if !ae.s.tryPanelSynthesizerFallback(ae.ctx, a, nil) {
			t.Fatal("tryPanelSynthesizerFallback returned false when claude spent with antigravity online")
		}
		lastModel := a.chain[len(a.chain)-1]
		if lastModel.CLI != assessorCLI {
			t.Fatalf("synthesizer fallback model = %+v, want antigravity", lastModel)
		}
		a.Slot = len(a.chain) - 1
		if !ae.s.isPanelSynthesizerSlot(ae.ctx, a, lastModel) {
			t.Fatalf("isPanelSynthesizerSlot(%+v) = false, want true", lastModel)
		}
	})
}

// Regression tests for round-2 review/audit findings (5092.1, 5092.2, 5092.3, checkChainFor).
func TestClaudeExhaustedRound2AuditFixes(t *testing.T) {
	// 5092.1: Panel synthesizer must not hand a Gemini-authored round to Gemini
	// (nor a Claude-authored round to Antigravity Claude Sonnet).
	t.Run("panel synthesizer enforces authorFamilyExclude on antigravity candidates", func(t *testing.T) {
		ae := newAgentEnv(t)
		taskGateway(t, ae.s)
		yes := true
		ae.runner(ae.admin, "ag-fam", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{
				{Name: claudeCLI, Version: "2.1", SignedIn: &yes},
				{Name: assessorCLI, Version: "1.0", SignedIn: &yes},
			}
			r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
		})
		now := ae.s.now()
		ae.s.auditSpent.note(now, ae.admin.User.ID, claudeCLI, "sonnet")
		ae.s.auditSpent.note(now, ae.admin.User.ID, assessorCLI, antigravitySonnetAuditModel.Model)

		gemAudit := &CodeAudit{
			ID: 61, projectID: ae.p.ID, forgeID: ae.f.ID, Repo: "me/app", ownerID: ae.admin.User.ID,
			requestKey: "review-round:610", ToSHA: "head61", authorModel: "gemini-4-neon", Weakest: reviewFloorBar,
			chain:    []AgentModel{{CLI: GatewayCLI, Model: gatewayAuditModel}},
			Attempts: []AuditAttempt{{Model: "gateway/audit", Outcome: "busy", Error: "rate_limit"}},
			HelperRuns: []AuditHelperRun{{
				Check: "claims", State: "done", From: "aaaaaaa", To: "head61",
				Leads: []PanelLead{{ID: "claims.1", Title: "Bug", Severity: "high", Path: "a.go", Line: 1, Problem: "p", Confirmed: true}},
			}},
		}
		if ae.s.tryPanelSynthesizerFallback(ae.ctx, gemAudit, nil) {
			t.Fatalf("Gemini-authored round must not synthesize on Gemini; chain=%+v", gemAudit.chain)
		}

		// Claude-authored round with Claude spent and 3P healthy: must skip
		// antigravity/claude-sonnet-5-5-high (same family) and choose Gemini Neon.
		ae.s.auditSpent.clear(ae.admin.User.ID, assessorCLI, antigravitySonnetAuditModel.Model)
		claudeAudit := &CodeAudit{
			ID: 62, projectID: ae.p.ID, forgeID: ae.f.ID, Repo: "me/app", ownerID: ae.admin.User.ID,
			requestKey: "review-round:620", ToSHA: "head62", authorModel: "claude-sonnet-5-5", Weakest: reviewFloorBar,
			chain:    []AgentModel{{CLI: GatewayCLI, Model: gatewayAuditModel}},
			Attempts: []AuditAttempt{{Model: "gateway/audit", Outcome: "busy", Error: "rate_limit"}},
			HelperRuns: []AuditHelperRun{{
				Check: "claims", State: "done", From: "aaaaaaa", To: "head62",
				Leads: []PanelLead{{ID: "claims.1", Title: "Bug", Severity: "high", Path: "a.go", Line: 1, Problem: "p", Confirmed: true}},
			}},
		}
		if !ae.s.tryPanelSynthesizerFallback(ae.ctx, claudeAudit, nil) {
			t.Fatal("Claude-authored round with Claude spent should synthesize cross-family on Gemini Neon")
		}
		if got := claudeAudit.chain[len(claudeAudit.chain)-1]; got != antigravityAuditModel {
			t.Fatalf("Claude-authored round synthesizer = %+v, want %+v", got, antigravityAuditModel)
		}
	})

	// 5092.2: Low Claude quota (87% five_hour with skip_review_on_low_quota allowed)
	// must refuse pickLocalAuditFallback for ALL candidates (Claude and Antigravity)
	// on Purpose=AuditReview so planReview routes or defers.
	t.Run("low claude quota blocks pickLocalAuditFallback including antigravity on AuditReview", func(t *testing.T) {
		a, _ := auditAPEnv(t)
		yes := true
		a.runner(a.admin, "ag-lowq", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{
				{Name: claudeCLI, Version: "2.1", SignedIn: &yes},
				{Name: assessorCLI, Version: "1.0", SignedIn: &yes},
			}
			r.Features = []string{FeatureConfine, FeatureAudit}
		})
		now := a.clockNow()
		chain := a.s.defaultAuditChain(a.ctx)
		repo := &stepRepo{Forge: &Forge{BaseURL: "https://git.example"}, Repo: "acme/app"}
		mk := func() *CodeAudit {
			return &CodeAudit{
				ID:          1,
				projectID:   a.p.ID,
				ownerID:     a.admin.User.ID,
				Repo:        "acme/app",
				Purpose:     AuditReview,
				chain:       chain,
				Models:      auditModelNames(chain),
				authorModel: "gemini-4-neon",
			}
		}
		// Control: healthy quota allows fallback.
		if cand, ok := a.s.pickLocalAuditFallback(a.ctx, mk(), repo, waiverNoModelAtBar); !ok {
			t.Fatalf("control pickLocalAuditFallback = (%+v, false), want true with healthy quota", cand)
		}
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "five_hour", 87.0, now.Add(2*time.Hour).UnixMilli(), "box")
		if cand, ok := a.s.pickLocalAuditFallback(a.ctx, mk(), repo, waiverNoModelAtBar); ok {
			t.Fatalf("pickLocalAuditFallback = (%+v, true) under 87%% five_hour Claude quota, want false", cand)
		}
	})

	// 5092.3: Active sibling on antigravity/claude-sonnet-5-5-high must continue
	// to antigravity/gemini-4-neon-high rather than aborting synthesis.
	t.Run("panel synthesizer continues past active sibling model to next candidate", func(t *testing.T) {
		ae := newAgentEnv(t)
		taskGateway(t, ae.s)
		yes := true
		ae.runner(ae.admin, "ag-sib", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{
				{Name: claudeCLI, Version: "2.1", SignedIn: &yes},
				{Name: assessorCLI, Version: "1.0", SignedIn: &yes},
			}
			r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
		})
		ae.s.auditSpent.note(ae.s.now(), ae.admin.User.ID, claudeCLI, "sonnet")
		// Insert an active running sibling on antigravity/claude-sonnet-5-5-high.
		sibModels, _ := json.Marshal([]AgentModel{antigravitySonnetAuditModel})
		if _, err := ae.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, request_key, purpose, owner_id, model, models, slot, created_at, from_sha, to_sha)
			VALUES (?, ?, 'me/app', 'branch', 'feat', 'running', 'review-round:710:other', ?, ?, ?, ?, 0, 1, 'aaaaaaa', 'head71')`,
			ae.p.ID, ae.f.ID, AuditReview, ae.admin.User.ID, auditModelName(antigravitySonnetAuditModel), string(sibModels)); err != nil {
			t.Fatal(err)
		}
		a := &CodeAudit{
			ID: 71, projectID: ae.p.ID, forgeID: ae.f.ID, Repo: "me/app", ownerID: ae.admin.User.ID,
			requestKey: "review-round:710", ToSHA: "head71", authorModel: "gpt-5", Weakest: reviewFloorBar,
			chain:    []AgentModel{{CLI: GatewayCLI, Model: gatewayAuditModel}},
			Attempts: []AuditAttempt{{Model: "gateway/audit", Outcome: "busy", Error: "rate_limit"}},
			HelperRuns: []AuditHelperRun{{
				Check: "claims", State: "done", From: "aaaaaaa", To: "head71",
				Leads: []PanelLead{{ID: "claims.1", Title: "Bug", Severity: "high", Path: "a.go", Line: 1, Problem: "p", Confirmed: true}},
			}},
		}
		if !ae.s.tryPanelSynthesizerFallback(ae.ctx, a, nil) {
			t.Fatal("tryPanelSynthesizerFallback returned false despite healthy Gemini candidate")
		}
		if got := a.chain[len(a.chain)-1]; got != antigravityAuditModel {
			t.Fatalf("synthesizer appended %+v, want %+v", got, antigravityAuditModel)
		}
	})

	// checkChainFor skips spent antigravity:3p when building mark-check fallback chain.
	t.Run("checkChainFor prefers non-spent antigravity pool", func(t *testing.T) {
		e := newBabysitEnv(t)
		yes := true
		e.runner(e.admin, "ag-chk", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: assessorCLI, Version: "1.0", SignedIn: &yes}}
			r.Features = []string{FeatureConfine, FeatureAudit}
		})
		now := e.clockNow()
		e.s.auditSpent.note(now, e.admin.User.ID, claudeCLI, "haiku")
		e.s.auditSpent.note(now, e.admin.User.ID, assessorCLI, antigravitySonnetAuditModel.Model)
		chain, err := e.s.checkChainFor(e.ctx, e.admin.User.ID)
		if err != nil {
			t.Fatalf("checkChainFor error: %v", err)
		}
		if len(chain) != 1 || chain[0] != antigravityAuditModel {
			t.Fatalf("checkChainFor(3p spent) = %+v, want [%+v]", chain, antigravityAuditModel)
		}
	})

	// 5095.2: Low Claude quota (87% five_hour with skip_review_on_low_quota allowed)
	// must also block tryPanelSynthesizerFallback on Purpose=AuditReview so
	// planReview routes or defers instead of silently appending Claude or Antigravity.
	t.Run("low claude quota blocks tryPanelSynthesizerFallback on AuditReview", func(t *testing.T) {
		a, _ := auditAPEnv(t)
		yes := true
		a.runner(a.admin, "ag-synth-lowq", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{
				{Name: claudeCLI, Version: "2.1", SignedIn: &yes},
				{Name: assessorCLI, Version: "1.0", SignedIn: &yes},
			}
			r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
		})
		now := a.clockNow()
		repo := &stepRepo{Forge: &Forge{BaseURL: "https://git.example"}, Repo: "acme/app"}
		mk := func() *CodeAudit {
			return &CodeAudit{
				ID:          81,
				projectID:   a.p.ID,
				ownerID:     a.admin.User.ID,
				Repo:        "acme/app",
				Purpose:     AuditReview,
				requestKey:  "review-round:810",
				ToSHA:       "head81",
				authorModel: "gpt-5",
				Weakest:     reviewFloorBar,
				chain:       []AgentModel{{CLI: GatewayCLI, Model: gatewayAuditModel}},
				Attempts:    []AuditAttempt{{Model: "gateway/audit", Outcome: "busy", Error: "rate_limit"}},
				HelperRuns: []AuditHelperRun{{
					Check: "claims", State: "done", From: "aaaaaaa", To: "head81",
					Leads: []PanelLead{{ID: "claims.1", Title: "Bug", Severity: "high", Path: "a.go", Line: 1, Problem: "p", Confirmed: true}},
				}},
			}
		}
		// Control: healthy quota allows synthesizer fallback.
		if !a.s.tryPanelSynthesizerFallback(a.ctx, mk(), repo) {
			t.Fatal("control tryPanelSynthesizerFallback = false with healthy quota, want true")
		}
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "five_hour", 87.0, now.Add(2*time.Hour).UnixMilli(), "box")
		blocked := mk()
		if a.s.tryPanelSynthesizerFallback(a.ctx, blocked, repo) {
			t.Fatalf("tryPanelSynthesizerFallback = true under 87%% five_hour Claude quota (chain=%+v), want false", blocked.chain)
		}
	})

	// c10669: recordMidTurnQuotaExhaustion is a telemetry recorder (called when
	// re-inspecting already-finished AuditLimited rows) and must not poison
	// auditSpent when resetAt is stale or in the past.
	t.Run("recordMidTurnQuotaExhaustion with stale resetAt does not mark claude spent", func(t *testing.T) {
		e := newEnv(t)
		p := e.project(e.admin, "APP", "kanban")
		now := e.clockNow()
		pastReset := now.Add(-2 * time.Hour).UnixMilli()
		e.s.recordMidTurnQuotaExhaustion(e.ctx, e.admin.User.ID, p.ID, 0, 0, 0, 0, "me/app", "feat", "abc1234",
			QuotaTriggerReviewAudit, "five_hour", "old limited audit", pastReset)
		if e.s.auditModelSpent(e.ctx, e.admin.User.ID, AgentModel{CLI: claudeCLI, Model: "sonnet"}, now) {
			t.Fatal("stale recordMidTurnQuotaExhaustion poisoned auditSpent for healthy Claude")
		}
	})

	// c10670: An AuditCheck queued on [claude/haiku] that encounters spent Claude
	// at advanceAuditNow time records a "spent" attempt and falls back cleanly
	// via tryLocalAuditFallback (skipping spent antigravity:3p to antigravity:gemini).
	t.Run("AuditCheck falls back via tryLocalAuditFallback when claude becomes spent after queue", func(t *testing.T) {
		e := newBabysitEnv(t)
		yes := true
		e.runner(e.admin, "ag-chk-fb", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{
				{Name: claudeCLI, Version: "2.1", SignedIn: &yes},
				{Name: assessorCLI, Version: "1.0", SignedIn: &yes},
			}
			r.Features = []string{FeatureConfine, FeatureAudit}
		})
		now := e.clockNow()
		// Mark Claude and antigravity:3p spent before advancing a [claude/haiku] check.
		e.s.auditSpent.note(now, e.admin.User.ID, claudeCLI, "haiku")
		e.s.auditSpent.note(now, e.admin.User.ID, assessorCLI, antigravitySonnetAuditModel.Model)
		a, err := e.s.RequestAudit(e.ctx, e.admin, AuditInput{
			Project: e.p.Key, Repo: "me/app", Target: "branch", Ref: "feat-chk-fb", Base: "main",
			Instructions: "check marks", purpose: AuditCheck, chain: checkChain, owner: e.admin.User.ID,
			authorModel: "claude-sonnet-5-5",
		})
		if err != nil {
			t.Fatal(err)
		}
		e.s.Wait()
		got, err := e.s.GetAudit(e.ctx, e.admin, a.ID)
		if err != nil || got.Status != AuditRunning || got.JobID == nil {
			t.Fatalf("AuditCheck fallback failed: status=%s err=%q job=%v (readErr=%v)", got.Status, got.Error, got.JobID, err)
		}
		if len(got.Attempts) == 0 || got.Attempts[0].Outcome != "spent" || got.Attempts[0].FellBackTo != auditModelName(antigravityAuditModel) {
			t.Fatalf("AuditCheck attempts = %+v, want spent attempt with FellBackTo=%q", got.Attempts, auditModelName(antigravityAuditModel))
		}
		var raw string
		if err := e.s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE id = ?`, *got.JobID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var in AgentJob
		if err := json.Unmarshal([]byte(raw), &in); err != nil {
			t.Fatal(err)
		}
		if in.CLI != assessorCLI || in.Model != assessorModel {
			t.Fatalf("AuditCheck fallback job = %s/%s, want %s/%s", in.CLI, in.Model, assessorCLI, assessorModel)
		}
	})
}

// WP-2617: When gateway/audit is busy and the audit falls back to a local CLI
// (e.g. antigravity/gemini-4-neon-high) whose output is unreadable twice, later
// busy-gateway retry passes must retry gateway/audit without re-running the
// already-exhausted unreadable local CLI model (preventing 2×4 = 8× burn).
func TestUnreadableLocalFallbackNotReRunAcrossBusyGatewayRetries(t *testing.T) {
	e := newBabysitEnv(t)
	taskGateway(t, e.s)
	now := e.clockNow()
	yes := true
	box := e.runner(e.admin, "ag-unreadable-box", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{
			{Name: claudeCLI, Version: "2.1", SignedIn: &yes},
			{Name: assessorCLI, Version: "1.0", SignedIn: &yes},
		}
		r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
	})
	// Exhaust Claude Code and antigravity:3p so antigravity/gemini-4-neon-high is the only local fallback.
	if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 100.0, now.Add(48*time.Hour).UnixMilli(), "ag-unreadable-box"); err != nil {
		t.Fatal(err)
	}
	e.s.auditSpent.noteUntil(now, now.Add(24*time.Hour), e.admin.User.ID, assessorCLI, antigravitySonnetAuditModel.Model)

	chain := e.s.defaultAuditChain(e.ctx)
	audit, err := e.s.RequestAudit(e.ctx, e.admin, AuditInput{
		Project: e.p.Key, Repo: "me/app", Target: "branch", Ref: "feat-unreadable", Base: "main",
		Instructions: "find bugs", Models: auditModelNames(chain), owner: e.admin.User.ID,
		authorModel: "claude-sonnet-5-5",
	})
	if err != nil {
		t.Fatal(err)
	}
	e.s.Wait()

	claimJob := func() (int64, AgentJob) {
		t.Helper()
		w := e.env.poll(e.admin, box, RunnerPoll{})
		if w.Job == nil {
			t.Fatalf("expected queued runner job, got nil")
		}
		var raw string
		if err := e.s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE id = ?`, w.Job.ID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var in AgentJob
		if err := json.Unmarshal([]byte(raw), &in); err != nil {
			t.Fatal(err)
		}
		return w.Job.ID, in
	}

	// Round 0: gateway/audit fails busy -> falls back to antigravity/gemini-4-neon-high.
	gwID, gwIn := claimJob()
	if gwIn.CLI != GatewayCLI {
		t.Fatalf("round 0 first job CLI = %q, want %q", gwIn.CLI, GatewayCLI)
	}
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, gwID, RunnerFinish{
		State:  "failed",
		Error:  "The gateway didn't take the audit (unavailable): HTTP 502: no reason given",
		Result: json.RawMessage(`{"gateway_error":"unavailable"}`),
	}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	e.s.Wait()

	// Both antigravity/gemini-4-neon-high attempts return unreadable output (1 initial + 1 retry).
	agRuns := 0
	for i := 0; i < auditUnreadableRetries+1; i++ {
		id, in := claimJob()
		if in.CLI != assessorCLI || in.Model != assessorModel {
			t.Fatalf("antigravity unreadable attempt %d = %s/%s, want %s/%s", i, in.CLI, in.Model, assessorCLI, assessorModel)
		}
		agRuns++
		if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, id, RunnerFinish{
			State:  "done",
			Result: json.RawMessage(`{"answer":"Blocked: finish is denied by the pre-tool hook."}`),
		}); err != nil {
			t.Fatal(err)
		}
		e.s.Wait()
		e.s.Wait()
	}

	got, err := e.s.GetAudit(e.ctx, e.admin, audit.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != AuditQueued || got.Retries != 1 || got.RetryAt == nil {
		t.Fatalf("after round 0 busy+unreadable: status=%s retries=%d retryAt=%v attempts=%+v", got.Status, got.Retries, got.RetryAt, got.Attempts)
	}

	// Round 1 (after retry backoff): gateway/audit fails busy again; antigravity
	// must be SKIPPED instead of running a 3rd/4th time.
	e.setClock(got.RetryAt.Add(time.Second))
	e.s.CheckAudits(e.ctx)
	e.s.Wait()

	gwID2, gwIn2 := claimJob()
	if gwIn2.CLI != GatewayCLI {
		t.Fatalf("round 1 first job CLI = %q, want %q", gwIn2.CLI, GatewayCLI)
	}
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, gwID2, RunnerFinish{
		State:  "failed",
		Error:  "The gateway didn't take the audit (unavailable): HTTP 502: no reason given",
		Result: json.RawMessage(`{"gateway_error":"unavailable"}`),
	}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	e.s.Wait()

	// No antigravity job may be queued in round 1; the audit advances straight to retry 2.
	if w := e.env.poll(e.admin, box, RunnerPoll{}); w.Job != nil {
		t.Fatalf("round 1 unexpectedly queued another runner job %d after antigravity already exhausted unreadable retries", w.Job.ID)
	}
	got, err = e.s.GetAudit(e.ctx, e.admin, audit.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != AuditQueued || got.Retries != 2 || got.RetryAt == nil {
		t.Fatalf("after round 1 busy+skipped unreadable: status=%s retries=%d retryAt=%v attempts=%+v", got.Status, got.Retries, got.RetryAt, got.Attempts)
	}
	skippedUnreadable := false
	for _, att := range got.Attempts {
		if att.Round == 1 && att.Model == auditModelName(antigravityAuditModel) && att.Outcome == "skipped" {
			skippedUnreadable = true
		}
	}
	if !skippedUnreadable {
		t.Fatalf("round 1 did not record skipped attempt for exhausted unreadable antigravity model: %+v", got.Attempts)
	}
	if agRuns != auditUnreadableRetries+1 {
		t.Fatalf("antigravity runs = %d, want %d", agRuns, auditUnreadableRetries+1)
	}

	// Round 2: gateway/audit recovers and answers cleanly -> AuditDone.
	e.setClock(got.RetryAt.Add(time.Second))
	e.s.CheckAudits(e.ctx)
	e.s.Wait()
	gwID3, gwIn3 := claimJob()
	if gwIn3.CLI != GatewayCLI {
		t.Fatalf("round 2 first job CLI = %q, want %q", gwIn3.CLI, GatewayCLI)
	}
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, gwID3, RunnerFinish{
		State:  "done",
		Result: json.RawMessage(`{"structured":{"summary":"No bugs","findings":[]}}`),
	}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	got, err = e.s.GetAudit(e.ctx, e.admin, audit.ID)
	if err != nil || got.Status != AuditDone {
		t.Fatalf("after round 2 gateway recovery: status=%s err=%q readErr=%v", got.Status, got.Error, err)
	}
}

// WP-2617: Local fallback to antigravity/gemini-4-neon-high must respect
// antigravity:gemini quota pacing holds (week_ahead / week_max / live guard),
// just like claude/sonnet respects claudeQuotaHoldFor.
func TestLocalAuditFallbackRespectsAntigravityGeminiQuotaHold(t *testing.T) {
	e := newBabysitEnv(t)
	taskGateway(t, e.s)
	now := e.clockNow()
	yes := true
	e.runner(e.admin, "ag-quota-box", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{
			{Name: claudeCLI, Version: "2.1", SignedIn: &yes},
			{Name: assessorCLI, Version: "1.0", SignedIn: &yes},
		}
		r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
	})
	chain := e.s.defaultAuditChain(e.ctx)
	repo := &stepRepo{Forge: e.f, Repo: "me/app"}
	makeAudit := func() *CodeAudit {
		return &CodeAudit{
			ID:          999,
			ownerID:     e.admin.User.ID,
			projectID:   e.p.ID,
			forgeID:     e.f.ID,
			Repo:        "me/app",
			Target:      "branch",
			Ref:         "feat",
			Base:        "main",
			authorModel: "claude-sonnet-5-5",
			chain:       chain,
			Models:      auditModelNames(chain),
			Attempts:    []AuditAttempt{{Model: "gateway/audit", Round: 0, Outcome: "busy"}},
		}
	}

	// Control 1: with no Antigravity Gemini quota samples (QuotaUnknown), fallback is allowed.
	if !e.s.localAuditFallbackModelAllowed(e.ctx, makeAudit(), repo, "", antigravityAuditModel) {
		t.Fatal("control failed: antigravity/gemini-4-neon-high fallback blocked when quota is unknown")
	}

	// Control 2: with healthy Antigravity Gemini quota, fallback is allowed.
	if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, now.UnixMilli(), QuotaPoolAntigravityGemini, "seven_day", 10.0, now.Add(5*24*time.Hour).UnixMilli(), "ag-quota-box"); err != nil {
		t.Fatal(err)
	}
	if !e.s.localAuditFallbackModelAllowed(e.ctx, makeAudit(), repo, "", antigravityAuditModel) {
		t.Fatal("control failed: antigravity/gemini-4-neon-high fallback blocked with healthy 10% quota")
	}

	// A Claude-only live quota guard burst hold must NOT block the independent
	// antigravity:gemini fallback pool.
	seedGuardHold(t, e.s, e.admin.User.ID, now, now.Add(time.Hour), "claude burst hold")
	if !e.s.localAuditFallbackModelAllowed(e.ctx, makeAudit(), repo, "", antigravityAuditModel) {
		t.Fatal("antigravity/gemini-4-neon-high fallback blocked by Claude-only live guard hold")
	}

	// Over even pace: 60% used with 6 days remaining in the 7-day window (~14% even pace -> +46 ahead).
	if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, now.Add(time.Minute).UnixMilli(), QuotaPoolAntigravityGemini, "seven_day", 60.0, now.Add(6*24*time.Hour).UnixMilli(), "ag-quota-box"); err != nil {
		t.Fatal(err)
	}
	e.setClock(now.Add(time.Minute))
	if e.s.localAuditFallbackModelAllowed(e.ctx, makeAudit(), repo, "", antigravityAuditModel) {
		t.Fatal("antigravity/gemini-4-neon-high fallback allowed while antigravity:gemini quota is over even pace")
	}

	// hasRunnableOtherSlot must treat a quota-held or unreadable-exhausted Antigravity slot as not runnable.
	heldChain := &CodeAudit{
		ID:        998,
		ownerID:   e.admin.User.ID,
		projectID: e.p.ID,
		forgeID:   e.f.ID,
		Repo:      "me/app",
		Target:    "branch",
		Ref:       "feat",
		Base:      "main",
		Slot:      0,
		chain:     []AgentModel{claudeSonnetAuditModel, antigravityAuditModel},
	}
	if e.s.hasRunnableOtherSlot(e.ctx, heldChain, repo, claudeSonnetAuditModel, now.Add(time.Minute)) {
		t.Fatal("hasRunnableOtherSlot = true for quota-held antigravity:gemini slot, want false")
	}

	// Owner turning quota limits off via quotaOffUntil lifts the pacing hold.
	offUntil := now.Add(2 * time.Hour)
	if _, err := e.s.SetAutopilot(e.ctx, e.admin, "", AutopilotSettingInput{QuotaOffUntil: &offUntil}); err != nil {
		t.Fatal(err)
	}
	if !e.s.localAuditFallbackModelAllowed(e.ctx, makeAudit(), repo, "", antigravityAuditModel) {
		t.Fatal("antigravity/gemini-4-neon-high fallback still blocked after quotaOffUntil override")
	}
	if !e.s.hasRunnableOtherSlot(e.ctx, heldChain, repo, claudeSonnetAuditModel, now.Add(time.Minute)) {
		t.Fatal("hasRunnableOtherSlot = false for runnable antigravity:gemini slot after quotaOffUntil, want true")
	}
	heldChain.Attempts = []AuditAttempt{
		{Model: auditModelName(antigravityAuditModel), Round: 0, Outcome: "unreadable"},
		{Model: auditModelName(antigravityAuditModel), Round: 0, Outcome: "unreadable"},
	}
	if e.s.hasRunnableOtherSlot(e.ctx, heldChain, repo, claudeSonnetAuditModel, now.Add(time.Minute)) {
		t.Fatal("hasRunnableOtherSlot = true for unreadable-exhausted antigravity slot, want false")
	}

	// Verify antigravity:3p and Claude pool holds behave the same way once quotaOffUntil is cleared (5252.4, 5252.5).
	zero := time.Time{}
	if _, err := e.s.SetAutopilot(e.ctx, e.admin, "", AutopilotSettingInput{QuotaOffUntil: &zero}); err != nil {
		t.Fatal(err)
	}
	gemAuthored := makeAudit()
	gemAuthored.authorModel = "gemini-4-neon"
	if !e.s.localAuditFallbackModelAllowed(e.ctx, gemAuthored, repo, "", antigravitySonnetAuditModel) {
		t.Fatal("control failed: antigravity:3p fallback blocked when 3p quota is unknown")
	}
	t2 := now.Add(2 * time.Minute)
	if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, t2.UnixMilli(), QuotaPoolAntigravity3P, "seven_day", 60.0, t2.Add(6*24*time.Hour).UnixMilli(), "ag-quota-box"); err != nil {
		t.Fatal(err)
	}
	e.setClock(t2)
	if e.s.localAuditFallbackModelAllowed(e.ctx, gemAuthored, repo, "", antigravitySonnetAuditModel) {
		t.Fatal("antigravity:3p fallback allowed while antigravity:3p quota is over even pace")
	}
	// Claude-pool hold in hasRunnableOtherSlot (seedGuardHold from earlier is still active on QuotaPoolClaude).
	claudeNext := &CodeAudit{
		ID:        997,
		ownerID:   e.admin.User.ID,
		projectID: e.p.ID,
		forgeID:   e.f.ID,
		Repo:      "me/app",
		Target:    "branch",
		Ref:       "feat",
		Base:      "main",
		Slot:      0,
		chain:     []AgentModel{antigravityAuditModel, claudeSonnetAuditModel},
	}
	if e.s.hasRunnableOtherSlot(e.ctx, claudeNext, repo, antigravityAuditModel, t2) {
		t.Fatal("hasRunnableOtherSlot = true for guard-held Claude slot, want false")
	}
	// Empty pool must return nil hold without falling back to Claude's guard hold (5252.12).
	if h, err := e.s.poolQuotaHoldFor(e.ctx, e.s.db.R, e.admin.User.ID, e.p.ID, ""); err != nil || h != nil {
		t.Fatalf("poolQuotaHoldFor(empty) = (%+v, %v), want (nil, nil)", h, err)
	}
}

// WP-2617 (5252.7, 5252.8): unreadableTries counts across all rounds for local
// CLIs (including claude) while keeping per-round counting for gateway/audit.
func TestUnreadableTriesScopeLocalVsGateway(t *testing.T) {
	localAudit := &CodeAudit{
		Slot:    0,
		Retries: 1,
		chain:   []AgentModel{claudeSonnetAuditModel},
		Attempts: []AuditAttempt{
			{Model: auditModelName(claudeSonnetAuditModel), Round: 0, Outcome: "unreadable"},
			{Model: auditModelName(claudeSonnetAuditModel), Round: 0, Outcome: "unreadable"},
		},
	}
	if got := unreadableTries(localAudit); got != 2 {
		t.Fatalf("unreadableTries(claude across passes) = %d, want 2", got)
	}
	gwAudit := &CodeAudit{
		Slot:    0,
		Retries: 1,
		chain:   []AgentModel{{CLI: GatewayCLI, Model: gatewayAuditModel}},
		Attempts: []AuditAttempt{
			{Model: "gateway/audit", Round: 0, Outcome: "unreadable"},
			{Model: "gateway/audit", Round: 0, Outcome: "unreadable"},
			{Model: "gateway/audit", Round: 1, Outcome: "unreadable"},
		},
	}
	if got := unreadableTries(gwAudit); got != 1 {
		t.Fatalf("unreadableTries(gateway per-round) = %d, want 1", got)
	}
}

// WP-2617: When an Antigravity fallback slot was appended on round 0 and
// antigravity:gemini quota becomes held before a busy-gateway retry round,
// advanceAuditNow skips the held appended fallback instead of running it.
func TestAdvanceAuditSkipsHeldAppendedAntigravityFallback(t *testing.T) {
	e := newBabysitEnv(t)
	taskGateway(t, e.s)
	now := e.clockNow()
	yes := true
	box := e.runner(e.admin, "ag-held-advance-box", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{
			{Name: claudeCLI, Version: "2.1", SignedIn: &yes},
			{Name: assessorCLI, Version: "1.0", SignedIn: &yes},
		}
		r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
	})
	if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 100.0, now.Add(48*time.Hour).UnixMilli(), "ag-held-advance-box"); err != nil {
		t.Fatal(err)
	}
	e.s.auditSpent.noteUntil(now, now.Add(24*time.Hour), e.admin.User.ID, assessorCLI, antigravitySonnetAuditModel.Model)

	chain := e.s.defaultAuditChain(e.ctx)
	audit, err := e.s.RequestAudit(e.ctx, e.admin, AuditInput{
		Project: e.p.Key, Repo: "me/app", Target: "branch", Ref: "feat-held-fb", Base: "main",
		Instructions: "find bugs", Models: auditModelNames(chain), owner: e.admin.User.ID,
		authorModel: "claude-sonnet-5-5",
	})
	if err != nil {
		t.Fatal(err)
	}
	e.s.Wait()

	// Round 0: gateway busy -> appends antigravity/gemini-4-neon-high -> antigravity times out -> retry 1 scheduled.
	gw1 := e.env.poll(e.admin, box, RunnerPoll{})
	if gw1.Job == nil {
		t.Fatal("expected round 0 gateway job")
	}
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, gw1.Job.ID, RunnerFinish{
		State:  "failed",
		Error:  "The gateway didn't take the audit (unavailable): HTTP 502",
		Result: json.RawMessage(`{"gateway_error":"unavailable"}`),
	}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	e.s.Wait()

	ag1 := e.env.poll(e.admin, box, RunnerPoll{})
	if ag1.Job == nil {
		t.Fatal("expected round 0 antigravity fallback job")
	}
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, ag1.Job.ID, RunnerFinish{
		State: "failed",
		Error: "timed out",
	}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	e.s.Wait()

	got, err := e.s.GetAudit(e.ctx, e.admin, audit.ID)
	if err != nil || got.Status != AuditQueued || got.Retries != 1 || got.RetryAt == nil {
		t.Fatalf("after round 0 timeout: status=%s retries=%d retryAt=%v err=%v", got.Status, got.Retries, got.RetryAt, err)
	}

	// Before round 1 runs, antigravity:gemini goes over even pace (60% with 6 days left).
	t1 := got.RetryAt.Add(time.Second)
	if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, t1.UnixMilli(), QuotaPoolAntigravityGemini, "seven_day", 60.0, t1.Add(6*24*time.Hour).UnixMilli(), "ag-held-advance-box"); err != nil {
		t.Fatal(err)
	}
	e.setClock(t1)
	e.s.CheckAudits(e.ctx)
	e.s.Wait()

	// Round 1: gateway busy again -> appended antigravity slot must be skipped (Outage:true), NOT queued.
	gw2 := e.env.poll(e.admin, box, RunnerPoll{})
	if gw2.Job == nil {
		t.Fatal("expected round 1 gateway job")
	}
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, gw2.Job.ID, RunnerFinish{
		State:  "failed",
		Error:  "The gateway didn't take the audit (unavailable): HTTP 502",
		Result: json.RawMessage(`{"gateway_error":"unavailable"}`),
	}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	e.s.Wait()

	if w := e.env.poll(e.admin, box, RunnerPoll{}); w.Job != nil {
		t.Fatalf("round 1 unexpectedly queued held antigravity fallback job %d", w.Job.ID)
	}
	got, err = e.s.GetAudit(e.ctx, e.admin, audit.ID)
	if err != nil {
		t.Fatal(err)
	}
	foundHoldSkip := false
	for _, att := range got.Attempts {
		if att.Round == 1 && att.Model == auditModelName(antigravityAuditModel) && att.Outcome == "skipped" && att.Outage && strings.Contains(att.Error, "quota held") {
			foundHoldSkip = true
		}
	}
	if !foundHoldSkip {
		t.Fatalf("round 1 did not skip held appended antigravity fallback with Outage=true: %+v", got.Attempts)
	}
	// Skipping the held appended fallback must re-schedule the gateway chain for retry 2 (5252.6).
	if got.Status != AuditQueued || got.Retries != 2 || got.RetryAt == nil {
		t.Fatalf("after skipping held appended fallback: status=%s retries=%d retryAt=%v, want queued retry 2", got.Status, got.Retries, got.RetryAt)
	}
}
