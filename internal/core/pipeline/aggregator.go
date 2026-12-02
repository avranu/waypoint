package pipeline

import (
	"slices"
	"strings"
	"unicode"
)

// AggregatedFinding is a single finding processed by the deterministic panel
// aggregator (deduplication, max-severity preservation, consensus ranking, and
// cap enforcement; WP-2068).
type AggregatedFinding struct {
	Title        string   `json:"title"`
	Path         string   `json:"path,omitempty"`
	Line         int      `json:"line,omitempty"`
	Severity     string   `json:"severity"`
	Problem      string   `json:"problem"`
	From         []string `json:"from,omitempty"`
	Consensus    int      `json:"consensus,omitempty"`
	DropReason   string   `json:"drop_reason,omitempty"`
	origOrder    int
	sourceChecks map[string]bool
}

var aggSeverityOrder = map[string]int{
	"critical": 0,
	"high":     1,
	"medium":   2,
	"low":      3,
}

func aggSeverityRank(sev string) int {
	if r, ok := aggSeverityOrder[strings.ToLower(strings.TrimSpace(sev))]; ok {
		return r
	}
	return 2 // default medium
}

func normalizeAggSeverity(sev string) string {
	s := strings.ToLower(strings.TrimSpace(sev))
	if _, ok := aggSeverityOrder[s]; ok {
		return s
	}
	return "medium"
}

// AggregateFindings deduplicates overlapping findings from distinct checks
// (same path, lines within 5 lines or missing, and overlapping claim tokens),
// preserves the worst severity across merged items, boosts multi-check
// consensus in ranking, and enforces maxFindings (defaulting to
// DefaultAggregatorMaxFindings when <= 0).
//
// Findings from the same check are never merged with each other.
func AggregateFindings(in []AggregatedFinding, maxFindings int) (kept, dropped []AggregatedFinding) {
	if len(in) == 0 {
		return nil, nil
	}
	if maxFindings <= 0 {
		maxFindings = DefaultAggregatorMaxFindings
	}

	var merged []AggregatedFinding
	for i, raw := range in {
		item := raw
		item.Severity = normalizeAggSeverity(item.Severity)
		item.Path = strings.TrimPrefix(strings.TrimSpace(item.Path), "./")
		item.origOrder = i
		item.From = slices.Clone(raw.From)
		item.sourceChecks = checksOfFrom(item.From)

		hit := -1
		for idx := range merged {
			if canMergeFindings(merged[idx], item) {
				hit = idx
				break
			}
		}
		if hit < 0 {
			item.Consensus = max(1, len(item.sourceChecks))
			merged = append(merged, item)
			continue
		}

		dst := &merged[hit]
		// Preserve worst severity while retaining BOTH descriptions so no defect
		// detail is silently dropped when two checks corroborate a location (M3).
		otherProblem := strings.TrimSpace(item.Problem)
		if aggSeverityRank(item.Severity) < aggSeverityRank(dst.Severity) {
			otherProblem = strings.TrimSpace(dst.Problem)
			dst.Severity = item.Severity
			if strings.TrimSpace(item.Title) != "" {
				dst.Title = item.Title
			}
			if strings.TrimSpace(item.Problem) != "" {
				dst.Problem = item.Problem
			}
			if item.Line > 0 {
				dst.Line = item.Line
			}
		}
		if otherProblem != "" && !strings.Contains(dst.Problem, otherProblem) {
			dst.Problem = strings.TrimSpace(dst.Problem) + "\nAlso noted: " + otherProblem
		}
		for _, id := range item.From {
			if !slices.Contains(dst.From, id) {
				dst.From = append(dst.From, id)
			}
		}
		for ck := range item.sourceChecks {
			dst.sourceChecks[ck] = true
		}
		dst.Consensus = max(1, len(dst.sourceChecks))
	}

	// Rank: severity ASC (critical first), consensus DESC (multi-check corroborated first), original order ASC.
	slices.SortStableFunc(merged, func(a, b AggregatedFinding) int {
		if c := aggSeverityRank(a.Severity) - aggSeverityRank(b.Severity); c != 0 {
			return c
		}
		if c := b.Consensus - a.Consensus; c != 0 {
			return c
		}
		return a.origOrder - b.origOrder
	})

	if len(merged) <= maxFindings {
		return merged, nil
	}
	kept = slices.Clone(merged[:maxFindings])
	dropped = slices.Clone(merged[maxFindings:])
	for i := range dropped {
		dropped[i].DropReason = "capped by panel aggregator"
	}
	return kept, dropped
}

func checksOfFrom(from []string) map[string]bool {
	m := make(map[string]bool)
	for _, id := range from {
		ck, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(id)), ".")
		if ck != "" {
			m[ck] = true
		}
	}
	return m
}

func canMergeFindings(a, b AggregatedFinding) bool {
	if a.Path == "" || b.Path == "" || !strings.EqualFold(a.Path, b.Path) {
		return false
	}
	// Never merge a file-wide (line 0) finding with a specific line finding (M3).
	if (a.Line == 0) != (b.Line == 0) {
		return false
	}
	if a.Line > 0 && b.Line > 0 {
		diff := a.Line - b.Line
		if diff < 0 {
			diff = -diff
		}
		if diff > 5 {
			return false
		}
	}
	// Never merge two findings produced by the same check.
	for ck := range a.sourceChecks {
		if b.sourceChecks[ck] {
			return false
		}
	}
	if a.Line == 0 && b.Line == 0 {
		return claimsOverlapRatio(a.Title+" "+a.Problem, b.Title+" "+b.Problem, 4, 0.70)
	}
	return claimsOverlapRatio(a.Title+" "+a.Problem, b.Title+" "+b.Problem, 4, 0.60)
}

func claimsOverlapRatio(a, b string, minShared int, minRatio float64) bool {
	ta := significantTokens(a)
	tb := significantTokens(b)
	if len(ta) == 0 || len(tb) == 0 {
		return false
	}
	shared := 0
	for tok := range ta {
		if tb[tok] {
			shared++
		}
	}
	smaller := min(len(ta), len(tb))
	return shared >= minShared && float64(shared)/float64(smaller) >= minRatio
}

var aggStopWords = map[string]bool{
	"the": true, "and": true, "for": true, "that": true, "this": true, "with": true,
	"from": true, "when": true, "into": true, "will": true, "does": true, "not": true,
	"are": true, "was": true, "were": true, "have": true, "has": true, "can": true,
	"could": true, "should": true, "would": true, "line": true, "file": true, "code": true,
}

func significantTokens(s string) map[string]bool {
	out := make(map[string]bool)
	var cur strings.Builder
	flush := func() {
		if cur.Len() >= 3 {
			tok := cur.String()
			if !aggStopWords[tok] {
				out[tok] = true
			}
		}
		cur.Reset()
	}
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return out
}
