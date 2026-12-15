package core

import (
	"database/sql"
	"strings"
	"testing"
	"time"
)

func t3StartStep(a *apEnv, branch, worktree string) (*IssueDetail, *stepRow) {
	a.t.Helper()
	next := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "T3 Task", Agent: "claude"})
	a.tick(time.Minute)
	if a.ownJobs() != 1 {
		a.t.Fatalf("first start: %d jobs", a.ownJobs())
	}
	st := a.ownStep()
	if _, err := a.s.AgentTake(a.ctx, prestartActor(a, st), next.Key, ""); err != nil {
		a.t.Fatal(err)
	}
	a.ownDone(1, st, AutopilotJobResult{Outcome: "started", Via: "t3", Branch: branch, T3ThreadID: "thr_abc", Worktree: worktree})
	return next, st
}

// prestartActor is the runner's prestart wp next KEY for step st: autopilot's
// agent with no session yet, under the step's launch job's own token.
func prestartActor(a *apEnv, st *stepRow) *Actor {
	a.t.Helper()
	if !st.jobID.Valid {
		a.t.Fatalf("step %d has no launch job", st.id)
	}
	pre := *a.ag
	pre.Session = 0
	pre.Prestart = true
	pre.RunnerJob = st.jobID.Int64
	return &pre
}

// TestActiveDispatchUniqueIndexPreventsDuplicateByConstruction proves that
// SQLite's partial unique index autopilot_steps_one_active_issue physically
// forbids two concurrent active autopilot dispatches for the same issue.
func TestActiveDispatchUniqueIndexPreventsDuplicateByConstruction(t *testing.T) {
	a := newSweepEnv(t)
	next, st1 := t3StartStep(a, "autopilot-app-2", "")

	// A second step row attempting to acquire active_issue for the same issue
	// must fail at the database constraint layer.
	now := a.clockNow().UnixMilli()
	_, err := a.s.db.W.Exec(`INSERT INTO autopilot_steps
		(user_id, project_id, session_id, stop_at, state, detail, due_at, next_issue, active_issue, created_at, updated_at)
		VALUES (?, ?, NULL, ?, ?, 'dup', ?, ?, ?, ?, ?)`,
		a.admin.User.ID, a.p.ID, now, StepStarting, now, next.ID, next.ID, now, now)
	if err == nil || !isUniqueConstraintErr(err) {
		t.Fatalf("duplicate active_issue insert = %v, want UNIQUE constraint error (step1=%d)", err, st1.id)
	}
}

// TestT3WrappedKickoffBindsSessionImmediately proves that T3 Code's
// <t3_code_instructions>...<user_request>...</user_request><runtime_info>...
// wrapper around an autopilot kickoff prompt matches TypedKickoff, keeps
// typed_at NULL (never misclassifying the session as the person's own), and
// binds autopilot_steps.next_session, agent_runs.session_id, and
// agent_sessions.issue_id immediately inside SessionHook.
func TestT3WrappedKickoffBindsSessionImmediately(t *testing.T) {
	a := newSweepEnv(t)
	next := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Wrapped T3", Agent: "claude"})
	a.tick(time.Minute)
	if a.ownJobs() != 1 {
		a.t.Fatalf("jobs = %d, want 1", a.ownJobs())
	}
	st := a.ownStep()
	if _, err := a.s.AgentTake(a.ctx, prestartActor(a, st), next.Key, ""); err != nil {
		a.t.Fatal(err)
	}
	kickoff := AutopilotPromptMark + " started this session for " + next.Key + ".\n\nHandle " + next.Key + "."
	runnerActor := *a.admin
	runnerActor.Agent = ""
	if err := a.s.AutopilotTyped(a.ctx, &runnerActor, st.id, st.jobID.Int64, "", kickoff); err != nil {
		t.Fatalf("AutopilotTyped: %v", err)
	}

	// Simulate T3 launching Claude and wrapping the kickoff prompt before the
	// job even reports "started" back to Waypoint.
	wrapped := "<t3_code_instructions>\nMode: Default\n</t3_code_instructions>\n\n<user_request>\n" + kickoff + "\n</user_request><runtime_info>T3 Code</runtime_info>"
	res, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{
		hook("box", "t3-wrap-1", "SessionStart", func(h *HookEvent) {
			h.Source = "startup"
			h.Cwd = "/tmp/wt-wrap"
			h.Branch = "autopilot-app-2"
			h.Worktree = true
		}),
		hook("box", "t3-wrap-1", "UserPromptSubmit", func(h *HookEvent) {
			h.Cwd = "/tmp/wt-wrap"
			h.Branch = "autopilot-app-2"
			h.Worktree = true
			h.Prompt = wrapped
		}),
	})
	if err != nil {
		t.Fatalf("SessionHook: %v", err)
	}
	// Now the runner job reports "started" with no NewCLI (as T3 does).
	// ownStartFinished must preserve the already-bound next_session.
	a.ownDone(1, st, AutopilotJobResult{Outcome: "started", Via: "t3", Branch: "autopilot-app-2", T3ThreadID: "thr_wrap"})

	var nextSess, runSess, sessIssue, typedAt sql.NullInt64
	_ = a.s.db.R.QueryRow(`SELECT next_session FROM autopilot_steps WHERE id = ?`, st.id).Scan(&nextSess)
	_ = a.s.db.R.QueryRow(`SELECT session_id FROM agent_runs WHERE issue_id = ? AND ended_at IS NULL`, next.ID).Scan(&runSess)
	_ = a.s.db.R.QueryRow(`SELECT issue_id, typed_at FROM agent_sessions WHERE id = ?`, res.Session).Scan(&sessIssue, &typedAt)
	if !nextSess.Valid || nextSess.Int64 != res.Session {
		t.Fatalf("step.next_session = %v, want %d", nextSess, res.Session)
	}
	if !runSess.Valid || runSess.Int64 != res.Session {
		t.Fatalf("run.session_id = %v, want %d", runSess, res.Session)
	}
	if !sessIssue.Valid || sessIssue.Int64 != next.ID {
		t.Fatalf("session.issue_id = %v, want %d", sessIssue, next.ID)
	}
	if typedAt.Valid {
		t.Fatalf("session.typed_at = %d, want NULL (T3 kickoff must not be misclassified as person prompt)", typedAt.Int64)
	}
	if mine, err := autopilotOwns(a.ctx, a.s.db.R, res.Session); err != nil || !mine {
		t.Fatalf("autopilotOwns = (%v, %v), want true", mine, err)
	}
}

