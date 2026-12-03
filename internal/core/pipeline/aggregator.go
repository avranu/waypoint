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

// CouncilFinding is one finding produced by an audit in a multi-model
// adversarial council (WP-2067).
type CouncilFinding struct {
	FindingID int64
	AuditID   int64
	IsPrimary bool
	Family    string
	Model     string
	Title     string
	Path      string
	Line      int
	Severity  string
	Problem   string
	Confirm   string
	RefersTo  string
	Verdict   string
	Evidence  string
}

// CouncilMember links one source audit finding into a deduplicated cluster.
type CouncilMember struct {
	FindingID int64
	AuditID   int64
	Family    string
	Model     string
	Severity  string
	Verdict   string
	Evidence  string
	IsPrimary bool
}

// CouncilCluster is a deduplicated finding across distinct council audits.
// Invariant (WP-2067 C4): no two Members in a cluster ever share an AuditID.
type CouncilCluster struct {
	PrimaryFindingID int64
	PrimarySeverity  string
	OriginAuditID    int64
	OriginFindingID  int64
	Title            string
	Path             string
	Line             int
	Severity         string
	Problem          string
	Confirm          string
	RefersTo         string
	Verdict          string
	Evidence         string
	Families         []string
	Consensus        int
	Members          []CouncilMember
	Capped           bool
	origOrder        int
	auditIDs         map[int64]bool
}

// AggregateCouncilFindings deduplicates findings across distinct council audits,
// preserves worst severity (upgrading a primary medium when a sibling raises
// critical/high), keeps corroborating descriptions, and applies maxFindings
// without ever dropping primary findings or critical/high findings (WP-2067).
//
// Two findings from the same audit (same AuditID) are NEVER merged (C4).
func AggregateCouncilFindings(in []CouncilFinding, maxFindings int) (kept, dropped []CouncilCluster) {
	if len(in) == 0 {
		return nil, nil
	}
	if maxFindings <= 0 {
		maxFindings = DefaultAggregatorMaxFindings
	}

	var clusters []CouncilCluster
	var headFamily []string
	for i, raw := range in {
		sev := normalizeAggSeverity(raw.Severity)
		normPath := strings.TrimPrefix(strings.TrimSpace(raw.Path), "./")
		fam := strings.ToLower(strings.TrimSpace(raw.Family))
		if fam == "" {
			fam = "unknown"
		}
		member := CouncilMember{
			FindingID: raw.FindingID,
			AuditID:   raw.AuditID,
			Family:    fam,
			Model:     raw.Model,
			Severity:  sev,
			Verdict:   raw.Verdict,
			Evidence:  strings.TrimSpace(raw.Evidence),
			IsPrimary: raw.IsPrimary,
		}

		hit := -1
		for idx := range clusters {
			if canMergeCouncil(clusters[idx], raw.AuditID, normPath, raw.Line, raw.Title, raw.Problem) {
				hit = idx
				break
			}
		}
		if hit < 0 {
			c := CouncilCluster{
				OriginAuditID:   raw.AuditID,
				OriginFindingID: raw.FindingID,
				Title:           strings.TrimSpace(raw.Title),
				Path:            normPath,
				Line:            raw.Line,
				Severity:        sev,
				Problem:         strings.TrimSpace(raw.Problem),
				Confirm:         strings.TrimSpace(raw.Confirm),
				RefersTo:        strings.TrimSpace(raw.RefersTo),
				Verdict:         raw.Verdict,
				Evidence:        strings.TrimSpace(raw.Evidence),
				Families:        []string{fam},
				Consensus:       1,
				Members:         []CouncilMember{member},
				origOrder:       i,
				auditIDs:        map[int64]bool{raw.AuditID: true},
			}
			if raw.IsPrimary {
				c.PrimaryFindingID = raw.FindingID
				c.PrimarySeverity = sev
			}
			clusters = append(clusters, c)
			headFamily = append(headFamily, fam)
			continue
		}

		dst := &clusters[hit]
		dst.auditIDs[raw.AuditID] = true
		dst.Members = append(dst.Members, member)
		if !slices.Contains(dst.Families, fam) {
			dst.Families = append(dst.Families, fam)
		}
		dst.Consensus = len(dst.Families)
		if raw.IsPrimary && dst.PrimaryFindingID == 0 {
			dst.PrimaryFindingID = raw.FindingID
			dst.PrimarySeverity = sev
		}

		inProb := strings.TrimSpace(raw.Problem)
		otherProb := inProb
		otherFam := fam
		priorTail := ""
		if aggSeverityRank(sev) < aggSeverityRank(dst.Severity) {
			// Sibling raised a strictly worse severity: upgrade stored severity
			// and promote its description while keeping the prior head description
			// under its original family label and preserving any already-labelled
			// "\nAlso noted (...)" lines intact (Audit #2493.16).
			prev := strings.TrimSpace(dst.Problem)
			if head, tail, hasTail := strings.Cut(prev, "\nAlso noted ("); hasTail {
				otherProb = strings.TrimSpace(head)
				priorTail = "\nAlso noted (" + tail
			} else {
				otherProb = prev
			}
			otherFam = headFamily[hit]
			headFamily[hit] = fam
			dst.Severity = sev
			if strings.TrimSpace(raw.Title) != "" {
				dst.Title = strings.TrimSpace(raw.Title)
			}
			if inProb != "" {
				dst.Problem = inProb
			}
			if raw.Line > 0 {
				dst.Line = raw.Line
			}
		}
		if otherProb != "" && !strings.Contains(dst.Problem, otherProb) {
			dst.Problem = strings.TrimSpace(dst.Problem) + "\nAlso noted (" + otherFam + "): " + otherProb
		}
		if priorTail != "" && !strings.Contains(dst.Problem, priorTail) {
			dst.Problem = strings.TrimSpace(dst.Problem) + priorTail
		}
		if conf := strings.TrimSpace(raw.Confirm); conf != "" && dst.Confirm == "" {
			dst.Confirm = conf
		}
		if ref := strings.TrimSpace(raw.RefersTo); ref != "" && dst.RefersTo == "" {
			dst.RefersTo = ref
		}
		// Merge verifier verdicts conservatively: confirmed > unrefuted > refuted
		// so one sibling's refutation never labels a finding that another family
		// asserted (or the verifier confirmed) as refuted, and replace the
		// verdict evidence note when the winning verdict changes (Audit #2509.2,
		// #2518.10).
		if councilVerdictRank(raw.Verdict) < councilVerdictRank(dst.Verdict) {
			dst.Verdict = strings.TrimSpace(raw.Verdict)
			dst.Evidence = strings.TrimSpace(raw.Evidence)
		} else if councilVerdictRank(raw.Verdict) == councilVerdictRank(dst.Verdict) {
			if ev := strings.TrimSpace(raw.Evidence); ev != "" && !strings.Contains(dst.Evidence, ev) {
				if dst.Evidence == "" {
					dst.Evidence = ev
				} else {
					dst.Evidence += "\n" + ev
				}
			}
		}
	}

	for i := range clusters {
		unconfirmRefutedSeverity(&clusters[i])
	}

	slices.SortStableFunc(clusters, func(a, b CouncilCluster) int {
		if c := aggSeverityRank(a.Severity) - aggSeverityRank(b.Severity); c != 0 {
			return c
		}
		if c := b.Consensus - a.Consensus; c != 0 {
			return c
		}
		return a.origOrder - b.origOrder
	})

	// Never drop findings already on the canonical primary audit or any
	// critical/high finding from a sibling (WP-2067 H11). Only cap excess
	// medium/low sibling-only clusters beyond maxFindings.
	var mandatory, optional []CouncilCluster
	for _, c := range clusters {
		if c.PrimaryFindingID > 0 || c.Severity == "critical" || c.Severity == "high" {
			mandatory = append(mandatory, c)
		} else {
			optional = append(optional, c)
		}
	}
	kept = append(kept, mandatory...)
	rem := max(maxFindings-len(kept), 0)
	if len(optional) <= rem {
		kept = append(kept, optional...)
	} else {
		kept = append(kept, optional[:rem]...)
		for _, d := range optional[rem:] {
			d.Capped = true
			dropped = append(dropped, d)
		}
	}
	slices.SortStableFunc(kept, func(a, b CouncilCluster) int {
		if c := aggSeverityRank(a.Severity) - aggSeverityRank(b.Severity); c != 0 {
			return c
		}
		if c := b.Consensus - a.Consensus; c != 0 {
			return c
		}
		return a.origOrder - b.origOrder
	})
	return kept, dropped
}

