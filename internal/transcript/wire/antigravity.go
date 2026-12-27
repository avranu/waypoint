package wire

import (
	"bytes"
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
	responseID      string
	thinking        string
	response        string
	inputTokens     *int64
	cacheReadTokens *int64
	outputTokens    *int64
	thinkingTokens  *int64
	totalTokens     *int64
	hasUsage        bool
}

type agyDecoder struct {
	opts           Options
	st             *Stats
	metaSent       bool
	stepCalls      map[int]int // step_index -> number of tool_calls already emitted
	pending        *agyPendingStep
	pendingToolIDs []string // FIFO tool call IDs emitted by PLANNER_RESPONSE awaiting GENERIC results
	activeCmd      string   // most recent Antigravity shell call ID awaiting COMMAND_STATUS
	lastAt         *int64
}

func newAntigravityDecoder(opts Options, st *Stats) *agyDecoder {
	return &agyDecoder{
		opts:      opts,
		st:        st,
		stepCalls: map[int]int{},
	}
}

type agyLine struct {
	StepIndex       *int            `json:"step_index"`
	Step            *int            `json:"step"`
	Source          string          `json:"source"`
	Type            string          `json:"type"`
	Role            string          `json:"role"`
	Status          string          `json:"status"`
	CreatedAt       string          `json:"created_at"`
	Timestamp       string          `json:"timestamp"`
	Model           string          `json:"model"`
	ResponseID      string          `json:"response_id"`
	Thinking        string          `json:"thinking"`
	Response        string          `json:"response"`
	Content         string          `json:"content"`
	Text            string          `json:"text"`
	Output          string          `json:"output"`
	Error           string          `json:"error"`
	ExitCode        *int64          `json:"exit_code"`
	Media           json.RawMessage `json:"media"`
	InputTokens     *int64          `json:"input_tokens"`
	CacheReadTokens *int64          `json:"cache_read_tokens"`
	OutputTokens    *int64          `json:"output_tokens"`
	ThinkingTokens  *int64          `json:"thinking_tokens"`
	TotalTokens     *int64          `json:"total_tokens"`
	ToolCalls       []struct {
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"tool_calls"`
}

func agyMergeToken(dst **int64, src *int64) {
	if src == nil {
		return
	}
	if *src > 0 || *dst == nil {
		v := *src
		*dst = &v
	}
}

func agyPosToken(p *int64) bool { return p != nil && *p > 0 }

func agyVal(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func agyOutputTokens(in, cacheRead, out, thinking, total int64) int64 {
	if thinking > 0 && total > 0 && total != in+out+thinking && total != in+cacheRead+out+thinking &&
		(total == in+out || total == in+cacheRead+out) {
		return out
	}
	return out + thinking
}

func agyIsCanceled(status string) bool {
	return status == "CANCELED" || status == "CANCELLED"
}

func agyIsTerminalStatus(status string) bool {
	return status == "DONE" || status == "ERROR" || status == "FAILED" || agyIsCanceled(status) || status == "COMPLETED"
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
			RequestID: p.responseID,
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
			RequestID: p.responseID,
			Model:     p.model,
			RawType:   "PLANNER_RESPONSE",
		}); err != nil {
			return err
		}
	}
	if p.hasUsage {
		stepIdx := p.stepIndex
		u := &UsageBlock{
			Model:     p.model,
			Input:     p.inputTokens,
			CacheRead: p.cacheReadTokens,
			StepIndex: &stepIdx,
		}
		if p.outputTokens != nil || p.thinkingTokens != nil {
			outTok := agyOutputTokens(agyVal(p.inputTokens), agyVal(p.cacheReadTokens), agyVal(p.outputTokens), agyVal(p.thinkingTokens), agyVal(p.totalTokens))
			u.Output = ptr(outTok)
		}
		if agyPosToken(p.thinkingTokens) {
			u.Thinking = p.thinkingTokens
		}
		if agyPosToken(p.totalTokens) {
			u.Total = p.totalTokens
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
			RequestID: p.responseID,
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
				rawArgs := tc.Args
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
					RequestID: l.ResponseID,
					Model:     l.Model,
					RawType:   "PLANNER_RESPONSE",
					Tool:      tb,
				}); err != nil {
					return err
				}
				d.pendingToolIDs = append(d.pendingToolIDs, callID)
				if tb.Name == harness.ToolBash && !agyCommandInput(tc.Name, tc.Args) {
					d.activeCmd = callID
				}
			}
			d.stepCalls[stepIndex] = len(l.ToolCalls)
		}

		// Update pending last-record-wins state for thinking/response/usage.
		// Live ACP PLANNER_RESPONSE stores assistant prose in "content" (while
		// older/CLI logs may use "response" or "text").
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
		if l.ResponseID != "" {
			p.responseID = l.ResponseID
		}
		if strings.TrimSpace(l.Thinking) != "" {
			p.thinking = l.Thinking
		}
		if resp := firstNonEmpty(l.Content, l.Response, l.Text); strings.TrimSpace(resp) != "" {
			p.response = resp
		}
		if agyPosToken(l.InputTokens) || agyPosToken(l.OutputTokens) || agyPosToken(l.ThinkingTokens) || agyPosToken(l.CacheReadTokens) || agyPosToken(l.TotalTokens) {
			p.hasUsage = true
			agyMergeToken(&p.inputTokens, l.InputTokens)
			agyMergeToken(&p.cacheReadTokens, l.CacheReadTokens)
			agyMergeToken(&p.outputTokens, l.OutputTokens)
			agyMergeToken(&p.thinkingTokens, l.ThinkingTokens)
			agyMergeToken(&p.totalTokens, l.TotalTokens)
		}
		return nil

	case l.Type == "USER_INPUT" || (l.Type == "" && strings.EqualFold(l.Role, "user")):
		txt := firstNonEmpty(l.Content, l.Text)
		if strings.TrimSpace(txt) == "" {
			d.st.Ignored["USER_INPUT/(empty)"]++
			return nil
		}
		origin := "human"
		if sidechain {
			origin = "subagent"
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
			TurnOrigin: origin,
			RawType:    firstNonEmpty(l.Type, "user"),
		})

	case l.Type == "GENERIC":
		// Live Antigravity ACP and CLI logs record tool execution results as
		// GENERIC steps (with content, exit_code, error, media). They MUST emit
		// as BlockToolResult (RoleTool) — never BlockSystem — so HidesCommandText()
		// role != 'tool' isolation is never breached.
		outText := strings.TrimSpace(firstNonEmpty(l.Error, l.Content, l.Output, l.Text))
		st := strings.ToUpper(strings.TrimSpace(l.Status))
		terminal := agyIsTerminalStatus(st) || l.ExitCode != nil || l.Error != ""
		var toolID string
		if len(d.pendingToolIDs) > 0 {
			toolID = d.pendingToolIDs[0]
			d.pendingToolIDs = d.pendingToolIDs[1:]
			if toolID == d.activeCmd {
				d.activeCmd = ""
			}
		} else if d.activeCmd != "" {
			toolID = d.activeCmd
			d.activeCmd = ""
		}
		outBytes := int64(len(outText))
		res := &ToolResultBlock{
			ToolUseID:   toolID,
			Output:      outText,
			OutputBytes: &outBytes,
			Error:       l.Error,
			ExitCode:    l.ExitCode,
			Status:      st,
		}
		if trimmedMedia := bytes.TrimSpace(l.Media); len(trimmedMedia) > 0 && string(trimmedMedia) != "null" && string(trimmedMedia) != "[]" {
			res.Media = append(json.RawMessage(nil), trimmedMedia...)
		}
		if terminal {
			isErr := st == "ERROR" || st == "FAILED" || agyIsCanceled(st) || l.Error != "" || (l.ExitCode != nil && *l.ExitCode != 0)
			res.IsError = &isErr
			if agyIsCanceled(st) {
				res.Interrupted = ptr(true)
			}
		}
		uid := fmt.Sprintf("agy-step-%d-res", stepIndex)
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
			RawType:   "GENERIC",
			Result:    res,
		})

	case l.Type == "COMMAND_STATUS":
		outText := strings.TrimSpace(firstNonEmpty(l.Error, l.Output, l.Content))
		st := strings.ToUpper(strings.TrimSpace(l.Status))
		terminal := agyIsTerminalStatus(st) || l.ExitCode != nil || l.Error != ""
		if !terminal {
			d.st.Ignored["COMMAND_STATUS/running"]++
			return nil
		}
		isErr := st == "ERROR" || st == "FAILED" || agyIsCanceled(st) || l.Error != "" || (l.ExitCode != nil && *l.ExitCode != 0)
		toolID := d.activeCmd
		d.activeCmd = ""
		if toolID != "" {
			for i, id := range d.pendingToolIDs {
				if id == toolID {
					d.pendingToolIDs = append(d.pendingToolIDs[:i], d.pendingToolIDs[i+1:]...)
					break
				}
			}
		}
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
		if agyIsCanceled(st) {
			res.Interrupted = ptr(true)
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
		txt := firstNonEmpty(l.Content, l.Response, l.Text)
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

	case l.Type == "SYSTEM_MESSAGE" || l.Type == "EPHEMERAL_MESSAGE" || l.Type == "CHECKPOINT" || l.Type == "CONVERSATION_HISTORY" || l.Type == "ERROR_MESSAGE":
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

func agyCommandInput(name string, rawArgs json.RawMessage) bool {
	switch name {
	case "send_command_input":
		return true
	case "manage_task":
		var fields map[string]json.RawMessage
		if len(rawArgs) == 0 || json.Unmarshal(rawArgs, &fields) != nil {
			return false
		}
		var action string
		for _, k := range []string{"Action", "action"} {
			if raw, ok := fields[k]; ok {
				if json.Unmarshal(raw, &action) == nil && action != "" {
					break
				}
			}
		}
		return strings.EqualFold(strings.TrimSpace(unquoteAgyString(action)), "send_input")
	}
	return false
}
