//go:build !windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// startFakePreviewKeeper starts `wp preview serve DIR` (this test binary) on
// a preview whose DIR/waypoint is the shell script server. It returns DIR.
func startFakePreviewKeeper(t *testing.T, server string) (string, *exec.Cmd) {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())

	top := t.TempDir()
	dir, err := previewDir(top)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	st := &previewState{
		Top:   top,
		Port:  previewPort(0),
		Until: time.Now().Add(time.Hour),
	}
	if err := savePreview(dir, st); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "waypoint"), []byte("#!/bin/sh\n"+server), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	keeper := exec.Command(exe, "preview", "serve", dir) // #nosec G204 -- our own test binary with WP_TEST_MAIN=1
	keeper.Env = append(os.Environ(), "WP_TEST_MAIN=1")
	if err := keeper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = keeper.Process.Kill()
		_ = keeper.Wait()
	})
	return dir, keeper
}

// readPidFile waits for path to hold a pid and returns it; the pid is
// SIGKILLed when the test ends.
func readPidFile(t *testing.T, what, path string) int {
	t.Helper()
	var pid int
	waitFor(t, what, 5*time.Second, func() bool {
		b, err := os.ReadFile(path) // #nosec G304 -- test file
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil && pid > 0
	})
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

// WP-2413: Sending SIGTERM to the preview keeper (wp preview serve DIR)
// cleanly terminates its child `DIR/waypoint serve`.
func TestPreviewKeeperKillsServerOnSIGTERM(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "fake.pid")
	_, keeper := startFakePreviewKeeper(t, "echo $$ > "+pidFile+"\nexec sleep 60\n")
	childPID := readPidFile(t, "fake waypoint server to start", pidFile)

	if err := keeper.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = keeper.Wait()

	waitFor(t, "fake waypoint server to exit after keeper SIGTERM", 5*time.Second, func() bool {
		return !slotPidRunning(childPID)
	})
}

// WP-2413: when the server exits by itself, the keeper ends what the server
// left running in its process group, not only on a stop.
func TestPreviewKeeperEndsServerGroupWhenServerExits(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	_, keeper := startFakePreviewKeeper(t, "sleep 60 &\necho $! > "+pidFile+"\nexit 3\n")
	childPID := readPidFile(t, "server's background child to start", pidFile)

	done := make(chan error, 1)
	go func() { done <- keeper.Wait() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("keeper still running 10s after its server exited")
	}
	waitFor(t, "server's background child to end with the keeper", 5*time.Second, func() bool {
		return !slotPidRunning(childPID)
	})
}

// WP-2413 (audit 4598.12): stopServer escalates to killGroup + SIGKILL when a
// server ignores SIGTERM, terminating both the server and its process group.
func TestStopServerEscalatesToSIGKILL(t *testing.T) {
	oldGrace := previewStopGrace
	previewStopGrace = 200 * time.Millisecond
	t.Cleanup(func() { previewStopGrace = oldGrace })

	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	childPIDFile := filepath.Join(dir, "child.pid")
	cmd := exec.Command("sh", "-c", "trap '' TERM; sleep 60 & echo $! > "+childPIDFile+"; touch "+ready+"; wait") // #nosec G204 -- fixed test script
	setSlotProcGroup(cmd, true)
	started := make(chan error, 1)
	exited := make(chan error, 1)
	go func() {
		defer slotLockOSThread(true)()
		if err := cmd.Start(); err != nil {
			started <- err
			return
		}
		started <- nil
		exited <- cmd.Wait()
	}()
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	var bgPID int
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		if bgPID > 0 {
			_ = syscall.Kill(bgPID, syscall.SIGKILL)
		}
	})

	waitFor(t, "SIGTERM-ignoring server to arm trap", 5*time.Second, func() bool {
		if _, err := os.Stat(ready); err != nil {
			return false
		}
		b, err := os.ReadFile(childPIDFile)
		if err != nil {
			return false
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || pid <= 0 {
			return false
		}
		bgPID = pid
		return true
	})

	stopServer(cmd, exited)

	waitFor(t, "server process group member to die on SIGKILL escalation", 5*time.Second, func() bool {
		return !slotPidRunning(cmd.Process.Pid) && !slotPidRunning(bgPID)
	})
}

