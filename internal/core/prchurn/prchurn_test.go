package prchurn

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestAnalyzeFalsePositiveResistance(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	// Normal PR: 3 review rounds with findings spread across 5 files, none hitting
	// >=4 rounds on one file, none hitting >=3 rounds on the same ±30-line hunk,
	// and only 1 regex edit across the whole PR.
	in := Input{
		Pushes: []Push{
			{SHA: "1111111aaaa", Source: "external", At: base},
			{
				SHA:     "2222222bbbb",
				PrevSHA: "1111111aaaa",
				Source:  "external",
				At:      base.Add(10 * time.Minute),
				Diff: `diff --git a/internal/foo.go b/internal/foo.go
--- a/internal/foo.go
+++ b/internal/foo.go
@@ -10,3 +10,3 @@ func parse() {
-var itemRE = regexp.MustCompile("foo")
+var itemRE = regexp.MustCompile("foo|bar")
`,
			},
			{SHA: "3333333cccc", PrevSHA: "2222222bbbb", Source: "babysit", At: base.Add(20 * time.Minute)},
		},
		Findings: []Finding{
			// Round 1: multiple findings on same file (still only 1 round!)
			{ID: "c1", RoundKey: "1111111", Path: "internal/foo.go", Line: 12, Severity: "medium", Title: "handle empty input", At: base.Add(2 * time.Minute)},
			{ID: "c2", RoundKey: "1111111aaaa", Path: "internal/foo.go", Line: 15, Severity: "low", Title: "check error", At: base.Add(3 * time.Minute)},
			{ID: "c3", RoundKey: "1111111aaaa", Path: "internal/bar.go", Line: 40, Severity: "high", Title: "nil deref", At: base.Add(4 * time.Minute)},
			// Round 2: hits foo.go far away (line 200) and baz.go
			{ID: "c4", RoundKey: "2222222bbbb", Path: "internal/foo.go", Line: 200, Severity: "medium", Title: "race on map", At: base.Add(12 * time.Minute)},
			{ID: "c5", RoundKey: "2222222bbbb", Path: "internal/baz.go", Line: 80, Severity: "low", Title: "unused var", At: base.Add(13 * time.Minute)},
			// Round 3: hits foo.go far away again (line 400) -> 3 rounds on foo.go (<4), lines 12, 200, 400 (no ±30 cluster)
			{ID: "c6", RoundKey: "3333333cccc", Path: "internal/foo.go", Line: 400, Severity: "medium", Title: "close body", At: base.Add(22 * time.Minute)},
		},
	}

	rep := Analyze(in)
	if rep.Tripped {
		t.Fatalf("expected normal PR not to trip churn, got signals: %+v", rep.Signals)
	}
	if rep.PushesWithFindings != 3 {
		t.Fatalf("expected 3 pushes with findings (short/full SHA collapsed), got %d", rep.PushesWithFindings)
	}
	if rep.MaxFileRounds != 3 {
		t.Fatalf("expected MaxFileRounds=3, got %d", rep.MaxFileRounds)
	}
	if got := RenderBanner("org/repo", 12, rep, true); got != "" {
		t.Fatalf("expected empty banner when not tripped, got %q", got)
	}
	if got := RenderReviewerSection(rep, nil); got != "" {
		t.Fatalf("expected empty reviewer section when not tripped, got %q", got)
	}
}

func TestAnalyzeFileChurnThreshold(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var findings []Finding
	// 4 distinct rounds hitting widely separated lines of handler.go (so only file_churn trips, not hunk_churn).
	for i := 1; i <= 4; i++ {
		findings = append(findings, Finding{
			ID:       fmt.Sprintf("c%d", i),
			RoundKey: fmt.Sprintf("%07d", i),
			Path:     "a/internal/handler.go", // tests path normalization
			Line:     i * 100,
			Title:    fmt.Sprintf("issue %d", i),
			At:       base.Add(time.Duration(i) * time.Minute),
		})
	}
	rep := Analyze(Input{Findings: findings})
	if !rep.Tripped {
		t.Fatal("expected file_churn to trip at 4 distinct rounds")
	}
	if len(rep.Signals) != 1 || rep.Signals[0].Kind != SignalFileChurn {
		t.Fatalf("expected only file_churn signal, got %+v", rep.Signals)
	}
	if len(rep.HotFiles) != 1 || rep.HotFiles[0].Path != "internal/handler.go" || rep.HotFiles[0].Rounds != 4 {
		t.Fatalf("unexpected hot files: %+v", rep.HotFiles)
	}
}

