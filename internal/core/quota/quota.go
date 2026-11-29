// Package quota turns the status line's usage readings into one line per quota
// window.
//
// The readings are not one rising series: the quota can be reset in the middle
// of a window (the use falls, the window's end stays), and a session that has
// been waiting repeats the use it last heard. Everything that reads
// quota_samples for a level, a rise, a rate or an even pace reads it through
// these lines (WP-1864, WP-ADR160).
package quota

import (
	"cmp"
	"math"
	"slices"
	"time"
)

const (
	// Week is the length of the seven-day window.
	Week = 7 * 24 * time.Hour
	// Fresh is how old a quota reading the limits still trust.
	Fresh = 6 * time.Hour
)

const (
	// resetDrop: points under the window's level that say the quota was
	// reset, not that a reading is a little behind.
	resetDrop = 10.0
	// resetHold: how long lower readings must go on, with none at the old
	// level between them, to count as a reset when no session saw its own
	// reading fall.
	resetHold = 15 * time.Minute
	// holdGap: lower readings this far apart don't go on from one another,
	// unless they keep rising: see risesToReset.
	holdGap = time.Hour
	// risesToReset: lower readings that rose this many times running, however
	// far apart, show a reset where the quota was read only now and then.
	risesToReset = 2
	// leap: points a reading must be above what is known to be used since a
	// reset to read as one from before it.
	leap = 2 * resetDrop
	// staleWithin: this soon after a reset, a leap back toward the level
	// before it is a reading from before it, unless its session has been
	// heard since.
	staleWithin = time.Hour
	// fullAt: at this level nothing more can be used, so the time says
	// nothing about how fast the person uses it.
	fullAt = 99.5
)

// Reading is one stored status line sample.
type Reading struct {
	At, Reset int64
	Pct       float64
	Session   string
}

// Knot is a window's use at a time. From is when the pace it belongs to
// began: the window's start, or the first reading after the last reset before
// it (when the reset itself happened isn't known; this is the latest it can
// have been). A knot with Zeroed set stands for such a reset, not for a
// reading, and is timed at the last reading before it.
type Knot struct {
	At     int64
	Pct    float64
	From   int64
	Zeroed bool
}

// Line is one window's readings: a line rising from 0 at its start, and
// again from 0 at each reset inside it.
type Line struct {
	Start, Reset int64
	Knots        []Knot
	// SeenAt is the latest reading counted: one a session repeats from
	// before a reset, or one still in doubt, confirms nothing.
	SeenAt int64
}

// Last is the latest knot.
func (l *Line) Last() Knot { return l.Knots[len(l.Knots)-1] }

// Resets are the times pace began again inside the window, one for each
// reset of the quota.
func (l *Line) Resets() []int64 {
	var out []int64
	for _, k := range l.Knots {
		if k.Zeroed {
			out = append(out, k.From)
		}
	}
	return out
}

// Used is all the quota the window has used, over every reset.
func (l *Line) Used() float64 {
	total := 0.0
	for i := 1; i < len(l.Knots); i++ {
		total += l.Rise(i)
	}
	return total
}

// Rise is what was used between knot i-1 and knot i. A reset gives none back.
func (l *Line) Rise(i int) float64 {
	if l.Knots[i].Zeroed {
		return 0
	}
	return max(0, l.Knots[i].Pct-l.Knots[i-1].Pct)
}

// FromAt is when the pace at t began.
func (l *Line) FromAt(t int64) int64 {
	for i := len(l.Knots) - 1; i >= 0; i-- {
		if l.Knots[i].At <= t {
			return l.Knots[i].From
		}
	}
	return l.Start
}

// At is the window's use at t: the line between the readings around t, the
// last reading after them.
func (l *Line) At(t int64) float64 {
	k := l.Knots
	for i := 1; i < len(k); i++ {
		if t <= k[i].At {
			span := float64(k[i].At - k[i-1].At)
			if span <= 0 {
				return k[i].Pct
			}
			return k[i-1].Pct + (k[i].Pct-k[i-1].Pct)*float64(t-k[i-1].At)/span
		}
	}
	return l.Last().Pct
}

// Seen is the latest reading taken by t, as the gates had it then.
func (l *Line) Seen(t int64) (Knot, bool) {
	for i := len(l.Knots) - 1; i >= 1; i-- {
		if k := l.Knots[i]; k.At <= t && !k.Zeroed {
			return k, true
		}
	}
	return Knot{}, false
}

