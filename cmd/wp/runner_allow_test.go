package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestRunnerAllowAndDisallowPreservesExistingDirs(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("systemd unit assertions are Linux-specific")
	}
	cfgDir := t.TempDir()
	xdgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdgDir)
	t.Setenv("WAYPOINT_SESSION", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")
	t.Setenv("CLAUDECODE", "")

	dirA := t.TempDir()
	dirB := t.TempDir()
	dirC := t.TempDir()

	// Seed an existing systemd unit file with dirA and dirB (simulating a pre-existing runner).
	uPath, err := unitPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(uPath), 0o755); err != nil {
		t.Fatal(err)
	}
	unit := systemdUnit("/usr/local/bin/wp", runnerArgs(runnerOpts{Name: "chiron", Allow: []string{dirA, dirB}, MaxJobs: 2}), map[string]string{"PATH": "/usr/bin"}, "https://wp.example")
	if err := os.WriteFile(uPath, []byte(unit), 0o644); err != nil {
		t.Fatal(err)
	}

	var calls [][]string
	oldRun, oldLook := sysRun, lookPath
	t.Cleanup(func() { sysRun, lookPath = oldRun, oldLook })
	lookPath = func(file string) (string, error) { return "/usr/bin/" + file, nil }
	sysRun = func(name string, args ...string) (string, error) {
		calls = append(calls, append([]string{name}, args...))
		if len(args) >= 2 && args[1] == "is-active" {
			return "active", nil
		}
		return "", nil
	}

	var out bytes.Buffer
	c := &cli{dir: cfgDir, out: &out, err: &out, cfg: Config{Server: "https://wp.example"}}

	// 1. Adding dirC preserves dirA and dirB, rewrites unit, runs daemon-reload + SIGHUP (never restart!).
	if err := cmdRunnerAllow(c, []string{dirC}); err != nil {
		t.Fatalf("cmdRunnerAllow: %v", err)
	}
	rawUnit, err := os.ReadFile(uPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{dirA, dirB, dirC} {
		if !strings.Contains(string(rawUnit), want) {
			t.Errorf("unit missing %s:\n%s", want, rawUnit)
		}
	}
	sawReload, sawHUP, sawRestart := false, false, false
	for _, cmd := range calls {
		joined := strings.Join(cmd, " ")
		if strings.Contains(joined, "daemon-reload") {
			sawReload = true
		}
		if strings.Contains(joined, "kill -s HUP") {
			sawHUP = true
		}
		if strings.Contains(joined, "restart") {
			sawRestart = true
		}
	}
	if !sawReload || !sawHUP || sawRestart {
		t.Fatalf("unexpected systemctl calls (reload=%v hup=%v restart=%v): %v", sawReload, sawHUP, sawRestart, calls)
	}

	// 2. Refuses running from inside an agent shell.
	t.Setenv("WAYPOINT_SESSION", "s-123")
	if err := cmdRunnerAllow(c, []string{dirC}); err == nil || !strings.Contains(err.Error(), "agent shell") {
		t.Fatalf("agent shell should be refused: %v", err)
	}
	t.Setenv("WAYPOINT_SESSION", "")

	// 3. Refuses temporary runner job worktrees.
	cacheDir := t.TempDir()
	t.Setenv("WAYPOINT_RUNNER_CACHE", cacheDir)
	jobDir := filepath.Join(cacheDir, "work", "job22121-4112851049")
	if err := os.MkdirAll(jobDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cmdRunnerAllow(c, []string{jobDir}); err == nil || !strings.Contains(err.Error(), "temporary work directory") {
		t.Fatalf("job workdir should be refused: %v", err)
	}

	// 4. Disallowing dirB removes only dirB, keeping dirA and dirC.
	if err := cmdRunnerDisallow(c, []string{dirB}); err != nil {
		t.Fatalf("cmdRunnerDisallow: %v", err)
	}
	rawUnit, _ = os.ReadFile(uPath)
	if strings.Contains(string(rawUnit), dirB) {
		t.Errorf("unit still contains disallowed %s:\n%s", dirB, rawUnit)
	}
	if !strings.Contains(string(rawUnit), dirA) || !strings.Contains(string(rawUnit), dirC) {
		t.Errorf("unit dropped remaining dirs:\n%s", rawUnit)
	}
}

func TestRunnerProcRunAllowOpsEnforcesHostInvariants(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	cacheDir := t.TempDir()
	jobDir := filepath.Join(cacheDir, "work", "job99-12345")
	if err := os.MkdirAll(jobDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var regDirs [][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/runner/register" {
			var body struct {
				AllowedDirs []string `json:"allowed_dirs"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			regDirs = append(regDirs, body.AllowedDirs)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":1,"server_version":"v0.195.0"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	// 1. Checkout-only runner (zero local --allow dirs) refuses remote allow ops.
	zero := &runnerProc{
		c:     &cli{dir: t.TempDir(), out: &bytes.Buffer{}, err: &bytes.Buffer{}, cfg: Config{Server: srv.URL, Token: "tok"}},
		opts:  runnerOpts{Name: "checkout-only", MaxJobs: 1, CacheDir: cacheDir},
		clis:  []runnerCLI{},
		freed: make(chan struct{}, 1),
		host:  "checkout-only",
		id:    1,
	}
	zero.runAllowOps(context.Background(), []core.RunnerAllowOp{{ID: 1, Dir: dirB}})
	done, _ := zero.takeAllowDone()
	if len(done) != 1 || !strings.Contains(done[0].Error, "no local --allow directories") || len(zero.allowedDirs()) != 0 {
		t.Fatalf("zero-allow runner should refuse remote allow: done=%+v allowed=%v", done, zero.allowedDirs())
	}

	// 2. Runner with local --allow dir accepts valid dirB, refuses jobDir and missing dir, re-registers with dirA+dirB.
	p := &runnerProc{
		c:       &cli{dir: t.TempDir(), out: &bytes.Buffer{}, err: &bytes.Buffer{}, cfg: Config{Server: srv.URL, Token: "tok"}},
		opts:    runnerOpts{Name: "chiron", MaxJobs: 1, CacheDir: cacheDir},
		allowed: []string{dirA},
		clis:    []runnerCLI{},
		freed:   make(chan struct{}, 1),
		host:    "chiron",
		id:      1,
	}
	p.runAllowOps(context.Background(), []core.RunnerAllowOp{
		{ID: 10, Dir: jobDir},
		{ID: 11, Dir: filepath.Join(dirB, "does-not-exist")},
		{ID: 12, Dir: dirB},
	})
	done, _ = p.takeAllowDone()
	if len(done) != 3 {
		t.Fatalf("expected 3 results, got %+v", done)
	}
	if !strings.Contains(done[0].Error, "temporary runner job worktree") {
		t.Errorf("jobDir result = %+v", done[0])
	}
	if done[1].Error == "" {
		t.Errorf("missing dir should fail, got %+v", done[1])
	}
	if done[2].Error != "" {
		t.Errorf("valid dirB failed: %+v", done[2])
	}
	if !slices.Contains(p.allowedDirs(), dirB) || !slices.Contains(p.allowedDirs(), dirA) {
		t.Fatalf("runner allowedDirs = %v", p.allowedDirs())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(regDirs) == 0 || !slices.Contains(regDirs[len(regDirs)-1], filepath.ToSlash(dirB)) {
		t.Fatalf("expected re-register with %s, got %v", dirB, regDirs)
	}
}
