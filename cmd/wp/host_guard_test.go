package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

// testIsolatedHome is the isolated temp home directory set by TestMain for the
// test process (WP-2554).
var testIsolatedHome string

// errHostServiceRefused is returned by guardSysRun when a test invokes sysRun
// without stubbing it explicitly. Callers that discard sysRun's error are still
// caught because hostGuard records every refused call and fails TestMain via
// hostGuard.report (WP-2554).
var errHostServiceRefused = errors.New("tests must not run real service manager commands; stub sysRun or stopScopeUnitFn explicitly (WP-2554)")

// hostServiceGuard records unstubbed service-manager invocations without
// panicking, matching internal/testnet's Guard/Report pattern (WP-1065).
// Panicking inside guards breaks callers that run on background goroutines
// (e.g. waitSlotCmd invoking stopScopeUnitFn on cancellation), where an
// unrecovered panic crashes the entire test binary instead of failing cleanly.
type hostServiceGuard struct {
	mu      sync.Mutex
	refused []string
	capture *[]string // non-nil only during guard self-tests via captureHostGuard
}

var hostGuard = &hostServiceGuard{}

func (g *hostServiceGuard) refuse(what string) {
	g.mu.Lock()
	capturing := g.capture != nil
	if capturing {
		*g.capture = append(*g.capture, what)
	} else {
		g.refused = append(g.refused, what)
	}
	g.mu.Unlock()
	if !capturing {
		fmt.Fprintf(os.Stderr, "hostguard: refused %s (WP-2554)\n", what)
	}
}

// report returns the final test-process exit code: any unstubbed service-manager
// call recorded during the run fails the package loudly, even when the caller
// discarded the error or ran on a background goroutine.
func (g *hostServiceGuard) report(code int) int {
	g.mu.Lock()
	calls := slices.Clone(g.refused)
	g.mu.Unlock()
	if len(calls) == 0 {
		return code
	}
	fmt.Fprintf(os.Stderr, "hostguard: tests tried to run real service manager commands and were refused: %s.\n"+
		"Stub sysRun or stopScopeUnitFn explicitly (WP-2554).\n", strings.Join(calls, ", "))
	if code == 0 {
		return 1
	}
	return code
}

// captureHostGuard diverts hostGuard refusals into a per-test slice so the
// guard's own regression tests can assert refused calls (including from
// background goroutines) without poisoning the package exit code.
func captureHostGuard(t *testing.T) func() []string {
	t.Helper()
	var calls []string
	hostGuard.mu.Lock()
	prev := hostGuard.capture
	hostGuard.capture = &calls
	hostGuard.mu.Unlock()
	t.Cleanup(func() {
		hostGuard.mu.Lock()
		hostGuard.capture = prev
		hostGuard.mu.Unlock()
	})
	return func() []string {
		hostGuard.mu.Lock()
		defer hostGuard.mu.Unlock()
		return slices.Clone(calls)
	}
}

// guardSysRun is the default sysRun in tests: it refuses real systemctl,
// launchctl, and loginctl commands, records the call, and returns an error.
func guardSysRun(name string, args ...string) (string, error) {
	hostGuard.refuse(fmt.Sprintf("sysRun(%q, %q)", name, strings.Join(args, " ")))
	return "", errHostServiceRefused
}

// guardStopScopeUnit is the default stopScopeUnitFn in tests: it refuses real
// systemctl --user kill calls and records the violation without panicking on
// waitSlotCmd's cancellation goroutine.
func guardStopScopeUnit(_ context.Context, unit, _, sig string) {
	hostGuard.refuse(fmt.Sprintf("stopScopeUnitFn(%q, %q)", unit, sig))
}

func installHostServiceGuard() {
	sysRun = guardSysRun
	stopScopeUnitFn = guardStopScopeUnit
}

// hostEnvDropPrefixes are env-var prefixes belonging to coding-agent harnesses,
// Waypoint itself, and LLM gateways that must not leak from a host shell or
// live runner into cmd/wp tests (WP-2554). Prefix scrubbing replaces brittle
// hand-maintained denylists that miss newly added overrides.
var hostEnvDropPrefixes = []string{
	"CLAUDE",
	"ANTIGRAVITY_",
	"GEMINI_",
	"CODEX_",
	"OPENCODE",
	"T3CODE_",
	"WAYPOINT_",
	"WP_",
	"OPENLLMS_",
	"LLM_GATEWAY_",
}

