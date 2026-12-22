package main

import (
	"encoding/json"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestParseT3ModelManifestAndFloatingResolve(t *testing.T) {
	raw := []byte(`{
		"manifest": {
			"currentModels": {
				"claudeAgent": [
					{"id": "claude-opus-5-6", "label": "Claude Opus 5.6"},
					{"id": "claude-sonnet-5-6", "label": "Claude Sonnet 5.6"},
					{"id": "claude-haiku-5-6", "label": "Claude Haiku 5.6"}
				],
				"antigravity": [
					{"id": "claude-opus-5-5", "label": "Claude Opus 5.5"},
					{"id": "gemini-4-neon", "label": "Gemini Neon"},
					{"id": "gemini-helium", "label": "Gemini Helium"}
				]
			},
			"defaults": {
				"claudeAgent": {"chat": "claude-opus-5-6"}
			}
		}
	}`)
	models := parseT3ModelManifest(raw)
	if len(models) != 6 {
		t.Fatalf("parsed %d models, want 6: %+v", len(models), models)
	}
	if got := resolveT3ModelFromList(models, "claudeAgent", "opus"); got != "claude-opus-5-6" {
		t.Errorf("claudeAgent/opus = %q, want claude-opus-5-6", got)
	}
	if got := resolveT3ModelFromList(models, "claudeAgent", "sonnet"); got != "claude-sonnet-5-6" {
		t.Errorf("claudeAgent/sonnet = %q, want claude-sonnet-5-6", got)
	}
	if got := resolveT3ModelFromList(models, "antigravity", "opus"); got != "claude-opus-5-5" {
		t.Errorf("antigravity/opus = %q, want claude-opus-5-5", got)
	}
	if got := resolveT3ModelFromList(models, "claudeAgent", "claude-opus-5-5"); got != "claude-opus-5-5" {
		t.Errorf("explicit version pin changed to %q", got)
	}
}

func TestParseLiteLLMRates(t *testing.T) {
	raw := []byte(`{
		"anthropic/claude-opus-5-7": {
			"input_cost_per_token": 0.000004,
			"output_cost_per_token": 0.00002,
			"cache_creation_input_token_cost": 0.000005,
			"cache_read_input_token_cost": 0.0000002
		},
		"unknown-free-model": {
			"input_cost_per_token": 0,
			"output_cost_per_token": 0
		}
	}`)
	rates := parseLiteLLMRates(raw)
	if len(rates) != 1 {
		t.Fatalf("parsed %d rates, want 1: %+v", len(rates), rates)
	}
	r := rates[0]
	if r.Model != "claude-opus-5-7" || r.Input != 4 || r.Output != 20 || r.CacheWrite5m != 5 || r.CacheWrite1h != 8 || r.CacheRead != 0.2 {
		t.Fatalf("rate = %+v, want claude-opus-5-7 4/20/5/8/0.2", r)
	}
}

func TestClaudePrimaryServedModelAndHaikuCap(t *testing.T) {
	ev := &claudeEvent{}
	if err := json.Unmarshal([]byte(`{
		"type": "result",
		"total_cost_usd": 0.85,
		"modelUsage": {
			"claude-haiku-5-5": {"inputTokens": 50000, "outputTokens": 5000, "costUSD": 0.05},
			"claude-opus-5-6[1m]": {"inputTokens": 100000, "outputTokens": 20000, "costUSD": 0.80}
		}
	}`), ev); err != nil {
		t.Fatal(err)
	}
	if got := claudePrimaryServedModel(ev, "opus"); got != "claude-opus-5-6" {
		t.Fatalf("claudePrimaryServedModel(opus) = %q, want claude-opus-5-6", got)
	}
	if got := claudePrimaryServedModel(ev, "haiku"); got != "claude-haiku-5-5" {
		t.Fatalf("claudePrimaryServedModel(haiku) = %q, want claude-haiku-5-5", got)
	}
	mu := claudeModelUsageMap(ev)
	if mu["claude-opus-5-6"]["cost_usd"] != 0.80 {
		t.Fatalf("claudeModelUsageMap = %+v", mu)
	}

	// Discovered Haiku 5.6 is automatically capped at 100k in claudeRunnerSettings.
	old := detectT3ModelsFn
	detectT3ModelsFn = func() []core.RunnerT3Model {
		return []core.RunnerT3Model{{Provider: "claudeAgent", ID: "claude-haiku-5-6"}}
	}
	t.Cleanup(func() { detectT3ModelsFn = old })
	settings := claudeRunnerSettings(agentJob{CLI: "claude", Model: "opus"})
	if !strings.Contains(settings, `"claude-haiku-5-6"`) || !strings.Contains(settings, `"claude-haiku-5-5"`) {
		t.Fatalf("claudeRunnerSettings missing haiku 5.6 cap: %s", settings)
	}
}

func TestGuardUnusualModelDoesNotTripOnClaude56Or57(t *testing.T) {
	if guardUnusualModel("claude-opus-5-6", []string{"claude-opus-5-5"}, nil) {
		t.Fatal("claude-opus-5-6 falsely tripped guardUnusualModel against claude-opus-5-5")
	}
	if guardUnusualModel("claude-opus-5-7", []string{"claude-opus-5-5"}, nil) {
		t.Fatal("claude-opus-5-7 falsely tripped guardUnusualModel against claude-opus-5-5")
	}
	if !guardUnusualModel("claude-opus-5-6", []string{"claude-sonnet-5-5"}, nil) {
		t.Fatal("claude-opus-5-6 should still trip guardUnusualModel against claude-sonnet-5-5")
	}
	if got := longContextMultiplier("claude-haiku-5-6", 120_000); got != 5 {
		t.Fatalf("longContextMultiplier(claude-haiku-5-6, 120k) = %v, want 5", got)
	}
	if got := longContextMultiplier("claude-haiku-4-5", 120_000); got != 1 {
		t.Fatalf("longContextMultiplier(claude-haiku-4-5, 120k) = %v, want 1", got)
	}
}

func TestParseAgyModelRowExtractsIDAndLabel(t *testing.T) {
	id, label, ok := parseAgyModelRow("  gemini-helium    Gemini Helium  ")
	if !ok || id != "gemini-helium" || label != "Gemini Helium" {
		t.Fatalf("parseAgyModelRow = (%q, %q, %v), want (gemini-helium, Gemini Helium, true)", id, label, ok)
	}
}
