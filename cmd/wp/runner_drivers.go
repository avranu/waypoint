package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/strength"
	"git.jmann.me/claude/waypoint/internal/harness"
	"git.jmann.me/claude/waypoint/internal/lazyre"
	"git.jmann.me/claude/waypoint/internal/opencode"
)

func (p *runnerProc) buildDriver(ctx context.Context, in agentJob, path, work string) (*cliDriver, error) {
	prompt := in.Prompt
	if in.Confine && !confinedCLIs[in.CLI] {
		return nil, fmt.Errorf("%s can't be confined to the checkout, so it isn't used on text others wrote (pull request reviews); use claude or opencode, or a provider model", in.CLI)
	}
	if in.Confine && in.perm() != "read" {
		return nil, fmt.Errorf("%s with %q permission can't be confined to the checkout by CLI rules alone; read-only confinement requires permission \"read\" (OS-level Contained sandboxing is tracked in WP-2753)", in.CLI, in.perm())
	}
	switch in.CLI {
	case "claude":
		d, err := claudeDriver(in, prompt, work)
		if err != nil {
			return nil, err
		}
		if p.claudeExcludeDynamicFor(in) {
			d.args = append(d.args, "--exclude-dynamic-system-prompt-sections")
		}
		return d, nil
	case "codex":
		return codexDriver(in, prompt, work)
	case "opencode":
		return p.opencodeDriver(ctx, in, prompt, path, work)
	case "cursor":
		return cursorDriver(in, prompt, work)
	case "antigravity":
		d, err := antigravityDriver(in, prompt, work)
		if err != nil {
			return nil, err
		}
		if p.agyDisableSlashFor(in) {
			d.args = append(d.args, "--disable-slash-commands")
		}
		return d, nil
	}
	return nil, fmt.Errorf("unknown CLI %q", in.CLI)
}

// confinedCLIs are the CLIs whose read-only mode can be limited to the
// checkout (tested with a file planted outside it). codex's read-only sandbox
// still reads the whole disk, and cursor-agent's rules deny paths but can't
// allow the checkout alone (its sandbox covers commands, not its own reads),
// so a job that Confine marks (a pull request's text in the prompt) refuses
// them.
var confinedCLIs = map[string]bool{"claude": true, "opencode": true}

// removeEscapingLinks deletes the symbolic links in a checkout that point
// outside it (or nowhere), and returns their paths. Neither Claude Code's
// nor opencode's path rules look through a link.
func removeEscapingLinks(work string) ([]string, error) {
	root, err := filepath.EvalSymlinks(work)
	if err != nil {
		return nil, err
	}
	var gone []string
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if d.Type()&os.ModeSymlink == 0 {
			return nil
		}
		target, rerr := filepath.EvalSymlinks(path)
		if rerr == nil && (target == root || strings.HasPrefix(target, root+string(filepath.Separator))) {
			return nil
		}
		if err := os.Remove(path); err != nil { // #nosec G122
			return err
		}
		rel, _ := filepath.Rel(root, path)
		gone = append(gone, rel)
		return nil
	})
	return gone, err
}

// claudeReadArgs limits a read-only Claude Code to reading the checkout: only
// the three read tools exist, and the only paths they may use are under work;
// anything else is refused outright, not asked about (dontAsk).
func claudeReadArgs(work string) ([]string, error) {
	dir, err := filepath.EvalSymlinks(work)
	if err != nil {
		return nil, err
	}
	if strings.ContainsAny(dir, "()*?[]{}!\\") {
		return nil, fmt.Errorf("the checkout's path %q has characters Claude Code's permission rules treat as patterns", dir)
	}
	rule := func(tool string) string { return tool + "(/" + dir + "/**)" }
	return []string{"--tools", claudeReadTools, "--permission-mode", "dontAsk",
		"--allowedTools", rule("Read"), rule("Grep"), rule("Glob")}, nil
}

// askForJSON adds a request for JSON to a prompt, for CLIs without a
// schema option of their own.
func askForJSON(prompt, schema string) string {
	if schema == "" {
		return prompt
	}
	return prompt + "\n\nReply with only a JSON value that matches this JSON Schema, with no other text:\n" + schema
}

var fenceRE = lazyre.New("(?s)^\\s*```(?:json)?\\s*(.*?)\\s*```\\s*$")

// schemaRequired returns the top-level required property names declared by a JSON schema.
func schemaRequired(schema string) []string {
	var s struct {
		Required []string `json:"required"`
	}
	_ = json.Unmarshal([]byte(schema), &s)
	return s.Required
}

// runnerNoBashEnv marks a read-only runner job whose CLI tool list excludes
// shell/Bash (e.g. Claude Code launched with --tools Read,Grep,Glob or
// --tools ""). Unlike runnerReadJobEnv (which also covers Codex --sandbox
// read-only jobs that retain a shell), hooks use isNoBashRunnerJob to omit
// shell suggestions such as grep -n and wp code show (WP-2687).
const runnerNoBashEnv = "WAYPOINT_RUNNER_NO_BASH"

// isNoBashRunnerJob reports whether this hook is running inside a read-only
// runner job with no shell/Bash tool available (Claude read-only jobs marked
// by runnerNoBashEnv, or Antigravity read-only jobs where runnerReadOnlyEnv
// denies shell commands).
func isNoBashRunnerJob() bool {
	return os.Getenv(runnerNoBashEnv) != "" || os.Getenv(runnerReadOnlyEnv) != ""
}

// relaxAuditSchema relaxes nullable required fields ONLY for core.AuditSchema
// on non-strict JSON Schema CLI drivers (Claude Code and Antigravity). Other
// schemas (such as Scout's LeafSchemaJSON and DedupSchemaJSON, whose Go
// validators require every declared key even when null) are returned verbatim
// so their schema-to-validator contract stays exact (WP-2687).
func relaxAuditSchema(schema string) string {
	if schema != core.AuditSchema {
		return schema
	}
	return relaxNullableRequired(schema)
}

// relaxNullableRequired returns a JSON schema with nullable properties (those
// whose "type" array contains "null", used by OpenAI strict mode to mark
// optional fields) removed from their enclosing object's "required" list.
// Non-strict JSON Schema validators such as Claude Code's --json-schema reject
// answers that omit a property listed in "required", whereas OpenAI/Codex
// strict mode requires every property to be listed (WP-2687). Returns schema
// unchanged when it is not valid JSON or has no nullable required properties.
func relaxNullableRequired(schema string) string {
	var root any
	if err := json.Unmarshal([]byte(schema), &root); err != nil {
		return schema
	}
	changed := false
	isNullable := func(prop any) bool {
		m, ok := prop.(map[string]any)
		if !ok {
			return false
		}
		ts, ok := m["type"].([]any)
		if !ok {
			return false
		}
		for _, t := range ts {
			if s, ok := t.(string); ok && s == "null" {
				return true
			}
		}
		return false
	}
	var walk func(n any)
	walk = func(n any) {
		m, ok := n.(map[string]any)
		if !ok {
			return
		}
		props, _ := m["properties"].(map[string]any)
		if req, ok := m["required"].([]any); ok && len(props) > 0 {
			kept := make([]any, 0, len(req))
			for _, r := range req {
				name, _ := r.(string)
				if name != "" && isNullable(props[name]) {
					changed = true
					continue
				}
				kept = append(kept, r)
			}
			if len(kept) != len(req) {
				if len(kept) == 0 {
					delete(m, "required")
				} else {
					m["required"] = kept
				}
			}
		}
		for _, p := range props {
			walk(p)
		}
		if items, ok := m["items"]; ok {
			walk(items)
		}
		for _, k := range []string{"anyOf", "oneOf", "allOf"} {
			if alts, ok := m[k].([]any); ok {
				for _, a := range alts {
					walk(a)
				}
			}
		}
	}
	walk(root)
	if !changed {
		return schema
	}
	b, err := json.Marshal(root)
	if err != nil {
		return schema
	}
	return string(b)
}

