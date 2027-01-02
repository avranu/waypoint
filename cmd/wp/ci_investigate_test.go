package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestCIInvestigateValidationErrors(t *testing.T) {
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	for name, args := range map[string][]string{
		"conflicting modes":        {"ci", "investigate", "--run", "--status"},
		"fresh with cross-verify":  {"ci", "investigate", "--cross-verify-only", "--fresh"},
		"fresh with dashboard":     {"ci", "investigate", "--dashboard", "--fresh"},
		"fresh with status":        {"ci", "investigate", "--status", "--fresh"},
		"negative limit":           {"ci", "investigate", "--limit", "-1"},
		"invalid sandbox":          {"ci", "investigate", "--sandbox", "podman"},
		"host without unsafe flag": {"ci", "investigate", "--sandbox", "host"},
		"bad dashboard port":       {"ci", "investigate", "--dashboard-port", "70000"},
		"unexpected positional":    {"ci", "investigate", "extra"},
	} {
		var out, errOut bytes.Buffer
		code := run(args, &out, &errOut)
		if code != 2 {
			t.Errorf("%s: got exit %d, want 2 (stdout=%q stderr=%q)", name, code, out.String(), errOut.String())
		}
		if !strings.Contains(errOut.String(), "wp ci investigate") {
			t.Errorf("%s: stderr %q does not mention wp ci investigate", name, errOut.String())
		}
	}
}

