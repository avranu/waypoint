package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

func insertCursorTestAudit(t *testing.T, se *shipEnv, ownerID int64, status, model string, weightedIn int64, attempts []AuditAttempt, at time.Time) {
	t.Helper()
	tok := "{}"
	if weightedIn > 0 {
		// input weight = 1.0, so {"input": weightedIn} yields exact weighted tokens.
		tok = fmt.Sprintf(`{"input":%d}`, weightedIn)
	}
	attJSON := "[]"
	if len(attempts) > 0 {
		b, err := json.Marshal(attempts)
		if err != nil {
			t.Fatal(err)
		}
		attJSON = string(b)
	}
	ms := at.UnixMilli()
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO code_audits(
		project_id, forge_id, repo, target, ref, title, status, model, tokens, attempts, owner_id, created_at, finished_at
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		se.p.ID, se.f.ID, "me/app", "pr", "abc", "audit", status, model, tok, attJSON, ownerID, ms, ms); err != nil {
		t.Fatalf("insert code_audit: %v", err)
	}
}

func TestCursorQuotaPoolRegistrationAndMonthlyOverview(t *testing.T) {
	e := newAnalyticsEnv(t)
	if !knownQuotaPool(QuotaPoolCursor) {
		t.Fatalf("QuotaPoolCursor %q not in knownQuotaPool", QuotaPoolCursor)
	}
	if got := quotaPoolLabel(QuotaPoolCursor); got != "Cursor · Auto / Grok" {
		t.Fatalf("quotaPoolLabel(cursor) = %q, want %q", got, "Cursor · Auto / Grok")
	}
	if !modelInQuotaPool("cursor/grok-4.7-high", QuotaPoolCursor) ||
		!modelInQuotaPool("grok-4.7-medium", QuotaPoolCursor) ||
		modelInQuotaPool("claude-sonnet-5-5", QuotaPoolCursor) ||
		modelInQuotaPool("gemini-4-neon", QuotaPoolCursor) {
		t.Fatalf("modelInQuotaPool failed for QuotaPoolCursor")
	}

	now := e.clockNow()
	reset := now.Add(10 * 24 * time.Hour)
	if err := e.s.RecordQuota(e.ctx, e.me, UsageQuotaInput{
		Machine: "devbox",
		Pool:    QuotaPoolCursor,
		Session: "cursor-usage",
		Monthly: &QuotaWindow{Percent: 72.5, ResetsAt: reset.UnixMilli()},
	}); err != nil {
		t.Fatalf("RecordQuota cursor monthly: %v", err)
	}

	o := e.overview(e.me, UsageQuery{Days: 30})
	if o.Quota == nil || len(o.Quota.Windows) != 1 {
		t.Fatalf("overview quota windows = %+v, want 1 monthly cursor window", o.Quota)
	}
	w := o.Quota.Windows[0]
	if w.Pool != QuotaPoolCursor || w.PoolLabel != "Cursor · Auto / Grok" || w.Span != QuotaSpanMonthly || w.Percent != 72.5 {
		t.Fatalf("unexpected cursor quota window: %+v", w)
	}

	// Verify monthly advice names the Cursor pool and blames only Cursor/Grok models.
	runsOut := now.Add(4 * 24 * time.Hour)
	adv := adviceQuota(&UsageOverview{
		Models: []UsageBreakdown{
			{Key: "claude-sonnet-5-5", Label: "claude-sonnet-5-5", UsageTotals: UsageTotals{Output: 900}},
			{Key: "cursor/grok-4.7-high", Label: "cursor/grok-4.7-high", UsageTotals: UsageTotals{Output: 400}},
		},
		Quota: &UsageQuota{Windows: []UsageQuotaWindow{{
			Pool: QuotaPoolCursor, PoolLabel: quotaPoolLabel(QuotaPoolCursor), Span: QuotaSpanMonthly,
			Percent: 85, Even: 50, Projected: 130, Status: "will_run_out", RunsOutAt: &runsOut, ResetsAt: reset,
		}}},
	})
	if adv == nil {
		t.Fatalf("expected monthly quota advice for Cursor")
	}
	ev := strings.Join(adv.Evidence, "\n")
	if adv.Title != "On pace to run out of the Cursor · Auto / Grok monthly quota" ||
		!strings.Contains(ev, "cursor/grok-4.7-high did 100%") ||
		strings.Contains(ev, "claude-sonnet-5-5") {
		t.Fatalf("unexpected cursor advice: title=%q evidence=%q", adv.Title, ev)
	}
}

