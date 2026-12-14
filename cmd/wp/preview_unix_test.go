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

// WP-2413: Sending SIGTERM to the preview keeper (wp preview serve DIR)
// cleanly terminates its child `DIR/waypoint serve`.
func TestPreviewKeeperKillsServerOnSIGTERM(t *testing.T) {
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

	pidFile := filepath.Join(dir, "fake.pid")
	fakeBin := filepath.Join(dir, "waypoint")
	script := "#!/bin/sh\necho $$ > " + pidFile + "\nexec sleep 60\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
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
	var childPID int
	t.Cleanup(func() {
		if keeper.Process != nil {
			_ = keeper.Process.Kill()
			_ = keeper.Wait()
		}
		if childPID > 0 {
			_ = syscall.Kill(childPID, syscall.SIGKILL)
		}
	})

	waitFor(t, "fake waypoint server to start", 5*time.Second, func() bool {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || pid <= 0 {
			return false
		}
		childPID = pid
		return true
	})

	if err := keeper.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = keeper.Wait()

	waitFor(t, "fake waypoint server to exit after keeper SIGTERM", 5*time.Second, func() bool {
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

// WP-2413 (audit 4605.6): stopServer sends SIGTERM to the entire process group
// before waiting, so even when the leader exits promptly on SIGTERM, any child
// process in its group is also terminated.
func TestStopServerSignalsWholeGroupOnSIGTERM(t *testing.T) {
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	childPIDFile := filepath.Join(dir, "child.pid")
	cmd := exec.Command("sh", "-c", "trap 'exit 0' TERM; sleep 60 & echo $! > "+childPIDFile+"; touch "+ready+"; wait") // #nosec G204 -- fixed test script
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

	waitFor(t, "server with child to arm trap", 5*time.Second, func() bool {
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

	waitFor(t, "background child in server group to exit on SIGTERM", 5*time.Second, func() bool {
		return !slotPidRunning(cmd.Process.Pid) && !slotPidRunning(bgPID)
	})
}

// WP-2413 (audit 4598.12): stopPreviewServer falls back to SIGKILL when a
// preview process ignores SIGTERM past the poll limit.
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
}
