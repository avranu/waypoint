package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// usageSyncOptions says what to sync. The runner (WP-D17) calls usageSync
// with these too.
type usageSyncOptions struct {
	All       bool          // every transcript, however old (still only what is new in each)
	Since     time.Duration // otherwise only transcripts modified this recently
	Hook      bool          // from a Claude Code hook: stdin names the session; quiet
	DryRun    bool          // parse and count; upload nothing, remember nothing
	Dir       string        // the Claude config directory (CLAUDE_CONFIG_DIR, else ~/.claude)
	Files     []string      // only these transcripts (and their subagents)
	Inventory bool          // also report what is configured on this machine
	NoArchive bool          // leave the transcript archive upload out (WP-1466)
	Out       io.Writer     // progress lines, or nil
	// Ctx bounds the hour counts' upload and every archive upload, and ends the
	// archive pass at its deadline (nil: no bound but the pass's own limits).
	Ctx context.Context
	// OnlyFiles limits the sync to Files and their sessions: no outdated
	// transcripts, and in the archive pass no 30-day discovery and no backlog
	// from earlier passes (the end of a job sends the job's sessions only).
	OnlyFiles bool
	// OpenCodeSession restricts OpenCode archiving to one session ID (used by
	// runner keepTranscripts on OnlyFiles passes for OpenCode jobs).
	OpenCodeSession string
}

// ctx is o.Ctx, or the background context when there is none.
func (o usageSyncOptions) ctx() context.Context {
	if o.Ctx == nil {
		return context.Background()
	}
	return o.Ctx
}

// usageSyncResult is what a sync did.
type usageSyncResult struct {
	Machine   string         `json:"machine"`
	DryRun    bool           `json:"dry_run"`
	Files     int            `json:"files"`      // transcripts considered
	FilesRead int            `json:"files_read"` // with something new
	Bytes     int64          `json:"bytes"`
	Chunks    int            `json:"chunks"`
	Accepted  int            `json:"accepted"`
	Duplicate int            `json:"duplicate"`
	Messages  int64          `json:"messages"`
	Tokens    usageTokenSums `json:"tokens"`
	ToolCalls int64          `json:"tool_calls"`
	Refusals  int64          `json:"refusals"`
	Risky     int            `json:"risky"`  // risky commands found (WP-647)
	Traces    int            `json:"traces"` // task segments sent (WP-250)
	// TracesDropped: segments the server could not place: a task it doesn't have or you can't read.
	TracesDropped int              `json:"traces_dropped,omitempty"`
	Sessions      int              `json:"sessions"`
	Parsed        int64            `json:"parsed"`
	Ignored       int64            `json:"ignored"`
	Skipped       int64            `json:"skipped"`
	Unknown       map[string]int64 `json:"unknown,omitempty"`
	Inventory     map[string]int   `json:"inventory,omitempty"`
	Pruned        int              `json:"pruned,omitempty"`                    // dead usage-state entries dropped after grace window
	SharedIDs     int64            `json:"messages_in_several_files,omitempty"` // dry runs: the same message in two files
	Elapsed       string           `json:"elapsed"`
	// Archive: the transcript archive upload (WP-1466); ArchiveError when it
	// could not run (the counts above are unaffected).
	Archive      *archiveResult `json:"archive,omitempty"`
	ArchiveError string         `json:"archive_error,omitempty"`
}

// usageHookUploadTimeout bounds the hour counts' upload on a hook pass (the
// shared client waits 60 s). It lies inside archiveHookLimit, which counts
// from the sync's start; a test holds that, with the floor and the report,
// under usageHookTimeout (WP-1466).
var usageHookUploadTimeout = 8 * time.Second

// usageHookUploadBudget is all the time a hook pass gives the hour counts'
// uploads together, from the sync's start: each upload gets the least of
// usageHookUploadTimeout and what is left of it. Derived like archiveHookLimit:
// it lies inside that limit and, with the floor and the status post, under
// usageHookTimeout (a test holds that). When it is spent the stage stops as a
// failed upload does: nothing is lost, the chunk ids dedupe and the next sync
// sends the rest.
var usageHookUploadBudget = 10 * time.Second

// The batch sizes are variables for the tests.
var (
	usageBatchRows   = 1500
	usageBatchChunks = 150
)