func TestCursorQuotaPaceLiveMeterCurve(t *testing.T) {
	periodStart := time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC)
	periodEnd := periodStart.Add(quotaMonth) // 30 days: Dec 22

	record := func(t *testing.T, e *uaEnv, at time.Time, pct float64) {
		t.Helper()
		e.setClock(at)
		if err := e.s.RecordQuota(e.ctx, e.me, UsageQuotaInput{
			Machine: "devbox",
			Pool:    QuotaPoolCursor,
			Session: "cursor-usage",
			Monthly: &QuotaWindow{Percent: pct, ResetsAt: periodEnd.UnixMilli()},
		}); err != nil {
			t.Fatalf("RecordQuota: %v", err)
		}
	}

	t.Run("behind pace", func(t *testing.T) {
		e := newAnalyticsEnv(t)
		now := periodStart.Add(15 * 24 * time.Hour) // 50% elapsed
		record(t, e, now, 25.0)
		p := e.s.CursorQuotaPace(e.ctx, e.me.User.ID, now)
		if p.Kind != PoolPaceBehind || p.Source != PoolPaceSourceLiveMeter {
			t.Fatalf("got %+v, want behind/live_meter", p)
		}
		if math.Abs(p.TargetPct-50.0) > 0.2 || p.UsedPct != 25.0 {
			t.Fatalf("unexpected target/used: %+v", p)
		}
	})

	t.Run("on pace with burst headroom", func(t *testing.T) {
		e := newAnalyticsEnv(t)
		// Early busy morning: day 1 (3.3% elapsed), 14% used -> within +15% burst margin (18.3%).
		day1 := periodStart.Add(24 * time.Hour)
		record(t, e, day1, 14.0)
		p := e.s.CursorQuotaPace(e.ctx, e.me.User.ID, day1)
		if p.Kind != PoolPaceOnPace || p.Source != PoolPaceSourceLiveMeter {
			t.Fatalf("busy morning burst should be OnPace, got %+v", p)
		}

		// Mid-month burst: day 15 (50% elapsed), 62% used -> within +15% burst margin (65%).
		day15 := periodStart.Add(15 * 24 * time.Hour)
		record(t, e, day15, 62.0)
		p = e.s.CursorQuotaPace(e.ctx, e.me.User.ID, day15)
		if p.Kind != PoolPaceOnPace {
			t.Fatalf("mid-month +12%% burst should be OnPace, got %+v", p)
		}
	})

	t.Run("ahead of pace beyond burst margin", func(t *testing.T) {
		e := newAnalyticsEnv(t)
		now := periodStart.Add(15 * 24 * time.Hour) // 50% elapsed, burst cap 65%
		record(t, e, now, 72.0)
		p := e.s.CursorQuotaPace(e.ctx, e.me.User.ID, now)
		if p.Kind != PoolPaceAhead || p.Source != PoolPaceSourceLiveMeter {
			t.Fatalf("got %+v, want ahead/live_meter", p)
		}
	})

	t.Run("end of period surplus relaxes throttling", func(t *testing.T) {
		e := newAnalyticsEnv(t)
		// 36h before reset (inside final 20%/48h window), 60% used -> projected ~63% < 95%.
		now := periodEnd.Add(-36 * time.Hour)
		record(t, e, now, 60.0)
		p := e.s.CursorQuotaPace(e.ctx, e.me.User.ID, now)
		if p.Kind != PoolPaceEndOfPeriodSurplus || p.Source != PoolPaceSourceLiveMeter {
			t.Fatalf("got %+v, want end_of_period_surplus/live_meter", p)
		}
		if p.ProjectedPct >= cursorEndOfPeriodTargetPct {
			t.Fatalf("projected %.1f should be < %.0f", p.ProjectedPct, cursorEndOfPeriodTargetPct)
		}

		// When already on track for >= 95% (92% used -> ~97% projected), do NOT signal surplus.
		record(t, e, now.Add(time.Minute), 92.0)
		p = e.s.CursorQuotaPace(e.ctx, e.me.User.ID, now.Add(time.Minute))
		if p.Kind != PoolPaceOnPace {
			t.Fatalf("projected >= 95%% should be OnPace, got %+v", p)
		}
	})

	t.Run("exhausted from live meter and auditSpent", func(t *testing.T) {
		e := newAnalyticsEnv(t)
		now := periodStart.Add(10 * 24 * time.Hour)
		record(t, e, now, 99.5)
		// Even 10h later (> quota.Fresh), an active exhausted window stays Exhausted.
		p := e.s.CursorQuotaPace(e.ctx, e.me.User.ID, now.Add(10*time.Hour))
		if p.Kind != PoolPaceExhausted || p.Source != PoolPaceSourceLiveMeter {
			t.Fatalf("exhausted active window must stay Exhausted past Fresh, got %+v", p)
		}

		// Fresh mid-range reading overridden by runtime auditSpent cooldown.
		e2 := newAnalyticsEnv(t)
		record(t, e2, now, 40.0)
		e2.s.auditSpent.note(now.Add(5*time.Minute), e2.me.User.ID, "cursor", "grok-4.7-high")
		p2 := e2.s.CursorQuotaPace(e2.ctx, e2.me.User.ID, now.Add(10*time.Minute))
		if p2.Kind != PoolPaceExhausted {
			t.Fatalf("active auditSpent should force Exhausted, got %+v", p2)
		}

		// Newer live reading after auditSpent showing room supersedes stale in-memory spent.
		record(t, e2, now.Add(12*time.Minute), 5.0)
		p3 := e2.s.CursorQuotaPace(e2.ctx, e2.me.User.ID, now.Add(13*time.Minute))
		if p3.Kind == PoolPaceExhausted {
			t.Fatalf("newer live reading showing room should clear Exhausted, got %+v", p3)
		}
	})
}

