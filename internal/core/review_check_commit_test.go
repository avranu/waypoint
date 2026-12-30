package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// WP-2120: when a check audit disagrees on C2 and the agent marks the check's
// finding fixed locally before pushing C3, background shipSettledRounds must
// neither ship stale C2 nor interrupt the round, and direct wp ship at C2 must
// hold until a new commit is pushed.
func TestWP2120FixedAfterCheckDoesNotShipStaleCommitWhileWorking(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor log wording typo")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fixed"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for mark check.")
	e.s.Wait()
	checkClaim := e.poll(e.admin, e.box, RunnerPoll{})
	if checkClaim.Job == nil {
		t.Fatal("expected check job on C2")
	}
	e.finishAuditAtSHA(checkClaim.Job, lineageSHA2, "low", "[1.1] Fix missed edge case")
	var checkID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, r1)).Scan(&checkID); err != nil {
		t.Fatal(err)
	}
	checkFull, err := e.s.GetAudit(e.ctx, e.admin, checkID)
	if err != nil || len(checkFull.Findings) != 1 {
		t.Fatalf("check audit = %+v, %v", checkFull, err)
	}
	// Agent wakes up (SessionWorking), marks check finding fixed locally,
	// and has NOT committed/pushed C3 yet (still running tests).
	e.exec(`UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionWorking, e.session)
	e.setClock(e.clockNow().Add(5 * time.Second))
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{checkFull.Findings[0].ID}, State: "fixed", Note: "Fixed edge case locally"}); err != nil {
		t.Fatal(err)
	}
	// Background sweep runs while agent is still working and branch is still C2.
	e.s.shipSettledRounds(e.ctx)
	e.s.Wait()
	if len(e.g.created) != 0 {
		t.Fatalf("shipSettledRounds prematurely opened %d PR(s) on stale C2 after local fix mark", len(e.g.created))
	}
	if r := e.round(r1); r.state != RoundRunning {
		t.Fatalf("round %d state = %s, want running (must not interrupt)", r1, r.state)
	}
	// Direct wp ship still at C2 must hold rather than shipping C2 unverified.
	res, err := e.ship(e.task.Key, ShipAuto, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA2
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Pull != nil || res.Held == "" {
		t.Fatalf("wp ship at unchanged C2 after marking check finding fixed = %+v, want held", res)
	}
}

// WP-2120: after marking a check disagreement fixed, pushing C3 via wp ship
// launches a commit-keyed check audit review-round:<id>:check:<short(C3)>; when
// it agrees on C3, the round advances automatically and pins the PR to C3.
func TestWP2120CommitKeyedCheckAfterWpShipAdvancesAndPinsToC3(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor log wording typo")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fixed"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for mark check.")
	e.s.Wait()
	check1 := e.poll(e.admin, e.box, RunnerPoll{})
	if check1.Job == nil {
		t.Fatal("expected check job #1 on C2")
	}
	e.finishAuditAtSHA(check1.Job, lineageSHA2, "low", "[1.1] Fix missed edge case")
	var check1ID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, r1)).Scan(&check1ID); err != nil {
		t.Fatal(err)
	}
	checkFull, err := e.s.GetAudit(e.ctx, e.admin, check1ID)
	if err != nil || len(checkFull.Findings) != 1 {
		t.Fatalf("check1 = %+v, %v", checkFull, err)
	}
	e.exec(`UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionWorking, e.session)
	e.setClock(e.clockNow().Add(5 * time.Second))
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{checkFull.Findings[0].ID}, State: "fixed", Note: "Fixed edge case in C3"}); err != nil {
		t.Fatal(err)
	}
	// Agent commits & pushes C3 and calls wp ship in the same turn.
	e.g.tips = map[string]string{"wp-1-first": lineageSHA3}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA3}
	res, err := e.ship(e.task.Key, ShipAuto, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA3
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Pull != nil || !strings.Contains(res.Held, "checking") {
		t.Fatalf("wp ship with C3 = %+v, want held for commit-keyed check", res)
	}
	// Verify commit-keyed check audit was created with expected request_key.
	wantKey := fmt.Sprintf("review-round:%d:check:%s", r1, lineageSHA3[:12])
	var check2ID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, wantKey).Scan(&check2ID); err != nil {
		t.Fatalf("expected commit-keyed check %q: %v", wantKey, err)
	}
	e.stopWith("Waiting for C3 check.")
	e.s.Wait()
	check2 := e.poll(e.admin, e.box, RunnerPoll{})
	if check2.Job == nil {
		t.Fatal("expected check job #2 on C3")
	}
	e.finishAuditAtSHA(check2.Job, lineageSHA3, "low")
	e.s.Wait()
	if len(e.g.created) != 1 {
		t.Fatalf("opened %d PRs after clean C3 check, want 1", len(e.g.created))
	}
	if got := e.g.created[0].Head; got != "wp-1-first" {
		t.Errorf("PR head = %q, want wp-1-first", got)
	}
	var prHead string
	var armedAt *int64
	if err := e.s.db.R.QueryRow(`SELECT head_sha, armed_at FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&prHead, &armedAt); err != nil {
		t.Fatal(err)
	}
	if armedAt == nil || !strings.EqualFold(prHead, lineageSHA3) {
		t.Fatalf("PR head_sha = %q armed_at = %v, want armed and pinned to %q", prHead, armedAt, lineageSHA3)
	}
}

// WP-2120: if the agent marks a check disagreement fixed, pushes C3 via git
// push, and Stops without calling wp ship, Waypoint inspects forge tip once
// post-Stop, launches the commit-keyed check on C3 automatically (zero extra
// turn), and opens/arms the PR pinned to C3 when it agrees.
func TestWP2120CommitKeyedCheckAfterGitPushAndStop(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor log wording typo")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fixed"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for mark check.")
	e.s.Wait()
	check1 := e.poll(e.admin, e.box, RunnerPoll{})
	if check1.Job == nil {
		t.Fatal("expected check job #1 on C2")
	}
	e.finishAuditAtSHA(check1.Job, lineageSHA2, "low", "[1.1] Fix missed edge case")
	var check1ID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, r1)).Scan(&check1ID); err != nil {
		t.Fatal(err)
	}
	checkFull, err := e.s.GetAudit(e.ctx, e.admin, check1ID)
	if err != nil || len(checkFull.Findings) != 1 {
		t.Fatalf("check1 = %+v, %v", checkFull, err)
	}
	e.exec(`UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionWorking, e.session)
	e.setClock(e.clockNow().Add(5 * time.Second))
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{checkFull.Findings[0].ID}, State: "fixed", Note: "Pushed fix via git push"}); err != nil {
		t.Fatal(err)
	}
	// Agent pushes C3 directly via git push and ends turn without calling wp ship.
	e.g.tips = map[string]string{"wp-1-first": lineageSHA3}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA3}
	e.stopWith("Fixed and pushed C3.")
	e.s.Wait()
	if len(e.g.created) != 0 {
		t.Fatalf("opened %d PRs before C3 check ran", len(e.g.created))
	}
	wantKey := fmt.Sprintf("review-round:%d:check:%s", r1, lineageSHA3[:12])
	var check2ID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, wantKey).Scan(&check2ID); err != nil {
		t.Fatalf("expected post-Stop commit-keyed check %q: %v", wantKey, err)
	}
	check2 := e.poll(e.admin, e.box, RunnerPoll{})
	if check2.Job == nil {
		t.Fatal("expected check job #2 on C3")
	}
	e.finishAuditAtSHA(check2.Job, lineageSHA3, "low")
	e.s.Wait()
	if len(e.g.created) != 1 {
		t.Fatalf("opened %d PRs after clean C3 check, want 1", len(e.g.created))
	}
	var prHead string
	if err := e.s.db.R.QueryRow(`SELECT head_sha FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&prHead); err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(prHead, lineageSHA3) {
		t.Fatalf("PR head_sha = %q, want %q", prHead, lineageSHA3)
	}
}

// WP-2120: if the agent marks a check disagreement fixed and Stops without
// pushing a new commit, Waypoint does not ship stale C2 and queues one check:
// reminder telling the session its fix wasn't pushed yet.
func TestWP2120UnpushedFixAtStopQueuesSingleReminder(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor log wording typo")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fixed"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for mark check.")
	e.s.Wait()
	check1 := e.poll(e.admin, e.box, RunnerPoll{})
	if check1.Job == nil {
		t.Fatal("expected check job #1 on C2")
	}
	e.finishAuditAtSHA(check1.Job, lineageSHA2, "low", "[1.1] Fix missed edge case")
	var check1ID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, r1)).Scan(&check1ID); err != nil {
		t.Fatal(err)
	}
	checkFull, err := e.s.GetAudit(e.ctx, e.admin, check1ID)
	if err != nil || len(checkFull.Findings) != 1 {
		t.Fatalf("check1 = %+v, %v", checkFull, err)
	}
	e.exec(`UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionWorking, e.session)
	e.setClock(e.clockNow().Add(5 * time.Second))
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{checkFull.Findings[0].ID}, State: "fixed", Note: "Fixed locally"}); err != nil {
		t.Fatal(err)
	}
	// Agent stops WITHOUT pushing C3 (forge tip is still C2).
	e.stopWith("Done.")
	e.s.Wait()
	if len(e.g.created) != 0 {
		t.Fatalf("opened %d PRs when fix wasn't pushed", len(e.g.created))
	}
	if r := e.round(r1); r.state != RoundRunning {
		t.Fatalf("round %d state = %s, want running", r1, r.state)
	}
	var reminded int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND step_key = ?`, e.ag.Session, fmt.Sprintf("check:%d:unpushed", check1ID)).Scan(&reminded); err != nil || reminded != 1 {
		t.Fatalf("unpushed reminder count = %d (err=%v), want 1", reminded, err)
	}
}

// WP-2120: when a check audit disagrees on C2 and the agent rejects all check
// disagreements (zero post-check fixed marks), Waypoint waits while working,
// and after Stop automatically advances on C2 with zero extra wp ship turn.
func TestWP2120CheckResolvedRejectedAutoAdvancesAfterStop(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor log wording typo")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "rejected", Note: "Intentional"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA1}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA1}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA1 })
	e.stopWith("Waiting for mark check.")
	e.s.Wait()
	check1 := e.poll(e.admin, e.box, RunnerPoll{})
	if check1.Job == nil {
		t.Fatal("expected check job #1")
	}
	e.finishAuditAtSHA(check1.Job, lineageSHA1, "low", "[1.1] Typo is still there")
	var check1ID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, r1)).Scan(&check1ID); err != nil {
		t.Fatal(err)
	}
	checkFull, err := e.s.GetAudit(e.ctx, e.admin, check1ID)
	if err != nil || len(checkFull.Findings) != 1 {
		t.Fatalf("check1 = %+v, %v", checkFull, err)
	}
	// Agent rejects the check disagreement while SessionWorking.
	e.exec(`UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionWorking, e.session)
	e.setClock(e.clockNow().Add(5 * time.Second))
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{checkFull.Findings[0].ID}, State: "rejected", Note: "Still intentional"}); err != nil {
		t.Fatal(err)
	}
	// While still working, background sweep must wait (not race mid-turn).
	e.s.shipSettledRounds(e.ctx)
	e.s.Wait()
	if len(e.g.created) != 0 {
		t.Fatalf("shipSettledRounds raced while SessionWorking, opened %d PR(s)", len(e.g.created))
	}
	// Agent ends turn (Stop) without running wp ship again → Waypoint advances automatically!
	e.stopWith("Rejected check disagreement; standing by.")
	e.s.Wait()
	if len(e.g.created) != 1 {
		t.Fatalf("opened %d PRs after Stop with rejected-only check resolution, want 1", len(e.g.created))
	}
	var prHead string
	if err := e.s.db.R.QueryRow(`SELECT head_sha FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&prHead); err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(prHead, lineageSHA1) {
		t.Fatalf("PR head_sha = %q, want %q", prHead, lineageSHA1)
	}
}

// WP-2120: a commit pushed after a check audit finished (whether fixing a
// finding permitted by refuseMarkAfterCheck or pushing extra code) cannot
// bypass check verification through direct wp ship.
func TestWP2120PostCheckPushThroughDirectWpShipCannotSkipCheck(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor log wording typo")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "rejected", Note: "Intentional"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for mark check.")
	e.s.Wait()
	check1 := e.poll(e.admin, e.box, RunnerPoll{})
	if check1.Job == nil {
		t.Fatal("expected check job #1 on C2")
	}
	e.finishAuditAtSHA(check1.Job, lineageSHA2, "low", "[1.1] Typo is real")
	var check1ID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, r1)).Scan(&check1ID); err != nil {
		t.Fatal(err)
	}
	checkFull, err := e.s.GetAudit(e.ctx, e.admin, check1ID)
	if err != nil || len(checkFull.Findings) != 1 {
		t.Fatalf("check1 = %+v, %v", checkFull, err)
	}
	// Agent rejects the check finding, then also marks the original finding
	// fixed (permitted by refuseMarkAfterCheck) and pushes C3 via direct wp ship.
	e.exec(`UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionWorking, e.session)
	e.setClock(e.clockNow().Add(5 * time.Second))
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{checkFull.Findings[0].ID}, State: "rejected", Note: "Re-checked"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Actually fixed in C3"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA3}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA3}
	res, err := e.ship(e.task.Key, ShipAuto, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA3
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Pull != nil || !strings.Contains(res.Held, "checking") {
		t.Fatalf("direct wp ship at C3 after post-check fix = %+v, want held for commit-keyed check on C3", res)
	}
	wantKey := fmt.Sprintf("review-round:%d:check:%s", r1, lineageSHA3[:12])
	var check2ID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, wantKey).Scan(&check2ID); err != nil {
		t.Fatalf("expected commit-keyed check %q: %v", wantKey, err)
	}
}