// unconfirmRefutedSeverity keeps a cluster from reading "confirmed" at a
// severity the verifier refuted: when every report at the cluster's severity
// was refuted and only a lower one confirmed, the severity stands for the
// session to decide, marked unsupported with both notes (Audit #2544.6).
func unconfirmRefutedSeverity(c *CouncilCluster) {
	if councilVerdictRank(c.Verdict) != councilVerdictRank("confirmed") {
		return
	}
	var refuted []string
	for _, m := range c.Members {
		if m.Severity != c.Severity {
			continue
		}
		if councilVerdictRank(m.Verdict) != councilVerdictRank("refuted") {
			return
		}
		note := "refuted the " + m.Severity + " report from " + m.Family
		if m.Evidence != "" {
			note += ": " + m.Evidence
		}
		refuted = append(refuted, note)
	}
	if len(refuted) == 0 {
		return
	}
	note := "The verifier confirmed only a lower-severity report; it " + strings.Join(refuted, "; it ")
	if c.Evidence != "" {
		note += "\nOn the lower-severity report: " + c.Evidence
	}
	c.Verdict, c.Evidence = "unsupported", note
}

func councilVerdictRank(verdict string) int {
	switch strings.ToLower(strings.TrimSpace(verdict)) {
	case "confirmed":
		return 0
	case "refuted":
		return 2
	default:
		return 1
	}
}

func canMergeCouncil(dst CouncilCluster, auditID int64, normPath string, line int, title, problem string) bool {
	// C4 invariant: NEVER merge two findings from the same audit.
	if auditID != 0 && dst.auditIDs[auditID] {
		return false
	}
	if dst.Path == "" || normPath == "" || !strings.EqualFold(dst.Path, normPath) {
		return false
	}
	if (dst.Line == 0) != (line == 0) {
		return false
	}
	if dst.Line > 0 && line > 0 {
		diff := dst.Line - line
		if diff < 0 {
			diff = -diff
		}
		if diff > 5 {
			return false
		}
	}
	if dst.Line == 0 && line == 0 {
		return claimsOverlapRatio(dst.Title+" "+dst.Problem, title+" "+problem, 4, 0.70)
	}
	return claimsOverlapRatio(dst.Title+" "+dst.Problem, title+" "+problem, 4, 0.60)
}
