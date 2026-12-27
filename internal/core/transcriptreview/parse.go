package transcriptreview

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"git.jmann.me/claude/waypoint/internal/harness"
	"git.jmann.me/claude/waypoint/internal/lazyre"
	"git.jmann.me/claude/waypoint/internal/transcript"
)

const (
	maxParseLineBytes    = 16 << 20
	maxReasoningRunes    = 1500
	maxCommandRunes      = 240
	maxErrorRunes        = 300
	maxRunHeadRunes      = 500  // of a failed test run's output: its head, where a build or collection error is
	maxRunTailRunes      = 700  // and its tail, where the runner's verdict is
	maxEditTestEvents    = 4000 // kept edit/test events: the session's first maxHeadEditTest, then its latest
	maxHeadEditTest      = 1000
	maxPendingCalls      = 256
	maxHeaderLines       = 8 // lines a harness header can take ahead of "Output:"
	maxHeadReasoning     = 16
	maxMiddleSignalTurns = 80
	maxTailReasoning     = 32
	maxToolErrors        = 40
)

var (
	exitCodeRE = lazyre.New(`(?i)(?:exited with code|exit status|exit code:?)\s+(\d+)`)
	// harnessExitRE is the exit code a harness puts at the head of a shell
	// tool's output (Codex "Exit code: 1" / "Process exited with code 1",
	// Claude Code "Exit code 1"): the command's own, unlike an exit status a
	// log prints further down.
	harnessExitRE     = lazyre.New(`^(?:Exit code:?|Process exited with code)\s+(-?\d+)\b`)
	syntaxErrorRE     = lazyre.New(`(?i)syntax ?error|unexpected token|expected '[;)}]'`)
	nonZeroFailuresRE = lazyre.New(`(?i)\b[1-9]\d*\s+failed\b|\bfailures?:\s*[1-9]\d*\b`)
	// testFailLines begin a line a test runner prints for a test that ran and
	// failed (pytestFailedRE is pytest's, testsumFailedRE wp test's and wp
	// testsum's). They only choose which line names a failure
	// (failureSummary); no verdict rests on one being missing.
	testFailLines = []string{
		"--- FAIL:",
		"AssertionError",
		"Error: expect(",
		"test result: FAILED",
	}
	pytestFailedRE = lazyre.New(`^FAILED \S+::`)
	// testsumFailedRE is the line wp test / wp testsum print for a test that
	// ran and failed: `--- pkg.TestName` (Go) or `--- path::test` (pytest);
	// a package that failed with no test of its own is `--- pkg (package)`.
	testsumFailedRE = lazyre.New(`^--- (?:\S+\.(?:Test|Example|Fuzz|Benchmark)\S*|\S+::\S+)`)
	strictFailLines = append([]string{"FAIL\t", "FAILED ("}, testFailLines...)
)

