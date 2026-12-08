package core

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"weak"

	"git.jmann.me/claude/waypoint/internal/db"
)

const (
	// sourceSQLite is the job_problems source for SQLite write-lock holds and
	// writer pool contention (WP-2254).
	sourceSQLite = "sqlite"
	// sqliteWriteLockHoldMsg and sqliteWriteLockWaitMsg are constant problem
	// messages (WP-ADR139 item 14).
	sqliteWriteLockHoldMsg = "write transaction held lock too long"
	sqliteWriteLockWaitMsg = "write lock wait ratio exceeded threshold"

	// sqliteWriteLockHoldThreshold is the single write transaction duration
	// above which a write-lock hold problem is recorded.
	sqliteWriteLockHoldThreshold = 2 * time.Second
	// sqliteWriteLockWaitRatio is the fraction of wall-clock time spent waiting
	// for the single SQLite writer connection above which contention is
	// recorded, gated by sqliteWriteLockMinWait so tiny intervals do not fire
	// on noise.
	sqliteWriteLockWaitRatio = 0.25
	sqliteWriteLockMinWait   = 500 * time.Millisecond

	// problemAutoAckAfter is how long a permanent error (e.g., 404/410 on an
	// unchanged target) must recur unchanged before CheckJobHealth auto-acks it.
	problemAutoAckAfter = 7 * 24 * time.Hour
	// staleNonPersistentRetention is the minimum quiet retention before a
	// non-persistent open problem is auto-cleared as stale.
	staleNonPersistentRetention = 7 * 24 * time.Hour
	// problemNoiseWindow is the 30-day window for WP-ADR139's "Reopen when"
	// signal (acknowledged problems outnumbering open ones over a month).
	problemNoiseWindow = 30 * 24 * time.Hour
	// adminNoticeCooldown rate-limits persistent-problem admin digests to at
	// most once per 6 hours (WP-2254).
	adminNoticeCooldown = 6 * time.Hour

	autoAckPermanentReason = "auto-acked: permanent error on unchanged target for >7d"
)

// jobHealthState holds per-Service ephemeral state for write-lock delta
// tracking and admin notice rate limiting, keyed weakly by *jobLedger so
// stopped/test services are reclaimed without leaking memory.
type jobHealthState struct {
	mu                  sync.Mutex
	writeTx             map[string]db.CallerTotal
	hasWait             bool
	lastWaitAt          time.Time
	lastWaitCount       int64
	lastWaitDur         time.Duration
	lastProblemNoticeAt time.Time
}

var (
	healthStatesMu sync.Mutex
	healthStates   = map[weak.Pointer[jobLedger]]*jobHealthState{}
)

func healthStateOf(l *jobLedger) *jobHealthState {
	key := weak.Make(l)
	healthStatesMu.Lock()
	defer healthStatesMu.Unlock()
	if st, ok := healthStates[key]; ok {
		return st
	}
	st := &jobHealthState{writeTx: map[string]db.CallerTotal{}}
	healthStates[key] = st
	runtime.AddCleanup(l, func(k weak.Pointer[jobLedger]) {
		healthStatesMu.Lock()
		delete(healthStates, k)
		healthStatesMu.Unlock()
	}, key)
	return st
}

