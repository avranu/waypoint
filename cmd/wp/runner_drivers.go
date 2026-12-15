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

	"git.jmann.me/claude/waypoint/internal/harness"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

func (p *runnerProc) buildDriver(ctx context.Context, in agentJob, path, work string) (*cliDriver, error) {
	prompt := in.Prompt
	if in.Confine && !confinedCLIs[in.CLI] {
		return nil, fmt.Errorf("%s can't be confined to the checkout, so it isn't used on text others wrote (pull request reviews); use claude or opencode, or a provider model", in.CLI)
	}
	switch in.CLI {
	case "claude":
		return claudeDriver(in, prompt, work)
	case "codex":
		return codexDriver(in, prompt, work)
	case "opencode":
		return p.opencodeDriver(ctx, in, prompt, path, work), nil
	case "cursor":
		return cursorDriver(in, prompt, work)
	case "antigravity":
		return antigravityDriver(in, prompt, work)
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
	return []string{"--tools", "Read,Grep,Glob", "--permission-mode", "dontAsk",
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

type pollKind uint8

const (
	pollNone pollKind = iota
	pollWaitTool
	pollShellLoop
	pollBashWait
	pollRemoteStatus
)

func (k pollKind) String() string {
	switch k {
	case pollShellLoop:
		return "shell_loop"
	case pollWaitTool, pollBashWait:
		return "wait_tool"
	case pollRemoteStatus:
		return "status_poll"
	default:
		return ""
	}
}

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

func toolPollKind(name string, input map[string]any) pollKind {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case strings.ToLower(harness.ToolMonitor), "schedulewakeup", "sleep", "taskoutput", "bashoutput", "schedule":
		return pollWaitTool
	case strings.ToLower(harness.ToolBash), "shell":
		cmd, _ := input["command"].(string)
		return bashPollKind(cmd)
	}
	return pollNone
}

// bashPollKind classifies a Bash command for polling/wait circuit-breaker
// checks without false positives on quoted strings, log inspection commands,
// or local test-slot commands (wp slot, wp test, wp testsum).
func bashPollKind(cmd string) pollKind {
	return bashPollKindDepth(cmd, 0)
}

func bashPollKindDepth(cmd string, depth int) pollKind {
	if strings.TrimSpace(cmd) == "" || depth > 4 {
		return pollNone
	}
	hasLoop := bashHasLoopKeyword(cmd)
	var hasSleep, hasRemoteWatch, hasRemoteStatus bool
	var walk func(cmds []*guardCmd)
	walk = func(cmds []*guardCmd) {
		for _, sc := range cmds {
			for _, sub := range sc.Subs {
				walk(sub)
			}
			words := unwrapCommandWrappers(skipEnvPrefix(sc.Words))
			if len(words) == 0 {
				continue
			}
			prog := filepath.Base(words[0])
			switch prog {
			case "sleep":
				hasSleep = true
			case "watch":
				hasRemoteWatch = true
			case "gh":
				subs, watchFlag, logFlag := cmdSubwords(words[1:])
				if len(subs) >= 2 {
					two := subs[0] + " " + subs[1]
					switch two {
					case "run watch":
						hasRemoteWatch = true
					case "pr checks":
						if watchFlag {
							hasRemoteWatch = true
						} else {
							hasRemoteStatus = true
						}
					case "run view":
						// `gh run view --log` / `--log-failed` reads failure logs,
						// not status polling.
						if !logFlag {
							hasRemoteStatus = true
						}
					case "run list", "pr status":
						hasRemoteStatus = true
					}
				}
			case "wp":
				subs, _, _ := cmdSubwords(words[1:])
				if len(subs) >= 2 {
					two := subs[0] + " " + subs[1]
					switch two {
					case "pr wait", "ci wait", "request wait":
						hasRemoteWatch = true
					case "pr status", "ci status":
						hasRemoteStatus = true
					}
				}
			case "sh", "bash", "zsh", "dash":
				if script := shellDashCArg(words[1:]); script != "" {
					switch bashPollKindDepth(script, depth+1) {
					case pollShellLoop:
						hasLoop, hasSleep = true, true
					case pollBashWait:
						hasRemoteWatch = true
					case pollRemoteStatus:
						hasRemoteStatus = true
					}
				}
			}
		}
	}
	walk(parseShell(cmd))
	switch {
	case hasSleep && hasLoop:
		return pollShellLoop
	case hasSleep || hasRemoteWatch:
		return pollBashWait
	case hasRemoteStatus:
		return pollRemoteStatus
	default:
		return pollNone
	}
}

// unwrapCommandWrappers strips common POSIX/GNU wrapper utilities (timeout,
// nice, nohup, stdbuf, time, command, exec) so wrapped polling loops like
// `timeout 590 bash -c 'until ...; do sleep 5; done'` are inspected directly.
func unwrapCommandWrappers(words []string) []string {
	for range 6 {
		words = skipEnvPrefix(words)
		if len(words) == 0 {
			return nil
		}
		prog := filepath.Base(words[0])
		switch prog {
		case "nohup", "time", "command", "exec":
			i := 1
			for i < len(words) && strings.HasPrefix(words[i], "-") {
				a := words[i]
				if a == "--" {
					i++
					break
				}
				if prog == "command" && a != "-p" {
					// command -v / -V looks a program up; it doesn't run it.
					return nil
				}
				if prog == "exec" && a == "-a" {
					i += 2 // exec -a NAME: NAME is argv[0], not the program
					continue
				}
				i++
			}
			words = words[i:]
		case "nice":
			i := 1
			for i < len(words) && strings.HasPrefix(words[i], "-") {
				a := words[i]
				if a == "--" {
					i++
					break
				}
				if a == "-n" || a == "--adjustment" {
					i += 2
					continue
				}
				i++
			}
			words = words[i:]
		case "stdbuf":
			i := 1
			for i < len(words) && strings.HasPrefix(words[i], "-") {
				a := words[i]
				if a == "--" {
					i++
					break
				}
				if a == "-i" || a == "-o" || a == "-e" {
					i += 2
					continue
				}
				i++
			}
			words = words[i:]
		case "timeout":
			i := 1
			for i < len(words) && strings.HasPrefix(words[i], "-") {
				a := words[i]
				if a == "--" {
					i++
					break
				}
				if a == "-k" || a == "--kill-after" || a == "-s" || a == "--signal" {
					i += 2
					continue
				}
				i++
			}
			// Skip the mandatory DURATION positional argument after flags.
			if i < len(words) {
				i++
			}
			words = words[i:]
		default:
			return words
		}
	}
	return words
}

func skipEnvPrefix(words []string) []string {
	i := 0
	for i < len(words) {
		w := words[i]
		if w == "env" {
			i++
			for i < len(words) && strings.HasPrefix(words[i], "-") {
				i++
			}
			continue
		}
		if eq := strings.IndexByte(w, '='); eq > 0 && isShellIdent(w[:eq]) {
			i++
			continue
		}
		break
	}
	return words[i:]
}

func isShellIdent(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_' || (i > 0 && r >= '0' && r <= '9') {
			continue
		}
		return false
	}
	return true
}

