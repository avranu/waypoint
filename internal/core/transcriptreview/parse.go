package transcriptreview

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	maxParseLineBytes    = 16 << 20
	maxReasoningRunes    = 1500
	maxCommandRunes      = 240
	maxErrorRunes        = 300
	maxEditTestEvents    = 4000
	maxPendingCommands   = 256
	maxHeadReasoning     = 16
	maxMiddleSignalTurns = 80
	maxTailReasoning     = 32
	maxToolErrors        = 40
)

var (
	exitCodeRE        = regexp.MustCompile(`(?i)(?:exited with code|exit status|exit code:?)\s+(\d+)`)
	patchFileRE       = regexp.MustCompile(`(?m)^\*\*\* (?:Update|Add|Delete) File:\s*(.+?)\s*$`)
	heredocStartRE    = regexp.MustCompile(`<<-?\s*['"]?([A-Za-z_][A-Za-z0-9_-]*)['"]?`)
	nonZeroFailuresRE = regexp.MustCompile(`(?i)\b[1-9]\d*\s+failed\b|\bfailures?:\s*[1-9]\d*\b`)
	strictFailLines   = []string{
		"--- FAIL:",
		"FAIL\t",
		"AssertionError",
		"Error: expect(",
		"FAILED (",
		"test result: FAILED",
	}
)

// ParseEvents streams an archived transcript JSONL file (Claude Code,
// Antigravity, Codex, or OpenCode) all the way to EOF and returns normalized
// chronological events. Long sessions never truncate mid-stream or close the
// reader early: up to maxEditTestEvents edit/test events are retained without
// plain shell commands consuming budget, failed plain commands keep a sliding
// tail of recent errors, and reasoning turns use a bounded head + cue-matched
// middle + sliding tail window.
func ParseEvents(r io.Reader, opts ParseOptions) ([]Event, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	p := &streamParser{
		opts:            opts,
		pendingTools:    map[string][]int{},
		pendingCommands: map[string]Event{},
		seenAgySteps:    map[int]bool{},
		ocMsgRoles:      map[string]string{},
		agyPending:      -1,
	}
	for {
		line, err := readBoundedLine(br, maxParseLineBytes)
		if len(line) > 0 {
			p.parseLine(line)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return p.finalize(), err
		}
	}
	return p.finalize(), nil
}

func readBoundedLine(br *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf bytes.Buffer
	over := false
	for {
		frag, err := br.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			if !over {
				if buf.Len()+len(frag) > maxBytes {
					over = true
					buf.Reset()
				} else {
					buf.Write(frag)
				}
			}
			continue
		}
		if !over {
			if buf.Len()+len(frag) > maxBytes {
				over = true
				buf.Reset()
			} else {
				buf.Write(frag)
			}
		}
		if err != nil {
			if over {
				return nil, err
			}
			return bytes.TrimSpace(buf.Bytes()), err
		}
		if over {
			return nil, nil
		}
		return bytes.TrimSpace(buf.Bytes()), nil
	}
}

type streamParser struct {
	opts            ParseOptions
	seq             int
	lastAtMS        int64
	coreEvents      []Event // edits and test runs only (indexed by pendingTools)
	toolErrors      []Event // bounded sliding tail of failed non-test shell commands
	headReason      []Event
	midReason       []Event
	tailReason      []Event
	pendingTools    map[string][]int // tool_use_id / call_id -> indices in coreEvents
	pendingCommands map[string]Event // tool_use_id / call_id -> in-flight plain shell command
	seenAgySteps    map[int]bool
	ocMsgRoles      map[string]string // opencode message_id -> role
	agyPending      int               // index in coreEvents of active Antigravity test/edit command
	agyPendingCmd   *Event            // active Antigravity plain shell command
}

func (p *streamParser) effectiveAt(atMS int64) int64 {
	if atMS > 0 {
		p.lastAtMS = atMS
		return atMS
	}
	return p.lastAtMS
}

func (p *streamParser) inWindow(atMS int64) bool {
	if atMS == 0 {
		// When FromMS is set and we have not yet observed any timestamp,
		// do not admit untimestamped pre-window lines.
		return p.opts.FromMS == 0
	}
	if p.opts.FromMS > 0 && atMS < p.opts.FromMS {
		return false
	}
	if p.opts.ToMS > 0 && atMS >= p.opts.ToMS {
		return false
	}
	return true
}

