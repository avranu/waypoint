package core

import (
	"context"
	"encoding/json"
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

	// Once the candidate has PASSED, even a newly arrived urgent PR or
	// queueHolder waits for the passed candidate to land rather than throwing
	// away completed CI (DeepSeek P1-7).
	pins[0].State = stackPassed
	gotPassed := pinActiveCandidates(orderWithUrgent, pins, 0, false, nil)
	if gotPassed[0].ID != prB.ID || gotPassed[1].ID != prC.ID {
		t.Fatalf("expected passed candidate [B, C] to land first, got [%d, %d]", gotPassed[0].Number, gotPassed[1].Number)
	}
	readyAt := at(1)
	prHolder := mk(50, 5, "sha-h", 1, false)
	prHolder.ReadyAt = readyAt
	prHolder.WipAuto = true
	gotPassedHolder := pinActiveCandidates([]*PullRequest{prHolder, prB, prC}, pins, 0, false, nil)
	if gotPassedHolder[0].ID != prB.ID || gotPassedHolder[1].ID != prC.ID {
		t.Fatalf("expected passed candidate [B, C] ahead of new queueHolder, got [%d, %d]", gotPassedHolder[0].Number, gotPassedHolder[1].Number)
	}

	// Multi-pin union: [B, C] passed + [B, C, D] running must keep D pinned
	// behind C rather than letting older-armed A split [B, C, D] (Muse Ember #5).
	prD := mk(60, 6, "sha-d", 8, false)
	multiPins := []liveCandPin{
		{ID: 99, State: stackPassed, Heads: []stackHead{{PRID: prB.ID, Number: 2, SHA: "sha-b"}, {PRID: prC.ID, Number: 3, SHA: "sha-c"}}},
		{ID: 100, State: stackRunning, Heads: []stackHead{{PRID: prB.ID, Number: 2, SHA: "sha-b"}, {PRID: prC.ID, Number: 3, SHA: "sha-c"}, {PRID: prD.ID, Number: 6, SHA: "sha-d"}}},
	}
	gotMulti := pinActiveCandidates([]*PullRequest{prA, prB, prC, prD}, multiPins, 0, false, nil)
	if len(gotMulti) != 4 || gotMulti[0].ID != prB.ID || gotMulti[1].ID != prC.ID || gotMulti[2].ID != prD.ID || gotMulti[3].ID != prA.ID {
		t.Fatalf("expected multi-pin union [B, C, D, A], got [%d, %d, %d, %d]", gotMulti[0].Number, gotMulti[1].Number, gotMulti[2].Number, gotMulti[3].Number)
	}
}

// TestMergeSpeedPlannerCancelsSupersetAndSuppressesLookaheadOnFailure proves
// the P0 simulator regression + DeepSeek P1-1/P1-2/P1-3 fixes:
// 1. Failing primary [1..4] cancels running lookahead superset [1..8] and immediately bisects to [1..2].
// 2. First failure (pending rerun) does NOT launch a larger speculative lookahead.
// 3. Bisecting [normal, urgent] after [1,2] is tried starts [1] on the NORMAL lane.
// 4. Unsaturated CleanStreak < 4 hedges with [1] + [1..k]; CleanStreak >= 4 runs batch-first [1..k] + lookahead.
func TestMergeSpeedPlannerCancelsSupersetAndSuppressesLookaheadOnFailure(t *testing.T) {
	entries := []lineEntry{e(1), e(2), e(3), e(4), e(5), e(6), e(7), e(8)}

	// 1. Primary [1..4] fails (already reran) while lookahead [1..8] is running.
	c4 := cand(10, candFailed, 1, 2, 3, 4)
	c4.Reran = true
	c8 := cand(11, candRunning, 1, 2, 3, 4, 5, 6, 7, 8)
	acts := planLine(lineSnap{Entries: entries, BatchDepth: 4, CleanStreak: 4, Cands: []lineCand{c4, c8}})
	var ended10, ended11, startedLen int
	for _, a := range acts {
		if a.Kind == lineEnd && a.Cand == 10 {
			ended10++
		}
		if a.Kind == lineEnd && a.Cand == 11 {
			ended11++
		}
		if a.Kind == lineStart {
			startedLen = len(a.Heads)
		}
	}
	if ended10 != 1 || ended11 != 1 || startedLen != 2 {
		t.Fatalf("expected failed [1..4] to end both 10 & superset 11 and immediately bisect to len=2, got %+v", acts)
	}

	// 2. First failure (Reran=false) queues only lineRerun and NO lookahead start.
	c4First := cand(12, candFailed, 1, 2, 3, 4)
	acts = planLine(lineSnap{Entries: entries, BatchDepth: 4, CleanStreak: 4, Cands: []lineCand{c4First}})
	if len(acts) != 1 || acts[0].Kind != lineRerun || acts[0].Cand != 12 {
		t.Fatalf("expected only lineRerun on first failure with no lookahead, got %+v", acts)
	}

	// 3. Bisecting [normal, urgent] after [1,2] is tried starts [1] on NORMAL lane.
	eu2 := e(2)
	eu2.Urgent = true
	eu := []lineEntry{e(1), eu2}
	acts = planLine(lineSnap{Entries: eu, BatchDepth: 2, Tried: tried([]int{1, 2})})
	if len(acts) != 1 || acts[0].Kind != lineStart || len(acts[0].Heads) != 1 || acts[0].Urgent {
		t.Fatalf("expected normal-lane [1] when bisecting [normal, urgent], got %+v", acts)
	}

	// 4. Adaptive unsaturated modes: CleanStreak=0 hedges [1] + [1..k], CleanStreak=4 runs [1..k] + [1..2k].
	actsHedge := planLine(lineSnap{Entries: entries, BatchDepth: 4, CleanStreak: 0})
	if len(actsHedge) != 2 || len(actsHedge[0].Heads) != 1 || len(actsHedge[1].Heads) != 4 {
		t.Fatalf("expected hedged [1] + [1..4] when CleanStreak=0, got %+v", actsHedge)
	}
	actsClean := planLine(lineSnap{Entries: entries, BatchDepth: 4, CleanStreak: 4})
	if len(actsClean) != 2 || len(actsClean[0].Heads) != 4 || len(actsClean[1].Heads) != 8 {
		t.Fatalf("expected batch-first [1..4] + [1..8] when CleanStreak=4, got %+v", actsClean)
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

	// Verify P0-2 / Muse Ember #4: root admission is read-only (does not set
	// queued_at on child while child's base_ref is still parent's branch), and
	// sweepLines does not ping-pong or kill the candidate.
	if p8After := se.pr(8); p8After.QueuedAt != nil {
		t.Fatalf("expected stacked child queued_at to remain nil while base_ref is parent branch, got %v", p8After.QueuedAt)
	}
	se.s.sweepLines(se.ctx)
	var liveAfterSweep int
	if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT count(*) FROM queue_stacks WHERE ended_at IS NULL`).Scan(&liveAfterSweep); err != nil {
		t.Fatal(err)
	}
	if liveAfterSweep == 0 {
		t.Fatalf("expected live root candidate to survive sweepLines without parent-branch ping-pong")
	}

	// Verify P0-1: retargetStackChildBase preserves/sets queued_at when the
	// child is riding a live candidate on main, so burst landing immediately
	// finds it in main's lineMembers.
	if err := se.s.write(se.ctx, SystemActor(), func(t *tx) error {
		return retargetStackChildBase(se.ctx, t, p8.ID, "main", true, se.clockNow())
	}); err != nil {
		t.Fatal(err)
	}
	p8Retargeted := se.pr(8)
	if p8Retargeted.BaseRef != "main" || p8Retargeted.QueuedAt == nil {
		t.Fatalf("expected retargetStackChildBase(preserveQueue=true) to set base_ref=main and queued_at!=nil, got base=%q queued=%v", p8Retargeted.BaseRef, p8Retargeted.QueuedAt)
	}
	// Restore base_ref for the parent-unsettled invariant check below.
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET base_ref = ?, queued_at = NULL WHERE id = ?`, p7.HeadRef, p8.ID); err != nil {
		t.Fatal(err)
	}

	// Verify P1-4 / Muse Ember #2: explicit non-stack merge_after on another
	// settled PR is NOT waived during stack admission (prevents [A, C, B] deadlock).
	se.draftGreen(head9s, 9)
	p9 := se.pr(9)
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO pr_merge_after(pr_id, after_id, created_at, created_agent) VALUES (?, ?, ?, 'test')`, p8.ID, p9.ID, se.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	reasons, _ := se.s.mergeWaitReasonsForLine(se.ctx, se.pr(8), map[int64]bool{p7.ID: true, p9.ID: true})
	if len(reasons) != 1 || !strings.Contains(reasons[0], "#9") {
		t.Fatalf("expected explicit merge_after #9 NOT to be waived for stacked child #8, got %v", reasons)
	}

	// Verify safety invariant: if parent #7 becomes unsettled (CI fails), child
	// #8 is NOT admitted to main's line on its own (even while unrelated #9 runs).
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET ci_state = ? WHERE id = ?`, CIFailed, p7.ID); err != nil {
		t.Fatal(err)
	}
	se.line()
	if se.s.inLiveCandidate(se.ctx, p8, "main") {
		t.Fatalf("expected stacked child #8 to stay out of root line when parent #7 is unsettled")
	}
}

