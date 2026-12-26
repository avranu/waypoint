package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
)

const (
	antigravityHookKey    = "waypoint"
	antigravityHookSchema = 2
	// Match every tool on PreToolUse so read-only runner jobs deny MCP tools,
	// subagents, and future tools too (non-read-only sessions fast-path
	// unwatched tools to {"decision":"allow"}). Match every tool on
	// PostToolUse so the burn meter and pause pull see every tool completion.
	antigravityPreToolMatcher  = "*"
	antigravityPostToolMatcher = "*"
)

type antigravityAdapter struct{}

func (antigravityAdapter) Name() string          { return "antigravity" }
func (antigravityAdapter) Aliases() []string     { return []string{"agy", "t3", "t3code"} }
func (antigravityAdapter) Label() string         { return "Antigravity" }
func (antigravityAdapter) AgentIdentity() string { return "google/antigravity" }
func (antigravityAdapter) SchemaVersion() int    { return antigravityHookSchema }

func (antigravityAdapter) Caps() Capabilities {
	return Capabilities{
		Hooks:               true,
		AsyncHooks:          false, // Antigravity hooks run synchronously
		PreToolContext:      false, // PreToolUse only carries decision/reason
		PostToolContext:     false, // PostToolUse expects {}
		DeferredContextHook: true,  // PreInvocation injects deferred notes via injectSteps
		StopSystemMessage:   false, // Stop wire schema only accepts decision+reason on "continue"
		StandaloneQuota:     true,  // Antigravity quota pools refresh independently of .jsonl transcripts
	}
}

func (antigravityAdapter) ConfigPath(home string, getenv func(string) string) string {
	if getenv != nil {
		if p := strings.TrimSpace(getenv("WP_ANTIGRAVITY_HOOKS")); p != "" {
			return p
		}
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".gemini", "config", "hooks.json")
}

func (antigravityAdapter) Installed(home string, getenv func(string) string, lookPath func(string) (string, error)) bool {
	if getenv != nil {
		if strings.TrimSpace(getenv("WP_ANTIGRAVITY_HOOKS")) != "" ||
			strings.TrimSpace(getenv("ANTIGRAVITY_AGENT")) != "" ||
			strings.TrimSpace(getenv("ANTIGRAVITY_APP_DATA_DIR")) != "" ||
			strings.TrimSpace(getenv("ANTIGRAVITY_APPDATA_DIR")) != "" {
			return true
		}
	}
	if lookPath != nil {
		if _, err := lookPath("agy"); err == nil {
			return true
		}
	}
	if home == "" {
		return false
	}
	if dirExists(filepath.Join(home, ".gemini", "config")) ||
		dirExists(filepath.Join(home, ".gemini", "antigravity")) ||
		dirExists(filepath.Join(home, ".gemini", "antigravity-cli")) ||
		dirExists(filepath.Join(home, ".t3", "userdata", "providers", "antigravity")) {
		return true
	}
	return false
}

