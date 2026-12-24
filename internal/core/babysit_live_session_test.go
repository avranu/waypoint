package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// WP-2458: A non-Claude CLI/T3 session registered via EnsureCLISessionWithContext
// with Branch+Repo (including when it is b.sessionID, the session that shipped
// the PR) defers babysit runner dispatch while actively working on the branch.
func TestBabysitDefersToNonClaudeCLISessionOnSameBranch(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.sg.noRetry = true

	agyActor := *be.admin
	agyActor.Agent = "google/antigravity"
	sid := be.s.EnsureCLISessionWithContext(be.ctx, &agyActor, CLISessionContext{
		CLIID:    "agy-ship-1",
		Machine:  "box",
		CLI:      "antigravity",
		Cwd:      "/work/app",
		T3Thread: "t3-thread-1",
		Branch:   pr.HeadRef,
		Repo:     pr.Repo,
	})
	if sid == 0 {
		t.Fatalf("EnsureCLISessionWithContext returned 0 (err=%q)", agyActor.SessionErr)
	}
	agyActor.Session = sid

	sess, err := be.s.sessionByID(be.ctx, be.s.db.R, be.admin, sid)
	if err != nil {
		t.Fatal(err)
	}
	if sess.Branch != pr.HeadRef || !strings.EqualFold(sess.Repo, pr.Repo) {
		t.Fatalf("session branch/repo = (%q, %q), want (%q, %q)", sess.Branch, sess.Repo, pr.HeadRef, pr.Repo)
	}

	// Start babysit from the SAME Antigravity session (b.sessionID == sid).
	b, err := be.s.StartBabysit(be.ctx, &agyActor, pr.ID, BabysitInput{Via: "ship"})
	if err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if b.sessionID != sid {
		t.Fatalf("b.sessionID = %d, want %d", b.sessionID, sid)
	}

	be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
	if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
		t.Fatal(err)
	}
	be.s.babysitStep(be.ctx, pr.ID, false)

	cur := be.babysit()
	if cur.JobID != 0 || cur.Round != 0 || cur.State != BabysitWatching || !strings.HasPrefix(cur.Wait, liveSessionWaitPrefix) {
		t.Fatalf("expected non-Claude shipping session on same branch to defer babysit, got state=%q wait=%q round=%d job=%d",
			cur.State, cur.Wait, cur.Round, cur.JobID)
	}
}

