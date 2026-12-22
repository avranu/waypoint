package harness

import (
	"encoding/json"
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
			return "/custom/oc/waypoint.js"
		}
		return ""
	}
	for _, p := range []string{
		"/alt/gemini-home/.gemini/settings.json",
		"/alt/gemini-home/.gemini/hooks/guard.sh",
		"/alt/xdg/opencode/plugins/waypoint.js",
		"/custom/oc/waypoint.js",
		"/repo/.opencode/plugins/waypoint.js",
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
	a := ByName("opencode")
	if a == nil {
		t.Fatal("opencode adapter not registered")
	}

	// Decode + tool normalization across bash/read/write/edit/task/question.
	for _, tc := range []struct {
		rawTool string
		rawArgs string
		want    string
		check   string
	}{
		{"bash", `{"command":"rm -rf /tmp/x"}`, ToolBash, `"command":"rm -rf /tmp/x"`},
		{"read", `{"filePath":"/repo/a.go","offset":10}`, ToolRead, `"file_path":"/repo/a.go"`},
		{"write", `{"filePath":"/repo/b.go","content":"hi"}`, ToolWrite, `"file_path":"/repo/b.go"`},
		{"edit", `{"filePath":"/repo/c.go","oldString":"a","newString":"b"}`, ToolEdit, `"file_path":"/repo/c.go"`},
		{"apply_patch", `{"patchText":"*** Begin Patch\n*** Update File: main.go\n@@\n-a\n+b\n*** End Patch"}`, ToolEdit, `"file_path":"main.go"`},
		{"task", `{"prompt":"check"}`, ToolAgent, `"prompt":"check"`},
		{"question", `{"prompt":"ok?"}`, "AskUserQuestion", `"prompt":"ok?"`},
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
		if ev.ToolName != tc.want || !strings.Contains(string(ev.ToolInput), tc.check) {
			t.Errorf("Decode(%s) = (%q, %s), want (%q, contains %q)", tc.rawTool, ev.ToolName, ev.ToolInput, tc.want, tc.check)
		}
	}

	// Encode replies: PreToolUse deny, UserPromptSubmit StopTurn, PostToolUse context, Stop continue.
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

	// Install, idempotent reinstall, KeepNoPrompts, unmanaged refusal, and uninstall.
	dir := t.TempDir()
	path := filepath.Join(dir, "plugins", "waypoint.js")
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
	body := string(readFile(t, path))
	for _, want := range []string{
		"waypoint-opencode-hooks",
		"export const WaypointHooks",
		"export default {",
		`id: "waypoint"`,
		"setup: async (ctx)",
		`ctx.tool.hook("execute.before"`,
		`ctx.tool.hook("execute.after"`,
		`ctx.session.hook("prompt"`,
		`ctx.shell.hook("create.before"`,
		"ctx.event.subscribe",
		"ctx.session.prompt",
		"OPENCODE_SESSION_ID",
		"no_prompts=true",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("generated waypoint.js missing %q:\n%s", want, body)
		}
	}
	// KeepNoPrompts preserves no_prompts=true on refresh.
	re, err := a.Install(path, InstallOpts{Exe: "/opt/wp", KeepNoPrompts: true})
	if err != nil || re.Changed || !re.Present || !re.NoPrompts {
		t.Fatalf("reinstall = %+v (%v)", re, err)
	}
	// Uninstall removes managed file.
	un, err := a.Install(path, InstallOpts{Uninstall: true})
	if err != nil || !un.Changed {
		t.Fatalf("uninstall = %+v (%v)", un, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("uninstall left file behind")
	}
	// Unmanaged file is never overwritten.
	if err := os.WriteFile(path, []byte("// user custom plugin\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Install(path, InstallOpts{Exe: "/opt/wp"}); err == nil {
		t.Fatalf("expected error refusing to overwrite unmanaged waypoint.js")
	}
}
