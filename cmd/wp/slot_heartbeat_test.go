package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func initSlotHeartbeatGitRepo(t *testing.T, branch, remote string) string {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", branch)
	runGit("remote", "add", "origin", remote)
	return dir
}

func TestSlotHeartbeatSendsBranchAndStopsCleanly(t *testing.T) {
	slotEnv(t)
	t.Setenv(slotHeldEnv, "")
	t.Setenv(runnerJobEnv, "")
	t.Setenv(slotHeartbeatEnv, "")
	t.Setenv("WAYPOINT_AGENT", "google/antigravity")
	t.Setenv("WAYPOINT_SESSION", "slot-hb-sess-1")
	t.Setenv("WAYPOINT_TOKEN", "tok-test")

	repoDir := initSlotHeartbeatGitRepo(t, "feat/slot-hb", "https://git.example.com/me/app.git")
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(repoDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	oldInit, oldInt := slotHeartbeatInitial, slotHeartbeatInterval
	slotHeartbeatInitial = 20 * time.Millisecond
	slotHeartbeatInterval = 30 * time.Millisecond
	t.Cleanup(func() {
		slotHeartbeatInitial = oldInit
		slotHeartbeatInterval = oldInt
	})

	type hbReq struct {
		Session string
		Branch  string
		Repo    string
		BodyBr  string
		BodyRp  string
	}
	var mu sync.Mutex
	var reqs []hbReq
	gotTwo := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/v1/sessions/heartbeat" {
			http.NotFound(w, r)
			return
		}
		var body struct {
			Branch string `json:"branch"`
			Repo   string `json:"repo"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		reqs = append(reqs, hbReq{
			Session: r.Header.Get("X-Waypoint-Session"),
			Branch:  r.Header.Get("X-Waypoint-Branch"),
			Repo:    r.Header.Get("X-Waypoint-Repo"),
			BodyBr:  body.Branch,
			BodyRp:  body.Repo,
		})
		n := len(reqs)
		mu.Unlock()
		if n == 2 {
			select {
			case gotTwo <- struct{}{}:
			default:
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"session":1}`))
	}))
	defer srv.Close()
	t.Setenv("WAYPOINT_SERVER", srv.URL)

	var out, errb bytes.Buffer
	c := &cli{out: &out, err: &errb}
	code, err := c.runInSlotDoWith("hbtest", 1, slotRun{}, "", nil, nil, func(ctx context.Context, env []string) (int, error) {
		select {
		case <-gotTwo:
		case <-time.After(15 * time.Second):
			t.Error("timed out waiting for 2 slot heartbeats")
		}
		return 0, nil
	})
	if err != nil || code != 0 {
		t.Fatalf("runInSlotDoWith: code=%d err=%v", code, err)
	}

	mu.Lock()
	afterExit := len(reqs)
	first := hbReq{}
	if afterExit > 0 {
		first = reqs[0]
	}
	mu.Unlock()
	if afterExit < 2 {
		t.Fatalf("expected >=2 heartbeats, got %d", afterExit)
	}
	if first.Session != "slot-hb-sess-1" || first.Branch != "feat/slot-hb" || first.Repo != "me/app" ||
		first.BodyBr != "feat/slot-hb" || first.BodyRp != "me/app" {
		t.Fatalf("unexpected heartbeat payload/headers: %+v", first)
	}

	// Verify heartbeat goroutine stopped cleanly after exit (no further requests).
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	later := len(reqs)
	mu.Unlock()
	if later != afterExit {
		t.Fatalf("heartbeats continued after slot exit: before=%d later=%d", afterExit, later)
	}
}

