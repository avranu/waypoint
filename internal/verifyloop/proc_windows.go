//go:build windows

package verifyloop

import (
	"os"
	"os/exec"
	"syscall"
)

func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x00000200}
}

func killProcessGroupSafe(pid int) {
	if pid <= 1 {
		return
	}
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}

// processLiveness conservatively reports live on Windows unless the process
// handle cannot be opened.
func processLiveness(pid int) (string, error) {
	if pid <= 1 {
		return "dead", nil
	}
	h, err := syscall.OpenProcess(syscall.PROCESS_QUERY_INFORMATION, false, uint32(pid))
	if err != nil {
		return "dead", nil
	}
	var code uint32
	gerr := syscall.GetExitCodeProcess(h, &code)
	_ = syscall.CloseHandle(h)
	if gerr != nil || code == 259 { // STILL_ACTIVE
		return "live", nil
	}
	return "dead", nil
}
