package modelselect_test

import (
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	ms "git.jmann.me/claude/waypoint/internal/core/modelselect"
)

func resolve(t *testing.T, in ms.ResolveInput) ms.ResolveResult {
	t.Helper()
	res, err := ms.Resolve(in)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	return res
}

func models(res ms.ResolveResult) []string {
	out := []string{}
	for _, c := range res.Candidates {
		out = append(out, c.Model)
	}
	return out
}

func wantModels(t *testing.T, res ms.ResolveResult, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if got := models(res); !slices.Equal(got, want) {
		t.Errorf("models = %v, want %v", got, want)
	}
}

// poolPolicy gives the role one candidate per pool, model named for it.
// An empty pool uses an unmetered CLI (opencode) because metered CLIs always
// fall back to their structural quota pool.
func poolPolicy(role string, pools ...string) *ms.Policy {
	var cands []ms.CandidateSpec
	for _, p := range pools {
		cli, name := "claude", "m-"+p
		if p == "" {
			cli, name = "codex", "m-free"
		}
		cands = append(cands, ms.CandidateSpec{CLI: cli, Model: name, Pool: p})
	}
	return &ms.Policy{Roles: map[string]ms.RoleConfig{role: {Candidates: cands}}}
}

func TestDefaultExclusions(t *testing.T) {
	// Go defaults carry NO hardcoded model-name bans (only the structural
	// opencode.DirectZen boundary lives in code; plan/burn-rate exclusions are
	// configured by the operator in server_settings).
	if def := ms.DefaultPolicy(); len(def.Exclusions) != 0 {
		t.Fatalf("DefaultPolicy().Exclusions = %+v, want empty", def.Exclusions)
	}
	cases := []struct {
		name     string
		entry    ms.ModelEntry
		excluded bool
	}{
		{"fable not hardcoded", ms.ModelEntry{CLI: "claude", Model: "claude-fable-5-2"}, false},
		{"carbon not hardcoded", ms.ModelEntry{CLI: "antigravity", Model: "gemini-4-carbon"}, false},
		{"pro orchestrator not hardcoded", ms.ModelEntry{CLI: "antigravity", Model: "gemini-pro-orchestrator", DisplayName: "Orchestrator (Carbon)"}, false},
		{"antigravity opus not hardcoded", ms.ModelEntry{CLI: "antigravity", Model: "claude-opus-5-5"}, false},
		{"claudeAgent opus", ms.ModelEntry{CLI: "claude", ProviderInstanceID: "claudeAgent", Model: "claude-opus-5-6", Pool: "claude"}, false},
		{"zen by name", ms.ModelEntry{CLI: "opencode", Model: "opencode/big-pickle"}, true},
		{"zen bare", ms.ModelEntry{CLI: "opencode", Model: "big-pickle"}, true},
		{"zen by provider", ms.ModelEntry{CLI: "t3", ProviderInstanceID: "opencode", Model: "opencode/big-pickle"}, true},
		{"openllms through opencode", ms.ModelEntry{CLI: "opencode", ProviderInstanceID: "opencode", Model: "openllms/free"}, false},
		{"bare name elsewhere", ms.ModelEntry{CLI: "claude", Model: "sonnet"}, false},
	}
	for _, c := range cases {
		for name, p := range map[string]ms.Policy{"default": ms.DefaultPolicy(), "zero": {}} {
			got, reason := ms.IsExcluded(p, c.entry)
			if got != c.excluded || got != (reason != "") {
				t.Errorf("%s (%s policy): IsExcluded = %v %q, want %v", c.name, name, got, reason, c.excluded)
			}
		}
	}
}

func TestOperatorConfiguredExclusions(t *testing.T) {
	opPolicy := ms.Policy{
		Exclusions: []ms.ExclusionRule{
			{Pattern: "*fable*", Reason: "plan ban"},
			{Pattern: "*carbon*", Reason: "plan ban"},
			{Pattern: "gemini-pro-orchestrator", Reason: "plan ban"},
			{Pattern: "*/gemini-pro-orchestrator", Reason: "plan ban"},
			{Pattern: "antigravity*/claude-opus-*", Reason: "plan ban"},
		},
	}
	cases := []struct {
		name     string
		entry    ms.ModelEntry
		excluded bool
	}{
		{"fable", ms.ModelEntry{CLI: "claude", Model: "claude-fable-5-2"}, true},
		{"fable nested route", ms.ModelEntry{CLI: "opencode", Model: "openllms/orcarouter/anthropic/claude-fable-5"}, true},
		{"fable upper case", ms.ModelEntry{CLI: "claude", Model: "Claude-FABLE"}, true},
		{"carbon", ms.ModelEntry{CLI: "antigravity", Model: "gemini-4-carbon"}, true},
		{"carbon display name", ms.ModelEntry{CLI: "antigravity", Model: "gemini-x", DisplayName: "Orchestrator (Carbon)"}, true},
		{"pro orchestrator", ms.ModelEntry{CLI: "antigravity", Model: "gemini-pro-orchestrator"}, true},
		{"pro orchestrator prefixed", ms.ModelEntry{CLI: "t3", Model: "antigravity/gemini-pro-orchestrator"}, true},
		{"pro orchestrator with effort", ms.ModelEntry{CLI: "antigravity", Model: "gemini-pro-orchestrator-high"}, true},
		{"neon orchestrator allowed", ms.ModelEntry{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "gemini-pro-orchestrator-neon", DisplayName: "Orchestrator (Neon)", Pool: "antigravity:gemini"}, false},
		{"neon orchestrator with effort allowed", ms.ModelEntry{CLI: "antigravity", Model: "gemini-pro-orchestrator-neon-high"}, false},
		{"antigravity opus", ms.ModelEntry{CLI: "antigravity", Model: "claude-opus-5-5"}, true},
		{"antigravity opus prefixed", ms.ModelEntry{CLI: "t3", Model: "antigravity/claude-opus-5-5"}, true},
		{"antigravity-claude opus", ms.ModelEntry{CLI: "t3", ProviderInstanceID: "antigravity-claude", Model: "claude-opus-5-5"}, true},
		{"claudeAgent opus allowed", ms.ModelEntry{CLI: "claude", ProviderInstanceID: "claudeAgent", Model: "claude-opus-5-6", Pool: "claude"}, false},
	}
	for _, c := range cases {
		got, reason := ms.IsExcluded(opPolicy, c.entry)
		if got != c.excluded || got != (reason != "") {
			t.Errorf("%s: IsExcluded = %v %q, want %v", c.name, got, reason, c.excluded)
		}
	}

	// Multi-wildcard glob patterns (prefix, middle, suffix, and boundary overlap).
	multi := ms.Policy{Exclusions: []ms.ExclusionRule{
		{Pattern: "antigravity*/*opus*5*", Reason: "multi"},
		{Pattern: "a*ba", Reason: "overlap"},
	}}
	for _, c := range []struct {
		entry    ms.ModelEntry
		excluded bool
	}{
		{ms.ModelEntry{CLI: "antigravity", Model: "claude-opus-5-5"}, true},
		{ms.ModelEntry{CLI: "antigravity", Model: "claude-opus-4-0"}, false},
		{ms.ModelEntry{CLI: "claude", Model: "aba"}, true},
		{ms.ModelEntry{CLI: "claude", Model: "ab"}, false},
		{ms.ModelEntry{CLI: "claude", Model: "axxxba"}, true},
	} {
		if got, _ := ms.IsExcluded(multi, c.entry); got != c.excluded {
			t.Errorf("multi-glob(%s/%s) = %v, want %v", c.entry.CLI, c.entry.Model, got, c.excluded)
		}
	}
}