func TestCursorQuotaPaceStandaloneSelfCalibration(t *testing.T) {
	t.Run("unknown before any exhaustion observed", func(t *testing.T) {
		se := newShipEnv(t, "forgejo")
		now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
		se.setClock(now)
		insertCursorTestAudit(t, se, se.admin.User.ID, AuditDone, "cursor/grok-4.7-high", 5_000_000, nil, now.Add(-2*24*time.Hour))

		p := se.s.CursorQuotaPace(se.ctx, se.admin.User.ID, now)
		if p.Kind != PoolPaceUnknown || p.Source != PoolPaceSourceTokenEstimate {
			t.Fatalf("uncalibrated pool must return Unknown, got %+v", p)
		}
		if p.UsedTokens != 5_000_000 || p.CalibratedCapacity != 0 {
			t.Fatalf("unexpected token accounting: %+v", p)
		}
	})

	t.Run("self-calibrates from spent-to-done across 31-day month and handles all pace states", func(t *testing.T) {
		se := newShipEnv(t, "forgejo")
		uid := se.admin.User.ID

		// Cycle 1: Oct 22 -> Nov 18 (20M weighted tokens across 4 audits), then hits spent.
		// Include an in-flight audit finishing 5m after spent (must NOT split the cycle!).
		c1Start := time.Date(2026, 10, 22, 10, 0, 0, 0, time.UTC)
		insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-high", 5_000_000, nil, c1Start)
		insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-high", 5_000_000, nil, c1Start.Add(7*24*time.Hour))
		insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-high", 5_000_000, nil, c1Start.Add(14*24*time.Hour))
		spentAt := time.Date(2026, 11, 18, 8, 0, 0, 0, time.UTC)
		// Fallback audit where cursor hit spent and gateway finished the audit!
		insertCursorTestAudit(t, se, uid, AuditDone, "gateway/grok", 0, []AuditAttempt{
			{Model: "cursor/grok-4.7-high", Outcome: "spent", At: spentAt.UnixMilli()},
			{Model: "gateway/grok", Outcome: "answered", At: spentAt.Add(time.Minute).UnixMilli()},
		}, spentAt.Add(time.Minute))
		// In-flight concurrent Cursor audit finishes 5 minutes after spent -> adds to Cycle 1 (total 20M).
		insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-high", 5_000_000, nil, spentAt.Add(5*time.Minute))

		// Reset transition on Nov 22 (31 days after Oct 22!): first done of Cycle 2 (2M tokens).
		c2Start := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
		insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-high", 2_000_000, nil, c2Start)

		// Day 15 of Cycle 2 (Dec 7, 50% elapsed): only 2M / 20M = 10% used -> Behind.
		day15 := c2Start.Add(15 * 24 * time.Hour)
		p := se.s.CursorQuotaPace(se.ctx, uid, day15)
		if p.Kind != PoolPaceBehind || p.Source != PoolPaceSourceTokenEstimate {
			t.Fatalf("day 15 at 10%%: got %+v, want behind/token_estimate", p)
		}
		if p.CalibratedCapacity != 20_000_000 || p.CalibratedCycles != 1 {
			t.Fatalf("expected calibrated capacity 20M (1 cycle), got cap=%.0f cycles=%d", p.CalibratedCapacity, p.CalibratedCycles)
		}
		if !p.PeriodStart.Equal(c2Start) {
			t.Fatalf("PeriodStart = %v, want %v (auto-detected from spent->done)", p.PeriodStart, c2Start)
		}

		// Add 10M more -> 12M / 20M = 60% used at 50% elapsed (within +15% burst margin) -> OnPace.
		insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-high", 10_000_000, nil, day15.Add(-time.Hour))
		p = se.s.CursorQuotaPace(se.ctx, uid, day15)
		if p.Kind != PoolPaceOnPace || math.Abs(p.UsedPct-60.0) > 0.2 {
			t.Fatalf("day 15 at 60%% (burst margin): got %+v, want on_pace", p)
		}

		// Add 3M more -> 15M / 20M = 75% used at 50% elapsed (> 65% burst cap) -> Ahead.
		insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-high", 3_000_000, nil, day15.Add(-10*time.Minute))
		p = se.s.CursorQuotaPace(se.ctx, uid, day15)
		if p.Kind != PoolPaceAhead || math.Abs(p.UsedPct-75.0) > 0.2 {
			t.Fatalf("day 15 at 75%%: got %+v, want ahead", p)
		}

		// Day 29 (24h before Dec 22 reset): still at 15M / 20M = 75% after quiet fortnight -> EndOfPeriodSurplus!
		day29 := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
		p = se.s.CursorQuotaPace(se.ctx, uid, day29)
		if p.Kind != PoolPaceEndOfPeriodSurplus {
			t.Fatalf("day 29 at 75%% quiet: got %+v, want end_of_period_surplus", p)
		}

		// Exceeding calibrated capacity (22M > 20M) WITHOUT hitting spent must NOT falsely declare Exhausted!
		insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-high", 7_000_000, nil, day15.Add(time.Hour))
		p = se.s.CursorQuotaPace(se.ctx, uid, day15.Add(2*time.Hour))
		if p.Kind != PoolPaceAhead || p.UsedPct >= 99.5 {
			t.Fatalf("exceeding prior cap without spent must stay Ahead (<99.5%%), got %+v", p)
		}

		// Hitting AuditLimited in DB marks Exhausted within cooldown.
		limitAt := day15.Add(3 * time.Hour)
		insertCursorTestAudit(t, se, uid, AuditLimited, "cursor/grok-4.7-high", 0, []AuditAttempt{
			{Model: "cursor/grok-4.7-high", Outcome: "spent", At: limitAt.UnixMilli()},
		}, limitAt)
		p = se.s.CursorQuotaPace(se.ctx, uid, limitAt.Add(10*time.Minute))
		if p.Kind != PoolPaceExhausted {
			t.Fatalf("recent AuditLimited must report Exhausted, got %+v", p)
		}
	})

	// c10780: with no in-memory cooldown (a restart), the audit rows alone must
	// keep the pool exhausted when a Cursor audit that was already running
	// finishes just after the usage-limit error; one that finishes after
	// cursorResetMinGap shows Cursor answering again.
	t.Run("in-flight audit finishing after spent does not hide the exhaustion", func(t *testing.T) {
		se := newShipEnv(t, "forgejo")
		uid := se.admin.User.ID
		c1 := time.Date(2026, 10, 22, 10, 0, 0, 0, time.UTC)
		insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-high", 20_000_000, nil, c1)
		spent1 := time.Date(2026, 11, 18, 8, 0, 0, 0, time.UTC)
		insertCursorTestAudit(t, se, uid, AuditLimited, "cursor/grok-4.7-high", 0, []AuditAttempt{
			{Model: "cursor/grok-4.7-high", Outcome: "spent", At: spent1.UnixMilli()},
		}, spent1)
		c2 := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
		insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-high", 2_000_000, nil, c2)

		spent2 := c2.Add(15 * 24 * time.Hour)
		insertCursorTestAudit(t, se, uid, AuditLimited, "cursor/grok-4.7-high", 0, []AuditAttempt{
			{Model: "cursor/grok-4.7-high", Outcome: "spent", At: spent2.UnixMilli()},
		}, spent2)
		insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-high", 1_000_000, nil, spent2.Add(5*time.Minute))
		if _, _, active := se.s.auditSpent.activeEntryCLI(spent2.Add(10*time.Minute), uid, "cursor"); active {
			t.Fatal("test invariant: no in-memory Cursor cooldown")
		}
		p := se.s.CursorQuotaPace(se.ctx, uid, spent2.Add(10*time.Minute))
		if p.Kind != PoolPaceExhausted || p.Source != PoolPaceSourceTokenEstimate {
			t.Fatalf("an in-flight audit finishing 5m after spent must leave the pool Exhausted, got %+v", p)
		}

		insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-high", 1_000_000, nil, spent2.Add(cursorResetMinGap+5*time.Minute))
		p = se.s.CursorQuotaPace(se.ctx, uid, spent2.Add(cursorResetMinGap+10*time.Minute))
		if p.Kind == PoolPaceExhausted || p.Kind == PoolPaceUnknown {
			t.Fatalf("a Cursor audit answered %v after spent must end the exhaustion, got %+v", cursorResetMinGap+5*time.Minute, p)
		}
	})

	// Audit #5381.4: the live usage-limit note is cleared as soon as a Cursor
	// job taken after the error comes back done (settleAuditMode), answer read
	// or not. With no in-memory state (a restart inside the cooldown) the
	// audits' attempts must say the same, not bring the exhaustion back until
	// cursorResetMinGap has passed.
	t.Run("a Cursor job taken after spent ends the exhaustion across a restart", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			takenAt   time.Duration // after the spent error
			outcome   string
			exhausted bool
		}{
			{"answered", 5 * time.Minute, "answered", false},
			{"unreadable answer", 5 * time.Minute, "unreadable", false},
			{"taken before the error", -5 * time.Minute, "answered", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				se := newShipEnv(t, "forgejo")
				uid := se.admin.User.ID
				c1 := time.Date(2026, 10, 22, 10, 0, 0, 0, time.UTC)
				insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-high", 20_000_000, nil, c1)
				spent1 := time.Date(2026, 11, 18, 8, 0, 0, 0, time.UTC)
				insertCursorTestAudit(t, se, uid, AuditLimited, "cursor/grok-4.7-high", 0, []AuditAttempt{
					{Model: "cursor/grok-4.7-high", Outcome: "spent", At: spent1.UnixMilli()},
				}, spent1)
				c2 := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
				insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-high", 2_000_000, nil, c2)

				spent2 := c2.Add(15 * 24 * time.Hour)
				insertCursorTestAudit(t, se, uid, AuditLimited, "cursor/grok-4.7-high", 0, []AuditAttempt{
					{Model: "cursor/grok-4.7-high", Outcome: "spent", At: spent2.UnixMilli()},
				}, spent2)
				doneAt := spent2.Add(10 * time.Minute)
				cursorAtt := AuditAttempt{Model: "cursor/grok-4.7-medium", Outcome: tc.outcome, TakenAt: spent2.Add(tc.takenAt).UnixMilli(), At: doneAt.UnixMilli()}
				if tc.outcome == "unreadable" {
					// The gateway answered the audit after Cursor's unreadable answer.
					insertCursorTestAudit(t, se, uid, AuditDone, "gateway/grok", 0, []AuditAttempt{
						cursorAtt,
						{Model: "gateway/audit", Outcome: "answered", At: doneAt.Add(time.Minute).UnixMilli()},
					}, doneAt.Add(time.Minute))
				} else {
					insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-medium", 1_000_000, []AuditAttempt{cursorAtt}, doneAt)
				}
				at := spent2.Add(15 * time.Minute)
				if _, _, active := se.s.auditSpent.activeEntryCLI(at, uid, "cursor"); active || !se.s.auditSpent.clearedAtCLI(uid, "cursor").IsZero() {
					t.Fatal("test invariant: no in-memory Cursor cooldown or clear")
				}
				p := se.s.CursorQuotaPace(se.ctx, uid, at)
				if got := p.Kind == PoolPaceExhausted; got != tc.exhausted {
					t.Fatalf("exhausted = %v, want %v: %+v", got, tc.exhausted, p)
				}
				if !tc.exhausted && p.Kind == PoolPaceUnknown {
					t.Fatalf("pace = %+v, want an estimate", p)
				}
			})
		}
	})

	t.Run("completed Cursor audit without token counts declines to estimate", func(t *testing.T) {
		se := newShipEnv(t, "forgejo")
		uid := se.admin.User.ID
		c1 := time.Date(2026, 10, 22, 10, 0, 0, 0, time.UTC)
		insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-high", 20_000_000, nil, c1)
		spentAt := time.Date(2026, 11, 18, 8, 0, 0, 0, time.UTC)
		insertCursorTestAudit(t, se, uid, AuditDone, "gateway/grok", 0, []AuditAttempt{
			{Model: "cursor/grok-4.7-high", Outcome: "spent", At: spentAt.UnixMilli()},
			{Model: "gateway/grok", Outcome: "answered", At: spentAt.Add(time.Minute).UnixMilli()},
		}, spentAt.Add(time.Minute))
		c2 := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
		insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-high", 2_000_000, nil, c2)
		now := c2.Add(15 * 24 * time.Hour)
		insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-high", 0, nil, now.Add(-time.Hour))
		p := se.s.CursorQuotaPace(se.ctx, uid, now)
		if p.Kind != PoolPaceUnknown {
			t.Fatalf("unweighted done audit with low counted tokens must make the estimate Unknown, got %+v", p)
		}

		// WP-2839: once counted weighted tokens alone exceed the ahead-of-pace
		// burst cap (16M / 20M = 80% > 65% at 50% elapsed), real usage can only
		// be higher, so the lower bound still reports PoolPaceAhead.
		insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-high", 14_000_000, nil, now.Add(-30*time.Minute))
		p = se.s.CursorQuotaPace(se.ctx, uid, now)
		if p.Kind != PoolPaceAhead {
			t.Fatalf("unweighted done audit whose counted lower bound exceeds burstCap must report Ahead, got %+v", p)
		}
	})

	t.Run("multi-cycle EWMA adapts to plan capacity changes", func(t *testing.T) {
		se := newShipEnv(t, "forgejo")
		uid := se.admin.User.ID

		// Cycle 1: 20M -> spent.
		t1 := time.Date(2026, 9, 22, 12, 0, 0, 0, time.UTC)
		insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-high", 20_000_000, nil, t1)
		insertCursorTestAudit(t, se, uid, AuditLimited, "cursor/grok-4.7-high", 0, nil, t1.Add(10*24*time.Hour))

		// Cycle 2 (plan upgraded): 40M -> spent.
		t2 := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
		insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-high", 40_000_000, nil, t2)
		insertCursorTestAudit(t, se, uid, AuditLimited, "cursor/grok-4.7-high", 0, nil, t2.Add(15*24*time.Hour))

		// Cycle 3: 15M used at mid-month -> EWMA(20M, 40M, alpha=0.5) = 30M -> 50% used -> OnPace!
		t3 := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
		insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-high", 15_000_000, nil, t3)
		now := t3.Add(15 * 24 * time.Hour)
		p := se.s.CursorQuotaPace(se.ctx, uid, now)
		if p.CalibratedCapacity != 30_000_000 || p.CalibratedCycles != 2 {
			t.Fatalf("EWMA cap = %.0f (cycles=%d), want 30000000 (cycles=2)", p.CalibratedCapacity, p.CalibratedCycles)
		}
		if p.Kind != PoolPaceOnPace || math.Abs(p.UsedPct-50.0) > 0.2 {
			t.Fatalf("got %+v, want OnPace ~50%%", p)
		}
	})

	t.Run("stale live reading falls back to token estimate using live reset anchor", func(t *testing.T) {
		se := newShipEnv(t, "forgejo")
		uid := se.admin.User.ID
		now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
		reset := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

		// Record a stale live reading from 12 hours ago (> quota.Fresh = 6h).
		se.setClock(now.Add(-12 * time.Hour))
		if err := se.s.RecordQuota(se.ctx, se.admin, UsageQuotaInput{
			Machine: "box",
			Pool:    QuotaPoolCursor,
			Session: "cursor-usage",
			Monthly: &QuotaWindow{Percent: 20.0, ResetsAt: reset.UnixMilli()},
		}); err != nil {
			t.Fatal(err)
		}

		// Prior cycle exhausted at 20M; current cycle (since Nov 22) has 16M (80% > 65% at 50% elapsed).
		prevStart := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
		insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-high", 20_000_000, nil, prevStart)
		insertCursorTestAudit(t, se, uid, AuditLimited, "cursor/grok-4.7-high", 0, nil, prevStart.Add(10*24*time.Hour))
		insertCursorTestAudit(t, se, uid, AuditDone, "cursor/grok-4.7-high", 16_000_000, nil, time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC))

		p := se.s.CursorQuotaPace(se.ctx, uid, now)
		if p.Source != PoolPaceSourceTokenEstimate || p.Kind != PoolPaceAhead {
			t.Fatalf("stale live sample should fall back to token_estimate Ahead, got %+v", p)
		}
		if !p.PeriodEnd.Equal(reset) {
			t.Fatalf("PeriodEnd = %v, want live anchor %v", p.PeriodEnd, reset)
		}
	})
}

