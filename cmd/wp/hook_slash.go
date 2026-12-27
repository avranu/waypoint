package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/harness"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// wpCommands maps what may be typed after /wp to the command it is. The
// server's (core.SessionCommand) are the ones wpServerCommand names.
var wpCommands = map[string]string{
	"next": "next",
	"stop": "stop", "pause": "stop", "done": "stop",
	"continue": "continue", "resume": "continue",
	"status": "status",
	"keep":   "keep",
	"review": "review", "audit": "review",
	"help": "help",
	"btw":  "btw",
	"exe":  "exe", "exec": "exe",
}

// wpServerCommand: the server answers cmd.
func wpServerCommand(cmd string) bool {
	switch cmd {
	case "next", "stop", "continue", "status", "keep", "review":
		return true
	}
	return false
}

// unwrapHookPrompt strips known transport envelopes around a user prompt before
// slash-command matching: Claude Code <pasted_content>, T3 Code / WP Chat
// <USER_REQUEST> / <t3_code_instructions> / <wpc_instructions> /
// <wpc_orchestration_instructions> + <user_request> + trailing
// <runtime_info> / <pull_request_linking> / <workspace_folders>, and Claude
// Code <command-name> XML. Envelopes are unwrapped strictly only when they span
// the entire prompt with zero surrounding prose so quoted tags inside ordinary
// text can never trigger a slash command (WP-2795).
func unwrapHookPrompt(prompt string) string {
	p := strings.TrimSpace(core.UnwrapPasted(prompt))
	inEnvelope := false
	if inner, ok := unwrapExactTag(p, "USER_REQUEST"); ok {
		p = strings.TrimSpace(inner)
		inEnvelope = true
	}
	// Strip trailing runtime metadata tags appended by T3 Code / WP Chat
	// (<runtime_info>, <pull_request_linking>, <workspace_folders>).
	// When no outer envelope wraps the prompt (for example, T3 Code skips
	// <wpc_instructions> on bare `/` commands but still appends its runtime
	// block), only strip tags carrying the known T3/WP Chat runtime signatures
	// so literal text like `/wp btw check <runtime_info>foo</runtime_info>` is
	// preserved untouched.
	candidate, strippedCount, allKnownRuntime := stripTrailingRuntimeTags(p)
	unwrappedRequest := false
	for _, instrTag := range []string{"t3_code_instructions", "wpc_instructions", "wpc_orchestration_instructions"} {
		if rest, ok := stripLeadingExactTag(candidate, instrTag); ok {
			if inner, ok := unwrapExactTag(strings.TrimSpace(rest), "user_request"); ok {
				p = strings.TrimSpace(core.UnwrapPasted(inner))
				unwrappedRequest = true
			}
			break
		}
	}
	if !unwrappedRequest {
		if inner, ok := unwrapExactTag(candidate, "user_request"); ok {
			p = strings.TrimSpace(core.UnwrapPasted(inner))
		} else if strippedCount > 0 && (inEnvelope || allKnownRuntime) {
			p = candidate
		}
	}
	if cmd, ok := unwrapClaudeCommandXML(p); ok {
		return cmd
	}
	return p
}

func stripTrailingRuntimeTags(s string) (trimmed string, stripped int, allKnownRuntime bool) {
	cur := s
	allKnownRuntime = true
	for {
		matched := false
		for _, tag := range []string{"workspace_folders", "pull_request_linking", "runtime_info"} {
			if prefix, inner, ok := stripTrailingExactTagContent(cur, tag); ok {
				cur = strings.TrimSpace(prefix)
				stripped++
				if !isKnownRuntimeTagBody(tag, inner) {
					allKnownRuntime = false
				}
				matched = true
				break
			}
		}
		if !matched {
			break
		}
	}
	return cur, stripped, stripped > 0 && allKnownRuntime
}

func isKnownRuntimeTagBody(tag, inner string) bool {
	body := strings.TrimSpace(inner)
	switch tag {
	case "runtime_info":
		return strings.Contains(body, "running in T3 Code") || strings.Contains(body, "running in WP Chat")
	case "pull_request_linking":
		return strings.Contains(body, "link_pull_request")
	case "workspace_folders":
		return strings.HasPrefix(body, "This project spans several folders.")
	default:
		return false
	}
}

