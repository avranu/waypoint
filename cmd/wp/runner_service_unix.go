//go:build !windows

package main

import "os/exec"

func hideConsoleWindow() {}

func setServiceChildProcAttr(*exec.Cmd) {}

type serviceJob struct{}

func newServiceJob() *serviceJob { return nil }

func (*serviceJob) Assign(int) {}

func (*serviceJob) Close() {}
