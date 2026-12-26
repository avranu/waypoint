package opencode

import "testing"

func TestDirectZen(t *testing.T) {
	for model, want := range map[string]bool{
		"opencode/beam-free":                  true,
		" OpenCode/deepseek-v4.1-flash-free ": true,
		"beam-free":                           true,
		"deepseek-v4.1-flash-free":            true,
		"":                                    false,
		"openllms/free":                       false,
		"openllms/opencode/beam-free":         false,
		"openrouter/deepseek/deepseek-v4.1":   false,
		"anthropic/claude-haiku-5-5":          false,
	} {
		if got := DirectZen(model); got != want {
			t.Errorf("DirectZen(%q) = %v, want %v", model, got, want)
		}
	}
}

func TestIsOpenLLMs(t *testing.T) {
	for model, want := range map[string]bool{
		OpenLLMsFree:                        true,
		OpenLLMsCode:                        true,
		OpenLLMsReview:                      true,
		OpenLLMsVerify:                      true,
		" OpenLLMs/muse-ember-1.1 ":         true,
		"openllms/":                         false,
		"openllms/   ":                      false,
		"":                                  false,
		"opencode/deepseek-v4.1-flash-free": false,
		"anthropic/claude-haiku-5-5":        false,
		"free":                              false,
	} {
		if got := IsOpenLLMs(model); got != want {
			t.Errorf("IsOpenLLMs(%q) = %v, want %v", model, got, want)
		}
	}
}

func TestIsOpenLLMsVirtualRoute(t *testing.T) {
	for model, want := range map[string]bool{
		OpenLLMsFree:                             true,
		OpenLLMsCode:                             true,
		OpenLLMsReview:                           true,
		OpenLLMsVerify:                           true,
		" OpenLLMs/Review-Verify ":               true,
		"openllms/kilo-vpn/meta/muse-ember-1.1":  false,
		"openllms/orcarouter/deepseek/v4.1:free": false,
		"":                                       false,
	} {
		if got := IsOpenLLMsVirtualRoute(model); got != want {
			t.Errorf("IsOpenLLMsVirtualRoute(%q) = %v, want %v", model, got, want)
		}
	}
}

func TestIsGo(t *testing.T) {
	for model, want := range map[string]bool{
		"opencode-go/muse-ember-1.1":      true,
		" OpenCode-Go/deepseek-v4.1 ":     true,
		"opencode-go/":                    false,
		"opencode-go/   ":                 false,
		"opencode-go / muse-ember-1.1":    false,
		"opencode-go/ muse-ember-1.1":     false,
		"":                                false,
		"opencode/beam-free":              false,
		"openllms/free":                   false,
		"openllms/opencode-go/muse-ember": false,
		"openrouter/deepseek/deepseek-v4": false,
	} {
		if got := IsGo(model); got != want {
			t.Errorf("IsGo(%q) = %v, want %v", model, got, want)
		}
	}
}
