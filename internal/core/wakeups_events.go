package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/stages"
)

// t3WakeupAfter is how long an idle, non-ended T3 Code thread remains eligible
// for event-driven wakeups (request decisions, safety release, stage abort, PR
// merge subscriptions). T3 threads persist across days without sending idle
// heartbeats, unlike terminal sessions which lapse after sessionEndedAfter (24h).
const t3WakeupAfter = 7 * 24 * time.Hour

// maxIssueWakeSessions caps how many sessions liveSessionsForIssue returns.
const maxIssueWakeSessions = 20

// Bounds on the in-memory retry queue for event-driven wakeups that fail on a
// transient DB fault before queueing a session_messages row (Audit 5923.2).
const (
	pendingWakeupMaxItems = 256
	pendingWakeupTTL      = 24 * time.Hour
	pendingWakeupMaxTries = 30
)

type pendingEventWakeup struct {
	key       string
	createdAt int64
	tries     int
	run       func(ctx context.Context) bool
}

func (s *Service) enqueuePendingWakeup(key string, run func(ctx context.Context) bool) {
	if key == "" || run == nil {
		return
	}
	now := s.nowMS()
	s.pendingWakeupsMu.Lock()
	defer s.pendingWakeupsMu.Unlock()
	for i := range s.pendingWakeups {
		if s.pendingWakeups[i].key == key {
			s.pendingWakeups[i].run = run
			return
		}
	}
	if len(s.pendingWakeups) >= pendingWakeupMaxItems {
		s.log.Warn("pending wakeup retry queue full; dropping oldest", "dropped_key", s.pendingWakeups[0].key, "max", pendingWakeupMaxItems)
		s.pendingWakeups = s.pendingWakeups[1:]
	}
	s.pendingWakeups = append(s.pendingWakeups, pendingEventWakeup{
		key:       key,
		createdAt: now,
		run:       run,
	})
}

// retryPendingEventWakeups retries event-driven wakeups that previously failed
// on a transient DB error (Audit 5923.2). Called from repostQueuedNews.
func (s *Service) retryPendingEventWakeups(ctx context.Context) {
	s.pendingWakeupsMu.Lock()
	if len(s.pendingWakeups) == 0 {
		s.pendingWakeupsMu.Unlock()
		return
	}
	batch := s.pendingWakeups
	s.pendingWakeups = nil
	s.pendingWakeupsMu.Unlock()

	now := s.nowMS()
	ttlMS := pendingWakeupTTL.Milliseconds()
	var keep []pendingEventWakeup
	for _, item := range batch {
		if ctx.Err() != nil {
			keep = append(keep, item)
			continue
		}
		if now-item.createdAt > ttlMS || item.tries >= pendingWakeupMaxTries {
			s.log.WarnContext(ctx, "pending wakeup retry expired", "key", item.key, "tries", item.tries)
			continue
		}
		item.tries++
		if !item.run(ctx) {
			if item.tries < pendingWakeupMaxTries && s.nowMS()-item.createdAt <= ttlMS {
				keep = append(keep, item)
			} else {
				s.log.WarnContext(ctx, "pending wakeup retry exhausted", "key", item.key, "tries", item.tries)
			}
		}
	}
	if len(keep) == 0 {
		return
	}
	s.pendingWakeupsMu.Lock()
	defer s.pendingWakeupsMu.Unlock()
	existing := make(map[string]bool, len(s.pendingWakeups))
	for _, cur := range s.pendingWakeups {
		existing[cur.key] = true
	}
	for _, item := range keep {
		if existing[item.key] {
			continue
		}
		if len(s.pendingWakeups) >= pendingWakeupMaxItems {
			s.log.WarnContext(ctx, "pending wakeup retry queue full on requeue; dropping", "key", item.key)
			continue
		}
		s.pendingWakeups = append(s.pendingWakeups, item)
		existing[item.key] = true
	}
}

func sessionWithinWakeupWindow(lastSeenMS, nowMS int64, hasT3 bool) bool {
	if hasT3 {
		return nowMS-lastSeenMS < t3WakeupAfter.Milliseconds()
	}
	return nowMS-lastSeenMS < sessionEndedAfter.Milliseconds()
}

// threadKey uniquely identifies a logical T3 Code conversation for a user across
// session reconnects (WP-2737, Audit 6016.1).
type threadKey struct {
	userID int64
	thread string
}

// worktreeKey uniquely identifies a user's worktree on a machine so ended
// non-T3 sessions can hand wakeups to a later restart in the same checkout
// without duplicating across older ended rows (WP-2737, Audit 6036.2).
type worktreeKey struct {
	userID  int64
	machine string
	cwd     string
}

// sessionWakeState summarizes a session's liveness and delivery eligibility in
// one authoritative DB read so callers never conflate "explicitly ended" with
// "quiet past 24h" or "left alone" (WP-2737, c11783, 5842.4).
type sessionWakeState struct {
	exists     bool
	userID     int64
	lastSeen   int64
	endedAt    int64 // 0 when ended_at IS NULL
	ended      bool  // missing, ended_at IS NOT NULL, or state == SessionEnded
	leftAlone  bool  // left_alone_at IS NOT NULL
	superseded bool  // open T3 session superseded by a newer open session on the same (user_id, t3_thread_id)
	machine    string
	cwd        string
	issueID    int64
	t3Thread   string // canonical cleanT3ThreadID(t3_thread_id)
	pushLive   bool   // !ended && !leftAlone && !superseded && within wakeup window (7d T3 / 24h non-T3)
}

// worktreeRestartable reports whether an ended non-T3 session can still hand
// queued wakeups to a later session starting in the same worktree via
// moveOrphanMessages (within orphanMessageAge of ended_at).
func (st sessionWakeState) worktreeRestartable(nowMS int64) bool {
	return st.exists && st.ended && st.t3Thread == "" && st.cwd != "" &&
		st.endedAt > nowMS-orphanMessageAge.Milliseconds()
}

