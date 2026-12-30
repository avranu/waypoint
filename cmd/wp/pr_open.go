package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"time"

	"git.jmann.me/claude/waypoint/internal/codeindex"
	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/core/prtitle"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

var prOpenAbout = `Pushes the branch and opens a pull request against the default branch (or the
parent PR's branch when stacked; --base overrides). Safe to run again.

Links the issue from --issue, branch name, held task, or commits (fix a wrong
link with wp pr unlink N && wp pr link N KEY). Waypoint writes the PR body from
commits, issue and recorded tests, so -f/--body is rarely needed.

Pre-PR adversarial review: --review schedules it, --skip-review WHY opens the PR
without it, or omit both to do whichever fits.`

var prOpenCmd = &command{
	name: "open", aliases: []string{"create", "new"}, args: "[--draft] [--urgent] [--base BRANCH] [--title T] [-f FILE]",
	summary: "push the branch and open a pull request",
	about:   prOpenAbout, examples: []string{"wp pr open --draft", "wp pr open -f body.md --issue APP-12"},
	run: cmdPROpen,
}

type prOpenFlags struct {
	sf                                          scopeFlags
	title, body, file, issue, repo, base, check *string
	draft, ready, noPush, urgent                *bool
	allowDuplicate                              *bool
	review, pr, force                           *bool
	skipReview                                  *string
	skipGiven                                   *bool
	finishing                                   string
	also                                        []string // the other tasks of wp ship A B (WP-1426)
	summary                                     string
	shipSummary                                 string
	messageGiven, shipSummaryGiven, noArm       bool
}

func addPROpenFlags(fs *flag.FlagSet) prOpenFlags {
	skip, skipGiven := new(string), new(bool)
	fs.Var(&funcFlag{func(v string) error { *skip, *skipGiven = v, true; return nil }},
		"skip-review", "open the pull request without the task's review, for this `REASON`")
	f := prOpenFlags{
		sf:             addScopeFlags(fs),
		title:          fs.String("title", "", "the `TITLE` (default: from the issue or commits)"),
		body:           fs.String("body", "", "your own description instead of Waypoint's (`MARKDOWN`); rarely needed"),
		file:           fs.String("file", "", "read your own description from `FILE` (- for stdin); rarely needed"),
		issue:          fs.String("issue", "", "link this issue `KEY`"),
		repo:           fs.String("repo", "", "the `REPO` (owner/name; default: the git remote)"),
		base:           fs.String("base", "", "open it into `BRANCH` (default: the repo's default; the branch of an open pull request this is built on)"),
		check:          fs.String("checks", "", "the \"Checks run\" `TEXT`"),
		draft:          fs.Bool("draft", false, "open a draft (ship: not armed or babysat)"),
		ready:          fs.Bool("ready", false, "open ready, not as a \"WIP:\" draft"),
		noPush:         fs.Bool("no-push", false, "don't push the branch first"),
		urgent:         fs.Bool("urgent", false, "skip the CI line, which slows every repo's CI on that machine: almost never; for cases like a fix to stuck CI, not an issue's priority"),
		allowDuplicate: fs.Bool("allow-duplicate", false, "allow opening/arming even if this issue already has another non-stacked open pull request in the same repo"),
		review:         fs.Bool("review", false, "push and schedule the task's adversarial review; the pull request opens after it"),
		pr:             fs.Bool("pr", false, "same as plain wp ship (kept for older prompts)"),
		force:          fs.Bool("force", false, "with --review: review again, even with nothing committed since the last review"),
		skipReview:     skip,
		skipGiven:      skipGiven,
	}
	short(fs, "f", "file")
	hideFlags(fs, "checks", "no-push")
	return f
}

// openedPR is what the server answers to opening a pull request.
type openedPR struct {
	Existing   bool      `json:"existing"`
	Warning    string    `json:"warning"`
	Pull       *prDetail `json:"pull"`
	ShipReply  string    `json:"ship_reply"`
	PutOff     *putOff   `json:"put_off"`
	Other      []string  `json:"other_tasks"`
	AlsoLinked []string  `json:"also_linked"`
	// Held: pushed but not opened, the task's adversarial review comes
	// first (WP-688); what to tell the agent. Notice goes first: what was
	// done that wasn't asked for, and how to override it.
	Held   string `json:"held"`
	Notice string `json:"notice"`
	// HeldNeedsAgent and NoticeNeedsAgent: Held or Notice asks the agent to
	// act, so a --summary doesn't end its turn (WP-1370). The server says it
	// where it writes the text; a server from before them says nothing, and
	// that counts as asking.
	HeldNeedsAgent   *bool `json:"held_needs_agent"`
	NoticeNeedsAgent *bool `json:"notice_needs_agent"`
	// UrgentHeld: the wp ship --urgent its review held asked for the lane.
	UrgentHeld bool `json:"urgent_held"`
	// UrgentPR: the open pull request a held wp ship --urgent put on the
	// urgent lane (WP-774).
	UrgentPR int `json:"urgent_pr"`
	// ClaimWarning: another session holds this pull request (WP-117).
	ClaimWarning string `json:"claim_warning"`
	// QualityWarnings and QualityChecks surface deterministic pre-ship gate
	// results so warnings are never silently discarded (WP-2069).
	QualityWarnings []string                           `json:"quality_warnings"`
	QualityChecks   []core.PipelineDeterministicResult `json:"quality_checks"`
	UnarmedReason   string                             `json:"unarmed_reason"`
	key             string
	branch          string
	why             string
	tested          *shipEvidence
}

func cmdPROpen(c *cli, args []string) error {
	fs := c.flags()
	f := addPROpenFlags(fs)
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("unexpected %q", pos[0])
	}
	o, raw, err := c.openPR(f)
	if err != nil {
		return err
	}
	if o.Held != "" {
		return c.emit(raw, func() string { return o.heldText() })
	}
	return c.emit(raw, func() string {
		verb := "Opened"
		if o.Existing {
			verb = "Already open:"
		}
		s := fmt.Sprintf("%s %s#%d  %s\n%s", verb, o.Pull.Repo, o.Pull.Number, o.Pull.Title, o.Pull.URL)
		if o.Pull.Urgent {
			s += "\nCI: on the urgent lane (ci-urgent)"
			if *f.urgent || o.UrgentHeld {
				s += "\n" + urgentNote(o.Pull.Number)
			}
		}
		if o.key != "" && o.Warning == "" {
			s += "\nLinked to " + o.key + " (" + o.why + ")"
		}
		if o.Warning != "" {
			s += "\nWarning: " + o.Warning
		}
		if o.ClaimWarning != "" {
			s += "\nWarning: " + o.ClaimWarning
		}
		for _, qw := range o.QualityWarnings {
			s += "\nQuality warning: " + qw
		}
		return noticed(o.Notice, s)
	})
}

// heldText is what to say about a ship held for its review.
func (o *openedPR) heldText() string { return strings.Join(o.heldLines(true), "\n") }

// heldNotes is heldText without the held answer itself: what a ship that goes
// on to say something else still owes the agent (the tested text is separate).
func (o *openedPR) heldNotes() string {
	return strings.TrimSpace(strings.Join(append(o.heldLines(false), o.tested.text()), "\n"))
}

func (o *openedPR) heldLines(withHeld bool) []string {
	var l []string
	if o.Notice != "" {
		l = append(l, "Notice: "+o.Notice)
	}
	if withHeld {
		held := o.Held
		if o.Notice != "" && factAsks(o.NoticeNeedsAgent) && !factAsks(o.HeldNeedsAgent) {
			held = heldForNotice
		}
		l = append(l, held)
	}
	if o.UrgentPR != 0 {
		l = append(l, urgentNote(o.UrgentPR))
	}
	if o.Warning != "" {
		l = append(l, "Warning: "+o.Warning)
	}
	if o.ClaimWarning != "" {
		l = append(l, "Warning: "+o.ClaimWarning)
	}
	for _, qw := range o.QualityWarnings {
		l = append(l, "Quality warning: "+qw)
	}
	return l
}

// heldForNotice stands in for a wait-style Held when a Notice asks the agent
// to act (WP-2361): wp ship doesn't wait then, so the server's words for
// waiting ("Nothing more to run: end your turn") would send the agent away
// from the notice. Which text is which comes from the server's typed facts
// (HeldNeedsAgent, NoticeNeedsAgent), never from reading its prose: the
// held text is replaced whole, not edited.
const heldForNotice = "The branch is pushed and its adversarial review runs before the pull request. Handle the notice above, then run `wp ship` again to wait for the review's findings."

// withTested adds the test evidence to the server's answer, for --json.
func withTested(raw []byte, tested *shipEvidence) []byte {
	var m map[string]any
	if tested == nil || json.Unmarshal(raw, &m) != nil || m == nil {
		return raw
	}
	m["tested"] = tested
	b, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return b
}

// noticed puts the server's notice, if any, before the rest.
func noticed(notice, s string) string {
	if notice == "" {
		return s
	}
	return "Notice: " + notice + "\n" + s
}

