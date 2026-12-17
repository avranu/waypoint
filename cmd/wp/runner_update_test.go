package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

// A runner that never goes idle still gets the new wp on disk at once, keeps
// taking jobs for a while, then drains and restarts when idle (WP-1773).
type updRunner struct {
	t   *testing.T
	p   *runnerProc
	out syncBuffer
	exe string
	now time.Time
}

func newUpdRunner(t *testing.T, e *env, serverVersion string) *updRunner {
	t.Helper()
	u := &updRunner{t: t, exe: installedWP(t), now: time.Date(2026, 11, 24, 9, 0, 0, 0, time.UTC)}
	setVersion(t, "v1.1.0")
	c := &cli{dir: e.dir, out: &u.out, err: &u.out}
	u.p = &runnerProc{c: c, opts: runnerOpts{Name: "box", MaxJobs: 3}, jobs: map[int64]*activeJob{}, freed: make(chan struct{}, 1),
		serverVersion: serverVersion, now: func() time.Time { return u.now }}
	return u
}

func (u *updRunner) busy(n int) {
	u.p.mu.Lock()
	defer u.p.mu.Unlock()
	u.p.jobs = map[int64]*activeJob{}
	for i := range n {
		u.p.jobs[int64(i+1)] = &activeJob{id: int64(i + 1), lane: laneHeavy}
	}
}

// step is one pass of the loop's update logic; with jobs running a download
// is started in the background and waited for here, so a test sees its result.
func (u *updRunner) step() (string, bool) {
	u.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	exe := u.p.updateStep(ctx)
	u.settle()
	return exe, u.p.draining
}

// settle waits for a background download to finish and collects its result.
func (u *updRunner) settle() {
	u.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for u.p.updating && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
		u.p.collectUpdate()
	}
}

func (u *updRunner) disk() string {
	b, _ := os.ReadFile(u.exe)
	return string(b)
}

// noted is the runner having installed release v at u.exe and noted it
// there since at.
func (u *updRunner) noted(v string, at time.Time) {
	u.t.Helper()
	putWP(u.t, u.exe, v)
	sum, err := fileSHA(u.exe)
	if err != nil {
		u.t.Fatal(err)
	}
	u.p.updatedTo, u.p.updatedExe, u.p.updatedSum, u.p.updatedAt = v, u.exe, sum, at
}

// countDownloads makes the runner's downloads the real one, counted.
func (u *updRunner) countDownloads() *atomic.Int32 {
	var n atomic.Int32
	u.p.downloadFn = func(ctx context.Context, want string) (string, string, error) {
		n.Add(1)
		return u.p.c.selfUpdate(ctx, want)
	}
	return &n
}

// c7016: the runner notes the digest its download was checked against, not
// what is on disk when it takes the result: another wp may have put another
// release there in between, and the runner doesn't restart on that as this
// one.
func TestRunnerNotesTheDigestItsDownloadChecked(t *testing.T) {
	e := cliServer(t, "v1.2.0", "v1.2.0", false)
	u := newUpdRunner(t, e, "v1.2.0")
	res := u.p.download(context.Background(), "v1.2.0")
	if res.err != nil || !strings.Contains(u.disk(), "wp v1.2.0") {
		t.Fatalf("download: %v, disk %q", res.err, u.disk())
	}
	putWP(t, u.exe, "v1.2.1") // another wp's, before the loop takes the result
	u.p.tookDownload(res)
	if u.p.diskStill() {
		t.Fatal("took another release on disk for the one downloaded")
	}

	res = u.p.download(context.Background(), "v1.2.0")
	u.p.tookDownload(res)
	if !u.p.diskStill() {
		t.Fatal("the download itself isn't taken as still on disk")
	}
}

func TestBusyRunnerUpdatesTheDiskOnceThenDrainsThenRestarts(t *testing.T) {
	e := cliServer(t, "v1.2.0", "v1.2.0", false)
	u := newUpdRunner(t, e, "v1.2.0")
	downloads := u.countDownloads()
	u.busy(2)

	if exe, drain := u.step(); exe != "" || drain {
		t.Fatalf("first step: restart %q drain %v", exe, drain)
	}
	if !strings.Contains(u.disk(), "wp v1.2.0") {
		t.Fatalf("the binary on disk wasn't replaced: %q", u.disk())
	}
	if !strings.Contains(u.out.String(), "Updated "+u.exe+" to wp v1.2.0; this runner restarts on it when its 2 jobs finish.") {
		t.Errorf("log:\n%s", u.out.String())
	}
	u.now = u.now.Add(runnerDrainAfter - time.Minute)
	if exe, drain := u.step(); exe != "" || drain {
		t.Fatalf("just before the limit: restart %q drain %v", exe, drain)
	}
	if lanes, free := u.p.lanesNow(); free == 0 || len(lanes) == 0 {
		t.Fatalf("before the limit it must still take jobs: %v %d", lanes, free)
	}
	u.now = u.now.Add(2 * time.Minute)
	for range 2 { // logs once
		if exe, drain := u.step(); exe != "" || !drain {
			t.Fatalf("after the limit: restart %q drain %v", exe, drain)
		}
	}
	if n := strings.Count(u.out.String(), "taking no new jobs until the 2 running finish, then restarting on wp v1.2.0"); n != 1 {
		t.Errorf("drain logged %d times:\n%s", n, u.out.String())
	}
	if lanes, free := u.p.lanesNow(); free != 0 || len(lanes) != 0 {
		t.Fatalf("draining must ask for no jobs (a heartbeat poll): %v %d", lanes, free)
	}
	u.busy(0)
	if exe, drain := u.step(); exe != u.exe || drain {
		t.Fatalf("idle: restart %q drain %v", exe, drain)
	}
	if downloads.Load() != 1 {
		t.Errorf("downloaded %d times", downloads.Load())
	}
}

func TestIdleRunnerAfterDiskUpdateRestartsWithoutDownloading(t *testing.T) {
	e := cliServer(t, "v1.2.0", "v1.2.0", false)
	u := newUpdRunner(t, e, "v1.2.0")
	downloads := u.countDownloads()
	u.busy(1)
	u.step()
	u.busy(0)
	if exe, _ := u.step(); exe != u.exe || downloads.Load() != 1 {
		t.Fatalf("restart %q after %d downloads", exe, downloads.Load())
	}
}