// Compile-time SQL scalar expressions for a session's effective task: an open
// agent_runs row takes precedence over agent_sessions.issue_id so a session
// actively working on a different task never receives another task's worktree,
// stage, safety, or request wakeup (Audit 6051.1, Audit 6062.1, Audit 6062.4).
// Kept as compile-time constants (one per table alias) so SQL queries stay
// static strings under gosec G202.
const (
	effectiveSessionIssueAgentSessionsSQL = `coalesce((SELECT ar.issue_id FROM agent_runs ar WHERE ar.session_id = agent_sessions.id AND ar.ended_at IS NULL ORDER BY ar.started_at DESC, ar.id DESC LIMIT 1), agent_sessions.issue_id)`
	effectiveSessionIssueXSQL             = `coalesce((SELECT ar.issue_id FROM agent_runs ar WHERE ar.session_id = x.id AND ar.ended_at IS NULL ORDER BY ar.started_at DESC, ar.id DESC LIMIT 1), x.issue_id)`
	effectiveSessionIssueYSQL             = `coalesce((SELECT ar.issue_id FROM agent_runs ar WHERE ar.session_id = y.id AND ar.ended_at IS NULL ORDER BY ar.started_at DESC, ar.id DESC LIMIT 1), y.issue_id)`
	effectiveSessionIssueSSQL             = `coalesce((SELECT ar.issue_id FROM agent_runs ar WHERE ar.session_id = s.id AND ar.ended_at IS NULL ORDER BY ar.started_at DESC, ar.id DESC LIMIT 1), s.issue_id)`
	effectiveSessionIssueCurSQL           = `coalesce((SELECT ar.issue_id FROM agent_runs ar WHERE ar.session_id = cur.id AND ar.ended_at IS NULL ORDER BY ar.started_at DESC, ar.id DESC LIMIT 1), cur.issue_id)`
	effectiveSessionIssuePrevSQL          = `coalesce((SELECT ar.issue_id FROM agent_runs ar WHERE ar.session_id = prev.id AND ar.ended_at IS NULL ORDER BY ar.started_at DESC, ar.id DESC LIMIT 1), prev.issue_id)`

	// isCurrentT3ThreadHead*SQL matches non-T3 sessions and, for T3-bound
	// sessions, ONLY the single newest non-ended row on (user_id, t3_thread_id)
	// ordered by (last_seen_at DESC, id DESC). Older un-ended rows on the same
	// T3 thread (e.g. non-Claude CLI registrations without SessionEnd) are
	// superseded and must never be treated as the thread's current state,
	// bypassing a newer session working on another task or marked left_alone
	// (WP-2737, Audit 6265.2).
	isCurrentT3ThreadHeadAgentSessionsSQL = `(agent_sessions.t3_thread_id = '' OR agent_sessions.id = (SELECT h.id FROM agent_sessions h WHERE h.user_id = agent_sessions.user_id AND h.t3_thread_id = agent_sessions.t3_thread_id AND h.ended_at IS NULL AND h.state != 'ended' ORDER BY h.last_seen_at DESC, h.id DESC LIMIT 1))`
	isCurrentT3ThreadHeadXSQL             = `(x.t3_thread_id = '' OR x.id = (SELECT h.id FROM agent_sessions h WHERE h.user_id = x.user_id AND h.t3_thread_id = x.t3_thread_id AND h.ended_at IS NULL AND h.state != 'ended' ORDER BY h.last_seen_at DESC, h.id DESC LIMIT 1))`
	isCurrentT3ThreadHeadYSQL             = `(y.t3_thread_id = '' OR y.id = (SELECT h.id FROM agent_sessions h WHERE h.user_id = y.user_id AND h.t3_thread_id = y.t3_thread_id AND h.ended_at IS NULL AND h.state != 'ended' ORDER BY h.last_seen_at DESC, h.id DESC LIMIT 1))`
	isCurrentT3ThreadHeadSSQL             = `(s.t3_thread_id = '' OR s.id = (SELECT h.id FROM agent_sessions h WHERE h.user_id = s.user_id AND h.t3_thread_id = s.t3_thread_id AND h.ended_at IS NULL AND h.state != 'ended' ORDER BY h.last_seen_at DESC, h.id DESC LIMIT 1))`
	isCurrentT3ThreadHeadCurSQL           = `(cur.t3_thread_id = '' OR cur.id = (SELECT h.id FROM agent_sessions h WHERE h.user_id = cur.user_id AND h.t3_thread_id = cur.t3_thread_id AND h.ended_at IS NULL AND h.state != 'ended' ORDER BY h.last_seen_at DESC, h.id DESC LIMIT 1))`
	isCurrentT3ThreadHeadPrevSQL          = `(prev.t3_thread_id = '' OR prev.id = (SELECT h.id FROM agent_sessions h WHERE h.user_id = prev.user_id AND h.t3_thread_id = prev.t3_thread_id AND h.ended_at IS NULL AND h.state != 'ended' ORDER BY h.last_seen_at DESC, h.id DESC LIMIT 1))`

	// inheritedDecisionMatch*SQL enforces one canonical channel and effective-task
	// isolation rule across pull-side decision delivery (decisionSessionScopeSQL
	// and pendingSessionsForMachine) matching push-side findRequestSuccessorSession
	// and retryOrphanedDecisions (WP-2737, Audit 6062.2, Audit 6265.1):
	//   - Ended/superseded T3 asker (prev.t3_thread_id != ''): only the current
	//     thread head on the exact same T3 thread whose effective issue is NULL
	//     or matches the request's issue (or when the request has no issue).
	//   - Ended non-T3 asker (prev.t3_thread_id = ''): only a non-T3 session in
	//     the same worktree (machine + cwd) whose effective issue is NULL or
	//     matches the request's effective issue (coalesce(r.issue_id,
	//     prev's effective issue), so requests filed without --issue on a
	//     task-bound session still inherit onto a same-task restart while
	//     genuinely unbound requests from an unbound session never leak onto
	//     a session actively working on a task; Audit 6318.1).
	inheritedDecisionMatchRCurSQL   = `((prev.t3_thread_id != '' AND cur.t3_thread_id = prev.t3_thread_id AND ` + isCurrentT3ThreadHeadCurSQL + ` AND (r.issue_id IS NULL OR ` + effectiveSessionIssueCurSQL + ` IS NULL OR ` + effectiveSessionIssueCurSQL + ` = r.issue_id)) OR (prev.t3_thread_id = '' AND cur.t3_thread_id = '' AND cur.cwd != '' AND prev.machine = cur.machine AND prev.cwd = cur.cwd AND (` + effectiveSessionIssueCurSQL + ` IS NULL OR (coalesce(r.issue_id, ` + effectiveSessionIssuePrevSQL + `) IS NOT NULL AND ` + effectiveSessionIssueCurSQL + ` = coalesce(r.issue_id, ` + effectiveSessionIssuePrevSQL + `)))))`
	inheritedDecisionMatchReqCurSQL = `((prev.t3_thread_id != '' AND cur.t3_thread_id = prev.t3_thread_id AND ` + isCurrentT3ThreadHeadCurSQL + ` AND (requests.issue_id IS NULL OR ` + effectiveSessionIssueCurSQL + ` IS NULL OR ` + effectiveSessionIssueCurSQL + ` = requests.issue_id)) OR (prev.t3_thread_id = '' AND cur.t3_thread_id = '' AND cur.cwd != '' AND prev.machine = cur.machine AND prev.cwd = cur.cwd AND (` + effectiveSessionIssueCurSQL + ` IS NULL OR (coalesce(requests.issue_id, ` + effectiveSessionIssuePrevSQL + `) IS NOT NULL AND ` + effectiveSessionIssueCurSQL + ` = coalesce(requests.issue_id, ` + effectiveSessionIssuePrevSQL + `)))))`
	inheritedDecisionMatchRSSQL     = `((prev.t3_thread_id != '' AND s.t3_thread_id = prev.t3_thread_id AND ` + isCurrentT3ThreadHeadSSQL + ` AND (r.issue_id IS NULL OR ` + effectiveSessionIssueSSQL + ` IS NULL OR ` + effectiveSessionIssueSSQL + ` = r.issue_id)) OR (prev.t3_thread_id = '' AND s.t3_thread_id = '' AND s.cwd != '' AND prev.machine = s.machine AND prev.cwd = s.cwd AND (` + effectiveSessionIssueSSQL + ` IS NULL OR (coalesce(r.issue_id, ` + effectiveSessionIssuePrevSQL + `) IS NOT NULL AND ` + effectiveSessionIssueSSQL + ` = coalesce(r.issue_id, ` + effectiveSessionIssuePrevSQL + `)))))`
)

