package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fcfsWaiter makes a live waiter of name that is not this process: a locked
// waiter file for pid, that came at (unix ns), for the slots in order. The
// returned func ends the wait.
func fcfsWaiter(t *testing.T, dir, name string, pid int, at int64, order []int) (gone func()) {
	t.Helper()
	p := filepath.Join(dir, fmt.Sprintf("%s.%d.queue", name, pid))
	b, err := json.Marshal(queueRec{Since: at / 1e9, SinceNS: at, Order: order, Locked: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(p, os.O_RDWR, 0o600) // #nosec G304 -- the test's own directory
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := slotTryLock(f); !ok || err != nil {
		t.Fatalf("lock %s: %v %v", p, ok, err)
	}
	var once bool
	gone = func() {
		if !once {
			once = true
			_ = os.Remove(p)
			_ = f.Close()
		}
	}
	t.Cleanup(gone)
	return gone
}

type fcfsGet struct {
	h   *slotHold
	err error
}

// fcfsAcquire asks for a slot in the background. The test's end stops a run
// still queued and waits for it: ending the earlier waiters would otherwise
// give it a slot, written into the directory while that is removed.
func fcfsAcquire(t *testing.T, ctx context.Context, name string, order []int) chan fcfsGet {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	ch := make(chan fcfsGet, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h, err := acquireSlotIn(ctx, name, order, nil)
		ch <- fcfsGet{h, err}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		select {
		case r := <-ch: // got a slot nothing waited for
			if r.h != nil {
				r.h.release()
			}
		default:
		}
	})
	return ch
}

func fcfsNotYet(t *testing.T, ch chan fcfsGet, what string) {
	t.Helper()
	select {
	case r := <-ch:
		if r.h != nil {
			r.h.release()
		}
		t.Fatalf("%s got a slot an earlier waiter may take", what)
	case <-time.After(400 * time.Millisecond):
	}
}

func fcfsGot(t *testing.T, ch chan fcfsGet, within time.Duration) *slotHold {
	t.Helper()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatal(r.err)
		}
		return r.h
	case <-time.After(within):
		t.Fatal("no slot")
	}
	return nil
}

func fcfsLock(t *testing.T, dir, name string, i int) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("%s.%d.lock", name, i)), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := slotTryLock(f); !ok {
		t.Fatalf("slot %d is held", i)
	}
	t.Cleanup(func() { _ = f.Close() })
}