// TestMergeSpeedStackRootChainWalksMergedParent verifies DeepSeek P1-5:
// when a parent already merged on the forge before retarget completed,
// stackRootChain still resolves the child to the root base (main).
func TestMergeSpeedStackRootChainWalksMergedParent(t *testing.T) {
	be := newBabysitEnv(t)
	now := be.clockNow().UnixMilli()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, url, state, head_ref, base_ref, head_sha, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 220, 'parent', 'https://git.example.com/me/app/pulls/220', 'merged', 'feat-parent', 'main', 'sha-p', ?, ?, ?)`,
		be.f.ID, now, now, now); err != nil {
		t.Fatal(err)
	}
	res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, url, state, head_ref, base_ref, head_sha, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 221, 'child', 'https://git.example.com/me/app/pulls/221', 'draft', 'feat-child', 'feat-parent', 'sha-c', ?, ?, ?)`,
		be.f.ID, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	cid, _ := res.LastInsertId()
	child, err := be.s.prByID(be.ctx, be.s.db.R, cid)
	if err != nil {
		t.Fatal(err)
	}
	if root := be.s.rootLineOf(be.ctx, child); root.base != "main" {
		t.Fatalf("expected rootLineOf(child) to walk through merged parent to main, got %q", root.base)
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

	applied, skipReason, err := be.s.setReconcileMergeAfter(be.ctx, 1, childID, parentID)
	if err != nil {
		t.Fatal(err)
	}
	if applied || !strings.Contains(skipReason, "unarmed") {
		t.Fatalf("expected setReconcileMergeAfter to skip behind unarmed parent with descriptive reason, got applied=%v reason=%q", applied, skipReason)
	}

	// Arm the parent but park its babysit in BabysitNeedsPerson -> still skipped.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET armed_at = ? WHERE id = ?`, now, parentID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits(pr_id, owner_id, state, wait, created_at, updated_at)
		VALUES (?, ?, ?, 'waiting for human', ?, ?)`, parentID, be.admin.User.ID, BabysitNeedsPerson, now, now); err != nil {
		t.Fatal(err)
	}
	applied, skipReason, err = be.s.setReconcileMergeAfter(be.ctx, 1, childID, parentID)
	if err != nil {
		t.Fatal(err)
	}
	if applied || !strings.Contains(skipReason, "waiting for a person") {
		t.Fatalf("expected setReconcileMergeAfter to skip behind needs_person parent with reason, got applied=%v reason=%q", applied, skipReason)
	}

	// Quota-held BabysitWorking parent is also treated as blocked (Muse Ember #3 / DeepSeek P1-6).
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET state = ?, wait = 'round 1: held for Claude quota (paused)' WHERE pr_id = ?`, BabysitWorking, parentID); err != nil {
		t.Fatal(err)
	}
	applied, skipReason, err = be.s.setReconcileMergeAfter(be.ctx, 1, childID, parentID)
	if err != nil {
		t.Fatal(err)
	}
	if applied || !strings.Contains(skipReason, "quota") {
		t.Fatalf("expected setReconcileMergeAfter to skip behind quota-held Working parent, got applied=%v reason=%q", applied, skipReason)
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
	// 7262.23: remove unrelated reasonConflict assertion.
}

