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

	"git.jmann.me/claude/waypoint/internal/core/pipeline"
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
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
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
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit, FeatureGatewayAudit}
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
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
		})
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Target: "branch", Ref: "feat", Base: "main", Models: []string{"cursor/grok-4.7-medium"}})
		if err != nil {
			t.Fatal(err)
		}
		claim := ae.takeOn(box)
		in := agentJobOf(t, claim)
		wantKey := auditWarmKeyFor(0, 0, ae.p.ID, "me/app", "branch", "feat", "")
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
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit, FeatureGatewayAudit}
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
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit, FeatureGatewayAudit}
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

// adaptiveCursorFirst is the effort variant an audit that runs Cursor first
// gets (routeAuditChain): the under-sampled one when a probe is due, else the
// one audits run on by measured yield.
func adaptiveCursorFirst(s *Service, ctx context.Context, ownerID int64, now time.Time) AgentModel {
	model, probe := s.selectAdaptiveCursorModel(ctx, ownerID, now)
	if probe.CLI != "" {
		return probe
	}
	return model
}

// seedTriagedCursorAudits records n finished audits a Cursor model answered
// for ownerID, each with one confirmed finding: yield samples, and audits that
// ran on the model.
func seedTriagedCursorAudits(t *testing.T, s *Service, ctx context.Context, projectID, forgeID, ownerID int64, model string, at time.Time, n int) {
	t.Helper()
	for range n {
		res, err := s.db.W.ExecContext(ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, status, model, tokens, owner_id, created_at, finished_at)
			VALUES (?, ?, 'me/app', 'repo', 'main', 'done', ?, '{"input":100000,"output":0}', ?, ?, ?)`,
			projectID, forgeID, model, ownerID, at.UnixMilli(), at.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		aid, _ := res.LastInsertId()
		if _, err := s.db.W.ExecContext(ctx, `INSERT INTO code_audit_findings(
				audit_id, ordinal, title, severity, problem, state)
			VALUES (?, 1, 'Finding', 'high', 'Problem', 'confirmed')`, aid); err != nil {
			t.Fatal(err)
		}
	}
}

// Audit #5381.2: a probe of an under-sampled Cursor variant is made by an
// audit that runs Cursor first. An audit whose Cursor slot is demoted behind
// gateway/audit keeps the variant audits run on there, and, answered by the
// gateway without reaching Cursor, counts neither as the probe nor toward the
// audits between probes.
func TestAdaptiveCursorProbeRunsCursorFirst(t *testing.T) {
	be := newBabysitEnv(t)
	taskGateway(t, be.s)
	be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
		r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit, FeatureGatewayAudit}
	})
	pr := be.openMine()
	now := be.clockNow()
	uid := be.admin.User.ID
	// Ahead of pace: routine audits run the gateway first, high-stakes first
	// passes still run Cursor first.
	seedCursorQuotaSample(t, be.s, be.admin, now.Add(24*24*time.Hour), 60.0)
	if pace := be.s.CursorQuotaPace(be.ctx, uid, now); pace.Kind != PoolPaceAhead {
		t.Fatalf("setup pace = %s (%s), want ahead", pace.Kind, pace.Reason)
	}
	// Ten triaged medium audits and none on high: a probe of high is due.
	seedTriagedCursorAudits(t, be.s, be.ctx, be.p.ID, pr.ForgeID, uid, "cursor/grok-4.7-medium", now.Add(-time.Hour), adaptiveCursorExploreEvery)

	gatewayAnswered := func(models string) {
		t.Helper()
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, status, model, models, attempts, tokens, owner_id, created_at, finished_at)
			VALUES (?, ?, 'me/app', 'repo', 'main', 'done', 'gateway/openai/gpt-x', ?,
				'[{"model":"gateway/audit","job":8,"outcome":"answered"}]', '{"input":100000,"output":0}', ?, ?, ?)`,
			be.p.ID, pr.ForgeID, models, uid, now.UnixMilli(), now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	highStakes := func() []string {
		t.Helper()
		a, err := be.s.RequestAudit(be.ctx, SystemActor(), AuditInput{PRID: pr.ID, Via: "system", owner: uid, weakest: trustedAuditBar})
		if err != nil {
			t.Fatal(err)
		}
		return a.Models
	}

	routine, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(routine.Models, []string{"gateway/audit", "cursor/grok-4.7-medium"}) {
		t.Fatalf("demoted audit with a probe due = %v, want [gateway/audit cursor/grok-4.7-medium] (no probe behind the gateway)", routine.Models)
	}
	// One the gateway answered with the under-sampled variant behind it, as
	// audits routed before this fix recorded: no probe ran.
	gatewayAnswered(`[{"cli":"gateway","model":"audit"},{"cli":"cursor","model":"grok-4.7-high"}]`)

	if got := highStakes(); !slices.Equal(got, []string{"cursor/grok-4.7-high", "gateway/audit"}) {
		t.Fatalf("Cursor-first audit with a probe due = %v, want [cursor/grok-4.7-high gateway/audit]", got)
	}
	// That probe, still queued, holds the next one off.
	if got := highStakes(); !slices.Equal(got, []string{"cursor/grok-4.7-medium", "gateway/audit"}) {
		t.Fatalf("Cursor-first audit right after the probe = %v, want [cursor/grok-4.7-medium gateway/audit]", got)
	}

	// Audits the gateway answered without reaching Cursor are not among the
	// nine between probes: four Cursor audits and five of those since the
	// probe leave it not yet due.
	seedTriagedCursorAudits(t, be.s, be.ctx, be.p.ID, pr.ForgeID, uid, "cursor/grok-4.7-medium", now, 3)
	for range 5 {
		gatewayAnswered(`[{"cli":"gateway","model":"audit"},{"cli":"cursor","model":"grok-4.7-medium"}]`)
	}
	if got := adaptiveCursorFirst(be.s, be.ctx, uid, now); got != (AgentModel{CLI: "cursor", Model: "grok-4.7-medium"}) {
		t.Fatalf("four Cursor audits after the probe = %+v, want cursor/grok-4.7-medium (unreached Cursor slots don't count)", got)
	}
	// One that fell over to Cursor after the gateway failed did run on it.
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
			project_id, forge_id, repo, target, ref, status, models, slot, attempts, owner_id, created_at)
		VALUES (?, ?, 'me/app', 'repo', 'main', 'running',
			'[{"cli":"gateway","model":"audit"},{"cli":"cursor","model":"grok-4.7-medium"}]', 1,
			'[{"model":"gateway/audit","job":8,"outcome":"error"}]', ?, ?)`,
		be.p.ID, pr.ForgeID, uid, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	seedTriagedCursorAudits(t, be.s, be.ctx, be.p.ID, pr.ForgeID, uid, "cursor/grok-4.7-medium", now, 3)
	if got := adaptiveCursorFirst(be.s, be.ctx, uid, now); got != (AgentModel{CLI: "cursor", Model: "grok-4.7-medium"}) {
		t.Fatalf("eight Cursor audits after the probe = %+v, want cursor/grok-4.7-medium", got)
	}
	seedTriagedCursorAudits(t, be.s, be.ctx, be.p.ID, pr.ForgeID, uid, "cursor/grok-4.7-medium", now, 1)
	if got := adaptiveCursorFirst(be.s, be.ctx, uid, now); got != (AgentModel{CLI: "cursor", Model: "grok-4.7-high"}) {
		t.Fatalf("nine Cursor audits after the probe = %+v, want cursor/grok-4.7-high (the next probe is due)", got)
	}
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
		r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit, FeatureGatewayAudit}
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
	if got := adaptiveCursorFirst(ae.s, ae.ctx, ae.admin.User.ID, now); got != (AgentModel{CLI: "cursor", Model: "grok-4.7-medium"}) {
		t.Fatalf("empty history = %+v, want cursor/grok-4.7-medium", got)
	}

	// Seed 4 medium + 5 high (medium below min sample size 5): still defaults to medium.
	for i := range 4 {
		seedAudit("cursor/grok-4.7-medium", now.Add(-time.Duration(i+1)*time.Hour), 100000, 10000, "rejected")
	}
	for i := range 5 {
		seedAudit("cursor/grok-4.7-high", now.Add(-time.Duration(i+1)*time.Hour), 100000, 10000, "fixed", "confirmed")
	}
	if got := adaptiveCursorFirst(ae.s, ae.ctx, ae.admin.User.ID, now); got != (AgentModel{CLI: "cursor", Model: "grok-4.7-medium"}) {
		t.Fatalf("below min sample for medium = %+v, want cursor/grok-4.7-medium", got)
	}

	// Old (>30d) audit should not satisfy the 5th sample for medium.
	seedAudit("cursor/grok-4.7-medium", now.Add(-35*24*time.Hour), 100000, 10000, "rejected")
	if got := adaptiveCursorFirst(ae.s, ae.ctx, ae.admin.User.ID, now); got != (AgentModel{CLI: "cursor", Model: "grok-4.7-medium"}) {
		t.Fatalf("stale >30d sample counted: %+v", got)
	}

	// Add 5th recent medium audit (0 effective findings over 5*150k = 750k weighted tokens)
	// vs high (10 effective findings over 5*150k = 750k weighted tokens) -> promotes high!
	seedAudit("cursor/grok-4.7-medium", now.Add(-30*time.Minute), 100000, 10000, "rejected")
	if got := adaptiveCursorFirst(ae.s, ae.ctx, ae.admin.User.ID, now); got != (AgentModel{CLI: "cursor", Model: "grok-4.7-high"}) {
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
	if got := adaptiveCursorFirst(ae.s, ae.ctx, ae.admin.User.ID, now); got != (AgentModel{CLI: "cursor", Model: "grok-4.7-medium"}) {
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
		if rt["paid"] != "fallback" || !weakestMatches(rt["weakest"], reviewFloorBar) || rt["purpose"] != "audit" || rt["session_key"] != "pr:77" {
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
		r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit, FeatureGatewayAudit}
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

// TestRoutedDemotedCursorLocalFallback verifies the local-fallback contract
// when routeAuditChain reorders a default chain from
// [cursor/grok-4.7-medium, gateway/audit] to [gateway/audit, cursor/grok-4.7-medium]
// (WP-2573, WP-2839):
//  1. On a cold repeat pass after Grok, when gateway fails and a fresh-family
//     healthy local peer (claude/sonnet) is eligible, Cursor yields to it
//     instead of repeating cold Grok; when no fresh cross-family local peer is
//     eligible (e.g. Claude is author-excluded), non-spent demoted Cursor runs
//     first and falls back after failure.
//  2. Gateway no_model_at_bar in a review round (where noBar is false) does
//     NOT silently fall back to local claude/sonnet when trailing Cursor is skipped.
//  3. Gateway unreadable answers (non-gatewayFault) do NOT fall back to local
//     claude/sonnet when trailing Cursor is skipped.
//  4. Chains ending in a non-Cursor CLI after gateway (e.g. non-spent claude or
//     codex) are NOT matched by demotedCursorAfterFailedGW.
func TestRoutedDemotedCursorLocalFallback(t *testing.T) {
	t.Run("cold repeat demoted cursor yields to eligible fresh-family local fallback when gateway fails", func(t *testing.T) {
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

		// Slot 1: cold-repeat Cursor yields to fresh-family claude/sonnet instead
		// of burning another cold Grok pass on the same branch (WP-2839).
		fbJob := ae.takeOn(ae.box)
		if job := agentJobOf(t, fbJob); job.CLI != "claude" || job.Model != "sonnet" {
			t.Fatalf("yield fallback job = %+v, want claude/sonnet without repeating cold cursor", job)
		}
		ae.finish(fbJob.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
		if got := ae.audit(a.ID); got.Status != AuditDone || got.Model != "claude/sonnet" {
			t.Fatalf("audit = %s model=%q attempts=%+v, want done claude/sonnet", got.Status, got.Model, got.Attempts)
		}
	})

	t.Run("non-spent demoted cursor runs before family-waived local fallback when no cross-family local peer exists", func(t *testing.T) {
		ae := newAgentEnv(t)
		taskGateway(t, ae.s)
		gw := ae.gatewayBox()

		nowMS := ae.clockNow().UnixMilli()
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, base, status, model, instructions, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, 'me/app', 'branch', 'feat-cl', 'main', 'done', 'cursor/grok-4.7-medium', ?, ?, '', ?, ?)`,
			ae.p.ID, ae.f.ID, DefaultAuditInstructions, ae.admin.User.ID, nowMS-1000, nowMS-1000); err != nil {
			t.Fatal(err)
		}

		// Author is Claude and no Antigravity runner exists: claude/sonnet is
		// author-family excluded, so demoted Cursor runs before any waiver.
		a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Target: "branch", Ref: "feat-cl", Base: "main", authorModel: "claude-opus-5-5"})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(a.Models, []string{"gateway/audit", "cursor/grok-4.7-medium"}) {
			t.Fatalf("routed models = %v, want [gateway/audit cursor/grok-4.7-medium]", a.Models)
		}

		gwJob := ae.takeOn(gw)
		ae.finish(gwJob.ID, "failed", map[string]any{"gateway_error": "model"}, "gateway model crashed")

		curJob := ae.takeOn(ae.box)
		if job := agentJobOf(t, curJob); job.CLI != "cursor" || job.Model != "grok-4.7-medium" {
			t.Fatalf("slot 1 job = %+v, want cursor/grok-4.7-medium when claude is author-excluded", job)
		}
		ae.finish(curJob.ID, "done", map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}}, "")
		if got := ae.audit(a.ID); got.Status != AuditDone || got.Model != "cursor/grok-4.7-medium" {
			t.Fatalf("audit = %s model=%q attempts=%+v, want done cursor/grok-4.7-medium", got.Status, got.Model, got.Attempts)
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

// TestAudit5295RoutingFixes covers the behavioral regressions caught by Audit #5295:
//   - 5295.2 / 5295.6 / 5295.21: adaptive Cursor exploration, no snap-back on
//     aged-out default, untriaged 'open' findings excluded from denominator,
//     and 10% switch margin hysteresis.
//   - 5295.3: soft single-latest prior-family gateway exclude with automatic
//     one-shot retry without soft exclude on excluded_model / no_model_at_bar.
//   - 5295.4: ClaudeSonnetFirst respected; AllowClaudeSonnet never promotes
//     author-family-excluded Claude to slot 0.
//   - 5295.7 / 5295.8 / 5295.9: purpose-scoped warm keys, WarmTTLSecs &
//     routing.warm_session forwarding, and omitting WarmKey when resume is
//     withheld (failed-before or ahead-of-pace).
//   - 5295.11: end-of-period surplus negative conjuncts (spent or family-excluded).
func TestAudit5295RoutingFixes(t *testing.T) {
	t.Run("5295.2_5295.6_5295.21_adaptive_exploration_no_snapback_untriaged_margin", func(t *testing.T) {
		ae := newAgentEnv(t)
		now := ae.clockNow()
		seed := func(model string, at time.Time, inTok, outTok int, states ...string) {
			t.Helper()
			tok := fmt.Sprintf(`{"input":%d,"output":%d}`, inTok, outTok)
			res, err := ae.s.db.W.ExecContext(ae.ctx, `INSERT INTO code_audits(
					project_id, forge_id, repo, target, ref, status, model, tokens, owner_id, created_at, finished_at)
				VALUES (?, ?, 'me/app', 'repo', 'main', 'done', ?, ?, ?, ?, ?)`,
				ae.p.ID, ae.f.ID, model, tok, ae.admin.User.ID, at.UnixMilli(), at.UnixMilli())
			if err != nil {
				t.Fatal(err)
			}
			aid, _ := res.LastInsertId()
			for i, st := range states {
				if _, err := ae.s.db.W.ExecContext(ae.ctx, `INSERT INTO code_audit_findings(
						audit_id, ordinal, title, severity, problem, state)
					VALUES (?, ?, 'Finding', 'high', 'Problem', ?)`, aid, i+1, st); err != nil {
					t.Fatal(err)
				}
			}
		}

		// 5295.2: 10 medium audits and 0 high audits -> periodic exploration
		// probes grok-4.7-high on the 10th audit so challengers get sampled.
		for i := range 10 {
			seed("cursor/grok-4.7-medium", now.Add(-time.Duration(i+1)*time.Hour), 100000, 0, "confirmed")
		}
		if got := adaptiveCursorFirst(ae.s, ae.ctx, ae.admin.User.ID, now); got != (AgentModel{CLI: "cursor", Model: "grok-4.7-high"}) {
			t.Fatalf("exploration at 10 medium / 0 high = %+v, want cursor/grok-4.7-high", got)
		}

		// 5371.1: that probe is one audit in ten however long its answer or its
		// triage takes. While it is still queued (its chain names the variant,
		// nothing has answered) the next audits go back to the default.
		medium := AgentModel{CLI: "cursor", Model: "grok-4.7-medium"}
		high := AgentModel{CLI: "cursor", Model: "grok-4.7-high"}
		pick := func() AgentModel {
			t.Helper()
			return adaptiveCursorFirst(ae.s, ae.ctx, ae.admin.User.ID, now)
		}
		res, err := ae.s.db.W.ExecContext(ae.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, status, models, owner_id, created_at)
			VALUES (?, ?, 'me/app', 'repo', 'main', 'queued', '[{"cli":"cursor","model":"grok-4.7-high"},{"cli":"gateway","model":"audit"}]', ?, ?)`,
			ae.p.ID, ae.f.ID, ae.admin.User.ID, now.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		probeID, _ := res.LastInsertId()
		if got := pick(); got != medium {
			t.Fatalf("with the probe still queued = %+v, want cursor/grok-4.7-medium (one probe in ten, not every audit)", got)
		}
		// It finishes with a finding nobody has triaged: no yield sample yet
		// (5295.6), and still no second probe.
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `UPDATE code_audits SET status = 'done', model = 'cursor/grok-4.7-high',
				tokens = '{"input":100000,"output":0}', finished_at = ? WHERE id = ?`, now.UnixMilli(), probeID); err != nil {
			t.Fatal(err)
		}
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `INSERT INTO code_audit_findings(
				audit_id, ordinal, title, severity, problem, state)
			VALUES (?, 1, 'Finding', 'high', 'Problem', 'open')`, probeID); err != nil {
			t.Fatal(err)
		}
		// The audits asked for before triage lands follow the selection, as
		// production does: eight more go to the default, then the tenth probes.
		for i := range adaptiveCursorExploreEvery - 2 {
			got := pick()
			if got != medium {
				t.Fatalf("audit %d after an untriaged probe = %+v, want cursor/grok-4.7-medium", i+1, got)
			}
			seed(auditModelName(got), now, 100000, 0, "confirmed")
		}
		if got := pick(); got != medium {
			t.Fatalf("ninth audit after an untriaged probe = %+v, want cursor/grok-4.7-medium", got)
		}
		seed("cursor/grok-4.7-medium", now, 100000, 0, "confirmed")
		if got := pick(); got != high {
			t.Fatalf("tenth audit after an untriaged probe = %+v, want cursor/grok-4.7-high (the next probe is due)", got)
		}
		// A probe the variant never answered (Cursor failed, the gateway did)
		// holds the next probe off the same way: a variant that keeps failing
		// is retried one audit in ten, not on every audit.
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, status, model, models, slot, attempts, tokens, owner_id, created_at, finished_at)
			VALUES (?, ?, 'me/app', 'repo', 'main', 'done', 'gateway/openai/gpt-x',
				'[{"cli":"cursor","model":"grok-4.7-high"},{"cli":"gateway","model":"audit"}]', 1,
				'[{"model":"cursor/grok-4.7-high","job":7,"outcome":"error"},{"model":"gateway/audit","job":8,"outcome":"answered"}]',
				'{"input":100000,"output":0}', ?, ?, ?)`,
			ae.p.ID, ae.f.ID, ae.admin.User.ID, now.UnixMilli(), now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if got := pick(); got != medium {
			t.Fatalf("after a probe the gateway answered = %+v, want cursor/grok-4.7-medium", got)
		}

		// 5295.6: untriaged ('open') audits on high must NOT count toward high's
		// sample count or depress its yield in the denominator: with five of
		// them high has no measured yield, so the default still stands.
		for i := range 5 {
			seed("cursor/grok-4.7-high", now.Add(-time.Duration(i+1)*time.Minute), 100000, 0, "open")
		}
		if got := pick(); got != medium {
			t.Fatalf("untriaged open findings should not count as samples, got %+v", got)
		}

		// 5295.21: hysteresis margin (10%). Medium has 10 audits, 10 confirmed over 1M tokens (yield 10/M).
		// Seed 5 triaged high audits with 5% higher yield (10.5/M: 5*210k -> wait: 5 audits * 1 confirmed over 95000 tokens = 10.526/M, only +5.3% over medium).
		for i := range 5 {
			seed("cursor/grok-4.7-high", now.Add(-time.Duration(i+10)*time.Minute), 95000, 0, "confirmed")
		}
		if got := adaptiveCursorFirst(ae.s, ae.ctx, ae.admin.User.ID, now); got != (AgentModel{CLI: "cursor", Model: "grok-4.7-medium"}) {
			t.Fatalf("+5.3%% yield edge should not overcome 10%% hysteresis margin, got %+v", got)
		}

		// 5295.2: no snap-back when default ages out while high is active and winning.
		// Advance 31 days (all old medium + high age out), seed 6 winning high audits only.
		later := now.Add(31 * 24 * time.Hour)
		for i := range 6 {
			seed("cursor/grok-4.7-high", later.Add(-time.Duration(i+1)*time.Hour), 100000, 0, "fixed")
		}
		if got := adaptiveCursorFirst(ae.s, ae.ctx, ae.admin.User.ID, later); got != (AgentModel{CLI: "cursor", Model: "grok-4.7-high"}) {
			t.Fatalf("aged-out default must not snap back when active high wins, got %+v", got)
		}
	})

	t.Run("5295.3_soft_prior_family_exclude_non_cumulative_and_retries_without_park", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		gw := be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit}
		})
		pr := be.openMine()

		nowMS := be.clockNow().UnixMilli()
		for i, model := range []string{"cursor/grok-4.7-medium", "gateway/anthropic/claude-sonnet", "gateway/openai/gpt-5", "gateway/google/gemini-4"} {
			if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
					project_id, forge_id, repo, target, ref, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at)
				VALUES (?, ?, ?, 'pr', 'head1', ?, 'done', ?, ?, ?, '', ?, ?)`,
				be.p.ID, pr.ForgeID, pr.Repo, pr.ID, model, DefaultAuditInstructions, be.admin.User.ID, nowMS-int64(4-i)*1000, nowMS-int64(4-i)*1000); err != nil {
				t.Fatal(err)
			}
		}

		a, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{Project: be.p.Key, PRID: pr.ID})
		if err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		w1 := be.env.poll(be.admin, gw, RunnerPoll{})
		if w1.Job == nil {
			t.Fatal("expected try 1 gateway job")
		}
		var job1 AgentJob
		if err := json.Unmarshal(w1.Job.Input, &job1); err != nil {
			t.Fatal(err)
		}
		// Soft exclude carries ONLY the latest prior family (gemini) alongside
		// mandatory author-family exclusion (*claude* from be.openMine), NOT
		// cumulative older families (*grok*, *gpt*).
		if !slices.Contains(job1.GatewayExclude, "*gemini*") {
			t.Fatalf("try 1 gateway_exclude = %v, want latest prior family *gemini*", job1.GatewayExclude)
		}
		if slices.Contains(job1.GatewayExclude, "*grok*") || slices.Contains(job1.GatewayExclude, "*gpt*") {
			t.Fatalf("try 1 gateway_exclude must not cumulatively exclude older families: %v", job1.GatewayExclude)
		}
		if !slices.Equal(job1.GatewayPriorFamilies, []string{"gemini", "gpt", "claude", "grok"}) {
			t.Fatalf("try 1 gateway_prior_families = %v, want full soft hint list", job1.GatewayPriorFamilies)
		}

		// Gateway refuses with no_model_at_bar on the soft-excluded first try:
		// must immediately retry WITHOUT *gemini* (keeping mandatory *claude*)
		// and WITHOUT parking the gateway bar.
		rawFail, _ := json.Marshal(map[string]any{"gateway_error": gatewayNoModelAtBar})
		if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, w1.Job.ID, RunnerFinish{State: "failed", Result: rawFail, Error: "no model at bar"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if why := be.s.gatewayAuditWhyFor(be.ctx, gatewayAuditModel, ""); why != "" {
			t.Fatalf("soft prior-family no_model_at_bar must not park gateway bar, got %q", why)
		}
		w2 := be.env.poll(be.admin, gw, RunnerPoll{})
		if w2.Job == nil {
			t.Fatal("expected try 2 gateway job without soft prior-family exclude")
		}
		var job2 AgentJob
		if err := json.Unmarshal(w2.Job.Input, &job2); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(job2.GatewayExclude, "*gemini*") {
			t.Fatalf("try 2 gateway_exclude must drop soft prior-family exclude: %v", job2.GatewayExclude)
		}
		if !slices.Contains(job2.GatewayExclude, "*claude*") {
			t.Fatalf("try 2 gateway_exclude must preserve mandatory author-family exclude *claude*: %v", job2.GatewayExclude)
		}
		rawOK, _ := json.Marshal(auditResult("Clean."))
		if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, w2.Job.ID, RunnerFinish{State: "done", Result: rawOK}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		got, err := be.s.GetAudit(be.ctx, be.admin, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != AuditDone {
			t.Fatalf("audit status = %s attempts=%+v, want done", got.Status, got.Attempts)
		}
	})

	t.Run("5295.4_claude_toggles_and_author_family_exclusion_respected", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit, FeatureGatewayAudit}
		})
		pr := be.openMine()
		nowMS := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'pr', 'head1', ?, 'done', 'claude/sonnet', ?, ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, nowMS-1000, nowMS-1000); err != nil {
			t.Fatal(err)
		}

		// With ClaudeSonnetFirst enabled, routeAuditChain must NOT demote claude/sonnet behind cursor/gateway.
		tr, fl := true, false
		if _, err := be.s.SetAuditModelSettings(be.ctx, be.admin, AuditModelSettingsInput{ClaudeSonnetFirst: &tr}); err != nil {
			t.Fatal(err)
		}
		a1, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{Project: be.p.Key, PRID: pr.ID})
		if err != nil {
			t.Fatal(err)
		}
		if len(a1.Models) == 0 || a1.Models[0] != "claude/sonnet" {
			t.Fatalf("ClaudeSonnetFirst models = %v, want claude/sonnet first", a1.Models)
		}

		// With AllowClaudeSonnet on a Claude-authored branch after a prior grok audit,
		// cold rotation must NOT promote author-family-excluded claude/sonnet to slot 0.
		if _, err := be.s.SetAuditModelSettings(be.ctx, be.admin, AuditModelSettingsInput{ClaudeSonnetFirst: &fl, AllowClaudeSonnet: &tr}); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, base, status, model, instructions, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'branch', 'feat2', 'main', 'done', 'cursor/grok-4.7-medium', ?, ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, DefaultAuditInstructions, be.admin.User.ID, nowMS-1000, nowMS-1000); err != nil {
			t.Fatal(err)
		}
		a2, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{Project: be.p.Key, Target: "branch", Ref: "feat2", Base: "main", authorModel: "claude-opus-5-5"})
		if err != nil {
			t.Fatal(err)
		}
		if len(a2.Models) == 0 || a2.Models[0] != "gateway/audit" {
			t.Fatalf("AllowClaudeSonnet on Claude-authored branch models = %v, want gateway/audit first (never excluded claude/sonnet)", a2.Models)
		}
	})

	t.Run("5295.7_5295.8_5295.9_purpose_scoped_warm_keys_ttl_gateway_warm_session_and_omit_key_on_withhold", func(t *testing.T) {
		// 5295.7: purpose-scoped warm keys prevent PR follow-up from colliding with AuditReview.
		if kPR, kRev := auditWarmKeyFor(42, 0, 1, "me/app", "pr", "sha", ""), auditWarmKeyFor(42, 0, 1, "me/app", "pr", "sha", AuditReview); kPR == kRev {
			t.Fatalf("PR and AuditReview warm keys must differ, both = %q", kPR)
		}

		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		box := be.runner(be.admin, "box", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
		})
		gw := be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit}
		})
		pr := be.openMine()
		now := be.clockNow()
		nowMS := now.UnixMilli()
		// Seed a warm AuditReview lease on PR: a primary PR audit (purpose '') must NOT resume it.
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at, warm_session, warm_until)
			VALUES (?, ?, ?, 'pr', 'head1', ?, 'done', 'cursor/grok-4.7-medium', ?, ?, ?, ?, ?, 'rev-sess-91', ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, AuditReview, nowMS-1000, nowMS-1000, now.Add(15*time.Minute).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		aPR, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{Project: be.p.Key, PRID: pr.ID, Models: []string{"cursor/grok-4.7-medium"}})
		if err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		wPR := be.env.poll(be.admin, box, RunnerPoll{})
		if wPR.Job == nil {
			t.Fatal("expected PR cursor job")
		}
		var jPR AgentJob
		if err := json.Unmarshal(wPR.Job.Input, &jPR); err != nil {
			t.Fatal(err)
		}
		if jPR.ResumeSession != "" {
			t.Fatalf("PR audit must not resume AuditReview warm lease, got resume_session=%q", jPR.ResumeSession)
		}
		// 5295.9: WarmTTLSecs must be populated explicitly on warm-eligible jobs.
		if jPR.WarmKey != fmt.Sprintf("pr:%d", pr.ID) || jPR.WarmTTLSecs != WarmAuditDefaultTTLSecs("cursor") {
			t.Fatalf("warm job = key:%q ttl:%d, want pr:%d / %d", jPR.WarmKey, jPR.WarmTTLSecs, pr.ID, WarmAuditDefaultTTLSecs("cursor"))
		}
		// Finish with an unreadable answer so slot 0 retries on the same audit:
		// 5295.8: retry after failure (auditModelFailedBefore) must omit WarmKey so runner runs cold.
		rawBad, _ := json.Marshal(map[string]any{"answer": "not json"})
		if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, wPR.Job.ID, RunnerFinish{State: "done", Result: rawBad}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		wRetry := be.env.poll(be.admin, box, RunnerPoll{})
		if wRetry.Job == nil {
			t.Fatal("expected unreadable retry job")
		}
		var jRetry AgentJob
		if err := json.Unmarshal(wRetry.Job.Input, &jRetry); err != nil {
			t.Fatal(err)
		}
		if jRetry.WarmKey != "" || jRetry.ResumeSession != "" {
			t.Fatalf("retry after failure must omit WarmKey and ResumeSession, got key:%q resume:%q", jRetry.WarmKey, jRetry.ResumeSession)
		}
		rawWarm, _ := json.Marshal(map[string]any{
			"answer":       "Clean.",
			"structured":   map[string]any{"summary": "Clean.", "findings": []any{}},
			"warm_session": "pr-sess-91",
			"warm_until":   now.Add(15 * time.Minute).UnixMilli(),
		})
		if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, wRetry.Job.ID, RunnerFinish{State: "done", Result: rawWarm}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		// 5295.9: Gateway job on the same PR forwards GatewayWarmSession from the warm PR lease.
		if _, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{Project: be.p.Key, PRID: pr.ID, Models: []string{"gateway/audit"}}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		wGW := be.env.poll(be.admin, gw, RunnerPoll{})
		if wGW.Job == nil {
			t.Fatal("expected gateway job")
		}
		var jGW AgentJob
		if err := json.Unmarshal(wGW.Job.Input, &jGW); err != nil {
			t.Fatal(err)
		}
		if jGW.GatewayWarmSession != "pr-sess-91" {
			t.Fatalf("gateway job warm_session = %q, want pr-sess-91", jGW.GatewayWarmSession)
		}
		// Audit c10857: once the lease's pool is spent the server withholds the
		// warm session from gateway jobs too.
		be.s.auditSpent.note(now, be.admin.User.ID, "cursor", "grok-4.7-medium")
		if _, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{Project: be.p.Key, PRID: pr.ID, Models: []string{"gateway/audit"}}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		wGW2 := be.env.poll(be.admin, gw, RunnerPoll{})
		if wGW2.Job == nil {
			t.Fatal("expected second gateway job")
		}
		var jGW2 AgentJob
		if err := json.Unmarshal(wGW2.Job.Input, &jGW2); err != nil {
			t.Fatal(err)
		}
		if jGW2.GatewayWarmSession != "" {
			t.Fatalf("gateway job must not carry warm_session for a spent pool, got %q", jGW2.GatewayWarmSession)
		}
		_ = aPR
	})

	t.Run("5295.11_end_of_period_surplus_negative_conjuncts", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit, FeatureGatewayAudit}
		})
		pr := be.openMine()
		now := be.clockNow()
		seedCursorQuotaSample(t, be.s, be.admin, now.Add(12*time.Hour), 40.0)
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'pr', 'head1', ?, 'done', 'cursor/grok-4.7-medium', ?, ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now.UnixMilli()-1000, now.UnixMilli()-1000); err != nil {
			t.Fatal(err)
		}

		// Negative conjunct 1: author is Grok (excluded by auditFamilyExclude) ->
		// cursorSurplus must be false so cold rotation puts gateway/audit first.
		aExcl, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{Project: be.p.Key, PRID: pr.ID, authorModel: "grok-4.7-high"})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(aExcl.Models, []string{"gateway/audit", "cursor/grok-4.7-medium"}) {
			t.Fatalf("surplus with excluded Grok author models = %v, want [gateway/audit cursor/grok-4.7-medium]", aExcl.Models)
		}

		// Negative conjunct 2: Cursor pool is spent -> must NOT promote Cursor even under surplus.
		be.s.auditSpent.note(now, be.admin.User.ID, "cursor", "grok-4.7-medium")
		aSpent, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{Project: be.p.Key, PRID: pr.ID})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(aSpent.Models, []string{"gateway/audit", "cursor/grok-4.7-medium"}) {
			t.Fatalf("surplus with spent Cursor models = %v, want [gateway/audit cursor/grok-4.7-medium]", aSpent.Models)
		}
	})
}

func TestBranchWarmKeyOpaqueAndCollisionFree(t *testing.T) {
	for _, purpose := range []string{"", AuditReview} {
		k1 := auditWarmKeyFor(0, 0, 7, "me/app", "branch", "secret/feature-x", purpose)
		if k1 == "" || strings.Contains(k1, "secret") || strings.Contains(k1, "feature") || strings.Contains(k1, ":7:") || !ValidWarmKey(k1) {
			t.Fatalf("purpose %q: opaque branch key invalid or leaked input: %q", purpose, k1)
		}
		if k1 != auditWarmKeyFor(0, 0, 7, "ME/APP", "branch", "secret/feature-x", purpose) {
			t.Fatal("branch warm key must be stable and repo-case-insensitive")
		}
		// Distinct disallowed vs literal hyphenated branch names must never collide (c10867).
		kSpace := auditWarmKeyFor(0, 0, 7, "me/app", "branch", "feat/a b", purpose)
		kHyphen := auditWarmKeyFor(0, 0, 7, "me/app", "branch", "feat/a-b", purpose)
		if kSpace == kHyphen || !ValidWarmKey(kSpace) || !ValidWarmKey(kHyphen) {
			t.Fatalf("purpose %q: feat/a b (%q) collided with feat/a-b (%q)", purpose, kSpace, kHyphen)
		}
		// Long branch names sharing a >200-byte prefix must never collide (c10867).
		prefix := "feat/" + strings.Repeat("a", 210)
		kLongA := auditWarmKeyFor(0, 0, 7, "me/app", "branch", prefix+"-one", purpose)
		kLongB := auditWarmKeyFor(0, 0, 7, "me/app", "branch", prefix+"-two", purpose)
		if kLongA == kLongB || !ValidWarmKey(kLongA) || !ValidWarmKey(kLongB) {
			t.Fatalf("purpose %q: long branch names collided: %q vs %q", purpose, kLongA, kLongB)
		}
		// Different repos in the same project must not share a branch warm key.
		kOtherRepo := auditWarmKeyFor(0, 0, 7, "me/other", "branch", "secret/feature-x", purpose)
		if kOtherRepo == k1 {
			t.Fatalf("purpose %q: distinct repos shared branch key %q", purpose, k1)
		}
	}
	if kPR, kRev := auditWarmKeyFor(0, 0, 7, "me/app", "branch", "feat/x", ""), auditWarmKeyFor(0, 0, 7, "me/app", "branch", "feat/x", AuditReview); kPR == kRev {
		t.Fatalf("branch primary and review warm keys collided: %q", kPR)
	}
	if got := auditWarmKeyFor(42, 0, 7, "me/app", "pr", "sha", ""); got != "pr:42" {
		t.Fatalf("pr key = %q, want pr:42", got)
	}
}

// TestSpentTrailingClaudePreservesSpentOutcome verifies review c10868: a spent
// trailing claude/sonnet slot after an earlier failed attempt in the round
// records Outcome "spent" (preserving AuditLimited / Antigravity fallback
// classification) rather than being short-circuited as "skipped".
func TestSpentTrailingClaudePreservesSpentOutcome(t *testing.T) {
	ae := newAgentEnv(t)
	box := ae.runner(ae.admin, "clbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
		r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
	})
	ae.s.auditSpent.note(ae.clockNow(), ae.admin.User.ID, "claude", "sonnet")
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{
		Project: ae.p.Key,
		Models:  []string{"cursor/grok-4.7-medium", "claude/sonnet"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ae.finish(ae.takeOn(box).ID, "failed", map[string]any{}, "cursor crashed")
	got := ae.audit(a.ID)
	if got.Status != AuditLimited || len(got.Attempts) != 2 || got.Attempts[1].Outcome != "spent" {
		t.Fatalf("audit = %s attempts=%+v, want AuditLimited with trailing claude Outcome=spent", got.Status, got.Attempts)
	}
}

// TestExplicitAuditModelsNotTreatedAsDefault verifies that explicitly requested
// chains matching a routed default shape (e.g. cursor/grok-4.7-high +
// gateway/audit) never silently append local claude/sonnet fallback and retain
// their explicit Models on RerunAudit.
func TestExplicitAuditModelsNotTreatedAsDefault(t *testing.T) {
	ae := newAgentEnv(t)
	taskGateway(t, ae.s)
	gw := ae.gatewayBox()
	ae.s.auditSpent.note(ae.clockNow(), ae.admin.User.ID, "cursor", "grok-4.7-high")
	asked := []string{"cursor/grok-4.7-high", "gateway/audit"}
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: asked})
	if err != nil {
		t.Fatal(err)
	}
	ae.finish(ae.takeOn(gw).ID, "failed", map[string]any{"gateway_error": "server"}, "every provider failed")
	got := ae.audit(a.ID)
	if got.Status != AuditFailed || len(got.Attempts) != 2 {
		t.Fatalf("explicit chain fell back unexpectedly: status=%s attempts=%+v", got.Status, got.Attempts)
	}
	rerun, err := ae.s.RerunAudit(ae.ctx, ae.admin, a.ID, "cli")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rerun.Models, asked) {
		t.Fatalf("rerun of explicit chain = %v, want %v", rerun.Models, asked)
	}
}

// TestAuditRoutingBoundaryExcludesOtherSecondAndTargeted verifies 5456.1 /
// c10925, 5456.2 / c10928, and the sibling diversity-seeking audit boundaries:
//   - A review round's :other audit is never reordered by routeAuditChain
//     (neither by warm-cache affinity nor by PoolPaceEndOfPeriodSurplus) and
//     never receives WarmKey / ResumeSession / GatewayWarmSession.
//   - Paired second PR audits (:2) and family-targeted audits (targetFamily)
//     never inherit a primary audit's warm session or warm key.
func TestAuditRoutingBoundaryExcludesOtherSecondAndTargeted(t *testing.T) {
	be := newBabysitEnv(t)
	taskGateway(t, be.s)
	be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
		r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit, FeatureGatewayAudit}
	})
	pr := be.openMine()
	now := be.clockNow()
	nowMS := now.UnixMilli()

	// Pause Claude quota so auditForRound takes the offOnly -> offClaudeOtherChain path.
	if err := be.s.RecordQuota(be.ctx, be.admin, UsageQuotaInput{
		Machine:  "testbox",
		Pool:     QuotaPoolClaude,
		Session:  "claude-live",
		SevenDay: &QuotaWindow{Percent: 99.0, ResetsAt: now.Add(5 * 24 * time.Hour).UnixMilli()},
	}); err != nil {
		t.Fatal(err)
	}
	// Also put Cursor in PoolPaceEndOfPeriodSurplus (final 24h, 40% used) so
	// routeAuditChain would promote Cursor ahead of gateway/audit if called on :other.
	seedCursorQuotaSample(t, be.s, be.admin, now.Add(24*time.Hour), 40.0)
	if pace := be.s.CursorQuotaPace(be.ctx, be.admin.User.ID, now); pace.Kind != PoolPaceEndOfPeriodSurplus {
		t.Fatalf("setup cursor pace = %s, want end_of_period_surplus", pace.Kind)
	}

	issue, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Other boundary test"})
	if err != nil {
		t.Fatal(err)
	}
	// Link PR to the issue so roundOpenPR finds it.
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO external_links(issue_id, kind, url, repo, number, created_at) VALUES (?, 'pull', ?, ?, ?, ?)`,
		issue.ID, pr.URL, pr.Repo, pr.Number, nowMS); err != nil {
		t.Fatal(err)
	}

	// Seed finished round 1 review audit on cursor/grok-4.7-medium with an active warm lease.
	r1Res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, created_at, updated_at) VALUES (?, ?, 'review', 'done', ?, ?)`,
		issue.ID, be.p.ID, nowMS, nowMS)
	if err != nil {
		t.Fatal(err)
	}
	round1ID, _ := r1Res.LastInsertId()
	a1Res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
			project_id, forge_id, repo, target, ref, pr_id, pr_number, status, model, models, instructions, request_key, owner_id, purpose, created_at, finished_at, warm_session, warm_until)
		VALUES (?, ?, 'me/app', 'pr', ?, ?, ?, 'done', 'cursor/grok-4.7-medium', '[{"cli":"cursor","model":"grok-4.7-medium"}]', ?, ?, ?, ?, ?, ?, 'warm-cur-1', ?)`,
		be.p.ID, be.f.ID, pr.HeadSHA, pr.ID, pr.Number, DefaultAuditInstructions, fmt.Sprintf(reviewAuditKey, round1ID), be.admin.User.ID, AuditReview,
		nowMS, nowMS, now.Add(20*time.Minute).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	a1ID, _ := a1Res.LastInsertId()
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE work_log SET audit_id = ? WHERE id = ?`, a1ID, round1ID); err != nil {
		t.Fatal(err)
	}

	// Start round 2 whose primary audit tried cursor/grok-4.7-medium and failed.
	r2Res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, created_at, updated_at) VALUES (?, ?, 'review', 'pending', ?, ?)`,
		issue.ID, be.p.ID, nowMS, nowMS)
	if err != nil {
		t.Fatal(err)
	}
	round2ID, _ := r2Res.LastInsertId()
	a2PrimRes, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
			project_id, forge_id, repo, target, ref, pr_id, pr_number, status, models, instructions, request_key, owner_id, purpose, created_at, finished_at)
		VALUES (?, ?, 'me/app', 'pr', ?, ?, ?, 'failed', '[{"cli":"cursor","model":"grok-4.7-medium"}]', ?, ?, ?, ?, ?, ?)`,
		be.p.ID, be.f.ID, pr.HeadSHA, pr.ID, pr.Number, DefaultAuditInstructions, fmt.Sprintf(reviewAuditKey, round2ID), be.admin.User.ID, AuditReview, nowMS, nowMS)
	if err != nil {
		t.Fatal(err)
	}
	a2PrimID, _ := a2PrimRes.LastInsertId()
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE work_log SET audit_id = ? WHERE id = ?`, a2PrimID, round2ID); err != nil {
		t.Fatal(err)
	}

	st := &stepRow{userID: be.admin.User.ID, projectID: be.p.ID}
	rev2 := &roundRow{id: round2ID, issueID: issue.ID, projectID: be.p.ID, createdAt: nowMS}

	// Request :other on the PR path: untried gateway/audit MUST stay at slot 0
	// despite the warm cursor lease AND PoolPaceEndOfPeriodSurplus.
	otherID, err := be.s.auditForRound(be.ctx, st, rev2, nil, reviewOtherAuditKey)
	if err != nil {
		t.Fatalf("auditForRound(:other, PR): %v", err)
	}
	otherAudit, err := be.s.auditRow(be.ctx, otherID)
	if err != nil {
		t.Fatal(err)
	}
	if len(otherAudit.Models) < 2 || otherAudit.Models[0] != "gateway/audit" {
		t.Fatalf(":other PR models = %v, want gateway/audit first (untried ahead of cursor)", otherAudit.Models)
	}
	otherJob := be.auditJob(otherID)
	if otherJob.GatewayWarmSession != "" || otherJob.GatewayWarmKey != "" || otherJob.ResumeSession != "" || otherJob.WarmKey != "" {
		t.Fatalf(":other PR job must not carry warm hints/session: %+v", otherJob)
	}

	// Same check on the pre-PR branch path with a fresh round 3.
	r3Res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, created_at, updated_at) VALUES (?, ?, 'review', 'pending', ?, ?)`,
		issue.ID, be.p.ID, nowMS, nowMS)
	if err != nil {
		t.Fatal(err)
	}
	round3ID, _ := r3Res.LastInsertId()
	a3PrimRes, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
			project_id, forge_id, repo, target, ref, base, status, models, instructions, request_key, owner_id, purpose, created_at, finished_at)
		VALUES (?, ?, 'me/app', 'branch', 'feat', 'main', 'failed', '[{"cli":"cursor","model":"grok-4.7-medium"}]', ?, ?, ?, ?, ?, ?)`,
		be.p.ID, be.f.ID, DefaultAuditInstructions, fmt.Sprintf(reviewAuditKey, round3ID), be.admin.User.ID, AuditReview, nowMS, nowMS)
	if err != nil {
		t.Fatal(err)
	}
	a3PrimID, _ := a3PrimRes.LastInsertId()
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE work_log SET audit_id = ? WHERE id = ?`, a3PrimID, round3ID); err != nil {
		t.Fatal(err)
	}
	rev3 := &roundRow{id: round3ID, issueID: issue.ID, projectID: be.p.ID, createdAt: nowMS}
	b := &beforePR{Project: be.p.Key, Repo: "me/app", Branch: "feat", Base: "main"}
	otherBranchID, err := be.s.auditForRound(be.ctx, st, rev3, b, reviewOtherAuditKey)
	if err != nil {
		t.Fatalf("auditForRound(:other, branch): %v", err)
	}
	otherBranch, err := be.s.auditRow(be.ctx, otherBranchID)
	if err != nil {
		t.Fatal(err)
	}
	if len(otherBranch.Models) < 2 || otherBranch.Models[0] != "gateway/audit" {
		t.Fatalf(":other branch models = %v, want gateway/audit first", otherBranch.Models)
	}
	otherBranchJob := be.auditJob(otherBranchID)
	if otherBranchJob.GatewayWarmSession != "" || otherBranchJob.GatewayWarmKey != "" || otherBranchJob.ResumeSession != "" || otherBranchJob.WarmKey != "" {
		t.Fatalf(":other branch job must not carry warm hints/session: %+v", otherBranchJob)
	}

	// Sibling boundary check: paired second PR audit (:2) and family-targeted
	// audit (targetFamily="gemini") must not inherit the PR's warm cursor lease.
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
			project_id, forge_id, repo, target, ref, pr_id, pr_number, status, model, instructions, owner_id, purpose, created_at, finished_at, warm_session, warm_until)
		VALUES (?, ?, 'me/app', 'pr', ?, ?, ?, 'done', 'cursor/grok-4.7-medium', ?, ?, '', ?, ?, 'pr-warm-1', ?)`,
		be.p.ID, be.f.ID, pr.HeadSHA, pr.ID, pr.Number, DefaultAuditInstructions, be.admin.User.ID, nowMS, nowMS, now.Add(20*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	secAudit, err := be.s.RequestAudit(be.ctx, SystemActor(), AuditInput{
		PRID:       pr.ID,
		Via:        "system",
		owner:      be.admin.User.ID,
		requestKey: fmt.Sprintf(prAuditSecondKey, pr.ID, strings.ToLower(pr.HeadSHA)),
		chain:      []AgentModel{{CLI: GatewayCLI, Model: gatewayAuditModel}},
	})
	if err != nil {
		t.Fatal(err)
	}
	secJob := be.auditJob(secAudit.ID)
	if secJob.GatewayWarmSession != "" || secJob.GatewayWarmKey != "" {
		t.Fatalf("paired :2 PR audit job inherited warm session/key: %+v", secJob)
	}

	famAudit, err := be.s.RequestAudit(be.ctx, SystemActor(), AuditInput{
		PRID:         pr.ID,
		Via:          "system",
		owner:        be.admin.User.ID,
		purpose:      AuditReview,
		targetFamily: "gemini",
		chain:        []AgentModel{{CLI: GatewayCLI, Model: gatewayAuditModel}},
	})
	if err != nil {
		t.Fatal(err)
	}
	famJob := be.auditJob(famAudit.ID)
	if famJob.GatewayWarmSession != "" || famJob.GatewayWarmKey != "" {
		t.Fatalf("family-targeted audit job inherited warm session/key: %+v", famJob)
	}
}

