package strength

import "testing"

func TestParse(t *testing.T) {
	for _, c := range []struct {
		in, effort string
		want       string
	}{
		{"claude-sonnet-5-5", "", "sonnet 5.5"},
		{"anthropic/claude-code sonnet 5.5", "high", "sonnet 5.5 (high)"},
		{"sonnet", "", "sonnet"},
		{"claude/haiku", "", "haiku"},
		{"claude-fable-5-2", "xhigh", "fable 5.2 (xhigh)"},
		{"claude-sonnet-5", "", "sonnet 5.0"},
		{"claude-sonnet-4-20250514", "", "sonnet 4.0"},
		{"claude-opus-5-5[1m]", "", "opus 5.5"},
		{"claude-opus-5-5-high[1m]", "", "opus 5.5 (high)"},
		{"claude-3-5-sonnet-20241022", "", "sonnet 3.5"},
		{"claude-haiku-5-5", "bogus", "haiku 5.5"},
		{"cursor/grok-4.7-high", "", "grok 4.7 (high)"},
		{"cursor/grok-4.7-medium", "", "grok 4.7 (medium)"},
		{"cursor/grok-4.7-high-fast", "", "grok 4.7 (high)"},
		{"grok-3-mini", "", "grok-mini 3.0"},
		{"gemini-4-neon-high", "", "gemini-neon 4.0 (high)"},
		{"gemini-4-neon-xhigh", "", "gemini-neon 4.0 (xhigh)"},
		{"gemini-4-neon-low", "", "gemini-neon 4.0 (low)"},
		{"google/gemini-4-hydrogen-medium", "", "gemini-hydrogen 4.0 (medium)"},
		{"gemini-4-carbon-medium", "", "gemini-carbon 4.0 (medium)"},
		{"gemini-4-argon-high", "", "gemini-argon 4.0 (high)"},
		{"gemini-helium", "", "gemini-helium"},
		{"antigravity/gemini-helium-high", "", "gemini-helium (high)"},
		{"antigravity-gemini/gemini-helium-low", "", "gemini-helium (low)"},
		{"gemini-pro-orchestrator", "", "gemini-orchestrator"},
		{"gemini-pro-orchestrator-neon", "", "gemini-neon"},
		{"gemini-2.5-pro", "", "gemini-pro 2.5"},
		{"gemini-3.8-flash-medium", "", "gemini-flash 3.8 (medium)"},
		{"gpt-5-codex", "", "gpt 5.0"},
		{"openai/gpt-5.2-codex-high", "", "gpt 5.2 (high)"},
		{"gpt-5-mini", "", "gpt-mini 5.0"},
		{"gpt-5-nano", "", "gpt-mini 5.0"},
		{"gpt-4o", "", "gpt-4 4.0"},
		{"gpt-oss-120b", "", "gpt-oss"},
		{"openai/o3-mini", "", "o-mini 3.0"},
		{"openai/o3-pro", "", "o-series 3.0"},
		{"gateway/deepseek/deepseek-v4.1-flash", "", "deepseek-flash 4.1"},
		{"opencode/openllms/google/gemini-4-neon", "", "gemini-neon 4.0"},
		{"opencode/openllms/anthropic/claude-sonnet-5-5", "", "sonnet 5.5"},
		{"opencode/openllms/deepseek/deepseek-v4.1-flash", "", "deepseek-flash 4.1"},
		{"gateway/crowllm/muse-ember-1-1:free", "", "gateway/crowllm/muse-ember-1-1:free"},
		{"deepseek-4.1", "", "deepseek-4.1"},
		{"muse-spark", "", "muse-spark"},
		{"nemo3-large", "", "nemo3-large"},
		{"", "", "unknown"},
	} {
		if got := Parse(c.in, c.effort).String(); got != c.want {
			t.Errorf("Parse(%q, %q) = %q, want %q", c.in, c.effort, got, c.want)
		}
	}
}

