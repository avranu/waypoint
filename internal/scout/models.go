package scout

import (
	"fmt"
	"strings"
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

var modelAliases = map[string]ModelSpec{
	"haiku":    {CLI: "claude", Model: "haiku"},
	"deepseek": {CLI: "opencode", Model: "opencode/deepseek-v4.1-flash-free"},
	"hydrogen": {CLI: "antigravity", Model: "gemini-4-hydrogen"},
	"flash":    {CLI: "antigravity", Model: "gemini-4-hydrogen"},
}

var knownCLIs = map[string]string{
	"claude":      "claude",
	"opencode":    "opencode",
	"antigravity": "antigravity",
	"agy":         "antigravity",
	"codex":       "codex",
}

// ParseModelSpec parses a "[cli/]model" string or alias and enforces the
// cheap-model guardrail.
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
			return ModelSpec{}, fmt.Errorf("unknown scout CLI %q in model spec %q (supported: claude, opencode, antigravity, codex)", prefix, trimmed)
		}
		if cli == "opencode" && !strings.Contains(rest, "/") {
			// OpenCode model IDs include their provider prefix (e.g. "opencode/deepseek-v4.1-flash-free").
			if a, ok := modelAliases[strings.ToLower(rest)]; ok && a.CLI == "opencode" {
				spec.CLI = a.CLI
				spec.Model = a.Model
			} else {
				spec.CLI = "opencode"
				spec.Model = trimmed
			}
		} else {
			spec.CLI = cli
			spec.Model = rest
		}
	} else {
		switch {
		case strings.HasPrefix(low, "claude-"):
			spec.CLI = "claude"
			spec.Model = trimmed
		case strings.HasPrefix(low, "gemini-"):
			spec.CLI = "antigravity"
			spec.Model = trimmed
		case strings.HasPrefix(low, "gpt-") || strings.HasPrefix(low, "o3") || strings.HasPrefix(low, "o4"):
			spec.CLI = "codex"
			spec.Model = trimmed
		default:
			return ModelSpec{}, fmt.Errorf("unknown model %q; use [cli/]model (e.g. claude/haiku) or an alias (haiku, deepseek, hydrogen, flash)", trimmed)
		}
	}

	if err := CheckCheapModel(spec); err != nil {
		return ModelSpec{}, err
	}
	return spec, nil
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
	"fable",
	"sonnet",
	"neon",
	"pro-orchestrator",
	"mythos",
}

// CheckCheapModel rejects expensive/premium models so `wp scout` stays
// restricted to low-cost leaf scout models.
func CheckCheapModel(spec ModelSpec) error {
	low := strings.ToLower(spec.Model)
	for _, marker := range expensiveModelMarkers {
		if strings.Contains(low, marker) {
			return fmt.Errorf("model %q is rejected (%q is a premium model): wp scout only runs cheap scout models (e.g. haiku, deepseek, hydrogen/flash)", spec.Raw, marker)
		}
	}
	if strings.Contains(low, "gpt-5") && (strings.Contains(low, "pro") || (!strings.Contains(low, "mini") && !strings.Contains(low, "nano"))) {
		return fmt.Errorf("model %q is rejected (premium gpt-5 tier): wp scout only runs cheap scout models (e.g. haiku, deepseek, hydrogen/flash, codex/gpt-5-mini)", spec.Raw)
	}
	return nil
}