// hostEnvKeep preserves explicit test-runner opt-in flags under WP_*.
var hostEnvKeep = map[string]bool{
	"WP_INIT_BIN":     true,
	"WP_LIVE_CONFINE": true,
	"WP_LIVE_COMPACT": true,
	"WP_TRACE_DUMP":   true,
}

// hostEnvDropExact lists non-prefixed host variables that point at user
// config/cache/state directories or interactive session markers.
// XDG_RUNTIME_DIR is intentionally left untouched so live systemd-scope
// integration tests in runner_proc_linux_test.go can detect the user bus;
// unit tests that exercise service installation set XDG_RUNTIME_DIR explicitly.
var hostEnvDropExact = map[string]bool{
	"TMUX_PANE":         true,
	"XDG_CONFIG_HOME":   true,
	"XDG_CACHE_HOME":    true,
	"XDG_STATE_HOME":    true,
	"XDG_DATA_HOME":     true,
	"CURL_HOME":         true,
	"WGETRC":            true,
	"HTTPIE_CONFIG_DIR": true,
	"XH_CONFIG_DIR":     true,
}

func shouldDropHostEnv(key string) bool {
	upper := strings.ToUpper(key)
	if hostEnvKeep[upper] {
		return false
	}
	if hostEnvDropExact[upper] {
		return true
	}
	for _, prefix := range hostEnvDropPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

func scrubHostEnvWith(environ func() []string, unset func(string) error) {
	for _, kv := range environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		if shouldDropHostEnv(k) {
			_ = unset(k)
		}
	}
}

// preserveGoCacheEnv pins Go's cache/module env vars to their host defaults
// before TestMain redirects HOME and clears XDG_* to an isolated temp directory,
// so tests that run `go build` (e.g. TestInitStaysCheap) reuse the host's warm
// build and module caches instead of redownloading modules.
func preserveGoCacheEnv() {
	origConfig, _ := os.UserConfigDir()
	origCache, _ := os.UserCacheDir()
	origHome, _ := os.UserHomeDir()
	goEnvFile := os.Getenv("GOENV")
	if goEnvFile == "" && origConfig != "" {
		goEnvFile = filepath.Join(origConfig, "go", "env")
		_ = os.Setenv("GOENV", goEnvFile)
	}
	inGoEnv := map[string]bool{}
	if goEnvFile != "" && goEnvFile != "off" {
		if b, err := os.ReadFile(goEnvFile); err == nil { // #nosec G304 -- reading Go's own env file in tests
			for _, line := range strings.Split(string(b), "\n") {
				if k, _, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
					inGoEnv[strings.TrimSpace(k)] = true
				}
			}
		}
	}
	if os.Getenv("GOPATH") == "" && !inGoEnv["GOPATH"] && origHome != "" {
		_ = os.Setenv("GOPATH", filepath.Join(origHome, "go"))
	}
	if os.Getenv("GOCACHE") == "" && !inGoEnv["GOCACHE"] && origCache != "" {
		_ = os.Setenv("GOCACHE", filepath.Join(origCache, "go-build"))
	}
}

// isolateTestHostEnv redirects home/profile directories into a fresh temp tree
// and scrubs host agent, Waypoint, XDG, and tool config overrides (WP-2554).
func isolateTestHostEnv() string {
	preserveGoCacheEnv()
	testHome, err := os.MkdirTemp("", "wp-test-home-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "TestMain: create isolated home: %v\n", err)
		os.Exit(1)
	}
	testIsolatedHome = testHome
	passwdHome = func() string { return testHome }
	scrubHostEnvWith(os.Environ, os.Unsetenv)
	_ = os.Setenv("HOME", testHome)
	_ = os.Setenv("USERPROFILE", testHome)
	_ = os.Setenv("AppData", filepath.Join(testHome, "AppData", "Roaming"))
	_ = os.Setenv("LocalAppData", filepath.Join(testHome, "AppData", "Local"))
	return testHome
}

