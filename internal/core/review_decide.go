package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Checks, as the decision sees them.
const (
	checkAbsent        = ""
	checkQueued        = "queued"
	checkRunning       = "running"
	checkAgreed        = "agreed"
	checkDisagreed     = "disagreed"
	checkResolvedNoFix = "resolved_no_fix"
	checkResolvedFixed = "resolved_fixed"
	checkDidnt         = "didn't run"
)

// roundIn is every fact the decision rests on.
type roundIn struct {
	State          string // RoundPending ... RoundFailed
	Read           string // readPending, readDone, readFailed
	Audit          string // "" none, or an audit status
	Undecided      int    // findings of the round's audits nobody decided
	Decided        int
	Check          string // check*
	CheckMarks     int    // marks the check disagrees with
	Session        bool   // a live session could take what Waypoint tells it
	SessionWorking bool   // live session is actively working in a turn (SessionWorking)
	RunOpen        bool
	PROpen         bool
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
	Own, HandedOver, QuotaSkipped bool
	AuditID, OwnID                int64
	Decisions                     int
	// ShipOpens asks the one question reviewAgain used to answer from its own
	// reads: a ship (the session's, or the server's) is about to open the
	// round's pull request, so is the round reviewed?
	ShipOpens bool
	// Ages: since the round started, and since the thing it waits on last changed
	// (the check settled, the round ended, the audit ended).
	SinceStart, SinceChange time.Duration
	// Automated pre-PR review recovery and bounded runner fixer state (WP-2622, WP-ADR176).
	FixJobActive bool
	// FixJobQueued: the active fixer is still waiting for a runner.
	FixJobQueued        bool
	FixAttempts         int
	SinceFix            time.Duration
	RecoveryAuditActive bool
	RecoveryAttempts    int
	SinceRecovery       time.Duration
}