// TestSweepDoesNotRestartLiveT3SessionPastClaimLeaseAndHold proves that:
// (a) an unbound T3 start (even from an older runner reporting no branch) holds
// its task and counts against at_once past HandoffReserve and ClaimLease;
// (b) a bound T3 session holds its task indefinitely while alive (even past 8h).
func TestSweepDoesNotRestartLiveT3SessionPastClaimLeaseAndHold(t *testing.T) {
	t.Run("unbound start holds past ClaimLease and counts against at_once", func(t *testing.T) {
		a := newSweepEnv(t)
		next, _ := t3StartStep(a, "", "")
		a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Second", Agent: "claude"})
		a.setLimits(AutopilotLimits{AtOnce: ptrOf(1)})

		for range 16 {
			a.tick(11 * time.Minute)
			if err := a.s.expireRuns(a.ctx); err != nil {
				t.Fatal(err)
			}
		}
		if a.ownJobs() != 1 {
			t.Fatalf("jobs = %d after 176m, want 1 (duplicate started for %s or past at_once=1)", a.ownJobs(), next.Key)
		}
		if got := a.running(); len(got) != 1 {
			t.Fatalf("running = %v, want 1", got)
		}
	})

	t.Run("bound T3 session holds past 8 hours while alive", func(t *testing.T) {
		a := newSweepEnv(t)
		next, st := t3StartStep(a, "autopilot-app-2", "")
		res, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{
			hook("box", "t3-live", "SessionStart", func(h *HookEvent) {
				h.Source = "startup"
				h.T3ThreadID = "thr_abc"
				h.Cwd = "/tmp/wt-live"
				h.Branch = "autopilot-app-2"
				h.Worktree = true
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		live := *a.ag
		live.Session = res.Session
		var bound sql.NullInt64
		_ = a.s.db.R.QueryRow(`SELECT next_session FROM autopilot_steps WHERE id = ?`, st.id).Scan(&bound)
		if !bound.Valid || bound.Int64 != res.Session {
			t.Fatalf("step bound = %v, want %d", bound, res.Session)
		}
		// Advance 8 hours with periodic activity (past both 2h ClaimLease and 6h UnboundStartHold).
		for range 24 {
			a.tick(20 * time.Minute)
			if _, err := a.s.SessionHook(a.ctx, &live, []HookEvent{
				hook("box", "t3-live", "PostToolUse", func(h *HookEvent) {
					h.Cwd = "/tmp/wt-live"
					h.Tool = "Bash"
				}),
			}); err != nil {
				t.Fatal(err)
			}
			if err := a.s.expireRuns(a.ctx); err != nil {
				t.Fatal(err)
			}
		}
		if a.ownJobs() != 1 {
			t.Fatalf("jobs = %d after 8h, want 1 (live bound T3 session for %s was duplicated)", a.ownJobs(), next.Key)
		}
	})
}

// TestT3ThreadBindSurvivesBranchSwitchAndClockSkew covers WP-2345 items 6 & 7:
// the session in the start's T3 thread binds by that thread whatever branch
// it checks out after startup, and binding tolerates minor hook clock skew.
func TestT3ThreadBindSurvivesBranchSwitchAndClockSkew(t *testing.T) {
	a := newSweepEnv(t)
	_, st := t3StartStep(a, "autopilot-app-2", "")

	// Simulate hook machine clock 2 minutes behind server, and session switching
	// branches immediately after startup before the minute sweep runs.
	skewedAt := a.clockNow().Add(-2 * time.Minute).UnixMilli()
	res, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{
		hook("box", "t3-skew", "SessionStart", func(h *HookEvent) {
			h.At = skewedAt
			h.Source = "startup"
			h.T3ThreadID = "thr_abc"
			h.Cwd = "/tmp/wt-skew"
			h.Branch = "autopilot-app-2"
			h.Worktree = true
		}),
		hook("box", "t3-skew", "PostToolUse", func(h *HookEvent) {
			h.At = skewedAt + 1000
			h.Cwd = "/tmp/wt-skew"
			h.Branch = "other-branch"
			h.Worktree = true
			h.Tool = "Bash"
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Even if we reset next_session to test bindOwnSessions directly, the
	// thread plus skew tolerance must bind it cleanly.
	if _, err := a.s.db.W.Exec(`UPDATE autopilot_steps SET next_session = NULL WHERE id = ?`, st.id); err != nil {
		t.Fatal(err)
	}
	if err := a.s.bindOwnSessions(a.ctx, a.admin.User.ID, a.p.ID, a.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	var bound sql.NullInt64
	_ = a.s.db.R.QueryRow(`SELECT next_session FROM autopilot_steps WHERE id = ?`, st.id).Scan(&bound)
	if !bound.Valid || bound.Int64 != res.Session {
		t.Fatalf("step bound = %v, want %d (thread + skew tolerance)", bound, res.Session)
	}
}

// TestDeadT3SessionReleasesActiveDispatchImmediately covers WP-2345 item 2:
// when a T3 session ends/dies, active_issue is freed immediately instead of
// locking the task and at_once for 6 hours.
func TestDeadT3SessionReleasesActiveDispatchImmediately(t *testing.T) {
	a := newSweepEnv(t)
	next, st := t3StartStep(a, "autopilot-app-2", "")
	res, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{
		hook("box", "t3-die", "SessionStart", func(h *HookEvent) {
			h.Source = "startup"
			h.T3ThreadID = "thr_abc"
			h.Cwd = "/tmp/wt-die"
			h.Branch = "autopilot-app-2"
			h.Worktree = true
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Session ends cleanly/crashes.
	if _, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{
		hook("box", "t3-die", "SessionEnd", func(h *HookEvent) {
			h.Cwd = "/tmp/wt-die"
			h.EndReason = "other"
		}),
	}); err != nil {
		t.Fatal(err)
	}
	var active sql.NullInt64
	_ = a.s.db.R.QueryRow(`SELECT active_issue FROM autopilot_steps WHERE id = ?`, st.id).Scan(&active)
	if active.Valid {
		t.Fatalf("active_issue = %v after SessionEnd (session %d), want NULL", active, res.Session)
	}
	if held, err := a.s.activeDispatchHeld(a.ctx, a.s.db.R, next.ID, 0, a.clockNow().UnixMilli()); err != nil || held {
		t.Fatalf("activeDispatchHeld = (%v, %v), want false after SessionEnd", held, err)
	}
	if got := a.running(); len(got) != 0 {
		t.Fatalf("running = %v after SessionEnd, want empty", got)
	}
}

// TestPlainWpNextHonorsActiveAutopilotDispatch covers WP-2340: plain wp next
// (AgentNext) must not take a task held by a live autopilot dispatch even after
// the 2h ClaimLease lapses.
func TestPlainWpNextHonorsActiveAutopilotDispatch(t *testing.T) {
	a := newSweepEnv(t)
	next, _ := t3StartStep(a, "", "")

	// Advance past 2h ClaimLease and run expireRuns so issues.claimed_by is cleared.
	a.setClock(a.clockNow().Add(ClaimLease + 5*time.Minute))
	if err := a.s.expireRuns(a.ctx); err != nil {
		t.Fatal(err)
	}
	// Another session running plain `wp next` must not be handed next.
	otherRes, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{
		hook("box", "other-sess", "SessionStart", func(h *HookEvent) { h.Cwd = "/work/app" }),
	})
	if err != nil {
		t.Fatal(err)
	}
	other := *a.ag
	other.Session = otherRes.Session
	got, err := a.s.AgentNext(a.ctx, &other, AgentQuery{Project: a.p.Key})
	if err != nil {
		t.Fatal(err)
	}
	if got != nil && got.Issue.ID == next.ID {
		t.Fatalf("plain wp next took %s while active autopilot dispatch held it", next.Key)
	}
}

// TestPersonMovingTaskBackAndTerminalRunFreeDispatch proves that moving a task
// back to To Do or ending its run with done/released frees active_issue at once,
// while a paused run keeps active_issue held.
func TestPersonMovingTaskBackAndTerminalRunFreeDispatch(t *testing.T) {
	a := newSweepEnv(t)
	next, st := t3StartStep(a, "", "")

	// Paused run must NOT release the hold.
	if _, err := a.s.db.W.Exec(`UPDATE agent_runs SET ended_at = ?, outcome = 'paused' WHERE issue_id = ? AND ended_at IS NULL`,
		a.clockNow().UnixMilli(), next.ID); err != nil {
		t.Fatal(err)
	}
	if held, err := a.s.activeDispatchHeld(a.ctx, a.s.db.R, next.ID, 0, a.clockNow().UnixMilli()); err != nil || !held {
		t.Fatalf("paused run released active dispatch: held=%v err=%v", held, err)
	}

	// Person moving the task back to To Do releases active_issue immediately.
	if _, err := a.s.UpdateIssue(a.ctx, a.admin, next.Key, IssuePatch{Status: ptrOf(CatTodo)}); err != nil {
		t.Fatal(err)
	}
	var active sql.NullInt64
	_ = a.s.db.R.QueryRow(`SELECT active_issue FROM autopilot_steps WHERE id = ?`, st.id).Scan(&active)
	if active.Valid {
		t.Fatalf("active_issue = %v after moving to To Do, want NULL", active)
	}
	if got := a.running(); len(got) != 0 {
		t.Fatalf("running = %v after moving to To Do, want empty", got)
	}
}

// TestFailedT3StartReleasesPrestartRunAndClaim covers WP-1075 / R4: if a T3
// start fails after prestart wp next opened an unbound agent_runs row, the
// server closes that unbound run, releases the claim, and clears active_issue.
func TestFailedT3StartReleasesPrestartRunAndClaim(t *testing.T) {
	a := newSweepEnv(t)
	next := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Fail T3", Agent: "claude"})
	a.tick(time.Minute)
	st := a.ownStep()

	if _, err := a.s.AgentTake(a.ctx, prestartActor(a, st), next.Key, ""); err != nil {
		t.Fatal(err)
	}
	// Now the runner job fails (e.g. t3 thread start errored).
	a.ownDone(1, st, AutopilotJobResult{Outcome: "held", Reason: "claim_failed", Detail: "t3 failed"})

	var openRuns int
	var claimedBy string
	var active sql.NullInt64
	_ = a.s.db.R.QueryRow(`SELECT count(*) FROM agent_runs WHERE issue_id = ? AND ended_at IS NULL`, next.ID).Scan(&openRuns)
	_ = a.s.db.R.QueryRow(`SELECT claimed_by FROM issues WHERE id = ?`, next.ID).Scan(&claimedBy)
	_ = a.s.db.R.QueryRow(`SELECT active_issue FROM autopilot_steps WHERE id = ?`, st.id).Scan(&active)
	if openRuns != 0 || claimedBy != "" || active.Valid {
		t.Fatalf("after failed T3 start: openRuns=%d claimedBy=%q active=%v; want 0, \"\", NULL", openRuns, claimedBy, active)
	}
}

// TestBindT3QueriesUseOpenSessionIndexes verifies the minute-sweep T3 bind
// and an unbound start's liveness look sessions up by thread through the
// agent_sessions_t3_thread index instead of scanning agent_sessions (WP-2338).
func TestBindT3QueriesUseOpenSessionIndexes(t *testing.T) {
	e := newEnv(t)
	plan := func(t *testing.T, q string, args ...any) string {
		t.Helper()
		rows, err := e.s.db.R.Query(`EXPLAIN QUERY PLAN `+q, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		return strings.Join(plan, "\n")
	}
	for name, got := range map[string]string{
		"thread bind": plan(t, bindT3ThreadSQL, 0, 1, 1, StepStarted, 0),
		"liveness":    plan(t, liveStartSessionSQL, liveStartSessionArgs(1, 0)...),
	} {
		if !strings.Contains(got, "agent_sessions_t3_thread") || strings.Contains(got, "SCAN x") {
			t.Fatalf("%s doesn't use agent_sessions_t3_thread:\n%s", name, got)
		}
	}
	if got := plan(t, startPlaceSessionSQL, 0, 1, 0); !strings.Contains(got, "agent_sessions_worktree_started") || strings.Contains(got, "SCAN x") {
		t.Fatalf("an unbound start's worktree hold doesn't use agent_sessions_worktree_started:\n%s", got)
	}
}

// TestExplicitWpNextBlockedByLiveActiveDispatchAndCannotHijack covers 4293.3:
// explicit `wp next KEY` by a foreign session must be refused while a live
// autopilot dispatch holds the task, and must never hijack next_session.
func TestExplicitWpNextBlockedByLiveActiveDispatchAndCannotHijack(t *testing.T) {
	t.Run("bound live dispatch refuses explicit take by another session", func(t *testing.T) {
		a := newSweepEnv(t)
		next, st := t3StartStep(a, "autopilot-app-2", "")

		// Real T3 session binds via its thread.
		realRes, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "t3-real", "SessionStart", func(h *HookEvent) {
			h.Source = "startup"
			h.T3ThreadID = "thr_abc"
			h.Branch = "autopilot-app-2"
			h.Cwd = "/work/wt-real"
		})})
		if err != nil {
			t.Fatal(err)
		}
		// Keep real session alive past ClaimLease while its claim lapses.
		a.setClock(a.clockNow().Add(ClaimLease + 5*time.Minute))
		if _, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "t3-real", "PostToolUse", func(h *HookEvent) {
			h.Branch = "autopilot-app-2"
		})}); err != nil {
			t.Fatal(err)
		}
		if err := a.s.expireRuns(a.ctx); err != nil {
			t.Fatal(err)
		}

		// Foreign session of the same agent tries explicit `wp next KEY`.
		forRes, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "t3-foreign", "SessionStart", func(h *HookEvent) {
			h.Source = "startup"
			h.Branch = "main"
			h.Cwd = "/work/other"
		})})
		if err != nil {
			t.Fatal(err)
		}
		foreign := *a.ag
		foreign.Session = forRes.Session
		if _, err := a.s.AgentTake(a.ctx, &foreign, next.Key, ""); err == nil {
			t.Fatalf("foreign session explicitly took %s while bound live autopilot session %d holds it", next.Key, realRes.Session)
		}
		var bound sql.NullInt64
		_ = a.s.db.R.QueryRow(`SELECT next_session FROM autopilot_steps WHERE id = ?`, st.id).Scan(&bound)
		if !bound.Valid || bound.Int64 != realRes.Session {
			t.Fatalf("next_session = %v, want %d", bound, realRes.Session)
		}
	})

	t.Run("unbound T3 dispatch refuses foreign explicit take and allows its own thread", func(t *testing.T) {
		a := newSweepEnv(t)
		next, st := t3StartStep(a, "autopilot-app-2", "/work/wt-app-2")

		// Claim expires while the real session hasn't hooked yet.
		a.setClock(a.clockNow().Add(ClaimLease + 5*time.Minute))
		if err := a.s.expireRuns(a.ctx); err != nil {
			t.Fatal(err)
		}

		// Foreign session on another branch/cwd must be refused and must NOT hijack next_session.
		forRes, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "t3-foreign", "SessionStart", func(h *HookEvent) {
			h.Source = "startup"
			h.Branch = "other-branch"
			h.Cwd = "/work/other"
		})})
		if err != nil {
			t.Fatal(err)
		}
		foreign := *a.ag
		foreign.Session = forRes.Session
		if _, err := a.s.AgentTake(a.ctx, &foreign, next.Key, ""); err == nil {
			t.Fatalf("foreign session hijacked unbound active dispatch on %s", next.Key)
		}
		var bound sql.NullInt64
		_ = a.s.db.R.QueryRow(`SELECT next_session FROM autopilot_steps WHERE id = ?`, st.id).Scan(&bound)
		if bound.Valid {
			t.Fatalf("foreign take hijacked next_session = %d, want NULL", bound.Int64)
		}

		// Real session in the step's thread can take and bind.
		realRes, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "t3-real", "SessionStart", func(h *HookEvent) {
			h.Source = "startup"
			h.T3ThreadID = "thr_abc"
			h.Branch = "autopilot-app-2"
			h.Cwd = "/work/wt-app-2"
		})})
		if err != nil {
			t.Fatal(err)
		}
		realActor := *a.ag
		realActor.Session = realRes.Session
		if _, err := a.s.AgentTake(a.ctx, &realActor, next.Key, ""); err != nil {
			t.Fatalf("real session in its own thread failed AgentTake: %v", err)
		}
		_ = a.s.db.R.QueryRow(`SELECT next_session FROM autopilot_steps WHERE id = ?`, st.id).Scan(&bound)
		if !bound.Valid || bound.Int64 != realRes.Session {
			t.Fatalf("next_session = %v, want %d", bound, realRes.Session)
		}
	})
}

