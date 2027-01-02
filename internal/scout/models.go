package scout

import (
	"fmt"
	"strings"

	"git.jmann.me/claude/waypoint/internal/opencode"
)

// DefaultConcurrencyCaps bounds parallel worker executions per CLI provider.
var DefaultConcurrencyCaps = map[string]int{
	"claude":      6,
	"opencode":    3,
	"antigravity": 4,
	"codex":       4,
}

// ProviderConcurrency returns the concurrency cap for cli, honoring a positive
// override when supplied.
func ProviderConcurrency(cli string, override int) int {
	if override > 0 {
		return override
	}
	if n, ok := DefaultConcurrencyCaps[cli]; ok && n > 0 {
		return n
	}
	return 4
}

const (
	// DirectOpenCodeZenPrefix identifies OpenCode's built-in Zen provider.
	// Direct Zen calls are rejected in wp scout because they hit Zen's free
	// usage limit and share the house egress IP; route through OpenLLMs instead.
	DirectOpenCodeZenPrefix = "opencode/"

	// OpenLLMsProviderPrefix identifies models routed through the OpenLLMs
	// gateway provider configured for OpenCode via OPENCODE_CONFIG_CONTENT.
	OpenLLMsProviderPrefix = "openllms/"

	// OpenCodeGoProviderPrefix identifies models served by the flat-rate
	// OpenCode Go subscription provider (not OpenCode Zen).
	OpenCodeGoProviderPrefix = "opencode-go/"

	// DefaultOpenLLMsDeepSeekModel is what the `deepseek` scout alias runs:
	// OpenLLMs' free route, not one upstream model id that can go stale.
	DefaultOpenLLMsDeepSeekModel = opencode.OpenLLMsFree
)

var modelAliases = map[string]ModelSpec{
	"haiku":    {CLI: "claude", Model: "haiku"},
	"deepseek": {CLI: "opencode", Model: DefaultOpenLLMsDeepSeekModel},
	"hydrogen": {CLI: "antigravity", Model: "gemini-4-hydrogen"},
	"flash":    {CLI: "antigravity", Model: "gemini-4-hydrogen"},
}

var knownCLIs = map[string]string{
	"claude":      "claude",
	"opencode":    "opencode",
	"opencode-go": "opencode-go",
	"openllms":    "openllms",
	"antigravity": "antigravity",
	"agy":         "antigravity",
	"codex":       "codex",
}

// IsDirectOpenCodeZen reports whether spec invokes OpenCode's built-in Zen
// provider directly ("opencode/*", or a bare model name) instead of routing
// through OpenLLMs.
func IsDirectOpenCodeZen(spec ModelSpec) bool {
	return strings.EqualFold(strings.TrimSpace(spec.CLI), "opencode") && opencode.DirectZen(spec.Model)
}

// OpenLLMsModelID returns the upstream OpenLLMs model ID when spec routes
// through OpenCode's OpenLLMs provider ("openllms/<model>").
func OpenLLMsModelID(spec ModelSpec) (string, bool) {
	if !strings.EqualFold(strings.TrimSpace(spec.CLI), "opencode") {
		return "", false
	}
	trimmed := strings.TrimSpace(spec.Model)
	if len(trimmed) <= len(OpenLLMsProviderPrefix) || !strings.EqualFold(trimmed[:len(OpenLLMsProviderPrefix)], OpenLLMsProviderPrefix) {
		return "", false
	}
	id := strings.TrimSpace(trimmed[len(OpenLLMsProviderPrefix):])
	if id == "" {
		return "", false
	}
	return id, true
}

// OpenCodeGoModelID returns the upstream model ID when spec routes through
// OpenCode's OpenCode Go subscription provider ("opencode-go/<model>").
func OpenCodeGoModelID(spec ModelSpec) (string, bool) {
	if !strings.EqualFold(strings.TrimSpace(spec.CLI), "opencode") {
		return "", false
	}
	trimmed := strings.TrimSpace(spec.Model)
	if len(trimmed) <= len(OpenCodeGoProviderPrefix) || !strings.EqualFold(trimmed[:len(OpenCodeGoProviderPrefix)], OpenCodeGoProviderPrefix) {
		return "", false
	}
	id := strings.TrimSpace(trimmed[len(OpenCodeGoProviderPrefix):])
	if id == "" {
		return "", false
	}
	return id, true
}

func directOpenCodeZenError(raw string) error {
	return fmt.Errorf("model %q is rejected: direct OpenCode Zen (%q) models are not allowed because calling Zen directly hits free usage limits and shares the house IP; route through OpenLLMs instead (e.g. deepseek, openllms/free, or openllms/<model>)", raw, DirectOpenCodeZenPrefix+"*")
}

