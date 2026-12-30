package harness

import (
	"bytes"
	"encoding/json"
	"maps"
	"path"
	"strconv"
	"strings"
)

// NormalizeTool maps a harness-specific tool name and input object to
// Waypoint's canonical tool name and canonical tool_input JSON so guard,
// nudge, gate, screenshot, and refusal rules stay harness-agnostic.
func NormalizeTool(harnessName, rawTool string, rawArgs json.RawMessage) (string, json.RawMessage) {
	switch harnessName {
	case "claude", "":
		return rawTool, rawArgs
	case "antigravity":
		return normalizeAntigravityTool(rawTool, rawArgs)
	case "gemini-cli":
		return normalizeGeminiTool(rawTool, rawArgs)
	case "codex":
		return normalizeCodexTool(rawTool, rawArgs)
	case "opencode":
		return normalizeOpenCodeTool(rawTool, rawArgs)
	default:
		return rawTool, rawArgs
	}
}

func decodeMap(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&m) != nil {
		return nil
	}
	return m
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// lookupString returns the first present string value for keys, including an
// explicit empty string "", so callers can distinguish explicit deletion or
// empty content from an absent field.
func lookupString(m map[string]any, keys ...string) (string, bool) {
	for _, k := range keys {
		if s, ok := m[k].(string); ok {
			return s, true
		}
	}
	return "", false
}

func firstInt(m map[string]any, keys ...string) (int, bool) {
	for _, k := range keys {
		switch v := m[k].(type) {
		case json.Number:
			if n, err := v.Int64(); err == nil {
				return int(n), true
			}
			if f, err := v.Float64(); err == nil {
				return int(f), true
			}
		case float64:
			return int(v), true
		case int64:
			return int(v), true
		case int:
			return v, true
		}
	}
	return 0, false
}

func firstBool(m map[string]any, keys ...string) (bool, bool) {
	for _, k := range keys {
		if b, ok := m[k].(bool); ok {
			return b, true
		}
	}
	return false, false
}

func marshalCanonical(m map[string]any, fallback json.RawMessage) json.RawMessage {
	if len(m) == 0 {
		return json.RawMessage(`{}`)
	}
	b, err := json.Marshal(m)
	if err != nil {
		return fallback
	}
	return b
}

