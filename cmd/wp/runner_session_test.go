//go:build !windows

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

const fakeClaudeBG = `#!/bin/sh
printf '%s\n' "$@" > "$FAKE_OUT/args"
env > "$FAKE_OUT/env"
pwd > "$FAKE_OUT/pwd"
echo "Starting background service…"
echo "backgrounded · b50893f0"
echo "  claude attach b50893f0    open in this terminal"
`

func TestSessionJobStartsABackgroundSession(t *testing.T) {
	rec := fakeCLI(t, "claude", fakeClaudeBG)
	t.Setenv("ANTHROPIC_API_KEY", "sk-must-not-reach-claude")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "the-runners-own-session")
	t.Setenv("WAYPOINT_SESSION", "the-runners-own-session")
	dir := t.TempDir()
	p := newTestProc(t, dir)
	p.clis = []runnerCLI{{Name: "claude"}}
	run := newRun(time.Minute)
	o := p.execSession(context.Background(), run, sessionJob{Dir: dir, Prompt: "--review the last agent's work", Model: "opus", PermissionMode: "auto", Effort: "high"})
	if o.State != "done" {
		t.Fatalf("outcome = %+v (%s)", o, run.out.text())
	}
	if r, _ := o.Result.(map[string]any); r["attach_id"] != "b50893f0" {
		t.Errorf("result = %+v", o.Result)
	}
	args, _ := os.ReadFile(filepath.Join(rec, "args"))
	want := "--bg\n--settings\n" + unattendedSettings + "\n--model\nopus\n--permission-mode\nauto\n--effort\nhigh\n--\n--review the last agent's work\n"
	if string(args) != want {
		t.Errorf("args = %q", args)
	}
	env, _ := os.ReadFile(filepath.Join(rec, "env"))
	for _, bad := range []string{"sk-must-not-reach-claude", "CLAUDE_CODE_SESSION_ID", "WAYPOINT_SESSION=", "WAYPOINT_TOKEN="} {
		if strings.Contains(string(env), bad) {
			t.Errorf("the session's environment has %s", bad)
		}
	}
	if !strings.Contains(string(env), "WAYPOINT_FOLLOWUP=7\n") {
		t.Errorf("no WAYPOINT_FOLLOWUP in %s", env)
	}
	if !strings.Contains(string(env), startPromptSumEnv+"="+promptSum("--review the last agent's work")+"\n") {
		t.Errorf("no %s in %s", startPromptSumEnv, env)
	}
	real, _ := filepath.EvalSymlinks(dir)
	if pwd, _ := os.ReadFile(filepath.Join(rec, "pwd")); strings.TrimSpace(string(pwd)) != real {
		t.Errorf("ran in %s", pwd)
	}
	if o := p.execSession(context.Background(), newRun(time.Minute), sessionJob{Dir: t.TempDir(), Prompt: "x"}); o.State != "failed" {
		t.Errorf("outside the allowed directories: %+v", o)
	}
}

