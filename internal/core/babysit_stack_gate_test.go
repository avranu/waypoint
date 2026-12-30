package core

import (
	"bytes"
	"fmt"
	"log/slog"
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
	if staleWaitRevivable(supChild, supChildBS.Wait) {
		t.Fatalf("superseded-parent needs_person wait must not be auto-revived by watchdog: %q", supChildBS.Wait)
	}

	// B. Unarmed parent holds child cleanly with no arbitrary timer expiry (7354.1, 7354.6),
	// increments metric (7340.18), preserves WaitSince on identical holds (7340.28),
	// releases immediately when armed, and resets WaitSince when reason changes (7346.6).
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
	// Even after 3 hours, an unarmed parent STILL holds the stacked child (no periodic 2h release).
	be.setClock(now.Add(3 * time.Hour))
	if held := be.s.shouldHoldForStackedParent(be.ctx, unarmedChildBS, unarmedChild); !held {
		t.Fatalf("expected unarmed stacked-parent hold to remain active until parent is armed")
	}
	if !unarmedChildBS.WaitSince.Equal(firstWaitSince) {
		t.Fatalf("WaitSince drifted across repeated unarmed holds: got %v, want %v", unarmedChildBS.WaitSince, firstWaitSince)
	}
	// When the reason changes to a different stacked-parent hold, WaitSince resets cleanly (7346.6).
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET ci_state = ? WHERE id = ?`, CIFailed, unarmedParent.ID); err != nil {
		t.Fatal(err)
	}
	if held := be.s.shouldHoldForStackedParent(be.ctx, unarmedChildBS, unarmedChild); !held || !strings.Contains(unarmedChildBS.Wait, "CI failed") {
		t.Fatalf("expected CI-failed hold on unarmed parent, got held=%v wait=%q", held, unarmedChildBS.Wait)
	}
	if unarmedChildBS.WaitSince.Equal(firstWaitSince) {
		t.Fatalf("WaitSince must reset when stacked-parent hold reason changes, stayed %v", firstWaitSince)
	}
	// Once parent is armed and CI green, hold releases immediately.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET armed_at = ?, ci_state = ? WHERE id = ?`, nowMS, CIPassed, unarmedParent.ID); err != nil {
		t.Fatal(err)
	}
	if held := be.s.shouldHoldForStackedParent(be.ctx, unarmedChildBS, unarmedChild); held {
		t.Fatalf("expected hold to release immediately once parent #32 is armed and CI passed")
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
	// While mid parent #37 is unarmed and deeper ancestor #36 has CI failed, #38 holds; once #37 is armed, #38 still holds behind #36!
	if !be.s.shouldHoldForStackedParent(be.ctx, deepLeafBS, deepLeaf) {
		t.Fatalf("expected #38 to hold behind unstable ancestors #37/#36")
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET armed_at = ? WHERE id = ?`, nowMS, deepUnarmedMid.ID); err != nil {
		t.Fatal(err)
	}
	if !be.s.shouldHoldForStackedParent(be.ctx, deepLeafBS, deepLeaf) || !strings.Contains(deepLeafBS.Wait, "#36") || !strings.Contains(deepLeafBS.Wait, "CI failed") {
		t.Fatalf("expected deeper CI-failed ancestor #36 to still hold #38 after #37 is armed, got wait=%q", deepLeafBS.Wait)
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

	// G. Stack deeper than 16 ancestors fails closed with a warning log instead of failing open silently (7406.1).
	prevRef := "main"
	var deepLeafPR *PullRequest
	for i := 0; i < 18; i++ {
		ci := CIPassed
		if i == 0 {
			ci = CIFailed // 17th ancestor behind the leaf
		}
		head := fmt.Sprintf("feat/deep17-%d", i)
		deepLeafPR = insertPR(300+i, "draft", prevRef, head, fmt.Sprintf("sha300-%d", i), ci, true, nil, false, "[]")
		prevRef = head
	}
	var depthLog bytes.Buffer
	origLog := be.s.log
	be.s.log = slog.New(slog.NewTextHandler(&depthLog, &slog.HandlerOptions{Level: slog.LevelWarn}))
	dn, dwhy := be.s.stackedParentUnstable(be.ctx, deepLeafPR)
	be.s.log = origLog
	if dn == 0 || !strings.Contains(dwhy, "stack depth limit") {
		t.Fatalf("stack deeper than depth cap must fail closed, got #%d %q", dn, dwhy)
	}
	if !strings.Contains(depthLog.String(), "stack depth exceeds limit") {
		t.Fatalf("expected warning log when stack depth cap is exceeded, got %q", depthLog.String())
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
	// Sibling child #76 is NOT in a stacked-parent hold (parked on manual review); stacked-parent wake must leave it untouched (7346.4).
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
		t.Fatalf("non-held sibling #76 must not be disturbed by stacked-parent wake, got %+v", after76)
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

	// Ready transition (Watching -> Ready) wakes held children, while Ready -> Ready does not re-nudge (7354.2).
	resP88, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
		(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, ci_sha, armed_at, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 88, 'Ready parent', 'draft', 'main', 'feat/p88', 'sha88', 'https://forge/me/app/pulls/88', 'alice', 'passed', 'sha88', ?, ?, ?, ?)`,
		be.f.ID, now, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	p88ID, _ := resP88.LastInsertId()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits (pr_id, state, wait, owner_id, created_at, updated_at, wait_at)
		VALUES (?, ?, 'watching', ?, ?, ?, ?)`, p88ID, BabysitWatching, be.admin.User.ID, now, now, now); err != nil {
		t.Fatal(err)
	}
	resC89, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
		(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, ci_sha, armed_at, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 89, 'Child of 88', 'draft', 'feat/p88', 'feat/c89', 'sha89', 'https://forge/me/app/pulls/89', 'alice', 'passed', 'sha89', ?, ?, ?, ?)`,
		be.f.ID, now, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	c89ID, _ := resC89.LastInsertId()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits (pr_id, state, wait, owner_id, created_at, updated_at, wait_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, c89ID, BabysitWatching, stackedParentHoldWait(88, "unarmed"), be.admin.User.ID, now, now, now); err != nil {
		t.Fatal(err)
	}
	p88, _ := be.s.prByID(be.ctx, be.s.db.R, p88ID)
	p88BS, _ := be.s.activeBabysit(be.ctx, be.s.db.R, p88ID)
	be.s.setState(be.ctx, p88BS, p88, BabysitReady, "ready to merge")
	be.s.bg.Wait()
	after89, _ := be.s.activeBabysit(be.ctx, be.s.db.R, c89ID)
	if after89 == nil || isStackedParentHoldWait(after89.Wait) {
		t.Fatalf("expected child #89 to wake on parent Watching->Ready transition, got %+v", after89)
	}
	// Reset child #89 back to a stacked-parent hold; a Ready->Ready wait update must NOT re-nudge #89.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET state = ?, wait = ? WHERE pr_id = ?`, BabysitWatching, stackedParentHoldWait(88, "unarmed"), c89ID); err != nil {
		t.Fatal(err)
	}
	be.s.setState(be.ctx, p88BS, p88, BabysitReady, "still ready")
	be.s.bg.Wait()
	still89, _ := be.s.activeBabysit(be.ctx, be.s.db.R, c89ID)
	if still89 == nil || !isStackedParentHoldWait(still89.Wait) {
		t.Fatalf("expected Ready->Ready update NOT to re-nudge child #89, got %+v", still89)
	}

	// Early-round stacked-parent hold persisted with earlyRoundHeldSep must also wake on parent settle (7430).
	resP90, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
		(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, ci_sha, armed_at, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 90, 'Early-hold parent', 'draft', 'main', 'feat/p90', 'sha90', 'https://forge/me/app/pulls/90', 'alice', 'passed', 'sha90', ?, ?, ?, ?)`,
		be.f.ID, now, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	p90ID, _ := resP90.LastInsertId()
	resC91, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
		(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, ci_sha, armed_at, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 91, 'Early-held child', 'draft', 'feat/p90', 'feat/c91', 'sha91', 'https://forge/me/app/pulls/91', 'alice', 'passed', 'sha91', ?, ?, ?, ?)`,
		be.f.ID, now, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	c91ID, _ := resC91.LastInsertId()
	earlyWait := "checks running on sha91" + earlyRoundHeldSep + stackedParentHoldWait(90, "CI failed")
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits (pr_id, state, wait, owner_id, created_at, updated_at, wait_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, c91ID, BabysitWatching, earlyWait, be.admin.User.ID, now, now, now); err != nil {
		t.Fatal(err)
	}
	be.s.onBabysitEvent(be.ctx, &Event{Kind: EvPRCI, Data: map[string]any{"pr_id": p90ID}})
	be.s.bg.Wait()
	after91, _ := be.s.activeBabysit(be.ctx, be.s.db.R, c91ID)
	if after91 == nil || isStackedParentWait(after91.Wait) || after91.Wait == earlyWait {
		t.Fatalf("expected early-held child #91 to wake when parent #90 settled, got %+v", after91)
	}

	// Mergeable clearing (false -> true) during recordPR wakes children held for "has merge conflicts" (7430).
	resP92, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
		(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, ci_sha, mergeable, armed_at, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 92, 'Conflicted parent', 'draft', 'main', 'feat/p92', 'sha92', 'https://forge/me/app/pulls/92', 'alice', 'passed', 'sha92', 0, ?, ?, ?, ?)`,
		be.f.ID, now, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	resC93, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
		(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, ci_sha, armed_at, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 93, 'Child of conflicted', 'draft', 'feat/p92', 'feat/c93', 'sha93', 'https://forge/me/app/pulls/93', 'alice', 'passed', 'sha93', ?, ?, ?, ?)`,
		be.f.ID, now, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	_ = resP92
	c93ID, _ := resC93.LastInsertId()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits (pr_id, state, wait, owner_id, created_at, updated_at, wait_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, c93ID, BabysitWatching, stackedParentHoldWait(92, "has merge conflicts"), be.admin.User.ID, now, now, now); err != nil {
		t.Fatal(err)
	}
	tr := true
	if _, err := be.s.recordPR(be.ctx, be.f, "me/app", &ForgePR{
		Number: 92, Title: "Conflicted parent", State: "draft",
		BaseRef: "main", HeadRef: "feat/p92", HeadSHA: "sha92",
		URL: "https://forge/me/app/pulls/92", Author: "alice", Mergeable: &tr,
	}, false); err != nil {
		t.Fatal(err)
	}
	be.s.bg.Wait()
	after93, _ := be.s.activeBabysit(be.ctx, be.s.db.R, c93ID)
	if after93 == nil || isStackedParentWait(after93.Wait) {
		t.Fatalf("expected child #93 to wake when parent #92 mergeable cleared, got %+v", after93)
	}
}