// TestExplicitModelsPreservedAcrossAutomationAndVerifyingRetry verifies 5456.3
// / c10926 (automation audit step passing explicit models via in.chain) and
// 5456.6 / c10930 (verifying-audit retry of an explicit --model audit):
// explicit_models must persist as true so neither silently appends local
// fallback nor drops the explicit chain on RerunAudit.
func TestExplicitModelsPreservedAcrossAutomationAndVerifyingRetry(t *testing.T) {
	t.Run("automation audit step explicit models persist explicit_models=1", func(t *testing.T) {
		ae := newAgentEnv(t)
		ae.runner(ae.admin, "allbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
		})
		// Without gateway, isDefaultAuditModels matches [cursor/grok-4.7-high]
		// (as an adaptive variant of [cursor/grok-4.7-medium]).
		auto := &Automation{ID: 7, ProjectID: ae.p.ID, Name: "explicit auto", savedBy: ae.admin.User.ID}
		actor := &Actor{User: ae.admin.User, Automation: auto.ref()}
		sc := &StepCtx{
			S:          ae.s,
			Ctx:        ae.ctx,
			Actor:      actor,
			Automation: auto,
			Run:        &AutomationRun{ID: 9},
			Event:      &Event{ProjectID: ae.p.ID},
			Step:       &Action{Type: "audit"},
			params: map[string]any{"models": []any{
				map[string]any{"cli": "cursor", "model": "grok-4.7-high"},
			}},
			in:  map[string]any{},
			out: map[string]any{},
		}
		in, err := sc.auditInput()
		if err != nil {
			t.Fatalf("auditInput: %v", err)
		}
		a, err := ae.s.RequestAudit(ae.ctx, actor, in)
		if err != nil {
			t.Fatalf("RequestAudit: %v", err)
		}
		row, err := ae.s.auditRow(ae.ctx, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !row.explicitModels {
			t.Fatalf("automation explicit models row.explicitModels = false, want true")
		}
		// RerunAudit must keep the explicit models intact rather than dropping to default.
		rerun, err := ae.s.RerunAudit(ae.ctx, ae.admin, a.ID, "cli")
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"cursor/grok-4.7-high"}
		if !slices.Equal(rerun.Models, want) {
			t.Fatalf("rerun of automation explicit audit = %v, want %v", rerun.Models, want)
		}
	})

	t.Run("verifying retry of explicit --model audit keeps explicit_models=1", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit, FeatureGatewayAudit}
		})
		pr := be.openMine()
		pr.armedBy = &be.admin.User.ID
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET armed_by = ? WHERE id = ?`, be.admin.User.ID, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		now := be.clockNow()
		// Create a failed verifying PR audit with explicit Models matching a routed default shape.
		asked := []string{"cursor/grok-4.7-high", "gateway/audit"}
		key := fmt.Sprintf(prAuditKey, pr.ID, strings.ToLower(pr.HeadSHA))
		orig, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{
			PRID:       pr.ID,
			Models:     asked,
			Via:        "cli",
			requestKey: key,
		})
		if err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		origRow, err := be.s.auditRow(be.ctx, orig.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !origRow.explicitModels {
			t.Fatalf("original explicit --model audit explicitModels = false, want true")
		}
		// Mark it failed with an outage attempt so verifyRetryPlanFor retries it.
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE code_audits SET status = ?, finished_at = ?, attempts = ? WHERE id = ?`,
			AuditFailed, now.Add(-time.Hour).UnixMilli(),
			`[{"model":"cursor/grok-4.7-high","round":0,"outcome":"unavailable","outage":true,"at":1},{"model":"gateway/audit","round":0,"outcome":"busy","outage":true,"at":2}]`,
			orig.ID); err != nil {
			t.Fatal(err)
		}
		// Ensure verifyRetryGate sees an earlier decided finding and a newer head/audit.
		st := be.s.retryFailedVerifyingAudit(be.ctx, pr, now.Add(-2*time.Hour).UnixMilli())
		if !st.started {
			t.Fatalf("retryFailedVerifyingAudit did not start retry: %+v", st)
		}
		var retryID int64
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT id FROM code_audits WHERE request_key = ?`, key).Scan(&retryID); err != nil {
			t.Fatal(err)
		}
		retryRow, err := be.s.auditRow(be.ctx, retryID)
		if err != nil {
			t.Fatal(err)
		}
		if !retryRow.explicitModels {
			t.Fatalf("verifying retry dropped explicitModels (got false, want true); models=%v", retryRow.Models)
		}
		if !slices.Equal(retryRow.Models, asked) {
			t.Fatalf("verifying retry models = %v, want %v", retryRow.Models, asked)
		}
	})
}

// TestPlanFirstHeadPRAuditsAheadOfPaceMatchesRuntime verifies 5456.4 / c10927:
// when Cursor is ahead of pace on a routine PR and routeAuditChain leaves
// Cursor first because the only other model (claude/sonnet) is excluded by
// author-family, planFirstHeadPRAudits must predict Audit 1 on Cursor (matching
// advanceAuditNow) and still schedule Audit 2 on claude/sonnet rather than
// mispredicting Audit 1 as Claude and dropping Audit 2.
func TestPlanFirstHeadPRAuditsAheadOfPaceMatchesRuntime(t *testing.T) {
	be := newBabysitEnv(t)
	// Enable AllowClaudeSonnet with NO gateway: default chain is [cursor/grok-4.7-medium, claude/sonnet].
	allow := true
	if _, err := be.s.SetAuditModelSettings(be.ctx, be.admin, AuditModelSettingsInput{AllowClaudeSonnet: &allow}); err != nil {
		t.Fatal(err)
	}
	be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
		r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
	})
	pr := be.openMine()
	// Mark PR as authored by Claude so routeAuditChain will NOT promote claude/sonnet past Cursor.
	pr.Agent = "claude-opus-5-5"
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET agent = 'claude-opus-5-5' WHERE id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	now := be.clockNow()
	seedCursorQuotaSample(t, be.s, be.admin, now.Add(24*24*time.Hour), 60.0)
	if pace := be.s.CursorQuotaPace(be.ctx, be.admin.User.ID, now); pace.Kind != PoolPaceAhead {
		t.Fatalf("setup cursor pace = %s, want ahead", pace.Kind)
	}

	firstIn := AuditInput{
		PRID:       pr.ID,
		Via:        "system",
		owner:      be.admin.User.ID,
		head:       pr.HeadSHA,
		requestKey: fmt.Sprintf(prAuditKey, pr.ID, strings.ToLower(pr.HeadSHA)),
	}
	gotFirst, secondIn := be.s.planFirstHeadPRAudits(be.ctx, pr, be.admin.User.ID, firstIn, pipeline.MultiModelConfig{}, false)
	if secondIn == nil {
		t.Fatalf("planFirstHeadPRAudits dropped Audit 2 (secondIn == nil); Audit 1 runs Cursor so Audit 2 should run claude/sonnet")
	}
	if !slices.Equal(auditModelNames(secondIn.chain), []string{"claude/sonnet"}) {
		t.Fatalf("Audit 2 chain = %v, want [claude/sonnet]", auditModelNames(secondIn.chain))
	}
	// Verify runtime actually dispatches Audit 1 on Cursor (matching planner prediction).
	a1, err := be.s.RequestAudit(be.ctx, SystemActor(), gotFirst)
	if err != nil {
		t.Fatal(err)
	}
	j1 := be.auditJob(a1.ID)
	if j1.CLI != "cursor" {
		t.Fatalf("Audit 1 runtime job CLI = %q, want cursor (matching planner)", j1.CLI)
	}
}

// seedMeteredPoolSample records a 7-day quota sample for pool (claude,
// antigravity:gemini, antigravity:3p) at elapsedFrac into the week with pct used.
func seedMeteredPoolSample(t *testing.T, s *Service, actor *Actor, pool string, now time.Time, elapsedFrac, pct float64) {
	t.Helper()
	reset := now.Add(time.Duration(float64(quotaWeek) * (1 - elapsedFrac)))
	if err := s.RecordQuota(context.Background(), actor, UsageQuotaInput{
		Machine:  "box",
		Pool:     pool,
		Session:  "test-" + pool,
		SevenDay: &QuotaWindow{Percent: pct, ResetsAt: reset.UnixMilli()},
	}); err != nil {
		t.Fatalf("RecordQuota(%s): %v", pool, err)
	}
}

// TestCursorQuotaAheadOfPaceYieldsToLocalFallbackWhenGatewayFails verifies
// WP-2839: when Cursor is ahead of pace and gateway/audit fails (rate_limit /
// server / 502), routine first passes and cold repeats yield to an eligible
// healthy cross-family local fallback (e.g. antigravity/gemini-4-neon-high)
// instead of burning Cursor quota, while high-stakes first passes still keep
// Cursor, and cold repeats with no local fallback retry transient busy gateway
// errors before touching Cursor.
func TestCursorQuotaAheadOfPaceYieldsToLocalFallbackWhenGatewayFails(t *testing.T) {
	t.Run("routine ahead-of-pace PR audit yields to antigravity when gateway is busy", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		gw := be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit}
		})
		box := be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}, {Name: "antigravity"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
		})
		pr := be.openMine()
		pr.Agent = "claude-opus-5-5"
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET agent = 'claude-opus-5-5' WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		now := be.clockNow()
		// 20% elapsed, 60% used -> PoolPaceAhead.
		seedCursorQuotaSample(t, be.s, be.admin, now.Add(24*24*time.Hour), 60.0)

		a, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(a.Models, []string{"gateway/audit", "cursor/grok-4.7-medium"}) {
			t.Fatalf("routed models = %v, want [gateway/audit cursor/grok-4.7-medium]", a.Models)
		}
		be.s.Wait()
		wGW := be.env.poll(be.admin, gw, RunnerPoll{})
		if wGW.Job == nil {
			t.Fatal("expected gateway job")
		}
		failRes, _ := json.Marshal(map[string]any{"gateway_error": "rate_limit"})
		if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, wGW.Job.ID, RunnerFinish{State: "failed", Result: failRes, Error: "rate limited"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		// Cursor must yield directly to cross-family antigravity/gemini-4-neon-high
		// (Claude is author-family excluded), with ZERO Cursor jobs dispatched.
		wLocal := be.env.poll(be.admin, box, RunnerPoll{})
		if wLocal.Job == nil {
			t.Fatal("expected local fallback job on allbox")
		}
		var jLocal AgentJob
		if err := json.Unmarshal(wLocal.Job.Input, &jLocal); err != nil {
			t.Fatal(err)
		}
		if jLocal.CLI != assessorCLI || jLocal.Model != assessorModel {
			t.Fatalf("yielded local job = %s/%s, want %s/%s", jLocal.CLI, jLocal.Model, assessorCLI, assessorModel)
		}
		doneRes, _ := json.Marshal(map[string]any{"answer": "Clean.", "structured": map[string]any{"summary": "Clean.", "findings": []any{}}})
		if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, wLocal.Job.ID, RunnerFinish{State: "done", Result: doneRes}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		got, err := be.s.GetAudit(be.ctx, be.admin, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != AuditDone || got.Model != auditModelName(antigravityAuditModel) {
			t.Fatalf("audit = %s model=%q attempts=%+v, want done %s", got.Status, got.Model, got.Attempts, auditModelName(antigravityAuditModel))
		}
		for _, att := range got.Attempts {
			if strings.HasPrefix(att.Model, "cursor/") && att.Job != 0 {
				t.Fatalf("Cursor job was dispatched while ahead of pace despite healthy Antigravity fallback: %+v", att)
			}
		}
	})

	t.Run("cold repeat under PoolPaceAhead with no local fallback retries busy gateway before spending Cursor", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		gw := be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit}
		})
		curBox := be.runner(be.admin, "curbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
		})
		pr := be.openMine()
		now := be.clockNow()
		seedCursorQuotaSample(t, be.s, be.admin, now.Add(24*24*time.Hour), 60.0)
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'pr', 'oldhead', ?, 'done', 'cursor/grok-4.7-medium', ?, ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now.UnixMilli()-3600_000, now.UnixMilli()-3600_000); err != nil {
			t.Fatal(err)
		}

		a, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID})
		if err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		wGW := be.env.poll(be.admin, gw, RunnerPoll{})
		if wGW.Job == nil {
			t.Fatal("expected gateway job")
		}
		failRes, _ := json.Marshal(map[string]any{"gateway_error": "rate_limit"})
		if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, wGW.Job.ID, RunnerFinish{State: "failed", Result: failRes, Error: "rate limited"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		// Round 0 must defer to gateway retry instead of immediately burning Cursor.
		if wCur := be.env.poll(be.admin, curBox, RunnerPoll{}); wCur.Job != nil {
			t.Fatalf("cold repeat under PoolPaceAhead dispatched Cursor on round 0 busy gateway: %+v", wCur.Job)
		}
		got, err := be.s.GetAudit(be.ctx, be.admin, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != AuditQueued || got.Retries != 1 {
			t.Fatalf("audit = status:%s retries:%d attempts:%+v, want queued retries=1", got.Status, got.Retries, got.Attempts)
		}
	})
}

// TestWarmCursorResumePreservedUnderPoolPaceAhead verifies WP-2839:
//   - Under moderate PoolPaceAhead (<85%), an unexpired warm Cursor session
//     beats a scarce/ahead-of-pace cold local pool and keeps ResumeSession +
//     WarmKey (never stripped to a cold run).
//   - When an abundant behind-pace local pool is available, even a warm Cursor
//     session under PoolPaceAhead yields to the behind-pace pool.
func TestWarmCursorResumePreservedUnderPoolPaceAhead(t *testing.T) {
	t.Run("warm Cursor resumes over ahead-of-pace cold Claude and preserves ResumeSession", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		gw := be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit}
		})
		box := be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
		})
		pr := be.openMine()
		// Clear bsPR's "Generated with Claude Code" marker so claude/sonnet is cross-family eligible.
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET agent = 'codex-gpt-5' WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		now := be.clockNow()
		// Cursor moderately ahead of pace (60% at 20% elapsed); Claude also ahead of pace (65% at 50% elapsed).
		seedCursorQuotaSample(t, be.s, be.admin, now.Add(24*24*time.Hour), 60.0)
		seedMeteredPoolSample(t, be.s, be.admin, QuotaPoolClaude, now, 0.50, 65.0)
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at, warm_session, warm_until)
			VALUES (?, ?, ?, 'pr', 'oldhead', ?, 'done', 'cursor/grok-4.7-medium', ?, ?, '', ?, ?, 'sess-warm-keep', ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now.UnixMilli()-120_000, now.UnixMilli()-60_000, now.Add(15*time.Minute).UnixMilli()); err != nil {
			t.Fatal(err)
		}

		a, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID, authorModel: "codex-gpt-5"})
		if err != nil {
			t.Fatal(err)
		}
		// warmLeasePoolAllowed must still deny promoting Cursor ahead of
		// gateway/audit under PoolPaceAhead, while warmResumeAllowedForRun
		// preserves ResumeSession/WarmKey once gateway fails and Cursor runs.
		if !slices.Equal(a.Models, []string{"gateway/audit", "cursor/grok-4.7-medium"}) {
			t.Fatalf("routed models under PoolPaceAhead = %v, want [gateway/audit cursor/grok-4.7-medium]", a.Models)
		}
		be.s.Wait()
		wGW := be.env.poll(be.admin, gw, RunnerPoll{})
		if wGW.Job == nil {
			t.Fatal("expected gateway job")
		}
		failRes, _ := json.Marshal(map[string]any{"gateway_error": "rate_limit"})
		if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, wGW.Job.ID, RunnerFinish{State: "failed", Result: failRes, Error: "rate limited"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		wCur := be.env.poll(be.admin, box, RunnerPoll{})
		if wCur.Job == nil {
			t.Fatal("expected Cursor job on allbox")
		}
		var jCur AgentJob
		if err := json.Unmarshal(wCur.Job.Input, &jCur); err != nil {
			t.Fatal(err)
		}
		if jCur.CLI != "cursor" || jCur.ResumeSession != "sess-warm-keep" || jCur.WarmKey != fmt.Sprintf("pr:%d", pr.ID) {
			t.Fatalf("warm Cursor job = cli:%q resume:%q warm_key:%q, want cursor / sess-warm-keep / pr:%d",
				jCur.CLI, jCur.ResumeSession, jCur.WarmKey, pr.ID)
		}
	})

	t.Run("PoolPaceExhausted still withholds ResumeSession and WarmKey on explicit Cursor dispatch", func(t *testing.T) {
		be := newBabysitEnv(t)
		box := be.runner(be.admin, "curbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
		})
		pr := be.openMine()
		now := be.clockNow()
		seedCursorQuotaSample(t, be.s, be.admin, now.Add(10*24*time.Hour), 100.0)
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at, warm_session, warm_until)
			VALUES (?, ?, ?, 'pr', 'oldhead', ?, 'done', 'cursor/grok-4.7-medium', ?, ?, '', ?, ?, 'sess-warm-exhausted', ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now.UnixMilli()-120_000, now.UnixMilli()-60_000, now.Add(15*time.Minute).UnixMilli()); err != nil {
			t.Fatal(err)
		}

		if _, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID, Models: []string{"cursor/grok-4.7-medium"}}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		wCur := be.env.poll(be.admin, box, RunnerPoll{})
		if wCur.Job == nil {
			t.Fatal("expected explicit Cursor probe job")
		}
		var jCur AgentJob
		if err := json.Unmarshal(wCur.Job.Input, &jCur); err != nil {
			t.Fatal(err)
		}
		if jCur.ResumeSession != "" || jCur.WarmKey != "" {
			t.Fatalf("exhausted Cursor job must withhold ResumeSession and WarmKey, got resume:%q warm_key:%q", jCur.ResumeSession, jCur.WarmKey)
		}
	})

	t.Run("warm Cursor under PoolPaceAhead yields when an abundant behind-pace local pool exists", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		gw := be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit}
		})
		box := be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "antigravity"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
		})
		pr := be.openMine()
		now := be.clockNow()
		seedCursorQuotaSample(t, be.s, be.admin, now.Add(24*24*time.Hour), 60.0)
		// Antigravity Gemini is way behind pace (10% used at 50% elapsed).
		seedMeteredPoolSample(t, be.s, be.admin, QuotaPoolAntigravityGemini, now, 0.50, 10.0)
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at, warm_session, warm_until)
			VALUES (?, ?, ?, 'pr', 'oldhead', ?, 'done', 'cursor/grok-4.7-medium', ?, ?, '', ?, ?, 'sess-warm-yield', ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now.UnixMilli()-120_000, now.UnixMilli()-60_000, now.Add(15*time.Minute).UnixMilli()); err != nil {
			t.Fatal(err)
		}

		if _, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		wGW := be.env.poll(be.admin, gw, RunnerPoll{})
		if wGW.Job == nil {
			t.Fatal("expected gateway job")
		}
		failRes, _ := json.Marshal(map[string]any{"gateway_error": "rate_limit"})
		if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, wGW.Job.ID, RunnerFinish{State: "failed", Result: failRes, Error: "rate limited"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		wLocal := be.env.poll(be.admin, box, RunnerPoll{})
		if wLocal.Job == nil {
			t.Fatal("expected behind-pace Antigravity job")
		}
		var jLocal AgentJob
		if err := json.Unmarshal(wLocal.Job.Input, &jLocal); err != nil {
			t.Fatal(err)
		}
		if jLocal.CLI != assessorCLI {
			t.Fatalf("job CLI = %q, want %q (behind-pace local pool)", jLocal.CLI, assessorCLI)
		}
	})
}

// TestRelativePoolPaceCursorBehindVsClaudeAhead verifies WP-2839: when Cursor
// is behind pace and Claude is ahead of pace, cold repeat audits stay on Cursor
// instead of rotating onto ahead-of-pace Claude; when Claude is behind pace,
// cold repeats rotate to fresh-family Claude.
func TestRelativePoolPaceCursorBehindVsClaudeAhead(t *testing.T) {
	setup := func(t *testing.T, claudePct float64) (*bsEnv, *Runner, *PullRequest) {
		t.Helper()
		be := newBabysitEnv(t)
		allow := true
		if _, err := be.s.SetAuditModelSettings(be.ctx, be.admin, AuditModelSettingsInput{AllowClaudeSonnet: &allow}); err != nil {
			t.Fatal(err)
		}
		box := be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
		})
		pr := be.openMine()
		// Use a non-Claude author so claude/sonnet is cross-family eligible in both subtests.
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET agent = 'codex-gpt-5' WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		now := be.clockNow()
		// Cursor is behind pace: 15 days left (50% elapsed), 10% used.
		seedCursorQuotaSample(t, be.s, be.admin, now.Add(15*24*time.Hour), 10.0)
		seedMeteredPoolSample(t, be.s, be.admin, QuotaPoolClaude, now, 0.50, claudePct)
		// Prior cold Grok audit on this PR.
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'pr', 'oldhead', ?, 'done', 'cursor/grok-4.7-medium', ?, ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now.UnixMilli()-3600_000, now.UnixMilli()-3600_000); err != nil {
			t.Fatal(err)
		}
		return be, box, pr
	}

	t.Run("Cursor behind + Claude ahead stays on Cursor", func(t *testing.T) {
		be, box, pr := setup(t, 65.0)
		aAhead, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID, authorModel: "codex-gpt-5"})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(aAhead.Models, []string{"cursor/grok-4.7-medium", "claude/sonnet"}) {
			t.Fatalf("Cursor behind + Claude ahead models = %v, want [cursor/grok-4.7-medium claude/sonnet]", aAhead.Models)
		}
		be.s.Wait()
		w1 := be.env.poll(be.admin, box, RunnerPoll{})
		if w1.Job == nil {
			t.Fatal("expected job")
		}
		var j1 AgentJob
		if err := json.Unmarshal(w1.Job.Input, &j1); err != nil {
			t.Fatal(err)
		}
		if j1.CLI != "cursor" {
			t.Fatalf("Cursor behind + Claude ahead dispatched %q, want cursor", j1.CLI)
		}
	})

	t.Run("Cursor behind + Claude behind rotates to fresh-family Claude", func(t *testing.T) {
		be, _, pr := setup(t, 15.0)
		aBehind, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID, authorModel: "codex-gpt-5"})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(aBehind.Models, []string{"claude/sonnet", "cursor/grok-4.7-medium"}) {
			t.Fatalf("Cursor behind + Claude behind models = %v, want [claude/sonnet cursor/grok-4.7-medium]", aBehind.Models)
		}
	})
}

// TestLocalFallbackPrefersFreshFamilyAndHigherHeadroom verifies WP-2839:
// when Cursor yields to local fallback (or gateway fails over), local fallback
// selection prefers a fresh family and higher pool headroom over fixed order.
func TestLocalFallbackPrefersFreshFamilyAndHigherHeadroom(t *testing.T) {
	be := newBabysitEnv(t)
	taskGateway(t, be.s)
	gw := be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
		r.Features = []string{FeatureAudit, FeatureGatewayAudit}
	})
	box := be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}, {Name: "antigravity"}}
		r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
	})
	pr := be.openMine()
	// Use a non-Claude author so both claude/sonnet and antigravity/gemini-4-neon-high are eligible.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET agent = 'codex-gpt-5' WHERE id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	now := be.clockNow()
	// Cursor ahead of pace; Claude on pace (48% at 50% elapsed) and already reviewed
	// this PR; Antigravity Gemini behind pace (10% at 50% elapsed) and fresh family.
	seedCursorQuotaSample(t, be.s, be.admin, now.Add(24*24*time.Hour), 60.0)
	seedMeteredPoolSample(t, be.s, be.admin, QuotaPoolClaude, now, 0.50, 48.0)
	seedMeteredPoolSample(t, be.s, be.admin, QuotaPoolAntigravityGemini, now, 0.50, 10.0)
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
			project_id, forge_id, repo, target, ref, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at)
		VALUES (?, ?, ?, 'pr', 'oldhead', ?, 'done', 'claude/sonnet', ?, ?, '', ?, ?)`,
		be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now.UnixMilli()-3600_000, now.UnixMilli()-3600_000); err != nil {
		t.Fatal(err)
	}

	if _, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID, authorModel: "codex-gpt-5"}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	wGW := be.env.poll(be.admin, gw, RunnerPoll{})
	if wGW.Job == nil {
		t.Fatal("expected gateway job")
	}
	failRes, _ := json.Marshal(map[string]any{"gateway_error": "rate_limit"})
	if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, wGW.Job.ID, RunnerFinish{State: "failed", Result: failRes, Error: "rate limited"}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()

	wLocal := be.env.poll(be.admin, box, RunnerPoll{})
	if wLocal.Job == nil {
		t.Fatal("expected local fallback job")
	}
	var jLocal AgentJob
	if err := json.Unmarshal(wLocal.Job.Input, &jLocal); err != nil {
		t.Fatal(err)
	}
	if jLocal.CLI != assessorCLI || jLocal.Model != assessorModel {
		t.Fatalf("local fallback = %s/%s, want fresh behind-pace %s/%s over already-seen claude/sonnet",
			jLocal.CLI, jLocal.Model, assessorCLI, assessorModel)
	}
}