func TestAnalyzeHunkWindowNoFalseChaining(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	// Lines 10, 50, 90 are 40 apart (span 80 > 60): must NOT chain into a single ±30 hunk.
	rep := Analyze(Input{
		Findings: []Finding{
			{ID: "c1", RoundKey: "aaaa111", Path: "pkg/p.go", Line: 10, At: base},
			{ID: "c2", RoundKey: "bbbb222", Path: "pkg/p.go", Line: 50, At: base.Add(time.Minute)},
			{ID: "c3", RoundKey: "cccc333", Path: "pkg/p.go", Line: 90, At: base.Add(2 * time.Minute)},
		},
	})
	if rep.Tripped {
		t.Fatalf("expected non-overlapping lines 10, 50, 90 not to chain into hunk_churn, got %+v", rep.Signals)
	}

	// Lines 100, 125, 155 have span 55 <= 60 (all within 127 ± 30): MUST trip hunk_churn.
	rep2 := Analyze(Input{
		Findings: []Finding{
			{ID: "c1", RoundKey: "aaaa111", Path: "pkg/p.go", Line: 100, At: base},
			{ID: "c2", RoundKey: "bbbb222", Path: "pkg/p.go", Line: 125, At: base.Add(time.Minute)},
			{ID: "c3", RoundKey: "cccc333", Path: "pkg/p.go", Line: 155, At: base.Add(2 * time.Minute)},
		},
	})
	if !rep2.Tripped {
		t.Fatal("expected hunk_churn to trip for 3 rounds within ±30 lines")
	}
	if len(rep2.HotHunks) != 1 || rep2.HotHunks[0].Rounds != 3 || rep2.HotHunks[0].StartLine != 100 || rep2.HotHunks[0].EndLine != 155 {
		t.Fatalf("unexpected hot hunks: %+v", rep2.HotHunks)
	}
}

func TestAnalyzeSymbolChurnFromDiffHeader(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	// Findings at lines 20, 110, 210 (far apart), but all inside func parsePosting
	// (explicitly or via diff hunk header).
	rep := Analyze(Input{
		Pushes: []Push{
			{
				SHA: "aaaa111",
				At:  base,
				Diff: `diff --git a/extract.go b/extract.go
--- a/extract.go
+++ b/extract.go
@@ -18,10 +18,10 @@ func parsePosting(text string) Result {
-old
+new
`,
			},
		},
		Findings: []Finding{
			{ID: "c1", RoundKey: "aaaa111", Path: "extract.go", Line: 20, At: base.Add(time.Minute)},
			{ID: "c2", RoundKey: "bbbb222", Path: "extract.go", Line: 110, Symbol: "parsePosting", At: base.Add(2 * time.Minute)},
			{ID: "c3", RoundKey: "cccc333", Path: "extract.go", Line: 210, Symbol: "parsePosting", At: base.Add(3 * time.Minute)},
		},
	})
	if !rep.Tripped {
		t.Fatal("expected enclosing symbol churn to trip at 3 rounds")
	}
	if len(rep.HotHunks) != 1 || rep.HotHunks[0].Symbol != "parsePosting" || rep.HotHunks[0].Rounds != 3 {
		t.Fatalf("expected parsePosting symbol churn, got %+v", rep.HotHunks)
	}
}

func TestAnalyzePushChurnThreshold(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	mk := func(n int) Report {
		var fs []Finding
		for i := 1; i <= n; i++ {
			fs = append(fs, Finding{
				ID:       fmt.Sprintf("f%d", i),
				RoundKey: fmt.Sprintf("%07x", 0x1000000+i),
				Path:     fmt.Sprintf("pkg/file_%d.go", i), // distinct files so only push_churn is tested
				Line:     10,
				At:       base.Add(time.Duration(i) * time.Minute),
			})
		}
		return Analyze(Input{Findings: fs})
	}
	if r := mk(9); r.Tripped {
		t.Fatalf("9 pushes across distinct files should not trip, got %+v", r.Signals)
	}
	r := mk(10)
	if !r.Tripped {
		t.Fatal("10 pushes with findings should trip push_churn")
	}
	if len(r.Signals) != 1 || r.Signals[0].Kind != SignalPushChurn {
		t.Fatalf("expected push_churn signal, got %+v", r.Signals)
	}
}

