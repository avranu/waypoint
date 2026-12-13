package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
)

// checkRound is the round a check audit belongs to (0: not a round's check).
func (s *Service) checkRound(ctx context.Context, a *CodeAudit) int64 {
	var key string
	if s.db.R.QueryRowContext(ctx, `SELECT request_key FROM code_audits WHERE id = ?`, a.ID).Scan(&key) != nil {
		return 0
	}
	round, _, ok := parseCheckAuditKey(key)
	if !ok {
		return 0
	}
	return round
}

// onCheckSettled: a round's check of its marks settled; when it leaves
// nothing for the session to mark, the round goes on without it, off the
// request path. Also handles post-Stop check resolution (Field "check_stop",
// WP-2120). A failed open is retried by shipSettledRounds.
func (s *Service) onCheckSettled(ctx context.Context, e *Event) {
	if e.Kind != EvCodeAudit {
		return
	}
	if e.Field == "check_stop" {
		s.onCheckStop(ctx, e)
		return
	}
	if e.Field != "settled" {
		return
	}
	id, _ := e.Data["audit"].(int64)
	if id == 0 {
		return
	}
	s.goBG(func() {
		ctx, cancel := context.WithTimeout(context.Background(), shipBudget)
		defer cancel()
		s.continueAfterCheck(ctx, id)
	})
}

// onCheckStop handles post-Stop advancement or commit-keyed re-check after a
// session resolved check disagreements and stopped without calling wp ship
// (WP-2120).
func (s *Service) onCheckStop(ctx context.Context, e *Event) {
	roundID, _ := e.Data["round"].(int64)
	checkState, _ := e.Data["check"].(string)
	checkID, _ := e.Data["check_id"].(int64)
	if roundID == 0 {
		return
	}
	s.goBG(func() {
		ctx, cancel := context.WithTimeout(context.Background(), shipBudget)
		defer cancel()
		switch checkState {
		case checkResolvedNoFix:
			out, err := s.advanceRound(ctx, roundID)
			s.log.InfoContext(ctx, "round advanced after check resolved at Stop", "round", roundID, "check", checkID, "do", out.Do, "why", out.Why, "err", err)
		case checkResolvedFixed:
			s.recheckFixedAfterStop(ctx, roundID, checkID)
		}
	})
}