// TestWarmResumePinsToPriorRunnerAcrossMultiRunnerFleet verifies WP-2839: when
// two online runners both support Cursor, a warm-resume follow-up audit pins
// to the runner that created the warm session, and falls back to unpinned if
// that runner goes offline.
func TestWarmResumePinsToPriorRunnerAcrossMultiRunnerFleet(t *testing.T) {
	be := newBabysitEnv(t)
	r1 := be.runner(be.admin, "runner1", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}}
		r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
	})
	r2 := be.runner(be.admin, "runner2", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}}
		r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
	})
	pr := be.openMine()
	now := be.clockNow()

	// Audit 1 runs on runner2 (r2) and saves a warm session.
	a1, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID})
	if err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	w1 := be.env.poll(be.admin, r2, RunnerPoll{})
	if w1.Job == nil {
		t.Fatal("expected runner2 to claim audit 1")
	}
	warmRes, _ := json.Marshal(map[string]any{
		"answer":       "Clean.",
		"structured":   map[string]any{"summary": "Clean.", "findings": []any{}},
		"warm_session": "sess-runner2-1",
		"warm_until":   now.Add(20 * time.Minute).UnixMilli(),
	})
	if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, w1.Job.ID, RunnerFinish{State: "done", Result: warmRes}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	_ = a1

	// Audit 2 is a warm follow-up: must pin to runner2 (r2), NOT runner1 (r1).
	if _, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if wRunner1 := be.env.poll(be.admin, r1, RunnerPoll{}); wRunner1.Job != nil {
		t.Fatalf("runner1 claimed warm-resume job pinned to runner2: %+v", wRunner1.Job)
	}
	wRunner2 := be.env.poll(be.admin, r2, RunnerPoll{})
	if wRunner2.Job == nil {
		t.Fatal("expected runner2 to claim its pinned warm-resume job")
	}
	var j2 AgentJob
	if err := json.Unmarshal(wRunner2.Job.Input, &j2); err != nil {
		t.Fatal(err)
	}
	if j2.ResumeSession != "sess-runner2-1" {
		t.Fatalf("audit 2 ResumeSession = %q, want sess-runner2-1", j2.ResumeSession)
	}
	if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, wRunner2.Job.ID, RunnerFinish{State: "done", Result: warmRes}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()

	// Mark runner2 offline (last_seen_at > runnerOnlineWindow ago): audit 3 must fall
	// back to unpinned so runner1 can claim it without deadlocking.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ? WHERE name = 'runner2'`, now.Add(-10*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	wFallback := be.env.poll(be.admin, r1, RunnerPoll{})
	if wFallback.Job == nil {
		t.Fatal("expected runner1 to claim audit 3 once runner2 went offline")
	}
}

