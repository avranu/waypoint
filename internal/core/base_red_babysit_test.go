package core

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func openPRWithBase(be *bsEnv, base string) *PullRequest {
	be.t.Helper()
	p := bsPR
	p.BaseRef = base
	be.pullHook("opened", p)
	be.s.Wait()
	be.drain()
	return be.pr(7)
}

func seedBaseChecks(t *testing.T, be *bsEnv, pr *PullRequest, tip string, names ...string) {
	t.Helper()
	if pr.BaseRef == "" {
		t.Fatalf("expected PR base_ref to be set before seedBaseChecks")
	}
	base := pr.BaseRef
	now := be.clockNow().UnixMilli()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO branch_activity(forge_id, repo, branch, head_sha, pushed_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(forge_id, repo, branch) DO UPDATE SET head_sha = excluded.head_sha`, pr.ForgeID, pr.Repo, base, tip, now); err != nil {
		t.Fatal(err)
	}
	res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_heads(forge_id, repo, sha, state, seen_at) VALUES (?, ?, ?, 'failed', ?)
		ON CONFLICT(forge_id, repo, sha) DO UPDATE SET state = 'failed'`, pr.ForgeID, pr.Repo, tip, now)
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil || id == 0 {
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT id FROM ci_heads WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND sha = ?`, pr.ForgeID, pr.Repo, tip).Scan(&id); err != nil {
			t.Fatal(err)
		}
	}
	var forgeChecks []CommitCheck
	for _, n := range names {
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_checks(head_id, name, state, updated_at) VALUES (?, ?, 'failed', ?)`, id, n, now); err != nil {
			t.Fatal(err)
		}
		forgeChecks = append(forgeChecks, CommitCheck{Name: n, State: CheckFailed})
	}
	be.sg.setChecks(tip, forgeChecks...)
}

// A PR whose only failed check already fails on pr.BaseRef (matching across
// push vs pull_request event suffixes) stays in BabysitWatching with 0 rounds
// dispatched and is never parked in needs_person or flake-rerun; adding a
// non-base failed check dispatches a round normally (WP-2832).
func TestBabysitStepWaitsForBaseRedChecks(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := openPRWithBase(be, "main")
	be.start(pr)
	base := pr.BaseRef
	seedBaseChecks(t, be, pr, "47c9cb3", "ci / e2e shard 2 (push)")

	be.sg.setChecks(pr.HeadSHA,
		CommitCheck{Name: "ci / backend (pull_request)", State: CheckSuccess},
		CommitCheck{Name: "ci / e2e shard 2 (pull_request)", State: CheckFailed, URL: "https://ci.example.com/run/1"},
	)
	be.poll()
	be.s.Wait()
	be.step()

	b := be.babysit()
	if b.State != BabysitWatching {
		t.Fatalf("expected state %q while waiting for base red check, got %q (wait: %q)", BabysitWatching, b.State, b.Wait)
	}
	if b.Round != 0 || len(b.Rounds) != 0 || b.JobID != 0 {
		t.Fatalf("expected 0 rounds dispatched for base-red check, got round=%d job=%d rounds=%+v", b.Round, b.JobID, b.Rounds)
	}
	if !strings.Contains(b.Wait, base) || !strings.Contains(b.Wait, "ci / e2e shard 2") {
		t.Errorf("expected wait message to mention base %q and failing check, got %q", base, b.Wait)
	}
	if fr := parseFlakeRerun(b.flakeRerun); fr.SHA != "" {
		t.Errorf("expected no flake rerun for base-red check, got %+v", fr)
	}

	// Adding a non-base failed check alongside the base-red check dispatches normally.
	be.sg.setChecks(pr.HeadSHA,
		CommitCheck{Name: "ci / backend (pull_request)", State: CheckFailed, URL: "https://ci.example.com/run/2"},
		CommitCheck{Name: "ci / e2e shard 2 (pull_request)", State: CheckFailed, URL: "https://ci.example.com/run/1"},
	)
	if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, pr.HeadSHA); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.step()
	if fr := parseFlakeRerun(be.babysit().flakeRerun); sameSHA(fr.SHA, pr.HeadSHA) {
		be.rerunFails()
	}

	b = be.babysit()
	if b.Round != 1 || b.JobID == 0 || b.State != BabysitWorking {
		t.Fatalf("expected round 1 dispatched once a non-base check fails, got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
	}
}

