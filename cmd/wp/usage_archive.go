package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/harness"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

const (
	archiveStateFile = "usage-archive.json"
	// archiveTailLen: the bytes before the offset that are hashed on every
	// pass. Chosen, not measured: enough to tell a different ending, cheap to
	// read for every file.
	archiveTailLen  = 64
	archiveBackfill = 30 * 24 * time.Hour
	// archiveRetryHeld: chosen, not measured. A refusal that will not change
	// is not worth a request on every hook; a day finds a fixed server, and
	// is how long a learned piece cap is kept.
	archiveRetryHeld = 24 * time.Hour
	archiveBusy      = "another pass is running"
	// archiveFullHold: chosen, not measured. A full archive is a person's to
	// fix, so a hook's pass asks again an hour later and not on every turn.
	archiveFullHold = time.Hour
	archiveFullStop = "the server's transcript archive is full (its size cap); held until there is room"
	archiveNoneStop = "this server keeps no transcript archive"
	// archiveAgain is the marker a pass that found the lock taken leaves for
	// the holder: bytes appended after the holder listed its files are sent
	// by one more look before it ends.
	archiveAgain = "usage-archive.again"
	// archiveFailStop: uploads that fail this many times in a row end the
	// pass. Chosen, not measured: one failure can be a blip, three in a row
	// mean the network or the server is down, and each further try costs an
	// upload timeout.
	archiveFailStop = 3
	// archiveAgainRounds: extra passes a holder runs for notes. Chosen, not
	// measured: only a bound, so a busy writer cannot keep a pass going.
	archiveAgainRounds = 3
)

// Limits that tests lower. archiveMaxLine and archivePieceSize together stay
// under core.TranscriptMaxPiece (a piece is cut after the line that crosses
// archivePieceSize), and archiveGzipCap is what the server takes.
var (
	// archiveMaxLine: derived. With archivePieceSize it must stay under the
	// server's cap on a piece's raw size, core.TranscriptMaxPiece (64 MiB). It
	// is checked on the line as sent, after redaction (which can lengthen it:
	// a 1-character secret becomes "***"), as well as on the raw line; a line
	// over it either way is replaced by a stub (WP-1466).
	archiveMaxLine = 48 << 20
	// archivePieceSize: raw bytes per piece, cut at a line end. Chosen, not
	// measured: large enough that most sessions are one piece, small enough
	// that a refused or failed piece is cheap to send again.
	archivePieceSize = 8 << 20
	// archiveMaxPieces: pieces for one file in one pass. Chosen, not
	// measured: only a bound so one file cannot hold a pass for ever (about
	// 8 GiB at archivePieceSize); the rest goes next time.
	archiveMaxPieces = 1000
	archiveGzipCap   = core.TranscriptMaxUpload
	// archiveHookLimit is how long after a hook's sync began its archive pass
	// may start new uploads. Derived from the hook's timeout
	// (usageHookTimeout, 30 s): this, archiveHookFloor and
	// archiveReportHookTimeout must add up to less than it (a test holds
	// that), or Claude Code kills the pass mid-upload.
	archiveHookLimit = 15 * time.Second
	// archivePassLimit is a manual pass's limit. Chosen, not measured: long
	// enough for a large backfill to make progress, short enough to end well
	// inside the lock's 30 minutes before it is taken as stale.
	archivePassLimit = 10 * time.Minute
	// archiveUploadFloor: an upload that began just before the end of a manual
	// pass may run this long past it. Chosen, not measured.
	archiveUploadFloor = 15 * time.Second
	// archiveHookFloor is archiveUploadFloor for a hook's pass; derived from
	// the hook's timeout like archiveHookLimit.
	archiveHookFloor = 5 * time.Second
	// archiveReportHookTimeout bounds the status post of a hook's pass (a
	// manual pass uses archiveReportTimeout); derived like archiveHookLimit.
	archiveReportHookTimeout = 5 * time.Second
	archiveReportTimeout     = 30 * time.Second
	// archiveHookMargin is kept clear of the hook's timeout when the status post
	// is bounded by what is left of it. Chosen, not measured.
	archiveHookMargin = 500 * time.Millisecond
	archiveRedact     = redactTranscriptLineCounted
	archiveNow        = time.Now
	// archivePassDuration is how long a pass that began at start took.
	archivePassDuration = func(start time.Time) time.Duration { return time.Since(start) }
)

// archiveRefresh: the status is posted again when the last report is this
// old, even if nothing changed. The server counts a machine whose usage sync
// arrives long after its last status as waiting (audit 1218.10), and the
// client posts only on change, so without this a healthy idle machine would
// look like one that stopped reporting.
const archiveRefresh = 12 * time.Hour

type archiveFileState struct {
	Off     int64  `json:"off"`               // the server's copy ends here (a line end)
	Size    int64  `json:"size,omitempty"`    // the file's size when a pass last looked: bytes past Off were unsent if it is deleted
	FP      string `json:"fp,omitempty"`      // hash of the file's first line (at most 256 bytes)
	Gen     int    `json:"gen,omitempty"`     // the generation of the server's copy this continues
	Tail    string `json:"tail,omitempty"`    // hash of the bytes just before Off ("" is not known)
	Last    int64  `json:"sent_at,omitempty"` // ms of the last piece
	Held    string `json:"held,omitempty"`    // the server refused a piece for good: its words
	HeldAt  int64  `json:"held_at,omitempty"` // ms; tried again after archiveRetryHeld
	Session string `json:"session,omitempty"` // recorded session id (avoids path-guessing on recovery)
	Kind    string `json:"kind,omitempty"`    // recorded transcript kind
	FileKey string `json:"file_key,omitempty"`
	// The .jsonl.gz that was checked: an accepted one that is all sent, and a
	// refused one (named once as unreadable_file), are not opened again.
	gzMark
}

// archiveDroppedKeep bounds the files named in the state: the bound the
// server keeps, so what is kept here is what the report shows.
const archiveDroppedKeep = core.MaxTranscriptDroppedFiles

// archiveDroppedFile names one file that something was dropped from, so a
// count ("22 deleted_unsent") can be traced to what was lost (WP-2397).
type archiveDroppedFile struct {
	Reason  string `json:"reason"`
	Path    string `json:"path"`
	Session string `json:"session,omitempty"`
	Size    int64  `json:"size"` // the file's size (uncompressed) when last seen
	Off     int64  `json:"off"`  // where the server's copy ended
	At      int64  `json:"at"`   // ms
}

