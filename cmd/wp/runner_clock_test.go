package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func clockProc(t *testing.T) *runnerProc {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	old := clockEvery
	clockEvery = 10 * time.Millisecond
	t.Cleanup(func() { clockEvery = old })
	return &runnerProc{jobs: map[int64]*activeJob{}, freed: make(chan struct{}, 1)}
}

func appendWait(t *testing.T, c *jobClock, what string) {
	t.Helper()
	f, err := os.OpenFile(c.path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %d %d tests\n", what, time.Now().UnixMilli(), os.Getpid())
}

func ended(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return true
	case <-time.After(d):
		return false
	}
}

func TestJobClockLeavesSlotWaitsOutOfWork(t *testing.T) {
	p := clockProc(t)
	run := &jobRun{id: 5, timeout: time.Minute, out: newLogSink()}
	ctx, cancel, c := p.jobClock(context.Background(), run, 1)
	defer cancel()
	if c.r == nil || !strings.Contains(strings.Join(c.env(), ""), slotWaitsEnv+"="+c.path) {
		t.Fatalf("no waits file: %q %v", c.path, c.env())
	}
	appendWait(t, c, "wait")
	if ended(ctx, 1500*time.Millisecond) {
		t.Fatalf("ended at the work limit while waiting: %v", ctx.Err())
	}
	appendWait(t, c, "got")
	if !ended(ctx, 3*time.Second) {
		t.Fatal("didn't end once it worked past the limit")
	}
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("Err() = %v, want DeadlineExceeded", ctx.Err())
	}
	child, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	if child.Err() == nil || !errors.Is(child.Err(), context.DeadlineExceeded) {
		t.Fatalf("a child's Err() = %v", child.Err())
	}
	if got := c.timedOutAfter(); !strings.HasPrefix(got, "1s of work (and ") || !strings.HasSuffix(got, "waiting for a test slot)") {
		t.Errorf("timedOutAfter = %q", got)
	}
}

func TestJobClockWallLimitEndsAWaitingJob(t *testing.T) {
	p := clockProc(t)
	run := &jobRun{id: 6, timeout: 1500 * time.Millisecond, out: newLogSink()}
	ctx, cancel, c := p.jobClock(context.Background(), run, 3600)
	defer cancel()
	appendWait(t, c, "wait")
	if !ended(ctx, 3*time.Second) || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("wall limit: %v", ctx.Err())
	}
	if got := c.timedOutAfter(); !strings.Contains(got, "of it waiting for a test slot") {
		t.Errorf("timedOutAfter = %q", got)
	}
}

func TestJobClockWithoutWorkLimitIsPlainTimeout(t *testing.T) {
	p := clockProc(t)
	run := &jobRun{id: 7, timeout: 200 * time.Millisecond, out: newLogSink()}
	ctx, cancel, c := p.jobClock(context.Background(), run, 0)
	if ended(ctx, 100*time.Millisecond) {
		t.Fatal("ended early")
	}
	if !ended(ctx, 2*time.Second) || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("Err() = %v", ctx.Err())
	}
	if got := c.timedOutAfter(); got != "0s" {
		t.Errorf("timedOutAfter = %q", got)
	}
	cancel()
	if _, err := os.Stat(c.path); err == nil {
		t.Error("waits file left behind")
	}
	parent, stop := context.WithCancel(context.Background())
	ctx2, cancel2, _ := p.jobClock(parent, &jobRun{id: 8, timeout: time.Minute, out: newLogSink()}, 0)
	defer cancel2()
	stop()
	<-ctx2.Done()
	if !errors.Is(ctx2.Err(), context.Canceled) {
		t.Errorf("Err() = %v", ctx2.Err())
	}
}

