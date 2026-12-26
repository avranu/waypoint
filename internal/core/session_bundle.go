package core

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// bundleRoom is the maximum character budget for a mid-turn hook bundle:
// Claude Code keeps a hook's additionalContext whole up to 10,000 characters,
// leaving headroom for other hook notes. sessionStartDecisionRoom reserves
// space for sessionHint at SessionStart so decisions don't push it past 10k.
const (
	bundleRoom               = outstandingRoom
	sessionStartDecisionRoom = 7500
)

// promptNewsSQL matches active (passive = 0) Waypoint news and notifications
// that can ride along with a prompt (UserPromptSubmit) or tool call instead of
// waiting for a standalone Stop re-prompt (WP-1869). Explicit human/automation
// follow-up work ("tell it what's next", tell_agent rows with empty or numeric
// <runID>:<step> keys) is excluded so it still waits for start or stop.
const promptNewsSQL = `(m.step_key LIKE 'babysit:%' OR m.step_key LIKE 'stalled:%' OR m.step_key LIKE 'crossrepo:%' OR m.step_key LIKE 'fanout:%' OR m.step_key LIKE 'ci:%' OR m.step_key LIKE 'deferred:%' OR m.step_key LIKE 'stage:%' OR m.step_key LIKE 'safety_release:%' OR m.step_key LIKE 'pr_merge:%' OR m.step_key LIKE 'request:%')`

// bundleMessageSQL matches queued session_messages eligible for mid-turn
// bundling (PostToolUse / PreInvocation / wait hook): passive news, active
// Waypoint notifications, and unheld review/check/audit news (round-bound
// active audit: rows are filtered out in Go).
const bundleMessageSQL = `(m.passive = 1 OR ` + promptNewsSQL + ` OR m.step_key LIKE 'review:%' OR m.step_key LIKE 'check:%' OR m.step_key LIKE 'audit:%')`

// SessionBundle is pending decided requests and Waypoint news/notifications
// ready to bundle into an active session's tool output or pre-invocation
// context (WP-1869), avoiding wasteful standalone Stop-hook re-prompts.
// Delivery is at-least-once: items stay undelivered until the hook confirms
// emission via SessionBundleAck.
type SessionBundle struct {
	RequestIDs []int64 `json:"request_ids,omitempty"`
	MessageIDs []int64 `json:"message_ids,omitempty"`
	Text       string  `json:"text,omitempty"`
}

// Empty reports whether there is nothing to bundle.
func (b *SessionBundle) Empty() bool {
	return b == nil || b.Text == ""
}

// SessionBundle returns undelivered decided requests and unheld Waypoint news
// for the actor's session, fitted within bundleRoom. Quiet dismissals are
// marked delivered silently; all returned items remain undelivered until the
// caller confirms delivery with SessionBundleAck.
func (s *Service) SessionBundle(ctx context.Context, actor *Actor) (*SessionBundle, error) {
	return s.SessionBundleWithRoom(ctx, actor, bundleRoom)
}

// sessionBundleAllowed reports whether the actor's session is owned by actor,
// not paused, and not left alone via /wp stop. Shared by SessionBundleWithRoom
// and SessionOutstanding(OutstandingAtWaitBundled) so both enforce the exact
// same gate.
func (s *Service) sessionBundleAllowed(ctx context.Context, actor *Actor) (bool, error) {
	if p, err := s.sessionPause(ctx, actor.ID(), pausedAgent(actor)); err != nil {
		return false, err
	} else if p != nil {
		return false, nil
	}
	var left sql.NullInt64
	if err := s.db.R.QueryRowContext(ctx, `SELECT left_alone_at FROM agent_sessions WHERE id = ? AND user_id = ?`, actor.Session, actor.ID()).Scan(&left); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return !left.Valid, nil
}