// jsonAnswer is the JSON value in text (bare or in a code fence), if it is one.
func jsonAnswer(text string) json.RawMessage {
	t := strings.TrimSpace(text)
	if m := fenceRE.FindStringSubmatch(t); m != nil {
		t = m[1]
	}
	if json.Valid([]byte(t)) && (strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[")) {
		return json.RawMessage(t)
	}
	return nil
}

// normalizeStructuredOutput trims raw structured_output from a CLI result event
// and clears empty, null, or whitespace-only JSON string payloads so drivers
// fall back to text JSON extraction and catch empty JSONSchema outputs uniformly.
func normalizeStructuredOutput(raw json.RawMessage) json.RawMessage {
	structured := bytes.TrimSpace(raw)
	if len(structured) == 0 || string(structured) == "null" {
		return nil
	}
	if structured[0] == '"' {
		var s string
		if json.Unmarshal(structured, &s) == nil && strings.TrimSpace(s) == "" {
			return nil
		}
	}
	return structured
}

// emptyAnswerError marks a clean JSONSchema empty-output failure (distinct from
// a CLI crash or error event) so runAgentCLI can tag Result["empty_output"]=true
// for server-side unreadable classification (WP-2840, 6536.1).
type emptyAnswerError struct {
	msg string
}

func (e *emptyAnswerError) Error() string { return e.msg }

func emptyAnswerErr(cli string) error {
	return &emptyAnswerError{msg: cli + " ended without an answer"}
}

// hintMax caps one tool call's entry in the job log. The server keeps only the
// first 1 MB of a job's log, so one huge heredoc or prompt must not crowd out
// what follows. It is far above any ordinary command (WP-860).
const hintMax = 8000

// hint is what a tool call worked on, for the job's log: nearly all of it, on
// one line, with credentials hidden before any cut.
func hint(input map[string]any) string {
	for _, k := range []string{"file_path", "path", "command", "pattern", "url", "query", "description", "prompt"} {
		if s, ok := input[k].(string); ok && s != "" {
			s = redact(strings.Join(strings.Fields(s), " "))
			if r := []rune(s); len(r) > hintMax {
				return string(r[:hintMax]) + fmt.Sprintf("… [%d more characters not logged]", len(r)-hintMax)
			}
			return s
		}
	}
	return ""
}

func excerpt(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// callClock times an agent's tool calls, so a job that runs out of time
// can say where the time went (WP-1597): an hour spent waiting for a test
// slot and an hour spent on the work call for different fixes, and the log
// alone has no times in it. It also tracks currently open calls, consecutive
// byte-for-byte identical calls, and repeated polling/wait loops with no file
// edits or git progress for liveness/circuit-breaker checks.
type callClock struct {
	mu               sync.Mutex
	open             map[string]timedCall
	done             []timedCall
	total            int
	now              func() time.Time
	lastSig          string
	lastWhat         string
	lastSigID        string
	lastResultSig    string
	hasResultSig     bool
	streakStart      time.Time
	repeatRuns       int
	spinWhat         string
	pollShellLoops   int
	pollWaitCalls    int
	pollStatusCalls  int
	nonPollSincePoll int
	totalPollCalls   int
	pollLastWhat     string
	pollTripReason   string
	pollTrippedKind  pollKind
}

type timedCall struct {
	what   string
	start  time.Time
	took   time.Duration
	waiter bool // decided from the whole command when the call began, not from what
}

// slowCalls is how many ended calls the clock keeps, and slowCallMin the
// shortest worth naming.
const (
	slowCalls   = 3
	slowCallMin = 2 * time.Minute
)

// spinLoopLimit is how many consecutive byte-for-byte identical tool calls
// producing identical results (with no other tool calls or git progress in
// between) indicate a wedged spin loop. spinRapidWindow distinguishes tight
// non-error spin loops from slow legitimate status polling; repeated identical
// tool errors (is_error: true) trip regardless of pacing.
//
// pollShellLoopLimit, pollWaitToolLimit, and pollStatusLimit bound unattended
// polling/wait loops (Bash while/until/for+sleep loops, Monitor/sleep/watch
// calls, or repeated remote CI/PR status polls) with no intervening file edits
// or git progress (WP-2456). Vars for tests.
var (
	spinLoopLimit      = 15
	spinRapidWindow    = 5 * time.Minute
	pollShellLoopLimit = 3
	pollWaitToolLimit  = 10
	pollStatusLimit    = 15
	// nonPollResetWindow is how many consecutive non-poll tool calls (Read,
	// Grep, local tests, etc.) clear the polling-loop counters so scattered
	// waits across a long productive session never accumulate into a kill,
	// while tight/interleaved polling loops (e.g. Monitor + git status) still
	// trip deterministically.
	nonPollResetWindow = 10
	// pollStreakRecentWindow is the maximum number of non-poll tool calls
	// since the last poll for inPollStreak to stay true (withholding soft
	// work-limit grace only while actively polling, not permanently).
	pollStreakRecentWindow = 5
)

func isEditTool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case strings.ToLower(harness.ToolEdit), strings.ToLower(harness.ToolWrite),
		strings.ToLower(harness.ToolMultiEdit), strings.ToLower(harness.ToolNotebookEdit),
		"applypatch", "apply_patch", "patch",
		"write_file", "edit_file", "replace_file_content", "multi_replace_file_content":
		return true
	}
	return false
}

func toolCallSig(name string, input map[string]any) string {
	if name == "" || len(input) == 0 {
		return ""
	}
	b, err := json.Marshal(input)
	if err != nil {
		return ""
	}
	return name + ":" + string(b)
}

func (c *callClock) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *callClock) begin(id, what string) {
	name, rest, _ := strings.Cut(strings.TrimSpace(what), " ")
	var input map[string]any
	if name == "Bash" && rest != "" {
		input = map[string]any{"command": rest}
	}
	c.beginCall(id, what, "", isWaiterWhat(what), isEditTool(name), toolPollKind(name, input))
}

// beginTool records a tool call with its structured name and uncut input so
// waiter detection, exact spin-loop detection, and polling-loop detection all
// see the complete call.
func (c *callClock) beginTool(id, name string, input map[string]any, h string) {
	what := strings.TrimSpace(name + " " + h)
	c.beginCall(id, what, toolCallSig(name, input), toolIsWaiter(name, input), isEditTool(name), toolPollKind(name, input))
}

// beginSig opens call id. waiter says whether it runs a Waypoint waiter,
// decided by the caller from the call's whole input: what is cut for the log
// (hint, excerpt) and loses newlines, so it can't be parsed for that later.
func (c *callClock) beginSig(id, what, sig string, waiter bool) {
	name, rest, _ := strings.Cut(strings.TrimSpace(what), " ")
	var input map[string]any
	if name == "Bash" && rest != "" {
		input = map[string]any{"command": rest}
	}
	c.beginCall(id, what, sig, waiter, isEditTool(name), toolPollKind(name, input))
}

func (c *callClock) beginCall(id, what, sig string, waiter, isEdit bool, pk pollKind) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clock()
	if id != "" {
		if c.open == nil {
			c.open = map[string]timedCall{}
		}
		t, begun := c.open[id]
		if !begun {
			c.total++
			t.start = now
		}
		t.what, t.waiter = excerpt(what, 120), waiter
		c.open[id] = t
	}
	if sig != "" {
		if sig == c.lastSig {
			c.lastSigID = id
			c.lastWhat = excerpt(what, 120)
		} else {
			c.lastSig = sig
			c.lastWhat = excerpt(what, 120)
			c.lastSigID = id
			c.lastResultSig = ""
			c.hasResultSig = false
			c.streakStart = now
			c.repeatRuns = 0
			c.spinWhat = ""
		}
	} else {
		c.lastSig = ""
		c.lastWhat = ""
		c.lastSigID = ""
		c.lastResultSig = ""
		c.hasResultSig = false
		c.streakStart = time.Time{}
		c.repeatRuns = 0
		c.spinWhat = ""
	}
	c.recordPollLocked(isEdit, pk, what)
}

// openCall opens call id before what it does is known: it is timed and counted,
// but says nothing of polling or repetition until beginCall has its input.
func (c *callClock) openCall(id, what string) {
	if c == nil || id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, begun := c.open[id]; begun {
		return
	}
	if c.open == nil {
		c.open = map[string]timedCall{}
	}
	c.total++
	c.open[id] = timedCall{what: excerpt(what, 120), start: c.clock()}
}

// callFeed gives a clock the calls of a CLI that reports each one several
// times (started, updated, completed), the input perhaps not with the first.
type callFeed struct {
	clock  *callClock
	judged map[string]bool
}

// see records one report of call id. The clock judges a call once, when its
// input is there or the call is over; see says whether this report was that
// one.
func (f *callFeed) see(id, name string, input map[string]any, over bool) bool {
	if f.judged[id] {
		return false
	}
	cmd, _ := input["command"].(string)
	if !over && (len(input) == 0 || (name == harness.ToolBash && cmd == "")) {
		f.clock.openCall(id, name)
		return false
	}
	if f.judged == nil {
		f.judged = map[string]bool{}
	}
	f.judged[id] = true
	f.clock.beginTool(id, name, input, hint(input))
	return true
}

// callResultSig is a call's outcome as endResult compares it.
func callResultSig(failed bool, output string) string {
	return strconv.FormatBool(failed) + ":" + output
}

func (c *callClock) recordPollLocked(isEdit bool, pk pollKind, what string) {
	if isEdit {
		c.resetPollLocked()
		return
	}
	switch pk {
	case pollShellLoop:
		c.pollShellLoops++
		c.pollWaitCalls++
		c.totalPollCalls++
		c.nonPollSincePoll = 0
		c.pollLastWhat = excerpt(what, 120)
	case pollWaitTool, pollBashWait:
		c.pollWaitCalls++
		c.totalPollCalls++
		c.nonPollSincePoll = 0
		c.pollLastWhat = excerpt(what, 120)
	case pollRemoteStatus:
		c.pollStatusCalls++
		c.totalPollCalls++
		c.nonPollSincePoll = 0
		c.pollLastWhat = excerpt(what, 120)
	default:
		if c.pollShellLoops > 0 || c.pollWaitCalls > 0 || c.pollStatusCalls > 0 {
			c.nonPollSincePoll++
			if nonPollResetWindow > 0 && c.nonPollSincePoll >= nonPollResetWindow {
				c.resetPollLocked()
			}
		}
		return
	}
	if c.pollTripReason != "" {
		return
	}
	switch {
	case pollShellLoopLimit > 0 && c.pollShellLoops >= pollShellLoopLimit:
		c.pollTrippedKind = pollShellLoop
		c.pollTripReason = fmt.Sprintf("ran %d shell sleep/polling loops without editing files or committing (last: `%s`)", c.pollShellLoops, c.pollLastWhat)
	case pollWaitToolLimit > 0 && c.pollWaitCalls >= pollWaitToolLimit:
		c.pollTrippedKind = pollWaitTool
		c.pollTripReason = fmt.Sprintf("made %d polling/wait tool calls without editing files or committing (last: `%s`)", c.pollWaitCalls, c.pollLastWhat)
	case pollStatusLimit > 0 && c.pollStatusCalls >= pollStatusLimit:
		c.pollTrippedKind = pollRemoteStatus
		c.pollTripReason = fmt.Sprintf("made %d remote status-polling calls without editing files or committing (last: `%s`)", c.pollStatusCalls, c.pollLastWhat)
	}
}

func (c *callClock) resetPollLocked() {
	c.pollShellLoops = 0
	c.pollWaitCalls = 0
	c.pollStatusCalls = 0
	c.nonPollSincePoll = 0
	c.pollLastWhat = ""
	c.pollTripReason = ""
	c.pollTrippedKind = pollNone
}

