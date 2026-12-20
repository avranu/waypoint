package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/prtitle"
)

// A review held before its pull request (WP-688, WP-ADR60) holds up a
// session, a task and the queue behind them, so it must not be able to go
// quiet (WP-752). Three things keep it moving:
//
//   - the run stays open while it waits, whatever the session's Stop hooks
//     do (AgentPause, expireRuns), so the review always has a task to
//     belong to;
//   - a round no step is carrying is picked up again (reviveHeldRounds);
//   - a round that can't run for a reason of Waypoint's own opens the pull
//     request anyway (shipRound), says so on the task, and the session moves
//     on. CI and the review gate still apply to it. A person cancelling the
//     review is a decision: nothing opens then, and they are told. A check
//     of the session's marks that didn't run (failed, limited, cancelled,
//     by a person too) isn't one: the pull request opens and says the marks
//     went unchecked, and they go to its review gate (checkDidntRun);
//   - turning autopilot off (WP-ADR85) stops the next task, not the one already
//     shipped: its review still runs, or its pull request opens without it
//     (heldOwed). Overnight on 2026-11-11 the switch skipped three held
//     reviews and their pull requests never opened.
//
// What the review is doing shows on the session (SessionReview) and in the
// task's work log.
const (
	// heldStopLost: a round this old that no step is carrying lost its Stop.
	heldStopLost = 3 * time.Minute
	// heldNoRunnerWait: how long a held review waits for a runner to appear.
	heldNoRunnerWait = 30 * time.Minute
	// heldScreenWait: how long it waits for a session's screen to come free.
	heldScreenWait = 2 * time.Hour
	// heldShipRetry: how long Waypoint keeps trying to open the pull request.
	heldShipRetry = 30 * time.Minute
	// heldReviveEvery keeps the watchdog from re-arming a step that just
	// ended without its round.
	heldReviveEvery = 10 * time.Minute
	// sessionReviewShown: how long a review that didn't finish stays on its
	// session.
	sessionReviewShown = 6 * time.Hour
	// roundCancelledBy starts the reason of a round a person cancelled.
	roundCancelledBy = "Cancelled by "
)

// runHeldForReview is true of an agent_runs row with a review before its
// pull request still to come.
const runHeldForReview = `EXISTS (SELECT 1 FROM work_log held WHERE held.kind = 'review' AND held.run_id = agent_runs.id
	AND held.before_pr != '' AND held.state IN ('pending', 'running'))`

// sessionStepBusySQL is true when sessionRef already has a live autopilot step.
const sessionStepBusySQL = `EXISTS (SELECT 1 FROM autopilot_steps st WHERE st.session_id = %s AND st.state IN ('due', 'waiting', 'starting'))`

