package wire

import (
	"encoding/json"
	"fmt"
	"strings"

	"git.jmann.me/claude/waypoint/internal/harness"
)

type agyPendingStep struct {
	stepIndex       int
	seq             int
	at              *int64
	model           string
	thinking        string
	response        string
	inputTokens     int64
	cacheReadTokens int64
	outputTokens    int64
	thinkingTokens  int64
	totalTokens     int64
	hasUsage        bool
}

type agyDecoder struct {
	opts      Options
	st        *Stats
	metaSent  bool
	stepCalls map[int]int // step_index -> number of tool_calls already emitted
	pending   *agyPendingStep
	activeCmd string // most recent Antigravity shell call ID awaiting COMMAND_STATUS
	lastAt    *int64
}

func newAntigravityDecoder(opts Options, st *Stats) *agyDecoder {
	return &agyDecoder{
		opts:      opts,
		st:        st,
		stepCalls: map[int]int{},
	}
}

type agyLine struct {
	StepIndex       *int   `json:"step_index"`
	Step            *int   `json:"step"`
	Source          string `json:"source"`
	Type            string `json:"type"`
	Role            string `json:"role"`
	Status          string `json:"status"`
	CreatedAt       string `json:"created_at"`
	Timestamp       string `json:"timestamp"`
	Model           string `json:"model"`
	Thinking        string `json:"thinking"`
	Response        string `json:"response"`
	Content         string `json:"content"`
	Text            string `json:"text"`
	Output          string `json:"output"`
	Error           string `json:"error"`
	ExitCode        *int64 `json:"exit_code"`
	InputTokens     int64  `json:"input_tokens"`
	CacheReadTokens int64  `json:"cache_read_tokens"`
	OutputTokens    int64  `json:"output_tokens"`
	ThinkingTokens  int64  `json:"thinking_tokens"`
	TotalTokens     int64  `json:"total_tokens"`
	ToolCalls       []struct {
		Name string         `json:"name"`
		Args map[string]any `json:"args"`
	} `json:"tool_calls"`
}

func agyOutputTokens(in, cacheRead, out, thinking, total int64) int64 {
	if thinking > 0 && total > 0 && total != in+out+thinking && total != in+cacheRead+out+thinking &&
		(total == in+out || total == in+cacheRead+out) {
		return out
	}
	return out + thinking
}