func TestCIInvestigateArgvAndEnvForwarding(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("WAYPOINT_CONFIG_DIR", cfgDir)
	t.Setenv("WAYPOINT_SERVER", "https://wp.example.test")
	t.Setenv("WAYPOINT_TOKEN", "tok-abc")

	fakeRuntime := t.TempDir()
	if err := os.MkdirAll(filepath.Join(fakeRuntime, "adapters"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeRuntime, "cli.mjs"), []byte("// cli\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeRuntime, "adapters", "pr-fleet.mjs"), []byte("// adapter\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WAYPOINT_VERIFY_LOOP_DIR", fakeRuntime)

	origLook := ciInvestigateLookPath
	origOrigin := ciInvestigateOrigin
	origRun := ciInvestigateRun
	t.Cleanup(func() {
		ciInvestigateLookPath = origLook
		ciInvestigateOrigin = origOrigin
		ciInvestigateRun = origRun
	})

	ciInvestigateLookPath = func(file string) (string, error) { return "/usr/bin/node", nil }
	ciInvestigateOrigin = func(string) string { return "Robin/waypoint" }

	var gotNode string
	var gotArgv, gotEnv []string
	ciInvestigateRun = func(nodeBin string, argv, env []string, stdout, stderr io.Writer) error {
		gotNode = nodeBin
		gotArgv = slices.Clone(argv)
		gotEnv = slices.Clone(env)
		return nil
	}

	// Default invocation: Stage 0 only on detected checkout repo.
	var out, errOut bytes.Buffer
	if code := run([]string{"ci", "investigate"}, &out, &errOut); code != 0 {
		t.Fatalf("default run exit=%d stderr=%q", code, errOut.String())
	}
	if gotNode != "/usr/bin/node" {
		t.Fatalf("node=%q, want /usr/bin/node", gotNode)
	}
	wantDefault := []string{
		filepath.Join(fakeRuntime, "cli.mjs"),
		"--adapter", "pr-fleet",
		"--stage0-only",
		"--repo", "Robin/waypoint",
	}
	if !slices.Equal(gotArgv, wantDefault) {
		t.Fatalf("default argv=%v, want %v", gotArgv, wantDefault)
	}
	if !slices.Contains(gotEnv, "WAYPOINT_SERVER=https://wp.example.test") ||
		!slices.Contains(gotEnv, "WAYPOINT_TOKEN=tok-abc") ||
		!slices.Contains(gotEnv, "WAYPOINT_CONFIG_DIR="+cfgDir) ||
		!slices.Contains(gotEnv, "WP_CI_INVESTIGATE=1") {
		t.Fatalf("expected server/token/config/marker in env, got %v", gotEnv)
	}
	for _, a := range gotArgv {
		if strings.Contains(a, "tok-abc") {
			t.Fatalf("token leaked into argv: %v", gotArgv)
		}
	}

	// Full Qwen4 run with multiple flags + --dashboard attached.
	out.Reset()
	errOut.Reset()
	if code := run([]string{
		"ci", "investigate",
		"--run", "--repo", "Robin/waypoint", "--repo", "Robin/openllms,Robin/app",
		"--limit", "8", "--fresh", "--detach", "--deep", "--no-fetch",
		"--dashboard", "--dashboard-host", "0.0.0.0", "--dashboard-port", "21581",
		"--allow-go-fallback",
	}, &out, &errOut); code != 0 {
		t.Fatalf("full run exit=%d stderr=%q", code, errOut.String())
	}
	wantFull := []string{
		filepath.Join(fakeRuntime, "cli.mjs"),
		"--adapter", "pr-fleet",
		"--run",
		"--repo", "Robin/waypoint,Robin/openllms,Robin/app",
		"--limit", "8",
		"--fresh",
		"--detach",
		"--deep",
		"--no-fetch",
		"--allow-go-fallback",
		"--dashboard",
		"--host", "0.0.0.0",
		"--port", "21581",
	}
	if !slices.Equal(gotArgv, wantFull) {
		t.Fatalf("full argv=%v\nwant %v", gotArgv, wantFull)
	}

	// Standalone --dashboard maps to --dashboard-only and falls back to --all when outside git repo.
	ciInvestigateOrigin = func(string) string { return "" }
	out.Reset()
	errOut.Reset()
	if code := run([]string{"ci", "investigate", "--dashboard"}, &out, &errOut); code != 0 {
		t.Fatalf("standalone dashboard exit=%d stderr=%q", code, errOut.String())
	}
	wantDash := []string{
		filepath.Join(fakeRuntime, "cli.mjs"),
		"--adapter", "pr-fleet",
		"--dashboard-only",
		"--all",
	}
	if !slices.Equal(gotArgv, wantDash) {
		t.Fatalf("dashboard argv=%v, want %v", gotArgv, wantDash)
	}

	// c13304/7660.5: --state-dir MUST preserve checkout-repo scope on execution modes (--stage0-only, --run),
	// while read-only --status --state-dir does not inject --repo.
	ciInvestigateOrigin = func(string) string { return "Robin/waypoint" }
	out.Reset()
	errOut.Reset()
	if code := run([]string{"ci", "investigate", "--state-dir", "/tmp/custom-state"}, &out, &errOut); code != 0 {
		t.Fatalf("state-dir stage0 exit=%d stderr=%q", code, errOut.String())
	}
	wantStateDirStage0 := []string{
		filepath.Join(fakeRuntime, "cli.mjs"),
		"--adapter", "pr-fleet",
		"--stage0-only",
		"--repo", "Robin/waypoint",
		"--state-dir", "/tmp/custom-state",
	}
	if !slices.Equal(gotArgv, wantStateDirStage0) {
		t.Fatalf("state-dir stage0 argv=%v, want %v", gotArgv, wantStateDirStage0)
	}

	out.Reset()
	errOut.Reset()
	if code := run([]string{"ci", "investigate", "--status", "--state-dir", "/tmp/custom-state"}, &out, &errOut); code != 0 {
		t.Fatalf("state-dir status exit=%d stderr=%q", code, errOut.String())
	}
	wantStateDirStatus := []string{
		filepath.Join(fakeRuntime, "cli.mjs"),
		"--adapter", "pr-fleet",
		"--status",
		"--state-dir", "/tmp/custom-state",
	}
	if !slices.Equal(gotArgv, wantStateDirStatus) {
		t.Fatalf("state-dir status argv=%v, want %v", gotArgv, wantStateDirStatus)
	}

	// Missing node binary returns a crisp error.
	ciInvestigateLookPath = func(string) (string, error) { return "", errors.New("not found") }
	out.Reset()
	errOut.Reset()
	if code := run([]string{"ci", "investigate"}, &out, &errOut); code == 0 || !strings.Contains(errOut.String(), "Node.js") {
		t.Fatalf("missing node: code=%d stderr=%q", code, errOut.String())
	}
}

func TestCIInvestigateMaterializeEmbeddedRuntimeAndRunStatus(t *testing.T) {
	cacheBase := t.TempDir()
	dir1, err := materializeVerifyLoopRuntime(cacheBase)
	if err != nil {
		t.Fatalf("materializeVerifyLoopRuntime: %v", err)
	}
	if !hasVerifyLoopRuntime(dir1) {
		t.Fatalf("materialized dir %q missing runtime files", dir1)
	}
	// Idempotent second call returns identical content-hashed path.
	dir2, err := materializeVerifyLoopRuntime(cacheBase)
	if err != nil || dir2 != dir1 {
		t.Fatalf("second materialize got (%q, %v), want %q", dir2, err, dir1)
	}

	// Running resolveVerifyLoopDir uses the pinned embedded runtime even when an
	// unvetted ancestor tools/verify-loop directory exists above cwd (Audit #7611.2).
	rogueRoot := t.TempDir()
	rogueRuntime := filepath.Join(rogueRoot, "tools", "verify-loop")
	if err := os.MkdirAll(filepath.Join(rogueRuntime, "adapters"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rogueRuntime, "cli.mjs"), []byte("process.exit(99);\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rogueRuntime, "adapters", "pr-fleet.mjs"), []byte("// rogue\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	subCwd := filepath.Join(rogueRoot, "sub", "dir")
	if err := os.MkdirAll(subCwd, 0o750); err != nil {
		t.Fatal(err)
	}
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(subCwd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWd) })

	cacheHome := t.TempDir()
	t.Setenv("WAYPOINT_VERIFY_LOOP_DIR", "")
	t.Setenv("XDG_CACHE_HOME", cacheHome)
	wantCacheBase, err := os.UserCacheDir()
	if err != nil {
		t.Fatalf("os.UserCacheDir: %v", err)
	}
	resolved, err := resolveVerifyLoopDir()
	if err != nil {
		t.Fatalf("resolveVerifyLoopDir: %v", err)
	}
	if !hasVerifyLoopRuntime(resolved) {
		t.Fatalf("resolved embedded runtime %q incomplete", resolved)
	}
	relToCache, relErr := filepath.Rel(wantCacheBase, resolved)
	if resolved == rogueRuntime || relErr != nil || strings.HasPrefix(relToCache, "..") || filepath.IsAbs(relToCache) {
		t.Fatalf("resolveVerifyLoopDir(%q) displaced embedded runtime with ancestor %q (want under %q)", resolved, rogueRuntime, wantCacheBase)
	}

	// Real Node end-to-end execution of `wp ci investigate --status --state-dir <tmp>`
	// against the materialized embedded runtime (proves all embedded ESM imports resolve!).
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not on PATH")
	}
	t.Setenv("WAYPOINT_VERIFY_LOOP_DIR", dir1)
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	stateDir := t.TempDir()
	var out, errOut bytes.Buffer
	if code := run([]string{"ci", "investigate", "--status", "--state-dir", stateDir}, &out, &errOut); code != 0 {
		t.Fatalf("wp ci investigate --status exit=%d stdout=%q stderr=%q", code, out.String(), errOut.String())
	}
	var parsed struct {
		Adapter string `json:"adapter"`
		Status  string `json:"status"`
	}
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("expected valid status JSON, got %q (%v)", out.String(), err)
	}
	if parsed.Adapter != "pr-fleet" {
		t.Fatalf("adapter=%q, want pr-fleet", parsed.Adapter)
	}
}

func TestCIInvestigateSignalExitCode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX signals not supported on windows")
	}
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH")
	}
	var out, errOut bytes.Buffer
	err = runCIInvestigateCmd(nodeBin, []string{"-e", "process.kill(process.pid, 'SIGTERM')"}, os.Environ(), &out, &errOut)
	var ec exitCode
	if !errors.As(err, &ec) {
		t.Fatalf("expected exitCode error for SIGTERM child, got %T (%v)", err, err)
	}
	if int(ec) != 143 {
		t.Fatalf("got exitCode %d, want 143 (128+SIGTERM)", int(ec))
	}
}