// endResult finishes a tool call and compares its result signature against the
// previous identical call's result: spinWhat is armed only after the call's
// result arrives and matches, and only when the call is failing (is_error) or
// the streak occurred rapidly (inside spinRapidWindow), so slow legitimate
// non-error polling and calls whose results change are never killed.
func (c *callClock) endResult(id, resultSig string) {
	if c == nil {
		return
	}
	c.end(id)
	if id == "" || resultSig == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if id != c.lastSigID || c.lastSig == "" {
		return
	}
	now := c.clock()
	if !c.hasResultSig || resultSig != c.lastResultSig {
		c.lastResultSig = resultSig
		c.hasResultSig = true
		c.streakStart = now
		c.repeatRuns = 1
		c.spinWhat = ""
		return
	}
	c.repeatRuns++
	isErr := strings.HasPrefix(resultSig, "true:")
	if c.repeatRuns >= spinLoopLimit && (isErr || now.Sub(c.streakStart) < spinRapidWindow) {
		c.spinWhat = c.lastWhat
	}
}

func (c *callClock) resetSpin() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastSig = ""
	c.lastWhat = ""
	c.lastSigID = ""
	c.lastResultSig = ""
	c.hasResultSig = false
	c.streakStart = time.Time{}
	c.repeatRuns = 0
	c.spinWhat = ""
}

func (c *callClock) resetPoll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resetPollLocked()
}

func (c *callClock) pollTripped() (reason string, kind pollKind) {
	if c == nil {
		return "", pollNone
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pollTripReason, c.pollTrippedKind
}

func (c *callClock) pollActive() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pollShellLoops > 0 || c.pollWaitCalls > 0 || c.pollStatusCalls > 0
}

func (c *callClock) inPollStreak() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if pollStreakRecentWindow > 0 && c.nonPollSincePoll >= pollStreakRecentWindow {
		return false
	}
	return c.pollShellLoops >= 2 || c.pollWaitCalls >= 3 || c.pollStatusCalls >= 5
}

func (c *callClock) TotalPollCalls() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.totalPollCalls
}

// hasWaiter reports whether any currently open tool call is running a known
// Waypoint waiter command (wp pr wait, wp ci wait, wp request wait, wp slot,
// wp testsum, wp test), so silent server-held waits are never treated as hung.
func (c *callClock) hasWaiter() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, t := range c.open {
		if t.waiter {
			return true
		}
	}
	return false
}

func isWaiterWhat(what string) bool {
	cmd, ok := strings.CutPrefix(strings.TrimSpace(what), "Bash ")
	if !ok {
		return false
	}
	return isWaiterCmd(cmd)
}

// toolIsWaiter reports whether a tool call runs a Waypoint waiter, read from
// its whole uncut input.
func toolIsWaiter(name string, input map[string]any) bool {
	cmd, _ := input["command"].(string)
	return name == "Bash" && isWaiterCmd(cmd)
}

func isWaiterCmd(cmd string) bool {
	if strings.TrimSpace(cmd) == "" {
		return false
	}
	for _, sc := range parseShell(cmd) {
		if len(sc.Words) >= 2 && wpWaiter(&procEntry{args: sc.Words}) != "" {
			return true
		}
	}
	return false
}

func (c *callClock) spun() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.spinWhat
}

func (c *callClock) openCount() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.open)
}

// activeWhat names the currently open tool call(s) (earliest first), or "".
func (c *callClock) activeWhat() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.open) == 0 {
		return ""
	}
	running := make([]timedCall, 0, len(c.open))
	for _, t := range c.open {
		running = append(running, t)
	}
	sort.Slice(running, func(i, j int) bool { return running[i].start.Before(running[j].start) })
	var names []string
	for _, t := range running[:min(len(running), slowCalls)] {
		names = append(names, "`"+excerpt(t.what, 120)+"`")
	}
	return strings.Join(names, ", ")
}

// Total returns the number of tool calls started on this clock.
func (c *callClock) Total() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.total
}

func (c *callClock) end(id string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.open[id]
	if !ok {
		return
	}
	delete(c.open, id)
	if t.took = c.clock().Sub(t.start); t.took < slowCallMin {
		return
	}
	c.done = append(c.done, t)
	sort.SliceStable(c.done, func(i, j int) bool { return c.done[i].took > c.done[j].took })
	c.done = c.done[:min(len(c.done), slowCalls)]
}

// spent says where a stopped agent's time went: the calls it was in when it
// was stopped and the slowest that had ended. Empty when no call was slow.
func (c *callClock) spent() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	name := func(t timedCall) string {
		return fmt.Sprintf("%s in `%s`", t.took.Round(time.Minute), excerpt(t.what, 120))
	}
	var running []timedCall
	for _, t := range c.open {
		if t.took = c.clock().Sub(t.start); t.took >= slowCallMin {
			running = append(running, t)
		}
	}
	sort.Slice(running, func(i, j int) bool { return running[i].start.Before(running[j].start) })
	var parts []string
	if len(running) > 0 {
		var names []string
		for _, t := range running[:min(len(running), slowCalls)] {
			names = append(names, name(t))
		}
		parts = append(parts, "When stopped it had been "+strings.Join(names, ", and ")+".")
	}
	if len(c.done) > 0 {
		var names []string
		for _, t := range c.done {
			names = append(names, name(t))
		}
		parts = append(parts, "Its slowest calls that ended: "+strings.Join(names, "; ")+".")
	}
	return strings.Join(parts, " ")
}

// claudePromptCacheTTLEnv and claudeSubagentPromptCacheTTLEnv control Claude
// Code's ephemeral prompt-cache TTL ("5m" vs "1h"). Short-lived read-only -p
// runner jobs (reviews, audits, and Haiku panel/2nd-read/verify helpers) use
// "5m" so throwaway sessions do not pay the 1h cache-write surcharge (2x vs
// 1.25x input tokens; WP-2404). Guaranteed single-turn NoTools jobs (such as
// combine and thread replies) set claudeDisablePromptCachingEnv so unshared
// 1-call prompts pay 1.0x input instead of 1.25x cache write (WP-2488).
// Edit/edit_run sessions that may pause >5m on test slots keep the default TTL.
//
// claudeDisableAutoMemoryEnv and claudeRunnerSettings strip interactive
// scaffolding from headless `claude -p` runner jobs while keeping
// `--setting-sources user` so OAuth/subscription sign-ins, user env/auth
// helpers, and Waypoint's safety hooks continue to work (WP-2486). Both
// autoMemoryEnabled:false and CLAUDE_CODE_DISABLE_AUTO_MEMORY=1 are set for
// defense-in-depth across Claude Code versions; explicit `--tools` lists omit
// Agent/Skill/Monitor so personal agent_listing_delta and deferred interactive
// tools are not injected (verified live against claude 2.1.347 for WP-2486:
// under `--setting-sources user`, `--agents '{}'` left `~/.claude/agents/*.md`
// and agent_listing_delta in place, while omitting Agent from `--tools`
// removed them). TestClaudeDriverStripsInteractiveBloat pins both memory
// switches together.
const (
	claudePromptCacheTTLEnv         = "CLAUDE_CODE_PROMPT_CACHE_TTL"
	claudeSubagentPromptCacheTTLEnv = "CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL"
	claudeShortCacheTTL             = "5m"
	claudeDisablePromptCachingEnv   = "DISABLE_PROMPT_CACHING"
	claudeDisableAutoMemoryEnv      = "CLAUDE_CODE_DISABLE_AUTO_MEMORY"
	claudeRunnerBaseSettings        = `{"permissions":{"deny":` + unattendedDenyJSON + `},"autoMemoryEnabled":false}`
	claudeReadTools                 = "Read,Grep,Glob"
	claudeEditTools                 = "Read,Grep,Glob,Edit,Write"
	claudeEditRunTools              = "Read,Grep,Glob,Edit,Write,Bash"

	// claudeCodingCompactWindow raises the auto-compact window on headless
	// Claude runner coding sessions (edit / edit_run, including babysit and
	// assessor rounds) above a user's personal ~/.claude/settings.json
	// autoCompactWindow (and intentionally above the kit's 200k interactive
	// compact_window ceiling from WP-147, which triggers compaction around
	// 130k-166k and discards the 1h cached prefix 1-3x per single-round job;
	// WP-2487). Sonnet 5.5, Opus 5.5, and Fable 5.2 have flat-priced 1M
	// context windows with no >200k surcharge; 500k (~480k effective, as
	// measured by the opt-in live test) prevents premature compaction
	// thrashing while still bounding runaway sessions below 1M.
	claudeCodingCompactWindow = 500000

	// claudeHaikuCompactWindow keeps Claude Haiku 5.5 (both direct Haiku jobs
	// and Haiku subagents spawned inside Sonnet/Opus/Fable sessions) at an
	// ~80k effective window, safely below Haiku 5.5's 100k 5x long-context
	// pricing cliff (WP-2454, WP-2462, WP-2487).
	claudeHaikuCompactWindow = 100000
)

var claudeLegacyModelRE = lazyre.New(`(^|[-./:])claude-(?:[a-z]+-)?[34](?:$|[.\-@:])`)

func claudeModelBase(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if i := strings.IndexByte(m, '['); i >= 0 {
		m = strings.TrimSpace(m[:i])
	}
	return m
}

func isClaudeHaikuModel(model string) bool {
	return strings.Contains(claudeModelBase(model), "haiku")
}

// isClaudeLegacy200kModel reports whether model is a legacy 3.x/4.x Claude
// model whose context window is 200k, so it must not be raised past 200k.
func isClaudeLegacy200kModel(model string) bool {
	return claudeLegacyModelRE.MatchString(claudeModelBase(model))
}

