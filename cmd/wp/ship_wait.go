package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/harness"
)

// shipWaitDefault bounds the wait. shipWaitMax is the longest it may run
// from the start of the wp ship process: it stays under shipBgFresh so a
// marker written at its end still counts for the background call. Claude Code
// moves the call to the background after the --check run and the push have
// already used time, so the bound is what is left of shipWaitMax (shipLeft).
const (
	shipWaitDefault = core.DefaultShipWait
	shipWaitMax     = shipBgFresh - 5*time.Minute
)

// shipStart is when this wp process started.
var shipStart = time.Now()

// shipLeft is how much of shipWaitMax this process has left (replaced in tests).
var shipLeft = func() time.Duration { return shipWaitMax - time.Since(shipStart) }

// waitMaxText is the --wait-timeout help's ceiling.
func waitMaxText() string {
	return strings.TrimSuffix(shipWaitMax.String(), "0s")
}

// shipChunk is what one request asks the server to hold; tests shorten it.
var shipChunk = waitChunk

// shipNews is the server's answer to a wait.
type shipNews struct {
	Outcome string  `json:"outcome"` // findings, pull, ended, waiting, none
	Text    string  `json:"text"`
	IDs     []int64 `json:"ids"` // the messages of findings: waitHeldShip acks them once printed
	// Checks: the answer is to a wait for a pull request's checks. A server
	// without that wait never sets it (WP-1878).
	Checks bool      `json:"checks"`
	Pull   *shipPull `json:"pull"`
}

// shipPull is a pull request of the task's branch; with an ended round, the
// server sends one only when the turn may end on it.
type shipPull struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	URL    string `json:"url"`
	State  string `json:"state"`
}

// canWaitEnv reports whether this invocation has the non-JSON agent session
// and server credentials required to wait on ship news or CI checks.
func (c *cli) canWaitEnv() bool {
	return !c.asJSON && c.agentHeader() != "" && c.thisSession() != "" && c.server() != "" && c.token() != ""
}

// canWaitShip: the same conditions under which endTurnAfterShip may write a
// marker (an agent's ship, in a session with Waypoint's hooks), the wait
// wasn't switched off, and neither the held answer nor a notice with it asks
// anything of the agent: one that does (findings to mark, its own report) is
// the agent's to act on now, and nothing would come while it waited. A notice
// from a server that omits notice_needs_agent counts as asking (fail closed,
// as in shipNeedsAgent): an older server's ship doesn't wait.
func (c *cli) canWaitShip(so shipOpts, o *openedPR) bool {
	return !*so.noWait && !factAsks(o.HeldNeedsAgent) && (o.Notice == "" || !factAsks(o.NoticeNeedsAgent)) && c.canWaitEnv()
}

// noWaitHookNotice warns a non-Claude harness detected from the shell
// environment (which the server tracks as a CLI-polled session) when --no-wait
// is passed without verified Waypoint hooks: without active hooks, review
// findings and CI failures will not auto-deliver to an idle session (WP-2260).
// canWait says whether the ship's own wait gates (aside from --no-wait and
// canWaitEnv) would allow waiting.
func (c *cli) noWaitHookNotice(so shipOpts, canWait bool) string {
	if !*so.noWait || c.asJSON || c.agentHeader() == "" {
		return ""
	}
	canWait = canWait && c.canWaitEnv()
	spec := harness.Detect(os.Getenv)
	if spec == nil || spec.Name == "" || spec.Name == "claude" {
		return ""
	}
	a := harness.ByName(spec.Name)
	if a == nil || !a.Caps().Hooks {
		if canWait {
			return fmt.Sprintf("Notice: --no-wait skips waiting, and %s has no Waypoint hooks to deliver review findings to an idle session; omit --no-wait so wp ship waits and prints findings here.", spec.Label)
		}
		return fmt.Sprintf("Notice: %s has no Waypoint hooks to deliver review findings or CI failures to an idle session.", spec.Label)
	}
	home, _ := os.UserHomeDir()
	path := a.ConfigPath(home, os.Getenv)
	if harnessHooksEnabled(a, path) {
		if a.Caps().RequiresHookTrust {
			if canWait {
				return fmt.Sprintf("Notice: --no-wait skips waiting; %s hooks are written in %s, so review findings will only auto-deliver to an idle session if you have approved them with /hooks in %s (otherwise omit --no-wait so wp ship waits and prints findings here).", a.Label(), path, a.Label())
			}
			return fmt.Sprintf("Notice: %s hooks are written in %s, so review findings or CI failures will only auto-deliver to an idle session if you have approved them with /hooks in %s.", a.Label(), path, a.Label())
		}
		return ""
	}
	hookArg := a.Name()
	if hookArg == "gemini-cli" {
		hookArg = "gemini"
	}
	trustNote := ""
	if a.Caps().RequiresHookTrust {
		trustNote = " and approve them with /hooks"
	}
	if canWait {
		return fmt.Sprintf("Notice: --no-wait skips waiting, and %s hooks aren't installed/enabled, so review findings will not auto-deliver to an idle session. Omit --no-wait so wp ship waits and prints findings here, or install hooks with `wp hook %s`%s.", a.Label(), hookArg, trustNote)
	}
	return fmt.Sprintf("Notice: %s hooks aren't installed/enabled, so review findings or CI failures will not auto-deliver to an idle session. Install hooks with `wp hook %s`%s.", a.Label(), hookArg, trustNote)
}

