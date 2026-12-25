package kernel

import (
	"slices"
	"testing"
)

func TestNormalisePromptAndSums(t *testing.T) {
	in := "\x1b[200~<pasted_content id=\"1\">\ufeff  hello   world  </pasted_content id=\"1\">\x1b[201~"
	if got := NormalisePrompt(in); got != "hello world" {
		t.Fatalf("NormalisePrompt = %q, want %q", got, "hello world")
	}
	if NormalisePrompt(NormalisePrompt(in)) != "hello world" {
		t.Fatalf("NormalisePrompt not idempotent")
	}
	t3 := "<t3_code_instructions>rules</t3_code_instructions><user_request>do the work</user_request><runtime_info>info</runtime_info>"
	sums := PromptSums(t3)
	if !slices.Contains(sums, PromptSum("do the work")) {
		t.Fatalf("PromptSums(t3) = %v, missing inner sum %s", sums, PromptSum("do the work"))
	}
	if !TypedCarriesPerson(TypedMessage) || !TypedCarriesPerson(TypedStart) || TypedCarriesPerson(TypedReview) {
		t.Fatalf("TypedCarriesPerson mismatch")
	}
	if !TypedWaypointAlone(TypedReview) || !TypedWaypointAlone(TypedKickoff) || TypedWaypointAlone(TypedMessage) {
		t.Fatalf("TypedWaypointAlone mismatch")
	}
}