// TestOtherSessionTerminalRunDoesNotClearBoundActiveDispatch covers 4293.4 & 4293.25:
// a different session ending its own run must not drop a live bound dispatch's
// active_issue, while the bound session's own terminal endRun clears it immediately.
func TestOtherSessionTerminalRunDoesNotClearBoundActiveDispatch(t *testing.T) {
	a := newSweepEnv(t)
	next, st := t3StartStep(a, "autopilot-app-2", "")

	// Bind live session S1.
	s1Res, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "t3-s1", "SessionStart", func(h *HookEvent) {
		h.Source = "startup"
		h.T3ThreadID = "thr_abc"
		h.Branch = "autopilot-app-2"
	})})
	if err != nil {
		t.Fatal(err)
	}
	// Create a second session S2 and open an extra run for S2 on the same issue.
	s2Res, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "t3-s2", "SessionStart", func(h *HookEvent) {
		h.Source = "startup"
		h.Branch = "other"
	})})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO agent_runs(issue_id, user_id, agent, session_id, started_at) VALUES (?,?,?,?,?)`,
		next.ID, a.admin.User.ID, "other/agent", s2Res.Session, a.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}

	// Ending S2's run as released via endRun must NOT clear S1's active_issue.
	if err := a.s.write(a.ctx, SystemActor(), func(t *tx) error {
		return a.s.endRun(a.ctx, t, next.ID, "other/agent", "released", nil)
	}); err != nil {
		t.Fatal(err)
	}
	var active sql.NullInt64
	_ = a.s.db.R.QueryRow(`SELECT active_issue FROM autopilot_steps WHERE id = ?`, st.id).Scan(&active)
	if !active.Valid || active.Int64 != next.ID {
		t.Fatalf("unrelated session's released run cleared bound S1's active_issue: got %v, want %d", active, next.ID)
	}
	if held, err := a.s.activeDispatchHeld(a.ctx, a.s.db.R, next.ID, 0, a.clockNow().UnixMilli()); err != nil || !held {
		t.Fatalf("bound live S1 lost activeDispatchHeld after unrelated run ended: held=%v err=%v", held, err)
	}

	// Ending S1's own run via endRun with outcome "done" MUST clear active_issue immediately.
	if err := a.s.write(a.ctx, SystemActor(), func(t *tx) error {
		return a.s.endRun(a.ctx, t, next.ID, a.ag.Agent, "done", nil)
	}); err != nil {
		t.Fatal(err)
	}
	_ = a.s.db.R.QueryRow(`SELECT active_issue FROM autopilot_steps WHERE id = ?`, st.id).Scan(&active)
	if active.Valid {
		t.Fatalf("bound session's own done run left active_issue = %v, want NULL", active)
	}
	_ = s1Res
}

// TestSilentCrashedSessionOnUnboundBranchAndDeadUnboundAtOnce covers 4293.10 & 4293.11:
// an unbound branch session that dies silently without SessionEnd must not hold
// forever, and a dead unbound start cleared by activeDispatchLive must not linger
// in atOnceCount for 10m.
func TestSilentCrashedSessionOnUnboundBranchAndDeadUnboundAtOnce(t *testing.T) {
	t.Run("crashed silent session on unbound branch releases after sessionEndedAfter", func(t *testing.T) {
		a := newSweepEnv(t)
		_, st := t3StartStep(a, "autopilot-app-2", "")

		// Insert an open session in the start's thread directly (simulating a
		// session that never bound to next_session and then crashed without
		// SessionEnd).
		now := a.clockNow().UnixMilli()
		if _, err := a.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, branch, t3_thread_id, state, started_at, last_seen_at)
			VALUES (?,?,?,?,?,?,?,?)`, a.admin.User.ID, "box", "crashed-1", "autopilot-app-2", "thr_abc", SessionWorking, now, now); err != nil {
			t.Fatal(err)
		}
		// Keep the step's own updated_at fresh at each check so UnboundStartHold's 6h
		// ceiling can't release the lock: only the session's silence may.
		touch := func() {
			if _, err := a.s.db.W.Exec(`UPDATE autopilot_steps SET updated_at = ? WHERE id = ?`, a.clockNow().UnixMilli(), st.id); err != nil {
				t.Fatal(err)
			}
		}
		activeIssue := func() sql.NullInt64 {
			var active sql.NullInt64
			_ = a.s.db.R.QueryRow(`SELECT active_issue FROM autopilot_steps WHERE id = ?`, st.id).Scan(&active)
			return active
		}

		// Silent for 23h (< sessionEndedAfter): the open session still holds the task,
		// well past the 6h ceiling.
		a.setClock(a.clockNow().Add(sessionEndedAfter - time.Hour))
		touch()
		if err := a.s.reconcileActiveDispatches(a.ctx, a.clockNow().UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if active := activeIssue(); !active.Valid {
			t.Fatal("open session silent for less than sessionEndedAfter lost active_issue, want held")
		}

		// Past sessionEndedAfter (24h) without SessionEnd: the silence releases it.
		a.setClock(a.clockNow().Add(2 * time.Hour))
		touch()
		if err := a.s.reconcileActiveDispatches(a.ctx, a.clockNow().UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if active := activeIssue(); active.Valid {
			t.Fatalf("crashed silent session on unbound branch kept active_issue = %v forever, want NULL", active)
		}
	})

	t.Run("dead unbound start cleared within 10m drops from atOnce immediately", func(t *testing.T) {
		a := newSweepEnv(t)
		_, st := t3StartStep(a, "autopilot-app-2", "")
		now := a.clockNow().UnixMilli()
		// An unbound session in the start's thread ran and sent SessionEnd 2m later.
		if _, err := a.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, branch, t3_thread_id, state, started_at, last_seen_at, ended_at)
			VALUES (?,?,?,?,?,?,?,?,?)`, a.admin.User.ID, "box", "dead-2m", "autopilot-app-2", "thr_abc", SessionEnded, now, now+60_000, now+120_000); err != nil {
			t.Fatal(err)
		}
		a.setClock(a.clockNow().Add(2 * time.Minute))
		if err := a.s.reconcileActiveDispatches(a.ctx, a.clockNow().UnixMilli()); err != nil {
			t.Fatal(err)
		}
		var active sql.NullInt64
		_ = a.s.db.R.QueryRow(`SELECT active_issue FROM autopilot_steps WHERE id = ?`, st.id).Scan(&active)
		if active.Valid {
			t.Fatalf("expected active_issue cleared after branch session ended, got %v", active)
		}
		if got := a.running(); len(got) != 0 {
			t.Fatalf("dead unbound start still counted in autopilotRunning within HandoffReserve: %v", got)
		}
	})
}

// TestBindSessionInStartThreadWithNoBranch covers 4293.26: a start that
// reported only its worktree (no branch) binds the session in its thread.
func TestBindSessionInStartThreadWithNoBranch(t *testing.T) {
	a := newSweepEnv(t)
	_, st := t3StartStep(a, "", "/work/wt-app-2")

	res, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "t3-wt", "SessionStart", func(h *HookEvent) {
		h.Source = "startup"
		h.Cwd = "/work/wt-app-2"
		h.T3ThreadID = "thr_abc"
	})})
	if err != nil {
		t.Fatal(err)
	}
	var bound sql.NullInt64
	_ = a.s.db.R.QueryRow(`SELECT next_session FROM autopilot_steps WHERE id = ?`, st.id).Scan(&bound)
	if !bound.Valid || bound.Int64 != res.Session {
		t.Fatalf("thread bind: next_session = %v, want %d", bound, res.Session)
	}
}

// TestBoundSilentSessionWithoutSessionEndReleasesDispatch covers 4293.27.
func TestBoundSilentSessionWithoutSessionEndReleasesDispatch(t *testing.T) {
	a := newSweepEnv(t)
	_, st := t3StartStep(a, "autopilot-app-2", "")

	if _, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "t3-quiet", "SessionStart", func(h *HookEvent) {
		h.Source = "startup"
		h.T3ThreadID = "thr_abc"
		h.Branch = "autopilot-app-2"
	})}); err != nil {
		t.Fatal(err)
	}
	// Advance past ClaimLease + strandedIdle with no further hooks, expire the run, reconcile.
	a.setClock(a.clockNow().Add(ClaimLease + strandedIdle + 5*time.Minute))
	if err := a.s.expireRuns(a.ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.s.reconcileActiveDispatches(a.ctx, a.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	var active sql.NullInt64
	_ = a.s.db.R.QueryRow(`SELECT active_issue FROM autopilot_steps WHERE id = ?`, st.id).Scan(&active)
	if active.Valid {
		t.Fatalf("silent bound session without open run kept active_issue = %v, want NULL", active)
	}
}

// TestUnboundStartExpiresAtSixHourCeiling covers 4293.28.
func TestUnboundStartExpiresAtSixHourCeiling(t *testing.T) {
	a := newSweepEnv(t)
	next, st := t3StartStep(a, "", "")

	// Expire the 2h claim lease; at 5h50m the unbound hold still protects the task.
	a.setClock(a.clockNow().Add(UnboundStartHold - 10*time.Minute))
	if err := a.s.expireRuns(a.ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.s.reconcileActiveDispatches(a.ctx, a.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if held, err := a.s.activeDispatchHeld(a.ctx, a.s.db.R, next.ID, 0, a.clockNow().UnixMilli()); err != nil || !held {
		t.Fatalf("at 5h50m: held=%v err=%v, want true", held, err)
	}

	// Past UnboundStartHold (6h05m): fallback ceiling releases active_issue.
	a.setClock(a.clockNow().Add(15 * time.Minute))
	if err := a.s.reconcileActiveDispatches(a.ctx, a.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	var active sql.NullInt64
	_ = a.s.db.R.QueryRow(`SELECT active_issue FROM autopilot_steps WHERE id = ?`, st.id).Scan(&active)
	if active.Valid {
		t.Fatalf("past 6h UnboundStartHold: active_issue = %v, want NULL", active)
	}
}

// TestReserveForStepHandlesUniqueConstraintAndRollsBackSavepoint covers 4293.29.
func TestReserveForStepHandlesUniqueConstraintAndRollsBackSavepoint(t *testing.T) {
	a := newSweepEnv(t)
	next, st1 := t3StartStep(a, "autopilot-app-2", "")

	// Clear the issue's claim lease so reserveForStep reaches active_issue protection.
	if _, err := a.s.db.W.Exec(`UPDATE issues SET claimed_by = '', claimed_until = NULL WHERE id = ?`, next.ID); err != nil {
		t.Fatal(err)
	}
	now := a.clockNow().UnixMilli()
	var st2ID int64
	if err := a.s.db.W.QueryRow(`INSERT INTO autopilot_steps(user_id, project_id, stop_at, state, due_at, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?) RETURNING id`,
		a.admin.User.ID, a.p.ID, now, StepStarting, now, now, now).Scan(&st2ID); err != nil {
		t.Fatal(err)
	}
	// 1. Live st1 held via activeDispatchHeld -> returns (false, nil), claimed_by untouched.
	var gotOK bool
	if err := a.s.write(a.ctx, SystemActor(), func(t *tx) error {
		var err error
		gotOK, err = a.s.reserveForStep(a.ctx, t, next.ID, a.ag.Agent, st2ID, 0)
		return err
	}); err != nil {
		t.Fatalf("reserveForStep returned unexpected error: %v", err)
	}
	if gotOK {
		t.Fatalf("reserveForStep succeeded for issue already held by step %d", st1.id)
	}
	// 2. Drive the SQLite UNIQUE constraint path directly: st1 holds active_issue
	// with next_session=NULL; pass transferFromSession=999 while temporarily making
	// st1 look unbound on session 999? Even simpler: bind st1 to session 999, then
	// clear next_session inside a second step? Wait: if st1 has next_session=NULL
	// and we pass transferFromSession=0, activeDispatchHeld stops it first.
	// To exercise the savepoint rollback on a missed claim UPDATE (n == 0 after
	// transfer), bind st1 to a real session, pass transferFromSession=that session,
	// and call reserveForStep when st2 is already NOT StepStarting -> rolls back
	// transfer so st1 KEEPS its active_issue!
	res, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "t3-own", "SessionStart", func(h *HookEvent) {
		h.Source = "startup"
		h.Branch = "autopilot-app-2"
	})})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE autopilot_steps SET state = ? WHERE id = ?`, StepStopped, st2ID); err != nil {
		t.Fatal(err)
	}
	if err := a.s.write(a.ctx, SystemActor(), func(t *tx) error {
		var err error
		gotOK, err = a.s.reserveForStep(a.ctx, t, next.ID, a.ag.Agent, st2ID, res.Session)
		return err
	}); err != nil {
		t.Fatalf("reserveForStep with non-starting step returned error: %v", err)
	}
	if gotOK {
		t.Fatalf("reserveForStep succeeded for stopped step")
	}
	var st1Active sql.NullInt64
	_ = a.s.db.R.QueryRow(`SELECT active_issue FROM autopilot_steps WHERE id = ?`, st1.id).Scan(&st1Active)
	if !st1Active.Valid || st1Active.Int64 != next.ID {
		t.Fatalf("failed transfer lost st1 active_issue (got %v, want %d): savepoint did not roll back", st1Active, next.ID)
	}
}

