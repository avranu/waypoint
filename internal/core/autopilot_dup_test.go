package core

import (
	"database/sql"
	"testing"
	"time"
)

// t3Start is a T3 start for the one ready task: the sweep's job, the run T3's
// prestart opens (no session, as in production), and the job's "started".
// branch is what the job reports it made; "" reports none.
func t3Start(a *apEnv, branch string) *IssueDetail {
	a.t.Helper()
	next := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Next", Agent: "claude"})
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
	a.ownDone(1, st, AutopilotJobResult{Outcome: "started", Via: "t3", Branch: branch})
	return next
}

// t3Session is the session T3 started, as its first hook reports it: a
// checkout T3 didn't report as a worktree.
func t3Session(a *apEnv, cli, branch string) *Actor {
	a.t.Helper()
	res, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", cli, "SessionStart", func(h *HookEvent) {
		h.Source = "startup"
		h.Cwd = "/work/app"
		h.Branch = branch
	})})
	if err != nil {
		a.t.Fatal(err)
	}
	live := *a.ag
	live.Session = res.Session
	return &live
}

// work: hours pass in 11 minute ticks; the session works and is heard from.
func (a *apEnv) work(live *Actor, cli string, d time.Duration) {
	a.t.Helper()
	for n := time.Duration(0); n < d; n += 11 * time.Minute {
		a.tick(11 * time.Minute)
		if _, err := a.s.SessionHook(a.ctx, live, []HookEvent{hook("box", cli, "UserPromptSubmit", func(h *HookEvent) {
			h.Cwd = "/work/app"
			h.Prompt = "go on"
		})}); err != nil {
			a.t.Fatal(err)
		}
		if err := a.s.expireRuns(a.ctx); err != nil {
			a.t.Fatal(err)
		}
	}
}

func (a *apEnv) stepSession() (next sql.NullInt64) {
	a.t.Helper()
	if err := a.s.db.R.QueryRow(`SELECT next_session FROM autopilot_steps WHERE id = ?`, a.ownStep().id).Scan(&next); err != nil {
		a.t.Fatal(err)
	}
	return next
}

func (a *apEnv) held(issueID int64) bool {
	a.t.Helper()
	h, err := unboundStartHeld(a.ctx, a.s.db.R, issueID, a.clockNow().UnixMilli())
	if err != nil {
		a.t.Fatal(err)
	}
	return h
}

// WP-2334 (a): a session autopilot started in T3 holds its task for the
// claim's lease (ClaimLease) only. T3 reports no worktree and claims the task
// before the session exists, so the step was never bound to the session, the
// run has no session_id and the session's issue_id stays unset: at_once
// stopped counting it after HandoffReserve and lapsedHolds (which joins
// run.session_id and session.issue_id) didn't see it. Once the lease lapsed
// the task was ready again and the sweep started a second session on it, then
// a third, every ClaimLease, while the first was still working. Here nothing
// can be bound (the job reports no branch): the unbound-start hold carries it.
func TestSweepDoesNotRestartATaskALiveSessionHolds(t *testing.T) {
	a := newSweepEnv(t)
	next := t3Start(a, "")
	live := t3Session(a, "t3-1", "")
	a.work(live, "t3-1", 14*11*time.Minute)
	if a.ownJobs() != 1 {
		t.Fatalf("%d jobs after %v: autopilot started %s again while its first session is alive (running: %v)", a.ownJobs(), 14*11*time.Minute, next.Key, a.running())
	}
}

// (b) at_once 1 and a start nobody is bound to: it counts as running past the
// reserve, so the sweep starts nothing else while the task is held.
func TestAtOnceCountsAnUnboundStart(t *testing.T) {
	a := newSweepEnv(t)
	t3Start(a, "")
	a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Other", Agent: "claude"})
	a.setLimits(AutopilotLimits{AtOnce: ptrOf(1)})
	for range 3 {
		a.tick(11 * time.Minute)
	}
	if got := a.running(); len(got) != 1 {
		t.Fatalf("running = %v", got)
	}
	if a.ownJobs() != 1 {
		t.Fatalf("at_once 1 and an unbound start: %d jobs", a.ownJobs())
	}
}

