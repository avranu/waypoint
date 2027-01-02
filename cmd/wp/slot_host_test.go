package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// WP-2551: Distinct heavy slot names (e.g. "tests" and "lint") must share a
// host-wide heavy-slot budget so running `wp slot run lint` alongside full
// `tests` slots cannot oversubscribe the host, and waiting for the host pool
// must not hold the named slot lock while queued.
func TestSlotCrossNameHostBudgetEnforced(t *testing.T) {
	slotEnv(t)
	t.Setenv(slotHeldEnv, "")
	t.Setenv(slotHostMaxEnv, "2")
	sqArgs(t)

	c, _, _ := sqCLI()
	sqRepo(t)
	_, rel1, err := c.takeSlot(context.Background(), "tests", 2)
	if err != nil {
		t.Fatal(err)
	}
	defer rel1()
	sqRepo(t)
	_, rel2, err := c.takeSlot(context.Background(), "tests", 2)
	if err != nil {
		t.Fatal(err)
	}

	// Host budget is 2/2 full from "tests". A "lint" slot (whose own lint.0..1
	// are completely free) must block until one "tests" slot releases.
	sqRepo(t)
	lintCh := sqGo(c, "lint", 2)
	sqNotYet(t, lintCh, "lint run while host heavy budget is full from tests")

	// Try-lock-both must have released lint.0..1 immediately while waiting.
	if h := sqHeld(t, "lint", 2); len(h) != 0 {
		t.Errorf("lint held %v while waiting for host budget; want none", h)
	}

	ctxLs, ls, _ := sqCLI()
	if err := cmdSlotLs(ctxLs, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ls.String(), "host heavy slots: 2/2 in use") {
		t.Errorf("wp slot ls missing host budget line:\n%s", ls.String())
	}

	rel2()
	relLint := sqGot(t, lintCh)
	defer relLint()
	if h := sqHeld(t, "lint", 2); len(h) != 1 {
		t.Errorf("lint held %v after host slot freed; want 1", h)
	}
}

