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
	geminiHookSchema = 4
	geminiHookMarker = "hook run --harness gemini-cli"
)

type geminiAdapter struct{}

func (geminiAdapter) Name() string          { return "gemini-cli" }
func (geminiAdapter) Aliases() []string     { return []string{"gemini"} }
func (geminiAdapter) Label() string         { return "Gemini CLI" }
func (geminiAdapter) AgentIdentity() string { return "google/gemini-cli" }
func (geminiAdapter) SchemaVersion() int    { return geminiHookSchema }

func (geminiAdapter) Caps() Capabilities {
	return Capabilities{
		Hooks:               true,
		AsyncHooks:          false,
		PreToolContext:      false, // Gemini CLI BeforeTool does not accept additionalContext
		PostToolContext:     true,  // AfterTool accepts hookSpecificOutput.additionalContext
		DeferredContextHook: false, // BeforeTool notes defer to AfterTool/BeforeAgent via PostToolContext
		SlashCommandFiles:   true,  // Gemini CLI requires ~/.gemini/commands/*.toml for custom /commands
		StopSystemMessage:   true,
		PreToolClassifier:   true,
	}
}

func geminiHomeDir(home string, getenv func(string) string) string {
	if getenv != nil {
		if d := strings.TrimSpace(getenv("GEMINI_CLI_HOME")); d != "" {
			return filepath.Join(d, ".gemini")
		}
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".gemini")
}

func (geminiAdapter) ConfigPath(home string, getenv func(string) string) string {
	if getenv != nil {
		if p := strings.TrimSpace(getenv("WP_GEMINI_SETTINGS")); p != "" {
			return p
		}
	}
	dir := geminiHomeDir(home, getenv)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "settings.json")
}

func (geminiAdapter) Installed(home string, getenv func(string) string, lookPath func(string) (string, error)) bool {
	if getenv != nil {
		if strings.TrimSpace(getenv("WP_GEMINI_SETTINGS")) != "" || strings.TrimSpace(getenv("GEMINI_CLI")) != "" {
			return true
		}
	}
	if lookPath != nil {
		if _, err := lookPath("gemini"); err == nil {
			return true
		}
	}
	dir := geminiHomeDir(home, getenv)
	return dir != "" && fileExists(filepath.Join(dir, "settings.json"))
}