// Audit 4742.25: the session that started the babysit defers it while it works
// the branch, and the babysit goes on once that same session ends.
func TestBabysitSelfSessionResumesWhenItEnds(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.sg.noRetry = true

	agy := *be.admin
	agy.Agent = "google/antigravity"
	sid := be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
		CLIID: "agy-self-1", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: pr.HeadRef, Repo: pr.Repo,
	})
	if sid == 0 {
		t.Fatalf("EnsureCLISessionWithContext returned 0 (err=%q)", agy.SessionErr)
	}
	agy.Session = sid
	if b, err := be.s.StartBabysit(be.ctx, &agy, pr.ID, BabysitInput{Via: "ship"}); err != nil || b.sessionID != sid {
		t.Fatalf("StartBabysit from the session: err=%v session=%d want %d", err, b.sessionID, sid)
	}
	be.s.Wait()
	be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
	if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
		t.Fatal(err)
	}
	be.step()
	if cur := be.babysit(); cur.JobID != 0 || !isLiveSessionWait(cur.Wait) {
		t.Fatalf("own working session should defer, got state=%q wait=%q job=%d", cur.State, cur.Wait, cur.JobID)
	}

	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE agent_sessions SET state = 'idle' WHERE id = ?`, sid); err != nil {
		t.Fatal(err)
	}
	be.step()
	if cur := be.babysit(); cur.JobID == 0 || cur.Round == 0 || isLiveSessionWait(cur.Wait) {
		t.Fatalf("babysit should resume once its own session is idle, got state=%q wait=%q round=%d job=%d", cur.State, cur.Wait, cur.Round, cur.JobID)
	}
}

// WP-2458: Repeated activity/heartbeats past liveSessionFresh keep deferring
// (proving sessCache does not create a staleness cliff), while silence past
// liveSessionFresh or exceeding liveSessionDeferMax on the same head resumes.
func TestBabysitLiveSessionActivityAndHeartbeatAvoidsCacheCliff(t *testing.T) {
	t.Run("repeated CLI calls and heartbeats keep deferring past liveSessionFresh then silence resumes", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		be.sg.noRetry = true
		pr := be.open()
		be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
		if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Via: "manual"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		agy := *be.admin
		agy.Agent = "google/antigravity"
		ctxIn := CLISessionContext{
			CLIID:   "agy-keepalive",
			Machine: "box",
			CLI:     "antigravity",
			Cwd:     "/work/app",
			Branch:  pr.HeadRef,
			Repo:    pr.Repo,
		}
		sid := be.s.EnsureCLISessionWithContext(be.ctx, &agy, ctxIn)
		if sid == 0 {
			t.Fatalf("EnsureCLISessionWithContext returned 0")
		}
		agy.Session = sid

		be.s.babysitStep(be.ctx, pr.ID, false)
		first := be.babysit()
		if first.JobID != 0 || !strings.HasPrefix(first.Wait, liveSessionWaitPrefix) {
			t.Fatalf("expected initial defer, got state=%q wait=%q job=%d", first.State, first.Wait, first.JobID)
		}

		// Step forward in 2-minute increments past liveSessionFresh (10m) up to
		// 14m using EnsureCLISessionWithContext (same headers — would have been
		// swallowed by a 5m sessCache without cliSessionTouchEvery=1m) and
		// HeartbeatSession.
		t0 := be.s.now()
		for _, mins := range []int{2, 4, 6, 8, 10, 12, 14} {
			now := t0.Add(time.Duration(mins) * time.Minute)
			be.setClock(now)
			if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ?`, now.UnixMilli()); err != nil {
				t.Fatal(err)
			}
			if mins%4 == 0 {
				if err := be.s.HeartbeatSession(be.ctx, &agy, ctxIn.CLIID, ctxIn.Machine, pr.HeadRef, pr.Repo); err != nil {
					t.Fatalf("HeartbeatSession at +%dm: %v", mins, err)
				}
			} else {
				if got := be.s.EnsureCLISessionWithContext(be.ctx, &agy, ctxIn); got != sid {
					t.Fatalf("EnsureCLISessionWithContext at +%dm = %d, want %d", mins, got, sid)
				}
			}
			be.s.babysitStep(be.ctx, pr.ID, false)
			cur := be.babysit()
			if cur.JobID != 0 || cur.Round != 0 || !strings.HasPrefix(cur.Wait, liveSessionWaitPrefix) {
				t.Fatalf("at +%dm expected continued deferral, got state=%q wait=%q round=%d job=%d",
					mins, cur.State, cur.Wait, cur.Round, cur.JobID)
			}
		}

		// Silence past liveSessionFresh (10m) resumes babysit even though we are
		// still below liveSessionDeferMax (30m): 14m + 11m = 25m < 30m.
		quiet := t0.Add(14*time.Minute + liveSessionFresh + time.Minute)
		be.setClock(quiet)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ?`, quiet.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		be.s.babysitStep(be.ctx, pr.ID, false)
		cur := be.babysit()
		if cur.Round == 0 || cur.JobID == 0 {
			t.Fatalf("expected resume after liveSessionFresh silence, got state=%q wait=%q round=%d job=%d",
				cur.State, cur.Wait, cur.Round, cur.JobID)
		}
	})

	t.Run("heartbeats past liveSessionDeferMax on same head still resume", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		be.sg.noRetry = true
		pr := be.open()
		be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
		if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Via: "manual"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		agy := *be.admin
		agy.Agent = "google/antigravity"
		sid := be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
			CLIID: "agy-cap", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: pr.HeadRef, Repo: pr.Repo,
		})
		agy.Session = sid

		be.s.babysitStep(be.ctx, pr.ID, false)
		first := be.babysit()
		if !strings.HasPrefix(first.Wait, liveSessionWaitPrefix) {
			t.Fatalf("expected defer, got %q", first.Wait)
		}

		later := first.WaitSince.Add(liveSessionDeferMax + time.Minute)
		be.setClock(later)
		if err := be.s.HeartbeatSession(be.ctx, &agy, "agy-cap", "box", pr.HeadRef, pr.Repo); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ?`, later.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		be.s.babysitStep(be.ctx, pr.ID, false)
		cur := be.babysit()
		if cur.Round == 0 || cur.JobID == 0 {
			t.Fatalf("expected resume after liveSessionDeferMax, got state=%q wait=%q round=%d job=%d",
				cur.State, cur.Wait, cur.Round, cur.JobID)
		}
		jobID := cur.JobID

		// A concurrent babysitStep before claim must NOT withdraw the replacement
		// round back into live-session deferral even though the live session is
		// still fresh (WP-2458 regression).
		be.s.babysitStep(be.ctx, pr.ID, false)
		afterStep := be.babysit()
		if afterStep.JobID != jobID || afterStep.State != BabysitWorking {
			t.Fatalf("concurrent babysitStep withdrew expired-defer replacement round: state=%q wait=%q job=%d (want job=%d working)",
				afterStep.State, afterStep.Wait, afterStep.JobID, jobID)
		}

		// RunnerPoll must IMMEDIATELY claim the replacement round rather than
		// skipping it and nudging babysitStep into an infinite withdraw/re-queue loop.
		runners, err := be.s.ownerRunners(be.ctx, be.admin.User.ID)
		if err != nil || len(runners) == 0 {
			t.Fatalf("ownerRunners: %v, %d", err, len(runners))
		}
		zero := 0.0
		work, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: runners[0].ID, Wait: &zero})
		if err != nil {
			t.Fatal(err)
		}
		if work.Job == nil || work.Job.ID != jobID {
			t.Fatalf("RunnerPoll after liveSessionDeferMax claimed %+v, want replacement round job #%d", work.Job, jobID)
		}

		// Pushing a NEW head SHA resets the per-head deferral budget so the live
		// session defers again on the new head.
		tPush := later.Add(time.Minute)
		be.setClock(tPush)
		if err := be.s.HeartbeatSession(be.ctx, &agy, "agy-cap", "box", pr.HeadRef, pr.Repo); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ?`, tPush.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		// Finish the claimed round on the old head, then push a new head with failing CI.
		if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, jobID, RunnerFinish{State: "failed", Error: "old head"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.push("9999999cccc")
		be.sg.setChecks("9999999cccc", CommitCheck{Name: "test", State: CheckFailed})
		if err := be.s.refreshHead(be.ctx, be.f, "me/app", "9999999cccc"); err != nil {
			t.Fatal(err)
		}
		be.s.babysitStep(be.ctx, pr.ID, false)
		onNewHead := be.babysit()
		if onNewHead.JobID != 0 || onNewHead.State != BabysitWatching || !strings.HasPrefix(onNewHead.Wait, liveSessionWaitPrefix) {
			t.Fatalf("expected fresh live-session deferral after pushing new head, got state=%q wait=%q job=%d",
				onNewHead.State, onNewHead.Wait, onNewHead.JobID)
		}
	})
}

// WP-2458: Deferred babysits wake immediately when EvSessionEnded or
// EvSessionFinished fires (without waiting for the periodic sweep), and a new
// push resets the per-head deferral budget.
func TestBabysitLiveSessionImmediateResumeOnEndFinishAndPush(t *testing.T) {
	t.Run("SessionEnd event wakes deferred babysit immediately", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		be.sg.noRetry = true
		pr := be.open()
		be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
		if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Via: "manual"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		live := *be.admin
		live.Agent = "anthropic/claude-code"
		if _, err := be.s.SessionHook(be.ctx, &live, []HookEvent{{
			Event: "SessionStart", SessionID: "live-end-1", Machine: "box", CLI: "claude",
			Cwd: "/work/app", Repo: pr.Repo, Branch: pr.HeadRef, At: be.s.nowMS(),
		}}); err != nil {
			t.Fatal(err)
		}
		be.s.babysitStep(be.ctx, pr.ID, false)
		if cur := be.babysit(); cur.JobID != 0 || !strings.HasPrefix(cur.Wait, liveSessionWaitPrefix) {
			t.Fatalf("expected defer, got state=%q wait=%q job=%d", cur.State, cur.Wait, cur.JobID)
		}

		// SessionEnd emits EvSessionEnded; onBabysitEvent must nudge the babysit immediately.
		if _, err := be.s.SessionHook(be.ctx, &live, []HookEvent{{
			Event: "SessionEnd", SessionID: "live-end-1", Machine: "box", CLI: "claude",
			EndReason: "exit", At: be.s.now().Add(time.Second).UnixMilli(),
		}}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if cur := be.babysit(); cur.Round == 0 || cur.JobID == 0 {
			t.Fatalf("expected immediate resume on SessionEnd, got state=%q wait=%q round=%d job=%d",
				cur.State, cur.Wait, cur.Round, cur.JobID)
		}
	})

	t.Run("EvSessionFinished wakes deferred babysit immediately", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		be.sg.noRetry = true
		pr := be.open()
		be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
		if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Via: "manual"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		live := *be.admin
		live.Agent = "anthropic/claude-code"
		if _, err := be.s.SessionHook(be.ctx, &live, []HookEvent{{
			Event: "SessionStart", SessionID: "live-fin-1", Machine: "box", CLI: "claude",
			Cwd: "/work/app", Repo: pr.Repo, Branch: pr.HeadRef, At: be.s.nowMS(),
		}}); err != nil {
			t.Fatal(err)
		}
		be.s.babysitStep(be.ctx, pr.ID, false)
		if cur := be.babysit(); cur.JobID != 0 || !strings.HasPrefix(cur.Wait, liveSessionWaitPrefix) {
			t.Fatalf("expected defer, got state=%q wait=%q job=%d", cur.State, cur.Wait, cur.JobID)
		}

		// Stop with empty pending marks the session idle and emits EvSessionFinished.
		if _, err := be.s.SessionHook(be.ctx, &live, []HookEvent{{
			Event: "Stop", SessionID: "live-fin-1", Machine: "box", CLI: "claude",
			Pending: &HookPending{}, At: be.s.now().Add(time.Second).UnixMilli(),
		}}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if cur := be.babysit(); cur.Round == 0 || cur.JobID == 0 {
			t.Fatalf("expected immediate resume on EvSessionFinished, got state=%q wait=%q round=%d job=%d",
				cur.State, cur.Wait, cur.Round, cur.JobID)
		}
	})

	t.Run("new push resets per-head deferral budget", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		be.sg.noRetry = true
		pr := be.open()
		be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
		if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Via: "manual"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		agy := *be.admin
		agy.Agent = "google/antigravity"
		sid := be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
			CLIID: "agy-push", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: pr.HeadRef, Repo: pr.Repo,
		})
		agy.Session = sid

		be.s.babysitStep(be.ctx, pr.ID, false)
		first := be.babysit()
		if !strings.HasPrefix(first.Wait, liveSessionWaitPrefix) {
			t.Fatalf("expected defer on first head, got %q", first.Wait)
		}

		// Advance 25m (close to 30m cap), push a new head, refresh session, fail checks on new head.
		t2 := first.WaitSince.Add(25 * time.Minute)
		be.setClock(t2)
		if err := be.s.HeartbeatSession(be.ctx, &agy, "agy-push", "box", pr.HeadRef, pr.Repo); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ?`, t2.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		be.push("8888888bbbb")
		be.sg.setChecks("8888888bbbb", CommitCheck{Name: "test", State: CheckFailed})
		if err := be.s.refreshHead(be.ctx, be.f, "me/app", "8888888bbbb"); err != nil {
			t.Fatal(err)
		}
		be.s.babysitStep(be.ctx, pr.ID, false)
		afterPush := be.babysit()
		if afterPush.JobID != 0 || !strings.HasPrefix(afterPush.Wait, liveSessionWaitPrefix) {
			t.Fatalf("expected fresh defer after push, got state=%q wait=%q job=%d", afterPush.State, afterPush.Wait, afterPush.JobID)
		}
		// Another 10m later (35m after original head, only 10m after new head): must STILL defer!
		t3 := t2.Add(10 * time.Minute)
		be.setClock(t3)
		if err := be.s.HeartbeatSession(be.ctx, &agy, "agy-push", "box", pr.HeadRef, pr.Repo); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ?`, t3.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		be.s.babysitStep(be.ctx, pr.ID, false)
		still := be.babysit()
		if still.JobID != 0 || !strings.HasPrefix(still.Wait, liveSessionWaitPrefix) {
			t.Fatalf("push did not reset defer budget: state=%q wait=%q job=%d", still.State, still.Wait, still.JobID)
		}
	})
}

// WP-2458: Centralized deferral in babysitRoundWithChurn protects ungated
// dispatch paths (takeUpHeldComments, reviveRound, readyCatchUp conflict).
func TestBabysitUngatedPathsDeferToLiveSession(t *testing.T) {
	t.Run("takeUpHeldComments defers while live session works then resumes", func(t *testing.T) {
		be, _ := restedOnComment(t, func(be *bsEnv) *Actor { return be.agent })
		pr := be.pr(7)
		// The session comes first: fresh checks wake the babysitter in the
		// background, which would queue its round before the session exists.
		agy := *be.admin
		agy.Agent = "google/antigravity"
		sid := be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
			CLIID: "agy-held", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: pr.HeadRef, Repo: pr.Repo,
		})
		if sid == 0 {
			t.Fatal("EnsureCLISessionWithContext returned 0")
		}
		be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckSuccess})
		if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
			t.Fatal(err)
		}

		be.s.babysitStep(be.ctx, pr.ID, false)
		cur := be.babysit()
		if cur.JobID != 0 || cur.State != BabysitWatching || !strings.HasPrefix(cur.Wait, liveSessionWaitPrefix) {
			t.Fatalf("takeUpHeldComments bypassed live session deferral: state=%q wait=%q job=%d", cur.State, cur.Wait, cur.JobID)
		}

		if _, err := be.s.SessionHook(be.ctx, &agy, []HookEvent{{
			Event: "SessionEnd", SessionID: "agy-held", Machine: "box", CLI: "antigravity", At: be.s.now().Add(time.Second).UnixMilli(),
		}}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if cur = be.babysit(); cur.JobID == 0 || !lastRound(cur).Assessor {
			t.Fatalf("expected assessor round once live session ended, got state=%q wait=%q rounds=%+v", cur.State, cur.Wait, cur.Rounds)
		}
	})

	t.Run("reviveRound defers while live session works then resumes", func(t *testing.T) {
		be, _ := restedOnComment(t, func(be *bsEnv) *Actor { return be.agent })
		pr := be.pr(7)
		// The session comes first: fresh checks wake the babysitter in the
		// background, which would queue its round before the session exists.
		agy := *be.admin
		agy.Agent = "google/antigravity"
		be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
			CLIID: "agy-revive", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: pr.HeadRef, Repo: pr.Repo,
		})
		be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckSuccess})
		if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
			t.Fatal(err)
		}

		be.s.reviveRound(be.ctx, pr.ID)
		be.s.Wait()
		cur := be.babysit()
		if cur.JobID != 0 || cur.State != BabysitWatching || !strings.HasPrefix(cur.Wait, liveSessionWaitPrefix) {
			t.Fatalf("reviveRound bypassed live session deferral: state=%q wait=%q job=%d", cur.State, cur.Wait, cur.JobID)
		}

		if _, err := be.s.SessionHook(be.ctx, &agy, []HookEvent{{
			Event: "SessionEnd", SessionID: "agy-revive", Machine: "box", CLI: "antigravity", At: be.s.now().Add(time.Second).UnixMilli(),
		}}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if cur = be.babysit(); cur.JobID == 0 || !lastRound(cur).Assessor {
			t.Fatalf("expected assessor round after live session ended, got state=%q wait=%q rounds=%+v", cur.State, cur.Wait, cur.Rounds)
		}

		// Direct reviveRound -> babysitRoundBy path (refused protected file outside diff) also defers.
		be2 := refusedAndRested(t, false)
		pr2 := be2.pr(7)
		agy2 := *be2.admin
		agy2.Agent = "google/antigravity"
		be2.s.EnsureCLISessionWithContext(be2.ctx, &agy2, CLISessionContext{
			CLIID: "agy-revive-2", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: pr2.HeadRef, Repo: pr2.Repo,
		})
		be2.s.reviveRound(be2.ctx, pr2.ID)
		be2.s.Wait()
		cur2 := be2.babysit()
		if cur2.JobID != 0 || cur2.State != BabysitWatching || !strings.HasPrefix(cur2.Wait, liveSessionWaitPrefix) {
			t.Fatalf("direct reviveRound bypassed live session deferral: state=%q wait=%q job=%d", cur2.State, cur2.Wait, cur2.JobID)
		}
	})

	t.Run("readyCatchUp conflict defers while live session works then resumes", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		be.disarm(7)
		be.sg.behind = map[string]bool{pr.HeadSHA: true}
		be.sg.updateErr = &forgeAPIError{method: "POST", path: "/repos/me/app/pulls/7/update", status: 409, body: "merge conflict"}

		agy := *be.admin
		agy.Agent = "google/antigravity"
		be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
			CLIID: "agy-catchup", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: pr.HeadRef, Repo: pr.Repo,
		})

		be.ci(pr.HeadSHA, CheckSuccess)
		be.step()
		cur := be.babysit()
		if len(be.jobs()) != 0 || cur.State != BabysitWatching || !strings.HasPrefix(cur.Wait, liveSessionWaitPrefix) {
			t.Fatalf("readyCatchUp conflict bypassed live session deferral: jobs=%d state=%q wait=%q", len(be.jobs()), cur.State, cur.Wait)
		}

		if _, err := be.s.SessionHook(be.ctx, &agy, []HookEvent{{
			Event: "SessionEnd", SessionID: "agy-catchup", Machine: "box", CLI: "antigravity", At: be.s.now().Add(time.Second).UnixMilli(),
		}}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if len(be.jobs()) != 1 {
			cur = be.babysit()
			t.Fatalf("expected conflict round once live session ended: jobs=%d state=%q wait=%q", len(be.jobs()), cur.State, cur.Wait)
		}
	})
}

// WP-2458: An already-queued babysit round is skipped by RunnerPoll (without
// head-of-line blocking unrelated jobs), withdrawn by babysitStep, and resumes
// cleanly once the live session ends.
func TestBabysitQueuedRoundDeferredAtClaimAndWithdrawn(t *testing.T) {
	t.Run("RunnerPoll skips deferred babysit round and claims unrelated job without HOL blocking", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		be.sg.noRetry = true
		pr := be.open()
		be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
		if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
		be.start(pr)
		be.step()

		b := be.babysit()
		if b.JobID == 0 {
			t.Fatalf("expected queued babysit job, got state=%q wait=%q", b.State, b.Wait)
		}
		babysitJobID := b.JobID

		// Enqueue an unrelated lower-ID-after-babysit job for the same runner owner.
		unrelated, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
			Kind:    JobAgent,
			OwnerID: be.admin.User.ID,
			Input:   json.RawMessage(`{"cli":"claude","prompt":"hi","repo":"https://git.example.com/me/app.git"}`),
			Timeout: 600,
		})
		if err != nil {
			t.Fatal(err)
		}

		runners, err := be.s.ownerRunners(be.ctx, be.admin.User.ID)
		if err != nil || len(runners) == 0 {
			t.Fatalf("ownerRunners: %v, %d", err, len(runners))
		}
		queued := func(id int64) (why string, ahead int) {
			t.Helper()
			j, err := scanJob(be.s.db.R.QueryRowContext(be.ctx, `SELECT `+jobCols+` FROM runner_jobs j LEFT JOIN users cu ON cu.id = j.created_by WHERE j.id = ?`, id))
			if err != nil {
				t.Fatal(err)
			}
			if ahead, err = be.s.jobsAhead(be.ctx, j, runners); err != nil {
				t.Fatal(err)
			}
			return be.s.queuedWhy(be.ctx, j), ahead
		}
		if why, _ := queued(babysitJobID); strings.Contains(why, "agent session") {
			t.Fatalf("babysit job with no live session waits for %q", why)
		}
		if _, ahead := queued(unrelated.ID); ahead != 1 {
			t.Fatalf("jobs ahead of the unrelated job = %d, want the babysit job", ahead)
		}

		// A live session now becomes active on the PR's branch BEFORE the runner claims babysitJobID.
		agy := *be.admin
		agy.Agent = "google/antigravity"
		be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
			CLIID: "agy-queued", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: pr.HeadRef, Repo: pr.Repo,
		})

		// The queue says so (audit 4742.3 and 4742.4).
		if why, _ := queued(babysitJobID); !strings.Contains(why, "agent session working on this pull request's branch") {
			t.Fatalf("deferred babysit job waits for %q", why)
		}
		if why, ahead := queued(unrelated.ID); ahead != 0 || !strings.Contains(strings.ToLower(why), "this job is next.") {
			t.Fatalf("deferred babysit job counts as ahead: %d, %q", ahead, why)
		}

		zero := 0.0
		work, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: runners[0].ID, Wait: &zero})
		if err != nil {
			t.Fatal(err)
		}
		if work.Job == nil || work.Job.ID != unrelated.ID {
			t.Fatalf("RunnerPoll claimed %+v, want unrelated job #%d (not babysit job #%d)", work.Job, unrelated.ID, babysitJobID)
		}

		// Wait for the nudge from claimable/frontRounds to withdraw the queued babysit round.
		be.s.Wait()
		var jobState, jobErr string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT state, error FROM runner_jobs WHERE id = ?`, babysitJobID).Scan(&jobState, &jobErr); err != nil {
			t.Fatal(err)
		}
		if jobState != "cancelled" || !strings.Contains(jobErr, "live session") {
			t.Fatalf("babysit job #%d = (%q, %q), want cancelled with live session reason", babysitJobID, jobState, jobErr)
		}
		cur := be.babysit()
		if cur.JobID != 0 || cur.Round != 0 || cur.State != BabysitWatching || !strings.HasPrefix(cur.Wait, liveSessionWaitPrefix) {
			t.Fatalf("babysit after withdrawal = state=%q wait=%q round=%d job=%d", cur.State, cur.Wait, cur.Round, cur.JobID)
		}

		// Ending the live session resumes and queues a fresh round cleanly.
		if _, err := be.s.SessionHook(be.ctx, &agy, []HookEvent{{
			Event: "SessionEnd", SessionID: "agy-queued", Machine: "box", CLI: "antigravity", At: be.s.now().Add(time.Second).UnixMilli(),
		}}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		resumed := be.babysit()
		if resumed.JobID == 0 || resumed.JobID == babysitJobID || resumed.Round != 1 {
			t.Fatalf("expected fresh round 1 after session end, got round=%d job=%d (old=%d) state=%q wait=%q",
				resumed.Round, resumed.JobID, babysitJobID, resumed.State, resumed.Wait)
		}
	})

	t.Run("claimRunnerJob re-checks live session inside write tx on race", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		be.sg.noRetry = true
		pr := be.open()
		be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
		if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
		be.start(pr)
		be.step()

		b := be.babysit()
		if b.JobID == 0 {
			t.Fatalf("expected queued babysit job")
		}
		unrelated, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
			Kind:    JobAgent,
			OwnerID: be.admin.User.ID,
			Input:   json.RawMessage(`{"cli":"claude","prompt":"hi","repo":"https://git.example.com/me/app.git"}`),
			Timeout: 600,
		})
		if err != nil {
			t.Fatal(err)
		}

		// Inject a live session right between candidate selection and the write tx.
		agy := *be.admin
		agy.Agent = "google/antigravity"
		be.s.runners.claimBeforeWrite = func(attempt int) {
			if attempt == 0 {
				be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
					CLIID: "agy-race", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: pr.HeadRef, Repo: pr.Repo,
				})
			}
		}
		t.Cleanup(func() { be.s.runners.claimBeforeWrite = nil })

		runners, _ := be.s.ownerRunners(be.ctx, be.admin.User.ID)
		zero := 0.0
		work, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: runners[0].ID, Wait: &zero})
		if err != nil {
			t.Fatal(err)
		}
		if work.Job == nil || work.Job.ID != unrelated.ID {
			t.Fatalf("raced RunnerPoll claimed %+v, want unrelated job #%d", work.Job, unrelated.ID)
		}
		be.s.Wait()
		if cur := be.babysit(); cur.JobID != 0 || !strings.HasPrefix(cur.Wait, liveSessionWaitPrefix) {
			t.Fatalf("expected raced babysit round to be withdrawn, got state=%q wait=%q job=%d", cur.State, cur.Wait, cur.JobID)
		}
	})
}

