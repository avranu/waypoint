package core

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestAuditLandingAndProgressQueryPlans proves that auditLandingChance and
// auditProgress use the narrow partial index runner_jobs_audit_finished (and
// runner_jobs_prune for the CLI-less fallback) instead of scanning all done/
// failed rows via runner_jobs_state with a temp B-tree sort (WP-2888).
func TestAuditLandingAndProgressQueryPlans(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	now := e.s.nowMS()

	// Populate runner_jobs with realistic skew: mostly non-audit jobs plus
	// recent done/failed audit jobs so ANALYZE reflects production cardinality.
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
	for i := range 1500 {
		end := now - int64(i)*int64(time.Minute/time.Millisecond)
		if _, err := stmt.ExecContext(e.ctx, e.admin.User.ID, JobCommand, "claude", "done", "manual", "{}", end-5000, end-4000, end); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	for i := range 120 {
		end := now - int64(i)*int64(time.Hour/time.Millisecond)
		state, res := "done", "{}"
		if i%4 == 0 {
			state = "failed"
			if i%8 == 0 {
				res = `{"gateway_error":"no_model_at_bar"}`
			} else {
				res = `{"gateway_error":"server"}`
			}
		}
		if _, err := stmt.ExecContext(e.ctx, e.admin.User.ID, JobAudit, GatewayCLI, state, auditSource, res, end-60000, end-50000, end); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	explain := func(name, query string, args ...any) string {
		t.Helper()
		rows, err := e.s.db.R.QueryContext(e.ctx, "EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatalf("%s: EXPLAIN failed: %v\nSQL: %s", name, err, query)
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
			args:    []any{GatewayCLI, cutoff, gatewayNoModelAtBar},
			wantIdx: "runner_jobs_audit_finished",
			forbid:  []string{"runner_jobs_state", "SCAN runner_jobs", "USE TEMP B-TREE FOR ORDER BY"},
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
			args:    []any{JobAudit, prepAgentSource, cutoff},
			wantIdx: "runner_jobs_prune",
			forbid:  []string{"runner_jobs_state", "SCAN runner_jobs"},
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
		}
	}
}

// TestAuditLandingChanceCacheAndInvalidation verifies auditLandingChance
// semantics (including malformed-JSON safety), short-TTL reuse across polling
// ticks, immediate invalidation when an audit runner job finishes, and
// thread-safety under concurrent callers (WP-2888).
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

	// Finishing a non-audit job must NOT invalidate the audit landing cache.
	cmdJobRes, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, created_at, started_at)
		VALUES (?, ?, 'cmd', 'claude', '{}', 'running', 60, 'manual', ?, ?)`,
		e.admin.User.ID, JobCommand, now.Add(-time.Minute).UnixMilli(), now.Add(-time.Minute).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	cmdJobID, _ := cmdJobRes.LastInsertId()
	if err := e.s.write(e.ctx, SystemActor(), func(t *tx) error {
		return t.finishRunnerJob(e.ctx, cmdJobID, "done", nil, nil, "")
	}); err != nil {
		t.Fatal(err)
	}
	oAfterCmd := e.s.auditLandingChance(e.ctx, audit, nil, withinTTL.Add(reviewAuditPatience).UnixMilli(), withinTTL.UnixMilli())
	if !oAfterCmd.known || oAfterCmd.in != 8 || oAfterCmd.runs != 10 {
		t.Fatalf("after non-audit job finish: auditLandingChance = %+v, want cached in=8 runs=10", oAfterCmd)
	}

	// Once TTL elapses, auditLandingChance refreshes and sees the 12 slow runs (8 of 22).
	pastTTL := now.Add(auditLandingCacheTTL + time.Second)
	o3 := e.s.auditLandingChance(e.ctx, audit, nil, pastTTL.Add(reviewAuditPatience).UnixMilli(), pastTTL.UnixMilli())
	if !o3.known || o3.in != 8 || o3.runs != 22 || !o3.unlikely() {
		t.Fatalf("refreshed auditLandingChance after TTL = %+v, want known=true in=8 runs=22 unlikely=true", o3)
	}

	// Now finish a real audit job via finishRunnerJob (emitting EvRunnerJobFinished):
	// cache must invalidate immediately even within TTL.
	now = pastTTL
	auditJobRes, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, created_at, started_at)
		VALUES (?, ?, 'audit', ?, '{}', 'running', 3600, ?, ?, ?)`,
		e.admin.User.ID, JobAudit, GatewayCLI, auditSource, now.Add(-20*time.Minute).UnixMilli(), now.Add(-20*time.Minute).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	auditJobID, _ := auditJobRes.LastInsertId()
	if err := e.s.write(e.ctx, SystemActor(), func(t *tx) error {
		return t.finishRunnerJob(e.ctx, auditJobID, "done", nil, []byte(`{}`), "")
	}); err != nil {
		t.Fatal(err)
	}
	// Still within TTL of pastTTL, but invalidation forces a fresh read (now 9 of 23).
	soon := pastTTL.Add(time.Second)
	o4 := e.s.auditLandingChance(e.ctx, audit, nil, soon.Add(reviewAuditPatience).UnixMilli(), soon.UnixMilli())
	if !o4.known || o4.in != 9 || o4.runs != 23 {
		t.Fatalf("after audit job finish: auditLandingChance = %+v, want refreshed in=9 runs=23", o4)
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
				o := e.s.auditLandingChance(e.ctx, audit, queuedJob, soon.Add(reviewAuditPatience).UnixMilli(), soon.UnixMilli())
				if !o.known || o.runs != 23 {
					errs <- fmt.Sprintf("g=%d i=%d: got %+v, want runs=23", id, i, o)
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
