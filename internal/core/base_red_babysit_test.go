package core

import (
	"strings"
	"testing"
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