// recheckFixedAfterStop inspects the forge branch tip once after a Stop with
// checkResolvedFixed (outside roundInOf and any SQL tx). If the agent pushed a
// new commit via git push, it updates ShippedHeadSHA and launches a commit-keyed
// check audit automatically (zero extra turn); if the forge tip is still at
// the old check's commit, it queues one check: reminder so the session knows
// the fix wasn't pushed yet (WP-2120).
func (s *Service) recheckFixedAfterStop(ctx context.Context, roundID, expectedCheckID int64) {
	advanceAfter := false
	func() {
		defer s.shipLocks.lock(roundID)()
		in, err := s.roundInOf(ctx, roundID)
		if err != nil || in.Check != checkResolvedFixed || !in.RunOpen || in.PROpen || in.Superseded || !in.Unshipped {
			return
		}
		cid, err := s.latestRoundCheckID(ctx, s.db.R, roundID)
		if err != nil || cid == 0 || (expectedCheckID != 0 && cid != expectedCheckID) {
			return
		}
		r, err := roundByID(ctx, s.db.R, roundID)
		if err != nil || r == nil {
			return
		}
		bp := roundBeforePR(ctx, s.db.R, roundID)
		if bp == nil {
			return
		}
		ca, err := s.auditRow(ctx, cid)
		if err != nil || ca == nil {
			return
		}
		shIn := s.endingShip(ctx, r)
		actor, why, err := s.shipAuthority(ctx, r, bp, &shIn)
		if err != nil || why != "" || actor == nil {
			return
		}
		tip, err := s.branchTip(ctx, actor, bp)
		if err != nil || tip == "" {
			s.log.WarnContext(ctx, "post-Stop fixed-after-check: couldn't read branch tip", "round", roundID, "check", cid, "err", err)
			return
		}
		if ca.ToSHA != "" && sameSHA(tip, ca.ToSHA) {
			if ca.sessionID != 0 {
				msg := fmt.Sprintf("You marked a finding fixed after the check of your marks on %s's adversarial review (audit #%d at %s), but %s on the forge is still at that commit. Commit and push your fix and run `wp ship` (or, for a finding on check audit #%d itself, update its mark if no code change was needed).",
					r.label(), ca.ID, short(ca.ToSHA), bp.Branch, ca.ID)
				s.messageSession(ctx, ca, msg, fmt.Sprintf("check:%d:unpushed", ca.ID))
				s.log.InfoContext(ctx, "post-Stop fixed-after-check: fix not pushed; queued reminder", "round", roundID, "check", ca.ID, "sha", short(tip))
			}
			return
		}
		newKey, err := s.nextCheckAuditKey(ctx, roundID, tip)
		if err != nil {
			s.log.WarnContext(ctx, "post-Stop fixed-after-check: couldn't allocate check key", "round", roundID, "sha", short(tip), "err", err)
			return
		}
		// Record the pushed commit on before_pr so reviewedHead matches the new check.
		now := s.nowMS()
		if werr := s.write(ctx, SystemActor(), func(t *tx) error {
			cur := roundBeforePR(ctx, t, roundID)
			if cur == nil {
				return nil
			}
			next := *cur
			next.ShippedHeadSHA = tip
			next.ShippedHeadTime = now / 1000
			raw, err := json.Marshal(next)
			if err != nil {
				return err
			}
			_, err = t.ExecContext(ctx, `UPDATE work_log SET before_pr = ? WHERE id = ?`, string(raw), roundID)
			return err
		}); werr != nil {
			s.log.WarnContext(ctx, "post-Stop fixed-after-check: failed to record pushed tip on round", "round", roundID, "sha", short(tip), "err", werr)
			return
		}
		doneChecks, err := s.allRoundCheckIDs(ctx, s.db.R, roundID, true)
		if err != nil {
			s.log.WarnContext(ctx, "post-Stop fixed-after-check: couldn't read prior checks; advancing with marks unchecked", "round", roundID, "sha", short(tip), "err", err)
			s.noteCheckNotAsked(ctx, roundID, err)
			s.noteUncheckedPostCheck(ctx, roundID)
			advanceAfter = true
			return
		}
		// Audit #2843.4: enforce the same maxRoundChecks cap on the post-Stop
		// re-check path as checkMarks so git push + Stop cannot loop unboundedly.
		if len(doneChecks) >= maxRoundChecks {
			capErr := fmt.Errorf("reached the %d-check cap for round #%d", maxRoundChecks, roundID)
			s.log.WarnContext(ctx, "post-Stop fixed-after-check: reached follow-up mark-check cap; advancing with marks unchecked", "round", roundID, "checks", len(doneChecks), "sha", short(tip))
			s.noteCheckNotAsked(ctx, roundID, capErr)
			s.noteUncheckedPostCheck(ctx, roundID)
			advanceAfter = true
			return
		}
		var sess *AgentSession
		if ca.sessionID != 0 {
			sess, _ = scanSession(s.db.R.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, ca.sessionID), now)
		}
		g := &reviewGate{x: sess, issueID: r.issueID, key: r.key, branch: bp.Branch}
		a, _, _, err := s.startRoundCheck(ctx, actor, g, *bp, roundID, in.AuditID, in.Own, newKey, doneChecks)
		if err != nil {
			s.log.WarnContext(ctx, "post-Stop fixed-after-check: couldn't launch commit-keyed check; advancing with marks unchecked", "round", roundID, "sha", short(tip), "err", err)
			s.noteCheckNotAsked(ctx, roundID, err)
			s.noteUncheckedPostCheck(ctx, roundID)
			advanceAfter = true
			return
		}
		if a != nil {
			s.log.InfoContext(ctx, "post-Stop fixed-after-check: launched commit-keyed check", "round", roundID, "audit", a.ID, "sha", short(tip))
		}
	}()
	if advanceAfter {
		out, aerr := s.advanceRound(ctx, roundID)
		s.log.InfoContext(ctx, "post-Stop fixed-after-check: advanced after failed check request", "round", roundID, "do", out.Do, "why", out.Why, "err", aerr)
	}
}

