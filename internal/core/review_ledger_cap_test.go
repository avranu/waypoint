package core

import (
	"fmt"
	"strings"
	"testing"
)

// WP-2121: filed follow-ups (confirmed --issue KEY) must render as filed with
// their issue key in both Round 2's roundContext and againState's <earlier>.
func TestWP2121FiledFindingShownInRoundContextAndAgainState(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "cosmetic", "fixes": "complete"})
	followup := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Follow-up cleanup"})
	r1 := e.review("Legacy retry loop skips backoff")
	_, au := e.roundAuditRow(r1)
	e.exec(`UPDATE code_audit_findings SET severity = 'medium' WHERE audit_id = ?`, au.ID)
	full, err := e.s.GetAudit(e.ctx, e.admin, au.ID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{
		IDs:   []string{full.Findings[0].ID},
		State: "confirmed",
		Note:  "Pre-existing issue outside this PR",
		Issue: followup.Key,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.shipChecked(e.box, e.task.Key); err != nil {
		t.Fatal(err)
	}
	_, _, _, _, r2 := e.decision(r1)
	if r2 == 0 {
		t.Fatal("expected round 2 to be scheduled")
	}
	ctxText := e.s.roundContext(e.ctx, e.round(r2))
	if !strings.Contains(ctxText, "filed as "+followup.Key) {
		t.Fatalf("round 2 roundContext omitted filed key %q:\n%s", followup.Key, ctxText)
	}
	loop, err := e.s.againLoopOf(e.ctx, r2, e.round(r2).runID.Int64)
	if err != nil || loop == nil {
		t.Fatalf("againLoopOf = %+v, %v", loop, err)
	}
	earlier, err := e.s.againEarlier(e.ctx, loop, nil)
	if err != nil || len(earlier) != 1 {
		t.Fatalf("againEarlier = %+v, %v", earlier, err)
	}
	if !earlier[0].filed || earlier[0].issue != followup.Key {
		t.Fatalf("earlier[0] filed=%v issue=%q, want true %q", earlier[0].filed, earlier[0].issue, followup.Key)
	}
	st := againState([]againFinding{{title: "New check", severity: "low", state: "fixed", problem: "p"}}, earlier, 1, 1, 0, 0, 0, &TriageFeatures{})
	if !strings.Contains(st, "confirmed, and filed as issue "+followup.Key) {
		t.Fatalf("againState omitted filed status for earlier finding:\n%s", st)
	}
}

// WP-2121: on a large >30-finding Round 1, Round 2's roundContext must retain
// ALL verified rejections (with reasons) and ALL filed issues instead of
// evicting them via a flat LIMIT 30.
func TestWP2121LargeRound1RetainsAllRejectionsAndFiledInRound2Context(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	followup := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Deferred refactor"})
	r1 := e.review("First fixed finding")
	_, au := e.roundAuditRow(r1)
	// Seed 40 findings: ordinals 1..35 fixed, 36..38 rejected, 39..40 filed
	// (so positions 36..40 sit past a flat LIMIT 30!).
	e.exec(`DELETE FROM code_audit_findings WHERE audit_id = ?`, au.ID)
	now := e.clockNow().UnixMilli()
	for i := 1; i <= 35; i++ {
		e.exec(`INSERT INTO code_audit_findings(audit_id, ordinal, path, line, severity, title, problem, state, note, decided_at)
			VALUES (?, ?, 'internal/a.go', ?, 'medium', ?, 'problem', 'fixed', 'fixed', ?)`,
			au.ID, i, i, fmt.Sprintf("Fixed item %02d", i), now)
	}
	for i := 36; i <= 38; i++ {
		e.exec(`INSERT INTO code_audit_findings(audit_id, ordinal, path, line, severity, title, problem, state, note, decided_at)
			VALUES (?, ?, 'internal/b.go', ?, 'high', ?, 'problem', 'rejected', ?, ?)`,
			au.ID, i, i, fmt.Sprintf("Rejected item %02d", i), fmt.Sprintf("Reason %02d holds", i), now)
	}
	for i := 39; i <= 40; i++ {
		e.exec(`INSERT INTO code_audit_findings(audit_id, ordinal, path, line, severity, title, problem, state, note, issue_id, decided_at)
			VALUES (?, ?, 'internal/c.go', ?, 'medium', ?, 'problem', 'confirmed', 'filed for later', ?, ?)`,
			au.ID, i, i, fmt.Sprintf("Filed item %02d", i), followup.ID, now)
	}
	if _, err := e.shipChecked(e.box, e.task.Key); err != nil {
		t.Fatal(err)
	}
	_, _, _, _, r2 := e.decision(r1)
	if r2 == 0 {
		t.Fatal("expected round 2 to be scheduled")
	}
	ctxText := e.s.roundContext(e.ctx, e.round(r2))
	for i := 36; i <= 38; i++ {
		wantTitle := fmt.Sprintf("Rejected item %02d", i)
		wantReason := fmt.Sprintf("Reason %02d holds", i)
		if !strings.Contains(ctxText, wantTitle) || !strings.Contains(ctxText, wantReason) {
			t.Errorf("round 2 roundContext evicted verified rejection %q / %q", wantTitle, wantReason)
		}
	}
	for i := 39; i <= 40; i++ {
		wantTitle := fmt.Sprintf("Filed item %02d", i)
		if !strings.Contains(ctxText, wantTitle) || !strings.Contains(ctxText, "filed as "+followup.Key) {
			t.Errorf("round 2 roundContext evicted filed finding %q (key %s)", wantTitle, followup.Key)
		}
	}
}

// WP-2121: an unexpected external push during branchMovedSinceReview creates a
// successor round without inflating againLoopOf/needFor(k), preserves Round 1's
// findings in roundContext with unverified fixes tagged "(fixed, unverified)",
// and excludes unverified marks from againEarlier repeat-suppression targets.
func TestWP2121InterruptedRoundPreservesLedgerWithoutInflatingLoop(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	followup := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Filed from interrupted round"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "medium", "Unverified fix finding", "Filed finding before move")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 2 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fixed"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[1].ID}, State: "confirmed", Note: "Pre-existing", Issue: followup.Key}); err != nil {
		t.Fatal(err)
	}
	// Ship at C2, then an external unreviewed commit C3 lands before check
	// finishes so branchMovedSinceReview fires startOverAfterMove.
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	if res, err := e.ship(e.task.Key, ShipAuto, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA2
		in.HeadTime = e.clockNow().Unix() + 10
	}); err != nil || !strings.Contains(res.Held, "checking your marks") {
		t.Fatalf("ship = %+v, %v", res, err)
	}
	e.stopWith("Waiting for check.")
	e.s.Wait()
	e.g.tips = map[string]string{"wp-1-first": lineageSHA3}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA3}
	checkClaim := e.poll(e.admin, e.box, RunnerPoll{})
	if checkClaim.Job == nil {
		t.Fatal("expected check job")
	}
	e.finishAuditAtSHA(checkClaim.Job, lineageSHA2, "low")
	e.s.Wait()

	if r := e.round(r1); r.state != RoundInterrupted || e.roundReason(r1) != roundRestarted {
		t.Fatalf("round 1 = %s (%s), want interrupted (%s)", r.state, e.roundReason(r1), roundRestarted)
	}
	// A successor pending round must have been atomically linked for lineageSHA3.
	r2 := e.newestRoundID()
	if r2 == r1 {
		t.Fatalf("expected successor round after branchMovedSinceReview, still at round %d", r1)
	}
	if bp2 := roundBeforePR(e.ctx, e.s.db.R, r2); bp2 == nil || !strings.EqualFold(bp2.HeadSHA, lineageSHA3) {
		t.Fatalf("successor round %d before_pr = %+v, want HeadSHA %s", r2, bp2, lineageSHA3)
	}
	// Loop counting (againLoopOf) must NOT include interrupted r1.
	loop, err := e.s.againLoopOf(e.ctx, r2, e.round(r2).runID.Int64)
	if err != nil || loop == nil {
		t.Fatalf("againLoopOf = %+v, %v", loop, err)
	}
	if len(loop.earlier) != 0 {
		t.Fatalf("againLoopOf included interrupted round %d: %v", r1, loop.earlier)
	}
	// roundContext MUST preserve r1's findings, tagging unverified fixed mark!
	ctxText := e.s.roundContext(e.ctx, e.round(r2))
	if !strings.Contains(ctxText, "Unverified fix finding") || !strings.Contains(ctxText, "fixed, unverified") {
		t.Fatalf("round 2 roundContext missing unverified fix tag:\n%s", ctxText)
	}
	if !strings.Contains(ctxText, "Filed finding before move") || !strings.Contains(ctxText, "filed as "+followup.Key) {
		t.Fatalf("round 2 roundContext missing filed finding from interrupted round:\n%s", ctxText)
	}
	// againEarlier must exclude unverified fixed mark from repeat-suppression targets,
	// while keeping the legitimately filed issue.
	earlier, err := e.s.againEarlier(e.ctx, loop, nil)
	if err != nil {
		t.Fatalf("againEarlier: %v", err)
	}
	for _, f := range earlier {
		if f.title == "Unverified fix finding" {
			t.Errorf("againEarlier included unverified fixed finding from interrupted round as repeat target: %+v", f)
		}
	}
	foundFiled := false
	for _, f := range earlier {
		if f.title == "Filed finding before move" && f.filed && f.issue == followup.Key {
			foundFiled = true
		}
	}
	if !foundFiled {
		t.Errorf("againEarlier omitted filed finding from interrupted round: %+v", earlier)
	}
}

