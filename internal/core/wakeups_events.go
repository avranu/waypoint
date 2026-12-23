package core

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// sessionLiveForWakeup reports whether sessionID is live and has not been
// marked left-alone by its person.
func (s *Service) sessionLiveForWakeup(ctx context.Context, sessionID int64) bool {
	if sessionID <= 0 {
		return false
	}
	var state string
	var lastSeen int64
	var endedAt, leftAlone sql.NullInt64
	if err := s.db.R.QueryRowContext(ctx, `SELECT state, last_seen_at, ended_at, left_alone_at FROM agent_sessions WHERE id = ?`, sessionID).
		Scan(&state, &lastSeen, &endedAt, &leftAlone); err != nil {
		return false
	}
	if endedAt.Valid || leftAlone.Valid {
		return false
	}
	return sessionState(state, lastSeen, s.nowMS()) != SessionEnded
}

// sessionHasT3Thread reports whether sessionID has a valid bound T3 Code thread.
func (s *Service) sessionHasT3Thread(ctx context.Context, sessionID int64) bool {
	if sessionID <= 0 {
		return false
	}
	var raw string
	if err := s.db.R.QueryRowContext(ctx, `SELECT t3_thread_id FROM agent_sessions WHERE id = ?`, sessionID).Scan(&raw); err != nil {
		return false
	}
	return cleanT3ThreadID(raw) != ""
}

// sessionCanSeeIssue checks that sessionID's owner is an active user with read
// visibility on projectID/issueID.
func (s *Service) sessionCanSeeIssue(ctx context.Context, userID, projectID, issueID int64) bool {
	if userID <= 0 {
		return false
	}
	u, err := s.userByID(ctx, s.db.R, userID)
	if err != nil || u == nil || u.Disabled {
		return false
	}
	a := &Actor{User: u}
	if projectID != 0 {
		if r, err := s.projectRole(ctx, s.db.R, a, projectID); err == nil && r > RoleNone {
			return true
		}
	}
	if issueID != 0 {
		if r, err := s.shareRole(ctx, s.db.R, userID, issueID); err == nil && r > RoleNone {
			return true
		}
	}
	return false
}

