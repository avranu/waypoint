package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "README.md")
	run("commit", "-m", "init")
	return dir
}

func TestExecAutopilotStartT3(t *testing.T) {
	repo := initTestGitRepo(t)

	var typedBody map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/wanted"):
			_, _ = w.Write([]byte(`{"wanted":true}`))
		case strings.HasSuffix(r.URL.Path, "/typed"):
			_ = json.NewDecoder(r.Body).Decode(&typedBody)
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	origLook := lookPathT3
	origRunT3 := runT3
	origNext := runWpNext
	defer func() {
		lookPathT3 = origLook
		runT3 = origRunT3
		runWpNext = origNext
	}()

	lookPathT3 = func() (string, error) { return "/usr/local/bin/t3", nil }
	var nextEnv []string
	runWpNext = func(_ context.Context, _ string, env []string, key, how string) (string, error) {
		nextEnv = env
		return "Task brief for " + key + " (" + how + ")", nil
	}

	var t3Calls [][]string
	var t3Stdin string
	attempt := 0
	runT3 = func(_ context.Context, _ string, _ []string, stdin []byte, args ...string) (string, error) {
		t3Calls = append(t3Calls, slices.Clone(args))
		if len(args) >= 2 && args[0] == "thread" && args[1] == "start" {
			t3Stdin = string(stdin)
			attempt++
			if attempt == 1 {
				return "project not found for path", errors.New("exit status 1")
			}
			return `{"threadId":"thr_neon_123456","worktreePath":""}`, nil
		}
		if len(args) >= 2 && args[0] == "project" && args[1] == "add" {
			return `{"projectId":"proj_1"}`, nil
		}
		return "", errors.New("unexpected t3 call")
	}

	p := &runnerProc{
		c:       &cli{dir: t.TempDir(), cfg: Config{Server: srv.URL, Token: "tok"}},
		allowed: []string{repo},
	}
	run := newRun(time.Minute)
	run.id, run.token = 42, "job_tok"
	out := p.execAutopilotStart(context.Background(), run, autopilotJob{
		Dir:   repo,
		Key:   "WP-2241",
		Title: "Add multi-pool quota and T3 autopilot",
		Agent: "google/antigravity",
		Model: "t3/antigravity/gemini-4-neon",
		Step:  99,
	})
	if out.State != "done" {
		t.Fatalf("outcome state = %q (err=%s), want done", out.State, out.Error)
	}
	res, ok := out.Result.(autopilotResult)
	if !ok || res.Outcome != "started" || res.Via != "t3" || res.T3ThreadID != "thr_neon_123456" {
		t.Fatalf("result = %+v, want Outcome=started Via=t3 T3ThreadID=thr_neon_123456", out.Result)
	}
	// The server keeps the branch on the step (next_branch, WP-2334).
	if res.Branch != "autopilot-wp-2241" {
		t.Errorf("result branch = %q, want the branch the start made", res.Branch)
	}
	if !slices.Contains(nextEnv, "WAYPOINT_PRESTART=1") {
		t.Errorf("wp next env missing WAYPOINT_PRESTART=1: %v", nextEnv)
	}
	if !slices.Contains(nextEnv, "WAYPOINT_AGENT=google/antigravity") {
		t.Errorf("wp next env missing WAYPOINT_AGENT=google/antigravity: %v", nextEnv)
	}
	if typedBody["cli_id"] != "" || !strings.Contains(typedBody["text"], "Task brief for WP-2241") {
		t.Errorf("typed record = %+v, want empty cli_id and kickoff text", typedBody)
	}
	if len(t3Calls) != 3 {
		t.Fatalf("t3Calls = %d (%v), want 3 (start, project add, retry start)", len(t3Calls), t3Calls)
	}
	startArgs := t3Calls[2]
	for _, want := range []string{"thread", "start", "--provider", "antigravity", "--model", "gemini-4-neon", "--worktree", "--branch", "autopilot-wp-2241", "--json"} {
		if !slices.Contains(startArgs, want) {
			t.Errorf("t3 start args %v missing %q", startArgs, want)
		}
	}
	if !strings.Contains(t3Stdin, "Task brief for WP-2241") {
		t.Errorf("t3 stdin = %q, want task brief", t3Stdin)
	}
}

func TestParseT3ThreadStart(t *testing.T) {
	id, wt := parseT3ThreadStart("warning: something\n{\"thread\":{\"threadId\":\"thr_1\",\"worktreePath\":\"/tmp/wt\"}}\n")
	if id != "thr_1" || wt != "/tmp/wt" {
		t.Fatalf("nested = (%q, %q), want (thr_1, /tmp/wt)", id, wt)
	}
	id, wt = parseT3ThreadStart(`{"threadId":"thr_2","worktreePath":"/tmp/wt2"}`)
	if id != "thr_2" || wt != "/tmp/wt2" {
		t.Fatalf("flat = (%q, %q), want (thr_2, /tmp/wt2)", id, wt)
	}
}

