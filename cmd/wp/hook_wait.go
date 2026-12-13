package main

import (
	"encoding/json"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/harness"
)

// hookWait is the PostToolUse(Bash) hook's command.
const hookWait = "hook claude-wait"

// hookWaitTimeout is the hook's timeout in seconds in Claude Code's settings;
// its own call to the server is cut sooner (waitHTTPTimeout).
const hookWaitTimeout = 5

const waitHTTPTimeout = 3 * time.Second

// Variables so tests can override wait-hook timings and ETA lookup.
var (
	// waitToldMin is the least time left in the hook's timeout worth saying it
	// told answers in; with less they stay untold and come again.
	waitToldMin = 200 * time.Millisecond
	// waitBudget is how long the hook takes at most, inside hookWaitTimeout.
	waitBudget = 4 * time.Second
	// waitETAFor works out the ETA for a background command.
	waitETAFor = waitETA
)

// waitStarts says whether a Bash call went to the background: it was asked to
// (run_in_background), or Claude Code moved it there itself (the response
// carries a backgroundTaskId).
func waitStarts(toolInput, toolResponse json.RawMessage) bool {
	var in struct {
		Background bool `json:"run_in_background"`
	}
	if json.Unmarshal(toolInput, &in) == nil && in.Background {
		return true
	}
	return bashBackground(toolResponse) != ""
}

// waitETACommand finds, in a Bash command line, a wp testsum with a command
// (after its flags, or after "--") or a wp slot run with one after "--" (alone, or after cd, assignments or wrappers such
// as timeout, nice, nohup, env, or inside bash -c): the slot it takes, the
// command as the run record knows it (slotRunKey of its arguments, without
// redirections) and the -n given (0: none). A testsum with --repeat or --base
// is not one run of the command, and has no ETA.
func waitETACommand(command string) (name, cmd string, n int, ok bool) {
	return waitETACommandAt(command, 0)
}

func waitETACommandAt(command string, depth int) (name, cmd string, n int, ok bool) {
	if len(command) > 20000 {
		return "", "", 0, false
	}
	cmds, plain := shellCommandsQuoted(command)
	for k, words := range cmds {
		rest, script := skipWrappers(words)
		if script != "" {
			if depth < 2 {
				if name, cmd, n, ok = waitETACommandAt(script, depth+1); ok {
					return name, cmd, n, true
				}
			}
			continue
		}
		if len(rest) < 2 || !isWp(rest[0]) {
			continue
		}
		args := dropRedirections(rest[1:], plain[k][len(words)-len(rest)+1:])
		if len(args) == 0 {
			continue
		}
		if args[0] == "testsum" {
			if run, ok := testsumRuns(args[1:]); ok {
				return "tests", slotRunKey(append([]string{"wp"}, args...), goTestJSON(run)), 0, true
			}
			continue
		}
		dash := slices.Index(args, "--")
		if dash < 0 || dash == len(args)-1 {
			continue
		}
		switch {
		case len(args) > 2 && args[0] == "slot" && args[1] == "run" && validSlotName(args[2]):
			name = args[2]
			for i := 3; i < dash; i++ {
				if v, found := strings.CutPrefix(args[i], "-n"); found {
					v = strings.TrimPrefix(v, "=")
					if v == "" && i+1 < dash {
						v = args[i+1]
					}
					n, _ = strconv.Atoi(v)
				}
			}
		default:
			continue
		}
		return name, slotRunKey(append([]string{"wp"}, args...), nil), n, true
	}
	return "", "", 0, false
}

// testsumRuns is the command `wp testsum ARGS` runs once, its flags read as
// testsum reads them (parseBeforeCommand: flags until -- or the first other
// word). false for none, for --repeat, --until-fail or --base, which are not
// one run of it, for an unknown flag, and for saved output on stdin (-).
func testsumRuns(args []string) ([]string, bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			return args[i+1:], i+1 < len(args)
		case a == "-" || !strings.HasPrefix(a, "-"):
			return args[i:], a != "-"
		}
		f, _, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if f != "format" && f != "keep-env" {
			return nil, false
		}
		if !hasValue {
			i++
		}
	}
	return nil, false
}

// reRedirect matches a redirection word: an optional fd (or &), > >> or <,
// an optional & and the target, which is empty when it is the next word.
var reRedirect = regexp.MustCompile(`^(\d*|&)(>>?|<)(&?)(.*)$`)