// TestAudit7262_RunningAuditOnPassedCandidateGivesWay verifies 7262.1 and 7262.5:
// a running audit shields a stackRunning candidate from mid-CI flap eviction,
// but once the candidate passes (stackPassed/stackReady), lineStandingFor no
// longer skips auditGoingErr so frontGrace expires cleanly and frontGivesWay
// unblocks #8 behind #7 instead of wedging the merge line for 5h-8h.
func TestAudit7262_RunningAuditOnPassedCandidateGivesWay(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	se.step()
	se.line()
	p7 := se.pr(7)
	now := se.clockNow().UnixMilli()

	// Insert a running blocking audit on #7's current head.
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
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO code_audits(project_id, pr_id, pr_number, forge_id, repo, target, ref, title, instructions, prompt, models, owner_id, blocking, status, job_id, created_at, request_key)
		VALUES (?, ?, 7, ?, ?, 'pr', ?, 't', '', '', '[]', ?, 1, 'running', ?, ?, ?)`,
		projID, p7.ID, p7.ForgeID, p7.Repo, p7.HeadSHA, se.admin.User.ID, jobID, now, "pr-audit:7:"+p7.HeadSHA); err != nil {
		t.Fatal(err)
	}

	// Verify 7262.18: unpinned (skipAuditGoing=false) waits on running audit;
	// pinned running candidate (skipAuditGoing=true) survives mid-CI flap.
	var rd PRReadiness
	holdsFalse, err := se.s.reviewHoldsForLine(se.ctx, p7, true, false, &rd)
	if err != nil || len(holdsFalse) == 0 {
		t.Fatalf("expected skipAuditGoing=false to report running audit hold, got holds=%v err=%v", holdsFalse, err)
	}
	holdsTrue, err := se.s.reviewHoldsForLine(se.ctx, p7, true, true, &rd)
	if err != nil || len(holdsTrue) != 0 {
		t.Fatalf("expected skipAuditGoing=true to bypass running audit hold, got holds=%v err=%v", holdsTrue, err)
	}
	goingFalse, _, err := se.s.reviewGoingForLine(se.ctx, p7, false)
	if err != nil || !goingFalse {
		t.Fatalf("expected reviewGoingForLine(false) to report audit going, got %v err=%v", goingFalse, err)
	}
	goingTrue, _, err := se.s.reviewGoingForLine(se.ctx, p7, true)
	if err != nil || goingTrue {
		t.Fatalf("expected reviewGoingForLine(true) to bypass audit going, got %v err=%v", goingTrue, err)
	}

	// Now pass candidate 0 ([7]) while the audit is STILL running.
	se.stackRun(0, CheckSuccess, treeA, "7 "+head7s)
	se.line()

	// Advance clock past frontGrace (15m) + 1m; #7 MUST give way so #8 advances
	// instead of wedging the merge line!
	se.setClock(se.clockNow().Add(frontGrace + time.Minute))
	se.line()
	order := se.lineOrderNumbers()
	if len(order) == 0 || order[0] != 8 {
		t.Fatalf("expected #7 with stalled running audit past frontGrace to give way and let #8 lead, got line order %v", order)
	}
}

// TestAudit7262_UrgentSupersetNotRestartedOnBisectionOrRerun verifies 7262.2 & 7262.4:
//  1. Failing [1..4] while urgent [1..5] is running cancels [1..5] with endBatchSplit
//     (NOT endLineChanged, 7262.4) and bisects to [1..2] instead of immediately
//     restarting [1..5] on the same step (7262.2).
//  2. First failure on [1..4] (pendingRerun) does NOT launch an urgent superset [1..5].
func TestAudit7262_UrgentSupersetNotRestartedOnBisectionOrRerun(t *testing.T) {
	u5 := e(5)
	u5.Urgent = true
	entries := []lineEntry{e(1), e(2), e(3), e(4), u5}

	c4 := cand(10, candFailed, 1, 2, 3, 4)
	c4.Reran = true
	c5 := cand(11, candRunning, 1, 2, 3, 4, 5)
	c5.Urgent = true

	acts := planLine(lineSnap{Entries: entries, BatchDepth: 4, Cands: []lineCand{c4, c5}})
	var end10, end11 string
	var startLens []int
	for _, a := range acts {
		if a.Kind == lineEnd && a.Cand == 10 {
			end10 = a.End
		}
		if a.Kind == lineEnd && a.Cand == 11 {
			end11 = a.End
		}
		if a.Kind == lineStart {
			startLens = append(startLens, len(a.Heads))
		}
	}
	if end10 != endBatchSplit || end11 != endBatchSplit {
		t.Fatalf("expected both failed [1..4] and cancelled superset [1..5] to end with endBatchSplit, got end10=%q end11=%q (%+v)", end10, end11, acts)
	}
	if len(startLens) != 1 || startLens[0] != 2 {
		t.Fatalf("expected bisection start len=2 (not restarting urgent [1..5]), got starts=%v (%+v)", startLens, acts)
	}

	// While [1..4] is on its first failure (pendingRerun), Step 1 must NOT start urgent [1..5].
	c4First := cand(12, candFailed, 1, 2, 3, 4)
	actsRerun := planLine(lineSnap{Entries: entries, BatchDepth: 4, Cands: []lineCand{c4First}})
	if len(actsRerun) != 1 || actsRerun[0].Kind != lineRerun || actsRerun[0].Cand != 12 {
		t.Fatalf("expected only lineRerun while [1..4] reruns (no urgent superset [1..5]), got %+v", actsRerun)
	}
}

// TestAudit7262_PinActiveCandidatesRejectsFragmentedAndTestsTopoAndFixer verifies
// 7262.8 and 7262.21:
//  1. A candidate missing an interior head [A, B(missing), C] or unmerged leading
//     head is NOT a valid pin and must NOT demote an urgent PR.
//  2. topoOK=false rejects pins where a child appears before its parent.
//  3. fixer override on a red base precedes a non-passed running pin.
func TestAudit7262_PinActiveCandidatesRejectsFragmentedAndTestsTopoAndFixer(t *testing.T) {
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
	prA := mk(10, 1, "sha-a", 5, false)
	prC := mk(30, 3, "sha-c", 6, false)
	prU := mk(40, 4, "sha-u", 9, true)
	prF := mk(50, 5, "sha-f", 10, false)

	// 1. Interior missing head B (ID 20) invalidates the passed candidate pin.
	fragPin := []liveCandPin{{
		ID:    99,
		State: stackPassed,
		Heads: []stackHead{
			{PRID: prA.ID, Number: 1, SHA: "sha-a"},
			{PRID: 20, Number: 2, SHA: "sha-b-missing"},
			{PRID: prC.ID, Number: 3, SHA: "sha-c"},
		},
	}}
	gotFrag := pinActiveCandidates([]*PullRequest{prU, prA, prC}, fragPin, 0, false, nil)
	if gotFrag[0].ID != prU.ID {
		t.Fatalf("expected invalidated fragmented pin NOT to suppress urgent PR U, got [%d, %d, %d]", gotFrag[0].Number, gotFrag[1].Number, gotFrag[2].Number)
	}

	// 2. Unmerged leading missing head B also invalidates the pin (no MergedPrefix).
	leadMissing := []liveCandPin{{
		ID:    100,
		State: stackPassed,
		Heads: []stackHead{
			{PRID: 20, Number: 2, SHA: "sha-b-unmerged"},
			{PRID: prC.ID, Number: 3, SHA: "sha-c"},
		},
	}}
	gotLead := pinActiveCandidates([]*PullRequest{prU, prC}, leadMissing, 0, false, nil)
	if gotLead[0].ID != prU.ID {
		t.Fatalf("expected unmerged missing leading head to invalidate pin, got [%d, %d]", gotLead[0].Number, gotLead[1].Number)
	}

	// 3. topoOK=false (7262.21): child C pinned without its parent A ahead of it is rejected.
	badTopo := []liveCandPin{{
		ID:    101,
		State: stackRunning,
		Heads: []stackHead{{PRID: prC.ID, Number: 3, SHA: "sha-c"}},
	}}
	parentOf := map[int64]int64{prC.ID: prA.ID}
	gotTopo := pinActiveCandidates([]*PullRequest{prA, prC}, badTopo, 0, false, parentOf)
	if gotTopo[0].ID != prA.ID || gotTopo[1].ID != prC.ID {
		t.Fatalf("expected topo-invalid pin [C] without parent A to be rejected, got [%d, %d]", gotTopo[0].Number, gotTopo[1].Number)
	}

	// 4. Red-base fixer override (7262.21): fixer F precedes running pin [A, C].
	runPin := []liveCandPin{{
		ID:    102,
		State: stackRunning,
		Heads: []stackHead{{PRID: prA.ID, Number: 1, SHA: "sha-a"}, {PRID: prC.ID, Number: 3, SHA: "sha-c"}},
	}}
	gotFix := pinActiveCandidates([]*PullRequest{prF, prA, prC}, runPin, prF.ID, true, nil)
	if gotFix[0].ID != prF.ID {
		t.Fatalf("expected red-base fixer F to precede running pin [A, C], got [%d, %d, %d]", gotFix[0].Number, gotFix[1].Number, gotFix[2].Number)
	}
}

// TestAudit7262_RenumberStackedChildModifyingParentMigrationNoFalseDuplicate
// verifies 7262.10: when stacked child P2 modifies a migration file added by
// open parent P1 (so !onBase[fp] is true), renumberInputs does NOT add fp to
// P2's Adds and does not trigger a false duplicate clash.
func TestAudit7262_RenumberStackedChildModifyingParentMigrationNoFalseDuplicate(t *testing.T) {
	be := newBabysitEnv(t)
	now := be.clockNow().UnixMilli()
	ins := func(num int, head, base string) *PullRequest {
		res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, url, state, head_ref, base_ref, head_sha, opened_at, created_at, updated_at)
			VALUES (?, 'me/app', ?, 't', 'https://git.example.com/me/app/pulls/1', 'draft', ?, ?, ?, ?, ?, ?)`,
			be.f.ID, num, head, base, "sha-"+head, now, now, now)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		pr, err := be.s.prByID(be.ctx, be.s.db.R, id)
		if err != nil {
			t.Fatal(err)
		}
		pr.files = []string{"internal/db/migrations/0191_foo.sql"}
		pr.filesKnown = true
		return pr
	}
	p1 := ins(301, "feat-parent", "main")
	p2 := ins(302, "feat-child", "feat-parent")

	in, _, sure := be.s.renumberInputs(be.ctx, &renumberTools{}, lineRef{forge: be.f.ID, repo: "me/app", base: "main"},
		[]string{"internal/db/migrations/*.sql"}, map[string]bool{}, nil, map[int64]int{}, []*PullRequest{p1, p2})
	if !sure || len(in) != 2 {
		t.Fatalf("expected sure=true len=2, got sure=%v len=%d", sure, len(in))
	}
	if len(in[0].Adds) != 1 || in[0].Adds[0] != "internal/db/migrations/0191_foo.sql" {
		t.Fatalf("expected parent P1 to own add 0191_foo.sql, got %v", in[0].Adds)
	}
	if len(in[1].Adds) != 0 {
		t.Fatalf("expected stacked child P2 modifying P1's migration NOT to claim duplicate add, got %v", in[1].Adds)
	}
}

