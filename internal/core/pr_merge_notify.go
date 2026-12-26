package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// evPRStateEnded is a private internal event emitted by recordPR whenever a
// pull request transitions from open/draft to merged or closed, regardless of
// project attachment or Outside status (WP-2737).
const evPRStateEnded = "pr.state_ended"

// PR-merge subscription states (WP-2737).
const (
	PRMergeSubWaiting       = "waiting"
	PRMergeSubNotified      = "notified"
	PRMergeSubCancelled     = "cancelled"
	PRMergeSubExpired       = "expired"
	PRMergeSubAlreadyMerged = "already_merged"
	PRMergeSubAlreadyClosed = "already_closed"
)

const (
	// maxPRMergeSubsPerSession caps active subscriptions per session so one
	// stacked-PR session can watch a reasonable stack without unbounded rows.
	maxPRMergeSubsPerSession = 20
	// maxPRMergeSubsPerUser caps total active subscriptions across an account's
	// sessions to bound CheckArmedHeads reconciliation and merge fanout work.
	maxPRMergeSubsPerUser = 100
	// prMergeSubTTL bounds subscription lifetime to one week (matching
	// t3WakeupAfter) so abandoned subscriptions age out automatically.
	prMergeSubTTL = 7 * 24 * time.Hour
	// maxPRMergeNoteLen bounds the optional user reminder carried into the
	// wakeup prompt.
	maxPRMergeNoteLen = 500
	// prMergeNotifyBatchMax bounds how many subscribers one merge event fans
	// out to synchronously on the event bus.
	prMergeNotifyBatchMax = 200
)

// PRMergeNotifyInput registers an event-driven PR-merge wakeup for the caller's session.
type PRMergeNotifyInput struct {
	Note string `json:"note,omitempty"`
}

// PRMergeSubscription is a session's server-persisted subscription to be woken
// when a pull request merges or closes without merging (WP-2737).
type PRMergeSubscription struct {
	ID         int64     `json:"id,omitempty"`
	PRID       int64     `json:"pr_id"`
	Repo       string    `json:"repo"`
	Number     int       `json:"number"`
	URL        string    `json:"url"`
	PRState    string    `json:"pr_state"`
	MergedSHA  string    `json:"merged_sha,omitempty"`
	SessionID  int64     `json:"session_id"`
	T3ThreadID string    `json:"t3_thread_id,omitempty"`
	Note       string    `json:"note,omitempty"`
	State      string    `json:"state"`
	CreatedAt  time.Time `json:"created_at,omitempty"`
	ExpiresAt  time.Time `json:"expires_at,omitempty"`
}