// Even is an even pace's share at t of a quota that was whole at from and is
// to last to the window's end.
func (l *Line) Even(from, t int64) float64 {
	if l.Reset <= from {
		return 100
	}
	return max(0, min(100, 100*float64(t-from)/float64(l.Reset-from)))
}

// builder adds readings to a window's line, telling resets from readings
// that are behind.
type builder struct {
	line *Line
	// heard is each session's latest reading and the resets seen when it came.
	heard map[string]report
	// pending are lower readings not yet taken as a reset.
	pending []Reading
	// highAt is the latest reading at the window's level and roseAt when the
	// level last rose; before is the level the last reset ended.
	highAt int64
	roseAt int64
	before float64
	resets int
}

type report struct {
	pct float64
	// since is when the session first reported pct.
	since  int64
	resets int
}

// newBuilder starts the line of the window ending at reset. The window began
// length before that, or at its first reading where that is earlier (the
// clocks that name the two differ).
func newBuilder(reset, first int64, length time.Duration) *builder {
	start := min(first, reset-length.Milliseconds())
	return &builder{
		line:  &Line{Start: start, Reset: reset, Knots: []Knot{{At: start, From: start}}},
		heard: map[string]report{}, highAt: start,
	}
}

func (b *builder) add(r Reading) {
	l := b.line
	prev, known := b.heard[r.Session]
	known = known && r.Session != ""
	repeat := known && prev.pct == r.Pct
	// heardSince: the session has reported since the last reset.
	heardSince := known && prev.resets == b.resets
	if repeat && prev.resets < b.resets {
		return // what it heard before the reset
	}
	since := r.At
	if repeat {
		since = prev.since
	}
	b.heard[r.Session] = report{r.Pct, since, b.resets}
	level := l.Last().Pct
	if r.Pct <= level-resetDrop {
		if n := len(b.pending); n > 0 && r.At-b.pending[n-1].At > holdGap.Milliseconds() && r.Pct <= b.pending[n-1].Pct {
			b.pending = nil
		}
		switch {
		case known && prev.pct-r.Pct >= resetDrop:
			b.zero(r)
		case repeat && since <= b.roseAt: // heard before the level got there
		case b.confirms(r):
			b.zero(r)
		default:
			b.pending = append(b.pending, r)
		}
		return
	}
	if b.resets > 0 && !heardSince && r.Pct <= b.before && r.Pct-level >= leap &&
		r.At-l.Last().From < staleWithin.Milliseconds() {
		b.stale(r.Session)
		return
	}
	b.pending = nil
	b.highAt = r.At
	b.push(r.At, r.Pct)
}

// confirms says whether r and the lower readings pending show a reset: they
// went on, none more than holdGap after the one before, for resetHold, or
// sparse ones rose risesToReset times running, which a stale reading
// repeated does not.
func (b *builder) confirms(r Reading) bool {
	since := append(b.pending[:len(b.pending):len(b.pending)], r)
	held, rising := true, true
	for i := 1; i < len(since); i++ {
		held = held && since[i].At-since[i-1].At <= holdGap.Milliseconds()
		rising = rising && since[i].Pct > since[i-1].Pct
	}
	return len(since) > 1 && held && r.At-since[0].At >= resetHold.Milliseconds() ||
		len(since) > risesToReset && rising
}

func (b *builder) push(at int64, pct float64) {
	last := b.line.Last()
	if pct > last.Pct {
		b.roseAt = at
	}
	b.line.SeenAt = max(b.line.SeenAt, at)
	b.line.Knots = append(b.line.Knots, Knot{At: at, Pct: max(last.Pct, pct), From: last.From})
}

// stale marks a session's latest report as one from before the last reset, so
// its repeats are left out.
func (b *builder) stale(session string) {
	if h, ok := b.heard[session]; ok && session != "" {
		h.resets = b.resets - 1
		b.heard[session] = h
	}
}

