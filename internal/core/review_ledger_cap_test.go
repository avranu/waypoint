package core

import (
	"fmt"
	"strings"
	"testing"
	"time"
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

// WP-2121: at reviewRoundsCap, reviewAgain must NEVER skip checkMarks. When
// critical/high defects still stand it opens no pull request and asks a person
// (WP-2392); when none do, it opens and arms normally.
func TestWP2121RoundCapNeverSkipsCheckMarksAndFailsClosedOnBlocking(t *testing.T) {
	t.Run("blocking high finding at cap checks marks and opens nothing for an agent", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		r10, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "high", "Critical data race in commit")
		// Seed the earlier completed rounds so r10 is index == reviewRoundsCap.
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
			t.Fatalf("cap round ship skipped checkMarks: %+v", res)
		}
		e.stopWith("Waiting for cap round check.")
		e.s.Wait()
		checkClaim := e.poll(e.admin, e.box, RunnerPoll{})
		if checkClaim.Job == nil {
			t.Fatal("expected checkMarks job at the cap round")
		}
		e.finishAuditAtSHA(checkClaim.Job, lineageSHA2, "low")
		e.s.Wait()
		// WP-2392: at the 25-round emergency failsafe cap with standing
		// critical/high defects, Waypoint MUST NOT open an unarmed PR — it
		// keeps the branch pushed, records AgainCap, and escalates via a human
		// wp request!
		if len(e.g.created) != 0 {
			t.Fatalf("opened %d PRs at failsafe cap with standing high defect, want 0", len(e.g.created))
		}
		if arm, _, _, _, next := e.decision(r10); arm != AgainCap || next != 0 {
			t.Fatalf("cap decision arm=%q next=%d, want %q 0", arm, next, AgainCap)
		}
		var capReqs int
		if err := e.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE tool_use_id = ?`, fmt.Sprintf("%s%d", reviewCapRequestKey, r10)).Scan(&capReqs); err != nil || capReqs != 1 {
			t.Fatalf("expected 1 human escalation request at cap, got %d (err=%v)", capReqs, err)
		}
		// Retrying wp ship at cap must STILL refuse to open an unarmed PR.
		resRetryNoPR, err := e.ship(e.task.Key, ShipAuto, func(in *OpenPRInput) {
			in.HeadSHA = lineageSHA2
			in.HeadTime = e.clockNow().Unix()
		})
		if err != nil {
			t.Fatalf("retry wp ship at cap: %v", err)
		}
		if resRetryNoPR.Pull != nil || !strings.Contains(resRetryNoPR.Held, "did not open an unarmed pull request") {
			t.Fatalf("retry wp ship at cap leaked PR: %+v", resRetryNoPR)
		}
		// Nor may the agent skip the review to get past it.
		skip := OpenPRInput{Project: e.p.Key, Repo: "acme/app", Head: "wp-1-first", Title: "First", Issue: e.task.Key, For: e.task.Key, Ready: true,
			Review: ShipSkip, Reason: "open manually after human review", HeadSHA: lineageSHA2, HeadTime: e.clockNow().Unix()}
		agentSkip, err := e.s.OpenPullRequest(e.ctx, e.ag, skip)
		if err != nil || agentSkip.Pull != nil || !strings.Contains(agentSkip.Held, "did not open an unarmed pull request") {
			t.Fatalf("agent's --skip-review at the cap = %+v, %v, want it held", agentSkip, err)
		}
		// Even if a person then opens the PR by hand, downstream
		// branchUnarmedBlock / MergePR / armByLabel fail-closed guards still hold.
		resSkip, err := e.s.OpenPullRequest(e.ctx, e.admin, skip)
		if err != nil || resSkip.Pull == nil {
			t.Fatalf("person's ShipSkip open = %+v, %v", resSkip, err)
		}
		prID := resSkip.Pull.ID
		var armedAt *int64
		if err := e.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, prID).Scan(&armedAt); err != nil {
			t.Fatal(err)
		}
		if armedAt != nil {
			t.Fatalf("PR #%d was silently armed at round cap with standing high defect!", prID)
		}
		var carried int
		if err := e.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE id = ? AND pr_id = ?`, sonnetID, prID).Scan(&carried); err != nil || carried != 1 {
			t.Fatalf("round audit not carried to PR gate (carried=%d, err=%v)", carried, err)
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
		// Audit 2814.4: adding the automerge label must NOT arm a cap-blocked PR.
		prRow, err := e.s.prByID(e.ctx, e.s.db.R, prID)
		if err != nil {
			t.Fatal(err)
		}
		prRow.Labels = []string{automergeLabel}
		f, ferr := e.s.forgeByID(e.ctx, prRow.ForgeID)
		if ferr != nil {
			t.Fatal(ferr)
		}
		e.exec(`INSERT OR IGNORE INTO forge_people(forge_id, login, user_id) VALUES (?, 'me', ?)`, f.ID, e.admin.User.ID)
		if err := e.s.write(e.ctx, SystemActor(), func(t *tx) error {
			return e.s.armByLabel(e.ctx, t, f, prRow, prRow, &ForgePR{actor: "me", hookAction: "labeled"}, true)
		}); err != nil {
			t.Fatal(err)
		}
		var labelArmedAt *int64
		var armedNote string
		if err := e.s.db.R.QueryRow(`SELECT armed_at, armed_note FROM pull_requests WHERE id = ?`, prID).Scan(&labelArmedAt, &armedNote); err != nil {
			t.Fatal(err)
		}
		if labelArmedAt != nil {
			t.Fatal("automerge label armed a cap-blocked PR")
		}
		if !strings.Contains(armedNote, "automerge label held") {
			t.Fatalf("expected armed_note explaining held automerge label, got %q", armedNote)
		}
		// Audit 2817.1: a human arm that PREDATES the cap decision must still be
		// disarmed on a subsequent wp ship (whereas a human arm placed AFTER the
		// cap decision is preserved below).
		decidedAt := e.s.roundDecidedAt(e.ctx, r10)
		e.exec(`UPDATE pull_requests SET armed_at = ?, armed_by = ?, armed_agent = '', armed_label = 0, arm_declined = 0 WHERE id = ?`,
			decidedAt-60000, e.admin.User.ID, prID)
		if _, err := e.ship(e.task.Key, ShipAuto, func(in *OpenPRInput) {
			in.HeadSHA = lineageSHA2
			in.HeadTime = e.clockNow().Unix()
		}); err != nil {
			t.Fatalf("wp ship with pre-existing human arm: %v", err)
		}
		var preArmedAfter *int64
		if err := e.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, prID).Scan(&preArmedAfter); err != nil {
			t.Fatal(err)
		}
		if preArmedAfter != nil {
			t.Fatal("pre-existing human arm predating cap block was NOT disarmed")
		}
		// Audit 2814.3: closing the cap-blocked PR (unmerged) and opening a new PR on
		// the same branch must NOT lift the cap block.
		e.exec(`UPDATE pull_requests SET state = 'closed' WHERE id = ?`, prID)
		if _, blk, err := e.s.branchCapBlockingRound(e.ctx, "acme/app", "wp-1-first", prID+999); err != nil || blk == 0 {
			t.Fatalf("closing unmerged PR lifted cap block for new PR: blk=%d err=%v", blk, err)
		}
		e.exec(`UPDATE pull_requests SET state = 'open' WHERE id = ?`, prID)
		// A human actor CAN still arm it by hand.
		hmr, err := e.s.MergePR(e.ctx, e.admin, prID, MergeInput{WhenReady: true})
		if err != nil {
			t.Fatalf("human MergePR(WhenReady): %v", err)
		}
		if hmr == nil || (!hmr.Armed && !hmr.Merged) {
			t.Fatalf("human MergePR(WhenReady) = %+v, want armed or merged", hmr)
		}
		// Audit 2800.1: a later agent wp ship on the human-armed PR must NOT disarm it.
		res3, err := e.ship(e.task.Key, ShipAuto, func(in *OpenPRInput) {
			in.HeadSHA = lineageSHA2
			in.HeadTime = e.clockNow().Unix()
		})
		if err != nil {
			t.Fatalf("agent wp ship after human arm: %v", err)
		}
		if res3.UnarmedReason != "" {
			t.Fatalf("agent wp ship set UnarmedReason=%q on human-armed PR", res3.UnarmedReason)
		}
		var armedAfter *int64
		if err := e.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, prID).Scan(&armedAfter); err != nil {
			t.Fatal(err)
		}
		if armedAfter == nil {
			t.Fatal("later agent wp ship disarmed auto-merge that a person explicitly set")
		}
	})

	t.Run("clean later review lifts round-cap merge block", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		r10, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "high", "Critical race")
		for i := 1; i < reviewRoundsCap; i++ {
			e.exec(`INSERT INTO work_log(id, issue_id, kind, state, body, created_at, updated_at, run_id, before_pr)
				SELECT ?, issue_id, 'review', 'done', '', created_at, updated_at, run_id, before_pr FROM work_log WHERE id = ?`, -i, r10)
		}
		full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
		if err != nil || len(full.Findings) != 1 {
			t.Fatalf("sonnet audit = %+v, %v", full, err)
		}
		if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fixed"}); err != nil {
			t.Fatal(err)
		}
		e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
		e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
		if res, err := e.ship(e.task.Key, ShipAuto, func(in *OpenPRInput) {
			in.HeadSHA = lineageSHA2
			in.HeadTime = e.clockNow().Unix()
		}); err != nil || !strings.Contains(res.Held, "checking your marks") {
			t.Fatalf("cap round ship = %+v, %v", res, err)
		}
		e.stopWith("Waiting for cap round check.")
		e.s.Wait()
		checkClaim := e.poll(e.admin, e.box, RunnerPoll{})
		if checkClaim.Job == nil {
			t.Fatal("expected check job")
		}
		e.finishAuditAtSHA(checkClaim.Job, lineageSHA2, "low")
		e.s.Wait()
		if len(e.g.created) != 0 {
			t.Fatalf("failsafe cap must not open an unarmed PR: got %d", len(e.g.created))
		}
		if _, blk, err := e.s.branchCapBlockingRound(e.ctx, "acme/app", "wp-1-first", 0); err != nil || blk == 0 {
			t.Fatalf("expected active cap block before clean review, got blk=%d err=%v", blk, err)
		}
		// Now run a clean later review round (wp ship --review, 0 findings) on a fixed commit.
		e.setClock(e.clockNow().Add(time.Minute))
		// Refresh runner heartbeat so the 1-minute fake-clock jump stays within runnerOnlineFor (90s).
		e.exec(`UPDATE runners SET last_seen_at = ?`, e.s.nowMS())
		e.g.tips = map[string]string{"wp-1-first": lineageSHA3}
		e.g.heads = map[string]string{"wp-1-first": lineageSHA3}
		resRev, err := e.ship(e.task.Key, ShipReview, func(in *OpenPRInput) {
			in.HeadSHA = lineageSHA3
			in.HeadTime = e.clockNow().Unix()
		})
		if err != nil || resRev.Held == "" {
			t.Fatalf("ship --review after cap = %+v, %v", resRev, err)
		}
		e.stopWith("Waiting for clean review.")
		e.tick(61 * time.Second)
		cleanClaim := e.poll(e.admin, e.box, RunnerPoll{})
		if cleanClaim.Job == nil {
			t.Fatal("expected clean review audit job")
		}
		e.finishAuditAtSHA(cleanClaim.Job, lineageSHA3, "low")
		e.s.Wait()
		rClean := e.newestRoundID()
		e.exec(`UPDATE work_log SET state = 'done' WHERE id = ?`, rClean)
		// Clean review must lift the cap block and allow opening and arming the PR.
		if _, blk, err := e.s.branchCapBlockingRound(e.ctx, "acme/app", "wp-1-first", 0); err != nil || blk != 0 {
			t.Fatalf("clean later review failed to lift cap block: blk=%d err=%v", blk, err)
		}
		resClean, err := e.ship(e.task.Key, ShipAuto, func(in *OpenPRInput) {
			in.HeadSHA = lineageSHA3
			in.HeadTime = e.clockNow().Unix()
		})
		if err != nil || resClean.Pull == nil {
			t.Fatalf("ship after clean review: res=%+v err=%v", resClean, err)
		}
		if resClean.UnarmedReason != "" {
			t.Fatalf("ship after clean review still reported UnarmedReason=%q", resClean.UnarmedReason)
		}
		mr, err := e.s.MergePR(e.ctx, e.ag, resClean.Pull.ID, MergeInput{WhenReady: true})
		if err != nil || mr == nil || mr.ByHand || !mr.Armed {
			t.Fatalf("agent MergePR after clean review = %+v, %v; want armed", mr, err)
		}
	})

	t.Run("retry at cap never opens unarmed PR and escalates once via human request", func(t *testing.T) {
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
		e.finishAuditAtSHA(checkClaim.Job, lineageSHA2, "low")
		e.s.Wait()
		if len(e.g.created) != 0 {
			t.Fatalf("unexpected PR created at failsafe cap: %d", len(e.g.created))
		}
		// Retry wp ship: reviewAgain sees the existing AgainCap decision with
		// cap_blocking > 0 and MUST still keep the branch pushed with NO PR
		// opened and exactly 1 human escalation request.
		resRetry, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
			in.HeadSHA = lineageSHA2
			in.HeadTime = e.clockNow().Unix()
		})
		if err != nil {
			t.Fatalf("retry wp ship at cap: %v", err)
		}
		if resRetry.Pull != nil || !strings.Contains(resRetry.Held, "did not open an unarmed pull request") {
			t.Fatalf("retry at cap must hold without opening PR: %+v", resRetry)
		}
		var reqCount int
		if err := e.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE tool_use_id = ?`, fmt.Sprintf("%s%d", reviewCapRequestKey, r10)).Scan(&reqCount); err != nil || reqCount != 1 {
			t.Fatalf("expected exactly 1 cap escalation request across retries, got %d (err=%v)", reqCount, err)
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
			t.Fatalf("cap round ship = %+v, %v; want held for checkMarks", res, err)
		}
		e.stopWith("Waiting for cap round check.")
		e.s.Wait()
		checkClaim := e.poll(e.admin, e.box, RunnerPoll{})
		if checkClaim.Job == nil {
			t.Fatal("expected checkMarks job at the cap round")
		}
		e.finishAuditAtSHA(checkClaim.Job, lineageSHA2, "low")
		e.s.Wait()
		if len(e.g.created) != 1 {
			t.Fatalf("opened %d PRs after clean cap round check, want 1", len(e.g.created))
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

// Audit 2800.5: an unverified rejection from an interrupted or unchecked round
// must be explicitly tagged "(high, rejected, unverified)" in roundContext so
// the next reviewer is not steered away from re-checking it.
func TestWP2121UnverifiedRejectionTaggedInRoundContext(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "high", "Unchecked rejected auth issue")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "rejected", Note: "Not reachable"}); err != nil {
		t.Fatal(err)
	}
	// Interrupt r1 before any mark check and schedule successor round 2.
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	if err := e.s.startOverAfterMove(e.ctx, e.round(r1), e.s.endingShip(e.ctx, e.round(r1)), bp, "", lineageSHA2); err != nil {
		t.Fatal(err)
	}
	r2 := e.newestRoundID()
	if r2 == r1 {
		t.Fatal("expected successor round")
	}
	ctxText := e.s.roundContext(e.ctx, e.round(r2))
	if !strings.Contains(ctxText, "(high, rejected, unverified)") {
		t.Fatalf("roundContext missing '(high, rejected, unverified)' tag:\n%s", ctxText)
	}
}

// Audit 2800.6 & 2800.11: when startOverAfterMove interrupts a round that
// already recorded a non-review decision (holdOnly path) and had check_err set,
// the successor round must (a) still preserve earlier findings in roundContext
// and againEarlier, and (b) clear inherited CheckErr/CheckErrAt/TakenBy so
// checkDidntRun(successor) is empty.
func TestWP2121HoldOnlySuccessorPreservesFindingsAndClearsCheckErr(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	followup := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Carried filed item"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "medium", "Settled filed issue")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "confirmed", Note: "Tracked", Issue: followup.Key}); err != nil {
		t.Fatal(err)
	}
	// Simulate holdOnly path: reviewAgain recorded a non-review decision (AgainEnough)
	// and before_pr carried a stale check_err + check_err_at + taken_by before
	// startOverAfterMove interrupted r1 with roundRestarted and created r2.
	e.exec(`INSERT INTO review_again_decisions(round_id, issue_id, project_id, audit_id, arm, round_index, created_at)
		VALUES (?, ?, ?, ?, ?, 1, ?)`, r1, e.task.ID, e.p.ID, sonnetID, AgainEnough, e.s.nowMS())
	e.exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.check_err', 'runner down', '$.check_err_at', ?, '$.taken_by', 99) WHERE id = ?`, e.s.nowMS(), r1)

	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	if err := e.s.startOverAfterMove(e.ctx, e.round(r1), e.s.endingShip(e.ctx, e.round(r1)), bp, "", lineageSHA2); err != nil {
		t.Fatal(err)
	}
	r2 := e.newestRoundID()
	if r2 == r1 {
		t.Fatal("expected successor round")
	}
	// Audit 2800.11: successor must NOT inherit check_err or taken_by.
	if got := e.s.checkDidntRun(e.ctx, r2); got != "" {
		t.Fatalf("successor inherited check_err from r1: checkDidntRun=%q", got)
	}
	bp2 := roundBeforePR(e.ctx, e.s.db.R, r2)
	if bp2 == nil || bp2.CheckErr != "" || bp2.CheckErrAt != 0 || bp2.TakenBy != 0 {
		t.Fatalf("successor before_pr did not clear ship/check state: %+v", bp2)
	}
	// Audit 2800.6: successor must STILL see r1's findings in roundContext and againEarlier!
	ctxText := e.s.roundContext(e.ctx, e.round(r2))
	if !strings.Contains(ctxText, "Settled filed issue") || !strings.Contains(ctxText, "filed as "+followup.Key) {
		t.Fatalf("holdOnly successor lost earlier findings in roundContext:\n%s", ctxText)
	}
	loop, err := e.s.againLoopOf(e.ctx, r2, e.round(r2).runID.Int64)
	if err != nil || loop == nil {
		t.Fatalf("againLoopOf = %+v, %v", loop, err)
	}
	if len(loop.earlier) != 0 {
		t.Fatalf("againLoopOf counted roundRestarted r1: %v", loop.earlier)
	}
	earlier, err := e.s.againEarlier(e.ctx, loop, nil)
	if err != nil {
		t.Fatalf("againEarlier: %v", err)
	}
	found := false
	for _, f := range earlier {
		if f.title == "Settled filed issue" && f.filed {
			found = true
		}
	}
	if !found {
		t.Fatalf("holdOnly successor lost filed finding in againEarlier: %+v", earlier)
	}
}