// checkSQLiteWriteLock inspects SQLite write transaction durations and writer
// pool wait stats since the previous check and records structured problem
// entries under sourceSQLite so they flow through job_problems deduplication,
// persistence, admin digests, and quiet-gap recovery (WP-2254).
func (s *Service) checkSQLiteWriteLock(ctx context.Context, now time.Time) {
	if s.db == nil || s.db.W == nil || s.jobs == nil || s.jobs.stopping.Load() {
		return
	}
	st := healthStateOf(s.jobs)
	callers, _ := s.db.SlowCallers(500)
	stats := s.db.W.Stats()

	type finding struct {
		hold   bool
		target string
		detail string
	}
	var findings []finding

	st.mu.Lock()
	for _, c := range callers {
		if c.Pool != "write transaction" {
			continue
		}
		prev := st.writeTx[c.Caller]
		st.writeTx[c.Caller] = c
		deltaCount := c.Count - prev.Count
		if deltaCount <= 0 || c.Longest <= sqliteWriteLockHoldThreshold {
			continue
		}
		deltaTotal := c.Total - prev.Total
		avgDelta := deltaTotal / time.Duration(deltaCount)
		if c.Longest <= prev.Longest && avgDelta <= sqliteWriteLockHoldThreshold {
			continue
		}
		hold := c.Longest
		if c.Longest <= prev.Longest {
			hold = avgDelta
		}
		target := sqliteCallerTarget(c.Caller)
		detail := fmt.Sprintf("caller=%s hold=%s longest=%s count=%d delta_count=%d delta_total=%s",
			c.Caller, hold.Round(time.Millisecond), c.Longest.Round(time.Millisecond), c.Count, deltaCount, deltaTotal.Round(time.Millisecond))
		findings = append(findings, finding{hold: true, target: target, detail: detail})
	}

	var elapsed time.Duration
	var deltaWaitCount int64
	var deltaWaitDur time.Duration
	if st.hasWait {
		elapsed = now.Sub(st.lastWaitAt)
		deltaWaitCount = stats.WaitCount - st.lastWaitCount
		deltaWaitDur = stats.WaitDuration - st.lastWaitDur
	} else if !s.started.IsZero() && now.After(s.started) {
		elapsed = now.Sub(s.started)
		deltaWaitCount = stats.WaitCount
		deltaWaitDur = stats.WaitDuration
	}
	st.hasWait = true
	st.lastWaitAt = now
	st.lastWaitCount = stats.WaitCount
	st.lastWaitDur = stats.WaitDuration
	if elapsed > 0 && deltaWaitCount > 0 && deltaWaitDur >= sqliteWriteLockMinWait {
		ratio := float64(deltaWaitDur) / float64(elapsed)
		if ratio >= sqliteWriteLockWaitRatio {
			detail := fmt.Sprintf("wait_ratio=%.2f wait_dur=%s wait_count=%d elapsed=%s total_wait=%s",
				ratio, deltaWaitDur.Round(time.Millisecond), deltaWaitCount, elapsed.Round(time.Millisecond), stats.WaitDuration.Round(time.Millisecond))
			findings = append(findings, finding{hold: false, target: "writer", detail: detail})
		}
	}
	st.mu.Unlock()

	logCtx := WithLogSource(ctx, sourceSQLite)
	for _, f := range findings {
		if f.hold {
			s.recordHealthProblem(now, sourceSQLite, sqliteWriteLockHoldMsg, f.target, slog.LevelWarn, f.detail)
			s.log.InfoContext(logCtx, sqliteWriteLockHoldMsg, "target", f.target, "detail", f.detail)
		} else {
			s.recordHealthProblem(now, sourceSQLite, sqliteWriteLockWaitMsg, f.target, slog.LevelWarn, f.detail)
			s.log.InfoContext(logCtx, sqliteWriteLockWaitMsg, "target", f.target, "detail", f.detail)
		}
	}
}

// sqliteCallerTarget extracts the stable function name from db.CallerTotal.Caller
// ("internal/core/x.go:412 (core.(*Service).f)") so line-number shifts across
// deploys do not split one caller's streak into separate job_problems rows.
func sqliteCallerTarget(caller string) string {
	caller = strings.TrimSpace(caller)
	if i := strings.IndexByte(caller, '('); i >= 0 && strings.HasSuffix(caller, ")") {
		if fn := strings.TrimSpace(caller[i+1 : len(caller)-1]); fn != "" {
			return fn
		}
	}
	return caller
}