func TestAnalyzeHeuristicRegexChurnLanguages(t *testing.T) {
	cases := []struct {
		name      string
		file      string
		diff1     string
		diff2     string
		wantID    string
		wantKind  string
		shouldHit bool
	}{
		{
			name: "Go regexp.MustCompile consecutive mutation",
			file: "internal/application/extract.go",
			diff1: `diff --git a/internal/application/extract.go b/internal/application/extract.go
--- a/internal/application/extract.go
+++ b/internal/application/extract.go
@@ -22,3 +22,3 @@
-var salaryRE = regexp.MustCompile("(?i)\\$[0-9]+k")
+var salaryRE = regexp.MustCompile("(?i)\\$[0-9,]+(?:k|K)?")
`,
			diff2: `diff --git a/internal/application/extract.go b/internal/application/extract.go
--- a/internal/application/extract.go
+++ b/internal/application/extract.go
@@ -22,3 +22,3 @@
-var salaryRE = regexp.MustCompile("(?i)\\$[0-9,]+(?:k|K)?")
+var salaryRE = regexp.MustCompile("(?i)(?:USD\\s*)?\\$[0-9,]+(?:k|K)?")
`,
			wantID:    "salaryRE",
			wantKind:  "regexp.MustCompile",
			shouldHit: true,
		},
		{
			name: "Python re.compile consecutive mutation",
			file: "app/parser.py",
			diff1: `diff --git a/app/parser.py b/app/parser.py
--- a/app/parser.py
+++ b/app/parser.py
@@ -5,3 +5,3 @@
-DEGREE_RE = re.compile(r"\b(?:BS|MS)\b")
+DEGREE_RE = re.compile(r"\b(?:B\.?S\.?|M\.?S\.?)\b")
`,
			diff2: `diff --git a/app/parser.py b/app/parser.py
--- a/app/parser.py
+++ b/app/parser.py
@@ -5,3 +5,3 @@
-DEGREE_RE = re.compile(r"\b(?:B\.?S\.?|M\.?S\.?)\b")
+DEGREE_RE = re.compile(r"\b(?:B\.?S\.?|M\.?S\.?|Ph\.?D\.?)\b")
`,
			wantID:    "DEGREE_RE",
			wantKind:  "re.compile",
			shouldHit: true,
		},
		{
			name: "JS new RegExp consecutive mutation",
			file: "web/src/guard.ts",
			diff1: `diff --git a/web/src/guard.ts b/web/src/guard.ts
--- a/web/src/guard.ts
+++ b/web/src/guard.ts
@@ -12,3 +12,3 @@
-const stockRe = new RegExp("\\bpassionate\\b", "i")
+const stockRe = new RegExp("\\b(?:passionate|excited)\\b", "i")
`,
			diff2: `diff --git a/web/src/guard.ts b/web/src/guard.ts
--- a/web/src/guard.ts
+++ b/web/src/guard.ts
@@ -12,3 +12,3 @@
-const stockRe = new RegExp("\\b(?:passionate|excited)\\b", "i")
+const stockRe = new RegExp("\\b(?:passionate|excited|thrilled)\\b", "i")
`,
			wantID:    "stockRe",
			wantKind:  "new RegExp",
			shouldHit: true,
		},
		{
			name: "Different regex literals mutated in consecutive rounds do not trip",
			file: "internal/application/extract.go",
			diff1: `diff --git a/internal/application/extract.go b/internal/application/extract.go
--- a/internal/application/extract.go
+++ b/internal/application/extract.go
@@ -22,3 +22,3 @@
-var salaryRE = regexp.MustCompile("a")
+var salaryRE = regexp.MustCompile("b")
`,
			diff2: `diff --git a/internal/application/extract.go b/internal/application/extract.go
--- a/internal/application/extract.go
+++ b/internal/application/extract.go
@@ -40,3 +40,3 @@
-var locationRE = regexp.MustCompile("x")
+var locationRE = regexp.MustCompile("y")
`,
			shouldHit: false,
		},
	}

	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep := Analyze(Input{
				Pushes: []Push{
					{SHA: "0000001", Source: "external", At: base},
					{SHA: "0000002", PrevSHA: "0000001", Source: "external", Diff: tc.diff1, At: base.Add(5 * time.Minute)},
					{SHA: "0000003", PrevSHA: "0000002", Source: "babysit", Diff: tc.diff2, At: base.Add(10 * time.Minute)},
				},
				Findings: []Finding{
					{ID: "c1", RoundKey: "0000001", Path: tc.file, Line: 22, Severity: "low", Title: "misses edge case 1", At: base.Add(2 * time.Minute)},
					{ID: "c2", RoundKey: "0000002", Path: tc.file, Line: 22, Severity: "low", Title: "misses edge case 2", At: base.Add(7 * time.Minute)},
				},
			})
			if tc.shouldHit {
				if !rep.Tripped || len(rep.HeuristicChurn) != 1 {
					t.Fatalf("expected heuristic-churn to trip, got tripped=%v heuristic=%+v", rep.Tripped, rep.HeuristicChurn)
				}
				got := rep.HeuristicChurn[0]
				if got.Identity != tc.wantID || got.Kind != tc.wantKind || got.Rounds != 2 {
					t.Fatalf("unexpected RegexChurn: %+v", got)
				}
			} else if len(rep.HeuristicChurn) != 0 {
				t.Fatalf("expected no heuristic-churn, got %+v", rep.HeuristicChurn)
			}
		})
	}
}

