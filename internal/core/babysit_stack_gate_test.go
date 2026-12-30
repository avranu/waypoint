package core

import (
	"strings"
	"testing"
	"time"
)

func TestBabysitHoldsRoundWhenStackedParentUnstableAndResumesWhenSettled(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()

	now := be.clockNow().UnixMilli()
	insertPR := func(num int, base, head, sha, ciState string, armed bool) *PullRequest {
		t.Helper()
		var armedAt any
		if armed {
			armedAt = now
		}
		res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
			(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, ci_sha, armed_at, opened_at, created_at, updated_at)
			VALUES (?, 'me/app', ?, ?, 'draft', ?, ?, ?, ?, 'alice', ?, ?, ?, ?, ?, ?)`,
			be.f.ID, num, "PR", base, head, sha, "https://forge/me/app/pulls/1", ciState, sha, armedAt, now, now, now)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		pr, err := be.s.prByID(be.ctx, be.s.db.R, id)
		if err != nil {
			t.Fatal(err)
		}
		return pr
	}

	parent := insertPR(20, "main", "feat/parent", "sha-parent", CIPassed, true)
	child := insertPR(21, "feat/parent", "feat/child", "sha-child", CIPassed, true)
	grandchild := insertPR(22, "feat/child", "feat/grandchild", "sha-grand", CIFailed, true)

	// Insert active babysit rows directly to avoid async StartBabysit steps racing test assertions.
	insertBS := func(prID int64, state, wait string) *Babysit {
		t.Helper()
		res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits (pr_id, state, wait, owner_id, created_at, updated_at, wait_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			prID, state, wait, be.admin.User.ID, now, now, now)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		b, err := be.s.activeBabysit(be.ctx, be.s.db.R, prID)
		if err != nil || b == nil || b.ID != id {
			t.Fatalf("load babysit %d: %v", id, err)
		}
		return b
	}

	parentBS := insertBS(parent.ID, BabysitWorking, "round 1: an agent is on it")
	childBS := insertBS(child.ID, BabysitWatching, "watching")
	grandBS := insertBS(grandchild.ID, BabysitWatching, "watching")

	// 1. Direct stacked child MUST hold while parent #20 is working a round.
	be.s.babysitRound(be.ctx, childBS, child, []string{"ci / backend"}, false, nil, nil)
	if childBS.State != BabysitWatching || !strings.Contains(childBS.Wait, "waiting for stacked parent #20 to settle") || !strings.Contains(childBS.Wait, "babysitter round in progress") {
		t.Fatalf("expected child held behind working parent #20, got state=%q wait=%q", childBS.State, childBS.Wait)
	}
	if childBS.JobID != 0 {
		t.Fatalf("expected no runner job enqueued for held child, got job=%d", childBS.JobID)
	}

	// 2. Transitive ancestor check: grandchild stacked on healthy child #21 (which is
	// stacked on working parent #20) walks through #21 and holds behind #20.
	be.s.babysitRound(be.ctx, grandBS, grandchild, []string{"ci / backend"}, false, nil, nil)
	if grandBS.State != BabysitWatching || !strings.Contains(grandBS.Wait, "waiting for stacked parent #20 to settle") {
		t.Fatalf("expected grandchild held transitively behind parent #20, got state=%q wait=%q", grandBS.State, grandBS.Wait)
	}
	if grandBS.JobID != 0 {
		t.Fatalf("expected no runner job enqueued for held grandchild, got job=%d", grandBS.JobID)
	}

	// 3. Early round on child also returns roundHeld instead of spawning a job.
	early := &earlyCI{running: []string{"ci / backend"}}
	childBS.early = early
	be.s.babysitRound(be.ctx, childBS, child, nil, false, []string{"c1"}, nil)
	childBS.early = nil
	if early.outcome != roundHeld || !strings.Contains(early.wait, "waiting for stacked parent #20 to settle") {
		t.Fatalf("expected early round held behind unstable parent, got outcome=%v wait=%q", early.outcome, early.wait)
	}

	// 4. Once parent settles (armed, CI passed, watching), both child and grandchild
	// are unblocked so parallel convergence can proceed.
	be.s.setState(be.ctx, parentBS, parent, BabysitWatching, "in the merge line for main")
	if pNum, why := be.s.stackedParentUnstable(be.ctx, child); pNum != 0 || why != "" {
		t.Fatalf("expected child unblocked once parent settled, got parent=#%d why=%q", pNum, why)
	}
	if pNum, why := be.s.stackedParentUnstable(be.ctx, grandchild); pNum != 0 || why != "" {
		t.Fatalf("expected grandchild unblocked once parent and child are healthy, got parent=#%d why=%q", pNum, why)
	}

	// 5. If child #21 fails CI, grandchild immediately holds behind #21.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET ci_state = ? WHERE id = ?`, CIFailed, child.ID); err != nil {
		t.Fatal(err)
	}
	if pNum, why := be.s.stackedParentUnstable(be.ctx, grandchild); pNum != 21 || why != "CI failed" {
		t.Fatalf("expected grandchild held behind CI-failed child #21, got parent=#%d why=%q", pNum, why)
	}
}

