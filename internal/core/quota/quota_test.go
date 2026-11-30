package quota

import (
	"math"
	"testing"
	"time"
)

// quotaAt builds a week's readings: hours into the week, percent, session.
func quotaAt(reset time.Time, rs ...any) []Reading {
	start := reset.Add(-Week)
	var out []Reading
	for i := 0; i+2 < len(rs); i += 3 {
		out = append(out, Reading{
			At:    start.Add(time.Duration(rs[i].(float64) * float64(time.Hour))).UnixMilli(),
			Reset: reset.UnixMilli(), Pct: rs[i+1].(float64), Session: rs[i+2].(string),
		})
	}
	return out
}

func TestQuotaLineResets(t *testing.T) {
	reset := time.Date(2026, 11, 28, 17, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		readings  []any
		pct, used float64
		resets    int
	}{
		{"rising", []any{1.0, 5.0, "a", 2.0, 9.0, "a"}, 9, 9, 0},
		{"a session sees its own reading fall", []any{70.0, 97.0, "a", 72.0, 4.0, "a"}, 4, 101, 1},
		{"a session that was waiting repeats an old reading", []any{
			10.0, 20.0, "b", 70.0, 60.0, "a", 70.1, 20.0, "b", 71.0, 20.0, "b",
		}, 60, 60, 0},
		{"a lower reading among higher ones", []any{
			70.0, 60.0, "a", 70.1, 30.0, "b", 70.2, 61.0, "a", 71.0, 31.0, "c",
		}, 61, 61, 0},
		{"new sessions only, going on lower", []any{70.0, 97.0, "a", 72.0, 3.0, "b", 72.1, 4.0, "c"}, 97, 97, 0},
		{"new sessions only, still lower later", []any{70.0, 97.0, "a", 72.0, 3.0, "b", 72.5, 4.0, "c"}, 4, 101, 1},
		{"no session ids", []any{70.0, 97.0, "", 72.0, 3.0, "", 72.5, 3.0, ""}, 3, 100, 1},
		{"old readings after a reset", []any{
			69.0, 90.0, "b", 70.0, 97.0, "a", 72.0, 4.0, "a", 72.1, 97.0, "a2", 72.2, 90.0, "b", 72.3, 5.0, "a",
		}, 5, 102, 1},
		{"a session from after the reset repeats one use", []any{
			70.0, 97.0, "a", 72.0, 4.0, "b", 72.2, 4.0, "b", 72.5, 4.0, "b",
		}, 4, 101, 1},
		{"the old level repeated once after a reset", []any{
			70.0, 97.0, "a", 72.0, 4.0, "b", 72.2, 97.0, "a", 72.5, 4.0, "b", 73.0, 4.0, "b",
		}, 4, 101, 1},
		{"a stale reading waiting when the reset is seen", []any{
			70.0, 97.0, "a", 71.0, 80.0, "b", 72.0, 3.0, "a", 72.2, 80.0, "b", 72.4, 4.0, "a",
		}, 4, 101, 1},
		{"the reading that confirms the reset is stale", []any{
			70.0, 97.0, "a", 72.0, 3.0, "c", 72.5, 70.0, "d", 72.6, 4.0, "e",
		}, 4, 101, 1},
		{"a refused old reading repeated hours later", []any{
			70.0, 95.0, "x", 70.5, 97.0, "a", 72.0, 4.0, "a", 72.1, 97.0, "x", 74.0, 97.0, "x",
		}, 4, 101, 1},
		{"a session heard since the reset leaps", []any{
			70.0, 97.0, "a", 72.0, 4.0, "a", 72.5, 4.0, "b", 72.6, 30.0, "a",
		}, 30, 127, 1},
		{"a leap long after the reset, while another repeats its use", []any{
			70.0, 97.0, "a", 72.0, 4.0, "a", 72.8, 4.0, "a", 73.2, 30.0, "c",
		}, 30, 127, 1},
		{"two low readings hours apart", []any{70.0, 90.0, "a", 71.0, 20.0, "b", 77.0, 30.0, "c"}, 90, 90, 0},
		{"low readings hours apart that keep rising", []any{
			70.0, 90.0, "", 71.0, 20.0, "", 77.0, 30.0, "", 83.0, 38.0, "", 89.0, 45.0, "",
		}, 45, 135, 1},
		{"a low reading repeated hours apart", []any{70.0, 90.0, "a", 71.0, 20.0, "b", 77.0, 20.0, "c", 83.0, 20.0, "d"}, 90, 90, 0},
		{"two resets", []any{20.0, 50.0, "a", 21.0, 2.0, "a", 60.0, 40.0, "a", 61.0, 1.0, "a"}, 1, 91, 2},
	} {
		lines := LinesFrom(quotaAt(reset, tc.readings...), Week)
		if len(lines) != 1 {
			t.Fatalf("%s: %d lines", tc.name, len(lines))
		}
		l := lines[0]
		if l.Last().Pct != tc.pct || l.Used() != tc.used || len(l.Resets()) != tc.resets {
			t.Errorf("%s: at %.0f used %.0f resets %d, want %.0f %.0f %d", tc.name, l.Last().Pct, l.Used(), len(l.Resets()), tc.pct, tc.used, tc.resets)
		}
	}
}

