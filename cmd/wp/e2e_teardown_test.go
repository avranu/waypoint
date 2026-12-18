//go:build !windows

package main

import (
	"errors"
	"fmt"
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

// WP-2413: e2e/server.sh stops the `waypoint serve` it started when it is
// told to stop mid-start, and stops one by its pid file alone.
func TestE2EServerShTeardown(t *testing.T) {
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

	t.Run("server.sh stop doesn't wait for a zombie", func(t *testing.T) {
		dir := t.TempDir()
		// Not waited for until the end: a zombie, as a server is whose PID 1
		// doesn't reap.
		srv := exec.Command("sleep", "60") // #nosec G204 -- fixed test command
		if err := srv.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = srv.Process.Kill()
			_ = srv.Wait()
		})
		if err := os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(srv.Process.Pid)), 0o600); err != nil {
			t.Fatal(err)
		}
		stopCmd := exec.Command(serverSh, "stop") // #nosec G204 -- repo script under test
		stopCmd.Env = []string{"PATH=" + os.Getenv("PATH"), "DIR=" + dir}
		begun := time.Now()
		if out, err := stopCmd.CombinedOutput(); err != nil {
			t.Fatalf("server.sh stop: %v\n%s", err, out)
		}
		// Taken for running, it costs the whole 15s wait and 3s after the KILL.
		if took := time.Since(begun); took > 10*time.Second {
			t.Errorf("server.sh stop took %s over a server that had ended", took)
		}
	})
}

// fakeE2E lays out a copy of e2e/run.sh and e2e/server.sh beside stand-ins for
// everything they run: node suites (01 seeds, 50-hang hangs with a child that
// ignores SIGTERM, the shape of 26-runners' `wp runner`), a `waypoint serve`
// that answers /healthz, shard.mjs and npx. Each fake records its pid in
// out/pids, one "name pid" line each. It returns the e2e dir and run.sh's env.
func fakeE2E(t *testing.T) (dir string, env []string) {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed:", err)
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not installed:", err)
	}
	src, err := filepath.Abs(filepath.Join("..", "..", "e2e"))
	if err != nil {
		t.Fatal(err)
	}
	dir = t.TempDir()
	for _, f := range []string{"run.sh", "server.sh"} {
		b, err := os.ReadFile(filepath.Join(src, f)) // #nosec G304 -- repo script under test
		if err != nil {
			t.Skip("e2e script not present:", err)
		}
		if err := os.WriteFile(filepath.Join(dir, f), b, 0o700); err != nil { // #nosec G306 -- test executable
			t.Fatal(err)
		}
	}
	pids := filepath.Join(dir, "pids")
	files := map[string]string{
		"node_modules/playwright/.keep": "",
		"guard.mjs":                     "",
		"shard.mjs":                     `console.log("50-hang.mjs");` + "\n",
		"01-signup-flow.mjs":            "",
		"50-hang.mjs": fmt.Sprintf(`import fs from "node:fs";
import { spawn } from "node:child_process";
const log = (name, pid) => fs.appendFileSync(%[1]q, name + " " + pid + "\n");
const child = spawn("sh", ["-c", "trap '' TERM; exec sleep 300"], { stdio: "ignore" });
log("suite-child", child.pid);
log("suite", process.pid);
setInterval(() => {}, 1000);
`, pids),
		"bin/waypoint": fmt.Sprintf(`#!/bin/sh
echo "serve $$" >>%[1]q
: >"$WAYPOINT_DB"
exec node -e 'require("http").createServer((q, r) => r.end("ok")).listen(+process.env.WAYPOINT_ADDR.split(":")[1], "127.0.0.1")'
`, pids),
		"bin/npx": "#!/bin/sh\nexit 0\n",
	}
	for name, body := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o700); err != nil { // #nosec G306 -- test executables
			t.Fatal(err)
		}
	}
	env = []string{
		"PATH=" + filepath.Join(dir, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + dir,
		"BIN=" + filepath.Join(dir, "bin", "waypoint"),
		"DIR=" + filepath.Join(dir, "out"),
		"E2E_STOP_GRACE=2",
	}
	return dir, env
}

// e2ePids reads the "name pid" lines the fakes wrote.
func e2ePids(t *testing.T, dir string) map[string][]int {
	t.Helper()
	got := map[string][]int{}
	b, _ := os.ReadFile(filepath.Join(dir, "pids")) // #nosec G304 -- test file
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		name, num, ok := strings.Cut(line, " ")
		if pid, err := strconv.Atoi(num); ok && err == nil && pid > 0 {
			got[name] = append(got[name], pid)
		}
	}
	return got
}

// WP-2413: SIGTERM to run.sh alone (not its process group, the way a parent
// that only knows its pid stops it) ends every suite process, the children
// a suite started and every waypoint serve, in a lane run and in a shard.
// A suite child that ignores SIGTERM is KILLed after E2E_STOP_GRACE.
func TestE2ERunShStopsEverythingOnSIGTERM(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		env     []string
		servers int // waypoint serve processes started before the suite hangs
	}{
		{"lane", []string{"50-hang"}, []string{"E2E_LANE=1"}, 1},
		{"shard", []string{"--shard", "1/1"}, []string{"E2E_LANES=1"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, env := fakeE2E(t)
			cmd := exec.Command(filepath.Join(dir, "run.sh"), tc.args...) // #nosec G204 -- repo script under test
			cmd.Env = append(env, tc.env...)
			out := &strings.Builder{}
			cmd.Stdout, cmd.Stderr = out, out
			// Its own group, only so this test can sweep up after a failure.
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			t.Cleanup(func() {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				for _, ps := range e2ePids(t, dir) {
					for _, pid := range ps {
						_ = syscall.Kill(pid, syscall.SIGKILL)
					}
				}
			})
			waitFor(t, "the suite and its child to start", 60*time.Second, func() bool {
				p := e2ePids(t, dir)
				return len(p["suite"]) == 1 && len(p["suite-child"]) == 1
			})
			started := e2ePids(t, dir)
			if len(started["serve"]) != tc.servers {
				t.Fatalf("waypoint serve started %d times, want %d\n%s", len(started["serve"]), tc.servers, out)
			}
			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				var ee *exec.ExitError
				if !errors.As(err, &ee) || ee.ExitCode() != 143 {
					t.Errorf("run.sh exit = %v, want status 143\n%s", err, out)
				}
			case <-time.After(60 * time.Second):
				t.Fatalf("run.sh still running 60s after SIGTERM\n%s", out)
			}
			for name, ps := range started {
				for _, pid := range ps {
					if slotPidRunning(pid) {
						t.Errorf("%s (pid %d) still running after run.sh ended\n%s", name, pid, out)
					}
				}
			}
		})
	}
}
