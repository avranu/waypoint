package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// PR-merge subscription states (WP-2737).
const (
	PRMergeSubWaiting       = "waiting"
	PRMergeSubNotified      = "notified"
	PRMergeSubCancelled     = "cancelled"
	PRMergeSubExpired       = "expired"
	PRMergeSubAlreadyMerged = "already_merged"
	PRMergeSubAlreadyClosed = "already_closed"
)

// Bounds on PR-merge subscriptions (WP-2737). They keep one session or account
// from accumulating unbounded server-side watches: 20 per session covers a
// stacked-PR chain with headroom, 100 per account several concurrent chains.
// The TTL matches t3WakeupHorizon, the longest a silent T3 thread is still
// woken; the note is a short reminder to the woken agent, not a document; and a
// merge wakes at most prMergeNotifyBatchMax subscribers per event.
const (
	maxPRMergeSubsPerSession = 20
	maxPRMergeSubsPerUser    = 100
	prMergeSubTTL            = t3WakeupHorizon
	maxPRMergeNoteLen        = 500
	prMergeNotifyBatchMax    = 200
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
	var endedAt sql.NullInt64
	if err := s.db.R.QueryRowContext(ctx, `SELECT user_id, state, last_seen_at, ended_at, t3_thread_id FROM agent_sessions WHERE id = ?`, actor.Session).
		Scan(&sessUser, &sessState, &lastSeen, &endedAt, &rawT3); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, notFound("session")
		}
		return nil, err
	}
	if sessUser != actor.ID() {
		return nil, ErrForbidden
	}
	if endedAt.Valid || sessionState(sessState, lastSeen, nowMS) == SessionEnded {
		return nil, invalid("the current session has ended")
	}
	t3Thread := cleanT3ThreadID(rawT3)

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
		switch cur.State {
		case "merged":
			sub.State = PRMergeSubAlreadyMerged
			sub.MergedSHA = cmp(s.mergedSHA(ctx, cur), cur.HeadSHA)
		case "closed":
			sub.State = PRMergeSubAlreadyClosed
		default:
			// Only called for a terminal pull request; never report an
			// open or draft one as closed.
			sub.State = PRMergeSubWaiting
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
				s.log.InfoContext(ctx, "pr merge subscribe: per-session cap", "pr", prID, "session", actor.Session, "active", sessActive)
				return invalid("this session already has %d active PR merge subscriptions (maximum %d); cancel one first", sessActive, maxPRMergeSubsPerSession)
			}
			if err := t.QueryRowContext(ctx, `SELECT count(*) FROM pr_merge_subscriptions WHERE user_id = ? AND state = ? AND expires_at > ?`,
				actor.ID(), PRMergeSubWaiting, nowMS).Scan(&userActive); err != nil {
				return err
			}
			if userActive >= maxPRMergeSubsPerUser {
				s.log.InfoContext(ctx, "pr merge subscribe: per-user cap", "pr", prID, "user", actor.ID(), "active", userActive)
				return invalid("account already has %d active PR merge subscriptions (maximum %d); cancel stale ones first", userActive, maxPRMergeSubsPerUser)
			}
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO pr_merge_subscriptions
			(pr_id, session_id, user_id, t3_thread_id, note, state, created_at, updated_at, expires_at, fired_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)
			ON CONFLICT(pr_id, session_id) DO UPDATE SET
				user_id = excluded.user_id,
				t3_thread_id = excluded.t3_thread_id,
				note = CASE WHEN excluded.note != '' THEN excluded.note ELSE pr_merge_subscriptions.note END,
				state = excluded.state,
				updated_at = excluded.updated_at,
				expires_at = excluded.expires_at,
				fired_at = NULL`,
			prID, actor.Session, actor.ID(), t3Thread, note, PRMergeSubWaiting, nowMS, nowMS, expiresMS); err != nil {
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

// onPRMergeNotify reacts to a pull request merging or closing on the event bus
// and wakes every live subscribed session/T3 thread once (WP-2737).
func (s *Service) onPRMergeNotify(ctx context.Context, e *Event) {
	if e == nil || e.Kind != EvPRActivity || (e.New != "merged" && e.New != "closed") {
		return
	}
	prID := dataInt(e, "pr_id")
	if prID == 0 {
		return
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil || pr == nil || (pr.State != "merged" && pr.State != "closed") {
		return
	}
	nowMS := s.nowMS()
	type subRow struct {
		id        int64
		sessionID int64
		userID    int64
		note      string
		updatedAt int64
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, session_id, user_id, note, updated_at
		FROM pr_merge_subscriptions
		WHERE pr_id = ? AND state = ? AND expires_at > ?
		ORDER BY id ASC LIMIT ?`, prID, PRMergeSubWaiting, nowMS, prMergeNotifyBatchMax)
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
	// Rows read before an iteration error are still woken; the unread ones stay
	// waiting, and the next sweep that sees the pull request merged (or a
	// repeat merge event) delivers them.
	if rerr := rows.Err(); rerr != nil {
		s.log.WarnContext(ctx, "pr merge notify: read subscriptions", "pr", prID, "read", len(subs), "err", rerr)
	}
	rows.Close()
	if len(subs) == 0 {
		return
	}
	for _, sub := range subs {
		// A session silent for 24h still gets the message queued (delivered at
		// its next start, or at once for a T3 thread within t3WakeupHorizon);
		// only one that ended, was left alone, is gone, or whose owner lost
		// access consumes the subscription without a message.
		live := s.sessionQueueable(ctx, sub.sessionID)
		allowed := false
		why := ""
		if !live {
			why = "session ended or left alone"
		} else if u, uerr := s.userByID(ctx, s.db.R, sub.userID); uerr != nil || u == nil || u.Disabled {
			why = "subscriber disabled or gone"
		} else if _, aerr := s.prAuthority(ctx, &Actor{User: u}, pr, RoleViewer); aerr != nil {
			why = "subscriber lost access to the pull request"
		} else {
			allowed = true
		}
		stepKey := fmt.Sprintf("pr_merge:%d:%d:%s:%d", pr.ID, sub.sessionID, pr.State, sub.updatedAt)
		body := prMergeNotifyText(pr, sub.note)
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
			if !allowed {
				s.log.InfoContext(ctx, "pr merge notify: subscription consumed without wakeup", "pr", pr.ID, "subscription", sub.id, "session", sub.sessionID, "why", why)
				return nil
			}
			// Automated PR merge notification: created_by = NULL so FromPerson
			// stays false and never lifts a quota-guard stop or command guard.
			mres, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO session_messages
				(session_id, body, step_key, created_by, created_at, passive, agent, automation_id)
				VALUES (?, ?, ?, NULL, ?, 0, '', NULL)`, sub.sessionID, body, stepKey, nowMS)
			if err != nil {
				return err
			}
			if mn, _ := mres.RowsAffected(); mn > 0 {
				queued = true
			}
			return nil
		})
		if err != nil {
			s.log.WarnContext(ctx, "pr merge notify: record wakeup", "pr", pr.ID, "subscription", sub.id, "session", sub.sessionID, "err", err)
			continue
		}
		if queued {
			s.stopWaits.wake(sub.sessionID)
			s.postToSession(ctx, sub.sessionID, true)
			s.log.InfoContext(ctx, "pr merge notify: wakeup queued", "pr", pr.ID, "subscription", sub.id, "session", sub.sessionID)
		}
	}
}

func prMergeNotifyText(pr *PullRequest, note string) string {
	title := strings.TrimSpace(pr.Title)
	titlePart := ""
	if title != "" {
		titlePart = fmt.Sprintf(" (%s)", title)
	}
	var msg string
	if pr.State == "merged" {
		shaPart := ""
		if pr.HeadSHA != "" {
			shaPart = " at " + short(pr.HeadSHA)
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
