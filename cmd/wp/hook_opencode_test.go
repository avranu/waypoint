//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// writeFakeClassifier creates a python3 classifier script speaking the
// Antigravity PreToolUse wire (or Claude hookSpecificOutput wire when
// FAKE_CLASSIFIER_WIRE=claude) and wires WP_PERMISSION_CLASSIFIER to it.
func writeFakeClassifier(t *testing.T, decision string) string {
	t.Helper()
	script := `import json, os, sys
payload = json.load(sys.stdin)
tc = payload.get("toolCall") or {}
if payload.get("hookEventName") != "PreToolUse":
    sys.exit(3)
name = tc.get("name") or ""
args = tc.get("args") or {}
expect_tool = os.environ.get("FAKE_CLASSIFIER_EXPECT_TOOL", "")
if expect_tool and name != expect_tool:
    sys.exit(4)
decision = os.environ.get("FAKE_CLASSIFIER_DECISION", "auto_approve")
reason = os.environ.get("FAKE_CLASSIFIER_REASON", "classifier says no")
if os.environ.get("FAKE_CLASSIFIER_WIRE") == "claude":
    print(json.dumps({"hookSpecificOutput": {"permissionDecision": decision, "permissionDecisionReason": reason}}))
else:
    print(json.dumps({"decision": decision, "reason": reason}))
`
	path := filepath.Join(t.TempDir(), "fake_classifier.py")
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_CLASSIFIER_DECISION", decision)
	t.Setenv("FAKE_CLASSIFIER_WIRE", "")
	t.Setenv("FAKE_CLASSIFIER_EXPECT_TOOL", "")
	t.Setenv("WP_PERMISSION_CLASSIFIER", path)
	return path
}

func permissionPayload(sessionID, cwd string, extra map[string]any) map[string]any {
	p := map[string]any{
		"session_id":           sessionID,
		"cwd":                  cwd,
		"hook_event_name":      "PermissionEvaluate",
		"tool_use_id":          "call-oc-1",
		"permission_action":    "bash",
		"permission_resources": []string{"git status --short"},
		"permission_effect":    "ask",
		"tool_name":            "bash",
		"tool_input":           map[string]any{"command": "git status --short"},
		"from_cache":           true,
	}
	for k, v := range extra {
		p[k] = v
	}
	return p
}

