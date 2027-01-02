//go:build windows

package verifyloop

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"
)

// StateLock holds an OS-enforced exclusive file lock on Windows (LockFileEx)
// so process crashes automatically release the lock without stale-file deadlocks.
type StateLock struct {
	file *os.File
	path string
}

type lockMetadata struct {
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"started_at"`
}

// AcquireStateLock acquires a non-blocking exclusive OS lock on state.lock.
func AcquireStateLock(stateDir string) (*StateLock, error) {
	if stateDir == "" {
		return nil, fmt.Errorf("acquire state lock: empty stateDir")
	}
	if err := os.MkdirAll(stateDir, 0o750); err != nil {
		return nil, fmt.Errorf("create state dir %s: %w", stateDir, err)
	}
	lockPath := filepath.Clean(LockFilePath(stateDir))
	// #nosec G304 -- opens state.lock inside configured stateDir
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file %s: %w", lockPath, err)
	}
	var ol windows.Overlapped
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY)
	if err := windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, &ol); err != nil {
		closeErr := f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, fmt.Errorf("another verify-loop process holds lock %s", lockPath)
		}
		return nil, fmt.Errorf("lock %s: %w (close=%v)", lockPath, err, closeErr)
	}
	payload, err := json.Marshal(lockMetadata{
		PID:       os.Getpid(),
		StartedAt: time.Now().UTC(),
	})
	if err != nil {
		unlockErr := windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
		closeErr := f.Close()
		return nil, fmt.Errorf("marshal lock metadata: %w (unlock=%v, close=%v)", err, unlockErr, closeErr)
	}
	if err := f.Truncate(0); err == nil {
		if _, seekErr := f.Seek(0, 0); seekErr == nil {
			if _, wErr := f.Write(append(payload, '\n')); wErr != nil {
				unlockErr := windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
				closeErr := f.Close()
				return nil, fmt.Errorf("write lock metadata: %w (unlock=%v, close=%v)", wErr, unlockErr, closeErr)
			}
		}
	}
	return &StateLock{file: f, path: lockPath}, nil
}

// Release unlocks and closes state.lock on Windows.
func (l *StateLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	var ol windows.Overlapped
	unlockErr := windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
	closeErr := f.Close()
	if unlockErr != nil {
		return unlockErr
	}
	return closeErr
}