// A PR that fails only a base-red check still dispatches when it fixes the base
// (fixesBase == true), or when there is an open review comment or merge conflict
// (WP-2832).
func TestBabysitDispatchesBaseRedWhenFixingBaseOrOtherWork(t *testing.T) {
	t.Run("fixesBase", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := openPRWithBase(be, "main")
		be.start(pr)
		seedBaseChecks(t, be, pr, "47c9cb3", "ci / e2e shard 2 (push)")

		be.sg.setChecks(pr.HeadSHA,
			CommitCheck{Name: "ci / e2e shard 2 (pull_request)", State: CheckSuccess},
		)
		be.sg.setContainsFn(func(sha, headSHA string) (bool, error) {
			return sha == "47c9cb3" && sameSHA(headSHA, pr.HeadSHA), nil
		})
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET state = 'draft', armed_at = NULL WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.poll()
		be.s.Wait()

		pr = be.pr(7)
		b := be.babysit()
		be.s.babysitRoundWithChurn(be.ctx, b, pr, []string{"ci / e2e shard 2 (pull_request)"}, false, nil, nil, nil, nil)
		b = be.babysit()
		if b.Round != 1 || b.JobID == 0 || b.State != BabysitWorking {
			t.Fatalf("expected PR fixing base to dispatch round 1, got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
		}
	})

	t.Run("withComment", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := openPRWithBase(be, "main")
		be.start(pr)
		seedBaseChecks(t, be, pr, "47c9cb3", "ci / e2e shard 2 (push)")
		be.sg.setChecks(pr.HeadSHA,
			CommitCheck{Name: "ci / e2e shard 2 (pull_request)", State: CheckFailed},
		)
		be.sg.threads = humanThread()
		be.poll()
		be.s.Wait()
		be.s.babysitStep(be.ctx, pr.ID, true)
		be.s.Wait()
		b := be.babysit()
		if b.Round != 1 || b.JobID == 0 || b.State != BabysitWorking {
			t.Fatalf("expected PR with base-red check + open comment to dispatch round 1, got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
		}
	})

	t.Run("withConflict", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := openPRWithBase(be, "main")
		be.start(pr)
		seedBaseChecks(t, be, pr, "47c9cb3", "ci / e2e shard 2 (push)")
		be.sg.setChecks(pr.HeadSHA,
			CommitCheck{Name: "ci / e2e shard 2 (pull_request)", State: CheckFailed},
		)
		be.poll()
		be.s.Wait()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET mergeable = 0, head_at = NULL, mergeable_since = NULL WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.step()
		b := be.babysit()
		if b.Round != 1 || b.JobID == 0 || b.State != BabysitWorking {
			t.Fatalf("expected PR with base-red check + conflict to dispatch round 1, got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
		}
	})
}