func TestBabysitStackGateFullStateMatrix(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	now := be.clockNow()
	nowMS := now.UnixMilli()

	insertPR := func(num int, state, base, head, sha, ciState string, armed bool, mergeable *bool, superseded bool, labels string) *PullRequest {
		t.Helper()
		var armedAt, supAt, mergeVal any
		if armed {
			armedAt = nowMS
		}
		if superseded {
			supAt = nowMS
		}
		if mergeable != nil {
			if *mergeable {
				mergeVal = 1
			} else {
				mergeVal = 0
			}
		}
		res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
			(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, ci_sha, armed_at, mergeable, superseded_at, labels, opened_at, created_at, updated_at)
			VALUES (?, 'me/app', ?, ?, ?, ?, ?, ?, ?, 'alice', ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			be.f.ID, num, "PR", state, base, head, sha, "https://forge/me/app/pulls/1", ciState, sha, armedAt, mergeVal, supAt, labels, nowMS, nowMS, nowMS)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		pr, err := be.s.prByID(be.ctx, be.s.db.R, id)
		if err != nil {
			t.Fatal(err)
		}
		return pr
	}
	insertBS := func(prID int64, state, wait string, waitAt int64) *Babysit {
		t.Helper()
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits (pr_id, state, wait, owner_id, created_at, updated_at, wait_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			prID, state, wait, be.admin.User.ID, nowMS, nowMS, waitAt); err != nil {
			t.Fatal(err)
		}
		b, err := be.s.activeBabysit(be.ctx, be.s.db.R, prID)
		if err != nil || b == nil {
			t.Fatalf("load babysit: %v", err)
		}
		return b
	}

	// A. Superseded open parent (KeepOpen=true) must park child in needs_person, NOT silent watching forever (7340.3).
	supParent := insertPR(30, "open", "main", "feat/sup", "sha30", CIPassed, false, nil, true, "[]")
	supChild := insertPR(31, "draft", supParent.HeadRef, "feat/sup-child", "sha31", CIFailed, true, nil, false, "[]")
	supChildBS := insertBS(supChild.ID, BabysitWatching, "watching", nowMS)
	be.s.babysitRound(be.ctx, supChildBS, supChild, []string{"ci / test"}, false, nil, nil)
	if supChildBS.State != BabysitNeedsPerson || !strings.Contains(supChildBS.Wait, "superseded") || !strings.Contains(supChildBS.Wait, "#30") {
		t.Fatalf("expected child of superseded open parent to park in needs_person, got state=%q wait=%q", supChildBS.State, supChildBS.Wait)
	}

	// B. Unarmed parent holds child initially, increments metric (7340.18), preserves WaitSince (7340.28),
	// and releases once stackedUnarmedParentHoldMax elapses (7340.2).
	unarmedParent := insertPR(32, "draft", "main", "feat/unarmed", "sha32", CIPassed, false, nil, false, "[]")
	unarmedChild := insertPR(33, "draft", unarmedParent.HeadRef, "feat/unarmed-child", "sha33", CIFailed, true, nil, false, "[]")
	unarmedChildBS := insertBS(unarmedChild.ID, BabysitWatching, "watching", nowMS)
	beforeMetric := counterValue(t, babysitStackedParentHolds.WithLabelValues("round", "unarmed"))
	be.s.babysitRound(be.ctx, unarmedChildBS, unarmedChild, []string{"ci / test"}, false, nil, nil)
	if unarmedChildBS.State != BabysitWatching || !strings.Contains(unarmedChildBS.Wait, "#32") || !strings.Contains(unarmedChildBS.Wait, "unarmed") {
		t.Fatalf("expected child held behind unarmed parent #32, got state=%q wait=%q", unarmedChildBS.State, unarmedChildBS.Wait)
	}
	if got := counterValue(t, babysitStackedParentHolds.WithLabelValues("round", "unarmed")) - beforeMetric; got != 1 {
		t.Fatalf("expected babysitStackedParentHolds[round,unarmed] delta 1, got %v", got)
	}
	firstWaitSince := unarmedChildBS.WaitSince
	be.setClock(now.Add(30 * time.Minute))
	be.s.babysitRound(be.ctx, unarmedChildBS, unarmedChild, []string{"ci / test"}, false, nil, nil)
	if !unarmedChildBS.WaitSince.Equal(firstWaitSince) {
		t.Fatalf("WaitSince drifted across repeated stacked-parent holds: got %v, want %v", unarmedChildBS.WaitSince, firstWaitSince)
	}
	// Past stackedUnarmedParentHoldMax, unarmed hold releases so child is not deadlocked forever.
	be.setClock(now.Add(stackedUnarmedParentHoldMax + time.Minute))
	if held := be.s.shouldHoldForStackedParent(be.ctx, unarmedChildBS, unarmedChild); held {
		t.Fatalf("expected unarmed stacked-parent hold to expire after %s", stackedUnarmedParentHoldMax)
	}
	// When the reason changes to a different stacked-parent hold, WaitSince resets cleanly (7346.6).
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET ci_state = ? WHERE id = ?`, CIFailed, unarmedParent.ID); err != nil {
		t.Fatal(err)
	}
	be.s.setState(be.ctx, unarmedChildBS, unarmedChild, BabysitWatching, stackedParentHoldWait(32, "CI failed"))
	if unarmedChildBS.WaitSince.Equal(firstWaitSince) {
		t.Fatalf("WaitSince must reset when stacked-parent hold reason changes, stayed %v", firstWaitSince)
	}

	// B2. Early-round superseded & unarmed holds, and deeper unhealthy ancestor overriding unarmed expiry (7346.7).
	earlySup := &earlyCI{running: []string{"ci / test"}}
	supChildBS.early = earlySup
	if !be.s.shouldHoldForStackedParent(be.ctx, supChildBS, supChild) || earlySup.outcome != roundHeld || !strings.Contains(earlySup.wait, "superseded") {
		t.Fatalf("expected early round on superseded parent to return roundHeld, got %+v", earlySup)
	}
	supChildBS.early = nil
	unarmedEarlyParent := insertPR(39, "draft", "main", "feat/unarmed-early", "sha39", CIPassed, false, nil, false, "[]")
	unarmedEarlyChild := insertPR(49, "draft", unarmedEarlyParent.HeadRef, "feat/unarmed-early-c", "sha49", CIPassed, true, nil, false, "[]")
	unarmedEarlyBS := insertBS(unarmedEarlyChild.ID, BabysitWatching, "watching", nowMS)
	earlyUnarmed := &earlyCI{running: []string{"ci / test"}}
	unarmedEarlyBS.early = earlyUnarmed
	if !be.s.shouldHoldForStackedParent(be.ctx, unarmedEarlyBS, unarmedEarlyChild) || earlyUnarmed.outcome != roundHeld || !strings.Contains(earlyUnarmed.wait, "unarmed") {
		t.Fatalf("expected early round on unarmed parent to return roundHeld, got %+v", earlyUnarmed)
	}
	unarmedEarlyBS.early = nil

	deepFailGrand := insertPR(36, "draft", "main", "feat/deep-fail", "sha36", CIFailed, true, nil, false, "[]")
	deepUnarmedMid := insertPR(37, "draft", deepFailGrand.HeadRef, "feat/deep-mid", "sha37", CIPassed, false, nil, false, "[]")
	deepLeaf := insertPR(38, "draft", deepUnarmedMid.HeadRef, "feat/deep-leaf", "sha38", CIFailed, true, nil, false, "[]")
	deepLeafBS := insertBS(deepLeaf.ID, BabysitWatching, stackedParentHoldWait(37, "unarmed"), now.Add(-3*time.Hour).UnixMilli())
	// Even though direct parent #37 is unarmed past 2h, deeper CI-failed ancestor #36 MUST still hold #38!
	if !be.s.shouldHoldForStackedParent(be.ctx, deepLeafBS, deepLeaf) || !strings.Contains(deepLeafBS.Wait, "#36") || !strings.Contains(deepLeafBS.Wait, "CI failed") {
		t.Fatalf("expected deeper CI-failed ancestor #36 to still hold #38 despite unarmed parent #37, got wait=%q", deepLeafBS.Wait)
	}

	// C. Conflict, NeedsPerson, Resting, GaveUp parent reasons.
	f := false
	confParent := insertPR(34, "draft", "main", "feat/conf", "sha34", CIPassed, true, &f, false, "[]")
	confChild := insertPR(35, "draft", confParent.HeadRef, "feat/conf-child", "sha35", CIFailed, true, nil, false, "[]")
	if n, why := be.s.stackedParentUnstable(be.ctx, confChild); n != 34 || why != "has merge conflicts" {
		t.Fatalf("conflict parent: got #%d %q", n, why)
	}
	for i, tc := range []struct {
		state string
		want  string
	}{
		{BabysitNeedsPerson, "waiting for a person"},
		{BabysitResting, "resting"},
		{BabysitGaveUp, "babysitter gave up"},
	} {
		p := insertPR(40+i*2, "draft", "main", "feat/st-"+tc.state, "shas", CIPassed, true, nil, false, "[]")
		_ = insertBS(p.ID, tc.state, "wait", nowMS)
		c := insertPR(41+i*2, "draft", p.HeadRef, "feat/stc-"+tc.state, "shac", CIFailed, true, nil, false, "[]")
		if n, why := be.s.stackedParentUnstable(be.ctx, c); n != p.Number || why != tc.want {
			t.Errorf("parent state %s: got #%d %q, want #%d %q", tc.state, n, why, p.Number, tc.want)
		}
	}

	// D. Closed/merged parent, conventional kept branch, and cycle guard do NOT hold.
	closedParent := insertPR(50, "merged", "main", "feat/closed", "sha50", CIFailed, false, nil, false, "[]")
	closedChild := insertPR(51, "draft", closedParent.HeadRef, "feat/closed-c", "sha51", CIFailed, true, nil, false, "[]")
	if n, why := be.s.stackedParentUnstable(be.ctx, closedChild); n != 0 || why != "" {
		t.Fatalf("merged parent must not hold: got #%d %q", n, why)
	}
	be.s.putSetting(be.ctx, keptBranchKey(be.f.ID, "me/app", "develop"), "1")
	_ = insertPR(58, "open", "main", "develop", "sha58", CIFailed, false, nil, false, "[]")
	keptChild := insertPR(52, "draft", "develop", "feat/on-develop", "sha52", CIFailed, true, nil, false, "[]")
	if n, why := be.s.stackedParentUnstable(be.ctx, keptChild); n != 0 || why != "" {
		t.Fatalf("kept branch must not hold: got #%d %q", n, why)
	}
	cycA := insertPR(53, "draft", "feat/cyc-b", "feat/cyc-a", "sha53", CIPassed, true, nil, false, "[]")
	_ = insertPR(54, "draft", "feat/cyc-a", "feat/cyc-b", "sha54", CIPassed, true, nil, false, "[]")
	if n, why := be.s.stackedParentUnstable(be.ctx, cycA); n != 0 || why != "" {
		t.Fatalf("cycle of healthy PRs must terminate cleanly without hold: got #%d %q", n, why)
	}

	// E. Urgent child PR bypasses the stacked-parent hold (7340.5).
	urgentChild := insertPR(55, "draft", confParent.HeadRef, "feat/urgent-c", "sha55", CIFailed, true, nil, false, `["ci-urgent"]`)
	urgentChildBS := insertBS(urgentChild.ID, BabysitWatching, "watching", nowMS)
	if held := be.s.shouldHoldForStackedParent(be.ctx, urgentChildBS, urgentChild); held {
		t.Fatalf("ci-urgent stacked child must bypass stacked-parent hold")
	}

	// F. DB read error fails closed (returns hold instead of running blind, 7340.4).
	if _, err := be.s.db.W.ExecContext(be.ctx, `ALTER TABLE babysits RENAME TO babysits_away`); err != nil {
		t.Fatal(err)
	}
	healthyParent := insertPR(56, "draft", "main", "feat/dberr", "sha56", CIPassed, true, nil, false, "[]")
	dbErrChild := insertPR(57, "draft", healthyParent.HeadRef, "feat/dberr-c", "sha57", CIFailed, true, nil, false, "[]")
	n, why := be.s.stackedParentUnstable(be.ctx, dbErrChild)
	if _, rerr := be.s.db.W.ExecContext(be.ctx, `ALTER TABLE babysits_away RENAME TO babysits`); rerr != nil {
		t.Fatal(rerr)
	}
	if n != 56 || !strings.Contains(why, "unreadable") {
		t.Fatalf("DB error reading parent babysit must fail closed, got #%d %q", n, why)
	}
}

func TestBabysitStackGateRunsAfterBaseRedRecovery(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	now := be.clockNow().UnixMilli()
	// Parent #60 is working (unstable). Child #61 is in a base-red hold (`baseRedWaitPrefix`).
	// When base is green (no base failures), waitForBaseRed MUST run first and clear the
	// base-red hold rather than being short-circuited by the stacked-parent gate (7340.6).
	resP, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
		(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, ci_sha, armed_at, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 60, 'Parent', 'draft', 'main', 'feat/p60', 'sha60', 'https://forge/me/app/pulls/60', 'alice', 'passed', 'sha60', ?, ?, ?, ?)`,
		be.f.ID, now, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	pID, _ := resP.LastInsertId()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits (pr_id, state, wait, owner_id, created_at, updated_at, wait_at)
		VALUES (?, ?, 'round 1: working', ?, ?, ?, ?)`, pID, BabysitWorking, be.admin.User.ID, now, now, now); err != nil {
		t.Fatal(err)
	}
	resC, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
		(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, ci_sha, armed_at, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 61, 'Child', 'draft', 'feat/p60', 'feat/c61', 'sha61', 'https://forge/me/app/pulls/61', 'alice', 'failed', 'sha61', ?, ?, ?, ?)`,
		be.f.ID, now, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	cID, _ := resC.LastInsertId()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits (pr_id, state, wait, owner_id, created_at, updated_at, wait_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, cID, BabysitWatching, baseRedWaitPrefix+"ci / backend failing on feat/p60", be.admin.User.ID, now, now, now); err != nil {
		t.Fatal(err)
	}
	child, _ := be.s.prByID(be.ctx, be.s.db.R, cID)
	childBS, _ := be.s.activeBabysit(be.ctx, be.s.db.R, cID)

	// Seed base-red state: base is still red on ci / backend => waitForBaseRed MUST keep the
	// base-red wait intact (return true) instead of the stacked-parent gate overwriting b.Wait!
	seedBaseChecks(t, be, child, "sha60", "ci / backend")
	be.s.babysitRound(be.ctx, childBS, child, []string{"ci / backend"}, false, nil, nil)
	if !strings.HasPrefix(childBS.Wait, baseRedWaitPrefix) {
		t.Fatalf("expected waitForBaseRed to run before stacked-parent gate and preserve base-red wait, got %q", childBS.Wait)
	}
}

