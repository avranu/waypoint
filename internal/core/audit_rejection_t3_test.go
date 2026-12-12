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

// launchedAs binds session to autopilot step 1, whose start job launched it as
// model; kickoff says whether the session consumed a kickoff prompt.
func (re *rejectionEnv) launchedAs(session int64, model string, kickoff bool) {
	re.t.Helper()
	input, _ := json.Marshal(AutopilotJob{Key: "XXX-381", Model: model, Step: 1})
	re.launchStep(1, session, string(input))
	if kickoff {
		re.exec(`INSERT INTO typed_prompts(session_id, hash, kind, created_at, expires_at, consumed_at) VALUES (?, 'h', ?, 1, 9, 2)`, session, TypedKickoff)
	}
}

// launchStep is step id (created at 1), bound to session, with start job
// 900+id carrying input.
func (re *rejectionEnv) launchStep(id, session int64, input string) {
	re.t.Helper()
	var project int64
	if err := re.s.db.R.QueryRow(`SELECT id FROM projects LIMIT 1`).Scan(&project); err != nil {
		re.t.Fatal(err)
	}
	re.exec(`INSERT INTO runner_jobs(id, owner_id, kind, input, state, timeout, source, source_id, created_at) VALUES (?, ?, ?, ?, 'done', 60, ?, ?, 1)`,
		900+id, re.admin.User.ID, JobAutopilotStart, input, autopilotSource, id)
	re.exec(`INSERT INTO autopilot_steps(id, user_id, project_id, stop_at, state, due_at, job_id, next_session, next_session_at, created_at, updated_at) VALUES (?, ?, ?, 1, ?, 1, ?, ?, 1, 1, 1)`,
		id, re.admin.User.ID, project, StepStarted, 900+id, session)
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
	// What is stored says which model, and that Waypoint took it from the
	// start rather than from the session.
	f := re.finding(1)
	if !strings.Contains(f.DecidedModel, "opus-5-5") || !strings.Contains(f.DecidedStrength, "autopilot start") {
		t.Fatalf("decided as %q, %q", f.DecidedModel, f.DecidedStrength)
	}
}

// No step behind the session and no model: still refused.
func TestSessionWithNoStepAndNoModelStaysRefused(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	if err := re.reject(re.session("", ""), 1, "a.go:1"); !refusedUnknown(err) {
		t.Fatalf("err = %v", err)
	}
}

// A step that names the session with neither a kickoff the session consumed
// nor the start's branch proves nothing (bindOwnSessions also binds by a run
// on the step's task, which any session that takes the task could cause).
func TestStepBindingWithoutTheKickoffIsNotTrusted(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	actor := re.session("", "")
	re.launchedAs(actor.Session, "t3/claudeAgent/claude-opus-5-5", false)
	// The run on the step's task that the run binding goes by.
	var key string
	if err := re.s.db.R.QueryRow(`SELECT key FROM projects LIMIT 1`).Scan(&key); err != nil {
		t.Fatal(err)
	}
	task, err := re.s.CreateIssue(re.ctx, re.admin, IssueInput{Project: key, Title: "The task autopilot started"})
	if err != nil {
		t.Fatal(err)
	}
	re.exec(`UPDATE autopilot_steps SET next_issue = ? WHERE id = 1`, task.ID)
	re.exec(`UPDATE agent_sessions SET worktree = 1 WHERE id = ?`, actor.Session)
	re.exec(`INSERT INTO agent_runs(issue_id, agent, user_id, started_at, session_id) VALUES (?, 'claude', ?, 6, ?)`, task.ID, re.admin.User.ID, actor.Session)
	if err := re.reject(actor, 1, "a.go:1"); !refusedUnknown(err) {
		t.Fatalf("err = %v", err)
	}
}

// A lookup that fails is an error, not "no model": the refusal would hide it.
func TestLaunchModelLookupFailureIsAnError(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	actor := re.session("", "")
	re.launchedAs(actor.Session, "t3/claudeAgent/claude-opus-5-5", true)
	re.exec(`ALTER TABLE typed_prompts RENAME TO typed_prompts_gone`)
	if err := re.reject(actor, 1, "a.go:1"); err == nil || refusedUnknown(err) {
		t.Fatalf("err = %v", err)
	}
}

