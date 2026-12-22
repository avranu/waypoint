package db

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
)

type backfillAttempt struct {
	Model   string `json:"model"`
	Job     int64  `json:"job,omitempty"`
	Round   int    `json:"round"`
	Outcome string `json:"outcome"`
	Error   string `json:"error,omitempty"`
	Outage  bool   `json:"outage,omitempty"`
}

// The outage backfill migration sets AuditAttempt.Outage on pre-WP-2457 failed
// PR audits once at upgrade time so verifyAuditOutage reads only the structured
// Outage flag without runtime string heuristics or a hard-coded deploy
// timestamp (WP-2643).
func TestBackfillAuditAttemptOutage(t *testing.T) {
	ctx := context.Background()
	d, err := OpenFresh(ctx, filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	for _, q := range []string{
		`INSERT INTO users(id, username, email, created_at, updated_at) VALUES (1, 'robin', 'j@example.com', 0, 0)`,
		`INSERT INTO projects(id, key, name, created_at, updated_at) VALUES (1, 'WP', 'Waypoint', 0, 0)`,
		`INSERT INTO forges(id, kind, name, base_url, created_at) VALUES (1, 'forgejo', 'f', 'https://f', 0)`,
		`INSERT INTO pull_requests(id, forge_id, repo, number, title, head_sha, base_ref, head_ref, state, created_at, updated_at)
			VALUES (10, 1, 'robin/photos', 34, 'PR', 'abc', 'main', 'feat', 'open', 0, 0)`,
		// Live runner_jobs rows: job 101 is a gateway server outage; job 102 is a non-server gateway model error.
		`INSERT INTO runner_jobs(id, owner_id, kind, state, input, result, timeout, created_at) VALUES
			(101, 1, 'audit', 'failed', '{}', '{"gateway_error":"server"}', 60, 0),
			(102, 1, 'audit', 'failed', '{}', '{"gateway_error":"model"}', 60, 0)`,
	} {
		if _, err := d.W.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	mustJSON := func(a []backfillAttempt) string {
		b, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	insertAudit := func(id int64, prID any, purpose, status string, finishedAt int64, attempts []backfillAttempt) {
		t.Helper()
		if _, err := d.W.ExecContext(ctx, `INSERT INTO code_audits(id, project_id, forge_id, repo, target, pr_id, pr_number, purpose, status, owner_id, attempts, created_at, finished_at)
			VALUES (?, 1, 1, 'robin/photos', 'pr', ?, 34, ?, ?, 1, ?, ?, ?)`,
			id, prID, purpose, status, mustJSON(attempts), finishedAt-1000, finishedAt); err != nil {
			t.Fatalf("insert audit %d: %v", id, err)
		}
	}

	// 1: Exact reported verifying-audit shape with a post-2026-12-17 timestamp (proves no deploy-date cutoff).
	insertAudit(1, 10, "", "failed", 1797600000000, []backfillAttempt{
		{Model: "cursor/grok-4.7-high", Round: 0, Outcome: "skipped", Error: "cursor/grok-4.7-high hit a usage limit recently; skipping to the next model"},
		{Model: "gateway/audit", Round: 0, Outcome: "model", Error: "The audit through the gateway failed (server): provider inferx is cooling down until 2026-12-14T03:30:11Z"},
	})
	// 2: All remaining pre-WP-2457 outage markers (busy, spent, stopped, unavailable variants, live job gateway_error=server).
	insertAudit(2, 10, "", "failed", 1797100000000, []backfillAttempt{
		{Model: "gateway/audit", Round: 0, Outcome: "busy", Error: "rate limited"},
		{Model: "claude/sonnet", Round: 0, Outcome: "spent", Error: "usage limit"},
		{Model: "claude/sonnet", Round: 0, Outcome: "stopped", Error: "The runner was stopped."},
		{Model: "cursor/grok", Round: 0, Outcome: "unavailable", Error: "no runner with cursor is online"},
		{Model: "cursor/grok", Round: 0, Outcome: "unavailable", Error: "no runner took it in 5m"},
		{Model: "cursor/grok", Round: 0, Outcome: "unavailable", Error: "no runner can take it"},
		{Model: "cursor/grok", Round: 0, Outcome: "unavailable", Error: "no runner took it within a day"},
		{Model: "cursor/grok", Round: 0, Outcome: "unavailable", Error: "the runner that took it went silent and never reported back"},
		{Model: "gateway/audit", Job: 101, Round: 0, Outcome: "model", Error: "upstream 502"},
	})
	// 3: Ordinary non-outage failures (including "no runner ..." configuration errors, c11114)
	// + live job 102 with gateway_error=model (must NOT be marked outage even if error text mentions failed (server):).
	insertAudit(3, 10, "", "failed", 1797100000000, []backfillAttempt{
		{Model: "claude/sonnet", Round: 0, Outcome: "timeout", Error: "timed out"},
		{Model: "claude/sonnet", Round: 0, Outcome: "unreadable", Error: "bad json"},
		{Model: "claude/sonnet", Round: 0, Outcome: "stopped", Error: "cancelled by user"},
		{Model: "cursor/grok", Round: 0, Outcome: "skipped", Error: "sibling review-round audit already covered it"},
		{Model: "cursor/grok", Round: 0, Outcome: "unavailable", Error: "config error"},
		{Model: "cursor/grok", Round: 0, Outcome: "unavailable", Error: "no runner has cursor installed and signed in"},
		{Model: "cursor/grok", Round: 0, Outcome: "unavailable", Error: "no runner can run audits"},
		{Model: "gateway/audit", Job: 102, Round: 0, Outcome: "model", Error: "The audit through the gateway failed (server): spoofed"},
	})
	// 7: One outage attempt beside an ordinary failure: only the former is marked.
	insertAudit(7, 10, "", "failed", 1797100000000, []backfillAttempt{
		{Model: "gateway/audit", Round: 0, Outcome: "busy", Error: "rate limited"},
		{Model: "claude/sonnet", Round: 0, Outcome: "timeout", Error: "timed out"},
	})
	// 4: Already has outage:true on one attempt (post-WP-2457) -> row must stay untouched.
	insertAudit(4, 10, "", "failed", 1797600000000, []backfillAttempt{
		{Model: "gateway/audit", Round: 0, Outcome: "busy", Error: "rate limited", Outage: true},
		{Model: "claude/sonnet", Round: 0, Outcome: "spent", Error: "should not be touched because row already has outage"},
	})
	// 5: Footprint audit (purpose != '') and non-PR audit (pr_id IS NULL) -> untouched.
	insertAudit(5, 10, "footprint", "failed", 1797100000000, []backfillAttempt{
		{Model: "gateway/audit", Round: 0, Outcome: "busy", Error: "rate limited"},
	})
	insertAudit(6, nil, "", "failed", 1797100000000, []backfillAttempt{
		{Model: "gateway/audit", Round: 0, Outcome: "busy", Error: "rate limited"},
	})

	body, err := migrations.ReadFile("migrations/0400_backfill_audit_attempt_outage.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.W.ExecContext(ctx, string(body)); err != nil {
		t.Fatalf("run migration 0400: %v", err)
	}

	readAttempts := func(id int64) []backfillAttempt {
		t.Helper()
		var raw string
		if err := d.R.QueryRowContext(ctx, `SELECT attempts FROM code_audits WHERE id = ?`, id).Scan(&raw); err != nil {
			t.Fatalf("read audit %d: %v", id, err)
		}
		var out []backfillAttempt
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatalf("unmarshal audit %d (%s): %v", id, raw, err)
		}
		return out
	}

	got1 := readAttempts(1)
	if len(got1) != 2 || got1[0].Model != "cursor/grok-4.7-high" || !got1[0].Outage || got1[1].Model != "gateway/audit" || !got1[1].Outage {
		t.Errorf("audit 1 = %+v, want both attempts backfilled in order with outage=true", got1)
	}

	got2 := readAttempts(2)
	if len(got2) != 9 {
		t.Fatalf("audit 2 len = %d, want 9", len(got2))
	}
	for i, a := range got2 {
		if !a.Outage {
			t.Errorf("audit 2[%d] (%+v) outage = false, want true", i, a)
		}
	}

	got3 := readAttempts(3)
	for i, a := range got3 {
		if a.Outage {
			t.Errorf("audit 3[%d] (%+v) outage = true, want false", i, a)
		}
	}

	if got7 := readAttempts(7); len(got7) != 2 || !got7[0].Outage || got7[1].Outage {
		t.Errorf("audit 7 = %+v, want only the busy attempt marked", got7)
	}

	got4 := readAttempts(4)
	if len(got4) != 2 || !got4[0].Outage || got4[1].Outage {
		t.Errorf("audit 4 = %+v, want post-WP-2457 row untouched", got4)
	}

	if got5 := readAttempts(5); got5[0].Outage {
		t.Errorf("footprint audit 5 was unexpectedly modified: %+v", got5)
	}
	if got6 := readAttempts(6); got6[0].Outage {
		t.Errorf("non-PR audit 6 was unexpectedly modified: %+v", got6)
	}
}
