package core

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSQLiteCallerTarget(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{"internal/core/ci_evidence.go:412 (core.(*Service).keepEvidence)", "core.(*Service).keepEvidence"},
		{"internal/core/foo.go:10 (core.bar.func1)", "core.bar.func1"},
		{"unknown", "unknown"},
		{"", ""},
	} {
		if got := sqliteCallerTarget(tc.in); got != tc.want {
			t.Errorf("sqliteCallerTarget(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestIsPermanentProblem(t *testing.T) {
	cases := []struct {
		name, msg, detail string
		want              bool
	}{
		{"http 404", "repo sync failed", `repo=Assistant/Tools err="GET /api/v1/repos/Assistant/Tools/issues: HTTP 404 Not Found"`, true},
		{"404 not found", "repo sync failed", `repo=UrbanLens/android err="404 Not Found"`, true},
		{"err=404", "repo sync failed", `repo=acme/app err=404`, true},
		{"status=404", "repo sync failed", `repo=acme/app status=404`, true},
		{"http 410 gone", "repo sync failed", `repo=acme/gone err="GET /repos/acme/gone: HTTP 410 Gone"`, true},
		{"repo was not found message", "repo sync: the forge says the repo was not found; it may have moved or lost access", `repo=acme/missing`, true},
		{"repository not found", "repo sync failed", `repo=acme/missing err="repository not found"`, true},
		{"http 500", "repo sync failed", `repo=acme/app err="HTTP 500 Internal Server Error"`, false},
		{"http 502", "repo sync failed", `repo=acme/app err="HTTP 502 Bad Gateway"`, false},
		{"http 503", "repo sync failed", `repo=acme/app err="HTTP 503 Service Unavailable"`, false},
		{"http 429", "repo sync failed", `repo=acme/app err="HTTP 429 Too Many Requests"`, false},
		{"http 401", "repo sync failed", `repo=acme/app err="HTTP 401 Unauthorized"`, false},
		{"status 499 timeout", "request failed", `route="GET /api/v1/tasks" status=499`, false},
		{"deadline exceeded", "repo sync failed", `repo=acme/app err="context deadline exceeded"`, false},
		{"id 4040 not 404", "repo sync failed", `repo=acme/app id=4040 err="timeout"`, false},
		{"count 404 not http", "repo sync failed", `repo=acme/app count=404 err="disk full"`, false},
		{"decimal 4.04s", sqliteWriteLockHoldMsg, `caller=core.(*Service).keepEvidence hold=4.04s`, false},
	}
	for _, tc := range cases {
		if got := isPermanentProblem(tc.msg, tc.detail); got != tc.want {
			t.Errorf("%s: isPermanentProblem(%q, %q) = %v, want %v", tc.name, tc.msg, tc.detail, got, tc.want)
		}
	}
}

// holdWriteTxForTest is a named helper so db.SlowCallers attributes the slow
// write transaction to a stable, recognisable function name.
func holdWriteTxForTest(ctx context.Context, s *Service, hold time.Duration) error {
	return s.write(ctx, SystemActor(), func(t *tx) error {
		var one int
		if err := t.QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
			return err
		}
		time.Sleep(hold)
		return nil
	})
}

// A single SQLite write transaction held longer than 2s is recorded as a
// structured job_problems row under source "sqlite", does not re-fire when no
// new >2s hold occurs, and clears through normal quiet-gap recovery.
func TestSQLiteWriteLockHoldRecordedAndRecovers(t *testing.T) {
	e := newEnv(t)
	e.quietLog()
	e.s.started = e.clockNow()

	// Baseline check with no slow write transactions produces no sqlite problem.
	e.s.CheckJobHealth(e.ctx)
	if ps, err := e.s.JobProblems(e.ctx, e.admin, JobProblemQuery{All: true, Source: sourceSQLite}); err != nil || len(ps) != 0 {
		t.Fatalf("baseline sqlite problems: %+v %v", ps, err)
	}

	// Hold a real SQLite write transaction for > 2s.
	if err := holdWriteTxForTest(e.ctx, e.s, 2050*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	e.pass(time.Minute)
	e.s.CheckJobHealth(e.ctx)

	ps, err := e.s.JobProblems(e.ctx, e.admin, JobProblemQuery{All: true, Source: sourceSQLite})
	if err != nil {
		t.Fatal(err)
	}
	var holdProb *JobProblem
	for i := range ps {
		if ps[i].Message == sqliteWriteLockHoldMsg {
			holdProb = &ps[i]
			break
		}
	}
	if holdProb == nil {
		t.Fatalf("no write-lock hold problem recorded; got %+v", ps)
	}
	if holdProb.Target == "" || strings.Contains(holdProb.Target, ".go:") {
		t.Errorf("target should be stable function name without file:line, got %q", holdProb.Target)
	}
	if !strings.Contains(holdProb.Detail, "hold=") || !strings.Contains(holdProb.Detail, "longest=") || holdProb.Count != 1 {
		t.Errorf("unexpected hold problem: %+v", holdProb)
	}

	// Subsequent health checks with no new >2s write tx (including a moderate
	// 100ms write tx below the 2s threshold) must not increment the count.
	e.pass(time.Minute)
	e.s.CheckJobHealth(e.ctx)
	if err := holdWriteTxForTest(e.ctx, e.s, 100*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	e.pass(time.Minute)
	e.s.CheckJobHealth(e.ctx)
	got := e.problemOf(sourceSQLite, sqliteWriteLockHoldMsg, holdProb.Target)
	if got == nil || got.Count != 1 || got.ClearedAt != nil {
		t.Fatalf("count incremented or cleared prematurely: %+v", got)
	}

	// Quiet past problemGap clears the problem through normal recovery.
	e.pass(problemGap + time.Hour)
	e.s.CheckJobHealth(e.ctx)
	got = e.problemOf(sourceSQLite, sqliteWriteLockHoldMsg, holdProb.Target)
	if got == nil || got.ClearedAt == nil {
		t.Fatalf("write-lock hold problem did not recover after quiet gap: %+v", got)
	}
}

// Sustained high SQLite writer wait ratio (waiting on the single writer
// connection for >= 25% of the interval and >= 500ms) records a structured
// problem under source "sqlite" target "writer".
func TestSQLiteWriteLockWaitRatioRecorded(t *testing.T) {
	e := newEnv(t)
	e.quietLog()
	e.s.started = e.clockNow()
	e.s.CheckJobHealth(e.ctx)

	held := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = e.s.write(e.ctx, SystemActor(), func(t *tx) error {
			close(held)
			time.Sleep(650 * time.Millisecond)
			return nil
		})
	}()
	go func() {
		defer wg.Done()
		<-held
		_ = e.s.write(e.ctx, SystemActor(), func(t *tx) error {
			var one int
			return t.QueryRowContext(e.ctx, `SELECT 1`).Scan(&one)
		})
	}()
	wg.Wait()

	e.pass(time.Second)
	e.s.CheckJobHealth(e.ctx)
	p := e.problemOf(sourceSQLite, sqliteWriteLockWaitMsg, "writer")
	if p == nil || p.Count != 1 || !strings.Contains(p.Detail, "wait_ratio=") {
		t.Fatalf("expected writer wait-ratio problem, got %+v", p)
	}

	// No further contention -> count stays at 1.
	e.pass(time.Minute)
	e.s.CheckJobHealth(e.ctx)
	if p = e.problemOf(sourceSQLite, sqliteWriteLockWaitMsg, "writer"); p == nil || p.Count != 1 {
		t.Fatalf("wait-ratio problem re-emitted without contention: %+v", p)
	}
}

// Permanent errors (404/410 on an unchanged target) are auto-acked once they
// have been alerted and recurred unchanged for >7d, without clearing them.
// Transient errors, 499s, targetless errors, and downtime-inflated streaks are
// never auto-acked.
func TestAutoAckPermanentErrorRules(t *testing.T) {
	e := newEnv(t)
	e.quietLog()
	e.s.started = e.clockNow()
	e.s.beginServerRun(e.ctx)
	e.s.jobs.declare("forge sync", time.Hour, "")

	emitAll := func() {
		e.runJob("forge sync", time.Hour, func(ctx context.Context) {
			e.s.log.WarnContext(ctx, "repo sync failed", "repo", "Assistant/Tools", "err", errors.New("GET /api/v1/repos/Assistant/Tools/issues: HTTP 404 Not Found"))
			e.s.log.WarnContext(ctx, "repo sync failed", "repo", "UrbanLens/android", "err", errors.New("GET /repos/UrbanLens/android: HTTP 410 Gone"))
			e.s.log.WarnContext(ctx, "repo sync failed", "repo", "acme/flaky", "err", errors.New("HTTP 500 Internal Server Error"))
			e.s.log.WarnContext(ctx, "repo sync failed", "err", errors.New("HTTP 404 Not Found")) // no target
		})
		e.s.log.WarnContext(WithLogSource(e.ctx, SourceRequests), "request failed", "route", "GET /api/v1/tasks", "status", 499)
	}

	// Run through day 1 (25h) so all become persistent and are alerted.
	emitAll()
	e.s.CheckJobHealth(e.ctx)
	for range 3 {
		e.pass(9 * time.Hour)
		emitAll()
		e.s.CheckJobHealth(e.ctx)
	}
	if got := e.serverNotices(e.admin); len(got) != 1 {
		t.Fatalf("expected 1 initial notice, got %d: %v", len(got), got)
	}

	// Run up through day 6 (144h after start): none may be auto-acked yet.
	for range 10 {
		e.pass(12 * time.Hour)
		emitAll()
		e.s.CheckJobHealth(e.ctx)
	}
	for _, tgt := range []string{"Assistant/Tools", "UrbanLens/android"} {
		if p := e.problemOf("forge sync", "repo sync failed", tgt); p == nil || p.AckedAt != nil {
			t.Fatalf("auto-acked too early for %s: %+v", tgt, p)
		}
	}

	// Advance past 7d since alert (day 8+): permanent 404/410 with unchanged
	// target are auto-acked (never cleared); transient/499/targetless are not.
	for range 5 {
		e.pass(12 * time.Hour)
		emitAll()
		e.s.CheckJobHealth(e.ctx)
	}

	for _, tgt := range []string{"Assistant/Tools", "UrbanLens/android"} {
		p := e.problemOf("forge sync", "repo sync failed", tgt)
		if p == nil || p.AckedAt == nil || p.AckedBy != "" || p.AckReason != autoAckPermanentReason || p.ClearedAt != nil {
			t.Errorf("expected auto-acked open problem for %s, got %+v", tgt, p)
		}
	}
	if p := e.problemOf("forge sync", "repo sync failed", "acme/flaky"); p == nil || p.AckedAt != nil || p.ClearedAt != nil {
		t.Errorf("transient 500 was auto-acked or cleared: %+v", p)
	}
	if p := e.problemOf("forge sync", "repo sync failed", ""); p == nil || p.AckedAt != nil || p.ClearedAt != nil {
		t.Errorf("targetless 404 was auto-acked or cleared: %+v", p)
	}
	if p := e.problemOf(SourceRequests, "request failed", "GET /api/v1/tasks"); p == nil || p.AckedAt != nil || p.ClearedAt != nil {
		t.Errorf("499 streak was auto-acked or cleared: %+v", p)
	}

	// Verify ServerStatus.ProblemsPersistent excludes auto-acked problems.
	st, err := e.s.ServerStatus(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	if st.ProblemsOpen != 5 || st.ProblemsPersistent != 3 {
		t.Errorf("status counts: open=%d persistent=%d, want 5 and 3", st.ProblemsOpen, st.ProblemsPersistent)
	}

	// A pre-existing permanent 404 streak (>8d uptime, alerted 2d ago) auto-acks
	// immediately on CheckJobHealth without waiting for another weekly reminder.
	now := e.clockNow()
	e.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count, detail, alerted_at)
		VALUES ('forge sync', 'repo sync failed', 'legacy/missing', 'warn', ?, ?, 512, ?, 512, 'repo=legacy/missing err="HTTP 404 Not Found"', ?)`,
		now.Add(-15*24*time.Hour).UnixMilli(), now.UnixMilli(), now.Add(-15*24*time.Hour).UnixMilli(), now.Add(-2*24*time.Hour).UnixMilli())
	e.s.CheckJobHealth(e.ctx)
	if p := e.problemOf("forge sync", "repo sync failed", "legacy/missing"); p == nil || p.AckedAt == nil || p.ClearedAt != nil {
		t.Errorf("pre-existing permanent 404 not auto-acked: %+v", p)
	}

	// Downtime inside a streak does not count toward the 7-day auto-ack window.
	e.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count, streak_away_ms, detail, alerted_at)
		VALUES ('forge sync', 'repo sync failed', 'down/repo', 'warn', ?, ?, 10, ?, 10, ?, 'repo=down/repo err="HTTP 404 Not Found"', ?)`,
		now.Add(-15*24*time.Hour).UnixMilli(), now.UnixMilli(), now.Add(-15*24*time.Hour).UnixMilli(), (12 * 24 * time.Hour).Milliseconds(), now.Add(-10*24*time.Hour).UnixMilli())
	e.s.CheckJobHealth(e.ctx)
	if p := e.problemOf("forge sync", "repo sync failed", "down/repo"); p == nil || p.AckedAt != nil || p.ClearedAt != nil {
		t.Errorf("downtime-inflated 404 should not be auto-acked: %+v", p)
	}
}

// Stale non-persistent entries past retention are auto-cleared, while
// unacknowledged persistent problems (periodic or startup) are NEVER
// auto-cleared by stale triage.
func TestClearStaleNonPersistentNeverClearsUnackedPersistent(t *testing.T) {
	e := newEnv(t)
	e.quietLog()
	e.s.started = e.clockNow()
	e.s.jobs.declare("weekly", 7*24*time.Hour, "")
	e.s.jobs.declare("sync", time.Hour, "")
	e.s.jobs.declare("backfill", 0, "backfill")

	// One-off non-persistent warning on a weekly job (clearProblemsOver would
	// keep it open for 4 * 7d = 28d).
	e.runJob("weekly", 7*24*time.Hour, func(ctx context.Context) {
		e.s.log.WarnContext(ctx, "weekly hiccup", "repo", "acme/one", "err", errors.New("timeout"))
	})
	// Startup job warning: immediately persistent, unacknowledged.
	e.runJob("backfill", 0, func(ctx context.Context) {
		e.s.log.WarnContext(ctx, "backfill failed", "project", "WP", "err", errors.New("boom"))
	})
	// Periodic job warning that keeps recurring and becomes persistent.
	e.runJob("sync", time.Hour, func(ctx context.Context) {
		e.s.log.WarnContext(ctx, "sync failed", "repo", "acme/live", "err", errors.New("500"))
	})
	e.s.CheckJobHealth(e.ctx)

	// Advance 8 days while keeping "sync" recurring; "weekly" and "backfill" do
	// not recur.
	for range 16 {
		e.pass(12 * time.Hour)
		e.runJob("sync", time.Hour, func(ctx context.Context) {
			e.s.log.WarnContext(ctx, "sync failed", "repo", "acme/live", "err", errors.New("500"))
		})
		e.s.CheckJobHealth(e.ctx)
	}

	// Non-persistent stale weekly entry (> 7d + 1h) must be auto-cleared.
	if p := e.problemOf("weekly", "weekly hiccup", "acme/one"); p == nil || p.ClearedAt == nil {
		t.Errorf("stale non-persistent entry was not auto-cleared: %+v", p)
	}
	// Persistent unacknowledged periodic problem must NEVER be auto-cleared.
	if p := e.problemOf("sync", "sync failed", "acme/live"); p == nil || !p.Persistent || p.AckedAt != nil || p.ClearedAt != nil {
		t.Errorf("unacked persistent periodic problem was cleared or acked: %+v", p)
	}
	// Persistent unacknowledged startup problem must NEVER be auto-cleared, even
	// after 8 days with no new occurrences.
	if p := e.problemOf("backfill", "backfill failed", "WP"); p == nil || !p.Persistent || p.AckedAt != nil || p.ClearedAt != nil {
		t.Errorf("unacked persistent startup problem was cleared or acked: %+v", p)
	}

	// Downtime does not make a non-persistent weekly entry stale.
	now := e.clockNow()
	e.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count, away_ms)
		VALUES ('weekly', 'weekly with downtime', 'acme/two', 'warn', ?, ?, 1, ?, 1, ?)`,
		now.Add(-10*24*time.Hour).UnixMilli(), now.Add(-10*24*time.Hour).UnixMilli(), now.Add(-10*24*time.Hour).UnixMilli(), (6 * 24 * time.Hour).Milliseconds())
	e.s.CheckJobHealth(e.ctx)
	if p := e.problemOf("weekly", "weekly with downtime", "acme/two"); p == nil || p.ClearedAt != nil {
		t.Errorf("non-persistent entry with downtime was cleared prematurely: %+v", p)
	}
}

// ServerStatus surfaces WP-ADR139's "Reopen when" signal: acknowledged problems
// outnumbering open unacknowledged ones over the last 30 days.
func TestServerStatusADR139ProblemNoise(t *testing.T) {
	e := newEnv(t)
	e.quietLog()
	now := e.clockNow()

	checkNoise := func(wantAcked, wantOpen int, wantReopen bool) {
		t.Helper()
		st, err := e.s.ServerStatus(e.ctx, e.admin)
		if err != nil {
			t.Fatal(err)
		}
		got := st.ProblemNoise
		if got.WindowDays != 30 || got.Acked != wantAcked || got.Open != wantOpen || got.Reopen != wantReopen {
			t.Errorf("ProblemNoise = %+v, want {WindowDays:30 Acked:%d Open:%d Reopen:%v}", got, wantAcked, wantOpen, wantReopen)
		}
	}

	// Empty table: no noise.
	checkNoise(0, 0, false)

	// 2 open unacked, 1 open acked -> not outnumbering.
	ms := func(ago time.Duration) int64 { return now.Add(-ago).UnixMilli() }
	e.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count)
		VALUES ('sync', 'err', 'open-1', 'warn', ?, ?, 5, ?, 5),
		       ('sync', 'err', 'open-2', 'warn', ?, ?, 5, ?, 5)`,
		ms(48*time.Hour), ms(time.Hour), ms(48*time.Hour),
		ms(48*time.Hour), ms(time.Hour), ms(48*time.Hour))
	e.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count, acked_at, ack_reason)
		VALUES ('sync', 'err', 'acked-1', 'warn', ?, ?, 5, ?, 5, ?, 'known')`,
		ms(5*24*time.Hour), ms(time.Hour), ms(5*24*time.Hour), ms(2*24*time.Hour))
	checkNoise(1, 2, false)

	// 2 open unacked, 2 open acked -> equal, not strictly outnumbering.
	e.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count, acked_at, ack_reason)
		VALUES ('sync', 'err', 'acked-2', 'warn', ?, ?, 5, ?, 5, ?, ?)`,
		ms(10*24*time.Hour), ms(time.Hour), ms(10*24*time.Hour), ms(time.Hour), autoAckPermanentReason)
	checkNoise(2, 2, false)

	// Add a 3rd acked problem cleared 5 days ago (inside 30d window): 3 > 2 -> Reopen=true.
	e.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count, cleared_at, acked_at, ack_reason)
		VALUES ('sync', 'err', 'acked-3', 'warn', ?, ?, 5, ?, 5, ?, ?, 'known')`,
		ms(15*24*time.Hour), ms(5*24*time.Hour), ms(15*24*time.Hour), ms(4*24*time.Hour), ms(10*24*time.Hour))
	checkNoise(3, 2, true)

	// Age acked-3 outside the 30-day window (cleared 35 days ago): back to 2 vs 2 -> Reopen=false.
	e.exec(`UPDATE job_problems SET first_at = ?, last_at = ?, streak_since = ?, cleared_at = ?, acked_at = ? WHERE target = 'acked-3'`,
		ms(45*24*time.Hour), ms(35*24*time.Hour), ms(45*24*time.Hour), ms(34*24*time.Hour), ms(40*24*time.Hour))
	checkNoise(2, 2, false)
}

// Persistent-problem admin notices are rate-limited to at most once per 6h,
// holding back newly persistent problems until the cooldown passes (including
// across a server restart).
func TestAdminProblemNoticeRateLimitedToSixHours(t *testing.T) {
	e := newEnv(t)
	e.quietLog()
	e.s.started = e.clockNow()
	e.s.jobs.declare("sync", time.Hour, "")

	warn := func(repo string) {
		e.runJob("sync", time.Hour, func(ctx context.Context) {
			e.s.log.WarnContext(ctx, "sync failed", "repo", repo, "err", errors.New("500"))
		})
	}

	// Start problem A at t=0, problem B at t=2h.
	warn("acme/a")
	e.s.CheckJobHealth(e.ctx)
	e.pass(2 * time.Hour)
	warn("acme/b")
	e.s.CheckJobHealth(e.ctx)

	// Advance both past half a day.
	e.pass(12 * time.Hour) // t=14h
	warn("acme/a")
	warn("acme/b")
	e.s.CheckJobHealth(e.ctx)

	// At t=25h: A crosses 24h hold (B is only at 23h) -> Notice #1 for A.
	e.pass(11 * time.Hour)
	warn("acme/a")
	warn("acme/b")
	e.s.CheckJobHealth(e.ctx)
	got := e.serverNotices(e.admin)
	if len(got) != 1 || !strings.Contains(got[0], "acme/a") || strings.Contains(got[0], "acme/b") {
		t.Fatalf("at t=25h want notice for A only, got %v", got)
	}

	// At t=27h (2h after Notice #1): B is now persistent (25h), but within the
	// 6h cooldown -> no notice yet, and B remains unalerted.
	e.pass(2 * time.Hour)
	warn("acme/b")
	e.s.CheckJobHealth(e.ctx)
	if got = e.serverNotices(e.admin); len(got) != 1 {
		t.Fatalf("rate-limited notice sent after only 2h: %v", got)
	}

	// Even after a restart at t=29h (4h after Notice #1), persisted alerted_at
	// still enforces the 6h cooldown.
	e.pass(2 * time.Hour)
	s2 := e.restart()
	s2.jobs.declare("sync", time.Hour, "")
	s2.CheckJobHealth(e.ctx)
	if got = e.serverNotices(e.admin); len(got) != 1 {
		t.Fatalf("rate-limited notice sent after restart at 4h: %v", got)
	}

	// At t=31h (6h after Notice #1): cooldown elapsed -> Notice #2 for B.
	e.pass(2 * time.Hour)
	s2.CheckJobHealth(e.ctx)
	got = e.serverNotices(e.admin)
	if len(got) != 2 || !strings.Contains(got[1], "acme/b") {
		t.Fatalf("after 6h cooldown want notice for B, got %v", got)
	}
}
