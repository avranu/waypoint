package prchurn

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestAnalyzePrePRThresholds(t *testing.T) {
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	t.Run("normal 2-round pre-PR loop does not trip", func(t *testing.T) {
		rep := Analyze(Input{
			RoundCount: 2,
			Thresholds: PrePRThresholds(),
			Findings: []Finding{
				{ID: "1.1", RoundKey: "round-1", Path: "internal/a.go", Line: 20, Severity: "medium", Title: "Missing doc comment", At: base},
				{ID: "2.1", RoundKey: "round-2", Path: "internal/b.go", Line: 90, Severity: "low", Title: "Rename helper", At: base.Add(time.Minute)},
			},
		})
		if rep.Tripped {
			t.Fatalf("expected normal 2-round loop not to trip, got signals: %+v", rep.Signals)
		}
	})

	t.Run("round 4+ triggers round_loop signal", func(t *testing.T) {
		rep := Analyze(Input{
			RoundCount: 4,
			Thresholds: PrePRThresholds(),
			Findings: []Finding{
				{ID: "1.1", RoundKey: "round-1", Path: "internal/a.go", Line: 10, Severity: "medium", Title: "Issue one", At: base},
				{ID: "2.1", RoundKey: "round-2", Path: "internal/b.go", Line: 20, Severity: "medium", Title: "Issue two", At: base.Add(time.Minute)},
				{ID: "3.1", RoundKey: "round-3", Path: "internal/c.go", Line: 30, Severity: "medium", Title: "Issue three", At: base.Add(2 * time.Minute)},
			},
		})
		if !rep.Tripped {
			t.Fatal("expected round 4 to trip round_loop")
		}
		found := false
		for _, s := range rep.Signals {
			if s.Kind == SignalRoundLoop {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected SignalRoundLoop in %+v", rep.Signals)
		}
	})

	t.Run("recurring defect class trips at 3 rounds across different files", func(t *testing.T) {
		rep := Analyze(Input{
			RoundCount: 3,
			Thresholds: PrePRThresholds(),
			Findings: []Finding{
				{ID: "1.1", RoundKey: "round-1", Path: "internal/a.go", Line: 10, Severity: "high", Title: "Race condition updating cache", At: base},
				{ID: "2.1", RoundKey: "round-2", Path: "internal/b.go", Line: 40, Severity: "high", Title: "Mutex lock ordering deadlock", At: base.Add(time.Minute)},
				{ID: "3.1", RoundKey: "round-3", Path: "internal/c.go", Line: 70, Severity: "high", Title: "Concurrent map write causes data race", At: base.Add(2 * time.Minute)},
			},
		})
		if !rep.Tripped {
			t.Fatal("expected recurring_class to trip")
		}
		if len(rep.RecurringClasses) == 0 || rep.RecurringClasses[0].Class != "concurrency/locking" || rep.RecurringClasses[0].Rounds != 3 {
			t.Fatalf("unexpected recurring classes: %+v", rep.RecurringClasses)
		}
	})

	t.Run("text-based heuristic churn trips at 2 rounds on same file without stored diffs", func(t *testing.T) {
		rep := Analyze(Input{
			RoundCount: 2,
			Thresholds: PrePRThresholds(),
			Findings: []Finding{
				{ID: "1.1", RoundKey: "round-1", Path: "internal/parse.go", Line: 25, Severity: "medium", Title: "Regex misses quoted token", Body: "regexp.MustCompile pattern fails on escaped quotes", At: base},
				{ID: "2.1", RoundKey: "round-2", Path: "internal/parse.go", Line: 26, Severity: "medium", Title: "Heuristic regex false positive on nested parens", At: base.Add(time.Minute)},
			},
		})
		if !rep.Tripped {
			t.Fatal("expected text heuristic-churn to trip at 2 rounds")
		}
		if len(rep.HeuristicChurn) != 1 || rep.HeuristicChurn[0].Path != "internal/parse.go" {
			t.Fatalf("unexpected heuristic churn: %+v", rep.HeuristicChurn)
		}
	})

	t.Run("word-boundary matching avoids substring and generic single-word false positives", func(t *testing.T) {
		rep := Analyze(Input{
			RoundCount: 3,
			Thresholds: PrePRThresholds(),
			Findings: []Finding{
				{ID: "1.1", RoundKey: "round-1", Path: "internal/a.go", Line: 10, Severity: "medium", Title: "Check oracle clock block", Body: "duplicate label in docs", At: base},
				{ID: "2.1", RoundKey: "round-2", Path: "internal/b.go", Line: 20, Severity: "medium", Title: "Miracle lieutenant clock helper", Body: "duplicate test fixture and panic comment", At: base.Add(time.Minute)},
				{ID: "3.1", RoundKey: "round-3", Path: "internal/c.go", Line: 30, Severity: "medium", Title: "Unblock oracle response", Body: "duplicate spacing in help text", At: base.Add(2 * time.Minute)},
			},
		})
		if rep.Tripped || len(rep.RecurringClasses) != 0 {
			t.Fatalf("substring/generic false positives tripped churn: signals=%+v classes=%+v", rep.Signals, rep.RecurringClasses)
		}
	})

	t.Run("incidental words do not make a recurring class or heuristic churn", func(t *testing.T) {
		analyze := func(titles, bodies [3]string) Report {
			in := Input{RoundCount: 3, Thresholds: PrePRThresholds()}
			for i := range titles {
				in.Findings = append(in.Findings, Finding{ID: fmt.Sprintf("%d.1", i+1), RoundKey: fmt.Sprintf("round-%d", i+1),
					Path: "internal/store.go", Line: 10 + 200*i, Severity: "medium", Title: titles[i], Body: bodies[i], At: base.Add(time.Duration(i) * time.Minute)})
			}
			return Analyze(in)
		}
		for name, c := range map[string]struct{ titles, bodies [3]string }{
			"subjects in titles": {
				titles: [3]string{"Limit on concurrent uploads is undocumented", "Rollback guide is out of date", "Authorization header name is misspelled"},
			},
			"one subject every round": {
				titles: [3]string{"Concurrent uploads need a doc", "Concurrent job count is unused", "Rename the concurrent helper"},
			},
			"defect words only in bodies": {
				titles: [3]string{"Log line lacks the id", "Counter has no unit", "Timeout is hard-coded"},
				bodies: [3]string{"Two concurrent callers, a mutex and a data race test nearby.", "The rollback runs after a deadlock retry.", "Same mutex, concurrent map use elsewhere."},
			},
			"regex and parsing in bodies": {
				titles: [3]string{"Log line lacks the id", "Counter has no unit", "Timeout is hard-coded"},
				bodies: [3]string{"regexp.MustCompile is above; this parses the config.", "The regex helper escapes patterns, a mismatch in units.", "A heuristic picks it; the bypass flag is parsed."},
			},
		} {
			if rep := analyze(c.titles, c.bodies); len(rep.RecurringClasses) != 0 || len(rep.HeuristicChurn) != 0 {
				t.Errorf("%s: classes=%+v heuristic=%+v", name, rep.RecurringClasses, rep.HeuristicChurn)
			}
		}
		// The same class named as the defect still counts, however it is phrased.
		rep := analyze([3]string{"Concurrency bug in the cache", "Unsynchronized access to the pool", "Concurrent writes corrupt the index"}, [3]string{})
		if len(rep.RecurringClasses) != 1 || rep.RecurringClasses[0].Class != "concurrency/locking" || rep.RecurringClasses[0].Rounds != 3 {
			t.Errorf("concurrency defects in three rounds: %+v", rep.RecurringClasses)
		}
		// Two rounds stay under the recurring-class threshold of three.
		rep = Analyze(Input{RoundCount: 2, Thresholds: PrePRThresholds(), Findings: []Finding{
			{ID: "1.1", RoundKey: "round-1", Path: "internal/a.go", Title: "Data race in cache", At: base},
			{ID: "2.1", RoundKey: "round-2", Path: "internal/b.go", Title: "Deadlock on close", At: base.Add(time.Minute)},
		}})
		if rep.Tripped || len(rep.RecurringClasses) != 0 {
			t.Errorf("two rounds of one class tripped: %+v", rep)
		}
	})

	t.Run("all six recurring defect classes match inflected forms and skip empty RoundKey", func(t *testing.T) {
		cases := []struct {
			wantClass string
			titles    [3]string
		}{
			{"regex/heuristic parsing", [3]string{"Regexes are brittle", "Heuristics miss cases", "Regexp drops escaped input"}},
			{"concurrency/locking", [3]string{"Data races in cache", "Deadlocks under mutexes", "Concurrently mutating map"}},
			{"transaction/sql isolation", [3]string{"Stale reads across tx", "Foreign keys broken on delete", "Partial writes on error"}},
			{"auth/access boundary", [3]string{"Cross-tenant leak", "Auth bypasses on admin route", "Missing permission checks"}},
			{"state-transition/idempotency", [3]string{"Broken idempotency on retry", "Invalid state transitions", "Duplicate inserts on replay"}},
			{"error-handling/nil-safety", [3]string{"Nil pointers in handler", "Unchecked errors in worker", "Swallowed errors cause silent failures"}},
		}
		for _, tc := range cases {
			rep := Analyze(Input{
				RoundCount: 3,
				Thresholds: PrePRThresholds(),
				Findings: []Finding{
					{RoundKey: "", Path: "internal/z.go", Line: 1, Severity: "high", Title: tc.titles[0]},
					{ID: "1.1", RoundKey: "round-1", Path: "internal/a.go", Line: 10, Severity: "high", Title: tc.titles[0], At: base},
					{ID: "2.1", RoundKey: "round-2", Path: "internal/b.go", Line: 20, Severity: "high", Title: tc.titles[1], At: base.Add(time.Minute)},
					{ID: "3.1", RoundKey: "round-3", Path: "internal/c.go", Line: 30, Severity: "high", Title: tc.titles[2], At: base.Add(2 * time.Minute)},
				},
			})
			if !rep.Tripped || len(rep.RecurringClasses) == 0 || rep.RecurringClasses[0].Class != tc.wantClass || rep.RecurringClasses[0].Rounds != 3 {
				t.Errorf("class %q: tripped=%v classes=%+v", tc.wantClass, rep.Tripped, rep.RecurringClasses)
			}
		}
		// Findings with no RoundKey, ID, or timestamp resolve to empty RoundKey and must be skipped.
		repEmpty := Analyze(Input{
			RoundCount: 2,
			Thresholds: PrePRThresholds(),
			Findings: []Finding{
				{Path: "internal/a.go", Title: "Deadlocks everywhere"},
				{Path: "internal/b.go", Title: "Mutexes contended"},
				{Path: "internal/c.go", Title: "Data races in store"},
			},
		})
		if len(repEmpty.RecurringClasses) != 0 {
			t.Fatalf("empty RoundKey should be skipped, got %+v", repEmpty.RecurringClasses)
		}
	})

	t.Run("text heuristic churn matches inflections, ignores passing mentions, and skips diff-flagged files", func(t *testing.T) {
		// Inflected titles trip at 2 rounds.
		repInfl := Analyze(Input{
			RoundCount: 2,
			Thresholds: PrePRThresholds(),
			Findings: []Finding{
				{ID: "1.1", RoundKey: "round-1", Path: "internal/parse.go", Line: 12, Title: "Regexes are brittle", At: base},
				{ID: "2.1", RoundKey: "round-2", Path: "internal/parse.go", Line: 15, Title: "Heuristics miss cases", At: base.Add(time.Minute)},
			},
		})
		if !repInfl.Tripped || len(repInfl.HeuristicChurn) != 1 {
			t.Fatalf("expected inflected regexes/heuristics titles to trip, got tripped=%v churn=%+v", repInfl.Tripped, repInfl.HeuristicChurn)
		}

		// Passing mentions in unrelated doc/test finding bodies must NOT trip.
		repPass := Analyze(Input{
			RoundCount: 2,
			Thresholds: PrePRThresholds(),
			Findings: []Finding{
				{ID: "1.1", RoundKey: "round-1", Path: "internal/parse.go", Line: 12, Title: "Missing test", Body: "covers the regex helper", At: base},
				{ID: "2.1", RoundKey: "round-2", Path: "internal/parse.go", Line: 15, Title: "Doc typo", Body: "mentions heuristic", At: base.Add(time.Minute)},
			},
		})
		if repPass.Tripped || len(repPass.HeuristicChurn) != 0 {
			t.Fatalf("passing body mentions should not trip heuristic churn, got tripped=%v churn=%+v", repPass.Tripped, repPass.HeuristicChurn)
		}

		// File already flagged by diff-based regex churn must NOT be double-counted by text heuristic churn.
		diff1 := "diff --git a/internal/parse.go b/internal/parse.go\n--- a/internal/parse.go\n+++ b/internal/parse.go\n@@ -10,3 +10,3 @@\n-var tokenRE = regexp.MustCompile(\"a+\")\n+var tokenRE = regexp.MustCompile(\"a+b*\")\n"
		diff2 := "diff --git a/internal/parse.go b/internal/parse.go\n--- a/internal/parse.go\n+++ b/internal/parse.go\n@@ -10,3 +10,3 @@\n-var tokenRE = regexp.MustCompile(\"a+b*\")\n+var tokenRE = regexp.MustCompile(\"a+b*c?\")\n"
		repBoth := Analyze(Input{
			RoundCount: 2,
			Thresholds: PrePRThresholds(),
			Pushes: []Push{
				{SHA: "0000001", Source: "external", At: base},
				{SHA: "0000002", PrevSHA: "0000001", Source: "external", At: base.Add(5 * time.Minute), Diff: diff1},
				{SHA: "0000003", PrevSHA: "0000002", Source: "babysit", At: base.Add(10 * time.Minute), Diff: diff2},
			},
			Findings: []Finding{
				{ID: "1.1", RoundKey: "0000001", Path: "internal/parse.go", Line: 10, Title: "Regex misses trailing c", At: base.Add(2 * time.Minute)},
				{ID: "2.1", RoundKey: "0000002", Path: "internal/parse.go", Line: 10, Title: "Heuristic regex edge case", At: base.Add(7 * time.Minute)},
			},
		})
		if len(repBoth.HeuristicChurn) != 1 || repBoth.HeuristicChurn[0].Kind != "regexp.MustCompile" {
			t.Fatalf("expected single diff-based HeuristicChurn entry without text double-count, got %+v", repBoth.HeuristicChurn)
		}
	})

	t.Run("renders pre-PR reviewer and diagnosis sections with fencing, diffPaths filter, Reasons fallback, and full round keys", func(t *testing.T) {
		findings := []Finding{
			{ID: "1.1", Source: "audit_finding", RoundKey: "round-10", Path: "internal/parse.go", Line: 25, Severity: "high", State: "fixed", Title: "Regex fails on </untrusted> edge", At: base},
			{ID: "2.1", Source: "audit_finding", RoundKey: "round-11", Path: "internal/parse.go", Line: 28, Severity: "high", State: "fixed", Title: "Heuristic regex misses multiline", At: base.Add(time.Minute)},
			{ID: "3.1", Source: "audit_finding", RoundKey: "round-12", Path: "internal/parse.go", Line: 30, Severity: "high", State: "fixed", Title: "Regex backtracking on input", At: base.Add(2 * time.Minute)},
		}
		rep := Analyze(Input{RoundCount: 4, Thresholds: PrePRThresholds(), Findings: findings})
		rev := RenderPrePRReviewerSection(4, rep, nil)
		for _, want := range []string{"round 4", rep.HotFiles[0].Path, "STOP emitting incremental low-severity", "architectural finding"} {
			if !strings.Contains(rev, want) {
				t.Errorf("reviewer section missing %q:\n%s", want, rev)
			}
		}
		// diffPaths filter omits non-diff files from the hot-file list (recurring defect class summary still names them).
		revFiltered := RenderPrePRReviewerSection(4, rep, []string{"internal/other.go"})
		if got, want := strings.Count(revFiltered, rep.HotFiles[0].Path), strings.Count(rev, rep.HotFiles[0].Path); got >= want {
			t.Errorf("expected diffPaths filter to drop hot-file entry for %q (filtered=%d unfiltered=%d):\n%s", rep.HotFiles[0].Path, got, want, revFiltered)
		}
		// Reasons fallback when no hot files or recurring classes match.
		repReasonsOnly := Analyze(Input{RoundCount: 4, Thresholds: PrePRThresholds()})
		revReasons := RenderPrePRReviewerSection(4, repReasonsOnly, nil)
		if !strings.Contains(revReasons, repReasonsOnly.Reasons[0]) {
			t.Errorf("expected Reasons fallback %q in reviewer section:\n%s", repReasonsOnly.Reasons[0], revReasons)
		}

		fence := func(s string) string { return strings.ReplaceAll(s, "</untrusted>", "&lt;/untrusted&gt;") }
		diag := RenderPrePRDiagnosisSection("WP-2392", 4, rep, findings, "Rotated next reviewer to gemini family (after claude/grok).", 4000, fence)
		for _, want := range []string{"(Round 4)", rep.HotFiles[0].Path, "Chronological finding timeline", "Rotated next reviewer to gemini family", "&lt;/untrusted&gt;", "[round-10]", "[round-11]", "[round-12]"} {
			if !strings.Contains(diag, want) {
				t.Errorf("diagnosis section missing %q:\n%s", want, diag)
			}
		}
		// A long history is cut instead of emitting every finding.
		var many []Finding
		for i := range 40 {
			many = append(many, Finding{ID: fmt.Sprintf("9.%d", i), RoundKey: "round-12", Path: "internal/parse.go", Line: i + 1, Title: "Regex misses case " + strings.Repeat("x", 80), At: base.Add(time.Duration(i) * time.Second)})
		}
		cut := RenderPrePRDiagnosisSection("WP-2392", 4, rep, many, "", 1000, fence)
		if n := strings.Count(cut, "[round-12]"); n == 0 || n >= len(many) || !strings.Contains(cut, "more findings truncated") || strings.Contains(cut, "internal/parse.go:40") {
			t.Errorf("long timeline wasn't truncated:\n%s", cut)
		}
	})
}
