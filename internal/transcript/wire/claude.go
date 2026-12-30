package wire

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"strconv"
	"strings"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

type claudeDecoder struct {
	opts              Options
	st                *Stats
	fileThread        string
	emitted           bool
	fallbackSeq       int
	fallbackAt        *int64
	fallbackThread    string
	fallbackSidechain bool
	msgTxtSeq         map[string]int
	msgThinkSeq       map[string]int
	msgToolSeq        map[string]int
}

func newClaudeDecoder(opts Options, st *Stats) *claudeDecoder {
	thread := MainThread
	if opts.File != "" && opts.File != "main" {
		b := strings.TrimSuffix(path.Base(opts.File), ".jsonl")
		thread = strings.TrimPrefix(b, "agent-")
	}
	return &claudeDecoder{
		opts:        opts,
		st:          st,
		fileThread:  thread,
		msgTxtSeq:   map[string]int{},
		msgThinkSeq: map[string]int{},
		msgToolSeq:  map[string]int{},
	}
}

type claudeRec struct {
	Type           string `json:"type"`
	Subtype        string `json:"subtype"`
	Timestamp      string `json:"timestamp"`
	UUID           string `json:"uuid"`
	Sidechain      bool   `json:"isSidechain"`
	AgentID        string `json:"agentId"`
	PromptID       string `json:"promptId"`
	RequestID      string `json:"requestId"`
	RequestedModel string `json:"requestedModel"`
	GitBranch      string `json:"gitBranch"`
	Cwd            string `json:"cwd"`
	Version        string `json:"version"`
	IsMeta         bool   `json:"isMeta"`
	IsCompact      bool   `json:"isCompactSummary"`
	TurnOrigin     string `json:"turnOrigin"`
	Origin         *struct {
		Kind string `json:"kind"`
	} `json:"origin"`
	PromptSource   string `json:"promptSource"`
	PermissionMode string `json:"permissionMode"`
	Message        *struct {
		ID         string          `json:"id"`
		Model      string          `json:"model"`
		StopReason *string         `json:"stop_reason"`
		Usage      *claudeUsage    `json:"usage"`
		Content    json.RawMessage `json:"content"`
	} `json:"message"`
	ToolUseResult      json.RawMessage `json:"toolUseResult"`
	PermissionDecision *struct {
		Decision string `json:"decision"`
	} `json:"permissionDecision"`
	Attachment json.RawMessage `json:"attachment"`
}