// TestStartingDispatchRefusesConcurrentForeignSessionExplicitTake covers PR #777
// review finding c10012: a pre-existing concurrent session of the same agent
// identity must not steal or bind a StepStarting reservation via explicit wp next KEY.
func TestStartingDispatchRefusesConcurrentForeignSessionExplicitTake(t *testing.T) {
	a := newSweepEnv(t)
	// Existing concurrent session started before autopilot dispatches the task.
	otherRes, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "concurrent-1", "SessionStart", func(h *HookEvent) {
		h.Source = "startup"
		h.Cwd = "/work/other"
	})})
	if err != nil {
		t.Fatal(err)
	}
	a.setClock(a.clockNow().Add(10 * time.Minute))

	next := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Reserved task", Agent: "claude"})
	a.tick(time.Minute)
	st := a.ownStep()
	if st.state != StepStarting || !st.nextIssue.Valid || st.nextIssue.Int64 != next.ID {
		t.Fatalf("expected StepStarting for %d, got %+v", next.ID, st)
	}

	concurrent := *a.ag
	concurrent.Session = otherRes.Session
	if _, err := a.s.AgentTake(a.ctx, &concurrent, next.Key, ""); err == nil {
		t.Fatalf("pre-existing concurrent session %d stole StepStarting reservation on %s", otherRes.Session, next.Key)
	}
	var bound sql.NullInt64
	_ = a.s.db.R.QueryRow(`SELECT next_session FROM autopilot_steps WHERE id = ?`, st.id).Scan(&bound)
	if bound.Valid {
		t.Fatalf("concurrent session hijacked StepStarting next_session = %d, want NULL", bound.Int64)
	}
}

