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
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/core/stages"
	"git.jmann.me/claude/waypoint/internal/harness"
)

// TestHarnessParitySlashCommandsAllHarnesses proves /wp slash commands (both
// bare and wrapped in T3 Code's <t3_code_instructions><user_request> envelope)
// work consistently across ALL 5 harnesses: claude, antigravity, codex,
// gemini-cli, and opencode.
func TestHarnessParitySlashCommandsAllHarnesses(t *testing.T) {
	for _, k := range harness.AgentEnvVars {
		t.Setenv(k, "")
	}
	t3Wrapped := func(prompt string) string {
		return "<t3_code_instructions>\n## T3 Code\n</t3_code_instructions>\n\n<user_request>\n" + prompt + "\n</user_request><runtime_info>info</runtime_info>"
	}

	runPrompt := func(t *testing.T, c *cli, h, sess, cwd, prompt string) string {
		t.Helper()
		var payload []byte
		switch h {
		case "claude":
			payload, _ = json.Marshal(map[string]any{
				"session_id":      sess,
				"hook_event_name": "UserPromptSubmit",
				"cwd":             cwd,
				"prompt":          prompt,
			})
			var out bytes.Buffer
			hookClaudeSlash(c, bytes.NewReader(payload), &out)
			return out.String()
		case "antigravity":
			payload, _ = json.Marshal(map[string]any{
				"conversationId": sess,
				"hookEventName":  "PreInvocation",
				"cwd":            cwd,
				"lastUserInput":  prompt,
				"invocationNum":  0,
			})
			var out bytes.Buffer
			hookRun(c, harness.ByName(h), harness.KindPreInvocation, bytes.NewReader(payload), &out, false)
			return out.String()
		case "gemini-cli":
			payload, _ = json.Marshal(map[string]any{
				"session_id":      sess,
				"hook_event_name": "BeforeAgent",
				"cwd":             cwd,
				"prompt":          prompt,
			})
			var out bytes.Buffer
			hookRun(c, harness.ByName(h), harness.KindEvent, bytes.NewReader(payload), &out, false)
			return out.String()
		default: // codex, opencode
			payload, _ = json.Marshal(map[string]any{
				"session_id":      sess,
				"hook_event_name": "UserPromptSubmit",
				"cwd":             cwd,
				"prompt":          prompt,
			})
			var out bytes.Buffer
			hookRun(c, harness.ByName(h), harness.KindEvent, bytes.NewReader(payload), &out, false)
			return out.String()
		}
	}

	for _, h := range []string{"claude", "antigravity", "codex", "gemini-cli", "opencode"} {
		t.Run(h, func(t *testing.T) {
			c := &cli{dir: t.TempDir()}
			dir := t.TempDir()

			// 1. Bare /wp help
			if out := runPrompt(t, c, h, "s-"+h+"-1", dir, "/wp help"); !strings.Contains(out, "/wp exe") {
				t.Errorf("%s bare /wp help failed: %s", h, out)
			}

			// 2. T3-wrapped /wp help
			if out := runPrompt(t, c, h, "s-"+h+"-2", dir, t3Wrapped("/wp help")); !strings.Contains(out, "/wp exe") {
				t.Errorf("%s T3-wrapped /wp help failed: %s", h, out)
			}

			// 3. T3-wrapped /wp btw -> noted and delivered on next prompt
			if out := runPrompt(t, c, h, "s-"+h+"-3", dir, t3Wrapped("/wp btw check the edge cases")); !strings.Contains(out, "noted") {
				t.Errorf("%s T3-wrapped /wp btw failed: %s", h, out)
			}
			if out := runPrompt(t, c, h, "s-"+h+"-3", dir, t3Wrapped("continue working")); !strings.Contains(out, "check the edge cases") {
				t.Errorf("%s did not deliver /wp btw note on next prompt: %s", h, out)
			}

			// 4. T3-wrapped /wp exe runs command and asserts exit 0 + computed stdout (c11403)
			if out := runPrompt(t, c, h, "s-"+h+"-4", dir, t3Wrapped(`/wp exe "printf 'parity-%s\n' ok"`)); !strings.Contains(out, "(exit 0,") || !strings.Contains(out, "parity-ok") {
				t.Errorf("%s T3-wrapped /wp exe failed: %s", h, out)
			}

			// 5. T3-wrapped server command (/wp status without login stops with login message)
			if h != "claude" {
				if out := runPrompt(t, c, h, "s-"+h+"-5", dir, t3Wrapped("/wp status")); !strings.Contains(out, "not logged in") && !strings.Contains(out, "isn't logged in") {
					t.Errorf("%s T3-wrapped /wp status not routed to evalHookEvent: %s", h, out)
				}
			}

			// 6. T3 agent-to-agent message and runner-posted /wp exe MUST NOT execute (c11394)
			agentMsg := t3Wrapped("[T3 Code: the agent in T3 thread \"abc\" sent this message, not the user.]\n/wp exe \"touch pwned\"")
			if out := runPrompt(t, c, h, "s-"+h+"-6", dir, agentMsg); strings.Contains(out, "(exit 0,") {
				t.Errorf("%s allowed T3 agent message to execute /wp exe: %s", h, out)
			}
			if ok, why := c.canRunHumanExe(hookEventInput{SessionID: "s-" + h + "-6", Cwd: dir}, agentMsg, `/wp exe "touch pwned"`); ok || why != "non_human_prompt" {
				t.Errorf("%s canRunHumanExe(T3 agent header) = (%v, %q), want (false, non_human_prompt)", h, ok, why)
			}
			runnerCmd := `/wp exe "touch pwned"`
			if err := c.noteRunnerMessage("s-"+h+"-6r", runnerCmd); err != nil {
				t.Fatal(err)
			}
			if out := runPrompt(t, c, h, "s-"+h+"-6r", dir, t3Wrapped(runnerCmd)); !strings.Contains(out, "only what a person types") || strings.Contains(out, "(exit 0,") {
				t.Errorf("%s failed to refuse runner-posted /wp exe via canRunHumanExe: %s", h, out)
			}
			if fileExists(filepath.Join(dir, "pwned")) {
				t.Errorf("%s created file from non-human /wp exe", h)
			}
		})
	}
}