// ParseEvents streams an archived transcript JSONL file (Claude Code,
// Antigravity, Codex, or OpenCode) all the way to EOF and returns normalized
// chronological events. Long sessions never truncate mid-stream or close the
// reader early. Edit/test events keep the session's first maxHeadEditTest and
// its latest up to maxEditTestEvents in all, so the end of a session (its last
// red/green runs) is never what is lost; when the middle is left out, one
// KindOmitted event stands there saying how many. Plain shell commands use no
// edit/test budget, failed plain commands keep a sliding tail of recent
// errors, and reasoning turns use a bounded head + cue-matched middle +
// sliding tail window.
func ParseEvents(r io.Reader, opts ParseOptions) ([]Event, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	p := &streamParser{
		opts:           opts,
		pending:        newPendingCalls(),
		agyStepCalls:   map[int]int{},
		ocMsgRoles:     map[string]string{},
		ocSeenParts:    map[string]bool{},
		ocReasoningSeq: map[string]int{},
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
	opts     ParseOptions
	seq      int
	lastAtMS int64
	// Edits and test runs: the first maxHeadEditTest, then a sliding tail of
	// the latest; omittedCore counts those that slid out of the tail. They are
	// pointers so a pending result can still settle one wherever it is kept.
	headCore    []*Event
	tailCore    []*Event
	omittedCore int
	toolErrors  []Event // bounded sliding tail of failed non-test shell commands
	headReason  []Event
	midReason   []Event
	tailReason  []Event
	pending     pendingCalls // tool_use_id / call_id -> the call awaiting its result
	// agyStepCalls is how many of a planner step's tool calls are recorded:
	// Antigravity re-emits a step with its earlier calls and new ones.
	agyStepCalls   map[int]int
	ocMsgRoles     map[string]string // opencode message_id -> role
	ocSeenParts    map[string]bool   // opencode settled part ids (for append-only delta logs)
	ocReasoningSeq map[string]int    // opencode text/reasoning part id -> recorded Event.Seq (last-wins dedupe)
	agyActive      *pendingCall      // the Antigravity command awaiting its COMMAND_STATUS
	cwd            string            // the session's working directory, when its records say
	root           string            // the first of them: see setCwd
	shell          transcript.ShellSession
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

func (p *streamParser) addCore(ev Event) *Event {
	at := p.effectiveAt(ev.AtMS)
	ev.AtMS = at
	if !p.inWindow(at) {
		return nil
	}
	p.seq++
	ev.Seq = p.seq
	e := &ev
	if len(p.headCore) < maxHeadEditTest {
		p.headCore = append(p.headCore, e)
		return e
	}
	if len(p.tailCore) >= maxEditTestEvents-maxHeadEditTest {
		p.tailCore[0] = nil
		p.tailCore = p.tailCore[1:]
		p.omittedCore++
	}
	p.tailCore = append(p.tailCore, e)
	return e
}

func (p *streamParser) addReasoning(ev Event) int {
	at := p.effectiveAt(ev.AtMS)
	ev.AtMS = at
	if !p.inWindow(at) || strings.TrimSpace(ev.Text) == "" {
		return 0
	}
	p.seq++
	ev.Seq = p.seq
	if len(p.headReason) < maxHeadReasoning {
		p.headReason = append(p.headReason, ev)
		return ev.Seq
	}
	// Keep sliding tail of latest reasoning turns, promoting displaced
	// cue-matching turns into midReason so middle assumptions/deferrals survive.
	if len(p.tailReason) >= maxTailReasoning {
		oldest := p.tailReason[0]
		p.tailReason = append(p.tailReason[1:], ev)
		if hasSignalCue(oldest.Text) && len(p.midReason) < maxMiddleSignalTurns {
			p.midReason = append(p.midReason, oldest)
		}
		return ev.Seq
	}
	p.tailReason = append(p.tailReason, ev)
	return ev.Seq
}

// upsertOpenCodeReasoning updates an existing reasoning event in place when
// an append-only OpenCode log streams another update for the same part ID
// (last-wins-by-ID, preventing duplicate KindReasoning events; 6229.9).
func (p *streamParser) upsertOpenCodeReasoning(partKey string, ev Event) {
	if partKey != "" {
		if prevSeq, ok := p.ocReasoningSeq[partKey]; ok && prevSeq > 0 {
			for _, slice := range [][]Event{p.headReason, p.midReason, p.tailReason} {
				for i := range slice {
					if slice[i].Seq == prevSeq {
						slice[i].Text = ev.Text
						if ev.AtMS > 0 {
							slice[i].AtMS = ev.AtMS
						}
						return
					}
				}
			}
		}
	}
	if seq := p.addReasoning(ev); seq > 0 && partKey != "" {
		p.ocReasoningSeq[partKey] = seq
	}
}

func (p *streamParser) addToolError(ev Event) {
	if len(p.toolErrors) >= maxToolErrors {
		p.toolErrors = append(p.toolErrors[1:], ev)
		return
	}
	p.toolErrors = append(p.toolErrors, ev)
}

func (p *streamParser) finalize() []Event {
	// Calls whose results never came are unknown, not passed.
	p.pending.drain()
	settleUnknown(p.agyActive)
	p.agyActive = nil
	// Merge core events, recent failed commands, and retained reasoning events
	// back into chronological Seq order.
	all := make([]Event, 0, len(p.headCore)+len(p.tailCore)+1+len(p.toolErrors)+len(p.headReason)+len(p.midReason)+len(p.tailReason))
	for _, e := range p.headCore {
		all = append(all, *e)
	}
	if p.omittedCore > 0 && len(p.tailCore) > 0 {
		// Shares the Seq of the first kept tail event and goes before it
		// (the sort is stable): it stands where the omitted events were.
		all = append(all, Event{
			Seq: p.tailCore[0].Seq, AtMS: p.tailCore[0].AtMS, Kind: KindOmitted, Omitted: p.omittedCore,
			Text: strconv.Itoa(p.omittedCore) + " edit/test events omitted from the middle of a long session",
		})
	}
	for _, e := range p.tailCore {
		all = append(all, *e)
	}
	all = append(all, p.toolErrors...)
	all = append(all, p.headReason...)
	all = append(all, p.midReason...)
	all = append(all, p.tailReason...)
	slices.SortStableFunc(all, func(a, b Event) int { return cmp.Compare(a.Seq, b.Seq) })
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

	Cwd string `json:"cwd"` // Claude Code: the record's working directory
	// Claude Code: what the tool recorded about its one result in this
	// record, a command cut off or sent to the background among it.
	ToolUseResult json.RawMessage `json:"toolUseResult"`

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
	Role        string          `json:"role"`
	MsgType     string          `json:"msg_type"`
	PartType    string          `json:"part_type"`
	Directory   string          `json:"directory"`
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
	case env.Type == "opencode_session" || env.Type == "opencode_session_init" || env.Type == "opencode_session_meta":
		if env.Directory != "" {
			p.setCwd(env.Directory)
		}
	case env.Type == "opencode_part" || env.Type == "opencode_message":
		p.parseOpenCode(env)
	case env.Type == "response_item" && len(env.Payload) > 0:
		p.parseCodex(env)
	case (env.Type == "session_meta" || env.Type == "turn_context") && len(env.Payload) > 0:
		var meta struct {
			Cwd string `json:"cwd"`
		}
		if json.Unmarshal(env.Payload, &meta) == nil && meta.Cwd != "" {
			p.setCwd(meta.Cwd)
		}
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
	if env.Cwd != "" {
		p.setCwd(env.Cwd)
	}
	at := p.effectiveAt(parseTimestampMS(env.Timestamp))
	var blocks []claudeContentBlock
	if json.Unmarshal(env.Message.Content, &blocks) != nil {
		return
	}
	inWin := p.inWindow(at)
	cutOff := claudeCutOff(env.ToolUseResult, blocks)
	for _, b := range blocks {
		switch b.Type {
		case "tool_result":
			// Always settle pending tool_use calls even if result arrived at/after ToMS.
			p.applyClaudeResult(b.ToolUseID, b.IsError, cutOff, extractContentText(b.Content))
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
			p.recordToolUse("claude", at, b.ID, b.Name, b.Input)
		}
	}
}

func (p *streamParser) parseAntigravity(env rawEnvelope) {
	at := p.effectiveAt(parseTimestampMS(firstNonEmpty(env.CreatedAt, env.Timestamp)))
	// Always handle terminal COMMAND_STATUS for pending commands even near window boundary.
	isCmdStatus := env.Type == "COMMAND_STATUS" || env.ExitCode != nil || strings.EqualFold(env.Status, "ERROR") || env.Error != ""
	if isCmdStatus && p.agyActive != nil {
		st := strings.ToUpper(strings.TrimSpace(env.Status))
		terminal := st == "DONE" || st == "ERROR" || st == "FAILED" || st == "CANCELLED" || st == "COMPLETED" || env.ExitCode != nil || env.Error != ""
		if terminal {
			outText := strings.TrimSpace(firstNonEmpty(env.Error, env.Output))
			failed := st == "ERROR" || st == "FAILED" || env.Error != "" || (env.ExitCode != nil && *env.ExitCode != 0)
			if !failed && outText != "" {
				// An explicit exit 0 still reads strict test-runner failure
				// lines (`go test | tee` exits 0), as Claude's is_error=false
				// does (audit 3780.11).
				failed = outputIndicatesFailure(outText, env.ExitCode != nil)
			}
			// DONE is the harness's word that the command ran to its end. A
			// cancelled command was killed: its exit code is the kill's, not
			// the tests', and with an error but no exit code it never ran.
			ended := (st == "DONE" || st == "COMPLETED") && env.Error == ""
			exit := env.ExitCode
			if st == "CANCELLED" {
				exit = nil
			}
			p.settle(p.agyActive, callEnd{failed: failed, run: testOutcome(outText, runEnd{exit: exit, ended: ended}),
				summary: failureSummary(outText, env.ExitCode), text: outText})
			p.agyActive = nil
		}
		if env.Type == "COMMAND_STATUS" {
			return
		}
	}

	if !p.inWindow(at) {
		return
	}
	// Antigravity re-emits a planner step under its step_index, with the
	// calls it listed before and any it added: only the added ones are new,
	// as the usage parser counts them (agyCallsCounted; audit 4078.6, PR #756
	// c9630). The step's reasoning is read once.
	counted, rewritten := 0, false
	if env.StepIndex != nil && env.Type == "PLANNER_RESPONSE" {
		counted, rewritten = p.agyStepCalls[*env.StepIndex]
		p.agyStepCalls[*env.StepIndex] = max(counted, len(env.ToolCalls))
	}
	if env.Type == "PLANNER_RESPONSE" && !rewritten {
		if txt := strings.TrimSpace(env.Thinking); txt != "" {
			p.addReasoning(Event{AtMS: at, Kind: KindReasoning, Text: clipRunes(txt, maxReasoningRunes), Source: "antigravity"})
		}
		if resp := strings.TrimSpace(firstNonEmpty(env.Response, env.Text)); resp != "" && resp != strings.TrimSpace(env.Thinking) {
			p.addReasoning(Event{AtMS: at, Kind: KindReasoning, Text: clipRunes(resp, maxReasoningRunes), Source: "antigravity"})
		}
	}
	for i, tc := range env.ToolCalls {
		if i < counted || commandInput(tc.Name, tc.Args) {
			continue
		}
		rawArgs, _ := json.Marshal(tc.Args)
		call, shell := p.recordToolUse("antigravity", at, "", tc.Name, rawArgs)
		if shell {
			// Antigravity reports one command at a time, so the next
			// COMMAND_STATUS is this command's, whatever it did (a write
			// alone included: audit 4051.1); one started before it has no
			// status of its own and stays unknown.
			settleUnknown(p.agyActive)
			p.agyActive = call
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
		// Codex records no success flag: only the exit code it puts at the
		// head of the output says a command ended ("Process running with
		// session ID …" is one still going).
		if c, ok := p.pending.take(pl.CallID); ok && pl.CallID != "" {
			if sid, running := codexRunning(pl.Output); running {
				// Still running past the yield window: the exit code comes in
				// a later write_stdin call's output for this session, so the
				// call waits for that (audit 4078.5, PR #756 c9631), keeping
				// what this chunk printed (audit 4091.1).
				c.id = codexSessionKey(sid)
				c.earlier = keepEarlier(c.earlier + codexChunkBody(pl.Output))
				p.pending.add(c)
				return
			}
			out := codexJoin(c.earlier, pl.Output)
			p.settle(c, callEnd{failed: outputIndicatesFailure(out, false), run: testOutcome(headedEnd(out)),
				summary: failureSummary(out, nil), text: out})
		}
		return
	case "function_call":
		if pl.Name == "write_stdin" {
			// A poll of (or input to) a running exec session: its output is
			// the session's command's, so the call waiting on the session
			// waits on this one now. It is no command of its own.
			if sid, ok := codexSessionID(pl.Arguments); ok {
				if c, ok := p.pending.take(codexSessionKey(sid)); ok && pl.CallID != "" {
					c.id = pl.CallID
					p.pending.add(c)
				}
			}
			return
		}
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
		p.recordToolUse("codex", at, pl.CallID, pl.Name, json.RawMessage(raw))
	}
}

// codexRunningRE is Codex's header line for an exec session still running
// when the call yields.
var codexRunningRE = lazyre.New(`^Process running with session ID (\S+)`)

// codexRunning reads the session id from a Codex output whose header says
// its command is still running.
func codexRunning(out string) (string, bool) {
	for _, line := range harnessHeader(strings.TrimSpace(out)) {
		if m := codexRunningRE.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			return m[1], true
		}
	}
	return "", false
}

// codexChunkBody is what a command printed in one chunk of Codex output:
// the part past its "Output:" line.
func codexChunkBody(out string) string {
	if _, body, ok := strings.Cut(out, "\nOutput:\n"); ok {
		return body
	}
	return out
}

// codexJoin is a command's whole output when Codex gave it in chunks: the
// last chunk's header, where the exit code is, over what every chunk
// printed, in order. A command given in one chunk is that chunk.
func codexJoin(earlier, last string) string {
	if earlier == "" {
		return last
	}
	if head, body, ok := strings.Cut(last, "\nOutput:\n"); ok {
		return head + "\nOutput:\n" + earlier + body
	}
	return earlier + last
}

// maxEarlierBytes bounds what a long-running command's earlier chunks keep:
// their start, where a build error is, and their latest output.
const maxEarlierBytes = 64 << 10

func keepEarlier(s string) string {
	if len(s) <= maxEarlierBytes {
		return s
	}
	head := clipBytesUTF8(s, maxEarlierBytes/4)
	tail := s[len(s)-(maxEarlierBytes-len(head)-len("\n…\n")):]
	for len(tail) > 0 && tail[0]&0xC0 == 0x80 {
		tail = tail[1:]
	}
	return head + "\n…\n" + tail
}

// commandInput says an Antigravity call is input to the command already
// running (send_command_input, manage_task send_input), as Codex's
// write_stdin is: no command of its own, so the running one still waits for
// its own COMMAND_STATUS (audit 4091.3, PR #756 c9685). The guard's
// normalizer reads such input as a shell command, which is right for what
// it guards and not for whose result the next status is.
func commandInput(name string, args map[string]any) bool {
	switch name {
	case "send_command_input":
		return true
	case "manage_task":
		action, _ := args["Action"].(string)
		if action == "" {
			action, _ = args["action"].(string)
		}
		return strings.EqualFold(strings.TrimSpace(action), "send_input")
	}
	return false
}

// codexSessionID is the session_id a write_stdin call names.
func codexSessionID(args string) (string, bool) {
	var a struct {
		SessionID json.RawMessage `json:"session_id"`
	}
	if json.Unmarshal([]byte(args), &a) != nil || len(a.SessionID) == 0 {
		return "", false
	}
	var s string
	if json.Unmarshal(a.SessionID, &s) == nil {
		return s, s != ""
	}
	var n json.Number
	if json.Unmarshal(a.SessionID, &n) == nil {
		return n.String(), true
	}
	return "", false
}

// codexSessionKey is the pending-call key of a call waiting on a running
// exec session; no call_id takes this form.
func codexSessionKey(sid string) string { return "\x00codex-session:" + sid }

type openCodeMessage struct {
	Role string `json:"role"`
}

type openCodePart struct {
	Type  string `json:"type"`
	ID    string `json:"id"`
	Text  string `json:"text"`
	Tool  string `json:"tool"`
	Name  string `json:"name"`
	State *struct {
		Status   string          `json:"status"`
		Input    json.RawMessage `json:"input"`
		Output   string          `json:"output"`
		Content  json.RawMessage `json:"content"`
		Error    json.RawMessage `json:"error"`
		Metadata struct {
			Exit *int `json:"exit"` // the bash tool's exit code
		} `json:"metadata"`
	} `json:"state"`
}

func openCodeStateError(raw json.RawMessage) string {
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
	var obj struct {
		Message string `json:"message"`
		Error   string `json:"error"`
		Type    string `json:"type"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		return strings.TrimSpace(firstNonEmpty(obj.Message, obj.Error, obj.Type))
	}
	return strings.TrimSpace(string(raw))
}

func (p *streamParser) parseOpenCode(env rawEnvelope) {
	if env.Type == "opencode_message" {
		if env.ID != "" {
			var role string
			if len(env.Data) > 0 {
				var msg openCodeMessage
				if json.Unmarshal(env.Data, &msg) == nil && msg.Role != "" {
					role = msg.Role
				}
			}
			if role == "" {
				role = firstNonEmpty(env.Role, env.MsgType)
			}
			if role != "" {
				p.ocMsgRoles[env.ID] = strings.ToLower(strings.TrimSpace(role))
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
	partKey := firstNonEmpty(env.ID, part.ID)
	partType := strings.ToLower(strings.TrimSpace(firstNonEmpty(part.Type, env.PartType)))
	switch partType {
	case "reasoning":
		if txt := strings.TrimSpace(part.Text); txt != "" {
			p.upsertOpenCodeReasoning(partKey, Event{AtMS: at, Kind: KindReasoning, Text: clipRunes(txt, maxReasoningRunes), Source: "opencode"})
		}
	case "text":
		// Only record assistant text as agent reasoning; skip user prompts!
		if role, known := p.ocMsgRoles[env.MessageID]; known && role != "assistant" {
			return
		}
		if txt := strings.TrimSpace(part.Text); txt != "" {
			p.upsertOpenCodeReasoning(partKey, Event{AtMS: at, Kind: KindReasoning, Text: clipRunes(txt, maxReasoningRunes), Source: "opencode"})
		}
	case "tool":
		if part.State == nil {
			return
		}
		toolName := firstNonEmpty(part.Tool, part.Name)
		if partKey != "" && p.ocSeenParts[partKey] {
			return
		}
		st := strings.ToLower(strings.TrimSpace(part.State.Status))
		if st == "pending" || st == "running" {
			// In append-only delta logs, a part may arrive running first and
			// later be appended again as completed with the same part ID.
			if partKey != "" {
				if _, already := p.pending.byID[partKey]; !already {
					p.recordToolUse("opencode", at, partKey, toolName, part.State.Input)
				}
			} else {
				call, _ := p.recordToolUse("opencode", at, "", toolName, part.State.Input)
				settleUnknown(call)
			}
			return
		}
		var call *pendingCall
		if partKey != "" {
			if existing, ok := p.pending.take(partKey); ok {
				call = existing
			}
			p.ocSeenParts[partKey] = true
		}
		if call == nil {
			call, _ = p.recordToolUse("opencode", at, "", toolName, part.State.Input)
		}
		errStr := openCodeStateError(part.State.Error)
		outStr := firstNonEmpty(part.State.Output, extractContentText(part.State.Content))
		outText := strings.TrimSpace(firstNonEmpty(errStr, outStr))
		failed := strings.EqualFold(part.State.Status, "error") || strings.EqualFold(part.State.Status, "failed") || errStr != "" || outputIndicatesFailure(outText, false)
		// "error" is the tool's own failure (a refused permission, an abort),
		// not a test outcome; a command that ran is "completed" with its exit.
		ended := strings.EqualFold(part.State.Status, "completed") && errStr == ""
		exit := part.State.Metadata.Exit
		p.settle(call, callEnd{failed: failed || exit != nil && *exit != 0,
			run: testOutcome(outText, runEnd{exit: exit, ended: ended}), summary: failureSummary(outText, exit), text: outText})
	}
}

// recordToolUse records one tool call and returns it as the call its result
// settles: the edit/test events it added, in order, or the plain shell
// command it ran (no edit, no test run); nil when it recorded nothing. shell
// says it was a shell command, whatever it recorded. A call with an id
// (Claude Code, Codex) waits in the pending-call table for its result; one
// without is the caller's to settle from the result it holds (Antigravity's
// next COMMAND_STATUS, OpenCode's part). Every kind of call, a shell write
// included, is settled the one way, by settle (audit 4051.1).
func (p *streamParser) recordToolUse(source string, atMS int64, callID, toolName string, rawInput json.RawMessage) (call *pendingCall, shell bool) {
	name, input := canonicalCall(source, toolName, rawInput)
	var core []*Event
	pend := func(c *pendingCall) *pendingCall {
		if c == nil || len(c.core) == 0 && c.cmd == nil {
			return nil
		}
		if callID != "" {
			c.id = callID
			p.pending.add(c)
		}
		return c
	}

	switch name {
	case harness.ToolEdit, harness.ToolWrite, harness.ToolMultiEdit, harness.ToolNotebookEdit:
		for _, raw := range editPaths(input) {
			// A scratch file is no edit of the work, by the rule a shell
			// write is held to (PR #756 c9684).
			if transcript.ScratchPath(raw) {
				continue
			}
			if f := p.repoPath(raw); f != "" {
				if e := p.addCore(Event{AtMS: atMS, Kind: KindEdit, File: f, FileKind: classifyFile(f), Source: source}); e != nil {
					core = append(core, e)
				}
			}
		}
		return pend(&pendingCall{core: core}), false
	case harness.ToolBash:
	default:
		return nil, false
	}
	command, _ := input["command"].(string)
	command = strings.TrimSpace(command)
	if command == "" {
		return nil, true
	}
	clipped := clipRunes(command, maxCommandRunes)
	// Files the command writes come first: `cat > x_test.go <<EOF … EOF; go
	// test` writes the test, then runs it (PR #756 c9418).
	for _, w := range p.shellWrites(command) {
		if e := p.addCore(Event{AtMS: atMS, Kind: KindEdit, File: w.file, FileKind: w.kind, Command: clipped, Source: source}); e != nil {
			core = append(core, e)
		}
	}
	isTest := isTestCommand(command)
	if isTest {
		if e := p.addCore(Event{AtMS: atMS, Kind: KindTestRun, Command: clipped, Source: source}); e != nil {
			core = append(core, e)
		}
	}
	if isTest || len(core) > 0 {
		// One call, one result: its writes and its test run wait for the
		// same result, and settle reads it for both (a write in a test
		// command stands, since the failure is the tests').
		return pend(&pendingCall{core: core, background: isTest && inBackground(input)}), true
	}
	// Plain non-test, non-mutating shell commands stay out of the edit/test
	// events so routine ls/grep/git status calls never use their budget.
	at := p.effectiveAt(atMS)
	if !p.inWindow(at) {
		return nil, true
	}
	p.seq++
	ev := Event{Seq: p.seq, AtMS: at, Kind: KindCommand, Command: clipped, Source: source}
	return pend(&pendingCall{cmd: &ev}), true
}

type shellWrite struct{ file, kind string }

// shellSessionRoot stands for the working directory of a session whose
// records don't say it, so the recogniser can still place relative paths.
const shellSessionRoot = "/__session__"

// shellWrites is what a shell command changes in the work: the files the
// shared shell-write recogniser (internal/transcript, WP-1883) finds it
// writes (redirects, tee, cp/mv, sed -i, formatters, git apply, patch …), and
// the git commands that put back or take away changes (stash pop, restore,
// checkout --), so revert -> fail -> restore -> pass counts (audit 3780.4).
func (p *streamParser) shellWrites(command string) []shellWrite {
	var out []shellWrite
	add := func(file, kind string) {
		if file == "" || slices.ContainsFunc(out, func(w shellWrite) bool { return w.file == file }) {
			return
		}
		out = append(out, shellWrite{file, kind})
	}
	if f, k, ok := p.gitCodeMutation(command); ok {
		add(f, k)
	}
	cwd := transcript.ShellPosixDir(strings.TrimSpace(p.cwd))
	if !strings.HasPrefix(cwd, "/") {
		cwd = shellSessionRoot
	}
	cwd = path.Clean(cwd)
	files, _ := p.shell.EditFiles(command, cwd)
	for _, f := range files {
		if strings.HasSuffix(f, "/*") {
			// A write that names no file (git apply, patch, go fmt ./...).
			add("<shell:unnamed files>", "code")
			continue
		}
		rel := p.repoPath(f)
		add(rel, classifyFile(rel))
	}
	return out
}

// canonicalCall is a tool call as Waypoint's guard reads it: the shared
// per-harness normalizer (harness.NormalizeTool) gives its canonical tool
// name (Bash, Edit, Write, …) and input (command, file_path, file_paths,
// run_in_background), whatever shape the harness wrote it in: a Codex argv
// command (["bash","-lc","go test ./..."]), apply_patch run as a command or
// as its own tool, Antigravity's CommandLine and TargetFile. This parser
// keeps no tool-name or argument-key lists of its own (audit 4078.1, PR #756
// c9629); OpenCode, which the normalizer doesn't read, is mapped by
// openCodeCall the same way.
func canonicalCall(source, toolName string, raw json.RawMessage) (string, map[string]any) {
	raw = bytes.TrimSpace(raw)
	switch source {
	case "opencode":
		return openCodeCall(toolName, raw)
	case "antigravity":
		raw = unquoteAgyArgs(raw)
	}
	if len(raw) > 0 && raw[0] != '{' {
		// Codex's custom apply_patch tool carries the patch itself.
		var s string
		if json.Unmarshal(raw, &s) != nil {
			s = string(raw)
		}
		raw, _ = json.Marshal(map[string]string{"input": s})
	}
	name, args := harness.NormalizeTool(source, toolName, raw)
	var input map[string]any
	_ = json.Unmarshal(args, &input)
	return name, input
}

// openCodeCall maps OpenCode's tools (bash, edit, multiedit, write, patch)
// and their filePath to the canonical names and input.
func openCodeCall(toolName string, raw json.RawMessage) (string, map[string]any) {
	var in map[string]any
	_ = json.Unmarshal(raw, &in)
	str := func(k string) string { s, _ := in[k].(string); return s }
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "bash", "shell":
		return harness.ToolBash, map[string]any{"command": str("command")}
	case "edit", "multiedit":
		return harness.ToolEdit, map[string]any{"file_path": firstNonEmpty(str("path"), str("filePath"), str("file_path"))}
	case "write":
		return harness.ToolWrite, map[string]any{"file_path": firstNonEmpty(str("path"), str("filePath"), str("file_path"))}
	case "patch", "apply_patch":
		var paths []any
		if f := firstNonEmpty(str("path"), str("filePath"), str("file_path")); f != "" {
			paths = append(paths, f)
		}
		for _, f := range harness.ExtractPatchPaths(firstNonEmpty(str("patchText"), str("patch"), str("input"))) {
			paths = append(paths, f)
		}
		return harness.ToolEdit, map[string]any{"file_paths": paths}
	}
	return toolName, in
}

// editPaths is the files a canonical edit call names: file_paths when it
// names several (a patch), else file_path or notebook_path.
func editPaths(input map[string]any) []string {
	var out []string
	if list, ok := input["file_paths"].([]any); ok {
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
		if s, ok := input[k].(string); ok && strings.TrimSpace(s) != "" {
			return []string{s}
		}
	}
	return nil
}

// unquoteAgyArgs decodes the JSON-string-encoded values Antigravity's
// transcript logger writes for a call's arguments, before the normalizer
// reads them.
func unquoteAgyArgs(raw json.RawMessage) json.RawMessage {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return raw
	}
	for k, v := range m {
		if s, ok := v.(string); ok {
			m[k] = unquoteAgyArg(s)
		}
	}
	out, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return out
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

// applyClaudeResult settles a Claude Code call from its tool_result.
// is_error=false is Claude Code's record that a foreground command exited 0,
// unless its toolUseResult says it was cut off or sent to the background
// (cutOff); a call started in the background returns at once and says
// nothing of how its command ends. is_error=true with "Exit code N" first is
// a command that ran and failed; without it the call never ran or was cut
// off (a hook or the user refused it, it timed out), and what its text says
// is no test outcome, even when it names an exit code or a failure line.
func (p *streamParser) applyClaudeResult(callID string, isErr, cutOff bool, text string) {
	if callID == "" {
		return
	}
	c, ok := p.pending.take(callID)
	if !ok {
		return
	}
	var end runEnd
	body := text
	switch {
	case isErr:
		body, end = headedEnd(text)
	case !c.background && !cutOff:
		end.exit = new(int)
	}
	p.settle(c, callEnd{failed: isErr || outputIndicatesFailure(text, true), run: testOutcome(body, end),
		summary: failureSummary(text, nil), text: text})
}

// claudeCutOff reads a Claude Code record's toolUseResult for a command
// that didn't run to its end: one that timed out, was interrupted, or went
// to the background (the fields internal/transcript reads for the same).
// The record says it of its one result, so with more than one tool_result
// in the record it says nothing.
func claudeCutOff(raw json.RawMessage, blocks []claudeContentBlock) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return false
	}
	results := 0
	for _, b := range blocks {
		if b.Type == "tool_result" {
			results++
		}
	}
	if results != 1 {
		return false
	}
	var tr struct {
		Interrupted     bool   `json:"interrupted"`
		TimedOutAfterMs *int64 `json:"timedOutAfterMs"`
		BackgroundTask  string `json:"backgroundTaskId"`
	}
	if json.Unmarshal(raw, &tr) != nil {
		return false
	}
	return tr.Interrupted || tr.TimedOutAfterMs != nil || tr.BackgroundTask != ""
}