// SessionBundleWithRoom is SessionBundle bounded to at most room bytes
// (clamped to [0, bundleRoom]; room <= 0 defaults to bundleRoom).
func (s *Service) SessionBundleWithRoom(ctx context.Context, actor *Actor, room int) (*SessionBundle, error) {
	if actor == nil || actor.User == nil || actor.User.ID == 0 {
		return nil, ErrUnauthorized
	}
	out := &SessionBundle{}
	if actor.Session == 0 {
		return out, nil
	}
	if room <= 0 || room > bundleRoom {
		room = bundleRoom
	}
	allowed, err := s.sessionBundleAllowed(ctx, actor)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return out, nil
	}
	where, args := decisionsWhere(actor, &AgentSession{ID: actor.Session}, false)
	reqs, err := s.loadRequests(ctx, actor, true, where+` ORDER BY r.id LIMIT 50`, args...)
	if err != nil {
		return nil, err
	}
	var quiet []int64
	reqs = slices.DeleteFunc(reqs, func(r *Request) bool {
		if r.quiet() {
			quiet = append(quiet, r.ID)
		}
		return r.quiet()
	})
	if err := s.SessionDecisionsTold(ctx, actor, quiet); err != nil {
		return nil, err
	}
	fitReqs := fitDecisions(reqs, room)
	reqText := DecisionsText(fitReqs)
	rem := room - len(reqText)
	if reqText != "" {
		rem -= 2
	}
	fitMsgs, err := s.sessionBundleMessages(ctx, actor.Session, rem)
	if err != nil {
		return nil, err
	}
	for _, r := range fitReqs {
		out.RequestIDs = append(out.RequestIDs, r.ID)
	}
	for _, m := range fitMsgs {
		out.MessageIDs = append(out.MessageIDs, m.ID)
	}
	out.Text = joinText(reqText, MessagesText(fitMsgs))
	return out, nil
}

// sessionBundleMessages reads queued bundleable messages for sessionID that
// are not held by an active wp ship wait and not stale ended-round news, and
// returns as many as fit within room bytes of MessagesText. Ended-round
// review:/check: messages are cancelled as takeMessages does.
func (s *Service) sessionBundleMessages(ctx context.Context, sessionID int64, room int) ([]*SessionMessage, error) {
	if room <= 0 {
		return nil, nil
	}
	held := s.shipWaits.holder(ctx, s.db.R, s.now(), sessionID)
	var cands []*SessionMessage
	for after, more := int64(0), true; more && len(cands) < hookTakeMax; {
		rows, err := s.db.R.QueryContext(ctx, `SELECT `+messageCols+` FROM session_messages m LEFT JOIN users u ON u.id = m.created_by
			WHERE m.session_id = ? AND m.state = 'queued' AND `+bundleMessageSQL+` AND m.id > ? ORDER BY m.id LIMIT ?`,
			sessionID, after, hookTakePage)
		if err != nil {
			return nil, err
		}
		var page []*SessionMessage
		for rows.Next() {
			m, err := scanMessage(rows)
			if err != nil {
				_ = rows.Close()
				return nil, err
			}
			page = append(page, m)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		for _, m := range page {
			after = m.ID
			if len(cands) >= hookTakeMax || !s.bundleMessageEligible(ctx, sessionID, m, held, true) {
				continue
			}
			cands = append(cands, m)
		}
		more = len(page) == hookTakePage
	}
	return fitMessages(cands, room), nil
}

// bundleMessageEligible checks whether queued message m may be bundled right
// now: not held by an active wp ship wait, not a round-bound active audit, and
// not stale review:/check: news for an ended round. When cancelEnded is true,
// ended-round review:/check: rows are cancelled in the database.
func (s *Service) bundleMessageEligible(ctx context.Context, sessionID int64, m *SessionMessage, held func(*SessionMessage) bool, cancelEnded bool) bool {
	if held(m) {
		return false
	}
	if !m.passive && strings.HasPrefix(m.stepKey, "audit:") {
		roundAudit, err := isRoundAuditMessage(ctx, s.db.R, m.stepKey)
		if err != nil {
			s.log.WarnContext(ctx, "session bundle: check audit origin", "session", sessionID, "message", m.ID, "step_key", m.stepKey, "err", err)
			return false
		}
		if roundAudit {
			return false
		}
	}
	if !m.passive && (strings.HasPrefix(m.stepKey, "review:") || strings.HasPrefix(m.stepKey, "check:")) {
		ended, err := roundNewsEnded(ctx, s.db.R, m.stepKey)
		if err != nil {
			s.log.WarnContext(ctx, "session bundle: check round state", "session", sessionID, "message", m.ID, "step_key", m.stepKey, "err", err)
			return false
		}
		if ended {
			if cancelEnded {
				if _, cerr := s.writeRows(ctx, `UPDATE session_messages SET state = 'cancelled' WHERE id = ? AND state = 'queued'`, m.ID); cerr != nil {
					s.log.WarnContext(ctx, "session bundle: cancel ended round news", "session", sessionID, "message", m.ID, "step_key", m.stepKey, "err", cerr)
				}
			}
			return false
		}
	}
	if !m.passive && (strings.HasPrefix(m.stepKey, "safety_release:") || strings.HasPrefix(m.stepKey, "request:")) {
		stale, err := s.queuedWakeupStale(ctx, s.db.R, m.stepKey)
		if err != nil {
			s.log.WarnContext(ctx, "session bundle: check wakeup currency", "session", sessionID, "message", m.ID, "step_key", m.stepKey, "err", err)
			return false
		}
		if stale {
			if cancelEnded {
				if _, cerr := s.writeRows(ctx, `UPDATE session_messages SET state = 'cancelled' WHERE id = ? AND state = 'queued'`, m.ID); cerr != nil {
					s.log.WarnContext(ctx, "session bundle: cancel stale wakeup", "session", sessionID, "message", m.ID, "step_key", m.stepKey, "err", cerr)
				}
			}
			return false
		}
	}
	return true
}

// isRoundAuditMessage reports whether an audit:<id>:... message belongs to a
// pre-PR review round (request_key LIKE 'review-round:%'), which has its own
// review:/check: lifecycle and is not bundled as a standalone audit notice.
func isRoundAuditMessage(ctx context.Context, q queryer, stepKey string) (bool, error) {
	_, idStr := stepKeySource(stepKey)
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		return true, nil
	}
	var reqKey string
	if err := q.QueryRowContext(ctx, `SELECT request_key FROM code_audits WHERE id = ?`, id).Scan(&reqKey); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return true, nil
		}
		return false, err
	}
	return strings.HasPrefix(reqKey, "review-round:"), nil
}

