package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Checks, as the decision sees them.
const (
	checkAbsent    = ""
	checkQueued    = "queued"
	checkRunning   = "running"
	checkAgreed    = "agreed"
	checkDisagreed = "disagreed"
	checkDidnt     = "didn't run"
)

// roundIn is every fact the decision rests on.
type roundIn struct {
	State      string // RoundPending ... RoundFailed
	Read       string // readPending, readDone, readFailed
	Audit      string // "" none, or an audit status
	Undecided  int    // findings of the round's audits nobody decided
	Decided    int
	Check      string // check*
	CheckMarks int    // marks the check disagrees with
	Session    bool   // a live session could take what Waypoint tells it
	RunOpen    bool
	PROpen     bool
	// Superseded: the round's decision scheduled another review round, which
	// (or one its own decision scheduled, and so on) is what the branch waits
	// on now; the round is not shipped again while one is live, and
	// SinceChange is then the time since the newest of them changed.
	// SuccessorLive: a round anywhere in that chain is still pending or
	// running (even past heldScreenWait, e.g. a 5h audit).
	Superseded    bool
	SuccessorLive bool
	// Unshipped: the round is before a pull request, the branch is recorded as
	// pushed and no pull request is open for it.
	Unshipped bool
	// Carried: a step carries the round, or the branch is before its pull
	// request and the round's session is live in the open run: someone is on it.
	Carried bool
	// SessionEnded: the round's session has ended.
	SessionEnded bool
	// ShipAsks: the session's own `wp ship` is asking what it means for the
	// round (reviewFirst, the report). Started: the round's prompt went in.
	ShipAsks, Started bool
	// ShipAudited: the session's plain `wp ship` reaches a round still
	// pending whose audit it may have read itself (WP-919): the facts are
	// State, Audit (its status), ReadNothing (the audit read nothing, so the
	// round's own prompt reviews) and Undecided (findings left to decide).
	ShipAudited, ReadNothing bool
	// Stopped, Subagents: the round's session just stopped (its turn ended),
	// with background agents of the review still going.
	Stopped, Subagents bool
	// Release: why a round that didn't run to its end is released (Waypoint
	// opens the pull request without it); "" when a person's decision stands
	// or the session is asked again.
	Release string
	// What leaves a round that is before a pull request alone once its run
	// has ended (WP-1325): the task is resolved
	// or has its pull request linked, the pull request that existed when the
	// round was scheduled was merged or closed since (PRGone: the person's
	// decision, so no other is opened), a newer round of the task (or its
	// decision's next round) carries the branch, or another session holds
	// the task now. SinceEnd is how long ago the latest of the round's end,
	// its run's, its session's and the session's move to another task was.
	Resolved, Linked, PRGone, Newer, Taken bool
	// Halted: Waypoint stopped shipping the round for good and told a person
	// (beforePR.ShipStop).
	Halted   bool
	SinceEnd time.Duration
	// ShipSpent: Waypoint's own ship of this ended round has failed for
	// shipGiveUp, counted from its first try, and nothing stopped it yet.
	ShipSpent bool
	// Idle: the session went idle (autopilot's step saw it) and the round's Stop never came.
	Idle bool
	// What a review of the round is, read once by roundInOf (WP-1370): Audit
	// is the status of the audit whose findings are the round's (the session's
	// own report of its review, else the reviewer's: AuditID, OwnID), ReadNothing
	// says it read nothing, HandedOver that the round's slow audit went on as the
	// pull request's and holds the merge (stakesNoClaude), Decisions how many
	// review-again decisions the round has. A pull request opens only on a
	// review that read something, or one handed over (reviewed).
	Own, HandedOver bool
	AuditID, OwnID  int64
	Decisions       int
	// ShipOpens asks the one question reviewAgain used to answer from its own
	// reads: a ship (the session's, or the server's) is about to open the
	// round's pull request, so is the round reviewed?
	ShipOpens bool
	// Ages: since the round started, and since the thing it waits on last changed
	// (the check settled, the round ended, the audit ended).
	SinceStart, SinceChange time.Duration
	// CLIUndelivered: a non-Claude CLI session has queued review:<round> or
	// check:<audit> findings in session_messages that haven't been picked up yet
	// and no AwaitShipNews wait is currently polling for them (WP-2094).
	// SinceQueued is how long the message has waited undelivered; CLI is the
	// harness name ("antigravity", "codex", etc.).
	CLIUndelivered bool
	SinceQueued    time.Duration
	CLI            string
	// ExistingPR and ClaimHeld: this round is on an already-open PR (or a PR
	// opened by unreviewed failover) while the task is still claimed by this
	// round's own agent (not released or taken by another agent), so session
	// end or moving on releases and disarms rather than interrupting and
	// lifting reviewHold on an armed PR (WP-2094, Audit 2511.1).
	ExistingPR, ClaimHeld bool
}

// outcome kinds.
const (
	doNothing = iota
	doWait
	doTell
	doShip
	doShipCarried
	doRelease
	doFinish
	doEnd
	doReport
	doHold
	// doReleaseAfterRunEnded: the run ended (or its session did) with the round
	// done, failed, skipped or interrupted for Waypoint's own reason, and the
	// branch has no pull request. heldUnshipped, reviveHeldRounds,
	// reaskHeldRound and reviewFirstAtStop all need an open run, so nothing
	// else would ever pick it up: advanceRound opens it (releaseEnded), inside
	// the window and with the back-off the round's ship tries keep.
	doReleaseAfterRunEnded
	// doSettle: the pull request that existed when the round was scheduled was
	// merged or closed while the run is open: nothing is opened, the round
	// ends and the run with it.
	doSettle
)

type roundOut struct {
	Do    int
	For   string        // what a wait or a tell is for
	Until time.Duration // how much longer a wait or a tell may last
	Why   string        // why a release, an end or a carried ship
	To    string        // the state a doEnd ends the round in
	// Settled says why a doNothing leaves a round alone for good: the only
	// answer that names no one to act later. Every doNothing has one.
	Settled string
	// Need says what a tell asks of the session (needReport, needMarks), and
	// Told, on a doEnd, that the end is told to the person with these words:
	// the round had no review, so nothing was opened.
	Need, Told string
}

// What a tell asks of the session.
const (
	needReport = "report"
	needMarks  = "marks"
)

