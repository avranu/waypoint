package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

func TestGuardSessionsReadOnlyAndMaybePruneBurnDirSweeps(t *testing.T) {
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
	oldDeferred := filepath.Join(burnDir, "orphan.json.deferred.0001-0001-abc")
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

	// guardSessions is read-only: it returns active sessions without deleting files.
	got := c.guardSessions(now)
	if len(got) != 1 || got[0]["session"] != "active" || got[0]["cost"] != 4.5 {
		t.Fatalf("guardSessions returned %+v, want only active session", got)
	}
	mustExist(t, staleLive)
	mustExist(t, oldState)

	// maybePruneBurnDir sweeps expired files in a single O(N) pass.
	c.maybePruneBurnDir(now)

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

	// Within the 1-hour rate limit window: maybePruneBurnDir is a no-op.
	staleLive2 := filepath.Join(burnDir, "stale2.live")
	oldState2 := filepath.Join(burnDir, "old2.json")
	t2 := now.Add(30 * time.Minute)
	touchWithAge(t, staleLive2, liveBody, t2.Add(-2*time.Hour))
	touchWithAge(t, oldState2, []byte(`{}`), t2.Add(-burnStateMaxAge-24*time.Hour))

	c.maybePruneBurnDir(t2)
	mustExist(t, staleLive2)
	mustExist(t, oldState2)

	// Past the 1-hour rate limit window: the hourly burn/ sweep runs again.
	t3 := now.Add(61 * time.Minute)
	c.maybePruneBurnDir(t3)
	mustNotExist(t, staleLive2)
	mustNotExist(t, oldState2)
}

func TestPulseSendsBeforePruningAndRestoresTripsOnFailure(t *testing.T) {
	// c11363: pulse() must collect live sessions, take trips, and send the POST
	// (or putBack trips on failure) BEFORE running maybePruneBurnDir / maybeSweepTempFiles.
	t.Run("success_prunes_after_post", func(t *testing.T) {
		c := &cli{dir: t.TempDir()}
		burnDir := filepath.Join(c.dir, "burn")
		now := time.Now()
		liveBody, _ := json.Marshal(guardLive{Cost: 3.0, Auto: true, Model: "claude-sonnet-5-5", At: now})
		touchWithAge(t, filepath.Join(burnDir, "active.live"), liveBody, now.Add(-30*time.Second))
		staleLive := filepath.Join(burnDir, "stale.live")
		staleState := filepath.Join(burnDir, "stale.json")
		touchWithAge(t, staleLive, liveBody, now.Add(-2*time.Hour))
		touchWithAge(t, staleState, []byte(`{}`), now.Add(-burnStateMaxAge-24*time.Hour))
		c.queueGuardTrip(guardTrip{Session: "active", Rule: "session", Action: "told", Cost: 3.0, At: now})

		var postSawStale, postSawStamp bool
		var gotSessions, gotTrips int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/sessions/pulse" {
				http.NotFound(w, r)
				return
			}
			_, errStale := os.Lstat(staleState)
			postSawStale = errStale == nil
			_, errStamp := os.Lstat(filepath.Join(c.dir, burnPruneStamp))
			postSawStamp = errStamp == nil
			var body struct {
				Sessions []map[string]any `json:"sessions"`
				Trips    []guardTrip      `json:"trips"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotSessions = len(body.Sessions)
			gotTrips = len(body.Trips)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"guard":{"enabled":true}}`))
		}))
		defer srv.Close()
		c.cfg.Server = srv.URL
		c.cfg.Token = "tok"

		if !c.pulse() {
			t.Fatal("pulse() = false, want true")
		}
		if !postSawStale || postSawStamp {
			t.Errorf("during POST: staleState existed=%v (want true), burnPruneStamp existed=%v (want false)", postSawStale, postSawStamp)
		}
		if gotSessions != 1 || gotTrips != 1 {
			t.Errorf("POST received sessions=%d trips=%d, want 1 and 1", gotSessions, gotTrips)
		}
		// After pulse returns, deferred maintenance has pruned the stale burn files.
		mustNotExist(t, staleLive)
		mustNotExist(t, staleState)
		mustExist(t, filepath.Join(c.dir, burnPruneStamp))
	})

	t.Run("failure_restores_trips_before_pruning", func(t *testing.T) {
		c := &cli{dir: t.TempDir()}
		burnDir := filepath.Join(c.dir, "burn")
		now := time.Now()
		staleState := filepath.Join(burnDir, "stale.json")
		touchWithAge(t, staleState, []byte(`{}`), now.Add(-burnStateMaxAge-24*time.Hour))
		c.queueGuardTrip(guardTrip{Session: "s1", Rule: "churn", Action: "stopped", Cost: 12.0, At: now})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer srv.Close()
		c.cfg.Server = srv.URL
		c.cfg.Token = "tok"

		if c.pulse() {
			t.Fatal("pulse() = true on 500, want false")
		}
		// Trips were restored by putBack before pruning ran.
		var q []guardTrip
		if err := readJSON(c.guardTripsPath(), &q); err != nil || len(q) != 1 || q[0].Session != "s1" {
			t.Fatalf("guard trips after failed pulse = %+v (err=%v), want 1 restored trip", q, err)
		}
		// Maintenance still ran after putBack.
		mustNotExist(t, staleState)
	})
}

