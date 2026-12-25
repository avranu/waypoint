package wire

import (
	"encoding/json"
	"fmt"
	"strings"
)

// openCodeDecoder supports BOTH legacy line-1 snapshot exports
// ("type":"opencode_session") and new append-only delta exports
// ("type":"opencode_session_init" + appended opencode_message / opencode_part
// updates), settling messages and parts by ID using last-wins-by-ID semantics.
type openCodeDecoder struct {
	opts      Options
	st        *Stats
	meta      *ocSessionLine
	metaSeq   int
	msgOrder  []string
	msgs      map[string]ocStoredMsg
	partOrder []string
	parts     map[string]ocStoredPart
}

func newOpenCodeDecoder(opts Options, st *Stats) *openCodeDecoder {
	return &openCodeDecoder{
		opts:  opts,
		st:    st,
		msgs:  map[string]ocStoredMsg{},
		parts: map[string]ocStoredPart{},
	}
}

type ocSessionLine struct {
	Type        string `json:"type"`
	ID          string `json:"id"`
	ProjectID   string `json:"project_id"`
	ParentID    string `json:"parent_id"`
	Directory   string `json:"directory"`
	Title       string `json:"title"`
	Version     string `json:"version"`
	Agent       string `json:"agent"`
	Model       string `json:"model"`
	TimeCreated int64  `json:"time_created"`
	TimeUpdated int64  `json:"time_updated"`
}

type ocRowLine struct {
	Type        string          `json:"type"`
	ID          string          `json:"id"`
	MessageID   string          `json:"message_id"`
	SessionID   string          `json:"session_id"`
	TimeCreated int64           `json:"time_created"`
	TimeUpdated int64           `json:"time_updated"`
	Data        json.RawMessage `json:"data"`
}

type ocStoredMsg struct {
	seq         int
	id          string
	timeCreated int64
	timeUpdated int64
	data        json.RawMessage
}

type ocStoredPart struct {
	seq         int
	id          string
	messageID   string
	timeCreated int64
	timeUpdated int64
	data        json.RawMessage
}

type ocMsgData struct {
	Role   string `json:"role"`
	Model  string `json:"modelID"`
	Model2 string `json:"model"`
	Tokens *struct {
		Input     *int64 `json:"input"`
		Output    *int64 `json:"output"`
		Reasoning *int64 `json:"reasoning"`
		Cache     *struct {
			Read  *int64 `json:"read"`
			Write *int64 `json:"write"`
		} `json:"cache"`
	} `json:"tokens"`
}

type ocPartData struct {
	Type  string `json:"type"`
	Text  string `json:"text"`
	Tool  string `json:"tool"`
	State *struct {
		Status   string          `json:"status"`
		Input    json.RawMessage `json:"input"`
		Output   string          `json:"output"`
		Error    string          `json:"error"`
		Metadata struct {
			Exit *int64 `json:"exit"`
		} `json:"metadata"`
	} `json:"state"`
}

func (d *openCodeDecoder) feed(seq int, line []byte, emit func(Block) error) error {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(line, &head); err != nil {
		d.st.Unknown["(unreadable)"]++
		return nil
	}
	switch head.Type {
	case "opencode_session", "opencode_session_init":
		var s ocSessionLine
		if err := json.Unmarshal(line, &s); err != nil {
			d.st.Ignored["undecoded/opencode_session"]++
			return nil
		}
		if d.meta == nil {
			d.meta = &s
			d.metaSeq = seq
		} else {
			// Merge any richer fields from subsequent metadata updates.
			if s.ID != "" {
				d.meta.ID = s.ID
			}
			if s.ParentID != "" {
				d.meta.ParentID = s.ParentID
			}
			if s.Directory != "" {
				d.meta.Directory = s.Directory
			}
			if s.Title != "" {
				d.meta.Title = s.Title
			}
			if s.Version != "" {
				d.meta.Version = s.Version
			}
			if s.Model != "" {
				d.meta.Model = s.Model
			}
			if s.TimeCreated > 0 && d.meta.TimeCreated == 0 {
				d.meta.TimeCreated = s.TimeCreated
			}
		}
		return nil

	case "opencode_message":
		var row ocRowLine
		if err := json.Unmarshal(line, &row); err != nil {
			d.st.Ignored["undecoded/opencode_message"]++
			return nil
		}
		id := row.ID
		if id == "" {
			id = fmt.Sprintf("oc-msg-%d", seq)
		}
		if _, exists := d.msgs[id]; !exists {
			d.msgOrder = append(d.msgOrder, id)
		}
		d.msgs[id] = ocStoredMsg{
			seq:         seq,
			id:          id,
			timeCreated: row.TimeCreated,
			timeUpdated: row.TimeUpdated,
			data:        append(json.RawMessage(nil), row.Data...),
		}
		return nil

	case "opencode_part":
		var row ocRowLine
		if err := json.Unmarshal(line, &row); err != nil {
			d.st.Ignored["undecoded/opencode_part"]++
			return nil
		}
		id := row.ID
		if id == "" {
			id = fmt.Sprintf("oc-part-%d", seq)
		}
		if _, exists := d.parts[id]; !exists {
			d.partOrder = append(d.partOrder, id)
		}
		d.parts[id] = ocStoredPart{
			seq:         seq,
			id:          id,
			messageID:   row.MessageID,
			timeCreated: row.TimeCreated,
			timeUpdated: row.TimeUpdated,
			data:        append(json.RawMessage(nil), row.Data...),
		}
		return nil

	default:
		if head.Type == "" {
			d.st.Unknown["(no type)"]++
		} else {
			d.st.Ignored[head.Type]++
		}
		return nil
	}
}

