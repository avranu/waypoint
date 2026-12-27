// Package wire provides a lossless streaming multi-harness transcript decoder
// covering Claude Code, Antigravity, Codex, and OpenCode (WP-2845, WP-ADR181).
//
// Every consumer (internal/transcript ADR145 fact derivation,
// internal/core/transcriptreview bounded TDD digest, and Phase 1B corpus
// projection) can build cleanly on top of wire without duplicating harness
// quirks. Tool invocations and tool results are strictly separated at the
// content-block level (RoleTool) from user and assistant prose so
// HidesCommandText() never leaks shell commands or tool output into prose.
package wire

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/harness"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// Harness identifiers emitted by wire.
const (
	HarnessClaude      = "claude"
	HarnessAntigravity = "antigravity"
	HarnessCodex       = "codex"
	HarnessOpenCode    = "opencode"
)

// Roles assigned to decoded blocks. Tool calls and tool outputs ALWAYS carry
// RoleTool so authorization filters such as HidesCommandText() can exclude
// them cleanly via role != 'tool'.
const (
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool"
	RoleSystem    = "system"
)

// MainThread is the Thread name for the primary session thread.
const MainThread = "main"

// BlockKind classifies each decoded transcript content block.
type BlockKind string

const (
	BlockUserProse      BlockKind = "user_prose"
	BlockAssistantProse BlockKind = "assistant_prose"
	BlockToolUse        BlockKind = "tool_use"
	BlockToolResult     BlockKind = "tool_result"
	BlockThinking       BlockKind = "thinking"
	BlockSystem         BlockKind = "system"
	BlockSessionMeta    BlockKind = "session_meta"
	BlockUsage          BlockKind = "usage"
)

// DefaultMaxLineBytes bounds one JSONL line before it is counted as "(too long)".
const DefaultMaxLineBytes = 16 << 20

// Options configures Decode.
type Options struct {
	Harness      string // optional hint; auto-detected from File/Kind/content when empty
	File         string // archived file key (e.g. "main", "antigravity/transcript_full.jsonl")
	Kind         string // archived kind (e.g. "main", "antigravity_subagent", "opencode_subagent")
	RawSession   string // raw archived session key (e.g. "agy-conv1", "codex-rollout-...-<uuid>")
	MaxLineBytes int    // <= 0 uses DefaultMaxLineBytes
}

// Stats summarizes a decoded stream.
type Stats struct {
	Harness string
	Lines   int64
	Bytes   int64
	Unknown map[string]int
	Ignored map[string]int
}

// Block is one typed content block emitted by the streaming decoder.
type Block struct {
	Kind           BlockKind
	Harness        string
	Role           string // RoleUser, RoleAssistant, RoleTool, RoleSystem
	Seq            int    // 1-based line number in the source stream
	At             *int64 // event timestamp in Unix ms; nil when absent
	UID            string // stable native event identifier for idempotent deduplication
	Thread         string // MainThread or subagent identifier
	Sidechain      bool
	Text           string
	MessageID      string
	RequestID      string
	Model          string
	StopReason     string
	Cwd            string
	GitBranch      string
	HarnessVersion string
	IsMeta         bool
	IsCompact      bool
	PromptID       string
	TurnOrigin     string
	PromptSource   string
	PermMode       string
	RawType        string

	Tool   *ToolUseBlock
	Result *ToolResultBlock
	Usage  *UsageBlock
	Meta   *SessionMetaBlock
	System *SystemBlock
}

// ToolUseBlock carries normalized tool invocation details for BlockToolUse.
type ToolUseBlock struct {
	ID             string
	RawName        string
	Name           string // canonical tool name (Bash, Edit, Write, Read, Grep, Glob, Agent, Skill, ...)
	RawInput       json.RawMessage
	Input          json.RawMessage // canonicalized input JSON
	Command        string          // Bash/shell command text when applicable
	FilePaths      []string        // target file path(s) for Read/Edit/Write/NotebookEdit
	Pattern        string          // Grep/Glob pattern
	URL            string          // WebFetch URL
	Query          string          // WebSearch query
	SkillName      string          // Skill tool or SKILL.md read
	Recipient      string          // SendMessage target
	Detail         string          // subagent type or recipient kind
	SubagentType   string
	Description    string
	RequestedModel string
	ReadOffset     *int64
	ReadLimit      *int64
	TodoItems      *int64
	PlanChars      *int64
	ByScript       bool
	Background     *bool
}

