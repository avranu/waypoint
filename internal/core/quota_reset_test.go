package core

import (
	"fmt"
	"math"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/quota"
)

// The real series (WP-1881): two allowance resets with the week's end
// unchanged, one weekly rollover (another window), and readings that wobble
// or flick between the old and new level.
func TestQuotaLinesRealSeries(t *testing.T) {
	wk1 := time.Date(2026, 11, 21, 17, 0, 0, 0, time.UTC)
	wk2 := wk1.Add(quotaWeek)
	var rs []quota.Reading
	add := func(day string, reset time.Time, rows ...any) {
		for i := 0; i+1 < len(rows); i += 2 {
			at, err := time.Parse("2006-01-02T15:04:05", day+"T"+rows[i].(string))
			if err != nil {
				t.Fatal(err)
			}
			rs = append(rs, quota.Reading{At: at.UnixMilli(), Reset: reset.UnixMilli(), Pct: float64(rows[i+1].(int))})
		}
	}
	add("2026-11-19", wk1, "22:02:01", 97, "22:30:13", 98, "22:59:57", 99, "23:07:15", 0, "23:13:46", 1, "23:33:30", 2, "23:50:00", 3)
	add("2026-11-20", wk1, "00:06:36", 5, "00:19:20", 7, "01:53:14", 18)
	add("2026-11-21", wk2, "17:15:50", 0, "17:26:19", 1)
	add("2026-11-22", wk2, "22:20:42", 50, "22:22:43", 38, "22:23:46", 50)
	add("2026-11-24", wk2, "09:30:00", 90, "10:11:14", 37, "10:14:42", 90, "10:18:55", 91, "10:46:59", 92, "11:11:35", 91, "11:19:44", 92,
		"13:49:01", 98, "14:20:41", 97, "14:26:32", 99, "16:00:54", 100, "16:02:01", 0, "16:04:21", 99, "16:11:09", 0, "16:23:25", 1, "16:49:14", 2, "16:51:31", 1, "16:55:03", 2, "17:15:06", 3, "17:48:44", 2, "17:49:58", 3, "17:52:11", 4)
	lines := quota.LinesFrom(rs, quotaWeek)
	if len(lines) != 2 {
		t.Fatalf("%d windows, want 2", len(lines))
	}
	for i, want := range []QuotaGuardReset{
		{At: time.Date(2026, 11, 19, 23, 7, 15, 0, time.UTC), WasPercent: 99},
		// The 99 heard after the first 0 puts that one in doubt, so the pace
		// starts at the next reading after the reset.
		{At: time.Date(2026, 11, 24, 16, 11, 9, 0, time.UTC), WasPercent: 100},
	} {
		got := quotaResetsOf(lines[i])
		if len(got) != 1 || !got[0].At.Equal(want.At) || got[0].WasPercent != want.WasPercent {
			t.Errorf("window %d resets %+v, want %+v", i, got, want)
		}
	}
	if k := lines[1].Last(); k.Pct != 4 {
		t.Errorf("the second window ends at %v, want 4", k.Pct)
	}
}

// A day with an allowance reset in it: the week's high-water mark restarts,
// the later rises count as points, and the even pace runs from the reset to
// resets_at.
func TestQuotaGuardAllowanceReset(t *testing.T) {
	g := newGuardEnv(t)
	g.reading(-time.Hour, 90)
	g.reading(2*time.Hour, 90)
	g.reading(3*time.Hour, 99)
	g.reading(4*time.Hour, 0)
	g.reading(5*time.Hour, 99) // flicks back to the old level once
	g.reading(6*time.Hour, 3)
	g.reading(10*time.Hour, 8)
	g.reading(13*time.Hour, 9)
	c := g.check()
	// The 99 heard after the 0 puts that one in doubt: the pace starts at the
	// next reading after the reset.
	if len(c.Resets) != 1 || !c.Resets[0].At.Equal(g.from.Add(6*time.Hour)) || c.Resets[0].WasPercent != 99 {
		t.Fatalf("resets %+v", c.Resets)
	}
	if c.Points != 18 {
		t.Errorf("points %v, want 18 (90 to 99 before the reset, 0 to 3, 3 to 8, 8 to 9 after)", c.Points)
	}
	reset := time.UnixMilli(g.reset)
	from := g.from.Add(6 * time.Hour)
	want := 100 * float64(g.from.Add(24*time.Hour).Sub(from)) / float64(reset.Sub(from))
	if c.WeekEven == nil || math.Abs(*c.WeekEven-want) > 0.1 {
		t.Errorf("even pace %v, want %.1f from the reset", c.WeekEven, want)
	}
	if c.WeekPercent == nil || *c.WeekPercent != 9 {
		t.Errorf("week percent %v, want 9", c.WeekPercent)
	}
}