// reviewed says the round has a review a pull request may open on (WP-1370):
// one that read something (the reviewer's audit done and not read-nothing, or
// the session's own report of it), or one handed over to the pull request
// (stakesNoClaude), whose audit holds the merge, or one that a decision was recorded on
// (it passed this very question). An audit that failed, was
// cancelled, ran over its limit or read nothing is no review.
func (in roundIn) reviewed() bool {
	return in.Own || in.HandedOver || in.Decisions > 0 || (in.Audit == AuditDone && !in.ReadNothing)
}

// noReviewAnswer answers for a round with no review (ok) and says nothing (not
// ok) for one that has one. A review still going is waited on, to a limit; one
// that is none is the session's to report, to a deadline; and a round whose
// session is gone, or whose deadline passed, ends and tells the person once.
// The server never opens a pull request for it.
func noReviewAnswer(in roundIn) (roundOut, bool) {
	if in.reviewed() {
		return roundOut{}, false
	}
	noReview := func(why string) roundOut {
		return roundOut{Do: doEnd, To: RoundFailed, Why: why, Told: "No review of this round was recorded (" + why + "), so Waypoint opened nothing. Run `wp ship` again to start a new review round."}
	}
	if in.Audit == AuditQueued || in.Audit == AuditRunning {
		if in.SinceStart >= reviewRunMax+autopilotNothingRetry {
			return noReview("its review never finished"), true
		}
		return roundOut{Do: doWait, For: "the review's audit", Until: max(reviewRunMax+autopilotNothingRetry-in.SinceStart, 0)}, true
	}
	if in.Session && in.SinceChange < heldScreenWait {
		return roundOut{Do: doTell, Need: needReport, For: "the session's report of its review", Until: max(heldScreenWait-in.SinceChange, 0)}, true
	}
	why := "the session had no report of it by the deadline"
	if !in.Session {
		why = "the session that was to report it is gone"
	}
	return noReview(why), true
}

// decideOpens is decideRound's answer when a ship is about to open the
// round's pull request (ShipOpens): reviewAgain asks it, and the Done and ended
// cases of decideRound ask the same gate. It decides whether this round may
// open; whether another review round comes first is reviewAgain's policy
// (the check of marks, the score, the next round), asked of a round that is
// doShip here.
func decideOpens(in roundIn) roundOut {
	if out, ok := noReviewAnswer(in); ok {
		return out
	}
	if in.Undecided > 0 {
		return undecidedAnswer(in, needMarks)
	}
	return roundOut{Do: doShip}
}

// undecidedAnswer is the one answer for a round whose findings are not all
// decided, so a ship's question and the sweep agree on the same facts: while
// a session is there and the wait isn't over, the session is told to decide
// them; past the wait, or with no session, the round is released with its
// findings carried. need is what the tell asks (needMarks for a ship).
func undecidedAnswer(in roundIn, need string) roundOut {
	if in.Session && in.SinceChange < heldScreenWait {
		return roundOut{Do: doTell, Need: need, For: "the session to decide what the review found", Until: max(heldScreenWait-in.SinceChange, 0)}
	}
	return roundOut{Do: doRelease, Why: fmt.Sprintf("%s the review found weren't decided in %d hours", plural1(in.Undecided, "thing"), int(heldScreenWait.Hours()))}
}

// strandedShipWindow is how long after a round ended, or after its run or
// session ended or moved on if that was later, Waypoint keeps trying to open
// the pull request it left unopened.
const strandedShipWindow = 24 * time.Hour

// endOf: a round nothing will carry on, which ends in a state of its own
// (sweepRounds carries it out). One whose check Waypoint is on, in an
// open run, is Waypoint's: it ships or releases, it isn't ended here.
func endOf(in roundIn) (roundOut, bool) {
	switch {
	case in.State == RoundRunning && in.RunOpen && in.Check != checkAbsent:
		return roundOut{}, false
	case in.Unshipped && (in.State == RoundRunning || in.State == RoundPending) && in.ExistingPR && in.ClaimHeld && !in.Taken && (!in.RunOpen || in.SessionEnded):
		why := "the session ended during the review"
		if !in.RunOpen && !in.SessionEnded {
			why = "the session moved on during the review"
		}
		return roundOut{Do: doRelease, Why: why}, true
	case in.Unshipped && !in.RunOpen && in.State == RoundPending:
		return roundOut{Do: doEnd, To: RoundSkipped, Why: "the run ended before the review started"}, true
	case in.Unshipped && !in.RunOpen && in.State == RoundRunning:
		return roundOut{Do: doEnd, To: RoundInterrupted, Why: "the run ended during the review"}, true
	case in.State == RoundPending && !in.Carried:
		return roundOut{Do: doEnd, To: RoundSkipped, Why: "autopilot moved on without it"}, true
	case in.State == RoundRunning && in.Idle:
		return roundOut{Do: doEnd, To: RoundFailed, Why: "no report came back: the session went idle without one"}, true
	case in.State == RoundRunning && in.SessionEnded:
		return roundOut{Do: doEnd, To: RoundInterrupted, Why: "the session ended during the review"}, true
	case in.State == RoundRunning && in.SinceStart > reviewRunMax+autopilotNothingRetry && (!in.Unshipped || !in.RunOpen):
		return roundOut{Do: doEnd, To: RoundFailed, Why: fmt.Sprintf("no report came back within %d hours", int(reviewRunMax.Hours()))}, true
	}
	return roundOut{}, false
}

// readWait is how long a round's report may stay unread before Waypoint
// stops waiting on it.
const readWait = heldScreenWait

// CLIReviewUndeliveredWait is how long a queued review:<round> or check:<audit>
// message for a non-Claude CLI session (cliPolledSession) waits undelivered with
// no active AwaitShipNews poller before Waypoint fails over and opens the pull
// request unarmed with findings carried to its review gate (WP-2094).
const CLIReviewUndeliveredWait = 15 * time.Minute

// cliUndeliveredDecision returns the failover release or bounded wait decision
// for a CLI-polled session with an undelivered queued review or check message
// (WP-2094).
func cliUndeliveredDecision(in roundIn, do int, waitFor, releaseWhy string, capWait, capElapsed time.Duration) roundOut {
	if in.SinceQueued >= CLIReviewUndeliveredWait {
		return roundOut{Do: doRelease, Why: releaseWhy}
	}
	left := func(limit, since time.Duration) time.Duration { return max(limit-since, 0) }
	return roundOut{Do: do, For: waitFor, Until: min(left(CLIReviewUndeliveredWait, in.SinceQueued), left(capWait, capElapsed))}
}

