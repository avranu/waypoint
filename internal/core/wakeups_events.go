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
)

// t3WakeupAfter is how long an idle, non-ended T3 Code thread remains eligible
// for event-driven wakeups (request decisions, safety release, stage abort, PR
// merge subscriptions). T3 threads persist across days without sending idle
// heartbeats, unlike terminal sessions which lapse after sessionEndedAfter (24h).
const t3WakeupAfter = 7 * 24 * time.Hour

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

// isEndedTurnT3Claude reports whether a session's CLI and T3 thread ID match
// a T3-hosted Claude Code thread (Agent SDK / mcp:launch:*), which terminates
// its subprocess and emits SessionEnd at the end of every turn while remaining
// wakeable via `t3 thread send` (WP-2671, Audit 6498.1).
func isEndedTurnT3Claude(cli, rawT3 string) bool {
	if cleanT3ThreadID(rawT3) == "" {
		return false
	}
	c := strings.ToLower(strings.TrimSpace(cli))
	return c == "" || c == "claude"
}

// hasNewerT3ThreadSession reports whether a newer session row exists for the
// same (userID, rawT3) thread after (lastSeen, sessionID). Used so an
// ended-turn T3 Claude session yields to a reconnected or left-alone newer
// session on the same thread.
func (s *Service) hasNewerT3ThreadSession(ctx context.Context, userID int64, rawT3 string, sessionID, lastSeen int64) (bool, error) {
	if userID <= 0 || rawT3 == "" {
		return false, nil
	}
	var one int
	err := s.db.R.QueryRowContext(ctx, `SELECT 1 FROM agent_sessions
		WHERE user_id = ? AND t3_thread_id = ? AND id != ?
		  AND (last_seen_at > ? OR (last_seen_at = ? AND id > ?))
		LIMIT 1`, userID, rawT3, sessionID, lastSeen, lastSeen, sessionID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// sessionLiveForWakeup reports whether sessionID is live for event-driven
// wakeups and has not been marked left-alone by its person. T3-hosted Claude
// Code sessions that ended their turn (SessionEnd) remain wakeable via
// `t3 thread send` within t3WakeupAfter unless superseded by a newer session
// on the same thread (WP-2671, Audit 6498.1).
// A missing session returns (false, nil); DB read errors are returned so callers
// never mistake a transient fault for an ended session (Audit 5923.1).
func (s *Service) sessionLiveForWakeup(ctx context.Context, sessionID int64) (bool, error) {
	if sessionID <= 0 {
		return false, nil
	}
	var userID, lastSeen int64
	var cli, state, rawT3 string
	var endedAt, leftAlone sql.NullInt64
	if err := s.db.R.QueryRowContext(ctx, `SELECT user_id, cli, state, last_seen_at, ended_at, left_alone_at, t3_thread_id FROM agent_sessions WHERE id = ?`, sessionID).
		Scan(&userID, &cli, &state, &lastSeen, &endedAt, &leftAlone, &rawT3); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if leftAlone.Valid {
		return false, nil
	}
	hasT3 := cleanT3ThreadID(rawT3) != ""
	if !sessionWithinWakeupWindow(lastSeen, s.nowMS(), hasT3) {
		return false, nil
	}
	if endedAt.Valid || state == SessionEnded {
		if !isEndedTurnT3Claude(cli, rawT3) {
			return false, nil
		}
		newer, err := s.hasNewerT3ThreadSession(ctx, userID, rawT3, sessionID, lastSeen)
		if err != nil {
			return false, err
		}
		return !newer, nil
	}
	return true, nil
}

// sessionEndedOrLeftAlone reports whether sessionID is missing, explicitly ended,
// or marked left-alone (as opposed to a non-T3 terminal session that is merely
// silent past 24h whose own hook can still pick up a request decision; Audit 5842.4).
// DB read errors return (false, err) so callers do not falsely hand off a live
// session's request decision to a successor.
func (s *Service) sessionEndedOrLeftAlone(ctx context.Context, sessionID int64) (bool, error) {
	if sessionID <= 0 {
		return true, nil
	}
	var state string
	var endedAt, leftAlone sql.NullInt64
	if err := s.db.R.QueryRowContext(ctx, `SELECT state, ended_at, left_alone_at FROM agent_sessions WHERE id = ?`, sessionID).
		Scan(&state, &endedAt, &leftAlone); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return true, nil
		}
		return false, err
	}
	return endedAt.Valid || leftAlone.Valid || state == SessionEnded, nil
}