// A check stored before resets were read keeps its figures; on read it gets
// the resets in its window and a note saying so.
func TestQuotaGuardStoredPreResetCheck(t *testing.T) {
	g := newGuardEnv(t)
	g.reading(-time.Hour, 90)
	g.reading(3*time.Hour, 99)
	g.reading(4*time.Hour, 0)
	g.reading(6*time.Hour, 3)
	g.reading(7*time.Hour, 5)
	g.exec(`INSERT INTO quota_guard_checks(user_id, at, from_at, to_at, breach, report) VALUES (?,?,?,?,?,?)`,
		g.me.User.ID, g.h(25*time.Hour), g.h(0), g.h(24*time.Hour), 0,
		fmt.Sprintf(`{"at":%q,"from":%q,"to":%q,"points":9,"unexplained":9,"automation":0,"person":0,"by_phase":{},"cost_usd":0,"automation_usd":0}`,
			g.from.Add(25*time.Hour).Format(time.RFC3339), g.from.Format(time.RFC3339), g.from.Add(24*time.Hour).Format(time.RFC3339)))
	rep, err := g.s.QuotaGuard(g.ctx, g.me, UsageQuery{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Checks) != 1 {
		t.Fatalf("%d checks", len(rep.Checks))
	}
	c := rep.Checks[0]
	if c.Points != 9 || len(c.Resets) != 1 || c.ResetNote == "" {
		t.Errorf("points %v resets %+v note %q: figures kept, reset filled, noted", c.Points, c.Resets, c.ResetNote)
	}
}

// A stored check is given only the resets inside its own window: one earlier
// in the same week is not its (audit 1931.24).
func TestQuotaGuardStoredCheckResetsAreItsWindows(t *testing.T) {
	g := newGuardEnv(t)
	g.reading(-20*time.Hour, 80)
	g.reading(-18*time.Hour, 10) // a reset before the window
	g.reading(-17*time.Hour, 12)
	g.reading(-16*time.Hour, 14)
	g.reading(-12*time.Hour, 40)
	g.reading(-8*time.Hour, 60)
	g.reading(-5*time.Hour, 80)
	g.reading(-2*time.Hour, 90)
	g.reading(3*time.Hour, 99)
	g.reading(4*time.Hour, 0) // the reset inside it
	g.reading(6*time.Hour, 3)
	g.reading(7*time.Hour, 5)
	g.exec(`INSERT INTO quota_guard_checks(user_id, at, from_at, to_at, breach, report) VALUES (?,?,?,?,?,?)`,
		g.me.User.ID, g.h(25*time.Hour), g.h(0), g.h(24*time.Hour), 0,
		fmt.Sprintf(`{"at":%q,"from":%q,"to":%q,"points":9,"unexplained":9,"automation":0,"person":0,"by_phase":{},"cost_usd":0,"automation_usd":0}`,
			g.from.Add(25*time.Hour).Format(time.RFC3339), g.from.Format(time.RFC3339), g.from.Add(24*time.Hour).Format(time.RFC3339)))
	rep, err := g.s.QuotaGuard(g.ctx, g.me, UsageQuery{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Checks) != 1 {
		t.Fatalf("%d checks", len(rep.Checks))
	}
	rs := rep.Checks[0].Resets
	if len(rs) != 1 || !rs[0].At.Equal(g.from.Add(4*time.Hour)) || rs[0].WasPercent != 99 {
		t.Errorf("resets %+v: want only the one inside the window, at +4h from 99", rs)
	}
}

// Readings under pace early in the week, then a confirmed drop to 0 later:
// the even pace at each earlier hour is the week's, not the reset's, so the
// automation's hours are not "over" and nothing breaches (audit 1907.2).
func TestQuotaGuardEvenPaceBeforeLaterReset(t *testing.T) {
	g := newGuardEnv(t)
	g.reading(-time.Hour, 20)
	g.reading(2*time.Hour, 24)
	g.reading(4*time.Hour, 34)
	g.reading(8*time.Hour, 0)
	g.reading(10*time.Hour, 1)
	g.reading(12*time.Hour, 2)
	g.reading(13*time.Hour, 3)
	g.session("auto-1", 2*time.Hour, "Waypoint autopilot: work on WP-1")
	g.used("auto-1", 2*time.Hour)
	g.used("auto-1", 3*time.Hour)
	c := g.check()
	if len(c.Resets) != 1 {
		t.Fatalf("resets %+v: the drop to 0 is confirmed", c.Resets)
	}
	if c.ByPhase[GuardPhaseOver] != 0 || c.Breach {
		t.Errorf("by phase %v breach %v %v: under pace before the reset", c.ByPhase, c.Breach, c.Reasons)
	}
	if c.Hours[2].Phase != GuardPhaseUnder {
		t.Errorf("hour 2 phase %q, want under", c.Hours[2].Phase)
	}
	if c.Hours[2].Even == nil || math.Abs(*c.Hours[2].Even-31.2) > 0.2 {
		t.Errorf("hour 2 even %v, want the week's pace near 31.2", valueOf(c.Hours[2].Even))
	}
}

// A window wholly before a later reset gets the week's pace too.
func TestQuotaGuardWindowBeforeLaterReset(t *testing.T) {
	g := newGuardEnv(t)
	g.reading(-time.Hour, 20)
	g.reading(2*time.Hour, 24)
	g.reading(13*time.Hour, 34)
	g.reading(26*time.Hour, 0)
	g.reading(27*time.Hour, 1)
	g.reading(28*time.Hour, 2)
	c := g.check()
	reset := time.UnixMilli(g.reset)
	start := reset.Add(-quotaWeek)
	want := 100 * float64(g.from.Add(24*time.Hour).Sub(start)) / float64(quotaWeek)
	if c.WeekEven == nil || math.Abs(*c.WeekEven-want) > 0.1 {
		t.Errorf("window even %v, want %.1f", valueOf(c.WeekEven), want)
	}
	for i, h := range c.Hours {
		if h.Phase == GuardPhaseOver {
			t.Fatalf("hour %d over", i)
		}
	}
}

// Use between the last reading before a reset and the first one after it is
// counted: the line falls to 0 at the reset and rises to the first reading
// over that gap, and the points are placed by what was spent in it.
func TestQuotaGuardUseBeforeFirstReadingAfterReset(t *testing.T) {
	g := newGuardEnv(t)
	g.reading(-time.Hour, 80)
	g.reading(4*time.Hour, 80)
	g.reading(8*time.Hour, 40)
	g.reading(9*time.Hour, 41)
	g.reading(10*time.Hour, 42)
	g.session("mine", 5*time.Hour, "fix the login page")
	g.used("mine", 5*time.Hour)
	c := g.check()
	if len(c.Resets) != 1 {
		t.Fatalf("resets %+v", c.Resets)
	}
	if c.Points != 42 {
		t.Errorf("points %v, want 42 (0 to 40 over the gap, then 1 and 1)", c.Points)
	}
	if c.Person != 40 || c.Unexplained != 2 {
		t.Errorf("person %v unexplained %v, want 40 and 2", c.Person, c.Unexplained)
	}
	if c.WeekPercent == nil || *c.WeekPercent != 42 {
		t.Errorf("week percent %v, want 42", c.WeekPercent)
	}
}