// recordHealthProblem records one structured problem directly into the ledger
// so saveJobHealth persists it with the same redaction, capping, hourly counts,
// streak tracking, and recovery clearing as logged problems.
func (s *Service) recordHealthProblem(at time.Time, source, message, target string, level slog.Level, detail string) {
	l := s.jobs
	if l == nil || l.stopping.Load() {
		return
	}
	msg := excerpt(l.ring.redact(message), 200)
	tgt := excerpt(l.ring.redact(target), 120)
	det := excerpt(l.ring.redact(detail), 400)
	key := problemKey{source: source, message: msg, target: tgt}
	l.mu.Lock()
	defer l.mu.Unlock()
	h := l.hour(source, at)
	if level >= slog.LevelError {
		h.errors++
	} else {
		h.warnings++
	}
	p := l.problems[key]
	if p == nil {
		if l.perSrc[source] >= maxProblemsPerSource {
			key = problemKey{source: source, message: otherProblems}
			p = l.problems[key]
		}
		if p == nil {
			p = &problemSeen{first: at, level: level}
			l.problems[key] = p
			l.perSrc[source]++
		}
	}
	p.count++
	p.last, p.detail = at, det
	p.level = max(p.level, level)
}

// clearStaleProblems auto-clears non-persistent open job_problems entries past
// retention (max(7d, job period + 1h), excluding server downtime). It NEVER
// clears a persistent problem—whether acknowledged or unacknowledged.
func clearStaleProblems(ctx context.Context, t *tx, now time.Time) error {
	// #nosec G202 -- persistentSQL is a package constant
	_, err := t.ExecContext(ctx, `UPDATE job_problems SET cleared_at = ?1
		WHERE cleared_at IS NULL
		AND id IN (
			SELECT p.id FROM job_problems p LEFT JOIN job_health j ON j.name = p.source
			WHERE p.cleared_at IS NULL
			AND NOT (`+persistentSQL+`)
			AND p.last_at + p.away_ms < ?1 - max(?4, coalesce(j.period_ms, 0) + ?5)
		)`,
		now.UnixMilli(), problemHold.Milliseconds(), problemMinCount,
		staleNonPersistentRetention.Milliseconds(), time.Hour.Milliseconds())
	return err
}

var rePermanentStatus = regexp.MustCompile(`(?i)(?:^|[^0-9a-z])(?:http\s+404|http\s+410|status[=:\s]+404|status[=:\s]+410|404\s+not\s+found|410\s+gone|err(?:or)?="?404(?:"|\b)|err(?:or)?="?410(?:"|\b))(?:$|[^0-9])`)

var permanentErrorPhrases = []string{
	"repo was not found",
	"repository not found",
	"no such repository",
	"project not found",
	"issue comments not found",
	"404 not found",
	"410 gone",
	"permanently removed",
	"repository is archived",
}

// isPermanentProblem reports whether a problem's message/detail indicates a
// permanent missing-resource error (such as HTTP 404/410 on an unchanged repo
// or target) rather than a transient failure, timeout, or server fault.
func isPermanentProblem(message, detail string) bool {
	combined := message + " " + detail
	if rePermanentStatus.MatchString(combined) {
		return true
	}
	low := strings.ToLower(combined)
	for _, phrase := range permanentErrorPhrases {
		if strings.Contains(low, phrase) {
			return true
		}
	}
	return false
}