func TestJobClockDetectsQuietHangAndRespectsActiveSignals(t *testing.T) {
	p := clockProc(t)
	oldQuiet, oldToolQuiet, oldSample := hangQuietTimeout, hangToolQuietTimeout, procSampleEvery
	oldProcFn := sampleWorkdirProcsFn
	hangQuietTimeout = 120 * time.Millisecond
	hangToolQuietTimeout = 240 * time.Millisecond
	procSampleEvery = 20 * time.Millisecond
	t.Cleanup(func() {
		hangQuietTimeout = oldQuiet
		hangToolQuietTimeout = oldToolQuiet
		procSampleEvery = oldSample
		sampleWorkdirProcsFn = oldProcFn
	})

	// 1. Streaming job with an open tool call and static /proc sample (no CPU/IO)
	// waits for hangToolQuietTimeout (not the shorter hangQuietTimeout) and then stops.
	sampleWorkdirProcsFn = func(string) (workdirProcSample, bool) {
		k := procKey{pid: 100, start: 1}
		return workdirProcSample{procs: map[procKey]uint64{k: 10}, io: map[procKey]uint64{k: 100}, cpu: 10, ioSum: 100}, true
	}
	calls := &callClock{}
	calls.begin("t1", "Bash go test ./...")
	run := &jobRun{id: 11, timeout: 10 * time.Second, out: newLogSink()}
	ctx, cancel, c := p.jobClock(context.Background(), run, 0)
	defer cancel()
	c.attach(t.TempDir(), true, calls)
	if ended(ctx, 140*time.Millisecond) {
		t.Fatalf("open tool call was killed at hangQuietTimeout instead of hangToolQuietTimeout: %v", c.hungReason())
	}
	if !ended(ctx, 2*time.Second) {
		t.Fatal("quiet hung job with open tool call was not stopped")
	}
	if !errors.Is(context.Cause(ctx), errJobHung) || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("cause=%v err=%v", context.Cause(ctx), ctx.Err())
	}
	if why := c.hungReason(); !strings.Contains(why, "no output, CPU, or I/O") || !strings.Contains(why, "Bash go test ./...") {
		t.Errorf("hungReason = %q", why)
	}
	cancel()

	// 2. Rapid PID churn with zero CPU/I/O (e.g. `while :; do sleep 2; done`)
	// must NOT defeat hang detection.
	nextPID := 200
	sampleWorkdirProcsFn = func(string) (workdirProcSample, bool) {
		nextPID++
		k := procKey{pid: nextPID, start: 1}
		return workdirProcSample{procs: map[procKey]uint64{k: 1}, io: map[procKey]uint64{k: 10}, cpu: 1, ioSum: 10}, true
	}
	runChurn := &jobRun{id: 16, timeout: 10 * time.Second, out: newLogSink()}
	ctxChurn, cancelChurn, cChurn := p.jobClock(context.Background(), runChurn, 0)
	defer cancelChurn()
	cChurn.attach(t.TempDir(), true, nil)
	if !ended(ctxChurn, 2*time.Second) || !errors.Is(context.Cause(ctxChurn), errJobHung) {
		t.Fatalf("PID-churning idle loop was not stopped as hung: err=%v cause=%v", ctxChurn.Err(), context.Cause(ctxChurn))
	}
	cancelChurn()

	// 3. Silent streaming job whose /proc CPU ticks keep advancing is NOT killed as hung.
	var ticks uint64
	sampleWorkdirProcsFn = func(string) (workdirProcSample, bool) {
		ticks += hangCPUTicks + 10
		k := procKey{pid: 101, start: 1}
		return workdirProcSample{procs: map[procKey]uint64{k: ticks}, io: map[procKey]uint64{k: 100}, cpu: ticks, ioSum: 100}, true
	}
	run2 := &jobRun{id: 12, timeout: 10 * time.Second, out: newLogSink()}
	ctx2, cancel2, c2 := p.jobClock(context.Background(), run2, 0)
	defer cancel2()
	c2.attach(t.TempDir(), true, calls)
	if ended(ctx2, 350*time.Millisecond) {
		t.Fatalf("CPU-active silent job was falsely stopped: cause=%v why=%q", context.Cause(ctx2), c2.hungReason())
	}
	c2.detach()
	cancel2()

	// 4. Silent job waiting on a test slot is NOT killed as hung.
	sampleWorkdirProcsFn = func(string) (workdirProcSample, bool) {
		k := procKey{pid: 102, start: 1}
		return workdirProcSample{procs: map[procKey]uint64{k: 10}, io: map[procKey]uint64{k: 100}, cpu: 10, ioSum: 100}, true
	}
	run3 := &jobRun{id: 13, timeout: 10 * time.Second, out: newLogSink()}
	ctx3, cancel3, c3 := p.jobClock(context.Background(), run3, 0)
	defer cancel3()
	appendWait(t, c3, "wait")
	c3.attach(t.TempDir(), true, nil)
	if ended(ctx3, 350*time.Millisecond) {
		t.Fatalf("slot-waiting job was falsely stopped: cause=%v why=%q", context.Cause(ctx3), c3.hungReason())
	}
	c3.detach()
	cancel3()

	// 5. Empty /proc sample (no matched processes in workdir, e.g. child cd'd out)
	// must NOT claim "no output, CPU, or I/O" (procReadable stays false).
	sampleWorkdirProcsFn = func(string) (workdirProcSample, bool) {
		return workdirProcSample{procs: map[procKey]uint64{}, io: map[procKey]uint64{}}, true
	}
	runEmpty := &jobRun{id: 17, timeout: 10 * time.Second, out: newLogSink()}
	ctxEmpty, cancelEmpty, cEmpty := p.jobClock(context.Background(), runEmpty, 0)
	defer cancelEmpty()
	cEmpty.attach(t.TempDir(), true, nil)
	if !ended(ctxEmpty, 2*time.Second) || !errors.Is(context.Cause(ctxEmpty), errJobHung) {
		t.Fatalf("empty-sample quiet streaming job was not stopped: err=%v cause=%v", ctxEmpty.Err(), context.Cause(ctxEmpty))
	}
	if why := cEmpty.hungReason(); strings.Contains(why, "CPU") {
		t.Errorf("empty /proc sample falsely claimed CPU/IO observation: %q", why)
	}
	cancelEmpty()

	// 6. An open Bash call running `wp pr wait` (server-held silent wait) must NOT
	// be killed as hung past hangToolQuietTimeout.
	sampleWorkdirProcsFn = func(string) (workdirProcSample, bool) {
		k := procKey{pid: 103, start: 1}
		return workdirProcSample{procs: map[procKey]uint64{k: 10}, io: map[procKey]uint64{k: 100}, cpu: 10, ioSum: 100}, true
	}
	waitCalls := &callClock{}
	waitCalls.begin("w1", "Bash wp pr wait 42")
	runWait := &jobRun{id: 19, timeout: 10 * time.Second, out: newLogSink()}
	ctxWait, cancelWait, cWait := p.jobClock(context.Background(), runWait, 0)
	defer cancelWait()
	cWait.attach(t.TempDir(), true, waitCalls)
	if ended(ctxWait, 350*time.Millisecond) {
		t.Fatalf("silent wp pr wait call was falsely killed as hung: cause=%v why=%q", context.Cause(ctxWait), cWait.hungReason())
	}
	cWait.detach()
	cancelWait()
}