// reviveHeldRounds gives a step back to held rounds that have none: the
// session's Stop never reached reviewFirstAtStop, or its step went away.
// Because autopilot_steps has UNIQUE(session_id), never clobber any live step
// (due, waiting, or starting) already on the session, and pick up at most one
// pending round per session per pass (oldest first) so the active step finishes
// cleanly before the next held round is revived (WP-2258). A Claude session
// at work in a turn is left out in the query, not only in the loop, so its
// rounds can't fill the oldest-first window ahead of rounds that can be
// revived (audit #3740.2).
func (s *Service) reviveHeldRounds(ctx context.Context) {
	now := s.nowMS()
	// #nosec G202 -- constant SQL fragments with fixed column alias
	rows, err := s.db.R.QueryContext(ctx, `SELECT w.id, w.session_id, coalesce(w.run_id, 0), coalesce(x.project_id, w.project_id, i.project_id, 0)
		FROM work_log w
		JOIN agent_sessions x ON x.id = w.session_id
		LEFT JOIN issues i ON i.id = w.issue_id
		LEFT JOIN agent_runs r ON r.id = w.run_id
		WHERE w.kind = 'review' AND w.state = 'pending' AND w.before_pr != '' AND w.created_at < ? AND x.ended_at IS NULL
			AND ((w.run_id IS NOT NULL AND r.ended_at IS NULL AND `+movedOnAt+` = 0)
				OR (w.run_id IS NULL AND w.issue_id IS NULL AND NOT EXISTS (SELECT 1 FROM agent_runs mv WHERE mv.session_id = w.session_id AND mv.started_at > w.created_at)))
			AND NOT EXISTS (SELECT 1 FROM autopilot_steps st WHERE st.review_id = w.id AND (st.state IN ('due', 'waiting', 'starting') OR st.updated_at > ?))
			AND NOT `+fmt.Sprintf(sessionStepBusySQL, "w.session_id")+`
			AND NOT (x.state = ? AND x.last_seen_at > ? AND coalesce(x.cli, '') IN ('', 'claude'))
		ORDER BY w.id ASC
		LIMIT 50`, now-heldStopLost.Milliseconds(), now-heldReviveEvery.Milliseconds(), SessionWorking, now-sessionIdleAfter.Milliseconds())
	if err != nil {
		s.log.WarnContext(ctx, "autopilot: query held reviews to revive", "err", err)
		return
	}
	type lost struct{ round, session, run, project int64 }
	var list []lost
	for rows.Next() {
		var l lost
		if err := rows.Scan(&l.round, &l.session, &l.run, &l.project); err != nil {
			s.log.WarnContext(ctx, "autopilot: scan held review to revive", "err", err)
			continue
		}
		list = append(list, l)
	}
	if err := rows.Err(); err != nil {
		s.log.WarnContext(ctx, "autopilot: read held reviews to revive", "err", err)
	}
	_ = rows.Close()
	revived := map[int64]bool{}
	for _, l := range list {
		if revived[l.session] {
			continue
		}
		x, err := scanSession(s.db.R.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, l.session), now)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				s.log.WarnContext(ctx, "autopilot: read session for held review", "round", l.round, "session", l.session, "err", err)
			}
			continue
		}
		if x.State == SessionWorking && !cliPolledSession(x) {
			continue
		}
		picked := false
		if err := s.write(ctx, SystemActor(), func(t *tx) error {
			var stillPending bool
			if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM work_log WHERE id = ? AND state = 'pending')`, l.round).Scan(&stillPending); err != nil || !stillPending {
				return err
			}
			var busy bool
			// #nosec G202 -- constant SQL fragment with ? placeholder
			if err := t.QueryRowContext(ctx, `SELECT `+fmt.Sprintf(sessionStepBusySQL, "?"), l.session).Scan(&busy); err != nil || busy {
				return err
			}
			if err := s.putStep(ctx, t, x, l.project, l.run, now, StepDue, "", "", now, l.round); err != nil {
				return err
			}
			picked = true
			return nil
		}); err != nil {
			s.log.WarnContext(ctx, "autopilot: revive a held review", "round", l.round, "err", err)
			continue
		}
		if picked {
			revived[l.session] = true
			s.log.Info("autopilot: picked up a held review nothing was carrying", "round", l.round, "session", l.session)
		}
	}
}

// heldReviewEnded begins the reason of a round whose review ended but whose
// findings couldn't be given to the session (reviewJobFinished): the pull
// request opens without them, not without a review.
const heldReviewEnded = "the adversarial review ended (audit #"

// shipReviewed does what the session's wp ship would have done once its
// adversarial review left nothing for the session to do: the pull request
// opens as the round's session, armed and babysat, the task moves to In
// Review, the run ends, the person is told and the session gets one passive
// message with the result (WP-1370). The round ends as reviewed. Safe to
// call again and from several places: one pull request, one message.
func (s *Service) shipReviewed(ctx context.Context, roundID int64) error {
	return s.shipRound(ctx, shipRoundIn{round: roundID})
}

// shipRoundIn says whose ship it is: user, agent and session are the
// round's own when not given (a call with no step in hand). why is set for
// a review that didn't run: the pull request then opens without it, and
// the texts say so; "" is a review that ran.
type shipRoundIn struct {
	round   int64
	session int64
	user    *User
	userID  int64
	agent   string
	why     string
	ended   bool
}

// shipRun is what one ship of a round has read and decided as it goes, so
// its steps share it.
type shipRun struct {
	r                *roundRow
	bp               *beforePR
	in               shipRoundIn
	reviewed         bool
	quotaSkipped     bool
	retroKey         string
	quotaTrigger     string
	ran, given       bool
	unchecked, panel string
	title            string
	actor            *Actor
	res              *OpenPRResult
	notes            []string
	armed, babysat   bool
	pin              string
	holdOnly         bool
	holdHead         string
}

// shipRound is the one server-side ship of a round's branch: a release (the
// review couldn't run) and shipReviewed (it ran, and left nothing to do).
// Its steps: read the round (shipRead), act as whoever may still ship it and
// refuse what isn't Waypoint's to take (shipAuthorize), open the pull request
// (shipOpen), arm, babysit and move the task (shipArm), record the end of the
// round and its run (shipRecord), and tell the session and the person
// (shipTell).
func (s *Service) shipRound(ctx context.Context, in shipRoundIn) error {
	defer s.shipLocks.lock(in.round)()
	sh, err := s.shipRead(ctx, in)
	if err != nil || sh == nil {
		return err
	}
	if done, err := s.shipAuthorize(ctx, sh); err != nil || done {
		return err
	}
	if done, err := s.shipOpen(ctx, sh); err != nil || done {
		return err
	}
	if len(sh.res.OtherTasks) > 0 {
		sh.notes = append(sh.notes, "that branch's pull request belongs to "+strings.Join(sh.res.OtherTasks, ", ")+", so it wasn't armed")
	} else {
		s.shipArm(ctx, sh)
	}
	if err := s.shipRecord(ctx, sh); err != nil {
		return err
	}
	s.shipTell(ctx, sh)
	return nil
}

// shipRead reads the round and what the ship is told from it; nil (and no
// error) when there is nothing left for Waypoint to ship.
func (s *Service) shipRead(ctx context.Context, in shipRoundIn) (*shipRun, error) {
	r, err := roundByID(ctx, s.db.R, in.round)
	if err != nil {
		return nil, err
	}
	bp := roundBeforePR(ctx, s.db.R, in.round)
	if r == nil || bp == nil {
		return nil, errors.New("its review round is gone")
	}
	if bp.ShipDone {
		return nil, nil
	}
	sh := &shipRun{r: r, bp: bp, in: in}
	reviewed := in.why == ""
	unchecked := ""
	if reviewed {
		unchecked = s.uncheckedOf(ctx, r, true)
	}
	facts, ran := "", false
	if !reviewed {
		facts, ran = s.roundFacts(ctx, r)
		if facts != "" {
			in.why += " (" + facts + ")"
		}
	}
	if in.session == 0 {
		in.session = r.sessionID.Int64
	}
	if in.session != 0 {
		var live bool
		if err := s.db.R.QueryRowContext(ctx, `SELECT ended_at IS NULL FROM agent_sessions WHERE id = ?`, in.session).Scan(&live); err == nil {
			in.ended = !live
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	in.agent = s.shipAgent(ctx, r, in.agent, in.session)
	if in.userID == 0 {
		if err := s.db.R.QueryRowContext(ctx, `SELECT user_id FROM agent_sessions WHERE id = ?`, in.session).Scan(&in.userID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	sh.reviewed, sh.unchecked, sh.ran = reviewed, unchecked, ran
	sh.in = in
	if reviewed {
		// The run must still be open: a ship of the session's own ends it,
		// and then there is nothing left for Waypoint to do.
		open, err := roundRunOpen(ctx, s.db.R, r.id)
		if err != nil {
			return nil, err
		}
		if !open {
			return nil, nil
		}
	}
	title := strings.TrimSpace(bp.Title)
	if title == "" {
		if r.issueID != 0 {
			if err := s.db.R.QueryRowContext(ctx, `SELECT title FROM issues WHERE id = ?`, r.issueID).Scan(&title); err != nil {
				return nil, err
			}
		} else {
			title = fallbackTasklessTitle(bp)
		}
	}
	sh.title = title
	sh.given = !strings.HasPrefix(in.why, heldReviewEnded)
	if !reviewed {
		if n, audit := s.panelConfirmed(ctx, r.id); n > 0 {
			sh.panel = fmt.Sprintf(" Before the reviewing model failed, Waypoint's Haiku checks confirmed %s against the code; audit #%d holds them (`wp audit show %d`).", plural1(n, "problem"), audit, audit)
		}
	}
	return sh, nil
}

// fallbackTasklessTitle chooses a pull request title for a taskless held review
// round whose beforePR.Title is empty (WP-2286): prefer the first line of
// bp.Message, then bp.BodyInputs.Message, then (never bp.Summary, which is
// a reply to the person, not a title) the first meaningful commit
// subject on opaque or single-commit branches, then a humanized non-opaque
// branch name, and only finally raw bp.Branch.
func fallbackTasklessTitle(bp *beforePR) string {
	if bp == nil {
		return "Changes"
	}
	if t := prtitle.FirstTitleLine(bp.Message); t != "" {
		return t
	}
	if bp.BodyInputs != nil {
		if t := prtitle.FirstTitleLine(bp.BodyInputs.Message); t != "" {
			return t
		}
	}
	if bp.BodyInputs != nil && len(bp.BodyInputs.Commits) > 0 {
		if len(bp.BodyInputs.Commits) == 1 || prtitle.IsOpaqueBranch(bp.Branch) {
			if t := prtitle.FirstCommitTitle(bp.BodyInputs.Commits); t != "" {
				return t
			}
		}
	}
	if !prtitle.IsOpaqueBranch(bp.Branch) {
		return prtitle.HumanBranch(bp.Branch)
	}
	if b := strings.TrimSpace(bp.Branch); b != "" {
		return b
	}
	return "Changes"
}

// shipAuthorize finds who the ship acts as and refuses what Waypoint may
// not ship: the authority gone (the round ends with why), a pull request
// open from the branch that isn't the task's, a branch that moved after the
// review read it. done: nothing more is shipped.
func (s *Service) shipAuthorize(ctx context.Context, sh *shipRun) (done bool, err error) {
	r, bp, in, reviewed := sh.r, sh.bp, sh.in, sh.reviewed
	actor, why, err := s.shipAuthority(ctx, r, bp, &in)
	sh.in, sh.actor = in, actor
	if err != nil {
		return true, err
	}
	if why != "" {
		return true, s.stopShip(ctx, r, in, why)
	}
	id, err := s.openPROfBranchErr(ctx, bp)
	if err != nil {
		return true, err
	}
	var openRepo, notOurs string
	var openNum int
	if id != 0 {
		if err := s.db.R.QueryRowContext(ctx, `SELECT repo, number FROM pull_requests WHERE id = ?`, id).Scan(&openRepo, &openNum); err != nil {
			return true, err
		}
		keys, err := s.pullTaskKeys(ctx, openRepo, openNum)
		if err != nil {
			return true, err
		}
		if r.issueID == 0 {
			if len(keys) > 0 {
				notOurs = fmt.Sprintf("%s#%d is already open from %s and is linked to %s, so Waypoint didn't arm or babysit it or take it over", openRepo, openNum, bp.Branch, strings.Join(keys, ", "))
			}
			var by string
			if notOurs == "" && s.db.R.QueryRowContext(ctx, `SELECT agent FROM pull_requests WHERE id = ?`, id).Scan(&by) == nil && by != "" && by != in.agent {
				notOurs = fmt.Sprintf("%s#%d is already open from %s by %s, so Waypoint didn't arm or babysit it or take it over", openRepo, openNum, bp.Branch, by)
			}
		} else {
			if len(keys) == 0 {
				var by, url string
				var unlinked bool
				if s.db.R.QueryRowContext(ctx, `SELECT p.agent, p.url, EXISTS (SELECT 1 FROM issue_unlinks u WHERE u.issue_id = ? AND u.url = p.url) FROM pull_requests p WHERE p.id = ?`, r.issueID, id).Scan(&by, &url, &unlinked) == nil && by != "" && by == in.agent && !unlinked {
					if _, lerr := s.AddLink(ctx, actor, r.key, url, ""); lerr == nil {
						keys = []string{r.key}
					} else {
						s.log.WarnContext(ctx, "link a pull request Waypoint opened", "round", r.id, "pr", id, "err", lerr)
					}
				}
			}
			if !slices.ContainsFunc(keys, func(k string) bool { return strings.EqualFold(k, r.key) }) {
				owner := "isn't linked to any task"
				if len(keys) > 0 {
					owner = "is linked to " + strings.Join(keys, ", ")
				}
				notOurs = fmt.Sprintf("%s#%d is already open from %s and %s, not to %s, so Waypoint didn't arm or babysit it or take it over", openRepo, openNum, bp.Branch, owner, r.key)
			}
		}
	}
	if notOurs != "" {
		// The newest pull request open from the branch isn't the ship's, and
		// the ship stops there. One of its own may be open from it too (into
		// another base, recorded earlier): on a branch that moved after the
		// review that one is at the unreviewed commit, and is disarmed before
		// the stop, which nothing follows (audit 5311.1).
		if reviewed {
			moved, _, err := s.branchMovedSinceReview(ctx, actor, r, bp)
			if err != nil {
				return true, err
			}
			if moved {
				sh.pin = s.reviewedHead(ctx, r, bp)
				if _, err := s.disarmMovedBranchPRs(ctx, sh); err != nil {
					return true, err
				}
			}
		}
		return true, s.stopShip(ctx, r, in, notOurs)
	}
	if reviewed {
		moved, tip, err := s.branchMovedSinceReview(ctx, actor, r, bp)
		if err != nil {
			return true, err
		}
		if moved {
			// Any pull request already open from the branch that belongs to
			// this ship (recorded here, or only on the forge so far, into any
			// base) is at that unreviewed commit too: disarm/decline every one
			// before either holdOnly or startOverAfterMove runs (reviews
			// c10616, audits 5239.1, 5256.1, 5256.2).
			sh.pin = s.reviewedHead(ctx, r, bp)
			opened, err := s.disarmMovedBranchPRs(ctx, sh)
			if err != nil {
				return true, err
			}
			// When the mark check failed on the commit the session shipped and
			// no owned PR is open yet, route through reviewAgain in holdOnly
			// mode so findings that need Round N+1 advance cleanly with lineage
			// instead of restarting, while still refusing to create any PR on
			// the unchecked commit.
			if opened == "" && tip != "" && bp.ShippedHeadSHA != "" && sameSHA(tip, bp.ShippedHeadSHA) && s.checkDidntRun(ctx, r.id) != "" {
				sh.holdOnly, sh.holdHead = true, tip
				return false, nil
			}
			return true, s.startOverAfterMove(ctx, r, in, bp, opened, tip)
		}
	}
	return false, nil
}

// startOverAfterMove ends the round the way a ship that pushed more ends it
// (roundRestarted, which no release follows) and tells the person. When no PR
// was opened and the round already ran an audit with an open run/session, it
// atomically links a pending successor round for tip (preserving the round's
// findings in the cross-round ledger instead of orphaning the branch, WP-2121).
func (s *Service) startOverAfterMove(ctx context.Context, r *roundRow, in shipRoundIn, bp *beforePR, opened, tip string) error {
	prevHead := hexSHA(s.reviewedHead(ctx, r, bp))
	var linkedNext int64
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		moved, err := s.setRound(ctx, t, r.id, []string{r.state}, RoundInterrupted, roundRestarted)
		if err != nil || !moved {
			return err
		}
		if opened != "" || tip == "" || !r.sessionID.Valid || r.sessionID.Int64 == 0 {
			return nil
		}
		aid, err := s.effectiveRoundAuditID(ctx, t, r.id)
		if err != nil || aid == 0 {
			return err
		}
		open, err := roundRunOpen(ctx, t, r.id)
		if err != nil || !open {
			return err
		}
		// Skip if a newer round already exists for this task/session + branch.
		var newer int
		if r.issueID != 0 {
			if err := t.QueryRowContext(ctx, `SELECT count(*) FROM work_log w WHERE w.kind = 'review' AND w.issue_id = ? AND w.id > ? AND w.before_pr != '' AND `+roundBranchSQL("w")+` = ?`,
				r.issueID, r.id, bp.Branch).Scan(&newer); err != nil || newer > 0 {
				return err
			}
		} else {
			if err := t.QueryRowContext(ctx, `SELECT count(*) FROM work_log w WHERE w.kind = 'review' AND w.issue_id IS NULL AND w.session_id IS ? AND w.id > ? AND w.before_pr != '' AND `+roundBranchSQL("w")+` = ?`,
				r.sessionID.Int64, r.id, bp.Branch).Scan(&newer); err != nil || newer > 0 {
				return err
			}
		}
		// Cap consecutive branch-move restarts (since the last completed round on
		// this branch) so a perpetually moving branch cannot spawn unbounded
		// successor rounds without penalizing long-lived branches across completed
		// rounds (WP-2121, Audit #2855.4).
		var restarts int
		if r.issueID != 0 {
			// #nosec G202 -- roundBranchSQL is a fixed SQL expression over an alias named here; values are bound
			if err := t.QueryRowContext(ctx, `SELECT count(*) FROM work_log w
				WHERE w.kind = 'review' AND w.issue_id = ? AND w.state = ? AND w.reason = ? AND w.before_pr != '' AND `+roundBranchSQL("w")+` = ?
				AND w.id > coalesce((SELECT max(c.id) FROM work_log c
					WHERE c.kind = 'review' AND c.issue_id = ? AND c.state = ? AND c.before_pr != '' AND `+roundBranchSQL("c")+` = ?), ?)`,
				r.issueID, RoundInterrupted, roundRestarted, bp.Branch,
				r.issueID, RoundDone, bp.Branch, int64(math.MinInt64)).Scan(&restarts); err != nil || restarts >= reviewRoundsCap {
				return err
			}
		} else {
			// #nosec G202 -- roundBranchSQL is a fixed SQL expression over an alias named here; values are bound
			if err := t.QueryRowContext(ctx, `SELECT count(*) FROM work_log w
				WHERE w.kind = 'review' AND w.issue_id IS NULL AND w.session_id IS ? AND w.state = ? AND w.reason = ? AND w.before_pr != '' AND `+roundBranchSQL("w")+` = ?
				AND w.id > coalesce((SELECT max(c.id) FROM work_log c
					WHERE c.kind = 'review' AND c.issue_id IS NULL AND c.session_id IS ? AND c.state = ? AND c.before_pr != '' AND `+roundBranchSQL("c")+` = ?), ?)`,
				r.sessionID.Int64, RoundInterrupted, roundRestarted, bp.Branch,
				r.sessionID.Int64, RoundDone, bp.Branch, int64(math.MinInt64)).Scan(&restarts); err != nil || restarts >= reviewRoundsCap {
				return err
			}
		}
		at := s.nowMS()
		x, err := scanSession(t.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, r.sessionID.Int64), at)
		if err != nil || x.EndedAt != nil {
			return nil
		}
		var pid int64
		var prompt string
		if err := t.QueryRowContext(ctx, `SELECT coalesce(w.project_id, i.project_id, 0), coalesce(w.prompt, '')
			FROM work_log w LEFT JOIN issues i ON i.id = w.issue_id WHERE w.id = ?`, r.id).Scan(&pid, &prompt); err != nil {
			return err
		}
		if pid == 0 && x.projectID.Valid {
			pid = x.projectID.Int64
		}
		next, err := s.newReviewRoundIn(ctx, t, x, r.runID.Int64, r.issueID, pid, prompt, at)
		if err != nil {
			return err
		}
		nextBP := *bp
		nextBP.HeadSHA = tip
		nextBP.HeadTime = at / 1000
		nextBP.PrevHeadSHA = prevHead
		nextBP.clearShip()
		raw, err := json.Marshal(nextBP)
		if err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE work_log SET before_pr = ? WHERE id = ?`, string(raw), next); err != nil {
			return err
		}
		var curRun sql.NullInt64
		var curState string
		curErr := t.QueryRowContext(ctx, `SELECT run_id, state FROM autopilot_steps WHERE session_id = ?`, x.ID).Scan(&curRun, &curState)
		foreignLive := curErr == nil && (curState == StepDue || curState == StepWaiting || curState == StepStarting) && curRun.Valid && curRun.Int64 != 0 && curRun.Int64 != r.runID.Int64
		if !foreignLive {
			if err := s.stopRoundStep(ctx, t, x.ID, r.id, "branch moved after review; starting successor round"); err != nil {
				return err
			}
			if err := s.putStep(ctx, t, x, pid, r.runID.Int64, at, StepDue, "", "", at, next); err != nil {
				return err
			}
		}
		linkedNext = next
		return nil
	})
	if err != nil {
		s.log.WarnContext(ctx, "startOverAfterMove: interrupt and link successor round", "round", r.id, "err", err)
		s.setRoundNow(ctx, r.id, []string{r.state}, RoundInterrupted, roundRestarted)
	}
	if linkedNext != 0 {
		s.cancelEndedRoundNews(ctx, r.id, r)
		s.log.InfoContext(ctx, "branch moved after review; scheduled successor round", "prev", r.id, "next", linkedNext, "tip", short(tip))
	}
	what := "so Waypoint opened no pull request for what the review didn't see."
	nextMsg := " Run `wp ship` again and the review starts over on what is pushed now."
	if linkedNext != 0 {
		nextMsg = fmt.Sprintf(" Waypoint scheduled successor review round #%d on %s (preserving earlier findings).", linkedNext, short(tip))
	}
	if opened != "" {
		what = "so " + opened + " is at a commit the review didn't see; Waypoint left it unarmed."
	}
	s.notifyURL(ctx, in.userID, nil, NotifyAutopilot, r.label()+": its branch moved after its review",
		fmt.Sprintf("%s was pushed to after %s's adversarial review read it, %s%s", bp.Branch, r.label(), what, nextMsg), "/agents?tab=autopilot")
	return nil
}