// Historical RoundNothingPushed rounds whose work was solely RoundBase do not
// count toward stalled() or babysitMaxAssessors parking in assessorBlockedFor
// (WP-2832).
func TestRoundBaseNothingPushedExcludedFromStallAndMaxAssessors(t *testing.T) {
	baseByWorkClass := BabysitRound{N: 1, SHA: "aaa", Class: RoundNothingPushed, WorkClass: RoundBase, Checks: []string{"ci / e2e shard 2 (push)"}}
	baseByLedger := BabysitRound{N: 2, SHA: "aaa", Class: RoundNothingPushed, Checks: []string{"ci / e2e shard 2 (push)"}, Ledger: []LedgerEntry{{ID: "ci / e2e shard 2 (push)", Kind: "check", Class: RoundBase}}}
	baseByBoth := BabysitRound{N: 3, SHA: "aaa", Class: RoundNothingPushed, WorkClass: RoundBase, Checks: []string{"ci / e2e shard 2 (push)"}, Ledger: []LedgerEntry{{ID: "ci / e2e shard 2 (push)", Kind: "check", Class: RoundBase}}}

	b := &Babysit{Model: babysitModel, MaxRounds: babysitMaxRounds, MaxRepeats: babysitMaxRepeats, Round: 3, Rounds: []BabysitRound{baseByWorkClass, baseByLedger, baseByBoth}}
	if got := stalled(b); got != 0 {
		t.Fatalf("expected stalled=0 for base-only nothing_pushed rounds, got %d", got)
	}
	if p := planRound(b, "bbb", false, "", 0, "work"); p.rung == rungAssessor {
		t.Fatalf("expected planRound not to escalate base-only nothing_pushed rounds to assessor, got %+v", p)
	}

	// Same three rounds marked as Assessor must not trip babysitMaxAssessors or same-SHA block.
	for i := range b.Rounds {
		b.Rounds[i].Assessor = true
	}
	if why := assessorBlockedFor(b, "aaa", &BabysitRound{Checks: []string{"ci / e2e shard 2 (push)"}}, nil); why != "" {
		t.Fatalf("expected base-only nothing_pushed assessor rounds not to block/park, got %q", why)
	}
	if why := assessorBlockedFor(b, "bbb", &BabysitRound{Checks: []string{"ci / backend (pull_request)"}}, nil); why != "" {
		t.Fatalf("expected base-only nothing_pushed assessor rounds not to trip babysitMaxAssessors, got %q", why)
	}

	// Contrast: non-base nothing_pushed rounds (or mixed ledger / conflict) still count.
	nonBase := &Babysit{Model: babysitModel, MaxRounds: babysitMaxRounds, MaxRepeats: babysitMaxRepeats, Round: 3, Rounds: []BabysitRound{
		{N: 1, SHA: "aaa", Class: RoundNothingPushed, WorkClass: RoundCIConflict, Checks: []string{"ci / backend (pull_request)"}},
		{N: 2, SHA: "bbb", Class: RoundNothingPushed, WorkClass: RoundBase, Conflict: true, Checks: []string{"ci / e2e shard 2 (push)"}},
		{N: 3, SHA: "ccc", Class: RoundNothingPushed, WorkClass: RoundBase, Ledger: []LedgerEntry{
			{ID: "ci / e2e shard 2 (push)", Kind: "check", Class: RoundBase},
			{ID: "ci / backend (pull_request)", Kind: "check", Class: RoundCIConflict},
		}},
	}}
	if got := stalled(nonBase); got != 3 {
		t.Fatalf("expected stalled=3 for non-base/mixed nothing_pushed rounds, got %d", got)
	}
	for i := range nonBase.Rounds {
		nonBase.Rounds[i].Assessor = true
	}
	if why := assessorBlockedFor(nonBase, "ddd", &BabysitRound{Checks: []string{"ci / other (pull_request)"}}, nil); !strings.Contains(why, "3 assessor rounds") {
		t.Fatalf("expected 3 non-base nothing_pushed assessor rounds to trip babysitMaxAssessors, got %q", why)
	}
}

// A PR already parked in needs_person over RoundBase-only checks is released
// back to BabysitWatching instead of staying parked until a person answers
// (audit 6107.2, WP-2832).
func TestParkedBaseRedPRReleasedToWatching(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := openPRWithBase(be, "main")
	be.start(pr)
	seedBaseChecks(t, be, pr, "47c9cb3", "ci / e2e shard 2 (push)")
	be.sg.setChecks(pr.HeadSHA,
		CommitCheck{Name: "ci / backend (pull_request)", State: CheckSuccess},
		CommitCheck{Name: "ci / e2e shard 2 (pull_request)", State: CheckFailed, URL: "https://ci.example.com/run/1"},
	)
	if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, pr.HeadSHA); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()

	b := be.babysit()
	b.Rounds = []BabysitRound{{
		N:            1,
		SHA:          pr.HeadSHA,
		Assessor:     true,
		Checks:       []string{"ci / e2e shard 2 (pull_request)"},
		Parked:       "3 assessor rounds and still more to fix",
		ParkSHA:      pr.HeadSHA,
		ParkedChecks: []string{"ci / e2e shard 2 (pull_request)"},
		Class:        RoundNothingPushed,
		WorkClass:    RoundBase,
		Ledger:       []LedgerEntry{{ID: "ci / e2e shard 2 (pull_request)", Kind: "check", Class: RoundBase}},
	}}
	b.Round = 1
	b.RoundSHA = pr.HeadSHA
	raw, _ := json.Marshal(b.Rounds)
	if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "round_sha": pr.HeadSHA, "rounds": string(raw)}); err != nil {
		t.Fatal(err)
	}
	be.s.setNeedsPerson(be.ctx, b, pr, parkWait+"what should happen?", "", "")

	be.step()

	b = be.babysit()
	if b.State != BabysitWatching {
		t.Fatalf("expected parked base-red PR to return to %q, got %q (wait: %q)", BabysitWatching, b.State, b.Wait)
	}
	if !strings.Contains(b.Wait, "main") || !strings.Contains(b.Wait, "ci / e2e shard 2") {
		t.Errorf("expected base-red wait message, got %q", b.Wait)
	}
	if b.Round != 1 || b.JobID != 0 {
		t.Errorf("expected no new round dispatched when releasing park, got round=%d job=%d", b.Round, b.JobID)
	}
	if b.Rounds[0].Reply == "" {
		t.Errorf("expected park reply to be set when releasing base-red park")
	}
}