// zero starts the line again: the quota was reset after the last reading at
// the old level, and r and the readings pending are what was used since. One
// far above the least of them is from before the reset, as use never falls.
func (b *builder) zero(r Reading) {
	b.before = b.line.Last().Pct
	b.resets++
	since := append(b.pending, r)
	least := slices.MinFunc(since, func(x, y Reading) int { return cmp.Compare(x.Pct, y.Pct) }).Pct
	old := func(p Reading) bool { return p.Pct-least >= leap }
	from := since[slices.IndexFunc(since, func(p Reading) bool { return !old(p) })].At
	b.line.Knots = append(b.line.Knots, Knot{At: b.highAt, From: from, Zeroed: true})
	for _, p := range since {
		if old(p) {
			b.stale(p.Session)
			continue
		}
		b.push(p.At, p.Pct)
		if p.Session != "" {
			b.heard[p.Session] = report{p.Pct, p.At, b.resets}
		}
	}
	b.pending = nil
	b.highAt = r.At
}

// LinesFrom splits readings, oldest first, into windows, returned in the
// order the windows end whatever order they were heard in. Readings of one
// window can name its end a little apart; one more than an hour later is the
// next window, and a stale one naming an earlier window is left out, unless
// nothing has named the later one in Fresh and the earlier is still to
// come.
func LinesFrom(readings []Reading, length time.Duration) []*Line {
	var lines []*Line
	var builders []*builder
	var b *builder
	hour := time.Hour.Milliseconds()
	for _, r := range readings {
		switch {
		case b != nil && r.Reset < b.line.Reset-hour && (r.Reset <= r.At || r.At-b.line.SeenAt < Fresh.Milliseconds()):
			continue
		case b == nil || r.Reset > b.line.Reset+hour || r.Reset < b.line.Reset-hour:
			idx := slices.IndexFunc(builders, func(x *builder) bool {
				return r.Reset >= x.line.Reset-hour && r.Reset <= x.line.Reset+hour
			})
			if idx >= 0 {
				// Resumed where it was: lines stay in window order.
				b = builders[idx]
			} else {
				b = newBuilder(r.Reset, r.At, length)
				at, _ := slices.BinarySearchFunc(builders, r.Reset, func(x *builder, t int64) int { return cmp.Compare(x.line.Reset, t) })
				builders = slices.Insert(builders, at, b)
				lines = slices.Insert(lines, at, b.line)
			}
		}
		b.add(r)
	}
	return lines
}

// Rate is how fast quota was being used as of to, in points a
// millisecond: the use over the lines' time, each moment counting half as much
// as one halfLife later. A rise is spread over the time between its readings,
// and the time after the last reading counts as unused. Time at the limit
// counts for neither: between two readings there, from a window's last such
// reading to its end, and from one before a reset to the first reading after
// it. span is the time from the first line's start to to, unweighted and with
// the time at the limit in it: how far back the rate can see, so an earlier
// window gives one that has only just begun something to go by.
func Rate(lines []*Line, to int64, halfLife time.Duration) (rate float64, span time.Duration) {
	if len(lines) == 0 || to <= lines[0].Start {
		return 0, 0
	}
	h := float64(halfLife.Milliseconds())
	weigh := func(t int64) float64 { return math.Exp2(-float64(max(0, to-t)) / h) }
	between := func(a, b int64) float64 { return h / math.Ln2 * (weigh(b) - weigh(a)) }
	used, watched := 0.0, between(lines[0].Start, to)
	for j, l := range lines {
		for i := 1; i < len(l.Knots); i++ {
			a, b := l.Knots[i-1], l.Knots[i]
			if b.Zeroed {
				continue
			}
			from, till := min(a.At, to), min(b.At, to)
			if a.Pct >= fullAt {
				watched -= between(from, till)
				continue
			}
			// Blocked until a reset at some time between the two.
			blocked := a.Zeroed && l.Knots[i-2].Pct >= fullAt
			if blocked {
				watched -= between(from, till)
			}
			if rise := l.Rise(i); b.At > a.At && !blocked {
				used += rise * between(from, till) / float64(b.At-a.At)
			} else if b.At <= to {
				used += rise * weigh(b.At)
			}
		}
		// Blocked from the last reading to the window's end, or to the next
		// window's first reading.
		if last := l.Last(); last.Pct >= fullAt {
			till := min(l.Reset, to)
			if j+1 < len(lines) {
				till = min(till, lines[j+1].Knots[1].At)
			}
			if last.At < till {
				watched -= between(last.At, till)
			}
		}
	}
	span = time.Duration(to-lines[0].Start) * time.Millisecond
	if watched <= 0 {
		return 0, span
	}
	return used / watched, span
}
