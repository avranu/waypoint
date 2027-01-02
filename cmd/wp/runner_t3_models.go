package main

import (
	"cmp"
	"encoding/json"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/core/strength"
)

// detectT3ModelsFn and detectT3ModelRatesFn are swapped in tests so runner
// unit tests never depend on the local host's ~/.t3 directory.
var (
	detectT3ModelsFn     = detectT3Models
	detectT3ModelRatesFn = detectT3ModelRates
)

func t3UserdataDir() string {
	if base := strings.TrimSpace(os.Getenv("T3CODE_HOME")); base != "" {
		return filepath.Join(base, "userdata")
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".t3", "userdata")
}

// detectT3Models reads T3 Code's live model-manifest.json (synced by T3 Code
// itself) and returns the concrete models offered per provider so Waypoint's
// autopilot model picker and alias resolver adapt the same day a new model or
// version lands (WP-2677).
func detectT3Models() []core.RunnerT3Model {
	dir := t3UserdataDir()
	if dir == "" {
		return nil
	}
	return parseT3ModelManifestFile(filepath.Join(dir, "model-manifest.json"))
}

func parseT3ModelManifestFile(path string) []core.RunnerT3Model {
	raw, err := os.ReadFile(path) // #nosec G304 -- fixed filename inside T3CODE_HOME/userdata
	if err != nil || len(raw) == 0 {
		return nil
	}
	return parseT3ModelManifest(raw)
}