func TestExclusionsAreEditable(t *testing.T) {
	off := false
	p := ms.Policy{Exclusions: []ms.ExclusionRule{}, BlockDirectOpenCodeZen: &off}
	for _, e := range []ms.ModelEntry{{CLI: "claude", Model: "claude-fable-5-2"}, {CLI: "opencode", Model: "opencode/big-pickle"}} {
		if out, why := ms.IsExcluded(p, e); out {
			t.Errorf("%s still excluded with rules off: %s", e.Model, why)
		}
	}
	p = ms.Policy{Exclusions: []ms.ExclusionRule{{Pattern: "claudeAgent/claude-opus-*"}}}
	if out, _ := ms.IsExcluded(p, ms.ModelEntry{CLI: "claude", ProviderInstanceID: "claudeAgent", Model: "claude-opus-5-6"}); !out {
		t.Error("an added rule did not apply")
	}
}

func TestExcludedCandidatesAreNotOffered(t *testing.T) {
	var cands []ms.CandidateSpec
	for _, m := range []string{"claude-fable-5-2", "gemini-4-carbon", "gemini-pro-orchestrator", "gemini-pro-orchestrator-neon"} {
		cands = append(cands, ms.CandidateSpec{CLI: "antigravity", Model: m})
	}
	p := &ms.Policy{
		Roles: map[string]ms.RoleConfig{ms.RoleWorker: {Candidates: cands}},
		Exclusions: []ms.ExclusionRule{
			{Pattern: "*fable*", Reason: "operator"},
			{Pattern: "*carbon*", Reason: "operator"},
			{Pattern: "gemini-pro-orchestrator", Reason: "operator"},
		},
	}
	wantModels(t, resolve(t, ms.ResolveInput{Role: ms.RoleWorker, Policy: p}), "gemini-pro-orchestrator-neon")
}

func TestRankingTiers(t *testing.T) {
	p := poolPolicy(ms.RoleWorker, "over", "unknown-busy", "held", "missing", "behind-small", "", "behind-big", "unknown-idle")
	pools := []ms.PoolState{
		{Pool: "over", Headroom: -3},
		{Pool: "unknown-busy", Unknown: true, Headroom: 90, InFlight: 2},
		{Pool: "held", Held: true, Headroom: 99},
		{Pool: "behind-small", Headroom: 4},
		{Pool: "behind-big", Headroom: 30},
		{Pool: "unknown-idle", Unknown: true},
	}
	res := resolve(t, ms.ResolveInput{Role: ms.RoleWorker, Policy: p, Pools: pools})
	wantModels(t, res, "m-behind-big", "m-behind-small", "m-free", "m-missing", "m-unknown-idle", "m-unknown-busy", "m-over")
	if res.ReasonCode != "resolved" {
		t.Errorf("reason = %q", res.ReasonCode)
	}
}

func TestOverPaceOrderAndStableTies(t *testing.T) {
	p := poolPolicy(ms.RoleWorker, "worse", "first", "second", "slightly")
	res := resolve(t, ms.ResolveInput{Role: ms.RoleWorker, Policy: p, Pools: []ms.PoolState{
		{Pool: "worse", Headroom: -20}, {Pool: "first", Headroom: 7}, {Pool: "second", Headroom: 7}, {Pool: "slightly", Headroom: -1},
	}})
	wantModels(t, res, "m-first", "m-second", "m-slightly", "m-worse")
}

func TestInFlightPenalty(t *testing.T) {
	p := poolPolicy(ms.RoleWorker, "a", "b")
	pools := []ms.PoolState{{Pool: "a", Headroom: 12}, {Pool: "b", Headroom: 10}}
	wantModels(t, resolve(t, ms.ResolveInput{Role: ms.RoleWorker, Policy: p, Pools: pools}), "m-a", "m-b")
	pools[0].InFlight = 1
	wantModels(t, resolve(t, ms.ResolveInput{Role: ms.RoleWorker, Policy: p, Pools: pools}), "m-b", "m-a")
	p.InFlightPenalty = 0.5
	wantModels(t, resolve(t, ms.ResolveInput{Role: ms.RoleWorker, Policy: p, Pools: pools}), "m-a", "m-b")
}