type archiveState struct {
	Files    map[string]*archiveFileState     `json:"files"`
	OpenCode map[string]*archiveOpenCodeState `json:"opencode,omitempty"`
	// Dropped counts, since this machine began, what was not archived and why.
	Dropped map[string]int64 `json:"dropped,omitempty"`
	// DroppedFiles names the latest files behind Dropped's file-level reasons
	// (deleted_unsent, unreadable_file, refused, out_of_sync), newest last, at
	// most archiveDroppedKeep. Counts in Dropped keep their meaning.
	DroppedFiles []archiveDroppedFile `json:"dropped_files,omitempty"`
	// Reported is the last status the server was told.
	Reported string `json:"reported,omitempty"`
	// ReportedAt is when (ms) a status was last posted, for the refresh.
	ReportedAt int64 `json:"reported_at,omitempty"`
	// FullAt is when (ms) the server last said its archive is full; a hook's
	// passes make no uploads for archiveFullHold after that.
	FullAt int64 `json:"full_at,omitempty"`
	// NoneAt is when (ms) the server last said it keeps no archive (501);
	// a hook's passes make no uploads for archiveFullHold after that.
	NoneAt int64 `json:"none_at,omitempty"`
	// PieceCap is the largest piece (raw bytes) learned from a 413 (a proxy's
	// body limit); PieceCapAt is when (ms) it last got smaller. It is
	// forgotten after archiveRetryHeld so a raised limit is found.
	PieceCap   int64 `json:"piece_cap,omitempty"`
	PieceCapAt int64 `json:"piece_cap_at,omitempty"`
	// Cut counts the passes that ended before the end, since this machine began.
	Cut int64 `json:"cut,omitempty"`
	// PassMax is the longest hook pass (ms) this machine has run.
	PassMax int64 `json:"pass_max_ms,omitempty"`
	reset   bool
}

// loadArchiveState reads the state. The file is scratch data (the server
// answers where its copy of each file ends): one that is not valid JSON is
// started over, which reset says.
func loadArchiveState(dir string) (archiveState, error) {
	var s archiveState
	b, err := os.ReadFile(filepath.Join(dir, archiveStateFile)) // #nosec G304 -- our own state file
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return archiveState{}, err
	default:
		if err := json.Unmarshal(b, &s); err != nil {
			s = archiveState{reset: true}
		}
	}
	if s.Files == nil {
		s.Files = map[string]*archiveFileState{}
	}
	if s.OpenCode == nil {
		s.OpenCode = map[string]*archiveOpenCodeState{}
	}
	if s.Dropped == nil {
		s.Dropped = map[string]int64{}
	}
	return s, nil
}

// archiveResult is what an archive pass did.
type archiveResult struct {
	Files        int              `json:"files"`  // transcripts considered
	Pieces       int              `json:"pieces"` // stored
	RawBytes     int64            `json:"raw_bytes"`
	SentBytes    int64            `json:"sent_bytes"` // compressed, on the wire
	Rewritten    int              `json:"rewritten,omitempty"`
	PendingBytes int64            `json:"pending_bytes"`
	PendingFiles int              `json:"pending_files"`
	Dropped      map[string]int64 `json:"dropped,omitempty"` // this pass
	Stopped      string           `json:"stopped,omitempty"` // why the pass ended before the end
	Elapsed      string           `json:"elapsed"`
	ElapsedMS    int64            `json:"elapsed_ms"`
	// OlderFiles and OlderBytes: transcripts outside the window with no state,
	// never uploaded and not pending (a manual pass without --all counts them).
	OlderFiles int   `json:"older_files,omitempty"`
	OlderBytes int64 `json:"older_bytes,omitempty"`
}

// archiveEnabled: WP_USAGE_ARCHIVE=off turns the upload off on a machine.
func archiveEnabled() bool {
	switch strings.ToLower(os.Getenv("WP_USAGE_ARCHIVE")) {
	case "off", "0", "false", "no":
		return false
	}
	return true
}

// archiveFileKey names a transcript within its session: main, or the path
// under the session's directory (subagents/agent-x.jsonl, or one a workflow
// started: subagents/workflows/<id>/agent-x.jsonl).
func archiveFileKey(f usageFile) string {
	if f.FileKey != "" {
		return f.FileKey
	}
	if f.Main {
		return "main"
	}
	sep := string(filepath.Separator)
	marker := sep + f.Session + sep + "subagents" + sep
	if i := strings.LastIndex(f.Path, marker); i >= 0 {
		return filepath.ToSlash(f.Path[i+len(sep+f.Session+sep):])
	}
	return "subagents/" + filepath.Base(f.Path)
}

// archiveFileOfPath is the usageFile of a transcript known only by its path
// (one in the state): a sub-agent's is under <session>/subagents/.
func archiveFileOfPath(p string) usageFile {
	if hf, ok := harnessFileOfPath(p); ok {
		return hf
	}
	sep := string(filepath.Separator)
	if i := strings.LastIndex(p, sep+"subagents"+sep); i >= 0 {
		return usageFile{Path: p, Session: filepath.Base(p[:i]), Kind: subagentType(p)}
	}
	return usageFile{Path: p, Session: strings.TrimSuffix(filepath.Base(p), ".jsonl"), Kind: "main", Main: true}
}

// archiveFileFromState reconstructs a usageFile from usage-archive.json,
// preferring saved Session/Kind/FileKey metadata over path heuristics.
func archiveFileFromState(p string, fs *archiveFileState) usageFile {
	if fs != nil && fs.Session != "" && fs.Kind != "" {
		return usageFile{
			Path:    p,
			Session: fs.Session,
			Kind:    fs.Kind,
			FileKey: fs.FileKey,
			Main:    fs.FileKey == "" || fs.FileKey == "main",
		}
	}
	return archiveFileOfPath(p)
}

type archiver struct {
	ctx          context.Context
	c            *cli
	st           archiveState
	res          *archiveResult
	dry          bool
	deadline     time.Time
	fails        int
	known        []string
	stop         string
	full         bool
	quiet        bool
	hook         bool
	hookSessions map[string]bool
	syncStart    time.Time
	pieceCap     int
}

func (a *archiver) addHookSession(id string) {
	if s := strings.TrimSpace(id); s != "" {
		if a.hookSessions == nil {
			a.hookSessions = map[string]bool{}
		}
		a.hookSessions[harness.SanitizeSessionID(s)] = true
	}
}

func (a *archiver) hasHookSessions() bool {
	return len(a.hookSessions) > 0
}

// hookSessionMatches reports whether id is any session queued for immediate
// hook archiving (either the caller's session or one handed off via the again
// marker while this process held usage-archive.lock).
func (a *archiver) hookSessionMatches(id string) bool {
	return len(a.hookSessions) > 0 && a.hookSessions[harness.SanitizeSessionID(id)]
}

var archiveAgainMu sync.Mutex

type archiveAgainReq struct {
	Full     bool
	Sessions []string
	Files    []string
}

func withArchiveAgainLock(path string, fn func()) {
	archiveAgainMu.Lock()
	defer archiveAgainMu.Unlock()
	if lf, err := os.OpenFile(path+".flock", os.O_CREATE|os.O_RDWR, 0o600); err == nil { // #nosec G304 -- our own lock-sibling flock
		defer func() { _ = lf.Close() }()
		if unlock, err := fileLock(lf); err == nil {
			defer unlock()
		}
	}
	fn()
}