func TestOpenCodePermissionClassifierBridge(t *testing.T) {
	interactiveSession(t)
	newC := func() *cli {
		c, err := newCLI(io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	cwd := t.TempDir()
	const sess = "ses-oc-perm-1"

	// 1. Antigravity "auto_approve" -> allow without prompting.
	writeFakeClassifier(t, "auto_approve")
	t.Setenv("FAKE_CLASSIFIER_EXPECT_TOOL", "run_command")
	out := runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, nil), false)
	if !strings.Contains(out, `"decision":"allow"`) {
		t.Fatalf("classifier auto_approve = %s, want allow", out)
	}

	// 2. CRITICAL: Antigravity top-level "allow" means pass-through / defer to
	// human confirmation and MUST map to "ask", NEVER silent auto-approval.
	writeFakeClassifier(t, "allow")
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, map[string]any{"permission_effect": "allow"}), false)
	if !strings.Contains(out, `"decision":"ask"`) {
		t.Fatalf("Antigravity pass-through allow = %s, want ask (never silent allow)", out)
	}

	// 3. Claude hookSpecificOutput permissionDecision:"allow" maps to auto_approve -> allow,
	// and "deny" maps to deny with reason.
	writeFakeClassifier(t, "allow")
	t.Setenv("FAKE_CLASSIFIER_WIRE", "claude")
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, nil), false)
	if !strings.Contains(out, `"decision":"allow"`) {
		t.Fatalf("Claude wire allow = %s, want allow", out)
	}
	t.Setenv("FAKE_CLASSIFIER_DECISION", "deny")
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, nil), false)
	if !strings.Contains(out, `"decision":"deny"`) || !strings.Contains(out, "classifier says no") {
		t.Fatalf("Claude wire deny = %s, want deny with reason", out)
	}

	// 4. Antigravity classifier deny blocks with reason (even if wp_decision was allow).
	writeFakeClassifier(t, "deny")
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, map[string]any{"wp_decision": "allow"}), false)
	if !strings.Contains(out, `"decision":"deny"`) || !strings.Contains(out, "classifier says no") {
		t.Fatalf("classifier-denied permission = %s, want deny with reason", out)
	}

	// 5. Healthy classifier pass-through honors Waypoint's explicit verified permit
	// (WP-1137 picture read), matching Antigravity's dual-hook semantics.
	writeFakeClassifier(t, "allow")
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, map[string]any{"wp_decision": "allow"}), false)
	if !strings.Contains(out, `"decision":"allow"`) {
		t.Fatalf("healthy classifier pass-through with wp_decision allow = %s, want allow", out)
	}

	// 6. Configured-but-failing classifier ALWAYS asks, even on a cached wp_decision allow.
	t.Setenv("WP_PERMISSION_CLASSIFIER", filepath.Join(t.TempDir(), "missing.py"))
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, nil), false)
	if !strings.Contains(out, `"decision":"ask"`) {
		t.Fatalf("classifier failure = %s, want ask", out)
	}
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, map[string]any{"wp_decision": "allow"}), false)
	if !strings.Contains(out, `"decision":"ask"`) {
		t.Fatalf("classifier failure with wp allow = %s, want ask", out)
	}

	// 7. A pending Waypoint ask is never overridden into allow by the classifier.
	writeFakeClassifier(t, "auto_approve")
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, map[string]any{"wp_decision": "ask"}), false)
	if !strings.Contains(out, `"decision":"ask"`) {
		t.Fatalf("wp ask with approving classifier = %s, want ask", out)
	}

	// 8. Waypoint's cached deny always blocks without consulting the classifier.
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, map[string]any{"wp_decision": "deny"}), false)
	if !strings.Contains(out, `"decision":"deny"`) {
		t.Fatalf("wp deny with approving classifier = %s, want deny", out)
	}

	// 9. No classifier configured: preserve OpenCode's own ev.effect by returning {}
	// (NOT forcing "ask", which would break OPENCODE_PERMISSION runner jobs and user rules),
	// unless Waypoint explicitly allowed or denied.
	t.Setenv("WP_PERMISSION_CLASSIFIER", "")
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, map[string]any{"permission_effect": "allow"}), false)
	if strings.TrimSpace(out) != "{}" {
		t.Fatalf("no classifier = %s, want {} (preserve OpenCode effect)", out)
	}
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, map[string]any{"wp_decision": "allow"}), false)
	if !strings.Contains(out, `"decision":"allow"`) {
		t.Fatalf("wp-allowed permission = %s, want allow", out)
	}
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, map[string]any{"wp_decision": "deny"}), false)
	if !strings.Contains(out, `"decision":"deny"`) {
		t.Fatalf("wp-denied permission = %s, want deny", out)
	}

	// 10. Read-only runner jobs (both WAYPOINT_RUNNER_READ_ONLY and WAYPOINT_RUNNER_READ_JOB)
	// deny mutating/shell tools even when a classifier would allow, while allowing readJobTools.
	writeFakeClassifier(t, "auto_approve")
	for _, envKey := range []string{runnerReadOnlyEnv, runnerReadJobEnv} {
		t.Run("read-only-"+envKey, func(t *testing.T) {
			t.Setenv(envKey, "1")
			out := runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, nil), false)
			if !strings.Contains(out, `"decision":"deny"`) {
				t.Fatalf("%s bash permission = %s, want deny", envKey, out)
			}
			readPayload := map[string]any{
				"session_id":           sess,
				"cwd":                  cwd,
				"hook_event_name":      "PermissionEvaluate",
				"tool_use_id":          "call-oc-read",
				"permission_action":    "read",
				"permission_resources": []string{filepath.Join(cwd, "README.md")},
				"permission_effect":    "ask",
				"tool_name":            "read",
				"tool_input":           map[string]any{"filePath": filepath.Join(cwd, "README.md")},
				"from_cache":           true,
			}
			outRead := runHarnessHook(t, newC(), "opencode", harness.KindPermission, readPayload, false)
			if !strings.Contains(outRead, `"decision":"allow"`) {
				t.Fatalf("%s read permission = %s, want allow", envKey, outRead)
			}
		})
	}
}

