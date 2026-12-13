package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// WP-2361: thisSession() and addSessionHeaders() must resolve the exact same
// session ID when a non-Claude harness (e.g. Antigravity) shares a worktree
// with a sibling Claude subagent recorded in State.Cwds. Previously,
// thisSession() checked State.Cwds before DetectEnvSessionID, causing wp ship's
// ship-news call to query the Claude subagent's session and get outcome=none.
func TestThisSessionMatchesAddSessionHeadersWithSiblingClaudeSession(t *testing.T) {
	var gotHeaders http.Header
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		_, _ = w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", ts.URL)
	t.Setenv("WAYPOINT_TOKEN", "wpt_test")
	t.Setenv("WAYPOINT_MACHINE", "box")
	t.Setenv("ANTIGRAVITY_AGENT", "1")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "agy-conv-123")
	t.Setenv("T3CODE_THREAD_ID", "thr-t3-456")
	t.Setenv("TMUX_PANE", "%9")

	c, _ := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a live Claude Code subagent that previously ran SessionStart in this worktree.
	c.state.Cwds = map[string]*cwdSession{
		"claude-subagent-999": {Session: "claude-subagent-999", Cwd: cwd, At: time.Now()},
	}

	if _, err := c.call("GET", "/api/v1/me", nil); err != nil {
		t.Fatal(err)
	}
	hdrSess := gotHeaders.Get("X-Waypoint-Session")
	thisSess := c.thisSession()
	if hdrSess != "agy-conv-123" || thisSess != "agy-conv-123" {
		t.Fatalf("session mismatch: X-Waypoint-Session=%q thisSession()=%q, want both agy-conv-123", hdrSess, thisSess)
	}
	if got := gotHeaders.Get("X-Waypoint-T3-Thread"); got != "thr-t3-456" {
		t.Errorf("X-Waypoint-T3-Thread = %q, want thr-t3-456", got)
	}
	if got := gotHeaders.Get("X-Waypoint-Tmux-Pane"); got != "%9" {
		t.Errorf("X-Waypoint-Tmux-Pane = %q, want %%9", got)
	}
}

func TestExecMessageT3DeliveryAndFallback(t *testing.T) {
	origLook := lookPathT3
	origRunT3 := runT3
	t.Cleanup(func() {
		lookPathT3 = origLook
		runT3 = origRunT3
	})
	lookPathT3 = func() (string, error) { return "/usr/local/bin/t3", nil }

	var gotArgs []string
	var gotStdin string
	var runErr error
	runT3 = func(_ context.Context, _ string, _ []string, stdin []byte, args ...string) (string, error) {
		gotArgs = slices.Clone(args)
		gotStdin = string(stdin)
		if runErr != nil {
			return "boom", runErr
		}
		return "queued", nil
	}

	p := newTestProc(t)
	p.c.dir = t.TempDir()

	// 1. Non-Claude Antigravity session delivers directly via `t3 thread send <id> -`.
	out := p.execMessage(context.Background(), newRun(time.Minute), messageJob{
		CLIID:      "agy-1",
		CLI:        "antigravity",
		T3ThreadID: "7b424380-c7b9-4d46-94e6-d3001db8f88b",
		Body:       "Waypoint, findings from your adversarial review:\n\nFix nil check",
	})
	if out.State != "done" {
		t.Fatalf("execMessage T3 = %+v, want done", out)
	}
	res, _ := out.Result.(map[string]any)
	if res["delivered"] != true || res["via"] != "t3" {
		t.Fatalf("result = %+v, want delivered:true via:t3", res)
	}
	wantArgs := []string{"thread", "send", "7b424380-c7b9-4d46-94e6-d3001db8f88b", "-"}
	if !slices.Equal(gotArgs, wantArgs) {
		t.Fatalf("t3 args = %v, want %v", gotArgs, wantArgs)
	}
	if !strings.Contains(gotStdin, "Fix nil check") {
		t.Fatalf("t3 stdin = %q, want findings", gotStdin)
	}
	if !p.c.takeRunnerMessage("agy-1", "Waypoint, findings from your adversarial review:\n\nFix nil check") {
		t.Error("expected noteRunnerMessage digest to be recorded for T3 delivery")
	}

	// 2. Invalid thread id is rejected before calling t3.
	gotArgs = nil
	bad := p.execMessage(context.Background(), newRun(time.Minute), messageJob{
		CLIID:      "agy-1",
		CLI:        "antigravity",
		T3ThreadID: "--inject",
		Body:       "hi",
	})
	if bad.State != "failed" || len(gotArgs) != 0 {
		t.Fatalf("invalid thread id = %+v (args=%v), want failed with no t3 call", bad, gotArgs)
	}

	// 3. Failure unnotes runner message and returns failed.
	runErr = errors.New("t3 daemon offline")
	fail := p.execMessage(context.Background(), newRun(time.Minute), messageJob{
		CLIID:      "agy-2",
		CLI:        "antigravity",
		T3ThreadID: "thr-fail",
		Body:       "retry me",
	})
	if fail.State != "failed" {
		t.Fatalf("failed t3 call = %+v, want failed", fail)
	}
	if p.c.takeRunnerMessage("agy-2", "retry me") {
		t.Error("failed t3 call left Posted digest behind")
	}

	// 4. Claude session with no local session file falls back to T3 when T3ThreadID is set.
	runErr = nil
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	fb := p.execMessage(context.Background(), newRun(time.Minute), messageJob{
		CLIID:      "claude-in-t3",
		CLI:        "claude",
		T3ThreadID: "thr-claude-fallback",
		Body:       "fallback message",
	})
	if fb.State != "done" {
		t.Fatalf("claude T3 fallback = %+v, want done", fb)
	}
	if !slices.Equal(gotArgs, []string{"thread", "send", "thr-claude-fallback", "-"}) {
		t.Fatalf("claude fallback args = %v", gotArgs)
	}
}