// claudeRunnerSettings builds the single --settings JSON passed to headless
// Claude runner (-p) jobs (WP-2486, WP-2487). It starts from
// claudeRunnerBaseSettings (preserving unattendedSettings's tool deny rules and
// autoMemoryEnabled:false) and sets autoCompactWindow/modelSettings in
// flagSettings instead of passing --autocompact, because --autocompact
// overrides per-model settings (which would expose Haiku subagents to Haiku
// 5.5's 100k 5x cliff), whereas flagSettings overrides user settings (including
// per-model user overrides) while still letting
// modelSettings["claude-haiku-5-5"] cap Haiku at 100k.
func claudeRunnerSettings(in agentJob) string {
	var cfg map[string]any
	if err := json.Unmarshal([]byte(claudeRunnerBaseSettings), &cfg); err != nil {
		return claudeRunnerBaseSettings
	}
	modelSettings := map[string]any{}
	for _, haikuID := range discoveredClaudeHaiku5Models() {
		modelSettings[haikuID] = map[string]any{
			"autoCompactWindow": claudeHaikuCompactWindow,
		}
	}
	cfg["modelSettings"] = modelSettings
	switch {
	case isClaudeHaikuModel(in.Model):
		cfg["autoCompactWindow"] = claudeHaikuCompactWindow
	case in.perm() != "read" && !isClaudeLegacy200kModel(in.Model):
		cfg["autoCompactWindow"] = claudeCodingCompactWindow
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return claudeRunnerBaseSettings
	}
	return string(b)
}

// claudeExcludeDynamic reports whether the detected claude CLI supports
// --exclude-dynamic-system-prompt-sections, which moves per-checkout values
// (cwd, git status, env info) out of the system prompt into the first user
// message so read-only jobs across different temporary worktrees share the
// same system-prompt cache prefix (WP-2404). The flag is probed during
// detectCLIs at startup so job execution never spawns an extra probe process.
func (p *runnerProc) claudeExcludeDynamic() bool {
	if p == nil {
		return false
	}
	c := p.cliInfo("claude")
	return c != nil && c.excludeDynamic
}

// claudeExcludeDynamicFor reports whether in should pass
// --exclude-dynamic-system-prompt-sections: only tool-using read-only jobs
// that use 5m prompt caching benefit from it (NoTools jobs disable caching,
// WP-2488).
func (p *runnerProc) claudeExcludeDynamicFor(in agentJob) bool {
	return in.perm() == "read" && !in.NoTools && p.claudeExcludeDynamic()
}

type claudeEvent struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	SessionID string `json:"session_id"`
	Message   struct {
		// Model is "<synthetic>" on a message Claude Code wrote itself,
		// such as "Not logged in".
		Model   string `json:"model"`
		Content []struct {
			Type  string         `json:"type"`
			Text  string         `json:"text"`
			Name  string         `json:"name"`
			Input map[string]any `json:"input"`
			// A tool call's id, and on its result the call it answers.
			ID        string          `json:"id"`
			ToolUseID string          `json:"tool_use_id"`
			Content   json.RawMessage `json:"content"`
			IsError   bool            `json:"is_error"`
		} `json:"content"`
	} `json:"message"`
	IsError          bool            `json:"is_error"`
	Result           string          `json:"result"`
	StructuredOutput json.RawMessage `json:"structured_output"`
	TotalCostUSD     float64         `json:"total_cost_usd"`
	Usage            struct {
		Input         int64 `json:"input_tokens"`
		Output        int64 `json:"output_tokens"`
		CacheCreation int64 `json:"cache_creation_input_tokens"`
		CacheRead     int64 `json:"cache_read_input_tokens"`
		CacheDetails  struct {
			E5m int64 `json:"ephemeral_5m_input_tokens"`
			E1h int64 `json:"ephemeral_1h_input_tokens"`
		} `json:"cache_creation"`
	} `json:"usage"`
	ModelUsage map[string]struct {
		InputTokens              int64   `json:"inputTokens"`
		OutputTokens             int64   `json:"outputTokens"`
		CacheReadInputTokens     int64   `json:"cacheReadInputTokens"`
		CacheCreationInputTokens int64   `json:"cacheCreationInputTokens"`
		CacheWrite5mTokens       int64   `json:"cacheCreationEphemeral5mInputTokens"`
		CacheWrite1hTokens       int64   `json:"cacheCreationEphemeral1hInputTokens"`
		CostUSD                  float64 `json:"costUSD"`
	} `json:"modelUsage"`
	RateLimitInfo *claudeRateLimitInfo `json:"rate_limit_info"`
}

// errCLIError marks an error explicitly reported by a CLI's own structured
// error event/result (as opposed to a clean exit with empty output).
var errCLIError = errors.New("cli reported an error")

type cliReportedError struct{ msg string }

func (e cliReportedError) Error() string { return e.msg }
func (e cliReportedError) Unwrap() error { return errCLIError }

func cliErrf(format string, args ...any) error {
	return cliReportedError{msg: fmt.Sprintf(format, args...)}
}

func claudeTokenUse(res *claudeEvent) tokenUse {
	if res == nil {
		return tokenUse{}
	}
	cw := res.Usage.CacheCreation
	cw5 := res.Usage.CacheDetails.E5m
	cw1 := res.Usage.CacheDetails.E1h
	if cw5 == 0 && cw1 == 0 && len(res.ModelUsage) > 0 {
		for _, mu := range res.ModelUsage {
			cw5 += mu.CacheWrite5mTokens
			cw1 += mu.CacheWrite1hTokens
		}
	}
	if cw == 0 && (cw5 > 0 || cw1 > 0) {
		cw = cw5 + cw1
	}
	return tokenUse{
		Input:        res.Usage.Input + cw,
		Output:       res.Usage.Output,
		CacheRead:    res.Usage.CacheRead,
		CacheWrite:   cw,
		CacheWrite5m: cw5,
		CacheWrite1h: cw1,
		CostUSD:      res.TotalCostUSD,
	}
}

// claudePrimaryServedModel selects the primary concrete model ID served by a
// Claude headless run from res.ModelUsage (WP-2677). When multiple models ran
// (e.g. an Opus or Sonnet main turn plus Haiku subagents), it prefers keys
// matching requestedModel's family, breaking ties by highest costUSD then
// tokens. Context-window brackets like "[1m]" are stripped.
func claudePrimaryServedModel(res *claudeEvent, requestedModel string) string {
	if res == nil || len(res.ModelUsage) == 0 {
		return ""
	}
	wantFam := strength.Parse(requestedModel, "").Family
	type cand struct {
		id       string
		famMatch bool
		cost     float64
		tokens   int64
	}
	var best cand
	hasBest := false
	for rawID, mu := range res.ModelUsage {
		id := claudeModelBase(rawID)
		if id == "" {
			continue
		}
		famMatch := wantFam != "" && strength.Parse(id, "").Family == wantFam
		toks := mu.InputTokens + mu.OutputTokens + mu.CacheReadInputTokens + mu.CacheCreationInputTokens
		c := cand{id: id, famMatch: famMatch, cost: mu.CostUSD, tokens: toks}
		if !hasBest ||
			(c.famMatch && !best.famMatch) ||
			(c.famMatch == best.famMatch && c.cost > best.cost) ||
			(c.famMatch == best.famMatch && c.cost == best.cost && c.tokens > best.tokens) ||
			(c.famMatch == best.famMatch && c.cost == best.cost && c.tokens == best.tokens && c.id > best.id) {
			best = c
			hasBest = true
		}
	}
	return best.id
}

func claudeModelUsageMap(res *claudeEvent) map[string]map[string]any {
	if res == nil || len(res.ModelUsage) == 0 {
		return nil
	}
	out := make(map[string]map[string]any, len(res.ModelUsage))
	for rawID, mu := range res.ModelUsage {
		id := claudeModelBase(rawID)
		if id == "" {
			continue
		}
		cw5 := mu.CacheWrite5mTokens
		cw1 := mu.CacheWrite1hTokens
		if cw5 == 0 && cw1 == 0 && mu.CacheCreationInputTokens > 0 {
			cw5 = mu.CacheCreationInputTokens
		}
		out[id] = map[string]any{
			"input":          mu.InputTokens,
			"output":         mu.OutputTokens,
			"cache_write_5m": cw5,
			"cache_write_1h": cw1,
			"cache_read":     mu.CacheReadInputTokens,
			"cost_usd":       mu.CostUSD,
		}
	}
	return out
}