func normalizeAntigravityTool(rawTool string, rawArgs json.RawMessage) (string, json.RawMessage) {
	args := decodeMap(rawArgs)
	switch strings.ToLower(strings.TrimSpace(rawTool)) {
	case "run_command", "run_shell_command":
		out := map[string]any{}
		if cmd := firstString(args, "CommandLine", "command", "Command"); cmd != "" {
			out["command"] = cmd
		}
		if cwd := firstString(args, "Cwd", "cwd", "WorkingDirectory", "working_directory"); cwd != "" {
			out["cwd"] = cwd
		}
		if daemon, ok := firstBool(args, "IsDaemon"); ok && daemon {
			out["run_in_background"] = true
		} else if waitMS, ok := firstInt(args, "WaitMsBeforeAsync"); ok && waitMS > 0 && waitMS <= 500 {
			out["run_in_background"] = true
		}
		return ToolBash, marshalCanonical(out, rawArgs)
	case "manage_task":
		action := strings.ToLower(strings.TrimSpace(firstString(args, "Action", "action")))
		if action == "send_input" {
			return antigravityInput(args, rawArgs)
		}
		return rawTool, rawArgs
	case "send_command_input":
		if stop, _ := firstBool(args, "Terminate", "terminate"); stop && firstString(args, "Input", "input") == "" {
			return rawTool, rawArgs
		}
		return antigravityInput(args, rawArgs)
	case "read_file", "view_file":
		out := map[string]any{}
		if p := firstString(args, "Path", "AbsolutePath", "file_path", "path"); p != "" {
			out["file_path"] = p
		}
		if start, ok := firstInt(args, "StartLine"); ok && start > 0 {
			out["offset"] = start
			if end, ok2 := firstInt(args, "EndLine"); ok2 && end >= start {
				out["limit"] = end - start + 1
			}
		} else if end, ok := firstInt(args, "EndLine"); ok && end > 0 {
			out["limit"] = end
		}
		return ToolRead, marshalCanonical(out, rawArgs)
	case "grep_search", "grep", "ripgrep":
		return ToolGrep, rawArgs
	case "find_by_name", "list_dir", "find_files", "glob":
		return ToolGlob, rawArgs
	case "notebook_edit":
		out := map[string]any{}
		if p := firstString(args, "NotebookPath", "notebook_path", "Path", "TargetFile", "file_path", "path"); p != "" {
			out["notebook_path"] = p
			out["file_path"] = p
		}
		if src, ok := lookupString(args, "new_source", "newSource", "ReplacementContent", "new_string", "content"); ok {
			out["new_source"] = src
		}
		if mode := firstString(args, "edit_mode", "editMode"); mode != "" {
			out["edit_mode"] = mode
		}
		return ToolNotebookEdit, marshalCanonical(out, rawArgs)
	case "edit_file", "replace_file_content", "multi_replace_file_content":
		out := map[string]any{}
		topPath := firstString(args, "Path", "TargetFile", "file_path", "path")
		if topPath != "" {
			out["file_path"] = topPath
		}
		if oldStr, ok := lookupString(args, "TargetContent", "Target", "old_string", "oldString"); ok {
			out["old_string"] = oldStr
		}
		if newStr, ok := lookupString(args, "ReplacementContent", "Replacement", "new_string", "newString"); ok {
			out["new_string"] = newStr
		}
		for _, k := range []string{"ReplacementChunks", "Edits", "edits"} {
			rawChunks, ok := args[k].([]any)
			if !ok || len(rawChunks) == 0 {
				continue
			}
			normEdits := make([]map[string]any, 0, len(rawChunks))
			for _, item := range rawChunks {
				cm, ok := item.(map[string]any)
				if !ok {
					normEdits = append(normEdits, map[string]any{})
					continue
				}
				ne := map[string]any{}
				if ep := firstString(cm, "Path", "TargetFile", "file_path", "filePath", "path"); ep != "" {
					ne["file_path"] = ep
				} else if topPath != "" {
					ne["file_path"] = topPath
				}
				if oldStr, ok := lookupString(cm, "TargetContent", "Target", "old_string", "oldString"); ok {
					ne["old_string"] = oldStr
				}
				if newStr, ok := lookupString(cm, "ReplacementContent", "Replacement", "new_string", "newString"); ok {
					ne["new_string"] = newStr
				}
				normEdits = append(normEdits, ne)
			}
			if len(normEdits) > 0 {
				out["edits"] = normEdits
			}
			break
		}
		return ToolEdit, marshalCanonical(out, rawArgs)
	case "write_file", "write_to_file":
		out := map[string]any{}
		if p := firstString(args, "Path", "TargetFile", "file_path", "path"); p != "" {
			out["file_path"] = p
		}
		if c, ok := lookupString(args, "CodeContent", "Content", "content", "text"); ok {
			out["content"] = c
		}
		return ToolWrite, marshalCanonical(out, rawArgs)
	case "invoke_subagent":
		out := map[string]any{
			"run_in_background": true,
		}
		src := args
		// Antigravity supports both top-level fields and a Subagents[] array.
		if firstString(src, "TypeName", "subagent_type", "Prompt", "prompt") == "" {
			if list, ok := args["Subagents"].([]any); ok && len(list) > 0 {
				if first, ok := list[0].(map[string]any); ok {
					src = first
				}
			} else if list, ok := args["subagents"].([]any); ok && len(list) > 0 {
				if first, ok := list[0].(map[string]any); ok {
					src = first
				}
			}
		}
		if t := firstString(src, "TypeName", "type_name", "subagent_type", "AgentType"); t != "" {
			out["subagent_type"] = t
		}
		if m := firstString(src, "Model", "model"); m != "" {
			out["model"] = m
		}
		if d := firstString(src, "Role", "role", "description", "Description"); d != "" {
			out["description"] = d
		}
		if p := firstString(src, "Prompt", "prompt"); p != "" {
			out["prompt"] = p
		}
		return ToolAgent, marshalCanonical(out, rawArgs)
	case "ask_question":
		return ToolAskUserQuestion, normalizeAntigravityQuestions(rawArgs)
	case "finish", "structuredoutput", "structured_output":
		return ToolStructuredOutput, rawArgs
	case "search_web":
		if q := firstString(args, "query", "Query"); q != "" {
			return "WebSearch", marshalCanonical(map[string]any{"query": q}, rawArgs)
		}
		return "WebSearch", rawArgs
	case "read_url_content", "fetch_url":
		if u := firstString(args, "Url", "url"); u != "" {
			return "WebFetch", marshalCanonical(map[string]any{"url": u}, rawArgs)
		}
		return "WebFetch", rawArgs
	case "send_message":
		out := map[string]any{}
		if to := firstString(args, "Recipient", "recipient", "to"); to != "" {
			out["to"] = to
		}
		if rk := firstString(args, "recipient_kind", "RecipientKind"); rk != "" {
			out["recipient_kind"] = rk
		}
		if msg := firstString(args, "Message", "message"); msg != "" {
			out["message"] = msg
		}
		if len(out) > 0 {
			return "SendMessage", marshalCanonical(out, rawArgs)
		}
		return "SendMessage", rawArgs
	default:
		return rawTool, rawArgs
	}
}

// AntigravitySubagentPrompts are the prompts an invoke_subagent call hands its
// subagents: the call's own, and each of its Subagents[].
func AntigravitySubagentPrompts(rawArgs json.RawMessage) []string {
	var args map[string]any
	if json.Unmarshal(rawArgs, &args) != nil {
		return nil
	}
	var out []string
	if p := firstString(args, "Prompt", "prompt"); p != "" {
		out = append(out, p)
	}
	for _, key := range []string{"Subagents", "subagents"} {
		list, _ := args[key].([]any)
		for _, item := range list {
			if m, ok := item.(map[string]any); ok {
				if p := firstString(m, "Prompt", "prompt"); p != "" {
					out = append(out, p)
				}
			}
		}
	}
	return out
}

// SubagentLaunch is one subagent an Antigravity invoke_subagent call starts:
// the prompt its model wrote and what the call said about it.
type SubagentLaunch struct {
	Prompt, Type, Model, Description string
}