func TestSlotHeartbeatSkipsInRunnerJobAndStopsOn404(t *testing.T) {
	slotEnv(t)
	t.Setenv(slotHeldEnv, "")
	t.Setenv("WAYPOINT_AGENT", "google/antigravity")
	t.Setenv("WAYPOINT_SESSION", "slot-hb-sess-2")
	t.Setenv("WAYPOINT_TOKEN", "tok-test")

	oldInit, oldInt := slotHeartbeatInitial, slotHeartbeatInterval
	slotHeartbeatInitial = 15 * time.Millisecond
	slotHeartbeatInterval = 20 * time.Millisecond
	t.Cleanup(func() {
		slotHeartbeatInitial = oldInit
		slotHeartbeatInterval = oldInt
	})

	t.Run("skips when WAYPOINT_RUNNER_JOB is set", func(t *testing.T) {
		t.Setenv(runnerJobEnv, "123")
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		t.Setenv("WAYPOINT_SERVER", srv.URL)

		var out, errb bytes.Buffer
		c := &cli{out: &out, err: &errb}
		_, err := c.runInSlotDoWith("hbskip", 1, slotRun{}, "", nil, nil, func(ctx context.Context, env []string) (int, error) {
			time.Sleep(80 * time.Millisecond)
			return 0, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if n := hits.Load(); n != 0 {
			t.Fatalf("expected 0 heartbeats inside runner job, got %d", n)
		}
	})

	t.Run("stops cleanly on 404 from older server", func(t *testing.T) {
		t.Setenv(runnerJobEnv, "")
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			http.NotFound(w, r)
		}))
		defer srv.Close()
		t.Setenv("WAYPOINT_SERVER", srv.URL)

		var out, errb bytes.Buffer
		c := &cli{out: &out, err: &errb}
		_, err := c.runInSlotDoWith("hb404", 1, slotRun{}, "", nil, nil, func(ctx context.Context, env []string) (int, error) {
			// Wait for the first heartbeat to land rather than for a fixed
			// time, so a starved goroutine can't see zero requests (audit
			// 4742.26); then give the loop several intervals to (wrongly) send
			// a second one before the command ends.
			deadline := time.Now().Add(5 * time.Second)
			for hits.Load() == 0 && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			time.Sleep(5 * slotHeartbeatInterval)
			return 0, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if n := hits.Load(); n != 1 {
			t.Fatalf("expected heartbeat loop to stop after single 404, got %d requests", n)
		}
	})
}

func runGitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func initCommittedGitRepo(t *testing.T, branch, remote string) string {
	t.Helper()
	dir := t.TempDir()
	runGitIn(t, dir, "init", "-b", branch)
	runGitIn(t, dir, "config", "user.email", "test@example.com")
	runGitIn(t, dir, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitIn(t, dir, "add", "README.md")
	runGitIn(t, dir, "commit", "-m", "init")
	if remote != "" {
		runGitIn(t, dir, "remote", "add", "origin", remote)
	}
	return dir
}

// Audit 4743.27: Heartbeat cadence must stay well under half of core.LiveSessionFresh
// so a single missed tick cannot cause a false stale-session window.
func TestSlotHeartbeatIntervalUnderHalfLiveSessionFresh(t *testing.T) {
	if slotHeartbeatInterval <= 0 || slotHeartbeatInterval*2 >= core.LiveSessionFresh {
		t.Fatalf("slotHeartbeatInterval=%v must satisfy 0 < 2*interval < core.LiveSessionFresh (%v)",
			slotHeartbeatInterval, core.LiveSessionFresh)
	}
}

// Audit 4743.7: Switching branches mid-run is reflected on the next heartbeat tick
// in both the JSON payload and X-Waypoint-Branch header.
func TestSlotHeartbeatRefreshesBranchMidRun(t *testing.T) {
	slotEnv(t)
	t.Setenv(slotHeldEnv, "")
	t.Setenv(runnerJobEnv, "")
	t.Setenv(slotHeartbeatEnv, "")
	t.Setenv("WAYPOINT_AGENT", "google/antigravity")
	t.Setenv("WAYPOINT_SESSION", "slot-hb-branch-switch")
	t.Setenv("WAYPOINT_TOKEN", "tok-test")

	repoDir := initCommittedGitRepo(t, "feat/before-switch", "https://git.example.com/me/app.git")
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(repoDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	oldInit, oldInt := slotHeartbeatInitial, slotHeartbeatInterval
	slotHeartbeatInitial = 15 * time.Millisecond
	slotHeartbeatInterval = 25 * time.Millisecond
	t.Cleanup(func() {
		slotHeartbeatInitial = oldInit
		slotHeartbeatInterval = oldInt
	})

	sawBefore := make(chan struct{}, 1)
	sawAfter := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Branch string `json:"branch"`
			Repo   string `json:"repo"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		hdrBranch := r.Header.Get("X-Waypoint-Branch")
		if body.Branch == "feat/before-switch" && hdrBranch == "feat/before-switch" {
			select {
			case sawBefore <- struct{}{}:
			default:
			}
		}
		if body.Branch == "feat/after-switch" && hdrBranch == "feat/after-switch" {
			select {
			case sawAfter <- struct{}{}:
			default:
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"session":1}`))
	}))
	defer srv.Close()
	t.Setenv("WAYPOINT_SERVER", srv.URL)

	var out, errb bytes.Buffer
	c := &cli{out: &out, err: &errb}
	code, err := c.runInSlotDoWith("hbswitch", 1, slotRun{}, "", nil, nil, func(ctx context.Context, env []string) (int, error) {
		select {
		case <-sawBefore:
		case <-time.After(15 * time.Second):
			t.Error("timed out waiting for initial branch heartbeat")
			return 0, nil
		}
		runGitIn(t, repoDir, "checkout", "-b", "feat/after-switch")
		select {
		case <-sawAfter:
		case <-time.After(15 * time.Second):
			t.Error("timed out waiting for switched branch heartbeat")
		}
		return 0, nil
	})
	if err != nil || code != 0 {
		t.Fatalf("runInSlotDoWith: code=%d err=%v", code, err)
	}
}

