package core

import (
	"encoding/json"
	"testing"
)

// WP-2335: autopilot started the session as Claude Opus 5.5 in a T3 thread,
// but the thread's hooks never carried a model (the row was born from an
// InstructionsLoaded event, and Claude Code sends a model only on SessionStart
// and PostModelSwitch), so agent_sessions.model stayed empty and every
// rejection of a Haiku finding was refused as "doesn't know which model".
// Waypoint itself chose that model: it is in the autopilot start job's input,
// which the step bound to the session (next_session) points at.
func TestAutopilotT3SessionIsRankedByTheModelAutopilotStartedItWith(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	actor := re.session("", "")

	input, _ := json.Marshal(AutopilotJob{Key: "XXX-381", Model: "t3/claudeAgent/claude-opus-5-5", Step: 1})
	var project int64
	if err := re.s.db.R.QueryRow(`SELECT id FROM projects LIMIT 1`).Scan(&project); err != nil {
		t.Fatal(err)
	}
	re.exec(`INSERT INTO runner_jobs(id, owner_id, kind, input, state, timeout, source, source_id, created_at) VALUES (900, ?, ?, ?, 'done', 60, ?, 1, 1)`,
		re.admin.User.ID, JobAutopilotStart, string(input), autopilotSource)
	re.exec(`INSERT INTO autopilot_steps(id, user_id, project_id, stop_at, state, due_at, job_id, next_session, next_session_at, created_at, updated_at) VALUES (1, ?, ?, 1, ?, 1, 900, ?, 1, 1, 1)`,
		re.admin.User.ID, project, StepStarted, actor.Session)

	if err := re.reject(actor, 1, "a.go:1 holds the lock"); err != nil {
		t.Fatalf("a session autopilot started as Opus 5.5 rejecting a Haiku finding: %v", err)
	}
}
