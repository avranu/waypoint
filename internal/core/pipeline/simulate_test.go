package pipeline

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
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
	if res.Counts.ChecksActive != 9 || res.Counts.ChecksSkipped != 11 {
		t.Fatalf("baseline code round 1 should run 9 checks and skip 11 expanded, got active=%d skipped=%d", res.Counts.ChecksActive, res.Counts.ChecksSkipped)
	}
	if res.Council.WillRun || res.Council.SkipReason != "council disabled" {
		t.Fatalf("expected council disabled, got %+v", res.Council)
	}
	var uiGate SimulatedDeterministicGate
	for _, g := range res.Deterministic {
		if g.ID == "ui_screenshots" {
			uiGate = g
		}
	}
	if !strings.Contains(uiGate.TriggeredHint, "1 rendered UI file") {
		t.Fatalf("expected ui_screenshots hint for Login.tsx, got %q", uiGate.TriggeredHint)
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
	if resDocs.Council.WillRun || !strings.Contains(resDocs.Council.SkipReason, "first round only") {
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
		t.Fatalf("expected goals skipped on round 2 with once-per-run reason, got %+v", byID["goals"])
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
	for _, g := range resDocs.Deterministic {
		if g.ID == "test_coverage_delta" && !strings.Contains(g.TriggeredHint, "no production code files changed") {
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
			if c.WillRun || c.SkipReason != "human-filed tasks only" {
				t.Fatalf("expected human-filed skip reason, got %+v", c)
			}
		}
	}

	// 4. Normal stakes skips council with clear stakes reason; empty stakes defaults to unknown.
	resNormal := SimulateConfig(eff2, prov2, SimulateOptions{
		Paths:     []string{"internal/core/pipeline/simulate.go"},
		Stakes:    "normal",
		Round:     1,
		HumanTask: true,
	})
	if resNormal.Council.WillRun || !strings.Contains(resNormal.Council.SkipReason, `stakes "normal"`) {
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
	if !strings.Contains(gates["test_coverage_delta"].TriggeredHint, "45 added code lines") {
		t.Fatalf("expected >=40 added code lines hint, got %q", gates["test_coverage_delta"].TriggeredHint)
	}
	if !strings.Contains(gates["secrets"].TriggeredHint, "would flag") {
		t.Fatalf("expected real secret scanner finding hint, got %q", gates["secrets"].TriggeredHint)
	}
	if !strings.Contains(gates["diff_hygiene"].TriggeredHint, "would flag") {
		t.Fatalf("expected real diff hygiene finding hint, got %q", gates["diff_hygiene"].TriggeredHint)
	}

	// 2. tests_only diff still expects targeted_tests evidence (matching evalTargetedTestsCheck).
	resTests := SimulateConfig(eff, prov, SimulateOptions{
		Paths:     []string{"internal/app/service_test.go"},
		Stakes:    "normal",
		Round:     1,
		HumanTask: true,
	})
	for _, g := range resTests.Deterministic {
		if g.ID == "targeted_tests" && !strings.Contains(g.TriggeredHint, "1 test file") {
			t.Fatalf("expected tests_only targeted_tests hint to note test file evidence, got %q", g.TriggeredHint)
		}
	}
}

func TestClassifyDiffPathologicalDoubleStarGlobLinearTime(t *testing.T) {
	// Adversarial pattern that previously triggered exponential backtracking in recursive matchSegs.
	glob := strings.Repeat("**/a/", 20) + "zzz"
	target := strings.Repeat("a/", 80) + "ccc"

	start := time.Now()
	prof := ClassifyDiff([]string{target}, "", "", []string{glob})
	elapsed := time.Since(start)
	if prof.RenderedUI {
		t.Fatalf("unexpected glob match for non-matching target")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("pathological ** glob took %v (expected < 2s)", elapsed)
	}
	// Positive match sanity check for DP matcher, including trailing **.
	if !matchPathGlob("web/**/pages/*.tsx", "web/src/a/b/pages/Login.tsx") {
		t.Fatalf("expected ** glob to match nested path")
	}
	if !matchPathGlob("**/Login.tsx", "Login.tsx") {
		t.Fatalf("expected leading ** to match zero directories")
	}
	if !matchPathGlob("web/src/**", "web/src/pages/Login.tsx") || !matchPathGlob("web/src/**", "web/src") {
		t.Fatalf("expected trailing ** glob to match nested and root paths")
	}
	if matchPathGlob("web/**/*.tsx", "web/src/Login.go") {
		t.Fatalf("unexpected match for wrong extension")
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
	if !strings.Contains(gatesShort["secrets"].TriggeredHint, "1 added line(s) were skipped") {
		t.Fatalf("expected short-hunk secrets warning, got %q", gatesShort["secrets"].TriggeredHint)
	}
	if !strings.Contains(gatesShort["diff_hygiene"].TriggeredHint, "1 added line(s) were skipped") {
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
	if !strings.Contains(gatesClean["secrets"].TriggeredHint, "clean on supplied diff") {
		t.Fatalf("expected clean secrets hint, got %q", gatesClean["secrets"].TriggeredHint)
	}
	if !strings.Contains(gatesClean["diff_hygiene"].TriggeredHint, "clean on supplied diff") {
		t.Fatalf("expected clean hygiene hint, got %q", gatesClean["diff_hygiene"].TriggeredHint)
	}
	if !strings.Contains(gatesClean["test_coverage_delta"].TriggeredHint, "satisfied (1 test file") {
		t.Fatalf("expected satisfied coverage hint, got %q", gatesClean["test_coverage_delta"].TriggeredHint)
	}
	if !strings.Contains(gatesClean["ui_screenshots"].TriggeredHint, "no rendered UI files matched") {
		t.Fatalf("expected no UI matched hint, got %q", gatesClean["ui_screenshots"].TriggeredHint)
	}

	// 3. Empty input (unknown diff) + council with < 2 families.
	tVal := true
	oneFam := []string{"claude"}
	effOneFam, provOneFam := Merge(UserDefaults{}, ConfigOverride{
		MultiModel: &MultiModelOverride{Enabled: &tVal, Families: &oneFam},
	}, ConfigOverride{})
	resEmpty := SimulateConfig(effOneFam, provOneFam, SimulateOptions{Stakes: "high", Round: 1, HumanTask: true})
	if resEmpty.Council.WillRun || !strings.Contains(resEmpty.Council.SkipReason, "at least 2 model families") {
		t.Fatalf("expected <2 families skip reason, got %+v", resEmpty.Council)
	}
	gatesEmpty := map[string]SimulatedDeterministicGate{}
	for _, g := range resEmpty.Deterministic {
		gatesEmpty[g.ID] = g
	}
	if !strings.Contains(gatesEmpty["secrets"].TriggeredHint, "when a unified diff is supplied") ||
		!strings.Contains(gatesEmpty["diff_hygiene"].TriggeredHint, "when a unified diff is supplied") ||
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
	if !strings.Contains(gatesDocs["diff_hygiene"].TriggeredHint, "skipped by hygiene scanner") ||
		!strings.Contains(gatesDocs["targeted_tests"].TriggeredHint, "no code or test files changed") {
		t.Fatalf("unexpected docs-only hints: %+v", gatesDocs)
	}
	newFileDiff := "diff --git a/internal/billing/new.go b/internal/billing/new.go\n--- /dev/null\n+++ b/internal/billing/new.go\n@@ -0,0 +1,2 @@\n+package billing\n+func Run() {}\n"
	resNew := SimulateConfig(eff, prov, SimulateOptions{Diff: newFileDiff, Round: 1, HumanTask: true})
	for _, g := range resNew.Deterministic {
		if g.ID == "test_coverage_delta" && !strings.Contains(g.TriggeredHint, "flags 1 new code file") {
			t.Fatalf("expected new code file coverage hint, got %q", g.TriggeredHint)
		}
	}
}
