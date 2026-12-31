package harness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func swapOpenCodeVersion(t *testing.T, ver string) {
	t.Helper()
	old := OpenCodeVersionFn
	OpenCodeVersionFn = func() string { return ver }
	t.Cleanup(func() { OpenCodeVersionFn = old })
}

func TestOpenCodeAdapterRegistered(t *testing.T) {
	a := ByName("opencode")
	if a == nil {
		t.Fatal("opencode adapter not registered")
	}
	caps := a.Caps()
	if a.AgentIdentity() != "opencode" || !caps.Hooks || !caps.PostToolContext || !caps.SubagentHooks || caps.StopSystemMessage || caps.PreToolContext {
		t.Fatalf("opencode adapter = %+v caps=%+v", a, caps)
	}
	// Codex and Gemini CLI expose PreToolClassifier; Claude, Antigravity, and OpenCode do not.
	for _, name := range []string{"codex", "gemini-cli"} {
		if !ByName(name).Caps().PreToolClassifier {
			t.Errorf("%s Caps().PreToolClassifier = false, want true", name)
		}
	}
	for _, name := range []string{"claude", "antigravity", "opencode"} {
		if ByName(name).Caps().PreToolClassifier {
			t.Errorf("%s Caps().PreToolClassifier = true, want false", name)
		}
	}
	// ConfigPath honors WP_OPENCODE_PLUGIN, XDG_CONFIG_HOME, else ~/.config/opencode/plugins/waypoint/index.js.
	getenv := func(k string) string {
		if k == "WP_OPENCODE_PLUGIN" {
			return "/tmp/oc/plugin/index.js"
		}
		return ""
	}
	if got := a.ConfigPath("/home/x", getenv); got != "/tmp/oc/plugin/index.js" {
		t.Fatalf("WP_OPENCODE_PLUGIN path = %q", got)
	}
	xdg := func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return "/xdg"
		}
		return ""
	}
	if got := a.ConfigPath("/home/x", xdg); got != filepath.Join("/xdg", "opencode", "plugins", "waypoint", "index.js") {
		t.Fatalf("XDG_CONFIG_HOME path = %q", got)
	}
	plain := func(string) string { return "" }
	want := filepath.Join("/home/x", ".config", "opencode", "plugins", "waypoint", "index.js")
	if got := a.ConfigPath("/home/x", plain); got != want {
		t.Fatalf("default plugin path = %q, want %q", got, want)
	}
}

func TestParseOpenCodeMajor(t *testing.T) {
	cases := []struct {
		raw   string
		major int
		ok    bool
	}{
		{"opencode v2.6.7", 2, true},
		{"2.4.2", 2, true},
		{"1.18.32", 1, true},
		{"opencode v1.2.0-beta.1", 1, true},
		{"", 0, false},
		{"opencode dev", 0, false},
	}
	for _, tc := range cases {
		m, ok := parseOpenCodeMajor(tc.raw)
		if m != tc.major || ok != tc.ok {
			t.Errorf("parseOpenCodeMajor(%q) = (%d, %v), want (%d, %v)", tc.raw, m, ok, tc.major, tc.ok)
		}
	}
}