func unwrapExactTag(s, tag string) (string, bool) {
	open := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	if !strings.HasPrefix(s, open) || !strings.HasSuffix(s, closeTag) {
		return "", false
	}
	if len(s) < len(open)+len(closeTag) {
		return "", false
	}
	inner := s[len(open) : len(s)-len(closeTag)]
	if strings.Contains(inner, closeTag) {
		return "", false
	}
	return inner, true
}

func stripLeadingExactTag(s, tag string) (string, bool) {
	open := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	if !strings.HasPrefix(s, open) {
		return "", false
	}
	end := strings.Index(s[len(open):], closeTag)
	if end < 0 {
		return "", false
	}
	return s[len(open)+end+len(closeTag):], true
}

func stripTrailingExactTagContent(s, tag string) (prefix, inner string, ok bool) {
	open := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	if !strings.HasSuffix(s, closeTag) {
		return "", "", false
	}
	start := strings.LastIndex(s, open)
	if start < 0 {
		return "", "", false
	}
	inner = s[start+len(open) : len(s)-len(closeTag)]
	if strings.Contains(inner, closeTag) {
		return "", "", false
	}
	return s[:start], inner, true
}

func consumeLeadingExactTag(s, tag string) (inner, rest string, ok bool) {
	open := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	if !strings.HasPrefix(s, open) {
		return "", "", false
	}
	end := strings.Index(s[len(open):], closeTag)
	if end < 0 {
		return "", "", false
	}
	return s[len(open) : len(open)+end], s[len(open)+end+len(closeTag):], true
}

// unwrapClaudeCommandXML converts Claude Code's exact slash-command XML block
// (<command-message>...</command-message>, <command-name>/wp</command-name>,
// <command-args>...</command-args>, in any tag order) back into "/wp ..." when
// it spans the entire prompt with no surrounding prose.
func unwrapClaudeCommandXML(s string) (string, bool) {
	rest := strings.TrimSpace(s)
	if !strings.HasPrefix(rest, "<command-message>") && !strings.HasPrefix(rest, "<command-name>") && !strings.HasPrefix(rest, "<command-args>") {
		return "", false
	}
	var name, args string
	var seenName, seenMsg, seenArgs bool
	for rest != "" {
		var inner, after string
		var ok bool
		switch {
		case !seenName && strings.HasPrefix(rest, "<command-name>"):
			inner, after, ok = consumeLeadingExactTag(rest, "command-name")
			if !ok {
				return "", false
			}
			name = strings.TrimSpace(inner)
			seenName = true
		case !seenMsg && strings.HasPrefix(rest, "<command-message>"):
			_, after, ok = consumeLeadingExactTag(rest, "command-message")
			if !ok {
				return "", false
			}
			seenMsg = true
		case !seenArgs && strings.HasPrefix(rest, "<command-args>"):
			inner, after, ok = consumeLeadingExactTag(rest, "command-args")
			if !ok {
				return "", false
			}
			args = strings.TrimSpace(inner)
			seenArgs = true
		default:
			return "", false
		}
		rest = strings.TrimSpace(after)
	}
	if !seenName || !strings.HasPrefix(name, "/") {
		return "", false
	}
	if args == "" {
		return name, true
	}
	return name + " " + args, true
}

// slashCommandPrefixes lists the harness-qualified and bare prefixes accepted
// for Waypoint slash commands (Claude plugin /waypoint:*, Antigravity /skill:*,
// Codex /prompts:*, and bare /*).
var slashCommandPrefixes = []string{"/waypoint:", "/skill:", "/prompts:", "/"}

// matchSlashCommand checks whether prompt (after unwrapping transport
// envelopes) starts with name under any supported harness slash-command prefix
// (plus "$" when allowDollar is true, for Codex skills $do / $ralph), returning
// the trimmed argument string and true on a word-boundary match.
func matchSlashCommand(prompt, name string, allowDollar bool) (rest string, ok bool) {
	p := unwrapHookPrompt(prompt)
	tryPrefix := func(pref string) (string, bool) {
		tok := pref + name
		if len(p) >= len(tok) && strings.EqualFold(p[:len(tok)], tok) {
			after := p[len(tok):]
			if after == "" || strings.ContainsAny(after[:1], " \t\n") {
				return strings.TrimSpace(after), true
			}
		}
		return "", false
	}
	for _, pref := range slashCommandPrefixes {
		if r, matched := tryPrefix(pref); matched {
			return r, true
		}
	}
	if allowDollar {
		if r, matched := tryPrefix("$"); matched {
			return r, true
		}
	}
	return "", false
}