// A session locked as model-unknown (a non-Claude CLI that stopped without a
// model, WP-2228) stays unknown whatever launched it. Claude Code sessions,
// T3's included, never get the lock: they stop after every turn.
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

// The step's job_id moves on to the review, move-on and restart jobs, which
// carry no model, and to NULL while it waits; the start job is still the one
// that says what the session runs (audit 4235.1).
func TestLaunchModelSurvivesTheStepMovingPastItsStartJob(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	actor := re.session("", "")
	re.launchedAs(actor.Session, "t3/claudeAgent/claude-opus-5-5", true)
	later, _ := json.Marshal(AutopilotJob{Key: "XXX-381", Step: 1})
	re.exec(`INSERT INTO runner_jobs(id, owner_id, kind, input, state, timeout, source, source_id, created_at) VALUES (950, ?, ?, ?, 'done', 60, ?, 1, 3)`,
		re.admin.User.ID, JobAutopilot, string(later), autopilotSource)
	re.exec(`UPDATE autopilot_steps SET job_id = 950 WHERE id = 1`)
	if err := re.reject(actor, 1, "a.go:1 holds the lock"); err != nil {
		t.Fatalf("after the step moved to a later job: %v", err)
	}
	re.exec(`UPDATE autopilot_steps SET job_id = NULL WHERE id = 1`)
	if err := re.reject(actor, 2, "b.go:2 holds the lock"); err != nil {
		t.Fatalf("while the step waits with no job: %v", err)
	}
}

// A start job whose model is not a concrete one (the tmux default, none, or a
// name Waypoint no longer parses) ranks nothing; one whose input is not JSON
// is an error, not a quiet refusal.
func TestLaunchModelNeedsAConcreteModel(t *testing.T) {
	for _, model := range []string{"claude", "", "t3/nosuchprovider/x"} {
		re := newRejectionEnv(t, "claude/haiku")
		actor := re.session("", "")
		re.launchedAs(actor.Session, model, true)
		if err := re.reject(actor, 1, "a.go:1"); !refusedUnknown(err) {
			t.Fatalf("model %q: err = %v", model, err)
		}
	}
	re := newRejectionEnv(t, "claude/haiku")
	actor := re.session("", "")
	re.launchStep(1, actor.Session, "{not json")
	re.exec(`INSERT INTO typed_prompts(session_id, hash, kind, created_at, expires_at, consumed_at) VALUES (?, 'h', ?, 1, 9, 2)`, actor.Session, TypedKickoff)
	if err := re.reject(actor, 1, "a.go:1"); err == nil || refusedUnknown(err) || !strings.Contains(err.Error(), "autopilot start job 901") {
		t.Fatalf("err = %v", err)
	}
}

