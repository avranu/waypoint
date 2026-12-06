package db

import (
	"context"
	"testing"
)

// 0242 adds released_by/released_at to task_safety and reclassifies reviewed
// agent-filed issues and pages in goal_traces from person_request to
// person_reviewed, leaving person-filed items, subtasks of person-filed work,
// linked items, drift-intent items and unreviewed agent work untouched
// (WP-1361). Like the live tracer (TestReviewDoesNotMakeAgentTaskPersonRequest),
// an unreviewed agent subtask under reviewed agent work (7) is person_reviewed:
// the grounding means "a person reviewed it or work it hangs from", and the
// trace words say which.
func TestTaskSafetyReleaseMigration(t *testing.T) {
	ctx := context.Background()
	w, body := migrateBefore(ctx, t, "0242_task_safety_release.sql")
	for _, q := range []string{
		`INSERT INTO users(id, username, email, created_at, updated_at) VALUES (1, 'robin', 'r@example.com', 0, 0)`,
		`INSERT INTO projects(id, key, name, created_at, updated_at) VALUES (1, 'WP', 'Waypoint', 0, 0)`,
		`INSERT INTO statuses(id, project_id, name, category) VALUES (1, 1, 'To Do', 'todo')`,
		`INSERT INTO issues(id, project_id, number, title, status_id, reporter_id, reporter_agent, text_agent, reviewed_by, reviewed_at, parent_id, created_at, updated_at) VALUES
			(1, 1, 1, 'person filed', 1, 1, '', '', NULL, NULL, NULL, 0, 100),
			(2, 1, 2, 'agent filed reviewed', 1, 1, 'anthropic/claude-opus-5-5', 'anthropic/claude-opus-5-5', 1, 50, NULL, 0, 100),
			(3, 1, 3, 'agent subtask of person', 1, 1, 'anthropic/claude-opus-5-5', 'anthropic/claude-opus-5-5', 1, 50, 1, 0, 100),
			(4, 1, 4, 'agent filed drift intent', 1, 1, 'anthropic/claude-opus-5-5', 'anthropic/claude-opus-5-5', 1, 50, NULL, 0, 100),
			(5, 1, 5, 'agent subtask of agent', 1, 1, 'anthropic/claude-opus-5-5', 'anthropic/claude-opus-5-5', 1, 50, 2, 0, 100),
			(6, 1, 6, 'agent filed unreviewed', 1, 1, 'anthropic/claude-opus-5-5', 'anthropic/claude-opus-5-5', NULL, NULL, NULL, 0, 100),
			(7, 1, 7, 'unreviewed subtask of reviewed agent', 1, 1, 'anthropic/claude-opus-5-5', 'anthropic/claude-opus-5-5', NULL, NULL, 2, 0, 100)`,
		`INSERT INTO goal_drift_flags(id, project_id, kind, reason, answer, created_at) VALUES (1, 1, 'untraced', 'r', 'intent', 1)`,
		`INSERT INTO goal_drift_flag_issues(flag_id, issue_id) VALUES (1, 4)`,
		`INSERT INTO pages(id, project_id, title, body, created_agent, text_agent, reviewed_by, reviewed_at, created_at, updated_at) VALUES
			(1, 1, 'person page', '', '', '', NULL, NULL, 0, 100),
			(2, 1, 'agent page reviewed', '', 'anthropic/claude-opus-5-5', 'anthropic/claude-opus-5-5', 1, 50, 0, 100),
			(3, 1, 'agent page unreviewed', '', 'anthropic/claude-opus-5-5', 'anthropic/claude-opus-5-5', NULL, NULL, 0, 100)`,
		`INSERT INTO goal_traces(item_type, item_id, project_id, grounding, hops, person_hops, person_touches, scoped, computed_at) VALUES
			('issue', 1, 1, 'person_request', 0, 0, 1, 1, 100),
			('issue', 2, 1, 'person_request', 0, 0, 1, 1, 100),
			('issue', 3, 1, 'person_request', 0, 0, 1, 1, 100),
			('issue', 4, 1, 'person_request', 0, 0, 1, 1, 100),
			('issue', 5, 1, 'person_request', 0, 0, 1, 1, 100),
			('issue', 6, 1, 'person_request', 0, 0, 1, 1, 100),
			('issue', 7, 1, 'person_request', 0, 0, 1, 1, 100),
			('page', 1, 1, 'person_request', 0, 0, 1, 1, 100),
			('page', 2, 1, 'person_request', 0, 0, 1, 1, 100),
			('page', 3, 1, 'person_request', 0, 0, 1, 1, 100)`,
		`INSERT INTO goal_finished(issue_id, project_id, grounding, resolved_at) VALUES
			(1, 1, 'person_request', 100),
			(2, 1, 'person_request', 100),
			(3, 1, 'person_request', 100),
			(4, 1, 'person_request', 100),
			(5, 1, 'person_request', 100),
			(6, 1, 'person_request', 100),
			(7, 1, 'person_request', 100)`,
	} {
		if _, err := w.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := apply(ctx, w, "0242_task_safety_release.sql", body); err != nil {
		t.Fatal(err)
	}

	// Verify released_by and released_at columns exist on task_safety.
	if _, err := w.ExecContext(ctx, `INSERT INTO task_safety(issue_id, text_hash, verdict, released_by, released_at, created_at, updated_at) VALUES (2, 'h', 'released', 1, 99, 100, 100)`); err != nil {
		t.Fatalf("insert released task_safety: %v", err)
	}

	for q, want := range map[string]string{
		`SELECT group_concat(item_id || ':' || grounding) FROM (SELECT item_id, grounding FROM goal_traces WHERE item_type = 'issue' ORDER BY item_id)`: "1:person_request,2:person_reviewed,3:person_request,4:person_request,5:person_reviewed,6:person_request,7:person_reviewed",
		`SELECT group_concat(item_id || ':' || grounding) FROM (SELECT item_id, grounding FROM goal_traces WHERE item_type = 'page' ORDER BY item_id)`:  "1:person_request,2:person_reviewed,3:person_request",
		`SELECT group_concat(issue_id || ':' || grounding) FROM (SELECT issue_id, grounding FROM goal_finished ORDER BY issue_id)`:                      "1:person_request,2:person_reviewed,3:person_request,4:person_request,5:person_reviewed,6:person_request,7:person_reviewed",
	} {
		var got string
		if err := w.QueryRowContext(ctx, q).Scan(&got); err != nil || got != want {
			t.Errorf("%s = %q (%v), want %q", q, got, err, want)
		}
	}
}
