//go:build !unix

package db

import "errors"

// DiskSpace is unavailable on non-Unix platforms.
func DiskSpace(dir string) (free, total int64, err error) {
	return 0, 0, errors.New("disk space isn't read on this system")
}