func TestUnmeteredAgainstMeteredPools(t *testing.T) {
	// Default RoleScout sets PreferUnmetered=true, so unmetered openllms/free
	// offloads cheap probes ahead of both over-pace and behind-pace metered pools.
	in := ms.ResolveInput{Role: ms.RoleScout, Pools: []ms.PoolState{
		{Pool: "claude", Headroom: -2}, {Pool: "antigravity:gemini", Held: true},
	}}
	wantModels(t, resolve(t, in), "openllms/free", "haiku")

	in.Pools = []ms.PoolState{{Pool: "claude", Headroom: 8}, {Pool: "antigravity:gemini", Held: true}}
	wantModels(t, resolve(t, in), "openllms/free", "haiku")

	// When PreferUnmetered is false, behind-pace metered pools lead unmetered
	// fallbacks, while over-pace metered pools fall behind them.
	pNoPref := ms.DefaultPolicy()
	sc := pNoPref.Roles[ms.RoleScout]
	sc.PreferUnmetered = false
	pNoPref.Roles[ms.RoleScout] = sc
	in.Policy = &pNoPref
	wantModels(t, resolve(t, in), "haiku", "openllms/free")

	in.Pools = []ms.PoolState{{Pool: "claude", Headroom: -2}, {Pool: "antigravity:gemini", Held: true}}
	wantModels(t, resolve(t, in), "openllms/free", "haiku")

	// A hold on the unmetered pool (a runaway) is respected.
	in.Policy = nil
	in.Pools = []ms.PoolState{{Pool: "claude", Headroom: 8}, {Pool: "antigravity:gemini", Held: true}, {Pool: "", Held: true}}
	wantModels(t, resolve(t, in), "haiku")
}