// WP-2458: A runner job actor (RunnerJob != 0) cannot create/touch a CLI
// session or heartbeat one, so a babysit round can never self-defer.
func TestRunnerJobActorCannotCreateOrTouchCLISession(t *testing.T) {
	be := newBabysitEnv(t)
	pr := be.open()
	runnerActor := *be.admin
	runnerActor.Agent = "anthropic/claude-code"
	runnerActor.RunnerJob = 42

	if id := be.s.EnsureCLISessionWithContext(be.ctx, &runnerActor, CLISessionContext{
		CLIID: "runner-job-cli", Machine: "runner", CLI: "antigravity", Cwd: "/work/app", Branch: pr.HeadRef, Repo: pr.Repo,
	}); id != 0 {
		t.Fatalf("RunnerJob actor created CLI session %d, want 0", id)
	}

	// Even if given an existing session ID, RecordSessionActivity and HeartbeatSession refuse.
	agy := *be.admin
	agy.Agent = "google/antigravity"
	sid := be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
		CLIID: "real-cli", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: "old-branch", Repo: pr.Repo,
	})
	if sid == 0 {
		t.Fatal("EnsureCLISessionWithContext returned 0")
	}
	t0 := be.s.now()
	be.setClock(t0.Add(3 * time.Minute))

	runnerActor.Session = sid
	be.s.RecordSessionActivity(be.ctx, &runnerActor, sid, "real-cli", "box", pr.HeadRef, pr.Repo)
	if err := be.s.HeartbeatSession(be.ctx, &runnerActor, "real-cli", "box", pr.HeadRef, pr.Repo); err != ErrForbidden {
		t.Fatalf("HeartbeatSession as RunnerJob = %v, want ErrForbidden", err)
	}
	sess, err := be.s.sessionByID(be.ctx, be.s.db.R, be.admin, sid)
	if err != nil {
		t.Fatal(err)
	}
	if sess.Branch != "old-branch" || sess.LastSeenAt.UnixMilli() != t0.UnixMilli() {
		t.Fatalf("RunnerJob actor mutated session: branch=%q last_seen=%v (want old-branch, %v)", sess.Branch, sess.LastSeenAt, t0)
	}
}