// antigravityWire matches Antigravity's camelCase protojson hook input contract.
type antigravityWire struct {
	ConversationID        string   `json:"conversationId"`
	WorkspacePaths        []string `json:"workspacePaths"`
	TranscriptPath        string   `json:"transcriptPath"`
	ArtifactDirectoryPath string   `json:"artifactDirectoryPath"`
	ModelName             string   `json:"modelName"`
	Model                 string   `json:"model"`
	LastUserInput         string   `json:"lastUserInput"`
	HookEventName         string   `json:"hookEventName"`
	Cwd                   string   `json:"cwd"`
	InvocationNum         int      `json:"invocationNum"`
	InitialNumSteps       int      `json:"initialNumSteps"`
	ExecutionNum          int      `json:"executionNum"`
	TerminationReason     string   `json:"terminationReason"`
	Error                 string   `json:"error"`
	FullyIdle             *bool    `json:"fullyIdle"`
	ContinuationActive    bool     `json:"continuationActive"`
	ToolCall              *struct {
		ID   string          `json:"id"`
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"toolCall"`
}

func antigravityWorkspacePath(u string) string {
	u = strings.TrimSpace(u)
	if strings.HasPrefix(u, "file://") {
		if parsed, err := url.Parse(u); err == nil && parsed.Path != "" {
			return parsed.Path
		}
		return strings.TrimPrefix(u, "file://")
	}
	return u
}

func (antigravityAdapter) Decode(raw []byte) (Event, error) {
	var w antigravityWire
	if err := json.Unmarshal(raw, &w); err != nil {
		return Event{}, err
	}
	cwd := strings.TrimSpace(w.Cwd)
	if cwd == "" && len(w.WorkspacePaths) > 0 {
		cwd = antigravityWorkspacePath(w.WorkspacePaths[0])
	}
	model := strings.TrimSpace(w.ModelName)
	if model == "" {
		model = strings.TrimSpace(w.Model)
	}
	if strings.EqualFold(model, "auto") {
		model = ""
	}
	sess := ""
	if s := strings.TrimSpace(w.ConversationID); s != "" {
		sess = SanitizeSessionID(s)
	}
	ev := Event{
		Harness:         "antigravity",
		Event:           w.HookEventName,
		RawEvent:        w.HookEventName,
		SessionID:       sess,
		TranscriptPath:  w.TranscriptPath,
		Cwd:             cwd,
		Model:           model,
		Prompt:          w.LastUserInput,
		StopHookActive:  w.ContinuationActive,
		Reason:          w.TerminationReason,
		ToolError:       w.Error,
		InvocationNum:   w.InvocationNum,
		InitialNumSteps: w.InitialNumSteps,
		FullyIdle:       w.FullyIdle,
	}
	if w.ToolCall != nil {
		ev.RawToolName = w.ToolCall.Name
		ev.RawToolInput = w.ToolCall.Args
		ev.ToolUseID = w.ToolCall.ID
		ev.ToolName, ev.ToolInput = NormalizeTool("antigravity", w.ToolCall.Name, w.ToolCall.Args)
	}
	// fullyIdle belongs to Stop; a payload without hookEventName is still one.
	if (w.HookEventName == EventStop || w.HookEventName == "") && w.FullyIdle != nil {
		if *w.FullyIdle {
			ev.BackgroundTasks = json.RawMessage(`[]`)
			ev.SessionCrons = json.RawMessage(`[]`)
		} else {
			// Signal to Waypoint that background tasks are still running so the
			// session is not treated as idle/finished prematurely.
			ev.BackgroundTasks = json.RawMessage(`[{"type":"background","status":"running","description":"background task"}]`)
		}
	}
	return ev, nil
}

// EventForKind: the event each installed route carries, for payloads that
// leave hookEventName out (Antigravity's documented SessionStart input has
// none). Every route in antigravityWaypointEntry is one event.
func (antigravityAdapter) EventForKind(kind string) string {
	switch kind {
	case KindEvent:
		return EventSessionStart
	case KindPreInvocation:
		return EventPreInvocation
	case KindPreTool:
		return EventPreToolUse
	case KindPostTool:
		return EventPostToolUse
	case KindStop:
		return EventStop
	}
	return ""
}

func (antigravityAdapter) Encode(r Reply) []byte {
	switch r.Event {
	case EventPostToolUse:
		// Antigravity PostToolUse contract requires an empty JSON object.
		return []byte("{}\n")
	case EventPreToolUse:
		// Antigravity requires `decision` on every PreToolUse reply and fails
		// closed (denying the tool call with an empty reason) on `{}`.
		// Per Antigravity's PreToolUse contract:
		//   - "allow": pass-through, delegating to the next hook or default policy
		//   - "auto_approve": skip default user confirmation (e.g. WP-1137 picture reads)
		//   - "deny": hard block immediately
		switch r.Decision {
		case "deny":
			b, _ := json.Marshal(map[string]any{
				"decision": "deny",
				"reason":   r.Reason,
			})
			return append(b, '\n')
		case "allow":
			out := map[string]any{"decision": "auto_approve"}
			if r.Reason != "" {
				out["reason"] = r.Reason
			}
			b, _ := json.Marshal(out)
			return append(b, '\n')
		default:
			return []byte(`{"decision":"allow"}` + "\n")
		}
	case EventSessionStart:
		if r.Context == "" {
			return []byte("{}\n")
		}
		b, _ := json.Marshal(map[string]any{
			"injectSteps": []any{
				map[string]any{
					"systemMessage": map[string]any{
						"systemMessage": r.Context,
					},
				},
			},
		})
		return append(b, '\n')
	case EventPreInvocation, EventUserPromptSubmit:
		if r.StopTurn {
			// Use systemMessage with metadata.user_markdown (and empty systemMessage
			// text so the model sees nothing) rather than errorMessage. Antigravity's
			// errorMessage step writes CORTEX_STEP_TYPE_ERROR_MESSAGE, which marks the
			// turn as errored (non-zero -p exit code and failed T3 runs; WP-2476).
			out := map[string]any{
				"terminationBehavior": "terminate",
			}
			if r.StopReason != "" {
				out["injectSteps"] = []any{
					map[string]any{
						"systemMessage": map[string]any{
							"systemMessage": "",
							"metadata": map[string]any{
								"user_markdown": r.StopReason,
							},
						},
					},
				}
			}
			b, _ := json.Marshal(out)
			return append(b, '\n')
		}
		if r.Context == "" {
			return []byte("{}\n")
		}
		b, _ := json.Marshal(map[string]any{
			"injectSteps": []any{
				map[string]any{
					"systemMessage": map[string]any{
						"systemMessage": r.Context,
					},
				},
			},
		})
		return append(b, '\n')
	case EventStop:
		if r.Decision == "continue" && r.Reason != "" {
			b, _ := json.Marshal(map[string]any{
				"decision": "continue",
				"reason":   r.Reason,
			})
			return append(b, '\n')
		}
		// Antigravity's Stop contract only accepts `decision` and (when
		// continuing) `reason`; it has no passive `systemMessage` field
		// (StopSystemMessage == false). Any decision other than "continue"
		// allows the loop to stop cleanly; tool-time warnings are delivered
		// via PreInvocation deferred notes instead.
		return []byte(`{"decision":"allow"}` + "\n")
	default:
		return []byte("{}\n")
	}
}

func antigravityWaypointEntry(exe string, noPrompts bool) map[string]any {
	cmd := func(kind string, prompts bool) string {
		s := QuoteArg(exe) + " hook run --harness antigravity --kind " + kind
		if prompts && noPrompts {
			s += " --no-prompts"
		}
		return s
	}
	flat := func(kind string, timeout int, prompts bool) []any {
		return []any{
			map[string]any{
				"type":    "command",
				"command": cmd(kind, prompts),
				"timeout": timeout,
			},
		}
	}
	grouped := func(matcher, kind string, timeout int) []any {
		return []any{
			map[string]any{
				"matcher": matcher,
				"hooks": []any{
					map[string]any{
						"type":    "command",
						"command": cmd(kind, false),
						"timeout": timeout,
					},
				},
			},
		}
	}
	return map[string]any{
		"enabled":       true,
		"SessionStart":  flat(KindEvent, 10, false),
		"PreInvocation": flat(KindPreInvocation, 300, true),
		// One hook each does what Claude Code's several do in turn:
		// PreToolUse may queue a subagent (the gate's 300 s), PostToolUse
		// runs the burn meter (20 s), then the wait for messages (5 s).
		"PreToolUse":  grouped(antigravityPreToolMatcher, KindPreTool, 300),
		"PostToolUse": grouped(antigravityPostToolMatcher, KindPostTool, 25),
		"Stop":        flat(KindStop, 20, false),
	}
}

// antigravityHasNoPrompts: a hook command in entry ends with the
// --no-prompts option wp appends (not merely a path that contains it).
func antigravityHasNoPrompts(entry any) bool {
	switch v := entry.(type) {
	case map[string]any:
		if c, ok := v["command"].(string); ok && hasNoPromptsOption(c) {
			return true
		}
		for _, x := range v {
			if antigravityHasNoPrompts(x) {
				return true
			}
		}
	case []any:
		for _, x := range v {
			if antigravityHasNoPrompts(x) {
				return true
			}
		}
	}
	return false
}

// AntigravityHasLegacyProtectFiles reports whether a parsed Antigravity-format
// hooks.json document contains any retired protect_files.py hook command.
func AntigravityHasLegacyProtectFiles(doc map[string]any) bool {
	return antigravityHasLegacyProtectFiles(doc)
}

func antigravityHasLegacyProtectFiles(entry any) bool {
	switch v := entry.(type) {
	case map[string]any:
		if c, ok := v["command"].(string); ok && IsLegacyProtectFilesCommand(c) {
			return true
		}
		for _, x := range v {
			if antigravityHasLegacyProtectFiles(x) {
				return true
			}
		}
	case []any:
		for _, x := range v {
			if antigravityHasLegacyProtectFiles(x) {
				return true
			}
		}
	}
	return false
}

// stripAntigravityLegacyProtectFiles removes retired protect_files.py hook
// entries from non-Waypoint hook groups in Antigravity's hooks.json while
// preserving all other user hooks.
func stripAntigravityLegacyProtectFiles(doc map[string]any) bool {
	changed := false
	for groupName, rawGroup := range doc {
		if groupName == antigravityHookKey {
			continue
		}
		gm, ok := rawGroup.(map[string]any)
		if !ok {
			continue
		}
		groupChanged := false
		for ev, rawList := range gm {
			if ev == "enabled" {
				continue
			}
			list, ok := rawList.([]any)
			if !ok {
				continue
			}
			evChanged := false
			var keep []any
			for _, item := range list {
				im, ok := item.(map[string]any)
				if !ok {
					keep = append(keep, item)
					continue
				}
				if subHooks, ok := im["hooks"].([]any); ok {
					var rest []any
					for _, h := range subHooks {
						if hm, ok := h.(map[string]any); ok {
							if cmd, ok := hm["command"].(string); ok && IsLegacyProtectFilesCommand(cmd) {
								evChanged = true
								continue
							}
						}
						rest = append(rest, h)
					}
					if len(rest) == len(subHooks) {
						keep = append(keep, item)
					} else if len(rest) > 0 {
						im["hooks"] = rest
						keep = append(keep, im)
					}
					continue
				}
				if cmd, ok := im["command"].(string); ok && IsLegacyProtectFilesCommand(cmd) {
					evChanged = true
					continue
				}
				keep = append(keep, item)
			}
			if !evChanged {
				continue
			}
			groupChanged = true
			if len(keep) == 0 {
				delete(gm, ev)
			} else {
				gm[ev] = keep
			}
		}
		if !groupChanged {
			continue
		}
		changed = true
		hasEvents := false
		for k := range gm {
			if k != "enabled" {
				hasEvents = true
				break
			}
		}
		if !hasEvents {
			delete(doc, groupName)
		}
	}
	return changed
}

func (antigravityAdapter) Install(path string, opts InstallOpts) (InstallResult, error) {
	res := InstallResult{Path: path, NoPrompts: opts.NoPrompts}
	path = configTarget(path)
	res.Path = path

	doc := map[string]any{}
	raw, err := os.ReadFile(path) // #nosec G304 -- the user's Antigravity hooks.json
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

	existing, present := doc[antigravityHookKey]
	res.Present = present
	if opts.OnlyIfInstalled && !present {
		return res, nil
	}
	if opts.KeepNoPrompts && !opts.Uninstall && present && antigravityHasNoPrompts(existing) {
		res.NoPrompts = true
	}

	if opts.Uninstall {
		if present {
			delete(doc, antigravityHookKey)
			res.Changed = true
		}
		if stripAntigravityLegacyProtectFiles(doc) {
			res.Changed = true
			res.Notes = append(res.Notes, "removed retired protect_files.py hook entry")
		}
	} else {
		want := antigravityWaypointEntry(opts.Exe, res.NoPrompts)
		// Preserve an explicit `"enabled": false` when refreshing or running
		// setup/doctor checks so we never silently re-enable hooks the user turned off.
		if present && (opts.OnlyIfInstalled || opts.KeepNoPrompts) {
			if em, ok := existing.(map[string]any); ok {
				if en, ok := em["enabled"].(bool); ok && !en {
					want["enabled"] = false
					res.Disabled = true
				}
			}
		}
		// Normalize via JSON round-trip so int vs float64 compares cleanly.
		wb, _ := json.Marshal(want)
		var wantNorm any
		_ = json.Unmarshal(wb, &wantNorm)
		if present && antigravityHasLegacyProtectFiles(existing) {
			res.LegacyDrift = true
		}
		if !present || !reflect.DeepEqual(existing, wantNorm) {
			doc[antigravityHookKey] = want
			res.Changed = true
		}
		if stripAntigravityLegacyProtectFiles(doc) {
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

// AntigravityHookEnabled reports whether the "waypoint" hook group in path is
// present and enabled (i.e. not explicitly `"enabled": false`).
func AntigravityHookEnabled(path string) bool {
	raw, err := os.ReadFile(configTarget(path)) // #nosec G304 -- the user's Antigravity hooks.json
	if err != nil {
		return false
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(raw, &doc) != nil {
		return false
	}
	rawEntry, ok := doc[antigravityHookKey]
	if !ok {
		return false
	}
	var entry map[string]any
	if json.Unmarshal(rawEntry, &entry) != nil {
		return false
	}
	if en, ok := entry["enabled"].(bool); ok {
		return en
	}
	return true
}