func TestOpenCodePermissionCacheMissGuardAndFailSafe(t *testing.T) {
	interactiveSession(t)
	newC := func() *cli {
		c, err := newCLI(io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	cwd := t.TempDir()
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "1")
	writeFakeClassifier(t, "auto_approve")

	// 1. Cache miss (from_cache: false) MUST still run Waypoint's own guard
	// and deny `pgrep -f waypoint` even though the classifier would auto_approve.
	missGuard := map[string]any{
		"session_id":           "ses-oc-miss-1",
		"cwd":                  cwd,
		"hook_event_name":      "PermissionEvaluate",
		"tool_use_id":          "call-miss-1",
		"permission_action":    "bash",
		"permission_resources": []string{"pgrep -f waypoint"},
		"permission_effect":    "allow",
		"from_cache":           false,
	}
	out := runHarnessHook(t, newC(), "opencode", harness.KindPermission, missGuard, false)
	if !strings.Contains(out, `"decision":"deny"`) {
		t.Fatalf("cache-miss guard refusal = %s, want deny", out)
	}

	// 2. Cache-miss write and edit carry only paths (no body/diff) -> MUST fail
	// safe to "ask" rather than asking the classifier to approve unseen changes.
	for _, action := range []string{"write", "edit"} {
		missFile := map[string]any{
			"session_id":           "ses-oc-miss-2",
			"cwd":                  cwd,
			"hook_event_name":      "PermissionEvaluate",
			"tool_use_id":          "call-miss-" + action,
			"permission_action":    action,
			"permission_resources": []string{filepath.Join(cwd, "main.go")},
			"permission_effect":    "allow",
			"from_cache":           false,
		}
		out := runHarnessHook(t, newC(), "opencode", harness.KindPermission, missFile, false)
		if !strings.Contains(out, `"decision":"ask"`) {
			t.Fatalf("cache-miss %s without content = %s, want ask", action, out)
		}
	}

	// 3. Cached write WITH explicit content (even empty string) succeeds via write_to_file.
	t.Setenv("FAKE_CLASSIFIER_EXPECT_TOOL", "write_to_file")
	cachedWrite := map[string]any{
		"session_id":           "ses-oc-write-ok",
		"cwd":                  cwd,
		"hook_event_name":      "PermissionEvaluate",
		"tool_use_id":          "call-w-1",
		"permission_action":    "write",
		"permission_resources": []string{filepath.Join(cwd, "empty.txt")},
		"permission_effect":    "ask",
		"tool_name":            "write",
		"tool_input":           map[string]any{"filePath": filepath.Join(cwd, "empty.txt"), "content": ""},
		"from_cache":           true,
	}
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, cachedWrite, false)
	if !strings.Contains(out, `"decision":"allow"`) {
		t.Fatalf("cached write with content = %s, want allow", out)
	}

	// 4. Unknown / MCP permission action fails safe to "ask".
	t.Setenv("FAKE_CLASSIFIER_EXPECT_TOOL", "")
	unknownPerm := map[string]any{
		"session_id":           "ses-oc-unknown",
		"cwd":                  cwd,
		"hook_event_name":      "PermissionEvaluate",
		"tool_use_id":          "call-u-1",
		"permission_action":    "mcp_custom_action",
		"permission_resources": []string{"anything"},
		"permission_effect":    "allow",
		"from_cache":           false,
	}
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, unknownPerm, false)
	if !strings.Contains(out, `"decision":"ask"`) {
		t.Fatalf("unknown permission action = %s, want ask", out)
	}

	// 5. Malformed multi-edit entry fails safe to "ask" (never synthesizes missing edit fields).
	malformedEdit := map[string]any{
		"session_id":        "ses-oc-badedit",
		"cwd":               cwd,
		"hook_event_name":   "PermissionEvaluate",
		"tool_use_id":       "call-e-1",
		"permission_action": "edit",
		"permission_effect": "allow",
		"tool_name":         "multiedit",
		"tool_input": map[string]any{
			"filePath": filepath.Join(cwd, "a.go"),
			"edits":    []any{map[string]any{"oldString": "a", "newString": "b"}, map[string]any{"oldString": "c"}},
		},
		"from_cache": true,
	}
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, malformedEdit, false)
	if !strings.Contains(out, `"decision":"ask"`) {
		t.Fatalf("malformed multiedit = %s, want ask", out)
	}

	// 6. external_directory / doom_loop raised on a cached bash/read call MUST
	// NOT be silently approved as the underlying tool; it must fail safe to "ask".
	t.Setenv("FAKE_CLASSIFIER_EXPECT_TOOL", "")
	for _, action := range []string{"external_directory", "doom_loop"} {
		extPerm := map[string]any{
			"session_id":           "ses-oc-ext-" + action,
			"cwd":                  cwd,
			"hook_event_name":      "PermissionEvaluate",
			"tool_use_id":          "call-ext-" + action,
			"permission_action":    action,
			"permission_resources": []string{"/etc"},
			"permission_effect":    "allow",
			"tool_name":            "read",
			"tool_input":           map[string]any{"filePath": "/etc/hosts"},
			"from_cache":           true,
			"wp_decision":          "allow",
		}
		out := runHarnessHook(t, newC(), "opencode", harness.KindPermission, extPerm, false)
		if !strings.Contains(out, `"decision":"ask"`) {
			t.Fatalf("%s permission over cached read = %s, want ask", action, out)
		}
	}

	// 7. webfetch translates to read_url_content (never read_file).
	t.Setenv("FAKE_CLASSIFIER_EXPECT_TOOL", "read_url_content")
	webFetchPerm := map[string]any{
		"session_id":           "ses-oc-web",
		"cwd":                  cwd,
		"hook_event_name":      "PermissionEvaluate",
		"tool_use_id":          "call-web-1",
		"permission_action":    "webfetch",
		"permission_resources": []string{"https://example.com/docs"},
		"permission_effect":    "ask",
		"from_cache":           false,
	}
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, webFetchPerm, false)
	if !strings.Contains(out, `"decision":"allow"`) {
		t.Fatalf("webfetch permission = %s, want allow via read_url_content", out)
	}
}