// dropRedirections removes redirections (2>&1, >log, > log, >>log, >"log",
// 2>/dev/null, &>log, <in) from words; a word whose operator was quoted or
// escaped (beyond its first plain[i] bytes, which were neither) is an
// argument, as grep '>' has.
func dropRedirections(words []string, plain []int) []string {
	var out []string
	for i := 0; i < len(words); i++ {
		if m := reRedirect.FindStringSubmatch(words[i]); m != nil && len(m[1])+len(m[2])+len(m[3]) <= plain[i] {
			if m[4] == "" {
				i++
			}
			continue
		}
		out = append(out, words[i])
	}
	return out
}

// waitETA is what a backgrounded wp testsum or wp slot run says about how
// long it will take, as the command itself would say it on stderr but where
// the agent can read it: "" without a run of that command to go by. session is
// the one that made the call: its processes are the ones that are the command
// itself.
func waitETA(command, cwd, session string) string {
	name, cmd, n, ok := waitETACommand(command)
	if !ok {
		return ""
	}
	if n <= 0 {
		n = defaultSlots()
	}
	dir, err := slotDir()
	if err != nil {
		return ""
	}
	repo := slotRepoKeyIn(cwd)
	waitRecs := readWaitRecs(dir)
	recs := slotRunsFrom(waitRecs)
	run, ok := slotMedianRun(recs, name, cmd, repo)
	if !ok {
		return ""
	}
	class := classifyRun(waitRecs, name, repo, cmd)
	allowed := slotOrder(class, n)
	holders := slotHolders(dir, name)
	for i, h := range holders {
		if slotNormCmd(h.Cmd) != slotNormCmd(cmd) {
			continue
		}
		if slotOwn(h.Session, h.Pid, session, h.Elapsed < 15*time.Second) {
			holders = append(holders[:i], holders[i+1:]...)
			break
		}
	}
	if len(slotHoldersIn(holders, allowed)) < len(allowed) {
		return slotETAMessage(name, false, 0, run, true)
	}
	ahead := slotWaitersAheadOf(dir, name, session)
	wait, ok := slotWaitETAFor(recs, name, n, holders, ahead, allowed, run)
	if !ok {
		wait = -1
	}
	return slotETAMessage(name, true, wait, run, true)
}

// evalHookWait evaluates one PostToolUse(Bash) event for slow background
// command ETAs and outstanding work, returning a canonical harness.Reply and
// an optional callback to mark items told after the output is emitted.
func evalHookWait(c *cli, in hookEventInput) (harness.Reply, func()) {
	return evalHookWaitOpts(c, in, true, 0)
}

