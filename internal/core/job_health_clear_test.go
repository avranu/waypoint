package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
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
		{"404 not found", "repo sync failed", `repo=Acme/android err="404 Not Found"`, true},
		{"err=404", "repo sync failed", `repo=acme/app err=404`, true},
		{"status=404", "repo sync failed", `repo=acme/app status=404`, true},
		{"http 410 gone", "repo sync failed", `repo=acme/gone err="GET /repos/acme/gone: HTTP 410 Gone"`, true},
		{"repo was not found message", "repo sync: the forge says the repo was not found; it may have moved or lost access", `repo=acme/missing`, true},
		{"repository not found", "repo sync failed", `repo=acme/missing err="repository not found"`, true},
		{"http 500", "repo sync failed", `repo=acme/app err="HTTP 500 Internal Server Error"`, false},
		{"http 500 quoting 404", "repo sync failed", `repo=acme/app err="HTTP 500 Internal Server Error: upstream returned 404 Not Found"`, false},
		{"bare 500 quoting 404", "repo sync failed", `repo=acme/app err="upstream returned 500: 404 Not Found"`, false},
		{"bare 505 quoting 404", "repo sync failed", `repo=acme/app err="505: 404 Not Found"`, false},
		{"sentence-final 503 quoting 404", "repo sync failed", `repo=acme/app err="upstream returned 503. 404 Not Found"`, false},
		{"trailing period 503 at end", "repo sync failed", `repo=acme/app err="404 Not Found after upstream 503."`, false},
		{"dotted version 503.1 with 404", "repo sync failed", `repo=acme/app err="release 503.1: HTTP 404 Not Found"`, true},
		{"benign id=500 with 404", "repo sync failed", `repo=Assistant/Tools id=500 err="HTTP 404 Not Found"`, true},
		{"url path /502/ with 404", "repo sync failed", `repo=acme/app err="GET /repos/acme/502/issues: HTTP 404 Not Found"`, true},
		{"url path /502: with 404", "repo sync failed", `repo=acme/app err="GET /api/v1/502: HTTP 404 Not Found"`, true},
		{"http 502 quoting 404", "repo sync failed", `repo=acme/app err="HTTP 502 Bad Gateway (404 Not Found)"`, false},
		{"timeout quoting 404", "repo sync failed", `repo=acme/app err="context deadline exceeded checking 404 Not Found"`, false},
		{"http 502", "repo sync failed", `repo=acme/app err="HTTP 502 Bad Gateway"`, false},
		{"http 503", "repo sync failed", `repo=acme/app err="HTTP 503 Service Unavailable"`, false},
		{"http 429", "repo sync failed", `repo=acme/app err="HTTP 429 Too Many Requests"`, false},
		{"http 401", "repo sync failed", `repo=acme/app err="HTTP 401 Unauthorized"`, false},
		{"status 499 timeout", "request failed", `route="GET /api/v1/tasks" status=499`, false},
		{"deadline exceeded", "repo sync failed", `repo=acme/app err="context deadline exceeded"`, false},
		{"id 4040 not 404", "repo sync failed", `repo=acme/app id=4040 err="timeout"`, false},
		{"count 404 not http", "repo sync failed", `repo=acme/app count=404 err="disk full"`, false},
		{"decimal 4.04s", sqliteWriteLockHoldMsg, `caller=core.(*Service).keepEvidence tx_dur=4.04s`, false},
	}
	for _, tc := range cases {
		if got := isPermanentProblem(tc.msg, tc.detail); got != tc.want {
			t.Errorf("%s: isPermanentProblem(%q, %q) = %v, want %v", tc.name, tc.msg, tc.detail, got, tc.want)
		}
	}
}

