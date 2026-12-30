package core

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/opencode"
)

func registerOpencodeOpenLLMsRunner(t *testing.T, s *Service, actor *Actor, name string) *Runner {
	t.Helper()
	r, err := s.RegisterRunner(t.Context(), actor, RunnerRegistration{
		Name:     name,
		Version:  "test",
		CLIs:     []RunnerCLI{{Name: "opencode"}},
		Features: []string{FeatureAudit, FeatureGatewayAudit, FeatureOpenLLMs},
	})
	if err != nil {
		t.Fatalf("RegisterRunner(%s): %v", name, err)
	}
	return r
}

func TestBabysitFallsBackToOpenLLMsWhenClaudeExhaustedOrUnavailable(t *testing.T) {
	t.Run("claude mid-turn limit falls back immediately to opencode openllms/code with capability bar", func(t *testing.T) {
		be := newBabysitEnv(t)
		yes := true
		if _, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
			Name:     "claude-box",
			Version:  "test",
			CLIs:     []RunnerCLI{{Name: "claude", SignedIn: &yes}},
			Features: []string{FeatureAudit, FeatureConfine},
		}); err != nil {
			t.Fatalf("RegisterRunner(claude-box): %v", err)
		}
		registerOpencodeOpenLLMsRunner(t, be.s, be.admin, "openllms-box")
		pr := be.open()
		be.start(pr)
		be.ci("7777777aaaa", CheckFailed)

		b := be.babysit()
		if b.JobID == 0 {
			t.Fatalf("expected initial claude round job, got %+v", b)
		}
		j1 := agentJobForID(t, be.s, b.JobID)
		if j1.CLI != "claude" {
			t.Fatalf("initial round CLI = %q, want claude while quota healthy", j1.CLI)
		}

		// Claude hits its weekly usage limit. Instead of freezing for 50h, the
		// babysit uncounts the Claude round and immediately falls back to
		// opencode + openllms/code with babysitFloorBar.
		be.failWith(b.JobID, "claude reported an error: You've hit your weekly limit · resets 5pm (UTC)")
		be.step()

		b = be.babysit()
		if b.JobID == 0 {
			t.Fatalf("babysit froze instead of falling back to OpenLLMs: state=%s wait=%q", b.State, b.Wait)
		}
		j2 := agentJobForID(t, be.s, b.JobID)
		if j2.CLI != "opencode" || j2.Model != opencode.OpenLLMsCode {
			t.Fatalf("fallback job = %s/%s, want opencode/%s", j2.CLI, j2.Model, opencode.OpenLLMsCode)
		}
		if j2.GatewayWeakest != babysitFloorBar || j2.GatewayPaid != "never" {
			t.Fatalf("fallback routing = weakest:%q paid:%q, want %q/never", j2.GatewayWeakest, j2.GatewayPaid, babysitFloorBar)
		}
		if b.Rounds[len(b.Rounds)-1].Model != opencode.OpenLLMsCode {
			t.Errorf("recorded round model = %q, want %q", b.Rounds[len(b.Rounds)-1].Model, opencode.OpenLLMsCode)
		}

		// If the opencode/OpenLLMs fallback round itself hits no_model_at_bar,
		// it must NOT inherit Claude's weekly reset window, must NOT record
		// Claude mid-turn exhaustion, and must pause instead of tight-looping.
		week := be.clockNow().Add(48 * time.Hour)
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, session) VALUES (?, ?, 'seven_day', 100, ?, 's')`,
			be.admin.User.ID, be.clockNow().UnixMilli(), week.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		opJobID := b.JobID
		be.failWith(opJobID, "opencode's model refused: no_model_at_bar: nothing at the quality bar")
		b = be.babysit()
		if b.JobID != 0 {
			t.Fatalf("expected babysit to pause after opencode fallback hit no_model_at_bar, got job %d", b.JobID)
		}
		waitDur := msTime(b.limits["opencode"].Until).Sub(be.clockNow())
		if waitDur > limitRetry+time.Minute || waitDur < limitRetry-time.Minute {
			t.Fatalf("opencode limit wait = %v, want ~%v (must not inherit 48h Claude weekly reset)", waitDur, limitRetry)
		}
		// While Claude quota is 100% exhausted and opencode is in its own 30m limit wait,
		// stepping again must NOT fall back onto exhausted Claude or oscillate into NeedsPerson.
		be.step()
		b = be.babysit()
		if b.JobID != 0 || b.State != BabysitWatching {
			t.Fatalf("expected babysit to remain watching on opencode limit wait, got state=%s job=%d wait=%q", b.State, b.JobID, b.Wait)
		}
		if ok, err := be.s.canRecoverSessionRound(be.ctx, b, pr, BabysitRound{N: 1, Recoverable: true}, false); err != nil || ok {
			t.Fatalf("canRecoverSessionRound during active opencode+claude exhaustion = (%v, %v), want false", ok, err)
		}
	})

	t.Run("3-tier fallback cascades claude -> opencode/openllms -> antigravity when openllms hits no_model_at_bar", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline() // claude + antigravity
		registerOpencodeOpenLLMsRunner(t, be.s, be.admin, "openllms-box")
		pr := be.open()
		be.start(pr)
		be.ci("7777777aaaa", CheckFailed)

		b := be.babysit()
		if j1 := agentJobForID(t, be.s, b.JobID); j1.CLI != claudeCLI {
			t.Fatalf("tier 0 job CLI = %q, want claude", j1.CLI)
		}
		// Tier 1: Claude hits weekly limit -> falls back to OpenLLMs capability bar first.
		be.failWith(b.JobID, "claude reported an error: You've hit your weekly limit · resets 5pm (UTC)")
		be.step()
		b = be.babysit()
		if b.JobID == 0 {
			t.Fatalf("expected OpenLLMs tier-1 fallback job, got state=%s wait=%q", b.State, b.Wait)
		}
		if j2 := agentJobForID(t, be.s, b.JobID); j2.CLI != "opencode" || j2.Model != opencode.OpenLLMsCode {
			t.Fatalf("tier 1 job = %s/%s, want opencode/%s", j2.CLI, j2.Model, opencode.OpenLLMsCode)
		}
		// Tier 2: OpenLLMs hits no_model_at_bar -> falls back to client-side Antigravity.
		be.failWith(b.JobID, "opencode's model refused: no_model_at_bar: nothing at the quality bar")
		be.step()
		b = be.babysit()
		if b.JobID == 0 {
			t.Fatalf("expected Antigravity tier-2 fallback job after OpenLLMs failure, got state=%s wait=%q", b.State, b.Wait)
		}
		if j3 := agentJobForID(t, be.s, b.JobID); j3.CLI != assessorCLI {
			t.Fatalf("tier 2 job = %s/%s, want %s", j3.CLI, j3.Model, assessorCLI)
		}
	})

	t.Run("escalated assessor round falls back to opencode with strong bar when assessor CLI hits limit", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		registerOpencodeOpenLLMsRunner(t, be.s, be.admin, "openllms-box")
		pr := be.open()
		be.start(pr)
		b := be.toAssessor()

		// Exhaust Claude's 7-day quota and fail the running assessor round on a limit.
		week := be.clockNow().Add(48 * time.Hour)
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, session) VALUES (?, ?, 'seven_day', 100, ?, 's')`,
			be.admin.User.ID, be.clockNow().UnixMilli(), week.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		be.failWith(b.JobID, "antigravity reported an error: You've hit your weekly limit · resets 5pm (UTC)")
		be.step()

		b = be.babysit()
		if b.JobID == 0 {
			t.Fatalf("assessor round froze instead of falling back: state=%s wait=%q", b.State, b.Wait)
		}
		j := agentJobForID(t, be.s, b.JobID)
		if j.CLI != "opencode" || j.Model != opencode.OpenLLMsCode || j.GatewayWeakest != babysitStrongBar || j.GatewayPaid != "never" {
			t.Fatalf("escalated fallback = %s/%s weakest=%q paid=%q, want opencode/%s weakest=%q paid=never",
				j.CLI, j.Model, j.GatewayWeakest, j.GatewayPaid, opencode.OpenLLMsCode, babysitStrongBar)
		}
	})

	t.Run("claude runner signed out falls back immediately to opencode openllms/code", func(t *testing.T) {
		be := newBabysitEnv(t)
		no := false
		if _, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
			Name:     "claude-signed-out",
			Version:  "test",
			CLIs:     []RunnerCLI{{Name: "claude", SignedIn: &no}},
			Features: []string{FeatureAudit},
		}); err != nil {
			t.Fatal(err)
		}
		registerOpencodeOpenLLMsRunner(t, be.s, be.admin, "openllms-box")
		pr := be.open()
		be.start(pr)
		be.ci("7777777aaaa", CheckFailed)

		b := be.babysit()
		if b.JobID == 0 {
			t.Fatalf("expected immediate OpenLLMs fallback when Claude is signed out; state=%s wait=%q", b.State, b.Wait)
		}
		j := agentJobForID(t, be.s, b.JobID)
		if j.CLI != "opencode" || j.Model != opencode.OpenLLMsCode || j.GatewayWeakest != babysitFloorBar {
			t.Fatalf("job = %s/%s weakest=%q", j.CLI, j.Model, j.GatewayWeakest)
		}
	})

	t.Run("claude quota over-pace hold falls back to opencode openllms/code when online", func(t *testing.T) {
		be := newBabysitEnv(t)
		now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
		be.setClock(now)
		be.claudeOnlyRunnerOnline()
		registerOpencodeOpenLLMsRunner(t, be.s, be.admin, "openllms-box")
		seedClaudeOverPace(t, be.s, be.admin.User.ID, now)

		pr := be.open()
		be.start(pr)
		be.ci(pr.HeadSHA, CheckFailed)

		b := be.babysit()
		if b.JobID == 0 {
			t.Fatalf("expected OpenLLMs fallback during Claude quota hold, got state=%s wait=%q", b.State, b.Wait)
		}
		j := agentJobForID(t, be.s, b.JobID)
		if j.CLI != "opencode" || j.Model != opencode.OpenLLMsCode || j.GatewayWeakest != babysitFloorBar || j.GatewayPaid != "never" {
			t.Fatalf("job = %s/%s weakest=%q paid=%q, want opencode/%s weakest=%q paid=never",
				j.CLI, j.Model, j.GatewayWeakest, j.GatewayPaid, opencode.OpenLLMsCode, babysitFloorBar)
		}
		// If the free-only OpenLLMs pool has no model at the bar during a temporary
		// pace hold, opencode backs off and the babysit rests cleanly under WP-2460
		// without burning paid quota or oscillating.
		be.failWith(b.JobID, "opencode's model refused: no_model_at_bar: nothing at the quality bar")
		be.step()
		b = be.babysit()
		if b.JobID != 0 || b.State != BabysitResting || !isBabysitQuotaWait(b.Wait) {
			t.Fatalf("after free-only no_model_at_bar during pace hold: state=%s job=%d wait=%q, want resting on Claude quota", b.State, b.JobID, b.Wait)
		}
	})
}