// decideRound is the one decision of whether a round's pull request opens,
// and the one reader of a round's review (roundInOf). It never returns
// doNothing for an open run whose pull request isn't open, and no wait or tell
// outlasts its limit. A round with no recorded review never answers a ship
// (R1, WP-1370). The boundary with reviewAgain: decideRound decides whether
// the round may open (and, for the session's ship, ShipOpens, what holds it);
// reviewAgain keeps the review-again policy past that gate (the check of
// the marks, the score, scheduling round N+1) and renders decideRound's holds.
func decideRound(in roundIn) roundOut {
	if in.ShipOpens {
		return decideOpens(in)
	}
	if in.ShipAsks {
		if in.State == RoundRunning || in.State == RoundDone || (in.State == RoundFailed && in.Started) {
			return roundOut{Do: doReport}
		}
		return roundOut{Do: doNothing, Settled: "a ship from the session is no report of a round that isn't under way or never started"}
	}
	if in.ShipAudited {
		switch {
		case in.State != RoundPending:
			return roundOut{Do: doNothing, Settled: "only a round still pending is ended by the session's reading of its audit"}
		case in.Audit != AuditDone:
			return roundOut{Do: doNothing, Settled: "its audit is none, under way or didn't finish: the round's own prompt or its step decides"}
		case in.ReadNothing:
			return roundOut{Do: doNothing, Settled: "its audit read nothing, so the round's own prompt reviews"}
		case in.Undecided > 0:
			return roundOut{Do: doTell, For: "the session to decide what the audit found", Until: heldScreenWait}
		}
		return roundOut{Do: doReport}
	}
	if in.Stopped && in.State == RoundRunning {
		switch {
		case in.Subagents:
			return roundOut{Do: doWait, For: "the review's background agents", Until: readWait}
		case in.Check == checkQueued || in.Check == checkRunning:
			return roundOut{Do: doWait, For: "the check of the marks", Until: checkPatience}
		}
		return roundOut{Do: doReport}
	}
	if in.RunOpen && in.Unshipped && in.PRGone && !in.PROpen && !in.ExistingPR {
		return roundOut{Do: doSettle, Why: "its pull request was merged or closed while the review was under way"}
	}
	if !in.RunOpen {
		if out, ok := endOf(in); ok {
			return out
		}
		return decideEnded(in)
	}
	if in.PROpen {
		return roundOut{Do: doFinish}
	}
	if out, ok := endOf(in); ok {
		return out
	}
	left := func(limit time.Duration, since time.Duration) time.Duration { return max(limit-since, 0) }
	if in.Superseded {
		if in.SuccessorLive {
			return roundOut{Do: doWait, For: "the review round its decision scheduled", Until: heldScreenWait}
		}
		if in.SinceChange >= heldScreenWait {
			return roundOut{Do: doRelease, Why: "the review round its decision scheduled never settled"}
		}
		return roundOut{Do: doWait, For: "the review round its decision scheduled", Until: left(heldScreenWait, in.SinceChange)}
	}
	switch in.Check {
	case checkQueued, checkRunning:
		if in.SinceChange >= checkPatience+heldScreenWait {
			return roundOut{Do: doShipCarried, Why: "the check of its marks never settled"}
		}
		return roundOut{Do: doWait, For: "the check of the marks", Until: left(checkPatience+heldScreenWait, in.SinceChange)}
	case checkDisagreed:
		if in.CLIUndelivered {
			why := fmt.Sprintf("the check of its marks disagreed with %s, and the %s session didn't pick it up within %d minutes", plural1(in.CheckMarks, "mark"), cmp(in.CLI, "CLI"), int(CLIReviewUndeliveredWait.Minutes()))
			if in.SinceQueued >= CLIReviewUndeliveredWait || (in.Session && in.SinceChange < heldScreenWait) {
				return cliUndeliveredDecision(in, doTell, "the CLI session to pick up the marks the check disagrees with", why, heldScreenWait, in.SinceChange)
			}
		}
		if in.Session && in.SinceChange < heldScreenWait {
			return roundOut{Do: doTell, For: "the session to decide the marks the check disagrees with", Until: left(heldScreenWait, in.SinceChange)}
		}
		if !in.Session {
			return roundOut{Do: doRelease, Why: fmt.Sprintf("the check of its marks disagreed with %s, and no session was left to take it up", plural1(in.CheckMarks, "mark"))}
		}
		return roundOut{Do: doRelease, Why: fmt.Sprintf("the check of its marks disagreed with %s, and the session didn't take it up in %d hours", plural1(in.CheckMarks, "mark"), int(heldScreenWait.Hours()))}
	}
	switch in.State {
	case RoundRunning:
		if in.Check == checkAgreed {
			return roundOut{Do: doShip}
		}
		if in.Check == checkDidnt {
			return roundOut{Do: doShipCarried, Why: "the check of its marks didn't run"}
		}
		if in.CLIUndelivered {
			if in.SinceQueued < CLIReviewUndeliveredWait && in.SinceStart >= reviewRunMax+autopilotNothingRetry {
				return roundOut{Do: doRelease, Why: "no report came back"}
			}
			why := fmt.Sprintf("the %s session didn't pick up the adversarial review findings within %d minutes", cmp(in.CLI, "CLI"), int(CLIReviewUndeliveredWait.Minutes()))
			if in.AuditID != 0 {
				why = fmt.Sprintf("%s%d, %s), but the %s session didn't pick up its findings within %d minutes",
					heldReviewEnded, in.AuditID, plural1(in.Undecided, "finding"), cmp(in.CLI, "CLI"), int(CLIReviewUndeliveredWait.Minutes()))
			}
			return cliUndeliveredDecision(in, doWait, "the CLI session to pick up the review findings", why, reviewRunMax+autopilotNothingRetry, in.SinceStart)
		}
		if in.SinceStart >= reviewRunMax+autopilotNothingRetry {
			return roundOut{Do: doRelease, Why: "no report came back"}
		}
		return roundOut{Do: doWait, For: "the review's report", Until: left(reviewRunMax+autopilotNothingRetry, in.SinceStart)}
	case RoundPending:
		if in.SinceChange >= heldScreenWait {
			return roundOut{Do: doRelease, Why: "the review didn't finish"}
		}
		return roundOut{Do: doWait, For: "the review", Until: left(heldScreenWait, in.SinceChange)}
	case RoundDone:
		if out, ok := noReviewAnswer(in); ok && in.Unshipped {
			return out
		}
		switch {
		case in.Read == readFailed:
			return roundOut{Do: doRelease, Why: "Waypoint couldn't read the review's report"}
		case in.Read == readPending:
			if in.SinceChange >= readWait {
				return roundOut{Do: doRelease, Why: "Waypoint couldn't read the review's report in time"}
			}
			return roundOut{Do: doWait, For: "Waypoint to read the review's report", Until: left(readWait, in.SinceChange)}
		case in.Undecided > 0:
			return undecidedAnswer(in, "")
		case in.Check == checkDidnt:
			return roundOut{Do: doShipCarried, Why: "the check of its marks didn't run"}
		}
		return roundOut{Do: doShip}
	}
	if in.Release == "" {
		return roundOut{Do: doHold, Why: "the review " + in.State}
	}
	return roundOut{Do: doRelease, Why: in.Release}
}

