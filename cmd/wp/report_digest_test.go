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
	doctorBN = map[string]any{"kind": "line", "repo": "Robin/waypoint", "base": "main", "summary": "Robin/waypoint's merge line: 2 to merge"}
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
			"repo":  "Robin/waypoint",
			"pr":    901,
			"title": "Robin/waypoint#901 is a green unarmed draft (idle 3h)",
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
		map[string]any{"level": "problem", "kind": "main_red", "repo": "Robin/waypoint", "title": "Robin/waypoint main failed"},
		map[string]any{"level": "problem", "kind": "near_limit", "repo": "Robin/waypoint", "title": "job A near limit"},
		map[string]any{"level": "problem", "kind": "near_limit", "repo": "Robin/waypoint", "title": "job B near limit"},
		map[string]any{"level": "problem", "kind": "pr_churn", "repo": "Robin/waypoint", "pr": 897, "title": "Robin/waypoint#897 churn"},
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
			// Shared repo Robin/shared is attached to WP (even though /ci attributes it to OPEN first).
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"repo": "Robin/waypoint"},
				{"repo": "Robin/shared"},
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
					{"repo": "Robin/waypoint", "project": "WP"},
					{"repo": "Robin/shared", "project": "OPEN"},
					{"repo": "Robin/openllms", "project": "OPEN"},
				},
			})
		case "/api/v1/ci/doctor":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"verdict":    "problem",
				"bottleneck": map[string]any{"kind": "stalled", "repo": "Robin/openllms", "base": "main", "summary": "openllms stalled"},
				"findings": []map[string]any{
					{"level": "problem", "kind": "main_red", "repo": "Robin/openllms", "title": "Robin/openllms main failed"},
					{"level": "problem", "kind": "main_red", "repo": "Robin/shared", "title": "Robin/shared main failed"},
					{"level": "warn", "kind": "green_unarmed_draft", "repo": "Robin/waypoint", "pr": 77, "title": "Robin/waypoint#77 green draft"},
				},
			})
		case "/api/v1/pulls":
			pulls := make([]map[string]any, 0, pullsCount)
			for i := 1; i <= pullsCount; i++ {
				pulls = append(pulls, map[string]any{
					"repo":   "Robin/empty",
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

	// 1. -p WP must exclude Robin/openllms doctor bottleneck/findings and OPEN autopilot stops,
	// while STILL catching shared repo Robin/shared via /api/v1/projects/WP/repos.
	var out, errBuf bytes.Buffer
	code := run([]string{"report", "digest", "-p", "WP", "--json"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("scoped digest exit=%d, stderr=%q", code, errBuf.String())
	}
	if strings.Contains(out.String(), "openllms") || strings.Contains(out.String(), "other project") {
		t.Fatalf("-p WP leaked OPEN project items:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "Robin/waypoint#77") || !strings.Contains(out.String(), "Robin/shared main failed") {
		t.Fatalf("-p WP missing WP or shared-repo finding:\n%s", out.String())
	}

	// 2. -p EMPTY (project with zero repos in CI/pulls) must NOT fail open to Robin/openllms or Robin/waypoint.
	out.Reset()
	errBuf.Reset()
	code = run([]string{"report", "digest", "-p", "EMPTY", "--json"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("empty-repo scoped digest exit=%d, stderr=%q", code, errBuf.String())
	}
	if strings.Contains(out.String(), "openllms") || strings.Contains(out.String(), "Robin/waypoint") {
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
