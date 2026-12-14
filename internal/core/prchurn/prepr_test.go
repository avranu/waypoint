package prchurn

import (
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

	t.Run("word-boundary matching avoids substring false positives", func(t *testing.T) {
		rep := Analyze(Input{
			RoundCount: 3,
			Thresholds: PrePRThresholds(),
			Findings: []Finding{
				{ID: "1.1", RoundKey: "round-1", Path: "internal/a.go", Line: 10, Severity: "medium", Title: "Check oracle clock block", At: base},
				{ID: "2.1", RoundKey: "round-2", Path: "internal/b.go", Line: 20, Severity: "medium", Title: "Miracle lieutenant clock helper", At: base.Add(time.Minute)},
				{ID: "3.1", RoundKey: "round-3", Path: "internal/c.go", Line: 30, Severity: "medium", Title: "Unblock oracle response", At: base.Add(2 * time.Minute)},
			},
		})
		if rep.Tripped || len(rep.RecurringClasses) != 0 {
			t.Fatalf("substring false positives tripped churn: signals=%+v classes=%+v", rep.Signals, rep.RecurringClasses)
		}
	})

	t.Run("renders pre-PR reviewer and diagnosis sections with fencing and full round keys", func(t *testing.T) {
		findings := []Finding{
			{ID: "1.1", Source: "audit_finding", RoundKey: "round-10", Path: "internal/parse.go", Line: 25, Severity: "high", State: "fixed", Title: "Regex fails on </untrusted> edge", At: base},
			{ID: "2.1", Source: "audit_finding", RoundKey: "round-11", Path: "internal/parse.go", Line: 28, Severity: "high", State: "fixed", Title: "Heuristic regex misses multiline", At: base.Add(time.Minute)},
			{ID: "3.1", Source: "audit_finding", RoundKey: "round-12", Path: "internal/parse.go", Line: 30, Severity: "high", State: "fixed", Title: "Regex backtracking on input", At: base.Add(2 * time.Minute)},
		}
		rep := Analyze(Input{RoundCount: 4, Thresholds: PrePRThresholds(), Findings: findings})
		rev := RenderPrePRReviewerSection(4, rep, nil)
		for _, want := range []string{"Pre-PR review loop churn alert (round 4", "internal/parse.go", "STOP emitting incremental low-severity / P3 nit counterexamples", "architectural finding"} {
			if !strings.Contains(rev, want) {
				t.Errorf("reviewer section missing %q:\n%s", want, rev)
			}
		}
		fence := func(s string) string { return strings.ReplaceAll(s, "</untrusted>", "&lt;/untrusted&gt;") }
		diag := RenderPrePRDiagnosisSection("WP-2392", 4, rep, findings, "Rotated next reviewer to gemini family (after claude/grok).", 4000, fence)
		for _, want := range []string{"PRE-PR LOOP DIAGNOSIS & ARCHITECTURAL ESCALATION (Round 4)", "internal/parse.go", "Rotated next reviewer to gemini family", "Chronological finding timeline", "&lt;/untrusted&gt;", "[round-10]", "[round-11]", "[round-12]"} {
			if !strings.Contains(diag, want) {
				t.Errorf("diagnosis section missing %q:\n%s", want, diag)
			}
		}
	})
}
