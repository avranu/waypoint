package core

import (
	"testing"
	"time"
)

// WP-2334: a session autopilot started in T3 holds its task for the claim's
// lease (ClaimLease) only. T3 reports no worktree and claims the task before
// the session exists, so the step is never bound to the session, the run has
// no session_id and the session's issue_id stays unset: at_once stops counting
// it after HandoffReserve and lapsedHolds (which joins run.session_id and
// session.issue_id) doesn't see it. Once the lease lapses the task is ready
// again and the sweep starts a second session on it, then a third, every
// ClaimLease, while the first is still working.
func TestSweepDoesNotRestartATaskALiveSessionHolds(t *testing.T) {
	a := newSweepEnv(t)
	next := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Next", Agent: "claude"})
	a.tick(time.Minute)
	if a.ownJobs() != 1 {
		t.Fatalf("first start: %d jobs", a.ownJobs())
	}
	st := a.ownStep()
	// The session T3 started: a hook from a checkout T3 didn't report as a
	// worktree, so the step can't be bound to it.
	res, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{hook("box", "t3-1", "SessionStart", func(h *HookEvent) {
		h.Source = "startup"
		h.Cwd = "/work/app"
	})})
	if err != nil {
		t.Fatal(err)
	}
	live := *a.ag
	live.Session = res.Session
	// T3 claims the task before the session exists, so the run has no session
	// (see bindOwnSessions) and the session's issue stays unset.
	prestarted := *a.ag
	prestarted.Session = 0
	if _, err := a.s.AgentTake(a.ctx, &prestarted, next.Key, ""); err != nil {
		t.Fatal(err)
	}
	a.ownDone(1, st, AutopilotJobResult{Outcome: "started", Via: "t3"})
	// Hours pass; the session works the whole time and is heard from.
	for range 14 {
		a.tick(11 * time.Minute)
		if _, err := a.s.SessionHook(a.ctx, &live, []HookEvent{hook("box", "t3-1", "UserPromptSubmit", func(h *HookEvent) {
			h.Cwd = "/work/app"
			h.Prompt = "go on"
		})}); err != nil {
			t.Fatal(err)
		}
		if err := a.s.expireRuns(a.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if a.ownJobs() != 1 {
		t.Fatalf("%d jobs after %v: autopilot started %s again while its first session is alive (running: %v)", a.ownJobs(), 14*11*time.Minute, next.Key, a.running())
	}
}