func TestBabysitStackGateWakesHeldChildrenOnParentEventsWithoutParentBabysit(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	now := be.clockNow().UnixMilli()
	// Parent #70 has NO babysit row and starts with CI failed (blocking child #71).
	resP, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
		(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, ci_sha, armed_at, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 70, 'Parent no babysit', 'draft', 'main', 'feat/p70', 'sha70', 'https://forge/me/app/pulls/70', 'alice', 'failed', 'sha70', ?, ?, ?, ?)`,
		be.f.ID, now, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	pID, _ := resP.LastInsertId()
	resC, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
		(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, ci_sha, armed_at, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 71, 'Child held', 'draft', 'feat/p70', 'feat/c71', 'sha71', 'https://forge/me/app/pulls/71', 'alice', 'passed', 'sha71', ?, ?, ?, ?)`,
		be.f.ID, now, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	cID, _ := resC.LastInsertId()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits (pr_id, state, wait, owner_id, created_at, updated_at, wait_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		cID, BabysitWatching, stackedParentHoldWait(70, "CI failed"), be.admin.User.ID, now, now, now); err != nil {
		t.Fatal(err)
	}
	// Sibling child #76 is NOT in a stacked-parent hold (parked on manual review); heldOnly=true must leave it untouched (7346.4).
	resC76, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
		(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, ci_sha, armed_at, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 76, 'Sibling non-held', 'draft', 'feat/p70', 'feat/c76', 'sha76', 'https://forge/me/app/pulls/76', 'alice', 'passed', 'sha76', ?, ?, ?, ?)`,
		be.f.ID, now, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	c76ID, _ := resC76.LastInsertId()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits (pr_id, state, wait, owner_id, created_at, updated_at, wait_at)
		VALUES (?, ?, 'manual review requested', ?, ?, ?, ?)`,
		c76ID, BabysitNeedsPerson, be.admin.User.ID, now, now, now); err != nil {
		t.Fatal(err)
	}
	// Parent #70's CI now turns green and emits EvPRCI (still no babysit on #70!).
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET ci_state = ? WHERE id = ?`, CIPassed, pID); err != nil {
		t.Fatal(err)
	}
	be.s.onBabysitEvent(be.ctx, &Event{Kind: EvPRCI, Data: map[string]any{"pr_id": pID}})
	be.s.bg.Wait()
	// Child #71 must have been nudged and moved out of the stale stacked-parent hold!
	after, err := be.s.activeBabysit(be.ctx, be.s.db.R, cID)
	if err != nil || after == nil {
		t.Fatalf("read child babysit: %v", err)
	}
	if isStackedParentHoldWait(after.Wait) {
		t.Fatalf("expected child #71 to wake on parent EvPRCI and clear stacked-parent hold, still got %q", after.Wait)
	}
	after76, _ := be.s.activeBabysit(be.ctx, be.s.db.R, c76ID)
	if after76 == nil || after76.State != BabysitNeedsPerson || after76.Wait != "manual review requested" {
		t.Fatalf("non-held sibling #76 must not be disturbed by heldOnly wake, got %+v", after76)
	}

	// Superseded child parked in BabysitNeedsPerson must also wake when parent's supersede clears (EvPRUpdated, 7346.2, 7346.4).
	resPS, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
		(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, ci_sha, armed_at, superseded_at, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 72, 'Superseded parent', 'open', 'main', 'feat/p72', 'sha72', 'https://forge/me/app/pulls/72', 'alice', 'passed', 'sha72', ?, ?, ?, ?, ?)`,
		be.f.ID, now, now, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	p72ID, _ := resPS.LastInsertId()
	resCS, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
		(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, ci_sha, armed_at, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 73, 'Superseded child', 'draft', 'feat/p72', 'feat/c73', 'sha73', 'https://forge/me/app/pulls/73', 'alice', 'passed', 'sha73', ?, ?, ?, ?)`,
		be.f.ID, now, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	c73ID, _ := resCS.LastInsertId()
	c73, _ := be.s.prByID(be.ctx, be.s.db.R, c73ID)
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits (pr_id, state, wait, owner_id, created_at, updated_at, wait_at)
		VALUES (?, ?, 'watching', ?, ?, ?, ?)`,
		c73ID, BabysitWatching, be.admin.User.ID, now, now, now); err != nil {
		t.Fatal(err)
	}
	c73BS, _ := be.s.activeBabysit(be.ctx, be.s.db.R, c73ID)
	if !be.s.shouldHoldForStackedParent(be.ctx, c73BS, c73) || c73BS.State != BabysitNeedsPerson {
		t.Fatalf("expected c73 parked in needs_person, got state=%q wait=%q", c73BS.State, c73BS.Wait)
	}
	// Clear superseded_at on #72 and emit EvPRUpdated; #73 must wake out of superseded needs_person!
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET superseded_at = NULL WHERE id = ?`, p72ID); err != nil {
		t.Fatal(err)
	}
	be.s.onBabysitEvent(be.ctx, &Event{Kind: EvPRUpdated, Data: map[string]any{"pr_id": p72ID}})
	be.s.bg.Wait()
	after73, _ := be.s.activeBabysit(be.ctx, be.s.db.R, c73ID)
	if strings.Contains(after73.Wait, "superseded") {
		t.Fatalf("expected child #73 to wake on EvPRUpdated when parent supersede cleared, still got %q", after73.Wait)
	}

	// Transition-driven wake in setStateMeta (BabysitWorking -> BabysitWatching) wakes stacked children (7346.4).
	resP74, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
		(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, ci_sha, armed_at, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 74, 'Working parent', 'draft', 'main', 'feat/p74', 'sha74', 'https://forge/me/app/pulls/74', 'alice', 'passed', 'sha74', ?, ?, ?, ?)`,
		be.f.ID, now, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	p74ID, _ := resP74.LastInsertId()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits (pr_id, state, wait, owner_id, created_at, updated_at, wait_at)
		VALUES (?, ?, 'round 1: working', ?, ?, ?, ?)`, p74ID, BabysitWorking, be.admin.User.ID, now, now, now); err != nil {
		t.Fatal(err)
	}
	resC75, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
		(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, ci_sha, armed_at, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 75, 'Held child of 74', 'draft', 'feat/p74', 'feat/c75', 'sha75', 'https://forge/me/app/pulls/75', 'alice', 'passed', 'sha75', ?, ?, ?, ?)`,
		be.f.ID, now, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	c75ID, _ := resC75.LastInsertId()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits (pr_id, state, wait, owner_id, created_at, updated_at, wait_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, c75ID, BabysitWatching, stackedParentHoldWait(74, "babysitter round in progress"), be.admin.User.ID, now, now, now); err != nil {
		t.Fatal(err)
	}
	p74, _ := be.s.prByID(be.ctx, be.s.db.R, p74ID)
	p74BS, _ := be.s.activeBabysit(be.ctx, be.s.db.R, p74ID)
	// Staying unstable (Working -> Resting) must NOT nudge child #75 out of its hold (7346.4).
	be.s.setState(be.ctx, p74BS, p74, BabysitResting, "resting")
	be.s.bg.Wait()
	stillHeld75, _ := be.s.activeBabysit(be.ctx, be.s.db.R, c75ID)
	if stillHeld75 == nil || !isStackedParentHoldWait(stillHeld75.Wait) {
		t.Fatalf("expected child #75 to stay held when parent transitions Working->Resting, got %+v", stillHeld75)
	}
	// Leaving unstable (Resting -> Watching) MUST nudge child #75 via setStateMeta!
	be.s.setState(be.ctx, p74BS, p74, BabysitWatching, "in the merge line for main")
	be.s.bg.Wait()
	after75, _ := be.s.activeBabysit(be.ctx, be.s.db.R, c75ID)
	if isStackedParentHoldWait(after75.Wait) {
		t.Fatalf("expected child #75 to wake via setStateMeta transition, still got %q", after75.Wait)
	}

	// EvExternalPRMerged, EvExternalPRClosed, EvPRActivity also wake held children (7346.4).
	for i, kind := range []string{EvExternalPRMerged, EvExternalPRClosed, EvPRActivity} {
		pNum := 80 + i*2
		cNum := 81 + i*2
		resEP, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
			(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, ci_sha, armed_at, opened_at, created_at, updated_at)
			VALUES (?, 'me/app', ?, 'Parent ev', 'merged', 'main', ?, 'sha', 'https://forge/me/app/pulls/1', 'alice', 'passed', 'sha', ?, ?, ?, ?)`,
			be.f.ID, pNum, "feat/pev-"+kind, now, now, now, now)
		if err != nil {
			t.Fatal(err)
		}
		epID, _ := resEP.LastInsertId()
		resEC, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
			(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, ci_sha, armed_at, opened_at, created_at, updated_at)
			VALUES (?, 'me/app', ?, 'Child ev', 'draft', ?, ?, 'shac', 'https://forge/me/app/pulls/2', 'alice', 'passed', 'shac', ?, ?, ?, ?)`,
			be.f.ID, cNum, "feat/pev-"+kind, "feat/cev-"+kind, now, now, now, now)
		if err != nil {
			t.Fatal(err)
		}
		ecID, _ := resEC.LastInsertId()
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits (pr_id, state, wait, owner_id, created_at, updated_at, wait_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, ecID, BabysitWatching, stackedParentHoldWait(pNum, "unarmed"), be.admin.User.ID, now, now, now); err != nil {
			t.Fatal(err)
		}
		be.s.onBabysitEvent(be.ctx, &Event{Kind: kind, Data: map[string]any{"pr_id": epID}})
		be.s.bg.Wait()
		afterEC, _ := be.s.activeBabysit(be.ctx, be.s.db.R, ecID)
		if afterEC == nil || isStackedParentHoldWait(afterEC.Wait) {
			t.Fatalf("expected child #%d to wake on %s, still got %+v", cNum, kind, afterEC)
		}
	}
}
