package harness

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	opencodeHookSchema = 1
	// opencodeHookMarker is in the plugin's first line: a file without it isn't wp's.
	opencodeHookMarker = "hook run --harness opencode"
	opencodeExeSlot    = `"@WP_EXE@"`
)

// opencodePlugin is the plugin Install writes. OpenCode has no command hooks,
// so a plugin runs `wp hook run` before each tool call (WP-2808).
//
//go:embed opencode_plugin.js
var opencodePlugin string

type opencodeAdapter struct{}

func (opencodeAdapter) Name() string          { return "opencode" }
func (opencodeAdapter) Aliases() []string     { return nil }
func (opencodeAdapter) Label() string         { return "OpenCode" }
func (opencodeAdapter) AgentIdentity() string { return "opencode" }
func (opencodeAdapter) SchemaVersion() int    { return opencodeHookSchema }

func (opencodeAdapter) Caps() Capabilities {
	return Capabilities{Hooks: true, ToolAccessOnly: true}
}

func (opencodeAdapter) ConfigPath(home string, getenv func(string) string) string {
	d := opencodeConfigDir(home, getenv)
	if d == "" {
		return ""
	}
	return filepath.Join(d, "plugins", "waypoint.js")
}

func opencodeConfigDir(home string, getenv func(string) string) string {
	if getenv != nil {
		if d := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); d != "" {
			return filepath.Join(d, "opencode")
		}
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "opencode")
}

func (opencodeAdapter) Installed(home string, getenv func(string) string, lookPath func(string) (string, error)) bool {
	if lookPath != nil {
		if _, err := lookPath("opencode"); err == nil {
			return true
		}
	}
	d := opencodeConfigDir(home, getenv)
	return d != "" && dirExists(d)
}

// Decode reads what opencode_plugin.js sends.
func (opencodeAdapter) Decode(raw []byte) (Event, error) {
	var in struct {
		SessionID string          `json:"session_id"`
		Model     string          `json:"model"`
		Effort    string          `json:"effort"`
		Cwd       string          `json:"cwd"`
		Tool      string          `json:"tool"`
		MCPServer string          `json:"mcp_server"`
		CallID    string          `json:"call_id"`
		Input     json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return Event{}, err
	}
	ev := Event{
		Harness: "opencode", Event: EventPreToolUse, RawEvent: "tool.execute.before",
		SessionID: in.SessionID, Model: in.Model, EffortRaw: effortLevelJSON(in.Effort), Cwd: in.Cwd,
		RawToolName: in.Tool, RawToolInput: in.Input, ToolUseID: in.CallID,
	}
	if in.MCPServer != "" {
		ev.ToolName, ev.ToolInput = mcpToolName(in.MCPServer, in.Tool), in.Input
	} else {
		ev.ToolName, ev.ToolInput = NormalizeTool("opencode", in.Tool, in.Input)
	}
	return ev, nil
}

// effortLevelJSON is a reasoning effort as Event.EffortRaw holds it.
func effortLevelJSON(level string) json.RawMessage {
	if level == "" {
		return nil
	}
	b, _ := json.Marshal(map[string]string{"level": level})
	return b
}

// mcpToolName is a server's tool as Claude Code names it: mcp__server__tool.
// OpenCode puts the server's name before the tool's, which isn't repeated.
func mcpToolName(server, tool string) string {
	return "mcp__" + server + "__" + strings.TrimPrefix(tool, server+"_")
}

// Encode always answers: the plugin takes silence as a failed check.
func (opencodeAdapter) Encode(r Reply) []byte {
	out := map[string]string{"decision": "allow"}
	if r.Decision == "deny" {
		out["decision"], out["reason"] = "deny", r.Reason
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil
	}
	return append(b, '\n')
}

func (opencodeAdapter) Install(path string, opts InstallOpts) (InstallResult, error) {
	path = configTarget(path)
	res := InstallResult{Path: path}
	raw, err := os.ReadFile(path) // #nosec G304 -- wp's plugin in the user's OpenCode config
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return res, err
	}
	first, _, _ := strings.Cut(string(raw), "\n")
	res.Present = strings.Contains(first, opencodeHookMarker)
	if raw != nil && !res.Present {
		if opts.Uninstall || opts.OnlyIfInstalled {
			return res, nil
		}
		return res, fmt.Errorf("%s isn't wp's plugin, so it was left alone", path)
	}
	if opts.OnlyIfInstalled && !res.Present {
		return res, nil
	}
	if opts.Uninstall {
		res.Changed = res.Present
		if !res.Changed || opts.DryRun {
			return res, nil
		}
		return res, os.Remove(path)
	}
	exe, err := json.Marshal(opts.Exe)
	if err != nil {
		return res, err
	}
	want := strings.Replace(opencodePlugin, opencodeExeSlot, string(exe), 1)
	res.Changed = want != string(raw)
	if !res.Changed || opts.DryRun {
		return res, nil
	}
	res.Notes = append(res.Notes, "OpenCode loads it when it starts, so restart any session or `opencode serve` that is running")
	return res, writeConfigFile(path, []byte(want), raw)
}

func normalizeOpencodeTool(rawTool string, rawArgs json.RawMessage) (string, json.RawMessage) {
	// OpenCode mends an input sent as a string of JSON, perhaps after the hook.
	var text string
	if json.Unmarshal(rawArgs, &text) == nil && text != "" {
		if decodeMap(json.RawMessage(text)) != nil {
			rawArgs = json.RawMessage(text)
		}
	}
	args := decodeMap(rawArgs)
	switch strings.ToLower(strings.TrimSpace(rawTool)) {
	case "shell", "bash":
		return ToolBash, shellInput(args, rawArgs, "command", "workdir", "cwd")
	case "read":
		return ToolRead, fileInput(args, rawArgs)
	case "write":
		return ToolWrite, fileInput(args, rawArgs)
	case "edit", "multiedit":
		return ToolEdit, fileInput(args, rawArgs)
	case "patch", "apply_patch":
		return codexPatchEdit(firstString(args, "patchText", "patch"), nil, "", rawArgs)
	case "grep":
		return ToolGrep, rawArgs
	case "glob", "list":
		return ToolGlob, rawArgs
	case "webfetch":
		return "WebFetch", rawArgs
	case "websearch":
		return "WebSearch", rawArgs
	case "question":
		return ToolAskUserQuestion, rawArgs
	case "skill":
		return "Skill", rawArgs
	case "subagent", "task":
		out := map[string]any{}
		if t := firstString(args, "agent", "subagent_type"); t != "" {
			out["subagent_type"] = t
		}
		for _, k := range []string{"model", "description", "prompt"} {
			if v := firstString(args, k); v != "" {
				out[k] = v
			}
		}
		return ToolAgent, marshalCanonical(out, rawArgs)
	}
	return rawTool, rawArgs
}

// shellInput is a shell call's canonical input. When its command isn't where it
// should be, the whole input stands in for it, so that it is still judged.
func shellInput(args map[string]any, rawArgs json.RawMessage, command string, cwd ...string) json.RawMessage {
	cmd := firstString(args, command)
	if cmd == "" {
		cmd = string(rawArgs)
	}
	out := map[string]any{"command": cmd}
	if d := firstString(args, cwd...); d != "" {
		out["cwd"] = d
	}
	return marshalCanonical(out, rawArgs)
}

// fileInput is a file tool's canonical input.
func fileInput(args map[string]any, rawArgs json.RawMessage) json.RawMessage {
	out := map[string]any{}
	if p := firstString(args, "file_path", "filePath", "path"); p != "" {
		out["file_path"] = p
	}
	return marshalCanonical(out, rawArgs)
}