func TestIdleRunnerUpdatesThenRestarts(t *testing.T) {
	e := cliServer(t, "v1.2.0", "v1.2.0", false)
	u := newUpdRunner(t, e, "v1.2.0")
	if exe, drain := u.step(); exe != u.exe || drain || !strings.Contains(u.disk(), "wp v1.2.0") {
		t.Fatalf("restart %q drain %v disk %q", exe, drain, u.disk())
	}
	if !strings.Contains(u.out.String(), "Updated "+u.exe+" to wp v1.2.0.") || !strings.Contains(u.out.String(), "Restarting on wp v1.2.0 at "+u.exe) {
		t.Errorf("log:\n%s", u.out.String())
	}
}

// The server moves on while a restart on an earlier release is pending: the
// newer one is downloaded, and the wait for the restart doesn't start again
// (c6972): a busy runner releases come faster than the wait for would never
// restart.
func TestServerMovesOnAgainAfterTheDiskUpdate(t *testing.T) {
	e := cliServer(t, "v1.2.0", "v1.2.0", false)
	u := newUpdRunner(t, e, "v1.2.0")
	u.noted("v1.1.9", u.now) // an earlier release
	u.now = u.now.Add(runnerDrainAfter + time.Hour)
	u.busy(1)
	if _, drain := u.step(); !drain {
		t.Fatal("the restart pending since the earlier release must drain")
	}
	if !strings.Contains(u.disk(), "wp v1.2.0") || u.p.updatedTo != "v1.2.0" {
		t.Fatalf("no fresh update: disk %q updatedTo %q", u.disk(), u.p.updatedTo)
	}
}

func TestFailedUpdateWhileBusyDoesNotDrain(t *testing.T) {
	e := cliServer(t, "v1.2.0", "v1.2.0", true) // bad checksum
	u := newUpdRunner(t, e, "v1.2.0")
	u.busy(1)
	u.step()
	if u.disk() != "old" || !strings.Contains(u.out.String(), "Couldn't update wp") {
		t.Fatalf("disk %q log:\n%s", u.disk(), u.out.String())
	}
	u.now = u.now.Add(runnerDrainAfter + time.Hour)
	if exe, drain := u.step(); exe != "" || drain {
		t.Fatalf("after a failure: restart %q drain %v", exe, drain)
	}
	if n := strings.Count(u.out.String(), "Couldn't update wp"); n != 1 {
		t.Fatalf("retried within 6h (%d tries):\n%s", n, u.out.String())
	}
	if lanes, free := u.p.lanesNow(); free == 0 || len(lanes) == 0 {
		t.Fatal("a runner whose update failed must keep taking jobs")
	}
	u.now = u.now.Add(6 * time.Hour)
	u.step()
	if n := strings.Count(u.out.String(), "Couldn't update wp"); n != 2 {
		t.Fatalf("no retry after 6h (%d tries):\n%s", n, u.out.String())
	}
}

func TestNoUpdateOptionsKeepTheRunnerAsIs(t *testing.T) {
	e := cliServer(t, "v1.2.0", "v1.2.0", false)
	for name, opts := range map[string]runnerOpts{"--no-auto-update": {NoAutoUpdate: true}, "--once": {Once: true}} {
		u := newUpdRunner(t, e, "v1.2.0")
		u.p.opts = opts
		u.busy(1)
		u.now = u.now.Add(time.Hour)
		if exe, drain := u.step(); exe != "" || drain || u.disk() != "old" {
			t.Errorf("%s: restart %q drain %v disk %q", name, exe, drain, u.disk())
		}
	}
}