// ParseModelSpec parses a "[cli/]model" string or alias and enforces the
// cheap-model guardrail and direct OpenCode Zen ban.
func ParseModelSpec(raw string) (ModelSpec, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ModelSpec{}, fmt.Errorf("empty model spec")
	}
	low := strings.ToLower(trimmed)
	if a, ok := modelAliases[low]; ok {
		a.Raw = trimmed
		if err := CheckCheapModel(a); err != nil {
			return ModelSpec{}, err
		}
		return a, nil
	}

	var spec ModelSpec
	spec.Raw = trimmed
	if i := strings.IndexByte(trimmed, '/'); i > 0 {
		prefix := strings.ToLower(trimmed[:i])
		rest := strings.TrimSpace(trimmed[i+1:])
		if rest == "" {
			return ModelSpec{}, fmt.Errorf("model spec %q is missing a model name after %q", trimmed, prefix+"/")
		}
		cli, ok := knownCLIs[prefix]
		if !ok {
			return ModelSpec{}, fmt.Errorf("unknown scout CLI %q in model spec %q (supported: claude, opencode, openllms, antigravity, codex)", prefix, trimmed)
		}
		switch cli {
		case "openllms":
			if a, ok := modelAliases[strings.ToLower(rest)]; ok && a.CLI == "opencode" {
				spec.CLI = a.CLI
				spec.Model = a.Model
			} else {
				spec.CLI = "opencode"
				spec.Model = OpenLLMsProviderPrefix + rest
			}
		case "opencode-go":
			spec.CLI = "opencode"
			spec.Model = OpenCodeGoProviderPrefix + rest
		case "opencode":
			if !strings.Contains(rest, "/") {
				if a, ok := modelAliases[strings.ToLower(rest)]; ok && a.CLI == "opencode" {
					spec.CLI = a.CLI
					spec.Model = a.Model
				} else {
					return ModelSpec{}, directOpenCodeZenError(trimmed)
				}
			} else if strings.HasPrefix(strings.ToLower(rest), DirectOpenCodeZenPrefix) {
				return ModelSpec{}, directOpenCodeZenError(trimmed)
			} else if len(rest) >= len(OpenLLMsProviderPrefix) && strings.EqualFold(rest[:len(OpenLLMsProviderPrefix)], OpenLLMsProviderPrefix) {
				restID := strings.TrimSpace(rest[len(OpenLLMsProviderPrefix):])
				if restID == "" {
					return ModelSpec{}, fmt.Errorf("model spec %q is missing a model name after %q", trimmed, OpenLLMsProviderPrefix)
				}
				if a, ok := modelAliases[strings.ToLower(restID)]; ok && a.CLI == "opencode" {
					spec.CLI = a.CLI
					spec.Model = a.Model
				} else {
					spec.CLI = "opencode"
					spec.Model = OpenLLMsProviderPrefix + restID
				}
			} else if len(rest) >= len(OpenCodeGoProviderPrefix) && strings.EqualFold(rest[:len(OpenCodeGoProviderPrefix)], OpenCodeGoProviderPrefix) {
				restID := strings.TrimSpace(rest[len(OpenCodeGoProviderPrefix):])
				if restID == "" {
					return ModelSpec{}, fmt.Errorf("model spec %q is missing a model name after %q", trimmed, OpenCodeGoProviderPrefix)
				}
				spec.CLI = "opencode"
				spec.Model = OpenCodeGoProviderPrefix + restID
			} else {
				// opencode/<provider>/<model> names a provider other than
				// OpenLLMs or OpenCode Go; refuse arbitrary unconfigured providers.
				return ModelSpec{}, fmt.Errorf("model %q is rejected: wp scout reaches OpenCode only through OpenLLMs or OpenCode Go; use openllms/<model> or opencode-go/<model>", trimmed)
			}
		default:
			if a, ok := modelAliases[strings.ToLower(rest)]; ok && a.CLI == cli {
				spec.CLI = a.CLI
				spec.Model = a.Model
			} else {
				spec.CLI = cli
				spec.Model = rest
			}
		}
	} else {
		switch {
		case strings.HasPrefix(low, "claude-"):
			spec.CLI = "claude"
			spec.Model = trimmed
		case strings.HasPrefix(low, "gemini-"):
			spec.CLI = "antigravity"
			spec.Model = trimmed
		case strings.HasPrefix(low, "gpt-") || strings.HasPrefix(low, "o1") || strings.HasPrefix(low, "o3") || strings.HasPrefix(low, "o4"):
			spec.CLI = "codex"
			spec.Model = trimmed
		default:
			return ModelSpec{}, fmt.Errorf("unknown model %q; use [cli/]model (e.g. claude/haiku, openllms/free) or an alias (haiku, deepseek, hydrogen, flash)", trimmed)
		}
	}

	if err := CheckCheapModel(spec); err != nil {
		return ModelSpec{}, err
	}
	return spec, nil
}

