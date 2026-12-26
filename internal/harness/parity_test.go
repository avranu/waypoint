package harness

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestAllFiveHarnessesRegisteredAndParity enforces the core invariant of WP-2682:
// all 5 harnesses (claude, antigravity, gemini-cli, codex, opencode) must be
// registered adapters with working env detection, session ID resolution,
// protected config path rules, tool normalization, and StripAgentEnv coverage.
func TestAllFiveHarnessesRegisteredAndParity(t *testing.T) {
	wantHarnesses := []string{"claude", "antigravity", "gemini-cli", "codex", "opencode"}
	all := All()
	if len(all) != len(wantHarnesses) {
		t.Fatalf("All() returned %d adapters, want %d", len(all), len(wantHarnesses))
	}
	for _, name := range wantHarnesses {
		a := ByName(name)
		if a == nil {
			t.Fatalf("ByName(%q) = nil", name)
		}
		if !a.Caps().Hooks {
			t.Errorf("%s adapter must advertise Caps().Hooks = true", name)
		}
		if a.AgentIdentity() == "" || a.Label() == "" || a.SchemaVersion() <= 0 {
			t.Errorf("%s adapter missing metadata: identity=%q label=%q schema=%d", name, a.AgentIdentity(), a.Label(), a.SchemaVersion())
		}
		if AgentForCLI(name) != a.AgentIdentity() {
			t.Errorf("AgentForCLI(%q) = %q, want %q", name, AgentForCLI(name), a.AgentIdentity())
		}
	}

	// Unsandboxed Codex detection via CODEX_THREAD_ID alone (WP-2682).
	codexEnv := func(k string) string {
		if k == "CODEX_THREAD_ID" {
			return "thr.codex-123"
		}
		return ""
	}
	if got := DetectCLI(codexEnv); got != "codex" {
		t.Errorf("DetectCLI(CODEX_THREAD_ID only) = %q, want codex", got)
	}
	if sid, cli := DetectEnvSessionID(codexEnv); cli != "codex" || sid != "thr.codex-123" {
		t.Errorf("DetectEnvSessionID(codex) = (%q, %q), want (thr.codex-123, codex)", sid, cli)
	}

	// OpenCode native OPENCODE_SESSION_ID detection.
	ocEnv := func(k string) string {
		if k == "OPENCODE_SESSION_ID" {
			return "ses_abc123"
		}
		return ""
	}
	if got := DetectCLI(ocEnv); got != "opencode" {
		t.Errorf("DetectCLI(OPENCODE_SESSION_ID) = %q, want opencode", got)
	}
	if sid, cli := DetectEnvSessionID(ocEnv); cli != "opencode" || sid != "ses_abc123" {
		t.Errorf("DetectEnvSessionID(opencode) = (%q, %q), want (ses_abc123, opencode)", sid, cli)
	}

	// StripAgentEnv removes every agent-shell marker so DetectAgent returns "".
	fullEnv := []string{"HOME=/home/user", "PATH=/usr/bin", "WAYPOINT_TOKEN=tok"}
	for _, k := range AgentEnvVars {
		fullEnv = append(fullEnv, k+"=1")
	}
	stripped := StripAgentEnv(fullEnv)
	envMap := map[string]string{}
	for _, kv := range stripped {
		k, v, _ := strings.Cut(kv, "=")
		envMap[k] = v
	}
	if got := DetectAgent(func(k string) string { return envMap[k] }); got != "" {
		t.Errorf("DetectAgent after StripAgentEnv = %q, want empty", got)
	}
	if envMap["HOME"] != "/home/user" || envMap["WAYPOINT_TOKEN"] != "tok" {
		t.Errorf("StripAgentEnv removed non-agent vars: %+v", envMap)
	}

	// Protected config paths cover GEMINI_CLI_HOME, XDG_CONFIG_HOME/opencode,
	// WP_OPENCODE_PLUGIN, and project-local .opencode/ + opencode.json*.
	home := "/home/dev"
	customEnv := func(k string) string {
		switch k {
		case "GEMINI_CLI_HOME":
			return "/alt/gemini-home"
		case "XDG_CONFIG_HOME":
			return "/alt/xdg"
		case "WP_OPENCODE_PLUGIN":
			return "/custom/oc/waypoint/index.js"
		}
		return ""
	}
	for _, p := range []string{
		"/alt/gemini-home/.gemini/settings.json",
		"/alt/gemini-home/.gemini/hooks/guard.sh",
		"/alt/xdg/opencode/plugins/waypoint/index.js",
		"/custom/oc/waypoint/index.js",
		"/repo/.opencode/plugins/waypoint/index.js",
		"/repo/opencode.json",
		"/repo/opencode.jsonc",
	} {
		if !IsProtectedConfigPath(p, home, customEnv) {
			t.Errorf("IsProtectedConfigPath(%q) = false, want true", p)
		}
	}

	// Gemini CLI BeforeTool must have 300s timeout (300000 ms) to match gate hooks.
	for _, sp := range geminiHookSpecs {
		if sp.event == "BeforeTool" && sp.timeoutMS != 300000 {
			t.Errorf("gemini BeforeTool timeout = %d ms, want 300000", sp.timeoutMS)
		}
	}
	// Gemini CLI decodes agent_id/agent_type when present.
	gm := ByName("gemini-cli")
	gev, err := gm.Decode([]byte(`{"session_id":"g1","hook_event_name":"BeforeAgent","prompt":"hi","agent_id":"sub-1","agent_type":"reviewer"}`))
	if err != nil || gev.AgentID != "sub-1" || gev.AgentType != "reviewer" {
		t.Fatalf("gemini Decode subagent fields = %+v (%v)", gev, err)
	}
}