func recordArchiveAgain(path string, o usageSyncOptions) {
	withArchiveAgainLock(path, func() {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) // #nosec G304 -- our own lock-sibling marker
		if err != nil {
			return
		}
		defer func() { _ = f.Close() }()
		if !o.OnlyFiles {
			_, _ = f.WriteString("full\n")
			return
		}
		wrote := false
		if s := strings.TrimSpace(o.HookSession); s != "" {
			_, _ = f.WriteString("session:" + s + "\n")
			wrote = true
		}
		for _, p := range o.Files {
			if s := strings.TrimSpace(p); s != "" {
				_, _ = f.WriteString("file:" + s + "\n")
				wrote = true
			}
		}
		if !wrote {
			_, _ = f.WriteString("full\n")
		}
	})
}

func consumeArchiveAgain(path string) (found bool, req archiveAgainReq) {
	withArchiveAgainLock(path, func() {
		b, err := os.ReadFile(path) // #nosec G304 -- our own lock-sibling marker
		if err != nil {
			return
		}
		_ = os.Remove(path)
		found = true
		sawLine := false
		for _, line := range strings.Split(string(b), "\n") {
			s := strings.TrimSpace(line)
			if s == "" {
				continue
			}
			sawLine = true
			switch {
			case s == "full":
				req.Full = true
			case strings.HasPrefix(s, "session:"):
				if id := strings.TrimSpace(strings.TrimPrefix(s, "session:")); id != "" {
					req.Sessions = append(req.Sessions, id)
				}
			case strings.HasPrefix(s, "file:"):
				if fp := strings.TrimSpace(strings.TrimPrefix(s, "file:")); fp != "" {
					req.Files = append(req.Files, fp)
				}
			default:
				req.Full = true
				req.Sessions = append(req.Sessions, s)
			}
		}
		if !sawLine {
			// A 0-byte usage-archive.again marker (from an older wp or test)
			// requests a full follow-up pass.
			req.Full = true
		}
	})
	return found, req
}

// bound is the caller's context for the pass, or the background one.
func (a *archiver) bound() context.Context {
	if a.ctx == nil {
		return context.Background()
	}
	return a.ctx
}

func (a *archiver) drop(reason string) {
	a.st.Dropped[reason]++
	a.res.Dropped[reason]++
}

// nameDrop remembers which file a drop was of (the count is drop's).
func (a *archiver) nameDrop(reason, path, session string, size, off int64) {
	if session == "" {
		session = archiveFileOfPath(path).Session
	}
	// A drop that repeats every pass (a file that stays unreadable) is one
	// entry, kept where it is with the time it was first seen: repeats must
	// not push out the names of one-off drops, which cannot be found again.
	for i := range a.st.DroppedFiles {
		if d := &a.st.DroppedFiles[i]; d.Reason == reason && d.Path == path {
			d.Session, d.Size, d.Off = session, size, off
			return
		}
	}
	a.st.DroppedFiles = append(a.st.DroppedFiles, archiveDroppedFile{Reason: reason, Path: path, Session: session, Size: size, Off: off, At: archiveNow().UnixMilli()})
	if over := len(a.st.DroppedFiles) - archiveDroppedKeep; over > 0 {
		a.st.DroppedFiles = append([]archiveDroppedFile(nil), a.st.DroppedFiles[over:]...)
	}
}

func (a *archiver) save() error {
	return writeJSON(filepath.Join(a.c.dir, archiveStateFile), a.st)
}

// usageArchive uploads what the server does not yet hold of the transcripts
// under root (see the discovery rule above; o.Files only puts their sessions
// first). Errors are for the caller to report; the pass itself counts what it
// could not do. syncStart is when the whole sync began: a hook's pass ends
// archiveHookLimit after it, so the hour counts' upload before it is part of
// the bound, not extra.
func usageArchive(c *cli, o usageSyncOptions, root string, syncStart time.Time) (*archiveResult, error) {
	started := archiveNow()
	res := &archiveResult{Dropped: map[string]int64{}}
	again := filepath.Join(c.dir, archiveAgain)
	passOpts := o
	if len(o.Files) > 0 {
		passOpts.Files = append([]string(nil), o.Files...)
	}
	var initialReq archiveAgainReq
	if !o.DryRun {
		unlock, ok := tryLock(filepath.Join(c.dir, "usage-archive.lock"), 30*time.Minute)
		if !ok {
			recordArchiveAgain(again, o)
			res.Stopped = archiveBusy
			return res, nil
		}
		defer unlock()
		_, initialReq = consumeArchiveAgain(again)
	}
	st, err := loadArchiveState(c.dir)
	if err != nil {
		return res, err
	}
	a := &archiver{ctx: o.ctx(), c: c, st: st, res: res, dry: o.DryRun, known: []string{c.token()}, hook: o.Hook, syncStart: syncStart}
	a.addHookSession(o.HookSession)
	applyAgain := func(req archiveAgainReq) {
		for _, sid := range req.Sessions {
			a.addHookSession(sid)
		}
		if len(req.Files) > 0 {
			seen := make(map[string]bool, len(passOpts.Files))
			for _, f := range passOpts.Files {
				seen[f] = true
			}
			for _, f := range req.Files {
				if !seen[f] {
					seen[f] = true
					passOpts.Files = append(passOpts.Files, f)
				}
			}
		}
		if req.Full {
			passOpts.OnlyFiles = false
		}
	}
	applyAgain(initialReq)
	if st.reset {
		a.drop("state_reset")
	}
	if o.Hook && !o.DryRun {
		switch {
		case st.FullAt > 0 && archiveNow().Sub(time.UnixMilli(st.FullAt)) < archiveFullHold:
			a.stop, a.full = archiveFullStop, true
		case st.NoneAt > 0 && archiveNow().Sub(time.UnixMilli(st.NoneAt)) < archiveFullHold:
			a.stop, a.quiet = archiveNoneStop, true
		}
	}
	if a.st.PieceCap > 0 {
		if archiveNow().Sub(time.UnixMilli(a.st.PieceCapAt)) < archiveRetryHeld {
			a.pieceCap = int(min(a.st.PieceCap, int64(math.MaxInt32)))
		} else {
			a.st.PieceCap, a.st.PieceCapAt = 0, 0
		}
	}
	limit, from := archivePassLimit, started
	if o.Hook {
		limit, from = archiveHookLimit, syncStart
	}
	a.deadline = from.Add(limit)
	if d, ok := a.bound().Deadline(); ok && d.Before(a.deadline) {
		a.deadline = d
	}
	more := func() bool {
		if o.DryRun || a.stop != "" || a.bound().Err() != nil || !time.Now().Before(a.deadline) {
			return false
		}
		found, req := consumeArchiveAgain(again)
		if !found {
			return false
		}
		applyAgain(req)
		return true
	}
	for round := 0; ; round++ {
		if err := a.pass(passOpts, root); err != nil {
			return res, err
		}
		if round < archiveAgainRounds && more() {
			continue
		}
		res.Stopped = a.stop
		el := archivePassDuration(started)
		res.Elapsed, res.ElapsedMS = el.Round(time.Millisecond).String(), el.Milliseconds()
		if o.DryRun {
			return res, nil
		}
		if a.stop != "" && !a.quiet && !a.full {
			a.st.Cut++
		}
		saveErr := a.save()
		if a.quiet || passOpts.OnlyFiles {
			return res, saveErr
		}
		if err := a.report(c, res); err != nil {
			return res, errors.Join(saveErr, err)
		}
		if round < archiveAgainRounds && more() {
			continue
		}
		return res, saveErr
	}
}