const (
	usageStateFile = "usage-state.json"
	inventoryEvery = 12 * time.Hour
	// usageMissingGrace requires a transcript to be confirmed absent on disk
	// across separate syncs spanning at least 24 hours before its saved offset
	// is dropped, protecting against transient unmounts or file moves.
	usageMissingGrace = 24 * time.Hour
	// usagePruneEvery amortizes full st.Files lstat sweeps to at most once per
	// hour so per-turn hooks do not stat every tracked transcript on every turn.
	usagePruneEvery = time.Hour
)

// usageNow is the clock for usage-state grace checks (swapped in tests).
var usageNow = time.Now

// usageState is wp's memory of what was uploaded.
type usageState struct {
	Files        map[string]*usageFileState `json:"files"`
	Missing      map[string]int64           `json:"missing,omitempty"`   // path -> unix seconds first seen absent
	Cwds         []string                   `json:"cwds,omitempty"`      // known project/working dirs preserved for inventory after transcript pruning
	PrunedAt     int64                      `json:"pruned_at,omitempty"` // unix seconds of last completed pruneUsageState scan
	InventoryAt  int64                      `json:"inventory_at,omitempty"`
	InventorySum string                     `json:"inventory_sum,omitempty"`
}

func loadUsageState(dir string) usageState {
	var s usageState
	if err := readJSON(filepath.Join(dir, usageStateFile), &s); err != nil {
		return usageState{Files: map[string]*usageFileState{}}
	}
	if s.Files == nil {
		s.Files = map[string]*usageFileState{}
	}
	return s
}

// antigravitySiblingTranscript returns the companion Antigravity transcript
// path (transcript.jsonl <-> transcript_full.jsonl) for logical, or "" for
// other transcript names.
func antigravitySiblingTranscript(logical string) string {
	switch filepath.Base(logical) {
	case "transcript.jsonl":
		return filepath.Join(filepath.Dir(logical), "transcript_full.jsonl")
	case "transcript_full.jsonl":
		return filepath.Join(filepath.Dir(logical), "transcript.jsonl")
	}
	return ""
}

// transcriptRootDir returns the root directory that holds transcripts of p's
// harness (e.g. <claude>/projects, <agy>/brain, <codex>/sessions, or p's
// parent directory for other layouts). Requiring this root to exist as a
// directory prevents transient ENOENT on an unmounted or unavailable volume
// from wiping tracked state.
func transcriptRootDir(p string) string {
	clean := filepath.Clean(p)
	sep := string(filepath.Separator)
	if idx := strings.LastIndex(clean, sep+"projects"+sep); idx >= 0 {
		return clean[:idx+len(sep+"projects")]
	}
	if strings.Contains(clean, sep+".system_generated"+sep+"logs"+sep) {
		if idx := strings.LastIndex(clean, sep+"brain"+sep); idx >= 0 {
			return clean[:idx+len(sep+"brain")]
		}
	}
	for _, marker := range []string{"archived_sessions", "sessions"} {
		if idx := strings.LastIndex(clean, sep+marker+sep); idx >= 0 {
			return clean[:idx+len(sep+marker)]
		}
	}
	return filepath.Dir(clean)
}

func transcriptRootAvailable(root string, cache map[string]bool) bool {
	if root == "" {
		return false
	}
	if ok, seen := cache[root]; seen {
		return ok
	}
	fi, err := os.Stat(root)
	ok := err == nil && fi.IsDir()
	if cache != nil {
		cache[root] = ok
	}
	return ok
}

// usageTranscriptConfirmedGone reports whether p is confirmed absent on disk
// while its transcript root directory is available.
func usageTranscriptConfirmedGone(p string, rootAvail map[string]bool) bool {
	if !filepath.IsAbs(p) {
		return false
	}
	if !transcriptRootAvailable(transcriptRootDir(p), rootAvail) {
		return false
	}
	return usageTranscriptMissing(p)
}

func preserveCwd(cwdSet map[string]bool, cwd string) bool {
	cwd = filepath.Clean(cwd)
	if cwd == "" || cwd == "." || !filepath.IsAbs(cwd) {
		return false
	}
	changed := false
	if roots := projectRoots([]string{cwd}); len(roots) > 0 {
		for r := range roots {
			if !cwdSet[r] {
				cwdSet[r] = true
				changed = true
			}
		}
		return changed
	}
	if fi, err := os.Stat(cwd); err == nil && fi.IsDir() {
		if !cwdSet[cwd] {
			cwdSet[cwd] = true
			changed = true
		}
	}
	return changed
}