// inBackground reads Claude Code's run_in_background flag, which models
// sometimes pass as a string.
func inBackground(input map[string]any) bool {
	switch v := input["run_in_background"].(type) {
	case bool:
		return v
	case string:
		return v == "true"
	}
	return false
}

// callEnd is how a tool call ended, as its harness recorded it.
type callEnd struct {
	failed        bool       // the call failed: its edits weren't made, a plain command is a tool error
	run           runOutcome // what a test run in the call showed
	summary, text string
}

// settle records a call's result, the one way every harness does. A test
// run takes the outcome its result shows: failed, passed, or unknown when
// the result shows no test ending (audit 3949.2). A failed call's edits
// weren't made, except a write in a test command, which stands since the
// failure is the tests'; a failed plain command becomes a tool error.
func (p *streamParser) settle(c *pendingCall, end callEnd) {
	if c == nil {
		return
	}
	hasRun := slices.ContainsFunc(c.core, func(ev *Event) bool { return ev.Kind == KindTestRun })
	for _, ev := range c.core {
		switch {
		case ev.Kind == KindTestRun:
			switch end.run {
			case runFailed:
				ev.Failed, ev.FailedBy, ev.Output = true, end.summary, runExcerpt(end.text)
			case runUnknown:
				ev.Unsettled = true
			}
		case end.failed && !hasRun:
			ev.Failed, ev.FailedBy = true, end.summary
		}
	}
	if c.cmd != nil && end.failed {
		ev := *c.cmd
		ev.Kind = KindToolError
		ev.Failed = true
		ev.FailedBy = end.summary
		ev.Text = clipRunes(strings.TrimSpace(end.text), maxErrorRunes)
		p.addToolError(ev)
	}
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
	for _, words := range shellWords(cmd) {
		if isTestWords(words, depth) {
			return true
		}
	}
	return false
}