// WP-2554: TestMain isolates HOME/profile dirs, scrubs host overrides, and
// guards sysRun and stopScopeUnitFn by default so tests that forget per-test
// isolation cannot overwrite the host's waypoint-runner.service / launchd plist
// or invoke real systemctl/launchctl/loginctl.
func TestTestMainIsolatesHomeAndGuardsSysRun(t *testing.T) {
	if testIsolatedHome == "" {
		t.Fatal("testIsolatedHome was not set by TestMain")
	}
	assertInside := func(label, got string) {
		t.Helper()
		rel, err := filepath.Rel(testIsolatedHome, got)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			t.Fatalf("%s = %q is outside isolated test home %q", label, got, testIsolatedHome)
		}
	}

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("os.UserHomeDir: %v", err)
	}
	if filepath.Clean(home) != filepath.Clean(testIsolatedHome) {
		t.Fatalf("os.UserHomeDir() = %q, want %q", home, testIsolatedHome)
	}
	if u, err := user.Current(); err == nil && u.HomeDir != "" && filepath.Clean(u.HomeDir) == filepath.Clean(home) {
		t.Fatalf("HOME %q matches real OS user home %q", home, u.HomeDir)
	}

	for _, k := range []string{"USERPROFILE", "AppData", "LocalAppData"} {
		v := os.Getenv(k)
		if v == "" {
			t.Fatalf("%s is unset; TestMain must isolate it", k)
		}
		assertInside(k, v)
	}
	if got := passwdHome(); filepath.Clean(got) != filepath.Clean(testIsolatedHome) {
		t.Fatalf("passwdHome() = %q, want %q", got, testIsolatedHome)
	}

	// Verify TestMain scrubbed every host variable matched by shouldDropHostEnv,
	// leaving only the deterministic test defaults TestMain sets explicitly.
	testMainSet := map[string]bool{
		"WP_NO_GIT":      true,
		"WP_NO_BRIEF":    true,
		"WP_CODE_UPLOAD": true,
		slotSendEnv:      true,
		slotCPUEnv:       true,
	}
	for _, kv := range os.Environ() {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || v == "" {
			continue
		}
		if shouldDropHostEnv(k) && !testMainSet[k] {
			t.Fatalf("host env var %s=%q leaked past TestMain scrubbing", k, v)
		}
	}

	// Verify prefix + exact scrubbing drops newly added host overrides while
	// preserving explicit test opt-ins and standard system variables.
	t.Run("scrubHostEnvWith drops host overrides and keeps test opt-ins", func(t *testing.T) {
		env := []string{
			"PATH=/usr/bin",
			"XDG_RUNTIME_DIR=/run/user/1000",
			"WP_INIT_BIN=/tmp/wp",
			"WP_LIVE_CONFINE=1",
			"GEMINI_CLI_HOME=/host/gemini",
			"WP_ANTIGRAVITY_SKILLS_DIR=/host/skills",
			"WAYPOINT_CONFIG_DIR=/host/wp",
			"WAYPOINT_RUNNER_JOB=1",
			"CLAUDE_CONFIG_DIR=/host/claude",
			"CODEX_HOME=/host/codex",
			"T3CODE_HOME=/host/t3",
			"OPENCODE_SESSION_ID=abc",
			"OPENLLMS_API_KEY=secret",
			"LLM_GATEWAY_URL=https://gw.example",
			"XDG_CONFIG_HOME=/host/cfg",
			"XDG_CACHE_HOME=/host/cache",
			"XDG_STATE_HOME=/host/state",
			"XDG_DATA_HOME=/host/data",
			"CURL_HOME=/host/curl",
			"WGETRC=/host/wgetrc",
			"HTTPIE_CONFIG_DIR=/host/httpie",
			"XH_CONFIG_DIR=/host/xh",
			"TMUX_PANE=%1",
		}
		dropped := map[string]bool{}
		scrubHostEnvWith(func() []string { return env }, func(k string) error {
			dropped[k] = true
			return nil
		})
		for _, wantDrop := range []string{
			"GEMINI_CLI_HOME", "WP_ANTIGRAVITY_SKILLS_DIR", "WAYPOINT_CONFIG_DIR",
			"WAYPOINT_RUNNER_JOB", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "T3CODE_HOME",
			"OPENCODE_SESSION_ID", "OPENLLMS_API_KEY", "LLM_GATEWAY_URL",
			"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME",
			"CURL_HOME", "WGETRC", "HTTPIE_CONFIG_DIR", "XH_CONFIG_DIR", "TMUX_PANE",
		} {
			if !dropped[wantDrop] {
				t.Errorf("expected %s to be scrubbed", wantDrop)
			}
		}
		for _, wantKeep := range []string{"PATH", "XDG_RUNTIME_DIR", "WP_INIT_BIN", "WP_LIVE_CONFINE"} {
			if dropped[wantKeep] {
				t.Errorf("expected %s to be preserved", wantKeep)
			}
		}
	})

	if cfgDir, err := os.UserConfigDir(); err != nil {
		t.Fatalf("os.UserConfigDir: %v", err)
	} else {
		assertInside("os.UserConfigDir()", cfgDir)
	}
	if cacheDir, err := os.UserCacheDir(); err != nil {
		t.Fatalf("os.UserCacheDir: %v", err)
	} else {
		assertInside("os.UserCacheDir()", cacheDir)
	}

	unitFile, err := unitPath()
	if err != nil {
		t.Fatalf("unitPath: %v", err)
	}
	assertInside("unitPath()", unitFile)
	if want := filepath.Join(testIsolatedHome, ".config", "systemd", "user", unitName); unitFile != want {
		t.Fatalf("unitPath() = %q, want %q", unitFile, want)
	}

	// Setting only HOME in a subtest must move XDG-derived paths like unitPath().
	t.Run("HOME-only redirect moves unitPath", func(t *testing.T) {
		subHome := t.TempDir()
		t.Setenv("HOME", subHome)
		t.Setenv("USERPROFILE", subHome)
		got, err := unitPath()
		if err != nil {
			t.Fatalf("unitPath: %v", err)
		}
		if want := filepath.Join(subHome, ".config", "systemd", "user", unitName); got != want {
			t.Fatalf("unitPath() = %q, want %q", got, want)
		}
	})

	plistFile, err := plistPath()
	if err != nil {
		t.Fatalf("plistPath: %v", err)
	}
	assertInside("plistPath()", plistFile)

	// Guarded sysRun and stopScopeUnitFn refuse calls cleanly, record them,
	// and cause hostServiceGuard.report to fail exit code 0.
	t.Run("guard refuses and fails report without panicking", func(t *testing.T) {
		gotCalls := captureHostGuard(t)
		_, err := sysRun("systemctl", "--user", "is-active", unitName)
		if !errors.Is(err, errHostServiceRefused) {
			t.Fatalf("direct sysRun err = %v, want %v", err, errHostServiceRefused)
		}
		stopScopeUnitFn(context.Background(), "waypoint-slot-test.scope", "", "TERM")

		calls := gotCalls()
		if len(calls) != 2 {
			t.Fatalf("recorded calls = %v, want 2", calls)
		}
		if !strings.Contains(calls[0], "sysRun") || !strings.Contains(calls[0], "systemctl") {
			t.Errorf("calls[0] = %q, want sysRun(systemctl ...)", calls[0])
		}
		if !strings.Contains(calls[1], "stopScopeUnitFn") || !strings.Contains(calls[1], "waypoint-slot-test.scope") {
			t.Errorf("calls[1] = %q, want stopScopeUnitFn(waypoint-slot-test.scope ...)", calls[1])
		}
		g := &hostServiceGuard{refused: calls}
		if code := g.report(0); code != 1 {
			t.Fatalf("report(0) with refused calls = %d, want 1", code)
		}
		if code := g.report(2); code != 2 {
			t.Fatalf("report(2) with refused calls = %d, want 2", code)
		}
		if code := (&hostServiceGuard{}).report(0); code != 0 {
			t.Fatalf("report(0) with no refused calls = %d, want 0", code)
		}
	})

	// installSystemd and installLaunchd without per-test XDG_CONFIG_HOME or
	// sysRun stubs write only inside testIsolatedHome and fail at sysRun
	// instead of executing real systemctl/launchctl.
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(testIsolatedHome, "run"))
	oldLook, oldWait := lookPath, onlineWait
	lookPath = func(file string) (string, error) { return "/usr/bin/" + file, nil }
	onlineWait = 0
	t.Cleanup(func() {
		lookPath, onlineWait = oldLook, oldWait
		_ = os.Remove(unitFile)
		_ = os.Remove(plistFile)
	})

	var out bytes.Buffer
	c := &cli{dir: t.TempDir(), out: &out}
	t.Setenv("WAYPOINT_SERVER", "http://127.0.0.1:1")

	gotCalls := captureHostGuard(t)
	err = installSystemd(c, "/usr/local/bin/wp", runnerOpts{Name: "iso-test", MaxJobs: 1}, map[string]string{"PATH": "/usr/bin"})
	if err == nil || !strings.Contains(err.Error(), errHostServiceRefused.Error()) {
		t.Fatalf("installSystemd err = %v, want %q", err, errHostServiceRefused)
	}
	if _, err := os.Stat(unitFile); err != nil {
		t.Fatalf("expected unit file to be written inside isolated home %q: %v", unitFile, err)
	}

	err = installLaunchd(c, "/usr/local/bin/wp", runnerOpts{Name: "iso-test", MaxJobs: 1}, map[string]string{"PATH": "/usr/bin"})
	if err == nil || !strings.Contains(err.Error(), errHostServiceRefused.Error()) {
		t.Fatalf("installLaunchd err = %v, want %q", err, errHostServiceRefused)
	}
	if _, err := os.Stat(plistFile); err != nil {
		t.Fatalf("expected plist file to be written inside isolated home %q: %v", plistFile, err)
	}

	beforeDiscard := len(gotCalls())
	// Callers that discard sysRun's error (runnerService, cmdRunnerUninstall)
	// must still be recorded so hostGuard.report fails the package run loudly.
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		_, _, _ = runnerService()
		afterService := len(gotCalls())
		if afterService <= beforeDiscard {
			t.Fatalf("runnerService() did not record a refused sysRun call")
		}
		_ = cmdRunnerUninstall(c, nil)
		afterUninstall := len(gotCalls())
		if afterUninstall <= afterService {
			t.Fatalf("cmdRunnerUninstall() did not record a refused sysRun call")
		}
	}
}