// Audit 4742.10 and 4742.13: a babysit round's own CLI posts hooks with the
// job's token. Killed before its Stop hook, its session stays "working" on the
// branch, and must not hold up the next round. Once a person resumes that
// session it counts like any other, and so do other jobs' sessions.
func TestBabysitRoundsOwnSessionDoesNotDeferNextRound(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	be.sg.noRetry = true
	pr := be.open()
	be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
	if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
		t.Fatal(err)
	}
	be.start(pr)
	be.step()
	round := be.babysit().JobID
	if round == 0 {
		t.Fatal("no babysit round queued")
	}
	other, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind:    JobAgent,
		OwnerID: be.admin.User.ID,
		Input:   json.RawMessage(`{"cli":"claude","prompt":"hi","repo":"https://git.example.com/me/app.git"}`),
		Timeout: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		job  int64
		want bool
	}{
		{"babysit round", round, false},
		{"resumed by a person", 0, true},
		{"another job", other.ID, true},
	} {
		actor := *be.admin
		actor.Agent = "anthropic/claude-code"
		actor.RunnerJob = tc.job
		if _, err := be.s.SessionHook(be.ctx, &actor, []HookEvent{{
			Event: "SessionStart", SessionID: "round-1", Machine: "box", CLI: "claude", Cwd: "/work/app",
			Branch: pr.HeadRef, Repo: pr.Repo, At: be.s.nowMS(),
		}}); err != nil {
			t.Fatal(err)
		}
		if who, got := be.s.liveSessionOnPR(be.ctx, be.babysit(), pr); got != tc.want {
			t.Errorf("%s: deferring = %v (%q), want %v", tc.name, got, who, tc.want)
		}
	}
}

