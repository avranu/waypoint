package core

import (
	"context"
	"encoding/json"
	"testing"
	"time"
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
		r.Features = []string{FeatureConfine}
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
	if len(after) != 1 || after[0].CLI != "opencode" {
		t.Fatalf("at 100%% claude quota: candidates = %+v, want only opencode", after)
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
// 1. Quota-omitted helpers set helpers_omitted="quota" so ranWithoutPanel returns false.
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
	//    omits Claude helpers with helpers_omitted="quota", and ranWithoutPanel returns false.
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
	if err != nil || stripped {
		t.Fatalf("ranWithoutPanel(quota-omitted) = %v, %v; want false, nil", stripped, err)
	}
	bareJob, err := e.s.jobRanWithoutPanel(e.ctx, got)
	if err != nil || !bareJob {
		t.Fatalf("jobRanWithoutPanel(quota-omitted) = %v, %v; want true, nil", bareJob, err)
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