// reviewIntent is what the flags say about the task's review before its
// pull request (core.ShipAuto and the rest).
func (f prOpenFlags) reviewIntent() (string, error) {
	intent := "auto"
	if *f.review {
		intent = "review"
	}
	if *f.skipGiven {
		intent = "skip"
	}
	switch {
	case *f.skipGiven && strings.TrimSpace(*f.skipReview) == "":
		return "", errors.New(`--skip-review says why: --skip-review "WHY"`)
	case *f.review && *f.skipGiven:
		return "", errors.New("--review and --skip-review say opposite things: give one")
	case *f.force && intent != "review":
		return "", errors.New("--force goes with --review: review again")
	}
	return intent, nil
}

// shipOpts are the flags only shipping uses.
type shipOpts struct {
	noArm, noMove, noBabysit, notify, blocking, noWait *bool
	waitTimeout                                        *time.Duration
	summary                                            *string
	summaryGiven                                       bool
	before                                             string
	// deadline is when --wait-timeout runs out, taken once at the start of
	// shipWork and shared by the review wait and the checks wait (zero:
	// not taken, as in a test that calls a wait directly).
	deadline time.Time
}

// shipNow is the clock of the ship's deadline (replaced in tests).
var shipNow = time.Now

// waitLeft is how long a wait may still run: what is left of --wait-timeout,
// and no more than what is left of the process's own limit (shipLeft).
func (so shipOpts) waitLeft() time.Duration {
	if so.deadline.IsZero() {
		return min(*so.waitTimeout, shipLeft())
	}
	return min(so.deadline.Sub(shipNow()), shipLeft())
}

func addShipFlags(fs *flag.FlagSet) shipOpts {
	return shipOpts{
		noArm:       fs.Bool("no-arm", false, "don't arm merge when ready"),
		noMove:      fs.Bool("no-move", false, "don't move the issue to In Review"),
		noBabysit:   fs.Bool("no-babysit", false, "don't babysit it"),
		notify:      fs.Bool("notify", false, "wake me when it merges (only if work must follow)"),
		blocking:    fs.Bool("blocking", false, "wake me within minutes (only if other work waits on it)"),
		noWait:      fs.Bool("no-wait", false, "don't wait for the review round's findings or the pull request's first checks: end as before"),
		waitTimeout: fs.Duration("wait-timeout", shipWaitDefault, "how long to wait on a review round and the first checks before ending as with --no-wait (at most "+waitMaxText()+"; `DURATION`)"),
		summary:     fs.String("summary", "", "your final reply to the person, shown as the turn ends if the ship goes as expected (no reply turn after it); {task}, {pr} and {url} are filled in (`TEXT`)"),
	}
}

// shipWork is wp ship's shipping half (WP-608): commit what is staged,
// open the pull request, arm, babysit and move the task to In Review. key
// is the task being finished, named (given) or held ("" lets the branch or
// commits name it). A pull request already open from this branch for
// other tasks is theirs: pushed to, never armed, babysat or linked, and
// the task finishes as wp done would (other is true then).
func (c *cli) shipWork(f prOpenFlags, so shipOpts, msg string, msgGiven bool, keys []string, given bool) (other bool, err error) {
	so.deadline = shipNow().Add(*so.waitTimeout)
	key := ""
	if len(keys) > 0 {
		key = strings.ToUpper(keys[0])
	}
	f.also = alsoKeys(keys)
	switch {
	case key == "" || *f.issue != "":
	case given:
		*f.issue = key
	default:
		f.finishing = key
	}
	if _, err := localGit("diff", "--cached", "--quiet"); err != nil && isExit(err, 1) {
		if strings.TrimSpace(msg) == "" {
			return false, c.usage("changes are staged: say what they are with -m MESSAGE")
		}
		if _, err := localGit("commit", "-q", "-m", msg); err != nil {
			return false, err
		}
	} else if err != nil {
		return false, err
	} else if msgGiven {
		if dirty, _ := localGit("status", "--porcelain"); uncommittedFiles(dirty) > 0 {
			return false, c.usage("nothing is staged but the tree has changes: git add them and run wp ship -m again, or drop -m to ship the commits as they are")
		}
	}
	f.summary, f.messageGiven = msg, msgGiven
	if so.noArm != nil && *so.noArm {
		f.noArm = true
	}
	if so.summaryGiven {
		f.shipSummary, f.shipSummaryGiven = *so.summary, true
	}
	if (*f.body != "" || *f.file != "") && c.agentHeader() != "" && !c.asJSON {
		c.println("Notice: Waypoint writes the description from -m, the commits, the task and the recorded tests; your -f/--body replaces it. Next time leave it out.")
	}
	o, raw, err := reopenPR(c, f)
	if err != nil {
		return false, err
	}
	top := cwdCheckout()
	heldKeys := upperKeys(keys)
	if len(heldKeys) == 0 && o.key != "" {
		heldKeys = []string{strings.ToUpper(o.key)}
	}
	if o.Held != "" {
		c.noteHeldShip(top, o.branch, heldKeys)
	} else {
		c.clearHeldShip(top, o.branch)
	}
	summaryKey := cmpStr(cmpStr(key, o.key), branchSummaryKey(o.branch))
	summary, kept := c.shipSummary(summaryKey, *so.summary, so.summaryGiven)
	if kept && !c.asJSON {
		c.println("Using the --summary you gave this task's last wp ship (--summary \"\" drops it).")
	}
	if o.Held != "" && c.canWaitShip(so, o) {
		o2, raw2, done, err := c.waitHeldShip(f, so, o, raw, cmpStr(key, o.key), summary)
		if err != nil || done {
			return false, err
		}
		branch := o.branch
		o, raw = o2, raw2
		if o.Held == "" {
			c.clearHeldShip(top, cmpStr(o.branch, branch))
		}
	}
	if o.Held != "" {
		keptWhy, putOff := "", ""
		if summary != "" {
			c.keepSummaries(keys, summaryKey, summary)
			t := readShipTurn(o)
			putOff = t.putOff
			keptWhy = shipNeedsAgent(o, so.before, nil, t)
		}
		if err := c.emit(withTested(raw, o.tested), func() string { return o.heldText() + o.tested.text() }); err != nil {
			return false, err
		}
		if !factAsks(o.HeldNeedsAgent) && (o.Notice == "" || !factAsks(o.NoticeNeedsAgent)) {
			if n := c.noWaitHookNotice(so, true); n != "" {
				c.println(n)
			}
		}
		if len(f.also) > 0 && !c.asJSON {
			c.println("Waypoint links " + strings.Join(f.also, ", ") + " to the pull request when it opens, and moves them In Review; if one isn't linked after, run wp link KEY URL.")
		}
		if putOff != "" && c.agentHeader() != "" && !c.asJSON {
			c.println(putOff)
		}
		if summary != "" && keptWhy == "" {
			c.endTurnAfterShip(cmpStr(key, o.key), heldSummary(summary))
		}
		return false, nil
	}
	if o.Notice != "" && !c.asJSON {
		c.println("Notice: " + o.Notice)
	}
	if o.ClaimWarning != "" && !c.asJSON {
		c.println("Warning: " + o.ClaimWarning)
	}
	if !c.asJSON {
		for _, qw := range o.QualityWarnings {
			c.println("Quality warning: " + qw)
		}
	}
	if t := strings.TrimSpace(o.tested.text()); !c.asJSON && t != "" {
		c.println(t)
	}
	d := o.Pull
	noteUrgent := (*f.urgent || o.UrgentHeld) && d.Urgent
	var bits, said, wrong []string
	note := func(s string) { bits, said = append(bits, s), append(said, s) }
	problem := func(s string) { bits, wrong = append(bits, s), append(wrong, s) }
	var armed, moved, babysat bool
	if o.Existing {
		note("already open")
	}
	theirs := len(o.Other) > 0
	if theirs && !given {
		c.println(fmt.Sprintf("%s#%d %s (pushed; it is %s's work, so not armed or babysat)", d.Repo, d.Number, d.URL, strings.Join(o.Other, ", ")))
		if noteUrgent {
			c.println(urgentNote(d.Number))
		}
		if o.Warning != "" {
			c.println("Warning: " + o.Warning)
		}
		return true, nil
	}
	if theirs {
		// A task named on the command line is shipped onto the open pull
		// request: linked, In Review, and Done with the others on the merge,
		// not at once (WP-1426). The pull request is armed and babysat as it
		// was by its own ship.
		note(fmt.Sprintf("pushed to %s's pull request, so not armed or babysat again", strings.Join(o.Other, ", ")))
	}
	c.shipAlso(so, o, d, msg, f.also, note, problem)
	var unexpectedUnarmed string
	switch {
	case theirs:
	case *so.noArm:
	case o.UnarmedReason != "":
		note("not armed: " + o.UnarmedReason)
	case (d.State == "draft" && !d.WipAuto) || *f.draft:
		note("draft, not armed")
	default:
		mergeReq := map[string]any{"when_ready": true}
		if f.allowDuplicate != nil && *f.allowDuplicate {
			mergeReq["allow_duplicate"] = true
		}
		raw, err := c.call("POST", fmt.Sprintf("/api/v1/pulls/%d/merge", d.ID), mergeReq)
		if err != nil {
			return false, fmt.Errorf("opened %s but couldn't arm it: %w", d.URL, err)
		}
		var res struct {
			Armed   bool     `json:"armed"`
			Merged  bool     `json:"merged"`
			ByHand  bool     `json:"by_hand"`
			Reasons []string `json:"reasons"`
		}
		_ = jsonInto(raw, &res)
		switch {
		case res.ByHand:
			why := d.Repo + " merges by hand"
			if len(res.Reasons) > 0 {
				why = strings.Join(res.Reasons, "; ")
			}
			note("not armed: " + why)
			if !isRepoManualMergePolicy(res.Reasons) {
				unexpectedUnarmed = why
			}
		case res.Armed || res.Merged:
			note("armed")
			armed = true
		default:
			unexpectedUnarmed = "merge endpoint returned neither armed nor by_hand"
			note("not armed: " + unexpectedUnarmed)
		}
	}
	if d.Urgent {
		note("on the urgent CI lane")
	}
	notify := *so.notify || *so.blocking
	if !theirs && !*so.noBabysit && (d.State != "draft" || d.WipAuto) && !*f.draft {
		if _, err := c.call("POST", fmt.Sprintf("/api/v1/pulls/%d/babysit", d.ID), map[string]any{"via": "ship", "notify": notify, "blocking": *so.blocking}); err != nil {
			problem("not babysat: " + err.Error())
		} else {
			babysat = true
		}
	}
	if o.key != "" && o.Warning == "" {
		link := "linked " + o.key + " (" + o.why + ")"
		if strings.EqualFold(o.key, key) {
			bits = append(bits, link)
		} else {
			note(link)
		}
	}
	if o.key != "" && !*so.noMove {
		if c.moveShipped(o.key, d.URL, msg, problem) {
			bits, moved = append(bits, o.key+" In Review"), true
		}
	}
	if o.Warning != "" {
		problem(o.Warning)
	}
	// Surface unexpected unarmed state loudly so wp ship never reports a clean
	// turn end claiming armed/babysitting when the PR was unexpectedly left
	// unarmed (o.UnarmedReason, branchUnarmedBlock ByHand, or !res.Armed),
	// without warning on legitimate manual-merge repositories (WP-2999).
	if !theirs && !*so.noArm && !*f.draft && !armed {
		if reason := cmpStr(o.UnarmedReason, unexpectedUnarmed); reason != "" {
			problem("pull request is unarmed: " + reason)
		}
	}
	if c.asJSON {
		out, _ := json.Marshal(map[string]any{"existing": o.Existing, "warning": o.Warning, "claim_warning": o.ClaimWarning, "quality_warnings": o.QualityWarnings, "quality_checks": o.QualityChecks, "pull": o.Pull, "issue": o.key, "issue_from": o.why, "armed": armed, "moved": moved, "babysat": babysat, "notes": bits, "put_off": o.PutOff, "notice": o.Notice, "tested": o.tested})
		return false, c.emit(out, func() string { return "" })
	}
	c.println(shipLine(d.Number, d.URL, said, babysat, notify, *so.blocking))
	for _, w := range wrong {
		c.println("Warning: " + w)
	}
	if noteUrgent {
		c.println(urgentNote(d.Number))
	}
	// What the agent's turn is still wanted for, read once for the wait and
	// for the end of the ship below.
	// A PR was opened or updated at HEAD: satisfy any active verification loop's
	// ship gate regardless of --draft / --no-arm / --no-babysit / shared PR, and
	// before waitShipChecks may return early.
	c.recordLoopShip(c.thisSession(), cwdCheckout())
	var turn shipTurn
	if armed || babysat {
		turn = readShipTurn(o)
	}
	if task, branch := cmpStr(key, o.key), o.branch; (task != "" || branch != "") && babysat {
		why := shipNeedsAgent(o, so.before, wrong, turn)
		if c.canWaitChecks(so, o, babysat, why) {
			if summary != "" {
				// The wait may end on failed checks: the next wp ship is the
				// one that ends the turn with this summary.
				c.keepSummaries(keys, summaryKey, summary)
			}
			head, _ := localGit("rev-parse", "HEAD")
			if done, err := c.waitShipChecks(task, branch, d.ID, d.Number, strings.TrimSpace(head), so.waitLeft()); err != nil || done {
				return false, err
			}
		} else {
			if n := c.noWaitHookNotice(so, why == ""); n != "" {
				c.println(n)
			}
		}
	}
	if (armed || babysat) && c.agentHeader() != "" {
		if turn.putOff != "" {
			c.println(turn.putOff)
		}
		if summary != "" {
			c.keepSummaries(keys, summaryKey, summary)
			why := shipNeedsAgent(o, so.before, wrong, turn)
			if why == "" && c.endTurnAfterShip(cmpStr(key, o.key), fillSummary(summary, o.key, d)) {
				c.println(shipEndsLine)
				return false, nil
			}
		}
		c.println(shipReply(o.ShipReply, o.key, d, turn.dirty))
	} else if summary != "" {
		c.keepSummaries(keys, summaryKey, summary)
	}
	return false, nil
}

