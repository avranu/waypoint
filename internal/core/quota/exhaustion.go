package quota

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

const (
	// DefaultNearExhaustionPct is the default Claude quota usage percentage at
	// which a window is treated as nearing exhaustion for review fallbacks
	// (WP-1081): 85% used leaves 15% headroom before a mid-turn cutoff.
	DefaultNearExhaustionPct = 85.0
	// HardExhaustionFloorPct is the upper bound for the nearing-exhaustion
	// threshold even during the week-end ramp, preventing 100% mid-turn cutoffs.
	HardExhaustionFloorPct = 95.0
	// ExhaustedPct is the usage level at or above which a window is considered
	// exhausted (matching fullAt in quota.go).
	ExhaustedPct = fullAt
	// weekEndMarginPct keeps the weekly skip threshold 5 points below a ramped
	// week cap during the final week_end_hours before reset so remaining quota
	// gets spent in full (Goal #215) without triggering mid-turn cutoffs.
	weekEndMarginPct = 5.0
)

// ExhaustionInput is the pure snapshot used to decide (with zero tokens)
// whether Claude Code quota is nearing exhaustion.
type ExhaustionInput struct {
	Now          time.Time
	FiveHourPct  *float64
	FiveResetsAt *time.Time
	WeekPct      *float64
	WeekResetsAt *time.Time
	// Configured autopilot limits (0 = turned off; used to honor tighter limits
	// and the week-end ramp).
	FiveHourMax  float64
	WeekMax      float64
	WeekEndHours float64
}

// ExhaustionDecision is the zero-token verdict from NearExhaustion.
type ExhaustionDecision struct {
	Low           bool
	Window        string    // "five_hour", "seven_day", "both", or ""
	FiveThreshold float64   // effective threshold used for five-hour window
	WeekThreshold float64   // effective threshold used for weekly window
	ResetAt       time.Time // when the triggering window(s) reset; zero if unknown
	Reason        string
}

// NearExhaustion decides deterministically (using zero tokens) whether the
// person's Claude Code quota is nearing exhaustion in either the five-hour or
// seven-day window, and when the triggering window(s) reset (WP-1081).
//
// When no fresh quota readings exist, Low is false so unknown data never
// silently skips reviews.
func NearExhaustion(in ExhaustionInput) ExhaustionDecision {
	var dec ExhaustionDecision
	fiveThresh := fiveHourExhaustionThreshold(in.FiveHourMax)
	weekThresh := weekExhaustionThreshold(in.WeekMax, in.WeekEndHours, in.WeekResetsAt, in.Now)
	dec.FiveThreshold = fiveThresh
	dec.WeekThreshold = weekThresh

	var reasons []string
	var fiveLow, weekLow bool

	if in.FiveHourPct != nil && *in.FiveHourPct >= fiveThresh && (in.FiveResetsAt == nil || in.FiveResetsAt.After(in.Now)) {
		fiveLow = true
		part := fmt.Sprintf("five-hour Claude quota is at %.0f%% (threshold %.0f%%)", *in.FiveHourPct, fiveThresh)
		if in.FiveResetsAt != nil && in.FiveResetsAt.After(in.Now) {
			part += " until reset at " + in.FiveResetsAt.UTC().Format("15:04 UTC")
			if in.FiveResetsAt.After(dec.ResetAt) {
				dec.ResetAt = in.FiveResetsAt.UTC()
			}
		}
		reasons = append(reasons, part)
	}
	if in.WeekPct != nil && *in.WeekPct >= weekThresh && (in.WeekResetsAt == nil || in.WeekResetsAt.After(in.Now)) {
		weekLow = true
		part := fmt.Sprintf("weekly Claude quota is at %.0f%% (threshold %.0f%%)", *in.WeekPct, weekThresh)
		if in.WeekResetsAt != nil && in.WeekResetsAt.After(in.Now) {
			part += " until reset at " + in.WeekResetsAt.UTC().Format("Jan 2 15:04 UTC")
			if in.WeekResetsAt.After(dec.ResetAt) {
				dec.ResetAt = in.WeekResetsAt.UTC()
			}
		}
		reasons = append(reasons, part)
	}

	switch {
	case fiveLow && weekLow:
		dec.Low, dec.Window = true, "both"
	case fiveLow:
		dec.Low, dec.Window = true, "five_hour"
	case weekLow:
		dec.Low, dec.Window = true, "seven_day"
	}
	dec.Reason = strings.Join(reasons, "; ")
	return dec
}