// ToolResultBlock carries tool execution results for BlockToolResult.
type ToolResultBlock struct {
	ToolUseID    string
	Output       string
	OutputBytes  *int64
	IsError      *bool
	Error        string
	ExitCode     *int64
	Status       string
	Interrupted  *bool
	TimedOut     *bool
	Background   *bool
	Refused      bool
	LinesAdded   *int64
	LinesRemoved *int64
	Media        json.RawMessage // Antigravity GENERIC media attachments (image/audio URIs)
	// Spawn result metadata when this result settles an Agent/Task call.
	AgentID         string
	AgentType       string
	ResolvedModel   string
	TotalDurationMS *int64
	TotalTokens     *int64
}

// UsageBlock carries model token accounting for BlockUsage.
type UsageBlock struct {
	Model          string
	RequestedModel string
	StopReason     string
	Input          *int64
	Output         *int64
	Thinking       *int64
	CacheRead      *int64
	CacheWrite     *int64
	CacheW5m       *int64
	CacheW1h       *int64
	Total          *int64
	StepIndex      *int
}

// SessionMetaBlock carries session-level identity and provenance metadata.
type SessionMetaBlock struct {
	CanonicalSession string
	RawSession       string
	ParentSession    string
	IsSubagent       bool
	IsFork           bool
	SubagentSource   string
	Cwd              string
	Repo             string
	Title            string
	GitBranch        string
	HarnessVersion   string
	Model            string
}

// SystemBlock carries structured metadata for system/attachment records.
type SystemBlock struct {
	Subtype   string
	Level     string
	SkillName string
	FilePath  string
	FileType  string
	Bytes     *int64
	Lines     *int64
	Count     *int64
}

// uuidSuffixRE matches a trailing canonical UUID (v1-v7 / RFC 4122).
var uuidSuffixRE = lazyre.New(`([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$`)

// uuidExactRE matches a standalone canonical 36-char RFC 4122 UUID.
var uuidExactRE = lazyre.New(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// IsUUID reports whether s is a canonical 36-character RFC 4122 UUID.
func IsUUID(s string) bool {
	return uuidExactRE.MatchString(strings.TrimSpace(s))
}

// DetectHarness resolves the harness name from file key, kind, and optionally
// the first non-empty JSONL line when file/kind do not name a harness.
func DetectHarness(file, kind string, firstLine []byte) string {
	f := strings.ToLower(strings.TrimSpace(file))
	k := strings.ToLower(strings.TrimSpace(kind))
	switch {
	case strings.HasPrefix(f, "antigravity/") || k == HarnessAntigravity || k == "antigravity_compact" || k == "antigravity_subagent" || strings.HasPrefix(k, "antigravity/"):
		return HarnessAntigravity
	case strings.HasPrefix(f, "codex/") || k == HarnessCodex || k == "codex_subagent" || strings.HasPrefix(k, "codex/"):
		// Claude subagents under subagents/% may carry an agentType named "codex".
		if strings.HasPrefix(f, "subagents/") {
			return HarnessClaude
		}
		return HarnessCodex
	case strings.HasPrefix(f, "opencode/") || k == HarnessOpenCode || k == "opencode_subagent" || strings.HasPrefix(k, "opencode/"):
		if strings.HasPrefix(f, "subagents/") {
			return HarnessClaude
		}
		return HarnessOpenCode
	case f == "main" || strings.HasPrefix(f, "subagents/"):
		return HarnessClaude
	}
	if len(firstLine) > 0 {
		var probe struct {
			Type      string `json:"type"`
			StepIndex *int   `json:"step_index"`
		}
		if json.Unmarshal(firstLine, &probe) == nil {
			switch {
			case strings.HasPrefix(probe.Type, "opencode_"):
				return HarnessOpenCode
			case probe.Type == "session_meta" || probe.Type == "response_item" || probe.Type == "turn_context" || probe.Type == "event_msg":
				return HarnessCodex
			case probe.StepIndex != nil || probe.Type == "PLANNER_RESPONSE" || probe.Type == "USER_INPUT" || probe.Type == "COMMAND_STATUS":
				return HarnessAntigravity
			}
		}
	}
	return HarnessClaude
}

// IsSubagentFile reports whether an archived file key or kind structurally
// identifies a subagent transcript.
func IsSubagentFile(file, kind string) bool {
	f := strings.ToLower(strings.TrimSpace(file))
	k := strings.ToLower(strings.TrimSpace(kind))
	return strings.HasPrefix(f, "subagents/") ||
		k == "antigravity_subagent" ||
		k == "opencode_subagent" ||
		k == "codex_subagent" ||
		k == "subagent"
}

// ExtractCodexUUID extracts the canonical UUID from a Codex session/filename
// such as "codex-rollout-2026-11-28T12-00-00-019d792c-3d21-7a91-b3c1-445566778899"
// or "rollout-2026-11-28-<uuid>". If no UUID suffix is present, it strips the
// leading "codex-" prefix.
func ExtractCodexUUID(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "codex-")
	s = strings.TrimSuffix(s, ".jsonl")
	if m := uuidSuffixRE.FindStringSubmatch(s); len(m) == 2 {
		return strings.ToLower(m[1])
	}
	return s
}

