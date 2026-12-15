package main

import (
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

// Something on a machine compresses a Claude Code transcript X.jsonl to
// X.jsonl.gz about a day after its session (WP-2397). X.jsonl.gz is the same
// transcript as X.jsonl: every local reader names a transcript by its logical
// path (X.jsonl, which is also the key of all saved state and of the archive)
// and goes through statTranscript and openTranscriptFile, which find whichever
// form is on disk. When both exist the .jsonl wins: it is the live one.
// Offsets and sizes are always those of the uncompressed stream.
//
// A .jsonl.gz has one size: the one its gzip trailer gives. That is exact
// for a file of one member under 4 GiB, which is what the compressor writes
// (every one of 25,629 found on a machine). A file whose stream does not end
// where its trailer says (several members, over 4 GiB, cut short, corrupt)
// is refused, with a *refusedTranscript, by every reader that keeps its place
// in a file: the archiver (which names it as unreadable_file), the usage sync
// and the burn meter. Each keeps a gzMark beside its offset, because an offset
// cannot say that a refused file has nothing more to give: without the mark
// the file looks unread for ever.

const (
	transcriptExt   = ".jsonl"
	transcriptGzExt = ".jsonl.gz"
	// transcriptReadBuf is the buffer transcript readers read through.
	transcriptReadBuf = 1 << 20
	// transcriptGzWindow is how much of what a gzip reader produced is kept,
	// so that a reader which steps back a little (the archiver's tail hash
	// after a piece, a buffered section reader restarting at a line end) does
	// not make it decompress again from the start. Derived: twice the buffer
	// archive pieces are read through.
	transcriptGzWindow = 2 * transcriptReadBuf
	// transcriptMaxUnpacked bounds a gzip transcript: one over 4 GiB unpacked
	// is not one Claude Code wrote (and the trailer's size field is 32 bits,
	// so verify refuses it).
	transcriptMaxUnpacked = 4 << 30
)

// transcriptName splits a file name that is a transcript, plain or gzipped,
// into its stem. ok is false for any other name.
func transcriptName(name string) (stem string, gz, ok bool) {
	if s, found := strings.CutSuffix(name, transcriptGzExt); found {
		return s, true, true
	}
	if s, found := strings.CutSuffix(name, transcriptExt); found {
		return s, false, true
	}
	return "", false, false
}

// logicalTranscript maps X.jsonl.gz to X.jsonl, and leaves any other path.
func logicalTranscript(p string) string {
	if s, found := strings.CutSuffix(p, transcriptGzExt); found {
		return s + transcriptExt
	}
	return p
}

// transcriptInfo is where a transcript is now: the file that holds it and
// its size once unpacked.
type transcriptInfo struct {
	Logical string
	Real    string
	Gz      bool
	Size    int64 // uncompressed
	Mod     time.Time
	Info    os.FileInfo // of Real
}

// lstatTranscript finds the file for a logical path without reading it: the
// size is the file's own (compressed for a .gz).
func lstatTranscript(logical string) (os.FileInfo, string, bool, error) {
	logical = logicalTranscript(logical)
	fi, err := os.Lstat(logical) // #nosec G703 -- a transcript path Claude Code gave, or the user named
	if err == nil || !errors.Is(err, os.ErrNotExist) || !strings.HasSuffix(logical, transcriptExt) {
		return fi, logical, false, err
	}
	gp := logical + ".gz"
	gi, gerr := os.Lstat(gp) // #nosec G703 -- the transcript path plus .gz
	if gerr != nil {
		return nil, logical, false, err // the .jsonl's error: that is the name that was asked for
	}
	return gi, gp, true, nil
}

// statTranscript finds a transcript by its logical path and says how large it
// is once unpacked. A .gz's size is read from the 4 bytes at its end: exact
// for any .gz that can be read (see verify).
func statTranscript(logical string) (transcriptInfo, error) {
	fi, real, gz, err := lstatTranscript(logical)
	if err != nil {
		return transcriptInfo{}, err
	}
	t := transcriptInfo{Logical: logicalTranscript(logical), Real: real, Gz: gz, Size: fi.Size(), Mod: fi.ModTime(), Info: fi}
	if gz && fi.Mode().IsRegular() {
		if t.Size, err = gzUnpackedSize(real, fi.Size()); err != nil {
			return transcriptInfo{}, err
		}
	}
	return t, nil
}

// gzUnpackedSize reads the size a gzip file says it unpacks to (ISIZE, the
// last 4 bytes). It is the transcript's size; whoever sends or counts the
// bytes of a file checks first, with verify, that the stream agrees.
func gzUnpackedSize(path string, packed int64) (int64, error) {
	if packed < 18 {
		return 0, &refusedTranscript{packed, fmt.Errorf("%s is too short to be a gzip file", path)}
	}
	f, err := os.Open(path) // #nosec G304 G703 -- a transcript Claude Code's host compressed
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	var b [4]byte
	if _, err := f.ReadAt(b[:], packed-4); err != nil {
		return 0, err
	}
	return int64(binary.LittleEndian.Uint32(b[:])), nil
}

// refusedTranscript is the error for a .jsonl.gz that is not one whole gzip
// member ending where its trailer says. It stays so until the file changes; a
// failure to read the disk is not one.
type refusedTranscript struct {
	packed int64 // the .gz's own size
	why    error
}

func (r *refusedTranscript) Error() string { return r.why.Error() }
func (r *refusedTranscript) Unwrap() error { return r.why }

// gzMark is what a reader that keeps its place in a transcript remembers of
// its .jsonl.gz. A compressed file does not change, so one that still has the
// size it was marked at is as it was found.
type gzMark struct {
	// ZSize is the .gz's own size when it was checked (0: never, or the
	// transcript was plain).
	ZSize int64 `json:"zsize,omitempty"`
	// ZRefused: it was refused, and has nothing to give.
	ZRefused bool `json:"zrefused,omitempty"`
}

// accept marks a .gz that verify passed; a plain transcript clears the mark.
func (m *gzMark) accept(t transcriptInfo) {
	*m = gzMark{}
	if t.Gz {
		m.ZSize = t.Info.Size()
	}
}

// refuse marks the .gz when err is a refusal of it, and says whether it is.
func (m *gzMark) refuse(err error) bool {
	var r *refusedTranscript
	if !errors.As(err, &r) {
		return false
	}
	*m = gzMark{ZSize: r.packed, ZRefused: true}
	return true
}

// accepted and refused say whether the .gz of that size is the one marked.
func (m gzMark) accepted(gz bool, packed int64) bool {
	return gz && !m.ZRefused && m.ZSize != 0 && m.ZSize == packed
}

func (m gzMark) refused(gz bool, packed int64) bool {
	return gz && m.ZRefused && m.ZSize == packed
}

// transcriptHandle is an open transcript, plain or gzipped: random access
// into the unpacked stream.
type transcriptHandle struct {
	io.ReaderAt
	transcriptInfo
	close func() error
}

func (h *transcriptHandle) Close() error { return h.close() }

// Reader reads the whole unpacked transcript from the start. A gzip one is
// read to the end of its stream: a reader that does not verify first sees all
// of a file that verify would refuse.
func (h *transcriptHandle) Reader() io.Reader {
	if h.Gz {
		return io.NewSectionReader(h.ReaderAt, 0, transcriptMaxUnpacked)
	}
	return io.NewSectionReader(h.ReaderAt, 0, h.Size)
}

// verify checks that a gzip transcript's stream is whole and ends exactly at
// Size, its trailer's size, by decompressing it: at most Size+1 bytes, so a
// stream that runs on (several members, over 4 GiB) costs no more than one
// that does not. One that does not is a *refusedTranscript. A plain transcript
// has nothing to check.
func (h *transcriptHandle) verify() error {
	g, ok := h.ReaderAt.(*gzReaderAt)
	if !ok {
		return nil
	}
	n, err := g.unpackedLen(h.Size + 1)
	var disk *os.PathError
	switch {
	case errors.As(err, &disk):
		return err // the file could not be read: it may be whole
	case err != nil:
		err = fmt.Errorf("%s: %w", h.Real, err)
	case n > h.Size:
		err = fmt.Errorf("%s unpacks to more than the %d bytes its trailer gives (several gzip members, or over 4 GiB)", h.Real, h.Size)
	case n < h.Size:
		err = fmt.Errorf("%s unpacks to %d bytes, its trailer gives %d", h.Real, n, h.Size)
	default:
		return nil
	}
	return &refusedTranscript{h.Info.Size(), err}
}

// openTranscriptFile opens a transcript by its logical path, preferring the
// .jsonl. It refuses a link, as openRegularTranscript does.
func openTranscriptFile(logical string) (*transcriptHandle, error) {
	logical = logicalTranscript(logical)
	fh, err := openRegularTranscript(logical)
	if err == nil {
		fi, serr := fh.Stat()
		if serr != nil {
			_ = fh.Close()
			return nil, serr
		}
		return &transcriptHandle{ReaderAt: fh, transcriptInfo: transcriptInfo{Logical: logical, Real: logical, Size: fi.Size(), Mod: fi.ModTime(), Info: fi}, close: fh.Close}, nil
	}
	if !errors.Is(err, os.ErrNotExist) || !strings.HasSuffix(logical, transcriptExt) {
		return nil, err
	}
	gp := logical + ".gz"
	gh, gerr := openRegularTranscript(gp)
	if gerr != nil {
		return nil, err
	}
	fi, serr := gh.Stat()
	if serr != nil {
		_ = gh.Close()
		return nil, serr
	}
	size, serr := gzUnpackedSize(gp, fi.Size())
	if serr != nil {
		_ = gh.Close()
		return nil, serr
	}
	g := &gzReaderAt{f: gh}
	return &transcriptHandle{ReaderAt: g, transcriptInfo: transcriptInfo{Logical: logical, Real: gp, Gz: true, Size: size, Mod: fi.ModTime(), Info: fi}, close: g.Close}, nil
}

// gzReaderAt is an io.ReaderAt over a gzip stream. It is meant for readers
// that go forward (and back a little): a read before the point it has reached
// and the window it keeps starts the stream again.
type gzReaderAt struct {
	mu     sync.Mutex
	f      *os.File
	zr     *gzip.Reader
	pos    int64  // unpacked bytes produced so far
	win    []byte // the last of them, ending at pos
	winOff int64  // where win starts
}

func (g *gzReaderAt) Close() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.zr != nil {
		_ = g.zr.Close()
		g.zr = nil
	}
	return g.f.Close()
}

