package core

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

// openMainPR opens bsPR with BaseRef="main" so fake GetPR refreshes during
// sync steps keep pr.BaseRef populated.
func openMainPR(be *bsEnv) *PullRequest {
	be.t.Helper()
	fp := bsPR
	fp.BaseRef = "main"
	be.pullHook("opened", fp)
	be.s.Wait()
	be.drain()
	return be.pr(fp.Number)
}

// A PR waiting on a dependency-age gate that falls behind its base while
// waiting merges its base branch once the gate opens instead of re-running CI
// on the stale commit; if the base update conflicts, it launches a conflict
// resolution round instead of burning CI.
func TestSyncBeforeRerun_DepAgeGateUpdatesBehindBranch(t *testing.T) {
	t.Run("clean update replaces stale RetryChecks", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.setClock(time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC))
		be.runnerOnline()
		pr := openMainPR(be)
		be.start(pr)
		const head = "7777777aaaa"
		be.sg.logs["ci / test"] = sampleDepAgeLog
		be.ci(head, CheckFailed)
		if b := be.babysit(); b.State != BabysitResting {
			t.Fatalf("expected BabysitResting, got %s (%q)", b.State, b.Wait)
		}

		// Base moved ahead while waiting for the dep-age gate.
		be.sg.behind = map[string]bool{head: true}
		be.setClock(time.Date(2026, 12, 1, 14, 31, 5, 0, time.UTC))
		be.step()

		if be.sg.updated() != 1 {
			b := be.babysit()
			t.Fatalf("expected UpdateBranch to sync stale branch before rerun, updates=%d retries=%v state=%q wait=%q", be.sg.updated(), be.retries(), b.State, b.Wait)
		}
		if len(be.retries()) != 0 {
			t.Fatalf("expected no RetryChecks on stale head after UpdateBranch, retries=%v", be.retries())
		}
		if b := be.babysit(); b.State != BabysitWatching || !strings.Contains(b.Wait, "after merging main into it") {
			t.Fatalf("unexpected state after dep-age sync: %s (%q)", b.State, b.Wait)
		}
	})

	t.Run("conflict launches conflict round instead of RetryChecks", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.setClock(time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC))
		be.runnerOnline()
		pr := openMainPR(be)
		be.start(pr)
		const head = "7777777aaaa"
		be.sg.logs["ci / test"] = sampleDepAgeLog
		be.ci(head, CheckFailed)

		be.sg.behind = map[string]bool{head: true}
		be.sg.updateErr = &forgeAPIError{method: "POST", path: "/repos/me/app/pulls/7/update", status: 409, body: "merge conflict"}
		be.setClock(time.Date(2026, 12, 1, 14, 31, 5, 0, time.UTC))
		be.runnerOnline()
		be.step()

		if be.sg.updated() != 1 {
			t.Fatalf("expected UpdateBranch attempt, updates=%d", be.sg.updated())
		}
		if len(be.retries()) != 0 {
			t.Fatalf("expected no RetryChecks on conflicting head, retries=%v", be.retries())
		}
		if len(be.jobs()) != 1 {
			t.Fatalf("expected conflict-resolution round, jobs=%d state=%q wait=%q", len(be.jobs()), be.babysit().State, be.babysit().Wait)
		}
	})
}