// outcome kinds.
const (
	doNothing = iota
	doWait
	doTell
	doShip
	doShipCarried
	doFinish
	doEnd
	doReport
	doHold
	// doSettle: the pull request that existed when the round was scheduled was
	// merged or closed while the run is open: nothing is opened, the round
	// ends and the run with it.
	doSettle
	// doFix: dispatch a bounded pre-PR runner fixer on the pushed branch to
	// address open/disagreed findings or unpushed fixes so review & ship can
	// complete armed (WP-2622, WP-ADR176).
	doFix
	// doRecover: dispatch a bounded cross-family/quota-aware recovery audit on
	// the pushed branch when the pre-PR review failed to fire, timed out, or
	// produced an unreadable prose report (WP-2622, WP-ADR176).
	doRecover
	// doEscalate: keep the branch pushed with NO PR opened, halt the round
	// cleanly, notify, and file a deduplicated human wp request (WP-2622, WP-ADR176).
	doEscalate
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
	return in.Own || in.HandedOver || in.QuotaSkipped || in.Decisions > 0 || (in.Audit == AuditDone && !in.ReadNothing)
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

// structuredAuditDone reports whether the round is backed by a completed
// structured audit whose findings live in code_audit_findings (own wp audit
// report or runner audit). Prose report reading (in.Read) is irrelevant when
// this is true (WP-2758).
func (in roundIn) structuredAuditDone() bool {
	return in.Own || (in.Audit == AuditDone && !in.ReadNothing)
}

// actionableAudit says the round's completed audit left something a fixer can
// act on: it is never audited again.
func (in roundIn) actionableAudit() bool {
	return in.Audit == AuditDone && !in.ReadNothing &&
		(in.Undecided > 0 || in.Check == checkDisagreed || in.Check == checkResolvedFixed)
}

// settledByCheck: a failed or interrupted round whose structured audit has
// every finding decided and its marks checked (a fixer's, say) is reviewed.
func (in roundIn) settledByCheck() bool {
	return (in.State == RoundFailed || in.State == RoundInterrupted) && in.structuredAuditDone() &&
		in.Undecided == 0 && (in.Check == checkAgreed || in.Check == checkResolvedNoFix)
}

// fixerWait is the wait on a pre-PR fixer still on the branch, which has not
// pushed yet whatever it has marked: a queued one is given the long queue
// wait, a running one its job's time from when it started.
func (in roundIn) fixerWait() (roundOut, bool) {
	limit := time.Duration(roundWallTimeout(babysitJobTimeout)) * time.Second
	if in.FixJobQueued {
		limit = reviewAuditWait
	}
	if !in.FixJobActive || in.SinceFix >= limit {
		return roundOut{}, false
	}
	return roundOut{Do: doWait, For: "the pre-PR review fixer on the pushed branch", Until: limit - in.SinceFix}, true
}

// fixOrEscalate routes an unsettled pre-PR review round with actionable audit
// findings to a bounded pre-PR runner fixer on the pushed branch (or waits if
// one is already running within its timeout), and escalates via human request
// without opening an unarmed PR once attempts are exhausted or no actionable
// findings exist (WP-2622, WP-ADR176).
func fixOrEscalate(in roundIn, why string) roundOut {
	if in.actionableAudit() {
		if out, ok := in.fixerWait(); ok {
			return out
		}
		if in.FixAttempts < prePRFixMaxAttempts {
			return roundOut{Do: doFix, Why: why}
		}
	}
	return roundOut{Do: doEscalate, Why: why}
}

// recoverOrEscalate routes a pre-PR round whose review failed to fire, timed
// out, or produced an unreadable prose report through a bounded server-side
// recovery audit on the pushed branch (WP-2622, WP-ADR176). If a structured
// audit already completed with actionable findings, it never re-runs the audit
// and delegates to fixOrEscalate instead (WP-2758).
func recoverOrEscalate(in roundIn, why string) roundOut {
	if in.actionableAudit() {
		return fixOrEscalate(in, why)
	}
	if in.Unshipped {
		if in.RecoveryAuditActive && in.SinceRecovery < reviewAuditWait {
			return roundOut{Do: doWait, For: "the pre-PR recovery audit on the pushed branch", Until: max(reviewAuditWait-in.SinceRecovery, 0)}
		}
		if in.RecoveryAttempts < prePRRecoveryMaxAttempts {
			return roundOut{Do: doRecover, Why: why}
		}
	}
	return roundOut{Do: doEscalate, Why: why}
}

// undecidedAnswer is the one answer for a round whose findings are not all
// decided: a live wp ship (ShipOpens) ALWAYS holds and tells the session to
// decide them; otherwise while a live session is inside heldScreenWait it tells
// the session, and once past the wait or with no session it dispatches the
// bounded pre-PR fixer or escalates without opening an unarmed PR (WP-2622).
func undecidedAnswer(in roundIn, need string) roundOut {
	if in.ShipOpens {
		until := heldScreenWait - in.SinceChange
		if until <= 0 {
			until = heldScreenWait
		}
		return roundOut{Do: doTell, Need: need, For: "the session to decide what the review found", Until: until}
	}
	if in.Session && in.SinceChange < heldScreenWait {
		return roundOut{Do: doTell, Need: need, For: "the session to decide what the review found", Until: max(heldScreenWait-in.SinceChange, 0)}
	}
	why := fmt.Sprintf("%s the review found weren't decided in %d hours", plural1(in.Undecided, "thing"), int(heldScreenWait.Hours()))
	if !in.Session {
		why = fmt.Sprintf("%s the review found weren't decided and no session was left to take them up", plural1(in.Undecided, "thing"))
	}
	return fixOrEscalate(in, why)
}

// strandedShipWindow is how long after a round ended, or after its run or
// session ended or moved on if that was later, Waypoint keeps trying to open
// the pull request it left unopened.
const strandedShipWindow = 24 * time.Hour

// endOf: a round nothing will carry on, which ends in a state of its own
// (sweepRounds carries it out). One whose check Waypoint is on, in an
// open run, is Waypoint's: it ships or fixes/escalates, it isn't ended here.
func endOf(in roundIn) (roundOut, bool) {
	switch {
	case in.State == RoundRunning && in.RunOpen && in.Check != checkAbsent:
		return roundOut{}, false
	case in.Unshipped && !in.RunOpen && in.State == RoundPending:
		return roundOut{Do: doEnd, To: RoundSkipped, Why: "the run ended before the review started"}, true
	case in.Unshipped && !in.RunOpen && in.State == RoundRunning && (in.Check == checkAgreed || in.Check == checkResolvedNoFix):
		return roundOut{Do: doEnd, To: RoundDone, Why: "the review and check finished before the run ended"}, true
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
	left := func(limit time.Duration, since time.Duration) time.Duration { return max(limit-since, 0) }
	if in.Stopped && in.State == RoundRunning {
		switch {
		case in.Subagents:
			return roundOut{Do: doWait, For: "the review's background agents", Until: readWait}
		case in.Check == checkQueued || in.Check == checkRunning:
			return roundOut{Do: doWait, For: "the check of the marks", Until: checkPatience}
		case in.Check == checkResolvedFixed:
			if in.SinceChange < heldScreenWait {
				return roundOut{Do: doWait, For: "the session to push its fix after the check", Until: left(heldScreenWait, in.SinceChange)}
			}
		case in.Check == checkResolvedNoFix, in.Check == checkAgreed:
			if in.SinceChange < heldScreenWait {
				return roundOut{Do: doWait, For: "Waypoint to carry the round on after its check", Until: left(heldScreenWait, in.SinceChange)}
			}
		}
		return roundOut{Do: doReport}
	}
	if in.RunOpen && in.Unshipped && in.PRGone && !in.PROpen {
		return roundOut{Do: doSettle, Why: "its pull request was merged or closed while the review was under way"}
	}
	if in.Halted && in.Unshipped && !in.PROpen {
		return roundOut{Do: doNothing, Settled: "Waypoint stopped shipping it and told a person"}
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
	if in.Superseded {
		if in.SuccessorLive {
			return roundOut{Do: doWait, For: "the review round its decision scheduled", Until: heldScreenWait}
		}
		if in.SinceChange >= heldScreenWait {
			return roundOut{Do: doEscalate, Why: "the review round its decision scheduled never settled"}
		}
		return roundOut{Do: doWait, For: "the review round its decision scheduled", Until: left(heldScreenWait, in.SinceChange)}
	}
	if out, ok := in.fixerWait(); ok {
		return out
	}
	switch in.Check {
	case checkQueued, checkRunning:
		if in.SinceChange >= checkPatience+heldScreenWait {
			return roundOut{Do: doShipCarried, Why: "the check of its marks never settled"}
		}
		return roundOut{Do: doWait, For: "the check of the marks", Until: left(checkPatience+heldScreenWait, in.SinceChange)}
	case checkDisagreed:
		if in.Session && in.SinceChange < heldScreenWait {
			return roundOut{Do: doTell, For: "the session to decide the marks the check disagrees with", Until: left(heldScreenWait, in.SinceChange)}
		}
		if !in.Session {
			return fixOrEscalate(in, fmt.Sprintf("the check of its marks disagreed with %s, and no session was left to take it up", plural1(in.CheckMarks, "mark")))
		}
		return fixOrEscalate(in, fmt.Sprintf("the check of its marks disagreed with %s, and the session didn't take it up in %d hours", plural1(in.CheckMarks, "mark"), int(heldScreenWait.Hours())))
	case checkResolvedFixed:
		if in.Session && in.SinceChange < heldScreenWait {
			return roundOut{Do: doWait, For: "the session to push its fix after the check", Until: left(heldScreenWait, in.SinceChange)}
		}
		if !in.Session {
			return fixOrEscalate(in, "the session marked a fix after the check of its marks, and no session was left to push it")
		}
		return fixOrEscalate(in, fmt.Sprintf("the session marked a fix after the check of its marks, and didn't push it in %d hours", int(heldScreenWait.Hours())))
	case checkResolvedNoFix:
		if in.Session && in.SessionWorking && in.SinceChange < heldScreenWait {
			return roundOut{Do: doWait, For: "the session to finish its turn after deciding the check's marks", Until: left(heldScreenWait, in.SinceChange)}
		}
	}
	switch in.State {
	case RoundRunning:
		if in.Check == checkAgreed || in.Check == checkResolvedNoFix {
			return roundOut{Do: doShip}
		}
		if in.Check == checkDidnt {
			return roundOut{Do: doShipCarried, Why: "the check of its marks didn't run"}
		}
		if in.SinceStart >= reviewRunMax+autopilotNothingRetry {
			return recoverOrEscalate(in, "no report came back")
		}
		return roundOut{Do: doWait, For: "the review's report", Until: left(reviewRunMax+autopilotNothingRetry, in.SinceStart)}
	case RoundPending:
		if in.SinceChange >= heldScreenWait {
			return recoverOrEscalate(in, "the review didn't finish")
		}
		return roundOut{Do: doWait, For: "the review", Until: left(heldScreenWait, in.SinceChange)}
	case RoundDone:
		if out, ok := noReviewAnswer(in); ok && in.Unshipped {
			return out
		}
		// Audit-backed rounds track findings in code_audit_findings, so
		// undecided findings take precedence over prose report reading
		// (WP-2758).
		if in.Undecided > 0 {
			return undecidedAnswer(in, "")
		}
		if !in.structuredAuditDone() {
			switch in.Read {
			case readFailed:
				return recoverOrEscalate(in, "Waypoint couldn't read the review's report")
			case readPending:
				if in.SinceChange >= readWait {
					return recoverOrEscalate(in, "Waypoint couldn't read the review's report in time")
				}
				return roundOut{Do: doWait, For: "Waypoint to read the review's report", Until: left(readWait, in.SinceChange)}
			}
		}
		if in.Check == checkDidnt {
			return roundOut{Do: doShipCarried, Why: "the check of its marks didn't run"}
		}
		return roundOut{Do: doShip}
	}
	if in.Release == "" {
		return roundOut{Do: doHold, Why: "the review " + in.State}
	}
	if in.settledByCheck() {
		return roundOut{Do: doShip}
	}
	return recoverOrEscalate(in, in.Release)
}

// decideEnded: a round whose run has ended and that no end of its own
// applies to. Cleanly finished RoundDone rounds ship armed; unsettled rounds
// route through automated review recovery / bounded pre-PR fixer or escalate
// without opening an unarmed PR (WP-2622, WP-ADR176).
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
	if in.Check == checkQueued || in.Check == checkRunning {
		if in.SinceChange >= checkPatience+heldScreenWait {
			return roundOut{Do: doEscalate, Why: "the check of its marks never settled"}
		}
		return roundOut{Do: doWait, For: "the check of the marks", Until: max(checkPatience+heldScreenWait-in.SinceChange, 0)}
	}
	switch in.State {
	case RoundDone:
		if out, ok := noReviewAnswer(in); ok {
			return out
		}
		if out, ok := in.fixerWait(); ok {
			return out
		}
		if in.Undecided > 0 {
			return fixOrEscalate(in, fmt.Sprintf("%s the review found weren't decided and the session ended", plural1(in.Undecided, "thing")))
		}
		if in.Check == checkDisagreed {
			return fixOrEscalate(in, fmt.Sprintf("the check of its marks disagreed with %s and the session ended", plural1(in.CheckMarks, "mark")))
		}
		if in.Check == checkResolvedFixed {
			return fixOrEscalate(in, "the session marked a fix after the check of its marks and ended before pushing it")
		}
		if !in.structuredAuditDone() {
			if in.Read == readFailed {
				return recoverOrEscalate(in, "Waypoint couldn't read the review's report")
			}
			if in.Read == readPending {
				if in.SinceChange >= readWait {
					return recoverOrEscalate(in, "Waypoint couldn't read the review's report in time")
				}
				return roundOut{Do: doWait, For: "Waypoint to read the review's report", Until: max(readWait-in.SinceChange, 0)}
			}
		}
		if in.Check == checkDidnt {
			return roundOut{Do: doShipCarried, Why: "the check of its marks didn't run"}
		}
		return roundOut{Do: doShip}
	case RoundFailed, RoundSkipped, RoundInterrupted:
		if in.Release == "" {
			return left("a person's decision, or a new ask for the review, stands")
		}
		if out, ok := in.fixerWait(); ok {
			return out
		}
		if in.settledByCheck() {
			return roundOut{Do: doShip}
		}
		return recoverOrEscalate(in, in.Release)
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
		in.FixAttempts = bp.FixAttempts
		if bp.FixJobID != 0 {
			job, jerr := s.lookupPrePRFixJob(ctx, bp.FixJobID)
			if jerr != nil && !errors.Is(jerr, ErrNotFound) && !errors.Is(jerr, sql.ErrNoRows) {
				return in, jerr
			}
			if jerr == nil && job != nil && (job.State == "queued" || job.State == "running") {
				in.FixJobActive = true
				in.FixJobQueued = job.State == "queued"
				fixAt := bp.FixAt
				if !in.FixJobQueued && job.StartedAt != nil {
					fixAt = job.StartedAt.UnixMilli()
				}
				if fixAt > 0 {
					in.SinceFix = time.Duration(max(now-fixAt, 0)) * time.Millisecond
				}
			}
		}
		in.RecoveryAttempts = bp.RecoveryAttempts
		if bp.RecoveryAuditID != 0 {
			ra, aerr := s.auditRow(ctx, bp.RecoveryAuditID)
			if aerr != nil && !errors.Is(aerr, ErrNotFound) && !errors.Is(aerr, sql.ErrNoRows) {
				return in, aerr
			}
			if aerr == nil && ra != nil && (ra.Status == AuditQueued || ra.Status == AuditRunning) {
				in.RecoveryAuditActive = true
				recAt := bp.RecoveryAt
				if recAt == 0 && !ra.CreatedAt.IsZero() {
					recAt = ra.CreatedAt.UnixMilli()
				}
				if ra.Status == AuditRunning && ra.StartedAt != nil {
					recAt = ra.StartedAt.UnixMilli()
				}
				if recAt > 0 {
					in.SinceRecovery = time.Duration(max(now-recAt, 0)) * time.Millisecond
				}
			}
		}
		if err := s.db.R.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pull_requests WHERE repo = ? COLLATE NOCASE AND head_ref = ? AND state IN ('open', 'draft') AND (head_repo = '' OR head_repo = repo COLLATE NOCASE))`, bp.Repo, bp.Branch).Scan(&in.PROpen); err != nil {
			return in, err
		}
		if in.PRGone, err = roundPRGone(ctx, s.db.R, bp, r.createdAt); err != nil {
			return in, err
		}
		if err := s.endedFacts(ctx, r, &in); err != nil {
			return in, err
		}
	}
	if r.sessionID.Valid && r.sessionID.Int64 != 0 {
		var live bool
		var sessState, bgRaw string
		if s.db.R.QueryRowContext(ctx, `SELECT ended_at IS NULL, state, coalesce(bg_seen, '') FROM agent_sessions WHERE id = ?`, r.sessionID.Int64).Scan(&live, &sessState, &bgRaw) == nil {
			in.Session, in.SessionEnded = live, !live
			if live && bgRaw != "" {
				seen := map[string]int64{}
				if json.Unmarshal([]byte(bgRaw), &seen) == nil {
					in.Subagents = subagentsSince(seen, started, now)
				}
			}
			in.SessionWorking = live && (sessState == SessionWorking || in.Subagents)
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
	if err := s.reviewFacts(ctx, id, &in); err != nil {
		return in, err
	}
	cid, err := s.latestRoundCheckID(ctx, s.db.R, id)
	if err != nil {
		return in, err
	}
	var checkSession int64
	if cid != 0 {
		chk, err := s.roundCheckState(ctx, s.db.R, id, in.AuditID, cid)
		if err != nil {
			return in, err
		}
		in.Check, in.CheckMarks = chk.state, chk.todo
		checkSession = chk.sessionID
		if chk.since > 0 {
			in.SinceChange = time.Duration(max(now-chk.since, 0)) * time.Millisecond
		}
	}
	if in.Superseded && successorUpdated > 0 {
		since := time.Duration(max(now-successorUpdated, 0)) * time.Millisecond
		if since < in.SinceChange {
			in.SinceChange = since
		}
	}
	if cid != 0 && checkSession == 0 {
		in.Session, in.SessionWorking, in.Subagents = false, false, false
	} else if cid != 0 && checkSession != r.sessionID.Int64 {
		var live bool
		var sessState, bgRaw string
		if s.db.R.QueryRowContext(ctx, `SELECT ended_at IS NULL, state, coalesce(bg_seen, '') FROM agent_sessions WHERE id = ?`, checkSession).Scan(&live, &sessState, &bgRaw) == nil {
			in.Session = live
			in.Subagents = false
			if live && bgRaw != "" {
				seen := map[string]int64{}
				if json.Unmarshal([]byte(bgRaw), &seen) == nil {
					in.Subagents = subagentsSince(seen, started, now)
				}
			}
			in.SessionWorking = live && (sessState == SessionWorking || in.Subagents)
		} else {
			in.Session, in.SessionWorking, in.Subagents = false, false, false
		}
	}
	return in, nil
}

// roundCheckInfo is the pure-SQL state of a round's latest check audit.
type roundCheckInfo struct {
	id        int64
	state     string
	todo      int
	sessionID int64
	since     int64
}

// roundCheckState computes a round's check state (checkQueued, checkRunning,
// checkDisagreed, checkResolvedFixed, checkResolvedNoFix, checkAgreed,
// checkDidnt) purely in SQL with zero forge RPCs (WP-2120).
func (s *Service) roundCheckState(ctx context.Context, q queryer, round, auditID, cid int64) (roundCheckInfo, error) {
	if cid == 0 {
		return roundCheckInfo{}, nil
	}
	var info roundCheckInfo
	info.id = cid
	var status string
	var asked, settled int64
	var sess sql.NullInt64
	if err := q.QueryRowContext(ctx, `SELECT status, coalesce(session_id, 0), created_at, coalesce(settled_at, 0) FROM code_audits WHERE id = ?`, cid).
		Scan(&status, &sess, &asked, &settled); err != nil {
		return info, err
	}
	info.sessionID = sess.Int64
	switch status {
	case AuditQueued:
		info.state, info.since = checkQueued, asked
		return info, nil
	case AuditRunning:
		info.state, info.since = checkRunning, asked
		return info, nil
	case AuditDone:
		if bp := roundBeforePR(ctx, q, round); bp != nil && bp.CheckErr != "" && bp.CheckErrAt >= asked {
			info.state, info.since = checkDidnt, nonzero(bp.CheckErrAt, nonzero(settled, asked))
			return info, nil
		}
	default:
		info.state, info.since = checkDidnt, nonzero(settled, asked)
		return info, nil
	}
	base := fmt.Sprintf(checkAuditKey, round)
	var todoCount int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM code_audit_findings f
		WHERE f.audit_id IN (SELECT ca.id FROM code_audits ca WHERE ca.request_key >= ? AND ca.request_key < ? AND (ca.request_key = ? OR ca.request_key >= ?) AND ca.status = ?)
		AND f.state IN ('open', 'confirmed') AND NOT `+findingFiledSQL,
		base, base+";", base, base+":", AuditDone).Scan(&todoCount); err != nil {
		return info, err
	}
	if todoCount > 0 {
		info.state, info.todo, info.since = checkDisagreed, todoCount, nonzero(settled, asked)
		return info, nil
	}
	fixedPost, maxFixedAt, err := s.fixedAfterCheck(ctx, q, round, auditID, cid, asked)
	if err != nil {
		return info, err
	}
	if fixedPost {
		info.state = checkResolvedFixed
		info.since = max(nonzero(settled, asked), maxFixedAt)
		return info, nil
	}
	var findingsCount int
	var maxDecidedAt int64
	if err := q.QueryRowContext(ctx, `SELECT count(*), coalesce(max(coalesce(decided_at, 0)), 0) FROM code_audit_findings WHERE audit_id = ?`, cid).
		Scan(&findingsCount, &maxDecidedAt); err != nil {
		return info, err
	}
	if findingsCount > 0 {
		info.state = checkResolvedNoFix
		info.since = max(nonzero(settled, asked), maxDecidedAt)
		return info, nil
	}
	info.state = checkAgreed
	info.since = nonzero(settled, asked)
	return info, nil
}

// reviewFacts reads, once and for every decider, what a review of the round
// is (roundIn: Audit, ReadNothing, Own, HandedOver, AuditID, OwnID,
// Decisions, Undecided, Decided): the audit whose findings are the round's is
// the session's own report of the review it ran, else the reviewer's
// (againAuditSQL); a reviewer still going is the round's until it ends.
// QuotaSkipped is the round's skipped_low_quota row, written in the
// transaction that closed the round unreviewed (maybeQuotaSkipReviewAfter),
// whatever reviewer it had: one that read nothing doesn't undo the skip
// (4123.2).
func (s *Service) reviewFacts(ctx context.Context, id int64, in *roundIn) error {
	var own, chosen int64
	var note string
	if err := s.db.R.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM review_again_decisions WHERE round_id = w.id), w.audit_note,
			coalesce(`+againOwnSQL+`, 0), coalesce(`+againReviewerSQL+`, 0),
			EXISTS (SELECT 1 FROM review_quota_events e WHERE e.round_id = w.id AND e.strategy = ?)
		FROM work_log w WHERE w.id = ?`, QuotaStrategySkipped, id).Scan(&in.Decisions, &note, &own, &chosen, &in.QuotaSkipped); err != nil {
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
// its agent's claim), or for a taskless round (WP-2158), its session is still
// alive: the round waits on its marks and ships by the session's ship, and is
// not released behind a session still holding it. The round keeps its own
// run_id: a later run carries it rather than the round moving onto the new run.
func roundRunOpen(ctx context.Context, q queryer, round int64) (open bool, err error) {
	err = q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM work_log w LEFT JOIN agent_runs o ON w.run_id IS NOT NULL AND `+carriesRound("o")+`
		LEFT JOIN agent_sessions x ON x.id = w.session_id
		WHERE w.id = ? AND ((w.run_id IS NOT NULL AND o.id IS NOT NULL) OR (w.run_id IS NULL AND w.issue_id IS NULL AND x.id IS NOT NULL AND x.ended_at IS NULL)))`, round).Scan(&open)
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
	if r.issueID != 0 {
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
	} else {
		err := s.db.R.QueryRowContext(ctx, `SELECT w.updated_at, 0,
				coalesce((SELECT ended_at FROM agent_sessions WHERE id = w.session_id), 0),
				coalesce((SELECT min(mv.started_at) FROM agent_runs mv WHERE mv.session_id = w.session_id AND mv.started_at > w.created_at), 0),
				0,
				EXISTS (SELECT 1 FROM work_log m WHERE m.kind = 'review' AND m.issue_id IS NULL AND m.session_id IS w.session_id AND m.before_pr != '' AND `+roundBranchSQL("m")+` = `+roundBranchSQL("w")+` AND m.id > w.id)
			FROM work_log w WHERE w.id = ?`, r.id).Scan(&updated, &runEnd, &sessEnd, &moved, &heldEnd, &in.Newer)
		if err != nil {
			return err
		}
		in.Resolved, in.Linked, in.Taken = false, false, false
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

// settleRound ends a round whose pull request was merged or closed while the
// run was open (doSettle), and the run with it: nothing is opened. It also
// clears any prior ship_first retry marker so shipSettledRounds does not
// re-select the settled round.
func (s *Service) settleRound(ctx context.Context, id int64, r *roundRow, out roundOut) error {
	if r == nil {
		return nil
	}
	if r.state == RoundPending || r.state == RoundRunning {
		s.setRoundNow(ctx, id, []string{r.state}, RoundSkipped, out.Why)
	}
	return s.endHeldRunWith(ctx, SystemActor(), r.issueID, s.shipAgent(ctx, r, "", r.sessionID.Int64), func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE work_log SET before_pr = json_remove(before_pr, '$.ship_first') WHERE id = ? AND before_pr != '' AND coalesce(json_extract(before_pr, '$.ship_first'), 0) > 0`, id)
		return err
	})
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
			if err == nil {
				s.cancelEndedRoundNews(ctx, id, r)
			}
			return out, err
		}
		if bp := roundBeforePR(ctx, s.db.R, id); bp != nil && bp.ShipFirst != 0 && bp.ShipStop == "" {
			why := bp.ShipErr
			if why == "" {
				why = "its last try left no error"
			}
			if s.shipEnds(ctx, id, errors.New(why), true) {
				s.cancelEndedRoundNews(ctx, id, r)
				return out, nil
			}
		}
		s.setRoundNow(ctx, id, []string{in.State}, out.To, out.Why)
		s.cancelEndedRoundNews(ctx, id, r)
		return out, nil
	case doSettle:
		err = s.settleRound(ctx, id, r, out)
		if err == nil {
			s.cancelEndedRoundNews(ctx, id, r)
		}
		return out, err
	case doFix:
		err = s.dispatchPrePRFixer(ctx, id, out.Why)
	case doRecover:
		err = s.dispatchPrePRReviewRecovery(ctx, id, out.Why)
	case doEscalate:
		if r != nil && r.state == RoundRunning {
			s.setRoundNow(ctx, id, []string{RoundRunning}, RoundFailed, out.Why)
			r, _ = roundByID(ctx, s.db.R, id)
		}
		err = s.escalateUnsettledRound(ctx, id, r, out.Why)
		if err == nil {
			s.cancelEndedRoundNews(ctx, id, r)
		}
	case doShip, doShipCarried, doFinish:
		if in.settledByCheck() && in.AuditID != 0 {
			if perr := s.promoteFixedRound(ctx, id, in.AuditID); perr != nil {
				err = perr
				break
			}
		}
		err = s.shipRound(ctx, shipRoundIn{round: id, allowEnded: !in.RunOpen})
	}
	if out.Do == doShip || out.Do == doShipCarried || out.Do == doFinish {
		key := ""
		if r != nil {
			key = r.label()
		}
		s.shipTried(ctx, id, key, s.nowMS(), err)
		if err != nil && s.shipEnds(ctx, id, err, false) {
			s.cancelEndedRoundNews(ctx, id, r)
			err = nil
		}
	}
	return out, err
}

// cancelEndedRoundNews cancels queued review:<id> and check:<auditID>:% rows
// belonging to round id once work_log confirms the round actually ended for
// each message type: review: cancels on any state outside pending/running,
// while check: cancels only when the round is no longer live (not pending,
// running, or RoundDone still awaiting marks before ship; 2619.2, 2619.5, 2621.2).
func (s *Service) cancelEndedRoundNews(ctx context.Context, id int64, r *roundRow) {
	if r == nil || !r.sessionID.Valid {
		return
	}
	var state, rawBP string
	if err := s.db.R.QueryRowContext(ctx, `SELECT state, before_pr FROM work_log WHERE id = ?`, id).Scan(&state, &rawBP); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			s.log.WarnContext(ctx, "read round state before cancelling news", "round", id, "err", err)
			return
		}
		state = RoundFailed
	}
	if state == RoundPending || state == RoundRunning {
		return
	}
	cancelCheck := true
	if state == RoundDone {
		var bp beforePR
		if rawBP == "" || json.Unmarshal([]byte(rawBP), &bp) != nil || (bp.ShipStop == "" && !bp.ShipDone) {
			var nextRound, decAt int64
			derr := s.db.R.QueryRowContext(ctx, `SELECT coalesce(next_round_id, 0), created_at FROM review_again_decisions WHERE round_id = ?`, id).Scan(&nextRound, &decAt)
			if errors.Is(derr, sql.ErrNoRows) {
				cancelCheck = false
			} else if derr != nil {
				s.log.WarnContext(ctx, "read round decision before cancelling check news", "round", id, "err", derr)
				cancelCheck = false
			} else if nextRound == 0 && bp.Repo != "" && bp.Branch != "" {
				// Audit #2865.1, #2864.1: keep post-decision commit-keyed follow-up
				// check news live while no PR has opened for the branch yet.
				var prOpen, hasPostCheck bool
				base := fmt.Sprintf(checkAuditKey, id)
				if perr := s.db.R.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pull_requests WHERE lower(repo) = lower(?) AND head_ref = ? AND state IN ('open', 'draft'))`, bp.Repo, bp.Branch).Scan(&prOpen); perr == nil && !prOpen {
					if cerr := s.db.R.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM code_audits c WHERE c.request_key > ? AND c.request_key < ? AND c.created_at >= ?)`, base+":", base+";", decAt).Scan(&hasPostCheck); cerr == nil && hasPostCheck {
						cancelCheck = false
					}
				}
			}
		}
	}
	if cancelCheck {
		base := fmt.Sprintf(checkAuditKey, id)
		if _, cerr := s.writeRows(ctx, `UPDATE session_messages SET state = 'cancelled'
			WHERE state = 'queued' AND session_id = ?
			AND (step_key = ? OR EXISTS (SELECT 1 FROM code_audits c WHERE c.request_key >= ? AND c.request_key < ? AND (c.request_key = ? OR c.request_key >= ?) AND session_messages.step_key LIKE 'check:' || c.id || ':%'))`,
			r.sessionID.Int64, fmt.Sprintf("review:%d", id), base, base+";", base, base+":"); cerr != nil {
			s.log.WarnContext(ctx, "drop the review and check news of an ended round", "round", id, "session", r.sessionID.Int64, "err", cerr)
		}
		return
	}
	if _, cerr := s.writeRows(ctx, `UPDATE session_messages SET state = 'cancelled'
		WHERE state = 'queued' AND session_id = ? AND step_key = ?`,
		r.sessionID.Int64, fmt.Sprintf("review:%d", id)); cerr != nil {
		s.log.WarnContext(ctx, "drop the review news of an ended round", "round", id, "session", r.sessionID.Int64, "err", cerr)
	}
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
		again, err := askAgainAfterInterruptFor(ctx, s.db.R, nonzero(r.sessionID.Int64, 0), r.issueID, r.branch)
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