// WP-2120: resetting the branch head back to an already-cleanly-checked commit
// (A -> B -> A) must reuse the clean check instead of stranding the round as
// "checking" with no running audit.
func TestWP2120RevisitedHeadSHADoesNotStrandRound(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor log wording typo")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fixed in A"}); err != nil {
		t.Fatal(err)
	}
	// Check #1 runs at SHA A (lineageSHA2) and finishes with a disagreement.
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for check A.")
	e.s.Wait()
	checkA := e.poll(e.admin, e.box, RunnerPoll{})
	if checkA.Job == nil {
		t.Fatal("expected check job A")
	}
	e.finishAuditAtSHA(checkA.Job, lineageSHA2, "low", "[1.1] Fix incomplete in A")
	// Check #2 runs at SHA B (lineageSHA3) after agent marks fixed again, and finishes with a disagreement.
	var checkAID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, r1)).Scan(&checkAID); err != nil {
		t.Fatal(err)
	}
	checkAFull, err := e.s.GetAudit(e.ctx, e.admin, checkAID)
	if err != nil || len(checkAFull.Findings) != 1 {
		t.Fatalf("checkA = %+v, %v", checkAFull, err)
	}
	e.exec(`UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionWorking, e.session)
	e.setClock(e.clockNow().Add(5 * time.Second))
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{checkAFull.Findings[0].ID}, State: "fixed", Note: "Try B"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA3}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA3}
	resB, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA3
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil || !strings.Contains(resB.Held, "checking") {
		t.Fatalf("ship at B = %+v, %v", resB, err)
	}
	e.stopWith("Waiting for check B.")
	e.s.Wait()
	checkB := e.poll(e.admin, e.box, RunnerPoll{})
	if checkB.Job == nil {
		t.Fatal("expected check job B")
	}
	e.finishAuditAtSHA(checkB.Job, lineageSHA3, "low", "[1.1] Still bad in B")
	var checkBID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf("review-round:%d:check:%s", r1, lineageSHA3[:12])).Scan(&checkBID); err != nil {
		t.Fatal(err)
	}
	checkBFull, err := e.s.GetAudit(e.ctx, e.admin, checkBID)
	if err != nil || len(checkBFull.Findings) != 1 {
		t.Fatalf("checkB = %+v, %v", checkBFull, err)
	}
	// Agent now resolves B's finding as rejected and resets branch head back to A (lineageSHA2).
	e.exec(`UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionWorking, e.session)
	e.setClock(e.clockNow().Add(5 * time.Second))
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{checkBFull.Findings[0].ID}, State: "rejected", Note: "Reverted to A"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	resA2, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA2
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil {
		t.Fatalf("revisited ship at A: %v", err)
	}
	// Must NOT strand as "checking" with no running job: either a new check job
	// is actually queued, or it opens cleanly using the already-resolved A check.
	if resA2.Pull == nil && strings.Contains(resA2.Held, "checking") {
		var running int
		if err := e.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE purpose = ? AND request_key LIKE ? AND status IN ('queued','running')`,
			AuditCheck, fmt.Sprintf("review-round:%d:check%%", r1)).Scan(&running); err != nil {
			t.Fatal(err)
		}
		if running == 0 {
			t.Fatalf("round stranded on revisited SHA A as 'checking' with 0 running checks: %+v", resA2)
		}
	}
}

// WP-2120: a failed follow-up check request (check_err recorded after an earlier
// finished check) must override the older check so the unchecked head is never
// treated as verified/passed.
func TestWP2120FailedFollowupCheckOverridesEarlierDoneCheck(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor log wording typo")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fix 1"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for check 1.")
	e.s.Wait()
	check1 := e.poll(e.admin, e.box, RunnerPoll{})
	if check1.Job == nil {
		t.Fatal("expected check 1")
	}
	e.finishAuditAtSHA(check1.Job, lineageSHA2, "low")
	r, err := roundByID(e.ctx, e.s.db.R, r1)
	if err != nil || r == nil {
		t.Fatalf("roundByID = %v, %v", r, err)
	}
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	// Before the follow-up check error, reviewedHead pins to check1's C2.
	if pin := e.s.reviewedHead(e.ctx, r, bp); !sameSHA(pin, lineageSHA2) {
		t.Fatalf("reviewedHead before check_err = %q, want %q", pin, lineageSHA2)
	}
	e.setClock(e.clockNow().Add(5 * time.Second))
	// Record a failed follow-up check request AFTER check1 finished.
	e.s.noteCheckNotAsked(e.ctx, r1, errors.New("runner unavailable"))
	if got := e.s.checkDidntRun(e.ctx, r1); got == "" {
		t.Fatal("checkDidntRun ignored newer check_err because earlier check was done")
	}
	if pin := e.s.reviewedHead(e.ctx, r, bp); sameSHA(pin, lineageSHA2) {
		t.Fatalf("reviewedHead still returned old check SHA %q despite newer check_err", pin)
	}
}

// Audit 2800.7: revisiting commit A (SHA2) after a newer check B (SHA3) found
// a problem that the agent marked fixed must NOT reuse check A to bypass
// verification of B's fix.
func TestWP2120RevisitedHeadDoesNotIgnoreNewerCheckFix(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor log wording typo")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fixed in A"}); err != nil {
		t.Fatal(err)
	}
	// Check A on SHA2 agrees cleanly (0 findings).
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for check A.")
	e.s.Wait()
	checkA := e.poll(e.admin, e.box, RunnerPoll{})
	if checkA.Job == nil {
		t.Fatal("expected check job A")
	}
	// Inject a transient forge error on CreatePR so the round stays open for SHA3.
	e.g.createErr = &forgeAPIError{status: 502, body: "temp"}
	e.finishAuditAtSHA(checkA.Job, lineageSHA2, "low")
	e.s.Wait()
	e.g.createErr = nil
	// Clear decision row so we can simulate pushing B (SHA3) before deciding.
	e.exec(`DELETE FROM review_again_decisions WHERE round_id = ?`, r1)
	e.exec(`UPDATE work_log SET state = 'running' WHERE id = ?`, r1)
	e.g.tips = map[string]string{"wp-1-first": lineageSHA3}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA3}
	resB, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA3
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil || !strings.Contains(resB.Held, "checking") {
		t.Fatalf("ship at B = %+v, %v", resB, err)
	}
	e.stopWith("Waiting for check B.")
	e.s.Wait()
	checkB := e.poll(e.admin, e.box, RunnerPoll{})
	if checkB.Job == nil {
		t.Fatal("expected check job B")
	}
	e.finishAuditAtSHA(checkB.Job, lineageSHA3, "high", "[1.1] Broken fix in B")
	var checkBID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf("review-round:%d:check:%s", r1, lineageSHA3[:12])).Scan(&checkBID); err != nil {
		t.Fatal(err)
	}
	checkBFull, err := e.s.GetAudit(e.ctx, e.admin, checkBID)
	if err != nil || len(checkBFull.Findings) != 1 {
		t.Fatalf("checkB = %+v, %v", checkBFull, err)
	}
	// Agent marks B's finding fixed, then ships with HEAD back at SHA2 (A).
	e.exec(`UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionWorking, e.session)
	e.setClock(e.clockNow().Add(5 * time.Second))
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{checkBFull.Findings[0].ID}, State: "fixed", Note: "Fixed B"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	resRevisit, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA2
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil {
		t.Fatalf("revisited ship at A after B fixed: %v", err)
	}
	if resRevisit.Pull != nil || !strings.Contains(resRevisit.Held, "checking") {
		t.Fatalf("revisited ship at A bypassed B's fixed mark by reusing check A: %+v", resRevisit)
	}
}