// A rested PR whose rest ends while behind its base merges base cleanly before
// re-running CI instead of re-running its stale parked checks; on conflict the
// rest lifts into a conflict-resolution round.
func TestSyncBeforeRerun_RestedChecksUpdatesBehindBranchAndHandlesConflict(t *testing.T) {
	setupRest := func(t *testing.T) (*bsEnv, *PullRequest, time.Time) {
		t.Helper()
		be := newBabysitEnv(t)
		now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		be.setClock(now)
		be.runnerOnline()
		pr := openMainPR(be)
		be.start(pr)
		be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / test", State: CheckFailed, URL: "https://ci.example.com/run/1"})
		be.poll()
		be.s.Wait()
		// Clear any round job started during setup so the PR is purely resting.
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'done' WHERE source = 'babysit'`); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET job_id = NULL WHERE pr_id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		b := be.babysit()
		b.JobID = 0
		b.Rounds = []BabysitRound{{
			N:            1,
			SHA:          pr.HeadSHA,
			Assessor:     true,
			Parked:       "waiting on upstream",
			ParkedChecks: []string{"ci / test"},
			RestedAt:     now,
			RestUntil:    now.Add(restFirst),
		}}
		be.s.saveRounds(be.ctx, b)
		be.s.setState(be.ctx, b, pr, BabysitResting, restWaitText(&b.Rounds[0]))
		return be, pr, now
	}

	t.Run("clean update replaces RetryChecks when rest ends", func(t *testing.T) {
		be, pr, now := setupRest(t)
		retriesBefore := len(be.retries())
		be.sg.behind = map[string]bool{pr.HeadSHA: true}
		be.setClock(now.Add(restFirst + time.Minute))
		be.runnerOnline()
		be.step()

		if be.sg.updated() != 1 {
			t.Fatalf("expected UpdateBranch when rest ended behind base, updates=%d", be.sg.updated())
		}
		if len(be.retries()) != retriesBefore {
			t.Fatalf("expected no new RetryChecks on stale head, before=%d after=%v", retriesBefore, be.retries())
		}
		// Advancing past faultRerunSettle (3m) while waiting for the async
		// branch update must NOT falsely end rest as failedAgain or launch a
		// round on the stale head (audit #6130.2).
		if r := lastRound(be.babysit()); r == nil || !r.RerunAt.IsZero() {
			t.Fatalf("expected RerunAt to remain zero after base sync, got %+v", r)
		}
		be.setClock(now.Add(restFirst + time.Minute + faultRerunSettle + time.Minute))
		be.runnerOnline()
		be.step()
		if r := lastRound(be.babysit()); r == nil || !r.RerunAt.IsZero() || r.Reply != "" {
			t.Fatalf("expected rest to wait for updated head without failedAgain reply, got %+v", r)
		}
		if len(be.jobs()) != 0 {
			t.Fatalf("expected no round launched on stale head during updateRetry wait, jobs=%d", len(be.jobs()))
		}
		if be.sg.updated() != 1 {
			t.Fatalf("expected no duplicate UpdateBranch within updateRetry, updates=%d", be.sg.updated())
		}
		if len(be.retries()) != retriesBefore {
			t.Fatalf("expected no RetryChecks on stale head while waiting for branch update, before=%d after=%v", retriesBefore, be.retries())
		}
	})

	t.Run("conflict lifts rest into conflict round", func(t *testing.T) {
		be, pr, now := setupRest(t)
		retriesBefore := len(be.retries())
		be.sg.behind = map[string]bool{pr.HeadSHA: true}
		be.sg.updateErr = &forgeAPIError{method: "POST", path: "/repos/me/app/pulls/7/update", status: 409, body: "merge conflict"}
		be.setClock(now.Add(restFirst + time.Minute))
		be.runnerOnline()
		be.step()

		if be.sg.updated() != 1 {
			t.Fatalf("expected UpdateBranch attempt, updates=%d", be.sg.updated())
		}
		if len(be.retries()) != retriesBefore {
			t.Fatalf("expected no new RetryChecks on conflicting head, before=%d after=%v", retriesBefore, be.retries())
		}
		if len(be.jobs()) != 1 {
			t.Fatalf("expected round launched after conflict lifted rest, jobs=%d state=%q wait=%q", len(be.jobs()), be.babysit().State, be.babysit().Wait)
		}
	})

	t.Run("conflict while resting does not call RetryChecks on stale head", func(t *testing.T) {
		be, pr, _ := setupRest(t)
		// Clear the setup's prior flake rerun so restFlakeRerun actually enters
		// rerunForFlake -> syncBranchBeforeRerun on this head while resting.
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET flake_rerun = '' WHERE pr_id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		retriesBefore := len(be.retries())
		be.sg.behind = map[string]bool{pr.HeadSHA: true}
		be.sg.updateErr = &forgeAPIError{method: "POST", path: "/repos/me/app/pulls/7/update", status: 409, body: "merge conflict"}
		be.step()

		if be.sg.updated() != 1 {
			t.Fatalf("expected UpdateBranch attempt while resting, updates=%d", be.sg.updated())
		}
		if len(be.retries()) != retriesBefore {
			t.Fatalf("expected no RetryChecks on conflicting rested head, before=%d after=%v", retriesBefore, be.retries())
		}
		if b := be.babysit(); b.State != BabysitResting {
			t.Fatalf("expected PR to remain resting on conflict, got %s (%q)", b.State, b.Wait)
		}
	})
}

// Cancelled-only checks on a head behind base sync base instead of re-running
// the stale commit's cancelled jobs.
func TestSyncBeforeRerun_CancelledChecksUpdatesBehindBranch(t *testing.T) {
	be := newBabysitEnv(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	be.setClock(now)
	be.runnerOnline()
	pr := openMainPR(be)
	be.start(pr)
	be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "ci / test (pull_request)", State: CheckFailed, Description: "cancelled"})
	be.poll()
	be.s.Wait()
	be.step()

	// Wait past faultRerunSettle with base having moved ahead.
	be.sg.behind = map[string]bool{pr.HeadSHA: true}
	be.setClock(be.clockNow().Add(faultRerunSettle + time.Minute))
	be.step()

	if be.sg.updated() != 1 {
		t.Fatalf("expected UpdateBranch before re-running cancelled checks, updates=%d", be.sg.updated())
	}
	if len(be.retries()) != 0 {
		t.Fatalf("expected no RetryChecks after UpdateBranch, retries=%v", be.retries())
	}
	if b := be.babysit(); b.State != BabysitWatching || !strings.Contains(b.Wait, "after merging main into it") {
		t.Fatalf("unexpected state: %s (%q)", b.State, b.Wait)
	}
}

// Partial retries (flake and runner fault) sync open PRs and stacked drafts
// targeting an open parent PR, while preserving cheap partial retries for
// stackable WipAuto drafts targeting a speculative-candidate line and never
// updating forks, outside PRs, or PRs inside a live candidate.
func TestSyncBeforeRerun_FlakeAndFaultRespectScopeAndGuards(t *testing.T) {
	t.Run("open PR behind base syncs instead of flake RetryChecks", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		be.sg.behind = map[string]bool{pr.HeadSHA: true}
		be.ci(pr.HeadSHA, CheckFailed)

		if be.sg.updated() != 1 {
			t.Fatalf("expected open PR behind base to update branch before flake rerun, updates=%d", be.sg.updated())
		}
		if len(be.retries()) != 0 {
			t.Fatalf("expected no RetryChecks on stale open PR, retries=%v", be.retries())
		}
	})

	t.Run("stacked WipAuto draft behind open parent PR syncs instead of flake RetryChecks", func(t *testing.T) {
		se := newStackEnv(t)
		se.pullHook("opened", ForgePR{
			Number: 10, State: "open", Title: "Parent PR", HeadRef: "stack-parent", BaseRef: "main",
			HeadSHA: "aaaa1111aaaa", Author: "robin", URL: "https://forge.example.com/me/app/pulls/10",
		})
		se.s.Wait()
		se.pullHook("opened", ForgePR{
			Number: 11, State: "draft", Title: "WIP: Child PR", HeadRef: "stack-child", BaseRef: "stack-parent",
			HeadSHA: "bbbb2222bbbb", Author: "robin", URL: "https://forge.example.com/me/app/pulls/11",
		})
		se.s.Wait()
		child := se.pr(11)
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET wip_auto = 1 WHERE id = ?`, child.ID); err != nil {
			t.Fatal(err)
		}
		child = se.pr(11)
		se.start(child)
		se.sg.behind = map[string]bool{child.HeadSHA: true}
		se.sg.setChecks(child.HeadSHA, CommitCheck{Name: "ci / test (pull_request)", State: CheckFailed})
		se.poll()
		se.s.Wait()

		if se.sg.updated() != 1 {
			t.Fatalf("expected stacked draft PR behind moved open parent to update branch, updates=%d", se.sg.updated())
		}
		if len(se.retries()) != 0 {
			t.Fatalf("expected no RetryChecks on stale stacked draft PR, retries=%v", se.retries())
		}
	})

	t.Run("stackable WipAuto draft targeting main keeps cheap 1-job flake RetryChecks", func(t *testing.T) {
		se := newStackEnv(t)
		draft := se.pr(7)
		se.sg.behind = map[string]bool{draft.HeadSHA: true}
		se.sg.setChecks(draft.HeadSHA, CommitCheck{Name: "ci / test (pull_request)", State: CheckFailed})
		se.poll()
		se.s.Wait()

		if se.sg.updated() != 0 {
			t.Fatalf("expected stackable WipAuto draft targeting main to keep cheap partial retry, updates=%d", se.sg.updated())
		}
		if len(se.retries()) != 1 {
			t.Fatalf("expected 1 RetryChecks for stackable draft flake, retries=%v", se.retries())
		}
	})

	t.Run("fork PR and outside PR never call UpdateBranch", func(t *testing.T) {
		be := newBabysitEnv(t)
		pr := be.open()
		be.sg.behind = map[string]bool{pr.HeadSHA: true}

		forkPR := *pr
		forkPR.headRepo = "stranger/app"
		if got := be.s.syncBranchBeforeRerun(be.ctx, nil, &forkPR, true); got != syncSkip {
			t.Fatalf("fork PR sync = %d, want syncSkip", got)
		}

		outsidePR := *pr
		outsidePR.Outside = true
		if got := be.s.syncBranchBeforeRerun(be.ctx, nil, &outsidePR, true); got != syncSkip {
			t.Fatalf("outside PR sync = %d, want syncSkip", got)
		}

		if be.sg.updated() != 0 {
			t.Fatalf("expected 0 UpdateBranch calls for fork/outside PRs, got %d", be.sg.updated())
		}
	})

	t.Run("open PR behind base syncs instead of runner-fault RetryChecks", func(t *testing.T) {
		be := newBabysitEnv(t)
		now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		be.setClock(now)
		be.runnerOnline()
		pr := openMainPR(be)
		be.start(pr)
		be.sg.behind = map[string]bool{pr.HeadSHA: true}
		be.sg.logs["ci / test"] = "failed to write: no space left on device\n"
		be.ci(pr.HeadSHA, CheckFailed)
		// Wait past faultRerunAfter so rerunRunnerFaults attempts the retry.
		be.setClock(be.clockNow().Add(faultRerunAfter + time.Minute))
		be.step()

		if be.sg.updated() != 1 {
			b := be.babysit()
			t.Fatalf("expected open PR behind base to update branch instead of runner-fault RetryChecks, updates=%d retries=%v state=%q wait=%q", be.sg.updated(), be.retries(), b.State, b.Wait)
		}
		if len(be.retries()) != 0 {
			t.Fatalf("expected no RetryChecks on stale head, retries=%v", be.retries())
		}
	})
}