func TestEvalPermissionClassifierConcurrentMultiTarget(t *testing.T) {
	oldExec := classifierExecFn
	t.Cleanup(func() { classifierExecFn = oldExec })

	// 1. Multi-resource permission where the second target denies MUST deny the whole request
	// (proves resources[1:] are never silently dropped).
	var seen atomic.Int32
	classifierExecFn = func(ctx context.Context, _ string, payload []byte) (classifierReply, bool) {
		seen.Add(1)
		var p classifierPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			t.Errorf("unmarshal payload: %v", err)
			return classifierReply{}, false
		}
		if cmd, _ := p.ToolCall.Args["CommandLine"].(string); strings.Contains(cmd, "rm -rf") {
			return classifierReply{Decision: "deny", Reason: "dangerous rm"}, true
		}
		return classifierReply{Decision: "auto_approve"}, true
	}

	ev, err := harness.ByName("opencode").Decode([]byte(`{
		"session_id": "ses-multi", "cwd": "/work", "hook_event_name": "PermissionEvaluate",
		"permission_action": "bash", "permission_resources": ["git status", "rm -rf /"], "from_cache": false
	}`))
	if err != nil {
		t.Fatal(err)
	}
	calls := canonicalClassifierCalls(ev)
	if len(calls) != 2 {
		t.Fatalf("expected 2 calls for 2 commands, got %d: %+v", len(calls), calls)
	}
	dec, reason, failed := evalPermissionClassifier(context.Background(), "/fake.py", "ses-multi", "/work", "c1", calls)
	if dec != "deny" || reason != "dangerous rm" || failed {
		t.Fatalf("multi-target deny = (%q, %q, %v), want (deny, dangerous rm, false)", dec, reason, failed)
	}

	// 2. If one target returns pass-through "allow" and another "auto_approve", whole request asks.
	classifierExecFn = func(ctx context.Context, _ string, payload []byte) (classifierReply, bool) {
		var p classifierPayload
		_ = json.Unmarshal(payload, &p)
		if p.ToolCall.Args["Path"] == "/etc/shadow" {
			return classifierReply{Decision: "allow"}, true // Antigravity pass-through -> ask
		}
		return classifierReply{Decision: "auto_approve"}, true
	}
	evRead, err := harness.ByName("opencode").Decode([]byte(`{
		"session_id": "ses-multi-r", "cwd": "/work", "hook_event_name": "PermissionEvaluate",
		"permission_action": "read", "permission_resources": ["/work/a.go", "/etc/shadow"], "from_cache": false
	}`))
	if err != nil {
		t.Fatal(err)
	}
	callsRead := canonicalClassifierCalls(evRead)
	if len(callsRead) != 2 {
		t.Fatalf("expected 2 read calls, got %d", len(callsRead))
	}
	dec, _, failed = evalPermissionClassifier(context.Background(), "/fake.py", "ses-multi-r", "/work", "c2", callsRead)
	if dec != "ask" || failed {
		t.Fatalf("mixed auto_approve + pass-through = (%q, failed=%v), want (ask, false)", dec, failed)
	}
}

