//go:build linux

package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestJobScopeEnvAndMarkerValidation(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"WAYPOINT_RUNNER_JOB_TAG=spoofed-tag",
		"WP_JOB_UNSET_XDG_RUNTIME_DIR=1",
	}
	scoped, plain := jobScopeEnv(base, "wp-1-2-abcd", "/run/user/1000")
	if v, ok := envLookup(plain, runnerJobTagEnv); !ok || v != "wp-1-2-abcd" {
		t.Fatalf("plain tag = %q (%v), want wp-1-2-abcd", v, ok)
	}
	if slices.Contains(plain, "WAYPOINT_RUNNER_JOB_TAG=spoofed-tag") {
		t.Errorf("spoofed tag survived in plain env: %v", plain)
	}
	if _, ok := envLookup(plain, jobUnsetXDGEnv); ok {
		t.Errorf("plain env should not contain %s: %v", jobUnsetXDGEnv, plain)
	}
	if _, ok := envLookup(plain, "XDG_RUNTIME_DIR"); ok {
		t.Errorf("plain env should not add XDG_RUNTIME_DIR: %v", plain)
	}
	if v, ok := envLookup(scoped, "XDG_RUNTIME_DIR"); !ok || v != "/run/user/1000" {
		t.Errorf("scoped XDG_RUNTIME_DIR = %q (%v), want /run/user/1000", v, ok)
	}
	if v, ok := envLookup(scoped, jobUnsetXDGEnv); !ok || v != "1" {
		t.Errorf("scoped %s = %q (%v), want 1", jobUnsetXDGEnv, v, ok)
	}

	// Explicit XDG_RUNTIME_DIR in caller env is kept and NOT marked for unset.
	withXDG := append(slices.Clone(base), "XDG_RUNTIME_DIR=/custom/rt")
	scoped2, _ := jobScopeEnv(withXDG, "wp-1-3-ef01", "/run/user/1000")
	if v, _ := envLookup(scoped2, "XDG_RUNTIME_DIR"); v != "/custom/rt" {
		t.Errorf("explicit XDG_RUNTIME_DIR overridden: %q", v)
	}
	if _, ok := envLookup(scoped2, jobUnsetXDGEnv); ok {
		t.Errorf("explicit XDG_RUNTIME_DIR should not set %s", jobUnsetXDGEnv)
	}

	// Marker validation.
	unit := "waypoint-job-42-1.scope"
	if ok, _ := parseScopeMarker(nil, unit); ok {
		t.Error("empty marker accepted")
	}
	if ok, _ := parseScopeMarker([]byte("n/foo"), unit); ok {
		t.Error("non-x marker accepted")
	}
	if ok, cg := parseScopeMarker([]byte("x"), unit); !ok || cg != "" {
		t.Errorf("bare x marker = (%v, %q), want (true, \"\")", ok, cg)
	}
	if ok, cg := parseScopeMarker([]byte("x/user.slice/../"+unit), unit); !ok || cg != "" {
		t.Errorf("traversal marker = (%v, %q), want (true, \"\")", ok, cg)
	}
	if ok, cg := parseScopeMarker([]byte("x/user.slice/other.scope"), unit); !ok || cg != "" {
		t.Errorf("wrong-unit marker = (%v, %q), want (true, \"\")", ok, cg)
	}
	wantCG := "/user.slice/user-3300.slice/user@3300.service/waypoint.slice/waypoint-jobs.slice/" + unit
	if ok, cg := parseScopeMarker([]byte("x"+wantCG+"\n"), unit); !ok || cg != wantCG {
		t.Errorf("valid marker = (%v, %q), want (true, %q)", ok, cg, wantCG)
	}
}