// WP-2458, audit 4742.1 and 4742.7: RecordSessionActivity and HeartbeatSession
// refresh last_seen_at and branch for a working session, and never change the
// state of an idle, waiting or ended one, which its hooks own.
func TestSessionActivityRefreshesOnlyWorkingSessions(t *testing.T) {
	be := newBabysitEnv(t)
	t0 := be.s.now()
	live := *be.admin
	live.Agent = "anthropic/claude-code"

	res, err := be.s.SessionHook(be.ctx, &live, []HookEvent{{
		Event: "SessionStart", SessionID: "act-1", Machine: "box", CLI: "claude", Cwd: "/work/app", At: t0.UnixMilli(),
	}})
	if err != nil || res.Session == 0 {
		t.Fatalf("SessionHook: %v, %d", err, res.Session)
	}
	sid := res.Session

	// 1. Working session: activity after 2m refreshes last_seen_at and records branch/repo.
	t1 := t0.Add(2 * time.Minute)
	be.setClock(t1)
	be.s.RecordSessionActivity(be.ctx, &live, sid, "act-1", "box", "feat/wp-2458", "me/app")
	sess, err := be.s.sessionByID(be.ctx, be.s.db.R, be.admin, sid)
	if err != nil {
		t.Fatal(err)
	}
	if sess.LastSeenAt.UnixMilli() != t1.UnixMilli() || sess.Branch != "feat/wp-2458" || !strings.EqualFold(sess.Repo, "me/app") {
		t.Fatalf("activity on working session: seen=%v branch=%q repo=%q", sess.LastSeenAt, sess.Branch, sess.Repo)
	}

	// 2. Idle session: activity must NOT revive, bump last_seen_at, or acquire
	// the SQLite write lock; repeated calls short-circuit via sessCache.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE agent_sessions SET state = 'idle' WHERE id = ?`, sid); err != nil {
		t.Fatal(err)
	}
	be.s.invalidateSessionCache(be.admin.User.ID, "box", "act-1")
	t2 := t1.Add(3 * time.Minute)
	be.setClock(t2)
	// Hold the SQLite writer connection to prove activity on an idle session never enters s.write.
	wtx, err := be.s.db.W.BeginTx(be.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	getCtx, cancel := context.WithTimeout(be.ctx, 500*time.Millisecond)
	be.s.RecordSessionActivity(getCtx, &live, sid, "act-1", "box", "other-branch", "me/app")
	be.s.RecordSessionActivity(getCtx, &live, sid, "act-1", "box", "yet-another-branch", "me/app")
	getErr := getCtx.Err()
	cancel()
	if err := wtx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if getErr != nil {
		t.Fatalf("activity on idle session blocked on SQLite writer lock: %v", getErr)
	}
	be.s.sessCache.mu.Lock()
	cachedIdle, hasCachedIdle := be.s.sessCache.m[strings.Join([]string{itoa64(be.admin.User.ID), "box", "act-1"}, "|")]
	be.s.sessCache.mu.Unlock()
	if !hasCachedIdle || cachedIdle.working || cachedIdle.touchedAt.IsZero() {
		t.Fatalf("idle activity did not populate non-working cache entry: has=%v entry=%+v", hasCachedIdle, cachedIdle)
	}
	sess, _ = be.s.sessionByID(be.ctx, be.s.db.R, be.admin, sid)
	if sess.stored != SessionIdle || sess.LastSeenAt.UnixMilli() != t1.UnixMilli() || sess.Branch != "feat/wp-2458" {
		t.Fatalf("activity revived idle session: state=%q seen=%v branch=%q", sess.stored, sess.LastSeenAt, sess.Branch)
	}

	// 3. Idle or waiting session: a heartbeat (a background `wp test` outliving
	// the turn) changes neither its state, its last_seen_at nor its branch, and
	// the next prompt makes it count as working again.
	live.Session = sid
	for _, state := range []string{SessionIdle, SessionWaiting} {
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE agent_sessions SET state = ? WHERE id = ?`, state, sid); err != nil {
			t.Fatal(err)
		}
		if err := be.s.HeartbeatSession(be.ctx, &live, "act-1", "box", "feat/beat-branch", "me/app"); err != nil {
			t.Fatal(err)
		}
		sess, _ = be.s.sessionByID(be.ctx, be.s.db.R, be.admin, sid)
		if sess.stored != state || sess.LastSeenAt.UnixMilli() != t1.UnixMilli() || sess.Branch != "feat/wp-2458" {
			t.Fatalf("heartbeat changed %s session: state=%q seen=%v branch=%q", state, sess.stored, sess.LastSeenAt, sess.Branch)
		}
	}
	if _, err := be.s.SessionHook(be.ctx, &live, []HookEvent{{
		Event: "UserPromptSubmit", SessionID: "act-1", Machine: "box", CLI: "claude", Prompt: "go on", At: t2.UnixMilli(),
	}}); err != nil {
		t.Fatal(err)
	}
	if err := be.s.HeartbeatSession(be.ctx, &live, "act-1", "box", "feat/beat-branch", "me/app"); err != nil {
		t.Fatal(err)
	}
	sess, _ = be.s.sessionByID(be.ctx, be.s.db.R, be.admin, sid)
	if sess.stored != SessionWorking || sess.LastSeenAt.UnixMilli() != t2.UnixMilli() || sess.Branch != "feat/beat-branch" {
		t.Fatalf("heartbeat did not refresh resumed session: state=%q seen=%v branch=%q", sess.stored, sess.LastSeenAt, sess.Branch)
	}

	// 4. Ended session: neither activity (without write lock) nor a heartbeat may revive it.
	t3 := t2.Add(2 * time.Minute)
	be.setClock(t3)
	if _, err := be.s.SessionHook(be.ctx, &live, []HookEvent{{
		Event: "SessionEnd", SessionID: "act-1", Machine: "box", CLI: "claude", At: t3.UnixMilli(),
	}}); err != nil {
		t.Fatal(err)
	}
	t4 := t3.Add(2 * time.Minute)
	be.setClock(t4)
	wtx2, err := be.s.db.W.BeginTx(be.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	endGetCtx, cancelEnd := context.WithTimeout(be.ctx, 500*time.Millisecond)
	be.s.RecordSessionActivity(endGetCtx, &live, sid, "act-1", "box", "revived-branch", "me/app")
	be.s.RecordSessionActivity(endGetCtx, &live, sid, "act-1", "box", "revived-branch", "me/app")
	endGetErr := endGetCtx.Err()
	cancelEnd()
	if err := wtx2.Rollback(); err != nil {
		t.Fatal(err)
	}
	if endGetErr != nil {
		t.Fatalf("activity on ended session blocked on SQLite writer lock: %v", endGetErr)
	}
	be.s.RecordSessionActivity(be.ctx, &live, sid, "act-1", "box", "revived-branch", "me/app")
	if err := be.s.HeartbeatSession(be.ctx, &live, "act-1", "box", "revived-branch", "me/app"); err != nil {
		t.Fatal(err)
	}
	sess, _ = be.s.sessionByID(be.ctx, be.s.db.R, be.admin, sid)
	if sess.EndedAt == nil || sess.stored != SessionEnded || sess.Branch != "feat/beat-branch" {
		t.Fatalf("ended session was revived: state=%q ended=%v branch=%q", sess.stored, sess.EndedAt, sess.Branch)
	}
}

// Audit 4743.2 & 4743.9: A repo-less session or session on another repo never
// defers a PR with pr.Repo != "", and an unauthorized user's session never
// defers a PR while an active project editor or global admin does.
func TestBabysitLiveSessionRepoMatchAndAuthorization(t *testing.T) {
	t.Run("repo-less and different-repo sessions do not defer PR with repo", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			repo string
		}{
			{"repo-less session", ""},
			{"different repo session", "other/repo"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				be := newBabysitEnv(t)
				be.runnerOnline()
				be.sg.noRetry = true
				pr := be.open()
				be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
				if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
					t.Fatal(err)
				}
				if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Via: "manual"}); err != nil {
					t.Fatal(err)
				}
				be.s.Wait()

				agy := *be.admin
				agy.Agent = "google/antigravity"
				if sid := be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
					CLIID: "agy-repo-" + tc.name, Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: pr.HeadRef, Repo: tc.repo,
				}); sid == 0 {
					t.Fatal("EnsureCLISessionWithContext returned 0")
				}

				be.s.babysitStep(be.ctx, pr.ID, false)
				cur := be.babysit()
				if cur.JobID == 0 || cur.Round == 0 || isLiveSessionWait(cur.Wait) {
					t.Fatalf("%s unexpectedly deferred babysit: state=%q wait=%q round=%d job=%d",
						tc.name, cur.State, cur.Wait, cur.Round, cur.JobID)
				}
			})
		}
	})

	t.Run("user authorization on PR project", func(t *testing.T) {
		type userCase struct {
			name      string
			isAdmin   bool
			role      string // "", "viewer", "editor", "owner"
			disabled  bool
			wantDefer bool
		}
		cases := []userCase{
			{"non-member user cannot defer", false, "", false, false},
			{"project viewer cannot defer", false, "viewer", false, false},
			{"disabled project editor cannot defer", false, "editor", true, false},
			{"disabled global admin cannot defer", true, "", true, false},
			{"active project editor defers", false, "editor", false, true},
			{"active project owner defers", false, "owner", false, true},
			{"active global admin defers", true, "", false, true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				be := newBabysitEnv(t)
				be.runnerOnline()
				be.sg.noRetry = true
				pr := be.open()
				be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
				if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
					t.Fatal(err)
				}
				if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Via: "manual"}); err != nil {
					t.Fatal(err)
				}
				be.s.Wait()

				u := be.user("otheruser", tc.isAdmin)
				if tc.role != "" {
					if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, "otheruser", tc.role); err != nil {
						t.Fatal(err)
					}
				}
				if tc.disabled {
					if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE users SET disabled = 1 WHERE id = ?`, u.User.ID); err != nil {
						t.Fatal(err)
					}
				}
				now := be.s.nowMS()
				if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, title, repo, branch, state, started_at, last_seen_at)
					VALUES (?, 'box', 'auth-sess', 'antigravity', 'google/antigravity', 'Other user session', ?, ?, 'working', ?, ?)`,
					u.User.ID, pr.Repo, pr.HeadRef, now, now); err != nil {
					t.Fatal(err)
				}

				be.s.babysitStep(be.ctx, pr.ID, false)
				cur := be.babysit()
				gotDefer := cur.JobID == 0 && cur.Round == 0 && cur.State == BabysitWatching && isLiveSessionWait(cur.Wait)
				if gotDefer != tc.wantDefer {
					t.Fatalf("%s: defer=%v want %v (state=%q wait=%q round=%d job=%d)",
						tc.name, gotDefer, tc.wantDefer, cur.State, cur.Wait, cur.Round, cur.JobID)
				}
			})
		}
	})
}

// Audit 4743.5: Server ignores "(detached ...)" in CLI session headers and
// heartbeats so older wp binaries cannot clobber agent_sessions.branch, and
// liveSessionOnPRQ preserves linked-issue/PR-claim deferral during detached HEAD.
func TestBabysitLiveSessionDetachedHeadTolerance(t *testing.T) {
	t.Run("server ignores detached branch in headers and heartbeats", func(t *testing.T) {
		be := newBabysitEnv(t)
		agy := *be.admin
		agy.Agent = "google/antigravity"

		// Creating with "(detached abc1234)" leaves branch empty.
		sidNew := be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
			CLIID: "agy-det-new", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: "(detached abc1234)", Repo: "me/app",
		})
		if sidNew == 0 {
			t.Fatal("EnsureCLISessionWithContext returned 0")
		}
		sessNew, err := be.s.sessionByID(be.ctx, be.s.db.R, be.admin, sidNew)
		if err != nil {
			t.Fatal(err)
		}
		if sessNew.Branch != "" {
			t.Fatalf("new session stored detached branch %q, want empty", sessNew.Branch)
		}

		// Existing session with real branch is NOT clobbered by EnsureCLISessionWithContext,
		// RecordSessionActivity, or HeartbeatSession sending "(detached ...)".
		sid := be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
			CLIID: "agy-det-keep", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: "feat/real", Repo: "me/app",
		})
		if sid == 0 {
			t.Fatal("EnsureCLISessionWithContext returned 0")
		}
		agy.Session = sid
		be.setClock(be.s.now().Add(2 * time.Minute))
		be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
			CLIID: "agy-det-keep", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: "(detached deadbee)", Repo: "me/app",
		})
		be.setClock(be.s.now().Add(2 * time.Minute))
		be.s.RecordSessionActivity(be.ctx, &agy, sid, "agy-det-keep", "box", "(detached 1234567)", "me/app")
		be.setClock(be.s.now().Add(2 * time.Minute))
		if err := be.s.HeartbeatSession(be.ctx, &agy, "agy-det-keep", "box", "(detached 89abcde)", "me/app"); err != nil {
			t.Fatal(err)
		}
		sess, err := be.s.sessionByID(be.ctx, be.s.db.R, be.admin, sid)
		if err != nil {
			t.Fatal(err)
		}
		if sess.Branch != "feat/real" {
			t.Fatalf("detached header clobbered branch: got %q, want feat/real", sess.Branch)
		}
	})

	t.Run("hook-recorded detached HEAD keeps linked-issue and PR-claim deferral", func(t *testing.T) {
		for _, mode := range []string{"agent_runs", "session_issue", "pr_claims"} {
			t.Run(mode, func(t *testing.T) {
				be := newBabysitEnv(t)
				be.runnerOnline()
				be.sg.noRetry = true
				pr := be.open()
				be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
				if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
					t.Fatal(err)
				}
				if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Via: "manual"}); err != nil {
					t.Fatal(err)
				}
				be.s.Wait()

				now := be.s.nowMS()
				var issueID any
				var createdIssue *IssueDetail
				if mode != "pr_claims" {
					var err error
					createdIssue, err = be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Linked task " + mode})
					if err != nil {
						t.Fatal(err)
					}
					if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO external_links(issue_id, kind, repo, number, url, created_at) VALUES (?, 'pull', ?, ?, ?, ?)`,
						createdIssue.ID, pr.Repo, pr.Number, pr.URL, now); err != nil {
						t.Fatal(err)
					}
					if mode == "session_issue" {
						issueID = createdIssue.ID
					}
				}
				res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, title, repo, branch, issue_id, state, started_at, last_seen_at)
					VALUES (?, 'box', 'det-fallback', 'claude', 'anthropic/claude-code', 'Mid-rebase session', ?, '(detached abc1234)', ?, 'working', ?, ?)`,
					be.admin.User.ID, pr.Repo, issueID, now, now)
				if err != nil {
					t.Fatal(err)
				}
				sid, _ := res.LastInsertId()
				switch mode {
				case "agent_runs":
					if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO agent_runs(issue_id, session_id, agent, started_at) VALUES (?, ?, 'claude', ?)`,
						createdIssue.ID, sid, now); err != nil {
						t.Fatal(err)
					}
				case "pr_claims":
					if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pr_claims(pull_id, session_id, claimed_at, expires_at) VALUES (?, ?, ?, ?)`,
						pr.ID, sid, now, now+int64(time.Hour/time.Millisecond)); err != nil {
						t.Fatal(err)
					}
				}

				be.s.babysitStep(be.ctx, pr.ID, false)
				cur := be.babysit()
				if cur.JobID != 0 || cur.State != BabysitWatching || !isLiveSessionWait(cur.Wait) {
					t.Fatalf("%s with detached HEAD did not defer: state=%q wait=%q job=%d", mode, cur.State, cur.Wait, cur.JobID)
				}
			})
		}
	})
}

// Audit 4743.6: Held protected-file pushes (applyHeld and already-queued
// babysitHeldSource jobs) defer while a live session is active and resume cleanly.
func TestBabysitHeldEditDefersToLiveSession(t *testing.T) {
	t.Run("applyHeld defers auto-allowed held edit without overwriting wait then resumes", func(t *testing.T) {
		be, pr, job := protHeldEnv(t)
		be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldSays(heldAllow, false, true, true, "A cleaned-up command.")

		agy := *be.admin
		agy.Agent = "google/antigravity"
		be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
			CLIID: "agy-held-auto", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: pr.HeadRef, Repo: pr.Repo,
		})

		be.finishHeld(job, protHeldCI, false)
		h := be.heldOf()
		if h == nil || h.State != heldVerified || len(be.heldJobs()) != 0 {
			t.Fatalf("expected held edit deferred in heldVerified with 0 jobs, got held=%+v jobs=%v", h, be.heldJobs())
		}
		b := be.babysit()
		if b.State != BabysitWatching || !isLiveSessionWait(b.Wait) {
			t.Fatalf("expected live-session wait after applyHeld defer, got state=%q wait=%q", b.State, b.Wait)
		}

		// Re-running step via heldWait must preserve live-session wait (never overwrite with "owner's access can be read").
		be.step()
		b2 := be.babysit()
		if !isLiveSessionWait(b2.Wait) || strings.Contains(b2.Wait, "owner's access") || len(be.heldJobs()) != 0 {
			t.Fatalf("heldWait overwrote wait or queued job while live session active: wait=%q jobs=%v", b2.Wait, be.heldJobs())
		}

		// Ending the live session lets heldWait enqueue the held push job.
		if _, err := be.s.SessionHook(be.ctx, &agy, []HookEvent{{
			Event: "SessionEnd", SessionID: "agy-held-auto", Machine: "box", CLI: "antigravity", At: be.s.now().Add(time.Second).UnixMilli(),
		}}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.s.Wait()
		h = be.heldOf()
		if h == nil || h.State != heldApplying || len(be.heldJobs()) != 1 {
			t.Fatalf("expected held edit to resume applying after SessionEnd, got held=%+v jobs=%v", h, be.heldJobs())
		}
	})

	t.Run("applyHeld defers person-approved held edit without overwriting wait then resumes", func(t *testing.T) {
		be, pr, job := protHeldEnv(t)
		be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldEscalates
		be.finishHeld(job, protHeldCI, false)
		h := be.heldOf()
		if h == nil || h.State != heldAsked {
			t.Fatalf("expected heldAsked, got %+v", h)
		}

		agy := *be.admin
		agy.Agent = "google/antigravity"
		be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
			CLIID: "agy-held-approved", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: pr.HeadRef, Repo: pr.Repo,
		})

		var reqID int64
		if err := be.s.db.R.QueryRow(`SELECT id FROM requests WHERE tool_use_id LIKE ?`, heldRequestKey+"%").Scan(&reqID); err != nil {
			t.Fatal(err)
		}
		q := be.request(reqID)
		if _, err := be.s.DecideRequest(be.ctx, be.admin, q.Ref, RequestDecision{Decision: "answer", Text: heldPush}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.s.Wait()

		h = be.heldOf()
		b := be.babysit()
		if h == nil || h.State != heldAsked || len(be.heldJobs()) != 0 || !isLiveSessionWait(b.Wait) {
			t.Fatalf("approved held edit did not defer cleanly: held=%+v jobs=%v state=%q wait=%q", h, be.heldJobs(), b.State, b.Wait)
		}
		// Another step through heldWait must NOT overwrite live-session wait.
		be.step()
		if b2 := be.babysit(); !isLiveSessionWait(b2.Wait) || strings.Contains(b2.Wait, "owner's access") {
			t.Fatalf("approved heldWait overwrote wait: %q", b2.Wait)
		}

		// Ending the live session resumes and queues the held push job.
		if _, err := be.s.SessionHook(be.ctx, &agy, []HookEvent{{
			Event: "SessionEnd", SessionID: "agy-held-approved", Machine: "box", CLI: "antigravity", At: be.s.now().Add(time.Second).UnixMilli(),
		}}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.s.Wait()
		h = be.heldOf()
		if h == nil || h.State != heldApplying || len(be.heldJobs()) != 1 {
			t.Fatalf("expected approved held edit to apply after SessionEnd, got held=%+v jobs=%v", h, be.heldJobs())
		}
	})

	t.Run("queued babysitHeldSource job is skipped by RunnerPoll during live session and claimed after", func(t *testing.T) {
		be, pr, job := protHeldEnv(t)
		be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = heldSays(heldAllow, false, true, true, "clean")
		be.finishHeld(job, protHeldCI, false)
		heldJobs := be.heldJobs()
		if len(heldJobs) != 1 {
			t.Fatalf("expected 1 queued held job, got %v", heldJobs)
		}
		heldJobID := heldJobs[0]

		unrelated, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
			Kind:    JobAgent,
			OwnerID: be.admin.User.ID,
			Input:   json.RawMessage(`{"cli":"claude","prompt":"hi","repo":"https://git.example.com/me/app.git"}`),
			Timeout: 600,
		})
		if err != nil {
			t.Fatal(err)
		}

		agy := *be.admin
		agy.Agent = "google/antigravity"
		be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
			CLIID: "agy-held-claim", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: pr.HeadRef, Repo: pr.Repo,
		})

		runners, err := be.s.ownerRunners(be.ctx, be.admin.User.ID)
		if err != nil || len(runners) == 0 {
			t.Fatalf("ownerRunners: %v, %d", err, len(runners))
		}
		zero := 0.0
		work, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: runners[0].ID, Wait: &zero})
		if err != nil {
			t.Fatal(err)
		}
		if work.Job == nil || work.Job.ID != unrelated.ID {
			t.Fatalf("RunnerPoll claimed %+v, want unrelated job #%d (skipping held job #%d)", work.Job, unrelated.ID, heldJobID)
		}
		be.s.Wait()

		// Ending the live session lets RunnerPoll claim the queued held push job.
		if _, err := be.s.SessionHook(be.ctx, &agy, []HookEvent{{
			Event: "SessionEnd", SessionID: "agy-held-claim", Machine: "box", CLI: "antigravity", At: be.s.now().Add(time.Second).UnixMilli(),
		}}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		work2, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: runners[0].ID, Wait: &zero})
		if err != nil {
			t.Fatal(err)
		}
		if work2.Job == nil || work2.Job.ID != heldJobID {
			t.Fatalf("RunnerPoll after SessionEnd claimed %+v, want held job #%d", work2.Job, heldJobID)
		}
	})
}

// Audit 4743.8, 4743.19, 4743.20: Dedicated Prometheus metrics for live-session
// withdrawals (separate from push withdrawals), deferrals, and cap releases.
func TestBabysitLiveSessionMetrics(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	be.sg.noRetry = true
	pr := be.open()
	be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
	if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
		t.Fatal(err)
	}
	be.start(pr)
	be.step()
	if be.babysit().JobID == 0 {
		t.Fatal("expected queued babysit round")
	}

	beforePushWithdrawn := counterValue(t, babysitRoundsWithdrawn)
	beforeLiveWithdrawn := counterValue(t, babysitLiveSessionWithdrawals)
	beforeStepDefer := counterValue(t, babysitLiveSessionDeferrals.WithLabelValues("step"))
	beforeCapRelease := counterValue(t, babysitLiveSessionCapReleases)

	// Start a live session and withdraw the queued round via babysitStep.
	agy := *be.admin
	agy.Agent = "google/antigravity"
	sid := be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
		CLIID: "agy-metrics", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: pr.HeadRef, Repo: pr.Repo,
	})
	agy.Session = sid
	be.step()

	if got := counterValue(t, babysitRoundsWithdrawn) - beforePushWithdrawn; got != 0 {
		t.Fatalf("live-session withdrawal incremented babysitRoundsWithdrawn by %v, want 0", got)
	}
	if got := counterValue(t, babysitLiveSessionWithdrawals) - beforeLiveWithdrawn; got != 1 {
		t.Fatalf("babysitLiveSessionWithdrawals delta = %v, want 1", got)
	}
	if got := counterValue(t, babysitLiveSessionDeferrals.WithLabelValues("step")) - beforeStepDefer; got != 1 {
		t.Fatalf("babysitLiveSessionDeferrals[step] delta = %v, want 1", got)
	}

	// Expire liveSessionDeferMax and verify cap release counter increments ONCE.
	later := be.babysit().WaitSince.Add(liveSessionDeferMax + time.Minute)
	be.setClock(later)
	if err := be.s.HeartbeatSession(be.ctx, &agy, "agy-metrics", "box", pr.HeadRef, pr.Repo); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ?`, later.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	be.step()
	if got := counterValue(t, babysitLiveSessionCapReleases) - beforeCapRelease; got != 1 {
		t.Fatalf("babysitLiveSessionCapReleases delta = %v, want 1", got)
	}
	// A subsequent step and RunnerPoll after moving to BabysitWorking must NOT re-increment.
	be.step()
	runners, _ := be.s.ownerRunners(be.ctx, be.admin.User.ID)
	zero := 0.0
	if _, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: runners[0].ID, Wait: &zero}); err != nil {
		t.Fatal(err)
	}
	if got := counterValue(t, babysitLiveSessionCapReleases) - beforeCapRelease; got != 1 {
		t.Fatalf("babysitLiveSessionCapReleases re-incremented to %v, want 1", got)
	}
}

