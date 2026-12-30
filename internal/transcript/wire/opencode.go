package wire

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// openCodeDecoder supports BOTH legacy line-1 snapshot exports
// ("type":"opencode_session") and new append-only delta exports
// ("type":"opencode_session_init" + appended opencode_message / opencode_part
// updates), as well as both OpenCode v1 (session/message/part) and v2.6+
// (session_v2/session_message/session_part) JSON shapes, settling messages and
// parts by ID using last-wins-by-ID semantics.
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
	Role        string          `json:"role"`      // v2 session_message.type
	MsgType     string          `json:"msg_type"`  // v2 session_message.type alias
	PartType    string          `json:"part_type"` // v2 session_part.type
	CallID      string          `json:"call_id"`   // v2 session_part.call_id
	Ordinal     *int            `json:"ordinal"`   // v2 session_part.ordinal
	TimeCreated int64           `json:"time_created"`
	TimeUpdated int64           `json:"time_updated"`
	Data        json.RawMessage `json:"data"`
}

type ocStoredMsg struct {
	seq         int
	id          string
	roleHint    string
	timeCreated int64
	timeUpdated int64
	data        json.RawMessage
}

type ocStoredPart struct {
	seq         int
	id          string
	messageID   string
	partType    string
	callID      string
	timeCreated int64
	timeUpdated int64
	data        json.RawMessage
}

type ocMsgData struct {
	Role    string          `json:"role"`
	Text    string          `json:"text"`    // v2 user prompt / synthetic text lives directly on session_message.data
	Reason  string          `json:"reason"`  // v2 idle reason
	Error   json.RawMessage `json:"error"`   // v2 idle error payload (string or object)
	ModelID string          `json:"modelID"` // v1 string
	Model   json.RawMessage `json:"model"`   // v1 string OR v2 object {"id":...,"providerID":...}
	Tokens  *struct {
		Input     *int64 `json:"input"`
		Output    *int64 `json:"output"`
		Reasoning *int64 `json:"reasoning"`
		CacheRead *int64 `json:"cacheRead"`
		CacheW    *int64 `json:"cacheWrite"`
		Cache     *struct {
			Read  *int64 `json:"read"`
			Write *int64 `json:"write"`
		} `json:"cache"`
	} `json:"tokens"`
}

type ocPartData struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Text      string `json:"text"`
	Synthetic bool   `json:"synthetic"` // generated tool/attachment text on user messages (c12555)
	Tool      string `json:"tool"`      // v1 tool name
	Name      string `json:"name"`      // v2 tool name
	State     *struct {
		Status   string          `json:"status"`
		Input    json.RawMessage `json:"input"`
		Output   string          `json:"output"`  // v1 string output
		Content  json.RawMessage `json:"content"` // v2 content array [{type,text}] or string
		Error    json.RawMessage `json:"error"`   // v1 string OR v2 object {"type":...,"message":...}
		Metadata struct {
			Exit     *int64 `json:"exit"`
			ExitCode *int64 `json:"exit_code"`
		} `json:"metadata"`
	} `json:"state"`
}

// extractOCModel decodes OpenCode's model field whether it is a JSON string
// (v1) or an object {"id": "...", "providerID": "..."} (v2.6+).
func extractOCModel(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return strings.TrimSpace(s)
		}
		return ""
	}
	if raw[0] == '{' {
		var obj struct {
			ID         string `json:"id"`
			ModelID    string `json:"modelID"`
			Model      string `json:"model"`
			ProviderID string `json:"providerID"`
		}
		if json.Unmarshal(raw, &obj) == nil {
			return strings.TrimSpace(firstNonEmpty(obj.ID, obj.ModelID, obj.Model))
		}
	}
	return ""
}

