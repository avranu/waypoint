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

	// OpenLLMsFree is the free model through OpenLLMs: what stands in for a
	// direct Zen model.
	OpenLLMsFree = "openllms/free"
)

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
