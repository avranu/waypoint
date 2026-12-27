package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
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
	// With WAYPOINT_AGENT=none (a person running inside an agent shell),
	// thisSession() must NOT return the Antigravity env session id (Audit 4389.10).
	t.Setenv("WAYPOINT_AGENT", "none")
	if got := c.thisSession(); got != "claude-subagent-999" {
		t.Fatalf("WAYPOINT_AGENT=none thisSession() = %q, want cwd session claude-subagent-999 (not agy-conv-123)", got)
	}
}

// With no WAYPOINT_SESSION, a Claude Code shell is CLAUDE_CODE_SESSION_ID's
// session to the headers and thisSession() alike, not whichever session the
// directory has on record (WP-2335).
func TestThisSessionMatchesAddSessionHeadersInClaudeCode(t *testing.T) {
	var gotHeaders http.Header
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		_, _ = w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", ts.URL)
	t.Setenv("WAYPOINT_TOKEN", "wpt_test")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "claude-own-1")

	c, _ := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	c.state.Cwds = map[string]*cwdSession{
		"claude-other-2": {Session: "claude-other-2", Cwd: cwd, At: time.Now()},
	}
	if _, err := c.call("GET", "/api/v1/me", nil); err != nil {
		t.Fatal(err)
	}
	if hdr, this := gotHeaders.Get("X-Waypoint-Session"), c.thisSession(); hdr != "claude-own-1" || this != hdr {
		t.Fatalf("X-Waypoint-Session=%q thisSession()=%q, want both claude-own-1", hdr, this)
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

	// 5. Claude session with IfIdle=true skips T3 fallback (keep-warm ping must not queue on a busy T3 thread).
	gotArgs = nil
	ifIdle := p.execMessage(context.Background(), newRun(time.Minute), messageJob{
		CLIID:      "claude-in-t3",
		CLI:        "claude",
		T3ThreadID: "thr-claude-fallback",
		IfIdle:     true,
		Body:       "keep-warm",
	})
	if ifIdle.State != "failed" || len(gotArgs) != 0 {
		t.Fatalf("IfIdle claude T3 fallback = %+v (args=%v), want failed with no t3 call", ifIdle, gotArgs)
	}

	// 6. Empty CLIID with valid T3ThreadID succeeds cleanly without recording a note.
	gotArgs = nil
	noCLI := p.execMessage(context.Background(), newRun(time.Minute), messageJob{
		CLI:        "antigravity",
		T3ThreadID: "thr-no-cliid",
		Body:       "findings",
	})
	if noCLI.State != "done" || !slices.Equal(gotArgs, []string{"thread", "send", "thr-no-cliid", "-"}) {
		t.Fatalf("empty CLIID T3 = %+v (args=%v), want done", noCLI, gotArgs)
	}

	// 7. Missing t3 binary fails cleanly with errNoT3.
	lookPathT3 = func() (string, error) { return "", errors.New("not found") }
	noT3 := p.execMessage(context.Background(), newRun(time.Minute), messageJob{
		CLIID:      "agy-1",
		CLI:        "antigravity",
		T3ThreadID: "thr-1",
		Body:       "hi",
	})
	if noT3.State != "failed" || !strings.Contains(noT3.Error, "t3") {
		t.Fatalf("missing t3 binary = %+v, want failed with errNoT3", noT3)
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
	if len(calls) != 5 || calls[0][0] != "display-message" || calls[1][0] != "load-buffer" || calls[2][0] != "display-message" || calls[3][0] != "paste-buffer" || calls[4][0] != "send-keys" {
		t.Fatalf("unexpected tmux calls (want check, load, check again, paste, enter): %v", calls)
	}

	// The pane going to a shell between the first check and the paste
	// (c10106): the second check refuses, the loaded buffer is dropped,
	// nothing is pasted, and the Posted digest is taken back.
	calls = nil
	checks := 0
	runTmux = func(_ context.Context, _ string, stdin []byte, args ...string) (string, error) {
		calls = append(calls, slices.Clone(args))
		if len(args) > 0 && args[0] == "display-message" {
			checks++
			if checks > 1 {
				return "0\t0\tbash\t" + workDir + "\n", nil
			}
			return "0\t0\tcodex\t" + workDir + "\n", nil
		}
		return "", nil
	}
	raced := p.execMessage(context.Background(), newRun(time.Minute), messageJob{
		CLIID: "codex-1", CLI: "codex", TmuxPane: "%7", Cwd: workDir, Type: true, Body: "raced paste",
	})
	if raced.State != "failed" || !strings.Contains(raced.Error, "shell") {
		t.Fatalf("pane gone to a shell before the paste = %+v, want failed", raced)
	}
	for _, c := range calls {
		if c[0] == "paste-buffer" || c[0] == "send-keys" {
			t.Fatalf("pasted into a pane that went to a shell: %v", calls)
		}
	}
	if last := calls[len(calls)-1]; last[0] != "delete-buffer" {
		t.Fatalf("loaded buffer not dropped after the refused paste: %v", calls)
	}
	if p.c.takeRunnerMessage("codex-1", "raced paste") {
		t.Error("refused paste left its Posted digest behind")
	}
	runTmux = func(_ context.Context, _ string, stdin []byte, args ...string) (string, error) {
		calls = append(calls, slices.Clone(args))
		if len(args) > 0 && args[0] == "display-message" {
			return metaReply, nil
		}
		return "", nil
	}

	// An idle-only post to a non-Claude session is held, not typed (c10108):
	// a bare tmux pane or T3 thread can't say whether its agent is idle.
	calls = nil
	idleOnly := p.execMessage(context.Background(), newRun(time.Minute), messageJob{
		CLIID: "codex-1", CLI: "codex", TmuxPane: "%7", Cwd: workDir, Type: true, IfIdle: true, Body: "keep-warm",
	})
	if r, _ := idleOnly.Result.(map[string]any); idleOnly.State != "done" || r["delivered"] != false || len(calls) != 0 {
		t.Fatalf("idle-only post to a tmux codex session = %+v (calls=%v), want held with no tmux call", idleOnly, calls)
	}

	// Copy-mode, dead pane, interactive shells (including nu/pwsh), and cwd mismatch all fail cleanly without pasting.
	for _, tc := range []struct {
		name string
		meta string
		cwd  string
	}{
		{"copy-mode", "0\t1\tcodex\t" + workDir, workDir},
		{"dead", "1\t0\tcodex\t" + workDir, workDir},
		{"bash", "0\t0\tbash\t" + workDir, workDir},
		{"login-zsh", "0\t0\t-zsh\t" + workDir, workDir},
		{"nu", "0\t0\tnu\t" + workDir, workDir},
		{"pwsh", "0\t0\tpwsh\t" + workDir, workDir},
		{"cwd-mismatch", "0\t0\tcodex\t" + otherDir, workDir},
		{"empty-cwd", "0\t0\tcodex\t" + workDir, ""},
	} {
		calls = nil
		metaReply = tc.meta
		out := p.execMessage(context.Background(), newRun(time.Minute), messageJob{
			CLIID: "codex-1", CLI: "codex", TmuxPane: "%7", Cwd: tc.cwd, Type: true, Body: "no paste",
		})
		if out.State != "failed" || len(calls) > 1 {
			t.Fatalf("%s pane = %+v (calls=%v), want failed without pasting", tc.name, out, calls)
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
	if strings.Contains(s, "Nothing more to run") || strings.Contains(s, "end your turn") {
		t.Fatalf("early-return ship output still told agent 'Nothing more to run'/'end your turn':\n%s", s)
	}
	if !strings.Contains(s, "Notice: Run `wp relate WP-9 follows WP-1`") || !strings.Contains(s, "Handle the notice above, then run `wp ship` again") {
		t.Fatalf("missing notice or recovery guidance:\n%s", s)
	}

	// The held answer is replaced whole, not edited: none of the server's
	// wait text reaches the agent, whatever its wording.
	if strings.Contains(s, "Pushed t3/abc") || !strings.Contains(s, heldForNotice) {
		t.Fatalf("held text not replaced by heldForNotice:\n%s", s)
	}
}

func TestWaitHeldShipPullNoticeCarryOverAndErrorPrint(t *testing.T) {
	origReopen := reopenPR
	t.Cleanup(func() { reopenPR = origReopen })
	no := false

	// 1. Pull outcome carries o.Notice onto o2 when o2.Notice is empty (no duplicate).
	c, out, _ := waitEnv(t, say(map[string]any{"outcome": "pull", "text": "PR #12 opened"}))
	reopenPR = func(_ *cli, _ prOpenFlags) (*openedPR, []byte, error) {
		return &openedPR{Existing: true}, []byte(`{}`), nil
	}
	review, force := false, false
	waitTO := 5 * time.Second
	so := shipOpts{noWait: &no, waitTimeout: &waitTO}
	o2, _, done, err := c.waitHeldShip(prOpenFlags{review: &review, force: &force}, so, &openedPR{
		Notice:           "Stacked on main",
		NoticeNeedsAgent: &no,
	}, []byte(`{}`), "WP-9", "")
	if err != nil || done || o2 == nil || o2.Notice != "Stacked on main" {
		t.Fatalf("pull carry-over = (o2=%+v, done=%v, err=%v), want Notice='Stacked on main'", o2, done, err)
	}
	if strings.Contains(out.String(), "Notice: Stacked on main") {
		t.Fatalf("pull success printed Notice early before caller prints o2:\n%s", out.String())
	}

	// 2. Pull outcome prints o.Notice when reopenPR returns an error.
	c2, out2, _ := waitEnv(t, say(map[string]any{"outcome": "pull", "text": "PR #12 opened"}))
	reopenPR = func(_ *cli, _ prOpenFlags) (*openedPR, []byte, error) {
		return nil, nil, errors.New("forge timeout")
	}
	if _, _, _, err := c2.waitHeldShip(prOpenFlags{review: &review, force: &force}, so, &openedPR{
		Notice:           "Stacked on main",
		NoticeNeedsAgent: &no,
	}, []byte(`{}`), "WP-9", ""); err == nil {
		t.Fatal("expected error from reopenPR")
	}
	if !strings.Contains(out2.String(), "Notice: Stacked on main") {
		t.Fatalf("pull error path dropped Notice:\n%s", out2.String())
	}

	// 3. A reopened ship with a notice of its own keeps the held one too
	// (c10109), and asks the agent when the held one did.
	yes := true
	c3, out3, _ := waitEnv(t, say(map[string]any{"outcome": "pull", "text": "PR #12 opened"}))
	reopenPR = func(_ *cli, _ prOpenFlags) (*openedPR, []byte, error) {
		return &openedPR{Existing: true, Notice: "Linked WP-9", NoticeNeedsAgent: &no}, []byte(`{}`), nil
	}
	o3, _, done3, err := c3.waitHeldShip(prOpenFlags{review: &review, force: &force}, so, &openedPR{
		Notice:           "Run `wp relate WP-9 follows WP-1`",
		NoticeNeedsAgent: &yes,
	}, []byte(`{}`), "WP-9", "")
	if err != nil || done3 || o3 == nil || !strings.Contains(o3.Notice, "wp relate") || !strings.Contains(o3.Notice, "Linked WP-9") {
		t.Fatalf("both notices = (o3=%+v, done=%v, err=%v), want both kept\n%s", o3, done3, err, out3.String())
	}
	if o3.NoticeNeedsAgent == nil || !*o3.NoticeNeedsAgent {
		t.Fatalf("merged notice lost the held one's ask: %+v", o3.NoticeNeedsAgent)
	}
}

// WP-2866: Every non-legacy feature advertised by runnerFeatureList() (in
// particular t3_message and tmux_message) must be preserved by the server's
// RegisterRunner allowlist so runners never silently lose push delivery.
func TestRunnerFeatureListAcceptedByRegisterRunner(t *testing.T) {
	binDir := t.TempDir()
	for _, name := range []string{"t3", "tmux"} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	feats := runnerFeatureList()
	if !slices.Contains(feats, core.FeatureT3Message) || !slices.Contains(feats, core.FeatureTmuxMessage) {
		t.Fatalf("runnerFeatureList() = %v, want %q and %q", feats, core.FeatureT3Message, core.FeatureTmuxMessage)
	}

	e := cliServer(t, "v0.213.0", "v0.213.0", false)
	me := e.runnerUser("robin")
	r, err := e.svc.RegisterRunner(context.Background(), me, core.RunnerRegistration{
		Name:        "box",
		AllowedDirs: []string{t.TempDir()},
		Features:    feats,
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}
	for _, f := range feats {
		if f == "audit" {
			// Legacy pre-WP-548 feature intentionally dropped in favor of audit-scope.
			continue
		}
		if !slices.Contains(r.Features, f) {
			t.Errorf("RegisterRunner silently dropped runnerFeatureList() entry %q (kept: %v)", f, r.Features)
		}
	}
}
