package pipeline

import (
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"
)

func TestSimulateConfigBaselineVsExpandedAndGating(t *testing.T) {
	eff, prov := Merge(UserDefaults{}, ConfigOverride{}, ConfigOverride{})

	// 1. Code + UI diff on round 1 with baseline defaults (expanded off, council off).
	res := SimulateConfig(eff, prov, SimulateOptions{
		Paths:     []string{"internal/api/auth.go", "web/src/pages/Login.tsx"},
		Stakes:    "high",
		Round:     1,
		HumanTask: true,
	})
	if res.DiffProfile.DiffType != DiffCode {
		t.Fatalf("expected code diff, got %q", res.DiffProfile.DiffType)
	}
	if !res.DiffProfile.RenderedUI {
		t.Fatalf("expected RenderedUI=true for Login.tsx")
	}
	if !slices.Contains(res.DiffProfile.Domains, DomainAPISecurity) || !slices.Contains(res.DiffProfile.Domains, DomainFrontendUI) {
		t.Fatalf("expected api_security and frontend_ui domains, got %v", res.DiffProfile.Domains)
	}
	if res.Counts.ChecksActive != 10 || res.Counts.ChecksSkipped != 11 {
		t.Fatalf("baseline code round 1 should run 10 checks and skip 11 expanded, got active=%d skipped=%d", res.Counts.ChecksActive, res.Counts.ChecksSkipped)
	}
	if res.Council.WillRun || !strings.Contains(res.Council.SkipReason, "disabled") {
		t.Fatalf("expected council disabled, got %+v", res.Council)
	}
	var uiGate SimulatedDeterministicGate
	for _, g := range res.Deterministic {
		if g.ID == "ui_screenshots" {
			uiGate = g
		}
	}
	if len(res.DiffProfile.UIFiles) != 1 || !strings.Contains(uiGate.TriggeredHint, "by 1 rendered UI file") {
		t.Fatalf("expected ui_screenshots hint for Login.tsx, got uiFiles=%v hint=%q", res.DiffProfile.UIFiles, uiGate.TriggeredHint)
	}
	// Pre-task conditional steps surface honest preconditions.
	preByID := make(map[string]SimulatedPreTaskStep, len(res.PreTask))
	for _, st := range res.PreTask {
		preByID[st.ID] = st
	}
	if !strings.Contains(preByID[PreTaskStackBase].Condition, "stacked PR") ||
		!strings.Contains(preByID[PreTaskPrepRefresh].Condition, "stale") {
		t.Fatalf("expected conditional preconditions on stack_base_detect and prep_refresh, got %+v", preByID)
	}

	// 2. Docs-only diff with expanded checks + multi-model council enabled, agent-filed task, round 2.
	tVal := true
	eff2, prov2 := Merge(
		UserDefaults{UserID: 1, ExpandedChecks: true},
		ConfigOverride{MultiModel: &MultiModelOverride{Enabled: &tVal}},
		ConfigOverride{},
	)
	resDocs := SimulateConfig(eff2, prov2, SimulateOptions{
		Paths:     []string{"docs/DEPLOY.md"},
		Stakes:    "high",
		Round:     2,
		HumanTask: false,
	})
	if resDocs.DiffProfile.DiffType != DiffDocsOnly {
		t.Fatalf("expected docs_only, got %q", resDocs.DiffProfile.DiffType)
	}
	if resDocs.Council.WillRun || !strings.Contains(resDocs.Council.SkipReason, "first round") {
		t.Fatalf("expected council skipped on round 2 (first_round_only), got %+v", resDocs.Council)
	}
	byID := make(map[string]SimulatedCheck, len(resDocs.Checks))
	for _, c := range resDocs.Checks {
		byID[c.ID] = c
	}
	if byID["tests"].WillRun || !strings.Contains(byID["tests"].SkipReason, "docs_only") {
		t.Fatalf("expected tests check skipped on docs_only, got %+v", byID["tests"])
	}
	if byID["goals"].WillRun || !strings.Contains(byID["goals"].SkipReason, "once per run") {
		t.Fatalf("expected goals skipped on round 2, got %+v", byID["goals"])
	}
	if byID["unstated_expectations"].WillRun {
		t.Fatalf("expected unstated_expectations skipped on round 2 / agent task, got %+v", byID["unstated_expectations"])
	}
	// Mechanical checks never emit a JudgeModel even if configured.
	if byID["tests"].JudgeModel != "" {
		t.Fatalf("mechanical check must not emit judge_model, got %q", byID["tests"].JudgeModel)
	}
	if byID["improve"].JudgeModel == "" {
		t.Fatalf("propose_judge check must emit judge_model")
	}
	// Docs-only coverage gate says no production code files changed.
	if len(resDocs.DiffProfile.CodeFiles) != 0 {
		t.Fatalf("expected no code files in docs_only diff, got %v", resDocs.DiffProfile.CodeFiles)
	}
	for _, g := range resDocs.Deterministic {
		if g.ID == "test_coverage_delta" && !strings.Contains(g.TriggeredHint, "no production code files") {
			t.Fatalf("expected docs_only coverage hint, got %q", g.TriggeredHint)
		}
	}

	// 3. Round 1 with agent-filed task specifically reports human-filed skip reason on unstated_expectations,
	//    and activates the multi-model council on high stakes.
	resAgentR1 := SimulateConfig(eff2, prov2, SimulateOptions{
		Paths:     []string{"internal/core/pipeline/simulate.go"},
		Stakes:    "high",
		Round:     1,
		HumanTask: false,
	})
	if !resAgentR1.Council.WillRun || resAgentR1.Counts.CouncilFamilies != len(DefaultCouncilFamilies) {
		t.Fatalf("expected council active with %d families on high stakes round 1, got %+v", len(DefaultCouncilFamilies), resAgentR1.Council)
	}
	for _, c := range resAgentR1.Checks {
		if c.ID == "unstated_expectations" {
			if c.WillRun || !strings.Contains(c.SkipReason, "human") {
				t.Fatalf("expected unstated_expectations skipped for agent-filed task, got %+v", c)
			}
		}
	}

	// 4. Normal stakes skips council; empty stakes defaults to unknown.
	resNormal := SimulateConfig(eff2, prov2, SimulateOptions{
		Paths:     []string{"internal/core/pipeline/simulate.go"},
		Stakes:    "normal",
		Round:     1,
		HumanTask: true,
	})
	if resNormal.Council.WillRun || !strings.Contains(resNormal.Council.SkipReason, "normal") {
		t.Fatalf("expected council skipped for normal stakes, got %+v", resNormal.Council)
	}
	resEmptyStakes := SimulateConfig(eff2, prov2, SimulateOptions{Round: 1, HumanTask: true})
	if resEmptyStakes.Stakes != "unknown" {
		t.Fatalf("expected empty stakes to default to unknown, got %q", resEmptyStakes.Stakes)
	}
}

