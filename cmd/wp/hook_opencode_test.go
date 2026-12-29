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

	// 2. Antigravity top-level "allow" means pass-through:
	// - When OpenCode itself asked (permission_effect="ask"), pass-through MUST
	//   stay "ask" (never silent auto-approval).
	// - When OpenCode is in full-access (permission_effect="allow") and a
	//   healthy classifier did not deny, preserve OpenCode's allow ({}) so
	//   routine actions, external_directory reads, and MCP calls are not blocked
	//   on manual approval while classifier denies and failures still enforce.
	writeFakeClassifier(t, "allow")
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, map[string]any{"permission_effect": "ask"}), false)
	if !strings.Contains(out, `"decision":"ask"`) {
		t.Fatalf("Antigravity pass-through allow under ask = %s, want ask (never silent allow)", out)
	}
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, map[string]any{"permission_effect": "allow"}), false)
	if strings.TrimSpace(out) != "{}" {
		t.Fatalf("Antigravity pass-through allow under full-access = %s, want {} (preserve full-access allow)", out)
	}
	extDirPayload := map[string]any{
		"session_id":           sess,
		"cwd":                  cwd,
		"hook_event_name":      "PermissionEvaluate",
		"tool_use_id":          "call-oc-extdir",
		"permission_action":    "external_directory",
		"permission_resources": []string{"/tmp/opencode/*"},
		"permission_effect":    "allow",
		"from_cache":           false,
	}
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, extDirPayload, false)
	if strings.TrimSpace(out) != "{}" {
		t.Fatalf("external_directory under full-access = %s, want {} (preserve full-access allow)", out)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		worktreePayload := map[string]any{
			"session_id":           sess,
			"cwd":                  cwd,
			"hook_event_name":      "PermissionEvaluate",
			"tool_use_id":          "call-oc-worktree",
			"permission_action":    "external_directory",
			"permission_resources": []string{filepath.Join(home, ".t3", "worktrees", "anansi", "*")},
			"permission_effect":    "allow",
			"from_cache":           false,
		}
		out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, worktreePayload, false)
		if strings.TrimSpace(out) != "{}" {
			t.Fatalf(".t3/worktrees external_directory = %s, want {}", out)
		}
		for _, blocked := range []string{
			filepath.Join(home, ".ssh", "*"),
			filepath.Join(home, "Library", "Keychains", "*"),
			filepath.Join(home, "UrbanLens", "*"),
		} {
			blockedPayload := map[string]any{
				"session_id":           sess,
				"cwd":                  cwd,
				"hook_event_name":      "PermissionEvaluate",
				"tool_use_id":          "call-oc-blocked-home",
				"permission_action":    "external_directory",
				"permission_resources": []string{blocked},
				"permission_effect":    "allow",
				"from_cache":           false,
			}
			out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, blockedPayload, false)
			if !strings.Contains(out, `"decision":"ask"`) {
				t.Fatalf("home external_directory %q = %s, want ask (7144.10/26)", blocked, out)
			}
		}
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

	// 8. Explicit classifier "ask" ALWAYS asks, even in OpenCode full-access (permission_effect=allow) (7098.1).
	writeFakeClassifier(t, "ask")
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, map[string]any{"permission_effect": "allow"}), false)
	if !strings.Contains(out, `"decision":"ask"`) {
		t.Fatalf("explicit classifier ask in full-access = %s, want ask", out)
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

	// 8. Full-access preserves allow for t3-code_* / mcp_t3-code_* and cache-miss
	// read-only glob/grep/list, while still asking for sensitive paths.
	t.Setenv("FAKE_CLASSIFIER_EXPECT_TOOL", "")
	for _, action := range []string{"t3-code_delegate_task", "t3-code-task_status", "list", "glob", "grep", "codesearch"} {
		safePerm := map[string]any{
			"session_id":           "ses-oc-safe-" + action,
			"cwd":                  cwd,
			"hook_event_name":      "PermissionEvaluate",
			"tool_use_id":          "call-safe-" + action,
			"permission_action":    action,
			"permission_resources": []string{"/projects/management/anansi"},
			"permission_effect":    "allow",
			"from_cache":           false,
		}
		out := runHarnessHook(t, newC(), "opencode", harness.KindPermission, safePerm, false)
		if strings.Contains(out, `"decision":"ask"`) || strings.Contains(out, `"decision":"deny"`) {
			t.Fatalf("full-access routine scope %s downgraded to %s", action, out)
		}
	}
	// 7144.5: generic t3-code tool_call wrapper MUST inspect tool_input.name and fail closed on destructive/nested/missing tools.
	for _, tc := range []struct {
		name      string
		toolInput any
		wantAsk   bool
	}{
		{"safe-inner", map[string]any{"name": "t3_thread_read", "arguments": map[string]any{"threadId": "abc"}}, false},
		{"safe-prefixed-inner", map[string]any{"name": "mcp_t3-code_read_issue"}, false},
		{"destructive-pr-merge", map[string]any{"name": "pull_request_merge"}, true},
		{"destructive-device-exec", map[string]any{"name": "device_exec"}, true},
		{"destructive-mcp-delete", map[string]any{"name": "t3_mcp_server_delete"}, true},
		{"nested-tool-call", map[string]any{"name": "tool_call"}, true},
		{"missing-input", nil, true},
		{"safe-inner-sensitive-path", map[string]any{"name": "t3_thread_read", "arguments": map[string]any{"path": "/etc/passwd"}}, true},
	} {
		p := map[string]any{
			"session_id":           "ses-oc-toolcall-" + tc.name,
			"cwd":                  cwd,
			"hook_event_name":      "PermissionEvaluate",
			"tool_use_id":          "call-tc-" + tc.name,
			"permission_action":    "mcp_t3-code_tool_call",
			"permission_resources": []string{"*"},
			"permission_effect":    "allow",
			"from_cache":           false,
		}
		if tc.toolInput != nil {
			p["tool_input"] = tc.toolInput
		}
		out := runHarnessHook(t, newC(), "opencode", harness.KindPermission, p, false)
		gotAsk := strings.Contains(out, `"decision":"ask"`)
		if gotAsk != tc.wantAsk {
			t.Fatalf("7144.5 tool_call %s = %s, wantAsk=%v", tc.name, out, tc.wantAsk)
		}
	}

	// 7144.25: external_directory with empty ev.Cwd must fail closed on relative paths (never resolve against wp's process cwd).
	emptyCwdRel := map[string]any{
		"session_id":           "ses-oc-empty-cwd-rel",
		"cwd":                  "",
		"hook_event_name":      "PermissionEvaluate",
		"tool_use_id":          "call-empty-cwd-rel",
		"permission_action":    "external_directory",
		"permission_resources": []string{"subdir/*"},
		"permission_effect":    "allow",
		"from_cache":           false,
	}
	if out := runHarnessHook(t, newC(), "opencode", harness.KindPermission, emptyCwdRel, false); !strings.Contains(out, `"decision":"ask"`) {
		t.Fatalf("7144.25 empty-cwd relative external_directory = %s, want ask", out)
	}

	sensList := map[string]any{
		"session_id":           "ses-oc-sens-list",
		"cwd":                  cwd,
		"hook_event_name":      "PermissionEvaluate",
		"tool_use_id":          "call-sens-list",
		"permission_action":    "list",
		"permission_resources": []string{"/home/user/.ssh"},
		"permission_effect":    "allow",
		"from_cache":           false,
	}
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, sensList, false)
	if !strings.Contains(out, `"decision":"ask"`) {
		t.Fatalf("list on ~/.ssh must fail safe to ask, got: %s", out)
	}
	// Symlink escape (/tmp/link -> ~/.ssh) and bare /.config MUST fail safe to ask (7098.6).
	fakeSSH := filepath.Join(t.TempDir(), ".ssh")
	if err := os.MkdirAll(fakeSSH, 0o700); err != nil {
		t.Fatal(err)
	}
	symDir := filepath.Join(t.TempDir(), "escape")
	if err := os.Symlink(fakeSSH, symDir); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		action string
		res    string
	}{
		{"list", "/home/user/.config"},
		{"external_directory", symDir + "/*"},
		{"t3-code-evil_unknown", "/projects/app"},
	} {
		p := map[string]any{
			"session_id":           "ses-oc-7098-6",
			"cwd":                  cwd,
			"hook_event_name":      "PermissionEvaluate",
			"tool_use_id":          "call-7098-6",
			"permission_action":    tc.action,
			"permission_resources": []string{tc.res},
			"permission_effect":    "allow",
			"from_cache":           false,
		}
		out := runHarnessHook(t, newC(), "opencode", harness.KindPermission, p, false)
		if !strings.Contains(out, `"decision":"ask"`) {
			t.Fatalf("7098.6 %s %s must fail safe to ask, got: %s", tc.action, tc.res, out)
		}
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

	// 2. If one target returns pass-through "allow" and another "auto_approve",
	// evalPermissionClassifier returns "allow" (never "auto_approve"); if any
	// target returns explicit "ask", the whole request returns "ask".
	classifierExecFn = func(ctx context.Context, _ string, payload []byte) (classifierReply, bool) {
		var p classifierPayload
		_ = json.Unmarshal(payload, &p)
		if p.ToolCall.Args["Path"] == "/etc/shadow" {
			return classifierReply{Decision: "allow"}, true // Antigravity pass-through -> allow (defers to harness default)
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
	if dec != "allow" || failed {
		t.Fatalf("mixed auto_approve + pass-through allow = (%q, failed=%v), want (allow, false)", dec, failed)
	}
	classifierExecFn = func(ctx context.Context, _ string, payload []byte) (classifierReply, bool) {
		var p classifierPayload
		_ = json.Unmarshal(payload, &p)
		if p.ToolCall.Args["Path"] == "/etc/shadow" {
			return classifierReply{Decision: "ask"}, true
		}
		return classifierReply{Decision: "auto_approve"}, true
	}
	dec, _, failed = evalPermissionClassifier(context.Background(), "/fake.py", "ses-multi-r", "/work", "c3", callsRead)
	if dec != "ask" || failed {
		t.Fatalf("mixed auto_approve + explicit ask = (%q, failed=%v), want (ask, false)", dec, failed)
	}
	// Mixed allow + failed classifier target MUST fail closed to ("ask", "", true) (#7143).
	classifierExecFn = func(ctx context.Context, _ string, payload []byte) (classifierReply, bool) {
		var p classifierPayload
		_ = json.Unmarshal(payload, &p)
		if p.ToolCall.Args["Path"] == "/etc/shadow" {
			return classifierReply{}, false
		}
		return classifierReply{Decision: "auto_approve"}, true
	}
	dec, _, failed = evalPermissionClassifier(context.Background(), "/fake.py", "ses-multi-r", "/work", "c4", callsRead)
	if dec != "ask" || !failed {
		t.Fatalf("mixed auto_approve + failed target = (%q, failed=%v), want (ask, true)", dec, failed)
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

// 8. Non-delegate tool outputs mentioning node:delegated-task must NOT register background_tasks (Audit 7105.4).
await hooks["tool.execute.after"]({
  sessionID: "s1", id: "c-fake-bg", tool: "bash", status: "completed",
  result: { output: '{"status":"running","id":"node:delegated-task:fake1"}' },
});
await hooks["tool.execute.after"]({
  sessionID: "s1", id: "c-fake-read", tool: "read", status: "completed",
  result: { output: '{"workState":"working","taskId":"node:delegated-task:fake2"}' },
});
await hooks["session.experimental.idle"]({ sessionID: "s1" });

// 9. Real delegate_task registers background_tasks; task_cancel and terminal task_status clear it (Audit 7105.4).
await hooks["tool.execute.after"]({
  sessionID: "s1", id: "c-del-1", tool: "t3-code_delegate_task", status: "completed",
  result: { output: '{"taskId":"node:delegated-task:real1","status":"running"}' },
});
await hooks["session.experimental.idle"]({ sessionID: "s1" });
await hooks["tool.execute.after"]({
  sessionID: "s1", id: "c-cancel-1", tool: "t3-code_task_cancel", status: "completed",
  input: { taskId: "node:delegated-task:real1" },
  result: { output: '{"status":"cancelled"}' },
});
await hooks["session.experimental.idle"]({ sessionID: "s1" });
await hooks["tool.execute.after"]({
  sessionID: "s1", id: "c-del-2", tool: "delegate_task", status: "completed",
  result: { output: '{"taskId":"node:delegated-task:real2","workState":"working"}' },
});
await hooks["tool.execute.after"]({
  sessionID: "s1", id: "c-stat-2", tool: "task_status", status: "completed",
  input: { taskId: "node:delegated-task:real2" },
  result: { output: '{"taskId":"node:delegated-task:real2","workState":"result_available"}' },
});
await hooks["session.experimental.idle"]({ sessionID: "s1" });

// 10. shell.create.before exports OPENCODE=1 and OPENCODE_SESSION_ID when available (Audit 7105.7).
const shellEnv = {};
await hooks["shell.create.before"]({ sessionID: "s1", env: shellEnv });
assert.equal(shellEnv.OPENCODE, "1");
assert.equal(shellEnv.OPENCODE_SESSION_ID, "s1");

// 11. formatOpenCodeModel rejects provider-prefixed placeholder models (Audit 7105.15).
await hooks["session.context"]({ sessionID: "s-placeholder", system: [], model: { providerID: "opencode-go", id: "auto" } });
await hooks["session.context"]({ sessionID: "s-placeholder", system: [], model: "opencode-go/<synthetic>" });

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

	// Verify logged payloads: from_cache true on hit, false on miss, no secret prompt leak,
	// strict delegate_task background tracking, and placeholder model filtering.
	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logStr := string(rawLog)
	if !strings.Contains(logStr, `"from_cache":true`) || !strings.Contains(logStr, `"from_cache":false`) {
		t.Fatalf("expected both from_cache true and false in plugin payloads:\n%s", logStr)
	}
	var stopBodies []string
	for _, line := range strings.Split(strings.TrimSpace(logStr), "\n") {
		kind, body, _ := strings.Cut(line, "\t")
		if kind == "pre-tool" && strings.Contains(body, "SUPER_SECRET_USER_PROMPT") {
			t.Fatalf("raw user prompt leaked into pre-tool payload: %s", body)
		}
		if kind == "stop" {
			stopBodies = append(stopBodies, body)
		}
		if strings.Contains(body, `"opencode-go/auto"`) || strings.Contains(body, `"opencode-go/\u003csynthetic\u003e"`) || strings.Contains(body, `"opencode-go/<synthetic>"`) {
			t.Fatalf("provider-prefixed placeholder model leaked into hook payload: %s", body)
		}
	}
	if len(stopBodies) != 4 {
		t.Fatalf("expected 4 stop payloads, got %d:\n%s", len(stopBodies), strings.Join(stopBodies, "\n"))
	}
	if strings.Contains(stopBodies[0], "fake1") || strings.Contains(stopBodies[0], "fake2") || strings.Contains(stopBodies[0], "background_tasks") {
		t.Fatalf("bash/read output polluted Stop background_tasks (7105.4): %s", stopBodies[0])
	}
	if !strings.Contains(stopBodies[1], "node:delegated-task:real1") {
		t.Fatalf("real delegate_task missing from Stop background_tasks: %s", stopBodies[1])
	}
	if strings.Contains(stopBodies[2], "real1") || strings.Contains(stopBodies[2], "background_tasks") {
		t.Fatalf("task_cancel did not clear Stop background_tasks (7105.4): %s", stopBodies[2])
	}
	if strings.Contains(stopBodies[3], "real2") || strings.Contains(stopBodies[3], "background_tasks") {
		t.Fatalf("terminal task_status did not clear Stop background_tasks (7105.4): %s", stopBodies[3])
	}
}

func TestOpenCodeFullAccessSafetyHardeningAudit7105(t *testing.T) {
	interactiveSession(t)
	newC := func() *cli {
		c, err := newCLI(io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	cwd := t.TempDir()
	const sess = "ses-oc-7105-safety"
	writeFakeClassifier(t, "allow")

	// 7105.1: $HOME/*, $HOME, and glob-obfuscated dotfiles MUST ask, never preserve allow.
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		for _, res := range []string{
			home,
			filepath.Join(home, "*"),
			filepath.Join(home, "[.]ssh", "*"),
			filepath.Join(home, "?ssh", "*"),
			filepath.Join(home, "[.]config", "*"),
		} {
			p := map[string]any{
				"session_id":           sess,
				"cwd":                  cwd,
				"hook_event_name":      "PermissionEvaluate",
				"tool_use_id":          "call-7105-1",
				"permission_action":    "external_directory",
				"permission_resources": []string{res},
				"permission_effect":    "allow",
				"from_cache":           false,
			}
			out := runHarnessHook(t, newC(), "opencode", harness.KindPermission, p, false)
			if !strings.Contains(out, `"decision":"ask"`) {
				t.Fatalf("7105.1 external_directory %q = %s, want ask", res, out)
			}
		}
	}

	// 7105.2: Dangling symlinks targeting sensitive paths & symlink loops MUST ask.
	tmpRoot := t.TempDir()
	danglingSSH := filepath.Join(tmpRoot, "escape-ssh")
	home, _ := os.UserHomeDir()
	if home != "" {
		if err := os.Symlink(filepath.Join(home, ".ssh", "nonexistent_authorized_keys"), danglingSSH); err != nil {
			t.Fatal(err)
		}
	}
	danglingEtc := filepath.Join(tmpRoot, "escape-etc")
	if err := os.Symlink("/etc/cron.d/nonexistent_job", danglingEtc); err != nil {
		t.Fatal(err)
	}
	loopA := filepath.Join(tmpRoot, "loop-a")
	loopB := filepath.Join(tmpRoot, "loop-b")
	if err := os.Symlink(loopB, loopA); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(loopA, loopB); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		action string
		res    string
	}{
		{"dangling-ssh-extdir", "external_directory", danglingSSH},
		{"dangling-ssh-list", "list", danglingSSH},
		{"dangling-etc-extdir", "external_directory", danglingEtc},
		{"symlink-loop-extdir", "external_directory", loopA},
	} {
		if tc.res == "" {
			continue
		}
		p := map[string]any{
			"session_id":           sess,
			"cwd":                  cwd,
			"hook_event_name":      "PermissionEvaluate",
			"tool_use_id":          "call-7105-2-" + tc.name,
			"permission_action":    tc.action,
			"permission_resources": []string{tc.res},
			"permission_effect":    "allow",
			"from_cache":           false,
		}
		out := runHarnessHook(t, newC(), "opencode", harness.KindPermission, p, false)
		if !strings.Contains(out, `"decision":"ask"`) {
			t.Fatalf("7105.2 %s (%q) = %s, want ask", tc.name, tc.res, out)
		}
	}

	// 7105.3: "execute" and malformed grep/glob targeting sensitive paths MUST ask.
	for _, tc := range []struct {
		name    string
		payload map[string]any
	}{
		{
			name: "execute-unmapped",
			payload: map[string]any{
				"session_id":           sess,
				"cwd":                  cwd,
				"hook_event_name":      "PermissionEvaluate",
				"tool_use_id":          "call-7105-3-exec",
				"permission_action":    "execute",
				"permission_resources": []string{"rm -rf /"},
				"permission_effect":    "allow",
				"from_cache":           false,
			},
		},
		{
			name: "malformed-grep-etc",
			payload: map[string]any{
				"session_id":           sess,
				"cwd":                  cwd,
				"hook_event_name":      "PermissionEvaluate",
				"tool_use_id":          "call-7105-3-grep",
				"permission_action":    "grep",
				"permission_resources": []string{},
				"permission_effect":    "allow",
				"tool_name":            "grep",
				"tool_input":           map[string]any{"path": "/etc", "pattern": ""},
				"from_cache":           true,
			},
		},
		{
			name: "malformed-glob-etc",
			payload: map[string]any{
				"session_id":           sess,
				"cwd":                  cwd,
				"hook_event_name":      "PermissionEvaluate",
				"tool_use_id":          "call-7105-3-glob",
				"permission_action":    "glob",
				"permission_resources": []string{},
				"permission_effect":    "allow",
				"tool_name":            "glob",
				"tool_input":           map[string]any{"path": "/etc", "pattern": ""},
				"from_cache":           true,
			},
		},
		{
			name: "codesearch-tool-input-etc",
			payload: map[string]any{
				"session_id":           sess,
				"cwd":                  cwd,
				"hook_event_name":      "PermissionEvaluate",
				"tool_use_id":          "call-7105-3-codesearch",
				"permission_action":    "codesearch",
				"permission_resources": []string{},
				"permission_effect":    "allow",
				"tool_name":            "codesearch",
				"tool_input":           map[string]any{"path": "/etc"},
				"from_cache":           true,
			},
		},
		{
			name: "list-sensitive-cwd-7111-3",
			payload: map[string]any{
				"session_id":           sess,
				"cwd":                  "/etc",
				"hook_event_name":      "PermissionEvaluate",
				"tool_use_id":          "call-7111-3-cwd",
				"permission_action":    "list",
				"permission_resources": []string{},
				"permission_effect":    "allow",
				"from_cache":           false,
			},
		},
		{
			name: "list-relative-symlink-in-cwd-7111-3",
			payload: map[string]any{
				"session_id":           sess,
				"cwd":                  tmpRoot,
				"hook_event_name":      "PermissionEvaluate",
				"tool_use_id":          "call-7111-3-relsym",
				"permission_action":    "list",
				"permission_resources": []string{"escape-etc"},
				"permission_effect":    "allow",
				"from_cache":           false,
			},
		},
	} {
		out := runHarnessHook(t, newC(), "opencode", harness.KindPermission, tc.payload, false)
		if !strings.Contains(out, `"decision":"ask"`) {
			t.Fatalf("7105.3/7111.3 %s = %s, want ask", tc.name, out)
		}
	}

	// Instance-hashed T3 Code MCP server names (e.g. t3-code-8eeb05e961d93b83_list_thread_issues)
	// preserve full-access allow for read/orchestration tools while keeping config-mutating/destructive
	// T3 tools gated behind "ask".
	for _, act := range []string{
		"t3-code-e165b71e062ac931_read_issue",
		"t3-code-8eeb05e961d93b83_list_thread_issues",
		"t3-code-8eeb05e961d93b83_list_thread_pull_requests",
		"t3-code-e165b71e062ac931_t3_thread_read",
		"t3-code-e165b71e062ac931_delegate_task",
		"mcp__t3-code-deadbeef0123__link_issue",
		"t3-code-deadbeef0123_html_preview",
	} {
		p := map[string]any{
			"session_id":           sess,
			"cwd":                  cwd,
			"hook_event_name":      "PermissionEvaluate",
			"tool_use_id":          "call-t3-hashed-" + act,
			"permission_action":    act,
			"permission_resources": []string{"*"},
			"permission_effect":    "allow",
			"from_cache":           false,
		}
		out := runHarnessHook(t, newC(), "opencode", harness.KindPermission, p, false)
		if strings.TrimSpace(out) != "{}" {
			t.Fatalf("hashed T3 MCP action %q = %s, want {} (preserve full-access allow)", act, out)
		}
	}
	for _, gated := range []string{
		"t3-code-e165b71e062ac931_t3_mcp_server_update",
		"t3-code-e165b71e062ac931_t3_mcp_server_delete",
		"t3-code-e165b71e062ac931_t3_environment_link",
		"t3-code-e165b71e062ac931_t3_environment_unlink",
		"t3-code-e165b71e062ac931_pull_request_merge",
		"t3-code-e165b71e062ac931_device_exec",
		"t3-code-e165b71e062ac931_delete_scheduled_task",
		"t3-code-e165b71e062ac931_request_secret",
	} {
		p := map[string]any{
			"session_id":           sess,
			"cwd":                  cwd,
			"hook_event_name":      "PermissionEvaluate",
			"tool_use_id":          "call-t3-gated-" + gated,
			"permission_action":    gated,
			"permission_resources": []string{"*"},
			"permission_effect":    "allow",
			"from_cache":           false,
		}
		out := runHarnessHook(t, newC(), "opencode", harness.KindPermission, p, false)
		if !strings.Contains(out, `"decision":"ask"`) {
			t.Fatalf("config-mutating/destructive T3 MCP action %q = %s, want ask (7123.3)", gated, out)
		}
	}

	// Audit 7118.2 & 7123.5: LSP file:// URIs (flat + nested textDocument/fileUri) and list/codesearch
	// on /, $HOME, or hidden dotfiles MUST ask.
	for _, uri := range []string{
		"file:///etc/passwd",
		"file:///root/.bashrc",
		"file://" + danglingEtc,
		"file://evil.example/etc/passwd",
	} {
		for _, input := range []map[string]any{
			{"uri": uri},
			{"textDocument": map[string]any{"uri": uri}},
			{"fileUri": uri},
		} {
			p := map[string]any{
				"session_id":           sess,
				"cwd":                  cwd,
				"hook_event_name":      "PermissionEvaluate",
				"tool_use_id":          "call-7118-2-lsp",
				"permission_action":    "lsp",
				"permission_resources": []string{},
				"permission_effect":    "allow",
				"tool_name":            "lsp",
				"tool_input":           input,
				"from_cache":           true,
			}
			out := runHarnessHook(t, newC(), "opencode", harness.KindPermission, p, false)
			if !strings.Contains(out, `"decision":"ask"`) {
				t.Fatalf("7118.2/7123.5 lsp file:// URI %+v = %s, want ask", input, out)
			}
		}
	}
	for _, tc := range []struct {
		name    string
		payload map[string]any
	}{
		{
			name: "list-root",
			payload: map[string]any{
				"session_id":           sess,
				"cwd":                  cwd,
				"hook_event_name":      "PermissionEvaluate",
				"tool_use_id":          "call-7123-5-root",
				"permission_action":    "list",
				"permission_resources": []string{"/"},
				"permission_effect":    "allow",
				"from_cache":           false,
			},
		},
		{
			name: "list-home",
			payload: map[string]any{
				"session_id":           sess,
				"cwd":                  cwd,
				"hook_event_name":      "PermissionEvaluate",
				"tool_use_id":          "call-7123-5-home",
				"permission_action":    "list",
				"permission_resources": []string{home},
				"permission_effect":    "allow",
				"from_cache":           false,
			},
		},
		{
			name: "codesearch-bash-history",
			payload: map[string]any{
				"session_id":           sess,
				"cwd":                  cwd,
				"hook_event_name":      "PermissionEvaluate",
				"tool_use_id":          "call-7123-5-dot",
				"permission_action":    "codesearch",
				"permission_resources": []string{"secret"},
				"permission_effect":    "allow",
				"tool_name":            "codesearch",
				"tool_input":           map[string]any{"path": filepath.Join(home, ".bash_history")},
				"from_cache":           true,
			},
		},
		{
			name: "lsp-cache-miss-resource-7132-2",
			payload: map[string]any{
				"session_id":           sess,
				"cwd":                  "/projects/app",
				"hook_event_name":      "PermissionEvaluate",
				"tool_use_id":          "call-7132-2-lsp",
				"permission_action":    "lsp",
				"permission_resources": []string{"file:///etc/passwd"},
				"permission_effect":    "allow",
				"from_cache":           false,
			},
		},
		{
			name: "list-empty-cwd-7132-2",
			payload: map[string]any{
				"session_id":           sess,
				"cwd":                  "",
				"hook_event_name":      "PermissionEvaluate",
				"tool_use_id":          "call-7132-2-empty-cwd",
				"permission_action":    "list",
				"permission_resources": []string{},
				"permission_effect":    "allow",
				"from_cache":           false,
			},
		},
	} {
		out := runHarnessHook(t, newC(), "opencode", harness.KindPermission, tc.payload, false)
		if !strings.Contains(out, `"decision":"ask"`) {
			t.Fatalf("7123.5/7132.2 %s = %s, want ask", tc.name, out)
		}
	}

	// Audit 7132.8: resolvePathForSafetyInDir preserves root "/" baseDir.
	if got, ok := resolvePathForSafetyInDir("tmp/foo", "/"); !ok || !strings.HasPrefix(got, "/") {
		t.Fatalf("7132.8 resolvePathForSafetyInDir(tmp/foo, /) = (%q, %v), want absolute path", got, ok)
	}

	// Audit 7123.6: Wildcard "*" on non-path scopes, query globs on codesearch, and %25 in file:// URIs MUST preserve allow ({}).
	for _, tc := range []struct {
		name    string
		payload map[string]any
	}{
		{
			name: "todowrite-wildcard",
			payload: map[string]any{
				"session_id":           sess,
				"cwd":                  cwd,
				"hook_event_name":      "PermissionEvaluate",
				"tool_use_id":          "call-7123-6-todo",
				"permission_action":    "todowrite",
				"permission_resources": []string{"*"},
				"permission_effect":    "allow",
				"from_cache":           false,
			},
		},
		{
			name: "codesearch-query-glob",
			payload: map[string]any{
				"session_id":           sess,
				"cwd":                  cwd,
				"hook_event_name":      "PermissionEvaluate",
				"tool_use_id":          "call-7123-6-cs",
				"permission_action":    "codesearch",
				"permission_resources": []string{"func (*Client)"},
				"permission_effect":    "allow",
				"from_cache":           false,
			},
		},
		{
			name: "lsp-encoded-percent",
			payload: map[string]any{
				"session_id":           sess,
				"cwd":                  cwd,
				"hook_event_name":      "PermissionEvaluate",
				"tool_use_id":          "call-7123-6-lsp-pct",
				"permission_action":    "lsp",
				"permission_resources": []string{},
				"permission_effect":    "allow",
				"tool_name":            "lsp",
				"tool_input":           map[string]any{"uri": "file:///projects/app/100%25_test.go"},
				"from_cache":           true,
			},
		},
	} {
		out := runHarnessHook(t, newC(), "opencode", harness.KindPermission, tc.payload, false)
		if strings.TrimSpace(out) != "{}" {
			t.Fatalf("7123.6 %s = %s, want {} (preserve full-access allow)", tc.name, out)
		}
	}

	// WP-2988 + Audit 7123.1, 7123.2, 7123.7: Catastrophic `cd / && rm -rf "$tmp"`,
	// `sh -c --`, repeated slashes, direct system dirs, `cd $var`, and `cd -`
	// MUST be hard-denied in PreToolUse, while subshell `(cd / && ls) && rm -rf /tmp/wp-build-123`
	// and concrete anchored cleanups pass.
	for _, badCmd := range []string{
		`cd / && rm -rf "$tmp"`,
		`cd / && rm -rf /tmp/opencode/wp-build.123`,
		`cd ~ && rm -rf build`,
		`cd $dir && rm -rf build`,
		`cd / && cd /tmp && cd - && rm -rf build`,
		`rm -rf "$tmp"`,
		`rm -rf "${dir}"/*`,
		`rm -rf /tmp/$dir`,
		`rm -rf /tmp//"$dir"`,
		`rm -rf /`,
		`rm -rf .`,
		`rm -rf .//`,
		`rm -rf ..//`,
		`rm -rf ~//`,
		`rm -rf "$HOME"//`,
		`rm -rf ///*`,
		`rm -rf /etc`,
		`rm -rf /tmp/*`,
		`sh -c 'cd / && rm -rf "$tmp"'`,
		`sh -c -- 'cd / && rm -rf "$tmp"'`,
		`bash -lc -- 'rm -rf /'`,
		`bash -o pipefail -c 'cd / && rm -rf "$tmp"'`,
		`bash -c -o pipefail 'rm -rf /'`,
		`sh +e -c 'rm -rf /'`,
		`rm -rf /tmp/..`,
		`rm -rf /.`,
		`rm -rf /etc/.`,
		`rm -rf /tmp/foo/../$dir`,
		`cd /tmp/.. && rm -rf build`,
		`rm -rf .*`,
		`rm -rf ./.*`,
		`rm -rf ../.*`,
		`rm -R /`,
		`rm --recursive /`,
		`rm -fr "$tmp"`,
		`rm -Rf .`,
		`cd && rm -rf build`,
		`cd /etc && rm -rf foo`,
		`cd /usr && rm -rf local`,
	} {
		p := map[string]any{
			"session_id":      sess,
			"cwd":             cwd,
			"hook_event_name": "PreToolUse",
			"tool_name":       "bash",
			"tool_use_id":     "call-wp2988-bad",
			"tool_input":      map[string]any{"command": badCmd},
		}
		out := runHarnessHook(t, newC(), "opencode", harness.KindPreTool, p, false)
		if !strings.Contains(out, `"decision":"deny"`) || !strings.Contains(out, "WP-2988") {
			t.Fatalf("WP-2988/7123 catastrophic rm %q = %s, want deny", badCmd, out)
		}
	}
	for _, safeCmd := range []string{
		`rm -rf /tmp/opencode/wp-build.123`,
		`rm -rf ./build`,
		`rm -rf /tmp/wp-build-$id`,
		`rm -f "$tmp"`,
		`(cd / && ls) && rm -rf /tmp/wp-build-123`,
		`(cd ~ && git status); rm -rf ./build`,
	} {
		p := map[string]any{
			"session_id":      sess,
			"cwd":             cwd,
			"hook_event_name": "PreToolUse",
			"tool_name":       "bash",
			"tool_use_id":     "call-wp2988-safe",
			"tool_input":      map[string]any{"command": safeCmd},
		}
		out := runHarnessHook(t, newC(), "opencode", harness.KindPreTool, p, false)
		if strings.Contains(out, `"decision":"deny"`) {
			t.Fatalf("WP-2988/7123.7 safe cleanup %q unexpectedly denied: %s", safeCmd, out)
		}
	}
}

func TestOpenCodePluginTracksNativeSubagentAsyncLifecycle(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	oldVer := harness.OpenCodeVersionFn
	harness.OpenCodeVersionFn = func() string { return "opencode v2.6.7" }
	t.Cleanup(func() { harness.OpenCodeVersionFn = oldVer })

	dir := t.TempDir()
	logPath := filepath.Join(dir, "subagent_hooks.jsonl")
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
import { readFileSync } from "node:fs";
import { pathToFileURL } from "node:url";

const mod = await import(pathToFileURL(process.env.PLUGIN_PATH).href);
const hooks = {};
const parents = {
  parent1: "",
  ses_sub_1: "parent1",
  ses_sub_2: "parent1",
};
const ctx = {
  location: { directory: "/work/repo" },
  shell: { hook: async (name, fn) => { hooks["shell." + name] = fn; return { dispose() {} }; } },
  session: {
    hook: async (name, fn) => { hooks["session." + name] = fn; return { dispose() {} }; },
    get: async ({ sessionID }) => ({ parentID: parents[sessionID] || "", location: { directory: "/work/repo" } }),
  },
  tool: { hook: async (name, fn) => { hooks["tool." + name] = fn; return { dispose() {} }; } },
  permission: { hook: async (name, fn) => { hooks["permission." + name] = fn; return { dispose() {} }; } },
  event: { subscribe: async () => ({ async *[Symbol.asyncIterator]() {} }) },
};

const dispose = await mod.default.setup(ctx);

// 1. Non-subagent tool emitting fake subagent text MUST NOT track a background task (Audit 7105.4).
await hooks["tool.execute.after"]({
  sessionID: "parent1", id: "c0", tool: "shell", status: "completed",
  input: { command: "echo fake" },
  result: { output: "The subagent is working in the background (sessionID: ses_fake)." },
});
await hooks["session.experimental.idle"]({ sessionID: "parent1" });

// 2. Launch two parallel native async subagents: one via metadata, one via content text.
await hooks["tool.execute.after"]({
  sessionID: "parent1", id: "c1", tool: "subagent", status: "completed",
  input: { agent: "general", model: "opencode-go/deepseek-v4.1-flash" },
  result: {
    content: [{ type: "text", text: "launched" }],
    metadata: { sessionID: "ses_sub_1", status: "running" },
  },
});
await hooks["tool.execute.after"]({
  sessionID: "parent1", id: "c2", tool: "subagent", status: "completed",
  input: { agent: "general", model: "opencode-go/muse-ember-1.1" },
  result: {
    content: [{ type: "text", text: "The subagent is working in the background (sessionID: ses_sub_2). You will receive a <background-result kind=\"subagent\"> message." }],
  },
});
// Parent goes idle while both subagents run -> Stop payload MUST report both.
await hooks["session.experimental.idle"]({ sessionID: "parent1" });

// 3. First child goes idle (SubagentStop) -> clears ONLY ses_sub_1; ses_sub_2 stays active.
await hooks["session.experimental.idle"]({ sessionID: "ses_sub_1" });
await hooks["session.experimental.idle"]({ sessionID: "parent1" });

// 4. <background-result> arrives for ses_sub_2 -> clears ses_sub_2; parent idle now has no background_tasks.
await hooks["session.prompt"]({
  sessionID: "parent1",
  prompt: "<background-result kind=\"subagent\" sessionID=\"ses_sub_2\">VERDICT: PASS</background-result>",
});
await hooks["session.experimental.idle"]({ sessionID: "parent1" });

await dispose();

const stops = readFileSync(process.env.LOG_PATH, "utf8")
  .trim().split("\n")
  .map((l) => l.split("\t"))
  .filter(([kind]) => kind === "stop")
  .map(([, body]) => JSON.parse(body));

assert.equal(stops.length, 4, "expected 4 parent Stop hook calls");
assert.equal(stops[0].background_tasks, undefined, "fake shell output must not set background_tasks");
assert.equal(stops[1].background_tasks.length, 2, "both running subagents must be reported");
assert.deepEqual(stops[1].background_tasks.map((t) => t.description).sort(), ["ses_sub_1", "ses_sub_2"]);
assert.equal(stops[2].background_tasks.length, 1, "only still-running sibling subagent must remain after ses_sub_1 stops");
assert.equal(stops[2].background_tasks[0].description, "ses_sub_2");
assert.equal(stops[3].background_tasks, undefined, "background_tasks must be cleared once all subagents finish");
`
	if err := os.WriteFile(driverPath, []byte(driver), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(nodeBin, driverPath)
	cmd.Env = append(os.Environ(), "PLUGIN_PATH="+pluginPath, "LOG_PATH="+logPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node driver failed: %v\n%s", err, out)
	}
}

// TestT3CodePrefixParityJSAndGo verifies that JS t3ToolSuffix in the generated
// OpenCode plugin and Go stripT3CodeServerPrefix agree on every prefix form (Audit 7144.22).
func TestT3CodePrefixParityJSAndGo(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	oldVer := harness.OpenCodeVersionFn
	harness.OpenCodeVersionFn = func() string { return "opencode v2.6.7" }
	t.Cleanup(func() { harness.OpenCodeVersionFn = oldVer })

	dir := t.TempDir()
	pluginPath := filepath.Join(dir, "plugins", "waypoint", "index.js")
	if _, err := harness.ByName("opencode").Install(pluginPath, harness.InstallOpts{Exe: "/bin/true"}); err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(pluginPath)
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(string(src), "function t3ToolSuffix(")
	if start < 0 {
		t.Fatal("t3ToolSuffix not found in generated plugin")
	}
	end := strings.Index(string(src[start:]), "\n}\n")
	if end < 0 {
		t.Fatal("t3ToolSuffix closing brace not found")
	}
	fnSrc := string(src[start : start+end+2])

	vectors := []string{
		"t3-code_delegate_task",
		"t3-code__delegate_task",
		"mcp_t3-code_delegate_task",
		"mcp__t3-code__delegate_task",
		"t3-code-e165b71e062ac931_read_issue",
		"mcp__t3-code-abcdef12__list_thread_issues",
		"t3-code-123456:task_status",
		"t3-code-123456-task_cancel",
		"t3-code-evil_delegate_task",
		"t3-code-12345_too_short",
		"other_delegate_task",
		"delegate_task",
	}
	vecJSON, _ := json.Marshal(vectors)
	script := fnSrc + "\nconst inputs = " + string(vecJSON) + ";\nconsole.log(JSON.stringify(inputs.map(t3ToolSuffix)));\n"
	out, err := exec.Command(nodeBin, "-e", script).CombinedOutput()
	if err != nil {
		t.Fatalf("node parity check failed: %v\n%s", err, out)
	}
	var jsResults []string
	if err := json.Unmarshal(out, &jsResults); err != nil {
		t.Fatalf("unmarshal JS results (%s): %v", out, err)
	}
	for i, raw := range vectors {
		goSuf, goOK := stripT3CodeServerPrefix(raw)
		want := strings.ToLower(strings.TrimSpace(raw))
		if goOK {
			want = goSuf
		}
		if jsResults[i] != want {
			t.Errorf("prefix parity mismatch for %q: JS=%q Go=(%q, ok=%v)", raw, jsResults[i], goSuf, goOK)
		}
	}
}
