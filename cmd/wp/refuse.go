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
	if text := catastrophicRmRefusal(ti.Command); text != "" {
		return "catastrophic-rm", text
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
//
// It is a guardrail for the plain forms, not the boundary: no static read of
// a shell command can see a URL built from pieces or kept in a variable, a
// script file or an interpreter that posts the event. So it reads only what
// the command line itself runs: `wp hook <runner>` and a fetcher whose own
// argument names the hook path, through the guard's wrappers (env, timeout,
// nohup, nice, xargs, wp slot run…), root wrappers, substitutions and
// sh -c / eval bodies. It never refuses on the path merely appearing
// elsewhere in the line (4434.2). The boundary is the server: it refuses
// agent-bound tokens, and harness attestation for a person's own token in
// the agent's shell is WP-2356.
func sessionHookForgeRefusal(command string) string {
	return sessionHookForgeCmds(parseShell(command), 0)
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

// wpHookRunner names the session-hook runner a wp line's arguments run, or
// is "". It reads the words the way run dispatches them: wp has no global
// flags, so the command is the first word (after commandWords drops a
// leading issue/task and maps old names) and the hook subcommand the next.
// A `hook run` later among a command's own arguments (`wp comment WP-5 hook
// run`) runs nothing and isn't refused.
func wpHookRunner(args []string) string {
	words, _ := commandWords(args)
	if len(words) < 2 || findCommand(words[0]) != hookCmd {
		return ""
	}
	sub := hookCmd.sub(words[1])
	if sub == nil {
		return ""
	}
	switch sub.name {
	case "claude-event", "antigravity-event", "run":
		return sub.name
	}
	return ""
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
			if name := wpHookRunner(args); name != "" {
				return "Waypoint refuses direct Bash calls to internal session-hook runners (`wp hook " + name + "`): only the coding-agent harness may report session hook events (WP-2352)."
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

// catastrophicRmRefusal hard-denies shell commands that combine `cd /` (or
// `cd ~` / `cd $HOME` / bare `cd`) with recursive `rm`, or run recursive `rm`
// against root, home, dot, parent, or an unanchored shell variable (such as
// `cd / && rm -rf "$tmp"` or `rm -rf "$var"` / `rm -rf /tmp/$var`) where an
// empty, dot, or slash value could wipe the filesystem (WP-2988).
func catastrophicRmRefusal(command string) string {
	return catastrophicRmCmds(parseShell(command), 0, "")
}

func catastrophicRmCmds(cmds []*guardCmd, depth int, riskyDir string) string {
	if depth > sessionHookMaxDepth {
		return ""
	}
	for _, c := range cmds {
		for _, sub := range c.Subs {
			if msg := catastrophicRmCmds(sub, depth+1, riskyDir); msg != "" {
				return msg
			}
		}
		words := hookForgeWords(c)
		if len(words) == 0 {
			continue
		}
		bin := path.Base(words[0])
		args := words[1:]
		if bin == "cd" {
			target := ""
			endOpts := false
			for _, a := range args {
				if !endOpts && a == "--" {
					endOpts = true
					continue
				}
				if !endOpts && strings.HasPrefix(a, "-") && a != "-" {
					continue
				}
				target = strings.TrimSpace(a)
				break
			}
			if isRiskyRmWorkingDir(target) {
				if target == "" {
					riskyDir = "$HOME"
				} else {
					riskyDir = target
				}
			} else if !strings.ContainsAny(target, "$`*") {
				riskyDir = ""
			}
			continue
		}
		if bin == "rm" {
			recursive, targets := parseRmArgs(args)
			if recursive {
				if riskyDir != "" {
					return "Waypoint refuses recursive `rm` after `cd " + riskyDir + "` (WP-2988): never change to `/` or `$HOME` before running `rm -rf`. Remove a concrete anchored path directly (e.g. `rm -rf -- /tmp/your-dir`)."
				}
				for _, t := range targets {
					if why := catastrophicRmTargetReason(t); why != "" {
						return "Waypoint refuses recursive `rm` on `" + t + "` (" + why + "; WP-2988): pass a concrete anchored path (e.g. `/tmp/prefix-name` or `./subdir`), never root, dot, `$HOME`, or an unanchored shell variable."
					}
				}
			}
		}
		for _, body := range shellBodies(words) {
			if msg := catastrophicRmCmds(body, depth+1, riskyDir); msg != "" {
				return msg
			}
		}
	}
	return ""
}

func isRiskyRmWorkingDir(target string) bool {
	t := strings.TrimSpace(target)
	if t == "" {
		return true // bare `cd` changes to $HOME
	}
	switch t {
	case "/", "//", "~", "~/", "$HOME", "${HOME}", "$HOME/", "${HOME}/", "/etc", "/usr", "/var", "/root":
		return true
	}
	return strings.HasPrefix(t, "/etc/") || strings.HasPrefix(t, "/usr/") || strings.HasPrefix(t, "/root/")
}

func parseRmArgs(args []string) (recursive bool, targets []string) {
	endOpts := false
	for _, a := range args {
		if !endOpts && a == "--" {
			endOpts = true
			continue
		}
		if !endOpts && strings.HasPrefix(a, "-") && a != "-" {
			if a == "--recursive" || a == "-r" || a == "-R" {
				recursive = true
			} else if !strings.HasPrefix(a, "--") && (strings.Contains(a[1:], "r") || strings.Contains(a[1:], "R")) {
				recursive = true
			}
			continue
		}
		targets = append(targets, a)
	}
	return recursive, targets
}

func catastrophicRmTargetReason(raw string) string {
	t := strings.TrimSpace(raw)
	if t == "" {
		return "empty target"
	}
	// Strip trailing slashes except for root "/" itself.
	trimmed := strings.TrimRight(t, "/")
	if trimmed == "" {
		return "targets filesystem root"
	}
	switch t {
	case "/", "/*", "//", ".", "./", "./*", "..", "../", "../*", "~", "~/", "~/*", "*",
		"$HOME", "${HOME}", "$HOME/", "$HOME/*", "${HOME}/", "${HOME}/*":
		return "targets root, current/parent dir, home, or bare glob"
	}
	if idx := strings.IndexAny(t, "$`"); idx >= 0 {
		prefix := t[:idx]
		switch prefix {
		case "", "/", "//", ".", "./", "..", "../", "~", "~/", "/tmp/", "/var/tmp/",
			"/etc/", "/usr/", "/var/", "/root/", "/home/":
			return "unanchored shell variable expansion in recursive rm"
		}
	}
	return ""
}
