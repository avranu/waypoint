package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func touchWithAge(t *testing.T, path string, data []byte, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func writeGzipTestFile(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("expected %s to exist, got: %v", filepath.Base(path), err)
	}
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("expected %s to be pruned, got err=%v", filepath.Base(path), err)
	}
}

func TestGuardSessionsPrunesStaleLiveAndSweepsBurnDir(t *testing.T) {
	c := &cli{dir: t.TempDir()}
	burnDir := filepath.Join(c.dir, "burn")
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	liveBody, _ := json.Marshal(guardLive{Cost: 4.5, Auto: true, Model: "claude-sonnet-5-5", At: now})

	activeLive := filepath.Join(burnDir, "active.live")
	recentLive := filepath.Join(burnDir, "recent.live")
	staleLive := filepath.Join(burnDir, "stale.live")
	touchWithAge(t, activeLive, liveBody, now.Add(-1*time.Minute))
	touchWithAge(t, recentLive, liveBody, now.Add(-15*time.Minute))
	touchWithAge(t, staleLive, liveBody, now.Add(-2*time.Hour))

	freshState := filepath.Join(burnDir, "fresh.json")
	oldState := filepath.Join(burnDir, "old.json")
	lockedState := filepath.Join(burnDir, "locked.json")
	lockedLock := filepath.Join(burnDir, "locked.json.lock")
	freshCI := filepath.Join(burnDir, "fresh.ci.json")
	oldCI := filepath.Join(burnDir, "old.ci.json")
	oldTmp := filepath.Join(burnDir, "orphaned.json.tmp")
	freshTmp := filepath.Join(burnDir, "writing.json.tmp")
	oldLock := filepath.Join(burnDir, "dead.json.lock")
	oldDeferred := filepath.Join(burnDir, "old.json.deferred.0001-0001-abc")
	freshDeferred := filepath.Join(burnDir, "fresh.json.deferred.0001-0001-def")

	touchWithAge(t, freshState, []byte(`{}`), now.Add(-2*24*time.Hour))
	touchWithAge(t, oldState, []byte(`{}`), now.Add(-8*24*time.Hour))
	touchWithAge(t, lockedState, []byte(`{}`), now.Add(-8*24*time.Hour))
	touchWithAge(t, lockedLock, []byte("nonce"), now.Add(-5*time.Second))
	touchWithAge(t, freshCI, []byte(`[]`), now.Add(-2*24*time.Hour))
	touchWithAge(t, oldCI, []byte(`[]`), now.Add(-8*24*time.Hour))
	touchWithAge(t, oldTmp, []byte(`{}`), now.Add(-2*time.Hour))
	touchWithAge(t, freshTmp, []byte(`{}`), now.Add(-5*time.Minute))
	touchWithAge(t, oldLock, []byte("nonce"), now.Add(-2*time.Hour))
	touchWithAge(t, oldDeferred, []byte(`{}`), now.Add(-8*24*time.Hour))
	touchWithAge(t, freshDeferred, []byte(`{}`), now.Add(-24*time.Hour))

	got := c.guardSessions(now)
	if len(got) != 1 || got[0]["session"] != "active" || got[0]["cost"] != 4.5 {
		t.Fatalf("guardSessions returned %+v, want only active session", got)
	}

	mustExist(t, activeLive)
	mustExist(t, recentLive)
	mustNotExist(t, staleLive)

	mustExist(t, freshState)
	mustNotExist(t, oldState)
	mustExist(t, lockedState)
	mustExist(t, lockedLock)
	mustExist(t, freshCI)
	mustNotExist(t, oldCI)
	mustNotExist(t, oldTmp)
	mustExist(t, freshTmp)
	mustNotExist(t, oldLock)
	mustNotExist(t, oldDeferred)
	mustExist(t, freshDeferred)

	// Within the 1-hour rate limit window: stale *.live files are still pruned
	// on every pulse, while old *.json files wait for the next hourly sweep.
	staleLive2 := filepath.Join(burnDir, "stale2.live")
	oldState2 := filepath.Join(burnDir, "old2.json")
	t2 := now.Add(30 * time.Minute)
	touchWithAge(t, staleLive2, liveBody, t2.Add(-2*time.Hour))
	touchWithAge(t, oldState2, []byte(`{}`), t2.Add(-8*24*time.Hour))

	_ = c.guardSessions(t2)
	mustNotExist(t, staleLive2)
	mustExist(t, oldState2)

	// Past the 1-hour rate limit window: the hourly burn/ sweep runs again.
	t3 := now.Add(61 * time.Minute)
	_ = c.guardSessions(t3)
	mustNotExist(t, oldState2)
}