// AntigravitySubagentLaunches are the subagents an invoke_subagent call
// starts: the call's own fields (when it has a prompt) and each of its
// Subagents[]. One with no prompt is left out: nothing could match it.
func AntigravitySubagentLaunches(rawArgs json.RawMessage) []SubagentLaunch {
	var args map[string]any
	if json.Unmarshal(rawArgs, &args) != nil {
		return nil
	}
	one := func(m map[string]any) (SubagentLaunch, bool) {
		l := SubagentLaunch{
			Prompt:      firstString(m, "Prompt", "prompt"),
			Type:        firstString(m, "TypeName", "type_name", "subagent_type", "AgentType"),
			Model:       firstString(m, "Model", "model"),
			Description: firstString(m, "Role", "role", "description", "Description"),
		}
		return l, l.Prompt != ""
	}
	var out []SubagentLaunch
	if l, ok := one(args); ok {
		out = append(out, l)
	}
	for _, key := range []string{"Subagents", "subagents"} {
		list, _ := args[key].([]any)
		for _, item := range list {
			if m, ok := item.(map[string]any); ok {
				if l, ok := one(m); ok {
					out = append(out, l)
				}
			}
		}
	}
	return out
}

// antigravityInput is text typed into a running command, judged as a shell
// call. With no input under a known key it stays one, with no command, so the
// guard refuses what it can't read.
func antigravityInput(args map[string]any, rawArgs json.RawMessage) (string, json.RawMessage) {
	out := map[string]any{}
	if input := firstString(args, "Input", "input"); input != "" {
		out["command"] = input
	}
	return ToolBash, marshalCanonical(out, rawArgs)
}