// readSessionWakeState loads sessionID's wake state in one query. A missing
// session returns (sessionWakeState{ended: true}, nil); DB read errors are
// returned so callers never mistake a transient fault for an ended session
// (Audit 5923.1, 5900.4).
func (s *Service) readSessionWakeState(ctx context.Context, sessionID int64) (sessionWakeState, error) {
	if sessionID <= 0 {
		return sessionWakeState{ended: true}, nil
	}
	var userID, lastSeen, issueID int64
	var notHead int
	var state, rawT3, machine, cwd string
	var endedAt, leftAlone sql.NullInt64
	if err := s.db.R.QueryRowContext(ctx, `SELECT user_id, state, last_seen_at, ended_at, left_alone_at, t3_thread_id, machine, cwd, coalesce(`+effectiveSessionIssueAgentSessionsSQL+`, 0), CASE WHEN `+isCurrentT3ThreadHeadAgentSessionsSQL+` THEN 0 ELSE 1 END FROM agent_sessions WHERE id = ?`, sessionID).
		Scan(&userID, &state, &lastSeen, &endedAt, &leftAlone, &rawT3, &machine, &cwd, &issueID, &notHead); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return sessionWakeState{ended: true}, nil
		}
		return sessionWakeState{}, err
	}
	t3 := cleanT3ThreadID(rawT3)
	ended := endedAt.Valid || state == SessionEnded
	left := leftAlone.Valid
	superseded := !ended && t3 != "" && notHead == 1
	pushLive := !ended && !left && !superseded && sessionWithinWakeupWindow(lastSeen, s.nowMS(), t3 != "")
	return sessionWakeState{
		exists:     true,
		userID:     userID,
		lastSeen:   lastSeen,
		endedAt:    endedAt.Int64,
		ended:      ended,
		leftAlone:  left,
		superseded: superseded,
		machine:    machine,
		cwd:        cwd,
		issueID:    issueID,
		t3Thread:   t3,
		pushLive:   pushLive,
	}, nil
}

// findLiveWorktreeSuccessor returns the newest push-live non-T3 session owned
// by st.userID in the same worktree (machine + cwd) eligible to inherit an
// ended non-T3 session's worktree wakeups or merge watches (Audit 6051.2,
// Audit 6051.3):
//   - Only non-T3 sessions qualify (never deliver a non-T3 worktree wakeup or
//     merge watch into a T3 Code thread sharing the cwd).
//   - An unbound candidate (no open agent_runs and issue_id IS NULL) always
//     qualifies (plain worktree restart).
//   - A task-bound candidate qualifies only when issueID > 0 matches its
//     effective task; an unbound wakeup/watch (issueID == 0) never moves onto
//     a session actively working on a task.
func (s *Service) findLiveWorktreeSuccessor(ctx context.Context, fromID int64, st sessionWakeState, issueID int64) (int64, error) {
	if !st.exists || st.userID <= 0 || st.cwd == "" || st.t3Thread != "" {
		return 0, nil
	}
	nowMS := s.nowMS()
	endedCutoff := nowMS - sessionEndedAfter.Milliseconds()
	rows, err := s.db.R.QueryContext(ctx, `SELECT id FROM agent_sessions
		WHERE user_id = ? AND machine = ? AND cwd = ? AND id != ?
		  AND t3_thread_id = ''
		  AND (`+effectiveSessionIssueAgentSessionsSQL+` IS NULL OR (? > 0 AND `+effectiveSessionIssueAgentSessionsSQL+` = ?))
		  AND ended_at IS NULL AND state != ? AND left_alone_at IS NULL
		  AND last_seen_at > ?
		ORDER BY CASE WHEN ? > 0 AND `+effectiveSessionIssueAgentSessionsSQL+` = ? THEN 0 ELSE 1 END, last_seen_at DESC, id DESC LIMIT 10`,
		st.userID, st.machine, st.cwd, fromID, issueID, issueID, SessionEnded, endedCutoff, issueID, issueID)
	if err != nil {
		return 0, err
	}
	var cands []int64
	var firstErr error
	for rows.Next() {
		var sid int64
		if serr := rows.Scan(&sid); serr != nil {
			if firstErr == nil {
				firstErr = serr
			}
			continue
		}
		if sid > 0 {
			cands = append(cands, sid)
		}
	}
	if rerr := rows.Err(); rerr != nil && firstErr == nil {
		firstErr = rerr
	}
	rows.Close()
	if firstErr != nil {
		return 0, firstErr
	}
	for _, sid := range cands {
		candSt, lerr := s.readSessionWakeState(ctx, sid)
		if lerr != nil {
			return 0, lerr
		}
		if candSt.pushLive && candSt.t3Thread == "" {
			return sid, nil
		}
	}
	return 0, nil
}

