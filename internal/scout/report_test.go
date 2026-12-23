package scout

import (
	"strings"
	"testing"
)

// Model text with newlines or backticks must stay inside its own list item
// and code span instead of adding headings or breaking spans in report.md.
func TestScoutReportFlattensAndFencesModelText(t *testing.T) {
	b := &Bundle{
		Meta: BundleMeta{ID: "b1", RepoSlug: "o/r", CheckpointErrors: []string{"slice s1 (claude/haiku): disk full"}},
		Slices: []SliceResult{{
			SliceID: "s1", Model: "claude/haiku", Status: StatusOK,
			OriginalVerdict: VerdictFinding, EffectiveVerdict: VerdictFinding,
		}},
		Claims: []ClaimRecord{{
			ID: "C1", SliceID: "s1", Model: "claude/haiku", SliceVerdict: VerdictFinding,
			Statement:        "bad\n## INJECTED HEADING",
			Scenario:         "line1\r\n- injected item",
			Severity:         "high",
			EvidenceVerified: true,
			DiffScope:        DiffInHunk,
			Checks: []QuoteCheck{{
				Status:       QuoteVerified,
				Evidence:     Evidence{Path: "a`b.go", Quote: "x := `raw`\ny := '`'"},
				MatchedStart: 3, MatchedEnd: 4, DiffScope: DiffInHunk,
			}},
			Verify: &VerifyResult{ClaimID: "C1", Model: "opencode/deepseek"},
		}},
	}
	md := RenderMarkdown(b)
	for _, line := range strings.Split(md, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "## INJECTED") || strings.HasPrefix(strings.TrimSpace(line), "- injected") {
			t.Fatalf("model text escaped its list item:\n%s", md)
		}
	}
	if !strings.Contains(md, "``a`b.go:3-4``") {
		t.Errorf("path with a backtick should use a longer fence:\n%s", md)
	}
	if !strings.Contains(md, "``x := `raw` ⏎ y := '`'``") {
		t.Errorf("quote with backticks should use a longer fence on one line:\n%s", md)
	}
	if !strings.Contains(md, "[VERIFY FAILED: no verdict]") || !strings.Contains(md, "0 inconclusive") || !strings.Contains(md, "1 failed") {
		t.Errorf("verify record without a verdict should count and show as failed:\n%s", md)
	}
	if !strings.Contains(md, "Checkpoint") || !strings.Contains(md, "disk full") {
		t.Errorf("checkpoint errors should be listed:\n%s", md)
	}
}
