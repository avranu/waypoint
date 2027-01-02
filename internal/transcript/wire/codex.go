package wire

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"git.jmann.me/claude/waypoint/internal/harness"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

type codexTokenUsage struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
	TotalTokens           int64 `json:"total_tokens"`
}

func (u codexTokenUsage) empty() bool {
	return u.InputTokens == 0 && u.CachedInputTokens == 0 && u.OutputTokens == 0 && u.ReasoningOutputTokens == 0 && u.TotalTokens == 0
}

// codexOutputTokens computes billable output tokens including reasoning. In
// OpenAI Responses API / Codex rollouts, output_tokens already includes
// reasoning_output_tokens (total_tokens == input_tokens + output_tokens). Only
// add reasoning when total_tokens proves reasoning was excluded, or output is 0.
func codexOutputTokens(u codexTokenUsage) int64 {
	if u.OutputTokens == 0 && u.ReasoningOutputTokens > 0 {
		return u.ReasoningOutputTokens
	}
	if u.ReasoningOutputTokens > 0 && u.TotalTokens > 0 && u.TotalTokens == u.InputTokens+u.OutputTokens+u.ReasoningOutputTokens {
		return u.OutputTokens + u.ReasoningOutputTokens
	}
	return u.OutputTokens
}

type codexDecoder struct {
	opts         Options
	st           *Stats
	metaSent     bool
	fallbackSeq  int
	fallbackAt   *int64
	isSubagent   bool
	cwd          string
	model        string
	usageSeq     int
	prevTotal    codexTokenUsage
	hasPrevTotal bool
	callNonShell map[string]bool
}

func newCodexDecoder(opts Options, st *Stats) *codexDecoder {
	return &codexDecoder{
		opts:         opts,
		st:           st,
		isSubagent:   IsSubagentFile(opts.File, opts.Kind),
		callNonShell: map[string]bool{},
	}
}

type codexEnvelope struct {
	Type      string          `json:"type"`
	Timestamp string          `json:"timestamp"`
	Payload   json.RawMessage `json:"payload"`
}

type codexSessionMeta struct {
	ID              string          `json:"id"`
	Timestamp       string          `json:"timestamp"`
	Cwd             string          `json:"cwd"`
	Originator      string          `json:"originator"`
	CLIVersion      string          `json:"cli_version"`
	Source          json.RawMessage `json:"source"`
	ParentSessionID string          `json:"parent_session_id"`
	ParentID        string          `json:"parent_id"`
	ParentThreadID  string          `json:"parent_thread_id"`
	ForkedFromID    string          `json:"forked_from_id"`
	IsSubagent      bool            `json:"is_subagent"`
	Subagent        json.RawMessage `json:"subagent"`
	Git             *struct {
		Branch        string `json:"branch"`
		RepositoryURL string `json:"repository_url"`
	} `json:"git"`
}

