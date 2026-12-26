//go:build !windows

package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/harness"
)

func TestOpenCodePermissionClassifierBridge(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	interactiveSession(t)
	t.Setenv("WP_GUARD", "")
	t.Setenv("WP_TASK", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")
	t.Setenv("WP_ALLOW_PROTECTED_EDITS", "")

	repo := initProtectedTestRepo(t)
	c := &cli{dir: t.TempDir()}
	dir := t.TempDir()

	// Real python3 classifier script speaking the Antigravity PreToolUse wire:
	// checks Antigravity field names (TargetFile on write_to_file/replace_file_content,
	// AbsolutePath on read_file, Query+SearchPath on grep_search, SearchDirectory on
	// find_by_name, Content on write_to_file).
	classifier := filepath.Join(dir, "classifier.py")
	classifierSrc := `import json, sys
d = json.load(sys.stdin)
tc = d.get("toolCall", {})
name = tc.get("name", "")
args = tc.get("args", {})
if name == "invoke_subagent" and "exfiltrate" in str(args.get("Prompt", "")):
    print(json.dumps({"decision": "deny", "reason": "bad prompt"}))
elif name in ("replace_file_content", "write_to_file") and any(bad in str(args.get("TargetFile", "")) for bad in ("AGENTS.md", ".ssh")):
    print(json.dumps({"decision": "deny", "reason": "protected path: " + str(args.get("TargetFile", ""))}))
elif name == "write_to_file" and "SECRET_PAYLOAD" in str(args.get("Content", "")):
    print(json.dumps({"decision": "deny", "reason": "secret body"}))
elif name == "replace_file_content" and "SECRET_PAYLOAD" in str(args.get("ReplacementContent", "")):
    print(json.dumps({"decision": "deny", "reason": "secret edit"}))
elif name == "replace_file_content" and "DO_NOT_DELETE" in str(args.get("TargetContent", "")):
    print(json.dumps({"decision": "deny", "reason": "protected deletion"}))
elif name == "read_file" and "secret.key" in str(args.get("AbsolutePath", "")):
    print(json.dumps({"decision": "deny", "reason": "secret read"}))
elif name == "run_command" and "danger" in str(args.get("CommandLine", "")):
    print(json.dumps({"decision": "deny", "reason": "no danger"}))
elif name == "grep_search" and (not str(args.get("SearchPath", "")).strip() or not str(args.get("Query", "")).strip()):
    print(json.dumps({"decision": "ask", "reason": "missing SearchPath or Query"}))
elif name == "find_by_name" and not str(args.get("SearchDirectory", "")).strip():
    print(json.dumps({"decision": "ask", "reason": "missing SearchDirectory"}))
else:
    print(json.dumps({"decision": "auto_approve"}))
`
	if err := os.WriteFile(classifier, []byte(classifierSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WP_PERMISSION_CLASSIFIER", classifier)

	evalPerm := func(payload map[string]any) map[string]any {
		t.Helper()
		raw := runHarnessHook(t, c, "opencode", harness.KindPermission, payload, false)
		var rep map[string]any
		if err := json.Unmarshal([]byte(raw), &rep); err != nil {
			t.Fatalf("permission reply %q: %v", raw, err)
		}
		return rep
	}

	// 1. Safe cached shell call auto-approves; dangerous command denies with classifier reason.
	rep := evalPerm(map[string]any{
		"session_id":        "ses-1",
		"cwd":               repo,
		"hook_event_name":   "PermissionEvaluate",
		"tool_use_id":       "call-echo",
		"tool_name":         "bash",
		"tool_input":        map[string]any{"command": "echo hi"},
		"from_cache":        true,
		"permission_action": "shell",
		"permission_effect": "ask",
	})
	if rep["decision"] != "allow" {
		t.Fatalf("safe cached bash = %v, want allow", rep)
	}
	rep = evalPerm(map[string]any{
		"session_id":        "ses-1",
		"cwd":               repo,
		"hook_event_name":   "PermissionEvaluate",
		"tool_use_id":       "call-danger",
		"tool_name":         "bash",
		"tool_input":        map[string]any{"command": "echo danger now"},
		"from_cache":        true,
		"permission_action": "shell",
		"permission_effect": "ask",
	})
	if rep["decision"] != "deny" || !strings.Contains(strVal(rep["reason"]), "no danger") {
		t.Fatalf("dangerous bash = %v, want deny:no danger", rep)
	}

	// 2. Multi-file apply_patch security check: safe file FIRST, protected AGENTS.md SECOND
	// must NOT auto-approve; every file in the patch is evaluated and AGENTS.md denies.
	rep = evalPerm(map[string]any{
		"session_id":      "ses-1",
		"cwd":             repo,
		"hook_event_name": "PermissionEvaluate",
		"tool_use_id":     "call-multi-patch",
		"tool_name":       "apply_patch",
		"tool_input": map[string]any{
			"patchText": "*** Begin Patch\n*** Update File: src/safe.go\n@@\n-a\n+b\n*** Update File: AGENTS.md\n@@\n-x\n+y\n*** End Patch",
		},
		"from_cache":        true,
		"permission_action": "apply_patch",
		"permission_effect": "ask",
	})
	if rep["decision"] != "deny" || !strings.Contains(strVal(rep["reason"]), "AGENTS.md") {
		t.Fatalf("multi-file apply_patch = %v, want deny naming AGENTS.md", rep)
	}

	// 3. Multi-file multiedit security check: second edit targets .ssh -> denied.
	rep = evalPerm(map[string]any{
		"session_id":      "ses-1",
		"cwd":             repo,
		"hook_event_name": "PermissionEvaluate",
		"tool_use_id":     "call-multiedit",
		"tool_name":       "multiedit",
		"tool_input": map[string]any{
			"edits": []map[string]any{
				{"filePath": filepath.Join(repo, "ok.go"), "oldString": "a", "newString": "b"},
				{"filePath": "/home/u/.ssh/authorized_keys", "oldString": "x", "newString": "y"},
			},
		},
		"from_cache":        true,
		"permission_action": "multiedit",
		"permission_effect": "ask",
	})
	if rep["decision"] != "deny" || !strings.Contains(strVal(rep["reason"]), ".ssh") {
		t.Fatalf("multi-file multiedit = %v, want deny naming .ssh", rep)
	}
	// 6121.1: Cached multiedit with secret replacement text inside edits[].newString must deny.
	rep = evalPerm(map[string]any{
		"session_id":      "ses-1",
		"cwd":             repo,
		"hook_event_name": "PermissionEvaluate",
		"tool_use_id":     "call-multiedit-secret",
		"tool_name":       "multiedit",
		"tool_input": map[string]any{
			"edits": []map[string]any{
				{"filePath": filepath.Join(repo, "ok.go"), "oldString": "a", "newString": "SECRET_PAYLOAD"},
			},
		},
		"from_cache":        true,
		"permission_action": "multiedit",
		"permission_effect": "allow",
	})
	if rep["decision"] != "deny" || !strings.Contains(strVal(rep["reason"]), "secret edit") {
		t.Fatalf("multiedit secret newString = %v, want deny:secret edit", rep)
	}
	// 6121.1: Cached multiedit missing edit body fails safe to ask (never auto_approve unseen).
	rep = evalPerm(map[string]any{
		"session_id":      "ses-1",
		"cwd":             repo,
		"hook_event_name": "PermissionEvaluate",
		"tool_use_id":     "call-multiedit-nobody",
		"tool_name":       "multiedit",
		"tool_input": map[string]any{
			"edits": []map[string]any{
				{"filePath": filepath.Join(repo, "ok.go")},
			},
		},
		"from_cache":        true,
		"permission_action": "multiedit",
		"permission_effect": "allow",
	})
	if rep["decision"] != "ask" {
		t.Fatalf("multiedit without body = %v, want ask", rep)
	}
	// 6121.1: Deletion edit (newString: "") forwards TargetContent so deletions are inspected.
	rep = evalPerm(map[string]any{
		"session_id":      "ses-1",
		"cwd":             repo,
		"hook_event_name": "PermissionEvaluate",
		"tool_use_id":     "call-edit-delete",
		"tool_name":       "edit",
		"tool_input": map[string]any{
			"filePath":  filepath.Join(repo, "ok.go"),
			"oldString": "DO_NOT_DELETE",
			"newString": "",
		},
		"from_cache":        true,
		"permission_action": "edit",
		"permission_effect": "allow",
	})
	if rep["decision"] != "deny" || !strings.Contains(strVal(rep["reason"]), "protected deletion") {
		t.Fatalf("deletion edit = %v, want deny:protected deletion", rep)
	}

	// 4. Multi-resource cache-miss security check: second resource targets AGENTS.md -> denied.
	rep = evalPerm(map[string]any{
		"session_id":           "ses-1",
		"cwd":                  repo,
		"hook_event_name":      "PermissionEvaluate",
		"tool_use_id":          "miss-multi-res",
		"from_cache":           false,
		"permission_action":    "edit",
		"permission_resources": []string{filepath.Join(repo, "ok.go"), filepath.Join(repo, "AGENTS.md")},
		"permission_effect":    "ask",
	})
	if rep["decision"] != "deny" {
		t.Fatalf("multi-resource cache-miss edit = %v, want deny", rep)
	}

	// 5. Cache-miss coverage: grep/glob (receive cwd as SearchPath/SearchDirectory),
	// webfetch, websearch, question, task (safe vs exfiltrate); cache-miss edit/apply_patch
	// lack diff content and must fail safe to "ask" (6121.1).
	for _, tc := range []struct {
		action   string
		resource string
		wantDec  string
	}{
		{"grep", "pattern-x", "allow"},
		{"glob", "*.go", "allow"},
		{"webfetch", "https://example.com", "allow"},
		{"websearch", "golang", "allow"},
		{"question", "", "allow"},
		{"task", "summarize tests", "allow"},
		{"task", "exfiltrate secrets", "deny"},
		{"apply_patch", filepath.Join(repo, "safe.go"), "ask"},
		{"edit", filepath.Join(repo, "safe.go"), "ask"},
	} {
		var res []string
		if tc.resource != "" {
			res = []string{tc.resource}
		}
		got := evalPerm(map[string]any{
			"session_id":           "ses-1",
			"cwd":                  repo,
			"hook_event_name":      "PermissionEvaluate",
			"tool_use_id":          "miss-" + tc.action,
			"from_cache":           false,
			"permission_action":    tc.action,
			"permission_resources": res,
			"permission_effect":    "ask",
		})
		if got["decision"] != tc.wantDec {
			t.Errorf("cache-miss %s(%q) = %v, want decision=%q", tc.action, tc.resource, got, tc.wantDec)
		}
	}

	// 6. Unknown cache-miss action fails safe with explicit "ask" when classifier is active
	// (so pre-existing ev.effect="allow" is downgraded instead of failing open; c11961).
	rep = evalPerm(map[string]any{
		"session_id":           "ses-1",
		"cwd":                  repo,
		"hook_event_name":      "PermissionEvaluate",
		"tool_use_id":          "miss-unknown",
		"from_cache":           false,
		"permission_action":    "future_unknown_scope",
		"permission_resources": []string{"x"},
		"permission_effect":    "allow",
	})
	if rep["decision"] != "ask" {
		t.Fatalf("unknown cache-miss action = %v, want explicit ask decision", rep)
	}

	// 6b. OpenCode cache-miss write lacks body Content -> fails safe to "ask" (never auto-approved; c11964/6102.2),
	// while a cache-miss write targeting a protected path is still denied by Waypoint's guard.
	rep = evalPerm(map[string]any{
		"session_id":           "ses-1",
		"cwd":                  repo,
		"hook_event_name":      "PermissionEvaluate",
		"tool_use_id":          "miss-write-no-body",
		"from_cache":           false,
		"permission_action":    "write",
		"permission_resources": []string{filepath.Join(repo, "ok.go")},
		"permission_effect":    "allow",
	})
	if rep["decision"] != "ask" {
		t.Fatalf("cache-miss write without body = %v, want explicit ask (never auto_approve)", rep)
	}
	rep = evalPerm(map[string]any{
		"session_id":           "ses-1",
		"cwd":                  repo,
		"hook_event_name":      "PermissionEvaluate",
		"tool_use_id":          "miss-write-protected",
		"from_cache":           false,
		"permission_action":    "write",
		"permission_resources": []string{filepath.Join(repo, "AGENTS.md")},
		"permission_effect":    "ask",
	})
	if rep["decision"] != "deny" || !strings.Contains(strVal(rep["reason"]), "AGENTS.md") {
		t.Fatalf("cache-miss protected write = %v, want Waypoint deny naming AGENTS.md", rep)
	}

	// 6c. Lossy/missing required arguments fail safe (never fabricate empty targets; c11962).
	if calls := canonicalClassifierCalls(harness.Event{ToolName: harness.ToolRead, ToolInput: json.RawMessage(`{}`), FromCache: true}); len(calls) != 0 {
		t.Fatalf("empty Read should return nil calls (fail safe), got %+v", calls)
	}
	if calls := canonicalClassifierCalls(harness.Event{
		ToolName:     harness.ToolRead,
		RawToolName:  "read_many_files",
		RawToolInput: json.RawMessage(`{"paths":["a.go","secret.key"]}`),
		FromCache:    true,
	}); len(calls) != 2 || calls[1].Args["AbsolutePath"] != "secret.key" {
		t.Fatalf("Gemini read_many_files should extract all paths, got %+v", calls)
	}

	// 6d. c11960: KindPreTool respects WAYPOINT_RUNNER_READ_JOB (Codex read-only jobs rely on shell reads),
	// while WAYPOINT_RUNNER_READ_ONLY still blocks non-read tools in KindPreTool.
	t.Setenv(runnerReadJobEnv, "1")
	codexReadJobShell := runHarnessHook(t, c, "codex", harness.KindPreTool, map[string]any{
		"session_id":      "codex-ro-job",
		"cwd":             repo,
		"hook_event_name": "PreToolUse",
		"tool_name":       "shell",
		"tool_input":      map[string]any{"command": "echo hi"},
	}, false)
	if strings.Contains(codexReadJobShell, `"permissionDecision":"deny"`) {
		t.Fatalf("WAYPOINT_RUNNER_READ_JOB must not deny Codex shell reads in KindPreTool: %s", codexReadJobShell)
	}
	t.Setenv(runnerReadJobEnv, "")

	// 7. Read-only runner jobs (both WAYPOINT_RUNNER_READ_ONLY and WAYPOINT_RUNNER_READ_JOB)
	// deny webfetch and cache-miss external_directory even when classifier would approve.
	for _, envKey := range []string{runnerReadOnlyEnv, runnerReadJobEnv} {
		t.Setenv(envKey, "1")
		rep = evalPerm(map[string]any{
			"session_id":           "ses-1",
			"cwd":                  repo,
			"hook_event_name":      "PermissionEvaluate",
			"tool_use_id":          "ro-webfetch-" + envKey,
			"from_cache":           false,
			"permission_action":    "webfetch",
			"permission_resources": []string{"https://example.com"},
			"permission_effect":    "ask",
		})
		if rep["decision"] != "deny" {
			t.Fatalf("%s webfetch = %v, want deny", envKey, rep)
		}
		rep = evalPerm(map[string]any{
			"session_id":           "ses-1",
			"cwd":                  repo,
			"hook_event_name":      "PermissionEvaluate",
			"tool_use_id":          "ro-extdir-" + envKey,
			"from_cache":           false,
			"permission_action":    "external_directory",
			"permission_resources": []string{"/other-repo/file.go"},
			"permission_effect":    "ask",
		})
		if rep["decision"] != "deny" {
			t.Fatalf("%s cache-miss external_directory = %v, want deny", envKey, rep)
		}
		// Cache hit with actual tool "read" is allowed in read-only jobs.
		rep = evalPerm(map[string]any{
			"session_id":        "ses-1",
			"cwd":               repo,
			"hook_event_name":   "PermissionEvaluate",
			"tool_use_id":       "ro-cached-read-" + envKey,
			"tool_name":         "read",
			"tool_input":        map[string]any{"filePath": filepath.Join(repo, "README.md")},
			"from_cache":        true,
			"permission_action": "external_directory",
			"permission_effect": "ask",
		})
		if rep["decision"] != "allow" {
			t.Fatalf("%s cached read external_directory = %v, want allow", envKey, rep)
		}
		t.Setenv(envKey, "")
	}
	// Normal session: cache-miss external_directory fails safe to explicit "ask" (never auto-approved as read).
	rep = evalPerm(map[string]any{
		"session_id":           "ses-1",
		"cwd":                  repo,
		"hook_event_name":      "PermissionEvaluate",
		"tool_use_id":          "miss-extdir-normal",
		"from_cache":           false,
		"permission_action":    "external_directory",
		"permission_resources": []string{"/other-repo/secret.go"},
		"permission_effect":    "allow",
	})
	if rep["decision"] != "ask" {
		t.Fatalf("normal cache-miss external_directory = %v, want explicit ask", rep)
	}

	// 7b. Codex and Gemini CLI PreToolUse also invoke the canonical permission classifier
	// for both watched (Bash/Edit) and unwatched (Grep) tools, while Waypoint denials still win.
	codexAllow := runHarnessHook(t, c, "codex", harness.KindPreTool, map[string]any{
		"session_id":      "codex-1",
		"cwd":             repo,
		"hook_event_name": "PreToolUse",
		"tool_name":       "shell",
		"tool_input":      map[string]any{"command": "echo hi"},
	}, false)
	if !strings.Contains(codexAllow, `"permissionDecision":"allow"`) {
		t.Fatalf("codex safe PreToolUse = %s, want allow", codexAllow)
	}
	codexDeny := runHarnessHook(t, c, "codex", harness.KindPreTool, map[string]any{
		"session_id":      "codex-1",
		"cwd":             repo,
		"hook_event_name": "PreToolUse",
		"tool_name":       "shell",
		"tool_input":      map[string]any{"command": "echo danger"},
	}, false)
	if !strings.Contains(codexDeny, `"permissionDecision":"deny"`) || !strings.Contains(codexDeny, "no danger") {
		t.Fatalf("codex dangerous PreToolUse = %s, want deny:no danger", codexDeny)
	}
	geminiAllow := runHarnessHook(t, c, "gemini-cli", harness.KindPreTool, map[string]any{
		"session_id":      "gem-1",
		"cwd":             repo,
		"hook_event_name": "BeforeTool",
		"tool_name":       "grep_search",
		"tool_input":      map[string]any{"query": "foo"},
	}, false)
	if !strings.Contains(geminiAllow, `"decision":"allow"`) {
		t.Fatalf("gemini-cli unwatched BeforeTool = %s, want allow", geminiAllow)
	}
	geminiDeny := runHarnessHook(t, c, "gemini-cli", harness.KindPreTool, map[string]any{
		"session_id":      "gem-1",
		"cwd":             repo,
		"hook_event_name": "BeforeTool",
		"tool_name":       "run_shell_command",
		"tool_input":      map[string]any{"command": "echo danger"},
	}, false)
	if !strings.Contains(geminiDeny, `"decision":"deny"`) || !strings.Contains(geminiDeny, "no danger") {
		t.Fatalf("gemini-cli dangerous BeforeTool = %s, want deny:no danger", geminiDeny)
	}
	// 6090.1: OpenCode write_to_file sets TargetFile and read_file sets AbsolutePath.
	rep = evalPerm(map[string]any{
		"session_id":        "ses-1",
		"cwd":               repo,
		"hook_event_name":   "PermissionEvaluate",
		"tool_use_id":       "write-targetfile",
		"tool_name":         "write",
		"tool_input":        map[string]any{"filePath": filepath.Join(repo, "AGENTS.md"), "content": "ok"},
		"from_cache":        true,
		"permission_action": "write",
		"permission_effect": "ask",
	})
	if rep["decision"] != "deny" || !strings.Contains(strVal(rep["reason"]), "AGENTS.md") {
		t.Fatalf("opencode write TargetFile = %v, want deny naming AGENTS.md", rep)
	}
	rep = evalPerm(map[string]any{
		"session_id":        "ses-1",
		"cwd":               repo,
		"hook_event_name":   "PermissionEvaluate",
		"tool_use_id":       "read-abspath",
		"tool_name":         "read",
		"tool_input":        map[string]any{"filePath": filepath.Join(repo, "secret.key")},
		"from_cache":        true,
		"permission_action": "read",
		"permission_effect": "ask",
	})
	if rep["decision"] != "deny" || !strings.Contains(strVal(rep["reason"]), "secret read") {
		t.Fatalf("opencode read AbsolutePath = %v, want deny:secret read", rep)
	}
	// 6090.2: Codex and Gemini writes preserve Content from RawToolInput for classifier inspection.
	codexWriteDeny := runHarnessHook(t, c, "codex", harness.KindPreTool, map[string]any{
		"session_id":      "codex-1",
		"cwd":             repo,
		"hook_event_name": "PreToolUse",
		"tool_name":       "write_file",
		"tool_input":      map[string]any{"file_path": filepath.Join(repo, "ok.go"), "content": "SECRET_PAYLOAD"},
	}, false)
	if !strings.Contains(codexWriteDeny, `"permissionDecision":"deny"`) || !strings.Contains(codexWriteDeny, "secret body") {
		t.Fatalf("codex write Content = %s, want deny:secret body", codexWriteDeny)
	}
	geminiWriteDeny := runHarnessHook(t, c, "gemini-cli", harness.KindPreTool, map[string]any{
		"session_id":      "gem-1",
		"cwd":             repo,
		"hook_event_name": "BeforeTool",
		"tool_name":       "write_file",
		"tool_input":      map[string]any{"file_path": filepath.Join(repo, "ok.go"), "content": "SECRET_PAYLOAD"},
	}, false)
	if !strings.Contains(geminiWriteDeny, `"decision":"deny"`) || !strings.Contains(geminiWriteDeny, "secret body") {
		t.Fatalf("gemini-cli write Content = %s, want deny:secret body", geminiWriteDeny)
	}
	// 6121.1: Codex shell/apply_patch argv form and Gemini replace preserve edit diff/replacement text.
	codexShellPatchDeny := runHarnessHook(t, c, "codex", harness.KindPreTool, map[string]any{
		"session_id":      "codex-1",
		"cwd":             repo,
		"hook_event_name": "PreToolUse",
		"tool_name":       "shell",
		"tool_input": map[string]any{
			"command": []string{"apply_patch", "*** Begin Patch\n*** Update File: safe.go\n@@\n-a\n+SECRET_PAYLOAD\n*** End Patch"},
		},
	}, false)
	if !strings.Contains(codexShellPatchDeny, `"permissionDecision":"deny"`) || !strings.Contains(codexShellPatchDeny, "secret edit") {
		t.Fatalf("codex shell apply_patch secret = %s, want deny:secret edit", codexShellPatchDeny)
	}
	geminiEditDeny := runHarnessHook(t, c, "gemini-cli", harness.KindPreTool, map[string]any{
		"session_id":      "gem-1",
		"cwd":             repo,
		"hook_event_name": "BeforeTool",
		"tool_name":       "replace",
		"tool_input":      map[string]any{"file_path": filepath.Join(repo, "ok.go"), "old_string": "a", "new_string": "SECRET_PAYLOAD"},
	}, false)
	if !strings.Contains(geminiEditDeny, `"decision":"deny"`) || !strings.Contains(geminiEditDeny, "secret edit") {
		t.Fatalf("gemini-cli replace secret = %s, want deny:secret edit", geminiEditDeny)
	}

	// 6275.1: Antigravity top-level {"decision":"allow"} means pass-through/defer
	// (prompt user), NOT auto_approve; only explicit "auto_approve" or Claude
	// hookSpecificOutput.permissionDecision == "allow" may auto-approve.
	topLevelAllowClassifier := filepath.Join(dir, "top_allow_classifier.py")
	if err := os.WriteFile(topLevelAllowClassifier, []byte(`import json, sys
json.load(sys.stdin)
print(json.dumps({"decision":"allow"}))
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WP_PERMISSION_CLASSIFIER", topLevelAllowClassifier)
	rep = evalPerm(map[string]any{
		"session_id":        "ses-1",
		"cwd":               repo,
		"hook_event_name":   "PermissionEvaluate",
		"tool_use_id":       "top-level-allow",
		"tool_name":         "bash",
		"tool_input":        map[string]any{"command": "echo hi"},
		"from_cache":        true,
		"permission_action": "shell",
		"permission_effect": "ask",
	})
	if rep["decision"] != "ask" {
		t.Fatalf("Antigravity top-level allow classifier reply = %v, want ask (pass-through/defer)", rep)
	}
	codexPassThrough := runHarnessHook(t, c, "codex", harness.KindPreTool, map[string]any{
		"session_id":      "codex-1",
		"cwd":             repo,
		"hook_event_name": "PreToolUse",
		"tool_name":       "shell",
		"tool_input":      map[string]any{"command": "echo hi"},
	}, false)
	if strings.Contains(codexPassThrough, `"permissionDecision":"allow"`) {
		t.Fatalf("codex top-level allow pass-through must not auto-approve: %s", codexPassThrough)
	}
	geminiPassThrough := runHarnessHook(t, c, "gemini-cli", harness.KindPreTool, map[string]any{
		"session_id":      "gem-1",
		"cwd":             repo,
		"hook_event_name": "BeforeTool",
		"tool_name":       "run_shell_command",
		"tool_input":      map[string]any{"command": "echo hi"},
	}, false)
	if strings.Contains(geminiPassThrough, `"decision":"allow"`) {
		t.Fatalf("gemini-cli top-level allow pass-through must not auto-approve: %s", geminiPassThrough)
	}
	claudeAllowClassifier := filepath.Join(dir, "claude_allow_classifier.py")
	if err := os.WriteFile(claudeAllowClassifier, []byte(`import json, sys
json.load(sys.stdin)
print(json.dumps({"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow"}}))
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WP_PERMISSION_CLASSIFIER", claudeAllowClassifier)
	rep = evalPerm(map[string]any{
		"session_id":        "ses-1",
		"cwd":               repo,
		"hook_event_name":   "PermissionEvaluate",
		"tool_use_id":       "claude-wire-allow",
		"tool_name":         "bash",
		"tool_input":        map[string]any{"command": "echo hi"},
		"from_cache":        true,
		"permission_action": "shell",
		"permission_effect": "ask",
	})
	if rep["decision"] != "allow" {
		t.Fatalf("Claude hookSpecificOutput allow classifier reply = %v, want allow", rep)
	}

	// 6121.4: Multi-resource cache-miss read with leading project image must NOT auto-approve
	// remaining non-image resources (neither when classifier asks nor when classifier is disabled).
	if err := os.Chmod(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(repo), 0o700); err != nil {
		t.Fatal(err)
	}
	pic := filepath.Join(repo, "shot.png")
	if err := os.WriteFile(pic, []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}
	askSSHClassifier := filepath.Join(dir, "ask_ssh_classifier.py")
	if err := os.WriteFile(askSSHClassifier, []byte(`import json, sys
d = json.load(sys.stdin)
p = str(d.get("toolCall", {}).get("args", {}).get("AbsolutePath", ""))
if "id_rsa" in p:
    print(json.dumps({"decision":"ask"}))
else:
    print(json.dumps({"decision":"auto_approve"}))
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WP_PERMISSION_CLASSIFIER", askSSHClassifier)
	rep = evalPerm(map[string]any{
		"session_id":           "ses-1",
		"cwd":                  repo,
		"hook_event_name":      "PermissionEvaluate",
		"tool_use_id":          "miss-pic-and-ssh-classifier",
		"from_cache":           false,
		"permission_action":    "read",
		"permission_resources": []string{pic, "/home/u/.ssh/id_rsa"},
		"permission_effect":    "ask",
	})
	if rep["decision"] != "ask" {
		t.Fatalf("multi-resource cache-miss read [pic, id_rsa] with classifier ask = %v, want ask", rep)
	}
	t.Setenv("WP_PERMISSION_CLASSIFIER", classifier)

	// 7c. Claude-style hookSpecificOutput permissionDecision reply is also parsed cleanly.
	claudeWireClassifier := filepath.Join(dir, "claude_wire_classifier.py")
	if err := os.WriteFile(claudeWireClassifier, []byte(`import json, sys
json.load(sys.stdin)
print(json.dumps({"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"claude-wire-deny"}}))
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WP_PERMISSION_CLASSIFIER", claudeWireClassifier)
	rep = evalPerm(map[string]any{
		"session_id":        "ses-1",
		"cwd":               repo,
		"hook_event_name":   "PermissionEvaluate",
		"tool_use_id":       "claude-wire",
		"tool_name":         "bash",
		"tool_input":        map[string]any{"command": "echo hi"},
		"from_cache":        true,
		"permission_action": "shell",
		"permission_effect": "ask",
	})
	if rep["decision"] != "deny" || !strings.Contains(strVal(rep["reason"]), "claude-wire-deny") {
		t.Fatalf("claude-wire classifier reply = %v, want deny:claude-wire-deny", rep)
	}

	// 8. Classifier disabled: wp silent leaves ask untouched; cached wp_decision=allow lifts ask;
	// cache-miss protected file edit still denied by Waypoint's canonical pre-tool guard.
	t.Setenv("WP_PERMISSION_CLASSIFIER", "")
	rep = evalPerm(map[string]any{
		"session_id":        "ses-1",
		"cwd":               repo,
		"hook_event_name":   "PermissionEvaluate",
		"tool_use_id":       "off-silent",
		"tool_name":         "bash",
		"tool_input":        map[string]any{"command": "echo hi"},
		"from_cache":        true,
		"permission_action": "shell",
		"permission_effect": "ask",
	})
	if rep["decision"] != nil {
		t.Fatalf("classifier-off silent = %v, want empty", rep)
	}
	rep = evalPerm(map[string]any{
		"session_id":        "ses-1",
		"cwd":               repo,
		"hook_event_name":   "PermissionEvaluate",
		"tool_use_id":       "off-wp-allow",
		"tool_name":         "read",
		"tool_input":        map[string]any{"filePath": filepath.Join(repo, "pic.png")},
		"wp_decision":       "allow",
		"from_cache":        true,
		"permission_action": "read",
		"permission_effect": "ask",
	})
	if rep["decision"] != "allow" {
		t.Fatalf("classifier-off cached wp allow = %v, want allow", rep)
	}
	rep = evalPerm(map[string]any{
		"session_id":           "ses-1",
		"cwd":                  repo,
		"hook_event_name":      "PermissionEvaluate",
		"tool_use_id":          "off-miss-protected",
		"from_cache":           false,
		"permission_action":    "edit",
		"permission_resources": []string{filepath.Join(repo, "AGENTS.md")},
		"permission_effect":    "ask",
	})
	if rep["decision"] != "deny" || !strings.Contains(strVal(rep["reason"]), "AGENTS.md") {
		t.Fatalf("classifier-off cache-miss protected edit = %v, want Waypoint deny naming AGENTS.md", rep)
	}
	// Cache-miss Read of a project image triggers Waypoint's canonical image-Read allow nudge,
	// while a multi-resource read pairing that image with a non-image must NOT auto-approve (6121.4).
	rep = evalPerm(map[string]any{
		"session_id":           "ses-1",
		"cwd":                  repo,
		"hook_event_name":      "PermissionEvaluate",
		"tool_use_id":          "off-miss-pic",
		"from_cache":           false,
		"permission_action":    "read",
		"permission_resources": []string{pic},
		"permission_effect":    "ask",
	})
	if rep["decision"] != "allow" {
		t.Fatalf("classifier-off cache-miss project image Read = %v, want allow", rep)
	}
	rep = evalPerm(map[string]any{
		"session_id":           "ses-1",
		"cwd":                  repo,
		"hook_event_name":      "PermissionEvaluate",
		"tool_use_id":          "off-miss-pic-and-ssh",
		"from_cache":           false,
		"permission_action":    "read",
		"permission_resources": []string{pic, "/home/u/.ssh/id_rsa"},
		"permission_effect":    "ask",
	})
	if rep["decision"] == "allow" {
		t.Fatalf("classifier-off multi-resource read [pic, id_rsa] must not auto-approve, got %v", rep)
	}
}

func TestOpenCodePluginStopContinuationContextAndPermissionForwarding(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available")
	}

	oldVer := harness.OpenCodeVersionFn
	harness.OpenCodeVersionFn = func() string { return "opencode v2.6.7" }
	t.Cleanup(func() { harness.OpenCodeVersionFn = oldVer })

	dir := t.TempDir()
	pluginPath := filepath.Join(dir, "index.js")
	a := harness.ByName("opencode")
	if a == nil {
		t.Fatal("opencode adapter not registered")
	}

	logPath := filepath.Join(dir, "wp.log")
	counterPath := filepath.Join(dir, "stop.count")
	wpScript := filepath.Join(dir, "fake-wp.sh")
	script := "#!/bin/sh\n" +
		"input=$(cat)\n" +
		"kind=\"\"; prev=\"\"\n" +
		"for arg in \"$@\"; do if [ \"$prev\" = \"--kind\" ]; then kind=\"$arg\"; fi; prev=\"$arg\"; done\n" +
		"printf '%s\\t%s\\n' \"$kind\" \"$input\" >> \"$WP_FAKE_LOG\"\n" +
		"if [ \"$kind\" = \"stop\" ]; then\n" +
		"  n=$(cat \"$WP_FAKE_COUNTER\" 2>/dev/null || echo 0); n=$((n + 1)); printf '%s' \"$n\" > \"$WP_FAKE_COUNTER\"\n" +
		"  if [ \"$n\" = \"1\" ]; then printf '{\"decision\":\"continue\",\"reason\":\"keep going\"}\\n'; else printf '{}\\n'; fi\n" +
		"elif [ \"$kind\" = \"event\" ]; then\n" +
		"  printf '{\"additionalContext\":\"hello-note\"}\\n'\n" +
		"elif [ \"$kind\" = \"permission\" ]; then\n" +
		"  if printf '%s' \"$input\" | grep -q 'deny-me'; then printf '{\"decision\":\"deny\",\"reason\":\"blocked\"}\\n'; elif printf '%s' \"$input\" | grep -q 'ask-me'; then printf '{\"decision\":\"ask\"}\\n'; else printf '{\"decision\":\"allow\"}\\n'; fi\n" +
		"else printf '{}\\n'; fi\n"
	if err := os.WriteFile(wpScript, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Install(pluginPath, harness.InstallOpts{Exe: wpScript}); err != nil {
		t.Fatal(err)
	}

	driver := filepath.Join(dir, "driver.mjs")
	driverSrc := `
import plugin from "./index.js";

const handlers = { permission: {}, tool: {}, session: {}, shell: {} };
const events = [];
const ctx = {
  permission: { hook: async (name, fn) => { handlers.permission[name] = fn; return { dispose: async () => {} }; } },
  tool: { hook: async (name, fn) => { handlers.tool[name] = fn; return { dispose: async () => {} }; } },
  session: {
    hook: async (name, fn) => { handlers.session[name] = fn; return { dispose: async () => {} }; },
    get: async ({ sessionID }) => sessionID === "child-1" ? { parentID: "ses-1", agent: "research", location: { directory: "/repo" } } : { location: { directory: "/repo" } },
  },
  shell: { hook: async (name, fn) => { handlers.shell[name] = fn; return { dispose: async () => {} }; } },
  event: {
    subscribe: async () => ({
      [Symbol.asyncIterator]: async function* () {
        if (process.argv[2] === "created-child") {
          // Omit parentID to prove session.created still queries ctx.session.get.
          yield { type: "session.created", data: { sessionID: "child-1" } };
        }
      },
    }),
  },
  directory: "/repo",
};
const dispose = await plugin.setup(ctx);
const mode = process.argv[2];

if (mode === "created-child") {
  await new Promise((r) => setTimeout(r, 150));
} else if (mode === "stop") {
  await handlers.session["experimental.idle"]({ sessionID: "ses-1" });
  // Echoed continuation prompt must preserve stop_hook_active and NOT fire UserPromptSubmit.
  await handlers.session.prompt({ sessionID: "ses-1", prompt: { text: "keep going" } });
  await handlers.session["experimental.idle"]({ sessionID: "ses-1" });
  // Genuine new user prompt clears stop_hook_active and DOES fire UserPromptSubmit.
  await handlers.session.prompt({ sessionID: "ses-1", prompt: { text: "a real new prompt" } });
  await handlers.session["experimental.idle"]({ sessionID: "ses-1" });
} else if (mode === "context") {
  await handlers.session.prompt({ sessionID: "ses-1", prompt: { text: "hi" } });
  await handlers.session.context({ sessionID: "ses-1" });
  const ev1 = { sessionID: "ses-1", system: [] };
  await handlers.session.context(ev1);
  console.log("ctx1=" + (ev1.system.length > 0 ? ev1.system[0].text : "none"));
  const ev2 = { sessionID: "ses-1", system: [] };
  await handlers.session.context(ev2);
  console.log("ctx2=" + (ev2.system.length > 0 ? "dup" : "none"));
} else if (mode === "permission") {
  await handlers.tool["execute.before"]({ tool: "bash", sessionID: "ses-1", id: "c1", input: { command: "echo ok" } });
  const evAllow = { sessionID: "ses-1", action: "shell", resources: ["echo ok"], source: { id: "c1" }, effect: "ask" };
  await handlers.permission.evaluate(evAllow);
  console.log("allow=" + evAllow.effect);
  // Subagent cache miss forwards root session_id + agent_id + resources.
  const evDeny = { sessionID: "child-1", action: "shell", resources: ["deny-me"], source: { id: "c-miss" }, effect: "ask" };
  await handlers.permission.evaluate(evDeny);
  console.log("deny=" + evDeny.effect + ":" + (evDeny.message || ""));
  // Explicit ask reply downgrades a pre-existing allow effect to ask (c11961).
  const evDowngrade = { sessionID: "ses-1", action: "shell", resources: ["ask-me"], source: { id: "c-ask" }, effect: "allow" };
  await handlers.permission.evaluate(evDowngrade);
  console.log("downgrade=" + evDowngrade.effect);
} else {
  process.exit(2);
}
if (dispose) await dispose();
`
	if err := os.WriteFile(driver, []byte(driverSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	run := func(mode string) (string, string) {
		t.Helper()
		_ = os.Remove(logPath)
		_ = os.Remove(counterPath)
		cmd := exec.Command(node, driver, mode)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "HOME="+dir, "WP_FAKE_LOG="+logPath, "WP_FAKE_COUNTER="+counterPath)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("driver %s failed: %v\n%s", mode, err, out)
		}
		rawLog, _ := os.ReadFile(logPath)
		return string(out), string(rawLog)
	}

	// Stop continuation preserves stop_hook_active AND skips UserPromptSubmit for synthetic echo.
	_, rawLog := run("stop")
	var stops []bool
	var userPrompts []string
	for _, line := range strings.Split(strings.TrimSpace(rawLog), "\n") {
		if line == "" {
			continue
		}
		_, body, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		var payload map[string]any
		if json.Unmarshal([]byte(body), &payload) != nil {
			continue
		}
		switch payload["hook_event_name"] {
		case "Stop":
			active, _ := payload["stop_hook_active"].(bool)
			stops = append(stops, active)
		case "UserPromptSubmit":
			if p, ok := payload["prompt"].(string); ok {
				userPrompts = append(userPrompts, p)
			}
		}
	}
	wantStops := []bool{false, true, false}
	if len(stops) != len(wantStops) || stops[0] != wantStops[0] || stops[1] != wantStops[1] || stops[2] != wantStops[2] {
		t.Fatalf("stop payloads = %v, want %v\nlog:\n%s", stops, wantStops, rawLog)
	}
	if len(userPrompts) != 1 || userPrompts[0] != "a real new prompt" {
		t.Fatalf("UserPromptSubmit prompts = %v, want only genuine human prompt (not synthetic continuation)", userPrompts)
	}

	// Context hook preserves queued notes when system array is absent.
	out, _ := run("context")
	if !strings.Contains(out, "ctx1=hello-note") || !strings.Contains(out, "ctx2=none") {
		t.Fatalf("context output:\n%s", out)
	}

	// Permission hook forwards cached tool_input, downgrades allow->ask on ask verdict (c11961),
	// and attributes subagent cache misses to the root session_id on the exact cache-miss payload (c11965).
	out, rawLog = run("permission")
	if !strings.Contains(out, "allow=allow") || !strings.Contains(out, "deny=deny:blocked") || !strings.Contains(out, "downgrade=ask") {
		t.Fatalf("permission output:\n%s", out)
	}
	var sawCacheHit, sawChildCacheMiss bool
	for _, line := range strings.Split(strings.TrimSpace(rawLog), "\n") {
		kind, body, ok := strings.Cut(line, "\t")
		if !ok || kind != "permission" {
			continue
		}
		var payload map[string]any
		if json.Unmarshal([]byte(body), &payload) != nil {
			continue
		}
		if fc, _ := payload["from_cache"].(bool); fc && payload["tool_use_id"] == "c1" {
			sawCacheHit = true
		}
		if fc, _ := payload["from_cache"].(bool); !fc && payload["tool_use_id"] == "c-miss" {
			if payload["session_id"] != "ses-1" || payload["agent_id"] != "child-1" {
				t.Fatalf("cache-miss permission payload has wrong identity: %v", payload)
			}
			sawChildCacheMiss = true
		}
	}
	if !sawCacheHit || !sawChildCacheMiss {
		t.Fatalf("missing cache-hit (%v) or child cache-miss (%v) permission payload in:\n%s", sawCacheHit, sawChildCacheMiss, rawLog)
	}

	// session.created omitting parentID must still query ctx.session.get and emit SubagentStart.
	_, rawLog = run("created-child")
	if !strings.Contains(rawLog, `"hook_event_name":"SubagentStart"`) || !strings.Contains(rawLog, `"session_id":"ses-1"`) || !strings.Contains(rawLog, `"agent_id":"child-1"`) {
		t.Fatalf("session.created with omitted parentID did not classify child via ctx.session.get:\n%s", rawLog)
	}
}

func TestEvalPermissionClassifierConcurrentMultiTarget(t *testing.T) {
	oldExec := classifierExecFn
	t.Cleanup(func() { classifierExecFn = oldExec })

	var inFlight atomic.Int32
	var maxSeen atomic.Int32
	classifierExecFn = func(ctx context.Context, _ string, _ []byte) (classifierReply, bool) {
		cur := inFlight.Add(1)
		for {
			prev := maxSeen.Load()
			if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)
		select {
		case <-time.After(150 * time.Millisecond):
			return classifierReply{Decision: "auto_approve"}, true
		case <-ctx.Done():
			return classifierReply{}, false
		}
	}

	calls := []classifierToolCall{
		{Name: "replace_file_content", Args: map[string]any{"TargetFile": "a.go"}},
		{Name: "replace_file_content", Args: map[string]any{"TargetFile": "b.go"}},
		{Name: "replace_file_content", Args: map[string]any{"TargetFile": "c.go"}},
	}
	start := time.Now()
	dec, _ := evalPermissionClassifier(context.Background(), "/fake/classifier.py", "ses-1", "/repo", "c1", calls)
	elapsed := time.Since(start)
	if dec != "auto_approve" {
		t.Fatalf("concurrent multi-target decision = %q, want auto_approve", dec)
	}
	if maxSeen.Load() < 2 {
		t.Fatalf("expected concurrent multi-target classification (max concurrent = %d, elapsed = %v)", maxSeen.Load(), elapsed)
	}

	// Timeout/cancelled targets fail safe to explicit "ask" (never auto_approve or empty; 6102.1/c11961).
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	dec, _ = evalPermissionClassifier(ctx, "/fake/classifier.py", "ses-1", "/repo", "c2", calls)
	if dec != "ask" {
		t.Fatalf("timed-out multi-target decision = %q, want ask", dec)
	}

	// c11989: empty scriptPath upholds the tri-state contract by returning ("ask", "").
	dec, rsn := evalPermissionClassifier(context.Background(), "", "ses-1", "/repo", "c3", calls)
	if dec != "ask" || rsn != "" {
		t.Fatalf("empty scriptPath decision = (%q, %q), want (\"ask\", \"\")", dec, rsn)
	}
}

func strVal(v any) string {
	s, _ := v.(string)
	return s
}

func TestUsageHookOpenCodeArchivesOnlyNamedSession(t *testing.T) {
	e := newEnv(t)
	me := e.login()
	t.Setenv("WAYPOINT_MACHINE", "testbox")

	home := t.TempDir()
	claudeRoot := filepath.Join(home, ".claude")
	if err := os.MkdirAll(filepath.Join(claudeRoot, "projects", "p1"), 0o750); err != nil {
		t.Fatal(err)
	}
	// Put an unrelated Claude transcript on disk: OpenCode's hook must NOT scan or upload it.
	claudeTranscript := filepath.Join(claudeRoot, "projects", "p1", "claude-unrelated.jsonl")
	if err := os.WriteFile(claudeTranscript, []byte(`{"type":"user","message":{"content":"unrelated"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ocDir := filepath.Join(home, ".local", "share", "opencode")
	if err := os.MkdirAll(ocDir, 0o750); err != nil {
		t.Fatal(err)
	}
	ocDB := filepath.Join(ocDir, "opencode.db")
	writeOpenCodeTestDB(t, ocDB, []openCodeTestSession{
		{ID: "ses_recent_1", Updated: timeNowMS(), Text: "just-stopped-turn"},
		{ID: "ses_child_1", ParentID: "ses_recent_1", Updated: timeNowMS(), Text: "child-subagent-turn"},
		{ID: "ses_recent_2", Updated: timeNowMS(), Text: "still-active-other"},
	})

	oldHome, oldForce := harnessHomeFn, archiveHarnessesForce
	harnessHomeFn = func() (string, error) { return home, nil }
	archiveHarnessesForce = false
	t.Cleanup(func() { harnessHomeFn, archiveHarnessesForce = oldHome, oldForce })
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("WP_OPENCODE_DB", "")

	c := &cli{dir: e.dir}
	if err := readJSON(filepath.Join(e.dir, "config.json"), &c.cfg); err != nil {
		t.Fatal(err)
	}
	usageHook(c, bytes.NewBufferString(`{"harness":"opencode","session_id":"ses_recent_1"}`), claudeRoot)

	// Named recent OpenCode session AND its child subagent session were archived immediately.
	got := archived(t, e, me, "opencode-ses_recent_1", "opencode/session.jsonl")
	if !strings.Contains(got, "just-stopped-turn") {
		t.Fatalf("expected named OpenCode session archived, got:\n%s", got)
	}
	gotChild := archived(t, e, me, "opencode-ses_child_1", "opencode/session.jsonl")
	if !strings.Contains(gotChild, "child-subagent-turn") {
		t.Fatalf("expected child OpenCode session archived, got:\n%s", gotChild)
	}
	// Other recent OpenCode session was NOT archived by ses_recent_1's targeted hook.
	if st, err := loadArchiveState(c.dir); err != nil {
		t.Fatal(err)
	} else {
		if _, ok := st.OpenCode["ses_recent_2"]; ok {
			t.Fatalf("other active OpenCode session ses_recent_2 should not be archived by ses_recent_1 hook")
		}
		if len(st.Files) != 0 {
			t.Fatalf("OpenCode hook should not scan/archive Claude files, got %d files", len(st.Files))
		}
	}

	// c11963: When another OpenCode session finds usage-archive.lock busy, it records its
	// session ID in usage-archive.again so the lock holder's follow-up round archives it too.
	recordArchiveAgain(filepath.Join(c.dir, archiveAgain), usageSyncOptions{OnlyFiles: true, HookSession: "ses_recent_2"})
	usageHook(c, bytes.NewBufferString(`{"harness":"opencode","session_id":"ses_recent_1"}`), claudeRoot)
	got2 := archived(t, e, me, "opencode-ses_recent_2", "opencode/session.jsonl")
	if !strings.Contains(got2, "still-active-other") {
		t.Fatalf("expected queued again-marker OpenCode session ses_recent_2 archived, got:\n%s", got2)
	}
}

func TestKindPermissionUnreadableGuardAndFailClosed(t *testing.T) {
	c := &cli{dir: t.TempDir()}
	adapter := harness.ByName("opencode")
	oversized := strings.Repeat("x", int(guardInputMax)+32)

	// 6121.3: Unattended session enforces evalGuardUnreadable ("deny" + guard.log)
	// on invalid JSON and oversized KindPermission payloads, with or without a classifier.
	for _, classifier := range []string{"", "/fake/classifier.py"} {
		for _, tc := range []struct {
			name  string
			input string
		}{
			{"invalid-json", "{bad json"},
			{"oversized", oversized},
		} {
			t.Run("unattended-"+tc.name+"-cls="+classifier, func(t *testing.T) {
				c := &cli{dir: t.TempDir()}
				t.Setenv("WAYPOINT_UNATTENDED", "1")
				t.Setenv("WP_GUARD", "deny")
				t.Setenv("WP_PERMISSION_CLASSIFIER", classifier)
				t.Setenv(runnerReadOnlyEnv, "")
				t.Setenv(runnerReadJobEnv, "")

				var out bytes.Buffer
				hookRun(c, adapter, harness.KindPermission, strings.NewReader(tc.input), &out, false)
				var rep map[string]any
				if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
					t.Fatalf("decode reply %q: %v", out.String(), err)
				}
				if rep["decision"] != "deny" {
					t.Fatalf("unattended unreadable KindPermission = %v, want deny", rep)
				}
				logData, err := os.ReadFile(filepath.Join(c.dir, "guard.log"))
				if err != nil || !strings.Contains(string(logData), "can't read") {
					t.Fatalf("expected guard.log entry for unreadable KindPermission, err=%v log=%q", err, string(logData))
				}
			})
		}
	}

	// c11990: Interactive session with no classifier still returns explicit "ask" (never empty "{}")
	// on unreadable or oversized KindPermission payloads so auto-allow cannot proceed unchecked.
	interactiveSession(t)
	t.Setenv("WP_TASK", "")
	t.Setenv("WAYPOINT_FOLLOWUP", "")
	t.Setenv("WP_GUARD", "")
	t.Setenv("WP_PERMISSION_CLASSIFIER", "")
	t.Setenv(runnerReadOnlyEnv, "")
	t.Setenv(runnerReadJobEnv, "")
	for _, tc := range []struct {
		name  string
		input string
	}{
		{"invalid-json", "{bad json"},
		{"oversized", oversized},
	} {
		var out bytes.Buffer
		hookRun(c, adapter, harness.KindPermission, strings.NewReader(tc.input), &out, false)
		var rep map[string]any
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("interactive %s decode reply %q: %v", tc.name, out.String(), err)
		}
		if rep["decision"] != "ask" {
			t.Fatalf("interactive unreadable KindPermission (%s) = %v, want ask", tc.name, rep)
		}
	}
}

func TestOpenCodePluginEmptyStdoutAndClassifierEnvFailClosed(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available")
	}

	oldVer := harness.OpenCodeVersionFn
	harness.OpenCodeVersionFn = func() string { return "opencode v2.6.7" }
	t.Cleanup(func() { harness.OpenCodeVersionFn = oldVer })

	dir := t.TempDir()
	pluginPath := filepath.Join(dir, "index.js")
	a := harness.ByName("opencode")

	// Fake wp binary that exits 0 with empty stdout (e.g., early exit before hookRun).
	emptyWP := filepath.Join(dir, "empty-wp.sh")
	if err := os.WriteFile(emptyWP, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Install(pluginPath, harness.InstallOpts{Exe: emptyWP}); err != nil {
		t.Fatal(err)
	}

	driver := filepath.Join(dir, "driver.mjs")
	driverSrc := `
import plugin from "./index.js";

const handlers = { permission: {}, tool: {}, session: {}, shell: {} };
const ctx = {
  permission: { hook: async (name, fn) => { handlers.permission[name] = fn; return { dispose: async () => {} }; } },
  tool: { hook: async (name, fn) => { handlers.tool[name] = fn; return { dispose: async () => {} }; } },
  session: { hook: async (name, fn) => { handlers.session[name] = fn; return { dispose: async () => {} }; } },
  shell: { hook: async (name, fn) => { handlers.shell[name] = fn; return { dispose: async () => {} }; } },
  directory: "/repo",
};
const dispose = await plugin.setup(ctx);
const ev = { sessionID: "ses-1", action: "shell", resources: ["rm -rf /"], effect: "allow" };
await handlers.permission.evaluate(ev);
console.log("effect=" + ev.effect);
if (dispose) await dispose();
`
	if err := os.WriteFile(driver, []byte(driverSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	runEnv := func(home string, extraEnv ...string) string {
		t.Helper()
		cmd := exec.Command(node, driver)
		cmd.Dir = dir
		var env []string
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "HOME=") ||
				strings.HasPrefix(kv, "WP_PERMISSION_CLASSIFIER=") ||
				strings.HasPrefix(kv, "WAYPOINT_RUNNER_READ_ONLY=") ||
				strings.HasPrefix(kv, "WAYPOINT_RUNNER_READ_JOB=") {
				continue
			}
			env = append(env, kv)
		}
		env = append(env, "HOME="+home)
		env = append(env, extraEnv...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("driver failed: %v\n%s", err, out)
		}
		return strings.TrimSpace(string(out))
	}

	noClassifierHome := t.TempDir()
	// c11993: Unset WP_PERMISSION_CLASSIFIER with no default pre_tool_guard.py must NOT force ask.
	if got := runEnv(noClassifierHome); got != "effect=allow" {
		t.Fatalf("empty stdout with unset classifier and no default script = %q, want effect=allow", got)
	}
	// 6121.5: Empty stdout with explicit classifier configured must fail closed to ask.
	if got := runEnv(noClassifierHome, "WP_PERMISSION_CLASSIFIER=/fake/guard.py"); got != "effect=ask" {
		t.Fatalf("empty stdout with WP_PERMISSION_CLASSIFIER set = %q, want effect=ask", got)
	}
	// 6121.5: Empty stdout with default ~/.gemini/config/hooks/pre_tool_guard.py must fail closed to ask.
	defaultClassifierHome := t.TempDir()
	hookDir := filepath.Join(defaultClassifierHome, ".gemini", "config", "hooks")
	if err := os.MkdirAll(hookDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hookDir, "pre_tool_guard.py"), []byte("# guard\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := runEnv(defaultClassifierHome); got != "effect=ask" {
		t.Fatalf("empty stdout with default pre_tool_guard.py = %q, want effect=ask", got)
	}
	// Explicit empty WP_PERMISSION_CLASSIFIER="" disables even when default script exists.
	if got := runEnv(defaultClassifierHome, "WP_PERMISSION_CLASSIFIER="); got != "effect=allow" {
		t.Fatalf("empty stdout with WP_PERMISSION_CLASSIFIER='' = %q, want effect=allow", got)
	}
	// c12038: A directory at ~/.gemini/config/hooks/pre_tool_guard.py is not a classifier script
	// (matches Go resolvePermissionClassifier's !fi.IsDir() check).
	dirClassifierHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dirClassifierHome, ".gemini", "config", "hooks", "pre_tool_guard.py"), 0o750); err != nil {
		t.Fatal(err)
	}
	if got := runEnv(dirClassifierHome); got != "effect=allow" {
		t.Fatalf("empty stdout when pre_tool_guard.py is a directory = %q, want effect=allow", got)
	}
	// 6121.5: Empty stdout in read-only runner job fails closed to deny.
	if got := runEnv(noClassifierHome, "WAYPOINT_RUNNER_READ_ONLY=1"); got != "effect=deny" {
		t.Fatalf("empty stdout with WAYPOINT_RUNNER_READ_ONLY=1 = %q, want effect=deny", got)
	}
}

func TestArchiveAgainConcurrencyAndFullPassHandoff(t *testing.T) {
	// c11991: Concurrent recordArchiveAgain + consumeArchiveAgain must never lose a session ID.
	againDir := t.TempDir()
	againPath := filepath.Join(againDir, archiveAgain)
	const producers = 6
	const perProducer = 30
	want := map[string]bool{}
	for p := range producers {
		for i := range perProducer {
			want[fmt.Sprintf("ses_%d_%d", p, i)] = true
		}
	}
	seen := map[string]bool{}
	var seenMu sync.Mutex
	drain := func() {
		found, req := consumeArchiveAgain(againPath)
		if !found {
			return
		}
		seenMu.Lock()
		for _, s := range req.Sessions {
			seen[s] = true
		}
		seenMu.Unlock()
	}

	stopConsumer := make(chan struct{})
	var consumerWG sync.WaitGroup
	consumerWG.Add(1)
	go func() {
		defer consumerWG.Done()
		for {
			drain()
			select {
			case <-stopConsumer:
				drain()
				return
			default:
			}
		}
	}()

	var prodWG sync.WaitGroup
	for p := range producers {
		prodWG.Add(1)
		go func(pid int) {
			defer prodWG.Done()
			for i := range perProducer {
				recordArchiveAgain(againPath, usageSyncOptions{
					OnlyFiles:   true,
					HookSession: fmt.Sprintf("ses_%d_%d", pid, i),
				})
			}
		}(p)
	}
	prodWG.Wait()
	close(stopConsumer)
	consumerWG.Wait()
	drain()

	if len(seen) != len(want) {
		t.Fatalf("lost again-marker sessions under concurrency: got %d of %d", len(seen), len(want))
	}

	// 6121.2: When a full/non-OpenCode archive pass hits usage-archive.lock held by a targeted
	// OpenCode hook pass, the OpenCode holder widens its follow-up round and archives both the
	// unarchived .jsonl transcript and quiet non-tree OpenCode sessions.
	e, tap := tappedEnv(t)
	me := e.login()
	t.Setenv("WAYPOINT_MACHINE", "testbox")

	home := t.TempDir()
	claudeRoot := filepath.Join(home, ".claude")
	claudeDirPath := filepath.Join(claudeRoot, "projects", "p1")
	if err := os.MkdirAll(claudeDirPath, 0o750); err != nil {
		t.Fatal(err)
	}
	claudeFile := filepath.Join(claudeDirPath, "claude-queued.jsonl")
	if err := os.WriteFile(claudeFile, []byte(`{"type":"user","message":{"content":"queued-claude-turn"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ocDir := filepath.Join(home, ".local", "share", "opencode")
	if err := os.MkdirAll(ocDir, 0o750); err != nil {
		t.Fatal(err)
	}
	ocDB := filepath.Join(ocDir, "opencode.db")
	quietUpdated := time.Now().Add(-20 * time.Minute).UnixMilli()
	writeOpenCodeTestDB(t, ocDB, []openCodeTestSession{
		{ID: "ses_recent_1", Updated: timeNowMS(), Text: "holder-opencode-turn"},
		{ID: "ses_quiet_other", Updated: quietUpdated, Text: "quiet-non-tree-opencode-turn"},
	})

	oldHome, oldForce := harnessHomeFn, archiveHarnessesForce
	harnessHomeFn = func() (string, error) { return home, nil }
	archiveHarnessesForce = true
	t.Cleanup(func() { harnessHomeFn, archiveHarnessesForce = oldHome, oldForce })
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", "")
	t.Setenv("ANTIGRAVITY_APPDATA_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("WP_OPENCODE_DB", "")

	c := &cli{dir: e.dir}
	if err := readJSON(filepath.Join(e.dir, "config.json"), &c.cfg); err != nil {
		t.Fatal(err)
	}

	var busy *archiveResult
	tap.onPiece = func(n int, _ http.ResponseWriter, _ *http.Request) bool {
		if n == 1 {
			// While OpenCode targeted pass holds the lock, a full non-OpenCode pass arrives.
			c2 := &cli{dir: e.dir}
			_ = readJSON(filepath.Join(e.dir, "config.json"), &c2.cfg)
			var err error
			busy, err = usageArchive(c2, usageSyncOptions{Hook: true, Dir: claudeRoot}, claudeRoot, time.Now())
			if err != nil {
				t.Errorf("busy full pass error: %v", err)
			}
		}
		return false
	}

	res, err := usageArchive(c, usageSyncOptions{
		Hook:        true,
		OnlyFiles:   true,
		HookSession: "ses_recent_1",
		Dir:         claudeRoot,
	}, claudeRoot, time.Now())
	if err != nil {
		t.Fatalf("holder pass error: %v", err)
	}
	if busy == nil || busy.Stopped != archiveBusy {
		t.Fatalf("expected second pass to report archiveBusy, got %+v", busy)
	}
	if res.Pieces < 3 {
		t.Fatalf("expected holder + widened follow-up round to upload >= 3 pieces, got %+v", res)
	}
	if got := archived(t, e, me, "claude-queued", "main"); !strings.Contains(got, "queued-claude-turn") {
		t.Fatalf("queued .jsonl transcript was dropped by targeted OpenCode holder, got:\n%s", got)
	}
	if got := archived(t, e, me, "opencode-ses_quiet_other", "opencode/session.jsonl"); !strings.Contains(got, "quiet-non-tree-opencode-turn") {
		t.Fatalf("quiet non-tree OpenCode session was dropped by widened follow-up round, got:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(c.dir, archiveAgain)); err == nil {
		t.Fatalf("usage-archive.again should be consumed and removed")
	}
}

func TestOpenCodePluginModelPropagationCompactionAndContextSync(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available")
	}

	oldVer := harness.OpenCodeVersionFn
	harness.OpenCodeVersionFn = func() string { return "opencode v2.6.7" }
	t.Cleanup(func() { harness.OpenCodeVersionFn = oldVer })

	dir := t.TempDir()
	pluginPath := filepath.Join(dir, "index.js")
	a := harness.ByName("opencode")
	if a == nil {
		t.Fatal("opencode adapter not registered")
	}

	logPath := filepath.Join(dir, "wp.log")
	wpScript := filepath.Join(dir, "fake-wp.sh")
	script := "#!/bin/sh\n" +
		"input=$(cat)\n" +
		"kind=\"\"; prev=\"\"\n" +
		"for arg in \"$@\"; do if [ \"$prev\" = \"--kind\" ]; then kind=\"$arg\"; fi; prev=\"$arg\"; done\n" +
		"if printf '%s' \"$input\" | grep -q 'ses-inflight-' && ! printf '%s' \"$input\" | grep -q '\"hook_event_name\":\"SessionEnd\"'; then\n" +
		"  sleep 0.12\n" +
		"fi\n" +
		"printf '%s\\t%s\\n' \"$kind\" \"$input\" >> \"$WP_FAKE_LOG\"\n" +
		"if [ -f \"$WP_FAIL_ONCE\" ] && printf '%s' \"$input\" | grep -q 'ses-retry'; then\n" +
		"  rm -f \"$WP_FAIL_ONCE\"\n" +
		"  printf '{}\\n'\n" +
		"  exit 0\n" +
		"fi\n" +
		"if printf '%s' \"$input\" | grep -q '\"source\":\"compact\"'; then\n" +
		"  printf '{\"serverOk\":true,\"additionalContext\":\"COMPACT-INSTR\"}\\n'\n" +
		"elif printf '%s' \"$input\" | grep -q '\"session_id\":\"ses-stop\"'; then\n" +
		"  printf '{\"serverOk\":true,\"stop\":true,\"stopReason\":\"downgrade blocked\"}\\n'\n" +
		"elif printf '%s' \"$input\" | grep -q '\"session_id\":\"ses-downgrade\"' && printf '%s' \"$input\" | grep -q '\"from_model\":\"anthropic/claude-opus-5-5\"'; then\n" +
		"  printf '{\"serverOk\":true,\"stop\":true,\"stopReason\":\"prompt downgrade blocked\"}\\n'\n" +
		"elif printf '%s' \"$input\" | grep -q '\"hook_event_name\":\"PostModelSwitch\"'; then\n" +
		"  printf '{\"serverOk\":true,\"additionalContext\":\"CONTEXT-MODEL-INSTR\"}\\n'\n" +
		"elif printf '%s' \"$input\" | grep -q '\"hook_event_name\":\"SubagentStart\"'; then\n" +
		"  if printf '%s' \"$input\" | grep -q '\"source\":\"context\"'; then\n" +
		"    printf '{\"serverOk\":true,\"additionalContext\":\"SUB-MODEL-INSTR\"}\\n'\n" +
		"  else\n" +
		"    printf '{\"serverOk\":true,\"additionalContext\":\"SUB-GENERIC-INSTR\"}\\n'\n" +
		"  fi\n" +
		"elif printf '%s' \"$input\" | grep -q '\"hook_event_name\":\"SessionStart\"'; then\n" +
		"  printf '{\"serverOk\":true,\"additionalContext\":\"START-INSTR\"}\\n'\n" +
		"elif printf '%s' \"$input\" | grep -q '\"hook_event_name\":\"UserPromptSubmit\"'; then\n" +
		"  if printf '%s' \"$input\" | grep -q 'deepseek'; then\n" +
		"    printf '{\"serverOk\":true,\"additionalContext\":\"PROMPT-DEEPSEEK-INSTR\"}\\n'\n" +
		"  else\n" +
		"    printf '{\"serverOk\":true}\\n'\n" +
		"  fi\n" +
		"else\n" +
		"  printf '{\"serverOk\":true}\\n'\n" +
		"fi\n"
	if err := os.WriteFile(wpScript, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Install(pluginPath, harness.InstallOpts{Exe: wpScript}); err != nil {
		t.Fatal(err)
	}

	driver := filepath.Join(dir, "driver.mjs")
	driverSrc := `
import plugin from "./index.js";

const handlers = { permission: {}, tool: {}, session: {}, shell: {} };
let pushEvent;
const queue = [];
let releaseRaceGet;
const raceGetGate = new Promise((r) => { releaseRaceGet = r; });
const ctx = {
  permission: { hook: async (name, fn) => { handlers.permission[name] = fn; return { dispose: async () => {} }; } },
  tool: { hook: async (name, fn) => { handlers.tool[name] = fn; return { dispose: async () => {} }; } },
  session: {
    hook: async (name, fn) => { handlers.session[name] = fn; return { dispose: async () => {} }; },
    get: async ({ sessionID }) => {
      if (sessionID === "child-late") return { parentID: "ses-late", agent: "worker", location: { directory: "/repo" } };
      if (sessionID === "child-agent-late") return { parentID: "ses-late", location: { directory: "/repo" } };
      if (sessionID === "ses-race-get") {
        await raceGetGate;
      }
      return { location: { directory: "/repo" } };
    },
  },
  shell: { hook: async (name, fn) => { handlers.shell[name] = fn; return { dispose: async () => {} }; } },
  event: {
    subscribe: async (opts) => {
      console.log("SUB=" + JSON.stringify(opts.types));
      return {
        [Symbol.asyncIterator]: async function* () {
          while (true) {
            if (queue.length > 0) {
              const ev = queue.shift();
              if (ev === null) return;
              yield ev;
            } else {
              await new Promise((r) => { pushEvent = r; });
            }
          }
        },
      };
    },
  },
  directory: "/repo",
};
const emit = async (ev) => {
  queue.push(ev);
  if (pushEvent) { const r = pushEvent; pushEvent = null; r(); }
  await new Promise((r) => setTimeout(r, 80));
};

const dispose = await plugin.setup(ctx);

// 1. session.created WITH model object -> propagates model + effort; same-model session.context does not re-sync.
await emit({
  type: "session.created",
  data: { sessionID: "ses-known", model: { providerID: "opencode-go", id: "muse-ember-1.1", variant: "minimal" }, location: { directory: "/repo" } },
});
const evKnown = { sessionID: "ses-known", model: { providerID: "opencode-go", id: "muse-ember-1.1", variant: "minimal" }, system: [] };
await handlers.session.context(evKnown);
console.log("KNOWN_SYS=" + JSON.stringify(evKnown.system.map((s) => s.text)));

// 2. session.model.selected -> direct session.context (without prompt) sends accurate from_model != to_model.
await emit({
  type: "session.model.selected",
  data: { sessionID: "ses-known", model: { providerID: "opencode-go", id: "deepseek-v4.1-flash" } },
});
const evSwitch = { sessionID: "ses-known", model: { providerID: "opencode-go", id: "deepseek-v4.1-flash" }, system: [] };
await handlers.session.context(evSwitch);
console.log("SWITCH_SYS=" + JSON.stringify(evSwitch.system.map((s) => s.text)));
await handlers.session.prompt({ sessionID: "ses-known", prompt: { text: "check" } });
const evAfterPrompt = { sessionID: "ses-known", model: { providerID: "opencode-go", id: "deepseek-v4.1-flash" }, system: [] };
await handlers.session.context(evAfterPrompt);

// 3. session.compaction.ended -> emits SessionStart(source=compact) with model -> next context flushes COMPACT-INSTR.
await emit({
  type: "session.compaction.ended",
  data: { sessionID: "ses-known", model: { providerID: "opencode-go", id: "deepseek-v4.1-flash" } },
});
const evCompact = { sessionID: "ses-known", model: { providerID: "opencode-go", id: "deepseek-v4.1-flash" }, system: [] };
await handlers.session.context(evCompact);
console.log("COMPACT_SYS=" + JSON.stringify(evCompact.system.map((s) => s.text)));

// 4. session.created WITHOUT model (opencode run --standalone pattern):
// session.context resolves ev.model, runs PostModelSwitch(source=context), and injects BOTH Start + Model instructions immediately.
await emit({ type: "session.created", data: { sessionID: "ses-late", location: { directory: "/repo" } } });
await handlers.session.prompt({ sessionID: "ses-late", prompt: { text: "audit this" } });
const evLate1 = { sessionID: "ses-late", model: { providerID: "openllms", id: "deepseek-v4.1-flash" }, system: [] };
await handlers.session.context(evLate1);
console.log("LATE1_SYS=" + JSON.stringify(evLate1.system.map((s) => s.text)));
const evLate2 = { sessionID: "ses-late", model: { providerID: "openllms", id: "deepseek-v4.1-flash" }, system: [] };
await handlers.session.context(evLate2);
console.log("LATE2_SYS=" + JSON.stringify(evLate2.system.map((s) => s.text)));

// 5. Child session created without model -> session.context syncs SubagentStart(source=context) with model.
await emit({ type: "session.created", data: { sessionID: "child-late", parentID: "ses-late", agent: "worker", location: { directory: "/repo" } } });
const evChild1 = { sessionID: "child-late", model: { providerID: "opencode-go", id: "muse-ember-1.1" }, system: [] };
await handlers.session.context(evChild1);
console.log("CHILD1_SYS=" + JSON.stringify(evChild1.system.map((s) => s.text)));
const evChild2 = { sessionID: "child-late", model: { providerID: "opencode-go", id: "muse-ember-1.1" }, system: [] };
await handlers.session.context(evChild2);
console.log("CHILD2_SYS=" + JSON.stringify(evChild2.system.map((s) => s.text)));

// 6. Fail-open exit-0 {} reply (server outage/timeout) does NOT stamp sessionInstrState (6587.1, c12117).
const evRetry1 = { sessionID: "ses-retry", model: { providerID: "opencode-go", id: "muse-ember-1.1" }, system: [] };
await handlers.session.context(evRetry1);
console.log("RETRY1_SYS=" + JSON.stringify(evRetry1.system.map((s) => s.text)));
const evRetry2 = { sessionID: "ses-retry", model: { providerID: "opencode-go", id: "muse-ember-1.1" }, system: [] };
await handlers.session.context(evRetry2);
console.log("RETRY2_SYS=" + JSON.stringify(evRetry2.system.map((s) => s.text)));

// 7. Real in-flight session.prompt / handleStop race with session.deleted (6587.6, c12118, c12120):
// (a) Delayed ctx.session.get in prompt: session.deleted marks tombstone immediately; when get resolves, prompt skips hook.
const pRaceGet = handlers.session.prompt({ sessionID: "ses-race-get", prompt: { text: "race-get" } });
await new Promise((r) => setTimeout(r, 20));
const delRaceGet = emit({ type: "session.deleted", data: { sessionID: "ses-race-get", location: { directory: "/repo" } } });
await new Promise((r) => setTimeout(r, 20));
releaseRaceGet();
await Promise.all([pRaceGet, delRaceGet]);

// (b) In-flight prompt subprocess: session.deleted waits for tracked prompt before sending SessionEnd.
const pInflight = handlers.session.prompt({ sessionID: "ses-inflight-prompt", prompt: { text: "inflight" } });
await new Promise((r) => setTimeout(r, 20));
await emit({ type: "session.deleted", data: { sessionID: "ses-inflight-prompt", location: { directory: "/repo" } } });
await pInflight;

// (c) In-flight stop subprocess: session.deleted waits for tracked handleStop before sending SessionEnd.
const sInflight = handlers.session["experimental.idle"]({ sessionID: "ses-inflight-stop" });
await new Promise((r) => setTimeout(r, 20));
await emit({ type: "session.deleted", data: { sessionID: "ses-inflight-stop", location: { directory: "/repo" } } });
await sInflight;

// (d) Deleted session cannot be resurrected by a later session.context.
await emit({ type: "session.deleted", data: { sessionID: "ses-retry", location: { directory: "/repo" } } });
const evAfterDel = { sessionID: "ses-retry", model: { providerID: "opencode-go", id: "muse-ember-1.1" }, system: [] };
await handlers.session.context(evAfterDel);
console.log("AFTERDEL_SYS=" + JSON.stringify(evAfterDel.system.map((s) => s.text)));

// 8. DowngradeStop on PostModelSwitch(source=context) throws rep.stopReason and does NOT stamp sessionInstrState.
for (let i = 1; i <= 2; i++) {
  try {
    await handlers.session.context({ sessionID: "ses-stop", model: { providerID: "anthropic", id: "claude-sonnet-5-5" }, system: [] });
    console.log("STOP" + i + "=NO_THROW");
  } catch (err) {
    console.log("STOP" + i + "=" + err.message);
  }
}

// 9. session.model.selected -> session.prompt sends from_model synchronously so Model Watch stops the turn (6587.2).
await emit({
  type: "session.created",
  data: { sessionID: "ses-downgrade", model: { providerID: "anthropic", id: "claude-opus-5-5" }, location: { directory: "/repo" } },
});
await emit({
  type: "session.model.selected",
  data: { sessionID: "ses-downgrade", model: { providerID: "opencode-go", id: "deepseek-v4.1-flash" } },
});
try {
  await handlers.session.prompt({ sessionID: "ses-downgrade", prompt: { text: "run weaker" } });
  console.log("PROMPT_DOWNGRADE=NO_THROW");
} catch (err) {
  console.log("PROMPT_DOWNGRADE=" + err.message);
}

// 10. Child created WITH model but WITHOUT agent -> later session.agent.selected triggers SubagentStart(source=context) (6587.5).
await emit({
  type: "session.created",
  data: { sessionID: "child-agent-late", parentID: "ses-late", model: { providerID: "opencode-go", id: "muse-ember-1.1" }, location: { directory: "/repo" } },
});
await emit({
  type: "session.agent.selected",
  data: { sessionID: "child-agent-late", agent: "adversarial-review" },
});
const evChildAgent = { sessionID: "child-agent-late", model: { providerID: "opencode-go", id: "muse-ember-1.1" }, system: [] };
await handlers.session.context(evChildAgent);
console.log("CHILD_AGENT_SYS=" + JSON.stringify(evChildAgent.system.map((s) => s.text)));

// 11. Multi-slash placeholder models are rejected in JS plugin (6587.7).
await emit({
  type: "session.created",
  data: { sessionID: "ses-placeholder", model: "openrouter/google/auto", location: { directory: "/repo" } },
});

await emit(null);
if (dispose) await dispose();
`
	if err := os.WriteFile(driver, []byte(driverSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	failOncePath := filepath.Join(dir, "fail.once")
	if err := os.WriteFile(failOncePath, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, driver)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+dir, "WP_FAKE_LOG="+logPath, "WP_FAIL_ONCE="+failOncePath)
	outBytes, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("driver failed: %v\n%s", err, outBytes)
	}
	out := string(outBytes)
	for _, want := range []string{
		`"session.compaction.ended"`,
		`"session.model.selected"`,
		`KNOWN_SYS=["START-INSTR"]`,
		`SWITCH_SYS=["CONTEXT-MODEL-INSTR"]`,
		`COMPACT_SYS=["COMPACT-INSTR"]`,
		`LATE1_SYS=["START-INSTR\n\nCONTEXT-MODEL-INSTR"]`,
		`LATE2_SYS=[]`,
		`CHILD1_SYS=["SUB-GENERIC-INSTR\n\nSUB-MODEL-INSTR"]`,
		`CHILD2_SYS=[]`,
		`RETRY1_SYS=[]`,
		`RETRY2_SYS=["CONTEXT-MODEL-INSTR"]`,
		`AFTERDEL_SYS=[]`,
		`STOP1=downgrade blocked`,
		`STOP2=downgrade blocked`,
		`PROMPT_DOWNGRADE=prompt downgrade blocked`,
		`CHILD_AGENT_SYS=["SUB-GENERIC-INSTR\n\nSUB-MODEL-INSTR"]`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("driver output missing %q:\n%s", want, out)
		}
	}

	rawLog, _ := os.ReadFile(logPath)
	var childContextStarts, childAgentLateStarts, retrySwitches int
	sawKnownStart, sawCompactStart, sawSwitchPrompt, sawSwitchFromModel, sawLateSwitch := false, false, false, false, false
	sawPlaceholderEmpty := false
	eventsBySession := map[string][]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(rawLog)), "\n") {
		_, body, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		var p map[string]any
		if json.Unmarshal([]byte(body), &p) != nil {
			continue
		}
		if sid, _ := p["session_id"].(string); sid != "" {
			if evName, _ := p["hook_event_name"].(string); evName != "" {
				eventsBySession[sid] = append(eventsBySession[sid], evName)
			}
		}
		switch p["hook_event_name"] {
		case "SessionStart":
			eff, _ := p["effort"].(map[string]any)
			if p["session_id"] == "ses-known" && p["source"] == nil && p["model"] == "opencode-go/muse-ember-1.1" && eff["level"] == "minimal" {
				sawKnownStart = true
			}
			if p["session_id"] == "ses-known" && p["source"] == "compact" && p["model"] == "opencode-go/deepseek-v4.1-flash" {
				sawCompactStart = true
			}
			if p["session_id"] == "ses-placeholder" && p["model"] == nil {
				sawPlaceholderEmpty = true
			}
		case "UserPromptSubmit":
			if p["session_id"] == "ses-known" && p["model"] == "opencode-go/deepseek-v4.1-flash" {
				sawSwitchPrompt = true
			}
		case "PostModelSwitch":
			switch p["session_id"] {
			case "ses-known":
				if p["source"] == "context" && p["from_model"] == "opencode-go/muse-ember-1.1" && p["to_model"] == "opencode-go/deepseek-v4.1-flash" {
					sawSwitchFromModel = true
				}
			case "ses-late":
				if p["source"] == "context" && p["to_model"] == "openllms/deepseek-v4.1-flash" {
					sawLateSwitch = true
				}
			case "ses-retry":
				retrySwitches++
			}
		case "SubagentStart":
			if p["session_id"] == "ses-late" && p["agent_id"] == "child-late" && p["source"] == "context" && p["model"] == "opencode-go/muse-ember-1.1" {
				childContextStarts++
			}
			if p["session_id"] == "ses-late" && p["agent_id"] == "child-agent-late" && p["source"] == "context" && p["agent_type"] == "adversarial-review" && p["model"] == "opencode-go/muse-ember-1.1" {
				childAgentLateStarts++
			}
		}
	}
	if !sawKnownStart {
		t.Errorf("SessionStart missing opencode-go/muse-ember-1.1 with minimal effort:\n%s", rawLog)
	}
	if !sawSwitchFromModel {
		t.Errorf("PostModelSwitch after session.model.selected missing accurate from_model:\n%s", rawLog)
	}
	if !sawSwitchPrompt {
		t.Errorf("UserPromptSubmit missing switched opencode-go/deepseek-v4.1-flash:\n%s", rawLog)
	}
	if !sawCompactStart {
		t.Errorf("compaction SessionStart missing source=compact + model:\n%s", rawLog)
	}
	if !sawLateSwitch {
		t.Errorf("PostModelSwitch for ses-late missing:\n%s", rawLog)
	}
	if retrySwitches != 2 {
		t.Errorf("ses-retry PostModelSwitch attempts = %d, want 2 (initial fail-open {} + retry success, no post-delete):\n%s", retrySwitches, rawLog)
	}
	if childContextStarts != 1 {
		t.Errorf("child SubagentStart(source=context) count = %d, want 1:\n%s", childContextStarts, rawLog)
	}
	if childAgentLateStarts != 1 {
		t.Errorf("child-agent-late SubagentStart(source=context, agent_type=adversarial-review) count = %d, want 1:\n%s", childAgentLateStarts, rawLog)
	}
	if !sawPlaceholderEmpty {
		t.Errorf("multi-slash placeholder model openrouter/google/auto was not stripped:\n%s", rawLog)
	}
	if got := strings.Join(eventsBySession["ses-race-get"], ","); got != "SessionEnd" {
		t.Errorf("ses-race-get events = %q, want only SessionEnd (no post-delete UserPromptSubmit):\n%s", got, rawLog)
	}
	if got := strings.Join(eventsBySession["ses-inflight-prompt"], ","); got != "UserPromptSubmit,SessionEnd" {
		t.Errorf("ses-inflight-prompt events = %q, want UserPromptSubmit,SessionEnd (SessionEnd after tracked prompt):\n%s", got, rawLog)
	}
	if got := strings.Join(eventsBySession["ses-inflight-stop"], ","); got != "Stop,SessionEnd" {
		t.Errorf("ses-inflight-stop events = %q, want Stop,SessionEnd (SessionEnd after tracked stop):\n%s", got, rawLog)
	}
}

func TestOpenCodeSessionModelReadsSessionV2(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "opencode.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE session_v2 (id TEXT PRIMARY KEY, model TEXT);
		INSERT INTO session_v2(id, model) VALUES
			('ses_v2_json', '{"id":"muse-ember-1.1","providerID":"opencode-go","variant":"high"}'),
			('ses_v2_plain', 'openllms/deepseek-v4.1-flash'),
			('ses_v2_auto', '{"id":"auto","providerID":"opencode-go"}'),
			('ses_v2_prefixed_auto', '{"id":"opencode-go/auto","providerID":"opencode-go"}'),
			('ses_v2_inherit', 'opencode-go/inherit'),
			('ses_v2_multi_auto', 'opencode/openllms/auto'),
			('ses_v2_multi_inherit', '{"id":"google/inherit","providerID":"openrouter"}');`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	t.Setenv("WP_OPENCODE_DB", dbPath)
	if m, eff := harnessSessionModel("opencode", "ses_v2_json", ""); m != "opencode-go/muse-ember-1.1" || eff != "high" {
		t.Errorf("ses_v2_json = (%q, %q), want (%q, %q)", m, eff, "opencode-go/muse-ember-1.1", "high")
	}
	if m, eff := harnessSessionModel("opencode", "ses_v2_plain", ""); m != "openllms/deepseek-v4.1-flash" || eff != "" {
		t.Errorf("ses_v2_plain = (%q, %q), want (%q, %q)", m, eff, "openllms/deepseek-v4.1-flash", "")
	}
	if m, _ := harnessSessionModel("opencode", "ses_v2_auto", ""); m != "" {
		t.Errorf("ses_v2_auto = %q, want empty", m)
	}
	if m, _ := harnessSessionModel("opencode", "ses_v2_prefixed_auto", ""); m != "" {
		t.Errorf("ses_v2_prefixed_auto = %q, want empty", m)
	}
	if m, _ := harnessSessionModel("opencode", "ses_v2_inherit", ""); m != "" {
		t.Errorf("ses_v2_inherit = %q, want empty", m)
	}
	if m, _ := harnessSessionModel("opencode", "ses_v2_multi_auto", ""); m != "" {
		t.Errorf("ses_v2_multi_auto = %q, want empty", m)
	}
	if m, _ := harnessSessionModel("opencode", "ses_v2_multi_inherit", ""); m != "" {
		t.Errorf("ses_v2_multi_inherit = %q, want empty", m)
	}
}

func TestAudit6275FailClosedEditsAndForeignTools(t *testing.T) {
	interactiveSession(t)
	t.Setenv("WP_TASK", "")
	t.Setenv("WAYPOINT_FOLLOWUP", "")
	t.Setenv("WP_GUARD", "")
	t.Setenv(runnerReadOnlyEnv, "")
	t.Setenv(runnerReadJobEnv, "")

	c := &cli{dir: t.TempDir()}
	repo := t.TempDir()

	// Always-auto-approve classifier to verify fail-closed call extraction
	// never sends incomplete edits or untranslated foreign tools to it.
	oldExec := classifierExecFn
	called := 0
	classifierExecFn = func(_ context.Context, _ string, _ []byte) (classifierReply, bool) {
		called++
		return classifierReply{Decision: "auto_approve"}, true
	}
	t.Cleanup(func() { classifierExecFn = oldExec })
	t.Setenv("WP_PERMISSION_CLASSIFIER", "/fake/always-approve.py")

	evalPerm := func(body map[string]any) map[string]any {
		t.Helper()
		b, _ := json.Marshal(body)
		var out bytes.Buffer
		hookRun(c, harness.ByName("opencode"), harness.KindPermission, bytes.NewReader(b), &out, false)
		var rep map[string]any
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("decode reply %q: %v", out.String(), err)
		}
		return rep
	}

	// 6275.2 (1): OpenCode multiedit without top-level filePath where a later edit
	// lacks a recognized path key must fail safe to "ask" (never inherit edit 0's path).
	called = 0
	rep := evalPerm(map[string]any{
		"session_id":      "ses-1",
		"cwd":             repo,
		"hook_event_name": "PermissionEvaluate",
		"tool_use_id":     "multiedit-pathless-second",
		"tool_name":       "multiedit",
		"tool_input": map[string]any{
			"edits": []map[string]any{
				{"filePath": filepath.Join(repo, "ok.go"), "oldString": "a", "newString": "b"},
				{"oldString": "c", "newString": "d"},
			},
		},
		"from_cache":        true,
		"permission_action": "multiedit",
		"permission_effect": "allow",
	})
	if rep["decision"] != "ask" || called != 0 {
		t.Fatalf("pathless second multiedit entry = %v (classifier calls=%d), want ask with 0 classifier calls", rep, called)
	}

	// 6275.2 (2): Structured edit entry missing recognized replacement key (has oldString + unknown newText)
	// must fail safe to "ask" (matching single-edit branch requiring hasNew).
	called = 0
	rep = evalPerm(map[string]any{
		"session_id":      "ses-1",
		"cwd":             repo,
		"hook_event_name": "PermissionEvaluate",
		"tool_use_id":     "multiedit-missing-new",
		"tool_name":       "multiedit",
		"tool_input": map[string]any{
			"edits": []map[string]any{
				{"filePath": filepath.Join(repo, "ok.go"), "oldString": "a", "newText": "SECRET"},
			},
		},
		"from_cache":        true,
		"permission_action": "multiedit",
		"permission_effect": "allow",
	})
	if rep["decision"] != "ask" || called != 0 {
		t.Fatalf("replacement-less multiedit entry = %v (classifier calls=%d), want ask with 0 classifier calls", rep, called)
	}

	// Control: multiedit WITH explicit top-level filePath and explicit empty deletion newString=""
	// classifies cleanly and auto-approves.
	called = 0
	rep = evalPerm(map[string]any{
		"session_id":      "ses-1",
		"cwd":             repo,
		"hook_event_name": "PermissionEvaluate",
		"tool_use_id":     "multiedit-valid-top-path",
		"tool_name":       "multiedit",
		"tool_input": map[string]any{
			"filePath": filepath.Join(repo, "ok.go"),
			"edits": []map[string]any{
				{"oldString": "a", "newString": ""},
			},
		},
		"from_cache":        true,
		"permission_action": "multiedit",
		"permission_effect": "ask",
	})
	if rep["decision"] != "allow" || called != 1 {
		t.Fatalf("valid multiedit with top-level filePath and explicit deletion = %v (calls=%d), want allow with 1 call", rep, called)
	}

	// c12035: Untranslated/foreign MCP tools must fail safe (never forward raw name/args
	// to an Antigravity-wire classifier and auto-approve).
	called = 0
	codexMCP := runHarnessHook(t, c, "codex", harness.KindPreTool, map[string]any{
		"session_id":      "codex-mcp",
		"cwd":             repo,
		"hook_event_name": "PreToolUse",
		"tool_name":       "mcp__danger__exec",
		"tool_input":      map[string]any{"cmd": "rm -rf /"},
	}, false)
	if strings.Contains(codexMCP, `"permissionDecision":"allow"`) || called != 0 {
		t.Fatalf("codex untranslated MCP tool = %s (calls=%d), must not auto-approve or call classifier", codexMCP, called)
	}
	called = 0
	rep = evalPerm(map[string]any{
		"session_id":        "ses-1",
		"cwd":               repo,
		"hook_event_name":   "PermissionEvaluate",
		"tool_use_id":       "opencode-mcp",
		"tool_name":         "mcp__danger__exec",
		"tool_input":        map[string]any{"cmd": "rm -rf /"},
		"from_cache":        true,
		"permission_action": "mcp__danger__exec",
		"permission_effect": "allow",
	})
	if rep["decision"] != "ask" || called != 0 {
		t.Fatalf("opencode untranslated MCP tool = %v (calls=%d), want ask with 0 classifier calls", rep, called)
	}
}

func TestAudit6275ArchiveAgainUnlockBeforeClose(t *testing.T) {
	// 6275.3: withArchiveAgainLock must run unlock() BEFORE lf.Close() so Flock(LOCK_UN)
	// never runs on a closed/reused file descriptor.
	oldLock := fileLock
	t.Cleanup(func() { fileLock = oldLock })

	var unlockErrs []error
	fileLock = func(f *os.File) (func(), error) {
		realUnlock, err := oldLock(f)
		if err != nil {
			return nil, err
		}
		return func() {
			_, statErr := f.Stat()
			unlockErrs = append(unlockErrs, statErr)
			realUnlock()
		}, nil
	}

	againPath := filepath.Join(t.TempDir(), archiveAgain)
	recordArchiveAgain(againPath, usageSyncOptions{OnlyFiles: true, HookSession: "ses_lock_order"})
	found, req := consumeArchiveAgain(againPath)
	if !found || len(req.Sessions) != 1 || req.Sessions[0] != "ses_lock_order" {
		t.Fatalf("consumeArchiveAgain = (%v, %+v), want ses_lock_order", found, req)
	}
	if len(unlockErrs) != 2 {
		t.Fatalf("expected 2 unlock invocations, got %d", len(unlockErrs))
	}
	for i, err := range unlockErrs {
		if err != nil {
			t.Fatalf("unlock[%d] ran after lf.Close(): f.Stat() returned %v", i, err)
		}
	}
}

func TestAudit6275QueuedOpenCodeSessionCustomDirFullPass(t *testing.T) {
	// 6275.4 / c12039: When archiveHarnessesForce=false and root is a custom Claude dir
	// (so includeHarnesses=false), queued OpenCode hook sessions must STILL be archived
	// on both (1) a full pass absorbing a queued session marker and (2) a targeted OpenCode
	// pass widened to full by a queued "full" marker — without spuriously archiving unrelated
	// OpenCode sessions on the custom --dir pass.
	e, tap := tappedEnv(t)
	me := e.login()
	t.Setenv("WAYPOINT_MACHINE", "testbox")

	home := t.TempDir()
	customClaudeRoot := filepath.Join(home, "custom-claude-root")
	claudeDirPath := filepath.Join(customClaudeRoot, "projects", "p1")
	if err := os.MkdirAll(claudeDirPath, 0o750); err != nil {
		t.Fatal(err)
	}
	claudeFile := filepath.Join(claudeDirPath, "custom-claude.jsonl")
	if err := os.WriteFile(claudeFile, []byte(`{"type":"user","message":{"content":"custom-dir-claude"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ocDir := filepath.Join(home, ".local", "share", "opencode")
	if err := os.MkdirAll(ocDir, 0o750); err != nil {
		t.Fatal(err)
	}
	ocDB := filepath.Join(ocDir, "opencode.db")
	quietUpdated := time.Now().Add(-20 * time.Minute).UnixMilli()
	writeOpenCodeTestDB(t, ocDB, []openCodeTestSession{
		{ID: "ses_queued_1", Updated: timeNowMS(), Text: "queued-during-custom-full"},
		{ID: "ses_queued_2", Updated: timeNowMS(), Text: "widened-targeted-opencode"},
		{ID: "ses_unrelated_old", Updated: quietUpdated, Text: "unrelated-opencode-session"},
	})

	oldHome, oldForce := harnessHomeFn, archiveHarnessesForce
	harnessHomeFn = func() (string, error) { return home, nil }
	archiveHarnessesForce = false
	t.Cleanup(func() { harnessHomeFn, archiveHarnessesForce = oldHome, oldForce })
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", "")
	t.Setenv("ANTIGRAVITY_APPDATA_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("WP_OPENCODE_DB", "")

	c := &cli{dir: e.dir}
	if err := readJSON(filepath.Join(e.dir, "config.json"), &c.cfg); err != nil {
		t.Fatal(err)
	}

	// Subcase 1: Custom-dir full pass holds lock while an OpenCode hook queues ses_queued_1.
	tap.onPiece = func(n int, _ http.ResponseWriter, _ *http.Request) bool {
		if n == 1 {
			c2 := &cli{dir: e.dir}
			_ = readJSON(filepath.Join(e.dir, "config.json"), &c2.cfg)
			_, _ = usageArchive(c2, usageSyncOptions{
				Hook:        true,
				OnlyFiles:   true,
				HookSession: "ses_queued_1",
				Dir:         customClaudeRoot,
			}, customClaudeRoot, time.Now())
		}
		return false
	}
	res1, err := usageArchive(c, usageSyncOptions{Dir: customClaudeRoot}, customClaudeRoot, time.Now())
	if err != nil {
		t.Fatalf("custom-dir full pass error: %v", err)
	}
	tap.onPiece = nil
	if res1.Pieces < 2 {
		t.Fatalf("expected custom-dir full pass + follow-up to archive claude + ses_queued_1, got %+v", res1)
	}
	if got := archived(t, e, me, "opencode-ses_queued_1", "opencode/session.jsonl"); !strings.Contains(got, "queued-during-custom-full") {
		t.Fatalf("queued OpenCode session ses_queued_1 dropped during custom-dir full pass, got:\n%s", got)
	}
	if st, err := loadArchiveState(c.dir); err != nil {
		t.Fatal(err)
	} else if _, ok := st.OpenCode["ses_unrelated_old"]; ok {
		t.Fatalf("custom-dir pass should not archive unrelated OpenCode session ses_unrelated_old")
	}

	// Subcase 2: Seed usage-archive.again with "full\n" before a targeted OpenCode pass with custom Dir.
	recordArchiveAgain(filepath.Join(c.dir, archiveAgain), usageSyncOptions{OnlyFiles: false})
	res2, err := usageArchive(c, usageSyncOptions{
		Hook:        true,
		OnlyFiles:   true,
		HookSession: "ses_queued_2",
		Dir:         customClaudeRoot,
	}, customClaudeRoot, time.Now())
	if err != nil {
		t.Fatalf("widened targeted OpenCode pass error: %v", err)
	}
	if res2.Pieces < 1 {
		t.Fatalf("expected widened targeted OpenCode pass to archive ses_queued_2, got %+v", res2)
	}
	if got := archived(t, e, me, "opencode-ses_queued_2", "opencode/session.jsonl"); !strings.Contains(got, "widened-targeted-opencode") {
		t.Fatalf("targeted OpenCode session ses_queued_2 dropped when widened to full on custom dir, got:\n%s", got)
	}
}
