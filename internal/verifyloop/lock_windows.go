//go:build windows

package verifyloop

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// StateLock holds an exclusive lock file on Windows.
type StateLock struct {
	file *os.File
	path string
}

type lockMetadata struct {
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"started_at"`
}

// AcquireStateLock acquires an exclusive lock file via O_CREATE|O_EXCL on Windows.
func AcquireStateLock(stateDir string) (*StateLock, error) {
	if stateDir == "" {
		return nil, fmt.Errorf("acquire state lock: empty stateDir")
	}
	if err := os.MkdirAll(stateDir, 0o750); err != nil {
		return nil, fmt.Errorf("create state dir %s: %w", stateDir, err)
	}
	lockPath := filepath.Clean(LockFilePath(stateDir))
	// #nosec G304 -- opens state.lock inside configured stateDir
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("another verify-loop process holds lock %s", lockPath)
		}
		return nil, fmt.Errorf("create lock file %s: %w", lockPath, err)
	}
	payload, err := json.Marshal(lockMetadata{
		PID:       os.Getpid(),
		StartedAt: time.Now().UTC(),
	})
	if err != nil {
		closeErr := f.Close()
		remErr := os.Remove(lockPath)
		return nil, fmt.Errorf("marshal lock metadata: %w (close=%v, remove=%v)", err, closeErr, remErr)
	}
	if _, err := f.Write(append(payload, '\n')); err != nil {
		closeErr := f.Close()
		remErr := os.Remove(lockPath)
		return nil, fmt.Errorf("write lock metadata: %w (close=%v, remove=%v)", err, closeErr, remErr)
	}
	if err := f.Close(); err != nil {
		remErr := os.Remove(lockPath)
		return nil, fmt.Errorf("close lock file: %w (remove=%v)", err, remErr)
	}
	return &StateLock{path: lockPath}, nil
}

// Release removes the exclusive lock file on Windows.
func (l *StateLock) Release() error {
	if l == nil || l.path == "" {
		return nil
	}
	p := l.path
	l.path = ""
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