// shipTurn is what a ship reads, once, of the work around it to decide
// whether the agent's turn is still wanted: what git says of the tracked
// files, and the task's notes put off. Every place that ends the turn, or
// holds it for a wait, decides through shipNeedsAgent on one of these, so a
// git status that failed keeps the turn at each of them alike.
type shipTurn struct {
	// dirty: tracked files have changes. clean: they have none. Neither when
	// the check failed (index.lock held): a turn ends only on clean.
	dirty, clean bool
	putOff       string // putOffPrompt's line, printed by the caller
}

// readShipTurn reads the shipTurn for o's task.
func readShipTurn(o *openedPR) shipTurn {
	out, err := localGit("status", "--porcelain", "--untracked-files=no")
	return shipTurn{dirty: err == nil && out != "", clean: err == nil && out == "", putOff: putOffPrompt(o.key, o.PutOff)}
}

// shipEndsLine is what wp ship says once it has marked the turn to end.
const shipEndsLine = "Waypoint ends the turn here and shows the person your --summary as the reply (should the turn go on, end it with that summary)."

// shipNeedsAgent is why a ship needs the agent's turn to go on ("": nothing
// does): what wp ship said before the pull request (before), a notice or
// warning, an urgent pull request to merge first, put-off notes to answer,
// tracked changes left uncommitted, or a note about the tests.
func shipNeedsAgent(o *openedPR, before string, wrong []string, t shipTurn) string {
	switch {
	case before != "":
		return before
	case o.Notice != "" && factAsks(o.NoticeNeedsAgent):
		return "there is a notice"
	case o.Held != "" && factAsks(o.HeldNeedsAgent):
		return "the review waits on your marks"
	case len(wrong) > 0 || o.ClaimWarning != "" || o.Warning != "":
		return "there is a warning"
	case o.UrgentPR != 0:
		return "an urgent pull request comes first"
	case t.putOff != "":
		return "the task has notes put off"
	case t.dirty:
		return "tracked files have uncommitted changes"
	case !t.clean:
		return "git couldn't say whether tracked files have changes"
	case strings.TrimSpace(o.tested.text()) != "":
		return "there is a note about the tests"
	}
	return ""
}

// shipLine is wp ship's line about the pull request (WP-1080), as "PR 41
// armed, Waypoint is babysitting: URL", and whom the babysitting wakes.
func shipLine(n int, url string, said []string, babysat, notify, blocking bool) string {
	if babysat {
		said = append(said, "Waypoint is babysitting")
	}
	s := fmt.Sprintf("PR %d", n)
	if len(said) > 0 {
		s += " " + strings.Join(said, ", ")
	}
	s += ": " + url
	switch {
	case !babysat:
	case blocking:
		s += "\nYou'll be woken within minutes when it merges, ends or needs you."
	case notify:
		s += "\nYou'll also hear when it merges or ends."
	}
	return s
}

// shipReply fills in the template for an agent's last message after wp
// ship (WP-390): people skim long wrap-ups, so it offers a shape for what
// shipped, what changed or was deferred, the tests, and that clearing is
// safe; the agent adapts it (WP-271). Admins word it under Admin → AI; a
// server too old to send one gets the default. Tracked changes left
// uncommitted get a warning first.
func shipReply(tmpl, key string, d *prDetail, dirty bool) string {
	if strings.TrimSpace(tmpl) == "" {
		tmpl = defaultShipReply
	}
	what := d.Title
	if key != "" {
		what = key
	}
	s := strings.NewReplacer("{task}", what, "{pr}", strconv.Itoa(d.Number), "{url}", d.URL).Replace(tmpl)
	if dirty {
		s = "Tracked files have uncommitted changes: commit, ship or drop them.\n" + s
	}
	return s
}

// putOff is core.PutOffSteps: sentences in the shipped task that read as
// conditional or left for later (WP-479).
type putOff struct {
	Notes []struct {
		From string `json:"from"`
		Text string `json:"text"`
	} `json:"notes"`
	More int `json:"more"`
	Open []struct {
		Key   string `json:"key"`
		Title string `json:"title"`
	} `json:"open"`
}