// Audit 2811.4: even when Round 1 has 25+ verified rejections with 200-char
// titles and reasons (far exceeding the 8000-char soft budget), roundContext
// must retain ALL of them (falling back to compact lines instead of dropping).
func TestWP2121LargeRound1RetainsAllLongVerifiedRejectionsBeyondBudget(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	const nRejects = 25
	titles := make([]string, nRejects+1)
	titles[0] = "Trigger round 2 real fix"
	pad := strings.Repeat("x", 160)
	for i := 1; i <= nRejects; i++ {
		titles[i] = fmt.Sprintf("LongRejected-%02d %s", i, pad)
	}
	r1 := e.review(titles...)
	_, au := e.roundAuditRow(r1)
	full, err := e.s.GetAudit(e.ctx, e.admin, au.ID)
	if err != nil || len(full.Findings) != len(titles) {
		t.Fatalf("audit findings = %d, want %d (err=%v)", len(full.Findings), len(titles), err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fixed"}); err != nil {
		t.Fatal(err)
	}
	longNote := "Verified architectural invariant: " + strings.Repeat("r", 170)
	var rejIDs []string
	for i := 1; i <= nRejects; i++ {
		rejIDs = append(rejIDs, full.Findings[i].ID)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: rejIDs, State: "rejected", Note: longNote}); err != nil {
		t.Fatal(err)
	}
	e.j.choice = map[string]string{"": "critical", "fixes": "complete"}
	if res, err := e.shipChecked(e.box, e.task.Key); err != nil || res.Held == "" {
		t.Fatalf("round 1 ship = %+v, %v", res, err)
	}
	r2 := e.newestRoundID()
	ctxText := e.s.roundContext(e.ctx, e.round(r2))
	for i := 1; i <= nRejects; i++ {
		marker := fmt.Sprintf("LongRejected-%02d", i)
		if !strings.Contains(ctxText, marker) {
			t.Errorf("round 2 roundContext dropped verified rejection %s past 8000-char budget", marker)
		}
	}
}

