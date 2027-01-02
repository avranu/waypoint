//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

// stubDetect keeps the tests from probing the CLIs installed on this machine.
func stubDetect(t *testing.T) {
	t.Helper()
	old := detectCLIsFn
	detectCLIsFn = func(context.Context) []runnerCLI {
		return []runnerCLI{{Name: "claude", Version: "9.9.9", SignedIn: boolp(true)}}
	}
	t.Cleanup(func() { detectCLIsFn = old })
}

// runnerUser makes a person with a plain token (an agent's token can't
// be a runner) and points the CLI at it.
func (e *env) runnerUser(name string) *core.Actor {
	e.t.Helper()
	stubDetect(e.t)
	u, err := e.svc.CreateUser(context.Background(), core.SystemActor(), core.CreateUserInput{Username: name, Email: name + "@example.com", Password: "correct horse battery"})
	if err != nil {
		e.t.Fatal(err)
	}
	me := &core.Actor{User: u}
	tok, _, err := e.svc.CreateToken(context.Background(), me, core.TokenSpec{Name: "runner"})
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Setenv("WAYPOINT_TOKEN", tok)
	return me
}

func cmdJobInput(command, dir string) json.RawMessage {
	b, _ := json.Marshal(core.CommandJob{Command: command, Dir: dir})
	return b
}

func waitFor(t *testing.T, what string, d time.Duration, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestRunnerTakesQueuedJobsOnce(t *testing.T) {
	e := newEnv(t)
	me := e.runnerUser("robin")
	dir := t.TempDir()
	ctx := context.Background()
	reg := core.RunnerRegistration{Name: "box", AllowedDirs: []string{dir}}
	if _, err := e.svc.RegisterRunner(ctx, me, reg); err != nil {
		t.Fatal(err)
	}
	j1, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("echo first; echo bad >&2; exit 0", dir), Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	j2, _ := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("echo second; exit 4", dir)})

	var out syncBuffer
	c := &cli{dir: e.dir, out: &out, err: &out}
	err = runRunner(ctx, c, runnerOpts{Name: "box", Allow: []string{dir}, MaxJobs: 1, Once: true, PollWait: 0})
	if err != nil {
		t.Fatalf("runner: %v\n%s", err, out.String())
	}
	got1, _ := e.svc.GetRunnerJob(ctx, me, j1.ID, 0)
	got2, _ := e.svc.GetRunnerJob(ctx, me, j2.ID, 0)
	if got1.State != "done" || got1.ExitCode == nil || *got1.ExitCode != 0 || !strings.Contains(*got1.Log, "first\n") || !strings.Contains(*got1.Log, "bad\n") {
		t.Errorf("job 1 = %+v log %v", got1, got1.Log)
	}
	if got2.State != "failed" || *got2.ExitCode != 4 || got2.Runner != "box" {
		t.Errorf("job 2 = %+v", got2)
	}
	if !strings.Contains(out.String(), "is connected") {
		t.Errorf("runner said %q", out.String())
	}
	rs, _ := e.svc.ListRunners(ctx, me, false)
	if len(rs) != 1 || rs[0].Name != "box" || rs[0].OS == "" || rs[0].Version == "" || len(rs[0].AllowedDirs) != 1 {
		t.Errorf("runner = %+v", rs)
	}
}

func TestRunnerRefusesAnAgentToken(t *testing.T) {
	e := newEnv(t)
	stubDetect(t)
	e.login()
	var out syncBuffer
	err := runRunner(context.Background(), &cli{dir: e.dir, out: &out, err: &out}, runnerOpts{Name: "box", MaxJobs: 1, Once: true, PollWait: 0})
	if err == nil || !strings.Contains(err.Error(), "not as an agent") {
		t.Errorf("err = %v", err)
	}
}

func TestRunnerCancelAndRemoval(t *testing.T) {
	e := newEnv(t)
	me := e.runnerUser("robin")
	dir := t.TempDir()
	ctx := context.Background()
	rctx, stop := context.WithCancel(ctx)
	var out syncBuffer
	done := make(chan error, 1)
	exited := make(chan struct{})
	c := &cli{dir: e.dir, out: &out, err: &out}
	go func() {
		defer close(exited)
		done <- runRunner(rctx, c, runnerOpts{Name: "box", Allow: []string{dir}, MaxJobs: 1, PollWait: -1})
	}()
	t.Cleanup(func() {
		stop()
		select {
		case <-exited:
		case <-time.After(15 * time.Second):
			t.Errorf("runner did not stop during cleanup\n%s", out.String())
		}
	})
	var runner *core.Runner
	waitFor(t, "the runner to register", 10*time.Second, func() bool {
		rs, _ := e.svc.ListRunners(ctx, me, false)
		if len(rs) == 1 {
			runner = rs[0]
		}
		return len(rs) == 1
	})
	job, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("sleep 60", dir)})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the job to start", 10*time.Second, func() bool {
		j, _ := e.svc.GetRunnerJob(ctx, me, job.ID, -1)
		return j.State == "running"
	})
	second, _ := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("echo after", dir)})
	time.Sleep(300 * time.Millisecond)
	if j, _ := e.svc.GetRunnerJob(ctx, me, second.ID, -1); j.State != "queued" {
		t.Errorf("a full runner took a second job: %s", j.State)
	}
	start := time.Now()
	if _, err := e.svc.CancelRunnerJob(ctx, me, job.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the job to be cancelled", 15*time.Second, func() bool {
		j, _ := e.svc.GetRunnerJob(ctx, me, job.ID, -1)
		return j.State == "cancelled"
	})
	t.Logf("cancelled in %v", time.Since(start))
	waitFor(t, "the freed slot to take the waiting job", 15*time.Second, func() bool {
		j, _ := e.svc.GetRunnerJob(ctx, me, second.ID, -1)
		return j.State == "done"
	})
	if err := e.svc.DeleteRunner(ctx, me, runner.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("runner ended with %v\n%s", err, out.String())
		}
	case <-time.After(40 * time.Second):
		t.Fatal("the runner kept running after it was removed")
	}
	stop()
	if !strings.Contains(out.String(), "was removed") {
		t.Errorf("output = %s", out.String())
	}
}