func TestCursorQuotaPaceForActorAccessCheck(t *testing.T) {
	e := newAnalyticsEnv(t)
	if _, err := e.s.CursorQuotaPaceForActor(e.ctx, nil); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("nil actor err = %v, want ErrUnauthorized", err)
	}
	p, err := e.s.CursorQuotaPaceForActor(e.ctx, e.me)
	if err != nil {
		t.Fatalf("CursorQuotaPaceForActor: %v", err)
	}
	if p.Pool != QuotaPoolCursor || p.Kind != PoolPaceUnknown {
		t.Fatalf("unexpected pace: %+v", p)
	}
}

func TestCursorQuotaWeightedTokensFormula(t *testing.T) {
	// 1M input (1x) + 200K output (5x = 1M) + 10M cache_read (0.1x = 1M) = 3M.
	got := weightedCursorTokens(`{"input":1000000,"output":200000,"cache_read":10000000}`)
	if math.Abs(got-3_000_000) > 1e-6 {
		t.Fatalf("weightedCursorTokens = %v, want 3000000", got)
	}
	if got := weightedCursorTokens(`{}`); got != 0 {
		t.Fatalf("empty JSON = %v, want 0", got)
	}
	if got := weightedCursorTokens(`not json`); got != 0 {
		t.Fatalf("invalid JSON = %v, want 0", got)
	}
}