// putOffPrompt quotes the task's possibly put-off steps before the reply
// template, as something for the agent to check, not a verdict: the skim
// that found them can miss steps or flag done ones, so whether the session
// can be cleared stays the agent's claim to make true.
func putOffPrompt(key string, p *putOff) string {
	if key == "" || p == nil || len(p.Notes)+len(p.Open) == 0 {
		return ""
	}
	var b strings.Builder
	if len(p.Notes) > 0 {
		fmt.Fprintf(&b, "Before you reply: %s mentions steps that may not be done in this pull request. Check each one:\n", key)
	} else {
		fmt.Fprintf(&b, "Before you reply: %s has subtasks that are still open, so some of its work may not be done in this pull request.\n", key)
	}
	for _, n := range p.Notes {
		fmt.Fprintf(&b, "  %s: %q\n", n.From, n.Text)
	}
	if p.More > 0 {
		fmt.Fprintf(&b, "  (%d more like these: wp show %s)\n", p.More, key)
	}
	if len(p.Open) > 0 {
		open := make([]string, len(p.Open))
		for i, o := range p.Open {
			open[i] = fmt.Sprintf("%s %q", o.Key, o.Title)
		}
		fmt.Fprintf(&b, "Filed under %s and still open: %s\n", key, strings.Join(open, ", "))
	}
	fmt.Fprintf(&b, "Anything not done in this pull request needs a Waypoint task before you reply (wp new \"…\" --parent %s): a Deferred line without a key is saved nowhere.", key)
	return b.String()
}

// defaultShipReply is core.DefaultShipReply, for servers that don't send it.
const defaultShipReply = `Reply template (adapt it where it doesn't fit):
  {task} shipped in PR #{pr} ({url}): <what it does, one or two sentences>.
  Changes from the task: <what you did differently, or "none">. Deferred: <task keys for what isn't done here, or "nothing">.
  Tests: <the tests that cover it>.
  The session can be cleared without losing work.`

// openPR pushes the branch and has Waypoint open the pull request.
// checkBase refuses a --base git would read as an option (--output=FILE,
// --upload-pack=CMD) or that holds a control character, before any git
// command is run with it.
func (f prOpenFlags) checkBase() error {
	if err := codeindex.CheckRef(*f.base); err != nil {
		return fmt.Errorf("--base: %w", err)
	}
	return nil
}

func (c *cli) openPR(f prOpenFlags) (*openedPR, []byte, error) {
	if err := f.checkBase(); err != nil {
		return nil, nil, c.usage("%s", err)
	}
	intent, err := f.reviewIntent()
	if err != nil {
		return nil, nil, c.usage("%s", err)
	}
	if err := f.checkShipWords(); err != nil {
		return nil, nil, c.usage("%s", err)
	}
	branch, err := localGit("rev-parse", "--abbrev-ref", "HEAD")
	if err != nil || branch == "HEAD" || branch == "" {
		return nil, nil, c.usage("not on a branch (git switch -c a-branch first)")
	}
	repo := *f.repo
	if repo == "" {
		var inRepo bool
		if repo, inRepo = gitRepoHere(); inRepo && repo == "" {
			return nil, nil, c.usage("can't tell owner/name from this repo's remote; give --repo")
		}
	}
	sc, err := c.scopeFor(f.sf)
	if err != nil {
		return nil, nil, err
	}
	project, err := sc.home()
	if err != nil {
		return nil, nil, err
	}
	base := baseRef(*f.base)
	if _, err := localGit("rev-parse", "--verify", "-q", base+"^{commit}"); err != nil && base != "" {
		return nil, nil, c.usage("no such base branch %q here", *f.base)
	}
	if base == "" {
		return nil, nil, c.usage("can't tell the default branch here (no origin/main or origin/master); give --base")
	}
	if strings.TrimPrefix(base, "origin/") == branch {
		return nil, nil, c.usage("you are on %s itself; switch to a feature branch first", branch)
	}
	all := commitsSince(base)
	if len(all) == 0 {
		return nil, nil, c.usage("%s has no commits beyond %s; commit first (wp ship -m does)", branch, base)
	}
	parents := stackedOn(base, branch)
	commits := commitsSince(base, parents...)
	if len(commits) == 0 {
		return nil, nil, c.usage("%s has no commits of its own beyond %s (already on %s): commit first (wp ship -m does)", branch, base, strings.Join(parents, ", "))
	}
	if len(parents) > 0 {
		fmt.Fprintf(c.err, "Stacked on %s: %d commits beyond %s are its; title, summary and issue use the other %d.\n", strings.Join(parents, ", "), len(all)-len(commits), base, len(commits))
	}
	named := branch
	if f.finishing != "" && commitsOverBranch(*f.base, f.finishing) {
		named = ""
	}
	key, title, why := c.issueFor(sc, *f.issue, named, repo, commits)
	text := strings.TrimSpace(*f.title)
	if text == "" {
		text = title
	}
	if text == "" {
		text = defaultPRTitle(branch, f.summary, commits)
	}
	stacked := []string(nil)
	if *f.base == "" {
		stacked = stackBranches(parents)
	}
	preSyncHeadSHA, _ := localGit("rev-parse", "HEAD")
	preSyncHeadSHA = strings.TrimSpace(preSyncHeadSHA)
	preSyncTree, _ := localGit("rev-parse", "HEAD^{tree}")
	preSyncTree = strings.TrimSpace(preSyncTree)
	trackedStatus, statusErr := localGit("status", "--porcelain", "--untracked-files=no")
	cleanTracked := statusErr == nil && trackedStatus == ""
	var syncInfo shipBaseSyncPlan
	if !*f.noPush && !headAlreadyPushed(branch) {
		var berr error
		syncInfo, berr = c.shipBaseSyncInfo(project, repo, branch, preSyncHeadSHA)
		if berr != nil {
			return nil, nil, berr
		}
		if !syncInfo.skipBaseSync {
			c.mergeBaseIfForkedTwice(base)
			syncTarget := base
			switch {
			case *f.base != "" && codeindex.CheckRef(*f.base) == nil:
				syncTarget = "origin/" + *f.base
			case syncInfo.existingBase != "" && codeindex.CheckRef(syncInfo.existingBase) == nil:
				syncTarget = "origin/" + syncInfo.existingBase
			case len(stacked) > 0 && codeindex.CheckRef(stacked[0]) == nil:
				syncTarget = "origin/" + stacked[0]
			}
			if _, serr := c.syncBaseBeforePush(syncTarget); serr != nil {
				return nil, nil, serr
			}
		}
	}
	headAfterSync, _ := localGit("rev-parse", "HEAD")
	headAfterSync = strings.TrimSpace(headAfterSync)
	headMovedBySync := preSyncHeadSHA != "" && headAfterSync != "" && headAfterSync != preSyncHeadSHA
	rollbackSync := func() {
		if headMovedBySync && cleanTracked {
			_, _ = localGit("reset", "--hard", "--quiet", preSyncHeadSHA)
		}
	}
	c.flushShipTranscript()
	fallbackTree := ""
	if headMovedBySync {
		fallbackTree = preSyncTree
	}
	tested := c.sendTestEvidenceWithFallback(project, repo, key, f.summary, fallbackTree)
	body := *f.body
	var bodyInputs *prBodyInputs
	switch {
	case *f.file == "-":
		b, err := readAll(os.Stdin)
		if err != nil {
			rollbackSync()
			return nil, nil, err
		}
		body = b
	case *f.file != "":
		b, err := os.ReadFile(*f.file) // #nosec G304 -- the file the user named
		if err != nil {
			rollbackSync()
			return nil, nil, err
		}
		body = string(b)
	case body == "":
		summary := summarize(commits, f.summary)
		body, err = c.renderPRBody(key, text, summary, *f.check, tested)
		if err != nil {
			rollbackSync()
			return nil, nil, err
		}
		bodyInputs = &prBodyInputs{Summary: summary, Message: strings.TrimSpace(f.summary)}
		for _, cm := range commits {
			bodyInputs.Commits = append(bodyInputs.Commits, strings.TrimSpace(cm.subject+"\n\n"+trimTrailers(cm.body)))
		}
		if tested != nil {
			bodyInputs.Tested = tested.Line
		}
	}
	req := map[string]any{"stacked_on": stacked, "head": branch, "base": *f.base, "title": text, "body": body, "draft": *f.draft, "ready": *f.ready, "issue": key, "for": f.finishing, "also": f.also, "repo": repo, "urgent": *f.urgent,
		"allow_duplicate": f.allowDuplicate != nil && *f.allowDuplicate, "no_arm": f.noArm, "review": intent, "reason": strings.TrimSpace(*f.skipReview), "force": *f.force}
	f.addShipWords(req)
	if ct, err := localGit("log", "-1", "--format=%ct", "HEAD"); err == nil {
		if t, err := strconv.ParseInt(strings.TrimSpace(ct), 10, 64); err == nil {
			req["head_time"] = t
		}
	}
	var headSHA string
	if sha, err := localGit("rev-parse", "HEAD"); err == nil {
		if sha = strings.TrimSpace(sha); sha != "" {
			headSHA = sha
			req["head_sha"] = sha
		}
	}
	effectiveBase := *f.base
	resolvedBase := base
	if effectiveBase == "" && syncInfo.existingBase != "" && codeindex.CheckRef(syncInfo.existingBase) == nil {
		if ref := baseRef(syncInfo.existingBase); ref != "" {
			if _, err := localGit("rev-parse", "--verify", "-q", ref+"^{commit}"); err == nil {
				effectiveBase = syncInfo.existingBase
				resolvedBase = ref
			}
		}
	}
	ch := changeFacts(effectiveBase)
	if ch != nil {
		req["change"] = ch
	}
	if bodyInputs != nil {
		req["body_inputs"] = bodyInputs
	}
	if b, err := json.Marshal(req); err == nil && len(b) > maxOpenRequest {
		rollbackSync()
		return nil, nil, c.usage("the pull request is too large to send (%d bytes with its description; the server takes at most %d): shorten the description or leave -f/--body out and let Waypoint write it", len(b), maxOpenRequest)
	}
	if err := c.preflightBeforePush(project, repo, branch, *f.base, resolvedBase, key, f.finishing, headSHA, ch); err != nil {
		rollbackSync()
		return nil, nil, err
	}
	if !*f.noPush {
		if _, err := localGit("push", "--set-upstream", "origin", branch); err != nil {
			rollbackSync()
			return nil, nil, err
		}
	}
	raw, _, err := c.postOpen(project, req)
	if err != nil {
		return nil, nil, err
	}
	var o openedPR
	if err := jsonInto(raw, &o); err != nil {
		return nil, nil, err
	}
	if o.Pull == nil && o.Held == "" {
		return nil, nil, errors.New("the server opened the pull request but didn't describe it")
	}
	o.key, o.branch, o.why, o.tested = key, branch, why, tested
	return &o, raw, nil
}