func (p *streamParser) addCore(ev Event) int {
	at := p.effectiveAt(ev.AtMS)
	ev.AtMS = at
	if !p.inWindow(at) {
		return -1
	}
	if len(p.coreEvents) >= maxEditTestEvents {
		return -1
	}
	p.seq++
	ev.Seq = p.seq
	p.coreEvents = append(p.coreEvents, ev)
	return len(p.coreEvents) - 1
}

func (p *streamParser) addReasoning(ev Event) {
	at := p.effectiveAt(ev.AtMS)
	ev.AtMS = at
	if !p.inWindow(at) || strings.TrimSpace(ev.Text) == "" {
		return
	}
	p.seq++
	ev.Seq = p.seq
	if len(p.headReason) < maxHeadReasoning {
		p.headReason = append(p.headReason, ev)
		return
	}
	// Keep sliding tail of latest reasoning turns, promoting displaced
	// cue-matching turns into midReason so middle assumptions/deferrals survive.
	if len(p.tailReason) >= maxTailReasoning {
		oldest := p.tailReason[0]
		p.tailReason = append(p.tailReason[1:], ev)
		if hasSignalCue(oldest.Text) && len(p.midReason) < maxMiddleSignalTurns {
			p.midReason = append(p.midReason, oldest)
		}
		return
	}
	p.tailReason = append(p.tailReason, ev)
}

func (p *streamParser) addToolError(ev Event) {
	if len(p.toolErrors) >= maxToolErrors {
		p.toolErrors = append(p.toolErrors[1:], ev)
		return
	}
	p.toolErrors = append(p.toolErrors, ev)
}

func (p *streamParser) finalize() []Event {
	// Merge core events, recent failed commands, and retained reasoning events
	// back into chronological Seq order.
	all := make([]Event, 0, len(p.coreEvents)+len(p.toolErrors)+len(p.headReason)+len(p.midReason)+len(p.tailReason))
	all = append(all, p.coreEvents...)
	all = append(all, p.toolErrors...)
	all = append(all, p.headReason...)
	all = append(all, p.midReason...)
	all = append(all, p.tailReason...)
	// Insertion sort / slices sort by Seq.
	for i := 1; i < len(all); i++ {
		cur := all[i]
		j := i - 1
		for j >= 0 && all[j].Seq > cur.Seq {
			all[j+1] = all[j]
			j--
		}
		all[j+1] = cur
	}
	return all
}