// The loop must not stop polling (and applying cancels) while a busy runner
// downloads: updateStep returns at once and a later pass collects the result.
func TestBusyDownloadDoesNotBlockTheLoop(t *testing.T) {
	e := cliServer(t, "v1.2.0", "v1.2.0", false)
	u := newUpdRunner(t, e, "v1.2.0")
	release := make(chan struct{})
	var calls atomic.Int32
	u.p.downloadFn = func(ctx context.Context, want string) (string, string, error) {
		calls.Add(1)
		<-release
		return want, u.exe, nil
	}
	u.busy(1)
	done := make(chan string, 1)
	go func() { done <- u.p.updateStep(context.Background()) }()
	select {
	case exe := <-done:
		if exe != "" {
			t.Fatalf("restart %q", exe)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("updateStep waited for the download")
	}
	for range 3 { // more passes while it downloads: no second download
		if exe := u.p.updateStep(context.Background()); exe != "" {
			t.Fatalf("restart %q while downloading", exe)
		}
	}
	if u.p.updatedTo != "" {
		t.Fatal("recorded the update before it finished")
	}
	close(release)
	waitFor(t, "the result to be collected", 5*time.Second, func() bool {
		u.p.updateStep(context.Background())
		return u.p.updatedTo == "v1.2.0"
	})
	if calls.Load() != 1 || u.p.updatedExe != u.exe || !strings.Contains(u.out.String(), "this runner restarts on it when its 1 job finishes.") {
		t.Fatalf("downloads %d, exe %q, log:\n%s", calls.Load(), u.p.updatedExe, u.out.String())
	}
}

// wp follows the server down too (a rollback).
func TestRunnerFollowsAnOlderServer(t *testing.T) {
	e := cliServer(t, "v1.0.0", "v1.0.0", false)
	u := newUpdRunner(t, e, "v1.0.0") // the runner's wp is v1.1.0
	if exe, _ := u.step(); exe != u.exe || !strings.Contains(u.disk(), "wp v1.0.0") {
		t.Fatalf("restart %q disk %q", exe, u.disk())
	}
}

// Through the real loop: a runner that always has a job still gets the new
// binary at once, drains after the wait (polling with no lanes), and
// restarts once the job ends.
func TestRunLoopUpdatesDrainsAndRestarts(t *testing.T) {
	e := cliServer(t, "v1.2.0", "v1.2.0", false)
	me := e.runnerUser("robin")
	exe := installedWP(t)
	setVersion(t, "v1.1.0")
	dir := t.TempDir()
	flag := filepath.Join(dir, "release")
	ctx := context.Background()

	oldMeter := newLoadMeterFn
	newLoadMeterFn = func() loadMeter { return fixedMeter(calmSample()) }
	t.Cleanup(func() { newLoadMeterFn = oldMeter })

	var offset atomic.Int64
	oldClock := runnerClock
	runnerClock = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
	t.Cleanup(func() { runnerClock = oldClock })

	var mu sync.Mutex
	var polls []map[string]any
	target, _ := url.Parse(e.url)
	proxy := httputil.NewSingleHostReverseProxy(target)
	// The runner hears of the new release only once its job is running.
	started := filepath.Join(dir, "started")
	proxy.ModifyResponse = func(res *http.Response) error {
		if p := res.Request.URL.Path; p != "/api/v1/runner/poll" && p != "/api/v1/runner/register" {
			return nil
		}
		if _, err := os.Stat(started); err == nil {
			return nil
		}
		b, _ := io.ReadAll(res.Body)
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			m["server_version"] = ""
			b, _ = json.Marshal(m)
		}
		res.Body = io.NopCloser(bytes.NewReader(b))
		res.ContentLength, res.Header["Content-Length"] = int64(len(b)), []string{strconv.Itoa(len(b))}
		return nil
	}
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/runner/poll" {
			b, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(b))
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			mu.Lock()
			polls = append(polls, m)
			mu.Unlock()
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	t.Setenv("WAYPOINT_SERVER", front.URL)

	if _, err := e.svc.RegisterRunner(ctx, me, core.RunnerRegistration{Name: "box", AllowedDirs: []string{dir}}); err != nil {
		t.Fatal(err)
	}
	shellPIDFile := filepath.Join(dir, "shell.pid")
	if _, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("echo $$ > "+shellPIDFile+"; touch "+started+"; while [ -d "+dir+" ] && [ ! -f "+flag+" ]; do sleep 0.1; done", dir)}); err != nil {
		t.Fatal(err)
	}
	rctx, cancel := context.WithCancel(ctx)
	var out syncBuffer
	defer func() {
		if t.Failed() {
			t.Logf("runner log:\n%s", out.String())
		}
	}()
	c := &cli{dir: e.dir, out: &out, err: &out}
	done := make(chan error, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		done <- runRunner(rctx, c, runnerOpts{Name: "box", Allow: []string{dir}, MaxJobs: 3, PollWait: -1, NoUsageSync: true})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-exited:
		case <-time.After(15 * time.Second):
			t.Errorf("runner did not stop during cleanup\n%s", out.String())
		}
		if b, err := os.ReadFile(shellPIDFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
				deadline := time.Now().Add(5 * time.Second)
				for slotPidRunning(pid) && time.Now().Before(deadline) {
					time.Sleep(25 * time.Millisecond)
				}
				if slotPidRunning(pid) {
					if p, err := os.FindProcess(pid); err == nil {
						_ = p.Kill()
					}
					t.Errorf("child shell pid %d still running after cleanup", pid)
				}
			}
		}
	})
	waitFor(t, "the binary to be replaced with the job running", 30*time.Second, func() bool {
		b, _ := os.ReadFile(exe)
		return strings.Contains(string(b), "wp v1.2.0")
	})
	select {
	case err := <-done:
		t.Fatalf("restarted with a job running: %v\n%s", err, out.String())
	default:
	}
	waitFor(t, "the loop to note the update", 30*time.Second, func() bool {
		return strings.Contains(out.String(), "this runner restarts on it when its 1 job finishes.")
	})
	offset.Store(int64(runnerDrainAfter + time.Minute))
	defer func() {
		if t.Failed() {
			mu.Lock()
			t.Logf("last polls: %v\nlog:\n%s", polls[max(len(polls)-3, 0):], out.String())
			mu.Unlock()
		}
	}()
	waitFor(t, "a heartbeat poll with no lanes while a job runs", 30*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, m := range polls[len(polls)-1:] {
			running, _ := m["running"].([]any)
			lanes, _ := m["lanes"].([]any)
			return len(running) > 0 && len(lanes) == 0 && m["free"] == float64(0)
		}
		return false
	})
	if err := os.WriteFile(flag, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		var re *restartError
		if !errors.As(err, &re) || re.exe != exe {
			t.Fatalf("ended with %v\n%s", err, out.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("no restart after the job ended\n%s", out.String())
	}
}

// WP-2413: Cancelling a runner's context while a polling shell loop job (like
// TestRunLoopUpdatesDrainsAndRestarts's `while [ ! -f flag ]`) is running must
// terminate the child shell process even when the release flag is never written.
// That cancel is what TestRunLoopUpdatesDrainsAndRestarts's cleanup does when
// the test fails or times out before writing its flag.
func TestRunLoopCleansUpShellJobOnEarlyCancel(t *testing.T) {
	e := newEnv(t)
	me := e.runnerUser("robin")
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	flag := filepath.Join(dir, "never-created")
	ctx := context.Background()

	if _, err := e.svc.RegisterRunner(ctx, me, core.RunnerRegistration{Name: "box", AllowedDirs: []string{dir}}); err != nil {
		t.Fatal(err)
	}
	job, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{
		Kind:  core.JobCommand,
		Input: cmdJobInput("echo $$ > "+pidFile+"; while [ -d "+dir+" ] && [ ! -f "+flag+" ]; do sleep 0.1; done", dir),
	})
	if err != nil {
		t.Fatal(err)
	}

	rctx, cancel := context.WithCancel(ctx)
	var out syncBuffer
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		_ = runRunner(rctx, &cli{dir: e.dir, out: &out, err: &out}, runnerOpts{
			Name: "box", Allow: []string{dir}, MaxJobs: 1, PollWait: -1,
			NoUsageSync: true, NoPrep: true, NoAutoUpdate: true, CacheDir: t.TempDir(),
		})
	}()
	var childPID int
	t.Cleanup(func() {
		cancel()
		select {
		case <-exited:
		case <-time.After(15 * time.Second):
			t.Errorf("runner did not stop during cleanup\n%s", out.String())
		}
		if childPID > 0 && slotPidRunning(childPID) {
			if p, err := os.FindProcess(childPID); err == nil {
				_ = p.Kill()
			}
		}
	})

	t.Cleanup(func() {
		if t.Failed() {
			j, _ := e.svc.GetRunnerJob(ctx, me, job.ID, 0)
			log := ""
			if j.Log != nil {
				log = *j.Log
			}
			t.Logf("runner output:\n%s\njob %s %q:\n%s", out.String(), j.State, j.Error, log)
		}
	})
	waitFor(t, "shell loop child to write its pid", 15*time.Second, func() bool {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || pid <= 0 {
			return false
		}
		childPID = pid
		return true
	})

	// Simulate early failure/timeout: cancel the runner without writing flag.
	cancel()
	select {
	case <-exited:
	case <-time.After(15 * time.Second):
		t.Fatalf("runner did not stop after cancel\n%s", out.String())
	}

	waitFor(t, "shell loop child to exit after runner cancel", 5*time.Second, func() bool {
		return !slotPidRunning(childPID)
	})
}