func TestCompare(t *testing.T) {
	for _, c := range []struct {
		name             string
		rejecter, finder Model
		want             Verdict
	}{
		{"haiku can't reject sonnet", Parse("haiku", ""), Parse("claude-sonnet-5-5", ""), Weaker},
		{"low sonnet can't reject high sonnet", Parse("claude-sonnet-5-5", "low"), Parse("claude-sonnet-5-5", "high"), Weaker},
		{"sonnet 5 can't reject sonnet 5.5", Parse("claude-sonnet-5", ""), Parse("claude-sonnet-5-5", ""), Weaker},
		{"same model", Parse("claude-sonnet-5-5", "high"), Parse("claude-sonnet-5-5", "high"), AtLeast},
		{"opus over sonnet", Parse("claude-opus-5-5", "low"), Parse("claude-sonnet-5-5", "max"), AtLeast},
		{"newer sonnet over older at lower effort", Parse("claude-sonnet-5-5", "low"), Parse("claude-sonnet-5", "high"), AtLeast},
		{"family outranks version", Parse("claude-sonnet-9", ""), Parse("claude-opus-4", ""), Weaker},
		{"fable equals mythos", Parse("claude-fable-5-2", ""), Parse("claude-mythos-5", ""), AtLeast},
		{"older mythos can't reject newer fable", Parse("claude-mythos-5", ""), Parse("claude-fable-5-2", ""), Weaker},
		{"dated id keeps its version", Parse("claude-3-opus-20240229", ""), Parse("claude-opus-5-5", ""), Weaker},
		{"unknown effort counts as equal", Parse("claude-sonnet-5-5", ""), Parse("claude-sonnet-5-5", "high"), AtLeast},
		{"unknown finder effort counts as equal", Parse("claude-sonnet-5-5", "low"), Parse("claude-sonnet-5-5", ""), AtLeast},
		{"unknown version counts as equal", Parse("sonnet", "high"), Parse("claude-sonnet-5-5", "high"), AtLeast},
		{"unknown finder version counts as equal", Parse("claude-sonnet-5", "high"), Parse("sonnet", "high"), AtLeast},
		{"xhigh can't reject max", Parse("claude-opus-5-5", "xhigh"), Parse("claude-opus-5-5", "max"), Weaker},
		{"max over xhigh", Parse("claude-opus-5-5", "max"), Parse("claude-opus-5-5", "xhigh"), AtLeast},
		{"high can't reject xhigh", Parse("claude-opus-5-5", "high"), Parse("claude-opus-5-5", "xhigh"), Weaker},
		{"version before effort", Parse("claude-sonnet-5", "max"), Parse("claude-sonnet-5-5", "low"), Weaker},

		// Non-Claude models ranked against Claude tiers and each other (WP-2228).
		{"gemini-4-neon rejects haiku", Parse("gemini-4-neon-high", ""), Parse("claude-haiku-5-5", ""), AtLeast},
		{"gemini-4-neon rejects sonnet", Parse("gemini-4-neon-high", ""), Parse("claude-sonnet-5-5", ""), AtLeast},
		{"gemini-4-neon rejects grok-4.7-high", Parse("gemini-4-neon-high", ""), Parse("cursor/grok-4.7-high", ""), AtLeast},
		{"gemini-4-neon rejects deepseek-v4.1-flash", Parse("gemini-4-neon-high", ""), Parse("gateway/deepseek/deepseek-v4.1-flash", ""), AtLeast},
		{"gemini-4-neon high equals opus high (no cross-provider version comparison)", Parse("gemini-4-neon-high", ""), Parse("claude-opus-5-5-high", ""), AtLeast},
		{"gemini-4-neon low can't reject opus high", Parse("gemini-4-neon-low", ""), Parse("claude-opus-5-5-high", ""), Weaker},
		{"gemini-4-neon low can't reject gemini-4-neon high", Parse("gemini-4-neon-low", ""), Parse("gemini-4-neon-high", ""), Weaker},
		{"gemini-4-neon can't reject fable", Parse("gemini-4-neon-xhigh", ""), Parse("claude-fable-5-2", ""), Weaker},
		{"gemini-4-carbon can't reject opus", Parse("gemini-4-carbon-high", ""), Parse("claude-opus-5-5", ""), Weaker},
		{"gemini-4-carbon can't reject gemini-4-neon", Parse("gemini-4-carbon-high", ""), Parse("gemini-4-neon-low", ""), Weaker},
		{"gemini-4-carbon high rejects grok-4.7-medium", Parse("gemini-4-carbon-high", ""), Parse("cursor/grok-4.7-medium", ""), AtLeast},
		{"gemini-4-carbon low can't reject grok-4.7-high", Parse("gemini-4-carbon-low", ""), Parse("cursor/grok-4.7-high", ""), Weaker},
		{"gemini-helium high rejects haiku", Parse("antigravity/gemini-helium-high", ""), Parse("claude-haiku-5-5", ""), AtLeast},
		{"gemini-helium high rejects gemini-flash", Parse("antigravity/gemini-helium-high", ""), Parse("gemini-3.8-flash-high", ""), AtLeast},
		{"gemini-helium high rejects deepseek-v4.1-flash", Parse("antigravity/gemini-helium-high", ""), Parse("gateway/deepseek/deepseek-v4.1-flash", ""), AtLeast},
		{"gemini-helium high rejects grok-4.7-high", Parse("antigravity/gemini-helium-high", ""), Parse("cursor/grok-4.7-high", ""), AtLeast},
		{"gemini-helium high rejects sonnet high", Parse("antigravity/gemini-helium-high", ""), Parse("claude-sonnet-5-5", "high"), AtLeast},
		{"gemini-helium low can't reject grok-4.7-high", Parse("antigravity/gemini-helium-low", ""), Parse("cursor/grok-4.7-high", ""), Weaker},
		{"gemini-helium high can't reject opus", Parse("antigravity/gemini-helium-high", ""), Parse("claude-opus-5-5", ""), Weaker},
		{"gemini-helium high can't reject gemini-4-neon", Parse("antigravity/gemini-helium-high", ""), Parse("gemini-4-neon-low", ""), Weaker},
		{"gemini-helium high rejects an unranked free finder", Parse("antigravity/gemini-helium-high", ""), Parse("gateway/crowllm/muse-ember-1-1:free", ""), AtLeast},
		{"gemini-helium high can't reject a non-free unranked finder without bar", Parse("antigravity/gemini-helium-high", ""), Parse("muse-spark", ""), Weaker},
		{"gemini-3.8-flash can't reject sonnet", Parse("gemini-3.8-flash-high", ""), Parse("claude-sonnet-5-5", ""), Weaker},
		{"gemini-3.8-flash can't reject grok-4.7", Parse("gemini-3.8-flash-high", ""), Parse("cursor/grok-4.7-medium", ""), Weaker},
		{"haiku can't reject grok-4.7", Parse("haiku", ""), Parse("cursor/grok-4.7-high", ""), Weaker},
		{"sonnet low can't reject grok-4.7-high", Parse("claude-sonnet-5-5", "low"), Parse("cursor/grok-4.7-high", ""), Weaker},
		{"sonnet high rejects grok-4.7-high", Parse("claude-sonnet-5-5", "high"), Parse("cursor/grok-4.7-high", ""), AtLeast},
		{"grok-4.7-medium can't reject grok-4.7-high", Parse("cursor/grok-4.7-medium", ""), Parse("cursor/grok-4.7-high", ""), Weaker},
		{"opus rejects grok-4.7-high", Parse("claude-opus-5-5", "low"), Parse("cursor/grok-4.7-high", ""), AtLeast},
		{"gpt-5.2-codex rejects sonnet", Parse("gpt-5.2-codex", ""), Parse("claude-sonnet-5-5", ""), AtLeast},
		{"gpt-5-codex can't reject gpt-5.2-codex", Parse("gpt-5-codex", ""), Parse("gpt-5.2-codex", ""), Weaker},
		{"gpt-5-mini can't reject sonnet", Parse("gpt-5-mini", ""), Parse("claude-sonnet-5-5", ""), Weaker},
		{"gpt-oss-120b can't reject sonnet", Parse("gpt-oss-120b", ""), Parse("claude-sonnet-5-5", ""), Weaker},
		{"sonnet rejects gpt-oss-120b", Parse("claude-sonnet-5-5", ""), Parse("gpt-oss-120b", ""), AtLeast},
		{"deepseek-v4.1-flash can't reject sonnet", Parse("deepseek-v4.1-flash", ""), Parse("claude-sonnet-5-5", ""), Weaker},
		{"sonnet rejects deepseek-v4.1-flash", Parse("claude-sonnet-5-5", ""), Parse("deepseek-v4.1-flash", ""), AtLeast},

		// Unranked / unknown finder policy (WP-2564):
		// - Free unranked finders (:free / -free): Tier 2+ trusted ranked models may reject; Tier 1 cannot.
		// - Recorded non-free unranked finders (no bar): Tier 3+ flagship models may reject; Tier 1-2 cannot.
		// - Unrecorded finders ("", "audit", "unknown"): still require Tier 4 apex unilaterally.
		// - Unranked / unknown rejecters: always Weaker (never self-certified).
		{"haiku can't reject an unranked free finder", Parse("haiku", ""), Parse("gateway/crowllm/muse-ember-1-1:free", ""), Weaker},
		{"gemini-flash can't reject an unranked free finder", Parse("gemini-3.8-flash-high", ""), Parse("gateway/opencode/muse-ember-1.1-free", ""), Weaker},
		{"sonnet rejects an unranked free finder", Parse("claude-sonnet-5-5", ""), Parse("gateway/crowllm/muse-ember-1-1:free", ""), AtLeast},
		{"grok-4.7-medium rejects an unranked free finder", Parse("cursor/grok-4.7-medium", ""), Parse("gateway/opencode/muse-ember-1.1-free", ""), AtLeast},
		{"gemini-4-neon rejects an unranked free finder", Parse("gemini-4-neon-high", ""), Parse("gateway/crowllm/muse-ember-1-1:free", ""), AtLeast},
		{"opus rejects an unranked free finder", Parse("claude-opus-5-5", ""), Parse("opencode/openllms/crowllm/muse-ember-1-1:free", ""), AtLeast},
		{"gpt-5.2-codex rejects an unranked free finder", Parse("gpt-5.2-codex", ""), Parse("gateway/crowllm/muse-ember-1-1:free", ""), AtLeast},

		{"haiku can't reject a non-free unranked finder", Parse("haiku", ""), Parse("muse-spark", ""), Weaker},
		{"sonnet can't reject a non-free unranked finder without bar", Parse("claude-sonnet-5-5", "high"), Parse("muse-spark", ""), Weaker},
		{"grok-4.7-high can't reject a non-free unranked finder without bar", Parse("cursor/grok-4.7-high", ""), Parse("vendor/mystery-flagship-9", ""), Weaker},
		{"opus rejects a non-free unranked finder", Parse("claude-opus-5-5", "high"), Parse("muse-spark", ""), AtLeast},
		{"gemini-4-neon rejects a non-free unranked finder", Parse("gemini-4-neon-high", ""), Parse("muse-spark", ""), AtLeast},
		{"gpt-5.2-codex rejects a non-free unranked finder", Parse("gpt-5.2-codex", ""), Parse("opencode/openllms/vendor/new-model", ""), AtLeast},
		{"fable may reject an unranked finder", Parse("claude-fable-5-2", ""), Parse("muse-spark", ""), AtLeast},

		{"opus can't unilaterally reject an unrecorded finder", Parse("claude-opus-5-5", "max"), Parse("", ""), Weaker},
		{"gemini-4-neon can't unilaterally reject an audit placeholder finder", Parse("gemini-4-neon-xhigh", ""), Parse("audit", ""), Weaker},
		{"gemini-4-neon can't unilaterally reject a gateway/audit placeholder finder", Parse("gemini-4-neon-xhigh", ""), Parse("gateway/audit", ""), Weaker},
		{"gemini-4-neon can't unilaterally reject an openllms/audit placeholder finder", Parse("gemini-4-neon-xhigh", ""), Parse("opencode/openllms/audit", ""), Weaker},
		{"mythos may reject an unrecorded finder", Parse("claude-mythos-5", ""), Parse("", ""), AtLeast},
		{"rejecter unknown", Parse("", ""), Parse("haiku", ""), Weaker},
		{"rejecter of another unranked family", Parse("deepseek-4.1", ""), Parse("haiku", ""), Weaker},
		{"rejecter unranked free model", Parse("openrouter/meta/muse-ember-1.1:free", ""), Parse("gateway/crowllm/muse-ember-1-1:free", ""), Weaker},
		{"both unknown families", Parse("", ""), Parse("muse-spark", ""), Weaker},
	} {
		got, reason := Compare(c.rejecter, c.finder)
		if got != c.want {
			t.Errorf("%s: %v (%s), want %v", c.name, got, reason, c.want)
		}
		if reason == "" {
			t.Errorf("%s: no reason", c.name)
		}
	}
}