// maybePruneUsageState runs pruneUsageStateCtx at most once per usagePruneEvery
// (handling backward clock skew) and only advances st.PrunedAt when the full
// scan completes without context cancellation.
func maybePruneUsageState(ctx context.Context, st *usageState, live map[string]bool, now time.Time) (pruned int, dirty bool) {
	if st == nil {
		return 0, false
	}
	nowUnix := now.Unix()
	intervalSec := int64(usagePruneEvery / time.Second)
	if st.PrunedAt > 0 && st.PrunedAt <= nowUnix && nowUnix-st.PrunedAt < intervalSec {
		return 0, false
	}
	pruned, dirty, completed := pruneUsageStateCtx(ctx, st, live, now)
	if completed {
		if st.PrunedAt != nowUnix {
			st.PrunedAt = nowUnix
			dirty = true
		}
	}
	return pruned, dirty
}

// pruneUsageState tracks entries in st.Files whose transcript is confirmed
// absent on disk (neither the .jsonl nor its .jsonl.gz nor, for Antigravity,
// its sibling transcript exists) while its transcript root is available, and
// drops them once they remain absent for at least usageMissingGrace. Any Cwd
// from a dropped entry is preserved in st.Cwds while its project or directory
// still exists on disk so project-level inventory is not lost.
func pruneUsageState(st *usageState, live map[string]bool, now time.Time) (pruned int, dirty bool) {
	pruned, dirty, _ = pruneUsageStateCtx(context.Background(), st, live, now)
	return pruned, dirty
}

func pruneUsageStateCtx(ctx context.Context, st *usageState, live map[string]bool, now time.Time) (pruned int, dirty bool, completed bool) {
	if st == nil {
		return 0, false, true
	}
	if ctx != nil && ctx.Err() != nil {
		return 0, false, false
	}
	nowUnix := now.Unix()
	graceSec := int64(usageMissingGrace / time.Second)
	rootAvail := map[string]bool{}
	cwdSet := make(map[string]bool, len(st.Cwds))
	for _, d := range st.Cwds {
		if d != "" {
			cwdSet[filepath.Clean(d)] = true
		}
	}
	cwdsChanged := false
	i := 0
	for p, s := range st.Files {
		if i&255 == 0 && ctx != nil && ctx.Err() != nil {
			if cwdsChanged {
				st.Cwds = sortedKeys(cwdSet)
				dirty = true
			}
			return pruned, dirty, false
		}
		i++
		if p == "" || s == nil {
			delete(st.Files, p)
			delete(st.Missing, p)
			pruned++
			dirty = true
			continue
		}
		if live[p] {
			if _, had := st.Missing[p]; had {
				delete(st.Missing, p)
				dirty = true
			}
			continue
		}
		if !filepath.IsAbs(p) {
			if _, had := st.Missing[p]; had {
				delete(st.Missing, p)
				dirty = true
			}
			continue
		}
		if !transcriptRootAvailable(transcriptRootDir(p), rootAvail) {
			continue
		}
		if !usageTranscriptMissing(p) {
			if _, had := st.Missing[p]; had {
				delete(st.Missing, p)
				dirty = true
			}
			continue
		}
		first, seen := st.Missing[p]
		if !seen || first <= 0 || first > nowUnix {
			if st.Missing == nil {
				st.Missing = map[string]int64{}
			}
			st.Missing[p] = nowUnix
			dirty = true
			continue
		}
		if nowUnix-first >= graceSec {
			if s.Cwd != "" && preserveCwd(cwdSet, s.Cwd) {
				cwdsChanged = true
			}
			delete(st.Files, p)
			delete(st.Missing, p)
			pruned++
			dirty = true
		}
	}
	for p := range st.Missing {
		if _, ok := st.Files[p]; !ok {
			delete(st.Missing, p)
			dirty = true
		}
	}
	if len(st.Missing) == 0 {
		st.Missing = nil
	}
	for d := range cwdSet {
		if _, err := os.Stat(d); errors.Is(err, os.ErrNotExist) {
			parent := filepath.Dir(d)
			if parent != d {
				if pfi, perr := os.Stat(parent); perr == nil && pfi.IsDir() && len(projectRoots([]string{d})) == 0 {
					delete(cwdSet, d)
					cwdsChanged = true
				}
			}
		}
	}
	if cwdsChanged {
		if len(cwdSet) == 0 {
			st.Cwds = nil
		} else {
			st.Cwds = sortedKeys(cwdSet)
		}
		dirty = true
	}
	return pruned, dirty, true
}