func TestMessageJobPostsToTheSessionsInbox(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	sock := filepath.Join(t.TempDir(), "s.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan string, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(c).ReadString('\n')
			_ = c.Close()
			got <- line
		}
	}()
	_ = os.MkdirAll(filepath.Join(cfg, "sessions"), 0o700)
	write := func(name string, v map[string]any) {
		b, _ := json.Marshal(v)
		if err := os.WriteFile(filepath.Join(cfg, "sessions", name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("1.json", map[string]any{"pid": 999999, "sessionId": "abc-123", "messagingSocketPath": "/nope.sock"})
	write(strconv.Itoa(os.Getpid())+".json", map[string]any{"pid": os.Getpid(), "sessionId": "abc-123", "messagingSocketPath": sock, "status": "idle"})
	p := newTestProc(t)
	o := p.execMessage(context.Background(), newRun(time.Minute), messageJob{CLIID: "abc-123", Body: "Now write the tests."})
	if o.State != "done" {
		t.Fatalf("outcome = %+v", o)
	}
	if !p.c.takeRunnerMessage("abc-123", "Now write the tests.") {
		t.Error("execMessage did not record posted message digest")
	}
	// FromPerson messages are not recorded in Posted (2888.2 / 2889.1 / 2902.20).
	p2 := newTestProc(t)
	o2 := p2.execMessage(context.Background(), newRun(time.Minute), messageJob{CLIID: "abc-123", Body: "Person answer", FromPerson: true})
	if o2.State != "done" {
		t.Fatalf("o2 = %+v", o2)
	}
	if p2.c.takeRunnerMessage("abc-123", "Person answer") {
		t.Error("execMessage recorded FromPerson message as automated")
	}
	// Failed delivery removes its recorded Posted digest (2888.4).
	write(strconv.Itoa(os.Getpid())+".json", map[string]any{"pid": os.Getpid(), "sessionId": "abc-fail", "messagingSocketPath": filepath.Join(t.TempDir(), "missing.sock"), "status": "idle"})
	o3 := p.execMessage(context.Background(), newRun(time.Minute), messageJob{CLIID: "abc-fail", Body: "undelivered news"})
	if o3.State != "failed" {
		t.Fatalf("expected failed delivery, got %+v", o3)
	}
	if p.c.takeRunnerMessage("abc-fail", "undelivered news") {
		t.Error("failed execMessage left Posted digest recorded")
	}
	// A message that can't be noted as Waypoint's is not sent: the hook would
	// take it for a person typing and lift a quota guard stop (3081.1).
	write(strconv.Itoa(os.Getpid())+".json", map[string]any{"pid": os.Getpid(), "sessionId": "abc-lock", "messagingSocketPath": sock, "status": "idle"})
	oldWait := stateLockWait
	stateLockWait = 50 * time.Millisecond
	t.Cleanup(func() { stateLockWait = oldWait })
	p4 := newTestProc(t)
	p4.c.dir = t.TempDir()
	lock := filepath.Join(p4.c.dir, "state.lock")
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if o4 := p4.execMessage(context.Background(), newRun(time.Minute), messageJob{CLIID: "abc-lock", Body: "news behind a busy lock"}); o4.State != "failed" || !strings.Contains(o4.Error, "couldn't note") {
		t.Fatalf("message sent though it couldn't be noted as Waypoint's: %+v", o4)
	}
	_ = os.Remove(lock)
	var msg struct {
		Type    string `json:"type"`
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
	}
	select {
	case line := <-got:
		if err := json.Unmarshal([]byte(line), &msg); err != nil || msg.Type != "user" || msg.Message.Role != "user" || msg.Message.Content != "Now write the tests." {
			t.Fatalf("posted %q (%v)", line, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was posted")
	}
	if o := p.execMessage(context.Background(), newRun(time.Minute), messageJob{CLIID: "gone", Body: "x"}); o.State != "failed" || !strings.Contains(o.Error, "isn't running") {
		t.Errorf("a session that isn't running: %+v", o)
	}
}

// With a peer key beside the pid file, the auth line goes first.
func TestMessageJobAuthenticatesWithThePeerKey(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	sock := filepath.Join(t.TempDir(), "s.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan []string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		r := bufio.NewReader(c)
		var lines []string
		for len(lines) < 2 {
			line, err := r.ReadString('\n')
			if err != nil {
				break
			}
			lines = append(lines, line)
			if len(lines) == 1 {
				_, _ = c.Write([]byte(`{"type":"auth_ok"}` + "\n"))
			}
		}
		_, _ = c.Write([]byte(`{"type":"queued"}` + "\n"))
		got <- lines
	}()
	pid := os.Getpid()
	writeRegistry(t, cfg, strconv.Itoa(pid)+".json", map[string]any{"pid": pid, "sessionId": "abc-123", "messagingSocketPath": sock, "status": "busy", "procStart": "5"})
	writeRegistry(t, cfg, strconv.Itoa(pid)+"."+hex64+".key", map[string]string{"peerToken": "s3cret", "procStart": "5"})
	run := newRun(time.Minute)
	o := newTestProc(t).execMessage(context.Background(), run, messageJob{CLIID: "abc-123", Body: "Carry on."})
	if o.State != "done" {
		t.Fatalf("outcome = %+v", o)
	}
	select {
	case lines := <-got:
		if len(lines) != 2 || lines[0] != `{"type":"auth","token":"s3cret"}`+"\n" || !strings.Contains(lines[1], `"content":"Carry on."`) {
			t.Fatalf("posted %q", lines)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was posted")
	}
	if r, _ := o.Result.(map[string]any); r["reply"] != `{"type":"auth_ok"} / {"type":"queued"}` {
		t.Errorf("reply = %+v", o.Result)
	}
	if out := run.out.text(); strings.Contains(out, "s3cret") || !strings.Contains(out, "authenticated") {
		t.Errorf("job output: %s", out)
	}
}

func TestRunnerCommandAndBackgroundEnvMarkers(t *testing.T) {
	dir := t.TempDir()
	p := newTestProc(t, dir)
	run := newRun(time.Minute)
	o := p.execCommand(context.Background(), run, commandJob{
		Dir:     dir,
		Command: `printf 'HEADLESS=%s RUNNER=%s\n' "$WAYPOINT_HEADLESS" "$WAYPOINT_RUNNER_JOB"`,
		Env:     map[string]string{"WAYPOINT_HEADLESS": "0", "waypoint_headless": "0"},
	})
	if o.State != "done" || !strings.Contains(run.out.text(), "HEADLESS=1 RUNNER=\n") {
		t.Fatalf("execCommand env: %+v (%s)", o, run.out.text())
	}

	rec := fakeCLI(t, "claude", fakeClaudeBG)
	t.Setenv("WAYPOINT_UNATTENDED", "1")
	t.Setenv("WAYPOINT_RUNNER_JOB", "1")
	t.Setenv("WAYPOINT_SLOT_WAITS", "/tmp/waits")
	t.Setenv("WAYPOINT_HEADLESS", "1")
	claudeBin := ""
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		cand := filepath.Join(d, "claude")
		if _, err := os.Stat(cand); err == nil {
			claudeBin = cand
			break
		}
	}
	if claudeBin == "" {
		t.Fatal("fake claude not on PATH")
	}
	id, _, err := launchBackground(claudeBin, dir, taskLaunch{bg: true, tasks: []string{"WP-12"}, prompt: "Start WP-12"})
	if err != nil || id != "b50893f0" {
		t.Fatalf("launchBackground: id=%q err=%v", id, err)
	}
	env, _ := os.ReadFile(filepath.Join(rec, "env"))
	if !strings.Contains(string(env), startPromptSumEnv+"="+promptSum("Start WP-12")+"\n") {
		t.Errorf("launchBackground missing %s in %s", startPromptSumEnv, env)
	}
	for _, bad := range []string{runnerJobEnv + "=", slotWaitsEnv + "=", headlessJobEnv + "="} {
		if strings.Contains(string(env), bad) {
			t.Errorf("launchBackground leaked %s into attachable bg session: %s", bad, env)
		}
	}

	// Non-unattended launchBackground must omit WAYPOINT_START_PROMPT_SUM (2888.17).
	t.Setenv("WAYPOINT_UNATTENDED", "")
	if _, _, err := launchBackground(claudeBin, dir, taskLaunch{bg: true, tasks: []string{"WP-12"}, prompt: "Person launch"}); err != nil {
		t.Fatalf("non-unattended launchBackground: %v", err)
	}
	env2, _ := os.ReadFile(filepath.Join(rec, "env"))
	if strings.Contains(string(env2), startPromptSumEnv+"=") {
		t.Errorf("non-unattended launchBackground set %s: %s", startPromptSumEnv, env2)
	}
}

func TestExecMessageHoldsAutomatedNewsOnQuotaStoppedSession(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	sock := filepath.Join(t.TempDir(), "s.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan string, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(c).ReadString('\n')
			_ = c.Close()
			got <- line
		}
	}()
	_ = os.MkdirAll(filepath.Join(cfg, "sessions"), 0o700)
	b, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "sessionId": "stopped-sess", "messagingSocketPath": sock, "status": "idle"})
	if err := os.WriteFile(filepath.Join(cfg, "sessions", strconv.Itoa(os.Getpid())+".json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	p := newTestProc(t)
	p.c.dir = t.TempDir()
	now := time.Now()
	p.c.withBurnState("stopped-sess", func(st *burnState) bool {
		// Idle stop stands when cost - PersonCost >= 1.5 * SessionUSD ($90 with defaults).
		st.Guard = &guardLocal{Stopped: "idle", Person: true, PersonAt: now.Add(-10 * time.Hour), PersonCost: -100}
		return true
	})

	// Automated news fails instead of being reported delivered and lost (2902.2 / 2903.1).
	o := p.execMessage(context.Background(), newRun(time.Minute), messageJob{CLIID: "stopped-sess", Body: "CI failed on o/r#7"})
	if o.State != "failed" || !strings.Contains(o.Error, "quota guard stopped") {
		t.Fatalf("automated news on stopped session = %+v, want failed with quota guard stopped", o)
	}
	if p.c.takeRunnerMessage("stopped-sess", "CI failed on o/r#7") {
		t.Error("held automated news recorded a Posted digest")
	}
	select {
	case line := <-got:
		t.Fatalf("held automated news still posted to socket: %q", line)
	default:
	}

	// Person-authored messages still go through to lift the stop.
	oPerson := p.execMessage(context.Background(), newRun(time.Minute), messageJob{CLIID: "stopped-sess", Body: "please continue", FromPerson: true})
	if oPerson.State != "done" {
		t.Fatalf("FromPerson message on stopped session = %+v, want done", oPerson)
	}
	// Keep-warm pings are exempt and still go through.
	oWarm := p.execMessage(context.Background(), newRun(time.Minute), messageJob{CLIID: "stopped-sess", Body: core.KeepWarmPing()})
	if oWarm.State != "done" {
		t.Fatalf("keep-warm ping on stopped session = %+v, want done", oWarm)
	}
}

func TestExecTypeBodyFailureUndoAndKeepOnEnter(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	_ = os.MkdirAll(filepath.Join(cfg, "sessions"), 0o700)
	b, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "sessionId": "tmux-sess", "tmux": "main:0.%1", "status": "idle"})
	if err := os.WriteFile(filepath.Join(cfg, "sessions", strconv.Itoa(os.Getpid())+".json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	failStep := filepath.Join(t.TempDir(), "fail-step")
	screenFile := filepath.Join(t.TempDir(), "screen.txt")
	if err := os.WriteFile(screenFile, []byte(screenEmpty), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeCLI(t, "tmux", fmt.Sprintf(`#!/bin/sh
fail=$(cat %q 2>/dev/null || true)
for a in "$@"; do
  case "$a" in
    capture-pane) cat %q; exit 0 ;;
    load-buffer)  [ "$fail" = "load" ] && exit 1; cat >/dev/null; exit 0 ;;
    paste-buffer) [ "$fail" = "paste" ] && exit 1; exit 0 ;;
    send-keys)    [ "$fail" = "enter" ] && exit 1; exit 0 ;;
  esac
done
exit 0
`, failStep, screenFile))

	p := newTestProc(t)
	s := &ccSession{PID: os.Getpid(), SessionID: "tmux-sess", Tmux: "main:0.%1", Status: "idle"}

	// load-buffer failure removes the Posted digest.
	_ = os.WriteFile(failStep, []byte("load"), 0o600)
	if o := p.execTypeBody(context.Background(), newRun(time.Minute), messageJob{CLIID: "tmux-sess", Body: "load fail body"}, s); o.State != "failed" {
		t.Fatalf("load failure = %+v", o)
	}
	if p.c.takeRunnerMessage("tmux-sess", "load fail body") {
		t.Error("load-buffer failure left Posted digest recorded")
	}

	// paste-buffer failure removes the Posted digest.
	_ = os.WriteFile(failStep, []byte("paste"), 0o600)
	if o := p.execTypeBody(context.Background(), newRun(time.Minute), messageJob{CLIID: "tmux-sess", Body: "paste fail body"}, s); o.State != "failed" {
		t.Fatalf("paste failure = %+v", o)
	}
	if p.c.takeRunnerMessage("tmux-sess", "paste fail body") {
		t.Error("paste-buffer failure left Posted digest recorded")
	}

	// send-keys Enter failure keeps the Posted digest because the text is already in the pane (2902.6).
	_ = os.WriteFile(failStep, []byte("enter"), 0o600)
	if o := p.execTypeBody(context.Background(), newRun(time.Minute), messageJob{CLIID: "tmux-sess", Body: "enter fail body"}, s); o.State != "failed" {
		t.Fatalf("enter failure = %+v", o)
	}
	if !p.c.takeRunnerMessage("tmux-sess", "enter fail body") {
		t.Error("send-keys Enter failure removed Posted digest even though text was already pasted")
	}

	// Success with FromPerson=false records digest; FromPerson=true does not.
	_ = os.WriteFile(failStep, []byte(""), 0o600)
	if o := p.execTypeBody(context.Background(), newRun(time.Minute), messageJob{CLIID: "tmux-sess", Body: "typed auto"}, s); o.State != "done" {
		t.Fatalf("typed auto = %+v", o)
	}
	if !p.c.takeRunnerMessage("tmux-sess", "typed auto") {
		t.Error("typed auto message did not record Posted digest")
	}
	if o := p.execTypeBody(context.Background(), newRun(time.Minute), messageJob{CLIID: "tmux-sess", Body: "typed person", FromPerson: true}, s); o.State != "done" {
		t.Fatalf("typed person = %+v", o)
	}
	if p.c.takeRunnerMessage("tmux-sess", "typed person") {
		t.Error("typed FromPerson message recorded Posted digest")
	}
}

func TestNoteRunnerMessageExpiryCapAndKeepWarmSkip(t *testing.T) {
	c := &cli{dir: t.TempDir()}

	// Keep-warm pings are skipped (2902.19).
	ping := core.KeepWarmPing()
	c.noteRunnerMessage("s-warm", ping)
	if c.takeRunnerMessage("s-warm", ping) {
		t.Error("keep-warm ping was recorded in Posted")
	}

	// Expiry: entries within postedKeep match (even past 1h pastedKeep), entries past postedKeep expire (2902.10 / 2902.19).
	now := time.Now()
	_ = c.updateState(func(s *State) {
		s.Posted = map[string][]postedMessage{
			"s-exp": {
				{Sum: promptSum("stale"), At: now.Add(-postedKeep - time.Minute)},
				{Sum: promptSum("still fresh after 2h"), At: now.Add(-2 * time.Hour)},
			},
		}
	})
	if c.takeRunnerMessage("s-exp", "stale") {
		t.Error("expired Posted message still matched")
	}
	if !c.takeRunnerMessage("s-exp", "still fresh after 2h") {
		t.Error("Posted message within postedKeep (2h old) did not match")
	}

	// Cap at postedMaxPerSession (64): recording 70 keeps the newest 64 and drops the oldest 6 (2902.10 / 2902.19).
	for i := 0; i < postedMaxPerSession+6; i++ {
		c.noteRunnerMessage("s-cap", fmt.Sprintf("msg-%d", i))
	}
	if got := len(c.loadState().Posted["s-cap"]); got != postedMaxPerSession {
		t.Fatalf("len(Posted) = %d, want %d", got, postedMaxPerSession)
	}
	if c.takeRunnerMessage("s-cap", "msg-0") {
		t.Error("oldest message past postedMaxPerSession was not trimmed")
	}
	if !c.takeRunnerMessage("s-cap", fmt.Sprintf("msg-%d", postedMaxPerSession+5)) {
		t.Error("newest message was not kept")
	}
}

// Audit 3480.4 & 3480.9: a failed typed-start POST in execSession writes its
// warning to p.c.err under p.logMu when p.c.err is set, and falls back to
// p.logf (p.c.out) without panicking when p.c.err is nil.
func TestExecSessionTypedStartWarnPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"boom"}`, http.StatusInternalServerError)
	}))
	defer srv.Close()
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "wp_test")

	oldNext := runWpNext
	t.Cleanup(func() { runWpNext = oldNext })
	runWpNext = func(context.Context, string, []string, string, string) (string, error) { return "THE-ANSWER", nil }
	oldBackoff := typedStartBackoff
	t.Cleanup(func() { typedStartBackoff = oldBackoff })
	typedStartBackoff = []time.Duration{0}

	fakeCLI(t, "claude", fakeClaudeBG)
	dir := t.TempDir()

	t.Run("writes warning to p.c.err", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		p := newTestProc(t, dir)
		p.c = &cli{out: &out, err: &errBuf, agent: "none"}
		p.clis = []runnerCLI{{Name: "claude"}}
		o := p.execSession(context.Background(), newRun(time.Minute), sessionJob{Dir: dir, Task: "APP-1", Kickoff: "KICKOFF"})
		if o.State != "done" {
			t.Fatalf("outcome = %+v", o)
		}
		if !strings.Contains(errBuf.String(), "couldn't tell Waypoint what this session starts with") {
			t.Errorf("expected warning on p.c.err, got %q", errBuf.String())
		}
	})

	t.Run("falls back to p.c.out when p.c.err is nil", func(t *testing.T) {
		var out bytes.Buffer
		p := newTestProc(t, dir)
		p.c = &cli{out: &out, err: nil, agent: "none"}
		p.clis = []runnerCLI{{Name: "claude"}}
		o := p.execSession(context.Background(), newRun(time.Minute), sessionJob{Dir: dir, Task: "APP-1", Kickoff: "KICKOFF"})
		if o.State != "done" {
			t.Fatalf("outcome = %+v", o)
		}
		if !strings.Contains(out.String(), "couldn't tell Waypoint what this session starts with") {
			t.Errorf("expected fallback warning on p.c.out, got %q", out.String())
		}
	})
}