// record is the shared state file's update record, as another wp would read it.
func (u *updRunner) record() *updateCheck {
	u.t.Helper()
	c, err := newCLI(io.Discard, io.Discard)
	if err != nil {
		u.t.Fatal(err)
	}
	return c.state.Update
}

// The newer binary on disk is used even when the download for a still newer
// release fails (1642.1): the runner restarts on what it has.
func TestFailedFollowUpDownloadStillRestartsOnTheBinaryOnDisk(t *testing.T) {
	e := cliServer(t, "v1.3.0", "v1.3.0", false)
	u := newUpdRunner(t, e, "v1.3.0")
	u.noted("v1.2.0", u.now) // installed earlier
	u.p.downloadFn = func(ctx context.Context, want string) (string, string, error) {
		return "", "", errors.New("no route")
	}
	u.busy(1)
	if exe, drain := u.step(); exe != "" || drain {
		t.Fatalf("busy: restart %q drain %v", exe, drain)
	}
	if !strings.Contains(u.out.String(), "Couldn't update wp") {
		t.Fatalf("log:\n%s", u.out.String())
	}
	// Failed try inside the backoff: no new download, but v1.2.0 is on disk.
	u.p.downloadFn = func(context.Context, string) (string, string, error) {
		t.Error("downloaded again inside the backoff")
		return "", "", errors.New("again")
	}
	u.now = u.now.Add(runnerDrainAfter + time.Minute)
	if exe, drain := u.step(); exe != "" || !drain {
		t.Fatalf("after the limit: restart %q drain %v", exe, drain)
	}
	if !strings.Contains(u.out.String(), "restarting on wp v1.2.0") || strings.Contains(u.out.String(), "wp v1.3.0 since") {
		t.Errorf("the drain line must name the version on disk:\n%s", u.out.String())
	}
	u.busy(0)
	if exe, _ := u.step(); exe != u.exe {
		t.Fatalf("idle: restart %q", exe)
	}
	if !strings.Contains(u.out.String(), "Restarting on wp v1.2.0 at "+u.exe) {
		t.Errorf("log:\n%s", u.out.String())
	}
}

// Idle, the failed follow-up download is followed at once, in the same pass,
// by the restart: no poll in between may take a job onto this process
// (1788.1).
func TestIdleFailedFollowUpDownloadThenRestartsOnDisk(t *testing.T) {
	e := cliServer(t, "v1.3.0", "v1.3.0", false)
	u := newUpdRunner(t, e, "v1.3.0")
	u.noted("v1.2.0", u.now)
	u.p.downloadFn = func(context.Context, string) (string, string, error) { return "", "", errors.New("no route") }
	if exe, drain := u.step(); exe != u.exe || drain {
		t.Fatalf("the failed pass: restart %q drain %v", exe, drain)
	}
	if !strings.Contains(u.out.String(), "Couldn't update wp") {
		t.Errorf("log:\n%s", u.out.String())
	}
}

// A download that finishes after the server moved on is followed by another.
func TestDownloadThatFinishesAfterTheServerMovedOnIsFollowedByAnother(t *testing.T) {
	e := cliServer(t, "v1.2.0", "v1.2.0", false)
	u := newUpdRunner(t, e, "v1.2.0")
	release := make(chan struct{})
	var wants []string
	var mu sync.Mutex
	u.p.downloadFn = func(ctx context.Context, want string) (string, string, error) {
		mu.Lock()
		wants = append(wants, want)
		first := len(wants) == 1
		mu.Unlock()
		if first {
			<-release
		}
		return want, u.exe, nil
	}
	u.busy(1)
	u.p.updateStep(context.Background())
	u.p.serverVersion = "v1.3.0" // the server moves on mid-download
	close(release)
	waitFor(t, "the second download", 5*time.Second, func() bool {
		u.p.updateStep(context.Background())
		mu.Lock()
		defer mu.Unlock()
		return len(wants) == 2
	})
	if wants[1] != "v1.3.0" {
		t.Fatalf("downloads %v", wants)
	}
}

func TestInterruptedIdleDownloadIsNoFailureAndReleasesTheClaim(t *testing.T) {
	e := cliServer(t, "v1.2.0", "v1.2.0", false)
	u := newUpdRunner(t, e, "v1.2.0")
	ctx, cancel := context.WithCancel(context.Background())
	u.p.downloadFn = func(ctx context.Context, want string) (string, string, error) {
		if rec := u.record(); rec == nil || rec.Result != "started" {
			t.Errorf("no claim during the download: %+v", rec)
		}
		cancel() // the runner is stopping
		return "", "", context.Canceled
	}
	if exe := u.p.updateStep(ctx); exe != "" {
		t.Fatalf("restart %q", exe)
	}
	if strings.Contains(u.out.String(), "Couldn't update") || strings.Contains(u.out.String(), "6 hours") {
		t.Errorf("an interrupted download was reported as a failure:\n%s", u.out.String())
	}
	if rec := u.record(); rec != nil {
		t.Errorf("the record = %+v, want the claim released", rec)
	}
}

func TestIdleDownloadFailureIsLoggedAndRecorded(t *testing.T) {
	e := cliServer(t, "v1.2.0", "v1.2.0", false)
	u := newUpdRunner(t, e, "v1.2.0")
	u.p.downloadFn = func(context.Context, string) (string, string, error) { return "", "", errors.New("bad checksum") }
	if exe := u.p.updateStep(context.Background()); exe != "" {
		t.Fatalf("restart %q", exe)
	}
	if !strings.Contains(u.out.String(), "Couldn't update wp: bad checksum. Carrying on with v1.1.0; trying again in 6 hours.") {
		t.Errorf("log:\n%s", u.out.String())
	}
	if rec := u.record(); rec == nil || rec.Server != "v1.2.0" || rec.Result != "failed: bad checksum" {
		t.Errorf("record = %+v", rec)
	}
}

func TestIdleDownloadSuccessIsRecorded(t *testing.T) {
	e := cliServer(t, "v1.2.0", "v1.2.0", false)
	u := newUpdRunner(t, e, "v1.2.0")
	if exe := u.p.updateStep(context.Background()); exe != u.exe {
		t.Fatalf("restart %q", exe)
	}
	if rec := u.record(); rec == nil || rec.Result != "updated from v1.1.0 to v1.2.0" {
		t.Errorf("record = %+v", rec)
	}
}