// usageTranscriptMissing reports whether p is confirmed absent on disk: both
// the plain transcript and its .gz counterpart (plus any Antigravity sibling)
// must fail os.Lstat with os.ErrNotExist.
func usageTranscriptMissing(p string) bool {
	if !filepath.IsAbs(p) {
		return false
	}
	logical := logicalTranscript(p)
	if _, err := os.Lstat(logical); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	if strings.HasSuffix(logical, transcriptExt) {
		if _, err := os.Lstat(logical + ".gz"); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	if sibling := antigravitySiblingTranscript(logical); sibling != "" {
		if _, err := os.Lstat(sibling); !errors.Is(err, os.ErrNotExist) {
			return false
		}
		if _, err := os.Lstat(sibling + ".gz"); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

// claudeDir is Claude Code's config directory.
func claudeDir(override string) string {
	switch {
	case override != "":
		return override
	case os.Getenv("CLAUDE_CONFIG_DIR") != "":
		return os.Getenv("CLAUDE_CONFIG_DIR")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude")
}

// parseSince reads 30d, 12h, 2w, 90m (a bare number is days).
func parseSince(s string) (time.Duration, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return 0, nil
	}
	unit := time.Duration(24) * time.Hour
	if last := s[len(s)-1]; last < '0' || last > '9' {
		switch last {
		case 'm':
			unit = time.Minute
		case 'h':
			unit = time.Hour
		case 'd':
			unit = 24 * time.Hour
		case 'w':
			unit = 7 * 24 * time.Hour
		default:
			return 0, fmt.Errorf("--since is a number of days, or 90m, 12h, 30d, 4w, not %q", s)
		}
		s = s[:len(s)-1]
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("--since is a number of days, or 90m, 12h, 30d, 4w")
	}
	return time.Duration(n * float64(unit)), nil
}

// discoverTranscripts lists the transcripts under the config directory:
// <projects>/<dir>/<session>.jsonl and the subagents of each session.
func discoverTranscripts(root string, since time.Duration, only []string) ([]usageFile, error) {
	var files []usageFile
	cut := time.Time{}
	if since > 0 {
		cut = time.Now().Add(-since)
	}
	add := func(f usageFile) {
		if fi, _, _, err := lstatTranscript(f.Path); err == nil && fi.Mode().IsRegular() && (cut.IsZero() || fi.ModTime().After(cut)) {
			files = append(files, f)
		}
	}
	addSession := func(path string) {
		path = logicalTranscript(path)
		base := strings.TrimSuffix(filepath.Base(path), ".jsonl")
		add(usageFile{Path: path, Session: base, Kind: "main", Main: true})
		for _, sp := range subagentFiles(filepath.Join(filepath.Dir(path), base, "subagents")) {
			add(usageFile{Path: sp, Session: base, Kind: subagentType(sp)})
		}
	}
	if len(only) > 0 {
		for _, p := range only {
			if af, ok := antigravityUsageFileOfPath(p); ok {
				add(af)
				continue
			}
			if _, ok := harnessFileOfPath(p); ok {
				// Non-Claude harnesses without usage parsing (Codex) are archived
				// directly by usageArchive; do not parse them as Claude sessions.
				continue
			}
			addSession(p)
		}
		return files, nil
	}
	if root == "" {
		return nil, nil
	}
	projects := filepath.Join(root, "projects")
	if _, err := os.Stat(projects); err != nil {
		return nil, fmt.Errorf("no Claude Code transcripts at %s (use --dir if your config lives elsewhere)", projects)
	}
	mains, err := globTranscripts(filepath.Join(projects, "*"))
	if err != nil {
		return nil, err
	}
	for _, p := range mains {
		addSession(p)
	}
	known := map[string]bool{}
	for _, f := range files {
		known[f.Path] = true
	}
	dirs, _ := filepath.Glob(filepath.Join(projects, "*", "*", "subagents"))
	for _, d := range dirs {
		for _, sp := range subagentFiles(d) {
			if !known[sp] {
				add(usageFile{Path: sp, Session: filepath.Base(filepath.Dir(d)), Kind: subagentType(sp)})
			}
		}
	}
	return files, nil
}

// outdatedTranscripts lists the transcripts under root that an earlier sync
// read before this wp's newest kinds of row existed, whatever their age and
// whichever files this sync was asked for, leaving out those in have. A
// release that adds a kind of row so fills in the past on every machine's
// next sync, with nothing to run (WP-618), and each file's versions record
// how far it got. Only files already synced count: a transcript never
// uploaded still waits for --all (the archive pass counts those: older_files).
func outdatedTranscripts(root string, st *usageState, have []usageFile) []usageFile {
	if root == "" {
		return nil
	}
	under := filepath.Join(root, "projects") + string(filepath.Separator)
	old := map[string]bool{}
	for p, s := range st.Files {
		if s != nil && s.outdated() && strings.HasPrefix(p, under) {
			if fi, _, gz, err := lstatTranscript(p); err == nil && fi.Mode().IsRegular() && !s.refused(gz, fi.Size()) {
				old[p] = true
			}
		}
	}
	for _, f := range have {
		delete(old, f.Path)
	}
	if len(old) == 0 {
		return nil
	}
	all, err := discoverTranscripts(root, 0, nil)
	if err != nil {
		return nil
	}
	var out []usageFile
	for _, f := range all {
		if old[f.Path] {
			out = append(out, f)
		}
	}
	return out
}

// globTranscripts lists the transcripts directly in each directory matching
// dirPattern, as logical (.jsonl) paths: a .jsonl.gz counts as its .jsonl, and
// when both exist the transcript is listed once.
func globTranscripts(dirPattern string) ([]string, error) {
	plain, err := filepath.Glob(dirPattern + string(filepath.Separator) + "*" + transcriptExt)
	if err != nil {
		return nil, err
	}
	packed, err := filepath.Glob(dirPattern + string(filepath.Separator) + "*" + transcriptGzExt)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(plain)+len(packed))
	out := make([]string, 0, len(plain)+len(packed))
	for _, p := range append(plain, packed...) {
		if p = logicalTranscript(p); !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out, nil
}

// subagentFiles lists a session's subagent transcripts, including those a
// workflow started (subagents/workflows/<id>/agent-*.jsonl), as logical
// (.jsonl) paths; a compressed one is listed under its .jsonl name.
func subagentFiles(dir string) []string {
	var out []string
	seen := map[string]bool{}
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() || !strings.HasPrefix(d.Name(), "agent-") {
			return nil
		}
		if _, _, ok := transcriptName(d.Name()); ok {
			if p = logicalTranscript(p); !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
		return nil
	})
	return out
}

// subagentType reads agent-<id>.meta.json beside a subagent transcript.
func subagentType(path string) string {
	meta := strings.TrimSuffix(path, ".jsonl") + ".meta.json"
	fh, err := openRegularTranscript(meta)
	if err != nil {
		return "subagent"
	}
	defer func() { _ = fh.Close() }()
	b, err := io.ReadAll(io.LimitReader(fh, 1<<16))
	if err != nil {
		return "subagent"
	}
	var m struct {
		AgentType string `json:"agentType"`
	}
	if json.Unmarshal(b, &m) != nil || strings.TrimSpace(m.AgentType) == "" {
		return "subagent"
	}
	return truncRunes(strings.TrimSpace(m.AgentType), 80)
}

// tryLock takes a lock file without waiting; ok is false when another wp holds it.
func tryLock(path string, stale time.Duration) (unlock func(), ok bool) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, false
	}
	for range 2 {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- our own lock file
		if err == nil {
			nonce := newNonce()
			_, _ = f.WriteString(nonce)
			_ = f.Close()
			return func() {
				if b, err := os.ReadFile(path); err == nil && string(b) == nonce { // #nosec G304 -- our own lock file
					_ = os.Remove(path)
				}
			}, true
		}
		fi, serr := os.Stat(path)
		if serr != nil || time.Since(fi.ModTime()) <= stale {
			return nil, false
		}
		_ = os.Remove(path)
	}
	return nil, false
}

