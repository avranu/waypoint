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
		be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckSuccess})
		if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
		agy := *be.admin
		agy.Agent = "google/antigravity"
		sid := be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
			CLIID: "agy-held", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: pr.HeadRef, Repo: pr.Repo,
		})
		if sid == 0 {
			t.Fatal("EnsureCLISessionWithContext returned 0")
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
		be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckSuccess})
		if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
		agy := *be.admin
		agy.Agent = "google/antigravity"
		be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
			CLIID: "agy-revive", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: pr.HeadRef, Repo: pr.Repo,
		})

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

		// A live session now becomes active on the PR's branch BEFORE the runner claims babysitJobID.
		agy := *be.admin
		agy.Agent = "google/antigravity"
		be.s.EnsureCLISessionWithContext(be.ctx, &agy, CLISessionContext{
			CLIID: "agy-queued", Machine: "box", CLI: "antigravity", Cwd: "/work/app", Branch: pr.HeadRef, Repo: pr.Repo,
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
	be.s.RecordSessionActivity(be.ctx, &runnerActor, sid, "real-cli", "box", "", "", pr.HeadRef, pr.Repo, true)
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

// WP-2458: RecordSessionActivity with isWrite=false (GET) refreshes last_seen_at
// and branch for a working session, and never revives an idle, waiting, or ended
// session; isWrite=true refreshes idle/waiting to working but never revives ended.
func TestRecordSessionActivityReadVsWriteSemantics(t *testing.T) {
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

	// 1. Working session: GET (isWrite=false) after 2m refreshes last_seen_at and records branch/repo.
	t1 := t0.Add(2 * time.Minute)
	be.setClock(t1)
	be.s.RecordSessionActivity(be.ctx, &live, sid, "act-1", "box", "", "", "feat/wp-2458", "me/app", false)
	sess, err := be.s.sessionByID(be.ctx, be.s.db.R, be.admin, sid)
	if err != nil {
		t.Fatal(err)
	}
	if sess.LastSeenAt.UnixMilli() != t1.UnixMilli() || sess.Branch != "feat/wp-2458" || !strings.EqualFold(sess.Repo, "me/app") {
		t.Fatalf("GET on working session: seen=%v branch=%q repo=%q", sess.LastSeenAt, sess.Branch, sess.Repo)
	}

	// 2. Idle session: GET (isWrite=false) must NOT revive, bump last_seen_at,
	// or acquire the SQLite write lock; repeated GETs short-circuit via sessCache.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE agent_sessions SET state = 'idle' WHERE id = ?`, sid); err != nil {
		t.Fatal(err)
	}
	be.s.invalidateSessionCache(be.admin.User.ID, "box", "act-1")
	t2 := t1.Add(3 * time.Minute)
	be.setClock(t2)
	// Hold the SQLite writer connection to prove GET on an idle session never enters s.write.
	wtx, err := be.s.db.W.BeginTx(be.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	getCtx, cancel := context.WithTimeout(be.ctx, 500*time.Millisecond)
	be.s.RecordSessionActivity(getCtx, &live, sid, "act-1", "box", "", "", "other-branch", "me/app", false)
	be.s.RecordSessionActivity(getCtx, &live, sid, "act-1", "box", "", "", "yet-another-branch", "me/app", false)
	getErr := getCtx.Err()
	cancel()
	if err := wtx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if getErr != nil {
		t.Fatalf("GET on idle session blocked on SQLite writer lock: %v", getErr)
	}
	be.s.sessCache.mu.Lock()
	cachedIdle, hasCachedIdle := be.s.sessCache.m[strings.Join([]string{itoa64(be.admin.User.ID), "box", "act-1"}, "|")]
	be.s.sessCache.mu.Unlock()
	if !hasCachedIdle || cachedIdle.working || cachedIdle.touchedAt.IsZero() {
		t.Fatalf("idle GET did not populate non-working cache entry: has=%v entry=%+v", hasCachedIdle, cachedIdle)
	}
	sess, _ = be.s.sessionByID(be.ctx, be.s.db.R, be.admin, sid)
	if sess.stored != SessionIdle || sess.LastSeenAt.UnixMilli() != t1.UnixMilli() || sess.Branch != "feat/wp-2458" {
		t.Fatalf("GET revived idle session: state=%q seen=%v branch=%q", sess.stored, sess.LastSeenAt, sess.Branch)
	}

	// 3. Idle session: WRITE (isWrite=true) still bypasses the working=false cache entry and refreshes back to working.
	be.s.RecordSessionActivity(be.ctx, &live, sid, "act-1", "box", "", "", "feat/write-branch", "me/app", true)
	sess, _ = be.s.sessionByID(be.ctx, be.s.db.R, be.admin, sid)
	if sess.stored != SessionWorking || sess.LastSeenAt.UnixMilli() != t2.UnixMilli() || sess.Branch != "feat/write-branch" {
		t.Fatalf("write did not refresh idle session: state=%q seen=%v branch=%q", sess.stored, sess.LastSeenAt, sess.Branch)
	}

	// 4. Ended session: neither GET (without write lock) nor WRITE nor HeartbeatSession may revive it.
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
	be.s.RecordSessionActivity(endGetCtx, &live, sid, "act-1", "box", "", "", "revived-branch", "me/app", false)
	be.s.RecordSessionActivity(endGetCtx, &live, sid, "act-1", "box", "", "", "revived-branch", "me/app", false)
	endGetErr := endGetCtx.Err()
	cancelEnd()
	if err := wtx2.Rollback(); err != nil {
		t.Fatal(err)
	}
	if endGetErr != nil {
		t.Fatalf("GET on ended session blocked on SQLite writer lock: %v", endGetErr)
	}
	be.s.RecordSessionActivity(be.ctx, &live, sid, "act-1", "box", "", "", "revived-branch", "me/app", true)
	live.Session = sid
	if err := be.s.HeartbeatSession(be.ctx, &live, "act-1", "box", "revived-branch", "me/app"); err != nil {
		t.Fatal(err)
	}
	sess, _ = be.s.sessionByID(be.ctx, be.s.db.R, be.admin, sid)
	if sess.EndedAt == nil || sess.stored != SessionEnded || sess.Branch != "feat/write-branch" {
		t.Fatalf("ended session was revived: state=%q ended=%v branch=%q", sess.stored, sess.EndedAt, sess.Branch)
	}
}