func TestExecCommandReapsSetsidGrandchildOnNormalExit(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid not on PATH")
	}

	runCase := func(t *testing.T, withScope bool) {
		if withScope {
			if userBusDir() == "" {
				t.Skip("systemd user bus not reachable")
			}
			if _, err := exec.LookPath("systemd-run"); err != nil {
				t.Skip("systemd-run not on PATH")
			}
		} else {
			origBus := jobBusDirFn
			jobBusDirFn = func() string { return "" }
			t.Cleanup(func() { jobBusDirFn = origBus })
		}

		dir := t.TempDir()
		outDir := t.TempDir()
		pidFile := filepath.Join(outDir, "grandchild.pid")
		metaFile := filepath.Join(outDir, "meta.txt")

		// Spawn a grandchild with setsid in a new session & process group,
		// chdir to /, detach stdin/stdout/stderr, then exit 0 cleanly.
		cmdStr := fmt.Sprintf(`
printf 'parent=%%s cgroup=%%s xdg=%%s\n' "$$" "$(sed -n 's/^0:://p' /proc/self/cgroup 2>/dev/null)" "${XDG_RUNTIME_DIR:-}" > %q
setsid sh -c 'cd /; ps -o pid=,pgid=,sid= -p $$ > %q; exec sleep 60' </dev/null >/dev/null 2>&1 &
i=0
while [ ! -s %q ] && [ "$i" -lt 150 ]; do sleep 0.02; i=$((i+1)); done
exit 0
`, metaFile, pidFile, pidFile)

		p := newTestProc(t, dir)
		run := newRun(30 * time.Second)
		o := p.execCommand(context.Background(), run, commandJob{Dir: dir, Command: cmdStr})
		if o.State != "done" {
			t.Fatalf("execCommand outcome = %+v\n%s", o, run.out.text())
		}

		metaBytes, err := os.ReadFile(metaFile)
		if err != nil {
			t.Fatalf("read meta: %v", err)
		}
		meta := string(metaBytes)
		if withScope {
			if !strings.Contains(meta, runnerJobSlice+"/waypoint-job-") {
				t.Errorf("command did not run inside %s scope: %s", runnerJobSlice, meta)
			}
			if !strings.Contains(meta, "xdg=\n") {
				t.Errorf("XDG_RUNTIME_DIR leaked into job env: %s", meta)
			}
		}

		gpid, gpgid, gsid := readPIDFile(t, pidFile)
		if gpgid != gpid || gsid != gpid {
			t.Fatalf("grandchild did not escape into its own session/pgid: pid=%d pgid=%d sid=%d", gpid, gpgid, gsid)
		}
		waitPIDDead(t, gpid, 2*time.Second)
	}

	t.Run("with_systemd_scope", func(t *testing.T) { runCase(t, true) })
	t.Run("without_systemd_scope_fallback", func(t *testing.T) { runCase(t, false) })
}

func TestExecCommandReapsSetsidGrandchildOnTimeout(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid not on PATH")
	}

	runCase := func(t *testing.T, withScope bool) {
		if withScope {
			if userBusDir() == "" {
				t.Skip("systemd user bus not reachable")
			}
			if _, err := exec.LookPath("systemd-run"); err != nil {
				t.Skip("systemd-run not on PATH")
			}
		} else {
			origBus := jobBusDirFn
			jobBusDirFn = func() string { return "" }
			t.Cleanup(func() { jobBusDirFn = origBus })
		}

		dir := t.TempDir()
		pidFile := filepath.Join(t.TempDir(), "timeout-grandchild.pid")
		cmdStr := fmt.Sprintf(`
setsid sh -c 'cd /; echo $$ > %q; exec sleep 60' </dev/null >/dev/null 2>&1 &
i=0
while [ ! -s %q ] && [ "$i" -lt 150 ]; do sleep 0.02; i=$((i+1)); done
exec sleep 60
`, pidFile, pidFile)

		p := newTestProc(t, dir)
		run := newRun(1200 * time.Millisecond)
		o := p.execCommand(context.Background(), run, commandJob{Dir: dir, Command: cmdStr})
		if o.State != "failed" || !strings.Contains(o.Error, "timed out") {
			t.Fatalf("expected timeout failure, got %+v\n%s", o, run.out.text())
		}
		gpid, _, _ := readPIDFile(t, pidFile)
		waitPIDDead(t, gpid, 2*time.Second)
	}

	t.Run("with_systemd_scope", func(t *testing.T) { runCase(t, true) })
	t.Run("without_systemd_scope_fallback", func(t *testing.T) { runCase(t, false) })
}

