package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/testevidence"
)

func TestRunnerLogChunksAndCompatibility(t *testing.T) {
	e := newEnv(t)
	r := e.runner(e.admin, "box", nil)
	j := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("echo hi", "/work")})
	w := e.poll(e.admin, r, RunnerPoll{})
	if w.Job == nil || w.Job.ID != j.ID {
		t.Fatalf("expected job %d, got %+v", j.ID, w.Job)
	}

	// Stream multiple chunks including multi-byte UTF-8 and overlapping retry offsets.
	ack, err := e.s.AppendRunnerLog(e.ctx, e.admin, j.ID, 0, "héllo\n")
	if err != nil {
		t.Fatalf("append 1: %v", err)
	}
	want1 := int64(len("héllo\n")) // 7 bytes
	if ack.Size != want1 {
		t.Fatalf("ack1 size = %d, want %d", ack.Size, want1)
	}
	// Exact duplicate retry at offset 0.
	ack, err = e.s.AppendRunnerLog(e.ctx, e.admin, j.ID, 0, "héllo\n")
	if err != nil || ack.Size != want1 {
		t.Fatalf("dup retry: ack=%+v err=%v", ack, err)
	}
	// Partial overlap retry starting mid-chunk.
	ack, err = e.s.AppendRunnerLog(e.ctx, e.admin, j.ID, 3, "llo\nworld🌍\n")
	if err != nil {
		t.Fatalf("append 2: %v", err)
	}
	wantFull := "héllo\nworld🌍\n"
	if ack.Size != int64(len(wantFull)) {
		t.Fatalf("ack2 size = %d, want %d", ack.Size, len(wantFull))
	}

	// Verify runner_jobs.log_size is NOT updated during AppendRunnerLog.
	var storedSize int64
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT log_size FROM runner_jobs WHERE id = ?`, j.ID).Scan(&storedSize); err != nil {
		t.Fatal(err)
	}
	if storedSize != 0 {
		t.Fatalf("runner_jobs.log_size written during streaming: got %d, want 0", storedSize)
	}
	// Verify legacy runner_job_logs.text remains empty.
	var legacyText string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT text FROM runner_job_logs WHERE job_id = ?`, j.ID).Scan(&legacyText); err != nil {
		t.Fatal(err)
	}
	if legacyText != "" {
		t.Fatalf("runner_job_logs.text written during streaming: %q", legacyText)
	}

	// GetRunnerJob returns live LogSize and exact byte slices from any logFrom.
	for _, from := range []int64{0, 1, 3, want1, want1 + 2, int64(len(wantFull))} {
		info, err := e.s.GetRunnerJob(e.ctx, e.admin, j.ID, from)
		if err != nil {
			t.Fatalf("GetRunnerJob(from=%d): %v", from, err)
		}
		if info.LogSize != int64(len(wantFull)) {
			t.Fatalf("LogSize(from=%d) = %d, want %d", from, info.LogSize, len(wantFull))
		}
		wantSlice := wantFull[from:]
		if info.Log == nil || *info.Log != wantSlice || info.LogFrom != from || info.LogEnd != int64(len(wantFull)) {
			t.Fatalf("from=%d: got log=%q [%d..%d], want %q [%d..%d]", from, derefStr(info.Log), info.LogFrom, info.LogEnd, wantSlice, from, len(wantFull))
		}
	}

	// readStepJob tail reads chunked logs (and trims to jobTailBytes).
	sj, err := e.s.stepJobByID(e.ctx, j.ID)
	if err != nil || sj == nil {
		t.Fatalf("stepJobByID = %v, %v", sj, err)
	}
	if sj.Tail != wantFull {
		t.Fatalf("stepJobByID tail = %q, want %q", sj.Tail, wantFull)
	}

	// FinishRunnerJob syncs final log_size to runner_jobs.
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, j.ID, RunnerFinish{State: "done"}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT log_size FROM runner_jobs WHERE id = ?`, j.ID).Scan(&storedSize); err != nil {
		t.Fatal(err)
	}
	if storedSize != int64(len(wantFull)) {
		t.Fatalf("finished runner_jobs.log_size = %d, want %d", storedSize, len(wantFull))
	}

	// Test mixed legacy + chunked job and tail > 4096 bytes.
	j2 := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("echo mix", "/work")})
	w2 := e.poll(e.admin, r, RunnerPoll{})
	if w2.Job == nil || w2.Job.ID != j2.ID {
		t.Fatalf("expected job %d", j2.ID)
	}
	legacyPrefix := strings.Repeat("L", 3000)
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE runner_job_logs SET text = ? WHERE job_id = ?`, legacyPrefix, j2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE runner_jobs SET log_size = ? WHERE id = ?`, len(legacyPrefix), j2.ID); err != nil {
		t.Fatal(err)
	}
	chunkA := strings.Repeat("A", 1500)
	chunkB := strings.Repeat("B", 1000)
	if ack, err := e.s.AppendRunnerLog(e.ctx, e.admin, j2.ID, int64(len(legacyPrefix)), chunkA); err != nil || ack.Size != 4500 {
		t.Fatalf("mixed append A: ack=%+v err=%v", ack, err)
	}
	if ack, err := e.s.AppendRunnerLog(e.ctx, e.admin, j2.ID, 4500, chunkB); err != nil || ack.Size != 5500 {
		t.Fatalf("mixed append B: ack=%+v err=%v", ack, err)
	}
	mixedWant := legacyPrefix + chunkA + chunkB
	for _, from := range []int64{0, 2500, 3000, 4000, 5000} {
		info, err := e.s.GetRunnerJob(e.ctx, e.admin, j2.ID, from)
		if err != nil {
			t.Fatalf("mixed GetRunnerJob(%d): %v", from, err)
		}
		if info.LogSize != 5500 || *info.Log != mixedWant[from:] {
			t.Fatalf("mixed from=%d: size=%d len=%d", from, info.LogSize, len(*info.Log))
		}
	}
	sj2, err := e.s.stepJobByID(e.ctx, j2.ID)
	if err != nil || sj2.Tail != mixedWant[len(mixedWant)-jobTailBytes:] {
		t.Fatalf("mixed tail mismatch: got len=%d err=%v", len(sj2.Tail), err)
	}
	// Also test tail spanning legacy + short chunk (< jobTailBytes total in chunks).
	j3 := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("echo span", "/work")})
	_ = e.poll(e.admin, r, RunnerPoll{})
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE runner_job_logs SET text = ? WHERE job_id = ?`, "OLD_HEAD", j3.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE runner_jobs SET log_size = 8 WHERE id = ?`, j3.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AppendRunnerLog(e.ctx, e.admin, j3.ID, 8, "_NEW_TAIL"); err != nil {
		t.Fatal(err)
	}
	sj3, err := e.s.stepJobByID(e.ctx, j3.ID)
	if err != nil || sj3.Tail != "OLD_HEAD_NEW_TAIL" {
		t.Fatalf("spanning tail = %q, want %q (err=%v)", sj3.Tail, "OLD_HEAD_NEW_TAIL", err)
	}

	// Test 1 MB truncation cap on chunked streaming.
	j4 := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("yes", "/work")})
	_ = e.poll(e.admin, r, RunnerPoll{})
	big := strings.Repeat("x", 300<<10)
	var off int64
	var truncated bool
	for range 5 {
		ack, err := e.s.AppendRunnerLog(e.ctx, e.admin, j4.ID, off, big)
		if err != nil {
			t.Fatal(err)
		}
		off = ack.Size
		if ack.Truncated {
			truncated = true
		}
	}
	if !truncated {
		t.Fatal("expected truncation at 1 MB")
	}
	info4, err := e.s.GetRunnerJob(e.ctx, e.admin, j4.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(*info4.Log, logTruncated) || info4.LogSize != int64(len(*info4.Log)) {
		t.Fatalf("truncated log size=%d len=%d suffixOK=%v", info4.LogSize, len(*info4.Log), strings.HasSuffix(*info4.Log, logTruncated))
	}
}

func derefStr(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func TestCheckRunnersBatchedPrune(t *testing.T) {
	e := newEnv(t)
	now := e.clockNow()
	oldFin := now.Add(-runnerKeepJobs - time.Hour).UnixMilli()
	freshFin := now.Add(-time.Hour).UnixMilli()

	// Insert 250 expired finished jobs (> batch size 200) with 1250 log chunks
	// (> chunk batch 1000), 3 recent finished jobs, 1 running job.
	tx, err := e.s.db.W.BeginTx(e.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 250 {
		res, err := tx.ExecContext(e.ctx, `INSERT INTO runner_jobs(owner_id, kind, title, state, input, timeout, created_at, finished_at)
			VALUES (?, 'command', ?, 'done', '{}', 600, ?, ?)`, e.admin.User.ID, fmt.Sprintf("old-%d", i), oldFin-1000, oldFin)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		// Five chunks a job: 1250 in all, more than one chunk-prune batch.
		for off := range 5 {
			if _, err := tx.ExecContext(e.ctx, `INSERT INTO runner_job_log_chunks(job_id, offset, text) VALUES (?, ?, 'ok')`, id, off*2); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i := range 3 {
		res, err := tx.ExecContext(e.ctx, `INSERT INTO runner_jobs(owner_id, kind, title, state, input, timeout, created_at, finished_at)
			VALUES (?, 'command', ?, 'done', '{}', 600, ?, ?)`, e.admin.User.ID, fmt.Sprintf("fresh-%d", i), freshFin-1000, freshFin)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		if _, err := tx.ExecContext(e.ctx, `INSERT INTO runner_job_log_chunks(job_id, offset, text) VALUES (?, 0, 'kept')`, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(e.ctx, `INSERT INTO runner_jobs(owner_id, kind, title, state, input, created_at, started_at, timeout)
		VALUES (?, 'command', 'still-running', 'running', '{}', ?, ?, 3600)`, e.admin.User.ID, now.UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	e.s.CheckRunners(e.ctx)

	var remaining, chunks int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM runner_jobs`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM runner_job_log_chunks`).Scan(&chunks); err != nil {
		t.Fatal(err)
	}
	if remaining != 4 || chunks != 3 {
		t.Fatalf("after batched prune: remaining jobs=%d (want 4), log chunks=%d (want the 3 fresh jobs')", remaining, chunks)
	}
}

func TestPruneCIEvidenceBatched(t *testing.T) {
	e := newEnv(t)
	f := e.forge("forgejo", "https://git.example", false)
	now := e.clockNow()
	oldAt := now.Add(-evidenceKeep - time.Hour).UnixMilli()
	freshAt := now.Add(-time.Hour).UnixMilli()

	tx, err := e.s.db.W.BeginTx(e.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	// 550 expired rows + 5 fresh rows in ci_tests/ci_test_runs, ci_job_packages, ci_coverage.
	for i := range 555 {
		at := oldAt
		if i >= 550 {
			at = freshAt
		}
		res, err := tx.ExecContext(e.ctx, `INSERT INTO ci_tests(forge_id, repo, package, name) VALUES (?, 'me/app', 'pkg', ?)`,
			f.ID, fmt.Sprintf("Test%d", i))
		if err != nil {
			t.Fatal(err)
		}
		tid, _ := res.LastInsertId()
		if _, err := tx.ExecContext(e.ctx, `INSERT INTO ci_test_runs(test_id, task_id, sha, outcome, ms, at) VALUES (?, ?, 'abc', 'pass', 10, ?)`,
			tid, i+1, at); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(e.ctx, `INSERT INTO ci_job_packages(forge_id, repo, task_id, package, outcome, ms, at) VALUES (?, 'me/app', ?, 'pkg', 'ok', 10, ?)`,
			f.ID, i+1, at); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(e.ctx, `INSERT INTO ci_coverage(forge_id, repo, sha, files, stmts, covered, updated_at) VALUES (?, 'me/app', ?, X'0102', 10, 8, ?)`,
			f.ID, fmt.Sprintf("sha-%d", i), at); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	e.s.pruneCIEvidence(e.ctx)

	count := func(q string) int {
		t.Helper()
		var n int
		if err := e.s.db.R.QueryRowContext(e.ctx, q).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	if n := count(`SELECT count(*) FROM ci_test_runs`); n != 5 {
		t.Fatalf("ci_test_runs = %d, want 5", n)
	}
	if n := count(`SELECT count(*) FROM ci_tests`); n != 5 {
		t.Fatalf("ci_tests = %d, want 5", n)
	}
	if n := count(`SELECT count(*) FROM ci_job_packages`); n != 5 {
		t.Fatalf("ci_job_packages = %d, want 5", n)
	}
	if n := count(`SELECT count(*) FROM ci_coverage WHERE files IS NOT NULL`); n != 5 {
		t.Fatalf("ci_coverage non-null files = %d, want 5", n)
	}
	if n := count(`SELECT count(*) FROM ci_coverage`); n != 555 {
		t.Fatalf("ci_coverage total rows = %d, want 555", n)
	}
}

func TestIngestUsageOTLPDedup(t *testing.T) {
	e := newEnv(t)
	now := e.clockNow()
	nowMS := now.UnixMilli()
	uid := e.admin.User.ID

	// Seed OTLP rows for s1 and s2, plus an expired usage_chunks row.
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, kind, via, messages, input, output, cache_write_5m, cache_write_1h, cache_read)
		VALUES (?, ?, 'otel', 's1', 'r', 'm', 'main', 'otlp', 5, 100, 50, 0, 0, 0),
		       (?, ?, 'otel', 's2', 'r', 'm', 'main', 'otlp', 3, 60, 30, 0, 0, 0)`,
		uid, hourStart(nowMS), uid, hourStart(nowMS)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO tool_hours(user_id, hour, machine, session, repo, model, kind, tool, detail, via, calls)
		VALUES (?, ?, 'otel', 's1', 'r', '', 'builtin', 'Bash', '', 'otlp', 2)`,
		uid, hourStart(nowMS)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO permission_events(user_id, at, machine, session, repo, model, tool, detail, reason, source, excerpt, via)
		VALUES (?, ?, 'otel', 's1', 'r', '', 'Bash', '', 'rejected', 'user', '', 'otlp')`,
		uid, nowMS); err != nil {
		t.Fatal(err)
	}
	oldChunkAt := now.Add(-usageChunkKeep - 24*time.Hour).UnixMilli()
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO usage_chunks(user_id, id, created_at) VALUES (?, 'ancient-chunk', ?)`, uid, oldChunkAt); err != nil {
		t.Fatal(err)
	}

	// Build 30 chunks, including 2 duplicate IDs, over two OTLP sessions.
	chunks := make([]UsageChunk, 0, 30)
	for i := range 28 {
		sess := "s1"
		if i%2 == 1 {
			sess = "s2"
		}
		chunks = append(chunks, UsageChunk{
			ID: fmt.Sprintf("chunk-%02d", i),
			Messages: []UsageMessageRow{{
				Hour:    nowMS,
				Session: sess,
				Repo:    "me/app",
				Model:   "claude-sonnet",
				N:       1,
				Input:   10,
				Output:  5,
			}},
		})
	}
	chunks = append(chunks,
		UsageChunk{ID: "chunk-00", Messages: []UsageMessageRow{{Hour: nowMS, Session: "s1", Model: "claude-sonnet", N: 99}}},
		UsageChunk{ID: "chunk-27", Messages: []UsageMessageRow{{Hour: nowMS, Session: "s2", Model: "claude-sonnet", N: 99}}},
	)

	inv := []UsageInventoryItem{{Kind: "skill", Name: "go-test"}}
	res, err := e.s.IngestUsage(e.ctx, e.admin, UsageIngest{
		Machine:   "devbox",
		Version:   "1.2.3",
		Chunks:    chunks,
		Inventory: &inv,
		Parsed:    100,
		Skipped:   2,
		Unknown:   map[string]int64{"weird": 1},
	})
	if err != nil {
		t.Fatalf("IngestUsage: %v", err)
	}
	if res.Accepted != 28 || res.Duplicate != 2 {
		t.Fatalf("res = %+v, want Accepted=28 Duplicate=2", res)
	}

	// Verify OTLP rows for s1 and s2 were dropped and transcript sums equal 28 messages total.
	var otlpLeft, transcriptMsgs, ancientLeft, invCount int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM usage_hours WHERE user_id = ? AND via = 'otlp'`, uid).Scan(&otlpLeft); err != nil {
		t.Fatal(err)
	}
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT coalesce(sum(messages), 0) FROM usage_hours WHERE user_id = ? AND via = 'transcript'`, uid).Scan(&transcriptMsgs); err != nil {
		t.Fatal(err)
	}
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM usage_chunks WHERE user_id = ? AND id = 'ancient-chunk'`, uid).Scan(&ancientLeft); err != nil {
		t.Fatal(err)
	}
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM usage_inventory WHERE user_id = ? AND machine = 'devbox'`, uid).Scan(&invCount); err != nil {
		t.Fatal(err)
	}
	if otlpLeft != 0 || transcriptMsgs != 28 || ancientLeft != 0 || invCount != 1 {
		t.Fatalf("otlpLeft=%d transcriptMsgs=%d ancientLeft=%d invCount=%d", otlpLeft, transcriptMsgs, ancientLeft, invCount)
	}

	// Re-uploading only duplicates must not increment usage_machines.parsed.
	res2, err := e.s.IngestUsage(e.ctx, e.admin, UsageIngest{
		Machine: "devbox",
		Chunks:  []UsageChunk{{ID: "chunk-00"}},
		Parsed:  50,
	})
	if err != nil || res2.Accepted != 0 || res2.Duplicate != 1 {
		t.Fatalf("dup-only upload: res=%+v err=%v", res2, err)
	}
	var parsed int64
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT parsed FROM usage_machines WHERE user_id = ? AND machine = 'devbox'`, uid).Scan(&parsed); err != nil {
		t.Fatal(err)
	}
	if parsed != 100 {
		t.Fatalf("parsed after dup-only upload = %d, want 100", parsed)
	}
}

