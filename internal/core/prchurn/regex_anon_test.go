package prchurn

import (
	"fmt"
	"testing"
	"time"
)

// anonDiff is a one-line change of an unnamed regex (no name it is assigned
// to, no symbol in the hunk header) at oldLine on the old side, newLine on
// the new.
func anonDiff(oldLine, newLine int, before, after string) string {
	return fmt.Sprintf(`diff --git a/app/guard.go b/app/guard.go
--- a/app/guard.go
+++ b/app/guard.go
@@ -%d,1 +%d,1 @@
-	if regexp.MustCompile(%q).MatchString(s) {
+	if regexp.MustCompile(%q).MatchString(s) {
`, oldLine, newLine, before, after)
}

func anonRounds(diffs ...string) Report {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	in := Input{Pushes: []Push{{SHA: "0000000", Source: "external", At: base}}}
	prev := "0000000"
	for i, d := range diffs {
		at := base.Add(time.Duration(i+1) * 10 * time.Minute)
		in.Findings = append(in.Findings, Finding{ID: fmt.Sprintf("c%d", i), RoundKey: prev, Path: "app/guard.go", Line: 60, Title: "misses a case", At: at.Add(-5 * time.Minute)})
		sha := fmt.Sprintf("000000%d", i+1)
		in.Pushes = append(in.Pushes, Push{SHA: sha, PrevSHA: prev, Source: "external", Diff: d, At: at})
		prev = sha
	}
	return Analyze(in)
}

// c9142: an unnamed regex is one regex while its lines move. Within a push
// the old side and the new side pair by their place in the hunk, not by a
// 30-line bucket of each side's line number; across pushes the streak
// follows it to within anonRegexWindow lines of where it was left.
func TestAnonRegexChurnFollowsMovingLines(t *testing.T) {
	t.Run("a hunk shifted across a bucket boundary", func(t *testing.T) {
		rep := anonRounds(anonDiff(58, 61, "a", "b"), anonDiff(61, 61, "b", "c"))
		if len(rep.HeuristicChurn) != 1 || rep.HeuristicChurn[0].Rounds != 2 {
			t.Fatalf("heuristic churn = %+v; want one regex over 2 rounds", rep.HeuristicChurn)
		}
	})
	t.Run("lines added above it between pushes", func(t *testing.T) {
		rep := anonRounds(anonDiff(58, 58, "a", "b"), anonDiff(62, 62, "b", "c"), anonDiff(75, 75, "c", "d"))
		if len(rep.HeuristicChurn) != 1 || rep.HeuristicChurn[0].Rounds != 3 {
			t.Fatalf("heuristic churn = %+v; want one regex over 3 rounds", rep.HeuristicChurn)
		}
	})
	t.Run("two regexes far apart", func(t *testing.T) {
		rep := anonRounds(anonDiff(20, 20, "a", "b"), anonDiff(200, 200, "x", "y"))
		if len(rep.HeuristicChurn) != 0 {
			t.Fatalf("heuristic churn = %+v; want none", rep.HeuristicChurn)
		}
	})
	t.Run("removed, then another one in its place", func(t *testing.T) {
		removed := `diff --git a/app/guard.go b/app/guard.go
--- a/app/guard.go
+++ b/app/guard.go
@@ -58,1 +58,1 @@
-	if regexp.MustCompile("b").MatchString(s) {
+	if parse(s) {
`
		rep := anonRounds(anonDiff(58, 58, "a", "b"), removed, anonDiff(58, 58, "q", "r"))
		if len(rep.HeuristicChurn) != 0 {
			t.Fatalf("heuristic churn = %+v; want none: the regex was removed between its changes", rep.HeuristicChurn)
		}
	})
}
