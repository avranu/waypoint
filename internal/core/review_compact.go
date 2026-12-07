package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"
)

// reviewCompactSource is the source of that job; its source id is the round.
const reviewCompactSource = "review_compact"

// reviewCompactWait is how long a typed compaction may go without its
// SessionStart before a review stops waiting for it.
const reviewCompactWait = 10 * time.Minute

// reviewCompactRetry is the backoff after a transient held or failed review
// compaction job before retrying while the audit is still waiting (WP-1183).
const reviewCompactRetry = 2 * time.Minute

// reviewCompactMaxTries caps retries per review round so a permanently
// stuck session doesn't enqueue unbounded compaction jobs.
const reviewCompactMaxTries = 5

// reviewCompactPermanentHeld reports held reasons that cannot succeed on retry.
func reviewCompactPermanentHeld(held string) bool {
	return strings.Contains(held, "doesn't run inside tmux") || strings.Contains(held, "names no tmux pane")
}

// compactForReview queues the round's compaction when the session's context is
// large enough for compaction to pay (WP-1183). Small sessions skip compaction
// and leave warm_state clear so KeepCachesWarm can ping them if the audit runs
// long enough to near cache expiry. Transient held or failed attempts retry
// after reviewCompactRetry up to reviewCompactMaxTries so large sessions
// waiting on a long audit don't sit uncompacted.
func (s *Service) compactForReview(ctx context.Context, st *stepRow, x *AgentSession, user *User, review *roundRow) {
	if x.CLI != "claude" {
		return
	}
	model := x.Model
	if model == "" {
		model = s.sessionWarmModel(ctx, st.userID, x.Machine, x.CLIID)
	}
	if x.ContextTokens > 0 && x.ContextTokens < s.reviewCompactThreshold(ctx, st.userID, model) {
		return
	}
	now := s.nowMS()
	rows, err := s.db.R.QueryContext(ctx, `SELECT state, coalesce(result, ''), created_at, coalesce(finished_at, created_at)
		FROM runner_jobs WHERE source = ? AND source_id = ? AND state != 'cancelled' ORDER BY id DESC`, reviewCompactSource, review.id)
	if err != nil {
		return
	}
	type priorJob struct {
		state      string
		result     string
		createdAt  int64
		finishedAt int64
	}
	var prior []priorJob
	for rows.Next() {
		var j priorJob
		if err := rows.Scan(&j.state, &j.result, &j.createdAt, &j.finishedAt); err != nil {
			_ = rows.Close()
			return
		}
		prior = append(prior, j)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return
	}
	for _, j := range prior {
		if j.state == "queued" || j.state == "running" {
			return
		}
	}
	if len(prior) > 0 {
		last := prior[0]
		if last.state == "done" {
			var r struct {
				Delivered *bool  `json:"delivered"`
				Held      string `json:"held"`
			}
			_ = json.Unmarshal([]byte(last.result), &r)
			if r.Delivered == nil || *r.Delivered {
				var curWarm string
				var curWarmAt sql.NullInt64
				if err := s.db.R.QueryRowContext(ctx, `SELECT warm_state, warm_at FROM agent_sessions WHERE id = ?`, x.ID).Scan(&curWarm, &curWarmAt); err != nil {
					s.log.WarnContext(ctx, "review compaction: read warm state", "session", x.ID, "err", err)
					return
				}
				// If warm_state moved off warmReview (e.g. compaction finished
				// and a person or news took a turn) or warm_at already stamped
				// this compaction, do not re-compact on every tick (WP-1183).
				if curWarm != warmReview || (curWarmAt.Valid && curWarmAt.Int64 >= last.createdAt) {
					return
				}
				if now-last.finishedAt < reviewCompactWait.Milliseconds() {
					return
				}
				if len(prior) >= reviewCompactMaxTries {
					return
				}
				// The previous /compact was typed over reviewCompactWait ago
				// and never produced a SessionStart(compact); clear stale
				// warmReview so we can retry (or let KeepCachesWarm act).
				if _, err := s.db.W.ExecContext(ctx, `UPDATE agent_sessions SET warm_state = '' WHERE id = ? AND warm_state = ? AND coalesce(warm_at, 0) < ?`,
					x.ID, warmReview, last.createdAt); err != nil {
					s.log.WarnContext(ctx, "review compaction: clear stale warm_state", "session", x.ID, "err", err)
					return
				}
			} else {
				if reviewCompactPermanentHeld(r.Held) {
					return
				}
				if now-last.finishedAt < reviewCompactRetry.Milliseconds() {
					return
				}
			}
		} else if now-last.finishedAt < reviewCompactRetry.Milliseconds() {
			return
		}
		if len(prior) >= reviewCompactMaxTries {
			return
		}
	}
	res, err := s.db.W.ExecContext(ctx, `UPDATE agent_sessions SET warm_state = ? WHERE id = ? AND warm_state NOT IN (?, ?, ?, ?)`, warmReview, x.ID, warmInPing, warmCompacting, warmCompacted, warmReview)
	if err != nil {
		s.log.WarnContext(ctx, "review compaction: mark the session", "session", x.ID, "err", err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return
	}
	raw, _ := json.Marshal(MessageJob{CLIID: x.CLIID, Compact: true})
	if _, err := enqueueRunnerJob(ctx, s, &Actor{User: user}, RunnerJobInput{Kind: JobMessage, OwnerID: st.userID, Label: x.Machine, Input: raw,
		Source: reviewCompactSource, SourceID: review.id}); err != nil {
		s.unwarmReview(ctx, x.ID)
		s.log.Info("review compaction: queue it", "session", x.ID, "err", err)
	}
}

// compactedForReview: the round's compaction ran and the session has done
// nothing since. Its SessionStart stamped warm_at; any turn since cleared the
// warm state.
func (s *Service) compactedForReview(ctx context.Context, sessionID, reviewID int64) bool {
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM runner_jobs j JOIN agent_sessions a ON a.id = ?
		WHERE j.source = ? AND j.source_id = ? AND j.state = 'done' AND a.warm_state = ? AND a.warm_at >= j.created_at`,
		sessionID, reviewCompactSource, reviewID, warmReview).Scan(&n)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read compacted for review", "reviewID", reviewID, "err", err)
		}
		return false
	}
	return n > 0
}

// compactingForReview: the round's compaction was typed and the session hasn't
// said it finished. Its job is done within seconds, the compaction takes
// minutes, and a review started in between finds the screen busy and takes the
// warm state that the compaction's SessionStart needs. A compaction that never
// reports stops counting after reviewCompactWait, and the round's job compacts.
func (s *Service) compactingForReview(ctx context.Context, sessionID, reviewID, now int64) bool {
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM runner_jobs j JOIN agent_sessions a ON a.id = ?
		WHERE j.source = ? AND j.source_id = ? AND j.state = 'done' AND a.warm_state = ? AND coalesce(a.warm_at, 0) < j.created_at AND j.finished_at >= ?`,
		sessionID, reviewCompactSource, reviewID, warmReview, now-reviewCompactWait.Milliseconds()).Scan(&n)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read compacting for review", "session", sessionID, "review", reviewID, "err", err)
		}
		return false
	}
	return n > 0
}

