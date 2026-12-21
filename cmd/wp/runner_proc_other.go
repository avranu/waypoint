//go:build !linux

package main

import (
	"context"
	"os/exec"
)

// startAndWaitIsolated falls back to direct process-group execution off Linux,
// where systemd user scopes and Linux /proc are not available. On Unix
// (macOS), killGroup still reaps remaining same-PGID children on exit.
func startAndWaitIsolated(_ context.Context, cmd *exec.Cmd) (started bool, err error) {
	if err := cmd.Start(); err != nil {
		return false, err
	}
	waitErr := cmd.Wait()
	procExited(cmd)
	killGroup(cmd)
	return true, waitErr
}

// reapWorkdirProcs is a no-op off Linux.
func reapWorkdirProcs(string) {}

// hasLiveWorkdirProc is unavailable off Linux, where /proc is absent.
func hasLiveWorkdirProc(string) bool { return false }

// sampleWorkdirProcs is unavailable off Linux, where /proc is absent.
func sampleWorkdirProcs(string) (workdirProcSample, bool) { return workdirProcSample{}, false }
