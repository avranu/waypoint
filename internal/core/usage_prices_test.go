package core

import "testing"

func TestPriceIDMatches(t *testing.T) {
	for _, c := range []struct {
		id, prefix string
		want       bool
	}{
		{"claude-fable-5-20260101", "claude-fable-5-2", false},
		{"claude-fable-5-20260101", "claude-fable-5", true},
		{"claude-fable-5-2", "claude-fable-5-2", true},
		{"claude-fable-5-2-20260101", "claude-fable-5-2", true},
		{"claude-fable-5-2@x", "claude-fable-5-2", true},
		{"gpt-oss-120b-high", "gpt-oss-120b", true},
		{"claude-opus-4-5", "", false},
	} {
		if got := PriceIDMatches(c.id, c.prefix); got != c.want {
			t.Errorf("PriceIDMatches(%q, %q) = %v, want %v", c.id, c.prefix, got, c.want)
		}
	}
}