// Audit 2800.8: reviewFirstAtStop must NOT swallow Stops for done rounds whose
// before_pr already recorded ship_done=true or ship_stop!="".
func TestWP2120StopHookIgnoresShippedOrStoppedDoneRound(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor doc fix")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fixed"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for check.")
	e.s.Wait()
	check1 := e.poll(e.admin, e.box, RunnerPoll{})
	if check1.Job == nil {
		t.Fatal("expected check job")
	}
	e.finishAuditAtSHA(check1.Job, lineageSHA2, "low", "[1.1] Still bad")
	var check1ID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, r1)).Scan(&check1ID); err != nil {
		t.Fatal(err)
	}
	checkFull, err := e.s.GetAudit(e.ctx, e.admin, check1ID)
	if err != nil || len(checkFull.Findings) != 1 {
		t.Fatalf("check1 = %+v, %v", checkFull, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{checkFull.Findings[0].ID}, State: "fixed", Note: "Fixed"}); err != nil {
		t.Fatal(err)
	}
	// Make it a taskless done round with ship_done=true and no decision row.
	e.exec(`UPDATE work_log SET state = 'done', issue_id = NULL, run_id = NULL, before_pr = json_set(before_pr, '$.ship_done', json('true')) WHERE id = ?`, r1)
	x, err := scanSession(e.s.db.R.QueryRow(`SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, e.session), e.s.nowMS())
	if err != nil {
		t.Fatal(err)
	}
	var handled bool
	if err := e.s.write(e.ctx, SystemActor(), func(t *tx) error {
		_, h, err := e.s.reviewFirstAtStop(e.ctx, t, x, &HookEvent{Event: "Stop"}, nil, e.s.nowMS())
		handled = h
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if handled {
		t.Fatal("reviewFirstAtStop swallowed Stop for a done round with ship_done=true")
	}
	// Same when ship_stop is non-empty.
	e.exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.ship_done', json('false'), '$.ship_stop', 'released') WHERE id = ?`, r1)
	if err := e.s.write(e.ctx, SystemActor(), func(t *tx) error {
		_, h, err := e.s.reviewFirstAtStop(e.ctx, t, x, &HookEvent{Event: "Stop"}, nil, e.s.nowMS())
		handled = h
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if handled {
		t.Fatal("reviewFirstAtStop swallowed Stop for a done round with ship_stop!=''")
	}
	// Audit 2808.1 (b): released round (w.reason != '', no decision row, neither ship_done nor ship_stop).
	e.exec(`UPDATE work_log SET reason = 'timed out waiting for fix', before_pr = json_set(before_pr, '$.ship_stop', '') WHERE id = ?`, r1)
	if err := e.s.write(e.ctx, SystemActor(), func(t *tx) error {
		_, h, err := e.s.reviewFirstAtStop(e.ctx, t, x, &HookEvent{Event: "Stop"}, nil, e.s.nowMS())
		handled = h
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if handled {
		t.Fatal("reviewFirstAtStop swallowed Stop for a released done round (reason != '')")
	}
	// Audit 2808.1 (a): wp ship --skip-review opened a PR for the branch without setting ship_done, reason, or a decision row.
	e.exec(`UPDATE work_log SET reason = '' WHERE id = ?`, r1)
	e.exec(`INSERT INTO pull_requests(forge_id, repo, number, title, state, head_ref, base_ref, head_sha, url, created_at, updated_at)
		VALUES ((SELECT id FROM forges LIMIT 1), 'acme/app', 777, 'Skipped review PR', 'open', 'wp-1-first', 'main', ?, 'https://git.example/acme/app/pulls/777', ?, ?)`,
		lineageSHA2, e.s.nowMS(), e.s.nowMS())
	if err := e.s.write(e.ctx, SystemActor(), func(t *tx) error {
		_, h, err := e.s.reviewFirstAtStop(e.ctx, t, x, &HookEvent{Event: "Stop"}, nil, e.s.nowMS())
		handled = h
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if handled {
		t.Fatal("reviewFirstAtStop swallowed Stop for a done round whose PR already opened (--skip-review)")
	}
}

// Audit 2800.9: check-audit lookups must use code_audits_request_key (INDEX
// SEARCH) instead of a full table SCAN on code_audits.
func TestWP2120CheckAuditQueriesUseRequestKeyIndex(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	assertUsesIndex := func(name, query string, args ...any) {
		t.Helper()
		rows, err := e.s.db.R.Query("EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatalf("%s EXPLAIN failed: %v", name, err)
		}
		defer rows.Close()
		var plan []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		joined := strings.Join(plan, "\n")
		if strings.Contains(joined, "SCAN code_audits") || strings.Contains(joined, "SCAN ca") {
			t.Errorf("%s did a full table SCAN on code_audits:\n%s", name, joined)
		}
		if !strings.Contains(joined, "code_audits_request_key") {
			t.Errorf("%s did not use code_audits_request_key:\n%s", name, joined)
		}
	}
	base := fmt.Sprintf(checkAuditKey, 42)
	assertUsesIndex("latestRoundCheckID",
		`SELECT id FROM code_audits WHERE request_key >= ? AND request_key < ? AND (request_key = ? OR request_key >= ?) ORDER BY id DESC LIMIT 1`,
		base, base+";", base, base+":")
	assertUsesIndex("allRoundCheckIDs",
		`SELECT id FROM code_audits WHERE request_key >= ? AND request_key < ? AND (request_key = ? OR request_key >= ?) AND status = ? ORDER BY id ASC`,
		base, base+";", base, base+":", AuditDone)
	assertUsesIndex("againUsefulSQL",
		`SELECT w.id FROM work_log w WHERE w.id = ? AND `+againUsefulSQL,
		42)
}

// Audit 2811.1: if HEAD moved after a done mark check and startRoundCheck finds
// nothing claimable to re-check (e.g. an own-review round that reported 0
// findings), checkMarks must hold instead of accepting the old check's commit.
func TestWP2120MovedHeadAfterEmptyCheckHoldsInsteadOfAcceptingOldCheck(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1 := e.review("Placeholder")
	_, au := e.roundAuditRow(r1)
	e.exec(`DELETE FROM code_audit_findings WHERE audit_id = ?`, au.ID)
	// Record an agreeing done check audit at lineageSHA1 (0 findings on round audit).
	e.exec(`INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, base, purpose, request_key, status, to_sha, created_at, settled_at)
		SELECT project_id, forge_id, owner_id, repo, target, ref, base, ?, ?, ?, ?, ?, ? FROM code_audits WHERE id = ?`,
		AuditCheck, fmt.Sprintf(checkAuditKey, r1), AuditDone, lineageSHA1, e.s.nowMS(), e.s.nowMS(), au.ID)
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	bp.HeadSHA = lineageSHA2
	g := &reviewGate{issueID: e.task.ID, taskPID: e.p.ID, key: e.task.Key, branch: "wp-1-first"}
	_, latestCheck, held, _, _, err := e.s.checkMarks(e.ctx, e.ag, g, *bp, r1, au.ID, true)
	if err != nil {
		t.Fatalf("checkMarks: %v", err)
	}
	if held == "" || latestCheck != 0 {
		t.Fatalf("checkMarks accepted old C1 check for moved C2: latestCheck=%d held=%q", latestCheck, held)
	}
}

// Audit 2811.2: when recheckFixedAfterStop fails to create the commit-keyed
// follow-up check (e.g., RequestAudit errors), it must persist check_err and
// roundCheckState must transition to checkDidnt instead of looping for 2h at
// checkResolvedFixed.
func TestWP2120FailedPostStopRecheckRecordsCheckErrAndTransitionsToCheckDidnt(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor doc typo")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fix 1"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for check 1.")
	e.s.Wait()
	check1 := e.poll(e.admin, e.box, RunnerPoll{})
	if check1.Job == nil {
		t.Fatal("expected check 1")
	}
	e.finishAuditAtSHA(check1.Job, lineageSHA2, "low", "[1.1] Fix incomplete")
	var check1ID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, r1)).Scan(&check1ID); err != nil {
		t.Fatal(err)
	}
	checkFull, err := e.s.GetAudit(e.ctx, e.admin, check1ID)
	if err != nil || len(checkFull.Findings) != 1 {
		t.Fatalf("check1 = %+v, %v", checkFull, err)
	}
	e.exec(`UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionWorking, e.session)
	e.setClock(e.clockNow().Add(5 * time.Second))
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{checkFull.Findings[0].ID}, State: "fixed", Note: "Fix 2"}); err != nil {
		t.Fatal(err)
	}
	// Push C3 on the forge, but make RequestAudit fail for the follow-up check.
	e.g.tips = map[string]string{"wp-1-first": lineageSHA3}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA3}
	e.exec(`CREATE TRIGGER fail_followup_check BEFORE INSERT ON code_audits WHEN NEW.request_key LIKE 'review-round:%:check:%' BEGIN SELECT RAISE(ABORT, 'runner queue full'); END`)
	e.stopWith("Pushed fix 2.")
	e.s.Wait()
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	if bp == nil || !strings.Contains(bp.CheckErr, "runner queue full") || bp.CheckErrAt == 0 {
		t.Fatalf("recheckFixedAfterStop did not record check_err: %+v", bp)
	}
	chk, err := e.s.roundCheckState(e.ctx, e.s.db.R, r1, sonnetID, check1ID)
	if err != nil {
		t.Fatal(err)
	}
	if chk.state != checkDidnt {
		t.Fatalf("roundCheckState = %q after failed follow-up check, want %q", chk.state, checkDidnt)
	}
}

// Audit 2814.2: on a direct wp ship after a post-check fix push, if the
// commit-keyed follow-up check fails to queue, the PR must NOT open silently
// armed — it must set UnarmedReason, set arm_declined=1, and carry the audits.
func TestWP2120DirectShipWithFailedFollowupCheckOpensUnarmedAndCarriesAudits(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor wording typo")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fix 1"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for check 1.")
	e.s.Wait()
	check1 := e.poll(e.admin, e.box, RunnerPoll{})
	if check1.Job == nil {
		t.Fatal("expected check 1")
	}
	e.finishAuditAtSHA(check1.Job, lineageSHA2, "low", "[1.1] Typo still there")
	var check1ID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, r1)).Scan(&check1ID); err != nil {
		t.Fatal(err)
	}
	checkFull, err := e.s.GetAudit(e.ctx, e.admin, check1ID)
	if err != nil || len(checkFull.Findings) != 1 {
		t.Fatalf("check1 = %+v, %v", checkFull, err)
	}
	e.exec(`UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionWorking, e.session)
	e.setClock(e.clockNow().Add(5 * time.Second))
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{checkFull.Findings[0].ID}, State: "fixed", Note: "Fix 2"}); err != nil {
		t.Fatal(err)
	}
	// Make follow-up commit-keyed check insert fail, then direct wp ship at C3.
	e.exec(`CREATE TRIGGER fail_direct_followup_check BEFORE INSERT ON code_audits WHEN NEW.request_key LIKE 'review-round:%:check:%' BEGIN SELECT RAISE(ABORT, 'runner offline'); END`)
	e.g.tips = map[string]string{"wp-1-first": lineageSHA3}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA3}
	res, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA3
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil {
		t.Fatalf("direct ship: %v", err)
	}
	if res.Pull == nil {
		t.Fatalf("expected PR opened on unchecked low fix, got %+v", res)
	}
	if res.UnarmedReason == "" {
		t.Fatalf("direct ship with failed follow-up check left UnarmedReason empty: %+v", res)
	}
	var carried, armDeclined int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE id = ? AND pr_id = ?`, sonnetID, res.Pull.ID).Scan(&carried); err != nil || carried != 1 {
		t.Fatalf("expected round audit carried to PR #%d (carried=%d, err=%v)", res.Pull.ID, carried, err)
	}
	if err := e.s.db.R.QueryRow(`SELECT arm_declined FROM pull_requests WHERE id = ?`, res.Pull.ID).Scan(&armDeclined); err != nil || armDeclined != 1 {
		t.Fatalf("expected arm_declined=1 on PR #%d, got %d (err=%v)", res.Pull.ID, armDeclined, err)
	}
	// Audit 2815.1: agent MergePR (both arm and direct merge) AND automerge label
	// must all refuse to arm the unchecked post-fix commit, while a human can arm.
	mr, err := e.s.MergePR(e.ctx, e.ag, res.Pull.ID, MergeInput{WhenReady: true})
	if err != nil {
		t.Fatalf("agent MergePR(WhenReady): %v", err)
	}
	if mr == nil || !mr.ByHand || mr.Armed {
		t.Fatalf("agent MergePR(WhenReady) armed unchecked post-fix PR: %+v", mr)
	}
	if _, err := e.s.MergePR(e.ctx, e.ag, res.Pull.ID, MergeInput{WhenReady: false}); err == nil {
		t.Fatal("agent direct MergePR succeeded on unchecked post-fix PR, want refusal")
	}
	prRow, err := e.s.prByID(e.ctx, e.s.db.R, res.Pull.ID)
	if err != nil {
		t.Fatal(err)
	}
	prRow.Labels = []string{automergeLabel}
	f, ferr := e.s.forgeByID(e.ctx, prRow.ForgeID)
	if ferr != nil {
		t.Fatal(ferr)
	}
	// Map "me" as a verified project editor so armByLabel passes actor authz
	// and reaches branchUnarmedBlock (c12196).
	if _, err := e.s.SetForgePeople(e.ctx, e.admin, f.ID, []ForgePersonInput{{Login: "me", User: e.admin.User.Username, PersonOnly: true}}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.write(e.ctx, SystemActor(), func(t *tx) error {
		return e.s.armByLabel(e.ctx, t, f, prRow, prRow, &ForgePR{actor: "me", hookAction: "labeled"}, true)
	}); err != nil {
		t.Fatal(err)
	}
	var labelArmedAt *int64
	var labelArmedNote string
	if err := e.s.db.R.QueryRow(`SELECT armed_at, armed_note FROM pull_requests WHERE id = ?`, res.Pull.ID).Scan(&labelArmedAt, &labelArmedNote); err != nil {
		t.Fatal(err)
	}
	if labelArmedAt != nil {
		t.Fatal("automerge label armed unchecked post-fix PR")
	}
	if !strings.Contains(labelArmedNote, "automerge label held:") {
		t.Fatalf("armed_note = %q, want pre-PR review block hold note from branchUnarmedBlock", labelArmedNote)
	}
	hmr, err := e.s.MergePR(e.ctx, e.admin, res.Pull.ID, MergeInput{WhenReady: true})
	if err != nil || hmr == nil || (!hmr.Armed && !hmr.Merged) {
		t.Fatalf("human MergePR(WhenReady) = %+v, %v; want armed or merged", hmr, err)
	}
}

// Audit 2817.2: older wp clients send an empty HeadSHA; when a finding is
// marked fixed after a check audit, checkMarks must look up the live forge
// branch tip instead of holding forever with "no new commit SHA was sent".
func TestWP2120OlderClientEmptyHeadSHALooksUpForgeTipForPostCheckFix(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor doc typo")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fix 1"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for check 1.")
	e.s.Wait()
	check1 := e.poll(e.admin, e.box, RunnerPoll{})
	if check1.Job == nil {
		t.Fatal("expected check 1")
	}
	e.finishAuditAtSHA(check1.Job, lineageSHA2, "low", "[1.1] Typo still there")
	var check1ID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, r1)).Scan(&check1ID); err != nil {
		t.Fatal(err)
	}
	checkFull, err := e.s.GetAudit(e.ctx, e.admin, check1ID)
	if err != nil || len(checkFull.Findings) != 1 {
		t.Fatalf("check1 = %+v, %v", checkFull, err)
	}
	e.exec(`UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionWorking, e.session)
	e.setClock(e.clockNow().Add(5 * time.Second))
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{checkFull.Findings[0].ID}, State: "fixed", Note: "Fix 2"}); err != nil {
		t.Fatal(err)
	}
	// Push C3 to forge, but send empty HeadSHA (older wp CLI).
	e.g.tips = map[string]string{"wp-1-first": lineageSHA3}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA3}
	res, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = ""
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil {
		t.Fatalf("older client ship: %v", err)
	}
	if strings.Contains(res.Held, "no new commit SHA was sent") {
		t.Fatalf("older client held forever without checking forge tip: %+v", res)
	}
	wantKey := fmt.Sprintf("review-round:%d:check:%s", r1, lineageSHA3[:12])
	var check2ID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, wantKey).Scan(&check2ID); err != nil {
		t.Fatalf("expected commit-keyed check %q via forge tip lookup: %v", wantKey, err)
	}
}

