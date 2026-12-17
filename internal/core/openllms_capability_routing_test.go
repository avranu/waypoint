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
	be.runnerOnline()
	registerOpencodeOpenLLMsRunner(t, be.s, be.admin, "openllms-box")

	base := auditHelpersFor(AuditInput{purpose: AuditReview, helpers: &AuditHelpers{Verify: true, Panel: []PanelCheck{{Name: "goals", Ask: "check goals"}}}}, "PR")
	if base.CLI != "claude" || base.Model != "haiku" || base.FallbackCLI != "opencode" || base.FallbackModel != opencode.OpenLLMsVerify || base.Weakest != reviewFloorBar || base.JudgeWeakest != elevatedAuditBar {
		t.Fatalf("auditHelpersFor = %+v", base)
	}

	// Healthy Claude quota keeps primary claude/haiku with OpenLLMs failover metadata.
	healthy := be.s.resolveAuditHelpers(be.ctx, be.admin.User.ID, base)
	if healthy.CLI != "claude" || healthy.Model != "haiku" || healthy.FallbackCLI != "opencode" {
		t.Fatalf("healthy resolveAuditHelpers = %+v, want primary claude with opencode fallback", healthy)
	}

	// At 100% Claude quota, server proactively resolves helpers directly to opencode + OpenLLMs.
	week := be.clockNow().Add(48 * time.Hour)
	if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, session) VALUES (?, ?, 'seven_day', 100, ?, 's')`,
		be.admin.User.ID, be.clockNow().UnixMilli(), week.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	exhausted := be.s.resolveAuditHelpers(be.ctx, be.admin.User.ID, base)
	if exhausted.CLI != "opencode" || exhausted.Model != opencode.OpenLLMsVerify || exhausted.Weakest != reviewFloorBar || exhausted.JudgeWeakest != elevatedAuditBar || exhausted.FallbackCLI != "" {
		t.Fatalf("exhausted resolveAuditHelpers = %+v, want opencode/%s with capability bars", exhausted, opencode.OpenLLMsVerify)
	}
	if base.CLI != "claude" {
		t.Fatalf("resolveAuditHelpers mutated input helpers: %+v", base)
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
