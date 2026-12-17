package requestreview

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

const reviewCols = `request_id, status, verdict, summary, findings, suggested_alternative, model, error, attempts, created_at, started_at, finished_at, updated_at`

// Store manages persistence for request_reviews.
type Store struct {
	k *kernel.Kernel
}

// NewStore creates a Store backed by kernel k.
func NewStore(k *kernel.Kernel) *Store {
	return &Store{k: k}
}

// Get returns the persisted review for requestID, or (nil, nil) if none exists.
func (s *Store) Get(ctx context.Context, requestID int64) (*Review, error) {
	m, err := s.ByRequestIDs(ctx, []int64{requestID})
	if err != nil {
		return nil, err
	}
	return m[requestID], nil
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
		id, rev, err := scanReview(rows)
		if err != nil {
			return nil, err
		}
		out[id] = rev
	}
	return out, rows.Err()
}

func scanReview(sc interface{ Scan(...any) error }) (int64, *Review, error) {
	var id int64
	var rev Review
	var findingsRaw string
	var created, updated int64
	var started, finished sql.NullInt64
	if err := sc.Scan(
		&id, &rev.Status, &rev.Verdict, &rev.Summary, &findingsRaw,
		&rev.SuggestedAlternative, &rev.Model, &rev.Error, &rev.Attempts,
		&created, &started, &finished, &updated,
	); err != nil {
		return 0, nil, err
	}
	if findingsRaw != "" && findingsRaw != "[]" {
		_ = json.Unmarshal([]byte(findingsRaw), &rev.Findings)
	}
	rev.CreatedAt = kernel.MillisToTime(created)
	rev.StartedAt = kernel.PtrTime(started)
	rev.FinishedAt = kernel.PtrTime(finished)
	rev.UpdatedAt = kernel.MillisToTime(updated)
	return id, &rev, nil
}

// Enqueue records a pending review row if none exists (or resets an existing
// row to pending when force is true). It returns true if a row was inserted or
// reset to pending.
func (s *Store) Enqueue(ctx context.Context, requestID int64, force bool) (bool, error) {
	now := s.k.NowMS()
	var changed bool
	err := s.k.Write(ctx, kernel.SystemActor(), func(t *kernel.Tx) error {
		if force {
			res, err := t.ExecContext(ctx, `INSERT INTO request_reviews(request_id, status, created_at, updated_at)
				VALUES (?, ?, ?, ?)
				ON CONFLICT(request_id) DO UPDATE SET
					status = excluded.status,
					verdict = '',
					summary = '',
					findings = '[]',
					suggested_alternative = '',
					model = '',
					error = '',
					started_at = NULL,
					finished_at = NULL,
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
			// Request already settled before we could start; mark any pending row skipped.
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
				finished_at = NULL,
				updated_at = excluded.updated_at
			WHERE request_reviews.status IN (?, ?)`,
			requestID, StatusRunning, now, now, now, StatusPending, StatusError)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		ok = n > 0
		return nil
	})
	return ok, err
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
				SET status = ?, verdict = '', summary = '', findings = '[]', suggested_alternative = '',
					error = ?, finished_at = ?, updated_at = ?
				WHERE request_id = ? AND status IN (?, ?)`,
				StatusSkipped, "request already "+state, now, now, requestID, StatusPending, StatusRunning)
			return err
		}
		res, err := t.ExecContext(ctx, `UPDATE request_reviews
			SET status = ?, verdict = ?, summary = ?, findings = ?, suggested_alternative = ?,
				model = ?, error = '', finished_at = ?, updated_at = ?
			WHERE request_id = ?`,
			StatusDone, rev.Verdict, rev.Summary, string(findingsJSON), rev.SuggestedAlternative,
			rev.Model, now, now, requestID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		saved = n > 0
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
				verdict = '',
				summary = '',
				findings = '[]',
				suggested_alternative = '',
				error = excluded.error,
				finished_at = excluded.finished_at,
				updated_at = excluded.updated_at
			WHERE request_reviews.status != ?`,
			requestID, StatusSkipped, reason, now, now, now, StatusDone)
		return err
	})
}

// MarkError records a non-blocking failure on a review so the human sees
// graceful degradation without blocking approval/action. If the request settled
// in the meantime, it marks skipped instead.
func (s *Store) MarkError(ctx context.Context, requestID int64, msg string) (recorded bool, err error) {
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
			SET status = ?, error = ?, finished_at = ?, updated_at = ?
			WHERE request_id = ? AND status IN (?, ?)`,
			StatusError, msg, now, now, requestID, StatusPending, StatusRunning)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		recorded = n > 0
		return nil
	})
	return recorded, err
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
//   - status='pending'
//   - status='running' whose updated_at is older than staleAfter (server restart recovery)
//   - status='error' with attempts < maxAttempts and updated_at older than retryAfter
//
// Ordered oldest-updated first, bounded by limit.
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

	rows, err := s.k.DB.R.QueryContext(ctx, `SELECT rr.request_id
		FROM request_reviews rr
		JOIN requests r ON r.id = rr.request_id
		WHERE r.state = 'open'
			AND (
				rr.status = ?
				OR (rr.status = ? AND rr.attempts < ? AND rr.updated_at <= ?)
			)
		ORDER BY rr.updated_at ASC
		LIMIT ?`, StatusPending, StatusError, maxAttempts, retryCutoff, limit)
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
