//go:build !windows

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/harness"
)

func TestOpenCodeHookDispatch(t *testing.T) {
	interactiveSession(t)
	t.Setenv("WP_GUARD", "")
	t.Setenv("WP_TASK", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")
	t.Setenv("WP_ALLOW_PROTECTED_EDITS", "")

	repo := initProtectedTestRepo(t)
	c := &cli{dir: t.TempDir()}

	// (a) PreToolUse Edit of a protected repo file (AGENTS.md) is denied; the
	// opencode encoding carries decision deny + a reason naming the file.
	out := runHarnessHook(t, c, "opencode", harness.KindPreTool, map[string]any{
		"session_id":      "ses-opencode-1",
		"cwd":             repo,
		"hook_event_name": "PreToolUse",
		"tool_name":       "edit",
		"tool_use_id":     "call-1",
		"tool_input":      map[string]any{"filePath": filepath.Join(repo, "AGENTS.md"), "oldString": "a", "newString": "b"},
	}, false)
	var rep map[string]any
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("PreToolUse out %q: %v", out, err)
	}
	if rep["decision"] != "deny" {
		t.Fatalf("protected Edit out = %s, want decision deny", out)
	}
	if reason, _ := rep["reason"].(string); !strings.Contains(reason, "AGENTS.md") {
		t.Fatalf("deny reason = %q, want AGENTS.md named", rep["reason"])
	}

	// (a2) Read-only runner job: Bash is denied through dispatch.
	t.Setenv(runnerReadOnlyEnv, "1")
	out = runHarnessHook(t, c, "opencode", harness.KindPreTool, map[string]any{
		"session_id":      "ses-opencode-1",
		"cwd":             repo,
		"hook_event_name": "PreToolUse",
		"tool_name":       "bash",
		"tool_use_id":     "call-2",
		"tool_input":      map[string]any{"command": "ls"},
	}, false)
	rep = nil
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("read-only out %q: %v", out, err)
	}
	if rep["decision"] != "deny" {
		t.Fatalf("read-only Bash out = %s, want decision deny", out)
	}
	t.Setenv(runnerReadOnlyEnv, "")

	// (b) SessionStart smoke: reply is a valid JSON object.
	out = runHarnessHook(t, c, "opencode", harness.KindEvent, map[string]any{
		"session_id":      "ses-opencode-1",
		"cwd":             repo,
		"hook_event_name": "SessionStart",
	}, false)
	rep = nil
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("SessionStart out %q is not a JSON object: %v", out, err)
	}
}

// The generated plugin bridges permission evaluation to the user's classifier
// script (pre_tool_guard.py): auto_approve allows, deny denies with the
// classifier's reason, and silence (classifier disabled, wp silent) leaves
// the ask effect untouched. A wp allow also allows.
func TestOpenCodePluginClassifierBridge(t *testing.T) {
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

	// Fake wp: prints {} (silent) unless WP_FAKE_MODE=allow, then allow.
	wpScript := filepath.Join(dir, "fake-wp.sh")
	if err := os.WriteFile(wpScript, []byte("#!/bin/sh\nif [ \"$WP_FAKE_MODE\" = allow ]; then printf '{\"decision\":\"allow\"}\\n'; else printf '{}\\n'; fi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Fake classifier: deny commands containing "danger", else auto_approve.
	classifier := filepath.Join(dir, "classifier.py")
	classifierSrc := "import json,sys\n" +
		"d=json.load(sys.stdin)\n" +
		"cmd=str(d.get('toolCall',{}).get('args',{}).get('CommandLine',''))\n" +
		"if 'danger' in cmd:\n" +
		"    print(json.dumps({'decision':'deny','reason':'no danger'}))\n" +
		"else:\n" +
		"    print(json.dumps({'decision':'auto_approve'}))\n"
	if err := os.WriteFile(classifier, []byte(classifierSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Install(pluginPath, harness.InstallOpts{Exe: wpScript}); err != nil {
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
  event: { subscribe: async () => ({ [Symbol.asyncIterator]: async function* () {} }) },
  directory: process.cwd(),
};
const dispose = await plugin.setup(ctx);
if (typeof handlers.permission.evaluate !== "function") { console.error("no permission evaluate handler"); process.exit(2); }
if (typeof handlers.tool["execute.before"] !== "function") { console.error("no tool before handler"); process.exit(2); }

async function toolBefore(id, command) {
  await handlers.tool["execute.before"]({
    tool: "bash", sessionID: "ses-1", agent: "build", messageID: "m1", id,
    input: { command }, info: {}, codemode: null,
  });
}
async function evaluate(id, command) {
  const ev = {
    sessionID: "ses-1", agent: "build", action: "shell", resources: [command],
    source: { type: "tool", messageID: "m1", id }, effect: "ask",
  };
  await handlers.permission.evaluate(ev);
  return ev;
}

await toolBefore("call-echo", "echo hi");
let ev = await evaluate("call-echo", "echo hi");
console.log("echo=" + ev.effect);

await toolBefore("call-danger", "echo danger now");
ev = await evaluate("call-danger", "echo danger now");
console.log("danger=" + ev.effect + ":" + (ev.message || ""));

try { await handlers.tool["execute.after"]({ tool: "bash", sessionID: "ses-1", id: "call-echo", status: "completed", input: { command: "echo hi" }, result: { output: "hi" } }); } catch (_) {}

await toolBefore("call-nocache", "echo hi again");
ev = await evaluate("call-nocache", "echo hi again");
console.log("nocache-echo=" + ev.effect);

if (dispose) await dispose();
`
	if err := os.WriteFile(driver, []byte(driverSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	run := func(env map[string]string) string {
		t.Helper()
		cmd := exec.Command(node, driver)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "HOME="+dir)
		for k, v := range env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("driver failed: %v\n%s", err, out)
		}
		return string(out)
	}

	// Classifier on: echo auto-allows, danger denies with classifier reason.
	out := run(map[string]string{"WP_PERMISSION_CLASSIFIER": classifier})
	for _, want := range []string{"echo=allow", "danger=deny:no danger", "nocache-echo=allow"} {
		if !strings.Contains(out, want) {
			t.Fatalf("classifier-on output missing %q:\n%s", want, out)
		}
	}

	// Classifier disabled + wp silent: effect stays ask (silence is not allow).
	out = run(map[string]string{"WP_PERMISSION_CLASSIFIER": ""})
	if !strings.Contains(out, "echo=ask") {
		t.Fatalf("classifier-off wp-silent output:\n%s", out)
	}

	// Classifier disabled but wp allows the pre-tool call: effect allow.
	out = run(map[string]string{"WP_PERMISSION_CLASSIFIER": "", "WP_FAKE_MODE": "allow"})
	if !strings.Contains(out, "echo=allow") {
		t.Fatalf("wp-allow output:\n%s", out)
	}
}
