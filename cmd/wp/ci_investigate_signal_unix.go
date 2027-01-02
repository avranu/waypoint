//go:build unix

package main

import (
	"os/exec"
	"syscall"
)

func ciInvestigateSignalExitCode(ee *exec.ExitError) (int, bool) {
	if ee == nil || ee.ProcessState == nil {
		return 0, false
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() {
		return 0, false
	}
	return 128 + int(ws.Signal()), true
}