// reviewedHead is the commit a round's review read: its latest mark check's
// ToSHA only when that check finished cleanly, read something, agreed on all
// marks (with none of its own findings marked fixed), and matches
// bp.ShippedHeadSHA; else its winning audit's ToSHA (when done and read
// something); else bp.HeadSHA, the head of the ship that scheduled the round
// (not ShippedHeadSHA, which no review is known to have read), "" when none.
// A session's older wp sends no SHA, so its checked commit isn't trusted and
// the review's is used: a branch that moved since then starts over. Which of
// the three it took is logged at debug level, so a wrong pin can be traced.
func (s *Service) reviewedHead(ctx context.Context, r *roundRow, bp *beforePR) string {
	aid, aidErr := s.effectiveRoundAuditID(ctx, s.db.R, r.id)
	if aidErr != nil {
		s.log.WarnContext(ctx, "review: read effective round audit for reviewedHead", "round", r.id, "err", aidErr)
	}
	if s.checkDidntRun(ctx, r.id) == "" && bp.ShippedHeadSHA != "" {
		if cid, err := s.latestRoundCheckID(ctx, s.db.R, r.id); err == nil && cid != 0 {
			checkOK := func(checkID int64, verifyNewer bool) string {
				ca, cerr := s.auditRow(ctx, checkID)
				if cerr != nil || ca == nil || ca.Status != AuditDone || ca.readNothing() || ca.ToSHA == "" || !sameSHA(ca.ToSHA, bp.ShippedHeadSHA) {
					return ""
				}
				if todo, terr := s.checkTodo(ctx, ca); terr != nil || len(todo) != 0 {
					return ""
				}
				var created int64
				_ = s.db.R.QueryRowContext(ctx, `SELECT created_at FROM code_audits WHERE id = ?`, checkID).Scan(&created)
				if fixedPost, _, ferr := s.fixedAfterCheck(ctx, s.db.R, r.id, aid, checkID, created); ferr != nil || fixedPost {
					return ""
				}
				if verifyNewer {
					// Audit #2843.6: mirror checkMarks's A->B->A reuse guard so
					// no newer check may have undecided or fixed findings.
					doneChecks, derr := s.allRoundCheckIDs(ctx, s.db.R, r.id, true)
					if derr != nil {
						return ""
					}
					for _, id := range doneChecks {
						other, oerr := s.auditRow(ctx, id)
						if oerr != nil || other == nil {
							return ""
						}
						if todo, terr := s.checkTodo(ctx, other); terr != nil || len(todo) != 0 {
							return ""
						}
					}
					base := fmt.Sprintf(checkAuditKey, r.id)
					var newerFixed int
					if nerr := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM code_audit_findings f
						JOIN code_audits ca ON ca.id = f.audit_id
						WHERE ca.request_key >= ? AND ca.request_key < ? AND (ca.request_key = ? OR ca.request_key >= ?)
							AND ca.id > ? AND f.state = 'fixed'`,
						base, base+";", base, base+":", checkID).Scan(&newerFixed); nerr != nil || newerFixed != 0 {
						return ""
					}
				}
				return ca.ToSHA
			}
			if sha := checkOK(cid, false); sha != "" {
				s.log.DebugContext(ctx, "review: reviewed head", "round", r.id, "sha", sha, "from", "mark check", "audit", cid)
				return sha
			}
			if prevID, perr := s.roundCheckForHead(ctx, r.id, bp.ShippedHeadSHA); perr == nil && prevID != 0 && prevID != cid {
				if sha := checkOK(prevID, true); sha != "" {
					s.log.DebugContext(ctx, "review: reviewed head", "round", r.id, "sha", sha, "from", "reused mark check", "audit", prevID)
					return sha
				}
			}
		}
	}
	if aid != 0 {
		if a, err := s.auditRow(ctx, aid); err == nil && a != nil && a.Status == AuditDone && !a.readNothing() && a.ToSHA != "" {
			s.log.DebugContext(ctx, "review: reviewed head", "round", r.id, "sha", a.ToSHA, "from", "round audit", "audit", aid)
			return a.ToSHA
		}
	}
	s.log.DebugContext(ctx, "review: reviewed head", "round", r.id, "sha", bp.HeadSHA, "from", "scheduled head")
	return bp.HeadSHA
}

// openHeadTime is the commit time shipOpen sends with headSHA: the time a
// later wp ship recorded when headSHA is that ship's commit, else the time of
// the ship that scheduled the round (WP-2119).
func openHeadTime(bp *beforePR, headSHA string) int64 {
	if bp.ShippedHeadTime > 0 && headSHA != "" && sameSHA(headSHA, bp.ShippedHeadSHA) {
		return bp.ShippedHeadTime
	}
	return bp.HeadTime
}

// shipOpen opens the pull request as the ship's actor, or records that it
// was opened and stopped, or held. done: nothing more is shipped.
func (s *Service) shipOpen(ctx context.Context, sh *shipRun) (done bool, err error) {
	r, bp, in, reviewed, actor := sh.r, sh.bp, sh.in, sh.reviewed, sh.actor
	title, unchecked, given, panel, ran := sh.title, sh.unchecked, sh.given, sh.panel, sh.ran
	body := bp.Body
	base, stackedOn := bp.Base, []string(nil)
	if bp.Stacked != "" {
		base, stackedOn = bp.Asked, []string{bp.Stacked}
	}
	sh.pin = s.reviewedHead(ctx, r, bp)
	headSHA := sh.pin
	if sh.holdOnly && sh.holdHead != "" {
		headSHA = sh.holdHead
	}
	headTime := openHeadTime(bp, headSHA)
	var msgPtr, sumPtr *string
	if bp.Message != "" {
		msg := bp.Message
		msgPtr = &msg
	}
	if bp.Summary != "" {
		sum := bp.Summary
		sumPtr = &sum
	}
	if sh.quotaSkipped, sh.retroKey, sh.quotaTrigger, err = s.roundQuotaSkipInfo(ctx, r.id); err != nil {
		return true, err
	}
	// Defense-in-depth (WP-2393): never open a brand-new unreviewed pull
	// request for a low-quota skipped/unreviewed round. New deferrals stop
	// before they get here (ship_stop); what reaches this is a row an older
	// build skipped or released for quota. If no PR is open on the branch
	// yet, it is deferred as a new one is: a follow-up task resumes it (filed
	// here when it has none), and the ship stops without creating a PR
	// (audit 4638.1, reviews c10335, c10336). A failed read of the open PR
	// is an error, not "none": the ship is tried again.
	if sh.quotaSkipped || bp.QuotaUnreviewed != "" {
		open, oerr := s.openPROfBranchErr(ctx, bp)
		if oerr != nil {
			return true, oerr
		}
		if open == 0 {
			why := cmp(bp.QuotaUnreviewed, "pre-PR adversarial review was deferred for low Claude quota")
			key := cmp(sh.retroKey, bp.QuotaFollowup)
			if key, err = s.deferUnreviewedShip(ctx, r, bp, in, key, why); err != nil {
				return true, err
			}
			body := fmt.Sprintf("Waypoint did not open a pull request for pushed branch %s because %s.", cmp(bp.Branch, r.label()), why)
			if key != "" {
				body += fmt.Sprintf(" Follow-up task %s will resume review and ship once quota resets.", key)
			}
			return true, s.stopShipWith(ctx, r, in, body, "review deferred for low Claude quota", why)
		}
	}
	in2 := OpenPRInput{
		Project: bp.Project, Repo: bp.Repo, Head: bp.Branch, Base: base, StackedOn: stackedOn,
		HeadSHA: headSHA, HeadTime: headTime, Message: msgPtr, Summary: sumPtr,
		Title: title, Draft: bp.Draft, Ready: bp.Ready, Urgent: bp.Urgent,
		Issue: r.key, For: r.key, Also: bp.Also, noSweep: true, byWaypoint: true, holdOnly: sh.holdOnly, BodyInputs: bp.BodyInputs,
	}
	if reviewed && !sh.holdOnly && sh.pin != "" {
		in2.expectedHeadSHA = sh.pin
	}
	if sh.quotaSkipped {
		// Strictly zero tokens when shipping a low-quota skipped round (WP-1081).
		in2.BodyInputs = nil
	}
	if reviewed {
		in2.Review, in2.Body = ShipAuto, body
		if unchecked != "" {
			in2.Body = strings.TrimSpace(body + "\n\n" + uncheckedLines(unchecked).Body)
		}
		if sh.quotaSkipped {
			note := "Pre-PR adversarial review was skipped because " + quotaSkipTriggerPhrase(sh.quotaTrigger) + " while Claude Code quota was nearing exhaustion."
			if sh.retroKey != "" {
				note += " Retrospective adversarial review queued as " + sh.retroKey + " (held until quota resets)."
			}
			note += " Because its pre-PR adversarial review didn't complete, it was left unarmed and won't auto-merge."
			in2.Body = strings.TrimSpace(in2.Body + "\n\n" + note)
		}
	} else {
		in2.Review, in2.Reason = ShipSkip, in.why
		lead := "without an adversarial review"
		if ran {
			lead = "before its adversarial review was settled"
		}
		if !given {
			lead = "without the adversarial review's findings being given to the session"
		}
		in2.Body = strings.TrimSpace(body + "\n\nWaypoint opened this " + lead + ": " + in.why + ". Because its pre-PR adversarial review didn't complete, it was left unarmed and won't auto-merge." + panel)
	}
	again := in
	again.user = nil
	in2.stillMay = func(ctx context.Context) string {
		_, why, err := s.shipAuthority(ctx, r, bp, &again)
		if err != nil {
			return "its authority couldn't be read: " + err.Error()
		}
		return why
	}
	res, err := s.OpenPullRequest(ctx, actor, in2)
	if err != nil {
		return true, err
	}
	if res.HeadMoved != "" {
		// Nothing was opened; disarm/decline every owned open pull request on
		// the branch (recorded or forge-only) before restarting (reviews
		// c10615, c10616, audits 5256.1, 5256.2).
		opened, err := s.disarmMovedBranchPRs(ctx, sh)
		if err != nil {
			return true, err
		}
		return true, s.startOverAfterMove(ctx, r, in, bp, opened, res.HeadMoved)
	}
	if sh.holdOnly {
		opened, err := s.disarmMovedBranchPRs(ctx, sh)
		if err != nil {
			return true, err
		}
		if res.Held == "" {
			if res.Stopped != "" {
				return true, s.stopShipWith(ctx, r, in, res.Stopped, "review loop hit cap without converging", "review cap reached on an unchecked commit")
			}
			return true, s.startOverAfterMove(ctx, r, in, bp, opened, sh.holdHead)
		}
	}
	sh.pin = s.reviewedHead(ctx, r, bp)
	// The pull request isn't at the commit the review read: the forge said so
	// (HeadUnverified, which a recorded head_sha the forge named no successor
	// for can't answer, audit 5093.1) or the record does. It is disarmed
	// whether or not the ship goes on, and never reaches shipArm.
	if reviewed && res.Pull != nil && res.Held == "" && (!sh.quotaSkipped || sh.pin != "") && (sh.pin == "" || res.HeadUnverified || !sameSHA(res.Pull.HeadSHA, sh.pin)) {
		if err := s.disarmMovedHead(ctx, sh, res.Pull.ID, res.Existing); err != nil {
			return true, err
		}
		if _, err := s.disarmMovedBranchPRs(ctx, sh); err != nil {
			return true, err
		}
		if res.Stopped == "" {
			return true, s.startOverAfterMove(ctx, r, in, bp, fmt.Sprintf("%s#%d", res.Pull.Repo, res.Pull.Number), "")
		}
	}
	if res.Stopped != "" && res.Pull != nil {
		body := fmt.Sprintf("Waypoint opened %s#%d, then stopped: %s. It is recorded, not armed and not watched; the task was left as it is.", res.Pull.Repo, res.Pull.Number, res.Stopped)
		return true, s.stopShipWith(ctx, r, in, body, "pull request opened, then stopped", res.Stopped)
	}
	if res.Held != "" {
		return true, s.heldOutcome(ctx, r.id, reviewed, res.Held)
	}
	if res.Pull == nil {
		return true, errors.New("no pull request came back")
	}
	sh.res = res
	return false, nil
}

// disarmMovedHead keeps Merge automatically off the pull request of a reviewed
// ship whose head isn't the commit the review read (sh.pin), and takes off an
// arm placed before that head was known. A person's arm is kept only on one
// open before this ship (existing) whose record itself shows the moved head,
// when they armed after it arrived: a record still at the reviewed commit, or
// at none, doesn't know when the branch moved. A failure is the ship's
// error, so it is tried again and the round doesn't end with the arm still
// on (audit 5093.2).
func (s *Service) disarmMovedHead(ctx context.Context, sh *shipRun, prID int64, existing bool) error {
	cur, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return fmt.Errorf("read the pull request whose head moved after its review: %w", err)
	}
	keepAfter := int64(0)
	if existing && cur.headAt != nil && cur.HeadSHA != "" && sh.pin != "" && !sameSHA(cur.HeadSHA, sh.pin) {
		keepAfter = cur.headAt.UnixMilli()
	}
	if err := s.declineAutoArmAfter(ctx, sh.actor, prID, keepAfter); err != nil {
		return fmt.Errorf("take merge when ready off %s#%d, whose head moved after its review: %w", cur.Repo, cur.Number, err)
	}
	return nil
}

// disarmMovedBranchPRs is the single moved-head protection path for a reviewed
// ship whose branch moved onto an unreviewed commit (reviews c10615, c10616,
// audits 5239.1, 5256.1, 5256.2, 5311.1). It keeps Merge automatically off
// every open or draft same-repo pull request on (bp.Repo, bp.Branch) that is
// this ship's (shipOwnsBranchPR), whether Waypoint has it recorded or only
// the forge lists it, into whatever base.
//
// One that is someone else's (another task's, unlinked from this one by a
// person, another agent's, another person's account) is not recorded,
// disarmed or counted as open. One only the forge lists is recorded with the
// decline in the same transaction (recordPR, never recordOpened: no agent is
// named on it and no pr.adopt audited), so no reader finds it armable first
// (audit 5311.2).
//
// Returns "repo#number" for the first of the ship's open pull requests, or ""
// when it has none.
func (s *Service) disarmMovedBranchPRs(ctx context.Context, sh *shipRun) (string, error) {
	r, bp, in, actor := sh.r, sh.bp, sh.in, sh.actor
	repo := bp.Repo
	var pick *ProjectRepo
	if bp.Project != "" {
		repos, err := s.ListProjectRepos(ctx, actor, bp.Project)
		if err != nil {
			return "", err
		}
		for i := range repos {
			if repo != "" && strings.EqualFold(repos[i].Repo, repo) {
				pick = &repos[i]
				break
			}
		}
		if pick == nil && repo == "" && len(repos) == 1 {
			pick = &repos[0]
			repo = pick.Repo
		}
	}
	if repo == "" || bp.Branch == "" {
		return "", nil
	}
	fctx, cancel := context.WithTimeout(forgePatient(ctx), openPRBudget)
	defer cancel()

	// 1. Disarm every recorded open/draft same-repo PR on the branch that is
	// the ship's.
	type recPR struct {
		id, forgeID int64
		repo        string
		pr          branchPR
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, forge_id, repo, number, url, agent, forge_author FROM pull_requests
		WHERE repo = ? COLLATE NOCASE AND head_ref = ? AND state IN ('open', 'draft')
			AND (head_repo = '' OR head_repo = repo COLLATE NOCASE)
		ORDER BY id DESC`, repo, bp.Branch)
	if err != nil {
		return "", err
	}
	var recorded []recPR
	for rows.Next() {
		item := recPR{pr: branchPR{recorded: true}}
		if err := rows.Scan(&item.id, &item.forgeID, &item.repo, &item.pr.number, &item.pr.url, &item.pr.agent, &item.pr.author); err != nil {
			_ = rows.Close()
			return "", err
		}
		recorded = append(recorded, item)
	}
	if err := rows.Close(); err != nil {
		return "", err
	}
	if err := rows.Err(); err != nil {
		return "", err
	}

	forges := map[int64]*Forge{}
	seen := make(map[int]bool, len(recorded))
	opened := ""
	for _, item := range recorded {
		if pick == nil || item.forgeID == pick.ForgeID {
			seen[item.pr.number] = true
		}
		f := forges[item.forgeID]
		if f == nil {
			if f, err = s.forgeByID(ctx, item.forgeID); err != nil {
				return "", err
			}
			forges[item.forgeID] = f
		}
		owned, err := s.shipOwnsBranchPR(ctx, fctx, f, r, in, item.repo, item.pr)
		if err != nil {
			return "", err
		}
		if !owned {
			continue
		}
		if err := s.disarmMovedHead(ctx, sh, item.id, true); err != nil {
			return "", err
		}
		if opened == "" {
			opened = fmt.Sprintf("%s#%d", item.repo, item.pr.number)
		}
	}

	// 2. Always also check the forge for unrecorded open/draft same-repo PRs
	// on the branch (e.g. targeting another base), failing closed on error.
	if pick == nil {
		return opened, nil
	}
	f := forges[pick.ForgeID]
	if f == nil {
		if f, err = s.forgeByID(ctx, pick.ForgeID); err != nil {
			return "", err
		}
	}
	prs, err := s.openBranchPRsOnForge(fctx, f, repo, bp.Branch)
	if err != nil {
		return "", err
	}
	for _, fp := range prs {
		if seen[fp.Number] {
			continue
		}
		// A row that isn't an open one from this branch (closed, since
		// reopened): what it says of its opener still counts.
		prev, err := s.prByNumber(ctx, s.db.R, f.ID, repo, fp.Number)
		if err != nil {
			return "", err
		}
		p := branchPR{number: fp.Number, url: fp.URL, author: fp.Author}
		if prev != nil {
			p.recorded, p.agent = true, prev.Agent
			if p.author == "" {
				p.author = prev.forgeAuthor
			}
		}
		owned, err := s.shipOwnsBranchPR(ctx, fctx, f, r, in, repo, p)
		if err != nil {
			return "", err
		}
		if !owned {
			continue
		}
		declined := *fp
		declined.declineArm = true
		pr, err := s.recordPR(ctx, f, repo, &declined, true)
		if err != nil {
			return "", err
		}
		if err := s.disarmMovedHead(ctx, sh, pr.ID, prev != nil); err != nil {
			return "", err
		}
		s.afterPRRecorded(ctx, f, pr)
		if opened == "" {
			opened = fmt.Sprintf("%s#%d", repo, fp.Number)
		}
	}
	return opened, nil
}

// branchPR is an open pull request from a ship's branch, as far as whose it
// is can be read: recorded says Waypoint has a row for it, agent is who that
// row names as its opener, author the forge account that opened it.
type branchPR struct {
	number   int
	url      string
	recorded bool
	agent    string
	author   string
}

// shipOwnsBranchPR says whether an open pull request from the ship's branch
// is the ship's to keep unarmed and to count as open. It is, unless something
// says it is someone else's: a link to another task, a person's unlinking it
// from this one, another agent recorded as its opener, or a forge account
// that isn't Waypoint's (shipAuthorIsOurs). Doubt keeps it the ship's, since
// the branch is and its head is the commit no review read.
//
// One rule answers for a recorded pull request and for one only the forge
// lists, so a sync recording it between two reads, or a ship tried again
// after recording it, doesn't turn one the ship declined into one it skips
// (audit 5311.1). A task's link, its unlinking and a recorded agent are read
// as shipAuthorize reads them; so is a recorded one nobody is named on, for a
// session with no task.
func (s *Service) shipOwnsBranchPR(ctx, fctx context.Context, f *Forge, r *roundRow, in shipRoundIn, repo string, p branchPR) (bool, error) {
	keys, err := s.pullTaskKeysForURL(ctx, repo, p.number, p.url)
	if err != nil {
		return false, err
	}
	if len(keys) > 0 {
		return r.issueID != 0 && slices.ContainsFunc(keys, func(k string) bool { return strings.EqualFold(k, r.key) }), nil
	}
	if r.issueID != 0 && p.url != "" {
		var unlinked bool
		if err := s.db.R.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM issue_unlinks WHERE issue_id = ? AND url = ?)`, r.issueID, p.url).Scan(&unlinked); err != nil {
			return false, err
		}
		if unlinked {
			return false, nil
		}
	}
	if p.agent != "" {
		return p.agent == in.agent, nil
	}
	if r.issueID == 0 && p.recorded {
		return true, nil
	}
	return s.shipAuthorIsOurs(ctx, fctx, f, in, p.author)
}

// shipAuthorIsOurs says whether the forge account that opened a pull request
// nobody is named on could be this ship's: Waypoint's own token or its bots',
// an account listed as an agent's, or the login of the person the ship acts
// for. The mirror's account, another person's login and an unlisted one are
// someone else's; an unlisted author is recorded as from outside, which
// nothing arms until a person approves it.
//
// No author, or an unlisted one while the forge wouldn't say whose its tokens
// are, is doubt: a failed lookup is kept an hour, and a sync after it would
// know the account as Waypoint's own and arm the pull request.
func (s *Service) shipAuthorIsOurs(ctx, fctx context.Context, f *Forge, in shipRoundIn, author string) (bool, error) {
	author = strings.TrimSpace(author)
	if author == "" {
		return true, nil
	}
	if f.MirrorAccount != "" && strings.EqualFold(author, f.MirrorAccount) {
		return false, nil
	}
	own, bot := s.forgeOwnLogin(fctx, f), s.forgeBotLogin(fctx, f)
	if (own != "" && strings.EqualFold(author, own)) || (bot != "" && strings.EqualFold(author, bot)) {
		return true, nil
	}
	var uid sql.NullInt64
	err := s.db.R.QueryRowContext(ctx, `SELECT user_id FROM forge_people WHERE forge_id = ? AND login = ?`, f.ID, author).Scan(&uid)
	if errors.Is(err, sql.ErrNoRows) {
		return own == "" && bot == "", nil
	}
	if err != nil {
		return false, err
	}
	if !uid.Valid {
		return true, nil
	}
	shipUserID := in.userID
	if shipUserID == 0 && in.user != nil {
		shipUserID = in.user.ID
	}
	return shipUserID != 0 && uid.Int64 == shipUserID, nil
}

// shipArm arms the pull request, babysits it, posts the ship's message on
// the task and moves it to In Review, each only where it applies; what
// couldn't be done is kept in notes for the texts.
func (s *Service) shipArm(ctx context.Context, sh *shipRun) {
	r, bp, in, reviewed, actor, res := sh.r, sh.bp, sh.in, sh.reviewed, sh.actor, sh.res
	unchecked, given, panel, ran := sh.unchecked, sh.given, sh.panel, sh.ran
	pr := res.Pull
	var notes []string
	armed, babysat := false, false
	if len(res.OtherTasks) > 0 {
		notes = append(notes, "that branch's pull request belongs to "+strings.Join(res.OtherTasks, ", ")+", so it wasn't armed")
	} else {
		if !bp.Draft && (pr.State != "draft" || pr.WipAuto) {
			// A quota-skipped head stays unarmed whether this ship skipped
			// it or an earlier one did (prQuotaSkipArmHold, audit 4123.4).
			quotaHeld := sh.quotaSkipped || res.UnarmedReason == quotaSkipArmHold
			capUnarmed := res.UnarmedReason != "" && res.UnarmedReason != quotaSkipArmHold
			if !capUnarmed {
				if freshBP := roundBeforePR(ctx, s.db.R, r.id); freshBP != nil && freshBP.CapBlocking > 0 {
					capUnarmed = true
				}
			}
			if !reviewed || capUnarmed || quotaHeld {
				// Fail closed on auto-merge (WP-1908, WP-2021, WP-2121, WP-1081):
				// an unreviewed/timed-out pre-PR review, a round cap with
				// standing critical/high defects, or a low-quota skipped review
				// opens the PR so work isn't lost, but never arms auto-merge —
				// and disarms any existing non-human arm on the branch's PR.
				if capUnarmed {
					s.carryAudits(ctx, r.id, pr.ID, pr.Number)
				}
				whyUnarmed := "its pre-PR adversarial review didn't complete — review it and arm or merge by hand"
				if capUnarmed {
					whyUnarmed = cmp(res.UnarmedReason, "the pre-PR review loop hit its round cap with critical or high defects still standing — review it and arm or merge by hand")
				} else if quotaHeld {
					whyUnarmed = "its pre-PR adversarial review was skipped for low Claude quota — review it and arm or merge by hand"
					if sh.retroKey != "" {
						whyUnarmed = fmt.Sprintf("its pre-PR adversarial review was skipped for low Claude quota (retrospective review queued as %s) — review it and arm or merge by hand", sh.retroKey)
					}
				}
				keepAfter := int64(0)
				if reviewed && (capUnarmed || quotaHeld) {
					keepAfter = s.roundDecidedAt(ctx, r.id)
				}
				if cur, perr := s.prByID(ctx, s.db.R, pr.ID); perr == nil && humanArmedAfter(cur, keepAfter) {
					armed = true
				} else if perr == nil && cur.ArmedAt != nil {
					if err := s.declineAutoArmAfter(ctx, actor, pr.ID, keepAfter); err != nil {
						notes = append(notes, "couldn't disarm its existing auto-merge: "+err.Error())
					} else {
						notes = append(notes, "disarmed its existing auto-merge because "+whyUnarmed)
					}
				} else {
					if capUnarmed || quotaHeld {
						if err := s.declineAutoArmAfter(ctx, actor, pr.ID, keepAfter); err != nil {
							s.log.WarnContext(ctx, "decline auto-merge after unarmed ship", "pr", pr.ID, "err", err)
						}
					}
					notes = append(notes, "wasn't armed because "+whyUnarmed)
				}
			} else if mr, err := s.MergePR(ctx, actor, pr.ID, MergeInput{WhenReady: true, Head: sh.pin}); err != nil {
				notes = append(notes, "couldn't arm it: "+err.Error())
			} else if mr != nil && mr.ByHand {
				notes = append(notes, "wasn't armed: "+strings.Join(mr.Reasons, "; "))
			} else {
				armed = true
			}
			if _, err := s.StartBabysit(ctx, actor, pr.ID, BabysitInput{Via: "ship"}); err != nil {
				notes = append(notes, "couldn't babysit it: "+err.Error())
			} else {
				babysat = true
			}
		}
		if r.issueID != 0 {
			if reviewed && strings.TrimSpace(bp.Message) != "" && !res.Existing {
				if _, err := s.AddComment(ctx, actor, r.key, bp.Message); err != nil {
					notes = append(notes, "couldn't post its message on the task: "+err.Error())
				}
			}
			var status string
			var resolved bool
			statusErr := s.db.R.QueryRowContext(ctx, `SELECT s.name, i.resolved_at IS NOT NULL FROM issues i JOIN statuses s ON s.id = i.status_id WHERE i.id = ?`, r.issueID).Scan(&status, &resolved)
			if statusErr != nil {
				notes = append(notes, "left the task's status alone: couldn't read it: "+statusErr.Error())
			}
			if statusErr == nil && !resolved && status != "In Review" {
				next := "In Review"
				comment := fmt.Sprintf("No adversarial review ran before this pull request: %s. Waypoint opened %s so the task doesn't sit unshipped; CI and the review gate still apply.%s", in.why, pr.URL, panel)
				if ran {
					comment = fmt.Sprintf("The adversarial review wasn't settled before this pull request: %s. Waypoint opened %s so the task doesn't sit unshipped; what it found and nobody decided goes to the pull request's review gate, which still applies with CI.%s", in.why, pr.URL, panel)
				}
				if !given {
					comment = fmt.Sprintf("The adversarial review's findings weren't given to the session before this pull request: %s. Waypoint opened %s so the task doesn't sit unshipped; CI and the review gate still apply.%s", in.why, pr.URL, panel)
				}
				if reviewed {
					if sh.quotaSkipped {
						comment = fmt.Sprintf("Skipped pre-PR Claude fallback adversarial review because Claude quota was nearing exhaustion, so Waypoint opened %s (left unarmed); CI and the review gate still apply.", pr.URL)
						if sh.retroKey != "" {
							comment = fmt.Sprintf("Skipped pre-PR Claude fallback adversarial review because Claude quota was nearing exhaustion, so Waypoint opened %s (left unarmed) and queued retrospective review %s for after quota resets; CI and the review gate still apply.", pr.URL, sh.retroKey)
						}
						if unchecked != "" {
							comment += " " + uncheckedLines(unchecked).EndReason
						}
					} else {
						comment = fmt.Sprintf("The adversarial review left nothing for the session to do, so Waypoint opened %s; CI and the review gate still apply.", pr.URL)
						if res.Existing {
							comment = fmt.Sprintf("The adversarial review left nothing for the session to do; %s was already open, so Waypoint moved the task on; CI and the review gate still apply.", pr.URL)
						}
						if unchecked != "" {
							comment = uncheckedLines(unchecked).Comment(pr.URL, res.Existing)
						}
					}
				}
				if _, err := s.UpdateIssue(ctx, actor, r.key, IssuePatch{Status: &next, ViaLink: pr.URL, Comment: comment}); err != nil {
					notes = append(notes, "left the task's status alone: "+err.Error())
				}
			}
		}
		for _, k := range res.AlsoLinked {
			i, _, err := s.getIssueFor(ctx, s.db.R, actor, k, RoleEditor, false)
			if err != nil || i.Closed() || i.Status.Name == "In Review" {
				continue
			}
			next := "In Review"
			if _, err := s.UpdateIssue(ctx, actor, k, IssuePatch{Status: &next, ViaLink: pr.URL, Comment: "Shipped with " + r.key + " in " + pr.URL + "; CI and the review gate still apply."}); err != nil {
				notes = append(notes, "left "+k+"'s status alone: "+err.Error())
			}
		}
	}
	sh.notes, sh.armed, sh.babysat = notes, armed, babysat
}

// shipRecord ends the round (when the review ran) and the held run.
func (s *Service) shipRecord(ctx context.Context, sh *shipRun) error {
	r, in, reviewed, actor, res := sh.r, sh.in, sh.reviewed, sh.actor, sh.res
	unchecked := sh.unchecked
	if reviewed {
		if err := s.endRoundReviewed(ctx, r, unchecked, res.Existing); err != nil {
			return err
		}
	}
	if res != nil && res.Pull != nil {
		s.linkQuotaSkipPR(ctx, actor, r.id, res.Pull)
	}
	head, text, _ := s.shipWords(ctx, sh)
	return s.endHeldRunWith(ctx, actor, r.issueID, in.agent, func(t *tx) error {
		if !reviewed && in.session != 0 {
			// Cancel any queued review-compact job, stop any StepStarting review
			// job on this round, and for CLI-polled sessions (which never move on
			// to a next task in autopilot) stop the round's due/waiting step in
			// the same write so it ends immediately as "shipped" (leaving non-CLI
			// due/waiting steps intact so Claude autopilot can pick the next task).
			if err := s.stopReviewCompact(ctx, t, in.session, r.id); err != nil {
				return err
			}
			var stepState string
			if err := t.QueryRowContext(ctx, `SELECT state FROM autopilot_steps WHERE session_id = ? AND review_id = ? AND state IN (?, ?, ?)`,
				in.session, r.id, StepDue, StepWaiting, StepStarting).Scan(&stepState); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if stepState != "" {
				stopIt := stepState == StepStarting
				if !stopIt {
					if sx, serr := scanSession(t.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, in.session), s.nowMS()); serr == nil && cliPolledSession(sx) {
						stopIt = true
					}
				}
				if stopIt {
					if err := s.stopStep(ctx, t, in.session, "shipped", "Waypoint opened the pull request without the adversarial review"); err != nil {
						return err
					}
				}
			}
		}
		res, err := t.ExecContext(ctx, `UPDATE work_log SET before_pr = json_set(before_pr, '$.ship_done', json('true')) WHERE id = ? AND before_pr != '' AND coalesce(json_extract(before_pr, '$.ship_done'), 0) = 0`, r.id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 || in.userID == 0 {
			return nil
		}
		_, err = t.storeNotice(ctx, in.userID, NotifyAutopilot, head, text, "/agents?tab=autopilot")
		return err
	})
}

// shipWords is what the person is told (and the session, when it is still
// there) of what was opened and what was done to it.
func (s *Service) shipWords(ctx context.Context, sh *shipRun) (head, text, session string) {
	r, bp, in, reviewed, res := sh.r, sh.bp, sh.in, sh.reviewed, sh.res
	unchecked, given, panel, ran := sh.unchecked, sh.given, sh.panel, sh.ran
	notes, armed, babysat := sh.notes, sh.armed, sh.babysat
	pr := res.Pull
	label := r.label()
	if reviewed {
		if sh.quotaSkipped {
			head = label + " is in review (low-quota skip): " + pr.Repo + "#" + strconv.Itoa(pr.Number)
			text = s.quotaSkippedShippedText(r.key, label, pr, sh.retroKey, armed, babysat, res.Existing, bp.Summary, notes)
			if unchecked != "" {
				// The skip checked none of the session's marks either: say so,
				// as an unskipped round's text does (c9542).
				text = uncheckedLines(unchecked).Session + "\n\n" + text
			}
		} else {
			head = label + " is in review: " + pr.Repo + "#" + strconv.Itoa(pr.Number)
			text = s.shippedText(r.key, label, pr, armed, babysat, res.Existing, bp.Summary, notes)
			if unchecked != "" {
				head = label + " is in review, its marks unchecked: " + pr.Repo + "#" + strconv.Itoa(pr.Number)
				text = uncheckedLines(unchecked).Session + "\n\n" +
					strings.Replace(strings.Replace(text, " after its adversarial review left nothing for you to do", "", 1), " when its adversarial review left nothing for you to do", "", 1)
			}
		}
		session = text
	} else {
		head = label + " opened without its adversarial review"
		text = fmt.Sprintf("%s's adversarial review didn't run (%s), so Waypoint opened %s#%d without it. CI and the review gate still apply.", label, in.why, pr.Repo, pr.Number)
		if ran {
			head = label + " opened before its adversarial review was settled"
			text = fmt.Sprintf("%s's adversarial review wasn't settled (%s), so Waypoint opened %s#%d anyway. What it found and nobody decided is carried to the pull request's review gate; CI and the gate still apply.", label, in.why, pr.Repo, pr.Number)
		}
		if !given {
			head = label + " opened without the review's findings given to its session"
			text = fmt.Sprintf("%s's adversarial review findings weren't given to the session (%s), so Waypoint opened %s#%d without them. What it found and nobody decided is carried to the pull request's review gate; CI and the gate still apply.", label, in.why, pr.Repo, pr.Number)
		}
		if strings.HasPrefix(in.why, "a usage limit held") {
			head += " (usage limit)"
		}
		text += panel
		if len(notes) > 0 {
			text += " It " + strings.Join(notes, "; ") + "."
		}
	}
	if len(notes) > 0 {
		s.log.WarnContext(ctx, "autopilot: after opening a held pull request", "task", label, "notes", notes)
	}
	if res.Notice != "" {
		text += " " + res.Notice
	}
	if bp.Urgent && pr.Urgent {
		text += fmt.Sprintf(" Its wp ship marked it urgent, so it delays other CI runs to cut the line: `wp pr urgent %d --off` takes that off.", pr.Number)
	} else if pr.Urgent && !res.Existing && r.key != "" && !strings.Contains(res.Notice, taggedUrgentNotice(r.key, pr.Number)) {
		text += " " + taggedUrgentNotice(r.key, pr.Number)
	}
	return head, text, session
}

// shipTell tells the session, when it is still there, what was opened and
// what was done to it; the person's notice is stored by shipRecord.
func (s *Service) shipTell(ctx context.Context, sh *shipRun) {
	r, in, reviewed, res := sh.r, sh.in, sh.reviewed, sh.res
	pr := res.Pull
	if reviewed && sh.unchecked != "" || !reviewed {
		s.carryAudits(ctx, r.id, pr.ID, pr.Number)
	}
	if in.session != 0 {
		s.stopWaits.wakeShip(in.session)
	}
	if !reviewed {
		return
	}
	_, _, text := s.shipWords(ctx, sh)
	if in.session != 0 && !in.ended {
		if _, err := s.queueMessage(ctx, in.session, text, fmt.Sprintf("shipped:%d", r.id), messageFrom{}, true); err != nil {
			s.log.WarnContext(ctx, "autopilot: tell a session its pull request opened", "round", r.id, "err", err)
		}
	}
}

// shippedText is what Waypoint tells the session, and the person, after it
// opened the pull request the session's ship would have: the pull request,
// what was done to it, and the summary the ship left, filled in.
func (s *Service) shippedText(key, label string, pr *PRDetail, armed, babysat, existing bool, summary string, notes []string) string {
	var b strings.Builder
	if existing {
		fmt.Fprintf(&b, "%s#%d for %s was already open when its adversarial review left nothing for you to do: %s.", pr.Repo, pr.Number, label, pr.URL)
	} else {
		fmt.Fprintf(&b, "Waypoint opened %s#%d for %s after its adversarial review left nothing for you to do: %s.", pr.Repo, pr.Number, label, pr.URL)
	}
	switch {
	case armed && babysat:
		b.WriteString(" It is armed to merge when CI and reviews are green, and Waypoint babysits it.")
	case armed:
		b.WriteString(" It is armed to merge when CI and reviews are green.")
	case babysat:
		b.WriteString(" Waypoint babysits it.")
	}
	if len(notes) > 0 {
		b.WriteString(" It " + strings.Join(notes, "; ") + ".")
	}
	if key != "" {
		b.WriteString(" The task is In Review; there is nothing more to run.")
	} else {
		b.WriteString(" There is nothing more to run.")
	}
	if t := strings.TrimSpace(summary); t != "" {
		what := cmp(key, pr.Title)
		t = strings.NewReplacer("{task}", what, "{pr}", strconv.Itoa(pr.Number), "{url}", pr.URL).Replace(t)
		b.WriteString("\n\nThe summary you left with your ship:\n" + t)
	}
	return b.String()
}

func (s *Service) quotaSkippedShippedText(key, label string, pr *PRDetail, retroKey string, armed, babysat, existing bool, summary string, notes []string) string {
	var b strings.Builder
	retroPart := ""
	if retroKey != "" {
		retroPart = " and queued retrospective review " + retroKey + " for after quota resets"
	}
	if existing {
		fmt.Fprintf(&b, "%s#%d for %s was already open when Waypoint skipped its pre-PR Claude fallback review for low quota%s: %s.", pr.Repo, pr.Number, label, retroPart, pr.URL)
	} else {
		fmt.Fprintf(&b, "Waypoint opened %s#%d for %s after skipping its pre-PR Claude fallback review for low quota%s: %s.", pr.Repo, pr.Number, label, retroPart, pr.URL)
	}
	switch {
	case armed && babysat:
		b.WriteString(" It is armed to merge when CI and reviews are green, and Waypoint babysits it.")
	case armed:
		b.WriteString(" It is armed to merge when CI and reviews are green.")
	case babysat:
		b.WriteString(" Waypoint babysits it.")
	}
	if len(notes) > 0 {
		b.WriteString(" It " + strings.Join(notes, "; ") + ".")
	}
	if key != "" {
		b.WriteString(" The task is In Review; there is nothing more to run.")
	} else {
		b.WriteString(" There is nothing more to run.")
	}
	if t := strings.TrimSpace(summary); t != "" {
		what := cmp(key, pr.Title)
		t = strings.NewReplacer("{task}", what, "{pr}", strconv.Itoa(pr.Number), "{url}", pr.URL).Replace(t)
		b.WriteString("\n\nThe summary you left with your ship:\n" + t)
	}
	return b.String()
}

// endRoundReviewed ends a round the server shipped for as reviewed: done,
// counted from its audit's findings, whatever it was (a running round whose
// session shipped and is checked; one that ended with nothing to do is
// already done).
func (s *Service) endRoundReviewed(ctx context.Context, r *roundRow, unchecked string, existing bool) error {
	if r.state == RoundDone {
		return s.write(ctx, SystemActor(), func(t *tx) error { return s.endShippedStep(ctx, t, r.id) })
	}
	found, fixed, rejected := 0, 0, 0
	opened := "Waypoint opened the pull request."
	if existing {
		opened = "The pull request was already open."
	}
	body := "The adversarial review left nothing for the session to do. " + opened
	var aid int64
	if id, err := s.effectiveRoundAuditID(ctx, s.db.R, r.id); err != nil {
		s.log.WarnContext(ctx, "read a round's effective audit", "round", r.id, "err", err)
	} else {
		aid = id
	}
	if aid != 0 {
		if a, err := s.auditRow(ctx, aid); err == nil && s.loadFindings(ctx, a) == nil {
			for _, f := range a.Findings {
				found++
				switch f.State {
				case "fixed":
					fixed++
				case "rejected", "dismissed":
					rejected++
				}
			}
			body = fmt.Sprintf("%s's audit #%d found %s: %d fixed, %d rejected. %s", cmp(a.Model, "another model"), a.ID, plural1(found, "finding"), fixed, rejected, opened)
		}
	}
	if unchecked != "" {
		body += " " + uncheckedLines(unchecked).EndReason
	}
	now := s.nowMS()
	return s.write(ctx, SystemActor(), func(t *tx) error {
		res, err := t.ExecContext(ctx, `UPDATE work_log SET state = 'done', body = ?, ended_at = coalesce(ended_at, ?), found = ?, fixed = ?, rejected = ?,
			read_state = ?, read_by = ?, read_at = ?, updated_at = ? WHERE id = ? AND state IN ('running', 'pending')`,
			body, now, found, fixed, rejected, readDone, readByRules, now, now, r.id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			s.emitWorkLog(ctx, t, r.issueID, r.id, RoundDone)
		}
		return s.endShippedStep(ctx, t, r.id)
	})
}

// endShippedStep ends the autopilot step carrying a round that has shipped
// (none: nothing to do).
func (s *Service) endShippedStep(ctx context.Context, t *tx, round int64) error {
	var session int64
	err := t.QueryRowContext(ctx, `SELECT session_id FROM autopilot_steps WHERE review_id = ? AND state IN (?, ?, ?) ORDER BY id DESC LIMIT 1`,
		round, StepDue, StepWaiting, StepStarting).Scan(&session)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.stopStep(ctx, t, session, "shipped", "Waypoint opened the pull request after the adversarial review")
}

// heldOwed names the task whose review before its pull request the round
// is, while that pull request is still to come from the step carrying it:
// the run is open, the task unresolved and no pull request linked ("": no
// such round). Turning autopilot off leaves such a step to finish: run the
// review, open the pull request without it, or say why it can't.
func heldOwed(ctx context.Context, q queryer, roundID int64) (string, error) {
	if roundID == 0 {
		return "", nil
	}
	var key string
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN i.id IS NOT NULL THEN p.key || '-' || i.number ELSE coalesce(`+roundBranchSQL("w")+`, '') END
		FROM work_log w
		LEFT JOIN agent_runs r ON r.id = w.run_id
		LEFT JOIN issues i ON i.id = w.issue_id
		LEFT JOIN projects p ON p.id = coalesce(i.project_id, w.project_id)
		WHERE w.id = ? AND w.before_pr != ''
		  AND ((w.issue_id IS NOT NULL AND w.run_id IS NOT NULL AND r.ended_at IS NULL AND i.resolved_at IS NULL
		        AND NOT EXISTS (SELECT 1 FROM external_links l WHERE l.issue_id = w.issue_id AND l.kind = 'pull'))
		       OR (w.issue_id IS NULL AND w.run_id IS NULL AND coalesce(json_extract(w.before_pr, '$.ship_done'), 0) = 0 AND coalesce(json_extract(w.before_pr, '$.quota_deferred'), 0) = 0
		        AND NOT EXISTS (SELECT 1 FROM pull_requests pr WHERE pr.repo = json_extract(w.before_pr, '$.repo') COLLATE NOCASE
		            AND pr.head_ref = `+roundBranchSQL("w")+` AND pr.state IN ('open', 'draft'))))`, roundID).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return key, err
}

// roundOwed names the task whose adversarial review round the step carries
// while turning autopilot off leaves it to run: one held before its pull
// request (heldOwed), or one asked for or running after it (roundLive).
// The switch is about the next task (WP-1007); WP-ADR94 left rounds after
// the pull request to it "for when one is missed", and from 2026-11-13 to
// 2026-11-15 the switch skipped nine of them (WP-1159, WP-ADR113).
func roundOwed(ctx context.Context, q queryer, roundID int64) (string, error) {
	if key, err := heldOwed(ctx, q, roundID); key != "" || err != nil {
		return key, err
	}
	return roundLive(ctx, q, roundID)
}

// roundLive names the task whose round it is while the round is still to
// run or running ("": it isn't, or there is no round).
func roundLive(ctx context.Context, q queryer, roundID int64) (string, error) {
	if roundID == 0 {
		return "", nil
	}
	var key string
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN i.id IS NOT NULL THEN p.key || '-' || i.number ELSE coalesce(`+roundBranchSQL("w")+`, '') END
		FROM work_log w LEFT JOIN issues i ON i.id = w.issue_id LEFT JOIN projects p ON p.id = coalesce(i.project_id, w.project_id)
		WHERE w.id = ? AND w.kind = 'review' AND w.state IN (?, ?)`, roundID, RoundPending, RoundRunning).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return key, err
}

// heldGoesOnNotice tells a person who turned autopilot off what it still
// finishes there, and how to stop that too. held says which rounds hold
// their pull request back (before it); for the others none waits on the round
// (the pull request is open already, or the task's run is over), and stopping one only drops its review (audit #883).
func heldGoesOnNotice(project string, keys []string, steps []int64, held []bool) string {
	head := fmt.Sprintf("Autopilot is off in %s and starts nothing more there. ", project)
	if len(keys) == 1 {
		if held[0] {
			return head + fmt.Sprintf("%s's adversarial review was asked for when it shipped, so it still runs; a pull request held for it opens after it (or without it, if it can't run). To stop it: `wp autopilot stop %d` (a held pull request then stays unopened).", keys[0], steps[0])
		}
		return head + fmt.Sprintf("%s's adversarial review was asked for when it shipped, so it still runs; no pull request waits on it. To stop it: `wp autopilot stop %d`.", keys[0], steps[0])
	}
	stops := make([]string, len(keys))
	var heldKeys []string
	for n, key := range keys {
		stops[n] = fmt.Sprintf("`wp autopilot stop %d` (%s)", steps[n], key)
		if held[n] {
			heldKeys = append(heldKeys, key)
		}
	}
	body := fmt.Sprintf("The adversarial reviews of %s were asked for when they shipped, so they still run.", strings.Join(keys, ", "))
	switch {
	case len(heldKeys) == 0:
		body += " No pull request waits on them."
	case len(heldKeys) == len(keys):
		body += " Pull requests held for them open after them (or without them, if they can't run); stopping one leaves its pull request unopened."
	default:
		body += fmt.Sprintf(" The pull requests of %s are held for theirs and open after them (or without them, if they can't run); stopping one of those leaves its pull request unopened. None waits on the others.", strings.Join(heldKeys, ", "))
	}
	return head + body + " To stop one: " + strings.Join(stops, ", ") + "."
}

// noRunnerSince is when a held review began going without a runner: since the
// runner dropped out, not since the round was written, or one blip would end
// a review that had been waiting its turn. A runner that is online but can't
// run autopilot won't fix itself, so that counts from the round.
func noRunnerSince(created int64, r *Runner) int64 {
	if r != nil && !r.Online && r.LastSeenAt != nil {
		return max(created, r.LastSeenAt.UnixMilli())
	}
	return created
}

// noAuditRunnerSince is noRunnerSince for CLI-polled sessions, which can use
// any audit-capable runner of the user rather than only the local machine's.
func (s *Service) noAuditRunnerSince(ctx context.Context, userID, created int64) int64 {
	var last sql.NullInt64
	if err := s.db.R.QueryRowContext(ctx, `SELECT MAX(last_seen_at) FROM runners WHERE owner_id = ? AND features LIKE ?`,
		userID, `%"`+FeatureAudit+`"%`).Scan(&last); err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.log.WarnContext(ctx, "autopilot: read audit runner last_seen_at", "user", userID, "err", err)
	}
	if last.Valid && last.Int64 > created {
		return last.Int64
	}
	return created
}

// roundHasFinishedAudit reports whether a review round already has a completed
// reviewer audit so CLI-polled sessions can deliver its findings even if the
// audit runner subsequently went offline.
func (s *Service) roundHasFinishedAudit(ctx context.Context, roundID int64) bool {
	if roundID == 0 {
		return false
	}
	num := strconv.FormatInt(roundID, 10)
	var exists bool
	if err := s.db.R.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM code_audits
		WHERE (request_key IN (?, ?, ?) OR request_key LIKE ?) AND status = ?
	)`, "review-round:"+num, "review-round:"+num+":sonnet", "review-round:"+num+":other", roundFamilyPrefix(roundID), AuditDone).Scan(&exists); err != nil {
		s.log.WarnContext(ctx, "autopilot: check finished audit for round", "round", roundID, "err", err)
	}
	return exists
}

// endHeldRunWith finishes the run and claim of a task whose pull request is
// out, as wp done does for one (the merge finishes the task itself), with
// optional extra writes in the same transaction.
func (s *Service) endHeldRunWith(ctx context.Context, actor *Actor, issueID int64, agent string, also func(t *tx) error) error {
	return s.write(ctx, actor, func(t *tx) error {
		if issueID != 0 {
			var open int
			if err := t.QueryRowContext(ctx, `SELECT count(*) FROM agent_runs WHERE issue_id = ? AND agent = ? AND ended_at IS NULL`, issueID, agent).Scan(&open); err != nil {
				return err
			}
			if open > 0 {
				if err := s.endRun(ctx, t, issueID, agent, "done", nil); err != nil {
					return err
				}
			}
			if _, err := t.ExecContext(ctx, `UPDATE issues SET claimed_by = '', claimed_until = NULL, claimed_at = NULL WHERE id = ? AND claimed_by = ?`, issueID, agent); err != nil {
				return err
			}
		}
		if also != nil {
			return also(t)
		}
		return nil
	})
}

// SessionReview is where a session's newest adversarial review has got to,
// so nobody has to guess whether a quiet session is waiting on one. A
// review that finished isn't shown.
type SessionReview struct {
	Task string `json:"task"`
	// Stage: queued, audit_queued, audit, starting, running, waiting (on the
	// screen, a runner, its turn), paused (on a usage/quota limit), failed,
	// skipped or interrupted.
	Stage  string    `json:"stage"`
	Label  string    `json:"label"`
	Detail string    `json:"detail,omitempty"`
	Since  time.Time `json:"since"`
	// Audit is the audit it waits for or used.
	Audit int64 `json:"audit,omitempty"`
}

// reviewStage says what a round is doing: state and reason are the round's,
// stepState, stepReason and stepDetail those of the step carrying it ("":
// none), alt why the round asked for a second audit (WP-820). An empty
// stage is one that isn't shown.
func reviewStage(state, reason, stepState, stepReason, stepDetail, auditJob, alt string) (stage, label, detail string) {
	switch state {
	case RoundRunning:
		return "running", "Reviewing", "The session is working through its adversarial review."
	case RoundFailed:
		return "failed", "Review failed", reason
	case RoundSkipped:
		return "skipped", "Review skipped", reason
	case RoundInterrupted:
		return "interrupted", "Review interrupted", reason
	case RoundPending:
	default:
		return "", "", ""
	}
	switch {
	case stepState == "":
		return "queued", "Review queued", "It starts once the session stops."
	case stepState == StepStarting:
		return "starting", "Review starting", "A runner is starting it in the session."
	case stepReason == WaitAudit && alt != "" && (auditJob == "" || auditJob == "queued"):
		return "audit_queued", "Audit queued", "Another model's audit is waiting for a free slot on the Waypoint runner: " + alt
	case stepReason == WaitAudit && alt != "":
		return "audit", "Another model auditing", "Another model is reading the change, after the first audit couldn't be used: " + alt
	case stepReason == WaitAudit && (auditJob == "" || auditJob == "queued"):
		return "audit_queued", "Audit queued", "Another model's audit is waiting for a free slot on the Waypoint runner."
	case stepReason == WaitAudit:
		return "audit", "Another model auditing", "Another model is reading the change. The session gets its findings when it's done."
	case stepState == StepDue:
		return "queued", "Review queued", "It starts within a minute or so."
	case stepState == StepWaiting && isQuotaPauseReason(stepReason):
		return "paused", "Review paused", stepDetail
	}
	return "waiting", "Review waiting", stepDetail
}

// sessionReviews fills in each session's newest review.
func (s *Service) sessionReviews(ctx context.Context, actor *Actor, list []*AgentSession) error {
	ids := make([]int64, len(list))
	byID := make(map[int64]*AgentSession, len(list))
	for n, x := range list {
		ids[n], byID[x.ID] = x.ID, x
	}
	now := s.nowMS()
	// #nosec G202 -- only ? placeholders and a fixed clause are joined in
	rows, err := s.db.R.QueryContext(ctx, `SELECT w.session_id,
			CASE WHEN i.id IS NOT NULL THEN p.key || '-' || i.number ELSE coalesce(`+roundBranchSQL("w")+`, '') END,
			w.state, w.reason, w.created_at,
			CASE WHEN w.state IN ('pending', 'running') THEN 0 ELSE coalesce(w.ended_at, w.updated_at) END, coalesce(`+againReviewerSQL+`, w.audit_id, 0),
			coalesce(st.state, ''), coalesce(st.reason, ''), coalesce(st.detail, ''), coalesce(aj.state, ''), w.audit_alt,
			CASE WHEN w.run_id IS NOT NULL
				THEN EXISTS (SELECT 1 FROM agent_runs later WHERE later.session_id = w.session_id AND later.id > w.run_id)
				ELSE EXISTS (SELECT 1 FROM agent_runs later WHERE later.session_id = w.session_id AND later.started_at > w.created_at) END
		FROM work_log w LEFT JOIN issues i ON i.id = w.issue_id LEFT JOIN projects p ON p.id = coalesce(i.project_id, w.project_id)
		LEFT JOIN autopilot_steps st ON st.review_id = w.id AND st.state IN ('due', 'waiting', 'starting')
		LEFT JOIN code_audits au ON au.id = coalesce(`+againReviewerSQL+`, w.audit_id) LEFT JOIN runner_jobs aj ON aj.id = au.job_id
		WHERE w.id IN (SELECT max(id) FROM work_log WHERE kind = 'review' AND session_id IN (`+placeholders(len(ids))+`) GROUP BY session_id) AND (i.id IS NULL OR `+draftsHidden(actor, "i")+`)`, int64Args(ids)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var sid, created, ended, audit int64
		var task, state, reason, stepState, stepReason, stepDetail, auditJob, alt string
		var later bool
		if err := rows.Scan(&sid, &task, &state, &reason, &created, &ended, &audit, &stepState, &stepReason, &stepDetail, &auditJob, &alt, &later); err != nil {
			return err
		}
		if ended > 0 && (later || now-ended > sessionReviewShown.Milliseconds()) {
			continue
		}
		stage, label, detail := reviewStage(state, reason, stepState, stepReason, stepDetail, auditJob, alt)
		if stage == "" {
			continue
		}
		since := created
		if ended > 0 {
			since = ended
		}
		byID[sid].Review = &SessionReview{Task: task, Stage: stage, Label: label, Detail: detail, Since: time.UnixMilli(since).UTC(), Audit: audit}
	}
	return rows.Err()
}

// liveStepRound is roundLive for the round the session's live step
// carries ("": none, or it has run).
func (s *Service) liveStepRound(ctx context.Context, q queryer, sessionID int64) (string, error) {
	var round int64
	err := q.QueryRowContext(ctx, `SELECT coalesce(review_id, 0) FROM autopilot_steps WHERE session_id = ? AND state IN (?, ?, ?) ORDER BY id DESC LIMIT 1`,
		sessionID, StepDue, StepWaiting, StepStarting).Scan(&round)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return roundLive(ctx, q, round)
}

// roundFacts says what a round's review did, from what was recorded: its
// audit (found how many, how many still undecided) and the check of the
// session's marks (agreed, disagrees, or didn't run). ran is whether any of
// it ran at all. The one place the texts of a round that ended short of a
// clean review get this from (WP-1370).
func (s *Service) roundFacts(ctx context.Context, r *roundRow) (facts string, ran bool) {
	round := r.id
	var parts []string
	var aid int64
	if id, err := s.effectiveRoundAuditID(ctx, s.db.R, round); err != nil {
		s.log.WarnContext(ctx, "read a round's effective audit", "round", round, "err", err)
	} else {
		aid = id
	}
	if aid != 0 {
		if a, err := s.auditRow(ctx, aid); err == nil && a.Status == AuditDone && s.loadFindings(ctx, a) == nil {
			ran = true
			todo := len(s.roundTodo(ctx, a))
			parts = append(parts, fmt.Sprintf("its audit found %s, %d undecided", plural1(len(a.Findings), "thing"), todo))
		}
	}
	if id, err := s.latestRoundCheckID(ctx, s.db.R, round); err == nil && id != 0 {
		if a, err := s.auditRow(ctx, id); err == nil {
			todo, todoErr := s.checkTodo(ctx, a)
			switch {
			case a.Status == AuditQueued || a.Status == AuditRunning:
				parts = append(parts, "the check of its marks hadn't finished")
			case a.Status != AuditDone:
				parts = append(parts, "the check of its marks didn't run ("+cmp(strings.TrimSuffix(strings.TrimSpace(a.Error), "."), a.Status)+")")
			case todoErr != nil:
				parts = append(parts, "the check of its marks couldn't be read")
			case len(todo) > 0:
				ran = true
				parts = append(parts, fmt.Sprintf("the check of its marks disagreed with %s", plural1(len(todo), "mark")))
			default:
				ran = true
				if fixedPost, _, ferr := s.fixedAfterCheck(ctx, s.db.R, round, aid, id, a.CreatedAt.UnixMilli()); ferr == nil && fixedPost {
					parts = append(parts, "the check of its marks disagreed and a post-check fix was never verified")
				} else {
					parts = append(parts, "the check of its marks agreed")
				}
			}
		}
	}
	if un := s.uncheckedOf(ctx, r, false); un != "" {
		parts = append(parts, un)
	}
	return strings.Join(parts, "; "), ran
}

// factsOfRound is roundFacts for a round by id ("": unknown or nothing recorded).
func (s *Service) factsOfRound(ctx context.Context, round int64) (facts string, ran bool) {
	r, err := roundByID(ctx, s.db.R, round)
	if err != nil || r == nil {
		return "", false
	}
	return s.roundFacts(ctx, r)
}

// loopRounds is the round and the rounds of its loop before it (the run's
// earlier rounds of the same change), oldest first.
func (s *Service) loopRounds(ctx context.Context, r *roundRow) []int64 {
	loop, err := s.againLoopOf(ctx, r.id, r.runID.Int64)
	if err != nil {
		s.log.WarnContext(ctx, "read a round's earlier rounds", "round", r.id, "err", err)
		return []int64{r.id}
	}
	if loop == nil {
		return []int64{r.id}
	}
	return append(slices.Clone(loop.earlier), r.id)
}

// auditLoopRounds returns loopRounds(ctx, r) unioned (oldest first) with any
// earlier restarted rounds from earlierFindingsRounds whose mark check failed
// (checkDidntRun != ""), so uncheckedOf and carryAudits never lose unverified
// marks from holdOnly restarts while againLoopOf still excludes restarted
// rounds from cap/index accounting (Audit #2825.4).
func (s *Service) auditLoopRounds(ctx context.Context, r *roundRow) []int64 {
	base := s.loopRounds(ctx, r)
	seen := make(map[int64]bool, len(base))
	for _, id := range base {
		seen[id] = true
	}
	var extra []int64
	if ef, _, _, _, err := s.earlierFindingsRounds(ctx, r.id, r.runID.Int64); err == nil && ef != nil {
		for _, id := range ef.earlier {
			if seen[id] {
				continue
			}
			if s.checkDidntRun(ctx, id) != "" {
				seen[id] = true
				extra = append(extra, id)
			}
		}
	}
	if len(extra) == 0 {
		return base
	}
	out := append(slices.Clone(base), extra...)
	slices.Sort(out)
	return out
}

// uncheckedOf says why marks of the round, or of an earlier round of its
// loop, stand unchecked ("": none do): the round's own check, or one of an
// earlier round that didn't run (own: the round's own check counts). One
// reason once, however many rounds share it.
func (s *Service) uncheckedOf(ctx context.Context, r *roundRow, own bool) string {
	var whys []string
	for _, id := range s.auditLoopRounds(ctx, r) {
		if id == r.id && !own {
			continue
		}
		if why := s.checkDidntRun(ctx, id); why != "" && !slices.Contains(whys, why) {
			whys = append(whys, why)
		}
	}
	return strings.Join(whys, "; and ")
}

// release lines: what every text of a ship that carries marks nobody checked
// says, from the one reason (uncheckedOf): the pull request's description, the
// session's message, the task's comment and the round's end.
type release struct{ Body, Session, EndReason, because string }

func uncheckedLines(unchecked string) release {
	return release{
		Body:      "Waypoint opened this: " + unchecked + ". The marks it didn't check go to the pull request's review gate.",
		Session:   "Waypoint: " + unchecked + ", so the marks you made stand unchecked and go to the pull request's review gate.",
		because:   unchecked,
		EndReason: "Its marks stand unchecked (" + unchecked + ") and go to the pull request's review gate.",
	}
}

// Comment is the task's comment on the move to In Review.
func (l release) Comment(url string, existing bool) string {
	if existing {
		return fmt.Sprintf("%s; %s was already open, so Waypoint moved the task on; the marks it didn't check go to the pull request's review gate, which still applies with CI.", l.because, url)
	}
	return fmt.Sprintf("%s, so Waypoint opened %s anyway; the marks it didn't check go to the pull request's review gate, which still applies with CI.", l.because, url)
}

// carryAudits makes the audits of a round the pull request's, so what they
// found and nobody decided holds its review gate (the gate reads the pull
// request's newest finished audit): the round's own and the check of its
// marks.
func (s *Service) carryAudits(ctx context.Context, round, prID int64, number int) {
	auditFor := func(roundID int64) int64 {
		aid, err := s.effectiveRoundAuditID(ctx, s.db.R, roundID)
		if err != nil {
			s.log.WarnContext(ctx, "read a round's effective audit to carry", "round", roundID, "err", err)
			return 0
		}
		return aid
	}
	if r, _ := roundByID(ctx, s.db.R, round); r != nil {
		for _, e := range s.auditLoopRounds(ctx, r) {
			if e == round || s.checkDidntRun(ctx, e) == "" {
				continue
			}
			if aid := auditFor(e); aid != 0 {
				if err := s.carryRoundAudit(ctx, aid, prID, true); err != nil {
					s.log.WarnContext(ctx, "carry an earlier round's audit to its pull request", "round", e, "audit", aid, "err", err)
				}
			}
		}
	}
	if aid := auditFor(round); aid != 0 {
		reopen := s.checkDidntRun(ctx, round) != ""
		if err := s.carryRoundAudit(ctx, aid, prID, reopen); err != nil {
			s.log.WarnContext(ctx, "carry a round's audit to its pull request", "round", round, "audit", aid, "err", err)
		}
	}
	checkIDs, err := s.allRoundCheckIDs(ctx, s.db.R, round, true)
	if err != nil {
		s.log.WarnContext(ctx, "list a round's checks to carry", "round", round, "err", err)
		return
	}
	for _, id := range checkIDs {
		err := s.write(ctx, SystemActor(), func(t *tx) error {
			res, err := t.ExecContext(ctx, `UPDATE code_audits SET purpose = '', pr_id = ?, pr_number = ? WHERE id = ? AND purpose = ?`, prID, number, id, AuditCheck)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				var projectID int64
				if err := t.QueryRowContext(ctx, `SELECT project_id FROM code_audits WHERE id = ?`, id).Scan(&projectID); err != nil {
					return err
				}
				t.emit(&Event{Kind: EvCodeAudit, ProjectID: projectID, Field: "pr", Data: map[string]any{"audit": id, "pr_id": prID}})
			}
			return nil
		})
		if err != nil {
			s.log.WarnContext(ctx, "carry a round's check to its pull request", "round", round, "audit", id, "err", err)
			continue
		}
		s.log.InfoContext(ctx, "round's check carried to its pull request", "round", round, "audit", id, "pr", prID)
	}
}

