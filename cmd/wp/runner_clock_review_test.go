package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Audit 1391.1: the clock's watcher, a cancel and the timeout message read
// the waits file from three goroutines.
func TestSlotWaitReaderIsSafeFromSeveralGoroutines(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	var lines []string
	for pid := 1; pid <= 300; pid++ {
		lines = append(lines, fmt.Sprintf("wait %d %d tests", base.UnixMilli(), pid))
	}
	path := filepath.Join(t.TempDir(), "waits")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		r := newSlotWaitReader(path)
		r.alive = func(int) bool { return false }
		var wg sync.WaitGroup
		for g := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if total, since := r.read(base.Add(time.Duration(g+1) * time.Second)); total < time.Second || total > 8*time.Second || !since.IsZero() {
					t.Errorf("read: %v since %v", total, since)
				}
			}()
		}
		wg.Wait()
	}
}

// Audit 1391.3: a wait can't count for more than the job has run, whatever
// its line says: one dated before the job started, or after now.
func TestSlotWaitReaderKeepsWaitsInsideTheJob(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	at := func(s int) time.Time { return base.Add(time.Duration(s) * time.Second) }
	ms := func(s int) string { return fmt.Sprint(at(s).UnixMilli()) }
	path := filepath.Join(t.TempDir(), "waits")
	write := func(lines ...string) {
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r := newSlotWaitReader(path)
	r.alive = func(int) bool { return true }
	r.start = at(50)

	write("wait 0 10 tests")
	if total, since := r.read(at(100)); total != 50*time.Second || !since.Equal(at(50)) {
		t.Errorf("a wait from before the job: %v since %v, want 50s since the job's start", total, since)
	}
	write("wait "+ms(60)+" 10 tests", "got "+ms(9000)+" 10 tests")
	if total, _ := r.read(at(100)); total != 40*time.Second {
		t.Errorf("a wait ending after now: %v, want 40s", total)
	}
	write("wait " + ms(9000) + " 10 tests")
	if total, since := r.read(at(100)); total != 0 || !since.IsZero() {
		t.Errorf("a wait starting after now: %v %v", total, since)
	}
	write("wait "+ms(10)+" 10 tests", "got "+ms(40)+" 10 tests")
	if total, _ := r.read(at(100)); total != 0 {
		t.Errorf("a wait over before the job: %v", total)
	}
}

// Audits 1391.5 and 1391.8: without a waits file the work limit still holds
// (no wait can be left out of it), and the job's log says so.
func TestJobClockKeepsTheWorkLimitWithoutAWaitsFile(t *testing.T) {
	p := clockProc(t)
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WAYPOINT_RUNNER_CACHE", filepath.Join(notADir, "cache"))
	run := &jobRun{id: 9, timeout: time.Minute, out: newLogSink()}
	ctx, cancel, c := p.jobClock(context.Background(), run, 1)
	defer cancel()
	if c.r != nil || c.env() != nil {
		t.Fatalf("a waits file where none can be made: %q", c.path)
	}
	if !ended(ctx, 3*time.Second) || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("the work limit didn't end it: %v", ctx.Err())
	}
	if !errors.Is(context.Cause(ctx), errWorkLimit) || c.work != time.Second {
		t.Errorf("cause = %v, work = %v, want errWorkLimit and 1s", context.Cause(ctx), c.work)
	}
	if log := run.out.Tail(); !strings.Contains(log, "count as work") {
		t.Errorf("the log doesn't say waits count as work: %q", log)
	}
}