// A job goes on, and its end is reported, when the server goes away and
// comes back.
func TestRunnerSurvivesTheServerGoingAway(t *testing.T) {
	e := newEnv(t)
	me := e.runnerUser("robin")
	dir := t.TempDir()
	ctx := context.Background()
	target, _ := url.Parse(e.url)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var down atomic.Bool
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	defer front.Close()
	t.Setenv("WAYPOINT_SERVER", front.URL)

	rctx, stop := context.WithCancel(ctx)
	defer stop()
	var out syncBuffer
	done := make(chan error, 1)
	c := &cli{dir: e.dir, out: &out, err: &out}
	go func() {
		done <- runRunner(rctx, c, runnerOpts{Name: "box", Allow: []string{dir}, MaxJobs: 1, PollWait: -1})
	}()
	waitFor(t, "the runner to register", 10*time.Second, func() bool {
		rs, _ := e.svc.ListRunners(ctx, me, false)
		return len(rs) == 1
	})
	job, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("echo before; sleep 2; echo after", dir)})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the job to start", 10*time.Second, func() bool {
		j, _ := e.svc.GetRunnerJob(ctx, me, job.ID, -1)
		return j.State == "running"
	})
	down.Store(true)
	time.Sleep(3500 * time.Millisecond)
	if j, _ := e.svc.GetRunnerJob(ctx, me, job.ID, -1); j.State != "running" {
		t.Fatalf("the job ended while nobody could hear it: %s", j.State)
	}
	down.Store(false)
	waitFor(t, "the job's end to be reported", 40*time.Second, func() bool {
		j, _ := e.svc.GetRunnerJob(ctx, me, job.ID, -1)
		return j.State == "done"
	})
	j, _ := e.svc.GetRunnerJob(ctx, me, job.ID, 0)
	if !strings.Contains(*j.Log, "before\n") || !strings.Contains(*j.Log, "after\n") {
		t.Errorf("log = %q", *j.Log)
	}
	stop()
	<-done
}

// syncBuffer is a bytes.Buffer the runner's goroutines and the test can share.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

type fakeMeter struct{ s loadSample }

func (f fakeMeter) sample() loadSample { return f.s }

func TestRunnerTakesFewerHeavyJobsWhileTheMachineIsBusy(t *testing.T) {
	e := newEnv(t)
	me := e.runnerUser("robin")
	old := newLoadMeterFn
	newLoadMeterFn = func() loadMeter {
		return fakeMeter{loadSample{CPUs: 8, Load1: 14, CPUSome: 5, MemSome: 0, IOFull: 0, MemFree: 0.6, Busy: 8, Own: 1, measured: true}}
	}
	t.Cleanup(func() { newLoadMeterFn = old })
	dir := t.TempDir()
	ctx := context.Background()
	if _, err := e.svc.RegisterRunner(ctx, me, core.RunnerRegistration{Name: "box", AllowedDirs: []string{dir}}); err != nil {
		t.Fatal(err)
	}
	j1, _ := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("sleep 1", dir)})
	j2, _ := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("true", dir)})
	rctx, stop := context.WithCancel(ctx)
	defer stop()
	var out syncBuffer
	done := make(chan error, 1)
	go func() {
		done <- runRunner(rctx, &cli{dir: e.dir, out: &out, err: &out}, runnerOpts{Name: "box", Allow: []string{dir}, MaxJobs: 3, PollWait: -1, NoUsageSync: true, NoPrep: true, NoAutoUpdate: true, CacheDir: t.TempDir()})
	}()
	state := func(id int64) string {
		j, _ := e.svc.GetRunnerJob(ctx, me, id, 0)
		return j.State
	}
	waitFor(t, "job 1 to start", 10*time.Second, func() bool { return state(j1.ID) != "queued" })
	if s := state(j2.ID); s != "queued" {
		t.Fatalf("busy machine started a second heavy job (%s)", s)
	}
	rs, _ := e.svc.ListRunners(ctx, me, false)
	if c := rs[0].Capacity; c == nil || c.Level != "busy" || c.Limit != 1 || c.Max != 3 || !strings.Contains(c.Reason, "load 1.8 per CPU") {
		t.Errorf("capacity = %+v", c)
	}
	waitFor(t, "job 2 to run after job 1", 15*time.Second, func() bool { return state(j2.ID) == "done" })
	if !strings.Contains(out.String(), "Machine busy (load 1.8 per CPU)") {
		t.Errorf("runner said %q", out.String())
	}
	stop()
	<-done
}

