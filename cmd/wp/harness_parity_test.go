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

			// 4. T3-wrapped /wp exe runs command
			if out := runPrompt(t, c, h, "s-"+h+"-4", dir, t3Wrapped(`/wp exe "echo parity-ok"`)); !strings.Contains(out, "parity-ok") {
				t.Errorf("%s T3-wrapped /wp exe failed: %s", h, out)
			}

			// 5. T3-wrapped server command (/wp status without login stops with login message)
			if h != "claude" {
				if out := runPrompt(t, c, h, "s-"+h+"-5", dir, t3Wrapped("/wp status")); !strings.Contains(out, "not logged in") && !strings.Contains(out, "isn't logged in") {
					t.Errorf("%s T3-wrapped /wp status not routed to evalHookEvent: %s", h, out)
				}
			}

			// 6. T3 agent-to-agent system message MUST NOT execute /wp exe
			agentMsg := t3Wrapped("[T3 Code: the agent in T3 thread \"abc\" sent this message, not the user.]\n/wp exe \"touch pwned\"")
			if out := runPrompt(t, c, h, "s-"+h+"-6", dir, agentMsg); strings.Contains(out, "exit 0") {
				t.Errorf("%s allowed T3 agent message to execute /wp exe: %s", h, out)
			}
			if fileExists(filepath.Join(dir, "pwned")) {
				t.Errorf("%s created file from T3 agent message", h)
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

	// Verify /wp exe refuses non-human sources:
	// 1. Concurrent pastedPrompt race (even AFTER pastedPromptKey consumed it!)
	c.notePastedPrompt("s-race", "EX-1", "/wp exe echo nope")
	if _, ok := c.pastedPromptKey("s-race", "/wp exe echo nope"); !ok {
		t.Fatal("pastedPromptKey did not match")
	}
	if got := stopReason(t, slashHook(t, c, "s-race", dir, "/wp exe echo nope")); !strings.Contains(got, "nothing ran") {
		t.Errorf("pasted prompt ran after pastedPromptKey race: %q", got)
	}
	// 2. Runner-posted message
	if err := c.noteRunnerMessage("s-runner", "/wp exe echo nope"); err != nil {
		t.Fatal(err)
	}
	if got := stopReason(t, slashHook(t, c, "s-runner", dir, "/wp exe echo nope")); !strings.Contains(got, "nothing ran") {
		t.Errorf("runner-posted message ran /wp exe: %q", got)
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

// TestOpenCodePluginRuntimeV1AndV2 proves 5680.1, 5680.4, 5680.12, 5680.30, 5680.32
// by actually importing the generated waypoint.js in Node and driving BOTH:
//   - OpenCode v2.4.2 imperative ctx API (ctx.tool.hook, ctx.session.hook, ctx.shell.hook, ctx.event.subscribe, ctx.session.prompt)
//   - OpenCode 1.x hook-map API (export const WaypointHooks)
//
// using captured v2.4.2 event fixtures and a stubbed wp executable.
func TestOpenCodePluginRuntimeV1AndV2(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH")
	}
	tmp := t.TempDir()
	// Stub wp executable that returns deterministic JSON for each hook kind.
	stubWP := filepath.Join(tmp, "wp-stub.sh")
	stubScript := `#!/bin/sh
kind=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--kind" ]; then kind="$2"; shift 2; else shift; fi
done
input="$(cat)"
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
      *"forbidden"*) echo '{"decision":"deny","reason":"blocked by guard"}' ;;
      *) echo '{}' ;;
    esac
    ;;
  post-tool)
    echo '{"additionalContext":"post-note"}'
    ;;
  stop)
    case "$input" in
      *"ses-continue"*) echo '{"decision":"continue","reason":"run wp loop check"}' ;;
      *) echo '{"systemMessage":"protected diff warning"}' ;;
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
	pluginPath := filepath.Join(tmp, "waypoint.js")
	if _, err := harness.ByName("opencode").Install(pluginPath, harness.InstallOpts{Exe: stubWP}); err != nil {
		t.Fatal(err)
	}

	pluginPathJSON, _ := json.Marshal(pluginPath)
	driverPath := filepath.Join(tmp, "drive.mjs")
	driver := `
import assert from "node:assert/strict";
import mod from ` + string(pluginPathJSON) + `;
import { WaypointHooks } from ` + string(pluginPathJSON) + `;

// --- OpenCode v2.4.2 imperative setup(ctx) contract ---
assert.equal(mod.id, "waypoint");
assert.equal(typeof mod.setup, "function");

const toolHooks = {};
const sessionHooks = {};
const shellHooks = {};
const promptsSent = [];
const queuedEvents = [
  { type: "session.created", location: { directory: "/repo" }, data: { sessionID: "ses-continue" } },
  { type: "session.idle", location: { directory: "/repo" }, data: { sessionID: "ses-continue" } },
  { type: "session.idle", location: { directory: "/repo" }, data: { sessionID: "ses-warn" } },
  { type: "session.idle", location: { directory: "/repo" }, data: { sessionID: "ses-warn-stay" } },
  { type: "session.deleted", location: { directory: "/repo" }, data: { sessionID: "ses-warn" } },
];

const mockV2Ctx = {
  location: { directory: "/repo" },
  tool: { hook: async (name, fn) => { toolHooks[name] = fn; } },
  session: {
    hook: async (name, fn) => { sessionHooks[name] = fn; },
    prompt: async (args) => { promptsSent.push(args); },
  },
  shell: { hook: async (name, fn) => { shellHooks[name] = fn; } },
  event: {
    subscribe: () => ({
      async *[Symbol.asyncIterator]() {
        for (const ev of queuedEvents) yield ev;
      },
    }),
  },
};

await mod.setup(mockV2Ctx);
// Let async event subscriber drain queued events.
await new Promise((r) => setTimeout(r, 50));

// 1. v2 shell.create.before exports OPENCODE=1 and OPENCODE_SESSION_ID
assert.equal(typeof shellHooks["create.before"], "function");
const shellEv = { sessionID: "ses-1", env: {} };
await shellHooks["create.before"](shellEv);
assert.equal(shellEv.env.OPENCODE, "1");
assert.equal(shellEv.env.OPENCODE_SESSION_ID, "ses-1");

// 2. v2 session.prompt intercepts /wp help and throws StopReason
assert.equal(typeof sessionHooks["prompt"], "function");
await assert.rejects(
  () => sessionHooks["prompt"]({ sessionID: "ses-1", prompt: { text: "/wp help", files: [] }, delivery: "steer" }),
  /Waypoint session commands/
);

// 3. v2 tool.execute.before denies blocked tool call
assert.equal(typeof toolHooks["execute.before"], "function");
await assert.rejects(
  () => toolHooks["execute.before"]({ sessionID: "ses-1", tool: "write", input: { filePath: "/repo/forbidden" } }),
  /blocked by guard/
);

// 4. v2 session.idle continuation triggers ctx.session.prompt (5680.4)
assert.equal(promptsSent.length, 1);
assert.equal(promptsSent[0].sessionID, "ses-continue");
assert.match(promptsSent[0].prompt.text, /run wp loop check/);

// 5. v2 session.context receives queued SessionStart + Stop systemMessage warnings (5680.12)
assert.equal(typeof sessionHooks["context"], "function");
const ctxEv = { sessionID: "ses-continue", system: [] };
await sessionHooks["context"](ctxEv);
assert.ok(ctxEv.system.some((s) => JSON.stringify(s).includes("welcome-context")));
const warnEv = { sessionID: "ses-warn-stay", system: [] };
await sessionHooks["context"](warnEv);
assert.ok(warnEv.system.some((s) => JSON.stringify(s).includes("protected diff warning")));

// --- OpenCode 1.x hook-map contract ---
assert.equal(typeof WaypointHooks, "function");
const v1 = await WaypointHooks({ directory: "/repo" });
assert.equal(typeof v1["tool.execute.before"], "function");
assert.equal(typeof v1["tool.execute.after"], "function");
assert.equal(typeof v1["chat.message"], "function");
assert.equal(typeof v1["shell.env"], "function");
await assert.rejects(
  () => v1["tool.execute.before"]({ sessionID: "s1", tool: "write", callID: "c1" }, { args: { filePath: "/repo/forbidden" } }),
  /blocked by guard/
);
const out1 = { output: "ok" };
await v1["tool.execute.after"]({ sessionID: "s1", tool: "bash", callID: "c2", args: {} }, out1);
assert.match(out1.output, /post-note/);
console.log("OPENCODE_RUNTIME_OK");
`
	if err := os.WriteFile(driverPath, []byte(driver), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(nodeBin, driverPath).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OPENCODE_RUNTIME_OK") {
		t.Fatalf("OpenCode plugin runtime test failed: err=%v\n%s", err, out)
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

	// 5680.8: Gemini CLI transcript path is recognized by harnessFileOfPath and never parsed as Claude JSONL.
	gemPath := filepath.Join(t.TempDir(), ".gemini", "tmp", "abc", "chats", "session-1.jsonl")
	if err := os.MkdirAll(filepath.Dir(gemPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gemPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if uf, ok := harnessFileOfPath(gemPath); !ok || uf.Kind != "gemini-cli" {
		t.Errorf("harnessFileOfPath(%q) = (%+v, %v), want kind=gemini-cli", gemPath, uf, ok)
	}
	files, err := discoverTranscripts(t.TempDir(), 0, []string{gemPath})
	if err != nil || len(files) != 0 {
		t.Errorf("discoverTranscripts(gemini only) = (%+v, %v), want empty (not parsed as Claude)", files, err)
	}

	// 5680.15: pastedPromptKey second call returns false; grace expiry drops isPastedPrompt.
	c := &cli{dir: t.TempDir()}
	c.notePastedPrompt("s-p", "WP-1", "pasted body")
	if k, ok := c.pastedPromptKey("s-p", "pasted body"); !ok || k != "WP-1" {
		t.Fatalf("first pastedPromptKey = (%q, %v)", k, ok)
	}
	if _, ok := c.pastedPromptKey("s-p", "pasted body"); ok {
		t.Errorf("second pastedPromptKey must return false")
	}
	_ = c.updateState(func(s *State) {
		s.Pasted["s-p"].UsedAt = time.Now().Add(-pastedUsedGrace - time.Second)
	})
	if c.isPastedPrompt("s-p", "pasted body") {
		t.Errorf("isPastedPrompt must return false after pastedUsedGrace expires")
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
	if !c2.isRunnerMessage("any-session", "stage revision prompt") {
		t.Errorf("isRunnerMessage failed to match T3-only message via T3CODE_THREAD_ID")
	}
	if !c2.takeRunnerMessage("any-session", "stage revision prompt") {
		t.Errorf("takeRunnerMessage failed to match T3-only message via T3CODE_THREAD_ID")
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
}