// CanonicalSession normalizes an archived session identifier (such as
// "agy-<id>", "opencode-<id>", or "codex-rollout-<ts>-<uuid>") to the
// harness's canonical session ID.
func CanonicalSession(harnessName, rawSession string) string {
	s := strings.TrimSpace(rawSession)
	switch harnessName {
	case HarnessAntigravity:
		return strings.TrimPrefix(s, "agy-")
	case HarnessOpenCode:
		return strings.TrimPrefix(s, "opencode-")
	case HarnessCodex:
		return ExtractCodexUUID(s)
	default:
		return s
	}
}

// Decode streams r line by line and emits typed content blocks to emit.
// Non-fatal malformed lines are recorded in Stats.Unknown rather than aborting.
func Decode(r io.Reader, opts Options, emit func(Block) error) (Stats, error) {
	maxLine := opts.MaxLineBytes
	if maxLine <= 0 {
		maxLine = DefaultMaxLineBytes
	}
	st := Stats{
		Harness: strings.ToLower(strings.TrimSpace(opts.Harness)),
		Unknown: map[string]int{},
		Ignored: map[string]int{},
	}
	if st.Harness == "" && (opts.File != "" || opts.Kind != "") {
		st.Harness = detectHarnessStrict(opts.File, opts.Kind, nil)
	}
	br := bufio.NewReaderSize(r, 64<<10)

	var dec harnessDecoder
	initDecoder := func(firstLine []byte) {
		if st.Harness == "" {
			st.Harness = detectHarnessStrict(opts.File, opts.Kind, firstLine)
		}
		switch st.Harness {
		case HarnessClaude:
			dec = newClaudeDecoder(opts, &st)
		case HarnessAntigravity:
			dec = newAntigravityDecoder(opts, &st)
		case HarnessCodex:
			dec = newCodexDecoder(opts, &st)
		case HarnessOpenCode:
			dec = newOpenCodeDecoder(opts, &st)
		default:
			dec = &unsupportedHarnessDecoder{harness: st.Harness, st: &st}
		}
	}

	seq := 0
	for {
		line, tooLong, n, err := readLineBounded(br, maxLine)
		st.Bytes += int64(n)
		if tooLong {
			st.Lines++
			seq++
			st.Unknown["(too long)"]++
		} else if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			st.Lines++
			seq++
			if dec == nil {
				initDecoder(trimmed)
			}
			if derr := dec.feed(seq, trimmed, emit); derr != nil {
				return st, derr
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return st, err
		}
	}
	if dec != nil {
		if ferr := dec.finish(emit); ferr != nil {
			return st, ferr
		}
	}
	return st, nil
}

// DecodeAll collects every decoded Block into a slice.
func DecodeAll(r io.Reader, opts Options) ([]Block, Stats, error) {
	var blocks []Block
	st, err := Decode(r, opts, func(b Block) error {
		blocks = append(blocks, b)
		return nil
	})
	return blocks, st, err
}

type harnessDecoder interface {
	feed(seq int, line []byte, emit func(Block) error) error
	finish(emit func(Block) error) error
}

// unsupportedHarnessDecoder counts every line of an unrecognized harness in
// Stats.Unknown instead of silently feeding it into the Claude decoder.
type unsupportedHarnessDecoder struct {
	harness string
	st      *Stats
}

func (d *unsupportedHarnessDecoder) feed(_ int, _ []byte, _ func(Block) error) error {
	key := "unsupported_harness"
	if d.harness != "" {
		key = "unsupported_harness/" + d.harness
	}
	d.st.Unknown[key]++
	return nil
}