type shipBaseSyncPlan struct {
	existingBase string
	skipBaseSync bool
}

func (c *cli) shipBaseSyncInfo(project, repo, branch, headSHA string) (shipBaseSyncPlan, error) {
	q := url.Values{}
	if repo != "" {
		q.Set("repo", repo)
	}
	if branch != "" {
		q.Set("head", branch)
	}
	if headSHA != "" {
		q.Set("head_sha", headSHA)
	}
	path := "/api/v1/projects/" + esc(project) + "/pulls/base-sync"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	raw, err := c.call("GET", path, nil)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && (ae.status == http.StatusNotFound || ae.status == http.StatusMethodNotAllowed) {
			return shipBaseSyncPlan{}, nil
		}
		return shipBaseSyncPlan{}, err
	}
	var resp core.ShipBaseSyncInfo
	if jerr := jsonInto(raw, &resp); jerr != nil {
		return shipBaseSyncPlan{}, fmt.Errorf("base-sync check returned unreadable response: %w", jerr)
	}
	return shipBaseSyncPlan{
		existingBase: strings.TrimSpace(resp.ExistingBase),
		skipBaseSync: resp.SkipBaseSync,
	}, nil
}

type preflightInfo struct {
	secretsMode string
}

// preflightBeforePush runs deterministic pre-ship gates on the server AND a
// full per-commit local secret scan of the commits the push uploads BEFORE git push so
// blocked changes — including secrets committed and later deleted in branch
// history or in >256KiB diffs — never reach the remote forge (WP-2069).
func (c *cli) preflightBeforePush(project, repo, branch, base, resolvedBase string, issue, finishing, headSHA string, ch map[string]any) error {
	pre, err := c.preflightServer(project, repo, branch, base, issue, finishing, headSHA, ch)
	if err != nil {
		return err
	}
	return c.scanPushedHistorySecrets(pre.secretsMode, base, resolvedBase)
}

func (c *cli) preflightServer(project, repo, branch, base, issue, finishing, headSHA string, ch map[string]any) (preflightInfo, error) {
	preReq := map[string]any{
		"repo":     repo,
		"head":     branch,
		"base":     base,
		"issue":    issue,
		"for":      finishing,
		"head_sha": headSHA,
	}
	if ch != nil {
		preReq["change"] = ch
	}
	info := preflightInfo{secretsMode: "block"}
	raw, err := c.call("POST", "/api/v1/projects/"+esc(project)+"/pulls/preflight", preReq)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && (ae.status == http.StatusNotFound || ae.status == http.StatusMethodNotAllowed) {
			// Older server without /pulls/preflight: still scan commit history locally.
		} else {
			return info, err
		}
	} else {
		var rep core.PipelineDeterministicReport
		if jerr := jsonInto(raw, &rep); jerr != nil {
			return info, fmt.Errorf("pre-ship preflight returned unreadable response: %w", jerr)
		}
		for _, r := range rep.Results {
			if r.Check == "secrets" && r.Mode != "" {
				info.secretsMode = r.Mode
			}
		}
		if rep.Blocked {
			return info, fmt.Errorf("pre-ship quality gate blocked before push: %s", strings.Join(rep.Failures, "; "))
		}
	}
	return info, nil
}

func (c *cli) scanPushedHistorySecrets(secretsMode, base, resolvedBase string) error {
	if secretsMode == "off" {
		return nil
	}
	ref := strings.TrimSpace(resolvedBase)
	if ref == "" {
		ref = baseRef(strings.TrimSpace(base))
	}
	if ref == "" {
		ref = defaultBranchRef(".")
	}
	if ref == "" {
		if secretsMode == "block" {
			return fmt.Errorf("pre-ship quality gate blocked before push: [secrets] could not determine base ref for local commit-history secret scan")
		}
		return nil
	}
	// Scan every commit being pushed (not just the net diff) so a secret added in
	// commit 1 and removed in commit 2 is still caught before reaching the remote.
	// Those are the commits no branch of origin has: a local parent or base
	// branch ahead of origin goes up with the push (audit 2467.3), and what is
	// on origin already is published, so it can't block every later ship
	// (audit 2467.10). With nothing of origin's here, everything past the base.
	revs := []string{ref + "..HEAD"}
	if out, err := localGit("for-each-ref", "--count=1", "--format=%(refname)", "refs/remotes/origin"); err == nil && out != "" {
		revs = []string{"HEAD", "--not", "--remotes=origin"}
	}
	historyDiff, derr := pushedHistoryDiff(revs)
	if derr != nil {
		if secretsMode == "block" {
			return fmt.Errorf("pre-ship quality gate blocked before push: [secrets] local git history scan failed: %w", derr)
		}
		if !c.asJSON {
			_, _ = fmt.Fprintf(c.err, "Quality warning: [secrets] local git history scan failed: %v\n", derr)
		}
		return nil
	}
	if findings := core.PipelineScanDiffLeaks(historyDiff); len(findings) > 0 {
		msg := fmt.Sprintf("found %d potential credential leak(s) in the commits to push: %s", len(findings), findings[0].Message)
		if len(findings) > 1 {
			msg += fmt.Sprintf(" (+%d more)", len(findings)-1)
		}
		msg += " (rewrite history if a secret was added in an earlier commit and later deleted, or add `wp:allow-secret` for intentional synthetic fixtures)"
		if secretsMode == "block" {
			return fmt.Errorf("pre-ship quality gate blocked before push: [secrets] %s", msg)
		}
		if !c.asJSON {
			_, _ = fmt.Fprintf(c.err, "Quality warning: [secrets] %s\n", msg)
		}
	}
	return nil
}

// pushedHistoryDiff is the patch of every commit revs names, merges as what
// they changed over an automatic merge. A git without remerge diffs (before
// 2.36) shows a merge against its first parent instead, which holds that and
// more (audit 2467.11).
func pushedHistoryDiff(revs []string) (string, error) {
	diff := func(merges string) (string, error) {
		args := []string{
			"-c", "core.quotepath=off",
			"log", "-p", "--diff-merges=" + merges,
			"--no-color", "--no-ext-diff", "--no-textconv", "--text",
			"--no-renames", "--unified=0",
		}
		return localGit(append(args, revs...)...)
	}
	out, err := diff("remerge")
	if err != nil && strings.Contains(err.Error(), "remerge") {
		return diff("first-parent")
	}
	return out, err
}

// maxShipWordLen mirrors the server's bound on -m and --summary
// (maxCommentLen, internal/core/issues.go; checked in OpenPullRequest,
// internal/core/pr_open.go): a ship over it is refused, so it is refused here
// before the branch is pushed.
const maxShipWordLen = 50_000

// maxOpenRequest mirrors the server's bound on a JSON request body
// (decodeBody's 2<<20, internal/api/server.go), which the pull request's
// description rides in.
const maxOpenRequest = 2 << 20

// checkShipWords refuses -m or --summary over what the server keeps.
func (f prOpenFlags) checkShipWords() error {
	for _, w := range []struct {
		flag  string
		v     string
		given bool
	}{{"-m", f.summary, f.messageGiven}, {"--summary", f.shipSummary, f.shipSummaryGiven}} {
		if n := len(strings.TrimSpace(w.v)); w.given && n > maxShipWordLen {
			return fmt.Errorf("%s is too long (%d bytes; at most %d)", w.flag, n, maxShipWordLen)
		}
	}
	return nil
}

// addShipWords puts the ship's -m and --summary in the request, each only
// when it was given.
func (f prOpenFlags) addShipWords(req map[string]any) {
	if f.messageGiven {
		req["message"] = strings.TrimSpace(f.summary)
	}
	if f.shipSummaryGiven {
		req["summary"] = strings.TrimSpace(f.shipSummary)
	}
}

