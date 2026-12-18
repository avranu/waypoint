//go:build linux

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

// WP-2413: On Linux, Pdeathsig ensures an abrupt SIGKILL to the preview keeper
// (wp preview serve DIR) also terminates its child `DIR/waypoint serve` instead
// of leaving it running orphaned.
func TestPreviewKeeperKillsServerOnSIGKILL(t *testing.T) {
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

	if err := keeper.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = keeper.Wait()

	waitFor(t, "fake waypoint server to exit with its SIGKILLed keeper", 5*time.Second, func() bool {
		return !slotPidRunning(childPID)
	})
}
