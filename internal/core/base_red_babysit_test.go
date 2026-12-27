package core

import (
	"context"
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

// seedCIHead upserts a ci_heads row and looks up its id explicitly via SELECT,
// because SQLite does not update last_insert_rowid on ON CONFLICT DO UPDATE
// (c12313, c12314).
func seedCIHead(t *testing.T, be *bsEnv, pr *PullRequest, sha, state string) int64 {
	t.Helper()
	now := be.clockNow().UnixMilli()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_heads(forge_id, repo, sha, state, seen_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(forge_id, repo, sha) DO UPDATE SET state = excluded.state`, pr.ForgeID, pr.Repo, sha, state, now); err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT id FROM ci_heads WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND sha = ?`, pr.ForgeID, pr.Repo, sha).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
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
	id := seedCIHead(t, be, pr, tip, "failed")
	if _, err := be.s.db.W.ExecContext(be.ctx, `DELETE FROM ci_checks WHERE head_id = ?`, id); err != nil {
		t.Fatal(err)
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
// back to BabysitWatching instead of staying parked until a person answers,
// including when lastRound had prior settled comments or when base has since
// moved to a pending or passing tip, while a non-base rest stays parked
// (audits 6107.2, 6122.2, WP-2832).
func TestParkedBaseRedPRReleasedToWatching(t *testing.T) {
	setupParked := func(t *testing.T, round BabysitRound, state string, mutate ...func(time.Time, *BabysitRound)) (*bsEnv, *PullRequest) {
		t.Helper()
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

		for _, fn := range mutate {
			fn(be.clockNow(), &round)
		}
		round.SHA = pr.HeadSHA
		round.ParkSHA = pr.HeadSHA
		b := be.babysit()
		b.Rounds = []BabysitRound{round}
		b.Round = 1
		b.RoundSHA = pr.HeadSHA
		raw, err := json.Marshal(b.Rounds)
		if err != nil {
			t.Fatal(err)
		}
		if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "round_sha": pr.HeadSHA, "rounds": string(raw)}); err != nil {
			t.Fatal(err)
		}
		if state == BabysitResting {
			be.s.setState(be.ctx, b, pr, BabysitResting, restWaitText(&b.Rounds[0]))
		} else {
			be.s.setNeedsPerson(be.ctx, b, pr, parkWait+"what should happen?", "", "")
		}
		return be, pr
	}

	t.Run("liveBaseRed", func(t *testing.T) {
		be, _ := setupParked(t, BabysitRound{
			N:            1,
			Assessor:     true,
			Checks:       []string{"ci / e2e shard 2 (pull_request)"},
			Parked:       "3 assessor rounds and still more to fix",
			ParkedChecks: []string{"ci / e2e shard 2 (pull_request)"},
			Class:        RoundNothingPushed,
			WorkClass:    RoundBase,
			Ledger:       []LedgerEntry{{ID: "ci / e2e shard 2 (pull_request)", Kind: "check", Class: RoundBase}},
		}, BabysitNeedsPerson)
		be.sg.noRetry = true

		be.step()

		b := be.babysit()
		if b.State != BabysitWatching {
			t.Fatalf("expected parked base-red PR to return to %q even with check retry disabled, got %q (wait: %q)", BabysitWatching, b.State, b.Wait)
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
		if !b.Rounds[0].RestUntil.IsZero() || !b.Rounds[0].RerunAt.IsZero() {
			t.Errorf("expected unparkBaseRed to run before restOver without mutating RestUntil/RerunAt, got rest=%v rerun=%v", b.Rounds[0].RestUntil, b.Rounds[0].RerunAt)
		}
		if len(be.sg.retries) != 0 {
			t.Errorf("expected 0 forge RetryChecks calls, got %v", be.sg.retries)
		}
	})

	t.Run("parkBabysitWaitsOnSharedRequest", func(t *testing.T) {
		// Reproduces WP-2832's incident PR #888: parked in needs_person via
		// parkBabysit with WaitsOn populated (e.g. sharedWaits / WP:R-712)
		// over a RoundBase-only round (audits 6107.2, 6145.1).
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := openPRWithBase(be, "main")
		be.start(pr)
		seedBaseChecks(t, be, pr, "47c9cb3", "ci / e2e shard 2 (push)")
		req := be.openRequest("Fix main e2e shard 2")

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
			N:         1,
			SHA:       pr.HeadSHA,
			Assessor:  true,
			Checks:    []string{"ci / e2e shard 2 (pull_request)"},
			Answer:    "Blocked by " + req.Ref + " on main.",
			Class:     RoundNothingPushed,
			WorkClass: RoundBase,
			Ledger:    []LedgerEntry{{ID: "ci / e2e shard 2 (pull_request)", Kind: "check", Class: RoundBase}},
		}}
		b.Round = 1
		b.RoundSHA = pr.HeadSHA
		raw, err := json.Marshal(b.Rounds)
		if err != nil {
			t.Fatal(err)
		}
		if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "round_sha": pr.HeadSHA, "rounds": string(raw)}); err != nil {
			t.Fatal(err)
		}
		be.s.parkBabysit(be.ctx, b, pr, "3 assessor rounds and still more to fix", "", []string{"ci / e2e shard 2 (pull_request)"}, false, nil, nil)
		be.s.Wait()

		if b = be.babysit(); b.State != BabysitNeedsPerson || len(b.Rounds[0].WaitsOn) == 0 {
			t.Fatalf("precondition failed: expected needs_person with WaitsOn, got state=%q waitsOn=%+v", b.State, b.Rounds[0].WaitsOn)
		}

		be.step()

		b = be.babysit()
		if b.State != BabysitWatching {
			t.Fatalf("expected RoundBase-only needs_person PR waiting on %s to release to %q, got %q (wait: %q)", req.Ref, BabysitWatching, b.State, b.Wait)
		}
		if b.Round != 1 || b.JobID != 0 {
			t.Errorf("expected 0 new rounds dispatched, got round=%d job=%d", b.Round, b.JobID)
		}
		if b.Rounds[0].Reply == "" {
			t.Errorf("expected synthetic release reply on unparked round")
		}
		if got := be.request(req.ID).State; got != RequestOpen {
			t.Errorf("expected shared request %s to stay %q, got %q", req.Ref, RequestOpen, got)
		}
		if len(be.sg.retries) != 0 {
			t.Errorf("expected 0 forge RetryChecks calls, got %v", be.sg.retries)
		}
	})

	t.Run("parkBabysitAssessorQuestionOnBaseOnlyRound", func(t *testing.T) {
		// A PR parked in needs_person via parkBabysit with asksPerson on a
		// RoundBase-only round is released and its park question withdrawn
		// (audit 6145.1).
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

		b := be.babysit()
		b.Rounds = []BabysitRound{{
			N:         1,
			SHA:       pr.HeadSHA,
			Assessor:  true,
			Checks:    []string{"ci / e2e shard 2 (pull_request)"},
			Question:  "main is broken on e2e shard 2; should this PR wait?",
			Because:   "fixing main is out of scope for this PR",
			Class:     RoundNothingPushed,
			WorkClass: RoundBase,
			Ledger:    []LedgerEntry{{ID: "ci / e2e shard 2 (pull_request)", Kind: "check", Class: RoundBase}},
		}}
		b.Round = 1
		b.RoundSHA = pr.HeadSHA
		raw, err := json.Marshal(b.Rounds)
		if err != nil {
			t.Fatal(err)
		}
		if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "round_sha": pr.HeadSHA, "rounds": string(raw)}); err != nil {
			t.Fatal(err)
		}
		be.s.parkBabysit(be.ctx, b, pr, closingWhy(&b.Rounds[0]), b.Rounds[0].Question, []string{"ci / e2e shard 2 (pull_request)"}, false, nil, nil)
		be.s.Wait()

		req := be.parkRequest(1)
		if req.State != RequestOpen {
			t.Fatalf("precondition failed: expected open park request, got %q", req.State)
		}

		be.step()

		b = be.babysit()
		if b.State != BabysitWatching {
			t.Fatalf("expected RoundBase-only needs_person question park to release to %q, got %q (wait: %q)", BabysitWatching, b.State, b.Wait)
		}
		if b.Round != 1 || b.JobID != 0 {
			t.Errorf("expected 0 new rounds dispatched, got round=%d job=%d", b.Round, b.JobID)
		}
		if got := be.request(req.ID).State; got != RequestWithdrawn {
			t.Errorf("expected park request to be %q, got %q", RequestWithdrawn, got)
		}
		if len(be.sg.retries) != 0 {
			t.Errorf("expected 0 forge RetryChecks calls, got %v", be.sg.retries)
		}
	})

	t.Run("restingElapsedRunsUnparkBeforeRestOver", func(t *testing.T) {
		// A resting RoundBase PR whose RestUntil has elapsed must be released
		// by unparkBaseRed BEFORE restOver runs, avoiding forge check retries
		// and avoiding restOver's synthetic reply + assessor round (audit 6145.1).
		be, _ := setupParked(t, BabysitRound{
			N:            1,
			Assessor:     true,
			Checks:       []string{"ci / e2e shard 2 (pull_request)"},
			Parked:       "3 assessor rounds and still more to fix",
			ParkedChecks: []string{"ci / e2e shard 2 (pull_request)"},
			Class:        RoundNothingPushed,
			WorkClass:    RoundBase,
			Ledger:       []LedgerEntry{{ID: "ci / e2e shard 2 (pull_request)", Kind: "check", Class: RoundBase}},
		}, BabysitResting, func(now time.Time, r *BabysitRound) {
			r.RestedAt = now.Add(-2 * time.Hour)
			r.RestUntil = now.Add(-time.Hour)
		})

		be.step()

		b := be.babysit()
		if b.State != BabysitWatching {
			t.Fatalf("expected elapsed resting base-red PR to return to %q, got %q (wait: %q)", BabysitWatching, b.State, b.Wait)
		}
		if b.Round != 1 || b.JobID != 0 {
			t.Errorf("expected 0 new rounds dispatched, got round=%d job=%d", b.Round, b.JobID)
		}
		if !strings.HasPrefix(b.Rounds[0].Reply, "Released from park:") {
			t.Errorf("expected unparkBaseRed reply (not restOver reply), got %q", b.Rounds[0].Reply)
		}
		if !b.Rounds[0].RerunAt.IsZero() {
			t.Errorf("expected restOver not to set RerunAt, got %v", b.Rounds[0].RerunAt)
		}
		if len(be.sg.retries) != 0 {
			t.Errorf("expected 0 forge RetryChecks calls, got %v", be.sg.retries)
		}
	})

	t.Run("priorSettledComment", func(t *testing.T) {
		be, _ := setupParked(t, BabysitRound{
			N:            1,
			Assessor:     true,
			Comments:     []string{"c1"},
			Checks:       []string{"ci / e2e shard 2 (pull_request)"},
			Parked:       "3 assessor rounds and still more to fix",
			ParkedChecks: []string{"ci / e2e shard 2 (pull_request)"},
			Class:        RoundNothingPushed,
			WorkClass:    RoundNew,
			Ledger: []LedgerEntry{
				{ID: "c1", Kind: "comment", Class: RoundNew},
				{ID: "ci / e2e shard 2 (pull_request)", Kind: "check", Class: RoundBase},
			},
		}, BabysitNeedsPerson)

		be.step()

		b := be.babysit()
		if b.State != BabysitWatching {
			t.Fatalf("expected parked base-red PR with settled prior comment to return to %q, got %q (wait: %q)", BabysitWatching, b.State, b.Wait)
		}
		if b.Rounds[0].Reply == "" {
			t.Errorf("expected park reply to be set when releasing base-red park")
		}
	})

	t.Run("baseMovedToPending", func(t *testing.T) {
		be, pr := setupParked(t, BabysitRound{
			N:            1,
			Assessor:     true,
			Checks:       []string{"ci / e2e shard 2 (pull_request)"},
			Parked:       "3 assessor rounds and still more to fix",
			ParkedChecks: []string{"ci / e2e shard 2 (pull_request)"},
			Class:        RoundNothingPushed,
			WorkClass:    RoundBase,
			Ledger:       []LedgerEntry{{ID: "ci / e2e shard 2 (pull_request)", Kind: "check", Class: RoundBase}},
		}, BabysitNeedsPerson)

		now := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE branch_activity SET head_sha = 'pendingtip1', before_sha = '47c9cb3', pushed_at = ? WHERE forge_id = ? AND repo = ? AND branch = 'main'`, now, pr.ForgeID, pr.Repo); err != nil {
			t.Fatal(err)
		}
		be.step()

		b := be.babysit()
		if b.State != BabysitWatching {
			t.Fatalf("expected RoundBase-parked PR to release after main moved to pending tip, got %q (wait: %q)", b.State, b.Wait)
		}
		if !strings.Contains(b.Wait, "CI is still pending") {
			t.Errorf("expected pending base tip wait after releasing onto unsettled tip, got %q", b.Wait)
		}
		if b.Rounds[0].Reply == "" {
			t.Errorf("expected park reply to be set when releasing park after main moved")
		}

		// A second step while 'pendingtip1' still has no settled CI must keep
		// holding instead of immediately dispatching an assessor round (audit 6145.2).
		be.step()
		b = be.babysit()
		if b.State != BabysitWatching || b.Round != 1 || b.JobID != 0 {
			t.Fatalf("expected PR to stay held while pendingtip1 CI is pending, got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
		}
		if len(be.sg.retries) != 0 {
			t.Errorf("expected 0 forge RetryChecks calls while base tip is pending, got %v", be.sg.retries)
		}

		// Once pendingtip1 settles green, the hold drops and the PR proceeds.
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_heads(forge_id, repo, sha, state, seen_at) VALUES (?, ?, 'pendingtip1', 'passed', ?)
			ON CONFLICT(forge_id, repo, sha) DO UPDATE SET state = 'passed'`, pr.ForgeID, pr.Repo, now); err != nil {
			t.Fatal(err)
		}
		be.step()
		if fr := parseFlakeRerun(be.babysit().flakeRerun); sameSHA(fr.SHA, pr.HeadSHA) {
			be.rerunFails()
		}
		if b = be.babysit(); b.Round != 2 || b.JobID == 0 || b.State != BabysitWorking {
			t.Fatalf("expected PR to dispatch after pendingtip1 settled green, got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
		}
	})

	t.Run("baseRecoveredToGreen", func(t *testing.T) {
		be, pr := setupParked(t, BabysitRound{
			N:            1,
			Assessor:     true,
			Checks:       []string{"ci / e2e shard 2 (pull_request)"},
			Parked:       "3 assessor rounds and still more to fix",
			ParkedChecks: []string{"ci / e2e shard 2 (pull_request)"},
			Class:        RoundNothingPushed,
			WorkClass:    RoundBase,
			Ledger:       []LedgerEntry{{ID: "ci / e2e shard 2 (pull_request)", Kind: "check", Class: RoundBase}},
		}, BabysitNeedsPerson)

		now := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE branch_activity SET head_sha = 'greentip1', pushed_at = ? WHERE forge_id = ? AND repo = ? AND branch = 'main'`, now, pr.ForgeID, pr.Repo); err != nil {
			t.Fatal(err)
		}
		id := seedCIHead(t, be, pr, "greentip1", "passed")
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_checks(head_id, name, state, updated_at) VALUES (?, 'ci / e2e shard 2 (push)', 'success', ?)`, id, now); err != nil {
			t.Fatal(err)
		}
		be.step()

		b := be.babysit()
		if b.State != BabysitWatching {
			t.Fatalf("expected RoundBase-parked PR to release after main turned green, got %q (wait: %q)", b.State, b.Wait)
		}
		if b.Rounds[0].Reply == "" {
			t.Errorf("expected park reply to be set when releasing park after main recovered")
		}
	})

	t.Run("nonBaseRestStaysParked", func(t *testing.T) {
		be, pr := setupParked(t, BabysitRound{
			N:            1,
			Assessor:     true,
			Checks:       []string{"ci / e2e shard 2 (pull_request)"},
			Parked:       "3 assessor rounds and still more to fix",
			ParkedChecks: []string{"ci / e2e shard 2 (pull_request)"},
			Class:        RoundNothingPushed,
			WorkClass:    RoundCIConflict,
			Ledger:       []LedgerEntry{{ID: "ci / e2e shard 2 (pull_request)", Kind: "check", Class: RoundCIConflict}},
		}, BabysitResting, func(now time.Time, r *BabysitRound) {
			r.RestedAt = now
			r.RestUntil = now.Add(24 * time.Hour)
		})

		// Advance main to green so only the PR's own non-base check fails.
		now := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE branch_activity SET head_sha = 'greentip2', pushed_at = ? WHERE forge_id = ? AND repo = ? AND branch = 'main'`, now, pr.ForgeID, pr.Repo); err != nil {
			t.Fatal(err)
		}
		be.step()

		b := be.babysit()
		if b.State != BabysitResting {
			t.Fatalf("expected non-base resting PR to stay in %q, got %q (wait: %q)", BabysitResting, b.State, b.Wait)
		}
		if b.Rounds[0].Reply != "" {
			t.Errorf("expected non-base resting PR not to get synthetic reply, got %q", b.Rounds[0].Reply)
		}
	})
}

// unparkBaseRed must never withdraw an explicit assessor question (asksPerson)
// or an unrelated request wait (WaitsOn) when the base later fails the same
// check job (audit 6122.1).
func TestUnparkBaseRedPreservesAssessorQuestionAndRequestWait(t *testing.T) {
	t.Run("asksPerson", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := openPRWithBase(be, "main")
		be.start(pr)
		be.sg.setChecks(pr.HeadSHA,
			CommitCheck{Name: "ci / backend (pull_request)", State: CheckFailed, URL: "https://ci.example.com/run/1"},
		)
		if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		b := be.babysit()
		b.Rounds = []BabysitRound{{
			N:        1,
			SHA:      pr.HeadSHA,
			Assessor: true,
			Checks:   []string{"ci / backend (pull_request)"},
			Question: "Should API return 400 or 404?",
			Because:  "Product decision",
		}}
		b.Round = 1
		b.RoundSHA = pr.HeadSHA
		raw, err := json.Marshal(b.Rounds)
		if err != nil {
			t.Fatal(err)
		}
		if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "round_sha": pr.HeadSHA, "rounds": string(raw)}); err != nil {
			t.Fatal(err)
		}
		be.s.parkBabysit(be.ctx, b, pr, "assessor asked a person", "Should API return 400 or 404?", []string{"ci / backend (pull_request)"}, false, nil, nil)
		be.s.Wait()

		req := be.parkRequest(1)
		if req.State != RequestOpen {
			t.Fatalf("precondition failed: expected open park question request, got %q", req.State)
		}

		// Base later breaks on the same check job.
		seedBaseChecks(t, be, pr, "47c9cb3", "ci / backend (push)")
		be.step()

		b = be.babysit()
		if b.State != BabysitNeedsPerson {
			t.Fatalf("expected PR with explicit assessor question to stay in %q, got %q (wait: %q)", BabysitNeedsPerson, b.State, b.Wait)
		}
		if b.Rounds[0].Reply != "" {
			t.Errorf("expected explicit assessor question not to receive synthetic reply, got %q", b.Rounds[0].Reply)
		}
		if got := be.request(req.ID).State; got != RequestOpen {
			t.Errorf("expected open park RequestQuestion to remain %q, got %q", RequestOpen, got)
		}
	})

	t.Run("waitsOnRequest", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := openPRWithBase(be, "main")
		be.start(pr)
		req := be.openRequest("Enable staging credentials")
		be.sg.setChecks(pr.HeadSHA,
			CommitCheck{Name: "ci / backend (pull_request)", State: CheckFailed, URL: "https://ci.example.com/run/1"},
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
			Checks:       []string{"ci / backend (pull_request)"},
			Parked:       "waiting on external request",
			ParkSHA:      pr.HeadSHA,
			ParkedChecks: []string{"ci / backend (pull_request)"},
			WaitsOn:      []ParkRequest{{ID: req.ID, Ref: req.Ref, Title: req.Title}},
		}}
		b.Round = 1
		b.RoundSHA = pr.HeadSHA
		raw, err := json.Marshal(b.Rounds)
		if err != nil {
			t.Fatal(err)
		}
		if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "round_sha": pr.HeadSHA, "rounds": string(raw)}); err != nil {
			t.Fatal(err)
		}
		be.s.setNeedsPerson(be.ctx, b, pr, parkWait+req.Ref+", asked already", "", "")

		seedBaseChecks(t, be, pr, "47c9cb3", "ci / backend (push)")
		be.step()

		b = be.babysit()
		if b.State != BabysitNeedsPerson {
			t.Fatalf("expected PR waiting on %s to stay in %q, got %q (wait: %q)", req.Ref, BabysitNeedsPerson, b.State, b.Wait)
		}
		if b.Rounds[0].Reply != "" {
			t.Errorf("expected PR waiting on request not to receive synthetic reply, got %q", b.Rounds[0].Reply)
		}
	})

	t.Run("asksPersonMixedRoundWithBaseRedCheck", func(t *testing.T) {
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

		b := be.babysit()
		b.Rounds = []BabysitRound{{
			N:        1,
			SHA:      pr.HeadSHA,
			Assessor: true,
			Comments: []string{"c1"},
			Checks:   []string{"ci / e2e shard 2 (pull_request)"},
			Question: "Should we keep the legacy endpoint after c1?",
			Because:  "Product decision",
			Ledger: []LedgerEntry{
				{ID: "c1", Kind: "comment", Class: RoundNew},
				{ID: "ci / e2e shard 2 (pull_request)", Kind: "check", Class: RoundBase},
			},
		}}
		b.Round = 1
		b.RoundSHA = pr.HeadSHA
		raw, err := json.Marshal(b.Rounds)
		if err != nil {
			t.Fatal(err)
		}
		if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "round_sha": pr.HeadSHA, "rounds": string(raw)}); err != nil {
			t.Fatal(err)
		}
		be.s.parkBabysit(be.ctx, b, pr, "assessor asked a person", b.Rounds[0].Question, []string{"ci / e2e shard 2 (pull_request)"}, false, []string{"c1"}, nil)
		be.s.Wait()

		req := be.parkRequest(1)
		if req.State != RequestOpen {
			t.Fatalf("precondition failed: expected open park question request, got %q", req.State)
		}

		be.step()

		b = be.babysit()
		if b.State != BabysitNeedsPerson {
			t.Fatalf("expected mixed-round explicit assessor question to stay in %q, got %q (wait: %q)", BabysitNeedsPerson, b.State, b.Wait)
		}
		if got := be.request(req.ID).State; got != RequestOpen {
			t.Errorf("expected open park request to stay %q, got %q", RequestOpen, got)
		}
	})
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

// waitForBaseRed leaves the merge line and returns a WipAuto ready front PR
// to draft so PRs behind it are not blocked by queueHolder/lineAhead
// (audits 6107.4, 6122.3).
func TestWaitForBaseRedLeavesMergeQueue(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := openPRWithBase(be, "main")
	be.start(pr)

	pr8Forge := bsPR
	pr8Forge.Number = 8
	pr8Forge.Title = "Second PR"
	pr8Forge.HeadRef = "second-pr"
	pr8Forge.HeadSHA = "8888888bbbb"
	pr8Forge.BaseRef = "main"
	be.pullHook("opened", pr8Forge)
	be.s.Wait()
	be.drain()
	pr8 := be.pr(8)
	be.start(pr8)

	seedBaseChecks(t, be, pr, "47c9cb3", "ci / e2e shard 2 (push)")

	now := be.clockNow().UnixMilli()
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET wip_auto = 1, state = 'open', armed_at = ?, queued_at = ?, ready_at = ? WHERE id = ?`, now, now, now, pr.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET armed_at = ? WHERE id = ?`, now-1000, pr8.ID); err != nil {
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

	pr7 := be.pr(7)
	if got := pr7.QueuedAt; got != nil {
		t.Fatalf("expected base-red hold to leave merge queue (queued_at=nil), got %v", got)
	}
	if pr7.State != "draft" || pr7.ReadyAt != nil || queueHolder(pr7) {
		t.Fatalf("expected WipAuto front PR to return to draft, got state=%q ready_at=%v queueHolder=%v", pr7.State, pr7.ReadyAt, queueHolder(pr7))
	}
	ahead, err := be.s.lineAhead(be.ctx, be.pr(8))
	if err != nil {
		t.Fatal(err)
	}
	if ahead != 0 {
		t.Fatalf("expected PR #8 lineAhead=0 once held WipAuto front gave way, got %d", ahead)
	}
	b := be.babysit()
	if b.State != BabysitWatching || !strings.Contains(b.Wait, "waiting for failing base check") {
		t.Fatalf("expected watching base-red wait, got state=%q wait=%q", b.State, b.Wait)
	}
}

// waitForBaseRed keeps holding across a newly pushed base tip whose CI has not
// settled yet (even for check names containing " and " or ", ", using
// structured persisted job names rather than prose parsing), releases once the
// new tip settles green or a non-base check fails, and protects fresh PRs via
// branch_activity.before_sha (audits 6107.5, 6122.4, 6145.2).
func TestWaitForBaseRedPendingBaseTipAndSpecialCheckNames(t *testing.T) {
	t.Run("holdsUntilNewTipSettlesWithSpecialCheckNames", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := openPRWithBase(be, "main")
		be.start(pr)
		seedBaseChecks(t, be, pr, "47c9cb3",
			"ci / build and test (push)",
			"ci / test (ubuntu, go1.24) (push)",
		)

		be.sg.setChecks(pr.HeadSHA,
			CommitCheck{Name: "ci / build and test (pull_request)", State: CheckFailed, URL: "https://ci.example.com/run/1"},
			CommitCheck{Name: "ci / test (ubuntu, go1.24) (pull_request)", State: CheckFailed, URL: "https://ci.example.com/run/2"},
		)
		if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.step()

		b := be.babysit()
		if b.State != BabysitWatching || b.Round != 0 || b.JobID != 0 || !strings.Contains(b.Wait, "waiting for failing base check") {
			t.Fatalf("expected live base-red hold for check names containing ' and ' / ', ', got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
		}

		// Base moves to a new SHA whose CI has not settled yet (no ci_heads row).
		// Hold must stay active with no flake rerun or round dispatched.
		now := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE branch_activity SET head_sha = 'newtip1', pushed_at = ? WHERE forge_id = ? AND repo = ? AND branch = 'main'`, now, pr.ForgeID, pr.Repo); err != nil {
			t.Fatal(err)
		}
		be.step()
		b = be.babysit()
		if b.State != BabysitWatching || b.Round != 0 || b.JobID != 0 || !strings.Contains(b.Wait, "CI is still pending") {
			t.Fatalf("expected hold to persist while newtip1 CI is pending, got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
		}
		if fr := parseFlakeRerun(b.flakeRerun); fr.SHA != "" {
			t.Errorf("expected no flake rerun while newtip1 CI is pending, got %+v", fr)
		}

		// Once newtip1 settles green, the hold drops and round 1 dispatches.
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_heads(forge_id, repo, sha, state, seen_at) VALUES (?, ?, 'newtip1', 'passed', ?)
			ON CONFLICT(forge_id, repo, sha) DO UPDATE SET state = 'passed'`, pr.ForgeID, pr.Repo, now); err != nil {
			t.Fatal(err)
		}
		be.step()
		if fr := parseFlakeRerun(be.babysit().flakeRerun); sameSHA(fr.SHA, pr.HeadSHA) {
			be.rerunFails()
		}
		if b = be.babysit(); b.Round != 1 || b.JobID == 0 || b.State != BabysitWorking {
			t.Fatalf("expected hold to release and dispatch round 1 once newtip1 settled green, got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
		}
	})

	t.Run("nonBaseFailureReleasesPendingBaseHold", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := openPRWithBase(be, "main")
		be.start(pr)
		seedBaseChecks(t, be, pr, "47c9cb3", "ci / build and test (push)")

		be.sg.setChecks(pr.HeadSHA,
			CommitCheck{Name: "ci / build and test (pull_request)", State: CheckFailed, URL: "https://ci.example.com/run/1"},
		)
		if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.step()

		now := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE branch_activity SET head_sha = 'newtip2', pushed_at = ? WHERE forge_id = ? AND repo = ? AND branch = 'main'`, now, pr.ForgeID, pr.Repo); err != nil {
			t.Fatal(err)
		}
		// PR now also fails a non-base check while newtip2 is still pending.
		be.sg.setChecks(pr.HeadSHA,
			CommitCheck{Name: "ci / build and test (pull_request)", State: CheckFailed, URL: "https://ci.example.com/run/1"},
			CommitCheck{Name: "ci / lint (pull_request)", State: CheckFailed, URL: "https://ci.example.com/run/2"},
		)
		if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.step()
		if fr := parseFlakeRerun(be.babysit().flakeRerun); sameSHA(fr.SHA, pr.HeadSHA) {
			be.rerunFails()
		}
		if b := be.babysit(); b.Round != 1 || b.JobID == 0 || b.State != BabysitWorking {
			t.Fatalf("expected non-base failure to release pending hold and dispatch round 1, got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
		}
	})

	t.Run("freshPRHeldViaBeforeSHAAndLedgerStaysRoundBase", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := openPRWithBase(be, "main")
		be.start(pr)
		seedBaseChecks(t, be, pr, "47c9cb3", "ci / e2e shard 2 (push)")

		// Advance main to an unsettled tip whose before_sha is the red commit.
		now := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE branch_activity SET head_sha = 'pendingtip3', before_sha = '47c9cb3', pushed_at = ? WHERE forge_id = ? AND repo = ? AND branch = 'main'`, now, pr.ForgeID, pr.Repo); err != nil {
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

		b := be.babysit()
		if b.State != BabysitWatching || b.Round != 0 || b.JobID != 0 || !strings.Contains(b.Wait, "CI is still pending") {
			t.Fatalf("expected fresh PR arriving during pending base tip to wait, got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
		}

		// Verify classifyLiveRound also keeps the check classified as RoundBase
		// while pendingtip3 is unsettled.
		round := BabysitRound{N: 1, SHA: pr.HeadSHA, At: be.clockNow()}
		be.s.classifyLiveRound(be.ctx, b, be.pr(7), &PRTodo{Checks: []CheckLog{{Name: "ci / e2e shard 2 (pull_request)", Text: "FAIL"}}}, &round)
		if round.WorkClass != RoundBase || len(round.Ledger) != 1 || round.Ledger[0].Class != RoundBase {
			t.Fatalf("expected classifyLiveRound during pending base tip to classify as RoundBase, got workClass=%q ledger=%+v", round.WorkClass, round.Ledger)
		}
	})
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

// Re-running CI on a broken base tip whose before_sha was green must preserve
// pending base-red holds in both waitForBaseRed and unparkBaseRed, and partial
// failures on a newly pushed unsettled base tip must keep carrying still-pending
// prior base-red jobs in both waitForBaseRed and classifyLiveRound (audit 6160.1).
func TestBaseRedRerunOnBrokenTipAndPartialPendingFailures(t *testing.T) {
	seedGreenThenRedBase := func(t *testing.T, be *bsEnv, pr *PullRequest, greenTip, redTip string, failingChecks ...string) {
		t.Helper()
		now := be.clockNow().UnixMilli()
		greenID := seedCIHead(t, be, pr, greenTip, "passed")
		if _, err := be.s.db.W.ExecContext(be.ctx, `DELETE FROM ci_checks WHERE head_id = ?`, greenID); err != nil {
			t.Fatal(err)
		}
		for _, n := range failingChecks {
			if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_checks(head_id, name, state, updated_at) VALUES (?, ?, 'success', ?)`, greenID, n, now); err != nil {
				t.Fatal(err)
			}
		}
		seedBaseChecks(t, be, pr, redTip, failingChecks...)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE branch_activity SET before_sha = ? WHERE forge_id = ? AND repo = ? AND branch = ?`, greenTip, pr.ForgeID, pr.Repo, pr.BaseRef); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("waitForBaseRedHoldsDuringRerunOnBrokenTip", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := openPRWithBase(be, "main")
		be.start(pr)
		seedGreenThenRedBase(t, be, pr, "greentip0", "47c9cb3", "ci / e2e shard 2 (push)")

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

		// Simulate CI re-run on the broken base tip while before_sha ('greentip0') was green.
		be.sg.setChecks("47c9cb3",
			CommitCheck{Name: "ci / e2e shard 2 (push)", State: CheckPending},
		)
		if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, "47c9cb3"); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.step()

		b := be.babysit()
		if b.State != BabysitWatching || b.Round != 0 || b.JobID != 0 || !strings.Contains(b.Wait, "CI is still pending") {
			t.Fatalf("expected base-red hold to stay active while broken tip re-run is pending, got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
		}
		if fr := parseFlakeRerun(b.flakeRerun); fr.SHA != "" {
			t.Errorf("expected no flake rerun during broken base tip re-run, got %+v", fr)
		}

		// Once the re-run passes, the hold releases and round 1 dispatches.
		be.sg.setChecks("47c9cb3",
			CommitCheck{Name: "ci / e2e shard 2 (push)", State: CheckSuccess},
		)
		if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, "47c9cb3"); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.step()
		if fr := parseFlakeRerun(be.babysit().flakeRerun); sameSHA(fr.SHA, pr.HeadSHA) {
			be.rerunFails()
		}
		if b = be.babysit(); b.Round != 1 || b.JobID == 0 || b.State != BabysitWorking {
			t.Fatalf("expected PR to dispatch once broken base tip re-run passed, got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
		}
	})

	t.Run("unparkBaseRedHoldsDuringRerunOnBrokenTip", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := openPRWithBase(be, "main")
		be.start(pr)
		seedGreenThenRedBase(t, be, pr, "greentip0", "47c9cb3", "ci / e2e shard 2 (push)")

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
		raw, err := json.Marshal(b.Rounds)
		if err != nil {
			t.Fatal(err)
		}
		if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "round_sha": pr.HeadSHA, "rounds": string(raw)}); err != nil {
			t.Fatal(err)
		}
		be.s.setNeedsPerson(be.ctx, b, pr, parkWait+"what should happen?", "", "")

		// CI is re-run on the broken base tip before any waitForBaseRed sweep ran.
		be.sg.setChecks("47c9cb3",
			CommitCheck{Name: "ci / e2e shard 2 (push)", State: CheckPending},
		)
		if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, "47c9cb3"); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		be.step()
		b = be.babysit()
		if b.State != BabysitWatching || !strings.Contains(b.Wait, "CI is still pending") {
			t.Fatalf("expected unparkBaseRed to release into pending base-red hold, got state=%q wait=%q", b.State, b.Wait)
		}

		// Subsequent step while re-run is still pending must keep holding.
		be.step()
		b = be.babysit()
		if b.State != BabysitWatching || b.Round != 1 || b.JobID != 0 || !strings.Contains(b.Wait, "CI is still pending") {
			t.Fatalf("expected PR to stay held while broken base tip re-run is still pending, got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
		}
	})

	t.Run("partialPendingBaseFailureKeepsCarriedJobsInHoldAndLedger", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := openPRWithBase(be, "main")
		be.start(pr)
		seedBaseChecks(t, be, pr, "47c9cb3", "ci / e2e shard 2 (push)")

		// Advance main to a new tip where fast check 'lint' already failed while
		// slower 'e2e shard 2' is still pending.
		now := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE branch_activity SET head_sha = 'pendingtip4', before_sha = '47c9cb3', pushed_at = ? WHERE forge_id = ? AND repo = ? AND branch = 'main'`, now, pr.ForgeID, pr.Repo); err != nil {
			t.Fatal(err)
		}
		be.sg.setChecks("pendingtip4",
			CommitCheck{Name: "ci / lint (push)", State: CheckFailed},
			CommitCheck{Name: "ci / e2e shard 2 (push)", State: CheckPending},
		)
		if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, "pendingtip4"); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		// PR fails both the fast new failure and the slower carried failure.
		be.sg.setChecks(pr.HeadSHA,
			CommitCheck{Name: "ci / lint (pull_request)", State: CheckFailed, URL: "https://ci.example.com/run/1"},
			CommitCheck{Name: "ci / e2e shard 2 (pull_request)", State: CheckFailed, URL: "https://ci.example.com/run/2"},
		)
		if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.step()

		b := be.babysit()
		if b.State != BabysitWatching || b.Round != 0 || b.JobID != 0 || !strings.Contains(b.Wait, "CI is still pending") {
			t.Fatalf("expected hold covering union of live partial failure and carried base-red job, got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
		}

		// Ledger must also classify the carried e2e job as RoundBase, not RoundCIConflict.
		round := BabysitRound{N: 1, SHA: pr.HeadSHA, At: be.clockNow()}
		be.s.classifyLiveRound(be.ctx, b, be.pr(7), &PRTodo{Checks: []CheckLog{
			{Name: "ci / lint (pull_request)", Text: "FAIL"},
			{Name: "ci / e2e shard 2 (pull_request)", Text: "FAIL"},
		}}, &round)
		if round.WorkClass != RoundBase || len(round.Ledger) != 2 || round.Ledger[0].Class != RoundBase || round.Ledger[1].Class != RoundBase {
			t.Fatalf("expected both live and carried base-red jobs to classify as RoundBase, got workClass=%q ledger=%+v", round.WorkClass, round.Ledger)
		}

		// Once e2e shard 2 itself passes on pendingtip4 (even while another job
		// stays pending), e2e shard 2 is no longer treated as base-red.
		be.sg.setChecks("pendingtip4",
			CommitCheck{Name: "ci / lint (push)", State: CheckFailed},
			CommitCheck{Name: "ci / e2e shard 2 (push)", State: CheckSuccess},
			CommitCheck{Name: "ci / backend (push)", State: CheckPending},
		)
		if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, "pendingtip4"); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.step()
		if fr := parseFlakeRerun(be.babysit().flakeRerun); sameSHA(fr.SHA, pr.HeadSHA) {
			be.rerunFails()
		}
		if b = be.babysit(); b.Round != 1 || b.JobID == 0 || b.State != BabysitWorking {
			t.Fatalf("expected hold to release once carried job passed on pendingtip4, got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
		}
	})
}