// decideEnded: a round whose run has ended and that no end of its own
// applies to. Waypoint opens the pull request it left, unless something
// leaves it alone for good (Settled says what).
func decideEnded(in roundIn) roundOut {
	left := func(why string) roundOut { return roundOut{Do: doNothing, Settled: why} }
	switch {
	case !in.Unshipped:
		return left("the round isn't before a pull request")
	case in.Halted:
		return left("Waypoint stopped shipping it and told a person")
	case in.PROpen:
		return left("its pull request is open")
	case in.PRGone:
		return left("its pull request was merged or closed: a person's decision")
	case in.Linked:
		return left("the task has its pull request")
	case in.Resolved:
		return left("the task is resolved")
	case in.Superseded:
		return left("a later round carries the branch")
	case in.Newer:
		return left("a newer round carries the task")
	case in.Taken:
		return left(takenWhy)
	case in.ShipSpent:
		return roundOut{Do: doEnd, To: RoundFailed, Why: "Waypoint gave up opening its pull request"}
	case in.SinceEnd > strandedShipWindow:
		return left("it ended longer ago than Waypoint keeps trying")
	}
	switch in.State {
	case RoundDone:
		if out, ok := noReviewAnswer(in); ok {
			return out
		}
		return roundOut{Do: doReleaseAfterRunEnded, Why: "its adversarial review finished and the run ended before its pull request opened"}
	case RoundFailed, RoundSkipped, RoundInterrupted:
		if in.Release == "" {
			return left("a person's decision, or a new ask for the review, stands")
		}
		return roundOut{Do: doReleaseAfterRunEnded, Why: in.Release + "; the run ended before its pull request opened"}
	}
	return left("the round ends in its own state first")
}