// A command a person runs from a request doesn't wait behind an agent's job
// while the machine is overloaded; another agent job does (WP-503).
func TestRunnerRunsARequestsCommandWhileOverloaded(t *testing.T) {
	e := newEnv(t)
	me := e.runnerUser("robin")
	old := newLoadMeterFn
	newLoadMeterFn = func() loadMeter {
		return fakeMeter{loadSample{CPUs: 8, Load1: 4, CPUSome: 58, MemSome: 0, IOFull: 0, MemFree: 0.6, Busy: 8, Own: 1, measured: true}}
	}
	t.Cleanup(func() { newLoadMeterFn = old })
	dir := t.TempDir()
	ctx := context.Background()
	if _, err := e.svc.RegisterRunner(ctx, me, core.RunnerRegistration{Name: "box", AllowedDirs: []string{dir}}); err != nil {
		t.Fatal(err)
	}
	long, _ := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("sleep 30", dir), Source: "babysit"})
	rctx, stop := context.WithCancel(ctx)
	defer stop()
	var out syncBuffer
	done := make(chan error, 1)
	go func() {
		done <- runRunner(rctx, &cli{dir: e.dir, out: &out, err: &out}, runnerOpts{Name: "box", Allow: []string{dir}, MaxJobs: 3, PollWait: -1, NoUsageSync: true, NoPrep: true, NoAutoUpdate: true, CacheDir: t.TempDir()})
	}()
	state := func(id int64) string {
		j, _ := e.svc.GetRunnerJob(ctx, me, id, 0)
		return j.State
	}
	waitFor(t, "the long job to start", 10*time.Second, func() bool { return state(long.ID) == "running" })
	agent, _ := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("true", dir), Source: "autopilot"})
	req, _ := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("true", dir), Source: "request_cell"})
	waitFor(t, "the request's command to run", 15*time.Second, func() bool { return state(req.ID) == "done" })
	if s := state(agent.ID); s != "queued" {
		t.Fatalf("overloaded machine started another agent job (%s)", s)
	}
	j, _ := e.svc.GetRunnerJob(ctx, me, agent.ID, 0)
	if !strings.Contains(j.Waiting, "box is overloaded (tasks waited for a CPU 58% of the time), so it runs one heavy job at a time; it is running a babysit round.") || !strings.Contains(j.Waiting, "This job is next.") {
		t.Errorf("waiting = %q", j.Waiting)
	}
	stop()
	<-done
}

