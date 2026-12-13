//go:build !windows

package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func waitPIDDead(t *testing.T, pid int, limit time.Duration) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if !runningProcess(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("leaked process %d is still alive after %s", pid, limit)
}

func readPIDFile(t *testing.T, path string) (pid, pgid, sid int) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read pid file %s: %v", path, err)
	}
	f := strings.Fields(string(b))
	if len(f) < 1 {
		t.Fatalf("empty pid file %s", path)
	}
	pid, err = strconv.Atoi(f[0])
	if err != nil || pid <= 0 {
		t.Fatalf("bad pid in %s: %q", path, string(b))
	}
	if len(f) >= 2 {
		pgid, _ = strconv.Atoi(f[1])
	}
	if len(f) >= 3 {
		sid, _ = strconv.Atoi(f[2])
	}
	t.Cleanup(func() {
		if pid > 0 && processAlive(pid) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return pid, pgid, sid
}

// TestRunProcReapsSamePGIDChildOnNormalExit proves Gap 1 of WP-2245: a command
// that exits cleanly (ctx not cancelled) still has its remaining same-PGID
// background children reaped by runProc.
func TestRunProcReapsSamePGIDChildOnNormalExit(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	script := fmt.Sprintf(`
sh -c 'echo $$ > %q; exec sleep 60' </dev/null >/dev/null 2>&1 &
i=0
while [ ! -s %q ] && [ "$i" -lt 100 ]; do sleep 0.02; i=$((i+1)); done
exit 0
`, pidFile, pidFile)
	cmd := procCommand(context.Background(), "sh", "-c", script)
	if err := runProc(cmd); err != nil {
		t.Fatalf("runProc: %v", err)
	}
	pid, _, _ := readPIDFile(t, pidFile)
	waitPIDDead(t, pid, 2*time.Second)
}

// TestExecSessionPreservesBackgroundChildOnNormalExit ensures claude --bg's
// intentionally backgrounded session survives normal exit of execSession.
func TestExecSessionPreservesBackgroundChildOnNormalExit(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "session.pid")
	script := fmt.Sprintf(`#!/bin/sh
sh -c 'echo $$ > %q; exec sleep 60' </dev/null >/dev/null 2>&1 &
i=0
while [ ! -s %q ] && [ "$i" -lt 100 ]; do sleep 0.02; i=$((i+1)); done
echo "backgrounded · b50893f0"
`, pidFile, pidFile)
	fakeCLI(t, "claude", script)
	dir := t.TempDir()
	p := newTestProc(t, dir)
	p.clis = []runnerCLI{{Name: "claude"}}
	run := newRun(time.Minute)
	o := p.execSession(context.Background(), run, sessionJob{Dir: dir, Prompt: "keep running"})
	if o.State != "done" {
		t.Fatalf("execSession outcome = %+v\n%s", o, run.out.text())
	}
	pid, _, _ := readPIDFile(t, pidFile)
	// Confirm the backgrounded child is still alive after execSession exits.
	time.Sleep(100 * time.Millisecond)
	if !processAlive(pid) {
		t.Fatalf("execSession killed its backgrounded session process %d on normal exit", pid)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
}

// TestFinishProcessReapsSamePGIDChildOnNormalExit checks execCommand's
// finishProcess path on all Unix platforms.
func TestFinishProcessReapsSamePGIDChildOnNormalExit(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(t.TempDir(), "bg.pid")
	p := newTestProc(t, dir)
	cmdStr := fmt.Sprintf(`sh -c 'echo $$ > %q; exec sleep 60' </dev/null >/dev/null 2>&1 &
i=0
while [ ! -s %q ] && [ "$i" -lt 100 ]; do sleep 0.02; i=$((i+1)); done
echo done`, pidFile, pidFile)
	run := newRun(30 * time.Second)
	o := p.execCommand(context.Background(), run, commandJob{Dir: dir, Command: cmdStr})
	if o.State != "done" {
		t.Fatalf("execCommand outcome = %+v\n%s", o, run.out.text())
	}
	pid, _, _ := readPIDFile(t, pidFile)
	waitPIDDead(t, pid, 2*time.Second)
}

// TestRunProcDoesNotLeakCancelTimer keeps bytes import useful on non-linux and
// verifies runProc clears killTimers on cancel as well as reaping children.
func TestRunProcCancelReapsGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "cancel.pid")
	script := fmt.Sprintf(`
sh -c 'echo $$ > %q; exec sleep 60' </dev/null >/dev/null 2>&1 &
i=0
while [ ! -s %q ] && [ "$i" -lt 100 ]; do sleep 0.02; i=$((i+1)); done
exec sleep 60
`, pidFile, pidFile)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	cmd := procCommand(ctx, "sh", "-c", script)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := runProc(cmd); err == nil {
		t.Fatal("cancelled sleep succeeded")
	}
	pid, _, _ := readPIDFile(t, pidFile)
	waitPIDDead(t, pid, 2*time.Second)
}