// sessionCanSeeIssue checks that sessionID's owner is an active user with read
// visibility on projectID/issueID. Transient DB errors are returned rather than
// folded into false so callers can retry rather than silently drop wakeups.
func (s *Service) sessionCanSeeIssue(ctx context.Context, userID, projectID, issueID int64) (bool, error) {
	if userID <= 0 {
		return false, nil
	}
	u, err := s.userByID(ctx, s.db.R, userID)
	if err != nil {
		if errors.Is(err, ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if u == nil || u.Disabled {
		return false, nil
	}
	a := &Actor{User: u}
	var firstErr error
	if projectID != 0 {
		r, err := s.projectRole(ctx, s.db.R, a, projectID)
		if err != nil {
			firstErr = err
		} else if r > RoleNone {
			return true, nil
		}
	}
	if issueID != 0 {
		r, err := s.shareRole(ctx, s.db.R, userID, issueID)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
		} else if r > RoleNone {
			return true, nil
		}
	}
	return false, firstErr
}

// liveSessionsForIssue returns live, non-left-alone sessions currently bound to
// issueID whose owners can see the issue, optionally filtered to onlyUserID
// (> 0), preferring T3-bound sessions and newest activity first (WP-2737). It
// returns at most maxIssueWakeSessions, counted after the visibility check so
// sessions whose owners can't see the issue never crowd out those who can.
// Any DB read failure is returned so callers can schedule a retry instead of
// treating the fault as "no live sessions" (Audit 5923.2).
func (s *Service) liveSessionsForIssue(ctx context.Context, issueID, projectID, onlyUserID int64) ([]int64, error) {
	if issueID <= 0 {
		return nil, nil
	}
	if onlyUserID > 0 {
		ok, err := s.sessionCanSeeIssue(ctx, onlyUserID, projectID, issueID)
		if err != nil {
			s.log.WarnContext(ctx, "live sessions for issue: permission check", "issue", issueID, "user", onlyUserID, "err", err)
			return nil, err
		}
		if !ok {
			return nil, nil
		}
	}
	nowMS := s.nowMS()
	endedCutoff := nowMS - sessionEndedAfter.Milliseconds()
	t3Cutoff := nowMS - t3WakeupAfter.Milliseconds()
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, user_id FROM agent_sessions
		WHERE `+effectiveSessionIssueAgentSessionsSQL+` = ? AND (? = 0 OR user_id = ?) AND ended_at IS NULL AND state != ? AND left_alone_at IS NULL
		  AND `+isCurrentT3ThreadHeadAgentSessionsSQL+`
		  AND ((t3_thread_id != '' AND last_seen_at > ?) OR last_seen_at > ?)
		ORDER BY CASE WHEN t3_thread_id != '' THEN 0 ELSE 1 END, last_seen_at DESC, id DESC`,
		issueID, onlyUserID, onlyUserID, SessionEnded, t3Cutoff, endedCutoff)
	if err != nil {
		s.log.WarnContext(ctx, "live sessions for issue: query", "issue", issueID, "err", err)
		return nil, err
	}
	type candidate struct {
		sid int64
		uid int64
	}
	var cands []candidate
	var firstErr error
	for rows.Next() {
		var c candidate
		if serr := rows.Scan(&c.sid, &c.uid); serr != nil {
			s.log.WarnContext(ctx, "live sessions for issue: scan", "issue", issueID, "err", serr)
			if firstErr == nil {
				firstErr = serr
			}
			continue
		}
		cands = append(cands, c)
	}
	if rerr := rows.Err(); rerr != nil {
		s.log.WarnContext(ctx, "live sessions for issue: iterate", "issue", issueID, "err", rerr)
		if firstErr == nil {
			firstErr = rerr
		}
	}
	rows.Close()
	if firstErr != nil {
		return nil, firstErr
	}

	var out []int64
	if onlyUserID > 0 {
		for _, c := range cands[:min(len(cands), maxIssueWakeSessions)] {
			out = append(out, c.sid)
		}
		return out, nil
	}
	canSee := make(map[int64]bool, len(cands))
	checked := make(map[int64]bool, len(cands))
	for _, c := range cands {
		if !checked[c.uid] {
			ok, perr := s.sessionCanSeeIssue(ctx, c.uid, projectID, issueID)
			if perr != nil {
				s.log.WarnContext(ctx, "live sessions for issue: permission check", "issue", issueID, "user", c.uid, "err", perr)
				return nil, perr
			}
			checked[c.uid] = true
			canSee[c.uid] = ok
		}
		if canSee[c.uid] {
			out = append(out, c.sid)
			if len(out) == maxIssueWakeSessions {
				break
			}
		}
	}
	return out, nil
}

func (s *Service) issueAssigneeIDs(ctx context.Context, issueID int64) ([]int64, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT user_id FROM issue_assignees WHERE issue_id = ? ORDER BY user_id ASC`, issueID)
	if err != nil {
		return nil, err
	}
	var assignees []int64
	for rows.Next() {
		var uid int64
		if serr := rows.Scan(&uid); serr != nil {
			rows.Close()
			return nil, serr
		}
		if uid > 0 {
			assignees = append(assignees, uid)
		}
	}
	if rerr := rows.Err(); rerr != nil {
		rows.Close()
		return nil, rerr
	}
	rows.Close()
	return assignees, nil
}

// scopedLiveSessionsForIssue narrows issue-level wakeups to the issue's owning
// user (assignee first, then acting person) so releasing a hold or aborting an
// unassigned workflow does not interrupt unrelated collaborators' sessions
// (Audit 5842.5). If neither has a live session, it wakes at most the single
// newest live session bound to the issue.
func (s *Service) scopedLiveSessionsForIssue(ctx context.Context, issueID, projectID, actorUserID int64) ([]int64, error) {
	assignees, err := s.issueAssigneeIDs(ctx, issueID)
	if err != nil {
		return nil, err
	}
	if len(assignees) > 0 {
		var out []int64
		seen := map[int64]bool{}
		for _, uid := range assignees {
			sids, err := s.liveSessionsForIssue(ctx, issueID, projectID, uid)
			if err != nil {
				return nil, err
			}
			for _, sid := range sids {
				if !seen[sid] {
					seen[sid] = true
					out = append(out, sid)
				}
			}
		}
		if len(out) > 0 {
			return out, nil
		}
	}
	if actorUserID > 0 {
		sids, err := s.liveSessionsForIssue(ctx, issueID, projectID, actorUserID)
		if err != nil {
			return nil, err
		}
		if len(sids) > 0 {
			return sids, nil
		}
	}
	sids, err := s.liveSessionsForIssue(ctx, issueID, projectID, 0)
	if err != nil {
		return nil, err
	}
	if len(sids) > 0 {
		return sids[:1], nil
	}
	return nil, nil
}