// roundInOf reads the facts decideRound needs.
func (s *Service) roundInOf(ctx context.Context, id int64) (roundIn, error) {
	var in roundIn
	r, err := roundByID(ctx, s.db.R, id)
	if err != nil || r == nil {
		return in, errOr(err, ErrNotFound)
	}
	now := s.nowMS()
	in.State = r.state
	in.Started = r.startedAt.Valid
	started := nonzero(r.startedAt.Int64, r.createdAt)
	in.SinceStart = time.Duration(max(now-started, 0)) * time.Millisecond
	in.SinceChange = time.Duration(max(now-nonzero(r.ended.Int64, started), 0)) * time.Millisecond
	in.Read = r.readState
	if in.RunOpen, err = roundRunOpen(ctx, s.db.R, id); err != nil {
		return in, err
	}
	var successorUpdated int64
	// UNION, not UNION ALL: it ends on a record that names an earlier round.
	if err := s.db.R.QueryRowContext(ctx, `WITH RECURSIVE chain(id) AS (
			SELECT next_round_id FROM review_again_decisions WHERE round_id = ? AND coalesce(next_round_id, 0) != 0
			UNION
			SELECT d.next_round_id FROM review_again_decisions d JOIN chain c ON d.round_id = c.id WHERE coalesce(d.next_round_id, 0) != 0
		)
		SELECT EXISTS (SELECT 1 FROM chain),
			EXISTS (SELECT 1 FROM chain c JOIN work_log w ON w.id = c.id WHERE w.state IN ('pending', 'running')),
			coalesce((SELECT max(w.updated_at) FROM chain c JOIN work_log w ON w.id = c.id), 0)`, id).Scan(&in.Superseded, &in.SuccessorLive, &successorUpdated); err != nil {
		return in, err
	}
	if bp := roundBeforePR(ctx, s.db.R, id); bp != nil {
		in.Unshipped = true
		in.Halted = bp.ShipStop != ""
		var hasOpenPR bool
		if err := s.db.R.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pull_requests WHERE repo = ? COLLATE NOCASE AND head_ref = ? AND state IN ('open', 'draft') AND (head_repo = '' OR head_repo = repo COLLATE NOCASE))`, bp.Repo, bp.Branch).Scan(&hasOpenPR); err != nil {
			return in, err
		}
		// A --review round scheduled on an already-open PR (bp.Existing) or a
		// PR opened by failover itself (bp.FailoverOpened) must not treat that
		// PR as a newly opened PR that finishes the round while its run is
		// still open; once the run has ended, the open PR still leaves an
		// ended round alone in decideEnded (WP-2094).
		if (!bp.Existing && !bp.FailoverOpened) || !in.RunOpen {
			in.PROpen = hasOpenPR
		}
		if (bp.Existing || bp.FailoverOpened) && hasOpenPR {
			in.ExistingPR = true
			if r.issueID != 0 {
				var claimedBy string
				if s.db.R.QueryRowContext(ctx, `SELECT coalesce(claimed_by, '') FROM issues WHERE id = ?`, r.issueID).Scan(&claimedBy) == nil && claimedBy != "" && claimedBy == s.shipAgent(ctx, r, "", r.sessionID.Int64) {
					// If /clear moved this run to a live successor session or
					// a newer open run took over the task, do not treat the old
					// round as holding the claim so failover never ends the
					// successor's active run (WP-2094, Audit 2539.3).
					var successorLive bool
					if r.runID.Valid && r.runID.Int64 != 0 {
						_ = s.db.R.QueryRowContext(ctx, `SELECT EXISTS (
							SELECT 1 FROM agent_runs ar JOIN agent_sessions sx ON sx.id = ar.session_id
							WHERE ar.id = ? AND ar.session_id != ? AND sx.ended_at IS NULL
						) OR EXISTS (
							SELECT 1 FROM agent_runs ar
							WHERE ar.issue_id = ? AND ar.id > ? AND ar.ended_at IS NULL
						)`, r.runID.Int64, r.sessionID.Int64, r.issueID, r.runID.Int64).Scan(&successorLive)
					}
					if !successorLive {
						in.ClaimHeld = true
					}
				}
			}
		}
		if err := s.db.R.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pull_requests WHERE repo = ? COLLATE NOCASE AND head_ref = ? AND state IN ('merged', 'closed')
			AND created_at <= ? AND updated_at >= ?)`, bp.Repo, bp.Branch, r.createdAt, r.createdAt).Scan(&in.PRGone); err != nil {
			return in, err
		}
		if err := s.endedFacts(ctx, r, &in); err != nil {
			return in, err
		}
	}
	var sessionCLI string
	if r.sessionID.Valid && r.sessionID.Int64 != 0 {
		var live bool
		if s.db.R.QueryRowContext(ctx, `SELECT ended_at IS NULL, coalesce(cli, '') FROM agent_sessions WHERE id = ?`, r.sessionID.Int64).Scan(&live, &sessionCLI) == nil {
			in.Session, in.SessionEnded = live, !live
		}
	}
	if in.State == RoundSkipped || in.State == RoundFailed || in.State == RoundInterrupted {
		if in.Release, err = s.releaseWhy(ctx, r, !in.RunOpen); err != nil {
			return in, err
		}
	}
	var stepLive bool
	if err := s.db.R.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM autopilot_steps WHERE review_id = ? AND state IN ('due', 'waiting', 'starting'))`, id).Scan(&stepLive); err != nil {
		return in, err
	}
	in.Carried = stepLive || (in.Unshipped && in.Session && in.RunOpen)
	var cid, checkSession int64
	switch err := s.db.R.QueryRowContext(ctx, `SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, id)).Scan(&cid); {
	case err == nil:
		a, err := s.auditRow(ctx, cid)
		if err != nil {
			return in, err
		}
		checkSession = a.sessionID
		switch todo, err := s.checkTodo(ctx, a); {
		case err != nil:
			return in, err
		case a.Status == AuditQueued:
			in.Check = checkQueued
		case a.Status == AuditRunning:
			in.Check = checkRunning
		case a.Status != AuditDone:
			in.Check = checkDidnt
		case len(todo) > 0:
			in.Check, in.CheckMarks = checkDisagreed, len(todo)
		default:
			in.Check = checkAgreed
		}
		var asked, settled int64
		_ = s.db.R.QueryRowContext(ctx, `SELECT created_at, coalesce(settled_at, 0) FROM code_audits WHERE id = ?`, cid).Scan(&asked, &settled)
		since := settled
		if in.Check == checkQueued || in.Check == checkRunning || settled == 0 {
			since = asked
		}
		if since > 0 {
			in.SinceChange = time.Duration(max(now-since, 0)) * time.Millisecond
		}
	case !errors.Is(err, sql.ErrNoRows):
		return in, err
	}
	if in.Superseded && successorUpdated > 0 {
		since := time.Duration(max(now-successorUpdated, 0)) * time.Millisecond
		if since < in.SinceChange {
			in.SinceChange = since
		}
	}
	checkCLI := sessionCLI
	if cid != 0 && checkSession == 0 {
		in.Session = false
		checkCLI = ""
	} else if cid != 0 && checkSession != r.sessionID.Int64 {
		var live bool
		if s.db.R.QueryRowContext(ctx, `SELECT ended_at IS NULL, coalesce(cli, '') FROM agent_sessions WHERE id = ?`, checkSession).Scan(&live, &checkCLI) == nil {
			in.Session = live
		} else {
			in.Session = false
			checkCLI = ""
		}
	}
	if err := s.reviewFacts(ctx, id, &in); err != nil {
		return in, err
	}
	if in.Check == checkDisagreed && cid != 0 {
		s.setCLIUndelivered(ctx, &in, checkSession, r.issueID, checkCLI, fmt.Sprintf("check:%d:%%", cid), true, now)
	} else if r.state == RoundRunning && in.Check == checkAbsent && r.sessionID.Valid {
		s.setCLIUndelivered(ctx, &in, r.sessionID.Int64, r.issueID, sessionCLI, fmt.Sprintf("review:%d", r.id), false, now)
	}
	return in, nil
}

// setCLIUndelivered populates in.CLIUndelivered, in.SinceQueued, and in.CLI
// when a non-Claude CLI session has a queued review or check message with no
// active AwaitShipNews poller for (sessionID, issueID) (WP-2094).
func (s *Service) setCLIUndelivered(ctx context.Context, in *roundIn, sessionID, issueID int64, cli, key string, like bool, now int64) {
	if sessionID == 0 || !IsCLIPolledHarness(cli) {
		return
	}
	q := `SELECT created_at FROM session_messages WHERE session_id = ? AND step_key = ? AND state = 'queued' ORDER BY id DESC LIMIT 1`
	if like {
		q = `SELECT created_at FROM session_messages WHERE session_id = ? AND step_key LIKE ? AND state = 'queued' ORDER BY id DESC LIMIT 1`
	}
	var queuedAt int64
	if s.db.R.QueryRowContext(ctx, q, sessionID, key).Scan(&queuedAt) == nil && !s.shipWaits.held(sessionID, issueID, s.now()) {
		in.CLIUndelivered = true
		in.SinceQueued = time.Duration(max(now-queuedAt, 0)) * time.Millisecond
		in.CLI = cli
	}
}