func TestJobClockDetectsSpinLoopWithoutFalsePositivesOnDistinctInputsOrResults(t *testing.T) {
	p := clockProc(t)
	oldLimit := spinLoopLimit
	spinLoopLimit = 5
	t.Cleanup(func() { spinLoopLimit = oldLimit })

	// 1. Different Read offsets must NOT trigger spin detection even with identical hint(file_path).
	calls := &callClock{}
	for i := 0; i < 10; i++ {
		in := map[string]any{"file_path": "big.go", "offset": i * 200, "limit": 200}
		calls.beginSig(fmt.Sprintf("r%d", i), "Read "+hint(in), toolCallSig("Read", in), toolIsWaiter("Read", in))
		calls.end(fmt.Sprintf("r%d", i))
	}
	if got := calls.spun(); got != "" {
		t.Fatalf("distinct Read offsets falsely triggered spin loop: %q", got)
	}

	// 2. Identical polling commands whose tool_result advances each time must NOT trigger spin loop.
	poll := map[string]any{"command": "gh pr checks"}
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("p%d", i)
		calls.beginSig(id, "Bash "+hint(poll), toolCallSig("Bash", poll), toolIsWaiter("Bash", poll))
		calls.endResult(id, fmt.Sprintf("false:\"poll %d: still running\"", i))
	}
	if got := calls.spun(); got != "" {
		t.Fatalf("polling with changing tool_result falsely triggered spin loop: %q", got)
	}

	// 2b. The Nth identical call must NOT trip spin detection before its tool_result
	// arrives; if that Nth call finishes with a new result, the counter resets.
	pendingCalls := &callClock{}
	for i := 0; i < 4; i++ {
		id := fmt.Sprintf("pr%d", i)
		pendingCalls.beginSig(id, "Bash "+hint(poll), toolCallSig("Bash", poll), toolIsWaiter("Bash", poll))
		pendingCalls.endResult(id, `true:"exit status 1"`)
	}
	pendingCalls.beginSig("pr4", "Bash "+hint(poll), toolCallSig("Bash", poll), toolIsWaiter("Bash", poll))
	if got := pendingCalls.spun(); got != "" {
		t.Fatalf("spin detector fired before Nth call's tool_result arrived: %q", got)
	}
	pendingCalls.endResult("pr4", `false:"recovered"`)
	if got := pendingCalls.spun(); got != "" {
		t.Fatalf("Nth call with changed result still triggered spin loop: %q", got)
	}

	// 2c. Slow non-error polling with unchanged output (spaced past spinRapidWindow)
	// must NOT trigger spin detection, while failing calls or rapid tight loops DO.
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	slowCalls := &callClock{now: func() time.Time { return now }}
	for i := 0; i < 6; i++ {
		id := fmt.Sprintf("sp%d", i)
		slowCalls.beginSig(id, "Bash "+hint(poll), toolCallSig("Bash", poll), toolIsWaiter("Bash", poll))
		now = now.Add(2 * time.Minute)
		slowCalls.endResult(id, `false:"pending"`)
	}
	if got := slowCalls.spun(); got != "" {
		t.Fatalf("slow non-error status polling falsely triggered spin loop: %q", got)
	}

	// 2d. A job waiting on a test slot must NOT be stopped by the spin detector.
	runSlotSpin := &jobRun{id: 20, timeout: 10 * time.Second, out: newLogSink()}
	ctxSlotSpin, cancelSlotSpin, cSlotSpin := p.jobClock(context.Background(), runSlotSpin, 0)
	defer cancelSlotSpin()
	appendWait(t, cSlotSpin, "wait")
	slotSpinCalls := &callClock{}
	same := map[string]any{"command": "go test ./broken"}
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("ss%d", i)
		slotSpinCalls.beginSig(id, "Bash "+hint(same), toolCallSig("Bash", same), toolIsWaiter("Bash", same))
		slotSpinCalls.endResult(id, `true:"exit status 1"`)
	}
	cSlotSpin.attach(t.TempDir(), true, slotSpinCalls)
	if ended(ctxSlotSpin, 120*time.Millisecond) {
		t.Fatalf("slot-waiting job was stopped by spin detector: %v (%q)", context.Cause(ctxSlotSpin), cSlotSpin.hungReason())
	}
	cSlotSpin.detach()
	cancelSlotSpin()

	// 3. Git progress between identical tool calls clears the spin counter
	// immediately on the 1s tick without waiting for procSampleEvery.
	repo := newGitRepo(t)
	runGit := &jobRun{id: 18, timeout: 10 * time.Second, out: newLogSink()}
	ctxGit, cancelGit, cGit := p.jobClock(context.Background(), runGit, 0)
	defer cancelGit()
	gitCalls := &callClock{}
	oldSample := procSampleEvery
	procSampleEvery = time.Hour // prove immediate git check does not wait for periodic sample
	t.Cleanup(func() { procSampleEvery = oldSample })
	cGit.attach(repo, true, gitCalls)
	for i := 0; i < 4; i++ {
		id := fmt.Sprintf("g%d", i)
		gitCalls.beginSig(id, "Bash "+hint(same), toolCallSig("Bash", same), toolIsWaiter("Bash", same))
		gitCalls.endResult(id, `true:"exit status 1"`)
	}
	if err := os.WriteFile(repo+"/progress.txt", []byte("step\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitOut(t, repo, "add", "progress.txt")
	gitOut(t, repo, "commit", "-q", "-m", "progress")
	gitCalls.beginSig("g4", "Bash "+hint(same), toolCallSig("Bash", same), toolIsWaiter("Bash", same))
	gitCalls.endResult("g4", `true:"exit status 1"`)
	if ended(ctxGit, 120*time.Millisecond) {
		t.Fatalf("git commit before spin limit did not reset spin detector: %v (%q)", context.Cause(ctxGit), cGit.hungReason())
	}
	cGit.detach()
	cancelGit()

	// 4. Identical repeated tool calls with identical results and no git progress trigger errJobHung cleanly.
	run := &jobRun{id: 14, timeout: 10 * time.Second, out: newLogSink()}
	ctx, cancel, c := p.jobClock(context.Background(), run, 0)
	defer cancel()
	c.attach(t.TempDir(), true, calls)
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("b%d", i)
		calls.beginSig(id, "Bash "+hint(same), toolCallSig("Bash", same), toolIsWaiter("Bash", same))
		calls.endResult(id, `true:"exit status 1"`)
	}
	if !ended(ctx, 2*time.Second) || !errors.Is(context.Cause(ctx), errJobHung) {
		t.Fatalf("spin loop not stopped: err=%v cause=%v", ctx.Err(), context.Cause(ctx))
	}
	if why := c.hungReason(); !strings.Contains(why, "repeated the same tool call 5 times") || !strings.Contains(why, "go test ./broken") {
		t.Errorf("hungReason = %q", why)
	}
}

