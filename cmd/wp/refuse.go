package main

import (
	"encoding/json"
	"os"
	"path"
	"strings"
	"time"
)

// hookRefusalFor is the nudge refusals (WP-1411), judged for one PreToolUse
// event: a Grok review that would be cut short (grok-cut-short), a
// pgrep/pkill that matches its own shell (pgrep-self), a worktree beside the
// main checkout (worktree-place) and a sleep on a running background task
// (task-wait) and a command that does nothing but print (noop-poll,
// WP-1443). kind is "" when none applies; only Bash calls are judged.
//
// They are emitted by the guard hook (hookClaudeGuard), not the nudge: Claude
// Code fails open when a hook runs past its timeout, and the nudge's is 2 s
// while the guard's is 10 s.
//
// The state c holds decides whether a no-op poll is refused at all (the
// agent has live children or the session a running background task) and what
// its text says; with c nil only a running background task counts.
func (c *cli) hookRefusalFor(in hookEventInput) (kind, text string) {
	return hookRefusalWith(in, func(cmd string) (string, string, bool) {
		return taskNudge(in.ToolName, cmd, "", c.callerOf(in.SessionID, in.AgentID))
	}, func() string { return c.noopRefusalText(in) })
}

// hookRefusalWith is hookRefusalFor with the task check supplied, so a caller
// that also needs the task note scans the task's output file once (WP-1398).
// task is called only for a foreground Bash call that passed the other checks
// and could be refused.
// noop is called only for a foreground call that does nothing but print; it
// returns the refusal text, or "" when the caller has nothing it could wait
// for, in which case the call is let through.
func hookRefusalWith(in hookEventInput, task func(cmd string) (kind, text string, deny bool), noop func() string) (kind, text string) {
	if in.ToolName != "Bash" {
		return "", ""
	}
	var ti struct {
		Command string  `json:"command"`
		Bg      bool    `json:"run_in_background"`
		Timeout float64 `json:"timeout"`
	}
	if json.Unmarshal(in.ToolInput, &ti) != nil || ti.Command == "" {
		return "", ""
	}
	if text := sessionHookForgeRefusal(ti.Command); text != "" {
		return "session-hook-forge", text
	}
	if text := grokCutShort(ti.Command, ti.Bg, ti.Timeout); text != "" {
		return "grok-cut-short", text
	}
	if text := pgrepSelfNudge(ti.Command); text != "" {
		return "pgrep-self", text
	}
	cwd := in.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	if text := worktreePlaceNudge(ti.Command, cwd); text != "" {
		return "worktree-place", text
	}
	if !ti.Bg && reSleep.MatchString(ti.Command) {
		if k, text, deny := task(ti.Command); k != "" && deny {
			return k, text
		}
	}
	if !ti.Bg && pureNoop(ti.Command) {
		if text := noop(); text != "" {
			return "noop-poll", text
		}
	}
	return "", ""
}

// countNudge counts one shown nudge or refusal of this kind in the state file.
// It runs after the hook's output is written, so it waits at most wait for the
// lock (hookCountWait): a slow wait would carry the run past its timeout and
// lose the output. A counter lost to a held lock is acceptable; it is a
// statistic.
func (c *cli) countNudge(kind string, wait time.Duration) {
	_ = c.updateStateWithin(wait, func(s *State) {
		if s.Nudges == nil {
			s.Nudges = map[string]*nudgeStat{}
		}
		st := s.Nudges[kind]
		if st == nil {
			st = &nudgeStat{}
			s.Nudges[kind] = st
		}
		st.Shown++
		st.Last = time.Now()
	})
}

// sessionHookForgeRefusal refuses Bash tool calls that directly invoke
// Waypoint's internal session-hook runners or send HTTP requests to
// /api/v1/sessions/hook (WP-2352). Only the harness itself invokes hooks;
// an agent running them from Bash could attempt to forge session events.
// It reads through the wrappers the guard reads through (env, timeout,
// nohup, nice, xargs, wp slot run…), root wrappers and sh -c / eval bodies,
// and refuses a fetch on a command line that names the hook path anywhere,
// such as in a variable it set first. A URL built out of pieces, or a script
// file that posts the event, is past what a static read of the command can
// see; the server refuses agent-bound tokens, and harness attestation for a
// person's own token is WP-2356.
func sessionHookForgeRefusal(command string) string {
	cmds := parseShell(command)
	if msg := sessionHookForgeCmds(cmds, 0); msg != "" {
		return msg
	}
	if strings.Contains(command, sessionHookPath) && hookFetches(cmds, 0) {
		return sessionHookFetchRefusal
	}
	return ""
}