// TestAudit7262_QuotaWaitClassifierUnifiedAndDirect verifies 7262.14 & 7262.19:
// isAnyQuotaWait and babysitWaitIndicatesQuota agree across all provider wait
// strings (case-insensitive) and reject non-quota waits.
func TestAudit7262_QuotaWaitClassifierUnifiedAndDirect(t *testing.T) {
	positives := []string{
		"resting for Claude quota: week pace",
		"round 2: held for Claude quota (paused; job #9)",
		"Held for Claude quota: 5h guard",
		"Antigravity's Gemini quota is full; the next round goes after 05:00 UTC",
		"Claude Code and Antigravity quotas are full; the next round goes after 05:00 UTC",
		"OpenCode's usage limit is active; the next round goes after 05:00 UTC",
		"usage limit reached",
		"quota is unknown",
		"ROUND 1: HELD FOR CLAUDE QUOTA",
	}
	for _, w := range positives {
		if !isAnyQuotaWait(w) {
			t.Errorf("isAnyQuotaWait(%q) = false, want true", w)
		}
		if !babysitWaitIndicatesQuota(w) {
			t.Errorf("babysitWaitIndicatesQuota(%q) = false, want true", w)
		}
	}
	negatives := []string{
		"",
		"checks running on abc1234",
		"waiting for audit #7200 to finish",
		"merges after #913, which is still a draft",
		"quiet until 19:54 UTC",
	}
	for _, w := range negatives {
		if isAnyQuotaWait(w) {
			t.Errorf("isAnyQuotaWait(%q) = true, want false", w)
		}
		if babysitWaitIndicatesQuota(w) {
			t.Errorf("babysitWaitIndicatesQuota(%q) = true, want false", w)
		}
	}
}