func TestCompareReason(t *testing.T) {
	if _, r := Compare(Parse("", ""), Parse("haiku", "")); r != "Waypoint doesn't know which model this session runs" {
		t.Errorf("reason %q", r)
	}
	if _, r := Compare(Parse("deepseek-4.1", ""), Parse("haiku", "")); r != "deepseek-4.1 isn't a model Waypoint ranks" {
		t.Errorf("reason %q", r)
	}
}

func TestProviderLineageAndEdgeNames(t *testing.T) {
	if m := Parse("gpt-5.1-codex-max", ""); m.Effort != "" || m.Family != "gpt" {
		t.Errorf("codex-max parsed as %+v", m)
	}
	if m := Parse("gpt-5.2-codex", "minimal"); m.Effort != "minimal" {
		t.Errorf("minimal effort lost: %+v", m)
	}
	if f := Parse("gpt-3.5-turbo", "").Family; f != "gpt-mini" {
		t.Errorf("gpt-3.5 family = %q", f)
	}
	if v, _ := Compare(Parse("gemini-4-neon", ""), Parse("gemini-5-hydrogen", "")); v != Weaker {
		t.Errorf("older gemini rejecting newer same-tier gemini: %s", v)
	}
	if v, _ := Compare(Parse("gpt-5.2-codex", "minimal"), Parse("claude-opus-5-5", "high")); v != Weaker {
		t.Errorf("minimal gpt rejecting opus-high: %s", v)
	}
}

func TestSplitEffort(t *testing.T) {
	for _, c := range []struct {
		in         string
		wantBase   string
		wantEffort string
	}{
		{"gemini-4-neon", "gemini-4-neon", ""},
		{"gemini-4-neon-high", "gemini-4-neon", "high"},
		{"Gemini-4-Neon-LOW", "gemini-4-neon", "low"},
		{"cursor/grok-4.7-high-fast", "cursor/grok-4.7", "high"},
		{"claude-opus-5-5-high[1m]", "claude-opus-5-5", "high"},
		{"gpt-5.1-codex-max", "gpt-5.1-codex-max", ""},
		{"gpt-5.2-codex-xhigh", "gpt-5.2-codex", "xhigh"},
	} {
		gotBase, gotEff := SplitEffort(c.in)
		if gotBase != c.wantBase || gotEff != c.wantEffort {
			t.Errorf("SplitEffort(%q) = (%q, %q), want (%q, %q)", c.in, gotBase, gotEff, c.wantBase, c.wantEffort)
		}
	}
}