// Audit 2820.3: when a large round's mark check disputes ONE finding via
// [audit.ordinal], only that disputed finding becomes unverified; all other
// upheld rejections stay verified (group 0) and are retained even past the
// 8000-char soft budget.
func TestWP2121UpheldRejectionsStayVerifiedAndRetainedWhenAnotherMarkDisputed(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	const nRejects = 25
	titles := make([]string, nRejects)
	pad := strings.Repeat("x", 160)
	for i := range nRejects {
		titles[i] = fmt.Sprintf("LongUpheld-%02d %s", i+1, pad)
	}
	r1 := e.review(titles...)
	_, au := e.roundAuditRow(r1)
	full, err := e.s.GetAudit(e.ctx, e.admin, au.ID)
	if err != nil || len(full.Findings) != nRejects {
		t.Fatalf("audit findings = %d, want %d (err=%v)", len(full.Findings), nRejects, err)
	}
	longNote := "Verified invariant: " + strings.Repeat("r", 170)
	var rejIDs []string
	for _, f := range full.Findings {
		rejIDs = append(rejIDs, f.ID)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: rejIDs, State: "rejected", Note: longNote}); err != nil {
		t.Fatal(err)
	}
	res, err := e.ship(e.task.Key, ShipPR)
	if err != nil || !strings.Contains(res.Held, "checking your marks") {
		t.Fatalf("round 1 ship = %+v, %v", res, err)
	}
	e.stopWith("Waiting for check.")
	// Check disputes ONLY finding 1 ([au.ID.1]); findings 2..25 are upheld!
	e.endCheck(e.box, "done", fmt.Sprintf("[%d.1] Rejection of finding 1 is wrong", au.ID))
	e.s.Wait()
	var checkID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, r1)).Scan(&checkID); err != nil {
		t.Fatal(err)
	}
	chkFull, err := e.s.GetAudit(e.ctx, e.admin, checkID)
	if err != nil || len(chkFull.Findings) != 1 {
		t.Fatalf("check = %+v, %v", chkFull, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{chkFull.Findings[0].ID}, State: "rejected", Note: "Stand by"}); err != nil {
		t.Fatal(err)
	}
	res, err = e.ship(e.task.Key, ShipPR)
	if err != nil || res.Held == "" {
		t.Fatalf("round 1 after check dispute = %+v, %v", res, err)
	}
	r2 := e.newestRoundID()
	ctxText := e.s.roundContext(e.ctx, e.round(r2))
	// Finding 1 (disputed) must NOT be treated as a verified rejection.
	if strings.Contains(ctxText, "rejected): LongUpheld-01") {
		t.Fatalf("disputed finding 1 was still treated as verified:\n%s", ctxText)
	}
	// Upheld findings 2..25 MUST ALL be retained (group 0) and NOT marked unverified!
	for i := 2; i <= nRejects; i++ {
		marker := fmt.Sprintf("LongUpheld-%02d", i)
		if !strings.Contains(ctxText, marker) {
			t.Errorf("upheld rejection %s was dropped past 8000-char budget because another mark was disputed", marker)
		}
		if strings.Contains(ctxText, "rejected, unverified): "+marker) {
			t.Errorf("upheld rejection %s was mislabeled unverified because another mark was disputed", marker)
		}
	}
}

