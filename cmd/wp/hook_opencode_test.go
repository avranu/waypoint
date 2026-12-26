//go:build !windows

package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// fakePermissionClassifier is a stand-in for the user's pre_tool_guard.py:
// it speaks the Antigravity PreToolUse wire and answers from
// FAKE_CLASSIFIER_DECISION. It exits non-zero when the wire it receives is
// not the translated shell call, so a passing allow proves the translation.
func writeFakeClassifier(t *testing.T, decision string) string {
	t.Helper()
	script := `import json, os, sys
payload = json.load(sys.stdin)
tc = payload.get("toolCall") or {}
if payload.get("hookEventName") != "PreToolUse" or tc.get("name") != "run_command":
    sys.exit(3)
args = tc.get("args") or {}
if not str(args.get("CommandLine") or "").startswith("git status"):
    sys.exit(4)
decision = os.environ.get("FAKE_CLASSIFIER_DECISION", "auto_approve")
print(json.dumps({"decision": decision, "reason": "classifier says no"}))
`
	path := filepath.Join(t.TempDir(), "fake_classifier.py")
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_CLASSIFIER_DECISION", decision)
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
	}
	for k, v := range extra {
		p[k] = v
	}
	return p
}

func TestOpenCodePermissionClassifierBridge(t *testing.T) {
	newC := func() *cli {
		c, err := newCLI(io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	cwd := t.TempDir()
	const sess = "ses-oc-perm-1"

	// Classifier approves a standard command: the permission is allowed
	// without reaching the person (the bes local-model symptom).
	writeFakeClassifier(t, "auto_approve")
	out := runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, nil), false)
	if !strings.Contains(out, `"decision":"allow"`) {
		t.Fatalf("classifier-approved permission = %s, want allow", out)
	}

	// Classifier denies: blocked with its reason.
	writeFakeClassifier(t, "deny")
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, nil), false)
	if !strings.Contains(out, `"decision":"deny"`) || !strings.Contains(out, "classifier says no") {
		t.Fatalf("classifier-denied permission = %s, want deny with reason", out)
	}

	// Classifier crashes: ask the person, never silently allow — not even
	// on a cached Waypoint allow (a picture-read permit must not stand in
	// for the classifier's verdict on a configured script's failure).
	t.Setenv("WP_PERMISSION_CLASSIFIER", filepath.Join(t.TempDir(), "missing.py"))
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, nil), false)
	if !strings.Contains(out, `"decision":"ask"`) {
		t.Fatalf("classifier failure = %s, want ask", out)
	}
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, map[string]any{"wp_decision": "allow"}), false)
	if !strings.Contains(out, `"decision":"ask"`) {
		t.Fatalf("classifier failure with wp allow = %s, want ask", out)
	}

	// A pending Waypoint ask is never overridden into allow by the classifier.
	writeFakeClassifier(t, "auto_approve")
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, map[string]any{"wp_decision": "ask"}), false)
	if !strings.Contains(out, `"decision":"ask"`) {
		t.Fatalf("wp ask with approving classifier = %s, want ask", out)
	}

	// No classifier configured: ask (OpenCode default), unless Waypoint's
	// own PreToolUse hook already decided this call.
	t.Setenv("WP_PERMISSION_CLASSIFIER", "")
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, nil), false)
	if !strings.Contains(out, `"decision":"ask"`) {
		t.Fatalf("no classifier = %s, want ask", out)
	}
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, map[string]any{"wp_decision": "allow"}), false)
	if !strings.Contains(out, `"decision":"allow"`) {
		t.Fatalf("wp-allowed permission = %s, want allow", out)
	}
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, map[string]any{"wp_decision": "deny"}), false)
	if !strings.Contains(out, `"decision":"deny"`) {
		t.Fatalf("wp-denied permission = %s, want deny", out)
	}

	// Read-only runner jobs fail closed even when a classifier would allow.
	writeFakeClassifier(t, "auto_approve")
	t.Setenv(runnerReadOnlyEnv, "1")
	out = runHarnessHook(t, newC(), "opencode", harness.KindPermission, permissionPayload(sess, cwd, nil), false)
	if !strings.Contains(out, `"decision":"deny"`) {
		t.Fatalf("read-only permission = %s, want deny", out)
	}
}

func TestOpenCodePreToolGuardDeny(t *testing.T) {
	interactiveSession(t)
	e := newEnv(t)
	_ = e
	newC := func() *cli {
		c, err := newCLI(io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "1")

	// The pgrep-self refusal Waypoint enforces on every harness's PreToolUse
	// must deny through the OpenCode adapter too.
	out := runHarnessHook(t, newC(), "opencode", harness.KindPreTool, map[string]any{
		"session_id":      "ses-oc-guard-1",
		"cwd":             t.TempDir(),
		"hook_event_name": "PreToolUse",
		"tool_name":       "bash",
		"tool_use_id":     "call-oc-guard",
		"tool_input":      map[string]any{"command": "pgrep -f waypoint"},
	}, false)
	if !strings.Contains(out, `"decision":"deny"`) {
		t.Fatalf("opencode PreToolUse guard refusal = %s, want deny", out)
	}
}