func TestAuditCheckRoutesThroughOpenLLMsCapabilityBarWithFallback(t *testing.T) {
	t.Run("gateway/audit first, then opencode/openllms/review-verify, then claude/haiku", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		opBox := registerOpencodeOpenLLMsRunner(t, e.s, e.admin, "openllms-check-box")

		r1 := e.review("Merge loses an update")
		e.mark(r1, "rejected")
		if res, err := e.ship(e.task.Key, ShipAuto); err != nil || !e.heldForCheck(res) {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		e.stopWith("Waiting.")
		e.s.Wait()

		// Slot 0: gateway/audit with reviewFloorBar and noOpenLLMsFeedback=true.
		w1 := e.poll(e.admin, e.box, RunnerPoll{})
		if w1.Job == nil {
			t.Fatal("expected gateway/audit check job")
		}
		j1 := agentJobOf(t, w1.Job)
		if j1.CLI != GatewayCLI || j1.Model != gatewayAuditModel || j1.GatewayWeakest != reviewFloorBar || j1.GatewayPaid != "never" || !j1.GatewayNoFeedback {
			t.Fatalf("slot 0 job = %+v, want gateway/audit weakest=%q paid=never noFeedback=true", j1, reviewFloorBar)
		}

		// Fail gateway/audit -> advances to slot 1: opencode/openllms/review-verify with reviewFloorBar.
		e.finishAudit(w1.Job, "failed")
		e.s.Wait()
		w2 := e.poll(e.admin, opBox, RunnerPoll{})
		if w2.Job == nil {
			t.Fatal("expected opencode/openllms/review-verify fallback check job")
		}
		j2 := agentJobOf(t, w2.Job)
		if j2.CLI != "opencode" || j2.Model != opencode.OpenLLMsVerify || j2.GatewayWeakest != reviewFloorBar || j2.GatewayPaid != "never" {
			t.Fatalf("slot 1 job = %+v, want opencode/%s weakest=%q paid=never", j2, opencode.OpenLLMsVerify, reviewFloorBar)
		}

		// Fail opencode -> advances to slot 2: local claude/haiku fallback.
		e.finishAudit(w2.Job, "failed")
		e.s.Wait()
		w3 := e.poll(e.admin, e.box, RunnerPoll{})
		if w3.Job == nil {
			t.Fatal("expected claude/haiku local fallback check job")
		}
		j3 := agentJobOf(t, w3.Job)
		if j3.CLI != "claude" || j3.Model != "haiku" {
			t.Fatalf("slot 2 job = %s/%s, want claude/haiku", j3.CLI, j3.Model)
		}
	})

	t.Run("exhausted Claude quota omits local claude/haiku from checkAuditChain", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		registerOpencodeOpenLLMsRunner(t, e.s, e.admin, "openllms-check-box")
		week := e.clockNow().Add(48 * time.Hour)
		if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, session) VALUES (?, ?, 'seven_day', 100, ?, 's')`,
			e.admin.User.ID, e.clockNow().UnixMilli(), week.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		chain := e.s.checkAuditChain(e.ctx, e.admin.User.ID, 0)
		if len(chain) != 2 || chain[0].CLI != GatewayCLI || chain[1].CLI != "opencode" || chain[1].Model != opencode.OpenLLMsVerify {
			t.Fatalf("checkAuditChain at 100%% Claude quota = %+v, want [gateway/audit, opencode/%s]", chain, opencode.OpenLLMsVerify)
		}
	})

	t.Run("exhausted or held Claude quota omits unclaimable claude/haiku when gateway/audit is in chain (5085.1)", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		r1 := e.review("Merge loses an update")
		e.mark(r1, "rejected")

		// Seed 92% seven_day quota (above default 90% autopilot cap so
		// claudeQuotaHoldFor holds automated Claude jobs, even below 99%).
		week := e.clockNow().Add(48 * time.Hour)
		if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, session) VALUES (?, ?, 'seven_day', 92, ?, 's')`,
			e.admin.User.ID, e.clockNow().UnixMilli(), week.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		// e.box has FeatureGatewayAudit + claude, NO opencode OpenLLMs runner.
		// claude/haiku must NOT be appended because claudeQuotaHoldFor would hold
		// it unclaimable until checkPatience (30m) expires.
		chain92 := e.s.checkAuditChain(e.ctx, e.admin.User.ID, 0)
		if len(chain92) != 1 || chain92[0].CLI != GatewayCLI || chain92[0].Model != gatewayAuditModel {
			t.Fatalf("checkAuditChain at 92%% quota with gateway runner = %+v, want [gateway/audit]", chain92)
		}

		// Also at 100% seven_day quota: failing gateway/audit must settle the
		// AuditCheck cleanly instead of queuing an unclaimable claude/haiku slot.
		if _, err := e.s.db.W.Exec(`UPDATE quota_samples SET percent = 100 WHERE user_id = ?`, e.admin.User.ID); err != nil {
			t.Fatal(err)
		}
		chain := e.s.checkAuditChain(e.ctx, e.admin.User.ID, 0)
		if len(chain) != 1 || chain[0].CLI != GatewayCLI || chain[0].Model != gatewayAuditModel {
			t.Fatalf("checkAuditChain at 100%% quota with gateway runner = %+v, want [gateway/audit]", chain)
		}
		if res, err := e.ship(e.task.Key, ShipAuto); err != nil || !e.heldForCheck(res) {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		e.stopWith("Waiting.")
		e.s.Wait()
		w1 := e.poll(e.admin, e.box, RunnerPoll{})
		if w1.Job == nil || agentJobOf(t, w1.Job).CLI != GatewayCLI {
			t.Fatalf("slot 0 job = %+v, want gateway/audit", w1.Job)
		}
		var checkAuditID int64
		if err := e.s.db.R.QueryRow(`SELECT coalesce(source_id, 0) FROM runner_jobs WHERE id = ?`, w1.Job.ID).Scan(&checkAuditID); err != nil || checkAuditID == 0 {
			t.Fatalf("checkAuditID = %d, %v", checkAuditID, err)
		}
		e.finishAudit(w1.Job, "failed")
		e.s.Wait()
		// AuditCheck settled immediately as failed (no stranded unclaimable claude/haiku job).
		var checkStatus string
		if err := e.s.db.R.QueryRow(`SELECT status FROM code_audits WHERE id = ?`, checkAuditID).Scan(&checkStatus); err != nil {
			t.Fatal(err)
		}
		if checkStatus != AuditFailed {
			t.Fatalf("check audit status after gateway/audit failed at 100%% Claude quota = %q, want %q", checkStatus, AuditFailed)
		}

		// When owner has NO runner with FeatureGatewayAudit (and no opencode OpenLLMs),
		// chain has no OpenLLMs route and falls back to [claude/haiku] rather than empty.
		if _, err := e.s.db.W.Exec(`UPDATE runners SET features = '["audit"]' WHERE id = ?`, e.box.ID); err != nil {
			t.Fatal(err)
		}
		chainNoGWRunner := e.s.checkAuditChain(e.ctx, e.admin.User.ID, 0)
		if len(chainNoGWRunner) != 1 || chainNoGWRunner[0].CLI != "claude" || chainNoGWRunner[0].Model != "haiku" {
			t.Fatalf("checkAuditChain without FeatureGatewayAudit runner = %+v, want [claude/haiku]", chainNoGWRunner)
		}
	})

	t.Run("without gateway or opencode falls back cleanly to claude/haiku", func(t *testing.T) {
		be := newBabysitEnv(t)
		chain := be.s.checkAuditChain(be.ctx, be.admin.User.ID, 0)
		if len(chain) != 1 || chain[0].CLI != "claude" || chain[0].Model != "haiku" {
			t.Fatalf("checkAuditChain without OpenLLMs = %+v, want [claude/haiku]", chain)
		}
	})

	t.Run("claimable claude/haiku at 99% week-end ramp stays in checkAuditChain and is claimable (5091.1)", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		r1 := e.review("Merge loses an update")
		e.mark(r1, "rejected")

		// Seed seven_day at 99% with resets_at 15 minutes away (inside the
		// week-end ramp so claudeQuotaHoldFor is nil and automated Claude jobs
		// remain claimable).
		resetsAt := e.clockNow().Add(15 * time.Minute)
		if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, session) VALUES (?, ?, 'seven_day', 99, ?, 's')`,
			e.admin.User.ID, e.clockNow().UnixMilli(), resetsAt.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if hold, err := e.s.claudeQuotaHoldFor(e.ctx, e.s.db.R, e.admin.User.ID, e.p.ID); err != nil || hold != nil {
			t.Fatalf("claudeQuotaHoldFor at 99%% week-end ramp = (%+v, %v), want nil", hold, err)
		}
		chain := e.s.checkAuditChain(e.ctx, e.admin.User.ID, e.p.ID)
		if len(chain) != 2 || chain[0].CLI != GatewayCLI || chain[1].CLI != "claude" || chain[1].Model != "haiku" {
			t.Fatalf("checkAuditChain at 99%% week-end ramp = %+v, want [gateway/audit, claude/haiku]", chain)
		}
		if res, err := e.ship(e.task.Key, ShipAuto); err != nil || !e.heldForCheck(res) {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		e.stopWith("Waiting.")
		e.s.Wait()
		w1 := e.poll(e.admin, e.box, RunnerPoll{})
		if w1.Job == nil || agentJobOf(t, w1.Job).CLI != GatewayCLI {
			t.Fatalf("slot 0 job = %+v, want gateway/audit", w1.Job)
		}
		// Failing gateway/audit must fall back to claude/haiku and e.box must claim it.
		e.finishAudit(w1.Job, "failed")
		e.s.Wait()
		w2 := e.poll(e.admin, e.box, RunnerPoll{})
		if w2.Job == nil {
			t.Fatal("expected claude/haiku fallback job to be claimable at 99% week-end ramp")
		}
		if j2 := agentJobOf(t, w2.Job); j2.CLI != "claude" || j2.Model != "haiku" {
			t.Fatalf("slot 1 job = %s/%s, want claude/haiku", j2.CLI, j2.Model)
		}
	})

	t.Run("advanceAuditNow keeps claimable claude slot at 99% week-end ramp (5091.2)", func(t *testing.T) {
		se := newShipEnv(t, "github")
		now := time.Date(2026, 12, 15, 23, 0, 0, 0, time.UTC)
		se.setClock(now)
		yes := true
		se.runner(se.admin, "box", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureConfine}
			r.CLIs = []RunnerCLI{
				{Name: "claude", Version: "2.1", SignedIn: &yes},
				{Name: "cursor", Version: "1.0", SignedIn: &yes},
			}
		})
		auditModels := []string{"claude/sonnet", "cursor/gpt-5"}
		if _, err := se.s.SetAuditModelSettings(se.ctx, se.admin, AuditModelSettingsInput{Models: &auditModels}); err != nil {
			t.Fatal(err)
		}
		resetsAt := now.Add(15 * time.Minute)
		if _, err := se.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, session) VALUES (?, ?, 'seven_day', 99, ?, 's')`,
			se.admin.User.ID, now.UnixMilli(), resetsAt.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		au, err := se.s.RequestAudit(se.ctx, se.admin, AuditInput{Project: se.p.Key, Repo: "me/app", Target: "branch", Ref: "main"})
		if err != nil {
			t.Fatal(err)
		}
		se.s.Wait()
		gotAu, err := se.s.auditRow(se.ctx, au.ID)
		if err != nil {
			t.Fatal(err)
		}
		if gotAu.Slot != 0 || gotAu.JobID == nil {
			t.Fatalf("advanceAuditNow skipped claimable claude slot at 99%% week-end ramp: slot=%d job=%v attempts=%+v", gotAu.Slot, gotAu.JobID, gotAu.Attempts)
		}
		if j := agentJobForID(t, se.s, *gotAu.JobID); j.CLI != "claude" || j.Model != "sonnet" {
			t.Fatalf("queued slot 0 job = %s/%s, want claude/sonnet", j.CLI, j.Model)
		}
	})
}