// TestCursorYieldPreservesCandOKWaiverAndTargetC verifies audit #6745.1:
// advanceAuditNow honors cursorYieldAction's exact Target B candidate/waiver
// and Target C gateway-retry intent without falling through into an
// unconstrained tryLocalAuditFallback.
func TestCursorYieldPreservesCandOKWaiverAndTargetC(t *testing.T) {
	t.Run("Target C does not hijack into ahead-of-pace local pool below hard hold", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		gw := be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit}
		})
		box := be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
		})
		pr := be.openMine()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET agent = 'codex-gpt-5' WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		now := be.clockNow()
		seedCursorQuotaSample(t, be.s, be.admin, now.Add(24*24*time.Hour), 60.0)
		// 12 pts ahead of even pace: localPoolPaceFor.ahead == true, below poolQuotaHoldFor's 15-pt hold.
		seedMeteredPoolSample(t, be.s, be.admin, QuotaPoolClaude, now, 0.50, 62.0)
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'pr', 'oldhead', ?, 'done', 'cursor/grok-4.7-medium', ?, ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now.UnixMilli()-3600_000, now.UnixMilli()-3600_000); err != nil {
			t.Fatal(err)
		}

		a, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID, authorModel: "codex-gpt-5"})
		if err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		wGW := be.env.poll(be.admin, gw, RunnerPoll{})
		if wGW.Job == nil {
			t.Fatal("expected gateway job")
		}
		failRes, _ := json.Marshal(map[string]any{"gateway_error": "rate_limit"})
		if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, wGW.Job.ID, RunnerFinish{State: "failed", Result: failRes, Error: "rate limited"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		if wLocal := be.env.poll(be.admin, box, RunnerPoll{}); wLocal.Job != nil {
			t.Fatalf("Target C hijacked gateway retry into local pool: %+v", wLocal.Job)
		}
		got, err := be.s.GetAudit(be.ctx, be.admin, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != AuditQueued || got.Retries != 1 {
			t.Fatalf("audit = status:%s retries:%d attempts:%+v, want queued retries=1", got.Status, got.Retries, got.Attempts)
		}
	})

	t.Run("Target B keeps behind-pace local candidate over on-pace fresh-family pool for warm Cursor", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		gw := be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit}
		})
		box := be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}, {Name: "antigravity"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
		})
		pr := be.openMine()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET agent = 'codex-gpt-5' WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		now := be.clockNow()
		seedCursorQuotaSample(t, be.s, be.admin, now.Add(24*24*time.Hour), 60.0)
		// Antigravity Gemini is behind pace (10%/50%) though already seen; Claude is on pace (50%/50%) and fresh.
		seedMeteredPoolSample(t, be.s, be.admin, QuotaPoolAntigravityGemini, now, 0.50, 10.0)
		seedMeteredPoolSample(t, be.s, be.admin, QuotaPoolClaude, now, 0.50, 50.0)
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'pr', 'oldhead1', ?, 'done', 'antigravity/gemini-4-neon-high', ?, ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now.UnixMilli()-7200_000, now.UnixMilli()-7200_000); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at, warm_session, warm_until)
			VALUES (?, ?, ?, 'pr', 'oldhead2', ?, 'done', 'cursor/grok-4.7-medium', ?, ?, '', ?, ?, 'sess-warm-behind', ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now.UnixMilli()-120_000, now.UnixMilli()-60_000, now.Add(15*time.Minute).UnixMilli()); err != nil {
			t.Fatal(err)
		}

		if _, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID, authorModel: "codex-gpt-5"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		wGW := be.env.poll(be.admin, gw, RunnerPoll{})
		if wGW.Job == nil {
			t.Fatal("expected gateway job")
		}
		failRes, _ := json.Marshal(map[string]any{"gateway_error": "rate_limit"})
		if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, wGW.Job.ID, RunnerFinish{State: "failed", Result: failRes, Error: "rate limited"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		wLocal := be.env.poll(be.admin, box, RunnerPoll{})
		if wLocal.Job == nil {
			t.Fatal("expected behind-pace antigravity job")
		}
		var jLocal AgentJob
		if err := json.Unmarshal(wLocal.Job.Input, &jLocal); err != nil {
			t.Fatal(err)
		}
		if jLocal.CLI != assessorCLI || jLocal.Model != assessorModel {
			t.Fatalf("dispatched %s/%s, want behind-pace %s/%s selected by Target B", jLocal.CLI, jLocal.Model, assessorCLI, assessorModel)
		}
	})

	t.Run("Target B under PoolPaceOnPace cold repeat does not apply priorGatewayWaiver to author-excluded Claude", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		gw := be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit}
		})
		box := be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}, {Name: "antigravity"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
		})
		pr := be.openMine()
		// PR is Claude-authored (default bsPR agent is Claude Code).
		now := be.clockNow()
		// Cursor is on pace (50% used at 50% elapsed).
		seedCursorQuotaSample(t, be.s, be.admin, now.Add(15*24*time.Hour), 50.0)
		// Claude has higher headroom (10%/50%) than Antigravity (45%/50%), so if
		// priorGatewayWaiver leaked into Target B, author-excluded Claude would win.
		seedMeteredPoolSample(t, be.s, be.admin, QuotaPoolClaude, now, 0.50, 10.0)
		seedMeteredPoolSample(t, be.s, be.admin, QuotaPoolAntigravityGemini, now, 0.50, 45.0)
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'pr', 'oldhead', ?, 'done', 'cursor/grok-4.7-medium', ?, ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now.UnixMilli()-3600_000, now.UnixMilli()-3600_000); err != nil {
			t.Fatal(err)
		}

		if _, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID, authorModel: "claude-opus-5-5"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		wGW := be.env.poll(be.admin, gw, RunnerPoll{})
		if wGW.Job == nil {
			t.Fatal("expected gateway job")
		}
		// no_model_at_bar creates a non-empty priorGatewayWaiver on standalone PR audits.
		failRes, _ := json.Marshal(map[string]any{"gateway_error": gatewayNoModelAtBar})
		if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, wGW.Job.ID, RunnerFinish{State: "failed", Result: failRes, Error: "no model at bar"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		// First round-0 no_model_at_bar with soft prior-family exclude retries gateway once without soft exclude.
		if wGW2 := be.env.poll(be.admin, gw, RunnerPoll{}); wGW2.Job != nil {
			if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, wGW2.Job.ID, RunnerFinish{State: "failed", Result: failRes, Error: "no model at bar"}); err != nil {
				t.Fatal(err)
			}
			be.s.Wait()
		}

		wLocal := be.env.poll(be.admin, box, RunnerPoll{})
		if wLocal.Job == nil {
			t.Fatal("expected cross-family antigravity job")
		}
		var jLocal AgentJob
		if err := json.Unmarshal(wLocal.Job.Input, &jLocal); err != nil {
			t.Fatal(err)
		}
		if jLocal.CLI != assessorCLI || jLocal.Model != assessorModel {
			t.Fatalf("cold-repeat Target B dispatched %s/%s, want cross-family %s/%s (not author-excluded claude)",
				jLocal.CLI, jLocal.Model, assessorCLI, assessorModel)
		}
	})
}