// The kickoff must be a kickoff, consumed no earlier than the step began; the
// branch session must have begun no earlier than the step.
func TestLaunchModelBindingBoundaries(t *testing.T) {
	const opus = "t3/claudeAgent/claude-opus-5-5"
	t.Run("kickoff consumed before the step", func(t *testing.T) {
		re := newRejectionEnv(t, "claude/haiku")
		actor := re.session("", "")
		re.launchedAs(actor.Session, opus, true)
		re.exec(`UPDATE autopilot_steps SET created_at = 3 WHERE id = 1`)
		if err := re.reject(actor, 1, "a.go:1"); !refusedUnknown(err) {
			t.Fatalf("err = %v", err)
		}
		re.exec(`UPDATE autopilot_steps SET created_at = 2 WHERE id = 1`) // the same instant counts
		if err := re.reject(actor, 1, "a.go:1"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a typed prompt that is no kickoff", func(t *testing.T) {
		re := newRejectionEnv(t, "claude/haiku")
		actor := re.session("", "")
		re.launchedAs(actor.Session, opus, true)
		re.exec(`UPDATE typed_prompts SET kind = 'other' WHERE session_id = ?`, actor.Session)
		if err := re.reject(actor, 1, "a.go:1"); !refusedUnknown(err) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("branch session older than the step", func(t *testing.T) {
		re := newRejectionEnv(t, "claude/haiku")
		actor := re.session("", "") // started at 5
		re.launchedAs(actor.Session, opus, false)
		re.exec(`UPDATE autopilot_steps SET next_branch = 'autopilot-xxx-381', created_at = 6 WHERE id = 1`)
		re.exec(`UPDATE agent_sessions SET branch = 'autopilot-xxx-381' WHERE id = ?`, actor.Session)
		if err := re.reject(actor, 1, "a.go:1"); !refusedUnknown(err) {
			t.Fatalf("err = %v", err)
		}
		re.exec(`UPDATE autopilot_steps SET created_at = 5 WHERE id = 1`)
		if err := re.reject(actor, 1, "a.go:1"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a session on the branch that the step does not name", func(t *testing.T) {
		re := newRejectionEnv(t, "claude/haiku")
		bound, other := re.session("", ""), re.session("", "")
		re.launchedAs(bound.Session, opus, false)
		re.exec(`UPDATE autopilot_steps SET next_branch = 'autopilot-xxx-381' WHERE id = 1`)
		re.exec(`UPDATE agent_sessions SET branch = 'autopilot-xxx-381'`)
		if err := re.reject(other, 1, "a.go:1"); !refusedUnknown(err) {
			t.Fatalf("err = %v", err)
		}
	})
}

// Two steps can name one session (the run binding has no one-step guard). The
// session is then ranked as the weakest model either started with, as with
// the models a session reports.
func TestSeveralStepsNamingTheSessionRankItAsTheWeakestStart(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	actor := re.session("", "")
	re.launchedAs(actor.Session, "t3/claudeAgent/claude-opus-5-5", true)
	if err := re.reject(actor, 1, "a.go:1 holds the lock"); err != nil {
		t.Fatal(err)
	}
	for id, model := range map[int64]string{2: "t3/claudeAgent/claude-haiku-5-5", 3: "t3/claudeAgent/claude-opus-5-5"} {
		input, _ := json.Marshal(AutopilotJob{Key: "XXX-382", Model: model, Step: id})
		re.launchStep(id, actor.Session, string(input))
	}
	if err := re.reject(actor, 2, "b.go:2"); err == nil || !strings.Contains(err.Error(), "haiku") {
		t.Fatalf("err = %v", err)
	}
}

// The sweep's own binding, not a hand-written next_session, feeds the lookup.
func TestSessionTheSweepBindsByBranchCanReject(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	actor := re.session("", "")
	re.launchedAs(actor.Session, "t3/claudeAgent/claude-opus-5-5", false)
	var project int64
	var key string
	if err := re.s.db.R.QueryRow(`SELECT id, key FROM projects LIMIT 1`).Scan(&project, &key); err != nil {
		t.Fatal(err)
	}
	task, err := re.s.CreateIssue(re.ctx, re.admin, IssueInput{Project: key, Title: "The task autopilot started"})
	if err != nil {
		t.Fatal(err)
	}
	issue := task.ID
	re.exec(`UPDATE autopilot_steps SET next_session = NULL, next_session_at = NULL, next_branch = 'autopilot-xxx-381', next_issue = ?, project_id = ? WHERE id = 1`, issue, project)
	re.exec(`UPDATE agent_sessions SET branch = 'autopilot-xxx-381' WHERE id = ?`, actor.Session)
	if err := re.reject(actor, 1, "a.go:1"); !refusedUnknown(err) {
		t.Fatalf("before the sweep binds it: err = %v", err)
	}
	if err := re.s.bindOwnSessions(re.ctx, re.admin.User.ID, project, 10); err != nil {
		t.Fatal(err)
	}
	if err := re.reject(actor, 1, "a.go:1 holds the lock"); err != nil {
		t.Fatalf("after the sweep bound it: %v", err)
	}
}