// Audit 2817.4: if CreatePR fails transiently (e.g. 502) after reviewAgain
// recorded an open decision on C2, pushing C3 and retrying wp ship must still
// verify C3 instead of skipping checkMarks because in.Decisions > 0.
func TestWP2120PostDecisionPushAfterForge502TriggersCheckOnNewCommit(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor doc typo")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fix 1"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for check 1.")
	e.s.Wait()
	check1 := e.poll(e.admin, e.box, RunnerPoll{})
	if check1.Job == nil {
		t.Fatal("expected check 1")
	}
	// Make CreatePR fail with 502 when check1 finishes and records the open decision.
	e.g.createErr = &forgeAPIError{status: 502, body: "bad gateway"}
	e.finishAuditAtSHA(check1.Job, lineageSHA2, "low")
	e.s.Wait()
	e.g.createErr = nil
	if len(e.g.created) != 0 {
		t.Fatalf("expected 0 PRs during 502, got %d", len(e.g.created))
	}
	// Now push a brand-new commit C3 and retry direct wp ship (including an older
	// wp client omitting HeadSHA, Audit #2818.1).
	e.g.tips = map[string]string{"wp-1-first": lineageSHA3}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA3}
	res, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = ""
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil {
		t.Fatalf("retry ship at C3: %v", err)
	}
	if res.Pull != nil || !strings.Contains(res.Held, "checking") {
		t.Fatalf("retry ship at C3 skipped verification after 502 decision: %+v", res)
	}
	wantKey := fmt.Sprintf("review-round:%d:check:%s", r1, lineageSHA3[:12])
	var check2ID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, wantKey).Scan(&check2ID); err != nil {
		t.Fatalf("expected commit-keyed check %q on C3: %v", wantKey, err)
	}
	// Audit 2820.1: a second wp ship while check 2 is STILL queued/running must
	// still hold (NOT skip checkMarks because to_sha is empty).
	res2, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA3
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil {
		t.Fatalf("second retry while check 2 running: %v", err)
	}
	if res2.Pull != nil || !strings.Contains(res2.Held, "checking") {
		t.Fatalf("second retry bypassed running check 2: %+v", res2)
	}
	// Finish check 2 with a high finding left undecided: a third wp ship must
	// STILL hold for the undecided check finding (NOT skip because to_sha == SHA3).
	check2 := e.poll(e.admin, e.box, RunnerPoll{})
	if check2.Job == nil {
		t.Fatal("expected check 2 job")
	}
	e.finishAuditAtSHA(check2.Job, lineageSHA3, "high", "[1.1] C3 broke the fix")
	res3, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA3
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil {
		t.Fatalf("third retry after check 2 disagreed: %v", err)
	}
	if res3.Pull != nil || res3.Held == "" {
		t.Fatalf("third retry bypassed undecided finding on check 2: %+v", res3)
	}
}

// Audit 2820.2: when a post-decision follow-up check on C3 fails to queue
// (RequestAudit error), checkMarks must persist before_pr.unchecked_post_check
// so subsequent agent MergePR and automerge label still refuse to arm.
func TestWP2120PostDecisionFailedFollowupCheckPersistsUnarmedBlock(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor doc typo")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fix 1"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for check 1.")
	e.s.Wait()
	check1 := e.poll(e.admin, e.box, RunnerPoll{})
	if check1.Job == nil {
		t.Fatal("expected check 1")
	}
	e.g.createErr = &forgeAPIError{status: 502, body: "bad gateway"}
	e.finishAuditAtSHA(check1.Job, lineageSHA2, "low")
	e.s.Wait()
	e.g.createErr = nil
	// Push C3, make follow-up check insert fail, retry wp ship.
	e.exec(`CREATE TRIGGER fail_post_dec_check BEFORE INSERT ON code_audits WHEN NEW.request_key LIKE 'review-round:%:check:%' BEGIN SELECT RAISE(ABORT, 'runner offline'); END`)
	e.g.tips = map[string]string{"wp-1-first": lineageSHA3}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA3}
	res, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA3
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil {
		t.Fatalf("retry ship: %v", err)
	}
	if res.Pull == nil || res.UnarmedReason == "" {
		t.Fatalf("expected PR opened unarmed on failed post-decision follow-up check, got %+v", res)
	}
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	if bp == nil || !bp.UncheckedPostCheck {
		t.Fatalf("before_pr.unchecked_post_check was not persisted: %+v", bp)
	}
	mr, err := e.s.MergePR(e.ctx, e.ag, res.Pull.ID, MergeInput{WhenReady: true})
	if err != nil {
		t.Fatalf("agent MergePR(WhenReady): %v", err)
	}
	if mr == nil || !mr.ByHand || mr.Armed {
		t.Fatalf("agent MergePR armed PR after failed post-decision follow-up check: %+v", mr)
	}
	// Audit 2821.1: once the runner recovers and a follow-up check queues and
	// passes cleanly on C3, before_pr.unchecked_post_check stays true while
	// checking is in flight and is cleared once the check passes cleanly so
	// agent MergePR can arm normally.
	e.exec(`DROP TRIGGER fail_post_dec_check`)
	e.exec(`DELETE FROM pull_requests WHERE id = ?`, res.Pull.ID)
	e.g.created = nil
	resRetry, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA3
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil || !strings.Contains(resRetry.Held, "checking") {
		t.Fatalf("retry after runner recovery = %+v, %v; want checking hold", resRetry, err)
	}
	bpWhileChecking := roundBeforePR(e.ctx, e.s.db.R, r1)
	if bpWhileChecking == nil || !bpWhileChecking.UncheckedPostCheck {
		t.Fatalf("before_pr.unchecked_post_check cleared before follow-up check finished: %+v", bpWhileChecking)
	}
	e.s.Wait()
	check2 := e.poll(e.admin, e.box, RunnerPoll{})
	if check2.Job == nil {
		t.Fatal("expected check 2 job after recovery")
	}
	e.finishAuditAtSHA(check2.Job, lineageSHA3, "low")
	e.s.Wait()
	resClean, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA3
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil {
		t.Fatalf("ship after clean follow-up check: %v", err)
	}
	if resClean.Pull == nil || resClean.UnarmedReason != "" {
		t.Fatalf("ship after clean follow-up check still blocked: %+v", resClean)
	}
	bpAfterClean := roundBeforePR(e.ctx, e.s.db.R, r1)
	if bpAfterClean != nil && bpAfterClean.UncheckedPostCheck {
		t.Fatalf("before_pr.unchecked_post_check was not cleared after clean follow-up check: %+v", bpAfterClean)
	}
	mrClean, err := e.s.MergePR(e.ctx, e.ag, resClean.Pull.ID, MergeInput{WhenReady: true})
	if err != nil || mrClean == nil || mrClean.ByHand || !mrClean.Armed {
		t.Fatalf("agent MergePR after clean follow-up check = %+v, %v; want armed", mrClean, err)
	}
}