// EvalWindows evaluates whether active five-hour or seven-day Claude Code
// quota windows are tight, honoring quotaOffUntil (when active, only literal
// >=ExhaustedPct windows are tight; otherwise NearExhaustion applies).
// Both server delegation/pulse evaluation and local PreToolUse hooks call this
// so thresholds, week-end ramp, and quota-off rules stay identical (WP-2722).
func EvalWindows(in ExhaustionInput, quotaOffUntil *time.Time) ExhaustionDecision {
	if quotaOffUntil != nil && quotaOffUntil.After(in.Now) {
		var dec ExhaustionDecision
		fiveFull := in.FiveHourPct != nil && *in.FiveHourPct >= ExhaustedPct && (in.FiveResetsAt == nil || in.FiveResetsAt.After(in.Now))
		weekFull := in.WeekPct != nil && *in.WeekPct >= ExhaustedPct && (in.WeekResetsAt == nil || in.WeekResetsAt.After(in.Now))
		if !fiveFull && !weekFull {
			return dec
		}
		var reasons []string
		if fiveFull {
			part := fmt.Sprintf("five-hour Claude quota is at %.0f%%", *in.FiveHourPct)
			if in.FiveResetsAt != nil && in.FiveResetsAt.After(in.Now) {
				part += " until reset at " + in.FiveResetsAt.UTC().Format("15:04 UTC")
				dec.ResetAt = in.FiveResetsAt.UTC()
			}
			reasons = append(reasons, part)
		}
		if weekFull {
			part := fmt.Sprintf("weekly Claude quota is at %.0f%%", *in.WeekPct)
			if in.WeekResetsAt != nil && in.WeekResetsAt.After(in.Now) {
				part += " until reset at " + in.WeekResetsAt.UTC().Format("Jan 2 15:04 UTC")
				if in.WeekResetsAt.After(dec.ResetAt) {
					dec.ResetAt = in.WeekResetsAt.UTC()
				}
			}
			reasons = append(reasons, part)
		}
		switch {
		case fiveFull && weekFull:
			dec.Low, dec.Window = true, "both"
		case fiveFull:
			dec.Low, dec.Window = true, "five_hour"
		default:
			dec.Low, dec.Window = true, "seven_day"
		}
		dec.Reason = strings.Join(reasons, "; ")
		return dec
	}
	return NearExhaustion(in)
}

func fiveHourExhaustionThreshold(fiveMax float64) float64 {
	if fiveMax > 0 && fiveMax < DefaultNearExhaustionPct {
		return fiveMax
	}
	return DefaultNearExhaustionPct
}

func weekExhaustionThreshold(weekMax, weekEndHours float64, weekResetsAt *time.Time, now time.Time) float64 {
	base := DefaultNearExhaustionPct
	if weekMax > 0 && weekMax < base {
		base = weekMax
	}
	// A week_max of 100 (or more) ramps too: it is the loosest setting, and
	// leaving it out of the ramp kept it at the base to the reset, so it
	// skipped reviews earlier than a tighter one (audit 4123.7).
	if weekMax <= 0 || weekEndHours <= 0 || weekResetsAt == nil {
		return base
	}
	weekMax = min(weekMax, 100)
	left := weekResetsAt.Sub(now).Hours()
	if left >= weekEndHours {
		return base
	}
	rampedCap := weekMax + (100-weekMax)*min(1, (weekEndHours-max(left, 0))/weekEndHours)
	rampedThresh := rampedCap - weekEndMarginPct
	if rampedThresh < base {
		return base
	}
	if rampedThresh > HardExhaustionFloorPct {
		return HardExhaustionFloorPct
	}
	return rampedThresh
}

// FollowupDedupeKey produces a deterministic 16-hex-char deduplication key for
// a deferred pre-PR quota follow-up task based on (repo, branch, headSHA), or
// (origKey, repo, branch) when headSHA is unavailable (WP-2393).
func FollowupDedupeKey(origKey, repo, branch, headSHA string) string {
	var raw string
	if strings.TrimSpace(headSHA) != "" {
		raw = strings.ToLower(strings.TrimSpace(repo)) + "\x00" + strings.TrimSpace(branch) + "\x00" + strings.ToLower(strings.TrimSpace(headSHA))
	} else {
		raw = strings.ToLower(strings.TrimSpace(origKey)) + "\x00" + strings.ToLower(strings.TrimSpace(repo)) + "\x00" + strings.TrimSpace(branch)
	}
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:8])
}
