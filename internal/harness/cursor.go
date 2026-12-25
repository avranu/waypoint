package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	cursorHookSchema = 1
	cursorHookMarker = "hook run --harness cursor"
	cursorPreTool    = "preToolUse"
	cursorTimeoutSec = 20
)

// cursorAdapter covers the Cursor CLI and editor, which read the same hooks.json.
type cursorAdapter struct{}

func (cursorAdapter) Name() string          { return "cursor" }
func (cursorAdapter) Aliases() []string     { return []string{"cursor-agent"} }
func (cursorAdapter) Label() string         { return "Cursor" }
func (cursorAdapter) AgentIdentity() string { return "cursor" }
func (cursorAdapter) SchemaVersion() int    { return cursorHookSchema }

func (cursorAdapter) Caps() Capabilities {
	return Capabilities{Hooks: true, ToolAccessOnly: true}
}

// ConfigPath: Cursor reads its user hooks from the home directory only, though
// CURSOR_CONFIG_DIR and XDG_CONFIG_HOME move its other files (CursorConfigDir).
func (cursorAdapter) ConfigPath(home string, _ func(string) string) string {
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".cursor", "hooks.json")
}

// CursorConfigDir is where Cursor's CLI keeps its settings and chats.
func CursorConfigDir(home string, getenv func(string) string) string {
	if getenv != nil {
		if d := strings.TrimSpace(getenv("CURSOR_CONFIG_DIR")); d != "" {
			return d
		}
		if d := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); d != "" {
			return filepath.Join(d, "cursor")
		}
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".cursor")
}

func (cursorAdapter) Installed(home string, _ func(string) string, lookPath func(string) (string, error)) bool {
	if lookPath != nil {
		if _, err := lookPath("cursor-agent"); err == nil {
			return true
		}
	}
	return home != "" && dirExists(filepath.Join(home, ".cursor"))
}