// An open non-WipAuto PR already at place 1 on base tip with passing full CI
// merges directly instead of launching a redundant speculative candidate.
func TestLineFrontFacts_OpenNonWipAutoOnTipMergesWithoutRedundantCandidate(t *testing.T) {
	se := newStackEnv(t)
	// Remove the draft fixtures #7/#8/#9 from the line so #10 is at place 1.
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET armed_at = NULL, queued_at = NULL WHERE number IN (7, 8, 9)`); err != nil {
		t.Fatal(err)
	}
	const head10 = "aaaa1010aaaa"
	se.pullHook("opened", ForgePR{
		Number: 10, State: "open", Title: "Ready PR", HeadRef: "ready-pr", BaseRef: "main",
		HeadSHA: head10, Author: "robin", URL: "https://forge.example.com/me/app/pulls/10",
	})
	se.s.Wait()
	pr10 := se.pr(10)
	se.sg.setChecks(head10, CommitCheck{ID: 10, Name: "ci / backend (pull_request)", State: CheckSuccess})
	se.poll()
	se.s.Wait()
	// Arm #10 and place it in the line at place 1 while already on main's tip.
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET armed_at = ?, armed_by = ?, queued_at = ? WHERE id = ?`,
		se.s.nowMS(), se.admin.User.ID, se.s.nowMS(), pr10.ID); err != nil {
		t.Fatal(err)
	}
	se.sg.behind = map[string]bool{} // already on main's tip!

	se.s.lineChanged(se.ctx, lineRef{forge: pr10.ForgeID, repo: pr10.Repo, base: "main"})
	se.s.Wait()

	if len(se.made) != 0 {
		t.Fatalf("expected 0 redundant speculative candidates for on-tip open PR, made=%v", se.madeHeads())
	}
	if m := se.sg.merged(); len(m) != 1 || m[0].HeadSHA != head10 {
		t.Fatalf("expected direct merge of on-tip open PR without candidate, merges=%+v", m)
	}
}

