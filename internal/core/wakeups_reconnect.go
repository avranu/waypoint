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

// parkTargetsForIssue returns the waiting T3 sessions (ended or leave-alone)
// an issue-level wakeup should be kept for, given the live sessions already
// being woken: the newest of each owner (the assignees, else the acting
// person) with no live session among them, or, when nobody at all would get the
// wakeup, the acting person's or else the newest.
func (s *Service) parkTargetsForIssue(ctx context.Context, issueID, projectID, actorUserID int64, live []int64) ([]int64, error) {
	covered := map[int64]bool{}
	for _, sid := range live {
		st, err := s.readSessionWakeState(ctx, sid)
		if err != nil {
			return nil, err
		}
		covered[st.userID] = true
	}
	ids := func(query string, args ...any) ([][2]int64, error) {
		rows, err := s.db.R.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out [][2]int64
		for rows.Next() {
			var p [2]int64
			if err := rows.Scan(&p[0], &p[1]); err != nil {
				return nil, err
			}
			out = append(out, p)
		}
		return out, rows.Err()
	}
	waiting, err := ids(`SELECT id, user_id FROM agent_sessions
		WHERE issue_id = ? AND t3_thread_id != '' AND last_seen_at > ?
		  AND (ended_at IS NOT NULL OR state = ? OR left_alone_at IS NOT NULL)
		ORDER BY last_seen_at DESC, id DESC`, issueID, s.nowMS()-t3WakeupAfter.Milliseconds(), SessionEnded)
	if err != nil || len(waiting) == 0 {
		return nil, err
	}
	newest := map[int64]int64{}
	var order []int64
	for _, p := range waiting {
		sid, uid := p[0], p[1]
		if _, ok := newest[uid]; ok {
			continue
		}
		ok, err := s.sessionCanSeeIssue(ctx, uid, projectID, issueID)
		if err != nil {
			return nil, err
		}
		if ok {
			newest[uid] = sid
			order = append(order, uid)
		}
	}
	assignees, err := ids(`SELECT user_id, user_id FROM issue_assignees WHERE issue_id = ?`, issueID)
	if err != nil {
		return nil, err
	}
	owners := []int64{actorUserID}
	if len(assignees) > 0 {
		owners = owners[:0]
		for _, p := range assignees {
			owners = append(owners, p[0])
		}
	}
	var out []int64
	for _, uid := range owners {
		if sid := newest[uid]; sid > 0 && !covered[uid] {
			out = append(out, sid)
		}
	}
	if len(out) == 0 && len(live) == 0 && len(order) > 0 {
		sid := newest[actorUserID]
		if sid == 0 {
			sid = newest[order[0]]
		}
		out = append(out, sid)
	}
	return out, nil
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
		to, err := s.findLiveSessionForT3Thread(ctx, w.user, cleanT3ThreadID(w.thread))
		if err != nil {
			s.log.WarnContext(ctx, "move thread wakeups: find successor", "message", w.id, "err", err)
			continue
		}
		if to == 0 {
			continue
		}
		task, _ := messageTask(ctx, s.db.R, w.key)
		current, err := s.threadWakeupCurrent(ctx, w.user, task, w.key)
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
			if !strings.HasPrefix(w.key, "stage:") {
				return nil
			}
			_, err := t.ExecContext(ctx, `UPDATE structured_stage_runs SET session_id = ?
				WHERE session_id = ? AND issue_id = ? AND state IN ('pending', 'working', 'reviewing', 'revising')`, to, w.from, task)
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

// threadWakeupCurrent reports whether a kept message about task still holds:
// its reader can still see the task, a released safety hold hasn't come back,
// and a stage message's stage hasn't moved on or been aborted.
func (s *Service) threadWakeupCurrent(ctx context.Context, userID, task int64, stepKey string) (bool, error) {
	if task <= 0 {
		return true, nil
	}
	var project int64
	if err := s.db.R.QueryRowContext(ctx, `SELECT project_id FROM issues WHERE id = ?`, task).Scan(&project); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if ok, err := s.sessionCanSeeIssue(ctx, userID, project, task); err != nil || !ok {
		return false, err
	}
	parts := strings.Split(stepKey, ":")
	switch parts[0] {
	case "safety_release":
		ts, err := s.IssueSafety(ctx, s.db.R, task)
		if err != nil {
			return false, err
		}
		return !safetyBlocks(ts), nil
	case "stage":
		if len(parts) < 3 || parts[2] == "aborted" {
			return true, nil
		}
		var state string
		var round int
		if err := s.db.R.QueryRowContext(ctx, `SELECT state, review_round FROM structured_stage_runs WHERE id = ?`, parts[1]).Scan(&state, &round); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
		// A prompt (stage:<id>:r<round>:<state>) is for that round and state.
		if len(parts) == 4 {
			if n, err := strconv.Atoi(strings.TrimPrefix(parts[2], "r")); err == nil {
				return n == round && parts[3] == state, nil
			}
		}
		return state != "aborted", nil
	}
	return true, nil
}

// retryOrphanedDecisions tells request decisions whose asking session has ended
// and had no successor when they were made, now that one may be live. It walks
// the requests by id so ones with nothing to tell don't starve the rest.
func (s *Service) retryOrphanedDecisions(ctx context.Context) {
	cutoff := s.nowMS() - t3WakeupAfter.Milliseconds()
	// #nosec G202 -- decidedStates is a package constant of fixed request state names.
	rows, err := s.db.R.QueryContext(ctx, `SELECT r.id FROM requests r LEFT JOIN agent_sessions x ON x.id = r.session_id
		WHERE r.id > ? AND r.delivered_at IS NULL AND r.via = '' AND r.decided_at > ?
		  AND r.followup != 'never' AND r.decision NOT IN ('auto', 'session')
		  AND (r.kind != 'permission' OR r.blocking = 1)
		  AND r.state IN ('`+strings.Join(decidedStates, "','")+`')
		  AND (x.id IS NULL OR x.ended_at IS NOT NULL OR x.state = ?)
		  AND EXISTS (SELECT 1 FROM agent_sessions y WHERE y.user_id = r.user_id
			AND y.ended_at IS NULL AND y.state != ? AND y.left_alone_at IS NULL AND y.last_seen_at > ?
			AND ((x.t3_thread_id != '' AND y.t3_thread_id = x.t3_thread_id)
				OR (x.cwd != '' AND y.machine = x.machine AND y.cwd = x.cwd)
				OR (y.issue_id = r.issue_id AND y.t3_thread_id != '')))
		ORDER BY r.id LIMIT ?`, s.orphanDecisionAfterID.Load(), cutoff, SessionEnded, SessionEnded, cutoff, threadWakeupBatchMax)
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
	var next int64
	if len(ids) == threadWakeupBatchMax {
		next = ids[len(ids)-1]
	}
	s.orphanDecisionAfterID.Store(next)
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		s.tellDecision(ctx, id)
	}
}
