//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// switchRecorder captures events wp sends to /api/v1/sessions/hook.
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
		if ev["event"] == harness.EventPostModelSwitch {
			out = append(out, ev)
		}
	}
	return out
}

// TestHarnessModelSwitchLifecycle verifies end-to-end synthetic PostModelSwitch
// emission for Antigravity wire models: SessionStart baseline, empty/auto/same
// suppression, downgrade acceptance + session_observed recording, upgrade
// anti-spoofing preservation, and SessionEnd cleanup (WP-2283).
func TestHarnessModelSwitchLifecycle(t *testing.T) {
	rec := &switchRecorder{}
	e := newEnvServing(t, nil, rec.wrap)
	me := e.runnerUser("robin")
	ctx := context.Background()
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
	unwatchedTool := map[string]any{"toolCall": map[string]any{"id": "tc-2", "name": "mcp_custom_tool", "args": map[string]any{}}}
	prompt := func(n int) map[string]any {
		return map[string]any{"invocationNum": n, "lastUserInput": "Fix the thing"}
	}
	stored := func() string {
		t.Helper()
		s, err := e.svc.CurrentAgentSession(ctx, me, convID, "agy-box")
		if err != nil {
			t.Fatal(err)
		}
		return s.Model
	}
	stateModel := func() (string, bool) {
		st := newC().loadState()
		if entry := st.SessionModels[convID]; entry != nil {
			return entry.Model, true
		}
		return "", false
	}

	// 1. SessionStart baselines the model without emitting a switch.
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

	// 2. Same model (including [1m] suffix), empty, auto, synthetic, and unwatched
	// PreToolUse fast-path do not emit spurious switches.
	hook(harness.KindPreInvocation, "PreInvocation", strong, prompt(0))
	hook(harness.KindPreTool, "PreToolUse", strong+"[1m]", tool)
	hook(harness.KindPostTool, "PostToolUse", "", tool)
	hook(harness.KindPostTool, "PostToolUse", "auto", tool)
	hook(harness.KindPostTool, "PostToolUse", "AUTO", tool)
	hook(harness.KindPostTool, "PostToolUse", "<synthetic>", tool)
	if out := hook(harness.KindPreTool, "PreToolUse", weak, unwatchedTool); strings.TrimSpace(out) != `{"decision":"allow"}` {
		t.Fatalf("unwatched PreToolUse reply = %s", out)
	}
	if n := len(rec.switches()); n != 0 {
		t.Fatalf("same/empty/auto/unwatched-pretool sent %d PostModelSwitch events", n)
	}
	if m, _ := stateModel(); m != strong {
		t.Fatalf("baseline after non-switch hooks = %q, want %q", m, strong)
	}

	// 3. A different model on watched PreToolUse emits one switch and keeps the
	// hook's own reply intact.
	out := hook(harness.KindPreTool, "PreToolUse", weak, tool)
	if strings.TrimSpace(out) != `{"decision":"allow"}` {
		t.Fatalf("PreToolUse reply = %s", out)
	}
	sw := rec.switches()
	if len(sw) != 1 {
		t.Fatalf("switch to %s sent %d PostModelSwitch events, want 1: %v", weak, len(sw), sw)
	}
	if sw[0]["from_model"] != strong || sw[0]["model"] != weak || sw[0]["cli"] != "antigravity" || sw[0]["session_id"] != convID || sw[0]["source"] != "inferred" {
		t.Fatalf("PostModelSwitch = %v, want from_model=%s model=%s cli=antigravity source=inferred", sw[0], strong, weak)
	}
	if m, _ := stateModel(); m != weak {
		t.Fatalf("baseline after switch = %q, want %q", m, weak)
	}
	if got := stored(); got != weak {
		t.Fatalf("session model after downgrade = %q, want %q", got, weak)
	}
	sess, err := e.svc.CurrentAgentSession(ctx, me, convID, "agy-box")
	if err != nil {
		t.Fatal(err)
	}
	obs, err := e.svc.SessionObserved(ctx, me, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	foundObserved := false
	for _, o := range obs {
		if o.Kind == "model" && o.Value == weak && o.Source == "hook:PostModelSwitch:inferred" {
			var d map[string]string
			_ = json.Unmarshal(o.Detail, &d)
			if d["from_model"] == strong {
				foundObserved = true
			}
		}
	}
	if !foundObserved {
		t.Fatalf("session_observed missing PostModelSwitch:inferred with from_model=%s: %+v", strong, obs)
	}

	// 4. Subsequent hooks on the new model emit nothing.
	hook(harness.KindPostTool, "PostToolUse", weak, tool)
	hook(harness.KindStop, "Stop", weak, nil)
	if n := len(rec.switches()); n != 1 {
		t.Fatalf("hooks on %s sent %d PostModelSwitch events in all, want 1", weak, n)
	}

	// 5. Switching back up emits the event, but server audit-hardening keeps
	// agent_sessions.model pinned at the weakest observed model.
	hook(harness.KindPostTool, "PostToolUse", strong, tool)
	sw = rec.switches()
	if len(sw) != 2 || sw[1]["from_model"] != weak || sw[1]["model"] != strong {
		t.Fatalf("switch back = %v", sw)
	}
	if got := stored(); got != weak {
		t.Fatalf("session model after upgrade claim = %q, want %q", got, weak)
	}

	// 6. SessionEnd forgets the session; a reused ID starts from a fresh baseline.
	hook(harness.KindSessionEnd, "SessionEnd", strong, nil)
	if _, ok := stateModel(); ok {
		t.Fatal("SessionEnd left the session's model in state")
	}
	hook(harness.KindPostTool, "PostToolUse", weak, tool)
	if n := len(rec.switches()); n != 2 {
		t.Fatalf("first hook after SessionEnd sent a switch: %d events", n)
	}
}

// TestHarnessModelSwitchResolvedFromTranscript verifies that Antigravity (when
// wire modelName is "auto"/empty) and Codex (whose hook payloads carry no model
// field) resolve the latest model from their local transcripts on
// SessionStart/UserPromptSubmit/PreInvocation/Stop and emit synthetic
// PostModelSwitch on both downgrades and upgrades without flapping (WP-2283).
func TestHarnessModelSwitchResolvedFromTranscript(t *testing.T) {
	rec := &switchRecorder{}
	e := newEnvServing(t, nil, rec.wrap)
	me := e.runnerUser("robin")
	ctx := context.Background()
	t.Setenv("WAYPOINT_MACHINE", "transcript-box")
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "1")
	appData := t.TempDir()
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", appData)
	t.Setenv("ANTIGRAVITY_APPDATA_DIR", "")
	cwd := t.TempDir()

	newC := func() *cli {
		c, err := newCLI(io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	// --- Part A: Antigravity with wire modelName="auto" ---
	const agyConv = "aaaa1111-1111-4111-8111-111111111111"
	tp := writeAgyTranscript(t, appData, agyConv, "gemini-4-neon-high")

	runHarnessHook(t, newC(), "antigravity", harness.KindEvent, map[string]any{
		"conversationId": agyConv, "cwd": cwd, "hookEventName": "SessionStart", "modelName": "auto", "transcriptPath": tp,
	}, false)
	if n := len(rec.switches()); n != 0 {
		t.Fatalf("Antigravity SessionStart sent %d switches", n)
	}
	sessA, err := e.svc.CurrentAgentSession(ctx, me, agyConv, "transcript-box")
	if err != nil || sessA.Model != "gemini-4-neon-high" {
		t.Fatalf("Antigravity baseline session = %+v (%v)", sessA, err)
	}

	// Mid-session downgrade written to transcript while wire still says "auto".
	writeAgyTranscript(t, appData, agyConv, "gemini-4-neon-high", "gemini-3.8-flash-medium")
	runHarnessHook(t, newC(), "antigravity", harness.KindStop, map[string]any{
		"conversationId": agyConv, "cwd": cwd, "hookEventName": "Stop", "modelName": "auto", "transcriptPath": tp,
	}, false)
	sw := rec.switches()
	if len(sw) != 1 {
		t.Fatalf("Antigravity transcript downgrade sent %d switches, want 1: %v", len(sw), sw)
	}
	if sw[0]["from_model"] != "gemini-4-neon-high" || sw[0]["model"] != "gemini-3.8-flash-medium" || sw[0]["effort"] != "medium" {
		t.Fatalf("Antigravity transcript downgrade event = %v", sw[0])
	}
	sessA, err = e.svc.CurrentAgentSession(ctx, me, agyConv, "transcript-box")
	if err != nil || sessA.Model != "gemini-3.8-flash-medium" {
		t.Fatalf("server session model after transcript downgrade = %q, want gemini-3.8-flash-medium", sessA.Model)
	}

	// Switching back up in transcript is ALSO detected (latest, not stuck on weakest),
	// and repeating on the upgraded model does not flap back to weak.
	writeAgyTranscript(t, appData, agyConv, "gemini-4-neon-high", "gemini-3.8-flash-medium", "gemini-4-neon-high")
	runHarnessHook(t, newC(), "antigravity", harness.KindPreInvocation, map[string]any{
		"conversationId": agyConv, "cwd": cwd, "hookEventName": "PreInvocation", "modelName": "auto",
		"transcriptPath": tp, "lastUserInput": "next turn", "invocationNum": 0, "initialNumSteps": 2,
	}, false)
	sw = rec.switches()
	if len(sw) != 2 || sw[1]["from_model"] != "gemini-3.8-flash-medium" || sw[1]["model"] != "gemini-4-neon-high" {
		t.Fatalf("Antigravity transcript upgrade = %v", sw)
	}
	// Repeating Stop on the upgraded model must NOT flap back to flash!
	runHarnessHook(t, newC(), "antigravity", harness.KindStop, map[string]any{
		"conversationId": agyConv, "cwd": cwd, "hookEventName": "Stop", "modelName": "auto", "transcriptPath": tp,
	}, false)
	if n := len(rec.switches()); n != 2 {
		t.Fatalf("repeat after transcript upgrade flapped: %d switches (%v)", n, rec.switches())
	}
	// Server keeps weakest observed model (anti-spoofing).
	sessA, _ = e.svc.CurrentAgentSession(ctx, me, agyConv, "transcript-box")
	if sessA.Model != "gemini-3.8-flash-medium" {
		t.Fatalf("server model upgraded to %q, want gemini-3.8-flash-medium", sessA.Model)
	}

	// --- Part B: Codex with empty wire model, resolved from rollout JSONL ---
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	const codexID = "019ab123-4567-7890-abcd-ef0123456789"
	rolloutDir := filepath.Join(codexHome, "sessions", "2026", "12", "09")
	if err := os.MkdirAll(rolloutDir, 0o750); err != nil {
		t.Fatal(err)
	}
	rolloutPath := filepath.Join(rolloutDir, "rollout-2026-12-09-"+codexID+".jsonl")
	writeRollout := func(lines ...string) {
		t.Helper()
		if err := os.WriteFile(rolloutPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeRollout(
		`{"type":"session_meta","payload":{"id":"`+codexID+`"}}`,
		`{"type":"turn_context","payload":{"model":"claude-fable-5-2","effort":"high"}}`,
	)

	runHarnessHook(t, newC(), "codex", harness.KindEvent, map[string]any{
		"session_id": codexID, "cwd": cwd, "hook_event_name": "SessionStart",
	}, false)
	if n := len(rec.switches()); n != 2 {
		t.Fatalf("Codex SessionStart sent unexpected switch: %v", rec.switches())
	}
	sessC, err := e.svc.CurrentAgentSession(ctx, me, codexID, "transcript-box")
	if err != nil || sessC.Model != "claude-fable-5-2" {
		t.Fatalf("Codex baseline session = %+v (%v)", sessC, err)
	}

	// Mid-session switch in Codex rollout JSONL (no wire model field).
	writeRollout(
		`{"type":"session_meta","payload":{"id":"`+codexID+`"}}`,
		`{"type":"turn_context","payload":{"model":"claude-fable-5-2","effort":"high"}}`,
		`{"type":"turn_context","payload":{"model":"claude-haiku-5-5","effort":"low"}}`,
	)
	runHarnessHook(t, newC(), "codex", harness.KindStop, map[string]any{
		"session_id": codexID, "cwd": cwd, "hook_event_name": "Stop",
	}, false)
	sw = rec.switches()
	if len(sw) != 3 {
		t.Fatalf("Codex transcript switch sent %d total switches, want 3: %v", len(sw), sw)
	}
	if sw[2]["cli"] != "codex" || sw[2]["session_id"] != codexID || sw[2]["from_model"] != "claude-fable-5-2" || sw[2]["model"] != "claude-haiku-5-5" || sw[2]["effort"] != "low" {
		t.Fatalf("Codex PostModelSwitch = %v", sw[2])
	}
	sessC, _ = e.svc.CurrentAgentSession(ctx, me, codexID, "transcript-box")
	if sessC.Model != "claude-haiku-5-5" {
		t.Fatalf("Codex server model = %q, want claude-haiku-5-5", sessC.Model)
	}
}

// TestHarnessModelSwitchAntigravitySubagentsIsolated verifies that Antigravity
// native subagent conversations (which have AgentID=="" and are detected via
// invoke_subagent prompt digests) never pollute SessionModels, never evict real
// sessions, and never emit phantom PostModelSwitch events (WP-2283).
func TestHarnessModelSwitchAntigravitySubagentsIsolated(t *testing.T) {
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

	const parentConv = "conv-parent"
	const subConv = "conv-sub-1"
	const subPrompt = "Research internal/core/sessions.go for model switching"

	// Parent baselines on gemini-4-neon-high and calls invoke_subagent.
	runHarnessHook(t, newC(), "antigravity", harness.KindEvent, map[string]any{
		"conversationId": parentConv, "cwd": cwd, "hookEventName": "SessionStart", "modelName": "gemini-4-neon-high",
	}, false)
	runHarnessHook(t, newC(), "antigravity", harness.KindPreTool, map[string]any{
		"conversationId": parentConv, "cwd": cwd, "hookEventName": "PreToolUse", "modelName": "gemini-4-neon-high",
		"toolCall": map[string]any{
			"id": "tc-sub", "name": "invoke_subagent",
			"args": map[string]any{"Prompt": subPrompt, "Role": "Codebase Researcher"},
		},
	}, false)

	// Subagent conversation fires SessionStart (deferred while launch is unbound),
	// PreInvocation (binds launch), PreToolUse, PostToolUse, Stop (even changing
	// models mid-subagent). Also start a simultaneous top-level conversation
	// whose SessionStart is deferred alongside the subagent launch and must flush
	// and establish its baseline on its first PreInvocation without emitting a
	// spurious switch.
	const mainConv2 = "conv-main-2"
	runHarnessHook(t, newC(), "antigravity", harness.KindEvent, map[string]any{
		"conversationId": subConv, "cwd": cwd, "hookEventName": "SessionStart", "modelName": "gemini-3.8-flash-medium",
	}, false)
	runHarnessHook(t, newC(), "antigravity", harness.KindEvent, map[string]any{
		"conversationId": mainConv2, "cwd": cwd, "hookEventName": "SessionStart", "modelName": "gemini-4-neon-high",
	}, false)
	runHarnessHook(t, newC(), "antigravity", harness.KindPreInvocation, map[string]any{
		"conversationId": subConv, "cwd": cwd, "hookEventName": "PreInvocation", "modelName": "gemini-3.8-flash-lite",
		"lastUserInput": subPrompt, "invocationNum": 0,
	}, false)
	runHarnessHook(t, newC(), "antigravity", harness.KindPreTool, map[string]any{
		"conversationId": subConv, "cwd": cwd, "hookEventName": "PreToolUse", "modelName": "gemini-4-neon-high",
		"toolCall": map[string]any{"id": "tc-s1", "name": "run_command", "args": map[string]any{"CommandLine": "echo sub"}},
	}, false)
	runHarnessHook(t, newC(), "antigravity", harness.KindPostTool, map[string]any{
		"conversationId": subConv, "cwd": cwd, "hookEventName": "PostToolUse", "modelName": "gemini-3.8-flash-medium",
		"toolCall": map[string]any{"id": "tc-s1", "name": "run_command", "args": map[string]any{"CommandLine": "echo sub"}},
	}, false)
	runHarnessHook(t, newC(), "antigravity", harness.KindStop, map[string]any{
		"conversationId": subConv, "cwd": cwd, "hookEventName": "Stop", "modelName": "gemini-4-neon-high",
	}, false)

	// Simultaneous top-level session flushes deferred SessionStart on PreInvocation
	// with the same model (0 switches), then downgrades on PostToolUse (1 switch).
	runHarnessHook(t, newC(), "antigravity", harness.KindPreInvocation, map[string]any{
		"conversationId": mainConv2, "cwd": cwd, "hookEventName": "PreInvocation", "modelName": "gemini-4-neon-high",
		"lastUserInput": "Unrelated top-level user prompt", "invocationNum": 0,
	}, false)
	if n := len(rec.switches()); n != 0 {
		t.Fatalf("Antigravity subagent + deferred main SessionStart emitted %d PostModelSwitch events: %v", n, rec.switches())
	}
	st := newC().loadState()
	if _, leaked := st.SessionModels[subConv]; leaked {
		t.Fatalf("subagent %q polluted SessionModels: %+v", subConv, st.SessionModels)
	}
	if entry := st.SessionModels[parentConv]; entry == nil || entry.Model != "gemini-4-neon-high" {
		t.Fatalf("parent baseline disturbed: %+v", entry)
	}
	if entry := st.SessionModels[mainConv2]; entry == nil || entry.Model != "gemini-4-neon-high" {
		t.Fatalf("flushed top-level session baseline = %+v, want gemini-4-neon-high", entry)
	}
	runHarnessHook(t, newC(), "antigravity", harness.KindPostTool, map[string]any{
		"conversationId": mainConv2, "cwd": cwd, "hookEventName": "PostToolUse", "modelName": "gemini-4-carbon-low",
		"toolCall": map[string]any{"id": "tc-m2", "name": "run_command", "args": map[string]any{"CommandLine": "echo hi"}},
	}, false)
	sw := rec.switches()
	if len(sw) != 1 || sw[0]["session_id"] != mainConv2 || sw[0]["from_model"] != "gemini-4-neon-high" || sw[0]["model"] != "gemini-4-carbon-low" {
		t.Fatalf("flushed top-level session switch = %v, want 1 switch on %s", sw, mainConv2)
	}
}

// TestHarnessModelSwitchCodexSubagentsIgnored verifies that Codex subagent hooks
// (which share the parent's session_id with agent_id set, plus SubagentStart/Stop)
// never disturb the parent baseline or emit phantom switches (WP-2283).
func TestHarnessModelSwitchCodexSubagentsIgnored(t *testing.T) {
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
	send := func(kind, event, model, agent string) {
		p := map[string]any{
			"session_id": "codex-sub", "cwd": cwd, "hook_event_name": event, "model": model, "agent_id": agent,
		}
		if kind == harness.KindPostTool {
			p["tool_name"] = "Bash"
			p["tool_input"] = map[string]any{"command": "echo hi"}
		}
		runHarnessHook(t, c, "codex", kind, p, false)
	}
	send(harness.KindPostTool, "PostToolUse", "gpt-6", "")
	send(harness.KindPostTool, "PostToolUse", "gpt-6-mini", "sub-1")
	send(harness.KindEvent, "SubagentStart", "gpt-6-mini", "")
	send(harness.KindEvent, "SubagentStop", "gpt-6-mini", "")
	if n := len(rec.switches()); n != 0 {
		t.Fatalf("subagent hooks sent %d PostModelSwitch events", n)
	}
	if entry := c.loadState().SessionModels["codex-sub"]; entry == nil || entry.Model != "gpt-6" {
		t.Fatalf("subagent changed parent baseline to %+v", entry)
	}
	send(harness.KindPostTool, "PostToolUse", "gpt-6-mini", "")
	if n := len(rec.switches()); n != 1 {
		t.Fatalf("switch of parent session sent %d events, want 1", n)
	}
}

// TestHarnessModelSwitchDetachesForSyncHarnessAndSurvivesSlowServer verifies
// that synchronous harnesses (!caps.AsyncHooks) detach PostModelSwitch emission
// via `wp hook model-switch` so a slow/hanging server never receives inline HTTP
// or blocks the hook from exiting, that `hookModelSwitch` delivers the payload
// cleanly (propagating noPrompts, permission_mode, effort, transcript_path), and
// that an unreachable server under inline fallback preserves the reply and
// queues in the outbox.
func TestHarnessModelSwitchDetachesForSyncHarnessAndSurvivesSlowServer(t *testing.T) {
	// Part 1: Detached dispatch against a slow server returns immediately
	// without contacting the slow server inline.
	slowUnblock := make(chan struct{})
	defer close(slowUnblock)
	var slowSrvRequests atomic.Int32
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		slowSrvRequests.Add(1)
		select {
		case <-slowUnblock:
		case <-req.Context().Done():
		}
	}))
	defer slowSrv.Close()

	cfgDir := t.TempDir()
	t.Setenv("WAYPOINT_CONFIG_DIR", cfgDir)
	t.Setenv("WAYPOINT_SERVER", slowSrv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok-test")
	t.Setenv("WAYPOINT_MACHINE", "agy-box")
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "1")
	cwd := t.TempDir()

	var detachedArgs []string
	var detachedEnv []string
	var detachedPayload []byte
	var detachedCalls atomic.Int32
	oldDetach := detachModelSwitchWP
	detachModelSwitchWP = func(payload []byte, env []string, args ...string) bool {
		detachedCalls.Add(1)
		detachedPayload = append([]byte(nil), payload...)
		detachedEnv = append([]string(nil), env...)
		detachedArgs = append([]string(nil), args...)
		return true
	}
	t.Cleanup(func() { detachModelSwitchWP = oldDetach })

	newC := func() *cli {
		c, err := newCLI(io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	// Baseline via PostToolUse (no HTTP on PostToolUse for normal tool).
	runHarnessHook(t, newC(), "antigravity", harness.KindPostTool, map[string]any{
		"conversationId": "conv-sync", "cwd": cwd, "hookEventName": "PostToolUse", "modelName": "claude-fable-5-2",
		"transcriptPath": "/tmp/conv-sync.jsonl",
		"toolCall":       map[string]any{"id": "tc-1", "name": "run_command", "args": map[string]any{"CommandLine": "echo hi"}},
	}, true)

	start := time.Now()
	out := runHarnessHook(t, newC(), "antigravity", harness.KindPostTool, map[string]any{
		"conversationId": "conv-sync", "cwd": cwd, "hookEventName": "PostToolUse", "modelName": "claude-haiku-5-5",
		"transcriptPath": "/tmp/conv-sync.jsonl",
		"toolCall":       map[string]any{"id": "tc-2", "name": "run_command", "args": map[string]any{"CommandLine": "echo hi"}},
	}, true)
	elapsed := time.Since(start)
	if strings.TrimSpace(out) != "{}" {
		t.Fatalf("PostToolUse reply = %s, want {}", out)
	}
	if elapsed > 1*time.Second {
		t.Fatalf("synchronous hook blocked for %v despite detach", elapsed)
	}
	if detachedCalls.Load() != 1 {
		t.Fatalf("detachedCalls = %d, want 1", detachedCalls.Load())
	}
	if slowSrvRequests.Load() != 0 {
		t.Fatalf("slowSrvRequests = %d, want 0 (detach must bypass inline HTTP)", slowSrvRequests.Load())
	}
	if strings.Join(detachedArgs, " ") != "hook model-switch" {
		t.Fatalf("detached args = %v, want [hook model-switch]", detachedArgs)
	}
	var gotPayload modelSwitchPayload
	if err := json.Unmarshal(detachedPayload, &gotPayload); err != nil {
		t.Fatalf("unmarshal detached payload: %v", err)
	}
	if gotPayload.Harness != "antigravity" || gotPayload.FromModel != "claude-fable-5-2" || gotPayload.ToModel != "claude-haiku-5-5" ||
		gotPayload.TranscriptPath != "/tmp/conv-sync.jsonl" || !gotPayload.NoPrompts {
		t.Fatalf("detached payload = %+v", gotPayload)
	}
	hasAgentEnv := false
	for _, kv := range detachedEnv {
		if kv == "WAYPOINT_AGENT=google/antigravity" {
			hasAgentEnv = true
		}
	}
	if !hasAgentEnv {
		t.Fatalf("detached env missing WAYPOINT_AGENT=google/antigravity: %v", detachedEnv)
	}

	// Part 2: Deliver the detached payload via hookModelSwitch to a real server.
	rec := &switchRecorder{}
	e := newEnvServing(t, nil, rec.wrap)
	e.runnerUser("robin")
	hookModelSwitch(newC(), bytes.NewReader(detachedPayload))
	sw := rec.switches()
	if len(sw) != 1 || sw[0]["from_model"] != "claude-fable-5-2" || sw[0]["model"] != "claude-haiku-5-5" || sw[0]["cli"] != "antigravity" {
		t.Fatalf("hookModelSwitch sent %v", sw)
	}

	// Part 3: Inline fallback when detach returns false and server is unreachable
	// preserves the reply, advances local state, and queues the event in outbox.
	detachModelSwitchWP = func([]byte, []string, ...string) bool { return false }
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", "http://127.0.0.1:1")
	t.Setenv("WAYPOINT_TOKEN", "tok-down")
	runHarnessHook(t, newC(), "antigravity", harness.KindPostTool, map[string]any{
		"conversationId": "conv-down", "cwd": cwd, "hookEventName": "PostToolUse", "modelName": "claude-fable-5-2",
		"toolCall": map[string]any{"id": "tc-3", "name": "run_command", "args": map[string]any{"CommandLine": "echo hi"}},
	}, false)
	out = runHarnessHook(t, newC(), "antigravity", harness.KindPostTool, map[string]any{
		"conversationId": "conv-down", "cwd": cwd, "hookEventName": "PostToolUse", "modelName": "claude-haiku-5-5",
		"toolCall": map[string]any{"id": "tc-4", "name": "run_command", "args": map[string]any{"CommandLine": "echo hi"}},
	}, false)
	if strings.TrimSpace(out) != "{}" {
		t.Fatalf("PostToolUse reply with unreachable server = %s, want {}", out)
	}
	st := newC().loadState()
	if entry := st.SessionModels["conv-down"]; entry == nil || entry.Model != "claude-haiku-5-5" {
		t.Fatalf("state model = %+v, want claude-haiku-5-5", entry)
	}
	queuedSwitch := false
	for _, q := range st.Outbox {
		if q.Event.Event == harness.EventPostModelSwitch && q.Event.SessionID == "conv-down" && q.Event.FromModel == "claude-fable-5-2" && q.Event.Model == "claude-haiku-5-5" {
			queuedSwitch = true
		}
	}
	if !queuedSwitch {
		t.Fatalf("failed PostModelSwitch not queued in outbox: %+v", st.Outbox)
	}
}

// TestHarnessModelSwitchSessionStartSemanticsAndLRUCap verifies SessionStart
// fresh/clear vs resume/compact handling, Gemini CLI auto/switch handling,
// deterministic LRU eviction at harnessStateCap, and concurrent race safety.
func TestHarnessModelSwitchSessionStartSemanticsAndLRUCap(t *testing.T) {
	rec := &switchRecorder{}
	e := newEnvServing(t, nil, rec.wrap)
	e.runnerUser("robin")
	t.Setenv("WAYPOINT_MACHINE", "gem-box")
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "1")
	cwd := t.TempDir()

	newC := func() *cli {
		c, err := newCLI(io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	// 1. Gemini CLI: BeforeAgent baselines, AfterTool with "auto" ignored,
	// AfterTool with new model emits PostModelSwitch.
	runHarnessHook(t, newC(), "gemini-cli", harness.KindEvent, map[string]any{
		"session_id": "gem-1", "cwd": cwd, "hook_event_name": "BeforeAgent", "model": "gemini-4-neon", "prompt": "hi",
	}, false)
	runHarnessHook(t, newC(), "gemini-cli", harness.KindPostTool, map[string]any{
		"session_id": "gem-1", "cwd": cwd, "hook_event_name": "AfterTool", "model": "auto", "tool_name": "run_shell_command",
	}, false)
	runHarnessHook(t, newC(), "gemini-cli", harness.KindPostTool, map[string]any{
		"session_id": "gem-1", "cwd": cwd, "hook_event_name": "AfterTool", "model": "gemini-3.8-flash", "tool_name": "run_shell_command",
	}, false)
	sw := rec.switches()
	if len(sw) != 1 || sw[0]["cli"] != "gemini-cli" || sw[0]["from_model"] != "gemini-4-neon" || sw[0]["model"] != "gemini-3.8-flash" {
		t.Fatalf("Gemini CLI switches = %v", sw)
	}

	// 2. SessionStart(source="resume") with empty model preserves existing baseline
	// so a subsequent model change still emits PostModelSwitch.
	runHarnessHook(t, newC(), "gemini-cli", harness.KindEvent, map[string]any{
		"session_id": "gem-1", "cwd": cwd, "hook_event_name": "SessionStart", "source": "resume", "model": "",
	}, false)
	if entry := newC().loadState().SessionModels["gem-1"]; entry == nil || entry.Model != "gemini-3.8-flash" {
		t.Fatalf("resume with empty model cleared baseline: %+v", entry)
	}

	// 3. Fresh SessionStart(source="startup") with empty model clears stale baseline
	// so the next hook re-baselines without emitting a false switch.
	runHarnessHook(t, newC(), "gemini-cli", harness.KindEvent, map[string]any{
		"session_id": "gem-1", "cwd": cwd, "hook_event_name": "SessionStart", "source": "startup", "model": "",
	}, false)
	if _, ok := newC().loadState().SessionModels["gem-1"]; ok {
		t.Fatal("fresh startup SessionStart with empty model left stale baseline")
	}
	runHarnessHook(t, newC(), "gemini-cli", harness.KindPostTool, map[string]any{
		"session_id": "gem-1", "cwd": cwd, "hook_event_name": "AfterTool", "model": "gemini-4-neon", "tool_name": "run_shell_command",
	}, false)
	if n := len(rec.switches()); n != 1 {
		t.Fatalf("re-baseline after fresh SessionStart sent spurious switch: %d", n)
	}

	// 4. Deterministic LRU eviction past harnessStateCap keeps newest sessions.
	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	oldNow := hookNow
	curNow := base
	hookNow = func() time.Time { return curNow }
	t.Cleanup(func() { hookNow = oldNow })

	c := newC()
	for i := range harnessStateCap + 5 {
		curNow = base.Add(time.Duration(i) * time.Second)
		sid := fmt.Sprintf("lru-%03d", i)
		c.observeHarnessModel(sid, "gemini-4-neon", true, false)
	}
	st := c.loadState()
	if len(st.SessionModels) != harnessStateCap {
		t.Fatalf("SessionModels len = %d, want %d", len(st.SessionModels), harnessStateCap)
	}
	if _, ok := st.SessionModels["lru-000"]; ok {
		t.Fatal("oldest session lru-000 was not evicted")
	}
	if _, ok := st.SessionModels[fmt.Sprintf("lru-%03d", harnessStateCap+4)]; !ok {
		t.Fatal("newest session was evicted")
	}

	// 5. Concurrent race on the same A->B switch emits exactly once.
	raceC := newC()
	raceC.observeHarnessModel("race-1", "model-a", true, false)
	var wg sync.WaitGroup
	var winners atomic.Int32
	startCh := make(chan struct{})
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh
			lc, err := newCLI(io.Discard, io.Discard)
			if err != nil {
				return
			}
			if _, ok := lc.observeHarnessModel("race-1", "model-b", false, false); ok {
				winners.Add(1)
			}
		}()
	}
	close(startCh)
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("concurrent switch winners = %d, want 1", winners.Load())
	}
}

// TestHarnessModelSwitchLargeTranscriptDoesNotRevertToStaleHead verifies that
// when a >4 MiB transcript has >1 MiB of trailing tool output with no model
// line, the latest-model lookup returns empty and preserves the current
// baseline rather than falling back to the session's earliest model at the
// head of the file (preventing false ping-pong switches on Codex/Antigravity).
func TestHarnessModelSwitchLargeTranscriptDoesNotRevertToStaleHead(t *testing.T) {
	rec := &switchRecorder{}
	e := newEnvServing(t, nil, rec.wrap)
	e.runnerUser("robin")
	t.Setenv("WAYPOINT_MACHINE", "codex-big")
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "1")
	cwd := t.TempDir()

	// Build a >6 MiB Codex transcript: fable at byte 0, 4.5 MiB padding,
	// haiku mid-file, then >1.5 MiB of trailing tool output after haiku.
	transcript := filepath.Join(t.TempDir(), "rollout-big.jsonl")
	padLine := `{"type":"event_msg","payload":"` + strings.Repeat("x", 1000) + `"}` + "\n"
	var buf bytes.Buffer
	buf.WriteString(`{"type":"turn_context","payload":{"model":"claude-fable-5-2","effort":"high"}}` + "\n")
	for range 4500 {
		buf.WriteString(padLine)
	}
	buf.WriteString(`{"type":"turn_context","payload":{"model":"claude-haiku-5-5","effort":"low"}}` + "\n")
	if err := os.WriteFile(transcript, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := newCLI(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	// Baseline on the latest model currently at the tail (claude-haiku-5-5).
	runHarnessHook(t, c, "codex", harness.KindEvent, map[string]any{
		"session_id": "codex-big-1", "cwd": cwd, "hook_event_name": "UserPromptSubmit",
		"prompt": "work", "transcript_path": transcript,
	}, false)
	if entry := c.loadState().SessionModels["codex-big-1"]; entry == nil || entry.Model != "claude-haiku-5-5" {
		t.Fatalf("baseline = %+v, want claude-haiku-5-5", entry)
	}

	// Append >1.5 MiB of tool output so the haiku turn_context falls out of the
	// 1 MiB tail window, while fable sits at byte 0 (head).
	f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	for range 1600 {
		if _, err := f.WriteString(padLine); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
	}
	_ = f.Close()

	// Stop must NOT fall back to fable at the head and emit a false switch.
	runHarnessHook(t, c, "codex", harness.KindStop, map[string]any{
		"session_id": "codex-big-1", "cwd": cwd, "hook_event_name": "Stop",
		"transcript_path": transcript, "last_assistant_message": "done",
	}, false)
	if n := len(rec.switches()); n != 0 {
		t.Fatalf("Stop after >1 MiB output emitted %d false switch(es): %v", n, rec.switches())
	}
	if entry := c.loadState().SessionModels["codex-big-1"]; entry == nil || entry.Model != "claude-haiku-5-5" {
		t.Fatalf("baseline after >1 MiB output = %+v, want claude-haiku-5-5", entry)
	}

	// Weakest-model lookup (harnessSessionModel) still scans head+tail and sees
	// fable from the head (since haiku sits in the middle gap between head 4 MiB
	// and tail 1 MiB), whereas latest-model lookup returns empty rather than
	// falling back to fable.
	if m, _ := codexTranscriptModel(transcript); m != "claude-fable-5-2" {
		t.Fatalf("codexTranscriptModel = %q, want claude-fable-5-2", m)
	}
	if m, _ := codexTranscriptLatestModel(transcript); m != "" {
		t.Fatalf("codexTranscriptLatestModel = %q, want empty", m)
	}
	// When haiku is appended in the tail, weakest-model lookup sees haiku (not fable).
	fTail, err := os.OpenFile(transcript, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fTail.WriteString(`{"type":"turn_context","payload":{"model":"claude-haiku-5-5","effort":"low"}}` + "\n"); err != nil {
		_ = fTail.Close()
		t.Fatal(err)
	}
	_ = fTail.Close()
	if m, _ := codexTranscriptModel(transcript); m != "claude-haiku-5-5" {
		t.Fatalf("codexTranscriptModel with tail haiku = %q, want claude-haiku-5-5", m)
	}

	// 1 MiB + 1 byte file where line 1 (byte 0) is the only model-bearing line:
	// scanTailOnly must not discard byte 0's complete first line (Audit #4317.5).
	exactPlusOne := filepath.Join(t.TempDir(), "tail-plus-one.jsonl")
	firstLine := `{"type":"turn_context","payload":{"model":"gpt-5.3-codex","effort":"high"}}` + "\n"
	var exactBuf bytes.Buffer
	exactBuf.WriteString(firstLine)
	for exactBuf.Len() < harnessModelTailMax+1 {
		rem := (harnessModelTailMax + 1) - exactBuf.Len()
		if rem >= 1025 {
			exactBuf.WriteString(strings.Repeat("x", 1024) + "\n")
		} else if rem >= 2 {
			exactBuf.WriteString(strings.Repeat("x", rem-1) + "\n")
		} else {
			exactBuf.WriteByte('\n')
		}
	}
	if exactBuf.Len() != harnessModelTailMax+1 {
		t.Fatalf("exactPlusOne size = %d, want %d", exactBuf.Len(), harnessModelTailMax+1)
	}
	if err := os.WriteFile(exactPlusOne, exactBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if m, eff := harnessLatestModel("codex", "codex-plus-one", exactPlusOne); m != "gpt-5.3-codex" || eff != "high" {
		t.Fatalf("harnessLatestModel(1MiB+1) = (%q, %q), want (gpt-5.3-codex, high)", m, eff)
	}

	// Boundary & CRLF direct checks for latest-model tail scanning:
	// 1) Exact boundary at tailOff (line starts right at size - harnessModelTailMax) with CRLF.
	crlfFile := filepath.Join(t.TempDir(), "crlf-boundary.jsonl")
	targetLine := `{"type":"turn_context","payload":{"model":"gpt-5.2-codex","effort":"medium"}}` + "\r\n"
	fill := strings.Repeat("y", 1024) + "\r\n"
	// Build a file > harnessModelTailMax where targetLine begins exactly at size - harnessModelTailMax.
	var tailBuf bytes.Buffer
	tailBuf.WriteString(targetLine)
	for tailBuf.Len() < harnessModelTailMax {
		rem := harnessModelTailMax - tailBuf.Len()
		if rem >= len(fill) {
			tailBuf.WriteString(fill)
		} else if rem >= 2 {
			tailBuf.WriteString(strings.Repeat("z", rem-2) + "\r\n")
		} else {
			tailBuf.WriteString("\n")
		}
	}
	var fullBuf bytes.Buffer
	fullBuf.WriteString(`{"type":"turn_context","payload":{"model":"claude-fable-5-2","effort":"high"}}` + "\r\n")
	fullBuf.WriteString(strings.Repeat("a", 2048) + "\r\n")
	fullBuf.Write(tailBuf.Bytes())
	if err := os.WriteFile(crlfFile, fullBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if m, eff := codexTranscriptLatestModel(crlfFile); m != "gpt-5.2-codex" || eff != "medium" {
		t.Fatalf("exact tail boundary CRLF = (%q, %q), want (gpt-5.2-codex, medium)", m, eff)
	}
}

// TestHarnessModelSwitchEffortSuffixNoPingPong verifies that alternating between
// a bare wire modelName ("gemini-4-neon") and an effort-suffixed transcript
// model ("gemini-4-neon-high") does not emit spurious PostModelSwitch events,
// while a real effort change ("gemini-4-neon-high" -> "gemini-4-neon-low") or
// variant change ("gpt-5.1-codex" -> "gpt-5.1-codex-max") still emits one.
func TestHarnessModelSwitchEffortSuffixNoPingPong(t *testing.T) {
	rec := &switchRecorder{}
	e := newEnvServing(t, nil, rec.wrap)
	e.runnerUser("robin")
	t.Setenv("WAYPOINT_MACHINE", "agy-effort")
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "1")
	cwd := t.TempDir()

	tr := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeTr := func(model string) {
		line := fmt.Sprintf(`{"step_index":1,"type":"PLANNER_RESPONSE","model":%q}`+"\n", model)
		if err := os.WriteFile(tr, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeTr("gemini-4-neon-high")

	c, err := newCLI(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	// SessionStart reports bare wire model "gemini-4-neon".
	runHarnessHook(t, c, "antigravity", harness.KindEvent, map[string]any{
		"conversationId": "conv-eff", "cwd": cwd, "modelName": "gemini-4-neon", "transcriptPath": tr,
	}, false)
	// PreInvocation reports "auto", falling back to transcript "gemini-4-neon-high":
	// must silently refine baseline without emitting a false switch.
	runHarnessHook(t, c, "antigravity", harness.KindPreInvocation, map[string]any{
		"conversationId": "conv-eff", "cwd": cwd, "hookEventName": "PreInvocation",
		"modelName": "auto", "lastUserInput": "check", "transcriptPath": tr,
	}, false)
	// PostToolUse reports bare wire "gemini-4-neon" again: must keep richer baseline
	// ("gemini-4-neon-high") and emit 0 switches.
	runHarnessHook(t, c, "antigravity", harness.KindPostTool, map[string]any{
		"conversationId": "conv-eff", "cwd": cwd, "hookEventName": "PostToolUse",
		"modelName": "gemini-4-neon", "transcriptPath": tr,
		"toolCall": map[string]any{"id": "tc-1", "name": "run_command", "args": map[string]any{"CommandLine": "echo hi"}},
	}, false)
	if n := len(rec.switches()); n != 0 {
		t.Fatalf("bare<->effort-suffixed wire/transcript alternation emitted %d spurious switches: %v", n, rec.switches())
	}
	if entry := c.loadState().SessionModels["conv-eff"]; entry == nil || entry.Model != "gemini-4-neon-high" {
		t.Fatalf("refined baseline = %+v, want gemini-4-neon-high", entry)
	}

	// Real effort downgrade in transcript (high -> low) MUST emit PostModelSwitch.
	writeTr("gemini-4-neon-low")
	runHarnessHook(t, c, "antigravity", harness.KindStop, map[string]any{
		"conversationId": "conv-eff", "cwd": cwd, "hookEventName": "Stop",
		"modelName": "auto", "transcriptPath": tr,
	}, false)
	sw := rec.switches()
	if len(sw) != 1 || sw[0]["from_model"] != "gemini-4-neon-high" || sw[0]["model"] != "gemini-4-neon-low" {
		t.Fatalf("real effort downgrade switches = %v, want 1 (high -> low)", sw)
	}

	// Model variant "-max" after "codex" is NOT an effort suffix: gpt-5.1-codex -> gpt-5.1-codex-max switches.
	runHarnessHook(t, c, "gemini-cli", harness.KindEvent, map[string]any{
		"session_id": "var-1", "cwd": cwd, "hook_event_name": "BeforeAgent", "model": "gpt-5.1-codex", "prompt": "hi",
	}, false)
	runHarnessHook(t, c, "gemini-cli", harness.KindPostTool, map[string]any{
		"session_id": "var-1", "cwd": cwd, "hook_event_name": "AfterTool", "model": "gpt-5.1-codex-max", "tool_name": "run_shell_command",
	}, false)
	sw = rec.switches()
	if len(sw) != 2 || sw[1]["from_model"] != "gpt-5.1-codex" || sw[1]["model"] != "gpt-5.1-codex-max" {
		t.Fatalf("codex-max variant switches = %v, want 2nd switch gpt-5.1-codex -> gpt-5.1-codex-max", sw)
	}
}

// TestHarnessModelSwitchTrueLRUAndResilience verifies throttled LRU timestamp
// refreshes keep active long-lived sessions from being evicted ahead of newer
// idle sessions, 24h sessionModelTTL expiration, legacy/corrupt state.json
// recovery, state-lock contention retry on the next hook, and unwatched
// PreToolUse fast-path isolation (WP-2283).
func TestHarnessModelSwitchTrueLRUAndResilience(t *testing.T) {
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	oldNow := hookNow
	curNow := base
	hookNow = func() time.Time { return curNow }
	t.Cleanup(func() { hookNow = oldNow })

	c, err := newCLI(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Legacy state.json without session_models loads cleanly.
	if err := os.WriteFile(filepath.Join(c.dir, "state.json"), []byte(`{"session_roots":{"old":"\/tmp"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := c.loadState(); st.SessionRoots["old"] != "/tmp" || len(st.SessionModels) != 0 {
		t.Fatalf("legacy state.json load = %+v", st)
	}

	// 2. Active long-lived session ("active-0") starts first, is touched after
	// modelTouchInterval, and must survive 50 newer idle sessions while the
	// oldest untouched idle session ("idle-1") is evicted.
	c.observeHarnessModel("active-0", "gemini-4-neon", true, false)
	for i := 1; i <= harnessStateCap-1; i++ {
		curNow = base.Add(time.Duration(i) * time.Second)
		c.observeHarnessModel(fmt.Sprintf("idle-%03d", i), "gemini-4-neon", true, false)
	}
	// Advance 15 minutes and re-observe same model on active-0.
	curNow = base.Add(15 * time.Minute)
	if _, switched := c.observeHarnessModel("active-0", "gemini-4-neon", false, false); switched {
		t.Fatal("same-model LRU touch emitted spurious switch")
	}
	// Insert 2 more sessions past cap: idle-001 and idle-002 should evict, active-0 must stay.
	curNow = curNow.Add(time.Second)
	c.observeHarnessModel("newer-1", "gemini-4-neon", true, false)
	curNow = curNow.Add(time.Second)
	c.observeHarnessModel("newer-2", "gemini-4-neon", true, false)
	st := c.loadState()
	if _, ok := st.SessionModels["active-0"]; !ok {
		t.Fatal("active long-lived session active-0 was evicted despite recent activity")
	}
	if _, ok := st.SessionModels["idle-001"]; ok {
		t.Fatal("oldest idle session idle-001 should have been evicted")
	}

	// 2b. Dormant session past sessionModelTTL (24h, e.g. standalone Antigravity
	// with no SessionEnd hook) expires cleanly and re-baselines without emitting
	// a spurious switch.
	curNow = curNow.Add(sessionModelTTL + time.Minute)
	if from, switched := c.observeHarnessModel("active-0", "gemini-4-carbon", false, false); switched {
		t.Fatalf("expired dormant session emitted spurious switch from %q", from)
	}
	if entry := c.loadState().SessionModels["active-0"]; entry == nil || entry.Model != "gemini-4-carbon" {
		t.Fatalf("re-baselined expired session = %+v, want gemini-4-carbon", entry)
	}
}

// TestHarnessModelSwitchLockContentionCorruptStateAndUnwatchedPreTool exercises
// behavioral edge cases through runHarnessHook: state-lock contention suppresses
// emission cleanly until the next hook, corrupt state.json recovers cleanly,
// and unwatched PreToolUse tools fast-path without touching SessionModels.
func TestHarnessModelSwitchLockContentionCorruptStateAndUnwatchedPreTool(t *testing.T) {
	rec := &switchRecorder{}
	e := newEnvServing(t, nil, rec.wrap)
	e.runnerUser("robin")
	t.Setenv("WAYPOINT_MACHINE", "agy-edge")
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "1")
	cwd := t.TempDir()

	c, err := newCLI(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Corrupt state.json recovers cleanly on SessionStart + switch.
	if err := os.WriteFile(filepath.Join(c.dir, "state.json"), []byte("{not valid json"), 0o600); err != nil {
		t.Fatal(err)
	}
	runHarnessHook(t, c, "antigravity", harness.KindEvent, map[string]any{
		"conversationId": "conv-edge", "cwd": cwd, "hookEventName": "SessionStart", "modelName": "gemini-4-neon-high",
	}, false)
	if entry := c.loadState().SessionModels["conv-edge"]; entry == nil || entry.Model != "gemini-4-neon-high" {
		t.Fatalf("baseline after corrupt state = %+v, want gemini-4-neon-high", entry)
	}

	// 2. Unwatched PreToolUse fast-paths without emitting a switch or mutating SessionModels.
	runHarnessHook(t, c, "antigravity", harness.KindPreTool, map[string]any{
		"conversationId": "conv-edge", "cwd": cwd, "hookEventName": "PreToolUse", "modelName": "gemini-4-carbon-low",
		"toolCall": map[string]any{"id": "tc-unwatched", "name": "list_resources", "args": map[string]any{}},
	}, false)
	if n := len(rec.switches()); n != 0 {
		t.Fatalf("unwatched PreToolUse emitted %d switches: %v", n, rec.switches())
	}
	if entry := c.loadState().SessionModels["conv-edge"]; entry == nil || entry.Model != "gemini-4-neon-high" {
		t.Fatalf("unwatched PreToolUse mutated baseline: %+v", entry)
	}

	// 3. Held state.lock suppresses emission without losing the hook reply; once
	// released, the next hook observes the switch and emits PostModelSwitch.
	lockPath := filepath.Join(c.dir, "state.lock")
	if err := os.WriteFile(lockPath, []byte("held"), 0o600); err != nil {
		t.Fatal(err)
	}
	reply := runHarnessHook(t, c, "antigravity", harness.KindPostTool, map[string]any{
		"conversationId": "conv-edge", "cwd": cwd, "hookEventName": "PostToolUse", "modelName": "gemini-4-carbon-low",
		"toolCall": map[string]any{"id": "tc-locked", "name": "run_command", "args": map[string]any{"CommandLine": "echo locked"}},
	}, false)
	if reply == "" {
		t.Fatal("expected valid PostToolUse reply even when state.lock is held")
	}
	if n := len(rec.switches()); n != 0 {
		t.Fatalf("contended hook emitted %d switches while state.lock was held", n)
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	runHarnessHook(t, c, "antigravity", harness.KindPostTool, map[string]any{
		"conversationId": "conv-edge", "cwd": cwd, "hookEventName": "PostToolUse", "modelName": "gemini-4-carbon-low",
		"toolCall": map[string]any{"id": "tc-unlocked", "name": "run_command", "args": map[string]any{"CommandLine": "echo ok"}},
	}, false)
	sw := rec.switches()
	if len(sw) != 1 || sw[0]["from_model"] != "gemini-4-neon-high" || sw[0]["model"] != "gemini-4-carbon-low" {
		t.Fatalf("post-contention switch = %v, want 1 switch gemini-4-neon-high -> gemini-4-carbon-low", sw)
	}
}

// TestHarnessModelSwitchUnboundAntigravitySubagentIsolated verifies that an
// Antigravity subagent whose launch is missing/expired from SubagentLaunches
// (known only via conversation_summaries.db) still never pollutes SessionModels
// or emits phantom PostModelSwitch events on PreToolUse/PostToolUse (Audit #4317.11).
func TestHarnessModelSwitchUnboundAntigravitySubagentIsolated(t *testing.T) {
	rec := &switchRecorder{}
	e := newEnvServing(t, nil, rec.wrap)
	e.runnerUser("robin")
	t.Setenv("WAYPOINT_MACHINE", "agy-unbound")
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "1")
	cwd := t.TempDir()

	home := t.TempDir()
	brain := filepath.Join(home, ".gemini", "antigravity", "brain")
	const subConv = "conv-sub-unbound"
	seedConversationSummary(t, brain, subConv, "conv-parent")
	tr := filepath.Join(brain, subConv, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(tr), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tr, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := newCLI(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	// Fire PreToolUse (model A) then PostToolUse (model B) without any
	// SubagentLaunches entry in state.json.
	runHarnessHook(t, c, "antigravity", harness.KindPreTool, map[string]any{
		"conversationId": subConv, "cwd": cwd, "hookEventName": "PreToolUse",
		"modelName": "gemini-4-neon-high", "transcriptPath": tr,
		"toolCall": map[string]any{"id": "tc-1", "name": "run_command", "args": map[string]any{"CommandLine": "echo hi"}},
	}, false)
	runHarnessHook(t, c, "antigravity", harness.KindPostTool, map[string]any{
		"conversationId": subConv, "cwd": cwd, "hookEventName": "PostToolUse",
		"modelName": "gemini-4-carbon-low", "transcriptPath": tr,
		"toolCall": map[string]any{"id": "tc-1", "name": "run_command", "args": map[string]any{"CommandLine": "echo hi"}},
	}, false)

	if n := len(rec.switches()); n != 0 {
		t.Fatalf("unbound Antigravity subagent emitted %d PostModelSwitch events: %v", n, rec.switches())
	}
	if _, leaked := c.loadState().SessionModels[subConv]; leaked {
		t.Fatalf("unbound Antigravity subagent %q leaked into SessionModels", subConv)
	}
}

type writeObserver struct {
	buf     bytes.Buffer
	onWrite func()
	fired   bool
}

func (w *writeObserver) Write(p []byte) (int, error) {
	if !w.fired && w.onWrite != nil {
		w.fired = true
		w.onWrite()
	}
	return w.buf.Write(p)
}

// TestHarnessModelSwitchSessionStartAndEndDeferredPostReply verifies that both
// SessionStart baselining and SessionEnd cleanup run after writeAdapterReply so
// neither transcript scanning nor state-lock waits delay hook replies (Audit #4317.8, #4317.14).
func TestHarnessModelSwitchSessionStartAndEndDeferredPostReply(t *testing.T) {
	rec := &switchRecorder{}
	e := newEnvServing(t, nil, rec.wrap)
	e.runnerUser("robin")
	t.Setenv("WAYPOINT_MACHINE", "agy-defer")
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "1")
	cwd := t.TempDir()

	c, err := newCLI(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	adapter := harness.ByName("gemini-cli")
	const sessID = "sess-defer-1"

	// SessionStart: SessionModels[sessID] must NOT exist yet at stdout write time,
	// and MUST exist once hookRun returns.
	var startSawModel bool
	startOut := &writeObserver{onWrite: func() {
		startSawModel = c.loadState().SessionModels[sessID] != nil
	}}
	startPayload, _ := json.Marshal(map[string]any{
		"session_id": sessID, "cwd": cwd, "hook_event_name": "SessionStart", "model": "gemini-4-neon-high",
	})
	hookRun(c, adapter, harness.KindEvent, bytes.NewReader(startPayload), startOut, false)
	if !startOut.fired {
		t.Fatal("SessionStart wrote no reply")
	}
	if startSawModel {
		t.Fatal("SessionStart wrote SessionModels synchronously before writeAdapterReply")
	}
	if entry := c.loadState().SessionModels[sessID]; entry == nil || entry.Model != "gemini-4-neon-high" {
		t.Fatalf("SessionStart post-write baseline = %+v, want gemini-4-neon-high", entry)
	}

	// Resume with a changed non-empty model re-baselines without emitting a switch (Audit #4317.21).
	runHarnessHook(t, c, "gemini-cli", harness.KindEvent, map[string]any{
		"session_id": sessID, "cwd": cwd, "hook_event_name": "SessionStart", "source": "resume", "model": "gemini-4-carbon-low",
	}, false)
	if n := len(rec.switches()); n != 0 {
		t.Fatalf("SessionStart(resume) with changed model emitted %d switches: %v", n, rec.switches())
	}
	if entry := c.loadState().SessionModels[sessID]; entry == nil || entry.Model != "gemini-4-carbon-low" {
		t.Fatalf("SessionStart(resume) baseline = %+v, want gemini-4-carbon-low", entry)
	}

	// SessionEnd: SessionModels[sessID] must STILL exist at stdout write time,
	// and MUST be cleared once hookRun returns.
	var endStillHadModel bool
	endOut := &writeObserver{onWrite: func() {
		endStillHadModel = c.loadState().SessionModels[sessID] != nil
	}}
	endPayload, _ := json.Marshal(map[string]any{
		"session_id": sessID, "cwd": cwd, "hook_event_name": "SessionEnd",
	})
	hookRun(c, adapter, harness.KindSessionEnd, bytes.NewReader(endPayload), endOut, false)
	if !endOut.fired {
		t.Fatal("SessionEnd wrote no reply")
	}
	if !endStillHadModel {
		t.Fatal("SessionEnd cleared SessionModels synchronously before writeAdapterReply")
	}
	if entry := c.loadState().SessionModels[sessID]; entry != nil {
		t.Fatalf("SessionEnd left SessionModels entry %+v after hookRun returned", entry)
	}
}

// TestHarnessModelSwitchCommandDispatchAndUnitParsers covers the registered
// `wp hook model-switch` CLI subcommand (valid payload with source="inferred"
// and malformed stdin) plus direct unit tests for sameObservedModel,
// parseAntigravityModelLine, parseCodexModelLine, and malformed lines in
// scanTailOnly (Audit #4317.23, #4317.24).
func TestHarnessModelSwitchCommandDispatchAndUnitParsers(t *testing.T) {
	// 1. Direct unit checks for sameObservedModel.
	sameCases := []struct {
		prev, next string
		wantSame   bool
		wantKeep   string
	}{
		{"gemini-4-neon", "gemini-4-neon", true, "gemini-4-neon"},
		{"gemini-4-neon", "gemini-4-neon-high", true, "gemini-4-neon-high"},
		{"gemini-4-neon-high", "gemini-4-neon", true, "gemini-4-neon-high"},
		{"gemini-4-neon-high", "gemini-4-neon-low", false, "gemini-4-neon-low"},
		{"gpt-5.1-codex", "gpt-5.1-codex-max", false, "gpt-5.1-codex-max"},
		{"gemini-4-neon-high", "gemini-4-carbon-high", false, "gemini-4-carbon-high"},
	}
	for _, tc := range sameCases {
		gotSame, gotKeep := sameObservedModel(tc.prev, tc.next)
		if gotSame != tc.wantSame || gotKeep != tc.wantKeep {
			t.Errorf("sameObservedModel(%q, %q) = (%v, %q), want (%v, %q)", tc.prev, tc.next, gotSame, gotKeep, tc.wantSame, tc.wantKeep)
		}
	}

	// 2. Direct unit checks for parseAntigravityModelLine & parseCodexModelLine.
	if got := parseAntigravityModelLine([]byte(`{"type":"PLANNER_RESPONSE","model":"gemini-4-neon-high[1m]"}`)); got != "gemini-4-neon-high" {
		t.Fatalf("parseAntigravityModelLine valid = %q, want gemini-4-neon-high", got)
	}
	if got := parseAntigravityModelLine([]byte(`{"type":"PLANNER_RESPONSE","model":"auto"}`)); got != "" {
		t.Fatalf("parseAntigravityModelLine auto = %q, want empty", got)
	}
	if got := parseAntigravityModelLine([]byte(`{"type":"PLANNER_RESPONSE","model":truncated`)); got != "" {
		t.Fatalf("parseAntigravityModelLine truncated = %q, want empty", got)
	}
	if m, eff, ok := parseCodexModelLine([]byte(`{"type":"turn_context","payload":{"model":"gpt-5.3-codex","reasoning_effort":"high"}}`)); !ok || m != "gpt-5.3-codex" || eff != "high" {
		t.Fatalf("parseCodexModelLine valid = (%q, %q, %v)", m, eff, ok)
	}
	if m, eff, ok := parseCodexModelLine([]byte(`{"type":"turn_context","model":"broken`)); ok || m != "" || eff != "" {
		t.Fatalf("parseCodexModelLine truncated = (%q, %q, %v), want empty/false", m, eff, ok)
	}

	// 3. Malformed/truncated marker lines in scanTailOnly do not break valid lines.
	malformedTr := filepath.Join(t.TempDir(), "malformed.jsonl")
	content := strings.Join([]string{
		`{"type":"PLANNER_RESPONSE","model":"gemini-4-neon-high"}`,
		`{"type":"PLANNER_RESPONSE","model":not-json-truncated`,
		`{"type":"PLANNER_RESPONSE","model":"gemini-4-carbon-low"}`,
		`{"type":"PLANNER_RESPONSE","model":"<synthetic>"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(malformedTr, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := antigravityTranscriptLatestModel(malformedTr); got != "gemini-4-carbon-low" {
		t.Fatalf("antigravityTranscriptLatestModel(malformed) = %q, want gemini-4-carbon-low", got)
	}

	// 4. Command dispatch for `wp hook model-switch`: malformed stdin is silent,
	// valid stdin delivers PostModelSwitch with source="inferred".
	rec := &switchRecorder{}
	e := newEnvServing(t, nil, rec.wrap)
	e.runnerUser("robin")
	t.Setenv("WAYPOINT_MACHINE", "dispatch-box")
	cwd := t.TempDir()

	runDispatch := func(stdin string) int {
		oldStdin := os.Stdin
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.WriteString(stdin)
		_ = w.Close()
		os.Stdin = r
		defer func() {
			os.Stdin = oldStdin
			_ = r.Close()
		}()
		return run([]string{"hook", "model-switch"}, io.Discard, io.Discard)
	}

	if code := runDispatch("{not-json"); code != 0 {
		t.Fatalf("hook model-switch malformed stdin exit = %d, want 0", code)
	}
	if n := len(rec.switches()); n != 0 {
		t.Fatalf("malformed stdin emitted %d switches", n)
	}
	good, _ := json.Marshal(modelSwitchPayload{
		Harness:   "antigravity",
		SessionID: "dispatch-sess",
		Cwd:       cwd,
		FromModel: "gemini-4-neon-high",
		ToModel:   "gemini-4-carbon-low",
		Source:    "inferred",
	})
	if code := runDispatch(string(good)); code != 0 {
		t.Fatalf("hook model-switch valid stdin exit = %d, want 0", code)
	}
	sw := rec.switches()
	if len(sw) != 1 || sw[0]["from_model"] != "gemini-4-neon-high" || sw[0]["model"] != "gemini-4-carbon-low" || sw[0]["source"] != "inferred" {
		t.Fatalf("dispatched switches = %v, want 1 switch with source=inferred", sw)
	}
}