func TestOpenCodeCodecAndInstall(t *testing.T) {
	oldVerFn := OpenCodeVersionFn
	OpenCodeVersionFn = func() string { return "opencode v2.4.2" }
	t.Cleanup(func() { OpenCodeVersionFn = oldVerFn })

	a := ByName("opencode")
	if a == nil {
		t.Fatal("opencode adapter not registered")
	}

	// Decode + tool normalization across bash/read/write/edit/subagent/task/question.
	for _, tc := range []struct {
		rawTool string
		rawArgs string
		want    string
		checks  []string
	}{
		{"bash", `{"command":"rm -rf /tmp/x","workdir":"/home/u/other-repo","timeout":300000,"run_in_background":true}`, ToolBash, []string{`"command":"rm -rf /tmp/x"`, `"cwd":"/home/u/other-repo"`, `"timeout":300000`, `"run_in_background":true`}},
		{"shell", `{"cmd":"ls","cwd":"/tmp/dir","background":true}`, ToolBash, []string{`"command":"ls"`, `"cwd":"/tmp/dir"`, `"run_in_background":true`}},
		{"read", `{"filePath":"/repo/a.go","offset":10}`, ToolRead, []string{`"file_path":"/repo/a.go"`}},
		{"write", `{"filePath":"/repo/b.go","content":"hi"}`, ToolWrite, []string{`"file_path":"/repo/b.go"`}},
		{"edit", `{"filePath":"/repo/c.go","oldString":"a","newString":"b"}`, ToolEdit, []string{`"file_path":"/repo/c.go"`}},
		{"apply_patch", `{"patchText":"*** Begin Patch\n*** Update File: main.go\n@@\n-a\n+b\n*** End Patch"}`, ToolEdit, []string{`"file_path":"main.go"`}},
		{"subagent", `{"agent":"researcher","prompt":"audit","background":true}`, ToolAgent, []string{`"subagent_type":"researcher"`, `"prompt":"audit"`, `"run_in_background":true`}},
		{"task", `{"prompt":"check"}`, ToolAgent, []string{`"prompt":"check"`}},
		{"question", `{"questions":[{"question":"Pick many","multiple":true,"options":[{"label":"A"},{"label":"B"}]}]}`, "AskUserQuestion", []string{`"multiSelect":true`}},
	} {
		payload, _ := json.Marshal(map[string]any{
			"session_id":      "ses_test.1",
			"cwd":             "/repo",
			"hook_event_name": EventPreToolUse,
			"tool_name":       tc.rawTool,
			"tool_input":      json.RawMessage(tc.rawArgs),
		})
		ev, err := a.Decode(payload)
		if err != nil {
			t.Fatalf("Decode(%s): %v", tc.rawTool, err)
		}
		if ev.ToolName != tc.want {
			t.Errorf("Decode(%s) tool = %q, want %q", tc.rawTool, ev.ToolName, tc.want)
		}
		for _, wantSub := range tc.checks {
			if !strings.Contains(string(ev.ToolInput), wantSub) {
				t.Errorf("Decode(%s) input = %s, want contains %q", tc.rawTool, ev.ToolInput, wantSub)
			}
		}
	}

	// Encode replies: PreToolUse deny, UserPromptSubmit StopTurn, PostToolUse context,
	// Stop continue, and non-continuing Stop omits systemMessage (deferred by hook_dispatch.go).
	if got := string(a.Encode(Reply{Event: EventPreToolUse, Decision: "deny", Reason: "protected"})); !strings.Contains(got, `"decision":"deny"`) || !strings.Contains(got, `"protected"`) {
		t.Errorf("PreToolUse deny = %s", got)
	}
	if got := string(a.Encode(Reply{Event: EventUserPromptSubmit, StopTurn: true, StopReason: "wp help"})); !strings.Contains(got, `"stop":true`) || !strings.Contains(got, `"wp help"`) {
		t.Errorf("StopTurn = %s", got)
	}
	if got := string(a.Encode(Reply{Event: EventPostToolUse, Context: "note"})); !strings.Contains(got, `"additionalContext":"note"`) {
		t.Errorf("PostToolUse context = %s", got)
	}
	if got := string(a.Encode(Reply{Event: EventStop, Decision: "continue", Reason: "keep going"})); !strings.Contains(got, `"decision":"continue"`) {
		t.Errorf("Stop continue = %s", got)
	}
	if got := string(a.Encode(Reply{Event: EventStop, SystemMessage: "protected diff"})); strings.Contains(got, "systemMessage") {
		t.Errorf("non-continuing Stop must omit systemMessage to avoid double delivery, got %s", got)
	}

	// Install, legacy loose waypoint.js cleanup, idempotent reinstall, KeepNoPrompts,
	// symlink preservation (configTarget), unmanaged refusal, and uninstall.
	dir := t.TempDir()
	path := filepath.Join(dir, "plugins", "waypoint", "index.js")
	legacyLoose := filepath.Join(dir, "plugins", "waypoint.js")
	if err := os.MkdirAll(filepath.Dir(legacyLoose), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyLoose, []byte("// waypoint-opencode-hooks schema=2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dry, err := a.Install(path, InstallOpts{Exe: "/opt/wp", DryRun: true})
	if err != nil || !dry.Changed || dry.Present {
		t.Fatalf("dry install = %+v (%v)", dry, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("dry install wrote file")
	}
	res, err := a.Install(path, InstallOpts{Exe: "/opt/wp", NoPrompts: true})
	if err != nil || !res.Changed || !res.NoPrompts {
		t.Fatalf("install = %+v (%v)", res, err)
	}
	if _, err := os.Stat(legacyLoose); !os.IsNotExist(err) {
		t.Errorf("install should clean up legacy managed plugins/waypoint.js")
	}
	body := string(readFile(t, path))
	for _, want := range []string{
		"waypoint-opencode-hooks",
		`import { execFile } from "node:child_process"`,
		"export default {",
		`id: "waypoint"`,
		"setup: async (ctx)",
		`ctx.tool.hook("execute.before"`,
		`ctx.tool.hook("execute.after"`,
		`ctx.permission.hook("evaluate"`,
		`ctx.session.hook("prompt"`,
		`ctx.session.hook("context"`,
		`ctx.session.hook("experimental.idle"`,
		`ctx.shell.hook("create.before"`,
		"ctx.event.subscribe",
		"ctx.session.synthetic",
		"stop_hook_active",
		"no_prompts=true",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("generated waypoint/index.js missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "execFileSync") || strings.Contains(body, "WaypointHooks") {
		t.Errorf("generated plugin must not use blocking execFileSync or legacy 1.x WaypointHooks:\n%s", body)
	}
	// KeepNoPrompts preserves no_prompts=true on refresh.
	re, err := a.Install(path, InstallOpts{Exe: "/opt/wp", KeepNoPrompts: true})
	if err != nil || re.Changed || !re.Present || !re.NoPrompts {
		t.Fatalf("reinstall = %+v (%v)", re, err)
	}
	// Symlink preservation via configTarget (c11408).
	symDir := t.TempDir()
	realTarget := filepath.Join(symDir, "dotfiles-waypoint.js")
	linkPath := filepath.Join(symDir, "plugins", "waypoint", "index.js")
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(realTarget, []byte("// waypoint-opencode-hooks schema=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realTarget, linkPath); err != nil {
		t.Fatal(err)
	}
	if symRes, err := a.Install(linkPath, InstallOpts{Exe: "/opt/wp"}); err != nil || !symRes.Changed {
		t.Fatalf("symlink install = %+v (%v)", symRes, err)
	}
	fi, err := os.Lstat(linkPath)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink was replaced instead of preserved: mode=%v err=%v", fi, err)
	}
	wantSchema := fmt.Sprintf("schema=%d", a.SchemaVersion())
	if !strings.Contains(string(readFile(t, realTarget)), wantSchema) {
		t.Errorf("symlink target was not updated to %s", wantSchema)
	}
	// Uninstall removes managed file.
	un, err := a.Install(path, InstallOpts{Uninstall: true})
	if err != nil || !un.Changed {
		t.Fatalf("uninstall = %+v (%v)", un, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("uninstall left file behind")
	}
	// 5745.2: Uninstall also removes a standalone legacy loose plugins/waypoint.js.
	legacyOnly := filepath.Join(filepath.Dir(filepath.Dir(path)), "waypoint.js")
	if err := os.WriteFile(legacyOnly, []byte("// "+opencodeHookMarker+" schema=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unLeg, err := a.Install(path, InstallOpts{Uninstall: true})
	if err != nil || !unLeg.Changed {
		t.Fatalf("uninstall legacy-only = %+v (%v), want Changed=true", unLeg, err)
	}
	if _, err := os.Stat(legacyOnly); !os.IsNotExist(err) {
		t.Fatalf("uninstall left legacy plugins/waypoint.js behind")
	}
	// 5745.1: OpenCode 1.x is refused explicitly with a v2+ error, does not write
	// waypoint/index.js, and leaves any existing legacy 1.x plugin intact.
	OpenCodeVersionFn = func() string { return "opencode 1.18.32" }
	if err := os.WriteFile(legacyOnly, []byte("// "+opencodeHookMarker+" schema=2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Install(path, InstallOpts{Exe: "/opt/wp"}); err == nil || !strings.Contains(err.Error(), "require OpenCode v2+") {
		t.Fatalf("expected OpenCode v2+ error on 1.x, got err=%v", err)
	}
	if _, err := os.Stat(legacyOnly); err != nil {
		t.Errorf("expected OpenCode 1.x refusal to preserve legacy waypoint.js, stat err=%v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("expected OpenCode 1.x refusal not to write waypoint/index.js")
	}
	OpenCodeVersionFn = func() string { return "opencode v2.4.2" }
	_ = os.Remove(legacyOnly)
	// Unmanaged file is never overwritten.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("// user custom plugin\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Install(path, InstallOpts{Exe: "/opt/wp"}); err == nil {
		t.Fatalf("expected error refusing to overwrite unmanaged waypoint/index.js")
	}
}

func TestOpenCodeCapabilitiesAndPermissionNormalization(t *testing.T) {
	oc := ByName("opencode")
	agy := ByName("antigravity")
	if oc == nil || agy == nil {
		t.Fatalf("expected opencode and antigravity adapters")
	}
	if oc.Caps().StandaloneQuota || !oc.Caps().StandaloneArchive {
		t.Errorf("opencode caps = %+v, want StandaloneQuota=false StandaloneArchive=true", oc.Caps())
	}
	if !agy.Caps().StandaloneQuota || agy.Caps().StandaloneArchive {
		t.Errorf("antigravity caps = %+v, want StandaloneQuota=true StandaloneArchive=false", agy.Caps())
	}

	// OpenCode tool normalization covers WebFetch, WebSearch, and multi-file multiedit.
	if name, _ := NormalizeTool("opencode", "webfetch", json.RawMessage(`{"url":"https://example.com"}`)); name != ToolWebFetch {
		t.Errorf("webfetch -> %q, want %q", name, ToolWebFetch)
	}
	if name, _ := NormalizeTool("opencode", "web_search", json.RawMessage(`{"query":"cats"}`)); name != ToolWebSearch {
		t.Errorf("web_search -> %q, want %q", name, ToolWebSearch)
	}
	name, in := NormalizeTool("opencode", "multiedit", json.RawMessage(`{"edits":[{"filePath":"a.go"},{"filePath":"AGENTS.md"}]}`))
	if name != ToolEdit {
		t.Fatalf("multiedit -> %q, want %q", name, ToolEdit)
	}
	var m map[string]any
	if err := json.Unmarshal(in, &m); err != nil {
		t.Fatal(err)
	}
	fps, _ := m["file_paths"].([]any)
	if len(fps) != 2 || fps[0] != "a.go" || fps[1] != "AGENTS.md" {
		t.Fatalf("multiedit file_paths = %#v, want [a.go AGENTS.md]", fps)
	}

	// Permission cache-miss normalization covers all resources and fails safe on unknown actions.
	pname, pin := NormalizeOpenCodePermission("apply_patch", []string{"src/ok.go", "AGENTS.md"})
	if pname != ToolEdit {
		t.Fatalf("permission apply_patch -> %q, want %q", pname, ToolEdit)
	}
	m = nil
	if err := json.Unmarshal(pin, &m); err != nil {
		t.Fatal(err)
	}
	fps, _ = m["file_paths"].([]any)
	if len(fps) != 2 || fps[0] != "src/ok.go" || fps[1] != "AGENTS.md" {
		t.Fatalf("permission apply_patch file_paths = %#v, want [src/ok.go AGENTS.md]", fps)
	}
	if unk, _ := NormalizeOpenCodePermission("unknown_future_action", []string{"foo"}); unk != "" {
		t.Errorf("unknown action -> %q, want empty (fail safe)", unk)
	}
	if ext, _ := NormalizeOpenCodePermission("external_directory", []string{"/other-repo/file.go"}); ext != "" {
		t.Errorf("cache-miss external_directory -> %q, want empty (fail safe)", ext)
	}
	if !ByName("codex").Caps().PreToolClassifier || !ByName("gemini-cli").Caps().PreToolClassifier {
		t.Errorf("expected codex and gemini-cli PreToolClassifier=true")
	}
	if ByName("claude").Caps().PreToolClassifier || ByName("antigravity").Caps().PreToolClassifier || ByName("opencode").Caps().PreToolClassifier {
		t.Errorf("expected claude, antigravity, and opencode PreToolClassifier=false")
	}

	// Permission decode + encode round-trip on OpenCode adapter.
	ev, err := oc.Decode([]byte(`{"session_id":"ses-1","cwd":"/repo","hook_event_name":"PermissionEvaluate","permission_action":"task","permission_resources":["exfiltrate secrets"],"permission_effect":"ask","from_cache":false}`))
	if err != nil {
		t.Fatal(err)
	}
	if ev.ToolName != ToolAgent || !strings.Contains(string(ev.ToolInput), "exfiltrate secrets") {
		t.Fatalf("decoded permission event = %+v", ev)
	}
	enc := string(oc.Encode(Reply{Event: EventPermission, Decision: "deny", Reason: "bad prompt"}))
	if !strings.Contains(enc, `"decision":"deny"`) || !strings.Contains(enc, `"reason":"bad prompt"`) {
		t.Fatalf("encoded permission deny = %q", enc)
	}

	// 6121.1: Structured edit/patch/write/read_many_files preservation across harnesses.
	_, multiIn := NormalizeTool("opencode", "multiedit", json.RawMessage(`{"edits":[{"filePath":"a.go","oldString":"old","newString":"SECRET"},{"filePath":"b.go","oldString":"del","newString":""}]}`))
	if !strings.Contains(string(multiIn), `"new_string":"SECRET"`) || !strings.Contains(string(multiIn), `"new_string":""`) || !strings.Contains(string(multiIn), `"old_string":"del"`) {
		t.Fatalf("opencode multiedit lost structured edits: %s", multiIn)
	}
	// 6275.2: Multiedit without top-level filePath must NOT synthesize top-level file_path
	// (so downstream classifiers don't assign edit 0's path to a pathless edit 1), while
	// still exposing all paths in file_paths for guard checks.
	_, partialMultiIn := NormalizeTool("opencode", "multiedit", json.RawMessage(`{"edits":[{"filePath":"/repo/ok.go","oldString":"a","newString":"b"},{"oldString":"c","newString":"d"}]}`))
	var partialMap map[string]any
	if err := json.Unmarshal(partialMultiIn, &partialMap); err != nil {
		t.Fatal(err)
	}
	if _, hasTop := partialMap["file_path"]; hasTop {
		t.Fatalf("multiedit without top-level filePath synthesized file_path: %s", partialMultiIn)
	}
	if pfps, _ := partialMap["file_paths"].([]any); len(pfps) != 1 || pfps[0] != "/repo/ok.go" {
		t.Fatalf("multiedit without top-level filePath file_paths = %#v, want [/repo/ok.go]", pfps)
	}
	_, codexPatchIn := NormalizeTool("codex", "shell", json.RawMessage(`{"command":["apply_patch","*** Begin Patch\n*** Update File: safe.go\n@@\n-a\n+SECRET_PAYLOAD\n*** End Patch"]}`))
	if !strings.Contains(string(codexPatchIn), `"edits"`) || !strings.Contains(string(codexPatchIn), `SECRET_PAYLOAD`) {
		t.Fatalf("codex shell apply_patch lost patch diff: %s", codexPatchIn)
	}
	_, gemReadIn := NormalizeTool("gemini-cli", "read_many_files", json.RawMessage(`{"paths":["a.go","secret.key"]}`))
	if !strings.Contains(string(gemReadIn), `"file_path":"a.go"`) || !strings.Contains(string(gemReadIn), `"secret.key"`) {
		t.Fatalf("gemini read_many_files lost file_paths: %s", gemReadIn)
	}
	_, gemEditIn := NormalizeTool("gemini-cli", "replace", json.RawMessage(`{"file_path":"a.go","old_string":"x","new_string":""}`))
	if !strings.Contains(string(gemEditIn), `"old_string":"x"`) || !strings.Contains(string(gemEditIn), `"new_string":""`) {
		t.Fatalf("gemini replace lost old_string/new_string: %s", gemEditIn)
	}
}