func TestCompareWithBar(t *testing.T) {
	for _, c := range []struct {
		name                  string
		rejecter, finder, bar string
		want                  Verdict
	}{
		{"sonnet rejects unranked openllms model under floor bar", "claude-sonnet-5-5", "opencode/openllms/crowllm/muse-ember-1-1", "deepseek-v4.1-flash", AtLeast},
		{"gemini-4-neon rejects unranked free model under floor bar", "gemini-4-neon-high", "gateway/crowllm/muse-ember-1-1:free", "deepseek-v4.1-flash", AtLeast},
		{"haiku still cannot unilaterally reject unranked model under floor bar", "claude-haiku-5-5", "gateway/crowllm/muse-ember-1-1:free", "deepseek-v4.1-flash", Weaker},
		{"sonnet cannot reject unranked free model under flagship bar", "claude-sonnet-5-5", "gateway/crowllm/muse-ember-1-1:free", "gemini-4-neon", Weaker},
		{"gemini-4-carbon-low cannot reject unranked model under grok-high bar", "gemini-4-carbon-low", "opencode/openllms/vendor/model", "grok-4.7-high", Weaker},
		{"gemini-4-carbon-high rejects unranked model under grok-high bar", "gemini-4-carbon-high", "opencode/openllms/vendor/model", "grok-4.7-high", AtLeast},
		{"unrecorded finder ignores bar and still requires apex unilaterally", "gemini-4-neon-high", "", "deepseek-v4.1-flash", Weaker},
		{"gateway/audit placeholder ignores floor bar and still requires apex unilaterally", "claude-sonnet-5-5", "gateway/audit", "deepseek-v4.1-flash", Weaker},
		{"opencode/openllms/audit placeholder ignores floor bar", "gemini-4-neon-high", "opencode/openllms/audit", "deepseek-v4.1-flash", Weaker},
		{"opencode/openllms/review-verify virtual route ignores floor bar", "gemini-4-neon-high", "opencode/openllms/review-verify", "deepseek-v4.1-flash", Weaker},
		{"opencode/openllms/code virtual route ignores floor bar", "gemini-4-neon-high", "opencode/openllms/code", "deepseek-v4.1-flash", Weaker},
		{"opencode/openllms/free virtual route ignores floor bar", "gemini-4-neon-high", "opencode/openllms/free", "deepseek-v4.1-flash", Weaker},
	} {
		got, reason := CompareWithBar(Parse(c.rejecter, ""), Parse(c.finder, ""), Parse(c.bar, ""))
		if got != c.want {
			t.Errorf("%s: got %v (%s), want %v", c.name, got, reason, c.want)
		}
	}
}

func TestStripProviderPrefixesAndEffectiveFinderTier(t *testing.T) {
	for in, want := range map[string]string{
		"opencode/openllms/google/gemini-4-neon":                "gemini-4-neon",
		"gateway/crowllm/muse-ember-1-1:free":                   "crowllm/muse-ember-1-1:free",
		"cursor/grok-4.7-high":                                  "grok-4.7-high",
		"anthropic/claude-sonnet-5-5":                           "claude-sonnet-5-5",
		"opencode/openllms/deepseek/deepseek-v4.1-flash":        "deepseek-v4.1-flash",
		"opencode/openllms/anthropic-credits/claude-sonnet-5-5": "claude-sonnet-5-5",
	} {
		if got := StripProviderPrefixes(in); got != want {
			t.Errorf("StripProviderPrefixes(%q) = %q, want %q", in, got, want)
		}
	}
	if got := Parse("gateway/crowllm/muse-ember-1-1:free", "").EffectiveFinderTier(Parse("deepseek-v4.1-flash", "")); got != TierMid {
		t.Errorf("free model EffectiveFinderTier = %d, want %d", got, TierMid)
	}
	if got := Parse("vendor/mystery", "").EffectiveFinderTier(Model{}); got != TierFlagship {
		t.Errorf("non-free unranked EffectiveFinderTier = %d, want %d", got, TierFlagship)
	}
	if got := Parse("", "").EffectiveFinderTier(Model{}); got != TierApex {
		t.Errorf("unrecorded EffectiveFinderTier = %d, want %d", got, TierApex)
	}
	if got := Parse("gateway/crowllm/muse-ember-1-1:free", "").EffectiveFinderTier(Parse("gemini-4-neon", "")); got != TierFlagship {
		t.Errorf("free model with flagship bar EffectiveFinderTier = %d, want %d", got, TierFlagship)
	}
}

