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
		{"claude-opus-5-5-free", "claude-opus-5-5", false},
		{"deepseek-v4.1-flash-free-high", "deepseek-v4.1-flash", false},
		{"deepseek-v4.1-flash-free-high", "deepseek-v4.1-flash-free", true},
	} {
		if got := PriceIDMatches(c.id, c.prefix); got != c.want {
			t.Errorf("PriceIDMatches(%q, %q) = %v, want %v", c.id, c.prefix, got, c.want)
		}
	}
}

// A free id stays unpriced beside its paid parent's row, and takes its own free
// row when one is listed (audit 5956.1).
func TestMatchModelPriceFreeIDSkipsPaidParent(t *testing.T) {
	paid := ModelPrice{Model: "claude-opus-5-5", Input: 4, Output: 20}
	for _, id := range []string{"claude-opus-5-5-free", "gateway/claude-opus-5-5-free", "claude-opus-5-5-free-high"} {
		if row, _, ok := MatchModelPrice([]ModelPrice{paid}, id); ok {
			t.Errorf("MatchModelPrice(%q) = %q %v/%v, want unpriced", id, row.Model, row.Input, row.Output)
		}
	}
	free := ModelPrice{Model: "claude-opus-5-5-free"}
	row, exact, ok := MatchModelPrice([]ModelPrice{paid, free}, "claude-opus-5-5-free-high")
	if row.Model != free.Model || !exact || ok {
		t.Errorf("listed free row: got %q exact=%v ok=%v, want %q exact=true ok=false", row.Model, exact, ok, free.Model)
	}
}
