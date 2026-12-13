package core

import (
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/quota"
)

// TestStaleActiveWindowQuotaNeverFailsOpen reproduces the Dec 12 failure mode:
// when Claude Code or Antigravity Gemini hits 100% or runs past weekly pace and
// no new reading arrives for > quota.Fresh (6h) while the window has NOT reset
// yet, autopilot MUST stay paused instead of discarding the reading and failing
// open into dispatching new sessions.
func TestStaleActiveWindowQuotaNeverFailsOpen(t *testing.T) {
	for _, tc := range []struct {
		name, model, pool, cli, feature string
		pct                             float64
		resetIn                         time.Duration
		waitAge                         time.Duration
		wantReason                      string
	}{
		{
			name:       "claude 100% reading older than 6h before reset stays paused",
			model:      "t3/claudeAgent/claude-opus-5-5",
			pool:       QuotaPoolClaude,
			cli:        "claude",
			feature:    FeatureAutopilotT3,
			pct:        100.0,
			resetIn:    18 * time.Hour,
			waitAge:    8 * time.Hour,
			wantReason: PauseWeekMax,
		},
		{
			name:       "claude significantly past pace stays paused after 8h silence",
			model:      "claude",
			pool:       QuotaPoolClaude,
			cli:        "claude",
			feature:    FeatureAutopilotStart,
			pct:        75.0,
			resetIn:    5 * 24 * time.Hour, // even pace ~29% -> +46 pts ahead
			waitAge:    8 * time.Hour,
			wantReason: PauseWeek,
		},
		{
			name:       "gemini significantly past pace stays paused after 8h silence",
			model:      "t3/antigravity/gemini-4-neon",
			pool:       QuotaPoolAntigravityGemini,
			cli:        "antigravity",
			feature:    FeatureAutopilotT3,
			pct:        80.0,
			resetIn:    5 * 24 * time.Hour,
			waitAge:    8 * time.Hour,
			wantReason: PauseWeek,
		},
		{
			name:       "gemini 95% reading before 12h window stays paused after 8h silence",
			model:      "t3/antigravity/gemini-4-neon",
			pool:       QuotaPoolAntigravityGemini,
			cli:        "antigravity",
			feature:    FeatureAutopilotT3,
			pct:        95.0,
			resetIn:    24 * time.Hour, // after 8h -> 16h left, still outside 12h window
			waitAge:    8 * time.Hour,
			wantReason: PauseWeekMax,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newSweepEnv(t)
			a.runner(a.admin, "box2", func(r *RunnerRegistration) {
				r.Features = []string{FeatureAutopilot, FeatureAutopilotStart, FeatureAutopilotT3}
				r.CLIs = []RunnerCLI{{Name: "claude"}, {Name: "antigravity"}}
			})
			if _, err := a.s.SetAutopilot(a.ctx, a.admin, "", AutopilotSettingInput{
				Limits: AutopilotLimits{Model: ptrOf(tc.model), SpendLeft: ptrOf(true)},
				Merge:  true,
			}); err != nil {
				t.Fatal(err)
			}
			a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Blocked task", Agent: "any"})

			now := a.clockNow()
			reset := now.Add(tc.resetIn)
			if _, err := a.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
				a.admin.User.ID, now.UnixMilli(), tc.pool, "seven_day", tc.pct, reset.UnixMilli(), "box"); err != nil {
				t.Fatal(err)
			}

			// Advance past quota.Fresh (6h) with NO new quota readings.
			a.setClock(now.Add(tc.waitAge))
			m, err := a.s.autopilotMeterForPool(a.ctx, a.admin.User.ID, tc.pool)
			if err != nil {
				t.Fatal(err)
			}
			if m.QuotaUnknown || m.WeekPercent == nil || *m.WeekPercent != tc.pct {
				t.Fatalf("meter after %v silence: unknown=%v pct=%v, want known %.1f", tc.waitAge, m.QuotaUnknown, m.WeekPercent, tc.pct)
			}
			why, _ := autopilotPaused(m, waypointAutopilotDefaults(), a.clockNow())
			if pauseReason(why) != tc.wantReason {
				t.Fatalf("autopilotPaused after %v silence = %q (reason %q), want %q", tc.waitAge, why, pauseReason(why), tc.wantReason)
			}
			a.s.sweepAutopilot(a.ctx)
			if a.ownJobs() != 0 {
				t.Fatalf("sweep dispatched %d job(s) while %s was paused (%s) after %v silence", a.ownJobs(), tc.pool, why, tc.waitAge)
			}
		})
	}
}

