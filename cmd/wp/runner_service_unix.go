//go:build !windows

package main

import "os/exec"

func hideConsoleWindow() {}

func setServiceChildProcAttr(*exec.Cmd) {}

func processStartTime(pid int) int64 {
	if processAlive(pid) {
		return 1
	}
	return 0
}

type serviceJob struct{}

func newServiceJob() (*serviceJob, error) { return nil, nil }

func (*serviceJob) Assign(int) error { return nil }

func (*serviceJob) Close() {}