func fcfsDir(t *testing.T) string {
	t.Helper()
	slotEnv(t)
	t.Setenv(slotHeldEnv, "")
	dir, _ := slotDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A free slot is not taken by a run that came later than a waiter that may
// take it, not even on its first try (the lottery WP-1876 ends).
func TestSlotFCFSLaterArrivalLeavesAFreeSlotToAnEarlierWaiter(t *testing.T) {
	dir := fcfsDir(t)
	gone := fcfsWaiter(t, dir, "tests", 4194001, time.Now().Add(-time.Second).UnixNano(), []int{0, 1})
	ch := fcfsAcquire(t, context.Background(), "tests", []int{1, 0})
	fcfsNotYet(t, ch, "a later arrival")
	if h := sqHeld(t, "tests", 2); len(h) != 0 {
		t.Errorf("slots %v taken while the earlier waiter had not", h)
	}
	gone()
	fcfsGot(t, ch, 5*time.Second).release()
}

// A long waiter at the head may only use the lower slots, so it doesn't hold
// short ones off the upper slots; a later long waiter is held off the lower.
func TestSlotFCFSLongWaiterAtTheHeadLeavesTheUpperSlotsToShortRuns(t *testing.T) {
	dir := fcfsDir(t)
	fcfsWaiter(t, dir, "tests", 4194001, time.Now().Add(-time.Second).UnixNano(), slotOrder(slotClassLong, 4))
	short := fcfsAcquire(t, context.Background(), "tests", slotOrder(slotClassShort, 4))
	h := fcfsGot(t, short, 3*time.Second)
	if h.idx != 3 {
		t.Errorf("short run took slot %d, want 3", h.idx)
	}
	h.release()
	long := fcfsAcquire(t, context.Background(), "tests", slotOrder(slotClassLong, 4))
	fcfsNotYet(t, long, "a later long run")
}

// With the lower slots held, the short run behind a long waiter takes an upper one at once.
func TestSlotFCFSShortRunsPassALongWaiterWhenTheLowerSlotsAreHeld(t *testing.T) {
	dir := fcfsDir(t)
	fcfsLock(t, dir, "tests", 0)
	fcfsLock(t, dir, "tests", 1)
	fcfsWaiter(t, dir, "tests", 4194001, time.Now().Add(-time.Second).UnixNano(), slotOrder(slotClassLong, 4))
	start := time.Now()
	h := fcfsGot(t, fcfsAcquire(t, context.Background(), "tests", slotOrder(slotClassShort, 4)), 3*time.Second)
	if h.idx != 3 || time.Since(start) > 2*time.Second {
		t.Errorf("slot %d after %v", h.idx, time.Since(start))
	}
	h.release()
}

func TestSlotFCFSEarlierArrivalIsNotHeldByALaterWaiter(t *testing.T) {
	dir := fcfsDir(t)
	fcfsWaiter(t, dir, "tests", 4194001, time.Now().Add(time.Minute).UnixNano(), []int{0, 1})
	fcfsGot(t, fcfsAcquire(t, context.Background(), "tests", []int{1, 0}), 3*time.Second).release()
}

// A run that was held behind its worktree's long run came before that wait:
// it queues from then, not from when it began to try the slots.
func TestSlotFCFSArrivalComesFromTheContext(t *testing.T) {
	dir := fcfsDir(t)
	fcfsWaiter(t, dir, "tests", 4194001, time.Now().Add(-time.Second).UnixNano(), []int{0})
	ctx := context.WithValue(context.Background(), slotArrivalKeyT{}, time.Now().Add(-time.Minute))
	fcfsGot(t, fcfsAcquire(t, ctx, "tests", []int{0}), 3*time.Second).release()
}

func TestSlotFCFSDeadWaiterBlocksNobody(t *testing.T) {
	dir := fcfsDir(t)
	stale := filepath.Join(dir, "tests.4194002.queue")
	at := time.Now().Add(-time.Hour).UnixNano()
	b, _ := json.Marshal(queueRec{Since: at / 1e9, SinceNS: at, Order: []int{0, 1}, Locked: true})
	if err := os.WriteFile(stale, b, 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	fcfsGot(t, fcfsAcquire(t, context.Background(), "tests", []int{0, 1}), 3*time.Second).release()
	if time.Since(start) > 2*time.Second {
		t.Errorf("waited %v behind a dead waiter", time.Since(start))
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("the dead waiter's file is still there: %v", err)
	}
}

func TestSlotBlockedSlots(t *testing.T) {
	dir := fcfsDir(t)
	now := time.Now().UnixNano()
	s := int64(time.Second)
	fcfsWaiter(t, dir, "tests", 4194001, now-4*s, slotOrder(slotClassLong, 4))  // a, long: 0 1
	fcfsWaiter(t, dir, "tests", 4194002, now-3*s, slotOrder(slotClassShort, 4)) // b, short: all
	fcfsWaiter(t, dir, "tests", 4194003, now-2*s, slotOrder(slotClassLong, 4))  // c, long
	fcfsWaiter(t, dir, "other", 4194004, now-5*s, []int{0, 1, 2, 3})            // another name
	blocked := func(arrival int64) (out []int) {
		b := slotBlockedSlots(dir, "tests", arrival)
		for i := 0; i < 4; i++ {
			if b(i) {
				out = append(out, i)
			}
		}
		return out
	}
	for _, c := range []struct {
		name    string
		arrival int64
		want    []int
	}{
		{"before everyone", now - 10*s, nil},
		{"after the long head only", now - 3500*int64(time.Millisecond), []int{0, 1}},
		{"after the short one", now - 2500*int64(time.Millisecond), []int{0, 1, 2, 3}},
		{"after all", now, []int{0, 1, 2, 3}},
	} {
		if got := blocked(c.arrival); fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("%s: blocked %v, want %v", c.name, got, c.want)
		}
	}
}

func TestSlotBlockedSlotsTieBreaksOnPid(t *testing.T) {
	dir := fcfsDir(t)
	at := time.Now().UnixNano()
	fcfsWaiter(t, dir, "tests", os.Getpid()-1, at, []int{0})
	fcfsWaiter(t, dir, "tests", os.Getpid()+1, at, []int{1})
	b := slotBlockedSlots(dir, "tests", at)
	if !b(0) || b(1) {
		t.Errorf("a lower pid at the same time is first, a higher one is not: blocked 0=%v 1=%v", b(0), b(1))
	}
}

// A waiter file from a wp that didn't record its slots blocks none: that wp
// doesn't honour the order either, and a stall behind a long run is worse.
func TestSlotBlockedSlotsLegacyWaiterBlocksNothing(t *testing.T) {
	dir := fcfsDir(t)
	writeWaiter(t, dir, 4194001, time.Now().Add(-time.Second).UnixNano())
	b := slotBlockedSlots(dir, "tests", time.Now().UnixNano())
	if b(0) || b(7) {
		t.Error("a waiter with no slots recorded blocks nothing")
	}
}

// A live waiter whose file was not refreshed within slotWaiterStale blocks
// nothing; a fresh one still does. Times are set on the files, no sleeps.
func TestSlotBlockedSlotsStaleLiveWaiterBlocksNothing(t *testing.T) {
	dir := fcfsDir(t)
	now := time.Now()
	at := now.Add(-time.Minute).UnixNano()
	fcfsWaiter(t, dir, "tests", 4194001, at, []int{0})
	fcfsWaiter(t, dir, "tests", 4194002, at, []int{1})
	touch := func(pid int, mt time.Time) {
		p := filepath.Join(dir, fmt.Sprintf("tests.%d.queue", pid))
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	touch(4194001, now.Add(-slotWaiterStale-time.Second)) // stopped
	touch(4194002, now.Add(-slotWaiterStale/2))           // polling
	b := slotBlockedSlotsAt(dir, "tests", now.UnixNano(), now)
	if b(0) {
		t.Error("a live waiter that stopped polling still blocks")
	}
	if !b(1) {
		t.Error("a waiter that polled recently no longer blocks")
	}
}

// The waiter's own poll refreshes its file.
func TestSlotTouchWaiterRefreshesTheFile(t *testing.T) {
	dir := fcfsDir(t)
	remove := slotAddWaiterFor(dir, "tests", time.Now(), []int{0})
	defer remove()
	p := slotWaiterPath(dir, "tests")
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	slotTouchWaiter(dir, "tests")
	st, err := os.Stat(p)
	if err != nil || time.Since(st.ModTime()) > time.Minute {
		t.Errorf("mtime %v err %v, want refreshed", st.ModTime(), err)
	}
}

// A run held behind its own worktree's long run is not a waiter for any
// slot, so it blocks nobody; once its turn comes it queues from its start.
func TestSlotFCFSRunBehindItsOwnLongRunIsNoWaiter(t *testing.T) {
	slotEnv(t)
	t.Setenv(slotHeldEnv, "")
	sqRepo(t)
	sqArgs(t)
	sqSeed(t, "tests", sqCmd, 1800, 3)
	c1, _, _ := sqCLI()
	_, rel1, err := c1.takeSlot(context.Background(), "tests", 4)
	if err != nil {
		t.Fatal(err)
	}
	c2, _, _ := sqCLI()
	ch := sqGo(c2, "tests", 4)
	sqNotYet(t, ch, "second run of the same worktree")
	dir, _ := slotDir()
	// While waiting behind its own worktree's long run, its .queue entry has
	// behind_own=true and no order, so it blocks no slot for anyone else.
	b, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("tests.%d.queue", os.Getpid())))
	if err != nil {
		t.Fatalf("queue file missing: %v", err)
	}
	var q queueRec
	if err := json.Unmarshal(b, &q); err != nil || !q.BehindOwn || len(q.Order) != 0 {
		t.Errorf("behind-own waiter = %+v (%v), want BehindOwn=true and empty Order", q, err)
	}
	// Also verify another PID's behind_own waiter blocks no slots.
	other := filepath.Join(dir, "tests.4194009.queue")
	ob, _ := json.Marshal(queueRec{Since: time.Now().Add(-time.Minute).Unix(), SinceNS: time.Now().Add(-time.Minute).UnixNano(), BehindOwn: true, Order: []int{0, 1}, Locked: true})
	_ = os.WriteFile(other, ob, 0o600)
	f, _ := os.OpenFile(other, os.O_RDWR, 0o600)
	_, _ = slotTryLock(f)
	t.Cleanup(func() { _ = os.Remove(other); _ = f.Close() })
	blocked := slotBlockedSlots(dir, "tests", time.Now().UnixNano())
	if blocked(0) || blocked(1) {
		t.Errorf("a behind_own waiter blocked a slot")
	}
	rel1()
	sqGot(t, ch)()
}

