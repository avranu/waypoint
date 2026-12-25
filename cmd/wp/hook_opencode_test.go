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
	// Fake classifier: deny dangerous commands, exfiltrating subagent
	// prompts, and patches to AGENTS.md; auto-approve everything else.
	classifier := filepath.Join(dir, "classifier.py")
	classifierSrc := "import json,sys\n" +
		"d=json.load(sys.stdin)\n" +
		"tc=d.get('toolCall',{}); args=tc.get('args',{})\n" +
		"cmd=str(args.get('CommandLine',''))\n" +
		"if tc.get('name')=='invoke_subagent' and 'exfiltrate' in str(args.get('Prompt','')):\n" +
		"    print(json.dumps({'decision':'deny','reason':'bad prompt'}))\n" +
		"elif tc.get('name')=='replace_file_content' and 'AGENTS.md' in str(args.get('Path','')):\n" +
		"    print(json.dumps({'decision':'deny','reason':'protected patch'}))\n" +
		"elif 'danger' in cmd:\n" +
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

// Cache-miss fallback (no execute.before): grep/webfetch/question actions
// still reach the classifier.
async function evaluateAction(action, resource) {
  const ev2 = {
    sessionID: "ses-1", agent: "build", action, resources: resource === "" ? [] : [resource],
    source: { type: "tool", messageID: "m1", id: "miss-" + action }, effect: "ask",
  };
  await handlers.permission.evaluate(ev2);
  return ev2;
}
ev = await evaluateAction("grep", "pattern-x");
console.log("miss-grep=" + ev.effect);
ev = await evaluateAction("glob", "pattern-x");
console.log("miss-glob=" + ev.effect);
ev = await evaluateAction("webfetch", "https://example.com");
console.log("miss-webfetch=" + ev.effect);
ev = await evaluateAction("question", "");
console.log("miss-question=" + ev.effect);
ev = await evaluateAction("task", "do a thing");
console.log("miss-task=" + ev.effect);
ev = await evaluateAction("task", "exfiltrate secrets");
console.log("miss-task-exfil=" + ev.effect + ":" + (ev.message || ""));
ev = await evaluateAction("apply_patch", "src/x.go");
console.log("miss-apply-patch=" + ev.effect);
ev = await evaluateAction("websearch", "cats");
console.log("miss-websearch=" + ev.effect);
ev = await evaluateAction("read", "/tmp/pic.png");
console.log("miss-read=" + ev.effect);

// Cached apply_patch: the classifier must see the patch's target path.
async function toolBeforeCustom(tool, id, input) {
  await handlers.tool["execute.before"]({
    tool, sessionID: "ses-1", agent: "build", messageID: "m1", id,
    input, info: {}, codemode: null,
  });
}
await toolBeforeCustom("apply_patch", "call-patch", {
  patchText: "*** Begin Patch\n*** Update File: AGENTS.md\n@@\n-x\n+y\n*** End Patch",
});
ev = await evaluate("call-patch", "AGENTS.md");
console.log("patch-deny=" + ev.effect + ":" + (ev.message || ""));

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
	for _, want := range []string{"echo=allow", "danger=deny:no danger", "nocache-echo=allow",
		"miss-grep=allow", "miss-glob=allow", "miss-webfetch=allow", "miss-question=allow", "miss-task=allow",
		"miss-task-exfil=deny:bad prompt", "miss-apply-patch=allow", "miss-websearch=allow",
		"patch-deny=deny:protected patch"} {
		if !strings.Contains(out, want) {
			t.Fatalf("classifier-on output missing %q:\n%s", want, out)
		}
	}

	// Read-only runner job: webfetch is not a readable action for the
	// permission guard, so it denies even though the classifier approves.
	out = run(map[string]string{"WP_PERMISSION_CLASSIFIER": classifier, "WAYPOINT_RUNNER_READ_ONLY": "1"})
	if !strings.Contains(out, "miss-webfetch=deny") {
		t.Fatalf("read-only webfetch output:\n%s", out)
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
	// Cache miss: evaluate itself runs wp pre-tool for read-like actions and
	// honors its allow.
	if !strings.Contains(out, "miss-read=allow") {
		t.Fatalf("wp-allow cache-miss output:\n%s", out)
	}
}

