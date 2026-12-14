package scout

import (
	"errors"
	"fmt"
	"io"
	"os"
)

// ErrNotRegular reports a path that isn't (or is no longer) a regular file.
var ErrNotRegular = errors.New("path is not a regular file")

// OpenRegular opens name with open, without waiting on a FIFO's writer, and
// returns it only if the opened file is a regular one. A path checked as a
// regular file can be swapped for a FIFO before it is opened; a plain open
// would then block until a writer appears, and the check after it would never
// run. Opened non-blocking, the FIFO is seen by fstat for what it is.
func OpenRegular(open func(flag int) (*os.File, error)) (*os.File, os.FileInfo, error) {
	f, err := open(os.O_RDONLY | openNonblock)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, ErrNotRegular
	}
	return f, st, nil
}

// readRegularFile reads the regular file at path, refusing anything else and,
// when limit > 0, any file longer than limit bytes.
func readRegularFile(path string, limit int64) ([]byte, error) {
	f, _, err := OpenRegular(func(flag int) (*os.File, error) {
		return os.OpenFile(path, flag, 0) // #nosec G304 -- callers confine path to the checkout
	})
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var r io.Reader = f
	if limit > 0 {
		r = io.LimitReader(f, limit+1)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	if limit > 0 && int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: more than %d bytes", errFileTooLarge, limit)
	}
	return data, nil
}

var errFileTooLarge = errors.New("file too large")