// Audit 2825.3: at the review cap in holdOnly mode (server-side ship after a
// failed mark check on ShippedHeadSHA), Waypoint must NOT falsely notify that
// it opened the PR unarmed and must NOT schedule a successor round past the cap.
func TestWP2121HoldOnlyCapDoesNotClaimOpenedOrSchedulePastCap(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "high", "Standing race condition")
	for i := 1; i < reviewRoundsCap; i++ {
		e.exec(`INSERT INTO work_log(id, issue_id, kind, state, body, created_at, updated_at, run_id, before_pr)
			SELECT ?, issue_id, 'review', 'done', '', created_at, updated_at, run_id, before_pr FROM work_log WHERE id = ?`, -i, r1)
	}
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fix attempt"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA2}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA2 })
	e.stopWith("Waiting for check.")
	e.s.Wait()
	// Fail the mark check on ShippedHeadSHA so shipAuthorize enters holdOnly mode!
	e.endCheck(e.box, "failed")
	e.s.Wait()
	if len(e.g.created) != 0 {
		t.Fatalf("holdOnly at cap opened %d PRs on unchecked commit", len(e.g.created))
	}
	// Must NOT schedule a successor round past the cap!
	if newest := e.newestRoundID(); newest != r1 {
		t.Fatalf("holdOnly at cap scheduled successor round #%d past cap (r1=%d)", newest, r1)
	}
	// Notification must NOT falsely claim a PR was opened!
	var badNotice int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE body LIKE '%opened the pull request unarmed%'`).Scan(&badNotice); err != nil {
		t.Fatal(err)
	}
	if badNotice != 0 {
		t.Fatal("holdOnly cap notification falsely claimed Waypoint opened the pull request unarmed")
	}
	var goodNotice int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE body LIKE '%did not open a pull request or start another review round%'`).Scan(&goodNotice); err != nil {
		t.Fatal(err)
	}
	if goodNotice == 0 {
		t.Fatal("expected accurate cap-without-PR notification")
	}
	// The halt is final: the round is over, its ship stopped so the server
	// doesn't try it again, and one request asks a person, however often the
	// settled rounds are looked at.
	for range 3 {
		e.setClock(e.clockNow().Add(10 * time.Minute))
		e.s.shipSettledRounds(e.ctx)
		e.s.Wait()
	}
	if rd := e.round(r1); rd.state != RoundDone {
		t.Errorf("holdOnly cap left the round %q, want %q", rd.state, RoundDone)
	}
	if bp := roundBeforePR(e.ctx, e.s.db.R, r1); bp == nil || bp.ShipStop == "" {
		t.Errorf("holdOnly cap left no ship_stop: %+v", bp)
	}
	var reqs, notices int
	if err := e.s.db.R.QueryRow(`SELECT (SELECT count(*) FROM requests WHERE tool_use_id LIKE ?),
		(SELECT count(*) FROM notifications WHERE body LIKE '%did not open a pull request or start another review round%')`, reviewCapRequestKey+"%").Scan(&reqs, &notices); err != nil {
		t.Fatal(err)
	}
	if reqs != 1 || notices != goodNotice {
		t.Errorf("holdOnly cap asked %d times and noticed %d (first pass %d), want one request and no more notices", reqs, notices, goodNotice)
	}
}