func TestJobClockExtendsSoftWorkLimitWhileActivelyProgressing(t *testing.T) {
	p := clockProc(t)
	oldGrace := activeWorkGrace
	activeWorkGrace = 200 * time.Millisecond
	t.Cleanup(func() { activeWorkGrace = oldGrace })

	run := &jobRun{id: 15, timeout: 10 * time.Second, out: newLogSink()}
	ctx, cancel, c := p.jobClock(context.Background(), run, 1) // 1s soft work target, 10s wall
	defer cancel()
	c.attach(t.TempDir(), true, nil)

	// Keep emitting output past the 1s soft work target.
	donePulse := make(chan struct{})
	go func() {
		defer close(donePulse)
		for i := 0; i < 20; i++ {
			c.noteOutput()
			time.Sleep(80 * time.Millisecond)
		}
	}()
	if ended(ctx, 1400*time.Millisecond) {
		t.Fatalf("actively working agent was cut off at soft work limit: %v (%v)", ctx.Err(), context.Cause(ctx))
	}
	if !strings.Contains(run.out.text(), "still actively working") {
		t.Errorf("expected extension log line, got:\n%s", run.out.text())
	}
	<-donePulse
	// Once activity stops past activeWorkGrace, errWorkLimit ends it cleanly.
	if !ended(ctx, 2*time.Second) || !errors.Is(context.Cause(ctx), errWorkLimit) {
		t.Fatalf("expected errWorkLimit after activity stopped, got err=%v cause=%v", ctx.Err(), context.Cause(ctx))
	}
	if got := c.timedOutAfter(); !strings.Contains(got, "past its 1s target") {
		t.Errorf("timedOutAfter = %q", got)
	}
}

