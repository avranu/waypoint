package harness

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func opencodeEnv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestOpenCodeInstalled(t *testing.T) {
	a := ByName("opencode")
	if a == nil {
		t.Fatal("opencode adapter not registered")
	}
	noPath := func(string) (string, error) { return "", errors.New("not found") }
	yesPath := func(string) (string, error) { return "/usr/bin/opencode", nil }

	cases := []struct {
		name     string
		home     string
		env      map[string]string
		lookPath func(string) (string, error)
		want     bool
	}{
		{"OPENCODE env", "/home/u", map[string]string{"OPENCODE": "1"}, noPath, true},
		{"session id env", "/home/u", map[string]string{"OPENCODE_SESSION_ID": "ses_1"}, noPath, true},
		{"plugin env", "/home/u", map[string]string{"WP_OPENCODE_PLUGIN": "/x/index.js"}, noPath, true},
		{"lookPath", "/home/u", nil, yesPath, true},
		{"config dir exists", "", nil, noPath, true},
		{"nothing", "/home/u", nil, noPath, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := tc.home
			if tc.name == "config dir exists" {
				home = t.TempDir()
				if err := os.MkdirAll(filepath.Join(home, ".config", "opencode"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if got := a.Installed(home, opencodeEnv(tc.env), tc.lookPath); got != tc.want {
				t.Errorf("Installed = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOpenCodeConfigPath(t *testing.T) {
	a := ByName("opencode")
	cases := []struct {
		name string
		home string
		env  map[string]string
		want string
	}{
		{"override", "/home/u", map[string]string{"WP_OPENCODE_PLUGIN": "/custom/p.js"}, "/custom/p.js"},
		{"xdg", "/home/u", map[string]string{"XDG_CONFIG_HOME": "/xdg"}, "/xdg/opencode/plugins/waypoint/index.js"},
		{"home default", "/home/u", nil, "/home/u/.config/opencode/plugins/waypoint/index.js"},
		{"no home no xdg", "", nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := a.ConfigPath(tc.home, opencodeEnv(tc.env)); got != tc.want {
				t.Errorf("ConfigPath = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestOpenCodeDecode(t *testing.T) {
	a := ByName("opencode")
	raw := []byte(`{
		"session_id": "ses abc/123",
		"cwd": "/work/repo",
		"hook_event_name": "PreToolUse",
		"tool_name": "bash",
		"tool_use_id": "call-1",
		"tool_input": {"command": "ls -la", "workdir": "/work/repo/sub"}
	}`)
	ev, err := a.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Harness != "opencode" || ev.Event != EventPreToolUse || ev.Cwd != "/work/repo" {
		t.Fatalf("decode = %+v", ev)
	}
	if ev.SessionID == "" || strings.ContainsAny(ev.SessionID, " /") {
		t.Fatalf("session id = %q, want sanitized", ev.SessionID)
	}
	if ev.RawToolName != "bash" || ev.ToolName != ToolBash {
		t.Fatalf("tool = %q/%q, want bash/Bash", ev.RawToolName, ev.ToolName)
	}
	var in map[string]any
	if err := json.Unmarshal(ev.ToolInput, &in); err != nil {
		t.Fatal(err)
	}
	// workdir must land in canonical cwd (audit #11510), not be dropped.
	if in["command"] != "ls -la" || in["cwd"] != "/work/repo/sub" {
		t.Fatalf("tool_input = %v", in)
	}
}

func TestOpenCodeEncode(t *testing.T) {
	a := ByName("opencode")
	if got := string(a.Encode(Reply{})); got != "{}\n" {
		t.Fatalf("empty encode = %q, want {}\\n", got)
	}
	decode := func(b []byte) map[string]any {
		t.Helper()
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("encode %q: %v", b, err)
		}
		return m
	}
	deny := decode(a.Encode(Reply{Event: EventPreToolUse, Decision: "deny", Reason: "nope"}))
	if deny["decision"] != "deny" || deny["reason"] != "nope" {
		t.Fatalf("deny encode = %v", deny)
	}
	allow := decode(a.Encode(Reply{Event: EventPreToolUse, Decision: "allow", Reason: "ok"}))
	if allow["decision"] != "allow" || allow["reason"] != "ok" {
		t.Fatalf("allow encode = %v", allow)
	}
	// Non-continuing Stop must omit systemMessage (finding #11518): dispatch
	// defers it durably; encoding it here would double-deliver.
	stop := decode(a.Encode(Reply{Event: EventStop, SystemMessage: "note"}))
	if _, ok := stop["systemMessage"]; ok {
		t.Fatalf("non-continue Stop encode = %v, want no systemMessage", stop)
	}
	cont := decode(a.Encode(Reply{Event: EventStop, Decision: "continue", Reason: "keep going", SystemMessage: "note"}))
	if cont["decision"] != "continue" || cont["systemMessage"] != "note" {
		t.Fatalf("continue Stop encode = %v", cont)
	}
	ctx := decode(a.Encode(Reply{Event: EventSessionStart, Context: "hello"}))
	if ctx["additionalContext"] != "hello" {
		t.Fatalf("context encode = %v", ctx)
	}
}

func TestOpenCodeInstallLifecycle(t *testing.T) {
	oldVer := OpenCodeVersionFn
	OpenCodeVersionFn = func() string { return "opencode v2.6.7" }
	t.Cleanup(func() { OpenCodeVersionFn = oldVer })

	a := ByName("opencode")
	dir := t.TempDir()
	path := filepath.Join(dir, "plugins", "waypoint", "index.js")

	// Fresh install writes the plugin with marker, permission bridge, schema.
	res, err := a.Install(path, InstallOpts{Exe: "/opt/bin/wp"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Changed || res.Present {
		t.Fatalf("fresh install = %+v", res)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for _, want := range []string{opencodeHookMarker, "schema=6", "permission.hook", "evaluate", "pre_tool_guard"} {
		if !strings.Contains(s, want) {
			t.Errorf("plugin missing %q", want)
		}
	}
	if !strings.Contains(s, "/opt/bin/wp") {
		t.Error("plugin missing exe path")
	}

	// Idempotent second install.
	res2, err := a.Install(path, InstallOpts{Exe: "/opt/bin/wp", KeepNoPrompts: true})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Changed || !res2.Present {
		t.Fatalf("second install = %+v, want unchanged+present", res2)
	}

	// KeepNoPrompts preserves an existing no_prompts=true.
	res3, err := a.Install(path, InstallOpts{Exe: "/opt/bin/wp", NoPrompts: true})
	if err != nil || !res3.Changed || !res3.NoPrompts {
		t.Fatalf("no-prompts install = %+v (%v)", res3, err)
	}
	res4, err := a.Install(path, InstallOpts{Exe: "/opt/bin/wp", KeepNoPrompts: true})
	if err != nil {
		t.Fatal(err)
	}
	if res4.Changed {
		raw2, _ := os.ReadFile(path)
		t.Fatalf("KeepNoPrompts install changed file:\n%s", raw2)
	}

	// Uninstall removes plugin and the now-empty waypoint dir (any backup
	// file from an earlier update stays beside it, so clear those first).
	if baks, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "index.js.bak-*")); len(baks) > 0 {
		for _, b := range baks {
			if err := os.Remove(b); err != nil {
				t.Fatal(err)
			}
		}
	}
	res5, err := a.Install(path, InstallOpts{Uninstall: true})
	if err != nil || !res5.Changed {
		t.Fatalf("uninstall = %+v (%v)", res5, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("plugin still exists after uninstall: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("waypoint dir still exists after uninstall: %v", err)
	}
}

func TestOpenCodeInstallEdgeCases(t *testing.T) {
	oldVer := OpenCodeVersionFn
	t.Cleanup(func() { OpenCodeVersionFn = oldVer })

	a := ByName("opencode")
	dir := t.TempDir()
	path := filepath.Join(dir, "plugins", "waypoint", "index.js")

	OpenCodeVersionFn = func() string { return "opencode v2.6.7" }

	// OnlyIfInstalled no-op when absent.
	res, err := a.Install(path, InstallOpts{Exe: "wp", OnlyIfInstalled: true})
	if err != nil || res.Changed {
		t.Fatalf("OnlyIfInstalled absent = %+v (%v)", res, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("OnlyIfInstalled wrote a file")
	}

	// DryRun writes nothing.
	res, err = a.Install(path, InstallOpts{Exe: "wp", DryRun: true})
	if err != nil || !res.Changed {
		t.Fatalf("DryRun = %+v (%v)", res, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("DryRun wrote a file")
	}

	// Foreign file at path errors and is untouched.
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	foreign := "// someone else's plugin\n"
	if err := os.WriteFile(path, []byte(foreign), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Install(path, InstallOpts{Exe: "wp"}); err == nil {
		t.Fatal("foreign file install = nil error, want error")
	}
	got, _ := os.ReadFile(path)
	if string(got) != foreign {
		t.Fatalf("foreign file was modified: %q", got)
	}

	// Legacy loose waypoint.js is cleaned up on uninstall.
	legacy := filepath.Join(dir, "plugins", "waypoint.js")
	if err := os.WriteFile(legacy, []byte("// "+opencodeHookMarker+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	res, err = a.Install(path, InstallOpts{Uninstall: true})
	if err != nil || !res.Changed {
		t.Fatalf("legacy uninstall = %+v (%v)", res, err)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatal("legacy waypoint.js still exists")
	}

	// v1 refused, v2 and unknown allowed.
	OpenCodeVersionFn = func() string { return "opencode v1.2.3" }
	if _, err := a.Install(path, InstallOpts{Exe: "wp"}); err == nil || !strings.Contains(err.Error(), "v2") {
		t.Fatalf("v1 install err = %v, want v2 refusal", err)
	}
	OpenCodeVersionFn = func() string { return "" }
	if _, err := a.Install(path, InstallOpts{Exe: "wp"}); err != nil {
		t.Fatalf("unknown-version install = %v", err)
	}
}

func TestNormalizeOpenCodeTool(t *testing.T) {
	cases := []struct {
		name   string
		tool   string
		args   string
		want   string
		check  map[string]any
		notHas []string
	}{
		{"shell workdir", "shell", `{"command":"ls","workdir":"/repo/sub"}`, ToolBash, map[string]any{"command": "ls", "cwd": "/repo/sub"}, nil},
		{"bash cwd", "bash", `{"command":"ls","cwd":"/repo"}`, ToolBash, map[string]any{"command": "ls", "cwd": "/repo"}, nil},
		{"read filePath", "read", `{"filePath":"/a/b.go","offset":3}`, ToolRead, map[string]any{"file_path": "/a/b.go"}, nil},
		{"write", "write", `{"filePath":"/a/b.go","content":"x"}`, ToolWrite, map[string]any{"file_path": "/a/b.go", "content": "x"}, nil},
		{"edit", "edit", `{"filePath":"/a/b.go","oldString":"o","newString":"n"}`, ToolEdit, map[string]any{"file_path": "/a/b.go", "old_string": "o", "new_string": "n"}, nil},
		{"question multiple", "question", `{"questions":[{"question":"q?","multiple":true,"options":[{"label":"a"}]}]}`, ToolAskUserQuestion, nil, nil},
		{"webfetch", "webfetch", `{"url":"https://example.com"}`, "WebFetch", map[string]any{"url": "https://example.com"}, nil},
		{"websearch", "websearch", `{"query":"x"}`, "WebSearch", map[string]any{"query": "x"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, out := NormalizeTool("opencode", tc.tool, json.RawMessage(tc.args))
			if got != tc.want {
				t.Fatalf("NormalizeTool = %q, want %q", got, tc.want)
			}
			var m map[string]any
			if err := json.Unmarshal(out, &m); err != nil {
				t.Fatalf("out %q: %v", out, err)
			}
			for k, v := range tc.check {
				if m[k] != v {
					t.Errorf("out[%q] = %v, want %v (all: %v)", k, m[k], v, m)
				}
			}
			if tc.tool == "question" {
				qs, _ := m["questions"].([]any)
				if len(qs) != 1 {
					t.Fatalf("questions = %v", m["questions"])
				}
				q0, _ := qs[0].(map[string]any)
				if q0["multiSelect"] != true {
					t.Errorf("question multiSelect = %v, want true (multiple -> multiSelect)", q0)
				}
			}
		})
	}

	// apply_patch via patchText paths (codex patch arg keys include patchText).
	got, out := NormalizeTool("opencode", "apply_patch", json.RawMessage(`{"patchText":"*** Begin Patch\n*** Update File: /tmp/x.go\n@@\n-a\n+b\n*** End Patch"}`))
	if got != ToolEdit {
		t.Fatalf("apply_patch = %q, want Edit", got)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	if m["file_path"] != "/tmp/x.go" {
		t.Fatalf("apply_patch out = %v, want file_path /tmp/x.go", m)
	}
}