// In branch-mode updates, readyForUpdate promotes a WipAuto draft before calling
// UpdateBranch. When UpdateBranch conflicts, lineUpdateAct must revert the PR
// back to draft and cancel the wasted full-tier CI run on the old head; when
// UpdateBranch succeeds, it cancels any superseded pre-update CI run on oldHead.
func TestLineUpdateAct_RollsBackDraftAndCancelsRunsOnConflictAndUpdate(t *testing.T) {
	setupBranchFront := func(t *testing.T, updateErr error, updateHead string) (*stackEnv, *PullRequest) {
		t.Helper()
		se := newStackEnv(t)
		// Force branch mode by using a draft-first workflow without wp-queue/** candidates.
		se.sg.files[".forgejo/workflows/ci.yml"] = ciOnEdit
		se.sg.behind = map[string]bool{head7s: true}
		se.sg.updateErr = updateErr
		se.sg.updateHead = updateHead
		se.sg.mu.Lock()
		se.sg.prs[mk(se.f, "me/app", 7)] = &ForgePR{Number: 7, HeadSHA: head7s}
		se.sg.mu.Unlock()
		se.draftGreen(head7s, 5)
		se.step()
		return se, se.pr(7)
	}

	t.Run("conflict reverts draft and cancels old head runs", func(t *testing.T) {
		se, _ := setupBranchFront(t, &forgeAPIError{method: "POST", path: "/repos/me/app/pulls/7/update", status: 409, body: "merge conflict"}, "")

		se.line()

		cur := se.pr(7)
		if cur.State != "draft" || cur.ReadyAt != nil {
			t.Fatalf("expected WipAuto draft reverted after 409 conflict, got state=%q readyAt=%v", cur.State, cur.ReadyAt)
		}
		se.sg.sm.Lock()
		cancelled := slices.Clone(se.sg.cancelled)
		se.sg.sm.Unlock()
		if !slices.Contains(cancelled, head7s) {
			t.Fatalf("expected CancelRunsAt on conflicted old head %s, cancelled=%v", head7s, cancelled)
		}
	})

	t.Run("clean update cancels superseded old head runs when head moved", func(t *testing.T) {
		se, _ := setupBranchFront(t, nil, "9999999newhead")

		se.line()

		if se.sg.updated() != 1 {
			t.Fatalf("expected UpdateBranch call, updates=%d", se.sg.updated())
		}
		se.sg.sm.Lock()
		cancelled := slices.Clone(se.sg.cancelled)
		se.sg.sm.Unlock()
		if !slices.Contains(cancelled, head7s) {
			t.Fatalf("expected CancelRunsAt on superseded old head %s after branch update moved head, cancelled=%v", head7s, cancelled)
		}
	})

	t.Run("no-op update without head move does not cancel live old head runs", func(t *testing.T) {
		// Forge answers 200 OK to UpdateBranch while GetPR still reports oldHead.
		se, _ := setupBranchFront(t, nil, "")

		se.line()

		if se.sg.updated() != 1 {
			t.Fatalf("expected UpdateBranch call, updates=%d", se.sg.updated())
		}
		se.sg.sm.Lock()
		cancelled := slices.Clone(se.sg.cancelled)
		se.sg.sm.Unlock()
		if slices.Contains(cancelled, head7s) {
			t.Fatalf("must not CancelRunsAt when forge did not move head off %s, cancelled=%v", head7s, cancelled)
		}
	})
}

