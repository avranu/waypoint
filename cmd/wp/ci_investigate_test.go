package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCIInvestigateValidationErrors(t *testing.T) {
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	for name, args := range map[string][]string{
		"conflicting modes":         {"ci", "investigate", "--run", "--status"},
		"fresh with cross-verify":   {"ci", "investigate", "--cross-verify-only", "--fresh"},
		"dashboard with status":     {"ci", "investigate", "--status", "--dashboard"},
		"negative limit":            {"ci", "investigate", "--limit", "-1"},
		"invalid sandbox":           {"ci", "investigate", "--sandbox", "podman"},
		"host without unsafe flag":  {"ci", "investigate", "--sandbox", "host"},
		"bad dashboard port":        {"ci", "investigate", "--dashboard-port", "70000"},
		"unexpected positional":     {"ci", "investigate", "extra"},
		"triage conflicting modes":  {"request", "triage", "--apply-actions", "--run"},
		"triage host without allow": {"request", "triage", "--sandbox", "host"},
	} {
		var out, errOut bytes.Buffer
		code := run(args, &out, &errOut)
		if code != 2 {
			t.Errorf("%s: got exit %d, want 2 (stdout=%q stderr=%q)", name, code, out.String(), errOut.String())
		}
	}
}

func TestCIInvestigateNativeRoutingAndEnvForwarding(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("WAYPOINT_CONFIG_DIR", cfgDir)
	t.Setenv("WAYPOINT_SERVER", "https://wp.example.test")
	t.Setenv("WAYPOINT_TOKEN", "tok-abc")

	origOrigin := ciInvestigateOrigin
	origHook := verifyLoopRunHook
	t.Cleanup(func() {
		ciInvestigateOrigin = origOrigin
		verifyLoopRunHook = origHook
	})

	ciInvestigateOrigin = func(string) string { return "acme/app" }

	var gotReq verifyLoopRunRequest
	verifyLoopRunHook = func(_ context.Context, req verifyLoopRunRequest) error {
		gotReq = req
		return nil
	}

	// Default invocation: Stage 0 only on detected checkout repo.
	var out, errOut bytes.Buffer
	if code := run([]string{"ci", "investigate"}, &out, &errOut); code != 0 {
		t.Fatalf("default run exit=%d stderr=%q", code, errOut.String())
	}
	if gotReq.Adapter.Name() != "pr-fleet" || gotReq.Mode != "stage0-only" {
		t.Fatalf("got adapter=%q mode=%q", gotReq.Adapter.Name(), gotReq.Mode)
	}
	if !slices.Equal(gotReq.Config.AdapterOpts.Repos, []string{"acme/app"}) {
		t.Fatalf("default repos=%v, want [acme/app]", gotReq.Config.AdapterOpts.Repos)
	}
	if !slices.Contains(gotReq.Config.Env, "WAYPOINT_SERVER=https://wp.example.test") ||
		!slices.Contains(gotReq.Config.Env, "WAYPOINT_TOKEN=tok-abc") ||
		!slices.Contains(gotReq.Config.Env, "WAYPOINT_CONFIG_DIR="+cfgDir) ||
		!slices.Contains(gotReq.Config.Env, "WP_CI_INVESTIGATE=1") {
		t.Fatalf("expected server/token/config/marker in env, got %v", gotReq.Config.Env)
	}
	for _, a := range gotReq.DetachArgs {
		if strings.Contains(a, "tok-abc") {
			t.Fatalf("token leaked into detach args: %v", gotReq.DetachArgs)
		}
	}

	// Full Qwen4 run with multiple flags + --dashboard attached.
	out.Reset()
	errOut.Reset()
	if code := run([]string{
		"ci", "investigate",
		"--run", "--repo", "acme/app", "--repo", "acme/tools,robin/juno",
		"--limit", "8", "--fresh", "--detach", "--deep", "--no-fetch",
		"--dashboard", "--dashboard-host", "0.0.0.0", "--dashboard-port", "21581",
		"--allow-go-fallback",
	}, &out, &errOut); code != 0 {
		t.Fatalf("full run exit=%d stderr=%q", code, errOut.String())
	}
	if gotReq.Mode != "run" || !gotReq.AttachDashboard || !gotReq.Fresh || !gotReq.Detach {
		t.Fatalf("unexpected run flags: %+v", gotReq)
	}
	if !slices.Equal(gotReq.Config.AdapterOpts.Repos, []string{"acme/app", "acme/tools", "robin/juno"}) {
		t.Fatalf("repos=%v", gotReq.Config.AdapterOpts.Repos)
	}
	if gotReq.Config.Limit != 8 || !gotReq.Config.AdapterOpts.Deep || !gotReq.Config.AdapterOpts.NoFetch || !gotReq.Config.AllowGoFallback {
		t.Fatalf("unexpected config opts: %+v", gotReq.Config)
	}
	if gotReq.Config.DashboardHost != "0.0.0.0" || gotReq.Config.DashboardPort != 21581 {
		t.Fatalf("dashboard=%s:%d", gotReq.Config.DashboardHost, gotReq.Config.DashboardPort)
	}

	// Standalone --dashboard maps to dashboard mode and falls back to --all when outside git repo.
	ciInvestigateOrigin = func(string) string { return "" }
	out.Reset()
	errOut.Reset()
	if code := run([]string{"ci", "investigate", "--dashboard"}, &out, &errOut); code != 0 {
		t.Fatalf("standalone dashboard exit=%d stderr=%q", code, errOut.String())
	}
	if gotReq.Mode != "dashboard" || gotReq.AttachDashboard || !gotReq.Config.AdapterOpts.AllRepos {
		t.Fatalf("unexpected standalone dashboard req: mode=%q attach=%v all=%v", gotReq.Mode, gotReq.AttachDashboard, gotReq.Config.AdapterOpts.AllRepos)
	}

	// Native `wp request triage --apply-actions --deterministic-only` sets DryRun=false and IncludeVerified=false.
	out.Reset()
	errOut.Reset()
	if code := run([]string{"request", "triage", "--apply-actions", "--deterministic-only", "--limit", "5"}, &out, &errOut); code != 0 {
		t.Fatalf("request triage apply exit=%d stderr=%q", code, errOut.String())
	}
	if gotReq.Adapter.Name() != "waypoint-requests" || gotReq.Mode != "apply" || gotReq.Config.DryRun || !gotReq.IncludeDeterministic || gotReq.IncludeVerified || gotReq.Config.Limit != 5 {
		t.Fatalf("unexpected request triage apply req: %+v", gotReq)
	}
}