// extractOCError decodes OpenCode's state.error field whether it is a plain
// JSON string (v1) or a structured object {"type":..., "message":...} (v2.6+).
func extractOCError(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return strings.TrimSpace(s)
		}
		return ""
	}
	if raw[0] == '{' {
		var obj struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Name    string `json:"name"`
			Error   string `json:"error"`
			Data    *struct {
				Message string `json:"message"`
			} `json:"data"`
		}
		if json.Unmarshal(raw, &obj) == nil {
			var dataMsg string
			if obj.Data != nil {
				dataMsg = obj.Data.Message
			}
			return strings.TrimSpace(firstNonEmpty(obj.Message, dataMsg, obj.Error, obj.Name, obj.Type))
		}
	}
	return strings.TrimSpace(string(raw))
}

// extractOCContent decodes OpenCode v2's state.content (array of content
// blocks [{type, text}] or string).
func extractOCContent(raw json.RawMessage) string {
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
		var items []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(raw, &items) == nil {
			var parts []string
			for _, it := range items {
				if it.Text != "" {
					parts = append(parts, it.Text)
				}
			}
			return strings.Join(parts, "\n")
		}
	}
	return ""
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
	case "opencode_session", "opencode_session_init", "opencode_session_meta":
		var s ocSessionLine
		if err := json.Unmarshal(line, &s); err != nil {
			d.st.Ignored["undecoded/opencode_session"]++
			return nil
		}
		if d.meta == nil {
			d.meta = &s
			d.metaSeq = seq
		} else {
			if s.ID != "" {
				d.meta.ID = s.ID
			}
			if s.ProjectID != "" {
				d.meta.ProjectID = s.ProjectID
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
			if s.Agent != "" {
				d.meta.Agent = s.Agent
			}
			if s.Model != "" {
				d.meta.Model = s.Model
			}
			if s.TimeCreated > 0 && d.meta.TimeCreated == 0 {
				d.meta.TimeCreated = s.TimeCreated
			}
			if s.TimeUpdated > d.meta.TimeUpdated {
				d.meta.TimeUpdated = s.TimeUpdated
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
		if prev, exists := d.msgs[id]; !exists {
			d.msgOrder = append(d.msgOrder, id)
		} else {
			if row.TimeCreated == 0 {
				row.TimeCreated = prev.timeCreated
			}
			seq = prev.seq
		}
		d.msgs[id] = ocStoredMsg{
			seq:         seq,
			id:          id,
			roleHint:    strings.ToLower(strings.TrimSpace(firstNonEmpty(row.Role, row.MsgType))),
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
			if row.MessageID != "" && row.Ordinal != nil {
				id = fmt.Sprintf("%s:%d", row.MessageID, *row.Ordinal)
			} else {
				id = fmt.Sprintf("oc-part-%d", seq)
			}
		}
		if prev, exists := d.parts[id]; !exists {
			d.partOrder = append(d.partOrder, id)
		} else {
			if row.TimeCreated == 0 {
				row.TimeCreated = prev.timeCreated
			}
			seq = prev.seq
		}
		d.parts[id] = ocStoredPart{
			seq:         seq,
			id:          id,
			messageID:   row.MessageID,
			partType:    strings.ToLower(strings.TrimSpace(row.PartType)),
			callID:      strings.TrimSpace(row.CallID),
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

	// Sort messages and parts in chronological creation order (time_created,
	// tie-breaking by first-seen seq) so append-only delta updates emitted by
	// time_updated never reorder earlier messages/parts behind later ones (6229.9).
	cmpCreatedSeq := func(atA int64, seqA int, atB int64, seqB int) int {
		aHas, bHas := atA > 0, atB > 0
		if aHas != bHas {
			if aHas {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(atA, atB); c != 0 {
			return c
		}
		return cmp.Compare(seqA, seqB)
	}
	sortedMsgOrder := append([]string(nil), d.msgOrder...)
	slices.SortStableFunc(sortedMsgOrder, func(a, b string) int {
		ma, mb := d.msgs[a], d.msgs[b]
		return cmpCreatedSeq(ma.timeCreated, ma.seq, mb.timeCreated, mb.seq)
	})

	// Parse settled messages (last-wins-by-ID) and group settled parts by message ID.
	msgRole := make(map[string]string, len(d.msgs))
	msgModel := make(map[string]string, len(d.msgs))
	msgData := make(map[string]ocMsgData, len(d.msgs))
	for _, id := range sortedMsgOrder {
		m := d.msgs[id]
		var md ocMsgData
		if len(bytes.TrimSpace(m.data)) > 0 {
			if err := json.Unmarshal(m.data, &md); err == nil {
				role := strings.ToLower(strings.TrimSpace(firstNonEmpty(md.Role, m.roleHint)))
				msgRole[id] = role
				msgModel[id] = firstNonEmpty(md.ModelID, extractOCModel(md.Model), sessionModel)
				msgData[id] = md
			} else {
				d.st.Ignored["undecoded/opencode_message"]++
				msgRole[id] = strings.ToLower(strings.TrimSpace(m.roleHint))
				msgModel[id] = sessionModel
			}
		} else {
			msgRole[id] = strings.ToLower(strings.TrimSpace(m.roleHint))
			msgModel[id] = sessionModel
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
	sortParts := func(ps []ocStoredPart) {
		slices.SortStableFunc(ps, func(a, b ocStoredPart) int {
			return cmpCreatedSeq(a.timeCreated, a.seq, b.timeCreated, b.seq)
		})
	}
	for mid := range partsByMsg {
		sortParts(partsByMsg[mid])
	}
	sortParts(orphanParts)
	userTurnOrigin := "human"
	if isSub {
		userTurnOrigin = "subagent"
	}

	emitPart := func(p ocStoredPart, role, model string) (emittedUserText bool, err error) {
		var pd ocPartData
		if err := json.Unmarshal(p.data, &pd); err != nil {
			d.st.Ignored["undecoded/opencode_part"]++
			return false, nil
		}
		var at *int64
		if p.timeCreated > 0 {
			at = ptr(p.timeCreated)
		}
		ptype := strings.ToLower(strings.TrimSpace(firstNonEmpty(pd.Type, p.partType)))
		switch ptype {
		case "text":
			if strings.TrimSpace(pd.Text) == "" {
				return false, nil
			}
			// OpenCode marks generated attachment/tool text on user messages
			// with synthetic: true (e.g. "Called the Read tool" or attached
			// file contents). Never emit these as human BlockUserProse, and
			// carry RoleTool so HidesCommandText() filters them cleanly (c12555).
			if pd.Synthetic {
				return false, emit(Block{
					Kind:      BlockSystem,
					Harness:   HarnessOpenCode,
					Role:      RoleTool,
					Seq:       p.seq,
					At:        at,
					UID:       p.id,
					Thread:    thread,
					Sidechain: isSub,
					Text:      pd.Text,
					MessageID: p.messageID,
					Model:     model,
					Cwd:       cwd,
					RawType:   "opencode_part/text/synthetic",
					System:    &SystemBlock{Subtype: "synthetic"},
				})
			}
			switch role {
			case "user":
				return true, emit(Block{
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
					TurnOrigin: userTurnOrigin,
					RawType:    "opencode_part/text",
				})
			case "synthetic", "idle", "system":
				return true, emit(Block{
					Kind:      BlockSystem,
					Harness:   HarnessOpenCode,
					Role:      RoleSystem,
					Seq:       p.seq,
					At:        at,
					UID:       p.id,
					Thread:    thread,
					Sidechain: isSub,
					Text:      pd.Text,
					MessageID: p.messageID,
					Cwd:       cwd,
					RawType:   "opencode_part/text/" + role,
					System:    &SystemBlock{Subtype: role},
				})
			default:
				return false, emit(Block{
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
			}

		case "reasoning":
			if strings.TrimSpace(pd.Text) == "" {
				return false, nil
			}
			return false, emit(Block{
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
				return false, nil
			}
			toolName := firstNonEmpty(pd.Tool, pd.Name)
			callID := firstNonEmpty(pd.ID, p.callID, p.id)
			tb := NormalizeTool(HarnessOpenCode, callID, toolName, pd.State.Input, false)
			if err := emit(Block{
				Kind:      BlockToolUse,
				Harness:   HarnessOpenCode,
				Role:      RoleTool,
				Seq:       p.seq,
				At:        at,
				UID:       callID,
				Thread:    thread,
				Sidechain: isSub,
				MessageID: p.messageID,
				Model:     model,
				Cwd:       cwd,
				RawType:   "opencode_part/tool",
				Tool:      tb,
			}); err != nil {
				return false, err
			}
			st := strings.ToLower(strings.TrimSpace(pd.State.Status))
			if st == "pending" || st == "running" {
				return false, nil
			}
			errStr := extractOCError(pd.State.Error)
			outStr := firstNonEmpty(pd.State.Output, extractOCContent(pd.State.Content))
			outText := strings.TrimSpace(firstNonEmpty(errStr, outStr))
			outBytes := int64(len(outText))
			exit := pd.State.Metadata.Exit
			if exit == nil {
				exit = pd.State.Metadata.ExitCode
			}
			isErr := st == "error" || st == "failed" || errStr != "" || (exit != nil && *exit != 0)
			var resAt *int64
			if p.timeUpdated > 0 {
				resAt = ptr(p.timeUpdated)
			} else {
				resAt = at
			}
			return false, emit(Block{
				Kind:      BlockToolResult,
				Harness:   HarnessOpenCode,
				Role:      RoleTool,
				Seq:       p.seq,
				At:        resAt,
				UID:       callID + ":result",
				Thread:    thread,
				Sidechain: isSub,
				Text:      outText,
				MessageID: p.messageID,
				Model:     model,
				Cwd:       cwd,
				RawType:   "opencode_part/tool_result",
				Result: &ToolResultBlock{
					ToolUseID:   callID,
					Output:      outText,
					OutputBytes: &outBytes,
					IsError:     &isErr,
					Error:       errStr,
					ExitCode:    exit,
					Status:      st,
				},
			})

		default:
			d.st.Ignored["opencode_part/"+ptype]++
			return false, nil
		}
	}

	for _, mid := range sortedMsgOrder {
		m := d.msgs[mid]
		role := msgRole[mid]
		model := msgModel[mid]
		md := msgData[mid]
		var at *int64
		if m.timeCreated > 0 {
			at = ptr(m.timeCreated)
		}
		if role == "assistant" && md.Tokens != nil {
			// OpenCode's tokens.output excludes tokens.reasoning (verified
			// against live opencode.db in usage_harnesses.go). Include
			// reasoning in Output because fact_model_calls defines
			// thinking_tokens as part of output_tokens (c12544).
			var outTok *int64
			if md.Tokens.Output != nil || md.Tokens.Reasoning != nil {
				var o, r int64
				if md.Tokens.Output != nil && *md.Tokens.Output > 0 {
					o = *md.Tokens.Output
				}
				if md.Tokens.Reasoning != nil && *md.Tokens.Reasoning > 0 {
					r = *md.Tokens.Reasoning
				}
				v := o + r
				outTok = &v
			}
			u := &UsageBlock{
				Model:      model,
				Input:      md.Tokens.Input,
				Output:     outTok,
				Thinking:   md.Tokens.Reasoning,
				CacheRead:  md.Tokens.CacheRead,
				CacheWrite: md.Tokens.CacheW,
			}
			if md.Tokens.Cache != nil {
				if u.CacheRead == nil {
					u.CacheRead = md.Tokens.Cache.Read
				}
				if u.CacheWrite == nil {
					u.CacheWrite = md.Tokens.Cache.Write
				}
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
		sawUserPart := false
		for _, p := range partsByMsg[mid] {
			uText, err := emitPart(p, role, model)
			if err != nil {
				return err
			}
			if uText {
				sawUserPart = true
			}
		}
		// OpenCode v2 stores user prompts, idle errors, and synthetic background
		// results directly on session_message.data with zero session_part rows.
		// Never let synthetic or idle payloads masquerade as RoleUser prose.
		if !sawUserPart {
			switch role {
			case "user":
				if strings.TrimSpace(md.Text) != "" {
					if err := emit(Block{
						Kind:       BlockUserProse,
						Harness:    HarnessOpenCode,
						Role:       RoleUser,
						Seq:        m.seq,
						At:         at,
						UID:        mid,
						Thread:     thread,
						Sidechain:  isSub,
						Text:       md.Text,
						MessageID:  mid,
						Cwd:        cwd,
						TurnOrigin: userTurnOrigin,
						RawType:    "opencode_message/user",
					}); err != nil {
						return err
					}
				}
			case "idle":
				errStr := extractOCError(md.Error)
				txt := strings.TrimSpace(firstNonEmpty(errStr, md.Text, md.Reason))
				if txt != "" {
					level := ""
					if errStr != "" {
						level = "error"
					}
					if err := emit(Block{
						Kind:      BlockSystem,
						Harness:   HarnessOpenCode,
						Role:      RoleSystem,
						Seq:       m.seq,
						At:        at,
						UID:       mid,
						Thread:    thread,
						Sidechain: isSub,
						Text:      txt,
						MessageID: mid,
						Cwd:       cwd,
						RawType:   "opencode_message/idle",
						System:    &SystemBlock{Subtype: "idle", Level: level},
					}); err != nil {
						return err
					}
				} else if len(partsByMsg[mid]) == 0 {
					d.st.Ignored["opencode_message/idle"]++
				}
			case "synthetic":
				txt := strings.TrimSpace(firstNonEmpty(md.Text, extractOCError(md.Error)))
				if txt != "" {
					if err := emit(Block{
						Kind:      BlockSystem,
						Harness:   HarnessOpenCode,
						Role:      RoleSystem,
						Seq:       m.seq,
						At:        at,
						UID:       mid,
						Thread:    thread,
						Sidechain: isSub,
						Text:      txt,
						MessageID: mid,
						Cwd:       cwd,
						RawType:   "opencode_message/synthetic",
						System:    &SystemBlock{Subtype: "synthetic"},
					}); err != nil {
						return err
					}
				} else if len(partsByMsg[mid]) == 0 {
					d.st.Ignored["opencode_message/synthetic"]++
				}
			case "assistant":
				if errStr := extractOCError(md.Error); errStr != "" {
					if err := emit(Block{
						Kind:      BlockSystem,
						Harness:   HarnessOpenCode,
						Role:      RoleSystem,
						Seq:       m.seq,
						At:        at,
						UID:       mid + ":error",
						Thread:    thread,
						Sidechain: isSub,
						Text:      errStr,
						MessageID: mid,
						Model:     model,
						Cwd:       cwd,
						RawType:   "opencode_message/assistant_error",
						System:    &SystemBlock{Subtype: "assistant_error", Level: "error"},
					}); err != nil {
						return err
					}
				} else if len(partsByMsg[mid]) == 0 && md.Tokens == nil {
					d.st.Ignored["opencode_message/assistant_empty"]++
				}
			default:
				if role != "" {
					if txt := strings.TrimSpace(firstNonEmpty(md.Text, extractOCError(md.Error))); txt != "" {
						if err := emit(Block{
							Kind:      BlockSystem,
							Harness:   HarnessOpenCode,
							Role:      RoleSystem,
							Seq:       m.seq,
							At:        at,
							UID:       mid,
							Thread:    thread,
							Sidechain: isSub,
							Text:      txt,
							MessageID: mid,
							Cwd:       cwd,
							RawType:   "opencode_message/" + role,
							System:    &SystemBlock{Subtype: role},
						}); err != nil {
							return err
						}
					} else if len(partsByMsg[mid]) == 0 {
						d.st.Ignored["opencode_message/"+role]++
					}
				}
			}
		}
	}
	for _, p := range orphanParts {
		if _, err := emitPart(p, msgRole[p.messageID], firstNonEmpty(msgModel[p.messageID], sessionModel)); err != nil {
			return err
		}
	}
	return nil
}