type rawEnvelope struct {
	// Claude Code fields
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	IsMeta    bool   `json:"isMeta"`
	Message   *struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`

	// Antigravity fields
	StepIndex *int   `json:"step_index"`
	CreatedAt string `json:"created_at"`
	Status    string `json:"status"`
	Thinking  string `json:"thinking"`
	Response  string `json:"response"`
	Text      string `json:"text"`
	Output    string `json:"output"`
	Error     string `json:"error"`
	ExitCode  *int   `json:"exit_code"`
	ToolCalls []struct {
		Name string         `json:"name"`
		Args map[string]any `json:"args"`
	} `json:"tool_calls"`

	// Codex fields
	Payload json.RawMessage `json:"payload"`

	// OpenCode fields
	ID          string          `json:"id"`
	MessageID   string          `json:"message_id"`
	TimeCreated int64           `json:"time_created"`
	Data        json.RawMessage `json:"data"`
}

func (p *streamParser) parseLine(line []byte) {
	if len(line) < 2 || line[0] != '{' {
		return
	}
	var env rawEnvelope
	if json.Unmarshal(line, &env) != nil {
		return
	}
	switch {
	case env.Type == "opencode_part" || env.Type == "opencode_message":
		p.parseOpenCode(env)
	case env.Type == "response_item" && len(env.Payload) > 0:
		p.parseCodex(env)
	case env.StepIndex != nil || p.opts.SourceHint == "antigravity" || env.Type == "PLANNER_RESPONSE" || env.Type == "COMMAND_STATUS":
		p.parseAntigravity(env)
	case env.Type == "assistant" || env.Type == "user":
		if !env.IsMeta {
			p.parseClaude(env)
		}
	}
}

func parseTimestampMS(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UnixMilli()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UnixMilli()
	}
	return 0
}

type claudeContentBlock struct {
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

func (p *streamParser) parseClaude(env rawEnvelope) {
	if env.Message == nil || len(env.Message.Content) == 0 {
		return
	}
	at := p.effectiveAt(parseTimestampMS(env.Timestamp))
	var blocks []claudeContentBlock
	if json.Unmarshal(env.Message.Content, &blocks) != nil {
		return
	}
	inWin := p.inWindow(at)
	for _, b := range blocks {
		switch b.Type {
		case "tool_result":
			// Always settle pending tool_use calls even if result arrived at/after ToMS.
			p.applyToolResult(b.ToolUseID, b.IsError, true, extractContentText(b.Content))
		case "thinking":
			if !inWin || env.Type != "assistant" {
				continue
			}
			if txt := strings.TrimSpace(firstNonEmpty(b.Thinking, b.Text)); txt != "" {
				p.addReasoning(Event{AtMS: at, Kind: KindReasoning, Text: clipRunes(txt, maxReasoningRunes), Source: "claude"})
			}
		case "text":
			if !inWin || env.Type != "assistant" {
				continue
			}
			if txt := strings.TrimSpace(b.Text); txt != "" {
				p.addReasoning(Event{AtMS: at, Kind: KindReasoning, Text: clipRunes(txt, maxReasoningRunes), Source: "claude"})
			}
		case "tool_use":
			if !inWin {
				continue
			}
			p.recordToolUse("claude", at, b.ID, b.Name, b.Input, false)
		}
	}
}

func (p *streamParser) parseAntigravity(env rawEnvelope) {
	at := p.effectiveAt(parseTimestampMS(firstNonEmpty(env.CreatedAt, env.Timestamp)))
	// Always handle terminal COMMAND_STATUS for pending commands even near window boundary.
	isCmdStatus := env.Type == "COMMAND_STATUS" || env.ExitCode != nil || strings.EqualFold(env.Status, "ERROR") || env.Error != ""
	if isCmdStatus && ((p.agyPending >= 0 && p.agyPending < len(p.coreEvents)) || p.agyPendingCmd != nil) {
		st := strings.ToUpper(strings.TrimSpace(env.Status))
		terminal := st == "DONE" || st == "ERROR" || st == "FAILED" || st == "CANCELLED" || st == "COMPLETED" || env.ExitCode != nil || env.Error != ""
		if terminal {
			outText := strings.TrimSpace(firstNonEmpty(env.Error, env.Output))
			failed := st == "ERROR" || st == "FAILED" || env.Error != "" || (env.ExitCode != nil && *env.ExitCode != 0)
			if !failed && env.ExitCode == nil && outText != "" {
				failed = outputIndicatesFailure(outText, false)
			}
			if p.agyPending >= 0 && p.agyPending < len(p.coreEvents) {
				ev := &p.coreEvents[p.agyPending]
				if failed {
					ev.Failed = true
					ev.FailedBy = failureSummary(outText, env.ExitCode)
				}
				p.agyPending = -1
			} else if p.agyPendingCmd != nil {
				if failed {
					ev := *p.agyPendingCmd
					ev.Kind = KindToolError
					ev.Failed = true
					ev.FailedBy = failureSummary(outText, env.ExitCode)
					ev.Text = clipRunes(outText, maxErrorRunes)
					p.addToolError(ev)
				}
				p.agyPendingCmd = nil
			}
		}
		if env.Type == "COMMAND_STATUS" {
			return
		}
	}

	if !p.inWindow(at) {
		return
	}
	// Antigravity streams step updates with repeated step_index values; deduplicate planner steps.
	if env.StepIndex != nil && env.Type == "PLANNER_RESPONSE" {
		if p.seenAgySteps[*env.StepIndex] {
			return
		}
		p.seenAgySteps[*env.StepIndex] = true
	}
	if env.Type == "PLANNER_RESPONSE" {
		if txt := strings.TrimSpace(env.Thinking); txt != "" {
			p.addReasoning(Event{AtMS: at, Kind: KindReasoning, Text: clipRunes(txt, maxReasoningRunes), Source: "antigravity"})
		}
		if resp := strings.TrimSpace(firstNonEmpty(env.Response, env.Text)); resp != "" && resp != strings.TrimSpace(env.Thinking) {
			p.addReasoning(Event{AtMS: at, Kind: KindReasoning, Text: clipRunes(resp, maxReasoningRunes), Source: "antigravity"})
		}
	}
	for _, tc := range env.ToolCalls {
		rawArgs, _ := json.Marshal(tc.Args)
		idx := p.recordToolUse("antigravity", at, "", tc.Name, rawArgs, true)
		if idx >= 0 && p.coreEvents[idx].Kind == KindTestRun {
			p.agyPending = idx
			p.agyPendingCmd = nil
		}
	}
}

type codexPayload struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Input     string          `json:"input"`
	Output    string          `json:"output"`
	Content   json.RawMessage `json:"content"`
}

func (p *streamParser) parseCodex(env rawEnvelope) {
	at := p.effectiveAt(parseTimestampMS(env.Timestamp))
	var pl codexPayload
	if json.Unmarshal(env.Payload, &pl) != nil {
		return
	}
	switch pl.Type {
	case "function_call_output", "custom_tool_call_output":
		// Always settle pending calls even if result arrived at/after ToMS.
		p.applyToolResult(pl.CallID, outputIndicatesFailure(pl.Output, false), false, pl.Output)
		return
	}
	if !p.inWindow(at) {
		return
	}
	switch pl.Type {
	case "message":
		if pl.Role == "assistant" {
			if txt := strings.TrimSpace(extractContentText(pl.Content)); txt != "" {
				p.addReasoning(Event{AtMS: at, Kind: KindReasoning, Text: clipRunes(txt, maxReasoningRunes), Source: "codex"})
			}
		}
	case "reasoning":
		if txt := strings.TrimSpace(extractContentText(pl.Content)); txt != "" {
			p.addReasoning(Event{AtMS: at, Kind: KindReasoning, Text: clipRunes(txt, maxReasoningRunes), Source: "codex"})
		}
	case "function_call", "custom_tool_call":
		raw := firstNonEmpty(pl.Arguments, pl.Input)
		p.recordToolUse("codex", at, pl.CallID, pl.Name, json.RawMessage(raw), false)
	}
}

type openCodeMessage struct {
	Role string `json:"role"`
}

type openCodePart struct {
	Type  string `json:"type"`
	Text  string `json:"text"`
	Tool  string `json:"tool"`
	State *struct {
		Status string          `json:"status"`
		Input  json.RawMessage `json:"input"`
		Output string          `json:"output"`
		Error  string          `json:"error"`
	} `json:"state"`
}

func (p *streamParser) parseOpenCode(env rawEnvelope) {
	if env.Type == "opencode_message" {
		if env.ID != "" && len(env.Data) > 0 {
			var msg openCodeMessage
			if json.Unmarshal(env.Data, &msg) == nil && msg.Role != "" {
				p.ocMsgRoles[env.ID] = strings.ToLower(strings.TrimSpace(msg.Role))
			}
		}
		return
	}
	if env.Type != "opencode_part" || len(env.Data) == 0 {
		return
	}
	at := p.effectiveAt(env.TimeCreated)
	if !p.inWindow(at) {
		return
	}
	var part openCodePart
	if json.Unmarshal(env.Data, &part) != nil {
		return
	}
	switch part.Type {
	case "reasoning":
		if txt := strings.TrimSpace(part.Text); txt != "" {
			p.addReasoning(Event{AtMS: at, Kind: KindReasoning, Text: clipRunes(txt, maxReasoningRunes), Source: "opencode"})
		}
	case "text":
		// Only record assistant text as agent reasoning; skip user prompts!
		if role, known := p.ocMsgRoles[env.MessageID]; known && role != "assistant" {
			return
		}
		if txt := strings.TrimSpace(part.Text); txt != "" {
			p.addReasoning(Event{AtMS: at, Kind: KindReasoning, Text: clipRunes(txt, maxReasoningRunes), Source: "opencode"})
		}
	case "tool":
		if part.State == nil {
			return
		}
		idx := p.recordToolUse("opencode", at, "", part.Tool, part.State.Input, false)
		outText := strings.TrimSpace(firstNonEmpty(part.State.Error, part.State.Output))
		failed := strings.EqualFold(part.State.Status, "error") || strings.EqualFold(part.State.Status, "failed") || part.State.Error != "" || outputIndicatesFailure(outText, false)
		if idx >= 0 && failed {
			ev := &p.coreEvents[idx]
			ev.Failed = true
			ev.FailedBy = failureSummary(outText, nil)
			if ev.Kind == KindCommand {
				ev.Kind = KindToolError
				ev.Text = clipRunes(outText, maxErrorRunes)
			}
		}
	}
}

func (p *streamParser) recordToolUse(source string, atMS int64, callID, toolName string, rawInput json.RawMessage, unquoteAgy bool) int {
	norm := strings.ToLower(strings.TrimSpace(toolName))
	var input map[string]any
	_ = json.Unmarshal(rawInput, &input)
	getStr := func(keys ...string) string {
		s := stringField(input, keys...)
		if unquoteAgy {
			s = unquoteAgyArg(s)
		}
		return s
	}

	// 1. Patch / multi-file edit tools (e.g. Codex apply_patch).
	if norm == "apply_patch" {
		patchText := getStr("patch", "input")
		if patchText == "" && len(rawInput) > 0 {
			var decoded string
			if json.Unmarshal(rawInput, &decoded) == nil {
				patchText = decoded
			} else {
				patchText = strings.Trim(string(rawInput), `"`)
			}
		}
		lastIdx := -1
		var indices []int
		for _, m := range patchFileRE.FindAllStringSubmatch(patchText, -1) {
			f := normalizePath(m[1])
			if f != "" {
				idx := p.addCore(Event{AtMS: atMS, Kind: KindEdit, File: f, FileKind: classifyFile(f), Source: source})
				if idx >= 0 {
					lastIdx = idx
					indices = append(indices, idx)
				}
			}
		}
		if callID != "" && len(indices) > 0 {
			p.pendingTools[callID] = indices
		}
		return lastIdx
	}

	// 2. File editing / writing tools across harnesses.
	if isEditTool(norm) {
		f := normalizePath(getStr("file_path", "filePath", "path", "Path", "TargetFile", "target_file", "notebook_path"))
		if f == "" {
			return -1
		}
		idx := p.addCore(Event{AtMS: atMS, Kind: KindEdit, File: f, FileKind: classifyFile(f), Source: source})
		if callID != "" && idx >= 0 {
			p.pendingTools[callID] = []int{idx}
		}
		return idx
	}

	// 3. Shell / command execution tools across harnesses.
	if isShellTool(norm) {
		cmd := strings.TrimSpace(getStr("command", "CommandLine", "cmd"))
		if cmd == "" {
			return -1
		}
		if isTestCommand(cmd) {
			idx := p.addCore(Event{AtMS: atMS, Kind: KindTestRun, Command: clipRunes(cmd, maxCommandRunes), Source: source})
			if callID != "" && idx >= 0 {
				p.pendingTools[callID] = []int{idx}
			}
			return idx
		}
		if file, fk, ok := shellCodeMutation(cmd); ok {
			idx := p.addCore(Event{AtMS: atMS, Kind: KindEdit, File: file, FileKind: fk, Command: clipRunes(cmd, maxCommandRunes), Source: source})
			if callID != "" && idx >= 0 {
				p.pendingTools[callID] = []int{idx}
			}
			return idx
		}
		// Plain non-test, non-mutating shell commands stay out of coreEvents so
		// routine ls/grep/git status calls never starve the edit/test budget.
		at := p.effectiveAt(atMS)
		if !p.inWindow(at) {
			return -1
		}
		p.seq++
		ev := Event{Seq: p.seq, AtMS: at, Kind: KindCommand, Command: clipRunes(cmd, maxCommandRunes), Source: source}
		if callID != "" {
			if len(p.pendingCommands) >= maxPendingCommands {
				clear(p.pendingCommands)
			}
			p.pendingCommands[callID] = ev
		} else if source == "antigravity" {
			p.agyPending = -1
			p.agyPendingCmd = &ev
		}
		return -1
	}
	return -1
}

