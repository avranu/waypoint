package main

import (
	"strings"
	"testing"
)

func TestReqViewTextRendersAdversarialReview(t *testing.T) {
	v := &reqView{
		Ref:   "WP:R-679",
		Title: "Bound golangci-lint memory in CI",
		Kind:  "change",
		State: "open",
		AdversarialReview: &reqAdversarialReview{
			Status:               "done",
			Verdict:              "misdirected",
			Model:                "deepseek/deepseek-v4.1-flash",
			Summary:              "Targets an ephemeral runner worktree instead of main.",
			SuggestedAlternative: "Open a PR targeting main after checking runner OOM logs.",
			Findings: []struct {
				Severity string `json:"severity"`
				Category string `json:"category"`
				Title    string `json:"title"`
				Detail   string `json:"detail"`
			}{
				{Severity: "high", Category: "target", Title: "Wrong worktree", Detail: "Runner refuses to apply in ephemeral workdirs."},
			},
		},
	}
	out := v.text(false)
	for _, want := range []string{
		"Adversarial review: misdirected (deepseek/deepseek-v4.1-flash)",
		"Targets an ephemeral runner worktree instead of main.",
		"- [high · target] Wrong worktree: Runner refuses to apply in ephemeral workdirs.",
		"Suggested alternative: Open a PR targeting main after checking runner OOM logs.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("text() missing %q:\n%s", want, out)
		}
	}

	// Skipped reviews stay quiet in terminal output.
	v.AdversarialReview = &reqAdversarialReview{Status: "skipped", Error: "request already approved"}
	if strings.Contains(v.text(false), "Adversarial review:") {
		t.Errorf("skipped review should not print Adversarial review section:\n%s", v.text(false))
	}
}