// TestExecAgentReapsSetsidGrandchildAndWorkdirOrphans reproduces the live
// production incident from WP-2245: an agent spawns a setsid grandchild inside
// a subdir of work (even scrubbing its env with env -i so only cgroup scope or
// workdir /proc reaping can catch it), emits a valid result, and exits 0.
func TestExecAgentReapsSetsidGrandchildAndWorkdirOrphans(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid not on PATH")
	}

	runCase := func(t *testing.T, withScope bool) {
		if withScope {
			if userBusDir() == "" {
				t.Skip("systemd user bus not reachable")
			}
			if _, err := exec.LookPath("systemd-run"); err != nil {
				t.Skip("systemd-run not on PATH")
			}
		} else {
			origBus := jobBusDirFn
			jobBusDirFn = func() string { return "" }
			t.Cleanup(func() { jobBusDirFn = origBus })
		}

		pidFile := filepath.Join(t.TempDir(), "vitest-orphan.pid")
		// Scrub environment with env -i inside setsid so without systemd-run
		// only reapWorkdirProcs(work) before os.RemoveAll(work) can catch it.
		script := fmt.Sprintf(`#!/bin/sh
cat > /dev/null
mkdir -p frontend
(
  cd frontend
  setsid env -i PATH="$PATH" sh -c 'ps -o pid=,pgid=,sid= -p $$ > %q; exec sleep 60' </dev/null >/dev/null 2>&1 &
)
i=0
while [ ! -s %q ] && [ "$i" -lt 150 ]; do sleep 0.02; i=$((i+1)); done
echo '{"type":"result","subtype":"success","result":"all done","usage":{"input_tokens":1,"output_tokens":1}}'
`, pidFile, pidFile)
		fakeCLI(t, "claude", script)

		remote := newGitRepo(t)
		p := newTestProc(t)
		run := newRun(30 * time.Second)
		o := p.execAgent(context.Background(), run, "agent", agentJob{
			CLI:        "claude",
			Prompt:     "run tests",
			Repo:       remote,
			Permission: "edit_run",
		})
		if o.State != "done" {
			t.Fatalf("execAgent outcome = %+v\n%s", o, run.out.text())
		}
		if left, _ := os.ReadDir(filepath.Join(p.cacheDir(), "work")); len(left) != 0 {
			t.Errorf("work trees left behind: %v", left)
		}
		gpid, gpgid, gsid := readPIDFile(t, pidFile)
		if gpgid != gpid || gsid != gpid {
			t.Fatalf("grandchild did not escape PGID/SID: pid=%d pgid=%d sid=%d", gpid, gpgid, gsid)
		}
		waitPIDDead(t, gpid, 2*time.Second)
	}

	t.Run("systemd_scope", func(t *testing.T) { runCase(t, true) })
	t.Run("no_systemd_workdir_reaper", func(t *testing.T) { runCase(t, false) })
}