// Unarmed readyCatchUp updates defer while the forge's CI runner pool is
// saturated so unarmed PRs do not starve armed PRs in the merge queue.
func TestReadyCatchUp_DefersWhenPoolSaturated(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	be.disarm(pr.Number)
	be.sg.behind = map[string]bool{pr.HeadSHA: true}
	// Mark the forge's CI pool saturated before CI settles so readyCatchUp defers.
	be.s.poolSat.Store(pr.ForgeID, poolVerdict{saturated: true, at: be.s.now()})
	be.ci(pr.HeadSHA, CheckSuccess)
	be.step()
	if be.sg.updated() != 0 {
		t.Fatalf("expected readyCatchUp to defer while pool is saturated, updates=%d", be.sg.updated())
	}

	// Clear saturation: unarmed catch-up proceeds normally.
	be.s.poolSat.Store(pr.ForgeID, poolVerdict{saturated: false, at: be.s.now()})
	be.step()
	if be.sg.updated() != 1 {
		t.Fatalf("expected readyCatchUp to update once pool is no longer saturated, updates=%d", be.sg.updated())
	}
}

// PreflightShip returns existing_base when the branch already has an open PR
// so wp ship merges the right target (including stacked parent PR branches).
func TestPreflightShip_ReturnsExistingBase(t *testing.T) {
	se := newStackEnv(t)
	se.pullHook("opened", ForgePR{
		Number: 20, State: "open", Title: "Parent", HeadRef: "stack-parent", BaseRef: "main",
		HeadSHA: "aaaa1111aaaa", Author: "robin", URL: "https://forge.example.com/me/app/pulls/20",
	})
	se.pullHook("opened", ForgePR{
		Number: 21, State: "open", Title: "Child", HeadRef: "stack-child", BaseRef: "stack-parent",
		HeadSHA: "bbbb2222bbbb", Author: "robin", URL: "https://forge.example.com/me/app/pulls/21",
	})
	se.s.Wait()

	rep, err := se.s.PreflightShip(se.ctx, se.admin, PreflightShipInput{
		Project: se.p.Key,
		Repo:    "me/app",
		Head:    "stack-child",
		HeadSHA: "bbbb2222bbbb",
	})
	if err != nil {
		t.Fatalf("PreflightShip error: %v", err)
	}
	if rep.ExistingBase != "stack-parent" {
		t.Fatalf("ExistingBase = %q, want %q", rep.ExistingBase, "stack-parent")
	}
}