func harnessHooksEnabled(a harness.Adapter, path string) bool {
	if a == nil || path == "" {
		return false
	}
	if a.Name() == "antigravity" {
		return harness.AntigravityHookEnabled(path)
	}
	res, err := a.Install(path, harness.InstallOpts{OnlyIfInstalled: true, KeepNoPrompts: true, DryRun: true})
	return err == nil && res.Present && !res.Disabled
}

// Why waitShipNews returned no news.
type waitStop int

const (
	stopQuiet waitStop = iota
	stopBound
	stopLost
)

// waitShipNews holds until the task's round has something for the agent, or
// bound has passed. nil: nothing to show, and why; the ship goes on as it did
// before the wait existed. announce runs once the server has said it is
// waiting.
func (c *cli) waitShipNews(task, branch string, bound time.Duration, announce func()) (*shipNews, waitStop, error) {
	announced := false
	quit := func(why waitStop, err error) (*shipNews, waitStop, error) {
		if !announced {
			why = stopQuiet
		}
		return nil, why, err
	}
	var news *shipNews
	err := longPoll(shipChunk, time.Second, time.Now().Add(bound), func(hold time.Duration, probe bool, limit time.Duration) (bool, error) {
		n, err := c.shipNewsOnce(task, branch, hold, limit)
		if err != nil {
			var ae *apiError
			if errors.As(err, &ae) && (ae.status == http.StatusNotFound || ae.status == http.StatusMethodNotAllowed) {
				return true, nil
			}
			return false, err
		}
		switch n.Outcome {
		case "findings", "pull", "ended":
			news = n
		case "waiting":
			if probe {
				announced = true
				announce()
			}
			return false, nil
		}
		return true, nil
	})
	var failed *pollBoundError
	switch {
	case errors.As(err, &failed):
		return quit(stopLost, failed.cause) // the last request failed with no room to ask again
	case errors.Is(err, errPollBound):
		return quit(stopBound, nil)
	case err != nil:
		return quit(stopLost, err)
	}
	return news, stopQuiet, nil
}

// ackShipNews tells the server the findings were printed, so it delivers
// them and nothing types them again. A failure is ignored: the news then
// reaches the agent the usual way as well.
func (c *cli) ackShipNews(task, branch string, ids []int64) {
	if len(ids) == 0 {
		return
	}
	c.longPoll = 10 * time.Second
	defer func() { c.longPoll = 0 }()
	body := map[string]any{"session_id": c.thisSession(), "machine": machineName(), "task": task, "ack": ids}
	if branch != "" {
		body["branch"] = branch
	}
	for try := 0; ; try++ {
		_, err := c.call("POST", "/api/v1/sessions/hook/ship-news", body)
		if err == nil || !transientErr(err) || try >= 2 {
			return
		}
		pollSleep(waitRetry[try])
	}
}

// shipNewsOnce asks the server to hold up to hold for the task's news, taking
// at most limit.
func (c *cli) shipNewsOnce(task, branch string, hold, limit time.Duration) (*shipNews, error) {
	c.longPoll = limit
	defer func() { c.longPoll = 0 }()
	body := map[string]any{"session_id": c.thisSession(), "machine": machineName(), "task": task, "wait": int(hold.Seconds())}
	if branch != "" {
		body["branch"] = branch
	}
	raw, err := c.call("POST", "/api/v1/sessions/hook/ship-news", body)
	if err != nil {
		return nil, err
	}
	var n shipNews
	if err := jsonInto(raw, &n); err != nil {
		return nil, err
	}
	return &n, nil
}

