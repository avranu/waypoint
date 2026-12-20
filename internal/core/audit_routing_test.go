package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// seedCursorQuotaSample records a live QuotaPoolCursor monthly sample for actor.
func seedCursorQuotaSample(t *testing.T, s *Service, actor *Actor, periodEnd time.Time, pct float64) {
	t.Helper()
	if err := s.RecordQuota(context.Background(), actor, UsageQuotaInput{
		Machine: "testbox",
		Pool:    QuotaPoolCursor,
		Session: "cursor-live",
		Monthly: &QuotaWindow{Percent: pct, ResetsAt: periodEnd.UnixMilli()},
	}); err != nil {
		t.Fatal(err)
	}
}

// TestWarmAuditLeasePersistenceAndAffinity verifies WP-2573 / WP-ADR178:
//   - 1st-pass PR audits populate WarmKey ("pr:<prID>") with empty ResumeSession.
//   - settleAuditMode persists warm_session and warm_until on AuditDone (and not on failed/invalid).
//   - Repeat follow-up pass while cache is warm and Cursor pace is on-pace/unknown prioritizes
//     the warm model and passes WarmKey + ResumeSession on its AgentJob.
//   - Warm lease on equivalent Cursor competence (grok-4.7-high vs default grok-4.7-medium)
//     promotes the warm model without cascading high -> medium.
func TestWarmAuditLeasePersistenceAndAffinity(t *testing.T) {
	t.Run("persists warm_session/warm_until and resumes warm on repeat PR pass", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		cursorBox := be.runner(be.admin, "cursorbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}}
			r.Features = []string{FeatureConfine, FeatureAudit}
		})
		gwBox := be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit}
		})
		be.auditOn()

		// Seed an on-pace Cursor quota reading (25% used at 25% of month).
		now := be.clockNow()
		periodEnd := now.Add(22 * 24 * time.Hour)
		seedCursorQuotaSample(t, be.s, be.admin, periodEnd, 25.0)

		pr := be.openMine()
		be.s.Wait()
		audits := be.audits()
		if len(audits) == 0 {
			t.Fatal("expected first-head PR audit")
		}
		// Find the primary (cursor) audit on head 1.
		var firstID int64
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT id FROM code_audits WHERE pr_id = ? AND request_key = ?`,
			pr.ID, fmt.Sprintf(prAuditKey, pr.ID, strings.ToLower(pr.HeadSHA))).Scan(&firstID); err != nil {
			t.Fatal(err)
		}
		in1 := be.auditJob(firstID)
		wantWarmKey := fmt.Sprintf("pr:%d", pr.ID)
		if in1.CLI != "cursor" || in1.WarmKey != wantWarmKey || in1.ResumeSession != "" {
			t.Fatalf("first-pass job = cli:%q warm_key:%q resume_session:%q, want cursor / %q / empty",
				in1.CLI, in1.WarmKey, in1.ResumeSession, wantWarmKey)
		}

		// Finish 1st audit with a valid warm lease (expires in 20 minutes).
		warmUntil := be.clockNow().Add(20 * time.Minute).UnixMilli()
		be.finishAuditWith(cursorBox, map[string]any{
			"base":         pr.HeadSHA,
			"warm_session": "cursor-chat-abc123",
			"warm_until":   warmUntil,
			"warm_reused":  false,
		})
		// Also finish the paired :2 gateway audit if one was queued so head 1 settles cleanly.
		if w := be.env.poll(be.admin, gwBox, RunnerPoll{}); w.Job != nil {
			raw, _ := json.Marshal(auditResult("Paired done."))
			if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, w.Job.ID, RunnerFinish{State: "done", Result: raw}); err != nil {
				t.Fatal(err)
			}
			be.s.Wait()
		}

		gotFirst, err := be.s.GetAudit(be.ctx, be.admin, firstID)
		if err != nil {
			t.Fatal(err)
		}
		if gotFirst.WarmSession != "cursor-chat-abc123" || gotFirst.WarmUntil != warmUntil {
			t.Fatalf("persisted warm lease = (%q, %d), want (%q, %d)",
				gotFirst.WarmSession, gotFirst.WarmUntil, "cursor-chat-abc123", warmUntil)
		}

		// Push a new head 5 minutes later (cache still warm, 15m left); keep runners online.
		be.setClock(be.clockNow().Add(5 * time.Minute))
		be.runnerSeen(cursorBox, true)
		be.runnerSeen(gwBox, true)
		be.pushMine("8888888bbbb")
		be.ready(be.pr(7))
		be.s.Wait()

		secondID := be.auditID()
		if secondID == firstID {
			t.Fatal("expected follow-up audit on second head")
		}
		gotSecond, err := be.s.GetAudit(be.ctx, be.admin, secondID)
		if err != nil {
			t.Fatal(err)
		}
		if len(gotSecond.Models) < 2 || gotSecond.Models[0] != "cursor/grok-4.7-medium" || gotSecond.Models[1] != "gateway/audit" {
			t.Fatalf("warm follow-up models = %v, want [cursor/grok-4.7-medium gateway/audit]", gotSecond.Models)
		}
		in2 := be.auditJob(secondID)
		if in2.CLI != "cursor" || in2.WarmKey != wantWarmKey || in2.ResumeSession != "cursor-chat-abc123" {
			t.Fatalf("warm follow-up job = cli:%q warm_key:%q resume_session:%q, want cursor / %q / cursor-chat-abc123",
				in2.CLI, in2.WarmKey, in2.ResumeSession, wantWarmKey)
		}
	})

	t.Run("warm grok-4.7-high lease promotes high without cascading to medium", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}}
			r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
		})
		pr := be.openMine()
		be.auditOn()
		nowMS := be.clockNow().UnixMilli()
		warmUntil := be.clockNow().Add(15 * time.Minute).UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number,
				status, model, instructions, request_key, owner_id, purpose, created_at, finished_at, warm_session, warm_until)
			VALUES (?, ?, ?, 'pr', ?, 'main', ?, ?, ?, 'done', 'cursor/grok-4.7-high', ?, ?, ?, '', ?, ?, 'sess-high-99', ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.HeadSHA, pr.HeadSHA, pr.ID, pr.Number,
			DefaultAuditInstructions, fmt.Sprintf(prAuditKey, pr.ID, strings.ToLower(pr.HeadSHA)),
			be.admin.User.ID, nowMS, nowMS, warmUntil); err != nil {
			t.Fatal(err)
		}

		be.pushMine("9999999cccc")
		be.ready(be.pr(7))
		be.s.Wait()
		nextID := be.auditID()
		got, err := be.s.GetAudit(be.ctx, be.admin, nextID)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got.Models, []string{"cursor/grok-4.7-high", "gateway/audit"}) {
			t.Fatalf("models = %v, want [cursor/grok-4.7-high gateway/audit] (no high->medium cascade)", got.Models)
		}
		in := be.auditJob(nextID)
		if in.CLI != "cursor" || in.Model != "grok-4.7-high" || in.ResumeSession != "sess-high-99" {
			t.Fatalf("job = cli:%q model:%q resume:%q", in.CLI, in.Model, in.ResumeSession)
		}
	})

	t.Run("invalid warm_session or failed audit does not persist warm lease", func(t *testing.T) {
		ae := newAgentEnv(t)
		box := ae.runner(ae.admin, "cbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}}
			r.Features = []string{FeatureConfine, FeatureAudit}
		})
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Target: "branch", Ref: "feat", Base: "main", Models: []string{"cursor/grok-4.7-medium"}})
		if err != nil {
			t.Fatal(err)
		}
		claim := ae.takeOn(box)
		in := agentJobOf(t, claim)
		wantKey := fmt.Sprintf("branch:%d:feat", ae.p.ID)
		if in.WarmKey != wantKey {
			t.Fatalf("branch warm_key = %q, want %q", in.WarmKey, wantKey)
		}
		// Option-like warm_session must be rejected by readWarmLease.
		res := auditResult("Done.")
		res["warm_session"] = "--evil-flag"
		res["warm_until"] = ae.clockNow().Add(10 * time.Minute).UnixMilli()
		ae.finish(claim.ID, "done", res, "")
		got := ae.audit(a.ID)
		if got.WarmSession != "" || got.WarmUntil != 0 {
			t.Fatalf("invalid warm_session persisted: (%q, %d)", got.WarmSession, got.WarmUntil)
		}
	})
}

// TestAuditRoutingColdCacheCrossFamilyRotation verifies WP-2573 / WP-ADR178:
//   - When prior audit's warm cache is expired/cold, repeat passes demote priorFamilies
//     behind fresh competent models (e.g. gateway/audit ahead of cursor/grok-4.7-medium).
//   - Untargeted gateway/audit excludes priorFamilies (below trustedAuditBar) and
//     forwards GatewayPriorFamilies + GatewayWarmKey + GatewayPurpose.
//   - Falls back cleanly when no other family exists (cursor-only chain never empties).
//   - Does not exclude all known families on gateway/audit, and does not add prior-family
//     hard excludes at trustedAuditBar.
func TestAuditRoutingColdCacheCrossFamilyRotation(t *testing.T) {
	t.Run("expired warm cache rotates repeat PR audit to gateway/audit and excludes prior family", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}}
			r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
		})
		pr := be.openMine()
		be.auditOn()

		nowMS := be.clockNow().UnixMilli()
		expiredUntil := be.clockNow().Add(-5 * time.Minute).UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number,
				status, model, instructions, request_key, owner_id, purpose, created_at, finished_at, warm_session, warm_until)
			VALUES (?, ?, ?, 'pr', ?, 'main', ?, ?, ?, 'done', 'cursor/grok-4.7-medium', ?, ?, ?, '', ?, ?, 'sess-expired', ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.HeadSHA, pr.HeadSHA, pr.ID, pr.Number,
			DefaultAuditInstructions, fmt.Sprintf(prAuditKey, pr.ID, strings.ToLower(pr.HeadSHA)),
			be.admin.User.ID, nowMS, nowMS, expiredUntil); err != nil {
			t.Fatal(err)
		}

		be.pushMine("8888888bbbb")
		be.ready(be.pr(7))
		be.s.Wait()
		secondID := be.auditID()
		got, err := be.s.GetAudit(be.ctx, be.admin, secondID)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got.Models, []string{"gateway/audit", "cursor/grok-4.7-medium"}) {
			t.Fatalf("cold repeat models = %v, want [gateway/audit cursor/grok-4.7-medium]", got.Models)
		}
		in := be.auditJob(secondID)
		if in.CLI != GatewayCLI || in.Model != gatewayAuditModel {
			t.Fatalf("cold repeat job = %s/%s, want gateway/audit", in.CLI, in.Model)
		}
		if in.GatewayPurpose != "audit" {
			t.Errorf("GatewayPurpose = %q, want audit", in.GatewayPurpose)
		}
		if in.GatewayWarmKey != fmt.Sprintf("pr:%d", pr.ID) {
			t.Errorf("GatewayWarmKey = %q, want pr:%d", in.GatewayWarmKey, pr.ID)
		}
		if !slices.Equal(in.GatewayPriorFamilies, []string{"grok"}) {
			t.Errorf("GatewayPriorFamilies = %v, want [grok]", in.GatewayPriorFamilies)
		}
		if !slices.Contains(in.GatewayExclude, "*grok*") {
			t.Errorf("GatewayExclude = %v, want *grok* included", in.GatewayExclude)
		}
		if in.ResumeSession != "" {
			t.Errorf("gateway job should not have ResumeSession, got %q", in.ResumeSession)
		}
	})

	t.Run("cursor-only chain falls back cleanly when only prior family exists", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.auditBox()
		pr := be.openMine()
		be.auditOn()

		nowMS := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number,
				status, model, instructions, request_key, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'pr', ?, 'main', ?, ?, ?, 'done', 'cursor/grok-4.7-medium', ?, ?, ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.HeadSHA, pr.HeadSHA, pr.ID, pr.Number,
			DefaultAuditInstructions, fmt.Sprintf(prAuditKey, pr.ID, strings.ToLower(pr.HeadSHA)),
			be.admin.User.ID, nowMS, nowMS); err != nil {
			t.Fatal(err)
		}

		be.pushMine("8888888bbbb")
		be.ready(be.pr(7))
		be.s.Wait()
		secondID := be.auditID()
		got, err := be.s.GetAudit(be.ctx, be.admin, secondID)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got.Models, []string{"cursor/grok-4.7-medium"}) {
			t.Fatalf("cursor-only cold fallback models = %v, want [cursor/grok-4.7-medium]", got.Models)
		}
		in := be.auditJob(secondID)
		if in.CLI != "cursor" || in.WarmKey != fmt.Sprintf("pr:%d", pr.ID) || in.ResumeSession != "" {
			t.Fatalf("cursor-only cold job = cli:%q warm:%q resume:%q", in.CLI, in.WarmKey, in.ResumeSession)
		}
	})

	t.Run("never excludes all known families and respects trustedAuditBar on gateway", func(t *testing.T) {
		allFams := make([]string, 0, len(gatewayFamilies))
		for _, f := range gatewayFamilies {
			allFams = append(allFams, f.name)
		}
		base := []string{"*claude*"}
		if got := mergeGatewayExcludeKeepingKnownFamily(base, allFams); !slices.Equal(got, base) {
			t.Fatalf("merging all known families returned %v, want original %v", got, base)
		}
		if got := mergeGatewayExcludeKeepingKnownFamily(base, []string{"grok"}); !slices.Equal(got, []string{"*claude*", "*grok*"}) {
			t.Fatalf("merging single family returned %v, want [*claude* *grok*]", got)
		}

		// At trustedAuditBar, GatewayExclude must not add priorFamilies, though GatewayPriorFamilies is still sent.
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit}
		})
		pr := be.openMine()
		nowMS := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number,
				status, model, instructions, request_key, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'pr', ?, 'main', ?, ?, ?, 'done', 'cursor/grok-4.7-medium', ?, 'prev-1', ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.HeadSHA, pr.HeadSHA, pr.ID, pr.Number,
			DefaultAuditInstructions, be.admin.User.ID, nowMS, nowMS); err != nil {
			t.Fatal(err)
		}
		a, err := be.s.RequestAudit(be.ctx, SystemActor(), AuditInput{
			PRID:    pr.ID,
			Via:     "system",
			owner:   be.admin.User.ID,
			Models:  []string{"gateway/audit"},
			weakest: trustedAuditBar,
		})
		if err != nil {
			t.Fatal(err)
		}
		in := be.auditJob(a.ID)
		if !slices.Equal(in.GatewayPriorFamilies, []string{"grok"}) {
			t.Fatalf("GatewayPriorFamilies at trustedAuditBar = %v, want [grok]", in.GatewayPriorFamilies)
		}
		if slices.Contains(in.GatewayExclude, "*grok*") {
			t.Fatalf("trustedAuditBar must not hard-exclude priorFamilies: %v", in.GatewayExclude)
		}
	})
}

// TestAuditRoutingPoolPaceThrottling verifies WP-2573 / WP-ADR178 CursorQuotaPace integration:
//   - PoolPaceAhead demotes Cursor on routine and follow-up passes (and suppresses warm Cursor resume),
//     while preserving Cursor for high-stakes (trustedAuditBar) first passes.
//   - PoolPaceExhausted demotes Cursor even on high-stakes first passes.
//   - PoolPaceEndOfPeriodSurplus keeps Cursor prioritized even on cold follow-up passes.
//   - Explicit user --model and explicit admin st.Models custom chains are never overridden.
func TestAuditRoutingPoolPaceThrottling(t *testing.T) {
	setup := func(t *testing.T) (*bsEnv, *PullRequest) {
		t.Helper()
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
		})
		pr := be.openMine()
		return be, pr
	}

	t.Run("PoolPaceAhead demotes routine/follow-up Cursor, keeps high-stakes first pass, ignores explicit chains", func(t *testing.T) {
		be, pr := setup(t)
		now := be.clockNow()
		// 20% into a 30-day period (6 days elapsed, 24 days remaining), 60% used -> PoolPaceAhead!
		periodEnd := now.Add(24 * 24 * time.Hour)
		seedCursorQuotaSample(t, be.s, be.admin, periodEnd, 60.0)
		pace := be.s.CursorQuotaPace(be.ctx, be.admin.User.ID, now)
		if pace.Kind != PoolPaceAhead {
			t.Fatalf("setup pace = %s (%s), want ahead", pace.Kind, pace.Reason)
		}

		// Routine PR audit: Cursor demoted behind gateway/audit.
		routine, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(routine.Models, []string{"gateway/audit", "cursor/grok-4.7-medium"}) {
			t.Fatalf("routine under PoolPaceAhead = %v, want [gateway/audit cursor/grok-4.7-medium]", routine.Models)
		}

		// High-stakes (trustedAuditBar) first pass: Cursor stays prioritized!
		highStakes, err := be.s.RequestAudit(be.ctx, SystemActor(), AuditInput{
			PRID:    pr.ID,
			Via:     "system",
			owner:   be.admin.User.ID,
			weakest: trustedAuditBar,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(highStakes.Models, []string{"cursor/grok-4.7-medium", "gateway/audit"}) {
			t.Fatalf("high-stakes 1st pass under PoolPaceAhead = %v, want [cursor/grok-4.7-medium gateway/audit]", highStakes.Models)
		}

		// Warm Cursor lease on follow-up pass under PoolPaceAhead must NOT warm-resume Cursor!
		nowMS := now.UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number,
				status, model, instructions, request_key, owner_id, purpose, created_at, finished_at, warm_session, warm_until)
			VALUES (?, ?, ?, 'pr', ?, 'main', ?, ?, ?, 'done', 'cursor/grok-4.7-medium', ?, 'prev-warm', ?, '', ?, ?, 'sess-ahead', ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.HeadSHA, pr.HeadSHA, pr.ID, pr.Number,
			DefaultAuditInstructions, be.admin.User.ID, nowMS, nowMS, now.Add(20*time.Minute).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		followUp, err := be.s.RequestAudit(be.ctx, SystemActor(), AuditInput{
			PRID:  pr.ID,
			Via:   "system",
			owner: be.admin.User.ID,
			over:  pr.HeadSHA,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(followUp.Models, []string{"gateway/audit", "cursor/grok-4.7-medium"}) {
			t.Fatalf("warm follow-up under PoolPaceAhead = %v, want [gateway/audit cursor/grok-4.7-medium]", followUp.Models)
		}

		// Explicit user --model is never overridden.
		explicitUser, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{
			PRID:   pr.ID,
			Models: []string{"cursor/grok-4.7-high", "gateway/audit"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(explicitUser.Models, []string{"cursor/grok-4.7-high", "gateway/audit"}) {
			t.Fatalf("explicit user chain overridden under PoolPaceAhead: %v", explicitUser.Models)
		}

		// Explicit admin custom chain (st.Models) is never overridden.
		custom := []string{"cursor/grok-4.7-medium", "gateway/audit"}
		if _, err := be.s.SetAuditModelSettings(be.ctx, be.admin, AuditModelSettingsInput{Models: &custom}); err != nil {
			t.Fatal(err)
		}
		adminCustom, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(adminCustom.Models, custom) {
			t.Fatalf("explicit admin custom chain overridden under PoolPaceAhead: %v, want %v", adminCustom.Models, custom)
		}
	})

	t.Run("PoolPaceExhausted demotes Cursor even on high-stakes first pass", func(t *testing.T) {
		be, pr := setup(t)
		now := be.clockNow()
		seedCursorQuotaSample(t, be.s, be.admin, now.Add(10*24*time.Hour), 100.0)
		pace := be.s.CursorQuotaPace(be.ctx, be.admin.User.ID, now)
		if pace.Kind != PoolPaceExhausted {
			t.Fatalf("setup pace = %s, want exhausted", pace.Kind)
		}
		a, err := be.s.RequestAudit(be.ctx, SystemActor(), AuditInput{
			PRID:    pr.ID,
			Via:     "system",
			owner:   be.admin.User.ID,
			weakest: trustedAuditBar,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(a.Models, []string{"gateway/audit", "cursor/grok-4.7-medium"}) {
			t.Fatalf("high-stakes under PoolPaceExhausted = %v, want [gateway/audit cursor/grok-4.7-medium]", a.Models)
		}
	})

	t.Run("PoolPaceEndOfPeriodSurplus keeps Cursor prioritized on follow-up passes", func(t *testing.T) {
		be, pr := setup(t)
		now := be.clockNow()
		// 24h remaining in 30-day billing period, 50% used -> PoolPaceEndOfPeriodSurplus!
		seedCursorQuotaSample(t, be.s, be.admin, now.Add(24*time.Hour), 50.0)
		pace := be.s.CursorQuotaPace(be.ctx, be.admin.User.ID, now)
		if pace.Kind != PoolPaceEndOfPeriodSurplus {
			t.Fatalf("setup pace = %s (%s), want end_of_period_surplus", pace.Kind, pace.Reason)
		}
		// Seed a prior cold Cursor audit on this PR.
		nowMS := now.UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number,
				status, model, instructions, request_key, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'pr', ?, 'main', ?, ?, ?, 'done', 'cursor/grok-4.7-medium', ?, 'prev-cold', ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.HeadSHA, pr.HeadSHA, pr.ID, pr.Number,
			DefaultAuditInstructions, be.admin.User.ID, nowMS, nowMS); err != nil {
			t.Fatal(err)
		}
		// Follow-up pass during end-of-period surplus keeps Cursor prioritized!
		followUp, err := be.s.RequestAudit(be.ctx, SystemActor(), AuditInput{
			PRID:  pr.ID,
			Via:   "system",
			owner: be.admin.User.ID,
			over:  pr.HeadSHA,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(followUp.Models, []string{"cursor/grok-4.7-medium", "gateway/audit"}) {
			t.Fatalf("follow-up under PoolPaceEndOfPeriodSurplus = %v, want [cursor/grok-4.7-medium gateway/audit]", followUp.Models)
		}
	})
}

// TestAdaptiveCursorEffortSelection verifies WP-2573 / WP-ADR178 adaptive effort
// scoring: defaults to cursorAuditChain[0] (grok-4.7-medium) below min samples,
// dynamically promotes grok-4.7-high when observed yield-per-weighted-token beats
// medium, switches back to medium when metrics shift, and never cascades
// high -> medium on a single audit.
func TestAdaptiveCursorEffortSelection(t *testing.T) {
	ae := newAgentEnv(t)
	taskGateway(t, ae.s)
	ae.runner(ae.admin, "allbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}}
		r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
	})

	now := ae.clockNow()
	seedAudit := func(model string, at time.Time, inputTok, outputTok int, states ...string) {
		t.Helper()
		tokens := fmt.Sprintf(`{"input":%d,"output":%d}`, inputTok, outputTok)
		res, err := ae.s.db.W.ExecContext(ae.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, status, model, tokens, owner_id, created_at, finished_at)
			VALUES (?, ?, 'me/app', 'repo', 'main', 'done', ?, ?, ?, ?, ?)`,
			ae.p.ID, ae.f.ID, model, tokens, ae.admin.User.ID, at.UnixMilli(), at.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		aid, _ := res.LastInsertId()
		for i, st := range states {
			if _, err := ae.s.db.W.ExecContext(ae.ctx, `INSERT INTO code_audit_findings(
					audit_id, ordinal, title, severity, problem, state)
				VALUES (?, ?, 'Finding', 'high', 'Problem', ?)`,
				aid, i+1, st); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Below minimum sample size (0 audits): defaults to cursor/grok-4.7-medium.
	if got := ae.s.selectAdaptiveCursorModel(ae.ctx, ae.admin.User.ID, now); got != (AgentModel{CLI: "cursor", Model: "grok-4.7-medium"}) {
		t.Fatalf("empty history = %+v, want cursor/grok-4.7-medium", got)
	}

	// Seed 4 medium + 5 high (medium below min sample size 5): still defaults to medium.
	for i := range 4 {
		seedAudit("cursor/grok-4.7-medium", now.Add(-time.Duration(i+1)*time.Hour), 100000, 10000, "rejected")
	}
	for i := range 5 {
		seedAudit("cursor/grok-4.7-high", now.Add(-time.Duration(i+1)*time.Hour), 100000, 10000, "fixed", "confirmed")
	}
	if got := ae.s.selectAdaptiveCursorModel(ae.ctx, ae.admin.User.ID, now); got != (AgentModel{CLI: "cursor", Model: "grok-4.7-medium"}) {
		t.Fatalf("below min sample for medium = %+v, want cursor/grok-4.7-medium", got)
	}

	// Old (>30d) audit should not satisfy the 5th sample for medium.
	seedAudit("cursor/grok-4.7-medium", now.Add(-35*24*time.Hour), 100000, 10000, "rejected")
	if got := ae.s.selectAdaptiveCursorModel(ae.ctx, ae.admin.User.ID, now); got != (AgentModel{CLI: "cursor", Model: "grok-4.7-medium"}) {
		t.Fatalf("stale >30d sample counted: %+v", got)
	}

	// Add 5th recent medium audit (0 effective findings over 5*150k = 750k weighted tokens)
	// vs high (10 effective findings over 5*150k = 750k weighted tokens) -> promotes high!
	seedAudit("cursor/grok-4.7-medium", now.Add(-30*time.Minute), 100000, 10000, "rejected")
	if got := ae.s.selectAdaptiveCursorModel(ae.ctx, ae.admin.User.ID, now); got != (AgentModel{CLI: "cursor", Model: "grok-4.7-high"}) {
		t.Fatalf("high beats medium = %+v, want cursor/grok-4.7-high", got)
	}

	// Newly requested default audit picks ONE Cursor effort entry (high) + gateway/audit,
	// never cascading high -> medium.
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(a.Models, []string{"cursor/grok-4.7-high", "gateway/audit"}) {
		t.Fatalf("adaptive audit models = %v, want [cursor/grok-4.7-high gateway/audit]", a.Models)
	}
	if !ae.s.isDefaultAuditModels(ae.ctx, a.Models) {
		t.Fatalf("isDefaultAuditModels(%v) = false, want true", a.Models)
	}

	// Now shift observed yield so medium beats high (cheap medium audits finding many real bugs).
	for i := range 5 {
		seedAudit("cursor/grok-4.7-medium", now.Add(-time.Duration(i+1)*time.Minute), 20000, 2000, "fixed", "fixed", "confirmed", "fixed")
	}
	if got := ae.s.selectAdaptiveCursorModel(ae.ctx, ae.admin.User.ID, now); got != (AgentModel{CLI: "cursor", Model: "grok-4.7-medium"}) {
		t.Fatalf("shifted metrics favoring medium = %+v, want cursor/grok-4.7-medium", got)
	}
}