// TestAudit7262_LineCleanStreakQuery verifies 7262.20: lineCleanStreak counts
// consecutive recent non-conflict merged candidates, stops at the first failed
// row, ignores conflicts, and caps at cleanStreakForBatchFirst.
func TestAudit7262_LineCleanStreakQuery(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	pr := se.pr(7)
	ref := lineOf(pr)
	if got := se.s.lineCleanStreak(se.ctx, ref); got != 0 {
		t.Fatalf("empty history: got %d, want 0", got)
	}
	addRow := func(i int, state string) {
		if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, heads, branch, commit_sha, state, created_at, ended_at)
			VALUES (?, ?, ?, ?, 'x', '[]', ?, ?, ?, 1, ?)`,
			pr.ForgeID, pr.Repo, pr.BaseRef, pr.ID, "wp-queue/main/s"+string(rune('a'+i)), "sha"+string(rune('a'+i)), state, 100+i); err != nil {
			t.Fatal(err)
		}
	}
	addRow(1, stackFailed)
	addRow(2, stackMerged)
	addRow(3, stackConflict) // ignored
	addRow(4, stackMerged)
	if got := se.s.lineCleanStreak(se.ctx, ref); got != 2 {
		t.Fatalf("failed -> merged -> conflict -> merged: got %d, want 2", got)
	}
	addRow(5, stackMerged)
	addRow(6, stackMerged)
	addRow(7, stackMerged)
	if got := se.s.lineCleanStreak(se.ctx, ref); got != cleanStreakForBatchFirst {
		t.Fatalf("5 consecutive merges should cap at %d, got %d", cleanStreakForBatchFirst, got)
	}
}

// TestAudit7262_DoctorLinesPreservesArmedStackedPRInQuietRepo verifies 7262.17:
// when an armed child is stacked on an unarmed parent in a repo with 0 merges
// in 24h, CIDoctor still reports the armed PR under its root base rather than
// silently dropping it.
func TestAudit7262_DoctorLinesPreservesArmedStackedPRInQuietRepo(t *testing.T) {
	be := newBabysitEnv(t)
	now := be.clockNow().UnixMilli()
	// Remove any existing PRs in me/app so main has 0 direct armed PRs and 0 merges.
	if _, err := be.s.db.W.ExecContext(be.ctx, `DELETE FROM pull_requests WHERE repo = 'me/app'`); err != nil {
		t.Fatal(err)
	}
	// Unarmed parent #310 (feat-a -> main), armed child #311 (feat-b -> feat-a).
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, url, state, head_ref, base_ref, head_sha, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 310, 'parent', 'https://git.example.com/me/app/pulls/310', 'draft', 'feat-a', 'main', 'sha-a', ?, ?, ?)`,
		be.f.ID, now, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, url, state, head_ref, base_ref, head_sha, armed_at, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 311, 'child', 'https://git.example.com/me/app/pulls/311', 'draft', 'feat-b', 'feat-a', 'sha-b', ?, ?, ?, ?)`,
		be.f.ID, now, now, now, now); err != nil {
		t.Fatal(err)
	}
	d := &CIDoctor{}
	vis := func(int64, string) (string, bool) { return "APP", true }
	if err := be.s.doctorLines(be.ctx, d, be.clockNow(), vis, map[string]*ciRepoData{}); err != nil {
		t.Fatal(err)
	}
	var foundMain bool
	for _, l := range d.Lines {
		if l.Base == "main" && l.Armed == 1 {
			foundMain = true
		}
		if l.Base == "feat-a" {
			t.Fatalf("ephemeral stack branch feat-a should not be reported as its own line: %+v", l)
		}
	}
	if !foundMain {
		t.Fatalf("expected root line main with Armed=1 for stacked child #311 in quiet repo, got %+v", d.Lines)
	}
}

// TestAudit7262_RetargetPreserveFalseAndAbsentParentWaiver verifies 7262.22.
func TestAudit7262_RetargetPreserveFalseAndAbsentParentWaiver(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	p7 := se.pr(7)
	p8 := se.pr(8)
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET base_ref = ? WHERE id = ?`, p7.HeadRef, p8.ID); err != nil {
		t.Fatal(err)
	}
	// Absent parent (inLine does NOT contain p7.ID): stack wait MUST NOT be waived.
	reasons, _ := se.s.mergeWaitReasonsForLine(se.ctx, se.pr(8), map[int64]bool{99999: true})
	if len(reasons) == 0 || !isStackWait(reasons[0]) {
		t.Fatalf("expected stack wait when parent #7 is absent from inLine, got %v", reasons)
	}
	// preserveQueue=false MUST clear queued_at.
	now := se.clockNow()
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET queued_at = ? WHERE id = ?`, now.UnixMilli(), p8.ID); err != nil {
		t.Fatal(err)
	}
	if err := se.s.write(se.ctx, SystemActor(), func(t *tx) error {
		return retargetStackChildBase(se.ctx, t, p8.ID, "main", false, now)
	}); err != nil {
		t.Fatal(err)
	}
	if got := se.pr(8); got.BaseRef != "main" || got.QueuedAt != nil {
		t.Fatalf("expected preserveQueue=false to set base_ref=main and clear queued_at, got base=%q queued=%v", got.BaseRef, got.QueuedAt)
	}
}

// TestAudit7271_ActiveCandidatePinsFromBatchedMergedPrefix verifies 7271.1:
// activeCandidatePinsFrom derives pins directly from pre-loaded live stacks
// (avoiding a second queue_stacks query in lineGather) and resolves MergedPrefix
// via a single batched pull_requests query while scoping runningHeads strictly
// to stackRunning candidates.
func TestAudit7271_ActiveCandidatePinsFromBatchedMergedPrefix(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	p7 := se.pr(7)
	p8 := se.pr(8)
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged' WHERE id = ?`, p7.ID); err != nil {
		t.Fatal(err)
	}
	live := []*queueStack{
		{ID: 1, State: stackPassed, Heads: []stackHead{{PRID: p7.ID, Number: 7, SHA: p7.HeadSHA}, {PRID: p8.ID, Number: 8, SHA: p8.HeadSHA}}},
		{ID: 2, State: stackRunning, Heads: []stackHead{{PRID: p8.ID, Number: 8, SHA: p8.HeadSHA}}},
	}
	pins, runningHeads := se.s.activeCandidatePinsFrom(se.ctx, live)
	if len(pins) != 2 {
		t.Fatalf("expected 2 pins, got %d", len(pins))
	}
	if pins[0].MergedPrefix != 1 {
		t.Fatalf("expected passed pin MergedPrefix=1 (p7 merged), got %d", pins[0].MergedPrefix)
	}
	if pins[1].MergedPrefix != 0 {
		t.Fatalf("expected running pin MergedPrefix=0 (p8 open), got %d", pins[1].MergedPrefix)
	}
	if runningHeads[p7.ID] != "" || runningHeads[p8.ID] != p8.HeadSHA {
		t.Fatalf("expected runningHeads to contain only running p8, got %v", runningHeads)
	}
}

// TestAudit7278_DoctorReportsStacksChurning verifies 7278.1 / 7262.25:
// CIDoctor emits a stacks_churning finding when a merge line's candidate
// line_changed/batch_split share is high or candidate pass survival regresses,
// and stays silent on a healthy line.
func TestAudit7278_DoctorReportsStacksChurning(t *testing.T) {
	now := time.Date(2026, 12, 29, 17, 0, 0, 0, time.UTC)

	// Unhealthy line: 10 ended candidates, only 2 passed (20%), 6 line_changed/head_added_ahead + 1 batch_split (70% churn).
	bad := &CIDoctor{
		Lines: []CILine{{
			Repo: "me/app", Base: "main", Project: "APP", Merges6h: 2,
			Stacks: CIStackStats{
				Tried:     10,
				Passed:    2,
				Failed:    1,
				Cancelled: 7,
				Reasons: map[string]int{
					endLineChanged:    4,
					endHeadAddedAhead: 2,
					endBatchSplit:     1,
				},
			},
		}},
	}
	doctorFindings(bad, &CIBoard{}, now)
	var found bool
	for _, f := range bad.Findings {
		if f.Kind == "stacks_churning" {
			found = true
			if !strings.Contains(f.Detail, "line_changed") || !strings.Contains(f.Detail, "batch_split") {
				t.Errorf("expected stacks_churning detail to report line_changed and batch_split counts, got %q", f.Detail)
			}
		}
	}
	if !found {
		t.Fatalf("expected stacks_churning finding for high-churn merge line, got %+v", bad.Findings)
	}

	// Healthy line: 8 ended candidates, 7 passed (87%), 1 line_changed (12%) -> no stacks_churning finding.
	good := &CIDoctor{
		Lines: []CILine{{
			Repo: "me/app", Base: "main", Project: "APP", Merges6h: 7,
			Stacks: CIStackStats{
				Tried:     8,
				Passed:    7,
				Cancelled: 1,
				Reasons:   map[string]int{endLineChanged: 1},
			},
		}},
	}
	doctorFindings(good, &CIBoard{}, now)
	for _, f := range good.Findings {
		if f.Kind == "stacks_churning" {
			t.Fatalf("did not expect stacks_churning finding on healthy line, got %+v", f)
		}
	}
}