func cmdSubwords(args []string) (subs []string, watchFlag, logFlag bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--watch" || a == "-w" {
			watchFlag = true
			continue
		}
		if a == "--log" || a == "--log-failed" {
			logFlag = true
			continue
		}
		switch a {
		case "-R", "--repo", "-p", "--project", "-C":
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		if len(subs) < 2 {
			subs = append(subs, a)
		}
	}
	return subs, watchFlag, logFlag
}

func shellDashCArg(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return ""
		}
		if a == "-c" || (strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], 'c')) {
			if i+1 < len(args) {
				return args[i+1]
			}
			return ""
		}
	}
	return ""
}

// bashHasLoopKeyword reports whether s contains an unquoted, uncommented shell
// loop keyword (while, until, or for) in command position.
func bashHasLoopKeyword(s string) bool {
	var inSingle, inDouble, escaped, inComment bool
	atCmdPos := true
	var tok strings.Builder
	flush := func() bool {
		if tok.Len() == 0 {
			return false
		}
		w := tok.String()
		tok.Reset()
		if atCmdPos {
			switch w {
			case "while", "until", "for":
				return true
			case "then", "do", "else", "elif", "if", "!":
				return false
			}
			if eq := strings.IndexByte(w, '='); eq > 0 && isShellIdent(w[:eq]) {
				return false
			}
			atCmdPos = false
		}
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inComment {
			if c == '\n' {
				inComment = false
				atCmdPos = true
			}
			continue
		}
		if escaped {
			escaped = false
			tok.WriteByte(c)
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			switch c {
			case '\\':
				escaped = true
			case '"':
				inDouble = false
			}
			continue
		}
		switch c {
		case '\\':
			escaped = true
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '#':
			if tok.Len() == 0 {
				inComment = true
			} else {
				tok.WriteByte(c)
			}
		case ' ', '\t', '\r':
			if flush() {
				return true
			}
		case '\n', ';', '&', '|', '(', ')', '{', '}':
			if flush() {
				return true
			}
			atCmdPos = true
		default:
			tok.WriteByte(c)
		}
	}
	return flush()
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
		c.total++
		c.open[id] = timedCall{what: excerpt(what, 120), start: now, waiter: waiter}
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

type claudeEvent struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	SessionID string `json:"session_id"`
	Message   struct {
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
	} `json:"usage"`
}

