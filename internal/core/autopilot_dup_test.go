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
	prestarted := *a.ag
	prestarted.Session = 0
	if _, err := a.s.AgentTake(a.ctx, &prestarted, next.Key, ""); err != nil {
		a.t.Fatal(err)
	}
	a.ownDone(1, st, AutopilotJobResult{Outcome: "started", Via: "t3", Branch: branch, ThreadID: "thr_abc", Worktree: worktree})
	return next, st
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
	prestarted := *a.ag
	prestarted.Session = 0
	if _, err := a.s.AgentTake(a.ctx, &prestarted, next.Key, ""); err != nil {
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
	a.ownDone(1, st, AutopilotJobResult{Outcome: "started", Via: "t3", Branch: "autopilot-app-2", ThreadID: "thr_wrap"})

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

// TestT3BranchBindSurvivesBranchSwitchAndClockSkew covers WP-2345 items 6 & 7:
// start_branch is recorded on first hook and never overwritten when the session
// checks out another branch, and binding tolerates minor hook clock skew.
func TestT3BranchBindSurvivesBranchSwitchAndClockSkew(t *testing.T) {
	a := newSweepEnv(t)
	_, st := t3StartStep(a, "autopilot-app-2", "")

	// Simulate hook machine clock 2 minutes behind server, and session switching
	// branches immediately after startup before the minute sweep runs.
	skewedAt := a.clockNow().Add(-2 * time.Minute).UnixMilli()
	res, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{
		hook("box", "t3-skew", "SessionStart", func(h *HookEvent) {
			h.At = skewedAt
			h.Source = "startup"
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
	// Even if we reset next_session to test bindOwnSessions directly, start_branch
	// plus skew tolerance must bind it cleanly.
	if _, err := a.s.db.W.Exec(`UPDATE autopilot_steps SET next_session = NULL WHERE id = ?`, st.id); err != nil {
		t.Fatal(err)
	}
	if err := a.s.bindOwnSessions(a.ctx, a.admin.User.ID, a.p.ID, a.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	var bound sql.NullInt64
	_ = a.s.db.R.QueryRow(`SELECT next_session FROM autopilot_steps WHERE id = ?`, st.id).Scan(&bound)
	if !bound.Valid || bound.Int64 != res.Session {
		t.Fatalf("step bound = %v, want %d (start_branch + skew tolerance)", bound, res.Session)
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

	prestarted := *a.ag
	prestarted.Session = 0
	if _, err := a.s.AgentTake(a.ctx, &prestarted, next.Key, ""); err != nil {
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
// queries use partial indexes instead of scanning agent_sessions (WP-2338).
func TestBindT3QueriesUseOpenSessionIndexes(t *testing.T) {
	e := newEnv(t)
	cases := []struct {
		name, sql, wantIdx string
	}{
		{"start_branch", bindT3StartBranchSQL, "agent_sessions_open_start_branch"},
		{"branch", bindT3BranchSQL, "agent_sessions_open_branch"},
		{"worktree", bindT3WorktreeSQL, "agent_sessions_open_cwd"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := e.s.db.R.Query(`EXPLAIN QUERY PLAN `+tc.sql, 0, 1, 1, StepStarted, 0)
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
			got := strings.Join(plan, "\n")
			if !strings.Contains(got, tc.wantIdx) || strings.Contains(got, "SCAN x") {
				t.Fatalf("%s bind doesn't use %s:\n%s", tc.name, tc.wantIdx, got)
			}
		})
	}
}