func TestSimulateConfigUnifiedDiffCountsSecretsHygieneAndTestsOnly(t *testing.T) {
	eff, prov := Merge(UserDefaults{}, ConfigOverride{}, ConfigOverride{})

	// 1. Unified diff with 45 added code lines (no numstat) triggers test_coverage_delta >= 40 hint,
	//    plus real ScanSecrets and scanDiffHygiene findings.
	var diff strings.Builder
	diff.WriteString("diff --git a/internal/app/service.go b/internal/app/service.go\n")
	diff.WriteString("--- a/internal/app/service.go\n")
	diff.WriteString("+++ b/internal/app/service.go\n")
	diff.WriteString("@@ -1,0 +1,45 @@\n")
	diff.WriteString("+const leaked = \"ghp_1234567890abcdef1234567890abcdef1234\"\n") // wp:allow-secret
	diff.WriteString("+func debug() { console.log(\"x\") }\n")
	for i := 2; i < 45; i++ {
		_, _ = fmt.Fprintf(&diff, "+var line%d = %d\n", i, i)
	}
	res := SimulateConfig(eff, prov, SimulateOptions{
		Diff:      diff.String(),
		Stakes:    "high",
		Round:     1,
		HumanTask: true,
	})
	if res.DiffProfile.AddedCodeLines != 45 {
		t.Fatalf("expected AddedCodeLines=45 from unified diff without numstat, got %d", res.DiffProfile.AddedCodeLines)
	}
	gates := make(map[string]SimulatedDeterministicGate, len(res.Deterministic))
	for _, g := range res.Deterministic {
		gates[g.ID] = g
	}
	if res.DiffProfile.AddedCodeLines != 45 || !strings.Contains(gates["test_coverage_delta"].TriggeredHint, "45") {
		t.Fatalf("expected 45 added code lines hint, got added=%d hint=%q", res.DiffProfile.AddedCodeLines, gates["test_coverage_delta"].TriggeredHint)
	}
	if !strings.HasPrefix(gates["secrets"].TriggeredHint, "would flag") {
		t.Fatalf("expected real secret scanner finding hint, got %q", gates["secrets"].TriggeredHint)
	}
	if !strings.HasPrefix(gates["diff_hygiene"].TriggeredHint, "would flag") {
		t.Fatalf("expected real diff hygiene finding hint, got %q", gates["diff_hygiene"].TriggeredHint)
	}

	// 2. tests_only diff still expects targeted_tests evidence (matching evalTargetedTestsCheck).
	resTests := SimulateConfig(eff, prov, SimulateOptions{
		Paths:     []string{"internal/app/service_test.go"},
		Stakes:    "normal",
		Round:     1,
		HumanTask: true,
	})
	if len(resTests.DiffProfile.TestFiles) != 1 {
		t.Fatalf("expected 1 test file in tests_only diff, got %v", resTests.DiffProfile.TestFiles)
	}
	for _, g := range resTests.Deterministic {
		if g.ID == "targeted_tests" && !strings.Contains(g.TriggeredHint, "1 test file") {
			t.Fatalf("expected tests_only targeted_tests hint to note 1 test file, got %q", g.TriggeredHint)
		}
	}
}

