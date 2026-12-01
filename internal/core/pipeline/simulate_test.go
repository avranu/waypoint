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
	if elapsed > 100*time.Millisecond {
		t.Fatalf("pathological ** glob took %v (expected < 100ms)", elapsed)
	}
	// Positive match sanity check for DP matcher.
	if !matchPathGlob("web/**/pages/*.tsx", "web/src/a/b/pages/Login.tsx") {
		t.Fatalf("expected ** glob to match nested path")
	}
	if !matchPathGlob("**/Login.tsx", "Login.tsx") {
		t.Fatalf("expected leading ** to match zero directories")
	}
	if matchPathGlob("web/**/*.tsx", "web/src/Login.go") {
		t.Fatalf("unexpected match for wrong extension")
	}
}