type claudeUsage struct {
	Input         *int64 `json:"input_tokens"`
	Output        *int64 `json:"output_tokens"`
	CacheCreation *int64 `json:"cache_creation_input_tokens"`
	CacheRead     *int64 `json:"cache_read_input_tokens"`
	Details       *struct {
		Thinking *int64 `json:"thinking_tokens"`
	} `json:"output_tokens_details"`
	CC *struct {
		E5m *int64 `json:"ephemeral_5m_input_tokens"`
		E1h *int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
}

type claudeBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
	Content   json.RawMessage `json:"content"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
}

var claudeExitCodeRE = lazyre.New(`^Exit code (\d+)`)

func (d *claudeDecoder) feed(seq int, line []byte, emit func(Block) error) error {
	var r claudeRec
	if err := json.Unmarshal(line, &r); err != nil {
		d.st.Unknown["(unreadable)"]++
		return nil
	}
	ts := parseTS(r.Timestamp)
	thread := d.fileThread
	if r.AgentID != "" {
		thread = r.AgentID
	} else if r.Sidechain && thread == MainThread {
		thread = "sidechain"
	}
	sidechain := r.Sidechain || thread != MainThread

	if !d.emitted && d.fallbackSeq == 0 {
		d.fallbackSeq = seq
		d.fallbackAt = ts
		d.fallbackThread = thread
		d.fallbackSidechain = sidechain
	}
	if !d.emitted && (r.Cwd != "" || r.GitBranch != "" || r.Version != "") {
		d.emitted = true
		if err := emit(Block{
			Kind:           BlockSessionMeta,
			Harness:        HarnessClaude,
			Role:           RoleSystem,
			Seq:            seq,
			At:             ts,
			UID:            "claude-meta",
			Thread:         thread,
			Sidechain:      sidechain,
			Cwd:            r.Cwd,
			GitBranch:      r.GitBranch,
			HarnessVersion: r.Version,
			Meta: &SessionMetaBlock{
				CanonicalSession: CanonicalSession(HarnessClaude, d.opts.RawSession),
				RawSession:       d.opts.RawSession,
				IsSubagent:       sidechain || IsSubagentFile(d.opts.File, d.opts.Kind),
				Cwd:              r.Cwd,
				GitBranch:        r.GitBranch,
				HarnessVersion:   r.Version,
			},
		}); err != nil {
			return err
		}
	}

	origin := r.TurnOrigin
	if origin == "" && r.Origin != nil {
		origin = r.Origin.Kind
	}

	switch r.Type {
	case "user":
		return d.decodeUser(seq, &r, ts, thread, sidechain, origin, emit)
	case "assistant":
		return d.decodeAssistant(seq, &r, ts, thread, sidechain, emit)
	case "system":
		uid := r.UUID
		if uid == "" {
			uid = fmt.Sprintf("claude-sys-%d", seq)
		}
		return emit(Block{
			Kind:      BlockSystem,
			Harness:   HarnessClaude,
			Role:      RoleSystem,
			Seq:       seq,
			At:        ts,
			UID:       uid,
			Thread:    thread,
			Sidechain: sidechain,
			RawType:   "system/" + r.Subtype,
			System:    &SystemBlock{Subtype: r.Subtype},
		})
	case "attachment":
		return d.decodeAttachment(seq, &r, ts, thread, sidechain, emit)
	default:
		if r.Type == "" {
			d.st.Unknown["(no type)"]++
		} else {
			d.st.Ignored[r.Type]++
		}
		return nil
	}
}

func (d *claudeDecoder) decodeUser(seq int, r *claudeRec, ts *int64, thread string, sidechain bool, origin string, emit func(Block) error) error {
	if r.Message == nil {
		d.st.Unknown["user/(no message)"]++
		return nil
	}
	content := bytes.TrimSpace(r.Message.Content)
	if len(content) == 0 {
		return nil
	}
	baseUID := r.UUID
	if baseUID == "" {
		baseUID = fmt.Sprintf("claude-u-%d", seq)
	}
	if content[0] == '"' {
		var text string
		if err := json.Unmarshal(content, &text); err != nil {
			d.st.Ignored["undecoded/user_content"]++
			return nil
		}
		if text == "" {
			return nil
		}
		return emit(Block{
			Kind:         BlockUserProse,
			Harness:      HarnessClaude,
			Role:         RoleUser,
			Seq:          seq,
			At:           ts,
			UID:          baseUID,
			Thread:       thread,
			Sidechain:    sidechain,
			Text:         text,
			Cwd:          r.Cwd,
			GitBranch:    r.GitBranch,
			IsMeta:       r.IsMeta,
			IsCompact:    r.IsCompact,
			PromptID:     r.PromptID,
			TurnOrigin:   origin,
			PromptSource: r.PromptSource,
			PermMode:     r.PermissionMode,
			RawType:      "user",
		})
	}
	if content[0] != '[' {
		d.st.Unknown["user/(content)"]++
		return nil
	}
	var blocks []claudeBlock
	if err := json.Unmarshal(content, &blocks); err != nil {
		d.st.Ignored["undecoded/user_content"]++
		return nil
	}
	resultCount := 0
	for i := range blocks {
		if blocks[i].Type == "tool_result" {
			resultCount++
		}
	}
	rejected := resultCount == 1 && r.PermissionDecision != nil && r.PermissionDecision.Decision == "reject"
	for i := range blocks {
		bl := &blocks[i]
		switch bl.Type {
		case "tool_result":
			// Strict block-level separation: tool_result blocks inside JSONL
			// user records ALWAYS emit as BlockToolResult (RoleTool), NEVER
			// concatenated into BlockUserProse.
			outBytes, outText := claudeResultText(bl.Content)
			res := &ToolResultBlock{
				ToolUseID:   bl.ToolUseID,
				Output:      outText,
				OutputBytes: outBytes,
				IsError:     ptr(bl.IsError),
				Refused:     rejected,
			}
			if bl.IsError {
				res.Error = outText
				if m := claudeExitCodeRE.FindStringSubmatch(outText); len(m) == 2 {
					if c, err := strconv.ParseInt(m[1], 10, 64); err == nil {
						res.ExitCode = &c
					}
				}
			}
			uid := bl.ToolUseID + ":result"
			if bl.ToolUseID == "" {
				uid = fmt.Sprintf("%s:res:%d", baseUID, i)
			}
			if err := emit(Block{
				Kind:      BlockToolResult,
				Harness:   HarnessClaude,
				Role:      RoleTool,
				Seq:       seq,
				At:        ts,
				UID:       uid,
				Thread:    thread,
				Sidechain: sidechain,
				Text:      outText,
				Cwd:       r.Cwd,
				GitBranch: r.GitBranch,
				RawType:   "tool_result",
				Result:    res,
			}); err != nil {
				return err
			}
		case "text":
			if bl.Text == "" {
				continue
			}
			uid := baseUID
			if i > 0 {
				uid = fmt.Sprintf("%s:txt:%d", baseUID, i)
			}
			if err := emit(Block{
				Kind:         BlockUserProse,
				Harness:      HarnessClaude,
				Role:         RoleUser,
				Seq:          seq,
				At:           ts,
				UID:          uid,
				Thread:       thread,
				Sidechain:    sidechain,
				Text:         bl.Text,
				Cwd:          r.Cwd,
				GitBranch:    r.GitBranch,
				IsMeta:       r.IsMeta,
				IsCompact:    r.IsCompact,
				PromptID:     r.PromptID,
				TurnOrigin:   origin,
				PromptSource: r.PromptSource,
				PermMode:     r.PermissionMode,
				RawType:      "user",
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *claudeDecoder) decodeAssistant(seq int, r *claudeRec, ts *int64, thread string, sidechain bool, emit func(Block) error) error {
	m := r.Message
	if m == nil {
		d.st.Unknown["assistant/(no message)"]++
		return nil
	}
	byScript := strings.HasPrefix(m.Model, "<")
	baseUID := firstNonEmpty(m.ID, r.UUID, fmt.Sprintf("claude-a-%d", seq))
	stopReason := ""
	if m.StopReason != nil {
		stopReason = *m.StopReason
	}
	var blocks []claudeBlock
	if len(bytes.TrimSpace(m.Content)) > 0 {
		if err := json.Unmarshal(m.Content, &blocks); err != nil {
			d.st.Ignored["undecoded/assistant_content"]++
		}
	}
	for i := range blocks {
		bl := &blocks[i]
		switch bl.Type {
		case "text":
			if bl.Text == "" {
				continue
			}
			idx := d.msgTxtSeq[baseUID]
			d.msgTxtSeq[baseUID] = idx + 1
			if err := emit(Block{
				Kind:       BlockAssistantProse,
				Harness:    HarnessClaude,
				Role:       RoleAssistant,
				Seq:        seq,
				At:         ts,
				UID:        fmt.Sprintf("%s:txt:%d", baseUID, idx),
				Thread:     thread,
				Sidechain:  sidechain,
				Text:       bl.Text,
				MessageID:  m.ID,
				RequestID:  r.RequestID,
				Model:      m.Model,
				StopReason: stopReason,
				Cwd:        r.Cwd,
				RawType:    "assistant",
			}); err != nil {
				return err
			}
		case "thinking":
			txt := firstNonEmpty(bl.Thinking, bl.Text)
			if txt == "" {
				continue
			}
			idx := d.msgThinkSeq[baseUID]
			d.msgThinkSeq[baseUID] = idx + 1
			if err := emit(Block{
				Kind:      BlockThinking,
				Harness:   HarnessClaude,
				Role:      RoleAssistant,
				Seq:       seq,
				At:        ts,
				UID:       fmt.Sprintf("%s:think:%d", baseUID, idx),
				Thread:    thread,
				Sidechain: sidechain,
				Text:      txt,
				MessageID: m.ID,
				Model:     m.Model,
				Cwd:       r.Cwd,
				RawType:   "thinking",
			}); err != nil {
				return err
			}
		case "tool_use":
			callID := bl.ID
			if callID == "" {
				idx := d.msgToolSeq[baseUID]
				d.msgToolSeq[baseUID] = idx + 1
				callID = fmt.Sprintf("%s:tc:%d", baseUID, idx)
			}
			msgID := m.ID
			if byScript {
				msgID = ""
			}
			if err := emit(Block{
				Kind:      BlockToolUse,
				Harness:   HarnessClaude,
				Role:      RoleTool,
				Seq:       seq,
				At:        ts,
				UID:       callID,
				Thread:    thread,
				Sidechain: sidechain,
				MessageID: msgID,
				Model:     m.Model,
				Cwd:       r.Cwd,
				RawType:   "tool_use",
				Tool:      NormalizeTool(HarnessClaude, callID, bl.Name, bl.Input, byScript),
			}); err != nil {
				return err
			}
		}
	}
	if !byScript && m.Usage != nil {
		u := &UsageBlock{
			Model:          m.Model,
			RequestedModel: r.RequestedModel,
			StopReason:     stopReason,
			Input:          m.Usage.Input,
			Output:         m.Usage.Output,
			CacheRead:      m.Usage.CacheRead,
			CacheWrite:     m.Usage.CacheCreation,
		}
		if m.Usage.Details != nil {
			u.Thinking = m.Usage.Details.Thinking
		}
		if m.Usage.CC != nil {
			u.CacheW5m = m.Usage.CC.E5m
			u.CacheW1h = m.Usage.CC.E1h
		}
		if err := emit(Block{
			Kind:       BlockUsage,
			Harness:    HarnessClaude,
			Role:       RoleAssistant,
			Seq:        seq,
			At:         ts,
			UID:        baseUID,
			Thread:     thread,
			Sidechain:  sidechain,
			MessageID:  m.ID,
			RequestID:  r.RequestID,
			Model:      m.Model,
			StopReason: stopReason,
			Cwd:        r.Cwd,
			RawType:    "usage",
			Usage:      u,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (d *claudeDecoder) decodeAttachment(seq int, r *claudeRec, ts *int64, thread string, sidechain bool, emit func(Block) error) error {
	var a struct {
		Type   string `json:"type"`
		Skills []struct {
			Name    string  `json:"name"`
			Content *string `json:"content"`
		} `json:"skills"`
		Filename string `json:"filename"`
	}
	if err := json.Unmarshal(r.Attachment, &a); err != nil {
		d.st.Unknown["attachment/(unreadable)"]++
		return nil
	}
	baseUID := firstNonEmpty(r.UUID, fmt.Sprintf("claude-att-%d", seq))
	if a.Type == "invoked_skills" {
		for i, sk := range a.Skills {
			var sz *int64
			if sk.Content != nil {
				n := int64(len(*sk.Content))
				sz = &n
			}
			if err := emit(Block{
				Kind:      BlockSystem,
				Harness:   HarnessClaude,
				Role:      RoleSystem,
				Seq:       seq,
				At:        ts,
				UID:       fmt.Sprintf("%s#%d", baseUID, i),
				Thread:    thread,
				Sidechain: sidechain,
				RawType:   "attachment/invoked_skills",
				System:    &SystemBlock{Subtype: "skill", SkillName: sk.Name, Bytes: sz},
			}); err != nil {
				return err
			}
		}
		return nil
	}
	return emit(Block{
		Kind:      BlockSystem,
		Harness:   HarnessClaude,
		Role:      RoleSystem,
		Seq:       seq,
		At:        ts,
		UID:       baseUID,
		Thread:    thread,
		Sidechain: sidechain,
		RawType:   "attachment/" + a.Type,
		System:    &SystemBlock{Subtype: a.Type, FilePath: a.Filename},
	})
}

func (d *claudeDecoder) finish(emit func(Block) error) error {
	if d.emitted || d.opts.RawSession == "" || d.fallbackSeq == 0 {
		return nil
	}
	d.emitted = true
	thread := d.fallbackThread
	if thread == "" {
		thread = d.fileThread
	}
	return emit(Block{
		Kind:      BlockSessionMeta,
		Harness:   HarnessClaude,
		Role:      RoleSystem,
		Seq:       d.fallbackSeq,
		At:        d.fallbackAt,
		UID:       "claude-meta",
		Thread:    thread,
		Sidechain: d.fallbackSidechain,
		Meta: &SessionMetaBlock{
			CanonicalSession: CanonicalSession(HarnessClaude, d.opts.RawSession),
			RawSession:       d.opts.RawSession,
			IsSubagent:       d.fallbackSidechain || IsSubagentFile(d.opts.File, d.opts.Kind),
		},
	})
}

func claudeResultText(raw json.RawMessage) (*int64, string) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil, ""
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			n := int64(len(s))
			return &n, s
		}
		return nil, ""
	}
	var blocks []claudeBlock
	if json.Unmarshal(raw, &blocks) == nil {
		var sb strings.Builder
		for _, b := range blocks {
			if b.Text != "" {
				if sb.Len() > 0 {
					sb.WriteByte('\n')
				}
				sb.WriteString(b.Text)
			}
		}
		total := int64(sb.Len())
		return &total, sb.String()
	}
	return nil, ""
}