func TestApplyLinkStateSkipsUnchangedWrite(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "Links", "")
	iss := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Link test"})
	linkURL := "https://git.example/me/app/pulls/42"

	t0 := e.clockNow().UnixMilli()
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, synced_at, created_at)
		VALUES (?, 'forgejo', 'pull', ?, 'me/app', 42, 'Fix bug', 'open', ?, ?)`, iss.ID, linkURL, t0, t0); err != nil {
		t.Fatal(err)
	}

	// Unchanged state + title + non-null synced_at -> skip write (synced_at stays t0).
	e.setClock(e.clockNow().Add(5 * time.Minute))
	e.s.applyLinkState(e.ctx, linkURL, &ForgeItem{IsPR: true, Number: 42, Title: "Fix bug", State: "open"})
	var synced sql.NullInt64
	var title, state string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT title, state, synced_at FROM external_links WHERE url = ?`, linkURL).Scan(&title, &state, &synced); err != nil {
		t.Fatal(err)
	}
	if !synced.Valid || synced.Int64 != t0 {
		t.Fatalf("unchanged sync bumped synced_at: got %v, want %d", synced, t0)
	}

	// Changed title -> updates title and synced_at.
	e.setClock(e.clockNow().Add(5 * time.Minute))
	t2 := e.clockNow().UnixMilli()
	e.s.applyLinkState(e.ctx, linkURL, &ForgeItem{IsPR: true, Number: 42, Title: "Fix bug v2", State: "open"})
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT title, state, synced_at FROM external_links WHERE url = ?`, linkURL).Scan(&title, &state, &synced); err != nil {
		t.Fatal(err)
	}
	if title != "Fix bug v2" || !synced.Valid || synced.Int64 != t2 {
		t.Fatalf("title change: title=%q synced=%v want %d", title, synced, t2)
	}

	// NULL synced_at with same state + title -> populates synced_at.
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE external_links SET synced_at = NULL WHERE url = ?`, linkURL); err != nil {
		t.Fatal(err)
	}
	e.setClock(e.clockNow().Add(5 * time.Minute))
	t3 := e.clockNow().UnixMilli()
	e.s.applyLinkState(e.ctx, linkURL, &ForgeItem{IsPR: true, Number: 42, Title: "Fix bug v2", State: "open"})
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT synced_at FROM external_links WHERE url = ?`, linkURL).Scan(&synced); err != nil {
		t.Fatal(err)
	}
	if !synced.Valid || synced.Int64 != t3 {
		t.Fatalf("null synced_at not populated: got %v want %d", synced, t3)
	}

	// State change -> updates state and synced_at.
	e.setClock(e.clockNow().Add(5 * time.Minute))
	t4 := e.clockNow().UnixMilli()
	e.s.applyLinkState(e.ctx, linkURL, &ForgeItem{IsPR: true, Number: 42, Title: "Fix bug v2", State: "merged"})
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT state, synced_at FROM external_links WHERE url = ?`, linkURL).Scan(&state, &synced); err != nil {
		t.Fatal(err)
	}
	if state != "merged" || !synced.Valid || synced.Int64 != t4 {
		t.Fatalf("state change: state=%q synced=%v want %d", state, synced, t4)
	}
}

