package core

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestMergeSpeedPinActiveCandidatesPreventsArmedAtPreemption verifies that
// once a candidate is running on [B, C], a newly settled older-armed normal PR
// A queues behind [B, C] instead of preempting index 0 and cancelling in-flight
// CI, while a ci-urgent PR still preempts a non-urgent running candidate.
func TestMergeSpeedPinActiveCandidatesPreventsArmedAtPreemption(t *testing.T) {
	at := func(m int) *time.Time {
		v := time.Date(2026, 12, 29, 10, m, 0, 0, time.UTC)
		return &v
	}
	mk := func(id int64, num int, sha string, armedMin int, urgent bool) *PullRequest {
		p := &PullRequest{ID: id, Number: num, HeadSHA: sha, State: "draft", ArmedAt: at(armedMin)}
		if urgent {
			p.Labels = []string{CIUrgentLabel}
		}
		return p
	}
	prA := mk(10, 1, "sha-a", 1, false) // older armed, settled later
	prB := mk(20, 2, "sha-b", 5, false)
	prC := mk(30, 3, "sha-c", 6, false)
	prU := mk(40, 4, "sha-u", 9, true) // newly arrived ci-urgent

	// lineSort puts older-armed A ahead of B and C.
	order := []*PullRequest{prA, prB, prC}
	pins := []liveCandPin{{
		ID:    99,
		State: stackRunning,
		Heads: []stackHead{
			{PRID: prB.ID, Number: prB.Number, SHA: prB.HeadSHA},
			{PRID: prC.ID, Number: prC.Number, SHA: prC.HeadSHA},
		},
	}}

	got := pinActiveCandidates(order, pins, 0, false, nil)
	if len(got) != 3 || got[0].ID != prB.ID || got[1].ID != prC.ID || got[2].ID != prA.ID {
		t.Fatalf("expected pinned [B, C, A], got [%d, %d, %d]", got[0].Number, got[1].Number, got[2].Number)
	}

	// A ci-urgent PR not covered by a non-urgent running candidate still takes
	// precedence ahead of the non-urgent running pin.
	orderWithUrgent := []*PullRequest{prU, prA, prB, prC}
	gotU := pinActiveCandidates(orderWithUrgent, pins, 0, false, nil)
	if len(gotU) != 4 || gotU[0].ID != prU.ID || gotU[1].ID != prB.ID || gotU[2].ID != prC.ID || gotU[3].ID != prA.ID {
		t.Fatalf("expected [U, B, C, A], got [%d, %d, %d, %d]", gotU[0].Number, gotU[1].Number, gotU[2].Number, gotU[3].Number)
	}

	// Once the candidate has PASSED, even a newly arrived urgent PR waits for
	// the passed candidate to land rather than throwing away a completed run.
	pins[0].State = stackPassed
	gotPassed := pinActiveCandidates(orderWithUrgent, pins, 0, false, nil)
	if gotPassed[0].ID != prB.ID || gotPassed[1].ID != prC.ID {
		t.Fatalf("expected passed candidate [B, C] to land first, got [%d, %d]", gotPassed[0].Number, gotPassed[1].Number)
	}
}

// TestMergeSpeedBinaryBisectionOnBatchFailure verifies that an 8-PR batch
// failure bisects logarithmically (8 -> 4 -> 2 -> 1) instead of collapsing
// straight to 2 or 1, and skips already-tried prefixes cleanly.
func TestMergeSpeedBinaryBisectionOnBatchFailure(t *testing.T) {
	entries := []lineEntry{e(1), e(2), e(3), e(4), e(5), e(6), e(7), e(8)}
	c8 := cand(10, candFailed, 1, 2, 3, 4, 5, 6, 7, 8)
	c8.Reran = true
	acts := planLine(lineSnap{Entries: entries, BatchDepth: 8, Cands: []lineCand{c8}})
	if len(acts) != 2 || acts[0].Kind != lineEnd || acts[0].End != endBatchSplit || acts[1].Kind != lineStart || len(acts[1].Heads) != 4 {
		t.Fatalf("step 1 (8->4): got %+v", acts)
	}
	c4 := cand(11, candFailed, 1, 2, 3, 4)
	c4.Reran = true
	acts = planLine(lineSnap{Entries: entries, BatchDepth: 4, Tried: tried([]int{1, 2, 3, 4, 5, 6, 7, 8}), Cands: []lineCand{c4}})
	if len(acts) != 2 || acts[0].Kind != lineEnd || acts[0].End != endBatchSplit || acts[1].Kind != lineStart || len(acts[1].Heads) != 2 {
		t.Fatalf("step 2 (4->2): got %+v", acts)
	}
	c2 := cand(12, candFailed, 1, 2)
	c2.Reran = true
	acts = planLine(lineSnap{Entries: entries, BatchDepth: 2, Tried: tried([]int{1, 2, 3, 4, 5, 6, 7, 8}, []int{1, 2, 3, 4}), Cands: []lineCand{c2}})
	if len(acts) != 2 || acts[0].Kind != lineEnd || acts[0].End != endBatchSplit || acts[1].Kind != lineStart || len(acts[1].Heads) != 1 {
		t.Fatalf("step 3 (2->1): got %+v", acts)
	}
}