// Audit 2825.4: when a holdOnly restart interrupts r1 after its mark check
// failed (with a rejected high finding), uncheckedOf and carryAudits on clean
// successor r2 must STILL report r1's unchecked marks and reopen/carry r1's
// audit to the PR gate.
func TestWP2121HoldOnlyRestartPreservesUncheckedMarksOnSuccessor(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "high", "Unchecked high auth issue")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "rejected", Note: "Not a bug"}); err != nil {
		t.Fatal(err)
	}
	// Simulate holdOnly restart after mark check failed on r1.
	e.exec(`INSERT INTO review_again_decisions(round_id, issue_id, project_id, audit_id, arm, round_index, created_at)
		VALUES (?, ?, ?, ?, ?, 1, ?)`, r1, e.task.ID, e.p.ID, sonnetID, AgainEnough, e.s.nowMS())
	e.exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.check_err', 'runner down', '$.check_err_at', ?) WHERE id = ?`, e.s.nowMS(), r1)
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	if err := e.s.startOverAfterMove(e.ctx, e.round(r1), e.s.endingShip(e.ctx, e.round(r1)), bp, "", lineageSHA2); err != nil {
		t.Fatal(err)
	}
	r2 := e.newestRoundID()
	if r2 == r1 {
		t.Fatal("expected successor round r2")
	}
	if un := e.s.uncheckedOf(e.ctx, e.round(r2), true); !strings.Contains(un, "runner down") {
		t.Fatalf("uncheckedOf(r2) lost r1's failed mark check: %q", un)
	}
	// Carry audits for r2 onto a PR and verify r1's rejected high finding is reopened and carried!
	var forgeID int64
	if err := e.s.db.R.QueryRow(`SELECT forge_id FROM code_audits WHERE id = ?`, sonnetID).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}
	now := e.s.nowMS()
	e.exec(`INSERT INTO pull_requests(forge_id, repo, number, title, url, state, head_ref, base_ref, head_sha, created_at, updated_at)
		VALUES (?, 'acme/app', 404, 'Test PR', 'https://git.example/acme/app/pull/404', 'open', 'wp-1-first', 'main', ?, ?, ?)`,
		forgeID, lineageSHA2, now, now)
	var prRowID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE number = 404`).Scan(&prRowID); err != nil {
		t.Fatal(err)
	}
	e.s.carryAudits(e.ctx, r2, prRowID, 404)
	var prID int64
	if err := e.s.db.R.QueryRow(`SELECT coalesce(pr_id, 0) FROM code_audits WHERE id = ?`, sonnetID).Scan(&prID); err != nil || prID != prRowID {
		t.Fatalf("r1 audit was not carried to PR: pr_id=%d, err=%v", prID, err)
	}
	var state string
	if err := e.s.db.R.QueryRow(`SELECT state FROM code_audit_findings WHERE audit_id = ?`, sonnetID).Scan(&state); err != nil || state != "open" {
		t.Fatalf("r1 unverified rejected high finding was not reopened: state=%q, err=%v", state, err)
	}
}

// Audit 2825.5: when round 1's rejection was verified by a clean done mark
// check and an external push then restarts the round via startOverAfterMove,
// the successor's roundContext and againEarlier must keep that rejection as
// verified (not unverified/dropped).
func TestWP2121ExternalPushPreservesCheckVerifiedRejections(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "high", "Already-verified false positive")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "rejected", Note: "Guarded upstream"}); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": lineageSHA1}
	e.g.heads = map[string]string{"wp-1-first": lineageSHA1}
	e.shipHeld(func(in *OpenPRInput) { in.HeadSHA = lineageSHA1 })
	e.stopWith("Waiting for check.")
	e.s.Wait()
	chk := e.poll(e.admin, e.box, RunnerPoll{})
	if chk.Job == nil {
		t.Fatal("expected check job")
	}
	// Mark check agrees (0 findings), but an external push happened before PR open!
	e.g.tips = map[string]string{"wp-1-first": lineageSHA2}
	e.finishAuditAtSHA(chk.Job, lineageSHA1, "low")
	e.s.Wait()
	r2 := e.newestRoundID()
	if r2 == r1 {
		t.Fatal("expected successor round r2 after external push")
	}
	ctxText := e.s.roundContext(e.ctx, e.round(r2))
	if strings.Contains(ctxText, "rejected, unverified") {
		t.Fatalf("check-verified rejection was mislabeled unverified after external push:\n%s", ctxText)
	}
	if !strings.Contains(ctxText, "(high, rejected): Already-verified false positive") {
		t.Fatalf("roundContext missing verified rejection:\n%s", ctxText)
	}
	loop, err := e.s.againLoopOf(e.ctx, r2, e.round(r2).runID.Int64)
	if err != nil {
		t.Fatalf("againLoopOf: %v", err)
	}
	earlier, err := e.s.againEarlier(e.ctx, loop, nil)
	if err != nil {
		t.Fatalf("againEarlier: %v", err)
	}
	foundVerified := false
	for _, f := range earlier {
		if f.title == "Already-verified false positive" && f.verified && f.state == "rejected" {
			foundVerified = true
		}
	}
	if !foundVerified {
		t.Fatalf("againEarlier dropped or unverified check-verified rejection after external push: %+v", earlier)
	}
}

// WP-2392: at reviewRoundsCap with standing critical/high findings, Waypoint
// never opens an unarmed PR, never sends a false "opened unarmed" notification,
// and escalates cleanly via exactly one idempotent human wp request across
// retries.
func TestWP2121CapNotificationSentOnlyAfterPRCreated(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "high", "Standing race")
	for i := 1; i < reviewRoundsCap; i++ {
		e.exec(`INSERT INTO work_log(id, issue_id, kind, state, body, created_at, updated_at, run_id, before_pr)
			SELECT ?, issue_id, 'review', 'done', '', created_at, updated_at, run_id, before_pr FROM work_log WHERE id = ?`, -i, r1)
	}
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
	e.stopWith("Waiting for cap check.")
	e.s.Wait()
	chk := e.poll(e.admin, e.box, RunnerPoll{})
	if chk.Job == nil {
		t.Fatal("expected check job")
	}
	e.finishAuditAtSHA(chk.Job, lineageSHA2, "low")
	e.s.Wait()
	// Zero PRs opened and zero false "opened unarmed" cap notifications!
	if len(e.g.created) != 0 {
		t.Fatalf("opened %d PRs at failsafe cap, want 0", len(e.g.created))
	}
	var capNotice int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE title LIKE '%hit cap%'`).Scan(&capNotice); err != nil {
		t.Fatal(err)
	}
	if capNotice != 0 {
		t.Fatalf("sent %d false cap-opened notifications even though no PR opened", capNotice)
	}
	var reqCount int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE tool_use_id = ?`, fmt.Sprintf("%s%d", reviewCapRequestKey, r1)).Scan(&reqCount); err != nil || reqCount != 1 {
		t.Fatalf("expected 1 human escalation request at cap, got %d (err=%v)", reqCount, err)
	}
	// Retry wp ship: still no PR opened and still exactly 1 human request!
	res, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = lineageSHA2
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil || res.Pull != nil || !strings.Contains(res.Held, "did not open an unarmed pull request") {
		t.Fatalf("retry at cap = %+v, %v; want held with no PR", res, err)
	}
	var reqCountAfter int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE tool_use_id = ?`, fmt.Sprintf("%s%d", reviewCapRequestKey, r1)).Scan(&reqCountAfter); err != nil || reqCountAfter != 1 {
		t.Fatalf("expected still 1 cap escalation request after retry, got %d (err=%v)", reqCountAfter, err)
	}
}

