package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestAlignmentCLICommands(t *testing.T) {
	var lastMethod, lastPath string
	var lastBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastMethod = r.Method
		lastPath = r.URL.Path
		lastBody = nil
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&lastBody)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/usage/alignment":
			_ = json.NewEncoder(w).Encode(core.AlignmentReport{
				TotalRuns:          3,
				ShadowFlags:        1,
				NudgedRuns:         2,
				FlaggedWithSession: 2,
				RepeatedCount:      1,
				RepeatRate:         0.5,
				FeedbackMissed:     1,
			})
		case "GET /api/v1/ai/alignment/settings":
			_ = json.NewEncoder(w).Encode(core.DefaultAlignmentSettings())
		case "PUT /api/v1/ai/alignment/settings":
			cfg := core.DefaultAlignmentSettings()
			cfg.Mode = "shadow"
			_ = json.NewEncoder(w).Encode(cfg)
		case "POST /api/v1/ai/alignment-drill":
			_ = json.NewEncoder(w).Encode(core.AlignmentDrillRun{
				Backend:         "fake-s1",
				Model:           "m1",
				Stage1Threshold: 0.65,
				NudgeConfidence: 0.70,
				TotalCases:      12,
				TruePositives:   6,
				TrueNegatives:   6,
			})
		case "POST /api/v1/usage/alignment/42/feedback":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "test-tok")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	runWP := func(args ...string) string {
		t.Helper()
		var out, errBuf bytes.Buffer
		if code := run(args, &out, &errBuf); code != 0 {
			t.Fatalf("wp %v failed (%d): %s", args, code, errBuf.String())
		}
		return out.String()
	}

	// Missed-only feedback must print precision=n/a, not 0.0%.
	rep := runWP("alignment", "report", "--days", "7")
	if !strings.Contains(rep, "precision=n/a") || !strings.Contains(rep, "50.0%") {
		t.Fatalf("unexpected report output:\n%s", rep)
	}

	setOut := runWP("alignment", "set", "--mode", "shadow")
	if lastMethod != "PUT" || lastPath != "/api/v1/ai/alignment/settings" || lastBody["mode"] != "shadow" || !strings.Contains(setOut, "mode=shadow") {
		t.Fatalf("unexpected set: method=%s path=%s body=%v out=%s", lastMethod, lastPath, lastBody, setOut)
	}

	drillOut := runWP("alignment", "drill")
	if lastMethod != "POST" || lastPath != "/api/v1/ai/alignment-drill" || !strings.Contains(drillOut, "TP=6 FP=0 TN=6 FN=0") {
		t.Fatalf("unexpected drill output:\n%s", drillOut)
	}

	fbOut := runWP("alignment", "feedback", "42", "helpful", "-m", "good catch")
	if lastMethod != "POST" || lastPath != "/api/v1/usage/alignment/42/feedback" || !strings.Contains(fbOut, "#42") {
		t.Fatalf("unexpected feedback output:\n%s", fbOut)
	}

	// Global flags like --json alone must not bypass the setting-flag guard.
	lastMethod, lastPath = "", ""
	var out, errBuf bytes.Buffer
	if code := run([]string{"alignment", "set", "--json"}, &out, &errBuf); code != 2 {
		t.Fatalf("wp alignment set --json exited %d (stderr=%q), want exit 2", code, errBuf.String())
	}
	if lastMethod != "" || lastPath != "" {
		t.Fatalf("wp alignment set --json sent unexpected request %s %s", lastMethod, lastPath)
	}
}
