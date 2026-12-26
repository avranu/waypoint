package harness

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenCodeAdapterRegistered(t *testing.T) {
	a := ByName("opencode")
	if a == nil {
		t.Fatal("opencode adapter not registered")
	}
	if a.AgentIdentity() != "opencode" || !a.Caps().Hooks {
		t.Fatalf("opencode adapter = %+v caps=%+v", a, a.Caps())
	}
	// ConfigPath honors WP_OPENCODE_PLUGIN, else the v2 plugin directory.
	getenv := func(k string) string {
		if k == "WP_OPENCODE_PLUGIN" {
			return "/tmp/oc/plugin/index.js"
		}
		return ""
	}
	if got := a.ConfigPath("/home/x", getenv); got != "/tmp/oc/plugin/index.js" {
		t.Fatalf("WP_OPENCODE_PLUGIN path = %q", got)
	}
	plain := func(string) string { return "" }
	want := filepath.Join("/home/x", ".config", "opencode", "plugins", "waypoint", "index.js")
	if got := a.ConfigPath("/home/x", plain); got != want {
		t.Fatalf("default plugin path = %q, want %q", got, want)
	}
}

func TestOpenCodeInstallLifecycle(t *testing.T) {
	a := ByName("opencode")
	path := filepath.Join(t.TempDir(), "plugins", "waypoint", "index.js")

	res, err := a.Install(path, InstallOpts{Exe: "/opt/bin/wp", OnlyIfInstalled: true})
	if err != nil || res.Changed || res.Present {
		t.Fatalf("only-if-installed before install = %+v (%v)", res, err)
	}

	res, err = a.Install(path, InstallOpts{Exe: "/opt/bin/wp"})
	if err != nil || !res.Changed {
		t.Fatalf("install = %+v (%v)", res, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	for _, want := range []string{opencodeHookMarker, "permission", "evaluate", "execute.before", "execute.after", "session.created", "/opt/bin/wp", "hook", "run", "--harness", "opencode"} {
		if !strings.Contains(src, want) {
			t.Fatalf("plugin missing %q:\n%s", want, src[:min(len(src), 400)])
		}
	}

	// Second install is a no-op; no-prompts sticks through a keep check.
	res, err = a.Install(path, InstallOpts{Exe: "/opt/bin/wp"})
	if err != nil || res.Changed || !res.Present {
		t.Fatalf("second install = %+v (%v)", res, err)
	}
	res, err = a.Install(path, InstallOpts{Exe: "/opt/bin/wp", NoPrompts: true})
	if err != nil || !res.Changed || !res.NoPrompts {
		t.Fatalf("no-prompts install = %+v (%v)", res, err)
	}
	res, err = a.Install(path, InstallOpts{Exe: "/opt/bin/wp", KeepNoPrompts: true, DryRun: true})
	if err != nil || res.Changed || !res.NoPrompts {
		t.Fatalf("keep-no-prompts check = %+v (%v)", res, err)
	}

	// Uninstall removes only our plugin (and its now-empty directory).
	res, err = a.Install(path, InstallOpts{Exe: "/opt/bin/wp", Uninstall: true})
	if err != nil || !res.Changed {
		t.Fatalf("uninstall = %+v (%v)", res, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("plugin still present after uninstall: %v", err)
	}
}

func TestOpenCodeInstallRefusesForeignPlugin(t *testing.T) {
	a := ByName("opencode")
	path := filepath.Join(t.TempDir(), "plugins", "waypoint", "index.js")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("// someone else's plugin\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Install(path, InstallOpts{Exe: "/opt/bin/wp"}); err == nil {
		t.Fatal("install over a foreign plugin succeeded, want refusal")
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), "someone else") {
		t.Fatalf("foreign plugin was modified: %s", raw)
	}
}

func TestOpenCodeDecodeToolAndPermission(t *testing.T) {
	a := ByName("opencode")

	ev, err := a.Decode([]byte(`{
		"session_id": "ses_abc-1", "cwd": "/work/app", "hook_event_name": "PreToolUse",
		"tool_name": "bash", "tool_use_id": "call-1",
		"tool_input": {"command": "git status", "workdir": "/work/app"}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if ev.ToolName != ToolBash || ev.RawToolName != "bash" || !strings.Contains(string(ev.ToolInput), `"command":"git status"`) {
		t.Fatalf("bash decode = %+v input=%s", ev, ev.ToolInput)
	}

	ev, err = a.Decode([]byte(`{
		"session_id": "ses_abc-1", "cwd": "/work/app", "hook_event_name": "PermissionEvaluate",
		"tool_use_id": "call-2", "permission_action": "bash",
		"permission_resources": ["git status"], "permission_effect": "ask",
		"wp_decision": "deny"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if ev.ToolName != ToolBash || ev.PermissionAction != "bash" || ev.WPDecision != "deny" ||
		!strings.Contains(string(ev.ToolInput), `"command":"git status"`) {
		t.Fatalf("permission decode = %+v input=%s", ev, ev.ToolInput)
	}

	ev, err = a.Decode([]byte(`{
		"session_id": "ses_1", "hook_event_name": "PreToolUse", "tool_name": "edit",
		"tool_input": {"filePath": "/work/app/a.go", "oldString": "x", "newString": "y"}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if ev.ToolName != ToolEdit || !strings.Contains(string(ev.ToolInput), `"file_path":"/work/app/a.go"`) {
		t.Fatalf("edit decode = %s %s", ev.ToolName, ev.ToolInput)
	}
}

func TestOpenCodeEncodeDecisions(t *testing.T) {
	a := ByName("opencode")
	cases := []struct {
		reply Reply
		want  []string
	}{
		{Reply{Event: EventPermission, Decision: "allow"}, []string{`"decision":"allow"`}},
		{Reply{Event: EventPermission, Decision: "deny", Reason: "nope"}, []string{`"decision":"deny"`, `"reason":"nope"`}},
		{Reply{Event: EventPermission, Decision: "ask"}, []string{`"decision":"ask"`}},
		{Reply{Event: EventPreToolUse, Decision: "deny", Reason: "blocked"}, []string{`"decision":"deny"`}},
		{Reply{Event: EventStop, Decision: "continue", Reason: "keep going"}, []string{`"decision":"continue"`, `"reason":"keep going"`}},
		{Reply{Event: EventPreToolUse}, []string{`{}`}},
	}
	for _, tc := range cases {
		out := string(a.Encode(tc.reply))
		for _, want := range tc.want {
			if !strings.Contains(out, want) {
				t.Fatalf("encode %+v = %s, want %s", tc.reply, out, want)
			}
		}
	}
}