// findRequestSuccessorSession locates a live successor session for r when r's
// original asking session is missing or ended, enforcing strict channel
// isolation (WP-2737, Audit 6051.1, Audit 6051.3, Audit 6062.2):
//   - T3 asking session (non-empty t3_thread_id): only a live session of
//     r.userID on the exact same T3 thread that is not working on a different
//     issue. Never crosses to another T3 thread in the same cwd/issue or to a
//     non-T3 session.
//   - Non-T3 asking session (empty t3_thread_id): only a live non-T3 worktree
//     successor of r.userID in the same (machine, cwd) via
//     findLiveWorktreeSuccessor (never crosses into a T3 thread, and respects
//     effectiveSessionIssueAgentSessionsSQL).
//   - Sessionless request (r.sessionID NULL or asking session row deleted):
//     when r is bound to an issue, a live session of r.userID whose effective
//     issue matches r.issueID (preferring valid T3 threads over non-T3).
func (s *Service) findRequestSuccessorSession(ctx context.Context, r *Request) (int64, error) {
	if r == nil || r.userID <= 0 {
		return 0, nil
	}
	var reqIssue int64
	if r.issueID.Valid {
		reqIssue = r.issueID.Int64
	}
	if r.sessionID.Valid && r.sessionID.Int64 > 0 {
		var machine, cwd, rawT3 string
		var askerIssue int64
		err := s.db.R.QueryRowContext(ctx, `SELECT machine, cwd, t3_thread_id, coalesce(`+effectiveSessionIssueAgentSessionsSQL+`, 0) FROM agent_sessions WHERE id = ?`, r.sessionID.Int64).
			Scan(&machine, &cwd, &rawT3, &askerIssue)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		if err == nil {
			if rawT3 != "" {
				askerT3 := cleanT3ThreadID(rawT3)
				if askerT3 == "" {
					return 0, nil
				}
				return s.findLiveSessionForT3ThreadForIssue(ctx, r.userID, askerT3, reqIssue)
			}
			if cwd == "" {
				return 0, nil
			}
			effIssue := reqIssue
			if effIssue == 0 {
				effIssue = askerIssue
			}
			return s.findLiveWorktreeSuccessor(ctx, r.sessionID.Int64, sessionWakeState{
				exists:  true,
				userID:  r.userID,
				machine: machine,
				cwd:     cwd,
			}, effIssue)
		}
	}
	if reqIssue <= 0 {
		return 0, nil
	}
	nowMS := s.nowMS()
	endedCutoff := nowMS - sessionEndedAfter.Milliseconds()
	t3Cutoff := nowMS - t3WakeupAfter.Milliseconds()
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, t3_thread_id FROM agent_sessions
		WHERE user_id = ? AND `+effectiveSessionIssueAgentSessionsSQL+` = ?
		  AND ended_at IS NULL AND state != ? AND left_alone_at IS NULL
		  AND `+isCurrentT3ThreadHeadAgentSessionsSQL+`
		  AND ((t3_thread_id != '' AND last_seen_at > ?) OR (t3_thread_id = '' AND last_seen_at > ?))
		ORDER BY CASE WHEN t3_thread_id != '' THEN 0 ELSE 1 END, last_seen_at DESC, id DESC LIMIT 10`,
		r.userID, reqIssue, SessionEnded, t3Cutoff, endedCutoff)
	if err != nil {
		return 0, err
	}
	type cand struct {
		sid   int64
		rawT3 string
	}
	var cands []cand
	var firstErr error
	for rows.Next() {
		var c cand
		if serr := rows.Scan(&c.sid, &c.rawT3); serr != nil {
			if firstErr == nil {
				firstErr = serr
			}
			continue
		}
		if c.sid > 0 {
			cands = append(cands, c)
		}
	}
	if rerr := rows.Err(); rerr != nil && firstErr == nil {
		firstErr = rerr
	}
	rows.Close()
	if firstErr != nil {
		return 0, firstErr
	}
	for _, c := range cands {
		if c.rawT3 != "" && cleanT3ThreadID(c.rawT3) == "" {
			continue
		}
		st, lerr := s.readSessionWakeState(ctx, c.sid)
		if lerr != nil {
			return 0, lerr
		}
		if st.pushLive {
			return c.sid, nil
		}
	}
	return 0, nil
}

// onRequestUpdatedWakeup dispatches request decision wakeups from the event bus
// whenever a request reaches a decided state (DecideRequest, finishApply,
// returnFailedRun, markRequestConvertedTx; WP-2737).
func (s *Service) onRequestUpdatedWakeup(ctx context.Context, e *Event) {
	if e == nil || e.Kind != EvRequestUpdated {
		return
	}
	state, _ := e.Data["state"].(string)
	if !slices.Contains(decidedStates, state) {
		return
	}
	id := dataInt(e, "request")
	if id == 0 {
		return
	}
	s.tellDecision(ctx, id)
}

func cloneWakeupEvent(e *Event) *Event {
	cp := *e
	if e.Data != nil {
		cp.Data = maps.Clone(e.Data)
		if sids, ok := dataIntSlice(e, "session_ids"); ok && len(sids) > 0 {
			cp.Data["session_ids"] = sids
		}
		if aids, ok := dataIntSlice(e, "author_session_ids"); ok && len(aids) > 0 {
			cp.Data["author_session_ids"] = aids
		}
	}
	return &cp
}

func cloneWakeupActor(a *Actor) *Actor {
	if a == nil {
		return nil
	}
	cp := *a
	if a.User != nil {
		u := *a.User
		cp.User = &u
	}
	return &cp
}

// onSafetyReleasedWakeup wakes live sessions/T3 threads bound to an issue when
// a direct person lifts its safety hold via wp safety release or wp review (WP-2737).
func (s *Service) onSafetyReleasedWakeup(ctx context.Context, actor *Actor, e *Event) {
	if e == nil || e.Kind != EvProjectUpdated || e.Field != "safety_released" || e.IssueID == 0 {
		return
	}
	if !isDirectPerson(actor) {
		return
	}
	// Stabilize the hash once so any retry uses the same idempotent step_key.
	hash, _ := e.Data["hash"].(string)
	if strings.TrimSpace(hash) == "" {
		hash = strconv.FormatInt(s.nowMS(), 10)
	}
	if !s.deliverSafetyReleasedWakeup(ctx, actor, e, hash) {
		actorCopy := cloneWakeupActor(actor)
		evCopy := cloneWakeupEvent(e)
		retryKey := fmt.Sprintf("safety_release:%d:%s", e.IssueID, hash)
		s.enqueuePendingWakeup(retryKey, func(rctx context.Context) bool {
			return s.deliverSafetyReleasedWakeup(rctx, actorCopy, evCopy, hash)
		})
	}
}

func (s *Service) deliverSafetyReleasedWakeup(ctx context.Context, actor *Actor, e *Event, hash string) bool {
	// A retry may run hours after the release, and the task be held again.
	ts, err := s.IssueSafety(ctx, s.db.R, e.IssueID)
	if err != nil {
		s.log.WarnContext(ctx, "safety release wakeup: read task safety failed; will retry", "issue", e.IssueID, "err", err)
		return false
	}
	if safetyBlocks(ts) {
		s.log.InfoContext(ctx, "safety release wakeup: task is held again; dropping", "issue", e.IssueID)
		return true
	}
	sessions, parked, err := s.issueWakeTargets(ctx, e.IssueID, e.ProjectID, actor.ID())
	if err != nil {
		s.log.WarnContext(ctx, "safety release wakeup: lookup wake targets failed; will retry", "issue", e.IssueID, "err", err)
		return false
	}
	if len(sessions)+len(parked) == 0 {
		s.log.DebugContext(ctx, "safety release wakeup: no bound sessions", "issue", e.IssueID)
		return true
	}
	issueKey := strings.TrimSpace(e.IssueKey)
	if issueKey == "" {
		_ = s.db.R.QueryRowContext(ctx, `SELECT p.key || '-' || i.number FROM issues i JOIN projects p ON p.id = i.project_id WHERE i.id = ?`, e.IssueID).Scan(&issueKey)
	}
	if issueKey == "" {
		issueKey = fmt.Sprintf("issue #%d", e.IssueID)
	}
	who := actorDisplayName(actor)
	via, _ := e.Data["via"].(string)
	prevVerdict, _ := e.Data["previous_verdict"].(string)
	var body string
	switch {
	case via == "review" && prevVerdict == SafetyPending:
		body = fmt.Sprintf("%s reviewed %s and cleared its pending safety screen. You can proceed with the task.", who, issueKey)
	case via == "review":
		body = fmt.Sprintf("%s reviewed %s and lifted its safety hold. You can proceed with the task.", who, issueKey)
	case prevVerdict == SafetyPending:
		body = fmt.Sprintf("%s released the safety screen on %s. You can proceed with the task.", who, issueKey)
	default:
		body = fmt.Sprintf("%s released the safety hold on %s. You can proceed with the task.", who, issueKey)
	}
	// Waypoint-generated system wakeup: leave created_by NULL (FromPerson=false)
	// so automated notifications never lift quota/command guards or forge human
	// prompt provenance (Audit 5839.3).
	allOK := true
	queue := func(sid int64, push bool) {
		stepKey := fmt.Sprintf("safety_release:%d:%d:%s", e.IssueID, sid, hash)
		m, err := s.queueMessage(ctx, sid, body, stepKey, messageFrom{}, false)
		if err != nil {
			s.log.WarnContext(ctx, "safety release wakeup: queue message", "issue", issueKey, "session", sid, "err", err)
			allOK = false
			return
		}
		if m != nil && m.State == MessageQueued {
			s.log.InfoContext(ctx, "safety release wakeup: queued", "issue", issueKey, "session", sid)
			if push {
				s.stopWaits.wake(sid)
				s.postToSession(ctx, sid, true)
			}
		} else {
			s.log.DebugContext(ctx, "safety release wakeup: already delivered or sending", "issue", issueKey, "session", sid, "step_key", stepKey)
		}
	}
	for _, sid := range sessions {
		queue(sid, true)
	}
	for _, sid := range parked {
		queue(sid, false)
	}
	if len(parked) > 0 {
		s.rehomeThreadWakeups(ctx)
	}
	return allOK
}

// onStageAbortedWakeup wakes live sessions/T3 threads bound to an issue or its
// aborted stages when a direct person aborts a structured workflow via
// wp stage abort (WP-2737).
func (s *Service) onStageAbortedWakeup(ctx context.Context, actor *Actor, e *Event) {
	if e == nil || e.Kind != EvStructuredStage || e.Field != "aborted" || e.IssueID == 0 {
		return
	}
	if !isDirectPerson(actor) {
		return
	}
	if !s.deliverStageAbortedWakeup(ctx, actor, e) {
		actorCopy := cloneWakeupActor(actor)
		evCopy := cloneWakeupEvent(e)
		retryKey := fmt.Sprintf("stage_abort:%d:%d", e.IssueID, dataInt(e, "stage_run_id"))
		s.enqueuePendingWakeup(retryKey, func(rctx context.Context) bool {
			return s.deliverStageAbortedWakeup(rctx, actorCopy, evCopy)
		})
	}
}

func (s *Service) deliverStageAbortedWakeup(ctx context.Context, actor *Actor, e *Event) bool {
	// Resolve live and waiting/parked stage targets through the shared
	// order-independent wakeTargetSet so T3 thread coverage and non-T3 worktree
	// coverage enforce one consistent rule across issueWakeTargets and
	// deliverStageAbortedWakeup (Audit 6016.1, Audit 6036.2, Audit 6044.3).
	nowMS := s.nowMS()
	ts := newWakeTargetSet()
	seenInspected := map[int64]bool{}
	type endedT3 struct {
		sid      int64
		lastSeen int64
		st       sessionWakeState
	}
	type endedWT struct {
		sid int64
		st  sessionWakeState
	}
	endedByThread := map[threadKey]endedT3{}
	endedByWorktree := map[worktreeKey]endedWT{}
	hadErr := false
	addTarget := func(sid int64, allowWaitingOpen bool) (endedOwner int64) {
		if sid <= 0 || seenInspected[sid] {
			return 0
		}
		st, lerr := s.readSessionWakeState(ctx, sid)
		if lerr != nil {
			s.log.WarnContext(ctx, "stage abort wakeup: read session wake state", "issue", e.IssueID, "session", sid, "err", lerr)
			hadErr = true
			return 0
		}
		seenInspected[sid] = true
		if st.ended || (st.superseded && !st.leftAlone) {
			if allowWaitingOpen {
				if st.t3Thread != "" {
					tk := threadKey{userID: st.userID, thread: st.t3Thread}
					cur, ok := endedByThread[tk]
					if !ok || st.lastSeen > cur.lastSeen || (st.lastSeen == cur.lastSeen && sid > cur.sid) {
						endedByThread[tk] = endedT3{sid: sid, lastSeen: st.lastSeen, st: st}
					}
				} else if st.ended && st.exists && st.cwd != "" {
					wk := worktreeKey{userID: st.userID, machine: st.machine, cwd: st.cwd}
					cur, ok := endedByWorktree[wk]
					if !ok || st.lastSeen > cur.st.lastSeen || (st.lastSeen == cur.st.lastSeen && sid > cur.sid) {
						endedByWorktree[wk] = endedWT{sid: sid, st: st}
					}
				}
			}
			return st.userID
		}
		if !allowWaitingOpen && !st.pushLive {
			return 0
		}
		canSee, perr := s.sessionCanSeeIssue(ctx, st.userID, e.ProjectID, e.IssueID)
		if perr != nil {
			s.log.WarnContext(ctx, "stage abort wakeup: check visibility", "issue", e.IssueID, "session", sid, "user", st.userID, "err", perr)
			hadErr = true
			return 0
		}
		if !canSee {
			return 0
		}
		if st.pushLive {
			ts.addLive(sid, st)
		} else {
			// Open but left-alone or quiet past the push window: park unless a
			// live sibling covers the same T3 thread or worktree (Audit 6044.3).
			ts.addParked(sid, st)
		}
		return 0
	}
	resolveSessionList := func(sids []int64) ([]int64, []int64) {
		var endedOwnerUsers []int64
		for _, sid := range sids {
			if sid <= 0 {
				continue
			}
			if uid := addTarget(sid, true); uid > 0 && !slices.Contains(endedOwnerUsers, uid) {
				endedOwnerUsers = append(endedOwnerUsers, uid)
			}
		}
		// If any aborted stage's session already ended, fall back only to live
		// issue-bound sessions owned by that stage's owner (not unrelated collaborators).
		// If no stage session was recorded, scope to the issue's owner/actor (Audit 5842.2/5842.5).
		for _, uid := range endedOwnerUsers {
			lsids, lerr := s.liveSessionsForIssue(ctx, e.IssueID, e.ProjectID, uid)
			if lerr != nil {
				hadErr = true
				continue
			}
			for _, sid := range lsids {
				addTarget(sid, false)
			}
		}
		type endedItem struct {
			tk  threadKey
			rec endedT3
		}
		endedItems := make([]endedItem, 0, len(endedByThread))
		for tk, rec := range endedByThread {
			endedItems = append(endedItems, endedItem{tk: tk, rec: rec})
		}
		slices.SortFunc(endedItems, func(a, b endedItem) int {
			if a.rec.sid < b.rec.sid {
				return -1
			}
			if a.rec.sid > b.rec.sid {
				return 1
			}
			return 0
		})
		for _, item := range endedItems {
			if ts.coveredThreads[item.tk] {
				continue
			}
			if succ, serr := s.findLiveSessionForT3ThreadForIssue(ctx, item.tk.userID, item.tk.thread, e.IssueID); serr != nil {
				s.log.WarnContext(ctx, "stage abort wakeup: lookup T3 successor", "issue", e.IssueID, "user", item.tk.userID, "t3_thread", item.tk.thread, "err", serr)
				hadErr = true
				continue
			} else if succ > 0 {
				addTarget(succ, false)
				if ts.coveredThreads[item.tk] {
					continue
				}
			}
			ok, perr := s.sessionCanSeeIssue(ctx, item.tk.userID, e.ProjectID, e.IssueID)
			if perr != nil {
				s.log.WarnContext(ctx, "stage abort wakeup: check visibility", "issue", e.IssueID, "user", item.tk.userID, "err", perr)
				hadErr = true
			} else if ok {
				ts.addParked(item.rec.sid, item.rec.st)
			}
		}
		type endedWTItem struct {
			wk  worktreeKey
			rec endedWT
		}
		endedWTItems := make([]endedWTItem, 0, len(endedByWorktree))
		for wk, rec := range endedByWorktree {
			endedWTItems = append(endedWTItems, endedWTItem{wk: wk, rec: rec})
		}
		slices.SortFunc(endedWTItems, func(a, b endedWTItem) int {
			if a.rec.sid < b.rec.sid {
				return -1
			}
			if a.rec.sid > b.rec.sid {
				return 1
			}
			return 0
		})
		for _, item := range endedWTItems {
			if ts.coveredWorktrees[item.wk] {
				continue
			}
			if succ, serr := s.findLiveWorktreeSuccessor(ctx, item.rec.sid, item.rec.st, e.IssueID); serr != nil {
				s.log.WarnContext(ctx, "stage abort wakeup: lookup worktree successor", "issue", e.IssueID, "user", item.wk.userID, "session", item.rec.sid, "err", serr)
				hadErr = true
				continue
			} else if succ > 0 {
				addTarget(succ, false)
				if ts.coveredWorktrees[item.wk] {
					continue
				}
			}
			if !item.rec.st.worktreeRestartable(nowMS) {
				continue
			}
			ok, perr := s.sessionCanSeeIssue(ctx, item.wk.userID, e.ProjectID, e.IssueID)
			if perr != nil {
				s.log.WarnContext(ctx, "stage abort wakeup: check visibility", "issue", e.IssueID, "user", item.wk.userID, "err", perr)
				hadErr = true
			} else if ok {
				ts.addParked(item.rec.sid, item.rec.st)
			}
		}
		return ts.finalize(0)
	}
	hadRecordedSessions := false
	rawSids, sidsOK := dataIntSlice(e, "session_ids")
	if !sidsOK {
		s.log.WarnContext(ctx, "stage abort wakeup: unexpected session_ids payload type", "issue", e.IssueID, "type", fmt.Sprintf("%T", e.Data["session_ids"]))
	}
	for _, sid := range rawSids {
		if sid > 0 {
			hadRecordedSessions = true
			break
		}
	}
	var targets, parked []int64
	if hadRecordedSessions {
		targets, parked = resolveSessionList(rawSids)
	} else {
		live, waiting, lerr := s.issueWakeTargets(ctx, e.IssueID, e.ProjectID, actor.ID())
		if lerr != nil {
			s.log.WarnContext(ctx, "stage abort wakeup: wake targets lookup failed; will retry", "issue", e.IssueID, "err", lerr)
			hadErr = true
		}
		targets = append(targets, live...)
		parked = append(parked, waiting...)
		// When stages were unbound on SessionEnd (WP-2679) and no issue-bound
		// session/thread was found, fall back to ReflexionEntry.AuthorSession
		// recorded on the aborted stages so reconnecting T3/worktree threads
		// still receive the abort notice.
		if len(targets)+len(parked) == 0 {
			if authorSids, aok := dataIntSlice(e, "author_session_ids"); aok && len(authorSids) > 0 {
				targets, parked = resolveSessionList(authorSids)
			}
		}
	}
	if len(targets)+len(parked) == 0 {
		if !hadErr {
			s.log.DebugContext(ctx, "stage abort wakeup: no bound sessions", "issue", e.IssueID)
		}
		return !hadErr
	}
	issueKey := strings.TrimSpace(e.IssueKey)
	if issueKey == "" {
		_ = s.db.R.QueryRowContext(ctx, `SELECT p.key || '-' || i.number FROM issues i JOIN projects p ON p.id = i.project_id WHERE i.id = ?`, e.IssueID).Scan(&issueKey)
	}
	if issueKey == "" {
		issueKey = fmt.Sprintf("issue #%d", e.IssueID)
	}
	stageRunID := dataInt(e, "stage_run_id")
	abortedCount := dataInt(e, "aborted_stages")
	reason, _ := e.Data["reason"].(string)
	reasonSuffix := ""
	if reason = strings.TrimSpace(reason); reason != "" {
		reasonSuffix = ": " + reason
	}
	who := actorDisplayName(actor)
	body := fmt.Sprintf("%s aborted the structured workflow on %s (%d stage(s) aborted)%s. The structured stage hold is cleared; check task state before continuing.",
		who, issueKey, abortedCount, reasonSuffix)
	// Waypoint-generated system wakeup: leave created_by NULL (FromPerson=false)
	// per Audit 5839.3.
	queue := func(sid int64, push bool) {
		stepKey := fmt.Sprintf("stage:%d:aborted:%d", stageRunID, sid)
		m, err := s.queueMessage(ctx, sid, body, stepKey, messageFrom{}, false)
		if err != nil {
			s.log.WarnContext(ctx, "stage abort wakeup: queue message", "issue", issueKey, "session", sid, "err", err)
			hadErr = true
			return
		}
		if m != nil && m.State == MessageQueued {
			s.log.InfoContext(ctx, "stage abort wakeup: queued", "issue", issueKey, "session", sid)
			if push {
				s.stopWaits.wake(sid)
				s.postToSession(ctx, sid, true)
			}
		} else {
			s.log.DebugContext(ctx, "stage abort wakeup: already delivered or sending", "issue", issueKey, "session", sid, "step_key", stepKey)
		}
	}
	for _, sid := range targets {
		queue(sid, true)
	}
	for _, sid := range parked {
		queue(sid, false)
	}
	if len(parked) > 0 {
		s.rehomeThreadWakeups(ctx)
	}
	return !hadErr
}

// stageMessageCurrent reports whether the stage prompt or notice keyed
// stepKey (stage:<id>:...) still says what is true of its stage. A delayed
// retry and a wakeup kept for a T3 thread both check it.
func (s *Service) stageMessageCurrent(ctx context.Context, stepKey string) (bool, error) {
	parts := strings.Split(stepKey, ":")
	if len(parts) < 3 {
		return false, nil
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return false, nil
	}
	var state string
	var round int
	if err := s.db.R.QueryRowContext(ctx, `SELECT state, review_round FROM structured_stage_runs WHERE id = ?`, id).
		Scan(&state, &round); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return stageMessageCurrentRow(stepKey, state, round), nil
}

// stageMessageCurrentRow reports whether stepKey (stage:<id>:...) still matches
// a structured_stage_runs row with the given state and review_round.
func stageMessageCurrentRow(stepKey, state string, round int) bool {
	parts := strings.Split(stepKey, ":")
	if len(parts) < 3 {
		return false
	}
	switch parts[2] {
	case "aborted":
		// A record of what a person did; it says to check the task's state.
		return true
	case "failed":
		return state == stages.StateFailed
	case "fallback":
		return state == stages.StateFallback
	case "infra", "empty":
		return state == stages.StateRevising
	}
	// A prompt (stage:<id>:r<round>:<state>) is for that round and state.
	if len(parts) == 4 {
		if n, err := strconv.Atoi(strings.TrimPrefix(parts[2], "r")); err == nil {
			return n == round && parts[3] == state
		}
	}
	return state != stages.StateAborted
}

// isCurrencyCheckedWakeup reports whether a queued session_messages row keyed
// stepKey must have its underlying resource state rechecked at delivery time
// (safety_release:, request:, stage:; c12237, c12238, c12241, c12243).
func isCurrencyCheckedWakeup(stepKey string) bool {
	return strings.HasPrefix(stepKey, "safety_release:") ||
		strings.HasPrefix(stepKey, "request:") ||
		strings.HasPrefix(stepKey, "stage:")
}

func actorDisplayName(actor *Actor) string {
	if actor == nil || actor.User == nil {
		return "A person"
	}
	return cmp(cmp(strings.TrimSpace(actor.User.DisplayName), strings.TrimSpace(actor.User.Username)), "A person")
}

// queuedWakeupStale reports whether a queued safety_release:, versioned
// request:<id>:decided:<ts>, or stage: wakeup on sessionID has become obsolete
// while waiting (the issue became safety-blocked again, the command request
// was reopened / re-decided with a newer timestamp, or the stage moved on /
// was taken over by another session; c12237, c12238, c12241, c12243). Missing
// rows return (false, nil) so synthetic test keys stay deliverable; real DB
// read errors are returned so delivery readers hold back without cancelling.
func (s *Service) queuedWakeupStale(ctx context.Context, q queryer, sessionID int64, stepKey string) (bool, error) {
	kind, idStr := stepKeySource(stepKey)
	switch kind {
	case "safety_release":
		issueID, err := strconv.ParseInt(idStr, 10, 64)
		if err != nil || issueID <= 0 {
			return false, nil
		}
		ts, err := s.IssueSafety(ctx, q, issueID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
		return safetyBlocks(ts), nil
	case "request":
		parts := strings.Split(stepKey, ":")
		if len(parts) < 4 || parts[2] != "decided" {
			return false, nil
		}
		reqID, err := strconv.ParseInt(idStr, 10, 64)
		if err != nil || reqID <= 0 {
			return false, nil
		}
		wantTS, err := strconv.ParseInt(parts[3], 10, 64)
		if err != nil {
			return false, nil
		}
		var state string
		var decidedAt sql.NullInt64
		if err := q.QueryRowContext(ctx, `SELECT state, decided_at FROM requests WHERE id = ?`, reqID).Scan(&state, &decidedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
		if !slices.Contains(decidedStates, state) {
			return true, nil
		}
		if wantTS > 0 {
			return !decidedAt.Valid || decidedAt.Int64 != wantTS, nil
		}
		return decidedAt.Valid, nil
	case "stage":
		stageID, err := strconv.ParseInt(idStr, 10, 64)
		if err != nil || stageID <= 0 {
			return false, nil
		}
		var state string
		var round int
		var ownerSess sql.NullInt64
		if err := q.QueryRowContext(ctx, `SELECT state, review_round, session_id FROM structured_stage_runs WHERE id = ?`, stageID).
			Scan(&state, &round, &ownerSess); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
		if !stageMessageCurrentRow(stepKey, state, round) {
			return true, nil
		}
		// If an active stage was taken over by another session while this prompt
		// sat queued on sessionID, cancel it rather than waking the former owner.
		if stageStateIsActive(state) && sessionID > 0 && ownerSess.Valid && ownerSess.Int64 > 0 && ownerSess.Int64 != sessionID {
			return true, nil
		}
		return false, nil
	default:
		return false, nil
	}
}