// holdWriteTxForTest holds a real SQLite write transaction for hold.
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
// structured WARN job_problems row under source "sqlite", captures subsequent
// >2s holds even when shorter than an earlier peak or mixed with sub-2s writes
// (3525.1), ignores sub-2s writes (3525.23), becomes persistent and alerts
// admins when recurring across >24h (3525.22), and recovers after problemGap.
func TestSQLiteWriteLockHoldRecordedAndRecovers(t *testing.T) {
	e := newEnv(t)
	e.quietLog()
	e.s.started = e.clockNow()

	// Baseline check installs the slow-write hook and records no sqlite problem.
	e.s.CheckJobHealth(e.ctx)
	if ps, err := e.s.JobProblems(e.ctx, e.admin, JobProblemQuery{All: true, Source: sourceSQLite}); err != nil || len(ps) != 0 {
		t.Fatalf("baseline sqlite problems: %+v %v", ps, err)
	}

	// Boundary (3550.2): a 1.6s write transaction (above the 1s slow-statement
	// log threshold, below the 2s write-lock hold threshold) must NOT record a
	// hold problem.
	if err := holdWriteTxForTest(e.ctx, e.s, 1600*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	e.pass(time.Minute)
	e.s.CheckJobHealth(e.ctx)
	if ps, err := e.s.JobProblems(e.ctx, e.admin, JobProblemQuery{All: true, Source: sourceSQLite}); err != nil || len(ps) != 0 {
		t.Fatalf("1.6s write recorded a hold problem: %+v %v", ps, err)
	}

	// Hold #1: 2.4s write transaction -> recorded with count 1.
	if err := holdWriteTxForTest(e.ctx, e.s, 2400*time.Millisecond); err != nil {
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
	if !strings.Contains(holdProb.Detail, "tx_dur=") || !strings.Contains(holdProb.Detail, "caller=") || holdProb.Count != 1 {
		t.Errorf("unexpected hold problem: %+v", holdProb)
	}

	// Subsequent check with no new >2s hold does not increment count.
	e.pass(time.Minute)
	e.s.CheckJobHealth(e.ctx)
	if got := e.problemOf(sourceSQLite, sqliteWriteLockHoldMsg, holdProb.Target); got == nil || got.Count != 1 {
		t.Fatalf("count incremented without new hold: %+v", got)
	}

	// Regression test for 3525.1: after a 2.4s peak, a 0.6s write + 2.1s write
	// in the same interval (shorter than 2.4s peak and average 1.35s < 2s) must
	// still record the 2.1s hold as count 2.
	e.pass(13 * time.Hour)
	if err := holdWriteTxForTest(e.ctx, e.s, 600*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := holdWriteTxForTest(e.ctx, e.s, 2100*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	e.s.CheckJobHealth(e.ctx)
	if got := e.problemOf(sourceSQLite, sqliteWriteLockHoldMsg, holdProb.Target); got == nil || got.Count != 2 {
		t.Fatalf("subsequent >2s hold below earlier peak was missed: %+v", got)
	}

	// Hold #3 past the 24h problemHold makes the sqlite problem persistent,
	// increments ServerStatus.ProblemsPersistent, and alerts admins (3525.22).
	e.pass(12 * time.Hour)
	if err := holdWriteTxForTest(e.ctx, e.s, 2100*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	e.s.CheckJobHealth(e.ctx)
	got := e.problemOf(sourceSQLite, sqliteWriteLockHoldMsg, holdProb.Target)
	if got == nil || got.Count != 3 || !got.Persistent {
		t.Fatalf("recurring sqlite hold did not become persistent: %+v", got)
	}
	st, err := e.s.ServerStatus(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	if st.ProblemsPersistent != 1 {
		t.Errorf("ServerStatus.ProblemsPersistent = %d, want 1", st.ProblemsPersistent)
	}
	if notices := e.serverNotices(e.admin); len(notices) != 1 || !strings.Contains(notices[0], sqliteWriteLockHoldMsg) {
		t.Errorf("expected admin notice for persistent sqlite hold, got %v", notices)
	}

	// Quiet past problemGap clears the problem through normal recovery.
	e.pass(problemGap + time.Hour)
	e.s.CheckJobHealth(e.ctx)
	got = e.problemOf(sourceSQLite, sqliteWriteLockHoldMsg, holdProb.Target)
	if got == nil || got.ClearedAt == nil {
		t.Fatalf("write-lock hold problem did not recover after quiet gap: %+v", got)
	}
}

// SlowCallers branches: pre-hook capture on first check, WAYPOINT_SLOW_STATEMENT=0
// timing-off notice, and WAYPOINT_SLOW_STATEMENT=4s (>2s) delta + avg_tx_dur fallback
// (3594.13, 3606.1, 3606.3).
func TestSQLiteWriteLockPreHookSlowCallers(t *testing.T) {
	t.Run("pre-hook default threshold", func(t *testing.T) {
		e := newEnv(t)
		e.quietLog()
		e.s.started = e.clockNow()

		// Run a >2s write tx BEFORE CheckJobHealth has ever been called.
		if err := holdWriteTxForTest(e.ctx, e.s, 2100*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		e.pass(time.Minute)
		e.s.CheckJobHealth(e.ctx)

		ps, err := e.s.JobProblems(e.ctx, e.admin, JobProblemQuery{All: true, Source: sourceSQLite})
		if err != nil || len(ps) != 1 || ps[0].Message != sqliteWriteLockHoldMsg || ps[0].Count != 1 {
			t.Fatalf("pre-hook SlowCallers branch did not capture >2s hold: %+v %v", ps, err)
		}
		// Next check must not double-count.
		e.pass(time.Minute)
		e.s.CheckJobHealth(e.ctx)
		if p := e.problemOf(sourceSQLite, sqliteWriteLockHoldMsg, ps[0].Target); p == nil || p.Count != 1 {
			t.Fatalf("pre-hook hold double-counted: %+v", p)
		}
	})

	t.Run("WAYPOINT_SLOW_STATEMENT=0 logs once", func(t *testing.T) {
		t.Setenv("WAYPOINT_SLOW_STATEMENT", "0")
		e := newEnv(t)
		var buf bytes.Buffer
		e.s.log = slog.New(&sourceHandler{ledger: e.s.jobs, next: slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})})
		e.s.started = e.clockNow()
		e.s.CheckJobHealth(e.ctx)
		e.pass(time.Minute)
		e.s.CheckJobHealth(e.ctx)
		if n := strings.Count(buf.String(), "SQLite write-lock hold detection disabled"); n != 1 {
			t.Errorf("expected 1 timing-off INFO log, got %d:\n%s", n, buf.String())
		}
	})

	t.Run("WAYPOINT_SLOW_STATEMENT=4s uses SlowCallers delta and avg_tx_dur", func(t *testing.T) {
		t.Setenv("WAYPOINT_SLOW_STATEMENT", "4s")
		e := newEnv(t)
		e.quietLog()
		e.s.started = e.clockNow()
		e.s.CheckJobHealth(e.ctx) // installs hook at 4s; SlowCallers covers (2s, 4s)

		// First hold (2.3s) in (2s, 4s) sets peak Longest via SlowCallers delta.
		if err := holdWriteTxForTest(e.ctx, e.s, 2300*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		e.pass(time.Minute)
		e.s.CheckJobHealth(e.ctx)
		ps, err := e.s.JobProblems(e.ctx, e.admin, JobProblemQuery{All: true, Source: sourceSQLite})
		if err != nil || len(ps) != 1 || ps[0].Count != 1 || !strings.Contains(ps[0].Detail, "tx_dur=") {
			t.Fatalf("first (2s,4s) hold: %+v %v", ps, err)
		}

		// Second hold (2.1s < 2.3s peak) takes the avgDelta branch and logs avg_tx_dur=.
		if err := holdWriteTxForTest(e.ctx, e.s, 2100*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		e.pass(time.Minute)
		e.s.CheckJobHealth(e.ctx)
		p := e.problemOf(sourceSQLite, sqliteWriteLockHoldMsg, ps[0].Target)
		if p == nil || p.Count != 2 || !strings.Contains(p.Detail, "avg_tx_dur=") {
			t.Fatalf("second (2s,4s) hold should record avg_tx_dur= and count 2, got %+v", p)
		}
	})
}

// Sustained high SQLite writer wait ratio records a structured WARN problem
// under source "sqlite" target "writer", while waits below the 500ms floor or
// below the 0.25 ratio do not fire (3525.15, 3525.23).
func TestSQLiteWriteLockWaitRatioRecorded(t *testing.T) {
	e := newEnv(t)
	e.quietLog()
	e.s.started = e.clockNow()
	e.s.CheckJobHealth(e.ctx)

	contend := func(hold time.Duration) time.Duration {
		t.Helper()
		before := e.s.db.W.Stats().WaitDuration
		held := make(chan struct{})
		errs := make(chan error, 2)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			errs <- e.s.write(e.ctx, SystemActor(), func(t *tx) error {
				close(held)
				time.Sleep(hold)
				return nil
			})
		}()
		go func() {
			defer wg.Done()
			<-held
			errs <- e.s.write(e.ctx, SystemActor(), func(t *tx) error {
				var one int
				return t.QueryRowContext(e.ctx, `SELECT 1`).Scan(&one)
			})
		}()
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("contending write failed: %v", err)
			}
		}
		return e.s.db.W.Stats().WaitDuration - before
	}

	// Boundary 1 (3550.2, 3628.4, 3639.2): wait below the 500ms floor with
	// elapsed derived from the measured wait delta (elapsed = 2*dw -> exact
	// ratio 0.50 >= 0.25, blocked only by the 500ms floor). A 25ms hold leaves
	// ~475ms of headroom, and any host stall >= 500ms is absorbed at ratio 0.20
	// (< 0.25) and retried so load spikes cannot flake this boundary.
	var dw time.Duration
	for range 3 {
		dw = contend(25 * time.Millisecond)
		if dw > 0 && dw < sqliteWriteLockMinWait {
			break
		}
		if dw >= sqliteWriteLockMinWait {
			e.pass(dw * 5) // ratio 0.20 < 0.25: absorbs the stalled sample without firing
			e.s.CheckJobHealth(e.ctx)
		}
	}
	if dw <= 0 || dw >= sqliteWriteLockMinWait {
		t.Fatalf("could not observe wait in (0, 500ms) after 3 attempts: last=%s", dw)
	}
	e.pass(dw * 2)
	e.s.CheckJobHealth(e.ctx)
	if p := e.problemOf(sourceSQLite, sqliteWriteLockWaitMsg, "writer"); p != nil {
		t.Fatalf("wait below 500ms floor fired: %+v", p)
	}

	// Boundary 2 (3550.2, 3628.4): wait above 500ms floor (~650ms) with
	// elapsed computed from the measured wait delta so ratio = 1/4.33 ≈ 0.23 < 0.25
	// regardless of host load.
	dw = contend(650 * time.Millisecond)
	if dw < sqliteWriteLockMinWait {
		t.Fatalf("expected wait >= 500ms, got %s", dw)
	}
	e.pass(dw*4 + dw/3)
	e.s.CheckJobHealth(e.ctx)
	if p := e.problemOf(sourceSQLite, sqliteWriteLockWaitMsg, "writer"); p != nil {
		t.Fatalf("wait below 0.25 ratio fired: %+v", p)
	}

	// Above both thresholds (3550.2, 3628.4): elapsed = 3 * dw -> ratio = 0.33 >= 0.25.
	dw = contend(650 * time.Millisecond)
	e.pass(dw * 3)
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
// have been alerted and reminded and recurred unchanged for >7d, without
// clearing them. Covers:
//   - Transient/499/targetless/downtime-inflated/never-alerted exclusions (3525.24)
//   - Waiting for the 7d reminder even when delayed by the 6h cooldown (3525.4)
//   - Lifting system auto-ack if error class changes to non-permanent (3525.5)
//   - Respecting explicit human unack on subsequent checks (3525.6)
func TestAutoAckPermanentErrorRules(t *testing.T) {
	e := newEnv(t)
	e.quietLog()
	e.s.started = e.clockNow()
	e.s.beginServerRun(e.ctx)
	e.s.jobs.declare("forge sync", time.Hour, "")

	emitAll := func() {
		e.runJob("forge sync", time.Hour, func(ctx context.Context) {
			e.s.log.WarnContext(ctx, "repo sync failed", "repo", "Assistant/Tools", "err", errors.New("GET /api/v1/repos/Assistant/Tools/issues: HTTP 404 Not Found"))
			e.s.log.WarnContext(ctx, "repo sync failed", "repo", "Acme/android", "err", errors.New("GET /repos/Acme/android: HTTP 410 Gone"))
			e.s.log.WarnContext(ctx, "repo sync failed", "repo", "acme/flaky", "err", errors.New("HTTP 500 Internal Server Error"))
			e.s.log.WarnContext(ctx, "repo sync failed", "err", errors.New("HTTP 404 Not Found")) // no target
		})
		e.s.log.WarnContext(WithLogSource(e.ctx, SourceRequests), "request failed", "route", "GET /api/v1/tasks", "status", 499)
	}

	// Run through day 1 (27h) so all become persistent and are alerted.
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

	// Run up through day 6 (147h): none may be auto-acked yet.
	for range 10 {
		e.pass(12 * time.Hour)
		emitAll()
		e.s.CheckJobHealth(e.ctx)
	}
	// Five problems are persistent but a digest lists jobDigestMaxItems of them,
	// so the one sorted last (the requests-source 499 streak; problemsToTell
	// orders by source) was left out of the first digest and is told in the
	// next one the 6h cooldown allows (WP-2516): notice #2.
	if persistent := 5; persistent != jobDigestMaxItems+1 {
		t.Fatalf("test assumes exactly one persistent problem beyond the digest cap: 5 problems, jobDigestMaxItems=%d; adjust the notice numbering below", jobDigestMaxItems)
	}
	if got := e.serverNotices(e.admin); len(got) != 2 || !strings.Contains(got[1], "GET /api/v1/tasks") {
		t.Fatalf("expected notice #2 for the problem the first digest left out, got %d: %v", len(got), got)
	}
	for _, tgt := range []string{"Assistant/Tools", "Acme/android"} {
		if p := e.problemOf("forge sync", "repo sync failed", tgt); p == nil || p.AckedAt != nil {
			t.Fatalf("auto-acked too early for %s: %+v", tgt, p)
		}
	}

	// Regression test for 3525.4: advance to t = 194h (1h before 7d reminder
	// at 195h) while keeping the streak continuous, then trigger the 6h
	// cooldown via another startup problem so the 195h reminder is deferred;
	// permanent 404s must NOT be auto-acked until the 7-day reminder is
	// actually sent after the cooldown expires.
	for range 3 {
		e.pass(12 * time.Hour)
		emitAll()
		e.s.CheckJobHealth(e.ctx)
	}
	e.pass(11 * time.Hour) // t = 194h (1h before 7d reminder at 195h)
	e.s.jobs.declare("one-off", 0, "one-off")
	e.runJob("one-off", 0, func(ctx context.Context) {
		e.s.log.WarnContext(ctx, "startup hiccup", "project", "WP", "err", errors.New("500"))
	})
	emitAll()
	e.s.CheckJobHealth(e.ctx) // sends notice #3 for one-off, starts 6h cooldown
	e.pass(2 * time.Hour)     // t = 196h (past 8d streak AND past 7d reminder, inside cooldown)
	emitAll()
	e.s.CheckJobHealth(e.ctx)
	for _, tgt := range []string{"Assistant/Tools", "Acme/android"} {
		if p := e.problemOf("forge sync", "repo sync failed", tgt); p == nil || p.AckedAt != nil {
			t.Fatalf("3525.4: auto-acked %s while 7-day reminder was withheld by cooldown: %+v", tgt, p)
		}
	}

	// Advance past the 6h cooldown: 7d reminder fires (notice #4) AND permanent
	// 404/410 problems are auto-acked right after it.
	e.pass(5 * time.Hour) // t = 201h (7h since notice #3)
	emitAll()
	e.s.CheckJobHealth(e.ctx)
	notices := e.serverNotices(e.admin)
	if len(notices) != 4 || !strings.Contains(notices[3], "still unacknowledged") {
		t.Fatalf("expected 7d reminder notice #4 before auto-ack, got %v", notices)
	}
	for _, tgt := range []string{"Assistant/Tools", "Acme/android"} {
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

	// Regression test for 3525.5: if an auto-acked permanent 404 target starts
	// failing with a non-permanent error (500), the auto-ack is lifted so the
	// new error class is visible and alerted.
	e.pass(7 * time.Hour)
	e.runJob("forge sync", time.Hour, func(ctx context.Context) {
		e.s.log.WarnContext(ctx, "repo sync failed", "repo", "Assistant/Tools", "err", errors.New("HTTP 500 Internal Server Error"))
	})
	e.s.CheckJobHealth(e.ctx)
	if p := e.problemOf("forge sync", "repo sync failed", "Assistant/Tools"); p == nil || p.AckedAt != nil || p.AckReason != "" {
		t.Errorf("3525.5: auto-ack survived error class change to 500: %+v", p)
	}
	if got := e.serverNotices(e.admin); len(got) != 5 || !strings.Contains(got[4], "Assistant/Tools") {
		t.Errorf("3525.5: lifted auto-ack did not alert admins: %v", got)
	}

	// Regression test for 3525.6: if a person explicitly unacks an auto-acked
	// permanent problem, subsequent CheckJobHealth runs must keep it unacked
	// for the rest of the streak.
	urban := e.problemOf("forge sync", "repo sync failed", "Acme/android")
	if urban == nil || urban.AckedAt == nil {
		t.Fatalf("expected Acme/android auto-acked: %+v", urban)
	}
	if _, err := e.s.AckJobProblem(e.ctx, e.admin, urban.ID, ""); err != nil {
		t.Fatal(err)
	}
	e.pass(time.Hour)
	e.runJob("forge sync", time.Hour, func(ctx context.Context) {
		e.s.log.WarnContext(ctx, "repo sync failed", "repo", "Acme/android", "err", errors.New("GET /repos/Acme/android: HTTP 410 Gone"))
	})
	e.s.CheckJobHealth(e.ctx)
	if p := e.problemOf("forge sync", "repo sync failed", "Acme/android"); p == nil || p.AckedAt != nil {
		t.Errorf("3525.6: human unack was reversed by next CheckJobHealth: %+v", p)
	}

	// Pre-existing permanent 404 streak that ALREADY received a 7-day reminder
	// notification auto-acks immediately on upgrade; one whose first alert
	// landed 7d into the streak (e.g., weekly job) with its 7d reminder due and
	// withheld by cooldown must NOT be auto-acked early (3561.1).
	now := e.clockNow()
	e.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count, detail, alerted_at)
		VALUES ('forge sync', 'repo sync failed', 'legacy/missing', 'warn', ?, ?, 512, ?, 512, 'repo=legacy/missing err="HTTP 404 Not Found"', ?)`,
		now.Add(-15*24*time.Hour).UnixMilli(), now.UnixMilli(), now.Add(-15*24*time.Hour).UnixMilli(), now.Add(-2*24*time.Hour).UnixMilli())
	legacy := e.problemOf("forge sync", "repo sync failed", "legacy/missing")
	if legacy == nil {
		t.Fatal("missing legacy/missing row")
	}
	e.exec(`INSERT INTO notifications(user_id, kind, title, body, created_at) VALUES (?, ?, 'reminder', ?, ?)`,
		e.admin.User.ID, NotifyJobs, "Going wrong: #"+strings.TrimSpace(e.one(`SELECT id FROM job_problems WHERE target = 'legacy/missing'`))+" forge sync: repo sync failed (legacy/missing): 500× over 13d, still unacknowledged.", now.Add(-2*24*time.Hour).UnixMilli())

	// 3594.2: a digest where #id is on its first alert while a DIFFERENT
	// problem (#999) carries "still unacknowledged" must NOT satisfy
	// hasReminder for #id.
	e.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count, detail, alerted_at)
		VALUES ('forge sync', 'repo sync failed', 'combined/digest', 'warn', ?, ?, 10, ?, 10, 'repo=combined/digest err="HTTP 404 Not Found"', ?)`,
		now.Add(-8*24*time.Hour).UnixMilli(), now.UnixMilli(), now.Add(-8*24*time.Hour).UnixMilli(), now.Add(-6*24*time.Hour).UnixMilli())
	combinedID := strings.TrimSpace(e.one(`SELECT id FROM job_problems WHERE target = 'combined/digest'`))
	e.exec(`INSERT INTO notifications(user_id, kind, title, body, created_at) VALUES (?, ?, 'digest', ?, ?)`,
		e.admin.User.ID, NotifyJobs, "Going wrong: #"+combinedID+" forge sync: repo sync failed (combined/digest): 3× over 1d; #999 other: boom: 9× over 8d, still unacknowledged. `wp server problems`", now.Add(-6*24*time.Hour).UnixMilli())

	// 3561.1: weekly job with first alert at S+7d (never reminded yet) and
	// reminder now due at S+14d while blocked by a fresh 6h cooldown must NOT
	// be auto-acked until the reminder actually sends.
	e.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count, detail, alerted_at)
		VALUES ('weekly-404', 'repo sync failed', 'weekly/missing', 'warn', ?, ?, 3, ?, 3, 'repo=weekly/missing err="HTTP 404 Not Found"', ?)`,
		now.Add(-14*24*time.Hour).UnixMilli(), now.UnixMilli(), now.Add(-14*24*time.Hour).UnixMilli(), now.Add(-7*24*time.Hour).UnixMilli())
	// Never-alerted permanent 404 past 7d must NOT be auto-acked (3525.24).
	e.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count, detail, alerted_at)
		VALUES ('forge sync', 'repo sync failed', 'never/alerted', 'warn', ?, ?, 100, ?, 100, 'repo=never/alerted err="HTTP 404 Not Found"', NULL)`,
		now.Add(-15*24*time.Hour).UnixMilli(), now.UnixMilli(), now.Add(-15*24*time.Hour).UnixMilli())
	// Downtime inside a streak does not count toward the 7-day auto-ack window
	// (3594.14: include a valid reminder notification so ONLY streak_away_ms
	// blocks auto-ack).
	e.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count, streak_away_ms, detail, alerted_at)
		VALUES ('forge sync', 'repo sync failed', 'down/repo', 'warn', ?, ?, 10, ?, 10, ?, 'repo=down/repo err="HTTP 404 Not Found"', ?)`,
		now.Add(-15*24*time.Hour).UnixMilli(), now.UnixMilli(), now.Add(-15*24*time.Hour).UnixMilli(), (12 * 24 * time.Hour).Milliseconds(), now.Add(-2*24*time.Hour).UnixMilli())
	downID := strings.TrimSpace(e.one(`SELECT id FROM job_problems WHERE target = 'down/repo'`))
	e.exec(`INSERT INTO notifications(user_id, kind, title, body, created_at) VALUES (?, ?, 'reminder', ?, ?)`,
		e.admin.User.ID, NotifyJobs, "Going wrong: #"+downID+" forge sync: repo sync failed (down/repo): 10× over 3d, still unacknowledged. `wp server problems`", now.Add(-2*24*time.Hour).UnixMilli())

	// Trigger CheckJobHealth while inside the 6h cooldown (1h after the
	// Assistant/Tools lifted-ack notice above).
	e.s.CheckJobHealth(e.ctx)
	if p := e.problemOf("forge sync", "repo sync failed", "legacy/missing"); p == nil || p.AckedAt == nil || p.ClearedAt != nil {
		t.Errorf("pre-existing reminded permanent 404 not auto-acked: %+v", p)
	}
	if p := e.problemOf("forge sync", "repo sync failed", "combined/digest"); p == nil || p.AckedAt != nil || p.ClearedAt != nil {
		t.Errorf("3594.2: combined-digest reminder for another problem falsely auto-acked combined/digest: %+v", p)
	}
	if p := e.problemOf("weekly-404", "repo sync failed", "weekly/missing"); p == nil || p.AckedAt != nil || p.ClearedAt != nil {
		t.Errorf("3561.1: weekly permanent 404 was auto-acked before its 7d reminder fired: %+v", p)
	}
	if p := e.problemOf("forge sync", "repo sync failed", "never/alerted"); p == nil || p.AckedAt != nil || p.ClearedAt != nil {
		t.Errorf("3525.24: never-alerted permanent 404 should not be auto-acked: %+v", p)
	}
	if p := e.problemOf("forge sync", "repo sync failed", "down/repo"); p == nil || p.AckedAt != nil || p.ClearedAt != nil {
		t.Errorf("3594.14: downtime-inflated 404 should not be auto-acked even with reminder: %+v", p)
	}

	// Regression test for 3594.8 & 3619.1: when more than jobDigestMaxItems (4)
	// permanent 404s are due for a 7d reminder simultaneously, only the 4
	// displayed in the digest are auto-acked; the 5th (cut by "and N more")
	// stays unacked even if an earlier reminder notification existed in history.
	e2 := newEnv(t)
	e2.quietLog()
	e2.s.started = e2.clockNow()
	tNow := e2.clockNow()
	for _, tgt := range []string{"org/r1", "org/r2", "org/r3", "org/r4", "org/r5"} {
		e2.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count, detail, alerted_at)
			VALUES ('forge sync', 'repo sync failed', ?, 'warn', ?, ?, 20, ?, 20, 'err="HTTP 404 Not Found"', ?)`,
			tgt, tNow.Add(-15*24*time.Hour).UnixMilli(), tNow.UnixMilli(), tNow.Add(-15*24*time.Hour).UnixMilli(), tNow.Add(-8*24*time.Hour).UnixMilli())
	}
	r5ID := strings.TrimSpace(e2.one(`SELECT id FROM job_problems WHERE target = 'org/r5'`))
	e2.exec(`INSERT INTO notifications(user_id, kind, title, body, created_at) VALUES (?, ?, 'old reminder', ?, ?)`,
		e2.admin.User.ID, NotifyJobs, "Going wrong: #"+r5ID+" forge sync: repo sync failed (org/r5): 10× over 8d, still unacknowledged. `wp server problems`", tNow.Add(-8*24*time.Hour).UnixMilli())
	e2.s.CheckJobHealth(e2.ctx)
	for _, tgt := range []string{"org/r1", "org/r2", "org/r3", "org/r4"} {
		if p := e2.problemOf("forge sync", "repo sync failed", tgt); p == nil || p.AckedAt == nil {
			t.Errorf("3594.8: displayed reminder %s was not auto-acked: %+v", tgt, p)
		}
	}
	if p := e2.problemOf("forge sync", "repo sync failed", "org/r5"); p == nil || p.AckedAt != nil {
		t.Errorf("3619.1: truncated 5th reminder org/r5 should not be auto-acked via notice-history fallback when truncated in this pass: %+v", p)
	}
	// Regression test for 3628.1: a subsequent CheckJobHealth run 1 minute later
	// must ALSO keep org/r5 unacked (the older reminder predates alerted_at).
	e2.pass(time.Minute)
	e2.s.CheckJobHealth(e2.ctx)
	if p := e2.problemOf("forge sync", "repo sync failed", "org/r5"); p == nil || p.AckedAt != nil {
		t.Errorf("3628.1: truncated 5th reminder org/r5 was auto-acked on the next CheckJobHealth run via stale history: %+v", p)
	}
}

