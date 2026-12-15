package quota

import (
	"strings"
	"testing"
	"time"
)

func f64(v float64) *float64 { return &v }

func TestNearExhaustion(t *testing.T) {
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	fiveReset := now.Add(2 * time.Hour)
	weekReset := now.Add(72 * time.Hour)

	t.Run("unknown quota does not trigger", func(t *testing.T) {
		got := NearExhaustion(ExhaustionInput{Now: now, FiveHourMax: 90, WeekMax: 90, WeekEndHours: 12})
		if got.Low || got.Window != "" || !got.ResetAt.IsZero() {
			t.Fatalf("got %+v, want not low", got)
		}
	})

	t.Run("healthy quota does not trigger", func(t *testing.T) {
		got := NearExhaustion(ExhaustionInput{
			Now: now, FiveHourPct: f64(60), FiveResetsAt: &fiveReset,
			WeekPct: f64(70), WeekResetsAt: &weekReset,
			FiveHourMax: 90, WeekMax: 90, WeekEndHours: 12,
		})
		if got.Low {
			t.Fatalf("got %+v, want not low", got)
		}
	})

	t.Run("five-hour nearing exhaustion triggers with five-hour reset", func(t *testing.T) {
		got := NearExhaustion(ExhaustionInput{
			Now: now, FiveHourPct: f64(86), FiveResetsAt: &fiveReset,
			WeekPct: f64(40), WeekResetsAt: &weekReset,
			FiveHourMax: 90, WeekMax: 90, WeekEndHours: 12,
		})
		if !got.Low || got.Window != "five_hour" || !got.ResetAt.Equal(fiveReset) {
			t.Fatalf("got %+v, want five_hour low resetting at %v", got, fiveReset)
		}
		if !strings.Contains(got.Reason, "86%") {
			t.Fatalf("reason = %q", got.Reason)
		}
	})

	t.Run("weekly nearing exhaustion triggers with weekly reset", func(t *testing.T) {
		got := NearExhaustion(ExhaustionInput{
			Now: now, FiveHourPct: f64(20), FiveResetsAt: &fiveReset,
			WeekPct: f64(88), WeekResetsAt: &weekReset,
			FiveHourMax: 90, WeekMax: 90, WeekEndHours: 12,
		})
		if !got.Low || got.Window != "seven_day" || !got.ResetAt.Equal(weekReset) {
			t.Fatalf("got %+v, want seven_day low resetting at %v", got, weekReset)
		}
	})

	t.Run("both windows low picks later reset", func(t *testing.T) {
		got := NearExhaustion(ExhaustionInput{
			Now: now, FiveHourPct: f64(92), FiveResetsAt: &fiveReset,
			WeekPct: f64(91), WeekResetsAt: &weekReset,
			FiveHourMax: 90, WeekMax: 90, WeekEndHours: 12,
		})
		if !got.Low || got.Window != "both" || !got.ResetAt.Equal(weekReset) {
			t.Fatalf("got %+v, want both low resetting at %v", got, weekReset)
		}
	})

	t.Run("tighter configured limit lowers threshold", func(t *testing.T) {
		got := NearExhaustion(ExhaustionInput{
			Now: now, FiveHourPct: f64(76), FiveResetsAt: &fiveReset,
			FiveHourMax: 75, WeekMax: 90, WeekEndHours: 12,
		})
		if !got.Low || got.FiveThreshold != 75 {
			t.Fatalf("got %+v, want low at 75%% threshold", got)
		}
	})

	t.Run("week-end ramp allows spending expiring weekly credits up to 95%", func(t *testing.T) {
		// Outside week_end_hours (18h left > 12h): threshold stays at base 85%.
		beforeEnd := now.Add(18 * time.Hour)
		if got := weekExhaustionThreshold(90, 12, &beforeEnd, now); got != DefaultNearExhaustionPct {
			t.Fatalf("at 18h left (outside 12h week-end): threshold = %v, want %v", got, DefaultNearExhaustionPct)
		}
		nearEnd := now.Add(2 * time.Hour)
		// 2h left inside weekEndHours (12h): ramped cap is 98.3%, threshold is 93.3% (capped at 95%).
		stillOK := NearExhaustion(ExhaustionInput{
			Now: now, WeekPct: f64(92), WeekResetsAt: &nearEnd,
			FiveHourMax: 90, WeekMax: 90, WeekEndHours: 12,
		})
		if stillOK.Low || stillOK.WeekThreshold <= 92 || stillOK.WeekThreshold > HardExhaustionFloorPct {
			t.Fatalf("at 92%% near week end: got %+v, want not low with ramped threshold in (92, 95]", stillOK)
		}
		atCutoff := NearExhaustion(ExhaustionInput{
			Now: now, WeekPct: f64(96), WeekResetsAt: &nearEnd,
			FiveHourMax: 90, WeekMax: 90, WeekEndHours: 12,
		})
		if !atCutoff.Low || atCutoff.Window != "seven_day" || !atCutoff.ResetAt.Equal(nearEnd) {
			t.Fatalf("at 96%% near week end: got %+v, want low", atCutoff)
		}
	})

	t.Run("a looser week_max never skips earlier near the week's end", func(t *testing.T) {
		// One hour left: week_max 90 ramps the threshold up to the 95%
		// floor; week_max 100, less restrictive, must not stay at the 85%
		// base (audit 4123.7).
		nearEnd := now.Add(time.Hour)
		at90 := weekExhaustionThreshold(90, 12, &nearEnd, now)
		at100 := weekExhaustionThreshold(100, 12, &nearEnd, now)
		if at100 < at90 {
			t.Fatalf("threshold at week_max 100 = %v, below week_max 90's %v", at100, at90)
		}
		if at100 != HardExhaustionFloorPct {
			t.Fatalf("threshold at week_max 100 = %v, want %v", at100, HardExhaustionFloorPct)
		}
		// Far from the week's end both keep the base.
		farEnd := now.Add(72 * time.Hour)
		if got := weekExhaustionThreshold(100, 12, &farEnd, now); got != DefaultNearExhaustionPct {
			t.Fatalf("threshold at week_max 100 far from the end = %v, want %v", got, DefaultNearExhaustionPct)
		}
	})

	t.Run("expired reset timestamps are ignored", func(t *testing.T) {
		expired := now.Add(-time.Minute)
		got := NearExhaustion(ExhaustionInput{
			Now: now, FiveHourPct: f64(99), FiveResetsAt: &expired,
			WeekPct: f64(99), WeekResetsAt: &expired,
			FiveHourMax: 90, WeekMax: 90, WeekEndHours: 12,
		})
		if got.Low || got.Window != "" || !got.ResetAt.IsZero() {
			t.Fatalf("expired windows should not trigger: got %+v", got)
		}
	})
}

func TestFollowupDedupeKey(t *testing.T) {
	k1 := FollowupDedupeKey("WP-1", "Acme/App", "feat/x", "ABCD1234")
	k2 := FollowupDedupeKey("WP-2", "acme/app", "feat/x", "abcd1234")
	if len(k1) != 16 || k1 != k2 {
		t.Fatalf("expected matching 16-hex key across case/task when headSHA present: k1=%q k2=%q", k1, k2)
	}
	kNoSHA1 := FollowupDedupeKey("WP-1", "acme/app", "feat/x", "")
	kNoSHA2 := FollowupDedupeKey("WP-2", "acme/app", "feat/x", "")
	if kNoSHA1 == kNoSHA2 || kNoSHA1 == k1 {
		t.Fatalf("expected distinct keys when headSHA is absent: %q %q %q", kNoSHA1, kNoSHA2, k1)
	}
}