func TestKindPermissionUnreadableFailClosed(t *testing.T) {
	interactiveSession(t)
	adapter := harness.ByName("opencode")
	newC := func() *cli {
		c, err := newCLI(io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	// Interactive invalid JSON -> explicit "ask" (never {} that could leave ev.effect="allow").
	var out bytes.Buffer
	hookRun(newC(), adapter, harness.KindPermission, strings.NewReader("{bad json"), &out, false)
	if !strings.Contains(out.String(), `"decision":"ask"`) {
		t.Fatalf("interactive invalid JSON KindPermission = %s, want decision:ask", out.String())
	}

	// Read-only runner job (WAYPOINT_RUNNER_READ_JOB=1) invalid JSON -> "deny".
	t.Run("read-job-invalid-json", func(t *testing.T) {
		t.Setenv(runnerReadJobEnv, "1")
		var roOut bytes.Buffer
		hookRun(newC(), adapter, harness.KindPermission, strings.NewReader("{bad json"), &roOut, false)
		if !strings.Contains(roOut.String(), `"decision":"deny"`) {
			t.Fatalf("read-job invalid JSON KindPermission = %s, want decision:deny", roOut.String())
		}
	})
}

func TestCrossHarnessPreToolClassifierParity(t *testing.T) {
	interactiveSession(t)
	newC := func() *cli {
		c, err := newCLI(io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	cwd := t.TempDir()
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "1")

	// Codex PreToolUse with classifier auto_approve -> permissionDecision:"allow";
	// Antigravity pass-through "allow" -> empty (falls back to prompt);
	// classifier deny -> permissionDecision:"deny".
	writeFakeClassifier(t, "auto_approve")
	codexPayload := map[string]any{
		"session_id":      "ses-codex-cls",
		"cwd":             cwd,
		"hook_event_name": "PreToolUse",
		"tool_name":       "shell",
		"tool_use_id":     "call-cx-1",
		"tool_input":      map[string]any{"command": "git status"},
	}
	out := runHarnessHook(t, newC(), "codex", harness.KindPreTool, codexPayload, false)
	if !strings.Contains(out, `"permissionDecision":"allow"`) {
		t.Fatalf("codex classifier auto_approve = %s, want permissionDecision:allow", out)
	}
	writeFakeClassifier(t, "allow") // Antigravity pass-through -> ask (no auto-allow)
	out = runHarnessHook(t, newC(), "codex", harness.KindPreTool, codexPayload, false)
	if strings.Contains(out, `"permissionDecision":"allow"`) {
		t.Fatalf("codex Antigravity pass-through allow = %s, must NOT auto-allow", out)
	}
	writeFakeClassifier(t, "deny")
	out = runHarnessHook(t, newC(), "codex", harness.KindPreTool, codexPayload, false)
	if !strings.Contains(out, `"permissionDecision":"deny"`) || !strings.Contains(out, "classifier says no") {
		t.Fatalf("codex classifier deny = %s, want deny with reason", out)
	}

	// Gemini CLI BeforeTool with classifier auto_approve -> decision:"allow", deny -> decision:"deny".
	writeFakeClassifier(t, "auto_approve")
	geminiPayload := map[string]any{
		"session_id":      "ses-gem-cls",
		"cwd":             cwd,
		"hook_event_name": "BeforeTool",
		"tool_name":       "run_shell_command",
		"tool_use_id":     "call-gm-1",
		"tool_input":      map[string]any{"command": "git status"},
	}
	out = runHarnessHook(t, newC(), "gemini-cli", harness.KindPreTool, geminiPayload, false)
	if !strings.Contains(out, `"decision":"allow"`) {
		t.Fatalf("gemini classifier auto_approve = %s, want decision:allow", out)
	}
	writeFakeClassifier(t, "deny")
	out = runHarnessHook(t, newC(), "gemini-cli", harness.KindPreTool, geminiPayload, false)
	if !strings.Contains(out, `"decision":"deny"`) {
		t.Fatalf("gemini classifier deny = %s, want decision:deny", out)
	}

	// Invariant from cmd/wp/read_pictures.go: WAYPOINT_RUNNER_READ_JOB=1 must NOT
	// block Codex PreToolUse shell reads (only WAYPOINT_RUNNER_READ_ONLY does).
	t.Setenv("WP_PERMISSION_CLASSIFIER", "")
	t.Setenv(runnerReadJobEnv, "1")
	out = runHarnessHook(t, newC(), "codex", harness.KindPreTool, codexPayload, false)
	if strings.Contains(out, `"permissionDecision":"deny"`) {
		t.Fatalf("codex PreToolUse under WAYPOINT_RUNNER_READ_JOB = %s, must not deny", out)
	}
}

func TestOpenCodePreToolGuardDenyAndPostToolDeferredFlush(t *testing.T) {
	interactiveSession(t)
	_ = newEnv(t)
	newC := func() *cli {
		c, err := newCLI(io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "1")
	cwd := t.TempDir()

	// 1. PreToolUse guard refusal denies pgrep-self through OpenCode adapter.
	out := runHarnessHook(t, newC(), "opencode", harness.KindPreTool, map[string]any{
		"session_id":      "ses-oc-guard-1",
		"cwd":             cwd,
		"hook_event_name": "PreToolUse",
		"tool_name":       "bash",
		"tool_use_id":     "call-oc-guard",
		"tool_input":      map[string]any{"command": "pgrep -f waypoint"},
	}, false)
	if !strings.Contains(out, `"decision":"deny"`) {
		t.Fatalf("opencode PreToolUse guard refusal = %s, want deny", out)
	}

	// 2. PostToolContext=true flushes deferred notes on PostToolUse instead of dropping them.
	c := newC()
	c.addDeferredHookNote("ses-oc-defer-1", "deferred protected-diff reminder")
	outPost := runHarnessHook(t, c, "opencode", harness.KindPostTool, map[string]any{
		"session_id":      "ses-oc-defer-1",
		"cwd":             cwd,
		"hook_event_name": "PostToolUse",
		"tool_name":       "read",
		"tool_use_id":     "call-oc-read-1",
		"tool_input":      map[string]any{"filePath": filepath.Join(cwd, "a.go")},
		"tool_response":   "ok",
	}, false)
	if !strings.Contains(outPost, "deferred protected-diff reminder") {
		t.Fatalf("opencode PostToolUse did not flush deferred note: %s", outPost)
	}
}

func TestOpenCodePluginNodeRuntimeBehavior(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	oldVer := harness.OpenCodeVersionFn
	harness.OpenCodeVersionFn = func() string { return "opencode v2.6.7" }
	t.Cleanup(func() { harness.OpenCodeVersionFn = oldVer })

	dir := t.TempDir()
	logPath := filepath.Join(dir, "hook_calls.jsonl")
	stubWP := filepath.Join(dir, "fake-wp.sh")
	stubScript := `#!/bin/sh
kind=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--kind" ]; then
    shift
    kind="$1"
  fi
  shift
done
body=$(cat)
printf '%s\t%s\n' "$kind" "$body" >> "` + logPath + `"
case "$FAKE_WP_MODE" in
  crash) exit 1 ;;
  empty) exit 0 ;;
  stop-pre)
    if [ "$kind" = "pre-tool" ]; then
      printf '{"stop":true,"stopReason":"quota exceeded"}\n'
      exit 0
    fi
    ;;
  allow-perm)
    if [ "$kind" = "permission" ]; then
      printf '{"decision":"allow"}\n'
      exit 0
    fi
    ;;
  noop)
    printf '{}\n'
    exit 0
    ;;
esac
printf '{}\n'
`
	if err := os.WriteFile(stubWP, []byte(stubScript), 0o700); err != nil {
		t.Fatal(err)
	}
	pluginPath := filepath.Join(dir, "plugins", "waypoint", "index.js")
	if _, err := harness.ByName("opencode").Install(pluginPath, harness.InstallOpts{Exe: stubWP}); err != nil {
		t.Fatal(err)
	}

	driverPath := filepath.Join(dir, "driver.mjs")
	driver := `
import assert from "node:assert/strict";
import { pathToFileURL } from "node:url";

const mod = await import(pathToFileURL(process.env.PLUGIN_PATH).href);
const plugin = mod.default;
assert.equal(plugin.id, "waypoint");

const hooks = {};
const ctx = {
  location: { directory: "/work/repo" },
  shell: { hook: async (name, fn) => { hooks["shell." + name] = fn; return { dispose() {} }; } },
  session: {
    hook: async (name, fn) => { hooks["session." + name] = fn; return { dispose() {} }; },
    get: async () => ({ parentID: "", location: { directory: "/work/repo" } }),
  },
  tool: { hook: async (name, fn) => { hooks["tool." + name] = fn; return { dispose() {} }; } },
  permission: { hook: async (name, fn) => { hooks["permission." + name] = fn; return { dispose() {} }; } },
  event: { subscribe: async () => ({ async *[Symbol.asyncIterator]() {} }) },
};

const dispose = await plugin.setup(ctx);

// 1. execute.before caches call; permission.evaluate sends from_cache:true and applies allow.
process.env.FAKE_WP_MODE = "allow-perm";
process.env.WP_PERMISSION_CLASSIFIER = "/fake/classifier.py";
await hooks["tool.execute.before"]({ sessionID: "s1", id: "c1", tool: "bash", input: { command: "git status" } });
const ev1 = { sessionID: "s1", source: { id: "c1" }, action: "bash", resources: ["git status"], effect: "ask" };
await hooks["permission.evaluate"](ev1);
assert.equal(ev1.effect, "allow");

// 2. Crash in --auto (effect:"allow") with classifier configured MUST fail safe to "ask".
process.env.FAKE_WP_MODE = "crash";
const ev2 = { sessionID: "s1", source: { id: "c-miss" }, action: "bash", resources: ["rm -rf /"], effect: "allow" };
await hooks["permission.evaluate"](ev2);
assert.equal(ev2.effect, "ask");

// 3. Empty stdout in --auto with classifier configured MUST also fail safe to "ask".
process.env.FAKE_WP_MODE = "empty";
const ev3 = { sessionID: "s1", source: { id: "c-miss-2" }, action: "bash", resources: ["ls"], effect: "allow" };
await hooks["permission.evaluate"](ev3);
assert.equal(ev3.effect, "ask");

// 4. Without classifier, noop {} preserves ev.effect="allow" (runner jobs / user rules).
process.env.FAKE_WP_MODE = "noop";
process.env.WP_PERMISSION_CLASSIFIER = "";
const ev4 = { sessionID: "s1", source: { id: "c-miss-3" }, action: "bash", resources: ["ls"], effect: "allow" };
await hooks["permission.evaluate"](ev4);
assert.equal(ev4.effect, "allow");

// 5. execute.before enforces rep.stop (StopTurn) by throwing.
process.env.FAKE_WP_MODE = "stop-pre";
await assert.rejects(
  () => hooks["tool.execute.before"]({ sessionID: "s1", id: "c-stop", tool: "bash", input: { command: "echo hi" } }),
  /quota exceeded/
);

// 6. Read-only failClosed on pre-tool checks WAYPOINT_RUNNER_READ_ONLY only, NOT WAYPOINT_RUNNER_READ_JOB.
process.env.FAKE_WP_MODE = "crash";
process.env.WAYPOINT_RUNNER_READ_JOB = "1";
delete process.env.WAYPOINT_RUNNER_READ_ONLY;
await hooks["tool.execute.before"]({ sessionID: "s1", id: "c-rj", tool: "bash", input: { command: "ls" } });
const evRJ = { sessionID: "s1", source: { id: "c-rj" }, action: "bash", resources: ["ls"], effect: "allow" };
await hooks["permission.evaluate"](evRJ);
assert.equal(evRJ.effect, "deny");

// 7. User prompt text is NOT leaked into subsequent pre-tool / permission payloads.
delete process.env.WAYPOINT_RUNNER_READ_JOB;
process.env.FAKE_WP_MODE = "noop";
await hooks["session.prompt"]({ sessionID: "s1", prompt: { text: "SUPER_SECRET_USER_PROMPT" } });
await hooks["tool.execute.before"]({ sessionID: "s1", id: "c-priv", tool: "bash", input: { command: "echo ok" } });

await dispose();
console.log("OK");
`
	if err := os.WriteFile(driverPath, []byte(driver), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, nodeBin, driverPath) // #nosec G204 -- test runner invoking node on test temp file
	cmd.Env = append(os.Environ(), "PLUGIN_PATH="+pluginPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node plugin driver failed (%v):\n%s", err, out)
	}
	if !strings.Contains(string(out), "OK") {
		t.Fatalf("node plugin driver output = %s", out)
	}

	// Verify logged payloads: from_cache true on hit, false on miss, and no secret prompt leak on pre-tool.
	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logStr := string(rawLog)
	if !strings.Contains(logStr, `"from_cache":true`) || !strings.Contains(logStr, `"from_cache":false`) {
		t.Fatalf("expected both from_cache true and false in plugin payloads:\n%s", logStr)
	}
	for _, line := range strings.Split(strings.TrimSpace(logStr), "\n") {
		kind, body, _ := strings.Cut(line, "\t")
		if kind == "pre-tool" && strings.Contains(body, "SUPER_SECRET_USER_PROMPT") {
			t.Fatalf("raw user prompt leaked into pre-tool payload: %s", body)
		}
	}
}

func TestCrossHarnessNativeSearchChainNudge(t *testing.T) {
	interactiveSession(t)
	_ = newEnv(t)
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "1")

	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	newC := func() *cli {
		c, err := newCLI(io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	// 1. OpenCode: grep + glob + read + read + grep defers search-chain nudge to PostToolUse.
	t.Run("opencode", func(t *testing.T) {
		c := newC()
		const sess = "ses-oc-chain-1"
		steps := []struct {
			tool  string
			input map[string]any
		}{
			{"grep", map[string]any{"pattern": "MergeReady", "path": repo}},
			{"glob", map[string]any{"pattern": "**/*.go", "path": repo}},
			{"read", map[string]any{"filePath": filepath.Join(repo, "a.go")}},
			{"read", map[string]any{"filePath": filepath.Join(repo, "b.go")}},
			{"grep", map[string]any{"pattern": "claimFor"}},
		}
		for i, st := range steps {
			pre := runHarnessHook(t, c, "opencode", harness.KindPreTool, map[string]any{
				"session_id":      sess,
				"cwd":             repo,
				"hook_event_name": "PreToolUse",
				"tool_name":       st.tool,
				"tool_use_id":     "call-oc-" + st.tool,
				"tool_input":      st.input,
			}, false)
			if strings.Contains(pre, `"decision":"deny"`) {
				t.Fatalf("opencode step %d denied unexpectedly: %s", i+1, pre)
			}
			post := runHarnessHook(t, c, "opencode", harness.KindPostTool, map[string]any{
				"session_id":      sess,
				"cwd":             repo,
				"hook_event_name": "PostToolUse",
				"tool_name":       st.tool,
				"tool_use_id":     "call-oc-" + st.tool,
				"tool_input":      st.input,
				"tool_response":   "ok",
			}, false)
			if i < 4 && strings.Contains(post, "wp code find") {
				t.Fatalf("opencode step %d nudged early: %s", i+1, post)
			}
			if i == 4 && !strings.Contains(post, "wp code find") {
				t.Fatalf("opencode 5th step PostToolUse missing search-chain nudge: %s", post)
			}
		}

		// Suppress after `wp code find` in a separate session.
		const sessWP = "ses-oc-chain-wp"
		_ = runHarnessHook(t, c, "opencode", harness.KindPreTool, map[string]any{
			"session_id":      sessWP,
			"cwd":             repo,
			"hook_event_name": "PreToolUse",
			"tool_name":       "bash",
			"tool_use_id":     "call-oc-wp",
			"tool_input":      map[string]any{"command": "wp code find MergeReady"},
		}, false)
		for _, st := range steps {
			_ = runHarnessHook(t, c, "opencode", harness.KindPreTool, map[string]any{
				"session_id":      sessWP,
				"cwd":             repo,
				"hook_event_name": "PreToolUse",
				"tool_name":       st.tool,
				"tool_use_id":     "call-oc-wp-" + st.tool,
				"tool_input":      st.input,
			}, false)
			post := runHarnessHook(t, c, "opencode", harness.KindPostTool, map[string]any{
				"session_id":      sessWP,
				"cwd":             repo,
				"hook_event_name": "PostToolUse",
				"tool_name":       st.tool,
				"tool_use_id":     "call-oc-wp-" + st.tool,
				"tool_input":      st.input,
				"tool_response":   "ok",
			}, false)
			if strings.Contains(post, "wp code find") {
				t.Fatalf("opencode nudged after wp code on %s: %s", st.tool, post)
			}
		}
	})

	// 2. Antigravity: grep_search + find_by_name + read_file + read_file + grep_search
	// defers search-chain nudge to PreInvocation; bare list_dir calls do not trigger it.
	t.Run("antigravity", func(t *testing.T) {
		c := newC()
		const conv = "conv-agy-chain-1"
		steps := []struct {
			name string
			args map[string]any
		}{
			{"grep_search", map[string]any{"Query": "MergeReady", "SearchPath": repo}},
			{"find_by_name", map[string]any{"SearchDirectory": repo, "Pattern": "*merge*"}},
			{"read_file", map[string]any{"Path": filepath.Join(repo, "a.go")}},
			{"read_file", map[string]any{"Path": filepath.Join(repo, "b.go")}},
			{"grep_search", map[string]any{"Query": "claimFor", "SearchPath": repo}},
		}
		for i, st := range steps {
			pre := runHarnessHook(t, c, "antigravity", harness.KindPreTool, map[string]any{
				"conversationId": conv,
				"workspacePaths": []string{repo},
				"hookEventName":  "PreToolUse",
				"toolCall":       map[string]any{"id": "tc", "name": st.name, "args": st.args},
			}, false)
			if strings.Contains(pre, `"decision":"deny"`) {
				t.Fatalf("antigravity step %d denied unexpectedly: %s", i+1, pre)
			}
		}
		inv := runHarnessHook(t, c, "antigravity", harness.KindPreInvocation, map[string]any{
			"conversationId": conv,
			"workspacePaths": []string{repo},
			"hookEventName":  "PreInvocation",
			"invocationNum":  2,
		}, false)
		if !strings.Contains(inv, "wp code find") {
			t.Fatalf("antigravity PreInvocation missing deferred search-chain nudge: %s", inv)
		}

		// Bare list_dir calls must not count as searches or trigger the search-chain nudge.
		const convList = "conv-agy-listdir-only"
		listSteps := []struct {
			name string
			args map[string]any
		}{
			{"list_dir", map[string]any{"DirectoryPath": repo}},
			{"list_dir", map[string]any{"DirectoryPath": filepath.Join(repo, "sub")}},
			{"read_file", map[string]any{"Path": filepath.Join(repo, "a.go")}},
			{"read_file", map[string]any{"Path": filepath.Join(repo, "b.go")}},
			{"read_file", map[string]any{"Path": filepath.Join(repo, "c.go")}},
		}
		for _, st := range listSteps {
			_ = runHarnessHook(t, c, "antigravity", harness.KindPreTool, map[string]any{
				"conversationId": convList,
				"workspacePaths": []string{repo},
				"hookEventName":  "PreToolUse",
				"toolCall":       map[string]any{"id": "tc", "name": st.name, "args": st.args},
			}, false)
		}
		invList := runHarnessHook(t, c, "antigravity", harness.KindPreInvocation, map[string]any{
			"conversationId": convList,
			"workspacePaths": []string{repo},
			"hookEventName":  "PreInvocation",
			"invocationNum":  2,
		}, false)
		if strings.Contains(invList, "wp code find") {
			t.Fatalf("antigravity bare list_dir calls triggered search-chain nudge: %s", invList)
		}
	})

	// 3. Gemini CLI: grep_search + glob + read_file + read_file + search_file_content
	// defers search-chain nudge from BeforeTool to AfterTool.
	t.Run("gemini-cli", func(t *testing.T) {
		c := newC()
		const sess = "ses-gem-chain-1"
		steps := []struct {
			tool  string
			input map[string]any
		}{
			{"grep_search", map[string]any{"pattern": "MergeReady", "dir_path": repo}},
			{"glob", map[string]any{"pattern": "**/*.go", "dir_path": repo}},
			{"read_file", map[string]any{"file_path": filepath.Join(repo, "a.go")}},
			{"read_file", map[string]any{"file_path": filepath.Join(repo, "b.go")}},
			{"search_file_content", map[string]any{"pattern": "claimFor"}},
		}
		for i, st := range steps {
			pre := runHarnessHook(t, c, "gemini-cli", harness.KindPreTool, map[string]any{
				"session_id":      sess,
				"cwd":             repo,
				"hook_event_name": "BeforeTool",
				"tool_name":       st.tool,
				"tool_use_id":     "call-gm",
				"tool_input":      st.input,
			}, false)
			if strings.Contains(pre, `"decision":"deny"`) {
				t.Fatalf("gemini step %d denied unexpectedly: %s", i+1, pre)
			}
			post := runHarnessHook(t, c, "gemini-cli", harness.KindPostTool, map[string]any{
				"session_id":      sess,
				"cwd":             repo,
				"hook_event_name": "AfterTool",
				"tool_name":       st.tool,
				"tool_use_id":     "call-gm",
				"tool_input":      st.input,
				"tool_response":   "ok",
			}, false)
			if i < 4 && strings.Contains(post, "wp code find") {
				t.Fatalf("gemini step %d nudged early: %s", i+1, post)
			}
			if i == 4 && !strings.Contains(post, "wp code find") {
				t.Fatalf("gemini 5th step AfterTool missing search-chain nudge: %s", post)
			}
		}

		// Bare list_directory calls must not count as searches or trigger the search-chain nudge.
		const sessList = "ses-gem-listdir-only"
		listSteps := []struct {
			tool  string
			input map[string]any
		}{
			{"list_directory", map[string]any{"dir_path": repo}},
			{"list_directory", map[string]any{"dir_path": filepath.Join(repo, "sub")}},
			{"read_file", map[string]any{"file_path": filepath.Join(repo, "a.go")}},
			{"read_file", map[string]any{"file_path": filepath.Join(repo, "b.go")}},
			{"read_file", map[string]any{"file_path": filepath.Join(repo, "c.go")}},
		}
		for _, st := range listSteps {
			_ = runHarnessHook(t, c, "gemini-cli", harness.KindPreTool, map[string]any{
				"session_id":      sessList,
				"cwd":             repo,
				"hook_event_name": "BeforeTool",
				"tool_name":       st.tool,
				"tool_use_id":     "call-gm-list",
				"tool_input":      st.input,
			}, false)
			post := runHarnessHook(t, c, "gemini-cli", harness.KindPostTool, map[string]any{
				"session_id":      sessList,
				"cwd":             repo,
				"hook_event_name": "AfterTool",
				"tool_name":       st.tool,
				"tool_use_id":     "call-gm-list",
				"tool_input":      st.input,
				"tool_response":   "ok",
			}, false)
			if strings.Contains(post, "wp code find") {
				t.Fatalf("gemini bare list_directory triggered search-chain nudge on %s: %s", st.tool, post)
			}
		}
	})
}

func TestClassifierGrepGlobCamelCaseAliases(t *testing.T) {
	grepEv := harness.Event{
		ToolName:  harness.ToolGrep,
		Cwd:       "/work/default",
		ToolInput: json.RawMessage(`{"Query":"MergeReady","SearchPath":"/work/target/internal"}`),
	}
	grepCalls := canonicalClassifierCalls(grepEv)
	if len(grepCalls) != 1 || grepCalls[0].Args["SearchPath"] != "/work/target/internal" {
		t.Fatalf("Grep SearchPath = %+v, want /work/target/internal", grepCalls)
	}

	globEv := harness.Event{
		ToolName:  harness.ToolGlob,
		Cwd:       "/work/default",
		ToolInput: json.RawMessage(`{"Pattern":"*.go","SearchDirectory":"/work/target/cmd"}`),
	}
	globCalls := canonicalClassifierCalls(globEv)
	if len(globCalls) != 1 || globCalls[0].Args["SearchDirectory"] != "/work/target/cmd" {
		t.Fatalf("Glob SearchDirectory = %+v, want /work/target/cmd", globCalls)
	}
}