// pass lists the transcripts with their sizes now and uploads what the server
// lacks, until the end or a stop. It sets what waits (PendingBytes and
// PendingFiles) from this listing, so a second look replaces the first.
func (a *archiver) pass(o usageSyncOptions, root string) error {
	res := a.res
	res.PendingBytes, res.PendingFiles = 0, 0
	since := o.Since
	if o.All && since == 0 {
		since = 0
	} else if since < archiveBackfill {
		since = archiveBackfill
	}
	var files []usageFile
	includeHarnesses := shouldArchiveHarnesses(o, root)
	if o.OnlyFiles {
		if len(o.Files) > 0 {
			var claudeFiles []string
			for _, p := range o.Files {
				if hf, ok := harnessFileOfPath(p); ok {
					files = append(files, hf)
				} else {
					claudeFiles = append(claudeFiles, p)
				}
			}
			if len(claudeFiles) > 0 {
				cf, err := discoverTranscripts(root, 0, claudeFiles)
				if err != nil {
					return err
				}
				files = append(files, cf...)
			}
		}
	} else {
		var err error
		if files, err = discoverTranscripts(root, since, nil); err != nil {
			if !includeHarnesses || !hasHarnessTranscriptSources() {
				return err
			}
			files = nil
		}
		if includeHarnesses {
			files = append(files, discoverHarnessTranscripts(since)...)
		}
	}
	type sized struct {
		f     usageFile
		size  int64
		fi    os.FileInfo
		gz    bool
		first bool
	}
	hooked := map[string]bool{}
	for _, p := range o.Files {
		if hf, ok := harnessFileOfPath(p); ok {
			hooked[hf.Session] = true
		} else {
			stem, _, _ := transcriptName(filepath.Base(p))
			hooked[stem] = true
		}
	}
	seen := map[string]bool{}
	var todo []sized
	add := func(f usageFile) {
		if seen[f.Path] {
			return
		}
		fi, real, gz, err := lstatTranscript(f.Path)
		if err != nil {
			return
		}
		seen[f.Path] = true
		size := fi.Size()
		// A link is sized as the plain file's is, by itself, and file()
		// refuses it: its target's trailer is not the transcript's size.
		if gz && fi.Mode().IsRegular() {
			if s := a.st.Files[f.Path]; s != nil && (s.refused(gz, size) || s.accepted(gz, size) && s.Size > 0 && s.Off >= s.Size && s.Held == "") {
				return
			}
			// One without a size goes to file() too, which fails to open it
			// and names it.
			if size, err = gzUnpackedSize(real, size); err != nil {
				size = 0
			}
		}
		todo = append(todo, sized{f, size, fi, gz, hooked[f.Session]})
	}
	for _, f := range files {
		add(f)
	}
	for p, fs := range a.st.Files {
		if seen[p] || o.OnlyFiles {
			continue
		}
		// The state is keyed by the .jsonl name: a transcript compressed
		// since is still there, as X.jsonl.gz, and is not a deletion.
		fi, err := statTranscript(p)
		switch {
		case errors.Is(err, os.ErrNotExist):
			if fs.Size > fs.Off {
				a.drop("deleted_unsent")
				a.nameDrop("deleted_unsent", p, fs.Session, fs.Size, fs.Off)
			}
			delete(a.st.Files, p)
		// A .gz that ends before what was sent, or has no size, is a broken
		// one: file() says so.
		case err == nil && (fi.Size > fs.Off || fi.Gz && fi.Size < fs.Off), new(gzMark).refuse(err):
			f := archiveFileFromState(p, fs)
			if !includeHarnesses && isHarnessFile(f) {
				continue
			}
			add(f)
		}
	}
	sort.SliceStable(todo, func(i, j int) bool {
		if todo[i].first != todo[j].first {
			return todo[i].first
		}
		return todo[i].fi.ModTime().After(todo[j].fi.ModTime())
	})
	res.Files = len(todo)
	for _, t := range todo {
		// An empty .jsonl has nothing to send; a .gz that says it is empty
		// is checked like any other.
		if a.stop == "" && (t.size > 0 || t.gz) {
			a.file(t.f, t.size)
		}
		off := int64(0)
		if s := a.st.Files[t.f.Path]; s != nil {
			if s.refused(t.gz, t.fi.Size()) {
				continue // refused and named: it does not wait
			}
			off = s.Off
			s.Size = t.size
		}
		if t.size > off {
			res.PendingBytes += t.size - off
			res.PendingFiles++
		}
	}
	if includeHarnesses || a.hasHookSessions() {
		a.archiveOpenCode(o, since, includeHarnesses)
	}
	res.OlderFiles, res.OlderBytes = 0, 0
	if !o.Hook && !o.OnlyFiles && (!o.All || o.Since != 0) {
		a.countOlder(root, seen, includeHarnesses)
	}
	return nil
}

// countOlder counts the transcripts the window left out that were never
// uploaded (no state), so a manual pass can say they wait for --all. It only
// stats files; the hook's pass never does it.
func (a *archiver) countOlder(root string, seen map[string]bool, includeHarnesses bool) {
	all, err := discoverTranscripts(root, 0, nil)
	if err != nil && !includeHarnesses {
		return
	}
	if includeHarnesses {
		all = append(all, discoverHarnessTranscripts(0)...)
	}
	for _, f := range all {
		if seen[f.Path] || a.st.Files[f.Path] != nil {
			continue
		}
		if fi, err := statTranscript(f.Path); err == nil && fi.Info.Mode().IsRegular() && fi.Size > 0 {
			a.res.OlderFiles++
			a.res.OlderBytes += fi.Size
		}
	}
}