// isKeepCommand reports whether prompt invokes Waypoint's /keep command
// across any supported harness prefix (/keep, /waypoint:keep, /skill:keep,
// /prompts:keep).
func isKeepCommand(prompt string) bool {
	rest, ok := matchSlashCommand(prompt, "keep", false)
	return ok && rest == ""
}

// parseWpCommand reads a /wp prompt (including /waypoint:wp, /skill:wp, and
// Codex's /prompts:wp): the command ("" for an unknown one), the word typed
// for it, and what follows. ok is false for any other prompt.
func parseWpCommand(prompt string) (cmd, word, rest string, ok bool) {
	after, found := matchSlashCommand(prompt, "wp", false)
	if !found {
		return "", "", "", false
	}
	if after == "" {
		return "help", "", "", true
	}
	word, rest, _ = strings.Cut(after, " ")
	if i := strings.IndexAny(word, "\t\n"); i >= 0 {
		word, rest = after[:i], after[i+1:]
	}
	return wpCommands[strings.ToLower(word)], word, strings.TrimSpace(rest), true
}

// wpReviewKeyRE is a task key, as core.SessionReviewKey reads one.
var wpReviewKeyRE = lazyre.New(`^[A-Za-z][A-Za-z0-9]*-[0-9]+$`)

// wpReviewKey is the task key /wp review's rest starts with ("": none):
// the only thing typed after a server's command that goes to the server.
func wpReviewKey(rest string) string {
	f := strings.Fields(rest)
	if len(f) > 0 && wpReviewKeyRE.MatchString(f[0]) {
		return strings.ToUpper(f[0])
	}
	return ""
}

// isSessionCommand: the prompt is a /wp command, /keep, or a /ralph|/do
// control subcommand (status, stop, cancel, clear, help), so it is no work on
// a task and nothing for the agent.
func isSessionCommand(prompt string) bool {
	if _, _, _, ok := parseWpCommand(prompt); ok {
		return true
	}
	if _, rest, ok := parseLoopSlashCommand(prompt); ok {
		first, tail := splitNextShellToken(rest)
		switch strings.ToLower(first) {
		case "":
			return true
		case "help", "-h", "--help", "status", "stop", "cancel", "clear":
			return tail == ""
		}
	}
	return isKeepCommand(prompt)
}

const wpHelp = `Waypoint session commands. None starts a turn: the agent reads the /wp line and its answer with its next prompt.
Typed while the agent works, one waits for the turn to end (send now runs it at once, but moves the agent's running
command to the background); a plain message instead reaches the agent at its next tool call.
  /wp next            start the next task now (autopilot's 1-minute pace, not its 20-minute wait)
  /wp stop            leave this session alone: no next task, review, keep-warm ping, compaction or news (also /wp pause, /wp done)
  /wp continue        undo /wp stop (also /wp resume)
  /wp status          what Waypoint will do with this session next
  /wp review [KEY]    this session's review round (or KEY's): queued or running, signs it is moving, and when it should finish (also /wp audit)
  /wp keep            keep the session from autopilot's next step once (same as /keep)
  /wp btw MESSAGE     a note for the agent's next prompt or tool result
  /wp exe "COMMAND"   run a command in this session's directory and see the end of its output; the agent reads it too (a long run: how it ended)`

// sessionNote is what /wp btw or /wp exe left for the agent: it rides on
// the session's next prompt or the agent's next tool result, so the agent
// knows it before its next decision, and no turn of its own is spent on it.
type sessionNote struct {
	At   time.Time `json:"at"`
	Text string    `json:"text,omitempty"` // /wp btw
	Exe  *exeRun   `json:"exe,omitempty"`  // /wp exe
}

// exeRun is a /wp exe command as the agent is told of it.
type exeRun struct {
	Command string `json:"command"`
	Dir     string `json:"dir"`
	Log     string `json:"log"`
	// Status is the file its exit code goes to when it ends ("": Windows,
	// where it isn't kept); Exit the code when it ended within the hook.
	Status string        `json:"status,omitempty"`
	Pid    int           `json:"pid,omitempty"`
	Exit   *int          `json:"exit,omitempty"`
	Took   time.Duration `json:"took,omitempty"`
}

// noteMaxAge is how long an undelivered note waits.
const noteMaxAge = 24 * time.Hour

// notesHead starts what the agent is handed, so it reads it as the
// person's aside and not as a new request.
const notesHead = "From the person, typed with /wp while you worked (for your information: no new task, and needing no reply of its own):"