// TestStartingDispatchOwnTakeSurvivesReservationLapse covers audits 4346.1
// and 4427.2: a runner whose prestart wp next KEY comes after HandoffReserve
// (10 minutes, say it waited for a slot) still takes its own task, because
// the step's active_issue lock, not the reservation lease, keeps others off
// it. What lets it through is the step's own launch job, not the agent name:
// another agent, the same agent from a person's CLI (no job token, with or
// without the prestart header), and another runner job are all refused.
func TestStartingDispatchOwnTakeSurvivesReservationLapse(t *testing.T) {
	a := newSweepEnv(t)
	next := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Slow start", Agent: "claude"})
	a.tick(time.Minute)
	st := a.ownStep()
	if st.state != StepStarting || !st.nextIssue.Valid || st.nextIssue.Int64 != next.ID {
		t.Fatalf("expected StepStarting for %d, got %+v", next.ID, st)
	}
	a.setClock(a.clockNow().Add(HandoffReserve + 20*time.Minute))

	refused := func(name string, who *Actor) {
		t.Helper()
		if _, err := a.s.AgentTake(a.ctx, who, next.Key, ""); err == nil {
			t.Fatalf("%s took %s from a starting autopilot dispatch", name, next.Key)
		}
	}
	other := *prestartActor(a, st)
	other.Agent = "codex"
	other.RunnerJob = 0
	refused("another agent identity", &other)
	cli := *a.ag
	cli.Session = 0
	refused("the same agent from a person's CLI", &cli)
	cli.Prestart = true
	refused("the same agent's wp start (prestart, no job token)", &cli)
	elsewhere := *prestartActor(a, st)
	elsewhere.RunnerJob = st.jobID.Int64 + 1000
	refused("another runner job", &elsewhere)

	if _, err := a.s.AgentTake(a.ctx, prestartActor(a, st), next.Key, ""); err != nil {
		t.Fatalf("autopilot's own prestart take after the reservation lapsed: %v", err)
	}
}

// TestOldSessionOnStartBranchDoesNotBind covers audit 4346.2 and the same
// gap in an explicit take: a session that began before the start does not
// become autopilot's session by moving onto the start's branch or into its
// worktree, through the hook, the sweep or wp next KEY.
func TestOldSessionOnStartBranchDoesNotBind(t *testing.T) {
	a := newSweepEnv(t)
	oldRes, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "old-1", "SessionStart", func(h *HookEvent) {
		h.Source = "startup"
		h.Branch = "main"
		h.Cwd = "/work/main"
	})})
	if err != nil {
		t.Fatal(err)
	}
	a.setClock(a.clockNow().Add(30 * time.Minute))
	next, st := t3StartStep(a, "autopilot-app-2", "/work/wt-app-2")
	bound := func() sql.NullInt64 {
		var b sql.NullInt64
		_ = a.s.db.R.QueryRow(`SELECT next_session FROM autopilot_steps WHERE id = ?`, st.id).Scan(&b)
		return b
	}

	// The old session moves onto the start's branch and worktree and prompts.
	oldActor := *a.ag
	oldActor.Session = oldRes.Session
	if _, err := a.s.SessionHook(a.ctx, &oldActor, []HookEvent{hook("box", "old-1", "UserPromptSubmit", func(h *HookEvent) {
		h.Branch = "autopilot-app-2"
		h.Cwd = "/work/wt-app-2"
		h.Prompt = "keep going"
	})}); err != nil {
		t.Fatal(err)
	}
	if b := bound(); b.Valid {
		t.Fatalf("hook bound session %d that began before the start", b.Int64)
	}
	if err := a.s.bindOwnSessions(a.ctx, a.admin.User.ID, a.p.ID, a.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if b := bound(); b.Valid {
		t.Fatalf("sweep bound session %d that began before the start", b.Int64)
	}
	if _, err := a.s.AgentTake(a.ctx, &oldActor, next.Key, ""); err == nil {
		t.Fatalf("session %d that began before the start took %s by being on its branch", oldRes.Session, next.Key)
	}

	// The start's own session, in its thread, still binds at SessionStart.
	a.tick(time.Minute)
	realRes, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "t3-real", "SessionStart", func(h *HookEvent) {
		h.Source = "startup"
		h.T3ThreadID = "thr_abc"
		h.Branch = "autopilot-app-2"
		h.Cwd = "/work/wt-app-2"
	})})
	if err != nil {
		t.Fatal(err)
	}
	if b := bound(); !b.Valid || b.Int64 != realRes.Session {
		t.Fatalf("next_session = %v, want the start's own session %d", b, realRes.Session)
	}
}

// TestUnrecognisedKickoffSessionBindsAndTakesItsTask covers audit 4427.1: the
// start's own session, whose first prompt Waypoint didn't recognise as the
// kickoff (its typed_prompts record lapsed, or T3 wrapped it in a way the
// unwrap doesn't know) and so counts as typed by a person, is still the
// start's: it runs in the T3 thread the runner started for it
// (startSessionHostSQL), on the start's branch and in its worktree. The hook
// binds it, the sweep binds it when the hook couldn't, and its own wp next
// KEY takes its task.
func TestUnrecognisedKickoffSessionBindsAndTakesItsTask(t *testing.T) {
	kickoff := "Waypoint started this session for the task. Continue where you left off."
	typedAt := func(a *apEnv, session int64) sql.NullInt64 {
		var v sql.NullInt64
		_ = a.s.db.R.QueryRow(`SELECT typed_at FROM agent_sessions WHERE id = ?`, session).Scan(&v)
		return v
	}
	check := func(t *testing.T, a *apEnv, next *IssueDetail, st *stepRow, session int64) {
		t.Helper()
		var b sql.NullInt64
		_ = a.s.db.R.QueryRow(`SELECT next_session FROM autopilot_steps WHERE id = ?`, st.id).Scan(&b)
		if !b.Valid || b.Int64 != session {
			t.Fatalf("next_session = %v, want the start's own session %d", b, session)
		}
		own := *a.ag
		own.Session = session
		if _, err := a.s.AgentTake(a.ctx, &own, next.Key, ""); err != nil {
			t.Fatalf("the start's own session couldn't take %s: %v", next.Key, err)
		}
	}

	t.Run("hook", func(t *testing.T) {
		a := newSweepEnv(t)
		next, st := t3StartStep(a, "autopilot-app-2", "/work/wt-app-2")
		a.tick(time.Minute)
		res, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{
			hook("box", "t3-unrec", "SessionStart", func(h *HookEvent) { h.Source = "startup"; h.T3ThreadID = "thr_abc" }),
			hook("box", "t3-unrec", "UserPromptSubmit", func(h *HookEvent) {
				h.Branch = "autopilot-app-2"
				h.Cwd = "/work/wt-app-2"
				h.Prompt = kickoff
				h.T3ThreadID = "thr_abc"
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		if !typedAt(a, res.Session).Valid {
			t.Fatal("test premise: the unrecognised kickoff should count as typed")
		}
		check(t, a, next, st, res.Session)
	})

	t.Run("sweep", func(t *testing.T) {
		a := newSweepEnv(t)
		next, st := t3StartStep(a, "autopilot-app-2", "/work/wt-app-2")
		a.tick(time.Minute)
		// Its prompt came with no branch or cwd, so the hook had nothing to
		// bind by; a later tool call reports where it runs.
		res, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{
			hook("box", "t3-unrec", "UserPromptSubmit", func(h *HookEvent) { h.Prompt = kickoff; h.T3ThreadID = "thr_abc" }),
			hook("box", "t3-unrec", "PostToolUse", func(h *HookEvent) {
				h.Branch = "autopilot-app-2"
				h.Cwd = "/work/wt-app-2"
				h.T3ThreadID = "thr_abc"
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		if !typedAt(a, res.Session).Valid {
			t.Fatal("test premise: the unrecognised kickoff should count as typed")
		}
		if err := a.s.bindOwnSessions(a.ctx, a.admin.User.ID, a.p.ID, a.clockNow().UnixMilli()); err != nil {
			t.Fatal(err)
		}
		check(t, a, next, st, res.Session)
	})
}

// TestPersonSessionInStartWorktreeDoesNotBind covers audit 4451.1 (4346.2's
// point again): a person's own session in an unbound start's worktree or on
// its branch never becomes autopilot's. Not one whose first prompt is the
// person's and that reports no T3 thread, nor one in another T3 thread even
// before anyone types; not through the hook, the minute sweep, an explicit
// wp next KEY or the start's liveness; and not through the job's own bind
// when it finishes (ownStartFinished's same-worktree fallback).
func TestPersonSessionInStartWorktreeDoesNotBind(t *testing.T) {
	a := newSweepEnv(t)
	next, st := t3StartStep(a, "autopilot-app-2", "/work/wt-app-2")
	bound := func() sql.NullInt64 {
		var b sql.NullInt64
		_ = a.s.db.R.QueryRow(`SELECT next_session FROM autopilot_steps WHERE id = ?`, st.id).Scan(&b)
		return b
	}
	sweep := func() {
		t.Helper()
		if err := a.s.bindOwnSessions(a.ctx, a.admin.User.ID, a.p.ID, a.clockNow().UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	live := func() bool {
		t.Helper()
		var open, ended bool
		if err := a.s.db.R.QueryRow(liveStartSessionSQL, liveStartSessionArgs(st.id, a.clockNow().Add(-sessionEndedAfter).UnixMilli())...).Scan(&open, &ended); err != nil {
			t.Fatal(err)
		}
		return open
	}
	a.tick(time.Minute)

	// The audit's case: a new session whose first prompt is a person's, on
	// the start's branch and in its worktree, with no T3 thread.
	person, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "person-1", "UserPromptSubmit", func(h *HookEvent) {
		h.Branch = "autopilot-app-2"
		h.Cwd = "/work/wt-app-2"
		h.Prompt = "what is on this branch?"
	})})
	if err != nil {
		t.Fatal(err)
	}
	if b := bound(); b.Valid {
		t.Fatalf("hook bound session %d on a person's prompt", b.Int64)
	}
	sweep()
	if b := bound(); b.Valid {
		t.Fatalf("sweep bound the person's session %d", b.Int64)
	}
	if live() {
		t.Fatal("the person's session keeps the unbound start live")
	}
	personActor := *a.ag
	personActor.Session = person.Session
	if _, err := a.s.AgentTake(a.ctx, &personActor, next.Key, ""); err == nil {
		t.Fatalf("the person's session %d took %s by being in its worktree", person.Session, next.Key)
	}

	// A person opens their own T3 thread on the start's worktree: not
	// autopilot's thread, so not its session, typed into or not.
	mine, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "person-t3", "SessionStart", func(h *HookEvent) {
		h.Source = "startup"
		h.Branch = "autopilot-app-2"
		h.Cwd = "/work/wt-app-2"
		h.T3ThreadID = "thr_mine"
	})})
	if err != nil {
		t.Fatal(err)
	}
	if b := bound(); b.Valid {
		t.Fatalf("hook bound session %d in another T3 thread", b.Int64)
	}
	sweep()
	if b := bound(); b.Valid {
		t.Fatalf("sweep bound session %d in another T3 thread (person's T3 %d)", b.Int64, mine.Session)
	}
	if live() {
		t.Fatal("a session in another T3 thread keeps the unbound start live")
	}

	// The start's own session, in autopilot's thread, still binds and holds it.
	own, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "t3-own", "SessionStart", func(h *HookEvent) {
		h.Source = "startup"
		h.Branch = "autopilot-app-2"
		h.Cwd = "/work/wt-app-2"
		h.T3ThreadID = "thr_abc"
	})})
	if err != nil {
		t.Fatal(err)
	}
	if b := bound(); !b.Valid || b.Int64 != own.Session {
		t.Fatalf("next_session = %v, want the start's own session %d", b, own.Session)
	}
}