// unquoteAgyArg decodes JSON-string-encoded argument values produced by
// Antigravity's transcript logger (e.g. `"\"go test ./...\""` -> `go test ./...`).
func unquoteAgyArg(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var unq string
		if json.Unmarshal([]byte(s), &unq) == nil {
			return unq
		}
	}
	return s
}

func (p *streamParser) applyToolResult(callID string, isErr, explicitExitKnown bool, text string) {
	if callID == "" {
		return
	}
	if cmdEv, ok := p.pendingCommands[callID]; ok {
		delete(p.pendingCommands, callID)
		failed := isErr
		if !failed {
			failed = outputIndicatesFailure(text, explicitExitKnown)
		}
		if failed {
			cmdEv.Kind = KindToolError
			cmdEv.Failed = true
			cmdEv.FailedBy = failureSummary(text, nil)
			cmdEv.Text = clipRunes(strings.TrimSpace(text), maxErrorRunes)
			p.addToolError(cmdEv)
		}
		return
	}
	indices, ok := p.pendingTools[callID]
	if !ok || len(indices) == 0 {
		return
	}
	delete(p.pendingTools, callID)
	failed := isErr
	if !failed {
		failed = outputIndicatesFailure(text, explicitExitKnown)
	}
	if !failed {
		return
	}
	sum := failureSummary(text, nil)
	for _, idx := range indices {
		if idx < 0 || idx >= len(p.coreEvents) {
			continue
		}
		ev := &p.coreEvents[idx]
		ev.Failed = true
		ev.FailedBy = sum
	}
}

