//go:build !unix

package main

import "os/exec"

func ciInvestigateSignalExitCode(_ *exec.ExitError) (int, bool) {
	return 0, false
}