// retry_ci respects live-session and active held-edit guards even when called
// without a babysit handle, and reports Retried=0 with Updated/Landed flags
// when syncing or landing instead of calling RetryChecks.
func TestRetryCI_SyncGuardsAndOutputs(t *testing.T) {
	runRetry := func(t *testing.T, ae *agentEnv) *RunStep {
		t.Helper()
		a := ae.addAuto(ae.p, "Retry-"+t.Name(), prRule(
			Action{Type: "retry_ci", ID: "retry", Extra: map[string]any{"pr": "{{.Inputs.pr}}"}},
		))
		run := ae.manual(a, map[string]any{"pr": "5"})
		ae.work()
		r := ae.runStatus(run)
		if r.Status != RunSucceeded {
			t.Fatalf("status = %s (%s)", r.Status, r.Error)
		}
		return stepByID(r, "retry")
	}

	t.Run("behind PR updates branch with Retried=0 Updated=true, waiting reports Updated=false", func(t *testing.T) {
		ae := newAgentEnv(t)
		pr := ae.openPR5()
		ae.sg.behind = map[string]bool{pr.HeadSHA: true}

		st := runRetry(t, ae)
		if ae.sg.updated() != 1 {
			t.Fatalf("expected 1 UpdateBranch, got %d", ae.sg.updated())
		}
		if _, _, _, retries := ae.sg.snapshot(); len(retries) != 0 {
			t.Fatalf("expected 0 RetryChecks, got %v", retries)
		}
		if st.Outputs["Retried"] != float64(0) || st.Outputs["Updated"] != true || st.Outputs["Landed"] != false {
			t.Fatalf("unexpected outputs on update: %+v", st.Outputs)
		}

		// Calling retry_ci again while the previous update is still waiting
		// does not report Updated=true or Retried=1 and does not fire RetryChecks.
		st2 := runRetry(t, ae)
		if ae.sg.updated() != 1 {
			t.Fatalf("expected no duplicate UpdateBranch while waiting, got %d", ae.sg.updated())
		}
		if _, _, _, retries := ae.sg.snapshot(); len(retries) != 0 {
			t.Fatalf("expected 0 RetryChecks while waiting, got %v", retries)
		}
		if st2.Outputs["Retried"] != float64(0) || st2.Outputs["Updated"] != false || st2.Outputs["Landed"] != false {
			t.Fatalf("unexpected outputs while waiting: %+v", st2.Outputs)
		}
	})

	t.Run("landed PR finishes with Retried=0 Landed=true", func(t *testing.T) {
		ae := newAgentEnv(t)
		lf := newLandForge(ae.shipEnv)
		pr := ae.openPR5()
		ae.sg.behind = map[string]bool{pr.HeadSHA: true}
		// Ahead(baseTip, headSHA) == 0 marks head's commits as already on base.
		lf.contained["tip-1..."+pr.HeadSHA] = true

		st := runRetry(t, ae)
		ae.s.Wait()
		if ae.sg.updated() != 0 {
			t.Fatalf("expected 0 UpdateBranch on landed PR, got %d", ae.sg.updated())
		}
		if _, _, _, retries := ae.sg.snapshot(); len(retries) != 0 {
			t.Fatalf("expected 0 RetryChecks on landed PR, got %v", retries)
		}
		if st.Outputs["Retried"] != float64(0) || st.Outputs["Updated"] != false || st.Outputs["Landed"] != true {
			t.Fatalf("unexpected outputs on landed PR: %+v", st.Outputs)
		}
	})

	t.Run("skips UpdateBranch when a live session is working on the branch", func(t *testing.T) {
		ae := newAgentEnv(t)
		pr := ae.openPR5()
		ae.sg.behind = map[string]bool{pr.HeadSHA: true}
		now := ae.s.nowMS()
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, title, repo, branch, state, started_at, last_seen_at)
			VALUES (?, 'box', 'live-retry-ci', 'antigravity', 'google/antigravity', 'Live work', ?, ?, 'working', ?, ?)`,
			ae.admin.User.ID, pr.Repo, pr.HeadRef, now, now); err != nil {
			t.Fatal(err)
		}

		st := runRetry(t, ae)
		if ae.sg.updated() != 0 {
			t.Fatalf("expected 0 UpdateBranch during live session, got %d", ae.sg.updated())
		}
		if _, _, _, retries := ae.sg.snapshot(); len(retries) != 1 {
			t.Fatalf("expected fallback to RetryChecks during live session, got %v", retries)
		}
		if st.Outputs["Updated"] != false || st.Outputs["Landed"] != false {
			t.Fatalf("unexpected outputs during live session: %+v", st.Outputs)
		}
	})

	t.Run("skips UpdateBranch when an active held protected-file edit is pending", func(t *testing.T) {
		ae := newAgentEnv(t)
		pr := ae.openPR5()
		ae.sg.behind = map[string]bool{pr.HeadSHA: true}
		b, err := ae.s.StartBabysit(ae.ctx, ae.admin, pr.ID, BabysitInput{})
		if err != nil {
			t.Fatal(err)
		}
		b.Rounds = []BabysitRound{{
			N:   1,
			SHA: pr.HeadSHA,
			Held: &HeldEdit{
				State: heldJudging,
				Files: []string{".forgejo/workflows/ci.yml"},
			},
		}}
		ae.s.saveRounds(ae.ctx, b)

		st := runRetry(t, ae)
		if ae.sg.updated() != 0 {
			t.Fatalf("expected 0 UpdateBranch during active held edit, got %d", ae.sg.updated())
		}
		if _, _, _, retries := ae.sg.snapshot(); len(retries) != 1 {
			t.Fatalf("expected fallback to RetryChecks during active held edit, got %v", retries)
		}
		if st.Outputs["Updated"] != false || st.Outputs["Landed"] != false {
			t.Fatalf("unexpected outputs during active held edit: %+v", st.Outputs)
		}
	})

	t.Run("skips UpdateBranch when a ship review round is active on the branch", func(t *testing.T) {
		ae := newAgentEnv(t)
		pr := ae.openPR5()
		ae.sg.behind = map[string]bool{pr.HeadSHA: true}
		now := ae.s.nowMS()
		bp := `{"repo":"` + pr.Repo + `","branch":"` + pr.HeadRef + `","head_sha":"` + pr.HeadSHA + `"}`
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `INSERT INTO work_log(kind, state, before_pr, created_at, updated_at) VALUES ('review', 'running', ?, ?, ?)`,
			bp, now, now); err != nil {
			t.Fatal(err)
		}

		st := runRetry(t, ae)
		if ae.sg.updated() != 0 {
			t.Fatalf("expected 0 UpdateBranch during active review round, got %d", ae.sg.updated())
		}
		if _, _, _, retries := ae.sg.snapshot(); len(retries) != 1 {
			t.Fatalf("expected fallback to RetryChecks during active review round, got %v", retries)
		}
		if st.Outputs["Updated"] != false || st.Outputs["Landed"] != false {
			t.Fatalf("unexpected outputs during active review round: %+v", st.Outputs)
		}
	})
}

// PreflightShip sets SkipBaseSync when repo/branch has a pending, running, or
// done pre-PR review round matching head_sha (so direct post-review `wp ship`
// does not auto-merge base and move the reviewed head), and clears it when new
// commits are shipped after a done round.
func TestPreflightShip_SkipBaseSyncForPrePRReviewRounds(t *testing.T) {
	ae := newAgentEnv(t)
	now := ae.s.nowMS()
	const (
		branch = "feat-reviewed"
		h1     = "1111111111111111111111111111111111111111"
		h2     = "2222222222222222222222222222222222222222"
	)

	preflight := func(sha string) bool {
		t.Helper()
		rep, err := ae.s.PreflightShip(ae.ctx, ae.admin, PreflightShipInput{
			Project: ae.p.Key,
			Repo:    "me/app",
			Head:    branch,
			HeadSHA: sha,
		})
		if err != nil {
			t.Fatalf("PreflightShip(%s): %v", sha, err)
		}
		return rep.SkipBaseSync
	}

	if preflight(h1) {
		t.Fatalf("expected SkipBaseSync=false before any review round")
	}

	// Pending round at h1 -> SkipBaseSync=true for h1.
	bp := `{"repo":"me/app","branch":"` + branch + `","head_sha":"` + h1 + `"}`
	res, err := ae.s.db.W.ExecContext(ae.ctx, `INSERT INTO work_log(kind, state, before_pr, created_at, updated_at) VALUES ('review', 'pending', ?, ?, ?)`,
		bp, now, now)
	if err != nil {
		t.Fatal(err)
	}
	roundID, _ := res.LastInsertId()
	if !preflight(h1) {
		t.Fatalf("expected SkipBaseSync=true for pending review round at h1")
	}

	// Done round at h1 -> SkipBaseSync=true for h1, false for new commit h2.
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `UPDATE work_log SET state = 'done', before_pr = ? WHERE id = ?`,
		`{"repo":"me/app","branch":"`+branch+`","head_sha":"`+h1+`","decided_head_sha":"`+h1+`"}`, roundID); err != nil {
		t.Fatal(err)
	}
	if !preflight(h1) {
		t.Fatalf("expected SkipBaseSync=true for done review round at h1")
	}
	if preflight(h2) {
		t.Fatalf("expected SkipBaseSync=false when shipping new commit h2 after done review at h1")
	}

	// Once ship_done=1, SkipBaseSync returns false.
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `UPDATE work_log SET before_pr = ? WHERE id = ?`,
		`{"repo":"me/app","branch":"`+branch+`","head_sha":"`+h1+`","ship_done":true}`, roundID); err != nil {
		t.Fatal(err)
	}
	if preflight(h1) {
		t.Fatalf("expected SkipBaseSync=false after ship_done=true")
	}

	// ShipBaseSync reports the same ExistingBase and SkipBaseSync without
	// evaluating deterministic gates.
	info, err := ae.s.ShipBaseSync(ae.ctx, ae.admin, ShipBaseSyncInput{
		Project: ae.p.Key,
		Repo:    "me/app",
		Head:    branch,
		HeadSHA: h1,
	})
	if err != nil {
		t.Fatalf("ShipBaseSync: %v", err)
	}
	if info.SkipBaseSync {
		t.Fatalf("expected ShipBaseSync.SkipBaseSync=false after ship_done=true")
	}
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `UPDATE work_log SET state = 'running', before_pr = ? WHERE id = ?`,
		`{"repo":"me/app","branch":"`+branch+`","head_sha":"`+h1+`"}`, roundID); err != nil {
		t.Fatal(err)
	}
	info, err = ae.s.ShipBaseSync(ae.ctx, ae.admin, ShipBaseSyncInput{
		Project: ae.p.Key,
		Repo:    "me/app",
		Head:    branch,
		HeadSHA: h1,
	})
	if err != nil {
		t.Fatalf("ShipBaseSync running: %v", err)
	}
	if !info.SkipBaseSync {
		t.Fatalf("expected ShipBaseSync.SkipBaseSync=true while review round is running")
	}
}

func TestRecordRoundOutcomePreservesHeldTipOnErrOnBranch(t *testing.T) {
	be, _, job := protHeldEnv(t)
	tipSHA := "2222222222222222222222222222222222222222"
	// Finish the round as pushMoved errOnBranch with a held_patch verified
	// against the moved remote tip (pushed=false, commit=tipSHA).
	be.sg.files[tipSHA+":.github/workflows/ci.yml"] = "v2\n"
	raw, err := json.Marshal(map[string]any{
		"rebased":    true,
		"commit":     tipSHA,
		"held_patch": "diff --git a/.github/workflows/ci.yml b/.github/workflows/ci.yml\n--- a/.github/workflows/ci.yml\n+++ b/.github/workflows/ci.yml\n@@ -1 +1,2 @@\n v2\n+agent-fix\n",
		"held_files": []string{".github/workflows/ci.yml"},
	})
	if err != nil {
		t.Fatal(err)
	}
	allowAns, _ := json.Marshal(map[string]any{
		"decision": "allow", "weakens": false, "in_scope": true,
		"claims_verified": true, "reason": "ok",
	})
	be.llm.answers["opencode/muse-spark-1.3-contributor-free"] = string(allowAns)
	if err := be.s.write(be.ctx, SystemActor(), func(tx *tx) error { return tx.finishRunnerJob(be.ctx, job, "done", nil, raw, "") }); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.drain()

	got := be.babysit()
	if got == nil || len(got.Rounds) != 1 {
		t.Fatalf("babysit = %+v", got)
	}
	r := &got.Rounds[0]
	if r.Pushed {
		t.Fatalf("expected r.Pushed=false on errOnBranch, got true")
	}
	if r.Held == nil || r.Held.Patch == "" {
		t.Fatalf("expected r.Held recorded, got %+v", r.Held)
	}
	if r.PushSHA != tipSHA {
		t.Fatalf("r.PushSHA = %q, want %q so verifyHeld and roundMatchesHead use tip", r.PushSHA, tipSHA)
	}
	if !roundMatchesHead(r, tipSHA) {
		t.Fatalf("roundMatchesHead(r, tipSHA) = false, want true once pr.HeadSHA updates to tip")
	}
	if activeHeldRound(got, tipSHA) == nil {
		t.Fatalf("activeHeldRound(got, tipSHA) = nil, want active held round matched on tip")
	}
}