// Integrated behavior between base-red holds (PR #902 / WP-2832) and
// syncBranchBeforeRerun (PR #903): while base is red or pending, neither
// waitForBaseRed nor unparkBaseRed (even on elapsed rest before restOver)
// triggers UpdateBranch; once base settles green ahead of the PR, releasing
// the hold or park syncs the recovered base cleanly with 0 LLM rounds (even
// with existing check streaks or an unparked round reply) and routes conflicts
// into a conflict-resolution round.
func TestBaseRedSyncsRecoveredBaseBeforeRerun(t *testing.T) {
	t.Run("waitForBaseRedNoSyncWhileRedOrPendingThenSyncsOnRecoveryWithStreak", func(t *testing.T) {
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

		// Simulate prior streak so rerunForFlake alone would skip syncing.
		b := be.babysit()
		if err := be.s.setBabysit(be.ctx, b, map[string]any{"streaks": `{"ci / e2e shard 2 (pull_request)":2}`}); err != nil {
			t.Fatal(err)
		}
		be.sg.behind = map[string]bool{pr.HeadSHA: true}

		// While main is red, waitForBaseRed holds without calling UpdateBranch.
		be.step()
		b = be.babysit()
		if b.State != BabysitWatching || !strings.HasPrefix(b.Wait, baseRedWaitPrefix) {
			t.Fatalf("expected base-red wait while main is red, got state=%q wait=%q", b.State, b.Wait)
		}
		if be.sg.updated() != 0 || len(be.retries()) != 0 || b.Round != 0 || b.JobID != 0 {
			t.Fatalf("expected 0 updates/retries/rounds while main is red, updates=%d retries=%v round=%d job=%d", be.sg.updated(), be.retries(), b.Round, b.JobID)
		}

		// While a new main tip is still pending, hold continues with 0 updates.
		now := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE branch_activity SET head_sha = 'pendingtip_sync1', before_sha = '47c9cb3', pushed_at = ? WHERE forge_id = ? AND repo = ? AND branch = 'main'`, now, pr.ForgeID, pr.Repo); err != nil {
			t.Fatal(err)
		}
		be.step()
		b = be.babysit()
		if b.State != BabysitWatching || !strings.Contains(b.Wait, "CI is still pending") {
			t.Fatalf("expected pending base-red wait, got state=%q wait=%q", b.State, b.Wait)
		}
		if be.sg.updated() != 0 || len(be.retries()) != 0 || b.Round != 0 || b.JobID != 0 {
			t.Fatalf("expected 0 updates/retries/rounds while main is pending, updates=%d retries=%v round=%d job=%d", be.sg.updated(), be.retries(), b.Round, b.JobID)
		}

		// Once main settles green, releasing the hold merges main cleanly with 0 LLM rounds.
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_heads(forge_id, repo, sha, state, seen_at) VALUES (?, ?, 'pendingtip_sync1', 'passed', ?)
			ON CONFLICT(forge_id, repo, sha) DO UPDATE SET state = 'passed'`, pr.ForgeID, pr.Repo, now); err != nil {
			t.Fatal(err)
		}
		be.step()
		b = be.babysit()
		if be.sg.updated() != 1 {
			t.Fatalf("expected 1 UpdateBranch after base recovered green, got %d (state=%q wait=%q)", be.sg.updated(), b.State, b.Wait)
		}
		if len(be.retries()) != 0 {
			t.Fatalf("expected 0 RetryChecks after base sync, got %v", be.retries())
		}
		if b.State != BabysitWatching || !strings.Contains(b.Wait, "after merging main into it") {
			t.Fatalf("expected watching wait after merging main, got state=%q wait=%q", b.State, b.Wait)
		}
		if b.Round != 0 || b.JobID != 0 {
			t.Fatalf("expected 0 LLM rounds after clean base sync, got round=%d job=%d", b.Round, b.JobID)
		}

		// A follow-up sweep while the async UpdateBranch is still settling must
		// stay watching without duplicate updates or dispatching an LLM round.
		be.step()
		b = be.babysit()
		if be.sg.updated() != 1 || b.Round != 0 || b.JobID != 0 || b.State != BabysitWatching {
			t.Fatalf("expected pending UpdateBranch wait on follow-up sweep, updates=%d state=%q round=%d job=%d wait=%q", be.sg.updated(), b.State, b.Round, b.JobID, b.Wait)
		}
	})

	t.Run("waitForBaseRedConflictOnRecoveryLaunchesConflictRound", func(t *testing.T) {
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
		be.sg.behind = map[string]bool{pr.HeadSHA: true}
		be.step()
		if be.sg.updated() != 0 {
			t.Fatalf("expected 0 updates while main is red, got %d", be.sg.updated())
		}

		now := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE branch_activity SET head_sha = 'greentip_conflict', pushed_at = ? WHERE forge_id = ? AND repo = ? AND branch = 'main'`, now, pr.ForgeID, pr.Repo); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_heads(forge_id, repo, sha, state, seen_at) VALUES (?, ?, 'greentip_conflict', 'passed', ?)`, pr.ForgeID, pr.Repo, now); err != nil {
			t.Fatal(err)
		}
		be.sg.setChecks("greentip_conflict", CommitCheck{Name: "ci / e2e shard 2 (push)", State: CheckSuccess})
		be.sg.updateErr = &forgeAPIError{method: "POST", path: "/repos/me/app/pulls/7/update", status: 409, body: "merge conflict"}
		be.step()

		b := be.babysit()
		if be.sg.updated() != 1 {
			t.Fatalf("expected 1 UpdateBranch attempt on recovery, got %d", be.sg.updated())
		}
		if len(be.retries()) != 0 {
			t.Fatalf("expected 0 RetryChecks on conflict, got %v", be.retries())
		}
		if b.Round != 1 || b.JobID == 0 || b.State != BabysitWorking {
			t.Fatalf("expected conflict-resolution round after 409 on base recovery, got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
		}
	})

	t.Run("unparkBaseRedNoSyncWhileRedOrPending", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			pendingTip  string
			elapsedRest bool
		}{
			{name: "elapsedRestWhileBaseRed", elapsedRest: true},
			{name: "parkedWhileBasePending", pendingTip: "pendingtip_unpark"},
		} {
			t.Run(tc.name, func(t *testing.T) {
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

				round := BabysitRound{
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
				}
				if tc.elapsedRest {
					round.RestedAt = be.clockNow().Add(-2 * time.Hour)
					round.RestUntil = be.clockNow().Add(-time.Hour)
				}
				b := be.babysit()
				b.Rounds = []BabysitRound{round}
				b.Round = 1
				b.RoundSHA = pr.HeadSHA
				raw, err := json.Marshal(b.Rounds)
				if err != nil {
					t.Fatal(err)
				}
				if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "round_sha": pr.HeadSHA, "rounds": string(raw)}); err != nil {
					t.Fatal(err)
				}
				if tc.elapsedRest {
					be.s.setState(be.ctx, b, pr, BabysitResting, restWaitText(&b.Rounds[0]))
				} else {
					be.s.setNeedsPerson(be.ctx, b, pr, parkWait+"what should happen?", "", "")
				}

				if tc.pendingTip != "" {
					now := be.clockNow().UnixMilli()
					if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE branch_activity SET head_sha = ?, before_sha = '47c9cb3', pushed_at = ? WHERE forge_id = ? AND repo = ? AND branch = 'main'`, tc.pendingTip, now, pr.ForgeID, pr.Repo); err != nil {
						t.Fatal(err)
					}
				}
				be.sg.behind = map[string]bool{pr.HeadSHA: true}

				be.step()

				b = be.babysit()
				if b.State != BabysitWatching || !strings.HasPrefix(b.Wait, baseRedWaitPrefix) {
					t.Fatalf("expected unparkBaseRed to hold in base-red watching, got state=%q wait=%q", b.State, b.Wait)
				}
				if be.sg.updated() != 0 || len(be.retries()) != 0 || b.Round != 1 || b.JobID != 0 {
					t.Fatalf("expected 0 UpdateBranch/retries/new rounds while base is red/pending, updates=%d retries=%v round=%d job=%d", be.sg.updated(), be.retries(), b.Round, b.JobID)
				}
			})
		}
	})

	t.Run("unparkBaseRedSyncsRecoveredGreenBaseWithZeroNewRounds", func(t *testing.T) {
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
		raw, err := json.Marshal(b.Rounds)
		if err != nil {
			t.Fatal(err)
		}
		if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "round_sha": pr.HeadSHA, "rounds": string(raw), "streaks": `{"ci / e2e shard 2 (pull_request)":2}`}); err != nil {
			t.Fatal(err)
		}
		be.s.setNeedsPerson(be.ctx, b, pr, parkWait+"what should happen?", "", "")

		// Main has already moved ahead to a settled green tip.
		now := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE branch_activity SET head_sha = 'greentip_unpark', pushed_at = ? WHERE forge_id = ? AND repo = ? AND branch = 'main'`, now, pr.ForgeID, pr.Repo); err != nil {
			t.Fatal(err)
		}
		id := seedCIHead(t, be, pr, "greentip_unpark", "passed")
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_checks(head_id, name, state, updated_at) VALUES (?, 'ci / e2e shard 2 (push)', 'success', ?)`, id, now); err != nil {
			t.Fatal(err)
		}
		be.sg.behind = map[string]bool{pr.HeadSHA: true}

		be.step()

		b = be.babysit()
		if be.sg.updated() != 1 {
			t.Fatalf("expected unparkBaseRed on settled green base to call UpdateBranch once, got %d (state=%q wait=%q)", be.sg.updated(), b.State, b.Wait)
		}
		if len(be.retries()) != 0 {
			t.Fatalf("expected 0 RetryChecks after base sync, got %v", be.retries())
		}
		if b.State != BabysitWatching || !strings.Contains(b.Wait, "after merging main into it") {
			t.Fatalf("expected watching wait after merging main, got state=%q wait=%q", b.State, b.Wait)
		}
		if b.Rounds[0].Reply == "" {
			t.Errorf("expected unparkBaseRed to persist Reply before syncing")
		}
		if b.Round != 1 || b.JobID != 0 {
			t.Fatalf("expected 0 new LLM rounds after unparkBaseRed synced green base, got round=%d job=%d", b.Round, b.JobID)
		}

		// Follow-up sweep while UpdateBranch is still settling (now with
		// r.Reply != "") must NOT launch an unnecessary Assessor round.
		be.step()
		b = be.babysit()
		if be.sg.updated() != 1 || b.Round != 1 || b.JobID != 0 || b.State != BabysitWatching {
			t.Fatalf("expected follow-up sweep after unpark sync to stay watching with 0 new rounds, updates=%d state=%q round=%d job=%d wait=%q", be.sg.updated(), b.State, b.Round, b.JobID, b.Wait)
		}
	})
}

// Regression test for c12244: when a base tip's aggregate state is still
// CIPending (one job failed while another workflow runs) and the failed job is
// re-run while the other workflow stays pending, syncBaseBranchRedTx must
// preserve the failed job so the PR stays in its base-red hold.
func TestBaseRedPendingRerunPreservesFailedJob(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := openPRWithBase(be, "main")
	be.start(pr)

	now := be.clockNow().UnixMilli()
	// Previous base commit was green.
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_heads(forge_id, repo, sha, state, seen_at) VALUES (?, ?, 'greenprev', 'passed', ?)`, pr.ForgeID, pr.Repo, now); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO branch_activity(forge_id, repo, branch, head_sha, before_sha, pushed_at) VALUES (?, ?, 'main', 'pendingfailtip', 'greenprev', ?)
		ON CONFLICT(forge_id, repo, branch) DO UPDATE SET head_sha = excluded.head_sha, before_sha = excluded.before_sha`, pr.ForgeID, pr.Repo, now); err != nil {
		t.Fatal(err)
	}

	// Step 1: current tip reports e2e failed and backend pending (aggregate CIPending).
	be.sg.setChecks("pendingfailtip",
		CommitCheck{Name: "ci / e2e shard 2 (push)", State: CheckFailed},
		CommitCheck{Name: "ci / backend (push)", State: CheckPending},
	)
	if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, "pendingfailtip"); err != nil {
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
	b := be.babysit()
	if b.State != BabysitWatching || !strings.HasPrefix(b.Wait, baseRedWaitPrefix) || b.Round != 0 {
		t.Fatalf("expected PR to enter base-red hold while tip has failed+pending jobs, got state=%q round=%d wait=%q", b.State, b.Round, b.Wait)
	}

	// Step 2: e2e is re-run while backend stays pending (aggregate stays CIPending).
	be.sg.setChecks("pendingfailtip",
		CommitCheck{Name: "ci / e2e shard 2 (push)", State: CheckPending},
		CommitCheck{Name: "ci / backend (push)", State: CheckPending},
	)
	if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, "pendingfailtip"); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()

	be.step()
	b = be.babysit()
	if b.State != BabysitWatching || !strings.HasPrefix(b.Wait, baseRedWaitPrefix) || b.Round != 0 || b.JobID != 0 {
		t.Fatalf("expected PR to stay in base-red hold after failed job rerun during pending tip, got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
	}
	if len(be.retries()) != 0 {
		t.Fatalf("expected 0 RetryChecks while rerun is pending on base, got %v", be.retries())
	}
}

// Regression test for c12245: when base commit A fails X and Y, commit B
// reports X passed while Y is still pending, and commit C arrives pending with
// before_sha=B, X must NOT be resurrected from A's memory on C while Y stays
// carried.
func TestBaseRedPassedJobOnPreviousPendingTipNotResurrected(t *testing.T) {
	for _, refreshB := range []bool{true, false} {
		name := "viaRefreshHead"
		if !refreshB {
			name = "directDBChecks"
		}
		t.Run(name, func(t *testing.T) {
			be := newBabysitEnv(t)
			be.runnerOnline()
			pr := openPRWithBase(be, "main")
			be.start(pr)

			now := be.clockNow().UnixMilli()
			// Commit A settled failed on e2e and lint.
			if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO branch_activity(forge_id, repo, branch, head_sha, pushed_at) VALUES (?, ?, 'main', 'commitA', ?)
				ON CONFLICT(forge_id, repo, branch) DO UPDATE SET head_sha = excluded.head_sha`, pr.ForgeID, pr.Repo, now); err != nil {
				t.Fatal(err)
			}
			be.sg.setChecks("commitA",
				CommitCheck{Name: "ci / e2e shard 2 (push)", State: CheckFailed},
				CommitCheck{Name: "ci / lint (push)", State: CheckFailed},
			)
			if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, "commitA"); err != nil {
				t.Fatal(err)
			}
			be.s.Wait()

			// Commit B arrives with e2e passed and lint pending.
			if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE branch_activity SET head_sha = 'commitB', before_sha = 'commitA', pushed_at = ? WHERE forge_id = ? AND repo = ? AND branch = 'main'`, now, pr.ForgeID, pr.Repo); err != nil {
				t.Fatal(err)
			}
			if refreshB {
				be.sg.setChecks("commitB",
					CommitCheck{Name: "ci / e2e shard 2 (push)", State: CheckSuccess},
					CommitCheck{Name: "ci / lint (push)", State: CheckPending},
				)
				if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, "commitB"); err != nil {
					t.Fatal(err)
				}
				be.s.Wait()
			} else {
				id := seedCIHead(t, be, pr, "commitB", "pending")
				if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_checks(head_id, name, state, updated_at) VALUES (?, 'ci / e2e shard 2 (push)', 'success', ?), (?, 'ci / lint (push)', 'pending', ?)`, id, now, id, now); err != nil {
					t.Fatal(err)
				}
			}

			// Commit C arrives pending before B settles (before_sha = commitB).
			if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE branch_activity SET head_sha = 'commitC', before_sha = 'commitB', pushed_at = ? WHERE forge_id = ? AND repo = ? AND branch = 'main'`, now, pr.ForgeID, pr.Repo); err != nil {
				t.Fatal(err)
			}

			_, _, red, pending, err := be.s.effectiveBaseRed(be.ctx, pr, false)
			if err != nil {
				t.Fatal(err)
			}
			if !pending {
				t.Fatalf("expected commitC to be pending")
			}
			if red["ci / e2e shard 2"] {
				t.Fatalf("e2e passed on commitB and must not be resurrected on commitC: red=%v", red)
			}
			if !red["ci / lint"] {
				t.Fatalf("lint never passed on commitB and must remain carried on commitC: red=%v", red)
			}

			// A PR failing only e2e must NOT be held as base-red on commitC.
			be.sg.setChecks(pr.HeadSHA,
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
			if b := be.babysit(); b.Round != 1 || b.JobID == 0 || b.State != BabysitWorking {
				t.Fatalf("expected PR failing recovered e2e job to dispatch on commitC, got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
			}
		})
	}
}

// Regression test for audit 6822.1: releasing a base-red hold or RoundBase
// park because the failing job passed on a still-pending fixing base tip must
// merge the base fix into a behind PR rather than running on the stale head.
func TestBaseRedReleaseOnPendingTipMergesTheFix(t *testing.T) {
	t.Run("waitForBaseRed", func(t *testing.T) {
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
		if err := be.s.setBabysit(be.ctx, be.babysit(), map[string]any{"streaks": `{"ci / e2e shard 2 (pull_request)":2}`}); err != nil {
			t.Fatal(err)
		}
		be.sg.behind = map[string]bool{pr.HeadSHA: true}

		be.step()
		if b := be.babysit(); b.State != BabysitWatching || !strings.HasPrefix(b.Wait, baseRedWaitPrefix) {
			t.Fatalf("expected initial base-red hold, got state=%q wait=%q", b.State, b.Wait)
		}

		now := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE branch_activity SET head_sha = 'fixpending1', before_sha = '47c9cb3', pushed_at = ? WHERE forge_id = ? AND repo = ? AND branch = 'main'`, now, pr.ForgeID, pr.Repo); err != nil {
			t.Fatal(err)
		}
		be.sg.setChecks("fixpending1",
			CommitCheck{Name: "ci / e2e shard 2 (push)", State: CheckSuccess},
			CommitCheck{Name: "ci / backend (push)", State: CheckPending},
		)
		if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, "fixpending1"); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		be.step()
		b := be.babysit()
		if be.sg.updated() != 1 {
			t.Fatalf("expected waitForBaseRed to sync fixing pending base tip, updates=%d state=%q round=%d job=%d wait=%q", be.sg.updated(), b.State, b.Round, b.JobID, b.Wait)
		}
		if b.Round != 0 || b.JobID != 0 || b.State != BabysitWatching || !strings.Contains(b.Wait, "after merging main into it") {
			t.Fatalf("expected watching wait after merging main with 0 rounds, got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
		}
	})

	t.Run("unparkBaseRed", func(t *testing.T) {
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
		raw, err := json.Marshal(b.Rounds)
		if err != nil {
			t.Fatal(err)
		}
		if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "round_sha": pr.HeadSHA, "rounds": string(raw), "streaks": `{"ci / e2e shard 2 (pull_request)":2}`}); err != nil {
			t.Fatal(err)
		}
		be.s.setNeedsPerson(be.ctx, b, pr, parkWait+"what should happen?", "", "")

		now := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE branch_activity SET head_sha = 'fixpending2', before_sha = '47c9cb3', pushed_at = ? WHERE forge_id = ? AND repo = ? AND branch = 'main'`, now, pr.ForgeID, pr.Repo); err != nil {
			t.Fatal(err)
		}
		be.sg.setChecks("fixpending2",
			CommitCheck{Name: "ci / e2e shard 2 (push)", State: CheckSuccess},
			CommitCheck{Name: "ci / backend (push)", State: CheckPending},
		)
		if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, "fixpending2"); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.sg.behind = map[string]bool{pr.HeadSHA: true}

		be.step()
		b = be.babysit()
		if be.sg.updated() != 1 {
			t.Fatalf("expected unparkBaseRed to sync fixing pending base tip, updates=%d state=%q round=%d job=%d wait=%q", be.sg.updated(), b.State, b.Round, b.JobID, b.Wait)
		}
		if b.Round != 1 || b.JobID != 0 || b.State != BabysitWatching || !strings.Contains(b.Wait, "after merging main into it") {
			t.Fatalf("expected watching wait after merging main with 0 new rounds, got state=%q round=%d job=%d wait=%q", b.State, b.Round, b.JobID, b.Wait)
		}
	})
}

// Regression test for audit 6822.2: unparkBaseRed must never write a PR's own
// failed jobs into branch-wide base_red memory when the current and previous
// base tips have not reported those jobs failing.
func TestUnparkBaseRedDoesNotSeedBaseMemory(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	prA := openPRWithBase(be, "main")
	be.start(prA)
	be.sg.setChecks(prA.HeadSHA,
		CommitCheck{Name: "ci / e2e shard 2 (pull_request)", State: CheckFailed, URL: "https://ci.example.com/run/1"},
	)
	if err := be.s.refreshHead(be.ctx, be.f, prA.Repo, prA.HeadSHA); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()

	bA := be.babysit()
	bA.Rounds = []BabysitRound{{
		N:            1,
		SHA:          prA.HeadSHA,
		Assessor:     true,
		Checks:       []string{"ci / e2e shard 2 (pull_request)"},
		Parked:       "3 assessor rounds and still more to fix",
		ParkSHA:      prA.HeadSHA,
		ParkedChecks: []string{"ci / e2e shard 2 (pull_request)"},
		Question:     "main is broken on e2e shard 2; should this PR wait?",
		Because:      "only a person can decide",
		Class:        RoundNothingPushed,
		WorkClass:    RoundBase,
		Ledger:       []LedgerEntry{{ID: "ci / e2e shard 2 (pull_request)", Kind: "check", Class: RoundBase}},
	}}
	bA.Round = 1
	bA.RoundSHA = prA.HeadSHA
	raw, err := json.Marshal(bA.Rounds)
	if err != nil {
		t.Fatal(err)
	}
	if err := be.s.setBabysit(be.ctx, bA, map[string]any{"round": 1, "round_sha": prA.HeadSHA, "rounds": string(raw)}); err != nil {
		t.Fatal(err)
	}
	be.s.setNeedsPerson(be.ctx, bA, prA, parkWait+"what should happen?", "", "")

	// No base_red memory, and main has two unsettled pushes with no failures.
	now := be.clockNow().UnixMilli()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO branch_activity(forge_id, repo, branch, head_sha, before_sha, pushed_at) VALUES (?, ?, 'main', 'tipC', 'tipB', ?)
		ON CONFLICT(forge_id, repo, branch) DO UPDATE SET head_sha = excluded.head_sha, before_sha = excluded.before_sha`, prA.ForgeID, prA.Repo, now); err != nil {
		t.Fatal(err)
	}

	be.step()
	if mem, err := be.s.loadBaseBranchRed(be.ctx, prA.ForgeID, prA.Repo, "main"); err != nil {
		t.Fatal(err)
	} else if len(mem.Jobs) != 0 {
		t.Fatalf("unparkBaseRed must not write PR failures into branch-wide base_red memory, got %+v", mem)
	}
	if b := be.babysit(); b.State != BabysitNeedsPerson {
		t.Fatalf("expected PR A to stay parked until base CI reports, got state=%q wait=%q", b.State, b.Wait)
	}

	// Another PR failing e2e on its own must NOT be falsely held as base-red.
	pB := bsPR
	pB.Number = 8
	pB.HeadRef = "feat-b"
	pB.HeadSHA = "8888888888888888888888888888888888888888"
	pB.BaseRef = "main"
	be.pullHook("opened", pB)
	be.s.Wait()
	be.drain()
	prB := be.pr(8)
	be.start(prB)
	be.sg.setChecks(prB.HeadSHA,
		CommitCheck{Name: "ci / e2e shard 2 (pull_request)", State: CheckFailed, URL: "https://ci.example.com/run/2"},
	)
	if err := be.s.refreshHead(be.ctx, be.f, prB.Repo, prB.HeadSHA); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.step()
	bB, err := be.s.activeBabysit(be.ctx, be.s.db.R, prB.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(bB.Wait, baseRedWaitPrefix) {
		t.Fatalf("PR B must not be falsely held as base-red from PR A's park, got state=%q wait=%q", bB.State, bB.Wait)
	}
}

