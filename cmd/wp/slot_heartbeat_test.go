package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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
		case <-time.After(2 * time.Second):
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
			time.Sleep(120 * time.Millisecond)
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