// A blocking post_worktree step can't run before T3's agent starts, so the
// T3 path holds before claiming the task or starting a thread (audit 3457.1).
func TestExecAutopilotStartT3HoldsForBlockingPostWorktree(t *testing.T) {
	repo := initTestGitRepo(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/pipeline/pre-task/"):
			_, _ = w.Write([]byte(`{"project_key":"WP","issue_key":"WP-2241","blocks":[` +
				`{"id":"deps","kind":"custom_command","label":"Install deps","phase":"post_worktree","enabled":true,"blocking":true},` +
				`{"id":"lint","kind":"custom_command","label":"Lint","phase":"post_worktree","enabled":true}]}`))
		case strings.HasSuffix(r.URL.Path, "/wanted"):
			_, _ = w.Write([]byte(`{"wanted":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	origLook, origRunT3, origNext := lookPathT3, runT3, runWpNext
	defer func() { lookPathT3, runT3, runWpNext = origLook, origRunT3, origNext }()
	lookPathT3 = func() (string, error) { return "/usr/local/bin/t3", nil }
	nextCalled := false
	runWpNext = func(context.Context, string, []string, string, string) (string, error) {
		nextCalled = true
		return "", nil
	}
	var t3Calls [][]string
	runT3 = func(_ context.Context, _ string, _ []string, _ []byte, args ...string) (string, error) {
		t3Calls = append(t3Calls, slices.Clone(args))
		return `{"threadId":"thr_1","worktreePath":""}`, nil
	}

	p := &runnerProc{
		c:       &cli{dir: t.TempDir(), cfg: Config{Server: srv.URL, Token: "tok"}},
		allowed: []string{repo},
	}
	run := newRun(time.Minute)
	run.id, run.token = 42, "job_tok"
	out := p.execAutopilotStart(context.Background(), run, autopilotJob{
		Dir: repo, Key: "WP-2241", Title: "T3 gate", Model: "t3/antigravity/gemini-4-neon", Step: 99,
	})
	res, ok := out.Result.(autopilotResult)
	if out.State != "done" || !ok || res.Outcome != "held" || res.Reason != "pre_task_blocked" {
		t.Fatalf("outcome = %+v (%+v), want held pre_task_blocked", out, out.Result)
	}
	if !strings.Contains(res.Detail, "Install deps") || strings.Contains(res.Detail, "Lint") {
		t.Errorf("detail = %q, want the blocking step named and not the advisory one", res.Detail)
	}
	if nextCalled || len(t3Calls) != 0 {
		t.Errorf("wp next called = %v, t3 calls = %v; want neither before the hold", nextCalled, t3Calls)
	}
}

// Fail closed when wp next fails (e.g. another session already took the task):
// never launch a duplicate T3 thread.
func TestExecAutopilotStartT3AbortsWhenWpNextFails(t *testing.T) {
	repo := initTestGitRepo(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/wanted"):
			_, _ = w.Write([]byte(`{"wanted":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	origLook, origRunT3, origNext := lookPathT3, runT3, runWpNext
	defer func() { lookPathT3, runT3, runWpNext = origLook, origRunT3, origNext }()
	lookPathT3 = func() (string, error) { return "/usr/local/bin/t3", nil }
	runWpNext = func(context.Context, string, []string, string, string) (string, error) {
		return "WP-2334 is being worked on by another agent", errors.New("exit status 1")
	}
	t3Started := false
	runT3 = func(_ context.Context, _ string, _ []string, _ []byte, _ ...string) (string, error) {
		t3Started = true
		return `{"threadId":"thr_dup"}`, nil
	}

	p := &runnerProc{
		c:       &cli{dir: t.TempDir(), cfg: Config{Server: srv.URL, Token: "tok"}},
		allowed: []string{repo},
	}
	run := newRun(time.Minute)
	run.id, run.token = 42, "job_tok"
	out := p.execAutopilotStart(context.Background(), run, autopilotJob{
		Dir: repo, Key: "WP-2334", Title: "Dup guard", Model: "t3/claudeAgent/claude-opus-5-5", Step: 99,
	})
	res, ok := out.Result.(autopilotResult)
	if out.State != "done" || !ok || res.Outcome != "held" || res.Reason != "claim_failed" {
		t.Fatalf("outcome = %+v (%+v), want held/claim_failed", out, out.Result)
	}
	if t3Started {
		t.Fatal("T3 thread was started even though wp next failed")
	}
}

// Fail closed when Waypoint cannot confirm the step is still wanted (e.g.
// server unreachable): never launch a T3 thread blindly.
func TestExecAutopilotStartT3FailsClosedWhenServerUnreachable(t *testing.T) {
	repo := initTestGitRepo(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/wanted") {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	origLook, origRunT3, origNext := lookPathT3, runT3, runWpNext
	defer func() { lookPathT3, runT3, runWpNext = origLook, origRunT3, origNext }()
	lookPathT3 = func() (string, error) { return "/usr/local/bin/t3", nil }
	nextCalled, t3Called := false, false
	runWpNext = func(context.Context, string, []string, string, string) (string, error) {
		nextCalled = true
		return "ok", nil
	}
	runT3 = func(_ context.Context, _ string, _ []string, _ []byte, _ ...string) (string, error) {
		t3Called = true
		return `{"threadId":"thr_x"}`, nil
	}

	p := &runnerProc{
		c:       &cli{dir: t.TempDir(), cfg: Config{Server: srv.URL, Token: "tok"}},
		allowed: []string{repo},
	}
	run := newRun(time.Minute)
	run.id, run.token = 42, "job_tok"
	out := p.execAutopilotStart(context.Background(), run, autopilotJob{
		Dir: repo, Key: "WP-2334", Title: "Unreachable guard", Model: "t3/claudeAgent/claude-opus-5-5", Step: 99,
	})
	res, ok := out.Result.(autopilotResult)
	if out.State != "done" || !ok || res.Outcome != "held" || res.Reason != "server_unreachable" {
		t.Fatalf("outcome = %+v (%+v), want held/server_unreachable", out, out.Result)
	}
	if nextCalled || t3Called {
		t.Fatalf("nextCalled=%v t3Called=%v, want neither when server unreachable", nextCalled, t3Called)
	}
}