func fileExists(p string) bool {
	if p == "" {
		return false
	}
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

// geminiWire matches Gemini CLI's stdin hook JSON contract.
type geminiWire struct {
	SessionID      string          `json:"session_id"`
	TranscriptPath string          `json:"transcript_path"`
	Cwd            string          `json:"cwd"`
	HookEventName  string          `json:"hook_event_name"`
	Source         string          `json:"source"`
	Model          string          `json:"model"`
	Prompt         string          `json:"prompt"`
	ToolName       string          `json:"tool_name"`
	ToolInput      json.RawMessage `json:"tool_input"`
	ToolUseID      string          `json:"tool_use_id"`
	ToolResponse   json.RawMessage `json:"tool_response"`
	Reason         string          `json:"reason"`
	StopHookActive bool            `json:"stop_hook_active"`
	PromptResponse string          `json:"prompt_response"`
}

func geminiCanonicalEvent(raw string) string {
	switch raw {
	case "BeforeAgent":
		return EventUserPromptSubmit
	case "AfterAgent":
		return EventStop
	case "BeforeTool":
		return EventPreToolUse
	case "AfterTool":
		return EventPostToolUse
	default:
		return raw
	}
}

func geminiRawEvent(canonical string) string {
	switch canonical {
	case EventUserPromptSubmit:
		return "BeforeAgent"
	case EventStop:
		return "AfterAgent"
	case EventPreToolUse:
		return "BeforeTool"
	case EventPostToolUse:
		return "AfterTool"
	default:
		return canonical
	}
}

func (geminiAdapter) Decode(raw []byte) (Event, error) {
	var w geminiWire
	if err := json.Unmarshal(raw, &w); err != nil {
		return Event{}, err
	}
	canon := geminiCanonicalEvent(w.HookEventName)
	sid := strings.TrimSpace(w.SessionID)
	if sid != "" {
		sid = SanitizeSessionID(sid)
	}
	ev := Event{
		Harness:        "gemini-cli",
		Event:          canon,
		RawEvent:       w.HookEventName,
		SessionID:      sid,
		TranscriptPath: w.TranscriptPath,
		Cwd:            w.Cwd,
		Source:         w.Source,
		Model:          w.Model,
		Prompt:         w.Prompt,
		LastMessage:    w.PromptResponse,
		StopHookActive: w.StopHookActive,
		Reason:         w.Reason,
		ToolUseID:      w.ToolUseID,
		ToolResponse:   w.ToolResponse,
	}
	if w.ToolName != "" {
		ev.RawToolName = w.ToolName
		ev.RawToolInput = w.ToolInput
		ev.ToolName, ev.ToolInput = NormalizeTool("gemini-cli", w.ToolName, w.ToolInput)
	}
	return ev, nil
}

func (geminiAdapter) Encode(r Reply) []byte {
	if r.Empty() {
		return []byte("{}\n")
	}
	if r.StopTurn {
		// On BeforeAgent (UserPromptSubmit), decision:"deny" prevents Gemini CLI
		// from adding the handled /wp command or refused prompt to model history.
		if r.Event == EventUserPromptSubmit {
			b, _ := json.Marshal(map[string]any{
				"decision": "deny",
				"reason":   r.StopReason,
			})
			return append(b, '\n')
		}
		b, _ := json.Marshal(map[string]any{
			"continue":   false,
			"stopReason": r.StopReason,
		})
		return append(b, '\n')
	}
	rawEv := r.RawEvent
	if rawEv == "" {
		rawEv = geminiRawEvent(r.Event)
	}
	out := map[string]any{}
	switch r.Event {
	case EventPreToolUse:
		switch r.Decision {
		case "deny", "allow":
			out["decision"] = r.Decision
			if r.Reason != "" {
				out["reason"] = r.Reason
			}
		}
	case EventStop:
		if r.Decision == "continue" && r.Reason != "" {
			out["decision"] = "deny"
			out["reason"] = r.Reason
		}
		if r.SystemMessage != "" {
			out["systemMessage"] = r.SystemMessage
		}
	default:
		if r.Context != "" {
			out["hookSpecificOutput"] = map[string]string{
				"hookEventName":     rawEv,
				"additionalContext": r.Context,
			}
		}
		if r.SystemMessage != "" {
			out["systemMessage"] = r.SystemMessage
		}
	}
	b, _ := json.Marshal(out)
	return append(b, '\n')
}

type hookEntrySpec struct {
	event     string
	name      string
	kind      string
	matcher   string
	timeoutMS int // milliseconds for Gemini CLI; seconds for Codex
	prompts   bool
}

// geminiHookSpecs: BeforeTool and AfterTool omit matcher so every tool (including
// MCP tools, ask_user, invoke_agent, and read_many_files) reaches read-only
// enforcement, guard checks, burn metering, and pause/wait hooks.
var geminiHookSpecs = []hookEntrySpec{
	{event: "SessionStart", name: "waypoint-session-start", kind: KindEvent, timeoutMS: 10000},
	{event: "BeforeAgent", name: "waypoint-before-agent", kind: KindEvent, timeoutMS: 300000, prompts: true},
	{event: "BeforeTool", name: "waypoint-before-tool", kind: KindPreTool, timeoutMS: 10000},
	{event: "AfterTool", name: "waypoint-after-tool", kind: KindPostTool, timeoutMS: 25000},
	{event: "AfterAgent", name: "waypoint-after-agent", kind: KindStop, timeoutMS: 20000},
	{event: "SessionEnd", name: "waypoint-session-end", kind: KindSessionEnd, timeoutMS: 2000},
}

func (geminiAdapter) Install(path string, opts InstallOpts) (InstallResult, error) {
	res, err := installGroupedJSONHooks(path, opts, groupedInstallSpec{
		harnessName: "gemini-cli",
		marker:      geminiHookMarker,
		wrapHooks:   true,
		includeName: true,
		entries:     geminiHookSpecs,
	})
	if err != nil || (opts.OnlyIfInstalled && !res.Present) {
		return res, err
	}
	ch, err := syncManagedFiles(filepath.Dir(path), geminiSlashFiles, opts.Uninstall, opts.DryRun)
	if err != nil {
		return res, err
	}
	res.Changed = res.Changed || ch
	return res, nil
}

type groupedInstallSpec struct {
	harnessName string
	marker      string
	wrapHooks   bool // true: {"hooks": {"Event": [...]}}; false: {"Event": [...]}
	includeName bool // include "name" field on each handler (Gemini CLI)
	entries     []hookEntrySpec
}

func installGroupedJSONHooks(path string, opts InstallOpts, spec groupedInstallSpec) (InstallResult, error) {
	res := InstallResult{Path: path, NoPrompts: opts.NoPrompts}
	path = configTarget(path)
	res.Path = path

	doc := map[string]any{}
	raw, err := os.ReadFile(path) // #nosec G304 -- user's own harness config file
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return res, err
	default:
		if len(strings.TrimSpace(string(raw))) > 0 {
			if err := json.Unmarshal(raw, &doc); err != nil {
				return res, fmt.Errorf("%s isn't valid JSON, so it was left alone: %w", path, err)
			}
		}
	}
	if doc == nil { // the file holds a bare null
		doc = map[string]any{}
	}

	var hooks map[string]any
	if spec.wrapHooks {
		if existing, ok := doc["hooks"]; ok && existing != nil {
			m, ok := existing.(map[string]any)
			if !ok {
				return res, fmt.Errorf("%s: \"hooks\" isn't an object, so it was left alone", path)
			}
			hooks = m
		}
	} else {
		// Support existing files that already wrap under "hooks" or place events at root.
		if existing, ok := doc["hooks"]; ok && existing != nil {
			m, ok := existing.(map[string]any)
			if !ok {
				return res, fmt.Errorf("%s: \"hooks\" isn't an object, so it was left alone", path)
			}
			hooks = m
			spec.wrapHooks = true
		} else {
			hooks = doc
		}
	}

	res.Present, res.NoPrompts = scanGroupedHooks(hooks, spec.marker, opts.NoPrompts, opts.KeepNoPrompts && !opts.Uninstall)
	if opts.OnlyIfInstalled && !res.Present {
		return res, nil
	}

	if opts.Uninstall {
		// Scan every event key present so legacy or renamed events are cleaned up too.
		events := make([]string, 0, len(hooks))
		for ev := range hooks {
			events = append(events, ev)
		}
		for _, ev := range events {
			if removeGroupedHook(hooks, ev, spec.marker) {
				res.Changed = true
			}
		}
		if stripGroupedLegacyProtectFiles(hooks) {
			res.Changed = true
			res.Notes = append(res.Notes, "removed retired protect_files.py hook entry")
		}
		if spec.wrapHooks && len(hooks) == 0 {
			delete(doc, "hooks")
		}
	} else {
		if hooks == nil {
			hooks = map[string]any{}
			if spec.wrapHooks {
				doc["hooks"] = hooks
			}
		}
		for _, e := range spec.entries {
			cmd := QuoteArg(opts.Exe) + " hook run --harness " + spec.harnessName + " --kind " + e.kind
			if e.prompts && res.NoPrompts {
				cmd += " --no-prompts"
			}
			ch, err := upsertGroupedHook(hooks, e.event, cmd, spec.marker+" --kind "+e.kind, e, spec.includeName)
			if err != nil {
				return res, fmt.Errorf("%s: %w, so it was left alone", path, err)
			}
			res.Changed = res.Changed || ch
		}
		if stripGroupedLegacyProtectFiles(hooks) {
			res.LegacyDrift = true
			res.Changed = true
			res.Notes = append(res.Notes, "removed retired protect_files.py hook entry (replaced by wp hook run)")
		}
	}

	if !res.Changed || opts.DryRun {
		return res, nil
	}
	if raw != nil {
		backup, err := writeBackupFile(path, raw)
		if err != nil {
			return res, err
		}
		res.Backup = backup
	}
	return res, writeJSONFile(path, doc, raw)
}

