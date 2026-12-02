package pipeline

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestWebMergePipelineLayersDefaultsMatchServer pins the defaults the web
// editor's mergePipelineLayers hard-codes (web/src/pages/project-settings/
// pipeline/helpers.ts) to the server's, so changing one without the other
// fails here instead of leaving stale "Inherit (...)" placeholders (Audit
// #2603.28). The web package has no test runner, so the source is read.
func TestWebMergePipelineLayersDefaultsMatchServer(t *testing.T) {
	path := filepath.Join("..", "..", "..", "web", "src", "pages", "project-settings", "pipeline", "helpers.ts")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	def := SystemDefaults()
	quoted := func(items []string) string {
		q := make([]string, len(items))
		for i, s := range items {
			q[i] = "'" + s + "'"
		}
		return "[" + strings.Join(q, ", ") + "]"
	}
	wants := map[string]string{
		"DEFAULT_COUNCIL_FAMILIES": "const DEFAULT_COUNCIL_FAMILIES = " + quoted(def.MultiModel.Families),
		"DEFAULT_TRIGGER_STAKES":   "const DEFAULT_TRIGGER_STAKES = " + quoted(def.MultiModel.TriggerStakes),
		"max_rounds":               fmt.Sprintf("max_rounds: %d,", def.Loop.MaxRounds),
		"yield_floor":              fmt.Sprintf("yield_floor: %v,", def.Loop.YieldFloor),
		"need_base":                fmt.Sprintf("need_base: %d,", def.Loop.NeedBase),
		"need_growth":              fmt.Sprintf("need_growth: %d,", def.Loop.NeedGrowth),
		"disable_probes":           fmt.Sprintf("disable_probes: %t,", def.Loop.DisableProbes),
		"max_findings":             fmt.Sprintf("aggregator: { max_findings: %d }", def.Aggregator.MaxFindings),
		"first_round_only":         fmt.Sprintf("first_round_only: %t,", def.MultiModel.FirstRoundOnly),
		"max_concurrent_gateway":   fmt.Sprintf("max_concurrent_gateway: %d,", def.MultiModel.MaxConcurrentGateway),
		"report_openllms":          fmt.Sprintf("report_openllms: %t,", def.MultiModel.ReportOpenLLMs),
		"multi_model.enabled":      fmt.Sprintf("enabled: %t,", def.MultiModel.Enabled),
		"expanded_checks":          fmt.Sprintf("expanded_checks: %t,", def.ExpandedChecks),
	}
	for name, want := range wants {
		if !strings.Contains(src, want) {
			t.Errorf("helpers.ts no longer contains the server default for %s: want %q", name, want)
		}
	}
	// The web family list must also be only families the server accepts.
	m := regexp.MustCompile(`DEFAULT_COUNCIL_FAMILIES = \[([^\]]*)\]`).FindStringSubmatch(src)
	if m == nil {
		t.Fatal("DEFAULT_COUNCIL_FAMILIES not found in helpers.ts")
	}
	for _, f := range regexp.MustCompile(`'([^']+)'`).FindAllStringSubmatch(m[1], -1) {
		if !knownModelFamilies[f[1]] {
			t.Errorf("helpers.ts default family %q is not a known server family", f[1])
		}
	}
}