// report tells the server what waits, what was dropped and how the passes
// go, when that changed or when the last report is old (archiveRefresh: the
// client posts only on change, and a machine whose status goes quiet while
// its usage sync arrives is read by the server as one that stopped reporting).
// How long this pass took is in the body but not in what is compared: a pass
// that only took a different time is not news, unless it is the longest yet
// (pass_max_ms is compared), so pass_ms can be up to archiveRefresh old. Only
// a hook pass is timed (pass_ms, pass_max_ms): a manual backfill runs for
// minutes and would stay as the machine's longest pass for ever. A hook's post
// is skipped when its time is spent; the next pass reports.
func (a *archiver) report(c *cli, res *archiveResult) error {
	timeout, ok := a.reportTimeout()
	if !ok {
		return nil
	}
	if a.hook {
		a.st.PassMax = max(a.st.PassMax, res.ElapsedMS)
	}
	body := map[string]any{"machine": machineName(), "pending_bytes": res.PendingBytes, "pending_files": res.PendingFiles,
		"dropped": a.st.Dropped, "pass_max_ms": a.st.PassMax, "stop": a.stop, "cut": a.st.Cut, "off": false}
	// Always sent, empty too: the server keeps the names it has when the key
	// is missing (an older wp), so an empty list is how a machine whose state
	// was reset clears what it said before.
	if body["dropped_files"] = a.st.DroppedFiles; a.st.DroppedFiles == nil {
		body["dropped_files"] = []archiveDroppedFile{}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	if string(raw) == a.st.Reported && !reportDue(a.st.ReportedAt) {
		return nil
	}
	if a.hook {
		body["pass_ms"] = res.ElapsedMS
	}
	ctx, cancel := context.WithTimeout(a.bound(), timeout)
	_, err = c.callCtx(ctx, "POST", "/api/v1/usage/transcript/status", body)
	cancel()
	if err != nil {
		return fmt.Errorf("telling the server the archive's state: %w", err)
	}
	a.st.Reported, a.st.ReportedAt = string(raw), archiveNow().UnixMilli()
	return a.save()
}

// reportTimeout is how long the status post may take: the manual pass's, or a
// hook's cut to what is left of the hook's timeout (ok false: under a second
// is left, so no post is made).
func (a *archiver) reportTimeout() (time.Duration, bool) {
	if !a.hook {
		return archiveReportTimeout, true
	}
	left := time.Until(a.syncStart.Add(time.Duration(usageHookTimeout)*time.Second)) - archiveHookMargin
	if left < time.Second {
		return 0, false
	}
	return min(archiveReportHookTimeout, left), true
}

// reportDue: the last report is old enough to repeat.
func reportDue(at int64) bool {
	return archiveNow().Sub(time.UnixMilli(at)) >= archiveRefresh
}

// archiveReportOff tells the server this machine's archive is off
// (WP_USAGE_ARCHIVE=off or a pass with --no-archive), once and then when that
// changes or the refresh is due. A dry run and a busy pass say nothing.
func archiveReportOff(c *cli, o usageSyncOptions) error {
	if o.DryRun {
		return nil
	}
	unlock, ok := tryLock(filepath.Join(c.dir, "usage-archive.lock"), 30*time.Minute)
	if !ok {
		return nil
	}
	defer unlock()
	st, err := loadArchiveState(c.dir)
	if err != nil {
		return err
	}
	body := map[string]any{"machine": machineName(), "off": true}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	if string(raw) == st.Reported && !reportDue(st.ReportedAt) {
		return nil
	}
	timeout := archiveReportTimeout
	if o.Hook {
		timeout = archiveReportHookTimeout
	}
	ctx, cancel := context.WithTimeout(o.ctx(), timeout)
	_, err = c.callCtx(ctx, "POST", "/api/v1/usage/transcript/status", body)
	cancel()
	if err != nil {
		return fmt.Errorf("telling the server the archive is off: %w", err)
	}
	st.Reported, st.ReportedAt = string(raw), archiveNow().UnixMilli()
	return writeJSON(filepath.Join(c.dir, archiveStateFile), st)
}

// refusedForGood: the server answered no and asking again the same way will
// not change that (a 4xx, other than a login problem, a timeout or the rate limit).
func refusedForGood(status int) bool {
	return status >= 400 && status < 500 && status != 401 && status != 408 && status != 429
}

// uploadContext bounds one upload by the pass's end, with a floor so a piece
// that began just before it can still finish. A hook's floor is short: the
// pass, its floor and the status post must fit the hook's timeout.
func (a *archiver) uploadContext() (context.Context, context.CancelFunc) {
	floor := archiveUploadFloor
	if a.hook {
		floor = archiveHookFloor
	}
	d := max(time.Until(a.deadline), floor)
	return context.WithTimeout(a.bound(), d)
}

// learnCap makes n raw bytes the most a piece holds (when that is smaller than
// what is known), and saves it with the time, so the next files and passes
// start from it.
func (a *archiver) learnCap(n int) {
	n = max(n, 1)
	if a.pieceCap == 0 || n < a.pieceCap {
		a.pieceCap = n
		a.st.PieceCap, a.st.PieceCapAt = int64(n), archiveNow().UnixMilli()
	}
}

// openRegularTranscript opens a transcript that is a regular file and not a link (a
// link named x.jsonl could point at any file the user can read); what was
// opened is checked to be what was listed, so a swap in between fails.
func openRegularTranscript(path string) (*os.File, error) {
	li, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !li.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	fh, err := os.Open(path) // #nosec G304 -- a transcript Claude Code wrote
	if err != nil {
		return nil, err
	}
	if fi, err := fh.Stat(); err != nil || !os.SameFile(li, fi) {
		_ = fh.Close()
		return nil, fmt.Errorf("%s changed as it was opened", path)
	}
	return fh, nil
}

// file uploads what the server lacks of one transcript.
func (a *archiver) file(f usageFile, size int64) {
	key := f.Path
	st := a.st.Files[key]
	if st == nil {
		st = &archiveFileState{}
	}
	if st.Held != "" && time.Since(time.UnixMilli(st.HeldAt)) < archiveRetryHeld {
		return
	}
	// A refusal is kept, so the file is counted and named once; any other
	// failure is tried again on the next pass.
	unreadable := func(err error) {
		a.drop("unreadable_file")
		a.nameDrop("unreadable_file", key, f.Session, size, st.Off)
		if st.refuse(err) {
			st.Size, st.Session, st.Kind, st.FileKey = size, f.Session, f.Kind, archiveFileKey(f)
			a.st.Files[key] = st
		}
	}
	fh, err := openTranscriptFile(key)
	if err != nil {
		unreadable(err)
		return
	}
	defer func() { _ = fh.Close() }()
	if !st.accepted(fh.Gz, fh.Info.Size()) {
		// First time this compressed file is read: check once that its
		// stream ends where its trailer says, so one in several members, cut
		// short or corrupt is named rather than sent short or pending for
		// ever.
		if err := fh.verify(); err != nil {
			unreadable(err)
			return
		}
	}
	fp, err := firstLineHash(fh, size)
	if err != nil {
		unreadable(err)
		return
	}
	if fp == "" {
		return
	}
	if st.Off > 0 {
		changed := size < st.Off || st.FP != fp
		// A compressed file that is all sent has nothing to resume: its tail
		// would cost reading it from the start for no use.
		if !changed && st.Tail != "" && (!fh.Gz || size != st.Off) {
			tail, err := tailHash(fh, st.Off)
			if err != nil {
				unreadable(err)
				return
			}
			changed = tail != st.Tail
		}
		if changed {
			st.Gen, st.Off, st.Tail, st.Held = st.Gen+1, 0, "", ""
			a.res.Rewritten++
		}
	}
	st.FP = fp
	st.Size = size
	st.accept(fh.transcriptInfo)
	st.Session = f.Session
	st.Kind = f.Kind
	st.FileKey = archiveFileKey(f)
	a.st.Files[key] = st
	if a.dry {
		return
	}
	maxLines, shrunk, sent := 0, false, false
	defer func() {
		if sent {
			_ = a.save()
		}
	}()
	for attempts := 0; size > st.Off; attempts++ {
		if attempts >= archiveMaxPieces {
			a.stop = "a file with more pieces than one pass sends; the rest goes next time"
			return
		}
		if err := a.bound().Err(); err != nil && !errors.Is(err, context.DeadlineExceeded) && !time.Now().After(a.deadline) {
			a.stop = "stopped before the end; the rest goes next time"
			return
		}
		if time.Now().After(a.deadline) || a.bound().Err() != nil {
			a.stop = "time limit; the rest goes next time"
			return
		}
		piece, _, err := readArchivePiece(fh, st.Off, size, a.known, maxLines, a.pieceCap)
		if err != nil {
			unreadable(err)
			return
		}
		if len(piece.lines) == 0 {
			return
		}
		ans, to, act := a.postTranscriptPiece(f.Session, archiveFileKey(f), f.Kind, fmt.Sprintf("%s#%d", st.FP, st.Gen), st.Off, &piece, shrunk, func(msg string) {
			st.Held, st.HeldAt = msg, archiveNow().UnixMilli()
			a.nameDrop("refused", key, f.Session, size, st.Off)
		})
		switch act {
		case pieceUploadRetry413:
			continue
		case pieceUploadRetryShrink:
			shrunk, maxLines = true, (len(piece.lines)+1)/2
			continue
		case pieceUploadStop:
			return
		}
		if ans.Status == "stored" {
			st.Off, st.Last, st.Held, st.Tail, shrunk, maxLines = to, archiveNow().UnixMilli(), "", "", false, 0
			sent = true
			tail, err := tailHash(fh, to)
			if err != nil {
				unreadable(err)
				return
			}
			st.Tail = tail
			if err := a.save(); err != nil {
				a.stop = "can't save state: " + err.Error()
				return
			}
			continue
		}
		switch {
		case ans.Have > size:
			st.Gen, st.Off, st.Tail = max(st.Gen, ans.Gen)+1, 0, ""
			a.res.Rewritten++
		case ans.Have == st.Off && ans.Gen <= st.Gen:
			a.drop("out_of_sync")
			a.nameDrop("out_of_sync", key, f.Session, size, st.Off)
			return
		default:
			tail, err := tailHash(fh, ans.Have)
			if err != nil {
				unreadable(err)
				return
			}
			st.Gen, st.Off, st.Tail = max(st.Gen, ans.Gen), ans.Have, tail
		}
	}
}

type transcriptUploadAns struct {
	Status string `json:"status"`
	Have   int64  `json:"have"`
	Gen    int    `json:"gen"`
}

type pieceUploadAction int

const (
	pieceUploadOK pieceUploadAction = iota
	pieceUploadRetry413
	pieceUploadRetryShrink
	pieceUploadStop
)

// postTranscriptPiece compresses (shrinking/stubbing to archiveGzipCap) and
// uploads one piece to /api/v1/usage/transcript, unifying HTTP error handling,
// 413 piece-cap learning, 4xx single-shrink retry, and FullAt/NoneAt resets
// across file-backed and synthetic (OpenCode) transcript uploads.
func (a *archiver) postTranscriptPiece(session, fileKey, kind, fp string, off int64, piece *archivePiece, shrunk bool, hold func(string)) (transcriptUploadAns, int64, pieceUploadAction) {
	gz := gzipBytes(piece.data)
	for len(gz) > archiveGzipCap {
		if len(piece.lines) == 1 {
			piece.stubOnly(lineTooLargeStub(piece.end(off)-off), "line_too_large", piece.end(off)-off)
		} else {
			piece.keep((len(piece.lines) + 1) / 2)
		}
		gz = gzipBytes(piece.data)
	}
	to := piece.end(off)
	rc := piece.redactions()
	rules, _ := json.Marshal(rc.rules())
	q := url.Values{
		"machine": {machineName()}, "session": {session}, "file": {fileKey}, "kind": {kind},
		"fp": {fp}, "from": {fmt.Sprint(off)}, "to": {fmt.Sprint(to)},
		"redacted": {"1"}, "version": {version}, "redactions": {fmt.Sprint(rc.Total)}, "redaction_rules": {string(rules)},
	}
	ctx, cancel := a.uploadContext()
	b, err := a.c.send(ctx, "POST", "/api/v1/usage/transcript?"+q.Encode(), "application/gzip", bytes.NewReader(gz))
	cancel()
	var ans transcriptUploadAns
	if err == nil {
		err = json.Unmarshal(b, &ans)
	}
	if err != nil {
		var ae *apiError
		switch {
		case errors.As(err, &ae) && ae.status == http.StatusForbidden && (ae.code == "transcript_job" || ae.msg == core.TranscriptJobRefusal):
			a.stop = "this is a runner job's token; the runner's own sync archives its sessions"
			a.quiet = true
			return ans, to, pieceUploadStop
		case errors.As(err, &ae) && ae.status == http.StatusInsufficientStorage && (ae.code == "transcript_full" || ae.msg == core.TranscriptQuotaRefusal || ae.msg == core.TranscriptDiskLowRefusal):
			a.stop = archiveFullStop
			a.st.FullAt = archiveNow().UnixMilli()
			return ans, to, pieceUploadStop
		case errors.As(err, &ae) && ae.status == http.StatusNotImplemented:
			a.stop, a.quiet = archiveNoneStop, true
			a.st.NoneAt = archiveNow().UnixMilli()
			return ans, to, pieceUploadStop
		case errors.As(err, &ae) && ae.status == http.StatusRequestEntityTooLarge:
			if len(piece.lines) > 1 {
				a.learnCap(len(piece.data) / 2)
				return ans, to, pieceUploadRetry413
			}
			a.drop("refused")
			hold(ae.Error() + " (a single line was refused; likely a proxy's request body size limit, e.g. nginx client_max_body_size; see docs/DEPLOY.md)")
			return ans, to, pieceUploadStop
		case errors.As(err, &ae) && refusedForGood(ae.status):
			if len(piece.lines) > 1 && !shrunk {
				return ans, to, pieceUploadRetryShrink
			}
			a.drop("refused")
			hold(ae.Error())
			return ans, to, pieceUploadStop
		}
		a.drop("upload_failed")
		a.fails++
		if a.fails >= archiveFailStop {
			a.stop = "uploads are failing: " + err.Error()
		}
		return ans, to, pieceUploadStop
	}
	a.fails = 0
	a.st.FullAt, a.st.NoneAt = 0, 0
	if ans.Status == "stored" {
		a.res.Pieces++
		a.res.RawBytes += int64(len(piece.data))
		a.res.SentBytes += int64(len(gz))
		for _, l := range piece.lines {
			if l.reason != "" {
				a.drop(l.reason)
			}
		}
	}
	return ans, to, pieceUploadOK
}

// archivePiece is whole lines, redacted, with where each ends.
type archivePiece struct {
	data  []byte
	lines []pieceLine
}

type pieceLine struct {
	end     int
	to      int64
	reason  string
	dropped int64
	redact  redactCount
}

func (p *archivePiece) add(out []byte, to int64, reason string, dropped int64, rc redactCount) {
	p.data = append(p.data, out...)
	p.lines = append(p.lines, pieceLine{end: len(p.data), to: to, reason: reason, dropped: dropped, redact: rc})
}

// redactions is what redaction blanked in the lines the piece holds now (after
// any cut or stub).
func (p archivePiece) redactions() redactCount {
	var r redactCount
	for _, l := range p.lines {
		r.add(l.redact)
	}
	return r
}

// end is the file offset after the last line (off when there is none).
func (p archivePiece) end(off int64) int64 {
	if len(p.lines) == 0 {
		return off
	}
	return p.lines[len(p.lines)-1].to
}

// keep cuts the piece to its first n lines.
func (p *archivePiece) keep(n int) {
	p.data, p.lines = p.data[:p.lines[n-1].end], p.lines[:n]
}

// stubOnly replaces a one-line piece by a stub that stands for dropped bytes.
func (p *archivePiece) stubOnly(stub []byte, reason string, dropped int64) {
	to := p.lines[0].to
	p.data, p.lines = nil, nil
	p.add(stub, to, reason, dropped, redactCount{})
}

// lineTooLargeStub stands for a line that could not be sent.
func lineTooLargeStub(n int64) []byte {
	return fmt.Appendf(nil, `{"type":"line-too-large","note":"a line too large to send was replaced by this stub","bytes":%d}`+"\n", n)
}

// readArchivePiece reads whole lines from off until the piece is about
// archivePieceSize, maxLines or maxBytes (when over 0; a piece over maxBytes
// is cut before the line that crosses it, though one line is always taken) or
// the file's end, redacting each. A line over
// archiveMaxLine becomes a stub of its own, or ends the piece when lines come
// before it. to is the file offset after the last whole line read. A read
// error is an error.
func readArchivePiece(fh io.ReaderAt, off, size int64, known []string, maxLines, maxBytes int) (archivePiece, int64, error) {
	var p archivePiece
	br := bufio.NewReaderSize(io.NewSectionReader(fh, off, size-off), transcriptReadBuf)
	var long []byte
	longN := 0
	pos := off
	for len(p.data) < archivePieceSize && (maxLines <= 0 || len(p.lines) < maxLines) {
		line, err := br.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			longN += len(line)
			if longN <= archiveMaxLine {
				long = append(long, line...)
			} else {
				long = nil
			}
			continue
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return archivePiece{}, off, err
		}
		if err != nil {
			break
		}
		n := int64(longN + len(line))
		data := line
		if longN > 0 {
			data = append(long, line...)
		}
		over := n > int64(archiveMaxLine)
		long, longN = nil, 0
		var out []byte
		var ok bool
		var rc redactCount
		if !over {
			out, ok, rc = archiveRedact(data, known)
			over = len(out) > archiveMaxLine
		}
		if over {
			if len(p.lines) > 0 {
				break
			}
			p.add(lineTooLargeStub(n), pos+n, "line_too_large", n, redactCount{})
			pos += n
			continue
		}
		reason := ""
		if !ok {
			reason = "redaction_failed"
		}
		if maxBytes > 0 && len(p.lines) > 0 && len(p.data)+len(out) > maxBytes {
			break
		}
		p.add(out, pos+n, reason, n, rc)
		pos += n
	}
	return p, p.end(off), nil
}