func TestJobClockExemptsProcWaiterAndExtendsForBackgroundChild(t *testing.T) {
	p := clockProc(t)
	oldQuiet, oldToolQuiet, oldSample := hangQuietTimeout, hangToolQuietTimeout, procSampleEvery
	hangQuietTimeout = 100 * time.Millisecond
	hangToolQuietTimeout = 450 * time.Millisecond
	procSampleEvery = 25 * time.Millisecond
	t.Cleanup(func() {
		hangQuietTimeout, hangToolQuietTimeout, procSampleEvery = oldQuiet, oldToolQuiet, oldSample
	})

	// 1. A background Waypoint waiter detected via /proc cmdline (waiting=true)
	// must NOT be stopped as hung even with zero CPU/IO and zero output.
	oldSampler := sampleWorkdirProcsFn
	sampleWorkdirProcsFn = func(string) (workdirProcSample, bool) {
		return workdirProcSample{
			procs:   map[procKey]uint64{{pid: 501, start: 1}: 1},
			waiting: true,
		}, true
	}
	t.Cleanup(func() { sampleWorkdirProcsFn = oldSampler })

	runWait := &jobRun{id: 21, timeout: 10 * time.Second, out: newLogSink()}
	ctxWait, cancelWait, cWait := p.jobClock(context.Background(), runWait, 0)
	defer cancelWait()
	cWait.attach(t.TempDir(), true, &callClock{})
	if ended(ctxWait, 250*time.Millisecond) {
		t.Fatalf("proc-detected Waypoint waiter was killed as hung: %v (%q)", context.Cause(ctxWait), cWait.hungReason())
	}
	cWait.detach()
	cancelWait()

	// 2. A quiet backgrounded child process (hasChild=true, no open foreground tool)
	// gets hangToolQuietTimeout instead of hangQuietTimeout, and still stops once
	// hangToolQuietTimeout elapses with zero CPU/IO/output.
	sampleWorkdirProcsFn = func(string) (workdirProcSample, bool) {
		return workdirProcSample{
			procs: map[procKey]uint64{
				{pid: 601, start: 1}: 1,
				{pid: 602, start: 2}: 1,
			},
			hasChild: true,
		}, true
	}
	runChild := &jobRun{id: 22, timeout: 10 * time.Second, out: newLogSink()}
	ctxChild, cancelChild, cChild := p.jobClock(context.Background(), runChild, 0)
	defer cancelChild()
	cChild.attach(t.TempDir(), true, &callClock{})
	if ended(ctxChild, 220*time.Millisecond) {
		t.Fatalf("background child process was stopped at hangQuietTimeout instead of hangToolQuietTimeout: %v", context.Cause(ctxChild))
	}
	if !ended(ctxChild, 2*time.Second) || !errors.Is(context.Cause(ctxChild), errJobHung) {
		t.Fatalf("silent wedged background child was not stopped at hangToolQuietTimeout: err=%v cause=%v", ctxChild.Err(), context.Cause(ctxChild))
	}
}