func TestAuditHelpersResolveToOpenLLMsWhenClaudeExhausted(t *testing.T) {
	be := newBabysitEnv(t)
	yes := true
	claudeBox, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
		Name:     "claude-box",
		Version:  "test",
		CLIs:     []RunnerCLI{{Name: "claude", SignedIn: &yes}},
		Features: []string{FeatureAudit, FeatureGatewayAudit},
	})
	if err != nil {
		t.Fatal(err)
	}
	openLLMsBox := registerOpencodeOpenLLMsRunner(t, be.s, be.admin, "openllms-box")

	base := auditHelpersFor(AuditInput{purpose: AuditReview, helpers: &AuditHelpers{Verify: true, Panel: []PanelCheck{{Name: "goals", Ask: "check goals"}}}}, "PR")
	if base.CLI != "claude" || base.Model != "haiku" || base.FallbackCLI != "opencode" || base.FallbackModel != opencode.OpenLLMsVerify || base.Weakest != reviewFloorBar || base.JudgeWeakest != elevatedAuditBar {
		t.Fatalf("auditHelpersFor = %+v", base)
	}

	// Healthy Claude quota keeps primary claude/haiku with OpenLLMs failover metadata on both runners.
	healthy := be.s.resolveAuditHelpersForRunner(be.ctx, be.admin.User.ID, claudeBox, base)
	if healthy.CLI != "claude" || healthy.Model != "haiku" || healthy.FallbackCLI != "opencode" {
		t.Fatalf("healthy resolveAuditHelpersForRunner(claudeBox) = %+v, want primary claude with opencode fallback", healthy)
	}

	// At 100% Claude quota:
	// - A claiming runner WITH opencode+FeatureOpenLLMs gets helpers routed directly to OpenLLMs.
	// - A claiming runner WITHOUT opencode+FeatureOpenLLMs keeps claude (never broken opencode).
	week := be.clockNow().Add(48 * time.Hour)
	if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, session) VALUES (?, ?, 'seven_day', 100, ?, 's')`,
		be.admin.User.ID, be.clockNow().UnixMilli(), week.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	exhaustedOpenLLMs := be.s.resolveAuditHelpersForRunner(be.ctx, be.admin.User.ID, openLLMsBox, base)
	if exhaustedOpenLLMs.CLI != "opencode" || exhaustedOpenLLMs.Model != opencode.OpenLLMsVerify || exhaustedOpenLLMs.Weakest != reviewFloorBar || exhaustedOpenLLMs.JudgeWeakest != elevatedAuditBar || exhaustedOpenLLMs.FallbackCLI != "" {
		t.Fatalf("exhausted resolveAuditHelpersForRunner(openLLMsBox) = %+v, want opencode/%s with capability bars", exhaustedOpenLLMs, opencode.OpenLLMsVerify)
	}
	exhaustedClaudeOnly := be.s.resolveAuditHelpersForRunner(be.ctx, be.admin.User.ID, claudeBox, base)
	if exhaustedClaudeOnly.CLI != "claude" {
		t.Fatalf("exhausted resolveAuditHelpersForRunner(claudeBox) = %+v, must not rewrite to opencode for runner without FeatureOpenLLMs", exhaustedClaudeOnly)
	}
	if base.CLI != "claude" {
		t.Fatalf("resolveAuditHelpersForRunner mutated input helpers: %+v", base)
	}
}

// TestOpenLLMsFeatureRequiredAtClaimTime proves that an opencode runner lacking
// FeatureOpenLLMs cannot claim a queued opencode/openllms/* job carrying
// capability-bar routing (jobFeatureCol / jobFeatureColJ enforcement, WP-2538).
func TestOpenLLMsFeatureRequiredAtClaimTime(t *testing.T) {
	be := newBabysitEnv(t)
	plainOpencode, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
		Name:     "plain-opencode",
		Version:  "test",
		CLIs:     []RunnerCLI{{Name: "opencode"}},
		Features: []string{FeatureAudit},
	})
	if err != nil {
		t.Fatal(err)
	}
	openLLMsBox := registerOpencodeOpenLLMsRunner(t, be.s, be.admin, "openllms-cap-box")

	raw, _ := json.Marshal(AgentJob{
		CLI:            "opencode",
		Model:          opencode.OpenLLMsCode,
		Prompt:         "fix failing test",
		Repo:           "https://git.example.com/me/app.git",
		Base:           "feat",
		Branch:         "feat",
		Push:           true,
		Permission:     AgentEditRun,
		GatewayWeakest: babysitFloorBar,
		GatewayPaid:    "fallback",
	})
	job, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind:    JobAgent,
		OwnerID: be.admin.User.ID,
		Input:   raw,
		Source:  babysitSource,
		Timeout: 600,
	})
	if err != nil {
		t.Fatalf("EnqueueRunnerJob: %v", err)
	}

	// Plain opencode runner without FeatureOpenLLMs must NOT claim it.
	zero := 0.0
	w1, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: plainOpencode.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if w1.Job != nil {
		t.Fatalf("runner without FeatureOpenLLMs claimed barred openllms job #%d", w1.Job.ID)
	}

	// Runner advertising FeatureOpenLLMs claims it cleanly.
	w2, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: openLLMsBox.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if w2.Job == nil || w2.Job.ID != job.ID {
		t.Fatalf("FeatureOpenLLMs runner poll = %+v, want job #%d", w2.Job, job.ID)
	}

	// Plain openllms/free jobs without routing fields must also require FeatureOpenLLMs (WP-2883).
	rawFree, _ := json.Marshal(AgentJob{
		CLI:        "opencode",
		Model:      opencode.OpenLLMsFree,
		Prompt:     "review diff",
		Repo:       "https://git.example.com/me/app.git",
		Base:       "feat",
		ReadOnly:   true,
		Permission: AgentRead,
	})
	freeJob, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind:    JobAgent,
		OwnerID: be.admin.User.ID,
		Input:   rawFree,
		Source:  prReconcileSource,
		Timeout: 600,
	})
	if err != nil {
		t.Fatalf("EnqueueRunnerJob openllms/free: %v", err)
	}
	w3, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: plainOpencode.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if w3.Job != nil {
		t.Fatalf("runner without FeatureOpenLLMs claimed plain openllms/free job #%d", w3.Job.ID)
	}
	w4, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: openLLMsBox.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if w4.Job == nil || w4.Job.ID != freeJob.ID {
		t.Fatalf("FeatureOpenLLMs runner poll for openllms/free = %+v, want job #%d", w4.Job, freeJob.ID)
	}

	// auditRunnersWhy and offClaudeRunnable must also require FeatureOpenLLMs
	// for opencode + openllms/* models and allow SignedIn=false when FeatureOpenLLMs is present.
	bob := be.user("bob-ol-check", false)
	yes, no := true, false
	plainBob, err := be.s.RegisterRunner(be.ctx, bob, RunnerRegistration{
		Name:     "bob-plain-oc",
		Version:  "test",
		CLIs:     []RunnerCLI{{Name: "opencode", SignedIn: &yes}},
		Features: []string{FeatureAudit},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = plainBob
	olModel := AgentModel{CLI: "opencode", Model: opencode.OpenLLMsReview}
	if why := be.s.auditRunnersWhy(be.ctx, bob.User.ID, []AgentModel{olModel}); why == "" || !strings.Contains(why, "OpenLLMs") {
		t.Fatalf("auditRunnersWhy without FeatureOpenLLMs = %q, want OpenLLMs error", why)
	}
	if _, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind:    JobAudit,
		OwnerID: bob.User.ID,
		Input:   rawFree,
		Source:  auditSource,
		Timeout: 600,
	}); err == nil || !strings.Contains(err.Error(), "OpenLLMs") {
		t.Fatalf("EnqueueRunnerJob without FeatureOpenLLMs = %v, want OpenLLMs error", err)
	}
	if be.s.offClaudeRunnable(be.ctx, bob.User.ID, "", "")(olModel) {
		t.Fatal("offClaudeRunnable returned true for opencode/openllms/* on a runner lacking FeatureOpenLLMs")
	}
	if be.s.hasOnlineAuditRunnerForModel(be.ctx, bob.User.ID, olModel) {
		t.Fatal("hasOnlineAuditRunnerForModel returned true for opencode/openllms/* on a runner lacking FeatureOpenLLMs")
	}
	// Runner with FeatureOpenLLMs + SignedIn=false but lacking FeatureAudit must report older wp, not generic error.
	if _, err := be.s.RegisterRunner(be.ctx, bob, RunnerRegistration{
		Name:     "bob-old-ol-oc",
		Version:  "test",
		CLIs:     []RunnerCLI{{Name: "opencode", SignedIn: &no}},
		Features: []string{FeatureOpenLLMs},
	}); err != nil {
		t.Fatal(err)
	}
	if why := be.s.auditRunnersWhy(be.ctx, bob.User.ID, []AgentModel{olModel}); !strings.Contains(why, "bob-old-ol-oc runs an older wp") {
		t.Fatalf("auditRunnersWhy with old FeatureOpenLLMs runner = %q, want older wp message", why)
	}
	if _, err := be.s.RegisterRunner(be.ctx, bob, RunnerRegistration{
		Name:     "bob-ol-oc",
		Version:  "test",
		CLIs:     []RunnerCLI{{Name: "opencode", SignedIn: &no}},
		Features: []string{FeatureAudit, FeatureOpenLLMs},
	}); err != nil {
		t.Fatal(err)
	}
	if why := be.s.auditRunnersWhy(be.ctx, bob.User.ID, []AgentModel{olModel}); why != "" {
		t.Fatalf("auditRunnersWhy rejected opencode/openllms/* on FeatureOpenLLMs runner with SignedIn=false: %q", why)
	}
	if !be.s.offClaudeRunnable(be.ctx, bob.User.ID, "", "")(olModel) {
		t.Fatal("offClaudeRunnable returned false for opencode/openllms/* on FeatureOpenLLMs runner with SignedIn=false")
	}
	if !be.s.hasOnlineAuditRunnerForModel(be.ctx, bob.User.ID, olModel) {
		t.Fatal("hasOnlineAuditRunnerForModel returned false for opencode/openllms/* on FeatureOpenLLMs runner with SignedIn=false")
	}
}

// TestVerifyHeldRejectsOpenLLMsOpencodeRound proves held protected-file edits
// from an opencode/openllms/code round fail closed for human review because
// OpenLLMs routes the authoring model family dynamically (WP-ADR169, WP-2538).
func TestVerifyHeldRejectsOpenLLMsOpencodeRound(t *testing.T) {
	be := newBabysitEnv(t)
	pr := be.open()
	v := be.s.verifyHeld(be.ctx, pr, &BabysitRound{N: 1, CLI: "opencode", Model: opencode.OpenLLMsCode}, &HeldEdit{Files: []string{".github/workflows/ci.yml"}, Patch: "diff"}, false)
	if v.decision != heldReject || !strings.Contains(v.why, "OpenLLMs") {
		t.Fatalf("verifyHeld(opencode) = %+v, want heldReject naming OpenLLMs", v)
	}
	// An assessor round whose persisted CLI still says antigravity must also
	// fail closed when its Ran model or runner_jobs.cli indicates OpenLLMs/opencode (c10663).
	vRan := be.s.verifyHeld(be.ctx, pr, &BabysitRound{N: 2, Assessor: true, CLI: assessorCLI, Model: assessorModel, Ran: "openllms/kilo-vpn/meta/muse-ember-1.1:free"}, &HeldEdit{Files: []string{".github/workflows/ci.yml"}, Patch: "diff"}, false)
	if vRan.decision != heldReject || !strings.Contains(vRan.why, "OpenLLMs") {
		t.Fatalf("verifyHeld(assessor with OpenLLMs Ran) = %+v, want heldReject naming OpenLLMs", vRan)
	}
	registerOpencodeOpenLLMsRunner(t, be.s, be.admin, "openllms-held-box")
	raw, _ := json.Marshal(AgentJob{CLI: "opencode", Model: opencode.OpenLLMsCode, Prompt: "fix", Repo: "https://git.example.com/me/app.git", Base: "feat", Branch: "feat"})
	job, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{Kind: JobAgent, OwnerID: be.admin.User.ID, Input: raw, Source: babysitSource, Timeout: 600})
	if err != nil {
		t.Fatalf("EnqueueRunnerJob: %v", err)
	}
	vJob := be.s.verifyHeld(be.ctx, pr, &BabysitRound{N: 3, Job: job.ID, Assessor: true, CLI: assessorCLI, Model: assessorModel}, &HeldEdit{Files: []string{".github/workflows/ci.yml"}, Patch: "diff"}, false)
	if vJob.decision != heldReject || !strings.Contains(vJob.why, "OpenLLMs") {
		t.Fatalf("verifyHeld(assessor with opencode runner_job) = %+v, want heldReject naming OpenLLMs", vJob)
	}
}

// TestRoundRunnerWaitIgnoresStaleOpencodeLimitWithoutOnlineOpenLLMsRunner proves
// that an active opencode backoff does not hold a primary CLI round or block
// no-runner handover when no OpenLLMs runner is online (review c10664).
func TestRoundRunnerWaitIgnoresStaleOpencodeLimitWithoutOnlineOpenLLMsRunner(t *testing.T) {
	be := newBabysitEnv(t)
	pr := be.open()
	b := &Babysit{
		ownerID: be.admin.User.ID,
		limits: map[string]cliLimit{
			"opencode": {Until: be.clockNow().Add(30 * time.Minute).UnixMilli(), At: be.clockNow().UnixMilli()},
		},
	}
	// Owner has neither Antigravity nor an online OpenLLMs runner: stale
	// opencode backoff must not return a wait (must allow normal no-runner handover).
	if wait := be.s.roundRunnerWait(be.ctx, b, pr, assessorCLI); wait != "" {
		t.Fatalf("roundRunnerWait(assessor, no online OpenLLMs runner) = %q, want empty", wait)
	}
	// Once an OpenLLMs runner IS online, opencode backoff holds the round until it lifts.
	registerOpencodeOpenLLMsRunner(t, be.s, be.admin, "openllms-wait-box")
	if wait := be.s.roundRunnerWait(be.ctx, b, pr, assessorCLI); !strings.Contains(wait, "OpenCode") {
		t.Fatalf("roundRunnerWait(assessor, online OpenLLMs runner in backoff) = %q, want OpenCode limit wait", wait)
	}
	// When an assessor round is held by a pool-specific Gemini limit (without
	// b.limits["antigravity"] set) that resets later than opencode's backoff,
	// roundRunnerWait must compare against the Gemini pool's Until and pick the
	// earlier OpenCode wait (c10692).
	b.limits[QuotaPoolAntigravityGemini] = cliLimit{Until: be.clockNow().Add(2 * time.Hour).UnixMilli(), At: be.clockNow().UnixMilli()}
	if wait := be.s.roundRunnerWait(be.ctx, b, pr, assessorCLI); !strings.Contains(wait, "OpenCode") {
		t.Fatalf("roundRunnerWait(assessor with later Gemini pool limit) = %q, want earlier OpenCode limit wait", wait)
	}
}

// TestExhaustedClaudeAuditDefersToOpenLLMsRunnerForHelpers proves that when
// Claude quota is unavailable and an audit job carries Claude->OpenLLMs
// fallback helpers, a Claude-only runner without FeatureOpenLLMs defers the
// claim to an online OpenLLMs-capable runner that can take the job, rather than
// claiming it and failing helpers on exhausted Claude (audit #5073.2).
func TestExhaustedClaudeAuditDefersToOpenLLMsRunnerForHelpers(t *testing.T) {
	be := newBabysitEnv(t)
	yes := true
	claudeBox, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
		Name:     "claude-only-box",
		Version:  "test",
		CLIs:     []RunnerCLI{{Name: "claude", SignedIn: &yes}},
		Features: []string{FeatureAudit, FeatureGatewayAudit},
	})
	if err != nil {
		t.Fatal(err)
	}
	openLLMsBox := registerOpencodeOpenLLMsRunner(t, be.s, be.admin, "openllms-helper-box")

	// Seed 100% Claude seven_day quota.
	week := be.clockNow().Add(48 * time.Hour)
	if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, session) VALUES (?, ?, 'seven_day', 100, ?, 's')`,
		be.admin.User.ID, be.clockNow().UnixMilli(), week.UnixMilli()); err != nil {
		t.Fatal(err)
	}

	helpers := auditHelpersFor(AuditInput{purpose: AuditReview, helpers: &AuditHelpers{Verify: true, Panel: []PanelCheck{{Name: "goals", Ask: "check goals"}}}}, "PR")
	raw, _ := json.Marshal(AgentJob{
		CLI:        GatewayCLI,
		Model:      gatewayAuditModel,
		Prompt:     "Review diff",
		Repo:       "https://git.example.com/me/app.git",
		Base:       "main",
		ReadOnly:   true,
		Permission: AgentRead,
		Helpers:    helpers,
	})
	job, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind:    JobAudit,
		OwnerID: be.admin.User.ID,
		Input:   raw,
		Source:  auditSource,
		Timeout: 600,
	})
	if err != nil {
		t.Fatalf("EnqueueRunnerJob: %v", err)
	}

	// Claude-only runner must NOT claim the audit while openLLMsBox is online and can take it.
	zero := 0.0
	wClaude, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: claudeBox.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if wClaude.Job != nil {
		t.Fatalf("claude-only runner claimed audit job #%d while OpenLLMs runner was online", wClaude.Job.ID)
	}

	// OpenLLMs runner claims the audit and gets helpers rewritten to opencode/openllms.
	wOpen, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: openLLMsBox.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if wOpen.Job == nil || wOpen.Job.ID != job.ID {
		t.Fatalf("openllms runner poll = %+v, want job #%d", wOpen.Job, job.ID)
	}
	claimed := agentJobOf(t, wOpen.Job)
	if claimed.Helpers == nil || claimed.Helpers.CLI != "opencode" || claimed.Helpers.Model != opencode.OpenLLMsVerify {
		t.Fatalf("claimed helpers = %+v, want cli=opencode model=%s", claimed.Helpers, opencode.OpenLLMsVerify)
	}

	// When openLLMsBox is offline, claudeBox must still claim a new audit (no starvation).
	if _, err := be.s.db.W.Exec(`UPDATE runners SET online = 0, last_seen_at = 0 WHERE id = ?`, openLLMsBox.ID); err != nil {
		t.Fatal(err)
	}
	job2, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind:    JobAudit,
		OwnerID: be.admin.User.ID,
		Input:   raw,
		Source:  auditSource,
		Timeout: 600,
	})
	if err != nil {
		t.Fatalf("EnqueueRunnerJob 2: %v", err)
	}
	wFallback, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: claudeBox.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if wFallback.Job == nil || wFallback.Job.ID != job2.ID {
		t.Fatalf("claude-only runner did not claim job #%d when OpenLLMs runner was offline: %+v", job2.ID, wFallback.Job)
	}
}

