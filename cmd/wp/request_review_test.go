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
			SameFamily:           true,
			Truncated:            true,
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
		"Adversarial review: misdirected (deepseek/deepseek-v4.1-flash; same family; diff truncated)",
		"Targets an ephemeral runner worktree instead of main.",
		"- [high · target] Wrong worktree: Runner refuses to apply in ephemeral workdirs.",
		"Suggested alternative: Open a PR targeting main after checking runner OOM logs.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("text() missing %q:\n%s", want, out)
		}
	}

	// Pending and running states say they do not block deciding.
	for _, st := range []string{"pending", "running"} {
		v.AdversarialReview = &reqAdversarialReview{Status: st}
		got := v.text(false)
		want := "Adversarial review: " + st + " (running in background; does not block deciding)"
		if !strings.Contains(got, want) {
			t.Errorf("%s text() missing %q:\n%s", st, want, got)
		}
	}

	// Error state prints message and falls back to "gateway error" when empty.
	v.AdversarialReview = &reqAdversarialReview{Status: "error", Error: "provider answered HTTP 502"}
	if got := v.text(false); !strings.Contains(got, "Adversarial review: unavailable (provider answered HTTP 502)") {
		t.Errorf("error text() wrong:\n%s", got)
	}
	v.AdversarialReview = &reqAdversarialReview{Status: "error"}
	if got := v.text(false); !strings.Contains(got, "Adversarial review: unavailable (gateway error)") {
		t.Errorf("empty error text() wrong:\n%s", got)
	}

	// Skipped reviews stay quiet in terminal output.
	v.AdversarialReview = &reqAdversarialReview{Status: "skipped", Error: "request already approved"}
	if strings.Contains(v.text(false), "Adversarial review:") {
		t.Errorf("skipped review should not print Adversarial review section:\n%s", v.text(false))
	}
}