// evalHookWaitOpts is evalHookWait; allowServer is false on harnesses that
// cannot emit PostToolUse context directly (Antigravity), so wait hooks never
// fetch or ack server items into DeferredNotes where eviction or turn-end
// could drop them (WP-1869); PreInvocation delivers them instead. existingLen
// is the byte length of context already queued for this same hook reply so
// acked findings and messages stay inside maxSessionContext.
func evalHookWaitOpts(c *cli, in hookEventInput, allowServer bool, existingLen int) (harness.Reply, func()) {
	if in.HookEventName != "PostToolUse" || in.ToolName != "Bash" || in.SessionID == "" || !waitStarts(in.ToolInput, in.ToolResponse) {
		return harness.Reply{}, nil
	}
	var call struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal(in.ToolInput, &call)
	start := time.Now()
	deadline := time.After(waitBudget)
	eta := make(chan string, 1)
	etaFor := waitETAFor
	go func() { eta <- etaFor(call.Command, in.Cwd, in.SessionID) }()
	var lines string
	var told []int64
	var msgIDs []int64
	var named []string
	var claimBundle bool
	// Subagents share the parent's session_id; only the main thread fetches
	// outstanding work and bundled messages (WP-1869). Guard-stopped or paused
	// sessions stay quiet until resumed/typed.
	canFetch := in.AgentID == "" && c.server() != "" && c.token() != "" && c.activePause() == nil && c.guardStopped(in.SessionID) == ""
	room := maxSessionContext - bundleContextReserve - existingLen
	if existingLen > 0 {
		room -= 2
	}
	if !allowServer {
		// Harnesses without PostToolContext (Antigravity) cannot emit context
		// here without risking DeferredNotes eviction; arm WantFindings so the
		// next PreInvocation fetches /outstanding (findings + decisions + news)
		// and acks only after stdout write succeeds.
		if canFetch {
			c.markBundleWaitFindings(in.SessionID)
		}
	} else if canFetch && room < bundleMinRoom {
		// Another note already filled this hook reply; re-arm WantFindings so
		// findings aren't truncated or acked blind.
		c.markBundleWaitFindings(in.SessionID)
	} else if canFetch {
		var wasPending bool
		claimBundle, wasPending = c.claimWaitBundle(in.SessionID)
		reqBody := map[string]any{"findings_only": true, "room": room}
		if claimBundle {
			reqBody = map[string]any{"with_messages": true, "room": room}
		}
		b, err := c.callForSession(in.SessionID, waitHTTPTimeout, "POST", "/api/v1/sessions/outstanding", reqBody)
		if err != nil {
			if claimBundle {
				c.clearBundleInFlight(in.SessionID)
				c.countDrop("wait_error", "PostToolUse", 1)
				if wasPending {
					c.rearmBundleRetry(in.SessionID, true, false)
				}
			}
		} else {
			var o core.SessionOutstanding
			if json.Unmarshal(b, &o) != nil {
				if claimBundle {
					c.clearBundleInFlight(in.SessionID)
					c.countDrop("wait_decode", "PostToolUse", 1)
					if wasPending {
						c.rearmBundleRetry(in.SessionID, true, false)
					}
				}
			} else {
				lines, told, msgIDs, named = strings.TrimSpace(o.Lines), o.RequestIDs, o.MessageIDs, o.Findings
				if lines == "" && claimBundle {
					c.clearBundleInFlight(in.SessionID)
				}
			}
		}
	}
	var text string
	select {
	case text = <-eta:
	case <-deadline:
	}
	if lines != "" {
		cand := text
		if cand != "" {
			cand += "\n\n"
		}
		head := "Work of yours to do while it runs (leave anything that needs its result):\n"
		if len(named) == 0 && len(told) == 0 && len(msgIDs) > 0 {
			head = "Updates from Waypoint while it runs:\n"
		}
		cand += head + lines
		total := len(cand)
		if existingLen > 0 {
			total += existingLen + 2
		}
		if total > maxSessionContext {
			lines, told, msgIDs, named = "", nil, nil, nil
			if claimBundle {
				c.clearBundleInFlight(in.SessionID)
				claimBundle = false
			}
			c.countDrop("wait_oversize", "PostToolUse", 1)
			c.rearmBundleRetry(in.SessionID, existingLen > 0, true)
		} else {
			text = cand
		}
	}
	if text == "" {
		return harness.Reply{}, nil
	}
	if lines == "" && existingLen > 0 && existingLen+2+len(text) > maxSessionContext {
		return harness.Reply{}, nil
	}
	sid := in.SessionID
	ack := func() {
		if claimBundle {
			defer c.clearBundleInFlight(sid)
		}
		if lines == "" || len(told)+len(msgIDs)+len(named) == 0 {
			return
		}
		left := time.Duration(hookWaitTimeout)*time.Second - 500*time.Millisecond - time.Since(start)
		if left < waitToldMin {
			return
		}
		_, _ = c.callForSession(sid, min(left, waitHTTPTimeout), "POST", "/api/v1/sessions/outstanding/told", struct {
			Requests []int64  `json:"requests"`
			Findings []string `json:"findings"`
			Messages []int64  `json:"messages,omitempty"`
		}{told, named, msgIDs})
	}
	return harness.Reply{Event: harness.EventPostToolUse, RawEvent: in.RawEvent, Context: text}, ack
}

// hookClaudeWait handles one PostToolUse event. Silent unless the call went to
// the background and there is an ETA or outstanding work to say; a server
// that fails means no outstanding work, never a failed call.
func hookClaudeWait(c *cli, stdin io.Reader, stdout io.Writer) {
	var in hookEventInput
	if json.NewDecoder(io.LimitReader(stdin, 4<<20)).Decode(&in) != nil {
		return
	}
	rep, ack := evalHookWait(c, in)
	if rep.Empty() {
		return
	}
	if writeClaudeReply(stdout, rep) && ack != nil {
		ack()
	}
}