// Audit 2855.4: the branch-move restart cap counts only CONSECUTIVE restarts
// since the last completed RoundDone round on the branch, not lifetime restarts
// across completed rounds.
func TestWP2121RestartCapCountsConsecutiveSinceLastCompletedRound(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, _ := e.sonnetWinsRound(lineageSHA1, "low", "Minor note")
	// Seed reviewRoundsCap historical restarts BEFORE a completed RoundDone round!
	for i := 1; i <= reviewRoundsCap; i++ {
		e.exec(`INSERT INTO work_log(id, issue_id, kind, state, reason, body, created_at, updated_at, run_id, before_pr)
			SELECT ?, issue_id, 'review', ?, ?, '', created_at, updated_at, run_id, before_pr FROM work_log WHERE id = ?`,
			-100-i, RoundInterrupted, roundRestarted, r1)
	}
	// Seed a completed RoundDone round AFTER those historical restarts and BEFORE r1.
	e.exec(`INSERT INTO work_log(id, issue_id, kind, state, body, created_at, updated_at, run_id, before_pr)
		SELECT ?, issue_id, 'review', ?, '', created_at, updated_at, run_id, before_pr FROM work_log WHERE id = ?`,
		-1, RoundDone, r1)
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	if err := e.s.startOverAfterMove(e.ctx, e.round(r1), e.s.endingShip(e.ctx, e.round(r1)), bp, "", lineageSHA2); err != nil {
		t.Fatal(err)
	}
	r2 := e.newestRoundID()
	if r2 == r1 {
		t.Fatal("startOverAfterMove refused to create successor because historical restarts before a completed round counted toward the consecutive cap")
	}
}