func claudeDriver(in agentJob, prompt, work string) (*cliDriver, error) {
	args := []string{"-p", "--output-format", "stream-json", "--verbose",
		"--setting-sources", "user", "--strict-mcp-config", "--settings", unattendedSettings}
	if in.Model != "" {
		args = append(args, "--model", in.Model)
	}
	if in.Effort != "" {
		args = append(args, "--effort", in.Effort)
	}
	if in.JSONSchema != "" {
		args = append(args, "--json-schema", in.JSONSchema)
	}
	if in.MaxBudgetUSD > 0 {
		args = append(args, "--max-budget-usd", strconv.FormatFloat(in.MaxBudgetUSD, 'f', 4, 64))
	}
	switch in.perm() {
	case "read":
		more, err := claudeReadArgs(work)
		if err != nil {
			return nil, err
		}
		args = append(args, more...)
	case "edit_run":
		args = append(args, "--permission-mode", "acceptEdits", "--allowedTools", "Read,Grep,Glob,Edit,Write,Bash")
	default:
		args = append(args, "--permission-mode", "acceptEdits")
	}
	var res *claudeEvent
	d := &cliDriver{args: args, stdin: prompt, isStream: true, calls: &callClock{}, env: map[string]string{runnerJobEnv: "1"}}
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
		case "assistant":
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
						resSig = strconv.FormatBool(c.IsError) + ":" + string(bytes.TrimSpace(c.Content))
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
		t := tokenUse{Input: res.Usage.Input + res.Usage.CacheCreation, Output: res.Usage.Output, CacheRead: res.Usage.CacheRead, CostUSD: res.TotalCostUSD}
		if res.IsError {
			return res.Result, nil, t, fmt.Errorf("claude reported an error: %s", excerpt(orStr(res.Result, res.Subtype), 300))
		}
		structured := res.StructuredOutput
		if string(structured) == "null" {
			structured = nil
		}
		if structured == nil && in.JSONSchema != "" {
			structured = jsonAnswer(res.Result)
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
			Type string `json:"type"`
			Item struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				Command  string `json:"command"`
				ExitCode *int   `json:"exit_code"`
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
				d.calls.end(id)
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
		if failure != "" && answer == "" {
			return "", nil, tokens, fmt.Errorf("codex reported an error: %s", excerpt(failure, 300))
		}
		if answer == "" {
			return "", nil, tokens, errors.New("codex ended without an answer")
		}
		return answer, jsonAnswer(answer), tokens, nil
	}
	return d, nil
}