// Regression test for audit 6822.3: syncBaseBranchRedTx only stores base_red
// rows for branches targeted by open/draft PRs, never ordinary PR head
// branches, and branch deletion clears any stored base_red row.
func TestBaseRedMemoryKeptOnlyForBaseBranches(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := openPRWithBase(be, "main")

	now := be.clockNow().UnixMilli()
	// Track both a PR head branch (not targeted by any PR) and main (targeted by pr).
	for _, b := range []struct{ branch, sha string }{
		{pr.HeadRef, pr.HeadSHA},
		{"main", "maintip99"},
	} {
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO branch_activity(forge_id, repo, branch, head_sha, pushed_at) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(forge_id, repo, branch) DO UPDATE SET head_sha = excluded.head_sha`, pr.ForgeID, pr.Repo, b.branch, b.sha, now); err != nil {
			t.Fatal(err)
		}
		be.sg.setChecks(b.sha, CommitCheck{Name: "ci / e2e shard 2 (push)", State: CheckFailed})
		if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, b.sha); err != nil {
			t.Fatal(err)
		}
	}
	be.s.Wait()

	if mem, err := be.s.loadBaseBranchRed(be.ctx, pr.ForgeID, pr.Repo, pr.HeadRef); err != nil {
		t.Fatal(err)
	} else if mem.Tip != "" || len(mem.Jobs) != 0 {
		t.Fatalf("expected no base_red row for non-base PR branch %q, got %+v", pr.HeadRef, mem)
	}
	if mem, err := be.s.loadBaseBranchRed(be.ctx, pr.ForgeID, pr.Repo, "main"); err != nil {
		t.Fatal(err)
	} else if !sameSHA(mem.Tip, "maintip99") || len(mem.Jobs) != 1 {
		t.Fatalf("expected base_red row for base branch main, got %+v", mem)
	}

	// Deleting a tracked base branch via push webhook removes its base_red row.
	be.s.onPush(be.ctx, be.f, &forgeEvent{repo: pr.Repo, ref: "refs/heads/main", deleted: true})
	if mem, err := be.s.loadBaseBranchRed(be.ctx, pr.ForgeID, pr.Repo, "main"); err != nil {
		t.Fatal(err)
	} else if mem.Tip != "" || len(mem.Jobs) != 0 {
		t.Fatalf("expected branch deletion to clear base_red row, got %+v", mem)
	}
}

// Regression test for c12312: syncBaseBranchRedTx must propagate database read
// errors (such as failing to read before-SHA checks) instead of silently
// skipping the branch and letting refreshHead commit stale base_red state.
func TestSyncBaseBranchRedTxPropagatesErrors(t *testing.T) {
	be := newBabysitEnv(t)
	pr := openPRWithBase(be, "main")

	now := be.clockNow().UnixMilli()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO branch_activity(forge_id, repo, branch, head_sha, before_sha, pushed_at) VALUES (?, ?, 'main', 'newtip_err', 'oldtip_err', ?)
		ON CONFLICT(forge_id, repo, branch) DO UPDATE SET head_sha = excluded.head_sha, before_sha = excluded.before_sha`, pr.ForgeID, pr.Repo, now); err != nil {
		t.Fatal(err)
	}
	headID := seedCIHead(t, be, pr, "newtip_err", CIPending)

	canceled, cancel := context.WithCancel(be.ctx)
	cancel()
	err := be.s.write(be.ctx, SystemActor(), func(t *tx) error {
		return be.s.syncBaseBranchRedTx(canceled, t, pr.ForgeID, pr.Repo, "newtip_err", headID, CIPending, []CommitCheck{
			{Name: "ci / backend (push)", State: CheckPending},
		})
	})
	if err == nil {
		t.Fatalf("expected syncBaseBranchRedTx to return an error on failed DB query, got nil")
	}

	if _, _, _, _, err := be.s.effectiveBaseRed(canceled, pr, false); err == nil {
		t.Fatalf("expected effectiveBaseRed to propagate DB read errors, got nil")
	}
}