func (d *unsupportedHarnessDecoder) finish(_ func(Block) error) error { return nil }

// detectHarnessStrict resolves a harness from file, kind, or firstLine without
// fabricating HarnessClaude for explicitly unknown file prefixes or unrecognized
// JSONL line shapes.
func detectHarnessStrict(file, kind string, firstLine []byte) string {
	f := strings.ToLower(strings.TrimSpace(file))
	k := strings.ToLower(strings.TrimSpace(kind))
	switch {
	case strings.HasPrefix(f, "antigravity/") || k == HarnessAntigravity || k == "antigravity_compact" || k == "antigravity_subagent" || strings.HasPrefix(k, "antigravity/"):
		return HarnessAntigravity
	case strings.HasPrefix(f, "codex/") || k == HarnessCodex || k == "codex_subagent" || strings.HasPrefix(k, "codex/"):
		if strings.HasPrefix(f, "subagents/") {
			return HarnessClaude
		}
		return HarnessCodex
	case strings.HasPrefix(f, "opencode/") || k == HarnessOpenCode || k == "opencode_subagent" || strings.HasPrefix(k, "opencode/"):
		if strings.HasPrefix(f, "subagents/") {
			return HarnessClaude
		}
		return HarnessOpenCode
	case f == "main" || strings.HasPrefix(f, "subagents/") || k == "main" || k == HarnessClaude:
		return HarnessClaude
	}
	if len(firstLine) > 0 {
		var probe struct {
			Type       string `json:"type"`
			StepIndex  *int   `json:"step_index"`
			ParentUUID string `json:"parentUuid"`
			SessionID  string `json:"sessionId"`
		}
		if json.Unmarshal(firstLine, &probe) == nil {
			switch {
			case strings.HasPrefix(probe.Type, "opencode_"):
				return HarnessOpenCode
			case probe.Type == "session_meta" || probe.Type == "response_item" || probe.Type == "turn_context" || probe.Type == "event_msg":
				return HarnessCodex
			case probe.StepIndex != nil || probe.Type == "PLANNER_RESPONSE" || probe.Type == "USER_INPUT" || probe.Type == "COMMAND_STATUS" || probe.Type == "GENERIC":
				return HarnessAntigravity
			case probe.ParentUUID != "" || probe.SessionID != "":
				return HarnessClaude
			case probe.Type == "user" || probe.Type == "assistant" || probe.Type == "system" || probe.Type == "attachment" ||
				probe.Type == "progress" || probe.Type == "summary" || probe.Type == "file-history-snapshot" ||
				probe.Type == "queue-operation" || probe.Type == "last-prompt" || probe.Type == "custom-title" ||
				probe.Type == "agent-name" || probe.Type == "agent-setting" || probe.Type == "pr-link" ||
				probe.Type == "permission-mode" || probe.Type == "x-error" || probe.Type == "result":
				return HarnessClaude
			}
		}
		if pref, _, ok := strings.Cut(f, "/"); ok && pref != "" {
			return pref
		}
		if k != "" {
			return k
		}
		return "unknown"
	}
	if pref, _, ok := strings.Cut(f, "/"); ok && pref != "" {
		return pref
	}
	return ""
}

func readLineBounded(br *bufio.Reader, maxLine int) (line []byte, tooLong bool, n int, err error) {
	var buf []byte
	for {
		chunk, e := br.ReadSlice('\n')
		n += len(chunk)
		if errors.Is(e, bufio.ErrBufferFull) {
			if !tooLong {
				buf = append(buf, chunk...)
				if len(buf) > maxLine {
					tooLong, buf = true, nil
				}
			}
			continue
		}
		if tooLong || len(buf)+len(chunk) > maxLine {
			return nil, true, n, e
		}
		if buf == nil {
			return chunk, false, n, e
		}
		return append(buf, chunk...), false, n, e
	}
}

func parseTS(s string) *int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		ms := t.UnixMilli()
		return &ms
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		ms := t.UnixMilli()
		return &ms
	}
	return nil
}