func TestOpenCodeInstallLifecycleAndLegacyMigration(t *testing.T) {
	swapOpenCodeVersion(t, "opencode v2.6.7")
	a := ByName("opencode")
	pluginsDir := filepath.Join(t.TempDir(), "plugins")
	path := filepath.Join(pluginsDir, "waypoint", "index.js")
	legacyPath := filepath.Join(pluginsDir, "waypoint.js")

	res, err := a.Install(path, InstallOpts{Exe: "/opt/bin/wp", OnlyIfInstalled: true})
	if err != nil || res.Changed || res.Present {
		t.Fatalf("only-if-installed before install = %+v (%v)", res, err)
	}

	// Seed a legacy loose waypoint.js plugin to verify install migrates & removes it.
	if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, []byte("// "+opencodeHookMarker+" schema=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err = a.Install(path, InstallOpts{Exe: "/opt/bin/wp"})
	if err != nil || !res.Changed {
		t.Fatalf("install = %+v (%v)", res, err)
	}
	if _, err := os.Stat(legacyPath); !os.IsNotExist(err) {
		t.Fatalf("legacy waypoint.js still present after install migration: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	for _, want := range []string{opencodeHookMarker, "permission", "evaluate", "execute.before", "execute.after", "session.created", "from_cache", "hasPermissionClassifier", "/opt/bin/wp", "--harness", "opencode"} {
		if !strings.Contains(src, want) {
			t.Fatalf("plugin missing %q", want)
		}
	}
	if strings.Contains(src, "lastPrompt") {
		t.Fatalf("plugin should not cache raw user prompts in lastPrompt")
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

	// Uninstall removes both the v2 plugin (and empty waypoint/ dir) and any legacy file.
	if err := os.WriteFile(legacyPath, []byte("// "+opencodeHookMarker+" schema=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err = a.Install(path, InstallOpts{Exe: "/opt/bin/wp", Uninstall: true})
	if err != nil || !res.Changed {
		t.Fatalf("uninstall = %+v (%v)", res, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("plugin still present after uninstall: %v", err)
	}
	if _, err := os.Stat(legacyPath); !os.IsNotExist(err) {
		t.Fatalf("legacy plugin still present after uninstall: %v", err)
	}
}

func TestOpenCodeInstallRefusesV1(t *testing.T) {
	swapOpenCodeVersion(t, "opencode v1.18.32")
	a := ByName("opencode")
	pluginsDir := filepath.Join(t.TempDir(), "plugins")
	path := filepath.Join(pluginsDir, "waypoint", "index.js")
	legacyPath := filepath.Join(pluginsDir, "waypoint.js")
	if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, []byte("// "+opencodeHookMarker+" schema=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := a.Install(path, InstallOpts{Exe: "/opt/bin/wp"})
	if err == nil || !strings.Contains(err.Error(), "v2+") {
		t.Fatalf("expected v1 refusal, got %v", err)
	}
	if _, statErr := os.Stat(legacyPath); statErr != nil {
		t.Fatalf("legacy 1.x plugin should be preserved on v1 refusal: %v", statErr)
	}
}

func TestOpenCodeInstallRefusesForeignPlugin(t *testing.T) {
	swapOpenCodeVersion(t, "opencode v2.6.7")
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

	// Bash preserves workdir as cwd.
	ev, err := a.Decode([]byte(`{
		"session_id": "ses_abc-1", "cwd": "/work/app", "hook_event_name": "PreToolUse",
		"tool_name": "bash", "tool_use_id": "call-1",
		"tool_input": {"command": "git status", "workdir": "/work/other"}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if ev.ToolName != ToolBash || ev.RawToolName != "bash" || !strings.Contains(string(ev.ToolInput), `"cwd":"/work/other"`) {
		t.Fatalf("bash decode = %+v input=%s", ev, ev.ToolInput)
	}

	// Write preserves explicit empty string content (distinguishing from absent).
	ev, err = a.Decode([]byte(`{
		"session_id": "ses_1", "hook_event_name": "PreToolUse", "tool_name": "write",
		"tool_input": {"filePath": "/work/app/empty.txt", "content": ""}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if ev.ToolName != ToolWrite || !strings.Contains(string(ev.ToolInput), `"content":""`) {
		t.Fatalf("empty write decode = %s %s", ev.ToolName, ev.ToolInput)
	}

	// Multi-edit preserves edits[] and malformed entries as empty maps.
	ev, err = a.Decode([]byte(`{
		"session_id": "ses_1", "hook_event_name": "PreToolUse", "tool_name": "multiedit",
		"tool_input": {"filePath": "/work/app/a.go", "edits": [{"oldString": "x", "newString": "y"}, "bad"]}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if ev.ToolName != ToolEdit || !strings.Contains(string(ev.ToolInput), `"edits":[`) || !strings.Contains(string(ev.ToolInput), `{}`) {
		t.Fatalf("multiedit decode = %s %s", ev.ToolName, ev.ToolInput)
	}

	// OpenCode question translates multiple -> multiSelect.
	ev, err = a.Decode([]byte(`{
		"session_id": "ses_1", "hook_event_name": "PreToolUse", "tool_name": "question",
		"tool_input": {"questions": [{"question": "Pick", "multiple": true, "options": [{"label": "A"}]}]}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if ev.ToolName != ToolAskUserQuestion || !strings.Contains(string(ev.ToolInput), `"multiSelect":true`) {
		t.Fatalf("question decode = %s %s", ev.ToolName, ev.ToolInput)
	}

	// PermissionEvaluate with multiple resources preserves all targets without truncation.
	ev, err = a.Decode([]byte(`{
		"session_id": "ses_abc-1", "cwd": "/work/app", "hook_event_name": "PermissionEvaluate",
		"tool_use_id": "call-2", "permission_action": "bash",
		"permission_resources": ["git status", "rm -rf /"], "permission_effect": "ask",
		"from_cache": false, "wp_decision": ""
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if ev.ToolName != ToolBash || ev.FromCache || !strings.Contains(string(ev.ToolInput), `"commands":["git status","rm -rf /"]`) {
		t.Fatalf("multi-cmd permission decode = %+v input=%s", ev, ev.ToolInput)
	}

	// webfetch maps to ToolWebFetch (never ToolRead).
	tool, input := NormalizeOpenCodePermission("webfetch", []string{"https://example.com"})
	if tool != ToolWebFetch || !strings.Contains(string(input), `"url":"https://example.com"`) {
		t.Fatalf("webfetch permission = %q %s", tool, input)
	}

	// Unknown permission action fails safe to ("", nil).
	if tool, input := NormalizeOpenCodePermission("mcp_custom", []string{"x"}); tool != "" || input != nil {
		t.Fatalf("unknown permission = %q %s, want empty/nil", tool, input)
	}

	// Non-tool permission (external_directory / doom_loop) raised during a cached
	// read/bash tool call must NOT reuse the cached tool call or wp_decision.
	ev, err = a.Decode([]byte(`{
		"session_id": "ses_abc-1", "cwd": "/work/app", "hook_event_name": "PermissionEvaluate",
		"tool_use_id": "call-ext-1", "permission_action": "external_directory",
		"permission_resources": ["/etc"], "permission_effect": "ask",
		"tool_name": "read", "tool_input": {"filePath": "/etc/hosts"},
		"from_cache": true, "wp_decision": "allow"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if ev.ToolName != "" || ev.FromCache || ev.WPDecision != "" || ev.RawToolName != "external_directory" {
		t.Fatalf("external_directory over cached read = %+v, want empty ToolName, FromCache=false, WPDecision=''", ev)
	}

	// OpenCode "edit" permission action matches a cached "write" tool call and preserves content.
	ev, err = a.Decode([]byte(`{
		"session_id": "ses_abc-1", "cwd": "/work/app", "hook_event_name": "PermissionEvaluate",
		"tool_use_id": "call-w-1", "permission_action": "edit",
		"permission_resources": ["/work/app/a.go"], "permission_effect": "ask",
		"tool_name": "write", "tool_input": {"filePath": "/work/app/a.go", "content": "pkg"},
		"from_cache": true
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if ev.ToolName != ToolWrite || !ev.FromCache || !strings.Contains(string(ev.ToolInput), `"content":"pkg"`) {
		t.Fatalf("edit permission over cached write = %+v input=%s", ev, ev.ToolInput)
	}

	// IsProtectedConfigPath protects XDG_CONFIG_HOME/opencode, WP_OPENCODE_PLUGIN,
	// and WP_PERMISSION_CLASSIFIER.
	xdgEnv := func(k string) string {
		switch k {
		case "XDG_CONFIG_HOME":
			return "/custom/xdg"
		case "WP_OPENCODE_PLUGIN":
			return "/opt/plugins/waypoint/index.js"
		case "WP_PERMISSION_CLASSIFIER":
			return "/opt/hooks/pre_tool_guard.py"
		}
		return ""
	}
	for _, p := range []string{
		"/custom/xdg/opencode/plugins/waypoint/index.js",
		"/opt/plugins/waypoint/index.js",
		"/opt/hooks/pre_tool_guard.py",
	} {
		if !IsProtectedConfigPath(p, "/home/u", xdgEnv) {
			t.Errorf("IsProtectedConfigPath(%q) = false, want true", p)
		}
	}

	// apply_patch extracts per-file diffs.
	patch := "*** Begin Patch\n*** Update File: a.go\n-old\n+new\n*** Add File: b.go\n+hello\n*** End Patch"
	tool, input = NormalizeTool("opencode", "apply_patch", json.RawMessage(`{"patchText":`+mustJSON(t, patch)+`,"workdir":"/repo"}`))
	if tool != ToolEdit || !strings.Contains(string(input), `"/repo/a.go"`) || !strings.Contains(string(input), `"/repo/b.go"`) || !strings.Contains(string(input), `"edits":[`) {
		t.Fatalf("apply_patch = %s %s", tool, input)
	}
}

func TestOpenCodeEncodeDecisions(t *testing.T) {
	a := ByName("opencode")
	cases := []struct {
		reply  Reply
		want   []string
		forbid []string
	}{
		{Reply{Event: EventPermission, Decision: "allow"}, []string{`"decision":"allow"`}, nil},
		{Reply{Event: EventPermission, Decision: "deny", Reason: "nope"}, []string{`"decision":"deny"`, `"reason":"nope"`}, nil},
		{Reply{Event: EventPermission, Decision: "ask"}, []string{`"decision":"ask"`}, nil},
		{Reply{Event: EventPreToolUse, Decision: "deny", Reason: "blocked"}, []string{`"decision":"deny"`}, nil},
		{Reply{Event: EventPreToolUse, StopTurn: true, StopReason: "quota"}, []string{`"stop":true`, `"stopReason":"quota"`}, nil},
		{Reply{Event: EventStop, Decision: "continue", Reason: "keep going", SystemMessage: "note"}, []string{`"decision":"continue"`, `"reason":"keep going"`, `"systemMessage":"note"`}, nil},
		{Reply{Event: EventStop, SystemMessage: "deferred only"}, []string{`{}`}, []string{`systemMessage`}},
		{Reply{Event: EventPreToolUse}, []string{`{}`}, nil},
	}
	for _, tc := range cases {
		out := string(a.Encode(tc.reply))
		for _, want := range tc.want {
			if !strings.Contains(out, want) {
				t.Fatalf("encode %+v = %s, want %s", tc.reply, out, want)
			}
		}
		for _, forbid := range tc.forbid {
			if strings.Contains(out, forbid) {
				t.Fatalf("encode %+v = %s, must not contain %s", tc.reply, out, forbid)
			}
		}
	}
}

func TestOpenCodeAndAntigravityUnifiedToolNormalization(t *testing.T) {
	// OpenCode view alias + large offset integer preserved.
	tool, args := NormalizeTool("opencode", "view", json.RawMessage(`{"filePath":"x.go","offset":9007199254740993,"limit":25}`))
	if tool != ToolRead || !strings.Contains(string(args), `"file_path":"x.go"`) || !strings.Contains(string(args), `9007199254740993`) || !strings.Contains(string(args), `"limit":25`) {
		t.Fatalf("opencode view = (%q, %s)", tool, args)
	}

	// OpenCode patch accepts "input" fallback alongside "patchText"/"patch".
	patch := "*** Begin Patch\n*** Update File: main.go\n-old\n+new\n*** End Patch"
	tool, args = NormalizeTool("opencode", "patch", json.RawMessage(`{"input":`+mustJSON(t, patch)+`,"cwd":"/repo"}`))
	if tool != ToolEdit || !strings.Contains(string(args), `"/repo/main.go"`) || !strings.Contains(string(args), `"edits":[`) {
		t.Fatalf("opencode patch(input) = (%q, %s)", tool, args)
	}

	// OpenCode grep preserves path/include while canonicalizing query -> pattern.
	tool, args = NormalizeTool("opencode", "grep", json.RawMessage(`{"query":"needle","path":"src","include":"*.go"}`))
	if tool != ToolGrep || !strings.Contains(string(args), `"pattern":"needle"`) || !strings.Contains(string(args), `"path":"src"`) || !strings.Contains(string(args), `"include":"*.go"`) {
		t.Fatalf("opencode grep = (%q, %s)", tool, args)
	}

	// OpenCode list alias maps path -> pattern while preserving extra fields.
	tool, args = NormalizeTool("opencode", "list", json.RawMessage(`{"path":"internal/","depth":2}`))
	if tool != ToolGlob || !strings.Contains(string(args), `"pattern":"internal/"`) || !strings.Contains(string(args), `"depth":2`) {
		t.Fatalf("opencode list = (%q, %s)", tool, args)
	}

	// OpenCode webfetch/websearch canonicalize URL/Query while preserving extra fields.
	tool, args = NormalizeTool("opencode", "webfetch", json.RawMessage(`{"URL":"https://example.com","format":"markdown"}`))
	if tool != ToolWebFetch || !strings.Contains(string(args), `"url":"https://example.com"`) || !strings.Contains(string(args), `"format":"markdown"`) {
		t.Fatalf("opencode webfetch = (%q, %s)", tool, args)
	}
	tool, args = NormalizeTool("opencode", "web_search", json.RawMessage(`{"Query":"waypoint","num":5}`))
	if tool != ToolWebSearch || !strings.Contains(string(args), `"query":"waypoint"`) || !strings.Contains(string(args), `"num":5`) {
		t.Fatalf("opencode web_search = (%q, %s)", tool, args)
	}

	// OpenCode skill maps name/skill -> Skill{skill}.
	tool, args = NormalizeTool("opencode", "skill", json.RawMessage(`{"name":"pr-workflow"}`))
	if tool != "Skill" || !strings.Contains(string(args), `"skill":"pr-workflow"`) {
		t.Fatalf("opencode skill = (%q, %s)", tool, args)
	}

	// OpenCode task preserves model and falls back description to prompt.
	tool, args = NormalizeTool("opencode", "task", json.RawMessage(`{"agent":"explore","prompt":"find files","model":"flash"}`))
	if tool != ToolAgent || !strings.Contains(string(args), `"subagent_type":"explore"`) || !strings.Contains(string(args), `"description":"find files"`) || !strings.Contains(string(args), `"model":"flash"`) {
		t.Fatalf("opencode task = (%q, %s)", tool, args)
	}

	// Antigravity search_web, read_url_content, and send_message.
	tool, args = NormalizeTool("antigravity", "search_web", json.RawMessage(`{"query":"go json"}`))
	if tool != ToolWebSearch || !strings.Contains(string(args), `"query":"go json"`) {
		t.Fatalf("antigravity search_web = (%q, %s)", tool, args)
	}
	tool, args = NormalizeTool("antigravity", "read_url_content", json.RawMessage(`{"Url":"https://example.org"}`))
	if tool != ToolWebFetch || !strings.Contains(string(args), `"url":"https://example.org"`) {
		t.Fatalf("antigravity read_url_content = (%q, %s)", tool, args)
	}
	tool, args = NormalizeTool("antigravity", "send_message", json.RawMessage(`{"Recipient":"sub-1","Message":"hello"}`))
	if tool != "SendMessage" || !strings.Contains(string(args), `"to":"sub-1"`) || !strings.Contains(string(args), `"message":"hello"`) {
		t.Fatalf("antigravity send_message = (%q, %s)", tool, args)
	}
}
