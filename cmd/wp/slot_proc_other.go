//go:build !linux

package main

import "os/exec"

func setSlotProcGroup(cmd *exec.Cmd, grouped bool) {
	if !grouped {
		return
	}
	setProcGroup(cmd)
}

func slotLockOSThread(bool) func() { return func() {} }