// TestCursorYieldSkipsIntermediateIneligibleSlots verifies audit #6745.2:
// Target A jumps directly to the chosen runnable slot (never landing on
// intermediate author-excluded/rejected slots), and Target C ends the chain
// without dispatching trailing ineligible slots.
func TestCursorYieldSkipsIntermediateIneligibleSlots(t *testing.T) {
	t.Run("Target C does not advance into trailing author-excluded claude/sonnet slot", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		allow := true
		if _, err := be.s.SetAuditModelSettings(be.ctx, be.admin, AuditModelSettingsInput{AllowClaudeSonnet: &allow}); err != nil {
			t.Fatal(err)
		}
		gw := be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit}
		})
		box := be.runner(be.admin, "curclaude", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
		})
		pr := be.openMine()
		now := be.clockNow()
		seedCursorQuotaSample(t, be.s, be.admin, now.Add(24*24*time.Hour), 60.0)
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'pr', 'oldhead', ?, 'done', 'cursor/grok-4.7-medium', ?, ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now.UnixMilli()-3600_000, now.UnixMilli()-3600_000); err != nil {
			t.Fatal(err)
		}

		a, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID, authorModel: "claude-opus-5-5"})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(a.Models, []string{"gateway/audit", "cursor/grok-4.7-medium", "claude/sonnet"}) {
			t.Fatalf("routed chain = %v, want [gateway/audit cursor/grok-4.7-medium claude/sonnet]", a.Models)
		}
		be.s.Wait()
		wGW := be.env.poll(be.admin, gw, RunnerPoll{})
		if wGW.Job == nil {
			t.Fatal("expected gateway job")
		}
		failRes, _ := json.Marshal(map[string]any{"gateway_error": "rate_limit"})
		if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, wGW.Job.ID, RunnerFinish{State: "failed", Result: failRes, Error: "rate limited"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		if wBad := be.env.poll(be.admin, box, RunnerPoll{}); wBad.Job != nil {
			t.Fatalf("Target C dispatched trailing author-excluded slot instead of retrying gateway: %+v", wBad.Job)
		}
		got, err := be.s.GetAudit(be.ctx, be.admin, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != AuditQueued || got.Retries != 1 {
			t.Fatalf("audit = status:%s retries:%d attempts:%+v, want queued retries=1", got.Status, got.Retries, got.Attempts)
		}
	})

	t.Run("Target A jumps over intermediate author-excluded claude/sonnet to gateway/audit", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		allow := true
		if _, err := be.s.SetAuditModelSettings(be.ctx, be.admin, AuditModelSettingsInput{AllowClaudeSonnet: &allow}); err != nil {
			t.Fatal(err)
		}
		gw := be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit}
		})
		box := be.runner(be.admin, "curclaude", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
		})
		pr := be.openMine()
		now := be.clockNow()
		// Seed a queued default audit with [cursor/grok-4.7-medium, claude/sonnet, gateway/audit]
		// whose Cursor pool has become PoolPaceAhead before Slot 0 dispatches.
		seedCursorQuotaSample(t, be.s, be.admin, now.Add(24*24*time.Hour), 60.0)
		modelsJSON, _ := json.Marshal([]AgentModel{
			{CLI: "cursor", Model: "grok-4.7-medium"},
			claudeSonnetAuditModel,
			{CLI: GatewayCLI, Model: gatewayAuditModel},
		})
		res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, base, pr_id, status, models, slot, instructions, prompt, owner_id, purpose, weakest, author_model, created_at)
			VALUES (?, ?, ?, 'pr', 'head1', 'main', ?, 'queued', ?, 0, ?, 'Review this pull request.', ?, '', ?, 'claude-opus-5-5', ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, string(modelsJSON), DefaultAuditInstructions, be.admin.User.ID, reviewFloorBar, now.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()

		be.s.advanceAudit(be.ctx, id)
		be.s.Wait()

		if wBad := be.env.poll(be.admin, box, RunnerPoll{}); wBad.Job != nil {
			t.Fatalf("Target A dispatched intermediate author-excluded slot: %+v", wBad.Job)
		}
		wGW := be.env.poll(be.admin, gw, RunnerPoll{})
		if wGW.Job == nil {
			t.Fatal("expected Target A to jump directly to gateway/audit at Slot 2")
		}
		var jGW AgentJob
		if err := json.Unmarshal(wGW.Job.Input, &jGW); err != nil {
			t.Fatal(err)
		}
		if jGW.CLI != GatewayCLI {
			t.Fatalf("job CLI = %q, want %q", jGW.CLI, GatewayCLI)
		}
	})
}

