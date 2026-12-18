package core

import (
	"encoding/json"
	"fmt"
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
		be.runnerOnline()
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
		if j2.GatewayWeakest != babysitFloorBar || j2.GatewayPaid != "fallback" {
			t.Fatalf("fallback routing = weakest:%q paid:%q, want %q/fallback", j2.GatewayWeakest, j2.GatewayPaid, babysitFloorBar)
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
		if j.CLI != "opencode" || j.Model != opencode.OpenLLMsCode || j.GatewayWeakest != babysitStrongBar || j.GatewayPaid != "fallback" {
			t.Fatalf("escalated fallback = %s/%s weakest=%q paid=%q, want opencode/%s weakest=%q paid=fallback",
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
		be.runnerOnline()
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
		if j.CLI != "opencode" || j.Model != opencode.OpenLLMsCode || j.GatewayWeakest != babysitFloorBar || j.GatewayPaid != "fallback" {
			t.Fatalf("job = %s/%s weakest=%q paid=%q, want opencode/%s weakest=%q paid=fallback",
				j.CLI, j.Model, j.GatewayWeakest, j.GatewayPaid, opencode.OpenLLMsCode, babysitFloorBar)
		}
	})
}

func TestAuditCheckRoutesThroughOpenLLMsCapabilityBarWithFallback(t *testing.T) {
	t.Run("gateway/audit first, then opencode/openllms/review-verify, then claude/haiku", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		opBox := registerOpencodeOpenLLMsRunner(t, e.s, e.admin, "openllms-check-box")

		r1 := e.review("Merge loses an update")
		e.mark(r1, "rejected")
		if res, err := e.ship(e.task.Key, ShipAuto); err != nil || !strings.Contains(res.Held, "checking your marks") {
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
		if j1.CLI != GatewayCLI || j1.Model != gatewayAuditModel || j1.GatewayWeakest != reviewFloorBar || !j1.GatewayNoFeedback {
			t.Fatalf("slot 0 job = %+v, want gateway/audit weakest=%q noFeedback=true", j1, reviewFloorBar)
		}

		// Fail gateway/audit -> advances to slot 1: opencode/openllms/review-verify with reviewFloorBar.
		e.finishAudit(w1.Job, "failed")
		e.s.Wait()
		w2 := e.poll(e.admin, opBox, RunnerPoll{})
		if w2.Job == nil {
			t.Fatal("expected opencode/openllms/review-verify fallback check job")
		}
		j2 := agentJobOf(t, w2.Job)
		if j2.CLI != "opencode" || j2.Model != opencode.OpenLLMsVerify || j2.GatewayWeakest != reviewFloorBar || j2.GatewayPaid != "fallback" {
			t.Fatalf("slot 1 job = %+v, want opencode/%s weakest=%q paid=fallback", j2, opencode.OpenLLMsVerify, reviewFloorBar)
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
		chain := e.s.checkAuditChain(e.ctx, e.admin.User.ID)
		if len(chain) != 2 || chain[0].CLI != GatewayCLI || chain[1].CLI != "opencode" || chain[1].Model != opencode.OpenLLMsVerify {
			t.Fatalf("checkAuditChain at 100%% Claude quota = %+v, want [gateway/audit, opencode/%s]", chain, opencode.OpenLLMsVerify)
		}
	})

	t.Run("without gateway or opencode falls back cleanly to claude/haiku", func(t *testing.T) {
		be := newBabysitEnv(t)
		chain := be.s.checkAuditChain(be.ctx, be.admin.User.ID)
		if len(chain) != 1 || chain[0].CLI != "claude" || chain[0].Model != "haiku" {
			t.Fatalf("checkAuditChain without OpenLLMs = %+v, want [claude/haiku]", chain)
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