// addNote keeps n for session's next prompt or tool result, after any
// already waiting.
func (c *cli) addNote(session string, n *sessionNote) error {
	n.At = time.Now()
	return c.updateState(func(s *State) {
		if s.Notes == nil {
			s.Notes = map[string][]*sessionNote{}
		}
		for id, list := range s.Notes {
			if len(list) == 0 || time.Since(list[len(list)-1].At) >= noteMaxAge {
				delete(s.Notes, id)
			}
		}
		s.Notes[session] = append(s.Notes[session], n)
	})
}

// takeNotes is what waits for session, as the agent reads it, and forgets
// it: "" if nothing does. transcript is the session's: where it shows
// Claude Code kept the stopped /wp prompt and Waypoint's answer for the
// agent's next request (keptStopSince), the note would only repeat them,
// so only a /wp exe run that outlived its hook is told again, as it ended.
func (c *cli) takeNotes(session, transcript string) string {
	if session == "" || len(c.state.Notes[session]) == 0 {
		return ""
	}
	var list []*sessionNote
	_ = c.updateState(func(s *State) {
		list = s.Notes[session]
		delete(s.Notes, session)
	})
	var parts []string
	for _, n := range list {
		if n == nil || time.Since(n.At) >= noteMaxAge {
			continue
		}
		ranOn := n.Exe != nil && n.Exe.Exit == nil
		if !ranOn && keptStopSince(transcript, n.At) {
			continue
		}
		switch {
		case n.Exe != nil:
			parts = append(parts, n.Exe.forAgent(n.At))
		case n.Text != "":
			parts = append(parts, "- A note: "+n.Text)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return notesHead + "\n" + strings.Join(parts, "\n")
}

// keptTailBytes is how much of a transcript's end keptStopSince reads.
const keptTailBytes = 1 << 20

// keptStopSince: the transcript shows a prompt a hook stopped at or after
// at that Claude Code kept, so the prompt and the stop's reason go to the
// model with the session's next request (Claude Code 2.1.325, measured
// 2026-11-14; WP-ADR108). false when it can't be read: the note is then
// handed over itself, as a Claude Code that drops stopped prompts needs.
func keptStopSince(transcript string, at time.Time) bool {
	if !filepath.IsAbs(transcript) {
		return false
	}
	f, err := os.Open(transcript) // #nosec G304 -- the path Claude Code gave the hook
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return false
	}
	start := max(size-keptTailBytes, 0)
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return false
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 8<<20)
	since := at.Add(-2 * time.Second)
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.Contains(line, []byte(`"promptKept":true`)) {
			continue
		}
		var e struct {
			Timestamp time.Time `json:"timestamp"`
			Ending    *struct {
				Ending struct {
					Kind string `json:"kind"`
				} `json:"ending"`
				Kept bool `json:"promptKept"`
			} `json:"promptSubmitEnding"`
		}
		if json.Unmarshal(line, &e) == nil && e.Ending != nil && e.Ending.Kept &&
			e.Ending.Ending.Kind == "stopped_by_hook" && !e.Timestamp.Before(since) {
			return true
		}
	}
	return false
}

// exeAgentLines and exeAgentBytes bound the output the agent is handed of
// a /wp exe run; the log holds the rest.
const (
	exeAgentLines = 60
	exeAgentBytes = 6000
)

// forAgent tells the agent of the run: the command, where, its exit code
// as known now (a run that outlived the hook may have ended since), and
// the end of its output.
func (r *exeRun) forAgent(at time.Time) string {
	end := "still running when you were told (process " + strconv.Itoa(r.Pid) + ")"
	if r.Pid == 0 {
		end = "exit code unknown"
	}
	switch code, ok := r.exitCode(); {
	case r.Exit != nil:
		end = fmt.Sprintf("exit %d, took %s", *r.Exit, r.Took.Round(100*time.Millisecond))
	case ok:
		end = fmt.Sprintf("exit %d", code)
	}
	tail := exeTail(r.Log, exeAgentLines, exeAgentBytes)
	if tail == "" {
		tail = "(no output)"
	}
	return fmt.Sprintf("- They ran a command with /wp exe in %s at %s (%s):\n$ %s\n%s\n(whole output: %s)",
		r.Dir, at.Format("15:04"), end, r.Command, tail, r.Log)
}