// Audit 2825.1: releasing a round stuck in checkResolvedFixed (post-check fix
// marked fixed, never pushed, heldScreenWait elapsed) must persist
// unchecked_post_check so MergePR/autoArm refuse to arm the stale commit, and
// roundFacts must not falsely claim "the check of its marks agreed".
func TestWP2120CheckResolvedFixedReleasePersistsUnarmedBlockAndFacts(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "critical", "SQL injection in handler")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fix 1"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for check.")
	e.s.Wait()
	check1 := e.poll(e.admin, e.box, RunnerPoll{})
	if check1.Job == nil {
		t.Fatal("expected check 1")
	}
	e.finishAuditAtSHA(check1.Job, lineageSHA2, "critical", fmt.Sprintf("[%d.1] Fix missed parameterized query", sonnetID))
	e.s.Wait()
	var checkID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, r1)).Scan(&checkID); err != nil {
		t.Fatal(err)
	}
	chkFull, err := e.s.GetAudit(e.ctx, e.admin, checkID)
	if err != nil || len(chkFull.Findings) != 1 {
		t.Fatalf("check 1 = %+v, %v", chkFull, err)
	}
	// Mark the check finding fixed, then NEVER push!
	e.setClock(e.clockNow().Add(2 * time.Second))
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{chkFull.Findings[0].ID}, State: "fixed", Note: "Fixed locally"}); err != nil {
		t.Fatal(err)
	}
	facts, _ := e.s.factsOfRound(e.ctx, r1)
	if strings.Contains(facts, "the check of its marks agreed") {
		t.Fatalf("roundFacts falsely reported check agreed despite unverified post-check fix: %q", facts)
	}
	// Advance past heldScreenWait and sweep so decideRound releases the stuck round.
	e.setClock(e.clockNow().Add(heldScreenWait + time.Minute))
	if _, err := e.s.advanceRound(e.ctx, r1); err != nil {
		t.Fatalf("advanceRound release: %v", err)
	}
	e.s.Wait()
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	if bp == nil || !bp.UncheckedPostCheck {
		t.Fatalf("before_pr.unchecked_post_check was not persisted on checkResolvedFixed release: %+v", bp)
	}
	var prID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&prID); err != nil {
		t.Fatalf("expected released PR: %v", err)
	}
	mr, err := e.s.MergePR(e.ctx, e.ag, prID, MergeInput{WhenReady: true})
	if err != nil {
		t.Fatalf("agent MergePR: %v", err)
	}
	if mr == nil || !mr.ByHand || mr.Armed {
		t.Fatalf("agent MergePR armed stale released PR from checkResolvedFixed: %+v", mr)
	}
}

// Audit 2825.2: per-round commit-keyed follow-up checks are bounded so an
// endless check-dispute -> mark fixed -> push loop at the cap cannot spin
// forever; hitting the check cap fails closed and reaches AgainCap.
func TestWP2120FollowupCheckCapBoundsLoop(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "high", "Auth bypass")
	// Seed reviewRoundsCap-1 earlier rounds so r1 sits at index == reviewRoundsCap.
	for i := 1; i < reviewRoundsCap; i++ {
		e.exec(`INSERT INTO work_log(id, issue_id, kind, state, body, created_at, updated_at, run_id, before_pr)
			SELECT ?, issue_id, 'review', 'done', '', created_at, updated_at, run_id, before_pr FROM work_log WHERE id = ?`, -i, r1)
	}
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fix 0"}); err != nil {
		t.Fatal(err)
	}
	// Run maxRoundChecks commit-keyed checks, each returning a disputed finding
	// that the session marks fixed and pushes a new SHA for.
	for i := 1; i <= maxRoundChecks; i++ {
		sha := fmt.Sprintf("%07d%033d", i+1, i)
		e.g.tips = map[string]string{"wp-1-first": sha}
		e.g.heads = map[string]string{"wp-1-first": sha}
		e.setClock(e.clockNow().Add(2 * time.Second))
		// Keep the test runner within runnerOnlineFor (90s) across 25 fake-clock iterations.
		e.exec(`UPDATE runners SET last_seen_at = ?`, e.s.nowMS())
		res, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
			in.HeadSHA = sha
			in.HeadTime = e.clockNow().Unix()
		})
		if err != nil || !strings.Contains(res.Held, "checking") {
			t.Fatalf("check %d ship = %+v, %v; want checking hold", i, res, err)
		}
		e.s.Wait()
		chk := e.poll(e.admin, e.box, RunnerPoll{})
		if chk.Job == nil {
			t.Fatalf("expected check %d job", i)
		}
		e.finishAuditAtSHA(chk.Job, sha, "high", fmt.Sprintf("[%d.1] Still broken attempt %d", sonnetID, i))
		e.s.Wait()
		var cid int64
		if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE purpose = ? ORDER BY id DESC LIMIT 1`, AuditCheck).Scan(&cid); err != nil {
			t.Fatal(err)
		}
		cf, err := e.s.GetAudit(e.ctx, e.admin, cid)
		if err != nil || len(cf.Findings) != 1 {
			t.Fatalf("check %d findings = %+v, %v", i, cf, err)
		}
		e.setClock(e.clockNow().Add(2 * time.Second))
		if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{cf.Findings[0].ID}, State: "fixed", Note: fmt.Sprintf("Fix %d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	// Next ship pushes a new SHA: must hit maxRoundChecks, fail closed, and reach
	// AgainCap (holding with NO unarmed PR + human request, WP-2392) instead of
	// queueing another check!
	shaNext := "9999999000000000000000000000000000000006"
	e.g.tips = map[string]string{"wp-1-first": shaNext}
	e.g.heads = map[string]string{"wp-1-first": shaNext}
	e.setClock(e.clockNow().Add(2 * time.Second))
	// Refresh runner heartbeat after the 25-check fake-clock loop so the runner stays online.
	e.exec(`UPDATE runners SET last_seen_at = ?`, e.s.nowMS())
	res, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = shaNext
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil {
		t.Fatalf("ship at follow-up check cap: %v", err)
	}
	if res.Pull != nil || res.Held == "" || !strings.Contains(res.Held, "did not open an unarmed pull request") {
		t.Fatalf("expected no-PR cap hold at follow-up check cap, got %+v", res)
	}
	var arm string
	if err := e.s.db.R.QueryRow(`SELECT arm FROM review_again_decisions WHERE round_id = ?`, r1).Scan(&arm); err != nil || arm != AgainCap {
		t.Fatalf("decision arm = %q, %v; want %q", arm, err, AgainCap)
	}
	var checkCount int
	_ = e.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE purpose = ? OR request_key LIKE ?`, AuditCheck, fmt.Sprintf("review-round:%d:check%%", r1)).Scan(&checkCount)
	if checkCount > maxRoundChecks {
		t.Fatalf("check loop was not bounded: %d checks created (max %d)", checkCount, maxRoundChecks)
	}
}

// Audit 2825.6: when the initial mark check could not be asked (RequestAudit
// failed, cid == 0) and CreatePR then returned a transient 502, retrying wp
// ship with the SAME HeadSHA must succeed instead of being rejected as a moved
// branch, while a DIFFERENT commit is still refused.
func TestWP2120RetryAfter502WhenCheckCouldNotBeAskedAllowsSameHead(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	_, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor doc typo")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fixed"}); err != nil {
		t.Fatal(err)
	}
	e.exec(`CREATE TRIGGER fail_initial_check BEFORE INSERT ON code_audits WHEN NEW.request_key LIKE 'review-round:%:check%' BEGIN SELECT RAISE(ABORT, 'runner offline'); END`)
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.g.createErr = &forgeAPIError{status: 502, body: "bad gateway"}
	if _, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA2
		in.HeadTime = e.clockNow().Unix()
	}); err == nil {
		t.Fatal("expected 502 on first ship")
	}
	e.g.createErr = nil
	// A DIFFERENT new commit C3 must still be refused as moved.
	resMoved, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA3
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil {
		t.Fatalf("ship with new commit C3: %v", err)
	}
	if resMoved.Pull != nil || !strings.Contains(resMoved.Held, "moved") {
		t.Fatalf("expected moved hold on new commit C3, got %+v", resMoved)
	}
	// Retrying the SAME decided commit C2 must open cleanly!
	resRetry, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA2
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil {
		t.Fatalf("retry same commit C2 after 502: %v", err)
	}
	if resRetry.Pull == nil {
		t.Fatalf("retry same commit C2 was refused instead of opening PR: %+v", resRetry)
	}
}

// Audit 2825.7: at a Stop while a background subagent is still running,
// reviewFirstAtStop must NOT emit check_stop to ship the round early even when
// every check finding has been rejected or filed.
func TestWP2120StopWithRunningSubagentDoesNotShipCheckResolved(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor style nit")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "rejected", Note: "Intentional"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA1}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA1}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA1 })
	e.stopWith("Waiting for check.")
	e.s.Wait()
	check1 := e.poll(e.admin, e.box, RunnerPoll{})
	if check1.Job == nil {
		t.Fatal("expected check 1")
	}
	e.finishAuditAtSHA(check1.Job, lineageSHA1, "low", fmt.Sprintf("[%d.1] Please verify style nit", sonnetID))
	e.s.Wait()
	var checkID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, r1)).Scan(&checkID); err != nil {
		t.Fatal(err)
	}
	chkFull, err := e.s.GetAudit(e.ctx, e.admin, checkID)
	if err != nil || len(chkFull.Findings) != 1 {
		t.Fatalf("check 1 = %+v, %v", chkFull, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{chkFull.Findings[0].ID}, State: "rejected", Note: "Confirmed intentional"}); err != nil {
		t.Fatal(err)
	}
	// Stop while a background subagent is still running: must NOT open PR!
	e.stopWith("Waiting on background helper.", PendingTask{Type: "agent", Status: "running", Description: "verifying edge cases"})
	e.s.Wait()
	if len(e.g.created) != 0 {
		t.Fatalf("Stop with running background subagent opened %d PRs early", len(e.g.created))
	}
	// Audit 2837.2: minute sweep (shipSettledRounds) must also see in.Subagents
	// and wait instead of opening the PR while the background agent runs.
	e.setClock(e.clockNow().Add(2 * time.Minute))
	e.s.shipSettledRounds(e.ctx)
	e.s.Wait()
	if len(e.g.created) != 0 {
		t.Fatalf("minute sweep opened %d PRs while background subagent still running", len(e.g.created))
	}
}

// Audit 2837.1: when a checkResolvedFixed round's run/session ends before the
// fix is pushed (doReleaseAfterRunEnded), advanceRound must still persist
// before_pr.unchecked_post_check so MergePR/autoArm refuse to arm the stale commit.
func TestWP2120CheckResolvedFixedEndedRunReleasePersistsUnarmedBlock(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "critical", "Unchecked auth bypass")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fix 1"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for check.")
	e.s.Wait()
	check1 := e.poll(e.admin, e.box, RunnerPoll{})
	if check1.Job == nil {
		t.Fatal("expected check 1")
	}
	e.finishAuditAtSHA(check1.Job, lineageSHA2, "critical", fmt.Sprintf("[%d.1] Fix incomplete", sonnetID))
	e.s.Wait()
	var checkID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, r1)).Scan(&checkID); err != nil {
		t.Fatal(err)
	}
	chkFull, err := e.s.GetAudit(e.ctx, e.admin, checkID)
	if err != nil || len(chkFull.Findings) != 1 {
		t.Fatalf("check 1 = %+v, %v", chkFull, err)
	}
	e.setClock(e.clockNow().Add(2 * time.Second))
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{chkFull.Findings[0].ID}, State: "fixed", Note: "Fixed locally"}); err != nil {
		t.Fatal(err)
	}
	// Mark the round done (as shipAudited/roundAtStop does) then end the session
	// and run so decideEnded produces doReleaseAfterRunEnded.
	e.exec(`UPDATE work_log SET state = ?, ended_at = ? WHERE id = ?`, RoundDone, e.s.nowMS(), r1)
	e.endSession()
	e.expireRun(r1)
	e.setClock(e.clockNow().Add(2 * time.Hour))
	out, err := e.s.advanceRound(e.ctx, r1)
	if err != nil {
		t.Fatalf("advanceRound ended-run release: %v", err)
	}
	if out.Do != doReleaseAfterRunEnded {
		t.Fatalf("advanceRound decision = %+v; want doReleaseAfterRunEnded", out)
	}
	e.s.Wait()
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	if bp == nil || !bp.UncheckedPostCheck {
		t.Fatalf("before_pr.unchecked_post_check was not persisted on doReleaseAfterRunEnded: %+v", bp)
	}
	var prID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&prID); err != nil {
		t.Fatalf("expected released PR: %v", err)
	}
	mr, err := e.s.MergePR(e.ctx, e.ag, prID, MergeInput{WhenReady: true})
	if err != nil {
		t.Fatalf("agent MergePR: %v", err)
	}
	if mr == nil || !mr.ByHand || mr.Armed {
		t.Fatalf("agent MergePR armed stale PR released via doReleaseAfterRunEnded: %+v", mr)
	}
}

