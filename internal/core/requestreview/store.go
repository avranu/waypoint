package requestreview

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

const reviewCols = `request_id, status, verdict, summary, findings, suggested_alternative, model, same_family, truncated, error, attempts, created_at, started_at, finished_at, updated_at`

// Store manages persistence for request_reviews.
type Store struct {
	k *kernel.Kernel
}

// NewStore creates a Store backed by kernel k.
func NewStore(k *kernel.Kernel) *Store {
	return &Store{k: k}
}

// ByRequestIDs batch-loads reviews keyed by request_id.
func (s *Store) ByRequestIDs(ctx context.Context, ids []int64) (map[int64]*Review, error) {
	out := make(map[int64]*Review, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	// #nosec G202 -- only ? placeholders are joined in
	q := `SELECT ` + reviewCols + ` FROM request_reviews WHERE request_id IN (` + kernel.Placeholders(len(ids)) + `)`
	rows, err := s.k.DB.R.QueryContext(ctx, q, kernel.Int64Args(ids)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		id, rev, findingsErr, err := scanReview(rows)
		if err != nil {
			return nil, err
		}
		if findingsErr != nil {
			s.k.Log.WarnContext(ctx, "request review: corrupt findings json; returning review without findings", "request", id, "err", findingsErr)
		}
		out[id] = rev
	}
	return out, rows.Err()
}

func scanReview(sc interface{ Scan(...any) error }) (int64, *Review, error, error) {
	var id int64
	var rev Review
	var findingsRaw string
	var sameFam, trunc int
	var created, updated int64
	var started, finished sql.NullInt64
	if err := sc.Scan(
		&id, &rev.Status, &rev.Verdict, &rev.Summary, &findingsRaw,
		&rev.SuggestedAlternative, &rev.Model, &sameFam, &trunc, &rev.Error, &rev.Attempts,
		&created, &started, &finished, &updated,
	); err != nil {
		return 0, nil, nil, err
	}
	var findingsErr error
	if findingsRaw != "" && findingsRaw != "[]" {
		if err := json.Unmarshal([]byte(findingsRaw), &rev.Findings); err != nil {
			findingsErr = fmt.Errorf("decode request_reviews.findings for request %d: %w", id, err)
			rev.Findings = nil
		}
	}
	rev.SameFamily = sameFam != 0
	rev.Truncated = trunc != 0
	rev.CreatedAt = kernel.MillisToTime(created)
	rev.StartedAt = kernel.PtrTime(started)
	rev.FinishedAt = kernel.PtrTime(finished)
	rev.UpdatedAt = kernel.MillisToTime(updated)
	return id, &rev, findingsErr, nil
}

// Enqueue records a pending review row if none exists (or resets an existing
// non-running row to pending when force is true). When force is true, any prior
// completed verdict/findings are preserved until a replacement review finishes
// so a failed re-run never erases an existing assessment (audit #4907.10).
func (s *Store) Enqueue(ctx context.Context, requestID int64, force bool) (bool, error) {
	now := s.k.NowMS()
	var changed bool
	err := s.k.Write(ctx, kernel.SystemActor(), func(t *kernel.Tx) error {
		if force {
			res, err := t.ExecContext(ctx, `INSERT INTO request_reviews(request_id, status, created_at, updated_at)
				VALUES (?, ?, ?, ?)
				ON CONFLICT(request_id) DO UPDATE SET
					status = excluded.status,
					error = '',
					started_at = NULL,
					updated_at = excluded.updated_at
				WHERE status != ?`, requestID, StatusPending, now, now, StatusRunning)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			changed = n > 0
			return nil
		}
		res, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO request_reviews(request_id, status, created_at, updated_at)
			VALUES (?, ?, ?, ?)`, requestID, StatusPending, now, now)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		changed = n > 0
		return nil
	})
	return changed, err
}

// MarkRunning transitions a review to running and increments its attempt count,
// returning true only if the request is still open and the review is not
// already running or done.
func (s *Store) MarkRunning(ctx context.Context, requestID int64) (bool, error) {
	now := s.k.NowMS()
	var ok bool
	err := s.k.Write(ctx, kernel.SystemActor(), func(t *kernel.Tx) error {
		var state string
		if err := t.QueryRowContext(ctx, `SELECT state FROM requests WHERE id = ?`, requestID).Scan(&state); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if state != "open" {
			_, err := t.ExecContext(ctx, `UPDATE request_reviews
				SET status = ?, error = ?, finished_at = ?, updated_at = ?
				WHERE request_id = ? AND status IN (?, ?)`,
				StatusSkipped, "request already "+state, now, now, requestID, StatusPending, StatusRunning)
			return err
		}
		res, err := t.ExecContext(ctx, `INSERT INTO request_reviews(request_id, status, attempts, created_at, started_at, updated_at)
			VALUES (?, ?, 1, ?, ?, ?)
			ON CONFLICT(request_id) DO UPDATE SET
				status = excluded.status,
				attempts = request_reviews.attempts + 1,
				error = '',
				started_at = excluded.started_at,
				updated_at = excluded.updated_at
			WHERE request_reviews.status IN (?, ?, ?)`,
			requestID, StatusRunning, now, now, now, StatusPending, StatusError, StatusSkipped)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		ok = n > 0
		return nil
	})
	return ok, err
}

// RequeueWait reverts a running review back to pending without counting the
// attempt against maxAttempts when the gateway is temporarily parked on quota
// or busy (aiWaitError; audit #4907.2).
func (s *Store) RequeueWait(ctx context.Context, requestID int64) error {
	now := s.k.NowMS()
	return s.k.Write(ctx, kernel.SystemActor(), func(t *kernel.Tx) error {
		_, err := t.ExecContext(ctx, `UPDATE request_reviews
			SET status = ?, attempts = CASE WHEN attempts > 0 THEN attempts - 1 ELSE 0 END,
				started_at = NULL, updated_at = ?
			WHERE request_id = ? AND status = ?`,
			StatusPending, now, requestID, StatusRunning)
		return err
	})
}

// Complete persists a finished review only if the request is still open. If the
// request was decided, withdrawn, or expired while the LLM call was in flight,
// the review is marked skipped instead and saved=false is returned.
func (s *Store) Complete(ctx context.Context, requestID int64, rev *Review) (saved bool, err error) {
	now := s.k.NowMS()
	findingsJSON, err := json.Marshal(rev.Findings)
	if err != nil {
		return false, err
	}
	if len(rev.Findings) == 0 {
		findingsJSON = []byte("[]")
	}
	sameFam, trunc := 0, 0
	if rev.SameFamily {
		sameFam = 1
	}
	if rev.Truncated {
		trunc = 1
	}
	err = s.k.Write(ctx, kernel.SystemActor(), func(t *kernel.Tx) error {
		var state string
		if err := t.QueryRowContext(ctx, `SELECT state FROM requests WHERE id = ?`, requestID).Scan(&state); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if state != "open" {
			_, err := t.ExecContext(ctx, `UPDATE request_reviews
				SET status = ?, error = ?, finished_at = ?, updated_at = ?
				WHERE request_id = ? AND status IN (?, ?)`,
				StatusSkipped, "request already "+state, now, now, requestID, StatusPending, StatusRunning)
			return err
		}
		res, err := t.ExecContext(ctx, `UPDATE request_reviews
			SET status = ?, verdict = ?, summary = ?, findings = ?, suggested_alternative = ?,
				model = ?, same_family = ?, truncated = ?, error = '', finished_at = ?, updated_at = ?
			WHERE request_id = ?`,
			StatusDone, rev.Verdict, rev.Summary, string(findingsJSON), rev.SuggestedAlternative,
			rev.Model, sameFam, trunc, now, now, requestID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		saved = n > 0
		if saved {
			var attempts int
			if qerr := t.QueryRowContext(ctx, `SELECT attempts FROM request_reviews WHERE request_id = ?`, requestID).Scan(&attempts); qerr != nil {
				return qerr
			}
			rev.Attempts = attempts
		}
		return nil
	})
	return saved, err
}

// MarkSkipped marks a review as skipped with a concise reason (e.g., request
// settled before start, brief non-substantive question, or no gateway configured).
func (s *Store) MarkSkipped(ctx context.Context, requestID int64, reason string) error {
	now := s.k.NowMS()
	reason = kernel.Excerpt(strings.TrimSpace(reason), 240)
	return s.k.Write(ctx, kernel.SystemActor(), func(t *kernel.Tx) error {
		_, err := t.ExecContext(ctx, `INSERT INTO request_reviews(request_id, status, error, created_at, finished_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(request_id) DO UPDATE SET
				status = excluded.status,
				error = excluded.error,
				finished_at = excluded.finished_at,
				updated_at = excluded.updated_at
			WHERE request_reviews.status != ?`,
			requestID, StatusSkipped, reason, now, now, now, StatusDone)
		return err
	})
}

// MarkError records a non-blocking failure on a review so the human sees
// graceful degradation without blocking approval/action. Any prior completed
// verdict/findings are kept intact if this was a failed re-run. If the request
// settled in the meantime, it marks skipped instead.
func (s *Store) MarkError(ctx context.Context, requestID int64, msg string) (recorded bool, attempts int, err error) {
	now := s.k.NowMS()
	msg = kernel.Excerpt(strings.TrimSpace(msg), 240)
	err = s.k.Write(ctx, kernel.SystemActor(), func(t *kernel.Tx) error {
		var state string
		if err := t.QueryRowContext(ctx, `SELECT state FROM requests WHERE id = ?`, requestID).Scan(&state); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if state != "open" {
			_, err := t.ExecContext(ctx, `UPDATE request_reviews
				SET status = ?, error = ?, finished_at = ?, updated_at = ?
				WHERE request_id = ? AND status IN (?, ?)`,
				StatusSkipped, "request already "+state, now, now, requestID, StatusPending, StatusRunning)
			return err
		}
		res, err := t.ExecContext(ctx, `UPDATE request_reviews
			SET status = ?, error = ?, updated_at = ?
			WHERE request_id = ? AND status IN (?, ?)`,
			StatusError, msg, now, requestID, StatusPending, StatusRunning)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		recorded = n > 0
		if recorded {
			_ = t.QueryRowContext(ctx, `SELECT attempts FROM request_reviews WHERE request_id = ?`, requestID).Scan(&attempts)
		}
		return nil
	})
	return recorded, attempts, err
}

// SkipIfSettled marks any pending or running review for requestID as skipped
// when the request has already been decided, withdrawn, or expired.
func (s *Store) SkipIfSettled(ctx context.Context, requestID int64, state string) (bool, error) {
	if state == "" || state == "open" {
		return false, nil
	}
	now := s.k.NowMS()
	var changed bool
	err := s.k.Write(ctx, kernel.SystemActor(), func(t *kernel.Tx) error {
		res, err := t.ExecContext(ctx, `UPDATE request_reviews
			SET status = ?, error = ?, finished_at = ?, updated_at = ?
			WHERE request_id = ? AND status IN (?, ?)`,
			StatusSkipped, "request already "+state, now, now, requestID, StatusPending, StatusRunning)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		changed = n > 0
		return nil
	})
	return changed, err
}

// PendingSweepIDs returns open request IDs whose reviews need to be run or
// recovered:
//   - open requests with no request_reviews row yet (e.g., filed before deploy
//     or while no gateway was configured; audit #4907.6)
//   - status='pending'
//   - status='running' whose updated_at is older than staleAfter (server restart recovery)
//   - status='error' with attempts < maxAttempts and updated_at older than retryAfter
//   - status='skipped' because a previously settled request was reopened
//
// Ordered oldest first, bounded by limit.
func (s *Store) PendingSweepIDs(ctx context.Context, staleAfter, retryAfter time.Duration, maxAttempts, limit int) ([]int64, error) {
	if limit <= 0 {
		limit = 20
	}
	now := s.k.NowMS()
	staleCutoff := now - staleAfter.Milliseconds()
	retryCutoff := now - retryAfter.Milliseconds()

	// Reclaim stale running rows on restart before selecting.
	if err := s.k.Write(ctx, kernel.SystemActor(), func(t *kernel.Tx) error {
		_, err := t.ExecContext(ctx, `UPDATE request_reviews
			SET status = ?, updated_at = ?
			WHERE status = ? AND updated_at <= ?
				AND request_id IN (SELECT id FROM requests WHERE state = 'open')`,
			StatusPending, now, StatusRunning, staleCutoff)
		return err
	}); err != nil {
		return nil, err
	}

	// Also skip pending/running reviews whose requests have already settled.
	if err := s.k.Write(ctx, kernel.SystemActor(), func(t *kernel.Tx) error {
		_, err := t.ExecContext(ctx, `UPDATE request_reviews
			SET status = ?, error = 'request no longer open', finished_at = ?, updated_at = ?
			WHERE status IN (?, ?)
				AND request_id IN (SELECT id FROM requests WHERE state != 'open')`,
			StatusSkipped, now, now, StatusPending, StatusRunning)
		return err
	}); err != nil {
		return nil, err
	}

	rows, err := s.k.DB.R.QueryContext(ctx, `SELECT r.id
		FROM requests r
		LEFT JOIN request_reviews rr ON rr.request_id = r.id
		WHERE r.state = 'open'
			AND (
				rr.request_id IS NULL
				OR rr.status = ?
				OR (rr.status = ? AND rr.attempts < ? AND rr.updated_at <= ?)
				OR (rr.status = ? AND (rr.error LIKE 'request already %' OR rr.error = 'request no longer open'))
			)
		ORDER BY COALESCE(rr.updated_at, r.created_at) ASC
		LIMIT ?`, StatusPending, StatusError, maxAttempts, retryCutoff, StatusSkipped, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