func ptr[T any](v T) *T { return &v }

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// NormalizeTool maps any harness's raw tool name and arguments into a
// cross-harness canonical ToolUseBlock via the single internal/harness
// normalizer. RawInput is guaranteed to be valid JSON (or nil when empty).
func NormalizeTool(harnessName, callID, rawTool string, rawArgs json.RawMessage, byScript bool) *ToolUseBlock {
	rawTrim := bytes.TrimSpace(rawArgs)
	validRaw := rawTrim
	if len(validRaw) > 0 && !json.Valid(validRaw) {
		if wrapped, err := json.Marshal(map[string]string{"input": string(validRaw)}); err == nil {
			validRaw = wrapped
		}
	}

	normArgs := validRaw
	switch harnessName {
	case HarnessAntigravity:
		normArgs = unquoteAgyArgs(validRaw)
	case HarnessCodex:
		if len(normArgs) > 0 && normArgs[0] != '{' {
			var s string
			if json.Unmarshal(normArgs, &s) != nil {
				s = string(normArgs)
			}
			if wrapped, err := json.Marshal(map[string]string{"input": s}); err == nil {
				normArgs = wrapped
			}
		}
	}

	canonName, canonArgs := harness.NormalizeTool(harnessName, rawTool, normArgs)
	if len(canonArgs) > 0 && !json.Valid(canonArgs) {
		canonArgs = validRaw
	}

	tb := &ToolUseBlock{
		ID:       callID,
		RawName:  rawTool,
		Name:     canonName,
		RawInput: validRaw,
		Input:    canonArgs,
		ByScript: byScript,
	}
	populateToolFields(tb, canonArgs)
	return tb
}

func populateToolFields(tb *ToolUseBlock, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&m) != nil {
		return
	}
	if bg, ok := parseBoolField(m["run_in_background"]); ok {
		tb.Background = &bg
	}
	switch tb.Name {
	case harness.ToolBash, "PowerShell":
		tb.Command = firstNonEmpty(strField(m, "command"), strField(m, "CommandLine"))
	case harness.ToolEdit, harness.ToolWrite, harness.ToolMultiEdit, harness.ToolNotebookEdit:
		tb.FilePaths = extractEditPaths(m)
	case harness.ToolRead:
		if p := firstNonEmpty(strField(m, "file_path"), strField(m, "path")); p != "" {
			tb.FilePaths = []string{p}
			if sk := SkillNameFromPath(p); sk != "" {
				tb.SkillName = sk
			}
		}
		if off, ok := parseInt64Field(m["offset"]); ok {
			tb.ReadOffset = &off
		}
		if lim, ok := parseInt64Field(m["limit"]); ok {
			tb.ReadLimit = &lim
		}
	case harness.ToolGrep, harness.ToolGlob:
		tb.Pattern = firstNonEmpty(strField(m, "pattern"), strField(m, "Query"), strField(m, "Pattern"), strField(m, "SearchDirectory"), strField(m, "DirectoryPath"))
	case "WebFetch":
		tb.URL = strField(m, "url")
	case "WebSearch":
		tb.Query = strField(m, "query")
	case "Skill":
		tb.SkillName = firstNonEmpty(strField(m, "skill"), strField(m, "name"))
	case "SendMessage":
		tb.Recipient = firstNonEmpty(strField(m, "to"), strField(m, "Recipient"), strField(m, "recipient"))
		tb.Detail = firstNonEmpty(strField(m, "recipient_kind"), strField(m, "RecipientKind"))
	case "TodoWrite":
		if todos, ok := m["todos"].([]any); ok {
			n := int64(len(todos))
			tb.TodoItems = &n
		}
	case "ExitPlanMode":
		if plan, ok := m["plan"].(string); ok {
			n := int64(len(plan))
			tb.PlanChars = &n
		}
	case harness.ToolAgent, "Task":
		tb.SubagentType = strField(m, "subagent_type")
		tb.Detail = tb.SubagentType
		tb.Description = strField(m, "description")
		tb.RequestedModel = strField(m, "model")
	}
}