// SubscribePRMerge registers (or refreshes) an idempotent, bounded subscription
// so Waypoint wakes the caller's session/T3 thread automatically when prID
// merges or closes without merging (WP-2737). If the pull request is already
// merged or closed, it returns that state immediately without inserting a row.
func (s *Service) SubscribePRMerge(ctx context.Context, actor *Actor, prID int64, in PRMergeNotifyInput) (*PRMergeSubscription, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	if actor.Session == 0 {
		return nil, invalid("subscribing to PR merge notifications requires an active agent session (X-Waypoint-Session)")
	}
	note := strings.TrimSpace(in.Note)
	if len(note) > maxPRMergeNoteLen {
		return nil, invalid("a PR merge notification note can be at most %d characters", maxPRMergeNoteLen)
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return nil, err
	}
	if _, err := s.prAuthority(ctx, actor, pr, RoleViewer); err != nil {
		return nil, err
	}
	now := s.now()
	nowMS := now.UnixMilli()
	var sessUser, lastSeen int64
	var sessState, rawT3 string
	var endedAt, leftAlone sql.NullInt64
	if err := s.db.R.QueryRowContext(ctx, `SELECT user_id, state, last_seen_at, ended_at, left_alone_at, t3_thread_id FROM agent_sessions WHERE id = ?`, actor.Session).
		Scan(&sessUser, &sessState, &lastSeen, &endedAt, &leftAlone, &rawT3); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, notFound("session")
		}
		return nil, err
	}
	if sessUser != actor.ID() {
		return nil, ErrForbidden
	}
	if leftAlone.Valid {
		return nil, invalid("this session is marked leave-alone and will not receive wakeups")
	}
	t3Thread := cleanT3ThreadID(rawT3)
	if endedAt.Valid || sessState == SessionEnded || !sessionWithinWakeupWindow(lastSeen, nowMS, t3Thread != "") {
		return nil, invalid("the current session has ended")
	}

	terminal := func(cur *PullRequest) *PRMergeSubscription {
		sub := &PRMergeSubscription{
			PRID:       cur.ID,
			Repo:       cur.Repo,
			Number:     cur.Number,
			URL:        cur.URL,
			PRState:    cur.State,
			SessionID:  actor.Session,
			T3ThreadID: t3Thread,
			Note:       note,
		}
		if cur.State == "merged" {
			sub.State = PRMergeSubAlreadyMerged
			sub.MergedSHA = cmp(s.mergedSHA(ctx, cur), cur.HeadSHA)
		} else {
			sub.State = PRMergeSubAlreadyClosed
		}
		return sub
	}
	if pr.State == "merged" || pr.State == "closed" {
		return terminal(pr), nil
	}

	expiresAt := now.Add(prMergeSubTTL)
	expiresMS := expiresAt.UnixMilli()
	var (
		subID      int64
		createdMS  int64
		storedNote string
		raced      *PullRequest
	)
	err = s.write(ctx, actor, func(t *tx) error {
		cur, err := s.prByID(ctx, t, prID)
		if err != nil {
			return err
		}
		if cur.State == "merged" || cur.State == "closed" {
			raced = cur
			return nil
		}
		var existingState string
		var existingExpires int64
		err = t.QueryRowContext(ctx, `SELECT state, expires_at FROM pr_merge_subscriptions WHERE pr_id = ? AND session_id = ?`, prID, actor.Session).
			Scan(&existingState, &existingExpires)
		alreadyActive := err == nil && existingState == PRMergeSubWaiting && existingExpires > nowMS
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if !alreadyActive {
			var sessActive, userActive int
			if err := t.QueryRowContext(ctx, `SELECT count(*) FROM pr_merge_subscriptions WHERE session_id = ? AND state = ? AND expires_at > ?`,
				actor.Session, PRMergeSubWaiting, nowMS).Scan(&sessActive); err != nil {
				return err
			}
			if sessActive >= maxPRMergeSubsPerSession {
				s.log.InfoContext(ctx, "pr merge notify: session subscription cap reached", "session", actor.Session, "active", sessActive, "max", maxPRMergeSubsPerSession)
				return invalid("this session already has %d active PR merge subscriptions (maximum %d); cancel one first", sessActive, maxPRMergeSubsPerSession)
			}
			if err := t.QueryRowContext(ctx, `SELECT count(*) FROM pr_merge_subscriptions WHERE user_id = ? AND state = ? AND expires_at > ?`,
				actor.ID(), PRMergeSubWaiting, nowMS).Scan(&userActive); err != nil {
				return err
			}
			if userActive >= maxPRMergeSubsPerUser {
				s.log.InfoContext(ctx, "pr merge notify: account subscription cap reached", "user", actor.ID(), "active", userActive, "max", maxPRMergeSubsPerUser)
				return invalid("account already has %d active PR merge subscriptions (maximum %d); cancel stale ones first", userActive, maxPRMergeSubsPerUser)
			}
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO pr_merge_subscriptions
			(pr_id, session_id, user_id, note, state, created_at, updated_at, expires_at, fired_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULL)
			ON CONFLICT(pr_id, session_id) DO UPDATE SET
				user_id = excluded.user_id,
				note = CASE WHEN excluded.note != '' THEN excluded.note ELSE pr_merge_subscriptions.note END,
				state = excluded.state,
				updated_at = excluded.updated_at,
				expires_at = excluded.expires_at,
				fired_at = NULL`,
			prID, actor.Session, actor.ID(), note, PRMergeSubWaiting, nowMS, nowMS, expiresMS); err != nil {
			return err
		}
		return t.QueryRowContext(ctx, `SELECT id, note, created_at FROM pr_merge_subscriptions WHERE pr_id = ? AND session_id = ?`,
			prID, actor.Session).Scan(&subID, &storedNote, &createdMS)
	})
	if err != nil {
		return nil, err
	}
	if raced != nil {
		return terminal(raced), nil
	}
	return &PRMergeSubscription{
		ID:         subID,
		PRID:       pr.ID,
		Repo:       pr.Repo,
		Number:     pr.Number,
		URL:        pr.URL,
		PRState:    pr.State,
		SessionID:  actor.Session,
		T3ThreadID: t3Thread,
		Note:       storedNote,
		State:      PRMergeSubWaiting,
		CreatedAt:  msTime(createdMS),
		ExpiresAt:  expiresAt,
	}, nil
}

// UnsubscribePRMerge cancels the caller's active PR-merge subscription on prID.
func (s *Service) UnsubscribePRMerge(ctx context.Context, actor *Actor, prID int64) (bool, error) {
	if actor == nil || actor.User == nil {
		return false, ErrUnauthorized
	}
	if actor.Session == 0 {
		return false, invalid("cancelling a PR merge subscription requires an active agent session (X-Waypoint-Session)")
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return false, err
	}
	if _, err := s.prAuthority(ctx, actor, pr, RoleViewer); err != nil {
		return false, err
	}
	var cancelled bool
	err = s.write(ctx, actor, func(t *tx) error {
		res, err := t.ExecContext(ctx, `UPDATE pr_merge_subscriptions SET state = ?, updated_at = ?
			WHERE pr_id = ? AND session_id = ? AND user_id = ? AND state = ?`,
			PRMergeSubCancelled, s.nowMS(), prID, actor.Session, actor.ID(), PRMergeSubWaiting)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		cancelled = n > 0
		return nil
	})
	return cancelled, err
}

// findLiveT3ThreadSuccessor checks whether an ended (not left-alone) subscribed
// session had a bound T3 Code thread that reconnected on a newer live session
// for the same user (Audit 5842.1). Transient DB read errors are returned so
// onPRMergeNotify keeps the subscription waiting for retry (Audit 5923.1).
func (s *Service) findLiveT3ThreadSuccessor(ctx context.Context, userID, origSessionID int64) (int64, error) {
	if userID <= 0 || origSessionID <= 0 {
		return 0, nil
	}
	var rawT3 string
	var leftAlone sql.NullInt64
	if err := s.db.R.QueryRowContext(ctx, `SELECT t3_thread_id, left_alone_at FROM agent_sessions WHERE id = ? AND user_id = ?`, origSessionID, userID).
		Scan(&rawT3, &leftAlone); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	if leftAlone.Valid {
		return 0, nil
	}
	t3Thread := cleanT3ThreadID(rawT3)
	if t3Thread == "" {
		return 0, nil
	}
	t3Cutoff := s.nowMS() - t3WakeupAfter.Milliseconds()
	var sid int64
	var cli, state, succRawT3 string
	var endedAt, succLeftAlone sql.NullInt64
	if err := s.db.R.QueryRowContext(ctx, `SELECT id, cli, state, ended_at, left_alone_at, t3_thread_id FROM agent_sessions
		WHERE user_id = ? AND t3_thread_id = ? AND id != ? AND last_seen_at > ?
		ORDER BY last_seen_at DESC, id DESC LIMIT 1`,
		userID, t3Thread, origSessionID, t3Cutoff).Scan(&sid, &cli, &state, &endedAt, &succLeftAlone, &succRawT3); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	if succLeftAlone.Valid {
		return 0, nil
	}
	if endedAt.Valid || state == SessionEnded {
		if !isEndedTurnT3Claude(cli, succRawT3) {
			return 0, nil
		}
	}
	return sid, nil
}

// onPRMergeNotify reacts to a pull request merging or closing on the event bus
// and wakes every live subscribed session/T3 thread once (WP-2737).
func (s *Service) onPRMergeNotify(ctx context.Context, e *Event) {
	if e == nil || e.Kind != evPRStateEnded {
		return
	}
	prID := dataInt(e, "pr_id")
	if prID == 0 {
		return
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			s.log.WarnContext(ctx, "pr merge notify: load pull request", "pr", prID, "err", err)
		}
		return
	}
	if pr == nil || (pr.State != "merged" && pr.State != "closed") {
		return
	}
	mergeSHA, _ := e.Data["merge_sha"].(string)
	mergeSHA = strings.TrimSpace(mergeSHA)
	mergeSHAResolved := pr.State != "merged" || mergeSHA != ""
	nowMS := s.nowMS()
	type subRow struct {
		id        int64
		sessionID int64
		userID    int64
		note      string
		updatedAt int64
	}
	var lastID int64
	for {
		rows, err := s.db.R.QueryContext(ctx, `SELECT id, session_id, user_id, note, updated_at
			FROM pr_merge_subscriptions
			WHERE pr_id = ? AND state = ? AND expires_at > ? AND id > ?
			ORDER BY id ASC LIMIT ?`, prID, PRMergeSubWaiting, nowMS, lastID, prMergeNotifyBatchMax)
		if err != nil {
			s.log.WarnContext(ctx, "pr merge notify: read subscriptions", "pr", prID, "err", err)
			return
		}
		var subs []subRow
		for rows.Next() {
			var r subRow
			if serr := rows.Scan(&r.id, &r.sessionID, &r.userID, &r.note, &r.updatedAt); serr != nil {
				s.log.WarnContext(ctx, "pr merge notify: scan subscription", "pr", prID, "err", serr)
				continue
			}
			subs = append(subs, r)
		}
		if rerr := rows.Err(); rerr != nil {
			s.log.WarnContext(ctx, "pr merge notify: iterate subscriptions", "pr", prID, "err", rerr)
		}
		rows.Close()
		if len(subs) == 0 {
			return
		}
		// Resolve missing merge_sha from the forge lazily only when at least one
		// waiting subscription exists so PR merges with zero subscribers never
		// stall event-bus dispatch on an outbound HTTP GetPR call (Audit 6498.4).
		if !mergeSHAResolved {
			mergeSHA = strings.TrimSpace(s.mergedSHA(ctx, pr))
			mergeSHAResolved = true
		}
		for _, sub := range subs {
			lastID = sub.id
			targetSessionID := sub.sessionID
			live, lerr := s.sessionLiveForWakeup(ctx, targetSessionID)
			if lerr != nil {
				s.log.WarnContext(ctx, "pr merge notify: check session live (leaving waiting for retry)", "pr", pr.ID, "subscription", sub.id, "session", sub.sessionID, "err", lerr)
				continue
			}
			if !live {
				succ, serr := s.findLiveT3ThreadSuccessor(ctx, sub.userID, sub.sessionID)
				if serr != nil {
					s.log.WarnContext(ctx, "pr merge notify: lookup T3 successor (leaving waiting for retry)", "pr", pr.ID, "subscription", sub.id, "session", sub.sessionID, "err", serr)
					continue
				}
				if succ > 0 {
					targetSessionID = succ
					live = true
				}
			}
			allowed := false
			if live {
				u, uerr := s.userByID(ctx, s.db.R, sub.userID)
				if uerr != nil {
					if !errors.Is(uerr, ErrNotFound) && !errors.Is(uerr, sql.ErrNoRows) {
						s.log.WarnContext(ctx, "pr merge notify: read subscriber user (leaving waiting for retry)", "pr", pr.ID, "subscription", sub.id, "user", sub.userID, "err", uerr)
						continue
					}
				} else if u != nil && !u.Disabled {
					_, aerr := s.prAuthority(ctx, &Actor{User: u}, pr, RoleViewer)
					if aerr == nil {
						allowed = true
					} else if !errors.Is(aerr, ErrForbidden) && !errors.Is(aerr, ErrUnauthorized) && !errors.Is(aerr, ErrNotFound) {
						s.log.WarnContext(ctx, "pr merge notify: check subscriber authority (leaving waiting for retry)", "pr", pr.ID, "subscription", sub.id, "user", sub.userID, "err", aerr)
						continue
					}
				}
			}
			if !live || !allowed {
				nextState, why := PRMergeSubExpired, "session ended or left alone"
				if live && !allowed {
					nextState, why = PRMergeSubCancelled, "subscriber unauthorized or disabled"
				}
				n, err := s.writeRows(ctx, `UPDATE pr_merge_subscriptions SET state = ?, updated_at = ? WHERE id = ? AND state = ?`,
					nextState, nowMS, sub.id, PRMergeSubWaiting)
				if err != nil {
					s.log.WarnContext(ctx, "pr merge notify: settle ineligible subscription", "pr", pr.ID, "subscription", sub.id, "session", sub.sessionID, "err", err)
				} else if n > 0 {
					s.log.InfoContext(ctx, "pr merge notify: skipped ineligible subscription", "pr", pr.ID, "subscription", sub.id, "session", sub.sessionID, "state", nextState, "why", why)
				}
				continue
			}
			stepKey := fmt.Sprintf("pr_merge:%d:%d:%s:%d", pr.ID, targetSessionID, pr.State, sub.updatedAt)
			body := prMergeNotifyText(pr, mergeSHA, sub.note)
			queued := false
			err := s.write(ctx, SystemActor(), func(t *tx) error {
				res, err := t.ExecContext(ctx, `UPDATE pr_merge_subscriptions SET state = ?, fired_at = ?, updated_at = ?
					WHERE id = ? AND state = ?`, PRMergeSubNotified, nowMS, nowMS, sub.id, PRMergeSubWaiting)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n == 0 {
					return nil
				}
				// Automated PR merge notification: created_by = NULL so FromPerson
				// stays false and never lifts a quota-guard stop or command guard.
				mres, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO session_messages
					(session_id, body, step_key, created_by, created_at, passive, agent, automation_id)
					VALUES (?, ?, ?, NULL, ?, 0, '', NULL)`, targetSessionID, body, stepKey, nowMS)
				if err != nil {
					return err
				}
				if mn, _ := mres.RowsAffected(); mn > 0 {
					queued = true
				}
				return nil
			})
			if err != nil {
				s.log.WarnContext(ctx, "pr merge notify: record wakeup", "pr", pr.ID, "subscription", sub.id, "session", targetSessionID, "err", err)
				continue
			}
			if queued {
				s.log.InfoContext(ctx, "pr merge notify: queued wakeup", "pr", pr.ID, "subscription", sub.id, "session", targetSessionID, "pr_state", pr.State)
				s.stopWaits.wake(targetSessionID)
				s.postToSession(ctx, targetSessionID, true)
			}
		}
		if len(subs) < prMergeNotifyBatchMax {
			return
		}
	}
}