type failingContainsForge struct {
	ForgeUpToDate
}

func (failingContainsForge) Contains(context.Context, *Forge, string, string, string) (bool, error) {
	return false, errors.New("transient forge 502")
}

// TestMergeSpeedStaleBaseReadFailsClosedOnError proves that a transient forge
// error on Contains right after Waypoint merged treats the tip read as stale
// (fail closed) rather than fresh, preventing premature cancellation of
// surviving multi-head candidates.
func TestMergeSpeedStaleBaseReadFailsClosedOnError(t *testing.T) {
	be := newBabysitEnv(t)
	pr := &PullRequest{ForgeID: be.f.ID, Repo: "me/app", BaseRef: "main"}
	be.s.noteMerged(pr, "new-merge-sha")

	if !be.s.staleBaseRead(be.ctx, failingContainsForge{}, be.f, pr, "old-tip-sha") {
		t.Fatalf("expected staleBaseRead to fail closed (return true) when Contains errors within staleReadWait")
	}
}

// TestMergeSpeedRunningCandidateSurvivesAuditFlap verifies that when a PR is
// already riding a live candidate at unchanged HeadSHA, a background audit
// flipping queued->running does NOT evict the PR from the merge line, whereas
// a finished audit with an open critical/high finding STILL evicts it.
func TestMergeSpeedRunningCandidateSurvivesAuditFlap(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.step()
	se.line()
	if got := se.madeHeads(); len(got) != 1 || got[0] != "7" {
		t.Fatalf("expected 1 running candidate for #7, got %v", got)
	}
	p7 := se.pr(7)
	now := se.clockNow().UnixMilli()

	// Simulate a background audit job transitioning queued -> running while
	// #7 is already riding its live candidate at unchanged HeadSHA.
	res, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO runner_jobs(owner_id, kind, state, timeout, started_at, created_at, input)
		VALUES (?, ?, 'running', 3600, ?, ?, '{}')`, se.admin.User.ID, JobAudit, now, now)
	if err != nil {
		t.Fatal(err)
	}
	jobID, _ := res.LastInsertId()
	var projID int64
	if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT id FROM projects LIMIT 1`).Scan(&projID); err != nil {
		t.Fatal(err)
	}
	res, err = se.s.db.W.ExecContext(se.ctx, `INSERT INTO code_audits(project_id, pr_id, pr_number, forge_id, repo, target, ref, title, instructions, prompt, models, owner_id, blocking, status, job_id, created_at, request_key)
		VALUES (?, ?, 7, ?, ?, 'pr', ?, 't', '', '', '[]', ?, 1, 'running', ?, ?, ?)`,
		projID, p7.ID, p7.ForgeID, p7.Repo, p7.HeadSHA, se.admin.User.ID, jobID, now, "pr-audit:7:"+p7.HeadSHA)
	if err != nil {
		t.Fatal(err)
	}
	auditID, _ := res.LastInsertId()

	// Stepping the line must keep the running candidate alive (no audit flap drop).
	se.line()
	var live int
	if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT count(*) FROM queue_stacks WHERE ended_at IS NULL`).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 1 {
		t.Fatalf("expected running candidate to survive queued->running audit flap, live=%d", live)
	}

	// Once that audit FINISHES with an open critical finding, reviewHolds MUST
	// evict the PR and cancel the candidate.
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE code_audits SET status = 'done', finished_at = ? WHERE id = ?`, now, auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE runner_jobs SET state = 'done', finished_at = ? WHERE id = ?`, now, jobID); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state)
		VALUES (?, 1, 'SQL injection', 'a.go', 10, 'critical', 'unsanitized input', 'open')`, auditID); err != nil {
		t.Fatal(err)
	}
	se.line()
	if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT count(*) FROM queue_stacks WHERE ended_at IS NULL`).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 0 {
		t.Fatalf("expected finished critical audit finding to evict PR and end candidate, live=%d", live)
	}
}

// TestMergeSpeedStackedPRRidesRootLine verifies WP-ADR153 pt 3: a settled
// stacked PR #8 (base_ref = #7's head branch) enters main's merge line behind
// #7 and rides ONE combined candidate [#7, #8], while staying excluded if #7
// becomes unsettled.
func TestMergeSpeedStackedPRRidesRootLine(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	p7 := se.pr(7)
	p8 := se.pr(8)
	// Stack #8 directly onto #7's head branch and clear its queued_at (just
	// like babysitStepHeld previously did for stacked PRs).
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET base_ref = ?, queued_at = NULL WHERE id = ?`, p7.HeadRef, p8.ID); err != nil {
		t.Fatal(err)
	}
	se.step()
	se.line()
	got := se.madeHeads()
	if len(got) == 0 || got[len(got)-1] != "7,8" {
		t.Fatalf("expected combined root+stacked candidate ending in 7,8, got %v", got)
	}

	// Verify safety invariant: if parent #7 becomes unsettled (CI fails), child
	// #8 is NOT admitted to main's line on its own.
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET ci_state = ? WHERE id = ?`, CIFailed, p7.ID); err != nil {
		t.Fatal(err)
	}
	se.line()
	var live int
	if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT count(*) FROM queue_stacks WHERE ended_at IS NULL`).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 0 {
		t.Fatalf("expected stacked child to stay out of root line when parent is unsettled, live=%d", live)
	}
}