// uncheckedNote starts the note of a rejection nobody checked.
const uncheckedNote = "Rejected by the session, unchecked: "

// carryRoundAudit atomically hands a pre-PR review audit over to prID once
// (gated on purpose == AuditReview) and, when reopen is true, reopens its
// unchecked critical/high rejections in the same transaction so repeated
// wp ship calls on an already-open PR never wipe decisions made on the PR gate
// (Audit #2843.1).
func (s *Service) carryRoundAudit(ctx context.Context, id, prID int64, reopen bool) error {
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return err
	}
	var projectID int64
	if err := s.db.R.QueryRowContext(ctx, `SELECT project_id FROM code_audits WHERE id = ?`, id).Scan(&projectID); err != nil {
		return err
	}
	return s.write(ctx, SystemActor(), func(t *tx) error {
		res, err := t.ExecContext(ctx, `UPDATE code_audits SET purpose = '', pr_id = ?, pr_number = ? WHERE id = ? AND purpose = ?`, pr.ID, pr.Number, id, AuditReview)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return nil
		}
		if reopen {
			if err := s.reopenUnverifiedTx(ctx, t, id); err != nil {
				return err
			}
		}
		t.emit(&Event{Kind: EvCodeAudit, ProjectID: projectID, Field: "pr", Data: map[string]any{"audit": id, "pr_id": pr.ID}})
		return nil
	})
}