// unpackedLen decompresses the stream from the start, to its end or to limit
// bytes, whichever is first, and says how many bytes that was. A stream that
// ends cleanly before limit is no error.
func (g *gzReaderAt) unpackedLen(limit int64) (int64, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.restart(); err != nil {
		return 0, err
	}
	n, err := io.CopyN(io.Discard, g.zr, limit)
	g.pos, g.winOff, g.win = n, n, g.win[:0]
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return n, err
}

// readStream fills p from the stream. It ends with io.EOF when the stream
// ends cleanly, and with the reader's own error (io.ErrUnexpectedEOF for one
// cut short) when it does not: io.ReadFull would call both unexpected.
func readStream(zr io.Reader, p []byte) (int, error) {
	n := 0
	for n < len(p) {
		k, err := zr.Read(p[n:])
		n += k
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

func (g *gzReaderAt) restart() error {
	if _, err := g.f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if g.zr == nil {
		zr, err := gzip.NewReader(g.f)
		if err != nil {
			return err
		}
		g.zr = zr
	} else if err := g.zr.Reset(g.f); err != nil {
		return err
	}
	g.pos, g.winOff, g.win = 0, 0, g.win[:0]
	return nil
}

// ReadAt implements io.ReaderAt.
func (g *gzReaderAt) ReadAt(p []byte, off int64) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if off < 0 || off >= transcriptMaxUnpacked {
		return 0, io.EOF
	}
	n := 0
	for n < len(p) {
		cur := off + int64(n)
		if g.zr != nil && cur >= g.winOff && cur < g.pos {
			n += copy(p[n:], g.win[cur-g.winOff:])
			continue
		}
		if g.zr == nil || cur < g.winOff {
			if err := g.restart(); err != nil {
				return n, err
			}
		}
		if cur > g.pos {
			skipped, err := io.CopyN(io.Discard, g.zr, cur-g.pos)
			g.pos += skipped
			g.winOff, g.win = g.pos, g.win[:0]
			if err != nil {
				return n, err
			}
		}
		want := len(p) - n
		start := len(g.win)
		g.win = append(g.win, make([]byte, want)...)
		k, err := readStream(g.zr, g.win[start:])
		g.win = g.win[:start+k]
		g.pos += int64(k)
		n += copy(p[n:], g.win[start:start+k])
		if over := len(g.win) - transcriptGzWindow; over > 0 {
			g.win = append(g.win[:0], g.win[over:]...)
			g.winOff += int64(over)
		}
		if err != nil {
			return n, err
		}
	}
	return n, nil
}