// recursiveMatchSegs is the backtracking matcher matchSegs replaced, kept
// here to show the pathological glob below is one it could not finish: it
// counts its segment matches and gives up past budget.
func recursiveMatchSegs(p, t []string, calls *int, budget int) bool {
	for len(p) > 0 {
		if *calls > budget {
			return false
		}
		if p[0] == "**" {
			for len(p) > 1 && p[1] == "**" {
				p = p[1:]
			}
			if len(p) == 1 {
				return true
			}
			for i := 0; i <= len(t); i++ {
				if recursiveMatchSegs(p[1:], t[i:], calls, budget) {
					return true
				}
			}
			return false
		}
		if len(t) == 0 {
			return false
		}
		*calls++
		ok, err := path.Match(p[0], t[0])
		if err != nil || !ok {
			return false
		}
		p, t = p[1:], t[1:]
	}
	return len(t) == 0
}

// The ** matcher's work is counted in segment matches, not wall-clock time,
// so the bound holds under any CI load and the old recursive matcher is shown
// to blow through it on the same input (audit 2575.30 / 2603.32).
func TestClassifyDiffPathologicalDoubleStarGlobLinearTime(t *testing.T) {
	glob := strings.Repeat("**/a/", 20) + "zzz"
	target := strings.Repeat("a/", 80) + "ccc"
	pSegs, tSegs := strings.Split(glob, "/"), strings.Split(target, "/")
	bound := len(pSegs) * len(tSegs)

	oldCalls := 0
	recursiveMatchSegs(pSegs, tSegs, &oldCalls, 1000*bound)
	if oldCalls <= 1000*bound {
		t.Fatalf("old recursive matcher made %d segment matches; expected it past %d, so this input would not show a regression", oldCalls, 1000*bound)
	}

	calls := 0
	orig := segMatch
	segMatch = func(pattern, name string) (bool, error) {
		calls++
		return orig(pattern, name)
	}
	defer func() { segMatch = orig }()
	prof := ClassifyDiff([]string{target}, "", "", []string{glob})
	if prof.RenderedUI {
		t.Fatalf("unexpected glob match for non-matching target")
	}
	if calls == 0 || calls > bound {
		t.Fatalf("matchSegs made %d segment matches, want 1..%d (|pattern|*|target|)", calls, bound)
	}

	for _, c := range []struct {
		glob, path string
		want       bool
	}{
		{"web/**/pages/*.tsx", "web/src/a/b/pages/Login.tsx", true},
		{"**/Login.tsx", "Login.tsx", true},
		{"web/src/**", "web/src/pages/Login.tsx", true},
		{"web/src/**", "web/src", true},
		// A mid-pattern ** matches zero directories too (2603.17).
		{"web/**/*.tsx", "web/Login.tsx", true},
		{"web/**/pages/**/*.tsx", "web/pages/Login.tsx", true},
		{"web/**/*.tsx", "web/src/Login.go", false},
		{"web/**/pages/*.tsx", "web/Login.tsx", false},
	} {
		if got := matchPathGlob(c.glob, c.path); got != c.want {
			t.Errorf("matchPathGlob(%q, %q) = %v, want %v", c.glob, c.path, got, c.want)
		}
	}
}

