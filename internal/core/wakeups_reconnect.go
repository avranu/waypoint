package core

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
)

// An event-driven wakeup that finds nobody to wake is kept, not dropped
// (WP-2737): the message is queued on the waiting T3 session (ended or
// leave-alone) and follows its thread to the next live session, and a request
// decision stays undelivered until a successor shows up.

// threadWakeupBatchMax bounds one pass of rehomeThreadWakeups and
// retryOrphanedDecisions.
const threadWakeupBatchMax = 100

// waitingT3SessionsForIssue returns the newest waiting T3 session (non-ended
// leave-alone preferred over ended, then newest last_seen_at/id) for each
// distinct (user_id, t3_thread_id) bound to issueID that is not already in
// covered, optionally filtered to onlyUserID (> 0) and checked for visibility
// (WP-2737, Audit 6016.1).
func (s *Service) waitingT3SessionsForIssue(ctx context.Context, issueID, projectID, onlyUserID int64, covered map[threadKey]bool) ([]int64, error) {
	if issueID <= 0 {
		return nil, nil
	}
	if onlyUserID > 0 {
		ok, err := s.sessionCanSeeIssue(ctx, onlyUserID, projectID, issueID)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, nil
		}
	}
	cutoff := s.nowMS() - t3WakeupAfter.Milliseconds()
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, user_id, t3_thread_id FROM agent_sessions
		WHERE issue_id = ? AND (? = 0 OR user_id = ?) AND t3_thread_id != '' AND last_seen_at > ?
		  AND (ended_at IS NOT NULL OR state = ? OR left_alone_at IS NOT NULL)
		ORDER BY CASE WHEN ended_at IS NULL AND state != ? THEN 0 ELSE 1 END, last_seen_at DESC, id DESC`,
		issueID, onlyUserID, onlyUserID, cutoff, SessionEnded, SessionEnded)
	if err != nil {
		return nil, err
	}
	type cand struct {
		sid   int64
		uid   int64
		rawT3 string
	}
	var cands []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.sid, &c.uid, &c.rawT3); err != nil {
			rows.Close()
			return nil, err
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	seenThreads := map[threadKey]bool{}
	canSee := map[int64]bool{}
	checked := map[int64]bool{}
	var out []int64
	for _, c := range cands {
		t3 := cleanT3ThreadID(c.rawT3)
		if t3 == "" {
			continue
		}
		tk := threadKey{userID: c.uid, thread: t3}
		if covered[tk] || seenThreads[tk] {
			continue
		}
		if onlyUserID == 0 {
			if !checked[c.uid] {
				ok, err := s.sessionCanSeeIssue(ctx, c.uid, projectID, issueID)
				if err != nil {
					return nil, err
				}
				checked[c.uid] = true
				canSee[c.uid] = ok
			}
			if !canSee[c.uid] {
				continue
			}
		}
		seenThreads[tk] = true
		out = append(out, c.sid)
		if len(out) == maxIssueWakeSessions {
			break
		}
	}
	return out, nil
}

// issueWakeTargets resolves both live sessions to wake immediately and waiting
// T3 sessions (ended or leave-alone) to park an issue-level wakeup on, using
// one owner-scoping rule (assignees -> acting person -> newest single visible
// session/thread). Coverage is tracked per (userID, t3Thread) so a user with
// multiple T3 threads on the same issue keeps every waiting thread covered even
// when another of their sessions is live (WP-2737, Audit 6016.1).
func (s *Service) issueWakeTargets(ctx context.Context, issueID, projectID, actorUserID int64) (live, parked []int64, err error) {
	assignees, err := s.issueAssigneeIDs(ctx, issueID)
	if err != nil {
		return nil, nil, err
	}
	collectOwners := func(owners []int64) ([]int64, []int64, error) {
		var lv, pk []int64
		seenLive := map[int64]bool{}
		covered := map[threadKey]bool{}
		for _, uid := range owners {
			sids, err := s.liveSessionsForIssue(ctx, issueID, projectID, uid)
			if err != nil {
				return nil, nil, err
			}
			for _, sid := range sids {
				if seenLive[sid] {
					continue
				}
				st, err := s.readSessionWakeState(ctx, sid)
				if err != nil {
					return nil, nil, err
				}
				seenLive[sid] = true
				lv = append(lv, sid)
				if st.t3Thread != "" {
					covered[threadKey{userID: st.userID, thread: st.t3Thread}] = true
				}
			}
		}
		for _, uid := range owners {
			if len(pk) >= maxIssueWakeSessions {
				break
			}
			waiting, err := s.waitingT3SessionsForIssue(ctx, issueID, projectID, uid, covered)
			if err != nil {
				return nil, nil, err
			}
			for _, sid := range waiting {
				pk = append(pk, sid)
				if len(pk) >= maxIssueWakeSessions {
					break
				}
			}
		}
		return lv, pk, nil
	}
	if len(assignees) > 0 {
		lv, pk, err := collectOwners(assignees)
		if err != nil {
			return nil, nil, err
		}
		if len(lv)+len(pk) > 0 {
			return lv, pk, nil
		}
	}
	if actorUserID > 0 {
		lv, pk, err := collectOwners([]int64{actorUserID})
		if err != nil {
			return nil, nil, err
		}
		if len(lv)+len(pk) > 0 {
			return lv, pk, nil
		}
	}
	sids, err := s.liveSessionsForIssue(ctx, issueID, projectID, 0)
	if err != nil {
		return nil, nil, err
	}
	if len(sids) > 0 {
		return sids[:1], nil, nil
	}
	waiting, err := s.waitingT3SessionsForIssue(ctx, issueID, projectID, 0, nil)
	if err != nil {
		return nil, nil, err
	}
	if len(waiting) > 0 {
		return nil, waiting[:1], nil
	}
	return nil, nil, nil
}

// parkStageMessage keeps a stage prompt or notice that found no live session
// when the stage's session is an ended T3 one. It reports false on a fault
// worth retrying.
func (s *Service) parkStageMessage(ctx context.Context, iss *Issue, stage StructuredStageRun, body, stepKey string) bool {
	if stage.SessionID == nil || *stage.SessionID <= 0 {
		return true
	}
	sid := *stage.SessionID
	st, err := s.readSessionWakeState(ctx, sid)
	if err != nil {
		s.log.WarnContext(ctx, "structured stage: read session to keep a message for", "stage", stage.ID, "session", sid, "err", err)
		return false
	}
	if !st.ended || st.t3Thread == "" {
		return true
	}
	ok, err := s.sessionCanSeeIssue(ctx, st.userID, iss.ProjectID, iss.ID)
	if err != nil {
		s.log.WarnContext(ctx, "structured stage: check visibility to keep a message", "stage", stage.ID, "session", sid, "err", err)
		return false
	}
	if !ok {
		return true
	}
	if _, err := s.queueMessage(ctx, sid, body, stepKey, messageFrom{}, false); err != nil {
		s.log.WarnContext(ctx, "structured stage: keep message for T3 thread", "stage", stage.ID, "session", sid, "err", err)
		return false
	}
	s.rehomeThreadWakeups(ctx)
	return true
}

// rehomeThreadWakeups moves wakeup messages still queued on an ended T3
// session to the live session now on the same thread, and posts them there.
func (s *Service) rehomeThreadWakeups(ctx context.Context) {
	nowMS := s.nowMS()
	cutoff := nowMS - t3WakeupAfter.Milliseconds()
	rows, err := s.db.R.QueryContext(ctx, `SELECT m.id, m.step_key, x.id, x.user_id, x.t3_thread_id
		FROM session_messages m JOIN agent_sessions x ON x.id = m.session_id
		WHERE m.state = 'queued' AND m.passive = 0 AND m.created_at > ?
		  AND (m.step_key LIKE 'safety_release:%' OR m.step_key LIKE 'stage:%' OR m.step_key LIKE 'pr_merge:%' OR m.step_key LIKE 'request:%')
		  AND x.t3_thread_id != '' AND (x.ended_at IS NOT NULL OR x.state = ?)
		  AND EXISTS (SELECT 1 FROM agent_sessions y WHERE y.user_id = x.user_id AND y.t3_thread_id = x.t3_thread_id
			AND y.ended_at IS NULL AND y.state != ? AND y.left_alone_at IS NULL AND y.last_seen_at > ?)
		ORDER BY m.id LIMIT ?`, cutoff, SessionEnded, SessionEnded, cutoff, threadWakeupBatchMax)
	if err != nil {
		s.log.WarnContext(ctx, "move thread wakeups: query", "err", err)
		return
	}
	type waiting struct {
		id, from, user int64
		key, thread    string
	}
	var list []waiting
	for rows.Next() {
		var w waiting
		if err := rows.Scan(&w.id, &w.key, &w.from, &w.user, &w.thread); err != nil {
			s.log.WarnContext(ctx, "move thread wakeups: scan", "err", err)
			continue
		}
		list = append(list, w)
	}
	if err := rows.Err(); err != nil {
		s.log.WarnContext(ctx, "move thread wakeups: iterate", "err", err)
	}
	rows.Close()
	for _, w := range list {
		if ctx.Err() != nil {
			return
		}
		thread := cleanT3ThreadID(w.thread)
		if thread == "" {
			continue
		}
		to, err := s.findLiveSessionForT3Thread(ctx, w.user, thread)
		if err != nil {
			s.log.WarnContext(ctx, "move thread wakeups: find successor", "message", w.id, "err", err)
			continue
		}
		if to == 0 {
			continue
		}
		current, stageIssueID, err := s.threadWakeupCurrent(ctx, w.user, w.key)
		if err != nil {
			s.log.WarnContext(ctx, "move thread wakeups: check it still applies", "message", w.id, "err", err)
			continue
		}
		if err := s.write(ctx, SystemActor(), func(t *tx) error {
			if !current {
				_, err := t.ExecContext(ctx, `UPDATE session_messages SET state = 'cancelled' WHERE id = ? AND state = 'queued'`, w.id)
				return err
			}
			if _, err := t.ExecContext(ctx, `UPDATE session_messages SET session_id = ?, batch_until = NULL WHERE id = ? AND state = 'queued'`, to, w.id); err != nil {
				return err
			}
			if stageIssueID <= 0 {
				return nil
			}
			_, err := t.ExecContext(ctx, `UPDATE structured_stage_runs SET session_id = ?
				WHERE session_id = ? AND issue_id = ? AND state IN ('pending', 'working', 'reviewing', 'revising')`, to, w.from, stageIssueID)
			return err
		}); err != nil {
			s.log.WarnContext(ctx, "move thread wakeups: write", "message", w.id, "err", err)
			continue
		}
		if !current {
			s.log.InfoContext(ctx, "move thread wakeups: cancelled a stale one", "message", w.id, "key", w.key)
			continue
		}
		s.log.InfoContext(ctx, "move thread wakeups: moved to the thread's live session", "message", w.id, "key", w.key, "from_session", w.from, "to_session", to)
		s.stopWaits.wake(to)
		s.postToSession(ctx, to, true)
	}
}

// threadWakeupCurrent verifies directly against the underlying resource whether
// a kept wakeup still holds and its recipient still has read authority, never
// failing open on missing IDs or transient DB errors (Audit 6016.3). For active
// stage messages it also returns stageIssueID so rehomeThreadWakeups can rebind
// structured_stage_runs.session_id.
func (s *Service) threadWakeupCurrent(ctx context.Context, userID int64, stepKey string) (current bool, stageIssueID int64, err error) {
	u, err := s.userByID(ctx, s.db.R, userID)
	if err != nil {
		if errors.Is(err, ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
			return false, 0, nil
		}
		return false, 0, err
	}
	if u == nil || u.Disabled {
		return false, 0, nil
	}
	kind, idStr := stepKeySource(stepKey)
	id, perr := strconv.ParseInt(idStr, 10, 64)
	if perr != nil || id <= 0 {
		return false, 0, nil
	}
	switch kind {
	case "pr_merge":
		pr, err := s.prByID(ctx, s.db.R, id)
		if err != nil {
			if errors.Is(err, ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
				return false, 0, nil
			}
			return false, 0, err
		}
		if pr == nil {
			return false, 0, nil
		}
		if _, err := s.prAuthority(ctx, &Actor{User: u}, pr, RoleViewer); err != nil {
			if errors.Is(err, ErrForbidden) || errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrNotFound) {
				return false, 0, nil
			}
			return false, 0, err
		}
		return true, 0, nil
	case "safety_release":
		var project int64
		if err := s.db.R.QueryRowContext(ctx, `SELECT project_id FROM issues WHERE id = ?`, id).Scan(&project); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, 0, nil
			}
			return false, 0, err
		}
		if ok, err := s.sessionCanSeeIssue(ctx, userID, project, id); err != nil || !ok {
			return false, 0, err
		}
		ts, err := s.IssueSafety(ctx, s.db.R, id)
		if err != nil {
			return false, 0, err
		}
		return !safetyBlocks(ts), 0, nil
	case "stage":
		var issueID int64
		var state string
		var round int
		if err := s.db.R.QueryRowContext(ctx, `SELECT issue_id, state, review_round FROM structured_stage_runs WHERE id = ?`, id).
			Scan(&issueID, &state, &round); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, 0, nil
			}
			return false, 0, err
		}
		var project int64
		if err := s.db.R.QueryRowContext(ctx, `SELECT project_id FROM issues WHERE id = ?`, issueID).Scan(&project); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, 0, nil
			}
			return false, 0, err
		}
		if ok, err := s.sessionCanSeeIssue(ctx, userID, project, issueID); err != nil || !ok {
			return false, 0, err
		}
		parts := strings.Split(stepKey, ":")
		if len(parts) >= 3 && parts[2] == "aborted" {
			return true, 0, nil
		}
		// A prompt (stage:<id>:r<round>:<state>) is for that round and state.
		if len(parts) == 4 {
			if n, err := strconv.Atoi(strings.TrimPrefix(parts[2], "r")); err == nil {
				return n == round && parts[3] == state, issueID, nil
			}
		}
		return state != "aborted", issueID, nil
	case "request":
		var projectID, issueID int64
		if err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(project_id, 0), coalesce(issue_id, 0) FROM requests WHERE id = ?`, id).
			Scan(&projectID, &issueID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, 0, nil
			}
			return false, 0, err
		}
		if projectID > 0 || issueID > 0 {
			if ok, err := s.sessionCanSeeIssue(ctx, userID, projectID, issueID); err != nil || !ok {
				return false, 0, err
			}
		}
		return true, 0, nil
	}
	return false, 0, nil
}