func TestVerifierBar(t *testing.T) {
	bare := func(s string) string { return StripProviderPrefixes(s) }
	multiTrusted := "grok-4.7-medium, claude-sonnet-5-5, gemini-helium"
	revMultiTrusted := "gemini-helium, claude-sonnet-5-5, grok-4.7-medium"
	for _, c := range []struct {
		name               string
		finder, effort     string
		bar                string
		trusted, floor, fl string
		want               string
	}{
		{"grok high keeps grok high", "cursor/grok-4.7-high", "", "", "grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", "grok-4.7-high"},
		{"gemini-4-neon keeps gemini-4-neon", "opencode/openllms/google/gemini-4-neon", "", "", "grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", "gemini-4-neon"},
		{"free unranked uses trusted", "gateway/opencode/muse-ember-1.1-free", "", "", "grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", "grok-4.7-medium"},
		{"non-free unranked uses flagship", "vendor/qwen3-coder-480b", "", "", "grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", "gemini-4-neon"},
		{"unranked with floor bar uses trusted", "opencode/openllms/crowllm/muse", "", "deepseek-v4.1-flash", "grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", "grok-4.7-medium"},
		{"unranked with flagship bar uses flagship", "opencode/openllms/crowllm/muse", "", "gemini-4-neon", "grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", "gemini-4-neon"},
		{"haiku high uses trusted", "claude-haiku-4-5-high", "", "", "grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", "grok-4.7-medium"},
		{"haiku default uses floor", "claude-haiku-4-5", "", "", "grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", "deepseek-v4.1-flash"},
		{"unrecorded uses flagship", "", "", "", "grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", "gemini-4-neon"},
		// WP-3014: separate observed effort must not be dropped from routing.weakest.
		{"sonnet 5.6 with observed high preserves high", "claude-sonnet-5-6", "high", "", "grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", "claude-sonnet-5-6-high"},
		{"sonnet 5.5 medium upgraded by observed high", "claude-sonnet-5-5-medium", "high", "", "grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", "claude-sonnet-5-5-high"},
		{"gemini-4-neon with observed high preserves high", "gemini-4-neon", "high", "", "grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", "gemini-4-neon-high"},
		{"sonnet low stays at trusted not tier-1 floor", "claude-sonnet-5-5", "low", "", "grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", "grok-4.7-medium"},
		{"bare sonnet high escalates to flagship", "claude/sonnet", "high", "", "grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", "gemini-4-neon"},
		{"bare opus high keeps flagship high", "claude/opus", "high", "", "grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", "gemini-4-neon-high"},
		// Multi-model trustedBar handling (WP-3053): entries parsed individually,
		// order-independent, no effort-suffix leakage or family-precedence inflation.
		{"multi trusted grok high keeps grok high", "cursor/grok-4.7-high", "", "", multiTrusted, "deepseek-v4.1-flash", "gemini-4-neon", "grok-4.7-high"},
		{"multi trusted reversed grok high keeps grok high", "cursor/grok-4.7-high", "", "", revMultiTrusted, "deepseek-v4.1-flash", "gemini-4-neon", "grok-4.7-high"},
		{"multi trusted sonnet 5.6 keeps sonnet 5.6", "claude-sonnet-5-6", "", "", multiTrusted, "deepseek-v4.1-flash", "gemini-4-neon", "claude-sonnet-5-6"},
		{"multi trusted sonnet 5.5 uses multi trusted", "claude-sonnet-5-5", "", "", multiTrusted, "deepseek-v4.1-flash", "gemini-4-neon", multiTrusted},
		{"multi trusted sonnet 5.5 low stays at trusted not floor", "claude-sonnet-5-5", "low", "", multiTrusted, "deepseek-v4.1-flash", "gemini-4-neon", multiTrusted},
		{"multi trusted gemini-helium uses multi trusted", "gemini-helium", "", "", multiTrusted, "deepseek-v4.1-flash", "gemini-4-neon", multiTrusted},
		{"multi trusted grok medium uses multi trusted", "cursor/grok-4.7-medium", "", "", multiTrusted, "deepseek-v4.1-flash", "gemini-4-neon", multiTrusted},
		{"multi trusted haiku default uses floor", "claude-haiku-4-5", "", "", multiTrusted, "deepseek-v4.1-flash", "gemini-4-neon", "deepseek-v4.1-flash"},
		{"multi trusted haiku high uses multi trusted", "claude-haiku-4-5-high", "", "", multiTrusted, "deepseek-v4.1-flash", "gemini-4-neon", multiTrusted},
		{"multi trusted free unranked uses multi trusted", "gateway/opencode/muse-ember-1.1-free", "", "", multiTrusted, "deepseek-v4.1-flash", "gemini-4-neon", multiTrusted},
		{"multi trusted unranked with floor bar uses multi trusted", "opencode/openllms/crowllm/muse", "", "deepseek-v4.1-flash", multiTrusted, "deepseek-v4.1-flash", "gemini-4-neon", multiTrusted},
		{"multi trusted unranked with flagship bar uses flagship", "opencode/openllms/crowllm/muse", "", "gemini-4-neon", multiTrusted, "deepseek-v4.1-flash", "gemini-4-neon", "gemini-4-neon"},
		{"multi trusted opus+grok does not inflate to opus for neon finder", "gemini-4-neon", "", "", "claude-opus-5-5, grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", "gemini-4-neon"},
		{"multi trusted opus+grok does not drop sonnet low to tier1 floor", "claude-sonnet-5-5", "low", "", "claude-opus-5-5, grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", "claude-opus-5-5, grok-4.7-medium"},
		// Single-model Tier-2 low-effort guard (7385.7), suffixed/empty segments (7385.5),
		// and empty/unranked trusted bar edges (7385.6).
		{"single trusted sonnet 5.5 low stays at trusted not floor", "claude-sonnet-5-5", "low", "", "grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", "grok-4.7-medium"},
		{"suffixed entries all high in multi trusted satisfy grok high", "cursor/grok-4.7-high", "", "", "grok-4.7-high, gemini-helium-high", "deepseek-v4.1-flash", "gemini-4-neon", "grok-4.7-high, gemini-helium-high"},
		{"effort-less sibling in multi trusted narrows grok high to grok high", "cursor/grok-4.7-high", "", "", "grok-4.7-high, gemini-helium", "deepseek-v4.1-flash", "gemini-4-neon", "grok-4.7-high"},
		// Audit #7663.4: older same-lineage high-effort Tier-2 finder must not
		// drop high effort against a medium/effort-less trustedBar.
		{"older same-lineage grok 4.6 high keeps grok 4.6 high against multi trusted", "grok-4.6", "high", "", multiTrusted, "deepseek-v4.1-flash", "gemini-4-neon", "grok-4.6-high"},
		{"older same-lineage grok 4.6 high keeps grok 4.6 high against single grok 4.7 medium", "grok-4.6", "high", "", "grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", "grok-4.6-high"},
		{"older same-lineage grok 4.6 high bar keeps grok 4.6 high against multi trusted", "opencode/muse-spark", "", "grok-4.6-high", multiTrusted, "deepseek-v4.1-flash", "gemini-4-neon", "grok-4.6-high"},
		{"older same-lineage sonnet 5.5 high keeps sonnet 5.5 high against sonnet 5.6 medium", "claude-sonnet-5-5", "high", "", "claude-sonnet-5-6-medium", "deepseek-v4.1-flash", "gemini-4-neon", "claude-sonnet-5-5-high"},
		{"older same-lineage grok 4.6 medium against grok 4.7 low returns grok 4.6", "grok-4.6", "medium", "", "grok-4.7-low", "deepseek-v4.1-flash", "gemini-4-neon", "grok-4.6"},
		{"older same-lineage grok 4.6 low upgraded by observed medium returns grok 4.6 medium", "grok-4.6-low", "medium", "", "grok-4.7-low", "deepseek-v4.1-flash", "gemini-4-neon", "grok-4.6-medium"},
		{"malformed empty comma segment fails closed consistently with ParseWeakest", "claude-sonnet-5-5", "", "", "grok-4.7-medium,, gemini-helium", "deepseek-v4.1-flash", "gemini-4-neon", "claude-sonnet-5-5"},
		{"empty trusted bar falls back to finder bare model", "claude-sonnet-5-5", "", "", "", "deepseek-v4.1-flash", "gemini-4-neon", "claude-sonnet-5-5"},
		{"unranked entry in trusted bar fails closed to finder bare model", "claude-sonnet-5-5", "", "", "grok-4.7-medium, qwen4-35b-a3b", "deepseek-v4.1-flash", "gemini-4-neon", "claude-sonnet-5-5"},
		// Combined WP-3053 + WP-3014: multi-model trustedBar with observed high effort.
		{"multi trusted sonnet 5.6 with observed high preserves high", "claude-sonnet-5-6", "high", "", multiTrusted, "deepseek-v4.1-flash", "gemini-4-neon", "claude-sonnet-5-6-high"},
		{"multi trusted sonnet 5.5 with observed high preserves high", "claude-sonnet-5-5", "high", "", multiTrusted, "deepseek-v4.1-flash", "gemini-4-neon", "claude-sonnet-5-5-high"},
		{"multi trusted gemini-4-neon with observed high preserves high", "gemini-4-neon", "high", "", multiTrusted, "deepseek-v4.1-flash", "gemini-4-neon", "gemini-4-neon-high"},
		{"multi trusted bare sonnet high escalates to flagship", "claude/sonnet", "high", "", multiTrusted, "deepseek-v4.1-flash", "gemini-4-neon", "gemini-4-neon"},
		{"multi trusted bare opus high keeps flagship high", "claude/opus", "high", "", multiTrusted, "deepseek-v4.1-flash", "gemini-4-neon", "gemini-4-neon-high"},
	} {
		bareOrEmpty := func(s string) string {
			b := bare(s)
			if b == "sonnet" || b == "opus" {
				return ""
			}
			return b
		}
		got := VerifierBar(Parse(c.finder, c.effort), Parse(c.bar, ""), c.trusted, c.floor, c.fl, bareOrEmpty)
		if got != c.want {
			t.Errorf("%s: VerifierBar = %q, want %q", c.name, got, c.want)
		}
	}
}

