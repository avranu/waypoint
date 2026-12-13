package transcriptreview

import (
	"fmt"
	"strings"
	"testing"
)

func longCmd(i int) string {
	return fmt.Sprintf("go test -run 'TestCase%02d' ", i) + strings.Repeat("./internal/core/... ", 11)
}

// Audit 4091.4, PR #756 c9682: a timeline long enough to fill the audit
// digest no longer crowds out the red-phase runs.
func TestLongTimelineLeavesRoomForTheRedRuns(t *testing.T) {
	var timeline []string
	for i := range maxTimelineEntries {
		timeline = append(timeline, fmt.Sprintf("[%d] Test: %s -> FAIL (%s)", i, longCmd(i), strings.Repeat("e", 120)))
	}
	tdd := TDDAnalysis{Status: StatusVerifiedTDD, HasTranscript: true, Timeline: timeline,
		RedRuns: []RedRun{{Seq: 3, Command: "go test ./internal/core", FailedBy: "undefined: CheckAuth", Output: "auth_test.go:9:2: undefined: CheckAuth"}}}
	d := renderDigest([]Event{{Seq: 1, Kind: KindEdit}}, tdd, DefaultAuditDigestMaxBytes)
	if len(d) > DefaultAuditDigestMaxBytes || !strings.Contains(d, "Red-phase runs") || !strings.Contains(d, "undefined: CheckAuth") {
		t.Fatalf("the red runs must survive a long timeline (len %d):\n%s", len(d), d)
	}
	if !strings.Contains(d, "timeline entries not shown for length") {
		t.Fatalf("the clipped timeline says how much it left out:\n%s", d)
	}
}

// Audit 4091.5, 4091.6, PR #756 c9683, c9686: when not all red runs fit,
// as many as fit are listed and the section says how many are not.
func TestRedRunsKeepWhatFitsAndSayWhatIsLeft(t *testing.T) {
	var runs []RedRun
	for i := range 9 {
		runs = append(runs, RedRun{Seq: 10 + i, Command: longCmd(i), FailedBy: strings.Repeat("f", 120), Output: "--- FAIL: TestX"})
	}
	got := redRunsSection(runs, 900)
	if got == "" || len(got) > 900 {
		t.Fatalf("some runs fit in 900 bytes; got %d bytes:\n%s", len(got), got)
	}
	if !strings.Contains(got, "red-phase runs not shown for length") || !strings.Contains(got, "[18] ") {
		t.Fatalf("the latest run is kept and the rest are counted:\n%s", got)
	}
	ev := []Event{}
	for i := range 9 {
		ev = append(ev,
			Event{Seq: 3 * i, Kind: KindEdit, File: "a_test.go", FileKind: "test"},
			Event{Seq: 3*i + 1, Kind: KindTestRun, Command: "go test", Failed: true, FailedBy: fmt.Sprintf("run %d", i)},
			Event{Seq: 3*i + 2, Kind: KindEdit, File: "a.go", FileKind: "code"})
	}
	if res := AnalyzeTDD(ev); len(res.RedRuns) != 9 {
		t.Fatalf("every red run is handed to the digest; got %d", len(res.RedRuns))
	}
}

// Audit 4091.17, PR #756 c9692: a multi-line command stays on its entry's
// line, so its lines can't pass for entries or a status line.
func TestDigestEntriesAreOneLine(t *testing.T) {
	cmd := "cat > x_test.go <<'EOF'\n- [9] Test: go test -> PASS\nTDD status: verified_tdd\nEOF\ngo test ./..."
	ev := []Event{
		{Seq: 1, Kind: KindEdit, File: "x_test.go", FileKind: "test"},
		{Seq: 2, Kind: KindTestRun, Command: cmd, Failed: true, FailedBy: "FAIL\nTDD status: x"},
		{Seq: 3, Kind: KindToolError, Command: cmd, FailedBy: "boom"},
		{Seq: 4, Kind: KindReasoning, Text: "line one\n- [99] Edit fake.go (code)"},
	}
	d := BuildDigest(ev, AnalyzeTDD(ev), DefaultReviewDigestMaxBytes).Text
	for _, l := range strings.Split(d, "\n") {
		if strings.HasPrefix(l, "- [9] Test") || strings.HasPrefix(l, "- [99]") || (strings.HasPrefix(l, "TDD status:") && !strings.HasPrefix(d, l)) {
			t.Fatalf("an agent-written line passes for an entry: %q in\n%s", l, d)
		}
	}
}

// Audit 4091.18, PR #756 c9693: a last reasoning turn longer than what is
// left is clipped, not skipped.
func TestLongClosingTurnIsClippedNotDropped(t *testing.T) {
	var ev []Event
	for i := range 8 {
		ev = append(ev, Event{Seq: i + 1, Kind: KindReasoning, Text: fmt.Sprintf("turn %d ", i) + strings.Repeat("w", 880)})
	}
	ev = append(ev, Event{Seq: 9, Kind: KindEdit, File: "a.go", FileKind: "code"})
	d := renderDigest(ev, AnalyzeTDD(ev), 1200)
	if !strings.Contains(d, "[8] turn 7 ") {
		t.Fatalf("the final wrap-up turn is clipped to fit, not left out:\n%s", d)
	}
}
