package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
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
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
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
	touchWithAge(t, oldState, []byte(`{}`), now.Add(-burnStateMaxAge-24*time.Hour))
	touchWithAge(t, lockedState, []byte(`{}`), now.Add(-burnStateMaxAge-24*time.Hour))
	touchWithAge(t, lockedLock, []byte("nonce"), now.Add(-5*time.Second))
	touchWithAge(t, freshCI, []byte(`[]`), now.Add(-2*24*time.Hour))
	touchWithAge(t, oldCI, []byte(`[]`), now.Add(-burnStateMaxAge-24*time.Hour))
	touchWithAge(t, oldTmp, []byte(`{}`), now.Add(-2*time.Hour))
	touchWithAge(t, freshTmp, []byte(`{}`), now.Add(-5*time.Minute))
	touchWithAge(t, oldLock, []byte("nonce"), now.Add(-2*time.Hour))
	touchWithAge(t, oldDeferred, []byte(`{}`), now.Add(-burnStateMaxAge-24*time.Hour))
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
	touchWithAge(t, oldState2, []byte(`{}`), t2.Add(-burnStateMaxAge-24*time.Hour))

	_ = c.guardSessions(t2)
	mustNotExist(t, staleLive2)
	mustExist(t, oldState2)

	// Past the 1-hour rate limit window: the hourly burn/ sweep runs again.
	t3 := now.Add(61 * time.Minute)
	_ = c.guardSessions(t3)
	mustNotExist(t, oldState2)
}