// SkillNameFromPath returns the skill name when a file path refers to a
// SKILL.md document (e.g. ".../skills/pr-workflow/SKILL.md" -> "pr-workflow").
func SkillNameFromPath(p string) string {
	slash := strings.ReplaceAll(strings.TrimSpace(p), `\`, "/")
	if !strings.EqualFold(path.Base(slash), "SKILL.md") {
		return ""
	}
	dir := path.Dir(slash)
	name := path.Base(dir)
	if name == "" || name == "." || name == "/" {
		return ""
	}
	return name
}

func extractEditPaths(m map[string]any) []string {
	var out []string
	if list, ok := m["file_paths"].([]any); ok {
		for _, v := range list {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" && !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
	}
	if len(out) > 0 {
		return out
	}
	for _, k := range []string{"file_path", "notebook_path"} {
		if s := strField(m, k); s != "" {
			return []string{s}
		}
	}
	return nil
}

// unquoteAgyArgs decodes Antigravity compact transcript.jsonl's JSON-stringified
// argument values (quoted strings like "\"go test\"", stringified ints/bools
// like "10000"/"true", and stringified arrays/objects like "[{...}]") so
// downstream normalizers see real typed JSON values. Non-string values keep
// their original json.RawMessage bytes so >2^53 integers never lose precision
// via float64 round-trips (c12427).
func unquoteAgyArgs(raw json.RawMessage) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return raw
	}
	changed := false
	for k, v := range m {
		trimmed := bytes.TrimSpace(v)
		if len(trimmed) == 0 || trimmed[0] != '"' {
			continue
		}
		var s string
		if json.Unmarshal(trimmed, &s) != nil {
			continue
		}
		decoded := decodeAgyCompactValue(k, s)
		if enc, err := json.Marshal(decoded); err == nil && !bytes.Equal(trimmed, enc) {
			m[k] = enc
			changed = true
		}
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return out
}

// agyStringKeys are Antigravity tool arg keys that must remain strings even if
// their text happens to look numeric or boolean (e.g. a Recipient ID, Path, or
// SearchDirectory).
var agyStringKeys = map[string]bool{
	"CommandLine": true, "command": true, "Command": true,
	"Input": true, "input": true,
	"Url": true, "url": true,
	"NotebookPath": true, "notebook_path": true,
	"Description": true, "description": true,
	"Path": true, "AbsolutePath": true, "TargetFile": true, "file_path": true, "path": true,
	"SearchDirectory": true, "DirectoryPath": true, "SearchPath": true, "search_directory": true, "directory_path": true,
	"Prompt": true, "prompt": true, "Message": true, "message": true,
	"Recipient": true, "recipient": true, "to": true, "RecipientKind": true, "recipient_kind": true,
	"Query": true, "query": true, "Pattern": true, "pattern": true,
	"Target": true, "Replacement": true, "Content": true,
	"Cwd": true, "cwd": true, "WorkingDirectory": true, "working_directory": true,
	"TypeName": true, "type_name": true, "subagent_type": true, "AgentType": true,
	"Role": true, "role": true, "Model": true, "model": true,
	"Action": true, "action": true, "TaskId": true,
	"skill": true, "name": true, "plan": true,
}

func decodeAgyCompactValue(key, s string) any {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return s
	}
	// JSON-encoded string literal: "\"foo\"" -> "foo".
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		var unq string
		if json.Unmarshal([]byte(trimmed), &unq) == nil {
			return unq
		}
	}
	if agyStringKeys[key] {
		return s
	}
	// JSON-encoded object or array: "[{...}]" or "{...}". Return raw JSON bytes
	// directly so nested integers above 2^53 never pass through float64.
	if (trimmed[0] == '[' && trimmed[len(trimmed)-1] == ']') ||
		(trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}') {
		if json.Valid([]byte(trimmed)) {
			return json.RawMessage(trimmed)
		}
	}
	// JSON-encoded boolean.
	switch trimmed {
	case "true":
		return true
	case "false":
		return false
	}
	// JSON-encoded integer/float for non-string keys (e.g. WaitMsBeforeAsync, StartLine, EndLine).
	if n, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		return n
	}
	if _, err := strconv.ParseUint(trimmed, 10, 64); err == nil {
		return json.Number(trimmed)
	}
	if f, err := strconv.ParseFloat(trimmed, 64); err == nil && strings.ContainsAny(trimmed, ".eE") {
		return f
	}
	return s
}

func unquoteAgyString(s string) string {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		var unq string
		if json.Unmarshal([]byte(trimmed), &unq) == nil {
			return unq
		}
	}
	return s
}

func strField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return strings.TrimSpace(s)
}

func parseBoolField(v any) (bool, bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case string:
		switch x {
		case "true":
			return true, true
		case "false":
			return false, true
		}
	}
	return false, false
}

func parseInt64Field(v any) (int64, bool) {
	switch x := v.(type) {
	case float64:
		return int64(x), true
	case int64:
		return x, true
	case json.Number:
		n, err := x.Int64()
		return n, err == nil
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n, err == nil
	}
	return 0, false
}