func TestBurnPrunePreservesActiveGuardStopCronDeferredActiveCIAndMixedConfigDirs(t *testing.T) {
	// Sweeper uses an empty CLAUDE_CONFIG_DIR A while resumable sessions live
	// under a second CLAUDE_CONFIG_DIR B (5699.1) or have no TranscriptPath recorded.
	sweeperConfigA := t.TempDir()
	sessionConfigB := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", sweeperConfigA)

	c := &cli{dir: t.TempDir()}
	burnDir := filepath.Join(c.dir, "burn")
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	oldBurnNow := burnNow
	burnNow = func() time.Time { return now }
	defer func() { burnNow = oldBurnNow }()

	projDirB := filepath.Join(sessionConfigB, "projects", "-work-app")
	if err := os.MkdirAll(projDirB, 0o700); err != nil {
		t.Fatal(err)
	}
	liveTranscriptB := filepath.Join(projDirB, "stopped-recorded.jsonl")
	if err := os.WriteFile(liveTranscriptB, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	deferredTranscriptB := filepath.Join(projDirB, "deferred-live.jsonl")
	if err := os.WriteFile(deferredTranscriptB, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	budgetTranscriptB := filepath.Join(projDirB, "budget-live.jsonl")
	if err := os.WriteFile(budgetTranscriptB, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Confirmed-gone transcript under existing projDirB.
	goneTranscriptB := filepath.Join(projDirB, "stopped-gone.jsonl")
	goneDeferredTranscriptB := filepath.Join(projDirB, "deferred-gone.jsonl")

	// 5654.3 / 5699.1: Fan-out budget-stopped session in config B survives sweep under config A.
	budgetSt := burnState{Tree: newBurnTree(), TranscriptPath: budgetTranscriptB, BudgetSaid: true, BudgetStopped: true}
	budgetSt.Tree.Agents["main"] = &burnAgent{Kind: "main", Cost: 50}
	budgetBytes, _ := json.Marshal(budgetSt)
	budgetPath := filepath.Join(burnDir, "budget-live.json")
	touchWithAge(t, budgetPath, budgetBytes, now.Add(-10*24*time.Hour))

	// 5655.1 / 5699.1: Stopped session with TranscriptPath in config B survives sweep under config A.
	stoppedRecSt := burnState{
		Tree:           newBurnTree(),
		TranscriptPath: liveTranscriptB,
		Guard:          &guardLocal{Stopped: "session", AutoAt: now.Add(-10 * 24 * time.Hour), AutoCost: 0, LastCost: 200},
	}
	stoppedRecSt.Tree.Agents["main"] = &burnAgent{Kind: "main", Cost: 200}
	stoppedRecBytes, _ := json.Marshal(stoppedRecSt)
	stoppedRecPath := filepath.Join(burnDir, "stopped-recorded.json")
	touchWithAge(t, stoppedRecPath, stoppedRecBytes, now.Add(-10*24*time.Hour))
	stoppedRecCIPath := filepath.Join(burnDir, "stopped-recorded.ci.json")
	touchWithAge(t, stoppedRecCIPath, []byte(`["f1"]`), now.Add(-10*24*time.Hour))

	// 5699.1: Legacy stopped session WITHOUT TranscriptPath recorded is conservatively preserved.
	stoppedLegacySt := burnState{
		Tree:  newBurnTree(),
		Guard: &guardLocal{Stopped: "session", AutoAt: now.Add(-10 * 24 * time.Hour), AutoCost: 0, LastCost: 200},
	}
	stoppedLegacyBytes, _ := json.Marshal(stoppedLegacySt)
	stoppedLegacyPath := filepath.Join(burnDir, "stopped-legacy.json")
	touchWithAge(t, stoppedLegacyPath, stoppedLegacyBytes, now.Add(-10*24*time.Hour))

	// Stopped session whose recorded TranscriptPath IS confirmed deleted under an available root IS pruned.
	stoppedGoneSt := burnState{
		Tree:           newBurnTree(),
		TranscriptPath: goneTranscriptB,
		Guard:          &guardLocal{Stopped: "session", AutoAt: now.Add(-10 * 24 * time.Hour), AutoCost: 0, LastCost: 200},
	}
	stoppedGoneBytes, _ := json.Marshal(stoppedGoneSt)
	stoppedGonePath := filepath.Join(burnDir, "stopped-gone.json")
	touchWithAge(t, stoppedGonePath, stoppedGoneBytes, now.Add(-10*24*time.Hour))
	stoppedGoneCIPath := filepath.Join(burnDir, "stopped-gone.ci.json")
	touchWithAge(t, stoppedGoneCIPath, []byte(`["f2"]`), now.Add(-10*24*time.Hour))

	// Stopped session whose TranscriptPath root is unmounted/missing is preserved.
	stoppedUnmountedSt := burnState{
		Tree:           newBurnTree(),
		TranscriptPath: filepath.Join(t.TempDir(), "unmounted", "projects", "-p", "stopped-unmounted.jsonl"),
		Guard:          &guardLocal{Stopped: "session", AutoAt: now.Add(-10 * 24 * time.Hour), AutoCost: 0, LastCost: 200},
	}
	stoppedUnmountedBytes, _ := json.Marshal(stoppedUnmountedSt)
	stoppedUnmountedPath := filepath.Join(burnDir, "stopped-unmounted.json")
	touchWithAge(t, stoppedUnmountedPath, stoppedUnmountedBytes, now.Add(-10*24*time.Hour))

	// 5655.1: Session with far-future one-shot cron (At=now-10d, FireAt=now+4d) survives.
	cronPrompt := "scheduled check"
	cronSt := burnState{
		Tree: newBurnTree(),
		Crons: []guardCron{{
			ID:     "c1",
			Sum:    promptSum(cronPrompt),
			At:     now.Add(-10 * 24 * time.Hour),
			FireAt: now.Add(4 * 24 * time.Hour),
		}},
	}
	cronBytes, _ := json.Marshal(cronSt)
	cronPath := filepath.Join(burnDir, "cron-live.json")
	touchWithAge(t, cronPath, cronBytes, now.Add(-10*24*time.Hour))

	// Pending deferred outcome for a resumable session in config B must survive.
	deferredStateBytes, _ := json.Marshal(burnState{Tree: newBurnTree(), TranscriptPath: deferredTranscriptB})
	deferredStatePath := filepath.Join(burnDir, "deferred-live.json")
	deferredOutcomePath := deferredStatePath + guardDeferredMark + "0001-0001-abc"
	touchWithAge(t, deferredStatePath, deferredStateBytes, now.Add(-10*24*time.Hour))
	touchWithAge(t, deferredOutcomePath, []byte(`{"at":"2026-12-12T12:00:00Z","by_auto":false,"apply":true}`), now.Add(-10*24*time.Hour))

	// Deferred outcome for a session whose recorded TranscriptPath is gone is pruned with its state.
	deferredGoneBytes, _ := json.Marshal(burnState{Tree: newBurnTree(), TranscriptPath: goneDeferredTranscriptB})
	deferredGoneStatePath := filepath.Join(burnDir, "deferred-gone.json")
	deferredGoneOutcomePath := deferredGoneStatePath + guardDeferredMark + "0001-0001-def"
	touchWithAge(t, deferredGoneStatePath, deferredGoneBytes, now.Add(-10*24*time.Hour))
	touchWithAge(t, deferredGoneOutcomePath, []byte(`{"at":"2026-12-12T12:00:00Z","by_auto":false,"apply":true}`), now.Add(-10*24*time.Hour))

	// Orphaned deferred outcome (no companion .json state) is pruned past burnStateMaxAge.
	orphanDeferredPath := filepath.Join(burnDir, "gone-deferred.json"+guardDeferredMark+"0001-0001-xyz")
	touchWithAge(t, orphanDeferredPath, []byte(`{"at":"2026-12-12T12:00:00Z","apply":true}`), now.Add(-10*24*time.Hour))

	// Active session's .ci.json (stale mtime, fresh .json state) must survive.
	activeCIState := filepath.Join(burnDir, "active-ci.json")
	activeCIPath := filepath.Join(burnDir, "active-ci.ci.json")
	touchWithAge(t, activeCIState, []byte(`{}`), now.Add(-1*time.Hour))
	touchWithAge(t, activeCIPath, []byte(`["finding-1"]`), now.Add(-10*24*time.Hour))

	// .json.tmp with a fresh lock and unrelated file in burn/ must survive.
	lockedTmp := filepath.Join(burnDir, "inflight.json.tmp")
	lockedTmpLock := filepath.Join(burnDir, "inflight.json.lock")
	touchWithAge(t, lockedTmp, []byte(`{}`), now.Add(-2*time.Hour))
	touchWithAge(t, lockedTmpLock, []byte("nonce"), now.Add(-5*time.Second))
	unrelatedFile := filepath.Join(burnDir, "notes.txt")
	touchWithAge(t, unrelatedFile, []byte("keep"), now.Add(-30*24*time.Hour))

	c.maybePruneBurnDir(now)

	mustExist(t, stoppedRecPath)
	mustExist(t, stoppedRecCIPath)
	mustExist(t, stoppedLegacyPath)
	mustNotExist(t, stoppedGonePath)
	mustNotExist(t, stoppedGoneCIPath)
	mustExist(t, stoppedUnmountedPath)
	mustExist(t, budgetPath)
	mustExist(t, cronPath)
	mustExist(t, deferredStatePath)
	mustExist(t, deferredOutcomePath)
	mustNotExist(t, deferredGoneStatePath)
	mustNotExist(t, deferredGoneOutcomePath)
	mustNotExist(t, orphanDeferredPath)
	mustExist(t, activeCIPath)
	mustExist(t, lockedTmp)
	mustExist(t, unrelatedFile)

	// Confirm the preserved cron still classifies the scheduled wake-up as
	// automation when it fires at FireAt.
	burnNow = func() time.Time { return now.Add(4 * 24 * time.Hour) }
	if _, byAuto := c.guardUserPrompt("cron-live", cronPrompt); !byAuto {
		t.Errorf("guardUserPrompt after burn prune: byAuto = false, want true for preserved cron")
	}
	burnNow = func() time.Time { return now }
	if rule := c.guardStopped("stopped-recorded"); rule != "session" {
		t.Errorf("guardStopped after burn prune = %q, want %q", rule, "session")
	}

	// Verify burnText records TranscriptPath on burnState so real sessions carry it.
	txPath := filepath.Join(projDirB, "recorded-via-hook.jsonl")
	if err := os.WriteFile(txPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = c.burnText(&hookEventInput{SessionID: "recorded-via-hook", TranscriptPath: txPath})
	var gotSt burnState
	if err := readJSON(c.burnPath("recorded-via-hook"), &gotSt); err != nil {
		t.Fatalf("read burnState written by burnText: %v", err)
	}
	if gotSt.TranscriptPath != txPath {
		t.Errorf("burnState.TranscriptPath = %q, want %q", gotSt.TranscriptPath, txPath)
	}
}

func TestBurnPruneLocksBeforeUnlinkAndNeverDropsFreshState(t *testing.T) {
	// c11365 & 5655.4: pruneBurnStateFile and stale-lock/tmp sweeps must hold
	// the per-session lock and re-check mtime under the lock so concurrent
	// withBurnState updates are never deleted.
	c := &cli{dir: t.TempDir()}
	burnDir := filepath.Join(c.dir, "burn")
	now := time.Now()

	// 1. Hold the session lock while pruning an aged state file, aged .live,
	// and aged .tmp: none may be removed while the lock is held (c12181).
	path := c.burnPath("concurrent")
	livePath := strings.TrimSuffix(path, ".json") + ".live"
	tmpPath := path + ".tmp"
	touchWithAge(t, path, []byte(`{}`), now.Add(-burnStateMaxAge-24*time.Hour))
	touchWithAge(t, livePath, []byte(`{}`), now.Add(-2*time.Hour))
	touchWithAge(t, tmpPath, []byte(`{}`), now.Add(-2*time.Hour))

	unlock, err := lockFileWithin(path+".lock", 0)
	if err != nil {
		t.Fatal(err)
	}
	pruneBurnDir(burnDir, now)
	mustExist(t, path)
	mustExist(t, livePath)
	mustExist(t, tmpPath)
	mustExist(t, path+".lock")
	unlock()

	// Once the lock is released and .live is still aged, pruneBurnDir removes it;
	// if refreshed before pruning, it is kept.
	pruneBurnDir(burnDir, now)
	if _, err := os.Stat(livePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("c12181: unlocked aged .live file was not pruned: err=%v", err)
	}
	touchWithAge(t, livePath, []byte(`{"cost":1}`), now)
	pruneBurnDir(burnDir, now)
	mustExist(t, livePath)

	// 2. Simulate a session resuming right after ReadDir saw an aged file:
	// withBurnState rewrites path with a fresh mtime; pruneBurnStateFile
	// acquires the lock, re-stats path, and preserves the fresh state.
	touchWithAge(t, path, []byte(`{}`), now.Add(-burnStateMaxAge-24*time.Hour))
	c.withBurnState("concurrent", func(st *burnState) bool {
		st.BudgetSaid = true
		return true
	})
	if pruneBurnStateFile(path, nil, now, map[string]bool{}) {
		t.Fatal("pruneBurnStateFile removed a freshly rewritten burn state")
	}
	var got burnState
	if err := readJSON(path, &got); err != nil || !got.BudgetSaid {
		t.Fatalf("fresh burn state lost after pruneBurnStateFile: err=%v st=%+v", err, got)
	}

	// 3. Concurrent stress: withBurnState racing with pruneBurnDir must never
	// lose a newly installed state or delete an active lock.
	const workers = 20
	for i := range workers {
		p := c.burnPath(fmt.Sprintf("race-%02d", i))
		touchWithAge(t, p, []byte(`{}`), now.Add(-burnStateMaxAge-24*time.Hour))
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range workers {
			c.withBurnState(fmt.Sprintf("race-%02d", i), func(st *burnState) bool {
				st.BudgetStopped = true
				return true
			})
		}
	}()
	go func() {
		defer wg.Done()
		pruneBurnDir(burnDir, time.Now())
	}()
	wg.Wait()
	for i := range workers {
		p := c.burnPath(fmt.Sprintf("race-%02d", i))
		var st burnState
		if err := readJSON(p, &st); err != nil || !st.BudgetStopped {
			t.Errorf("race-%02d lost fresh state: err=%v stopped=%v", i, err, st.BudgetStopped)
		}
	}
}

func TestBurnPruneLinearComplexityManyAgedFiles(t *testing.T) {
	// c11362: Verify pruneBurnDir handles thousands of aged .json and .live files
	// in linear time without quadratic per-file filepath.Glob calls.
	c := &cli{dir: t.TempDir()}
	burnDir := filepath.Join(c.dir, "burn")
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-burnStateMaxAge - 24*time.Hour)
	for i := range 500 {
		touchWithAge(t, filepath.Join(burnDir, fmt.Sprintf("s-%04d.json", i)), []byte(`{}`), oldTime)
		touchWithAge(t, filepath.Join(burnDir, fmt.Sprintf("s-%04d.live", i)), []byte(`{}`), now.Add(-2*time.Hour))
	}
	start := time.Now()
	pruneBurnDir(burnDir, now)
	elapsed := time.Since(start)
	ents, err := os.ReadDir(burnDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 0 {
		t.Fatalf("expected all 1000 aged files pruned, %d remain", len(ents))
	}
	if elapsed > 10*time.Second {
		t.Fatalf("pruneBurnDir took %v for 1000 files (expected linear time)", elapsed)
	}
}

func TestBurnPruneBoundariesCapAndClockSkew(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	liveBody, _ := json.Marshal(guardLive{Cost: 1.0, Auto: true, Model: "claude-sonnet-5-5", At: now})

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
		c.maybePruneBurnDir(now)
		mustExist(t, atActive)
		mustExist(t, pastActive)
		mustExist(t, atMaxLive)
		mustNotExist(t, pastMaxLive)
		mustExist(t, atMaxState)
		mustNotExist(t, pastMaxState)
		mustExist(t, atLockState)
		mustNotExist(t, pastLockState)
	})

	t.Run("session_cap_and_prune", func(t *testing.T) {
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
		c.maybePruneBurnDir(now)
		mustNotExist(t, staleAfterCap)
	})

	t.Run("rate_limit_and_clock_skew", func(t *testing.T) {
		c := &cli{dir: t.TempDir()}
		burnDir := filepath.Join(c.dir, "burn")
		old1 := filepath.Join(burnDir, "old1.json")
		touchWithAge(t, old1, []byte(`{}`), now.Add(-burnStateMaxAge-time.Hour))

		c.maybePruneBurnDir(now)
		mustNotExist(t, old1)

		old2 := filepath.Join(burnDir, "old2.json")
		touchWithAge(t, old2, []byte(`{}`), now.Add(-burnStateMaxAge-time.Hour))
		c.maybePruneBurnDir(now.Add(15 * time.Minute))
		mustExist(t, old2)

		// Future stamp mtime (clock jumped backward) counts as due and resets the stamp.
		stamp := filepath.Join(c.dir, burnPruneStamp)
		future := now.Add(2 * time.Hour)
		if err := os.Chtimes(stamp, future, future); err != nil {
			t.Fatal(err)
		}
		c.maybePruneBurnDir(now.Add(20 * time.Minute))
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
	agyBrain := filepath.Join(t.TempDir(), "brain")
	agyDir := filepath.Join(agyBrain, "conv-1", ".system_generated", "logs")
	agySibling := filepath.Join(agyDir, "transcript.jsonl")
	agyTrackedFull := filepath.Join(agyDir, "transcript_full.jsonl")
	if err := os.MkdirAll(agyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agySibling, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Dead entries under AVAILABLE roots (projects/ and brain/ exist on disk).
	deadClaude := filepath.Join(projDir, "deleted.jsonl")
	deadAgy := filepath.Join(agyBrain, "conv-gone", ".system_generated", "logs", "transcript.jsonl")

	// Also place stale burn/ and .tmp-* files to verify usageSync triggers both sweeps.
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
	if afterFirst.PrunedAt != t0.Unix() {
		t.Errorf("PrunedAt = %d, want %d", afterFirst.PrunedAt, t0.Unix())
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

	// Normal sync against empty projDir has len(pending) == 0, isolating the
	// stateDirty persistence path.
	res1, err := usageSync(c, usageSyncOptions{Hook: true, NoArchive: true, Dir: claudeRoot})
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
	res2, err := usageSync(c, usageSyncOptions{Hook: true, NoArchive: true, Dir: claudeRoot, Since: time.Nanosecond})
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

func TestUsageSyncPreservesProjectCwdsForInventoryAfterPruning(t *testing.T) {
	// c11364: Pruning a project's last transcript from st.Files must preserve
	// its project directory in st.Cwds so collectInventory still reports its
	// configured skills/agents/commands/MCP servers.
	e := newEnv(t)
	e.login()

	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	curNow := t0
	oldUsageNow := usageNow
	usageNow = func() time.Time { return curNow }
	defer func() { usageNow = oldUsageNow }()

	claudeRoot := filepath.Join(t.TempDir(), "claude")
	projTxDir := filepath.Join(claudeRoot, "projects", "-work-stale-proj")
	if err := os.MkdirAll(projTxDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Project directory still exists on disk with a configured skill, even though
	// all its transcripts have been deleted.
	projRoot := filepath.Join(t.TempDir(), "stale-proj")
	skillFile := filepath.Join(projRoot, ".claude", "skills", "legacy-skill", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skillFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skillFile, []byte("---\nname: legacy-skill\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Subdirectory inside projRoot to also test projectRoots resolution.
	subCwd := filepath.Join(projRoot, "pkg", "sub")

	deadTx := filepath.Join(projTxDir, "old-session.jsonl")
	seed := usageState{
		Files: map[string]*usageFileState{
			deadTx: {Off: 100, Size: 100, FP: "fp-1", Cwd: subCwd},
		},
		Missing: map[string]int64{
			deadTx: t0.Add(-usageMissingGrace - time.Hour).Unix(),
		},
	}
	if err := writeJSON(filepath.Join(e.dir, usageStateFile), seed); err != nil {
		t.Fatal(err)
	}

	c, _ := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
	res, err := usageSync(c, usageSyncOptions{NoArchive: true, Inventory: true, Dir: claudeRoot})
	if err != nil {
		t.Fatal(err)
	}
	if res.Pruned != 1 {
		t.Fatalf("res.Pruned = %d, want 1", res.Pruned)
	}
	if res.Inventory["skill"] < 1 {
		t.Fatalf("expected project skill to remain in inventory after transcript prune, got %+v", res.Inventory)
	}
	after := loadUsageState(e.dir)
	if len(after.Files) != 0 {
		t.Errorf("expected st.Files empty after prune, got %+v", after.Files)
	}
	if len(after.Cwds) != 1 || after.Cwds[0] != projRoot {
		t.Errorf("st.Cwds = %v, want [%s]", after.Cwds, projRoot)
	}

	// Once projRoot itself is removed (while its parent still exists), st.Cwds drops it.
	if err := os.RemoveAll(projRoot); err != nil {
		t.Fatal(err)
	}
	curNow = t0.Add(usagePruneEvery + time.Second)
	res2, err := usageSync(c, usageSyncOptions{NoArchive: true, Inventory: true, Dir: claudeRoot})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Inventory["skill"] != 0 {
		t.Errorf("expected removed project's skill gone from inventory, got %+v", res2.Inventory)
	}
	after2 := loadUsageState(e.dir)
	if len(after2.Cwds) != 0 {
		t.Errorf("expected st.Cwds empty after project removal, got %v", after2.Cwds)
	}
}

func TestUsageSyncSkipsPruneOnOnlyFilesRateLimitsAndHonorsContext(t *testing.T) {
	// 5655.2: OnlyFiles (wp ship 3s flush), rate-limited repeat hooks within
	// usagePruneEvery, and canceled contexts must not rescan st.Files.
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
	deadPath := filepath.Join(projDir, "dead.jsonl")
	staleBurn := filepath.Join(e.dir, "burn", "stale-ship.json")
	touchWithAge(t, staleBurn, []byte(`{}`), t0.Add(-burnStateMaxAge-24*time.Hour))

	seed := usageState{
		Files: map[string]*usageFileState{
			deadPath: {Off: 100, Size: 100, FP: "fp-dead"},
		},
		Missing: map[string]int64{
			deadPath: t0.Add(-usageMissingGrace - time.Hour).Unix(),
		},
	}
	if err := writeJSON(filepath.Join(e.dir, usageStateFile), seed); err != nil {
		t.Fatal(err)
	}

	c, _ := newCLI(&bytes.Buffer{}, &bytes.Buffer{})

	// 1. OnlyFiles: true (wp ship flush) must skip both usage-state pruning and burn/ sweep.
	resShip, err := usageSync(c, usageSyncOptions{OnlyFiles: true, NoArchive: true, Dir: claudeRoot})
	if err != nil {
		t.Fatal(err)
	}
	if resShip.Pruned != 0 {
		t.Errorf("OnlyFiles sync pruned %d, want 0", resShip.Pruned)
	}
	if st := loadUsageState(e.dir); st.Files[deadPath] == nil {
		t.Error("OnlyFiles sync pruned usage-state entry")
	}
	mustExist(t, staleBurn)

	// 2. Canceled context aborts pruneUsageStateCtx immediately without advancing PrunedAt.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	stCopy := seed
	pruned, dirty := maybePruneUsageState(canceledCtx, &stCopy, nil, t0)
	if pruned != 0 || dirty || stCopy.PrunedAt != 0 {
		t.Errorf("canceled context prune = (pruned=%d, dirty=%v, prunedAt=%d), want (0, false, 0)", pruned, dirty, stCopy.PrunedAt)
	}

	// 3. Rate limit: after a scan at t0 sets PrunedAt, a second hook within usagePruneEvery
	// does not rescan st.Files even if a new dead entry appears.
	dead2 := filepath.Join(projDir, "dead2.jsonl")
	stRate := usageState{
		Files:    map[string]*usageFileState{dead2: {Off: 50}},
		PrunedAt: t0.Unix(),
	}
	p2, d2 := maybePruneUsageState(context.Background(), &stRate, nil, t0.Add(15*time.Minute))
	if p2 != 0 || d2 || len(stRate.Missing) != 0 {
		t.Errorf("within usagePruneEvery: got (pruned=%d, dirty=%v, missing=%v), want no-op", p2, d2, stRate.Missing)
	}
	// Past usagePruneEvery: scan runs and marks dead2 missing.
	_, d3 := maybePruneUsageState(context.Background(), &stRate, nil, t0.Add(usagePruneEvery+time.Second))
	if !d3 || stRate.Missing[dead2] == 0 {
		t.Errorf("past usagePruneEvery: expected dead2 marked missing, got dirty=%v missing=%v", d3, stRate.Missing)
	}
}

func TestUsageSyncUnavailableRootPreservesTrackedState(t *testing.T) {
	// 5655.3: If a transcript root (e.g. <CLAUDE_CONFIG_DIR>/projects) is
	// unavailable/unmounted while another harness source (Antigravity) lets
	// usageSync proceed, Claude entries must NOT be marked missing or pruned.
	e := newEnv(t)
	e.login()

	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	curNow := t0
	oldUsageNow := usageNow
	usageNow = func() time.Time { return curNow }
	defer func() { usageNow = oldUsageNow }()

	// Point harnessHomeFn to a temp home with a real Antigravity transcript so
	// usageSync proceeds even when claudeRoot/projects is missing/unmounted.
	fakeHome := t.TempDir()
	oldHome := harnessHomeFn
	harnessHomeFn = func() (string, error) { return fakeHome, nil }
	defer func() { harnessHomeFn = oldHome }()

	agyLog := filepath.Join(fakeHome, ".gemini", "antigravity", "brain", "conv-1", ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(agyLog), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agyLog, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Unmounted Claude root: CLAUDE_CONFIG_DIR/projects does NOT exist on disk.
	unmountedClaudeRoot := filepath.Join(t.TempDir(), "unmounted-claude")
	t.Setenv("CLAUDE_CONFIG_DIR", unmountedClaudeRoot)
	claudeTracked := filepath.Join(unmountedClaudeRoot, "projects", "-work-repo", "sess-1.jsonl")
	claudeFresh := filepath.Join(unmountedClaudeRoot, "projects", "-work-repo", "sess-2.jsonl")

	// Seed with both an already-expired Missing timestamp and an unmarked entry
	// to verify an unavailable root neither marks new entries NOR expires old timers.
	seed := usageState{
		Files: map[string]*usageFileState{
			claudeTracked: {Off: 999, Size: 999, FP: "fp-keep", Cwd: "/work/repo"},
			claudeFresh:   {Off: 444, Size: 444, FP: "fp-fresh", Cwd: "/work/repo"},
		},
		Missing: map[string]int64{
			claudeTracked: t0.Add(-usageMissingGrace - time.Hour).Unix(),
		},
	}
	if err := writeJSON(filepath.Join(e.dir, usageStateFile), seed); err != nil {
		t.Fatal(err)
	}

	c, _ := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
	res, err := usageSync(c, usageSyncOptions{NoArchive: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Pruned != 0 {
		t.Fatalf("unavailable root caused res.Pruned = %d, want 0", res.Pruned)
	}
	after := loadUsageState(e.dir)
	if after.Files[claudeTracked] == nil || after.Files[claudeTracked].Off != 999 {
		t.Fatalf("Claude entry under unavailable root was wiped: %+v", after.Files[claudeTracked])
	}
	if after.Files[claudeFresh] == nil || after.Missing[claudeFresh] != 0 {
		t.Fatalf("Claude entry under unavailable root was marked missing or wiped: file=%+v missing=%d", after.Files[claudeFresh], after.Missing[claudeFresh])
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

	// Antigravity .gz siblings in both directions + dead transcript_full.jsonl under an existing brain root.
	agyBrain := filepath.Join(tmp, "brain")
	agyDir1 := filepath.Join(agyBrain, "agy-1", ".system_generated", "logs")
	agyCompactMissing := filepath.Join(agyDir1, "transcript.jsonl")
	writeGzipTestFile(t, filepath.Join(agyDir1, "transcript_full.jsonl.gz"), []byte("{}\n"))

	agyDir2 := filepath.Join(agyBrain, "agy-2", ".system_generated", "logs")
	agyFullMissing := filepath.Join(agyDir2, "transcript_full.jsonl")
	writeGzipTestFile(t, filepath.Join(agyDir2, "transcript.jsonl.gz"), []byte("{}\n"))

	agyDeadFull := filepath.Join(agyBrain, "agy-dead", ".system_generated", "logs", "transcript_full.jsonl")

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

func TestTranscriptRootDirRecognizesGeminiTmpRoot(t *testing.T) {
	base := t.TempDir()
	wantRoot := filepath.Join(base, ".gemini", "tmp")
	for _, tc := range []struct {
		name string
		path string
	}{
		{
			name: "standard project chat",
			path: filepath.Join(wantRoot, "myproj", "chats", "session-1.jsonl"),
		},
		{
			name: "project named projects",
			path: filepath.Join(wantRoot, "projects", "chats", "session-2.jsonl"),
		},
		{
			name: "project named sessions",
			path: filepath.Join(wantRoot, "sessions", "chats", "session-3.jsonl"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := transcriptRootDir(tc.path); got != wantRoot {
				t.Errorf("transcriptRootDir(%q) = %q, want %q", tc.path, got, wantRoot)
			}
		})
	}

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	oldMissing := now.Add(-usageMissingGrace - time.Hour).Unix()
	deadGem := filepath.Join(wantRoot, "myproj", "chats", "session-gone.jsonl")

	// When ~/.gemini/tmp does not exist (unmounted/unavailable root), pruning skips dead entries.
	st := usageState{
		Files:   map[string]*usageFileState{deadGem: {Off: 123}},
		Missing: map[string]int64{deadGem: oldMissing},
	}
	if pruned, dirty := pruneUsageState(&st, nil, now); pruned != 0 || dirty {
		t.Fatalf("pruneUsageState with absent Gemini root = (%d, %v), want (0, false)", pruned, dirty)
	}
	if st.Files[deadGem] == nil {
		t.Fatal("dead Gemini entry was pruned while root was absent")
	}

	// Once ~/.gemini/tmp exists, the confirmed-gone entry past grace is pruned.
	if err := os.MkdirAll(wantRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if pruned, dirty := pruneUsageState(&st, nil, now); pruned != 1 || !dirty {
		t.Fatalf("pruneUsageState with available Gemini root = (%d, %v), want (1, true)", pruned, dirty)
	}
	if st.Files[deadGem] != nil {
		t.Fatal("dead Gemini entry was not pruned once root was available")
	}
}

func TestTranscriptlessBurnTextInteractsSafelyWithPruneBurnDir(t *testing.T) {
	c := &cli{dir: t.TempDir()}
	start := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	origNow := burnNow
	burnNow = func() time.Time { return start }
	t.Cleanup(func() { burnNow = origNow })

	// 1. Non-durable transcriptless session (no active hold/stop): burnText writes
	// burn state (with TranscriptPath == "") and a .live file.
	c.writePause(pauseCopy{
		Guard: &guardCopy{
			Policy:  &guardDefaults,
			Checked: start,
		},
	})
	t.Setenv("WAYPOINT_UNATTENDED", "1")
	text, stop := c.burnText(&hookEventInput{SessionID: "s-transcriptless-nondurable", ToolName: "Bash"})
	if text != "" || stop != "" {
		t.Fatalf("unexpected stop/text for non-durable transcriptless session: text=%q stop=%q", text, stop)
	}
	nonDurableState := c.burnPath("s-transcriptless-nondurable")
	nonDurableLive := strings.TrimSuffix(nonDurableState, ".json") + ".live"
	mustExist(t, nonDurableState)
	mustExist(t, nonDurableLive)

	// 2. Durable stopped transcriptless session (active quota hold): first call
	// warns, and a tool call 11m later enforces the hold stop and persists
	// Guard.Stopped with TranscriptPath == "".
	c.writePause(pauseCopy{
		Guard: &guardCopy{
			Policy:  &guardDefaults,
			Hold:    &guardHoldCopy{Rule: "hold", Reason: "weekly budget cap", Since: start.Add(-time.Minute), Until: start.Add(time.Hour)},
			Checked: start,
		},
	})
	warnText, stop := c.burnText(&hookEventInput{SessionID: "s-transcriptless-stopped", ToolName: "Bash"})
	if !strings.Contains(warnText, "Quota guard: automation is held back") || stop != "" {
		t.Fatalf("first transcriptless burnText under active hold = (text=%q, stop=%q), want warning only", warnText, stop)
	}
	burnNow = func() time.Time { return start.Add(11 * time.Minute) }
	_, stop = c.burnText(&hookEventInput{SessionID: "s-transcriptless-stopped", ToolName: "Bash"})
	if stop == "" {
		t.Fatal("expected transcriptless burnText under active hold to stop session after 10m grace")
	}
	stoppedState := c.burnPath("s-transcriptless-stopped")
	stoppedLive := strings.TrimSuffix(stoppedState, ".json") + ".live"
	mustExist(t, stoppedState)
	mustExist(t, stoppedLive)

	var st burnState
	if err := readJSON(stoppedState, &st); err != nil {
		t.Fatalf("read stopped burn state: %v", err)
	}
	if st.TranscriptPath != "" {
		t.Fatalf("transcriptless session unexpectedly set TranscriptPath=%q", st.TranscriptPath)
	}
	if st.Guard == nil || st.Guard.Stopped == "" {
		t.Fatalf("expected durable Guard.Stopped on transcriptless session, got %+v", st.Guard)
	}

	// Age all files past burnStateMaxAge (8d) and guardLiveMaxAge (1h).
	oldTime := start.Add(-burnStateMaxAge - 24*time.Hour)
	for _, p := range []string{nonDurableState, nonDurableLive, stoppedState, stoppedLive} {
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	pruneBurnDir(filepath.Join(c.dir, "burn"), start)

	// Non-durable aged state and both stale .live files are pruned; durable stopped
	// transcriptless state is conservatively preserved.
	mustNotExist(t, nonDurableState)
	mustNotExist(t, nonDurableLive)
	mustNotExist(t, stoppedLive)
	mustExist(t, stoppedState)
}