// WP-2843: each jobClock must snapshot its proc sampler at creation so its
// watch goroutine never races with later swaps of sampleWorkdirProcsFn.
func TestJobClockSnapshotsProcSamplerAtStart(t *testing.T) {
	p := clockProc(t)
	oldClock, oldSample, oldQuiet := clockEvery, procSampleEvery, hangQuietTimeout
	oldSampler := sampleWorkdirProcsFn
	clockEvery = time.Millisecond
	procSampleEvery = time.Millisecond
	hangQuietTimeout = 10 * time.Second
	t.Cleanup(func() {
		clockEvery, procSampleEvery, hangQuietTimeout = oldClock, oldSample, oldQuiet
		sampleWorkdirProcsFn = oldSampler
	})

	samplerACalled := make(chan struct{}, 1)
	sampleWorkdirProcsFn = func(string) (workdirProcSample, bool) {
		select {
		case samplerACalled <- struct{}{}:
		default:
		}
		return workdirProcSample{procs: map[procKey]uint64{{pid: 801, start: 1}: 1}, waiting: true}, true
	}

	run := &jobRun{id: 23, timeout: 10 * time.Second, out: newLogSink()}
	_, cancel, c := p.jobClock(context.Background(), run, 0)
	defer cancel()
	c.attach(t.TempDir(), true, &callClock{})
	select {
	case <-samplerACalled:
	case <-time.After(time.Second):
		t.Fatal("initial proc sampler was never called")
	}

	// Mutating sampleWorkdirProcsFn while c's watch goroutine is actively
	// sampling must neither race nor redirect c to the new sampler.
	samplerBCalled := make(chan struct{}, 1)
	sampleWorkdirProcsFn = func(string) (workdirProcSample, bool) {
		select {
		case samplerBCalled <- struct{}{}:
		default:
		}
		return workdirProcSample{}, false
	}
	// Drain any buffered pre-swap signal, then require multiple fresh
	// samplerA calls so at least one must have started strictly after the
	// reassignment (proving the watcher neither stalled nor switched to B).
	select {
	case <-samplerACalled:
	default:
	}
	for range 3 {
		select {
		case <-samplerBCalled:
			t.Fatal("running jobClock switched to a later sampleWorkdirProcsFn")
		case <-samplerACalled:
		case <-time.After(time.Second):
			t.Fatal("watcher did not sample again after the sampler reassignment")
		}
	}
	select {
	case <-samplerBCalled:
		t.Fatal("running jobClock switched to a later sampleWorkdirProcsFn")
	default:
	}
	cancel()
}

// softLimitClock is a jobClock whose 1m soft work target has passed, stepped
// by hand so the tests decide the time.
func softLimitClock(t *testing.T, ps workdirProcSample) (*jobClock, context.Context, *time.Time) {
	t.Helper()
	ctx, stop := context.WithCancelCause(context.Background())
	t.Cleanup(func() { stop(nil) })
	start := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	now := start
	c := &jobClock{
		start:       start,
		wall:        time.Hour,
		work:        time.Minute,
		ctx:         ctx,
		stop:        stop,
		now:         func() time.Time { return now },
		sampleProcs: func(string) (workdirProcSample, bool) { return ps, true },
	}
	return c, ctx, &now
}