// WP-2551: A nested heavy slot run under a different slot name (e.g. `lint`
// inside `tests`) must reuse the process tree's host heavy slot instead of
// deadlocking when WAYPOINT_SLOT_HOST_MAX=1.
func TestSlotCrossNameNestedRunDoesNotDeadlock(t *testing.T) {
	slotEnv(t)
	t.Setenv(slotHeldEnv, "")
	t.Setenv(slotHostMaxEnv, "1")
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WP_TEST_MAIN", "1")
	var out, errb bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- run([]string{"slot", "run", "tests", "-n", "1", "--", bin, "slot", "run", "lint", "-n", "1", "--", "sh", "-c", "echo nested_ok $WAYPOINT_SLOTS_HELD"}, &out, &errb)
	}()
	select {
	case code := <-done:
		if code != 0 || !strings.Contains(out.String(), "nested_ok") || !strings.Contains(out.String(), "host=") {
			t.Fatalf("nested cross-name run failed: code=%d out=%q err=%q", code, out.String(), errb.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("nested cross-name slot run deadlocked on host heavy budget")
	}
}

// WP-2551: Lightweight non-CPU mutexes like "autopush" must never be blocked
// by a saturated host heavy-slot budget.
func TestSlotAutopushBypassesHostHeavyPool(t *testing.T) {
	slotEnv(t)
	t.Setenv(slotHeldEnv, "")
	t.Setenv(slotHostMaxEnv, "1")

	hTests, err := acquireSlot(context.Background(), "tests", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer hTests.release()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	hAuto, err := acquireSlot(ctx, "autopush", 1, nil)
	if err != nil {
		t.Fatalf("autopush blocked by saturated host heavy budget: %v", err)
	}
	hAuto.release()
}

// WP-2551: A waiter blocked on its own named pool (e.g. a second `lint -n 1`)
// must not head-of-line block an unrelated slot name (`tests`) from acquiring
// a free host heavy slot.
func TestSlotCrossNameNoHeadOfLineBlocking(t *testing.T) {
	slotEnv(t)
	t.Setenv(slotHeldEnv, "")
	t.Setenv(slotHostMaxEnv, "2")
	sqArgs(t)

	c, _, _ := sqCLI()
	sqRepo(t)
	_, relLint1, err := c.takeSlot(context.Background(), "lint", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer relLint1()

	// Second lint waits on lint.0 (1/2 host slots still free).
	sqRepo(t)
	lint2Ch := sqGo(c, "lint", 1)
	sqNotYet(t, lint2Ch, "second lint -n 1 while lint.0 held")

	// Verify lint2 wrote host_waiting=false to its queue file (blocked on lint.0, not host).
	dir, _ := slotDir()
	b, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("lint.%d.queue", os.Getpid())))
	if err != nil {
		t.Fatalf("read lint queue file: %v", err)
	}
	var lq queueRec
	if err := json.Unmarshal(b, &lq); err != nil {
		t.Fatalf("parse lint queue file: %v", err)
	}
	if lq.HostWaiting {
		t.Errorf("lint2 set host_waiting=true while blocked on lint.0; want false")
	}

	// Tests arrives later and must immediately take the second free host slot.
	sqRepo(t)
	testsCh := sqGo(c, "tests", 2)
	relTests := sqGot(t, testsCh)
	relTests()

	relLint1()
	relLint2 := sqGot(t, lint2Ch)
	relLint2()
}

// WP-2551: Verify slotBlockedHostSlotsFor with real foreign-PID waiter files:
//  1. A foreign waiter with HostWaiting=false does NOT block unrelated names on host.*.
//  2. A foreign waiter with HostWaiting=true DOES enforce cross-name FCFS on host.*.
//  3. Bounded per-repo fairness prioritizes an unrepresented repo over a repo
//     already holding a host slot (across distinct slot names), with aging.
func TestSlotBlockedHostSlotsForForeignPIDs(t *testing.T) {
	slotEnv(t)
	dir, _ := slotDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	foreignPID := os.Getppid()
	if foreignPID <= 0 || foreignPID == os.Getpid() {
		t.Skip("no distinct live parent pid")
	}

	writeForeignWaiter := func(name string, pid int, q queueRec) {
		t.Helper()
		b, err := json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, fmt.Sprintf("%s.%d.queue", name, pid))
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(p, now, now)
	}

	// Case 1: Earlier lint waiter blocked on lint.0 (HostWaiting=false) must NOT block host.1.
	writeForeignWaiter("lint", foreignPID, queueRec{
		Since:       now.Add(-10 * time.Second).Unix(),
		SinceNS:     now.Add(-10 * time.Second).UnixNano(),
		Repo:        "/repo-a/.git",
		Order:       []int{0},
		HostOrder:   []int{1, 0},
		HostWaiting: false,
	})
	if b := slotBlockedHostSlotsFor(dir, "/repo-b/.git", now.UnixNano(), now); b(1) {
		t.Errorf("foreign waiter with HostWaiting=false blocked host.1")
	}

	// Case 2: Once that foreign lint waiter is HostWaiting=true, it blocks host.1 for later arrivals.
	writeForeignWaiter("lint", foreignPID, queueRec{
		Since:       now.Add(-10 * time.Second).Unix(),
		SinceNS:     now.Add(-10 * time.Second).UnixNano(),
		Repo:        "/repo-a/.git",
		Order:       []int{0},
		HostOrder:   []int{1, 0},
		HostWaiting: true,
	})
	if b := slotBlockedHostSlotsFor(dir, "/repo-a/.git", now.UnixNano(), now); !b(1) {
		t.Errorf("earlier foreign waiter with HostWaiting=true did not block host.1")
	}

	// Case 3: Per-repo fairness across names: /repo-a holds host.0, so an
	// unrepresented /repo-b arriving later overtakes /repo-a on host.1 until aging.
	hf, err := os.OpenFile(filepath.Join(dir, "host.0.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hf.Close() }()
	if ok, err := slotTryLock(hf); !ok || err != nil {
		t.Fatalf("lock host.0: ok=%v err=%v", ok, err)
	}
	_, _ = hf.WriteAt([]byte(fmt.Sprintf("%d\t%d\t/wd\tlint\t\t\tenv\t/repo-a/.git\n", foreignPID, now.Unix())), 0)
	// Same-process flock is re-acquired by slotTryLock on another fd on Linux?
	// No: flock is per open file description, so slotHolders sees host.0 as held!
	if b := slotBlockedHostSlotsFor(dir, "/repo-b/.git", now.UnixNano(), now); b(1) {
		t.Errorf("unrepresented /repo-b should overtake active /repo-a on host.1")
	}
	// Once /repo-a has aged past slotRepoFairMaxAge, it joins tier 0 and blocks /repo-b.
	aged := now.Add(-slotRepoFairMaxAge - time.Second)
	writeForeignWaiter("lint", foreignPID, queueRec{
		Since:       aged.Unix(),
		SinceNS:     aged.UnixNano(),
		Repo:        "/repo-a/.git",
		Order:       []int{0},
		HostOrder:   []int{1, 0},
		HostWaiting: true,
	})
	if b := slotBlockedHostSlotsFor(dir, "/repo-b/.git", now.UnixNano(), now); !b(1) {
		t.Errorf("aged /repo-a waiter should block newer /repo-b on host.1")
	}
}

// WP-2551: Long runs across distinct slot names share the lower half of the
// host heavy budget so they cannot starve short runs on the upper half.
func TestSlotLongRunsAcrossNamesKeepToLowerHalfHostBudget(t *testing.T) {
	slotEnv(t)
	t.Setenv(slotHeldEnv, "")
	t.Setenv(slotHostMaxEnv, "4")
	sqArgs(t)

	c, _, _ := sqCLI()
	sqRepo(t)
	sqSeed(t, "tests", sqCmd, 1800, 3)
	_, rel1, err := c.takeSlot(context.Background(), "tests", 4)
	if err != nil {
		t.Fatal(err)
	}
	defer rel1()

	sqRepo(t)
	sqSeed(t, "lint", sqCmd, 1800, 3)
	_, rel2, err := c.takeSlot(context.Background(), "lint", 4)
	if err != nil {
		t.Fatal(err)
	}

	// Lower half of host budget (host.0, host.1) is now full across tests+lint.
	// A third long run under "build" must wait.
	sqRepo(t)
	sqSeed(t, "build", sqCmd, 1800, 3)
	longBuild := sqGo(c, "build", 4)
	sqNotYet(t, longBuild, "third long run across slot names")

	// Meanwhile a short run under "e2e" must take an upper host slot immediately.
	sqRepo(t)
	shortE2E := sqGo(c, "e2e", 4)
	relShort := sqGot(t, shortE2E)
	relShort()

	rel2()
	relBuild := sqGot(t, longBuild)
	relBuild()
}

// WP-2551: Bundled shell commands (e.g. bash -c "wp testsum ...; go vet ...;
// golangci-lint ...") and whole-repo heavy invocations must start in the long
// class before they have 3 historical runs so they cannot hog reserved short
// slots for 20+ minutes. Once 3 fast runs exist in history, the real median
// decides.
func TestSlotHeavyBundledCommandClassifiesLongBeforeHistory(t *testing.T) {
	// Exercise real slotRunOf(argv) + slotStoreKey(run.key) just like
	// acquireQueued does, including >200-byte scripts and time -p.
	longArgvs := [][]string{
		{"bash", "-c", "wp testsum -- go test ./a; go vet ./...; golangci-lint run ./a"},
		{"sh", "-c", "go test ./a && go test ./b"},
		{"bash", "-c", "make check && make sast"},
		{"time", "-p", "bash", "-c", "go test ./a && go test ./b"},
		{"time", "-p", "golangci-lint", "run", "./internal/core"},
		{"golangci-lint", "run", "./internal/core"},
		// >200-byte bundle where the second heavy command is past slotStoreKey's 200-byte truncation.
		{"bash", "-c", "go test -run " + strings.Repeat("A", 210) + " ./pkg && go vet ./..."},
	}
	for _, argv := range longArgvs {
		run := slotRunOf(argv)
		class, _, _ := slotClassFor(nil, "tests", "/r/.git", slotStoreKey(run.key), run)
		if class != slotClassLong {
			t.Errorf("cold %q classified %q, want %q", argv, class, slotClassLong)
		}
	}

	shortArgvs := [][]string{
		{"go", "test", "-run", "TestSlot", "./cmd/wp"},
		{"golangci-lint", "run", "--new-from-rev=deadbeef", "./cmd/wp"},
		// Diff-scoped lint wrapped in sh -c must stay short (quotes preserved via run.argv).
		{"sh", "-c", "golangci-lint run --new-from-rev=deadbeef ./cmd/wp"},
		{"make", "check-all"},
		{"echo", "hello"},
	}
	for _, argv := range shortArgvs {
		run := slotRunOf(argv)
		class, _, _ := slotClassFor(nil, "tests", "/r/.git", slotStoreKey(run.key), run)
		if class != slotClassShort {
			t.Errorf("cold %q classified %q, want %q", argv, class, slotClassShort)
		}
	}
	for _, key := range []string{slotKeyTestGo, slotKeyTestBuiltin} {
		class, _, _ := slotClassFor(nil, "tests", "/r/.git", key, slotRun{key: key})
		if class != slotClassShort {
			t.Errorf("scoped %q classified %q, want %q", key, class, slotClassShort)
		}
	}

	// After 3 fast historical runs, history takes over and classifies short.
	bundleArgv := []string{"sh", "-c", "go test -run TestA ./pkg && go test -run TestB ./pkg"}
	bundleRun := slotRunOf(bundleArgv)
	bundleKey := slotStoreKey(bundleRun.key)
	fastRecs := []waitRec{
		{Name: "tests", Repo: "/r/.git", Cmd: bundleKey, Secs: 5},
		{Name: "tests", Repo: "/r/.git", Cmd: bundleKey, Secs: 6},
		{Name: "tests", Repo: "/r/.git", Cmd: bundleKey, Secs: 4},
	}
	if class, _, _ := slotClassFor(fastRecs, "tests", "/r/.git", bundleKey, bundleRun); class != slotClassShort {
		t.Errorf("fast historical bundle classified %q, want %q", class, slotClassShort)
	}

	// Reserved slot name "host" must be refused by wp slot run.
	var out, errb bytes.Buffer
	if code := run([]string{"slot", "run", "host", "--", "true"}, &out, &errb); code == 0 || !strings.Contains(errb.String(), "reserved") {
		t.Errorf("slot run host: code=%d err=%q, want non-zero with reserved message", code, errb.String())
	}
}

// WP-2551: Verify quota-to-core calculation (150% -> 1, 200% -> 2),
// CARGO_BUILD_JOBS in both env and scope paths, and lower scheduling priority
// (nice) in env fallback.
func TestSlotCPUBoundsCargoAndNice(t *testing.T) {
	if got := slotQuotaCores(150); got != 1 {
		t.Errorf("slotQuotaCores(150) = %d, want 1", got)
	}
	if got := slotQuotaCores(200); got != 2 {
		t.Errorf("slotQuotaCores(200) = %d, want 2", got)
	}
	if got := slotQuotaCores(50); got != 1 {
		t.Errorf("slotQuotaCores(50) = %d, want 1", got)
	}

	base := []string{"PATH=/bin", "HOME=/h"}
	gotEnv := goBoundEnv(base, 200, nil)
	for _, want := range []string{"GOMAXPROCS=2", "GOFLAGS=-p=2", "CARGO_BUILD_JOBS=2"} {
		if !slices.Contains(gotEnv, want) {
			t.Errorf("goBoundEnv(200) missing %q: %q", want, gotEnv)
		}
	}
	// Caller's CARGO_BUILD_JOBS is preserved, and trailing empty overrides are replaced.
	customCargo := goBoundEnv(append(slices.Clone(base), "CARGO_BUILD_JOBS=4"), 200, nil)
	if !slices.Contains(customCargo, "CARGO_BUILD_JOBS=4") || slices.Contains(customCargo, "CARGO_BUILD_JOBS=2") {
		t.Errorf("goBoundEnv overrode caller CARGO_BUILD_JOBS: %q", customCargo)
	}
	clearedDup := goBoundEnv(append(slices.Clone(base), "GOMAXPROCS=8", "GOMAXPROCS=", "CARGO_BUILD_JOBS=8", "CARGO_BUILD_JOBS="), 200, nil)
	if !slices.Contains(clearedDup, "GOMAXPROCS=2") || slices.Contains(clearedDup, "GOMAXPROCS=8") ||
		!slices.Contains(clearedDup, "CARGO_BUILD_JOBS=2") || slices.Contains(clearedDup, "CARGO_BUILD_JOBS=8") {
		t.Errorf("goBoundEnv did not respect last-wins empty override: %q", clearedDup)
	}

	// scopeEnv sets CARGO_BUILD_JOBS (unlike Go, Cargo ignores cgroup cpu.max)
	// without setting GOMAXPROCS directly when the scope has a cgroup quota.
	stubSavedGoFlags(t, "")
	gotScope := scopeEnv(base, 200, "")
	if !slices.Contains(gotScope, "CARGO_BUILD_JOBS=2") {
		t.Errorf("scopeEnv(200) missing CARGO_BUILD_JOBS=2: %q", gotScope)
	}
	if slices.ContainsFunc(gotScope, func(e string) bool { return strings.HasPrefix(e, "GOMAXPROCS=") }) {
		t.Errorf("scopeEnv should not set GOMAXPROCS directly: %q", gotScope)
	}

	if runtime.GOOS == "windows" {
		return
	}
	if _, err := exec.LookPath("nice"); err != nil {
		t.Skip("nice not on PATH")
	}
	parentOut, err := exec.Command("nice").Output()
	if err != nil {
		t.Skip("nice query failed")
	}
	parentNice, err := strconv.Atoi(strings.TrimSpace(string(parentOut)))
	if err != nil {
		t.Skip("nice output not int")
	}

	probesAre(t, false, false, false) // env fallback
	t.Setenv(slotCPUEnv, "200")
	env := slices.DeleteFunc(os.Environ(), func(e string) bool {
		return strings.HasPrefix(e, "GOMAXPROCS=") || strings.HasPrefix(e, "GOFLAGS=") || strings.HasPrefix(e, "CARGO_BUILD_JOBS=")
	})
	code, kind, out := runBound(t, context.Background(), "", env, "sh", "-c", `echo "$(nice)|$GOMAXPROCS|$CARGO_BUILD_JOBS|$GOFLAGS"`)
	if code != 0 || kind != slotBoundEnv {
		t.Fatalf("code=%d kind=%q out=%q", code, kind, out)
	}
	parts := strings.Split(strings.TrimSpace(out), "|")
	if len(parts) != 4 {
		t.Fatalf("unexpected output %q", out)
	}
	childNice, err := strconv.Atoi(parts[0])
	if err != nil {
		t.Fatalf("child nice %q: %v", parts[0], err)
	}
	wantNice := min(19, parentNice+10)
	if childNice < wantNice {
		t.Errorf("child nice = %d (parent %d), want >= %d", childNice, parentNice, wantNice)
	}
	if parts[1] != "2" || parts[2] != "2" || !strings.Contains(parts[3], "-p=2") {
		t.Errorf("env bounds = %q, want GOMAXPROCS=2 CARGO_BUILD_JOBS=2 GOFLAGS=-p=2", out)
	}

	// Verify relative commands still work when niced.
	work := t.TempDir()
	script := filepath.Join(work, "check.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho rel-niced\n"), 0o755); err != nil { // #nosec G306 -- test fixture
		t.Fatal(err)
	}
	code, kind, out = runBound(t, context.Background(), work, env, "./check.sh")
	if code != 0 || kind != slotBoundEnv || strings.TrimSpace(out) != "rel-niced" {
		t.Errorf("relative niced command: code=%d kind=%q out=%q", code, kind, out)
	}
}
