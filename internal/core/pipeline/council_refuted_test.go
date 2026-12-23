package pipeline

import (
	"strings"
	"testing"
)

// TestCouncilRefutedSeverityIsNotConfirmed proves Audit #2544.6: a refuted
// critical report merged with a confirmed medium one keeps its severity for
// the session to decide, but doesn't read as confirmed.
func TestCouncilRefutedSeverityIsNotConfirmed(t *testing.T) {
	merge := func(sibVerdict string) CouncilCluster {
		kept, _ := AggregateCouncilFindings([]CouncilFinding{
			{FindingID: 1, AuditID: 10, IsPrimary: true, Family: "gemini", Path: "internal/v.go", Line: 40, Severity: "medium", Verdict: "confirmed", Evidence: "Seen at v.go:40", Title: "Unchecked close error", Problem: "File close error discarded on write."},
			{FindingID: 2, AuditID: 20, Family: "mistral", Path: "internal/v.go", Line: 41, Severity: "critical", Verdict: sibVerdict, Evidence: "No data is lost", Title: "Unchecked close error", Problem: "File close error discarded on write."},
		}, 10)
		if len(kept) != 1 || kept[0].Severity != "critical" {
			t.Fatalf("expected one critical cluster, got %+v", kept)
		}
		return kept[0]
	}
	c := merge("refuted")
	if c.Verdict != "unsupported" || !strings.Contains(c.Evidence, "mistral") || !strings.Contains(c.Evidence, "No data is lost") || !strings.Contains(c.Evidence, "Seen at v.go:40") {
		t.Fatalf("refuted critical: verdict=%q evidence=%q", c.Verdict, c.Evidence)
	}
	for _, v := range []string{"", "confirmed"} {
		if got := merge(v); got.Verdict != "confirmed" {
			t.Fatalf("sibling verdict %q: verdict=%q, want confirmed", v, got.Verdict)
		}
	}
}