// A runner that stops while a busy download runs leaves no claim that would
// keep every wp command from updating for 6 hours.
func TestStoppingDuringABusyDownloadReleasesTheClaim(t *testing.T) {
	e := cliServer(t, "v1.2.0", "v1.2.0", false)
	u := newUpdRunner(t, e, "v1.2.0")
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	u.p.downloadFn = func(ctx context.Context, want string) (string, string, error) {
		close(started)
		<-ctx.Done()
		return "", "", ctx.Err()
	}
	u.busy(1)
	u.p.updateStep(ctx)
	<-started
	if rec := u.record(); rec == nil || rec.Result != "started" {
		t.Fatalf("no claim: %+v", rec)
	}
	cancel()
	u.p.stopUpdate()
	if rec := u.record(); rec != nil {
		t.Errorf("record = %+v, want the claim released", rec)
	}
	if strings.Contains(u.out.String(), "Couldn't update") {
		t.Errorf("log:\n%s", u.out.String())
	}
}

func TestReleaseUpdateClaimLeavesOtherRecordsAlone(t *testing.T) {
	cliServer(t, "v1.2.0", "v1.2.0", false)
	c, _ := newCLI(io.Discard, io.Discard)
	for name, rec := range map[string]*updateCheck{
		"another version": {Server: "v1.3.0", Result: "started"},
		"a result":        {Server: "v1.2.0", Result: "failed: x"},
	} {
		c.recordUpdate(rec.Server, rec.Result, true)
		c.releaseUpdateClaim("v1.2.0")
		if c.state.Update == nil {
			t.Errorf("%s: released", name)
		}
	}
	c.recordUpdate("v1.2.0", "started", true)
	c.releaseUpdateClaim("v1.2.0")
	if c.state.Update != nil {
		t.Errorf("claim kept: %+v", c.state.Update)
	}
}

func TestCollectUpdateWithNoJobsNamesNoJobCount(t *testing.T) {
	e := cliServer(t, "v1.2.0", "v1.2.0", false)
	u := newUpdRunner(t, e, "v1.2.0")
	u.p.updating = true
	u.p.updateDone = make(chan updateResult, 1)
	u.p.updateDone <- updateResult{sv: "v1.2.0", got: "v1.2.0", exe: u.exe}
	u.p.collectUpdate()
	out := u.out.String()
	if strings.Contains(out, "0 jobs") || !strings.Contains(out, "Updated "+u.exe+" to wp v1.2.0.") {
		t.Errorf("log:\n%s", out)
	}
}

func TestUpdateAllowed(t *testing.T) {
	for _, tc := range []struct {
		name          string
		local, server string
		opts          runnerOpts
		env           string
		want          bool
	}{
		{"a newer release", "v1.1.0", "v1.2.0", runnerOpts{}, "", true},
		{"an older release", "v1.1.0", "v1.0.0", runnerOpts{}, "", true},
		{"equal versions", "v1.1.0", "v1.1.0", runnerOpts{}, "", false},
		{"dev build", "dev", "v1.2.0", runnerOpts{}, "", false},
		{"dirty build", "v1.1.0-dirty", "v1.2.0", runnerOpts{}, "", false},
		{"between tags", "v1.1.0-3-gabc1234", "v1.2.0", runnerOpts{}, "", false},
		{"no server version", "v1.1.0", "", runnerOpts{}, "", false},
		{"a dev server", "v1.1.0", "dev", runnerOpts{}, "", false},
		{"a non-release server", "v1.1.0", "v1.2.0-1-gabc1234", runnerOpts{}, "", false},
		{"--no-auto-update", "v1.1.0", "v1.2.0", runnerOpts{NoAutoUpdate: true}, "", false},
		{"--once", "v1.1.0", "v1.2.0", runnerOpts{Once: true}, "", false},
		{"WAYPOINT_NO_AUTO_UPDATE", "v1.1.0", "v1.2.0", runnerOpts{}, "1", false},
		{"WAYPOINT_NO_AUTO_UPDATE=0", "v1.1.0", "v1.2.0", runnerOpts{}, "0", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setVersion(t, tc.local)
			t.Setenv("WAYPOINT_NO_AUTO_UPDATE", tc.env)
			p := &runnerProc{opts: tc.opts, serverVersion: tc.server}
			if got := p.updateAllowed(); got != tc.want {
				t.Fatalf("updateAllowed = %v, want %v", got, tc.want)
			}
		})
	}
}