// Short memory closes the light lane for as long as it lasts: --once takes
// what it can and exits rather than waiting for it (audit #2019.3).
func TestRunnerOnceExitsWhileMemoryIsShort(t *testing.T) {
	e := newEnv(t)
	me := e.runnerUser("robin")
	old := newLoadMeterFn
	newLoadMeterFn = func() loadMeter {
		s := calmSample()
		s.MemFree = 0.15
		return fakeMeter{s}
	}
	t.Cleanup(func() { newLoadMeterFn = old })
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := e.svc.RegisterRunner(ctx, me, core.RunnerRegistration{Name: "box", AllowedDirs: []string{dir}}); err != nil {
		t.Fatal(err)
	}
	j, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("true", dir)})
	if err != nil {
		t.Fatal(err)
	}
	var out syncBuffer
	if err := runRunner(ctx, &cli{dir: e.dir, out: &out, err: &out}, runnerOpts{Name: "box", Allow: []string{dir}, MaxJobs: 1, Once: true, PollWait: 0, CacheDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() != nil {
		t.Fatalf("--once was still polling after 30s: %s", out.String())
	}
	if got, _ := e.svc.GetRunnerJob(ctx, me, j.ID, 0); got.State != "done" {
		t.Errorf("the waiting job is %s", got.State)
	}
}

// WP-2227: transient HTTP 404 responses on register, poll (proxy 404, generic
// JSON 404, or a legacy "runner not found" when GET /api/v1/runners still lists
// the runner or returns an error/empty/non-array response), log uploads, and
// job finish reports must be retried with backoff rather than stopping the
// runner, cancelling the job, or dropping the outcome.
func TestRunnerSurvivesTransientPoll404(t *testing.T) {
	oldReg, oldPoll, oldLog, oldFin, oldFlush := registerRetryDelay, pollRetryDelay, logRetryDelay, finishRetryDelay, logFlushInterval
	registerRetryDelay = 10 * time.Millisecond
	pollRetryDelay = 10 * time.Millisecond
	logRetryDelay = 10 * time.Millisecond
	finishRetryDelay = 10 * time.Millisecond
	logFlushInterval = 20 * time.Millisecond
	t.Cleanup(func() {
		registerRetryDelay, pollRetryDelay, logRetryDelay, finishRetryDelay, logFlushInterval = oldReg, oldPoll, oldLog, oldFin, oldFlush
	})
	e := newEnv(t)
	me := e.runnerUser("robin")
	dir := t.TempDir()
	ctx := context.Background()
	target, _ := url.Parse(e.url)
	proxy := httputil.NewSingleHostReverseProxy(target)

	// failRegisterOnce verifies register() retries a transient startup 404 (3335.4).
	var regAttempts atomic.Int32
	// poll404Mode:
	//   0 = pass through
	//   1 = plain proxy 404
	//   2 = JSON 404 without code
	//   3 = legacy "runner not found" 404 while runner row still exists
	//   4 = legacy "runner not found" 404 while GET /api/v1/runners returns 500
	//   5 = legacy "runner not found" 404 while GET /api/v1/runners returns 200 empty
	//   6 = legacy "runner not found" 404 while GET /api/v1/runners returns 200 "{}"
	var poll404Mode atomic.Int32
	var seen404 atomic.Int32
	var okPolls atomic.Int32
	var log404Once atomic.Bool
	var log404Hits atomic.Int32
	var finish404Once atomic.Bool
	var finish404Hits atomic.Int32

	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/runner/register" && regAttempts.Add(1) == 1:
			http.NotFound(w, r)
			return
		case r.URL.Path == "/api/v1/runner/poll":
			switch poll404Mode.Load() {
			case 0:
				okPolls.Add(1)
			case 1:
				seen404.Add(1)
				http.NotFound(w, r)
				return
			case 2:
				seen404.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"not found"}`))
				return
			case 3, 4, 5, 6:
				seen404.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"` + core.ErrRunnerRemoved.Error() + `"}`))
				return
			}
		case r.URL.Path == "/api/v1/runners":
			switch poll404Mode.Load() {
			case 4:
				http.Error(w, "db busy", http.StatusInternalServerError)
				return
			case 5:
				w.WriteHeader(http.StatusOK)
				return
			case 6:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
				return
			}
		case strings.HasSuffix(r.URL.Path, "/log") && log404Once.CompareAndSwap(true, false):
			log404Hits.Add(1)
			http.NotFound(w, r)
			return
		case strings.HasSuffix(r.URL.Path, "/finish") && finish404Once.CompareAndSwap(true, false):
			finish404Hits.Add(1)
			http.NotFound(w, r)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	defer front.Close()
	t.Setenv("WAYPOINT_SERVER", front.URL)

	rctx, stop := context.WithCancel(ctx)
	var out syncBuffer
	var runErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		runErr = runRunner(rctx, &cli{dir: e.dir, out: &out, err: &out}, runnerOpts{Name: "runner1", Allow: []string{dir}, MaxJobs: 1, PollWait: 0.2, NoUsageSync: true, NoPrep: true, NoAutoUpdate: true, CacheDir: t.TempDir()})
	}()
	defer func() {
		stop()
		<-done
	}()
	waitFor(t, "runner to register after transient 404", 10*time.Second, func() bool {
		rs, _ := e.svc.ListRunners(ctx, me, false)
		return len(rs) == 1
	})
	if regAttempts.Load() < 2 {
		t.Fatalf("expected register to retry after 404, got %d attempts", regAttempts.Load())
	}

	// Each 404 mode must be hit at least twice (proving the runner received the
	// 404, backed off, and polled again rather than exiting).
	for _, mode := range []int32{1, 2, 3, 4, 5, 6} {
		before := seen404.Load()
		poll404Mode.Store(mode)
		waitFor(t, fmt.Sprintf("runner to retry transient 404 mode %d", mode), 15*time.Second, func() bool {
			return seen404.Load() >= before+2
		})
		select {
		case <-done:
			t.Fatalf("runner exited on transient 404 mode %d (err=%v)\n%s", mode, runErr, out.String())
		default:
		}
		// Wait for one clean poll so exponential backoff resets to 1s before the next mode.
		prevOK := okPolls.Load()
		poll404Mode.Store(0)
		waitFor(t, fmt.Sprintf("runner to reconnect after mode %d", mode), 10*time.Second, func() bool {
			return okPolls.Load() > prevOK
		})
	}

	// Restore normal polling, inject transient proxy 404s on both /log and /finish,
	// and verify the job is NOT cancelled and still finishes with its full output.
	poll404Mode.Store(0)
	log404Once.Store(true)
	finish404Once.Store(true)
	job, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("echo recovered; sleep 0.05; echo after-log", dir)})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "runner to reconnect and finish job despite transient log/finish 404", 20*time.Second, func() bool {
		j, _ := e.svc.GetRunnerJob(ctx, me, job.ID, -1)
		return j.State == "done"
	})
	j, _ := e.svc.GetRunnerJob(ctx, me, job.ID, 0)
	if !strings.Contains(*j.Log, "recovered\n") || !strings.Contains(*j.Log, "after-log\n") {
		t.Errorf("job log lost across transient 404: %q", *j.Log)
	}
	if log404Hits.Load() != 1 || finish404Hits.Load() != 1 {
		t.Errorf("expected 1 transient log 404 and 1 finish 404, got log=%d finish=%d", log404Hits.Load(), finish404Hits.Load())
	}
	if strings.Contains(out.String(), "was removed") {
		t.Errorf("runner falsely logged removal:\n%s", out.String())
	}
	stop()
	<-done
	if runErr != nil {
		t.Errorf("shutdown err = %v", runErr)
	}
}