func TestQuotaLinesWindows(t *testing.T) {
	first := time.Date(2026, 11, 21, 17, 0, 0, 0, time.UTC)
	next := first.Add(Week)
	rs := quotaAt(first, 100.0, 80.0, "a")
	rs = append(rs, quotaAt(next, 1.0, 3.0, "a")...)
	// A reading still naming the window that has ended.
	rs = append(rs, Reading{At: first.Add(2 * time.Hour).UnixMilli(), Reset: first.UnixMilli(), Pct: 80, Session: "b"})
	lines := LinesFrom(rs, Week)
	if len(lines) != 2 || lines[1].Last().Pct != 3 || len(lines[1].Resets()) != 0 {
		t.Fatalf("lines %+v", lines)
	}

	// An earlier still-open window appearing after Fresh silence switches the
	// builder, but when the later window resumes it continues its existing line
	// rather than starting a second line from zero (c7314).
	early := time.Date(2026, 11, 25, 17, 0, 0, 0, time.UTC)
	late := early.Add(48 * time.Hour)
	base := early.Add(-48 * time.Hour)
	rs2 := []Reading{
		{At: base.UnixMilli(), Reset: late.UnixMilli(), Pct: 50, Session: "a"},
		{At: base.Add(time.Hour).UnixMilli(), Reset: late.UnixMilli(), Pct: 5, Session: "a"},
		{At: base.Add(8 * time.Hour).UnixMilli(), Reset: early.UnixMilli(), Pct: 15, Session: "b"},
		{At: base.Add(9 * time.Hour).UnixMilli(), Reset: late.UnixMilli(), Pct: 10, Session: "a"},
	}
	got := LinesFrom(rs2, Week)
	if len(got) != 2 {
		t.Fatalf("got %d lines, want 2: %+v", len(got), got)
	}
	cur := got[len(got)-1]
	if cur.Reset != late.UnixMilli() || cur.Last().Pct != 10 || cur.Used() != 60 || len(cur.Resets()) != 1 {
		t.Errorf("resumed line reset=%v last=%.0f used=%.0f resets=%d, want reset=%v last=10 used=60 resets=1",
			time.UnixMilli(cur.Reset), cur.Last().Pct, cur.Used(), len(cur.Resets()), late)
	}
	if got[0].Reset != early.UnixMilli() {
		t.Errorf("first line ends %v, want %v", time.UnixMilli(got[0].Reset), early)
	}

	// The later window heard first and the earlier only after a Fresh
	// silence still come back earlier first, so Rate reads from its start
	// (c7348).
	rs3 := []Reading{
		{At: base.UnixMilli(), Reset: late.UnixMilli(), Pct: 5, Session: "a"},
		{At: base.Add(8 * time.Hour).UnixMilli(), Reset: early.UnixMilli(), Pct: 15, Session: "b"},
	}
	got = LinesFrom(rs3, Week)
	if len(got) != 2 || got[0].Reset != early.UnixMilli() || got[1].Reset != late.UnixMilli() {
		t.Fatalf("lines not in window order: %+v", got)
	}
	if _, span := Rate(got, base.Add(9*time.Hour).UnixMilli(), 24*time.Hour); span != time.Duration(base.Add(9*time.Hour).UnixMilli()-got[0].Start)*time.Millisecond {
		t.Errorf("span %v does not start at the earlier window", span)
	}
}