// TestMergeSpeedOverlapReconcileSkipsBlockedParent verifies that automatic
// overlap reconciliation refuses to set merge_after placing an armed, CI-green
// PR behind an unarmed or needs_person parent.
func TestMergeSpeedOverlapReconcileSkipsBlockedParent(t *testing.T) {
	be := newBabysitEnv(t)
	now := be.clockNow().UnixMilli()
	insPR := func(num int, head, ciState string, armed bool) int64 {
		var armedAt any
		if armed {
			armedAt = now
		}
		res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, url, state, head_ref, base_ref, head_sha, ci_sha, ci_state, armed_at, opened_at, created_at, updated_at)
			VALUES (?, 'me/app', ?, 'PR', 'https://git.example.com/me/app/pulls/1', 'draft', ?, 'main', ?, ?, ?, ?, ?, ?, ?)`,
			be.f.ID, num, head, "sha-"+head, "sha-"+head, ciState, armedAt, now, now, now)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	parentID := insPR(110, "br-parent", CIPassed, false) // unarmed parent
	childID := insPR(111, "br-child", CIPassed, true)    // armed + green child

	applied, err := be.s.setReconcileMergeAfter(be.ctx, 1, childID, parentID)
	if err != nil {
		t.Fatal(err)
	}
	if applied {
		t.Fatalf("expected setReconcileMergeAfter to skip freezing armed+green child behind unarmed parent")
	}

	// Arm the parent but park its babysit in BabysitNeedsPerson -> still skipped.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET armed_at = ? WHERE id = ?`, now, parentID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits(pr_id, owner_id, state, wait, created_at, updated_at)
		VALUES (?, ?, ?, 'waiting for human', ?, ?)`, parentID, be.admin.User.ID, BabysitNeedsPerson, now, now); err != nil {
		t.Fatal(err)
	}
	applied, err = be.s.setReconcileMergeAfter(be.ctx, 1, childID, parentID)
	if err != nil {
		t.Fatal(err)
	}
	if applied {
		t.Fatalf("expected setReconcileMergeAfter to skip freezing armed+green child behind needs_person parent")
	}
}

// TestMergeSpeedOpenPRsOnIncludesStackedDescendants verifies that renumberPass
// PR discovery walks stacked descendants rooted at a base in topological order.
func TestMergeSpeedOpenPRsOnIncludesStackedDescendants(t *testing.T) {
	be := newBabysitEnv(t)
	now := be.clockNow().UnixMilli()
	ins := func(num int, head, base string) {
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, url, state, head_ref, base_ref, head_sha, opened_at, created_at, updated_at)
			VALUES (?, 'me/app', ?, 't', 'https://git.example.com/me/app/pulls/1', 'draft', ?, ?, 'sha', ?, ?, ?)`,
			be.f.ID, num, head, base, now, now, now); err != nil {
			t.Fatal(err)
		}
	}
	ins(200, "feat-1", "main")
	ins(201, "feat-2", "feat-1")
	ins(202, "feat-3", "feat-2")

	got, err := be.s.openPRsOn(be.ctx, lineRef{forge: be.f.ID, repo: "me/app", base: "main"})
	if err != nil {
		t.Fatal(err)
	}
	// Find our 3 PRs in order (env may already have an earlier PR).
	var nums []int
	for _, p := range got {
		if p.Number >= 200 {
			nums = append(nums, p.Number)
		}
	}
	if len(nums) != 3 || nums[0] != 200 || nums[1] != 201 || nums[2] != 202 {
		t.Fatalf("expected topological [200, 201, 202], got %v", nums)
	}
}