// TestT3StartFinishDoesNotBindPersonSessionInWorktree: when a T3 start's job
// finishes before its session has reported its thread, ownStartFinished
// falls back to an open session in the start's worktree on the runner's
// machine with no thread. A session there that a person has typed into is
// theirs (audit 4451.1), so the fallback leaves it alone.
func TestT3StartFinishDoesNotBindPersonSessionInWorktree(t *testing.T) {
	a := newSweepEnv(t)
	next := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "T3 Task", Agent: "claude"})
	a.tick(time.Minute)
	st := a.ownStep()
	if _, err := a.s.AgentTake(a.ctx, prestartActor(a, st), next.Key, ""); err != nil {
		t.Fatal(err)
	}
	a.tick(time.Minute)
	person, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "person-1", "UserPromptSubmit", func(h *HookEvent) {
		h.Cwd = "/work/wt-app-2"
		h.Prompt = "what is in this worktree?"
	})})
	if err != nil {
		t.Fatal(err)
	}
	var runner int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM runners WHERE name = 'box'`).Scan(&runner); err != nil {
		t.Fatal(err)
	}
	st = a.ownStep()
	a.s.ownStartFinished(a.ctx, st, &RunnerJob{ID: st.jobID.Int64, State: "done", RunnerID: &runner}, AutopilotJobResult{
		Outcome: "started", Via: "t3", Branch: "autopilot-app-2", T3ThreadID: "thr_abc", Worktree: "/work/wt-app-2",
	}, a.clockNow().UnixMilli())
	var b sql.NullInt64
	var thread string
	_ = a.s.db.R.QueryRow(`SELECT next_session FROM autopilot_steps WHERE id = ?`, st.id).Scan(&b)
	_ = a.s.db.R.QueryRow(`SELECT t3_thread_id FROM agent_sessions WHERE id = ?`, person.Session).Scan(&thread)
	if b.Valid || thread != "" {
		t.Fatalf("the finished start took the person's session %d (next_session %v, its thread %q)", person.Session, b, thread)
	}
}

// TestPersonSessionEndingInStartWorktreeKeepsDispatch: the other side of
// audit 4451.1. A person's session in an unbound start's worktree is not
// the start's, so its ending doesn't count as the start's session having
// run and ended: the dispatch stays held and autopilot doesn't start the
// task again while its own session is still on its way.
func TestPersonSessionEndingInStartWorktreeKeepsDispatch(t *testing.T) {
	a := newSweepEnv(t)
	next, st := t3StartStep(a, "autopilot-app-2", "/work/wt-app-2")
	a.tick(time.Minute)
	if _, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{
		hook("box", "person-1", "UserPromptSubmit", func(h *HookEvent) {
			h.Branch = "autopilot-app-2"
			h.Cwd = "/work/wt-app-2"
			h.Prompt = "what is on this branch?"
		}),
		hook("box", "person-1", "SessionEnd", func(h *HookEvent) {
			h.Cwd = "/work/wt-app-2"
			h.EndReason = "other"
		}),
	}); err != nil {
		t.Fatal(err)
	}
	var active sql.NullInt64
	_ = a.s.db.R.QueryRow(`SELECT active_issue FROM autopilot_steps WHERE id = ?`, st.id).Scan(&active)
	if !active.Valid {
		t.Fatal("a person's session ending in the start's worktree freed its dispatch")
	}
	if held, err := a.s.activeDispatchHeld(a.ctx, a.s.db.R, next.ID, 0, a.clockNow().UnixMilli()); err != nil || !held {
		t.Fatalf("activeDispatchHeld = (%v, %v) after a person's session ended in the worktree, want held", held, err)
	}
}

// TestTypedInBoundSessionWithoutOpenRunStillCountsAtOnce: a person typed into a bound
// session after the step started, but its run ended paused (so handsOnTasks, which needs
// an open run, doesn't count it). The active_issue lock still holds the task, so
// autopilotRunning must count it: at_once can't undercount a live lock.
func TestTypedInBoundSessionWithoutOpenRunStillCountsAtOnce(t *testing.T) {
	a := newSweepEnv(t)
	next, st := t3StartStep(a, "autopilot-app-2", "")
	res, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "t3-typed", "SessionStart", func(h *HookEvent) {
		h.Source = "startup"
		h.Branch = "autopilot-app-2"
	})})
	if err != nil {
		t.Fatal(err)
	}
	now := a.clockNow().UnixMilli()
	// The person typed into the bound session; its run (if any) is paused, none is open.
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET typed_at = ?, last_seen_at = ? WHERE id = ?`, now+1, now+1, res.Session); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_runs SET ended_at = ?, outcome = 'paused' WHERE issue_id = ? AND ended_at IS NULL`, now+1, next.ID); err != nil {
		t.Fatal(err)
	}
	a.setClock(a.clockNow().Add(time.Minute))
	nowMs := a.clockNow().UnixMilli()
	if held, err := a.s.activeDispatchHeld(a.ctx, a.s.db.R, next.ID, 0, nowMs); err != nil || !held {
		t.Fatalf("precondition: lock must still be live: held=%v err=%v", held, err)
	}
	got, err := a.s.atOnceCount(a.ctx, a.s.db.R, a.admin.User.ID, a.p.ID, 0, true, nowMs)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("at_once = %v (step %d), want the live lock counted once", got, st.id)
	}
}

// TestPlainSessionInStartWorktreeIsNotTheStarts covers audit 4507.1: a
// person's plain-terminal session (no T3 thread) that starts in an unbound
// T3 start's worktree, on its branch, before anyone types in it, is not the
// start's. Not through the hook, the minute sweep, the start's liveness, an
// explicit wp next KEY or the job's own bind when it finishes, and its
// ending doesn't free the dispatch. Only the T3 thread the runner launched
// says which session is autopilot's.
func TestPlainSessionInStartWorktreeIsNotTheStarts(t *testing.T) {
	a := newSweepEnv(t)
	next, st := t3StartStep(a, "autopilot-app-2", "/work/wt-app-2")
	a.tick(time.Minute)
	plain, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "plain-1", "SessionStart", func(h *HookEvent) {
		h.Source = "startup"
		h.Branch = "autopilot-app-2"
		h.Cwd = "/work/wt-app-2"
	})})
	if err != nil {
		t.Fatal(err)
	}
	bound := func() sql.NullInt64 {
		var b sql.NullInt64
		_ = a.s.db.R.QueryRow(`SELECT next_session FROM autopilot_steps WHERE id = ?`, st.id).Scan(&b)
		return b
	}
	if b := bound(); b.Valid {
		t.Fatalf("hook bound the plain session %d (next_session %d)", plain.Session, b.Int64)
	}
	if err := a.s.bindOwnSessions(a.ctx, a.admin.User.ID, a.p.ID, a.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if b := bound(); b.Valid {
		t.Fatalf("sweep bound the plain session %d (next_session %d)", plain.Session, b.Int64)
	}
	var open, ended bool
	if err := a.s.db.R.QueryRow(liveStartSessionSQL, liveStartSessionArgs(st.id, a.clockNow().Add(-sessionEndedAfter).UnixMilli())...).Scan(&open, &ended); err != nil {
		t.Fatal(err)
	}
	if open || ended {
		t.Fatalf("the plain session counts in the start's liveness: open=%v ended=%v", open, ended)
	}
	plainActor := *a.ag
	plainActor.Session = plain.Session
	if _, err := a.s.AgentTake(a.ctx, &plainActor, next.Key, ""); err == nil {
		t.Fatalf("the plain session %d took %s by being in its worktree", plain.Session, next.Key)
	}
	if _, err := a.s.SessionHook(a.ctx, &plainActor, []HookEvent{hook("box", "plain-1", "SessionEnd", func(h *HookEvent) {
		h.Cwd = "/work/wt-app-2"
		h.EndReason = "other"
	})}); err != nil {
		t.Fatal(err)
	}
	if held, err := a.s.activeDispatchHeld(a.ctx, a.s.db.R, next.ID, 0, a.clockNow().UnixMilli()); err != nil || !held {
		t.Fatalf("activeDispatchHeld = (%v, %v) after the plain session ended, want held", held, err)
	}

	// The job's own bind when it finishes leaves a hooked session with no
	// thread alone too (it reported none, so it runs outside T3).
	b := newSweepEnv(t)
	next2 := b.issue(b.admin, IssueInput{Project: b.p.Key, Title: "T3 Task", Agent: "claude"})
	b.tick(time.Minute)
	st2 := b.ownStep()
	if _, err := b.s.AgentTake(b.ctx, prestartActor(b, st2), next2.Key, ""); err != nil {
		t.Fatal(err)
	}
	b.tick(time.Minute)
	plain2, err := b.s.SessionHook(b.ctx, b.ag, []HookEvent{hook("box", "plain-2", "SessionStart", func(h *HookEvent) {
		h.Source = "startup"
		h.Cwd = "/work/wt-app-2"
	})})
	if err != nil {
		t.Fatal(err)
	}
	var runner int64
	if err := b.s.db.R.QueryRow(`SELECT id FROM runners WHERE name = 'box'`).Scan(&runner); err != nil {
		t.Fatal(err)
	}
	st2 = b.ownStep()
	b.s.ownStartFinished(b.ctx, st2, &RunnerJob{ID: st2.jobID.Int64, State: "done", RunnerID: &runner}, AutopilotJobResult{
		Outcome: "started", Via: "t3", Branch: "autopilot-app-2", T3ThreadID: "thr_abc", Worktree: "/work/wt-app-2",
	}, b.clockNow().UnixMilli())
	var nb sql.NullInt64
	var thread string
	_ = b.s.db.R.QueryRow(`SELECT next_session FROM autopilot_steps WHERE id = ?`, st2.id).Scan(&nb)
	_ = b.s.db.R.QueryRow(`SELECT t3_thread_id FROM agent_sessions WHERE id = ?`, plain2.Session).Scan(&thread)
	if nb.Valid || thread != "" {
		t.Fatalf("the finished start took the plain session %d (next_session %v, its thread %q)", plain2.Session, nb, thread)
	}
}

// TestSessionWithoutThreadNeverStandsInForTheStart: the other half of audit
// 4507.1. A session that reports no T3 thread can't be told apart from a
// person's own in the start's worktree, so it isn't bound by guessing,
// typed or not; the dispatch stays held (no second start) until the
// start's own session shows up in its thread, and then that one binds.
func TestSessionWithoutThreadNeverStandsInForTheStart(t *testing.T) {
	a := newSweepEnv(t)
	next, st := t3StartStep(a, "autopilot-app-2", "/work/wt-app-2")
	a.tick(time.Minute)
	nothread, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{
		hook("box", "nothread-1", "SessionStart", func(h *HookEvent) {
			h.Source = "startup"
			h.Branch = "autopilot-app-2"
			h.Cwd = "/work/wt-app-2"
		}),
		hook("box", "nothread-1", "UserPromptSubmit", func(h *HookEvent) {
			h.Branch = "autopilot-app-2"
			h.Cwd = "/work/wt-app-2"
			h.Prompt = "Waypoint started this session for the task. Continue where you left off."
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.s.bindOwnSessions(a.ctx, a.admin.User.ID, a.p.ID, a.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	var b sql.NullInt64
	_ = a.s.db.R.QueryRow(`SELECT next_session FROM autopilot_steps WHERE id = ?`, st.id).Scan(&b)
	if b.Valid {
		t.Fatalf("a session with no thread (%d) was bound as the start's", nothread.Session)
	}
	a.tick(time.Minute)
	if a.ownJobs() != 1 {
		t.Fatalf("jobs = %d, want 1: the unbound start must keep holding %s", a.ownJobs(), next.Key)
	}
	own, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "t3-own", "SessionStart", func(h *HookEvent) {
		h.Source = "startup"
		h.Cwd = "/work/wt-app-2"
		h.T3ThreadID = "thr_abc"
	})})
	if err != nil {
		t.Fatal(err)
	}
	_ = a.s.db.R.QueryRow(`SELECT next_session FROM autopilot_steps WHERE id = ?`, st.id).Scan(&b)
	if !b.Valid || b.Int64 != own.Session {
		t.Fatalf("next_session = %v, want the start's own session %d in its thread", b, own.Session)
	}
}

// TestTypedBoundSessionWithHeldRunAndAnotherTaskCountsOnce covers audit
// 4507.2: a bound session a person typed into, whose dispatch run is held
// for review (so handsOnTasks skips that run) and which holds an open run
// on another task of the project (so handsOnTasks counts it by that one),
// is one session under way, not two.
func TestTypedBoundSessionWithHeldRunAndAnotherTaskCountsOnce(t *testing.T) {
	a := newSweepEnv(t)
	next, st := t3StartStep(a, "autopilot-app-2", "")
	res, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "t3-typed", "SessionStart", func(h *HookEvent) {
		h.Source = "startup"
		h.Branch = "autopilot-app-2"
		h.T3ThreadID = "thr_abc"
	})})
	if err != nil {
		t.Fatal(err)
	}
	var bound sql.NullInt64
	_ = a.s.db.R.QueryRow(`SELECT next_session FROM autopilot_steps WHERE id = ?`, st.id).Scan(&bound)
	if !bound.Valid || bound.Int64 != res.Session {
		t.Fatalf("precondition: next_session = %v, want %d", bound, res.Session)
	}
	var runID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM agent_runs WHERE issue_id = ? AND session_id = ? AND ended_at IS NULL`, next.ID, res.Session).Scan(&runID); err != nil {
		t.Fatalf("precondition: the dispatch run: %v", err)
	}
	now := a.clockNow().UnixMilli()
	if _, err := a.s.db.W.Exec(`INSERT INTO work_log(issue_id, run_id, kind, state, before_pr, created_at, updated_at) VALUES (?, ?, 'review', 'running', 'x', ?, ?)`,
		next.ID, runID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET typed_at = ?, last_seen_at = ? WHERE id = ?`, now+1, now+1, res.Session); err != nil {
		t.Fatal(err)
	}
	other := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Other", Agent: "claude"})
	typed := *a.ag
	typed.Session = res.Session
	if _, err := a.s.AgentTake(a.ctx, &typed, other.Key, ""); err != nil {
		t.Fatalf("the typed session's own take of another task: %v", err)
	}
	a.setClock(a.clockNow().Add(time.Minute))
	got, err := a.s.atOnceCount(a.ctx, a.s.db.R, a.admin.User.ID, a.p.ID, 0, true, a.clockNow().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("at_once = %v, want the one session counted once", got)
	}
}

// TestStartWithoutThreadHeldBySessionInItsWorktree (audit 4576.1): a start
// whose job reported no T3 thread can't bind a session by where it runs, but
// a session still open in the worktree it made keeps the task held past
// UnboundStartHold; once that session ends, the ceiling applies again.
func TestStartWithoutThreadHeldBySessionInItsWorktree(t *testing.T) {
	a := newSweepEnv(t)
	next := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "No thread", Agent: "claude"})
	a.tick(time.Minute)
	st := a.ownStep()
	if _, err := a.s.AgentTake(a.ctx, prestartActor(a, st), next.Key, ""); err != nil {
		t.Fatal(err)
	}
	a.ownDone(1, st, AutopilotJobResult{Outcome: "started", Via: "t3", Branch: "autopilot-app-2", Worktree: "/work/wt-app-2"})
	in := func(event string) {
		t.Helper()
		if _, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "quiet-1", event, func(h *HookEvent) {
			h.Source = "startup"
			h.Branch = "autopilot-app-2"
			h.Cwd = "/work/wt-app-2"
			h.Worktree = true
			h.EndReason = "other"
		})}); err != nil {
			t.Fatal(err)
		}
	}
	in("SessionStart")
	if err := a.s.bindOwnSessions(a.ctx, a.admin.User.ID, a.p.ID, a.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	var bound sql.NullInt64
	_ = a.s.db.R.QueryRow(`SELECT next_session FROM autopilot_steps WHERE id = ?`, st.id).Scan(&bound)
	if bound.Valid {
		t.Fatalf("precondition: a session with no thread bound by its worktree (next_session %d)", bound.Int64)
	}
	// Past the claim and UnboundStartHold, the session still heard from.
	for range 4 {
		a.setClock(a.clockNow().Add(UnboundStartHold / 3))
		in("PostToolUse")
	}
	if err := a.s.expireRuns(a.ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.s.reconcileActiveDispatches(a.ctx, a.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if held, err := a.s.activeDispatchHeld(a.ctx, a.s.db.R, next.ID, 0, a.clockNow().UnixMilli()); err != nil || !held {
		t.Fatalf("an open session in the start's worktree past UnboundStartHold: held=%v err=%v, want held", held, err)
	}
	in("SessionEnd")
	if err := a.s.reconcileActiveDispatches(a.ctx, a.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	var active sql.NullInt64
	_ = a.s.db.R.QueryRow(`SELECT active_issue FROM autopilot_steps WHERE id = ?`, st.id).Scan(&active)
	if active.Valid {
		t.Fatalf("once the worktree's session ended past UnboundStartHold, active_issue = %v, want NULL", active)
	}
}

// TestOtherEndedSessionInStartThreadDoesNotEndIt (audit 4576.3): a session in
// the start's T3 thread that ended but was about another task is not the
// start's, so it doesn't end the start before its own session hooks.
func TestOtherEndedSessionInStartThreadDoesNotEndIt(t *testing.T) {
	a := newSweepEnv(t)
	next, st := t3StartStep(a, "autopilot-app-2", "")
	other := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Other", Agent: "claude"})
	now := a.clockNow().UnixMilli()
	if _, err := a.s.db.W.Exec(`INSERT INTO agent_sessions (user_id, machine, cli_id, cwd, branch, state, started_at, last_seen_at, ended_at, t3_thread_id, issue_id)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`, a.admin.User.ID, "box", "earlier-1", "/work/app", "autopilot-app-2", SessionWorking, now, now, now, "thr_abc", other.ID); err != nil {
		t.Fatal(err)
	}
	d := activeDispatchRow{stepID: st.id, userID: a.admin.User.ID, projectID: a.p.ID, issueID: next.ID, state: StepStarted,
		createdAt: st.createdAt, updatedAt: now, nextThread: "thr_abc"}
	live, why, err := a.s.activeDispatchLiveReason(a.ctx, a.s.db.R, d, now+1)
	if err != nil || !live {
		t.Fatalf("activeDispatchLiveReason = (%v, %q, %v), want live", live, why, err)
	}
}

// TestRunningForSpendLeavesOutSessionAPersonTookOver (audit 4576.2): a bound
// dispatch's session a person typed into since it started is the person's:
// the week's-end plan's Running (autopilotRunning) leaves it out, while
// at_once still counts it once.
func TestRunningForSpendLeavesOutSessionAPersonTookOver(t *testing.T) {
	a := newSweepEnv(t)
	_, st := t3StartStep(a, "autopilot-app-2", "")
	res, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "t3-taken", "SessionStart", func(h *HookEvent) {
		h.Source = "startup"
		h.T3ThreadID = "thr_abc"
	})})
	if err != nil {
		t.Fatal(err)
	}
	var bound sql.NullInt64
	_ = a.s.db.R.QueryRow(`SELECT next_session FROM autopilot_steps WHERE id = ?`, st.id).Scan(&bound)
	if !bound.Valid || bound.Int64 != res.Session {
		t.Fatalf("precondition: next_session = %v, want %d", bound, res.Session)
	}
	now := a.clockNow().UnixMilli()
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET typed_at = ?, last_seen_at = ? WHERE id = ?`, now+1, now+1, res.Session); err != nil {
		t.Fatal(err)
	}
	a.setClock(a.clockNow().Add(time.Minute))
	nowMs := a.clockNow().UnixMilli()
	running, err := a.s.autopilotRunning(a.ctx, a.s.db.R, a.admin.User.ID, a.p.ID, 0, true, nowMs)
	if err != nil {
		t.Fatal(err)
	}
	if len(running) != 0 {
		t.Fatalf("autopilotRunning = %v, want the session the person took over left out", running)
	}
	atOnce, err := a.s.atOnceCount(a.ctx, a.s.db.R, a.admin.User.ID, a.p.ID, 0, true, nowMs)
	if err != nil {
		t.Fatal(err)
	}
	if len(atOnce) != 1 {
		t.Fatalf("at_once = %v, want the session counted once", atOnce)
	}
}