// Even when every assessor round since the last answer was a base-only
// nothing_pushed round, assessorBlockedFor still enforces the b.MaxRounds
// ceiling once an assessor round has run past MaxRounds (audit 6107.3).
func TestAssessorBlockedStillEnforcesMaxRoundsForBaseOnlyAssessors(t *testing.T) {
	b := &Babysit{
		Model:      babysitModel,
		MaxRounds:  10,
		MaxRepeats: babysitMaxRepeats,
		Round:      11,
		Rounds: []BabysitRound{
			{N: 9, SHA: "aaa", Assessor: true, Class: RoundNothingPushed, WorkClass: RoundBase, Checks: []string{"ci / e2e shard 2 (push)"}},
			{N: 10, SHA: "bbb", Assessor: true, Class: RoundNothingPushed, WorkClass: RoundBase, Checks: []string{"ci / e2e shard 2 (push)"}},
			{N: 11, SHA: "ccc", Assessor: true, Class: RoundNothingPushed, WorkClass: RoundBase, Checks: []string{"ci / e2e shard 2 (push)"}},
		},
	}
	why := assessorBlockedFor(b, "ddd", &BabysitRound{Checks: []string{"ci / e2e shard 2 (push)"}}, nil)
	if !strings.Contains(why, "the most a babysit runs") {
		t.Fatalf("expected max-rounds park even with only base-only nothing_pushed assessors, got %q", why)
	}
}