// reopenUnverified opens again the critical and high findings of an audit
// the session rejected and nothing checked, so they hold the pull request's
// merge until a person or its session decides them, and marks the medium and
// low ones as unchecked, to be listed (WP-1370).
func (s *Service) reopenUnverified(ctx context.Context, auditID int64) {
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		return s.reopenUnverifiedTx(ctx, t, auditID)
	})
	if err != nil {
		s.log.WarnContext(ctx, "reopen unchecked rejections", "audit", auditID, "err", err)
	}
}

func (s *Service) reopenUnverifiedTx(ctx context.Context, t *tx, auditID int64) error {
	// Find linked council sibling findings before reopening so sibling
	// audits (and OpenLLMs /feedback) stay consistent with canonical state.
	var linkedSibs []struct{ findingID, auditID int64 }
	srows, serr := t.QueryContext(ctx, `SELECT l.sibling_finding_id, l.sibling_audit_id
		FROM code_audit_findings cf
		JOIN code_audit_finding_links l ON l.canonical_finding_id = cf.id
		WHERE cf.audit_id = ? AND cf.state = 'rejected' AND cf.severity IN ('critical', 'high')`, auditID)
	if serr != nil {
		return serr
	}
	defer srows.Close()
	for srows.Next() {
		var x struct{ findingID, auditID int64 }
		if serr := srows.Scan(&x.findingID, &x.auditID); serr != nil {
			return serr
		}
		linkedSibs = append(linkedSibs, x)
	}
	if serr := srows.Err(); serr != nil {
		return serr
	}
	if serr := srows.Close(); serr != nil {
		return serr
	}
	res, err := t.ExecContext(ctx, `UPDATE code_audit_findings SET state = 'open',
		note = trim(? || note), decided_at = NULL,
		evidence = '', decided_model = '', decided_effort = '', decided_strength = ''
		WHERE audit_id = ? AND state = 'rejected' AND severity IN ('critical', 'high')`, uncheckedNote, auditID)
	if err != nil {
		return err
	}
	reopened, _ := res.RowsAffected()
	sibAudits := map[int64]bool{}
	for _, ls := range linkedSibs {
		if _, serr := t.ExecContext(ctx, `UPDATE code_audit_findings SET state = 'open',
			note = trim(? || note), decided_at = NULL,
			evidence = '', decided_model = '', decided_effort = '', decided_strength = ''
			WHERE id = ? AND state = 'rejected'`, uncheckedNote, ls.findingID); serr != nil {
			return serr
		}
		sibAudits[ls.auditID] = true
	}
	res, err = t.ExecContext(ctx, `UPDATE code_audit_findings SET note = trim(? || note)
		WHERE audit_id = ? AND state = 'rejected' AND severity IN ('medium', 'low') AND note NOT LIKE ?`, uncheckedNote, auditID, uncheckedNote+"%")
	if err != nil {
		return err
	}
	marked, _ := res.RowsAffected()
	if reopened+marked == 0 {
		return nil
	}
	if reopened > 0 && s.pipelines != nil {
		if err := s.syncAuditCheckRunMarks(ctx, t, auditID); err != nil {
			return err
		}
		for sibID := range sibAudits {
			if err := s.syncAuditCheckRunMarks(ctx, t, sibID); err != nil {
				return err
			}
		}
	}
	var projectID int64
	if err := t.QueryRowContext(ctx, `SELECT project_id FROM code_audits WHERE id = ?`, auditID).Scan(&projectID); err != nil {
		return err
	}
	t.emit(&Event{Kind: EvCodeAudit, ProjectID: projectID, Field: "marks", Data: map[string]any{"audit": auditID, "reopened": reopened}})
	return nil
}

