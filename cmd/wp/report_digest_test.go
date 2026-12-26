package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func TestReportDigestDeltaOverflowAndEscalation(t *testing.T) {
	var (
		mu              sync.Mutex
		doctorFindings  []map[string]any
		doctorMissing   []string
		doctorVerdict   = "ok"
		doctorBN        = map[string]any{"kind": "none", "summary": "Nothing: no merge line has work waiting, and the runners keep up"}
		serverProblems  []map[string]any
		problemsStatus  = http.StatusOK
		doctorStatus    = http.StatusOK
		quotaPaused     = ""
		sawProblemsAll1 bool
		requestsPages   = map[int]map[string]any{
			0: {"requests": []any{}, "total": 0, "next": 0},
		}
	)

	// Start with 5 active server problems to prove --cap 2 records ALL 5 as seen
	// so warm tick 2 is QUIET (zero historical drip).
	for i := 1; i <= 5; i++ {
		serverProblems = append(serverProblems, map[string]any{
			"id":         i,
			"source":     "forge sync",
			"message":    fmt.Sprintf("transient error %d", i),
			"persistent": i == 1,
		})
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/autopilot":
			meter := map[string]any{
				"combined_week_percent": 32.0,
				"combined_pool_count":   3,
				"combined_week_even":    50.0,
			}
			if quotaPaused != "" {
				meter["paused_because"] = quotaPaused
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"meter":    meter,
				"projects": []any{},
			})
		case "/api/v1/ci":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"summary": map[string]any{
					"running":  2,
					"capacity": 14,
					"waiting":  0,
					"blocked":  0,
				},
			})
		case "/api/v1/ci/doctor":
			if doctorStatus != http.StatusOK {
				http.Error(w, `{"error":"doctor down"}`, doctorStatus)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"verdict":    doctorVerdict,
				"bottleneck": doctorBN,
				"missing":    doctorMissing,
				"findings":   doctorFindings,
			})
		case "/api/v1/pulls":
			_ = json.NewEncoder(w).Encode(map[string]any{"pulls": []any{}})
		case "/api/v1/requests":
			off := 0
			_, _ = fmt.Sscanf(r.URL.Query().Get("offset"), "%d", &off)
			page, ok := requestsPages[off]
			if !ok {
				page = map[string]any{"requests": []any{}, "total": 0, "next": 0}
			}
			_ = json.NewEncoder(w).Encode(page)
		case "/api/v1/server/problems":
			if r.URL.Query().Get("all") == "1" {
				sawProblemsAll1 = true
			}
			if problemsStatus != http.StatusOK {
				http.Error(w, `{"error":"forbidden"}`, problemsStatus)
				return
			}
			_ = json.NewEncoder(w).Encode(serverProblems)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "test-tok")
	stateFile := filepath.Join(t.TempDir(), "digest.json")

	execDigest := func(extra ...string) (int, string, string) {
		t.Helper()
		var out, errBuf bytes.Buffer
		args := append([]string{"report", "digest", "-A", "--state", stateFile, "--cap", "2", "--exit-code"}, extra...)
		code := run(args, &out, &errBuf)
		return code, out.String(), errBuf.String()
	}

	// 1. Cold run with healthy bottleneck kind="none": displays 2 of 5 problems (+ overflow note),
	// does NOT emit a phantom BOTTLENECK escalation, exits 2.
	code, out, errOut := execDigest()
	if code != 2 {
		t.Fatalf("cold run exit=%d, want 2 (stdout=%q stderr=%q)", code, out, errOut)
	}
	if strings.Contains(out, "BOTTLENECK") || strings.Contains(out, "ESCALATE RECOMMENDED") {
		t.Fatalf("healthy bottleneck kind=none must not escalate or emit BOTTLENECK:\n%s", out)
	}
	if !strings.Contains(out, "and 3 more (recorded as seen") {
		t.Fatalf("cold run missing overflow seen message:\n%s", out)
	}
	if sawProblemsAll1 {
		t.Fatal("wp report digest must NOT pass all=1 to /api/v1/server/problems")
	}

	// 2. Warm run with normal moving bottleneck kind="line": MUST be QUIET and exit 0 (overflow did NOT drip!).
	mu.Lock()
	doctorBN = map[string]any{"kind": "line", "repo": "Jess/waypoint", "base": "main", "summary": "Jess/waypoint's merge line: 2 to merge"}
	mu.Unlock()
	code, out, errOut = execDigest()
	if code != 0 {
		t.Fatalf("warm quiet run exit=%d, want 0 (stdout=%q stderr=%q)", code, out, errOut)
	}
	if !strings.Contains(out, "QUIET: no new actionable items.") {
		t.Fatalf("warm quiet run expected QUIET line, got:\n%s", out)
	}

	// 3. Routine actionable delta (single green_unarmed_draft): exits 2, EscalateRecommended=false.
	mu.Lock()
	doctorFindings = []map[string]any{
		{
			"level": "warn",
			"kind":  "green_unarmed_draft",
			"repo":  "Jess/waypoint",
			"pr":    901,
			"title": "Jess/waypoint#901 is a green unarmed draft (idle 3h)",
			"next":  "wp pr merge 901 --when-ready",
		},
	}
	mu.Unlock()

	code, out, errOut = execDigest("--json")
	if code != 2 {
		t.Fatalf("green_unarmed_draft run exit=%d, want 2 (stderr=%q)", code, errOut)
	}
	var res digestResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("unmarshal digest JSON: %v\n%s", err, out)
	}
	if res.Quiet || res.ActionableCount != 1 {
		t.Fatalf("unexpected quiet/actionable: quiet=%v count=%d", res.Quiet, res.ActionableCount)
	}
	if res.EscalateRecommended {
		t.Fatalf("single green_unarmed_draft should be tier-1 handleable (EscalateRecommended=false), got reasons=%v", res.EscalationReasons)
	}

	// 4. Uncapped escalation: add 4 new doctor findings (beyond --cap 2) including pr_churn (problem)
	// and main_red -> escalation MUST inspect ALL uncapped fresh items (doctor:main_red, doctor:pr_churn, doctor_problems:4).
	mu.Lock()
	doctorFindings = append(doctorFindings,
		map[string]any{"level": "problem", "kind": "main_red", "repo": "Jess/waypoint", "title": "Jess/waypoint main failed"},
		map[string]any{"level": "problem", "kind": "near_limit", "repo": "Jess/waypoint", "title": "job A near limit"},
		map[string]any{"level": "problem", "kind": "near_limit", "repo": "Jess/waypoint", "title": "job B near limit"},
		map[string]any{"level": "problem", "kind": "pr_churn", "repo": "Jess/waypoint", "pr": 897, "title": "Jess/waypoint#897 churn"},
	)
	mu.Unlock()

	code, out, errOut = execDigest("--json")
	if code != 2 {
		t.Fatalf("uncapped escalation run exit=%d, want 2 (stderr=%q)", code, errOut)
	}
	res = digestResult{}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("unmarshal digest JSON: %v\n%s", err, out)
	}
	for _, wantReason := range []string{"doctor:main_red", "doctor:pr_churn", "doctor_problems:4"} {
		if !slices.Contains(res.EscalationReasons, wantReason) {
			t.Fatalf("expected uncapped escalation reason %q in %v", wantReason, res.EscalationReasons)
		}
	}

	// 5. Blind/partial doctor (missing non-empty + doctor_partial): MUST NOT be quiet (exit 2).
	mu.Lock()
	doctorVerdict = "warn"
	doctorMissing = []string{"the forge's runs and jobs (timeout)"}
	mu.Unlock()

	code, out, errOut = execDigest("--json")
	if code != 2 {
		t.Fatalf("partial doctor exit=%d, want 2 (stderr=%q)", code, errOut)
	}
	res = digestResult{}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("unmarshal digest JSON: %v\n%s", err, out)
	}
	if res.Quiet || len(res.Unavailable) == 0 {
		t.Fatalf("partial doctor must not be quiet: quiet=%v unavail=%v", res.Quiet, res.Unavailable)
	}
	mu.Lock()
	doctorVerdict = "ok"
	doctorMissing = nil
	mu.Unlock()

	// 6. Quota-paused delta tracking: escalates on tick 1 when pause begins, stays QUIET on tick 2
	// even when live numbers inside PausedBecause tick ($78 -> $82), and re-escalates if pause reason changes.
	mu.Lock()
	quotaPaused = "the last hour cost $78, over the $75 limit"
	mu.Unlock()
	code, out, errOut = execDigest("--json")
	if code != 2 {
		t.Fatalf("quota pause tick 1 exit=%d, want 2 (stderr=%q)", code, errOut)
	}
	res = digestResult{}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("unmarshal digest JSON: %v\n%s", err, out)
	}
	if !res.EscalateRecommended || !slices.Contains(res.EscalationReasons, "quota_paused") {
		t.Fatalf("quota pause tick 1 should escalate with quota_paused, got %+v", res.EscalationReasons)
	}
	mu.Lock()
	quotaPaused = "the last hour cost $82, over the $75 limit"
	mu.Unlock()
	code, out, errOut = execDigest("--json")
	if code != 0 {
		t.Fatalf("ongoing quota pause with changing dollar figure exit=%d, want 0 (stdout=%q stderr=%q)", code, out, errOut)
	}
	mu.Lock()
	quotaPaused = "the five-hour window is at 95% (the limit is 90% now) until it resets at 21:00 UTC"
	mu.Unlock()
	code, out, errOut = execDigest("--json")
	if code != 2 {
		t.Fatalf("new pause reason should escalate exit=%d, want 2 (stdout=%q stderr=%q)", code, out, errOut)
	}
	mu.Lock()
	quotaPaused = ""
	mu.Unlock()

	// 7. Paginated open requests (2 pages, total=52): reads both pages and reports total=52.
	mu.Lock()
	requestsPages = map[int]map[string]any{
		0: {
			"requests": []map[string]any{{"ref": "WP:R-1", "kind": "ask", "title": strings.Repeat("é", 300)}},
			"total":    52,
			"next":     50,
		},
		50: {
			"requests": []map[string]any{{"ref": "WP:R-52", "kind": "todo", "title": "second page request"}},
			"total":    52,
			"next":     0,
		},
	}
	mu.Unlock()
	code, out, errOut = execDigest()
	if code != 2 {
		t.Fatalf("paginated requests run exit=%d, want 2 (stderr=%q)", code, errOut)
	}
	if !utf8.ValidString(out) {
		t.Fatal("digest text output contained invalid UTF-8 after clipping multi-byte runes")
	}
	if !strings.Contains(out, "requests: 52 open") || !strings.Contains(out, "WP:R-52") {
		t.Fatalf("expected paginated requests total=52 and WP:R-52 in output:\n%s", out)
	}

	// 8. Outage (500 on ci/doctor): MUST NOT report Quiet=true and MUST preserve previous seen set.
	mu.Lock()
	doctorStatus = http.StatusInternalServerError
	mu.Unlock()

	code, out, errOut = execDigest("--json")
	if code != 2 {
		t.Fatalf("outage run exit=%d, want 2 (stderr=%q)", code, errOut)
	}
	res = digestResult{}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("unmarshal digest JSON: %v\n%s", err, out)
	}
	if res.Quiet || len(res.Unavailable) == 0 {
		t.Fatalf("outage must set Quiet=false and populate Unavailable, got quiet=%v unavail=%v", res.Quiet, res.Unavailable)
	}

	// 9. Recovery + non-admin 403 on server/problems: previously-seen items stay seen -> QUIET (exit 0).
	mu.Lock()
	doctorStatus = http.StatusOK
	problemsStatus = http.StatusForbidden
	mu.Unlock()

	code, out, errOut = execDigest("--json")
	if code != 0 {
		t.Fatalf("post-recovery non-admin run exit=%d, want 0 (stdout=%q stderr=%q)", code, out, errOut)
	}
	res = digestResult{}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("unmarshal digest JSON: %v\n%s", err, out)
	}
	if !res.Quiet || len(res.Unavailable) != 0 {
		t.Fatalf("expected Quiet=true and 403 ignored, got quiet=%v unavail=%v", res.Quiet, res.Unavailable)
	}

	// 10. Corrupt state file surfaces in Unavailable (non-quiet) and is NOT overwritten.
	corruptPath := filepath.Join(t.TempDir(), "corrupt.json")
	if err := os.WriteFile(corruptPath, []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	var outBuf, errBuf bytes.Buffer
	code = run([]string{"report", "digest", "-A", "--state", corruptPath, "--exit-code", "--json"}, &outBuf, &errBuf)
	if code != 2 {
		t.Fatalf("corrupt state exit=%d, want 2 (stdout=%q stderr=%q)", code, outBuf.String(), errBuf.String())
	}
	res = digestResult{}
	if err := json.Unmarshal(outBuf.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal corrupt state JSON: %v", err)
	}
	if res.Quiet || !strings.Contains(strings.Join(res.Unavailable, ";"), "digest state read") {
		t.Fatalf("expected corrupt state in unavailable, got quiet=%v unavail=%v", res.Quiet, res.Unavailable)
	}
	after, _ := os.ReadFile(corruptPath)
	if string(after) != "{not-json" {
		t.Fatalf("corrupt state file was overwritten: %q", string(after))
	}
}