func prMergeNotifyText(pr *PullRequest, mergeSHA, note string) string {
	title := strings.TrimSpace(pr.Title)
	titlePart := ""
	if title != "" {
		titlePart = fmt.Sprintf(" (%s)", title)
	}
	var msg string
	if pr.State == "merged" {
		shaPart := ""
		if landed := cmp(strings.TrimSpace(mergeSHA), pr.HeadSHA); landed != "" {
			shaPart = " at " + short(landed)
		}
		basePart := ""
		if pr.BaseRef != "" {
			basePart = " into " + pr.BaseRef
		}
		msg = fmt.Sprintf("Pull request %s#%d%s merged%s%s: %s", pr.Repo, pr.Number, titlePart, basePart, shaPart, pr.URL)
	} else {
		msg = fmt.Sprintf("Pull request %s#%d%s closed without merging: %s", pr.Repo, pr.Number, titlePart, pr.URL)
	}
	if note = strings.TrimSpace(note); note != "" {
		msg += "\nNote: " + note
	}
	return msg
}

// expirePRMergeSubscriptions transitions expired waiting PR-merge subscriptions
// to expired so active counts stay bounded.
func (s *Service) expirePRMergeSubscriptions(ctx context.Context) {
	nowMS := s.nowMS()
	n, err := s.writeRows(ctx, `UPDATE pr_merge_subscriptions SET state = ?, updated_at = ?
		WHERE state = ? AND expires_at <= ?`, PRMergeSubExpired, nowMS, PRMergeSubWaiting, nowMS)
	if err != nil {
		s.log.WarnContext(ctx, "expire pr merge subscriptions", "err", err)
		return
	}
	if n > 0 {
		s.log.InfoContext(ctx, "expired pr merge subscriptions", "count", n)
	}
}