// WP-2415: a runner draining for a routine same-major forward upgrade while a
// long-running agent job blocks restart keeps the light lane (audits/reviews)
// open until the agent job finishes, then closes every lane and restarts once
// in-flight light jobs finish.
func TestDrainingWithAgentJobKeepsLightLaneOpenThenClosesOnAgentFinish(t *testing.T) {
	e := cliServer(t, "v0.189.0", "v0.189.0", false)
	u := newUpdRunner(t, e, "v0.189.0")
	setVersion(t, "v0.188.2")
	u.p.gov = newGovernor(3, nil)
	u.p.gov.lightMax = lightSlots
	u.p.gov.observe(calmSample(), u.now, 0)

	// One long-running agent job in flight.
	u.p.jobs[1] = &activeJob{id: 1, lane: laneAgent}

	if exe, drain := u.step(); exe != "" || drain {
		t.Fatalf("initial update step: restart %q drain %v", exe, drain)
	}
	u.now = u.now.Add(runnerDrainAfter + time.Minute)
	for range 2 { // logs once
		if exe, drain := u.step(); exe != "" || !drain {
			t.Fatalf("after drain wait: restart %q drain %v", exe, drain)
		}
	}
	if n := strings.Count(u.out.String(), "taking only light audits and reviews while 1 agent job finishes, then restarting on wp v0.189.0"); n != 1 {
		t.Errorf("light-open drain logged %d times:\n%s", n, u.out.String())
	}

	// Only laneLight stays open; heavy, agent, gateway, request, message are closed.
	lanes, free := u.p.lanesNow()
	if !slices.Equal(lanes, []string{laneLight}) || free != lightSlots {
		t.Fatalf("draining with agent job: lanes=%v free=%d, want [%s] %d", lanes, free, laneLight, lightSlots)
	}

	// Taking light jobs reduces free slots and caps at lightSlots.
	u.p.jobs[2] = &activeJob{id: 2, lane: laneLight}
	u.p.jobs[3] = &activeJob{id: 3, lane: laneLight}
	if lanes, free := u.p.lanesNow(); !slices.Equal(lanes, []string{laneLight}) || free != 1 {
		t.Fatalf("with 2 light jobs: lanes=%v free=%d, want [%s] 1", lanes, free, laneLight)
	}
	u.p.jobs[4] = &activeJob{id: 4, lane: laneLight}
	if lanes, free := u.p.lanesNow(); len(lanes) != 0 || free != 0 {
		t.Fatalf("at light cap (3/3): lanes=%v free=%d, want [] 0", lanes, free)
	}
	delete(u.p.jobs, 4)

	// Memory pressure still closes the light lane during drain.
	lowMem := calmSample()
	lowMem.MemFree = 0.05
	u.p.gov.observe(lowMem, u.now, 0)
	if lanes, free := u.p.lanesNow(); len(lanes) != 0 || free != 0 {
		t.Fatalf("under memory pressure: lanes=%v free=%d, want [] 0", lanes, free)
	}
	u.p.gov.observe(calmSample(), u.now, 0)
	if lanes, free := u.p.lanesNow(); !slices.Equal(lanes, []string{laneLight}) || free != 1 {
		t.Fatalf("after memory recovery: lanes=%v free=%d, want [%s] 1", lanes, free, laneLight)
	}

	// Once the blocking agent job finishes, the light lane closes immediately
	// even while in-flight light jobs are still finishing.
	delete(u.p.jobs, 1)
	if exe, drain := u.step(); exe != "" || !drain {
		t.Fatalf("after agent job finished with 2 light jobs left: restart %q drain %v", exe, drain)
	}
	if lanes, free := u.p.lanesNow(); len(lanes) != 0 || free != 0 {
		t.Fatalf("after agent job finished: lanes=%v free=%d, want [] 0", lanes, free)
	}
	if n := strings.Count(u.out.String(), "taking no new jobs until the 2 running finish, then restarting on wp v0.189.0"); n != 1 {
		t.Errorf("full drain transition logged %d times:\n%s", n, u.out.String())
	}

	// Once the remaining light jobs finish, the runner restarts promptly.
	delete(u.p.jobs, 2)
	delete(u.p.jobs, 3)
	if exe, drain := u.step(); exe != u.exe || drain {
		t.Fatalf("once idle: restart %q drain %v, want %q false", exe, drain, u.exe)
	}
}

// WP-2415: a drain is routine only for a forward move inside one major version.
func TestRoutineRollingUpdate(t *testing.T) {
	for _, tc := range []struct {
		from, to string
		want     bool
	}{
		{"v0.188.2", "v0.189.0", true},
		{"v0.188.2", "v0.188.3", true},
		{"v1.1.0", "v1.2.0", true},
		{"v0.189.0", "v0.189.0", false},
		{"v0.189.0", "v0.188.2", false},
		{"v0.189.0", "v1.0.0", false},
		{"v1.9.0", "v2.0.0", false},
		{"dev", "v0.189.0", false},
		{"v0.188.2-dirty", "v0.189.0", false},
		{"v0.188.2-3-gabc123", "v0.189.0", false},
		{"v0.188.2", "v0.189.0-3-gabc1234", false},
		{"v0.188.2", "v0.189.0-dirty", false},
		{"v0.188.2", "dev", false},
		{"v0.188.2", "", false},
		{"", "v0.189.0", false},
	} {
		if got := routineRollingUpdate(tc.from, tc.to); got != tc.want {
			t.Errorf("routineRollingUpdate(%q, %q) = %v, want %v", tc.from, tc.to, got, tc.want)
		}
	}
}

// WP-2415: a draining runner whose light slots are all busy still tells the
// server it keeps the light lane open (its lanes are empty then), unless a
// non-routine release or memory closes the lane.
func TestDrainingPollSendsLightClaimAtCeiling(t *testing.T) {
	e := cliServer(t, "v0.189.0", "v0.189.0", false)
	u := newUpdRunner(t, e, "v0.189.0")
	setVersion(t, "v0.188.2")
	u.p.gov = newGovernor(3, nil)
	u.p.gov.lightMax = lightSlots
	u.p.gov.observe(calmSample(), u.now, 0)
	u.p.jobs[1] = &activeJob{id: 1, lane: laneAgent}
	u.step()
	u.now = u.now.Add(runnerDrainAfter + time.Minute)
	u.step()
	for i := int64(2); i < 2+lightSlots; i++ {
		u.p.jobs[i] = &activeJob{id: i, lane: laneLight}
	}
	lanes, free := u.p.lanesNow()
	if len(lanes) != 0 || free != 0 {
		t.Fatalf("at the light ceiling: lanes=%v free=%d, want none", lanes, free)
	}
	var mu sync.Mutex
	var sent map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		mu.Lock()
		sent, _ = m["capacity"].(map[string]any)
		mu.Unlock()
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	claim := func() bool {
		if _, err := u.p.poll(context.Background(), free, lanes); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		if sent["draining_for"] != "v0.189.0" {
			t.Fatalf("capacity sent = %v, want draining_for v0.189.0", sent)
		}
		return sent["draining_light"] == true
	}
	if !claim() {
		t.Fatal("light lane open but full: the poll doesn't say so, so the server reports a full drain")
	}
	lowMem := calmSample()
	lowMem.MemFree = 0.05
	u.p.gov.observe(lowMem, u.now, 0)
	if claim() {
		t.Fatal("memory stops the light lane: the poll still says it is open")
	}
	u.p.gov.observe(calmSample(), u.now, 0)
	if !claim() {
		t.Fatal("memory recovered: the poll doesn't say the light lane is open again")
	}
	// Every other way the lane closes at the ceiling sends no claim either,
	// so the server never counts the runner as taking reviews it won't claim.
	for _, sv := range []string{"v1.0.0", "v0.188.1"} {
		u.p.serverVersion = sv
		if claim() {
			t.Fatalf("server moved to %s mid-drain: the poll still says the light lane is open", sv)
		}
	}
	u.p.serverVersion = "v0.189.0"
	delete(u.p.jobs, 1)
	if claim() {
		t.Fatal("the last agent job ended: the poll still says the light lane is open")
	}
}

