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

// (d2) While a start waits for its session the branch bind changes no row, so
// the minute sweep neither rewrites the step nor logs a bind that didn't
// happen; once the session appears it binds exactly that start.
func TestT3BranchBindTouchesOnlyStartsItBinds(t *testing.T) {
	a := newSweepEnv(t)
	t3Start(a, "autopilot-app-2")
	bind := func() int64 {
		t.Helper()
		res, err := a.s.db.W.Exec(bindT3BranchSQL, a.admin.User.ID, a.p.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		n, _ := res.RowsAffected()
		return n
	}
	if n := bind(); n != 0 {
		t.Fatalf("no session yet, but the bind changed %d steps", n)
	}
	live := t3Session(a, "t3-1", "autopilot-app-2")
	if n := bind(); n != 1 {
		t.Fatalf("session on the branch: bind changed %d steps, want 1", n)
	}
	if got := a.stepSession(); !got.Valid || got.Int64 != live.Session {
		t.Fatalf("step bound to %v, want %d", got, live.Session)
	}
	if n := bind(); n != 0 {
		t.Fatalf("already bound, but the bind changed %d steps", n)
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

// (g) The session T3 started goes idle waiting for its person: its tool
// pauses the run (AgentPause ends it 'paused' and renews the claim for one
// lease only). Past that lease, with room under at_once, the sweep reaches
// reserve() for the task, and the unbound-start hold must refuse it: a pause
// is not the end of the start (audit 4229.1).
func TestSweepDoesNotRestartAPausedUnboundStart(t *testing.T) {
	a := newSweepEnv(t)
	next := t3Start(a, "")
	a.setLimits(AutopilotLimits{AtOnce: ptrOf(5)})
	a.tick(10 * time.Minute)
	if _, err := a.s.AgentPause(a.ctx, a.ag, next.Key, ""); err != nil {
		t.Fatal(err)
	}
	for range 18 {
		a.tick(10 * time.Minute)
		if err := a.s.expireRuns(a.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if a.ownJobs() != 1 {
		t.Fatalf("%d jobs 3h after a pause: autopilot started %s again while its session waits for its person", a.ownJobs(), next.Key)
	}
	if !a.held(next.ID) {
		t.Fatal("a paused unbound start isn't held")
	}
}

// (h) The branch bind takes only the start's own session: not one that ended,
// one that began before the step, one of another user, or one another step
// already has.
func TestT3BranchBindSkipsSessionsThatArentTheStarts(t *testing.T) {
	a := newSweepEnv(t)
	early := t3Session(a, "t3-early", "autopilot-app-2")
	a.tick(time.Minute)
	t3Start(a, "autopilot-app-2")
	ended := t3Session(a, "t3-ended", "autopilot-app-2")
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET ended_at = ? WHERE id = ?`, a.clockNow().UnixMilli(), ended.Session); err != nil {
		t.Fatal(err)
	}
	stranger := t3Session(a, "t3-stranger", "autopilot-app-2")
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET user_id = ? WHERE id = ?`, a.user("stranger", false).User.ID, stranger.Session); err != nil {
		t.Fatal(err)
	}
	taken := t3Session(a, "t3-taken", "autopilot-app-2")
	// A step of the person's own session (session_id set) already bound it.
	if _, err := a.s.db.W.Exec(`INSERT INTO autopilot_steps (user_id, project_id, session_id, stop_at, state, due_at, next_session, created_at, updated_at)
		SELECT user_id, project_id, ?, created_at, 'done', created_at, ?, created_at, updated_at FROM autopilot_steps WHERE id = ?`, taken.Session, taken.Session, a.ownStep().id); err != nil {
		t.Fatal(err)
	}
	a.tick(time.Minute)
	if got := a.stepSession(); got.Valid {
		t.Fatalf("step bound to session %d (early %d, ended %d, stranger %d, taken %d)", got.Int64, early.Session, ended.Session, stranger.Session, taken.Session)
	}
	live := t3Session(a, "t3-1", "autopilot-app-2")
	a.tick(time.Minute)
	if got := a.stepSession(); !got.Valid || got.Int64 != live.Session {
		t.Fatalf("step bound to %v, want %d", got, live.Session)
	}
}

// (j) A T3 start stopped too late: the job was past its "still wanted?" check,
// so T3 started the session and its prestart claimed the task all the same.
// The stopped step is bound to that session by the branch the job reports, as
// a started one is, so the live session keeps its task past the 2h lease
// instead of the sweep starting it a second time (WP-2334).
func TestT3StartStoppedTooLateIsBound(t *testing.T) {
	a := newSweepEnv(t)
	next := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Next", Agent: "claude"})
	a.tick(time.Minute)
	st := a.ownStep()
	if err := a.s.AutopilotStepAction(a.ctx, a.admin, st.id, "stop"); err != nil {
		t.Fatal(err)
	}
	prestarted := *a.ag
	prestarted.Session = 0
	if _, err := a.s.AgentTake(a.ctx, &prestarted, next.Key, ""); err != nil {
		t.Fatal(err)
	}
	a.ownDone(1, st, AutopilotJobResult{Outcome: "started", Via: "t3", Branch: "autopilot-app-2"})
	live := t3Session(a, "t3-1", "autopilot-app-2")
	a.tick(time.Minute)
	if got := a.stepSession(); !got.Valid || got.Int64 != live.Session {
		t.Fatalf("stopped step bound to %v, want %d", got, live.Session)
	}
	if st := a.ownStep(); st.state != StepStopped {
		t.Fatalf("step %s, want it to stay stopped", st.state)
	}
	var run sql.NullInt64
	_ = a.s.db.R.QueryRow(`SELECT session_id FROM agent_runs WHERE issue_id = ? AND ended_at IS NULL`, next.ID).Scan(&run)
	if run.Int64 != live.Session {
		t.Fatalf("run session %v, want %d", run, live.Session)
	}
	a.work(live, "t3-1", 4*time.Hour)
	if a.ownJobs() != 1 {
		t.Fatalf("%d jobs after 4h: autopilot started %s again while the session it started too late works it", a.ownJobs(), next.Key)
	}
}

// (k) The branch bind takes a session in the step's project only: one of
// another project on a branch of the same name isn't the start's.
func TestT3BranchBindSkipsAnotherProjectsSession(t *testing.T) {
	a := newSweepEnv(t)
	t3Start(a, "autopilot-app-2")
	elsewhere := t3Session(a, "t3-elsewhere", "autopilot-app-2")
	other := a.project(a.admin, "Other", "")
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET project_id = ? WHERE id = ?`, other.ID, elsewhere.Session); err != nil {
		t.Fatal(err)
	}
	a.tick(time.Minute)
	if got := a.stepSession(); got.Valid {
		t.Fatalf("step bound to session %d of another project", got.Int64)
	}
}

// (i) A later step on the task ends the earlier start's hold: once autopilot
// has moved on from a start (it was sent back and started again, and that
// start failed), the old start doesn't hold the task again.
func TestUnboundStartHoldEndsAtALaterStep(t *testing.T) {
	a := newSweepEnv(t)
	next := t3Start(a, "")
	if !a.held(next.ID) {
		t.Fatal("not held right after the start")
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO autopilot_steps (user_id, project_id, stop_at, state, due_at, next_issue, created_at, updated_at)
		SELECT user_id, project_id, ?, 'failed', ?, next_issue, ?, ? FROM autopilot_steps WHERE id = ?`,
		a.clockNow().UnixMilli(), a.clockNow().UnixMilli(), a.clockNow().UnixMilli(), a.clockNow().UnixMilli(), a.ownStep().id); err != nil {
		t.Fatal(err)
	}
	if a.held(next.ID) {
		t.Fatal("an earlier start still holds the task after a later step on it")
	}
}
