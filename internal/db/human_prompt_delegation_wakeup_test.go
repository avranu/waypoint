package db

import (
	"context"
	"database/sql"
	"strconv"
	"testing"
)

func TestHumanPromptDelegationWakeupMigration(t *testing.T) {
	ctx := context.Background()
	w, body := migrateBefore(ctx, t, "0388_human_prompt_delegation_wakeup.sql")

	const (
		genuinePrompt   = "Please run adversarial reviews and file an ADR."
		bogusWakeup     = `Delegated task node:delegated-task:command%3Amcp%3A123 (Haiku fanout: verify ADR assumptions) in child thread thread:delegated-task:command%3Amcp%3A123 [completed]. Use task_status to read the result.`
		bogusWrapped    = "<user_request>\nDelegated task node:delegated-task:command%3Amcp%3A456 (Check) in child thread thread:delegated-task:command%3Amcp%3A456 [completed].\n</user_request>"
		bogusPlainChild = `Delegated task task-42 (Adversarial review) in child thread thr-99 [completed]. Use task_status to read the result.`
		genuineMention  = "<user_request>\nWhy did Delegated task node:delegated-task:123 appear?\n</user_request>"
		// A status the first cleanup didn't list, and a person's prompt it
		// took for a wakeup: LIKE ignores case and reads across lines
		// (audit 5223.4).
		bogusTimedOut = `Delegated task task-43 (Fanout) in child thread thr-100 [timed_out]. Use task_status to read the result.`
		genuineLower  = "delegated task handling broke in child thread #42 [completed] status"
		genuineQuoted = "Delegated task #12 (auth) failed.\n\nPlease inspect why the log showed (retry) in child thread thr-1 [failed]."
	)
	// Sessions heard from just now, and one not heard from in over a day.
	var now int64
	if err := w.QueryRowContext(ctx, `SELECT CAST(strftime('%s', 'now') AS INTEGER) * 1000`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	seen, lapsed := strconv.FormatInt(now-60_000, 10), strconv.FormatInt(now-25*3600_000, 10)

	for _, q := range []string{
		`INSERT INTO users(id, username, email, created_at, updated_at) VALUES (1, 'robin', 'robin@example.com', 0, 0)`,
		`INSERT INTO projects(id, key, name, created_at, updated_at) VALUES (1, 'WP', 'Waypoint', 0, 0)`,
		`INSERT INTO statuses(id, project_id, name, category) VALUES (1, 1, 'To Do', 'todo')`,
		`INSERT INTO agent_sessions(id, user_id, machine, cli_id, state, kind, spawned_by, started_at, last_seen_at, ended_at) VALUES
			(10, 1, 'box', 'sess-good-working', 'working', 'yours', '', 0, ` + seen + `, NULL),
			(11, 1, 'box', 'sess-bad', 'working', 'yours', '', 0, ` + seen + `, NULL),
			(12, 1, 'box', 'sess-bad-wrapped', 'working', 'yours', '', 0, ` + seen + `, NULL),
			(13, 1, 'box', 'sess-bad-plain', 'working', 'yours', '', 0, ` + seen + `, NULL),
			(14, 1, 'box', 'sess-good-mention', 'working', 'yours', '', 0, ` + seen + `, NULL),
			(15, 1, 'box', 'sess-good-idle', 'idle', 'yours', '', 0, ` + seen + `, NULL),
			(16, 1, 'box', 'sess-good-ended', 'ended', 'yours', '', 0, ` + seen + `, 500),
			(17, 1, 'box', 'sess-good-lapsed', 'working', 'yours', '', 0, ` + lapsed + `, NULL),
			(18, 1, 'box', 'sess-bad-timed-out', 'working', 'yours', '', 0, ` + seen + `, NULL),
			(19, 1, 'box', 'sess-good-lower', 'working', 'yours', '', 0, ` + seen + `, NULL),
			(20, 1, 'box', 'sess-good-quoted', 'working', 'yours', '', 0, ` + seen + `, NULL),
			(21, 1, 'box', 'sess-stopped-awaiting', 'idle', 'yours', '', 0, ` + seen + `, NULL),
			(22, 1, 'box', 'sess-working-cleared', 'working', 'yours', '', 0, ` + seen + `, NULL),
			(23, 1, 'box', 'sess-task', 'working', 'task', '', 0, ` + seen + `, NULL),
			(24, 1, 'box', 'sess-spawned', 'working', 'yours', 'runner', 0, ` + seen + `, NULL)`,
		`INSERT INTO session_human_prompts(id, session_id, user_id, token_id, hook_key, harness, body, body_sha256, truncated, original_len, origin, created_at) VALUES
			(1, 10, 1, 0, 'k1', 'antigravity', '` + genuinePrompt + `', 'sha-good', 0, 47, 'interactive_hook', 100),
			(2, 11, 1, 0, 'k2', 'antigravity', '` + bogusWakeup + `', 'sha-bad', 0, 210, 'interactive_hook', 200),
			(3, 12, 1, 0, 'k3', 'antigravity', '` + bogusWrapped + `', 'sha-bad-wrapped', 0, 160, 'interactive_hook', 300),
			(4, 13, 1, 0, 'k4', 'antigravity', '` + bogusPlainChild + `', 'sha-bad-plain', 0, 115, 'interactive_hook', 400),
			(5, 14, 1, 0, 'k5', 'antigravity', '` + genuineMention + `', 'sha-good-mention', 0, 85, 'interactive_hook', 500),
			(6, 18, 1, 0, 'k6', 'antigravity', '` + bogusTimedOut + `', 'sha-bad-timed-out', 0, 100, 'interactive_hook', 600),
			(7, 19, 1, 0, 'k7', 'antigravity', '` + genuineLower + `', 'sha-good-lower', 0, 68, 'interactive_hook', 700),
			(8, 20, 1, 0, 'k8', 'antigravity', '` + genuineQuoted + `', 'sha-good-quoted', 0, 104, 'interactive_hook', 800),
			(9, 21, 1, 0, 'k9', 'antigravity', '` + genuinePrompt + `', 'sha-stopped', 0, 47, 'interactive_hook', 900),
			(10, 21, 1, 0, 'k10', 'antigravity', '` + bogusWakeup + `', 'sha-stopped-wakeup', 0, 210, 'interactive_hook', 1000),
			(11, 11, 1, 0, 'k11', 'antigravity', '` + genuinePrompt + `', 'sha-earlier-bad', 0, 47, 'interactive_hook', 150),
			(12, 22, 1, 0, 'k12', 'antigravity', '` + genuinePrompt + `', 'sha-cleared', 0, 47, 'interactive_hook', 1100),
			(13, 23, 1, 0, 'k13', 'antigravity', '` + genuinePrompt + `', 'sha-task', 0, 47, 'interactive_hook', 1200),
			(14, 24, 1, 0, 'k14', 'antigravity', '` + genuinePrompt + `', 'sha-spawned', 0, 47, 'interactive_hook', 1300)`,
		`UPDATE agent_sessions SET active_human_prompt_id = 1 WHERE id IN (10, 15, 16, 17)`,
		`UPDATE agent_sessions SET active_human_prompt_id = 6 WHERE id = 18`,
		`UPDATE agent_sessions SET active_human_prompt_id = 7 WHERE id = 19`,
		`UPDATE agent_sessions SET active_human_prompt_id = 8 WHERE id = 20`,
		`UPDATE agent_sessions SET active_human_prompt_id = 2 WHERE id = 11`,
		`UPDATE agent_sessions SET active_human_prompt_id = 3 WHERE id = 12`,
		`UPDATE agent_sessions SET active_human_prompt_id = 4 WHERE id = 13`,
		`UPDATE agent_sessions SET active_human_prompt_id = 5 WHERE id = 14`,
		`UPDATE agent_sessions SET active_human_prompt_id = 13 WHERE id = 23`,
		`UPDATE agent_sessions SET active_human_prompt_id = 14 WHERE id = 24`,
		`INSERT INTO issues(id, project_id, number, title, created_at, updated_at, status_id, rank, human_prompt_id) VALUES
			(1, 1, 1, 'Good issue', 0, 0, 1, 'a', 1),
			(2, 1, 2, 'Bad issue', 0, 0, 1, 'b', 2),
			(3, 1, 3, 'Bad wrapped issue', 0, 0, 1, 'c', 3),
			(4, 1, 4, 'Bad plain child issue', 0, 0, 1, 'd', 4),
			(5, 1, 5, 'Good mention issue', 0, 0, 1, 'e', 5),
			(6, 1, 6, 'Bad timed-out issue', 0, 0, 1, 'f', 6),
			(7, 1, 7, 'Good lower-case issue', 0, 0, 1, 'g', 7),
			(8, 1, 8, 'Good quoting issue', 0, 0, 1, 'h', 8),
			(9, 1, 9, 'Issue with a bad comment only', 0, 0, 1, 'i', NULL),
			(10, 1, 10, 'Issue written from the bad issue', 0, 0, 1, 'j', NULL),
			(11, 1, 11, 'Issue written from that one', 0, 0, 1, 'k', NULL),
			(12, 1, 12, 'Issue written from the good issue', 0, 0, 1, 'l', NULL)`,
		`UPDATE issues SET updated_at = 500`,
		`UPDATE issues SET origin_issue_id = 2 WHERE id = 10`,
		`UPDATE issues SET origin_issue_id = 10 WHERE id = 11`,
		`UPDATE issues SET origin_issue_id = 1 WHERE id = 12`,
		`INSERT INTO comments(id, issue_id, body, created_at, updated_at, human_prompt_id) VALUES
			(1, 1, 'Good comment', 0, 0, 1),
			(2, 2, 'Bad comment', 0, 0, 2),
			(3, 9, 'Bad comment on an issue with no prompt', 0, 0, 3)`,
		// Every task was screened after it last changed, so the sweep takes
		// none of them (audit 5223.1).
		`INSERT INTO task_safety(issue_id, text_hash, verdict, created_at, updated_at)
			SELECT id, 'h' || id, CASE id WHEN 4 THEN 'hold' ELSE 'clear' END, 900, 900 FROM issues`,
		`INSERT INTO design_notes(id, project_id, kind, title, body, created_at, updated_at, human_prompt_id) VALUES
			(1, 1, 'decision', 'Good ADR', 'body', 0, 0, 1),
			(2, 1, 'decision', 'Bad ADR', 'body', 0, 0, 2)`,
		`INSERT INTO design_revisions(id, note_id, kind, title, body, state, created_at, human_prompt_id) VALUES
			(1, 1, 'edit', 'Good ADR', 'body', 'approved', 0, 1),
			(2, 2, 'edit', 'Bad ADR', 'body', 'pending', 0, 2)`,
		`INSERT INTO pages(id, project_id, owner_id, title, body, created_at, updated_at, human_prompt_id) VALUES
			(1, 1, 1, 'Good page', 'body', 0, 0, 1),
			(2, 1, 1, 'Bad page', 'body', 0, 0, 2)`,
	} {
		if _, err := w.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	if err := apply(ctx, w, "0388_human_prompt_delegation_wakeup.sql", body); err != nil {
		t.Fatalf("apply: %v", err)
	}

	// Verify agent_sessions.delegation_human_prompt_id column exists.
	var deleg sql.NullInt64
	if err := w.QueryRowContext(ctx, `SELECT delegation_human_prompt_id FROM agent_sessions WHERE id = 10`).Scan(&deleg); err != nil {
		t.Fatalf("delegation_human_prompt_id column missing: %v", err)
	}

	checkNull := func(table, col string, id int64, wantValid bool, wantVal int64) {
		t.Helper()
		var got sql.NullInt64
		if err := w.QueryRowContext(ctx, `SELECT `+col+` FROM `+table+` WHERE id = ?`, id).Scan(&got); err != nil {
			t.Fatalf("%s.%s id=%d: %v", table, col, id, err)
		}
		if got.Valid != wantValid || (wantValid && got.Int64 != wantVal) {
			t.Errorf("%s.%s id=%d = %v, want valid=%v val=%d", table, col, id, got, wantValid, wantVal)
		}
	}

	// Good links untouched; bogus links cleared to NULL.
	checkNull("agent_sessions", "active_human_prompt_id", 10, true, 1)
	checkNull("agent_sessions", "active_human_prompt_id", 11, false, 0)
	checkNull("agent_sessions", "active_human_prompt_id", 12, false, 0)
	checkNull("agent_sessions", "active_human_prompt_id", 13, false, 0)
	checkNull("agent_sessions", "active_human_prompt_id", 14, true, 5)

	// Strictly fail-closed backfill (audit 5329.1): ONLY live non-idle,
	// non-task, non-spawned sessions whose active_human_prompt_id is still
	// non-NULL get delegation_human_prompt_id backfilled. Sessions whose
	// active_human_prompt_id is NULL (idle/stopped, cleared by a non-human
	// prompt or Waypoint delivery or /clear or SessionEnd+resume, or cleared
	// above as a bogus wakeup even if an earlier genuine row exists) MUST NOT
	// resurrect historical rows from session_human_prompts.
	checkNull("agent_sessions", "delegation_human_prompt_id", 10, true, 1)
	checkNull("agent_sessions", "delegation_human_prompt_id", 11, false, 0)
	checkNull("agent_sessions", "delegation_human_prompt_id", 12, false, 0)
	checkNull("agent_sessions", "delegation_human_prompt_id", 13, false, 0)
	checkNull("agent_sessions", "delegation_human_prompt_id", 14, true, 5)
	checkNull("agent_sessions", "delegation_human_prompt_id", 15, false, 0)
	checkNull("agent_sessions", "active_human_prompt_id", 21, false, 0)
	checkNull("agent_sessions", "delegation_human_prompt_id", 21, false, 0)
	checkNull("agent_sessions", "active_human_prompt_id", 22, false, 0)
	checkNull("agent_sessions", "delegation_human_prompt_id", 22, false, 0)
	checkNull("agent_sessions", "delegation_human_prompt_id", 23, false, 0)
	checkNull("agent_sessions", "delegation_human_prompt_id", 24, false, 0)
	checkNull("agent_sessions", "delegation_human_prompt_id", 16, false, 0)
	// A session not heard from in a day has ended, whatever its row says.
	checkNull("agent_sessions", "active_human_prompt_id", 17, true, 1)
	checkNull("agent_sessions", "delegation_human_prompt_id", 17, false, 0)
	// Any status word is a wakeup's; a person's prompt in other letters, or
	// one that quotes a header paragraphs later, is theirs.
	checkNull("agent_sessions", "active_human_prompt_id", 18, false, 0)
	checkNull("agent_sessions", "delegation_human_prompt_id", 18, false, 0)
	checkNull("agent_sessions", "active_human_prompt_id", 19, true, 7)
	checkNull("agent_sessions", "delegation_human_prompt_id", 19, true, 7)
	checkNull("agent_sessions", "active_human_prompt_id", 20, true, 8)
	checkNull("agent_sessions", "delegation_human_prompt_id", 20, true, 8)

	checkNull("issues", "human_prompt_id", 1, true, 1)
	checkNull("issues", "human_prompt_id", 2, false, 0)
	checkNull("issues", "human_prompt_id", 3, false, 0)
	checkNull("issues", "human_prompt_id", 4, false, 0)
	checkNull("issues", "human_prompt_id", 5, true, 5)
	checkNull("issues", "human_prompt_id", 6, false, 0)
	checkNull("issues", "human_prompt_id", 7, true, 7)
	checkNull("issues", "human_prompt_id", 8, true, 8)
	checkNull("comments", "human_prompt_id", 1, true, 1)
	checkNull("comments", "human_prompt_id", 2, false, 0)
	checkNull("comments", "human_prompt_id", 3, false, 0)
	checkNull("design_notes", "human_prompt_id", 1, true, 1)
	checkNull("design_notes", "human_prompt_id", 2, false, 0)
	checkNull("design_revisions", "human_prompt_id", 1, true, 1)
	checkNull("design_revisions", "human_prompt_id", 2, false, 0)
	checkNull("pages", "human_prompt_id", 1, true, 1)
	checkNull("pages", "human_prompt_id", 2, false, 0)

	// Immutability preserved: all rows remain in session_human_prompts.
	var count int
	if err := w.QueryRowContext(ctx, `SELECT count(*) FROM session_human_prompts`).Scan(&count); err != nil || count != 14 {
		t.Fatalf("session_human_prompts count = %d (err=%v), want 14", count, err)
	}

	// The screens of the tasks that lost a link (their own or a comment's),
	// and of the tasks written from them, are older than the tasks now, which
	// is what the sweep screens again (sweepScreens: no verdict at or after
	// the task's last change). The others keep theirs, verdicts included.
	var stale, kept string
	if err := w.QueryRowContext(ctx, `SELECT coalesce(group_concat(ts.issue_id), '') FROM (SELECT * FROM task_safety ORDER BY issue_id) ts
		JOIN issues i ON i.id = ts.issue_id WHERE ts.updated_at < i.updated_at`).Scan(&stale); err != nil {
		t.Fatal(err)
	}
	if want := "2,3,4,6,9,10,11"; stale != want {
		t.Errorf("issues the sweep screens again = %s, want %s", stale, want)
	}
	if err := w.QueryRowContext(ctx, `SELECT coalesce(group_concat(issue_id || ':' || verdict || ':' || updated_at), '') FROM (SELECT * FROM task_safety ORDER BY issue_id)
		WHERE issue_id IN (1, 4, 5, 7, 8, 12)`).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if want := "1:clear:900,4:hold:499,5:clear:900,7:clear:900,8:clear:900,12:clear:900"; kept != want {
		t.Errorf("screens = %s, want %s", kept, want)
	}
}
