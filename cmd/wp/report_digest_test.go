package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestReportDigestDeltaOverflowAndEscalation(t *testing.T) {
	var (
		mu              sync.Mutex
		doctorFindings  []map[string]any
		serverProblems  []map[string]any
		problemsStatus  = http.StatusOK
		doctorStatus    = http.StatusOK
		sawProblemsAll1 bool
	)

	// Start with 5 active server problems to prove --cap 2 records ALL 5 as seen
	// so warm tick 2 is QUIET (zero 13-tick historical drip, unlike snapshot.py).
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
			_ = json.NewEncoder(w).Encode(map[string]any{
				"meter": map[string]any{
					"combined_week_percent": 32.0,
					"combined_pool_count":   3,
					"combined_week_even":    50.0,
				},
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
				"verdict":  "ok",
				"findings": doctorFindings,
			})
		case "/api/v1/pulls":
			_ = json.NewEncoder(w).Encode(map[string]any{"pulls": []any{}})
		case "/api/v1/requests":
			_ = json.NewEncoder(w).Encode(map[string]any{"requests": []any{}})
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

	// 1. Cold run: displays 2 of 5 problems (+ overflow note), exits 2.
	code, out, errOut := execDigest()
	if code != 2 {
		t.Fatalf("cold run exit=%d, want 2 (stdout=%q stderr=%q)", code, out, errOut)
	}
	if !strings.Contains(out, "and 3 more (recorded as seen") {
		t.Fatalf("cold run missing overflow seen message:\n%s", out)
	}
	if sawProblemsAll1 {
		t.Fatal("wp report digest must NOT pass all=1 to /api/v1/server/problems")
	}

	// 2. Warm run with no changes: MUST be QUIET and exit 0 (overflow did NOT drip!).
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

	// 4. High-judgment delta (main_red): exits 2, EscalateRecommended=true with doctor:main_red.
	mu.Lock()
	doctorFindings = append(doctorFindings, map[string]any{
		"level": "problem",
		"kind":  "main_red",
		"repo":  "Jess/waypoint",
		"title": "Jess/waypoint main's latest push run #50 ended failure 1h ago",
		"next":  "wp ci log --repo Jess/waypoint --run 50",
	})
	mu.Unlock()

	code, out, errOut = execDigest("--json")
	if code != 2 {
		t.Fatalf("main_red run exit=%d, want 2 (stderr=%q)", code, errOut)
	}
	res = digestResult{}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("unmarshal digest JSON: %v\n%s", err, out)
	}
	if !res.EscalateRecommended || !strings.Contains(strings.Join(res.EscalationReasons, ","), "doctor:main_red") {
		t.Fatalf("main_red should recommend escalation with doctor:main_red, got escalate=%v reasons=%v", res.EscalateRecommended, res.EscalationReasons)
	}

	// 5. Outage (500 on ci/doctor): MUST NOT report Quiet=true and MUST preserve previous seen set.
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

	// 6. Recovery + non-admin 403 on server/problems: previously-seen doctor items stay seen -> QUIET (exit 0).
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
}