// TestGatewayRoutingHintsContract verifies WP-2573 / WP-ADR178 OpenLLMs routing
// hints validation, forwarding through StartGatewayTask -> httpLLM.CreateTask,
// and backward compatibility when unset.
func TestGatewayRoutingHintsContract(t *testing.T) {
	t.Run("checkRunnerInput validates, normalizes, and strips gateway routing hints", func(t *testing.T) {
		check := func(kind string, in AgentJob) (AgentJob, error) {
			in.Prompt, in.Repo, in.Base = "Audit it.", "https://git.example.com/me/app.git", "main"
			raw, _ := json.Marshal(in)
			_, _, out, err := checkRunnerInput(kind, raw)
			var got AgentJob
			if err == nil {
				_ = json.Unmarshal(out, &got)
			}
			return got, err
		}
		got, err := check(JobAudit, AgentJob{
			CLI:                  GatewayCLI,
			Model:                gatewayAuditModel,
			GatewayPurpose:       "Footprint",
			GatewayPriorFamilies: []string{"Grok", "claude", "grok"},
			GatewayWarmKey:       "pr:42",
		})
		if err != nil {
			t.Fatalf("valid gateway hints rejected: %v", err)
		}
		if got.GatewayPurpose != "footprint" || !slices.Equal(got.GatewayPriorFamilies, []string{"grok", "claude"}) || got.GatewayWarmKey != "pr:42" {
			t.Fatalf("normalized hints = purpose:%q prior:%v warm:%q", got.GatewayPurpose, got.GatewayPriorFamilies, got.GatewayWarmKey)
		}

		for name, bad := range map[string]AgentJob{
			"bad purpose":  {CLI: GatewayCLI, Model: "audit", GatewayPurpose: "bad purpose!"},
			"bad family":   {CLI: GatewayCLI, Model: "audit", GatewayPriorFamilies: []string{"unknown_fam"}},
			"bad warm key": {CLI: GatewayCLI, Model: "audit", GatewayWarmKey: "--option"},
		} {
			if _, err := check(JobAudit, bad); !IsInvalid(err) {
				t.Errorf("%s: err = %v, want invalid", name, err)
			}
		}

		// Stripped on non-gateway audit and non-audit jobs.
		nonGW, err := check(JobAudit, AgentJob{
			CLI:                  "cursor",
			Model:                "grok-4.7-medium",
			GatewayPurpose:       "audit",
			GatewayPriorFamilies: []string{"grok"},
			GatewayWarmKey:       "pr:42",
		})
		if err != nil || nonGW.GatewayPurpose != "" || len(nonGW.GatewayPriorFamilies) != 0 || nonGW.GatewayWarmKey != "" {
			t.Fatalf("non-gateway audit did not strip hints: %+v %v", nonGW, err)
		}
	})

	t.Run("httpLLM.CreateTask forwards routing hints under routing.* without colliding with existing keys", func(t *testing.T) {
		var mu sync.Mutex
		var bodies [][]byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			bodies = append(bodies, b)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"task_hints","status":"queued","model":"audit"}`))
		}))
		defer srv.Close()

		c := gatewayClient()
		p := &AIProvider{Kind: "openai", BaseURL: srv.URL + "/v1/", apiKey: "olm_test"}
		archive := []byte("tarball")
		spec := gatewayTaskSpec{
			Model:         "audit",
			Prompt:        "Audit it.",
			Timeout:       600,
			Weakest:       reviewFloorBar,
			Exclude:       []string{"*grok*"},
			Purpose:       "audit",
			PriorFamilies: []string{"grok", "claude"},
			WarmKey:       "pr:77",
		}
		if _, err := c.CreateTask(context.Background(), p, spec, bytes.NewReader(archive), int64(len(archive))); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		raw := bodies[len(bodies)-1]
		mu.Unlock()

		var payload map[string]any
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatal(err)
		}
		if payload["model"] != "audit" || payload["profile"] != "readonly" {
			t.Fatalf("top-level contract broken: %v", payload)
		}
		rt, _ := payload["routing"].(map[string]any)
		if rt["paid"] != "fallback" || rt["weakest"] != reviewFloorBar || rt["purpose"] != "audit" || rt["session_key"] != "pr:77" {
			t.Fatalf("routing object = %v", rt)
		}
		rawFams, _ := rt["prior_families"].([]any)
		if len(rawFams) != 2 || rawFams[0] != "grok" || rawFams[1] != "claude" {
			t.Fatalf("routing.prior_families = %v, want [grok claude]", rt["prior_families"])
		}
	})

	t.Run("StartGatewayTask forwards footprint purpose and PR routing hints end-to-end", func(t *testing.T) {
		ae := newAgentEnv(t)
		gw := taskGateway(t, ae.s)
		box := ae.gatewayBox()

		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
			Project: ae.p.Key,
			purpose: AuditFootprint,
		})
		if err != nil {
			t.Fatal(err)
		}
		claim := ae.takeOn(box)
		v := ae.startTask(claim.ID)
		if v.Status != "queued" {
			t.Fatalf("view = %+v", v)
		}
		_, spec := gw.sent()
		if spec.Model != gatewayFreeModel || spec.Purpose != AuditFootprint || spec.WarmKey != "" {
			t.Fatalf("footprint gateway spec = model:%q purpose:%q warm_key:%q (audit %d)",
				spec.Model, spec.Purpose, spec.WarmKey, a.ID)
		}
	})
}

// TestReviewRoundWarmCacheAffinityAndColdRotation verifies warm-cache affinity
// and cold-cache cross-family rotation across repeat review rounds on the same
// issue ("round:<issueID>").
func TestReviewRoundWarmCacheAffinityAndColdRotation(t *testing.T) {
	be := newBabysitEnv(t)
	taskGateway(t, be.s)
	be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}}
		r.Features = []string{FeatureConfine, FeatureAudit, FeatureGatewayAudit}
	})
	issue, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Round routing test"})
	if err != nil {
		t.Fatal(err)
	}
	now := be.clockNow()
	nowMS := now.UnixMilli()

	// Seed finished round 1 audit on cursor/grok-4.7-medium with an active warm lease.
	res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, created_at, updated_at) VALUES (?, ?, 'review', 'done', ?, ?)`,
		issue.ID, be.p.ID, nowMS, nowMS)
	if err != nil {
		t.Fatal(err)
	}
	round1ID, _ := res.LastInsertId()
	ares, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
			project_id, forge_id, repo, target, ref, base, status, model, instructions, request_key, owner_id, purpose, created_at, finished_at, warm_session, warm_until)
		VALUES (?, ?, 'me/app', 'branch', 'feat', 'main', 'done', 'cursor/grok-4.7-medium', ?, ?, ?, ?, ?, ?, 'round-sess-1', ?)`,
		be.p.ID, be.f.ID, DefaultAuditInstructions, fmt.Sprintf(reviewAuditKey, round1ID), be.admin.User.ID, AuditReview,
		nowMS, nowMS, now.Add(20*time.Minute).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	round1AuditID, _ := ares.LastInsertId()
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE work_log SET audit_id = ? WHERE id = ?`, round1AuditID, round1ID); err != nil {
		t.Fatal(err)
	}

	// Round 2 while warm: warm-cache affinity prioritizes cursor and passes WarmKey="round:<issueID>" + ResumeSession.
	res2, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, created_at, updated_at) VALUES (?, ?, 'review', 'pending', ?, ?)`,
		issue.ID, be.p.ID, nowMS, nowMS)
	if err != nil {
		t.Fatal(err)
	}
	round2ID, _ := res2.LastInsertId()
	a2, err := be.s.RequestAudit(be.ctx, SystemActor(), AuditInput{
		Project:    be.p.Key,
		Repo:       "me/app",
		Target:     "branch",
		Ref:        "feat",
		Base:       "main",
		Via:        "system",
		owner:      be.admin.User.ID,
		purpose:    AuditReview,
		requestKey: fmt.Sprintf(reviewAuditKey, round2ID),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(a2.Models, []string{"cursor/grok-4.7-medium", "gateway/audit"}) {
		t.Fatalf("warm round 2 models = %v, want [cursor/grok-4.7-medium gateway/audit]", a2.Models)
	}
	in2 := be.auditJob(a2.ID)
	wantKey := fmt.Sprintf("round:%d", issue.ID)
	if in2.WarmKey != wantKey || in2.ResumeSession != "round-sess-1" {
		t.Fatalf("warm round 2 job = warm_key:%q resume:%q, want %q / round-sess-1", in2.WarmKey, in2.ResumeSession, wantKey)
	}

	// Expire warm lease -> Round 3 rotates cold to gateway/audit with GatewayPriorFamilies=["grok"] and GatewayWarmKey="round:<issueID>".
	be.setClock(now.Add(25 * time.Minute))
	res3, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, created_at, updated_at) VALUES (?, ?, 'review', 'pending', ?, ?)`,
		issue.ID, be.p.ID, be.clockNow().UnixMilli(), be.clockNow().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	round3ID, _ := res3.LastInsertId()
	a3, err := be.s.RequestAudit(be.ctx, SystemActor(), AuditInput{
		Project:    be.p.Key,
		Repo:       "me/app",
		Target:     "branch",
		Ref:        "feat",
		Base:       "main",
		Via:        "system",
		owner:      be.admin.User.ID,
		purpose:    AuditReview,
		requestKey: fmt.Sprintf(reviewAuditKey, round3ID),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(a3.Models, []string{"gateway/audit", "cursor/grok-4.7-medium"}) {
		t.Fatalf("cold round 3 models = %v, want [gateway/audit cursor/grok-4.7-medium]", a3.Models)
	}
	in3 := be.auditJob(a3.ID)
	if in3.CLI != GatewayCLI || in3.GatewayPurpose != AuditReview || in3.GatewayWarmKey != wantKey || !slices.Equal(in3.GatewayPriorFamilies, []string{"grok"}) || !slices.Contains(in3.GatewayExclude, "*grok*") {
		t.Fatalf("cold round 3 job = cli:%q purpose:%q warm:%q prior:%v excl:%v",
			in3.CLI, in3.GatewayPurpose, in3.GatewayWarmKey, in3.GatewayPriorFamilies, in3.GatewayExclude)
	}
}

// TestRoutedDemotedCursorLocalFallback verifies the narrow local-fallback
// contract when routeAuditChain reorders a default chain from
// [cursor/grok-4.7-medium, gateway/audit] to [gateway/audit, cursor/grok-4.7-medium]
// (WP-2573):
//  1. Non-spent demoted Cursor is tried first after gateway fails, and local
//     claude/sonnet fallback runs only after Cursor also fails.
//  2. Gateway no_model_at_bar in a review round (where noBar is false) does
//     NOT silently fall back to local claude/sonnet when trailing Cursor is skipped.
//  3. Gateway unreadable answers (non-gatewayFault) do NOT fall back to local
//     claude/sonnet when trailing Cursor is skipped.
//  4. Chains ending in a non-Cursor CLI after gateway (e.g. non-spent claude or
//     codex) are NOT matched by demotedCursorAfterFailedGW.
func TestRoutedDemotedCursorLocalFallback(t *testing.T) {
	t.Run("non-spent demoted cursor runs before local fallback and falls back if cursor also fails", func(t *testing.T) {
		ae := newAgentEnv(t)
		taskGateway(t, ae.s)
		gw := ae.gatewayBox()

		// Seed a finished cold branch audit on cursor/grok so the next audit
		// rotates cold to [gateway/audit, cursor/grok-4.7-medium] while Cursor
		// is NOT spent.
		nowMS := ae.clockNow().UnixMilli()
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, base, status, model, instructions, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, 'me/app', 'branch', 'feat', 'main', 'done', 'cursor/grok-4.7-medium', ?, ?, '', ?, ?)`,
			ae.p.ID, ae.f.ID, DefaultAuditInstructions, ae.admin.User.ID, nowMS-1000, nowMS-1000); err != nil {
			t.Fatal(err)
		}

		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Target: "branch", Ref: "feat", Base: "main"})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(a.Models, []string{"gateway/audit", "cursor/grok-4.7-medium"}) {
			t.Fatalf("routed models = %v, want [gateway/audit cursor/grok-4.7-medium]", a.Models)
		}

		// Slot 0: gateway/audit fails with a gateway fault.
		gwJob := ae.takeOn(gw)
		if job := agentJobOf(t, gwJob); job.CLI != GatewayCLI {
			t.Fatalf("slot 0 job = %+v, want gateway", job)
		}
		ae.finish(gwJob.ID, "failed", map[string]any{"gateway_error": "model"}, "gateway model crashed")

		// Slot 1: non-spent demoted Cursor MUST be tried before any local fallback.
		curJob := ae.takeOn(ae.box)
		if job := agentJobOf(t, curJob); job.CLI != "cursor" || job.Model != "grok-4.7-medium" {
			t.Fatalf("slot 1 job = %+v, want cursor/grok-4.7-medium before local fallback", job)
		}
		ae.finish(curJob.ID, "failed", map[string]any{}, "ActionRequiredError: You're out of usage.")

		// Now that both gateway and demoted Cursor failed, local claude/sonnet fallback runs.
		fbJob := ae.takeOn(ae.box)
		if job := agentJobOf(t, fbJob); job.CLI != "claude" || job.Model != "sonnet" {
			t.Fatalf("slot 2 fallback job = %+v, want claude/sonnet", job)
		}
		ae.finish(fbJob.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
		if got := ae.audit(a.ID); got.Status != AuditDone || got.Model != "claude/sonnet" {
			t.Fatalf("audit = %s model=%q attempts=%+v, want done claude/sonnet", got.Status, got.Model, got.Attempts)
		}
	})

	t.Run("review round no_model_at_bar does not fall back to local claude/sonnet", func(t *testing.T) {
		ae := newAgentEnv(t)
		taskGateway(t, ae.s)
		gw := ae.gatewayBox()

		// Spend cursor so routeAuditChain produces [gateway/audit, cursor/grok-4.7-medium].
		ae.s.auditSpent.note(ae.clockNow(), ae.admin.User.ID, "cursor", "grok-4.7-medium")

		issue, err := ae.s.CreateIssue(ae.ctx, ae.admin, IssueInput{Project: ae.p.Key, Title: "Review round no_model_at_bar"})
		if err != nil {
			t.Fatal(err)
		}
		nowMS := ae.clockNow().UnixMilli()
		res, err := ae.s.db.W.ExecContext(ae.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, created_at, updated_at) VALUES (?, ?, 'review', 'pending', ?, ?)`,
			issue.ID, ae.p.ID, nowMS, nowMS)
		if err != nil {
			t.Fatal(err)
		}
		roundID, _ := res.LastInsertId()

		a, err := ae.s.RequestAudit(ae.ctx, SystemActor(), AuditInput{
			Project:    ae.p.Key,
			Repo:       "me/app",
			Target:     "branch",
			Ref:        "feat",
			Base:       "main",
			Via:        "system",
			owner:      ae.admin.User.ID,
			purpose:    AuditReview,
			requestKey: fmt.Sprintf(reviewAuditKey, roundID),
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(a.Models, []string{"gateway/audit", "cursor/grok-4.7-medium"}) {
			t.Fatalf("routed review models = %v, want [gateway/audit cursor/grok-4.7-medium]", a.Models)
		}
		gwJob := ae.takeOn(gw)
		ae.finish(gwJob.ID, "failed", map[string]any{"gateway_error": gatewayNoModelAtBar}, "HTTP 503: no model at the quality bar")
		ae.work()
		if w := ae.rpoll(ae.admin, ae.box); w.Job != nil {
			t.Fatalf("review round no_model_at_bar must not fall back to local runner, got %+v", agentJobOf(t, w.Job))
		}
		if got := ae.audit(a.ID); got.Status != AuditFailed {
			t.Fatalf("review round no_model_at_bar status = %s attempts=%+v, want failed", got.Status, got.Attempts)
		}
	})

	t.Run("gateway unreadable output does not fall back to local claude/sonnet", func(t *testing.T) {
		ae := newAgentEnv(t)
		taskGateway(t, ae.s)
		gw := ae.gatewayBox()

		ae.s.auditSpent.note(ae.clockNow(), ae.admin.User.ID, "cursor", "grok-4.7-medium")

		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(a.Models, []string{"gateway/audit", "cursor/grok-4.7-medium"}) {
			t.Fatalf("routed models = %v, want [gateway/audit cursor/grok-4.7-medium]", a.Models)
		}
		// Return unreadable (non-gateway_error) output on gateway; slot 1 spent
		// cursor is skipped and local claude/sonnet fallback must NOT fire.
		gwJob := ae.takeOn(gw)
		ae.finish(gwJob.ID, "done", map[string]any{"answer": "not json"}, "")
		ae.work()
		if w := ae.rpoll(ae.admin, ae.box); w.Job != nil {
			t.Fatalf("gateway unreadable must not fall back to local runner, got %+v", agentJobOf(t, w.Job))
		}
		if got := ae.audit(a.ID); got.Status != AuditFailed {
			t.Fatalf("gateway unreadable status = %s attempts=%+v, want failed", got.Status, got.Attempts)
		}
	})

	t.Run("non-cursor trailing slot after gateway is rejected by demotedCursorAfterFailedGW", func(t *testing.T) {
		aClaude := &CodeAudit{
			chain: []AgentModel{
				{CLI: GatewayCLI, Model: gatewayAuditModel},
				claudeSonnetAuditModel,
			},
			Attempts: []AuditAttempt{
				{Model: "gateway/audit", Job: 1, Round: 0, Outcome: "model", GatewayError: "model", Error: "gateway crashed"},
				{Model: "claude/sonnet", Job: 2, Round: 0, Outcome: "error", Error: "claude crashed"},
			},
		}
		if demotedCursorAfterFailedGW(aClaude) {
			t.Fatal("demotedCursorAfterFailedGW = true for trailing non-spent claude slot, want false")
		}
		aCodex := &CodeAudit{
			chain: []AgentModel{
				{CLI: GatewayCLI, Model: gatewayAuditModel},
				{CLI: "codex", Model: "gpt-5"},
			},
			Attempts: []AuditAttempt{
				{Model: "gateway/audit", Job: 1, Round: 0, Outcome: "model", GatewayError: "model", Error: "gateway crashed"},
				{Model: "codex/gpt-5", Job: 2, Round: 0, Outcome: "skipped", Error: "spent"},
			},
		}
		if demotedCursorAfterFailedGW(aCodex) {
			t.Fatal("demotedCursorAfterFailedGW = true for trailing codex slot, want false")
		}
		aUntriedCursor := &CodeAudit{
			chain: []AgentModel{
				{CLI: GatewayCLI, Model: gatewayAuditModel},
				{CLI: "cursor", Model: "grok-4.7-medium"},
			},
			Attempts: []AuditAttempt{
				{Model: "gateway/audit", Job: 1, Round: 0, Outcome: "model", GatewayError: "model", Error: "gateway crashed"},
			},
		}
		if demotedCursorAfterFailedGW(aUntriedCursor) {
			t.Fatal("demotedCursorAfterFailedGW = true when trailing cursor slot has not been tried/skipped yet, want false")
		}
	})
}
