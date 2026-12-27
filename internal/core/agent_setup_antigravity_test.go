package core

import (
	"strings"
	"testing"
)

func TestAgentSetupAntigravityFiles(t *testing.T) {
	cases := map[string]string{
		"GEMINI.md":                                  fileInstructions,
		".agents/hooks.json":                         fileSettings,
		".agents/rules/style.md":                     fileInstructions,
		".agents/skills/review/SKILL.md":             fileSkill,
		".agents/agents/helper.md":                   fileAgent,
		".gemini/GEMINI.md":                          fileInstructions,
		".gemini/config/hooks.json":                  fileSettings,
		".gemini/config/mcp_config.json":             fileMCP,
		".gemini/config/rules/global.md":             fileInstructions,
		".gemini/config/skills/tidy/SKILL.md":        fileSkill,
		".gemini/config/agents/reviewer.md":          fileAgent,
		".config/opencode/plugins/waypoint/index.js": fileHookScript,
	}
	for p, want := range cases {
		if got := machineFileKind(p); got != want {
			t.Errorf("machineFileKind(%q) = %q, want %q", p, got, want)
		}
	}
	hooksJSON := `{
		"waypoint": {
			"SessionStart": [{"type": "command", "command": "API_TOKEN=secret123 /usr/local/bin/wp hook antigravity-event"}],
			"PreToolUse": [{"matcher": "run_command", "hooks": [{"type": "command", "command": "/usr/local/bin/wp hook antigravity-guard"}]}]
		},
		"auth-gate": {
			"PreToolUse": [{"type": "command", "command": "/usr/local/bin/check-auth", "headers": {"Authorization": "Bearer secret-tok"}}]
		},
		"disabled-group": {
			"enabled": false,
			"Stop": [{"type": "command", "command": "/usr/local/bin/should-not-appear"}]
		}
	}`
	red, ok := redactAntigravityHooks(hooksJSON)
	if !ok {
		t.Fatal("redactAntigravityHooks failed")
	}
	for _, secret := range []string{"secret123", "secret-tok"} {
		if strings.Contains(red, secret) {
			t.Errorf("redactAntigravityHooks leaked %q:\n%s", secret, red)
		}
	}
	if !strings.Contains(red, "wp hook antigravity-event") || !strings.Contains(red, "check-auth") {
		t.Errorf("redactAntigravityHooks wiped SessionStart or auth-gate:\n%s", red)
	}
	beside, ok := redactAntigravityHooks(`{"env":{"API_KEY":"sk-env"},"headers":{"X-Token":"sk-head"},"credentials":{"API_KEY":"sk-cred"},"session-tracker":{"api_key":"sk-grp","SessionStart":[{"type":"command","command":"./track"}]}}`)
	for _, leak := range []string{"sk-env", "sk-head", "sk-cred", "sk-grp"} {
		if !ok || strings.Contains(beside, leak) {
			t.Errorf("redactAntigravityHooks leaked %s:\n%s", leak, beside)
		}
	}
	if !strings.Contains(beside, "./track") {
		t.Errorf("a group named like a secret lost its hooks:\n%s", beside)
	}
	comps := settingsHooks(".agents/hooks.json", red)
	if len(comps) != 3 {
		t.Fatalf("settingsHooks(antigravity) = %+v", comps)
	}
	seen := map[string]bool{}
	for _, c := range comps {
		seen[c.Name] = true
	}
	for _, want := range []string{
		"SessionStart · wp hook antigravity-event",
		"PreToolUse run_command · wp hook antigravity-guard",
		"PreToolUse · check-auth",
	} {
		if !seen[want] {
			t.Errorf("missing component %q in %+v", want, comps)
		}
	}
	if seen["Stop · should-not-appear"] {
		t.Errorf("disabled hook group should be skipped: %+v", comps)
	}
}

func TestAntigravityHookGroupNamedHooks(t *testing.T) {
	raw := `{"hooks":{"enabled":true,"SessionStart":[{"type":"command","command":"wp hook antigravity-event"}]}}`
	if got := settingsHooks(".gemini/config/hooks.json", raw); len(got) != 1 || got[0].Name != "SessionStart · wp hook antigravity-event" {
		t.Fatalf("settingsHooks = %+v", got)
	}
}

func TestAntigravityPromptHooksListed(t *testing.T) {
	raw := `{"g":{"SessionStart":[{"type":"prompt","prompt":"Check the work"}],"Stop":[{"matcher":"*","hooks":[{"type":"prompt","prompt":"Sum up"}]}]}}`
	got := map[string]string{}
	for _, c := range settingsHooks(".gemini/config/hooks.json", raw) {
		got[c.Name] = c.Detail
	}
	if got["SessionStart · prompt"] != "Check the work" || got["Stop · prompt"] != "Sum up" || len(got) != 2 {
		t.Errorf("hooks = %v", got)
	}
}

// c12220: ReportMachine must store and serve the reported OpenCode plugin file
// (.config/opencode/plugins/waypoint/index.js) instead of silently dropping it.
func TestReportMachineStoresOpenCodePlugin(t *testing.T) {
	e := newEnv(t)
	sam := e.user("sam", false)
	const pluginPath = ".config/opencode/plugins/waypoint/index.js"
	const pluginBody = "// waypoint-opencode-hooks schema=5\nexport default { id: \"waypoint\" };\n"
	if err := e.s.ReportMachine(e.ctx, sam, MachineReport{
		Machine: "oc-box",
		Files:   []MachineFile{{Path: pluginPath, Content: pluginBody}},
	}); err != nil {
		t.Fatalf("ReportMachine: %v", err)
	}
	fc, err := e.s.GetMachineFile(e.ctx, sam, sam.ID(), "oc-box", pluginPath)
	if err != nil {
		t.Fatalf("GetMachineFile(%q): %v", pluginPath, err)
	}
	if fc.Kind != fileHookScript || !strings.Contains(fc.Content, "waypoint-opencode-hooks") {
		t.Errorf("stored OpenCode plugin = %+v, want kind=%q with plugin content", fc, fileHookScript)
	}
}

func TestAntigravityHooksBesideAScalar(t *testing.T) {
	raw := `{"version":1,"hooks":{"SessionStart":[{"type":"command","command":"wp hook antigravity-event"}]}}`
	if got := settingsHooks(".gemini/config/hooks.json", raw); len(got) != 1 || got[0].Name != "SessionStart · wp hook antigravity-event" {
		t.Fatalf("settingsHooks = %+v", got)
	}
}
