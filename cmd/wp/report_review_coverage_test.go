package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReportQualityCoverageCLI(t *testing.T) {
	var gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"days": 14,
			"project": "WP",
			"summary": {
				"merged_prs": 4,
				"covered_prs": 2,
				"covered_pct": 50.0,
				"under_reviewed": 1,
				"diff_cut": 0,
				"skipped": 1,
				"unreviewed": 0,
				"rounds_total": 5,
				"rounds_done": 3,
				"rounds_skipped": 1,
				"rounds_interrupted": 1,
				"rounds_failed": 0,
				"rounds_in_flight": 2,
				"repos_total": 2,
				"repos_gate_on": 1
			},
			"by_tier": [
				{"tier": "high", "merged_prs": 2, "covered_prs": 1, "covered_pct": 50.0, "under_reviewed": 1, "diff_cut": 0, "skipped": 0, "unreviewed": 0},
				{"tier": "normal", "merged_prs": 2, "covered_prs": 1, "covered_pct": 50.0, "under_reviewed": 0, "diff_cut": 0, "skipped": 1, "unreviewed": 0}
			],
			"round_reasons": [
				{"state": "skipped", "reason": "triage skipped", "count": 1},
				{"state": "interrupted", "reason": "superseded by new commit", "count": 1}
			],
			"repos": [
				{"project": "WP", "repo": "me/app", "review_gate": true, "gate_severity": "high", "bots": true, "auto_merge": true, "skip_review_on_low_quota": false, "merged_prs": 4, "covered_prs": 2, "covered_pct": 50.0},
				{"project": "WP", "repo": "me/docs", "review_gate": false, "gate_severity": "medium", "bots": true, "auto_merge": false, "skip_review_on_low_quota": true, "merged_prs": 0, "covered_prs": 0, "covered_pct": 0}
			],
			"prs": [
				{"project": "WP", "repo": "me/app", "number": 42, "title": "Fix auth", "head_sha": "abcdef123456", "merged_at": 1700000000000, "stakes_tier": "high", "status": "covered", "review_source": "round", "reviewer_model": "anthropic/claude-sonnet-5-5"}
			]
		}`))
	}))
	defer srv.Close()

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "test-tok")

	// Text output with --since window conversion and -p WP.
	var out, errb bytes.Buffer
	code := run([]string{"report", "quality", "coverage", "-p", "WP", "--since", "14d"}, &out, &errb)
	if code != 0 {
		t.Fatalf("coverage text exit %d: stdout=%s stderr=%s", code, out.String(), errb.String())
	}
	if gotPath != "/api/v1/worklog/coverage" || !strings.Contains(gotQuery, "days=14") || !strings.Contains(gotQuery, "project=WP") {
		t.Fatalf("unexpected request: path=%q query=%q", gotPath, gotQuery)
	}
	for _, want := range []string{
		"Review coverage, last 14 days (WP)",
		"Merged PRs: 2/4 covered (50.0%)",
		"Review rounds: 5 total (3 done, 1 skipped, 1 interrupted, 0 failed) · 2 in flight",
		"Coverage by stakes tier",
		"Non-completed review round reasons",
		"triage skipped",
		"superseded by new commit",
		"Repository review_gate configuration",
		"me/app",
		"me/docs",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("text output missing %q:\n%s", want, out.String())
		}
	}

	// JSON output with --rows passes rows=1 and emits valid JSON.
	out.Reset()
	errb.Reset()
	code = run([]string{"report", "quality", "coverage", "--days", "7", "--rows", "--json"}, &out, &errb)
	if code != 0 {
		t.Fatalf("coverage json exit %d: stdout=%s stderr=%s", code, out.String(), errb.String())
	}
	if !strings.Contains(gotQuery, "days=7") || !strings.Contains(gotQuery, "rows=1") {
		t.Fatalf("unexpected json request query=%q", gotQuery)
	}
	var parsed map[string]any
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("invalid json output: %v\n%s", err, out.String())
	}
	if _, ok := parsed["prs"]; !ok {
		t.Fatalf("expected prs field in --rows --json output: %s", out.String())
	}
}