// opencodeFlags: whether this version can print JSON events (--format) and
// its own log on standard error (--print-logs).
func (p *runnerProc) opencodeFlags(ctx context.Context, path string) (format, logs bool) {
	p.mu.Lock()
	known, format, logs := p.ocFormatKnown, p.ocFormat, p.ocLogs
	p.mu.Unlock()
	if known {
		return format, logs
	}
	out, _ := cliProbe(ctx, path, "run", "--help")
	format, logs = strings.Contains(out, "--format"), strings.Contains(out, "--print-logs")
	p.mu.Lock()
	p.ocFormatKnown, p.ocFormat, p.ocLogs = true, format, logs
	p.mu.Unlock()
	return format, logs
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
var opencodeUsageWords = []string{"usage limit", "quota", "out of usage", "spend limit", "credit balance", "insufficient balance", "insufficient credits"}

func (p *runnerProc) opencodeDriver(ctx context.Context, in agentJob, prompt, path, work string) *cliDriver {
	args := []string{"run", "--dir", work}
	if in.Model != "" {
		args = append(args, "--model", in.Model)
	}
	if in.ReadOnly {
		args = append(args, "--agent", "plan")
	}
	prompt = askForJSON(prompt, in.JSONSchema)
	d := &cliDriver{args: args, stdin: prompt, keepKeys: true}
	switch in.perm() {
	case "read":
		d.env = map[string]string{"OPENCODE_PERMISSION": `{"external_directory":"deny","edit":"deny","bash":"deny","webfetch":"deny"}`}
	case "edit":
		d.env = map[string]string{"OPENCODE_PERMISSION": `{"edit":"allow","bash":"deny","webfetch":"deny"}`}
	case "edit_run":
		d.env = map[string]string{"OPENCODE_PERMISSION": `{"edit":"allow","bash":"allow","webfetch":"deny"}`}
	}
	format, logs := p.opencodeFlags(ctx, path)
	if logs {
		d.args = append(d.args, "--print-logs", "--log-level", "WARN")
		d.errLine = opencodeOutOfUsage
	}
	if !format {
		d.finish = func(stdout []byte) (string, json.RawMessage, tokenUse, error) {
			text := strings.TrimSpace(ansiRE.ReplaceAllString(string(stdout), ""))
			if text == "" {
				return "", nil, tokenUse{}, errors.New("opencode ended without an answer")
			}
			return text, jsonAnswer(text), tokenUse{}, nil
		}
		return d
	}
	d.args = append(d.args, "--format", "json")
	d.isStream = true
	d.calls = &callClock{}
	var texts []string
	var tokens tokenUse
	var callN int
	d.line = func(line []byte, out *logSink) {
		var ev struct {
			Type string `json:"type"`
			Part struct {
				Text   string `json:"text"`
				Tool   string `json:"tool"`
				Tokens struct {
					Input  int64 `json:"input"`
					Output int64 `json:"output"`
					Cache  struct {
						Read int64 `json:"read"`
					} `json:"cache"`
				} `json:"tokens"`
				Cost  float64 `json:"cost"`
				State struct {
					Input map[string]any `json:"input"`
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
		switch ev.Type {
		case "text":
			texts = append(texts, ev.Part.Text)
			fmt.Fprintf(out, "%s\n", strings.TrimSpace(ev.Part.Text))
		case "tool_use":
			texts = nil
			h := hint(ev.Part.State.Input)
			fmt.Fprintf(out, "→ %s %s\n", ev.Part.Tool, h)
			callN++
			id := fmt.Sprintf("oc%d", callN)
			d.calls.beginTool(id, ev.Part.Tool, ev.Part.State.Input, h)
			d.calls.end(id)
		case "step_finish":
			tokens.add(tokenUse{Input: ev.Part.Tokens.Input, Output: ev.Part.Tokens.Output, CacheRead: ev.Part.Tokens.Cache.Read, CostUSD: ev.Part.Cost})
		case "error":
			fmt.Fprintf(out, "error: %s\n", ev.Error.Data.Message)
		}
	}
	d.finish = func([]byte) (string, json.RawMessage, tokenUse, error) {
		answer := strings.TrimSpace(strings.Join(texts, "\n"))
		if answer == "" {
			return "", nil, tokens, errors.New("opencode ended without an answer")
		}
		return answer, jsonAnswer(answer), tokens, nil
	}
	return d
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
	args := []string{"-p", "--output-format", "json", "--trust"}
	if in.Model != "" {
		args = append(args, "--model", in.Model)
	}
	if in.ReadOnly {
		args = append(args, "--mode", "ask")
	} else {
		args = append(args, "--force")
	}
	args = append(args, "--", prompt)
	d := &cliDriver{args: args}
	d.finish = func(stdout []byte) (string, json.RawMessage, tokenUse, error) {
		var res struct {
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
		lines := bytes.Split(bytes.TrimSpace(stdout), []byte("\n"))
		for i := len(lines) - 1; i >= 0; i-- {
			if json.Unmarshal(lines[i], &res) == nil && (res.Result != "" || res.IsError) {
				break
			}
		}
		if res.Result == "" && !res.IsError {
			return "", nil, tokenUse{}, errors.New("cursor-agent ended without an answer")
		}
		t := tokenUse{Input: res.Usage.Input + res.Usage.CacheWrite, Output: res.Usage.Output, CacheRead: res.Usage.CacheRead}
		if res.IsError {
			return res.Result, nil, t, fmt.Errorf("cursor-agent reported an error: %s", excerpt(res.Result, 300))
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
	} `json:"step_update"`
	Result *antigravityResult `json:"result"`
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
	if in.JSONSchema != "" {
		f := in.SchemaFile
		if f == "" {
			f = filepath.Join(work, "..", filepath.Base(work)+".schema.json")
		}
		if err := os.WriteFile(f, []byte(in.JSONSchema), 0o600); err != nil { // #nosec G304 G703 -- runner-owned schema path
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
	d.line = func(line []byte, out *logSink) {
		var ev antigravityStreamEvent
		if json.Unmarshal(line, &ev) != nil {
			fmt.Fprintf(out, "%s\n", line)
			return
		}
		if ev.ConversationID != "" {
			d.sessionID = ev.ConversationID
		}
		switch ev.Event {
		case "step_update":
			u := ev.StepUpdate
			if u == nil {
				return
			}
			if u.ConversationID != "" {
				d.sessionID = u.ConversationID
			}
			if u.TextDelta != "" {
				fmt.Fprintf(out, "%s", u.TextDelta)
			}
			if u.ToolName != "" && u.State == "ACTIVE" {
				fmt.Fprintf(out, "→ %s\n", u.ToolName)
				d.calls.begin(strconv.Itoa(u.StepIndex), u.ToolName)
			} else if u.ToolName != "" && u.State == "DONE" {
				d.calls.end(strconv.Itoa(u.StepIndex))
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
			return res.Response, nil, t, fmt.Errorf("antigravity reported an error: %s", excerpt(orStr(res.Error, orStr(res.Response, res.Status)), 300))
		}
		structured := res.StructuredOutput
		if string(structured) == "null" {
			structured = nil
		}
		if structured == nil && in.JSONSchema != "" {
			structured = jsonAnswer(res.Response)
		}
		return res.Response, structured, t, nil
	}
	return d, nil
}

var _ = exec.LookPath