func TestCIInvestigateAndRequestTriageNativeStatusAndDetach(t *testing.T) {
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())

	// Native `wp ci investigate --status --state-dir <tmp>` runs with ZERO Node.js dependency.
	prStateDir := t.TempDir()
	var out, errOut bytes.Buffer
	if code := run([]string{"ci", "investigate", "--status", "--state-dir", prStateDir}, &out, &errOut); code != 0 {
		t.Fatalf("wp ci investigate --status exit=%d stdout=%q stderr=%q", code, out.String(), errOut.String())
	}
	var parsed struct {
		Adapter string `json:"adapter"`
		Status  string `json:"status"`
	}
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("expected valid status JSON, got %q (%v)", out.String(), err)
	}
	if parsed.Adapter != "pr-fleet" || parsed.Status != "idle" {
		t.Fatalf("got %+v, want pr-fleet/idle", parsed)
	}

	// Native `wp request triage --status --state-dir <tmp>`.
	reqStateDir := t.TempDir()
	out.Reset()
	errOut.Reset()
	if code := run([]string{"request", "triage", "--status", "--state-dir", reqStateDir}, &out, &errOut); code != 0 {
		t.Fatalf("wp request triage --status exit=%d stdout=%q stderr=%q", code, out.String(), errOut.String())
	}
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil || parsed.Adapter != "waypoint-requests" {
		t.Fatalf("expected waypoint-requests status JSON, got %q (%v)", out.String(), err)
	}

	// Native --detach with --fresh cleans stale files before spawning child and prints JSON.
	detachDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(detachDir, "REPORT.md"), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	origDetach := verifyLoopDetachHook
	t.Cleanup(func() { verifyLoopDetachHook = origDetach })
	var gotChildArgs []string
	verifyLoopDetachHook = func(_ string, args, _ []string, _ string) (int, error) {
		gotChildArgs = slices.Clone(args)
		return 42424, nil
	}
	out.Reset()
	errOut.Reset()
	if code := run([]string{"ci", "investigate", "--stage0-only", "--fresh", "--detach", "--state-dir", detachDir}, &out, &errOut); code != 0 {
		t.Fatalf("detach exit=%d stdout=%q stderr=%q", code, out.String(), errOut.String())
	}
	if _, err := os.Stat(filepath.Join(detachDir, "REPORT.md")); err == nil {
		t.Fatal("expected stale REPORT.md to be cleaned by --fresh before detach")
	}
	if slices.Contains(gotChildArgs, "--detach") || slices.Contains(gotChildArgs, "--fresh") {
		t.Fatalf("child args must strip --detach and --fresh: %v", gotChildArgs)
	}
	var detachOut struct {
		Detached      bool   `json:"detached"`
		PID           int    `json:"pid"`
		Adapter       string `json:"adapter"`
		StatusCommand string `json:"statusCommand"`
	}
	if err := json.Unmarshal(out.Bytes(), &detachOut); err != nil {
		t.Fatalf("bad detach JSON %q: %v", out.String(), err)
	}
	if !detachOut.Detached || detachOut.PID != 42424 || detachOut.Adapter != "pr-fleet" || !strings.Contains(detachOut.StatusCommand, "wp ci investigate") {
		t.Fatalf("unexpected detach JSON: %+v", detachOut)
	}
}