// Audit 4743.11: WAYPOINT_SLOT_HEARTBEAT=off opt-out, 5xx continue-on-error, and
// concurrent -race safety with sessionGitHeaders/harnessModelEffort.
func TestSlotHeartbeatOptOut5xxAndConcurrentRace(t *testing.T) {
	slotEnv(t)
	t.Setenv(slotHeldEnv, "")
	t.Setenv(runnerJobEnv, "")
	t.Setenv("WAYPOINT_AGENT", "google/antigravity")
	t.Setenv("WAYPOINT_SESSION", "slot-hb-misc")
	t.Setenv("WAYPOINT_TOKEN", "tok-test")

	oldInit, oldInt := slotHeartbeatInitial, slotHeartbeatInterval
	slotHeartbeatInitial = 15 * time.Millisecond
	slotHeartbeatInterval = 20 * time.Millisecond
	t.Cleanup(func() {
		slotHeartbeatInitial = oldInit
		slotHeartbeatInterval = oldInt
	})

	t.Run("WAYPOINT_SLOT_HEARTBEAT=off disables heartbeats", func(t *testing.T) {
		t.Setenv(slotHeartbeatEnv, "off")
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		t.Setenv("WAYPOINT_SERVER", srv.URL)

		var out, errb bytes.Buffer
		c := &cli{out: &out, err: &errb}
		_, err := c.runInSlotDoWith("hboff", 1, slotRun{}, "", nil, nil, func(ctx context.Context, env []string) (int, error) {
			time.Sleep(80 * time.Millisecond)
			return 0, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if n := hits.Load(); n != 0 {
			t.Fatalf("expected 0 heartbeats with WAYPOINT_SLOT_HEARTBEAT=off, got %d", n)
		}
	})

	t.Run("continues sending after transient 5xx response", func(t *testing.T) {
		t.Setenv(slotHeartbeatEnv, "")
		var hits atomic.Int32
		gotRetry := make(chan struct{}, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := hits.Add(1)
			if n == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"transient"}`))
				return
			}
			select {
			case gotRetry <- struct{}{}:
			default:
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"session":1}`))
		}))
		defer srv.Close()
		t.Setenv("WAYPOINT_SERVER", srv.URL)

		var out, errb bytes.Buffer
		c := &cli{out: &out, err: &errb}
		_, err := c.runInSlotDoWith("hb5xx", 1, slotRun{}, "", nil, nil, func(ctx context.Context, env []string) (int, error) {
			select {
			case <-gotRetry:
			case <-time.After(15 * time.Second):
				t.Error("heartbeat loop stopped after transient 500")
			}
			return 0, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if hits.Load() < 2 {
			t.Fatalf("expected >=2 requests across 500, got %d", hits.Load())
		}
	})

	t.Run("concurrent overlap with sessionGitHeaders and harnessModelEffort", func(t *testing.T) {
		t.Setenv(slotHeartbeatEnv, "")
		repoDir := initCommittedGitRepo(t, "feat/race", "https://git.example.com/me/app.git")
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(repoDir); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"session":1}`))
		}))
		defer srv.Close()
		t.Setenv("WAYPOINT_SERVER", srv.URL)

		var out, errb bytes.Buffer
		c := &cli{out: &out, err: &errb}
		stop := c.startSlotHeartbeat(context.Background())
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 20 {
					_, _ = c.sessionGitHeaders(t.Context(), repoDir)
					_, _ = c.harnessModelEffort("antigravity", "slot-hb-misc")
				}
			}()
		}
		wg.Wait()
		// A busy machine can take longer over the first heartbeat's git calls
		// than the overlap lasts.
		for deadline := time.Now().Add(10 * time.Second); hits.Load() == 0 && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond)
		}
		stop()
		if hits.Load() == 0 {
			t.Fatal("expected at least one heartbeat during concurrent test")
		}
	})
}

// Audit 4743.5 & 4743.17: Unit tests for refreshSessionGitHeaders/sessionGitHeaders and
// addSessionHeaders covering mid-rebase head-name recovery, truly detached HEAD,
// repo without remote, non-git cwd, per-dir caching, and WAYPOINT_RUNNER_JOB.
func TestSessionGitHeadersAndAddSessionHeaders(t *testing.T) {
	t.Run("mid-rebase recovers branch from rebase-merge and rebase-apply", func(t *testing.T) {
		for _, sub := range []string{"rebase-merge", "rebase-apply"} {
			t.Run(sub, func(t *testing.T) {
				dir := initCommittedGitRepo(t, "feat/rebasing", "https://git.example.com/me/app.git")
				runGitIn(t, dir, "checkout", "--detach", "HEAD")
				rebaseDir := filepath.Join(dir, ".git", sub)
				if err := os.MkdirAll(rebaseDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(rebaseDir, "head-name"), []byte("refs/heads/feat/rebasing\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				repo, branch := (&cli{}).refreshSessionGitHeaders(t.Context(), dir)
				if repo != "me/app" || branch != "feat/rebasing" {
					t.Fatalf("git headers(%s) = (%q, %q), want (me/app, feat/rebasing)", sub, repo, branch)
				}
			})
		}
	})

	t.Run("truly detached HEAD returns empty branch and omits X-Waypoint-Branch", func(t *testing.T) {
		dir := initCommittedGitRepo(t, "feat/detached", "https://git.example.com/me/app.git")
		runGitIn(t, dir, "checkout", "--detach", "HEAD")
		repo, branch := (&cli{}).refreshSessionGitHeaders(t.Context(), dir)
		if repo != "me/app" || branch != "" {
			t.Fatalf("truly detached git headers = (%q, %q), want (me/app, \"\")", repo, branch)
		}

		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(dir); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })
		t.Setenv(runnerJobEnv, "")
		t.Setenv("WAYPOINT_SESSION", "det-sess")
		t.Setenv("WAYPOINT_AGENT", "google/antigravity")

		c := &cli{}
		req, err := http.NewRequest("GET", "http://example.test/api/v1/issues", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer tok")
		c.addSessionHeaders(req)
		if got := req.Header.Get("X-Waypoint-Branch"); got != "" {
			t.Fatalf("expected empty X-Waypoint-Branch on detached HEAD, got %q", got)
		}
		if got := req.Header.Get("X-Waypoint-Repo"); got != "me/app" {
			t.Fatalf("X-Waypoint-Repo = %q, want me/app", got)
		}
	})

	t.Run("repo without remote returns branch and empty repo", func(t *testing.T) {
		dir := initCommittedGitRepo(t, "feat/no-remote", "")
		repo, branch := (&cli{}).refreshSessionGitHeaders(t.Context(), dir)
		if repo != "" || branch != "feat/no-remote" {
			t.Fatalf("no-remote git headers = (%q, %q), want (\"\", feat/no-remote)", repo, branch)
		}
	})

	t.Run("non-git cwd returns empty repo and branch", func(t *testing.T) {
		dir := t.TempDir()
		repo, branch := (&cli{}).refreshSessionGitHeaders(t.Context(), dir)
		if repo != "" || branch != "" {
			t.Fatalf("non-git git headers = (%q, %q), want (\"\", \"\")", repo, branch)
		}
	})

	// Audit 4742.5: a bare repository and a .git directory have a HEAD but are
	// no work tree, so the headers say nothing there, as gitInfo does.
	t.Run("bare repo and .git dir return empty repo and branch", func(t *testing.T) {
		dir := initCommittedGitRepo(t, "feat/inside", "https://git.example.com/me/app.git")
		bare := t.TempDir()
		runGitIn(t, bare, "init", "--bare", "-b", "feat/bare")
		runGitIn(t, bare, "remote", "add", "origin", "https://git.example.com/me/app.git")
		for _, d := range []string{bare, filepath.Join(dir, ".git")} {
			repo, branch := (&cli{}).refreshSessionGitHeaders(t.Context(), d)
			if repo != "" || branch != "" {
				t.Errorf("git headers in %s = (%q, %q), want none", d, repo, branch)
			}
			if r, b, _ := gitInfo(d); r != "" || b != "" {
				t.Errorf("gitInfo in %s = (%q, %q), want none", d, r, b)
			}
		}
	})

	t.Run("per-dir cache hit until refresh or dir change", func(t *testing.T) {
		dir1 := initCommittedGitRepo(t, "feat/cache-1", "https://git.example.com/me/app1.git")
		dir2 := initCommittedGitRepo(t, "feat/cache-2", "https://git.example.com/me/app2.git")
		c := &cli{}
		repo, branch := c.sessionGitHeaders(t.Context(), dir1)
		if repo != "me/app1" || branch != "feat/cache-1" {
			t.Fatalf("first sessionGitHeaders = (%q, %q)", repo, branch)
		}
		// Switch branch on disk; cached call must return old branch until refreshed.
		runGitIn(t, dir1, "checkout", "-b", "feat/cache-1-new")
		repo, branch = c.sessionGitHeaders(t.Context(), dir1)
		if repo != "me/app1" || branch != "feat/cache-1" {
			t.Fatalf("expected cached branch feat/cache-1, got (%q, %q)", repo, branch)
		}
		repo, branch = c.refreshSessionGitHeaders(t.Context(), dir1)
		if repo != "me/app1" || branch != "feat/cache-1-new" {
			t.Fatalf("refreshSessionGitHeaders = (%q, %q), want (me/app1, feat/cache-1-new)", repo, branch)
		}
		// Different directory bypasses cache.
		repo, branch = c.sessionGitHeaders(t.Context(), dir2)
		if repo != "me/app2" || branch != "feat/cache-2" {
			t.Fatalf("dir2 sessionGitHeaders = (%q, %q), want (me/app2, feat/cache-2)", repo, branch)
		}
	})

	t.Run("WAYPOINT_RUNNER_JOB suppresses git headers", func(t *testing.T) {
		dir := initCommittedGitRepo(t, "feat/runner-suppress", "https://git.example.com/me/app.git")
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(dir); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })
		t.Setenv(runnerJobEnv, "99")
		t.Setenv("WAYPOINT_SESSION", "runner-sess")
		t.Setenv("WAYPOINT_AGENT", "google/antigravity")

		c := &cli{}
		req, err := http.NewRequest("GET", "http://example.test/api/v1/issues", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer tok")
		c.addSessionHeaders(req)
		if req.Header.Get("X-Waypoint-Session") != "runner-sess" {
			t.Fatalf("expected X-Waypoint-Session still set, got %q", req.Header.Get("X-Waypoint-Session"))
		}
		if req.Header.Get("X-Waypoint-Branch") != "" || req.Header.Get("X-Waypoint-Repo") != "" {
			t.Fatalf("expected git headers suppressed under WAYPOINT_RUNNER_JOB, got branch=%q repo=%q",
				req.Header.Get("X-Waypoint-Branch"), req.Header.Get("X-Waypoint-Repo"))
		}
	})
}

// Audit 4742.20: the heartbeat starts before the slot is taken, so a run that
// is still queued behind another holder keeps its session fresh.
func TestSlotHeartbeatWhileQueuedForSlot(t *testing.T) {
	slotEnv(t)
	t.Setenv(slotHeldEnv, "")
	t.Setenv(runnerJobEnv, "")
	t.Setenv(slotHeartbeatEnv, "")
	t.Setenv("WAYPOINT_AGENT", "google/antigravity")
	t.Setenv("WAYPOINT_SESSION", "slot-hb-queued")
	t.Setenv("WAYPOINT_TOKEN", "tok-test")

	oldInit, oldInt := slotHeartbeatInitial, slotHeartbeatInterval
	slotHeartbeatInitial = 10 * time.Millisecond
	slotHeartbeatInterval = 20 * time.Millisecond
	t.Cleanup(func() {
		slotHeartbeatInitial = oldInit
		slotHeartbeatInterval = oldInt
	})

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path == "/api/v1/sessions/heartbeat" {
			hits.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"session":1}`))
	}))
	defer srv.Close()
	t.Setenv("WAYPOINT_SERVER", srv.URL)

	holder, err := acquireSlot(context.Background(), "tests", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	var ran atomic.Bool
	done := make(chan error, 1)
	go func() {
		var out, errb bytes.Buffer
		c := &cli{out: &out, err: &errb}
		_, err := c.runInSlotDoWith("tests", 1, slotRun{}, "", nil, nil, func(context.Context, []string) (int, error) {
			ran.Store(true)
			return 0, nil
		})
		done <- err
	}()

	deadline := time.Now().Add(5 * time.Second)
	for hits.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if hits.Load() < 2 {
		holder.release()
		t.Fatalf("queued run sent %d heartbeats while waiting for the slot, want >=2", hits.Load())
	}
	if ran.Load() {
		t.Fatal("the queued command ran while the slot was held")
	}
	holder.release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("queued run never finished after the slot was released")
	}
	if !ran.Load() {
		t.Fatal("the queued command never ran")
	}
}