// TestAudit7319_1_DeadPassedCandidateDoesNotPinAheadOfUrgent verifies 7319.1:
// when a live passed candidate on [#7, #8] is already invalidated by main
// advancing to a new tip outside its chain (candMerged == -1), lineStep must
// end the dead candidate and NOT pin [#7, #8] ahead of a ci-urgent PR #9 (nor
// shield a dead running candidate's members from a running audit).
func TestAudit7319_1_DeadPassedCandidateDoesNotPinAheadOfUrgent(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	se.step()
	se.line()
	// Pass the [7, 8] candidate (in hedged mode, candidate 1 is [7, 8] or candidate 0 is [7]).
	cands := se.stacks()
	batchIdx := -1
	for i, st := range cands {
		if len(st.Heads) == 2 {
			batchIdx = i
			break
		}
	}
	if batchIdx < 0 {
		t.Fatalf("expected 2-head batch candidate, got %+v", cands)
	}
	// Mark [7, 8] as stackPassed in DB (and end any solo [7] so only [7, 8] is live).
	for i, st := range cands {
		if i == batchIdx {
			if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE queue_stacks SET state = ? WHERE id = ?`, stackPassed, st.ID); err != nil {
				t.Fatal(err)
			}
		} else {
			if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE queue_stacks SET state = ?, ended_at = ? WHERE id = ?`, stackCancelled, se.clockNow().UnixMilli(), st.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Mark #9 urgent and settle it on the line BEFORE advancing main outside [7,8]'s chain,
	// so the single se.line() call below sees live passed [7,8] alongside urgent #9 on the new tip.
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET labels = '["ci-urgent"]' WHERE number = 9`); err != nil {
		t.Fatal(err)
	}
	// Advance main outside the candidate's chain so candMerged returns -1, then settle #9.
	se.sg.baseTip = "tip-outside-2"
	se.sg.parents["tip-outside-2"] = []string{"tip-1"}
	se.sg.behind = map[string]bool{head7s: true, head8s: true, head9s: true}
	beforeMade := len(se.made)
	se.draftGreen(head9s, 9)
	se.step()
	se.line()

	// Dead [7, 8] must be ended (endBaseMoved), and newly started candidate(s)
	// must start with urgent #9 at index 0 (NOT pinned [7, 8] ahead of #9).
	if len(se.made) <= beforeMade {
		t.Fatalf("expected a new candidate to start after ending dead [7,8]")
	}
	gotNew := se.madeHeads()[beforeMade:]
	if gotNew[0] != "9" && !strings.HasPrefix(gotNew[0], "9 ") {
		t.Fatalf("dead passed candidate pinned [7,8] ahead of urgent #9! newly started candidates=%v", gotNew)
	}
}

// TestAudit7319_1_DeadRunningCandidateDoesNotShieldAuditHold verifies the second
// half of 7319.1: when a running candidate is already dead (base moved outside
// its chain), its member must NOT be shielded from an active running audit or
// immediately get a brand-new candidate started while the audit is running.
func TestAudit7319_1_DeadRunningCandidateDoesNotShieldAuditHold(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.step()
	se.line()
	if got := se.madeHeads(); len(got) != 1 || got[0] != "7" {
		t.Fatalf("expected initial [7] candidate, got %v", got)
	}
	p7 := se.pr(7)
	now := se.clockNow().UnixMilli()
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
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO code_audits(project_id, pr_id, pr_number, forge_id, repo, target, ref, title, instructions, prompt, models, owner_id, blocking, status, job_id, created_at, request_key)
		VALUES (?, ?, 7, ?, ?, 'pr', ?, 't', 'i', 'p', '[]', ?, 1, 'running', ?, ?, ?)`,
		projID, p7.ID, p7.ForgeID, p7.Repo, p7.HeadSHA, se.admin.User.ID, jobID, now, "pr-audit:7:"+p7.HeadSHA); err != nil {
		t.Fatal(err)
	}
	// Advance main outside the candidate's chain so the running [7] candidate is dead.
	se.sg.baseTip = "tip-outside-dead-running"
	se.sg.parents["tip-outside-dead-running"] = []string{"tip-1"}
	se.sg.behind = map[string]bool{head7s: true}
	beforeMade := len(se.made)
	se.line()

	// Dead candidate must end AND no brand-new candidate may start on #7 while
	// its audit is still running.
	if len(se.made) != beforeMade {
		t.Fatalf("dead running candidate shielded #7 from its running audit and started new candidate(s): %v", se.madeHeads()[beforeMade:])
	}
	if p7After := se.pr(7); p7After.QueuedAt != nil {
		t.Fatalf("expected #7 to drop from line once its running candidate died while audit is running")
	}
}

// TestAudit7319_3_SaturatedUrgentEjectCancelsNonUrgentSuperset verifies 7319.3:
// on lineEject (solo failure or conflict) under saturation, cancelSupersets
// must cancel doomed non-urgent supersets even when the failing/conflicting
// prefix candidate is urgent (because planLine returns early before Step 1).
func TestAudit7319_3_SaturatedUrgentEjectCancelsNonUrgentSuperset(t *testing.T) {
	u1 := e(1)
	u1.Urgent = true
	// Case 1: rerun-exhausted urgent solo front failure + running non-urgent superset under saturation.
	c10 := cand(10, candFailed, 1)
	c10.Reran = true
	c10.Urgent = true
	got := planLine(lineSnap{
		Saturated:  true,
		BatchDepth: 4,
		Entries:    []lineEntry{u1, e(2), e(3)},
		Cands: []lineCand{
			c10,
			cand(11, candRunning, 1, 2, 3),
		},
	})
	var ejected10, ended11 bool
	for _, a := range got {
		if a.Kind == lineEject && a.Cand == 10 {
			ejected10 = true
		}
		if a.Kind == lineEnd && a.Cand == 11 && a.End == endHeadLeftLine {
			ended11 = true
		}
	}
	if !ejected10 || !ended11 {
		t.Fatalf("saturated urgent solo eject must also cancel doomed non-urgent superset 11, got %+v", got)
	}

	// Case 2: urgent conflict on [1,2] + running non-urgent superset [1,2,3] under saturation.
	conf := cand(20, candConflict, 1, 2)
	conf.Urgent = true
	conf.ConflictPR = 20
	got2 := planLine(lineSnap{
		Saturated:  true,
		BatchDepth: 4,
		Entries:    []lineEntry{u1, e(2), e(3)},
		Cands:      []lineCand{conf, cand(21, candRunning, 1, 2, 3)},
	})
	var ejected20, ended21 bool
	for _, a := range got2 {
		if a.Kind == lineEject && a.Cand == 20 {
			ejected20 = true
		}
		if a.Kind == lineEnd && a.Cand == 21 && a.End == endHeadLeftLine {
			ended21 = true
		}
	}
	if !ejected20 || !ended21 {
		t.Fatalf("saturated urgent conflict eject must also cancel doomed non-urgent superset 21, got %+v", got2)
	}
}

// TestAudit7319_4_DoctorLinesFoldsStackedNeedsPersonFindings verifies 7319.4:
// when an ephemeral stack branch is folded into its root merge line, CIDoctor
// preserves NeedsPerson, GaveUp, NoBabysitter, Resting, Unwatched, and Moving
// (so doctorFindings still surfaces needs_person / gave_up / armed_no_babysitter).
func TestAudit7319_4_DoctorLinesFoldsStackedNeedsPersonFindings(t *testing.T) {
	be := newBabysitEnv(t)
	now := be.clockNow().UnixMilli()
	if _, err := be.s.db.W.ExecContext(be.ctx, `DELETE FROM pull_requests WHERE repo = 'me/app'`); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, url, state, head_ref, base_ref, head_sha, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 310, 'parent', 'https://git.example.com/me/app/pulls/310', 'draft', 'feat-a', 'main', 'sha-a', ?, ?, ?)`,
		be.f.ID, now, now, now); err != nil {
		t.Fatal(err)
	}
	res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, url, state, head_ref, base_ref, head_sha, armed_at, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 311, 'child', 'https://git.example.com/me/app/pulls/311', 'draft', 'feat-b', 'feat-a', 'sha-b', ?, ?, ?, ?)`,
		be.f.ID, now, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	childID, _ := res.LastInsertId()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits(pr_id, owner_id, state, wait, created_at, updated_at)
		VALUES (?, ?, ?, 'waiting for human decision', ?, ?)`,
		childID, be.admin.User.ID, BabysitNeedsPerson, now, now); err != nil {
		t.Fatal(err)
	}
	d := &CIDoctor{}
	vis := func(int64, string) (string, bool) { return "APP", true }
	if err := be.s.doctorLines(be.ctx, d, be.clockNow(), vis, map[string]*ciRepoData{}); err != nil {
		t.Fatal(err)
	}
	doctorFindings(d, &CIBoard{}, be.clockNow())
	var sawNeedsPersonLine, sawNeedsPersonFinding bool
	for _, l := range d.Lines {
		if l.Base == "main" && len(l.NeedsPerson) == 1 && l.NeedsPerson[0].Number == 311 {
			sawNeedsPersonLine = true
		}
	}
	for _, f := range d.Findings {
		if f.Kind == "needs_person" && strings.Contains(f.Detail, "#311") {
			sawNeedsPersonFinding = true
		}
	}
	if !sawNeedsPersonLine || !sawNeedsPersonFinding {
		t.Fatalf("expected folded root line main to preserve NeedsPerson #311 and emit needs_person finding; lines=%+v findings=%+v", d.Lines, d.Findings)
	}
}

// TestAudit7319_5_StackRootChainStopsAtHistoricalMergedPR verifies 7319.5:
// stackRootChain must NOT walk through a historical merged PR whose merged_at
// predates the child PR's opened_at (matching withStackWait), while still
// walking through a parent that merged after the child opened.
func TestAudit7319_5_StackRootChainStopsAtHistoricalMergedPR(t *testing.T) {
	be := newBabysitEnv(t)
	t1 := be.clockNow().Add(-2 * time.Hour).UnixMilli()
	t2 := be.clockNow().Add(-1 * time.Hour).UnixMilli()
	t3 := be.clockNow().UnixMilli()

	// Historical merged PR #50 (head_ref='staging', base_ref='main', merged at t1).
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, url, state, head_ref, base_ref, head_sha, opened_at, merged_at, created_at, updated_at)
		VALUES (?, 'me/app', 50, 'old staging', 'https://git.example.com/me/app/pulls/50', 'merged', 'staging', 'main', 'sha-50', ?, ?, ?, ?)`,
		be.f.ID, t1-1000, t1, t1-1000, t1); err != nil {
		t.Fatal(err)
	}
	// New PR #200 targeting 'staging' opened at t2 > t1: must stay on 'staging'.
	res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, url, state, head_ref, base_ref, head_sha, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 200, 'fix staging', 'https://git.example.com/me/app/pulls/200', 'open', 'fix-staging', 'staging', 'sha-200', ?, ?, ?)`,
		be.f.ID, t2, t2, t2)
	if err != nil {
		t.Fatal(err)
	}
	p200ID, _ := res.LastInsertId()
	p200, err := be.s.prByID(be.ctx, be.s.db.R, p200ID)
	if err != nil {
		t.Fatal(err)
	}
	if root := be.s.rootLineOf(be.ctx, p200); root.base != "staging" {
		t.Fatalf("expected rootLineOf(#200) = staging (not walking historical merged #50), got %q", root.base)
	}

	// Positive control: PR #201 stacked on 'feat-parent' that merged at t3 > t2 (after #201 opened) MUST still resolve to 'main'.
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, url, state, head_ref, base_ref, head_sha, opened_at, merged_at, created_at, updated_at)
		VALUES (?, 'me/app', 51, 'parent merged late', 'https://git.example.com/me/app/pulls/51', 'merged', 'feat-parent', 'main', 'sha-51', ?, ?, ?, ?)`,
		be.f.ID, t1, t3, t1, t3); err != nil {
		t.Fatal(err)
	}
	res2, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, url, state, head_ref, base_ref, head_sha, opened_at, created_at, updated_at)
		VALUES (?, 'me/app', 201, 'stacked child', 'https://git.example.com/me/app/pulls/201', 'open', 'feat-child', 'feat-parent', 'sha-201', ?, ?, ?)`,
		be.f.ID, t2, t2, t2)
	if err != nil {
		t.Fatal(err)
	}
	p201ID, _ := res2.LastInsertId()
	p201, err := be.s.prByID(be.ctx, be.s.db.R, p201ID)
	if err != nil {
		t.Fatal(err)
	}
	if root := be.s.rootLineOf(be.ctx, p201); root.base != "main" {
		t.Fatalf("expected rootLineOf(#201) = main when parent merged after child opened, got %q", root.base)
	}
}

// TestAudit7319_6_StacksChurningIgnoresBaseRedAndHeadMoved verifies 7319.6:
// stacksChurning must NOT emit a false-positive "0% line_changed/batch_split"
// stacks_churning finding when candidates only ended due to base_red or
// author pushes (head_moved).
func TestAudit7319_6_StacksChurningIgnoresBaseRedAndHeadMoved(t *testing.T) {
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		reasons map[string]int
	}{
		{name: "base_red only", reasons: map[string]int{endBaseRed: 6}},
		{name: "head_moved only", reasons: map[string]int{endHeadMoved: 6}},
	} {
		d := &CIDoctor{
			Lines: []CILine{{
				Repo: "me/app", Base: "main", Project: "APP",
				Stacks: CIStackStats{
					Tried:     6,
					Passed:    0,
					Cancelled: 6,
					Reasons:   tc.reasons,
				},
			}},
		}
		doctorFindings(d, &CIBoard{}, now)
		for _, f := range d.Findings {
			if f.Kind == "stacks_churning" {
				t.Fatalf("%s: did not expect stacks_churning finding, got %+v", tc.name, f)
			}
		}
	}
}

// TestAudit7319_7_LineGatherUpdatesFixerAndPreservesTipStale verifies 7319.7:
// when pinning changes order[0] in lineGather, TipStale from an earlier tip
// change must not be clobbered, and when ls.tip != askedTip, the recomputed
// fixer must propagate to pinActiveCandidates and FrontFixes.
func TestAudit7319_7_LineGatherUpdatesFixerAndPreservesTipStale(t *testing.T) {
	se := newStackEnv(t)
	se.draftGreen(head7s, 5)
	se.draftGreen(head8s, 7)
	se.draftGreen(head9s, 9)
	se.step()
	se.line()
	// Ensure a live running candidate exists on [8] (so pinning wants to move #8 ahead of #7).
	p7 := se.pr(7)
	p8 := se.pr(8)
	p9 := se.pr(9)
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE queue_stacks SET state = ?, ended_at = ? WHERE ended_at IS NULL`, stackCancelled, se.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal([]stackHead{{PRID: p8.ID, Number: 8, SHA: p8.HeadSHA}})
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, heads, branch, commit_sha, state, created_at)
		VALUES (?, ?, 'main', ?, ?, ?, 'wp-queue/main/8-pin', '5ac999', ?, ?)`,
		p8.ForgeID, p8.Repo, p8.ID, cmp(se.sg.baseTip, "tip-1"), string(raw), stackRunning, se.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	// Make #7 fail behindBase? Instead, make tip change between asked (#7) and front (#9)
	// by setting #7 conflict-ahead so front becomes #9, and make base red on tip-2 with #9 fixing it.
	// Simpler direct behavioral check: mark base red on tip-2 with #9 fixing it, and advance
	// se.sg.baseTip on the 2nd BehindBase call (after asked=#7 read tip-1, front=#8 reads tip-2).
	tipCalls := 0
	se.sg.baseTip = "tip-1"
	se.sg.behind = map[string]bool{head7s: true, head8s: true, head9s: true}
	// Mark #7 as ready-to-conflict-ahead is complex; instead mark #7 as behind with an older
	// conflict_ahead row? No, #7 is index 0 so lineConflictAhead skips i==0.
	// Make #9 urgent so lineOrder puts #9 at index 0 (front != asked, since asked was #7 from lineSort(keep, 0) wait:
	// lineSort(keep, 0) puts urgent #9 first, so asked == #9!).
	// To get front != asked: make tip-1 red and #9 fix tip-1! Then asked = #7 (lineSort(keep,0)),
	// lineOrder(keep, tip-1) puts fixer #9 at index 0 (front = #9 != asked = #7)!
	// Then on BehindBase for front (#9), baseTip is already tip-2 (ls.tip != askedTip) where #7 is the fixer!
	_ = tipCalls
	_ = p7
	_ = p9
	// Record failing check on tip-1 and tip-2 via se.sg.checks so baseFailingAt sees baseRed on both tips.
	se.sg.checks["tip-1"] = []CommitCheck{{Name: "ci / lint (push)", State: CheckFailed}}
	se.sg.checks["tip-2"] = []CommitCheck{{Name: "ci / lint (push)", State: CheckFailed}}
	se.sg.checks[head9s] = []CommitCheck{{Name: "ci / lint (pull_request)", State: CheckSuccess, Description: "Successful in 1m"}}
	se.sg.checks[head7s] = []CommitCheck{{Name: "ci / lint (pull_request)", State: CheckSuccess, Description: "Successful in 1m"}}
	se.sg.setContainsFn(func(sha, headSHA string) (bool, error) {
		return (sha == "tip-1" && headSHA == head9s) || (sha == "tip-2" && headSHA == head7s), nil
	})
	defer se.sg.setContainsFn(nil)
	// On the 1st BehindBase call (asked=#7) return tip-1; on the 2nd (front=#9)
	// and subsequent calls return tip-2 via shipForge.tipThen.
	se.sg.tipReads = 0
	se.sg.baseTip = "tip-1"
	se.sg.tipThen = "tip-2"
	// Keep the running pin on [8] anchored on tip-2 so it remains valid after
	// lineCands validation (7319.1) and exercises pinActiveCandidates changing order[0].
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE queue_stacks SET base_sha = 'tip-2' WHERE branch = 'wp-queue/main/8-pin'`); err != nil {
		t.Fatal(err)
	}

	ls, err := se.s.lineGather(se.ctx, lineOf(p7))
	if err != nil {
		t.Fatal(err)
	}
	// On tip-2, #7 is the fixer (order[0] became #7 != front #9), so TipStale MUST remain true
	// even if pinActiveCandidates moves #8 to order[0].
	if !ls.snap.TipStale {
		t.Fatalf("expected TipStale=true to be preserved when tip changed from tip-1 to tip-2 and fixer changed order[0] (even after pinning), got TipStale=false (order=%v)", ls.order)
	}
	// Also verify fixer was updated to #7 on tip-2 (not stale #9 from tip-1):
	// since #7 is the red-base fixer on tip-2, pinActiveCandidates must put #7 ahead of running pin #8!
	if len(ls.order) == 0 || ls.order[0].Number != 7 {
		t.Fatalf("expected recomputed tip-2 fixer #7 to stay at order[0] ahead of running pin #8 (not stale tip-1 fixer #9), got order[0]=#%d", ls.order[0].Number)
	}
}