func isEditTool(norm string) bool {
	switch norm {
	case "edit", "write", "multiedit", "notebookedit",
		"edit_file", "write_file", "write_to_file",
		"replace_file_content", "multi_replace_file_content",
		"create_file", "patch":
		return true
	}
	return false
}

func isShellTool(norm string) bool {
	switch norm {
	case "bash", "run_command", "exec_command", "shell", "shell_command", "terminal":
		return true
	}
	return false
}

// isTestCommand reports whether any command segment in cmd invokes a test
// runner (go test, wp test/testsum/slot run, make check/test, vitest, jest,
// playwright, pytest, cargo test, etc.), ignoring heredoc bodies and mentions
// inside arguments to non-test commands like git commit or grep.
func isTestCommand(cmd string) bool {
	return isTestCommandDepth(cmd, 0)
}

func isTestCommandDepth(cmd string, depth int) bool {
	if depth > 2 {
		return false
	}
	for _, seg := range splitShellSegments(cmd) {
		fields := shellTokens(seg)
		for len(fields) > 0 {
			f := fields[0]
			if strings.Contains(f, "=") && !strings.HasPrefix(f, "-") && !strings.HasPrefix(f, "/") {
				fields = fields[1:]
				continue
			}
			switch f {
			case "env", "nohup", "time", "stdbuf":
				fields = fields[1:]
				continue
			case "timeout":
				fields = fields[1:]
				for len(fields) > 0 && strings.HasPrefix(fields[0], "-") {
					fields = fields[1:]
				}
				if len(fields) > 0 {
					fields = fields[1:]
				}
				continue
			}
			break
		}
		if len(fields) == 0 {
			continue
		}
		prog := path.Base(fields[0])
		rest := fields[1:]
		switch prog {
		case "sh", "bash", "zsh":
			for i := 0; i < len(rest)-1; i++ {
				if rest[i] == "-c" || rest[i] == "-lc" {
					if isTestCommandDepth(rest[i+1], depth+1) {
						return true
					}
					break
				}
			}
		case "go":
			if len(rest) > 0 && rest[0] == "test" {
				return true
			}
		case "wp":
			if len(rest) > 0 {
				switch rest[0] {
				case "test", "testsum":
					return true
				case "slot":
					// `wp slot run tests ...` or `wp slot run ... -- go test ...`
					if len(rest) >= 2 && rest[1] == "run" {
						for _, tok := range rest[2:] {
							low := strings.ToLower(tok)
							if low == "tests" || low == "test" || low == "check" || low == "e2e" {
								return true
							}
						}
						if idx := indexOf(rest, "--"); idx >= 0 && idx+1 < len(rest) {
							if isTestCommandDepth(strings.Join(rest[idx+1:], " "), depth+1) {
								return true
							}
						}
					}
				}
			}
		case "make":
			target := firstPositionalArg(rest, map[string]bool{"-C": true, "-f": true, "-I": true, "-o": true, "-W": true})
			if target == "check" || target == "check-all" || target == "test" || strings.HasPrefix(target, "test-") || target == "e2e" {
				return true
			}
		case "npm", "pnpm", "yarn", "bun":
			sub, arg := firstTwoPositionalArgs(rest, map[string]bool{"--prefix": true, "-C": true, "--cwd": true, "--dir": true})
			if sub == "test" || (sub == "run" && (arg == "test" || arg == "test:unit" || arg == "test:e2e" || strings.HasPrefix(arg, "test:"))) {
				return true
			}
		case "npx":
			sub := firstPositionalArg(rest, map[string]bool{"-p": true, "--package": true})
			if sub == "vitest" || sub == "jest" || sub == "playwright" || sub == "mocha" {
				return true
			}
		case "pytest", "vitest", "jest", "playwright", "rspec", "phpunit", "mocha":
			return true
		case "cargo", "dotnet", "mix", "deno":
			if len(rest) > 0 && rest[0] == "test" {
				return true
			}
		case "python", "python3":
			if len(rest) >= 2 && rest[0] == "-m" && (rest[1] == "pytest" || rest[1] == "unittest") {
				return true
			}
		}
	}
	return false
}