func (d *agyDecoder) flushPending(emit func(Block) error) error {
	p := d.pending
	if p == nil {
		return nil
	}
	d.pending = nil
	sidechain := IsSubagentFile(d.opts.File, d.opts.Kind)
	thread := MainThread
	if sidechain {
		thread = "subagent"
	}
	if txt := strings.TrimSpace(p.thinking); txt != "" {
		if err := emit(Block{
			Kind:      BlockThinking,
			Harness:   HarnessAntigravity,
			Role:      RoleAssistant,
			Seq:       p.seq,
			At:        p.at,
			UID:       fmt.Sprintf("agy-step-%d-think", p.stepIndex),
			Thread:    thread,
			Sidechain: sidechain,
			Text:      txt,
			Model:     p.model,
			RawType:   "PLANNER_RESPONSE",
		}); err != nil {
			return err
		}
	}
	if resp := strings.TrimSpace(p.response); resp != "" && resp != strings.TrimSpace(p.thinking) {
		if err := emit(Block{
			Kind:      BlockAssistantProse,
			Harness:   HarnessAntigravity,
			Role:      RoleAssistant,
			Seq:       p.seq,
			At:        p.at,
			UID:       fmt.Sprintf("agy-step-%d-resp", p.stepIndex),
			Thread:    thread,
			Sidechain: sidechain,
			Text:      resp,
			Model:     p.model,
			RawType:   "PLANNER_RESPONSE",
		}); err != nil {
			return err
		}
	}
	if p.hasUsage {
		stepIdx := p.stepIndex
		outTok := agyOutputTokens(p.inputTokens, p.cacheReadTokens, p.outputTokens, p.thinkingTokens, p.totalTokens)
		u := &UsageBlock{
			Model:     p.model,
			Input:     ptr(p.inputTokens),
			Output:    ptr(outTok),
			CacheRead: ptr(p.cacheReadTokens),
			StepIndex: &stepIdx,
		}
		if p.thinkingTokens > 0 {
			u.Thinking = ptr(p.thinkingTokens)
		}
		if p.totalTokens > 0 {
			u.Total = ptr(p.totalTokens)
		}
		if err := emit(Block{
			Kind:      BlockUsage,
			Harness:   HarnessAntigravity,
			Role:      RoleAssistant,
			Seq:       p.seq,
			At:        p.at,
			UID:       fmt.Sprintf("agy-step-%d", p.stepIndex),
			Thread:    thread,
			Sidechain: sidechain,
			MessageID: fmt.Sprintf("agy-step-%d", p.stepIndex),
			Model:     p.model,
			RawType:   "PLANNER_RESPONSE",
			Usage:     u,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (d *agyDecoder) feed(seq int, line []byte, emit func(Block) error) error {
	var l agyLine
	if err := json.Unmarshal(line, &l); err != nil {
		d.st.Unknown["(unreadable)"]++
		return nil
	}
	ts := parseTS(firstNonEmpty(l.CreatedAt, l.Timestamp))
	if ts != nil {
		d.lastAt = ts
	} else {
		ts = d.lastAt
	}
	sidechain := IsSubagentFile(d.opts.File, d.opts.Kind)
	thread := MainThread
	if sidechain {
		thread = "subagent"
	}

	if !d.metaSent {
		d.metaSent = true
		subSrc := ""
		if sidechain {
			subSrc = "antigravity_subagent"
		}
		if err := emit(Block{
			Kind:      BlockSessionMeta,
			Harness:   HarnessAntigravity,
			Role:      RoleSystem,
			Seq:       seq,
			At:        ts,
			UID:       "agy-meta",
			Thread:    thread,
			Sidechain: sidechain,
			Meta: &SessionMetaBlock{
				CanonicalSession: CanonicalSession(HarnessAntigravity, d.opts.RawSession),
				RawSession:       d.opts.RawSession,
				IsSubagent:       sidechain,
				SubagentSource:   subSrc,
			},
		}); err != nil {
			return err
		}
	}

	stepIndex := seq
	if l.StepIndex != nil {
		stepIndex = *l.StepIndex
	} else if l.Step != nil {
		stepIndex = *l.Step
	}

	// When step_index advances away from the pending PLANNER_RESPONSE step,
	// settle the previous step via last-record-wins.
	if d.pending != nil && (l.Type != "PLANNER_RESPONSE" || d.pending.stepIndex != stepIndex) {
		if err := d.flushPending(emit); err != nil {
			return err
		}
	}

	switch {
	case l.Type == "PLANNER_RESPONSE":
		// Emit only incremental delta tool calls (>= prevCount for this step_index).
		prevCount := d.stepCalls[stepIndex]
		if len(l.ToolCalls) > prevCount {
			for i := prevCount; i < len(l.ToolCalls); i++ {
				tc := l.ToolCalls[i]
				if tc.Name == "" {
					continue
				}
				rawArgs, _ := json.Marshal(tc.Args)
				callID := fmt.Sprintf("agy-step-%d-tc-%d", stepIndex, i)
				tb := NormalizeTool(HarnessAntigravity, callID, tc.Name, rawArgs, false)
				if err := emit(Block{
					Kind:      BlockToolUse,
					Harness:   HarnessAntigravity,
					Role:      RoleTool,
					Seq:       seq,
					At:        ts,
					UID:       callID,
					Thread:    thread,
					Sidechain: sidechain,
					MessageID: fmt.Sprintf("agy-step-%d", stepIndex),
					Model:     l.Model,
					RawType:   "PLANNER_RESPONSE",
					Tool:      tb,
				}); err != nil {
					return err
				}
				if tb.Name == harness.ToolBash && !agyCommandInput(tc.Name, tc.Args) {
					d.activeCmd = callID
				}
			}
			d.stepCalls[stepIndex] = len(l.ToolCalls)
		}

		// Update pending last-record-wins state for thinking/response/usage.
		p := d.pending
		if p == nil || p.stepIndex != stepIndex {
			p = &agyPendingStep{stepIndex: stepIndex}
			d.pending = p
		}
		p.seq = seq
		if ts != nil {
			p.at = ts
		}
		if l.Model != "" {
			p.model = l.Model
		}
		if strings.TrimSpace(l.Thinking) != "" {
			p.thinking = l.Thinking
		}
		if resp := firstNonEmpty(l.Response, l.Text); strings.TrimSpace(resp) != "" {
			p.response = resp
		}
		if l.Model != "" || l.InputTokens+l.OutputTokens+l.ThinkingTokens+l.CacheReadTokens+l.TotalTokens > 0 {
			p.hasUsage = true
			p.inputTokens = l.InputTokens
			p.cacheReadTokens = l.CacheReadTokens
			p.outputTokens = l.OutputTokens
			p.thinkingTokens = l.ThinkingTokens
			p.totalTokens = l.TotalTokens
		}
		return nil

	case l.Type == "USER_INPUT" || (l.Type == "" && strings.EqualFold(l.Role, "user")):
		txt := firstNonEmpty(l.Content, l.Text)
		if strings.TrimSpace(txt) == "" {
			d.st.Ignored["USER_INPUT/(empty)"]++
			return nil
		}
		return emit(Block{
			Kind:       BlockUserProse,
			Harness:    HarnessAntigravity,
			Role:       RoleUser,
			Seq:        seq,
			At:         ts,
			UID:        fmt.Sprintf("agy-step-%d-user", stepIndex),
			Thread:     thread,
			Sidechain:  sidechain,
			Text:       txt,
			TurnOrigin: "human",
			RawType:    firstNonEmpty(l.Type, "user"),
		})

	case l.Type == "COMMAND_STATUS":
		outText := strings.TrimSpace(firstNonEmpty(l.Error, l.Output))
		st := strings.ToUpper(strings.TrimSpace(l.Status))
		terminal := st == "DONE" || st == "ERROR" || st == "FAILED" || st == "CANCELLED" || st == "COMPLETED" || l.ExitCode != nil || l.Error != ""
		if !terminal {
			d.st.Ignored["COMMAND_STATUS/running"]++
			return nil
		}
		isErr := st == "ERROR" || st == "FAILED" || l.Error != "" || (l.ExitCode != nil && *l.ExitCode != 0)
		toolID := d.activeCmd
		d.activeCmd = ""
		outBytes := int64(len(outText))
		res := &ToolResultBlock{
			ToolUseID:   toolID,
			Output:      outText,
			OutputBytes: &outBytes,
			IsError:     &isErr,
			Error:       l.Error,
			ExitCode:    l.ExitCode,
			Status:      st,
		}
		uid := fmt.Sprintf("agy-step-%d-cmd", stepIndex)
		if toolID != "" {
			uid = toolID + ":result"
		}
		return emit(Block{
			Kind:      BlockToolResult,
			Harness:   HarnessAntigravity,
			Role:      RoleTool,
			Seq:       seq,
			At:        ts,
			UID:       uid,
			Thread:    thread,
			Sidechain: sidechain,
			Text:      outText,
			RawType:   "COMMAND_STATUS",
			Result:    res,
		})

	case l.Type == "" && strings.EqualFold(l.Role, "assistant"):
		txt := firstNonEmpty(l.Response, l.Text, l.Content)
		if strings.TrimSpace(txt) == "" {
			return nil
		}
		return emit(Block{
			Kind:      BlockAssistantProse,
			Harness:   HarnessAntigravity,
			Role:      RoleAssistant,
			Seq:       seq,
			At:        ts,
			UID:       fmt.Sprintf("agy-step-%d-resp", stepIndex),
			Thread:    thread,
			Sidechain: sidechain,
			Text:      txt,
			Model:     l.Model,
			RawType:   "assistant",
		})

	case l.Type == "SYSTEM_MESSAGE" || l.Type == "EPHEMERAL_MESSAGE" || l.Type == "CHECKPOINT" || l.Type == "CONVERSATION_HISTORY" || l.Type == "GENERIC" || l.Type == "ERROR_MESSAGE":
		d.st.Ignored[l.Type]++
		return emit(Block{
			Kind:    BlockSystem,
			Harness: HarnessAntigravity,
			Role:    RoleSystem,
			Seq:     seq,
			At:      ts,
			UID:     fmt.Sprintf("agy-step-%d-sys", stepIndex),
			Thread:  thread,
			Text:    firstNonEmpty(l.Content, l.Text, l.Error),
			RawType: l.Type,
			System:  &SystemBlock{Subtype: strings.ToLower(l.Type)},
		})

	default:
		if l.Type == "" {
			d.st.Unknown["(no type)"]++
		} else {
			d.st.Ignored[l.Type]++
		}
		return nil
	}
}

func (d *agyDecoder) finish(emit func(Block) error) error {
	return d.flushPending(emit)
}

func agyCommandInput(name string, args map[string]any) bool {
	switch name {
	case "send_command_input":
		return true
	case "manage_task":
		action, _ := args["Action"].(string)
		if action == "" {
			action, _ = args["action"].(string)
		}
		return strings.EqualFold(strings.TrimSpace(unquoteAgyString(action)), "send_input")
	}
	return false
}