func TestCIEvidenceAndJobPackagesAndNoteCITasks(t *testing.T) {
	e := newEnv(t)
	f := e.forge("forgejo", "https://git.example", false)
	nowMS := e.clockNow().UnixMilli()

	// keepTestRuns: reverse-ordered tests + idempotent re-insert + changed outcome update.
	j := evidenceJob{task: 101, sha: "deadbeef", ref: "main", event: "push", onDefault: true, at: nowMS}
	tests := []testevidence.Test{
		{Package: "pkg/z", Name: "TestZ", Outcome: "pass", Ms: 50},
		{Package: "pkg/a", Name: "TestA", Outcome: "pass", Ms: 10},
		{Package: "pkg/m", Name: "TestM", Outcome: "fail", Ms: 25},
	}
	if err := e.s.keepTestRuns(e.ctx, f.ID, "me/app", j, tests); err != nil {
		t.Fatal(err)
	}
	// Idempotent re-insert.
	if err := e.s.keepTestRuns(e.ctx, f.ID, "me/app", j, tests); err != nil {
		t.Fatal(err)
	}
	// Update one outcome.
	tests[2].Outcome = "pass"
	tests[2].Ms = 30
	if err := e.s.keepTestRuns(e.ctx, f.ID, "me/app", j, tests); err != nil {
		t.Fatal(err)
	}
	var outcome string
	var ms int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT r.outcome, r.ms FROM ci_test_runs r JOIN ci_tests t ON t.id = r.test_id WHERE t.name = 'TestM' AND r.task_id = 101`).Scan(&outcome, &ms); err != nil {
		t.Fatal(err)
	}
	if outcome != "pass" || ms != 30 {
		t.Fatalf("updated test run = (%q, %d), want (pass, 30)", outcome, ms)
	}

	// keepJobPackages: 120 packages (> batch size 90) + idempotent re-insert + update.
	pkgs := make([]jobPackage, 120)
	for i := range pkgs {
		pkgs[i] = jobPackage{pkg: fmt.Sprintf("internal/p%03d", i), outcome: "ok", ms: int64(100 + i)}
	}
	if err := e.s.keepJobPackages(e.ctx, f.ID, "me/app", j, pkgs); err != nil {
		t.Fatal(err)
	}
	if err := e.s.keepJobPackages(e.ctx, f.ID, "me/app", j, pkgs); err != nil {
		t.Fatal(err)
	}
	pkgs[5].outcome = "timeout"
	pkgs[5].limitMs = 60000
	pkgs[5].running = []string{"TestSlow"}
	if err := e.s.keepJobPackages(e.ctx, f.ID, "me/app", j, pkgs); err != nil {
		t.Fatal(err)
	}
	var pkgCount int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM ci_job_packages WHERE forge_id = ? AND task_id = 101`, f.ID).Scan(&pkgCount); err != nil {
		t.Fatal(err)
	}
	var pkgOut, pkgRun string
	var pkgLim int64
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT outcome, limit_ms, running FROM ci_job_packages WHERE forge_id = ? AND task_id = 101 AND package = 'internal/p005'`, f.ID).Scan(&pkgOut, &pkgLim, &pkgRun); err != nil {
		t.Fatal(err)
	}
	if pkgCount != 120 || pkgOut != "timeout" || pkgLim != 60000 || pkgRun != "TestSlow" {
		t.Fatalf("ci_job_packages: count=%d p005=(%q,%d,%q)", pkgCount, pkgOut, pkgLim, pkgRun)
	}

	// noteCITasks: batches updates in one tx and skips unchanged rows.
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO ci_job_usage(forge_id, task_id, host, container, job, role, started_at, reported_at)
		VALUES (?, 501, 'h1', 'c1', 'backend', 'job', ?, ?), (?, 502, 'h1', 'c2', 'web', 'job', ?, ?)`,
		f.ID, nowMS, nowMS, f.ID, nowMS, nowMS); err != nil {
		t.Fatal(err)
	}
	snap := &ciSnapshot{
		repos: []*ciRepoData{{
			ref: ciRepoRef{forge: f, repo: "me/app"},
			hist: &ciHistory{tasks: []ActionTask{
				{ID: 501, WorkflowID: "ci.yml", Name: "backend", Status: "success"},
				{ID: 502, WorkflowID: "ci.yml", Name: "web", Status: "running"},
			}},
		}},
	}
	e.s.noteCITasks(e.ctx, snap)
	var repo501, st501, repo502, st502 string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT repo, status FROM ci_job_usage WHERE forge_id = ? AND task_id = 501`, f.ID).Scan(&repo501, &st501); err != nil {
		t.Fatal(err)
	}
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT repo, status FROM ci_job_usage WHERE forge_id = ? AND task_id = 502`, f.ID).Scan(&repo502, &st502); err != nil {
		t.Fatal(err)
	}
	if repo501 != "me/app" || st501 != "success" || repo502 != "me/app" || st502 != "" {
		t.Fatalf("noteCITasks: 501=(%q,%q) 502=(%q,%q)", repo501, st501, repo502, st502)
	}
	// Repeat call is a clean no-op.
	e.s.noteCITasks(e.ctx, snap)
}

