package core

import (
	"context"
	"database/sql"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"weak"

	"git.jmann.me/claude/waypoint/internal/db"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

const (
	// sourceSQLite is the job_problems source for SQLite write-lock holds and
	// writer pool contention (WP-2254).
	sourceSQLite = "sqlite"
	// sqliteWriteLockHoldMsg and sqliteWriteLockWaitMsg are constant problem
	// messages (WP-ADR139 item 14). sqliteWriteLockHoldMsg covers the full
	// timed write-transaction span (BeginTx through Commit/Rollback, including
	// any SQLite BEGIN IMMEDIATE lock wait).
	sqliteWriteLockHoldMsg = "write transaction held or waited on lock too long"
	sqliteWriteLockWaitMsg = "write lock wait ratio exceeded threshold"

	// sqliteWriteLockHoldThreshold is the single write transaction duration
	// above which a write-lock hold problem is recorded: 2s sits well above
	// ordinary sub-100ms writes and well below the 10s slow-request threshold
	// and WP-2247's 18.67s write-lock stalls (WP-2254).
	sqliteWriteLockHoldThreshold = 2 * time.Second
	// sqliteWriteLockWaitRatio is the cumulative waiter-seconds per wall-clock
	// second (mean writer-queue depth across concurrent waiting goroutines; can
	// exceed 1.0 when multiple goroutines block on the single writer at once)
	// above which contention is recorded. 0.25 flags sustained queueing across
	// a check interval while ignoring occasional brief writer handoffs; gated
	// by sqliteWriteLockMinWait (500ms) so tiny intervals do not fire on noise.
	sqliteWriteLockWaitRatio = 0.25
	sqliteWriteLockMinWait   = 500 * time.Millisecond

	// problemAutoAckAfter is how long a permanent error (e.g., 404/410 on an
	// unchanged target) must recur unchanged before CheckJobHealth auto-acks it.
	problemAutoAckAfter = 7 * 24 * time.Hour
	// problemNoiseWindow is the 30-day window for WP-ADR139's "Reopen when"
	// signal (human-acknowledged problems outnumbering open ones over a month).
	problemNoiseWindow = 30 * 24 * time.Hour
	// adminNoticeCooldown rate-limits persistent-problem admin digests to at
	// most once per 6 hours (WP-2254).
	adminNoticeCooldown = 6 * time.Hour

	autoAckPermanentReason = "auto-acked: permanent error on unchanged target for >7d"

	// problemPeriodGapSQL is the shared per-job quiet-gap term used by both
	// clearStaleProblems (non-persistent entries) and clearProblemsOver
	// (recovered persistent entries): max(problemGap, 4 * job period).
	problemPeriodGapSQL = `4 * coalesce(j.period_ms, 0)`
)

type pendingWriteHold struct {
	caller   string
	duration time.Duration
}

// jobHealthState holds per-Service ephemeral state for write-lock delta
// tracking and admin notice rate limiting, keyed weakly by *jobLedger so
// stopped/test services are reclaimed without leaking memory.
type jobHealthState struct {
	mu                  sync.Mutex
	hooked              bool
	loggedTimingOff     bool
	pendingHolds        []pendingWriteHold
	droppedHolds        int
	writeTx             map[string]db.CallerTotal
	hasWait             bool
	lastWaitAt          time.Time
	lastWaitCount       int64
	lastWaitDur         time.Duration
	lastProblemNoticeAt time.Time
	lastDeferralMarkMS  int64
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

// checkSQLiteWriteLock inspects SQLite write transaction holds and writer pool
// wait stats since the previous check and logs structured WARN records under
// sourceSQLite so they flow through jobLedger, job_problems deduplication,
// persistence, admin digests, and quiet-gap recovery (WP-2254).
//
// Whenever db.Slow() > 0 (default 1s), this installs a db.SetSlowHandler
// wrapper once per Service so individual write transactions above both 2s and
// db.Slow() are buffered (up to maxProblemsPerSource per check interval, with
// overflow counted and logged) regardless of earlier peak holds or the
// 500-caller SlowCallers cap. When WAYPOINT_SLOW_STATEMENT is configured above
// 2s (tracked in WP-2264 for internal/db/timed.go), SlowCallers supplements
// the (2s, db.Slow()] band on a best-effort basis and also catches holds
// completed before the first check.
func (s *Service) checkSQLiteWriteLock(ctx context.Context, now time.Time) {
	if s.db == nil || s.db.W == nil || s.jobs == nil || s.jobs.stopping.Load() {
		return
	}
	st := healthStateOf(s.jobs)
	stats := s.db.W.Stats()

	type holdFinding struct {
		target, caller string
		hold, longest  time.Duration
		count          int
		isAvg          bool
	}
	type waitFinding struct {
		ratio      float64
		deltaDur   time.Duration
		deltaCount int64
		elapsed    time.Duration
		totalWait  time.Duration
	}
	var holds []holdFinding
	var droppedHolds int
	var logTimingOff bool
	var wait *waitFinding

	slowThreshold := s.db.Slow()
	hookCoversAll := slowThreshold > 0 && slowThreshold <= sqliteWriteLockHoldThreshold

	st.mu.Lock()
	if slowThreshold == 0 && !st.loggedTimingOff {
		st.loggedTimingOff = true
		logTimingOff = true
	}
	if slowThreshold > 0 && (!st.hooked || !hookCoversAll) {
		// Catch any >2s write transactions that completed before the slow
		// handler was installed, or in the (2s, slowThreshold] band if
		// WAYPOINT_SLOW_STATEMENT was explicitly raised above 2s.
		callers, _ := s.db.SlowCallers(500)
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
			isAvg := false
			if c.Longest <= prev.Longest {
				hold = avgDelta
				isAvg = true
			}
			// If the slow handler is already installed and this hold reached
			// slowThreshold, pendingHolds already captured it individually.
			if st.hooked && hold >= slowThreshold {
				continue
			}
			holds = append(holds, holdFinding{
				target:  sqliteCallerTarget(c.Caller),
				caller:  c.Caller,
				hold:    hold,
				longest: c.Longest,
				count:   c.Count,
				isAvg:   isAvg,
			})
		}
		if !st.hooked {
			st.hooked = true
			s.db.SetSlowHandler(func(ss db.SlowStatement) {
				s.log.Info(ss.String())
				if !ss.Tx || ss.Duration <= sqliteWriteLockHoldThreshold || s.jobs.stopping.Load() {
					return
				}
				st.mu.Lock()
				if len(st.pendingHolds) < maxProblemsPerSource {
					st.pendingHolds = append(st.pendingHolds, pendingWriteHold{
						caller:   ss.Caller,
						duration: ss.Duration,
					})
				} else {
					st.droppedHolds++
				}
				st.mu.Unlock()
			})
		}
	}
	if len(st.pendingHolds) > 0 {
		for _, h := range st.pendingHolds {
			holds = append(holds, holdFinding{
				target:  sqliteCallerTarget(h.caller),
				caller:  h.caller,
				hold:    h.duration,
				longest: h.duration,
				count:   1,
			})
		}
		st.pendingHolds = st.pendingHolds[:0]
	}
	if st.droppedHolds > 0 {
		droppedHolds = st.droppedHolds
		st.droppedHolds = 0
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
			wait = &waitFinding{
				ratio:      ratio,
				deltaDur:   deltaWaitDur,
				deltaCount: deltaWaitCount,
				elapsed:    elapsed,
				totalWait:  stats.WaitDuration,
			}
		}
	}
	st.mu.Unlock()

	if logTimingOff {
		s.log.InfoContext(ctx, "job health: SQLite write-lock hold detection disabled (WAYPOINT_SLOW_STATEMENT=0)")
	}
	logCtx := WithLogSource(ctx, sourceSQLite)
	for _, f := range holds {
		durKey := "tx_dur"
		if f.isAvg {
			durKey = "avg_tx_dur"
		}
		s.log.WarnContext(logCtx, sqliteWriteLockHoldMsg,
			"job", f.target,
			"caller", f.caller,
			durKey, f.hold.Round(time.Millisecond).String(),
			"longest", f.longest.Round(time.Millisecond).String(),
			"count", f.count)
	}
	if droppedHolds > 0 {
		s.log.WarnContext(logCtx, "write lock hold buffer overflow",
			"table", "writer",
			"dropped", droppedHolds)
	}
	if wait != nil {
		s.log.WarnContext(logCtx, sqliteWriteLockWaitMsg,
			"table", "writer",
			"wait_ratio", fmt.Sprintf("%.2f", wait.ratio),
			"wait_dur", wait.deltaDur.Round(time.Millisecond).String(),
			"wait_count", wait.deltaCount,
			"elapsed", wait.elapsed.Round(time.Millisecond).String(),
			"total_wait", wait.totalWait.Round(time.Millisecond).String())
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

// clearStaleProblems auto-clears non-persistent open job_problems entries quiet
// past max(problemGap, 4*period) (excluding downtime). It runs before
// clearProblemsOver so stale non-persistent clears are counted and logged
// separately from recovered persistent problems while sharing the same
// retention gap. Stale triage NEVER clears any persistent problem (whether
// acknowledged or unacknowledged); periodic persistent problems are only
// cleared by clearProblemsOver once they actually stop recurring for the full
// recovery gap and announce recovery to admins (WP-ADR139).
func clearStaleProblems(ctx context.Context, t *tx, now time.Time) (int64, error) {
	// #nosec G202 -- persistentSQL and problemPeriodGapSQL are package constants
	res, err := t.ExecContext(ctx, `UPDATE job_problems SET cleared_at = ?1
		WHERE cleared_at IS NULL
		AND id IN (
			SELECT p.id FROM job_problems p LEFT JOIN job_health j ON j.name = p.source
			WHERE p.cleared_at IS NULL
			AND NOT (`+persistentSQL+`)
			AND p.last_at + p.away_ms < ?1 - max(?4, `+problemPeriodGapSQL+`)
		)`,
		now.UnixMilli(), problemHold.Milliseconds(), problemMinCount, problemGap.Milliseconds())
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

var (
	// reTransientStatus matches explicit HTTP/status/err transient codes as
	// well as bare 5xx/429/408/499 status codes while excluding key=value
	// attributes (id=500), URL path segments (/502/, /502:), and dotted
	// versions (503.1), yet still matching sentence-final codes (... 503.).
	reTransientStatus = lazyre.New(`(?i)(?:^|[^0-9a-z])(?:http\s+(?:5\d\d|429|401|403|408|499)|status[=:\s]+(?:5\d\d|429|401|403|408|499)|err(?:or)?="?(?:5\d\d|429|401|403|408|499)(?:"|\b))(?:$|[^0-9])|(?i)(?:^|[^0-9a-z_=/.-])(?:5\d\d|429|408|499)(?:$|\.(?:$|[^0-9a-z_])|[^0-9a-z_/.-])`)
	rePermanentStatus = lazyre.New(`(?i)(?:^|[^0-9a-z])(?:http\s+404|http\s+410|status[=:\s]+404|status[=:\s]+410|404\s+not\s+found|410\s+gone|err(?:or)?="?404(?:"|\b)|err(?:or)?="?410(?:"|\b))(?:$|[^0-9])`)
)

var transientErrorPhrases = []string{
	"internal server error",
	"bad gateway",
	"service unavailable",
	"gateway timeout",
	"too many requests",
	"rate limit",
	"context deadline exceeded",
	"i/o timeout",
	"timed out",
	"timeout",
	"connection refused",
	"connection reset",
	"broken pipe",
	"unexpected eof",
	"temporary failure",
	"database is locked",
	"sqlite_busy",
	"disk full",
	"panicked",
	"unauthorized",
}

var permanentErrorPhrases = []string{
	"repo was not found",
	"repository not found",
	"no such repository",
	"no such repo",
	"git repository is empty",
	"branch does not exist",
	"the target couldn't be found",
	"project not found",
	"issue comments not found",
	"404 not found",
	"410 gone",
	"permanently removed",
	"repository is archived",
}

// isPermanentProblem reports whether a problem's message/detail indicates a
// permanent missing-resource error (such as HTTP 404/410 on an unchanged repo
// or target) rather than a transient failure, timeout, or server fault. Errors
// containing transient/5xx/auth/timeout indicators (including bare 5xx codes
// quoting a 404) are rejected.
func isPermanentProblem(message, detail string) bool {
	combined := message + " " + detail
	if reTransientStatus.MatchString(combined) {
		return false
	}
	low := strings.ToLower(combined)
	for _, phrase := range transientErrorPhrases {
		if strings.Contains(low, phrase) {
			return false
		}
	}
	if rePermanentStatus.MatchString(combined) {
		return true
	}
	for _, phrase := range permanentErrorPhrases {
		if strings.Contains(low, phrase) {
			return true
		}
	}
	return false
}

// unackChangedAutoAckedProblems lifts a system auto-ack if the latest failure
// on the same (source, message, target) row is no longer a permanent error
// (e.g., a 404 target starts returning HTTP 500 or 401), so the new error class
// is surfaced and alerted. Human acknowledgements (acked_by IS NOT NULL) are
// never modified.
func unackChangedAutoAckedProblems(ctx context.Context, t *tx) (int, error) {
	var ids []int64
	err := rowsOf(ctx, t, `SELECT id, message, detail FROM job_problems
		WHERE cleared_at IS NULL AND acked_at IS NOT NULL AND acked_by IS NULL AND ack_reason = ?`,
		[]any{autoAckPermanentReason}, func(rows *sql.Rows) error {
			var id int64
			var msg, detail string
			if err := rows.Scan(&id, &msg, &detail); err != nil {
				return err
			}
			if !isPermanentProblem(msg, detail) {
				ids = append(ids, id)
			}
			return nil
		})
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		if _, err := t.ExecContext(ctx, `UPDATE job_problems SET acked_at = NULL, ack_reason = '', alerted_at = NULL WHERE id = ?`, id); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

// digestBodyHasReminder reports whether a jobDigest body contains a
// "still unacknowledged" reminder specifically on the entry for problem id
// (not on a different problem in the same '; '-joined digest).
func digestBodyHasReminder(body string, id int64) bool {
	const prefix = "Going wrong: "
	rest, ok := strings.CutPrefix(body, prefix)
	if !ok {
		return false
	}
	if cut, _, found := strings.Cut(rest, ". `wp server problems`"); found {
		rest = cut
	} else if cut, _, found := strings.Cut(rest, ". "); found {
		rest = cut
	}
	want := fmt.Sprintf("#%d ", id)
	for entry := range strings.SplitSeq(rest, "; ") {
		entry = strings.TrimSpace(entry)
		if strings.HasPrefix(entry, want) && strings.Contains(entry, "still unacknowledged") {
			return true
		}
	}
	return false
}

// autoAckPermanentProblems auto-acknowledges open, unacknowledged permanent
// errors (e.g., permanent 404 on an unchanged target) that have already
// delivered their 7-day reminder and have continued recurring unchanged for
// more than 7 days of server uptime. It never sets cleared_at—the row stays
// open and acknowledged—and never overrides an explicit human unack recorded
// during the current streak.
func autoAckPermanentProblems(ctx context.Context, t *tx, now time.Time, reminded, truncatedReminded []int64) (int, error) {
	nowMS := now.UnixMilli()
	afterMS := problemAutoAckAfter.Milliseconds()
	var ids []int64
	err := rowsOf(ctx, t, `SELECT p.id, p.message, p.detail, p.alerted_at
		FROM job_problems p
		WHERE p.cleared_at IS NULL
		AND p.acked_at IS NULL
		AND p.alerted_at IS NOT NULL
		AND p.target != ''
		AND p.source != ?2
		AND p.streak_count >= ?3
		AND (?1 - p.streak_since - p.streak_away_ms - p.away_ms) > ?4
		AND (p.last_at - p.streak_since - p.streak_away_ms) > ?4
		AND NOT EXISTS (
			SELECT 1 FROM audit_log a
			WHERE a.action = 'server.problem.unack'
			AND a.target_type = 'job_problem'
			AND a.target_id = p.id
			AND a.created_at >= p.streak_since
		)
		ORDER BY p.id`,
		[]any{nowMS, sourceSQLite, problemMinCount, afterMS}, func(rows *sql.Rows) error {
			var id, alertedAt int64
			var msg, detail string
			if err := rows.Scan(&id, &msg, &detail, &alertedAt); err != nil {
				return err
			}
			if !isPermanentProblem(msg, detail) {
				return nil
			}
			if slices.Contains(truncatedReminded, id) {
				// Current reminder was truncated into "and N more" in this
				// pass; do not fall through to an earlier notice-history match.
				return nil
			}
			if !slices.Contains(reminded, id) {
				// Never auto-ack when a reminder is currently due (withheld by
				// cooldown) or when no 7-day reminder has ever been shown for
				// this specific problem in this streak.
				if nowMS-alertedAt >= problemRemind.Milliseconds() {
					return nil
				}
				var hasReminder bool
				if err := rowsOf(ctx, t, `SELECT body FROM notifications
					WHERE kind = ? AND created_at >= ? AND body LIKE ?`,
					[]any{NotifyJobs, alertedAt, fmt.Sprintf("%%#%d %%", id)}, func(nr *sql.Rows) error {
						var body string
						if err := nr.Scan(&body); err != nil {
							return err
						}
						if digestBodyHasReminder(body, id) {
							hasReminder = true
						}
						return nil
					}); err != nil {
					return err
				}
				if !hasReminder {
					return nil
				}
			}
			ids = append(ids, id)
			return nil
		})
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		if _, err := t.ExecContext(ctx, `UPDATE job_problems SET acked_at = ?, acked_by = NULL, ack_reason = ? WHERE id = ? AND acked_at IS NULL`,
			nowMS, autoAckPermanentReason, id); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

// canSendProblemNotice enforces the 6-hour rate limit on persistent-problem
// admin notices across in-memory state, persisted job_problems.alerted_at, and
// persisted notifications (so recovery + restart does not drop the cooldown).
// Stuck, silent, and recovery digests remain immediate per WP-ADR139 tests.
func (s *Service) canSendProblemNotice(ctx context.Context, t *tx, now time.Time) (ok bool, remaining time.Duration, lastMS int64, err error) {
	if s.jobs != nil {
		st := healthStateOf(s.jobs)
		st.mu.Lock()
		last := st.lastProblemNoticeAt
		st.mu.Unlock()
		if !last.IsZero() {
			if d := now.Sub(last); d >= 0 && d < adminNoticeCooldown {
				return false, adminNoticeCooldown - d, last.UnixMilli(), nil
			}
		}
	}
	var maxAlerted int64
	if err := t.QueryRowContext(ctx, `SELECT coalesce(max(alerted_at), 0) FROM job_problems WHERE alerted_at IS NOT NULL`).Scan(&maxAlerted); err != nil {
		return false, 0, 0, err
	}
	var maxNotified int64
	if err := t.QueryRowContext(ctx, `SELECT coalesce(max(created_at), 0) FROM notifications
		WHERE kind = ? AND (body LIKE 'Going wrong: #%' OR body LIKE '%; #%')`, NotifyJobs).Scan(&maxNotified); err != nil {
		return false, 0, 0, err
	}
	lastMS = max(maxAlerted, maxNotified)
	if lastMS > 0 {
		if diff := now.UnixMilli() - lastMS; diff >= 0 && diff < adminNoticeCooldown.Milliseconds() {
			return false, adminNoticeCooldown - time.Duration(diff)*time.Millisecond, lastMS, nil
		}
	}
	return true, 0, 0, nil
}

// hasPendingPersistentProblems reports whether any open unacknowledged
// persistent problem is currently due for an admin notice.
func hasPendingPersistentProblems(ctx context.Context, t *tx, now time.Time) (bool, error) {
	var pending bool
	// #nosec G202 -- persistentSQL is a package constant
	err := t.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM job_problems p LEFT JOIN job_health j ON j.name = p.source
		WHERE `+persistentSQL+` AND p.acked_at IS NULL AND (p.alerted_at IS NULL OR p.alerted_at <= ?1 - ?4)
	)`, now.UnixMilli(), problemHold.Milliseconds(), problemMinCount, problemRemind.Milliseconds()).Scan(&pending)
	return pending, err
}

func (s *Service) logNoticeDeferralOnce(ctx context.Context, lastMS int64, remaining time.Duration) {
	if s.jobs == nil {
		return
	}
	st := healthStateOf(s.jobs)
	st.mu.Lock()
	already := st.lastDeferralMarkMS == lastMS
	if !already {
		st.lastDeferralMarkMS = lastMS
	}
	st.mu.Unlock()
	if !already {
		s.log.InfoContext(ctx, "job health: persistent problem notice deferred by cooldown", "remaining", remaining.Round(time.Second).String())
	}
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
// days directly from job_problems (no new tables or baseline stores). Acked
// counts human-acknowledged problems (acked_by IS NOT NULL) active or acked in
// the 30-day window. Open counts open unacknowledged rows and AutoAcked counts
// open system auto-acked rows (cleared_at IS NULL AND acked_by IS NULL) active
// in the 30-day window. Reopen compares Acked > Open + AutoAcked so moving a
// row from Open to AutoAcked via auto-triage leaves Open + AutoAcked invariant
// and can never flip Reopen without a human acknowledgement.
func (s *Service) problemNoise(ctx context.Context, now time.Time) (ProblemNoise, error) {
	return problemNoiseOf(ctx, s.db.R, now)
}

func problemNoiseOf(ctx context.Context, q queryer, now time.Time) (ProblemNoise, error) {
	cutoff := now.Add(-problemNoiseWindow).UnixMilli()
	out := ProblemNoise{WindowDays: int(problemNoiseWindow / (24 * time.Hour))}
	err := q.QueryRowContext(ctx, `SELECT
		coalesce(sum(acked_at IS NOT NULL AND acked_by IS NOT NULL AND (last_at >= ?1 OR acked_at >= ?1)), 0),
		coalesce(sum(cleared_at IS NULL AND acked_at IS NOT NULL AND acked_by IS NULL AND last_at >= ?1), 0),
		coalesce(sum(cleared_at IS NULL AND acked_at IS NULL AND last_at >= ?1), 0)
		FROM job_problems`, cutoff).Scan(&out.Acked, &out.AutoAcked, &out.Open)
	if err != nil {
		return out, err
	}
	out.Reopen = out.Acked > out.Open+out.AutoAcked
	return out, nil
}