func TestParseDiffFilesAddedAndDeletedAndCoverageGate(t *testing.T) {
	var diff strings.Builder
	diff.WriteString("diff --git a/internal/app/calc.go b/internal/app/calc.go\n")
	diff.WriteString("--- a/internal/app/calc.go\n")
	diff.WriteString("+++ b/internal/app/calc.go\n")
	diff.WriteString("@@ -1,3 +1,42 @@\n")
	diff.WriteString("-old1\n-old2\n-old3\n")
	for i := 0; i < 42; i++ {
		_, _ = fmt.Fprintf(&diff, "+var v%d = %d\n", i, i)
	}
	files := ParseDiffFiles(diff.String(), nil)
	if len(files) != 1 || files[0].Path != "internal/app/calc.go" || files[0].Added != 42 || files[0].Deleted != 3 {
		t.Fatalf("ParseDiffFiles = %+v, want Added=42 Deleted=3", files)
	}
	// Confirm live coverage gate fires on diff-only 42-line code addition without tests.
	prof := ClassifyDiff(nil, diff.String(), "", nil)
	res := evalTestCoverageDeltaCheck(ModeBlock, prof)
	if res.Verdict != VerdictFail || len(res.Findings) == 0 || res.Findings[0].Rule != "code_delta_without_tests" {
		t.Fatalf("expected diff-only >=40-line code change to trigger code_delta_without_tests, got %+v", res)
	}
}