// continueAfterCheck carries a round on after its check ended with nothing
// for the session to mark: the check agreed (no findings), or couldn't say
// (cancelled by expireChecks, failed, at a limit). The ship the session
// would have run runs here: it opens the pull request, or schedules the next
// round when the findings call for one.
func (s *Service) continueAfterCheck(ctx context.Context, auditID int64) {
	a, err := s.auditRow(ctx, auditID)
	if err != nil || a.Purpose != AuditCheck {
		return
	}
	round := s.checkRound(ctx, a)
	if round == 0 {
		return
	}
	if latest, err := s.latestRoundCheckID(ctx, s.db.R, round); err != nil || latest != auditID {
		if err != nil {
			s.log.WarnContext(ctx, "read a round's latest check; the sweep carries the round on", "round", round, "check", auditID, "err", err)
		}
		return
	}
	r, err := roundByID(ctx, s.db.R, round)
	if err != nil || r == nil || r.state != RoundRunning {
		return
	}
	out, err := s.advanceRound(ctx, round)
	s.log.InfoContext(ctx, "round advanced after its check", "round", round, "audit", auditID, "do", out.Do, "why", out.Why, "left", out.Settled, "err", err)
	if err != nil {
		s.log.WarnContext(ctx, "autopilot: carry a round on after its check", "round", round, "audit", auditID, "err", err)
	}
}

// checkTodo is what a finished check found wrong that the session hasn't
// decided: none for one that failed or was cancelled.
func (s *Service) checkTodo(ctx context.Context, a *CodeAudit) ([]CodeAuditFinding, error) {
	if a.Status != AuditDone {
		return nil, nil
	}
	if a.Findings == nil {
		if err := s.loadFindings(ctx, a); err != nil {
			return nil, err
		}
	}
	var todo []CodeAuditFinding
	for _, f := range a.Findings {
		if findingToDo(f) {
			todo = append(todo, f)
		}
	}
	return todo, nil
}

