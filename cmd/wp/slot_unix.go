//go:build !windows

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// slotStopSignals are the signals that cancel a slot run so its child process
// group (and scope) are cleaned up before the slot lock is released.
var slotStopSignals = []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}

// slotTryLock takes an exclusive flock without waiting; false means another
// process holds it. The kernel drops the lock when the file closes, however
// the holder died.
func slotTryLock(f *os.File) (bool, error) {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) // #nosec G115 -- fds fit an int
	switch err {
	case nil:
		return true, nil
	case syscall.EWOULDBLOCK:
		return false, nil
	}
	return false, err
}

// fileLock waits for an exclusive flock on f; unlock releases it (closing f
// does too). A variable so tests set it.
var fileLock = func(f *os.File) (unlock func(), err error) {
	fd := int(f.Fd()) // #nosec G115 -- fds fit an int
	if err := syscall.Flock(fd, syscall.LOCK_EX); err != nil {
		return nil, err
	}
	return func() { _ = syscall.Flock(fd, syscall.LOCK_UN) }, nil
}

// slotPidAlive reports whether a process with this pid exists (signal 0
// checks without sending; EPERM means it exists but isn't ours).
func slotPidAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// slotPidSession is the Claude Code session whose Bash call started the
// process pid (its CLAUDE_CODE_SESSION_ID, read from /proc), "" when it can't
// be read. A variable so tests set it.
var slotPidSession = func(pid int) string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid)) // #nosec G304 -- a pid's own environment
	if err != nil {
		return ""
	}
	for _, e := range strings.Split(string(b), "\x00") {
		if v, ok := strings.CutPrefix(e, "CLAUDE_CODE_SESSION_ID="); ok {
			return v
		}
	}
	return ""
}

// isTerminalReader reports whether r is an interactive controlling terminal
// (not /dev/null or a pipe), so interactive commands stay in the foreground
// process group and don't stop with SIGTTIN (WP-2040).
func isTerminalReader(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok || f == nil {
		return false
	}
	_, err := unix.IoctlGetInt(int(f.Fd()), unix.TIOCGPGRP) // #nosec G115 -- fds fit an int
	return err == nil
}

// signalSlotProc delivers sig to the child's process group (when started with
// Setpgid) or to the child alone (when sharing the foreground TTY group). The
// latter goes through cmd.Process, which sends nothing once Wait has reaped the
// child, so a recycled pid is never signalled.
func signalSlotProc(cmd *exec.Cmd, pid int, grouped bool, sig syscall.Signal) {
	if pid <= 0 {
		return
	}
	if grouped {
		_ = syscall.Kill(-pid, sig)
		return
	}
	_ = cmd.Process.Signal(sig)
}