// exitCode reads the code a run that outlived its hook left in its status
// file; false while it runs (or where none is kept).
func (r *exeRun) exitCode() (int, bool) {
	if r.Status == "" {
		return 0, false
	}
	raw, err := os.ReadFile(r.Status)
	if err != nil {
		return 0, false
	}
	code, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	return code, err == nil
}

// exeWait is how long /wp exe waits for its command before it leaves it
// running; within the hook's timeout (hookSlashTimeout).
var exeWait = 4 * time.Minute

// exeTail is how much of a command's output the person sees.
const (
	exeTailLines = 30
	exeTailBytes = 3000
)

// evalHookSlash evaluates UserPromptSubmit for /wp help, btw and exe, and
// hands what /wp btw and /wp exe left for the agent to any other prompt.
func evalHookSlash(c *cli, in hookEventInput) harness.Reply {
	if in.SessionID == "" {
		return harness.Reply{}
	}
	in.Prompt = unwrapHookPrompt(in.Prompt)
	p := strings.TrimSpace(in.Prompt)
	if mode, rest, ok := parseLoopSlashCommand(p); ok {
		rep := c.handleLoopSlash(in, mode, rest)
		if !rep.StopTurn {
			if note := c.takeNotes(in.SessionID, in.TranscriptPath); note != "" {
				rep.Context = joinParts(note, rep.Context)
			}
		}
		return rep
	}
	cmd, word, rest, ok := parseWpCommand(p)
	if !ok {
		if isKeepCommand(p) || core.IsKeepWarmPing(p) || p == "/compact" {
			return harness.Reply{}
		}
		if note := c.takeNotes(in.SessionID, in.TranscriptPath); note != "" {
			return harness.Reply{Event: harness.EventUserPromptSubmit, RawEvent: in.RawEvent, Context: note}
		}
		return harness.Reply{}
	}
	if wpServerCommand(cmd) {
		return harness.Reply{}
	}
	return harness.Reply{Event: harness.EventUserPromptSubmit, RawEvent: in.RawEvent, StopTurn: true, StopReason: c.slashAnswer(in, p, cmd, word, rest)}
}

// hookClaudeSlash handles UserPromptSubmit for /wp help, btw and exe, and
// hands what /wp btw and /wp exe left for the agent to any other prompt.
// Silent for everything else; local only, never an error.
func hookClaudeSlash(c *cli, stdin io.Reader, stdout io.Writer) {
	var in hookEventInput
	if err := json.NewDecoder(io.LimitReader(stdin, 4<<20)).Decode(&in); err != nil {
		return
	}
	if in.Harness == "" {
		in.Harness = "claude"
	}
	if c.agent == "" {
		if _, set := c.explicitAgent(); !set {
			c.agent = harness.ByName("claude").AgentIdentity()
		}
	}
	writeClaudeReply(stdout, evalHookSlash(c, in))
}

// slashAnswer runs a local /wp command and is the line the person sees.
func (c *cli) slashAnswer(in hookEventInput, prompt, cmd, word, rest string) string {
	switch cmd {
	case "help":
		return wpHelp
	case "btw":
		if rest == "" {
			return "Waypoint: nothing noted; type /wp btw and the note."
		}
		if err := c.addNote(in.SessionID, &sessionNote{Text: rest}); err != nil {
			return "Waypoint: the note wasn't kept: " + err.Error()
		}
		return "Waypoint: noted; the agent reads it with its next prompt or tool result."
	case "exe":
		if c.isPastedPrompt(in.SessionID, prompt) || unattendedEnv() {
			return "Waypoint: /wp exe runs only what a person types, in a session a person drives; nothing ran."
		}
		return c.runExe(in, unquoteCommand(rest))
	}
	return fmt.Sprintf("Waypoint: there's no /wp %s.\n%s", word, wpHelp)
}

// unattendedEnv: the session was started for a task, a follow-up or a
// runner job, where no person types (guardActive, less a person's own
// session autopilot drives: typing there is the person's).
func unattendedEnv() bool {
	return os.Getenv("WP_TASK") != "" || os.Getenv("WAYPOINT_FOLLOWUP") != "" || os.Getenv("WAYPOINT_UNATTENDED") == "1"
}

// unquoteCommand takes off the quotes around a whole command
// (/wp exe "make check"), and leaves any other quoting alone.
func unquoteCommand(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] && !strings.ContainsRune(s[1:len(s)-1], rune(s[0])) {
		return s[1 : len(s)-1]
	}
	return s
}