// Decode leaves out the user_email Cursor sends. A sub-agent's call comes with
// a session ID of its own, so it needs no AgentID.
func (cursorAdapter) Decode(raw []byte) (Event, error) {
	var in struct {
		Event       string   `json:"hook_event_name"`
		SessionID   string   `json:"session_id"`
		Transcript  string   `json:"transcript_path"`
		Cwd         string   `json:"cwd"`
		Roots       []string `json:"workspace_roots"`
		Model       string   `json:"model"`
		ModelID     string   `json:"model_id"`
		ModelParams []struct {
			ID    string `json:"id"`
			Value any    `json:"value"`
		} `json:"model_params"`
		Tool      string          `json:"tool_name"`
		Input     json.RawMessage `json:"tool_input"`
		ToolUseID string          `json:"tool_use_id"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return Event{}, err
	}
	ev := Event{
		Harness: "cursor", Event: EventPreToolUse, RawEvent: cursorPreTool,
		SessionID: in.SessionID, TranscriptPath: in.Transcript, Cwd: in.Cwd, Model: in.Model,
		RawToolName: in.Tool, RawToolInput: in.Input, ToolUseID: in.ToolUseID,
	}
	if in.Event != "" {
		ev.RawEvent = in.Event
	}
	if ev.Model == "" {
		ev.Model = in.ModelID
	}
	if ev.Cwd == "" && len(in.Roots) > 0 {
		ev.Cwd = in.Roots[0]
	}
	for _, p := range in.ModelParams {
		if v, ok := p.Value.(string); ok && (p.ID == "reasoning_effort" || p.ID == "effort") {
			ev.EffortRaw = effortLevelJSON(v)
		}
	}
	ev.ToolName, ev.ToolInput = NormalizeTool("cursor", in.Tool, in.Input)
	return ev, nil
}

// Encode says nothing about a call that may go on, so Cursor's own approval
// prompts still apply.
func (cursorAdapter) Encode(r Reply) []byte {
	out := map[string]string{}
	if r.Decision == "deny" {
		out = map[string]string{"permission": "deny", "user_message": r.Reason, "agent_message": r.Reason}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil
	}
	return append(b, '\n')
}

// Install adds one entry to hooks.preToolUse. It is failClosed: Cursor refuses
// the call when the hook can't run.
func (cursorAdapter) Install(path string, opts InstallOpts) (InstallResult, error) {
	path = configTarget(path)
	res := InstallResult{Path: path}
	raw, err := os.ReadFile(path) // #nosec G304 -- the user's own Cursor hooks
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return res, err
	}
	doc := map[string]any{}
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &doc); err != nil {
			return res, fmt.Errorf("%s isn't valid JSON, so it was left alone: %w", path, err)
		}
	}
	if doc == nil { // the file holds a bare null
		doc = map[string]any{}
	}
	hooks, ok := doc["hooks"].(map[string]any)
	if !ok && doc["hooks"] != nil {
		return res, fmt.Errorf("%s: \"hooks\" isn't an object, so it was left alone", path)
	}
	list, ok := hooks[cursorPreTool].([]any)
	if !ok && hooks[cursorPreTool] != nil {
		return res, fmt.Errorf("%s: %q isn't a list, so it was left alone", path, cursorPreTool)
	}

	want := map[string]any{
		"command":    QuoteArg(opts.Exe) + " " + cursorHookMarker + " --kind " + KindPreTool,
		"failClosed": true,
		"timeout":    float64(cursorTimeoutSec),
	}
	kept := make([]any, 0, len(list)+1)
	upToDate := false
	for _, h := range list {
		m, _ := h.(map[string]any)
		if cmd, _ := m["command"].(string); !strings.Contains(cmd, cursorHookMarker) {
			kept = append(kept, h)
			continue
		}
		if !res.Present { // where the first stood
			res.Present = true
			upToDate = len(m) == len(want) && m["command"] == want["command"] && m["failClosed"] == true && m["timeout"] == want["timeout"]
			if !opts.Uninstall {
				kept = append(kept, want)
			}
		}
	}
	if opts.OnlyIfInstalled && !res.Present {
		return res, nil
	}
	if opts.Uninstall {
		res.Changed = res.Present
	} else {
		if !res.Present {
			kept = append(kept, want)
		}
		_, versioned := doc["version"]
		res.Changed = !upToDate || len(kept) != len(list) || !versioned
	}
	if !res.Changed || opts.DryRun {
		return res, nil
	}
	if hooks == nil {
		hooks = map[string]any{}
	}
	if hooks[cursorPreTool] = kept; len(kept) == 0 {
		delete(hooks, cursorPreTool)
	}
	doc["hooks"] = hooks
	if _, ok := doc["version"]; !ok { // Cursor ignores a file without one
		doc["version"] = 1
	}
	if raw != nil {
		if res.Backup, err = writeBackupFile(path, raw); err != nil {
			return res, err
		}
	}
	return res, writeJSONFile(path, doc, raw)
}

func normalizeCursorTool(rawTool string, rawArgs json.RawMessage) (string, json.RawMessage) {
	args := decodeMap(rawArgs)
	name := strings.TrimSpace(rawTool)
	if tool, ok := strings.CutPrefix(name, "MCP:"); ok {
		return "mcp__cursor__" + tool, rawArgs // Cursor doesn't say which server's
	}
	switch name {
	case "Shell":
		return ToolBash, shellInput(args, rawArgs, "command", "cwd", "working_directory")
	case "WriteShellStdin": // types into a shell that is running
		return ToolBash, shellInput(args, rawArgs, "data")
	case "Read":
		return ToolRead, fileInput(args, rawArgs)
	case "Write":
		return ToolWrite, fileInput(args, rawArgs)
	case "Edit", "StrReplace", "Delete":
		return ToolEdit, fileInput(args, rawArgs)
	case "List", "LS", "Glob":
		return ToolGlob, rawArgs
	case "Task":
		return ToolAgent, rawArgs
	case "Fetch":
		return "WebFetch", rawArgs
	case "ListMcpResources", "FetchMcpResource":
		return "mcp__cursor__" + name, rawArgs
	}
	return rawTool, rawArgs
}