// WP-2413: stopServer ends the server's whole process group. A member that
// ignores SIGTERM is KILLed once the server has exited, even when the server
// exits at once and the grace period never runs out.
func TestStopServerEndsWholeGroup(t *testing.T) {
	old := previewStopGrace
	previewStopGrace = time.Minute
	t.Cleanup(func() { previewStopGrace = old })

	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	childPIDFile := filepath.Join(dir, "child.pid")
	cmd := exec.Command("sh", "-c", "trap 'exit 0' TERM; (trap '' TERM; exec sleep 60) & echo $! > "+childPIDFile+"; touch "+ready+"; wait") // #nosec G204 -- fixed test script
	setSlotProcGroup(cmd, true)
	started := make(chan error, 1)
	exited := make(chan error, 1)
	go func() {
		defer slotLockOSThread(true)()
		if err := cmd.Start(); err != nil {
			started <- err
			return
		}
		started <- nil
		exited <- cmd.Wait()
	}()
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	waitFor(t, "server to arm its trap", 5*time.Second, func() bool {
		_, err := os.Stat(ready)
		return err == nil
	})
	bgPID := readPidFile(t, "server's background child to start", childPIDFile)

	begun := time.Now()
	stopServer(cmd, exited)
	if took := time.Since(begun); took > 10*time.Second {
		t.Errorf("stopServer took %s for a server that exits on SIGTERM", took)
	}
	waitFor(t, "SIGTERM-ignoring member of the server's group to end", 5*time.Second, func() bool {
		return !slotPidRunning(bgPID)
	})
}

// WP-2413: when the keeper ignores SIGTERM past the poll limit,
// stopPreviewServer KILLs it, and the server with the whole process group the
// stuck keeper would have ended.
func TestStopPreviewServerEscalatesToSIGKILL(t *testing.T) {
	oldPolls, oldInterval := previewStopPolls, previewStopPollInterval
	previewStopPolls, previewStopPollInterval = 2, 50*time.Millisecond
	t.Cleanup(func() {
		previewStopPolls, previewStopPollInterval = oldPolls, oldInterval
	})

	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	// Pass "preview", "serve", dir as positional argv after -c so previewProc
	// recognises the process as this preview's keeper on both /proc and ps.
	cmd := exec.Command("sh", "-c", "trap '' TERM; touch "+ready+"; while [ -d "+dir+" ]; do sleep 0.2; done", "wp", "preview", "serve", dir) // #nosec G204 -- test script
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	reaped := make(chan struct{})
	go func() {
		defer close(reaped)
		_ = cmd.Wait()
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-reaped
	})

	// The server: sh under the name DIR/waypoint, running a script called
	// "serve", so its command line is the one previewProc looks for.
	childPIDFile := filepath.Join(dir, "child.pid")
	if err := os.WriteFile(filepath.Join(dir, "serve"), []byte("trap '' TERM\nsleep 60 &\necho $! > "+childPIDFile+"\nwait\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := exec.Command("sh") // #nosec G204 -- test script
	srv.Args = []string{filepath.Join(dir, "waypoint"), "serve"}
	srv.Dir = dir
	setProcGroup(srv)
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	srvReaped := make(chan struct{})
	go func() {
		defer close(srvReaped)
		_ = srv.Wait()
	}()
	t.Cleanup(func() {
		_ = srv.Process.Kill()
		<-srvReaped
	})
	if err := os.WriteFile(filepath.Join(dir, "server.pid"), []byte(strconv.Itoa(srv.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	srvChild := readPidFile(t, "the server's background child to start", childPIDFile)

	waitFor(t, "SIGTERM-ignoring preview binary to arm trap", 5*time.Second, func() bool {
		_, err := os.Stat(ready)
		return err == nil
	})

	st := &previewState{PID: cmd.Process.Pid}
	stopPreviewServer(dir, st)
	if st.PID != 0 {
		t.Errorf("st.PID = %d after stopPreviewServer; want 0", st.PID)
	}
	select {
	case <-reaped:
	case <-time.After(5 * time.Second):
		t.Fatalf("SIGTERM-ignoring preview process %d survived stopPreviewServer", cmd.Process.Pid)
	}
	waitFor(t, "the server and the child in its group to end", 5*time.Second, func() bool {
		return !slotPidRunning(srv.Process.Pid) && !slotPidRunning(srvChild)
	})
}