// Audit 4743.10-17: Negative cases (other branch, idle session, running job not
// withdrawn), isolated EnsureCLISessionWithContext cadence, two-session end,
// exact freshness/cap boundaries, linked-issue/PR-claim fallbacks, armed PR
// frontRounds deferral, and combined early-round wait wakeup on SessionEnd.
func TestBabysitLiveSessionEdgeCases(t *testing.T) {
	t.Run("other branch and idle session do not defer", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			branch string
			state  string
		}{
			{"session on another branch", "feat/unrelated", SessionWorking},
			{"idle session on same branch", bsPR.HeadRef, SessionIdle},
		} {
			t.Run(tc.name, func(t *testing.T) {
				be := newBabysitEnv(t)
				be.runnerOnline()
				be.sg.noRetry = true
				pr := be.open()
				be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
				if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
					t.Fatal(err)
				}
				if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Via: "manual"}); err != nil {
					t.Fatal(err)
				}
				be.s.Wait()

				now := be.s.nowMS()
				if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, title, repo, branch, state, started_at, last_seen_at)
					VALUES (?, 'box', 'neg-1', 'antigravity', 'google/antigravity', 'Neg', ?, ?, ?, ?, ?)`,
					be.admin.User.ID, pr.Repo, tc.branch, tc.state, now, now); err != nil {
					t.Fatal(err)
				}
				be.step()
				cur := be.babysit()
				if cur.JobID == 0 || cur.Round == 0 || isLiveSessionWait(cur.Wait) {
					t.Fatalf("%s deferred unexpectedly: state=%q wait=%q round=%d job=%d", tc.name, cur.State, cur.Wait, cur.Round, cur.JobID)
				}
			})
		}
	})

	t.Run("already-running babysit job is not withdrawn when live session appears", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		be.sg.noRetry = true
		pr := be.open()
		be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
		if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
		be.start(pr)
		be.step()
		jobID := be.babysit().JobID
		if jobID == 0 {
			t.Fatal("expected queued job")
		}

		// Claim the job so it transitions to 'running'.
		runners, _ := be.s.ownerRunners(be.ctx, be.admin.User.ID)
		zero := 0.0
		work, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: runners[0].ID, Wait: &zero})
		if err != nil || work.Job == nil || work.Job.ID != jobID {
			t.Fatalf("expected runner to claim job #%d, got %+v (%v)", jobID, work, err)
		}

		// Start a live session on the branch and step babysit; running job stays untouched.
		agy := *be.admin
		agy.Agent = "google/antigravity"
		be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
			CLIID: "agy-running", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: pr.HeadRef, Repo: pr.Repo,
		})
		be.step()

		var state string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT state FROM runner_jobs WHERE id = ?`, jobID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		cur := be.babysit()
		if state != "running" || cur.JobID != jobID || cur.State != BabysitWorking {
			t.Fatalf("running job was disturbed: jobState=%q babysit.State=%q babysit.JobID=%d", state, cur.State, cur.JobID)
		}
	})

	t.Run("isolated EnsureCLISessionWithContext cadence alone avoids 5m cache cliff", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		be.sg.noRetry = true
		pr := be.open()
		be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
		if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Via: "manual"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		agy := *be.admin
		agy.Agent = "google/antigravity"
		ctxIn := CLISessionContext{
			CLIID: "agy-ensure-only", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: pr.HeadRef, Repo: pr.Repo,
		}
		sid := be.s.EnsureCLISessionWithContext(be.ctx, &agy, ctxIn)
		if sid == 0 {
			t.Fatal("EnsureCLISessionWithContext returned 0")
		}
		be.step()
		if !isLiveSessionWait(be.babysit().Wait) {
			t.Fatalf("expected initial defer, got %q", be.babysit().Wait)
		}

		// Advance clock by 2m steps past LiveSessionFresh (10m) using ONLY
		// EnsureCLISessionWithContext (no HeartbeatSession calls).
		t0 := be.s.now()
		for _, mins := range []int{2, 4, 6, 8, 10, 12, 14} {
			now := t0.Add(time.Duration(mins) * time.Minute)
			be.setClock(now)
			if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ?`, now.UnixMilli()); err != nil {
				t.Fatal(err)
			}
			if got := be.s.EnsureCLISessionWithContext(be.ctx, &agy, ctxIn); got != sid {
				t.Fatalf("at +%dm EnsureCLISessionWithContext = %d, want %d", mins, got, sid)
			}
			be.step()
			cur := be.babysit()
			if cur.JobID != 0 || !isLiveSessionWait(cur.Wait) {
				t.Fatalf("at +%dm EnsureCLISessionWithContext alone failed to keep session fresh: state=%q wait=%q job=%d",
					mins, cur.State, cur.Wait, cur.JobID)
			}
		}
	})

	t.Run("two live sessions: ending one stays deferred, ending second resumes", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		be.sg.noRetry = true
		pr := be.open()
		be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
		if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Via: "manual"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		live := *be.admin
		live.Agent = "anthropic/claude-code"
		for _, id := range []string{"two-1", "two-2"} {
			if _, err := be.s.SessionHook(be.ctx, &live, []HookEvent{{
				Event: "SessionStart", SessionID: id, Machine: "box", CLI: "claude",
				Cwd: "/work/app", Repo: pr.Repo, Branch: pr.HeadRef, At: be.s.nowMS(),
			}}); err != nil {
				t.Fatal(err)
			}
		}
		be.step()
		if !isLiveSessionWait(be.babysit().Wait) {
			t.Fatalf("expected defer with 2 live sessions, got %q", be.babysit().Wait)
		}

		// End session 1 -> must STILL stay deferred because session 2 is active.
		if _, err := be.s.SessionHook(be.ctx, &live, []HookEvent{{
			Event: "SessionEnd", SessionID: "two-1", Machine: "box", CLI: "claude",
			At: be.s.now().Add(time.Second).UnixMilli(),
		}}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if cur := be.babysit(); cur.JobID != 0 || !isLiveSessionWait(cur.Wait) {
			t.Fatalf("ended 1 of 2 sessions and resumed early: state=%q wait=%q job=%d", cur.State, cur.Wait, cur.JobID)
		}

		// End session 2 -> resumes immediately.
		if _, err := be.s.SessionHook(be.ctx, &live, []HookEvent{{
			Event: "SessionEnd", SessionID: "two-2", Machine: "box", CLI: "claude",
			At: be.s.now().Add(2 * time.Second).UnixMilli(),
		}}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if cur := be.babysit(); cur.JobID == 0 || cur.Round == 0 {
			t.Fatalf("did not resume after both sessions ended: state=%q wait=%q round=%d job=%d", cur.State, cur.Wait, cur.Round, cur.JobID)
		}
	})

	t.Run("exact freshness and cap boundaries", func(t *testing.T) {
		// Freshness: liveSessionFresh - 1s defers; liveSessionFresh + 1s resumes.
		be := newBabysitEnv(t)
		be.runnerOnline()
		be.sg.noRetry = true
		pr := be.open()
		be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
		if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Via: "manual"}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		t0 := be.s.now()
		agy := *be.admin
		agy.Agent = "google/antigravity"
		be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
			CLIID: "agy-fresh-bound", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: pr.HeadRef, Repo: pr.Repo,
		})
		be.setClock(t0.Add(LiveSessionFresh - time.Second))
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ?`, be.s.nowMS()); err != nil {
			t.Fatal(err)
		}
		be.step()
		if cur := be.babysit(); cur.JobID != 0 || !isLiveSessionWait(cur.Wait) {
			t.Fatalf("at LiveSessionFresh-1s expected defer, got state=%q wait=%q job=%d", cur.State, cur.Wait, cur.JobID)
		}

		// A session seen exactly LiveSessionFresh ago still counts (>=, audit 4742.19).
		be.setClock(t0.Add(LiveSessionFresh))
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ?`, be.s.nowMS()); err != nil {
			t.Fatal(err)
		}
		be.step()
		if cur := be.babysit(); cur.JobID != 0 || !isLiveSessionWait(cur.Wait) {
			t.Fatalf("at exactly LiveSessionFresh expected defer, got state=%q wait=%q job=%d", cur.State, cur.Wait, cur.JobID)
		}

		be.setClock(t0.Add(LiveSessionFresh + time.Second))
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ?`, be.s.nowMS()); err != nil {
			t.Fatal(err)
		}
		be.step()
		if cur := be.babysit(); cur.JobID == 0 || cur.Round == 0 {
			t.Fatalf("at LiveSessionFresh+1s expected resume, got state=%q wait=%q round=%d job=%d", cur.State, cur.Wait, cur.Round, cur.JobID)
		}

		// Cap: liveSessionDeferMax - 1s defers; liveSessionDeferMax resumes.
		be2 := newBabysitEnv(t)
		be2.runnerOnline()
		be2.sg.noRetry = true
		pr2 := be2.open()
		be2.sg.setChecks(pr2.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
		if err := be2.s.refreshHead(be2.ctx, be2.f, "me/app", pr2.HeadSHA); err != nil {
			t.Fatal(err)
		}
		if _, err := be2.s.StartBabysit(be2.ctx, be2.admin, pr2.ID, BabysitInput{Via: "manual"}); err != nil {
			t.Fatal(err)
		}
		be2.s.Wait()
		agy2 := *be2.admin
		agy2.Agent = "google/antigravity"
		sid2 := be2.s.EnsureCLISessionWithContext(be2.ctx, &agy2, CLISessionContext{
			CLIID: "agy-cap-bound", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: pr2.HeadRef, Repo: pr2.Repo,
		})
		agy2.Session = sid2
		be2.step()
		start := be2.babysit().WaitSince

		atBeforeCap := start.Add(liveSessionDeferMax - time.Second)
		be2.setClock(atBeforeCap)
		if err := be2.s.HeartbeatSession(be2.ctx, &agy2, "agy-cap-bound", "box", pr2.HeadRef, pr2.Repo); err != nil {
			t.Fatal(err)
		}
		if _, err := be2.s.db.W.ExecContext(be2.ctx, `UPDATE runners SET last_seen_at = ?`, atBeforeCap.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		be2.step()
		if cur := be2.babysit(); cur.JobID != 0 || !isLiveSessionWait(cur.Wait) {
			t.Fatalf("at liveSessionDeferMax-1s expected defer, got state=%q wait=%q job=%d", cur.State, cur.Wait, cur.JobID)
		}

		atCap := start.Add(liveSessionDeferMax)
		be2.setClock(atCap)
		if err := be2.s.HeartbeatSession(be2.ctx, &agy2, "agy-cap-bound", "box", pr2.HeadRef, pr2.Repo); err != nil {
			t.Fatal(err)
		}
		if _, err := be2.s.db.W.ExecContext(be2.ctx, `UPDATE runners SET last_seen_at = ?`, atCap.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		be2.step()
		if cur := be2.babysit(); cur.JobID == 0 || cur.Round == 0 {
			t.Fatalf("at liveSessionDeferMax expected resume, got state=%q wait=%q round=%d job=%d", cur.State, cur.Wait, cur.Round, cur.JobID)
		}
	})

	t.Run("agent_runs and session.issue_id external_links URL match and branch-mismatch exclusion", func(t *testing.T) {
		for _, via := range []string{"agent_runs", "session_issue"} {
			for _, tc := range []struct {
				name      string
				byURL     bool
				branch    string
				wantDefer bool
			}{
				{"empty branch defers via el.url", true, "", true},
				{"matching branch defers via el.url", true, bsPR.HeadRef, true},
				{"matching branch defers via repo+number", false, bsPR.HeadRef, true},
				{"switched to other branch does not defer", true, "feat/other", false},
			} {
				t.Run(via+"/"+tc.name, func(t *testing.T) {
					be := newBabysitEnv(t)
					be.runnerOnline()
					be.sg.noRetry = true
					prURL := "https://git.example.com/me/app/pulls/7"
					fp := bsPR
					fp.URL = prURL
					be.pullHook("opened", fp)
					be.s.Wait()
					be.drain()
					pr := be.pr(7)
					be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
					if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
						t.Fatal(err)
					}
					if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Via: "manual"}); err != nil {
						t.Fatal(err)
					}
					be.s.Wait()

					now := be.s.nowMS()
					iss, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Link " + via})
					if err != nil {
						t.Fatal(err)
					}
					if tc.byURL {
						// Link solely by URL (kind='link', repo='', number=0) to test el.url matching.
						if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO external_links(issue_id, kind, repo, number, url, created_at) VALUES (?, 'link', '', 0, ?, ?)`,
							iss.ID, prURL, now); err != nil {
							t.Fatal(err)
						}
					} else {
						if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO external_links(issue_id, kind, repo, number, url, created_at) VALUES (?, 'pull', ?, ?, '', ?)`,
							iss.ID, pr.Repo, pr.Number, now); err != nil {
							t.Fatal(err)
						}
					}
					var colIssue any
					if via == "session_issue" {
						colIssue = iss.ID
					}
					res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, title, repo, branch, issue_id, state, started_at, last_seen_at)
						VALUES (?, 'box', 'url-link-1', 'claude', 'anthropic/claude-code', 'URL link sess', '', ?, ?, 'working', ?, ?)`,
						be.admin.User.ID, tc.branch, colIssue, now, now)
					if err != nil {
						t.Fatal(err)
					}
					sid, _ := res.LastInsertId()
					if via == "agent_runs" {
						if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO agent_runs(issue_id, session_id, agent, started_at) VALUES (?, ?, 'claude', ?)`,
							iss.ID, sid, now); err != nil {
							t.Fatal(err)
						}
					}
					be.step()
					cur := be.babysit()
					gotDefer := cur.JobID == 0 && isLiveSessionWait(cur.Wait)
					if gotDefer != tc.wantDefer {
						t.Fatalf("%s/%s: defer=%v want %v (state=%q wait=%q job=%d)", via, tc.name, gotDefer, tc.wantDefer, cur.State, cur.Wait, cur.JobID)
					}
				})
			}
		}
	})

	t.Run("armed PR in frontRounds defers at claim without blocking unrelated job", func(t *testing.T) {
		be, pr := armedBabysit(t)
		be.sg.noRetry = true
		be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
		if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
		be.step()
		frontJobID := be.babysit().JobID
		if frontJobID == 0 {
			t.Fatal("expected armed PR queued round")
		}
		// Confirm this armed PR's job is indeed in queuedFrontRounds.
		front, err := be.s.queuedFrontRounds(be.ctx, be.admin.User.ID)
		if err != nil || len(front) != 1 || front[0].id != frontJobID {
			t.Fatalf("expected job #%d in queuedFrontRounds, got %+v (%v)", frontJobID, front, err)
		}

		unrelated, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
			Kind:    JobAgent,
			OwnerID: be.admin.User.ID,
			Input:   json.RawMessage(`{"cli":"claude","prompt":"unrelated","repo":"https://git.example.com/me/app.git"}`),
			Timeout: 600,
		})
		if err != nil {
			t.Fatal(err)
		}

		agy := *be.admin
		agy.Agent = "google/antigravity"
		be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
			CLIID: "agy-front", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: pr.HeadRef, Repo: pr.Repo,
		})

		runners, _ := be.s.ownerRunners(be.ctx, be.admin.User.ID)
		zero := 0.0
		work, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: runners[0].ID, Wait: &zero})
		if err != nil {
			t.Fatal(err)
		}
		if work.Job == nil || work.Job.ID != unrelated.ID {
			t.Fatalf("frontRounds RunnerPoll claimed %+v, want unrelated job #%d (skipping front job #%d)", work.Job, unrelated.ID, frontJobID)
		}
		be.s.Wait()
		if cur := be.babysit(); cur.JobID != 0 || !isLiveSessionWait(cur.Wait) {
			t.Fatalf("armed front babysit not withdrawn after claim skip: state=%q wait=%q job=%d", cur.State, cur.Wait, cur.JobID)
		}
	})

	t.Run("combined early-round wait wakes immediately on SessionEnd", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		be.sg.threads = []ReviewThread{{ID: "T1", Path: "app/export.go", Line: 4, Comments: []ThreadComment{
			{ID: "501", Author: "alice", Body: "This loop never ends when rows is empty.", SHA: bsPR.HeadSHA, At: be.clockNow().Add(-time.Minute)}}}}
		pr := be.open()
		live := *be.admin
		live.Agent = "anthropic/claude-code"
		if _, err := be.s.SessionHook(be.ctx, &live, []HookEvent{{
			Event: "SessionStart", SessionID: "early-wake-1", Machine: "box", CLI: "claude",
			Cwd: "/work/app", Repo: pr.Repo, Branch: pr.HeadRef, At: be.s.nowMS(),
		}}); err != nil {
			t.Fatal(err)
		}
		be.start(pr)
		be.setCI(CommitCheck{Name: "ci / test", State: CheckPending})
		be.step()
		b := be.babysit()
		if b.JobID != 0 || !strings.Contains(b.Wait, earlyRoundHeldSep+liveSessionWaitPrefix) {
			t.Fatalf("expected combined early-round live-session wait, got state=%q wait=%q job=%d", b.State, b.Wait, b.JobID)
		}

		// SessionEnd emits EvSessionEnded; onBabysitEvent must match the combined wait and wake immediately.
		if _, err := be.s.SessionHook(be.ctx, &live, []HookEvent{{
			Event: "SessionEnd", SessionID: "early-wake-1", Machine: "box", CLI: "claude",
			At: be.s.now().Add(time.Second).UnixMilli(),
		}}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		if cur := be.babysit(); cur.JobID == 0 || cur.Round == 0 {
			t.Fatalf("combined early-round wait did not wake on SessionEnd: state=%q wait=%q round=%d job=%d",
				cur.State, cur.Wait, cur.Round, cur.JobID)
		}
	})
}