// WP-3014: when the gateway cannot serve the effort-suffixed candidate
// (bareModel rejects it), an effort-bearing model must not silently route to
// the effort-less bare name; VerifierBar falls through to the flagship bar.
func TestVerifierBarFallsThroughToFlagshipBarWhenEffortSuffixRejected(t *testing.T) {
	stub := func(s string) string {
		if s == "claude-sonnet-5-6-high" {
			return "" // the gateway has no such id, only the effort-less one
		}
		return StripProviderPrefixes(s)
	}
	if got := VerifierBar(Parse("claude-sonnet-5-6", "high"), Model{},
		"grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", stub); got != "gemini-4-neon" {
		t.Errorf("finder path: VerifierBar = %q, want gemini-4-neon (effort-less bare name must not be returned)", got)
	}
	if got := VerifierBar(Parse("opencode/muse-spark", ""), Parse("claude-sonnet-5-6", "high"),
		"grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", stub); got != "gemini-4-neon" {
		t.Errorf("bar path: VerifierBar = %q, want gemini-4-neon (effort-less bar must not be returned)", got)
	}
}

// Audit #7663.6: valid provider-tagged model IDs containing '@' or ':' with
// observed high/xhigh/max effort must fail closed to flagshipBar instead of
// silently returning the effort-less bare ID.
func TestVerifierBarColonAndAtModelIDsPreserveEffort(t *testing.T) {
	bare := func(s string) string { return StripProviderPrefixes(s) }
	for _, id := range []string{"claude-sonnet-5-6@20260101", "claude-sonnet-5-6:thinking"} {
		if got := VerifierBar(Parse(id, "high"), Model{},
			"grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", bare); got != "gemini-4-neon" {
			t.Errorf("finder path (%s, high): VerifierBar = %q, want gemini-4-neon", id, got)
		}
		if got := VerifierBar(Parse("opencode/muse-spark", ""), Parse(id, "high"),
			"grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", bare); got != "gemini-4-neon" {
			t.Errorf("bar path (%s, high): VerifierBar = %q, want gemini-4-neon", id, got)
		}
		// Medium effort does not exceed bare's default effort, so bare ID stays valid.
		if got := VerifierBar(Parse(id, "medium"), Model{},
			"grok-4.7-medium, claude-sonnet-5-5, gemini-helium", "deepseek-v4.1-flash", "gemini-4-neon", bare); got != id {
			t.Errorf("finder path (%s, medium): VerifierBar = %q, want %q", id, got, id)
		}
	}
	// Explicit colon effort suffix already at or below observed effort:
	if got := VerifierBar(Parse("claude-sonnet-5-6:high", "high"), Model{},
		"grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", bare); got != "claude-sonnet-5-6:high" {
		t.Errorf("colon high suffix: VerifierBar = %q, want claude-sonnet-5-6:high", got)
	}
	if got := VerifierBar(Parse("claude-sonnet-5-6:medium", "high"), Model{},
		"grok-4.7-medium", "deepseek-v4.1-flash", "gemini-4-neon", bare); got != "claude-sonnet-5-6-high" {
		t.Errorf("colon medium upgraded by high: VerifierBar = %q, want claude-sonnet-5-6-high", got)
	}
}