func TestContentionAndDoctorQueryPlans(t *testing.T) {
	e := newEnv(t)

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
		plan := strings.Join(lines, "\n  ")
		t.Logf("EXPLAIN %s:\n  %s", name, plan)
		return plan
	}

	cases := []struct {
		name    string
		query   string
		args    []any
		wantIdx []string
		forbid  []string
	}{
		{
			name: "doctorStrandedAudits_candidates",
			query: `SELECT a.id FROM code_audits a
				WHERE a.status = 'done' AND a.requeued_as IS NULL AND a.pr_id IS NULL
				  AND a.purpose NOT IN (?, ?)
				  AND (a.target = 'branch' OR (a.purpose IN (?, ?, ?) AND a.pr_id IS NULL))
				  AND coalesce(a.finished_at, a.created_at) >= ?
				  AND coalesce(a.finished_at, a.created_at) <= ?
				  AND EXISTS (SELECT 1 FROM code_audit_findings f WHERE f.audit_id = a.id AND ` + findingToDoSQL + `)
				ORDER BY a.id`,
			args:    []any{AuditFootprint, AuditObjective, AuditReview, AuditCheck, AuditStageReview, int64(1), int64(100)},
			wantIdx: []string{"code_audits_done_no_pr_time"},
			forbid:  []string{"SCAN a", "SCAN code_audits"},
		},
		{
			name: "strandedAuditPRDoneOrActive",
			query: `SELECT id, state, superseded_at, head_sha, coalesce(merged_at, closed_at, 0)
				FROM pull_requests
				WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND head_ref = ?
				ORDER BY id DESC`,
			args:    []any{int64(1), "me/app", "feat"},
			wantIdx: []string{"pull_requests_forge_repo_head"},
			forbid:  []string{"SCAN pull_requests"},
		},
		{
			name: "strandedAuditSuperseded_branch",
			query: `SELECT n.request_key, n.purpose FROM code_audits n
				WHERE n.target = 'branch' AND n.forge_id = ? AND n.repo = ? COLLATE NOCASE AND n.ref = ? AND n.id > ?
				  AND n.status IN (?, ?, ?) AND n.purpose NOT IN (?, ?)`,
			args:    []any{int64(1), "me/app", "feat", int64(10), AuditQueued, AuditRunning, AuditDone, AuditFootprint, AuditObjective},
			wantIdx: []string{"code_audits_repo_ref"},
			forbid:  []string{"SCAN n", "SCAN code_audits"},
		},
		{
			name: "strandedAuditSuperseded_pr",
			query: `SELECT n.request_key, n.purpose FROM pull_requests pr
				JOIN code_audits n ON n.pr_id = pr.id
				WHERE pr.forge_id = ? AND pr.repo = ? COLLATE NOCASE AND pr.head_ref = ?
				  AND n.id > ? AND n.target = 'pr'
				  AND n.forge_id = ? AND n.repo = ? COLLATE NOCASE
				  AND n.status IN (?, ?, ?) AND n.purpose NOT IN (?, ?)`,
			args:    []any{int64(1), "me/app", "feat", int64(10), int64(1), "me/app", AuditQueued, AuditRunning, AuditDone, AuditFootprint, AuditObjective},
			wantIdx: []string{"pull_requests_forge_repo_head", "code_audits_pr"},
			forbid:  []string{"SCAN pr", "SCAN pull_requests", "SCAN n", "SCAN code_audits"},
		},
		{
			name: "strandedAuditSessionIdle_branch",
			query: `SELECT id, last_seen_at FROM agent_sessions
				WHERE ended_at IS NULL AND state != ? AND repo = ? COLLATE NOCASE AND branch = ?`,
			args:    []any{SessionEnded, "me/app", "feat"},
			wantIdx: []string{"agent_sessions_live_repo_branch"},
			forbid:  []string{"SCAN agent_sessions"},
		},
		{
			name: "strandedAuditSessionIdle_issue_union",
			query: `SELECT x.id, x.last_seen_at FROM agent_sessions x
				WHERE x.ended_at IS NULL AND x.state != ? AND x.issue_id = ?
				UNION
				SELECT x.id, x.last_seen_at FROM agent_runs r
				JOIN agent_sessions x ON x.id = r.session_id
				WHERE r.issue_id = ? AND r.ended_at IS NULL AND x.ended_at IS NULL AND x.state != ?`,
			args:    []any{SessionEnded, int64(1), int64(1), SessionEnded},
			wantIdx: []string{"agent_sessions_live_issue", "agent_runs_open_issue"},
			forbid:  []string{"SCAN x", "SCAN agent_sessions", "SCAN r", "SCAN agent_runs"},
		},
		{
			name:    "strandedAuditSessionIdle_delivered",
			query:   `SELECT max(delivered_at) FROM session_messages WHERE session_id = ? AND delivered_at IS NOT NULL`,
			args:    []any{int64(1)},
			wantIdx: []string{"session_messages_delivered"},
			forbid:  []string{"SCAN session_messages"},
		},
		{
			name: "timeLimitFindings",
			query: `SELECT h.forge_id, h.repo, c.name, c.url, c.log FROM ci_checks c JOIN ci_heads h ON h.id = c.head_id
				WHERE c.state = 'failed' AND c.updated_at >= ? AND c.log LIKE '%unable to copy%'`,
			args:    []any{int64(1)},
			wantIdx: []string{"ci_checks_failed_updated"},
			forbid:  []string{"SCAN c", "SCAN ci_checks"},
		},
		{
			name: "ciLimitsOf_jobs",
			query: `SELECT workflow, name, tier, status, ended_at - started_at FROM ci_jobs
				WHERE forge_id = ? AND repo = ? AND ended_at >= ? AND started_at > 0 AND ended_at > started_at
				  AND status IN ('success', 'failure', 'cancelled')`,
			args:    []any{int64(1), "me/app", int64(1)},
			wantIdx: []string{"ci_jobs_repo_ended"},
			forbid:  []string{"SCAN ci_jobs"},
		},
		{
			name: "ciLimitsOf_packages",
			query: `SELECT j.workflow, j.name, j.tier, p.package, p.outcome, p.ms, p.limit_ms, p.running
				FROM ci_job_packages p JOIN ci_jobs j ON j.forge_id = p.forge_id AND j.repo = p.repo AND j.task_id = p.task_id
				WHERE p.forge_id = ? AND p.repo = ? AND p.at >= ? ORDER BY p.at`,
			args:    []any{int64(1), "me/app", int64(1)},
			wantIdx: []string{"ci_job_packages_at"},
			forbid:  []string{"SCAN p", "SCAN ci_job_packages", "SCAN j", "SCAN ci_jobs"},
		},
		{
			name: "RescueStrandedBranches",
			query: `WITH recent_children AS MATERIALIZED (
					SELECT c.forge_id, c.repo, c.base_ref,
					       coalesce(c.merged_at, c.updated_at) AS merged_at,
					       coalesce(c.opened_at, c.created_at) AS opened_at
					FROM pull_requests c
					WHERE c.state = 'merged'
					  AND coalesce(c.merged_at, c.updated_at) >= ?
					  AND c.base_ref != ''
					  AND EXISTS (
						SELECT 1 FROM project_repos r
						WHERE r.forge_id = c.forge_id AND r.repo = c.repo COLLATE NOCASE AND r.bots = 1
					  )
				),
				recent_bases AS (
					SELECT forge_id, min(repo) AS repo, base_ref AS branch, max(merged_at) AS latest_child
					FROM recent_children
					GROUP BY forge_id, lower(repo), base_ref
				),
				latest_parent AS (
					SELECT p.forge_id, p.repo, p.head_ref, p.base_ref, p.number,
					       coalesce(p.merged_at, p.updated_at) AS merged_at,
					       rb.latest_child,
					       ROW_NUMBER() OVER (PARTITION BY p.forge_id, lower(p.repo), p.head_ref, p.base_ref ORDER BY coalesce(p.merged_at, p.updated_at) DESC, p.id DESC) AS rn,
					       COUNT(*) OVER (PARTITION BY p.forge_id, lower(p.repo), p.head_ref) AS promotions
					FROM recent_bases rb
					JOIN pull_requests p
					  ON p.forge_id = rb.forge_id AND p.repo = rb.repo COLLATE NOCASE AND p.head_ref = rb.branch
					WHERE p.state = 'merged'
					  AND p.head_ref != '' AND p.base_ref != '' AND p.head_ref != p.base_ref
					  AND (p.head_repo = '' OR p.head_repo = p.repo COLLATE NOCASE)
				)
				SELECT lp.forge_id, lp.repo, lp.head_ref, lp.base_ref, lp.number, lp.merged_at, lp.latest_child
				FROM latest_parent lp
				WHERE lp.rn = 1
				  AND lp.promotions < 2
				  AND EXISTS (
					SELECT 1 FROM recent_children c
					WHERE c.forge_id = lp.forge_id AND c.repo = lp.repo COLLATE NOCASE
					  AND c.base_ref = lp.head_ref
					  AND c.merged_at > lp.merged_at
					  AND c.opened_at <= lp.merged_at
				  )
				  AND NOT EXISTS (
					SELECT 1 FROM pull_requests o
					WHERE o.forge_id = lp.forge_id AND o.repo = lp.repo COLLATE NOCASE
					  AND o.head_ref = lp.head_ref AND o.base_ref = lp.base_ref
					  AND (o.head_repo = '' OR o.head_repo = o.repo COLLATE NOCASE)
					  AND o.state IN ('open','draft')
				  )
				  AND NOT EXISTS (
					SELECT 1 FROM pull_requests cl
					WHERE cl.forge_id = lp.forge_id AND cl.repo = lp.repo COLLATE NOCASE
					  AND cl.head_ref = lp.head_ref AND cl.base_ref = lp.base_ref
					  AND (cl.head_repo = '' OR cl.head_repo = cl.repo COLLATE NOCASE)
					  AND cl.state = 'closed'
					  AND cl.title LIKE 'Rescue stranded PRs on %'
					  AND cl.created_at > lp.merged_at
				  )
				ORDER BY lp.forge_id, lp.repo, lp.head_ref`,
			args:    []any{int64(1)},
			wantIdx: []string{"pull_requests_merged_time_base", "pull_requests_forge_repo_head"},
			forbid:  []string{"SCAN pull_requests", "SCAN p", "SCAN o", "SCAN cl"},
		},
		{
			name:    "pruneCIEvidence_test_runs",
			query:   `DELETE FROM ci_test_runs WHERE rowid IN (SELECT rowid FROM ci_test_runs WHERE at < ? LIMIT 500)`,
			args:    []any{int64(1)},
			wantIdx: []string{"ci_test_runs_at"},
			forbid:  []string{"SCAN ci_test_runs"},
		},
		{
			name:    "pruneCIEvidence_job_packages",
			query:   `DELETE FROM ci_job_packages WHERE rowid IN (SELECT rowid FROM ci_job_packages WHERE at < ? LIMIT 500)`,
			args:    []any{int64(1)},
			wantIdx: []string{"ci_job_packages_prune"},
			forbid:  []string{"SCAN ci_job_packages"},
		},
		{
			name:    "pruneCIEvidence_coverage",
			query:   `UPDATE ci_coverage SET files = NULL WHERE rowid IN (SELECT rowid FROM ci_coverage WHERE files IS NOT NULL AND updated_at < ? LIMIT 500)`,
			args:    []any{int64(1)},
			wantIdx: []string{"ci_coverage_files_updated"},
			forbid:  []string{"SCAN ci_coverage"},
		},
		{
			name:    "CheckRunners_prune",
			query:   `DELETE FROM runner_jobs WHERE id IN (SELECT id FROM runner_jobs WHERE state NOT IN ('queued','running') AND finished_at IS NOT NULL AND finished_at < ? LIMIT 200)`,
			args:    []any{int64(1)},
			wantIdx: []string{"runner_jobs_prune"},
			forbid:  []string{"SCAN runner_jobs"},
		},
		{
			name:    "CheckRunners_prune_log_chunks",
			query:   `DELETE FROM runner_job_log_chunks WHERE rowid IN (SELECT c.rowid FROM runner_jobs j JOIN runner_job_log_chunks c ON c.job_id = j.id WHERE j.state NOT IN ('queued','running') AND j.finished_at IS NOT NULL AND j.finished_at < ? LIMIT 1000)`,
			args:    []any{int64(1)},
			wantIdx: []string{"runner_jobs_prune"},
			forbid:  []string{"SCAN runner_jobs", "SCAN c"},
		},
		{
			name:    "usage_chunks_prune",
			query:   `DELETE FROM usage_chunks WHERE rowid IN (SELECT rowid FROM usage_chunks WHERE user_id = ? AND created_at < ? LIMIT 500)`,
			args:    []any{int64(1), int64(1)},
			wantIdx: []string{"usage_chunks_user_time"},
			forbid:  []string{"SCAN usage_chunks"},
		},
		{
			name:    "otlp_seen_prune",
			query:   `DELETE FROM otlp_seen WHERE user_id = ?1 AND key IN (SELECT key FROM otlp_seen WHERE user_id = ?1 AND created_at < ?2 LIMIT 500)`,
			args:    []any{int64(1), int64(1)},
			wantIdx: []string{"otlp_seen_user_time"},
			forbid:  []string{"SCAN otlp_seen"},
		},
		{
			name:    "dropOTLPFor_usage_hours",
			query:   `DELETE FROM usage_hours WHERE user_id = ? AND session = ? AND via = 'otlp'`,
			args:    []any{int64(1), "s1"},
			wantIdx: []string{"usage_hours_otlp"},
			forbid:  []string{"SCAN usage_hours"},
		},
		{
			name:    "dropOTLPFor_tool_hours",
			query:   `DELETE FROM tool_hours WHERE user_id = ? AND session = ? AND via = 'otlp'`,
			args:    []any{int64(1), "s1"},
			wantIdx: []string{"tool_hours_otlp"},
			forbid:  []string{"SCAN tool_hours"},
		},
		{
			name:    "dropOTLPFor_permission_events",
			query:   `DELETE FROM permission_events WHERE user_id = ? AND session = ? AND via = 'otlp'`,
			args:    []any{int64(1), "s1"},
			wantIdx: []string{"permission_events_otlp"},
			forbid:  []string{"SCAN permission_events"},
		},
		{
			name:    "noteCITasks_unnamed",
			query:   `SELECT DISTINCT task_id FROM ci_job_usage WHERE forge_id = ? AND (repo = '' OR status = '') AND started_at > ?`,
			args:    []any{int64(1), int64(1)},
			wantIdx: []string{"ci_job_usage_unnamed"},
			forbid:  []string{"SCAN ci_job_usage"},
		},
		{
			name:    "babysits_job",
			query:   `SELECT 1 FROM babysits WHERE job_id = ?`,
			args:    []any{int64(1)},
			wantIdx: []string{"babysits_job"},
			forbid:  []string{"SCAN babysits"},
		},
		{
			name:    "code_audits_job",
			query:   `SELECT 1 FROM code_audits WHERE job_id = ?`,
			args:    []any{int64(1)},
			wantIdx: []string{"code_audits_job"},
			forbid:  []string{"SCAN code_audits"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := explain(tc.name, tc.query, tc.args...)
			for _, idx := range tc.wantIdx {
				if !strings.Contains(plan, idx) {
					t.Errorf("%s: expected index %q in plan:\n  %s", tc.name, idx, plan)
				}
			}
			for _, bad := range tc.forbid {
				if strings.Contains(plan, bad) {
					t.Errorf("%s: forbidden scan %q in plan:\n  %s", tc.name, bad, plan)
				}
			}
		})
	}
}