func firstPositionalArg(args []string, valueFlags map[string]bool) string {
	a, _ := firstTwoPositionalArgs(args, valueFlags)
	return a
}

func firstTwoPositionalArgs(args []string, valueFlags map[string]bool) (string, string) {
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if strings.HasPrefix(a, "-") {
			if valueFlags[a] && i+1 < len(args) {
				i++
			}
			continue
		}
		pos = append(pos, a)
		if len(pos) == 2 {
			return pos[0], pos[1]
		}
	}
	if len(pos) == 1 {
		return pos[0], ""
	}
	return "", ""
}

func indexOf(ss []string, want string) int {
	for i, s := range ss {
		if s == want {
			return i
		}
	}
	return -1
}

// splitShellSegments splits a shell command on unquoted &&, ||, ;, |, and \n
// while ignoring heredoc bodies (`<<EOF ... EOF`).
func splitShellSegments(s string) []string {
	lines := strings.Split(s, "\n")
	var filtered []string
	var heredocDelim string
	for _, line := range lines {
		if heredocDelim != "" {
			if strings.TrimSpace(line) == heredocDelim {
				heredocDelim = ""
			}
			continue
		}
		if m := heredocStartRE.FindStringSubmatch(line); len(m) == 2 {
			heredocDelim = m[1]
		}
		filtered = append(filtered, line)
	}
	cleaned := strings.Join(filtered, "\n")

	var out []string
	var cur strings.Builder
	var quote byte
	escaped := false
	for i := 0; i < len(cleaned); i++ {
		c := cleaned[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			continue
		}
		if c == '\\' && quote != '\'' {
			escaped = true
			cur.WriteByte(c)
			continue
		}
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			cur.WriteByte(c)
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			cur.WriteByte(c)
			continue
		}
		if c == ';' || c == '\n' {
			out = append(out, cur.String())
			cur.Reset()
			continue
		}
		if (c == '&' && i+1 < len(cleaned) && cleaned[i+1] == '&') || (c == '|' && i+1 < len(cleaned) && cleaned[i+1] == '|') {
			out = append(out, cur.String())
			cur.Reset()
			i++
			continue
		}
		if c == '|' {
			out = append(out, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteByte(c)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func shellTokens(seg string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	inTok := false
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			inTok = true
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			if inTok {
				out = append(out, cur.String())
				cur.Reset()
				inTok = false
			}
			continue
		}
		cur.WriteByte(c)
		inTok = true
	}
	if inTok {
		out = append(out, cur.String())
	}
	return out
}

// outputIndicatesFailure checks command output for real test/command failures.
// When explicitExitZero is true (e.g. Claude Code explicitly set is_error=false),
// only strict top-level test-runner failure lines trigger a failure so passing
// logs that happen to print "FAIL" or "exit status 1" in a subprocess log do not
// manufacture a fake red phase.
func outputIndicatesFailure(out string, explicitExitZero bool) bool {
	if out == "" {
		return false
	}
	for _, line := range strings.Split(out, "\n") {
		l := strings.TrimSpace(line)
		for _, marker := range strictFailLines {
			if strings.HasPrefix(l, marker) {
				return true
			}
		}
	}
	if explicitExitZero {
		return false
	}
	if nonZeroFailuresRE.MatchString(out) {
		return true
	}
	matches := exitCodeRE.FindAllStringSubmatch(out, -1)
	if len(matches) > 0 {
		last := matches[len(matches)-1]
		if len(last) == 2 {
			if code, err := strconv.Atoi(last[1]); err == nil {
				return code != 0
			}
		}
	}
	return false
}

// shellCodeMutation detects Bash commands that modify or restore source files
// in place (e.g. git stash pop/apply, git apply, git restore, git checkout --,
// patch, sed -i, perl -i) so revert->fail->restore->pass verification counts
// as a code edit after a red test run (WP-1936, audit 3780.4).
func shellCodeMutation(cmd string) (file, fileKind string, ok bool) {
	for _, seg := range splitShellSegments(cmd) {
		toks := shellTokens(seg)
		if len(toks) == 0 {
			continue
		}
		i := 0
		for i < len(toks) && strings.Contains(toks[i], "=") && !strings.HasPrefix(toks[i], "-") && !strings.HasPrefix(toks[i], "/") {
			i++
		}
		if i >= len(toks) {
			continue
		}
		toks = toks[i:]
		head := path.Base(toks[0])
		switch head {
		case "git":
			if len(toks) >= 3 && toks[1] == "stash" && (toks[2] == "pop" || toks[2] == "apply") {
				return "<shell:git stash " + toks[2] + ">", "code", true
			}
			if len(toks) >= 2 && (toks[1] == "apply" || toks[1] == "restore") {
				target := "<shell:git " + toks[1] + ">"
				fk := "code"
				for _, t := range toks[2:] {
					if !strings.HasPrefix(t, "-") && t != "--" {
						target = normalizePath(t)
						fk = classifyFile(target)
						break
					}
				}
				return target, fk, true
			}
			if len(toks) >= 3 && toks[1] == "checkout" && slicesContains(toks[2:], "--") {
				for idx, t := range toks[2:] {
					if t == "--" && idx+3 < len(toks) {
						target := normalizePath(toks[idx+3])
						return target, classifyFile(target), true
					}
				}
				return "<shell:git checkout>", "code", true
			}
		case "patch":
			return "<shell:patch>", "code", true
		case "sed", "perl":
			hasInPlace := false
			var target string
			for _, t := range toks[1:] {
				if t == "-i" || strings.HasPrefix(t, "-i") {
					hasInPlace = true
				} else if !strings.HasPrefix(t, "-") {
					target = t
				}
			}
			if hasInPlace {
				if target != "" {
					p := normalizePath(target)
					return p, classifyFile(p), true
				}
				return "<shell:" + head + " -i>", "code", true
			}
		}
	}
	return "", "", false
}

func slicesContains(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

func failureSummary(out string, exitCode *int) string {
	if exitCode != nil && *exitCode != 0 {
		return "exit code " + strconv.Itoa(*exitCode)
	}
	if m := exitCodeRE.FindStringSubmatch(out); len(m) == 2 && m[1] != "0" {
		return "exit code " + m[1]
	}
	for _, line := range strings.Split(out, "\n") {
		l := strings.TrimSpace(line)
		if strings.HasPrefix(l, "--- FAIL:") || strings.HasPrefix(l, "FAIL\t") || strings.Contains(l, "AssertionError") {
			return clipRunes(l, 120)
		}
	}
	if s := strings.TrimSpace(out); s != "" {
		first, _, _ := strings.Cut(s, "\n")
		return clipRunes(strings.TrimSpace(first), 120)
	}
	return "command failed"
}

func classifyFile(p string) string {
	low := strings.ToLower(strings.TrimSpace(p))
	base := path.Base(low)
	if strings.HasSuffix(base, "_test.go") ||
		strings.Contains(base, ".test.") ||
		strings.Contains(base, ".spec.") ||
		(strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py")) ||
		strings.HasSuffix(base, "_test.py") ||
		strings.HasSuffix(base, "_test.rs") ||
		strings.Contains(low, "/__tests__/") ||
		strings.HasPrefix(low, "e2e/") || strings.Contains(low, "/e2e/") ||
		strings.HasPrefix(low, "tests/") || strings.Contains(low, "/tests/") {
		return "test"
	}
	ext := path.Ext(low)
	switch ext {
	case ".md", ".txt", ".rst", ".adoc":
		return "docs"
	case ".json", ".yaml", ".yml", ".toml", ".ini", ".lock", ".sum", ".mod", ".gitignore", ".editorconfig":
		return "config"
	}
	if strings.HasPrefix(low, "docs/") || strings.Contains(low, "/docs/") {
		return "docs"
	}
	return "code"
}

func normalizePath(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, `\`, "/"))
	if p == "" {
		return ""
	}
	for _, marker := range []string{"/internal/", "/cmd/", "/web/", "/e2e/", "/docs/", "/pkg/", "/scripts/"} {
		if idx := strings.Index(p, marker); idx >= 0 {
			return strings.TrimPrefix(p[idx:], "/")
		}
	}
	return strings.TrimPrefix(p, "./")
}

func stringField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	return ""
}

func extractContentText(raw json.RawMessage) string {
	if len(raw) == 0 {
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

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func clipRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}