// isTestWords reports whether one simple command runs a test runner. Its
// assignments and wrappers, with their options (`env -i`, `time -p`,
// `timeout -s KILL 60`, `stdbuf -oL`, `sudo -u x`), and a shell's -c script
// past its options are read by the shared readers internal/transcript reads
// them with (transcript.StripParsed, transcript.ShellDashC), not a list of
// its own (PR #756 c9566).
func isTestWords(words []string, depth int) bool {
	fields := transcript.StripParsed(words)
	if len(fields) == 0 {
		return false
	}
	prog := path.Base(fields[0])
	rest := fields[1:]
	if transcript.Shells[prog] {
		if script, ok := transcript.ShellDashC(rest); ok {
			return isTestCommandDepth(script, depth+1)
		}
		return false
	}
	if strings.HasPrefix(prog, "python") {
		// python's own options read as the shared reader reads them:
		// -m pytest, -mpytest, -Im pytest, -W ignore -m pytest.
		head := transcript.HeadOf(fields)
		return head == "python -m pytest" || head == "python -m unittest"
	}
	switch prog {
	case "go":
		if len(rest) > 0 && rest[0] == "test" {
			return true
		}
	case "wp":
		if len(rest) > 0 {
			switch rest[0] {
			case "test":
				return true
			case "testsum":
				return testsumRuns(rest[1:])
			case "slot":
				// wp slot run NAME -- CMD runs CMD, and only that says whether
				// it is a test run: the slot's name doesn't (agents run builds
				// in the tests slot), and with no "--" it runs nothing (audit
				// 4051.3). The words after -- are the command as given.
				if len(rest) >= 2 && rest[1] == "run" {
					if idx := indexOf(rest, "--"); idx >= 0 && idx+1 < len(rest) && depth < 2 {
						return isTestWords(rest[idx+1:], depth+1)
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
	}
	return false
}

// testsumRuns reports whether wp testsum's arguments give it a command to
// run (wp testsum [FLAGS] [--] CMD…), which is a test suite by what wp
// testsum is for. With none, or "-", it only summarizes output it reads, and
// the run that made the output, if any, is a command of its own.
func testsumRuns(args []string) bool {
	cmd := firstPositionalArg(args, map[string]bool{"--format": true, "--repeat": true, "--base": true, "--keep-env": true})
	if i := indexOf(args, "--"); i >= 0 {
		return i+1 < len(args)
	}
	return cmd != "" && cmd != "-"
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

// shellWords is the words of each simple command in a shell line, those in
// $( ) substitutions included, as the shared shell parser (internal/
// transcript, which the guard and the write recogniser read with) reads
// them: quotes, heredoc bodies and here-strings the way bash does (PR #756
// c9540: a hand-written splitter took `<<<` for a heredoc and dropped the
// commands after it).
func shellWords(cmd string) [][]string {
	var out [][]string
	var walk func([]*transcript.ShellCmd)
	walk = func(cmds []*transcript.ShellCmd) {
		for _, c := range cmds {
			if len(c.Words) > 0 {
				out = append(out, c.Words)
			}
			for _, sub := range c.Subs {
				walk(sub)
			}
		}
	}
	walk(transcript.ParseShell(cmd))
	return out
}

// harnessExit reads the exit code a harness records for a shell call at the
// head of its output, and the output itself: Codex's JSON form
// {"output": …, "metadata": {"exit_code": N}}, or a first line such as
// "Exit code: 1" or "Process exited with code 0". ok is false when the
// output carries none, and body is then out.
func harnessExit(out string) (code int, body string, ok bool) {
	trimmed := strings.TrimSpace(out)
	if strings.HasPrefix(trimmed, "{") {
		var js struct {
			Output   string `json:"output"`
			Metadata *struct {
				ExitCode *int `json:"exit_code"`
			} `json:"metadata"`
		}
		if json.Unmarshal([]byte(trimmed), &js) == nil && js.Metadata != nil && js.Metadata.ExitCode != nil {
			return *js.Metadata.ExitCode, js.Output, true
		}
	}
	for _, line := range harnessHeader(trimmed) {
		if m := harnessExitRE.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			if c, err := strconv.Atoi(m[1]); err == nil {
				return c, out, true
			}
		}
	}
	return 0, out, false
}

// harnessHeader is the lines a harness writes ahead of a command's own
// output: Codex's block up to its "Output:" line ("Chunk ID: …", "Wall time:
// …", "Process exited with code N"), or else the first line alone.
func harnessHeader(out string) []string {
	lines := strings.SplitN(out, "\n", maxHeaderLines+1)
	for i, l := range lines[:min(len(lines), maxHeaderLines)] {
		if strings.TrimSpace(l) == "Output:" {
			return lines[:i]
		}
	}
	return lines[:1]
}

// runEnd is how a harness recorded a command ending: the exit code it
// keeps for it, or only that it ran to its end. The zero value is no record
// of an end.
type runEnd struct {
	exit  *int
	ended bool
}

// headedEnd is the end Claude Code and Codex record at the head of a shell
// call's output ("Exit code 1", "Process exited with code 0"), and the
// output past it. Only those harnesses write one there: another's output is
// the command's own, and its first line is not the harness's word.
func headedEnd(out string) (string, runEnd) {
	code, body, ok := harnessExit(out)
	if !ok {
		return out, runEnd{}
	}
	return body, runEnd{exit: &code}
}

// runOutcome is what a test run's result shows.
type runOutcome int

const (
	runUnknown runOutcome = iota
	runPassed
	runFailed
)

// testOutcome reads how a test run ended. Its harness's record of an end
// comes first: with none (a background start, a process still running, a
// call a hook or the user refused, one cut off or cancelled) the run is
// unknown, never a pass or a red phase, whatever its text says, a
// test-runner failure line included (audit 3949.2, 3987.1). Once the harness
// says it ended, a test-runner failure line fails it (`go test | tee` exits
// 0); past that its exit code decides, and with none recorded a failure
// count or the last exit status in its log fails it, and otherwise it passed.
//
// That is all it reads. Why a failed run failed (a test that caught the bug,
// or a test file that didn't parse) is a judgement, not something a
// harness records: guessing it from each runner's prose flipped between a
// false red and a false "no red" through five audit rounds (3780.7, 3987.4,
// 4018.1, 4036.1, 4051.2). The deterministic check counts every failed run
// after a test edit as red; the cross-family reviewer, which is asked to
// and sees each failed run's line in the timeline, judges whether that red
// phase was real (WP-1936: judgement goes to the other model family).
func testOutcome(body string, end runEnd) runOutcome {
	if end.exit == nil && !end.ended {
		return runUnknown
	}
	if hasStrictFailLine(body) ||
		end.exit != nil && *end.exit != 0 ||
		end.exit == nil && logShowsFailure(body) {
		return runFailed
	}
	return runPassed
}

// isTestFailLine is a line a test runner, or wp test / wp testsum, prints
// for a test that ran and failed.
func isTestFailLine(l string) bool {
	for _, marker := range testFailLines {
		if strings.HasPrefix(l, marker) {
			return true
		}
	}
	return pytestFailedRE.MatchString(l) || testsumFailedRE.MatchString(l)
}

func hasStrictFailLine(body string) bool {
	for _, line := range strings.Split(body, "\n") {
		l := strings.TrimSpace(line)
		for _, marker := range strictFailLines {
			if strings.HasPrefix(l, marker) {
				return true
			}
		}
	}
	return false
}

// logShowsFailure is a failure count or the last exit status a log prints,
// read only when the harness records no exit code of its own.
func logShowsFailure(body string) bool {
	if nonZeroFailuresRE.MatchString(body) {
		return true
	}
	code, ok := lastExitCode(body)
	return ok && code != 0
}

// outputIndicatesFailure checks command output for real test/command failures.
// Strict top-level test-runner failure lines always count. Past them, the
// exit code the harness records at the head of the output decides; an exit
// code printed further down is a log's (a subprocess, a -v test), and is
// trusted only when the harness records none, and then only the last one.
// When explicitExitZero is true (e.g. Claude Code explicitly set
// is_error=false), only the strict lines count, so passing logs that print
// "FAIL" or "exit status 1" do not manufacture a fake red phase.
func outputIndicatesFailure(out string, explicitExitZero bool) bool {
	if out == "" {
		return false
	}
	code, body, headed := harnessExit(out)
	switch {
	case hasStrictFailLine(body):
		return true
	case explicitExitZero:
		return false
	case headed:
		return code != 0
	}
	return logShowsFailure(body)
}

func lastExitCode(out string) (int, bool) {
	matches := exitCodeRE.FindAllStringSubmatch(out, -1)
	if len(matches) == 0 {
		return 0, false
	}
	code, err := strconv.Atoi(matches[len(matches)-1][1])
	return code, err == nil
}

// gitCodeMutation detects git commands that put changes back into or take
// them out of the work tree (git stash pop/apply, git restore, git checkout
// -- FILE), which the shell-write recogniser doesn't count as writes, so
// revert->fail->restore->pass verification counts as a code edit after a red
// test run (WP-1936, audit 3780.4).
func (p *streamParser) gitCodeMutation(cmd string) (file, fileKind string, ok bool) {
	for _, toks := range shellWords(cmd) {
		toks = transcript.StripParsed(toks)
		if len(toks) < 2 || path.Base(toks[0]) != "git" {
			continue
		}
		if len(toks) >= 3 && toks[1] == "stash" && (toks[2] == "pop" || toks[2] == "apply") {
			return "<shell:git stash " + toks[2] + ">", "code", true
		}
		if toks[1] == "restore" {
			for _, t := range toks[2:] {
				if !strings.HasPrefix(t, "-") && t != "--" {
					target := p.repoPath(t)
					return target, classifyFile(target), true
				}
			}
			return "<shell:git restore>", "code", true
		}
		if len(toks) >= 3 && toks[1] == "checkout" && slicesContains(toks[2:], "--") {
			for idx, t := range toks[2:] {
				if t == "--" && idx+3 < len(toks) {
					target := p.repoPath(toks[idx+3])
					return target, classifyFile(target), true
				}
			}
			return "<shell:git checkout>", "code", true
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

// runExcerpt is a failed test run's output as the reviewer reads it: whole
// when short, else its first lines up to maxRunHeadRunes and its last up to
// maxRunTailRunes. A compiler's or collector's error leads the output and a
// runner's verdict ends it, so the two ends show which made the run fail.
func runExcerpt(out string) string {
	var lines []string
	for l := range strings.SplitSeq(out, "\n") {
		if l = strings.TrimRight(l, " \t\r"); l != "" {
			lines = append(lines, clipRunes(l, 240))
		}
	}
	all := strings.Join(lines, "\n")
	if utf8.RuneCountInString(all) <= maxRunHeadRunes+maxRunTailRunes {
		return all
	}
	head, used := 0, 0
	for head < len(lines) && used+utf8.RuneCountInString(lines[head]) <= maxRunHeadRunes {
		used += utf8.RuneCountInString(lines[head]) + 1
		head++
	}
	tail, used := len(lines), 0
	for tail > head && used+utf8.RuneCountInString(lines[tail-1]) <= maxRunTailRunes {
		used += utf8.RuneCountInString(lines[tail-1]) + 1
		tail--
	}
	parts := append(slices.Clone(lines[:head]), fmt.Sprintf("… %d line(s) …", tail-head))
	return strings.Join(append(parts, lines[tail:]...), "\n")
}

// failureSummary names why a command failed, most telling first: a test
// that ran and failed, a syntax error, a package's failure line, then the
// exit code the harness recorded, then the last exit code a log printed.
func failureSummary(out string, exitCode *int) string {
	code, body, headed := harnessExit(out)
	lines := strings.Split(body, "\n")
	for _, first := range []func(string) bool{
		isTestFailLine,
		syntaxErrorRE.MatchString,
		func(l string) bool { return strings.HasPrefix(l, "FAIL\t") },
	} {
		for _, line := range lines {
			if l := strings.TrimSpace(line); first(l) {
				return clipRunes(l, 120)
			}
		}
	}
	if exitCode != nil && *exitCode != 0 {
		return "exit code " + strconv.Itoa(*exitCode)
	}
	if headed && code != 0 {
		return "exit code " + strconv.Itoa(code)
	}
	if c, ok := lastExitCode(body); ok && c != 0 {
		return "exit code " + strconv.Itoa(c)
	}
	if s := strings.TrimSpace(body); s != "" {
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

// relPath is a path a session or reviewer names, as a repository path. A
// relative path is the repository's own and stays whole (services/api/
// internal/x.go is not internal/x.go: audit 4078.7, PR #756 c9633). Only an
// absolute path outside a known working directory is cut, at the first
// top-level directory a repository of this kind has.
func relPath(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, `\`, "/"))
	if p == "" {
		return ""
	}
	if !strings.HasPrefix(p, "/") {
		for strings.HasPrefix(p, "./") {
			p = p[2:]
		}
		return p
	}
	for _, marker := range []string{"/internal/", "/cmd/", "/web/", "/e2e/", "/docs/", "/pkg/", "/scripts/"} {
		if idx := strings.Index(p, marker); idx >= 0 {
			return strings.TrimPrefix(p[idx:], "/")
		}
	}
	return p
}

// setCwd notes a record's working directory. The first one is the session's
// root, which repoPath cuts paths at; the current one follows the shell's cd
// and is where a command's relative paths are.
func (p *streamParser) setCwd(cwd string) {
	p.cwd = cwd
	if p.root == "" {
		if d := transcript.ShellPosixDir(strings.TrimSpace(cwd)); strings.HasPrefix(d, "/") {
			p.root = path.Clean(d)
		}
	}
}

// repoPath is relPath, with an absolute path under the session's root (the
// first working directory its records name, not the one it has cd'd to:
// audit 4091.2) cut to the part below it. A session whose records name none
// has the shell reader's stand-in root.
func (p *streamParser) repoPath(f string) string {
	f = strings.TrimSpace(strings.ReplaceAll(f, `\`, "/"))
	root := p.root
	if root == "" {
		root = shellSessionRoot
	}
	if rel, ok := strings.CutPrefix(f, strings.TrimSuffix(root, "/")+"/"); ok {
		f = rel
	}
	return relPath(f)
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