// hangingGit puts a git first on PATH that answers until hang is called. From
// then on it never does, and its child keeps its output open; ran is a file
// that exists once a hanging one was started.
func hangingGit(t *testing.T) (hang func(), ran string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as git")
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	flag := filepath.Join(bin, "hang")
	ran = filepath.Join(bin, "ran")
	script := "#!/bin/sh\nif [ ! -e '" + flag + "' ]; then exec '" + git + "' \"$@\"; fi\n: > '" + ran + "'\nsleep 20\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil { // #nosec G306 -- a test's own script must be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() {
		if err := os.WriteFile(flag, nil, 0o600); err != nil {
			t.Error(err)
		}
	}, ran
}

// PR 815 c10468: a git that hangs under the heartbeat must not keep `wp slot`
// or `wp test` from exiting once its command is done.
func TestSlotExitsWhenHeartbeatGitHangs(t *testing.T) {
	slotEnv(t)
	t.Setenv(slotHeldEnv, "")
	t.Setenv(runnerJobEnv, "")
	t.Setenv(slotHeartbeatEnv, "")
	t.Setenv("WAYPOINT_AGENT", "google/antigravity")
	t.Setenv("WAYPOINT_SESSION", "slot-hang-sess")
	t.Setenv("WAYPOINT_TOKEN", "tok-test")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	oldInit, oldInt := slotHeartbeatInitial, slotHeartbeatInterval
	slotHeartbeatInitial, slotHeartbeatInterval = 10*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { slotHeartbeatInitial, slotHeartbeatInterval = oldInit, oldInt })
	hang, ran := hangingGit(t)

	var out, errb bytes.Buffer
	c := &cli{out: &out, err: &errb}
	var finished time.Time
	code, err := c.runInSlotDoWith("hangtest", 1, slotRun{}, "", nil, nil, func(ctx context.Context, env []string) (int, error) {
		hang()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			if _, err := os.Stat(ran); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Error("the heartbeat never ran git")
				break
			}
		}
		finished = time.Now()
		return 0, nil
	})
	if err != nil || code != 0 {
		t.Fatalf("runInSlotDoWith: code=%d err=%v", code, err)
	}
	if took := time.Since(finished); took > 10*time.Second {
		t.Fatalf("slot exit took %s after the command finished, waiting on the heartbeat's git", took)
	}
}