// TestActiveWindowEvenPaceCatchesUpOverTime proves that evaluating even pace
// at now (not frozen at SeenAt) lets a week_ahead pause naturally clear once
// enough time elapses, without failing open early at 6 hours.
func TestActiveWindowEvenPaceCatchesUpOverTime(t *testing.T) {
	a := newSweepEnv(t)
	now := a.clockNow()
	// 5 days left -> even pace is ~28.6%. At 50% (+21.4 pts > 15), paused.
	reset := now.Add(5 * 24 * time.Hour)
	if _, err := a.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 50.0, reset.UnixMilli(), "box"); err != nil {
		t.Fatal(err)
	}
	// After 7h (> quota.Fresh): even is ~32.7%, 50 - 32.7 = 17.3 > 15 -> STILL paused!
	a.setClock(now.Add(7 * time.Hour))
	m, err := a.s.autopilotMeterForPool(a.ctx, a.admin.User.ID, QuotaPoolClaude)
	if err != nil {
		t.Fatal(err)
	}
	if why, _ := autopilotPaused(m, waypointAutopilotDefaults(), a.clockNow()); pauseReason(why) != PauseWeek {
		t.Fatalf("after 7h (still +17.3 ahead): %q, want PauseWeek", why)
	}
	// After 14h: even is ~36.9%, 50 - 36.9 = 13.1 <= 15 -> naturally clears!
	a.setClock(now.Add(14 * time.Hour))
	m, err = a.s.autopilotMeterForPool(a.ctx, a.admin.User.ID, QuotaPoolClaude)
	if err != nil {
		t.Fatal(err)
	}
	if why, _ := autopilotPaused(m, waypointAutopilotDefaults(), a.clockNow()); why != "" {
		t.Fatalf("after 14h (even pace caught up): %q, want unpaused", why)
	}
}

// TestWeekEndRampHoldsStrictlyBeforeWeekEndWindow proves that week_max and
// five_hour_max are NOT prematurely ramped before week_end_hours (default 12h),
// and only ramp linearly inside the last week_end_hours.
func TestWeekEndRampHoldsStrictlyBeforeWeekEndWindow(t *testing.T) {
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	lim := waypointAutopilotDefaults() // week_max=90, five_hour_max=90, week_end_hours=12

	for _, left := range []time.Duration{24 * time.Hour, 20 * time.Hour, 18 * time.Hour, 13 * time.Hour, 12 * time.Hour} {
		m := &AutopilotMeter{
			WeekPercent:  ptrOf(91.0),
			WeekEven:     ptrOf(90.0),
			WeekResetsAt: ptrOf(now.Add(left)),
		}
		if cap := weekCap(m, lim, now); cap != 90.0 {
			t.Errorf("left=%v: weekCap = %.2f, want 90.0 (outside week_end_hours)", left, cap)
		}
		if why, _ := quotaPaused(m, lim, now); pauseReason(why) != PauseWeekMax {
			t.Errorf("left=%v: quotaPaused(91%%) = %q, want PauseWeekMax", left, why)
		}
	}

	// Inside the 12h window: 6h left -> cap is 95%.
	m6 := &AutopilotMeter{
		WeekPercent:  ptrOf(94.0),
		WeekEven:     ptrOf(96.0),
		WeekResetsAt: ptrOf(now.Add(6 * time.Hour)),
	}
	if cap := weekCap(m6, lim, now); cap != 95.0 {
		t.Fatalf("left=6h: weekCap = %.2f, want 95.0", cap)
	}
	if why, _ := quotaPaused(m6, lim, now); why != "" {
		t.Fatalf("left=6h: 94%% paused = %q, want allowed under 95%% cap", why)
	}
}

// TestSpendPlanRefusesStaleReading proves weekReadingForPool / spendPlanForPool
// never starts extra spend-left sessions based on a reading older than quota.Fresh.
func TestSpendPlanRefusesStaleReading(t *testing.T) {
	a := newSweepEnv(t)
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, "", AutopilotSettingInput{
		Limits: AutopilotLimits{SpendLeft: ptrOf(true), WeekEndHours: ptrOf(12.0)},
		Merge:  true,
	}); err != nil {
		t.Fatal(err)
	}
	now := a.clockNow()
	// Inside the 12h spend window (4h before reset), but the last reading is 7h old.
	reset := now.Add(4 * time.Hour)
	staleAt := now.Add(-(quota.Fresh + time.Hour))
	if _, err := a.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, staleAt.UnixMilli(), QuotaPoolClaude, "seven_day", 50.0, reset.UnixMilli(), "box"); err != nil {
		t.Fatal(err)
	}
	plan, err := a.s.sweepSpendPlanForPool(a.ctx, a.admin.User.ID, QuotaPoolClaude)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Start || plan.Wants {
		t.Fatalf("spend plan on stale reading (>quota.Fresh): Start=%v Wants=%v (%s), want false", plan.Start, plan.Wants, plan.Why)
	}
}

// TestQuotaDeltaInIntervalIgnoresGeminiSamples proves Gemini five_hour samples
// never pollute Claude review-cost quota deltas.
func TestQuotaDeltaInIntervalIgnoresGeminiSamples(t *testing.T) {
	e := newEnv(t)
	u := e.user("pat", false)
	start := e.clockNow().UnixMilli()
	end := start + 10*60_000
	reset := start + 5*3600_000
	// Insert only antigravity:gemini samples in the interval.
	for _, s := range []struct {
		at  int64
		pct float64
	}{{start, 5}, {end, 40}} {
		if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			u.User.ID, s.at, QuotaPoolAntigravityGemini, "five_hour", s.pct, reset, "box"); err != nil {
			t.Fatal(err)
		}
	}
	if pts, ok := e.s.quotaDeltaInInterval(e.ctx, u.User.ID, start, end); ok || pts != 0 {
		t.Fatalf("quotaDeltaInInterval with only Gemini samples = (%.1f, %v), want (0, false)", pts, ok)
	}
}