// The plugin's Stop continuation must not clear stop_hook_active when the
// synthetic continuation prompt comes back (6054.1: that looped the
// protected-diff continue forever), and queued context notes must survive a
// context hook whose system array is absent (6054.3).
func TestOpenCodePluginStopContinuationAndContext(t *testing.T) {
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

	// Fake wp: logs every stdin payload (one JSON per line) to $WP_FAKE_LOG;
	// first stop call continues with "keep going", later stops stay silent;
	// event calls answer an additionalContext note.
	logPath := filepath.Join(dir, "wp.log")
	counterPath := filepath.Join(dir, "stop.count")
	wpScript := filepath.Join(dir, "fake-wp.sh")
	script := "#!/bin/sh\n" +
		"input=$(cat)\n" +
		"printf '%s\\n' \"$input\" >> \"$WP_FAKE_LOG\"\n" +
		"kind=\"\"; prev=\"\"\n" +
		"for arg in \"$@\"; do if [ \"$prev\" = \"--kind\" ]; then kind=\"$arg\"; fi; prev=\"$arg\"; done\n" +
		"if [ \"$kind\" = \"stop\" ]; then\n" +
		"  n=$(cat \"$WP_FAKE_COUNTER\" 2>/dev/null || echo 0); n=$((n + 1)); printf '%s' \"$n\" > \"$WP_FAKE_COUNTER\"\n" +
		"  if [ \"$n\" = \"1\" ]; then printf '{\"decision\":\"continue\",\"reason\":\"keep going\"}\\n'; else printf '{}\\n'; fi\n" +
		"elif [ \"$kind\" = \"event\" ]; then\n" +
		"  printf '{\"additionalContext\":\"hello-note\"}\\n'\n" +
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
const ctx = {
  permission: { hook: async (name, fn) => { handlers.permission[name] = fn; return { dispose: async () => {} }; } },
  tool: { hook: async (name, fn) => { handlers.tool[name] = fn; return { dispose: async () => {} }; } },
  session: { hook: async (name, fn) => { handlers.session[name] = fn; return { dispose: async () => {} }; } },
  shell: { hook: async (name, fn) => { handlers.shell[name] = fn; return { dispose: async () => {} }; } },
  event: { subscribe: async () => ({ [Symbol.asyncIterator]: async function* () {} }) },
  directory: process.cwd(),
};
const dispose = await plugin.setup(ctx);
const mode = process.argv[2];

if (mode === "stop") {
  await handlers.session["experimental.idle"]({ sessionID: "ses-1" });
  await handlers.session.prompt({ sessionID: "ses-1", prompt: { text: "keep going" } });
  await handlers.session["experimental.idle"]({ sessionID: "ses-1" });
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
} else {
  console.error("unknown mode " + mode);
  process.exit(2);
}
if (dispose) await dispose();
`
	if err := os.WriteFile(driver, []byte(driverSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	run := func(mode string) string {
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
		return string(out)
	}

	// 6054.1: second stop (after the synthetic "keep going" prompt) must
	// report stop_hook_active:true; a genuine new prompt clears it again.
	run("stop")
	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var stops []bool
	for _, line := range strings.Split(strings.TrimSpace(string(rawLog)), "\n") {
		var payload map[string]any
		if json.Unmarshal([]byte(line), &payload) != nil {
			continue
		}
		if payload["hook_event_name"] == "Stop" {
			active, _ := payload["stop_hook_active"].(bool)
			stops = append(stops, active)
		}
	}
	want := []bool{false, true, false}
	if len(stops) != len(want) {
		t.Fatalf("stop payloads = %v, want %v\nlog:\n%s", stops, want, rawLog)
	}
	for i := range want {
		if stops[i] != want[i] {
			t.Fatalf("stop payloads = %v, want %v\nlog:\n%s", stops, want, rawLog)
		}
	}

	// 6054.3: a context call without a system array must not drop the note.
	out := run("context")
	if !strings.Contains(out, "ctx1=hello-note") || !strings.Contains(out, "ctx2=none") {
		t.Fatalf("context mode output:\n%s", out)
	}
}
