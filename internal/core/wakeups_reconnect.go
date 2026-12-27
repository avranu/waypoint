package core

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
)

type wakeTargetCandidate struct {
	sid int64
	st  sessionWakeState
}

// wakeTargetSet resolves live (push immediately) and parked (queue for resume,
// reconnect, or worktree restart) session targets under one order-independent
// channel-coverage rule shared by issueWakeTargets and
// deliverStageAbortedWakeup (WP-2737, Audit 6044.2, Audit 6044.3):
//   - At most one wakeup per T3 thread (userID, t3Thread): a live session
//     covers the thread and suppresses any parked sibling on that thread.
//   - A live session in a worktree (userID, machine, cwd) covers that worktree
//     and suppresses any waiting/parked non-T3 sibling (leave-alone, quiet, or
//     ended) in the same worktree.
//   - Among parked candidates, at most one session per uncovered T3 thread and
//     at most one non-T3 session per uncovered worktree is kept (preferring
//     open over ended, T3 over non-T3, newest last_seen_at first).
type wakeTargetSet struct {
	seenLive         map[int64]bool
	seenParked       map[int64]bool
	coveredThreads   map[threadKey]bool
	coveredWorktrees map[worktreeKey]bool
	live             []int64
	parkedCands      []wakeTargetCandidate
}

func newWakeTargetSet() *wakeTargetSet {
	return &wakeTargetSet{
		seenLive:         map[int64]bool{},
		seenParked:       map[int64]bool{},
		coveredThreads:   map[threadKey]bool{},
		coveredWorktrees: map[worktreeKey]bool{},
	}
}

func (w *wakeTargetSet) addLive(sid int64, st sessionWakeState) bool {
	if sid <= 0 || w.seenLive[sid] {
		return false
	}
	if st.t3Thread != "" {
		tk := threadKey{userID: st.userID, thread: st.t3Thread}
		if w.coveredThreads[tk] {
			return false
		}
		w.coveredThreads[tk] = true
	}
	if st.cwd != "" {
		w.coveredWorktrees[worktreeKey{userID: st.userID, machine: st.machine, cwd: st.cwd}] = true
	}
	w.seenLive[sid] = true
	w.live = append(w.live, sid)
	return true
}

func (w *wakeTargetSet) addParked(sid int64, st sessionWakeState) {
	if sid <= 0 || w.seenParked[sid] {
		return
	}
	w.seenParked[sid] = true
	w.parkedCands = append(w.parkedCands, wakeTargetCandidate{sid: sid, st: st})
}

func (w *wakeTargetSet) finalize(parkLimit int) (live, parked []int64) {
	slices.SortFunc(w.parkedCands, func(a, b wakeTargetCandidate) int {
		aEndedOrSup := a.st.ended || a.st.superseded
		bEndedOrSup := b.st.ended || b.st.superseded
		if aEndedOrSup != bEndedOrSup {
			if !aEndedOrSup {
				return -1
			}
			return 1
		}
		aT3, bT3 := a.st.t3Thread != "", b.st.t3Thread != ""
		if aT3 != bT3 {
			if aT3 {
				return -1
			}
			return 1
		}
		if a.st.lastSeen != b.st.lastSeen {
			if a.st.lastSeen > b.st.lastSeen {
				return -1
			}
			return 1
		}
		if a.sid > b.sid {
			return -1
		}
		if a.sid < b.sid {
			return 1
		}
		return 0
	})
	parkedThreads := map[threadKey]bool{}
	parkedWorktrees := map[worktreeKey]bool{}
	for _, c := range w.parkedCands {
		if parkLimit > 0 && len(parked) >= parkLimit {
			break
		}
		if w.seenLive[c.sid] {
			continue
		}
		if c.st.t3Thread != "" {
			tk := threadKey{userID: c.st.userID, thread: c.st.t3Thread}
			if w.coveredThreads[tk] || parkedThreads[tk] {
				continue
			}
			parkedThreads[tk] = true
		} else if c.st.cwd != "" {
			wk := worktreeKey{userID: c.st.userID, machine: c.st.machine, cwd: c.st.cwd}
			if w.coveredWorktrees[wk] || parkedWorktrees[wk] {
				continue
			}
			parkedWorktrees[wk] = true
		} else if c.st.ended {
			continue
		}
		parked = append(parked, c.sid)
	}
	return w.live, parked
}