// reviewFacts reads, once and for every decider, what a review of the round
// is (roundIn: Audit, ReadNothing, Own, HandedOver, AuditID, OwnID,
// Decisions, Undecided, Decided): the audit whose findings are the round's is
// the session's own report of the review it ran, else the reviewer's
// (againAuditSQL); a reviewer still going is the round's until it ends.
func (s *Service) reviewFacts(ctx context.Context, id int64, in *roundIn) error {
	var own, chosen int64
	var note string
	if err := s.db.R.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM review_again_decisions WHERE round_id = w.id), w.audit_note,
			coalesce(`+againOwnSQL+`, 0), coalesce(`+againReviewerSQL+`, 0) FROM work_log w WHERE w.id = ?`, id).Scan(&in.Decisions, &note, &own, &chosen); err != nil {
		return err
	}
	in.OwnID, in.Own = own, own != 0
	in.AuditID = own
	if in.AuditID == 0 {
		in.AuditID = chosen
	}
	if in.AuditID == 0 {
		if rv, err := s.roundReviewer(ctx, id); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		} else if rv != nil && (rv.Status == AuditQueued || rv.Status == AuditRunning) {
			in.AuditID = rv.ID
		}
	}
	in.HandedOver = in.AuditID == 0 && strings.Contains(note, stakesNoClaude)
	ids := []int64{in.AuditID}
	seen := map[int64]bool{}
	for _, aid := range ids {
		if aid == 0 || seen[aid] {
			continue
		}
		seen[aid] = true
		a, err := s.auditRow(ctx, aid)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if aid == in.AuditID {
			in.Audit = a.Status
		}
		if a.Status != AuditDone {
			continue
		}
		if err := s.loadFindings(ctx, a); err != nil {
			return err
		}
		if a.readNothing() {
			if aid == in.AuditID {
				in.ReadNothing = true
			}
			continue
		}
		todo := len(s.roundTodo(ctx, a))
		in.Undecided += todo
		in.Decided += len(a.Findings) - todo
	}
	return nil
}

// sameHolder is true of a run, aliased as given, of round w's holder: the
// round's own run, or a run on its task of the round's session. Where the run
// or the round has no session to compare, it is a run of the agent the
// round's run was, opened by the same token's user (the claim path opens a
// run with no session for a caller that names none, and a sessionless caller
// names its agent unchecked, so the name alone says nothing of who holds it).
func sameHolder(o string) string {
	return `(` + o + `.id IS w.run_id OR (` + o + `.issue_id = w.issue_id AND (
		(w.session_id IS NOT NULL AND ` + o + `.session_id IS w.session_id)
		OR ((w.session_id IS NULL OR ` + o + `.session_id IS NULL) AND EXISTS (SELECT 1 FROM agent_runs ra WHERE ra.id = w.run_id
			AND ra.agent IS ` + o + `.agent AND ra.user_id IS NOT NULL AND ra.user_id IS ` + o + `.user_id)))))`
}

// holdsTask is true of a run, aliased as given, that holds its task: open,
// or paused (its session idle, waiting for its person) as its agent's latest
// run there while that agent still has the task's claim. holdingRun reads a
// paused run as holding the task too; expireRuns clears the claim when it
// lapses, and then the paused run holds nothing.
func holdsTask(o string) string {
	return `(` + o + `.ended_at IS NULL OR (` + o + `.outcome = 'paused'
		AND ` + o + `.id = (SELECT max(pl.id) FROM agent_runs pl WHERE pl.issue_id = ` + o + `.issue_id AND pl.agent = ` + o + `.agent)
		AND EXISTS (SELECT 1 FROM issues pc WHERE pc.id = ` + o + `.issue_id AND pc.claimed_by = ` + o + `.agent)))`
}

// newestHolding is true of a run, aliased as given, that no later run
// holding round w's task (holdsTask) follows: whoever took the task last
// holds it.
func newestHolding(o string) string {
	return `NOT EXISTS (SELECT 1 FROM agent_runs nx WHERE nx.issue_id = w.issue_id AND nx.id > ` + o + `.id AND ` + holdsTask("nx") + `)`
}

// carriesRound is true of a run, aliased as given, that carries round w: one
// of its holder's (sameHolder) that holds the task (holdsTask: open, or
// paused while its agent has the claim), with no other holder's run holding
// the task since. A session that took the task again after its claim expired
// carries the round in its new run (WP-1828), and a session paused on its
// task carries it until its claim lapses; another session that took the task
// after it holds the task, and the round waits on that one (takenRun).
// Holding is read by holdsTask here as in takenRun, so a round is never both
// carried and Taken, nor neither while one of its runs holds the task.
func carriesRound(o string) string {
	return holdsTask(o) + ` AND ` + sameHolder(o) + ` AND NOT EXISTS (SELECT 1 FROM agent_runs tk
		WHERE tk.issue_id = w.issue_id AND tk.id > ` + o + `.id AND ` + holdsTask("tk") + ` AND NOT ` + sameHolder("tk") + `)`
}

// roundRunOpen: a run carries the round (carriesRound: open, or paused with
// its agent's claim): the round waits on its marks and ships by the
// session's ship, and is not released behind a session still holding it. The round keeps its own run_id:
// a later run carries it rather than the round moving onto the new run.
func roundRunOpen(ctx context.Context, q queryer, round int64) (open bool, err error) {
	err = q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM work_log w JOIN agent_runs o ON `+carriesRound("o")+`
		WHERE w.id = ? AND w.run_id IS NOT NULL)`, round).Scan(&open)
	return open, err
}

// takenRun is the run o that makes round w Taken: the newest run holding
// its task (holdsTask: open, or another session's paused one whose agent
// still has the claim), when it isn't the round's holder's (sameHolder).
var takenRun = `o.issue_id = w.issue_id AND ` + holdsTask("o") + ` AND NOT ` + sameHolder("o") + ` AND ` + newestHolding("o")

// movedOnAt is when round w's session first started a run on another task
// after the run that carries the round (its newest open one, else the
// round's own); 0 if it hasn't. endedFacts, shipSettledRounds and
// reviveHeldRounds all read a session's move through it.
var movedOnAt = `coalesce((SELECT min(mv.started_at) FROM agent_runs mv WHERE mv.session_id = w.session_id AND mv.issue_id != w.issue_id
	AND mv.id > coalesce((SELECT max(h.id) FROM agent_runs h WHERE h.issue_id = w.issue_id AND ` + carriesRound("h") + `), w.run_id)), 0)`