func (d *openCodeDecoder) finish(emit func(Block) error) error {
	parentID := ""
	cwd := ""
	title := ""
	version := ""
	sessionModel := ""
	canonID := CanonicalSession(HarnessOpenCode, d.opts.RawSession)
	var metaAt *int64
	if d.meta != nil {
		parentID = strings.TrimSpace(d.meta.ParentID)
		cwd = strings.TrimSpace(d.meta.Directory)
		title = strings.TrimSpace(d.meta.Title)
		version = strings.TrimSpace(d.meta.Version)
		sessionModel = strings.TrimSpace(d.meta.Model)
		if d.meta.ID != "" {
			canonID = d.meta.ID
		}
		if d.meta.TimeCreated > 0 {
			metaAt = ptr(d.meta.TimeCreated)
		}
	}
	isSub := parentID != "" || IsSubagentFile(d.opts.File, d.opts.Kind)
	thread := MainThread
	if isSub {
		thread = "subagent"
	}
	subSrc := ""
	if parentID != "" {
		subSrc = "opencode_parent_id"
	} else if isSub {
		subSrc = "opencode_subagent"
	}
	if d.meta != nil || len(d.msgs) > 0 || len(d.parts) > 0 {
		if err := emit(Block{
			Kind:           BlockSessionMeta,
			Harness:        HarnessOpenCode,
			Role:           RoleSystem,
			Seq:            max(d.metaSeq, 1),
			At:             metaAt,
			UID:            "oc-meta",
			Thread:         thread,
			Sidechain:      isSub,
			Cwd:            cwd,
			HarnessVersion: version,
			Model:          sessionModel,
			RawType:        "opencode_session",
			Meta: &SessionMetaBlock{
				CanonicalSession: canonID,
				RawSession:       d.opts.RawSession,
				ParentSession:    parentID,
				IsSubagent:       isSub,
				SubagentSource:   subSrc,
				Cwd:              cwd,
				Title:            title,
				HarnessVersion:   version,
				Model:            sessionModel,
			},
		}); err != nil {
			return err
		}
	}

	// Parse settled messages (last-wins-by-ID) and group settled parts by message ID.
	msgRole := make(map[string]string, len(d.msgs))
	msgModel := make(map[string]string, len(d.msgs))
	msgData := make(map[string]ocMsgData, len(d.msgs))
	for _, id := range d.msgOrder {
		m := d.msgs[id]
		var md ocMsgData
		if json.Unmarshal(m.data, &md) == nil {
			msgRole[id] = strings.ToLower(strings.TrimSpace(md.Role))
			msgModel[id] = firstNonEmpty(md.Model, md.Model2, sessionModel)
			msgData[id] = md
		}
	}

	partsByMsg := map[string][]ocStoredPart{}
	var orphanParts []ocStoredPart
	for _, pid := range d.partOrder {
		p := d.parts[pid]
		if _, ok := d.msgs[p.messageID]; ok {
			partsByMsg[p.messageID] = append(partsByMsg[p.messageID], p)
		} else {
			orphanParts = append(orphanParts, p)
		}
	}

	emitPart := func(p ocStoredPart, role, model string) error {
		var pd ocPartData
		if err := json.Unmarshal(p.data, &pd); err != nil {
			d.st.Ignored["undecoded/opencode_part"]++
			return nil
		}
		var at *int64
		if p.timeCreated > 0 {
			at = ptr(p.timeCreated)
		}
		switch pd.Type {
		case "text":
			if strings.TrimSpace(pd.Text) == "" {
				return nil
			}
			if role == "user" {
				return emit(Block{
					Kind:       BlockUserProse,
					Harness:    HarnessOpenCode,
					Role:       RoleUser,
					Seq:        p.seq,
					At:         at,
					UID:        p.id,
					Thread:     thread,
					Sidechain:  isSub,
					Text:       pd.Text,
					MessageID:  p.messageID,
					Cwd:        cwd,
					TurnOrigin: "human",
					RawType:    "opencode_part/text",
				})
			}
			return emit(Block{
				Kind:      BlockAssistantProse,
				Harness:   HarnessOpenCode,
				Role:      RoleAssistant,
				Seq:       p.seq,
				At:        at,
				UID:       p.id,
				Thread:    thread,
				Sidechain: isSub,
				Text:      pd.Text,
				MessageID: p.messageID,
				Model:     model,
				Cwd:       cwd,
				RawType:   "opencode_part/text",
			})

		case "reasoning":
			if strings.TrimSpace(pd.Text) == "" {
				return nil
			}
			return emit(Block{
				Kind:      BlockThinking,
				Harness:   HarnessOpenCode,
				Role:      RoleAssistant,
				Seq:       p.seq,
				At:        at,
				UID:       p.id,
				Thread:    thread,
				Sidechain: isSub,
				Text:      pd.Text,
				MessageID: p.messageID,
				Model:     model,
				Cwd:       cwd,
				RawType:   "opencode_part/reasoning",
			})

		case "tool":
			if pd.State == nil {
				return nil
			}
			tb := NormalizeTool(HarnessOpenCode, p.id, pd.Tool, pd.State.Input, false)
			if err := emit(Block{
				Kind:      BlockToolUse,
				Harness:   HarnessOpenCode,
				Role:      RoleTool,
				Seq:       p.seq,
				At:        at,
				UID:       p.id,
				Thread:    thread,
				Sidechain: isSub,
				MessageID: p.messageID,
				Model:     model,
				Cwd:       cwd,
				RawType:   "opencode_part/tool",
				Tool:      tb,
			}); err != nil {
				return err
			}
			st := strings.ToLower(strings.TrimSpace(pd.State.Status))
			if st == "pending" || st == "running" {
				return nil
			}
			outText := strings.TrimSpace(firstNonEmpty(pd.State.Error, pd.State.Output))
			outBytes := int64(len(outText))
			exit := pd.State.Metadata.Exit
			isErr := st == "error" || st == "failed" || pd.State.Error != "" || (exit != nil && *exit != 0)
			var resAt *int64
			if p.timeUpdated > 0 {
				resAt = ptr(p.timeUpdated)
			} else {
				resAt = at
			}
			return emit(Block{
				Kind:      BlockToolResult,
				Harness:   HarnessOpenCode,
				Role:      RoleTool,
				Seq:       p.seq,
				At:        resAt,
				UID:       p.id + ":result",
				Thread:    thread,
				Sidechain: isSub,
				Text:      outText,
				MessageID: p.messageID,
				Model:     model,
				Cwd:       cwd,
				RawType:   "opencode_part/tool_result",
				Result: &ToolResultBlock{
					ToolUseID:   p.id,
					Output:      outText,
					OutputBytes: &outBytes,
					IsError:     &isErr,
					Error:       pd.State.Error,
					ExitCode:    exit,
					Status:      st,
				},
			})

		default:
			d.st.Ignored["opencode_part/"+pd.Type]++
			return nil
		}
	}

	for _, mid := range d.msgOrder {
		m := d.msgs[mid]
		role := msgRole[mid]
		model := msgModel[mid]
		md := msgData[mid]
		if role == "assistant" && md.Tokens != nil {
			var at *int64
			if m.timeCreated > 0 {
				at = ptr(m.timeCreated)
			}
			u := &UsageBlock{
				Model:    model,
				Input:    md.Tokens.Input,
				Output:   md.Tokens.Output,
				Thinking: md.Tokens.Reasoning,
			}
			if md.Tokens.Cache != nil {
				u.CacheRead = md.Tokens.Cache.Read
				u.CacheWrite = md.Tokens.Cache.Write
			}
			if err := emit(Block{
				Kind:      BlockUsage,
				Harness:   HarnessOpenCode,
				Role:      RoleAssistant,
				Seq:       m.seq,
				At:        at,
				UID:       mid,
				Thread:    thread,
				Sidechain: isSub,
				MessageID: mid,
				Model:     model,
				Cwd:       cwd,
				RawType:   "opencode_message",
				Usage:     u,
			}); err != nil {
				return err
			}
		}
		for _, p := range partsByMsg[mid] {
			if err := emitPart(p, role, model); err != nil {
				return err
			}
		}
	}
	for _, p := range orphanParts {
		if err := emitPart(p, msgRole[p.messageID], firstNonEmpty(msgModel[p.messageID], sessionModel)); err != nil {
			return err
		}
	}
	return nil
}