func TestJobHunt376RegressionFixture(t *testing.T) {
	base := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	var pushes []Push
	var findings []Finding

	// Simulate Assistant/JobHunt#376: mix of external agent pushes and babysitter pushes
	// repeatedly patching prose regexes in internal/application/extract.go and posting.go.
	pushes = append(pushes, Push{SHA: "aaa0000", Source: "external", Actor: "agent", At: base})
	for round := 1; round <= 11; round++ {
		prevSHA := fmt.Sprintf("aaa%04d", round-1)
		sha := fmt.Sprintf("aaa%04d", round)
		src := "external"
		if round%3 == 0 {
			src = "babysit"
		}
		// Post findings on prevSHA before fix commit sha
		findings = append(findings,
			Finding{
				ID:       fmt.Sprintf("rc-%d-1", round),
				Source:   "review_comment",
				RoundKey: prevSHA,
				Path:     "internal/application/extract.go",
				Line:     42 + (round % 5),
				Severity: "low",
				Title:    fmt.Sprintf("proseRE misses phrasing variant #%d", round),
				State:    "fixed",
				At:       base.Add(time.Duration(round*10-5) * time.Minute),
			},
			Finding{
				ID:       fmt.Sprintf("af-%d-2", round),
				Source:   "audit_finding",
				RoundKey: prevSHA,
				Path:     "internal/application/posting.go",
				Line:     88 + (round % 10),
				Severity: "medium",
				Title:    fmt.Sprintf("posting regex false positive #%d", round),
				State:    "fixed",
				At:       base.Add(time.Duration(round*10-4) * time.Minute),
			},
		)
		diff := fmt.Sprintf(`diff --git a/internal/application/extract.go b/internal/application/extract.go
--- a/internal/application/extract.go
+++ b/internal/application/extract.go
@@ -40,4 +40,4 @@ func extractRequirements(prose string) []string {
-var proseRE = regexp.MustCompile("(?i)must have v%d")
+var proseRE = regexp.MustCompile("(?i)must have v%d|requires v%d")
`, round-1, round, round)
		pushes = append(pushes, Push{
			SHA:     sha,
			PrevSHA: prevSHA,
			Source:  src,
			Actor:   "agent",
			Diff:    diff,
			At:      base.Add(time.Duration(round*10) * time.Minute),
		})
	}

	rep := Analyze(Input{Findings: findings, Pushes: pushes})
	if !rep.Tripped {
		t.Fatal("expected JobHunt#376 fixture to trip churn detection")
	}
	kinds := map[SignalKind]bool{}
	for _, s := range rep.Signals {
		kinds[s.Kind] = true
	}
	for _, want := range []SignalKind{SignalFileChurn, SignalHunkChurn, SignalPushChurn, SignalHeuristicChurn} {
		if !kinds[want] {
			t.Errorf("expected signal %s to trip, got signals %+v", want, rep.Signals)
		}
	}

	banner := RenderBanner("Assistant/JobHunt", 376, rep, true)
	for _, want := range []string{BannerHeading, "internal/application/extract.go", "heuristic-churn", "wp pr diagnose 376"} {
		if !strings.Contains(banner, want) {
			t.Errorf("banner missing %q:\n%s", want, banner)
		}
	}

	revSection := RenderReviewerSection(rep, []string{"internal/application/extract.go"})
	for _, want := range []string{rep.HotFiles[0].Path, "heuristic-churn", "STOP posting incremental P3", "P1/P2"} {
		if !strings.Contains(revSection, want) {
			t.Errorf("reviewer section missing %q:\n%s", want, revSection)
		}
	}

	assessor := RenderAssessorSection(rep, findings, 376, 8000, func(s string) string { return s })
	if !rep.Tripped || assessor == "" {
		t.Fatalf("expected non-empty assessor section when rep.Tripped=%v", rep.Tripped)
	}
	for _, want := range []string{"ARCHITECTURAL CHURN ESCALATION", "proseRE", "Chronological finding timeline", "wp pr diagnose 376"} {
		if !strings.Contains(assessor, want) {
			t.Errorf("assessor section missing %q:\n%s", want, assessor)
		}
	}

	level, title, detail, next := DoctorSummary("Assistant/JobHunt", 376, "Improve job extraction", rep)
	if level != "problem" {
		t.Errorf("expected problem level for severe JobHunt#376 churn, got %s", level)
	}
	if !strings.Contains(title, "Assistant/JobHunt#376") || !strings.Contains(detail, "internal/application/extract.go") || !strings.Contains(next, "wp pr diagnose 376") {
		t.Errorf("unexpected doctor summary: level=%s title=%q detail=%q next=%q", level, title, detail, next)
	}
}