// heldRunEnd is when the last of round w's holder's later runs on its task
// ended (sameHolder): a session that took the task again and let that claim
// lapse too. The round's window counts from there, not from its first run's
// end (shipSettledRounds filters by the same time).
var heldRunEnd = `coalesce((SELECT max(o.ended_at) FROM agent_runs o WHERE o.issue_id = w.issue_id AND o.id > w.run_id AND ` + sameHolder("o") + `), 0)`

// takenWhy is decideEnded's reason for a Taken round.
const takenWhy = "another session holds the task"

// noteTaken records on round id that Waypoint left it because another holder
// has its task (takenRun): the holder's run and when, in its before_pr, and a
// log line. It writes once per holder, so the sweep reading the round again
// doesn't repeat it. Every place that leaves a round Taken calls it
// (advanceRound, shipSettledRounds, shipNewsNow), so none leaves it unrecorded.
func (s *Service) noteTaken(ctx context.Context, id int64) {
	ctx = context.WithoutCancel(ctx)
	var run int64
	var sess sql.NullInt64
	var agent, key string
	var noted bool
	err := s.db.R.QueryRowContext(ctx, `SELECT o.id, o.session_id, o.agent, p.key || '-' || i.number,
			w.before_pr = '' OR coalesce(json_extract(w.before_pr, '$.taken_by'), 0) = o.id
		FROM work_log w JOIN issues i ON i.id = w.issue_id JOIN projects p ON p.id = i.project_id
		JOIN agent_runs o ON `+takenRun+` WHERE w.id = ? ORDER BY o.id DESC LIMIT 1`, id).Scan(&run, &sess, &agent, &key, &noted)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) { // no row: the holder left since the decision
			s.log.WarnContext(ctx, "review round: read who holds its task", "round", id, "err", err)
		}
		return
	}
	if noted { // a ship's answer polls this: no write once the holder is on record
		return
	}
	n, err := s.writeRows(ctx, `UPDATE work_log SET before_pr = json_set(before_pr, '$.taken_by', ?, '$.taken_at', ?)
		WHERE id = ? AND before_pr != '' AND coalesce(json_extract(before_pr, '$.taken_by'), 0) != ?`, run, s.nowMS(), id, run)
	if err != nil {
		s.log.WarnContext(ctx, "review round: record that another session holds its task", "round", id, "task", key, "run", run, "err", err)
		return
	}
	if n > 0 {
		s.log.InfoContext(ctx, "review round left: "+takenWhy, "round", id, "task", key, "run", run, "session", sess.Int64, "agent", agent)
	}
}

// takenText is what a ship is told of a Taken round: who holds the task, and
// what the caller can do about it.
func (s *Service) takenText(ctx context.Context, r *roundRow) string {
	var cwd, machine, agent, key string
	var seen int64
	var sess sql.NullInt64
	err := s.db.R.QueryRowContext(ctx, `SELECT o.session_id, o.agent, coalesce(x.cwd, ''), coalesce(x.machine, ''), coalesce(x.last_seen_at, 0), p.key || '-' || i.number
		FROM work_log w JOIN issues i ON i.id = w.issue_id JOIN projects p ON p.id = i.project_id
		JOIN agent_runs o ON `+takenRun+` LEFT JOIN agent_sessions x ON x.id = o.session_id
		WHERE w.id = ? ORDER BY o.id DESC LIMIT 1`, r.id).Scan(&sess, &agent, &cwd, &machine, &seen, &key)
	var who, whose string
	switch {
	case err != nil:
		// The holder left between the decision and this read: the next ask says what Waypoint does.
		return fmt.Sprintf("Waypoint's review round for this task is over (%s): %s.", r.state, takenWhy)
	case !sess.Valid:
		who, whose = "a run of "+agent+" with no session holds it", "That run's own"
	default:
		who, whose = sessionHoldsText("another session", cwd, machine, seen, s.nowMS()), "That session's own"
	}
	return fmt.Sprintf("Waypoint's review round for this task is over (%s): %s, so Waypoint opens no pull request for this round. %s `wp ship %s` ships the task. To ship it from this session instead, run `wp ship %s --review`: it starts a new review round.",
		r.state, who, whose, key, key)
}

// endedFacts reads what decides a round with no end of its own once its run
// has ended (roundIn: Resolved ... SinceEnd), and whether its session moved
// on to another task. roundInOf reads it for every round before a pull
// request, whether its run is open or not.
func (s *Service) endedFacts(ctx context.Context, r *roundRow, in *roundIn) error {
	now := s.nowMS()
	var updated, runEnd, sessEnd, moved, heldEnd int64
	err := s.db.R.QueryRowContext(ctx, `SELECT w.updated_at, coalesce((SELECT ended_at FROM agent_runs WHERE id = w.run_id), 0),
			coalesce((SELECT ended_at FROM agent_sessions WHERE id = w.session_id), 0),
			`+movedOnAt+`,
			`+heldRunEnd+`,
			i.resolved_at IS NOT NULL,
			EXISTS (SELECT 1 FROM external_links l WHERE l.issue_id = w.issue_id AND l.kind = 'pull'),
			w.id != (SELECT max(m.id) FROM work_log m WHERE m.kind = 'review' AND m.issue_id = w.issue_id),
			EXISTS (SELECT 1 FROM agent_runs o WHERE `+takenRun+`)
		FROM work_log w JOIN issues i ON i.id = w.issue_id WHERE w.id = ?`, r.id).Scan(&updated, &runEnd, &sessEnd, &moved, &heldEnd, &in.Resolved, &in.Linked, &in.Newer, &in.Taken)
	if err != nil {
		return err
	}
	in.SinceEnd = time.Duration(max(now-max(updated, runEnd, sessEnd, moved, heldEnd), 0)) * time.Millisecond
	// A ship that has been failing counts its window from its first try:
	// the end of the run says nothing of how long Waypoint has kept at it.
	if bp := roundBeforePR(ctx, s.db.R, r.id); bp != nil && bp.ShipFirst != 0 && bp.ShipStop == "" {
		in.SinceEnd = time.Duration(max(now-bp.ShipFirst, 0)) * time.Millisecond
		in.ShipSpent = in.SinceEnd >= shipGiveUp
	}
	if moved > 0 && in.RunOpen {
		ended := in.State == RoundDone || in.State == RoundSkipped || in.State == RoundFailed || in.State == RoundInterrupted
		if ended || time.Duration(max(now-moved, 0))*time.Millisecond > heldStopLost {
			in.RunOpen = false
		}
	}
	return nil
}