func gzipBytes(b []byte) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(b)
	_ = zw.Close()
	return buf.Bytes()
}

// firstLineHash identifies a file by its first line (at most 256 bytes): ""
// until that line is whole, or the file is 256 bytes or more without a line
// end, when the first 256 bytes are hashed.
func firstLineHash(fh io.ReaderAt, size int64) (string, error) {
	n := min(size, 256)
	b := make([]byte, n)
	if _, err := fh.ReadAt(b, 0); err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		b = b[:i]
	} else if size < 256 {
		return "", nil
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8]), nil
}

// tailHash hashes the (up to archiveTailLen = 64) bytes just before off, which
// a file that grows by appending leaves as they were. A rewrite is noticed only
// by the first line, the size (smaller than the offset) and these bytes: an
// in-place edit elsewhere before the offset that keeps all three is not seen.
// Claude Code transcripts are append-only, so hashing the whole prefix on every
// pass for that case is not worth it (audit 1218.21).
func tailHash(fh io.ReaderAt, off int64) (string, error) {
	n := min(off, archiveTailLen)
	if n <= 0 {
		return "", nil
	}
	b := make([]byte, n)
	if _, err := fh.ReadAt(b, off-n); err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8]), nil
}

// archiveDropUnits says what each counted reason counts.
var archiveDropUnits = map[string]string{
	"upload_failed":    "upload attempts failed",
	"refused":          "pieces the server refused (the file is held and tried again daily)",
	"line_too_large":   "lines too large to send, each replaced by a stub",
	"redaction_failed": "lines redaction could not make safe, each replaced by a stub",
	"unreadable_file":  "times a transcript could not be read",
	"out_of_sync":      "times the server and this machine disagreed about a file",
	"state_reset":      "times usage-archive.json was unreadable and started over",
	"deleted_unsent":   "transcripts deleted from this machine with bytes the server never got",
}

