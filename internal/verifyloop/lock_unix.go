//go:build unix

package verifyloop

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// StateLock holds an exclusive advisory kernel flock on state.lock.
type StateLock struct {
	file *os.File
	path string
}

type lockMetadata struct {
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"started_at"`
}

// AcquireStateLock acquires a non-blocking exclusive flock on <stateDir>/state.lock.
// Because the kernel releases flock automatically on process exit, there is zero
// stale-PID or zombie reclaim race.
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

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		holder := describeLockHolder(f)
		closeErr := f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			if holder != "" {
				return nil, fmt.Errorf("another verify-loop process holds lock %s (%s)", lockPath, holder)
			}
			return nil, fmt.Errorf("another verify-loop process holds lock %s", lockPath)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("flock %s: %w (close: %v)", lockPath, err, closeErr)
		}
		return nil, fmt.Errorf("flock %s: %w", lockPath, err)
	}

	meta := lockMetadata{
		PID:       os.Getpid(),
		StartedAt: time.Now().UTC(),
	}
	payload, err := json.Marshal(meta)
	if err != nil {
		if relErr := releaseLockFile(f); relErr != nil {
			return nil, fmt.Errorf("marshal lock metadata: %w (release: %v)", err, relErr)
		}
		return nil, fmt.Errorf("marshal lock metadata: %w", err)
	}
	payload = append(payload, '\n')
	if err := f.Truncate(0); err != nil {
		if relErr := releaseLockFile(f); relErr != nil {
			return nil, fmt.Errorf("truncate lock file %s: %w (release: %v)", lockPath, err, relErr)
		}
		return nil, fmt.Errorf("truncate lock file %s: %w", lockPath, err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		if relErr := releaseLockFile(f); relErr != nil {
			return nil, fmt.Errorf("seek lock file %s: %w (release: %v)", lockPath, err, relErr)
		}
		return nil, fmt.Errorf("seek lock file %s: %w", lockPath, err)
	}
	if _, err := f.Write(payload); err != nil {
		if relErr := releaseLockFile(f); relErr != nil {
			return nil, fmt.Errorf("write lock metadata %s: %w (release: %v)", lockPath, err, relErr)
		}
		return nil, fmt.Errorf("write lock metadata %s: %w", lockPath, err)
	}
	if err := f.Sync(); err != nil {
		if relErr := releaseLockFile(f); relErr != nil {
			return nil, fmt.Errorf("sync lock metadata %s: %w (release: %v)", lockPath, err, relErr)
		}
		return nil, fmt.Errorf("sync lock metadata %s: %w", lockPath, err)
	}

	return &StateLock{
		file: f,
		path: filepath.Clean(lockPath),
	}, nil
}

// Release unlocks and closes the lock file descriptor without unlinking the
// inode (unlinking an flock'd file opens an inode replacement race).
func (l *StateLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	return releaseLockFile(f)
}

func releaseLockFile(f *os.File) error {
	unlockErr := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	closeErr := f.Close()
	if unlockErr != nil {
		return unlockErr
	}
	return closeErr
}

func describeLockHolder(f *os.File) string {
	data, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil || len(data) == 0 {
		return ""
	}
	var meta lockMetadata
	if err := json.Unmarshal(data, &meta); err == nil && meta.PID > 0 {
		return fmt.Sprintf("pid=%d, started=%s", meta.PID, meta.StartedAt.Format(time.RFC3339))
	}
	return strings.TrimSpace(string(data))
}