// TestMergeSpeedIsEphemeralStackBranch verifies that ephemeral open-PR head
// branches are detected so CIDoctor skips reporting them as independent stalled
// merge lines while keeping main reported.
func TestMergeSpeedIsEphemeralStackBranch(t *testing.T) {
	be := newBabysitEnv(t)
	now := be.clockNow().UnixMilli()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, url, state, head_ref, base_ref, head_sha, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 210, 'parent', 'https://git.example.com/me/app/pulls/210', 'draft', 't3/feature-a', 'main', 'sha', ?, ?, ?)`,
		be.f.ID, now, now, now); err != nil {
		t.Fatal(err)
	}
	if !be.s.isEphemeralStackBranch(be.ctx, lineRef{forge: be.f.ID, repo: "me/app", base: "t3/feature-a"}) {
		t.Fatalf("expected t3/feature-a to be identified as an ephemeral stacked branch")
	}
	if be.s.isEphemeralStackBranch(be.ctx, lineRef{forge: be.f.ID, repo: "me/app", base: "main"}) {
		t.Fatalf("expected main NOT to be identified as an ephemeral stacked branch")
	}
}

// TestMergeSpeedNotePoolSaturationUsesPoolCapacity verifies that when runner
// capacity is reported and all slots are busy with waiting jobs, the forge is
// immediately marked saturated without waiting poolSatWait.
func TestMergeSpeedNotePoolSaturationUsesPoolCapacity(t *testing.T) {
	be := newBabysitEnv(t)
	now := be.clockNow()
	snap := &ciSnapshot{
		at: now,
		repos: []*ciRepoData{{
			ref:    ciRepoRef{forge: &Forge{ID: 7}, repo: "me/app"},
			active: []ActionRun{{ID: 1, Created: now}},
			jobs: map[int64][]ActionJob{
				1: {
					{ID: 11, Name: "job1", Status: "running"},
					{ID: 12, Name: "job2", Status: "running"},
					{ID: 13, Name: "job3", Status: "waiting"},
				},
			},
		}},
		pools: map[int64][]CIPoolRunner{
			7: {{Name: "r1", Capacity: 2}},
		},
	}
	be.s.notePoolSaturation(snap)
	if !be.s.poolSaturated(be.ctx, 7) {
		t.Fatalf("expected forge 7 with 2/2 busy and 1 waiting job to be marked saturated immediately")
	}
	snap.pools[7] = []CIPoolRunner{{Name: "r1", Capacity: 4}}
	be.s.notePoolSaturation(snap)
	if be.s.poolSaturated(be.ctx, 7) {
		t.Fatalf("expected forge 7 with 2/4 busy and fresh waiting job NOT to be saturated")
	}
	if !strings.Contains(reasonConflict("main"), "main") {
		t.Fatal("unexpected reasonConflict")
	}
}