// The pre-push fix run attaches again after detach, already past the soft
// work target: it is delivery, bounded by hang detection and the wall limit
// but not by the soft limit (audit 4357.1).
func TestJobClockFixRunAfterDetachIgnoresSoftWorkLimit(t *testing.T) {
	c, ctx, now := softLimitClock(t, workdirProcSample{})
	*now = now.Add(30 * time.Second)
	c.attach(t.TempDir(), true, &callClock{})
	*now = now.Add(2 * time.Minute) // main run ends past its target
	c.detach()
	c.attach(t.TempDir(), true, &callClock{}) // the fix run
	for range 3 {
		*now = now.Add(time.Second)
		if c.stepLiveness(nil, *now, 0, false) || ctx.Err() != nil {
			t.Fatalf("fix run stopped by the soft work limit: %v", context.Cause(ctx))
		}
	}
	*now = now.Add(activeWorkGrace + time.Minute)
	if c.stepLiveness(nil, *now, 0, false) && errors.Is(context.Cause(ctx), errWorkLimit) {
		t.Fatal("quiet fix run stopped by the soft work limit instead of hang detection or the wall")
	}
}

// A first attach past the soft target (a long setup) counts as activity, so
// the CLI isn't stopped on the first tick before it can print.
func TestJobClockAttachPastWorkTargetCountsAsActivity(t *testing.T) {
	c, ctx, now := softLimitClock(t, workdirProcSample{})
	*now = now.Add(2 * time.Minute)
	c.attach(t.TempDir(), true, &callClock{})
	*now = now.Add(time.Second)
	if c.stepLiveness(&jobRun{out: newLogSink()}, *now, 0, false) || ctx.Err() != nil {
		t.Fatalf("CLI stopped on its first tick past the target: %v", context.Cause(ctx))
	}
	*now = now.Add(activeWorkGrace)
	if !c.stepLiveness(nil, *now, 0, false) || !errors.Is(context.Cause(ctx), errWorkLimit) {
		t.Fatalf("quiet CLI not stopped at the soft limit once the grace passed: %v", context.Cause(ctx))
	}
}

// Waiting on a PR, CI or a request keeps the hang detector off but isn't
// progress: it doesn't extend the soft work limit (c10030).
func TestJobClockWaiterDoesNotExtendSoftWorkLimit(t *testing.T) {
	c, ctx, now := softLimitClock(t, workdirProcSample{procs: map[procKey]uint64{{pid: 701, start: 1}: 1}, waiting: true})
	calls := &callClock{}
	calls.begin("w", "Bash wp pr wait 42")
	c.attach(t.TempDir(), true, calls)
	*now = now.Add(2*time.Minute + activeWorkGrace)
	if !c.stepLiveness(nil, *now, 0, false) || !errors.Is(context.Cause(ctx), errWorkLimit) {
		t.Fatalf("job waiting on wp pr wait was extended past its work target: %v", context.Cause(ctx))
	}
}

// A waiter is recognised from the whole command, not the cut log text: past
// 120 characters, after a newline, or with quotes the cut would split (c10031).
func TestCallClockRecognisesWaiterInLongCommand(t *testing.T) {
	long := "cd /home/claude/" + strings.Repeat("deep/", 30) + "checkout && git fetch -q origin && echo \"done fetching\"\nwp pr wait 781"
	in := map[string]any{"command": long}
	calls := &callClock{}
	calls.beginSig("l", "Bash "+hint(in), toolCallSig("Bash", in), toolIsWaiter("Bash", in))
	if !calls.hasWaiter() {
		t.Fatal("wp pr wait after 120 characters and a newline not recognised as a waiter")
	}
	calls.end("l")
	if calls.hasWaiter() {
		t.Fatal("ended call still counted as a waiter")
	}
	for _, cmd := range []string{"go test ./...", "echo 'wp pr wait 1'"} {
		if toolIsWaiter("Bash", map[string]any{"command": cmd}) {
			t.Errorf("%q counted as a waiter", cmd)
		}
	}
	if toolIsWaiter("Read", map[string]any{"command": "wp pr wait 1"}) {
		t.Error("non-Bash tool counted as a waiter")
	}
}