func TestBurnPrunePreservesActiveGuardStopCronDeferredAndActiveCI(t *testing.T) {
	claudeRoot := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claudeRoot)

	c := &cli{dir: t.TempDir()}
	burnDir := filepath.Join(c.dir, "burn")
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	oldBurnNow := burnNow
	burnNow = func() time.Time { return now }
	defer func() { burnNow = oldBurnNow }()

	// Create transcripts on disk for sessions that can still be resumed.
	projDir := filepath.Join(claudeRoot, "projects", "-work-app")
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, sid := range []string{"stopped-live", "cron-live", "deferred-live", "budget-live"} {
		p := filepath.Join(projDir, sid+".jsonl")
		if err := os.WriteFile(p, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 5654.3: Fan-out budget-stopped session with transcript on disk survives pruning.
	budgetSt := burnState{Tree: newBurnTree(), BudgetSaid: true, BudgetStopped: true}
	budgetSt.Tree.Agents["main"] = &burnAgent{Kind: "main", Cost: 50}
	budgetBytes, _ := json.Marshal(budgetSt)
	budgetPath := filepath.Join(burnDir, "budget-live.json")
	touchWithAge(t, budgetPath, budgetBytes, now.Add(-10*24*time.Hour))

	// 5649.1: Stopped session with transcript on disk must survive past burnStateMaxAge.
	stoppedSt := burnState{
		Tree:  newBurnTree(),
		Guard: &guardLocal{Stopped: "session", AutoAt: now.Add(-10 * 24 * time.Hour), AutoCost: 0, LastCost: 200},
	}
	stoppedSt.Tree.Agents["main"] = &burnAgent{Kind: "main", Cost: 200}
	stoppedBytes, _ := json.Marshal(stoppedSt)
	stoppedPath := filepath.Join(burnDir, "stopped-live.json")
	touchWithAge(t, stoppedPath, stoppedBytes, now.Add(-10*24*time.Hour))

	// Stopped session whose transcript was deleted can be pruned.
	stoppedGonePath := filepath.Join(burnDir, "stopped-gone.json")
	touchWithAge(t, stoppedGonePath, stoppedBytes, now.Add(-10*24*time.Hour))

	// 5649.1: Session with an unexpired cron (FireAt in future / within cronMaxAge)
	// must survive even if the file mtime is older than burnStateMaxAge.
	cronPrompt := "scheduled check"
	cronSt := burnState{
		Tree: newBurnTree(),
		Crons: []guardCron{{
			ID:     "c1",
			Sum:    promptSum(cronPrompt),
			At:     now.Add(-9 * 24 * time.Hour),
			FireAt: now.Add(1 * time.Hour),
		}},
	}
	cronBytes, _ := json.Marshal(cronSt)
	cronPath := filepath.Join(burnDir, "cron-live.json")
	touchWithAge(t, cronPath, cronBytes, now.Add(-9*24*time.Hour))

	// 5649.3: Pending deferred guard-prompt outcome for a resumable session must survive.
	deferredStatePath := filepath.Join(burnDir, "deferred-live.json")
	deferredOutcomePath := deferredStatePath + guardDeferredMark + "0001-0001-abc"
	touchWithAge(t, deferredStatePath, []byte(`{"tree":{"seen":{},"offsets":{},"agents":{},"minutes":{}}}`), now.Add(-10*24*time.Hour))
	touchWithAge(t, deferredOutcomePath, []byte(`{"at":"2026-12-12T12:00:00Z","by_auto":false,"apply":true}`), now.Add(-10*24*time.Hour))

	// Orphaned deferred outcome for a gone session (no transcript, no state) is pruned.
	orphanDeferredPath := filepath.Join(burnDir, "gone-deferred.json"+guardDeferredMark+"0001-0001-xyz")
	touchWithAge(t, orphanDeferredPath, []byte(`{"at":"2026-12-12T12:00:00Z","apply":true}`), now.Add(-10*24*time.Hour))

	// 5649.4: Active session's .ci.json (stale mtime, but fresh .json state) must survive.
	activeCIState := filepath.Join(burnDir, "active-ci.json")
	activeCIPath := filepath.Join(burnDir, "active-ci.ci.json")
	touchWithAge(t, activeCIState, []byte(`{}`), now.Add(-1*time.Hour))
	touchWithAge(t, activeCIPath, []byte(`["finding-1"]`), now.Add(-10*24*time.Hour))

	// 5649.13: .json.tmp with a fresh lock and unrelated file in burn/ must survive.
	lockedTmp := filepath.Join(burnDir, "inflight.json.tmp")
	lockedTmpLock := filepath.Join(burnDir, "inflight.json.lock")
	touchWithAge(t, lockedTmp, []byte(`{}`), now.Add(-2*time.Hour))
	touchWithAge(t, lockedTmpLock, []byte("nonce"), now.Add(-5*time.Second))
	unrelatedFile := filepath.Join(burnDir, "notes.txt")
	touchWithAge(t, unrelatedFile, []byte("keep"), now.Add(-30*24*time.Hour))

	_ = c.guardSessions(now)

	mustExist(t, stoppedPath)
	mustNotExist(t, stoppedGonePath)
	mustExist(t, budgetPath)
	mustExist(t, cronPath)
	mustExist(t, deferredStatePath)
	mustExist(t, deferredOutcomePath)
	mustNotExist(t, orphanDeferredPath)
	mustExist(t, activeCIPath)
	mustExist(t, lockedTmp)
	mustExist(t, unrelatedFile)

	// Confirm the preserved cron still classifies the scheduled wake-up as
	// automation when it fires at FireAt.
	burnNow = func() time.Time { return now.Add(1 * time.Hour) }
	if _, byAuto := c.guardUserPrompt("cron-live", cronPrompt); !byAuto {
		t.Errorf("guardUserPrompt after burn prune: byAuto = false, want true for preserved cron")
	}
	burnNow = func() time.Time { return now }
	// Confirm the preserved stop still holds.
	if rule := c.guardStopped("stopped-live"); rule != "session" {
		t.Errorf("guardStopped after burn prune = %q, want %q", rule, "session")
	}
}

func TestBurnPruneBoundariesCapAndSharedStamp(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	liveBody, _ := json.Marshal(guardLive{Cost: 1.0, Auto: true, Model: "claude-sonnet-5-5", At: now})

	// Boundary checks: exact threshold stays, threshold+1s crosses.
	t.Run("exact_age_boundaries", func(t *testing.T) {
		c := &cli{dir: t.TempDir()}
		burnDir := filepath.Join(c.dir, "burn")

		atActive := filepath.Join(burnDir, "at-active.live")
		pastActive := filepath.Join(burnDir, "past-active.live")
		atMaxLive := filepath.Join(burnDir, "at-max.live")
		pastMaxLive := filepath.Join(burnDir, "past-max.live")
		atMaxState := filepath.Join(burnDir, "at-max.json")
		pastMaxState := filepath.Join(burnDir, "past-max.json")
		atLockState := filepath.Join(burnDir, "at-lock.json")
		atLock := filepath.Join(burnDir, "at-lock.json.lock")
		pastLockState := filepath.Join(burnDir, "past-lock.json")
		pastLock := filepath.Join(burnDir, "past-lock.json.lock")

		touchWithAge(t, atActive, liveBody, now.Add(-guardLiveActive))
		touchWithAge(t, pastActive, liveBody, now.Add(-guardLiveActive-time.Second))
		touchWithAge(t, atMaxLive, liveBody, now.Add(-guardLiveMaxAge))
		touchWithAge(t, pastMaxLive, liveBody, now.Add(-guardLiveMaxAge-time.Second))
		touchWithAge(t, atMaxState, []byte(`{}`), now.Add(-burnStateMaxAge))
		touchWithAge(t, pastMaxState, []byte(`{}`), now.Add(-burnStateMaxAge-time.Second))
		touchWithAge(t, atLockState, []byte(`{}`), now.Add(-burnStateMaxAge-time.Hour))
		touchWithAge(t, atLock, []byte("n"), now.Add(-staleLockAge))
		touchWithAge(t, pastLockState, []byte(`{}`), now.Add(-burnStateMaxAge-time.Hour))
		touchWithAge(t, pastLock, []byte("n"), now.Add(-staleLockAge-time.Second))

		got := c.guardSessions(now)
		if len(got) != 1 || got[0]["session"] != "at-active" {
			t.Fatalf("guardSessions at active boundary = %+v, want only at-active", got)
		}
		mustExist(t, atActive)
		mustExist(t, pastActive)
		mustExist(t, atMaxLive)
		mustNotExist(t, pastMaxLive)
		mustExist(t, atMaxState)
		mustNotExist(t, pastMaxState)
		mustExist(t, atLockState)
		mustNotExist(t, pastLockState)
	})

	// 5649.6: 200-session cap still prunes stale .live files beyond the cap.
	t.Run("session_cap_still_prunes_stale_live", func(t *testing.T) {
		c := &cli{dir: t.TempDir()}
		burnDir := filepath.Join(c.dir, "burn")
		for i := range guardSessionCap + 5 {
			p := filepath.Join(burnDir, fmt.Sprintf("a-%03d.live", i))
			touchWithAge(t, p, liveBody, now.Add(-time.Minute))
		}
		staleAfterCap := filepath.Join(burnDir, "z-stale.live")
		touchWithAge(t, staleAfterCap, liveBody, now.Add(-guardLiveMaxAge-time.Minute))

		got := c.guardSessions(now)
		if len(got) != guardSessionCap {
			t.Fatalf("guardSessions len = %d, want cap %d", len(got), guardSessionCap)
		}
		mustNotExist(t, staleAfterCap)
	})

	// 5649.5 & 5649.6: shared stamp between guardSessions & maybePruneBurnDir,
	// plus future-mtime clock-skew recovery in claimSweepWindow.
	t.Run("shared_stamp_and_clock_skew", func(t *testing.T) {
		c := &cli{dir: t.TempDir()}
		burnDir := filepath.Join(c.dir, "burn")
		old1 := filepath.Join(burnDir, "old1.json")
		touchWithAge(t, old1, []byte(`{}`), now.Add(-burnStateMaxAge-time.Hour))

		c.maybePruneBurnDir(now)
		mustNotExist(t, old1)

		// Stamp claimed by maybePruneBurnDir suppresses guardSessions's burn sweep within the hour.
		old2 := filepath.Join(burnDir, "old2.json")
		touchWithAge(t, old2, []byte(`{}`), now.Add(-burnStateMaxAge-time.Hour))
		_ = c.guardSessions(now.Add(15 * time.Minute))
		mustExist(t, old2)

		// Future stamp mtime (clock jumped backward) counts as due and resets the stamp.
		stamp := filepath.Join(c.dir, burnPruneStamp)
		future := now.Add(2 * time.Hour)
		if err := os.Chtimes(stamp, future, future); err != nil {
			t.Fatal(err)
		}
		_ = c.guardSessions(now.Add(20 * time.Minute))
		mustNotExist(t, old2)
	})
}

func TestUsageSyncPrunesDeadEntriesAndWritesCompactState(t *testing.T) {
	e := newEnv(t)
	e.login()

	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	curNow := t0
	oldUsageNow := usageNow
	usageNow = func() time.Time { return curNow }
	defer func() { usageNow = oldUsageNow }()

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

	// Antigravity transcript_full.jsonl missing while plain sibling transcript.jsonl exists.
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

	// Also place stale burn/ and .tmp-* files to verify usageSync triggers both sweeps (5649.13).
	staleBurn := filepath.Join(e.dir, "burn", "stale-from-sync.json")
	staleTemp := filepath.Join(e.dir, ".tmp-from-sync")
	touchWithAge(t, staleBurn, []byte(`{}`), t0.Add(-burnStateMaxAge-24*time.Hour))
	touchWithAge(t, staleTemp, []byte("orphan"), t0.Add(-2*time.Hour))

	seed := usageState{
		Files: map[string]*usageFileState{
			archivedLogical: {Off: 120, Size: 120, FP: "fp-arch", LV: usageLedgerVersion, RV: usageRiskyVersion, CV: usageCLIVersion, TV: usageTraceVersion},
			agyTrackedFull:  {Off: 64, Size: 64, FP: "fp-agy", AgyNext: 5},
			deadClaude:      {Off: 42, Size: 42, FP: "fp-dead", Cwd: "/work/app"},
			deadAgy:         {Off: 19, Size: 19, FP: "fp-dead-agy"},
		},
	}
	statePath := filepath.Join(e.dir, usageStateFile)
	if err := writeJSON(statePath, seed); err != nil {
		t.Fatal(err)
	}
	rawIndented, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(rawIndented, []byte("\n  ")) {
		t.Fatalf("expected seeded usage-state.json to be indented before sync")
	}

	// 5649.16: Verify compact serialization is strictly smaller than indented JSON for the same state.
	compactCheck := filepath.Join(t.TempDir(), "compact.json")
	if err := writeCompactJSON(compactCheck, seed); err != nil {
		t.Fatal(err)
	}
	rawCompactSame, err := os.ReadFile(compactCheck)
	if err != nil {
		t.Fatal(err)
	}
	if len(rawCompactSame) >= len(rawIndented) {
		t.Errorf("compact JSON size (%d) not smaller than indented JSON (%d)", len(rawCompactSame), len(rawIndented))
	}

	c, _ := newCLI(&bytes.Buffer{}, &bytes.Buffer{})

	// DryRun must not prune, mark missing, or rewrite usage-state.json.
	if _, err := usageSync(c, usageSyncOptions{DryRun: true, NoArchive: true, Dir: claudeRoot, Files: []string{livePath}}); err != nil {
		t.Fatal(err)
	}
	afterDry := loadUsageState(e.dir)
	if afterDry.Files[deadClaude] == nil || len(afterDry.Missing) != 0 {
		t.Fatalf("DryRun mutated usage-state.json: dead=%v missing=%v", afterDry.Files[deadClaude], afterDry.Missing)
	}

	// First real sync at t0: marks dead entries in Missing (grace window), compacts JSON, and sweeps burn/ + .tmp-*.
	res1, err := usageSync(c, usageSyncOptions{Hook: true, NoArchive: true, Dir: claudeRoot, Files: []string{livePath}})
	if err != nil {
		t.Fatal(err)
	}
	if res1.Pruned != 0 {
		t.Errorf("first sync pruned %d entries before grace window elapsed, want 0", res1.Pruned)
	}
	mustNotExist(t, staleBurn)
	mustNotExist(t, staleTemp)

	afterFirst := loadUsageState(e.dir)
	if afterFirst.Files[deadClaude] == nil || afterFirst.Missing[deadClaude] != t0.Unix() {
		t.Fatalf("first sync should keep deadClaude in grace window: file=%v missing=%d", afterFirst.Files[deadClaude], afterFirst.Missing[deadClaude])
	}

	// Second sync after usageMissingGrace elapses: drops confirmed-gone entries and reports res.Pruned.
	curNow = t0.Add(usageMissingGrace + time.Second)
	res2, err := usageSync(c, usageSyncOptions{Hook: true, NoArchive: true, Dir: claudeRoot, Files: []string{livePath}})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Pruned != 2 {
		t.Errorf("second sync res.Pruned = %d, want 2", res2.Pruned)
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
		t.Error("deleted Claude transcript was not pruned after grace window")
	}
	if after.Files[deadAgy] != nil {
		t.Error("deleted Antigravity transcript was not pruned after grace window")
	}
	if len(after.Missing) != 0 {
		t.Errorf("expected Missing map to be cleared after pruning, got %v", after.Missing)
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

func TestUsageSyncMissingGraceWindowAndPruneOnlyPersistence(t *testing.T) {
	e := newEnv(t)
	e.login()

	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	curNow := t0
	oldUsageNow := usageNow
	usageNow = func() time.Time { return curNow }
	defer func() { usageNow = oldUsageNow }()

	claudeRoot := filepath.Join(t.TempDir(), "claude")
	projDir := filepath.Join(claudeRoot, "projects", "-work-app")
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		t.Fatal(err)
	}
	transientPath := filepath.Join(projDir, "transient.jsonl")
	gonePath := filepath.Join(projDir, "gone.jsonl")
	seed := usageState{
		Files: map[string]*usageFileState{
			transientPath: {Off: 512, Size: 512, FP: "fp-transient", LV: usageLedgerVersion, RV: usageRiskyVersion, CV: usageCLIVersion, TV: usageTraceVersion},
			gonePath:      {Off: 256, Size: 256, FP: "fp-gone", LV: usageLedgerVersion, RV: usageRiskyVersion, CV: usageCLIVersion, TV: usageTraceVersion},
		},
	}
	if err := writeJSON(filepath.Join(e.dir, usageStateFile), seed); err != nil {
		t.Fatal(err)
	}

	c, _ := newCLI(&bytes.Buffer{}, &bytes.Buffer{})

	// 5649.11: OnlyFiles: true with Files: nil guarantees len(pending) == 0,
	// isolating the stateDirty persistence path.
	res1, err := usageSync(c, usageSyncOptions{Hook: true, OnlyFiles: true, NoArchive: true, Dir: claudeRoot})
	if err != nil {
		t.Fatal(err)
	}
	if res1.Files != 0 || res1.Pruned != 0 {
		t.Fatalf("first prune-only sync = %+v, want 0 files and 0 pruned", res1)
	}
	afterFirst := loadUsageState(e.dir)
	if afterFirst.Files[transientPath] == nil || afterFirst.Files[transientPath].Off != 512 {
		t.Fatalf("transient transcript dropped on first absence check: %+v", afterFirst.Files[transientPath])
	}
	if afterFirst.Missing[transientPath] != t0.Unix() || afterFirst.Missing[gonePath] != t0.Unix() {
		t.Fatalf("missing markers not persisted when len(pending)==0: %+v", afterFirst.Missing)
	}

	// transientPath reappears before the grace window expires: its Missing marker
	// is cleared and its saved offset is preserved.
	if err := os.WriteFile(transientPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	curNow = t0.Add(usageMissingGrace + time.Second)
	res2, err := usageSync(c, usageSyncOptions{Hook: true, OnlyFiles: true, NoArchive: true, Dir: claudeRoot})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Pruned != 1 {
		t.Fatalf("second prune-only sync res.Pruned = %d, want 1", res2.Pruned)
	}
	afterSecond := loadUsageState(e.dir)
	if afterSecond.Files[transientPath] == nil || afterSecond.Files[transientPath].Off != 512 {
		t.Fatalf("reappeared transcript lost its saved offset: %+v", afterSecond.Files[transientPath])
	}
	if afterSecond.Files[gonePath] != nil {
		t.Fatalf("gone transcript was not pruned on prune-only sync (len(pending)==0)")
	}
	if len(afterSecond.Missing) != 0 {
		t.Fatalf("expected Missing map empty after recovery+prune, got %+v", afterSecond.Missing)
	}
}

func TestPruneUsageStateSafetyGuardsAndAntigravityGzSiblings(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	oldMissing := now.Add(-usageMissingGrace - time.Hour).Unix()

	tmp := t.TempDir()
	// Dangling symlink: os.Lstat succeeds on the symlink itself, so must not be treated as missing.
	dangling := filepath.Join(tmp, "dangling.jsonl")
	if err := os.Symlink(filepath.Join(tmp, "missing-target.jsonl"), dangling); err != nil {
		t.Fatal(err)
	}

	// 5649.14: Antigravity .gz siblings in both directions + dead transcript_full.jsonl.
	agyDir1 := filepath.Join(tmp, "agy-1")
	agyCompactMissing := filepath.Join(agyDir1, "transcript.jsonl")
	writeGzipTestFile(t, filepath.Join(agyDir1, "transcript_full.jsonl.gz"), []byte("{}\n"))

	agyDir2 := filepath.Join(tmp, "agy-2")
	agyFullMissing := filepath.Join(agyDir2, "transcript_full.jsonl")
	writeGzipTestFile(t, filepath.Join(agyDir2, "transcript.jsonl.gz"), []byte("{}\n"))

	agyDeadFull := filepath.Join(tmp, "agy-dead", "transcript_full.jsonl")

	// Non-ENOENT Lstat error (EACCES) when not running as root.
	var eaccesPath string
	if os.Geteuid() != 0 {
		lockedDir := filepath.Join(tmp, "noaccess")
		if err := os.MkdirAll(lockedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		eaccesPath = filepath.Join(lockedDir, "secret.jsonl")
		if err := os.WriteFile(eaccesPath, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(lockedDir, 0o000); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(lockedDir, 0o700) }()
	}

	st := usageState{
		Files: map[string]*usageFileState{
			"":                {Off: 1},
			"/tmp/nil-entry":  nil,
			"relative.jsonl":  {Off: 10},
			dangling:          {Off: 20},
			agyCompactMissing: {Off: 30},
			agyFullMissing:    {Off: 40},
			agyDeadFull:       {Off: 50},
		},
		Missing: map[string]int64{
			agyDeadFull: oldMissing,
		},
	}
	if eaccesPath != "" {
		st.Files[eaccesPath] = &usageFileState{Off: 60}
		st.Missing[eaccesPath] = oldMissing
	}

	pruned, dirty := pruneUsageState(&st, nil, now)
	if !dirty || pruned != 3 {
		t.Fatalf("pruneUsageState = (pruned=%d, dirty=%v), want (3, true)", pruned, dirty)
	}
	if _, ok := st.Files[""]; ok {
		t.Error("empty key was not pruned")
	}
	if _, ok := st.Files["/tmp/nil-entry"]; ok {
		t.Error("nil entry was not pruned")
	}
	if _, ok := st.Files[agyDeadFull]; ok {
		t.Error("dead transcript_full.jsonl was not pruned")
	}
	for _, keep := range []string{"relative.jsonl", dangling, agyCompactMissing, agyFullMissing} {
		if st.Files[keep] == nil {
			t.Errorf("entry %q should have been preserved", keep)
		}
	}
	if eaccesPath != "" && st.Files[eaccesPath] == nil {
		t.Error("EACCES path should have been preserved on non-ENOENT Lstat error")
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