// normalizeAntigravityQuestions translates Antigravity's ask_question schema
// (is_multi_select + string[] options) into Waypoint's canonical
// AskUserQuestion schema (multiSelect + {label}[] options).
func normalizeAntigravityQuestions(rawArgs json.RawMessage) json.RawMessage {
	var in struct {
		Questions []struct {
			Question      string   `json:"question"`
			IsMultiSelect bool     `json:"is_multi_select"`
			Options       []string `json:"options"`
		} `json:"questions"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil || len(in.Questions) == 0 {
		return rawArgs
	}
	type canonOpt struct {
		Label string `json:"label"`
	}
	type canonQ struct {
		Question    string     `json:"question"`
		MultiSelect bool       `json:"multiSelect,omitempty"`
		Options     []canonOpt `json:"options,omitempty"`
	}
	out := struct {
		Questions []canonQ `json:"questions"`
	}{Questions: make([]canonQ, 0, len(in.Questions))}
	for _, q := range in.Questions {
		cq := canonQ{Question: q.Question, MultiSelect: q.IsMultiSelect}
		for _, opt := range q.Options {
			cq.Options = append(cq.Options, canonOpt{Label: opt})
		}
		out.Questions = append(out.Questions, cq)
	}
	b, err := json.Marshal(out)
	if err != nil {
		return rawArgs
	}
	return b
}
func normalizeOpenCodeTool(rawTool string, rawArgs json.RawMessage) (string, json.RawMessage) {
	args := decodeMap(rawArgs)
	switch strings.ToLower(strings.TrimSpace(rawTool)) {
	case "bash", "shell":
		out := map[string]any{}
		if cmd := firstString(args, "command", "cmd"); cmd != "" {
			out["command"] = cmd
		}
		if cwd := firstString(args, "workdir", "cwd", "directory", "working_directory"); cwd != "" {
			out["cwd"] = cwd
		}
		if bg, ok := firstBool(args, "run_in_background", "background"); ok && bg {
			out["run_in_background"] = true
		}
		return ToolBash, marshalCanonical(out, rawArgs)
	case "read":
		out := map[string]any{}
		if p := firstString(args, "filePath", "file_path", "path"); p != "" {
			out["file_path"] = p
		}
		if off, ok := firstInt(args, "offset"); ok {
			out["offset"] = off
		}
		if lim, ok := firstInt(args, "limit"); ok {
			out["limit"] = lim
		}
		return ToolRead, marshalCanonical(out, rawArgs)
	case "write":
		out := map[string]any{}
		if p := firstString(args, "filePath", "file_path", "path"); p != "" {
			out["file_path"] = p
		}
		if c, ok := lookupString(args, "content", "Content", "CodeContent", "text"); ok {
			out["content"] = c
		}
		return ToolWrite, marshalCanonical(out, rawArgs)
	case "edit", "multiedit", "patch", "apply_patch":
		if strings.ToLower(strings.TrimSpace(rawTool)) == "apply_patch" ||
			(args != nil && firstString(args, "patchText", "patch") != "") {
			if patchText := firstString(args, "patchText", "patch"); patchText != "" {
				var paths []string
				if p := firstString(args, "filePath", "file_path", "path"); p != "" {
					paths = append(paths, p)
				}
				cwd := firstString(args, "workdir", "cwd", "working_directory")
				return codexPatchEdit(patchText, paths, cwd, rawArgs)
			}
			return normalizeCodexTool("apply_patch", rawArgs)
		}
		if args != nil {
			var paths []string
			topPath := firstString(args, "filePath", "file_path", "path")
			if topPath != "" {
				paths = appendUniquePaths(paths, topPath)
			}
			var normEdits []map[string]any
			if rawEdits, ok := args["edits"].([]any); ok {
				for _, item := range rawEdits {
					em, ok := item.(map[string]any)
					if !ok {
						// Preserve malformed entries as empty maps so downstream
						// classifiers see an incomplete edit and fail safe to "ask".
						normEdits = append(normEdits, map[string]any{})
						continue
					}
					ep := firstString(em, "filePath", "file_path", "path")
					if ep == "" {
						ep = topPath
					}
					if ep != "" {
						paths = appendUniquePaths(paths, ep)
					}
					ne := map[string]any{}
					if ep != "" {
						ne["file_path"] = ep
					}
					if oldStr, ok := lookupString(em, "oldString", "old_string", "TargetContent", "target_content"); ok {
						ne["old_string"] = oldStr
					}
					if newStr, ok := lookupString(em, "newString", "new_string", "ReplacementContent", "replacement_content"); ok {
						ne["new_string"] = newStr
					}
					normEdits = append(normEdits, ne)
				}
			}
			if len(paths) > 0 {
				out := map[string]any{}
				if topPath != "" {
					out["file_path"] = topPath
					if len(paths) > 1 {
						out["file_paths"] = paths
					}
				} else {
					out["file_paths"] = paths
				}
				if len(normEdits) > 0 {
					out["edits"] = normEdits
				}
				if oldStr, ok := lookupString(args, "oldString", "old_string"); ok {
					out["old_string"] = oldStr
				}
				if newStr, ok := lookupString(args, "newString", "new_string"); ok {
					out["new_string"] = newStr
				}
				return ToolEdit, marshalCanonical(out, rawArgs)
			}
		}
		return ToolEdit, rawArgs
	case "task", "agent", "subagent":
		if args != nil {
			out := maps.Clone(args)
			if t := firstString(args, "subagent_type", "agent", "type"); t != "" {
				out["subagent_type"] = t
			}
			if d := firstString(args, "description"); d != "" {
				out["description"] = d
			}
			if p := firstString(args, "prompt", "message", "task"); p != "" {
				out["prompt"] = p
			}
			return ToolAgent, marshalCanonical(out, rawArgs)
		}
		return ToolAgent, rawArgs
	case "grep":
		return ToolGrep, rawArgs
	case "glob":
		return ToolGlob, rawArgs
	case "question":
		return ToolAskUserQuestion, normalizeOpenCodeQuestions(rawArgs)
	case "webfetch", "web_fetch":
		return ToolWebFetch, rawArgs
	case "websearch", "web_search":
		return ToolWebSearch, rawArgs
	default:
		return rawTool, rawArgs
	}
}

// normalizeOpenCodeQuestions translates OpenCode's question schema (multiple)
// into Waypoint's canonical AskUserQuestion schema (multiSelect) while
// preserving existing question fields and options.
func normalizeOpenCodeQuestions(rawArgs json.RawMessage) json.RawMessage {
	m := decodeMap(rawArgs)
	if m == nil {
		return rawArgs
	}
	rawQs, ok := m["questions"].([]any)
	if !ok || len(rawQs) == 0 {
		return rawArgs
	}
	outQs := make([]any, 0, len(rawQs))
	changed := false
	for _, item := range rawQs {
		qm, ok := item.(map[string]any)
		if !ok {
			outQs = append(outQs, item)
			continue
		}
		if mult, ok := qm["multiple"].(bool); ok {
			if _, hasMS := qm["multiSelect"]; !hasMS {
				clone := maps.Clone(qm)
				clone["multiSelect"] = mult
				outQs = append(outQs, clone)
				changed = true
				continue
			}
		}
		outQs = append(outQs, qm)
	}
	if !changed {
		return rawArgs
	}
	out := maps.Clone(m)
	out["questions"] = outQs
	return marshalCanonical(out, rawArgs)
}

// NormalizeOpenCodePermission translates an OpenCode permission.evaluate
// action and its resource list into a canonical tool name and tool_input JSON
// when tool.execute.before did not populate the call cache. Unknown actions
// return ("", nil) so callers fail safe instead of auto-approving unrecognized
// scopes.
func NormalizeOpenCodePermission(action string, resources []string) (string, json.RawMessage) {
	low := strings.ToLower(strings.TrimSpace(action))
	var nonEmpty []string
	for _, r := range resources {
		if s := strings.TrimSpace(r); s != "" {
			nonEmpty = append(nonEmpty, s)
		}
	}
	first := ""
	if len(nonEmpty) > 0 {
		first = nonEmpty[0]
	}
	switch low {
	case "bash", "shell":
		out := map[string]any{"command": first}
		if len(nonEmpty) > 1 {
			out["commands"] = nonEmpty
		}
		return ToolBash, marshalCanonical(out, nil)
	case "read":
		out := map[string]any{"file_path": first}
		if len(nonEmpty) > 1 {
			out["file_paths"] = nonEmpty
		}
		return ToolRead, marshalCanonical(out, nil)
	case "write":
		out := map[string]any{"file_path": first}
		if len(nonEmpty) > 1 {
			out["file_paths"] = nonEmpty
		}
		return ToolWrite, marshalCanonical(out, nil)
	case "edit", "patch", "apply_patch", "multiedit":
		out := map[string]any{"file_path": first}
		if len(nonEmpty) > 1 {
			out["file_paths"] = nonEmpty
		}
		return ToolEdit, marshalCanonical(out, nil)
	case "grep":
		return ToolGrep, marshalCanonical(map[string]any{"pattern": first}, nil)
	case "glob":
		return ToolGlob, marshalCanonical(map[string]any{"pattern": first}, nil)
	case "webfetch", "web_fetch":
		return ToolWebFetch, marshalCanonical(map[string]any{"url": first}, nil)
	case "websearch", "web_search":
		return ToolWebSearch, marshalCanonical(map[string]any{"query": first}, nil)
	case "question":
		return ToolAskUserQuestion, json.RawMessage(`{}`)
	case "task", "subagent", "agent":
		return ToolAgent, marshalCanonical(map[string]any{"prompt": first}, nil)
	default:
		return "", nil
	}
}

func normalizeGeminiTool(rawTool string, rawArgs json.RawMessage) (string, json.RawMessage) {
	args := decodeMap(rawArgs)
	switch strings.ToLower(strings.TrimSpace(rawTool)) {
	case "run_shell_command", "shell", "bash":
		out := map[string]any{}
		if cmd := firstString(args, "command", "CommandLine"); cmd != "" {
			out["command"] = cmd
		}
		if cwd := firstString(args, "dir_path", "directory", "cwd", "working_directory"); cwd != "" {
			out["cwd"] = cwd
		}
		if bg, ok := firstBool(args, "is_background", "run_in_background"); ok && bg {
			out["run_in_background"] = true
		}
		return ToolBash, marshalCanonical(out, rawArgs)
	case "read_file", "read":
		out := map[string]any{}
		if p := firstString(args, "file_path", "path", "absolute_path"); p != "" {
			out["file_path"] = p
		}
		if off, ok := firstInt(args, "offset", "start_line"); ok {
			out["offset"] = off
			if lim, ok2 := firstInt(args, "limit"); ok2 {
				out["limit"] = lim
			} else if end, ok2 := firstInt(args, "end_line"); ok2 && end >= off {
				out["limit"] = end - off + 1
			}
		} else if lim, ok := firstInt(args, "limit", "end_line"); ok {
			out["limit"] = lim
		}
		return ToolRead, marshalCanonical(out, rawArgs)
	case "read_many_files":
		if args != nil {
			var paths []string
			for _, k := range []string{"paths", "file_paths", "files"} {
				if rawList, ok := args[k].([]any); ok {
					for _, item := range rawList {
						if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
							paths = appendUniquePaths(paths, s)
						}
					}
					if len(paths) > 0 {
						break
					}
				}
			}
			if len(paths) > 0 {
				out := map[string]any{"file_path": paths[0]}
				if len(paths) > 1 {
					out["file_paths"] = paths
				}
				return ToolRead, marshalCanonical(out, rawArgs)
			}
		}
		return ToolRead, rawArgs
	case "grep_search", "search_file_content", "grep":
		return ToolGrep, rawArgs
	case "glob", "list_directory", "find_by_name":
		return ToolGlob, rawArgs
	case "write_file", "write":
		out := map[string]any{}
		if p := firstString(args, "file_path", "path", "absolute_path"); p != "" {
			out["file_path"] = p
		}
		if c, ok := lookupString(args, "content", "Content", "CodeContent", "text"); ok {
			out["content"] = c
		}
		return ToolWrite, marshalCanonical(out, rawArgs)
	case "replace", "edit_file", "edit":
		out := map[string]any{}
		if p := firstString(args, "file_path", "path", "absolute_path"); p != "" {
			out["file_path"] = p
		}
		if oldStr, ok := lookupString(args, "old_string", "oldString", "TargetContent"); ok {
			out["old_string"] = oldStr
		}
		if newStr, ok := lookupString(args, "new_string", "newString", "ReplacementContent"); ok {
			out["new_string"] = newStr
		}
		return ToolEdit, marshalCanonical(out, rawArgs)
	case "ask_user":
		return ToolAskUserQuestion, rawArgs
	case "invoke_agent", "delegate_to_agent":
		out := map[string]any{}
		if t := firstString(args, "agent_name", "agent", "type", "subagent_type"); t != "" {
			out["subagent_type"] = t
		}
		if p := firstString(args, "prompt", "query", "task", "message"); p != "" {
			out["prompt"] = p
		}
		return ToolAgent, marshalCanonical(out, rawArgs)
	default:
		return rawTool, rawArgs
	}
}

func normalizeCodexTool(rawTool string, rawArgs json.RawMessage) (string, json.RawMessage) {
	args := decodeMap(rawArgs)
	switch strings.ToLower(strings.TrimSpace(rawTool)) {
	case "bash", "shell", "shell_command", "exec_command", "local_shell":
		out := map[string]any{}
		cmd, argv := codexShellCommand(args)
		cwd := firstString(args, "workdir", "cwd", "working_directory")
		if len(argv) > 0 && IsApplyPatch(argv[0]) {
			// Codex's own patch tool, run as a command: an edit of the
			// files the patch names.
			return codexPatchEdit(strings.Join(argv[1:], "\n"), nil, cwd, rawArgs)
		}
		if cmd != "" {
			out["command"] = cmd
		}
		if cwd != "" {
			out["cwd"] = cwd
		}
		if bg, ok := firstBool(args, "run_in_background", "is_background"); ok && bg {
			out["run_in_background"] = true
		}
		return ToolBash, marshalCanonical(out, rawArgs)
	case "write_stdin":
		// Note: current Codex versions do not emit PreToolUse for write_stdin;
		// normalize defensively for versions/wrappers that do. An omitted,
		// empty, or null input only polls output; non-string or unreadable
		// args fail closed as ToolBash with no command.
		if args == nil {
			return ToolBash, json.RawMessage(`{}`)
		}
		chars := firstString(args, "chars", "input", "text")
		if chars == "" {
			for _, k := range []string{"chars", "input", "text"} {
				v, present := args[k]
				if !present || v == nil {
					continue
				}
				if s, ok := v.(string); !ok || s != "" {
					return ToolBash, json.RawMessage(`{}`)
				}
			}
			return rawTool, rawArgs
		}
		return ToolBash, marshalCanonical(map[string]any{"command": chars}, rawArgs)
	case "read", "read_file":
		out := map[string]any{}
		if p := firstString(args, "file_path", "path"); p != "" {
			out["file_path"] = p
		}
		return ToolRead, marshalCanonical(out, rawArgs)
	case "write", "write_file":
		out := map[string]any{}
		if p := firstString(args, "file_path", "path"); p != "" {
			out["file_path"] = p
		}
		if c, ok := lookupString(args, "content", "Content", "CodeContent", "text"); ok {
			out["content"] = c
		}
		return ToolWrite, marshalCanonical(out, rawArgs)
	case "edit", "edit_file":
		out := map[string]any{}
		if p := firstString(args, "file_path", "path"); p != "" {
			out["file_path"] = p
		}
		if oldStr, ok := lookupString(args, "old_string", "oldString", "TargetContent"); ok {
			out["old_string"] = oldStr
		}
		if newStr, ok := lookupString(args, "new_string", "newString", "ReplacementContent"); ok {
			out["new_string"] = newStr
		}
		return ToolEdit, marshalCanonical(out, rawArgs)
	case "apply_patch":
		var paths []string
		if p := firstString(args, "file_path", "path"); p != "" {
			paths = append(paths, p)
		}
		var patch []string
		for _, k := range []string{"command", "input", "patch"} {
			switch v := args[k].(type) {
			case string:
				patch = append(patch, v)
			case []any: // argv, ["apply_patch", "*** Begin Patch…"]
				patch = append(patch, stringList(v)...)
			}
		}
		cwd := firstString(args, "workdir", "cwd", "working_directory")
		return codexPatchEdit(strings.Join(patch, "\n"), paths, cwd, rawArgs)
	case "agent", "spawn_agent", "collaborationspawn_agent":
		out := map[string]any{}
		if t := firstString(args, "subagent_type", "agent_type", "type"); t != "" {
			out["subagent_type"] = t
		}
		if m := firstString(args, "model"); m != "" {
			out["model"] = m
		}
		if d := firstString(args, "description", "role"); d != "" {
			out["description"] = d
		}
		if p := firstString(args, "prompt", "message", "task"); p != "" {
			out["prompt"] = p
		}
		return ToolAgent, marshalCanonical(out, rawArgs)
	default:
		return rawTool, rawArgs
	}
}

// codexPatchEdit is an Edit of the paths given and those patch names, the
// relative ones under cwd when the call has one; with none, an Edit with no
// path, which the guard refuses for another harness. It preserves per-file
// diff sections under "edits" so classifiers inspect the exact change text.
func codexPatchEdit(patch string, paths []string, cwd string, rawArgs json.RawMessage) (string, json.RawMessage) {
	resolvePath := func(p string) string {
		if cwd != "" && !path.IsAbs(p) {
			return path.Join(cwd, p)
		}
		return p
	}
	diffs := ExtractPatchFileDiffs(patch)
	paths = appendUniquePaths(paths, ExtractPatchPaths(patch)...)
	for i, p := range paths {
		paths[i] = resolvePath(p)
	}
	if len(paths) == 0 {
		return ToolEdit, json.RawMessage(`{}`)
	}
	out := map[string]any{"file_path": paths[0], "file_paths": paths}
	if len(diffs) > 0 {
		edits := make([]map[string]any, 0, len(diffs))
		covered := make(map[string]bool, len(diffs))
		for _, d := range diffs {
			rp := resolvePath(d.Path)
			covered[rp] = true
			edits = append(edits, map[string]any{
				"file_path": rp,
				"patch":     d.Diff,
			})
		}
		if strings.TrimSpace(patch) != "" {
			for _, p := range paths {
				if !covered[p] {
					edits = append(edits, map[string]any{
						"file_path": p,
						"patch":     patch,
					})
				}
			}
		}
		out["edits"] = edits
	} else if strings.TrimSpace(patch) != "" {
		out["patch"] = patch
	}
	return ToolEdit, marshalCanonical(out, rawArgs)
}

// codexShellCommand is a Codex shell call's command as one shell string,
// from a string or an argv list (["bash", "-lc", "…"] gives the script);
// argv is the list when it was one.
func codexShellCommand(args map[string]any) (cmd string, argv []string) {
	if s := firstString(args, "command", "cmd"); s != "" {
		return s, nil
	}
	for _, k := range []string{"command", "cmd"} {
		if v, ok := args[k].([]any); ok {
			argv = stringList(v)
			break
		}
	}
	if len(argv) == 0 {
		return "", nil
	}
	switch path.Base(argv[0]) {
	case "sh", "bash", "zsh", "dash", "ksh":
		if len(argv) == 3 && (argv[1] == "-c" || argv[1] == "-lc") {
			return argv[2], argv
		}
	}
	quoted := make([]string, len(argv))
	for i, a := range argv {
		quoted[i] = shellQuote(a)
	}
	return strings.Join(quoted, " "), argv
}

// stringList is v when every element is a string; nil otherwise, so a
// list the guard can't read whole isn't read in part.
func stringList(v []any) []string {
	out := make([]string, 0, len(v))
	for _, x := range v {
		s, ok := x.(string)
		if !ok {
			return nil
		}
		out = append(out, s)
	}
	return out
}

// shellQuote is s as one POSIX shell word.
func shellQuote(s string) string {
	plain := func(r rune) bool {
		return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-+:@%,=", r)
	}
	if s != "" && strings.IndexFunc(s, func(r rune) bool { return !plain(r) }) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// IsApplyPatch: name is Codex's patch command.
func IsApplyPatch(name string) bool {
	b := path.Base(name)
	return b == "apply_patch" || b == "applypatch"
}

// PatchFileDiff pairs one file path referenced by a patch with its extracted
// diff section text.
type PatchFileDiff struct {
	Path string
	Diff string
}

// ExtractPatchFileDiffs parses per-file diff sections from Codex's apply_patch
// format (`*** Add File:`, `*** Update File:`, `*** Delete File:`, `*** Move to:`)
// as well as standalone unified diffs (`--- a/...` / `+++ b/...`).
func ExtractPatchFileDiffs(patch string) []PatchFileDiff {
	lines := strings.Split(patch, "\n")
	hasCodexEnvelope := false
	for _, line := range lines {
		if strings.TrimRight(line, " \t\r") == "*** Begin Patch" {
			hasCodexEnvelope = true
			break
		}
	}
	cleanPatchPath := func(raw string) string {
		p := strings.TrimSpace(raw)
		p = strings.Trim(p, `"'`)
		if p == "" || p == "/dev/null" {
			return ""
		}
		return p
	}
	var out []PatchFileDiff
	var curPaths []string
	var curLines []string
	flush := func() {
		if len(curPaths) == 0 {
			curLines = nil
			return
		}
		diffText := strings.TrimRight(strings.Join(curLines, "\n"), "\n")
		for _, p := range curPaths {
			out = append(out, PatchFileDiff{Path: p, Diff: diffText})
		}
		curPaths = nil
		curLines = nil
	}
	sectionPrefixes := []string{
		"*** Add File:",
		"*** Update File:",
		"*** Delete File:",
	}
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		clean := strings.TrimRight(line, " \t\r")
		if clean == "*** Begin Patch" {
			continue
		}
		if clean == "*** End Patch" {
			flush()
			continue
		}
		startedSection := false
		for _, pref := range sectionPrefixes {
			if rest, ok := strings.CutPrefix(clean, pref); ok {
				flush()
				if p := cleanPatchPath(rest); p != "" {
					curPaths = []string{p}
					curLines = []string{clean}
				}
				startedSection = true
				break
			}
		}
		if startedSection {
			continue
		}
		if rest, ok := strings.CutPrefix(clean, "*** Move to:"); ok {
			if p := cleanPatchPath(rest); p != "" {
				curPaths = appendUniquePaths(curPaths, p)
			}
			if len(curPaths) > 0 {
				curLines = append(curLines, clean)
			}
			continue
		}
		if !hasCodexEnvelope && i+1 < len(lines) {
			oldPath, ok1 := strings.CutPrefix(strings.TrimRight(line, "\r"), "--- ")
			newPath, ok2 := strings.CutPrefix(strings.TrimRight(lines[i+1], "\r"), "+++ ")
			if ok1 && ok2 {
				flush()
				var ps []string
				if p := cleanPatchPath(unifiedDiffPath(oldPath, "a/")); p != "" {
					ps = appendUniquePaths(ps, p)
				}
				if p := cleanPatchPath(unifiedDiffPath(newPath, "b/")); p != "" {
					ps = appendUniquePaths(ps, p)
				}
				if len(ps) > 0 {
					curPaths = ps
					curLines = []string{strings.TrimRight(line, "\r"), strings.TrimRight(lines[i+1], "\r")}
				}
				i++
				continue
			}
		}
		if len(curPaths) > 0 {
			curLines = append(curLines, strings.TrimRight(line, "\r"))
		}
	}
	flush()
	return out
}