// Property test (Audit #7663.4 / #7663.6): for any ranked Tier-2+ finder,
// every entry in the routing.weakest bar returned by VerifierBar must require
// a tier and effective effort (defaulting effort-less entries to "medium")
// such that a cross-lineage peer at that tier and effort satisfies
// Compare(peer, finder) == AtLeast.
func TestVerifierBarNeverAdmitsUnderBarCrossLineagePeer(t *testing.T) {
	bare := func(s string) string { return StripProviderPrefixes(s) }
	trustedBars := []string{
		"grok-4.7-medium, claude-sonnet-5-5, gemini-helium",
		"grok-4.7-medium",
		"grok-4.7-low",
		"grok-4.7-high, gemini-helium",
		"claude-sonnet-5-6-medium",
	}
	finders := []Model{
		Parse("grok-4.6", "high"),
		Parse("grok-4.6", "xhigh"),
		Parse("grok-4.6", "medium"),
		Parse("grok-4.7", "high"),
		Parse("claude-sonnet-5-5", "high"),
		Parse("claude-sonnet-5-6", "high"),
		Parse("claude-sonnet-5-6@20260101", "high"),
		Parse("claude-sonnet-5-6:thinking", "high"),
		Parse("gemini-helium", "high"),
		Parse("gemini-4-neon", "high"),
		Parse("claude-opus-5-5", "high"),
	}
	peerFor := func(tier int, effort string) Model {
		switch tier {
		case TierMid:
			return Model{Name: "peer-mid", Family: "gpt-4", Effort: effort}
		case TierFlagship:
			return Model{Name: "peer-flagship", Family: "gpt", Effort: effort}
		case TierApex:
			return Model{Name: "peer-apex", Family: "fable", Effort: effort}
		default:
			return Model{Name: "peer-fast", Family: "haiku", Effort: effort}
		}
	}
	for _, tb := range trustedBars {
		for _, f := range finders {
			got := VerifierBar(f, Model{}, tb, "deepseek-v4.1-flash", "gemini-4-neon", bare)
			entries := parseBarModels(got)
			if len(entries) == 0 {
				t.Fatalf("VerifierBar(%v, trusted=%q) returned unparseable %q", f, tb, got)
			}
			for _, e := range entries {
				eff := e.Effort
				if eff == "" {
					eff = "medium"
				}
				peer := peerFor(e.Tier(), eff)
				if v, reason := Compare(peer, f); v == Weaker {
					t.Errorf("VerifierBar(%v, trusted=%q) = %q: entry %v admits cross-lineage %v which fails Compare: %s", f, tb, got, e, peer, reason)
				}
			}
		}
	}
}