// (c) The hold ends 6 hours after the start, and when a run on the task ends
// (the start is over).
func TestUnboundStartHoldLapses(t *testing.T) {
	a := newSweepEnv(t)
	next := t3Start(a, "")
	if !a.held(next.ID) {
		t.Fatal("not held right after the start")
	}
	a.setClock(a.clockNow().Add(UnboundStartHold - time.Minute))
	if !a.held(next.ID) {
		t.Fatal("not held just inside 6h")
	}
	a.setClock(a.clockNow().Add(2 * time.Minute))
	if a.held(next.ID) {
		t.Fatal("still held past 6h")
	}
	if len(a.running()) != 0 {
		t.Fatalf("still running past 6h: %v", a.running())
	}
	// Ended: a run on the task ended after the start.
	b := newSweepEnv(t)
	n2 := t3Start(b, "")
	b.tick(time.Hour)
	if !b.held(n2.ID) {
		t.Fatal("not held an hour in")
	}
	if _, err := b.s.db.W.Exec(`UPDATE agent_runs SET ended_at = ?, outcome = 'released' WHERE issue_id = ? AND ended_at IS NULL`, b.clockNow().UnixMilli(), n2.ID); err != nil {
		t.Fatal(err)
	}
	if b.held(n2.ID) {
		t.Fatal("held after the run ended")
	}
}

// (d) A T3 start whose session appears after the job reported it is bound to
// it by its branch; from then on the live session holds the task by the
// liveness guards, long past both the 2h lease and the 6h unbound hold.
func TestT3StartBindsASessionThatAppearsLater(t *testing.T) {
	a := newSweepEnv(t)
	next := t3Start(a, "autopilot-app-2")
	a.tick(time.Minute)
	if a.stepSession().Valid {
		t.Fatal("bound before any session")
	}
	live := t3Session(a, "t3-1", "autopilot-app-2")
	a.tick(time.Minute)
	if got := a.stepSession(); !got.Valid || got.Int64 != live.Session {
		t.Fatalf("step bound to %v, want %d", got, live.Session)
	}
	var issue, run sql.NullInt64
	_ = a.s.db.R.QueryRow(`SELECT issue_id FROM agent_sessions WHERE id = ?`, live.Session).Scan(&issue)
	_ = a.s.db.R.QueryRow(`SELECT session_id FROM agent_runs WHERE issue_id = ? AND ended_at IS NULL`, next.ID).Scan(&run)
	if issue.Int64 != next.ID || run.Int64 != live.Session {
		t.Fatalf("session issue %v, run session %v; want %d, %d", issue, run, next.ID, live.Session)
	}
	a.work(live, "t3-1", 8*time.Hour)
	if a.ownJobs() != 1 {
		t.Fatalf("%d jobs after 8h: the live bound session lost its task", a.ownJobs())
	}
}

// (e) Binding rests on the branch the start made: another session of the same
// user, on another branch, started after the step, is not bound to it.
func TestT3StartDoesNotBindAnotherSession(t *testing.T) {
	a := newSweepEnv(t)
	t3Start(a, "autopilot-app-2")
	other := t3Session(a, "t3-other", "autopilot-app-9")
	person := t3Session(a, "t3-person", "main")
	a.tick(time.Minute)
	if got := a.stepSession(); got.Valid {
		t.Fatalf("step bound to session %d (other %d, person %d)", got.Int64, other.Session, person.Session)
	}
}

// (f) A person who moves the task back frees it at once, bound or not.
func TestUnboundStartReleasedByAPerson(t *testing.T) {
	a := newSweepEnv(t)
	next := t3Start(a, "")
	a.tick(11 * time.Minute)
	if !a.held(next.ID) || len(a.running()) != 1 {
		t.Fatalf("held %v, running %v", a.held(next.ID), a.running())
	}
	if _, err := a.s.UpdateIssue(a.ctx, a.admin, next.Key, IssuePatch{Status: ptrOf(CatTodo)}); err != nil {
		t.Fatal(err)
	}
	if a.held(next.ID) || len(a.running()) != 0 {
		t.Fatalf("after the person moved it back: held %v, running %v", a.held(next.ID), a.running())
	}
}

// A run that merely paused (the agent idle, waiting for its person) is not an
// end of the start: the hold stays.
func TestUnboundStartHoldSurvivesAPause(t *testing.T) {
	a := newSweepEnv(t)
	next := t3Start(a, "")
	if _, err := a.s.db.W.Exec(`UPDATE agent_runs SET ended_at = ?, outcome = 'paused' WHERE issue_id = ? AND ended_at IS NULL`, a.clockNow().UnixMilli(), next.ID); err != nil {
		t.Fatal(err)
	}
	if !a.held(next.ID) {
		t.Fatal("a paused run released the hold")
	}
}

