//go:build linux

package main

import (
	"os/exec"
	"runtime"
	"syscall"
)

// setSlotProcGroup isolates a non-TTY slot command in its own process group
// and sets Pdeathsig so an abrupt SIGKILL to wp also terminates its child.
// Callers must hold slotLockOSThread(grouped) from before cmd.Start until
// after cmd.Wait so Go thread recycling never triggers Pdeathsig spuriously.
func setSlotProcGroup(cmd *exec.Cmd, grouped bool) {
	if !grouped {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
}

// slotLockOSThread pins the goroutine to its OS thread for the duration of a
// child started with Pdeathsig on Linux.
func slotLockOSThread(grouped bool) func() {
	if !grouped {
		return func() {}
	}
	runtime.LockOSThread()
	return runtime.UnlockOSThread
}