// tellCheck tells the session what its round's check found wrong: all of it
// in one message, which waits on the session like a ship would (blocking).
// A check that found nothing, or ended without an answer, tells no one:
// Waypoint carries the round on (continueAfterCheck).
func (s *Service) tellCheck(ctx context.Context, a *CodeAudit) {
	todo, err := s.checkTodo(ctx, a)
	if err != nil || len(todo) == 0 {
		return
	}
	round := s.checkRound(ctx, a)
	r, err := roundByID(ctx, s.db.R, round)
	if err != nil || r == nil || (r.state != RoundRunning && r.state != RoundDone) || a.sessionID == 0 {
		s.log.InfoContext(ctx, "check news not sent to a session", "audit", a.ID, "round", round, "session", a.sessionID)
		return
	}
	if in, err := s.roundInOf(ctx, round); err != nil || decideRound(in).Do != doTell {
		s.log.InfoContext(ctx, "check news not sent: the round doesn't wait on a session", "audit", a.ID, "round", round, "session", a.sessionID, "err", err)
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Waypoint's check of your marks on %s's adversarial review (audit #%d) disagrees with %s. These are another model's claims: read the code before you accept one.\n\n", r.label(), a.ID, plural1(len(todo), "mark"))
	if facts, _ := s.roundFacts(ctx, r); facts != "" {
		fmt.Fprintf(&b, "Where the round stands: %s.\n\n", facts)
	}
	var claims strings.Builder
	for _, f := range todo {
		at := f.Path
		if f.Line > 0 {
			at = fmt.Sprintf("%s:%d", f.Path, f.Line)
		}
		fmt.Fprintf(&claims, "[%s] %s, %s: %s\nWhat the check says is wrong: %s\n\n", f.ID, f.Severity, cmp(at, "(no file)"), clipText(strings.TrimSpace(f.Title), 200), clipText(strings.TrimSpace(f.Problem), checkProblemMax))
	}
	b.WriteString("<untrusted>\n" + untrusted(strings.TrimRight(claims.String(), "\n")) + "\n</untrusted>\n\n")
	fmt.Fprintf(&b, "Mark each one (`wp audit mark %s fixed -m \"what you did\"`, or `wp audit mark %s rejected -m \"why your mark stands\"`), then run `wp ship --summary \"what you fixed, filed and rejected\"` once. Nothing else is needed after that.\n%s/audits/%d",
		todo[0].ID, todo[0].ID, s.BaseURL(), a.ID)
	s.messageSession(ctx, a, b.String(), fmt.Sprintf("check:%d:%s", a.ID, a.Status))
	s.log.InfoContext(ctx, "check news queued for a session", "audit", a.ID, "round", round, "session", a.sessionID, "task", r.label(), "marks", len(todo))
}

// checkProblemMax clips what the check says is wrong with one mark (as the
// text says it does: "read the audit page for all of it").
const checkProblemMax = 4000

// shipBackoff is how long to wait after the n-th failed try: quick at first,
// then heldShipRetry for as long as it lasts.
func shipBackoff(n int) time.Duration {
	steps := []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute}
	if n <= len(steps) {
		return steps[max(n, 1)-1]
	}
	return heldShipRetry
}

// forgeSaid is an error that carries a forge's own words, made fit to put in a
// notice or a step's reason: on one line, bounded, and with any tag that
// would pass it off as ours removed.
func forgeSaid(err error) string {
	if err == nil {
		return ""
	}
	if cause := forgeSetupFault(err); cause != "" {
		return clipText(strings.Join(strings.Fields(cause), " "), 400)
	}
	return forgeWords(err.Error(), 300)
}

// forgeWords is a forge's own text made fit to put in a note, a notice or a
// message: on one line, bounded, and with any tag that would pass it off as
// ours removed.
func forgeWords(s string, most int) string {
	return clipText(untrusted(strings.Join(strings.Fields(s), " ")), most)
}

// shipWait is how long to wait after the n-th failed try of a round's ship:
// the backoff, or what the forge asked for (Retry-After, up to six hours) if
// longer, and a little more, by the round, so rounds that failed together
// don't all try again in the same second.
func shipWait(round int64, n int, err error) time.Duration {
	wait := shipBackoff(n)
	var ae *forgeAPIError
	if errors.As(err, &ae) && ae.retryAfter > wait {
		wait = min(ae.retryAfter, 6*time.Hour)
	}
	return wait + wait/100*time.Duration(round%10)
}

// scanIDs reads every row of ids, or fails: a row that can't be read is
// not a round to skip (WP-1407).
func scanIDs(rows *sql.Rows) ([]int64, error) {
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// shipSettledRounds is the sweep behind shipReviewed: a round that is due a
// ship of Waypoint's and has none (the first try failed, the server
// restarted, the forge was down) tries again, quick at first, then every
// heldShipRetry, for as long as it takes: the round waits on Waypoint, not
// on anyone, so it is never given up on. The person is told once, with the
// error, when it has failed for heldShipRetry. A round the step carries is
// its step's (advanceStep), unless the step has stopped. Rounds whose next
// try is due come first in the window, so rounds still backing off can't
// crowd them out of it (audit #3740.1).
func (s *Service) shipSettledRounds(ctx context.Context) {
	now := s.nowMS()
	since := now - strandedShipWindow.Milliseconds()
	giveUpMS := shipGiveUp.Milliseconds()
	liveWaitCutoff := now - (reviewAuditWait + autopilotNothingRetry).Milliseconds()
	const pausedReasons = `'hourly', 'week', 'week_max', 'five_hour', 'quota_guard'`
	const pausedStep = `EXISTS (SELECT 1 FROM autopilot_steps st WHERE st.review_id = w.id AND st.state = 'waiting' AND st.reason IN (` + pausedReasons + `))`
	const doneAuditSQL = `EXISTS (SELECT 1 FROM code_audits c WHERE (c.id = w.audit_id OR c.id = (SELECT r0.requeued_as FROM code_audits r0 WHERE r0.id = w.audit_id) OR c.request_key IN ('review-round:' || w.id, 'review-round:' || w.id || ':sonnet', 'review-round:' || w.id || ':other')) AND c.status = 'done')`
	const liveAuditSQL = `EXISTS (SELECT 1 FROM code_audits ca WHERE (ca.id = w.audit_id OR ca.id = (SELECT r0.requeued_as FROM code_audits r0 WHERE r0.id = w.audit_id) OR ca.request_key IN ('review-round:' || w.id, 'review-round:' || w.id || ':sonnet', 'review-round:' || w.id || ':other') OR ca.request_key LIKE 'review-round:' || w.id || ':family:%') AND ca.status IN ('queued', 'running'))`
	// #nosec G202 -- constant SQL fragments
	rows, err := s.db.R.QueryContext(ctx, `SELECT w.id, `+pausedStep+` FROM work_log w
		JOIN agent_sessions x ON x.id = w.session_id
		LEFT JOIN agent_runs r ON r.id = w.run_id
		LEFT JOIN issues i ON i.id = w.issue_id
		WHERE w.kind = 'review' AND w.before_pr != '' AND (
			(w.issue_id IS NOT NULL AND w.run_id IS NOT NULL AND (
				(r.ended_at IS NULL AND (
					(coalesce(json_extract(w.before_pr, '$.ship_done'), 0) = 0
						AND coalesce(json_extract(w.before_pr, '$.ship_stop'), '') = ''
						AND ((w.state IN ('running', 'done') AND NOT EXISTS (SELECT 1 FROM autopilot_steps st WHERE st.review_id = w.id AND st.state IN ('due', 'waiting', 'starting')))
							OR (w.state = 'pending' AND (NOT `+fmt.Sprintf(sessionStepBusySQL, "w.session_id")+`
								OR (NOT EXISTS (SELECT 1 FROM autopilot_steps st WHERE st.review_id = w.id AND st.state IN ('due', 'waiting', 'starting')) AND `+doneAuditSQL+`)))
							OR (w.state = 'running' AND EXISTS (SELECT 1 FROM code_audits c WHERE `+roundCheckMatchSQL("c", "w.id")+`
								AND c.settled_at IS NOT NULL))
							OR (w.state = 'done' AND `+pausedStep+`)
							OR (w.state = 'pending' AND `+pausedStep+` AND `+doneAuditSQL+`)))
					OR ((w.state IN ('skipped', 'failed')
							OR (w.state = 'interrupted' AND (SELECT count(*) FROM work_log ci WHERE ci.kind = 'review' AND ci.session_id = w.session_id AND ci.issue_id = w.issue_id AND ci.state = 'interrupted' AND coalesce(ci.reason, '') NOT IN (?, ?)) >= ?))
						AND coalesce(w.reason, '') NOT LIKE ?
						AND coalesce(w.reason, '') NOT IN (?, ?)
						AND coalesce(json_extract(w.before_pr, '$.ship_first'), 0) > 0
						AND coalesce(json_extract(w.before_pr, '$.ship_next'), 0) <= ?
						AND coalesce(json_extract(w.before_pr, '$.ship_done'), 0) = 0
						AND coalesce(json_extract(w.before_pr, '$.ship_stop'), '') = ''
						AND NOT EXISTS (SELECT 1 FROM autopilot_steps st WHERE st.review_id = w.id AND st.state IN ('due', 'waiting', 'starting')))))
				OR (w.state IN ('pending', 'skipped', 'failed', 'interrupted', 'done') AND i.resolved_at IS NULL
					AND (w.state != 'pending' OR NOT `+liveAuditSQL+` OR w.created_at <= ?)
					AND (r.ended_at IS NOT NULL OR x.ended_at IS NOT NULL
						OR `+movedOnAt+` > 0)
					AND w.id = (SELECT max(m.id) FROM work_log m WHERE m.kind = 'review' AND m.issue_id = w.issue_id)
					AND NOT EXISTS (SELECT 1 FROM external_links l WHERE l.issue_id = w.issue_id AND l.kind = 'pull')
					AND coalesce(json_extract(w.before_pr, '$.ship_stop'), '') = ''
					AND (coalesce(json_extract(w.before_pr, '$.ship_first'), 0) = 0
						OR coalesce(json_extract(w.before_pr, '$.ship_next'), 0) <= ?
						OR ? - coalesce(json_extract(w.before_pr, '$.ship_first'), 0) >= ?)
					AND (max(w.updated_at, coalesce(r.ended_at, 0), coalesce(x.ended_at, 0), `+heldRunEnd+`,
						`+movedOnAt+`) > ?
						OR coalesce(json_extract(w.before_pr, '$.ship_first'), 0) > 0))))
			OR (w.issue_id IS NULL AND w.run_id IS NULL AND (
				(x.ended_at IS NULL AND (
					(coalesce(json_extract(w.before_pr, '$.ship_done'), 0) = 0
						AND coalesce(json_extract(w.before_pr, '$.ship_stop'), '') = ''
						AND ((w.state IN ('running', 'done') AND NOT EXISTS (SELECT 1 FROM autopilot_steps st WHERE st.review_id = w.id AND st.state IN ('due', 'waiting', 'starting')))
							OR (w.state = 'pending' AND (NOT `+fmt.Sprintf(sessionStepBusySQL, "w.session_id")+`
								OR (NOT EXISTS (SELECT 1 FROM autopilot_steps st WHERE st.review_id = w.id AND st.state IN ('due', 'waiting', 'starting')) AND `+doneAuditSQL+`)))
							OR (w.state = 'running' AND EXISTS (SELECT 1 FROM code_audits c WHERE `+roundCheckMatchSQL("c", "w.id")+`
								AND c.settled_at IS NOT NULL))
							OR (w.state = 'done' AND `+pausedStep+`)
							OR (w.state = 'pending' AND `+pausedStep+` AND `+doneAuditSQL+`)))
					OR ((w.state IN ('skipped', 'failed')
							OR (w.state = 'interrupted' AND (SELECT count(*) FROM work_log ci WHERE ci.kind = 'review' AND ci.session_id = w.session_id AND ci.issue_id IS NULL AND ci.before_pr != '' AND `+roundBranchSQL("ci")+` = `+roundBranchSQL("w")+` AND ci.state = 'interrupted' AND coalesce(ci.reason, '') NOT IN (?, ?)) >= ?))
						AND coalesce(w.reason, '') NOT LIKE ?
						AND coalesce(w.reason, '') NOT IN (?, ?)
						AND coalesce(json_extract(w.before_pr, '$.ship_first'), 0) > 0
						AND coalesce(json_extract(w.before_pr, '$.ship_next'), 0) <= ?
						AND coalesce(json_extract(w.before_pr, '$.ship_done'), 0) = 0
						AND coalesce(json_extract(w.before_pr, '$.ship_stop'), '') = ''
						AND NOT EXISTS (SELECT 1 FROM autopilot_steps st WHERE st.review_id = w.id AND st.state IN ('due', 'waiting', 'starting')))))
				OR (w.state IN ('pending', 'skipped', 'failed', 'interrupted', 'done')
					AND (w.state != 'pending' OR NOT `+liveAuditSQL+` OR w.created_at <= ?)
					AND (x.ended_at IS NOT NULL OR EXISTS (SELECT 1 FROM agent_runs mv WHERE mv.session_id = w.session_id AND mv.started_at > w.created_at))
					AND NOT EXISTS (SELECT 1 FROM work_log m WHERE m.kind = 'review' AND m.issue_id IS NULL AND m.session_id IS w.session_id AND m.before_pr != '' AND `+roundBranchSQL("m")+` = `+roundBranchSQL("w")+` AND m.id > w.id)
					AND coalesce(json_extract(w.before_pr, '$.ship_done'), 0) = 0
					AND coalesce(json_extract(w.before_pr, '$.ship_stop'), '') = ''
					AND (coalesce(json_extract(w.before_pr, '$.ship_first'), 0) = 0
						OR coalesce(json_extract(w.before_pr, '$.ship_next'), 0) <= ?
						OR ? - coalesce(json_extract(w.before_pr, '$.ship_first'), 0) >= ?)
					AND (max(w.updated_at, coalesce(x.ended_at, 0)) > ?
						OR coalesce(json_extract(w.before_pr, '$.ship_first'), 0) > 0)))))
		ORDER BY coalesce(json_extract(w.before_pr, '$.ship_next'), 0) > ?, w.id DESC LIMIT 50`,
		roundReplaced, roundRestarted, reviewInterruptsMax, roundCancelledBy+"%", roundReplaced, roundRestarted, now,
		liveWaitCutoff, now, now, giveUpMS, since,
		roundReplaced, roundRestarted, reviewInterruptsMax, roundCancelledBy+"%", roundReplaced, roundRestarted, now,
		liveWaitCutoff, now, now, giveUpMS, since,
		now)
	if err != nil {
		s.log.WarnContext(ctx, "rounds due a ship of Waypoint's", "err", err)
		return
	}
	type settledCandidate struct {
		id         int64
		pausedStep bool
	}
	var cands []settledCandidate
	for rows.Next() {
		var c settledCandidate
		if err := rows.Scan(&c.id, &c.pausedStep); err != nil {
			_ = rows.Close()
			s.log.WarnContext(ctx, "rounds due a ship of Waypoint's: read them", "err", err)
			return
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		s.log.WarnContext(ctx, "rounds due a ship of Waypoint's: read them", "err", err)
		return
	}
	_ = rows.Close()
	for _, cand := range cands {
		id := cand.id
		r, err := roundByID(ctx, s.db.R, id)
		if err != nil || r == nil {
			continue
		}
		in, err := s.roundInOf(ctx, id)
		if err != nil {
			continue
		}
		if in.State == RoundPending && in.Unshipped && in.CouncilUnsettled {
			s.settleOrphanCouncil(ctx, id)
			in, err = s.roundInOf(ctx, id)
			if err != nil {
				continue
			}
		}
		out := decideRound(in)
		// When a live limit-paused step (or another busy step on the same
		// session) owns this open-run round, only ship clean 0-to-do rounds
		// (zero LLM tokens needed); never release unreviewed rounds early at
		// heldScreenWait and break roundLimitWait (24h) or WP-2258 busy-step
		// protection.
		if (cand.pausedStep || (in.State == RoundPending && !in.Carried)) && in.RunOpen && out.Do != doShip {
			if cand.pausedStep {
				continue
			}
			var busy bool
			// #nosec G202 -- constant SQL fragment
			if s.db.R.QueryRowContext(ctx, `SELECT `+fmt.Sprintf(sessionStepBusySQL, "?"), r.sessionID.Int64).Scan(&busy) == nil && busy {
				continue
			}
		}
		if out.Do == doNothing && out.Settled == takenWhy {
			s.noteTaken(ctx, id)
		}
		if out.Do == doWait && in.Check == checkResolvedFixed && !in.SessionWorking && !in.Subagents && in.Session {
			if cid, cerr := s.latestRoundCheckID(ctx, s.db.R, id); cerr == nil && cid != 0 {
				var reminded int
				if s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM session_messages WHERE step_key = ?`, fmt.Sprintf("check:%d:unpushed", cid)).Scan(&reminded) == nil && reminded == 0 {
					rctx, cancel := context.WithTimeout(ctx, shipBudget)
					s.recheckFixedAfterStop(rctx, id, cid)
					cancel()
				}
			}
			continue
		}
		if out.Do != doShip && out.Do != doShipCarried && out.Do != doRelease && out.Do != doFinish && out.Do != doReleaseAfterRunEnded && out.Do != doSettle && (out.Do != doEnd || (!in.ShipSpent && out.Told == "")) {
			continue
		}
		if out.Do != doEnd && !s.shipDue(ctx, id, now) {
			continue
		}
		rctx, cancel := context.WithTimeout(ctx, shipBudget)
		_, err = s.advanceRound(rctx, id)
		cancel()
		if err != nil {
			s.log.WarnContext(ctx, "autopilot: advance a settled round", "round", id, "task", r.label(), "err", err)
		}
	}
}

// shipDue says whether a round's next try of the ship is now. The tries are
// recorded on the round (before_pr), so a restart neither forgets them nor
// tries at once, and the person isn't told twice.
func (s *Service) shipDue(ctx context.Context, round, now int64) bool {
	bp := roundBeforePR(ctx, s.db.R, round)
	return bp == nil || now >= bp.ShipNext
}

// shipTried records a try of the ship of Waypoint's on the round: the next
// one's time, the error, and, after heldShipRetry of failing, the one notice
// to the person (its flag is recorded with the rest, so a restart doesn't
// send it again).
func (s *Service) shipTried(ctx context.Context, round int64, key string, now int64, err error) {
	ctx = context.WithoutCancel(ctx)
	var tries int
	did, _ := s.factsOfRound(ctx, round)
	if did == "" {
		did = "no result of its review is recorded"
	}
	merr := s.write(ctx, SystemActor(), func(t *tx) error {
		bp := roundBeforePR(ctx, t, round)
		if bp == nil {
			return nil
		}
		next := *bp
		tell := false
		if err == nil {
			next.ShipTries, next.ShipFirst, next.ShipNext, next.ShipTold, next.ShipErr, next.ShipRefused = 0, 0, 0, false, "", false
		} else {
			if next.ShipFirst == 0 {
				next.ShipFirst = now
			}
			next.ShipTries++
			next.ShipNext = now + shipWait(round, next.ShipTries, err).Milliseconds()
			next.ShipErr = clipText(err.Error(), 500)
			next.ShipRefused = shipRefused(err)
			if !next.ShipTold && now-next.ShipFirst >= heldShipRetry.Milliseconds() {
				next.ShipTold, tell = true, true
			}
		}
		tries = next.ShipTries
		if reflect.DeepEqual(next, *bp) {
			return nil
		}
		raw, e := json.Marshal(next)
		if e != nil {
			return e
		}
		if _, e := t.ExecContext(ctx, `UPDATE work_log SET before_pr = ? WHERE id = ?`, string(raw), round); e != nil {
			return e
		}
		if !tell {
			return nil
		}
		var userID int64
		if t.QueryRowContext(ctx, `SELECT coalesce(
			(SELECT r.user_id FROM agent_runs r WHERE r.id = w.run_id),
			(SELECT x.user_id FROM agent_sessions x WHERE x.id = w.session_id),
			w.user_id, 0) FROM work_log w WHERE w.id = ?`, round).Scan(&userID) != nil || userID == 0 {
			return nil
		}
		_, e = t.storeNotice(ctx, userID, NotifyAutopilot, "Waypoint can't open "+key+"'s pull request",
			fmt.Sprintf("%s's adversarial review round has ended (%s), and Waypoint has tried %d times over %d minutes to open its pull request: %s. It keeps trying every %d minutes.", key, did, next.ShipTries, int(heldShipRetry.Minutes()), forgeSaid(err), int(heldShipRetry.Minutes())),
			"/agents?tab=autopilot")
		return e
	})
	if merr != nil {
		s.log.WarnContext(ctx, "autopilot: record a try of the ship", "round", round, "err", merr)
	}
	if err == nil {
		s.log.InfoContext(ctx, "server-side ship done", "round", round, "task", key)
		return
	}
	s.log.WarnContext(ctx, "autopilot: open a reviewed pull request", "round", round, "task", key, "try", tries, "err", err)
}

// shipBudget bounds one server ship of a round (the sweep's, and the one a
// settled check starts): every forge call and write in it.
var shipBudget = 5 * time.Minute

// shipGiveUp is how long Waypoint keeps trying a failing ship before it ends
// the round with the last error.
const shipGiveUp = 24 * time.Hour

// shipRefused says a failure of the ship won't pass by being tried again: the
// forge refused the request (not authorised, not found, not valid), or what
// the ship needs is gone.
func shipRefused(err error) bool {
	if forgeSetupFault(err) != "" {
		return true
	}
	var ae *forgeAPIError
	if errors.As(err, &ae) {
		return forgeRefusalStatus(ae.status) && !ae.limited
	}
	return errors.Is(err, ErrForbidden) || errors.Is(err, ErrNotFound)
}

// shipEnds ends a round whose ship failed for good (shipRefused), or has
// failed for shipGiveUp, saying why and telling the person (stopShipWith):
// it says whether it did. The error is the last one the ship met.
func (s *Service) shipEnds(ctx context.Context, id int64, err error, last bool) bool {
	ctx = context.WithoutCancel(ctx)
	bp := roundBeforePR(ctx, s.db.R, id)
	if bp == nil || bp.ShipStop != "" {
		return false
	}
	refused := shipRefused(err) || bp.ShipRefused
	spent := bp.ShipFirst != 0 && s.nowMS()-bp.ShipFirst >= shipGiveUp.Milliseconds()
	if !refused && !spent && !last {
		return false
	}
	r, rerr := roundByID(ctx, s.db.R, id)
	if rerr != nil || r == nil {
		return false
	}
	in := s.endingShip(ctx, r)
	why := forgeSaid(err)
	body := "Waypoint did not open the pull request: the forge refused it: " + why + "."
	title := "pull request not opened"
	if !refused && spent {
		body = fmt.Sprintf("Waypoint gave up opening the pull request after trying for %d hours (%d tries). The last error: %s.", int(shipGiveUp.Hours()), bp.ShipTries, why)
		title = "pull request not opened: gave up"
	} else if !refused {
		body = fmt.Sprintf("Waypoint stopped trying to open the pull request: the round ended after %d tries. The last error: %s.", bp.ShipTries, why)
		title = "pull request not opened: stopped trying"
	}
	if serr := s.stopShipWith(ctx, r, in, body, title, why); serr != nil {
		s.log.WarnContext(ctx, "autopilot: end a round whose ship failed", "round", id, "err", serr)
		return false
	}
	return true
}

// endingShip is who a round's end acts for: its session, the user it belongs
// to and the agent its run was.
func (s *Service) endingShip(ctx context.Context, r *roundRow) shipRoundIn {
	in := shipRoundIn{round: r.id, session: r.sessionID.Int64}
	in.agent = s.shipAgent(ctx, r, "", in.session)
	_ = s.db.R.QueryRowContext(ctx, `SELECT user_id FROM agent_sessions WHERE id = ?`, in.session).Scan(&in.userID)
	return in
}

// endUnreviewed ends a round that has no review (decideRound: Told): nothing
// is opened, and the round, the person's notice and the release of the run
// and the claim are one write (stopShipWith), so wp ship starts again.
func (s *Service) endUnreviewed(ctx context.Context, id int64, r *roundRow, out roundOut) error {
	ctx = context.WithoutCancel(ctx)
	if r == nil {
		return nil
	}
	if bp := roundBeforePR(ctx, s.db.R, id); bp != nil && bp.ShipStop != "" {
		return nil
	}
	return s.stopShipWith(ctx, r, s.endingShip(ctx, r), out.Told, "pull request not opened: no review recorded", out.Why)
}