func scanGroupedHooks(hooks map[string]any, marker string, wantNoPrompts, keepNoPrompts bool) (present, noPrompts bool) {
	noPrompts = wantNoPrompts
	for _, groups := range hooks {
		list, _ := groups.([]any)
		for _, g := range list {
			gm, _ := g.(map[string]any)
			entries, _ := gm["hooks"].([]any)
			for _, h := range entries {
				hm, _ := h.(map[string]any)
				cmd, _ := hm["command"].(string)
				if strings.Contains(cmd, marker) {
					present = true
					if keepNoPrompts && hasNoPromptsOption(cmd) {
						noPrompts = true
					}
				}
			}
		}
	}
	return present, noPrompts
}

func upsertGroupedHook(hooks map[string]any, event, command, marker string, e hookEntrySpec, includeName bool) (bool, error) {
	groups, ok := hooks[event].([]any)
	if !ok && hooks[event] != nil {
		return false, fmt.Errorf("%q isn't a list", event)
	}
	found, changed := false, false
	for _, g := range groups {
		gm, _ := g.(map[string]any)
		list, _ := gm["hooks"].([]any)
		// If Waypoint shares this group with user hooks and the matcher differs,
		// split Waypoint into its own group rather than altering the user's matcher.
		curMatcher, _ := gm["matcher"].(string)
		var rest []any
		splitFromShared := false
		if curMatcher != e.matcher {
			hasWP, hasUser := false, false
			for _, h := range list {
				if hm, ok := h.(map[string]any); ok && strings.Contains(fmt.Sprint(hm["command"]), marker) {
					hasWP = true
				} else {
					hasUser = true
					rest = append(rest, h)
				}
			}
			if hasWP && hasUser {
				gm["hooks"] = rest
				changed = true
				splitFromShared = true
			}
		}
		if splitFromShared {
			continue
		}
		for _, h := range list {
			hm, ok := h.(map[string]any)
			if !ok || !strings.Contains(fmt.Sprint(hm["command"]), marker) {
				continue
			}
			found = true
			if hm["command"] != command {
				hm["command"], changed = command, true
			}
			if e.timeoutMS != 0 {
				if f, ok := hm["timeout"].(float64); !ok || f != float64(e.timeoutMS) {
					hm["timeout"], changed = e.timeoutMS, true
				}
			}
			if includeName && e.name != "" && hm["name"] != e.name {
				hm["name"], changed = e.name, true
			}
			if curMatcher != e.matcher {
				if e.matcher == "" {
					delete(gm, "matcher")
				} else {
					gm["matcher"] = e.matcher
				}
				changed = true
			}
		}
	}
	if found {
		return changed, nil
	}
	entry := map[string]any{"type": "command", "command": command}
	if includeName && e.name != "" {
		entry["name"] = e.name
	}
	if e.timeoutMS != 0 {
		entry["timeout"] = e.timeoutMS
	}
	group := map[string]any{"hooks": []any{entry}}
	if e.matcher != "" {
		group["matcher"] = e.matcher
	}
	hooks[event] = append(groups, group)
	return true, nil
}

