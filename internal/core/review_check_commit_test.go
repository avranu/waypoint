package core

import (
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