// trimBytesUTF8 truncates s to at most maxBytes bytes without splitting a
// multi-byte UTF-8 rune.
func trimBytesUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	i := maxBytes
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i]
}

// fitMessages returns as many messages of list, in order, as MessagesText can
// render within room bytes. If a lone passive message exceeds room, it is
// truncated to fit rather than stranded (passive messages never wake a Stop on
// their own).
func fitMessages(list []*SessionMessage, room int) []*SessionMessage {
	if room <= 0 {
		return nil
	}
	var fit []*SessionMessage
	for _, m := range list {
		if len(MessagesText(append(slices.Clone(fit), m))) <= room {
			fit = append(fit, m)
			continue
		}
		if len(fit) == 0 && m.passive && room >= 200 {
			const suffix = "\n... (truncated to fit hook context)"
			c := *m
			c.Body = ""
			overhead := len(MessagesText([]*SessionMessage{&c})) + len(suffix)
			if keep := room - overhead; keep > 0 {
				c.Body = trimBytesUTF8(m.Body, keep) + suffix
				if len(MessagesText([]*SessionMessage{&c})) <= room {
					fit = append(fit, &c)
				}
			}
		}
	}
	return fit
}

// SessionBundleAck idempotently marks the given decided requests and queued
// bundleable session_messages belonging to the actor's session as delivered,
// clearing any batch_until hold so scheduled wake-ups will not re-prompt the
// session. Non-bundleable messages (such as explicit tell_agent follow-ups)
// are never acked here.
func (s *Service) SessionBundleAck(ctx context.Context, actor *Actor, reqIDs, msgIDs []int64) error {
	if actor == nil || actor.User == nil || actor.User.ID == 0 {
		return ErrUnauthorized
	}
	if len(reqIDs) > 50 || len(msgIDs) > 50 {
		return invalid("at most 50 requests and 50 messages")
	}
	if actor.Session == 0 || (len(reqIDs) == 0 && len(msgIDs) == 0) {
		return nil
	}
	return s.write(ctx, actor, func(t *tx) error {
		now := s.nowMS()
		var reqDelivered, msgDelivered int64
		if len(reqIDs) > 0 {
			scopeSQL, scopeArgs := decisionSessionScopeSQL("requests", actor.Session, actor.ID())
			args := append([]any{now, actor.ID()}, scopeArgs...)
			args = append(args, int64Args(reqIDs)...)
			// #nosec G202 -- only ? placeholders and constant SQL fragments are joined in
			res, err := t.ExecContext(ctx, `UPDATE requests SET delivered_at = ?, batch_until = NULL WHERE user_id = ? AND `+scopeSQL+` AND delivered_at IS NULL AND decided_at IS NOT NULL AND via = '' AND id IN (`+placeholders(len(reqIDs))+`)`, args...)
			if err != nil {
				return err
			}
			reqDelivered, _ = res.RowsAffected()
		}
		if len(msgIDs) > 0 {
			x, err := scanSession(t.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ? AND s.user_id = ?`, actor.Session, actor.ID()), now)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			type ackRow struct {
				id      int64
				stepKey string
				passive bool
			}
			// #nosec G202 -- only ? placeholders and constant SQL fragments are joined in
			rows, err := t.QueryContext(ctx, `SELECT m.id, m.step_key, m.passive FROM session_messages m
				WHERE m.session_id = ? AND m.state = 'queued' AND `+bundleMessageSQL+` AND m.id IN (`+placeholders(len(msgIDs))+`) ORDER BY m.id`,
				append([]any{actor.Session}, int64Args(msgIDs)...)...)
			if err != nil {
				return err
			}
			var matched []ackRow
			for rows.Next() {
				var row ackRow
				if err := rows.Scan(&row.id, &row.stepKey, &row.passive); err != nil {
					_ = rows.Close()
					return err
				}
				matched = append(matched, row)
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return err
			}
			if err := rows.Close(); err != nil {
				return err
			}
			for _, row := range matched {
				if !row.passive && strings.HasPrefix(row.stepKey, "audit:") {
					roundAudit, err := isRoundAuditMessage(ctx, t, row.stepKey)
					if err != nil {
						return err
					}
					if roundAudit {
						continue
					}
				}
				res, err := t.ExecContext(ctx, `UPDATE session_messages SET state = 'delivered', via = 'tool', delivered_at = ?, batch_until = NULL WHERE id = ? AND session_id = ? AND state = 'queued'`,
					now, row.id, actor.Session)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n > 0 {
					msgDelivered += n
					s.log.InfoContext(ctx, "session message delivered by the hook", "message", row.id, "session", x.ID, "cli", x.CLI, "via", "tool", "step_key", row.stepKey)
					t.emit(sessionEvent(EvSessionMessage, x, map[string]any{"message": row.id, "via": "tool"}))
				}
			}
		}
		if reqDelivered > 0 || msgDelivered > 0 {
			s.log.InfoContext(ctx, "session bundle delivered by the hook", "session", actor.Session, "requests", reqDelivered, "messages", msgDelivered, "via", "tool")
		}
		return nil
	})
}

// pendingSessionsForMachine returns the cli_ids of live, non-left-alone
// sessions on machine owned by userID that currently have at least one
// bundleable decided request or unheld queued message that fits in bundleRoom.
// When cliIDs is non-empty, only those sessions are checked; otherwise the 200
// most recently active sessions on machine are checked. Returns nil on read
// error so the caller does not mistakenly treat sessions as clean.
func (s *Service) pendingSessionsForMachine(ctx context.Context, actor *Actor, machine string, cliIDs []string, paused bool) []string {
	if paused || actor == nil || actor.User == nil || actor.User.ID == 0 || machine == "" {
		return []string{}
	}
	userID := actor.ID()
	args := []any{userID, machine}
	cliFilter := ""
	if len(cliIDs) > 0 {
		cliFilter = ` AND s.cli_id IN (` + placeholders(len(cliIDs)) + `)`
		for _, id := range cliIDs {
			args = append(args, id)
		}
	}
	for _, st := range decidedStates {
		args = append(args, st)
	}
	args = append(args, notAQuestion)
	// #nosec G202 -- only ? placeholders and constant SQL fragments are joined in
	rows, err := s.db.R.QueryContext(ctx, `SELECT s.id, s.cli_id FROM agent_sessions s
		WHERE s.user_id = ? AND s.machine = ? AND s.ended_at IS NULL AND s.left_alone_at IS NULL AND s.cli_id != ''
		AND `+isCurrentT3ThreadHeadSSQL+cliFilter+`
		AND (
			EXISTS (
				SELECT 1 FROM requests r
				WHERE r.user_id = s.user_id
					AND (r.session_id = s.id OR EXISTS (
						SELECT 1 FROM agent_sessions prev
						WHERE prev.id = r.session_id AND prev.user_id = s.user_id
							AND (prev.ended_at IS NOT NULL OR prev.state = 'ended' OR (prev.t3_thread_id != '' AND prev.left_alone_at IS NULL AND NOT `+isCurrentT3ThreadHeadPrevSQL+`))
							AND `+inheritedDecisionMatchRSSQL+`
					))
					AND r.decided_at IS NOT NULL AND r.delivered_at IS NULL AND r.via = ''
					AND r.state IN (`+placeholders(len(decidedStates))+`)
					AND NOT (r.state = 'dismissed' AND r.decision = 'dismiss' AND (r.note = '' OR r.note = ?) AND r.blocking = 0 AND r.followup != 'on')
			)
			OR EXISTS (
				SELECT 1 FROM session_messages m
				WHERE m.session_id = s.id AND m.state = 'queued' AND `+bundleMessageSQL+`
			)
		)
		ORDER BY s.last_seen_at DESC, s.id DESC LIMIT 200`, args...)
	if err != nil {
		s.log.WarnContext(ctx, "pending sessions for pulse", "machine", machine, "err", err)
		return nil
	}
	type cand struct {
		id    int64
		cliID string
	}
	var cands []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.id, &c.cliID); err != nil {
			_ = rows.Close()
			s.log.WarnContext(ctx, "pending sessions for pulse: scan", "machine", machine, "err", err)
			return nil
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		s.log.WarnContext(ctx, "pending sessions for pulse: rows", "machine", machine, "err", err)
		return nil
	}
	if err := rows.Close(); err != nil {
		s.log.WarnContext(ctx, "pending sessions for pulse: close", "machine", machine, "err", err)
		return nil
	}
	out := []string{}
	for _, c := range cands {
		if s.sessionHasDeliverableBundle(ctx, actor, c.id) {
			out = append(out, c.cliID)
		}
	}
	return out
}

// sessionHasDeliverableBundle verifies a candidate session actually has at
// least one non-quiet decided request or unheld, live bundleable message that
// fits within bundleRoom so pulse hints don't trigger useless fetches for
// shipWait-held, ended-round, or oversized items.
func (s *Service) sessionHasDeliverableBundle(ctx context.Context, actor *Actor, sessionID int64) bool {
	where, args := decisionsWhere(actor, &AgentSession{ID: sessionID}, false)
	// Page by id so quiet dismissals sorting first cannot hide a deliverable
	// request behind them.
	for after, more := int64(0), true; more; {
		reqs, err := s.loadRequests(ctx, actor, true, where+` AND r.id > ? ORDER BY r.id LIMIT ?`, append(slices.Clone(args), after, hookTakePage)...)
		if err != nil {
			s.log.WarnContext(ctx, "pulse deliverable check: requests", "session", sessionID, "err", err)
			break
		}
		more = len(reqs) == hookTakePage
		for _, r := range reqs {
			after = r.ID
		}
		reqs = slices.DeleteFunc(reqs, func(r *Request) bool { return r.quiet() })
		if len(fitDecisions(reqs, bundleRoom)) > 0 {
			return true
		}
	}
	held := s.shipWaits.holder(ctx, s.db.R, s.now(), sessionID)
	// Page by id so held or ended-round rows sorting first cannot hide an
	// eligible message behind them.
	for after, more := int64(0), true; more; {
		rows, err := s.db.R.QueryContext(ctx, `SELECT `+messageCols+` FROM session_messages m LEFT JOIN users u ON u.id = m.created_by
			WHERE m.session_id = ? AND m.state = 'queued' AND `+bundleMessageSQL+` AND m.id > ? ORDER BY m.id LIMIT ?`, sessionID, after, hookTakePage)
		if err != nil {
			s.log.WarnContext(ctx, "pulse deliverable check: messages", "session", sessionID, "err", err)
			return false
		}
		var page []*SessionMessage
		for rows.Next() {
			m, err := scanMessage(rows)
			if err != nil {
				_ = rows.Close()
				s.log.WarnContext(ctx, "pulse deliverable check: scan message", "session", sessionID, "err", err)
				return false
			}
			page = append(page, m)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			s.log.WarnContext(ctx, "pulse deliverable check: rows", "session", sessionID, "err", err)
			return false
		}
		for _, m := range page {
			after = m.ID
			if !s.bundleMessageEligible(ctx, sessionID, m, held, false) {
				continue
			}
			// fitMessages is what delivery uses, so a lone passive message
			// too long for the room still counts: it is truncated to fit.
			if len(fitMessages([]*SessionMessage{m}, bundleRoom)) > 0 {
				return true
			}
		}
		more = len(page) == hookTakePage
	}
	return false
}