// idSet remembers message ids to tell when the same message is in two
// transcripts (a resumed session copies its history).
type idSet struct {
	mu   sync.Mutex
	seen map[uint64]struct{}
	n    int64
}

func (s *idSet) add(id string) {
	h := fnv.New64a()
	_, _ = h.Write([]byte(id))
	k := h.Sum64()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.seen[k]; ok {
		s.n++
		return
	}
	s.seen[k] = struct{}{}
}

// usageSync does one sync. It is safe to run from a hook, the runner and
// by hand at the same time: a second one finds the usage-sync lock taken and
// returns. The lock is let go before the archive pass, which has its own
// (usage-archive.lock): a pass that finds that taken leaves a note, and the
// holder looks once more before it ends.
func usageSync(c *cli, o usageSyncOptions) (*usageSyncResult, error) {
	started := time.Now()
	res := &usageSyncResult{Machine: machineName(), DryRun: o.DryRun}
	release := func() {}
	root := claudeDir(o.Dir)
	if root != "" && o.Dir == "" {
		if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
			root = ""
		}
	}
	includeHarnesses := shouldArchiveHarnesses(o, root)
	if root == "" {
		hasOnlyHarnessFiles := o.OnlyFiles && (o.OpenCodeSession != "" || slices.ContainsFunc(o.Files, func(p string) bool {
			_, ok := harnessFileOfPath(p)
			return ok
		}))
		if !hasOnlyHarnessFiles && (!includeHarnesses || !hasHarnessTranscriptSources()) {
			return nil, errors.New("can't find Claude Code's config directory; use --dir")
		}
	}
	if !o.DryRun {
		if c.server() == "" || c.token() == "" {
			return nil, errors.New("not logged in: wp auth login https://your-waypoint")
		}
		unlock, ok := tryLock(filepath.Join(c.dir, "usage-sync.lock"), 15*time.Minute)
		if !ok {
			return nil, errUsageBusy
		}
		release = sync.OnceFunc(unlock)
		defer release()
	}
	var files []usageFile
	if !o.OnlyFiles || len(o.Files) > 0 {
		var err error
		if root != "" || len(o.Files) > 0 {
			files, err = discoverTranscripts(root, o.Since, o.Files)
		}
		var agyFiles []usageFile
		if len(o.Files) == 0 && includeHarnesses {
			if home, herr := harnessHomeFn(); herr == nil && home != "" {
				agyFiles = discoverAntigravityUsageFiles(home, o.Since)
			}
		}
		if err != nil {
			if len(agyFiles) == 0 && (!includeHarnesses || !hasHarnessTranscriptSources()) {
				return nil, err
			}
			files = nil
		}
		files = append(files, agyFiles...)
	}
	st := loadUsageState(c.dir)
	for i := range files {
		if files[i].Harness != "antigravity" || st.Files[files[i].Path] != nil {
			continue
		}
		// If an earlier sync already tracked the sibling file (transcript_full.jsonl
		// vs transcript.jsonl), keep using that sibling to prevent double-counting.
		sibling := antigravitySiblingTranscript(files[i].Path)
		if sibling != "" && st.Files[sibling] != nil {
			if fi, err := os.Lstat(sibling); err == nil && fi.Mode().IsRegular() {
				files[i].Path = sibling
			} else {
				// The tracked sibling is gone: this file takes over what was
				// counted under it, so its steps aren't counted again.
				st.Files[files[i].Path] = agyMovedState(*st.Files[sibling])
				delete(st.Files, sibling)
				delete(st.Missing, sibling)
			}
		}
	}
	// Naming both siblings, or one file twice, leaves two entries on one
	// path; each would be parsed from the same state and counted again.
	seen := map[string]bool{}
	files = slices.DeleteFunc(files, func(f usageFile) bool {
		dup := seen[f.Path]
		seen[f.Path] = true
		return dup
	})
	stateDirty := false
	if !o.DryRun && !o.OnlyFiles && o.ctx().Err() == nil {
		pruneCtx := o.ctx()
		var pruneCancel context.CancelFunc
		if o.Hook {
			if left := usageHookUploadBudget/2 - time.Since(started); left > 0 {
				pruneCtx, pruneCancel = context.WithTimeout(pruneCtx, left)
			} else {
				pruneCtx, pruneCancel = context.WithCancel(pruneCtx)
				pruneCancel()
			}
		}
		res.Pruned, stateDirty = maybePruneUsageState(pruneCtx, &st, seen, usageNow())
		if pruneCancel != nil {
			pruneCancel()
		}
	}
	if !o.OnlyFiles {
		files = append(files, outdatedTranscripts(root, &st, files)...)
	}
	res.Files = len(files)
	if o.DryRun {
		cp := usageState{Files: map[string]*usageFileState{}, Cwds: slices.Clone(st.Cwds), InventoryAt: st.InventoryAt, InventorySum: st.InventorySum}
		for k, v := range st.Files {
			cv := *v
			cp.Files[k] = &cv
		}
		st = cp
	}

	repos := newRepoResolver()
	var shared *idSet
	if o.DryRun {
		shared = &idSet{seen: map[uint64]struct{}{}}
	}
	prevs := make(map[string]usageFileState, len(files))
	for _, f := range files {
		if p := st.Files[f.Path]; p != nil {
			prevs[f.Path] = *p
		}
	}
	jobs := make(chan usageFile)
	results := make(chan *usageParsed)
	var wg sync.WaitGroup
	workers := min(max(runtime.NumCPU(), 2), 8)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for f := range jobs {
				prev := prevs[f.Path]
				if prev.settled(f) {
					results <- &usageParsed{File: f, State: prev, From: prev.Off, To: prev.Off}
					continue
				}
				p, err := readUsageFile(f, cloneFileState(prev), repos.of, shared != nil)
				if err != nil {
					prev.refuse(err)
					results <- &usageParsed{File: f, State: prev, From: prev.Off, To: prev.Off, Stats: usageStats{Unknown: map[string]int64{"(unreadable file)": 1}, Skipped: 1}}
					continue
				}
				results <- p
			}
		}()
	}
	go func() {
		for _, f := range files {
			jobs <- f
		}
		close(jobs)
		wg.Wait()
		close(results)
	}()

	var pending []*usageParsed
	pendingRows := 0
	var health usageStats
	sessions := map[string]bool{}
	var flushErr error
	flush := func(inv *[]usageInventoryItem, final bool) {
		if flushErr != nil {
			return
		}
		var chunks []usageChunk
		for _, p := range pending {
			if p.Chunk.rows() > 0 {
				p.Chunk.ID = chunkID(res.Machine, p)
				chunks = append(chunks, p.Chunk)
			}
		}
		if !o.DryRun && (len(chunks) > 0 || inv != nil || final && !o.Hook) {
			body := map[string]any{"machine": res.Machine, "version": version, "chunks": chunks,
				"parsed": health.Parsed, "skipped": health.Skipped}
			if len(health.Unknown) > 0 {
				body["unknown"] = health.Unknown
			}
			if inv != nil {
				body["inventory"] = *inv
			}
			var ans struct {
				Accepted  int `json:"accepted"`
				Duplicate int `json:"duplicate"`
				Dropped   int `json:"traces_dropped"`
			}
			ctx, cancel := o.ctx(), context.CancelFunc(func() {})
			if o.Hook {
				left := usageHookUploadBudget - time.Since(started)
				if left <= 0 {
					flushErr = fmt.Errorf("the hook's %v budget for the hour counts' upload is spent; the rest goes next time", usageHookUploadBudget)
					return
				}
				ctx, cancel = context.WithTimeout(ctx, min(usageHookUploadTimeout, left))
			}
			raw, err := c.callCtx(ctx, "POST", "/api/v1/usage/ingest", body)
			cancel()
			if err == nil && len(raw) > 0 {
				err = json.Unmarshal(raw, &ans)
			}
			if err != nil {
				flushErr = err
				return
			}
			res.Accepted += ans.Accepted
			res.Duplicate += ans.Duplicate
			res.TracesDropped += ans.Dropped
		}
		res.Chunks += len(chunks)
		for _, p := range pending {
			ps := p.State
			st.Files[p.File.Path] = &ps
		}
		if !o.DryRun && (len(pending) > 0 || (final && (stateDirty || inv != nil))) {
			if err := writeCompactJSON(filepath.Join(c.dir, usageStateFile), st); err != nil {
				flushErr = err
			}
		}
		pending, pendingRows, health = nil, 0, usageStats{}
	}
	for p := range results {
		if p.Changed {
			res.FilesRead++
		}
		res.Bytes += p.Stats.Bytes
		res.Messages += p.Stats.Messages
		for _, m := range p.Chunk.Messages {
			res.Tokens.Input += m.Input
			res.Tokens.Output += m.Output
			res.Tokens.CacheWrite += m.CW5 + m.CW1
			res.Tokens.CacheRead += m.CR
		}
		res.ToolCalls += p.Stats.Calls
		res.Refusals += p.Stats.Refusals
		res.Risky += len(p.Chunk.Risky)
		res.Traces += len(p.Chunk.Traces)
		res.Parsed += p.Stats.Parsed
		res.Ignored += p.Stats.Ignored
		res.Skipped += p.Stats.Skipped
		for k, v := range p.Stats.Unknown {
			if res.Unknown == nil {
				res.Unknown = map[string]int64{}
			}
			res.Unknown[k] += v
		}
		for _, s := range p.Chunk.Sessions {
			sessions[s.Session] = true
		}
		if shared != nil {
			for _, id := range p.messageIDs {
				shared.add(id)
			}
		}
		health.add(p.Stats)
		pending = append(pending, p)
		pendingRows += p.Chunk.rows()
		if pendingRows >= usageBatchRows || len(pending) >= usageBatchChunks {
			flush(nil, false)
		}
		if o.Out != nil && res.Files > 200 && res.FilesRead%200 == 0 && p.Changed {
			_, _ = fmt.Fprintf(o.Out, "  … %d of %d transcripts\n", res.FilesRead, res.Files)
		}
	}
	res.Sessions = len(sessions)
	if shared != nil {
		res.SharedIDs = shared.n
	}

	var inv *[]usageInventoryItem
	if o.Inventory {
		cwds := map[string]bool{}
		for _, f := range st.Files {
			if f.Cwd != "" {
				cwds[f.Cwd] = true
			}
		}
		for _, d := range st.Cwds {
			if d != "" {
				cwds[d] = true
			}
		}
		items := collectInventory(root, sortedKeys(cwds))
		res.Inventory = map[string]int{}
		for _, it := range items {
			res.Inventory[it.Kind]++
		}
		sum := inventorySum(items)
		if o.DryRun || sum != st.InventorySum || time.Since(time.UnixMilli(st.InventoryAt)) > inventoryEvery {
			inv = &items
			if !o.DryRun {
				st.InventorySum, st.InventoryAt = sum, time.Now().UnixMilli()
			}
		}
	}
	flush(inv, true)
	if flushErr != nil && inv != nil {
		st.InventorySum, st.InventoryAt = "", 0
	}
	release()
	if !o.DryRun && !o.OnlyFiles && c.dir != "" && o.ctx().Err() == nil {
		now := usageNow()
		c.maybePruneBurnDir(now)
		c.maybeSweepTempFiles(now)
	}
	if !o.NoArchive && archiveEnabled() {
		ar, aerr := usageArchive(c, o, root, started)
		res.Archive = ar
		if aerr != nil {
			res.ArchiveError = aerr.Error()
		}
	} else if aerr := archiveReportOff(c, o); aerr != nil {
		res.ArchiveError = aerr.Error()
	}
	res.Elapsed = time.Since(started).Round(time.Millisecond).String()
	if flushErr != nil {
		return res, flushErr
	}
	return res, nil
}