// TestDropDeadStepLockKeepsALiveDispatch (c10226): a caller whose guarded
// step update matched nothing drops the step's lock only when the dispatch
// it holds now is over, and gives its reservation back only then.
func TestDropDeadStepLockKeepsALiveDispatch(t *testing.T) {
	a := newSweepEnv(t)
	next, st := t3StartStep(a, "autopilot-app-2", "")
	if _, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "t3-live", "SessionStart", func(h *HookEvent) {
		h.Source = "startup"
		h.T3ThreadID = "thr_abc"
	})}); err != nil {
		t.Fatal(err)
	}
	if a.s.dropDeadStepLock(a.ctx, next.ID) {
		t.Fatal("dropDeadStepLock freed the task of a live started dispatch")
	}
	var active sql.NullInt64
	_ = a.s.db.R.QueryRow(`SELECT active_issue FROM autopilot_steps WHERE id = ?`, st.id).Scan(&active)
	if !active.Valid {
		t.Fatal("dropDeadStepLock cleared a live started dispatch's lock")
	}
	if _, err := a.s.db.W.Exec(`UPDATE autopilot_steps SET state = ? WHERE id = ?`, StepStopped, st.id); err != nil {
		t.Fatal(err)
	}
	if !a.s.dropDeadStepLock(a.ctx, next.ID) {
		t.Fatal("dropDeadStepLock kept the lock of a stopped step")
	}
}