// WP-2415: wp runner status reads draining_light and tells a light-open
// drain from a full one.
func TestRunnerStatusShowsLightOpenDrain(t *testing.T) {
	e := cliServer(t, "v0.189.0", "v0.189.0", false)
	me := e.runnerUser("robin")
	ctx := context.Background()
	box, err := e.svc.RegisterRunner(ctx, me, core.RunnerRegistration{Name: "box", Version: "v0.188.2"})
	if err != nil {
		t.Fatal(err)
	}
	zero, wait := 0, 0.0
	status := func(light bool) string {
		t.Helper()
		if _, err := e.svc.RunnerPoll(ctx, me, core.RunnerPoll{Runner: box.ID, Free: &zero, Lanes: []string{}, Wait: &wait, Capacity: &core.RunnerCapacity{
			Level: "calm", Max: 3, Limit: 3, MaxLight: 3, Light: 3, MaxAgents: 3, Agents: 1,
			DrainingFor: "v0.189.0", DrainingLight: light,
		}}); err != nil {
			t.Fatal(err)
		}
		out, _ := e.run("runner", "status")
		return out
	}
	if out := status(true); !strings.Contains(out, "draining: waiting to restart on wp v0.189.0 (taking only light audits/reviews until agent jobs finish)") {
		t.Errorf("light-open drain not shown:\n%s", out)
	}
	if out := status(false); !strings.Contains(out, "draining: waiting to restart on wp v0.189.0 (taking no new jobs)") || strings.Contains(out, "only light") {
		t.Errorf("full drain not shown:\n%s", out)
	}
}

// WP-2415: rollbacks/downgrades, breaking major-version jumps, mid-drain
// escalations to a breaking release, and light-only drains close every lane
// immediately so restart is never delayed or livelocked.
func TestDrainingClosesLightLaneForRollbacksMajorJumpsAndLightOnly(t *testing.T) {
	t.Run("rollback closes light lane even with agent running", func(t *testing.T) {
		e := cliServer(t, "v0.188.2", "v0.188.2", false)
		u := newUpdRunner(t, e, "v0.188.2")
		setVersion(t, "v0.189.0")
		u.p.jobs[1] = &activeJob{id: 1, lane: laneAgent}
		u.step()
		u.now = u.now.Add(runnerDrainAfter + time.Minute)
		if exe, drain := u.step(); exe != "" || !drain {
			t.Fatalf("rollback drain: restart %q drain %v", exe, drain)
		}
		if lanes, free := u.p.lanesNow(); len(lanes) != 0 || free != 0 {
			t.Fatalf("rollback must close every lane: lanes=%v free=%d", lanes, free)
		}
	})

	t.Run("major version jump closes light lane even with agent running", func(t *testing.T) {
		for _, tc := range []struct{ from, to string }{
			{"v0.189.0", "v1.0.0"},
			{"v1.2.0", "v2.0.0"},
		} {
			e := cliServer(t, tc.to, tc.to, false)
			u := newUpdRunner(t, e, tc.to)
			setVersion(t, tc.from)
			u.p.jobs[1] = &activeJob{id: 1, lane: laneAgent}
			u.step()
			u.now = u.now.Add(runnerDrainAfter + time.Minute)
			if exe, drain := u.step(); exe != "" || !drain {
				t.Fatalf("%s->%s: restart %q drain %v", tc.from, tc.to, exe, drain)
			}
			if lanes, free := u.p.lanesNow(); len(lanes) != 0 || free != 0 {
				t.Fatalf("%s->%s must close every lane: lanes=%v free=%d", tc.from, tc.to, lanes, free)
			}
		}
	})

	t.Run("mid-drain server escalation to major jump closes light lane", func(t *testing.T) {
		e := cliServer(t, "v2.0.0", "v2.0.0", false)
		u := newUpdRunner(t, e, "v1.2.0")
		setVersion(t, "v1.1.0")
		u.noted("v1.2.0", u.now.Add(-runnerDrainAfter-time.Minute))
		u.p.jobs[1] = &activeJob{id: 1, lane: laneAgent}
		if exe, drain := u.step(); exe != "" || !drain {
			t.Fatalf("initial routine drain: restart %q drain %v", exe, drain)
		}
		if lanes, _ := u.p.lanesNow(); !slices.Equal(lanes, []string{laneLight}) {
			t.Fatalf("routine drain should open light lane, got %v", lanes)
		}
		// Server jumps to v2.0.0 while download is blocked/in flight.
		u.p.serverVersion = "v2.0.0"
		if lanes, free := u.p.lanesNow(); len(lanes) != 0 || free != 0 {
			t.Fatalf("major jump mid-drain must immediately close light lane: lanes=%v free=%d", lanes, free)
		}
	})

	t.Run("light-only drain closes light lane to prevent restart livelock", func(t *testing.T) {
		e := cliServer(t, "v0.189.0", "v0.189.0", false)
		u := newUpdRunner(t, e, "v0.189.0")
		setVersion(t, "v0.188.2")
		u.p.jobs[1] = &activeJob{id: 1, lane: laneLight}
		u.step()
		u.now = u.now.Add(runnerDrainAfter + time.Minute)
		if exe, drain := u.step(); exe != "" || !drain {
			t.Fatalf("light-only drain: restart %q drain %v", exe, drain)
		}
		if lanes, free := u.p.lanesNow(); len(lanes) != 0 || free != 0 {
			t.Fatalf("light-only drain must close light lane: lanes=%v free=%d", lanes, free)
		}
	})
}

