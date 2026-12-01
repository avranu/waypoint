package harness

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
)

type claudeAdapter struct{}

func (claudeAdapter) Name() string          { return "claude" }
func (claudeAdapter) Aliases() []string     { return []string{"claude-code"} }
func (claudeAdapter) Label() string         { return "Claude Code" }
func (claudeAdapter) AgentIdentity() string { return "anthropic/claude-code" }
func (claudeAdapter) SchemaVersion() int    { return 20 }

func (claudeAdapter) Caps() Capabilities {
	return Capabilities{
		Hooks:             true,
		AsyncHooks:        true,
		PreToolContext:    true,
		PostToolContext:   true,
		StopMessage:       true,
		StatusLine:        true,
		SlashCommandFiles: true,
	}
}

func (claudeAdapter) ConfigPath(home string, getenv func(string) string) string {
	if getenv != nil {
		if p := strings.TrimSpace(getenv("WP_CLAUDE_SETTINGS")); p != "" {
			return p
		}
		if d := strings.TrimSpace(getenv("CLAUDE_CONFIG_DIR")); d != "" {
			return filepath.Join(d, "settings.json")
		}
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".claude", "settings.json")
}

func (claudeAdapter) Installed(home string, getenv func(string) string, lookPath func(string) (string, error)) bool {
	if lookPath != nil {
		if _, err := lookPath("claude"); err == nil {
			return true
		}
	}
	if getenv != nil {
		if d := strings.TrimSpace(getenv("CLAUDE_CONFIG_DIR")); d != "" && dirExists(d) {
			return true
		}
	}
	return home != "" && dirExists(filepath.Join(home, ".claude"))
}

// claudeHookWire is Claude Code's stdin JSON schema.
type claudeHookWire struct {
	SessionID       string          `json:"session_id"`
	TranscriptPath  string          `json:"transcript_path"`
	Cwd             string          `json:"cwd"`
	HookEventName   string          `json:"hook_event_name"`
	Source          string          `json:"source"`
	Model           string          `json:"model"`
	Prompt          string          `json:"prompt"`
	SessionTitle    string          `json:"session_title"`
	NotifType       string          `json:"notification_type"`
	Message         string          `json:"message"`
	StopHookActive  bool            `json:"stop_hook_active"`
	LastMessage     string          `json:"last_assistant_message"`
	ToolName        string          `json:"tool_name"`
	ToolInput       json.RawMessage `json:"tool_input"`
	ToolUseID       string          `json:"tool_use_id"`
	ToolResponse    json.RawMessage `json:"tool_response"`
	Reason          string          `json:"reason"`
	AgentID         string          `json:"agent_id"`
	AgentType       string          `json:"agent_type"`
	AgentTranscript string          `json:"agent_transcript_path"`
	PermissionMode  string          `json:"permission_mode"`
	EffortRaw       json.RawMessage `json:"effort"`
	Trigger         string          `json:"trigger"`
	FilePath        string          `json:"file_path"`
	MemoryType      string          `json:"memory_type"`
	LoadReason      string          `json:"load_reason"`
	FromModel       string          `json:"from_model"`
	ToModel         string          `json:"to_model"`
	RequestedModel  string          `json:"requested_model"`
	BackgroundTasks json.RawMessage `json:"background_tasks"`
	SessionCrons    json.RawMessage `json:"session_crons"`
}

func (claudeAdapter) Decode(raw []byte) (Event, error) {
	var w claudeHookWire
	if err := json.Unmarshal(raw, &w); err != nil {
		return Event{}, err
	}
	return Event{
		Harness:         "claude",
		Event:           w.HookEventName,
		RawEvent:        w.HookEventName,
		SessionID:       w.SessionID,
		TranscriptPath:  w.TranscriptPath,
		Cwd:             w.Cwd,
		Source:          w.Source,
		Model:           w.Model,
		Prompt:          w.Prompt,
		SessionTitle:    w.SessionTitle,
		NotifType:       w.NotifType,
		Message:         w.Message,
		StopHookActive:  w.StopHookActive,
		LastMessage:     w.LastMessage,
		ToolName:        w.ToolName,
		RawToolName:     w.ToolName,
		ToolInput:       w.ToolInput,
		ToolUseID:       w.ToolUseID,
		ToolResponse:    w.ToolResponse,
		Reason:          w.Reason,
		AgentID:         w.AgentID,
		AgentType:       w.AgentType,
		AgentTranscript: w.AgentTranscript,
		PermissionMode:  w.PermissionMode,
		EffortRaw:       w.EffortRaw,
		Trigger:         w.Trigger,
		FilePath:        w.FilePath,
		MemoryType:      w.MemoryType,
		LoadReason:      w.LoadReason,
		FromModel:       w.FromModel,
		ToModel:         w.ToModel,
		RequestedModel:  w.RequestedModel,
		BackgroundTasks: w.BackgroundTasks,
		SessionCrons:    w.SessionCrons,
	}, nil
}

func (claudeAdapter) Encode(r Reply) []byte {
	if r.Empty() {
		return nil
	}
	if r.StopTurn {
		b, _ := json.Marshal(map[string]any{"continue": false, "stopReason": r.StopReason})
		return append(b, '\n')
	}
	switch r.Event {
	case EventStop:
		out := map[string]string{}
		if r.Decision == "continue" && r.Reason != "" {
			out["decision"], out["reason"] = "block", r.Reason
		}
		if r.SystemMessage != "" {
			out["systemMessage"] = r.SystemMessage
		}
		if len(out) == 0 {
			return nil
		}
		b, _ := json.Marshal(out)
		return append(b, '\n')
	case EventPreToolUse:
		o := map[string]string{"hookEventName": EventPreToolUse}
		if r.Decision != "" {
			o["permissionDecision"] = r.Decision
			o["permissionDecisionReason"] = r.Reason
		}
		if r.Context != "" {
			o["additionalContext"] = r.Context
		}
		out := map[string]any{"hookSpecificOutput": o}
		if r.SystemMessage != "" {
			out["systemMessage"] = r.SystemMessage
		}
		b, _ := json.Marshal(out)
		return append(b, '\n')
	default:
		ev := r.Event
		if ev == "" {
			ev = EventSessionStart
		}
		out := map[string]any{}
		if r.Context != "" {
			out["hookSpecificOutput"] = map[string]string{
				"hookEventName":     ev,
				"additionalContext": r.Context,
			}
		}
		// Every event's output may carry a message for the person.
		if r.SystemMessage != "" {
			out["systemMessage"] = r.SystemMessage
		}
		if len(out) == 0 {
			return nil
		}
		b, _ := json.Marshal(out)
		return append(b, '\n')
	}
}

// Install is handled by cmd/wp's installClaudeHooks (which also manages
// statusLine and slash commands). This stub satisfies Adapter.
func (claudeAdapter) Install(string, InstallOpts) (InstallResult, error) {
	return InstallResult{}, errors.New("claude hook install is handled by cmd/wp")
}
