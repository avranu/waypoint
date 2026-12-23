package main

import (
	"strconv"
	"strings"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

const (
	noteAgentWait = "agent-wait"
	noteMonitor   = "monitor"

	sleepWaitMainText = "Avoid sleep-polling: run the work in the background (notified on exit), or block once (`wp pr wait N`, Monitor until-loop)."
	sleepWaitBgText   = "Avoid sleep-polling: run the work with run_in_background: true and end your turn, or wait in background Bash (`timeout N bash -c 'until CHECK; do sleep 5; done'`)."
	sleepWaitFgText   = "Avoid sleep-polling: wait in one foreground Bash call with timeout 600000 (`timeout 590 bash -c 'until CHECK; do sleep 5; done'`). Don't end your turn—that stops your run."

	// The once-per-run note for a subagent that starts a background agent.
	agentWaitBgText = "Wait for subagents with `wp agents wait` (run_in_background: true), then end your turn."
	agentWaitFgText = "Wait for subagents with `wp agents wait` in foreground Bash (timeout 600000); ending your turn stops your run."

	monitorBgText = "Monitor won't keep a subagent open; run `timeout N bash -c 'until CHECK; do sleep 5; done'` with run_in_background: true and end your turn."
	monitorFgText = "Monitor won't keep a subagent open, and ending your turn stops your run. Wait in one foreground Bash call with timeout 600000 (`timeout 590 bash -c 'until CHECK; do sleep 5; done'`)."
)

// noteAgentWaitText is the note for a subagent's first background Agent start.
func noteAgentWaitText(who caller) string {
	if who == callerBg {
		return agentWaitBgText
	}
	return agentWaitFgText
}

// noteMonitorText is the note for a subagent's first Monitor call.
func noteMonitorText(who caller) string {
	if who == callerBg {
		return monitorBgText
	}
	return monitorFgText
}

var (
	reWaitTestRun = lazyre.New(`(?:\bwp|\[w\]p)\s+(testsum|slot\s+(?:run|ls))\b`)
	reWaitRequest = lazyre.New(`\bwp\s+(request|req)\b`)
	reWaitAgents  = lazyre.New(`\bwp\s+agents\b`)
	reTestsumCmd  = lazyre.New(`\bwp\s+testsum\s+--[ \t]+`)
)

// testsumRun is the command's first `wp testsum -- ...` as it can be run
// again, "" when there is none or it can't be cut out whole.
func testsumRun(cmd string) string {
	cmd = stripHeredocs(cmd)
	m := reTestsumCmd.FindStringIndex(cmd)
	if m == nil {
		return ""
	}
	n, ok := shellSpan(cmd[m[0]:], openQuote(cmd[:m[0]]))
	if !ok {
		return ""
	}
	run := strings.TrimSpace(strings.ReplaceAll(cmd[m[0]:m[0]+n], "\\\n", ""))
	// A backtick or a line break would end the code span the note quotes it in.
	if strings.ContainsAny(run, "`\n") || strings.HasSuffix(run, "--") {
		return ""
	}
	return run
}

// waitHint names the wp command that waits for what the command polls, ""
// when it shows nothing we know.
func waitHint(cmd, cwd string, who caller) string {
	switch {
	case reWaitTestRun.MatchString(cmd):
		hint := "`wp testsum` and `wp slot run` queue themselves—no pre-wait needed."
		if run := testsumRun(cmd); run != "" {
			if name, key, _, ok := waitETACommand(run); ok {
				if d := slotCommandTimeoutIn(cwd, name, key); d > 0 {
					run = wrapWithTimeout(run, d)
				}
			}
			hint += " Run it as `" + run + "`."
		}
		if who == callerFg {
			return hint + " Wait on your own command's exit, not `pgrep -f 'wp testsum'` (matches other repos and itself)."
		}
		return hint + " Run with run_in_background and end your turn rather than polling `pgrep -f 'wp testsum'`."
	case reWaitRequest.MatchString(cmd):
		return "`wp request wait R-N` blocks until the request is decided."
	case reWaitAgents.MatchString(cmd):
		if who == callerBg {
			return "`wp agents wait` with run_in_background: true blocks until your agents finish; then end your turn."
		}
		return "`wp agents wait` blocks until your agents finish; " + agentWaitFgHint(who)
	case reLoop.MatchString(cmd) && pidWait(cmd) != "":
		call := "`timeout 590 " + pidWait(cmd) + "`"
		switch who {
		case callerBg:
			return "Polling a process wastes turns. Run it with run_in_background: true and end your turn, or run " + call + " with run_in_background: true."
		case callerFg:
			return "Polling a process wastes turns. Block once in foreground Bash (timeout 600000): " + call + "."
		}
		return "Polling a process wastes turns. Use run_in_background: true (notified on exit), or block once: " + call + "."
	case polledForge(cmd):
		return "`wp pr wait N` blocks on the server and prints failing logs; `wp ship` delegates the wait to Waypoint."
	}
	return ""
}

// agentWaitFgHint ends a sentence about `wp agents wait` for a caller that
// doesn't wait in the background: the main thread may use either.
func agentWaitFgHint(who caller) string {
	if who == callerMain {
		return "run it in the background to be told when it exits."
	}
	return "run it in the foreground with the Bash timeout set to 600000."
}

// sleepWaitText is the note for a sleep before a check: the wp wait that
// fits what the command polls when it shows it, else the general advice for
// the kind of caller, which for a subagent never names Monitor.
func sleepWaitText(cmd string, who caller) string {
	return sleepWaitTextIn(cmd, "", who)
}

func sleepWaitTextIn(cmd, cwd string, who caller) string {
	const lead = "Sleeping before a check wastes turns"
	text, giveUp := "", ""
	if b := loopBoundSecs(stripHeredocs(cmd)); reLoop.MatchString(cmd) && b > 0 && b < sleepLoopMaxSecs {
		giveUp = "That loop gives up after " + strconv.Itoa(int(b)) + "s; when the wait is longer you call it again, a turn each time"
	}
	if h := waitHint(cmd, cwd, who); h != "" {
		text = lead + ". " + h
	} else {
		text = sleepWaitMainText
		switch who {
		case callerBg:
			text = sleepWaitBgText
		case callerFg:
			text = sleepWaitFgText
		}
		if check := loopCheck(cmd); check != "" {
			text = strings.ReplaceAll(strings.ReplaceAll(text, "timeout N", "timeout 590"), "CHECK", check)
			if who == callerMain {
				text += " Monitor command: `until " + check + "; do sleep 5; done`."
			}
		}
	}
	if giveUp != "" {
		text = giveUp + strings.TrimPrefix(text, lead)
	}
	return text
}