func archiveDropText(reason string, n int64) string {
	if u, ok := archiveDropUnits[reason]; ok {
		return fmt.Sprintf("%d %s", n, u)
	}
	return fmt.Sprintf("%s x%d", reason, n)
}

// redactTranscriptLineWith redacts one JSONL line before it leaves the
// machine. ok is false when the line could not be made safe and was replaced
// by a stub that says so (counted as redaction_failed; the scanner below
// cannot meet that on a line json.Valid accepts, so it is a guard that fails
// closed). known are secrets to blank wherever they appear.
//
// It works on the line's string values, in place: every byte outside a
// redacted string is the byte Claude Code wrote, so the line stays the same
// valid JSON (numbers such as input_tokens are never touched, keys keep their
// order) and a line with nothing to redact is returned as it was.
//
// A string value under a key that names a secret (secretKeyRE: token, secret,
// password, api key, access key, private key, authorization, credential, auth,
// cookie, jwt, bearer) is blanked whole whatever its length; when the value
// is an array or an object, every string inside it is blanked (keys inside
// stay). Numbers, true, false and null under such a key are left as they are:
// blanking a number would turn "input_tokens": 120 into text and destroy the
// counts. Every other string is checked for credentials of the shapes redact
// knows.
//
// What it covers: the credentials wp's redact finds in text (NAME=value
// where the name holds token, secret, password, api key, access key, private
// key, authorization or credential; --password-style flags, --auth among
// them; Bearer values; passwords in URLs; the shapes sk-, ghp_/gho_/ghu_/
// ghs_/ghr_, glpat-, xox?-, AKIA and JWTs; Authorization schemes with their
// credential, Basic, Token, Negotiate and Digest among them; PEM private
// key blocks, body only), the strings under a secret-named
// key, and this machine's own Waypoint token wherever it appears. A test
// holds a row for each of redact's alternatives, so the prefilter below
// cannot fall behind it. What it does not cover: secrets of no recognisable
// shape, a password typed into a prompt, personal data, a number under a
// secret-named key, and the contents of files and command output that are
// private but carry no credential pattern. A line that is not JSON gets the
// same checks as plain text. The archive is private to its owner (admins can
// read any), like the rest of usage data.
func redactTranscriptLineWith(line []byte, known []string) ([]byte, bool) {
	out, ok, _ := redactTranscriptLineCounted(line, known)
	return out, ok
}

