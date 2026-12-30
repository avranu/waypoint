package quota

import (
	"slices"
	"strings"
	"time"
)

// PoolState classifies a quota pool's current dispatch eligibility so every
// Layer 1 caller (babysitters, pre-PR audits, bot reviews, runner claims)
// evaluates availability through one canonical decision model (WP-2999,
// WP-ADR151).
type PoolState string

const (
	// PoolAvailable means the pool has headroom and is not held or exhausted.
	PoolAvailable PoolState = "available"
	// PoolPaceHeld means the pool is deferred by a temporary pacing or ceiling
	// hold (e.g. PauseWeek, PauseFiveHour, PauseWeekMax).
	PoolPaceHeld PoolState = "pace_held"
	// PoolPauseGuarded means a live runaway-spend emergency brake (PauseGuard)
	// is active on this pool; cross-pool failover to other paid pools is halted
	// until lifted (Audit 7301.4).
	PoolPauseGuarded PoolState = "pause_guarded"
	// PoolExhausted means the pool hit a hard usage limit, >=99% exhaustion,
	// runtime limit backoff, or fleet-wide no_model_at_bar cooldown.
	PoolExhausted PoolState = "exhausted"
)

// PoolAvailability is the canonical snapshot of a single quota pool at a point
// in time.
type PoolAvailability struct {
	Pool        string
	State       PoolState
	HoldKind    string    // e.g. "week_pace", "five_hour", "guard", "runtime_limit", "spent", "full", "fleet_no_bar"
	Reason      string    // human-readable wait/hold text
	Until       time.Time // expected lift/recheck timestamp (zero if unknown)
	RunnerReady bool      // at least one online non-draining runner can take work on this pool
}

// Blocked reports whether the pool is currently held or exhausted.
func (a PoolAvailability) Blocked() bool {
	return a.State != "" && a.State != PoolAvailable
}

// Usable reports whether work can be dispatched onto this pool right now.
func (a PoolAvailability) Usable() bool {
	return (a.State == "" || a.State == PoolAvailable) && a.RunnerReady
}

// PoolCandidate is an ordered execution target evaluated by SelectAvailablePool.
type PoolCandidate struct {
	CLI    string
	Model  string
	Pool   string
	Family string
}

// FallbackOptions tunes cross-pool fallback selection.
type FallbackOptions struct {
	// ExcludeFamilies skips candidates whose Family matches any entry
	// (case-insensitive), enforcing cross-family review/audit separation.
	ExcludeFamilies []string
}

// FallbackDecision is the pure result of SelectAvailablePool.
type FallbackDecision struct {
	Chosen     *PoolCandidate
	FellBack   bool
	AllBlocked bool
	WaitReason string
	WaitUntil  time.Time
}

// SelectAvailablePool chooses the first usable execution target across primary
// and ordered fallback candidates. Both PoolPaceHeld and PoolExhausted trigger
// cross-pool failover whenever an eligible alternate pool is usable, preventing
// single-pool pace holds from stalling work while healthy pools sit idle
// (WP-2999).
func SelectAvailablePool(now time.Time, primary PoolCandidate, fallbacks []PoolCandidate, avail map[string]PoolAvailability, opts FallbackOptions) FallbackDecision {
	excluded := func(family string) bool {
		if family == "" || len(opts.ExcludeFamilies) == 0 {
			return false
		}
		return slices.ContainsFunc(opts.ExcludeFamilies, func(ex string) bool {
			return strings.EqualFold(strings.TrimSpace(ex), strings.TrimSpace(family))
		})
	}

	if pa, ok := avail[primary.Pool]; ok && pa.Usable() && !excluded(primary.Family) {
		c := primary
		return FallbackDecision{Chosen: &c, FellBack: false}
	}
	if pa, ok := avail[primary.Pool]; ok && pa.State == PoolPauseGuarded {
		return FallbackDecision{
			AllBlocked: true,
			WaitReason: pa.Reason,
			WaitUntil:  pa.Until,
		}
	}

	var earliest time.Time
	var earliestWait string
	var anyWait string
	consider := func(a PoolAvailability) {
		if a.Reason == "" {
			return
		}
		if anyWait == "" {
			anyWait = a.Reason
		}
		if a.Until.After(now) && (earliest.IsZero() || a.Until.Before(earliest)) {
			earliest, earliestWait = a.Until, a.Reason
		}
	}
	if pa, ok := avail[primary.Pool]; ok && pa.Blocked() {
		consider(pa)
	}

	for _, cand := range fallbacks {
		if excluded(cand.Family) {
			continue
		}
		ca, ok := avail[cand.Pool]
		if !ok {
			continue
		}
		if ca.Usable() {
			c := cand
			return FallbackDecision{Chosen: &c, FellBack: true}
		}
		if ca.Blocked() && ca.RunnerReady {
			consider(ca)
		}
	}

	wait := earliestWait
	if wait == "" {
		wait = anyWait
	}
	return FallbackDecision{
		AllBlocked: true,
		WaitReason: wait,
		WaitUntil:  earliest,
	}
}