// checkDidntRun says why a round's check of the session's marks gave no
// answer ("": it ran, or none was asked for): it failed, stopped at a limit,
// or was cancelled, by a person too, who is named when the audit says so.
// On a DB read error it fails closed rather than claiming the check ran.
func (s *Service) checkDidntRun(ctx context.Context, round int64) string {
	why, err := s.checkDidntRunErr(ctx, round)
	if err != nil {
		s.log.WarnContext(ctx, "read round's check status", "round", round, "err", err)
		if why != "" {
			return why
		}
		return "the check of the marks couldn't be read"
	}
	return why
}

// checkDidntRunErr is checkDidntRun with explicit error propagation so callers
// such as handOverRoundAudits can skip irreversible state transitions and retry
// on transient DB read errors.
func (s *Service) checkDidntRunErr(ctx context.Context, round int64) (string, error) {
	id, idErr := s.latestRoundCheckID(ctx, s.db.R, round)
	var why string
	var errAt int64
	if err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(json_extract(before_pr, '$.check_err'), ''), coalesce(json_extract(before_pr, '$.check_err_at'), 0)
		FROM work_log WHERE id = ? AND before_pr != '' AND json_valid(before_pr)`, round).Scan(&why, &errAt); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if idErr != nil {
		if why != "" {
			return "the check of the marks didn't run: couldn't be asked: " + strings.TrimSuffix(why, "."), idErr
		}
		return "", idErr
	}
	if id == 0 {
		if why == "" {
			return "", nil
		}
		return "the check of the marks didn't run: couldn't be asked: " + strings.TrimSuffix(why, "."), nil
	}
	if why != "" {
		var created int64
		if err := s.db.R.QueryRowContext(ctx, `SELECT created_at FROM code_audits WHERE id = ?`, id).Scan(&created); err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return "", err
			}
		} else if errAt == 0 || errAt >= created {
			return "the check of the marks didn't run: couldn't be asked: " + strings.TrimSuffix(why, "."), nil
		}
	}
	a, err := s.auditRow(ctx, id)
	if err != nil {
		return "", err
	}
	if a.Status == AuditQueued || a.Status == AuditRunning || a.Status == AuditDone {
		return "", nil
	}
	aWhy := strings.TrimSuffix(strings.TrimSpace(a.Error), ".")
	return "the check of the marks didn't run: " + cmp(aWhy, a.Status), nil
}

// openPROfBranch is the open pull request from a round's branch (0: none).
func (s *Service) openPROfBranch(ctx context.Context, bp *beforePR) int64 {
	id, err := s.openPROfBranchErr(ctx, bp)
	if err != nil {
		s.log.WarnContext(ctx, "read the pull request open from a branch", "repo", bp.Repo, "branch", bp.Branch, "err", err)
	}
	return id
}

// openPROfBranchErr is openPROfBranch for a caller that must not read a
// failed read as "none open" (0, nil: none).
func (s *Service) openPROfBranchErr(ctx context.Context, bp *beforePR) (int64, error) {
	var id int64
	err := s.db.R.QueryRowContext(ctx, `SELECT id FROM pull_requests WHERE repo = ? COLLATE NOCASE AND head_ref = ? AND state IN ('open', 'draft') AND (head_repo = '' OR head_repo = repo COLLATE NOCASE) ORDER BY id DESC LIMIT 1`, bp.Repo, bp.Branch).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// pullTaskKeys are the keys of the tasks a pull request is linked to,
// whoever may see them: what decides whether it is the task's to arm. A
// link counts by the pull request's address (a task linked by wp ship or by
// hand) or as the forge's own pull link.
func (s *Service) pullTaskKeys(ctx context.Context, repo string, number int) ([]string, error) {
	return s.pullTaskKeysForURL(ctx, repo, number, "")
}

func (s *Service) pullTaskKeysForURL(ctx context.Context, repo string, number int, url string) ([]string, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT p.key || '-' || i.number FROM external_links el
		JOIN issues i ON i.id = el.issue_id JOIN projects p ON p.id = i.project_id
		WHERE (el.kind = 'pull' AND el.repo = ? COLLATE NOCASE AND el.number = ?)
		   OR el.url IN (SELECT pr.url FROM pull_requests pr WHERE pr.repo = ? COLLATE NOCASE AND pr.number = ?)
		   OR (? != '' AND el.url = ?)
		ORDER BY 1`, repo, number, repo, number, url, url)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

