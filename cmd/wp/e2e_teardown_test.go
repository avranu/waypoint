//go:build !windows

package main

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// WP-2413 (audit 4605.7): Verify e2e/server.sh and e2e/run.sh signal traps
// clean up their spawned `waypoint serve` and suite processes on SIGTERM.
func TestE2EServerAndRunTeardownOnSIGTERM(t *testing.T) {
	e2eDir, err := filepath.Abs(filepath.Join("..", "..", "e2e"))
	if err != nil {
		t.Fatal(err)
	}
	serverSh := filepath.Join(e2eDir, "server.sh")
	if _, err := os.Stat(serverSh); err != nil {
		t.Skip("e2e/server.sh not present:", err)
	}

	t.Run("server.sh stops fake waypoint serve on SIGTERM mid-startup", func(t *testing.T) {
		dir := t.TempDir()
		srvPIDFile := filepath.Join(dir, "srv.pid")
		fakeBin := filepath.Join(dir, "waypoint")
		// Fake `waypoint serve` that never opens /healthz, so server.sh stays in
		// its health-wait loop until SIGTERM arrives.
		script := "#!/bin/sh\necho $$ > " + srvPIDFile + "\nexec sleep 60\n"
		if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
			t.Fatal(err)
		}

		// Pick an unused port so server.sh's pre-flight healthz check passes.
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := l.Addr().(*net.TCPAddr).Port
		_ = l.Close()

		cmd := exec.Command(serverSh, "start") // #nosec G204 -- repo script under test
		cmd.Env = append(os.Environ(),
			"DIR="+dir,
			"PORT="+strconv.Itoa(port),
			"BIN="+fakeBin,
			"E2E_SERVER_WAIT=30",
		)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		var srvPID int
		t.Cleanup(func() {
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
			if srvPID > 0 {
				_ = syscall.Kill(srvPID, syscall.SIGKILL)
			}
		})

		waitFor(t, "fake waypoint serve to start under server.sh", 5*time.Second, func() bool {
			b, err := os.ReadFile(srvPIDFile)
			if err != nil {
				return false
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil || pid <= 0 {
				return false
			}
			srvPID = pid
			return true
		})

		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		_ = cmd.Wait()

		waitFor(t, "fake waypoint serve to exit after server.sh SIGTERM", 5*time.Second, func() bool {
			return !slotPidRunning(srvPID)
		})
	})

	t.Run("server.sh stop requires only DIR (no PORT/BIN)", func(t *testing.T) {
		dir := t.TempDir()
		srv := exec.Command("sleep", "60") // #nosec G204 -- fixed test command
		if err := srv.Start(); err != nil {
			t.Fatal(err)
		}
		reaped := make(chan struct{})
		go func() {
			defer close(reaped)
			_ = srv.Wait()
		}()
		t.Cleanup(func() {
			_ = srv.Process.Kill()
			<-reaped
		})
		if err := os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(srv.Process.Pid)), 0o600); err != nil {
			t.Fatal(err)
		}
		stopCmd := exec.Command(serverSh, "stop") // #nosec G204 -- repo script under test
		stopCmd.Env = []string{"PATH=" + os.Getenv("PATH"), "DIR=" + dir}
		if out, err := stopCmd.CombinedOutput(); err != nil {
			t.Fatalf("server.sh stop without PORT/BIN failed: %v\n%s", err, out)
		}
		select {
		case <-reaped:
		case <-time.After(5 * time.Second):
			t.Fatalf("server.sh stop did not kill pid %d", srv.Process.Pid)
		}
	})
}