// An event-driven wakeup that finds nobody to wake is kept, not dropped
// (WP-2737): the message is queued on the waiting T3 session (ended or
// leave-alone) and follows its thread to the next live session, and a request
// decision stays undelivered until a successor shows up.

// threadWakeupBatchMax bounds one pass of rehomeThreadWakeups and
// retryOrphanedDecisions.
const threadWakeupBatchMax = 100

// waitingSessionsForIssue returns the newest waiting session for each
// uncovered T3 thread (ended or leave-alone within t3WakeupAfter) and each
// uncovered non-T3 session (open quiet/leave-alone within t3WakeupAfter, or
// ended within orphanMessageAge with a worktree cwd) bound to issueID,
// optionally filtered to onlyUserID (> 0) and checked for visibility
// (WP-2737, Audit 6016.1, Audit 6036.2).
func (s *Service) waitingSessionsForIssue(ctx context.Context, issueID, projectID, onlyUserID int64, coveredThreads map[threadKey]bool, coveredWorktrees map[worktreeKey]bool) ([]int64, error) {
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
	nowMS := s.nowMS()
	t3Cutoff := nowMS - t3WakeupAfter.Milliseconds()
	endedCutoff := nowMS - sessionEndedAfter.Milliseconds()
	orphanCutoff := nowMS - orphanMessageAge.Milliseconds()
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, user_id, t3_thread_id, machine, cwd, ended_at, state FROM agent_sessions
		WHERE `+effectiveSessionIssueAgentSessionsSQL+` = ? AND (? = 0 OR user_id = ?)
		  AND (
			(t3_thread_id != '' AND last_seen_at > ? AND (ended_at IS NOT NULL OR state = ? OR left_alone_at IS NOT NULL OR NOT `+isCurrentT3ThreadHeadAgentSessionsSQL+`))
			OR (t3_thread_id = '' AND ended_at IS NULL AND state != ? AND last_seen_at > ? AND (left_alone_at IS NOT NULL OR last_seen_at <= ?))
			OR (t3_thread_id = '' AND (ended_at IS NOT NULL OR state = ?) AND cwd != '' AND ended_at > ?)
		  )
		ORDER BY CASE WHEN ended_at IS NULL AND state != ? AND `+isCurrentT3ThreadHeadAgentSessionsSQL+` THEN 0 ELSE 1 END,
		         CASE WHEN t3_thread_id != '' THEN 0 ELSE 1 END,
		         last_seen_at DESC, id DESC`,
		issueID, onlyUserID, onlyUserID,
		t3Cutoff, SessionEnded,
		SessionEnded, t3Cutoff, endedCutoff,
		SessionEnded, orphanCutoff,
		SessionEnded)
	if err != nil {
		return nil, err
	}
	type cand struct {
		sid     int64
		uid     int64
		rawT3   string
		machine string
		cwd     string
		ended   bool
	}
	var cands []cand
	for rows.Next() {
		var c cand
		var endedAt sql.NullInt64
		var state string
		if err := rows.Scan(&c.sid, &c.uid, &c.rawT3, &c.machine, &c.cwd, &endedAt, &state); err != nil {
			rows.Close()
			return nil, err
		}
		c.ended = endedAt.Valid || state == SessionEnded
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	seenThreads := map[threadKey]bool{}
	seenWorktrees := map[worktreeKey]bool{}
	canSee := map[int64]bool{}
	checked := map[int64]bool{}
	var out []int64
	for _, c := range cands {
		t3 := cleanT3ThreadID(c.rawT3)
		if t3 != "" {
			tk := threadKey{userID: c.uid, thread: t3}
			if coveredThreads[tk] || seenThreads[tk] {
				continue
			}
		} else if c.cwd != "" {
			// Any waiting non-T3 session (leave-alone, quiet >24h, or ended)
			// is suppressed when its worktree is already covered by a live
			// sibling or a newer waiting session (Audit 6044.2).
			wk := worktreeKey{userID: c.uid, machine: c.machine, cwd: c.cwd}
			if coveredWorktrees[wk] || seenWorktrees[wk] {
				continue
			}
		} else if c.ended {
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
		if t3 != "" {
			seenThreads[threadKey{userID: c.uid, thread: t3}] = true
		} else if c.cwd != "" {
			seenWorktrees[worktreeKey{userID: c.uid, machine: c.machine, cwd: c.cwd}] = true
		}
		out = append(out, c.sid)
		if len(out) == maxIssueWakeSessions {
			break
		}
	}
	return out, nil
}

// issueWakeTargets resolves both live sessions to wake immediately and waiting
// sessions (T3 ended/leave-alone, open non-T3 quiet/leave-alone, or ended
// non-T3 within orphanMessageAge) to park an issue-level wakeup on, using one
// owner-scoping rule (assignees -> acting person -> newest single visible
// session/thread). Coverage is tracked per (userID, t3Thread) and per
// (userID, machine, cwd) worktree via wakeTargetSet (WP-2737, Audit 6016.1,
// Audit 6036.2, Audit 6044.2).
func (s *Service) issueWakeTargets(ctx context.Context, issueID, projectID, actorUserID int64) (live, parked []int64, err error) {
	assignees, err := s.issueAssigneeIDs(ctx, issueID)
	if err != nil {
		return nil, nil, err
	}
	resolveWaiting := func(sid int64, ts *wakeTargetSet) error {
		st, err := s.readSessionWakeState(ctx, sid)
		if err != nil {
			return err
		}
		// If an ended non-T3 session already has a live successor in its
		// worktree (not bound to another issue), wake that successor directly.
		if st.ended && st.t3Thread == "" && st.cwd != "" {
			succ, serr := s.findLiveWorktreeSuccessor(ctx, sid, st, issueID)
			if serr != nil {
				return serr
			}
			if succ > 0 {
				succSt, serr := s.readSessionWakeState(ctx, succ)
				if serr != nil {
					return serr
				}
				ts.addLive(succ, succSt)
				ts.coveredWorktrees[worktreeKey{userID: st.userID, machine: st.machine, cwd: st.cwd}] = true
				return nil
			}
		}
		ts.addParked(sid, st)
		return nil
	}
	collectOwners := func(owners []int64) ([]int64, []int64, error) {
		ts := newWakeTargetSet()
		for _, uid := range owners {
			sids, err := s.liveSessionsForIssue(ctx, issueID, projectID, uid)
			if err != nil {
				return nil, nil, err
			}
			for _, sid := range sids {
				if ts.seenLive[sid] {
					continue
				}
				st, err := s.readSessionWakeState(ctx, sid)
				if err != nil {
					return nil, nil, err
				}
				ts.addLive(sid, st)
			}
		}
		for _, uid := range owners {
			waiting, err := s.waitingSessionsForIssue(ctx, issueID, projectID, uid, ts.coveredThreads, ts.coveredWorktrees)
			if err != nil {
				return nil, nil, err
			}
			for _, sid := range waiting {
				if err := resolveWaiting(sid, ts); err != nil {
					return nil, nil, err
				}
			}
		}
		lv, pk := ts.finalize(maxIssueWakeSessions)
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
	waiting, err := s.waitingSessionsForIssue(ctx, issueID, projectID, 0, nil, nil)
	if err != nil {
		return nil, nil, err
	}
	if len(waiting) > 0 {
		ts := newWakeTargetSet()
		if err := resolveWaiting(waiting[0], ts); err != nil {
			return nil, nil, err
		}
		lv, pk := ts.finalize(1)
		return lv, pk, nil
	}
	return nil, nil, nil
}

// parkStageMessage keeps a stage prompt or notice that found no live session
// when the stage's session (or ReflexionKindSessionOwner.AuthorSession when
// unbound by UnbindSessionTx) is an ended T3 session (for thread reconnect) or
// an ended non-T3 session within orphanMessageAge with a worktree cwd (for
// moveOrphanMessages; Audit 6036.2). When the stage is unbound (session_id IS
// NULL), it also falls back to issue-bound waiting T3/worktree sessions via
// issueWakeTargets (WP-2679 + WP-2737). It reports false on a fault worth retrying.
func (s *Service) parkStageMessage(ctx context.Context, iss *Issue, stage StructuredStageRun, body, stepKey string) bool {
	if stage.ID > 0 {
		_, curState, curRound, hasStageRow, err := reloadStageBinding(ctx, s.db.R, &stage)
		if err != nil {
			s.log.WarnContext(ctx, "structured stage: reload stage binding to keep a message", "stage", stage.ID, "err", err)
			return false
		}
		if !hasStageRow {
			return true
		}
		if kind, idStr := stepKeySource(stepKey); kind == "stage" && idStr == strconv.FormatInt(stage.ID, 10) && !stageMessageCurrentRow(stepKey, curState, curRound) {
			return true
		}
	}
	hasBoundSession := stage.SessionID != nil && *stage.SessionID > 0
	var sid int64
	if hasBoundSession {
		sid = *stage.SessionID
	} else {
		sid = latestStageAuthorSession(stage)
	}
	if sid > 0 {
		st, err := s.readSessionWakeState(ctx, sid)
		if err != nil {
			s.log.WarnContext(ctx, "structured stage: read session to keep a message for", "stage", stage.ID, "session", sid, "err", err)
			return false
		}
		if (st.ended || st.superseded) && (st.t3Thread != "" || st.worktreeRestartable(s.nowMS())) {
			ok, err := s.sessionCanSeeIssue(ctx, st.userID, iss.ProjectID, iss.ID)
			if err != nil {
				s.log.WarnContext(ctx, "structured stage: check visibility to keep a message", "stage", stage.ID, "session", sid, "err", err)
				return false
			}
			if ok {
				if _, err := s.queueMessage(ctx, sid, body, stepKey, messageFrom{}, false); err != nil {
					s.log.WarnContext(ctx, "structured stage: keep message for session", "stage", stage.ID, "session", sid, "err", err)
					return false
				}
				s.rehomeThreadWakeups(ctx)
				return true
			}
			if hasBoundSession {
				return true
			}
		} else if hasBoundSession {
			return true
		}
	}
	if hasBoundSession {
		return true
	}
	live, parked, err := s.issueWakeTargets(ctx, iss.ID, iss.ProjectID, 0)
	if err != nil {
		s.log.WarnContext(ctx, "structured stage: lookup issue wake targets to keep a message", "stage", stage.ID, "issue", iss.ID, "err", err)
		return false
	}
	if len(live) > 0 {
		return s.queueStageSessionMessage(ctx, iss, stage, live[0], false, body, stepKey)
	}
	if len(parked) == 0 {
		return true
	}
	if _, err := s.queueMessage(ctx, parked[0], body, stepKey, messageFrom{}, false); err != nil {
		s.log.WarnContext(ctx, "structured stage: keep message for waiting session", "stage", stage.ID, "session", parked[0], "err", err)
		return false
	}
	s.rehomeThreadWakeups(ctx)
	return true
}

// rehomeOneWakeup verifies currency and visibility for a parked wakeup on from
// and either cancels it (stale/unauthorized) or moves it to live session to,
// rebinding any active structured stage and waking to when the row moved.
func (s *Service) rehomeOneWakeup(ctx context.Context, id, from, to, userID int64, key, via string) {
	current, stageIssueID, err := s.threadWakeupCurrent(ctx, userID, key)
	if err != nil {
		s.log.WarnContext(ctx, "rehome parked wakeup: check it still applies", "via", via, "message", id, "key", key, "err", err)
		return
	}
	moved := false
	cancelled := false
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		var stageRunID int64
		if current && stageIssueID > 0 {
			if kind, idStr := stepKeySource(key); kind == "stage" {
				stageRunID, _ = strconv.ParseInt(idStr, 10, 64)
			}
			if stageRunID > 0 {
				var curSess sql.NullInt64
				var curState string
				var curRound int
				err := t.QueryRowContext(ctx, `SELECT session_id, state, review_round FROM structured_stage_runs WHERE id = ?`, stageRunID).
					Scan(&curSess, &curState, &curRound)
				if errors.Is(err, sql.ErrNoRows) || (err == nil && (!stageMessageCurrentRow(key, curState, curRound) ||
					(stageStateIsActive(curState) && curSess.Valid && curSess.Int64 > 0 && curSess.Int64 != from && curSess.Int64 != to))) {
					// Stage vanished, advanced, or was taken over by another
					// session while parked on from: cancel rather than waking
					// the former owner's successor (c12241).
					current = false
				} else if err != nil {
					return err
				}
			}
		}
		if !current {
			res, err := t.ExecContext(ctx, `UPDATE session_messages SET state = 'cancelled' WHERE id = ? AND session_id = ? AND state = 'queued'`, id, from)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				cancelled = true
			}
			return nil
		}
		// Require session_id = from so a sweep never overwrites a wakeup that a
		// concurrent hook already moved onto another successor (Audit 6051.4).
		res, err := t.ExecContext(ctx, `UPDATE session_messages SET session_id = ?, batch_until = NULL WHERE id = ? AND session_id = ? AND state = 'queued'`, to, id, from)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			moved = true
		}
		if !moved || stageIssueID <= 0 {
			return nil
		}
		_, err = t.ExecContext(ctx, `UPDATE structured_stage_runs SET session_id = ?
			WHERE (session_id = ? OR (session_id IS NULL AND ? > 0 AND id = ?))
			  AND issue_id = ? AND state IN ('pending', 'working', 'reviewing', 'revising')`,
			to, from, stageRunID, stageRunID, stageIssueID)
		return err
	}); err != nil {
		s.log.WarnContext(ctx, "rehome parked wakeup: write", "via", via, "message", id, "key", key, "err", err)
		return
	}
	if !current {
		if cancelled {
			s.log.InfoContext(ctx, "rehome parked wakeup: cancelled a stale one", "via", via, "message", id, "key", key)
		}
		return
	}
	if moved {
		s.log.InfoContext(ctx, "rehome parked wakeup: moved to live session", "via", via, "message", id, "key", key, "from_session", from, "to_session", to)
		s.stopWaits.wake(to)
		s.postToSession(ctx, to, true)
	}
}

// rehomeThreadWakeups moves parked wakeup messages and waiting non-T3 merge
// watches from ended sessions to their live replacements:
//  1. Ended T3 sessions -> live session on the same (user_id, t3_thread_id).
//  2. Ended non-T3 sessions within orphanMessageAge -> live worktree successor
//     matching the wakeup's task (self-heals transient read faults during
//     /clear or worktree restart, plus park-vs-start races; Audit 6044.1).
//  3. Ended non-T3 sessions' waiting pr_merge_subscriptions -> live worktree
//     successor (self-heals transient transferPRMergeWatches faults).
func (s *Service) rehomeThreadWakeups(ctx context.Context) {
	nowMS := s.nowMS()
	cutoff := nowMS - t3WakeupAfter.Milliseconds()
	startAfter := s.threadWakeupAfterID.Load()
	rows, err := s.db.R.QueryContext(ctx, `SELECT m.id, m.step_key, x.id, x.user_id, x.t3_thread_id
		FROM session_messages m JOIN agent_sessions x ON x.id = m.session_id
		WHERE m.id > ? AND m.state = 'queued' AND m.passive = 0 AND m.created_at > ?
		  AND (m.step_key LIKE 'safety_release:%' OR m.step_key LIKE 'stage:%' OR m.step_key LIKE 'pr_merge:%' OR m.step_key LIKE 'request:%')
		  AND x.t3_thread_id != '' AND (x.ended_at IS NOT NULL OR x.state = ? OR ((x.left_alone_at IS NULL OR m.step_key LIKE 'stage:%') AND NOT `+isCurrentT3ThreadHeadXSQL+`))
		  AND EXISTS (SELECT 1 FROM agent_sessions y WHERE y.user_id = x.user_id AND y.t3_thread_id = x.t3_thread_id
			AND y.ended_at IS NULL AND y.state != ? AND y.left_alone_at IS NULL AND y.last_seen_at > ?
			AND `+isCurrentT3ThreadHeadYSQL+`)
		ORDER BY m.id LIMIT ?`, startAfter, cutoff, SessionEnded, SessionEnded, cutoff, threadWakeupBatchMax)
	if err != nil {
		s.log.WarnContext(ctx, "move thread wakeups: query", "err", err)
	} else {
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
		if len(list) == 0 {
			if startAfter > 0 {
				s.threadWakeupAfterID.Store(0)
			}
		} else {
			var lastDone int64
			for i, w := range list {
				if ctx.Err() != nil {
					if i > 0 {
						s.threadWakeupAfterID.Store(lastDone)
					}
					return
				}
				thread := cleanT3ThreadID(w.thread)
				if thread == "" {
					lastDone = w.id
					continue
				}
				var taskID int64
				if kind, _ := stepKeySource(w.key); kind != "pr_merge" {
					var terr error
					taskID, terr = wakeupTaskID(ctx, s.db.R, w.key, w.from)
					if terr != nil {
						s.log.WarnContext(ctx, "move thread wakeups: task lookup", "message", w.id, "key", w.key, "err", terr)
						lastDone = w.id
						continue
					}
				}
				to, err := s.findLiveSessionForT3ThreadForIssue(ctx, w.user, thread, taskID)
				if err != nil {
					s.log.WarnContext(ctx, "move thread wakeups: find successor", "message", w.id, "err", err)
					lastDone = w.id
					continue
				}
				if to > 0 {
					s.rehomeOneWakeup(ctx, w.id, w.from, to, w.user, w.key, "move thread wakeups")
				}
				lastDone = w.id
			}
			if len(list) < threadWakeupBatchMax {
				s.threadWakeupAfterID.Store(0)
			} else {
				s.threadWakeupAfterID.Store(lastDone)
			}
		}
	}
	s.rehomeWorktreeWakeups(ctx)
	s.rehomeWorktreeMergeWatches(ctx)
}

// rehomeWorktreeWakeups moves queued wakeups left on ended non-T3 sessions
// (e.g. after a transient read fault in carryOverClear or moveOrphanMessages,
// or a race between parking and SessionStart) to a live session in the same
// worktree that is not working on a different task (Audit 6044.1).
func (s *Service) rehomeWorktreeWakeups(ctx context.Context) {
	nowMS := s.nowMS()
	orphanCutoff := nowMS - orphanMessageAge.Milliseconds()
	endedCutoff := nowMS - sessionEndedAfter.Milliseconds()
	startAfter := s.worktreeWakeupAfterID.Load()
	rows, err := s.db.R.QueryContext(ctx, `SELECT m.id, m.step_key, x.id, x.user_id, x.machine, x.cwd
		FROM session_messages m JOIN agent_sessions x ON x.id = m.session_id
		WHERE m.id > ? AND m.state = 'queued' AND m.passive = 0
		  AND (m.step_key LIKE 'safety_release:%' OR m.step_key LIKE 'stage:%' OR m.step_key LIKE 'pr_merge:%' OR m.step_key LIKE 'request:%')
		  AND x.t3_thread_id = '' AND x.cwd != ''
		  AND x.ended_at IS NOT NULL AND x.ended_at > ?
		  AND EXISTS (SELECT 1 FROM agent_sessions y
			WHERE y.user_id = x.user_id AND y.machine = x.machine AND y.cwd = x.cwd AND y.id != x.id
			  AND y.t3_thread_id = ''
			  AND y.ended_at IS NULL AND y.state != ? AND y.left_alone_at IS NULL
			  AND y.last_seen_at > ?)
		ORDER BY m.id LIMIT ?`,
		startAfter, orphanCutoff, SessionEnded, endedCutoff, threadWakeupBatchMax)
	if err != nil {
		s.log.WarnContext(ctx, "move worktree wakeups: query", "err", err)
		return
	}
	type waiting struct {
		id, from, user int64
		key            string
		machine, cwd   string
	}
	var list []waiting
	for rows.Next() {
		var w waiting
		if err := rows.Scan(&w.id, &w.key, &w.from, &w.user, &w.machine, &w.cwd); err != nil {
			s.log.WarnContext(ctx, "move worktree wakeups: scan", "err", err)
			continue
		}
		list = append(list, w)
	}
	if err := rows.Err(); err != nil {
		s.log.WarnContext(ctx, "move worktree wakeups: iterate", "err", err)
	}
	rows.Close()
	if len(list) == 0 {
		if startAfter > 0 {
			s.worktreeWakeupAfterID.Store(0)
		}
		return
	}
	var lastDone int64
	for i, w := range list {
		if ctx.Err() != nil {
			if i > 0 {
				s.worktreeWakeupAfterID.Store(lastDone)
			}
			return
		}
		taskID, terr := wakeupTaskID(ctx, s.db.R, w.key, w.from)
		if terr != nil {
			s.log.WarnContext(ctx, "move worktree wakeups: task lookup", "message", w.id, "key", w.key, "err", terr)
			lastDone = w.id
			continue
		}
		to, err := s.findLiveWorktreeSuccessor(ctx, w.from, sessionWakeState{
			exists:  true,
			userID:  w.user,
			machine: w.machine,
			cwd:     w.cwd,
		}, taskID)
		if err != nil {
			s.log.WarnContext(ctx, "move worktree wakeups: find successor", "message", w.id, "err", err)
			lastDone = w.id
			continue
		}
		if to > 0 {
			s.rehomeOneWakeup(ctx, w.id, w.from, to, w.user, w.key, "move worktree wakeups")
		}
		lastDone = w.id
	}
	if len(list) < threadWakeupBatchMax {
		s.worktreeWakeupAfterID.Store(0)
	} else {
		s.worktreeWakeupAfterID.Store(lastDone)
	}
}

// rehomeWorktreeMergeWatches moves waiting non-T3 PR-merge watches left on
// ended sessions (e.g. after a transient read fault in carryOverClear or
// moveOrphanMergeWatches) to a live worktree successor (Audit 6044.1).
func (s *Service) rehomeWorktreeMergeWatches(ctx context.Context) {
	nowMS := s.nowMS()
	orphanCutoff := nowMS - orphanMessageAge.Milliseconds()
	endedCutoff := nowMS - sessionEndedAfter.Milliseconds()
	startAfter := s.worktreeWatchAfterID.Load()
	rows, err := s.db.R.QueryContext(ctx, `SELECT ms.id, ms.pr_id, ms.expires_at, x.id, x.user_id, x.machine, x.cwd, coalesce(`+effectiveSessionIssueXSQL+`, 0)
		FROM pr_merge_subscriptions ms JOIN agent_sessions x ON x.id = ms.session_id
		WHERE ms.id > ? AND ms.state = ? AND ms.t3_thread_id = '' AND ms.expires_at > ?
		  AND x.t3_thread_id = '' AND x.cwd != '' AND x.ended_at IS NOT NULL AND x.ended_at > ?
		  AND EXISTS (SELECT 1 FROM agent_sessions y
			WHERE y.user_id = x.user_id AND y.machine = x.machine AND y.cwd = x.cwd AND y.id != x.id
			  AND y.t3_thread_id = ''
			  AND y.ended_at IS NULL AND y.state != ? AND y.left_alone_at IS NULL
			  AND y.last_seen_at > ?)
		ORDER BY ms.id LIMIT ?`,
		startAfter, PRMergeSubWaiting, nowMS, orphanCutoff, SessionEnded, endedCutoff, threadWakeupBatchMax)
	if err != nil {
		s.log.WarnContext(ctx, "move worktree merge watches: query", "err", err)
		return
	}
	type waitingWatch struct {
		sub          mergeWatchTransfer
		from, user   int64
		machine, cwd string
		fromIssueID  int64
	}
	var list []waitingWatch
	for rows.Next() {
		var w waitingWatch
		if err := rows.Scan(&w.sub.id, &w.sub.prID, &w.sub.expiresAt, &w.from, &w.user, &w.machine, &w.cwd, &w.fromIssueID); err != nil {
			s.log.WarnContext(ctx, "move worktree merge watches: scan", "err", err)
			continue
		}
		w.sub.fromSessionID = w.from
		list = append(list, w)
	}
	if err := rows.Err(); err != nil {
		s.log.WarnContext(ctx, "move worktree merge watches: iterate", "err", err)
	}
	rows.Close()
	if len(list) == 0 {
		if startAfter > 0 {
			s.worktreeWatchAfterID.Store(0)
		}
		return
	}
	var lastDone int64
	for i, w := range list {
		if ctx.Err() != nil {
			if i > 0 {
				s.worktreeWatchAfterID.Store(lastDone)
			}
			return
		}
		to, err := s.findLiveWorktreeSuccessor(ctx, w.from, sessionWakeState{
			exists:  true,
			userID:  w.user,
			machine: w.machine,
			cwd:     w.cwd,
		}, w.fromIssueID)
		if err != nil {
			s.log.WarnContext(ctx, "move worktree merge watches: find successor", "subscription", w.sub.id, "err", err)
			lastDone = w.sub.id
			continue
		}
		if to > 0 {
			if err := s.write(ctx, SystemActor(), func(t *tx) error {
				return s.transferPRMergeWatches(ctx, t, w.user, to, []mergeWatchTransfer{w.sub})
			}); err != nil {
				s.log.WarnContext(ctx, "move worktree merge watches: write", "subscription", w.sub.id, "err", err)
			}
		}
		lastDone = w.sub.id
	}
	if len(list) < threadWakeupBatchMax {
		s.worktreeWatchAfterID.Store(0)
	} else {
		s.worktreeWatchAfterID.Store(lastDone)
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
		var issueID, project int64
		if err := s.db.R.QueryRowContext(ctx, `SELECT r.issue_id, i.project_id FROM structured_stage_runs r JOIN issues i ON i.id = r.issue_id WHERE r.id = ?`, id).
			Scan(&issueID, &project); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, 0, nil
			}
			return false, 0, err
		}
		if ok, err := s.sessionCanSeeIssue(ctx, userID, project, issueID); err != nil || !ok {
			return false, 0, err
		}
		current, err = s.stageMessageCurrent(ctx, stepKey)
		if err != nil || !current {
			return false, 0, err
		}
		// An abort notice leaves no stage to rebind.
		if parts := strings.Split(stepKey, ":"); len(parts) >= 3 && parts[2] == "aborted" {
			return true, 0, nil
		}
		return true, issueID, nil
	case "request":
		var projectID, issueID int64
		var state string
		var decidedAt sql.NullInt64
		if err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(project_id, 0), coalesce(issue_id, 0), state, decided_at FROM requests WHERE id = ?`, id).
			Scan(&projectID, &issueID, &state, &decidedAt); err != nil {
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
		// For versioned decision messages (request:<id>:decided:<decidedMS>),
		// require a decided state with matching decided_at so a re-run command
		// rejects obsolete queued decisions while plain "request:<id>" stays a
		// resource/access check for tryTellDecision (c12238).
		if parts := strings.Split(stepKey, ":"); len(parts) >= 4 && parts[2] == "decided" {
			wantTS, perr := strconv.ParseInt(parts[3], 10, 64)
			if perr != nil {
				return false, 0, nil
			}
			if !slices.Contains(decidedStates, state) {
				return false, 0, nil
			}
			if wantTS > 0 {
				if !decidedAt.Valid || decidedAt.Int64 != wantTS {
					return false, 0, nil
				}
			} else if decidedAt.Valid {
				return false, 0, nil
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
		  AND (x.id IS NULL OR x.ended_at IS NOT NULL OR x.state = ? OR (x.t3_thread_id != '' AND x.left_alone_at IS NULL AND NOT `+isCurrentT3ThreadHeadXSQL+`))
		  AND EXISTS (SELECT 1 FROM agent_sessions y WHERE y.user_id = r.user_id
			AND y.ended_at IS NULL AND y.state != ? AND y.left_alone_at IS NULL
			AND `+isCurrentT3ThreadHeadYSQL+`
			AND ((y.t3_thread_id != '' AND y.last_seen_at > ?) OR (y.t3_thread_id = '' AND y.last_seen_at > ?))
			AND (
				(x.id IS NOT NULL AND x.t3_thread_id != '' AND y.t3_thread_id = x.t3_thread_id
					AND (r.issue_id IS NULL OR `+effectiveSessionIssueYSQL+` IS NULL OR `+effectiveSessionIssueYSQL+` = r.issue_id))
				OR (x.id IS NOT NULL AND x.t3_thread_id = '' AND x.cwd != ''
					AND y.t3_thread_id = '' AND y.machine = x.machine AND y.cwd = x.cwd AND y.id != x.id
					AND (`+effectiveSessionIssueYSQL+` IS NULL OR (coalesce(r.issue_id, `+effectiveSessionIssueXSQL+`) IS NOT NULL AND `+effectiveSessionIssueYSQL+` = coalesce(r.issue_id, `+effectiveSessionIssueXSQL+`))))
				OR (x.id IS NULL AND r.issue_id IS NOT NULL AND `+effectiveSessionIssueYSQL+` = r.issue_id)
			))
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