// A hung git costs a command one bounded wait, however many requests it
// makes, and doesn't wipe a branch read before.
func TestSessionGitHeadersBoundedWhenGitHangs(t *testing.T) {
	dir := initCommittedGitRepo(t, "feat/known", "https://git.example.com/me/app.git")
	known := &cli{}
	if repo, branch := known.sessionGitHeaders(t.Context(), dir); repo != "me/app" || branch != "feat/known" {
		t.Fatalf("git headers = (%q, %q)", repo, branch)
	}
	hang, _ := hangingGit(t)
	hang()
	old := sessionGitTimeout
	sessionGitTimeout = 100 * time.Millisecond
	t.Cleanup(func() { sessionGitTimeout = old })

	if repo, branch := known.refreshSessionGitHeaders(t.Context(), dir); repo != "me/app" || branch != "feat/known" {
		t.Errorf("refresh under a hung git = (%q, %q), want what was known", repo, branch)
	}
	fresh := &cli{}
	start := time.Now()
	if repo, branch := fresh.sessionGitHeaders(t.Context(), dir); repo != "" || branch != "" {
		t.Errorf("hung git headers = (%q, %q), want none", repo, branch)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("hung git held the request for %s", took)
	}
	if !fresh.gitHeaderSet {
		t.Error("a hung read isn't cached, so every request waits again")
	}

	// A caller that gave up says nothing about git: the next one asks again.
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	again := &cli{}
	again.sessionGitHeaders(gone, dir)
	if again.gitHeaderSet {
		t.Error("a cancelled caller's read was cached")
	}
}