// Audit 2843.1: after a held PR opens and carryAudits reopens an unchecked
// critical/high rejection once, a person rejecting that finding on the PR gate
// must NOT have their decision wiped and reopened by a subsequent wp ship.
func TestWP2120SecondShipDoesNotReopenPRGateRejections(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "critical", "Critical auth check")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "rejected", Note: "Guarded upstream"}); err != nil {
		t.Fatal(err)
	}
	// Make check fail to queue during real ShipPR so startRoundCheck genuinely
	// records check_err via noteCheckNotAsked (Audit #4594.27). Because WP-2392
	// holds at cap with standing critical defects instead of opening an unarmed
	// PR, open the PR via ShipSkip after verifying check_err was recorded so r1's
	// unchecked critical rejection is carried to the PR gate.
	e.exec(`CREATE TRIGGER fail_check_2843_1 BEFORE INSERT ON code_audits WHEN NEW.request_key LIKE 'review-round:%:check%' BEGIN SELECT RAISE(ABORT, 'runner offline'); END`)
	e.g.tips = map[string]string{"wp-1-first": lineageSHA1}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA1}
	if _, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA1
		in.HeadTime = e.clockNow().Unix()
	}); err != nil {
		t.Fatalf("ship exercising failed check queue: %v", err)
	}
	if bp1 := roundBeforePR(e.ctx, e.s.db.R, r1); bp1 == nil || bp1.CheckErr == "" {
		t.Fatalf("real ShipPR failed check queue did not record check_err on r1: %+v", bp1)
	}
	res1, err := e.ship(e.task.Key, ShipSkip, func(in *OpenPRInput) {
		in.Reason = "open for human PR-gate review"
		in.HeadSHA = lineageSHA1
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil || res1.Pull == nil {
		t.Fatalf("first ship = %+v, %v", res1, err)
	}
	e.s.carryAudits(e.ctx, r1, res1.Pull.ID, res1.Pull.Number)
	// First carry must have handed over the audit and reopened the critical rejection.
	var state string
	if err := e.s.db.R.QueryRow(`SELECT state FROM code_audit_findings WHERE audit_id = ?`, sonnetID).Scan(&state); err != nil || state != "open" {
		t.Fatalf("first carry did not reopen unchecked critical rejection: state=%q, err=%v", state, err)
	}
	// Human reviews the carried finding on the PR gate and rejects it.
	if _, err := e.s.MarkAuditFindings(e.ctx, e.admin, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "rejected", Note: "Human verified safe"}); err != nil {
		t.Fatalf("human reject on PR gate: %v", err)
	}
	// Second wp ship on the already-open PR must NOT wipe or reopen the human decision!
	res2, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA1
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil || res2.Pull == nil {
		t.Fatalf("second ship = %+v, %v", res2, err)
	}
	var afterState, afterNote string
	var decidedAt int64
	if err := e.s.db.R.QueryRow(`SELECT state, note, coalesce(decided_at, 0) FROM code_audit_findings WHERE audit_id = ?`, sonnetID).Scan(&afterState, &afterNote, &decidedAt); err != nil {
		t.Fatal(err)
	}
	if afterState != "rejected" || decidedAt == 0 || !strings.Contains(afterNote, "Human verified safe") {
		t.Fatalf("second wp ship wiped human PR-gate rejection: state=%q decided_at=%d note=%q", afterState, decidedAt, afterNote)
	}
}

// Audit 2843.2: on a retry after a recorded decision (CreatePR 502), if a
// post-decision follow-up check disputes a mark with a critical/high finding
// and the session rejects that check finding, the PR must open unarmed and
// agent MergePR must refuse to arm over the disputed critical defect.
func TestWP2120PostDecisionRejectedCheckDisputeStaysUnarmed(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor nit")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fix 1"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for check 1.")
	e.s.Wait()
	check1 := e.poll(e.admin, e.box, RunnerPoll{})
	if check1.Job == nil {
		t.Fatal("expected check 1")
	}
	// Check 1 passes cleanly so reviewAgain records a decision, then CreatePR 502s.
	e.g.createErr = &forgeAPIError{status: 502, body: "bad gateway"}
	e.finishAuditAtSHA(check1.Job, lineageSHA2, "low")
	e.s.Wait()
	e.g.createErr = nil
	// Push C3 and retry: queues follow-up check 2 on C3.
	e.g.tips = map[string]string{"wp-1-first": lineageSHA3}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA3}
	res2, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA3
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil || !strings.Contains(res2.Held, "checking") {
		t.Fatalf("retry on C3 = %+v, %v; want checking hold", res2, err)
	}
	e.s.Wait()
	check2 := e.poll(e.admin, e.box, RunnerPoll{})
	if check2.Job == nil {
		t.Fatal("expected check 2")
	}
	// Check 2 disputes with a CRITICAL finding!
	e.finishAuditAtSHA(check2.Job, lineageSHA3, "critical", fmt.Sprintf("[%d.1] C3 introduced SQL injection", sonnetID))
	e.s.Wait()
	var check2ID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE purpose = ? ORDER BY id DESC LIMIT 1`, AuditCheck).Scan(&check2ID); err != nil {
		t.Fatal(err)
	}
	c2Full, err := e.s.GetAudit(e.ctx, e.admin, check2ID)
	if err != nil || len(c2Full.Findings) != 1 {
		t.Fatalf("check 2 = %+v, %v", c2Full, err)
	}
	// Agent rejects the critical check finding and ships again on C3.
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{c2Full.Findings[0].ID}, State: "rejected", Note: "Disagree"}); err != nil {
		t.Fatal(err)
	}
	res3, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA3
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil {
		t.Fatalf("ship after rejecting critical check 2 finding: %v", err)
	}
	if res3.Pull == nil || res3.UnarmedReason == "" {
		t.Fatalf("PR opened armed over rejected critical follow-up check dispute: %+v", res3)
	}
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	if bp == nil || !bp.UncheckedPostCheck {
		t.Fatalf("expected unchecked_post_check persisted for disputed critical check finding: %+v", bp)
	}
	mr, err := e.s.MergePR(e.ctx, e.ag, res3.Pull.ID, MergeInput{WhenReady: true})
	if err != nil || mr == nil || !mr.ByHand || mr.Armed {
		t.Fatalf("agent MergePR armed PR over rejected critical check dispute: %+v, %v", mr, err)
	}
}

// Audit 2843.4: recheckFixedAfterStop must enforce maxRoundChecks (25) just like
// checkMarks so a fix -> git push -> Stop loop without wp ship cannot launch
// unbounded check audits.
func TestWP2120PostStopRecheckRespectsMaxRoundChecksCap(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "high", "Auth bypass")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fix 0"}); err != nil {
		t.Fatal(err)
	}
	// Run maxRoundChecks commit-keyed checks via wp ship, each disputing and being marked fixed.
	var lastCheckID int64
	for i := 1; i <= maxRoundChecks; i++ {
		sha := fmt.Sprintf("%07d%033d", i+1, i)
		e.g.tips = map[string]string{"wp-1-first": sha}
		e.g.heads = map[string]string{"wp-1-first": sha}
		e.setClock(e.clockNow().Add(2 * time.Second))
		// Keep the test runner within runnerOnlineFor (90s) across 25 fake-clock iterations.
		e.exec(`UPDATE runners SET last_seen_at = ?`, e.s.nowMS())
		res, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
			in.HeadSHA = sha
			in.HeadTime = e.clockNow().Unix()
		})
		if err != nil || !strings.Contains(res.Held, "checking") {
			t.Fatalf("check %d ship = %+v, %v", i, res, err)
		}
		e.s.Wait()
		chk := e.poll(e.admin, e.box, RunnerPoll{})
		if chk.Job == nil {
			t.Fatalf("expected check %d job", i)
		}
		e.finishAuditAtSHA(chk.Job, sha, "high", fmt.Sprintf("[%d.1] Still broken %d", sonnetID, i))
		e.s.Wait()
		if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE purpose = ? ORDER BY id DESC LIMIT 1`, AuditCheck).Scan(&lastCheckID); err != nil {
			t.Fatal(err)
		}
		cf, err := e.s.GetAudit(e.ctx, e.admin, lastCheckID)
		if err != nil || len(cf.Findings) != 1 {
			t.Fatalf("check %d findings = %+v, %v", i, cf, err)
		}
		e.setClock(e.clockNow().Add(2 * time.Second))
		if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{cf.Findings[0].ID}, State: "fixed", Note: fmt.Sprintf("Fix %d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	// 6th cycle via git push + Stop (recheckFixedAfterStop) must NOT launch check #6!
	sha6 := "8888888000000000000000000000000000000006"
	e.g.tips = map[string]string{"wp-1-first": sha6}
	e.g.heads = map[string]string{"wp-1-first": sha6}
	e.s.recheckFixedAfterStop(e.ctx, r1, lastCheckID)
	e.s.Wait()
	var checkCount int
	_ = e.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE request_key LIKE ?`, fmt.Sprintf("review-round:%d:check%%", r1)).Scan(&checkCount)
	if checkCount > maxRoundChecks {
		t.Fatalf("recheckFixedAfterStop exceeded maxRoundChecks (%d): got %d checks", maxRoundChecks, checkCount)
	}
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	if bp == nil || !bp.UncheckedPostCheck || bp.CheckErr == "" {
		t.Fatalf("expected check_err and unchecked_post_check after hitting post-Stop cap: %+v", bp)
	}
}

// Audit 2843.5: armByLabel must fail closed (never arm) when branchUnarmedBlock
// cannot read the pre-PR hold state (e.g. cancelled context / DB error).
func TestWP2120ArmByLabelFailsClosedOnBlockReadError(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor nit")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fixed"}); err != nil {
		t.Fatal(err)
	}
	e.exec(`CREATE TRIGGER fail_check_2843_5 BEFORE INSERT ON code_audits WHEN NEW.request_key LIKE 'review-round:%:check%' BEGIN SELECT RAISE(ABORT, 'runner offline'); END`)
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	res, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA2
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil || res.Pull == nil {
		t.Fatalf("ship = %+v, %v", res, err)
	}
	e.s.noteUncheckedPostCheck(e.ctx, r1)
	pr, err := e.s.prByID(e.ctx, e.s.db.R, res.Pull.ID)
	if err != nil {
		t.Fatal(err)
	}
	pr.ArmedAt, pr.labelOff, pr.Labels = nil, false, []string{automergeLabel}
	e.exec(`UPDATE pull_requests SET armed_at = NULL, armed_label = 0 WHERE id = ?`, pr.ID)
	f, ferr := e.s.forgeByID(e.ctx, pr.ForgeID)
	if ferr != nil {
		t.Fatal(ferr)
	}
	// Map "me" as a verified project editor and drop review_again_decisions so
	// isVerifiedLabelEditor succeeds and the DB error comes specifically from
	// branchUnarmedBlock (c12196).
	if _, err := e.s.SetForgePeople(e.ctx, e.admin, f.ID, []ForgePersonInput{{Login: "me", User: e.admin.User.Username, PersonOnly: true}}); err != nil {
		t.Fatal(err)
	}
	e.exec(`DROP TABLE review_again_decisions`)
	err = e.s.write(e.ctx, SystemActor(), func(t *tx) error {
		return e.s.armByLabel(e.ctx, t, f, pr, pr, &ForgePR{actor: "me", hookAction: "labeled"}, true)
	})
	if err == nil || !strings.Contains(err.Error(), "review_again_decisions") {
		t.Fatalf("armByLabel err = %v, want branchUnarmedBlock DB error mentioning review_again_decisions", err)
	}
	prAfter, err := e.s.prByID(e.ctx, e.s.db.R, res.Pull.ID)
	if err != nil {
		t.Fatal(err)
	}
	if prAfter.ArmedAt != nil {
		t.Fatalf("armByLabel armed PR despite branchUnarmedBlock error: %+v", prAfter)
	}
}

// Audit 2843.6: when a branch resets A -> B -> A after clean checks on A and B,
// reviewedHead must honor A's reused clean check so server-side shipRound
// recognizes A as reviewed instead of treating the branch as moved.
func TestWP2120ReviewedHeadHonorsReusedCleanCheckAfterResetABA(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor wording fix")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fixed on A"}); err != nil {
		t.Fatal(err)
	}
	// Clean check 1 at A (lineageSHA2), CreatePR 502s so PR doesn't open yet.
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for check A.")
	e.s.Wait()
	chkA := e.poll(e.admin, e.box, RunnerPoll{})
	if chkA.Job == nil {
		t.Fatal("expected check A")
	}
	e.g.createErr = &forgeAPIError{status: 502, body: "bad gateway"}
	e.finishAuditAtSHA(chkA.Job, lineageSHA2, "low")
	e.s.Wait()
	// Move to B (lineageSHA3) and finish clean check 2 at B (still 502).
	e.g.tips = map[string]string{"wp-1-first": lineageSHA3}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA3}
	resB, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA3
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil || !strings.Contains(resB.Held, "checking") {
		t.Fatalf("ship on B = %+v, %v; want checking hold", resB, err)
	}
	e.s.Wait()
	chkB := e.poll(e.admin, e.box, RunnerPoll{})
	if chkB.Job == nil {
		t.Fatal("expected check B")
	}
	e.finishAuditAtSHA(chkB.Job, lineageSHA3, "low")
	e.s.Wait()
	e.g.createErr = nil
	// Reset branch back to A (lineageSHA2): ShippedHeadSHA = A, forge tip = A.
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.shipped_head_sha', ?) WHERE id = ?`, lineageSHA2, r1)
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	got := e.s.reviewedHead(e.ctx, e.round(r1), bp)
	if !sameSHA(got, lineageSHA2) {
		t.Fatalf("reviewedHead after A->B->A reset = %q; want reused clean check SHA %q", got, lineageSHA2)
	}
}