func TestSimulateHeaderlessDiffHintsAndBranches(t *testing.T) {
	eff, prov := Merge(UserDefaults{}, ConfigOverride{}, ConfigOverride{})

	// 1. Headerless diff (missing +++ and @@) must NOT be reported as clean (2576.2 / 2575.1).
	headerless := "diff --git a/a.go b/a.go\n+const k = \"ghp_1234567890abcdef1234567890abcdef1234\"\n" // wp:allow-secret
	resNoHunk := SimulateConfig(eff, prov, SimulateOptions{Diff: headerless, Round: 0, HumanTask: true})
	if resNoHunk.Round != 1 {
		t.Fatalf("expected round 0 to default to 1, got %d", resNoHunk.Round)
	}
	gatesNoHunk := map[string]SimulatedDeterministicGate{}
	for _, g := range resNoHunk.Deterministic {
		gatesNoHunk[g.ID] = g
	}
	if !strings.Contains(gatesNoHunk["secrets"].TriggeredHint, "no unified hunk headers") {
		t.Fatalf("expected headerless diff secrets warning, got %q", gatesNoHunk["secrets"].TriggeredHint)
	}
	if !strings.Contains(gatesNoHunk["diff_hygiene"].TriggeredHint, "no unified hunk headers") {
		t.Fatalf("expected headerless diff hygiene warning, got %q", gatesNoHunk["diff_hygiene"].TriggeredHint)
	}

	// 1b. Diff with valid +++ / @@ header whose +count is shorter than the body must NOT claim clean (2590.2).
	shortHunk := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,0 +1,1 @@\n+package a\n+const k = \"ghp_1234567890abcdef1234567890abcdef1234\"\n" // wp:allow-secret
	resShort := SimulateConfig(eff, prov, SimulateOptions{Diff: shortHunk, Round: 1, HumanTask: true})
	gatesShort := map[string]SimulatedDeterministicGate{}
	for _, g := range resShort.Deterministic {
		gatesShort[g.ID] = g
	}
	if !strings.Contains(gatesShort["secrets"].TriggeredHint, "1 added line") || !strings.Contains(gatesShort["secrets"].TriggeredHint, "hunk") {
		t.Fatalf("expected short-hunk secrets warning, got %q", gatesShort["secrets"].TriggeredHint)
	}
	if !strings.Contains(gatesShort["diff_hygiene"].TriggeredHint, "1 added line") || !strings.Contains(gatesShort["diff_hygiene"].TriggeredHint, "hunk") {
		t.Fatalf("expected short-hunk hygiene warning, got %q", gatesShort["diff_hygiene"].TriggeredHint)
	}

	// 2. Valid unified diff with clean code reports clean on supplied diff.
	cleanDiff := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,0 +1,2 @@\n+package a\n+func ok() int { return 1 }\n"
	resClean := SimulateConfig(eff, prov, SimulateOptions{
		Paths:     []string{"a.go", "a_test.go"},
		Diff:      cleanDiff,
		Stakes:    "normal",
		Round:     1,
		HumanTask: true,
	})
	gatesClean := map[string]SimulatedDeterministicGate{}
	for _, g := range resClean.Deterministic {
		gatesClean[g.ID] = g
	}
	if !strings.HasPrefix(gatesClean["secrets"].TriggeredHint, "clean on supplied diff") {
		t.Fatalf("expected clean secrets hint, got %q", gatesClean["secrets"].TriggeredHint)
	}
	if !strings.HasPrefix(gatesClean["diff_hygiene"].TriggeredHint, "clean on supplied diff") {
		t.Fatalf("expected clean hygiene hint, got %q", gatesClean["diff_hygiene"].TriggeredHint)
	}
	if len(resClean.DiffProfile.TestFiles) != 1 || !strings.HasPrefix(gatesClean["test_coverage_delta"].TriggeredHint, "satisfied (1 test file") {
		t.Fatalf("expected satisfied coverage hint for 1 test file, got files=%v hint=%q", resClean.DiffProfile.TestFiles, gatesClean["test_coverage_delta"].TriggeredHint)
	}
	if len(resClean.DiffProfile.UIFiles) != 0 || !strings.Contains(gatesClean["ui_screenshots"].TriggeredHint, "no rendered UI files") {
		t.Fatalf("expected no UI matched hint, got files=%v hint=%q", resClean.DiffProfile.UIFiles, gatesClean["ui_screenshots"].TriggeredHint)
	}

	// 3. Empty input (unknown diff) + council with < 2 families.
	tVal := true
	oneFam := []string{"claude"}
	effOneFam, provOneFam := Merge(UserDefaults{}, ConfigOverride{
		MultiModel: &MultiModelOverride{Enabled: &tVal, Families: &oneFam},
	}, ConfigOverride{})
	resEmpty := SimulateConfig(effOneFam, provOneFam, SimulateOptions{Stakes: "high", Round: 1, HumanTask: true})
	if resEmpty.Council.WillRun || !strings.Contains(resEmpty.Council.SkipReason, "at least 2") {
		t.Fatalf("expected <2 families skip reason, got %+v", resEmpty.Council)
	}
	gatesEmpty := map[string]SimulatedDeterministicGate{}
	for _, g := range resEmpty.Deterministic {
		gatesEmpty[g.ID] = g
	}
	if !strings.Contains(gatesEmpty["secrets"].TriggeredHint, "diff is supplied") ||
		!strings.Contains(gatesEmpty["diff_hygiene"].TriggeredHint, "diff is supplied") ||
		!strings.Contains(gatesEmpty["ui_screenshots"].TriggeredHint, "provide changed paths") {
		t.Fatalf("unexpected empty-diff hints: %+v", gatesEmpty)
	}

	// 4. Docs-only diff skips hygiene and notes no code/test files for targeted_tests,
	//    and new code file without tests flags test_coverage_delta.
	resDocs := SimulateConfig(eff, prov, SimulateOptions{Paths: []string{"README.md"}, Round: 1, HumanTask: true})
	gatesDocs := map[string]SimulatedDeterministicGate{}
	for _, g := range resDocs.Deterministic {
		gatesDocs[g.ID] = g
	}
	if len(resDocs.DiffProfile.CodeFiles) != 0 || len(resDocs.DiffProfile.TestFiles) != 0 ||
		!strings.Contains(gatesDocs["diff_hygiene"].TriggeredHint, "skipped by hygiene scanner") ||
		!strings.Contains(gatesDocs["targeted_tests"].TriggeredHint, "no code or test files") {
		t.Fatalf("unexpected docs-only hints: %+v", gatesDocs)
	}
	newFileDiff := "diff --git a/internal/billing/new.go b/internal/billing/new.go\n--- /dev/null\n+++ b/internal/billing/new.go\n@@ -0,0 +1,2 @@\n+package billing\n+func Run() {}\n"
	resNew := SimulateConfig(eff, prov, SimulateOptions{Diff: newFileDiff, Round: 1, HumanTask: true})
	if len(resNew.DiffProfile.CodeFiles) != 1 {
		t.Fatalf("expected 1 new code file, got %v", resNew.DiffProfile.CodeFiles)
	}
	for _, g := range resNew.Deterministic {
		if g.ID == "test_coverage_delta" && !strings.Contains(g.TriggeredHint, "flags 1 new code file") {
			t.Fatalf("expected new code file coverage hint, got %q", g.TriggeredHint)
		}
	}
}

func simGates(res *SimulateResult) map[string]SimulatedDeterministicGate {
	out := make(map[string]SimulatedDeterministicGate, len(res.Deterministic))
	for _, g := range res.Deterministic {
		out[g.ID] = g
	}
	return out
}

func simChecks(res *SimulateResult) map[string]SimulatedCheck {
	out := make(map[string]SimulatedCheck, len(res.Checks))
	for _, c := range res.Checks {
		out[c.ID] = c
	}
	return out
}

