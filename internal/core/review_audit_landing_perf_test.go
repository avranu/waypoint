package core

import (
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestAuditLandingAndProgressQueryPlans proves that auditLandingChance (both
// recent runs and queued-ahead count) and auditProgress (both by-CLI and
// all-CLI fallback) use the narrow covering partial indexes
// runner_jobs_audit_finished and runner_jobs_audit_queued with ZERO main-table
// column reads — even after ANALYZE on an audit-dominant table with out-of-
// window rows and a no_model_at_bar outage burst (WP-2888).
func TestAuditLandingAndProgressQueryPlans(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	now := e.s.nowMS()

	// Populate runner_jobs with an audit-dominant skew (70% gateway audits,
	// including out-of-window 20d-old rows and a 400-row no_model_at_bar outage
	// burst) so ANALYZE would flip an unpinned query to a reverse-PK table scan.
	tx, err := e.s.db.W.BeginTx(e.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.PrepareContext(e.ctx, `INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at)
		VALUES (?, ?, 'job', ?, '{}', ?, 3600, ?, ?, ?, ?, ?)`)
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	for i := range 900 {
		end := now - int64(i)*int64(time.Minute/time.Millisecond)
		if _, err := stmt.ExecContext(e.ctx, e.admin.User.ID, JobCommand, "claude", "done", "manual", "{}", end-5000, end-4000, end); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	// Out-of-window historical gateway audits (20-28 days ago).
	twentyDays := (20 * 24 * time.Hour).Milliseconds()
	for i := range 1500 {
		end := now - twentyDays - int64(i)*int64(time.Minute/time.Millisecond)
		if _, err := stmt.ExecContext(e.ctx, e.admin.User.ID, JobAudit, GatewayCLI, "done", auditSource, "{}", end-60000, end-50000, end); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	// Recent qualifying gateway audits.
	for i := range 200 {
		end := now - int64(i+500)*int64(time.Minute/time.Millisecond)
		state, res := "done", "{}"
		if i%5 == 0 {
			state, res = "failed", `{"gateway_error":"server"}`
		}
		if _, err := stmt.ExecContext(e.ctx, e.admin.User.ID, JobAudit, GatewayCLI, state, auditSource, res, end-60000, end-50000, end); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	// Newest 400 rows are a gateway no_model_at_bar outage burst.
	for i := range 400 {
		end := now - int64(i+1)*int64(time.Second/time.Millisecond)
		if _, err := stmt.ExecContext(e.ctx, e.admin.User.ID, JobAudit, GatewayCLI, "failed", auditSource, `{"gateway_error":"no_model_at_bar"}`, end-5000, end-4000, end); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	// Queued gateway audits for the queued-ahead count query.
	for i := range 12 {
		at := now - int64(12-i)*1000
		if _, err := stmt.ExecContext(e.ctx, e.admin.User.ID, JobAudit, GatewayCLI, "queued", auditSource, nil, at, nil, nil); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	var maxQueuedID int64
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT max(id) FROM runner_jobs WHERE state = 'queued'`).Scan(&maxQueuedID); err != nil {
		t.Fatal(err)
	}

	explain := func(name, query string, args ...any) string {
		t.Helper()
		rows, err := e.s.db.R.QueryContext(e.ctx, "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatalf("%s: EXPLAIN QUERY PLAN failed: %v\nSQL: %s", name, err, query)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatalf("%s: scan: %v", name, err)
			}
			lines = append(lines, detail)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("%s: rows: %v", name, err)
		}
		return strings.Join(lines, "\n  ")
	}

	assertZeroMainTableReads := func(name, query string, args ...any) {
		t.Helper()
		rows, err := e.s.db.R.QueryContext(e.ctx, "EXPLAIN "+query, args...)
		if err != nil {
			t.Fatalf("%s: EXPLAIN failed: %v\nSQL: %s", name, err, query)
		}
		defer rows.Close()
		for rows.Next() {
			var addr, p1, p2, p3 int
			var opcode string
			var p4, p5, comment sql.NullString
			if err := rows.Scan(&addr, &opcode, &p1, &p2, &p3, &p4, &p5, &comment); err != nil {
				t.Fatalf("%s: scan opcode: %v", name, err)
			}
			// Cursor 0 is always the main runner_jobs table B-tree; any Column
			// opcode on cursor 0 would trigger a DeferredSeek into main-table pages.
			if opcode == "Column" && p1 == 0 {
				t.Errorf("%s: bytecode reads main table cursor 0 (addr=%d col=%d); expected 100%% index-covered plan", name, addr, p2)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("%s: opcode rows: %v", name, err)
		}
	}

	cutoff := now - reviewStatsSpan.Milliseconds()
	cases := []struct {
		name    string
		query   string
		args    []any
		wantIdx string
		forbid  []string
	}{
		{
			name:    "auditLandingChance",
			query:   sqlAuditLandingRuns,
			args:    []any{GatewayCLI, cutoff},
			wantIdx: "runner_jobs_audit_finished",
			forbid:  []string{"runner_jobs_state", "SCAN runner_jobs", "USE TEMP B-TREE FOR ORDER BY"},
		},
		{
			name:    "auditLandingAhead",
			query:   sqlAuditLandingAhead,
			args:    []any{GatewayCLI, maxQueuedID},
			wantIdx: "runner_jobs_audit_queued",
			forbid:  []string{"runner_jobs_state", "SCAN runner_jobs", "INTEGER PRIMARY KEY", "runner_jobs_queue"},
		},
		{
			name:    "auditProgress_by_cli",
			query:   sqlAuditProgressRunsByCLI,
			args:    []any{GatewayCLI, cutoff},
			wantIdx: "runner_jobs_audit_finished",
			forbid:  []string{"runner_jobs_state", "SCAN runner_jobs", "USE TEMP B-TREE FOR ORDER BY"},
		},
		{
			name:    "auditProgress_all_clis",
			query:   sqlAuditProgressRunsAll,
			args:    []any{cutoff},
			wantIdx: "runner_jobs_audit_finished",
			forbid:  []string{"runner_jobs_state", "runner_jobs_prune", "SCAN runner_jobs\n"},
		},
	}

	for _, phase := range []string{"before_analyze", "after_analyze"} {
		if phase == "after_analyze" {
			if _, err := e.s.db.W.ExecContext(e.ctx, `ANALYZE`); err != nil {
				t.Fatal(err)
			}
		}
		for _, tc := range cases {
			plan := explain(phase+"/"+tc.name, tc.query, tc.args...)
			if !strings.Contains(plan, tc.wantIdx) {
				t.Errorf("%s/%s: plan missing index %q:\n  %s", phase, tc.name, tc.wantIdx, plan)
			}
			for _, bad := range tc.forbid {
				if strings.Contains(plan, bad) {
					t.Errorf("%s/%s: plan contains forbidden %q:\n  %s", phase, tc.name, bad, plan)
				}
			}
			assertZeroMainTableReads(phase+"/"+tc.name, tc.query, tc.args...)
		}
	}
}

// TestAuditLandingChanceCacheAndInvalidation verifies auditLandingChance
// semantics (including malformed-JSON safety), short-TTL reuse across polling
// ticks, selective invalidation (invalidating on done/non-refusal failed audits
// while ignoring non-audit, prep_agent, cancelled, and no_model_at_bar jobs),
// deterministic auditLandingGen stale-write rejection, and concurrency safety
// (WP-2888).
func TestAuditLandingChanceCacheAndInvalidation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	now := time.Date(2026, 12, 26, 5, 0, 0, 0, time.UTC)
	e.s.SetClock(func() time.Time { return now })

	insertJob := func(kind, state string, took time.Duration, result string, end time.Time) int64 {
		t.Helper()
		endMS := end.UnixMilli()
		startMS := endMS - took.Milliseconds()
		res, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at)
			VALUES (?, ?, 'job', ?, '{}', ?, 3600, ?, ?, ?, ?, ?)`,
			e.admin.User.ID, kind, GatewayCLI, state, auditSource, result, startMS, startMS, endMS)
		if err != nil {
			t.Fatal(err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	finishNewJob := func(kind, source, state string, result []byte) int64 {
		t.Helper()
		res, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, created_at, started_at)
			VALUES (?, ?, 'job', ?, '{}', 'running', 3600, ?, ?, ?)`,
			e.admin.User.ID, kind, GatewayCLI, source, now.Add(-20*time.Minute).UnixMilli(), now.Add(-20*time.Minute).UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		if err := e.s.write(e.ctx, SystemActor(), func(t *tx) error {
			return t.finishRunnerJob(e.ctx, id, state, nil, result, "")
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}

	// 8 fast done runs + 10 no_model_at_bar refusals (excluded) + 2 malformed-JSON
	// failed runs (counted as failures without aborting json_extract).
	for i := range reviewerMinRuns {
		insertJob(JobAudit, "done", 30*time.Minute, `{}`, now.Add(-time.Duration(i+1)*time.Hour))
	}
	for i := range 10 {
		insertJob(JobAudit, "failed", 15*time.Second, `{"gateway_error":"no_model_at_bar"}`, now.Add(-time.Duration(i+1)*time.Minute))
	}
	insertJob(JobAudit, "failed", 20*time.Second, `not-valid-json`, now.Add(-20*time.Minute))
	insertJob(JobAudit, "failed", 25*time.Second, ``, now.Add(-25*time.Minute))

	audit := &CodeAudit{ID: 1, Models: []string{GatewayCLI + "/audit"}}
	deadline := now.Add(reviewAuditPatience).UnixMilli()

	// Cold read populates cache: 8 of 10 recent runs ended in time (chance = 0.8).
	o1 := e.s.auditLandingChance(e.ctx, audit, nil, deadline, now.UnixMilli())
	if !o1.known || o1.in != 8 || o1.runs != 10 {
		t.Fatalf("cold auditLandingChance = %+v, want known=true in=8 runs=10", o1)
	}

	// Insert 12 slow (90m) done rows directly via SQL; within auditLandingCacheTTL
	// the cached sample must be reused without hitting runner_jobs again.
	for i := range 12 {
		insertJob(JobAudit, "done", 90*time.Minute, `{}`, now.Add(-time.Duration(i+1)*time.Second))
	}
	withinTTL := now.Add(auditLandingCacheTTL / 2)
	o2 := e.s.auditLandingChance(e.ctx, audit, nil, withinTTL.Add(reviewAuditPatience).UnixMilli(), withinTTL.UnixMilli())
	if !o2.known || o2.in != 8 || o2.runs != 10 {
		t.Fatalf("cached auditLandingChance within TTL = %+v, want cached in=8 runs=10", o2)
	}

	// Non-audit, prep_agent, cancelled, and no_model_at_bar finished jobs must
	// NOT bust the audit landing cache during outages or routine churn.
	finishNewJob(JobCommand, "manual", "done", nil)
	finishNewJob(JobAudit, prepAgentSource, "done", []byte(`{}`))
	finishNewJob(JobAudit, auditSource, "cancelled", nil)
	finishNewJob(JobAudit, auditSource, "failed", []byte(`{"gateway_error":"no_model_at_bar"}`))
	oAfterIgnored := e.s.auditLandingChance(e.ctx, audit, nil, withinTTL.Add(reviewAuditPatience).UnixMilli(), withinTTL.UnixMilli())
	if !oAfterIgnored.known || oAfterIgnored.in != 8 || oAfterIgnored.runs != 10 {
		t.Fatalf("after ignored job finishes: auditLandingChance = %+v, want cached in=8 runs=10", oAfterIgnored)
	}

	// Once TTL elapses, auditLandingChance refreshes and sees the 12 slow runs (8 of 22).
	pastTTL := now.Add(auditLandingCacheTTL + time.Second)
	o3 := e.s.auditLandingChance(e.ctx, audit, nil, pastTTL.Add(reviewAuditPatience).UnixMilli(), pastTTL.UnixMilli())
	if !o3.known || o3.in != 8 || o3.runs != 22 || !o3.unlikely() {
		t.Fatalf("refreshed auditLandingChance after TTL = %+v, want known=true in=8 runs=22 unlikely=true", o3)
	}

	// Finishing a qualifying audit job via finishRunnerJob (emitting
	// EvRunnerJobFinished) must invalidate the cache immediately even within TTL.
	now = pastTTL
	auditJobID := finishNewJob(JobAudit, auditSource, "done", []byte(`{}`))
	soon := pastTTL.Add(time.Second)
	o4 := e.s.auditLandingChance(e.ctx, audit, nil, soon.Add(reviewAuditPatience).UnixMilli(), soon.UnixMilli())
	if !o4.known || o4.in != 9 || o4.runs != 23 {
		t.Fatalf("after audit job finish: auditLandingChance = %+v, want refreshed in=9 runs=23", o4)
	}

	// Deterministic auditLandingGen check: if an invalidation happens while a DB
	// query is in flight, the in-flight query must NOT store its pre-invalidation
	// sample into the cache.
	e.s.invalidateAuditLandingCache()
	now = soon.Add(time.Second)
	var hooked bool
	e.s.onAuditLandingQuery = func() {
		if hooked {
			return
		}
		hooked = true
		// Insert a fast done job and invalidate mid-flight before the first
		// query writes back to s.auditLandingCache.
		insertJob(JobAudit, "done", 15*time.Minute, `{}`, now)
		e.s.invalidateAuditLandingCache()
	}
	oInFlight := e.s.auditLandingChance(e.ctx, audit, nil, now.Add(reviewAuditPatience).UnixMilli(), now.UnixMilli())
	e.s.onAuditLandingQuery = nil
	if !oInFlight.known || oInFlight.in != 9 || oInFlight.runs != 23 {
		t.Fatalf("in-flight pre-invalidation sample = %+v, want in=9 runs=23", oInFlight)
	}
	// The very next call within TTL must NOT see a stale cached entry from the
	// invalidated in-flight read; it must query fresh and see 10 of 24.
	oFresh := e.s.auditLandingChance(e.ctx, audit, nil, now.Add(reviewAuditPatience).UnixMilli(), now.UnixMilli())
	if !oFresh.known || oFresh.in != 10 || oFresh.runs != 24 {
		t.Fatalf("post-invalidation sample = %+v, want fresh in=10 runs=24 (stale write leaked into cache)", oFresh)
	}

	// Concurrent callers with queued jobs + invalidations must be race-free.
	queuedJob := &RunnerJobInfo{ID: auditJobID + 100, State: "queued"}
	queuedJob.needs.cli = GatewayCLI
	var wg sync.WaitGroup
	errs := make(chan string, 16)
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 20 {
				if id == 0 && i%5 == 0 {
					e.s.invalidateAuditLandingCache()
				}
				o := e.s.auditLandingChance(e.ctx, audit, queuedJob, now.Add(reviewAuditPatience).UnixMilli(), now.UnixMilli())
				if !o.known || o.runs != 24 {
					errs <- fmt.Sprintf("g=%d i=%d: got %+v, want runs=24", id, i, o)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}
}