// redactCount says how many string values redaction blanked in a line (or a
// piece), and by which rule. A value two rules both changed counts once in
// Total and once in each rule. Only counts: never the values or key names
// (audit 1218.33).
type redactCount struct {
	Total   int64
	Key     int64 // under a key that names a secret
	Known   int64 // this machine's own secret
	Pattern int64 // a credential of a known shape
}

func (r *redactCount) add(o redactCount) {
	r.Total += o.Total
	r.Key += o.Key
	r.Known += o.Known
	r.Pattern += o.Pattern
}

// rules is the by-rule map the server stores (rules that did nothing left out).
func (r redactCount) rules() map[string]int64 {
	m := map[string]int64{}
	for k, n := range map[string]int64{"secret_key": r.Key, "known_value": r.Known, "pattern": r.Pattern} {
		if n > 0 {
			m[k] = n
		}
	}
	return m
}

// redactTranscriptLineCounted is redactTranscriptLineWith that also counts
// what it blanked.
func redactTranscriptLineCounted(line []byte, known []string) ([]byte, bool, redactCount) {
	var cnt redactCount
	if !json.Valid(bytes.TrimSpace(line)) {
		body, end := line, []byte(nil)
		if n := len(bytes.TrimRight(line, "\r\n")); n < len(line) {
			body, end = line[:n], line[n:]
		}
		r, kh, ph := redactTextCounted(string(body), known)
		if kh || ph {
			cnt.Total = 1
			if kh {
				cnt.Known = 1
			}
			if ph {
				cnt.Pattern = 1
			}
		}
		return append([]byte(r), end...), true, cnt
	}
	var out []byte
	copied := 0
	pendingSecret := false
	depth := 0
	for i := 0; i < len(line); {
		c := line[i]
		if c != '"' {
			switch {
			case pendingSecret && (c == ':' || c == ' ' || c == '\t' || c == '\n' || c == '\r'):
			case pendingSecret && (c == '[' || c == '{'):
				pendingSecret, depth = false, 1
			case pendingSecret:
				pendingSecret = false
			case depth > 0 && (c == '[' || c == '{'):
				depth++
			case depth > 0 && (c == ']' || c == '}'):
				depth--
			}
			i++
			continue
		}
		j := i + 1
		for j < len(line) && line[j] != '"' {
			if line[j] == '\\' {
				j++
			}
			j++
		}
		if j >= len(line) {
			return stubLine(), false, redactCount{}
		}
		lit := line[i+1 : j]
		k := j + 1
		for k < len(line) && (line[k] == ' ' || line[k] == '\t' || line[k] == '\n' || line[k] == '\r') {
			k++
		}
		var repl []byte
		switch {
		case k < len(line) && line[k] == ':':
			if depth == 0 {
				pendingSecret = secretKeyRE.Match(lit)
			}
		case pendingSecret || depth > 0:
			pendingSecret = false
			if len(lit) > 0 && string(lit) != "***" {
				repl = []byte("***")
				cnt.Total++
				cnt.Key++
			}
		case mayHoldSecret(lit, known):
			var s string
			if err := json.Unmarshal(line[i:j+1], &s); err != nil {
				return stubLine(), false, redactCount{}
			}
			if r, kh, ph := redactTextCounted(s, known); r != s {
				if kh {
					cnt.Known++
				}
				if ph {
					cnt.Pattern++
				}
				cnt.Total++
				q, err := marshalString(r)
				if err != nil {
					return stubLine(), false, redactCount{}
				}
				repl = q[1 : len(q)-1]
			}
		}
		if repl != nil {
			out = append(out, line[copied:i+1]...)
			out = append(out, repl...)
			copied = j
		}
		i = j + 1
	}
	if out == nil {
		return line, true, cnt
	}
	return append(out, line[copied:]...), true, cnt
}

func stubLine() []byte {
	return []byte(`{"type":"redaction-failed","note":"a line that redaction could not make safe was not sent"}` + "\n")
}

// redactTextCounted also says whether a known secret and whether a pattern
// changed the text.
func redactTextCounted(s string, known []string) (out string, knownHit, patternHit bool) {
	for _, k := range known {
		if len(k) >= 8 && strings.Contains(s, k) {
			s = strings.ReplaceAll(s, k, "***")
			knownHit = true
		}
	}
	r := redact(s)
	return r, knownHit, r != s
}

func marshalString(s string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// secretKeyRE: a key whose value is a secret. "auth" is a word of its own
// (auth, x-auth, auth_token), so author and authority are not caught.
var secretKeyRE = lazyre.New(`(?i)token|secret|passw(?:or)?d|api[_-]?key|access[_-]?key|private[_-]?key|authorization|credential|cookie|jwt|bearer|(?:^|[^a-z])auth(?:$|[^a-z])`)

// secretHints are what a string must contain (lower case) for redact to have
// any chance of finding something: checking them first keeps the cost of
// redaction off the large part of a transcript that is plain text. Every
// alternative of redact's patterns (usage_heads.go) has a hint here; the test
// TestArchiveRedactionCoversWhatRedactDoes holds a row for each.
var secretHints = []string{"token", "secret", "passw", "apikey", "api_key", "api-key", "access_key", "access-key",
	"accesskey", "private_key", "private-key", "privatekey", "authorization", "credential", "bearer", "://", "--auth",
	"sk-", "ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_", "glpat-", "xox", "akia", "eyj", "private key",
	"sk_live_", "sk_test_", "rk_live_", "rk_test_", "aiza", "npm_", "pypi-", "xapp-"}

// mayHoldSecret says whether a string's text, still JSON-escaped, might hold a
// secret. A literal with a backslash is decoded first: a hint written with
// escapes (":\/\/", \u0074oken) is still a hint.
func mayHoldSecret(lit []byte, known []string) bool {
	if len(lit) < 4 {
		return false
	}
	s := string(lit)
	if bytes.IndexByte(lit, '\\') >= 0 {
		var d string
		if json.Unmarshal(append(append([]byte{'"'}, lit...), '"'), &d) == nil {
			s = d
		}
	}
	for _, k := range known {
		if len(k) >= 8 && strings.Contains(s, k) {
			return true
		}
	}
	l := strings.ToLower(s)
	for _, h := range secretHints {
		if strings.Contains(l, h) {
			return true
		}
	}
	return false
}
