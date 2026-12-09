//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// switchRecorder captures the events wp sends to /api/v1/sessions/hook.
type switchRecorder struct {
	mu     sync.Mutex
	events []map[string]any
}

func (r *switchRecorder) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/api/v1/sessions/hook" && req.Method == http.MethodPost {
			body, _ := io.ReadAll(req.Body)
			req.Body = io.NopCloser(bytes.NewReader(body))
			var in struct {
				Events []map[string]any `json:"events"`
			}
			if json.Unmarshal(body, &in) == nil {
				r.mu.Lock()
				r.events = append(r.events, in.Events...)
				r.mu.Unlock()
			}
		}
		next.ServeHTTP(w, req)
	})
}

func (r *switchRecorder) switches() []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []map[string]any
	for _, ev := range r.events {
		if ev["event"] == "PostModelSwitch" {
			out = append(out, ev)
		}
	}
	return out
}

// TestHarnessModelSwitchIsSent: a harness with no PostModelSwitch hook (here
// Antigravity, which puts modelName on every hook) has the switch inferred
// from its next hook (WP-2283).
func TestHarnessModelSwitchIsSent(t *testing.T) {
	rec := &switchRecorder{}
	e := newEnvServing(t, nil, rec.wrap)
	me := e.runnerUser("robin")
	t.Setenv("WAYPOINT_MACHINE", "agy-box")
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "1")
	cwd := t.TempDir()
	const convID = "conv-agy-switch"
	const strong, weak = "claude-fable-5-2", "claude-haiku-5-5"

	newC := func() *cli {
		c, err := newCLI(io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	hook := func(kind, event, model string, extra map[string]any) string {
		t.Helper()
		p := map[string]any{"conversationId": convID, "cwd": cwd, "hookEventName": event, "modelName": model}
		for k, v := range extra {
			p[k] = v
		}
		return runHarnessHook(t, newC(), "antigravity", kind, p, false)
	}
	tool := map[string]any{"toolCall": map[string]any{"id": "tc-1", "name": "run_command", "args": map[string]any{"CommandLine": "echo hi"}}}
	prompt := func(n int) map[string]any {
		return map[string]any{"invocationNum": n, "lastUserInput": "Fix the thing"}
	}
	stored := func() string {
		t.Helper()
		s, err := e.svc.CurrentAgentSession(context.Background(), me, convID, "agy-box")
		if err != nil {
			t.Fatal(err)
		}
		return s.Model
	}
	stateModel := func() (string, bool) {
		m, ok := newC().loadState().SessionModels[convID]
		return m, ok
	}

	// SessionStart baselines the model without a switch.
	hook(harness.KindEvent, "SessionStart", strong, nil)
	if n := len(rec.switches()); n != 0 {
		t.Fatalf("SessionStart sent %d PostModelSwitch events", n)
	}
	if m, _ := stateModel(); m != strong {
		t.Fatalf("baseline = %q, want %q", m, strong)
	}
	if got := stored(); got != strong {
		t.Fatalf("session model = %q, want %q", got, strong)
	}

	// The same model, an empty one and "auto" are not switches, whichever hook.
	hook(harness.KindPreInvocation, "PreInvocation", strong, prompt(0))
	hook(harness.KindPreTool, "PreToolUse", strong, tool)
	hook(harness.KindPostTool, "PostToolUse", "", tool)
	hook(harness.KindPostTool, "PostToolUse", "auto", tool)
	hook(harness.KindPostTool, "PostToolUse", "AUTO", tool)
	if n := len(rec.switches()); n != 0 {
		t.Fatalf("same, empty and auto models sent %d PostModelSwitch events", n)
	}
	if m, _ := stateModel(); m != strong {
		t.Fatalf("baseline after empty/auto = %q, want %q", m, strong)
	}

	// A different model on a later hook is one switch, and the reply is the
	// hook's own, unchanged.
	out := hook(harness.KindPreTool, "PreToolUse", weak, tool)
	if strings.TrimSpace(out) != `{"decision":"allow"}` {
		t.Fatalf("PreToolUse reply = %s", out)
	}
	sw := rec.switches()
	if len(sw) != 1 {
		t.Fatalf("switch to %s sent %d PostModelSwitch events, want 1: %v", weak, len(sw), sw)
	}
	if sw[0]["from_model"] != strong || sw[0]["model"] != weak || sw[0]["cli"] != "antigravity" || sw[0]["session_id"] != convID {
		t.Fatalf("PostModelSwitch = %v, want from_model=%s model=%s", sw[0], strong, weak)
	}
	if m, _ := stateModel(); m != weak {
		t.Fatalf("baseline after switch = %q, want %q", m, weak)
	}
	// A downgrade is a change the server accepts: the session's model and its
	// observed values follow.
	if got := stored(); got != weak {
		t.Fatalf("session model after switch = %q, want %q", got, weak)
	}

	// More hooks on the new model send nothing.
	hook(harness.KindPostTool, "PostToolUse", weak, tool)
	hook(harness.KindStop, "Stop", weak, nil)
	if n := len(rec.switches()); n != 1 {
		t.Fatalf("hooks on %s sent %d PostModelSwitch events in all, want 1", weak, n)
	}

	// Going back up is sent too; the server doesn't take a bare claim of a
	// stronger model for the session's (audit hardening), so what it ran
	// with stays the weakest observed.
	hook(harness.KindPostTool, "PostToolUse", strong, tool)
	sw = rec.switches()
	if len(sw) != 2 || sw[1]["from_model"] != weak || sw[1]["model"] != strong {
		t.Fatalf("switch back = %v", sw)
	}
	if got := stored(); got != weak {
		t.Fatalf("session model after an upgrade claim = %q, want %q", got, weak)
	}

	// SessionEnd forgets the session; a reused id starts from a new baseline.
	hook(harness.KindSessionEnd, "SessionEnd", strong, nil)
	if _, ok := stateModel(); ok {
		t.Fatal("SessionEnd left the session's model in state")
	}
	hook(harness.KindPostTool, "PostToolUse", weak, tool)
	if n := len(rec.switches()); n != 2 {
		t.Fatalf("first hook after SessionEnd sent a switch: %d events", n)
	}
}

// A hook that fails to send, or a server that is down, never changes the
// hook's reply, and the state still moves on so it isn't resent every hook.
func TestHarnessModelSwitchSurvivesUnreachableServer(t *testing.T) {
	rec := &switchRecorder{}
	e := newEnvServing(t, nil, rec.wrap)
	e.runnerUser("robin")
	t.Setenv("WAYPOINT_MACHINE", "agy-box")
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "1")
	cwd := t.TempDir()
	newC := func() *cli {
		c, err := newCLI(io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	post := func(model string) string {
		return runHarnessHook(t, newC(), "antigravity", harness.KindPostTool, map[string]any{
			"conversationId": "conv-down", "cwd": cwd, "hookEventName": "PostToolUse", "modelName": model,
			"toolCall": map[string]any{"id": "tc", "name": "run_command", "args": map[string]any{"CommandLine": "echo hi"}},
		}, false)
	}
	post("claude-fable-5-2")
	t.Setenv("WAYPOINT_SERVER", "http://127.0.0.1:1")
	out := post("claude-haiku-5-5")
	if strings.TrimSpace(out) != "{}" {
		t.Fatalf("PostToolUse reply with the server down = %s, want {}", out)
	}
	if m := newC().loadState().SessionModels["conv-down"]; m != "claude-haiku-5-5" {
		t.Fatalf("state model = %q", m)
	}
}

// Subagent hooks carry the parent's session id (Codex) with the subagent's
// model: they are not a switch of the session.
func TestHarnessModelSwitchIgnoresSubagents(t *testing.T) {
	rec := &switchRecorder{}
	e := newEnvServing(t, nil, rec.wrap)
	e.runnerUser("robin")
	t.Setenv("WAYPOINT_MACHINE", "codex-box")
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "1")
	cwd := t.TempDir()
	c, err := newCLI(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	send := func(model, agent string) {
		runHarnessHook(t, c, "codex", harness.KindPostTool, map[string]any{
			"session_id": "codex-sub", "cwd": cwd, "hook_event_name": "PostToolUse", "model": model, "agent_id": agent,
			"tool_name": "Bash", "tool_input": map[string]any{"command": "echo hi"},
		}, false)
	}
	send("gpt-6", "")
	send("gpt-6-mini", "sub-1")
	if n := len(rec.switches()); n != 0 {
		t.Fatalf("a subagent's model sent %d PostModelSwitch events", n)
	}
	if m := c.loadState().SessionModels["codex-sub"]; m != "gpt-6" {
		t.Fatalf("subagent changed the session's baseline to %q", m)
	}
	send("gpt-6-high", "")
	if n := len(rec.switches()); n != 1 {
		t.Fatalf("switch of the session itself sent %d events, want 1", n)
	}
}