// postOpen asks the server to open the pull request. Opening is idempotent
// (the pull request open from the branch comes back), so a forge that didn't
// answer is asked again (WP-265). A server from before -m and --summary went
// with the ship rejects their keys as unknown: it is asked again without
// them, once, and the line says so; the --summary stays kept here, as it was
// before they went to the server (WP-1370).
func (c *cli) postOpen(project string, req map[string]any) (raw []byte, oldServer bool, err error) {
	send := func() ([]byte, error) {
		for i := 0; ; i++ {
			raw, err := c.call("POST", "/api/v1/projects/"+esc(project)+"/pulls", req)
			var ae *apiError
			if err == nil || i >= len(prOpenRetries) || !errors.As(err, &ae) || !ae.transient() {
				return raw, err
			}
			_, _ = fmt.Fprintf(c.err, "wp: %v; trying again in %s\n", err, prOpenRetries[i])
			prOpenSleep(prOpenRetries[i])
		}
	}
	raw, err = send()
	_, m := req["message"]
	_, sm := req["summary"]
	if err != nil && (m || sm) && unknownShipWords(err) {
		delete(req, "message")
		delete(req, "summary")
		raw, err = send()
		if err != nil {
			return raw, false, err
		}
		_, _ = fmt.Fprintln(c.err, droppedShipWordsNote(m, sm))
		return raw, true, nil
	}
	return raw, false, err
}

// droppedShipWordsNote says what an older server couldn't keep: only the words
// the ship gave.
func droppedShipWordsNote(message, summary bool) string {
	switch {
	case message && summary:
		return "Note: this server is older and can't keep your -m and --summary for a pull request it opens itself; your --summary stays kept here and shows when the turn ends."
	case summary:
		return "Note: this server is older and can't keep your --summary for a pull request it opens itself; it stays kept here and shows when the turn ends."
	}
	return "Note: this server is older and can't keep your -m for a pull request it opens itself."
}

// prOpenRetries are the waits before asking again to open a pull request
// the forge didn't answer about; prOpenSleep waits (tests skip it).
var (
	prOpenRetries = []time.Duration{5 * time.Second, 20 * time.Second}
	prOpenSleep   = time.Sleep
)

type commitInfo struct {
	subject, body string
	merge         bool
}

