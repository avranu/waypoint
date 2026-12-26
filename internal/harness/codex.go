package harness

import (
	"path/filepath"
	"strings"
)

const (
	codexHookSchema = 4
	codexHookMarker = "hook run --harness codex"
)

type codexAdapter struct{}

func (codexAdapter) Name() string          { return "codex" }
func (codexAdapter) Aliases() []string     { return []string{"openai-codex"} }
func (codexAdapter) Label() string         { return "Codex" }
func (codexAdapter) AgentIdentity() string { return "openai/codex" }
func (codexAdapter) SchemaVersion() int    { return codexHookSchema }

func (codexAdapter) Caps() Capabilities {
	return Capabilities{
		Hooks:             true,
		AsyncHooks:        false,
		PreToolContext:    true,
		PostToolContext:   true,
		RequiresHookTrust: true, // Codex requires user approval via /hooks after edits
		SubagentHooks:     true, // Codex installs SubagentStart/SubagentStop
		StopSystemMessage: true,
		PreToolClassifier: true,
	}
}

func (codexAdapter) ConfigPath(home string, getenv func(string) string) string {
	if getenv != nil {
		if p := strings.TrimSpace(getenv("WP_CODEX_HOOKS")); p != "" {
			return p
		}
		if d := strings.TrimSpace(getenv("CODEX_HOME")); d != "" {
			return filepath.Join(d, "hooks.json")
		}
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".codex", "hooks.json")
}

func (codexAdapter) Installed(home string, getenv func(string) string, lookPath func(string) (string, error)) bool {
	if getenv != nil {
		if strings.TrimSpace(getenv("WP_CODEX_HOOKS")) != "" ||
			strings.TrimSpace(getenv("CODEX_SANDBOX")) != "" ||
			strings.TrimSpace(getenv("CODEX_SANDBOX_NETWORK_DISABLED")) != "" ||
			strings.TrimSpace(getenv("CODEX_THREAD_ID")) != "" {
			return true
		}
		if d := strings.TrimSpace(getenv("CODEX_HOME")); d != "" && dirExists(d) {
			return true
		}
	}
	if lookPath != nil {
		if _, err := lookPath("codex"); err == nil {
			return true
		}
	}
	return home != "" && dirExists(filepath.Join(home, ".codex"))
}

func (codexAdapter) Decode(raw []byte) (Event, error) {
	ev, err := (claudeAdapter{}).Decode(raw)
	if err != nil {
		return Event{}, err
	}
	ev.Harness = "codex"
	if sid := strings.TrimSpace(ev.SessionID); sid != "" {
		ev.SessionID = SanitizeSessionID(sid)
	}
	if ev.ToolName != "" {
		ev.RawToolName = ev.ToolName
		ev.RawToolInput = ev.ToolInput
		ev.ToolName, ev.ToolInput = NormalizeTool("codex", ev.ToolName, ev.ToolInput)
	}
	return ev, nil
}

func (codexAdapter) Encode(r Reply) []byte {
	// Codex's stdout JSON contract mirrors Claude Code's (hookSpecificOutput,
	// permissionDecision, decision:"block" on Stop, continue:false on prompt).
	// Return {} on an empty Stop so Codex always sees valid JSON on exit 0.
	out := (claudeAdapter{}).Encode(r)
	if len(out) == 0 && r.Event == EventStop {
		return []byte("{}\n")
	}
	return out
}

// codexHookSpecs: PreToolUse and PostToolUse omit matcher so every tool
// (including MCP tools, AskUserQuestion, subagent spawns, and future tools)
// reaches read-only enforcement, guard checks, burn metering, and pause/wait hooks.
var codexHookSpecs = []hookEntrySpec{
	{event: "SessionStart", kind: KindEvent, timeoutMS: 10},
	{event: "UserPromptSubmit", kind: KindEvent, timeoutMS: 300, prompts: true},
	{event: "PreToolUse", kind: KindPreTool, timeoutMS: 300},
	{event: "PostToolUse", kind: KindPostTool, timeoutMS: 25},
	{event: "SubagentStart", kind: KindEvent, timeoutMS: 5},
	{event: "SubagentStop", kind: KindEvent, timeoutMS: 5},
	{event: "Stop", kind: KindStop, timeoutMS: 20},
	{event: "SessionEnd", kind: KindSessionEnd, timeoutMS: 2},
}

func (codexAdapter) Install(path string, opts InstallOpts) (InstallResult, error) {
	return installGroupedJSONHooks(path, opts, groupedInstallSpec{
		harnessName: "codex",
		marker:      codexHookMarker,
		wrapHooks:   true,
		entries:     codexHookSpecs,
	})
}