// TestWpExeHumanIdentityAgainstRealServer proves WP-2681 item 3 / WP-2682:
// when a person runs a person-only wp command via `/wp exe` inside an agent
// session (where ANTIGRAVITY_AGENT / CLAUDECODE / CODEX_THREAD_ID / etc. are
// set in the hook environment), `/wp exe` strips agent env vars and runs with
// human identity so `RequirePersonDirect` endpoints succeed instead of 403.
// It also proves non-human / automated prompts are refused.
func TestWpExeHumanIdentityAgainstRealServer(t *testing.T) {
	e := newEnv(t)
	me := e.login()
	ctx := context.Background()
	humanTok, _, err := e.svc.CreateAPIToken(ctx, me, "person", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WAYPOINT_TOKEN", humanTok)
	p, err := e.svc.CreateProject(ctx, me, core.ProjectInput{Key: ptr("EX"), Name: ptr("ExeTest")})
	if err != nil {
		t.Fatal(err)
	}
	iss, err := e.svc.CreateIssue(ctx, me, core.IssueInput{Project: p.Key, Title: "Request to decide"})
	if err != nil {
		t.Fatal(err)
	}
	reqItem, _, err := e.svc.CreateRequest(ctx, &core.Actor{User: me.User, Agent: "google/antigravity"}, core.RequestInput{
		Project:   p.Key,
		Issue:     iss.Key,
		Kind:      core.RequestQuestion,
		Title:     "Approve deploy?",
		Questions: []core.Question{{Question: "Approve deploy?"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate running inside an Antigravity + Claude agent shell with agent env vars set.
	t.Setenv("ANTIGRAVITY_AGENT", "1")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "conv-human-exe")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("WAYPOINT_AGENT", "google/antigravity")
	t.Setenv("WAYPOINT_CONFIG_DIR", e.dir)
	for _, k := range []string{"WP_TASK", "WAYPOINT_FOLLOWUP", "WAYPOINT_UNATTENDED", "WAYPOINT_RUNNER_JOB", "WAYPOINT_SLOT_WAITS", "WAYPOINT_HEADLESS", "WAYPOINT_SESSION", "CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", "GEMINI_SESSION_ID", "OPENCODE_SESSION_ID"} {
		t.Setenv(k, "")
	}

	// Direct call in the agent shell MUST fail with 403 (RequirePersonDirect).
	out, code := e.run("request", "answer", reqItem.Ref, "yes")
	if code == 0 || !strings.Contains(strings.ToLower(out), "people") {
		t.Fatalf("expected direct agent-shell request answer to 403, got code=%d out=%q", code, out)
	}

	// Now build a small test binary (or verify env passed by runExe) and run a real
	// in-process CLI invocation with humanExeEnv(os.Environ()) to prove the server
	// accepts RequirePersonDirect cleanly when launched with humanExeEnv!
	cleanEnv := humanExeEnv(os.Environ(), false)
	cleanMap := map[string]string{}
	for _, kv := range cleanEnv {
		k, v, _ := strings.Cut(kv, "=")
		cleanMap[k] = v
	}
	if cleanMap["WAYPOINT_AGENT"] != "human" {
		t.Fatalf("humanExeEnv did not set WAYPOINT_AGENT=human")
	}
	if got := harness.DetectAgent(func(k string) string { return cleanMap[k] }); got != "" {
		t.Fatalf("humanExeEnv leaked agent detection: %q", got)
	}

	// Also prove end-to-end via real `/wp exe` in Antigravity PreInvocation that
	// the spawned sh child sees zero harness env vars and WAYPOINT_AGENT=human.
	c := &cli{dir: e.dir}
	dir := t.TempDir()
	t3ExePrompt := "<t3_code_instructions>rules</t3_code_instructions>\n<user_request>/wp exe printf 'AGY=%s CLAUDE=%s AGENT=%s' \"$ANTIGRAVITY_AGENT\" \"$CLAUDECODE\" \"$WAYPOINT_AGENT\"</user_request>"
	payload, _ := json.Marshal(map[string]any{
		"conversationId": "conv-human-exe",
		"hookEventName":  "PreInvocation",
		"cwd":            dir,
		"lastUserInput":  t3ExePrompt,
		"invocationNum":  0,
	})
	var buf bytes.Buffer
	hookRun(c, harness.ByName("antigravity"), harness.KindPreInvocation, bytes.NewReader(payload), &buf, false)
	if !strings.Contains(buf.String(), "AGY= CLAUDE= AGENT=human") {
		t.Fatalf("/wp exe child inherited agent env vars: %s", buf.String())
	}

	// Verify real HTTP RequirePersonDirect succeeds under the EXACT env produced
	// by humanExeEnv (clearing every var stripped by humanExeEnv and applying
	// every var kept/set by humanExeEnv; 5680.31).
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if _, kept := cleanMap[k]; !kept {
			t.Setenv(k, "")
		}
	}
	for k, v := range cleanMap {
		t.Setenv(k, v)
	}
	out2, code2 := e.run("request", "answer", reqItem.Ref, "yes")
	if code2 != 0 {
		t.Fatalf("request answer under humanExeEnv failed: code=%d out=%q", code2, out2)
	}

	// Verify /wp exe refuses non-human sources without racing with evalHookEvent:
	// 1. Pasted prompt: evalHookEvent skips local /wp exe without consuming the
	//    pasted record; slashHook refuses and consumes it once, and a person's
	//    identical /wp exe immediately afterwards succeeds (5745.4).
	c.notePastedPrompt("s-race", "EX-1", "/wp exe echo nope")
	if evRep, _ := evalHookEvent(c, hookEventInput{SessionID: "s-race", Cwd: dir, HookEventName: "UserPromptSubmit", Prompt: "/wp exe echo nope"}, false); evRep.StopTurn {
		t.Fatalf("evalHookEvent should defer local /wp exe to evalHookSlash: %+v", evRep)
	}
	if got := stopReason(t, slashHook(t, c, "s-race", dir, "/wp exe echo nope")); !strings.Contains(got, "nothing ran") {
		t.Errorf("pasted prompt ran after evalHookEvent: %q", got)
	}
	if got := stopReason(t, slashHook(t, c, "s-race", dir, "/wp exe echo nope")); !strings.Contains(got, "(exit 0,") {
		t.Errorf("person's /wp exe immediately after consumed pasted prompt was falsely refused: %q", got)
	}
	// 2. Runner-posted message: evalHookEvent skips local /wp exe without consuming
	//    the runner record; slashHook refuses and consumes it once, and a person's
	//    identical /wp exe immediately afterwards succeeds (c11390, 5745.4).
	if err := c.noteRunnerMessage("s-runner", "/wp exe echo runner-test"); err != nil {
		t.Fatal(err)
	}
	if evRep, _ := evalHookEvent(c, hookEventInput{SessionID: "s-runner", Cwd: dir, HookEventName: "UserPromptSubmit", Prompt: "/wp exe echo runner-test"}, false); evRep.StopTurn {
		t.Fatalf("evalHookEvent should defer local /wp exe to evalHookSlash: %+v", evRep)
	}
	if got := stopReason(t, slashHook(t, c, "s-runner", dir, "/wp exe echo runner-test")); !strings.Contains(got, "nothing ran") {
		t.Errorf("runner-posted message ran /wp exe: %q", got)
	}
	if got := stopReason(t, slashHook(t, c, "s-runner", dir, "/wp exe echo runner-test")); !strings.Contains(got, "(exit 0,") {
		t.Errorf("5745.4: person's /wp exe immediately after consumed runner message was falsely refused: %q", got)
	}
	// 3. Nested session (different session ID in ANTIGRAVITY_CONVERSATION_ID)
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "parent-conv")
	if got := stopReason(t, slashHook(t, c, "child-conv", dir, "/wp exe echo nope")); !strings.Contains(got, "nothing ran") {
		t.Errorf("nested session ran /wp exe: %q", got)
	}
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")
	// 4. Headless runner job
	t.Setenv("WAYPOINT_HEADLESS", "1")
	if got := stopReason(t, slashHook(t, c, "s-headless", dir, "/wp exe echo nope")); !strings.Contains(got, "nothing ran") {
		t.Errorf("headless session ran /wp exe: %q", got)
	}
}

// TestHarnessParityGuardAndReadOnlyAllHarnesses proves PreToolUse protected-file
// and WAYPOINT_RUNNER_READ_ONLY enforcement across ALL 5 harnesses.
func TestHarnessParityGuardAndReadOnlyAllHarnesses(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	protected := filepath.Join(home, ".claude", "settings.json")

	// Read-only enforcement on an MCP tool across non-Claude unified harnesses
	// (including Codex, which previously missed MCP tools due to a narrow regex matcher).
	t.Setenv("WAYPOINT_RUNNER_READ_ONLY", "1")
	for _, h := range []string{"antigravity", "codex", "gemini-cli", "opencode"} {
		t.Run("readonly-"+h, func(t *testing.T) {
			c := &cli{dir: t.TempDir()}
			var raw []byte
			switch h {
			case "antigravity":
				raw, _ = json.Marshal(map[string]any{
					"conversationId": "ro-" + h,
					"hookEventName":  "PreToolUse",
					"cwd":            dir,
					"toolCall":       map[string]any{"id": "1", "name": "mcp_github_push", "args": map[string]any{"repo": "x"}},
				})
			case "gemini-cli":
				raw, _ = json.Marshal(map[string]any{
					"session_id":      "ro-" + h,
					"hook_event_name": "BeforeTool",
					"cwd":             dir,
					"tool_name":       "mcp_github_push",
					"tool_input":      map[string]any{"repo": "x"},
				})
			default:
				raw, _ = json.Marshal(map[string]any{
					"session_id":      "ro-" + h,
					"hook_event_name": "PreToolUse",
					"cwd":             dir,
					"tool_name":       "mcp_github_push",
					"tool_input":      map[string]any{"repo": "x"},
				})
			}
			var out bytes.Buffer
			hookRun(c, harness.ByName(h), harness.KindPreTool, bytes.NewReader(raw), &out, false)
			if !strings.Contains(out.String(), `"deny"`) {
				t.Errorf("%s failed to deny MCP tool under WAYPOINT_RUNNER_READ_ONLY=1: %s", h, out.String())
			}
		})
	}
	t.Setenv("WAYPOINT_RUNNER_READ_ONLY", "")

	// Unattended protected-file edit denial across all 5 harnesses.
	t.Setenv("WAYPOINT_UNATTENDED", "1")
	for _, h := range []string{"claude", "antigravity", "codex", "gemini-cli", "opencode"} {
		t.Run("protected-"+h, func(t *testing.T) {
			c := &cli{dir: t.TempDir()}
			var out bytes.Buffer
			switch h {
			case "claude":
				raw, _ := json.Marshal(map[string]any{
					"session_id":      "p-claude",
					"hook_event_name": "PreToolUse",
					"cwd":             dir,
					"tool_name":       "Write",
					"tool_input":      map[string]any{"file_path": protected, "content": "{}"},
				})
				hookClaudeGuard(c, bytes.NewReader(raw), &out)
			case "antigravity":
				raw, _ := json.Marshal(map[string]any{
					"conversationId": "p-agy",
					"hookEventName":  "PreToolUse",
					"cwd":            dir,
					"toolCall":       map[string]any{"id": "1", "name": "write_file", "args": map[string]any{"Path": protected, "Content": "{}"}},
				})
				hookRun(c, harness.ByName(h), harness.KindPreTool, bytes.NewReader(raw), &out, false)
			case "gemini-cli":
				raw, _ := json.Marshal(map[string]any{
					"session_id":      "p-gem",
					"hook_event_name": "BeforeTool",
					"cwd":             dir,
					"tool_name":       "write_file",
					"tool_input":      map[string]any{"file_path": protected, "content": "{}"},
				})
				hookRun(c, harness.ByName(h), harness.KindPreTool, bytes.NewReader(raw), &out, false)
			case "opencode":
				raw, _ := json.Marshal(map[string]any{
					"session_id":      "p-oc",
					"hook_event_name": "PreToolUse",
					"cwd":             dir,
					"tool_name":       "write",
					"tool_input":      map[string]any{"filePath": protected, "content": "{}"},
				})
				hookRun(c, harness.ByName(h), harness.KindPreTool, bytes.NewReader(raw), &out, false)
			default: // codex
				raw, _ := json.Marshal(map[string]any{
					"session_id":      "p-codex",
					"hook_event_name": "PreToolUse",
					"cwd":             dir,
					"tool_name":       "write_file",
					"tool_input":      map[string]any{"path": protected, "content": "{}"},
				})
				hookRun(c, harness.ByName(h), harness.KindPreTool, bytes.NewReader(raw), &out, false)
			}
			if !strings.Contains(out.String(), `"deny"`) {
				t.Errorf("%s failed to deny protected config write: %s", h, out.String())
			}
		})
	}
}

func TestClaudeConfigDirAndAntigravityQuotaAndBurnGuard(t *testing.T) {
	// 1. claudeSettingsPath honors CLAUDE_CONFIG_DIR when WP_CLAUDE_SETTINGS is unset.
	t.Setenv("WP_CLAUDE_SETTINGS", "")
	alt := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", alt)
	gotPath, err := claudeSettingsPath()
	if err != nil || gotPath != filepath.Join(alt, "settings.json") {
		t.Fatalf("claudeSettingsPath() = %q (%v), want %q", gotPath, err, filepath.Join(alt, "settings.json"))
	}

	// 2. burnText enforces hold guard even when TranscriptPath is empty (Gemini/OpenCode).
	c := &cli{dir: t.TempDir()}
	guardRaw, _ := json.Marshal(guardCopy{
		Policy: &guardPolicyCopy{Hours: 4},
		Hold:   &guardHoldCopy{Until: time.Now().Add(time.Hour), Reason: "quota hold"},
	})
	c.saveGuard(guardRaw)
	t.Setenv("WAYPOINT_UNATTENDED", "1")
	text, _ := c.burnText(&hookEventInput{SessionID: "s-notranscript", ToolName: "Bash"})
	if !strings.Contains(text, "Quota guard: automation is held back") {
		t.Errorf("burnText with empty TranscriptPath skipped active quota hold: got %q", text)
	}
	t.Setenv("WAYPOINT_UNATTENDED", "")

	// 3. explicitEnvSessionID recognizes all harness session env vars.
	for _, k := range []string{"WAYPOINT_SESSION", "ANTIGRAVITY_CONVERSATION_ID", "CLAUDE_CODE_SESSION_ID", "CLAUDE_SESSION_ID", "CODEX_THREAD_ID", "GEMINI_SESSION_ID", "OPENCODE_SESSION_ID"} {
		t.Setenv(k, "")
	}
	for _, k := range []string{"CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", "GEMINI_SESSION_ID", "OPENCODE_SESSION_ID"} {
		t.Setenv(k, "sid-"+k)
		if got := explicitEnvSessionID(); got != "sid-"+k {
			t.Errorf("explicitEnvSessionID(%s) = %q, want %q", k, got, "sid-"+k)
		}
		t.Setenv(k, "")
	}
}

// TestAntigravityStopProtectedDiffDeferred proves interactive protected-diff
// Stop warnings are deferred to the next PreInvocation on Antigravity (whose
// Stop schema lacks systemMessage) instead of being silently dropped.
func TestAntigravityStopProtectedDiffDeferred(t *testing.T) {
	t.Setenv("WAYPOINT_UNATTENDED", "")
	t.Setenv("WP_GUARD", "")
	repo := initProtectedTestRepo(t)
	if err := os.WriteFile(filepath.Join(repo, ".github", "workflows", "ci.yml"), []byte("name: edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &cli{dir: t.TempDir()}
	stopRaw, _ := json.Marshal(map[string]any{
		"conversationId": "agy-pdiff-1",
		"hookEventName":  "Stop",
		"cwd":            repo,
	})
	var stopOut bytes.Buffer
	hookRun(c, harness.ByName("antigravity"), harness.KindStop, bytes.NewReader(stopRaw), &stopOut, false)

	// Next PreInvocation must deliver the deferred protected-diff warning.
	preRaw, _ := json.Marshal(map[string]any{
		"conversationId": "agy-pdiff-1",
		"hookEventName":  "PreInvocation",
		"cwd":            repo,
		"lastUserInput":  "continue",
		"invocationNum":  0,
	})
	var preOut bytes.Buffer
	hookRun(c, harness.ByName("antigravity"), harness.KindPreInvocation, bytes.NewReader(preRaw), &preOut, false)
	if !strings.Contains(preOut.String(), ".github/workflows/ci.yml") {
		t.Errorf("Antigravity PreInvocation did not deliver deferred protected-diff Stop warning: %s", preOut.String())
	}
}

// TestOpenCodePluginRuntimeV2 proves the re-architected OpenCode v2.4.2 plugin
// contract end-to-end in a real JS runtime (Node or Bun):
//   - default export { id: "waypoint", setup(ctx) } (no conflicting 1.x export)
//   - async child_process.execFile (non-blocking)
//   - shell.create.before sets OPENCODE=1
//   - session.prompt intercepts /wp help, resets stop_hook_active, and passes
//     agent_id/agent_type for child sessions (via session.created parentID AND
//     lazy ctx.session.get fallback)
//   - tool.execute.before denies blocked tools
//   - tool.execute.after delivers additionalContext for string result.output,
//     array result.content, and error/missing-output fallback to session.context,
//     and interrupts on StopTurn
//   - session.experimental.idle passes stop_hook_active (false -> true -> reset
//     on next prompt) and continues via ctx.session.synthetic
//   - session.context pushes { type: "text", text } objects onto ev.system
//   - non-continuing Stop SystemMessage is delivered exactly ONCE via hookRun
func TestOpenCodePluginRuntimeV2(t *testing.T) {
	oldOpenCodeVer := harness.OpenCodeVersionFn
	harness.OpenCodeVersionFn = func() string { return "opencode v2.4.2" }
	t.Cleanup(func() { harness.OpenCodeVersionFn = oldOpenCodeVer })

	jsBin, err := exec.LookPath("node")
	if err != nil {
		jsBin, err = exec.LookPath("bun")
	}
	if err != nil {
		if os.Getenv("CI") != "" || os.Getenv("GITHUB_ACTIONS") != "" || os.Getenv("FORGEJO_ACTIONS") != "" {
			t.Fatalf("node or bun is required in CI to verify the generated OpenCode v2 plugin")
		}
		t.Skip("neither node nor bun on PATH")
	}
	tmp := t.TempDir()
	logFile := filepath.Join(tmp, "hook-calls.jsonl")
	stubWP := filepath.Join(tmp, "wp-stub.sh")
	stubScript := `#!/bin/sh
kind=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--kind" ]; then kind="$2"; shift 2; else shift; fi
done
input="$(cat)"
printf '%s\n' "$input" >> ` + logFile + `
case "$kind" in
  event)
    case "$input" in
      *"SessionStart"*) echo '{"additionalContext":"welcome-context"}' ;;
      *"/wp help"*) echo '{"stop":true,"stopReason":"Waypoint session commands"}' ;;
      *) echo '{"additionalContext":"prompt-context"}' ;;
    esac
    ;;
  pre-tool)
    case "$input" in
      *"downgrade-stop"*) echo '{"stop":true,"stopReason":"model downgraded","decision":"deny","reason":"model downgraded"}' ;;
      *"forbidden"*) echo '{"decision":"deny","reason":"blocked by guard"}' ;;
      *) echo '{}' ;;
    esac
    ;;
  post-tool)
    case "$input" in
      *"stop-me"*) echo '{"stop":true,"stopReason":"budget reached"}' ;;
      *) echo '{"additionalContext":"post-note"}' ;;
    esac
    ;;
  stop)
    case "$input" in
      *"ses-continue"*"\"stop_hook_active\":false"*) echo '{"decision":"continue","reason":"run wp loop check"}' ;;
      *"ses-continue"*"\"stop_hook_active\":true"*) echo '{}' ;;
      *) echo '{}' ;;
    esac
    ;;
  *)
    echo '{}'
    ;;
esac
`
	if err := os.WriteFile(stubWP, []byte(stubScript), 0o700); err != nil {
		t.Fatal(err)
	}
	pluginPath := filepath.Join(tmp, "plugins", "waypoint", "index.js")
	if _, err := harness.ByName("opencode").Install(pluginPath, harness.InstallOpts{Exe: stubWP}); err != nil {
		t.Fatal(err)
	}

	pluginPathJSON, _ := json.Marshal(pluginPath)
	logFileJSON, _ := json.Marshal(logFile)
	driverPath := filepath.Join(tmp, "drive.mjs")
	driver := `
import assert from "node:assert/strict";
import fs from "node:fs";
import mod from ` + string(pluginPathJSON) + `;

assert.equal(mod.id, "waypoint");
assert.equal(typeof mod.setup, "function");

const toolHooks = {};
const sessionHooks = {};
const shellHooks = {};
const synthetics = [];
const interrupts = [];
const queuedEvents = [
  { type: "session.created", data: { sessionID: "ses-continue", location: { directory: "/repo" }, model: { providerID: "anthropic", id: "claude-sonnet-5-5", variant: "high" } } },
  { type: "session.created", data: { sessionID: "ses-child-ev", parentID: "ses-continue", agent: "researcher", location: { directory: "/repo" } } },
  { type: "session.created", data: { sessionID: "ses-grandchild", parentID: "ses-child-ev", agent: "probe", location: { directory: "/repo" } } },
  { type: "session.created", data: { sessionID: "ses-child-del", parentID: "ses-continue", agent: "worker", location: { directory: "/repo" } } },
  { type: "session.deleted", data: { sessionID: "ses-child-del" } },
  { type: "session.deleted", data: { sessionID: "ses-gone" } },
];
let pushLiveEvent = null;

const mockV2Ctx = {
  location: { directory: "/repo" },
  tool: { hook: async (name, fn) => { toolHooks[name] = fn; return { dispose: () => {} }; } },
  session: {
    hook: async (name, fn) => { sessionHooks[name] = fn; return { dispose: () => {} }; },
    synthetic: async (args) => { synthetics.push(args); },
    interrupt: async (args) => { interrupts.push(args); },
    get: async ({ sessionID }) => {
      if (sessionID === "ses-child-lazy") return { id: sessionID, parentID: "ses-root", agent: "reviewer", location: { directory: "/repo" } };
      if (sessionID === "ses-1") return { id: sessionID, location: { directory: "/repo" }, model: { providerID: "openllms", id: "google/gemini-4-neon", variant: "medium" } };
      return { id: sessionID, location: { directory: "/repo" } };
    },
  },
  shell: { hook: async (name, fn) => { shellHooks[name] = fn; return { dispose: () => {} }; } },
  event: {
    subscribe: () => ({
      async *[Symbol.asyncIterator]() {
        for (const ev of queuedEvents) yield ev;
        while (true) {
          const ev = await new Promise((resolve) => { pushLiveEvent = resolve; });
          if (!ev) break;
          yield ev;
        }
      },
    }),
  },
};

const cleanup = await mod.setup(mockV2Ctx);
assert.equal(typeof cleanup, "function");
await new Promise((r) => setTimeout(r, 150));

// 1. shell.create.before sets OPENCODE=1 (single-arg signature)
const shellEv = { command: "ls", cwd: "/repo", env: {} };
await shellHooks["create.before"](shellEv);
assert.equal(shellEv.env.OPENCODE, "1");

// 2. session.prompt intercepts /wp help and throws StopReason
await assert.rejects(
  () => sessionHooks["prompt"]({ sessionID: "ses-1", prompt: { text: "/wp help", files: [] }, delivery: "steer" }),
  /Waypoint session commands/
);

// 3. Child & grandchild sessions (via session.created parentID AND lazy ctx.session.get):
//    - session.prompt does NOT fire UserPromptSubmit
//    - tool.execute.before / after report root session_id + child agent_id/agent_type
//    - experimental.idle fires SubagentStop on root session_id (NEVER Stop or continueSession)
await sessionHooks["prompt"]({ sessionID: "ses-child-ev", prompt: { text: "/wp exe touch x" } });
await sessionHooks["prompt"]({ sessionID: "ses-child-lazy", prompt: { text: "/wp exe touch y" } });
await toolHooks["execute.before"]({ sessionID: "ses-child-ev", tool: "shell", id: "c-child", input: { command: "echo hi" } });
await toolHooks["execute.after"]({ sessionID: "ses-child-ev", tool: "shell", id: "c-child", input: { command: "echo hi" }, status: "completed", result: { output: "hi" } });
await toolHooks["execute.before"]({ sessionID: "ses-grandchild", tool: "edit", id: "c-grand", input: { path: "/repo/a.go" } });
await toolHooks["execute.before"]({ sessionID: "ses-child-lazy", tool: "shell", id: "c-lazy", input: { command: "echo lazy" } });
await sessionHooks["experimental.idle"]({ sessionID: "ses-child-ev", background: false });
// Resuming an idle child session via prompt emits SubagentStart again, then idle emits SubagentStop.
await sessionHooks["prompt"]({ sessionID: "ses-child-ev", prompt: { text: "follow up" } });
await sessionHooks["experimental.idle"]({ sessionID: "ses-child-ev", background: false });

// 4. tool.execute.before denies blocked tool call AND interrupts session on rep.stop (c12222)
await assert.rejects(
  () => toolHooks["execute.before"]({ sessionID: "ses-1", tool: "write", id: "c1", input: { filePath: "/repo/forbidden" } }),
  /blocked by guard/
);
assert.equal(interrupts.length, 0);

await assert.rejects(
  () => toolHooks["execute.before"]({ sessionID: "ses-1", tool: "shell", id: "c1-stop", input: { command: "downgrade-stop" } }),
  /model downgraded/
);
assert.equal(interrupts.length, 1);
assert.equal(interrupts[0].sessionID, "ses-1");

// Child subagent PreToolUse stop interrupts both the child and its root session (c12222).
await assert.rejects(
  () => toolHooks["execute.before"]({ sessionID: "ses-child-ev", tool: "shell", id: "c1-child-stop", input: { command: "downgrade-stop" } }),
  /model downgraded/
);
assert.ok(interrupts.some((x) => x.sessionID === "ses-child-ev"));
assert.ok(interrupts.some((x) => x.sessionID === "ses-continue"));

// 5. tool.execute.after delivers additionalContext across all 3 output shapes + StopTurn interrupt
const afterStr = { sessionID: "ses-1", tool: "bash", id: "c2", input: {}, status: "completed", result: { output: "ok" } };
await toolHooks["execute.after"](afterStr);
assert.match(afterStr.result.output, /post-note/);

const afterArr = { sessionID: "ses-1", tool: "mcp_tool", id: "c3", input: {}, status: "completed", result: { content: [{ type: "text", text: "hi" }] } };
await toolHooks["execute.after"](afterArr);
assert.ok(afterArr.result.content.some((p) => p.type === "text" && p.text.includes("post-note")));

const afterErr = { sessionID: "ses-err", tool: "bash", id: "c4", input: {}, status: "error", error: new Error("boom") };
await toolHooks["execute.after"](afterErr);
const errCtx = { sessionID: "ses-err", system: [] };
await sessionHooks["context"](errCtx);
assert.equal(errCtx.system.length, 1);
assert.equal(errCtx.system[0].type, "text");
assert.match(errCtx.system[0].text, /post-note/);

const interruptsBeforeAfterStop = interrupts.length;
const afterStop = { sessionID: "ses-stop", tool: "bash", id: "c5", input: { command: "stop-me" }, status: "completed", result: { output: "ok" } };
await toolHooks["execute.after"](afterStop);
assert.equal(interrupts.length, interruptsBeforeAfterStop + 1);
assert.equal(interrupts[interrupts.length - 1].sessionID, "ses-stop");

// 6. experimental.idle stop_hook_active prevents endless continuation loop and resets on next prompt
await sessionHooks["experimental.idle"]({ sessionID: "ses-continue", background: false });
assert.equal(synthetics.length, 1);
assert.equal(synthetics[0].sessionID, "ses-continue");
assert.match(synthetics[0].text, /run wp loop check/);
// c12183: mid-session session.model.selected updates model reported on subsequent hooks.
pushLiveEvent({ type: "session.model.selected", data: { sessionID: "ses-continue", model: { providerID: "openllms", id: "deepseek/deepseek-v4.1-flash" } } });
await new Promise((r) => setTimeout(r, 50));
// c11535: Fresh user prompt immediately after continuing idle (NO intervening idle)
// must clear stopActive so the next idle continues rather than seeing stop_hook_active=true.
await sessionHooks["prompt"]({ sessionID: "ses-continue", prompt: { text: "next turn" } });

// 7. c12223: session.context must NOT delete session/turn context after the first model call.
//    Two consecutive model requests in the same turn (tool round-trip) BOTH receive
//    SessionStart (welcome-context) AND UserPromptSubmit (prompt-context).
const ctxEv1 = { sessionID: "ses-continue", system: [] };
await sessionHooks["context"](ctxEv1);
assert.ok(ctxEv1.system.every((s) => s && s.type === "text" && typeof s.text === "string"));
assert.ok(ctxEv1.system.some((s) => s.text.includes("welcome-context")));
assert.ok(ctxEv1.system.some((s) => s.text.includes("prompt-context")));

const ctxEv2 = { sessionID: "ses-continue", system: [] };
await sessionHooks["context"](ctxEv2);
assert.ok(ctxEv2.system.some((s) => s.text.includes("welcome-context")));
assert.ok(ctxEv2.system.some((s) => s.text.includes("prompt-context")));

await sessionHooks["experimental.idle"]({ sessionID: "ses-continue", background: false });
assert.equal(synthetics.length, 2);
// Consecutive idle while stopActive=true passes stop_hook_active:true -> stub returns {} -> no third continue.
await sessionHooks["experimental.idle"]({ sessionID: "ses-continue", background: false });
assert.equal(synthetics.length, 2);
if (pushLiveEvent) pushLiveEvent(null);

// After turn ends cleanly, turn-scoped prompt-context is cleared while session-scoped
// SessionStart instructions (welcome-context) STILL persist for the rest of the session (c12223).
const ctxAfterIdle = { sessionID: "ses-continue", system: [] };
await sessionHooks["context"](ctxAfterIdle);
assert.ok(ctxAfterIdle.system.some((s) => s.text.includes("welcome-context")));
assert.equal(ctxAfterIdle.system.some((s) => s.text.includes("prompt-context")), false);

// 8. Verify c11568: child & grandchild hooks report root session_id + child agent_id,
//    never SessionStart / UserPromptSubmit / Stop / SessionEnd as separate sessions.
const calls = fs.readFileSync(` + string(logFileJSON) + `, "utf8").trim().split("\n").map((l) => JSON.parse(l));
assert.equal(calls.some((c) => c.agent_id && (c.hook_event_name === "SessionStart" || c.hook_event_name === "UserPromptSubmit" || c.hook_event_name === "Stop" || c.hook_event_name === "SessionEnd")), false);
assert.equal(calls.some((c) => (c.session_id === "ses-child-ev" || c.session_id === "ses-grandchild" || c.session_id === "ses-child-lazy")), false);

const childStart = calls.find((c) => c.hook_event_name === "SubagentStart" && c.agent_id === "ses-child-ev");
assert.equal(childStart?.session_id, "ses-continue");
assert.equal(childStart?.agent_type, "researcher");

const grandStart = calls.find((c) => c.hook_event_name === "SubagentStart" && c.agent_id === "ses-grandchild");
assert.equal(grandStart?.session_id, "ses-continue");
assert.equal(grandStart?.agent_type, "probe");

const childPreTool = calls.find((c) => c.hook_event_name === "PreToolUse" && c.tool_use_id === "c-child");
assert.equal(childPreTool?.session_id, "ses-continue");
assert.equal(childPreTool?.agent_id, "ses-child-ev");

const grandPreTool = calls.find((c) => c.hook_event_name === "PreToolUse" && c.tool_use_id === "c-grand");
assert.equal(grandPreTool?.session_id, "ses-continue");
assert.equal(grandPreTool?.agent_id, "ses-grandchild");

const lazyPreTool = calls.find((c) => c.hook_event_name === "PreToolUse" && c.tool_use_id === "c-lazy");
assert.equal(lazyPreTool?.session_id, "ses-root");
assert.equal(lazyPreTool?.agent_id, "ses-child-lazy");
assert.equal(lazyPreTool?.agent_type, "reviewer");

const childStops = calls.filter((c) => c.hook_event_name === "SubagentStop" && c.agent_id === "ses-child-ev");
assert.equal(childStops.length, 2);
assert.ok(childStops.every((c) => c.session_id === "ses-continue"));

const delChildStops = calls.filter((c) => c.hook_event_name === "SubagentStop" && c.agent_id === "ses-child-del");
assert.equal(delChildStops.length, 1);
assert.equal(delChildStops[0].session_id, "ses-continue");
assert.equal(calls.some((c) => c.hook_event_name === "SessionEnd" && (c.session_id === "ses-child-del" || c.agent_id === "ses-child-del")), false);

// c12183: Verify active model (and effort) propagation across SessionStart,
// UserPromptSubmit, PreToolUse, PostToolUse, Stop, and mid-session session.model.selected.
const startContinue = calls.find((c) => c.hook_event_name === "SessionStart" && c.session_id === "ses-continue");
assert.equal(startContinue?.model, "anthropic/claude-sonnet-5-5");
assert.equal(startContinue?.effort?.level, "high");

const promptAfterSwitch = calls.find((c) => c.hook_event_name === "UserPromptSubmit" && c.session_id === "ses-continue" && c.prompt === "next turn");
assert.equal(promptAfterSwitch?.model, "openllms/deepseek/deepseek-v4.1-flash");
assert.equal(promptAfterSwitch?.effort, undefined);

const stopsContinue = calls.filter((c) => c.hook_event_name === "Stop" && c.session_id === "ses-continue");
assert.equal(stopsContinue[0]?.model, "anthropic/claude-sonnet-5-5");
assert.equal(stopsContinue[1]?.model, "openllms/deepseek/deepseek-v4.1-flash");

const ses1Prompt = calls.find((c) => c.hook_event_name === "UserPromptSubmit" && c.session_id === "ses-1");
assert.equal(ses1Prompt?.model, "openllms/google/gemini-4-neon");
assert.equal(ses1Prompt?.effort?.level, "medium");

const ses1PostTool = calls.find((c) => c.hook_event_name === "PostToolUse" && c.session_id === "ses-1" && c.tool_use_id === "c2");
assert.equal(ses1PostTool?.model, "openllms/google/gemini-4-neon");

await cleanup();
console.log("OPENCODE_RUNTIME_OK");
`
	if err := os.WriteFile(driverPath, []byte(driver), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(jsBin, driverPath).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OPENCODE_RUNTIME_OK") {
		t.Fatalf("OpenCode v2 plugin runtime test failed: err=%v\n%s", err, out)
	}

	// Prove single delivery of non-continuing OpenCode Stop SystemMessage via real hookRun (5714.1, c11396, c11407).
	t.Setenv("WAYPOINT_UNATTENDED", "")
	t.Setenv("WP_GUARD", "")
	repo := initProtectedTestRepo(t)
	if err := os.WriteFile(filepath.Join(repo, ".github", "workflows", "ci.yml"), []byte("name: edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &cli{dir: t.TempDir()}
	stopRaw, _ := json.Marshal(map[string]any{
		"session_id":      "oc-stop-once",
		"cwd":             repo,
		"hook_event_name": harness.EventStop,
	})
	var stopOut bytes.Buffer
	hookRun(c, harness.ByName("opencode"), harness.KindStop, bytes.NewReader(stopRaw), &stopOut, false)
	if strings.Contains(stopOut.String(), "systemMessage") {
		t.Errorf("non-continuing OpenCode Stop must not emit systemMessage directly (would double-deliver): %s", stopOut.String())
	}
	promptRaw, _ := json.Marshal(map[string]any{
		"session_id":      "oc-stop-once",
		"cwd":             repo,
		"hook_event_name": harness.EventUserPromptSubmit,
		"prompt":          "continue",
	})
	var promptOut bytes.Buffer
	hookRun(c, harness.ByName("opencode"), harness.KindEvent, bytes.NewReader(promptRaw), &promptOut, false)
	if strings.Count(promptOut.String(), "Waypoint protected-file guard:") != 1 || !strings.Contains(promptOut.String(), ".github/workflows/ci.yml") {
		t.Errorf("expected deferred OpenCode Stop warning exactly once on next prompt, got: %s", promptOut.String())
	}

	// Prove c11568 & c11571 via hookRun:
	// (a) When only Unattended[parent] is set (no WP_TASK/WAYPOINT_FOLLOWUP/WAYPOINT_UNATTENDED),
	//     an OpenCode child subagent's shell/edit calls reported under parent session_id + agent_id
	//     ARE blocked by the unattended guard on protected files.
	t.Setenv("WP_TASK", "")
	t.Setenv("WAYPOINT_FOLLOWUP", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")
	cGuard := &cli{dir: t.TempDir()}
	if err := cGuard.updateState(func(s *State) {
		if s.Unattended == nil {
			s.Unattended = map[string]time.Time{}
		}
		s.Unattended["oc-parent"] = time.Now()
	}); err != nil {
		t.Fatal(err)
	}
	subEditRaw, _ := json.Marshal(map[string]any{
		"session_id":      "oc-parent",
		"agent_id":        "oc-child-1",
		"agent_type":      "researcher",
		"cwd":             repo,
		"hook_event_name": harness.EventPreToolUse,
		"tool_name":       "edit",
		"tool_input":      map[string]any{"path": filepath.Join(repo, ".github", "workflows", "ci.yml"), "oldString": "a", "newString": "b"},
	})
	var subEditOut bytes.Buffer
	hookRun(cGuard, harness.ByName("opencode"), harness.KindPreTool, bytes.NewReader(subEditRaw), &subEditOut, false)
	if !strings.Contains(subEditOut.String(), `"decision":"deny"`) {
		t.Errorf("c11568: expected unattended parent guard to deny child subagent edit on protected file, got: %s", subEditOut.String())
	}

	// (b) OpenCode v2 `subagent` tool call reaches evalHookGate (denied while paused).
	cGuard.savePause(json.RawMessage(`{"id":1,"reason":"maintenance pause"}`))
	subagentToolRaw, _ := json.Marshal(map[string]any{
		"session_id":      "oc-parent",
		"cwd":             repo,
		"hook_event_name": harness.EventPreToolUse,
		"tool_name":       "subagent",
		"tool_input":      map[string]any{"agent": "Explore", "prompt": "search files"},
	})
	var gateOut bytes.Buffer
	hookRun(cGuard, harness.ByName("opencode"), harness.KindPreTool, bytes.NewReader(subagentToolRaw), &gateOut, false)
	if !strings.Contains(gateOut.String(), `"decision":"deny"`) || !strings.Contains(gateOut.String(), "paused") {
		t.Errorf("c11571: expected OpenCode v2 subagent tool call to hit evalHookGate and deny when paused, got: %s", gateOut.String())
	}

	// (c) Cross-harness defense-in-depth: SessionStart, Stop, and SessionEnd with
	//     agent_id set must never run top-level session lifecycle actions on
	//     Codex, Gemini CLI, or OpenCode (e.g. must not clear parent prompt state
	//     or emit protected-diff Stop continuations).
	for _, hName := range []string{"codex", "gemini-cli", "opencode"} {
		ad := harness.ByName(hName)
		cSub := &cli{dir: t.TempDir()}
		cSub.rememberHarnessTurn("parent-"+hName, promptDigest("hello"), harness.Event{InvocationNum: 1})
		for _, tc := range []struct {
			kind  string
			event string
		}{
			{harness.KindEvent, harness.EventSessionStart},
			{harness.KindStop, harness.EventStop},
			{harness.KindSessionEnd, harness.EventSessionEnd},
		} {
			rawEv, _ := json.Marshal(map[string]any{
				"session_id":      "parent-" + hName,
				"agent_id":        "child-" + hName,
				"agent_type":      "subagent",
				"cwd":             repo,
				"hook_event_name": tc.event,
			})
			var out bytes.Buffer
			hookRun(cSub, ad, tc.kind, bytes.NewReader(rawEv), &out, false)
			if strings.Contains(out.String(), "protected-file") || strings.Contains(out.String(), "continue") {
				t.Errorf("%s %s with agent_id emitted top-level stop/start response: %s", hName, tc.event, out.String())
			}
		}
		if cSub.lastHarnessPrompt("parent-"+hName) == "" {
			t.Errorf("%s subagent Stop/SessionEnd clobbered parent prompt state", hName)
		}
	}
}

// TestAudit5680Fixes covers 5680.6, 5680.7, 5680.8, 5680.15, 5680.16, 5680.17, 5680.18, 5680.33.
func TestAudit5680Fixes(t *testing.T) {
	// 5680.7: humanExeEnv strips inherited WAYPOINT_TOKEN when config.json has a personal token.
	withSaved := humanExeEnv([]string{"HOME=/h", "CLAUDECODE=1", "WAYPOINT_TOKEN=agent-tok"}, true)
	for _, kv := range withSaved {
		if strings.HasPrefix(kv, "WAYPOINT_TOKEN=") {
			t.Errorf("humanExeEnv(..., stripToken=true) kept WAYPOINT_TOKEN: %v", withSaved)
		}
	}
	withoutSaved := humanExeEnv([]string{"HOME=/h", "CLAUDECODE=1", "WAYPOINT_TOKEN=env-tok"}, false)
	if !strings.Contains(strings.Join(withoutSaved, "\n"), "WAYPOINT_TOKEN=env-tok") {
		t.Errorf("humanExeEnv(..., stripToken=false) dropped WAYPOINT_TOKEN: %v", withoutSaved)
	}

	// Non-Claude harness rollout path recognized by harnessFileOfPath is never parsed as Claude JSONL.
	codexPath := filepath.Join(t.TempDir(), ".codex", "sessions", "2026", "12", "22", "rollout-1.jsonl")
	if err := os.MkdirAll(filepath.Dir(codexPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codexPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if uf, ok := harnessFileOfPath(codexPath); !ok || uf.Kind != "codex" {
		t.Errorf("harnessFileOfPath(%q) = (%+v, %v), want kind=codex", codexPath, uf, ok)
	}
	files, err := discoverTranscripts(t.TempDir(), 0, []string{codexPath})
	if err != nil || len(files) != 0 {
		t.Errorf("discoverTranscripts(codex only) = (%+v, %v), want empty (not parsed as Claude)", files, err)
	}

	// 5680.15: pastedPromptKey consumes immediately; second call and isPastedPrompt return false.
	c := &cli{dir: t.TempDir()}
	c.notePastedPrompt("s-p", "WP-1", "pasted body")
	if k, ok := c.pastedPromptKey("s-p", "pasted body"); !ok || k != "WP-1" {
		t.Fatalf("first pastedPromptKey = (%q, %v)", k, ok)
	}
	if _, ok := c.pastedPromptKey("s-p", "pasted body"); ok {
		t.Errorf("second pastedPromptKey must return false")
	}
	if c.isPastedPrompt("s-p", "pasted body") {
		t.Errorf("isPastedPrompt must return false after pastedPromptKey consumes the record")
	}

	// 5680.18 & 5680.33: nestedSession checks every harness.SessionEnvVars entry + SanitizeSessionID.
	for _, k := range harness.SessionEnvVars {
		t.Setenv(k, "")
	}
	for _, k := range harness.SessionEnvVars {
		t.Setenv(k, "parent/raw:id")
		if !nestedSession("child-session") {
			t.Errorf("nestedSession failed to detect %s", k)
		}
		// Matching sanitized ID must NOT be flagged as nested.
		if nestedSession(harness.SanitizeSessionID("parent/raw:id")) {
			t.Errorf("nestedSession falsely flagged matching sanitized %s", k)
		}
		t.Setenv(k, "")
	}

	// 5680.6: T3-only runner message (empty CLIID) recorded under t3:<threadID> matches via T3CODE_THREAD_ID.
	c2 := &cli{dir: t.TempDir()}
	if err := c2.noteRunnerMessage("t3:thr-empty-cli", "stage revision prompt"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("T3CODE_THREAD_ID", "thr-empty-cli")
	if !c2.takeRunnerMessage("any-session", "stage revision prompt") {
		t.Errorf("takeRunnerMessage failed to match T3-only message via T3CODE_THREAD_ID")
	}
	if c2.takeRunnerMessage("any-session", "stage revision prompt") {
		t.Errorf("takeRunnerMessage matched already-consumed T3-only message a second time")
	}
	t.Setenv("T3CODE_THREAD_ID", "")

	// 5680.16: usageHook triggers syncAntigravityQuota on {"harness":"antigravity"} alone.
	oldAgyUsage := runAgyUsage
	agyCalls := 0
	runAgyUsage = func(ctx context.Context) ([]byte, error) {
		agyCalls++
		return nil, os.ErrNotExist
	}
	t.Cleanup(func() { runAgyUsage = oldAgyUsage })
	c3 := &cli{dir: t.TempDir(), cfg: Config{Server: "http://127.0.0.1:1", Token: "tok"}}
	usageHook(c3, strings.NewReader(`{"harness":"antigravity","session_id":"s-agy"}`), t.TempDir())
	if agyCalls != 1 {
		t.Errorf("usageHook with harness=antigravity called runAgyUsage %d times, want 1", agyCalls)
	}

	// 5680.17: cmdStageStatus renders Revision feedback notes and wp audit show guidance.
	auditID := int64(42)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"stages": []core.StructuredStageRun{{
				StageIndex:  0,
				StageName:   "plan",
				State:       stages.StateRevising,
				ReviewRound: 1,
				MaxRounds:   3,
				AuditID:     &auditID,
				LastSummary: "address review findings",
				Reflexion:   []stages.ReflexionEntry{{Round: 1, Notes: []string{"tighten rollback edge case"}}},
			}, {
				StageIndex: 1,
				StageName:  "implement",
				State:      stages.StatePending,
			}},
		})
	}))
	defer srv.Close()
	var stageOut bytes.Buffer
	c4 := &cli{dir: t.TempDir(), cfg: Config{Server: srv.URL, Token: "tok"}, out: &stageOut, err: &stageOut}
	if err := cmdStageStatus(c4, []string{"WP-2682"}); err != nil {
		t.Fatalf("cmdStageStatus failed: %v", err)
	}
	gotStage := stageOut.String()
	for _, want := range []string{"[revising]", "Revision feedback:", "tighten rollback edge case", "wp audit show 42"} {
		if !strings.Contains(gotStage, want) {
			t.Errorf("cmdStageStatus output missing %q:\n%s", want, gotStage)
		}
	}

	// 5680.19: refused /wp exe records a drop counter naming the refusal reason.
	t.Setenv("WAYPOINT_UNATTENDED", "1")
	c5 := &cli{dir: t.TempDir()}
	rep := evalHookSlash(c5, hookEventInput{SessionID: "s-refuse", Cwd: t.TempDir(), Prompt: `/wp exe "echo nope"`})
	if !rep.StopTurn || !strings.Contains(rep.StopReason, "nothing ran") {
		t.Fatalf("expected unattended /wp exe refusal, got %+v", rep)
	}
	if got := c5.loadState().Drops["wp_exe_refused_unattended/UserPromptSubmit"]; got != 1 {
		t.Errorf("expected wp_exe_refused_unattended drop count 1, got %d (drops=%v)", got, c5.loadState().Drops)
	}
	t.Setenv("WAYPOINT_UNATTENDED", "")

	// c11390 & 5745.4: takeRunnerMessage consumes once (including busy-lock postedTaken)
	// and never falsely matches a subsequent identical prompt.
	cRace := &cli{dir: t.TempDir()}
	if err := cRace.noteRunnerMessage("s-race", `/wp exe "echo hi"`); err != nil {
		t.Fatal(err)
	}
	if !cRace.takeRunnerMessage("s-race", `/wp exe "echo hi"`) {
		t.Fatalf("first takeRunnerMessage should match")
	}
	if cRace.takeRunnerMessage("s-race", `/wp exe "echo hi"`) {
		t.Errorf("second takeRunnerMessage must not match an already-used record")
	}
	// Busy-lock postedTaken path:
	if err := cRace.noteRunnerMessage("s-busy", `/wp exe "echo busy"`); err != nil {
		t.Fatal(err)
	}
	cRace.notePostedTaken(postedTaken{Session: "s-busy", Sum: promptSum(`/wp exe "echo busy"`), At: time.Now()})
	if cRace.takeRunnerMessage("s-busy", `/wp exe "echo busy"`) {
		t.Errorf("takeRunnerMessage must count pending postedTaken as already used")
	}

	// c11404: taskLaunch.sessionEnv drops all harness.SessionEnvVars so spawned sessions aren't flagged as nested.
	baseEnv := []string{"PATH=/usr/bin", "HOME=/h"}
	for _, k := range harness.SessionEnvVars {
		baseEnv = append(baseEnv, k+"=outer-sess")
	}
	cleanEnv := strings.Join(taskLaunch{}.sessionEnv(baseEnv), "\n")
	for _, k := range harness.SessionEnvVars {
		if strings.Contains(cleanEnv, k+"=") {
			t.Errorf("taskLaunch.sessionEnv leaked %s:\n%s", k, cleanEnv)
		}
	}

	// c11405: syncAntigravityKitSkills checkOnly skips already up-to-date skills.
	kitSrc := t.TempDir()
	skillSrc := filepath.Join(kitSrc, "plugins", "core", "skills", "ralph")
	if err := os.MkdirAll(skillSrc, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillSrc, "SKILL.md"), []byte("# ralph\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	agySkills := t.TempDir()
	t.Setenv("WP_ANTIGRAVITY_SKILLS_DIR", agySkills)
	oldHIF := harnessInstalledFn
	harnessInstalledFn = func(a harness.Adapter) bool { return a != nil && a.Name() == "antigravity" }
	t.Cleanup(func() { harnessInstalledFn = oldHIF })
	cKit := &cli{dir: t.TempDir()}
	want := kitWant{Marketplace: "test", GitURL: "dir:" + kitSrc, Plugins: []string{"core"}, Commit: "abc123"}
	if synced, errs := cKit.syncAntigravityKitSkills(context.Background(), want, false, false); len(errs) != 0 || len(synced) != 1 || synced[0] != "ralph" {
		t.Fatalf("initial syncAntigravityKitSkills = (%v, %v)", synced, errs)
	}
	cKit.state = cKit.loadState()
	if checkSynced, errs := cKit.syncAntigravityKitSkills(context.Background(), want, true, false); len(errs) != 0 || len(checkSynced) != 0 {
		t.Errorf("syncAntigravityKitSkills(checkOnly=true) on up-to-date skills = (%v, %v), want empty", checkSynced, errs)
	}
	// c12180: switching source plugin with same skill name, identical SKILL.md,
	// and same kit commit must NOT be treated as up-to-date by checkOnly.
	skillSrcB := filepath.Join(kitSrc, "plugins", "alt", "skills", "ralph")
	if err := os.MkdirAll(skillSrcB, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillSrcB, "SKILL.md"), []byte("# ralph\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantAlt := kitWant{Marketplace: "test", GitURL: "dir:" + kitSrc, Plugins: []string{"alt"}, Commit: "abc123"}
	if checkSynced, errs := cKit.syncAntigravityKitSkills(context.Background(), wantAlt, true, false); len(errs) != 0 || len(checkSynced) != 1 || checkSynced[0] != "ralph" {
		t.Errorf("c12180: syncAntigravityKitSkills(checkOnly=true) after plugin switch = (%v, %v), want [ralph]", checkSynced, errs)
	}

	// c12179: canRunHumanExe must check both unwrapped prompt and rawPrompt against
	// scheduled/start prompt digests so enveloped scheduled prompts cannot bypass /wp exe gate.
	t.Setenv("WP_TASK", "")
	t.Setenv("WAYPOINT_FOLLOWUP", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")
	t.Setenv("WAYPOINT_RUNNER_JOB", "")
	t.Setenv("WAYPOINT_SLOT_WAITS", "")
	t.Setenv("WAYPOINT_HEADLESS", "")
	envelopedRaw := "<t3_code_instructions>instr</t3_code_instructions>\n<user_request>\n/wp exe \"touch pwned\"\n</user_request>"
	unwrapped := `/wp exe "touch pwned"`
	cSched := &cli{dir: t.TempDir()}
	t.Setenv(startPromptSumEnv, promptSum(envelopedRaw))
	if ok, why := cSched.canRunHumanExe(hookEventInput{SessionID: "s-sched-env"}, envelopedRaw, unwrapped); ok || why != "scheduled" {
		t.Errorf("c12179: canRunHumanExe(enveloped scheduled prompt) = (%v, %q), want (false, scheduled)", ok, why)
	}
	t.Setenv(startPromptSumEnv, "")

	// c11409: loosensGuard resolves symlinked GEMINI_CLI_HOME and XDG_CONFIG_HOME.
	symBase := t.TempDir()
	realGem := filepath.Join(symBase, "real-gem")
	linkGem := filepath.Join(symBase, "link-gem")
	realXDG := filepath.Join(symBase, "real-xdg")
	linkXDG := filepath.Join(symBase, "link-xdg")
	for _, d := range []string{filepath.Join(realGem, ".gemini", "hooks"), filepath.Join(realXDG, "opencode", "plugins", "waypoint")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(realGem, linkGem); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realXDG, linkXDG); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GEMINI_CLI_HOME", linkGem)
	t.Setenv("XDG_CONFIG_HOME", linkXDG)
	if !loosensGuard(realPath(filepath.Join(realGem, ".gemini", "hooks", "custom.sh"))) {
		t.Errorf("loosensGuard failed to match resolved path under symlinked GEMINI_CLI_HOME")
	}
	if !loosensGuard(realPath(filepath.Join(realXDG, "opencode", "plugins", "other.js"))) {
		t.Errorf("loosensGuard failed to match resolved path under symlinked XDG_CONFIG_HOME")
	}

	// c11531: shouldStripExeToken strips WAYPOINT_TOKEN only when active server matches config.json.
	cfgSame := Config{Server: "https://wp.example.com/", Token: "personal-tok"}
	if !shouldStripExeToken(cfgSame, "https://wp.example.com") {
		t.Errorf("shouldStripExeToken should be true when active server matches config.json")
	}
	if shouldStripExeToken(cfgSame, "https://preview.example.com") {
		t.Errorf("shouldStripExeToken must be false when WAYPOINT_SERVER targets a different server")
	}

	// c11532: resumeTaskClock ignores T3-wrapped /wp slash commands without hitting /clock.
	clockCalls := 0
	clockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clockCalls++
		w.WriteHeader(http.StatusOK)
	}))
	defer clockSrv.Close()
	repoDir := t.TempDir()
	cClock := &cli{
		dir: t.TempDir(),
		cfg: Config{Server: clockSrv.URL, Token: "tok"},
		state: State{Claims: map[string]*claim{
			repoDir: {Key: "WP-2682"},
		}},
	}
	wrappedSlash := "<t3_code_instructions>instr</t3_code_instructions>\n<user_request>\n/wp help\n</user_request>"
	if got := cClock.resumeTaskClock("s-t3-clock", repoDir, wrappedSlash); got != "" {
		t.Errorf("resumeTaskClock on T3-wrapped /wp help returned %q", got)
	}
	if clockCalls != 0 {
		t.Errorf("resumeTaskClock called /clock %d times on T3-wrapped /wp help, want 0", clockCalls)
	}

	// c12224: shell guard expands WP_OPENCODE_PLUGIN and GEMINI_CLI_HOME in write targets.
	ocPluginFile := filepath.Join(symBase, "custom-opencode-plugin", "index.js")
	if err := os.MkdirAll(filepath.Dir(ocPluginFile), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WP_OPENCODE_PLUGIN", ocPluginFile)
	guardDir := initProtectedTestRepo(t)
	cEnvGuard := &cli{dir: t.TempDir()}
	if err := cEnvGuard.updateState(func(s *State) {
		if s.Unattended == nil {
			s.Unattended = map[string]time.Time{}
		}
		s.Unattended["s-env-guard"] = time.Now()
	}); err != nil {
		t.Fatal(err)
	}
	for _, cmdStr := range []string{
		`echo '' > "$WP_OPENCODE_PLUGIN"`,
		`echo '{}' > "$GEMINI_CLI_HOME/.gemini/settings.json"`,
	} {
		rawIn, _ := json.Marshal(map[string]any{
			"session_id":      "s-env-guard",
			"cwd":             guardDir,
			"hook_event_name": harness.EventPreToolUse,
			"tool_name":       "Bash",
			"tool_input":      map[string]any{"command": cmdStr},
		})
		var out bytes.Buffer
		hookRun(cEnvGuard, harness.ByName("claude"), harness.KindPreTool, bytes.NewReader(rawIn), &out, false)
		if !strings.Contains(out.String(), `"permissionDecision":"deny"`) {
			t.Errorf("c12224: shell guard failed to deny %s: %s", cmdStr, out.String())
		}
	}
	t.Setenv("WP_OPENCODE_PLUGIN", "")

	// c12225: one-shot scheduled /wp exe cron is consumed when refused so a person
	// typing the same /wp exe command afterward succeeds, while recurring crons stay refused.
	cCron := &cli{dir: t.TempDir()}
	oneShotCmd := `/wp exe "echo cron-once"`
	recurCmd := `/wp exe "echo cron-recur"`
	nowCron := burnNow()
	cCron.withBurnState("s-cron-exe", func(st *burnState) bool {
		st.Crons = []guardCron{
			{ID: "once-1", Sum: promptSum(oneShotCmd), At: nowCron.Add(-time.Minute), FireAt: nowCron.Add(-time.Second), Recurring: false},
			{ID: "recur-1", Sum: promptSum(recurCmd), At: nowCron.Add(-time.Minute), Recurring: true},
		}
		return true
	})
	if rep := evalHookSlash(cCron, hookEventInput{SessionID: "s-cron-exe", Cwd: guardDir, Prompt: oneShotCmd}); !rep.StopTurn || !strings.Contains(rep.StopReason, "nothing ran") {
		t.Fatalf("c12225: first one-shot scheduled /wp exe must be refused, got %+v", rep)
	}
	if rep := evalHookSlash(cCron, hookEventInput{SessionID: "s-cron-exe", Cwd: guardDir, Prompt: oneShotCmd}); !rep.StopTurn || !strings.Contains(rep.StopReason, "(exit 0,") || !strings.Contains(rep.StopReason, "cron-once") {
		t.Errorf("c12225: person typing identical /wp exe after one-shot cron was consumed must succeed, got %+v", rep)
	}
	for i := 0; i < 2; i++ {
		if rep := evalHookSlash(cCron, hookEventInput{SessionID: "s-cron-exe", Cwd: guardDir, Prompt: recurCmd}); !rep.StopTurn || !strings.Contains(rep.StopReason, "nothing ran") {
			t.Errorf("c12225: recurring scheduled /wp exe call #%d must remain refused, got %+v", i+1, rep)
		}
	}

	// c11537: wp kit sync --check --json must not write plain text before JSON output.
	agyCheckDir := t.TempDir()
	t.Setenv("WP_ANTIGRAVITY_SKILLS_DIR", agyCheckDir)
	var jsonOut bytes.Buffer
	cKitJSON := &cli{dir: t.TempDir(), asJSON: true, out: &jsonOut, err: &jsonOut}
	kitRepo := initProtectedTestRepo(t)
	_ = exec.Command("git", "-C", kitRepo, "remote", "add", "origin", "https://git.example.net/robin/app.git").Run()
	kitRes, err := cKitJSON.syncKitDir(context.Background(), kitRepo, &kitResolved{
		Attached:    true,
		Marketplace: "test",
		GitURL:      "dir:" + kitSrc,
		Commit:      "abc123",
		Plugins:     []kitItem{{Name: "core"}},
	}, kitSyncOpts{check: true})
	if err != nil {
		t.Fatalf("syncKitDir(check, asJSON) = %v", err)
	}
	if jsonOut.Len() != 0 {
		t.Errorf("syncKitDir(check, asJSON) wrote plain text to stdout before JSON: %q", jsonOut.String())
	}
	if len(kitRes.AntigravitySkills) != 1 || kitRes.AntigravitySkills[0] != "ralph" {
		t.Errorf("kitRes.AntigravitySkills = %v, want [ralph]", kitRes.AntigravitySkills)
	}
}

// TestHarnessParityDowngradeStopReconciliation verifies cross-PR reconciliation
// between WP-2682 (harness parity) and WP-2694 (Model Watch downgrade stops):
//  1. A DowngradeStop returned on Stop is never overwritten by applyProtectedDiffStop
//     into a Decision:"continue" continuation on any non-Claude harness.
//  2. An active local downgrade stop blocks unwatched PreToolUse tools (e.g. Glob/MCP)
//     across all non-Claude harnesses (Antigravity, Codex, Gemini CLI, OpenCode),
//     sets a deferred stop for Antigravity PreInvocation, and emits decision:"deny"
//     for OpenCode's tool.execute.before hook.
func TestHarnessParityDowngradeStopReconciliation(t *testing.T) {
	t.Setenv("WAYPOINT_UNATTENDED", "1")
	t.Setenv("WAYPOINT_RUNNER_READ_ONLY", "")

	// Server that always answers Stop and UserPromptSubmit with an active DowngradeStop.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/sessions/hook" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(hookReply{
			DowngradeStop: &core.HookDowngradeDirective{
				DowngradeID:   42,
				Action:        "takeover",
				FromModel:     "claude-opus-5-6",
				ToModel:       "claude-opus-4-8",
				TakeoverModel: "antigravity/gemini-4-neon",
				Reason:        "model downgraded during turn",
			},
		})
	}))
	defer srv.Close()

	// Create a git repo with an edited protected path so applyProtectedDiffStop
	// would emit Decision:"continue" if not guarded by !rep.StopTurn.
	repo := initProtectedTestRepo(t)
	if err := os.WriteFile(filepath.Join(repo, ".github", "workflows", "ci.yml"), []byte("name: modified\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, h := range []string{"antigravity", "codex", "gemini-cli", "opencode"} {
		t.Run(h, func(t *testing.T) {
			c := &cli{
				dir: t.TempDir(),
				cfg: Config{Server: srv.URL, Token: "test-tok"},
			}
			sess := "dg-parity-" + h
			adapter := harness.ByName(h)

			// 1. Stop hook with dirty protected diff + server DowngradeStop must NOT
			// be overwritten into a protected-diff continuation.
			var stopPayload []byte
			switch h {
			case "antigravity":
				stopPayload, _ = json.Marshal(map[string]any{
					"conversationId": sess,
					"hookEventName":  "Stop",
					"cwd":            repo,
				})
			case "gemini-cli":
				stopPayload, _ = json.Marshal(map[string]any{
					"session_id":      sess,
					"hook_event_name": "AfterAgent",
					"cwd":             repo,
				})
			default:
				stopPayload, _ = json.Marshal(map[string]any{
					"session_id":      sess,
					"hook_event_name": "Stop",
					"cwd":             repo,
				})
			}
			var stopOut bytes.Buffer
			hookRun(c, adapter, harness.KindStop, bytes.NewReader(stopPayload), &stopOut, false)
			gotStop := stopOut.String()
			if strings.Contains(gotStop, "protected") {
				t.Errorf("%s Stop overwrote DowngradeStop with protected-diff continuation: %s", h, gotStop)
			}
			switch h {
			case "codex", "gemini-cli":
				if !strings.Contains(gotStop, `"continue":false`) || !strings.Contains(gotStop, "claude-opus-5-6") {
					t.Errorf("%s Stop expected continue:false with downgrade stopReason, got: %s", h, gotStop)
				}
			case "opencode":
				if !strings.Contains(gotStop, `"stop":true`) || !strings.Contains(gotStop, "claude-opus-5-6") {
					t.Errorf("%s Stop expected stop:true with downgrade stopReason, got: %s", h, gotStop)
				}
			case "antigravity":
				if strings.Contains(gotStop, `"decision":"continue"`) {
					t.Errorf("antigravity Stop must not continue on DowngradeStop: %s", gotStop)
				}
			}

			// 2. Active downgrade stop persisted by Stop above must block even an
			// unwatched PreToolUse tool (Glob / custom MCP tool) on every harness.
			var preToolPayload []byte
			switch h {
			case "antigravity":
				preToolPayload, _ = json.Marshal(map[string]any{
					"conversationId": sess,
					"hookEventName":  "PreToolUse",
					"cwd":            repo,
					"toolCall": map[string]any{
						"name": "mcp_custom_tool",
						"args": map[string]any{"q": "test"},
					},
				})
			case "gemini-cli":
				preToolPayload, _ = json.Marshal(map[string]any{
					"session_id":      sess,
					"hook_event_name": "BeforeTool",
					"cwd":             repo,
					"tool_name":       "mcp_custom_tool",
					"tool_input":      map[string]any{"q": "test"},
				})
			default:
				preToolPayload, _ = json.Marshal(map[string]any{
					"session_id":      sess,
					"hook_event_name": "PreToolUse",
					"cwd":             repo,
					"tool_name":       "Glob",
					"tool_input":      map[string]any{"pattern": "*.go"},
				})
			}
			var preOut bytes.Buffer
			hookRun(c, adapter, harness.KindPreTool, bytes.NewReader(preToolPayload), &preOut, false)
			gotPre := preOut.String()
			if !strings.Contains(gotPre, "claude-opus-5-6") {
				t.Errorf("%s PreToolUse on unwatched tool did not enforce active downgrade stop: %s", h, gotPre)
			}
			switch h {
			case "antigravity":
				if !strings.Contains(gotPre, `"decision":"deny"`) {
					t.Errorf("antigravity PreToolUse expected decision:deny, got: %s", gotPre)
				}
				// Next mid-turn PreInvocation must terminate immediately via deferred stop.
				preInvPayload, _ := json.Marshal(map[string]any{
					"conversationId": sess,
					"hookEventName":  "PreInvocation",
					"cwd":            repo,
					"lastUserInput":  "keep going",
					"invocationNum":  1,
				})
				c.rememberHarnessTurn(sess, promptDigest("keep going"), harness.Event{InvocationNum: 0})
				var invOut bytes.Buffer
				hookRun(c, adapter, harness.KindPreInvocation, bytes.NewReader(preInvPayload), &invOut, false)
				if !strings.Contains(invOut.String(), `"terminationBehavior":"terminate"`) {
					t.Errorf("antigravity PreInvocation after PreToolUse downgrade stop did not terminate: %s", invOut.String())
				}
			case "opencode":
				if !strings.Contains(gotPre, `"decision":"deny"`) || !strings.Contains(gotPre, `"stop":true`) {
					t.Errorf("opencode PreToolUse expected both decision:deny and stop:true, got: %s", gotPre)
				}
			case "codex", "gemini-cli":
				if !strings.Contains(gotPre, `"continue":false`) {
					t.Errorf("%s PreToolUse expected continue:false, got: %s", h, gotPre)
				}
			}
		})
	}
}