// SameLineage mirrors the lineage map Compare uses for version comparisons:
// same family, same provider group (gemini/openai/claude-apex), with
// grok and grok-mini kept apart — and unknown families never share one.
func TestSameLineage(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"sonnet", "sonnet", true},
		{"gemini-carbon", "gemini-pro", true},
		{"gemini-neon", "gemini-hydrogen", true},
		{"gpt", "o-series", true},
		{"gpt-4", "gpt-mini", true},
		{"fable", "mythos", true},
		{"sonnet", "opus", false},
		{"grok", "grok-mini", false},
		{"grok-mini", "grok-mini", true},
		{"deepseek-flash", "sonnet", false},
		{"", "sonnet", false},
		{"sonnet", "", false},
	} {
		if got := SameLineage(c.a, c.b); got != c.want {
			t.Errorf("SameLineage(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestParseBarModels(t *testing.T) {
	// Per-entry parsing prevents effort suffixes from leaking across commas in
	// either direction (7428.3) and delegates list validation to
	// opencode.ParseWeakest (7428.5).
	got := parseBarModels("grok-4.7-medium, claude-sonnet-5-5, gemini-helium")
	if len(got) != 3 {
		t.Fatalf("parseBarModels len = %d, want 3 (%+v)", len(got), got)
	}
	if got[0].Family != "grok" || got[0].Major != 4 || got[0].Minor != 7 || got[0].Effort != "medium" {
		t.Errorf("entry 0 = %+v, want grok 4.7 (medium)", got[0])
	}
	if got[1].Family != "sonnet" || got[1].Major != 5 || got[1].Minor != 5 || got[1].Effort != "" {
		t.Errorf("entry 1 = %+v, want sonnet 5.5 with empty effort", got[1])
	}
	if got[2].Family != "gemini-helium" || got[2].Effort != "" {
		t.Errorf("entry 2 = %+v, want gemini-helium with empty effort", got[2])
	}

	rev := parseBarModels("claude-sonnet-5-5, grok-4.7-medium")
	if len(rev) != 2 || rev[0].Family != "sonnet" || rev[0].Effort != "" || rev[1].Family != "grok" || rev[1].Effort != "medium" {
		t.Fatalf("reversed parseBarModels = %+v, want [sonnet('') grok('medium')]", rev)
	}

	for _, bad := range []string{"", "   ", "grok-4.7-medium,, gemini-helium", "grok-4.7-medium,", ",grok-4.7-medium", "grok-4.7-medium, ../bad"} {
		if m := parseBarModels(bad); m != nil {
			t.Errorf("parseBarModels(%q) = %+v, want nil", bad, m)
		}
	}
}

// TestFinderDominatesExactEquivalence exhaustively checks that FinderDominates(a, b)
// is equivalent to (∀ r: Compare(r, a) == AtLeast => Compare(r, b) == AtLeast)
// across all combinations of tiers, lineages, versions, efforts, and unranked models.
func TestFinderDominatesExactEquivalence(t *testing.T) {
	bases := []string{
		// Tier 1 (fast)
		"haiku", "claude-haiku-4-5", "claude-haiku-5-5",
		"gemini-flash", "gemini-3-flash",
		// Tier 2 (mid)
		"sonnet", "claude-sonnet-4-5", "claude-sonnet-5-5",
		"grok", "grok-4.7",
		// Tier 3 (flagship)
		"opus", "claude-opus-4-7", "claude-opus-5-5",
		"gemini-neon", "gemini-4-neon",
		"o3", "gpt-5.2-codex",
		// Tier 4 (apex)
		"fable", "claude-fable-5-0", "claude-fable-5-2",
		"mythos", "claude-mythos-5-0",
		// Unranked (all 3 EffectiveFinderTier classes)
		"", "unknown", "gateway/audit", "opencode/openllms/free",
		"acme-model:free", "muse-spark", "deepseek-4.1",
	}
	efforts := []string{"", "minimal", "low", "max"}

	var universe []Model
	for _, b := range bases {
		parsedBase := Parse(b, "")
		if !parsedBase.Known() {
			universe = append(universe, parsedBase)
			continue
		}
		for _, e := range efforts {
			universe = append(universe, Parse(b, e))
		}
	}

	// Build a superset of rejecters that includes an older (v1.0) and newer (v99.0)
	// witness for every known family in universe so version bounds on the oldest
	// and newest models in universe are genuinely tested.
	rejecters := append([]Model(nil), universe...)
	seenFam := map[string]bool{}
	for _, m := range universe {
		if !m.Known() || seenFam[m.Family] {
			continue
		}
		seenFam[m.Family] = true
		for _, maj := range []int{1, 99} {
			for _, e := range efforts {
				rejecters = append(rejecters, Model{Name: m.Family, Family: m.Family, Major: maj, Effort: e})
			}
		}
	}

	// Verify FinderDominates(a, b) against semantic implication across all rejecters.
	for _, a := range universe {
		for _, b := range universe {
			got := FinderDominates(a, b)
			sem := true
			var witness Model
			for _, r := range rejecters {
				va, _ := Compare(r, a)
				if va != AtLeast {
					continue
				}
				vb, _ := Compare(r, b)
				if vb == Weaker {
					sem = false
					witness = r
					break
				}
			}
			if got != sem {
				t.Fatalf("FinderDominates(%+v, %+v) = %v, want %v (witness rejecter=%+v)", a, b, got, sem, witness)
			}
		}
	}

	// Verify AddFinderBar + CheckFinderBars produces the exact same verdicts
	// as checking every historical finder individually.
	sequences := [][]Model{
		{Parse("claude-haiku-5-5", ""), Parse("muse-spark", ""), Parse("claude-haiku-5-5", "")},
		{Parse("claude-haiku-5-5", ""), Parse("acme-model:free", ""), Parse("claude-haiku-5-5", "")},
		{Parse("claude-opus-5-5", ""), Parse("claude-opus-5-5", "max"), Parse("claude-haiku-5-5", "")},
		{Parse("opus", ""), Parse("claude-opus-5-5", ""), Parse("claude-haiku-5-5", "")},
		{Parse("claude-opus-5-5", "low"), Parse("claude-opus-4-7", "max"), Parse("gpt-5.2-codex", ""), Parse("gemini-4-neon", "medium")},
		{Parse("opus", "max"), Parse("claude-opus-5-0", "max"), Parse("claude-opus-5-5", "low")},
		{Parse("claude-opus-5-5", "max"), Parse("gpt-5.2-codex", ""), Parse("", ""), Parse("claude-haiku-5-5", "")},
		{Parse("gateway/audit", ""), Parse("claude-fable-5-2", "high"), Parse("claude-opus-5-5", "max")},
	}
	for si, seq := range sequences {
		var bars []Bar
		for _, f := range seq {
			bars = AddFinderBar(bars, f)
		}
		for _, r := range rejecters {
			got, _ := CheckFinderBars(r, bars)
			want := AtLeast
			for _, f := range seq {
				if v, _ := Compare(r, f); v == Weaker {
					want = Weaker
					break
				}
			}
			if got != want {
				t.Fatalf("seq[%d] bars=%+v rejecter=%+v: CheckFinderBars=%v, want %v", si, bars, r, got, want)
			}
		}
	}
}

func TestIsVariantDetectsFastAfterEffort(t *testing.T) {
	for _, tc := range []struct {
		id   string
		want bool
	}{
		{"grok-4.8-high-fast", true},
		{"cursor/grok-4.8-high-fast", true},
		{"claude-opus-5-6-medium-fast", true},
		{"claude-opus-5-6-thinking", true},
		{"claude-opus-5-6[1m]", true},
		{"grok-4.8-high", false},
		{"cursor/grok-4.8-medium", false},
		{"claude-opus-5-6-high", false},
		{"gpt-5.1-codex-max", false},
		{"us.anthropic.claude-opus-5-7-v1:0", false},
	} {
		if got := IsVariant(tc.id); got != tc.want {
			t.Errorf("IsVariant(%q) = %v, want %v", tc.id, got, tc.want)
		}
	}
}

func TestStripBedrockClaudeAndNormalizeClaudeDots(t *testing.T) {
	for in, want := range map[string]string{
		"us.anthropic.claude-opus-5-7":                   "claude-opus-5-7",
		"eu.anthropic.claude-opus-5.7-v1:0":              "claude-opus-5-7",
		"apac.anthropic.claude-sonnet-5-6-20261222-v1:0": "claude-sonnet-5-6-20261222",
		"anthropic.claude-opus-5.5-v1:0":                 "claude-opus-5-5",
		"qwen3.claude-opus-5-7-distilled":                "qwen3.claude-opus-5-7-distilled",
		"anthropic/claude-opus-5.5:free":                 "anthropic/claude-opus-5-5:free",
		"gpt-5.4":                                        "gpt-5.4",
	} {
		if got := NormalizeClaudeDots(StripBedrockClaude(in)); got != want {
			t.Errorf("NormalizeClaudeDots(StripBedrockClaude(%q)) = %q, want %q", in, got, want)
		}
	}
	if got := StripProviderPrefixes("bedrock/us.anthropic.claude-opus-5-6"); got != "us.anthropic.claude-opus-5-6" {
		t.Errorf("StripProviderPrefixes(bedrock/...) = %q, want us.anthropic.claude-opus-5-6", got)
	}
}

// RankedFamilyModels returns one parsed candidate per ranked family, tiers
// 1..4 all covered (WP-6118.1).
func TestRankedFamilyModels(t *testing.T) {
	models := RankedFamilyModels()
	total := 0
	for _, tier := range tiers {
		total += len(tier)
	}
	if len(models) != total {
		t.Fatalf("RankedFamilyModels() = %d models, want one per ranked family (%d)", len(models), total)
	}
	seenTier := map[int]bool{}
	for _, m := range models {
		if !m.Known() {
			t.Errorf("representative %q parses unknown (Family=%q)", m.Name, m.Family)
			continue
		}
		// Versions are stripped (WP-6124.1): a versioned representative
		// ("gpt-5", "o3") would compare weaker than a newer same-lineage
		// finder and poison satisfiability; tier alone must decide.
		if m.Major != 0 || m.Minor != 0 {
			t.Errorf("representative %q carries version %d.%d, want 0.0", m.Name, m.Major, m.Minor)
		}
		seenTier[m.Tier()] = true
	}
	for tier := TierFast; tier <= TierApex; tier++ {
		if !seenTier[tier] {
			t.Errorf("no ranked representative at tier %d in %v", tier, models)
		}
	}
}
