package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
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

	// Skipped reviews without a prior verdict stay quiet in terminal output.
	v.AdversarialReview = &reqAdversarialReview{Status: "skipped", Error: "request already approved"}
	if strings.Contains(v.text(false), "Adversarial review:") {
		t.Errorf("skipped review should not print Adversarial review section:\n%s", v.text(false))
	}

	// Preserved verdicts remain visible when a force re-run fails, is pending/running,
	// or is skipped on settlement (audit #5099.1).
	preserved := reqAdversarialReview{
		Verdict:              "misdirected",
		Model:                "deepseek/deepseek-v4.1-flash",
		Summary:              "Targets an ephemeral runner worktree instead of main.",
		SuggestedAlternative: "Open a PR targeting main.",
		Findings: []struct {
			Severity string `json:"severity"`
			Category string `json:"category"`
			Title    string `json:"title"`
			Detail   string `json:"detail"`
		}{
			{Severity: "high", Category: "target", Title: "Wrong worktree", Detail: "Runner refuses ephemeral workdirs."},
		},
	}
	for _, tc := range []struct {
		status   string
		errText  string
		wantMeta string
	}{
		{"error", "gateway 502", "re-run unavailable: gateway 502"},
		{"error", "", "re-run unavailable: gateway error"},
		{"pending", "", "re-run pending"},
		{"running", "", "re-run running"},
		{"skipped", "request already approved", "previous assessment"},
	} {
		rv := preserved
		rv.Status = tc.status
		rv.Error = tc.errText
		v.AdversarialReview = &rv
		got := v.text(false)
		for _, want := range []string{
			"Adversarial review: misdirected (deepseek/deepseek-v4.1-flash; " + tc.wantMeta + ")",
			"Targets an ephemeral runner worktree instead of main.",
			"- [high · target] Wrong worktree: Runner refuses ephemeral workdirs.",
			"Suggested alternative: Open a PR targeting main.",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("status=%s preserved verdict missing %q:\n%s", tc.status, want, got)
			}
		}
	}
}

func TestRequestLsShowsReviewFlagAndPassesReviewFilter(t *testing.T) {
	var gotQuery string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/requests" {
			gotQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"requests":[{"ref":"WP:R-716","state":"open","kind":"change","title":"Relax hook guard","adversarial_review":{"status":"done","verdict":"concerns"}}],"total":1}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(ts.Close)

	var out bytes.Buffer
	c := &cli{cfg: Config{Server: ts.URL, Token: "tok"}, out: &out, err: &bytes.Buffer{}}
	if err := requestLs(c, []string{"-A", "--review", "flagged"}); err != nil {
		t.Fatalf("requestLs: %v", err)
	}
	if !strings.Contains(gotQuery, "review=flagged") {
		t.Errorf("query = %q, want review=flagged", gotQuery)
	}
	if !strings.Contains(out.String(), "[review: concerns]") {
		t.Errorf("requestLs output missing [review: concerns]:\n%s", out.String())
	}
}
