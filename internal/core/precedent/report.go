package precedent

import (
	"fmt"
	"math"
	"sort"
)

// ReportQuery configures RequestReport.
type ReportQuery struct {
	Project string
	Days    int
}

// KindCount summarizes volume for one request kind.
type KindCount struct {
	Kind  string `json:"kind"`
	Count int    `json:"count"`
}

// ProjectCount summarizes volume for one project (or personal scope).
type ProjectCount struct {
	Project string `json:"project"`
	Count   int    `json:"count"`
}

// StateCount summarizes volume for one request state.
type StateCount struct {
	State string `json:"state"`
	Count int    `json:"count"`
}

// BacklogStats reports currently open request backlog age statistics.
type BacklogStats struct {
	Open             int     `json:"open"`
	MedianAgeSeconds float64 `json:"median_age_seconds"`
	OldestAgeSeconds float64 `json:"oldest_age_seconds"`
	OlderThan24h     int     `json:"older_than_24h"`
	OlderThan7d      int     `json:"older_than_7d"`
}

// LatencyStats reports created-to-decided latency over decided requests in window.
type LatencyStats struct {
	Decided       int     `json:"decided"`
	MedianSeconds float64 `json:"median_seconds"`
	P90Seconds    float64 `json:"p90_seconds"`
}

// DeflectionStats reports pre-ask open-dedup and precedent deflections plus promotions.
type DeflectionStats struct {
	OpenDedupHits    int     `json:"open_dedup_hits"`
	PrecedentHits    int     `json:"precedent_hits"`
	TotalDeflections int     `json:"total_deflections"`
	DeflectionRate   float64 `json:"deflection_rate_pct"`
	PromotedCount    int     `json:"promoted_count"`
}

// AutonomyStats reports % of completed tasks resolved with 0 human escalations.
type AutonomyStats struct {
	CompletedTasks   int     `json:"completed_tasks"`
	AutonomousTasks  int     `json:"autonomous_tasks"`
	EscalatedTasks   int     `json:"escalated_tasks"`
	AutonomyRatePct  float64 `json:"autonomy_rate_pct"`
	TotalEscalations int     `json:"total_escalations"`
}

// RequestsReport is the full output of wp report requests / GET /api/v1/reports/requests.
type RequestsReport struct {
	Days       int             `json:"days"`
	Project    string          `json:"project,omitempty"`
	Total      int             `json:"total"`
	ByKind     []KindCount     `json:"by_kind"`
	ByProject  []ProjectCount  `json:"by_project"`
	ByState    []StateCount    `json:"by_state"`
	Backlog    BacklogStats    `json:"backlog"`
	Latency    LatencyStats    `json:"latency"`
	Deflection DeflectionStats `json:"deflection"`
	Autonomy   AutonomyStats   `json:"autonomy"`
}

// MedianFloat64 returns the median of vals, or 0 if empty. It does not mutate vals.
func MedianFloat64(vals []float64) float64 {
	return PercentileFloat64(vals, 0.5)
}

// PercentileFloat64 returns the p-th percentile (0 <= p <= 1) of vals using
// linear interpolation between closest ranks, or 0 if empty. Does not mutate vals.
func PercentileFloat64(vals []float64, p float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := make([]float64, len(vals))
	copy(cp, vals)
	sort.Float64s(cp)
	if p <= 0 {
		return cp[0]
	}
	if p >= 1 {
		return cp[len(cp)-1]
	}
	pos := p * float64(len(cp)-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo == hi {
		return cp[lo]
	}
	frac := pos - float64(lo)
	return cp[lo] + frac*(cp[hi]-cp[lo])
}

// RatePercent returns 100 * num / den rounded to 1 decimal place, or 0 when den <= 0.
func RatePercent(num, den int) float64 {
	if den <= 0 || num <= 0 {
		return 0
	}
	pct := float64(num) * 100.0 / float64(den)
	return math.Round(pct*10) / 10
}

// FormatAge renders a duration in seconds compactly (e.g. "45s", "12m", "3.5h", "2.1d").
func FormatAge(seconds float64) string {
	if seconds <= 0 {
		return "0s"
	}
	switch {
	case seconds < 60:
		return fmt.Sprintf("%.0fs", seconds)
	case seconds < 3600:
		return fmt.Sprintf("%.0fm", seconds/60)
	case seconds < 86400:
		return fmt.Sprintf("%.1fh", seconds/3600)
	default:
		return fmt.Sprintf("%.1fd", seconds/86400)
	}
}