// TestChainedLocalFallbackAfterAntigravityFailure verifies audit #6745.3:
// when pickLocalAuditFallbackRanked selects an Antigravity candidate ahead of
// claude/sonnet and that Antigravity job fails (spent or error), settleAuditMode
// and endsAtLocalAfterGW still chain to untried healthy claude/sonnet.
func TestChainedLocalFallbackAfterAntigravityFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		errText  string
		wantNext string
	}{
		{"antigravity gemini spent chains to claude/sonnet", "out of usage", "claude/sonnet"},
		{"antigravity gemini error chains to claude/sonnet", "model crashed", "claude/sonnet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := newBabysitEnv(t)
			taskGateway(t, be.s)
			gw := be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
				r.Features = []string{FeatureAudit, FeatureGatewayAudit}
			})
			box := be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
				r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}, {Name: "antigravity"}}
				r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
			})
			pr := be.openMine()
			if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET agent = 'codex-gpt-5' WHERE id = ?`, pr.ID); err != nil {
				t.Fatal(err)
			}
			now := be.clockNow()
			seedCursorQuotaSample(t, be.s, be.admin, now.Add(24*24*time.Hour), 60.0)
			seedMeteredPoolSample(t, be.s, be.admin, QuotaPoolClaude, now, 0.50, 48.0)
			seedMeteredPoolSample(t, be.s, be.admin, QuotaPoolAntigravityGemini, now, 0.50, 10.0)
			if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
					project_id, forge_id, repo, target, ref, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at)
				VALUES (?, ?, ?, 'pr', 'oldhead', ?, 'done', 'claude/sonnet', ?, ?, '', ?, ?)`,
				be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now.UnixMilli()-3600_000, now.UnixMilli()-3600_000); err != nil {
				t.Fatal(err)
			}

			a, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID, authorModel: "codex-gpt-5"})
			if err != nil {
				t.Fatal(err)
			}
			be.s.Wait()
			wGW := be.env.poll(be.admin, gw, RunnerPoll{})
			if wGW.Job == nil {
				t.Fatal("expected gateway job")
			}
			failRes, _ := json.Marshal(map[string]any{"gateway_error": "rate_limit"})
			if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, wGW.Job.ID, RunnerFinish{State: "failed", Result: failRes, Error: "rate limited"}); err != nil {
				t.Fatal(err)
			}
			be.s.Wait()

			wAG := be.env.poll(be.admin, box, RunnerPoll{})
			if wAG.Job == nil {
				t.Fatal("expected antigravity/gemini job")
			}
			var jAG AgentJob
			if err := json.Unmarshal(wAG.Job.Input, &jAG); err != nil {
				t.Fatal(err)
			}
			if jAG.CLI != assessorCLI || jAG.Model != assessorModel {
				t.Fatalf("first local fallback = %s/%s, want %s/%s", jAG.CLI, jAG.Model, assessorCLI, assessorModel)
			}
			if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, wAG.Job.ID, RunnerFinish{State: "failed", Error: tc.errText}); err != nil {
				t.Fatal(err)
			}
			be.s.Wait()

			wNext := be.env.poll(be.admin, box, RunnerPoll{})
			if wNext.Job == nil {
				got, _ := be.s.GetAudit(be.ctx, be.admin, a.ID)
				t.Fatalf("expected chained fallback to %s after antigravity failure; audit status=%s attempts=%+v", tc.wantNext, got.Status, got.Attempts)
			}
			var jNext AgentJob
			if err := json.Unmarshal(wNext.Job.Input, &jNext); err != nil {
				t.Fatal(err)
			}
			if gotModel := jNext.CLI + "/" + jNext.Model; gotModel != tc.wantNext {
				t.Fatalf("chained fallback = %q, want %q", gotModel, tc.wantNext)
			}
		})
	}

	t.Run("antigravity sonnet chosen first chains to untried claude/sonnet when spent", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		gw := be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit}
		})
		box := be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}, {Name: "antigravity"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
		})
		pr := be.openMine()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET agent = 'codex-gpt-5' WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		now := be.clockNow()
		seedCursorQuotaSample(t, be.s, be.admin, now.Add(24*24*time.Hour), 60.0)
		// Antigravity 3P is behind pace (10%/50%); Claude is on pace (48%/50%);
		// Antigravity Gemini is ahead of pace (68%/50%) and already seen.
		seedMeteredPoolSample(t, be.s, be.admin, QuotaPoolAntigravity3P, now, 0.50, 10.0)
		seedMeteredPoolSample(t, be.s, be.admin, QuotaPoolClaude, now, 0.50, 48.0)
		seedMeteredPoolSample(t, be.s, be.admin, QuotaPoolAntigravityGemini, now, 0.50, 68.0)
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'pr', 'oldhead', ?, 'done', 'antigravity/gemini-4-neon-high', ?, ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now.UnixMilli()-3600_000, now.UnixMilli()-3600_000); err != nil {
			t.Fatal(err)
		}

		a, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID, authorModel: "codex-gpt-5"})
		if err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		wGW := be.env.poll(be.admin, gw, RunnerPoll{})
		if wGW.Job == nil {
			t.Fatal("expected gateway job")
		}
		failRes, _ := json.Marshal(map[string]any{"gateway_error": "rate_limit"})
		if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, wGW.Job.ID, RunnerFinish{State: "failed", Result: failRes, Error: "rate limited"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		wAG := be.env.poll(be.admin, box, RunnerPoll{})
		if wAG.Job == nil {
			t.Fatal("expected antigravity/claude-sonnet job")
		}
		var jAG AgentJob
		if err := json.Unmarshal(wAG.Job.Input, &jAG); err != nil {
			t.Fatal(err)
		}
		if !isAntigravitySonnetModel(AgentModel{CLI: jAG.CLI, Model: jAG.Model}) {
			t.Fatalf("first local fallback = %s/%s, want antigravity/claude-sonnet-*", jAG.CLI, jAG.Model)
		}
		if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, wAG.Job.ID, RunnerFinish{State: "failed", Error: "out of usage"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		wNext := be.env.poll(be.admin, box, RunnerPoll{})
		if wNext.Job == nil {
			got, _ := be.s.GetAudit(be.ctx, be.admin, a.ID)
			t.Fatalf("expected chained fallback to claude/sonnet; audit status=%s attempts=%+v", got.Status, got.Attempts)
		}
		var jNext AgentJob
		if err := json.Unmarshal(wNext.Job.Input, &jNext); err != nil {
			t.Fatal(err)
		}
		if jNext.CLI != claudeCLI || jNext.Model != "sonnet" {
			t.Fatalf("chained fallback = %s/%s, want claude/sonnet", jNext.CLI, jNext.Model)
		}
	})
}