// usageTokenSums totals what was read, so a dry run shows the scale.
type usageTokenSums struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheWrite int64 `json:"cache_write"`
	CacheRead  int64 `json:"cache_read"`
}

var errUsageBusy = errors.New("another wp record usage --from-transcripts is running")

// outdated says this wp would count rows the last read of the file didn't.
func (s *usageFileState) outdated() bool {
	return s.LV < usageLedgerVersion || s.RV < usageRiskyVersion || s.CV < usageCLIVersion || s.TV < usageTraceVersion
}

// settled says the file has nothing new for this wp to read: it ends where
// the last read did, or it is the .jsonl.gz that read finished or refused.
func (s *usageFileState) settled(f usageFile) bool {
	fi, _, gz, err := lstatTranscript(f.Path)
	if err != nil {
		return false
	}
	if s.refused(gz, fi.Size()) {
		return true
	}
	if s.FP == "" || s.outdated() || s.metaOutdated(f) {
		return false
	}
	if s.accepted(gz, fi.Size()) {
		return true
	}
	t, err := statTranscript(f.Path)
	return err == nil && s.Off == t.Size && s.Size == t.Size
}

func cloneFileState(s usageFileState) usageFileState {
	s.Last = append([]usageSeenMsg(nil), s.Last...)
	if s.CLIPending != nil {
		s.CLIPending = append([]usageCLIPending(nil), s.CLIPending...)
		for i := range s.CLIPending {
			s.CLIPending[i].Seen = append([]string(nil), s.CLIPending[i].Seen...)
		}
	}
	s.Trace = s.Trace.clone()
	if s.Open != nil {
		o := make(map[string]*usageOpenCall, len(s.Open))
		for k, v := range s.Open {
			c := *v
			o[k] = &c
		}
		s.Open = o
	}
	return s
}

func chunkID(machine string, p *usageParsed) string {
	key := fmt.Sprintf("%s|%s|%s|%d-%d", machine, p.File.Path, p.State.FP, p.From, p.To)
	if p.LedgerOnly {
		key += "|ledger"
	}
	if p.RiskyOnly {
		key += "|risky"
	}
	if p.CLIOnly {
		key += "|cli"
	}
	if p.TraceOnly {
		key += fmt.Sprintf("|trace%d", usageTraceVersion)
	}
	if p.MetaOnly {
		key += "|meta|" + p.State.Cwd + "|" + p.State.Title
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:12])
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