// waitForBaseRed leaves the merge line when holding a queued PR so PRs behind
// it are not stalled behind frontGrace (audit 6107.4).
func TestWaitForBaseRedLeavesMergeQueue(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := openPRWithBase(be, "main")
	be.start(pr)
	seedBaseChecks(t, be, pr, "47c9cb3", "ci / e2e shard 2 (push)")

	now := be.clockNow().UnixMilli()
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET armed_at = ?, queued_at = ?, ready_at = ? WHERE id = ?`, now, now, now, pr.ID); err != nil {
		t.Fatal(err)
	}
	be.sg.setChecks(pr.HeadSHA,
		CommitCheck{Name: "ci / e2e shard 2 (pull_request)", State: CheckFailed, URL: "https://ci.example.com/run/1"},
	)
	if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, pr.HeadSHA); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.step()

	if got := be.pr(7).QueuedAt; got != nil {
		t.Fatalf("expected base-red hold to leave merge queue (queued_at=nil), got %v", got)
	}
	b := be.babysit()
	if b.State != BabysitWatching || !strings.Contains(b.Wait, "waiting for failing base check") {
		t.Fatalf("expected watching base-red wait, got state=%q wait=%q", b.State, b.Wait)
	}
}

// Once a PR is held for failing base checks, moving pr.BaseRef to a new tip
// whose CI is not stored yet or still pending keeps the hold instead of
// dispatching a premature round (audit 6107.5).
func TestWaitForBaseRedKeepsHoldWhileNewBaseTipCIPending(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := openPRWithBase(be, "main")
	be.start(pr)
	seedBaseChecks(t, be, pr, "47c9cb3", "ci / e2e shard 2 (push)")

	be.sg.setChecks(pr.HeadSHA,
		CommitCheck{Name: "ci / backend (pull_request)", State: CheckSuccess},
		CommitCheck{Name: "ci / e2e shard 2 (pull_request)", State: CheckFailed, URL: "https://ci.example.com/run/1"},
	)
	if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, pr.HeadSHA); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.step()

	if b := be.babysit(); b.State != BabysitWatching || !strings.Contains(b.Wait, "waiting for failing base check") {
		t.Fatalf("precondition failed: expected base-red wait, got state=%q wait=%q", b.State, b.Wait)
	}

	// Base moves to a new SHA with no ci_heads/ci_checks rows yet.
	now := be.clockNow().UnixMilli()
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE branch_activity SET head_sha = 'newtip1', pushed_at = ? WHERE forge_id = ? AND repo = ? AND branch = 'main'`, now, pr.ForgeID, pr.Repo); err != nil {
		t.Fatal(err)
	}
	be.step()
	b := be.babysit()
	if b.State != BabysitWatching || b.Round != 0 || b.JobID != 0 {
		t.Fatalf("expected hold while new base tip CI is missing, got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
	}
	if !strings.Contains(b.Wait, "newtip1") {
		t.Errorf("expected wait message to mention pending base tip newtip1, got %q", b.Wait)
	}

	// A new non-base check failing on the PR must NOT stay held while newtip1 is pending.
	be.sg.setChecks(pr.HeadSHA,
		CommitCheck{Name: "ci / backend (pull_request)", State: CheckFailed, URL: "https://ci.example.com/run/2"},
		CommitCheck{Name: "ci / e2e shard 2 (pull_request)", State: CheckFailed, URL: "https://ci.example.com/run/1"},
	)
	if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, pr.HeadSHA); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.step()
	if fr := parseFlakeRerun(be.babysit().flakeRerun); sameSHA(fr.SHA, pr.HeadSHA) {
		be.rerunFails()
	}
	if b = be.babysit(); b.Round != 1 || b.JobID == 0 || b.State != BabysitWorking {
		t.Fatalf("expected non-base failure to dispatch even while new base tip is pending, got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
	}
}

// While a PR waits on a settled-failed base tip, waitForBaseRed periodically
// re-reads that tip's CI so a missed webhook turning the base green releases
// the hold, and watchingStaleChecks recognizes the base-red wait (audit 6107.6).
func TestWaitForBaseRedRefreshesStaleBaseTipCI(t *testing.T) {
	if !watchingStaleChecks(baseRedWaitText("main", []string{"ci / e2e shard 2 (pull_request)"})) {
		t.Fatalf("expected watchingStaleChecks to match base-red wait text")
	}

	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := openPRWithBase(be, "main")
	be.start(pr)
	seedBaseChecks(t, be, pr, "47c9cb3", "ci / e2e shard 2 (push)")

	be.sg.setChecks(pr.HeadSHA,
		CommitCheck{Name: "ci / e2e shard 2 (pull_request)", State: CheckFailed, URL: "https://ci.example.com/run/1"},
	)
	if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, pr.HeadSHA); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.step()
	if b := be.babysit(); b.State != BabysitWatching || !strings.Contains(b.Wait, "waiting for failing base check") {
		t.Fatalf("precondition failed: expected base-red wait, got state=%q wait=%q", b.State, b.Wait)
	}

	// Base turns green on the forge without updating stored ci_checks.
	be.sg.setChecks("47c9cb3",
		CommitCheck{Name: "ci / e2e shard 2 (push)", State: CheckSuccess},
	)
	be.setClock(be.clockNow().Add(parkReread + time.Minute))
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ? WHERE last_seen_at IS NOT NULL`, be.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	be.step()
	if fr := parseFlakeRerun(be.babysit().flakeRerun); sameSHA(fr.SHA, pr.HeadSHA) {
		be.rerunFails()
	}

	b := be.babysit()
	if strings.Contains(b.Wait, "waiting for failing base check") || b.Round != 1 || b.JobID == 0 {
		t.Fatalf("expected stale base tip refresh to release hold and dispatch round 1, got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
	}
}