// A file numstat already counted keeps numstat's counts: its hunk lines are
// not added again (2575.13 / 2603.16).
func TestParseDiffFilesNumstatNotDoubleCounted(t *testing.T) {
	diff := "diff --git a/prod.go b/prod.go\n--- a/prod.go\n+++ b/prod.go\n@@ -1,1 +1,2 @@\n-old\n+new1\n+new2\n" +
		"diff --git a/extra.go b/extra.go\n--- a/extra.go\n+++ b/extra.go\n@@ -1,0 +1,3 @@\n+a\n+b\n+c\n"
	files := ParseDiffFiles(diff, ParseNumstat("2\t1\tprod.go"))
	got := map[string]DiffFile{}
	for _, f := range files {
		got[f.Path] = f
	}
	if f := got["prod.go"]; f.Added != 2 || f.Deleted != 1 {
		t.Fatalf("prod.go = %+v, want numstat's Added=2 Deleted=1, not doubled", f)
	}
	if f := got["extra.go"]; f.Added != 3 {
		t.Fatalf("extra.go (diff only) = %+v, want Added=3 from its hunk", f)
	}
	prof := ClassifyDiff(nil, diff, "2\t1\tprod.go", nil)
	if prof.AddedCodeLines != 5 {
		t.Fatalf("AddedCodeLines = %d, want 2 (numstat) + 3 (diff only)", prof.AddedCodeLines)
	}
}

// An empty line inside a hunk is a context line with its space stripped; the
// +/- lines after it still count, in both diff parsers (2603.24).
func TestDiffParsersKeepHunkOpenAcrossBlankContextLine(t *testing.T) {
	diff := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,2 +1,4 @@\n ctx\n\n+one\n+two\n"
	files := ParseDiffFiles(diff, nil)
	if len(files) != 1 || files[0].Added != 2 {
		t.Fatalf("ParseDiffFiles = %+v, want Added=2 after a blank context line", files)
	}
	hunks := parseDiffHunks(diff)
	if len(hunks) != 1 || len(hunks[0].added) != 2 {
		t.Fatalf("parseDiffHunks = %+v, want one hunk with 2 added lines", hunks)
	}
}

// Disabled pre-task steps and checks and an off gate are reported skipped
// with their reasons, and an expanded check runs when expanded checks are on
// (2603.11).
func TestSimulateConfigDisabledOffAndExpandedRuns(t *testing.T) {
	eff, prov := Merge(UserDefaults{}, ConfigOverride{}, ConfigOverride{})
	if len(eff.PreTask) == 0 {
		t.Fatal("no default pre-task blocks")
	}
	eff.PreTask = slices.Clone(eff.PreTask)
	eff.PreTask[0].Enabled = false
	goals := eff.Checks["goals"]
	goals.Enabled = false
	eff.Checks["goals"] = goals
	sec := eff.Deterministic["secrets"]
	sec.Mode = ModeOff
	eff.Deterministic["secrets"] = sec
	eff.ExpandedChecks = true

	res := SimulateConfig(eff, prov, SimulateOptions{Paths: []string{"internal/app/x.go"}, Round: 1, HumanTask: true})
	if st := res.PreTask[0]; st.WillRun || !strings.Contains(st.SkipReason, "disabled") {
		t.Fatalf("disabled pre-task step = %+v, want skipped as disabled", st)
	}
	checks := simChecks(res)
	if c := checks["goals"]; c.WillRun || !strings.Contains(c.SkipReason, "disabled") {
		t.Fatalf("disabled check = %+v, want skipped as disabled", c)
	}
	if g := simGates(res)["secrets"]; g.WillRun || !strings.Contains(g.SkipReason, "mode off") || g.TriggeredHint != "" {
		t.Fatalf("off gate = %+v, want skipped as mode off with no hint", g)
	}
	for _, id := range []string{"security", "improve", "correct_by_construction"} {
		if c := checks[id]; !c.WillRun || c.SkipReason != "" {
			t.Fatalf("expanded check %s = %+v, want it to run with expanded checks on", id, c)
		}
	}
}