// Audit 2865.2: undecided open findings from an interrupted/restarted round
// must NOT appear in the successor's roundContext under "the agent marked them
// as shown", so the next reviewer evaluates the code fresh instead of assuming
// the defect was already marked.
func TestWP2121RestartedRoundUndecidedOpenFindingsOmittedFromRoundContext(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, _ := e.sonnetWinsRound(lineageSHA1, "critical", "Undecided critical SQL injection")
	// Do NOT mark the finding — leave it state='open', then restart r1 into r2.
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	if err := e.s.startOverAfterMove(e.ctx, e.round(r1), e.s.endingShip(e.ctx, e.round(r1)), bp, "", lineageSHA2); err != nil {
		t.Fatal(err)
	}
	r2 := e.newestRoundID()
	if r2 == r1 {
		t.Fatal("expected successor round r2")
	}
	ctxText := e.s.roundContext(e.ctx, e.round(r2))
	if strings.Contains(ctxText, "Undecided critical SQL injection") || strings.Contains(ctxText, "(critical, open)") {
		t.Fatalf("roundContext included undecided open finding from interrupted round:\n%s", ctxText)
	}
}

// Audit 2864.5: notifyCapOpenedOnce must resolve a recipient BEFORE setting
// cap_notified=true so a call with no recipient doesn't silently burn the flag.
func TestWP2121NotifyCapOpenedOnceDoesNotBurnFlagWithoutRecipient(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, _ := e.sonnetWinsRound(lineageSHA1, "high", "Standing race")
	e.exec(`UPDATE work_log SET session_id = NULL WHERE id = ?`, r1)
	pr := &PRDetail{PRSummary: &PRSummary{ID: 77, Repo: "acme/app", Number: 77, HeadRef: "wp-1-first"}}
	// Nil actor + NULL session_id -> no recipient user: must NOT set cap_notified!
	e.s.notifyCapOpenedOnce(e.ctx, nil, r1, 1, pr)
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	if bp != nil && bp.CapNotified {
		t.Fatalf("notifyCapOpenedOnce burned cap_notified=true when no recipient existed: %+v", bp)
	}
	// Later call with valid actor must succeed and notify once.
	e.s.notifyCapOpenedOnce(e.ctx, e.admin, r1, 1, pr)
	bp = roundBeforePR(e.ctx, e.s.db.R, r1)
	if bp == nil || !bp.CapNotified {
		t.Fatalf("notifyCapOpenedOnce did not set cap_notified=true with valid recipient: %+v", bp)
	}
	var count int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE title LIKE '%hit cap%'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected 1 cap notification, got %d", count)
	}
}