// With no waits file the runner can't tell when the job holds a test slot, so
// an agent job counts as heavy until it ends.
func TestJobClockCountsAnAgentJobHeavyWithoutAWaitsFile(t *testing.T) {
	for _, work := range []int{0, 30} {
		p := clockProc(t)
		notADir := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(notADir, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("WAYPOINT_RUNNER_CACHE", filepath.Join(notADir, "cache"))
		aj := &activeJob{id: 12, lane: laneAgent}
		p.jobs[12] = aj
		run := &jobRun{id: 12, timeout: time.Minute, out: newLogSink(), job: aj}
		_, cancel, _ := p.jobClock(context.Background(), run, work)
		time.Sleep(5 * clockEvery)
		if h, _, _, _, _ := p.running(); h != 1 {
			t.Errorf("work %d: %d heavy while it runs, want 1", work, h)
		}
		cancel()
		if h, _, _, _, _ := p.running(); h != 0 {
			t.Errorf("work %d: %d heavy after it ended", work, h)
		}
	}
}

// Audit 1391.11: the line about a job's waits says they didn't count against
// its work only when it had a work limit.
func TestJobClockWaitedLine(t *testing.T) {
	for _, tc := range []struct {
		work     int
		say, not string
	}{
		{3600, "Waited 2m0s for a test slot; that time didn't count against its 1h0m0s of work.", ""},
		{0, "Waited 2m0s for a test slot, inside its 2h0m0s limit.", "didn't count"},
	} {
		p := clockProc(t)
		clockEvery = time.Hour
		run := &jobRun{id: 10, timeout: 2 * time.Hour, out: newLogSink()}
		_, cancel, c := p.jobClock(context.Background(), run, tc.work)
		began := time.Now().Add(-10 * time.Minute)
		c.r.mu.Lock()
		c.r.start = began
		c.r.mu.Unlock()
		line := fmt.Sprintf("wait %d %d tests\ngot %d %d tests\n", began.Add(time.Minute).UnixMilli(), os.Getpid(), began.Add(3*time.Minute).UnixMilli(), os.Getpid())
		if err := os.WriteFile(c.path, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
		cancel()
		log := run.out.Tail()
		if !strings.Contains(log, tc.say) || tc.not != "" && strings.Contains(log, tc.not) {
			t.Errorf("work %d: log %q, want %q", tc.work, log, tc.say)
		}
	}
}

// Audit 1391.1 (second part): once cancel returns the watcher has stopped,
// so it can't mark the job as holding a slot again after cancel cleared that.
func TestJobClockCancelStopsTheWatcherFirst(t *testing.T) {
	p := clockProc(t)
	clockEvery = time.Millisecond
	for i := range 40 {
		aj := &activeJob{lane: laneHeavy}
		run := &jobRun{id: int64(100 + i), timeout: time.Minute, out: newLogSink(), job: aj}
		_, cancel, c := p.jobClock(context.Background(), run, 30)
		appendWait(t, c, "got")
		for range 200 {
			p.mu.Lock()
			set := aj.slotHolding
			p.mu.Unlock()
			if set {
				break
			}
			time.Sleep(time.Millisecond)
		}
		cancel()
		time.Sleep(3 * time.Millisecond)
		p.mu.Lock()
		held := aj.slotHolding
		p.mu.Unlock()
		if held {
			t.Fatalf("run %d: still marked holding after cancel", i)
		}
	}
}

// WP-1915: the runner is told when a command of the job takes a slot and when
// it lets go, and woken each time, so a place it frees is seen within
// clockEvery.
func TestJobClockTellsTheRunnerWhenASlotIsHeldAndReleased(t *testing.T) {
	p := clockProc(t)
	aj := &activeJob{id: 11, lane: laneAgent}
	p.jobs[11] = aj
	run := &jobRun{id: 11, timeout: time.Minute, out: newLogSink(), job: aj}
	_, cancel, c := p.jobClock(context.Background(), run, 30)
	defer cancel()
	holding := func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return aj.slotHolding
	}
	await := func(want bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for holding() != want {
			if time.Now().After(deadline) {
				t.Fatalf("slotHolding never became %v", want)
			}
			time.Sleep(5 * time.Millisecond)
		}
		select {
		case <-p.freed:
		case <-time.After(time.Second):
			t.Error("the runner wasn't woken")
		}
	}
	appendWait(t, c, "wait")
	appendWait(t, c, "got")
	await(true)
	appendWait(t, c, "free")
	await(false)
}

// Audit 1391.6: every wait for a slot is noted, not only wp slot run's.
func TestAcquireSlotNotesItsWait(t *testing.T) {
	slotEnv(t)
	waits := filepath.Join(t.TempDir(), "waits")
	if err := os.WriteFile(waits, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(slotWaitsEnv, waits)
	hold, err := acquireSlot(t.Context(), "autopush", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	hold.release()
	hold.release()
	b, _ := os.ReadFile(waits)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "wait ") || !strings.HasSuffix(lines[0], " autopush") || !strings.HasPrefix(lines[1], "got ") || !strings.HasPrefix(lines[2], "free ") {
		t.Fatalf("waits file: %q", b)
	}
}

// A failed acquire holds nothing, so it must not read as a hold: the process
// may live on (a push that goes ahead without its slot).
func TestFailedAcquireNotesNoHold(t *testing.T) {
	slotEnv(t)
	waits := filepath.Join(t.TempDir(), "waits")
	if err := os.WriteFile(waits, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(slotWaitsEnv, waits)
	busy, err := acquireSlot(t.Context(), "autopush", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer busy.release()
	if err := os.WriteFile(waits, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if h, err := acquireSlot(ctx, "autopush", 1, nil); err == nil {
		h.release()
		t.Fatal("took a slot that was held")
	}
	if _, since, holding := newSlotWaitReader(waits).scan(time.Now()); holding || !since.IsZero() {
		b, _ := os.ReadFile(waits)
		t.Errorf("after a failed acquire: holding %v, waiting since %v: %q", holding, since, b)
	}
}

// Audit 1391.14: a wait that can't be noted is said, once, where the agent
// sees it.
func TestNoteSlotWaitSaysWhenItCannotWrite(t *testing.T) {
	var warn strings.Builder
	old := slotWaitWarn
	slotWaitWarn = &warn
	t.Cleanup(func() { slotWaitWarn = old })
	t.Setenv(slotWaitsEnv, filepath.Join(t.TempDir(), "gone", "waits"))
	done, _ := noteSlotWait("tests")
	done(true)
	if n := strings.Count(warn.String(), "counts against the job's time"); n != 1 {
		t.Errorf("warned %d times: %q", n, warn.String())
	}
}

// Audit 1413.3: a wait whose line can't be written (the file opens, the
// write fails) is said too.
func TestNoteSlotWaitSaysWhenTheWriteFails(t *testing.T) {
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skip("no /dev/full")
	}
	var warn strings.Builder
	old := slotWaitWarn
	slotWaitWarn = &warn
	t.Cleanup(func() { slotWaitWarn = old })
	t.Setenv(slotWaitsEnv, "/dev/full")
	got, _ := noteSlotWait("tests")
	got(true)
	if n := strings.Count(warn.String(), "counts against the job's time"); n != 1 {
		t.Errorf("warned %d times: %q", n, warn.String())
	}
}

// Audit 1413.7: a pid seen dead for one wait says nothing about a later
// wait by a process that got the same pid.
func TestSlotWaitReaderDeadPidReused(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	at := func(s int) time.Time { return base.Add(time.Duration(s) * time.Second) }
	ms := func(s int) string { return fmt.Sprint(at(s).UnixMilli()) }
	path := filepath.Join(t.TempDir(), "waits")
	write := func(lines ...string) {
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r := newSlotWaitReader(path)
	alive := false
	r.alive = func(int) bool { return alive }
	write("wait " + ms(0) + " 10 tests")
	if total, _ := r.read(at(10)); total != 10*time.Second {
		t.Fatalf("the dead wait: %v, want 10s", total)
	}
	alive = true
	write("wait "+ms(0)+" 10 tests", "wait "+ms(30)+" 10 tests")
	if total, since := r.read(at(50)); total != 20*time.Second || !since.Equal(at(30)) {
		t.Errorf("a live wait by a reused pid: %v since %v, want 20s since +30s", total, since)
	}
	alive = false
	write("wait "+ms(0)+" 10 tests", "wait "+ms(60)+" 10 tests")
	if total, _ := r.read(at(70)); total != 10*time.Second {
		t.Errorf("a dead wait by a reused pid: %v, want 10s", total)
	}
}

// Audit 1415.3: a waiter that died without its "got" line, whose pid a
// later process got, isn't waiting: the wait ended when the pid was first
// seen to be another process.
func TestSlotWaitReaderLivePidIsAnotherProcess(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	at := func(s int) time.Time { return base.Add(time.Duration(s) * time.Second) }
	path := filepath.Join(t.TempDir(), "waits")
	if err := os.WriteFile(path, []byte(fmt.Sprintf("wait %d 10 tests\n", at(0).UnixMilli())), 0o600); err != nil {
		t.Fatal(err)
	}
	r := newSlotWaitReader(path)
	r.alive = func(int) bool { return true }
	started := "100"
	r.started = func(int) string { return started }
	if total, since := r.read(at(10)); total != 10*time.Second || !since.Equal(at(0)) {
		t.Fatalf("the waiter itself: %v since %v", total, since)
	}
	started = "999"
	for _, now := range []int{20, 60} {
		if total, since := r.read(at(now)); total != 20*time.Second || !since.IsZero() {
			t.Errorf("at +%ds, another process with the pid: %v since %v, want 20s and not waiting", now, total, since)
		}
	}
	u := newSlotWaitReader(path)
	u.alive = func(int) bool { return true }
	u.started = func(int) string { return "" }
	u.read(at(10))
	if total, since := u.read(at(30)); total != 30*time.Second || since.IsZero() {
		t.Errorf("no start times: %v since %v", total, since)
	}
}

func TestProcStarted(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no /proc")
	}
	me := procStarted(os.Getpid())
	if me == "" || me != procStarted(os.Getpid()) {
		t.Errorf("procStarted(self) = %q", me)
	}
	if got := procStarted(1 << 30); got != "" {
		t.Errorf("procStarted(no such pid) = %q", got)
	}
}

// Review c7195: a release whose "free" line can't be written leaves the job
// reading as holding a slot while the process lives, and the warning says so,
// not that a wait counts against the job's time. A file already gone (the job
// ended) is said nothing about.
func TestNoteSlotWaitSaysWhenTheFreeCannotBeWritten(t *testing.T) {
	old, oldTries, oldRetry := slotWaitWarn, slotFreeTries, slotFreeRetry
	t.Cleanup(func() { slotWaitWarn, slotFreeTries, slotFreeRetry = old, oldTries, oldRetry })
	slotFreeTries, slotFreeRetry = 2, time.Millisecond
	for _, tc := range []struct {
		name  string
		after func(path string) error
		want  string
	}{
		{"unwritable", func(path string) error {
			if err := os.Remove(path); err != nil {
				return err
			}
			return os.Mkdir(path, 0o700)
		}, "counts the job as holding one until this process ends"},
		{"gone", os.Remove, ""},
	} {
		var warn strings.Builder
		slotWaitWarn = &warn
		path := filepath.Join(t.TempDir(), "waits")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(slotWaitsEnv, path)
		ended, free := noteSlotWait("tests")
		ended(true)
		if warn.Len() != 0 {
			t.Fatalf("%s: warned before the release: %q", tc.name, warn.String())
		}
		if err := tc.after(path); err != nil {
			t.Fatal(err)
		}
		free()
		free()
		switch got := warn.String(); {
		case tc.want == "" && got != "":
			t.Errorf("%s: warned %q", tc.name, got)
		case tc.want != "" && (strings.Count(got, tc.want) != 1 || strings.Contains(got, "job's time")):
			t.Errorf("%s: warned %q, want one %q", tc.name, got, tc.want)
		}
	}
}

// Audit 1998.2: a wait that took no slot ends with its "got" and "free" in
// one write, so it never reads as a hold, even for a moment.
func TestNoteSlotWaitEndsAFailedWaitInOneWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "waits")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(slotWaitsEnv, path)
	ended, free := noteSlotWait("tests")
	ended(false)
	free() // nothing held: notes nothing more
	b, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[1], "got ") || !strings.HasPrefix(lines[2], "free ") || strings.Fields(lines[1])[1] != strings.Fields(lines[2])[1] {
		t.Fatalf("waits file: %q", b)
	}
	if _, since, holding := newSlotWaitReader(path).scan(time.Now()); holding || !since.IsZero() {
		t.Errorf("holding %v, waiting since %v", holding, since)
	}
}
