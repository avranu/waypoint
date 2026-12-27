package strength

import (
	"slices"
	"strings"
)

// variantWords mark an id as a variant of a model (another speed, price or
// reasoning mode) rather than the model itself.
var variantWords = []string{"thinking", "fast", "preview", "free", "lite", "latest", "beta", "exp"}

// IsVariant reports whether id names a variant of a model, such as
// "claude-opus-5-6-thinking", "claude-opus-5-6[1m]" or "vendor/x:free". A
// reasoning-effort suffix alone ("-high") doesn't make one.
func IsVariant(id string) bool {
	s := bedrockVersionRE.ReplaceAllString(strings.TrimSpace(id), "")
	if strings.ContainsAny(s, "[:@") {
		return true
	}
	base := strings.ToLower(StripProviderPrefixes(s))
	return slices.ContainsFunc(variantWords, func(w string) bool { return hasWord(base, w) })
}

// effortPreference orders the effort suffixes of one model's ids, most
// preferred first; an id with no suffix is the model itself.
var effortPreference = []string{"", "high", "medium", "xhigh", "low", "max", "minimal"}

// BetterStandIn reports whether a is a better stand-in than b for a model both
// name at the same version: the plain id before a variant, then the preferred
// effort, then the shorter id (undated before dated).
func BetterStandIn(a, b string) bool {
	if av, bv := IsVariant(a), IsVariant(b); av != bv {
		return bv
	}
	_, ae := SplitEffort(a)
	_, be := SplitEffort(b)
	if ae != be {
		return slices.Index(effortPreference, ae) < slices.Index(effortPreference, be)
	}
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	return a > b
}
