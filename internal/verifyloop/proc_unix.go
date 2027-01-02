//go:build unix

package verifyloop

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// configureProcessGroup starts the child in its own session and process group
// (Setsid: true) so cancellation can signal -pgid cleanly before cmd.Wait().
func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
	}
}

// configureCommandCancel wires cmd.Cancel so that when ctx cancels or times out
// BEFORE cmd.Wait() returns, the child's entire process group (-pgid) receives
// SIGTERM immediately (before any Docker CLI stop call to eliminate PID-reuse
// windows), any Docker container is forcibly removed, and remaining processes
// receive SIGKILL after killGrace.
func configureCommandCancel(cmd *exec.Cmd, containerName, dockerBin string, killGrace time.Duration) {
	if killGrace <= 0 {
		killGrace = 2 * time.Second
	}
	cmd.WaitDelay = killGrace + time.Second
	cmd.Cancel = func() error {
		var firstErr error
		pid := 0
		processActive := false
		if cmd.Process != nil && cmd.Process.Pid > 1 {
			if err := cmd.Process.Signal(syscall.Signal(0)); !errors.Is(err, os.ErrProcessDone) {
				pid = cmd.Process.Pid
				processActive = true
				if sigErr := signalProcessGroup(pid, syscall.SIGTERM); sigErr != nil {
					firstErr = sigErr
				}
			}
		}
		if containerName != "" {
			stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := StopDockerContainer(stopCtx, containerName, dockerBin); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if !processActive {
			return firstErr
		}
		deadline := time.Now().Add(killGrace)
		for time.Now().Before(deadline) {
			if !processGroupAlive(pid) {
				return firstErr
			}
			time.Sleep(25 * time.Millisecond)
		}
		if processGroupAlive(pid) {
			if sigErr := signalProcessGroup(pid, syscall.SIGKILL); sigErr != nil && firstErr == nil {
				firstErr = sigErr
			}
		}
		return firstErr
	}
}

func signalProcessGroup(pid int, sig syscall.Signal) error {
	if pid <= 1 {
		return nil
	}
	err := syscall.Kill(-pid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func processGroupAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	err := syscall.Kill(-pid, 0)
	if err == nil || errors.Is(err, syscall.EPERM) {
		return true
	}
	return false
}

func processAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func openNoFollowReadOnly(filePath string) (*os.File, error) {
	// #nosec G304 -- validated local file read guarded with O_NOFOLLOW|O_NONBLOCK (prevents FIFO deadlock)
	return os.OpenFile(filePath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

func openNoFollowAppend(filePath string) (*os.File, error) {
	// #nosec G304 -- validated host log path guarded with O_NOFOLLOW
	return os.OpenFile(filePath, os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
}

func isSymlinkLoopErr(err error) bool {
	return errors.Is(err, syscall.ELOOP)
}

func currentUIDGID() (int, int) {
	return os.Getuid(), os.Getgid()
}

func inspectHostProcessGroup(ctx context.Context, pid int) (float64, string) {
	if pid <= 1 {
		return 0, ""
	}
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// #nosec G204 -- intentional ps inspection of owned child process group ID (integer)
	out, err := exec.CommandContext(qctx, "ps", "-o", "pid=,ppid=,pcpu=,etime=,args=", "-g", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0, ""
	}
	trimmed := strings.TrimSpace(string(out))
	var totalCPU float64
	for _, line := range strings.Split(trimmed, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 {
			if v, parseErr := strconv.ParseFloat(fields[2], 64); parseErr == nil {
				totalCPU += v
			}
		}
	}
	return totalCPU, trimmed
}