// Audit c10481, c10482: a runner's polls re-examine a queued round every time,
// so the claim path counts a deferral once per episode (not per poll), and a
// capped round's release is the babysit step's to count, not the poll's.
func TestBabysitClaimDeferralCountedOncePerEpisode(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	be.sg.noRetry = true
	pr := be.open()
	be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
	if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
		t.Fatal(err)
	}
	be.start(pr)
	be.step()
	jobID := be.babysit().JobID
	if jobID == 0 {
		t.Fatal("expected queued babysit round")
	}
	agy := *be.admin
	agy.Agent = "google/antigravity"
	be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
		CLIID: "agy-once", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: pr.HeadRef, Repo: pr.Repo,
	})
	claims := func() float64 { return counterValue(t, babysitLiveSessionDeferrals.WithLabelValues("claim")) }
	releases := func() float64 { return counterValue(t, babysitLiveSessionCapReleases) }

	// The first poll to see the session defers the round: one episode.
	before := claims()
	if _, deferring := be.s.claimDeferredByLiveSession(be.ctx, be.s.db.R, jobID); !deferring {
		t.Fatal("round with a live session on its branch isn't deferred at claim")
	}
	if got := claims() - before; got != 1 {
		t.Fatalf("first deferral counted %v, want 1", got)
	}

	// The babysit now says it waits for the session (the poll's nudge did that);
	// the round stays queued, and further polls count nothing.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET state = ?, wait = ?, wait_at = ? WHERE id = ?`,
		BabysitWatching, liveSessionWait("agy"), be.s.nowMS(), be.babysit().ID); err != nil {
		t.Fatal(err)
	}
	before = claims()
	for range 3 {
		if _, deferring := be.s.claimDeferredByLiveSession(be.ctx, be.s.db.R, jobID); !deferring {
			t.Fatal("round with a live session on its branch isn't deferred at claim")
		}
	}
	if got := claims() - before; got != 0 {
		t.Fatalf("repeat polls of one deferral counted %v, want 0", got)
	}

	// Past the cap the round is released; polls of the still-queued job neither
	// defer it nor count the release.
	be.setClock(be.babysit().WaitSince.Add(liveSessionDeferMax + time.Minute))
	beforeRelease := releases()
	for range 3 {
		if _, deferring := be.s.babysitJobLiveSessionQ(be.ctx, be.s.db.R, jobID); deferring {
			t.Fatal("round past the deferral cap is still deferred")
		}
	}
	if got := releases() - beforeRelease; got != 0 {
		t.Fatalf("polls of a capped round counted %v cap releases, want 0", got)
	}
}