func (n *shipNews) pullLine() string {
	if n.Pull == nil {
		return ""
	}
	return fmt.Sprintf("Waypoint shipped the pull request: PR %d (%s): %s", n.Pull.Number, n.Pull.State, n.Pull.URL)
}

// reopenPR finds the pull request Waypoint opened (replaced in tests).
var reopenPR = func(c *cli, f prOpenFlags) (*openedPR, []byte, error) { return c.openPR(f) }

// waitHeldShip is wp ship's wait for a held round's next step. done: what
// the round had for the agent was printed and the ship is over. Findings
// leave the turn going to read them (the summary stays kept for the task's
// next ship); a round that ended with nothing for the agent ends the turn
// with the summary, when there is one and nothing else asks the agent.
// Otherwise the ship goes on with o: the pull request Waypoint opened, or the
// held answer as it was when nothing came.
func (c *cli) waitHeldShip(f prOpenFlags, so shipOpts, o *openedPR, raw []byte, task, summary string) (*openedPR, []byte, bool, error) {
	branch := o.branch
	if summary != "" {
		c.keepSummary(cmpStr(task, branchSummaryKey(branch)), summary)
	}
	announce := func() {
		c.println(fmt.Sprintf("Pushed; waiting for %s's review (it can take a while; you are woken when this command exits).", cmpStr(cmpStr(task, branch), "the task")))
	}
	n, why, werr := c.waitShipNews(task, branch, so.waitLeft(), announce)
	switch {
	case n == nil:
		switch why {
		case stopBound:
			c.println("The review is still going; stopped waiting here, so what it finds comes to you as before.")
		case stopLost:
			c.println(fmt.Sprintf("Lost touch with Waypoint while waiting (%v); what the review finds comes to you as before.", werr))
		}
		return o, raw, false, nil
	case n.Outcome == "pull":
		c.println(cmpStr(n.Text, n.pullLine()))
		*f.review, *f.force = false, false
		// The branch was already pushed and reviewed before holding; don't
		// re-sync base or push a new commit that would move the reviewed head.
		noPush := true
		f.noPush = &noPush
		o2, raw2, err := reopenPR(c, f)
		if err != nil {
			if o.Notice != "" {
				c.println("Notice: " + o.Notice)
			}
			return nil, nil, true, err
		}
		// The held ship's notice was never printed: it goes with the
		// reopened one's, and asks the agent if either does (unknown asks).
		switch {
		case o.Notice == "" || o.Notice == o2.Notice:
		case o2.Notice == "":
			o2.Notice = o.Notice
			o2.NoticeNeedsAgent = o.NoticeNeedsAgent
		default:
			o2.Notice = o.Notice + "\n" + o2.Notice
			if asks := func(p *bool) bool { return p == nil || *p }; asks(o.NoticeNeedsAgent) && !asks(o2.NoticeNeedsAgent) {
				o2.NoticeNeedsAgent = o.NoticeNeedsAgent
			}
		}
		return o2, raw2, false, nil
	}
	if notes := o.heldNotes(); notes != "" {
		c.println(notes)
	}
	if _, err := fmt.Fprintln(c.out, n.Text); err != nil {
		return nil, nil, true, fmt.Errorf("printing the review's findings: %w", err)
	}
	c.ackShipNews(task, branch, n.IDs)
	if n.Outcome == "ended" && n.Pull != nil {
		c.clearHeldShip(cwdCheckout(), branch)
	}
	if n.Outcome == "ended" && summary != "" && n.Pull != nil {
		t := readShipTurn(o)
		if t.putOff != "" {
			c.println(t.putOff)
		}
		if shipNeedsAgent(o, so.before, nil, t) == "" && c.endTurnAfterShip(task, endedSummary(summary, cmpStr(task, branch), n.Pull, n.Text)) {
			c.println(shipEndsLine)
		}
	}
	return o, raw, true, nil
}

// shipChecksOnce asks the server to hold up to hold for the outcome of the
// pull request's checks on head, taking at most limit.
func (c *cli) shipChecksOnce(task, branch string, pull int64, head string, hold, limit time.Duration) (*shipNews, error) {
	c.longPoll = limit
	defer func() { c.longPoll = 0 }()
	body := map[string]any{"session_id": c.thisSession(), "machine": machineName(), "task": task, "wait": int(hold.Seconds()), "pull_id": pull, "head": head}
	if branch != "" {
		body["branch"] = branch
	}
	raw, err := c.call("POST", "/api/v1/sessions/hook/ship-news", body)
	if err != nil {
		return nil, err
	}
	var n shipNews
	if err := jsonInto(raw, &n); err != nil {
		return nil, err
	}
	return &n, nil
}