type errWriter struct{ err error }

func (w errWriter) Write([]byte) (int, error) { return 0, w.err }

func TestReportDigestScopedFilteringAndJSONWriteError(t *testing.T) {
	var (
		mu          sync.Mutex
		apStatus    = http.StatusOK
		quotaPaused = ""
		pullsCount  = 0
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/projects":
			switch strings.ToUpper(r.URL.Query().Get("match")) {
			case "EMPTY":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"id": 3, "key": "EMPTY", "name": "empty", "matched_by": "key"},
				})
			default:
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"id": 1, "key": "WP", "name": "waypoint", "matched_by": "key"},
				})
			}
		case "/api/v1/projects/WP/repos":
			// Shared repo Jess/shared is attached to WP (even though /ci attributes it to OPEN first).
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"repo": "Jess/waypoint"},
				{"repo": "Jess/shared"},
			})
		case "/api/v1/projects/EMPTY/repos":
			_ = json.NewEncoder(w).Encode([]any{})
		case "/api/v1/autopilot":
			if apStatus != http.StatusOK {
				http.Error(w, `{"error":"autopilot down"}`, apStatus)
				return
			}
			meter := map[string]any{"combined_week_percent": 20.0, "combined_pool_count": 2, "combined_week_even": 40.0}
			if quotaPaused != "" {
				meter["paused_because"] = quotaPaused
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"meter": meter,
				"projects": []map[string]any{
					{"project_key": "WP", "steps": []any{}},
					{"project_key": "OPEN", "steps": []map[string]any{{"id": 99, "state": "failed", "detail": "other project"}}},
				},
			})
		case "/api/v1/ci":
			// Production /api/v1/ci in JSON mode returns ALL visible repos, attributing shared repos to the first project by key (OPEN < WP).
			_ = json.NewEncoder(w).Encode(map[string]any{
				"summary": map[string]any{"running": 0, "capacity": 10, "waiting": 0, "blocked": 0},
				"repos": []map[string]any{
					{"repo": "Jess/waypoint", "project": "WP"},
					{"repo": "Jess/shared", "project": "OPEN"},
					{"repo": "Jess/openllms", "project": "OPEN"},
				},
			})
		case "/api/v1/ci/doctor":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"verdict":    "problem",
				"bottleneck": map[string]any{"kind": "stalled", "repo": "Jess/openllms", "base": "main", "summary": "openllms stalled"},
				"findings": []map[string]any{
					{"level": "problem", "kind": "main_red", "repo": "Jess/openllms", "title": "Jess/openllms main failed"},
					{"level": "problem", "kind": "main_red", "repo": "Jess/shared", "title": "Jess/shared main failed"},
					{"level": "warn", "kind": "green_unarmed_draft", "repo": "Jess/waypoint", "pr": 77, "title": "Jess/waypoint#77 green draft"},
				},
			})
		case "/api/v1/pulls":
			pulls := make([]map[string]any, 0, pullsCount)
			for i := 1; i <= pullsCount; i++ {
				pulls = append(pulls, map[string]any{
					"repo":   "Jess/empty",
					"number": i,
					"state":  "open",
					"title":  fmt.Sprintf("PR %d", i),
					"ci":     "passed",
				})
			}
			// Match production ListPullRequests: totals.open_now is counted from the capped slice (<= 300).
			_ = json.NewEncoder(w).Encode(map[string]any{
				"pulls":  pulls,
				"totals": map[string]any{"open_now": len(pulls)},
			})
		case "/api/v1/requests":
			_ = json.NewEncoder(w).Encode(map[string]any{"requests": []any{}, "total": 0, "next": 0})
		case "/api/v1/server/problems":
			_ = json.NewEncoder(w).Encode([]any{})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "test-tok")

	// 1. -p WP must exclude Jess/openllms doctor bottleneck/findings and OPEN autopilot stops,
	// while STILL catching shared repo Jess/shared via /api/v1/projects/WP/repos.
	var out, errBuf bytes.Buffer
	code := run([]string{"report", "digest", "-p", "WP", "--json"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("scoped digest exit=%d, stderr=%q", code, errBuf.String())
	}
	if strings.Contains(out.String(), "openllms") || strings.Contains(out.String(), "other project") {
		t.Fatalf("-p WP leaked OPEN project items:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "Jess/waypoint#77") || !strings.Contains(out.String(), "Jess/shared main failed") {
		t.Fatalf("-p WP missing WP or shared-repo finding:\n%s", out.String())
	}

	// 2. -p EMPTY (project with zero repos in CI/pulls) must NOT fail open to Jess/openllms or Jess/waypoint.
	out.Reset()
	errBuf.Reset()
	code = run([]string{"report", "digest", "-p", "EMPTY", "--json"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("empty-repo scoped digest exit=%d, stderr=%q", code, errBuf.String())
	}
	if strings.Contains(out.String(), "openllms") || strings.Contains(out.String(), "Jess/waypoint") {
		t.Fatalf("-p EMPTY failed open and leaked other projects' repos:\n%s", out.String())
	}

	// 3. --json stdout write error (broken pipe) must NOT persist --state.
	statePath := filepath.Join(t.TempDir(), "epipe-state.json")
	errBuf.Reset()
	code = run([]string{"report", "digest", "-p", "WP", "--state", statePath, "--json"}, errWriter{err: fmt.Errorf("broken pipe")}, &errBuf)
	if code == 0 {
		t.Fatalf("expected non-zero exit on --json stdout write error, got 0")
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatalf("state file %s must not be written when --json stdout delivery fails", statePath)
	}

	// 4. Incomplete autopilot tick during an ongoing quota pause must preserve quota_paused state
	// (no false Cleared=1 during outage, no duplicate re-escalation on recovery).
	pauseState := filepath.Join(t.TempDir(), "pause-state.json")
	mu.Lock()
	quotaPaused = "the last hour cost $80, over the $75 limit"
	mu.Unlock()
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"report", "digest", "-p", "EMPTY", "--state", pauseState, "--exit-code", "--json"}, &out, &errBuf); code != 2 {
		t.Fatalf("pause tick 1 exit=%d, want 2", code)
	}
	mu.Lock()
	apStatus = http.StatusInternalServerError
	mu.Unlock()
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"report", "digest", "-p", "EMPTY", "--state", pauseState, "--exit-code", "--json"}, &out, &errBuf); code != 2 {
		t.Fatalf("autopilot outage tick exit=%d, want 2", code)
	}
	var outageRes digestResult
	if err := json.Unmarshal(out.Bytes(), &outageRes); err != nil {
		t.Fatalf("unmarshal outage JSON: %v", err)
	}
	for _, sec := range outageRes.Sections {
		if sec.Name == "system" && sec.Cleared > 0 {
			t.Fatalf("autopilot outage falsely marked system quota_paused as cleared: %+v", sec)
		}
	}
	mu.Lock()
	apStatus = http.StatusOK
	mu.Unlock()
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"report", "digest", "-p", "EMPTY", "--state", pauseState, "--exit-code", "--json"}, &out, &errBuf); code != 0 {
		t.Fatalf("recovery tick while same pause persists should stay QUIET (exit 0), got exit=%d out=%s", code, out.String())
	}

	// 5. Server-capped /api/v1/pulls (len(pulls) == 300, totals.open_now == 300 — matching ListPullRequests)
	// must surface in Unavailable (non-quiet) and show 300+ open PRs rather than silently returning QUIET.
	mu.Lock()
	quotaPaused = ""
	pullsCount = digestMaxPullsCap
	mu.Unlock()
	out.Reset()
	errBuf.Reset()
	if code := run([]string{"report", "digest", "-p", "EMPTY", "--exit-code", "--json"}, &out, &errBuf); code != 2 {
		t.Fatalf("capped pulls exit=%d, want 2 (out=%s)", code, out.String())
	}
	var truncRes digestResult
	if err := json.Unmarshal(out.Bytes(), &truncRes); err != nil {
		t.Fatalf("unmarshal trunc JSON: %v", err)
	}
	if truncRes.Quiet || !strings.Contains(truncRes.StatusLine, "PRs: 300+ open") || !strings.Contains(strings.Join(truncRes.Unavailable, ";"), "hit server cap (300)") {
		t.Fatalf("expected server-cap warning and 300+ count, got %+v", truncRes)
	}
}