func TestExecMessageStandaloneTmuxPane(t *testing.T) {
	origTmux := runTmux
	t.Cleanup(func() { runTmux = origTmux })

	workDir := t.TempDir()
	otherDir := t.TempDir()
	var calls [][]string
	var loaded string
	metaReply := "0\t0\tcodex\t" + workDir + "\n"
	runTmux = func(_ context.Context, _ string, stdin []byte, args ...string) (string, error) {
		calls = append(calls, slices.Clone(args))
		if len(args) > 0 && args[0] == "display-message" {
			return metaReply, nil
		}
		if len(args) > 0 && args[0] == "load-buffer" {
			loaded = string(stdin)
		}
		return "", nil
	}

	p := newTestProc(t)
	p.c.dir = t.TempDir()
	out := p.execMessage(context.Background(), newRun(time.Minute), messageJob{
		CLIID:    "codex-1",
		CLI:      "codex",
		TmuxPane: "%7",
		Cwd:      workDir,
		Type:     true,
		Body:     "fix the test",
	})
	if out.State != "done" {
		t.Fatalf("standalone tmux delivery = %+v, want done", out)
	}
	res, _ := out.Result.(map[string]any)
	if res["delivered"] != true || res["via"] != "tmux" || res["pane"] != "%7" {
		t.Fatalf("result = %+v, want delivered:true via:tmux pane:%%7", res)
	}
	if loaded != "fix the test" {
		t.Fatalf("tmux buffer = %q, want 'fix the test'", loaded)
	}
	if len(calls) != 4 || calls[0][0] != "display-message" || calls[1][0] != "load-buffer" || calls[2][0] != "paste-buffer" || calls[3][0] != "send-keys" {
		t.Fatalf("unexpected tmux calls: %v", calls)
	}

	// Copy-mode, dead pane, interactive shell, and cwd mismatch all fail cleanly without pasting.
	for _, tc := range []struct {
		name string
		meta string
	}{
		{"copy-mode", "0\t1\tcodex\t" + workDir},
		{"dead", "1\t0\tcodex\t" + workDir},
		{"bash", "0\t0\tbash\t" + workDir},
		{"login-zsh", "0\t0\t-zsh\t" + workDir},
		{"cwd-mismatch", "0\t0\tcodex\t" + otherDir},
	} {
		calls = nil
		metaReply = tc.meta
		if out := p.execMessage(context.Background(), newRun(time.Minute), messageJob{
			CLIID: "codex-1", CLI: "codex", TmuxPane: "%7", Cwd: workDir, Type: true, Body: "no paste",
		}); out.State != "failed" || len(calls) != 1 {
			t.Fatalf("%s pane = %+v (calls=%v), want failed after display-message", tc.name, out, calls)
		}
	}
}

func TestShipWorkAdvisoryNoticeAndQualityWarningsStillWait(t *testing.T) {
	no := false
	c, out, calls := waitEnv(t, waitingAnswer(), say(map[string]any{"outcome": "findings", "text": "Audit: 1 finding\nfix bug"}))
	held := &openedPR{
		Held:             "Pushed t3/abc. Waypoint reviews WP-9 before its pull request; findings that need you come to this session. Nothing more to run: end your turn.",
		HeldNeedsAgent:   &no,
		Notice:           "Stacked on main",
		NoticeNeedsAgent: &no,
		QualityWarnings:  []string{"[ui_screenshots] Rendered UI files changed but no verification screenshot is attached"},
	}
	if _, err := shipWorkHeld(t, c, held); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if calls.Load() != 2 || !strings.Contains(s, "fix bug") || !strings.Contains(s, "[ui_screenshots]") || !strings.Contains(s, "Notice: Stacked on main") {
		t.Fatalf("expected wait + findings + advisory notes (calls=%d):\n%s", calls.Load(), s)
	}
}

func TestShipWorkActionNoticeNeverSaysNothingMoreToRun(t *testing.T) {
	no, yes := false, true
	c, out, calls := waitEnv(t, waitingAnswer())
	held := &openedPR{
		Held:             "Pushed t3/abc. Waypoint reviews WP-9 before its pull request and opens the pull request itself when the review leaves nothing for you to do; findings that need you come to this session. Nothing more to run: end your turn.",
		HeldNeedsAgent:   &no,
		Notice:           "Run `wp relate WP-9 follows WP-1` to classify the relation.",
		NoticeNeedsAgent: &yes,
	}
	if _, err := shipWorkHeld(t, c, held); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if calls.Load() != 0 {
		t.Fatalf("expected no wait when NoticeNeedsAgent=true, got %d calls", calls.Load())
	}
	if strings.Contains(s, "Nothing more to run: end your turn") {
		t.Fatalf("early-return ship output still told agent 'Nothing more to run: end your turn':\n%s", s)
	}
	if !strings.Contains(s, "Notice: Run `wp relate WP-9 follows WP-1`") || !strings.Contains(s, "Handle the notice above") {
		t.Fatalf("missing notice or recovery guidance:\n%s", s)
	}
}