func TestUsageSyncPrunesDeadEntriesAndWritesCompactState(t *testing.T) {
	e := newEnv(t)
	e.login()

	claudeRoot := filepath.Join(t.TempDir(), "claude")
	projDir := filepath.Join(claudeRoot, "projects", "-work-app")
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339)

	livePath := filepath.Join(projDir, "live.jsonl")
	if err := os.WriteFile(livePath, []byte(riskyToolUse("m-live", "t-live", "git status", at)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Compressed transcript exists only as .jsonl.gz; tracked under logical .jsonl key.
	archivedLogical := filepath.Join(projDir, "archived.jsonl")
	writeGzipTestFile(t, archivedLogical+".gz", []byte(riskyToolUse("m-arch", "t-arch", "git status", at)+"\n"))

	// Antigravity transcript_full.jsonl missing while sibling transcript.jsonl still exists.
	agyDir := filepath.Join(t.TempDir(), "brain", "conv-1", ".system_generated", "logs")
	agySibling := filepath.Join(agyDir, "transcript.jsonl")
	agyTrackedFull := filepath.Join(agyDir, "transcript_full.jsonl")
	if err := os.MkdirAll(agyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agySibling, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Dead entries: neither .jsonl nor .jsonl.gz (nor sibling) exists on disk.
	deadClaude := filepath.Join(projDir, "deleted.jsonl")
	deadAgy := filepath.Join(t.TempDir(), "brain", "conv-gone", ".system_generated", "logs", "transcript.jsonl")

	seed := usageState{
		Files: map[string]*usageFileState{
			archivedLogical: {Off: 120, Size: 120, FP: "fp-arch", LV: usageLedgerVersion, RV: usageRiskyVersion, CV: usageCLIVersion, TV: usageTraceVersion},
			agyTrackedFull:  {Off: 64, Size: 64, FP: "fp-agy", AgyNext: 5},
			deadClaude:      {Off: 42, Size: 42, FP: "fp-dead", Cwd: "/work/app"},
			deadAgy:         {Off: 19, Size: 19, FP: "fp-dead-agy"},
		},
	}
	statePath := filepath.Join(e.dir, usageStateFile)
	// Seed as indented JSON (the legacy format).
	if err := writeJSON(statePath, seed); err != nil {
		t.Fatal(err)
	}
	rawBefore, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(rawBefore, []byte("\n  ")) {
		t.Fatalf("expected seeded usage-state.json to be indented before sync")
	}

	c, _ := newCLI(&bytes.Buffer{}, &bytes.Buffer{})

	// DryRun must not prune or rewrite usage-state.json.
	if _, err := usageSync(c, usageSyncOptions{DryRun: true, NoArchive: true, Dir: claudeRoot, Files: []string{livePath}}); err != nil {
		t.Fatal(err)
	}
	afterDry := loadUsageState(e.dir)
	if afterDry.Files[deadClaude] == nil {
		t.Fatal("DryRun pruned dead entry from usage-state.json")
	}

	// Real sync prunes dead entries, preserves live + .gz + Antigravity sibling, and writes compact JSON.
	if _, err := usageSync(c, usageSyncOptions{Hook: true, NoArchive: true, Dir: claudeRoot, Files: []string{livePath}}); err != nil {
		t.Fatal(err)
	}

	after := loadUsageState(e.dir)
	if after.Files[livePath] == nil {
		t.Error("live transcript missing from usage-state.json")
	}
	if after.Files[archivedLogical] == nil {
		t.Error("gzipped transcript (.jsonl.gz) was dropped from usage-state.json")
	}
	if after.Files[agyTrackedFull] == nil {
		t.Error("Antigravity entry with existing sibling transcript was dropped from usage-state.json")
	}
	if after.Files[deadClaude] != nil {
		t.Error("deleted Claude transcript was not pruned from usage-state.json")
	}
	if after.Files[deadAgy] != nil {
		t.Error("deleted Antigravity transcript was not pruned from usage-state.json")
	}

	rawAfter, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	trimmed := bytes.TrimSuffix(rawAfter, []byte("\n"))
	if bytes.Contains(trimmed, []byte("\n")) {
		t.Errorf("usage-state.json is not compact single-line JSON:\n%s", string(rawAfter))
	}
	if !json.Valid(rawAfter) {
		t.Errorf("usage-state.json is not valid JSON")
	}
	fi, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("usage-state.json perms = %#o, want 0600", fi.Mode().Perm())
	}
}

func TestMaybeSweepTempFilesPrunesStaleKeepsRecentAndRateLimits(t *testing.T) {
	c := &cli{dir: t.TempDir()}
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	dirs := []string{
		c.dir,
		filepath.Join(c.dir, "burn"),
		filepath.Join(c.dir, "nudge"),
		filepath.Join(c.dir, "posted-taken"),
	}
	var stalePaths, recentPaths []string
	for i, d := range dirs {
		sp := filepath.Join(d, ".tmp-stale-"+strings.Repeat("a", i+1))
		rp := filepath.Join(d, ".tmp-recent-"+strings.Repeat("b", i+1))
		touchWithAge(t, sp, []byte("orphan"), now.Add(-2*time.Hour))
		touchWithAge(t, rp, []byte("inflight"), now.Add(-10*time.Minute))
		stalePaths = append(stalePaths, sp)
		recentPaths = append(recentPaths, rp)
	}

	// Non-temp files, directories, and symlinks must never be removed.
	keepCfg := filepath.Join(c.dir, "config.json")
	touchWithAge(t, keepCfg, []byte(`{}`), now.Add(-30*24*time.Hour))

	keepDir := filepath.Join(c.dir, ".tmp-dir")
	if err := os.MkdirAll(keepDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(keepDir, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}

	keepLink := filepath.Join(c.dir, ".tmp-link")
	if err := os.Symlink(keepCfg, keepLink); err != nil {
		t.Fatal(err)
	}

	c.maybeSweepTempFiles(now)

	for _, p := range stalePaths {
		mustNotExist(t, p)
	}
	for _, p := range recentPaths {
		mustExist(t, p)
	}
	mustExist(t, keepCfg)
	mustExist(t, keepDir)
	mustExist(t, keepLink)

	// Rate-limited within staleTempSweepEvery: a newly added stale temp file
	// waits until the next hourly sweep.
	laterStale := filepath.Join(c.dir, ".tmp-later")
	touchWithAge(t, laterStale, []byte("orphan"), now.Add(-2*time.Hour))

	c.maybeSweepTempFiles(now.Add(20 * time.Minute))
	mustExist(t, laterStale)

	c.maybeSweepTempFiles(now.Add(61 * time.Minute))
	mustNotExist(t, laterStale)
}