func fcfsWaiterRepo(t *testing.T, dir, name string, pid int, at int64, order []int, repo string) (gone func()) {
	t.Helper()
	p := filepath.Join(dir, fmt.Sprintf("%s.%d.queue", name, pid))
	b, err := json.Marshal(queueRec{Since: at / 1e9, SinceNS: at, Order: order, Repo: repo, Locked: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(p, os.O_RDWR, 0o600) // #nosec G304 -- the test's own directory
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := slotTryLock(f); !ok || err != nil {
		t.Fatalf("lock %s: %v %v", p, ok, err)
	}
	var once bool
	gone = func() {
		if !once {
			once = true
			_ = os.Remove(p)
			_ = f.Close()
		}
	}
	t.Cleanup(gone)
	return gone
}

func fcfsLockRepo(t *testing.T, dir, name string, i int, repo string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("%s.%d.lock", name, i)), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := slotTryLock(f); !ok {
		t.Fatalf("slot %d is held", i)
	}
	h := &slotHold{f: f, idx: i, since: time.Now().Unix(), repo: repo}
	h.write("env")
	t.Cleanup(func() { _ = f.Close() })
}

// WP-2414: a repo holding no running slot passes an earlier waiter from a repo
// that already holds a slot; once both repos hold slots, earlier arrival wins.
// Also verifies strict total ordering with legacy empty-repo waiters.
func TestSlotRepoFairnessUnrepresentedRepoPassesActiveRepo(t *testing.T) {
	dir := fcfsDir(t)
	now := time.Now()
	const repoA = "/repos/alpha/.git"
	const repoB = "/repos/beta/.git"
	const repoC = "/repos/gamma/.git"

	// Repo A holds slot 0 and has an earlier waiter queued for slots [2, 1, 0].
	fcfsLockRepo(t, dir, "tests", 0, repoA)
	goneA := fcfsWaiterRepo(t, dir, "tests", 4194011, now.Add(-5*time.Second).UnixNano(), []int{2, 1, 0}, repoA)

	// A later arrival from repo B (holding 0 slots) takes a free slot ahead of repo A's waiter.
	ctxB1 := context.WithValue(context.Background(), slotWaiterKeyT{}, &slotWaiterState{
		q: queueRec{Since: now.Unix(), SinceNS: now.UnixNano(), Repo: repoB},
	})
	holdB1 := fcfsGot(t, fcfsAcquire(t, ctxB1, "tests", []int{2, 1, 0}), 3*time.Second)
	defer holdB1.release()
	if holdB1.idx != 2 {
		t.Errorf("repo B first run took slot %d, want 2", holdB1.idx)
	}

	// Verify both repo A and repo B are recorded in the lock files read by slotHolders.
	seenRepos := map[string]bool{}
	for _, h := range slotHolders(dir, "tests") {
		seenRepos[h.Repo] = true
	}
	if !seenRepos[repoA] || !seenRepos[repoB] {
		t.Errorf("slotHolders repos = %v, want %q and %q", seenRepos, repoA, repoB)
	}

	// Now repo B also holds a slot: a second later arrival from repo B yields
	// to repo A's earlier waiter for the remaining free slot (slot 1).
	tB2 := now.Add(time.Second)
	ctxB2 := context.WithValue(context.Background(), slotWaiterKeyT{}, &slotWaiterState{
		q: queueRec{Since: tB2.Unix(), SinceNS: tB2.UnixNano(), Repo: repoB},
	})
	chB2 := fcfsAcquire(t, ctxB2, "tests", []int{2, 1, 0})
	fcfsNotYet(t, chB2, "second waiter from active repo B behind earlier active repo A")

	// Strict total order & transitivity with legacy empty-repo waiter:
	// - Active repo A holds slot 0, active repo B holds slot 2.
	// - Legacy empty-repo waiter (pid 4194012) arrived LATER than repo A's waiter (pid 4194011).
	// - Inactive repo C arrived even later.
	tLegacy := now.Add(-2 * time.Second).UnixNano()
	goneLegacy := fcfsWaiterRepo(t, dir, "tests", 4194012, tLegacy, []int{1}, "")

	// Legacy empty-repo (tier false) is NOT blocked by earlier active repo A (tier true).
	if b := slotBlockedSlotsFor(dir, "tests", "", now.Add(-3*time.Second).UnixNano(), now); b(1) {
		t.Errorf("legacy empty-repo waiter was blocked by earlier active repo A")
	}
	// Active repo A (tier true, even at now-10s) IS blocked by later legacy empty-repo waiter (tier false).
	if b := slotBlockedSlotsFor(dir, "tests", repoA, now.Add(-10*time.Second).UnixNano(), now); !b(1) {
		t.Errorf("active repo A was not blocked by legacy empty-repo waiter")
	}
	// Inactive repo C (tier false, arrived after legacy) IS blocked by legacy empty-repo waiter (tier false, earlier).
	if b := slotBlockedSlotsFor(dir, "tests", repoC, now.UnixNano(), now); !b(1) {
		t.Errorf("later inactive repo C was not blocked by earlier legacy empty-repo waiter")
	}
	// Inactive repo C (tier false, arrived before legacy) is NOT blocked by either repo A (tier true) or later legacy (tier false).
	if b := slotBlockedSlotsFor(dir, "tests", repoC, now.Add(-3*time.Second).UnixNano(), now); b(1) {
		t.Errorf("earlier inactive repo C was blocked by active repo A or later legacy waiter")
	}
	goneLegacy()

	// Once repo A's earlier waiter leaves, repo B's second waiter acquires slot 1.
	goneA()
	holdB2 := fcfsGot(t, chB2, 3*time.Second)
	holdB2.release()
}

// WP-2414 (audit 4592.6): per-repo fairness uses bounded aging so an active
// repo's waiter yields to a slot-less repo while younger than slotRepoFairMaxAge,
// but once it has waited >= slotRepoFairMaxAge it rejoins tier 0 at its original
// arrival time and cannot be starved indefinitely.
func TestSlotRepoFairnessBoundedAging(t *testing.T) {
	dir := fcfsDir(t)
	now := time.Now()
	const repoA = "/repos/alpha/.git"
	const repoB = "/repos/beta/.git"

	fcfsLockRepo(t, dir, "tests", 0, repoA)

	// Young active-repo waiter (< slotRepoFairMaxAge) still yields to a newer slot-less repo B.
	youngAt := now.Add(-30 * time.Second).UnixNano()
	goneYoung := fcfsWaiterRepo(t, dir, "tests", 4194021, youngAt, []int{1}, repoA)
	if b := slotBlockedSlotsFor(dir, "tests", repoB, now.Add(-5*time.Second).UnixNano(), now); b(1) {
		t.Errorf("slot-less repo B was blocked by young active repo A waiter")
	}
	goneYoung()

	// Aged active-repo waiter (>= slotRepoFairMaxAge) rejoins tier 0 at its original
	// arrival time, so a newer slot-less repo B waiter is blocked by it.
	agedAt := now.Add(-slotRepoFairMaxAge).UnixNano()
	goneAged := fcfsWaiterRepo(t, dir, "tests", 4194022, agedAt, []int{1}, repoA)
	if b := slotBlockedSlotsFor(dir, "tests", repoB, now.Add(-5*time.Second).UnixNano(), now); !b(1) {
		t.Errorf("slot-less repo B passed an aged active repo A waiter (waited %v)", slotRepoFairMaxAge)
	}
	goneAged()

	// Symmetrically, an aged active-repo waiter is NOT blocked by a newer slot-less repo B waiter.
	goneB := fcfsWaiterRepo(t, dir, "tests", 4194023, now.Add(-5*time.Second).UnixNano(), []int{1}, repoB)
	if b := slotBlockedSlotsFor(dir, "tests", repoA, agedAt, now); b(1) {
		t.Errorf("aged active repo A waiter was blocked by newer slot-less repo B waiter")
	}
	goneB()
}

// WP-2414 (audit 4592.7): direct acquireSlot callers (such as escapes.go) pass
// their repo via withSlotRepo so the lock file records it and per-repo fairness
// treats that repo as active.
func TestAcquireSlotWithSlotRepoRecordsRepo(t *testing.T) {
	dir := fcfsDir(t)
	now := time.Now()
	const repoA = "/repos/alpha/.git"
	const repoB = "/repos/beta/.git"

	h, err := acquireSlot(withSlotRepo(context.Background(), repoA), "tests", 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.release()

	holders := slotHolders(dir, "tests")
	if len(holders) != 1 || holders[0].Repo != repoA {
		t.Fatalf("slotHolders = %+v, want one holder with Repo %q", holders, repoA)
	}

	// Because repoA is active on slot 0, a younger waiter from repoA does not
	// block a later arrival from unrepresented repoB on slot 1.
	goneA := fcfsWaiterRepo(t, dir, "tests", 4194031, now.Add(-10*time.Second).UnixNano(), []int{1}, repoA)
	defer goneA()
	if b := slotBlockedSlotsFor(dir, "tests", repoB, now.UnixNano(), now); b(1) {
		t.Errorf("unrepresented repoB was blocked by active repoA held via withSlotRepo")
	}
}
