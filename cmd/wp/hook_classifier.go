package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// permissionClassifierPath is the user's custom safety classifier script
// (the Antigravity auto-safety-classifier's pre_tool_guard.py), or "" when
// there is none. WP_PERMISSION_CLASSIFIER overrides it; set-but-empty
// disables the bridge explicitly.
func permissionClassifierPath() string {
	if v, set := os.LookupEnv("WP_PERMISSION_CLASSIFIER"); set {
		return strings.TrimSpace(v)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	p := filepath.Join(home, ".gemini", "config", "hooks", "pre_tool_guard.py")
	if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
		return p
	}
	return ""
}

// evalPermissionClassifier decides one OpenCode permission.evaluate request
// on the canonical event: Waypoint's own PreToolUse denial (cached by the
// plugin as WPDecision) blocks first; then the user's custom classifier
// script, spoken to in the Antigravity PreToolUse wire it already speaks,
// approves (auto_approve) or denies; a transport failure falls back to
// asking the person, never to silent approval. Read-only runner jobs fail
// closed.
func evalPermissionClassifier(c *cli, in hookEventInput, ev harness.Event) harness.Reply {
	rep := harness.Reply{Event: harness.EventPermission, RawEvent: in.RawEvent}
	if ev.WPDecision == "deny" {
		rep.Decision, rep.Reason = "deny", "Blocked by Waypoint's guard hook."
		return rep
	}
	if os.Getenv(runnerReadOnlyEnv) != "" {
		rep.Decision, rep.Reason = "deny", "This is a read-only job."
		return rep
	}
	// A pending Waypoint ask reaches the person even when the classifier
	// would approve: ask is never overridden into allow.
	if ev.WPDecision == "ask" {
		rep.Decision = "ask"
		return rep
	}
	if script := permissionClassifierPath(); script != "" {
		if decision, reason, ok := runPermissionClassifier(script, in, ev); ok {
			switch decision {
			case "auto_approve", "allow":
				rep.Decision = "allow"
				return rep
			case "deny":
				rep.Decision = "deny"
				rep.Reason = reason
				if rep.Reason == "" {
					rep.Reason = "Blocked by the safety classifier."
				}
				return rep
			}
		}
		// The classifier is configured but unreadable, errored, or answered
		// something unknown: ask the person. A cached Waypoint allow (a
		// picture-read permit) never silently approves on its behalf.
		rep.Decision = "ask"
		return rep
	}
	if ev.WPDecision == "allow" {
		rep.Decision = "allow"
		return rep
	}
	rep.Decision = "ask"
	return rep
}

// runPermissionClassifier invokes the classifier script once with one
// Antigravity-wire PreToolUse payload translated from the canonical event.
// ok is false on any transport failure (missing script, crash, timeout,
// unreadable reply), so the caller can fall back to asking.
func runPermissionClassifier(script string, in hookEventInput, ev harness.Event) (decision, reason string, ok bool) {
	wire, err := json.Marshal(antigravityWireForPermission(in, ev))
	if err != nil {
		return "", "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", script) // #nosec G204 -- the person's own classifier script path
	cmd.Stdin = bytes.NewReader(wire)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", "", false
	}
	var reply struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal(out.Bytes(), &reply); err != nil {
		return "", "", false
	}
	return reply.Decision, reply.Reason, true
}

// antigravityWireForPermission translates a canonical event into the
// Antigravity PreToolUse wire pre_tool_guard.py reads: toolCall{name,args}
// with Antigravity tool names and argument keys.
func antigravityWireForPermission(in hookEventInput, ev harness.Event) map[string]any {
	name, args := antigravityToolForCanonical(in.ToolName, ev.RawToolName, in.ToolInput)
	wire := map[string]any{
		"conversationId": in.SessionID,
		"cwd":            in.Cwd,
		"hookEventName":  "PreToolUse",
		"toolCall": map[string]any{
			"id":   in.ToolUseID,
			"name": name,
			"args": args,
		},
	}
	if in.Cwd != "" {
		wire["workspacePaths"] = []string{in.Cwd}
	}
	if in.Prompt != "" {
		wire["lastUserInput"] = in.Prompt
	}
	return wire
}

func antigravityToolForCanonical(canonical, raw string, toolInput json.RawMessage) (string, map[string]any) {
	args := map[string]any{}
	var m map[string]any
	_ = json.Unmarshal(toolInput, &m)
	if m == nil {
		m = map[string]any{}
	}
	switch canonical {
	case harness.ToolBash:
		args["CommandLine"] = firstAnyString(m, "command", "CommandLine")
		if cwd := firstAnyString(m, "cwd", "workdir", "directory"); cwd != "" {
			args["Cwd"] = cwd
		}
		return "run_command", args
	case harness.ToolRead:
		args["Path"] = firstAnyString(m, "file_path", "filePath", "path", "url")
		return "read_file", args
	case harness.ToolWrite:
		args["Path"] = firstAnyString(m, "file_path", "filePath", "path")
		return "write_file", args
	case harness.ToolEdit, harness.ToolMultiEdit:
		args["Path"] = firstAnyString(m, "file_path", "filePath", "path")
		return "edit_file", args
	case harness.ToolGrep:
		for k, v := range m {
			args[k] = v
		}
		return "grep_search", args
	case harness.ToolGlob:
		for k, v := range m {
			args[k] = v
		}
		return "find_by_name", args
	default:
		for k, v := range m {
			args[k] = v
		}
		return cmpStr(raw, canonical), args
	}
}

func firstAnyString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}
