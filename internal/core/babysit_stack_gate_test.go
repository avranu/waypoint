package core

import (
	"strings"
	"testing"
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