// dropReviewCompact cancels the round's compaction if no runner took it yet:
// the round has moved on without it. The session's warm state is the caller's
// to settle, whether or not there was a job to cancel: the round's job needs
// it kept, and a review that won't run releases it with unwarmReview.
func (s *Service) dropReviewCompact(ctx context.Context, user *User, reviewID int64) {
	var id int64
	err := s.db.R.QueryRowContext(ctx, `SELECT id FROM runner_jobs WHERE source = ? AND source_id = ? AND state = 'queued'`, reviewCompactSource, reviewID).Scan(&id)
	if err != nil {
		return
	}
	if _, err := s.cancelRunnerJob(ctx, &Actor{User: user}, id, "the adversarial review has moved on"); err != nil {
		s.log.Info("review compaction: cancel it", "job", id, "err", err)
	}
}

// stopReviewCompact: the step stopped while its round waited, so nothing
// will type the review. The compaction doesn't go on into a session that's
// no longer autopilot's, and the cache is the cache warmer's again.
func (s *Service) stopReviewCompact(ctx context.Context, t *tx, sessionID, reviewID int64) error {
	if reviewID == 0 {
		return nil
	}
	var job int64
	err := t.QueryRowContext(ctx, `SELECT id FROM runner_jobs WHERE source = ? AND source_id = ? AND state = 'queued'`, reviewCompactSource, reviewID).Scan(&job)
	if err == nil {
		if err := t.finishRunnerJob(ctx, job, "cancelled", nil, nil, "the session's autopilot step stopped"); err != nil {
			return err
		}
	} else if err != sql.ErrNoRows {
		return err
	}
	_, err = t.ExecContext(ctx, `UPDATE agent_sessions SET warm_state = '' WHERE id = ? AND warm_state = ?`, sessionID, warmReview)
	return err
}

// reviewCompactFinished: a compaction that didn't happen leaves the session
// to the cache warmer until the round's job needs it, so its cache doesn't
// go cold unwatched while Grok audits. A cancelled one was already dealt with.
func (s *Service) reviewCompactFinished(ctx context.Context, e *Event) {
	if src, _ := e.Data["source"].(string); src != reviewCompactSource || e.Data["state"] == "cancelled" {
		return
	}
	review := dataInt(e, "source_id")
	if e.Data["state"] == "done" {
		var result sql.NullString
		_ = s.db.R.QueryRowContext(ctx, `SELECT result FROM runner_jobs WHERE id = ?`, dataInt(e, "job")).Scan(&result)
		var r struct {
			Delivered *bool `json:"delivered"`
		}
		_ = json.Unmarshal([]byte(result.String), &r)
		if r.Delivered == nil || *r.Delivered {
			return
		}
	}
	if _, err := s.db.W.ExecContext(ctx, `UPDATE agent_sessions SET warm_state = '' WHERE warm_state = ?
		AND id = (SELECT session_id FROM work_log WHERE id = ?)
		AND NOT EXISTS (SELECT 1 FROM autopilot_steps WHERE review_id = ? AND state = ?)`, warmReview, review, review, StepStarting); err != nil {
		s.log.WarnContext(ctx, "review compaction: release the round's session", "review", review, "err", err)
	}
}