// autoAckPermanentProblems auto-acknowledges open, unacknowledged permanent
// errors (e.g., permanent 404 on an unchanged target) that have already been
// alerted to admins and have continued recurring unchanged for more than 7
// days of server uptime. It never sets cleared_at—the row stays open and
// acknowledged so WP-ADR139's noise ratio tracks it accurately.
func autoAckPermanentProblems(ctx context.Context, t *tx, now time.Time, reminded []int64) error {
	nowMS := now.UnixMilli()
	afterMS := problemAutoAckAfter.Milliseconds()
	totalMS := (problemHold + problemAutoAckAfter).Milliseconds()
	var ids []int64
	err := rowsOf(ctx, t, `SELECT p.id, p.message, p.detail, ?1 - p.streak_since - p.streak_away_ms - p.away_ms
		FROM job_problems p
		WHERE p.cleared_at IS NULL
		AND p.acked_at IS NULL
		AND p.alerted_at IS NOT NULL
		AND p.target != ''
		AND p.source != ?2
		AND p.streak_count >= ?3
		AND (?1 - p.streak_since - p.streak_away_ms - p.away_ms) > ?4
		AND (p.last_at - p.streak_since - p.streak_away_ms) > ?4
		ORDER BY p.id`,
		[]any{nowMS, sourceSQLite, problemMinCount, afterMS}, func(rows *sql.Rows) error {
			var id, streakUp int64
			var msg, detail string
			if err := rows.Scan(&id, &msg, &detail, &streakUp); err != nil {
				return err
			}
			// Wait until either the 7-day reminder just fired or the streak is
			// already past the initial hold + 7d window (e.g. pre-existing
			// streaks on upgrade) so admins always receive the first alert and
			// their 7-day reminder before auto-ack silences further reminders.
			if !slices.Contains(reminded, id) && streakUp < totalMS {
				return nil
			}
			if !isPermanentProblem(msg, detail) {
				return nil
			}
			ids = append(ids, id)
			return nil
		})
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := t.ExecContext(ctx, `UPDATE job_problems SET acked_at = ?, acked_by = NULL, ack_reason = ? WHERE id = ? AND acked_at IS NULL`,
			nowMS, autoAckPermanentReason, id); err != nil {
			return err
		}
	}
	return nil
}

// canSendProblemNotice enforces the 6-hour rate limit on persistent-problem
// admin notices across both in-memory state and persisted job_problems rows.
func (s *Service) canSendProblemNotice(ctx context.Context, t *tx, now time.Time) (bool, error) {
	if s.jobs != nil {
		st := healthStateOf(s.jobs)
		st.mu.Lock()
		last := st.lastProblemNoticeAt
		st.mu.Unlock()
		if !last.IsZero() {
			if d := now.Sub(last); d >= 0 && d < adminNoticeCooldown {
				return false, nil
			}
		}
	}
	var maxAlerted int64
	if err := t.QueryRowContext(ctx, `SELECT coalesce(max(alerted_at), 0) FROM job_problems WHERE alerted_at IS NOT NULL`).Scan(&maxAlerted); err != nil {
		return false, err
	}
	if maxAlerted > 0 {
		if diff := now.UnixMilli() - maxAlerted; diff >= 0 && diff < adminNoticeCooldown.Milliseconds() {
			return false, nil
		}
	}
	return true, nil
}

func (s *Service) markProblemNoticeSent(now time.Time) {
	if s.jobs == nil {
		return
	}
	st := healthStateOf(s.jobs)
	st.mu.Lock()
	st.lastProblemNoticeAt = now
	st.mu.Unlock()
}

// problemNoise evaluates WP-ADR139's "Reopen when" signal over the last 30
// days directly from job_problems (no new tables or baseline stores).
func (s *Service) problemNoise(ctx context.Context, now time.Time) (ProblemNoise, error) {
	cutoff := now.Add(-problemNoiseWindow).UnixMilli()
	out := ProblemNoise{WindowDays: int(problemNoiseWindow / (24 * time.Hour))}
	err := s.db.R.QueryRowContext(ctx, `SELECT
		coalesce(sum(acked_at IS NOT NULL AND (cleared_at IS NULL OR last_at >= ?1 OR acked_at >= ?1)), 0),
		coalesce(sum(cleared_at IS NULL AND acked_at IS NULL), 0)
		FROM job_problems`, cutoff).Scan(&out.Acked, &out.Open)
	if err != nil {
		return out, err
	}
	out.Reopen = out.Acked > out.Open
	return out, nil
}