// Stale non-persistent entries quiet past max(problemGap, 4*period) are
// auto-cleared by clearStaleProblems, slow jobs failing up to 21d apart
// (inside 4*7d = 28d) still reach persistence (3550.1), and stale triage NEVER
// clears active unacknowledged persistent problems (periodic or startup);
// quiet-gap recovery clearing of periodic persistent problems happens only in
// clearProblemsOver once the failure stops recurring (3594.3, 3594.4).
func TestClearStaleNonPersistentNeverClearsUnackedPersistent(t *testing.T) {
	e := newEnv(t)
	e.quietLog()
	e.s.started = e.clockNow()
	e.s.jobs.declare("weekly", 7*24*time.Hour, "")
	e.s.jobs.declare("sync", time.Hour, "")
	e.s.jobs.declare("backfill", 0, "backfill")

	// Weekly job warning #1 (one-off flake that never repeats) and warning #2
	// (fails again 21d later, inside 4*7d=28d, testing 3550.1).
	e.runJob("weekly", 7*24*time.Hour, func(ctx context.Context) {
		e.s.log.WarnContext(ctx, "weekly hiccup", "repo", "acme/one", "err", errors.New("timeout"))
		e.s.log.WarnContext(ctx, "weekly sparse", "repo", "acme/two", "err", errors.New("timeout"))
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

	// Advance 21 days while keeping "sync" recurring; on day 21 "weekly sparse"
	// fails a second time and must still become persistent (3550.1).
	for range 42 {
		e.pass(12 * time.Hour)
		e.runJob("sync", time.Hour, func(ctx context.Context) {
			e.s.log.WarnContext(ctx, "sync failed", "repo", "acme/live", "err", errors.New("500"))
		})
		e.s.CheckJobHealth(e.ctx)
	}
	if p := e.problemOf("weekly", "weekly sparse", "acme/two"); p == nil || p.ClearedAt != nil {
		t.Fatalf("3550.1: weekly problem cleared before second run at 21d: %+v", p)
	}
	e.runJob("weekly", 7*24*time.Hour, func(ctx context.Context) {
		e.s.log.WarnContext(ctx, "weekly sparse", "repo", "acme/two", "err", errors.New("timeout"))
	})
	e.s.CheckJobHealth(e.ctx)
	if p := e.problemOf("weekly", "weekly sparse", "acme/two"); p == nil || !p.Persistent {
		t.Errorf("3550.1: weekly job failing 21d apart did not reach persistence: %+v", p)
	}

	// Advance 8 more days (total 29d > 4*7d = 28d).
	for range 16 {
		e.pass(12 * time.Hour)
		e.runJob("sync", time.Hour, func(ctx context.Context) {
			e.s.log.WarnContext(ctx, "sync failed", "repo", "acme/live", "err", errors.New("500"))
		})
		e.s.CheckJobHealth(e.ctx)
	}

	// Non-persistent stale one-off weekly entry past 28d must be auto-cleared.
	if p := e.problemOf("weekly", "weekly hiccup", "acme/one"); p == nil || p.ClearedAt == nil {
		t.Errorf("stale non-persistent entry was not auto-cleared: %+v", p)
	}
	// Persistent unacknowledged periodic problem must NEVER be auto-cleared.
	if p := e.problemOf("sync", "sync failed", "acme/live"); p == nil || !p.Persistent || p.AckedAt != nil || p.ClearedAt != nil {
		t.Errorf("unacked persistent periodic problem was cleared or acked: %+v", p)
	}
	// Persistent unacknowledged startup problem must NEVER be auto-cleared, even
	// after 29 days with no new occurrences.
	if p := e.problemOf("backfill", "backfill failed", "WP"); p == nil || !p.Persistent || p.AckedAt != nil || p.ClearedAt != nil {
		t.Errorf("unacked persistent startup problem was cleared or acked: %+v", p)
	}

	// Non-persistent entry for a non-job source older than 7d is auto-cleared
	// directly by clearStaleProblems; downtime keeps it open.
	now := e.clockNow()
	e.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count, away_ms)
		VALUES ('weekly', 'weekly with downtime', 'acme/three', 'warn', ?, ?, 1, ?, 1, ?)`,
		now.Add(-30*24*time.Hour).UnixMilli(), now.Add(-30*24*time.Hour).UnixMilli(), now.Add(-30*24*time.Hour).UnixMilli(), (10 * 24 * time.Hour).Milliseconds())
	e.s.CheckJobHealth(e.ctx)
	if p := e.problemOf("weekly", "weekly with downtime", "acme/three"); p == nil || p.ClearedAt != nil {
		t.Errorf("non-persistent entry with downtime was cleared prematurely: %+v", p)
	}
}

// ServerStatus surfaces WP-ADR139's "Reopen when" signal over the last 30 days
// (including open-row window enforcement for 3525.3, auto_acked breakdown for
// 3525.2, and JSON serialization for 3525.14).
func TestServerStatusADR139ProblemNoise(t *testing.T) {
	e := newEnv(t)
	e.quietLog()
	now := e.clockNow()

	checkNoise := func(wantAcked, wantAutoAcked, wantOpen int, wantReopen bool) *ServerStatus {
		t.Helper()
		st, err := e.s.ServerStatus(e.ctx, e.admin)
		if err != nil {
			t.Fatal(err)
		}
		got := st.ProblemNoise
		if got.WindowDays != 30 || got.Acked != wantAcked || got.AutoAcked != wantAutoAcked || got.Open != wantOpen || got.Reopen != wantReopen {
			t.Errorf("ProblemNoise = %+v, want {WindowDays:30 Acked:%d AutoAcked:%d Open:%d Reopen:%v}", got, wantAcked, wantAutoAcked, wantOpen, wantReopen)
		}
		return st
	}

	// Empty table: no noise.
	checkNoise(0, 0, 0, false)

	ms := func(ago time.Duration) int64 { return now.Add(-ago).UnixMilli() }
	// 2 open unacked (recent) + 1 open human-acked (recent) -> not outnumbering.
	e.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count)
		VALUES ('sync', 'err', 'open-1', 'warn', ?, ?, 5, ?, 5),
		       ('sync', 'err', 'open-2', 'warn', ?, ?, 5, ?, 5)`,
		ms(48*time.Hour), ms(time.Hour), ms(48*time.Hour),
		ms(48*time.Hour), ms(time.Hour), ms(48*time.Hour))
	e.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count, acked_at, acked_by, ack_reason)
		VALUES ('sync', 'err', 'acked-1', 'warn', ?, ?, 5, ?, 5, ?, ?, 'known')`,
		ms(5*24*time.Hour), ms(time.Hour), ms(5*24*time.Hour), ms(2*24*time.Hour), e.admin.User.ID)
	checkNoise(1, 0, 2, false)

	// Open rows older than 30 days (both unacked and acked startup rows) must
	// be excluded from the 30-day window (3525.3).
	e.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count)
		VALUES ('old-startup', 'err', 'old-open', 'warn', ?, ?, 1, ?, 1)`,
		ms(45*24*time.Hour), ms(45*24*time.Hour), ms(45*24*time.Hour))
	e.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count, acked_at, acked_by, ack_reason)
		VALUES ('old-startup', 'err', 'old-acked', 'warn', ?, ?, 1, ?, 1, ?, ?, 'ancient')`,
		ms(45*24*time.Hour), ms(45*24*time.Hour), ms(45*24*time.Hour), ms(44*24*time.Hour), e.admin.User.ID)
	checkNoise(1, 0, 2, false)

	// Add 1 more human-acked open problem -> 2 human acked vs 2 open -> equal, Reopen=false.
	e.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count, acked_at, acked_by, ack_reason)
		VALUES ('sync', 'err', 'acked-2', 'warn', ?, ?, 5, ?, 5, ?, ?, 'known')`,
		ms(10*24*time.Hour), ms(time.Hour), ms(10*24*time.Hour), ms(time.Hour), e.admin.User.ID)
	checkNoise(2, 0, 2, false)

	// Regression test for 3648.1 (3594.1): auto-acking one of the 2 open rows
	// moves it from Open (2 -> 1) to AutoAcked (0 -> 1); Open + AutoAcked stays
	// 2, so Reopen MUST remain false without any human action.
	e.exec(`UPDATE job_problems SET acked_at = ?, acked_by = NULL, ack_reason = ? WHERE target = 'open-2'`,
		ms(time.Minute), autoAckPermanentReason)
	checkNoise(2, 1, 1, false)

	// A cleared system auto-ack is excluded from AutoAcked so old cleared
	// auto-acks cannot suppress Reopen.
	e.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count, cleared_at, acked_at, ack_reason)
		VALUES ('sync', 'err', 'auto-cleared', 'warn', ?, ?, 5, ?, 5, ?, ?, ?)`,
		ms(15*24*time.Hour), ms(5*24*time.Hour), ms(15*24*time.Hour), ms(4*24*time.Hour), ms(10*24*time.Hour), autoAckPermanentReason)
	checkNoise(2, 1, 1, false)

	// Add a 3rd human-acked problem cleared 5 days ago (inside 30d window):
	// 3 > (1 open + 1 active auto-acked) -> Reopen=true.
	e.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count, cleared_at, acked_at, acked_by, ack_reason)
		VALUES ('sync', 'err', 'acked-3', 'warn', ?, ?, 5, ?, 5, ?, ?, ?, 'known')`,
		ms(15*24*time.Hour), ms(5*24*time.Hour), ms(15*24*time.Hour), ms(4*24*time.Hour), ms(10*24*time.Hour), e.admin.User.ID)
	st := checkNoise(3, 1, 1, true)

	// Verify JSON serialization exposes the expected problem_noise fields (3525.14).
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		ProblemNoise struct {
			WindowDays int  `json:"window_days"`
			Acked      int  `json:"acked"`
			AutoAcked  int  `json:"auto_acked"`
			Open       int  `json:"open"`
			Reopen     bool `json:"reopen"`
		} `json:"problem_noise"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.ProblemNoise.WindowDays != 30 || decoded.ProblemNoise.Acked != 3 || decoded.ProblemNoise.AutoAcked != 1 || decoded.ProblemNoise.Open != 1 || !decoded.ProblemNoise.Reopen {
		t.Errorf("JSON problem_noise = %+v", decoded.ProblemNoise)
	}

	// Age acked-3 outside the 30-day window: back to 2 human acked vs (1 open + 1 auto-acked) -> Reopen=false.
	e.exec(`UPDATE job_problems SET first_at = ?, last_at = ?, streak_since = ?, cleared_at = ?, acked_at = ? WHERE target = 'acked-3'`,
		ms(45*24*time.Hour), ms(35*24*time.Hour), ms(45*24*time.Hour), ms(34*24*time.Hour), ms(40*24*time.Hour))
	checkNoise(2, 1, 1, false)
}

// Persistent-problem admin notices are rate-limited to at most once per 6h,
// holding back newly persistent problems until the cooldown passes—including
// across server restarts even after the previously alerted problem recovers
// and clears its alerted_at (3525.10).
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

	// Regression test for 3525.10: startup problem alerts, recovers (clearing
	// alerted_at), server restarts 2h later, and a second startup problem fires.
	// Persisted notifications must still enforce the 6h cooldown.
	e.pass(7 * time.Hour)
	s2.jobs.declare("boot-a", 0, "boot-a")
	s2.jobs.declare("boot-b", 0, "boot-b")
	s2.untracedJob(e.ctx, "boot-a", 0, func(ctx context.Context) {
		s2.log.WarnContext(ctx, "boot failed", "project", "WP", "err", errors.New("boom"))
	})
	s2.CheckJobHealth(e.ctx) // Notice #3 for boot-a
	if got = e.serverNotices(e.admin); len(got) != 3 {
		t.Fatalf("expected notice #3 for boot-a, got %v", got)
	}
	// Clean run recovers boot-a and clears alerted_at on job_problems.
	e.pass(time.Hour)
	s2.untracedJob(e.ctx, "boot-a", 0, func(context.Context) {})
	s2.CheckJobHealth(e.ctx) // Notice #4 (recovery)
	// Also clear alerted_at on sync rows to simulate only boot-a having been alerted.
	e.exec(`UPDATE job_problems SET alerted_at = NULL`)
	e.pass(time.Hour) // 2h after Notice #3
	s3 := e.restart()
	s3.jobs.declare("boot-b", 0, "boot-b")
	s3.untracedJob(e.ctx, "boot-b", 0, func(ctx context.Context) {
		s3.log.WarnContext(ctx, "boot b failed", "project", "WP", "err", errors.New("boom"))
	})
	s3.CheckJobHealth(e.ctx)
	if got = e.serverNotices(e.admin); len(got) != 4 {
		t.Fatalf("3525.10: cooldown lost after recovery + restart: %v", got)
	}
	e.pass(5 * time.Hour) // 7h after Notice #3 -> cooldown elapsed
	s3.CheckJobHealth(e.ctx)
	if got = e.serverNotices(e.admin); len(got) != 5 || !strings.Contains(got[4], "boot b failed") {
		t.Fatalf("expected boot-b notice after cooldown elapsed, got %v", got)
	}
}

// Stale non-persistent clears and cooldown deferrals emit INFO-level log lines
// at the server's default log level (3561.4, 3561.5).
func TestJobHealthObservabilityLogs(t *testing.T) {
	e := newEnv(t)
	var buf bytes.Buffer
	e.s.log = slog.New(&sourceHandler{ledger: e.s.jobs, next: slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})})
	e.s.started = e.clockNow()
	e.s.jobs.declare("sync", time.Hour, "")
	e.s.jobs.declare("boot-1", 0, "boot-1")
	e.s.jobs.declare("boot-2", 0, "boot-2")

	// Non-persistent warning that goes quiet past problemGap -> stale clear logs INFO.
	e.runJob("sync", time.Hour, func(ctx context.Context) {
		e.s.log.WarnContext(ctx, "one-off warning", "repo", "acme/stale", "err", errors.New("timeout"))
	})
	e.s.CheckJobHealth(e.ctx)
	e.pass(problemGap + time.Hour)
	e.s.CheckJobHealth(e.ctx)
	if !strings.Contains(buf.String(), "job health: auto-cleared stale non-persistent problems") {
		t.Errorf("expected INFO log for stale non-persistent clear, got:\n%s", buf.String())
	}

	// Startup problem 1 alerts, then startup problem 2 is deferred by 6h cooldown -> logs INFO once.
	buf.Reset()
	e.runJob("boot-1", 0, func(ctx context.Context) {
		e.s.log.WarnContext(ctx, "boot one", "project", "WP", "err", errors.New("boom"))
	})
	e.s.CheckJobHealth(e.ctx)
	e.pass(time.Hour)
	e.runJob("boot-2", 0, func(ctx context.Context) {
		e.s.log.WarnContext(ctx, "boot two", "project", "WP", "err", errors.New("boom"))
	})
	e.s.CheckJobHealth(e.ctx)
	e.pass(time.Minute)
	e.s.CheckJobHealth(e.ctx)
	if n := strings.Count(buf.String(), "job health: persistent problem notice deferred by cooldown"); n != 1 {
		t.Errorf("expected exactly 1 INFO deferral log for the cooldown window, got %d:\n%s", n, buf.String())
	}
}

// Concurrent CheckJobHealth, ServerStatus, >2s slow write holds, and contending
// database writes must succeed without errors or data races, record the slow
// hold finding, and respect notice cadence (3525.14, 3594.15, 3606.4).
func TestCheckJobHealthConcurrentWithWrites(t *testing.T) {
	e := newEnv(t)
	e.quietLog()
	e.s.started = e.clockNow()
	e.s.CheckJobHealth(e.ctx)

	var wg sync.WaitGroup
	errs := make(chan error, 128)

	// One goroutine holds a >2s write transaction to exercise the slow-handler
	// pendingHolds path and writer contention concurrently with CheckJobHealth.
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := holdWriteTxForTest(e.ctx, e.s, 2100*time.Millisecond); err != nil {
			errs <- err
		}
	}()

	for range 3 {
		wg.Add(3)
		go func() {
			defer wg.Done()
			for range 6 {
				e.s.CheckJobHealth(e.ctx)
			}
		}()
		go func() {
			defer wg.Done()
			for range 6 {
				st, err := e.s.ServerStatus(e.ctx, e.admin)
				if err != nil {
					errs <- err
				} else if st.ProblemNoise.WindowDays != 30 {
					errs <- errors.New("unexpected ProblemNoise.WindowDays")
				}
			}
		}()
		go func() {
			defer wg.Done()
			for range 6 {
				if err := e.s.write(e.ctx, SystemActor(), func(t *tx) error {
					time.Sleep(5 * time.Millisecond)
					var one int
					return t.QueryRowContext(e.ctx, `SELECT 1`).Scan(&one)
				}); err != nil {
					errs <- err
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent operation failed: %v", err)
	}

	e.pass(time.Minute)
	e.s.CheckJobHealth(e.ctx)
	ps, err := e.s.JobProblems(e.ctx, e.admin, JobProblemQuery{All: true, Source: sourceSQLite})
	if err != nil {
		t.Fatal(err)
	}
	foundHold := false
	for _, p := range ps {
		if p.Message == sqliteWriteLockHoldMsg && p.Count >= 1 {
			foundHold = true
		}
	}
	if !foundHold {
		t.Errorf("expected concurrent >2s write hold to be recorded, got %+v", ps)
	}
	if notices := e.serverNotices(e.admin); len(notices) != 0 {
		t.Errorf("single hold within 24h should not alert admins, got %v", notices)
	}
}

// TestAutoAckRotatesTruncatedPermanent404AndEmpty409Repos proves WP-2516:
// (1) HTTP 409 "Git Repository is empty." and "no such repo" are classified as
// permanent errors, and (2) when >4 permanent errors are due for reminder at
// once, truncated entries keep their old alerted_at instead of being silenced
// for 7 more days, so they rotate into the next digest after the 6h cooldown
// and auto-ack cleanly.
func TestAutoAckRotatesTruncatedPermanent404AndEmpty409Repos(t *testing.T) {
	e := newEnv(t)
	e.quietLog()
	e.s.started = e.clockNow()
	now := e.clockNow()
	targets := []struct {
		src, msg, target, detail string
	}{
		{"CI history re-tier", "CI history re-tier: read runs", "r1/gone", `err="GET /repos/r1/gone/actions/runs: HTTP 404"`},
		{"CI history re-tier", "CI history re-tier: read runs", "r2/gone", `err="GET /repos/r2/gone/actions/runs: HTTP 404"`},
		{"CI history re-tier", "CI history re-tier: read runs", "r3/gone", `err="GET /repos/r3/gone/actions/runs: HTTP 404"`},
		{"CI history re-tier", "CI history re-tier: read runs", "r4/gone", `err="GET /repos/r4/gone/actions/runs: HTTP 404"`},
		{"instruction history backfill", "instruction history backfill", "Assistant/Tools", `err="GET /repos/Assistant/Tools/commits: HTTP 409 {\"message\":\"Git Repository is empty.\"}"`},
		{"merged branches", "branch sweep skipped: the forge has no such repo", "acme/infrastructure", `err="read the default branch: no such repo"`},
	}
	for _, x := range targets {
		e.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count, detail, alerted_at)
			VALUES (?, ?, ?, 'warn', ?, ?, 20, ?, 20, ?, ?)`,
			x.src, x.msg, x.target, now.Add(-15*24*time.Hour).UnixMilli(), now.UnixMilli(),
			now.Add(-15*24*time.Hour).UnixMilli(), x.detail, now.Add(-8*24*time.Hour).UnixMilli())
	}

	// Pass 1: first 4 displayed in digest and auto-acked; 5th & 6th truncated
	// and left unacked WITHOUT bumping their alerted_at.
	e.s.CheckJobHealth(e.ctx)
	for _, x := range targets[:4] {
		if p := e.problemOf(x.src, x.msg, x.target); p == nil || p.AckedAt == nil {
			t.Fatalf("pass 1: %s should be auto-acked: %+v", x.target, p)
		}
	}
	for _, x := range targets[4:] {
		if p := e.problemOf(x.src, x.msg, x.target); p == nil || p.AckedAt != nil {
			t.Fatalf("pass 1: truncated %s should remain unacked: %+v", x.target, p)
		}
	}

	// 1 minute later (inside 6h cooldown): truncated items stay unacked.
	e.pass(time.Minute)
	e.s.CheckJobHealth(e.ctx)
	for _, x := range targets[4:] {
		if p := e.problemOf(x.src, x.msg, x.target); p == nil || p.AckedAt != nil {
			t.Fatalf("cooldown: truncated %s should remain unacked: %+v", x.target, p)
		}
	}

	// After the 6h cooldown (NOT 7 days!), the remaining 2 rotate into the
	// digest and auto-ack immediately.
	e.pass(adminNoticeCooldown)
	e.s.CheckJobHealth(e.ctx)
	for _, x := range targets[4:] {
		if p := e.problemOf(x.src, x.msg, x.target); p == nil || p.AckedAt == nil {
			t.Fatalf("after 6h cooldown: %s should rotate in and auto-ack: %+v", x.target, p)
		}
	}
}

