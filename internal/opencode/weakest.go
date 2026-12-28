package opencode

import "strings"

// MaxWeakestModels matches OpenLLMs's llm.MaxWeakest cap on routing.weakest
// entries.
const MaxWeakestModels = 32

// IsValidWeakestModel reports whether name is a single concrete OpenLLMs
// routing.weakest model name (ASCII alphanumeric start, up to 100 safe
// identifier chars, no commas or glob/shell characters).
func IsValidWeakestModel(name string) bool {
	if len(name) == 0 || len(name) > 100 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if i == 0 {
			if !isAlphaNum {
				return false
			}
			continue
		}
		if isAlphaNum {
			continue
		}
		switch c {
		case '.', '_', ':', '/', '@', '+', ' ', '-':
		default:
			return false
		}
	}
	return true
}

// ParseWeakest parses a single model name or comma-separated list of model
// names into validated, trimmed entries. An empty or whitespace-only input
// returns (nil, true). Empty elements (e.g. "a, " or ",a"), invalid model
// names, or lists exceeding MaxWeakestModels return (nil, false).
func ParseWeakest(raw string) ([]string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, true
	}
	parts := strings.Split(trimmed, ",")
	if len(parts) > MaxWeakestModels {
		return nil, false
	}
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		name := strings.TrimSpace(p)
		if !IsValidWeakestModel(name) {
			return nil, false
		}
		out = append(out, name)
	}
	return out, true
}

// IsValidWeakestSpec reports whether raw is a non-empty valid weakest model
// name or comma-separated list of model names.
func IsValidWeakestSpec(raw string) bool {
	models, ok := ParseWeakest(raw)
	return ok && len(models) > 0
}

// NormalizeWeakest returns the canonical ", "-joined form of a valid weakest
// model list, or strings.TrimSpace(raw) if raw is empty or invalid.
func NormalizeWeakest(raw string) string {
	models, ok := ParseWeakest(raw)
	if !ok || len(models) == 0 {
		return strings.TrimSpace(raw)
	}
	return strings.Join(models, ", ")
}

// WeakestJSONValue encodes raw for OpenLLMs's routing.weakest JSON field:
// nil when empty, a JSON string for a single model (preserving wire
// compatibility), or a []string JSON array when multiple models are listed
// (matching OpenLLMs's llm.Weakest.UnmarshalJSON).
func WeakestJSONValue(raw string) any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if !strings.Contains(trimmed, ",") {
		return trimmed
	}
	parts := strings.Split(trimmed, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if name := strings.TrimSpace(p); name != "" {
			out = append(out, name)
		}
	}
	switch len(out) {
	case 0:
		return nil
	case 1:
		return out[0]
	default:
		return out
	}
}