// TestStoppedStartGivesBackLateClaim (c10225): autopilot stopped a start
// before its job's prestart take; the job claimed the task all the same, then
// found the step unwanted and started nothing. The claim and the prestart
// run go back once the job reports.
func TestStoppedStartGivesBackLateClaim(t *testing.T) {
	a := newSweepEnv(t)
	next := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Late claim", Agent: "claude"})
	a.tick(time.Minute)
	st := a.ownStep()
	if err := a.s.write(a.ctx, SystemActor(), func(t *tx) error {
		return a.s.stopOwnStart(a.ctx, t, st.id, "off", "autopilot was turned off")
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.AgentTake(a.ctx, prestartActor(a, st), next.Key, ""); err != nil {
		t.Fatal(err)
	}
	var claimedBy string
	_ = a.s.db.R.QueryRow(`SELECT claimed_by FROM issues WHERE id = ?`, next.ID).Scan(&claimedBy)
	if claimedBy == "" {
		t.Fatal("precondition: the late prestart take didn't claim the task")
	}
	a.ownDone(1, st, AutopilotJobResult{Outcome: "unwanted"})
	var openRuns int
	_ = a.s.db.R.QueryRow(`SELECT count(*) FROM agent_runs WHERE issue_id = ? AND ended_at IS NULL`, next.ID).Scan(&openRuns)
	_ = a.s.db.R.QueryRow(`SELECT claimed_by FROM issues WHERE id = ?`, next.ID).Scan(&claimedBy)
	if openRuns != 0 || claimedBy != "" {
		t.Fatalf("after the stopped start's job found it unwanted: openRuns=%d claimedBy=%q, want 0, \"\"", openRuns, claimedBy)
	}
}

// TestStoppedTooLateT3StartHoldsItsTask (audit 4660.1): autopilot stopped a T3
// start, but its job started the session all the same and no session has
// appeared in Waypoint. The task stays held like any unbound T3 start, so the
// claim's lease lapsing doesn't hand it to a second session.
func TestStoppedTooLateT3StartHoldsItsTask(t *testing.T) {
	a := newSweepEnv(t)
	next := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "T3 Task", Agent: "claude"})
	a.tick(time.Minute)
	st := a.ownStep()
	if err := a.s.write(a.ctx, SystemActor(), func(tx *tx) error {
		return a.s.stopOwnStart(a.ctx, tx, st.id, "prompted", "you prompted the session")
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.AgentTake(a.ctx, prestartActor(a, st), next.Key, ""); err != nil {
		t.Fatal(err)
	}
	a.ownDone(1, st, AutopilotJobResult{Outcome: "started", Via: "t3", Branch: "b-1", T3ThreadID: "thr_x"})
	for range 20 {
		a.tick(11 * time.Minute)
		if err := a.s.expireRuns(a.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if a.ownJobs() != 1 {
		t.Fatalf("%d jobs 3h40m after a stopped-too-late T3 start: %s was started again", a.ownJobs(), next.Key)
	}
}