// TestServerStatusProblemsSnapshotMatchesCounts proves WP-2516: ServerStatus
// evaluates out.Problems and ProblemsOpen/ProblemsPersistent from one
// consistent read snapshot at the same timestamp, even when a problem sits
// right on the problemHold persistence boundary or after saveJobHealth.
func TestServerStatusProblemsSnapshotMatchesCounts(t *testing.T) {
	e := newEnv(t)
	e.quietLog()
	now := e.clockNow()
	// Seed 2 persistent unacked problems, 1 acknowledged persistent problem,
	// and 1 non-persistent open problem.
	ms := func(ago time.Duration) int64 { return now.Add(-ago).UnixMilli() }
	e.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count)
		VALUES ('sync', 'err', 'p1', 'warn', ?, ?, 5, ?, 5),
		       ('sync', 'err', 'p2', 'warn', ?, ?, 5, ?, 5),
		       ('sync', 'err', 'fresh', 'warn', ?, ?, 1, ?, 1)`,
		ms(problemHold), ms(time.Hour), ms(problemHold),
		ms(48*time.Hour), ms(time.Hour), ms(48*time.Hour),
		ms(time.Hour), ms(time.Minute), ms(time.Hour))
	e.exec(`INSERT INTO job_problems(source, message, target, level, first_at, last_at, count, streak_since, streak_count, acked_at, acked_by, ack_reason)
		VALUES ('sync', 'err', 'acked', 'warn', ?, ?, 5, ?, 5, ?, ?, 'expected')`,
		ms(48*time.Hour), ms(time.Hour), ms(48*time.Hour), ms(time.Hour), e.admin.User.ID)

	st, err := e.s.ServerStatus(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	listedPersUnack := 0
	for _, p := range st.Problems {
		if p.Persistent && p.AckedAt == nil {
			listedPersUnack++
		}
	}
	if st.ProblemsOpen != 4 || st.ProblemsPersistent != 2 || listedPersUnack != st.ProblemsPersistent {
		t.Fatalf("status open=%d persistent=%d listedPersUnack=%d (want 4, 2, 2)", st.ProblemsOpen, st.ProblemsPersistent, listedPersUnack)
	}
}