// TestQuotaOffUntilOverridesClaudeQuotaUnavailable proves that turning off
// quota limits via QuotaOffUntil overrides >=99% Claude quota samples in
// claudeQuotaUnavailable (keeping babysit rounds, AuditCheck, and helpers on
// Claude), while an active live quota guard hold still diverts to OpenLLMs
// (audit #5073.3).
func TestQuotaOffUntilOverridesClaudeQuotaUnavailable(t *testing.T) {
	be := newBabysitEnv(t)
	openLLMsBox := registerOpencodeOpenLLMsRunner(t, be.s, be.admin, "openllms-override-box")

	// Seed 100% seven_day sample.
	week := be.clockNow().Add(48 * time.Hour)
	if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, session) VALUES (?, ?, 'seven_day', 100, ?, 's')`,
		be.admin.User.ID, be.clockNow().UnixMilli(), week.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if !be.s.claudeQuotaUnavailable(be.ctx, be.admin.User.ID) {
		t.Fatal("expected claudeQuotaUnavailable=true at 100% seven_day without QuotaOffUntil")
	}

	// Set QuotaOffUntil in the future -> claudeQuotaUnavailable must return false.
	offUntil := be.clockNow().Add(2 * time.Hour)
	if _, err := be.s.SetAutopilot(be.ctx, be.admin, "", AutopilotSettingInput{QuotaOffUntil: &offUntil}); err != nil {
		t.Fatal(err)
	}
	if be.s.claudeQuotaUnavailable(be.ctx, be.admin.User.ID) {
		t.Fatal("expected claudeQuotaUnavailable=false while QuotaOffUntil is active")
	}

	// Babysit round stays on Claude (does not divert to OpenLLMs).
	be.runnerOnline()
	pr := be.open()
	be.arm(pr.Number)
	be.start(pr)
	be.ci(pr.HeadSHA, CheckFailed)
	b := be.babysit()
	if b.JobID == 0 {
		t.Fatalf("expected Claude babysit round with QuotaOffUntil active, got state=%s wait=%q", b.State, b.Wait)
	}
	if j := agentJobForID(t, be.s, b.JobID); j.CLI != claudeCLI {
		t.Fatalf("babysit job CLI = %q with QuotaOffUntil active, want %q", j.CLI, claudeCLI)
	}

	// AuditCheck includes claude/haiku while QuotaOffUntil is active.
	chain := be.s.checkAuditChain(be.ctx, be.admin.User.ID, 0)
	if !slices.ContainsFunc(chain, func(m AgentModel) bool { return m.CLI == "claude" && m.Model == "haiku" }) {
		t.Fatalf("checkAuditChain with QuotaOffUntil active = %+v, want claude/haiku included", chain)
	}

	// Audit helper resolution keeps Claude when runner has Claude and QuotaOffUntil is active.
	yes := true
	bothBox, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
		Name:     "both-box",
		Version:  "test",
		CLIs:     []RunnerCLI{{Name: "claude", SignedIn: &yes}, {Name: "opencode"}},
		Features: []string{FeatureAudit, FeatureOpenLLMs},
	})
	if err != nil {
		t.Fatal(err)
	}
	base := auditHelpersFor(AuditInput{purpose: AuditReview}, "PR")
	resolved := be.s.resolveAuditHelpersForRunner(be.ctx, be.admin.User.ID, bothBox, base)
	if resolved.CLI != "claude" {
		t.Fatalf("resolveAuditHelpersForRunner with QuotaOffUntil active = %+v, want claude", resolved)
	}

	// Live quota guard hold STILL overrides QuotaOffUntil and diverts AuditCheck,
	// audit helpers, and babysit rounds to OpenLLMs (c10649).
	seedGuardHold(t, be.s, be.admin.User.ID, be.clockNow(), be.clockNow().Add(time.Hour), "burst spend")
	if !be.s.claudeQuotaUnavailable(be.ctx, be.admin.User.ID) {
		t.Fatal("expected live guard hold to keep claudeQuotaUnavailable=true despite QuotaOffUntil")
	}
	heldChain := be.s.checkAuditChain(be.ctx, be.admin.User.ID, 0)
	if slices.ContainsFunc(heldChain, func(m AgentModel) bool { return m.CLI == "claude" }) {
		t.Fatalf("checkAuditChain under live guard hold = %+v, must omit claude/haiku", heldChain)
	}
	if !slices.ContainsFunc(heldChain, func(m AgentModel) bool { return m.CLI == "opencode" && m.Model == opencode.OpenLLMsVerify }) {
		t.Fatalf("checkAuditChain under live guard hold = %+v, want opencode/%s", heldChain, opencode.OpenLLMsVerify)
	}
	heldHelpers := be.s.resolveAuditHelpersForRunner(be.ctx, be.admin.User.ID, bothBox, base)
	if heldHelpers.CLI != "opencode" {
		t.Fatalf("resolveAuditHelpersForRunner under live guard hold = %+v, want opencode", heldHelpers)
	}
	// Finish the active Claude round and trigger a new CI failure -> babysit
	// diverts to opencode/openllms/code and openLLMsBox claims it.
	be.failWith(b.JobID, "round stopped")
	be.ci(pr.HeadSHA, CheckFailed)
	b = be.babysit()
	if b.JobID == 0 {
		t.Fatalf("expected OpenLLMs fallback round under live guard hold, got state=%s wait=%q", b.State, b.Wait)
	}
	if j := agentJobForID(t, be.s, b.JobID); j.CLI != "opencode" || j.Model != opencode.OpenLLMsCode {
		t.Fatalf("babysit job under live guard hold = %s/%s, want opencode/%s", j.CLI, j.Model, opencode.OpenLLMsCode)
	}
	zero := 0.0
	wGuard, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: openLLMsBox.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if wGuard.Job == nil || wGuard.Job.ID != b.JobID {
		t.Fatalf("openLLMsBox poll under live guard hold = %+v, want babysit job #%d", wGuard.Job, b.JobID)
	}
}

// TestClaimTxRechecksOpenLLMsHelperDeferral proves that if an OpenLLMs runner
// comes online between claimable() and claimRunnerJob()'s write transaction,
// the Claude-only runner still defers the audit inside the transaction so the
// OpenLLMs runner claims it with OpenLLMs helpers (audit #5085.3).
func TestClaimTxRechecksOpenLLMsHelperDeferral(t *testing.T) {
	be := newBabysitEnv(t)
	yes := true
	claudeBox, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
		Name:     "claude-toctou-box",
		Version:  "test",
		CLIs:     []RunnerCLI{{Name: "claude", SignedIn: &yes}},
		Features: []string{FeatureAudit, FeatureGatewayAudit},
	})
	if err != nil {
		t.Fatal(err)
	}
	openLLMsBox := registerOpencodeOpenLLMsRunner(t, be.s, be.admin, "openllms-toctou-box")
	// Start with openLLMsBox offline so claimable() sees no OpenLLMs runner.
	if _, err := be.s.db.W.Exec(`UPDATE runners SET online = 0, last_seen_at = 0 WHERE id = ?`, openLLMsBox.ID); err != nil {
		t.Fatal(err)
	}

	week := be.clockNow().Add(48 * time.Hour)
	if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, session) VALUES (?, ?, 'seven_day', 100, ?, 's')`,
		be.admin.User.ID, be.clockNow().UnixMilli(), week.UnixMilli()); err != nil {
		t.Fatal(err)
	}

	helpers := auditHelpersFor(AuditInput{purpose: AuditReview, helpers: &AuditHelpers{Verify: true}}, "PR")
	raw, _ := json.Marshal(AgentJob{
		CLI:        GatewayCLI,
		Model:      gatewayAuditModel,
		Prompt:     "Review diff",
		Repo:       "https://git.example.com/me/app.git",
		Base:       "main",
		ReadOnly:   true,
		Permission: AgentRead,
		Helpers:    helpers,
	})
	job, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind:    JobAudit,
		OwnerID: be.admin.User.ID,
		Input:   raw,
		Source:  auditSource,
		Timeout: 600,
	})
	if err != nil {
		t.Fatalf("EnqueueRunnerJob: %v", err)
	}

	// Bring openLLMsBox online right before claimRunnerJob's write transaction.
	hookRan := false
	be.s.runners.claimBeforeWrite = func(attempt int) {
		if attempt == 0 && !hookRan {
			hookRan = true
			_, _ = be.s.db.W.Exec(`UPDATE runners SET online = 1, last_seen_at = ? WHERE id = ?`, be.clockNow().UnixMilli(), openLLMsBox.ID)
		}
	}
	t.Cleanup(func() { be.s.runners.claimBeforeWrite = nil })

	zero := 0.0
	wClaude, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: claudeBox.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if !hookRan {
		t.Fatal("expected claimBeforeWrite hook to run")
	}
	if wClaude.Job != nil {
		t.Fatalf("claude-only runner claimed audit #%d despite OpenLLMs runner coming online before write tx", wClaude.Job.ID)
	}

	wOpen, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: openLLMsBox.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if wOpen.Job == nil || wOpen.Job.ID != job.ID {
		t.Fatalf("openLLMsBox poll = %+v, want job #%d", wOpen.Job, job.ID)
	}
	claimed := agentJobOf(t, wOpen.Job)
	if claimed.Helpers == nil || claimed.Helpers.CLI != "opencode" {
		t.Fatalf("claimed helpers = %+v, want opencode", claimed.Helpers)
	}
}