// liveSessionsForIssue returns live, non-left-alone sessions currently bound to
// issueID whose owners can see the issue, preferring T3-bound sessions and
// newest activity first (WP-2737).
func (s *Service) liveSessionsForIssue(ctx context.Context, issueID, projectID int64) []int64 {
	if issueID <= 0 {
		return nil
	}
	cutoff := s.nowMS() - sessionEndedAfter.Milliseconds()
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, user_id FROM agent_sessions
		WHERE issue_id = ? AND ended_at IS NULL AND state != ? AND last_seen_at > ? AND left_alone_at IS NULL
		ORDER BY CASE WHEN t3_thread_id != '' THEN 0 ELSE 1 END, last_seen_at DESC, id DESC LIMIT 20`,
		issueID, SessionEnded, cutoff)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var sid, uid int64
		if rows.Scan(&sid, &uid) != nil {
			continue
		}
		if s.sessionCanSeeIssue(ctx, uid, projectID, issueID) {
			out = append(out, sid)
		}
	}
	return out
}

// findRequestSuccessorSession locates a live successor session for r when r's
// original asking session is missing or ended (WP-2737): first a live session
// of the same user in the same worktree (machine + cwd), then a live T3-bound
// session of the same user working on r's issue.
func (s *Service) findRequestSuccessorSession(ctx context.Context, r *Request) int64 {
	if r == nil || r.userID <= 0 {
		return 0
	}
	cutoff := s.nowMS() - sessionEndedAfter.Milliseconds()
	if r.sessionID.Valid && r.sessionID.Int64 > 0 {
		var machine, cwd string
		if err := s.db.R.QueryRowContext(ctx, `SELECT machine, cwd FROM agent_sessions WHERE id = ?`, r.sessionID.Int64).
			Scan(&machine, &cwd); err == nil && cwd != "" {
			var sid int64
			if err := s.db.R.QueryRowContext(ctx, `SELECT id FROM agent_sessions
				WHERE user_id = ? AND machine = ? AND cwd = ? AND id != ?
				  AND ended_at IS NULL AND state != ? AND last_seen_at > ? AND left_alone_at IS NULL
				ORDER BY CASE WHEN t3_thread_id != '' THEN 0 ELSE 1 END, last_seen_at DESC, id DESC LIMIT 1`,
				r.userID, machine, cwd, r.sessionID.Int64, SessionEnded, cutoff).Scan(&sid); err == nil && sid > 0 {
				return sid
			}
		}
	}
	if r.issueID.Valid && r.issueID.Int64 > 0 {
		var sid int64
		if err := s.db.R.QueryRowContext(ctx, `SELECT id FROM agent_sessions
			WHERE user_id = ? AND issue_id = ? AND t3_thread_id != ''
			  AND ended_at IS NULL AND state != ? AND last_seen_at > ? AND left_alone_at IS NULL
			ORDER BY last_seen_at DESC, id DESC LIMIT 1`,
			r.userID, r.issueID.Int64, SessionEnded, cutoff).Scan(&sid); err == nil && sid > 0 {
			return sid
		}
	}
	return 0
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

// onSafetyReleasedWakeup wakes live sessions/T3 threads bound to an issue when
// a direct person lifts its safety hold via wp safety release or wp review (WP-2737).
func (s *Service) onSafetyReleasedWakeup(ctx context.Context, actor *Actor, e *Event) {
	if e == nil || e.Kind != EvProjectUpdated || e.Field != "safety_released" || e.IssueID == 0 {
		return
	}
	if !isDirectPerson(actor) {
		return
	}
	sessions := s.liveSessionsForIssue(ctx, e.IssueID, e.ProjectID)
	if len(sessions) == 0 {
		return
	}
	issueKey := strings.TrimSpace(e.IssueKey)
	if issueKey == "" {
		_ = s.db.R.QueryRowContext(ctx, `SELECT p.key || '-' || i.number FROM issues i JOIN projects p ON p.id = i.project_id WHERE i.id = ?`, e.IssueID).Scan(&issueKey)
	}
	if issueKey == "" {
		issueKey = fmt.Sprintf("issue #%d", e.IssueID)
	}
	hash, _ := e.Data["hash"].(string)
	if strings.TrimSpace(hash) == "" {
		hash = strconv.FormatInt(s.nowMS(), 10)
	}
	who := actorDisplayName(actor)
	via, _ := e.Data["via"].(string)
	body := fmt.Sprintf("%s released the safety hold on %s. You can proceed with the task.", who, issueKey)
	if via == "review" {
		body = fmt.Sprintf("%s reviewed %s and lifted its safety hold. You can proceed with the task.", who, issueKey)
	}
	from := messageFrom{by: actor.ID()}
	for _, sid := range sessions {
		stepKey := fmt.Sprintf("safety_release:%d:%d:%s", e.IssueID, sid, hash)
		m, err := s.queueMessage(ctx, sid, body, stepKey, from, false)
		if err != nil {
			s.log.WarnContext(ctx, "safety release wakeup: queue message", "issue", issueKey, "session", sid, "err", err)
			continue
		}
		if m != nil && m.State == MessageQueued {
			s.postToSession(ctx, sid, true)
		}
	}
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
	seen := map[int64]bool{}
	var targets []int64
	addTarget := func(sid int64) {
		if sid <= 0 || seen[sid] {
			return
		}
		if !s.sessionLiveForWakeup(ctx, sid) {
			return
		}
		var uid int64
		if err := s.db.R.QueryRowContext(ctx, `SELECT user_id FROM agent_sessions WHERE id = ?`, sid).Scan(&uid); err != nil {
			return
		}
		if !s.sessionCanSeeIssue(ctx, uid, e.ProjectID, e.IssueID) {
			return
		}
		seen[sid] = true
		targets = append(targets, sid)
	}
	if sids, ok := e.Data["session_ids"].([]int64); ok {
		for _, sid := range sids {
			addTarget(sid)
		}
	}
	for _, sid := range s.liveSessionsForIssue(ctx, e.IssueID, e.ProjectID) {
		addTarget(sid)
	}
	if len(targets) == 0 {
		return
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
	body := fmt.Sprintf("%s aborted the structured workflow on %s (%d stage(s) aborted)%s. You can proceed (e.g. `wp ship`).",
		who, issueKey, abortedCount, reasonSuffix)
	from := messageFrom{by: actor.ID()}
	for _, sid := range targets {
		stepKey := fmt.Sprintf("stage:%d:aborted:%d", stageRunID, sid)
		m, err := s.queueMessage(ctx, sid, body, stepKey, from, false)
		if err != nil {
			s.log.WarnContext(ctx, "stage abort wakeup: queue message", "issue", issueKey, "session", sid, "err", err)
			continue
		}
		if m != nil && m.State == MessageQueued {
			s.postToSession(ctx, sid, true)
		}
	}
}

func actorDisplayName(actor *Actor) string {
	if actor == nil || actor.User == nil {
		return "A person"
	}
	return cmp(cmp(strings.TrimSpace(actor.User.DisplayName), strings.TrimSpace(actor.User.Username)), "A person")
}
