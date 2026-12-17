package main

import (
	"path"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/harness"
	trscript "git.jmann.me/claude/waypoint/internal/transcript"
)

// What the polling-loop breaker counts (WP-2456): which tool calls of an agent
// only wait for something. All shell reading is internal/transcript's, the
// parser the guard and the usage report use. A wrapper or spelling that reader
// doesn't see through leaves a call uncounted, which is the safe side: the
// hang detector and the job's time limits still hold. Don't parse shell here.

// pollKind is how a tool call waits. Of the commands on one line the greatest
// kind counts.
type pollKind uint8

const (
	pollNone         pollKind = iota
	pollRemoteStatus          // asks once for the state of CI or a pull request
	pollBashWait              // sleeps or watches
	pollWaitTool              // a tool that only waits
	pollShellLoop             // sleeps inside a shell loop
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

func toolPollKind(name string, input map[string]any) pollKind {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case strings.ToLower(harness.ToolMonitor), "schedulewakeup", "sleep", "taskoutput", "bashoutput", "schedule",
		"await", "command_status":
		return pollWaitTool
	case "manage_task":
		if action, _ := input["Action"].(string); strings.EqualFold(action, "status") {
			return pollWaitTool
		}
	case strings.ToLower(harness.ToolBash), "shell":
		cmd, _ := input["command"].(string)
		return bashPollKind(cmd, false, 0)
	}
	return pollNone
}

// pollCommands are the subcommands that wait for, or ask about, CI and pull
// requests. Local waits (wp slot, wp test, wp testsum) are work, not polling.
var pollCommands = map[string]pollKind{
	"gh run watch": pollBashWait, "wp pr wait": pollBashWait, "wp ci wait": pollBashWait, "wp request wait": pollBashWait,
	"gh pr checks": pollRemoteStatus, "gh pr status": pollRemoteStatus, "gh run view": pollRemoteStatus, "gh run list": pollRemoteStatus,
	"wp pr status": pollRemoteStatus, "wp ci status": pollRemoteStatus,
}

// bashPollKind is how a shell command line waits; inLoop says the line itself
// is run by a loop (the script of a `bash -c` in one).
func bashPollKind(cmd string, inLoop bool, depth int) pollKind {
	if depth > 4 || len(cmd) > trscript.ShellMaxCommand {
		return pollNone
	}
	kind := pollNone
	var walk func([]*guardCmd)
	walk = func(cmds []*guardCmd) {
		for _, c := range cmds {
			for _, sub := range c.Subs {
				walk(sub)
			}
			if words := trscript.StripParsed(c.Words); len(words) > 0 {
				kind = max(kind, commandPollKind(words, inLoop || c.InLoop, depth))
			}
		}
	}
	walk(parseShell(cmd))
	return kind
}

// commandPollKind is how one command, its wrappers dropped, waits.
func commandPollKind(words []string, inLoop bool, depth int) pollKind {
	prog, args := path.Base(words[0]), words[1:]
	switch {
	case prog == "sleep" && inLoop:
		return pollShellLoop
	case prog == "sleep", prog == "watch":
		return pollBashWait
	case trscript.Shells[prog]:
		script, _ := trscript.ShellDashC(args)
		return bashPollKind(script, inLoop, depth+1)
	}
	kind := pollCommands[prog+" "+subcommandPair(prog, args)]
	if kind == pollRemoteStatus {
		switch {
		case slices.Contains(args, "--watch"):
			return pollBashWait
		case slices.Contains(args, "--log"), slices.Contains(args, "--log-failed"):
			return pollNone // reads a failure's log, not whether it is over
		}
	}
	return kind
}

// subcommandPair is the first two words of args that are neither options nor
// the values of prog's global options: "pr checks" of `gh -R o/r pr checks 7`.
func subcommandPair(prog string, args []string) string {
	valued := trscript.SubcommandTools[prog]
	var subs []string
	for i := 0; i < len(args) && len(subs) < 2; i++ {
		switch {
		case valued[args[i]]:
			i++
		case !strings.HasPrefix(args[i], "-"):
			subs = append(subs, args[i])
		}
	}
	return strings.Join(subs, " ")
}