// releaseEnded is the release of a round whose run ended
// (doReleaseAfterRunEnded): the pull request opens without the review, or
// with what it found carried to its gate, as it would have in an open run.
func (s *Service) releaseEnded(ctx context.Context, id int64, out roundOut) error {
	return s.shipRound(ctx, shipRoundIn{round: id, why: out.Why + "; its session had ended or moved on by then", ended: true})
}

// settleRound ends a round whose pull request was merged or closed while the
// run was open (doSettle), and the run with it: nothing is opened.
func (s *Service) settleRound(ctx context.Context, id int64, r *roundRow, out roundOut) error {
	if r == nil {
		return nil
	}
	if r.state == RoundPending || r.state == RoundRunning {
		s.setRoundNow(ctx, id, []string{r.state}, RoundSkipped, out.Why)
	}
	return s.endHeldRun(ctx, SystemActor(), r.issueID, s.shipAgent(ctx, r, "", r.sessionID.Int64))
}

// advanceRound asks decideRound and does what it says for a round with a
// before-PR ship: the one place a server-side ship or release is decided.
// It returns the decision, so a caller can tell a wait from a ship.
func (s *Service) advanceRound(ctx context.Context, id int64) (roundOut, error) {
	ctx, cancel := context.WithTimeout(ctx, shipBudget)
	defer cancel()
	in, err := s.roundInOf(ctx, id)
	if err != nil {
		return roundOut{}, err
	}
	out := decideRound(in)
	if out.Do == doNothing && out.Settled == takenWhy {
		s.noteTaken(ctx, id)
	}
	r, _ := roundByID(ctx, s.db.R, id)
	if !in.Unshipped && out.Do != doEnd {
		return roundOut{Do: doNothing}, nil
	}
	switch out.Do {
	case doEnd:
		if out.Told != "" {
			err = s.endUnreviewed(ctx, id, r, out)
			return out, err
		}
		if bp := roundBeforePR(ctx, s.db.R, id); bp != nil && bp.ShipFirst != 0 && bp.ShipStop == "" {
			why := bp.ShipErr
			if why == "" {
				why = "its last try left no error"
			}
			if s.shipEnds(ctx, id, errors.New(why), true) {
				return out, nil
			}
		}
		s.setRoundNow(ctx, id, []string{in.State}, out.To, out.Why)
		return out, nil
	case doSettle:
		err = s.settleRound(ctx, id, r, out)
		return out, err
	case doReleaseAfterRunEnded:
		err = s.releaseEnded(ctx, id, out)
	case doShip, doShipCarried:
		err = s.shipReviewed(ctx, id)
	case doFinish:
		err = s.shipRound(ctx, shipRoundIn{round: id, skipGate: true})
	case doRelease:
		err = s.shipRound(ctx, shipRoundIn{round: id, why: out.Why})
		if err == nil && r != nil && r.state == RoundRunning {
			s.setRoundNow(ctx, id, []string{RoundRunning}, RoundFailed, out.Why)
			s.cancelQueuedRoundNews(ctx, id)
		}
	}
	if out.Do == doShip || out.Do == doShipCarried || out.Do == doRelease || out.Do == doFinish || out.Do == doReleaseAfterRunEnded {
		key := ""
		if r != nil {
			key = r.key
		}
		s.shipTried(ctx, id, key, s.nowMS(), err)
		if err != nil && s.shipEnds(ctx, id, err, false) {
			err = nil
		}
	}
	return out, err
}

func errOr(err, fallback error) error {
	if err != nil {
		return err
	}
	return fallback
}

func nonzero(a, b int64) int64 {
	if a != 0 {
		return a
	}
	return b
}

// decideIdle is the decision for a round whose session went idle without
// its Stop coming (autopilot's step): a check Waypoint is on is waited for;
// otherwise the round ends failed.
func (s *Service) decideIdle(ctx context.Context, id int64) (roundOut, error) {
	in, err := s.roundInOf(ctx, id)
	if err != nil {
		return roundOut{}, err
	}
	in.Idle = true
	return decideRound(in), nil
}

// shipOwed: Waypoint ships (or releases) the round now, for the callers that
// carry a round without being the sweep (autopilot's step): it advances it as
// decideRound says, and returns the decision and the ship's error.
func (s *Service) shipOwed(ctx context.Context, id int64) (roundOut, error) {
	if id == 0 {
		return roundOut{}, nil
	}
	if bp := roundBeforePR(ctx, s.db.R, id); bp != nil && bp.ShipErr != "" && bp.ShipStop == "" && !s.shipDue(ctx, id, s.nowMS()) {
		if in, err := s.roundInOf(ctx, id); err != nil || !in.ShipSpent {
			return roundOut{}, err
		}
	}
	out, err := s.advanceRound(ctx, id)
	if errors.Is(err, ErrNotFound) && out.Do == doNothing {
		return roundOut{}, nil
	}
	return out, err
}

// releaseWhy: why a round that ended without running its review is
// released, which is also what the pull request and the person are told. A
// person's cancel is a decision, not a failure, and a round replaced or
// asked for again isn't released; one interrupted for the last time is.
func (s *Service) releaseWhy(ctx context.Context, r *roundRow, runEnded bool) (string, error) {
	var reason string
	if err := s.db.R.QueryRowContext(ctx, `SELECT reason FROM work_log WHERE id = ?`, r.id).Scan(&reason); err != nil {
		return "", err
	}
	reason = strings.TrimSpace(reason)
	if reason == roundReplaced || reason == roundRestarted {
		return "", nil
	}
	switch r.state {
	case RoundSkipped, RoundFailed:
		if !strings.HasPrefix(reason, roundCancelledBy) {
			return cmp(reason, "its adversarial review didn't run"), nil
		}
	case RoundInterrupted:
		again, err := askAgainAfterInterrupt(ctx, s.db.R, nonzero(r.sessionID.Int64, 0), r.issueID)
		if err != nil {
			return "", err
		}
		if !again {
			return fmt.Sprintf("the session was interrupted %d times before its adversarial review reported, so it isn't asked again", reviewInterruptsMax), nil
		}
		if runEnded {
			return "its adversarial review was interrupted and its run ended", nil
		}
	}
	return "", nil
}