func TestIsolatedProcFallbackWhenSystemdRunFailsPreStart(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid not on PATH")
	}

	fakeDir := t.TempDir()
	fakeSR := filepath.Join(fakeDir, "systemd-run")
	if err := os.WriteFile(fakeSR, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	origBus := jobBusDirFn
	origSR := jobSystemdRunPath
	jobBusDirFn = func() string { return fakeDir }
	jobSystemdRunPath = func() (string, error) { return fakeSR, nil }
	t.Cleanup(func() {
		jobBusDirFn = origBus
		jobSystemdRunPath = origSR
	})

	pidFile := filepath.Join(t.TempDir(), "fallback.pid")
	script := fmt.Sprintf(`
body=$(cat)
printf 'got=%%s\n' "$body"
setsid sh -c 'cd /; echo $$ > %q; exec sleep 60' </dev/null >/dev/null 2>&1 &
i=0
while [ ! -s %q ] && [ "$i" -lt 150 ]; do sleep 0.02; i=$((i+1)); done
`, pidFile, pidFile)

	cmd := procCommand(context.Background(), "sh", "-c", script)
	cmd.Stdin = strings.NewReader("hello stdin")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := runIsolatedProc(context.Background(), cmd); err != nil {
		t.Fatalf("runIsolatedProc fallback: %v", err)
	}
	if got := strings.TrimSpace(stdout.String()); got != "got=hello stdin" {
		t.Errorf("stdout = %q, want %q (stdin must survive fallback)", got, "got=hello stdin")
	}
	gpid, _, _ := readPIDFile(t, pidFile)
	waitPIDDead(t, gpid, 2*time.Second)
}

func TestReapWorkdirProcsFakeProcFixture(t *testing.T) {
	fakeProc := t.TempDir()
	work := filepath.Join(t.TempDir(), "job123-1")
	sibling := work + "0" // must NOT match work
	if err := os.MkdirAll(filepath.Join(work, "frontend"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatal(err)
	}

	mkProc := func(pid int, stat, cwd string) {
		dir := filepath.Join(fakeProc, strconv.Itoa(pid))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if stat != "" {
			if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if cwd != "" {
			if err := os.Symlink(cwd, filepath.Join(dir, "cwd")); err != nil {
				t.Fatal(err)
			}
		}
	}

	mkProc(900001, "900001 (node) S 1 1 1", filepath.Join(work, "frontend")+" (deleted)")
	mkProc(900002, "900002 (sh) S 1 1 1", work)
	mkProc(900003, "900003 (zombie) Z 1 1 1", work)
	mkProc(900004, "900004 (other) S 1 1 1", sibling)
	mkProc(900005, "900005 (weird (name)) S 1 1 1", filepath.Join(work, "sub"))

	origProc := procRootDir
	origKill := killPIDFn
	procRootDir = fakeProc
	var (
		mu     sync.Mutex
		killed []int
	)
	killPIDFn = func(pid int, sig syscall.Signal) error {
		if sig != syscall.SIGKILL {
			t.Errorf("unexpected signal %v for pid %d", sig, pid)
		}
		mu.Lock()
		killed = append(killed, pid)
		mu.Unlock()
		// Simulate process disappearing on SIGKILL so the reap loop ends cleanly.
		_ = os.RemoveAll(filepath.Join(fakeProc, strconv.Itoa(pid)))
		return nil
	}
	t.Cleanup(func() {
		procRootDir = origProc
		killPIDFn = origKill
	})

	// Safety guards: root and relative paths must never kill anything.
	reapWorkdirProcs("/")
	reapWorkdirProcs("relative/work")
	if len(killed) != 0 {
		t.Fatalf("unsafe workdir reaped pids: %v", killed)
	}

	reapWorkdirProcs(work)
	slices.Sort(killed)
	want := []int{900001, 900002, 900005}
	if !slices.Equal(killed, want) {
		t.Errorf("killed = %v, want %v", killed, want)
	}
}

func TestSampleWorkdirProcsIncludesDescendantOutsideWorkdir(t *testing.T) {
	work := t.TempDir()
	other := t.TempDir()

	// Parent shell stays in work; child subshell changes cwd to other and sleeps.
	parent := exec.Command("sh", "-c", "(cd \"$1\" && sleep 10) & wait", "_", other)
	parent.Dir = work
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		reapWorkdirProcs(work)
		_ = parent.Process.Kill()
		_ = parent.Wait()
	})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s, ok := sampleWorkdirProcs(work)
		if ok && s.hasChild && len(s.procs) >= 2 {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	s, ok := sampleWorkdirProcs(work)
	t.Fatalf("sampleWorkdirProcs did not include child that cd'd outside workdir: ok=%v hasChild=%v procs=%d", ok, s.hasChild, len(s.procs))
}
