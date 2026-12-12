package core

import (
	"encoding/json"
	"strings"
	"testing"
)

// WP-2335: autopilot started the session as Claude Opus 5.5 in a T3 thread,
// but Claude Code in T3 sends no model on SessionStart (the row is made by
// SessionStart, whose snapshot has requested_model but no payload model), so
// agent_sessions.model stayed empty and every rejection of a Haiku finding was
// refused as "doesn't know which model". Waypoint chose that model: it is in
// the autopilot start job's input, which the step bound to the session
// (next_session, by the session consuming the step's kickoff prompt) points at.

// launchedAs binds session to an autopilot step whose job started it as model;
// kickoff says whether the session consumed the step's kickoff prompt.
func (re *rejectionEnv) launchedAs(session int64, model string, kickoff bool) {
	re.t.Helper()
	input, _ := json.Marshal(AutopilotJob{Key: "XXX-381", Model: model, Step: 1})
	var project int64
	if err := re.s.db.R.QueryRow(`SELECT id FROM projects LIMIT 1`).Scan(&project); err != nil {
		re.t.Fatal(err)
	}
	re.exec(`INSERT INTO runner_jobs(id, owner_id, kind, input, state, timeout, source, source_id, created_at) VALUES (900, ?, ?, ?, 'done', 60, ?, 1, 1)`,
		re.admin.User.ID, JobAutopilotStart, string(input), autopilotSource)
	re.exec(`INSERT INTO autopilot_steps(id, user_id, project_id, stop_at, state, due_at, job_id, next_session, next_session_at, created_at, updated_at) VALUES (1, ?, ?, 1, ?, 1, 900, ?, 1, 1, 1)`,
		re.admin.User.ID, project, StepStarted, session)
	if kickoff {
		re.exec(`INSERT INTO typed_prompts(session_id, hash, kind, created_at, expires_at, consumed_at) VALUES (?, 'h', ?, 1, 9, 2)`, session, TypedKickoff)
	}
}

func refusedUnknown(err error) bool {
	return err != nil && strings.Contains(err.Error(), "doesn't know which model")
}

func TestAutopilotT3SessionIsRankedByTheModelAutopilotStartedItWith(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	actor := re.session("", "")
	re.launchedAs(actor.Session, "t3/claudeAgent/claude-opus-5-5", true)
	if err := re.reject(actor, 1, "a.go:1 holds the lock"); err != nil {
		t.Fatalf("a session autopilot started as Opus 5.5 rejecting a Haiku finding: %v", err)
	}
}

// A2: no step behind the session, no model: still refused.
func TestSessionWithNoStepAndNoModelStaysRefused(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	if err := re.reject(re.session("", ""), 1, "a.go:1"); !refusedUnknown(err) {
		t.Fatalf("err = %v", err)
	}
}

// A step bound only by a run on its task (bindOwnSessions' first path), not by
// the session consuming the step's kickoff prompt, proves nothing.
func TestStepBindingWithoutTheKickoffIsNotTrusted(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	actor := re.session("", "")
	re.launchedAs(actor.Session, "t3/claudeAgent/claude-opus-5-5", false)
	if err := re.reject(actor, 1, "a.go:1"); !refusedUnknown(err) {
		t.Fatalf("err = %v", err)
	}
}

// B3: a session that stopped without a model stays unknown whatever launched it.
func TestModelUnknownLockedSessionStaysRefusedDespiteItsStep(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	actor := re.session("", "")
	re.launchedAs(actor.Session, "t3/claudeAgent/claude-opus-5-5", true)
	re.exec(`INSERT INTO session_observed(session_id, at, kind, value, source) VALUES (?, 7, 'model_unknown', 'stop', 'test')`, actor.Session)
	if err := re.reject(actor, 1, "a.go:1"); !refusedUnknown(err) {
		t.Fatalf("err = %v", err)
	}
}

// A recorded model wins over the launch model, as it does today: a session
// that switched down to Haiku is Haiku.
func TestRecordedModelBeatsTheLaunchModel(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	actor := re.session("claude-haiku-5-5", "")
	re.launchedAs(actor.Session, "t3/claudeAgent/claude-opus-5-5", true)
	if err := re.reject(actor, 1, "a.go:1"); err == nil || !strings.Contains(err.Error(), "haiku") {
		t.Fatalf("err = %v", err)
	}
}

// WP-2334 binds a T3 start to its session by the branch the start made; that
// binding counts too, with no kickoff consumed (production T3 sessions).
func TestT3SessionBoundByItsStartBranchIsRankedByTheLaunchModel(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	actor := re.session("", "")
	re.launchedAs(actor.Session, "t3/claudeAgent/claude-opus-5-5", false)
	re.exec(`UPDATE autopilot_steps SET next_branch = 'autopilot-xxx-381' WHERE id = 1`)
	re.exec(`UPDATE agent_sessions SET branch = 'autopilot-xxx-381' WHERE id = ?`, actor.Session)
	if err := re.reject(actor, 1, "a.go:1 holds the lock"); err != nil {
		t.Fatalf("a branch-bound T3 session rejecting a Haiku finding: %v", err)
	}
	// Another branch than the start made: not trusted.
	re.exec(`UPDATE agent_sessions SET branch = 'main' WHERE id = ?`, actor.Session)
	if err := re.reject(actor, 1, "a.go:1"); !refusedUnknown(err) {
		t.Fatalf("err = %v", err)
	}
}