// A round past the loop's max_rounds runs no check or council: the live loop
// stops at its cap (2603.8).
func TestSimulateConfigRoundPastLoopCap(t *testing.T) {
	tVal := true
	fams := []string{"claude", "grok"}
	stakes := []string{"high"}
	eff, prov := Merge(UserDefaults{}, ConfigOverride{
		MultiModel: &MultiModelOverride{Enabled: &tVal, Families: &fams, TriggerStakes: &stakes},
	}, ConfigOverride{})
	eff.MultiModel.FirstRoundOnly = false
	maxR := eff.Loop.MaxRounds

	at := SimulateConfig(eff, prov, SimulateOptions{Paths: []string{"a.go"}, Stakes: "high", Round: maxR, HumanTask: true})
	if at.LoopEnded || at.Counts.ChecksActive == 0 || !at.Council.WillRun {
		t.Fatalf("round %d (= max_rounds) should still run checks and council: %+v", maxR, at.Counts)
	}
	if at.Council.FamilyCaveat != CouncilFamilyCaveat {
		t.Fatalf("running council should carry the runtime family caveat, got %q", at.Council.FamilyCaveat)
	}

	past := SimulateConfig(eff, prov, SimulateOptions{Paths: []string{"a.go"}, Stakes: "high", Round: maxR + 1, HumanTask: true})
	if !past.LoopEnded || past.Counts.ChecksActive != 0 || past.Council.WillRun {
		t.Fatalf("round %d (> max_rounds %d) should run nothing: loop_ended=%v counts=%+v council=%+v", maxR+1, maxR, past.LoopEnded, past.Counts, past.Council)
	}
	if !strings.Contains(past.Council.SkipReason, "max_rounds") || past.Council.FamilyCaveat != "" {
		t.Fatalf("council past the cap = %+v", past.Council)
	}
	for _, c := range past.Checks {
		if c.WillRun || (!strings.Contains(c.SkipReason, "disabled") && !strings.Contains(c.SkipReason, "expanded") && !strings.Contains(c.SkipReason, "max_rounds")) {
			t.Fatalf("check %s past the cap: skip reason %q", c.ID, c.SkipReason)
		}
	}
}

// The simulated council's FamilyTargets is a copy, not the caller's map
// (2603.26).
func TestSimulateConfigCouncilFamilyTargetsCopied(t *testing.T) {
	eff, prov := Merge(UserDefaults{}, ConfigOverride{}, ConfigOverride{})
	eff.MultiModel.FamilyTargets = map[string]string{"grok": "gw"}
	res := SimulateConfig(eff, prov, SimulateOptions{Round: 1, HumanTask: true})
	res.Council.FamilyTargets["grok"] = "changed"
	if eff.MultiModel.FamilyTargets["grok"] != "gw" {
		t.Fatal("mutating the result's FamilyTargets changed the caller's config")
	}
}

// Unscanned-line accounting: a "+++ " line inside a hunk is an added line,
// and a section with no +++ header is named as a possible cause (2603.6 /
// 2603.7).
func TestUnscannedAddedLinesHeaderAware(t *testing.T) {
	eff, prov := Merge(UserDefaults{}, ConfigOverride{}, ConfigOverride{})
	// The hunk wants 1 added line and takes "+++ x"; "+y" is past it.
	inHunk := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -0,0 +1,1 @@\n+++ x\n+y\n"
	g := simGates(SimulateConfig(eff, prov, SimulateOptions{Diff: inHunk, Round: 1, HumanTask: true}))
	for _, id := range []string{"secrets", "diff_hygiene"} {
		if !strings.Contains(g[id].TriggeredHint, "1 added line") || !strings.Contains(g[id].TriggeredHint, "hunk") {
			t.Fatalf("%s hint = %q, want 1 unscanned line", id, g[id].TriggeredHint)
		}
	}
	// Second section has no +++ header, so its hunk is never parsed.
	noHeader := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -0,0 +1,1 @@\n+ok\n" +
		"diff --git a/b.go b/b.go\n@@ -0,0 +1,2 @@\n+p\n+q\n"
	g = simGates(SimulateConfig(eff, prov, SimulateOptions{Diff: noHeader, Round: 1, HumanTask: true}))
	if h := g["secrets"].TriggeredHint; !strings.Contains(h, "2 added line") || !strings.Contains(h, "without a +++ header") {
		t.Fatalf("secrets hint = %q, want 2 unscanned lines naming a missing +++ header", h)
	}
}