// canWaitChecks: wp ship waits on the checks of the pull request it opened
// when it is the agent's ship in a session with Waypoint's hooks, the wait
// wasn't switched off, this ship babysits the pull request and nothing else
// asks the agent's turn (why). Babysitting is what hands a failure to the
// author, and only the ship's own babysit call gives it this session: an
// armed ship with --no-babysit has at most the babysit arming starts, with no
// session, whose failures go to a round, so waiting would hold the turn for
// nothing.
func (c *cli) canWaitChecks(so shipOpts, o *openedPR, babysat bool, why string) bool {
	// shipWork has already returned for --json by the time it asks; the term
	// is kept so the predicate states the whole rule on its own.
	return babysat && why == "" && !*so.noWait && c.canWaitEnv()
}

// olderServer: the answer of a server that predates the wait for checks: no
// such route, or one that refuses the field it doesn't know.
func olderServer(e *apiError) bool {
	return e.status == http.StatusNotFound || e.status == http.StatusMethodNotAllowed ||
		(e.status == http.StatusBadRequest && strings.Contains(e.msg+e.body, "unknown field") && strings.Contains(e.msg+e.body, "pull_id"))
}

// checksAfterWait is who takes a failure once the checks wait stops: one in
// the minute after still comes to this session (ciWaitWindow on the server),
// as a message that babysitting gives it up to 30 minutes to fix
// (authorHandBack) before it sends a round.
const checksAfterWait = "a failure within a minute still comes to this session as a message, to fix within 30 minutes; after that Waypoint's babysitting takes it."

// waitShipChecks is wp ship's wait, after it opened the pull request, for the
// outcome of the head's first checks (WP-1878). done: a failure was printed
// for the agent to fix (the ship is over, with no marker, as for review
// findings). Otherwise the ship goes on: the checks passed, something else
// has the pull request, the wait ended, or the server doesn't know this wait
// (it answers without Checks, and the ship stops at "opened" as it did).
func (c *cli) waitShipChecks(task, branch string, pull int64, number int, head string, bound time.Duration) (done bool, err error) {
	announced := false
	var news *shipNews
	var still string
	err = longPoll(shipChunk, time.Second, time.Now().Add(bound), func(hold time.Duration, probe bool, limit time.Duration) (bool, error) {
		n, err := c.shipChecksOnce(task, branch, pull, head, hold, limit)
		if err != nil {
			var ae *apiError
			if errors.As(err, &ae) && olderServer(ae) {
				return true, nil
			}
			return false, err
		}
		if !n.Checks {
			return true, nil
		}
		if n.Outcome == "waiting" {
			still = n.Text
			if probe {
				announced = true
				c.println(fmt.Sprintf("Waiting for PR %d's checks (a failure comes back here for you to fix; you are woken when this command exits).", number))
			}
			return false, nil
		}
		news = n
		return true, nil
	})
	// A request that failed is said even before the wait was announced: the
	// author would else take the silence for a ship with nothing to wait for.
	lostTouch := func(cause error) {
		what := "Lost touch with Waypoint while waiting"
		if !announced {
			what = "Couldn't ask Waypoint to wait"
		}
		c.println(fmt.Sprintf("%s for PR %d's checks (%v); %s", what, number, cause, checksAfterWait))
	}
	var lost *pollBoundError
	switch {
	case errors.As(err, &lost):
		lostTouch(lost.cause)
		return false, nil
	case errors.Is(err, errPollBound):
		if announced {
			c.println(cmpStr(still, fmt.Sprintf("PR %d's checks are still running.", number)) + " Stopped waiting here; " + checksAfterWait)
		}
		return false, nil
	case err != nil:
		lostTouch(err)
		return false, nil
	case news == nil:
		return false, nil
	}
	if news.Outcome == "checks_failed" {
		if _, err := fmt.Fprintln(c.out, news.Text); err != nil {
			return true, fmt.Errorf("printing the failed checks: %w", err)
		}
		c.ackShipNews(task, branch, news.IDs)
		return true, nil
	}
	c.println(news.Text)
	return false, nil
}