// WP-2121: at reviewRoundsCap (round 10), reviewAgain must NEVER skip
// checkMarks, and when critical/high defects still stand it must open the PR
// UNARMED with findings carried to the PR gate and notify a person. When zero
// blocking defects stand at round 10, it opens and arms normally.
func TestWP2121RoundCapNeverSkipsCheckMarksAndFailsClosedOnBlocking(t *testing.T) {
	t.Run("blocking high finding at cap checks marks and opens unarmed", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		r10, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "high", "Critical data race in commit")
		// Seed 9 earlier completed rounds so r10 is index == reviewRoundsCap.
		for i := 1; i < reviewRoundsCap; i++ {
			e.exec(`INSERT INTO work_log(id, issue_id, kind, state, body, created_at, updated_at, run_id, before_pr)
				SELECT ?, issue_id, 'review', 'done', '', created_at, updated_at, run_id, before_pr FROM work_log WHERE id = ?`, -i, r10)
		}
		full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
		if err != nil || len(full.Findings) != 1 {
			t.Fatalf("sonnet audit = %+v, %v", full, err)
		}
		if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fixed race"}); err != nil {
			t.Fatal(err)
		}
		e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
		e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
		res, err := e.ship(e.task.Key, ShipAuto, func(in *OpenPRInput) {
			in.HeadSHA = lineageSHA2
			in.HeadTime = e.clockNow().Unix()
		})
		if err != nil {
			t.Fatal(err)
		}
		// Must NOT skip checkMarks at cap!
		if res.Pull != nil || !strings.Contains(res.Held, "checking your marks") {
			t.Fatalf("round 10 ship skipped checkMarks: %+v", res)
		}
		e.stopWith("Waiting for round 10 check.")
		e.s.Wait()
		checkClaim := e.poll(e.admin, e.box, RunnerPoll{})
		if checkClaim.Job == nil {
			t.Fatal("expected checkMarks job at round 10")
		}
		e.finishAuditAtSHA(checkClaim.Job, lineageSHA2, "low")
		e.s.Wait()
		// Server-side ship opens PR on C2, recorded as AgainCap, UNARMED!
		if len(e.g.created) != 1 {
			t.Fatalf("opened %d PRs after clean round 10 check, want 1", len(e.g.created))
		}
		if arm, _, _, _, next := e.decision(r10); arm != AgainCap || next != 0 {
			t.Fatalf("round 10 decision arm=%q next=%d, want %q 0", arm, next, AgainCap)
		}
		var prID int64
		var armedAt *int64
		if err := e.s.db.R.QueryRow(`SELECT id, armed_at FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&prID, &armedAt); err != nil {
			t.Fatal(err)
		}
		if armedAt != nil {
			t.Fatalf("PR #%d was silently armed at round cap with standing high defect!", prID)
		}
		var carried int
		if err := e.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE id = ? AND pr_id = ?`, sonnetID, prID).Scan(&carried); err != nil || carried != 1 {
			t.Fatalf("round 10 audit not carried to PR gate (carried=%d, err=%v)", carried, err)
		}
		var notices int
		if err := e.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE title LIKE '%cap%' OR body LIKE '%cap%'`).Scan(&notices); err != nil || notices == 0 {
			t.Fatalf("expected person notification explaining round cap without convergence, got %d (err=%v)", notices, err)
		}
		var armDeclined int
		if err := e.s.db.R.QueryRow(`SELECT arm_declined FROM pull_requests WHERE id = ?`, prID).Scan(&armDeclined); err != nil || armDeclined != 1 {
			t.Fatalf("expected arm_declined=1 on cap-unarmed PR #%d, got %d (err=%v)", prID, armDeclined, err)
		}
		// Second wp ship on the already-open PR must NOT clear UnarmedReason or arm it.
		res2, err := e.ship(e.task.Key, ShipAuto, func(in *OpenPRInput) {
			in.HeadSHA = lineageSHA2
			in.HeadTime = e.clockNow().Unix()
		})
		if err != nil {
			t.Fatalf("second wp ship: %v", err)
		}
		if res2.Pull == nil || res2.UnarmedReason == "" {
			t.Fatalf("second wp ship lost cap UnarmedReason: %+v", res2)
		}
		// Direct agent MergePR (both arm and direct merge) must be refused server-side.
		mr, err := e.s.MergePR(e.ctx, e.ag, prID, MergeInput{WhenReady: true})
		if err != nil {
			t.Fatalf("agent MergePR(WhenReady): %v", err)
		}
		if mr == nil || !mr.ByHand || mr.Armed {
			t.Fatalf("agent MergePR(WhenReady) armed cap-blocked PR: %+v", mr)
		}
		if _, err := e.s.MergePR(e.ctx, e.ag, prID, MergeInput{WhenReady: false}); err == nil {
			t.Fatal("agent direct MergePR succeeded on cap-blocked PR, want refusal")
		}
		// A human actor CAN still arm it by hand.
		hmr, err := e.s.MergePR(e.ctx, e.admin, prID, MergeInput{WhenReady: true})
		if err != nil {
			t.Fatalf("human MergePR(WhenReady): %v", err)
		}
		if hmr == nil || (!hmr.Armed && !hmr.Merged) {
			t.Fatalf("human MergePR(WhenReady) = %+v, want armed or merged", hmr)
		}
	})

	t.Run("forge 502 retry at cap preserves unarmed reason and carries audit", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		r10, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "high", "Critical data race on retry")
		for i := 1; i < reviewRoundsCap; i++ {
			e.exec(`INSERT INTO work_log(id, issue_id, kind, state, body, created_at, updated_at, run_id, before_pr)
				SELECT ?, issue_id, 'review', 'done', '', created_at, updated_at, run_id, before_pr FROM work_log WHERE id = ?`, -i, r10)
		}
		full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
		if err != nil || len(full.Findings) != 1 {
			t.Fatalf("sonnet audit = %+v, %v", full, err)
		}
		if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fixed race"}); err != nil {
			t.Fatal(err)
		}
		e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
		e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
		res, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
			in.HeadSHA = lineageSHA2
			in.HeadTime = e.clockNow().Unix()
		})
		if err != nil || !strings.Contains(res.Held, "checking your marks") {
			t.Fatalf("initial ship = %+v, %v", res, err)
		}
		e.stopWith("Waiting for check.")
		e.s.Wait()
		checkClaim := e.poll(e.admin, e.box, RunnerPoll{})
		if checkClaim.Job == nil {
			t.Fatal("expected check job")
		}
		// Inject a forge 502 on the first CreatePR attempt (when reviewAgain records AgainCap).
		e.g.createErr = &forgeAPIError{status: 502, body: "bad gateway"}
		e.finishAuditAtSHA(checkClaim.Job, lineageSHA2, "low")
		e.s.Wait()
		if len(e.g.created) != 0 {
			t.Fatalf("unexpected PR created during 502: %d", len(e.g.created))
		}
		// Clear the forge error and retry wp ship: reviewAgain sees the existing
		// AgainCap decision, yet OpenPullRequest MUST still carry the audit, set
		// UnarmedReason, and mark arm_declined=1!
		e.g.createErr = nil
		resRetry, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
			in.HeadSHA = lineageSHA2
			in.HeadTime = e.clockNow().Unix()
		})
		if err != nil {
			t.Fatalf("retry wp ship after 502: %v", err)
		}
		if resRetry.Pull == nil || resRetry.UnarmedReason == "" {
			t.Fatalf("retry after forge 502 lost UnarmedReason: %+v", resRetry)
		}
		var carried, armDeclined int
		if err := e.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE id = ? AND pr_id = ?`, sonnetID, resRetry.Pull.ID).Scan(&carried); err != nil || carried != 1 {
			t.Fatalf("retry after forge 502 did not carry audit (carried=%d, err=%v)", carried, err)
		}
		if err := e.s.db.R.QueryRow(`SELECT arm_declined FROM pull_requests WHERE id = ?`, resRetry.Pull.ID).Scan(&armDeclined); err != nil || armDeclined != 1 {
			t.Fatalf("retry after forge 502 arm_declined=%d, want 1 (err=%v)", armDeclined, err)
		}
	})

	t.Run("zero blocking defects at cap checks marks and arms normally", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
		r10, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor doc comment")
		for i := 1; i < reviewRoundsCap; i++ {
			e.exec(`INSERT INTO work_log(id, issue_id, kind, state, body, created_at, updated_at, run_id, before_pr)
				SELECT ?, issue_id, 'review', 'done', '', created_at, updated_at, run_id, before_pr FROM work_log WHERE id = ?`, -i, r10)
		}
		full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
		if err != nil || len(full.Findings) != 1 {
			t.Fatalf("sonnet audit = %+v, %v", full, err)
		}
		if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Updated doc"}); err != nil {
			t.Fatal(err)
		}
		e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
		e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
		res, err := e.ship(e.task.Key, ShipAuto, func(in *OpenPRInput) {
			in.HeadSHA = lineageSHA2
			in.HeadTime = e.clockNow().Unix()
		})
		if err != nil || res.Pull != nil || !strings.Contains(res.Held, "checking your marks") {
			t.Fatalf("round 10 ship = %+v, %v; want held for checkMarks", res, err)
		}
		e.stopWith("Waiting for round 10 check.")
		e.s.Wait()
		checkClaim := e.poll(e.admin, e.box, RunnerPoll{})
		if checkClaim.Job == nil {
			t.Fatal("expected checkMarks job at round 10")
		}
		e.finishAuditAtSHA(checkClaim.Job, lineageSHA2, "low")
		e.s.Wait()
		if len(e.g.created) != 1 {
			t.Fatalf("opened %d PRs after clean round 10 check, want 1", len(e.g.created))
		}
		var armedAt *int64
		if err := e.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&armedAt); err != nil {
			t.Fatal(err)
		}
		if armedAt == nil {
			t.Fatal("PR with zero blocking defects at round cap was NOT armed")
		}
	})
}