// Audit 2849.1: when the background sweep handOverRoundAudits hands an
// interrupted round's audit over to an open PR before carryAudits runs, and
// that round had an unchecked mark failure (checkDidntRun != ""), the sweep
// must atomically reopen its unchecked critical/high rejections once, while
// later carryAudits calls must not wipe subsequent PR-gate rejections.
func TestWP2120HandOverSweepReopensUncheckedRejectionOnce(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "critical", "Unchecked critical auth bug")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "rejected", Note: "Session claims safe"}); err != nil {
		t.Fatal(err)
	}
	// Mark r1 interrupted (with audit_id = sonnetID, audit_note = '', check_err set)
	// so handOverRoundAudits selects sonnetID via roundAuditOutlives.
	e.exec(`UPDATE work_log SET audit_id = ?, audit_note = '', state = ?, reason = ?, before_pr = json_set(before_pr, '$.check_err', 'runner down', '$.check_err_at', ?) WHERE id = ?`,
		sonnetID, RoundInterrupted, roundRestarted, e.s.nowMS(), r1)
	var forgeID int64
	if err := e.s.db.R.QueryRow(`SELECT forge_id FROM code_audits WHERE id = ?`, sonnetID).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}
	now := e.s.nowMS()
	e.exec(`INSERT INTO pull_requests(forge_id, repo, number, title, url, state, head_ref, base_ref, head_sha, created_at, updated_at)
		VALUES (?, 'acme/app', 405, 'Sweep PR', 'https://git.example/acme/app/pull/405', 'open', 'wp-1-first', 'main', ?, ?, ?)`,
		forgeID, lineageSHA1, now, now)
	var prID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE number = 405`).Scan(&prID); err != nil {
		t.Fatal(err)
	}
	// Background sweep hands over sonnetID before carryAudits ever runs!
	e.s.handOverRoundAudits(e.ctx)
	var attachedPR int64
	if err := e.s.db.R.QueryRow(`SELECT coalesce(pr_id, 0) FROM code_audits WHERE id = ?`, sonnetID).Scan(&attachedPR); err != nil || attachedPR != prID {
		t.Fatalf("handOverRoundAudits did not attach audit to PR: pr_id=%d, err=%v", attachedPR, err)
	}
	var state string
	if err := e.s.db.R.QueryRow(`SELECT state FROM code_audit_findings WHERE audit_id = ?`, sonnetID).Scan(&state); err != nil || state != "open" {
		t.Fatalf("handOverRoundAudits did not reopen unchecked critical rejection: state=%q, err=%v", state, err)
	}
	// Human rejects the reopened finding on the PR gate; a later carryAudits must NOT reopen it again!
	if _, err := e.s.MarkAuditFindings(e.ctx, e.admin, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "rejected", Note: "Human approved"}); err != nil {
		t.Fatal(err)
	}
	e.s.carryAudits(e.ctx, r1, prID, 405)
	if err := e.s.db.R.QueryRow(`SELECT state FROM code_audit_findings WHERE audit_id = ?`, sonnetID).Scan(&state); err != nil || state != "rejected" {
		t.Fatalf("carryAudits wiped human rejection after sweep handover: state=%q, err=%v", state, err)
	}
}

// Audit 2855.1: re-marking an already-fixed round finding (fixed -> fixed)
// after the mark check agrees must NOT refresh decided_at or make
// fixedAfterCheck hold wp ship at the already-checked SHA.
func TestWP2120RemarkingAlreadyFixedRoundFindingDoesNotHoldSameSHA(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	_, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor log typo")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fix 1"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for check.")
	e.s.Wait()
	chk := e.poll(e.admin, e.box, RunnerPoll{})
	if chk.Job == nil {
		t.Fatal("expected check job")
	}
	e.g.createErr = &forgeAPIError{status: 502, body: "bad gateway"}
	e.finishAuditAtSHA(chk.Job, lineageSHA2, "low")
	e.s.Wait()
	e.g.createErr = nil
	// Re-mark the ALREADY-fixed round finding with a clearer note after the check finished.
	e.setClock(e.clockNow().Add(5 * time.Second))
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fix 1 with clearer explanation"}); err != nil {
		t.Fatalf("re-mark fixed->fixed: %v", err)
	}
	// Shipping at the SAME already-checked SHA must open cleanly (NOT hold with "still at that same commit").
	res, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA2
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil {
		t.Fatalf("ship at checked SHA after re-mark: %v", err)
	}
	if res.Pull == nil || res.Held != "" {
		t.Fatalf("re-marking fixed->fixed held wp ship at already-checked SHA: %+v", res)
	}
}

// Audit 2855.2: retrying wp ship after a transient 502 on a round whose INITIAL
// mark check (no SHA suffix) failed must NOT set unchecked_post_check or open
// the PR unarmed with a false "post-fix commit" hold.
func TestWP2120RetryAfter502OnFailedInitialCheckDoesNotSetUncheckedPostCheck(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor style nit")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fixed"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA1}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA1}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA1 })
	e.stopWith("Waiting for initial check.")
	e.s.Wait()
	// Initial check (review-round:<id>:check, no SHA suffix) fails, and CreatePR 502s!
	e.g.createErr = &forgeAPIError{status: 502, body: "bad gateway"}
	e.endCheck(e.box, "failed")
	e.s.Wait()
	e.g.createErr = nil
	// Retry wp ship on the same head: must NOT persist unchecked_post_check or set UnarmedReason.
	res, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA1
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil {
		t.Fatalf("retry ship after 502 on failed initial check: %v", err)
	}
	if res.Pull == nil || res.UnarmedReason != "" {
		t.Fatalf("retry on failed initial check falsely held PR unarmed: %+v", res)
	}
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	if bp != nil && bp.UncheckedPostCheck {
		t.Fatalf("retry on failed initial check falsely persisted unchecked_post_check: %+v", bp)
	}
}

// Audit 2864.2: when the initial mark check fails/expires, a decision is
// recorded for C1 while CreatePR 502s, and the agent then pushes a NEW commit
// C3, retrying wp ship must hold as a moved branch instead of opening/arming
// unreviewed C3.
func TestWP2120RetryAfter502OnFailedInitialCheckRefusesMovedCommit(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	_, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor style nit")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "rejected", Note: "Intentional style"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA1}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA1}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA1 })
	e.stopWith("Waiting for initial check.")
	e.s.Wait()
	// Fail initial check while CreatePR 502s so shipAfterCheck records the
	// decision for C1 without opening a PR.
	e.g.createErr = &forgeAPIError{status: 502, body: "bad gateway"}
	e.endCheck(e.box, "failed")
	e.s.Wait()
	if _, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA1
		in.HeadTime = e.clockNow().Unix()
	}); err == nil {
		t.Fatal("expected 502 on C1 retry ship")
	}
	e.g.createErr = nil
	// Push NEW commit C3 and retry wp ship: must HOLD as moved (NOT open/arm C3)!
	e.g.tips = map[string]string{"wp-1-first": lineageSHA3}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA3}
	res3, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA3
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil {
		t.Fatalf("retry on moved C3: %v", err)
	}
	if res3.Pull != nil || !strings.Contains(res3.Held, "moved") {
		t.Fatalf("retry after failed initial check opened unreviewed C3 instead of holding: %+v", res3)
	}
}

// Audit 2865.1: a follow-up commit-keyed check started after a recorded
// opening decision (e.g. CreatePR 502 retry) must NOT have its disagreement
// news discarded as "round ended" by roundNewsEnded / takeMessages.
func TestWP2120PostDecisionFollowupCheckNewsNotCancelledAsEnded(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	_, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor typo")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fix 1"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for check 1.")
	e.s.Wait()
	check1 := e.poll(e.admin, e.box, RunnerPoll{})
	if check1.Job == nil {
		t.Fatal("expected check 1")
	}
	// Check 1 passes so review_again_decisions row is recorded, then CreatePR 502s.
	e.g.createErr = &forgeAPIError{status: 502, body: "bad gateway"}
	e.finishAuditAtSHA(check1.Job, lineageSHA2, "low")
	e.s.Wait()
	e.g.createErr = nil
	// Push C3 and retry wp ship -> queues post-decision follow-up check 2 on C3.
	e.setClock(e.clockNow().Add(5 * time.Second))
	e.g.tips = map[string]string{"wp-1-first": lineageSHA3}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA3}
	res2, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA3
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil || !strings.Contains(res2.Held, "checking") {
		t.Fatalf("retry on C3 = %+v, %v; want checking hold", res2, err)
	}
	e.s.Wait()
	check2 := e.poll(e.admin, e.box, RunnerPoll{})
	if check2.Job == nil {
		t.Fatal("expected check 2")
	}
	// Put the session in SessionWorking so tellCheck queues check:<id>:done for
	// hook delivery (takeMessages on Stop) rather than posting immediately.
	e.exec(`UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionWorking, e.session)
	// Check 2 disagrees -> queues check:<id>:done news for the session!
	e.finishAuditAtSHA(check2.Job, lineageSHA3, "high", fmt.Sprintf("[%d.1] C3 broke validation", sonnetID))
	e.s.Wait()
	var check2ID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE purpose = ? ORDER BY id DESC LIMIT 1`, AuditCheck).Scan(&check2ID); err != nil {
		t.Fatal(err)
	}
	stepKey := fmt.Sprintf("check:%d:done", check2ID)
	ended, err := roundNewsEnded(e.ctx, e.s.db.R, stepKey)
	if err != nil {
		t.Fatalf("roundNewsEnded: %v", err)
	}
	if ended {
		t.Fatalf("roundNewsEnded(%q) = true; post-decision follow-up check news was discarded as round ended", stepKey)
	}
	// Verify queued session_messages row stays queued (not cancelled) and delivers on takeMessages.
	var queued int
	_ = e.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE step_key = ? AND state = 'queued'`, stepKey).Scan(&queued)
	if queued == 0 {
		t.Fatalf("expected queued session_messages row for %q", stepKey)
	}
	// Deliver via real Stop hook: takeMessages must deliver (NOT cancel) the news!
	e.stopWith("Waiting for follow-up check 2.")
	var msgState string
	if err := e.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE step_key = ? ORDER BY id DESC LIMIT 1`, stepKey).Scan(&msgState); err != nil {
		t.Fatalf("read session_messages state: %v", err)
	}
	if msgState != "delivered" {
		t.Fatalf("Stop hook did not deliver post-decision follow-up check news %q: state=%q", stepKey, msgState)
	}
}

// Audit 2865.3: releasing a round that has an unpushed post-check fix while
// another check finding is still undecided (in.Check == checkDisagreed), or an
// unfinished commit-keyed follow-up check on ended run (doReleaseAfterRunEnded),
// must still persist before_pr.unchecked_post_check so MergePR refuses to arm.
func TestWP2120CheckDisagreedWithUnpushedFixReleasePersistsUnarmedBlock(t *testing.T) {
	t.Run("checkDisagreed with one unpushed fix and one open finding", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
		r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "critical", "Bug A", "Bug B")
		full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
		if err != nil || len(full.Findings) != 2 {
			t.Fatalf("sonnet audit = %+v, %v", full, err)
		}
		if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID, full.Findings[1].ID}, State: "fixed", Note: "Fix both"}); err != nil {
			t.Fatal(err)
		}
		e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
		e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
		e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
		e.stopWith("Waiting for check.")
		e.s.Wait()
		chk := e.poll(e.admin, e.box, RunnerPoll{})
		if chk.Job == nil {
			t.Fatal("expected check job")
		}
		e.finishAuditAtSHA(chk.Job, lineageSHA2, "critical",
			fmt.Sprintf("[%d.1] Bug A still open", sonnetID),
			fmt.Sprintf("[%d.2] Bug B still open", sonnetID))
		e.s.Wait()
		var checkID int64
		if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, r1)).Scan(&checkID); err != nil {
			t.Fatal(err)
		}
		cf, err := e.s.GetAudit(e.ctx, e.admin, checkID)
		if err != nil || len(cf.Findings) != 2 {
			t.Fatalf("check findings = %+v, %v", cf, err)
		}
		// Mark ONLY finding 1 fixed (never push), leave finding 2 open -> in.Check == checkDisagreed!
		e.setClock(e.clockNow().Add(2 * time.Second))
		if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{cf.Findings[0].ID}, State: "fixed", Note: "Fixed A locally"}); err != nil {
			t.Fatal(err)
		}
		e.setClock(e.clockNow().Add(heldScreenWait + time.Minute))
		if _, err := e.s.advanceRound(e.ctx, r1); err != nil {
			t.Fatalf("advanceRound release: %v", err)
		}
		e.s.Wait()
		bp := roundBeforePR(e.ctx, e.s.db.R, r1)
		if bp == nil || !bp.UncheckedPostCheck {
			t.Fatalf("unchecked_post_check not persisted on checkDisagreed release with unpushed fix: %+v", bp)
		}
		var prID int64
		if err := e.s.db.R.QueryRow(`SELECT id FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&prID); err != nil {
			t.Fatal(err)
		}
		mr, err := e.s.MergePR(e.ctx, e.ag, prID, MergeInput{WhenReady: true})
		if err != nil || mr == nil || !mr.ByHand || mr.Armed {
			t.Fatalf("agent MergePR armed released PR with unpushed fix: %+v, %v", mr, err)
		}
	})

	t.Run("ended run while commit-keyed follow-up check is still queued", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
		r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "critical", "SQL injection")
		full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
		if err != nil || len(full.Findings) != 1 {
			t.Fatalf("sonnet audit = %+v, %v", full, err)
		}
		if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fix 1"}); err != nil {
			t.Fatal(err)
		}
		e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
		e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
		e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
		e.stopWith("Waiting for check 1.")
		e.s.Wait()
		chk1 := e.poll(e.admin, e.box, RunnerPoll{})
		if chk1.Job == nil {
			t.Fatal("expected check 1")
		}
		e.finishAuditAtSHA(chk1.Job, lineageSHA2, "critical", fmt.Sprintf("[%d.1] Fix incomplete", sonnetID))
		e.s.Wait()
		var check1ID int64
		if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, r1)).Scan(&check1ID); err != nil {
			t.Fatal(err)
		}
		cf, err := e.s.GetAudit(e.ctx, e.admin, check1ID)
		if err != nil || len(cf.Findings) != 1 {
			t.Fatalf("check 1 = %+v, %v", cf, err)
		}
		e.setClock(e.clockNow().Add(2 * time.Second))
		if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{cf.Findings[0].ID}, State: "fixed", Note: "Fix 2"}); err != nil {
			t.Fatal(err)
		}
		// Push C3 -> queues commit-keyed follow-up check 2 (stays AuditQueued).
		e.g.tips = map[string]string{"wp-1-first": lineageSHA3}
		e.g.heads = map[string]string{"wp-1-first": lineageSHA3}
		res, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
			in.HeadSHA = lineageSHA3
			in.HeadTime = e.clockNow().Unix()
		})
		if err != nil || !strings.Contains(res.Held, "checking") {
			t.Fatalf("ship C3 = %+v, %v; want checking hold", res, err)
		}
		// Mark round done and end session/run while commit-keyed check 2 is still queued.
		e.exec(`UPDATE work_log SET state = ?, ended_at = ? WHERE id = ?`, RoundDone, e.s.nowMS(), r1)
		e.endSession()
		e.expireRun(r1)
		e.setClock(e.clockNow().Add(2 * time.Hour))
		out, err := e.s.advanceRound(e.ctx, r1)
		if err != nil {
			t.Fatalf("advanceRound: %v", err)
		}
		if out.Do != doReleaseAfterRunEnded {
			t.Fatalf("advanceRound = %+v; want doReleaseAfterRunEnded", out)
		}
		e.s.Wait()
		bp := roundBeforePR(e.ctx, e.s.db.R, r1)
		if bp == nil || !bp.UncheckedPostCheck {
			t.Fatalf("unchecked_post_check not persisted when run ended during queued commit-keyed check: %+v", bp)
		}
	})
}

