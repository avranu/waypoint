//go:build windows

package verifyloop

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"time"
)

var errSymlinkRefused = errors.New("refusing to follow symlink")

func configureProcessGroup(_ *exec.Cmd) {}

func configureCommandCancel(cmd *exec.Cmd, containerName, dockerBin string, killGrace time.Duration) {
	if killGrace <= 0 {
		killGrace = 2 * time.Second
	}
	cmd.WaitDelay = killGrace + time.Second
	cmd.Cancel = func() error {
		var firstErr error
		if containerName != "" {
			stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := StopDockerContainer(stopCtx, containerName, dockerBin); err != nil {
				firstErr = err
			}
		}
		if cmd.Process != nil {
			if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				if firstErr == nil {
					firstErr = err
				}
			}
		}
		return firstErr
	}
}

func openNoFollowReadOnly(filePath string) (*os.File, error) {
	info, err := os.Lstat(filePath)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, errSymlinkRefused
	}
	// #nosec G304 -- validated local file read guarded by Lstat symlink check
	return os.Open(filePath)
}

func openNoFollowAppend(filePath string) (*os.File, error) {
	if info, err := os.Lstat(filePath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, errSymlinkRefused
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	// #nosec G304 -- validated host log path guarded by Lstat symlink check
	return os.OpenFile(filePath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
}

func isSymlinkLoopErr(err error) bool {
	return errors.Is(err, errSymlinkRefused)
}

func currentUIDGID() (int, int) {
	return 1000, 1000
}

func inspectHostProcessGroup(_ context.Context, _ int) (float64, string) {
	return 0, ""
}

func processGroupAlive(_ int) bool {
	return false
}

func processAlive(_ int) bool {
	return false
}