func TestBabysitStackGateNudgeBFSBoundCycleAndErrors(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	now := be.clockNow().UnixMilli()

	// 1. Build a 70-node chain (root #100 -> #101 -> ... -> #169) plus a non-held direct sibling #200.
	// Calling nudgeStackedChildren on #100 must:
	//  - wake held descendants within the 64-node BFS cap (e.g. #101 and #162),
	//  - leave non-held sibling #200 untouched,
	//  - stop at the 64-node cap so tail node #169 stays untouched (7354.3).
	var ids []int64
	prevHead := "main"
	for i := 0; i < 70; i++ {
		num := 100 + i
		head := fmt.Sprintf("feat/chain-%d", num)
		res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
			(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, ci_sha, armed_at, opened_at, created_at, updated_at)
			VALUES (?, 'me/app', ?, 'Chain PR', 'draft', ?, ?, 'sha', 'https://forge/me/app/pulls/1', 'alice', 'passed', 'sha', ?, ?, ?, ?)`,
			be.f.ID, num, prevHead, head, now, now, now, now)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		ids = append(ids, id)
		if i > 0 {
			if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits (pr_id, state, wait, owner_id, created_at, updated_at, wait_at)
				VALUES (?, ?, ?, ?, ?, ?, ?)`, id, BabysitWatching, stackedParentHoldWait(100, "babysitter round in progress"), be.admin.User.ID, now, now, now); err != nil {
				t.Fatal(err)
			}
		}
		prevHead = head
	}
	resSib, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
		(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, ci_sha, armed_at, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 200, 'Non-held sibling', 'draft', 'feat/chain-100', 'feat/sib-200', 'sha', 'https://forge/me/app/pulls/200', 'alice', 'passed', 'sha', ?, ?, ?, ?)`,
		be.f.ID, now, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	sibID, _ := resSib.LastInsertId()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits (pr_id, state, wait, owner_id, created_at, updated_at, wait_at)
		VALUES (?, ?, 'manual review requested', ?, ?, ?, ?)`, sibID, BabysitNeedsPerson, be.admin.User.ID, now, now, now); err != nil {
		t.Fatal(err)
	}

	root, _ := be.s.prByID(be.ctx, be.s.db.R, ids[0])
	be.s.nudgeStackedChildren(be.ctx, root)
	be.s.bg.Wait()

	// #101 (depth 1) and #160 (within 64-node cap) must wake; #169 (beyond 64-node cap) must stay untouched.
	for _, idx := range []int{1, 60} {
		b, _ := be.s.activeBabysit(be.ctx, be.s.db.R, ids[idx])
		if b == nil || isStackedParentHoldWait(b.Wait) {
			t.Fatalf("expected descendant #%d within BFS bound to wake, got %+v", 100+idx, b)
		}
	}
	tail, _ := be.s.activeBabysit(be.ctx, be.s.db.R, ids[69])
	if tail == nil || !isStackedParentHoldWait(tail.Wait) {
		t.Fatalf("expected tail node #169 beyond 64-node BFS bound to remain untouched, got %+v", tail)
	}
	sib, _ := be.s.activeBabysit(be.ctx, be.s.db.R, sibID)
	if sib == nil || sib.State != BabysitNeedsPerson || sib.Wait != "manual review requested" {
		t.Fatalf("expected non-held sibling #200 to remain untouched by nudgeStackedChildren, got %+v", sib)
	}

	// 2. Cycle A <-> B terminates cleanly without looping.
	resCA, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
		(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, ci_sha, armed_at, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 201, 'Cycle A', 'draft', 'feat/nc-b', 'feat/nc-a', 'sha', 'https://forge/me/app/pulls/201', 'alice', 'passed', 'sha', ?, ?, ?, ?)`,
		be.f.ID, now, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	caID, _ := resCA.LastInsertId()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests
		(forge_id, repo, number, title, state, base_ref, head_ref, head_sha, url, author, ci_state, ci_sha, armed_at, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 202, 'Cycle B', 'draft', 'feat/nc-a', 'feat/nc-b', 'sha', 'https://forge/me/app/pulls/202', 'alice', 'passed', 'sha', ?, ?, ?, ?)`,
		be.f.ID, now, now, now, now); err != nil {
		t.Fatal(err)
	}
	ca, _ := be.s.prByID(be.ctx, be.s.db.R, caID)
	be.s.nudgeStackedChildren(be.ctx, ca)
	be.s.bg.Wait()

	// 3. DB error in prsStackedOn during nudge walk is logged as a warning, not silently dropped (7354.4).
	var logBuf bytes.Buffer
	origLog := be.s.log
	be.s.log = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	defer func() { be.s.log = origLog }()
	if _, err := be.s.db.W.ExecContext(be.ctx, `ALTER TABLE pull_requests RENAME TO pull_requests_away`); err != nil {
		t.Fatal(err)
	}
	be.s.nudgeStackedChildren(be.ctx, root)
	if _, err := be.s.db.W.ExecContext(be.ctx, `ALTER TABLE pull_requests_away RENAME TO pull_requests`); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logBuf.String(), "stacked children") {
		t.Fatalf("expected prsStackedOn error during nudge walk to be logged as warning, got %q", logBuf.String())
	}
}
