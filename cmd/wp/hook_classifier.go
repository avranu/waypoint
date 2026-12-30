package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"git.jmann.me/claude/waypoint/internal/harness"
)

const (
	permissionClassifierTimeout        = 45 * time.Second
	permissionClassifierTotalTimeout   = 100 * time.Second
	permissionClassifierMaxConcurrency = 4
)

type classifierToolCall struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

type classifierPayload struct {
	ConversationID        string             `json:"conversationId"`
	Cwd                   string             `json:"cwd"`
	WorkspacePaths        []string           `json:"workspacePaths"`
	ArtifactDirectoryPath string             `json:"artifactDirectoryPath"`
	HookEventName         string             `json:"hookEventName"`
	ToolCall              classifierCallWire `json:"toolCall"`
}

type classifierCallWire struct {
	ID   string         `json:"id"`
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

type classifierReply struct {
	Decision           string `json:"decision"`
	Reason             string `json:"reason"`
	HookSpecificOutput *struct {
		PermissionDecision       string `json:"permissionDecision"`
		PermissionDecisionReason string `json:"permissionDecisionReason"`
	} `json:"hookSpecificOutput"`
}

// normalized converts either Antigravity-wire top-level decisions or Claude
// Code hookSpecificOutput decisions into our internal tri-state vocabulary
// ("deny", "auto_approve", or pass-through/ask).
//
// Per Antigravity's PreToolUse contract (internal/harness/antigravity.go),
// top-level "allow" means pass-through/defer to default user confirmation,
// whereas only explicit "auto_approve" skips confirmation. By contrast, Claude
// Code's hookSpecificOutput.permissionDecision uses "allow" to auto-approve.
func (r classifierReply) normalized() (decision, reason string) {
	if r.Decision != "" {
		return r.Decision, r.Reason
	}
	if r.HookSpecificOutput != nil {
		switch r.HookSpecificOutput.PermissionDecision {
		case "allow":
			return "auto_approve", r.HookSpecificOutput.PermissionDecisionReason
		case "deny":
			return "deny", r.HookSpecificOutput.PermissionDecisionReason
		default:
			return r.HookSpecificOutput.PermissionDecision, r.HookSpecificOutput.PermissionDecisionReason
		}
	}
	return "", ""
}

// classifierExecFn executes the user's permission classifier script with
// Antigravity-wire JSON on stdin and returns its parsed JSON decision.
// Swapped in tests when needed; defaults to invoking python3 directly.
var classifierExecFn = runPermissionClassifierScript

// resolvePermissionClassifier returns the path to the user's configured
// permission classifier script (pre_tool_guard.py), or "" when disabled or
// absent. Setting WP_PERMISSION_CLASSIFIER="" explicitly disables the bridge;
// setting it to a non-empty path returns that path directly so a missing or
// broken configured script fails safe to "ask".
func resolvePermissionClassifier() string {
	if fromEnv, set := os.LookupEnv("WP_PERMISSION_CLASSIFIER"); set {
		return strings.TrimSpace(fromEnv)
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

func runPermissionClassifierScript(ctx context.Context, scriptPath string, payload []byte) (classifierReply, bool) {
	ctx, cancel := context.WithTimeout(ctx, permissionClassifierTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", scriptPath) // #nosec G204 -- user's configured local permission classifier script
	cmd.Stdin = bytes.NewReader(payload)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return classifierReply{}, false
	}
	raw := strings.TrimSpace(stdout.String())
	if raw == "" {
		return classifierReply{}, false
	}
	var rep classifierReply
	if err := json.Unmarshal([]byte(raw), &rep); err == nil {
		return rep, true
	}
	line := strings.TrimSpace(strings.SplitN(raw, "\n", 2)[0])
	if line == "" || line == raw {
		return classifierReply{}, false
	}
	if err := json.Unmarshal([]byte(line), &rep); err != nil {
		return classifierReply{}, false
	}
	return rep, true
}

// canonicalClassifierCalls translates a canonical harness.Event into one or
// more Antigravity-wire toolCall payloads for the user's permission classifier.
//
// Invariant: NEVER fabricate missing required tool arguments (path, command,
// write body, edit replacement/patch, query, url, prompt). Whenever a required
// argument cannot be extracted cleanly (e.g. an OpenCode cache-miss write/edit
// whose body is unavailable, a malformed edit entry, or an unknown/MCP tool),
// return nil so callers fail safe to "ask" rather than asking the classifier
// to approve an empty or partial payload.
func canonicalClassifierCalls(ev harness.Event) []classifierToolCall {
	var m map[string]any
	if len(ev.ToolInput) > 0 {
		_ = json.Unmarshal(ev.ToolInput, &m)
	}
	if m == nil {
		m = map[string]any{}
	}
	var rawMap map[string]any
	if len(ev.RawToolInput) > 0 {
		_ = json.Unmarshal(ev.RawToolInput, &rawMap)
	}
	str := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
				return v
			}
		}
		for _, k := range keys {
			if v, ok := rawMap[k].(string); ok && strings.TrimSpace(v) != "" {
				return v
			}
		}
		return ""
	}
	// lookupString returns (value, found) even when the value is an explicit
	// empty string in the wire payload, distinguishing "explicitly empty" from
	// "absent/unavailable".
	lookupString := func(keys ...string) (string, bool) {
		for _, k := range keys {
			if v, ok := m[k].(string); ok {
				return v, true
			}
		}
		for _, k := range keys {
			if v, ok := rawMap[k].(string); ok {
				return v, true
			}
		}
		return "", false
	}
	strSliceFrom := func(src map[string]any, keys ...string) []string {
		for _, key := range keys {
			raw, ok := src[key].([]any)
			if !ok {
				continue
			}
			var out []string
			for _, item := range raw {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					out = append(out, s)
				}
			}
			if len(out) > 0 {
				return out
			}
		}
		return nil
	}
	strSlice := func(keys ...string) []string {
		if out := strSliceFrom(m, keys...); len(out) > 0 {
			return out
		}
		return strSliceFrom(rawMap, keys...)
	}
	nonEmptyResources := func() []string {
		var out []string
		for _, r := range ev.PermissionResources {
			if s := strings.TrimSpace(r); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	filePaths := func() []string {
		paths := strSlice("file_paths", "paths", "files")
		if len(paths) == 0 {
			if p := str("file_path", "filePath", "notebook_path", "NotebookPath", "path", "AbsolutePath", "TargetFile"); p != "" {
				paths = []string{p}
			}
		}
		if len(paths) == 0 && !ev.FromCache {
			paths = nonEmptyResources()
		}
		return paths
	}

	switch ev.ToolName {
	case harness.ToolBash:
		cwd := str("cwd", "workdir", "directory", "working_directory")
		cmds := strSlice("commands")
		if len(cmds) == 0 {
			if cmd := str("command", "cmd"); cmd != "" {
				cmds = []string{cmd}
			} else if !ev.FromCache {
				cmds = nonEmptyResources()
			}
		}
		if len(cmds) == 0 {
			return nil
		}
		calls := make([]classifierToolCall, 0, len(cmds))
		for _, cmd := range cmds {
			args := map[string]any{"CommandLine": cmd}
			if cwd != "" {
				args["Cwd"] = cwd
			}
			calls = append(calls, classifierToolCall{
				Name: "run_command",
				Args: args,
			})
		}
		return calls

	case harness.ToolRead:
		paths := filePaths()
		if len(paths) == 0 {
			return nil
		}
		calls := make([]classifierToolCall, 0, len(paths))
		for _, p := range paths {
			calls = append(calls, classifierToolCall{
				Name: "read_file",
				Args: map[string]any{"Path": p, "AbsolutePath": p},
			})
		}
		return calls

	case harness.ToolWrite:
		paths := filePaths()
		if len(paths) == 0 {
			return nil
		}
		// Require the actual write body to be present so a content-inspecting
		// classifier is never asked to approve a cache-miss write whose body
		// was not forwarded.
		content, hasContent := lookupString("content", "Content", "CodeContent", "text")
		if !hasContent {
			return nil
		}
		calls := make([]classifierToolCall, 0, len(paths))
		for _, p := range paths {
			calls = append(calls, classifierToolCall{
				Name: "write_to_file",
				Args: map[string]any{"Path": p, "TargetFile": p, "Content": content},
			})
		}
		return calls

	case harness.ToolEdit, harness.ToolMultiEdit, harness.ToolNotebookEdit:
		lookupMapString := func(src map[string]any, keys ...string) (string, bool) {
			for _, k := range keys {
				if v, ok := src[k].(string); ok {
					return v, true
				}
			}
			return "", false
		}
		nonEmptyMapString := func(src map[string]any, keys ...string) string {
			for _, k := range keys {
				if v, ok := src[k].(string); ok && strings.TrimSpace(v) != "" {
					return v
				}
			}
			return ""
		}
		var rawEdits []any
		for _, src := range []map[string]any{m, rawMap} {
			if src == nil {
				continue
			}
			for _, k := range []string{"edits", "Edits", "ReplacementChunks"} {
				if list, ok := src[k].([]any); ok && len(list) > 0 {
					rawEdits = list
					break
				}
			}
			if len(rawEdits) > 0 {
				break
			}
		}
		if len(rawEdits) > 0 {
			topPath := str("file_path", "filePath", "notebook_path", "NotebookPath", "path", "TargetFile")
			calls := make([]classifierToolCall, 0, len(rawEdits))
			for _, item := range rawEdits {
				em, ok := item.(map[string]any)
				if !ok {
					return nil
				}
				p := nonEmptyMapString(em, "file_path", "filePath", "path", "TargetFile")
				if p == "" {
					p = topPath
				}
				if p == "" {
					return nil
				}
				args := map[string]any{"Path": p, "TargetFile": p}
				if patchText := nonEmptyMapString(em, "patch", "patchText"); patchText != "" {
					args["ReplacementContent"] = patchText
				} else {
					oldStr, hasOld := lookupMapString(em, "old_string", "oldString", "TargetContent", "Target")
					newStr, hasNew := lookupMapString(em, "new_string", "newString", "ReplacementContent", "Replacement")
					if !hasNew {
						return nil
					}
					if hasOld {
						args["TargetContent"] = oldStr
					}
					args["ReplacementContent"] = newStr
				}
				calls = append(calls, classifierToolCall{
					Name: "replace_file_content",
					Args: args,
				})
			}
			return calls
		}

		paths := filePaths()
		if len(paths) == 0 {
			return nil
		}
		patchText := str("patch", "patchText")
		oldStr, hasOld := lookupString("old_string", "oldString", "TargetContent", "Target")
		newStr, hasNew := lookupString("new_string", "newString", "ReplacementContent", "Replacement", "new_source", "newSource")
		if !hasNew && ev.ToolName == harness.ToolNotebookEdit {
			newStr, hasNew = lookupString("content", "Content")
		}
		isNotebookDelete := ev.ToolName == harness.ToolNotebookEdit && strings.EqualFold(str("edit_mode", "editMode"), "delete")
		// Require actual change content (diff, replacement text including explicit
		// empty deletion with new_string, or notebook delete mode) so cache-miss
		// or contentless edits fail safe to "ask".
		if patchText == "" && !hasNew && !isNotebookDelete {
			return nil
		}
		calls := make([]classifierToolCall, 0, len(paths))
		for _, p := range paths {
			args := map[string]any{"Path": p, "TargetFile": p}
			if patchText != "" {
				args["ReplacementContent"] = patchText
			} else {
				if hasOld {
					args["TargetContent"] = oldStr
				}
				if hasNew {
					args["ReplacementContent"] = newStr
				} else if isNotebookDelete {
					args["ReplacementContent"] = ""
				}
			}
			calls = append(calls, classifierToolCall{
				Name: "replace_file_content",
				Args: args,
			})
		}
		return calls

	case harness.ToolGrep:
		searchPath := str("path", "file_path", "search_path", "dir_path", "directory")
		if searchPath == "" {
			searchPath = strings.TrimSpace(ev.Cwd)
		}
		q := str("pattern", "query", "Query")
		if q == "" || searchPath == "" {
			return nil
		}
		return []classifierToolCall{{
			Name: "grep_search",
			Args: map[string]any{"Pattern": q, "Query": q, "SearchPath": searchPath},
		}}

	case harness.ToolGlob:
		searchDir := str("path", "dir_path", "directory", "search_directory")
		if searchDir == "" {
			searchDir = strings.TrimSpace(ev.Cwd)
		}
		pat := str("pattern", "Pattern", "glob")
		if pat == "" || searchDir == "" {
			return nil
		}
		return []classifierToolCall{{
			Name: "find_by_name",
			Args: map[string]any{"Pattern": pat, "SearchDirectory": searchDir},
		}}

	case harness.ToolAgent, harness.ToolTask:
		var prompts []string
		if p := str("prompt", "message", "task"); p != "" {
			prompts = []string{p}
		} else if !ev.FromCache {
			prompts = nonEmptyResources()
		}
		if len(prompts) == 0 {
			return nil
		}
		calls := make([]classifierToolCall, 0, len(prompts))
		for _, p := range prompts {
			calls = append(calls, classifierToolCall{
				Name: "invoke_subagent",
				Args: map[string]any{"Prompt": p},
			})
		}
		return calls

	case harness.ToolAskUserQuestion:
		return []classifierToolCall{{
			Name: "ask_question",
			Args: map[string]any{},
		}}

	case harness.ToolWebFetch:
		var urls []string
		if u := str("url", "Url"); u != "" {
			urls = []string{u}
		} else if !ev.FromCache {
			urls = nonEmptyResources()
		}
		if len(urls) == 0 {
			return nil
		}
		calls := make([]classifierToolCall, 0, len(urls))
		for _, u := range urls {
			calls = append(calls, classifierToolCall{
				Name: "read_url_content",
				Args: map[string]any{"Url": u},
			})
		}
		return calls

	case harness.ToolWebSearch:
		var queries []string
		if q := str("query", "Query"); q != "" {
			queries = []string{q}
		} else if !ev.FromCache {
			queries = nonEmptyResources()
		}
		if len(queries) == 0 {
			return nil
		}
		calls := make([]classifierToolCall, 0, len(queries))
		for _, q := range queries {
			calls = append(calls, classifierToolCall{
				Name: "search_web",
				Args: map[string]any{"Query": q},
			})
		}
		return calls

	default:
		// Unrecognized or untranslated tool (including cache-miss "" and
		// foreign/MCP tools without an Antigravity-wire mapping): fail safe
		// so callers prompt the user rather than asking an Antigravity-wire
		// classifier to interpret an unknown tool name or raw/empty args.
		return nil
	}
}

// evalPermissionClassifier runs the configured classifier across every call in
// calls (concurrently up to permissionClassifierMaxConcurrency within an
// overall deadline). It returns (decision, reason, failed):
//   - ("deny", reason, false): any target denied (cancels remaining workers immediately)
//   - ("auto_approve", "", false): every target explicitly auto_approved
//   - ("allow", "", false): every target returned auto_approve or pass-through "allow"
//   - ("ask", "", true): transport failure, timeout, invalid output, empty calls, or empty scriptPath
//   - ("ask", "", false): any target returned explicit "ask" or empty decision
func evalPermissionClassifier(ctx context.Context, scriptPath, conversationID, cwd, callID string, calls []classifierToolCall) (decision, reason string, failed bool) {
	if strings.TrimSpace(scriptPath) == "" || len(calls) == 0 {
		return "ask", "", true
	}
	workspaces := []string{}
	if strings.TrimSpace(cwd) != "" {
		workspaces = []string{cwd}
	}
	evalCtx, cancel := context.WithTimeout(ctx, permissionClassifierTotalTimeout)
	defer cancel()

	evalOne := func(tc classifierToolCall) (string, string, bool) {
		b, err := json.Marshal(classifierPayload{
			ConversationID:        conversationID,
			Cwd:                   cwd,
			WorkspacePaths:        workspaces,
			ArtifactDirectoryPath: "",
			HookEventName:         harness.EventPreToolUse,
			ToolCall: classifierCallWire{
				ID:   callID,
				Name: tc.Name,
				Args: tc.Args,
			},
		})
		if err != nil {
			return "ask", "", true
		}
		rep, ok := classifierExecFn(evalCtx, scriptPath, b)
		if !ok {
			return "ask", "", true
		}
		dec, rsn := rep.normalized()
		switch dec {
		case "deny":
			rsn = strings.TrimSpace(rsn)
			if rsn == "" {
				rsn = "Blocked by safety classifier."
			}
			return "deny", rsn, false
		case "auto_approve":
			return "auto_approve", "", false
		case "allow":
			// Antigravity top-level "allow" means pass-through / defer to harness default.
			return "allow", "", false
		case "ask", "":
			// Explicit "ask" or empty decision must never silently become allow.
			return "ask", "", false
		default:
			return "ask", "", true
		}
	}

	if len(calls) == 1 {
		return evalOne(calls[0])
	}

	type targetResult struct {
		decision string
		reason   string
		failed   bool
	}
	results := make([]targetResult, len(calls))
	sem := make(chan struct{}, permissionClassifierMaxConcurrency)
	var wg sync.WaitGroup
	for i, tc := range calls {
		wg.Add(1)
		go func(idx int, call classifierToolCall) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-evalCtx.Done():
				results[idx] = targetResult{decision: "ask", failed: true}
				return
			}
			dec, rsn, fail := evalOne(call)
			results[idx] = targetResult{decision: dec, reason: rsn, failed: fail}
			if dec == "deny" {
				cancel()
			}
		}(i, tc)
	}
	wg.Wait()

	allApproved := true
	allAllowed := true
	anyFailed := false
	for _, r := range results {
		if r.decision == "deny" {
			return "deny", r.reason, false
		}
		if r.decision != "auto_approve" {
			allApproved = false
		}
		if r.decision != "auto_approve" && r.decision != "allow" {
			allAllowed = false
		}
		if r.failed {
			anyFailed = true
		}
	}
	if allApproved {
		return "auto_approve", "", false
	}
	if allAllowed && !anyFailed {
		return "allow", "", false
	}
	return "ask", "", anyFailed
}