// WP-2953 (7012.5, 7012.13): RenderAssessorSection must retain full realistic
// multi-round history (32 findings / 11 rounds) untruncated under the 24 KB
// diagnosis timeline cap, and when a timeline DOES exceed maxTimelineChars it
// must retain the NEWEST findings in chronological order rather than dropping
// them in favor of the oldest.
func TestRenderAssessorSectionRetainsNewestFindingsWhenTruncated(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	var findings []Finding
	for i := 1; i <= 32; i++ {
		round := ((i - 1) % 11) + 1
		findings = append(findings, Finding{
			ID:       fmt.Sprintf("f-%02d", i),
			Path:     "internal/application/extract.go",
			Line:     40 + i,
			Severity: "medium",
			State:    "open",
			Source:   "review",
			RoundKey: fmt.Sprintf("r%02d0000", round),
			Title:    fmt.Sprintf("finding-%02d: heuristic edge case on input variant %d", i, i),
			At:       base.Add(time.Duration(i) * time.Minute),
		})
	}
	rep := Report{
		Tripped:            true,
		TotalFindings:      len(findings),
		PushesWithFindings: 11,
		Reasons:            []string{"32 findings across 11 rounds"},
		HotFiles:           []FileChurn{{Path: "internal/application/extract.go", Findings: 32, Rounds: 11}},
	}

	// Under 24,000 chars (churnDiagnoseTimeline), all 32 findings fit untruncated.
	full := RenderAssessorSection(rep, findings, 917, 24_000, func(s string) string { return s })
	if strings.Contains(full, "truncated") {
		t.Fatalf("expected 32-finding / 11-round timeline to fit untruncated within 24 KB (7012.13):\n%s", full)
	}
	if !strings.Contains(full, "finding-01:") || !strings.Contains(full, "finding-32:") {
		t.Fatalf("expected full timeline to include both first and last findings:\n%s", full)
	}

	// Under a tight cap, the NEWEST findings must be retained in chronological
	// order and only the earliest findings truncated (7012.5).
	tight := RenderAssessorSection(rep, findings, 917, 600, func(s string) string { return s })
	if !strings.Contains(tight, "finding-32:") || !strings.Contains(tight, "finding-31:") {
		t.Fatalf("expected truncated timeline to preserve newest findings (7012.5):\n%s", tight)
	}
	if strings.Contains(tight, "finding-01:") {
		t.Fatalf("expected earliest findings to be truncated first under tight cap (7012.5):\n%s", tight)
	}
	if !strings.Contains(tight, "earlier findings truncated") {
		t.Fatalf("expected earlier-findings truncation notice (7012.5):\n%s", tight)
	}
	if idx31, idx32 := strings.Index(tight, "finding-31:"), strings.Index(tight, "finding-32:"); idx31 < 0 || idx32 < 0 || idx31 > idx32 {
		t.Fatalf("expected kept findings to stay in chronological order (finding-31 before finding-32):\n%s", tight)
	}
}