// Regression test for audit finding 5189.1: waitSlotCmd runs runInScope's
// onCancel closure in a background goroutine, where a panicking guard would
// kill the entire test binary. The record-and-refuse guard catches unstubbed
// cancellation cleanly without crashing the process.
func TestStopScopeUnitGuardDoesNotCrashBinaryOnGoroutineCancel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	fakeSystemdScope(t, true, "200000 100000")
	// Simulate a test that put systemd-run on PATH but forgot to stub stopScopeUnitFn.
	stopScopeUnitFn = guardStopScopeUnit
	gotCalls := captureHostGuard(t)

	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	var buf bytes.Buffer
	go func() {
		<-started
		cancel()
	}()

	_, ok, _, _ := runInScope(ctx, "", os.Environ(), []string{"sleep", "30"}, 200, nil, &buf, &buf, func(bool) {
		close(started)
	})
	if !ok {
		t.Fatal("scope did not start")
	}

	calls := gotCalls()
	if len(calls) == 0 {
		t.Fatal("expected unstubbed runInScope cancellation to record refused stopScopeUnitFn calls")
	}
	var sawTerm bool
	for _, call := range calls {
		if strings.Contains(call, "stopScopeUnitFn") && strings.Contains(call, `"TERM"`) {
			sawTerm = true
		}
	}
	if !sawTerm {
		t.Errorf("recorded calls = %v, want stopScopeUnitFn TERM call from waitSlotCmd goroutine", calls)
	}
	if code := (&hostServiceGuard{refused: calls}).report(0); code != 1 {
		t.Fatalf("hostServiceGuard.report(0) = %d, want 1", code)
	}
}