func TestReportDigestAudit6314Fixes(t *testing.T) {
	// 1. Stable PR==0 doctor delta keys across duration unit boundaries & plural changes (6314.1),
	// acked server problems ignored (6314.2), benign StepStopped reasons ignored (6314.4),
	// and single partial source with multiple notices does not trigger multiple_sources_unavailable (6314.8).
	t.Run("stable_keys_acked_problems_benign_stops_and_single_source_partial", func(t *testing.T) {
		var (
			mu             sync.Mutex
			doctorFindings []map[string]any
			doctorMissing  []string
			serverProblems []map[string]any
			autopilotSteps []map[string]any
			apStatus       = http.StatusOK
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/autopilot":
				if apStatus != http.StatusOK {
					http.Error(w, `{"error":"down"}`, apStatus)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"meter":    map[string]any{"combined_week_percent": 25.0, "combined_pool_count": 2, "combined_week_even": 50.0},
					"projects": []map[string]any{{"project_key": "WP", "steps": autopilotSteps}},
				})
			case "/api/v1/ci":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"summary": map[string]any{"running": 1, "capacity": 10, "waiting": 0, "blocked": 0},
				})
			case "/api/v1/ci/doctor":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"verdict":  "problem",
					"missing":  doctorMissing,
					"findings": doctorFindings,
				})
			case "/api/v1/pulls":
				_ = json.NewEncoder(w).Encode(map[string]any{"pulls": []any{}})
			case "/api/v1/requests":
				_ = json.NewEncoder(w).Encode(map[string]any{"requests": []any{}, "total": 0, "next": 0})
			case "/api/v1/server/problems":
				_ = json.NewEncoder(w).Encode(serverProblems)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
		t.Setenv("WAYPOINT_SERVER", srv.URL)
		t.Setenv("WAYPOINT_TOKEN", "test-tok")
		stateFile := filepath.Join(t.TempDir(), "digest.json")

		execJSON := func(extra ...string) (int, digestResult) {
			t.Helper()
			var out, errBuf bytes.Buffer
			args := append([]string{"report", "digest", "-A", "--state", stateFile, "--exit-code", "--json"}, extra...)
			code := run(args, &out, &errBuf)
			var res digestResult
			if err := json.Unmarshal(out.Bytes(), &res); err != nil {
				t.Fatalf("unmarshal digest JSON (code=%d stderr=%q): %v\n%s", code, errBuf.String(), err, out.String())
			}
			return code, res
		}

		// Seed 5 acknowledged persistent server problems (6314.2) and all benign StepStopped reasons (6314.4).
		mu.Lock()
		for i := 1; i <= 5; i++ {
			serverProblems = append(serverProblems, map[string]any{
				"id":         i,
				"source":     "forge sync",
				"message":    fmt.Sprintf("acked issue %d", i),
				"persistent": true,
				"acked_at":   "2026-12-25T10:00:00Z",
			})
		}
		for i, reason := range []string{"yours", "off", "working", "kept", "ended", "cleared", "left", "stopped", "done", "shipped", "prompted", "reviewed"} {
			autopilotSteps = append(autopilotSteps, map[string]any{
				"id":     100 + i,
				"state":  "stopped",
				"reason": reason,
				"detail": "routine stop: " + reason,
				"done":   map[string]any{"key": fmt.Sprintf("WP-%d", 100+i)},
			})
		}
		mu.Unlock()

		code, res := execJSON()
		if code != 0 || !res.Quiet || res.EscalateRecommended {
			t.Fatalf("acked problems and benign stopped steps must be QUIET (exit 0), got code=%d res=%+v", code, res)
		}
		if !strings.Contains(res.StatusLine, "problems: 0 active (0 persistent)") {
			t.Fatalf("expected 0 active problems after excluding acked_at, got %q", res.StatusLine)
		}

		// Real actionable stop ("loop") MUST still alert.
		mu.Lock()
		autopilotSteps = append(autopilotSteps, map[string]any{
			"id":     200,
			"state":  "stopped",
			"reason": "loop",
			"detail": "autopilot turned itself off: 3 quick runs",
			"done":   map[string]any{"key": "WP-200"},
		})
		mu.Unlock()
		code, res = execJSON()
		if code != 2 || res.Quiet || res.ActionableCount != 1 {
			t.Fatalf("loop stop must alert, got code=%d res=%+v", code, res)
		}

		// Tick 1: PR==0 doctor findings with 58m and singular "1 job" (6314.1).
		mu.Lock()
		doctorFindings = []map[string]any{
			{
				"level": "problem",
				"kind":  "main_red",
				"repo":  "Jess/waypoint",
				"pr":    0,
				"title": "Jess/waypoint main's latest push run #50 (abc1234) ended failure 58m ago",
			},
			{
				"level": "problem",
				"kind":  "host_no_progress",
				"pr":    0,
				"title": "CI host build-1 has made no progress: 1 job running, the oldest for 58m, and none has ended in over 20m",
			},
			{
				"level": "problem",
				"kind":  "pool_no_progress",
				"pr":    0,
				"title": "The CI pool has made no progress: 1 job waiting, the oldest for 58m, and no job has ended anywhere for 58m",
			},
		}
		mu.Unlock()
		code, res = execJSON()
		if code != 2 || !res.EscalateRecommended {
			t.Fatalf("tick 1 PR==0 findings should alert & escalate, got code=%d res=%+v", code, res)
		}

		// Tick 2: same ongoing incidents cross 1h03m boundary and change 1 job -> 2 jobs.
		// Delta keys must remain stable -> QUIET (exit 0, no re-escalation).
		mu.Lock()
		doctorFindings = []map[string]any{
			{
				"level": "problem",
				"kind":  "main_red",
				"repo":  "Jess/waypoint",
				"pr":    0,
				"title": "Jess/waypoint main's latest push run #50 (abc1234) ended failure 1h03m ago",
			},
			{
				"level": "problem",
				"kind":  "host_no_progress",
				"pr":    0,
				"title": "CI host build-1 has made no progress: 2 jobs running, the oldest for 1h03m, and none has ended in over 20m",
			},
			{
				"level": "problem",
				"kind":  "pool_no_progress",
				"pr":    0,
				"title": "The CI pool has made no progress: 3 jobs waiting, the oldest for 1h03m, and no job has ended anywhere for 1h03m",
			},
		}
		mu.Unlock()
		code, res = execJSON()
		if code != 0 || !res.Quiet || res.EscalateRecommended {
			t.Fatalf("tick 2 unchanged PR==0 incidents across unit/plural boundary must be QUIET, got code=%d res=%+v", code, res)
		}

		// Single partial source (ci/doctor returning 2 missing entries) must NOT trigger multiple_sources_unavailable (6314.8).
		mu.Lock()
		doctorMissing = []string{"step A (timeout)", "step B (timeout)"}
		mu.Unlock()
		code, res = execJSON()
		if code != 2 || res.Quiet || len(res.Unavailable) != 2 {
			t.Fatalf("partial doctor should be non-quiet with 2 notices, got code=%d res=%+v", code, res)
		}
		if res.EscalateRecommended || slices.Contains(res.EscalationReasons, "multiple_sources_unavailable") {
			t.Fatalf("single partial source must not trigger multiple_sources_unavailable, got reasons=%v", res.EscalationReasons)
		}

		// Two distinct unavailable sources (ci/doctor partial + autopilot 500) MUST trigger multiple_sources_unavailable.
		mu.Lock()
		apStatus = http.StatusInternalServerError
		mu.Unlock()
		code, res = execJSON()
		if code != 2 || !res.EscalateRecommended || !slices.Contains(res.EscalationReasons, "multiple_sources_unavailable") {
			t.Fatalf("two unavailable sources must trigger multiple_sources_unavailable, got code=%d reasons=%v", code, res.EscalationReasons)
		}
	})

	// 2. --full is uncapped (no misleading "pass --full" hint) and read-only on --state (6314.6).
	t.Run("full_uncapped_and_readonly_state", func(t *testing.T) {
		problems := make([]map[string]any, 0, 30)
		for i := 1; i <= 30; i++ {
			problems = append(problems, map[string]any{
				"id":      i,
				"source":  "forge sync",
				"message": fmt.Sprintf("problem %d", i),
			})
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/autopilot":
				_ = json.NewEncoder(w).Encode(map[string]any{"meter": map[string]any{"combined_week_percent": 10.0, "combined_pool_count": 1, "combined_week_even": 20.0}})
			case "/api/v1/ci":
				_ = json.NewEncoder(w).Encode(map[string]any{"summary": map[string]any{}})
			case "/api/v1/ci/doctor":
				_ = json.NewEncoder(w).Encode(map[string]any{"verdict": "ok", "findings": []any{}})
			case "/api/v1/pulls":
				_ = json.NewEncoder(w).Encode(map[string]any{"pulls": []any{}})
			case "/api/v1/requests":
				_ = json.NewEncoder(w).Encode(map[string]any{"requests": []any{}, "total": 0, "next": 0})
			case "/api/v1/server/problems":
				_ = json.NewEncoder(w).Encode(problems)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
		t.Setenv("WAYPOINT_SERVER", srv.URL)
		t.Setenv("WAYPOINT_TOKEN", "test-tok")
		stateFile := filepath.Join(t.TempDir(), "digest.json")

		var out, errBuf bytes.Buffer
		code := run([]string{"report", "digest", "-A", "--state", stateFile, "--full"}, &out, &errBuf)
		if code != 0 {
			t.Fatalf("--full exit=%d, stderr=%q", code, errBuf.String())
		}
		if strings.Contains(out.String(), "pass --full to view all") {
			t.Fatalf("--full output must not truncate or tell user to pass --full:\n%s", out.String())
		}
		if !strings.Contains(out.String(), "#30 forge sync: problem 30") {
			t.Fatalf("--full output missing 30th problem:\n%s", out.String())
		}
		if _, err := os.Stat(stateFile); !os.IsNotExist(err) {
			t.Fatalf("--full must not create or mutate --state file %s", stateFile)
		}

		// Subsequent delta tick (without --full) must still see all 30 problems as fresh.
		out.Reset()
		errBuf.Reset()
		code = run([]string{"report", "digest", "-A", "--state", stateFile, "--exit-code", "--json"}, &out, &errBuf)
		if code != 2 {
			t.Fatalf("delta tick after --full exit=%d, want 2 (out=%s)", code, out.String())
		}
		var res digestResult
		if err := json.Unmarshal(out.Bytes(), &res); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if res.Quiet || res.ActionableCount != 30 {
			t.Fatalf("delta tick after --full should see 30 fresh problems, got quiet=%v count=%d", res.Quiet, res.ActionableCount)
		}
	})

	// 3. State lock held across API fetches prevents slow invocation A from clobbering newer alert X (6314.7).
	t.Run("lock_held_across_fetches", func(t *testing.T) {
		var (
			mu          sync.Mutex
			doctorCalls int
			alertX      bool
		)
		firstInFlight := make(chan struct{})
		releaseFirst := make(chan struct{})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/autopilot":
				_ = json.NewEncoder(w).Encode(map[string]any{"meter": map[string]any{"combined_week_percent": 10.0, "combined_pool_count": 1, "combined_week_even": 20.0}})
			case "/api/v1/ci":
				_ = json.NewEncoder(w).Encode(map[string]any{"summary": map[string]any{}})
			case "/api/v1/ci/doctor":
				mu.Lock()
				doctorCalls++
				callNum := doctorCalls
				hasX := alertX
				mu.Unlock()
				if callNum == 1 {
					close(firstInFlight)
					<-releaseFirst
				}
				findings := []map[string]any{}
				if hasX {
					findings = append(findings, map[string]any{
						"level": "problem",
						"kind":  "main_red",
						"repo":  "Jess/waypoint",
						"title": "Jess/waypoint main's latest push run #99 (deadbee) ended failure 2m ago",
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"verdict": "ok", "findings": findings})
			case "/api/v1/pulls":
				_ = json.NewEncoder(w).Encode(map[string]any{"pulls": []any{}})
			case "/api/v1/requests":
				_ = json.NewEncoder(w).Encode(map[string]any{"requests": []any{}, "total": 0, "next": 0})
			case "/api/v1/server/problems":
				_ = json.NewEncoder(w).Encode([]any{})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
		t.Setenv("WAYPOINT_SERVER", srv.URL)
		t.Setenv("WAYPOINT_TOKEN", "test-tok")
		stateFile := filepath.Join(t.TempDir(), "concurrent.json")

		var wg sync.WaitGroup
		var codeA, codeB int
		var outA, outB bytes.Buffer

		wg.Add(1)
		go func() {
			defer wg.Done()
			var errBuf bytes.Buffer
			codeA = run([]string{"report", "digest", "-A", "--state", stateFile, "--exit-code", "--json"}, &outA, &errBuf)
		}()

		<-firstInFlight
		// Alert X arrives while A is still in flight; start B concurrently.
		mu.Lock()
		alertX = true
		mu.Unlock()

		wg.Add(1)
		go func() {
			defer wg.Done()
			var errBuf bytes.Buffer
			codeB = run([]string{"report", "digest", "-A", "--state", stateFile, "--exit-code", "--json"}, &outB, &errBuf)
		}()

		// Give B a moment to try entering the HTTP handler; with the lock acquired
		// before fetches, B must block until A releases the lock.
		time.Sleep(50 * time.Millisecond)
		mu.Lock()
		callsWhileAHeld := doctorCalls
		mu.Unlock()
		if callsWhileAHeld != 1 {
			close(releaseFirst)
			wg.Wait()
			t.Fatalf("invocation B fetched /api/v1/ci/doctor while A held state lock (calls=%d)", callsWhileAHeld)
		}

		// Release A (which fetched T0 without X); A finishes and writes {} before B
		// fetches T1 (with X) and writes {X}, so A cannot clobber B's {X}.
		close(releaseFirst)
		wg.Wait()

		if codeA != 0 || codeB != 2 {
			t.Fatalf("expected A quiet (0) and B alert X (2), got codeA=%d codeB=%d", codeA, codeB)
		}
		var out3, err3 bytes.Buffer
		code3 := run([]string{"report", "digest", "-A", "--state", stateFile, "--exit-code", "--json"}, &out3, &err3)
		if code3 != 0 {
			t.Fatalf("tick 3 after concurrent invocations must be QUIET (X preserved in state), got code=%d out=%s", code3, out3.String())
		}
	})

	// 4. Requests page-cap truncation (6314.9), server problems 500-cap (6314.9),
	// and shared-repo multi-project pulls totals.open_now deduplication (6314.10).
	t.Run("requests_cap_problems_cap_and_shared_repo_pulls_count", func(t *testing.T) {
		var (
			mu            sync.Mutex
			serveBigReqs  = true
			serve500Probs = true
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			bigReqs := serveBigReqs
			bigProbs := serve500Probs
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/projects":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"id": 1, "key": "P1", "name": "parent", "matched_by": "key"},
					{"id": 2, "key": "P2", "name": "child", "matched_by": "sub-project"},
				})
			case "/api/v1/projects/P1/repos", "/api/v1/projects/P2/repos":
				_ = json.NewEncoder(w).Encode([]map[string]any{{"repo": "Jess/shared"}})
			case "/api/v1/autopilot":
				_ = json.NewEncoder(w).Encode(map[string]any{"meter": map[string]any{"combined_week_percent": 10.0, "combined_pool_count": 1, "combined_week_even": 20.0}})
			case "/api/v1/ci":
				_ = json.NewEncoder(w).Encode(map[string]any{"summary": map[string]any{}})
			case "/api/v1/ci/doctor":
				_ = json.NewEncoder(w).Encode(map[string]any{"verdict": "ok", "findings": []any{}})
			case "/api/v1/pulls":
				// Both P1 and P2 share Jess/shared with the same 10 open PRs (6314.10).
				pulls := make([]map[string]any, 0, 10)
				for i := 1; i <= 10; i++ {
					pulls = append(pulls, map[string]any{
						"repo":   "Jess/shared",
						"number": i,
						"state":  "open",
						"title":  fmt.Sprintf("Shared PR %d", i),
						"ci":     "passed",
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"pulls":  pulls,
					"totals": map[string]any{"open_now": 10},
				})
			case "/api/v1/requests":
				if !bigReqs {
					_ = json.NewEncoder(w).Encode(map[string]any{"requests": []any{}, "total": 0, "next": 0})
					return
				}
				off := 0
				_, _ = fmt.Sscanf(r.URL.Query().Get("offset"), "%d", &off)
				reqs := make([]map[string]any, 0, 50)
				for i := 1; i <= 50; i++ {
					reqs = append(reqs, map[string]any{
						"ref":   fmt.Sprintf("WP:R-%d", off+i),
						"kind":  "todo",
						"title": fmt.Sprintf("req %d", off+i),
					})
				}
				next := off + 50
				if next >= 1050 {
					next = 0
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"requests": reqs,
					"total":    1050,
					"next":     next,
				})
			case "/api/v1/server/problems":
				if !bigProbs {
					_ = json.NewEncoder(w).Encode([]any{})
					return
				}
				probs := make([]map[string]any, 0, digestMaxProblemsCap)
				for i := 1; i <= digestMaxProblemsCap; i++ {
					probs = append(probs, map[string]any{
						"id":      i,
						"source":  "forge sync",
						"message": fmt.Sprintf("prob %d", i),
					})
				}
				_ = json.NewEncoder(w).Encode(probs)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
		t.Setenv("WAYPOINT_SERVER", srv.URL)
		t.Setenv("WAYPOINT_TOKEN", "test-tok")
		stateFile := filepath.Join(t.TempDir(), "cap-state.json")

		// Pre-seed state with item 1025 (past page 20) already seen under scope p1+p2.
		preState := digestStateFile{
			Scopes: map[string]digestScopeState{
				"p1+p2": {Headings: map[string][]string{"requests": {"req:WP:R-1025"}}},
			},
		}
		if err := saveDigestState(stateFile, preState); err != nil {
			t.Fatal(err)
		}

		var out, errBuf bytes.Buffer
		code := run([]string{"report", "digest", "-p", "P1", "--state", stateFile, "--exit-code", "--json"}, &out, &errBuf)
		if code != 2 {
			t.Fatalf("capped requests/problems exit=%d, want 2 (stderr=%q)", code, errBuf.String())
		}
		var res digestResult
		if err := json.Unmarshal(out.Bytes(), &res); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		// 6314.10: shared repo between P1 and P2 must report 10 open PRs, NOT 20.
		if !strings.Contains(res.StatusLine, "PRs: 10 open, 0 CI failed") {
			t.Fatalf("shared repo open PRs double-counted in status_line: %q", res.StatusLine)
		}
		// 6314.9: both requests truncation and 500-problem cap surfaced in Unavailable and status line.
		unavailJoined := strings.Join(res.Unavailable, "; ")
		if !strings.Contains(unavailJoined, "requests (P1) truncated after 20 pages") {
			t.Fatalf("expected requests page-cap warning in unavailable, got %v", res.Unavailable)
		}
		if !strings.Contains(unavailJoined, "server problems hit server cap (500)") || !strings.Contains(res.StatusLine, "problems: 500+ active") {
			t.Fatalf("expected server problems 500-cap warning and 500+ count, got status=%q unavail=%v", res.StatusLine, res.Unavailable)
		}
		// Item 1025 must be preserved in state (not dropped as cleared during partial pagination).
		loaded, err := loadDigestState(stateFile)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(loaded.Scopes["p1+p2"].Headings["requests"], "req:WP:R-1025") {
			t.Fatalf("previously seen req:WP:R-1025 was dropped during truncated pagination")
		}
	})
}

