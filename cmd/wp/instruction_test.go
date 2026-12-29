package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// subagentStartContext is the additionalContext a SubagentStart hook printed,
// "" when it printed nothing.
func subagentStartContext(t *testing.T, out string) string {
	t.Helper()
	if strings.TrimSpace(out) == "" {
		return ""
	}
	var o struct {
		Specific struct {
			Event   string `json:"hookEventName"`
			Context string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(out), &o); err != nil || o.Specific.Event != "SubagentStart" {
		t.Fatalf("SubagentStart output isn't hookSpecificOutput JSON: %q (%v)", out, err)
	}
	return o.Specific.Context
}

// Agent instructions end to end (WP-1559, ADR146): a person adds them with
// the CLI, the hooks hand each session and sub-agent the ones that fit it,
// an agent's change waits for a person, and a project can turn them off.
func TestCLIInstructionsReachTheSessionsTheyAreFor(t *testing.T) {
	s := newSessionEnv(t)
	key := s.project.Key
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CODE_SUBAGENT_MODEL", "")

	s.asHuman()
	out := s.wp("instruction", "add", "Fan out reading", "-p", key, "--scope", "main", "--model", "fable", "--model", "opus", "-m", "MAIN-TIP: hand reading to haiku workers.")
	if !strings.Contains(out, "Added #1 Fan out reading ("+key+")") || !strings.Contains(out, "main thread on fable, opus") || strings.Contains(out, "approve") {
		t.Fatalf("add as a person: %s", out)
	}
	s.wp("instruction", "add", "Worker report", "-p", key, "--scope", "subagent", "--agent-type", "*-worker", "--model", "haiku", "-m", "WORKER-TIP: report in five lines.")
	s.wp("instruction", "add", "Everyone", "-p", key, "-m", "ALL-TIP: say what you skipped.")
	if out, code := s.run("instruction", "add", "No text", "-p", key); code == 0 || !strings.Contains(out, "-m TEXT or -f FILE") {
		t.Errorf("add without text: %d %s", code, out)
	}

	s.asAgent()
	ctx := sessionStartContext(t, s.hook(in("sess-1", "SessionStart", s.repo, map[string]any{"source": "startup", "model": "claude-fable-5-2"})))
	if !strings.HasPrefix(ctx, "MAIN-TIP: hand reading to haiku workers.\n\nALL-TIP: say what you skipped.") || strings.Contains(ctx, "WORKER-TIP") {
		t.Fatalf("a Fable session's context: %q", ctx)
	}
	ctx = sessionStartContext(t, s.hook(in("sess-2", "SessionStart", s.repo, map[string]any{"source": "startup", "model": "claude-sonnet-5-5"})))
	if strings.Contains(ctx, "MAIN-TIP") || !strings.HasPrefix(ctx, "ALL-TIP") {
		t.Errorf("a Sonnet session's context: %q", ctx)
	}
	ctx = sessionStartContext(t, s.hook(in("sess-1", "SessionStart", s.repo, map[string]any{"source": "compact", "model": "claude-fable-5-2"})))
	if !strings.HasPrefix(ctx, "MAIN-TIP") {
		t.Errorf("after a compaction: %q", ctx)
	}

	sub := map[string]any{"agent_id": "a1", "agent_type": "haiku-worker"}
	if got := subagentStartContext(t, s.hook(in("sess-1", "SubagentStart", s.repo, sub))); got != "ALL-TIP: say what you skipped." {
		t.Errorf("a sub-agent of unknown model: %q", got)
	}
	var sink bytes.Buffer
	c, err := newCLI(&sink, &sink)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.updateState(func(st *State) {
		st.Reserved = map[string][]reservation{"sess-1": {{ID: "toolu_1", Type: "haiku-worker", Model: "claude-haiku-5-5", At: time.Now()}}}
	}); err != nil {
		t.Fatal(err)
	}
	sub["agent_id"] = "a2"
	if got := subagentStartContext(t, s.hook(in("sess-1", "SubagentStart", s.repo, sub))); got != "WORKER-TIP: report in five lines.\n\nALL-TIP: say what you skipped." {
		t.Errorf("a Haiku worker: %q", got)
	}
	t.Setenv("CLAUDE_CODE_SUBAGENT_MODEL", "claude-haiku-5-5")
	if got := subagentStartContext(t, s.hook(in("sess-1", "SubagentStart", s.repo, map[string]any{"agent_id": "a3", "agent_type": "Explore"}))); got != "ALL-TIP: say what you skipped." {
		t.Errorf("an Explore sub-agent: %q", got)
	}

	if out = s.wp("instruction", "show", "2"); !strings.Contains(out, "Sent 1 time: 0 sessions, 1 sub-agent") || !strings.Contains(out, "Not sent 1 time: the agent's model wasn't known.") {
		t.Errorf("show the worker instruction: %s", out)
	}
	if out = s.wp("instruction", "show", "1"); !strings.Contains(out, "Sent 2 times: 1 session, 0 sub-agents, 1 after a compaction.") {
		t.Errorf("show the main instruction: %s", out)
	}
	out = s.wp("instruction", "for", "-p", key, "--agent-type", "sonnet-worker", "--model", "claude-haiku-5-5")
	if !strings.HasPrefix(out, "WORKER-TIP") || !strings.Contains(out, "ALL-TIP") || strings.Contains(out, "MAIN-TIP") {
		t.Errorf("for a worker: %s", out)
	}

	out = s.wp("instruction", "edit", "3", "-m", "ALL-TIP v2")
	if !strings.Contains(out, "rev 2 waits for a person") || !strings.Contains(out, "wp instruction approve 3") {
		t.Errorf("an agent's edit: %s", out)
	}
	if _, code := s.run("instruction", "approve", "3"); code == 0 {
		t.Error("an agent approved its own change")
	}
	if _, code := s.run("instruction", "off", "1"); code == 0 {
		t.Error("an agent turned an instruction off")
	}
	if ctx = sessionStartContext(t, s.hook(in("sess-3", "SessionStart", s.repo, map[string]any{"source": "startup", "model": "claude-sonnet-5-5"}))); !strings.HasPrefix(ctx, "ALL-TIP: say what you skipped.") {
		t.Errorf("before approval: %q", ctx)
	}
	s.asHuman()
	if out = s.wp("instruction", "approve", "3"); !strings.Contains(out, "Approved: #3 Everyone") {
		t.Errorf("approve: %s", out)
	}
	if out = s.wp("instruction", "ls", "-p", key); strings.Contains(out, "waits") || strings.Count(strings.TrimSpace(out), "\n") != 2 {
		t.Errorf("ls: %s", out)
	}
	s.asAgent()
	if ctx = sessionStartContext(t, s.hook(in("sess-4", "SessionStart", s.repo, map[string]any{"source": "startup", "model": "claude-sonnet-5-5"}))); !strings.HasPrefix(ctx, "ALL-TIP v2") {
		t.Errorf("after approval: %q", ctx)
	}

	s.asHuman()
	s.wp("instruction", "delivery", "off", "-p", key)
	if out = s.wp("instruction", "for", "-p", key, "--model", "claude-fable-5-2"); !strings.Contains(out, "turned off") {
		t.Errorf("for, with delivery off: %s", out)
	}
	s.asAgent()
	if ctx = sessionStartContext(t, s.hook(in("sess-5", "SessionStart", s.repo, map[string]any{"source": "startup", "model": "claude-fable-5-2"}))); strings.Contains(ctx, "TIP") {
		t.Errorf("with delivery off: %q", ctx)
	}
	if got := subagentStartContext(t, s.hook(in("sess-5", "SubagentStart", s.repo, map[string]any{"agent_id": "b1", "agent_type": "Explore"}))); got != "" {
		t.Errorf("a sub-agent with delivery off: %q", got)
	}
	s.asHuman()
	s.wp("instruction", "delivery", "on", "-p", key)
	s.wp("instruction", "rm", "1", "--yes")
	if out = s.wp("instruction", "ls", "-p", key); strings.Contains(out, "Fan out") {
		t.Errorf("after rm: %s", out)
	}
}

// Cross-harness feature parity for per-model agent instructions (WP-2869 /
// design #552): verifies OpenCode, Codex, Gemini CLI, Antigravity, and Claude
// Code all deliver matching main-thread, subagent, late-bound model, model
// switch, and post-compaction instructions without leaking Claude-only settings
// into non-Claude harnesses.
func TestCrossHarnessInstructionParity(t *testing.T) {
	s := newSessionEnv(t)
	key := s.project.Key
	t.Setenv("HOME", t.TempDir())
	// Plant CLAUDE_CODE_SUBAGENT_MODEL to prove non-Claude subagents never leak it.
	t.Setenv("CLAUDE_CODE_SUBAGENT_MODEL", "claude-haiku-5-5")

	s.asHuman()
	s.wp("instruction", "add", "Global rule", "-p", key, "-m", "ALL-RULE")
	s.wp("instruction", "add", "Muse rule", "-p", key, "--scope", "main", "--model", "muse-ember", "-m", "MUSE-RULE")
	s.wp("instruction", "add", "DeepSeek rule", "-p", key, "--scope", "main", "--model", "deepseek", "-m", "DEEPSEEK-RULE")
	s.wp("instruction", "add", "Codex rule", "-p", key, "--scope", "main", "--model", "gpt-5.4", "-m", "GPT54-RULE")
	s.wp("instruction", "add", "Neon rule", "-p", key, "--scope", "main", "--model", "gemini-4-neon", "-m", "NEON-RULE")
	s.wp("instruction", "add", "Opus rule", "-p", key, "--scope", "main", "--model", "opus", "-m", "OPUS-RULE")
	s.wp("instruction", "add", "Compact rule", "-p", key, "--scope", "main", "--moment", "compact", "-m", "COMPACT-RULE")
	s.wp("instruction", "add", "Sub Haiku", "-p", key, "--scope", "subagent", "--model", "haiku", "-m", "SUB-HAIKU-RULE")
	s.wp("instruction", "add", "Sub DeepSeek", "-p", key, "--scope", "subagent", "--model", "deepseek", "-m", "SUB-DEEPSEEK-RULE")

	s.asAgent()
	runHook := func(harnessName, kind string, payload map[string]any) string {
		t.Helper()
		b, _ := json.Marshal(payload)
		var out, errBuf bytes.Buffer
		c, err := newCLI(&out, &errBuf)
		if err != nil {
			t.Fatal(err)
		}
		hookRun(c, harness.ByName(harnessName), kind, bytes.NewReader(b), &out, false)
		return out.String()
	}

	// 1. OpenCode: late-bound model via PostModelSwitch(source=context), model switch via prompt,
	// post-compaction re-delivery, and subagent model propagation without Claude env leak.
	ocStart := runHook("opencode", harness.KindEvent, map[string]any{
		"session_id": "oc-s1", "cwd": s.repo, "hook_event_name": "SessionStart",
	})
	if !strings.Contains(ocStart, "ALL-RULE") || strings.Contains(ocStart, "MUSE-RULE") {
		t.Fatalf("opencode SessionStart(unknown model) = %q", ocStart)
	}
	ocCtx := runHook("opencode", harness.KindEvent, map[string]any{
		"session_id": "oc-s1", "cwd": s.repo, "hook_event_name": "PostModelSwitch",
		"source": "context", "to_model": "opencode-go/muse-ember-1.1", "model": "opencode-go/muse-ember-1.1",
	})
	if !strings.Contains(ocCtx, "MUSE-RULE") || strings.Contains(ocCtx, "ALL-RULE") {
		t.Fatalf("opencode PostModelSwitch(context muse-ember) = %q", ocCtx)
	}
	ocPromptSame := runHook("opencode", harness.KindEvent, map[string]any{
		"session_id": "oc-s1", "cwd": s.repo, "hook_event_name": "UserPromptSubmit",
		"prompt": "hi", "model": "opencode-go/muse-ember-1.1",
	})
	if strings.Contains(ocPromptSame, "MUSE-RULE") || strings.Contains(ocPromptSame, "ALL-RULE") {
		t.Fatalf("opencode same-model prompt duplicated instructions: %q", ocPromptSame)
	}
	ocPromptSwitch := runHook("opencode", harness.KindEvent, map[string]any{
		"session_id": "oc-s1", "cwd": s.repo, "hook_event_name": "UserPromptSubmit",
		"prompt": "switch", "model": "opencode-go/deepseek-v4.1-flash",
	})
	if !strings.Contains(ocPromptSwitch, "DEEPSEEK-RULE") || strings.Contains(ocPromptSwitch, "ALL-RULE") {
		t.Fatalf("opencode switched prompt = %q", ocPromptSwitch)
	}
	ocCompact := runHook("opencode", harness.KindEvent, map[string]any{
		"session_id": "oc-s1", "cwd": s.repo, "hook_event_name": "SessionStart",
		"source": "compact", "model": "opencode-go/deepseek-v4.1-flash",
	})
	if !strings.Contains(ocCompact, "ALL-RULE") || !strings.Contains(ocCompact, "DEEPSEEK-RULE") || !strings.Contains(ocCompact, "COMPACT-RULE") {
		t.Fatalf("opencode compact SessionStart = %q", ocCompact)
	}
	ocSubKnown := runHook("opencode", harness.KindEvent, map[string]any{
		"session_id": "oc-s1", "cwd": s.repo, "hook_event_name": "SubagentStart",
		"agent_id": "oc-child-1", "agent_type": "worker", "model": "opencode-go/deepseek-v4.1-flash",
	})
	if !strings.Contains(ocSubKnown, "SUB-DEEPSEEK-RULE") || strings.Contains(ocSubKnown, "SUB-HAIKU-RULE") {
		t.Fatalf("opencode SubagentStart(deepseek) = %q", ocSubKnown)
	}
	ocSubUnknown := runHook("opencode", harness.KindEvent, map[string]any{
		"session_id": "oc-s1", "cwd": s.repo, "hook_event_name": "SubagentStart",
		"agent_id": "oc-child-2", "agent_type": "worker",
	})
	if strings.Contains(ocSubUnknown, "SUB-HAIKU-RULE") || !strings.Contains(ocSubUnknown, "ALL-RULE") {
		t.Fatalf("opencode SubagentStart(unknown) leaked CLAUDE_CODE_SUBAGENT_MODEL: %q", ocSubUnknown)
	}

	// 2. Codex: late model discovery on UserPromptSubmit, wire model on SubagentStart (no Claude leak), compact re-delivery.
	cxStart := runHook("codex", harness.KindEvent, map[string]any{
		"session_id": "cx-s1", "cwd": s.repo, "hook_event_name": "SessionStart",
	})
	if !strings.Contains(cxStart, "ALL-RULE") || strings.Contains(cxStart, "GPT54-RULE") {
		t.Fatalf("codex SessionStart(unknown) = %q", cxStart)
	}
	cxPrompt := runHook("codex", harness.KindEvent, map[string]any{
		"session_id": "cx-s1", "cwd": s.repo, "hook_event_name": "UserPromptSubmit",
		"prompt": "run tests", "model": "gpt-5.4",
	})
	if !strings.Contains(cxPrompt, "GPT54-RULE") || strings.Contains(cxPrompt, "ALL-RULE") {
		t.Fatalf("codex UserPromptSubmit(gpt-5.4) = %q", cxPrompt)
	}
	cxSub := runHook("codex", harness.KindEvent, map[string]any{
		"session_id": "cx-s1", "cwd": s.repo, "hook_event_name": "SubagentStart",
		"agent_id": "cx-child-1", "agent_type": "worker",
	})
	if strings.Contains(cxSub, "SUB-HAIKU-RULE") || !strings.Contains(cxSub, "ALL-RULE") {
		t.Fatalf("codex SubagentStart(unknown) leaked CLAUDE_CODE_SUBAGENT_MODEL: %q", cxSub)
	}

	// 3. Gemini CLI: late model discovery on BeforeAgent (UserPromptSubmit).
	gmStart := runHook("gemini-cli", harness.KindEvent, map[string]any{
		"session_id": "gm-s1", "cwd": s.repo, "hook_event_name": "SessionStart",
	})
	if !strings.Contains(gmStart, "ALL-RULE") || strings.Contains(gmStart, "NEON-RULE") {
		t.Fatalf("gemini SessionStart(unknown) = %q", gmStart)
	}
	gmPrompt := runHook("gemini-cli", harness.KindEvent, map[string]any{
		"session_id": "gm-s1", "cwd": s.repo, "hook_event_name": "BeforeAgent",
		"prompt": "fix bug", "model": "gemini-4-neon",
	})
	if !strings.Contains(gmPrompt, "NEON-RULE") || strings.Contains(gmPrompt, "ALL-RULE") {
		t.Fatalf("gemini BeforeAgent(gemini-4-neon) = %q", gmPrompt)
	}

	// 4. Antigravity: SessionStart with "auto" followed by PreInvocation with concrete model.
	agStart := runHook("antigravity", harness.KindEvent, map[string]any{
		"conversationId": "ag-s1", "cwd": s.repo, "hookEventName": "SessionStart", "modelName": "auto",
	})
	if !strings.Contains(agStart, "ALL-RULE") || strings.Contains(agStart, "NEON-RULE") {
		t.Fatalf("antigravity SessionStart(auto) = %q", agStart)
	}
	agPre := runHook("antigravity", harness.KindPreInvocation, map[string]any{
		"conversationId": "ag-s1", "cwd": s.repo, "hookEventName": "PreInvocation",
		"modelName": "gemini-4-neon", "lastUserInput": "implement feature", "invocationNum": 0, "initialNumSteps": 1,
	})
	if !strings.Contains(agPre, "NEON-RULE") || !strings.Contains(agPre, "injectSteps") || strings.Contains(agPre, "ALL-RULE") {
		t.Fatalf("antigravity PreInvocation(gemini-4-neon) = %q", agPre)
	}

	// 5. Claude Code: mid-session /model switch delivers new model instructions on next prompt without duplicates.
	clStart := s.hook(in("cl-s1", "SessionStart", s.repo, map[string]any{"source": "startup", "model": "claude-sonnet-5-5"}))
	if !strings.Contains(clStart, "ALL-RULE") || strings.Contains(clStart, "OPUS-RULE") {
		t.Fatalf("claude SessionStart(sonnet) = %q", clStart)
	}
	s.hook(in("cl-s1", "PostModelSwitch", s.repo, map[string]any{"from_model": "claude-sonnet-5-5", "to_model": "claude-opus-5-5"}))
	clPrompt := s.hook(in("cl-s1", "UserPromptSubmit", s.repo, map[string]any{"prompt": "architect this", "model": "claude-opus-5-5"}))
	if !strings.Contains(clPrompt, "OPUS-RULE") || strings.Contains(clPrompt, "ALL-RULE") {
		t.Fatalf("claude post-switch UserPromptSubmit(opus) = %q", clPrompt)
	}

	// 6. Non-Claude SessionStart(model="claude-opus-5-5") -> PostModelSwitch(deepseek) -> SessionStart(compact, model="")
	// must NOT poison ActiveModel with stale declaredModel ("claude-opus-5-5") from SessionStart.
	ocDeclStart := runHook("opencode", harness.KindEvent, map[string]any{
		"session_id": "oc-decl-1", "cwd": s.repo, "hook_event_name": "SessionStart", "model": "claude-opus-5-5",
	})
	if !strings.Contains(ocDeclStart, "OPUS-RULE") {
		t.Fatalf("oc-decl-1 startup = %q", ocDeclStart)
	}
	ocDeclSwitch := runHook("opencode", harness.KindEvent, map[string]any{
		"session_id": "oc-decl-1", "cwd": s.repo, "hook_event_name": "PostModelSwitch",
		"source": "context", "from_model": "claude-opus-5-5", "to_model": "opencode-go/deepseek-v4.1-flash", "model": "opencode-go/deepseek-v4.1-flash",
	})
	if !strings.Contains(ocDeclSwitch, "DEEPSEEK-RULE") {
		t.Fatalf("oc-decl-1 switch = %q", ocDeclSwitch)
	}
	ocDeclCompact := runHook("opencode", harness.KindEvent, map[string]any{
		"session_id": "oc-decl-1", "cwd": s.repo, "hook_event_name": "SessionStart", "source": "compact",
	})
	if strings.Contains(ocDeclCompact, "OPUS-RULE") || !strings.Contains(ocDeclCompact, "DEEPSEEK-RULE") {
		t.Fatalf("oc-decl-1 compact poisoned by stale declaredModel: %q", ocDeclCompact)
	}

	// 6b. Non-Claude transcript harness (Codex) upgraded mid-session from weaker
	// gpt-4o to stronger gpt-5.4: when wire `model` is omitted on UserPromptSubmit
	// or SessionStart(compact), ev.ActiveModel carries harnessLatestModel so
	// gpt-5.4 instructions are delivered rather than stale gpt-4o ones.
	codexTranscript := filepath.Join(t.TempDir(), "codex-upgrade.jsonl")
	if err := os.WriteFile(codexTranscript, []byte(
		`{"type":"turn_context","payload":{"model":"gpt-4o"}}`+"\n"+
			`{"type":"turn_context","payload":{"model":"gpt-5.4"}}`+"\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	codexUpStart := runHook("codex", harness.KindEvent, map[string]any{
		"session_id": "cx-up-1", "cwd": s.repo, "hook_event_name": "SessionStart", "model": "gpt-4o",
	})
	if strings.Contains(codexUpStart, "GPT54-RULE") {
		t.Fatalf("codex start on gpt-4o should not deliver gpt-5.4 rule: %q", codexUpStart)
	}
	codexUpPrompt := runHook("codex", harness.KindEvent, map[string]any{
		"session_id": "cx-up-1", "cwd": s.repo, "hook_event_name": "UserPromptSubmit",
		"prompt": "continue", "transcript_path": codexTranscript,
	})
	if !strings.Contains(codexUpPrompt, "GPT54-RULE") {
		t.Fatalf("codex upgraded UserPromptSubmit with empty wire model should deliver GPT54-RULE, got %q", codexUpPrompt)
	}
	codexUpCompact := runHook("codex", harness.KindEvent, map[string]any{
		"session_id": "cx-up-1", "cwd": s.repo, "hook_event_name": "SessionStart",
		"source": "compact", "transcript_path": codexTranscript,
	})
	if !strings.Contains(codexUpCompact, "GPT54-RULE") {
		t.Fatalf("codex upgraded SessionStart(compact) with empty wire model should deliver GPT54-RULE, got %q", codexUpCompact)
	}

	// 7. Suppress duplicate hook instruction delivery AND server telemetry over HTTP
	// when runner already injected them (X-Waypoint-Runner-Instructions-Delivered: 1).
	beforeMuseShow := s.wp("instruction", "show", "2")
	beforeDeepShow := s.wp("instruction", "show", "3")
	t.Setenv(runnerJobEnv, "1")
	t.Setenv(runnerInstructionsDeliveredEnv, "1")
	supStart := runHook("opencode", harness.KindEvent, map[string]any{
		"session_id": "oc-runner-1", "cwd": s.repo, "hook_event_name": "SessionStart", "model": "opencode-go/muse-ember-1.1",
	})
	if strings.Contains(supStart, "MUSE-RULE") || strings.Contains(supStart, "ALL-RULE") {
		t.Fatalf("runner SessionStart with WAYPOINT_RUNNER_INSTRUCTIONS_DELIVERED=1 should suppress duplicate instructions, got %q", supStart)
	}
	if !strings.Contains(supStart, `"serverOk":true`) {
		t.Fatalf("live OpenCode hook reply missing serverOk:true (6587.1), got %q", supStart)
	}
	// 7b. Real wp hook run against unreachable server omits serverOk so OpenCode retries (6587.1, c12117).
	{
		origServer := os.Getenv("WAYPOINT_SERVER")
		t.Setenv("WAYPOINT_SERVER", "http://127.0.0.1:1")
		deadCLI := &cli{dir: t.TempDir()}
		deadCLI.cfg.Server = "http://127.0.0.1:1"
		deadCLI.cfg.Token = "bad"
		deadCLI.out, deadCLI.err = &bytes.Buffer{}, &bytes.Buffer{}
		var deadOut bytes.Buffer
		deadPayload, _ := json.Marshal(map[string]any{
			"session_id": "oc-down-1", "cwd": s.repo, "hook_event_name": "PostModelSwitch",
			"source": "context", "to_model": "opencode-go/deepseek-v4.1-flash", "model": "opencode-go/deepseek-v4.1-flash",
		})
		hookRun(deadCLI, harness.ByName("opencode"), harness.KindEvent, bytes.NewReader(deadPayload), &deadOut, false)
		t.Setenv("WAYPOINT_SERVER", origServer)
		if strings.Contains(deadOut.String(), "serverOk") {
			t.Fatalf("unreachable server OpenCode reply must omit serverOk, got %q", deadOut.String())
		}
	}
	// 7c. Unreported jobs (WAYPOINT_RUNNER_UNREPORTED=1) and logged-out machines
	// return serverOk:true so OpenCode caches sessionInstrState instead of
	// re-running PostModelSwitch + git on every LLM turn (6735.3).
	for _, tc := range []struct {
		name       string
		unreported bool
		loggedOut  bool
	}{
		{name: "unreported", unreported: true},
		{name: "logged-out", loggedOut: true},
	} {
		origServer := os.Getenv("WAYPOINT_SERVER")
		origToken := os.Getenv("WAYPOINT_TOKEN")
		origUnrep := os.Getenv(runnerUnreportedEnv)
		if tc.unreported {
			t.Setenv(runnerUnreportedEnv, "1")
		}
		if tc.loggedOut {
			t.Setenv("WAYPOINT_SERVER", "")
			t.Setenv("WAYPOINT_TOKEN", "")
		}
		for _, payload := range []map[string]any{
			{"session_id": "oc-" + tc.name, "cwd": s.repo, "hook_event_name": "SessionStart", "model": "opencode-go/deepseek-v4.1-flash"},
			{"session_id": "oc-" + tc.name, "cwd": s.repo, "hook_event_name": "SubagentStart", "agent_id": "child-1", "agent_type": "worker", "model": "opencode-go/deepseek-v4.1-flash"},
			{"session_id": "oc-" + tc.name, "cwd": s.repo, "hook_event_name": "UserPromptSubmit", "prompt": "hi", "model": "opencode-go/deepseek-v4.1-flash"},
			{"session_id": "oc-" + tc.name, "cwd": s.repo, "hook_event_name": "PostModelSwitch", "source": "context", "to_model": "opencode-go/deepseek-v4.1-flash", "model": "opencode-go/deepseek-v4.1-flash"},
		} {
			localCLI := &cli{dir: t.TempDir()}
			if !tc.loggedOut {
				localCLI.cfg.Server = origServer
				localCLI.cfg.Token = origToken
			}
			localCLI.out, localCLI.err = &bytes.Buffer{}, &bytes.Buffer{}
			var out bytes.Buffer
			raw, _ := json.Marshal(payload)
			hookRun(localCLI, harness.ByName("opencode"), harness.KindEvent, bytes.NewReader(raw), &out, false)
			if !strings.Contains(out.String(), `"serverOk":true`) {
				t.Fatalf("%s %s OpenCode reply missing serverOk:true (6735.3), got %q", tc.name, payload["hook_event_name"], out.String())
			}
		}
		t.Setenv("WAYPOINT_SERVER", origServer)
		t.Setenv("WAYPOINT_TOKEN", origToken)
		t.Setenv(runnerUnreportedEnv, origUnrep)
	}
	supCtx := runHook("opencode", harness.KindEvent, map[string]any{
		"session_id": "oc-runner-1", "cwd": s.repo, "hook_event_name": "PostModelSwitch",
		"source": "context", "to_model": "opencode-go/deepseek-v4.1-flash", "model": "opencode-go/deepseek-v4.1-flash",
	})
	if strings.Contains(supCtx, "DEEPSEEK-RULE") {
		t.Fatalf("runner PostModelSwitch with WAYPOINT_RUNNER_INSTRUCTIONS_DELIVERED=1 should suppress duplicate instructions, got %q", supCtx)
	}
	if afterMuseShow := s.wp("instruction", "show", "2"); afterMuseShow != beforeMuseShow {
		t.Fatalf("HTTP X-Waypoint-Runner-Instructions-Delivered header failed to suppress server telemetry for #2:\nbefore:\n%s\nafter:\n%s", beforeMuseShow, afterMuseShow)
	}
	if afterDeepShow := s.wp("instruction", "show", "3"); afterDeepShow != beforeDeepShow {
		t.Fatalf("HTTP X-Waypoint-Runner-Instructions-Delivered header failed to suppress server telemetry for #3:\nbefore:\n%s\nafter:\n%s", beforeDeepShow, afterDeepShow)
	}

	// 8. OpenCode UserPromptSubmit carrying from_model after a model switch
	// delivers instructions for the newly active model without error.
	t.Setenv(runnerJobEnv, "")
	t.Setenv(runnerInstructionsDeliveredEnv, "")
	_ = runHook("opencode", harness.KindEvent, map[string]any{
		"session_id": "oc-sw-1", "cwd": s.repo, "hook_event_name": "SessionStart",
		"model": "anthropic/claude-opus-5-5",
	})
	swPrompt := runHook("opencode", harness.KindEvent, map[string]any{
		"session_id": "oc-sw-1", "cwd": s.repo, "hook_event_name": "UserPromptSubmit",
		"prompt": "continue on deepseek", "from_model": "anthropic/claude-opus-5-5",
		"model": "opencode-go/deepseek-v4.1-flash",
	})
	if !strings.Contains(swPrompt, "DEEPSEEK-RULE") {
		t.Fatalf("OpenCode UserPromptSubmit switch with from_model did not deliver DEEPSEEK-RULE: %q", swPrompt)
	}
}

func TestRunnerHeadlessInstructionDelivery(t *testing.T) {
	dir := t.TempDir()
	work := filepath.Join(dir, "job42-work")
	if err := os.MkdirAll(work, 0o750); err != nil {
		t.Fatal(err)
	}
	argsLog := filepath.Join(dir, "args.log")
	stdinLog := filepath.Join(dir, "stdin.log")
	envLog := filepath.Join(dir, "env.log")
	fakeBin := filepath.Join(dir, "fake-cli.sh")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" > \"$FAKE_ARGS\"\n" +
		"cat > \"$FAKE_STDIN\"\n" +
		"env > \"$FAKE_ENV\"\n" +
		"case \"$FAKE_KIND\" in\n" +
		"  cursor) printf '{\"type\":\"result\",\"result\":\"ok\"}\\n' ;;\n" +
		"  claude) printf '{\"type\":\"result\",\"result\":\"ok\"}\\n' ;;\n" +
		"  codex) printf '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":\"ok\"}}\\n' ;;\n" +
		"  opencode) printf 'ok\\n' ;;\n" +
		"esac\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	p := &runnerProc{c: &cli{}}
	// Pre-populate opencodeFlags so fake-cli.sh is not probed with --help.
	p.ocFormatKnown = true

	runOnce := func(cliName string, unreported, hooksActive bool) (args, stdin, env string) {
		t.Helper()
		oldActive := runnerHooksActive
		runnerHooksActive = func(name string) bool { return hooksActive }
		t.Cleanup(func() { runnerHooksActive = oldActive })
		t.Setenv("FAKE_ARGS", argsLog)
		t.Setenv("FAKE_STDIN", stdinLog)
		t.Setenv("FAKE_ENV", envLog)
		t.Setenv("FAKE_KIND", cliName)
		oldPass := runnerEnvPass
		runnerEnvPass = map[string]bool{"FAKE_ARGS": true, "FAKE_STDIN": true, "FAKE_ENV": true, "FAKE_KIND": true}
		t.Cleanup(func() { runnerEnvPass = oldPass })

		run := &jobRun{
			id:      42,
			timeout: time.Minute,
			out:     newLogSink(),
			claimed: &claimedJob{Instructions: "MODEL-RULE: be concise."},
		}
		_, cancel, clock := p.jobClock(context.Background(), run, 0)
		defer cancel()
		pushed := false
		model := "muse-ember-1.1"
		if cliName == "opencode" {
			model = "opencode-go/muse-ember-1.1"
		}
		att := p.runAgentCLI(context.Background(), run, agentJob{
			CLI:        cliName,
			Model:      model,
			Prompt:     "do the audit",
			ReadOnly:   true,
			Permission: "read",
			Unreported: unreported,
		}, cliName, fakeBin, dir, work, nil, "deadbeef", "deadbeef", clock, nil, &pushed, false)
		if att.outcome != nil {
			t.Fatalf("%s failed: %+v", cliName, att.outcome)
		}
		ab, _ := os.ReadFile(argsLog)
		sb, _ := os.ReadFile(stdinLog)
		eb, _ := os.ReadFile(envLog)
		return string(ab), string(sb), string(eb)
	}

	// 1. Cursor (no hooks): prepends instructions to prompt arg and sets delivered env var.
	args, _, env := runOnce("cursor", false, false)
	if !strings.Contains(args, "<agent-instructions>\nMODEL-RULE: be concise.\n</agent-instructions>") || !strings.Contains(args, "do the audit") {
		t.Errorf("cursor args missing instructions: %q", args)
	}
	if !strings.Contains(env, runnerInstructionsDeliveredEnv+"=1\n") {
		t.Errorf("cursor missing %s=1", runnerInstructionsDeliveredEnv)
	}

	// 2. Claude unreported (hooks disabled for reporting): passes --append-system-prompt=... + delivered env.
	args, stdin, env := runOnce("claude", true, true)
	if !strings.Contains(args, "--append-system-prompt=MODEL-RULE: be concise.\n") {
		t.Errorf("unreported claude args missing --append-system-prompt=: %q", args)
	}
	if strings.Contains(stdin, "MODEL-RULE") {
		t.Errorf("claude should use --append-system-prompt, not mutate stdin prompt: %q", stdin)
	}
	if !strings.Contains(env, runnerInstructionsDeliveredEnv+"=1\n") {
		t.Errorf("unreported claude missing %s=1", runnerInstructionsDeliveredEnv)
	}

	// 3. OpenCode with active schema-5 hooks (reported): defers to hooks, does not mutate prompt or set delivered env.
	_, stdin, env = runOnce("opencode", false, true)
	if strings.Contains(stdin, "MODEL-RULE") {
		t.Errorf("opencode with active hooks should let hooks deliver instructions, got stdin: %q", stdin)
	}
	if strings.Contains(env, runnerInstructionsDeliveredEnv+"=1") {
		t.Errorf("opencode with active hooks should not set %s", runnerInstructionsDeliveredEnv)
	}

	// 4. OpenCode without active hooks (missing or stale schema < 5): falls back to direct prompt injection.
	_, stdin, env = runOnce("opencode", false, false)
	if !strings.Contains(stdin, "<agent-instructions>\nMODEL-RULE: be concise.\n</agent-instructions>") {
		t.Errorf("opencode without active hooks missing direct instructions: %q", stdin)
	}
	if !strings.Contains(env, runnerInstructionsDeliveredEnv+"=1\n") {
		t.Errorf("opencode without active hooks missing %s=1", runnerInstructionsDeliveredEnv)
	}

	// 4b. Codex without active hooks: falls back to direct prompt injection.
	_, stdin, env = runOnce("codex", false, false)
	if !strings.Contains(stdin, "<agent-instructions>\nMODEL-RULE: be concise.\n</agent-instructions>") {
		t.Errorf("codex without active hooks missing direct instructions: %q", stdin)
	}
	if !strings.Contains(env, runnerInstructionsDeliveredEnv+"=1\n") {
		t.Errorf("codex without active hooks missing %s=1", runnerInstructionsDeliveredEnv)
	}

	// 4c. Cursor prompt near 100 KB limit omits direct instructions instead of failing cursorDriver (c12121).
	{
		oldActive := runnerHooksActive
		runnerHooksActive = func(string) bool { return false }
		t.Cleanup(func() { runnerHooksActive = oldActive })
		t.Setenv("FAKE_ARGS", argsLog)
		t.Setenv("FAKE_STDIN", stdinLog)
		t.Setenv("FAKE_ENV", envLog)
		t.Setenv("FAKE_KIND", "cursor")
		oldPass := runnerEnvPass
		runnerEnvPass = map[string]bool{"FAKE_ARGS": true, "FAKE_STDIN": true, "FAKE_ENV": true, "FAKE_KIND": true}
		t.Cleanup(func() { runnerEnvPass = oldPass })

		run := &jobRun{
			id:      43,
			timeout: time.Minute,
			out:     newLogSink(),
			claimed: &claimedJob{Instructions: strings.Repeat("R", 4000)},
		}
		_, cancel, clock := p.jobClock(context.Background(), run, 0)
		defer cancel()
		pushed := false
		nearLimitPrompt := strings.Repeat("p", cursorMaxPromptBytes-1000)
		att := p.runAgentCLI(context.Background(), run, agentJob{
			CLI:        "cursor",
			Model:      "muse-ember-1.1",
			Prompt:     nearLimitPrompt,
			ReadOnly:   true,
			Permission: "read",
		}, "cursor", fakeBin, dir, work, nil, "deadbeef", "deadbeef", clock, nil, &pushed, false)
		if att.outcome != nil {
			t.Fatalf("cursor near-limit prompt failed instead of omitting instructions: %+v", att.outcome)
		}
		if run.instructionsDelivered.Load() {
			t.Errorf("cursor near-limit prompt should not mark instructionsDelivered")
		}
		eb, _ := os.ReadFile(envLog)
		if strings.Contains(string(eb), runnerInstructionsDeliveredEnv+"=1") {
			t.Errorf("cursor near-limit prompt should not set %s=1", runnerInstructionsDeliveredEnv)
		}
	}

	// 4d. prePushFix injects direct instructions on codex and unreported claude while preserving
	// WAYPOINT_RUNNER_INSTRUCTIONS_DELIVERED=1, and strips it when hooks are active (6587.4, c12115).
	{
		t.Setenv("FAKE_ARGS", argsLog)
		t.Setenv("FAKE_STDIN", stdinLog)
		t.Setenv("FAKE_ENV", envLog)
		oldPass := runnerEnvPass
		runnerEnvPass = map[string]bool{"FAKE_ARGS": true, "FAKE_STDIN": true, "FAKE_ENV": true, "FAKE_KIND": true}
		t.Cleanup(func() { runnerEnvPass = oldPass })

		runPrePush := func(cliName string, unreported, hooksActive bool) (args, stdin, env string) {
			t.Helper()
			oldActive := runnerHooksActive
			runnerHooksActive = func(string) bool { return hooksActive }
			t.Cleanup(func() { runnerHooksActive = oldActive })
			t.Setenv("FAKE_KIND", cliName)
			run := &jobRun{
				id:      44,
				timeout: time.Minute,
				out:     newLogSink(),
				claimed: &claimedJob{Instructions: "FIX-RULE: stay focused."},
			}
			_, cancel, clock := p.jobClock(context.Background(), run, 0)
			defer cancel()
			baseEnv := append(os.Environ(), runnerInstructionsDeliveredEnv+"=1")
			model := "muse-ember-1.1"
			if cliName == "opencode" {
				model = "opencode-go/muse-ember-1.1"
			}
			fix := p.prePushFix(run, agentJob{
				CLI:        cliName,
				Model:      model,
				Permission: "edit_run",
				Unreported: unreported,
			}, fakeBin, work, baseEnv, clock)
			if _, err := fix(context.Background(), "FAIL: lint error"); err != nil {
				t.Fatalf("prePushFix(%s) failed: %v", cliName, err)
			}
			ab, _ := os.ReadFile(argsLog)
			sb, _ := os.ReadFile(stdinLog)
			eb, _ := os.ReadFile(envLog)
			return string(ab), string(sb), string(eb)
		}

		_, sb, eb := runPrePush("codex", false, false)
		if !strings.Contains(sb, "<agent-instructions>\nFIX-RULE: stay focused.\n</agent-instructions>") {
			t.Errorf("prePushFix(codex) missing direct instructions in stdin: %q", sb)
		}
		if !strings.Contains(eb, runnerInstructionsDeliveredEnv+"=1\n") {
			t.Errorf("prePushFix(codex) missing %s=1", runnerInstructionsDeliveredEnv)
		}

		ab, _, eb := runPrePush("claude", true, true)
		if !strings.Contains(ab, "--append-system-prompt=FIX-RULE: stay focused.\n") {
			t.Errorf("prePushFix(unreported claude) missing --append-system-prompt=: %q", ab)
		}
		if !strings.Contains(eb, runnerInstructionsDeliveredEnv+"=1\n") {
			t.Errorf("prePushFix(unreported claude) missing %s=1", runnerInstructionsDeliveredEnv)
		}

		_, sb, eb = runPrePush("opencode", false, true)
		if strings.Contains(sb, "FIX-RULE") {
			t.Errorf("prePushFix(opencode hooks active) should defer to hooks, got stdin: %q", sb)
		}
		if strings.Contains(eb, runnerInstructionsDeliveredEnv+"=1") {
			t.Errorf("prePushFix(opencode hooks active) leaked stale %s=1 from base env", runnerInstructionsDeliveredEnv)
		}
	}

	// 5. Verify opencodePluginHasModelSync distinguishes schema 4 vs schema 5,
	// defaultRunnerHooksActive treats Codex (RequiresHookTrust) as false even when hooks.json exists,
	// and NormalizeTool strips malformed non-string model objects so evalHookGate never bypasses.
	p4 := filepath.Join(dir, "s4.js")
	p5 := filepath.Join(dir, "s5.js")
	_ = os.WriteFile(p4, []byte("// waypoint-opencode-hooks schema=4 no_prompts=false\n"), 0o600)
	_ = os.WriteFile(p5, []byte("// waypoint-opencode-hooks schema=5 no_prompts=false\n"), 0o600)
	if opencodePluginHasModelSync(p4) {
		t.Error("schema=4 plugin must not count as model-sync capable")
	}
	if !opencodePluginHasModelSync(p5) {
		t.Error("schema=5 plugin must count as model-sync capable")
	}
	codexHooks := filepath.Join(dir, "codex-hooks.json")
	if _, err := harness.ByName("codex").Install(codexHooks, harness.InstallOpts{Exe: "wp"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WP_CODEX_HOOKS", codexHooks)
	if defaultRunnerHooksActive("codex") {
		t.Error("defaultRunnerHooksActive(\"codex\") must return false because Codex RequiresHookTrust")
	}
	if name, norm := harness.NormalizeTool("opencode", "subagent", json.RawMessage(`{"agent":"worker","model":{"providerID":"opencode-go"}}`)); name != harness.ToolAgent {
		t.Errorf("NormalizeTool(opencode, subagent) = %q", name)
	} else {
		var parsed struct {
			Type  string `json:"subagent_type"`
			Model string `json:"model"`
		}
		if err := json.Unmarshal(norm, &parsed); err != nil || parsed.Type != "worker" || parsed.Model != "" {
			t.Errorf("normalized subagent tool_input failed string model unmarshal (would bypass gate): %s (%v)", norm, err)
		}
	}

	// 6. c12280: Resumed warm Claude invocations relying on direct injection still
	// get --append-system-prompt (since Claude does not carry it across --resume),
	// whereas resumed non-Claude CLIs keep instructions in their conversation history.
	{
		oldActive := runnerHooksActive
		runnerHooksActive = func(string) bool { return false }
		t.Cleanup(func() { runnerHooksActive = oldActive })
		run := &jobRun{claimed: &claimedJob{Instructions: "WARM-CLAUDE-RULE"}}
		if got := directRunnerInstructions(run, agentJob{CLI: "claude", ResumeSession: "ses-warm", Unreported: true}); got != "WARM-CLAUDE-RULE" {
			t.Errorf("resumed unreported claude directRunnerInstructions = %q, want WARM-CLAUDE-RULE", got)
		}
		if got := directRunnerInstructions(run, agentJob{CLI: "codex", ResumeSession: "ses-warm"}); got != "" {
			t.Errorf("resumed codex directRunnerInstructions = %q, want empty", got)
		}
	}
}

func TestInstructionReviewFixesParity(t *testing.T) {
	// c12279: sessionStartReply with WAYPOINT_RUNNER_INSTRUCTIONS_DELIVERED=1 skips
	// startup instructions (avoiding duplication) but delivers compact/clear instructions.
	t.Run("runner_compact_clear_redelivery", func(t *testing.T) {
		t.Setenv(runnerInstructionsDeliveredEnv, "1")
		c := &cli{dir: t.TempDir()}
		res := &hookReply{Instructions: "RESTORE-AFTER-COMPACT"}
		if rep := c.sessionStartReply(hookEventInput{SessionID: "s1", HookEventName: "SessionStart", Source: "startup"}, res, "", true); rep.Context != "" {
			t.Errorf("startup with delivered env got %q, want empty", rep.Context)
		}
		if rep := c.sessionStartReply(hookEventInput{SessionID: "s1", HookEventName: "SessionStart", Source: "compact"}, res, "", true); !strings.Contains(rep.Context, "RESTORE-AFTER-COMPACT") {
			t.Errorf("compact with delivered env got %q, want RESTORE-AFTER-COMPACT", rep.Context)
		}
		if rep := c.sessionStartReply(hookEventInput{SessionID: "s1", HookEventName: "SessionStart", Source: "clear"}, res, "", true); !strings.Contains(rep.Context, "RESTORE-AFTER-COMPACT") {
			t.Errorf("clear with delivered env got %q, want RESTORE-AFTER-COMPACT", rep.Context)
		}
	})

	// c12281: trackSubagent preserves Since on late SubagentStart(source="context").
	t.Run("subagent_context_preserves_since", func(t *testing.T) {
		c := &cli{dir: t.TempDir()}
		c.trackSubagent(hookEventInput{SessionID: "root-1", AgentID: "child-1", AgentType: "worker", HookEventName: "SubagentStart"})
		origSince := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
		_ = c.updateState(func(s *State) {
			a := s.Agents["root-1"]["child-1"]
			a.Since = origSince
			s.Agents["root-1"]["child-1"] = a
		})
		c.trackSubagent(hookEventInput{SessionID: "root-1", AgentID: "child-1", AgentType: "worker", Source: "context", HookEventName: "SubagentStart"})
		got := c.loadState().Agents["root-1"]["child-1"]
		if !got.Since.Equal(origSince) {
			t.Errorf("SubagentStart(source=context) reset Since from %v to %v", origSince, got.Since)
		}
	})

	// c12278: non-Claude Stop sets ev.ActiveModel from harnessLatestModel when wire
	// model is absent, so upgraded transcripts report the live stronger model in
	// ActiveModel while keeping weakest model in ev.Model.
	t.Run("non_claude_stop_active_model", func(t *testing.T) {
		var gotActive, gotModel string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/sessions/hook" {
				var body struct {
					Events []sessionEvent `json:"events"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				for _, ev := range body.Events {
					if ev.Event == "Stop" {
						gotActive = ev.ActiveModel
						gotModel = ev.Model
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"session":1}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		tr := filepath.Join(t.TempDir(), "rollout.jsonl")
		lines := strings.Join([]string{
			`{"type":"turn_context","payload":{"model":"gpt-5.4-mini"}}`,
			`{"type":"turn_context","payload":{"model":"gpt-5.4"}}`,
		}, "\n") + "\n"
		if err := os.WriteFile(tr, []byte(lines), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(runnerUnreportedEnv, "")
		c := &cli{dir: t.TempDir(), cfg: Config{Server: srv.URL, Token: "tok"}}
		evalHookEvent(c, hookEventInput{
			Harness:        "codex",
			SessionID:      "codex-stop-upgrade",
			HookEventName:  "Stop",
			TranscriptPath: tr,
			Cwd:            t.TempDir(),
		}, true)
		if gotModel != "gpt-5.4-mini" {
			t.Errorf("Stop ev.Model = %q, want weakest gpt-5.4-mini", gotModel)
		}
		if gotActive != "gpt-5.4" {
			t.Errorf("Stop ev.ActiveModel = %q, want latest gpt-5.4", gotActive)
		}
	})
}
