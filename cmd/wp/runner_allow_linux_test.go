//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

// WP-904 / Audit 4897.6, 4897.13: updating allowed dirs edits only ExecStart=
// in-place (preserving custom Environment=, MemoryMax=, etc.), runs
// daemon-reload without restarting or sending SIGHUP, and emptying the allow
// list does not resurrect old dirs from the unit file.
func TestRunnerAllowUpdatesSystemdUnitInPlaceWithoutSignals(t *testing.T) {
	cfgDir := t.TempDir()
	xdgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdgDir)
	t.Setenv("WAYPOINT_SESSION", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")
	t.Setenv("CLAUDECODE", "")

	dirA := t.TempDir()
	dirB := t.TempDir()
	dirC := t.TempDir()

	uPath, err := unitPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(uPath), 0o755); err != nil {
		t.Fatal(err)
	}
	unit := "[Unit]\nDescription=Waypoint runner\n\n[Service]\n" +
		"ExecStart=/usr/local/bin/wp runner --name runner1 --allow " + dirA + " --allow " + dirB + " --max-jobs 2\n" +
		"Environment=PATH=/usr/bin\n" +
		"Environment=CUSTOM_API_URL=https://internal.local\n" +
		"MemoryMax=4G\n" +
		"Restart=on-failure\n\n[Install]\nWantedBy=default.target\n"
	if err := os.WriteFile(uPath, []byte(unit), 0o644); err != nil {
		t.Fatal(err)
	}

	var calls [][]string
	oldRun, oldLook := sysRun, lookPath
	t.Cleanup(func() { sysRun, lookPath = oldRun, oldLook })
	lookPath = func(file string) (string, error) { return "/usr/bin/" + file, nil }
	sysRun = func(name string, args ...string) (string, error) {
		calls = append(calls, append([]string{name}, args...))
		return "", nil
	}

	var out bytes.Buffer
	c := &cli{dir: cfgDir, out: &out, err: &out, cfg: Config{Server: "https://wp.example"}}

	if err := cmdRunnerAllow(c, []string{dirC}); err != nil {
		t.Fatalf("cmdRunnerAllow: %v", err)
	}
	rawUnit, err := os.ReadFile(uPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(rawUnit)
	for _, want := range []string{dirA, dirB, dirC, "Environment=CUSTOM_API_URL=https://internal.local", "MemoryMax=4G", "--max-jobs 2"} {
		if !strings.Contains(text, want) {
			t.Errorf("unit missing %q:\n%s", want, text)
		}
	}
	sawReload := false
	for _, cmd := range calls {
		joined := strings.Join(cmd, " ")
		if strings.Contains(joined, "daemon-reload") {
			sawReload = true
		}
		if strings.Contains(joined, "kill") || strings.Contains(joined, "restart") {
			t.Fatalf("must never send kill/HUP or restart: %v", calls)
		}
	}
	if !sawReload {
		t.Fatalf("expected daemon-reload, got %v", calls)
	}

	// Disallow all three dirs, then allow dirC: dirA and dirB must NOT resurrect from unit (4897.13).
	if err := cmdRunnerDisallow(c, []string{dirA, dirB, dirC}); err != nil {
		t.Fatalf("cmdRunnerDisallow all: %v", err)
	}
	if err := cmdRunnerAllow(c, []string{dirC}); err != nil {
		t.Fatalf("cmdRunnerAllow dirC: %v", err)
	}
	rawUnit, _ = os.ReadFile(uPath)
	text = string(rawUnit)
	if strings.Contains(text, dirA) || strings.Contains(text, dirB) || !strings.Contains(text, dirC) {
		t.Errorf("unit resurrected removed dirs:\n%s", text)
	}
}