// branchMovedSinceReview says whether the forge's branch is at another
// commit than the one the round's review read: its audit's ToSHA when it
// reported one, else the commit the round was shipped at. A round with
// neither, or a forge that can't read branches, is not asked. A forge that
// can't say where the branch is leaves the answer unknown, and that is an
// error: shipRound's caller tries again (shipTried), and nothing opens
// meanwhile.
// branchTip queries the forge for the current HEAD SHA of bp.Branch ("" when
// the repository isn't configured under bp.Project).
func (s *Service) branchTip(ctx context.Context, actor *Actor, bp *beforePR) (string, error) {
	cl, ok := s.Forges.(ForgeKitReader)
	if !ok {
		return "", fmt.Errorf("this forge client can't say where %s is, so Waypoint didn't open its pull request after a review", bp.Branch)
	}
	repos, err := s.ListProjectRepos(ctx, actor, bp.Project)
	if err != nil {
		return "", err
	}
	i := slices.IndexFunc(repos, func(pr ProjectRepo) bool { return strings.EqualFold(pr.Repo, bp.Repo) })
	if i < 0 {
		return "", nil
	}
	f, err := s.forgeByID(ctx, repos[i].ForgeID)
	if err != nil {
		return "", err
	}
	fctx, cancel := context.WithTimeout(forgePatient(ctx), openPRBudget)
	defer cancel()
	tip, err := cl.BranchHead(fctx, f, bp.Repo, bp.Branch)
	if errors.Is(err, ErrNotFound) {
		return "", fmt.Errorf("%s isn't on the forge any more, so Waypoint didn't open its pull request: %w", bp.Branch, err)
	}
	if err != nil || tip == "" {
		return "", fmt.Errorf("the forge couldn't say the tip of %s, so Waypoint didn't open its pull request: %v", bp.Branch, cmp(errString(err), "no commit"))
	}
	return tip, nil
}

