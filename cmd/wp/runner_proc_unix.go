//go:build !windows

package main

import (
	"context"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

func shellCommand(ctx context.Context, command string) *exec.Cmd {
	return exec.CommandContext(ctx, "sh", "-c", command) // #nosec G204 -- running the command is the point; the job came from the runner's owner
}

func setProcGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killGrace is how long killOnCancel waits after SIGTERM before escalating to
// SIGKILL. Kept well above slotKillGrace (1.5s) so wp slot finishes reaping
// its own test scope before the runner SIGKILLs wp itself.
const killGrace = 3 * time.Second

// killTimers holds the pending SIGKILL of each cancelled command, until it
// is waited for.
var killTimers sync.Map

// killOnCancel makes a cancelled context stop the group: politely, then for
// good. Once the command has been waited for, procExited settles the pending
// kill, so a delayed signal never lands on a reused process id.
func killOnCancel(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		pid := cmd.Process.Pid
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		killTimers.Store(cmd, time.AfterFunc(killGrace, func() {
			killTimers.Delete(cmd)
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}))
		return nil
	}
	cmd.WaitDelay = 5 * time.Second
}

// procExited is called once cmd has been waited for. If its group was told
// to stop and the SIGKILL is still pending, the timer is dropped and any
// stragglers in the group are killed now, while the group id is still ours.
func procExited(cmd *exec.Cmd) {
	if t, ok := killTimers.LoadAndDelete(cmd); ok && t.(*time.Timer).Stop() && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

// signalGroup sends sig to cmd's process group (started with setProcGroup /
// setSlotProcGroup). Must be called before cmd is reaped while its pgid is held.
func signalGroup(cmd *exec.Cmd, sig syscall.Signal) error {
	if cmd.Process == nil {
		return nil
	}
	return syscall.Kill(-cmd.Process.Pid, sig)
}

// killGroup ends whatever is left in cmd's process group after cmd itself
// has been waited for: background processes it started and didn't wait for.
// Only for a cmd started with setProcGroup; the group's id stays reserved
// while any member lives, so it can't reach a stranger.
func killGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

// killPidGroup KILLs the process group pid leads, or pid alone when it leads
// none (a preview server that an older wp started). For a process this wp
// didn't start: the caller has checked that pid is the one it means.
func killPidGroup(pid int) {
	if pid > 1 && syscall.Kill(-pid, syscall.SIGKILL) != nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

// processAlive: a process with that id runs (signal 0 checks without
// sending). Not 0 or below: kill(0) and kill(-n) reach process groups.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}