func claudeDriver(in agentJob, prompt, work string) (*cliDriver, error) {
	if in.Confine && in.perm() != "read" {
		return nil, fmt.Errorf("claude with %q permission can't be confined to the checkout by CLI rules alone; read-only confinement requires permission \"read\"", in.perm())
	}
	args := []string{"-p", "--output-format", "stream-json", "--verbose",
		"--setting-sources", "user", "--strict-mcp-config",
		"--disable-slash-commands", "--settings", claudeRunnerSettings(in)}
	if in.Model != "" {
		args = append(args, "--model", in.Model)
	}
	if in.Effort != "" {
		args = append(args, "--effort", in.Effort)
	}
	if in.JSONSchema != "" {
		args = append(args, "--json-schema", relaxAuditSchema(in.JSONSchema))
	}
	if in.MaxBudgetUSD > 0 {
		args = append(args, "--max-budget-usd", strconv.FormatFloat(in.MaxBudgetUSD, 'f', 4, 64))
	}
	if in.perm() == "read" && in.ResumeSession != "" {
		if !validResumeSessionID(in.ResumeSession) {
			return nil, fmt.Errorf("invalid resume session id %q", in.ResumeSession)
		}
		args = append(args, "--resume", in.ResumeSession)
	}
	env := map[string]string{
		runnerJobEnv:               "1",
		claudeDisableAutoMemoryEnv: "1",
	}
	switch in.perm() {
	case "read":
		env[runnerReadJobEnv] = "1"
		env[runnerNoBashEnv] = "1"
		if in.NoTools {
			args = append(args, "--tools", "", "--permission-mode", "dontAsk")
			env[claudeDisablePromptCachingEnv] = "1"
		} else {
			more, err := claudeReadArgs(work)
			if err != nil {
				return nil, err
			}
			args = append(args, more...)
			env[claudePromptCacheTTLEnv] = claudeShortCacheTTL
			env[claudeSubagentPromptCacheTTLEnv] = claudeShortCacheTTL
		}
	case "edit_run":
		args = append(args, "--tools", claudeEditRunTools, "--permission-mode", "acceptEdits", "--allowedTools", claudeEditRunTools)
	default:
		args = append(args, "--tools", claudeEditTools, "--permission-mode", "acceptEdits")
	}
	var res *claudeEvent
	var rq claudeRunnerQuota
	d := &cliDriver{args: args, stdin: prompt, isStream: true, calls: &callClock{}, env: env}
	d.servedModel = func() string { return claudePrimaryServedModel(res, in.Model) }
	d.modelUsage = func() map[string]map[string]any { return claudeModelUsageMap(res) }
	d.quota = func() claudeRunnerQuota { return rq }
	d.line = func(line []byte, out *logSink) {
		var ev claudeEvent
		if json.Unmarshal(line, &ev) != nil {
			fmt.Fprintf(out, "%s\n", line)
			return
		}
		if ev.SessionID != "" {
			d.sessionID = ev.SessionID
		}
		switch ev.Type {
		case "rate_limit_event":
			f5, f7 := parseClaudeRateLimitEvent(ev.RateLimitInfo)
			seenAt := claudeQuotaNow().UnixMilli()
			if f5 != nil {
				rq.FiveHour = f5
				rq.FiveHourAt = seenAt
			}
			if f7 != nil {
				rq.SevenDay = f7
				rq.SevenDayAt = seenAt
			}
		case "assistant":
			if len(ev.Message.Content) > 0 && ev.Message.Model != "<synthetic>" {
				d.spoke = true
			}
			for _, c := range ev.Message.Content {
				switch c.Type {
				case "text":
					if t := strings.TrimSpace(c.Text); t != "" {
						fmt.Fprintf(out, "%s\n", t)
					}
				case "tool_use":
					h := hint(c.Input)
					fmt.Fprintf(out, "→ %s %s\n", c.Name, h)
					d.calls.beginTool(c.ID, c.Name, c.Input, h)
				}
			}
		case "user":
			for _, c := range ev.Message.Content {
				if c.Type == "tool_result" {
					resSig := ""
					if len(c.Content) > 0 {
						resSig = callResultSig(c.IsError, string(bytes.TrimSpace(c.Content)))
					}
					d.calls.endResult(c.ToolUseID, resSig)
				}
			}
		case "result":
			res = &ev
		}
	}
	d.finish = func([]byte) (string, json.RawMessage, tokenUse, error) {
		if res == nil {
			return "", nil, tokenUse{}, errors.New("claude ended without an answer")
		}
		t := claudeTokenUse(res)
		if res.IsError {
			return res.Result, nil, t, cliErrf("claude reported an error: %s", excerpt(orStr(res.Result, res.Subtype), 300))
		}
		structured := normalizeStructuredOutput(res.StructuredOutput)
		if structured == nil && in.JSONSchema != "" {
			structured = jsonAnswer(res.Result)
		}
		if in.JSONSchema != "" && strings.TrimSpace(res.Result) == "" && len(structured) == 0 {
			return "", nil, t, emptyAnswerErr("claude")
		}
		return res.Result, structured, t, nil
	}
	return d, nil
}

func codexDriver(in agentJob, prompt, work string) (*cliDriver, error) {
	args := []string{"exec", "--json", "--skip-git-repo-check", "-C", work}
	sandbox := "workspace-write"
	if in.ReadOnly {
		sandbox = "read-only"
	}
	args = append(args, "--sandbox", sandbox)
	if in.perm() == "edit_run" {
		args = append(args, "-c", "sandbox_workspace_write.network_access=true")
	}
	if in.Model != "" {
		args = append(args, "-m", in.Model)
	}
	if in.JSONSchema != "" {
		f := in.SchemaFile
		if f == "" {
			f = filepath.Join(work, "..", filepath.Base(work)+".schema.json")
		}
		if err := os.WriteFile(f, []byte(in.JSONSchema), 0o600); err != nil { // #nosec G304 G703 -- runner-owned schema path
			return nil, err
		}
		args = append(args, "--output-schema", f)
	}
	args = append(args, "-")
	var answer string
	var tokens tokenUse
	var failure string
	var callN int
	d := &cliDriver{args: args, stdin: prompt, isStream: true, calls: &callClock{}}
	d.line = func(line []byte, out *logSink) {
		var ev struct {
			Type     string `json:"type"`
			ThreadID string `json:"thread_id"`
			Item     struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				Command  string `json:"command"`
				ExitCode *int   `json:"exit_code"`
				Output   string `json:"aggregated_output"`
				Changes  []struct {
					Path string `json:"path"`
				} `json:"changes"`
			} `json:"item"`
			Usage struct {
				Input     int64 `json:"input_tokens"`
				Cached    int64 `json:"cached_input_tokens"`
				Output    int64 `json:"output_tokens"`
				Reasoning int64 `json:"reasoning_output_tokens"`
			} `json:"usage"`
			Message string `json:"message"`
			Error   struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(line, &ev) != nil {
			fmt.Fprintf(out, "%s\n", line)
			return
		}
		if ev.ThreadID != "" {
			d.sessionID = ev.ThreadID
		}
		switch ev.Type {
		case "item.completed":
			switch ev.Item.Type {
			case "agent_message":
				answer = ev.Item.Text
				fmt.Fprintf(out, "%s\n", strings.TrimSpace(ev.Item.Text))
			case "command_execution":
				fmt.Fprintf(out, "$ %s\n", strings.Join(strings.Fields(ev.Item.Command), " "))
				callN++
				id := fmt.Sprintf("cx%d", callN)
				inMap := map[string]any{"command": ev.Item.Command}
				d.calls.beginTool(id, harness.ToolBash, inMap, hint(inMap))
				sig := ""
				if ev.Item.ExitCode != nil {
					sig = callResultSig(*ev.Item.ExitCode != 0, ev.Item.Output)
				}
				d.calls.endResult(id, sig)
			case "file_change":
				for _, c := range ev.Item.Changes {
					fmt.Fprintf(out, "→ edit %s\n", c.Path)
				}
				callN++
				id := fmt.Sprintf("cx%d", callN)
				d.calls.beginTool(id, harness.ToolEdit, nil, "")
				d.calls.end(id)
			}
		case "turn.completed":
			tokens.add(tokenUse{Input: ev.Usage.Input - ev.Usage.Cached, Output: ev.Usage.Output, CacheRead: ev.Usage.Cached})
		case "turn.failed", "error":
			msg := orStr(ev.Error.Message, ev.Message)
			if msg != "" && msg != failure {
				fmt.Fprintf(out, "error: %s\n", msg)
			}
			failure = orStr(msg, failure)
		}
	}
	d.finish = func([]byte) (string, json.RawMessage, tokenUse, error) {
		emptyAnswer := answer == "" || (in.JSONSchema != "" && strings.TrimSpace(answer) == "")
		if failure != "" && emptyAnswer {
			return "", nil, tokens, cliErrf("codex reported an error: %s", excerpt(failure, 300))
		}
		if emptyAnswer {
			if in.JSONSchema != "" {
				return "", nil, tokens, emptyAnswerErr("codex")
			}
			return "", nil, tokens, errors.New("codex ended without an answer")
		}
		return answer, jsonAnswer(answer), tokens, nil
	}
	return d, nil
}

type opencodeCLIOptions struct {
	format        bool
	logs          bool
	standalone    bool
	noDir         bool
	title         bool
	lowerLogLevel bool
}

// opencodeFlags probes which CLI flags this installed opencode version supports
// (v1 has --dir and uppercase --log-level WARN; v2 adds --standalone and
// --title, drops --dir in favor of working directory, and requires lowercase
// --log-level warn).
func (p *runnerProc) opencodeFlags(ctx context.Context, path string) opencodeCLIOptions {
	p.mu.Lock()
	known := p.ocFormatKnown
	opts := opencodeCLIOptions{
		format:        p.ocFormat,
		logs:          p.ocLogs,
		standalone:    p.ocStandalone,
		noDir:         p.ocNoDir,
		title:         p.ocTitle,
		lowerLogLevel: p.ocLowerLogLevel,
	}
	p.mu.Unlock()
	if known {
		return opts
	}
	out, _ := cliProbe(ctx, path, "run", "--help")
	opts.format = strings.Contains(out, "--format")
	opts.logs = strings.Contains(out, "--print-logs")
	opts.standalone = strings.Contains(out, "--standalone")
	opts.title = strings.Contains(out, "--title")
	opts.noDir = opts.standalone && !strings.Contains(out, "--dir")
	opts.lowerLogLevel = strings.Contains(out, "choices: all, trace, debug, info, warn") || strings.Contains(out, "<all|trace|debug|info|warn")
	p.mu.Lock()
	p.ocFormatKnown = true
	p.ocFormat = opts.format
	p.ocLogs = opts.logs
	p.ocStandalone = opts.standalone
	p.ocNoDir = opts.noDir
	p.ocTitle = opts.title
	p.ocLowerLogLevel = opts.lowerLogLevel
	p.mu.Unlock()
	return opts
}

