package core

import (
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// WP-2335: autopilot started the session as Claude Opus 5.5 in a T3 thread,
// and the session's row had no model, so every rejection of a Haiku finding
// was refused as "doesn't know which model". For Claude Code a model reaches
// the row only from the SessionStart that makes it or a model switch
// (applySessionHook; the CLI header WP-2228 added is not read for claude,
// EnsureCLISessionWithModel), and the T3 threads' rows got none (why is not
// established, WP-2344). Waypoint
// chose the model: it is in the autopilot start job's input, which the step
// bound to the session (next_session) points at.

// launchedAs binds session to autopilot step 1, whose start job launched it as
// model and whose transcript shows that model; kickoff says whether the session consumed a kickoff prompt.
func (re *rejectionEnv) launchedAs(session int64, model string, kickoff bool) {
	re.t.Helper()
	input, _ := json.Marshal(AutopilotJob{Key: "XXX-381", Model: model, Step: 1})
	re.launchStep(1, session, string(input))
	// Its transcript shows the thread ran what the start asked for (Opus
	// when the start named no model, so that the start decides the case).
	if session != 0 {
		ran := "claude-opus-5-5"
		if spec, err := ParseAutopilotModel(model); err == nil && spec.Model != "" {
			ran = spec.Model
		}
		re.transcriptCall(session, "launched", ran, 0)
	}
	if kickoff {
		re.exec(`INSERT INTO typed_prompts(session_id, hash, kind, created_at, expires_at, consumed_at) VALUES (?, 'h', ?, 1, 9, 2)`, session, TypedKickoff)
	}
}

// launchStep is step id (created at 1), bound to session (0: to none), with start job
// 900+id carrying input.
func (re *rejectionEnv) launchStep(id, session int64, input string) {
	re.t.Helper()
	var project int64
	if err := re.s.db.R.QueryRow(`SELECT id FROM projects LIMIT 1`).Scan(&project); err != nil {
		re.t.Fatal(err)
	}
	re.exec(`INSERT INTO runner_jobs(id, owner_id, kind, input, state, timeout, source, source_id, created_at) VALUES (?, ?, ?, ?, 'done', 60, ?, ?, 1)`,
		900+id, re.admin.User.ID, JobAutopilotStart, input, autopilotSource, id)
	re.exec(`INSERT INTO autopilot_steps(id, user_id, project_id, stop_at, state, due_at, job_id, next_session, next_session_at, created_at, updated_at) VALUES (?, ?, ?, 1, ?, 1, ?, nullif(?, 0), 1, 1, 1)`,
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

// A step the sweep bound to the session by a run on the step's task proves
// nothing by itself (any session that takes the task could cause it), nor
// does a kickoff handed to the session that it has not consumed. Once the
// session consumes the kickoff it is the one autopilot started.
func TestRunBindingAloneIsNotTrustedUntilTheKickoffIsConsumed(t *testing.T) {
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
	// The sweep's run binding, not a hand-written next_session.
	re.exec(`UPDATE autopilot_steps SET next_session = NULL, next_session_at = NULL, next_issue = ?, project_id = ? WHERE id = 1`, task.ID, project)
	re.exec(`UPDATE agent_sessions SET worktree = 1 WHERE id = ?`, actor.Session)
	re.exec(`INSERT INTO agent_runs(issue_id, agent, user_id, started_at, session_id) VALUES (?, 'claude', ?, 6, ?)`, task.ID, re.admin.User.ID, actor.Session)
	if err := re.s.bindOwnSessions(re.ctx, re.admin.User.ID, project, 10); err != nil {
		t.Fatal(err)
	}
	var bound int64
	if err := re.s.db.R.QueryRow(`SELECT coalesce(next_session, 0) FROM autopilot_steps WHERE id = 1`).Scan(&bound); err != nil || bound != actor.Session {
		t.Fatalf("the run binding named session %d, want %d (%v)", bound, actor.Session, err)
	}
	if err := re.reject(actor, 1, "a.go:1"); !refusedUnknown(err) {
		t.Fatalf("bound by a run alone: err = %v", err)
	}
	far := re.clockNow().Add(time.Hour).UnixMilli()
	re.exec(`INSERT INTO typed_prompts(session_id, hash, kind, created_at, expires_at) VALUES (?, 'h', ?, 1, ?)`, actor.Session, TypedKickoff, far)
	if err := re.reject(actor, 1, "a.go:1"); !refusedUnknown(err) {
		t.Fatalf("with a kickoff it has not consumed: err = %v", err)
	}
	re.exec(`UPDATE typed_prompts SET consumed_at = 2 WHERE session_id = ?`, actor.Session)
	if err := re.reject(actor, 1, "a.go:1 holds the lock"); err != nil {
		t.Fatalf("after it consumed the kickoff: %v", err)
	}
}

// A lookup that fails is an error, not "no model": the refusal would hide it.
func TestLaunchModelLookupFailureIsAnError(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	actor := re.session("", "")
	re.launchedAs(actor.Session, "t3/claudeAgent/claude-opus-5-5", true)
	re.exec(`ALTER TABLE typed_prompts RENAME TO typed_prompts_gone`)
	err := re.reject(actor, 1, "a.go:1")
	if err == nil || refusedUnknown(err) || !strings.Contains(err.Error(), "autopilot launch model") || !strings.Contains(err.Error(), "typed_prompts") {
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

// A model the session reported is not labelled as the start's, though a step
// with a start job is behind it.
func TestRecordedModelVerdictIsNotLabelledAsTheStarts(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	actor := re.session("claude-sonnet-5-5", "")
	re.launchedAs(actor.Session, "t3/claudeAgent/claude-opus-5-5", true)
	if err := re.reject(actor, 1, "a.go:1 holds the lock"); err != nil {
		t.Fatal(err)
	}
	if f := re.finding(1); !strings.Contains(f.DecidedModel, "sonnet") || strings.Contains(f.DecidedStrength, "autopilot start") {
		t.Fatalf("decided as %q, %q", f.DecidedModel, f.DecidedStrength)
	}
}

// requested_model in a snapshot is what the session's hook read from its own
// process; it is not a candidate, so the start's model still decides.
func TestRequestedModelInASnapshotIsNotTheSessionsModel(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	actor := re.session("", "")
	re.launchedAs(actor.Session, "t3/claudeAgent/claude-opus-5-5", true)
	re.exec(`INSERT INTO session_snapshots(session_id, at, trigger_event, requested_model) VALUES (?, 7, 'SessionStart', 'claude-haiku-5-5')`, actor.Session)
	if err := re.reject(actor, 1, "a.go:1 holds the lock"); err != nil {
		t.Fatalf("Opus start, Haiku requested_model, Sonnet finding: %v", err)
	}
	if f := re.finding(1); !strings.Contains(f.DecidedModel, "opus-5-5") {
		t.Fatalf("decided as %q", f.DecidedModel)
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
	re.transcriptCall(actor.Session, "ran", "claude-opus-5-5", 0)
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

// Whichever of two qualifying start jobs is read first, one whose input is
// not JSON is an error and one without a model leaves the session unranked
// (audit 4241.9).
func TestSeveralStartsDoNotDependOnTheirOrder(t *testing.T) {
	none, _ := json.Marshal(AutopilotJob{Key: "XXX-381", Step: 1})
	opus, _ := json.Marshal(AutopilotJob{Key: "XXX-381", Model: "t3/claudeAgent/claude-opus-5-5", Step: 1})
	for _, inputs := range [][2]string{{string(none), "{not json"}, {"{not json", string(none)}} {
		re := newRejectionEnv(t, "claude/haiku")
		actor := re.session("", "")
		re.launchStep(1, actor.Session, inputs[0])
		re.launchStep(2, actor.Session, inputs[1])
		re.transcriptCall(actor.Session, "ran", "claude-opus-5-5", 0)
		re.exec(`INSERT INTO typed_prompts(session_id, hash, kind, created_at, expires_at, consumed_at) VALUES (?, 'h', ?, 1, 9, 2)`, actor.Session, TypedKickoff)
		if err := re.reject(actor, 1, "a.go:1"); err == nil || !strings.Contains(err.Error(), "autopilot start job") {
			t.Fatalf("inputs %q: err = %v", inputs, err)
		}
	}
	for _, inputs := range [][2]string{{string(none), string(opus)}, {string(opus), string(none)}} {
		re := newRejectionEnv(t, "claude/haiku")
		actor := re.session("", "")
		re.launchStep(1, actor.Session, inputs[0])
		re.launchStep(2, actor.Session, inputs[1])
		re.transcriptCall(actor.Session, "ran", "claude-opus-5-5", 0)
		re.exec(`INSERT INTO typed_prompts(session_id, hash, kind, created_at, expires_at, consumed_at) VALUES (?, 'h', ?, 1, 9, 2)`, actor.Session, TypedKickoff)
		if err := re.reject(actor, 1, "a.go:1"); !refusedUnknown(err) {
			t.Fatalf("inputs %q: err = %v", inputs, err)
		}
	}
}

// The whole path as production writes it (audit 4241.1, 4241.5): the runner
// records the kickoff for a T3 start, a Claude Code session with no model
// starts in a worktree and submits it, the sweep binds the step to it, and
// its rejection is ranked by the start's model. The used-up kickoff is the
// only record of that tie, so the typed-prompt sweep keeps it while a step
// names the session: a session still rejecting a day later is still ranked.
func TestHookStartedT3SessionIsRankedAndStaysRankedPastTheTypedPromptSweep(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	var project int64
	var key string
	if err := re.s.db.R.QueryRow(`SELECT id, key FROM projects LIMIT 1`).Scan(&project, &key); err != nil {
		t.Fatal(err)
	}
	task, err := re.s.CreateIssue(re.ctx, re.admin, IssueInput{Project: key, Title: "The task autopilot started"})
	if err != nil {
		t.Fatal(err)
	}
	now := re.clockNow().UnixMilli()
	input, _ := json.Marshal(AutopilotJob{Key: task.Key, Model: "t3/claudeAgent/claude-opus-5-5", Step: 1})
	re.launchStep(1, 0, string(input))
	re.exec(`UPDATE autopilot_steps SET next_session = NULL, next_session_at = NULL, state = ?, next_issue = ?, project_id = ?, created_at = ?, updated_at = ? WHERE id = 1`,
		StepStarting, task.ID, project, now, now)
	const prompt = "Waypoint autopilot kickoff for the task"
	if err := re.s.AutopilotTyped(re.ctx, re.admin, 1, 901, "", prompt); err != nil {
		t.Fatalf("AutopilotTyped: %v", err)
	}
	re.exec(`UPDATE autopilot_steps SET state = ? WHERE id = 1`, StepStarted)
	// The prestarted run the T3 start's wp next made before the session existed.
	re.exec(`INSERT INTO agent_runs(issue_id, agent, user_id, started_at, session_id) VALUES (?, 'claude', ?, ?, NULL)`, task.ID, re.admin.User.ID, now)
	cwd := "/home/claude/.t3/worktrees/app/t3-1"
	res, err := re.s.SessionHook(re.ctx, &Actor{User: re.admin.User, Agent: "claude"}, []HookEvent{
		{Machine: "box", SessionID: "t3-claude-1", CLI: "claude", Event: "SessionStart", Source: "startup", Cwd: cwd, Worktree: true, At: now + 1000},
		{Machine: "box", SessionID: "t3-claude-1", CLI: "claude", Event: "UserPromptSubmit", Prompt: prompt, Cwd: cwd, Worktree: true, At: now + 2000},
	})
	if err != nil {
		t.Fatalf("SessionHook: %v", err)
	}
	if err := re.s.bindOwnSessions(re.ctx, re.admin.User.ID, project, now+3000); err != nil {
		t.Fatal(err)
	}
	actor := *re.admin
	actor.Agent, actor.Session = "claude", res.Session
	if err := re.reject(&actor, 1, "a.go:1 holds the lock"); !refusedUnknown(err) {
		t.Fatalf("before its transcript is read: err = %v", err)
	}
	re.transcriptCall(res.Session, "m1", "claude-opus-5-5", 0)
	if err := re.reject(&actor, 1, "a.go:1 holds the lock"); err != nil {
		t.Fatalf("the session the hooks and the sweep bound: %v", err)
	}
	if f := re.finding(1); !strings.Contains(f.DecidedStrength, "autopilot start") {
		t.Fatalf("decided as %q", f.DecidedStrength)
	}
	// A used-up kickoff of a session no step names goes with the rest.
	stray := re.session("", "")
	re.exec(`INSERT INTO typed_prompts(session_id, hash, kind, created_at, expires_at, consumed_at) VALUES (?, 'h2', ?, ?, ?, ?)`, stray.Session, TypedKickoff, now, now, now)
	re.setClock(re.clockNow().Add(HookOutboxMaxAge + time.Hour))
	re.s.sweepTypedPrompts(re.ctx)
	var kept, strays int
	if err := re.s.db.R.QueryRow(`SELECT count(*) FILTER (WHERE session_id = ?), count(*) FILTER (WHERE session_id = ?) FROM typed_prompts`, res.Session, stray.Session).Scan(&kept, &strays); err != nil {
		t.Fatal(err)
	}
	if kept != 1 || strays != 0 {
		t.Fatalf("after the sweep: %d of the bound session's kickoffs, %d of the stray's; want 1 and 0", kept, strays)
	}
	if err := re.reject(&actor, 2, "b.go:2 holds the lock"); err != nil {
		t.Fatalf("a day after the kickoff: %v", err)
	}
}

// The start's model stands in only for Claude Code, whose model the CLI
// header never carries. Another harness reports its own model (WP-2228), so a
// start through one, or a session of one, is not ranked by the start even
// when the start names a Claude model (audit 4244.1).
func TestLaunchModelIsOnlyForClaudeCodeSessions(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	actor := re.session("", "")
	re.launchedAs(actor.Session, "t3/antigravity/claude-opus-5-5", true)
	if err := re.reject(actor, 1, "a.go:1"); !refusedUnknown(err) {
		t.Fatalf("a start through Antigravity: err = %v", err)
	}
	re = newRejectionEnv(t, "claude/haiku")
	actor = re.session("", "")
	re.launchedAs(actor.Session, "t3/claudeAgent/claude-opus-5-5", true)
	re.exec(`UPDATE agent_sessions SET cli = 'antigravity' WHERE id = ?`, actor.Session)
	if err := re.reject(actor, 1, "a.go:1"); !refusedUnknown(err) {
		t.Fatalf("an Antigravity session behind a Claude start: err = %v", err)
	}
	re.exec(`UPDATE agent_sessions SET cli = 'claude' WHERE id = ?`, actor.Session)
	if err := re.reject(actor, 1, "a.go:1 holds the lock"); err != nil {
		t.Fatal(err)
	}
}

// Both outcomes of a model-less session's rejection are logged, so they can
// be counted (wp server log --grep): ranked by its start, and refused as
// model-unknown (audit 4244.2).
func TestLaunchModelRankingAndUnknownRefusalAreLogged(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	logs := &lockedBuf{}
	re.s.log = slog.New(slog.NewTextHandler(logs, nil))
	unknown := re.session("", "")
	if err := re.reject(unknown, 1, "a.go:1"); !refusedUnknown(err) {
		t.Fatalf("err = %v", err)
	}
	if out := logs.String(); !strings.Contains(out, "rejection refused: session's model unknown") || strings.Contains(out, "ranked by its autopilot start") {
		t.Fatalf("log after the refusal:\n%s", out)
	}
	actor := re.session("", "")
	re.launchedAs(actor.Session, "t3/claudeAgent/claude-opus-5-5", true)
	if err := re.reject(actor, 1, "a.go:1 holds the lock"); err != nil {
		t.Fatal(err)
	}
	if out := logs.String(); !strings.Contains(out, "rejection ranked by its autopilot start") || !strings.Contains(out, "opus-5-5") {
		t.Fatalf("log after the ranked rejection:\n%s", out)
	}
}

// A step that moves a finished session on to its next task (session_id set)
// can restart it, naming the new session; no start made that one, so a start
// job is no word on its model even if one carried the step's id (audit 4245.1).
func TestRestartedSessionOfAMoveOnStepIsNotRankedByAStart(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	finished, actor := re.session("claude-opus-5-5", ""), re.session("", "")
	re.launchedAs(actor.Session, "t3/claudeAgent/claude-opus-5-5", true)
	re.exec(`UPDATE autopilot_steps SET session_id = ? WHERE id = 1`, finished.Session)
	if err := re.reject(actor, 1, "a.go:1"); !refusedUnknown(err) {
		t.Fatalf("err = %v", err)
	}
}

// The ranking is logged when the verdict is kept, not when it was weighed: a
// rejection that then fails leaves no line to count (audit 4246.3).
func TestRolledBackRejectionIsNotLoggedAsRanked(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	logs := &lockedBuf{}
	re.s.log = slog.New(slog.NewTextHandler(logs, nil))
	actor := re.session("", "")
	re.launchedAs(actor.Session, "t3/claudeAgent/claude-opus-5-5", true)
	// The second finding does not exist, so the update fails after the weighing.
	_, err := re.s.MarkAuditFindings(re.ctx, actor, MarkFindings{IDs: []string{re.id(1), re.id(99)}, State: "rejected", Note: "wrong", Evidence: "a.go:1 holds the lock"})
	if err == nil {
		t.Fatal("rejecting a finding that does not exist succeeded")
	}
	if out := logs.String(); strings.Contains(out, "ranked by its autopilot start") {
		t.Fatalf("a rolled-back rejection was logged as ranked (%v):\n%s", err, out)
	}
	if f := re.finding(1); f.DecidedStrength != "" {
		t.Fatalf("finding 1 kept a verdict: %q", f.DecidedStrength)
	}
}

// A start that reported its branch is bound by that branch only. Another
// worktree session of the user that takes a run on the step's task must not
// take the step first, or the T3 session is never named and stays refused
// (audit 4251.1).
func TestRunOfAnotherSessionDoesNotTakeABranchStartsStep(t *testing.T) {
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
	re.exec(`UPDATE autopilot_steps SET next_session = NULL, next_session_at = NULL, next_branch = 'autopilot-xxx-381', next_issue = ?, project_id = ? WHERE id = 1`, task.ID, project)
	other := re.session("claude-opus-5-5", "")
	re.exec(`UPDATE agent_sessions SET worktree = 1 WHERE id = ?`, other.Session)
	re.exec(`INSERT INTO agent_runs(issue_id, agent, user_id, started_at, session_id) VALUES (?, 'claude', ?, 5, ?)`, task.ID, re.admin.User.ID, other.Session)
	// The other session's run is there before the T3 session's first hook.
	if err := re.s.bindOwnSessions(re.ctx, re.admin.User.ID, project, 10); err != nil {
		t.Fatal(err)
	}
	re.exec(`UPDATE agent_sessions SET branch = 'autopilot-xxx-381' WHERE id = ?`, actor.Session)
	if err := re.s.bindOwnSessions(re.ctx, re.admin.User.ID, project, 10); err != nil {
		t.Fatal(err)
	}
	var next int64
	if err := re.s.db.R.QueryRow(`SELECT coalesce(next_session, 0) FROM autopilot_steps WHERE id = 1`).Scan(&next); err != nil {
		t.Fatal(err)
	}
	if next != actor.Session {
		t.Fatalf("step names session %d, want the T3 session %d (the other is %d)", next, actor.Session, other.Session)
	}
	if err := re.reject(actor, 1, "a.go:1 holds the lock"); err != nil {
		t.Fatalf("the T3 session on the start's branch: %v", err)
	}
}

// What the thread was started as does not change with how its step went: a
// step that later stopped or failed still names the session it started, and
// ranks it (audit 4251.13).
func TestLaunchModelDoesNotDependOnTheStepsLaterState(t *testing.T) {
	for _, state := range []string{StepStopped, StepFailed, StepWaiting} {
		re := newRejectionEnv(t, "claude/haiku")
		actor := re.session("", "")
		re.launchedAs(actor.Session, "t3/claudeAgent/claude-opus-5-5", true)
		re.exec(`UPDATE autopilot_steps SET state = ? WHERE id = 1`, state)
		if err := re.reject(actor, 1, "a.go:1 holds the lock"); err != nil {
			t.Fatalf("step %s: %v", state, err)
		}
	}
}

// The sweep keeps only the kickoff, and only while a step names its session:
// another kind of used-up prompt of that session goes, and so does the
// kickoff once no step names the session (audit 4251.12).
func TestTypedPromptSweepKeepsOnlyTheKickoffOfASessionAStepNames(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	actor := re.session("", "")
	re.launchedAs(actor.Session, "t3/claudeAgent/claude-opus-5-5", true)
	re.exec(`INSERT INTO typed_prompts(session_id, hash, kind, created_at, expires_at, consumed_at) VALUES (?, 'r', ?, 1, 9, 2)`, actor.Session, TypedReview)
	count := func(kind string) (n int) {
		t.Helper()
		if err := re.s.db.R.QueryRow(`SELECT count(*) FROM typed_prompts WHERE session_id = ? AND kind = ?`, actor.Session, kind).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	re.s.sweepTypedPrompts(re.ctx)
	if k, r := count(TypedKickoff), count(TypedReview); k != 1 || r != 0 {
		t.Fatalf("while the step names the session: %d kickoffs, %d review prompts; want 1 and 0", k, r)
	}
	re.exec(`UPDATE autopilot_steps SET next_session = NULL WHERE id = 1`)
	re.s.sweepTypedPrompts(re.ctx)
	if k := count(TypedKickoff); k != 0 {
		t.Fatalf("%d kickoffs left once no step names the session", k)
	}
}

// Several findings ranked by the start in one call are logged in finding
// order, not the map's (audit 4251.19).
func TestRankedByStartLinesAreLoggedInFindingOrder(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	actor := re.session("", "")
	re.launchedAs(actor.Session, "t3/claudeAgent/claude-opus-5-5", true)
	for range 8 {
		logs := &lockedBuf{}
		re.s.log = slog.New(slog.NewTextHandler(logs, nil))
		if _, err := re.s.MarkAuditFindings(re.ctx, actor, MarkFindings{IDs: []string{re.id(3), re.id(1), re.id(2)}, State: "rejected", Note: "wrong", Evidence: "a.go:1 holds the lock"}); err != nil {
			t.Fatal(err)
		}
		out := logs.String()
		one, two, three := strings.Index(out, "finding="+re.id(1)), strings.Index(out, "finding="+re.id(2)), strings.Index(out, "finding="+re.id(3))
		if one < 0 || one > two || two > three {
			t.Fatalf("lines for findings 1, 2, 3 at %d, %d, %d:\n%s", one, two, three, out)
		}
	}
}

// transcriptCall records one model call the session's transcript carried.
func (re *rejectionEnv) transcriptCall(session int64, uid, model string, sidechain int) {
	re.t.Helper()
	re.exec(`INSERT INTO fact_model_calls(user_id, machine, session, file, gen, parser_version, uid, seq, at, thread, sidechain, model)
		SELECT user_id, machine, cli_id, 'main.jsonl', 1, 1, ?, 1, 7, 'main', ?, ? FROM agent_sessions WHERE id = ?`, uid, sidechain, model, session)
}

// The start says what was asked for; the transcript says what the thread's
// own calls ran with. The weakest of the two counts: a thread started as Opus
// that ran Haiku can't reject Sonnet's finding (check 4255.1). A sub-agent's
// calls are not the session's model.
func TestTranscriptModelWeakerThanTheStartsRanksTheSession(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	weak := re.session("", "")
	re.launchedAs(weak.Session, "t3/claudeAgent/claude-opus-5-5", true)
	re.transcriptCall(weak.Session, "m2", "claude-haiku-5-5", 0)
	if err := re.reject(weak, 1, "a.go:1 holds the lock"); err == nil || refusedUnknown(err) || !strings.Contains(err.Error(), "can't reject") {
		t.Fatalf("a thread whose transcript shows Haiku: err = %v", err)
	}
	re.exec(`DELETE FROM autopilot_steps`)
	strong := re.session("", "")
	re.launchStep(2, strong.Session, `{"key":"XXX-381","model":"t3/claudeAgent/claude-opus-5-5","step":2}`)
	re.exec(`INSERT INTO typed_prompts(session_id, hash, kind, created_at, expires_at, consumed_at) VALUES (?, 'h9', ?, 1, 9, 2)`, strong.Session, TypedKickoff)
	re.transcriptCall(strong.Session, "m1", "claude-opus-5-5", 0)
	re.transcriptCall(strong.Session, "m2", "claude-haiku-5-5", 1)
	re.transcriptCall(strong.Session, "m3", "<synthetic>", 0)
	if err := re.reject(strong, 2, "b.go:2 holds the lock"); err != nil {
		t.Fatalf("a thread whose own calls ran Opus, with a Haiku sub-agent: %v", err)
	}
	if f := re.finding(2); !strings.Contains(f.DecidedModel, "opus-5-5") || !strings.Contains(f.DecidedStrength, "transcript") {
		t.Fatalf("decided as %q, %q", f.DecidedModel, f.DecidedStrength)
	}
}

// What a start asked for is not what ran: until the session's transcript has
// been read (or when it holds only a sub-agent's calls), the session stays
// model-unknown (check 4256.1).
func TestStartsModelAloneDoesNotRankASession(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	actor := re.session("", "")
	input, _ := json.Marshal(AutopilotJob{Key: "XXX-381", Model: "t3/claudeAgent/claude-opus-5-5", Step: 1})
	re.launchStep(1, actor.Session, string(input))
	re.exec(`INSERT INTO typed_prompts(session_id, hash, kind, created_at, expires_at, consumed_at) VALUES (?, 'h', ?, 1, 9, 2)`, actor.Session, TypedKickoff)
	re.transcriptCall(actor.Session, "sub", "claude-opus-5-5", 1)
	if err := re.reject(actor, 1, "a.go:1 holds the lock"); !refusedUnknown(err) {
		t.Fatalf("no transcript of its own calls: err = %v", err)
	}
	re.transcriptCall(actor.Session, "m1", "claude-opus-5-5", 0)
	if err := re.reject(actor, 1, "a.go:1 holds the lock"); err != nil {
		t.Fatalf("once the transcript shows Opus: %v", err)
	}
}

// Without a step the transcript alone does not rank a session: this change
// is about sessions autopilot started (check 4255.1).
func TestTranscriptModelAloneDoesNotRankASession(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	actor := re.session("", "")
	re.transcriptCall(actor.Session, "m1", "claude-opus-5-5", 0)
	if err := re.reject(actor, 1, "a.go:1"); !refusedUnknown(err) {
		t.Fatalf("err = %v", err)
	}
}