func parseT3ModelManifest(raw []byte) []core.RunnerT3Model {
	type manifestEntry struct {
		ID    string `json:"id"`
		Slug  string `json:"slug"`
		Label string `json:"label"`
		Name  string `json:"name"`
	}
	type manifestBody struct {
		CurrentModels map[string][]json.RawMessage `json:"currentModels"`
		Models        map[string][]json.RawMessage `json:"models"`
		Defaults      map[string]json.RawMessage   `json:"defaults"`
	}
	var wrap struct {
		Manifest *manifestBody `json:"manifest"`
		manifestBody
	}
	if err := json.Unmarshal(raw, &wrap); err != nil {
		return nil
	}
	body := &wrap.manifestBody
	if wrap.Manifest != nil {
		body = wrap.Manifest
	}
	byProv := body.CurrentModels
	if len(byProv) == 0 {
		byProv = body.Models
	}
	if len(byProv) == 0 {
		return nil
	}
	// Extract optional default model per provider from defaults.chat or
	// defaults.<provider>.
	defaultModel := map[string]string{}
	for k, v := range body.Defaults {
		var s string
		if json.Unmarshal(v, &s) == nil && strings.TrimSpace(s) != "" {
			defaultModel[strings.ToLower(k)] = strings.TrimSpace(s)
			continue
		}
		var nested map[string]string
		if json.Unmarshal(v, &nested) == nil {
			for nk, nv := range nested {
				if strings.TrimSpace(nv) != "" {
					defaultModel[strings.ToLower(nk)] = strings.TrimSpace(nv)
				}
			}
		}
	}
	var out []core.RunnerT3Model
	seen := map[string]bool{}
	for prov, items := range byProv {
		prov = strings.TrimSpace(prov)
		if prov == "" {
			continue
		}
		defForProv := defaultModel[strings.ToLower(prov)]
		for _, item := range items {
			var id, label string
			var s string
			if json.Unmarshal(item, &s) == nil && strings.TrimSpace(s) != "" {
				id = strings.TrimSpace(s)
			} else {
				var ent manifestEntry
				if json.Unmarshal(item, &ent) != nil {
					continue
				}
				id = strings.TrimSpace(cmpStr(ent.ID, ent.Slug))
				label = strings.TrimSpace(cmpStr(ent.Label, ent.Name))
			}
			if id == "" {
				continue
			}
			key := strings.ToLower(prov + "/" + id)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, core.RunnerT3Model{
				Provider: prov,
				ID:       id,
				Label:    label,
				Default:  defForProv != "" && strings.EqualFold(defForProv, id),
			})
		}
	}
	slices.SortFunc(out, func(a, b core.RunnerT3Model) int {
		if a.Provider != b.Provider {
			return strings.Compare(a.Provider, b.Provider)
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// detectT3ModelRates reads LiteLLM-style model pricing rates from T3 Code's
// usage-model-rates.json (when present) and converts per-token USD rates to
// Waypoint's USD-per-million-token ModelPrice rows (WP-2677).
func detectT3ModelRates() []core.ModelPrice {
	dir := t3UserdataDir()
	if dir == "" {
		return nil
	}
	return parseLiteLLMRatesFile(filepath.Join(dir, "usage-model-rates.json"))
}

func parseLiteLLMRatesFile(path string) []core.ModelPrice {
	raw, err := os.ReadFile(path) // #nosec G304 -- fixed filename inside T3CODE_HOME/userdata
	if err != nil || len(raw) == 0 {
		return nil
	}
	return parseLiteLLMRates(raw)
}

func parseLiteLLMRates(raw []byte) []core.ModelPrice {
	type rateEntry struct {
		InputPerToken        float64 `json:"input_cost_per_token"`
		OutputPerToken       float64 `json:"output_cost_per_token"`
		CacheWritePerToken   float64 `json:"cache_creation_input_token_cost"`
		CacheWrite1hPerToken float64 `json:"cache_creation_input_token_cost_above_1hr"`
		CacheReadPerToken    float64 `json:"cache_read_input_token_cost"`
		InputPerMillion      float64 `json:"input"`
		OutputPerMillion     float64 `json:"output"`
		CacheWrite5mPerMil   float64 `json:"cache_write_5m"`
		CacheWrite1hPerMil   float64 `json:"cache_write_1h"`
		CacheReadPerMil      float64 `json:"cache_read"`
	}
	// Accept either a top-level map or { "models": { ... } } / { "rates": { ... } }.
	var flat map[string]json.RawMessage
	if err := json.Unmarshal(raw, &flat); err != nil {
		return nil
	}
	entries := flat
	for _, wrapKey := range []string{"rates", "models", "data"} {
		if innerRaw, ok := flat[wrapKey]; ok {
			var inner map[string]json.RawMessage
			if json.Unmarshal(innerRaw, &inner) == nil && len(inner) > 0 {
				entries = inner
				break
			}
		}
	}
	var out []core.ModelPrice
	seen := map[string]bool{}
	// Several providers' entries reduce to one model id: first-party entries
	// (non-Bedrock before regional Bedrock, then fewest "/" prefixes) win, the
	// same one on every read.
	bedrockRank := func(s string) int {
		low := strings.ToLower(s)
		if strings.Contains(low, "anthropic.claude-") || strings.HasPrefix(low, "bedrock/") {
			return 1
		}
		return 0
	}
	ids := slices.SortedFunc(maps.Keys(entries), func(a, b string) int {
		return cmp.Or(
			cmp.Compare(bedrockRank(a), bedrockRank(b)),
			cmp.Compare(strings.Count(a, "/"), strings.Count(b, "/")),
			strings.Compare(a, b),
		)
	})
	for _, model := range ids {
		val := entries[model]
		var e rateEntry
		if json.Unmarshal(val, &e) != nil {
			continue
		}
		// Only import rates for families/models Waypoint tracks (Claude, Gemini,
		// GPT, Grok, DeepSeek, etc.) with positive token prices.
		bare := strings.TrimSpace(model)
		if i := strings.LastIndex(bare, "/"); i >= 0 {
			bare = strings.TrimSpace(bare[i+1:])
		}
		bare = strength.NormalizeClaudeDots(strength.StripBedrockClaude(bare))
		if bare == "" || strings.ContainsAny(bare, " \t\n*") || len(bare) > 100 {
			continue
		}
		if !strength.Parse(bare, "").Known() {
			continue
		}
		inMil := e.InputPerMillion
		outMil := e.OutputPerMillion
		cw5Mil := e.CacheWrite5mPerMil
		cw1Mil := e.CacheWrite1hPerMil
		crMil := e.CacheReadPerMil
		if inMil <= 0 && e.InputPerToken > 0 {
			inMil = roundRate(e.InputPerToken * 1e6)
		}
		if outMil <= 0 && e.OutputPerToken > 0 {
			outMil = roundRate(e.OutputPerToken * 1e6)
		}
		if cw5Mil <= 0 && e.CacheWritePerToken > 0 {
			cw5Mil = roundRate(e.CacheWritePerToken * 1e6)
		}
		if cw1Mil <= 0 && e.CacheWrite1hPerToken > 0 {
			cw1Mil = roundRate(e.CacheWrite1hPerToken * 1e6)
		}
		if cw1Mil <= 0 && cw5Mil > 0 && inMil > 0 && strings.HasPrefix(strings.ToLower(bare), "claude-") {
			cw1Mil = roundRate(inMil * 2)
		}
		if crMil <= 0 && e.CacheReadPerToken > 0 {
			crMil = roundRate(e.CacheReadPerToken * 1e6)
		}
		if inMil <= 0 && outMil <= 0 {
			continue
		}
		low := strings.ToLower(bare)
		if seen[low] {
			continue
		}
		seen[low] = true
		out = append(out, core.ModelPrice{
			Model:        bare,
			Input:        inMil,
			Output:       outMil,
			CacheWrite5m: cw5Mil,
			CacheWrite1h: cw1Mil,
			CacheRead:    crMil,
		})
	}
	slices.SortFunc(out, func(a, b core.ModelPrice) int {
		return strings.Compare(a.Model, b.Model)
	})
	return out
}

func roundRate(v float64) float64 {
	return math.Round(v*10000) / 10000
}

// resolveT3ModelForProvider turns a bare family alias (such as "opus",
// "sonnet-high", "opus[1m]" or "gemini-neon") into the highest-version concrete
// model slug offered by provider in the runner's live T3 manifest (WP-2677).
// Any other slug, versioned or not (grok-code-fast-1), passes through.
func resolveT3ModelForProvider(provider, model string) string {
	return resolveT3ModelFromList(detectT3ModelsFn(), provider, model)
}

var t3FamilyAliases = []string{"opus", "sonnet", "haiku", "fable", "mythos", "grok",
	"gemini-neon", "gemini-hydrogen", "gemini-helium", "gemini-carbon", "gemini-argon", "gemini-orchestrator", "gemini-pro", "gemini-flash"}

func resolveT3ModelFromList(models []core.RunnerT3Model, provider, model string) string {
	m := strings.TrimSpace(model)
	name, window, _ := strings.Cut(m, "[")
	if window != "" {
		window = "[" + window
	}
	name, effort := strength.SplitEffort(name)
	if !slices.Contains(t3FamilyAliases, name) {
		return m
	}
	family := strength.Parse(name, "").Family
	var best core.RunnerT3Model
	bestVer := -1
	// Among one version's slugs: the requested effort, then the model itself
	// over a variant, then the manifest's default.
	better := func(a, b core.RunnerT3Model) bool {
		_, ae := strength.SplitEffort(a.ID)
		_, be := strength.SplitEffort(b.ID)
		if effort != "" && (ae == effort) != (be == effort) {
			return ae == effort
		}
		if av, bv := strength.IsVariant(a.ID), strength.IsVariant(b.ID); av != bv {
			return bv
		}
		if a.Default != b.Default {
			return a.Default
		}
		return strength.BetterStandIn(a.ID, b.ID)
	}
	for _, cand := range models {
		if !strings.EqualFold(cand.Provider, provider) {
			continue
		}
		cp := strength.Parse(cand.ID, "")
		if !cp.Known() || cp.Family != family {
			continue
		}
		ver := cp.Major*100 + cp.Minor
		if ver > bestVer || (ver == bestVer && better(cand, best)) {
			best, bestVer = cand, ver
		}
	}
	if bestVer < 0 {
		return m
	}
	if _, got := strength.SplitEffort(best.ID); effort != "" && got != effort {
		// No slug carries the effort asked for: keep the alias rather than
		// drop it.
		return m
	}
	return best.ID + window
}

// discoveredClaudeHaiku5Models returns all known Claude Haiku 5.x+ concrete
// model IDs (always including claude-haiku-5-5 plus any discovered from T3's
// live manifest) so headless Claude jobs cap Haiku subagents below the 100k
// 5x cliff automatically when Haiku 5.6+ launches (WP-2677).
func discoveredClaudeHaiku5Models() []string {
	out := []string{"claude-haiku-5-5"}
	for _, m := range detectT3ModelsFn() {
		p := strength.Parse(m.ID, "")
		if p.Family == "haiku" && p.Major >= 5 && !slices.Contains(out, m.ID) {
			out = append(out, m.ID)
		}
	}
	return out
}