// WP-2227: explicit code "runner_removed" stops cleanly on its own; legacy 404
// "runner not found" stops once verified absent via GET /api/v1/runners; fatal
// poll errors (400/401/403) exit non-zero; permanent job-not-found on /log
// cancels the job and on /finish returns immediately and frees the job slot.
func TestRunnerConfirmedRemovalAndFatalExitCode(t *testing.T) {
	t.Run("explicit runner_removed code stops cleanly without GET verification", func(t *testing.T) {
		e := newEnv(t)
		_ = e.runnerUser("robin")
		dir := t.TempDir()
		ctx := context.Background()
		target, _ := url.Parse(e.url)
		proxy := httputil.NewSingleHostReverseProxy(target)

		var removed atomic.Bool
		var listCalls atomic.Int32
		front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if removed.Load() {
				switch r.URL.Path {
				case "/api/v1/runner/poll":
					// Non-legacy message + explicit code: only the code branch can match.
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"error":"gone","code":"runner_removed"}`))
					return
				case "/api/v1/runners":
					listCalls.Add(1)
				}
			}
			proxy.ServeHTTP(w, r)
		}))
		defer front.Close()
		t.Setenv("WAYPOINT_SERVER", front.URL)

		rctx, stop := context.WithCancel(ctx)
		defer stop()
		var out syncBuffer
		done := make(chan error, 1)
		go func() {
			done <- runRunner(rctx, &cli{dir: e.dir, out: &out, err: &out}, runnerOpts{Name: "box", Allow: []string{dir}, MaxJobs: 1, PollWait: 0.2, NoUsageSync: true, NoPrep: true, NoAutoUpdate: true, CacheDir: t.TempDir()})
		}()
		waitFor(t, "runner to register", 10*time.Second, func() bool {
			return strings.Contains(out.String(), "is connected")
		})
		removed.Store(true)
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("explicit runner_removed returned %v, want nil\n%s", err, out.String())
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("runner did not stop on code runner_removed:\n%s", out.String())
		}
		if listCalls.Load() != 0 {
			t.Errorf("code runner_removed unnecessarily called GET /api/v1/runners (%d times)", listCalls.Load())
		}
	})

	t.Run("legacy 404 verified absent stops cleanly", func(t *testing.T) {
		e := newEnv(t)
		_ = e.runnerUser("robin")
		dir := t.TempDir()
		ctx := context.Background()
		target, _ := url.Parse(e.url)
		proxy := httputil.NewSingleHostReverseProxy(target)

		var removed atomic.Bool
		front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if removed.Load() {
				switch r.URL.Path {
				case "/api/v1/runner/poll":
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"error":"` + core.ErrRunnerRemoved.Error() + `"}`))
					return
				case "/api/v1/runners":
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`[]`))
					return
				}
			}
			proxy.ServeHTTP(w, r)
		}))
		defer front.Close()
		t.Setenv("WAYPOINT_SERVER", front.URL)

		rctx, stop := context.WithCancel(ctx)
		defer stop()
		var out syncBuffer
		done := make(chan error, 1)
		go func() {
			done <- runRunner(rctx, &cli{dir: e.dir, out: &out, err: &out}, runnerOpts{Name: "box", Allow: []string{dir}, MaxJobs: 1, PollWait: 0.2, NoUsageSync: true, NoPrep: true, NoAutoUpdate: true, CacheDir: t.TempDir()})
		}()
		waitFor(t, "runner to register", 10*time.Second, func() bool {
			return strings.Contains(out.String(), "is connected")
		})
		removed.Store(true)
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("confirmed legacy removal returned error %v, want nil\n%s", err, out.String())
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("runner did not stop on confirmed legacy removal:\n%s", out.String())
		}
		if !strings.Contains(out.String(), "was removed") {
			t.Errorf("output = %s", out.String())
		}
	})

	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(fmt.Sprintf("fatal poll %d exits non-zero", status), func(t *testing.T) {
			e := newEnv(t)
			_ = e.runnerUser("robin")
			dir := t.TempDir()
			ctx := context.Background()
			target, _ := url.Parse(e.url)
			proxy := httputil.NewSingleHostReverseProxy(target)

			var failPoll atomic.Bool
			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if failPoll.Load() && r.URL.Path == "/api/v1/runner/poll" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(status)
					_, _ = w.Write([]byte(`{"error":"rejected"}`))
					return
				}
				proxy.ServeHTTP(w, r)
			}))
			defer front.Close()
			t.Setenv("WAYPOINT_SERVER", front.URL)

			rctx, stop := context.WithCancel(ctx)
			defer stop()
			var out syncBuffer
			done := make(chan error, 1)
			go func() {
				done <- runRunner(rctx, &cli{dir: e.dir, out: &out, err: &out}, runnerOpts{Name: "box", Allow: []string{dir}, MaxJobs: 1, PollWait: 0.2, NoUsageSync: true, NoPrep: true, NoAutoUpdate: true, CacheDir: t.TempDir()})
			}()
			waitFor(t, "runner to register", 10*time.Second, func() bool {
				return strings.Contains(out.String(), "is connected")
			})
			failPoll.Store(true)
			select {
			case err := <-done:
				if err == nil {
					t.Fatalf("fatal poll %d returned nil (exit 0), want non-nil error\n%s", status, out.String())
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("runner did not exit on fatal %d:\n%s", status, out.String())
			}
		})
	}

	t.Run("finish runner_job_not_found returns immediately and frees job slot for next job", func(t *testing.T) {
		e := newEnv(t)
		me := e.runnerUser("robin")
		dir := t.TempDir()
		ctx := context.Background()
		target, _ := url.Parse(e.url)
		proxy := httputil.NewSingleHostReverseProxy(target)

		if _, err := e.svc.RegisterRunner(ctx, me, core.RunnerRegistration{Name: "box", AllowedDirs: []string{dir}}); err != nil {
			t.Fatal(err)
		}
		j1, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("true", dir)})
		if err != nil {
			t.Fatal(err)
		}
		j2, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("echo second-ran", dir)})
		if err != nil {
			t.Fatal(err)
		}

		var j1FinishCalls atomic.Int32
		j1FinishPath := fmt.Sprintf("/api/v1/runner/jobs/%d/finish", j1.ID)
		front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == j1FinishPath {
				j1FinishCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"` + core.ErrRunnerJobNotFound.Error() + `","code":"runner_job_not_found"}`))
				return
			}
			proxy.ServeHTTP(w, r)
		}))
		defer front.Close()
		t.Setenv("WAYPOINT_SERVER", front.URL)

		rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		var out syncBuffer
		if err := runRunner(rctx, &cli{dir: e.dir, out: &out, err: &out}, runnerOpts{Name: "box", Allow: []string{dir}, MaxJobs: 1, Once: true, PollWait: 0, NoUsageSync: true, NoPrep: true, NoAutoUpdate: true, CacheDir: t.TempDir()}); err != nil {
			t.Fatalf("runRunner: %v\n%s", err, out.String())
		}
		if got := j1FinishCalls.Load(); got != 1 {
			t.Errorf("j1 finish calls = %d, want 1 (must not retry runner_job_not_found)", got)
		}
		if got2, _ := e.svc.GetRunnerJob(ctx, me, j2.ID, 0); got2.State != "done" || !strings.Contains(*got2.Log, "second-ran") {
			t.Fatalf("second job did not run on freed MaxJobs=1 slot: state=%s log=%v\n%s", got2.State, got2.Log, out.String())
		}
		if !strings.Contains(out.String(), "won't take the report") {
			t.Errorf("expected fatal report log, got:\n%s", out.String())
		}
	})

	t.Run("log runner_job_not_found cancels running job", func(t *testing.T) {
		e := newEnv(t)
		me := e.runnerUser("robin")
		dir := t.TempDir()
		ctx := context.Background()
		target, _ := url.Parse(e.url)
		proxy := httputil.NewSingleHostReverseProxy(target)

		if _, err := e.svc.RegisterRunner(ctx, me, core.RunnerRegistration{Name: "box", AllowedDirs: []string{dir}}); err != nil {
			t.Fatal(err)
		}
		j, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("echo start; sleep 30", dir)})
		if err != nil {
			t.Fatal(err)
		}
		logPath := fmt.Sprintf("/api/v1/runner/jobs/%d/log", j.ID)
		front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == logPath {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"` + core.ErrRunnerJobNotFound.Error() + `","code":"runner_job_not_found"}`))
				return
			}
			proxy.ServeHTTP(w, r)
		}))
		defer front.Close()
		t.Setenv("WAYPOINT_SERVER", front.URL)

		rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		var out syncBuffer
		start := time.Now()
		if err := runRunner(rctx, &cli{dir: e.dir, out: &out, err: &out}, runnerOpts{Name: "box", Allow: []string{dir}, MaxJobs: 1, Once: true, PollWait: 0, NoUsageSync: true, NoPrep: true, NoAutoUpdate: true, CacheDir: t.TempDir()}); err != nil {
			t.Fatalf("runRunner: %v\n%s", err, out.String())
		}
		if time.Since(start) >= 10*time.Second {
			t.Fatalf("job was not cancelled promptly on runner_job_not_found log 404")
		}
		if got, _ := e.svc.GetRunnerJob(ctx, me, j.ID, -1); got.State != "cancelled" {
			t.Errorf("job state = %s, want cancelled", got.State)
		}
	})

	// Legacy pre-WP-2227 servers return 404 {"error":"job not found"} with no
	// code field; verify both /finish and /log still recognize the literal text.
	t.Run("legacy codeless job not found on finish and log", func(t *testing.T) {
		e := newEnv(t)
		me := e.runnerUser("robin")
		dir := t.TempDir()
		ctx := context.Background()
		target, _ := url.Parse(e.url)
		proxy := httputil.NewSingleHostReverseProxy(target)

		if _, err := e.svc.RegisterRunner(ctx, me, core.RunnerRegistration{Name: "box", AllowedDirs: []string{dir}}); err != nil {
			t.Fatal(err)
		}
		jFinish, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("true", dir)})
		if err != nil {
			t.Fatal(err)
		}
		jLog, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("echo start; sleep 30", dir)})
		if err != nil {
			t.Fatal(err)
		}

		var finishCalls atomic.Int32
		finishPath := fmt.Sprintf("/api/v1/runner/jobs/%d/finish", jFinish.ID)
		logPath := fmt.Sprintf("/api/v1/runner/jobs/%d/log", jLog.ID)
		front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == finishPath {
				finishCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"job not found"}`))
				return
			}
			if r.URL.Path == logPath {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"job not found"}`))
				return
			}
			proxy.ServeHTTP(w, r)
		}))
		defer front.Close()
		t.Setenv("WAYPOINT_SERVER", front.URL)

		rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		var out syncBuffer
		if err := runRunner(rctx, &cli{dir: e.dir, out: &out, err: &out}, runnerOpts{Name: "box", Allow: []string{dir}, MaxJobs: 1, Once: true, PollWait: 0, NoUsageSync: true, NoPrep: true, NoAutoUpdate: true, CacheDir: t.TempDir()}); err != nil {
			t.Fatalf("runRunner: %v\n%s", err, out.String())
		}
		if got := finishCalls.Load(); got != 1 {
			t.Errorf("legacy finish 404 calls = %d, want 1", got)
		}
		if got, _ := e.svc.GetRunnerJob(ctx, me, jLog.ID, -1); got.State != "cancelled" {
			t.Errorf("legacy log 404 job state = %s, want cancelled", got.State)
		}
	})
}

