//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

// WP-2154: a runner running only a gateway/audit job parked in remote gateway
// polling hands it off across an in-place upgrade restart instead of pinning
// itself in draining for hours or cancelling the remote task. The restarted
// runner resumes polling the same task without re-uploading, reports it in
// running on its first poll, and finishes the job when the gateway answers.
func TestGatewayAuditHandoffAcrossRunnerRestart(t *testing.T) {
	quickGatewayPolls(t)
	e := cliServer(t, "v1.2.0", "v1.2.0", false)
	me := e.runnerUser("robin")
	exe := installedWP(t)
	setVersion(t, "v1.1.0")
	remoteDir := newGitRepo(t)
	bareRepo := filepath.Join(t.TempDir(), "repo.git")
	gitOut(t, remoteDir, "clone", "--bare", "-q", remoteDir, bareRepo)
	gitOut(t, bareRepo, "update-server-info")
	gitSrv := httptest.NewServer(http.FileServer(http.Dir(filepath.Dir(bareRepo))))
	defer gitSrv.Close()
	remote := gitSrv.URL + "/repo.git"
	cacheDir := t.TempDir()
	ctx := context.Background()

	var announceUpgrade atomic.Bool
	var finishTask atomic.Bool
	var uploads, polls, cancels atomic.Int32
	var resumedRunningSeen atomic.Bool

	target, _ := url.Parse(e.url)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(res *http.Response) error {
		if p := res.Request.URL.Path; p != "/api/v1/runner/poll" && p != "/api/v1/runner/register" {
			return nil
		}
		if announceUpgrade.Load() {
			return nil
		}
		b, _ := io.ReadAll(res.Body)
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			m["server_version"] = "v1.1.0"
			b, _ = json.Marshal(m)
		}
		res.Body = io.NopCloser(bytes.NewReader(b))
		res.ContentLength, res.Header["Content-Length"] = int64(len(b)), []string{strconv.Itoa(len(b))}
		return nil
	}

	var jobID atomic.Int64
	var secondPhase atomic.Bool
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/runner/poll" && secondPhase.Load() {
			b, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(b))
			var m struct {
				Running []int64 `json:"running"`
			}
			if json.Unmarshal(b, &m) == nil {
				for _, id := range m.Running {
					if id == jobID.Load() {
						resumedRunningSeen.Store(true)
					}
				}
			}
		}
		if strings.HasPrefix(r.URL.Path, "/api/v1/runner/jobs/") && strings.HasSuffix(r.URL.Path, "/gateway") {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				uploads.Add(1)
				_ = json.NewEncoder(w).Encode(gatewayTaskView{ID: "task_handoff", Status: "running"})
				return
			}
			if r.Method == http.MethodGet {
				polls.Add(1)
				if finishTask.Load() {
					_ = json.NewEncoder(w).Encode(gatewayTaskView{
						ID:           "task_handoff",
						Status:       "succeeded",
						Model:        "deepseek/deepseek-v4.1-flash",
						Text:         "All clear.",
						JSON:         json.RawMessage(`{"summary":"All clear.","findings":[]}`),
						InputTokens:  1200,
						OutputTokens: 150,
					})
					return
				}
				_ = json.NewEncoder(w).Encode(gatewayTaskView{ID: "task_handoff", Status: "running"})
				return
			}
		}
		if strings.HasPrefix(r.URL.Path, "/api/v1/runner/jobs/") && strings.HasSuffix(r.URL.Path, "/gateway/cancel") {
			cancels.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	defer front.Close()
	t.Setenv("WAYPOINT_SERVER", front.URL)

	// Register runner so EnqueueRunnerJob accepts a gateway audit.
	regRunner, err := e.svc.RegisterRunner(ctx, me, core.RunnerRegistration{
		Name:     "runner1",
		Features: []string{core.FeatureAudit, core.FeatureGatewayAudit, core.FeatureGatewayLane},
	})
	if err != nil {
		t.Fatal(err)
	}
	inRaw, err := json.Marshal(core.AgentJob{
		CLI:        core.GatewayCLI,
		Model:      "audit",
		Prompt:     "Audit this checkout.",
		Repo:       remote,
		Base:       "main",
		ReadOnly:   true,
		JSONSchema: `{"type":"object"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	job, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{
		Kind:   core.JobAudit,
		Input:  inRaw,
		Source: "audit",
	})
	if err != nil {
		t.Fatal(err)
	}
	jobID.Store(job.ID)

	// Phase 1: old runner (v1.1.0) claims the gateway audit, uploads once, and
	// parks in the remote poll loop.
	var out1 syncBuffer
	c1 := &cli{dir: e.dir, out: &out1, err: &out1}
	ctx1, cancel1 := context.WithCancel(ctx)
	defer cancel1()
	done1 := make(chan error, 1)
	go func() {
		done1 <- runRunner(ctx1, c1, runnerOpts{
			Name:            "runner1",
			MaxJobs:         2,
			PollWait:        0.2,
			NoUsageSync:     true,
			NoPrep:          true,
			AllowLocalRepos: true,
			CacheDir:        cacheDir,
		})
	}()

	waitFor(t, "runner 1 to upload and poll the gateway task", 20*time.Second, func() bool {
		return uploads.Load() == 1 && polls.Load() >= 2
	})

	// Announce v1.2.0: runner 1 should upgrade and restart promptly WITHOUT
	// waiting runnerDrainAfter (15m) or cancelling the remote gateway task!
	announceUpgrade.Store(true)
	select {
	case err := <-done1:
		var re *restartError
		if !errors.As(err, &re) || re.exe != exe {
			t.Fatalf("phase 1 ended with %v, want restartError(%q)\nlog:\n%s", err, exe, out1.String())
		}
	case <-time.After(20 * time.Second):
		cancel1()
		t.Fatalf("runner 1 did not restart with parked gateway job:\n%s", out1.String())
	}
	if cancels.Load() != 0 {
		t.Fatalf("handoff must not cancel the remote gateway task (%d cancels)", cancels.Load())
	}
	// Job must still be running on the server (not finished or failed).
	mid, err := e.svc.GetRunnerJob(ctx, me, job.ID, 0)
	if err != nil || mid.State != "running" {
		t.Fatalf("job state after handoff = %v (%v), want running", mid, err)
	}
	matches, err := filepath.Glob(filepath.Join(cacheDir, "gateway-handoff-*-"+strconv.FormatInt(regRunner.ID, 10)+".json"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected 1 checkpoint file in %s, got %v (%v)", cacheDir, matches, err)
	}
	handoffFile := matches[0]
	if raw, err := os.ReadFile(handoffFile); err != nil {
		t.Fatal(err)
	} else {
		var cps []gatewayCheckpoint
		if err := json.Unmarshal(raw, &cps); err != nil || len(cps) != 1 || cps[0].Job.Token != "" {
			t.Fatalf("checkpoint should strip job token: %+v (%v)", cps, err)
		}
	}

	// Phase 2: new runner (v1.2.0) starts with the same cacheDir, resumes the
	// job before its first poll, finishes when the gateway answers, and never
	// uploads a second time.
	setVersion(t, "v1.2.0")
	secondPhase.Store(true)
	var out2 syncBuffer
	c2 := &cli{dir: e.dir, out: &out2, err: &out2}
	ctx2, cancel2 := context.WithCancel(ctx)
	defer cancel2()
	done2 := make(chan error, 1)
	go func() {
		done2 <- runRunner(ctx2, c2, runnerOpts{
			Name:            "runner1",
			MaxJobs:         2,
			PollWait:        0.2,
			NoUsageSync:     true,
			NoPrep:          true,
			AllowLocalRepos: true,
			CacheDir:        cacheDir,
		})
	}()

	waitFor(t, "restarted runner to report resumed job in poll", 15*time.Second, func() bool {
		return resumedRunningSeen.Load()
	})
	finishTask.Store(true)
	waitFor(t, "resumed gateway audit job to finish done", 20*time.Second, func() bool {
		j, err := e.svc.GetRunnerJob(ctx, me, job.ID, 0)
		return err == nil && j.State == "done"
	})
	cancel2()
	<-done2

	if uploads.Load() != 1 {
		t.Fatalf("expected 1 upload across restart, got %d", uploads.Load())
	}
	if cancels.Load() != 0 {
		t.Fatalf("expected 0 cancels across restart, got %d", cancels.Load())
	}
	fin, err := e.svc.GetRunnerJob(ctx, me, job.ID, 0)
	if err != nil || fin.State != "done" || !strings.Contains(string(fin.Result), "deepseek/deepseek-v4.1-flash") {
		t.Fatalf("final job = %+v (%v)\nlog2:\n%s", fin, err, out2.String())
	}
	if fin.Log == nil || !strings.Contains(*fin.Log, "task_handoff") || !strings.Contains(strings.ToLower(*fin.Log), "resumed") {
		t.Errorf("expected resumed log line in server log, got:\n%v", fin.Log)
	}
	if _, err := os.Stat(handoffFile); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("checkpoint file should be removed on resume, stat err = %v", err)
	}
}

// WP-2154: blocking jobs and downgrades must not hand off; a gateway job with
// an in-flight local panel blocks restart until the panel finishes, then wakes
// and becomes handoff-ready; and a resumed job whose task is interrupted by a
// gateway restart lazily re-packs from the preserved worktree and re-uploads.
func TestGatewayAuditHandoffGuardsAndInterruptedResend(t *testing.T) {
	t.Run("blocking job and downgrade prevent handoff", func(t *testing.T) {
		e := cliServer(t, "v1.2.0", "v1.2.0", false)
		u := newUpdRunner(t, e, "v1.2.0")
		u.p.id = 7
		u.noted("v1.2.0", u.now)

		// Only a parked gateway job on a forward upgrade -> restarts and claims it.
		var cancelled atomic.Bool
		gw := &activeJob{id: 10, lane: laneGateway, handoff: handoffReady, cancel: func() { cancelled.Store(true) }}
		heavy := &activeJob{id: 11, lane: laneHeavy, handoff: handoffNone}
		u.p.jobs = map[int64]*activeJob{10: gw, 11: heavy}
		if exe, _ := u.step(); exe != "" {
			t.Fatalf("heavy job alongside parked gateway job must block restart: %q", exe)
		}
		// Downgrade (v1.2.0 -> v1.1.0) must not hand off parked gateway job.
		setVersion(t, "v1.2.0")
		u.p.serverVersion = "v1.1.0"
		u.noted("v1.1.0", u.now)
		u.p.jobs = map[int64]*activeJob{10: gw}
		if exe, _ := u.step(); exe != "" || cancelled.Load() {
			t.Fatalf("downgrade must wait instead of handing off: exe=%q cancelled=%v", exe, cancelled.Load())
		}
		// Forward upgrade (v1.1.0 -> v1.2.0) with only parked gateway job -> claims & restarts.
		setVersion(t, "v1.1.0")
		u.p.serverVersion = "v1.2.0"
		u.noted("v1.2.0", u.now)
		if exe, _ := u.step(); exe != u.exe || !cancelled.Load() || len(u.p.restartClaimed) != 1 {
			t.Fatalf("forward upgrade should claim parked gateway job: exe=%q cancelled=%v claimed=%d", exe, cancelled.Load(), len(u.p.restartClaimed))
		}
	})

	t.Run("panel in flight blocks handoff until done then wakes", func(t *testing.T) {
		quickGatewayPolls(t)
		relay := &fakeRelay{
			starts: []any{gatewayTaskView{ID: "task_p", Status: "running"}},
			polls:  []any{gatewayTaskView{ID: "task_p", Status: "running"}},
		}
		relay.serve(t)
		work := t.TempDir()
		if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("one\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		p := newTestProc(t)
		p.id = 7
		if err := os.MkdirAll(p.cacheDir(), 0o750); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		aj := &activeJob{id: 7, lane: laneGateway, cancel: cancel}
		p.jobs[7] = aj
		run := newRun(time.Minute)
		run.job = aj
		run.claimed = &claimedJob{ID: 7, Kind: "audit", Lane: laneGateway, Timeout: 60}

		panelDone := make(chan struct{})
		hx := &helperEnv{run: run, pj: &panelJob{done: panelDone, cancel: func() {}, runs: []helperRun{{Check: "sec", State: "done"}}}}

		// Before the poller starts: its requests read version (User-Agent).
		setVersion(t, "v1.1.0")
		var wg sync.WaitGroup
		wg.Add(1)
		var out outcome
		go func() {
			defer wg.Done()
			out = p.runGatewayPoll(ctx, run, agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit."}, &gatewayPollState{
				hx:        hx,
				work:      work,
				prompt:    "Audit.",
				result:    map[string]any{"cli": gatewayCLI},
				startedAt: time.Now(),
			})
		}()

		waitFor(t, "task to be uploaded and polled", 5*time.Second, func() bool {
			_, asked, _ := relay.counts()
			return asked >= 2
		})
		if !p.hasBlockingJobs("v1.2.0") {
			t.Fatal("in-flight panel must keep gateway job blocking restart")
		}
		close(panelDone)
		waitFor(t, "job to become handoff-ready after panel completes", 5*time.Second, func() bool {
			return !p.hasBlockingJobs("v1.2.0")
		})
		ok, claimed := p.tryClaimForRestart("v1.2.0")
		if !ok || len(claimed) != 1 {
			t.Fatalf("tryClaimForRestart = %v, %d", ok, len(claimed))
		}
		wg.Wait()
		if !out.handoff || aj.checkpoint == nil || len(aj.checkpoint.HelperRuns) != 1 || aj.checkpoint.HelperRuns[0].Check != "sec" {
			t.Fatalf("expected handoff with saved helper runs, got out=%+v cp=%+v", out, aj.checkpoint)
		}
	})

	t.Run("resumed job lazily repacks and resends on interrupted", func(t *testing.T) {
		quickGatewayPolls(t)
		relay := &fakeRelay{
			starts: []any{gatewayTaskView{ID: "task_2", Status: "running"}},
			polls: []any{
				gatewayTaskView{ID: "task_1", Status: "failed", ErrorKind: "interrupted", Error: "gateway restarted"},
				gatewayTaskView{ID: "task_2", Status: "succeeded", Model: "m/x", Text: "Clean."},
			},
		}
		relay.serve(t)
		work := t.TempDir()
		if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		p := newTestProc(t)
		if err := os.MkdirAll(p.cacheDir(), 0o750); err != nil {
			t.Fatal(err)
		}
		inRaw, _ := json.Marshal(agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit it."})
		cp := gatewayCheckpoint{
			Job:       claimedJob{ID: 7, Kind: "audit", Input: inRaw, Timeout: 60, Lane: laneGateway},
			WorkDir:   work,
			Prompt:    "Audit it.",
			Result:    map[string]any{"cli": gatewayCLI},
			View:      gatewayTaskView{ID: "task_1", Status: "running"},
			StartedAt: time.Now(),
			SavedAt:   time.Now(),
		}
		run := newRun(time.Minute)
		out := p.execResumedGatewayAudit(context.Background(), run, cp)
		res, _ := out.Result.(map[string]any)
		uploads, _, _ := relay.counts()
		if out.State != "done" || res["gateway_task"] != "task_2" || uploads != 1 {
			t.Fatalf("outcome=%+v res=%v uploads=%d\nlog:\n%s", out, res, uploads, run.out.text())
		}
	})

	t.Run("missing worktree is recreated from bare repo on resume", func(t *testing.T) {
		quickGatewayPolls(t)
		remoteDir := newGitRepo(t)
		bareDir := filepath.Join(t.TempDir(), "bare.git")
		gitOut(t, remoteDir, "clone", "--bare", "-q", remoteDir, bareDir)
		baseSHA := gitOut(t, bareDir, "rev-parse", "main")
		relay := &fakeRelay{
			starts: []any{gatewayTaskView{ID: "task_2", Status: "running"}},
			polls: []any{
				gatewayTaskView{ID: "task_1", Status: "failed", ErrorKind: "interrupted", Error: "gateway restarted"},
				gatewayTaskView{ID: "task_2", Status: "succeeded", Model: "m/x", Text: "Clean."},
			},
		}
		relay.serve(t)
		p := newTestProc(t)
		inRaw, _ := json.Marshal(agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit it."})
		cp := gatewayCheckpoint{
			Job:       claimedJob{ID: 7, Kind: "audit", Input: inRaw, Timeout: 60, Lane: laneGateway},
			BareDir:   bareDir,
			BaseSHA:   baseSHA,
			WorkDir:   "", // empty WorkDir must still trigger git worktree add
			Prompt:    "Audit it.",
			Result:    map[string]any{"cli": gatewayCLI},
			View:      gatewayTaskView{ID: "task_1", Status: "running"},
			StartedAt: time.Now(),
			SavedAt:   time.Now(),
		}
		run := newRun(time.Minute)
		out := p.execResumedGatewayAudit(context.Background(), run, cp)
		if out.State != "done" || len(relay.packed) != 1 {
			t.Fatalf("outcome=%+v packed=%d\nlog:\n%s", out, len(relay.packed), run.out.text())
		}
		if files := unpack(t, relay.packed[0]); files["a.txt"] != "-rw-r--r-- one\n" {
			t.Fatalf("recreated worktree missing repo files: %v", files)
		}
	})

	t.Run("expired checkpoint cancels remote task and finishes job", func(t *testing.T) {
		var cancelled, finished atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/runner/jobs/7/gateway/cancel":
				cancelled.Add(1)
				w.WriteHeader(http.StatusNoContent)
			case "/api/v1/runner/jobs/7/finish":
				finished.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"state":"cancelled"}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		t.Setenv("WAYPOINT_SERVER", srv.URL)
		t.Setenv("WAYPOINT_TOKEN", "wp_test")
		p := newTestProc(t)
		p.id = 9
		cp := gatewayCheckpoint{
			Job:     claimedJob{ID: 7, Kind: "audit", Lane: laneGateway},
			View:    gatewayTaskView{ID: "task_old", Status: "running"},
			SavedAt: time.Now().Add(-gatewayHandoffMaxAge - time.Minute),
		}
		if err := p.writeGatewayCheckpoints([]gatewayCheckpoint{cp}); err != nil {
			t.Fatal(err)
		}
		p.resumeGatewayHandoffs(context.Background())
		if cancelled.Load() != 1 || finished.Load() != 1 {
			t.Fatalf("expired checkpoint should cancel & finish job: cancelled=%d finished=%d", cancelled.Load(), finished.Load())
		}
	})

	t.Run("claimed job still running past the wait without a checkpoint is stopped", func(t *testing.T) {
		old := restartJobWait
		restartJobWait = 50 * time.Millisecond
		t.Cleanup(func() { restartJobWait = old })
		var mu sync.Mutex
		calls := map[string]int{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls[r.URL.Path]++
			mu.Unlock()
			if strings.HasSuffix(r.URL.Path, "/gateway/cancel") {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		}))
		defer srv.Close()
		t.Setenv("WAYPOINT_SERVER", srv.URL)
		t.Setenv("WAYPOINT_TOKEN", "wp_test")
		p := newTestProc(t)
		p.id = 9
		reportCtx, reportStop := context.WithCancel(context.Background())
		p.reportCtx = reportCtx

		// Each goroutine unregisters itself before wg.Done, as start() does.
		launch := func(aj *activeJob, body func()) {
			p.mu.Lock()
			p.jobs[aj.id] = aj
			p.mu.Unlock()
			p.wg.Add(1)
			go func() {
				defer p.wg.Done()
				defer func() {
					p.mu.Lock()
					delete(p.jobs, aj.id)
					p.mu.Unlock()
				}()
				body()
			}()
		}
		slow := &activeJob{id: 7, lane: laneGateway, handoff: handoffClaimed}
		saved := &activeJob{id: 8, lane: laneGateway, handoff: handoffClaimed}
		ended := &activeJob{id: 6, lane: laneGateway, handoff: handoffClaimed}
		// slow: stuck flushing its log until the reports are cut off, then
		// gives up with no checkpoint and no report that can get through.
		launch(slow, func() { <-reportCtx.Done() })
		// saved: checkpoints in time.
		launch(saved, func() {
			saved.checkpoint = &gatewayCheckpoint{Job: claimedJob{ID: 8, Kind: "audit"}, View: gatewayTaskView{ID: "task_8"}}
		})
		// ended: finished and reported on its own before the wait ran out.
		launch(ended, func() {})

		p.finishRestart(reportStop, []*activeJob{slow, saved, ended})

		mu.Lock()
		defer mu.Unlock()
		if calls["/api/v1/runner/jobs/7/gateway/cancel"] != 1 || calls["/api/v1/runner/jobs/7/finish"] != 1 {
			t.Fatalf("job still running past the wait must be stopped and reported: %v", calls)
		}
		for _, id := range []int{6, 8} {
			if calls[fmt.Sprintf("/api/v1/runner/jobs/%d/gateway/cancel", id)] != 0 || calls[fmt.Sprintf("/api/v1/runner/jobs/%d/finish", id)] != 0 {
				t.Fatalf("job %d settled before the wait ran out and must not be stopped: %v", id, calls)
			}
		}
		raw, err := os.ReadFile(p.handoffPath())
		if err != nil {
			t.Fatal(err)
		}
		var cps []gatewayCheckpoint
		if err := json.Unmarshal(raw, &cps); err != nil || len(cps) != 1 || cps[0].Job.ID != 8 {
			t.Fatalf("checkpoint file = %s (%v)", raw, err)
		}
	})
}

// WP-2226: gatewayUpload and concurrent runner HTTP/state calls share *cli;
// gatewayUpload must not shallow-copy *p.c (which races with cli.send writing
// sawVersion and concurrent updateState calls writing c.state).
func TestGatewayUploadConcurrentWithPoll(t *testing.T) {
	var uploadErrs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(serverVersionHeader, "v1.2.0")
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/gateway") {
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				uploadErrs.Add(1)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if r.FormValue("prompt") != "Audit." {
				uploadErrs.Add(1)
				http.Error(w, "bad prompt", http.StatusBadRequest)
				return
			}
			f, _, err := r.FormFile("repo")
			if err != nil {
				uploadErrs.Add(1)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			gotBytes, err := io.ReadAll(f)
			_ = f.Close()
			if err != nil || string(gotBytes) != "fake-archive-bytes" {
				uploadErrs.Add(1)
				http.Error(w, "bad archive", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(gatewayTaskView{ID: "task_race", Status: "running"})
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "wp_test")

	p := newTestProc(t)
	p.c.dir = t.TempDir()
	p.c.agent = "none"

	archive, err := os.CreateTemp(t.TempDir(), "repo-*.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	if _, err := archive.WriteString("fake-archive-bytes"); err != nil {
		t.Fatal(err)
	}
	size := int64(len("fake-archive-bytes"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	var pollsOK atomic.Int64
	var pollErrMu sync.Mutex
	var pollErr error
	// Simulate runnerProc.poll() concurrently calling p.c.callInto -> cli.send -> seeServerVersion.
	wg.Add(1)
	go func() {
		defer wg.Done()
		var a pollAnswer
		for ctx.Err() == nil {
			if err := p.c.callInto(ctx, "POST", "/api/v1/runner/poll", map[string]any{"runner": 1}, &a); err != nil {
				if ctx.Err() != nil {
					return
				}
				pollErrMu.Lock()
				if pollErr == nil {
					pollErr = err
				}
				pollErrMu.Unlock()
				return
			}
			pollsOK.Add(1)
		}
	}()
	// Simulate concurrent state updates from updateStep / job goroutines sharing *cli.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 10 && ctx.Err() == nil; i++ {
			_ = p.c.updateState(func(s *State) {
				if s.Unattended == nil {
					s.Unattended = map[string]time.Time{}
				}
				s.Unattended["sess"] = time.Now()
			})
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 10 && ctx.Err() == nil; i++ {
			p.c.recordUpdate("v1.2.0", "ok", false)
		}
	}()

	for i := 0; i < 20; i++ {
		v, err := p.gatewayUpload(ctx, "/api/v1/runner/jobs/1/gateway", "Audit.", archive, size)
		if err != nil {
			cancel()
			wg.Wait()
			t.Fatalf("gatewayUpload %d: %v", i, err)
		}
		if v.ID != "task_race" {
			cancel()
			wg.Wait()
			t.Fatalf("gatewayUpload %d: got view %+v", i, v)
		}
	}
	waitFor(t, "poll goroutine to complete at least one poll", 5*time.Second, func() bool {
		return pollsOK.Load() > 0
	})
	cancel()
	wg.Wait()
	if pollErr != nil {
		t.Fatalf("poll failed unexpectedly: %v", pollErr)
	}
	if uploadErrs.Load() != 0 {
		t.Fatalf("gateway upload handler rejected %d requests", uploadErrs.Load())
	}
	if got, _ := p.c.sawVersion.Load().(string); got != "v1.2.0" {
		t.Fatalf("sawVersion = %q, want %q", got, "v1.2.0")
	}
}

// Audit 3281.3: cli.hookTimeout retains precedence over sendTimeout's per-call
// upload timeout, matching the previous c.longPoll fallback order.
func TestGatewayUploadHonorsHookTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(release)
		srv.Close()
	}()
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "wp_test")

	p := newTestProc(t)
	p.c.agent = "none"
	p.c.hookTimeout = 80 * time.Millisecond

	archive, err := os.CreateTemp(t.TempDir(), "repo-*.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	if _, err := archive.WriteString("fake"); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	_, err = p.gatewayUpload(context.Background(), "/api/v1/runner/jobs/1/gateway", "Audit.", archive, 4)
	if err == nil {
		t.Fatal("expected gatewayUpload to fail when hookTimeout expires")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("gatewayUpload took %s; hookTimeout (80ms) was ignored", elapsed)
	}
}

// Audit 3480.10: verify sendTimeout's explicit timeout > 0 branch bounds the
// request when neither hookTimeout nor longPoll is set (instead of falling
// back to the 60s default httpClient).
func TestSendTimeoutOverridesDefaultClient(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(release)
		srv.Close()
	}()
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "wp_test")

	c := &cli{agent: "none"}
	start := time.Now()
	_, err := c.sendTimeout(context.Background(), 80*time.Millisecond, "GET", "/api/v1/slow", "", nil)
	if err == nil {
		t.Fatal("expected sendTimeout to fail when explicit timeout expires")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("sendTimeout took %s; explicit 80ms timeout was ignored", elapsed)
	}
}

// Even when a resumed task is still within its GatewayRunMax stall bound, a
// runner that resumes a checkpointed job must keep the first runner's outer
// job deadline (4462.1) rather than start a fresh one: the task is still
// cancelled at the gateway when the job's own time is up.
func TestGatewayCheckpointKeepsTheJobDeadline(t *testing.T) {
	quickGatewayPolls(t)
	running := gatewayTaskView{ID: "task_cp", Status: "running", Model: "vendor/m1"}
	relay := &fakeRelay{polls: []any{running}}
	relay.serve(t)

	p := newTestProc(t)
	inRaw, _ := json.Marshal(agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit it.", GatewayQueueMax: 1200})
	const timeout = 15000 * time.Second
	now := time.Now()
	cp := gatewayCheckpoint{
		Job:          claimedJob{ID: 7, Kind: "audit", Timeout: int(timeout / time.Second), Input: inRaw},
		Lane:         laneGateway,
		WorkDir:      t.TempDir(),
		Prompt:       "Audit it.",
		Result:       map[string]any{"cli": gatewayCLI},
		View:         running,
		RunningSince: now,
		TaskSince:    now,
		// The first runner started the job all but 300ms of its time ago.
		StartedAt: now.Add(-timeout + 300*time.Millisecond),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	began := time.Now()
	o := p.execResumedGatewayAudit(ctx, newRun(timeout), cp)
	res, _ := o.Result.(map[string]any)
	_, asked, cancels := relay.counts()
	if o.State != "failed" || res["gateway_error"] != "timeout" || cancels != 1 || asked == 0 {
		t.Fatalf("resumed frozen task should end at the first runner's deadline: outcome=%+v res=%v asked=%d cancels=%d", o, res, asked, cancels)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("resumed job ran %s, past the 300ms its first runner had left", took)
	}
}

// WP-2743: a checkpointed running gateway task preserves RunningSince across a
// runner restart so the running-state stall watchdog does not reset its clock.
func TestGatewayCheckpointKeepsRunningSince(t *testing.T) {
	quickGatewayPolls(t)
	base := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	running := gatewayTaskView{ID: "task_cp_run", Status: "running", Model: "vendor/m1"}
	relay := &fakeRelay{polls: []any{running}}
	relay.serve(t)

	p := newTestProc(t)
	// First runner saw the task enter running 26 minutes ago; GatewayRunMax is 25m.
	p.now = func() time.Time { return base.Add(26 * time.Minute) }
	inRaw, _ := json.Marshal(agentJob{CLI: gatewayCLI, Model: "free", Prompt: "Audit it.", GatewayQueueMax: 1200, GatewayRunMax: 1500})
	cp := gatewayCheckpoint{
		Job:          claimedJob{ID: 8, Kind: "audit", Timeout: core.AuditGatewayTimeoutSecs, Input: inRaw},
		Lane:         laneGateway,
		WorkDir:      t.TempDir(),
		Prompt:       "Audit it.",
		Result:       map[string]any{"cli": gatewayCLI},
		View:         running,
		RunningSince: base,
		StartedAt:    base,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	o := p.execResumedGatewayAudit(ctx, newRun(time.Duration(core.AuditGatewayTimeoutSecs)*time.Second), cp)
	res, _ := o.Result.(map[string]any)
	_, asked, cancels := relay.counts()
	if o.State != "failed" || res["gateway_error"] != core.GatewayStalled || cancels != 1 || asked != 1 {
		t.Fatalf("resumed stalled task should cancel immediately via RunningSince: outcome=%+v res=%v asked=%d cancels=%d", o, res, asked, cancels)
	}
}

// Audit #5851.3 / #5851.5 / #5878.1: resuming a checkpoint with zero
// RunningSince (either saved while still queued and promoted to running during
// downtime, or saved by an older runner binary before RunningSince existed)
// must not silently reset the stall clock to a full fresh GatewayRunMax —
// including against the real Waypoint GatewayTask HTTP handler.
func TestGatewayCheckpointResumeWithoutRunningSince(t *testing.T) {
	quickGatewayPolls(t)
	base := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

	t.Run("queued checkpoint promoted to running during downtime against real GatewayTask handler", func(t *testing.T) {
		e := cliServer(t, "v1.2.0", "v1.2.0", false)
		me := e.runnerUser("robin")
		ctx := context.Background()

		var gwStatus atomic.Value
		gwStatus.Store("queued")
		var gwCancels atomic.Int32
		gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "task_real_downtime", "status": "queued"})
			case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/task_real_downtime":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "task_real_downtime", "status": gwStatus.Load().(string), "served_by": "vendor/m1"})
			case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/task_real_downtime/cancel":
				gwCancels.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "task_real_downtime", "status": "cancelled"})
			default:
				http.NotFound(w, r)
			}
		}))
		defer gwSrv.Close()

		e.svc.Forges = &openForge{}
		fKind, fBase, fTok := "forgejo", "https://git.example.com", "tok"
		forge, err := e.svc.CreateForge(ctx, core.SystemActor(), core.ForgeInput{Kind: &fKind, BaseURL: &fBase, Token: &fTok})
		if err != nil {
			t.Fatal(err)
		}
		proj, err := e.svc.CreateProject(ctx, me, core.ProjectInput{Name: ptr("Waypoint")})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.AddProjectRepo(ctx, me, proj.Key, forge.ID, "robin/waypoint", false); err != nil {
			t.Fatal(err)
		}
		if err := e.svc.EnsureLLMGateway(ctx, core.GatewaySetup{
			BaseURL:    gwSrv.URL + "/v1",
			APIKey:     "olm_test",
			Extensions: core.GatewayExtensions,
		}); err != nil {
			t.Fatal(err)
		}
		regRunner, err := e.svc.RegisterRunner(ctx, me, core.RunnerRegistration{
			Name:     "runner-real",
			Features: []string{core.FeatureAudit, core.FeatureGatewayAudit, core.FeatureGatewayLane},
		})
		if err != nil {
			t.Fatal(err)
		}

		// Controlled clock shared by the real Waypoint server and the resumed runner.
		var mu sync.Mutex
		now := base
		clk := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		e.svc.SetClock(clk)

		if _, err := e.svc.RequestAudit(ctx, me, core.AuditInput{
			Project: proj.Key,
			Models:  []string{"gateway/free"},
		}); err != nil {
			t.Fatal(err)
		}
		e.svc.Wait()
		work, err := e.svc.RunnerPoll(ctx, me, core.RunnerPoll{Runner: regRunner.ID, Lanes: []string{core.LaneGateway}})
		if err != nil || work.Job == nil {
			t.Fatalf("RunnerPoll claim = %+v (%v), want gateway audit job", work, err)
		}
		jobID := work.Job.ID
		startedView, err := e.svc.StartGatewayTask(ctx, me, jobID, "Audit it.", strings.NewReader("archive"), 7)
		if err != nil {
			t.Fatal(err)
		}
		if startedView.Status != "queued" || startedView.RunningAt != 0 {
			t.Fatalf("initial task view = %+v, want queued with running_at=0", startedView)
		}

		// Runner checkpoints while queued; during downtime the gateway promotes
		// the task to running. First poll after resume stamps running_at=now
		// (never backdating to created_at+queueMax, c11875), gives the task
		// its full GatewayFreeRunMax window, and cancels once GatewayFreeRunMax
		// elapses from that observed running start.
		gwStatus.Store("running")
		resumedAt := base.Add(core.GatewayQueueMax + 5*time.Minute)
		mu.Lock()
		now = resumedAt
		mu.Unlock()

		var pollSteps atomic.Int32
		stepClk := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		e.svc.SetClock(stepClk)

		p := newTestProc(t)
		p.c.dir = e.dir
		p.now = func() time.Time {
			n := pollSteps.Add(1)
			mu.Lock()
			defer mu.Unlock()
			// Advance clock across polls past GatewayFreeRunMax (25m):
			// first observed running is at resumedAt, then +10m, +20m, +26m.
			switch {
			case n <= 2:
				now = resumedAt
			case n <= 4:
				now = resumedAt.Add(10 * time.Minute)
			case n <= 6:
				now = resumedAt.Add(20 * time.Minute)
			default:
				now = resumedAt.Add(core.GatewayFreeRunMax + time.Minute)
			}
			return now
		}
		cp := gatewayCheckpoint{
			Job:         claimedJob{ID: jobID, Kind: "audit", Timeout: work.Job.Timeout, Input: work.Job.Input},
			Lane:        laneGateway,
			WorkDir:     t.TempDir(),
			Prompt:      "Audit it.",
			Result:      map[string]any{"cli": gatewayCLI},
			View:        gatewayTaskView{ID: startedView.ID, Status: "queued"},
			QueuedSince: base,
			StartedAt:   base,
		}
		run := newRun(time.Duration(work.Job.Timeout) * time.Second)
		run.id = jobID
		rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		o := p.execResumedGatewayAudit(rctx, run, cp)
		res, _ := o.Result.(map[string]any)
		if o.State != "failed" || res["gateway_error"] != core.GatewayStalled || gwCancels.Load() != 1 {
			t.Fatalf("real GatewayTask handler resume should cancel once GatewayFreeRunMax elapses from observed running start: outcome=%+v res=%v cancels=%d", o, res, gwCancels.Load())
		}
		// Verify through the real GatewayTask handler that running_at was stamped
		// honestly at resumedAt (first observed running), not backdated to base+queueMax.
		afterView, err := e.svc.GatewayTask(ctx, me, jobID)
		if err != nil {
			t.Fatal(err)
		}
		if afterView.RunningAt != resumedAt.UnixMilli() {
			t.Fatalf("GatewayTask.RunningAt = %d, want honest first observed %d (not backdated created_at+queueMax)", afterView.RunningAt, resumedAt.UnixMilli())
		}
	})

	t.Run("queued checkpoint promoted to running honors server RunningAt without backdating to QueuedSince+queueMax", func(t *testing.T) {
		resumedAt := base.Add(46 * time.Minute)
		// Server observed running at base+40m (only 6m ago, < 25m runMax):
		// runner must NOT backdate runningSince to base+20m (26m ago) and cancel.
		running := gatewayTaskView{
			ID:        "task_q_to_r_srv_honest",
			Status:    "running",
			Model:     "vendor/m1",
			ServerNow: resumedAt.UnixMilli(),
			CreatedAt: base.UnixMilli(),
			RunningAt: base.Add(40 * time.Minute).UnixMilli(),
		}
		done := gatewayTaskView{ID: "task_q_to_r_srv_honest", Status: "succeeded", Model: "vendor/m1", Text: "OK", JSON: json.RawMessage(`{"summary":"OK","findings":[]}`)}
		relay := &fakeRelay{polls: []any{running, done}}
		relay.serve(t)

		p := newTestProc(t)
		p.now = func() time.Time { return resumedAt }
		inRaw, _ := json.Marshal(agentJob{CLI: gatewayCLI, Model: "free", Prompt: "Audit it.", GatewayQueueMax: 1200, GatewayRunMax: 1500})
		cp := gatewayCheckpoint{
			Job:         claimedJob{ID: 9, Kind: "audit", Timeout: core.AuditGatewayTimeoutSecs, Input: inRaw},
			Lane:        laneGateway,
			WorkDir:     t.TempDir(),
			Prompt:      "Audit it.",
			Result:      map[string]any{"cli": gatewayCLI},
			View:        gatewayTaskView{ID: "task_q_to_r_srv_honest", Status: "queued"},
			QueuedSince: base,
			StartedAt:   base,
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		o := p.execResumedGatewayAudit(ctx, newRun(time.Duration(core.AuditGatewayTimeoutSecs)*time.Second), cp)
		_, asked, cancels := relay.counts()
		if o.State != "done" || cancels != 0 || asked != 2 {
			t.Fatalf("queued->running resume with recent server RunningAt must not backdate and cancel early: outcome=%+v asked=%d cancels=%d", o, asked, cancels)
		}
	})

	t.Run("healthy queued->running resume within queueMax+runMax completes", func(t *testing.T) {
		// Queued at base (queueMax=20m, runMax=25m). Resumed at base+40m ->
		// conservative running time is 20m (< 25m), so it keeps polling and succeeds.
		resumedAt := base.Add(40 * time.Minute)
		running := gatewayTaskView{ID: "task_q_to_r_ok", Status: "running", Model: "vendor/m1", ServerNow: resumedAt.UnixMilli(), CreatedAt: base.UnixMilli(), RunningAt: base.Add(20 * time.Minute).UnixMilli()}
		done := gatewayTaskView{ID: "task_q_to_r_ok", Status: "succeeded", Model: "vendor/m1", Text: "OK", JSON: json.RawMessage(`{"summary":"OK","findings":[]}`)}
		relay := &fakeRelay{polls: []any{running, done}}
		relay.serve(t)

		p := newTestProc(t)
		p.now = func() time.Time { return resumedAt }
		inRaw, _ := json.Marshal(agentJob{CLI: gatewayCLI, Model: "free", Prompt: "Audit it.", GatewayQueueMax: 1200, GatewayRunMax: 1500})
		cp := gatewayCheckpoint{
			Job:         claimedJob{ID: 11, Kind: "audit", Timeout: core.AuditGatewayTimeoutSecs, Input: inRaw},
			Lane:        laneGateway,
			WorkDir:     t.TempDir(),
			Prompt:      "Audit it.",
			Result:      map[string]any{"cli": gatewayCLI},
			View:        gatewayTaskView{ID: "task_q_to_r_ok", Status: "queued"},
			QueuedSince: base,
			StartedAt:   base,
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		o := p.execResumedGatewayAudit(ctx, newRun(time.Duration(core.AuditGatewayTimeoutSecs)*time.Second), cp)
		_, asked, cancels := relay.counts()
		if o.State != "done" || cancels != 0 || asked != 2 {
			t.Fatalf("healthy queued->running resume within bound should succeed: outcome=%+v asked=%d cancels=%d", o, asked, cancels)
		}
	})

	t.Run("legacy running checkpoint without RunningSince adopts server elapsed running time even with skewed runner clock", func(t *testing.T) {
		// Server clock says task has been running for 26m (> 25m runMax).
		// Runner clock is 30m behind server clock (c11701): elapsed duration
		// (ServerNow - RunningAt = 26m) must still trigger immediate cancel.
		srvNow := base.Add(26 * time.Minute)
		running := gatewayTaskView{ID: "task_legacy_cp", Status: "running", Model: "vendor/m1", ServerNow: srvNow.UnixMilli(), RunningAt: base.UnixMilli()}
		relay := &fakeRelay{polls: []any{running, gatewayTaskView{ID: "task_legacy_cp", Status: "succeeded", Text: "Too late."}}}
		relay.serve(t)

		p := newTestProc(t)
		p.now = func() time.Time { return srvNow.Add(-30 * time.Minute) }
		inRaw, _ := json.Marshal(agentJob{CLI: gatewayCLI, Model: "free", Prompt: "Audit it.", GatewayQueueMax: 1200, GatewayRunMax: 1500})
		cp := gatewayCheckpoint{
			Job:       claimedJob{ID: 10, Kind: "audit", Timeout: core.AuditGatewayTimeoutSecs, Input: inRaw},
			Lane:      laneGateway,
			WorkDir:   t.TempDir(),
			Prompt:    "Audit it.",
			Result:    map[string]any{"cli": gatewayCLI},
			View:      gatewayTaskView{ID: "task_legacy_cp", Status: "running"},
			StartedAt: srvNow.Add(-30 * time.Minute),
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		o := p.execResumedGatewayAudit(ctx, newRun(time.Duration(core.AuditGatewayTimeoutSecs)*time.Second), cp)
		res, _ := o.Result.(map[string]any)
		_, asked, cancels := relay.counts()
		if o.State != "failed" || res["gateway_error"] != core.GatewayStalled || cancels != 1 || asked != 1 {
			t.Fatalf("legacy running checkpoint with runner clock behind server should cancel on poll 1: outcome=%+v res=%v asked=%d cancels=%d", o, res, asked, cancels)
		}
	})

	// Audit #5915.2: resuming a task in non-unreachable "unknown" status (e.g.
	// "paused") with zero startedAt, zero queuedSince, and zero runningSince
	// must NOT restart the stall clock at resume time; server CreatedAt+ServerNow
	// supplies the true task age, and checkpointing persists TaskSince across
	// repeated restarts.
	t.Run("resumed unknown task with zero local timestamps uses server CreatedAt+ServerNow", func(t *testing.T) {
		// Task was created at base; runner resumes at base+15m with all local
		// timestamps zero, then polls "unknown" at base+20m (total 20m == runMax).
		// Must cancel on poll 1 before reaching poll 2 (succeeded).
		resumedAt := base.Add(15 * time.Minute)
		pollAt := base.Add(20 * time.Minute)
		unk := gatewayTaskView{
			ID:        "task_resume_unk_zero",
			Status:    "unknown",
			ServerNow: pollAt.UnixMilli(),
			CreatedAt: base.UnixMilli(),
		}
		relay := &fakeRelay{polls: []any{unk, gatewayTaskView{ID: "task_resume_unk_zero", Status: "succeeded", Text: "Too late."}}}
		relay.serve(t)

		p := newTestProc(t)
		p.now = func() time.Time {
			_, asked, _ := relay.counts()
			if asked == 0 {
				return resumedAt
			}
			return pollAt
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		o := p.runGatewayPoll(ctx, newRun(time.Duration(core.AuditGatewayTimeoutSecs)*time.Second),
			agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit it.", GatewayQueueMax: 1200, GatewayRunMax: 1200},
			&gatewayPollState{
				work:   t.TempDir(),
				prompt: "Audit it.",
				result: map[string]any{"cli": gatewayCLI},
				view:   &gatewayTaskView{ID: "task_resume_unk_zero", Status: "unknown"},
			})
		res, _ := o.Result.(map[string]any)
		_, asked, cancels := relay.counts()
		if o.State != "failed" || res["gateway_error"] != core.GatewayStalled || cancels != 1 || asked != 1 {
			t.Fatalf("resumed unknown task with zero local timestamps must cancel from task start: outcome=%+v res=%v asked=%d cancels=%d", o, res, asked, cancels)
		}
	})

	t.Run("checkpoint preserves TaskSince for unknown task across restart even without server timestamps", func(t *testing.T) {
		unk := gatewayTaskView{ID: "task_cp_unk", Status: "unknown"}
		// Phase 1: upload at base, poll once at base+10m, then get claimed for restart.
		ctx1, cancel1 := context.WithCancel(context.Background())
		defer cancel1()
		var pollCount atomic.Int32
		relay1 := &fakeRelay{starts: []any{unk}, polls: []any{unk}}
		relay1.serve(t)

		p1 := newTestProc(t)
		p1.now = func() time.Time {
			_, asked, _ := relay1.counts()
			return base.Add(time.Duration(min(asked, 1)) * 10 * time.Minute)
		}
		if err := os.MkdirAll(p1.cacheDir(), 0o750); err != nil {
			t.Fatal(err)
		}
		work := t.TempDir()
		if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("one\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		in := agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit it.", GatewayQueueMax: 1200, GatewayRunMax: 1200}
		inRaw, _ := json.Marshal(in)
		aj := &activeJob{id: 1, lane: laneGateway, cancel: cancel1}
		p1.jobs[1] = aj
		run1 := newRun(time.Duration(core.AuditGatewayTimeoutSecs) * time.Second)
		run1.job = aj
		run1.claimed = &claimedJob{ID: 1, Kind: "audit", Timeout: core.AuditGatewayTimeoutSecs, Input: inRaw}

		go func() {
			for {
				_, asked, _ := relay1.counts()
				if asked >= 1 {
					pollCount.Store(int32(asked))
					p1.mu.Lock()
					aj.handoff = handoffClaimed
					p1.mu.Unlock()
					cancel1()
					return
				}
				time.Sleep(time.Millisecond)
			}
		}()

		out1 := p1.execGatewayAudit(ctx1, run1, in, work, nil, map[string]any{"cli": gatewayCLI})
		if !out1.handoff || aj.checkpoint == nil {
			t.Fatalf("expected checkpoint handoff: out=%+v cp=%+v", out1, aj.checkpoint)
		}
		if !aj.checkpoint.TaskSince.Equal(base) {
			t.Fatalf("checkpoint.TaskSince = %v, want %v", aj.checkpoint.TaskSince, base)
		}

		// Phase 2: resume from checkpoint at base+15m; poll at base+20m (total 20m == runMax)
		// without ServerNow/CreatedAt. Must cancel on poll 1 before reaching poll 2 (succeeded).
		relay2 := &fakeRelay{polls: []any{unk, gatewayTaskView{ID: "task_cp_unk", Status: "succeeded", Text: "Too late."}}}
		relay2.serve(t)
		p2 := newTestProc(t)
		p2.now = func() time.Time {
			_, asked, _ := relay2.counts()
			if asked == 0 {
				return base.Add(15 * time.Minute)
			}
			return base.Add(20 * time.Minute)
		}
		ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel2()
		out2 := p2.execResumedGatewayAudit(ctx2, newRun(time.Duration(core.AuditGatewayTimeoutSecs)*time.Second), *aj.checkpoint)
		res2, _ := out2.Result.(map[string]any)
		_, asked2, cancels2 := relay2.counts()
		if out2.State != "failed" || res2["gateway_error"] != core.GatewayStalled || cancels2 != 1 || asked2 != 1 {
			t.Fatalf("resumed unknown task must honor saved TaskSince: outcome=%+v res=%v asked=%d cancels=%d polls1=%d", out2, res2, asked2, cancels2, pollCount.Load())
		}
	})

	// Sibling of #5915.2 / #5851.3: legacy "queued" checkpoint with zero
	// QueuedSince must not restart GatewayQueueMax at resume time.
	t.Run("legacy queued checkpoint without QueuedSince adopts server CreatedAt+ServerNow", func(t *testing.T) {
		resumedAt := base.Add(21 * time.Minute)
		queued := gatewayTaskView{
			ID:        "task_legacy_q",
			Status:    "queued",
			ServerNow: resumedAt.UnixMilli(),
			CreatedAt: base.UnixMilli(),
		}
		relay := &fakeRelay{polls: []any{queued, gatewayTaskView{ID: "task_legacy_q", Status: "succeeded", Text: "Too late."}}}
		relay.serve(t)

		p := newTestProc(t)
		p.now = func() time.Time { return resumedAt }
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		o := p.runGatewayPoll(ctx, newRun(time.Duration(core.AuditGatewayTimeoutSecs)*time.Second),
			agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit it.", GatewayQueueMax: 1200, GatewayRunMax: 1500},
			&gatewayPollState{
				work:   t.TempDir(),
				prompt: "Audit it.",
				result: map[string]any{"cli": gatewayCLI},
				view:   &gatewayTaskView{ID: "task_legacy_q", Status: "queued"},
			})
		res, _ := o.Result.(map[string]any)
		_, asked, cancels := relay.counts()
		if o.State != "failed" || res["gateway_error"] != "queued_too_long" || cancels != 1 || asked != 1 {
			t.Fatalf("legacy queued checkpoint without QueuedSince must cancel from CreatedAt: outcome=%+v res=%v asked=%d cancels=%d", o, res, asked, cancels)
		}
	})

	// Sibling of #5915.2: interrupted resend (sent > 0) resumed in "unknown"
	// status uses TaskSince (attempt 1's start), not job StartedAt (attempt 0).
	t.Run("resumed unknown task after interrupted resend measures from TaskSince not job StartedAt", func(t *testing.T) {
		// Job started at base; attempt 1 started at base+25m; resumed at base+30m.
		// Poll 1 at base+35m (10m into attempt 1, < 20m runMax) must NOT cancel;
		// Poll 2 succeeds! (Previously using job StartedAt=base gave 35m >= 20m and falsely cancelled.)
		attempt1Start := base.Add(25 * time.Minute)
		poll1At := base.Add(35 * time.Minute)
		unk := gatewayTaskView{
			ID:        "task_resent_unk",
			Status:    "unknown",
			ServerNow: poll1At.UnixMilli(),
			CreatedAt: attempt1Start.UnixMilli(),
		}
		done := gatewayTaskView{ID: "task_resent_unk", Status: "succeeded", Text: "OK"}
		relay := &fakeRelay{polls: []any{unk, done}}
		relay.serve(t)

		p := newTestProc(t)
		p.now = func() time.Time {
			_, asked, _ := relay.counts()
			if asked == 0 {
				return base.Add(30 * time.Minute)
			}
			return poll1At
		}
		inRaw, _ := json.Marshal(agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit it.", GatewayQueueMax: 1200, GatewayRunMax: 1200})
		cp := gatewayCheckpoint{
			Job:       claimedJob{ID: 13, Kind: "audit", Timeout: core.AuditGatewayTimeoutSecs, Input: inRaw},
			Lane:      laneGateway,
			WorkDir:   t.TempDir(),
			Prompt:    "Audit it.",
			Result:    map[string]any{"cli": gatewayCLI},
			View:      gatewayTaskView{ID: "task_resent_unk", Status: "unknown"},
			Sent:      1,
			TaskSince: attempt1Start,
			StartedAt: base,
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		o := p.execResumedGatewayAudit(ctx, newRun(time.Duration(core.AuditGatewayTimeoutSecs)*time.Second), cp)
		_, asked, cancels := relay.counts()
		if o.State != "done" || cancels != 0 || asked != 2 {
			t.Fatalf("resent unknown task within its own runMax must complete: outcome=%+v asked=%d cancels=%d", o, asked, cancels)
		}
	})
}