// opencodeOutOfUsage reads a line of opencode's own log (--print-logs) and
// says when the model has refused for want of usage. opencode prints no
// event for it: OpenCode Zen's "Free usage limit reached" left the process
// waiting silently until the runner's 45-minute limit stopped it (WP-861), so
// a review's other-model chain stalled on its first entry. Only the main
// stream counts (small=true is the session-title call), and only a usage
// limit: opencode retries a busy provider itself.
func opencodeOutOfUsage(line []byte) error {
	s := string(line)
	if !strings.Contains(s, "level=ERROR") || !strings.Contains(s, `message="stream error"`) || !strings.Contains(s, "small=false") {
		return nil
	}
	msg := s
	if i := strings.Index(s, "error.error="); i >= 0 {
		msg = strings.TrimSpace(s[i+len("error.error="):])
		if u, err := strconv.Unquote(msg); err == nil {
			msg = u
		} else {
			msg = strings.Trim(msg, `"`)
		}
	}
	low := strings.ToLower(msg)
	if !slices.ContainsFunc(opencodeUsageWords, func(w string) bool { return strings.Contains(low, w) }) {
		return nil
	}
	return fmt.Errorf("opencode's model refused: %s", excerpt(strings.TrimPrefix(msg, "AI_APICallError: "), 300))
}

// opencodeUsageWords mark a provider's refusal for want of usage or credit,
// which waiting won't fix within the job.
var opencodeUsageWords = []string{"usage limit", "quota", "out of usage", "spend limit", "credit balance", "insufficient balance", "insufficient credits", "no_model_at_bar", "nothing at the quality bar"}