// c8216: OpenPullRequest's default branch must fail closed when
// branchUnarmedBlock returns a DB read error: set UnarmedReason and decline
// auto-arm, matching autoArm and armByLabel.
func TestWP2120OpenPullRequestFailsClosedOnBlockReadError(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	// Open a clean PR first so the subsequent ship hits the existing-PR default
	// path that calls branchUnarmedBlock.
	e.g.tips = map[string]string{"wp-1-first": lineageSHA1}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA1}
	res1, err := e.ship(e.task.Key, ShipSkip, func(in *OpenPRInput) {
		in.Reason = "test skip"
		in.HeadSHA = lineageSHA1
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil || res1.Pull == nil {
		t.Fatalf("initial ship = %+v, %v", res1, err)
	}
	// Make branchUnarmedBlock fail while OpenPullRequest's existing-PR path runs.
	e.exec(`DROP TABLE review_again_decisions`)
	res2, err := e.ship(e.task.Key, ShipSkip, func(in *OpenPRInput) {
		in.Reason = "test skip"
		in.HeadSHA = lineageSHA1
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil || res2.Pull == nil {
		t.Fatalf("second ship = %+v, %v", res2, err)
	}
	if res2.UnarmedReason == "" {
		t.Fatalf("OpenPullRequest failed open (empty UnarmedReason) on branchUnarmedBlock read error: %+v", res2)
	}
	var declined int
	if err := e.s.db.R.QueryRow(`SELECT arm_declined FROM pull_requests WHERE id = ?`, res2.Pull.ID).Scan(&declined); err != nil {
		t.Fatal(err)
	}
	if declined == 0 {
		t.Fatalf("OpenPullRequest did not decline auto-arm on branchUnarmedBlock read error (arm_declined=%d)", declined)
	}
}

// c8218 + c8221: checkDidntRun must fail closed on DB read errors (never claim
// the check ran), and handOverRoundAudits must skip clearing purpose when
// checkDidntRunErr fails so the sweep retries instead of permanently skipping
// rejection reopen.
func TestWP2120CheckDidntRunAndHandOverFailClosedOnDBReadError(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "high", "Standing race")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{
		IDs: []string{full.Findings[0].ID}, State: "rejected", Note: "Claimed not reachable",
	}); err != nil {
		t.Fatal(err)
	}
	// Create an open PR for this branch so handOverRoundAudits selects sonnetID.
	var forgeID int64
	if err := e.s.db.R.QueryRow(`SELECT forge_id FROM code_audits WHERE id = ?`, sonnetID).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}
	now := e.s.nowMS()
	e.exec(`INSERT INTO pull_requests(forge_id, repo, number, title, url, state, head_ref, base_ref, head_sha, created_at, updated_at)
		VALUES (?, 'acme/app', 701, 'Test PR', 'https://git.example/acme/app/pull/701', 'open', 'wp-1-first', 'main', ?, ?, ?)`,
		forgeID, lineageSHA1, now, now)

	// 1. Cancelled ctx causes latestRoundCheckID to fail: checkDidntRun must
	// fail closed with a non-empty reason (c8218), and checkDidntRunErr returns error.
	canceled, cancel := context.WithCancel(e.ctx)
	cancel()
	if why := e.s.checkDidntRun(canceled, r1); why == "" {
		t.Fatal("checkDidntRun returned empty string (fail-open) on DB read error")
	}
	if _, err := e.s.checkDidntRunErr(canceled, r1); err == nil {
		t.Fatal("checkDidntRunErr swallowed DB read error")
	}

	// 2. When checkDidntRunErr encounters a read error during handOverRoundAudits
	// (e.g. cancelled ctx), it must NOT clear purpose on the audit so a later
	// sweep retries cleanly (c8221).
	e.s.handOverRoundAudits(canceled)
	var purpose string
	var prID int64
	if err := e.s.db.R.QueryRow(`SELECT purpose, coalesce(pr_id, 0) FROM code_audits WHERE id = ?`, sonnetID).Scan(&purpose, &prID); err != nil {
		t.Fatal(err)
	}
	if purpose != AuditReview || prID != 0 {
		t.Fatalf("handOverRoundAudits cleared purpose/handed over despite checkDidntRunErr failure: purpose=%q pr_id=%d", purpose, prID)
	}
}
