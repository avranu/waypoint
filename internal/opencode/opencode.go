// Package opencode says which of the opencode CLI's models Waypoint refuses.
// The runner, wp scout and the server each read a model's name in their own
// form; they share one definition here so none lets through what another
// refuses (WP-2473).
package opencode

import "strings"

const (
	// ZenProvider is opencode's built-in provider, OpenCode Zen. Calling it
	// directly spends its free usage limit and shares the house IP.
	ZenProvider = "opencode"

	// GoProvider is opencode's paid subscription provider, OpenCode Go.
	// Waypoint disables it alongside ZenProvider on runner jobs unless a job's
	// Model explicitly targets "opencode-go/<model>" (WP-2883).
	GoProvider = "opencode-go"

	// OpenLLMsPrefix prefixes an OpenLLMs-routed model or virtual route passed
	// to `opencode run --model`.
	OpenLLMsPrefix = "openllms/"

	// OpenLLMsFree is the free model through OpenLLMs: what stands in for a
	// direct Zen model.
	OpenLLMsFree = "openllms/free"

	// OpenLLMsCode is OpenLLMs's coding purpose route: used with a capability
	// bar (routing.weakest) so OpenLLMs dynamically picks the best available
	// coding model meeting the bar (WP-2538).
	OpenLLMsCode = "openllms/code"

	// OpenLLMsReview is OpenLLMs's code-review purpose route (WP-2538).
	OpenLLMsReview = "openllms/review"

	// OpenLLMsVerify is OpenLLMs's review-verification route (WP-2538).
	OpenLLMsVerify = "openllms/review-verify"
)

// IsOpenLLMs reports whether model targets the OpenLLMs provider
// ("openllms/<route-or-model>").
func IsOpenLLMs(model string) bool {
	model = strings.TrimSpace(model)
	return len(model) > len(OpenLLMsPrefix) && strings.EqualFold(model[:len(OpenLLMsPrefix)], OpenLLMsPrefix) && strings.TrimSpace(model[len(OpenLLMsPrefix):]) != ""
}

// IsOpenLLMsVirtualRoute reports whether model names one of Waypoint's virtual
// OpenLLMs purpose/alias routes (rather than a concrete upstream served model).
func IsOpenLLMsVirtualRoute(model string) bool {
	m := strings.TrimSpace(model)
	return strings.EqualFold(m, OpenLLMsCode) ||
		strings.EqualFold(m, OpenLLMsReview) ||
		strings.EqualFold(m, OpenLLMsVerify) ||
		strings.EqualFold(m, OpenLLMsFree)
}

// DirectZen reports whether model, as `opencode run --model` takes it, is
// OpenCode Zen's: "opencode/<model>", or a bare name with no provider, which
// is how people write Zen's own models. "" is the CLI's default model, not a
// name: the runner turns the Zen provider off for every run, so the default
// can't be Zen's either.
func DirectZen(model string) bool {
	model = strings.TrimSpace(model)
	if model == "" {
		return false
	}
	provider, _, named := strings.Cut(model, "/")
	return !named || strings.EqualFold(strings.TrimSpace(provider), ZenProvider)
}

// IsGo reports whether model explicitly targets opencode's paid subscription
// provider ("opencode-go/<model>").
func IsGo(model string) bool {
	model = strings.TrimSpace(model)
	provider, rest, named := strings.Cut(model, "/")
	return named && strings.EqualFold(strings.TrimSpace(provider), GoProvider) && strings.TrimSpace(rest) != ""
}
