package main

import (
	"fmt"
	"time"
)

// gatewayMissSpanMax caps the time one unanswered poll is charged: the poll
// timer plus the HTTP client's own timeout is the longest a single poll can
// honestly take, so a runner that slept or stalled between polls can't have
// that gap counted as gateway downtime.
const gatewayMissSpanMax = 90 * time.Second

type gatewayPollMiss struct {
	at  time.Time
	dur time.Duration
}

// gatewayMissTracker decides when a gateway task has been unreachable for too
// long (WP-2154, WP-2362). It keeps two budgets: a consecutive streak that any
// good answer resets, and a sliding window that survives good answers so
// flapping reachability cannot keep a wedged task alive.
//
// Each miss is charged the wall time since the previous poll ended, which is
// the span the task went unanswered: the poll timer and the call together.
// The charge is floored at one poll interval (a clock stepping backward
// cannot make it negative) and capped at gatewayMissSpanMax. Both budgets
// add up these charges, never the wall clock between misses, so a runner
// that slept or stalled between polls spends neither on the gap (c10139).
type gatewayMissTracker struct {
	every     time.Duration
	streak    int
	streakDur time.Duration
	lastErr   string
	lastPoll  time.Time
	window    []gatewayPollMiss
}

func newGatewayMissTracker(start time.Time, every time.Duration) *gatewayMissTracker {
	return &gatewayMissTracker{every: every, lastPoll: start}
}

// answered records a poll that reached the gateway: the streak ends, the
// window keeps its misses until they age out.
func (m *gatewayMissTracker) answered(now time.Time) {
	m.streak, m.streakDur, m.lastErr, m.lastPoll = 0, 0, "", now
}

// missed records an unanswered poll at now and reports whether either budget
// is spent, with a line saying which.
func (m *gatewayMissTracker) missed(now time.Time, errText string) (detail string, tooLong bool) {
	span := min(max(now.Sub(m.lastPoll), m.every), gatewayMissSpanMax)
	m.lastPoll = now
	// The streak runs from its first miss, as the window's spans do from
	// theirs: the first miss starts it, each later one adds its span.
	if m.streak++; m.streak > 1 {
		m.streakDur += span
	}
	m.lastErr = errText

	cutoff := now.Add(-gatewayPollWindow)
	kept := 0
	var winDur time.Duration
	for _, w := range m.window {
		if !w.at.Before(cutoff) {
			m.window[kept] = w
			kept++
			winDur += w.dur
		}
	}
	m.window = append(m.window[:kept], gatewayPollMiss{at: now, dur: span})
	winDur += span
	winCount := len(m.window)

	if m.streak >= gatewayPollMaxMisses || (m.streak >= gatewayPollMinMisses && m.streakDur >= gatewayPollFailAfter) {
		return fmt.Sprintf("%d consecutive errors over %s; last: %s", m.streak, m.streakDur.Round(time.Second), m.lastErr), true
	}
	if winCount >= gatewayPollWindowMaxMisses || (winCount >= gatewayPollWindowMinMisses && winDur >= gatewayPollWindowFailAfter) {
		return fmt.Sprintf("%d unreachable polls (%s cumulative) within %s; last: %s", winCount, winDur.Round(time.Second), gatewayPollWindow.Round(time.Second), m.lastErr), true
	}
	return "", false
}

// inStreak reports whether the last poll went unanswered.
func (m *gatewayMissTracker) inStreak() bool { return m.streak > 0 }