// WP-2227 (3434.1-3434.3): persistent generic HTTP 404s on register, log
// upload, and job finish are bounded so a permanent wrong base-path or proxy
// 404 fails cleanly and frees job slots instead of looping forever.
func TestRunnerPersistentGeneric404Bounds(t *testing.T) {
	oldReg, oldLog, oldFin, oldAfter := registerRetryDelay, logRetryDelay, finishRetryDelay, notFoundGiveUpAfter
	registerRetryDelay, logRetryDelay, finishRetryDelay, notFoundGiveUpAfter = 10*time.Millisecond, 10*time.Millisecond, 10*time.Millisecond, 0
	t.Cleanup(func() {
		registerRetryDelay, logRetryDelay, finishRetryDelay, notFoundGiveUpAfter = oldReg, oldLog, oldFin, oldAfter
	})

	// 3505.1: a run of generic log 404s longer than the cap while the job is
	// still running only delays its output; once the server answers again,
	// everything written before and after the run is uploaded.
	t.Run("generic 404 run on log upload mid-job loses no output", func(t *testing.T) {
		e := newEnv(t)
		me := e.runnerUser("robin")
		dir := t.TempDir()
		ctx := context.Background()
		target, _ := url.Parse(e.url)
		proxy := httputil.NewSingleHostReverseProxy(target)

		if _, err := e.svc.RegisterRunner(ctx, me, core.RunnerRegistration{Name: "box", AllowedDirs: []string{dir}}); err != nil {
			t.Fatal(err)
		}
		j, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("echo before-run; sleep 3; echo after-run", dir)})
		if err != nil {
			t.Fatal(err)
		}

		var logAttempts atomic.Int32
		logPath := fmt.Sprintf("/api/v1/runner/jobs/%d/log", j.ID)
		front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == logPath && logAttempts.Add(1) <= int32(logNotFoundLimit+3) {
				http.NotFound(w, r)
				return
			}
			proxy.ServeHTTP(w, r)
		}))
		defer front.Close()
		t.Setenv("WAYPOINT_SERVER", front.URL)

		rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var out syncBuffer
		if err := runRunner(rctx, &cli{dir: e.dir, out: &out, err: &out}, runnerOpts{Name: "box", Allow: []string{dir}, MaxJobs: 1, Once: true, PollWait: 0, NoUsageSync: true, NoPrep: true, NoAutoUpdate: true, CacheDir: t.TempDir()}); err != nil {
			t.Fatalf("runRunner: %v\n%s", err, out.String())
		}
		got, _ := e.svc.GetRunnerJob(ctx, me, j.ID, 0)
		if got.State != "done" || got.Log == nil || !strings.Contains(*got.Log, "before-run") || !strings.Contains(*got.Log, "after-run") {
			t.Fatalf("job after a mid-job 404 run: state=%s log=%v\n%s", got.State, got.Log, out.String())
		}
		if strings.Contains(out.String(), "wasn't uploaded") {
			t.Errorf("runner gave up on the log mid-job:\n%s", out.String())
		}
	})

	t.Run("persistent generic 404 on register exits non-zero", func(t *testing.T) {
		e := newEnv(t)
		_ = e.runnerUser("robin")
		var attempts atomic.Int32
		front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/runner/register" {
				attempts.Add(1)
				http.NotFound(w, r)
				return
			}
			http.NotFound(w, r)
		}))
		defer front.Close()
		t.Setenv("WAYPOINT_SERVER", front.URL)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var out syncBuffer
		err := runRunner(ctx, &cli{dir: e.dir, out: &out, err: &out}, runnerOpts{Name: "box", MaxJobs: 1, Once: true, PollWait: 0, NoUsageSync: true, NoPrep: true, NoAutoUpdate: true, CacheDir: t.TempDir()})
		if err == nil {
			t.Fatalf("persistent register 404 returned nil, want error\n%s", out.String())
		}
		if got := attempts.Load(); got != int32(registerNotFoundLimit) {
			t.Errorf("register 404 attempts = %d, want %d", got, registerNotFoundLimit)
		}
	})

	t.Run("persistent generic 404 on log upload stops log uploads so job finishes and frees slot", func(t *testing.T) {
		e := newEnv(t)
		me := e.runnerUser("robin")
		dir := t.TempDir()
		ctx := context.Background()
		target, _ := url.Parse(e.url)
		proxy := httputil.NewSingleHostReverseProxy(target)

		if _, err := e.svc.RegisterRunner(ctx, me, core.RunnerRegistration{Name: "box", AllowedDirs: []string{dir}}); err != nil {
			t.Fatal(err)
		}
		j1, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("echo hello-log", dir)})
		if err != nil {
			t.Fatal(err)
		}
		j2, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("echo second-ran", dir)})
		if err != nil {
			t.Fatal(err)
		}

		var j1LogAttempts atomic.Int32
		j1LogPath := fmt.Sprintf("/api/v1/runner/jobs/%d/log", j1.ID)
		front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == j1LogPath {
				j1LogAttempts.Add(1)
				http.NotFound(w, r)
				return
			}
			proxy.ServeHTTP(w, r)
		}))
		defer front.Close()
		t.Setenv("WAYPOINT_SERVER", front.URL)

		rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		var out syncBuffer
		if err := runRunner(rctx, &cli{dir: e.dir, out: &out, err: &out}, runnerOpts{Name: "box", Allow: []string{dir}, MaxJobs: 1, Once: true, PollWait: 0, NoUsageSync: true, NoPrep: true, NoAutoUpdate: true, CacheDir: t.TempDir()}); err != nil {
			t.Fatalf("runRunner: %v\n%s", err, out.String())
		}
		if got := j1LogAttempts.Load(); got != int32(logNotFoundLimit) {
			t.Errorf("j1 log 404 attempts = %d, want %d", got, logNotFoundLimit)
		}
		if got1, _ := e.svc.GetRunnerJob(ctx, me, j1.ID, -1); got1.State != "done" {
			t.Fatalf("j1 state = %s, want done (must finish rather than block forever)", got1.State)
		}
		if got2, _ := e.svc.GetRunnerJob(ctx, me, j2.ID, 0); got2.State != "done" || !strings.Contains(*got2.Log, "second-ran") {
			t.Fatalf("j2 did not run on freed MaxJobs=1 slot: state=%s log=%v", got2.State, got2.Log)
		}
	})

	t.Run("persistent generic 404 on finish drops report and frees slot for next job", func(t *testing.T) {
		e := newEnv(t)
		me := e.runnerUser("robin")
		dir := t.TempDir()
		ctx := context.Background()
		target, _ := url.Parse(e.url)
		proxy := httputil.NewSingleHostReverseProxy(target)

		if _, err := e.svc.RegisterRunner(ctx, me, core.RunnerRegistration{Name: "box", AllowedDirs: []string{dir}}); err != nil {
			t.Fatal(err)
		}
		j1, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("true", dir)})
		if err != nil {
			t.Fatal(err)
		}
		j2, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("echo second-ran", dir)})
		if err != nil {
			t.Fatal(err)
		}

		var j1FinishAttempts atomic.Int32
		j1FinishPath := fmt.Sprintf("/api/v1/runner/jobs/%d/finish", j1.ID)
		front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == j1FinishPath {
				j1FinishAttempts.Add(1)
				http.NotFound(w, r)
				return
			}
			proxy.ServeHTTP(w, r)
		}))
		defer front.Close()
		t.Setenv("WAYPOINT_SERVER", front.URL)

		rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		var out syncBuffer
		if err := runRunner(rctx, &cli{dir: e.dir, out: &out, err: &out}, runnerOpts{Name: "box", Allow: []string{dir}, MaxJobs: 1, Once: true, PollWait: 0, NoUsageSync: true, NoPrep: true, NoAutoUpdate: true, CacheDir: t.TempDir()}); err != nil {
			t.Fatalf("runRunner: %v\n%s", err, out.String())
		}
		if got := j1FinishAttempts.Load(); got != int32(finishNotFoundLimit) {
			t.Errorf("j1 finish 404 attempts = %d, want %d", got, finishNotFoundLimit)
		}
		if got2, _ := e.svc.GetRunnerJob(ctx, me, j2.ID, 0); got2.State != "done" || !strings.Contains(*got2.Log, "second-ran") {
			t.Fatalf("j2 did not run on freed MaxJobs=1 slot: state=%s log=%v", got2.State, got2.Log)
		}
	})
}

// 3505.1: a run of generic 404s gives up only once it has lasted both the
// attempt cap and notFoundGiveUpAfter, and any other outcome starts it over.
func TestNotFoundRunNeedsCountAndTime(t *testing.T) {
	old := notFoundGiveUpAfter
	t.Cleanup(func() { notFoundGiveUpAfter = old })

	notFoundGiveUpAfter = time.Hour
	var r notFoundRun
	for i := range 20 {
		if r.hit(5) {
			t.Fatalf("gave up after %d quick 404s; a short run must be waited out", i+1)
		}
	}

	notFoundGiveUpAfter = 20 * time.Millisecond
	r.reset()
	for i := range 4 {
		if r.hit(5) {
			t.Fatalf("gave up after %d 404s, below the cap", i+1)
		}
	}
	time.Sleep(30 * time.Millisecond)
	if !r.hit(5) {
		t.Fatal("didn't give up once the run reached both the cap and the window")
	}
	r.reset()
	if r.hit(5) {
		t.Fatal("reset didn't start a new run")
	}
}