// sessionHasT3Thread reports whether sessionID has a valid bound T3 Code thread.
func (s *Service) sessionHasT3Thread(ctx context.Context, sessionID int64) (bool, error) {
	if sessionID <= 0 {
		return false, nil
	}
	var raw string
	if err := s.db.R.QueryRowContext(ctx, `SELECT t3_thread_id FROM agent_sessions WHERE id = ?`, sessionID).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return cleanT3ThreadID(raw) != "", nil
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
// (> 0), preferring T3-bound sessions and newest activity first (WP-2737).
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
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, user_id, cli, state, ended_at, t3_thread_id, last_seen_at FROM agent_sessions
		WHERE issue_id = ? AND (? = 0 OR user_id = ?) AND left_alone_at IS NULL
		  AND (
		    (ended_at IS NULL AND state != ? AND ((t3_thread_id != '' AND last_seen_at > ?) OR last_seen_at > ?))
		    OR (t3_thread_id != '' AND lower(trim(cli)) IN ('', 'claude') AND last_seen_at > ?)
		  )
		ORDER BY CASE WHEN t3_thread_id != '' AND ended_at IS NULL AND state != ? THEN 0
		              WHEN t3_thread_id != '' THEN 1
		              ELSE 2 END,
		         last_seen_at DESC, id DESC LIMIT 20`,
		issueID, onlyUserID, onlyUserID, SessionEnded, t3Cutoff, endedCutoff, t3Cutoff, SessionEnded)
	if err != nil {
		s.log.WarnContext(ctx, "live sessions for issue: query", "issue", issueID, "err", err)
		return nil, err
	}
	type candidate struct {
		sid      int64
		uid      int64
		cli      string
		state    string
		endedAt  sql.NullInt64
		rawT3    string
		lastSeen int64
	}
	var cands []candidate
	var firstErr error
	for rows.Next() {
		var c candidate
		if serr := rows.Scan(&c.sid, &c.uid, &c.cli, &c.state, &c.endedAt, &c.rawT3, &c.lastSeen); serr != nil {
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

	// Filter ended-turn T3 Claude candidates: require a valid T3 thread ID and
	// no newer session row superseding it on the same thread (Audit 6498.1).
	filtered := cands[:0]
	for _, c := range cands {
		if c.endedAt.Valid || c.state == SessionEnded {
			if !isEndedTurnT3Claude(c.cli, c.rawT3) {
				continue
			}
			newer, nerr := s.hasNewerT3ThreadSession(ctx, c.uid, c.rawT3, c.sid, c.lastSeen)
			if nerr != nil {
				s.log.WarnContext(ctx, "live sessions for issue: check newer T3 session", "issue", issueID, "session", c.sid, "err", nerr)
				if firstErr == nil {
					firstErr = nerr
				}
				continue
			}
			if newer {
				continue
			}
		}
		filtered = append(filtered, c)
	}
	cands = filtered

	var out []int64
	if onlyUserID > 0 {
		for _, c := range cands {
			out = append(out, c.sid)
		}
		return out, firstErr
	}
	canSee := make(map[int64]bool, len(cands))
	checked := make(map[int64]bool, len(cands))
	for _, c := range cands {
		if !checked[c.uid] {
			ok, perr := s.sessionCanSeeIssue(ctx, c.uid, projectID, issueID)
			if perr != nil {
				s.log.WarnContext(ctx, "live sessions for issue: permission check", "issue", issueID, "user", c.uid, "err", perr)
				if firstErr == nil {
					firstErr = perr
				}
				continue
			}
			checked[c.uid] = true
			canSee[c.uid] = ok
		}
		if canSee[c.uid] {
			out = append(out, c.sid)
		}
	}
	return out, firstErr
}

// scopedLiveSessionsForIssue narrows issue-level wakeups to the issue's owning
// user (assignee first, then acting person) so releasing a hold or aborting an
// unassigned workflow does not interrupt unrelated collaborators' sessions
// (Audit 5842.5). If neither has a live session, it wakes at most the single
// newest live session bound to the issue.
func (s *Service) scopedLiveSessionsForIssue(ctx context.Context, issueID, projectID, actorUserID int64) ([]int64, error) {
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
// original asking session is missing or ended (WP-2737, Audit 5839.6, Audit 5842.4):
//  1. Live T3-bound session of r.userID in the same worktree (machine + cwd) not bound to a different issue.
//  2. Live T3-bound session of r.userID bound to r's issue.
//  3. Live non-T3 session of r.userID in the same worktree (machine + cwd) not bound to a different issue.
func (s *Service) findRequestSuccessorSession(ctx context.Context, r *Request) (int64, error) {
	if r == nil || r.userID <= 0 {
		return 0, nil
	}
	nowMS := s.nowMS()
	endedCutoff := nowMS - sessionEndedAfter.Milliseconds()
	t3Cutoff := nowMS - t3WakeupAfter.Milliseconds()
	var machine, cwd string
	if r.sessionID.Valid && r.sessionID.Int64 > 0 {
		if err := s.db.R.QueryRowContext(ctx, `SELECT machine, cwd FROM agent_sessions WHERE id = ?`, r.sessionID.Int64).
			Scan(&machine, &cwd); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
	}
	var reqIssue int64
	if r.issueID.Valid {
		reqIssue = r.issueID.Int64
	}
	pick := func(requireT3 bool, query string, args ...any) (int64, error) {
		rows, err := s.db.R.QueryContext(ctx, query, args...)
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
		for _, c := range cands {
			if requireT3 && cleanT3ThreadID(c.rawT3) == "" {
				continue
			}
			live, lerr := s.sessionLiveForWakeup(ctx, c.sid)
			if lerr != nil {
				return 0, lerr
			}
			if live {
				return c.sid, nil
			}
		}
		return 0, firstErr
	}
	// 1. Live T3-bound session in the same worktree (machine + cwd), excluding
	// sessions actively working on a different issue.
	if r.sessionID.Valid && r.sessionID.Int64 > 0 && cwd != "" {
		sid, err := pick(true, `SELECT id, t3_thread_id FROM agent_sessions
			WHERE user_id = ? AND machine = ? AND cwd = ? AND id != ?
			  AND (? = 0 OR issue_id IS NULL OR issue_id = ?)
			  AND t3_thread_id != '' AND ended_at IS NULL AND state != ? AND last_seen_at > ? AND left_alone_at IS NULL
			ORDER BY CASE WHEN ? > 0 AND issue_id = ? THEN 0 ELSE 1 END, last_seen_at DESC, id DESC LIMIT 10`,
			r.userID, machine, cwd, r.sessionID.Int64, reqIssue, reqIssue, SessionEnded, t3Cutoff, reqIssue, reqIssue)
		if err != nil {
			return 0, err
		}
		if sid > 0 {
			return sid, nil
		}
	}
	// 2. Live T3-bound session bound to r's issue.
	if reqIssue > 0 {
		sid, err := pick(true, `SELECT id, t3_thread_id FROM agent_sessions
			WHERE user_id = ? AND issue_id = ? AND t3_thread_id != ''
			  AND ended_at IS NULL AND state != ? AND last_seen_at > ? AND left_alone_at IS NULL
			ORDER BY last_seen_at DESC, id DESC LIMIT 10`,
			r.userID, reqIssue, SessionEnded, t3Cutoff)
		if err != nil {
			return 0, err
		}
		if sid > 0 {
			return sid, nil
		}
	}
	// 3. Live non-T3 session in the same worktree (machine + cwd), excluding
	// sessions actively working on a different issue.
	if r.sessionID.Valid && r.sessionID.Int64 > 0 && cwd != "" {
		sid, err := pick(false, `SELECT id, t3_thread_id FROM agent_sessions
			WHERE user_id = ? AND machine = ? AND cwd = ? AND id != ?
			  AND (? = 0 OR issue_id IS NULL OR issue_id = ?)
			  AND ended_at IS NULL AND state != ? AND last_seen_at > ? AND left_alone_at IS NULL
			ORDER BY CASE WHEN ? > 0 AND issue_id = ? THEN 0 ELSE 1 END, last_seen_at DESC, id DESC LIMIT 10`,
			r.userID, machine, cwd, r.sessionID.Int64, reqIssue, reqIssue, SessionEnded, endedCutoff, reqIssue, reqIssue)
		if err != nil {
			return 0, err
		}
		if sid > 0 {
			return sid, nil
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
		if sids, ok := e.Data["session_ids"].([]int64); ok {
			cp.Data["session_ids"] = slices.Clone(sids)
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
	sessions, err := s.scopedLiveSessionsForIssue(ctx, e.IssueID, e.ProjectID, actor.ID())
	if err != nil {
		s.log.WarnContext(ctx, "safety release wakeup: lookup live sessions failed; will retry", "issue", e.IssueID, "err", err)
		return false
	}
	if len(sessions) == 0 {
		s.log.DebugContext(ctx, "safety release wakeup: no live bound sessions", "issue", e.IssueID)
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
	body := fmt.Sprintf("%s released the safety hold on %s. You can proceed with the task.", who, issueKey)
	if via == "review" {
		body = fmt.Sprintf("%s reviewed %s and lifted its safety hold. You can proceed with the task.", who, issueKey)
	}
	// Waypoint-generated system wakeup: leave created_by NULL (FromPerson=false)
	// so automated notifications never lift quota/command guards or forge human
	// prompt provenance (Audit 5839.3).
	allOK := true
	for _, sid := range sessions {
		stepKey := fmt.Sprintf("safety_release:%d:%d:%s", e.IssueID, sid, hash)
		m, err := s.queueMessage(ctx, sid, body, stepKey, messageFrom{}, false)
		if err != nil {
			s.log.WarnContext(ctx, "safety release wakeup: queue message", "issue", issueKey, "session", sid, "err", err)
			allOK = false
			continue
		}
		if m != nil && m.State == MessageQueued {
			s.log.InfoContext(ctx, "safety release wakeup: queued", "issue", issueKey, "session", sid)
			s.postToSession(ctx, sid, true)
		} else {
			s.log.DebugContext(ctx, "safety release wakeup: already delivered or sending", "issue", issueKey, "session", sid, "step_key", stepKey)
		}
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
	seen := map[int64]bool{}
	var targets []int64
	hadErr := false
	addTarget := func(sid int64) bool {
		if sid <= 0 || seen[sid] {
			return seen[sid]
		}
		live, lerr := s.sessionLiveForWakeup(ctx, sid)
		if lerr != nil {
			s.log.WarnContext(ctx, "stage abort wakeup: check live session", "issue", e.IssueID, "session", sid, "err", lerr)
			hadErr = true
			return false
		}
		if !live {
			return false
		}
		var uid int64
		if err := s.db.R.QueryRowContext(ctx, `SELECT user_id FROM agent_sessions WHERE id = ?`, sid).Scan(&uid); err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				s.log.WarnContext(ctx, "stage abort wakeup: read session user", "issue", e.IssueID, "session", sid, "err", err)
				hadErr = true
			}
			return false
		}
		canSee, perr := s.sessionCanSeeIssue(ctx, uid, e.ProjectID, e.IssueID)
		if perr != nil {
			s.log.WarnContext(ctx, "stage abort wakeup: check visibility", "issue", e.IssueID, "session", sid, "user", uid, "err", perr)
			hadErr = true
			return false
		}
		if !canSee {
			return false
		}
		seen[sid] = true
		targets = append(targets, sid)
		return true
	}
	var endedOwnerUsers []int64
	hadRecordedSessions := false
	if raw, exists := e.Data["session_ids"]; exists && raw != nil {
		if sids, ok := raw.([]int64); ok {
			for _, sid := range sids {
				if sid <= 0 {
					continue
				}
				hadRecordedSessions = true
				if !addTarget(sid) {
					var uid int64
					err := s.db.R.QueryRowContext(ctx, `SELECT user_id FROM agent_sessions WHERE id = ?`, sid).Scan(&uid)
					if err == nil && uid > 0 {
						if !slices.Contains(endedOwnerUsers, uid) {
							endedOwnerUsers = append(endedOwnerUsers, uid)
						}
					} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
						s.log.WarnContext(ctx, "stage abort wakeup: read ended stage session owner", "issue", e.IssueID, "session", sid, "err", err)
						hadErr = true
					}
				}
			}
		} else {
			s.log.WarnContext(ctx, "stage abort wakeup: unexpected session_ids payload type", "issue", e.IssueID, "type", fmt.Sprintf("%T", raw))
		}
	}
	// If any aborted stage's session already ended, fall back only to live
	// issue-bound sessions owned by that stage's owner (not unrelated collaborators).
	// If no stage session was recorded, scope to the issue's owner/actor (Audit 5842.2/5842.5).
	for _, uid := range endedOwnerUsers {
		sids, lerr := s.liveSessionsForIssue(ctx, e.IssueID, e.ProjectID, uid)
		if lerr != nil {
			hadErr = true
		}
		for _, sid := range sids {
			addTarget(sid)
		}
	}
	if !hadRecordedSessions {
		sids, lerr := s.scopedLiveSessionsForIssue(ctx, e.IssueID, e.ProjectID, actor.ID())
		if lerr != nil {
			s.log.WarnContext(ctx, "stage abort wakeup: scoped live sessions lookup failed; will retry", "issue", e.IssueID, "err", lerr)
			hadErr = true
		}
		for _, sid := range sids {
			addTarget(sid)
		}
	}
	if len(targets) == 0 {
		if !hadErr {
			s.log.DebugContext(ctx, "stage abort wakeup: no live bound sessions", "issue", e.IssueID)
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
	for _, sid := range targets {
		stepKey := fmt.Sprintf("stage:%d:aborted:%d", stageRunID, sid)
		m, err := s.queueMessage(ctx, sid, body, stepKey, messageFrom{}, false)
		if err != nil {
			s.log.WarnContext(ctx, "stage abort wakeup: queue message", "issue", issueKey, "session", sid, "err", err)
			hadErr = true
			continue
		}
		if m != nil && m.State == MessageQueued {
			s.log.InfoContext(ctx, "stage abort wakeup: queued", "issue", issueKey, "session", sid)
			s.postToSession(ctx, sid, true)
		} else {
			s.log.DebugContext(ctx, "stage abort wakeup: already delivered or sending", "issue", issueKey, "session", sid, "step_key", stepKey)
		}
	}
	return !hadErr
}

func actorDisplayName(actor *Actor) string {
	if actor == nil || actor.User == nil {
		return "A person"
	}
	return cmp(cmp(strings.TrimSpace(actor.User.DisplayName), strings.TrimSpace(actor.User.Username)), "A person")
}