func (s *Service) branchMovedSinceReview(ctx context.Context, actor *Actor, r *roundRow, bp *beforePR) (bool, string, error) {
	read := s.reviewedHead(ctx, r, bp)
	if read == "" {
		return false, "", fmt.Errorf("waypoint can't tell which commit %s's review read, so it didn't open a pull request for %s", r.key, bp.Branch)
	}
	tip, err := s.branchTip(ctx, actor, bp)
	if err != nil || tip == "" {
		return false, "", err
	}
	return !strings.EqualFold(tip, read), tip, nil
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// heldCarries says a round's held ship leaves the round waiting on something
// that has a deadline (decideRound's wait or tell): then nothing is lost by
// not trying again until that changes.
func (s *Service) heldCarries(ctx context.Context, round int64) bool {
	in, err := s.roundInOf(ctx, round)
	if err != nil {
		return false
	}
	switch out := decideRound(in); out.Do {
	case doWait, doTell:
		return true
	}
	return false
}

// heldOutcome is what a ship held at the pull request's opening comes to
// (WP-1370). It is a success only when the round now waits on something with
// a deadline (decideRound: a wait or a tell): another review round was
// scheduled (the round is superseded and waits on it), the check of the marks
// started, or the marks wait on the session. Any other hold, of a round that
// was reviewed or not, is a failed try with its text as the error, so the
// back-off, the give-up and the person's notice apply: nothing logs and
// returns nil.
func (s *Service) heldOutcome(ctx context.Context, round int64, reviewed bool, held string) error {
	if reviewed && s.heldCarries(ctx, round) {
		s.log.Info("autopilot: a reviewed ship was held, and the round waits", "round", round, "held", clipText(held, 200))
		return nil
	}
	return errors.New(held)
}