// TestOpencodeSignedOutDoesNotBlockOpenLLMsRunner proves that an opencode
// runner reporting Zen SignedIn=false but advertising FeatureOpenLLMs is still
// ready for and able to claim OpenLLMs capability-bar jobs (review c10646).
func TestOpencodeSignedOutDoesNotBlockOpenLLMsRunner(t *testing.T) {
	be := newBabysitEnv(t)
	no := false
	openLLMsBox, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
		Name:     "openllms-zen-signed-out",
		Version:  "test",
		CLIs:     []RunnerCLI{{Name: "opencode", SignedIn: &no}},
		Features: []string{FeatureAudit, FeatureOpenLLMs},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !opencodeOpenLLMsReady(openLLMsBox) {
		t.Fatal("expected opencodeOpenLLMsReady=true even when opencode Zen SignedIn=false")
	}
	raw, _ := json.Marshal(AgentJob{
		CLI:            "opencode",
		Model:          opencode.OpenLLMsCode,
		Prompt:         "fix",
		Repo:           "https://git.example.com/me/app.git",
		Base:           "feat",
		Branch:         "feat",
		Push:           true,
		Permission:     AgentEditRun,
		GatewayWeakest: babysitFloorBar,
		GatewayPaid:    "fallback",
	})
	job, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind:    JobAgent,
		OwnerID: be.admin.User.ID,
		Input:   raw,
		Source:  babysitSource,
		Timeout: 600,
	})
	if err != nil {
		t.Fatalf("EnqueueRunnerJob: %v", err)
	}
	zero := 0.0
	w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: openLLMsBox.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if w.Job == nil || w.Job.ID != job.ID {
		t.Fatalf("openLLMsBox poll = %+v, want job #%d", w.Job, job.ID)
	}
}