// WP-2415 end-to-end: through the real runRunner loop, a runner draining for a
// routine upgrade (v0.188.2 -> v0.189.0) while waiting on a long-running agent
// job keeps claiming and completing light review jobs, refuses queued heavy
// jobs, and restarts promptly once the agent job finishes.
func TestRunLoopDrainingAgentAcceptsLightReviewThenRestarts(t *testing.T) {
	e := cliServer(t, "v0.189.0", "v0.189.0", false)
	me := e.runnerUser("robin")
	exe := installedWP(t)
	setVersion(t, "v0.188.2")
	dir := t.TempDir()
	agentStarted := filepath.Join(dir, "agent-started")
	agentRelease := filepath.Join(dir, "agent-release")

	// Fake claude CLI: agent jobs block until agentRelease exists; read-only
	// review jobs (--permission-mode dontAsk) finish immediately.
	fakeCLI(t, "claude", `#!/bin/sh
case "$*" in
  *dontAsk*)
    echo '{"type":"result","subtype":"success","result":"Review looks good.","structured_output":{"verdict":"ok"}}'
    exit 0
    ;;
esac
touch "$AGENT_STARTED"
while [ ! -f "$AGENT_RELEASE" ]; do sleep 0.05; done
echo '{"type":"result","subtype":"success","result":"Agent done."}'
`)
	t.Setenv("AGENT_STARTED", agentStarted)
	t.Setenv("AGENT_RELEASE", agentRelease)
	passTestEnv(t, "AGENT_STARTED", "AGENT_RELEASE")

	remoteDir := newGitRepo(t)
	bareRepo := filepath.Join(t.TempDir(), "repo.git")
	gitOut(t, remoteDir, "clone", "--bare", "-q", remoteDir, bareRepo)
	gitOut(t, bareRepo, "update-server-info")
	gitSrv := httptest.NewServer(http.FileServer(http.Dir(filepath.Dir(bareRepo))))
	defer gitSrv.Close()
	remote := gitSrv.URL + "/repo.git"

	oldMeter := newLoadMeterFn
	newLoadMeterFn = func() loadMeter { return fixedMeter(calmSample()) }
	t.Cleanup(func() { newLoadMeterFn = oldMeter })

	var offset atomic.Int64
	oldClock := runnerClock
	runnerClock = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
	t.Cleanup(func() { runnerClock = oldClock })

	var mu sync.Mutex
	var drainingLightPollSeen bool
	target, _ := url.Parse(e.url)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(res *http.Response) error {
		if p := res.Request.URL.Path; p != "/api/v1/runner/poll" && p != "/api/v1/runner/register" {
			return nil
		}
		if _, err := os.Stat(agentStarted); err == nil {
			return nil
		}
		b, _ := io.ReadAll(res.Body)
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			m["server_version"] = ""
			b, _ = json.Marshal(m)
		}
		res.Body = io.NopCloser(bytes.NewReader(b))
		res.ContentLength, res.Header["Content-Length"] = int64(len(b)), []string{strconv.Itoa(len(b))}
		return nil
	}
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/runner/poll" {
			b, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(b))
			var m map[string]any
			if json.Unmarshal(b, &m) == nil {
				cp, _ := m["capacity"].(map[string]any)
				lanes, _ := m["lanes"].([]any)
				if cp != nil && cp["draining_for"] == "v0.189.0" && cp["draining_light"] == true && len(lanes) == 1 && lanes[0] == laneLight {
					mu.Lock()
					drainingLightPollSeen = true
					mu.Unlock()
				}
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	defer front.Close()
	t.Setenv("WAYPOINT_SERVER", front.URL)

	ctx := context.Background()
	if _, err := e.svc.RegisterRunner(ctx, me, core.RunnerRegistration{
		Name:        "runner-sim",
		AllowedDirs: []string{dir},
		CLIs:        []core.RunnerCLI{{Name: "claude", Version: "9.9.9", SignedIn: boolp(true)}},
		Features:    runnerFeatureList(),
	}); err != nil {
		t.Fatal(err)
	}
	agentIn, _ := json.Marshal(core.AgentJob{CLI: "claude", Prompt: "Fix bug.", Repo: remote, Base: "main"})
	if _, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobAgent, Input: agentIn}); err != nil {
		t.Fatal(err)
	}

	var out syncBuffer
	defer func() {
		if t.Failed() {
			t.Logf("runner log:\n%s", out.String())
		}
	}()
	c := &cli{dir: e.dir, out: &out, err: &out}
	done := make(chan error, 1)
	go func() {
		done <- runRunner(ctx, c, runnerOpts{
			Name:            "runner-sim",
			Allow:           []string{dir},
			MaxJobs:         3,
			PollWait:        0.2,
			NoUsageSync:     true,
			NoPrep:          true,
			AllowLocalRepos: true,
			CacheDir:        t.TempDir(),
		})
	}()

	waitFor(t, "agent job to start and binary to update", 30*time.Second, func() bool {
		b, _ := os.ReadFile(exe)
		return strings.Contains(string(b), "wp v0.189.0") && strings.Contains(out.String(), "this runner restarts on it when its 1 job finishes.")
	})

	// Advance past runnerDrainAfter so the runner enters draining while the agent job is still running.
	offset.Store(int64(runnerDrainAfter + time.Minute))
	waitFor(t, "draining poll with light lane open", 30*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return drainingLightPollSeen
	})

	// Enqueue both a light review job and a heavy command job while draining.
	// The light review job must be claimed and complete; the heavy command must stay queued.
	reviewIn, _ := json.Marshal(core.AgentJob{CLI: "claude", Prompt: "Review diff.", Repo: remote, Base: "main", ReadOnly: true})
	reviewJob, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobReview, Input: reviewIn})
	if err != nil {
		t.Fatal(err)
	}
	heavyJob, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{Kind: core.JobCommand, Input: cmdJobInput("echo heavy", dir)})
	if err != nil {
		t.Fatal(err)
	}

	waitFor(t, "light review job to finish while draining on agent job", 30*time.Second, func() bool {
		got, err := e.svc.GetRunnerJob(ctx, me, reviewJob.ID, 0)
		return err == nil && got.State == "done"
	})
	gotHeavy, err := e.svc.GetRunnerJob(ctx, me, heavyJob.ID, 0)
	if err != nil || gotHeavy.State != "queued" {
		t.Fatalf("heavy job while draining: state=%q err=%v, want queued", gotHeavy.State, err)
	}

	// Verify server-side capacity exposes DrainingLight=true while agent is running.
	rs, err := e.svc.ListRunners(ctx, me, false)
	if err != nil || len(rs) != 1 || rs[0].Capacity == nil || rs[0].Capacity.DrainingFor != "v0.189.0" || !rs[0].Capacity.DrainingLight {
		t.Fatalf("runner capacity during light-open drain = %+v (err=%v), want DrainingFor=v0.189.0 DrainingLight=true", rs, err)
	}

	// Release the long agent job: runner must restart promptly without taking the heavy job.
	if err := os.WriteFile(agentRelease, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		var re *restartError
		if !errors.As(err, &re) || re.exe != exe {
			t.Fatalf("ended with %v\n%s", err, out.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("no restart after agent job finished\n%s", out.String())
	}
	gotHeavy, err = e.svc.GetRunnerJob(ctx, me, heavyJob.ID, 0)
	if err != nil || gotHeavy.State != "queued" {
		t.Fatalf("heavy job after restart: state=%q err=%v, want still queued", gotHeavy.State, err)
	}
}