// Audit 4823.3: a git slower than the heartbeat's whole request budget costs
// the heartbeat its branch, not the request that keeps the session alive.
func TestSlotHeartbeatLandsWhenGitHangs(t *testing.T) {
	slotEnv(t)
	t.Setenv(slotHeldEnv, "")
	t.Setenv(runnerJobEnv, "")
	t.Setenv(slotHeartbeatEnv, "")
	t.Setenv("WAYPOINT_AGENT", "google/antigravity")
	t.Setenv("WAYPOINT_SESSION", "slot-slow-git-sess")
	t.Setenv("WAYPOINT_TOKEN", "tok-test")
	landed := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/sessions/heartbeat" {
			select {
			case landed <- struct{}{}:
			default:
			}
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	oldInit, oldInt, oldReq, oldGit := slotHeartbeatInitial, slotHeartbeatInterval, slotHeartbeatRequest, sessionGitTimeout
	slotHeartbeatInitial, slotHeartbeatInterval = 10*time.Millisecond, 10*time.Millisecond
	slotHeartbeatRequest, sessionGitTimeout = time.Second, 1500*time.Millisecond
	t.Cleanup(func() {
		slotHeartbeatInitial, slotHeartbeatInterval, slotHeartbeatRequest, sessionGitTimeout = oldInit, oldInt, oldReq, oldGit
	})
	hang, _ := hangingGit(t)
	hang()

	var out, errb bytes.Buffer
	stop := (&cli{out: &out, err: &errb}).startSlotHeartbeat(t.Context())
	defer stop()
	select {
	case <-landed:
	case <-time.After(20 * time.Second):
		t.Fatal("no heartbeat reached the server while git hung")
	}
}
