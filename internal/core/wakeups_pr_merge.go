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
	// out to per batch on the event bus.
	prMergeNotifyBatchMax = 200
)

// PRMergeNotifyInput registers an event-driven PR-merge wakeup for the caller's session.
type PRMergeNotifyInput struct {
	Note string `json:"note,omitempty"`
}

// PRMergeSubscription is a session/thread's server-persisted subscription to be
// woken when a pull request merges or closes without merging (WP-2737).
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

// prWasLanded reports whether pull_requests.landed_at is set on prID (i.e.
// landPR closed it on the forge because its commits already landed on base;
// c11781).
func (s *Service) prWasLanded(ctx context.Context, q queryer, prID int64) (bool, error) {
	var landedAt sql.NullInt64
	if err := q.QueryRowContext(ctx, `SELECT landed_at FROM pull_requests WHERE id = ?`, prID).Scan(&landedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return landedAt.Valid, nil
}

// resolvePRMergeSHA picks the best known merge commit SHA without hitting the
// forge when the event or stored pull_requests.merge_sha already has it (5900.5).
func (s *Service) resolvePRMergeSHA(ctx context.Context, pr *PullRequest, hintSHA string) string {
	if sha := strings.TrimSpace(hintSHA); sha != "" {
		return sha
	}
	if sha := strings.TrimSpace(pr.MergeSHA); sha != "" {
		return sha
	}
	return strings.TrimSpace(s.mergedSHA(ctx, pr))
}

// SubscribePRMerge registers (or refreshes) an idempotent, bounded subscription
// so Waypoint wakes the caller's session/T3 thread automatically when prID
// merges or closes without merging (WP-2737). For T3-bound sessions, the active
// subscription is keyed by (pr_id, user_id, t3_thread_id) so re-subscribing
// after a session reconnect updates the existing watch in place rather than
// creating duplicate rows (c11787). If the pull request is already merged or
// closed, it returns that state immediately without inserting a row.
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
	st, err := s.readSessionWakeState(ctx, actor.Session)
	if err != nil {
		return nil, err
	}
	if !st.exists {
		return nil, notFound("session")
	}
	if st.userID != actor.ID() {
		return nil, ErrForbidden
	}
	if st.leftAlone {
		return nil, invalid("this session is marked leave-alone and will not receive wakeups")
	}
	if st.ended || !sessionWithinWakeupWindow(st.lastSeen, nowMS, st.t3Thread != "") {
		return nil, invalid("the current session has ended")
	}
	t3Thread := st.t3Thread

	terminal := func(cur *PullRequest, landed bool) *PRMergeSubscription {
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
		if cur.State == "merged" || (cur.State == "closed" && landed) {
			sub.State = PRMergeSubAlreadyMerged
			sub.MergedSHA = cmp(s.resolvePRMergeSHA(ctx, cur, ""), cur.HeadSHA)
		} else if cur.State == "closed" {
			sub.State = PRMergeSubAlreadyClosed
		} else {
			sub.State = PRMergeSubWaiting
		}
		return sub
	}
	if pr.State == "merged" || pr.State == "closed" {
		landed, err := s.prWasLanded(ctx, s.db.R, pr.ID)
		if err != nil {
			return nil, err
		}
		return terminal(pr, landed), nil
	}

	expiresAt := now.Add(prMergeSubTTL)
	expiresMS := expiresAt.UnixMilli()
	var (
		subID       int64
		createdMS   int64
		storedNote  string
		raced       *PullRequest
		racedLanded bool
	)
	err = s.write(ctx, actor, func(t *tx) error {
		cur, err := s.prByID(ctx, t, prID)
		if err != nil {
			return err
		}
		if cur.State == "merged" || cur.State == "closed" {
			landed, lerr := s.prWasLanded(ctx, t, cur.ID)
			if lerr != nil {
				return lerr
			}
			raced = cur
			racedLanded = landed
			return nil
		}

		// For T3-bound sessions, check for an existing waiting subscription on
		// the same (pr_id, user_id, t3_thread_id) across session reconnects.
		var threadSubID, threadSubSess, threadSubExp int64
		if t3Thread != "" {
			err := t.QueryRowContext(ctx, `SELECT id, session_id, expires_at FROM pr_merge_subscriptions
				WHERE pr_id = ? AND user_id = ? AND t3_thread_id = ? AND state = ?`,
				prID, actor.ID(), t3Thread, PRMergeSubWaiting).
				Scan(&threadSubID, &threadSubSess, &threadSubExp)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}

		var existingState string
		var existingExpires int64
		err = t.QueryRowContext(ctx, `SELECT state, expires_at FROM pr_merge_subscriptions WHERE pr_id = ? AND session_id = ?`, prID, actor.Session).
			Scan(&existingState, &existingExpires)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		alreadyActiveForSession := err == nil && existingState == PRMergeSubWaiting && existingExpires > nowMS
		alreadyActiveForThread := threadSubID > 0 && threadSubExp > nowMS

		// For T3-bound sessions the active watch cap is per T3 thread (matching
		// thread-scoped watch identity), and for non-T3 sessions it is per
		// session. Refreshing/moving an existing active watch adds 0 to either
		// scope and can never exceed the cap on the destination session
		// (Audit 5999.5, c12231).
		if !alreadyActiveForSession && !alreadyActiveForThread {
			var scopeActive int
			if t3Thread != "" {
				if err := t.QueryRowContext(ctx, `SELECT count(*) FROM pr_merge_subscriptions WHERE user_id = ? AND t3_thread_id = ? AND state = ? AND expires_at > ?`,
					actor.ID(), t3Thread, PRMergeSubWaiting, nowMS).Scan(&scopeActive); err != nil {
					return err
				}
				if scopeActive >= maxPRMergeSubsPerSession {
					s.log.InfoContext(ctx, "pr merge notify: thread subscription cap reached", "session", actor.Session, "t3_thread", t3Thread, "active", scopeActive, "max", maxPRMergeSubsPerSession)
					return invalid("this thread already has %d active PR merge subscriptions (maximum %d); cancel one first", scopeActive, maxPRMergeSubsPerSession)
				}
			} else {
				if err := t.QueryRowContext(ctx, `SELECT count(*) FROM pr_merge_subscriptions WHERE session_id = ? AND state = ? AND expires_at > ?`,
					actor.Session, PRMergeSubWaiting, nowMS).Scan(&scopeActive); err != nil {
					return err
				}
				if scopeActive >= maxPRMergeSubsPerSession {
					s.log.InfoContext(ctx, "pr merge notify: session subscription cap reached", "session", actor.Session, "active", scopeActive, "max", maxPRMergeSubsPerSession)
					return invalid("this session already has %d active PR merge subscriptions (maximum %d); cancel one first", scopeActive, maxPRMergeSubsPerSession)
				}
			}

			var userActive int
			if err := t.QueryRowContext(ctx, `SELECT count(*) FROM pr_merge_subscriptions WHERE user_id = ? AND state = ? AND expires_at > ?`,
				actor.ID(), PRMergeSubWaiting, nowMS).Scan(&userActive); err != nil {
				return err
			}
			if userActive >= maxPRMergeSubsPerUser {
				s.log.InfoContext(ctx, "pr merge notify: account subscription cap reached", "user", actor.ID(), "active", userActive, "max", maxPRMergeSubsPerUser)
				return invalid("account already has %d active PR merge subscriptions (maximum %d); cancel stale ones first", userActive, maxPRMergeSubsPerUser)
			}
		}

		if threadSubID > 0 {
			if threadSubSess != actor.Session {
				// Remove any stale non-waiting row for (pr_id, actor.Session) so
				// transferring the active thread watch to actor.Session never
				// collides with UNIQUE(pr_id, session_id).
				if _, err := t.ExecContext(ctx, `DELETE FROM pr_merge_subscriptions WHERE pr_id = ? AND session_id = ? AND id != ?`,
					prID, actor.Session, threadSubID); err != nil {
					return err
				}
			}
			// Strictly advance updated_at on refresh so an older close handler's
			// CAS (updated_at = sub.updatedAt) can never settle a refreshed watch
			// even within the same millisecond (c12232).
			if _, err := t.ExecContext(ctx, `UPDATE pr_merge_subscriptions
				SET session_id = ?, t3_thread_id = ?,
					note = CASE WHEN ? != '' THEN ? ELSE note END,
					state = ?, updated_at = CASE WHEN updated_at >= ? THEN updated_at + 1 ELSE ? END,
					expires_at = ?, fired_at = NULL
				WHERE id = ?`,
				actor.Session, t3Thread, note, note, PRMergeSubWaiting, nowMS, nowMS, expiresMS, threadSubID); err != nil {
				return err
			}
			return t.QueryRowContext(ctx, `SELECT id, note, created_at FROM pr_merge_subscriptions WHERE id = ?`,
				threadSubID).Scan(&subID, &storedNote, &createdMS)
		}

		if _, err := t.ExecContext(ctx, `INSERT INTO pr_merge_subscriptions
			(pr_id, session_id, user_id, t3_thread_id, note, state, created_at, updated_at, expires_at, fired_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)
			ON CONFLICT(pr_id, session_id) DO UPDATE SET
				user_id = excluded.user_id,
				t3_thread_id = excluded.t3_thread_id,
				note = CASE WHEN excluded.note != '' THEN excluded.note ELSE pr_merge_subscriptions.note END,
				state = excluded.state,
				updated_at = CASE WHEN pr_merge_subscriptions.updated_at >= excluded.updated_at THEN pr_merge_subscriptions.updated_at + 1 ELSE excluded.updated_at END,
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
		return terminal(raced, racedLanded), nil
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

// UnsubscribePRMerge cancels the caller's active PR-merge subscription on prID
// (including one registered by an earlier session on the same T3 thread; c11787).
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
	st, err := s.readSessionWakeState(ctx, actor.Session)
	if err != nil {
		return false, err
	}
	if !st.exists {
		return false, notFound("session")
	}
	if st.userID != actor.ID() {
		return false, ErrForbidden
	}
	t3Thread := st.t3Thread
	var cancelled bool
	err = s.write(ctx, actor, func(t *tx) error {
		var res sql.Result
		var err error
		if t3Thread != "" {
			res, err = t.ExecContext(ctx, `UPDATE pr_merge_subscriptions SET state = ?, updated_at = ?
				WHERE pr_id = ? AND user_id = ? AND state = ? AND (session_id = ? OR t3_thread_id = ?)`,
				PRMergeSubCancelled, s.nowMS(), prID, actor.ID(), PRMergeSubWaiting, actor.Session, t3Thread)
		} else {
			res, err = t.ExecContext(ctx, `UPDATE pr_merge_subscriptions SET state = ?, updated_at = ?
				WHERE pr_id = ? AND session_id = ? AND user_id = ? AND state = ?`,
				PRMergeSubCancelled, s.nowMS(), prID, actor.Session, actor.ID(), PRMergeSubWaiting)
		}
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		cancelled = n > 0
		return nil
	})
	return cancelled, err
}

// findLiveSessionForT3Thread returns the newest push-live session owned by
// userID on t3Thread, or (0, nil) if none is currently live. Transient DB read
// errors are returned so callers keep subscriptions waiting for retry (5923.1).
func (s *Service) findLiveSessionForT3Thread(ctx context.Context, userID int64, t3Thread string) (int64, error) {
	return s.findLiveSessionForT3ThreadForIssue(ctx, userID, t3Thread, 0)
}

// findLiveSessionForT3ThreadForIssue resolves the single current head session
// (newest non-ended row by last_seen_at DESC, id DESC) for (userID, t3Thread)
// FIRST, and only returns it if that head session is push-live (not left-alone,
// within t3WakeupAfter) and task-compatible with issueID (issueID <= 0, or head's
// effective issue is NULL or equals issueID). It never falls back past a newer
// busy or left-alone session to an older un-ended row on the same thread
// (WP-2737, Audit 6062.3, Audit 6265.2).
func (s *Service) findLiveSessionForT3ThreadForIssue(ctx context.Context, userID int64, t3Thread string, issueID int64) (int64, error) {
	t3Thread = cleanT3ThreadID(t3Thread)
	if userID <= 0 || t3Thread == "" {
		return 0, nil
	}
	var headID int64
	if err := s.db.R.QueryRowContext(ctx, `SELECT id FROM agent_sessions
		WHERE user_id = ? AND t3_thread_id = ?
		  AND ended_at IS NULL AND state != ?
		ORDER BY last_seen_at DESC, id DESC LIMIT 1`,
		userID, t3Thread, SessionEnded).Scan(&headID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	st, err := s.readSessionWakeState(ctx, headID)
	if err != nil {
		return 0, err
	}
	if !st.pushLive {
		return 0, nil
	}
	if issueID > 0 && st.issueID != 0 && st.issueID != issueID {
		return 0, nil
	}
	return headID, nil
}

// onPRMergeNotify reacts to a pull request merging or closing on the event bus
// and wakes every eligible subscribed session/T3 thread once (WP-2737).
// For T3-bound subscriptions whose original session ended before the thread
// reconnected, the subscription remains waiting (until reconnect or TTL) so a
// reconnect after merge still receives the wakeup (5900.3). One whose session
// is only leave-alone or quiet waits too, for /wp continue or the next sign of
// life.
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
	landed, lerr := s.prWasLanded(ctx, s.db.R, pr.ID)
	if lerr != nil {
		s.log.WarnContext(ctx, "pr merge notify: check landed_at", "pr", pr.ID, "err", lerr)
		return
	}
	effectivelyMerged := pr.State == "merged" || landed
	evMergeSHA, _ := e.Data["merge_sha"].(string)
	mergeSHA := ""
	if effectivelyMerged {
		mergeSHA = s.resolvePRMergeSHA(ctx, pr, evMergeSHA)
	}
	nowMS := s.nowMS()
	type subRow struct {
		id         int64
		sessionID  int64
		userID     int64
		t3ThreadID string
		note       string
		updatedAt  int64
	}
	var lastID int64
	for {
		rows, err := s.db.R.QueryContext(ctx, `SELECT id, session_id, user_id, t3_thread_id, note, updated_at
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
			if serr := rows.Scan(&r.id, &r.sessionID, &r.userID, &r.t3ThreadID, &r.note, &r.updatedAt); serr != nil {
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
		settle := func(sub subRow, nextState, why string) {
			n, err := s.writeRows(ctx, `UPDATE pr_merge_subscriptions SET state = ?, updated_at = ? WHERE id = ? AND state = ? AND updated_at = ?`,
				nextState, nowMS, sub.id, PRMergeSubWaiting, sub.updatedAt)
			if err != nil {
				s.log.WarnContext(ctx, "pr merge notify: settle ineligible subscription", "pr", pr.ID, "subscription", sub.id, "session", sub.sessionID, "err", err)
			} else if n > 0 {
				s.log.InfoContext(ctx, "pr merge notify: skipped ineligible subscription", "pr", pr.ID, "subscription", sub.id, "session", sub.sessionID, "state", nextState, "why", why)
			}
		}
		for _, sub := range subs {
			lastID = sub.id

			// 1. Verify subscriber account & PR read authority first (leave
			// waiting on transient DB faults; cancel only on definitive denial).
			u, uerr := s.userByID(ctx, s.db.R, sub.userID)
			if uerr != nil {
				if !errors.Is(uerr, ErrNotFound) && !errors.Is(uerr, sql.ErrNoRows) {
					s.log.WarnContext(ctx, "pr merge notify: read subscriber user (leaving waiting for retry)", "pr", pr.ID, "subscription", sub.id, "user", sub.userID, "err", uerr)
					continue
				}
				settle(sub, PRMergeSubCancelled, "subscriber not found")
				continue
			}
			if u == nil || u.Disabled {
				settle(sub, PRMergeSubCancelled, "subscriber disabled")
				continue
			}
			if _, aerr := s.prAuthority(ctx, &Actor{User: u}, pr, RoleViewer); aerr != nil {
				if !errors.Is(aerr, ErrForbidden) && !errors.Is(aerr, ErrUnauthorized) && !errors.Is(aerr, ErrNotFound) {
					s.log.WarnContext(ctx, "pr merge notify: check subscriber authority (leaving waiting for retry)", "pr", pr.ID, "subscription", sub.id, "user", sub.userID, "err", aerr)
					continue
				}
				settle(sub, PRMergeSubCancelled, "subscriber unauthorized")
				continue
			}

			// 2. Resolve delivery session (leave waiting on transient DB faults,
			// while the session is leave-alone or quiet, and while a T3 thread
			// has no live session). For an ended non-T3 session, deliver to a
			// live worktree successor if one already exists, park the pr_merge:
			// wakeup on the ended session while a worktree restart can still
			// inherit it via moveOrphanMessages (within orphanMessageAge; Audit
			// 6036.2), and expire only once no restart can inherit it.
			st, lerr := s.readSessionWakeState(ctx, sub.sessionID)
			if lerr != nil {
				s.log.WarnContext(ctx, "pr merge notify: read session wake state (leaving waiting for retry)", "pr", pr.ID, "subscription", sub.id, "session", sub.sessionID, "err", lerr)
				continue
			}
			// The person turned Waypoint off in a session that is still open:
			// don't reach its thread by way of another session either.
			if st.leftAlone && !st.ended {
				continue
			}
			t3Thread := cmp(cleanT3ThreadID(sub.t3ThreadID), st.t3Thread)
			var targetSessionID int64
			parkedEnded := false
			if st.pushLive {
				targetSessionID = sub.sessionID
			} else if t3Thread != "" {
				succ, serr := s.findLiveSessionForT3Thread(ctx, sub.userID, t3Thread)
				if serr != nil {
					s.log.WarnContext(ctx, "pr merge notify: lookup T3 successor (leaving waiting for retry)", "pr", pr.ID, "subscription", sub.id, "session", sub.sessionID, "err", serr)
					continue
				}
				if succ == 0 {
					s.log.DebugContext(ctx, "pr merge notify: T3 thread offline; leaving waiting for reconnect", "pr", pr.ID, "subscription", sub.id, "t3_thread", t3Thread)
					continue
				}
				targetSessionID = succ
			} else if !st.ended {
				continue
			} else {
				succ, serr := s.findLiveWorktreeSuccessor(ctx, sub.sessionID, st, st.issueID)
				if serr != nil {
					s.log.WarnContext(ctx, "pr merge notify: lookup worktree successor (leaving waiting for retry)", "pr", pr.ID, "subscription", sub.id, "session", sub.sessionID, "err", serr)
					continue
				}
				if succ > 0 {
					targetSessionID = succ
				} else if st.worktreeRestartable(nowMS) {
					targetSessionID = sub.sessionID
					parkedEnded = true
				} else {
					settle(sub, PRMergeSubExpired, "session ended")
					continue
				}
			}

			stepKey := fmt.Sprintf("pr_merge:%d:%d:%s:%d", pr.ID, sub.id, pr.State, sub.updatedAt)
			body := prMergeNotifyText(pr, landed, mergeSHA, sub.note)
			queued := false
			err := s.write(ctx, SystemActor(), func(t *tx) error {
				// Re-check current PR terminal state and subscription generation
				// inside the transaction so a delayed close handler cannot settle
				// a watch refreshed after the PR reopened (c12232).
				var curPRState string
				if err := t.QueryRowContext(ctx, `SELECT state FROM pull_requests WHERE id = ?`, pr.ID).Scan(&curPRState); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						return nil
					}
					return err
				}
				if curPRState != pr.State {
					return nil
				}
				res, err := t.ExecContext(ctx, `UPDATE pr_merge_subscriptions SET state = ?, fired_at = ?, updated_at = ?
					WHERE id = ? AND state = ? AND updated_at = ?`,
					PRMergeSubNotified, nowMS, nowMS, sub.id, PRMergeSubWaiting, sub.updatedAt)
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
				if parkedEnded {
					s.log.InfoContext(ctx, "pr merge notify: parked wakeup on ended session for worktree restart", "pr", pr.ID, "subscription", sub.id, "session", targetSessionID, "pr_state", pr.State)
					s.rehomeThreadWakeups(ctx)
				} else {
					s.log.InfoContext(ctx, "pr merge notify: queued wakeup", "pr", pr.ID, "subscription", sub.id, "session", targetSessionID, "pr_state", pr.State)
					s.stopWaits.wake(targetSessionID)
					s.postToSession(ctx, targetSessionID, true)
				}
			}
		}
		if len(subs) < prMergeNotifyBatchMax {
			return
		}
	}
}

func prMergeNotifyText(pr *PullRequest, landed bool, mergeSHA, note string) string {
	title := strings.TrimSpace(pr.Title)
	titlePart := ""
	if title != "" {
		// Forge PR titles are untrusted outside text (c11780).
		titlePart = fmt.Sprintf(" (%s)", promptPRTitle(title))
	}
	basePart := ""
	if pr.BaseRef != "" {
		basePart = " into " + pr.BaseRef
	}
	var msg string
	switch {
	case pr.State == "merged":
		shaPart := ""
		if sha := strings.TrimSpace(mergeSHA); sha != "" {
			shaPart = " at " + short(sha)
		}
		msg = fmt.Sprintf("Pull request %s#%d%s merged%s%s: %s", pr.Repo, pr.Number, titlePart, basePart, shaPart, pr.URL)
	case landed:
		// landPR closed the PR on the forge after verifying its commits already
		// landed on base (c11781): never report it as "closed without merging".
		shaPart := ""
		if sha := strings.TrimSpace(mergeSHA); sha != "" {
			shaPart = " at " + short(sha)
		}
		msg = fmt.Sprintf("Pull request %s#%d%s landed%s%s (closed on forge): %s", pr.Repo, pr.Number, titlePart, basePart, shaPart, pr.URL)
	default:
		msg = fmt.Sprintf("Pull request %s#%d%s closed without merging: %s", pr.Repo, pr.Number, titlePart, pr.URL)
	}
	if note = strings.TrimSpace(note); note != "" {
		msg += "\nNote: " + note
	}
	return msg
}

// mergeWatchTransfer holds a waiting pr_merge_subscriptions row being moved
// from an ended/cleared session to its replacement.
type mergeWatchTransfer struct {
	id            int64
	prID          int64
	expiresAt     int64
	fromSessionID int64
}

// transferPRMergeWatches moves waiting PR-merge watches to toSessionID after
// re-checking expiry and subscriber read authority (threadWakeupCurrent),
// cancelling unauthorized or duplicate watches rather than carrying them over
// blindly (Audit 6036.3). When fromSessionID is set, updates require the watch
// to still sit on fromSessionID so concurrent sweeps cannot overwrite a hook
// handoff (Audit 6051.4). Shared by carryOverClear, moveOrphanMergeWatches,
// and rehomeWorktreeMergeWatches.
func (s *Service) transferPRMergeWatches(ctx context.Context, t *tx, userID, toSessionID int64, subs []mergeWatchTransfer) error {
	nowMS := s.nowMS()
	for _, sub := range subs {
		var curSession int64
		var curState string
		if err := t.QueryRowContext(ctx, `SELECT session_id, state FROM pr_merge_subscriptions WHERE id = ?`, sub.id).Scan(&curSession, &curState); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return err
		}
		if curState != PRMergeSubWaiting || (sub.fromSessionID > 0 && curSession != sub.fromSessionID) {
			continue
		}
		if sub.expiresAt <= nowMS {
			if _, err := t.ExecContext(ctx, `UPDATE pr_merge_subscriptions SET state = ?, updated_at = ? WHERE id = ? AND session_id = ? AND state = ?`,
				PRMergeSubExpired, nowMS, sub.id, curSession, PRMergeSubWaiting); err != nil {
				return err
			}
			continue
		}
		current, _, err := s.threadWakeupCurrent(ctx, userID, fmt.Sprintf("pr_merge:%d", sub.prID))
		if err != nil {
			// Fail closed without failing the hook: leave waiting on the old session.
			s.log.WarnContext(ctx, "merge watch handoff: check it still applies", "subscription", sub.id, "pr", sub.prID, "err", err)
			continue
		}
		if !current {
			if _, err := t.ExecContext(ctx, `UPDATE pr_merge_subscriptions SET state = ?, updated_at = ? WHERE id = ? AND session_id = ? AND state = ?`,
				PRMergeSubCancelled, nowMS, sub.id, curSession, PRMergeSubWaiting); err != nil {
				return err
			}
			s.log.InfoContext(ctx, "merge watch handoff: cancelled stale or unauthorized watch", "subscription", sub.id, "pr", sub.prID, "to_session", toSessionID)
			continue
		}
		var existingID, existingExp int64
		var existingState string
		err = t.QueryRowContext(ctx, `SELECT id, state, expires_at FROM pr_merge_subscriptions WHERE pr_id = ? AND session_id = ?`, sub.prID, toSessionID).
			Scan(&existingID, &existingState, &existingExp)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && existingID != sub.id {
			if existingState == PRMergeSubWaiting && existingExp > nowMS {
				// Destination already has a live watch on this PR: retire the duplicate.
				if _, err := t.ExecContext(ctx, `UPDATE pr_merge_subscriptions SET state = ?, updated_at = ? WHERE id = ? AND session_id = ? AND state = ?`,
					PRMergeSubCancelled, nowMS, sub.id, curSession, PRMergeSubWaiting); err != nil {
					return err
				}
				continue
			}
			if _, err := t.ExecContext(ctx, `DELETE FROM pr_merge_subscriptions WHERE id = ?`, existingID); err != nil {
				return err
			}
		}
		if _, err := t.ExecContext(ctx, `UPDATE pr_merge_subscriptions SET session_id = ?, updated_at = ? WHERE id = ? AND session_id = ? AND state = ?`,
			toSessionID, nowMS, sub.id, curSession, PRMergeSubWaiting); err != nil {
			return err
		}
	}
	return nil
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

// retryPendingPRMergeSubscriptions sweeps actionable waiting subscriptions
// whose target PR is already merged or closed (e.g. after a transient notify
// error, crash, or T3 thread reconnect after merge) so missed deliveries
// self-heal on repostQueuedNews and CheckArmedHeads (Audit 5885.2, 5900.3).
// Offline T3 threads waiting to reconnect are skipped in SQL so they never
// starve other PRs' reconciliation budget.
func (s *Service) retryPendingPRMergeSubscriptions(ctx context.Context) {
	nowMS := s.nowMS()
	t3Cutoff := nowMS - t3WakeupAfter.Milliseconds()
	endedCutoff := nowMS - sessionEndedAfter.Milliseconds()
	rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT pr.id, pr.state
		FROM pr_merge_subscriptions ms
		JOIN pull_requests pr ON pr.id = ms.pr_id
		WHERE ms.state = ? AND ms.expires_at > ? AND pr.state IN ('merged', 'closed')
		  AND (
			(ms.t3_thread_id = '' AND EXISTS (
				SELECT 1 FROM agent_sessions x WHERE x.id = ms.session_id
				  AND (x.ended_at IS NOT NULL OR x.state = ? OR (x.left_alone_at IS NULL AND x.last_seen_at > ?))
			))
			OR (ms.t3_thread_id != '' AND EXISTS (
				SELECT 1 FROM agent_sessions x
				WHERE x.user_id = ms.user_id AND x.t3_thread_id = ms.t3_thread_id
				  AND x.ended_at IS NULL AND x.state != ? AND x.left_alone_at IS NULL AND x.last_seen_at > ?
				  AND `+isCurrentT3ThreadHeadXSQL+`
			) AND NOT EXISTS (
				SELECT 1 FROM agent_sessions x WHERE x.id = ms.session_id
				  AND x.left_alone_at IS NOT NULL AND x.ended_at IS NULL AND x.state != ?
			))
			OR EXISTS (SELECT 1 FROM users u WHERE u.id = ms.user_id AND u.disabled = 1)
		  )
		ORDER BY pr.id ASC LIMIT ?`, PRMergeSubWaiting, nowMS, SessionEnded, endedCutoff, SessionEnded, t3Cutoff, SessionEnded, prMergeReconcileMax)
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

// CheckArmedHeads reads armed and merge-subscribed open pull requests that
// nothing has refreshed for ten minutes from the forge: a missed push or merge
// webhook would otherwise leave one stale for hours (WP-163, WP-2737). Armed
// ones go oldest first. Merge-subscribed ones advance an ID cursor so repeated
// forge errors on some cannot starve later ones (c12233).
func (s *Service) CheckArmedHeads(ctx context.Context) {
	s.expirePRMergeSubscriptions(ctx)
	nowMS := s.nowMS()
	cutoff := nowMS - armedReconcileEvery.Milliseconds()
	seen := map[int64]bool{}
	rows, err := s.db.R.QueryContext(ctx, `SELECT id FROM pull_requests WHERE state = 'open' AND armed_at IS NOT NULL AND updated_at < ?
		ORDER BY updated_at LIMIT ?`, cutoff, armedReconcileMax)
	if err != nil {
		s.log.WarnContext(ctx, "check armed heads: query", "err", err)
	} else {
		var ids []int64
		for rows.Next() {
			var id int64
			if rows.Scan(&id) == nil {
				ids = append(ids, id)
			}
		}
		rows.Close()
		for _, id := range ids {
			if ctx.Err() != nil {
				return
			}
			seen[id] = true
			if pr, err := s.prByID(ctx, s.db.R, id); err == nil {
				s.prWaitRead(ctx, pr, true)
			}
		}
	}
	s.reconcilePRBucket(ctx, &s.prMergeReconcileAfterID, prMergeReconcileMax, seen, `SELECT id FROM pull_requests
		WHERE state IN ('open', 'draft')
		  AND EXISTS (SELECT 1 FROM pr_merge_subscriptions ms WHERE ms.pr_id = pull_requests.id AND ms.state = ? AND ms.expires_at > ?)
		  AND updated_at < ? AND id > ?
		ORDER BY id ASC LIMIT ?`, PRMergeSubWaiting, nowMS, cutoff)
	s.retryPendingPRMergeSubscriptions(ctx)
}