func TestWriteCancelledMidTxReturnsContextErr(t *testing.T) {
	e := newEnv(t)

	// Cancelling ctx while a write transaction is open causes database/sql's
	// awaitDone goroutine to roll back the tx, so Commit() hits sql.ErrTxDone.
	// Kernel.write must surface ctx.Err() instead of raw sql.ErrTxDone so API
	// handlers map it to 499 instead of 500 (#26956).
	ctx, cancel := context.WithCancel(e.ctx)
	err := e.s.write(ctx, e.admin, func(tx *tx) error {
		cancel()
		// Wait briefly for database/sql's awaitDone rollback to run.
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			var n int
			if qerr := tx.QueryRowContext(e.ctx, `SELECT 1`).Scan(&n); errors.Is(qerr, sql.ErrTxDone) {
				return nil // force sqlTx.Commit() to hit sql.ErrTxDone
			}
			time.Sleep(time.Millisecond)
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled mid-tx write returned %v, want context.Canceled", err)
	}

	// Same when a statement inside f(t) returns sql.ErrTxDone after cancel.
	ctx2, cancel2 := context.WithCancel(e.ctx)
	err = e.s.write(ctx2, e.admin, func(tx *tx) error {
		cancel2()
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			var n int
			if qerr := tx.QueryRowContext(e.ctx, `SELECT 1`).Scan(&n); errors.Is(qerr, sql.ErrTxDone) {
				return qerr
			}
			time.Sleep(time.Millisecond)
		}
		return sql.ErrTxDone
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled mid-tx stmt error returned %v, want context.Canceled", err)
	}

	// On a live (non-cancelled) context, sql.ErrTxDone must NOT be masked.
	err = e.s.write(e.ctx, e.admin, func(tx *tx) error {
		return sql.ErrTxDone
	})
	if !errors.Is(err, sql.ErrTxDone) {
		t.Fatalf("live-context ErrTxDone returned %v, want sql.ErrTxDone", err)
	}
}
