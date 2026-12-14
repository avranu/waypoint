//go:build !windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// WP-2413: When the preview keeper (wp preview serve DIR) dies abruptly
// (SIGKILL on Linux, SIGTERM elsewhere), its child `DIR/waypoint serve` must
// also exit instead of running orphaned forever.
func TestPreviewKeeperKillsServerOnAbruptExit(t *testing.T) {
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

	if runtime.GOOS == "linux" {
		// Abrupt SIGKILL to the keeper: Linux Pdeathsig must terminate the child.
		if err := keeper.Process.Kill(); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := keeper.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
	}
	_ = keeper.Wait()

	waitFor(t, "fake waypoint server to exit with its keeper", 5*time.Second, func() bool {
		return !processAlive(childPID)
	})
}