func TestAllHeld(t *testing.T) {
	res := resolve(t, ms.ResolveInput{Role: ms.RoleWorker, Pools: []ms.PoolState{
		{Pool: "claude", Held: true}, {Pool: "antigravity:gemini", Held: true}, {Pool: "antigravity:3p", Held: true},
		// A second, unheld entry doesn't lift a hold.
		{Pool: "claude", Headroom: 50},
	}})
	wantModels(t, res)
	if res.ReasonCode != "all_pools_held" {
		t.Errorf("reason = %q", res.ReasonCode)
	}
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"candidates":[]`) {
		t.Errorf("candidates not an empty list: %s", b)
	}
}

func TestNoMatchingCandidates(t *testing.T) {
	p := &ms.Policy{Roles: map[string]ms.RoleConfig{ms.RoleScout: {Candidates: []ms.CandidateSpec{}}}}
	res := resolve(t, ms.ResolveInput{Role: ms.RoleScout, Policy: p})
	wantModels(t, res)
	if res.ReasonCode != "no_matching_candidates" {
		t.Errorf("reason = %q", res.ReasonCode)
	}
}

func TestReasoningPrefersPrimaryPool(t *testing.T) {
	pools := []ms.PoolState{
		{Pool: "antigravity:gemini", Headroom: -30, InFlight: 4},
		{Pool: "claude", Headroom: 5},
		{Pool: "antigravity:3p", Headroom: 40},
	}
	in := ms.ResolveInput{Role: ms.RoleReasoning, Surface: ms.SurfaceT3, Pools: pools}
	res := resolve(t, in)
	wantModels(t, res, "gemini-4-neon", "claude-sonnet-5-5", "claude-sonnet-5-6")
	if res.ReasonCode != "primary_preferred" {
		t.Errorf("reason = %q", res.ReasonCode)
	}

	in.Pools[0] = ms.PoolState{Pool: "antigravity:gemini", Held: true}
	res = resolve(t, in)
	wantModels(t, res, "claude-sonnet-5-5", "claude-sonnet-5-6")
	if res.ReasonCode != "shifted_on_hold" {
		t.Errorf("reason = %q", res.ReasonCode)
	}

	in.Pools[0] = ms.PoolState{Pool: "antigravity:gemini", Headroom: 90}
	in.PrimaryPool = "claude"
	wantModels(t, resolve(t, in), "claude-sonnet-5-6", "gemini-4-neon", "claude-sonnet-5-5")

	// Background work has no primary: headroom alone ranks it.
	in.Role = ms.RoleBackground
	res = resolve(t, in)
	wantModels(t, res, "gemini-4-neon", "claude-sonnet-5-5", "claude-sonnet-5-6")
	if res.ReasonCode != "resolved" {
		t.Errorf("reason = %q", res.ReasonCode)
	}
}

func TestDefaultRoles(t *testing.T) {
	want := map[string]map[string][]string{
		ms.RoleScout: {
			ms.SurfaceCLI: {"openllms/free", "haiku", "gemini-4-hydrogen"},
			ms.SurfaceT3:  {"claude-haiku-5-5", "gemini-4-hydrogen"},
		},
		ms.RoleWorker: {
			ms.SurfaceCLI: {"gemini-helium-high", "sonnet", "claude-sonnet-5-5-high"},
			ms.SurfaceT3:  {"gemini-helium", "claude-sonnet-5-6", "claude-sonnet-5-5"},
		},
		ms.RoleReasoning: {
			ms.SurfaceCLI: {"gemini-4-neon-high", "sonnet", "claude-sonnet-5-5-high"},
			ms.SurfaceT3:  {"gemini-4-neon", "claude-sonnet-5-6", "claude-sonnet-5-5"},
		},
		ms.RoleBackground: {
			ms.SurfaceCLI: {"gemini-4-neon-high", "sonnet", "claude-sonnet-5-5-high"},
			ms.SurfaceT3:  {"gemini-4-neon", "claude-sonnet-5-6", "claude-sonnet-5-5"},
		},
	}
	for role, surfaces := range want {
		for surface, names := range surfaces {
			// With no readings, metered pools keep policy order, behind the free one.
			res := resolve(t, ms.ResolveInput{Role: role, Surface: surface})
			if got := models(res); !slices.Equal(got, names) {
				t.Errorf("%s/%s = %v, want %v", role, surface, got, names)
			}
			if role == ms.RoleReasoning || role == ms.RoleBackground {
				for _, c := range res.Candidates {
					if c.Effort != "high" || strings.Contains(c.Model, "helium") {
						t.Errorf("%s/%s offers %s at %q", role, surface, c.Model, c.Effort)
					}
				}
			}
		}
	}
	if res := resolve(t, ms.ResolveInput{Role: ms.RoleScout}); res.Surface != ms.SurfaceCLI {
		t.Errorf("default surface = %q", res.Surface)
	}
}

func TestResultCarriesNoQuotaFigures(t *testing.T) {
	res := resolve(t, ms.ResolveInput{Role: ms.RoleWorker, Pools: []ms.PoolState{{Pool: "claude", Headroom: 37.25, InFlight: 3}}})
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"37.25", "headroom", "in_flight", "held", "unknown"} {
		if strings.Contains(string(b), leak) {
			t.Errorf("result carries %q: %s", leak, b)
		}
	}
}

func TestConfined(t *testing.T) {
	wantModels(t, resolve(t, ms.ResolveInput{Role: ms.RoleScout, Confined: true}), "openllms/free", "haiku")

	// With nothing declared, the CLI decides.
	var cands []ms.CandidateSpec
	for _, cli := range []string{"antigravity", "codex", "claude", "opencode"} {
		cands = append(cands, ms.CandidateSpec{CLI: cli, Model: "openllms/" + cli})
	}
	p := &ms.Policy{Roles: map[string]ms.RoleConfig{ms.RoleWorker: {Candidates: cands}}}
	wantModels(t, resolve(t, ms.ResolveInput{Role: ms.RoleWorker, Policy: p, Confined: true}), "openllms/opencode", "openllms/claude")

	res := resolve(t, ms.ResolveInput{Role: ms.RoleReasoning, Confined: true, Pools: []ms.PoolState{{Pool: "antigravity:gemini", Held: true}}})
	wantModels(t, res, "sonnet")
	// The primary pool had nothing to offer, held or not.
	if res.ReasonCode != "resolved" {
		t.Errorf("reason = %q", res.ReasonCode)
	}
}

func TestFamilyOf(t *testing.T) {
	for model, want := range map[string]string{
		"antigravity/claude-sonnet-5-5":      "claude",
		"antigravity-claude/claude-opus-5-5": "claude",
		"claudeAgent/claude-sonnet-5-6":      "claude",
		"claude-sonnet-5-5-high":             "claude",
		"haiku":                              "claude",
		"t3/antigravity/gemini-4-neon":       "gemini",
		"antigravity-gemini/gemini-helium":   "gemini",
		"gemini-4-hydrogen-medium":           "gemini",
		"codex/gpt-6-codex":                  "openai",
		"o3-mini":                            "openai",
		"grok-5":                             "grok",
		"orcarouter/deepseek/deepseek-flash": "deepseek",
		"gemini-2.5-flash":                   "gemini",
		"flash":                              "gemini",
		"mistral-flash-small":                "",
		"carbonated-model":                   "",
		"openllms/free":                      "openllms",
		"opencode/openllms/code":             "openllms",
		"something-else":                     "",
		"":                                   "",
	} {
		if got := ms.FamilyOf(model); got != want {
			t.Errorf("FamilyOf(%q) = %q, want %q", model, got, want)
		}
	}
	if !ms.DefaultConfinable("claude") || !ms.DefaultConfinable("opencode") || ms.DefaultConfinable("antigravity") {
		t.Errorf("DefaultConfinable unexpected results")
	}
}

func TestCrossFamily(t *testing.T) {
	// Soft cross-family preference: other families rank ahead of the parent's
	// family, while same-family candidates stay at the tail as fallback.
	in := ms.ResolveInput{Role: ms.RoleWorker, Surface: ms.SurfaceT3, ParentModel: "antigravity/claude-sonnet-5-5"}
	wantModels(t, resolve(t, in), "gemini-helium", "claude-sonnet-5-6", "claude-sonnet-5-5")

	// Even when the parent's family has more headroom, cross-family still wins.
	in.ParentModel = "t3/antigravity/gemini-4-neon"
	in.Pools = []ms.PoolState{
		{Pool: "antigravity:gemini", Headroom: 50},
		{Pool: "claude", Headroom: 10},
		{Pool: "antigravity:3p", Headroom: -5},
	}
	res := resolve(t, in)
	wantModels(t, res, "claude-sonnet-5-6", "claude-sonnet-5-5", "gemini-helium")
	if res.ReasonCode != "resolved" {
		t.Errorf("reason = %q, want resolved", res.ReasonCode)
	}

	// An explicit ExcludeFamily overrides ParentModel.
	in.ExcludeFamily = " Claude "
	in.Pools = nil
	wantModels(t, resolve(t, in), "gemini-helium", "claude-sonnet-5-6", "claude-sonnet-5-5")

	// When only the avoided family is eligible (e.g. other families aren't
	// confinable or are held), fall back to it rather than returning empty.
	in.ExcludeFamily, in.Confined, in.ParentModel = "claude", true, ""
	res = resolve(t, in)
	wantModels(t, res, "claude-sonnet-5-6")
	if res.ReasonCode != "same_family_fallback" {
		t.Errorf("reason = %q, want same_family_fallback", res.ReasonCode)
	}

	// Same-family fallback when all cross-family pools are held.
	res = resolve(t, ms.ResolveInput{
		Role:        ms.RoleWorker,
		Surface:     ms.SurfaceT3,
		ParentModel: "t3/antigravity/gemini-4-neon",
		Pools: []ms.PoolState{
			{Pool: "claude", Held: true},
			{Pool: "antigravity:3p", Held: true},
			{Pool: "antigravity:gemini", Headroom: 20},
		},
	})
	wantModels(t, res, "gemini-helium")
	if res.ReasonCode != "same_family_fallback" {
		t.Errorf("reason = %q, want same_family_fallback", res.ReasonCode)
	}
}

func TestCatalogEnrichesCandidates(t *testing.T) {
	p := &ms.Policy{
		Roles: map[string]ms.RoleConfig{ms.RoleWorker: {Candidates: []ms.CandidateSpec{
			{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "gemini-next"},
			{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "mystery"},
		}}},
		Exclusions: []ms.ExclusionRule{{Pattern: "*carbon*", Reason: "operator"}},
	}
	cat := ms.StaticCatalog{
		{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "gemini-next", DisplayName: "Orchestrator (Carbon)"},
		{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "mystery", Pool: "antigravity:3p", Family: "Grok", Confinable: true},
	}
	res := resolve(t, ms.ResolveInput{Role: ms.RoleWorker, Policy: p, Catalog: cat, Confined: true})
	want := []ms.Candidate{{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "mystery", Pool: "antigravity:3p", Family: "grok"}}
	if !reflect.DeepEqual(res.Candidates, want) {
		t.Errorf("candidates = %+v, want %+v", res.Candidates, want)
	}
}

func TestCatalogAddsRoleModels(t *testing.T) {
	cat := ms.StaticCatalog{
		// Already in the policy: listed once.
		{CLI: "claude", ProviderInstanceID: "claudeAgent", Model: "sonnet", Pool: "claude", Roles: []string{ms.RoleWorker}},
		{CLI: "codex", ProviderInstanceID: "codex", Model: "gpt-6", Effort: "high", Pool: "openai", Roles: []string{ms.RoleWorker}, Surfaces: []string{ms.SurfaceCLI}},
		{CLI: "codex", Model: "gpt-6-t3", Pool: "openai", Roles: []string{ms.RoleWorker}, Surfaces: []string{ms.SurfaceT3}},
		{CLI: "codex", Model: "gpt-scout", Pool: "openai", Roles: []string{ms.RoleScout}},
		{CLI: "claude", Model: "claude-fable-5-2", Pool: "claude", Roles: []string{ms.RoleWorker}},
	}
	p := ms.DefaultPolicy()
	p.Exclusions = []ms.ExclusionRule{{Pattern: "*fable*", Reason: "operator"}}
	in := ms.ResolveInput{Role: ms.RoleWorker, Policy: &p, Catalog: cat, Pools: []ms.PoolState{{Pool: "openai", Headroom: 10}}}
	res := resolve(t, in)
	wantModels(t, res, "gpt-6", "gemini-helium-high", "sonnet", "claude-sonnet-5-5-high")
	want := ms.Candidate{CLI: "codex", ProviderInstanceID: "codex", Model: "gpt-6", Effort: "high", Pool: "openai", Family: "openai"}
	if len(res.Candidates) > 0 && res.Candidates[0] != want {
		t.Errorf("discovered candidate = %+v, want %+v", res.Candidates[0], want)
	}
	in.Confined = true
	wantModels(t, resolve(t, in), "sonnet")
}

func TestInvalidInput(t *testing.T) {
	for _, in := range []ms.ResolveInput{
		{},
		{Role: "manager"},
		{Role: "Bad Role"},
		{Role: ms.RoleScout, Surface: "web"},
		{Role: ms.RoleScout, Count: -1},
		{Role: ms.RoleScout, Count: ms.MaxResolveCount + 1},
	} {
		if _, err := ms.Resolve(in); !kernel.IsInvalid(err) {
			t.Errorf("Resolve(%+v) error = %v, want invalid", in, err)
		}
	}
}

func TestValidatePolicy(t *testing.T) {
	if err := ms.ValidatePolicy(ms.DefaultPolicy()); err != nil {
		t.Errorf("default policy: %v", err)
	}
	if err := ms.ValidatePolicy(ms.Policy{}); err != nil {
		t.Errorf("empty policy: %v", err)
	}
	role := func(name string, c ms.CandidateSpec) ms.Policy {
		return ms.Policy{Roles: map[string]ms.RoleConfig{name: {Candidates: []ms.CandidateSpec{c}}}}
	}
	ok := ms.CandidateSpec{CLI: "claude", Model: "sonnet"}
	if err := ms.ValidatePolicy(ms.Policy{Roles: map[string]ms.RoleConfig{
		"reviewer": {
			Purpose: "review", Weakest: "sonnet", Effort: "high", GatewayPaid: "fallback",
			Candidates: []ms.CandidateSpec{{CLI: "opencode", Model: "openllms/review", GatewayWeakest: "sonnet", GatewayPaid: "never"}},
		},
	}}); err != nil {
		t.Errorf("valid custom role: %v", err)
	}
	for name, p := range map[string]ms.Policy{
		"version":           {Version: -1},
		"negative":          {InFlightPenalty: -1},
		"nan":               {InFlightPenalty: math.NaN()},
		"pattern":           {Exclusions: []ms.ExclusionRule{{Pattern: "  "}}},
		"role_empty":        role("", ok),
		"role_upper":        role("Reviewer", ok),
		"role_space":        role("bad role", ok),
		"role_traversal":    role("../bad", ok),
		"role_purpose":      {Roles: map[string]ms.RoleConfig{"reviewer": {Purpose: "Bad Purpose", Candidates: []ms.CandidateSpec{ok}}}},
		"role_weakest":      {Roles: map[string]ms.RoleConfig{"reviewer": {Weakest: "../bad;rm", Candidates: []ms.CandidateSpec{ok}}}},
		"role_effort":       {Roles: map[string]ms.RoleConfig{"reviewer": {Effort: "turbo", Candidates: []ms.CandidateSpec{ok}}}},
		"role_gateway_paid": {Roles: map[string]ms.RoleConfig{"reviewer": {GatewayPaid: "always", Candidates: []ms.CandidateSpec{ok}}}},
		"cli":               role(ms.RoleScout, ms.CandidateSpec{Model: "sonnet"}),
		"model":             role(ms.RoleScout, ms.CandidateSpec{CLI: "claude"}),
		"surface":           role(ms.RoleScout, ms.CandidateSpec{CLI: "claude", Model: "sonnet", Surfaces: []string{"web"}}),
		"cand_effort":       role(ms.RoleScout, ms.CandidateSpec{CLI: "claude", Model: "sonnet", Effort: "turbo"}),
		"cand_weakest":      role(ms.RoleScout, ms.CandidateSpec{CLI: "opencode", Model: "openllms/code", GatewayWeakest: ";bad"}),
		"cand_paid":         role(ms.RoleScout, ms.CandidateSpec{CLI: "opencode", Model: "openllms/code", GatewayPaid: "yes"}),
	} {
		if err := ms.ValidatePolicy(p); !kernel.IsInvalid(err) {
			t.Errorf("%s: error = %v, want invalid", name, err)
		}
	}
}

func TestNormalizePolicy(t *testing.T) {
	if got := ms.NormalizePolicy(ms.Policy{}); !reflect.DeepEqual(got, ms.DefaultPolicy()) {
		t.Errorf("zero policy normalizes to %+v", got)
	}
	in := ms.Policy{
		Exclusions: []ms.ExclusionRule{},
		Roles:      map[string]ms.RoleConfig{ms.RoleScout: {Candidates: []ms.CandidateSpec{}}},
	}
	// Explicit empty lists survive being stored and read back.
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var stored ms.Policy
	if err := json.Unmarshal(b, &stored); err != nil {
		t.Fatal(err)
	}
	got := ms.NormalizePolicy(stored)
	if len(got.Exclusions) != 0 || len(got.Roles[ms.RoleScout].Candidates) != 0 {
		t.Errorf("explicit empty lists were filled: %+v", got)
	}
	if len(got.Roles[ms.RoleWorker].Candidates) == 0 || got.InFlightPenalty != ms.DefaultInFlightPenalty {
		t.Errorf("missing fields were not filled: %+v", got)
	}
	if len(stored.Roles) != 1 {
		t.Errorf("input was changed: %+v", stored.Roles)
	}
}

// Base-name policy candidates match effort-suffixed catalog rows (such as agy
// models' -high/-low rows), inheriting pool, display name, family, and
// confinability (Audit 5933.1).
func TestCatalogLookupMatchesEffortSuffixedCatalogEntries(t *testing.T) {
	p := &ms.Policy{
		Roles: map[string]ms.RoleConfig{ms.RoleWorker: {Candidates: []ms.CandidateSpec{
			{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "claude-sonnet-5-7", Surfaces: []string{ms.SurfaceCLI}},
			{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "gemini-5-preview", Surfaces: []string{ms.SurfaceCLI}},
			{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "gemini-5-nova", Surfaces: []string{ms.SurfaceCLI}},
		}}},
		Exclusions: []ms.ExclusionRule{{Pattern: "*carbon preview*", Reason: "plan ban"}},
	}
	cat := ms.StaticCatalog{
		{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "claude-sonnet-5-7-low", Pool: "antigravity:3p", Family: "claude", DisplayName: "Claude Sonnet 5.7", Surfaces: []string{ms.SurfaceCLI}, Confinable: false},
		{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "claude-sonnet-5-7-high", Pool: "antigravity:3p", Family: "claude", DisplayName: "Claude Sonnet 5.7", Surfaces: []string{ms.SurfaceCLI}, Confinable: false},
		{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "gemini-5-preview-high", Pool: "antigravity:gemini", Family: "gemini", DisplayName: "Orchestrator (Carbon Preview)", Surfaces: []string{ms.SurfaceCLI}, Confinable: false},
		{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "gemini-5-nova-high", Pool: "antigravity:gemini", Family: "gemini", DisplayName: "Gemini 5 Nova", Surfaces: []string{ms.SurfaceCLI}, Confinable: false},
	}
	res := resolve(t, ms.ResolveInput{
		Role: ms.RoleWorker, Surface: ms.SurfaceCLI, Policy: p, Catalog: cat,
		Pools: []ms.PoolState{
			{Pool: "antigravity:3p", Held: true},
			{Pool: "antigravity:gemini", Headroom: 20},
		},
	})
	wantModels(t, res, "gemini-5-nova")
}

// -max after codex (gpt-5.1-codex-max) is a model variant, not an effort
// suffix, so it must not match or inherit metadata/exclusions from
// gpt-5.1-codex (Audit 5933.3).
func TestCodexMaxNotStrippedAsEffort(t *testing.T) {
	p := &ms.Policy{
		Roles: map[string]ms.RoleConfig{ms.RoleWorker: {Candidates: []ms.CandidateSpec{
			{CLI: "codex", ProviderInstanceID: "codex", Model: "gpt-5.1-codex-max"},
		}}},
		Exclusions: []ms.ExclusionRule{{Pattern: "Codex Base", Reason: "base excluded"}},
	}
	cat := ms.StaticCatalog{
		{CLI: "codex", ProviderInstanceID: "codex", Model: "gpt-5.1-codex", DisplayName: "Codex Base", Confinable: false},
	}
	res := resolve(t, ms.ResolveInput{Role: ms.RoleWorker, Policy: p, Catalog: cat})
	wantModels(t, res, "gpt-5.1-codex-max")
}

// Policy candidates on metered CLIs that omit pool must never fail open to
// unmetered when the caller's catalog does not contain the model (c11750).
func TestDefaultPoolPreventsFailOpenWithoutCatalog(t *testing.T) {
	p := &ms.Policy{
		Roles: map[string]ms.RoleConfig{ms.RoleWorker: {Candidates: []ms.CandidateSpec{
			{CLI: "claude", ProviderInstanceID: "claudeAgent", Model: "claude-sonnet-9-9"},
			{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "claude-sonnet-9-9"},
			{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "gemini-9-nova"},
			{CLI: "cursor", ProviderInstanceID: "cursor", Model: "grok-9"},
			{CLI: "opencode", ProviderInstanceID: "opencode", Model: "openllms/free"},
		}}},
	}
	res := resolve(t, ms.ResolveInput{
		Role: ms.RoleWorker, Policy: p,
		Pools: []ms.PoolState{
			{Pool: "claude", Held: true},
			{Pool: "antigravity:3p", Held: true},
			{Pool: "antigravity:gemini", Held: true},
			{Pool: "cursor", Held: true},
		},
	})
	wantModels(t, res, "openllms/free")
}

func TestCustomRoleAndMetadataInheritance(t *testing.T) {
	p := &ms.Policy{
		Roles: map[string]ms.RoleConfig{
			"reviewer": {
				Purpose:     "review",
				Weakest:     "sonnet",
				Effort:      "high",
				GatewayPaid: "fallback",
				Candidates: []ms.CandidateSpec{
					{CLI: "claude", ProviderInstanceID: "claudeAgent", Model: "sonnet"},
					{CLI: "opencode", Model: "openllms/review"},
					{CLI: "opencode", Model: "openllms/code", Effort: "xhigh", GatewayWeakest: "opus", GatewayPaid: "never"},
				},
			},
		},
	}
	res := resolve(t, ms.ResolveInput{
		Role:   "reviewer",
		Policy: p,
		Pools:  []ms.PoolState{{Pool: "claude", Headroom: 20}},
	})
	wantModels(t, res, "sonnet", "openllms/review", "openllms/code")
	if res.Candidates[0].Effort != "high" || res.Candidates[0].GatewayWeakest != "" || res.Candidates[0].GatewayPaid != "" {
		t.Errorf("claude candidate = %+v", res.Candidates[0])
	}
	if res.Candidates[1].Effort != "high" || res.Candidates[1].GatewayWeakest != "sonnet" || res.Candidates[1].GatewayPaid != "fallback" {
		t.Errorf("openllms/review candidate = %+v", res.Candidates[1])
	}
	if res.Candidates[2].Effort != "xhigh" || res.Candidates[2].GatewayWeakest != "opus" || res.Candidates[2].GatewayPaid != "never" {
		t.Errorf("openllms/code candidate = %+v", res.Candidates[2])
	}
}

func TestOpenCodeGoPoolAndPreferUnmetered(t *testing.T) {
	if got := ms.DefaultPool("opencode", "", "opencode-go/deepseek-v4.1-flash"); got != ms.PoolOpenCodeGo {
		t.Fatalf("DefaultPool(opencode-go) = %q, want %q", got, ms.PoolOpenCodeGo)
	}
	if got := ms.DefaultPool("opencode", "", "opencode/opencode-go/deepseek-v4.1-flash"); got != ms.PoolOpenCodeGo {
		t.Fatalf("DefaultPool(opencode/opencode-go) = %q, want %q", got, ms.PoolOpenCodeGo)
	}
	if got := ms.DefaultPool("opencode", "opencode", "t3/opencode/opencode-go/deepseek-v4.1-flash"); got != ms.PoolOpenCodeGo {
		t.Fatalf("DefaultPool(t3/opencode/opencode-go) = %q, want %q", got, ms.PoolOpenCodeGo)
	}
	if !ms.IsUnmeteredPool("") || !ms.IsUnmeteredPool(ms.PoolOpenCodeGo) || ms.IsUnmeteredPool("claude") {
		t.Fatalf("IsUnmeteredPool contract failed")
	}
	if got := ms.FamilyOf("opencode-go/deepseek-v4.1-flash"); got != "deepseek" {
		t.Errorf("FamilyOf(opencode-go/deepseek) = %q, want deepseek", got)
	}
	if got := ms.FamilyOf("opencode-go/claude-haiku-5-5"); got != "claude" {
		t.Errorf("FamilyOf(opencode-go/claude-haiku) = %q, want claude", got)
	}
	if out, why := ms.IsExcluded(ms.DefaultPolicy(), ms.ModelEntry{CLI: "opencode", Model: "opencode-go/deepseek-v4.1-flash"}); out {
		t.Errorf("opencode-go unexpectedly excluded: %s", why)
	}

	cands := []ms.CandidateSpec{
		{CLI: "claude", ProviderInstanceID: "claudeAgent", Model: "haiku"},
		{CLI: "opencode", Model: "opencode-go/deepseek-v4.1-flash"},
		{CLI: "opencode", Model: "openllms/free"},
	}
	pools := []ms.PoolState{
		{Pool: "claude", Headroom: 25},
		{Pool: ms.PoolOpenCodeGo, InFlight: 1},
	}

	pDefault := &ms.Policy{Roles: map[string]ms.RoleConfig{"fast": {Candidates: cands, PreferUnmetered: false}}}
	wantModels(t, resolve(t, ms.ResolveInput{Role: "fast", Policy: pDefault, Pools: pools}),
		"haiku", "openllms/free", "opencode-go/deepseek-v4.1-flash")

	pPrefer := &ms.Policy{Roles: map[string]ms.RoleConfig{"fast": {Candidates: cands, PreferUnmetered: true}}}
	wantModels(t, resolve(t, ms.ResolveInput{Role: "fast", Policy: pPrefer, Pools: pools}),
		"openllms/free", "opencode-go/deepseek-v4.1-flash", "haiku")

	poolsHeld := append(slices.Clone(pools), ms.PoolState{Pool: ms.PoolOpenCodeGo, Held: true})
	wantModels(t, resolve(t, ms.ResolveInput{Role: "fast", Policy: pPrefer, Pools: poolsHeld}),
		"openllms/free", "haiku")
}

func TestDistinctFamiliesAndCount(t *testing.T) {
	p := &ms.Policy{
		Roles: map[string]ms.RoleConfig{
			"council": {
				Candidates: []ms.CandidateSpec{
					{CLI: "claude", ProviderInstanceID: "claudeAgent", Model: "sonnet", Pool: "claude", Family: "claude"},
					{CLI: "antigravity", Model: "claude-sonnet-5-5-high", Pool: "antigravity:3p", Family: "claude"},
					{CLI: "antigravity", Model: "gemini-helium-high", Pool: "antigravity:gemini", Family: "gemini"},
					{CLI: "opencode", Model: "opencode-go/deepseek-v4.1-flash", Family: "deepseek"},
				},
			},
		},
	}
	pools := []ms.PoolState{
		{Pool: "claude", Headroom: 50},
		{Pool: "antigravity:3p", Headroom: 40},
		{Pool: "antigravity:gemini", Headroom: 30},
	}

	wantModels(t, resolve(t, ms.ResolveInput{Role: "council", Policy: p, Pools: pools, Count: 3}),
		"sonnet", "claude-sonnet-5-5-high", "gemini-helium-high")

	res := resolve(t, ms.ResolveInput{Role: "council", Policy: p, Pools: pools, Count: 3, DistinctFamilies: true})
	wantModels(t, res, "sonnet", "gemini-helium-high", "opencode-go/deepseek-v4.1-flash")

	poolsTwoFam := []ms.PoolState{
		{Pool: "claude", Headroom: 50},
		{Pool: "antigravity:3p", Headroom: 40},
		{Pool: "antigravity:gemini", Headroom: 30},
		{Pool: ms.PoolOpenCodeGo, Held: true},
	}
	res = resolve(t, ms.ResolveInput{Role: "council", Policy: p, Pools: poolsTwoFam, Count: 3, DistinctFamilies: true})
	wantModels(t, res, "sonnet", "gemini-helium-high")
}

func TestNormalizeAndInheritEffortAndGatewayPaid(t *testing.T) {
	p := ms.Policy{
		Roles: map[string]ms.RoleConfig{
			"review": {
				Weakest:     " sonnet ",
				Effort:      " HIGH ",
				GatewayPaid: " FALLBACK ",
				Candidates: []ms.CandidateSpec{
					{CLI: "claude", ProviderInstanceID: "claudeAgent", Model: "haiku", Effort: " "},
					{CLI: "opencode", Model: "openllms/review", GatewayWeakest: " ", GatewayPaid: " NEVER "},
					{CLI: "opencode", Model: "openllms/code"},
				},
			},
		},
	}
	if err := ms.ValidatePolicy(p); err == nil {
		t.Fatalf("whitespace-only GatewayWeakest should fail ValidatePolicy")
	}
	p.Roles["review"].Candidates[1].GatewayWeakest = " haiku "
	if err := ms.ValidatePolicy(p); err != nil {
		t.Fatalf("ValidatePolicy: %v", err)
	}

	// Resolve on the unnormalized policy still normalizes effort/gateway_paid
	// and lets whitespace-only candidate effort inherit role effort.
	res := resolve(t, ms.ResolveInput{
		Role:   "review",
		Policy: &p,
		Pools:  []ms.PoolState{{Pool: "claude", Headroom: 50}},
	})
	byModel := map[string]ms.Candidate{}
	for _, c := range res.Candidates {
		byModel[c.Model] = c
	}
	if got := byModel["haiku"]; got.Effort != "high" {
		t.Errorf("haiku Effort = %q, want inherited \"high\"", got.Effort)
	}
	if got := byModel["openllms/review"]; got.Effort != "high" || got.GatewayWeakest != "haiku" || got.GatewayPaid != "never" {
		t.Errorf("openllms/review = %+v, want effort=high weakest=haiku paid=never", got)
	}
	if got := byModel["openllms/code"]; got.Effort != "high" || got.GatewayWeakest != "sonnet" || got.GatewayPaid != "fallback" {
		t.Errorf("openllms/code = %+v, want effort=high weakest=sonnet paid=fallback", got)
	}

	// NormalizePolicy canonicalizes stored fields without mutating p.
	norm := ms.NormalizePolicy(p)
	rc := norm.Roles["review"]
	if rc.Weakest != "sonnet" || rc.Effort != "high" || rc.GatewayPaid != "fallback" {
		t.Errorf("normalized role = %+v", rc)
	}
	if rc.Candidates[0].Effort != "" || rc.Candidates[1].GatewayWeakest != "haiku" || rc.Candidates[1].GatewayPaid != "never" {
		t.Errorf("normalized candidates = %+v", rc.Candidates)
	}
	if p.Roles["review"].Candidates[0].Effort != " " {
		t.Errorf("NormalizePolicy mutated caller's Candidates slice")
	}
}

func TestWeakestModelListPolicy(t *testing.T) {
	p := ms.Policy{
		Roles: map[string]ms.RoleConfig{
			"review": {
				Weakest: " deepseek-v4.1-flash ,  qwen4-35b-a3b ",
				Candidates: []ms.CandidateSpec{
					{CLI: "opencode", Model: "openllms/review"},
					{CLI: "opencode", Model: "openllms/code", GatewayWeakest: "claude-haiku-5-5,qwen4-35b-a3b"},
				},
			},
		},
	}
	if err := ms.ValidatePolicy(p); err != nil {
		t.Fatalf("ValidatePolicy valid list: %v", err)
	}
	norm := ms.NormalizePolicy(p)
	rc := norm.Roles["review"]
	if rc.Weakest != "deepseek-v4.1-flash, qwen4-35b-a3b" {
		t.Fatalf("normalized role weakest = %q, want %q", rc.Weakest, "deepseek-v4.1-flash, qwen4-35b-a3b")
	}
	if rc.Candidates[1].GatewayWeakest != "claude-haiku-5-5, qwen4-35b-a3b" {
		t.Fatalf("normalized candidate weakest = %q, want %q", rc.Candidates[1].GatewayWeakest, "claude-haiku-5-5, qwen4-35b-a3b")
	}

	// Trailing comma or invalid element in a weakest list must be rejected.
	for name, bad := range map[string]string{
		"trailing_comma": "deepseek-v4.1-flash,",
		"empty_item":     "deepseek-v4.1-flash, , qwen4-35b-a3b",
		"bad_element":    "deepseek-v4.1-flash, ../bad",
	} {
		bp := ms.Policy{
			Roles: map[string]ms.RoleConfig{
				"review": {
					Weakest:    bad,
					Candidates: []ms.CandidateSpec{{CLI: "opencode", Model: "openllms/review"}},
				},
			},
		}
		if err := ms.ValidatePolicy(bp); !kernel.IsInvalid(err) {
			t.Errorf("%s (%q): ValidatePolicy = %v, want invalid", name, bad, err)
		}
	}
}