// Audit 2864.6: group-0 entries in roundContext are bounded by the hard ceiling
// (roundEarlierHardChars) so pathological hundreds-of-findings branches cannot
// produce unbounded prompts.
func TestWP2121RoundContextGroup0BoundedByHardCap(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "high", "Seed finding")
	// Seed 450 verified rejections on r1's audit.
	for i := 2; i <= 450; i++ {
		e.exec(`INSERT INTO code_audit_findings(audit_id, ordinal, path, line, severity, title, problem, state, note)
			VALUES (?, ?, 'internal/pkg/very_long_module_name_handler.go', ?, 'high', ?, 'problem', 'rejected', 'reason')`,
			sonnetID, i, i, fmt.Sprintf("Verified-Rejection-%03d with descriptive text for compact budget check", i))
	}
	// Mark r1 done with a clean check audit so all 450 rejections are group 0!
	e.exec(`UPDATE code_audit_findings SET state = 'rejected', note = 'reason' WHERE audit_id = ?`, sonnetID)
	e.exec(`UPDATE work_log SET state = 'done' WHERE id = ?`, r1)
	var forgeID, ownerID int64
	if err := e.s.db.R.QueryRow(`SELECT forge_id, owner_id FROM code_audits WHERE id = ?`, sonnetID).Scan(&forgeID, &ownerID); err != nil {
		t.Fatal(err)
	}
	now := e.s.nowMS()
	e.exec(`INSERT INTO code_audits(project_id, forge_id, owner_id, repo, target, ref, base, title, instructions, models, status, request_key, purpose, created_at)
		VALUES (?, ?, ?, 'acme/app', 'branch', 'wp-1-first', 'main', 'check', 'check', '[]', 'done', ?, ?, ?)`,
		e.p.ID, forgeID, ownerID, fmt.Sprintf(checkAuditKey, r1), AuditCheck, now)
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	if err := e.s.startOverAfterMove(e.ctx, e.round(r1), e.s.endingShip(e.ctx, e.round(r1)), bp, "", lineageSHA2); err != nil {
		t.Fatal(err)
	}
	r2 := e.newestRoundID()
	ctxText := e.s.roundContext(e.ctx, e.round(r2))
	if len(ctxText) > 36000 {
		t.Fatalf("roundContext exceeded hard cap: len=%d", len(ctxText))
	}
	if !strings.Contains(ctxText, "additional earlier findings omitted for length") {
		t.Fatalf("expected omitted-count footer when 450 group-0 entries hit hard cap")
	}
}

// Audit 2864.4: reviewFirstOnce must preserve in.facts.holdOnly across an
// ErrConflict retry so a server-side holdOnly ship at reviewRoundsCap still
// sets capNoOpen instead of losing holdOnly.
func TestWP2121ReviewFirstOnceConflictPreservesHoldOnly(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	e.s.beforeRoundWrite = e.anotherShipWent
	in := OpenPRInput{
		Project: e.p.Key, Repo: "acme/app", Head: "wp-1-first", Base: "main",
		HeadSHA: lineageSHA1, HeadTime: e.clockNow().Unix(), Issue: e.task.Key, For: e.task.Key,
		Review: ShipAuto, byWaypoint: true, holdOnly: true,
		facts: &shipFacts{holdOnly: true},
	}
	_, _, _, err := e.s.reviewFirstOnce(e.ctx, e.ag, e.p, in, "acme/app", "wp-1-first", "main", 0)
	if err != nil {
		t.Fatalf("reviewFirstOnce: %v", err)
	}
	if e.s.beforeRoundWrite != nil {
		t.Fatal("expected beforeRoundWrite race seam to fire")
	}
	if !in.facts.holdOnly {
		t.Fatal("reviewFirstOnce cleared in.facts.holdOnly on ErrConflict retry")
	}
}