// retryOrphanedDecisions tells request decisions whose asking session has ended
// and had no successor when they were made, now that one may be live. It walks
// the requests by id and advances its cursor only past processed rows so
// context cancellation never skips unprocessed ids (Audit 6016.5).
func (s *Service) retryOrphanedDecisions(ctx context.Context) {
	nowMS := s.nowMS()
	t3Cutoff := nowMS - t3WakeupAfter.Milliseconds()
	endedCutoff := nowMS - sessionEndedAfter.Milliseconds()
	startAfter := s.orphanDecisionAfterID.Load()
	// #nosec G202 -- decidedStates is a package constant of fixed request state names.
	rows, err := s.db.R.QueryContext(ctx, `SELECT r.id FROM requests r LEFT JOIN agent_sessions x ON x.id = r.session_id
		WHERE r.id > ? AND r.delivered_at IS NULL AND r.via = '' AND r.decided_at > ?
		  AND r.followup != 'never' AND r.decision NOT IN ('auto', 'session')
		  AND (r.kind != 'permission' OR r.blocking = 1)
		  AND r.state IN ('`+strings.Join(decidedStates, "','")+`')
		  AND (x.id IS NULL OR x.ended_at IS NOT NULL OR x.state = ?)
		  AND EXISTS (SELECT 1 FROM agent_sessions y WHERE y.user_id = r.user_id
			AND y.ended_at IS NULL AND y.state != ? AND y.left_alone_at IS NULL
			AND ((y.t3_thread_id != '' AND y.last_seen_at > ?) OR y.last_seen_at > ?)
			AND ((x.t3_thread_id != '' AND y.t3_thread_id = x.t3_thread_id)
				OR (x.cwd != '' AND y.machine = x.machine AND y.cwd = x.cwd AND (r.issue_id IS NULL OR y.issue_id IS NULL OR y.issue_id = r.issue_id))
				OR (r.issue_id IS NOT NULL AND y.issue_id = r.issue_id AND y.t3_thread_id != '')))
		ORDER BY r.id LIMIT ?`, startAfter, t3Cutoff, SessionEnded, SessionEnded, t3Cutoff, endedCutoff, threadWakeupBatchMax)
	if err != nil {
		s.log.WarnContext(ctx, "retry orphaned decisions: query", "err", err)
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			s.log.WarnContext(ctx, "retry orphaned decisions: scan", "err", err)
			continue
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		s.log.WarnContext(ctx, "retry orphaned decisions: iterate", "err", err)
	}
	rows.Close()
	if len(ids) == 0 {
		if startAfter > 0 {
			s.orphanDecisionAfterID.Store(0)
		}
		return
	}
	var lastDone int64
	for i, id := range ids {
		if ctx.Err() != nil {
			if i > 0 {
				s.orphanDecisionAfterID.Store(lastDone)
			}
			return
		}
		s.tellDecision(ctx, id)
		if ctx.Err() != nil {
			if i > 0 {
				s.orphanDecisionAfterID.Store(lastDone)
			}
			return
		}
		lastDone = id
	}
	if len(ids) < threadWakeupBatchMax {
		s.orphanDecisionAfterID.Store(0)
	} else {
		s.orphanDecisionAfterID.Store(lastDone)
	}
}