func TestReportDigestAudit6399Fixes(t *testing.T) {
	// 1. All benign StepStopped reasons (including "reviewed") stay QUIET;
	// all 4 actionable StepStopped reasons (loop, no_tmux, unshipped, guard)
	// and StepFailed alert (6399.1).
	t.Run("autopilot_stop_reasons_exhaustive", func(t *testing.T) {
		var (
			mu             sync.Mutex
			autopilotSteps []map[string]any
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/autopilot":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"meter":    map[string]any{"combined_week_percent": 20.0, "combined_pool_count": 1, "combined_week_even": 40.0},
					"projects": []map[string]any{{"project_key": "WP", "steps": autopilotSteps}},
				})
			case "/api/v1/ci":
				_ = json.NewEncoder(w).Encode(map[string]any{"summary": map[string]any{}})
			case "/api/v1/ci/doctor":
				_ = json.NewEncoder(w).Encode(map[string]any{"verdict": "ok", "findings": []any{}})
			case "/api/v1/pulls":
				_ = json.NewEncoder(w).Encode(map[string]any{"pulls": []any{}})
			case "/api/v1/requests":
				_ = json.NewEncoder(w).Encode(map[string]any{"requests": []any{}, "total": 0, "next": 0})
			case "/api/v1/server/problems":
				_ = json.NewEncoder(w).Encode([]any{})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
		t.Setenv("WAYPOINT_SERVER", srv.URL)
		t.Setenv("WAYPOINT_TOKEN", "test-tok")
		stateFile := filepath.Join(t.TempDir(), "stops.json")

		execJSON := func() (int, digestResult) {
			t.Helper()
			var out, errBuf bytes.Buffer
			code := run([]string{"report", "digest", "-A", "--state", stateFile, "--exit-code", "--json"}, &out, &errBuf)
			var res digestResult
			if err := json.Unmarshal(out.Bytes(), &res); err != nil {
				t.Fatalf("unmarshal digest JSON (code=%d stderr=%q): %v\n%s", code, errBuf.String(), err, out.String())
			}
			return code, res
		}

		benign := []string{"", "yours", "off", "working", "kept", "ended", "cleared", "left", "stopped", "done", "shipped", "prompted", "reviewed"}
		mu.Lock()
		for i, reason := range benign {
			autopilotSteps = append(autopilotSteps, map[string]any{
				"id":     10 + i,
				"state":  "stopped",
				"reason": reason,
				"detail": "routine stop: " + reason,
				"done":   map[string]any{"key": fmt.Sprintf("WP-%d", 10+i)},
			})
		}
		mu.Unlock()

		code, res := execJSON()
		if code != 0 || !res.Quiet || res.ActionableCount != 0 {
			t.Fatalf("all routine StepStopped reasons (incl. reviewed) must be QUIET, got code=%d res=%+v", code, res)
		}

		// Every abnormal stop reason + StepFailed must alert.
		mu.Lock()
		for i, tc := range []struct {
			state, reason string
		}{
			{"stopped", "loop"},
			{"stopped", "no_tmux"},
			{"stopped", "unshipped"},
			{"stopped", "guard"},
			{"failed", "job"},
		} {
			autopilotSteps = append(autopilotSteps, map[string]any{
				"id":     100 + i,
				"state":  tc.state,
				"reason": tc.reason,
				"detail": "actionable: " + tc.reason,
				"done":   map[string]any{"key": fmt.Sprintf("WP-%d", 100+i)},
			})
		}
		mu.Unlock()

		code, res = execJSON()
		if code != 2 || res.Quiet || res.ActionableCount != 5 {
			t.Fatalf("expected 5 actionable steps (loop, no_tmux, unshipped, guard, failed), got code=%d res=%+v", code, res)
		}
	})

	// 2. Stable PR==0 delta keys for gateway_audit_stalled, near_limit, doctor_partial,
	// and quota_paused (both with and without server-supplied "key") (6399.2),
	// AND non-colliding pool alerts for distinct numbered runners and versioned runs-on labels (6399.3).
	t.Run("stable_gateway_keys_and_non_colliding_pool_alerts", func(t *testing.T) {
		for _, withServerKeys := range []bool{false, true} {
			name := "fallback_without_server_key"
			if withServerKeys {
				name = "with_server_key"
			}
			t.Run(name, func(t *testing.T) {
				var (
					mu             sync.Mutex
					doctorFindings []map[string]any
					quotaPaused    string
					guardRule      string
				)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case "/api/v1/autopilot":
						meter := map[string]any{
							"combined_week_percent": 30.0,
							"combined_pool_count":   1,
							"combined_week_even":    40.0,
						}
						if quotaPaused != "" {
							meter["paused_because"] = quotaPaused
						}
						if guardRule != "" {
							meter["guard_hold"] = map[string]any{"rule": guardRule}
						}
						_ = json.NewEncoder(w).Encode(map[string]any{"meter": meter, "projects": []any{}})
					case "/api/v1/ci":
						_ = json.NewEncoder(w).Encode(map[string]any{"summary": map[string]any{}})
					case "/api/v1/ci/doctor":
						_ = json.NewEncoder(w).Encode(map[string]any{"verdict": "problem", "findings": doctorFindings})
					case "/api/v1/pulls":
						_ = json.NewEncoder(w).Encode(map[string]any{"pulls": []any{}})
					case "/api/v1/requests":
						_ = json.NewEncoder(w).Encode(map[string]any{"requests": []any{}, "total": 0, "next": 0})
					case "/api/v1/server/problems":
						_ = json.NewEncoder(w).Encode([]any{})
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()

				t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
				t.Setenv("WAYPOINT_SERVER", srv.URL)
				t.Setenv("WAYPOINT_TOKEN", "test-tok")
				stateFile := filepath.Join(t.TempDir(), "doctor.json")

				makeFinding := func(level, kind, repo, title, key string) map[string]any {
					m := map[string]any{
						"level": level,
						"kind":  kind,
						"repo":  repo,
						"pr":    0,
						"title": title,
					}
					if withServerKeys {
						m["key"] = key
					}
					return m
				}

				execJSON := func() (int, digestResult) {
					t.Helper()
					var out, errBuf bytes.Buffer
					code := run([]string{"report", "digest", "-A", "--state", stateFile, "--exit-code", "--json"}, &out, &errBuf)
					var res digestResult
					if err := json.Unmarshal(out.Bytes(), &res); err != nil {
						t.Fatalf("unmarshal digest JSON (code=%d stderr=%q): %v\n%s", code, errBuf.String(), err, out.String())
					}
					return code, res
				}

				// Tick 1: gateway_audit_stalled + near_limit + runner1 disk fault + ubuntu-22.04 missing label + week quota pause.
				mu.Lock()
				doctorFindings = []map[string]any{
					makeFinding("problem", "gateway_audit_stalled", "", "Gateway audit queue unhealthy: 1 wedged gateway audit job, 1 waiting (oldest 20m)", "gateway_audit_stalled"),
					makeFinding("problem", "near_limit", "Jess/waypoint", "internal/core in backend (full tier) runs close to go test's -timeout of 30m", "near_limit:jess/waypoint:internal/core in backend (full tier)"),
					makeFinding("problem", "pool", "", "Runner runner1: 1 job failed in the last 2 hours because it ran out of disk space", "fault:runner1:disk"),
					makeFinding("problem", "pool", "", "1 job asks for runs-on ubuntu-22.04, which no runner offers", "no_runner:ubuntu-22.04"),
				}
				quotaPaused = "the week's quota is at 80%, 15 points ahead of an even pace (65% since the allowance reset at Dec 20 00:00 UTC; the limit is 10 ahead)"
				mu.Unlock()

				code, res := execJSON()
				if code != 2 || res.Quiet || res.ActionableCount != 5 {
					t.Fatalf("tick 1 want 5 actionable items (4 doctor + 1 quota_paused), got code=%d res=%+v", code, res)
				}

				// Tick 2: counts/plurals/clauses/dates mutate on the SAME ongoing incidents -> MUST stay QUIET!
				mu.Lock()
				doctorFindings = []map[string]any{
					makeFinding("problem", "gateway_audit_stalled", "", "Gateway audit queue unhealthy: 2 wedged gateway audit jobs, 1 waiting (oldest 25m)", "gateway_audit_stalled"),
					makeFinding("problem", "near_limit", "Jess/waypoint", "internal/core in backend (full tier) ran into go test's -timeout of 30m 2 times today", "near_limit:jess/waypoint:internal/core in backend (full tier)"),
					makeFinding("problem", "pool", "", "Runner runner1: 3 jobs failed in the last 2 hours because it ran out of disk space", "fault:runner1:disk"),
					makeFinding("problem", "pool", "", "4 jobs ask for runs-on ubuntu-22.04, which no runner offers", "no_runner:ubuntu-22.04"),
				}
				quotaPaused = "the week's quota is at 82%, 17 points ahead of an even pace (65% since the allowance reset at Jan 2 00:00 UTC; the limit is 10 ahead)"
				mu.Unlock()

				code, res = execJSON()
				if code != 0 || !res.Quiet || res.ActionableCount != 0 {
					t.Fatalf("tick 2 unchanged ongoing incidents must be QUIET, got code=%d res=%+v", code, res)
				}

				// Tick 3: gateway_audit_stalled drops optional waiting clause -> still QUIET!
				// Simultaneously, runner2 fails and ubuntu-24.04 has no runner -> MUST alert BOTH new items (6399.3)!
				mu.Lock()
				doctorFindings = []map[string]any{
					makeFinding("problem", "gateway_audit_stalled", "", "Gateway audit queue unhealthy: 2 wedged gateway audit jobs", "gateway_audit_stalled"),
					makeFinding("problem", "near_limit", "Jess/waypoint", "internal/core in backend (full tier) ran into go test's -timeout of 30m 3 times today", "near_limit:jess/waypoint:internal/core in backend (full tier)"),
					makeFinding("problem", "pool", "", "Runner runner1: 3 jobs failed in the last 2 hours because it ran out of disk space", "fault:runner1:disk"),
					makeFinding("problem", "pool", "", "Runner runner2: 1 job failed in the last 2 hours because it ran out of disk space", "fault:runner2:disk"),
					makeFinding("problem", "pool", "", "1 job asks for runs-on ubuntu-22.04, which no runner offers", "no_runner:ubuntu-22.04"),
					makeFinding("problem", "pool", "", "1 job asks for runs-on ubuntu-24.04, which no runner offers", "no_runner:ubuntu-24.04"),
				}
				mu.Unlock()

				code, res = execJSON()
				if code != 2 || res.Quiet || res.ActionableCount != 2 {
					t.Fatalf("tick 3 must alert exactly 2 new items (runner2 + ubuntu-24.04) without re-alerting gateway_audit_stalled, got code=%d res=%+v", code, res)
				}

				// Tick 4: switching from week quota pause to quota_guard burst -> alerts;
				// switching quota_guard burst -> pace -> alerts again.
				mu.Lock()
				quotaPaused = "the quota guard holds automation back: automation spent $90 in the last hour, over the guard's $50 line for an hour (the line you set)"
				guardRule = "burst"
				mu.Unlock()
				code, res = execJSON()
				if code != 2 || res.Quiet || res.ActionableCount != 1 {
					t.Fatalf("tick 4 guard burst pause must alert, got code=%d res=%+v", code, res)
				}

				mu.Lock()
				quotaPaused = "the quota guard holds automation back: the week's quota rose 6 points since Dec 25 12:00 UTC while your autopilot limits held automation back (the week's quota is at 80%)"
				guardRule = "pace"
				mu.Unlock()
				code, res = execJSON()
				if code != 2 || res.Quiet || res.ActionableCount != 1 {
					t.Fatalf("tick 5 guard rule change burst->pace must alert, got code=%d res=%+v", code, res)
				}
			})
		}
	})

	// 3. Direct regression check on normalizeDigestTitle: preserves digits inside
	// identifiers while normalizing volatile counts, durations, sizes, currency, and timestamps.
	t.Run("normalize_preserves_identifiers", func(t *testing.T) {
		if a, b := normalizeDigestTitle("Runner runner1: 1 job failed"), normalizeDigestTitle("Runner runner2: 1 job failed"); a == b {
			t.Fatalf("normalizeDigestTitle collided distinct runners: %q == %q", a, b)
		}
		if a, b := normalizeDigestTitle("1 job asks for runs-on ubuntu-22.04"), normalizeDigestTitle("1 job asks for runs-on ubuntu-24.04"); a == b {
			t.Fatalf("normalizeDigestTitle collided distinct labels: %q == %q", a, b)
		}
		if a, b := normalizeDigestTitle("CI host build-1 failed #50"), normalizeDigestTitle("CI host build-2 failed #51"); a == b {
			t.Fatalf("normalizeDigestTitle collided distinct hosts/PRs: %q == %q", a, b)
		}
		if a, b := normalizeDigestTitle("1 wedged gateway audit job (oldest 20m, 512 MiB)"), normalizeDigestTitle("3 wedged gateway audit jobs (oldest 1h05m, 2.5 GiB)"); a != b {
			t.Fatalf("normalizeDigestTitle failed to normalize volatile counters/durations/sizes: %q != %q", a, b)
		}
	})
}
