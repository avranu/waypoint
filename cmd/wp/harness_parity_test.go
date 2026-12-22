package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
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
	cleanEnv := humanExeEnv(os.Environ())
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

	// Verify real HTTP RequirePersonDirect succeeds under the exact clean env
	// that /wp exe supplies (no agent env vars, WAYPOINT_AGENT=human).
	t.Setenv("ANTIGRAVITY_AGENT", "")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")
	t.Setenv("CLAUDECODE", "")
	t.Setenv("WAYPOINT_AGENT", "human")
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

	// 4. OpenCode generated waypoint.js passes real JS syntax check (node --check) when node is present.
	if nodeBin, err := exec.LookPath("node"); err == nil {
		oc := harness.ByName("opencode")
		pluginPath := filepath.Join(t.TempDir(), "waypoint.js")
		if _, err := oc.Install(pluginPath, harness.InstallOpts{Exe: "/opt/wp"}); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(nodeBin, "--check", pluginPath)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("node --check on generated opencode waypoint.js failed: %v\n%s", err, out)
		}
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