// A reading timed just before its window began still counts.
func TestQuotaReadingBeforeItsWindow(t *testing.T) {
	reset := time.Date(2026, 11, 28, 17, 0, 0, 0, time.UTC)
	l := LinesFrom(quotaAt(reset, -0.1, 12.0, "a"), Week)[0]
	if l.Last().Pct != 12 || l.Start != l.Last().At {
		t.Errorf("%+v", l)
	}
}

// Pace starts again at the first reading after a reset, not over the time
// the person was away before it.
func TestQuotaPaceBeginsAtTheFirstReadingAfterAReset(t *testing.T) {
	reset := time.Date(2026, 11, 28, 17, 0, 0, 0, time.UTC)
	rs := quotaAt(reset, 72.0, 97.0, "a", 120.0, 1.0, "a")
	l := LinesFrom(rs, Week)[0]
	if k := l.Last(); k.From != rs[1].At || len(l.Resets()) != 1 || l.Resets()[0] != rs[1].At || l.Even(k.From, k.At) != 0 {
		t.Errorf("from %v resets %v", time.UnixMilli(k.From), l.Resets())
	}
}

// Time at the limit stays out of the rate when nothing was posted during it.
func TestQuotaRateLeavesOutUnreportedTimeAtTheLimit(t *testing.T) {
	first := time.Date(2026, 11, 21, 17, 0, 0, 0, time.UTC)
	next := first.Add(Week)
	now := first.Add(time.Hour).UnixMilli()
	rate := func(rs ...Reading) float64 {
		r, _ := Rate(LinesFrom(append(rs, quotaAt(next, 1.0, 1.0, "a")...), Week), now, 24*time.Hour)
		return r * float64(time.Hour.Milliseconds())
	}
	quiet := rate(quotaAt(first, 96.0, 100.0, "a")...)
	posted := rate(quotaAt(first, 96.0, 100.0, "a", 167.9, 100.0, "a")...)
	if math.Abs(quiet-posted) > 0.05 {
		t.Errorf("rate %.3f with nothing posted at the limit, %.3f with", quiet, posted)
	}
	// Reset while blocked: the wait for it is no idle time either.
	l := LinesFrom(quotaAt(next, 10.0, 100.0, "a", 100.0, 1.0, "a"), Week)
	if r, _ := Rate(l, l[0].SeenAt, 24*time.Hour); r*float64(time.Hour.Milliseconds()) < 5 {
		t.Errorf("rate %.3f after a reset at the limit", r*float64(time.Hour.Milliseconds()))
	}
}

// A session repeating its use from before a reset doesn't make the reading
// since any newer.
func TestQuotaSeenIgnoresRepeats(t *testing.T) {
	reset := time.Date(2026, 11, 28, 17, 0, 0, 0, time.UTC)
	rs := quotaAt(reset, 70.0, 97.0, "a", 70.5, 97.0, "c", 72.0, 4.0, "a", 80.0, 97.0, "c")
	if l := LinesFrom(rs, Week)[0]; l.Last().Pct != 4 || l.SeenAt != rs[2].At {
		t.Errorf("at %.0f seen %v, want 4 at %v", l.Last().Pct, time.UnixMilli(l.SeenAt), time.UnixMilli(rs[2].At))
	}
}

func TestQuotaRateWeighsRecentUse(t *testing.T) {
	reset := time.Date(2026, 11, 28, 17, 0, 0, 0, time.UTC)
	start := reset.Add(-Week)
	at := func(h float64) int64 { return start.Add(time.Duration(h * float64(time.Hour))).UnixMilli() }
	perHour := func(lines []*Line, h float64) float64 {
		r, _ := Rate(lines, at(h), 24*time.Hour)
		return r * float64(time.Hour.Milliseconds())
	}
	// 40 points in the first day, then 4 in the second: the second counts twice.
	got := perHour(LinesFrom(quotaAt(reset, 24.0, 40.0, "a", 48.0, 44.0, "a"), Week), 48)
	if want := (40*0.5 + 4.0) / (24*0.5 + 24); math.Abs(got-want) > 0.001 {
		t.Errorf("rate %.3f, want %.3f", got, want)
	}
	// Time at the limit says nothing about the rate.
	got = perHour(LinesFrom(quotaAt(reset, 50.0, 100.0, "a", 100.0, 100.0, "a"), Week), 100)
	if math.Abs(got-2) > 0.001 {
		t.Errorf("rate at the limit %.3f, want 2", got)
	}
}