// exeTold ends what /wp exe shows the person.
const exeTold = "The agent reads this with its next prompt or tool result."

// runExe runs command with the shell in the session's directory, its
// output to a log file, and waits up to exeWait: the exit code and the end
// of the output, or where it goes on running. The run waits for the
// agent's next prompt or tool result (sessionNote), so it knows what was
// done before it decides anything more; no turn is spent on it.
func (c *cli) runExe(in hookEventInput, command string) string {
	if command == "" {
		return `Waypoint: nothing to run; type /wp exe "COMMAND".`
	}
	dir := in.Cwd
	if !filepath.IsAbs(dir) {
		return "Waypoint: the session's directory isn't known, so nothing ran."
	}
	logPath, f, err := exeLog(c.dir, in.SessionID)
	if err != nil {
		return "Waypoint: nothing ran: " + err.Error()
	}
	defer func() { _ = f.Close() }()
	run := &exeRun{Command: command, Dir: dir, Log: logPath}
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd", "/C", command) // #nosec G204 G702 -- the person typed it in their own session (/wp exe)
	} else {
		run.Status = logPath + ".exit"
		cmd = exec.Command("sh", "-c", `sh -c "$1"; c=$?; echo "$c" > "$2"; exit "$c"`, "wp-exe", command, run.Status) // #nosec G204 G702 -- as above
	}
	cmd.Dir, cmd.Stdout, cmd.Stderr, cmd.Stdin = dir, f, f, nil
	cmd.SysProcAttr = detachedProc()
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return "Waypoint: it didn't start: " + err.Error()
	}
	run.Pid = cmd.Process.Pid
	told := func(line string) string {
		if err := c.addNote(in.SessionID, &sessionNote{Exe: run}); err != nil {
			return line + "\nThe agent won't be told of it: " + err.Error()
		}
		return line + "\n" + exeTold
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	ctx, cancel := context.WithTimeout(context.Background(), exeWait)
	defer cancel()
	select {
	case err := <-done:
		code := 0
		var ee *exec.ExitError
		switch {
		case errors.As(err, &ee):
			code = ee.ExitCode()
		case err != nil:
			return "Waypoint: " + err.Error()
		}
		took := time.Since(start).Round(100 * time.Millisecond)
		run.Exit, run.Took = &code, took
		head := fmt.Sprintf("$ %s  (exit %d, %s; whole output: %s)", command, code, took, logPath)
		return told(strings.TrimRight(head+"\n"+exeTail(logPath, exeTailLines, exeTailBytes), "\n"))
	case <-ctx.Done():
		return told(fmt.Sprintf("$ %s  (still running after %s as process %d; its output goes on to %s)\n%s",
			command, exeWait, cmd.Process.Pid, logPath, exeTail(logPath, exeTailLines, exeTailBytes)))
	}
}

// exeLog makes the log file for a /wp exe run, under the config directory
// (dir; "": wp's own).
func exeLog(dir, session string) (string, *os.File, error) {
	if dir == "" {
		d, err := configDir()
		if err != nil {
			return "", nil, err
		}
		dir = d
	}
	d := filepath.Join(dir, "exe")
	if err := os.MkdirAll(d, 0o700); err != nil {
		return "", nil, err
	}
	pruneExeLogs(d)
	id := session
	if len(id) > 8 {
		id = id[:8]
	}
	path := filepath.Join(d, time.Now().Format("20060102-150405")+"-"+id+".log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) // #nosec G304 -- under wp's config directory
	return path, f, err
}

// pruneExeLogs removes /wp exe logs older than a week.
func pruneExeLogs(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > 7*24*time.Hour {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// exeTail is the end of the log: its last maxLines lines, at most
// maxBytes, marked when cut.
func exeTail(path string, maxLines, maxBytes int) string {
	raw, err := os.ReadFile(path) // #nosec G304 -- the log runExe wrote
	if err != nil {
		return ""
	}
	raw = bytes.TrimRight(raw, "\n")
	cut := false
	if len(raw) > maxBytes {
		raw, cut = raw[len(raw)-maxBytes:], true
		if i := bytes.IndexByte(raw, '\n'); i >= 0 {
			raw = raw[i+1:]
		}
	}
	lines := strings.Split(string(raw), "\n")
	if len(lines) > maxLines {
		lines, cut = lines[len(lines)-maxLines:], true
	}
	out := strings.Join(lines, "\n")
	if cut {
		out = "…\n" + out
	}
	return out
}