func (p *runnerProc) opencodeDriver(ctx context.Context, in agentJob, prompt, path, work string) (*cliDriver, error) {
	if in.Confine && in.perm() != "read" {
		return nil, fmt.Errorf("opencode with %q permission can't be confined to the checkout by CLI rules alone; read-only confinement requires permission \"read\"", in.perm())
	}
	flags := p.opencodeFlags(ctx, path)
	args := []string{"run"}
	if flags.standalone {
		args = append(args, "--standalone")
	}
	if !flags.noDir {
		args = append(args, "--dir", work)
	}
	model := strings.TrimSpace(in.Model)
	if opencode.DirectZen(model) {
		return nil, fmt.Errorf("direct OpenCode Zen model %q is not allowed; route through OpenLLMs (openllms/<model>) instead", model)
	}
	if provider, rest, named := strings.Cut(model, "/"); named && strings.TrimSpace(rest) == "" {
		return nil, fmt.Errorf("invalid opencode model %q: missing model name after %q", model, provider+"/")
	}
	openLLMsID, useOpenLLMs := openLLMsModelID(model)
	if useOpenLLMs {
		model = openLLMsProviderPrefix + openLLMsID
	}
	// Every run turns the Zen provider off (and OpenCode Go unless in.Model
	// explicitly names opencode-go/<model>), so no default or session-title
	// call can silently drain Zen or personal paid opencode-go quota. When
	// OpenLLMs is configured and in.Model is empty, explicitly route through
	// openllms/free (--model, config "model", and keepKeys=false) (WP-2883).
	var gateway *openLLMsConfig
	var routingProxy *openLLMsRoutingProxy
	if useOpenLLMs || model == "" {
		cfg, err := resolveOpenLLMsConfig()
		switch {
		case err == nil:
			if !useOpenLLMs {
				openLLMsID = strings.TrimPrefix(opencode.OpenLLMsFree, openLLMsProviderPrefix)
				useOpenLLMs = true
				model = opencode.OpenLLMsFree
			}
			routing := openLLMsRouting{
				PrimaryModel:    openLLMsID,
				Weakest:         strings.TrimSpace(in.GatewayWeakest),
				Paid:            strings.TrimSpace(in.GatewayPaid),
				Priority:        strings.TrimSpace(in.GatewayPriority),
				Exclude:         in.GatewayExclude,
				Families:        in.GatewayFamilies,
				ExcludeFamilies: in.GatewayExcludeFamilies,
			}
			if useOpenLLMs && routing.active() {
				px, perr := startOpenLLMsRoutingProxy(ctx, cfg, routing)
				if perr != nil {
					return nil, fmt.Errorf("openllms model %q: %w", model, perr)
				}
				routingProxy = px
				cfg = openLLMsConfig{BaseURL: px.baseURL, APIKey: px.token}
			}
			gateway = &cfg
		case useOpenLLMs:
			return nil, fmt.Errorf("openllms model %q: %w", model, err)
		}
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if in.ReadOnly {
		args = append(args, "--agent", "plan")
	}
	if flags.title {
		args = append(args, "--title", "waypoint")
	}
	prompt = askForJSON(prompt, in.JSONSchema)
	d := &cliDriver{args: args, stdin: prompt, keepKeys: !useOpenLLMs && in.perm() != "read", env: map[string]string{}}
	if routingProxy != nil {
		d.close = routingProxy.Close
		d.servedModel = routingProxy.servedModel
	}
	switch in.perm() {
	case "read":
		if in.NoTools {
			d.env["OPENCODE_PERMISSION"] = `{"*":"deny","external_directory":"deny","edit":"deny","bash":"deny","webfetch":"deny"}`
		} else {
			d.env["OPENCODE_PERMISSION"] = `{"*":"deny","read":"allow","grep":"allow","glob":"allow","list":"allow","external_directory":"deny","edit":"deny","bash":"deny","webfetch":"deny"}`
		}
	case "edit":
		d.env["OPENCODE_PERMISSION"] = `{"edit":"allow","bash":"deny","webfetch":"deny"}`
	case "edit_run":
		d.env["OPENCODE_PERMISSION"] = `{"edit":"allow","bash":"allow","webfetch":"deny"}`
	}
	cfgJSON, err := opencodeConfigJSONFor(gateway, openLLMsID, opencode.IsGo(model))
	if err != nil {
		if routingProxy != nil {
			routingProxy.Close()
		}
		return nil, fmt.Errorf("encode the config for opencode: %w", err)
	}
	d.env["OPENCODE_CONFIG_CONTENT"] = cfgJSON
	if flags.logs {
		level := "WARN"
		if flags.lowerLogLevel {
			level = "warn"
		}
		d.args = append(d.args, "--print-logs", "--log-level", level)
		d.errLine = opencodeOutOfUsage
	}
	if !flags.format {
		d.finish = func(stdout []byte) (string, json.RawMessage, tokenUse, error) {
			text := strings.TrimSpace(ansiRE.ReplaceAllString(string(stdout), ""))
			if text == "" {
				if pErr := routingProxy.lastErrorSummary(); pErr != "" {
					return "", nil, tokenUse{}, cliErrf("opencode reported an error: %s", excerpt(pErr, 300))
				}
				if in.JSONSchema != "" {
					return "", nil, tokenUse{}, emptyAnswerErr("opencode")
				}
				return "", nil, tokenUse{}, errors.New("opencode ended without an answer")
			}
			return text, jsonAnswer(text), tokenUse{}, nil
		}
		return d, nil
	}
	d.args = append(d.args, "--format", "json")
	d.isStream = true
	d.calls = &callClock{}
	var texts []string
	var tokens tokenUse
	var callN int
	var lastStreamErr string
	d.line = func(line []byte, out *logSink) {
		var ev struct {
			Type      string `json:"type"`
			SessionID string `json:"sessionID"`
			Part      struct {
				SessionID string `json:"sessionID"`
				Text      string `json:"text"`
				Tool      string `json:"tool"`
				Tokens    struct {
					Input  int64 `json:"input"`
					Output int64 `json:"output"`
					Cache  struct {
						Read int64 `json:"read"`
					} `json:"cache"`
				} `json:"tokens"`
				Cost  float64 `json:"cost"`
				State struct {
					Status string         `json:"status"`
					Input  map[string]any `json:"input"`
					Output string         `json:"output"`
					Error  string         `json:"error"`
				} `json:"state"`
			} `json:"part"`
			Error struct {
				Data struct {
					Message string `json:"message"`
				} `json:"data"`
			} `json:"error"`
		}
		if json.Unmarshal(line, &ev) != nil {
			fmt.Fprintf(out, "%s\n", line)
			return
		}
		if sid := orStr(ev.SessionID, ev.Part.SessionID); sid != "" {
			d.sessionID = sid
		}
		switch ev.Type {
		case "text":
			d.spoke = d.spoke || strings.TrimSpace(ev.Part.Text) != ""
			texts = append(texts, ev.Part.Text)
			fmt.Fprintf(out, "%s\n", strings.TrimSpace(ev.Part.Text))
		case "tool_use":
			texts = nil
			h := hint(ev.Part.State.Input)
			fmt.Fprintf(out, "→ %s %s\n", ev.Part.Tool, h)
			callN++
			id := fmt.Sprintf("oc%d", callN)
			name := ev.Part.Tool
			if name == "bash" {
				name = harness.ToolBash
			}
			d.calls.beginTool(id, name, ev.Part.State.Input, h)
			sig := ""
			if st := ev.Part.State; st.Status != "" {
				sig = callResultSig(st.Status == "error", st.Output+st.Error)
			}
			d.calls.endResult(id, sig)
		case "step_finish":
			tokens.add(tokenUse{Input: ev.Part.Tokens.Input, Output: ev.Part.Tokens.Output, CacheRead: ev.Part.Tokens.Cache.Read, CostUSD: ev.Part.Cost})
		case "error":
			if msg := strings.TrimSpace(ev.Error.Data.Message); msg != "" {
				lastStreamErr = msg
			}
			fmt.Fprintf(out, "error: %s\n", ev.Error.Data.Message)
		}
	}
	d.finish = func([]byte) (string, json.RawMessage, tokenUse, error) {
		answer := strings.TrimSpace(strings.Join(texts, "\n"))
		if answer == "" {
			if lastStreamErr != "" {
				return "", nil, tokens, cliErrf("opencode reported an error: %s", excerpt(lastStreamErr, 300))
			}
			if pErr := routingProxy.lastErrorSummary(); pErr != "" {
				return "", nil, tokens, cliErrf("opencode reported an error: %s", excerpt(pErr, 300))
			}
			if in.JSONSchema != "" {
				return "", nil, tokens, emptyAnswerErr("opencode")
			}
			return "", nil, tokens, errors.New("opencode ended without an answer")
		}
		return answer, jsonAnswer(answer), tokens, nil
	}
	return d, nil
}

// cursorReadRules is the .cursor/cli.json a read-only job's checkout gets:
// reading the checkout is all an audit needs, so every other tool is refused,
// as the gateway's cursor runner refuses them (WP-387). Ask mode
// alone isn't enough: cursor-agent still runs any command the person's own
// allowlist (~/.cursor/cli-config.json) or the repository's .cursor/cli.json
// allows, outside its sandbox (seen with 2026.10.22). A project file's
// permissions replace the user's, and the checkout's root is the only
// project file read with the checkout as the working directory.
//
// Reads are limited by naming what surrounds the checkout, level by level up
// to the root (WP-616). Cursor checks deny rules first and an allow rule can't
// carve a way back in, so Read(/**) would refuse the checkout too; its patterns
// have only * (any characters, slashes and dotfiles included), no negation.
// Links aren't looked through, which is why execAgent removes those that leave
// the checkout first. The rules file names all of this, so it is refused too;
// cursor-agent loads its own settings without going through Read. Other jobs'
// checkouts are refused even if they start later (cursorOtherJobs), but any
// other file created beside the checkout's ancestors after this runs isn't
// named: this narrows an audit's reach, it isn't the proven confinement a
// review needs (confinedCLIs).
func cursorReadRules(work string) ([]byte, error) {
	if runtime.GOOS == "windows" {
		return nil, errors.New("reads can't be limited on Windows, where other drives can't be listed and rules use backslashes")
	}
	abs, err := filepath.Abs(work)
	if err != nil {
		return nil, err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	deny := []string{"Write(**)", "Write(/**)", "Shell(*)", "WebFetch(*)", "Mcp(*:*)", "Read(" + filepath.Join(real, ".cursor", "cli.json") + ")"}
	others, err := cursorOtherJobs(real)
	if err != nil {
		return nil, err
	}
	deny = append(deny, others...)
	for child, dir := real, filepath.Dir(real); child != dir; child, dir = dir, filepath.Dir(dir) {
		names, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, e := range names {
			if e.Name() == filepath.Base(child) {
				continue
			}
			p := filepath.Join(dir, e.Name())
			if strings.Contains(e.Name(), "*") {
				return nil, fmt.Errorf("%s has a * in its name, which a rule can't say", p)
			}
			deny = append(deny, "Read("+p+")", "Read("+p+"/**)")
		}
	}
	type permissions struct {
		Allow []string `json:"allow"`
		Deny  []string `json:"deny"`
	}
	out, err := json.Marshal(struct {
		Permissions permissions `json:"permissions"`
	}{permissions{Allow: []string{}, Deny: deny}})
	return append(out, '\n'), err
}

// jobCheckoutName is the name execAgent's temporary directory gets: job<id>-…
var jobCheckoutName = lazyre.New(`^job([0-9]+)-`)

// cursorOtherJobs refuses every job checkout beside this one, whenever it
// starts: another job's id differs from this one at some digit or runs on
// past its end, and * can say both without reaching this checkout.
func cursorOtherJobs(real string) ([]string, error) {
	m := jobCheckoutName.FindStringSubmatch(filepath.Base(real))
	if m == nil {
		return nil, fmt.Errorf("%s isn't named job<id>-…, so other jobs' checkouts can't be refused", real)
	}
	id := m[1]
	var deny []string
	for i := 0; i <= len(id); i++ {
		for d := byte('0'); d <= '9'; d++ {
			if i == len(id) || id[i] != d {
				deny = append(deny, "Read("+filepath.Join(filepath.Dir(real), "job"+id[:i]+string(d))+"*)")
			}
		}
	}
	return deny, nil
}

// cursorEvent is a line of cursor-agent's stream-json output. A tool_call comes
// twice, started and completed, as a protobuf message in JSON: its tool is the
// one key that ends in ToolCall, beside plain fields such as toolCallId.
type cursorEvent struct {
	Type      string                     `json:"type"`
	Subtype   string                     `json:"subtype"`
	SessionID string                     `json:"session_id"`
	ChatID    string                     `json:"chat_id"`
	ChatIDCam string                     `json:"chatId"`
	CallID    string                     `json:"call_id"`
	ToolCall  map[string]json.RawMessage `json:"tool_call"`
	Message   struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"message"`
	IsError bool   `json:"is_error"`
	Result  string `json:"result"`
	// inputTokens leaves out the cache's reads and writes.
	Usage struct {
		Input      int64 `json:"inputTokens"`
		Output     int64 `json:"outputTokens"`
		CacheRead  int64 `json:"cacheReadTokens"`
		CacheWrite int64 `json:"cacheWriteTokens"`
	} `json:"usage"`
}

// cursorTools are the names the runner's clock knows cursor-agent's tools by.
var cursorTools = map[string]string{
	"shell": harness.ToolBash, "read": harness.ToolRead, "grep": harness.ToolGrep, "glob": harness.ToolGlob,
	"edit": harness.ToolEdit, "delete": harness.ToolEdit, "applyAgentDiff": harness.ToolEdit,
}

// tool is the call a tool_call line is about: its own name for the tool, its
// input, and (of a finished shell command) its outcome for endResult. The
// rest of a result holds timings, so it never repeats and isn't compared.
func (ev *cursorEvent) tool() (name string, input map[string]any, sig string) {
	for key, raw := range ev.ToolCall {
		n, ok := strings.CutSuffix(key, "ToolCall")
		if !ok {
			continue
		}
		var call struct {
			Args   map[string]any             `json:"args"`
			Result map[string]json.RawMessage `json:"result"`
		}
		if json.Unmarshal(raw, &call) != nil {
			return n, nil, ""
		}
		if n == "shell" {
			for _, outcome := range []string{"success", "failure"} {
				var res struct {
					ExitCode int    `json:"exitCode"`
					Stdout   string `json:"stdout"`
					Stderr   string `json:"stderr"`
				}
				if raw, ok := call.Result[outcome]; ok && json.Unmarshal(raw, &res) == nil {
					sig = callResultSig(outcome == "failure" || res.ExitCode != 0, res.Stdout+res.Stderr)
				}
			}
			// The other fields of a shell call are cursor-agent's own, some
			// different for every call.
			cmd, _ := call.Args["command"].(string)
			return n, map[string]any{"command": cmd}, sig
		}
		return n, call.Args, ""
	}
	return "", nil, ""
}

func cursorDriver(in agentJob, prompt, work string) (*cliDriver, error) {
	prompt = askForJSON(prompt, in.JSONSchema)
	if len(prompt) > 100<<10 {
		return nil, errors.New("this prompt is too long for cursor-agent, which takes it as an argument (limit 100 KB)")
	}
	if in.ReadOnly {
		if err := lockCursorTools(work); err != nil {
			return nil, fmt.Errorf("can't limit cursor-agent to reading: %w", err)
		}
	}
	args := []string{"-p", "--output-format", "stream-json", "--trust"}
	if in.Model != "" {
		args = append(args, "--model", in.Model)
	}
	if in.ReadOnly {
		args = append(args, "--mode", "ask")
	} else {
		args = append(args, "--force")
	}
	if in.ReadOnly && in.ResumeSession != "" {
		if !validResumeSessionID(in.ResumeSession) {
			return nil, fmt.Errorf("invalid resume session id %q", in.ResumeSession)
		}
		args = append(args, "--resume", in.ResumeSession)
	}
	args = append(args, "--", prompt)
	var res cursorEvent
	var gotResult bool
	d := &cliDriver{args: args, isStream: true, calls: &callClock{}}
	feed := callFeed{clock: d.calls}
	d.line = func(line []byte, out *logSink) {
		var ev cursorEvent
		if json.Unmarshal(line, &ev) != nil {
			fmt.Fprintf(out, "%s\n", line)
			return
		}
		if sid := orStr(ev.SessionID, orStr(ev.ChatID, ev.ChatIDCam)); sid != "" {
			d.sessionID = sid
		}
		switch ev.Type {
		case "assistant":
			for _, c := range ev.Message.Content {
				if t := strings.TrimSpace(c.Text); c.Type == "text" && t != "" {
					d.spoke = true
					fmt.Fprintf(out, "%s\n", t)
				}
			}
		case "tool_call":
			raw, input, sig := ev.tool()
			if raw == "" {
				return
			}
			over := ev.Subtype == "completed"
			if feed.see(ev.CallID, orStr(cursorTools[raw], raw), input, over) {
				fmt.Fprintf(out, "→ %s %s\n", raw, hint(input))
			}
			if over {
				d.calls.endResult(ev.CallID, sig)
			}
		case "result":
			res = ev
			gotResult = true
		}
	}
	d.finish = func([]byte) (string, json.RawMessage, tokenUse, error) {
		t := tokenUse{Input: res.Usage.Input + res.Usage.CacheWrite, Output: res.Usage.Output, CacheRead: res.Usage.CacheRead}
		if (res.Result == "" || (in.JSONSchema != "" && strings.TrimSpace(res.Result) == "")) && !res.IsError {
			if gotResult && in.JSONSchema != "" {
				return "", nil, t, emptyAnswerErr("cursor-agent")
			}
			return "", nil, t, errors.New("cursor-agent ended without an answer")
		}
		if res.IsError {
			return res.Result, nil, t, cliErrf("cursor-agent reported an error: %s", excerpt(res.Result, 300))
		}
		return res.Result, jsonAnswer(res.Result), t, nil
	}
	return d, nil
}

// lockCursorTools puts cursorReadRules in place of whatever .cursor/cli.json
// the checkout has (a link included), never writing outside the checkout.
func lockCursorTools(work string) error {
	rules, err := cursorReadRules(work)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(work)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if fi, err := root.Lstat(".cursor"); err == nil && !fi.IsDir() {
		if err := root.Remove(".cursor"); err != nil {
			return err
		}
	}
	if err := root.MkdirAll(".cursor", 0o750); err != nil {
		return err
	}
	file := filepath.Join(".cursor", "cli.json")
	if err := root.RemoveAll(file); err != nil {
		return err
	}
	f, err := root.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(rules); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

type antigravityStreamEvent struct {
	Event          string `json:"event"`
	ConversationID string `json:"conversation_id"`
	StepUpdate     *struct {
		ConversationID string `json:"conversation_id"`
		StepIndex      int    `json:"step_index"`
		State          string `json:"state"`
		StepType       string `json:"step_type"`
		TextDelta      string `json:"text_delta"`
		ToolName       string `json:"tool_name"`
		Error          string `json:"error"`
		// ToolInfo is the tool call in full: its parameters, and its output
		// once it is over.
		ToolInfo *struct {
			Name       string          `json:"name"`
			Parameters json.RawMessage `json:"parameters"`
			Output     string          `json:"output"`
			Error      *struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"tool_info"`
	} `json:"step_update"`
	Result *antigravityResult `json:"result"`
}

// tool is the call a step update is about: the name and input the runner's
// clock knows it by, and its outcome for endResult when the update has one.
func (ev *antigravityStreamEvent) tool() (name string, input map[string]any, sig string) {
	u := ev.StepUpdate
	if u.ToolInfo == nil {
		name, _ = harness.NormalizeTool("antigravity", u.ToolName, nil)
		return name, nil, ""
	}
	name, raw := harness.NormalizeTool("antigravity", u.ToolName, u.ToolInfo.Parameters)
	_ = json.Unmarshal(raw, &input)
	if e := u.ToolInfo.Error; e != nil {
		sig = callResultSig(true, e.Message)
	} else if u.ToolInfo.Output != "" {
		sig = callResultSig(false, u.ToolInfo.Output)
	}
	return name, input, sig
}

type antigravityResult struct {
	ConversationID   string          `json:"conversation_id"`
	Status           string          `json:"status"`
	Response         string          `json:"response"`
	Error            string          `json:"error"`
	StructuredOutput json.RawMessage `json:"structured_output"`
	Usage            struct {
		Input     int64 `json:"input_tokens"`
		Output    int64 `json:"output_tokens"`
		Thinking  int64 `json:"thinking_tokens"`
		CacheRead int64 `json:"cache_read_tokens"`
		Total     int64 `json:"total_tokens"`
	} `json:"usage"`
}

// agyReadGuard says why wp's guard hook might not be in agy's hooks.json as
// this wp installs it: a read job's only stop on writes and commands (tests
// swap it).
var agyReadGuard = func() error {
	path, err := antigravityHooksPath()
	if err != nil {
		return err
	}
	a := harness.ByName("antigravity")
	res, err := a.Install(path, harness.InstallOpts{Exe: hookExe(), KeepNoPrompts: true, DryRun: true})
	switch {
	case err != nil:
		return err
	case res.Changed:
		return errors.New("wp's Antigravity hooks, which keep it from writing, aren't installed or are out of date: run wp hook antigravity")
	case !harness.AntigravityHookEnabled(path):
		return errors.New("wp's Antigravity hooks are disabled in " + path + ": enable them or run wp hook antigravity")
	}
	return nil
}

// agyDisableSlashFor reports whether the runner's detected agy CLI supports
// --disable-slash-commands and this job is a non-plan edit job (in plan mode,
// --disable-slash-commands disables --mode plan in agy).
func (p *runnerProc) agyDisableSlashFor(in agentJob) bool {
	if p == nil || in.perm() == "read" {
		return false
	}
	c := p.cliInfo("antigravity")
	return c != nil && c.disableSlash
}

// antigravityDriver runs agy in print mode. The prompt goes in on stdin, as
// one stream-json user message, not as --print's argument: a process's
// arguments are readable by every user of the machine, and a job's prompt
// carries issue and pull-request text.
func antigravityDriver(in agentJob, prompt, work string) (*cliDriver, error) {
	msg, err := json.Marshal(map[string]any{"event": "user", "message": map[string]string{"role": "user", "content": prompt}})
	if err != nil {
		return nil, err
	}
	args := []string{"--output-format", "stream-json", "--input-format", "stream-json"}
	if in.Model != "" {
		args = append(args, "--model", in.Model)
	}
	if in.Effort != "" {
		args = append(args, "--effort", in.Effort)
	}
	if in.perm() == "read" && in.ResumeSession != "" {
		if !validResumeSessionID(in.ResumeSession) {
			return nil, fmt.Errorf("invalid resume session id %q", in.ResumeSession)
		}
		args = append(args, "--resume", in.ResumeSession)
	}
	if in.JSONSchema != "" {
		f := in.SchemaFile
		if f == "" {
			f = filepath.Join(work, "..", filepath.Base(work)+".schema.json")
		}
		if err := os.WriteFile(f, []byte(relaxAuditSchema(in.JSONSchema)), 0o600); err != nil { // #nosec G304 G703 -- runner-owned schema path
			return nil, err
		}
		args = append(args, "--json-schema", f)
	}
	env := map[string]string{runnerJobEnv: "1"}
	switch in.perm() {
	case "read":
		// Plan mode only asks the model to plan, and the sandbox only
		// boxes commands in: the user's allow rules still let it write.
		// wp's guard hook refuses every tool but reading for the job.
		if err := agyReadGuard(); err != nil {
			return nil, fmt.Errorf("antigravity can't run a read-only job here: %w", err)
		}
		args = append(args, "--mode", "plan", "--sandbox")
		env[runnerReadOnlyEnv] = "1"
	case "edit_run":
		args = append(args, "--mode", "auto")
	default:
		args = append(args, "--mode", "accept-edits")
	}

	var res *antigravityResult
	d := &cliDriver{args: args, stdin: string(msg) + "\n", isStream: true, calls: &callClock{}, env: env}
	if in.perm() == "read" && in.ResumeSession != "" {
		d.sessionID = in.ResumeSession
	}
	feed := callFeed{clock: d.calls}
	d.line = func(line []byte, out *logSink) {
		var ev antigravityStreamEvent
		if json.Unmarshal(line, &ev) != nil {
			fmt.Fprintf(out, "%s\n", line)
			return
		}
		// Only take top-level conversation_id from init/empty events so
		// subagent step_updates can never overwrite the root session ID.
		if ev.ConversationID != "" && (ev.Event == "init" || ev.Event == "") {
			d.sessionID = ev.ConversationID
		}
		switch ev.Event {
		case "step_update":
			u := ev.StepUpdate
			if u == nil {
				return
			}
			// Only fall back to step_update.ConversationID when no top-level
			// or init conversation ID has been seen yet: subagent step_updates
			// carry the subagent's ConversationID and must never overwrite the
			// root session ID retained for warm audit --resume.
			if u.ConversationID != "" && d.sessionID == "" {
				d.sessionID = u.ConversationID
			}
			if u.TextDelta != "" {
				d.spoke = d.spoke || u.StepType == "agent_response"
				fmt.Fprintf(out, "%s", u.TextDelta)
			}
			if over := u.State == "DONE"; u.ToolName != "" && (over || u.State == "ACTIVE") {
				// A subagent's steps are numbered from its own start.
				id := u.ConversationID + "/" + strconv.Itoa(u.StepIndex)
				name, input, sig := ev.tool()
				if feed.see(id, name, input, over) {
					fmt.Fprintf(out, "→ %s %s\n", u.ToolName, hint(input))
				}
				if over {
					d.calls.endResult(id, sig)
				}
			}
			if u.Error != "" {
				fmt.Fprintf(out, "error: %s\n", u.Error)
			}
		case "result":
			if ev.Result != nil {
				res = ev.Result
				if res.ConversationID != "" {
					d.sessionID = res.ConversationID
				}
			}
		}
	}
	d.finish = func([]byte) (string, json.RawMessage, tokenUse, error) {
		if res == nil {
			return "", nil, tokenUse{}, errors.New("antigravity ended without an answer")
		}
		u := res.Usage
		t := tokenUse{Input: u.Input, Output: agyOutputTokens(u.Input, u.CacheRead, u.Output, u.Thinking, u.Total), CacheRead: u.CacheRead}
		if res.Error != "" || (res.Status != "" && !strings.EqualFold(res.Status, "SUCCESS")) {
			return res.Response, nil, t, cliErrf("antigravity reported an error: %s", excerpt(orStr(res.Error, orStr(res.Response, res.Status)), 300))
		}
		structured := normalizeStructuredOutput(res.StructuredOutput)
		if structured == nil && in.JSONSchema != "" {
			structured = jsonAnswer(res.Response)
			if structured == nil {
				// Multiple JSON objects or prose braces: take the last object
				// carrying all schema-required keys; otherwise leave structured
				// nil for the server's decodeRunnerAnswerFit (WP-2566, WP-2617).
				structured = kernel.LastJSONObject(res.Response, schemaRequired(in.JSONSchema)...)
			}
		}
		if in.JSONSchema != "" && strings.TrimSpace(res.Response) == "" && len(structured) == 0 {
			return "", nil, t, emptyAnswerErr("antigravity")
		}
		return res.Response, structured, t, nil
	}
	return d, nil
}

var _ = exec.LookPath