// TestWarmResumePinUnpinsOnOfflineDrainAndDelete verifies audit #6745.4:
// pinned warm-resume audit jobs do not strand when the pinned runner goes
// offline, is draining, or is removed.
func TestWarmResumePinUnpinsOnOfflineDrainAndDelete(t *testing.T) {
	setupWarmOnR2 := func(t *testing.T) (*bsEnv, *Runner, *Runner, *PullRequest) {
		t.Helper()
		be := newBabysitEnv(t)
		r1 := be.runner(be.admin, "runner1", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
		})
		r2 := be.runner(be.admin, "runner2", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
		})
		pr := be.openMine()
		now := be.clockNow()
		if _, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		w1 := be.env.poll(be.admin, r2, RunnerPoll{})
		if w1.Job == nil {
			t.Fatal("expected runner2 to claim audit 1")
		}
		warmRes, _ := json.Marshal(map[string]any{
			"answer":       "Clean.",
			"structured":   map[string]any{"summary": "Clean.", "findings": []any{}},
			"warm_session": "sess-r2-pin",
			"warm_until":   now.Add(20 * time.Minute).UnixMilli(),
		})
		if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, w1.Job.ID, RunnerFinish{State: "done", Result: warmRes}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		return be, r1, r2, pr
	}

	t.Run("pinned job unpins when runner goes offline after enqueue", func(t *testing.T) {
		be, r1, _, pr := setupWarmOnR2(t)
		now := be.clockNow()
		if _, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		// Initially pinned to runner2, so runner1 cannot claim it yet.
		if w := be.env.poll(be.admin, r1, RunnerPoll{}); w.Job != nil {
			t.Fatalf("runner1 claimed job while runner2 was still online: %+v", w.Job)
		}
		// Mark runner2 offline, then run CheckRunners + CheckAudits.
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ? WHERE name = 'runner2'`, now.Add(-10*time.Minute).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		be.s.CheckRunners(be.ctx)
		be.s.CheckAudits(be.ctx)
		w := be.env.poll(be.admin, r1, RunnerPoll{})
		if w.Job == nil {
			t.Fatal("expected runner1 to claim unpinned job after runner2 went offline")
		}
	})

	t.Run("draining runner is not pinned to", func(t *testing.T) {
		be, r1, r2, pr := setupWarmOnR2(t)
		zero := 0
		be.env.poll(be.admin, r2, RunnerPoll{Free: &zero, Lanes: []string{}, Capacity: &RunnerCapacity{Level: "calm", DrainingFor: "upgrade"}})
		if _, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		w := be.env.poll(be.admin, r1, RunnerPoll{})
		if w.Job == nil {
			t.Fatal("expected runner1 to claim audit when runner2 is draining for upgrade")
		}
	})

	t.Run("deleting pinned runner unpins queued audit instead of cancelling it", func(t *testing.T) {
		be, r1, r2, pr := setupWarmOnR2(t)
		a2, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID})
		if err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if err := be.s.DeleteRunner(be.ctx, be.admin, r2.ID); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		got, err := be.s.GetAudit(be.ctx, be.admin, a2.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status == AuditCancelled {
			t.Fatalf("audit was cancelled when pinned runner was deleted: %+v", got)
		}
		w := be.env.poll(be.admin, r1, RunnerPoll{})
		if w.Job == nil {
			t.Fatal("expected runner1 to claim audit after pinned runner2 was deleted")
		}
	})
}

// TestCursorYieldTreatsOfflineRunnerWarmLeaseAsCold verifies audit #6745.5:
// an unexpired warm Cursor lease whose owning runner is offline is treated as
// cold by cursorYieldAction so it yields to an on-pace local fallback instead
// of dispatching a cold Cursor run on another runner.
func TestCursorYieldTreatsOfflineRunnerWarmLeaseAsCold(t *testing.T) {
	t.Run("offline", func(t *testing.T) { testCursorYieldColdWarmLease(t, false) })
	// Audit #6821.3: a removed runner leaves the job's runner_id NULL.
	t.Run("removed", func(t *testing.T) { testCursorYieldColdWarmLease(t, true) })
}

func testCursorYieldColdWarmLease(t *testing.T, removed bool) {
	be := newBabysitEnv(t)
	taskGateway(t, be.s)
	gw := be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
		r.Features = []string{FeatureAudit, FeatureGatewayAudit}
	})
	r1 := be.runner(be.admin, "runner1", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "antigravity"}}
		r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
	})
	r2 := be.runner(be.admin, "runner2", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}}
		r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
	})
	pr := be.openMine()
	now := be.clockNow()

	// Audit 1 runs on runner2 and saves a warm Cursor session.
	if _, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	w1 := be.env.poll(be.admin, r2, RunnerPoll{})
	if w1.Job == nil {
		t.Fatal("expected runner2 to claim audit 1")
	}
	warmRes, _ := json.Marshal(map[string]any{
		"answer":       "Clean.",
		"structured":   map[string]any{"summary": "Clean.", "findings": []any{}},
		"warm_session": "sess-offline-r2",
		"warm_until":   now.Add(20 * time.Minute).UnixMilli(),
	})
	if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, w1.Job.ID, RunnerFinish{State: "done", Result: warmRes}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()

	// Lose runner2; set Cursor PoolPaceAhead (<85%) and Antigravity on pace (50%/50%).
	if removed {
		if err := be.s.DeleteRunner(be.ctx, be.admin, r2.ID); err != nil {
			t.Fatal(err)
		}
	} else if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ? WHERE name = 'runner2'`, now.Add(-10*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	seedCursorQuotaSample(t, be.s, be.admin, now.Add(24*24*time.Hour), 60.0)
	seedMeteredPoolSample(t, be.s, be.admin, QuotaPoolAntigravityGemini, now, 0.50, 50.0)

	// Audit 2: gateway fails with rate_limit; because runner2 is offline, the
	// Cursor lease is cold and must yield to on-pace antigravity on runner1.
	if _, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	wGW := be.env.poll(be.admin, gw, RunnerPoll{})
	if wGW.Job == nil {
		t.Fatal("expected gateway job")
	}
	failRes, _ := json.Marshal(map[string]any{"gateway_error": "rate_limit"})
	if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, wGW.Job.ID, RunnerFinish{State: "failed", Result: failRes, Error: "rate limited"}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()

	wLocal := be.env.poll(be.admin, r1, RunnerPoll{})
	if wLocal.Job == nil {
		t.Fatal("expected runner1 to receive yielded antigravity job")
	}
	var jLocal AgentJob
	if err := json.Unmarshal(wLocal.Job.Input, &jLocal); err != nil {
		t.Fatal(err)
	}
	if jLocal.CLI != assessorCLI || jLocal.Model != assessorModel {
		t.Fatalf("dispatched %s/%s, want yielded %s/%s (not cold cursor)", jLocal.CLI, jLocal.Model, assessorCLI, assessorModel)
	}
}

// TestLocalPoolPaceFiveHourTightWithoutSevenDay verifies audit #6745.6:
// localPoolPaceFor reports ahead=true when the five-hour window is tight
// (>=80%) even when no seven-day reading is present.
func TestLocalPoolPaceFiveHourTightWithoutSevenDay(t *testing.T) {
	be := newBabysitEnv(t)
	now := be.clockNow()
	if err := be.s.RecordQuota(be.ctx, be.admin, UsageQuotaInput{
		Machine:  "box",
		Pool:     QuotaPoolAntigravityGemini,
		Session:  "test-5h-tight",
		FiveHour: &QuotaWindow{Percent: 85, ResetsAt: now.Add(2 * time.Hour).UnixMilli()},
	}); err != nil {
		t.Fatal(err)
	}
	lp := be.s.localPoolPaceFor(be.ctx, be.admin.User.ID, antigravityAuditModel, now)
	if !lp.known || !lp.ahead || lp.behind {
		t.Fatalf("five-hour 85%% without seven_day = %+v, want known=true ahead=true behind=false", lp)
	}

	if err := be.s.RecordQuota(be.ctx, be.admin, UsageQuotaInput{
		Machine:  "box",
		Pool:     QuotaPoolClaude,
		Session:  "test-5h-ok",
		FiveHour: &QuotaWindow{Percent: 50, ResetsAt: now.Add(2 * time.Hour).UnixMilli()},
	}); err != nil {
		t.Fatal(err)
	}
	lpOK := be.s.localPoolPaceFor(be.ctx, be.admin.User.ID, claudeSonnetAuditModel, now)
	if lpOK.known || lpOK.ahead || lpOK.behind {
		t.Fatalf("five-hour 50%% without seven_day = %+v, want zero localPoolPace", lpOK)
	}
}

// TestCursorYieldPassesOverTrailingGatewayThatCannotRun verifies audit
// #6821.1: a gateway/audit slot after Cursor whose runner is offline gives the
// yield nowhere to go, so it doesn't keep an ahead-of-pace Cursor slot from a
// local fallback.
func TestCursorYieldPassesOverTrailingGatewayThatCannotRun(t *testing.T) {
	be := newBabysitEnv(t)
	taskGateway(t, be.s)
	gw := be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
		r.Features = []string{FeatureAudit, FeatureGatewayAudit}
	})
	box := be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}, {Name: "antigravity"}}
		r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
	})
	pr := be.openMine()
	now := be.clockNow()
	seedCursorQuotaSample(t, be.s, be.admin, now.Add(24*24*time.Hour), 60.0)
	// Take the gateway runner offline so routeAuditChain leaves the chain as
	// [cursor/grok-4.7-medium, gateway/audit] and Target A cannot advance to
	// Slot 1.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET online = 0, last_seen_at = ? WHERE id = ?`, now.Add(-10*time.Minute).UnixMilli(), gw.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID, authorModel: "codex-gpt-5"}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()

	w := be.env.poll(be.admin, box, RunnerPoll{})
	if w.Job == nil {
		t.Fatal("expected a yielded local job")
	}
	var j AgentJob
	if err := json.Unmarshal(w.Job.Input, &j); err != nil {
		t.Fatal(err)
	}
	if j.CLI == "cursor" {
		t.Fatalf("dispatched %s/%s, want a local fallback in place of ahead-of-pace Cursor", j.CLI, j.Model)
	}
}