// ModelFamily maps a ModelSpec to its underlying model family so Stage 3
// verification prefers a genuinely different family over a second model from
// the same family.
func ModelFamily(m ModelSpec) string {
	low := strings.ToLower(strings.TrimPrefix(strings.ToLower(m.Model), OpenCodeGoProviderPrefix))
	cli := strings.ToLower(m.CLI)
	switch {
	case cli == "claude" || strings.Contains(low, "claude") || strings.Contains(low, "haiku") || strings.Contains(low, "sonnet") || strings.Contains(low, "opus"):
		return "claude"
	case strings.Contains(low, "deepseek"):
		return "deepseek"
	case cli == "antigravity" || strings.Contains(low, "gemini") || strings.Contains(low, "hydrogen") || strings.Contains(low, "argon"):
		return "gemini"
	case cli == "codex" || strings.Contains(low, "gpt-") || hasModelToken(low, "o1") || hasModelToken(low, "o3") || hasModelToken(low, "o4"):
		return "openai"
	case strings.HasPrefix(low, OpenLLMsProviderPrefix):
		return "openllms"
	default:
		if cli != "" {
			return cli
		}
		return low
	}
}

// ModelFamilyFromCanonical returns the ModelFamily for a "<cli>/<model>"
// canonical identifier.
func ModelFamilyFromCanonical(canonical string) string {
	if i := strings.IndexByte(canonical, '/'); i > 0 {
		return ModelFamily(ModelSpec{CLI: canonical[:i], Model: canonical[i+1:]})
	}
	return ModelFamily(ModelSpec{Model: canonical})
}

// ParseModelSpecs parses a list of model specs, deduplicating by canonical form
// while preserving order.
func ParseModelSpecs(list []string) ([]ModelSpec, error) {
	if len(list) == 0 {
		return nil, fmt.Errorf("at least one model is required")
	}
	seen := map[string]bool{}
	out := make([]ModelSpec, 0, len(list))
	for _, raw := range list {
		s, err := ParseModelSpec(raw)
		if err != nil {
			return nil, err
		}
		key := s.Canonical()
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, s)
	}
	return out, nil
}

var expensiveModelMarkers = []string{
	"opus",
	"sonnet",
	"fable",
	"mythos",
	"neon",
	"orchestrator",
}

var cheapModelMarkers = []string{
	"haiku",
	"flash",
	"hydrogen",
	"argon",
	"mini",
	"nano",
	"lite",
	"free",
	"deepseek",
	"mimo",
	"nemotron",
	"flint",
	"hy4",
	"iceman",
	"big-pickle",
	"muse-ember",
}

func modelTokens(low string) []string {
	return strings.FieldsFunc(low, func(r rune) bool {
		return r == '/' || r == '-' || r == '_' || r == '.' || r == ':' || r == ' '
	})
}

func hasModelToken(low, tok string) bool {
	for _, t := range modelTokens(low) {
		if t == tok {
			return true
		}
	}
	return false
}

// CheckCheapModel rejects direct OpenCode Zen, expensive/premium, and unlisted
// models so `wp scout` stays restricted to known low-cost leaf scout models.
func CheckCheapModel(spec ModelSpec) error {
	if IsDirectOpenCodeZen(spec) {
		raw := spec.Raw
		if raw == "" {
			raw = spec.Canonical()
		}
		return directOpenCodeZenError(raw)
	}
	low := strings.ToLower(spec.Model)
	for _, marker := range expensiveModelMarkers {
		if strings.Contains(low, marker) {
			return fmt.Errorf("model %q is rejected (%q is a premium model): wp scout only runs cheap scout models (e.g. haiku, deepseek, hydrogen/flash)", spec.Raw, marker)
		}
	}
	if hasModelToken(low, "pro") {
		return fmt.Errorf("model %q is rejected (\"pro\" is a premium tier): wp scout only runs cheap scout models (e.g. haiku, deepseek, hydrogen/flash)", spec.Raw)
	}
	for _, oTier := range []string{"o1", "o3", "o4"} {
		if hasModelToken(low, oTier) && !strings.Contains(low, "-mini") {
			return fmt.Errorf("model %q is rejected (%q is a premium reasoning tier without -mini): wp scout only runs cheap scout models (e.g. haiku, deepseek, hydrogen/flash, codex/o4-mini)", spec.Raw, oTier)
		}
	}
	if strings.Contains(low, "gpt-5") && (!strings.Contains(low, "mini") && !strings.Contains(low, "nano")) {
		return fmt.Errorf("model %q is rejected (premium gpt-5 tier): wp scout only runs cheap scout models (e.g. haiku, deepseek, hydrogen/flash, codex/gpt-5-mini)", spec.Raw)
	}
	for _, allowed := range cheapModelMarkers {
		if strings.ContainsRune(allowed, '-') {
			if strings.Contains(low, allowed) {
				return nil
			}
		} else if hasModelToken(low, allowed) {
			return nil
		}
	}
	return fmt.Errorf("model %q is rejected (not in cheap scout model allowlist): wp scout only runs known cheap scout models (e.g. haiku, deepseek, hydrogen/flash, codex/gpt-5-mini)", spec.Raw)
}