// A later step on the same task ends the earlier start's hold (audit 4251.11).
func TestUnboundStartHoldEndsWithALaterStep(t *testing.T) {
	a := newSweepEnv(t)
	next := t3Start(a, "")
	if !a.held(next.ID) {
		t.Fatal("not held right after the start")
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO autopilot_steps(user_id, project_id, stop_at, state, due_at, next_issue, created_at, updated_at) VALUES (?, ?, 1, ?, 1, ?, 1, 1)`,
		a.admin.User.ID, a.p.ID, StepFailed, next.ID); err != nil {
		t.Fatal(err)
	}
	if a.held(next.ID) {
		t.Fatal("still held with a later step on the task")
	}
}

// A session's open run on the task ends the unbound hold: the liveness guards
// decide from then on (audit 4251.11).
func TestUnboundStartHoldEndsWithASessionRun(t *testing.T) {
	a := newSweepEnv(t)
	next := t3Start(a, "")
	live := t3Session(a, "t3-1", "")
	if !a.held(next.ID) {
		t.Fatal("not held with a session that has no run on the task")
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_runs SET session_id = ? WHERE issue_id = ? AND ended_at IS NULL`, live.Session, next.ID); err != nil {
		t.Fatal(err)
	}
	if a.held(next.ID) {
		t.Fatal("still held with a session's open run on the task")
	}
}

// bindT3BranchSQL binds only a session that is the step's user's, open, free
// for the step's task and not another step's: each guard alone, with the
// session on the step's branch (audit 4251.9).
func TestT3BranchBindGuards(t *testing.T) {
	cases := []struct {
		name         string
		break_, mend func(a *apEnv, session, issue int64) error
	}{
		{"another user",
			func(a *apEnv, s, _ int64) error {
				u := a.user("other", false)
				_, err := a.s.db.W.Exec(`UPDATE agent_sessions SET user_id = ? WHERE id = ?`, u.User.ID, s)
				return err
			},
			func(a *apEnv, s, _ int64) error {
				_, err := a.s.db.W.Exec(`UPDATE agent_sessions SET user_id = ? WHERE id = ?`, a.admin.User.ID, s)
				return err
			}},
		{"ended",
			func(a *apEnv, s, _ int64) error {
				_, err := a.s.db.W.Exec(`UPDATE agent_sessions SET ended_at = ? WHERE id = ?`, a.clockNow().UnixMilli(), s)
				return err
			},
			func(a *apEnv, s, _ int64) error {
				_, err := a.s.db.W.Exec(`UPDATE agent_sessions SET ended_at = NULL WHERE id = ?`, s)
				return err
			}},
		{"another issue",
			func(a *apEnv, s, issue int64) error {
				_, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = (SELECT id FROM issues WHERE id != ? LIMIT 1) WHERE id = ?`, issue, s)
				return err
			},
			func(a *apEnv, s, _ int64) error {
				_, err := a.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = NULL WHERE id = ?`, s)
				return err
			}},
		{"named by another step",
			func(a *apEnv, s, _ int64) error {
				_, err := a.s.db.W.Exec(`INSERT INTO autopilot_steps(id, user_id, project_id, stop_at, state, due_at, next_session, created_at, updated_at) VALUES (999999, ?, ?, 1, ?, 1, ?, 1, 1)`,
					a.admin.User.ID, a.p.ID, StepFailed, s)
				return err
			},
			func(a *apEnv, _, _ int64) error {
				_, err := a.s.db.W.Exec(`DELETE FROM autopilot_steps WHERE id = 999999`)
				return err
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := newSweepEnv(t)
			next := t3Start(a, "autopilot-app-2")
			live := t3Session(a, "t3-1", "autopilot-app-2")
			step := a.ownStep().id
			bound := func() (next sql.NullInt64) {
				t.Helper()
				if err := a.s.db.R.QueryRow(`SELECT next_session FROM autopilot_steps WHERE id = ?`, step).Scan(&next); err != nil {
					t.Fatal(err)
				}
				return next
			}
			bind := func() {
				t.Helper()
				if err := a.s.bindOwnSessions(a.ctx, a.admin.User.ID, a.p.ID, a.clockNow().UnixMilli()); err != nil {
					t.Fatal(err)
				}
			}
			if err := c.break_(a, live.Session, next.ID); err != nil {
				t.Fatal(err)
			}
			bind()
			if got := bound(); got.Valid {
				t.Fatalf("step bound to session %d despite: %s", got.Int64, c.name)
			}
			if err := c.mend(a, live.Session, next.ID); err != nil {
				t.Fatal(err)
			}
			bind()
			if got := bound(); !got.Valid || got.Int64 != live.Session {
				t.Fatalf("step bound to %v once mended, want %d", got, live.Session)
			}
		})
	}
}