func localGit(args ...string) (string, error) {
	cmd := exec.Command("git", args...) // #nosec G204 G702 -- fixed git subcommands; values are arguments, not a shell
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(errb.String()); msg != "" {
			return "", &gitErr{err, fmt.Sprintf("git %s: %s", args[0], msg)}
		}
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

type gitErr struct {
	err error
	msg string
}

func (e *gitErr) Error() string { return e.msg }
func (e *gitErr) Unwrap() error { return e.err }

func isExit(err error, code int) bool {
	var ee *exec.ExitError
	return errors.As(err, &ee) && ee.ExitCode() == code
}

// baseRef is the branch the pull request goes against, as a local ref:
// --base, origin's HEAD, else origin/main or origin/master.
func baseRef(flag string) string {
	if flag != "" {
		if codeindex.CheckRef(flag) != nil {
			return ""
		}
		if _, err := localGit("rev-parse", "--verify", "-q", "origin/"+flag); err == nil {
			return "origin/" + flag
		}
		return flag
	}
	if ref, err := localGit("symbolic-ref", "-q", "--short", "refs/remotes/origin/HEAD"); err == nil && ref != "" {
		return ref
	}
	for _, b := range []string{"origin/main", "origin/master"} {
		if _, err := localGit("rev-parse", "--verify", "-q", b); err == nil {
			return b
		}
	}
	return ""
}

// commitsSince lists the commits on HEAD that base (and the refs in not)
// lack, oldest first. Only the branch's own line counts (--first-parent): a
// merge of main into the branch brings main's commits, which a base not
// fetched since don't exclude, and their keys aren't this change's issue
// (WP-487: #206's commits named WP-418 and it was linked to #219).
func commitsSince(base string, not ...string) []commitInfo {
	args := []string{"log", "--first-parent", "--reverse", "--format=%P%x1f%s%x1f%b%x1e", base + "..HEAD"}
	if len(not) > 0 {
		args = append(append(args, "--not"), not...)
	}
	out, err := localGit(args...)
	if err != nil {
		return nil
	}
	var cs []commitInfo
	for _, rec := range strings.Split(out, "\x1e") {
		rec = strings.TrimSpace(rec)
		if rec == "" {
			continue
		}
		parents, rest, ok := strings.Cut(rec, "\x1f")
		if !ok {
			continue
		}
		subj, body, _ := strings.Cut(rest, "\x1f")
		cs = append(cs, commitInfo{
			subject: strings.TrimSpace(subj),
			body:    strings.TrimSpace(body),
			merge:   len(strings.Fields(parents)) > 1,
		})
	}
	return cs
}

// stackedOn lists the other branches on origin that HEAD was built on: their
// tips are in HEAD but not in base. The branch's own remote copy and base
// don't count.
func stackedOn(base, branch string) []string {
	out, err := localGit("for-each-ref", "--merged", "HEAD", "--no-merged", base, "--format=%(refname:short)", "refs/remotes/origin")
	if err != nil {
		return nil
	}
	var refs []string
	for _, r := range strings.Fields(out) {
		if r == "origin" || r == "origin/HEAD" || r == base || r == "origin/"+branch {
			continue
		}
		refs = append(refs, r)
		local := "refs/heads/" + strings.TrimPrefix(r, "origin/")
		if _, err := localGit("rev-parse", "--verify", "--quiet", local); err == nil {
			if _, err := localGit("merge-base", "--is-ancestor", local, "HEAD"); err != nil {
				continue
			}
			refs = append(refs, local)
		}
	}
	return refs
}

// mergeBaseIfForkedTwice merges the base in when HEAD forks from it at more
// than one commit: a branch stacked on another that also merged the base in,
// once the base has merged the lower branch. Each host's diff then starts
// from one of those commits, often the merge of the base, and shows what the
// lower branches changed as this pull request's change, so its reviewers
// review other pull requests' code (WP-467). With the base merged in, its tip
// is the only fork point. It runs after the title and summary are worked out,
// so the merge names neither. A merge that doesn't go through is left to the
// person: the merge line pushes to no branch of a pull request that rides a
// candidate, and brings a front that can't ride one up to date on its own
// branch (WP-ADR152).
func (c *cli) mergeBaseIfForkedTwice(base string) {
	if name, ok := strings.CutPrefix(base, "origin/"); ok && codeindex.CheckRef(name) == nil {
		_, _ = localGit("fetch", "-q", "origin", name)
	}
	out, err := localGit("merge-base", "--all", base, "HEAD")
	n := len(strings.Fields(out))
	if err != nil || n < 2 {
		return
	}
	if _, err := localGit("rev-parse", "-q", "--verify", "MERGE_HEAD"); err == nil {
		_, _ = fmt.Fprintf(c.err, "Notice: this branch forks from %s at %d commits, so its diff will show other pull requests' changes, and a merge is already under way here. Finish it, then git merge %s if that merge wasn't of it.\n", base, n, shellJoin([]string{base}))
		return
	}
	if _, err := localGit("merge", "-q", "--no-edit", base); err != nil {
		_, _ = localGit("merge", "--abort")
		_, _ = fmt.Fprintf(c.err, "Notice: this branch forks from %s at %d commits, so its diff will show other pull requests' changes, and merging %s in failed (%v). Resolve that with git merge %s.\n", base, n, base, err, shellJoin([]string{base}))
		return
	}
	_, _ = fmt.Fprintf(c.err, "Merged %s in: this branch forked from it at %d commits, so its diff would have shown other pull requests' changes.\n", base, n)
}

// headAlreadyPushed reports whether HEAD is already at refs/remotes/origin/<branch>,
// meaning this ship/open has no unpushed commits and must not mutate HEAD by
// auto-merging base (which would move an already-reviewed or already-pushed head).
func headAlreadyPushed(branch string) bool {
	if branch == "" || codeindex.CheckRef(branch) != nil {
		return false
	}
	head, err := localGit("rev-parse", "--verify", "-q", "HEAD^{commit}")
	if err != nil || strings.TrimSpace(head) == "" {
		return false
	}
	remote, err := localGit("rev-parse", "--verify", "-q", "refs/remotes/origin/"+branch+"^{commit}")
	if err != nil || strings.TrimSpace(remote) == "" {
		return false
	}
	return strings.TrimSpace(head) == strings.TrimSpace(remote)
}

// syncBaseBeforePush fetches target (an origin/<branch> base ref: main or a
// stacked parent) and merges it into HEAD before pushing when HEAD is behind
// and the merge is completely clean (verified first with git merge-tree
// --write-tree without mutating the worktree). Only remote-tracking origin/*
// refs are merged so unpushed local-only branches are never pulled into HEAD.
// Dirty tracked files, an in-progress merge, a failed fetch, or any conflict
// leave the working tree untouched. An error is returned only if a direct merge
// failed and could not be cleanly aborted, so openPR refuses to push from a
// conflicted checkout.
func (c *cli) syncBaseBeforePush(target string) (bool, error) {
	name, ok := strings.CutPrefix(target, "origin/")
	if !ok || name == "" || codeindex.CheckRef(target) != nil || codeindex.CheckRef(name) != nil {
		return false, nil
	}
	if _, err := localGit("rev-parse", "-q", "--verify", "MERGE_HEAD"); err == nil {
		return false, nil
	}
	if status, err := localGit("status", "--porcelain", "--untracked-files=no"); err != nil || status != "" {
		return false, nil
	}
	if _, err := localGit("fetch", "-q", "origin", name); err != nil {
		return false, nil
	}
	if _, err := localGit("rev-parse", "-q", "--verify", target+"^{commit}"); err != nil {
		return false, nil
	}
	behindOut, err := localGit("rev-list", "--count", "HEAD.."+target)
	if err != nil {
		return false, nil
	}
	behind, err := strconv.Atoi(strings.TrimSpace(behindOut))
	if err != nil || behind <= 0 {
		return false, nil
	}
	if _, err := localGit("merge-tree", "--write-tree", "--no-messages", "HEAD", target); err != nil {
		if gitExitCode(err) == 1 {
			_, _ = fmt.Fprintf(c.err, "Notice: %s is %d commit%s ahead of this branch with conflicts; skipping automatic merge before push (resolve with git merge %s).\n",
				target, behind, map[bool]string{true: "", false: "s"}[behind == 1], shellJoin([]string{target}))
			return false, nil
		}
		// Older git without `merge-tree --write-tree`: fall through to direct
		// merge with verified abort below.
	}
	if _, err := localGit("merge", "-q", "--no-edit", target); err != nil {
		abortErr := error(nil)
		if _, aerr := localGit("merge", "--abort"); aerr != nil {
			abortErr = aerr
		}
		if _, mhErr := localGit("rev-parse", "-q", "--verify", "MERGE_HEAD"); mhErr == nil {
			return false, fmt.Errorf("automatic merge of %s before push failed (%v) and could not be aborted cleanly (%v): resolve or abort the merge before pushing", target, err, abortErr)
		}
		_, _ = fmt.Fprintf(c.err, "Notice: %s is %d commit%s ahead of this branch, and automatic merge before push failed (%v); skipping (resolve with git merge %s).\n",
			target, behind, map[bool]string{true: "", false: "s"}[behind == 1], err, shellJoin([]string{target}))
		return false, nil
	}
	_, _ = fmt.Fprintf(c.err, "Merged %s in (%d commit%s behind) before pushing.\n",
		target, behind, map[bool]string{true: "", false: "s"}[behind == 1])
	return true, nil
}

// stackBranches are the branch names of the refs a branch is stacked on
// (stackedOn), nearest first: fewest commits of HEAD's own line between it
// and HEAD (--first-parent: a side branch merged in isn't nearer for it). A
// branch known by two refs, its pushed tip and a newer local one, counts
// from the nearer.
func stackBranches(refs []string) []string {
	type near struct {
		name   string
		n      int
		onLine bool
	}
	line := map[string]bool{}
	if out, err := localGit("rev-list", "--first-parent", "HEAD"); err == nil {
		for _, h := range strings.Fields(out) {
			line[h] = true
		}
	}
	var bs []near
	for _, r := range refs {
		name := strings.TrimPrefix(r, "origin/")
		if strings.HasPrefix(r, "refs/heads/") {
			name = strings.TrimPrefix(r, "refs/heads/")
		}
		out, err := localGit("rev-list", "--count", "--first-parent", r+"..HEAD")
		if err != nil {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(out))
		if err != nil {
			continue
		}
		on := false
		if tip, err := localGit("rev-parse", "-q", "--verify", r+"^{commit}"); err == nil {
			on = line[strings.TrimSpace(tip)]
		}
		if i := slices.IndexFunc(bs, func(b near) bool { return b.name == name }); i >= 0 {
			if n < bs[i].n {
				bs[i].n = n
			}
			bs[i].onLine = bs[i].onLine || on
			continue
		}
		bs = append(bs, near{name, n, on})
	}
	slices.SortStableFunc(bs, func(a, b near) int {
		if a.n != b.n {
			return a.n - b.n
		}
		if a.onLine != b.onLine {
			if a.onLine {
				return -1
			}
			return 1
		}
		return 0
	})
	names := make([]string, len(bs))
	for i, b := range bs {
		names[i] = b.name
	}
	return names
}

var branchKeyRE = lazyre.New(`(?i)(?:^|[^A-Za-z0-9])([A-Z][A-Z0-9]{1,9}-[0-9]+)(?:[^A-Za-z0-9]|$)`)

// issueFor finds the issue the change is for, its title, and why it was
// chosen ("--issue", "branch", "claim" or "commit"). In order: --issue; a key
// in the branch name; keys in the commits (the claimed task first if it is
// one of them); the task taken in this very checkout, only when nothing else
// names an issue, with a note. A key that isn't an issue is ignored unless it was asked for. A
// task taken or named in the commits is only used when its issue is in the
// project the repo is scoped to (wp help scope) and isn't finished; a claim
// or key that is skipped says so on stderr, and --issue overrides (WP-162).
func (c *cli) issueFor(sc *scope, flag, branch, repo string, commits []commitInfo) (key, title, why string) {
	type found struct {
		title, project string
		closed         bool
		status         string
		merged         int
	}
	look := func(k string) (found, bool) {
		raw, err := c.call("GET", "/api/v1/issues/"+esc(strings.ToUpper(k)), nil)
		if err != nil {
			return found{}, false
		}
		var is struct {
			Key        string `json:"key"`
			Title      string `json:"title"`
			ProjectKey string `json:"project_key"`
			Status     struct {
				Name     string `json:"name"`
				Category string `json:"category"`
			} `json:"status"`
			Links []struct {
				Kind   string `json:"kind"`
				State  string `json:"state"`
				Repo   string `json:"repo"`
				Number *int   `json:"number"`
			} `json:"links"`
		}
		if jsonInto(raw, &is) != nil || is.Key == "" {
			return found{}, false
		}
		f := found{is.Title, is.ProjectKey, isClosedCategory(is.Status.Category), is.Status.Name, 0}
		for _, l := range is.Links {
			if l.Kind == "pull" && l.State == "merged" && l.Number != nil && (repo == "" || strings.EqualFold(l.Repo, repo)) {
				f.merged = *l.Number
				break
			}
		}
		return f, true
	}
	skip := func(k, from, reason string) {
		fmt.Fprintf(c.err, "Not linking %s (%s): %s. Use --issue %s to link it anyway.\n", k, from, reason, k)
	}
	usable := func(k, from string, needOpen bool) (string, bool) {
		f, ok := look(k)
		if !ok {
			return "", false
		}
		if sc != nil && !sc.all() && !sc.contains(f.project) {
			skip(k, from, "it is in project "+f.project+", not "+sc.names())
			return "", false
		}
		if needOpen && f.closed {
			skip(k, from, "it is "+f.status)
			return "", false
		}
		if needOpen && f.merged != 0 {
			skip(k, from, fmt.Sprintf("its pull request #%d already merged", f.merged))
			return "", false
		}
		return f.title, true
	}
	if flag != "" {
		k := strings.ToUpper(flag)
		f, _ := look(k)
		return k, f.title, "--issue"
	}
	if m := branchKeyRE.FindStringSubmatch(branch); m != nil {
		if t, ok := usable(m[1], "the branch name", false); ok {
			return strings.ToUpper(m[1]), t, "branch"
		}
	}
	var claimKey string
	if dir, err := os.Getwd(); err == nil {
		if _, cl := c.state.claimFor(dir); cl != nil {
			claimKey = strings.ToUpper(cl.Key)
		}
	}
	var mentioned []string
	for _, cm := range commits {
		for _, s := range []string{cm.subject, cm.body} {
			for _, m := range branchKeyRE.FindAllStringSubmatch(s, -1) {
				k := strings.ToUpper(m[1])
				if !slices.Contains(mentioned, k) {
					mentioned = append(mentioned, k)
				}
			}
		}
	}
	if claimKey != "" && slices.Contains(mentioned, claimKey) {
		if t, ok := usable(claimKey, "the task taken here", true); ok {
			return claimKey, t, "claim"
		}
	}
	for _, k := range mentioned {
		if t, ok := usable(k, "the commit messages", true); ok {
			return k, t, "commit"
		}
	}
	if claimKey != "" {
		if t, ok := usable(claimKey, "the task taken here", true); ok {
			fmt.Fprintf(c.err, "Note: no usable issue key in the branch name or commits; linking %s, the task taken here. Use --issue to choose another.\n", claimKey)
			return claimKey, t, "claim"
		}
	}
	return "", "", ""
}

func isClosedCategory(cat string) bool { return cat == "done" || cat == "canceled" }

// defaultPRTitle chooses a pull request title when --title is omitted and no
// issue is linked (WP-2286). For multi-commit branches with opaque generated
// names (e.g. t3/<hex>, pure hex hashes, worktree-*, agent-*), prefer the
// first line of -m (msg) or the first meaningful non-merge commit subject
// rather than turning the opaque branch name into the title.
func defaultPRTitle(branch, msg string, commits []commitInfo) string {
	firstMeaningful := func() string {
		fallback := ""
		for _, cm := range commits {
			subj := prtitle.FirstTitleLine(cm.subject)
			if subj == "" || cm.merge || prtitle.IsMergeCommitSubject(subj) {
				continue // a merge subject is never a title
			}
			if fallback == "" {
				fallback = subj
			}
			if !prtitle.IsNoiseCommitSubject(subj) {
				return subj
			}
		}
		return fallback
	}
	if len(commits) == 1 {
		subj := prtitle.FirstTitleLine(commits[0].subject)
		if subj != "" && !commits[0].merge && !prtitle.IsNoiseCommitSubject(subj) {
			return subj
		}
		if t := prtitle.FirstTitleLine(msg); t != "" {
			return t
		}
		if subj != "" {
			return subj
		}
	}
	if len(commits) > 1 && !prtitle.IsOpaqueBranch(branch) {
		return prtitle.HumanBranch(branch)
	}
	if t := prtitle.FirstTitleLine(msg); t != "" {
		return t
	}
	if t := firstMeaningful(); t != "" {
		return t
	}
	if !prtitle.IsOpaqueBranch(branch) {
		return prtitle.HumanBranch(branch)
	}
	return "Changes"
}

const defaultPRBody = `## Summary

{{.Summary}}
{{if .Key}}
Issue: {{.Key}}{{if .IssueURL}} ({{.IssueURL}}){{end}}
{{end}}
## Checks run

{{.Checks}}
`

const defaultPRChecks = "- [ ] Tests, lint and type checks run for this change"

type prBodyData struct {
	Summary, Key, IssueURL, Title, Checks string
}

// prBodyInputs is core.PRBodyInputs: what the description was rendered
// from, for the model that may reword its Summary.
type prBodyInputs struct {
	Summary string   `json:"summary"`
	Message string   `json:"message,omitempty"`
	Commits []string `json:"commits,omitempty"`
	Tested  string   `json:"tested,omitempty"`
}

// renderPRBody fills the repo's template (.waypoint/pr-body.md) or the
// default with the summary (summarize), the issue and the checks.
func (c *cli) renderPRBody(key, title, summary, checks string, tested *shipEvidence) (string, error) {
	root, _ := localGit("rev-parse", "--show-toplevel")
	read := func(name string) string {
		if root == "" {
			return ""
		}
		b, err := os.ReadFile(filepath.Join(root, ".waypoint", name)) // #nosec G304 -- a fixed name under the repo
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	}
	d := prBodyData{Summary: summary, Key: key, Title: title, Checks: strings.TrimSpace(checks)}
	if key != "" && c.server() != "" {
		d.IssueURL = c.server() + "/issue/" + esc(key)
	}
	custom := d.Checks
	if custom == "" {
		custom = read("pr-checks.md")
	}
	d.Checks = cmpStr(custom, defaultPRChecks)
	if tested != nil && tested.Line != "" {
		lines := "- " + tested.Line + "\n"
		for _, l := range tested.BenchLines {
			lines += "- " + l + "\n"
		}
		d.Checks = strings.TrimSpace(lines + custom)
	}
	src := cmpStr(read("pr-body.md"), defaultPRBody)
	t, err := template.New("body").Option("missingkey=error").Parse(src)
	if err != nil {
		return "", fmt.Errorf(".waypoint/pr-body.md: %w", err)
	}
	var b bytes.Buffer
	if err := t.Execute(&b, d); err != nil {
		return "", fmt.Errorf(".waypoint/pr-body.md: %w", err)
	}
	return strings.TrimSpace(b.String()) + "\n", nil
}

// summarize is the description's Summary: wp ship's -m, the author's own
// account, then a bullet per commit unless -m is the only commit's message;
// without -m, one commit's message, or a bullet per subject.
func summarize(commits []commitInfo, msg string) string {
	if msg = strings.TrimSpace(msg); msg != "" {
		if len(commits) == 0 || (len(commits) == 1 && strings.HasPrefix(msg, commits[0].subject)) {
			return msg
		}
		var b strings.Builder
		b.WriteString(msg + "\n\nCommits:\n")
		for _, cm := range commits {
			b.WriteString("- " + cm.subject + "\n")
		}
		return strings.TrimSpace(b.String())
	}
	if len(commits) == 1 {
		s := commits[0].subject
		if b := trimTrailers(commits[0].body); b != "" {
			s += "\n\n" + b
		}
		return s
	}
	var b strings.Builder
	for _, cm := range commits {
		b.WriteString("- " + cm.subject + "\n")
	}
	return strings.TrimSpace(b.String())
}

// trimTrailers drops Co-Authored-By and similar trailer lines from a body.
func trimTrailers(body string) string {
	var keep []string
	for _, l := range strings.Split(body, "\n") {
		if m, _, ok := strings.Cut(l, ":"); ok && !strings.Contains(m, " ") && strings.Contains(m, "-") && len(m) < 30 {
			continue
		}
		keep = append(keep, l)
	}
	return strings.TrimSpace(strings.Join(keep, "\n"))
}

func readAll(f *os.File) (string, error) {
	var b bytes.Buffer
	_, err := b.ReadFrom(f)
	return b.String(), err
}

// unknownShipWords is the old server's answer to a ship that sends -m or
// --summary: its strict decoder doesn't know those keys (WP-1370). It is a 400
// or a 422 whose text, in {"error":...}, in another JSON key or as plain text,
// says unknown field "message" or "summary". A page (HTML, a proxy's) or any
// other field is not it.
func unknownShipWords(err error) bool {
	var ae *apiError
	if !errors.As(err, &ae) || (ae.status != http.StatusBadRequest && ae.status != http.StatusUnprocessableEntity) {
		return false
	}
	texts := []string{ae.msg}
	if body := strings.TrimSpace(ae.body); body != "" {
		if strings.Contains(strings.ToLower(ae.ctype), "html") || strings.HasPrefix(body, "<") {
			return ae.msg != "" && namesShipWords(ae.msg)
		}
		var v any
		if json.Unmarshal([]byte(body), &v) == nil {
			texts = append(texts, jsonStrings(v)...)
		} else {
			texts = append(texts, body)
		}
	}
	for _, t := range texts {
		if namesShipWords(t) {
			return true
		}
	}
	return false
}

func namesShipWords(s string) bool {
	return strings.Contains(s, `unknown field "message"`) || strings.Contains(s, `unknown field "summary"`)
}

// jsonStrings are the string values anywhere in a decoded JSON value.
func jsonStrings(v any) []string {
	switch v := v.(type) {
	case string:
		return []string{v}
	case []any:
		var out []string
		for _, x := range v {
			out = append(out, jsonStrings(x)...)
		}
		return out
	case map[string]any:
		var out []string
		for _, x := range v {
			out = append(out, jsonStrings(x)...)
		}
		return out
	}
	return nil
}

// factAsks reads a needs-the-agent fact from the server: unsaid (a server from
// before the facts) is asking, the safe answer (WP-1370).
func factAsks(b *bool) bool { return b == nil || *b }

// isRepoManualMergePolicy reports whether ByHand reasons describe an intended
// repository manual-merge setting (Merge automatically off or base-branch scope)
// rather than an unexpected branch/review hold (WP-2999).
func isRepoManualMergePolicy(reasons []string) bool {
	if len(reasons) == 0 {
		return true
	}
	for _, r := range reasons {
		if !strings.Contains(r, "merges by hand") && !strings.Contains(r, "Merge automatically") {
			return false
		}
	}
	return true
}

// moveShipped puts a task the pull request is linked to In Review with the
// ship's message as a comment, and lets its claim and session hold go; the
// merge then finishes it with the others linked to the pull request. false:
// it stayed where it was (problem says why).
func (c *cli) moveShipped(k, url, msg string, problem func(string)) bool {
	if _, err := c.call("POST", "/api/v1/issues/"+esc(k)+"/transition", map[string]string{"status": "In Review", "via_link": url}); err != nil {
		problem("left " + k + " where it was: " + err.Error() + " (run wp edit " + k + " --status \"In Review\")")
		return false
	}
	if strings.TrimSpace(msg) != "" {
		if _, err := c.call("POST", "/api/v1/issues/"+esc(k)+"/comments", map[string]string{"body": msg}); err != nil {
			problem("comment on " + k + " not saved: " + err.Error())
		}
	}
	c.forgetClaim(k)
	c.sessionDone(k)
	return true
}

// shipAlso settles the other tasks of wp ship A B once the pull request is
// open: the server linked them as it opened it, and each goes In Review as
// the first does. One that isn't linked is said to be, with the command that
// fixes it, and never left out silently (WP-1426).
func (c *cli) shipAlso(so shipOpts, o *openedPR, d *prDetail, msg string, also []string, note, problem func(string)) {
	for _, k := range also {
		if !slices.Contains(o.AlsoLinked, k) {
			if !namesKey(o.Warning, k) {
				problem(k + " isn't linked to the pull request: run wp link " + k + " " + d.URL)
			}
			continue
		}
		switch {
		case *so.noMove:
			note("also linked " + k)
		case c.moveShipped(k, d.URL, msg, problem):
			note("also " + k + " In Review")
		}
	}
}