type codexPayload struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Role      string          `json:"role"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Input     string          `json:"input"`
	Output    json.RawMessage `json:"output"`
	Content   json.RawMessage `json:"content"`
	Summary   json.RawMessage `json:"summary"`
	Text      string          `json:"text"`
	// turn_context / event_msg fields
	Cwd   string `json:"cwd"`
	Model string `json:"model"`
	Info  *struct {
		Model           string           `json:"model"`
		LastTokenUsage  *codexTokenUsage `json:"last_token_usage"`
		TotalTokenUsage *codexTokenUsage `json:"total_token_usage"`
	} `json:"info"`
}

var codexExitRE = lazyre.New(`^(?:Exit code:?|Process exited with code)\s+(-?\d+)\b`)

func (d *codexDecoder) feed(seq int, line []byte, emit func(Block) error) error {
	var env codexEnvelope
	if err := json.Unmarshal(line, &env); err != nil {
		d.st.Unknown["(unreadable)"]++
		return nil
	}
	ts := parseTS(env.Timestamp)
	thread := MainThread
	if d.isSubagent {
		thread = "subagent"
	}

	switch env.Type {
	case "session_meta":
		var sm codexSessionMeta
		if err := json.Unmarshal(env.Payload, &sm); err != nil {
			d.st.Ignored["undecoded/session_meta"]++
			return nil
		}
		if sm.Cwd != "" {
			d.cwd = sm.Cwd
		}
		canon := firstNonEmpty(sm.ID, CanonicalSession(HarnessCodex, d.opts.RawSession))
		parent := firstNonEmpty(sm.ParentSessionID, sm.ParentID, sm.ParentThreadID)
		isSub, subParent, subSrc := detectCodexSubagent(&sm)
		if parent == "" {
			parent = subParent
		}
		isFork := strings.TrimSpace(sm.ForkedFromID) != ""
		if isSub {
			d.isSubagent = true
			thread = "subagent"
		}
		var branch string
		if sm.Git != nil {
			branch = sm.Git.Branch
		}
		if d.metaSent {
			return nil
		}
		d.metaSent = true
		return emit(Block{
			Kind:           BlockSessionMeta,
			Harness:        HarnessCodex,
			Role:           RoleSystem,
			Seq:            seq,
			At:             ts,
			UID:            "codex-meta",
			Thread:         thread,
			Sidechain:      d.isSubagent,
			Cwd:            sm.Cwd,
			GitBranch:      branch,
			HarnessVersion: sm.CLIVersion,
			RawType:        "session_meta",
			Meta: &SessionMetaBlock{
				CanonicalSession: canon,
				RawSession:       d.opts.RawSession,
				ParentSession:    parent,
				IsSubagent:       d.isSubagent,
				IsFork:           isFork,
				SubagentSource:   subSrc,
				Cwd:              sm.Cwd,
				GitBranch:        branch,
				HarnessVersion:   sm.CLIVersion,
			},
		})

	case "turn_context":
		var pl codexPayload
		if json.Unmarshal(env.Payload, &pl) == nil {
			if pl.Cwd != "" {
				d.cwd = pl.Cwd
			}
			if pl.Model != "" {
				d.model = pl.Model
			}
		}
		d.st.Ignored["turn_context"]++
		return nil

	case "event_msg":
		var pl codexPayload
		if err := json.Unmarshal(env.Payload, &pl); err != nil {
			d.st.Ignored["undecoded/event_msg"]++
			return nil
		}
		if pl.Type == "token_count" && pl.Info != nil {
			if pl.Info.Model != "" {
				d.model = pl.Info.Model
			}
			// Codex frequently re-emits identical token_count events on UI or
			// rate-limit refreshes. Dedupe against cumulative total_token_usage
			// and derive deltas when only total_token_usage is present
			// (c12541, c12543, c12551).
			var u codexTokenUsage
			var have bool
			if pl.Info.TotalTokenUsage != nil && !pl.Info.TotalTokenUsage.empty() {
				cur := *pl.Info.TotalTokenUsage
				if d.hasPrevTotal && cur == d.prevTotal {
					d.st.Ignored["event_msg/token_count_dup"]++
					return nil
				}
				if pl.Info.LastTokenUsage != nil && !pl.Info.LastTokenUsage.empty() {
					u = *pl.Info.LastTokenUsage
				} else if d.hasPrevTotal && cur.InputTokens >= d.prevTotal.InputTokens && cur.OutputTokens >= d.prevTotal.OutputTokens {
					u = codexTokenUsage{
						InputTokens:           cur.InputTokens - d.prevTotal.InputTokens,
						CachedInputTokens:     max(cur.CachedInputTokens-d.prevTotal.CachedInputTokens, 0),
						OutputTokens:          cur.OutputTokens - d.prevTotal.OutputTokens,
						ReasoningOutputTokens: max(cur.ReasoningOutputTokens-d.prevTotal.ReasoningOutputTokens, 0),
						TotalTokens:           max(cur.TotalTokens-d.prevTotal.TotalTokens, 0),
					}
				} else {
					u = cur
				}
				d.prevTotal = cur
				d.hasPrevTotal = true
				have = !u.empty()
			} else if pl.Info.LastTokenUsage != nil && !pl.Info.LastTokenUsage.empty() {
				u = *pl.Info.LastTokenUsage
				d.prevTotal.InputTokens += u.InputTokens
				d.prevTotal.CachedInputTokens += u.CachedInputTokens
				d.prevTotal.OutputTokens += u.OutputTokens
				d.prevTotal.ReasoningOutputTokens += u.ReasoningOutputTokens
				d.prevTotal.TotalTokens += u.TotalTokens
				d.hasPrevTotal = true
				have = true
			}
			if !have {
				d.st.Ignored["event_msg/token_count"]++
				return nil
			}
			d.usageSeq++
			// Codex input_tokens already includes cached_input_tokens; subtract
			// cached tokens so Input holds fresh uncached input and Context
			// (Input + CacheRead + CacheWrite) never double-counts cached input
			// (c12540, c12542).
			cached := max(u.CachedInputTokens, 0)
			uncachedIn := max(u.InputTokens-cached, 0)
			outTok := codexOutputTokens(u)
			ub := &UsageBlock{
				Model:  d.model,
				Input:  ptr(uncachedIn),
				Output: ptr(outTok),
			}
			if cached > 0 {
				ub.CacheRead = ptr(cached)
			}
			if u.ReasoningOutputTokens > 0 {
				ub.Thinking = ptr(u.ReasoningOutputTokens)
			}
			if u.TotalTokens > 0 {
				ub.Total = ptr(u.TotalTokens)
			}
			return emit(Block{
				Kind:      BlockUsage,
				Harness:   HarnessCodex,
				Role:      RoleAssistant,
				Seq:       seq,
				At:        ts,
				UID:       fmt.Sprintf("codex-usage-%d", d.usageSeq),
				Thread:    thread,
				Sidechain: d.isSubagent,
				Model:     d.model,
				Cwd:       d.cwd,
				RawType:   "event_msg/token_count",
				Usage:     ub,
			})
		}
		d.st.Ignored["event_msg/"+pl.Type]++
		return nil

	case "response_item":
		if !d.metaSent && d.fallbackSeq == 0 {
			d.fallbackSeq = seq
			d.fallbackAt = ts
		}
		var pl codexPayload
		if err := json.Unmarshal(env.Payload, &pl); err != nil {
			d.st.Ignored["undecoded/response_item"]++
			return nil
		}
		switch pl.Type {
		case "message":
			txt := strings.TrimSpace(firstNonEmpty(extractCodexText(pl.Content), pl.Text))
			if txt == "" {
				return nil
			}
			uid := firstNonEmpty(pl.ID, fmt.Sprintf("codex-msg-%d", seq))
			switch strings.ToLower(strings.TrimSpace(pl.Role)) {
			case "user":
				if isCodexInjectedUserContext(txt) {
					return emit(Block{
						Kind:      BlockSystem,
						Harness:   HarnessCodex,
						Role:      RoleSystem,
						Seq:       seq,
						At:        ts,
						UID:       uid,
						Thread:    thread,
						Sidechain: d.isSubagent,
						Text:      txt,
						Cwd:       d.cwd,
						RawType:   "response_item/message/injected",
						System:    &SystemBlock{Subtype: "injected_context"},
					})
				}
				origin := "human"
				if d.isSubagent {
					origin = "subagent"
				}
				return emit(Block{
					Kind:       BlockUserProse,
					Harness:    HarnessCodex,
					Role:       RoleUser,
					Seq:        seq,
					At:         ts,
					UID:        uid,
					Thread:     thread,
					Sidechain:  d.isSubagent,
					Text:       txt,
					Cwd:        d.cwd,
					TurnOrigin: origin,
					RawType:    "response_item/message",
				})
			case "assistant":
				return emit(Block{
					Kind:      BlockAssistantProse,
					Harness:   HarnessCodex,
					Role:      RoleAssistant,
					Seq:       seq,
					At:        ts,
					UID:       uid,
					Thread:    thread,
					Sidechain: d.isSubagent,
					Text:      txt,
					Model:     d.model,
					Cwd:       d.cwd,
					RawType:   "response_item/message",
				})
			default:
				return emit(Block{
					Kind:    BlockSystem,
					Harness: HarnessCodex,
					Role:    RoleSystem,
					Seq:     seq,
					At:      ts,
					UID:     uid,
					Thread:  thread,
					Text:    txt,
					RawType: "response_item/message/" + pl.Role,
					System:  &SystemBlock{Subtype: pl.Role},
				})
			}

		case "reasoning":
			txt := strings.TrimSpace(firstNonEmpty(extractCodexText(pl.Content), extractCodexText(pl.Summary), pl.Text))
			if txt == "" {
				return nil
			}
			uid := firstNonEmpty(pl.ID, fmt.Sprintf("codex-reason-%d", seq))
			return emit(Block{
				Kind:      BlockThinking,
				Harness:   HarnessCodex,
				Role:      RoleAssistant,
				Seq:       seq,
				At:        ts,
				UID:       uid,
				Thread:    thread,
				Sidechain: d.isSubagent,
				Text:      txt,
				Model:     d.model,
				Cwd:       d.cwd,
				RawType:   "response_item/reasoning",
			})

		case "function_call", "custom_tool_call":
			callID := firstNonEmpty(pl.CallID, pl.ID, fmt.Sprintf("codex-tc-%d", seq))
			rawStr := strings.TrimSpace(firstNonEmpty(pl.Arguments, pl.Input))
			var rawArgs json.RawMessage
			if rawStr != "" {
				if json.Valid([]byte(rawStr)) {
					rawArgs = json.RawMessage(rawStr)
				} else if wrapped, err := json.Marshal(map[string]string{"input": rawStr}); err == nil {
					rawArgs = wrapped
				}
			}
			tb := NormalizeTool(HarnessCodex, callID, pl.Name, rawArgs, false)
			if callID != "" && tb.Name != harness.ToolBash && tb.Name != "PowerShell" {
				d.callNonShell[callID] = true
			}
			return emit(Block{
				Kind:      BlockToolUse,
				Harness:   HarnessCodex,
				Role:      RoleTool,
				Seq:       seq,
				At:        ts,
				UID:       callID,
				Thread:    thread,
				Sidechain: d.isSubagent,
				Model:     d.model,
				Cwd:       d.cwd,
				RawType:   "response_item/" + pl.Type,
				Tool:      tb,
			})

		case "function_call_output", "custom_tool_call_output":
			callID := firstNonEmpty(pl.CallID, pl.ID)
			uid := fmt.Sprintf("codex-res-%d", seq)
			if callID != "" {
				uid = callID + ":result"
			}
			rawOut := extractCodexOutput(pl.Output)
			exitCode, body, hasExit := parseCodexOutputExit(rawOut, !d.callNonShell[callID])
			outBytes := int64(len(body))
			res := &ToolResultBlock{
				ToolUseID:   callID,
				Output:      body,
				OutputBytes: &outBytes,
			}
			if hasExit {
				res.ExitCode = &exitCode
				isErr := exitCode != 0
				res.IsError = &isErr
				if isErr {
					res.Error = body
				}
			}
			return emit(Block{
				Kind:      BlockToolResult,
				Harness:   HarnessCodex,
				Role:      RoleTool,
				Seq:       seq,
				At:        ts,
				UID:       uid,
				Thread:    thread,
				Sidechain: d.isSubagent,
				Text:      body,
				Cwd:       d.cwd,
				RawType:   "response_item/" + pl.Type,
				Result:    res,
			})

		default:
			if txt := strings.TrimSpace(pl.Text); txt != "" {
				return emit(Block{
					Kind:      BlockAssistantProse,
					Harness:   HarnessCodex,
					Role:      RoleAssistant,
					Seq:       seq,
					At:        ts,
					UID:       fmt.Sprintf("codex-item-%d", seq),
					Thread:    thread,
					Sidechain: d.isSubagent,
					Text:      txt,
					RawType:   "response_item",
				})
			}
			d.st.Ignored["response_item/"+pl.Type]++
			return nil
		}

	default:
		if env.Type == "" {
			d.st.Unknown["(no type)"]++
		} else {
			d.st.Ignored[env.Type]++
		}
		return nil
	}
}

func (d *codexDecoder) finish(emit func(Block) error) error {
	if d.metaSent || d.fallbackSeq == 0 {
		return nil
	}
	d.metaSent = true
	thread := MainThread
	if d.isSubagent {
		thread = "subagent"
	}
	return emit(Block{
		Kind:      BlockSessionMeta,
		Harness:   HarnessCodex,
		Role:      RoleSystem,
		Seq:       d.fallbackSeq,
		At:        d.fallbackAt,
		UID:       "codex-meta",
		Thread:    thread,
		Sidechain: d.isSubagent,
		Cwd:       d.cwd,
		Meta: &SessionMetaBlock{
			CanonicalSession: CanonicalSession(HarnessCodex, d.opts.RawSession),
			RawSession:       d.opts.RawSession,
			IsSubagent:       d.isSubagent,
			Cwd:              d.cwd,
		},
	})
}

func codexSubagentValue(val any) (isSub bool, parent string) {
	switch v := val.(type) {
	case bool:
		return v, ""
	case float64:
		return v != 0, ""
	case string:
		s := strings.TrimSpace(v)
		if s != "" && !strings.EqualFold(s, "false") && !strings.EqualFold(s, "none") {
			return true, ""
		}
		return false, ""
	case map[string]any:
		if len(v) == 0 {
			return false, ""
		}
		p := firstNonEmpty(strField(v, "parent_thread_id"), strField(v, "parent_session_id"), strField(v, "parent_id"))
		if ts, ok := v["thread_spawn"].(map[string]any); ok && p == "" {
			p = firstNonEmpty(strField(ts, "parent_thread_id"), strField(ts, "parent_session_id"))
		}
		if p != "" {
			return true, p
		}
		for _, child := range v {
			if ok, cp := codexSubagentValue(child); ok {
				return true, cp
			}
		}
		return false, ""
	}
	return false, ""
}

func detectCodexSubagent(sm *codexSessionMeta) (isSub bool, parent, source string) {
	if sm.IsSubagent {
		return true, firstNonEmpty(sm.ParentSessionID, sm.ParentID, sm.ParentThreadID), "codex_session_meta"
	}
	if sm.ParentSessionID != "" || sm.ParentID != "" || sm.ParentThreadID != "" {
		return true, firstNonEmpty(sm.ParentSessionID, sm.ParentID, sm.ParentThreadID), "codex_session_meta"
	}
	if rawSub := bytes.TrimSpace(sm.Subagent); len(rawSub) > 0 && string(rawSub) != "null" {
		var val any
		if json.Unmarshal(rawSub, &val) == nil {
			if ok, p := codexSubagentValue(val); ok {
				return true, p, "codex_session_meta"
			}
		}
	}
	rawSrc := bytes.TrimSpace(sm.Source)
	if len(rawSrc) == 0 {
		return false, "", ""
	}
	var srcStr string
	if json.Unmarshal(rawSrc, &srcStr) == nil {
		if strings.Contains(strings.ToLower(srcStr), "subagent") {
			return true, "", "codex_session_meta"
		}
		return false, "", ""
	}
	var srcObj map[string]any
	if json.Unmarshal(rawSrc, &srcObj) == nil {
		if sub, ok := srcObj["subagent"]; ok && sub != nil {
			if matched, p := codexSubagentValue(sub); matched {
				return true, p, "codex_session_meta"
			}
		}
	}
	return false, "", ""
}

func extractCodexText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var arr []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &arr) == nil {
		var parts []string
		for _, item := range arr {
			if t := strings.TrimSpace(item.Text); t != "" {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func isCodexInjectedUserContext(txt string) bool {
	low := strings.ToLower(strings.TrimSpace(txt))
	for _, pref := range []string{
		"<environment_context>",
		"<user_instructions>",
		"<permissions instructions>",
		"<instructions>",
		"# agents.md instructions for ",
		"<developer_instructions>",
		"<collaboration_mode>",
		"<turn_aborted>",
	} {
		if strings.HasPrefix(low, pref) {
			return true
		}
	}
	return false
}

func extractCodexOutput(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
		return ""
	}
	if raw[0] == '[' {
		if txt := extractCodexText(raw); txt != "" {
			return txt
		}
		return string(raw)
	}
	return string(raw)
}

func parseCodexOutputExit(out string, parseShellHeaders bool) (code int64, body string, ok bool) {
	trimmed := strings.TrimSpace(out)
	// Always decode Codex's structured JSON wrapper {"output":...,"metadata":{"exit_code":N}}
	// regardless of tool type (e.g. apply_patch -> Edit; c12554).
	if strings.HasPrefix(trimmed, "{") {
		var js struct {
			Output   string `json:"output"`
			Metadata *struct {
				ExitCode *int64 `json:"exit_code"`
			} `json:"metadata"`
		}
		if json.Unmarshal([]byte(trimmed), &js) == nil && js.Metadata != nil && js.Metadata.ExitCode != nil {
			return *js.Metadata.ExitCode, js.Output, true
		}
	}
	if !parseShellHeaders {
		return 0, out, false
	}
	// Check anchored start of output first (e.g. "Exit code: 1\n...").
	if m := codexExitRE.FindStringSubmatch(trimmed); len(m) == 2 {
		if c, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			return c, out, true
		}
	}
	// For Codex's multi-line header preamble ("Chunk ID: ...\nWall time: ...\n
	// Process exited with code N\nOutput:\n..."), ONLY inspect lines before
	// "\nOutput:" when every preamble line is a known Codex header line —
	// never scan command stdout/diffs for "Exit code: 1".
	if header, _, hasOut := strings.Cut(trimmed, "\nOutput:"); hasOut {
		lines := strings.Split(header, "\n")
		var foundCode *int64
		for _, rawLine := range lines {
			line := strings.TrimSpace(rawLine)
			if line == "" {
				continue
			}
			if !isCodexOutputHeaderLine(line) {
				return 0, out, false
			}
			if foundCode == nil {
				if m := codexExitRE.FindStringSubmatch(line); len(m) == 2 {
					if c, err := strconv.ParseInt(m[1], 10, 64); err == nil {
						foundCode = &c
					}
				}
			}
		}
		if foundCode != nil {
			return *foundCode, out, true
		}
	}
	return 0, out, false
}

func isCodexOutputHeaderLine(line string) bool {
	for _, pref := range []string{
		"Chunk ID:",
		"Wall time:",
		"Exit code",
		"Process exited with code",
		"Original token count:",
		"Total output lines:",
	} {
		if strings.HasPrefix(line, pref) {
			return true
		}
	}
	return false
}