// retryPendingPRMergeSubscriptions sweeps waiting subscriptions whose target PR
// is already merged or closed (e.g. after a transient notify error or crash) so
// missed deliveries self-heal on CheckArmedHeads (Audit 5885.2).
func (s *Service) retryPendingPRMergeSubscriptions(ctx context.Context) {
	nowMS := s.nowMS()
	rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT pr.id, pr.state
		FROM pr_merge_subscriptions ms
		JOIN pull_requests pr ON pr.id = ms.pr_id
		WHERE ms.state = ? AND ms.expires_at > ? AND pr.state IN ('merged', 'closed')
		ORDER BY pr.id ASC LIMIT ?`, PRMergeSubWaiting, nowMS, prMergeReconcileMax)
	if err != nil {
		s.log.WarnContext(ctx, "retry pending pr merge subscriptions: query", "err", err)
		return
	}
	type pendingPR struct {
		id    int64
		state string
	}
	var pending []pendingPR
	for rows.Next() {
		var p pendingPR
		if serr := rows.Scan(&p.id, &p.state); serr != nil {
			s.log.WarnContext(ctx, "retry pending pr merge subscriptions: scan", "err", serr)
			continue
		}
		pending = append(pending, p)
	}
	if rerr := rows.Err(); rerr != nil {
		s.log.WarnContext(ctx, "retry pending pr merge subscriptions: iterate", "err", rerr)
	}
	rows.Close()
	for _, p := range pending {
		if ctx.Err() != nil {
			return
		}
		s.onPRMergeNotify(ctx, &Event{
			Kind:    evPRStateEnded,
			Private: true,
			Data:    map[string]any{"pr_id": p.id, "state": p.state},
		})
	}
}