// TestYieldedCursorIsAskedWhenSubstituteFails verifies audit #6821.2: a yield
// prefers another model, so an audit goes back to the Cursor slot it yielded
// rather than end without asking it.
func TestYieldedCursorIsAskedWhenSubstituteFails(t *testing.T) {
	for _, tc := range []struct{ name, jobErr string }{
		{"spent", "out of usage"},
		{"error", "model crashed"},
		{"timeout", "the model timed out"},
		{"untaken", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := newBabysitEnv(t)
			box := be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
				r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
				r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
			})
			pr := be.openMine()
			seedCursorQuotaSample(t, be.s, be.admin, be.clockNow().Add(24*24*time.Hour), 60.0)

			a, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID, authorModel: "codex-gpt-5"})
			if err != nil {
				t.Fatal(err)
			}
			be.s.Wait()
			if tc.jobErr == "" {
				// No runner takes the substitute's job.
				be.setClock(be.clockNow().Add(auditRunnerWait + time.Minute))
				zero := 0
				be.env.poll(be.admin, box, RunnerPoll{Free: &zero, Lanes: []string{}}) // still online
				be.s.CheckAudits(be.ctx)
			} else {
				w := be.env.poll(be.admin, box, RunnerPoll{})
				if w.Job == nil {
					t.Fatal("expected the yielded claude job")
				}
				var j AgentJob
				if err := json.Unmarshal(w.Job.Input, &j); err != nil {
					t.Fatal(err)
				}
				if j.CLI != claudeCLI {
					t.Fatalf("dispatched %s/%s, want the yielded claude slot", j.CLI, j.Model)
				}
				if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, w.Job.ID, RunnerFinish{State: "failed", Error: tc.jobErr}); err != nil {
					t.Fatal(err)
				}
			}
			be.s.Wait()

			w := be.env.poll(be.admin, box, RunnerPoll{})
			if w.Job == nil {
				got, _ := be.s.GetAudit(be.ctx, be.admin, a.ID)
				t.Fatalf("no Cursor job after the substitute failed: status=%s attempts=%+v", got.Status, got.Attempts)
			}
			var j AgentJob
			if err := json.Unmarshal(w.Job.Input, &j); err != nil {
				t.Fatal(err)
			}
			if j.CLI != "cursor" {
				t.Fatalf("dispatched %s/%s, want the recalled cursor slot", j.CLI, j.Model)
			}
		})
	}
}

// TestYieldedSubstituteDoesNotDecideCursorFailure verifies audit #6926.1: a
// substitute that hit its limit or answered out of form leaves the audit to
// end on the yielded Cursor slot's own failure, with no Cursor limit counted,
// and a pull request's own audit still owed its rerun (#6953.1).
func TestYieldedSubstituteDoesNotDecideCursorFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		sub  RunnerFinish
	}{
		{"spent", RunnerFinish{State: "failed", Error: "You've hit your limit"}},
		{"unreadable", RunnerFinish{State: "done", Result: json.RawMessage(`{"answer":"not the findings form"}`)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := newBabysitEnv(t)
			box := be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
				r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
				r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
			})
			pr := be.openMine()
			seedCursorQuotaSample(t, be.s, be.admin, be.clockNow().Add(24*24*time.Hour), 60.0)

			a, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID, authorModel: "codex-gpt-5",
				requestKey: fmt.Sprintf("pr-audit:%d:%s", pr.ID, pr.HeadSHA)})
			if err != nil {
				t.Fatal(err)
			}
			finish := func(cli string, f RunnerFinish) {
				t.Helper()
				be.s.Wait()
				w := be.env.poll(be.admin, box, RunnerPoll{})
				if w.Job == nil {
					got, _ := be.s.GetAudit(be.ctx, be.admin, a.ID)
					t.Fatalf("no %s job: status=%s attempts=%+v", cli, got.Status, got.Attempts)
				}
				var j AgentJob
				if err := json.Unmarshal(w.Job.Input, &j); err != nil {
					t.Fatal(err)
				}
				if j.CLI != cli {
					t.Fatalf("dispatched %s/%s, want %s", j.CLI, j.Model, cli)
				}
				if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, w.Job.ID, f); err != nil {
					t.Fatal(err)
				}
				be.s.Wait()
			}
			finish(claudeCLI, tc.sub)
			crash := RunnerFinish{State: "failed", Error: "model crashed"}
			finish("cursor", crash)

			got, err := be.s.GetAudit(be.ctx, be.admin, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			// A pull request's own audit runs its whole chain once more.
			if got.Status != AuditQueued || got.Retries != 1 {
				t.Fatalf("audit = %s retries=%d attempts=%+v, want queued for its rerun", got.Status, got.Retries, got.Attempts)
			}
			be.setClock(be.clockNow().Add(auditRetryStep + time.Minute))
			be.env.poll(be.admin, box, RunnerPoll{Free: new(int), Lanes: []string{}}) // still online
			be.s.CheckAudits(be.ctx)
			// The substitute that already failed isn't asked again.
			finish("cursor", crash)
			if got, err = be.s.GetAudit(be.ctx, be.admin, a.ID); err != nil {
				t.Fatal(err)
			}
			if got.Status != AuditFailed || !strings.Contains(got.Error, "model crashed") {
				t.Fatalf("audit = %s error=%q attempts=%+v, want failed on Cursor's crash", got.Status, got.Error, got.Attempts)
			}
			events, err := be.s.loadCursorAuditEvents(be.ctx, be.admin.User.ID, 0, be.clockNow().UnixMilli())
			if err != nil {
				t.Fatal(err)
			}
			if slices.ContainsFunc(events, func(e cursorAuditEvent) bool { return e.spent }) {
				t.Fatalf("a Cursor crash counted as a usage limit: %+v", events)
			}
		})
	}
}

// TestLimitedAuditCountsCursorSpentOnlyFromItsAttempts: an audit that ended
// limited on another model's usage limit says nothing of Cursor's pool when
// its Cursor attempt failed some other way (audit #6926.1).
func TestLimitedAuditCountsCursorSpentOnlyFromItsAttempts(t *testing.T) {
	be := newBabysitEnv(t)
	uid := be.admin.User.ID
	at := be.clockNow()
	insertCursorTestAudit(t, be.shipEnv, uid, AuditLimited, "cursor/grok-4.7-medium", 0, []AuditAttempt{
		{Model: "gateway/audit", Outcome: "spent", At: at.UnixMilli()},
		{Model: "cursor/grok-4.7-medium", Outcome: "error", At: at.UnixMilli()},
	}, at)
	events, err := be.s.loadCursorAuditEvents(be.ctx, uid, 0, at.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatalf("events = %+v, want none", events)
	}
}

// TestConfiguredAntigravityEntryDoesNotChainOn verifies audit #6821.4: only an
// Antigravity entry Waypoint appended after a spent Claude slot chains on; one
// an admin's chain names gets no model the chain leaves out.
func TestConfiguredAntigravityEntryDoesNotChainOn(t *testing.T) {
	be := newBabysitEnv(t)
	be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude"}, {Name: "antigravity"}}
		r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
	})
	pr := be.openMine()
	a := &CodeAudit{
		PRID: &pr.ID, ownerID: be.admin.User.ID, projectID: be.p.ID, forgeID: pr.ForgeID, Repo: pr.Repo,
		explicitModels: true,
		chain:          []AgentModel{claudeSonnetAuditModel, antigravityAuditModel},
		Attempts:       []AuditAttempt{{Model: "claude/sonnet", Outcome: "spent"}, {Model: auditModelName(antigravityAuditModel), Outcome: "error"}},
	}
	cand := antigravitySonnetAuditModel
	if be.s.localAuditFallbackModelAllowed(be.ctx, a, nil, "", cand) {
		t.Fatal("a chain naming antigravity/gemini gained a model it doesn't name")
	}
	a.Attempts[0].FellBackTo = auditModelName(antigravityAuditModel)
	a.explicitModels = false
	a.Models = []string{"claude/sonnet", auditModelName(antigravityAuditModel)}
	if !be.s.localAuditFallbackModelAllowed(be.ctx, a, nil, "", cand) {
		t.Fatal("an appended antigravity fallback must still chain on after a spent claude slot")
	}
}
