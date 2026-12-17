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