// 2649.2: a "--- " line inside a hunk is a removed line, not a file header,
// so a "+++ " line after it, past the hunk's count, is an added line no hunk
// scanned. A "+++ " header pasted without its "--- " line but followed by an
// @@ is still a header, and its hunk is scanned.
func TestUnscannedAddedLinesFollowHunkState(t *testing.T) {
	eff, prov := Merge(UserDefaults{}, ConfigOverride{}, ConfigOverride{})
	afterRemoved := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,1 +1,0 @@\n--- x\n+++ y\n"
	if hunks, stray := splitDiffHunks(afterRemoved); len(hunks) != 1 || len(hunks[0].removed) != 1 || !slices.Equal(stray, []string{"++ y"}) {
		t.Fatalf("splitDiffHunks = %+v, stray %q; want the removed line in a hunk and \"++ y\" stray", hunks, stray)
	}
	g := simGates(SimulateConfig(eff, prov, SimulateOptions{Diff: afterRemoved, Round: 1, HumanTask: true}))
	for _, id := range []string{"secrets", "diff_hygiene"} {
		if !strings.Contains(g[id].TriggeredHint, "1 added line") || !strings.Contains(g[id].TriggeredHint, "hunk") {
			t.Fatalf("%s hint = %q, want 1 unscanned line", id, g[id].TriggeredHint)
		}
	}
	lone := "+++ b/a.go\n@@ -0,0 +1,1 @@\n+const k = \"ghp_1234567890abcdef1234567890abcdef1234\"\n" // wp:allow-secret
	if hunks, stray := splitDiffHunks(lone); len(hunks) != 1 || len(stray) != 0 {
		t.Fatalf("lone +++ header: hunks %+v, stray %q; want one hunk, nothing stray", hunks, stray)
	}
	g = simGates(SimulateConfig(eff, prov, SimulateOptions{Diff: lone, Round: 1, HumanTask: true}))
	if h := g["secrets"].TriggeredHint; !strings.HasPrefix(h, "would flag 1") {
		t.Fatalf("lone +++ header: secrets hint = %q, want the hunk scanned", h)
	}
}

// 2649.2: the domain scan reads every added line the hunk parser sees, so an
// added line whose text starts "++ " counts and a "+++ " file header does not.
func TestClassifyDiffDomainsReadAddedPlusPlusLines(t *testing.T) {
	diff := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -0,0 +1,1 @@\n+++ var mu sync.Mutex\n"
	prof := ClassifyDiff([]string{"a.go"}, diff, "", nil)
	if !slices.Contains(prof.Domains, DomainConcurrency) {
		t.Fatalf("domains = %v, want %s from the added \"++ var mu sync.Mutex\" line", prof.Domains, DomainConcurrency)
	}
	header := "diff --git a/sync.Mutex b/sync.Mutex\n--- a/sync.Mutex\n+++ b/sync.Mutex\n@@ -0,0 +1,1 @@\n+x\n"
	if prof := ClassifyDiff([]string{"sync.Mutex"}, header, "", nil); slices.Contains(prof.Domains, DomainConcurrency) {
		t.Fatalf("domains = %v: a +++ file header was read as an added line", prof.Domains)
	}
}

// The simulator's secrets and hygiene hints agree with the live evaluator on
// the same diff: a finding there is a "would flag" here, and a clean diff is
// clean in both (2603.18).
func TestSimulateDeterministicHintsMatchEvalDeterministic(t *testing.T) {
	eff, prov := Merge(UserDefaults{}, ConfigOverride{}, ConfigOverride{})
	diffs := map[string]string{
		"clean":   "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -0,0 +1,2 @@\n+package a\n+func ok() int { return 1 }\n",
		"secret":  "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -0,0 +1,1 @@\n+const k = \"ghp_1234567890abcdef1234567890abcdef1234\"\n", // wp:allow-secret
		"hygiene": "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -0,0 +1,1 @@\n+func debug() { console.log(\"x\") }\n",
	}
	for name, diff := range diffs {
		live := map[string]DeterministicResult{}
		for _, r := range EvalDeterministic(eff, DeterministicInput{Diff: diff}).Results {
			live[r.Check] = r
		}
		sim := simGates(SimulateConfig(eff, prov, SimulateOptions{Diff: diff, Round: 1, HumanTask: true}))
		for _, id := range []string{"secrets", "diff_hygiene"} {
			liveFlags := len(live[id].Findings) > 0
			simFlags := strings.HasPrefix(sim[id].TriggeredHint, "would flag")
			if liveFlags != simFlags {
				t.Errorf("%s diff, %s: live findings=%d, simulator hint %q", name, id, len(live[id].Findings), sim[id].TriggeredHint)
			}
			if !liveFlags && !strings.HasPrefix(sim[id].TriggeredHint, "clean on supplied diff") {
				t.Errorf("%s diff, %s: live clean but simulator hint %q", name, id, sim[id].TriggeredHint)
			}
		}
	}
}