// WP-904 / c10761: a change that reports an error leaves state.json and the
// unit file as they were, for wp runner allow/disallow and for a live allow,
// so the state watcher never applies a change its caller was told failed.
func TestRunnerAllowFailureLeavesNothingSaved(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("WAYPOINT_SESSION", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")
	t.Setenv("CLAUDECODE", "")

	dirA := t.TempDir()
	dirB := t.TempDir()
	dirC := t.TempDir()

	uPath, err := unitPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(uPath), 0o755); err != nil {
		t.Fatal(err)
	}
	unit := "[Service]\nExecStart=/usr/local/bin/wp runner --name runner1 --allow " + dirA + "\nEnvironment=KEEP=1\n"
	if err := os.WriteFile(uPath, []byte(unit), 0o600); err != nil {
		t.Fatal(err)
	}

	reloadErr := errors.New("exit status 1")
	oldRun, oldLook := sysRun, lookPath
	t.Cleanup(func() { sysRun, lookPath = oldRun, oldLook })
	lookPath = func(file string) (string, error) { return "/usr/bin/" + file, nil }
	sysRun = func(name string, args ...string) (string, error) {
		if reloadErr != nil {
			return "Failed to connect to bus", reloadErr
		}
		return "", nil
	}

	var out bytes.Buffer
	c := &cli{dir: cfgDir, out: &out, err: &out, cfg: Config{Server: "https://wp.example"}}
	unchanged := func(when string, wantState *runnerInstalled) {
		t.Helper()
		raw, err := os.ReadFile(uPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != unit {
			t.Fatalf("%s: unit file changed:\n%s", when, raw)
		}
		if fi, err := os.Stat(uPath); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s: unit file mode changed: %v %v", when, fi, err)
		}
		if st := readRunnerState(c); !sameRunnerAllow(st, wantState) {
			t.Fatalf("%s: state.json changed: %+v", when, st)
		}
	}

	// 1. wp runner allow: daemon-reload fails after the unit and the state were written.
	if err := cmdRunnerAllow(c, []string{dirB}); err == nil || !strings.Contains(err.Error(), "daemon-reload") {
		t.Fatalf("cmdRunnerAllow with a failing daemon-reload = %v", err)
	}
	unchanged("allow with failing daemon-reload", nil)

	// 2. A live allow whose save fails reports the error, registers nothing and keeps its list.
	registers := 0
	failReg := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/runner/register" {
			http.NotFound(w, r)
			return
		}
		registers++
		if failReg {
			http.Error(w, `{"error":"no"}`, http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"id":1,"server_version":"v0.195.0"}`))
	}))
	defer srv.Close()
	var pLog bytes.Buffer
	p := &runnerProc{
		c:       &cli{dir: cfgDir, out: &pLog, err: &pLog, cfg: Config{Server: srv.URL, Token: "tok"}},
		opts:    runnerOpts{Name: "runner1", MaxJobs: 1, CacheDir: t.TempDir()},
		allowed: []string{dirA},
		clis:    []runnerCLI{},
		freed:   make(chan struct{}, 1),
		host:    "runner1",
		id:      1,
	}
	p.runAllowOps(context.Background(), []core.RunnerAllowOp{{ID: 1, Dir: dirB}})
	done, _ := p.takeAllowDone()
	if len(done) != 1 || !strings.Contains(done[0].Error, "saving allowed directory failed") || registers != 0 || !slices.Equal(p.allowedDirs(), []string{dirA}) {
		t.Fatalf("live allow with a failing save: done=%+v registers=%d allowed=%v", done, registers, p.allowedDirs())
	}
	unchanged("live allow with failing daemon-reload", nil)
	p.syncAllowedFromState(context.Background())
	if !slices.Equal(p.allowedDirs(), []string{dirA}) {
		t.Fatalf("a failed live allow took effect on the next state sync: %v", p.allowedDirs())
	}

	// 3. A live allow the server refuses takes back the state and the unit it saved.
	reloadErr = nil
	failReg = true
	p.runAllowOps(context.Background(), []core.RunnerAllowOp{{ID: 2, Dir: dirB}})
	done, _ = p.takeAllowDone()
	if len(done) != 1 || !strings.Contains(done[0].Error, "re-registering runner failed") || strings.Contains(done[0].Error, "taking it back failed") || !slices.Equal(p.allowedDirs(), []string{dirA}) {
		t.Fatalf("live allow with a failing register: done=%+v allowed=%v", done, p.allowedDirs())
	}
	unchanged("live allow with failing register", nil)

	// 4. It works once both succeed, and a failed disallow afterwards keeps the directory.
	failReg = false
	p.runAllowOps(context.Background(), []core.RunnerAllowOp{{ID: 3, Dir: dirB}})
	done, _ = p.takeAllowDone()
	if len(done) != 1 || done[0].Error != "" {
		t.Fatalf("live allow = %+v", done)
	}
	raw, _ := os.ReadFile(uPath)
	if !strings.Contains(string(raw), "--allow "+dirB) || !strings.Contains(string(raw), "Environment=KEEP=1") {
		t.Fatalf("unit after live allow:\n%s", raw)
	}
	unit = string(raw)
	want := &runnerInstalled{Allow: []string{dirA, dirB}, AllowManaged: true}
	reloadErr = errors.New("exit status 1")
	if err := cmdRunnerDisallow(c, []string{dirB}); err == nil {
		t.Fatal("cmdRunnerDisallow with a failing daemon-reload should fail")
	}
	unchanged("disallow with failing daemon-reload", want)
	if err := cmdRunnerAllow(c, []string{dirC}); err == nil {
		t.Fatal("cmdRunnerAllow with a failing daemon-reload should fail")
	}
	unchanged("second allow with failing daemon-reload", want)
}

// WP-904: a change saved by another wp between reading the settings and
// writing them is kept: the save starts again from it rather than writing a
// list that leaves it out.
func TestRunnerAllowKeepsAConcurrentChange(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("WAYPOINT_SESSION", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")
	t.Setenv("CLAUDECODE", "")
	dirA, dirB, dirC := t.TempDir(), t.TempDir(), t.TempDir()

	uPath, err := unitPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(uPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(uPath, []byte("[Service]\nExecStart=/usr/local/bin/wp runner --name runner1 --allow "+dirA+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	c := &cli{dir: cfgDir, out: &out, err: &out, cfg: Config{Server: "https://wp.example"}}
	oldRun, oldLook := sysRun, lookPath
	t.Cleanup(func() { sysRun, lookPath = oldRun, oldLook })
	lookPath = func(file string) (string, error) { return "/usr/bin/" + file, nil }
	reloads := 0
	sysRun = func(name string, args ...string) (string, error) {
		if reloads++; reloads == 1 {
			// Another wp allows dirC while this one is between its read and its write.
			if err := c.updateState(func(s *State) {
				s.Runner = &runnerInstalled{Name: "runner1", Allow: []string{dirA, dirC}, AllowManaged: true}
			}); err != nil {
				t.Error(err)
			}
		}
		return "", nil
	}
	if err := cmdRunnerAllow(c, []string{dirB}); err != nil {
		t.Fatalf("cmdRunnerAllow: %v", err)
	}
	st := readRunnerState(c)
	if st == nil || !slices.Equal(st.Allow, []string{dirA, dirC, dirB}) {
		t.Fatalf("state should keep the concurrent change and add to it: %+v", st)
	}
	raw, _ := os.ReadFile(uPath)
	for _, d := range []string{dirA, dirB, dirC} {
		if !strings.Contains(string(raw), "--allow "+d) {
			t.Fatalf("unit should list %s:\n%s", d, raw)
		}
	}
}