// TestOpenLLMsServedModelRecordedOnAuditAndBabysit proves that when the runner
// reports served_model from X-OpenLLMs-Model on an opencode/openllms/* audit or
// babysit round, Waypoint records the served model instead of only the virtual
// route slug (audit #5073.4 sweep).
func TestOpenLLMsServedModelRecordedOnAuditAndBabysit(t *testing.T) {
	t.Run("opencode/openllms audit records served_model", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		opBox := registerOpencodeOpenLLMsRunner(t, e.s, e.admin, "openllms-served-audit-box")

		r1 := e.review("Merge loses an update")
		e.mark(r1, "rejected")
		if res, err := e.ship(e.task.Key, ShipAuto); err != nil || !e.heldForCheck(res) {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		e.stopWith("Waiting.")
		e.s.Wait()

		// Fail gateway/audit (slot 0) to reach opencode/openllms/review-verify (slot 1).
		w1 := e.poll(e.admin, e.box, RunnerPoll{})
		if w1.Job == nil {
			t.Fatal("expected slot 0 gateway/audit job")
		}
		e.finishAudit(w1.Job, "failed")
		e.s.Wait()

		w2 := e.poll(e.admin, opBox, RunnerPoll{})
		if w2.Job == nil {
			t.Fatal("expected slot 1 opencode/openllms/review-verify job")
		}
		var auditID int64
		if err := e.s.db.R.QueryRow(`SELECT source_id FROM runner_jobs WHERE id = ?`, w2.Job.ID).Scan(&auditID); err != nil {
			t.Fatal(err)
		}
		resJSON := mustJSON(map[string]any{
			"answer":       "All marks verified.",
			"structured":   map[string]any{"summary": "Verified.", "findings": []any{}},
			"served_model": "openllms/kilo-vpn/meta/muse-ember-1.1:free",
		})
		if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, w2.Job.ID, RunnerFinish{State: "done", Result: []byte(resJSON)}); err != nil {
			t.Fatal(err)
		}
		e.s.Wait()

		got, err := e.s.GetAudit(e.ctx, e.admin, auditID)
		if err != nil {
			t.Fatal(err)
		}
		wantModel := "opencode/openllms/kilo-vpn/meta/muse-ember-1.1:free"
		if got.Model != wantModel {
			t.Fatalf("audit.Model = %q, want %q", got.Model, wantModel)
		}
		if len(got.Attempts) == 0 || got.Attempts[len(got.Attempts)-1].Ran != wantModel {
			t.Fatalf("last attempt = %+v, want Ran=%q", got.Attempts, wantModel)
		}
	})

	t.Run("opencode/openllms babysit round records served_model in Ran", func(t *testing.T) {
		be := newBabysitEnv(t)
		opBox := registerOpencodeOpenLLMsRunner(t, be.s, be.admin, "openllms-served-bs-box")
		week := be.clockNow().Add(48 * time.Hour)
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, session) VALUES (?, ?, 'seven_day', 100, ?, 's')`,
			be.admin.User.ID, be.clockNow().UnixMilli(), week.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		pr := be.open()
		be.arm(pr.Number)
		be.start(pr)
		be.ci(pr.HeadSHA, CheckFailed)
		b := be.babysit()
		if b.JobID == 0 {
			t.Fatalf("expected opencode babysit round, got state=%s wait=%q", b.State, b.Wait)
		}
		zero := 0.0
		w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: opBox.ID, Wait: &zero})
		if err != nil || w.Job == nil {
			t.Fatalf("poll opBox = %+v, %v", w, err)
		}
		resJSON := mustJSON(map[string]any{
			"answer":       "Fixed.",
			"pushed":       true,
			"commits":      []string{"abc1234"},
			"commit":       "abc1234",
			"served_model": "openllms/kilo-vpn/meta/muse-ember-1.1:free",
		})
		if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, w.Job.ID, RunnerFinish{State: "done", Result: []byte(resJSON)}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		b = be.babysit()
		if len(b.Rounds) == 0 || b.Rounds[0].Ran != "openllms/kilo-vpn/meta/muse-ember-1.1:free" {
			t.Fatalf("babysit round Ran = %+v, want openllms/kilo-vpn/meta/muse-ember-1.1:free", b.Rounds)
		}
	})
}

// TestCombinedOpenLLMsAndUnreportedFeaturesRequired proves that a job needing
// both FeatureOpenLLMs and FeatureUnreported requires a runner advertising both.
func TestCombinedOpenLLMsAndUnreportedFeaturesRequired(t *testing.T) {
	be := newBabysitEnv(t)
	onlyOpenLLMs, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
		Name:     "only-openllms",
		Version:  "test",
		CLIs:     []RunnerCLI{{Name: "opencode"}},
		Features: []string{FeatureAudit, FeatureOpenLLMs},
	})
	if err != nil {
		t.Fatal(err)
	}
	onlyUnreported, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
		Name:     "only-unreported",
		Version:  "test",
		CLIs:     []RunnerCLI{{Name: "opencode"}},
		Features: []string{FeatureAudit, FeatureUnreported},
	})
	if err != nil {
		t.Fatal(err)
	}
	both, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
		Name:     "both-features",
		Version:  "test",
		CLIs:     []RunnerCLI{{Name: "opencode"}},
		Features: []string{FeatureAudit, FeatureOpenLLMs, FeatureUnreported},
	})
	if err != nil {
		t.Fatal(err)
	}

	raw, _ := json.Marshal(AgentJob{
		CLI:            "opencode",
		Model:          opencode.OpenLLMsReview,
		Prompt:         "audit silently",
		Repo:           "https://git.example.com/me/app.git",
		Base:           "main",
		ReadOnly:       true,
		Permission:     AgentRead,
		GatewayWeakest: reviewFloorBar,
		Unreported:     true,
	})
	job, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind:    JobAudit,
		OwnerID: be.admin.User.ID,
		Input:   raw,
		Source:  auditSource,
		Timeout: 600,
	})
	if err != nil {
		t.Fatalf("EnqueueRunnerJob: %v", err)
	}
	zero := 0.0
	for _, r := range []*Runner{onlyOpenLLMs, onlyUnreported} {
		w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: r.ID, Wait: &zero})
		if err != nil {
			t.Fatal(err)
		}
		if w.Job != nil {
			t.Fatalf("runner %s (%v) claimed job #%d needing both openllms and unreported", r.Name, r.Features, w.Job.ID)
		}
	}
	w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: both.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if w.Job == nil || w.Job.ID != job.ID {
		t.Fatalf("runner with both features poll = %+v, want job #%d", w.Job, job.ID)
	}
}

func agentJobForID(t *testing.T, s *Service, id int64) AgentJob {
	t.Helper()
	var raw string
	if err := s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE id = ?`, id).Scan(&raw); err != nil {
		t.Fatalf("read runner_job %d: %v", id, err)
	}
	var j AgentJob
	if err := json.Unmarshal([]byte(raw), &j); err != nil {
		t.Fatalf("unmarshal runner_job %d (%s): %v", id, fmt.Sprintf("%.80s", raw), err)
	}
	return j
}