const (
	sessionHookPath         = "/api/v1/sessions/hook"
	sessionHookFetchRefusal = "Waypoint refuses direct HTTP calls to `/api/v1/sessions/hook` from an agent shell: only the coding-agent harness may report session hook events (WP-2352)."
	sessionHookMaxDepth     = 8
)

// hookForgeWords is a command's words with its wrappers stripped.
func hookForgeWords(c *guardCmd) []string {
	g := &guard{}
	words := c.Words
	for range 4 {
		rest, _, _, _, _, h := g.unwrap(words, nil)
		if h != nil {
			// The guard refuses what it can't read; here fall back to the
			// words past their assignments so the checks below still run.
			rest = words
			for len(rest) > 0 && isAssignment(rest[0]) {
				rest = rest[1:]
			}
		}
		if len(rest) == 0 {
			return nil
		}
		switch path.Base(rest[0]) {
		case "sudo", "doas", "run0":
			args, _ := dropFlagsOpen(rest[1:], nil, "-u", "-g", "-C", "-D", "-h", "-p", "-r", "-t", "-T", "-U",
				"--user", "--group", "--chdir", "--host", "--prompt", "--role", "--type", "--other-user")
			words = args
			continue
		}
		return rest
	}
	return words
}

// shellBodies are the scripts a command runs as code: sh -c's string, eval's words.
func shellBodies(words []string) [][]*guardCmd {
	if len(words) == 0 {
		return nil
	}
	name, args := path.Base(words[0]), words[1:]
	switch {
	case name == "eval":
		return [][]*guardCmd{parseShell(strings.Join(args, " "))}
	case shellNames[name]:
		for i, a := range args {
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "c") && i+1 < len(args) {
				return [][]*guardCmd{parseShell(args[i+1])}
			}
		}
	}
	return nil
}

func sessionHookForgeCmds(cmds []*guardCmd, depth int) string {
	if depth > sessionHookMaxDepth {
		return ""
	}
	for _, c := range cmds {
		for _, sub := range c.Subs {
			if msg := sessionHookForgeCmds(sub, depth+1); msg != "" {
				return msg
			}
		}
		words := hookForgeWords(c)
		if len(words) == 0 {
			continue
		}
		bin := path.Base(words[0])
		args := words[1:]
		if bin == "wp" {
			// A global flag may take a value (`wp --server URL hook ...`), so
			// look for a `hook` word followed by a runner word anywhere.
			var rest []string
			for _, a := range args {
				if !strings.HasPrefix(a, "-") {
					rest = append(rest, a)
				}
			}
			for i := 0; i+1 < len(rest); i++ {
				if rest[i] != "hook" {
					continue
				}
				switch rest[i+1] {
				case "claude-event", "antigravity-event", "run":
					return "Waypoint refuses direct Bash calls to internal session-hook runners (`wp hook " + rest[i+1] + "`): only the coding-agent harness may report session hook events (WP-2352)."
				}
			}
		}
		if isFetcher(bin) || bin == "http" || bin == "httpie" {
			for _, a := range args {
				if strings.Contains(a, sessionHookPath) {
					return sessionHookFetchRefusal
				}
			}
		}
		for _, body := range shellBodies(words) {
			if msg := sessionHookForgeCmds(body, depth+1); msg != "" {
				return msg
			}
		}
	}
	return ""
}

// hookFetches: a command of cmds, through wrappers, substitutions and shell
// bodies, sends an HTTP request.
func hookFetches(cmds []*guardCmd, depth int) bool {
	if depth > sessionHookMaxDepth {
		return false
	}
	for _, c := range cmds {
		for _, sub := range c.Subs {
			if hookFetches(sub, depth+1) {
				return true
			}
		}
		words := hookForgeWords(c)
		if len(words) == 0 {
			continue
		}
		if bin := path.Base(words[0]); isFetcher(bin) || bin == "http" || bin == "httpie" {
			return true
		}
		for _, body := range shellBodies(words) {
			if hookFetches(body, depth+1) {
				return true
			}
		}
	}
	return false
}