func removeGroupedHook(hooks map[string]any, event, marker string) bool {
	return removeGroupedHookFunc(hooks, event, func(cmd string) bool {
		return strings.Contains(cmd, marker)
	})
}

func stripGroupedLegacyProtectFiles(hooks map[string]any) bool {
	if hooks == nil {
		return false
	}
	events := make([]string, 0, len(hooks))
	for ev := range hooks {
		events = append(events, ev)
	}
	changed := false
	for _, ev := range events {
		if removeGroupedHookFunc(hooks, ev, IsLegacyProtectFilesCommand) {
			changed = true
		}
	}
	return changed
}

func removeGroupedHookFunc(hooks map[string]any, event string, match func(string) bool) bool {
	if hooks == nil {
		return false
	}
	groups, _ := hooks[event].([]any)
	if groups == nil {
		return false
	}
	changed := false
	var keep []any
	for _, g := range groups {
		gm, _ := g.(map[string]any)
		list, ok := gm["hooks"].([]any)
		if !ok {
			keep = append(keep, g)
			continue
		}
		rest := []any{}
		for _, h := range list {
			if hm, ok := h.(map[string]any); ok {
				if cmd, ok := hm["command"].(string); ok && match(cmd) {
					changed = true
					continue
				}
			}
			rest = append(rest, h)
		}
		// A group is dropped only when it held nothing but matched
		// hooks; one the user left empty stays as it was.
		if len(rest) == len(list) {
			keep = append(keep, g)
		} else if len(rest) > 0 {
			gm["hooks"] = rest
			keep = append(keep, gm)
		}
	}
	if !changed {
		return false
	}
	if len(keep) == 0 {
		delete(hooks, event)
	} else {
		hooks[event] = keep
	}
	return true
}
