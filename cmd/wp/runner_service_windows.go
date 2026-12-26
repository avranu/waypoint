//go:build windows

package main

import (
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32DLL       = windows.NewLazySystemDLL("kernel32.dll")
	user32DLL         = windows.NewLazySystemDLL("user32.dll")
	procGetConsoleWin = kernel32DLL.NewProc("GetConsoleWindow")
	procShowWindow    = user32DLL.NewProc("ShowWindow")
)

// hideConsoleWindow hides the console window Task Scheduler creates for a CUI
// binary while keeping the console attached so console child processes inherit
// the hidden console instead of allocating new visible windows.
func hideConsoleWindow() {
	if procGetConsoleWin.Find() != nil || procShowWindow.Find() != nil {
		return
	}
	hwnd, _, _ := procGetConsoleWin.Call()
	if hwnd != 0 {
		const swHide = 0
		_, _, _ = procShowWindow.Call(hwnd, swHide)
	}
}

// setServiceChildProcAttr launches the supervised runner without a visible
// console window and in its own process group.
func setServiceChildProcAttr(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	const createNoWindow = 0x08000000
	cmd.SysProcAttr.CreationFlags |= syscall.CREATE_NEW_PROCESS_GROUP | createNoWindow
	cmd.SysProcAttr.HideWindow = true
}

// serviceJob holds a Windows Job Object with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
// so terminating the supervisor (e.g. via schtasks /End) immediately terminates
// the runner and any descendant processes it spawned.
type serviceJob struct {
	handle windows.Handle
}

func newServiceJob() *serviceJob {
	h, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	_, err = windows.SetInformationJobObject(
		h,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	)
	if err != nil {
		_ = windows.CloseHandle(h)
		return nil
	}
	return &serviceJob{handle: h}
}

func (j *serviceJob) Assign(pid int) {
	if j == nil || j.handle == 0 || pid <= 0 {
		return
	}
	const access = windows.PROCESS_SET_QUOTA | windows.PROCESS_TERMINATE
	proc, err := windows.OpenProcess(access, false, uint32(pid)) // #nosec G115 -- pid > 0
	if err != nil {
		return
	}
	defer func() { _ = windows.CloseHandle(proc) }()
	_ = windows.AssignProcessToJobObject(j.handle, proc)
}

func (j *serviceJob) Close() {
	if j == nil || j.handle == 0 {
		return
	}
	_ = windows.CloseHandle(j.handle)
	j.handle = 0
}