// ExtractPatchPaths parses file paths referenced by Codex's apply_patch format
// (`*** Add File:`, `*** Update File:`, `*** Delete File:`, `*** Move to:`)
// as well as standard unified diff headers (`+++ b/...`, `--- a/...`).
func ExtractPatchPaths(patch string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(raw string) {
		p := strings.TrimSpace(raw)
		p = strings.Trim(p, `"'`)
		if p == "" || p == "/dev/null" {
			return
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	prefixes := []string{
		"*** Add File:",
		"*** Update File:",
		"*** Delete File:",
		"*** Move to:",
	}
	lines := strings.Split(patch, "\n")
	hasCodexEnvelope := false
	for _, line := range lines {
		if strings.TrimRight(line, " \t\r") == "*** Begin Patch" {
			hasCodexEnvelope = true
			break
		}
	}
	for i, line := range lines {
		// Do not strip leading spaces: a context line inside an update hunk
		// starts with " " (e.g. " *** Add File: /etc/hosts") and is content,
		// not a file header.
		clean := strings.TrimRight(line, " \t\r")
		matched := false
		for _, pref := range prefixes {
			if rest, ok := strings.CutPrefix(clean, pref); ok {
				add(rest)
				matched = true
				break
			}
		}
		if matched || hasCodexEnvelope {
			continue
		}
		// Fallback for standalone unified diffs (outside *** Begin Patch): a
		// header is a "--- " line directly followed by a "+++ " line, so a hunk
		// line that merely starts with "-- " or "++ " is not read as a path.
		if i+1 >= len(lines) {
			continue
		}
		oldPath, ok1 := strings.CutPrefix(strings.TrimRight(line, "\r"), "--- ")
		newPath, ok2 := strings.CutPrefix(strings.TrimRight(lines[i+1], "\r"), "+++ ")
		if ok1 && ok2 {
			add(unifiedDiffPath(oldPath, "a/"))
			add(unifiedDiffPath(newPath, "b/"))
		}
	}
	return out
}

// unifiedDiffPath is the path in a unified-diff header after "--- " or
// "+++ ": the timestamp dropped, a quoted name unquoted, then the side
// prefix removed.
func unifiedDiffPath(rest, side string) string {
	rest = strings.SplitN(rest, "\t", 2)[0]
	rest = strings.TrimSpace(rest)
	if strings.HasPrefix(rest, `"`) {
		if u, err := strconv.Unquote(rest); err == nil {
			rest = u
		} else {
			rest = strings.Trim(rest, `"`)
		}
	}
	return strings.TrimPrefix(rest, side)
}

func appendUniquePaths(dst []string, more ...string) []string {
	seen := make(map[string]bool, len(dst))
	for _, p := range dst {
		seen[p] = true
	}
	for _, p := range more {
		if p != "" && !seen[p] {
			seen[p] = true
			dst = append(dst, p)
		}
	}
	return dst
}

func normalizeOpenCodeTool(rawTool string, rawArgs json.RawMessage) (string, json.RawMessage) {
	args := decodeMap(rawArgs)
	switch strings.ToLower(strings.TrimSpace(rawTool)) {
	case "bash", "shell":
		out := map[string]any{}
		if c := firstString(args, "command", "cmd"); c != "" {
			out["command"] = c
		}
		return ToolBash, marshalCanonical(out, rawArgs)
	case "edit", "multiedit":
		out := map[string]any{}
		if p := firstString(args, "filePath", "file_path", "path"); p != "" {
			out["file_path"] = p
		}
		return ToolEdit, marshalCanonical(out, rawArgs)
	case "write":
		out := map[string]any{}
		if p := firstString(args, "filePath", "file_path", "path"); p != "" {
			out["file_path"] = p
		}
		return ToolWrite, marshalCanonical(out, rawArgs)
	case "patch", "apply_patch":
		var paths []string
		if p := firstString(args, "filePath", "file_path", "path"); p != "" {
			paths = append(paths, p)
		}
		paths = appendUniquePaths(paths, ExtractPatchPaths(firstString(args, "patchText", "patch", "input"))...)
		out := map[string]any{}
		if len(paths) > 0 {
			out["file_path"] = paths[0]
			out["file_paths"] = paths
		}
		return ToolEdit, marshalCanonical(out, rawArgs)
	case "read", "view":
		out := map[string]any{}
		if p := firstString(args, "filePath", "file_path", "path"); p != "" {
			out["file_path"] = p
		}
		if v, ok := args["offset"]; ok {
			out["offset"] = v
		}
		if v, ok := args["limit"]; ok {
			out["limit"] = v
		}
		return ToolRead, marshalCanonical(out, rawArgs)
	case "grep":
		out := map[string]any{}
		if p := firstString(args, "pattern", "query"); p != "" {
			out["pattern"] = p
		}
		return ToolGrep, marshalCanonical(out, rawArgs)
	case "glob", "list":
		out := map[string]any{}
		if p := firstString(args, "pattern", "path"); p != "" {
			out["pattern"] = p
		}
		return ToolGlob, marshalCanonical(out, rawArgs)
	case "webfetch":
		out := map[string]any{}
		if u := firstString(args, "url", "URL"); u != "" {
			out["url"] = u
		}
		return "WebFetch", marshalCanonical(out, rawArgs)
	case "websearch":
		out := map[string]any{}
		if q := firstString(args, "query"); q != "" {
			out["query"] = q
		}
		return "WebSearch", marshalCanonical(out, rawArgs)
	case "skill":
		out := map[string]any{}
		if s := firstString(args, "name", "skill"); s != "" {
			out["skill"] = s
		}
		return "Skill", marshalCanonical(out, rawArgs)
	case "task", "agent":
		out := map[string]any{}
		if t := firstString(args, "subagent_type", "agent", "type"); t != "" {
			out["subagent_type"] = t
		}
		if d := firstString(args, "description", "prompt"); d != "" {
			out["description"] = d
		}
		if mod := firstString(args, "model"); mod != "" {
			out["model"] = mod
		}
		return ToolAgent, marshalCanonical(out, rawArgs)
	default:
		return rawTool, rawArgs
	}
}
