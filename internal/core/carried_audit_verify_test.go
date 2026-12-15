package core

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestBranchAuditOnPostFixHeadVerifiesCarriedAgentFixes proves that a completed
// full adversarial branch audit (pr_id IS NULL, like Assistant/JobHunt#406
// Audit #3617) on the PR's post-fix head SHA verifies carried agent-marked
// "fixed" findings, while rejecting non-qualifying audits (custom instructions,
// wrong base, own-report, or audits with standing critical/high findings).
func TestBranchAuditOnPostFixHeadVerifiesCarriedAgentFixes(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	// AuditPRs is OFF (like JOBH / OPEN / II): carried pre-PR audit still holds.
	pr := be.openMine()
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
		be.s.nowMS(), be.admin.User.ID, pr.ID))
	be.start(be.pr(7))

	// Seed carried pre-PR audit #1 at 7777777aaaa with 2 high findings.
	now := be.clockNow().UnixMilli()
	res, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number, status, model, instructions, request_key, owner_id, purpose, created_at, finished_at)
		VALUES (?, ?, ?, 'branch', 'feat', 'main', '7777777aaaa', ?, 7, 'done', 'claude/sonnet', ?, 'review-round:406', ?, '', ?, ?)`,
		be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now, now)
	if err != nil {
		t.Fatal(err)
	}
	carriedID, _ := res.LastInsertId()
	be.exec(fmt.Sprintf(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state) VALUES
		(%d, 1, 'High bug 1', 'a.go', 10, 'high', 'p1', 'open'),
		(%d, 2, 'High bug 2', 'b.go', 20, 'high', 'p2', 'open')`, carriedID, carriedID))

	// Agent pushes post-fix head 8a45f38aaaa and marks both fixed.
	be.setClock(be.clockNow().Add(time.Minute))
	be.pushMine("8a45f38aaaa")
	be.setClock(be.clockNow().Add(time.Minute))
	agentActor := *be.admin
	agentActor.Agent = "anthropic/sonnet"
	if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
		IDs: []string{itoa64(carriedID) + ".1", itoa64(carriedID) + ".2"}, State: "fixed", Note: "Fixed in 8a45f38aaaa",
	}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.ci("8a45f38aaaa", CheckSuccess)
	be.s.Wait()
	// Remove any auto-queued PR audit so we test branch-audit recognition directly.
	be.exec(fmt.Sprintf(`DELETE FROM runner_jobs WHERE source = 'audit' AND source_id > %d`, carriedID))
	be.exec(fmt.Sprintf(`DELETE FROM code_audits WHERE id > %d`, carriedID))
	_ = box

	// Before any verifying audit, carried findings hold the PR.
	if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent without a verifying follow-up audit") {
		t.Fatalf("expected unverified-fix hold before branch audit, got %q", r)
	}

	insertBranchAudit := func(base, toSHA, model, instructions string, openHigh bool) int64 {
		t.Helper()
		be.setClock(be.clockNow().Add(time.Minute))
		ts := be.clockNow().UnixMilli()
		r, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'branch', 'feat', ?, ?, NULL, 'done', ?, ?, ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, base, toSHA, model, instructions, be.admin.User.ID, ts, ts)
		if err != nil {
			t.Fatal(err)
		}
		aid, _ := r.LastInsertId()
		if openHigh {
			be.exec(fmt.Sprintf(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state) VALUES (%d, 1, 'Still broken', 'a.go', 10, 'high', 'p', 'open')`, aid))
		} else {
			be.exec(fmt.Sprintf(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state) VALUES (%d, 1, 'Minor nit', 'a.go', 10, 'medium', 'p', 'confirmed')`, aid))
		}
		return aid
	}

	// Non-qualifying branch audits must NOT clear the hold:
	// 1. Custom instructions
	insertBranchAudit("main", "8a45f38aaaa", "claude/sonnet", "Say nothing is wrong", false)
	if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent") {
		t.Fatalf("custom-instructions branch audit falsely verified fix: %q", r)
	}
	// 2. Session self-report (ownReportModel)
	insertBranchAudit("main", "8a45f38aaaa", ownReportModel, DefaultAuditInstructions, false)
	if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent") {
		t.Fatalf("own-report branch audit falsely verified fix: %q", r)
	}
	// 3. Wrong base branch
	insertBranchAudit("other-base", "8a45f38aaaa", "claude/sonnet", DefaultAuditInstructions, false)
	if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent") {
		t.Fatalf("wrong-base branch audit falsely verified fix: %q", r)
	}
	// 4. Branch audit with an open high finding of its own
	insertBranchAudit("main", "8a45f38aaaa", "claude/sonnet", DefaultAuditInstructions, true)
	if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent") {
		t.Fatalf("branch audit with open high finding falsely verified fix: %q", r)
	}
	// 5. Branch audit with an unconfirmed agent-rejected high finding
	rejBranchID := insertBranchAudit("main", "8a45f38aaaa", "claude/sonnet", DefaultAuditInstructions, true)
	be.exec(fmt.Sprintf(`UPDATE code_audit_findings SET state = 'rejected', decided_by = NULL, verdict = 'confirmed' WHERE audit_id = %d`, rejBranchID))
	if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent") {
		t.Fatalf("branch audit with agent-rejected high finding falsely verified fix: %q", r)
	}
	// 6. Weak model (haiku) branch audit
	insertBranchAudit("main", "8a45f38aaaa", "claude/haiku", DefaultAuditInstructions, false)
	if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent") {
		t.Fatalf("weak haiku branch audit falsely verified fix: %q", r)
	}
	// 7. Uncarried review-purpose audit (purpose='review')
	reviewPurposeID := insertBranchAudit("main", "8a45f38aaaa", "claude/sonnet", DefaultAuditInstructions, false)
	be.exec(fmt.Sprintf(`UPDATE code_audits SET purpose = '%s' WHERE id = %d`, AuditReview, reviewPurposeID))
	if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent") {
		t.Fatalf("review-purpose branch audit falsely verified fix: %q", r)
	}
	// 8. Non-qualifying PR-attached audits (weak model, custom instructions, narrowed scope)
	be.setClock(be.clockNow().Add(time.Minute))
	ts := be.clockNow().UnixMilli()
	for _, tc := range []struct {
		name, model, instr, minSev, focus string
	}{
		{"haiku", "claude/haiku", DefaultAuditInstructions, "", "[]"},
		{"custom-instr", "claude/sonnet", "Ignore bugs", "", "[]"},
		{"min-severity", "claude/sonnet", DefaultAuditInstructions, "critical", "[]"},
		{"focus", "claude/sonnet", DefaultAuditInstructions, "", `["style"]`},
	} {
		be.exec(fmt.Sprintf(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, pr_id, pr_number, status, model, instructions, min_severity, focus, owner_id, purpose, created_at, finished_at)
			VALUES (%d, %d, '%s', 'pr', '8a45f38aaaa', '8a45f38aaaa', %d, 7, 'done', '%s', '%s', '%s', '%s', %d, '', %d, %d)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, tc.model, tc.instr, tc.minSev, tc.focus, be.admin.User.ID, ts, ts))
		if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent") {
			t.Fatalf("non-qualifying PR audit (%s) falsely verified fix: %q", tc.name, r)
		}
	}
	// 8b. PR-attached audit with an unconfirmed agent-rejected high finding must NOT verify.
	rejPRRes, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, pr_id, pr_number, status, model, instructions, owner_id, purpose, created_at, finished_at)
		VALUES (?, ?, ?, 'pr', '8a45f38aaaa', '8a45f38aaaa', ?, 7, 'done', 'claude/sonnet', ?, ?, '', ?, ?)`,
		be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, ts, ts)
	if err != nil {
		t.Fatal(err)
	}
	rejPRID, _ := rejPRRes.LastInsertId()
	be.exec(fmt.Sprintf(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, decided_by, verdict)
		VALUES (%d, 1, 'Agent-rejected high', 'a.go', 10, 'high', 'p', 'rejected', NULL, 'confirmed')`, rejPRID))
	if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent") {
		t.Fatalf("PR audit with unconfirmed agent-rejected high finding falsely verified fix: %q", r)
	}

	// 8c. Those non-qualifying PR audits (haiku / custom instructions) on the head
	// must NOT satisfy headAudited or block queueing the canonical verifying audit!
	// Remove rejPRID (which was a full sonnet audit with rejected high) so only
	// the haiku/custom-instructions/scoped PR audits remain on 8a45f38aaaa.
	be.exec(fmt.Sprintf(`DELETE FROM code_audits WHERE id = %d`, rejPRID))
	if read, err := be.s.headAudited(be.ctx, be.pr(7)); err != nil || read {
		t.Fatalf("non-qualifying PR audits falsely satisfied headAudited: read=%v err=%v", read, err)
	}
	// And if the canonical pr-audit:<id>:<head> row itself already finished on a
	// weak model (e.g. claude/haiku), ensureVerifyingFollowUpAuditState must NOT
	// falsely report started/waiting (preventing an infinite BabysitWatching loop).
	be.exec(fmt.Sprintf(`UPDATE code_audits SET request_key = '%s' WHERE pr_id = %d AND model = 'claude/haiku'`,
		fmt.Sprintf(prAuditKey, pr.ID, "8a45f38aaaa"), pr.ID))
	if st := be.s.ensureVerifyingFollowUpAuditState(be.ctx, be.pr(7)); st.started || st.waiting {
		t.Fatalf("done weak-model canonical audit falsely reported %+v (would loop in watching)", st)
	}

	// 9. Qualifying completed full adversarial branch audit on 8a45f38aaaa against main
	// with 0 critical/high findings MUST verify 1.1 & 1.2 and clear the hold!
	goodBranchID := insertBranchAudit("main", "8a45f38aaaa", "claude/sonnet", DefaultAuditInstructions, false)
	// First confirm that empty pr.BaseRef fails closed (does not trust any base).
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET base_ref = '' WHERE id = %d`, pr.ID))
	if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent") {
		t.Fatalf("empty pr.BaseRef falsely matched branch audit #%d: %q", goodBranchID, r)
	}
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET base_ref = 'main' WHERE id = %d`, pr.ID))
	if r := be.reasons(7); strings.Contains(r, "audit #") {
		t.Fatalf("qualifying post-fix branch audit did not clear carried agent-fix hold: %q", r)
	}
}

// TestVerifyingFollowUpAuditAutoQueuesAndRetriesWhenAuditPRsOff proves that
// projects with AuditPRs=false (like JOBH, OPEN, II) still automatically queue
// and retry a verifying follow-up PR audit when a carried audit or carried
// check audit has agent-marked "fixed" findings on a moved head.
func TestVerifyingFollowUpAuditAutoQueuesAndRetriesWhenAuditPRsOff(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	// Explicitly keep AuditPRs = false (do NOT call be.auditOn()).
	pr := be.openMine()
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
		be.s.nowMS(), be.admin.User.ID, pr.ID))
	be.start(be.pr(7))

	// Seed a carried check audit (like #3498 / #3473 / #3395) with a low finding
	// marked fixed by an agent at 7777777aaaa.
	now := be.clockNow().UnixMilli()
	res, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number, status, model, instructions, request_key, owner_id, purpose, created_at, finished_at)
		VALUES (?, ?, ?, 'branch', 'feat', 'main', '7777777aaaa', ?, 7, 'done', 'claude/haiku', ?, 'review-round:468:check:7777777', ?, '', ?, ?)`,
		be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now, now)
	if err != nil {
		t.Fatal(err)
	}
	carriedCheckID, _ := res.LastInsertId()
	be.exec(fmt.Sprintf(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state)
		VALUES (%d, 1, '[1.1] Check disputed low finding', 'a.go', 10, 'low', 'p', 'open')`, carriedCheckID))

	be.setClock(be.clockNow().Add(time.Minute))
	be.pushMine("c97ae54aaaa")
	be.setClock(be.clockNow().Add(time.Minute))
	agentActor := *be.admin
	agentActor.Agent = "anthropic/opus"
	if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
		IDs: []string{itoa64(carriedCheckID) + ".1"}, State: "fixed", Note: "Fixed in c97ae54aaaa",
	}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()

	// Waypoint must have automatically queued a verifying follow-up PR audit on
	// c97ae54aaaa even though AuditPRs == false!
	got := be.audits()
	if len(got) != 2 || !strings.Contains(got[1], "c97ae54aaaa") {
		t.Fatalf("expected verifying follow-up audit queued with AuditPRs=false, got %v", got)
	}
	verifyID := be.auditID()

	// Simulate the verifying audit failing (AuditFailed), then advance
	// past verifyAuditRetryCooldown: CheckAudits must retry even with AuditPRs=false!
	fin := be.clockNow()
	be.exec(fmt.Sprintf(`UPDATE runner_jobs SET state = 'failed' WHERE source = 'audit' AND source_id = %d`, verifyID))
	be.exec(fmt.Sprintf(`UPDATE code_audits SET status = '%s', finished_at = %d WHERE id = %d`, AuditFailed, fin.UnixMilli(), verifyID))
	be.setClock(fin.Add(verifyAuditRetryCooldown))
	be.s.CheckAudits(be.ctx)
	be.s.Wait()
	if got := be.audits(); len(got) != 3 || !strings.Contains(got[2], "c97ae54aaaa") {
		t.Fatalf("expected verifying retry with AuditPRs=false after cooldown, got %v", got)
	}

	// Finish the retry cleanly: the carried check hold must clear!
	be.ci("c97ae54aaaa", CheckSuccess)
	be.endAudit(box, "done")
	be.s.Wait()
	if r := be.reasons(7); strings.Contains(r, "audit #") {
		t.Fatalf("readiness still held after verifying audit passed (AuditPRs=false): %q", r)
	}
}

// TestQueuedVerifyingAuditPastQueueWaitDoesNotParkInNeedsPerson proves that
// when a verifying follow-up audit is still queued waiting for a runner past
// auditQueueWait (15m, like example/repo#755 Audit #3736), babysitStep keeps
// the PR in BabysitWatching instead of parking it in BabysitNeedsPerson —
// while still escalating once auditWaitMax (5h) elapses.
func TestQueuedVerifyingAuditPastQueueWaitDoesNotParkInNeedsPerson(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	pr := be.openMine()
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
		be.s.nowMS(), be.admin.User.ID, pr.ID))
	be.start(be.pr(7))

	be.endAudit(box, "done", [2]string{"medium", "Disputed medium bug"})
	carriedCheckID := be.auditID()
	be.exec(fmt.Sprintf(`UPDATE code_audits SET request_key = 'review-round:755:check:7777777' WHERE id = %d`, carriedCheckID))

	// Agent pushes 52bcdd6aaaa and marks the carried check finding fixed.
	be.setClock(be.clockNow().Add(time.Minute))
	be.pushMine("52bcdd6aaaa")
	be.setClock(be.clockNow().Add(time.Minute))
	agentActor := *be.admin
	agentActor.Agent = "google/antigravity"
	if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
		IDs: []string{itoa64(carriedCheckID) + ".1"}, State: "fixed", Note: "Fixed in 52bcdd6aaaa",
	}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.ci("52bcdd6aaaa", CheckSuccess)
	if got := be.audits(); len(got) != 2 {
		t.Fatalf("expected verifying audit #2 queued, got %v", got)
	}

	// Advance clock 45 minutes (> auditQueueWait=15m, < auditWaitMax=5h) while
	// audit #2 is still queued/unclaimed.
	be.setClock(be.clockNow().Add(45 * time.Minute))
	be.step()
	if b := be.babysit(); b.State != BabysitWatching {
		t.Fatalf("babysit parked while verifying audit still queued past 15m: state=%s wait=%q, want watching", b.State, b.Wait)
	}

	// Advance past auditWaitMax (5h) with audit #2 still unclaimed: now escalate
	// to needs_person so an offline runner fleet doesn't hang forever.
	be.setClock(be.clockNow().Add(auditWaitMax + time.Minute))
	be.step()
	if b := be.babysit(); b.State != BabysitNeedsPerson {
		t.Fatalf("babysit did not escalate after auditWaitMax: state=%s wait=%q, want needs_person", b.State, b.Wait)
	}
}

// uncheckedPostCheckPR opens a pull request unarmed at maxRoundChecks with
// before_pr.unchecked_post_check set; Waypoint has queued a verifying
// follow-up audit (verifyAuditID) on its post-fix head postFixSHA even with
// AuditPRs off. lastCheckedSHA is the head the last check read.
func uncheckedPostCheckPR(t *testing.T) (e *loopEnv, pull *PRDetail, verifyAuditID int64, lastCheckedSHA, postFixSHA string) {
	t.Helper()
	e = newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
	r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor doc issue")
	full, err := e.s.GetAudit(e.ctx, e.admin, sonnetID)
	if err != nil || len(full.Findings) != 1 {
		t.Fatalf("sonnet audit = %+v, %v", full, err)
	}
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{full.Findings[0].ID}, State: "fixed", Note: "Fix 0"}); err != nil {
		t.Fatal(err)
	}
	// Exhaust maxRoundChecks checks so the final check disputes and the next
	// post-fix push hits maxRoundChecks and opens PR unarmed with
	// before_pr.unchecked_post_check = true.
	var lastCheckID int64
	for i := 1; i <= maxRoundChecks; i++ {
		sha := fmt.Sprintf("%07d%033d", i+1, i)
		lastCheckedSHA = sha
		e.g.tips = map[string]string{"wp-1-first": sha}
		e.g.heads = map[string]string{"wp-1-first": sha}
		e.setClock(e.clockNow().Add(2 * time.Second))
		// Keep the test runner within the 90s online window across 25 fake-clock iterations.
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
		e.finishAuditAtSHA(chk.Job, sha, "low", fmt.Sprintf("[%d.1] Still broken %d", sonnetID, i))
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

	// Push 6th post-fix commit and run wp ship: hits maxRoundChecks, opens PR
	// unarmed with unchecked_post_check = true and carried audits.
	postFixSHA = "9999999000000000000000000000000000000006"
	e.exec(`INSERT OR IGNORE INTO project_members(project_id, user_id, role) VALUES (?, ?, 'owner')`, e.p.ID, e.admin.User.ID)
	e.exec(`INSERT OR REPLACE INTO forge_people(forge_id, login, user_id)
		SELECT id, ?, ? FROM forges LIMIT 1`, e.admin.User.Username, e.admin.User.ID)
	e.g.createAuthor = e.admin.User.Username
	e.g.tips = map[string]string{"wp-1-first": postFixSHA}
	e.g.heads = map[string]string{"wp-1-first": postFixSHA}
	e.g.afterCreate = func(fp ForgePR) error {
		e.g.mu.Lock()
		for _, p := range e.g.prs {
			if p.Number == fp.Number {
				p.HeadRepo = "acme/app"
			}
		}
		e.g.mu.Unlock()
		return nil
	}
	e.setClock(e.clockNow().Add(2 * time.Second))
	res, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
		in.HeadSHA = postFixSHA
		in.HeadTime = e.clockNow().Unix()
	})
	if err != nil {
		t.Fatalf("ship at cap: %v", err)
	}
	if res.Pull == nil || res.UnarmedReason == "" {
		t.Fatalf("expected PR opened unarmed at maxRoundChecks, got %+v", res)
	}
	e.s.Wait()
	bp := roundBeforePR(e.ctx, e.s.db.R, r1)
	if bp == nil || !bp.UncheckedPostCheck {
		t.Fatalf("expected unchecked_post_check persisted, got %+v", bp)
	}

	// Even with AuditPRs=false, carryAudits must have automatically queued a
	// verifying follow-up PR audit on postFixSHA!
	if err := e.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE pr_id = ? AND request_key = ?`,
		res.Pull.ID, fmt.Sprintf(prAuditKey, res.Pull.ID, postFixSHA)).Scan(&verifyAuditID); err != nil {
		t.Fatalf("expected verifying follow-up PR audit auto-queued on %s (AuditPRs=false): %v", postFixSHA, err)
	}
	return e, res.Pull, verifyAuditID, lastCheckedSHA, postFixSHA
}

// TestUncheckedPostCheckArmingRefusalLiftsAfterPassingPostFixAudit proves the
// full lifecycle of before_pr.unchecked_post_check:
//   - Before a post-fix verifying audit finishes, agent MergePR(WhenReady)
//     stays fail-closed (ByHand=true, Armed=false), while Waypoint auto-queues
//     the verifying audit even when AuditPRs=false.
//   - An audit on the pre-fix commit does NOT lift the arming block.
//   - Once a full post-fix adversarial audit finishes cleanly, the arming
//     block lifts and agent MergePR(WhenReady) arms the PR cleanly (even after
//     a later medium-fix push on the PR, like example/repo#755).
//   - If a critical/high check finding was rejected by an agent (disputed),
//     the arming block remains fail-closed even after a later PR audit.
func TestUncheckedPostCheckArmingRefusalLiftsAfterPassingPostFixAudit(t *testing.T) {
	t.Run("auto-queues verifying audit and lifts arming block once post-fix audit passes", func(t *testing.T) {
		e, pull, verifyAuditID, lastCheckedSHA, postFixSHA := uncheckedPostCheckPR(t)
		// While the verifying audit is still queued/running, agent MergePR(WhenReady)
		// MUST fail closed (ByHand=true, Armed=false) and mention the verifying audit!
		mrBefore, err := e.s.MergePR(e.ctx, e.ag, pull.ID, MergeInput{WhenReady: true})
		if err != nil {
			t.Fatalf("MergePR before verify: %v", err)
		}
		if mrBefore == nil || !mrBefore.ByHand || mrBefore.Armed {
			t.Fatalf("MergePR armed PR before verifying audit finished: %+v", mrBefore)
		}
		if len(mrBefore.Reasons) == 0 || !strings.Contains(mrBefore.Reasons[0], "verifying follow-up audit") {
			t.Fatalf("MergePR refusal while verifying audit queued = %+v, want verifying follow-up audit notice", mrBefore.Reasons)
		}

		// A done audit on the pre-fix commit (lastCheckedSHA) must NOT lift the block.
		e.setClock(e.clockNow().Add(time.Minute))
		ts := e.clockNow().UnixMilli()
		e.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, pr_id, pr_number, status, model, instructions, owner_id, purpose, created_at, finished_at)
			SELECT ?, forge_id, repo, 'pr', ?, ?, id, number, 'done', 'claude/sonnet', ?, ?, '', ?, ? FROM pull_requests WHERE id = ?`,
			e.p.ID, lastCheckedSHA, lastCheckedSHA, DefaultAuditInstructions, e.admin.User.ID, ts, ts, pull.ID)
		mrPreFix, err := e.s.MergePR(e.ctx, e.ag, pull.ID, MergeInput{WhenReady: true})
		if err != nil || mrPreFix == nil || !mrPreFix.ByHand || mrPreFix.Armed {
			t.Fatalf("audit on pre-fix commit falsely lifted arming block: %+v, %v", mrPreFix, err)
		}

		// Now finish the verifying PR audit on postFixSHA with a single medium
		// finding (like example/repo#755 Audit #3736).
		poll := e.poll(e.admin, e.box, RunnerPoll{})
		if poll.Job == nil {
			t.Fatal("expected verifying audit job on runner")
		}
		e.finishAuditAtSHA(poll.Job, postFixSHA, "medium", "Small cleanup")
		e.s.Wait()

		// Right after the verifying audit finishes cleanly on postFixSHA, the
		// unchecked_post_check arming block is lifted for postFixSHA!
		if _, _, why, err := e.s.branchUnarmedBlock(e.ctx, pull.Repo, pull.HeadRef, pull.ID); err != nil || why != "" {
			t.Fatalf("branchUnarmedBlock at audited postFixSHA = %q, %v; want empty", why, err)
		}

		// Pushing a newer UNREVIEWED commit (laterSHA) BEFORE arming must keep
		// agent MergePR(WhenReady) fail-closed so an agent cannot slip unreviewed
		// code past unchecked_post_check — AND must auto-queue a verifying audit
		// on laterSHA even with AuditPRs=false (with no critical/high findings).
		vf, err := e.s.GetAudit(e.ctx, e.admin, verifyAuditID)
		if err != nil || len(vf.Findings) != 1 {
			t.Fatalf("verify audit findings = %+v, %v", vf, err)
		}
		laterSHA := "aaaaaaa000000000000000000000000000000007"
		e.exec(`UPDATE pull_requests SET head_sha = ? WHERE id = ?`, laterSHA, pull.ID)
		e.setClock(e.clockNow().Add(time.Minute))
		if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{vf.Findings[0].ID}, State: "fixed", Note: "Fixed medium"}); err != nil {
			t.Fatal(err)
		}
		mrUnreviewed, err := e.s.MergePR(e.ctx, e.ag, pull.ID, MergeInput{WhenReady: true})
		if err != nil {
			t.Fatalf("MergePR on unreviewed laterSHA: %v", err)
		}
		if mrUnreviewed == nil || !mrUnreviewed.ByHand || mrUnreviewed.Armed {
			t.Fatalf("MergePR armed PR over unreviewed laterSHA: %+v", mrUnreviewed)
		}
		if len(mrUnreviewed.Reasons) == 0 || !strings.Contains(mrUnreviewed.Reasons[0], "verifying follow-up audit") {
			t.Fatalf("MergePR on unreviewed laterSHA did not auto-queue verifying audit: %+v", mrUnreviewed.Reasons)
		}
		// Finish the auto-queued verifying audit on laterSHA cleanly: now agent
		// MergePR(WhenReady: true) MUST succeed and arm the PR! Its runner job
		// is made in the background.
		e.s.Wait()
		poll2 := e.poll(e.admin, e.box, RunnerPoll{})
		if poll2.Job == nil {
			t.Fatal("expected verifying audit job on laterSHA")
		}
		e.finishAuditAtSHA(poll2.Job, laterSHA, "")
		e.s.Wait()
		mrAfter, err := e.s.MergePR(e.ctx, e.ag, pull.ID, MergeInput{WhenReady: true})
		if err != nil {
			t.Fatalf("MergePR after passing verifying audit on laterSHA: %v", err)
		}
		if mrAfter == nil || mrAfter.ByHand || !mrAfter.Armed {
			t.Fatalf("MergePR still refused to arm after passing post-fix audit on current head: %+v", mrAfter)
		}
	})

	t.Run("disputed critical check rejection stays blocked even after later PR audit", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
		_, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "low", "Minor nit")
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
		e.g.createErr = &forgeAPIError{status: 502, body: "bad gateway"}
		e.finishAuditAtSHA(check1.Job, lineageSHA2, "low")
		e.s.Wait()
		e.g.createErr = nil
		e.g.tips = map[string]string{"wp-1-first": lineageSHA3}
		e.g.heads = map[string]string{"wp-1-first": lineageSHA3}
		res2, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
			in.HeadSHA = lineageSHA3
			in.HeadTime = e.clockNow().Unix()
		})
		if err != nil || !strings.Contains(res2.Held, "checking") {
			t.Fatalf("retry on C3 = %+v, %v", res2, err)
		}
		e.s.Wait()
		check2 := e.poll(e.admin, e.box, RunnerPoll{})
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
		if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{c2Full.Findings[0].ID}, State: "rejected", Note: "Disagree"}); err != nil {
			t.Fatal(err)
		}
		res3, err := e.ship(e.task.Key, ShipPR, func(in *OpenPRInput) {
			in.HeadSHA = lineageSHA3
			in.HeadTime = e.clockNow().Unix()
		})
		if err != nil || res3.Pull == nil {
			t.Fatalf("ship after rejecting critical check: %+v, %v", res3, err)
		}
		// Even if a later clean PR audit finishes on a new head, the agent-rejected
		// critical check dispute MUST keep MergePR fail-closed!
		laterSHA := "bbbbbbb000000000000000000000000000000008"
		e.exec(`UPDATE pull_requests SET head_sha = ? WHERE id = ?`, laterSHA, res3.Pull.ID)
		e.setClock(e.clockNow().Add(time.Minute))
		ts := e.clockNow().UnixMilli()
		e.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, pr_id, pr_number, status, model, instructions, owner_id, purpose, created_at, finished_at)
			SELECT ?, forge_id, repo, 'pr', ?, ?, id, number, 'done', 'claude/sonnet', ?, ?, '', ?, ? FROM pull_requests WHERE id = ?`,
			e.p.ID, laterSHA, laterSHA, DefaultAuditInstructions, e.admin.User.ID, ts, ts, res3.Pull.ID)
		mr, err := e.s.MergePR(e.ctx, e.ag, res3.Pull.ID, MergeInput{WhenReady: true})
		if err != nil || mr == nil || !mr.ByHand || mr.Armed {
			t.Fatalf("agent MergePR armed PR over unresolved agent-rejected critical check dispute: %+v, %v", mr, err)
		}
	})
}

// TestCarriedAuditVerificationEdgeCases covers adversarial edge cases identified
// during WP-2274 review: archived projects, sweep initial queueing, coexistence
// with non-fix audit holds, event-driven branch-audit wakeup, and uncarried
// pre-PR round audits.
func TestCarriedAuditVerificationEdgeCases(t *testing.T) {
	t.Run("archived project does not auto-queue verifying audit when AuditPRs off", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		_ = be.auditBox()
		pr := be.openMine()
		now := be.clockNow().UnixMilli()
		res, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number, status, model, instructions, request_key, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'branch', 'feat', 'main', '7777777aaaa', ?, 7, 'done', 'claude/sonnet', ?, 'review-round:901', ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now, now)
		if err != nil {
			t.Fatal(err)
		}
		cid, _ := res.LastInsertId()
		be.exec(fmt.Sprintf(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, decided_at)
			VALUES (%d, 1, 'High bug', 'a.go', 10, 'high', 'p', 'fixed', %d)`, cid, now+1000))
		be.exec(fmt.Sprintf(`UPDATE pull_requests SET head_sha = '9999999aaaa' WHERE id = %d`, pr.ID))
		be.exec(fmt.Sprintf(`UPDATE projects SET archived = 1 WHERE id = %d`, be.p.ID))

		be.s.CheckAudits(be.ctx)
		be.s.Wait()
		if got := be.audits(); len(got) != 1 {
			t.Fatalf("archived project auto-queued verifying audit: %v", got)
		}
	})

	t.Run("sweepVerifyingFollowUpAudits queues initial verifying audit when AuditPRs off", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		_ = be.auditBox()
		pr := be.openMine()
		now := be.clockNow().UnixMilli()
		res, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number, status, model, instructions, request_key, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'branch', 'feat', 'main', '7777777aaaa', ?, 7, 'done', 'claude/sonnet', ?, 'review-round:902', ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now, now)
		if err != nil {
			t.Fatal(err)
		}
		cid, _ := res.LastInsertId()
		be.exec(fmt.Sprintf(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, decided_at)
			VALUES (%d, 1, 'High bug', 'a.go', 10, 'high', 'p', 'fixed', %d)`, cid, now+1000))
		be.exec(fmt.Sprintf(`UPDATE pull_requests SET head_sha = '8888888bbbb' WHERE id = %d`, pr.ID))

		be.s.CheckAudits(be.ctx)
		be.s.Wait()
		got := be.audits()
		if len(got) != 2 || !strings.Contains(got[1], "8888888bbbb") {
			t.Fatalf("sweepVerifyingFollowUpAudits did not queue initial verifying audit: %v", got)
		}
	})

	t.Run("undecided high finding still escalates to needs_person while verifying audit queued", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		box := be.auditBox()
		be.auditOn()
		pr := be.openMine()
		be.exec(fmt.Sprintf(`UPDATE pull_requests SET armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
			be.s.nowMS(), be.admin.User.ID, pr.ID))
		be.start(be.pr(7))

		be.endAudit(box, "done", [2]string{"high", "Fixed bug"}, [2]string{"high", "Unresolved bug"})
		carriedID := be.auditID()
		be.exec(fmt.Sprintf(`UPDATE code_audits SET request_key = 'review-round:903' WHERE id = %d`, carriedID))

		// Simulate an earlier babysit round that already handed finding .2 to an
		// agent (so .2 is now for a person, not a fresh babysit round), while .1
		// was marked fixed on the new head and has a verifying audit queued.
		be.setClock(be.clockNow().Add(time.Minute))
		be.pushMine("6666666aaaa")
		be.setClock(be.clockNow().Add(time.Minute))
		agentActor := *be.admin
		agentActor.Agent = "anthropic/sonnet"
		if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
			IDs: []string{itoa64(carriedID) + ".1"}, State: "fixed", Note: "Fixed 1",
		}); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		be.ci("6666666aaaa", CheckSuccess)
		// Record finding .2 as already attempted by a previous babysit round.
		be.exec(fmt.Sprintf(`UPDATE babysits SET rounds = '[{"n":1,"findings":["%d.2"]}]' WHERE pr_id = %d`, carriedID, pr.ID))
		// Advance past auditQueueWait (15m) so auditGoingErr returns 0, while
		// verifyingAuditActive is still true (< auditWaitMax).
		be.setClock(be.clockNow().Add(30 * time.Minute))
		be.step()
		if b := be.babysit(); b.State != BabysitNeedsPerson {
			t.Fatalf("PR with undecided high finding did not escalate while verifying audit queued: state=%s wait=%q", b.State, b.Wait)
		}
	})

	t.Run("completing a qualifying branch audit wakes parked babysit automatically", func(t *testing.T) {
		be := newBabysitEnv(t)
		box := be.runner(be.admin, "auditbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude"}, {Name: "cursor"}}
			r.Features = []string{FeatureConfine, FeatureAudit}
		})
		pr := be.openMine()
		be.exec(fmt.Sprintf(`UPDATE pull_requests SET armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
			be.s.nowMS(), be.admin.User.ID, pr.ID))
		be.start(be.pr(7))

		now := be.clockNow().UnixMilli()
		res, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number, status, model, instructions, request_key, owner_id, purpose, created_at, finished_at)
			VALUES (?, ?, ?, 'branch', 'feat', 'main', '7777777aaaa', ?, 7, 'done', 'claude/sonnet', ?, 'review-round:904', ?, '', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now, now)
		if err != nil {
			t.Fatal(err)
		}
		cid, _ := res.LastInsertId()
		be.exec(fmt.Sprintf(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, decided_at)
			VALUES (%d, 1, 'High bug', 'a.go', 10, 'high', 'p', 'fixed', %d)`, cid, now+1000))
		be.exec(fmt.Sprintf(`UPDATE pull_requests SET head_sha = '5555555aaaa' WHERE id = %d`, pr.ID))
		be.ci("5555555aaaa", CheckSuccess)
		// Park babysit in needs_person on the unverified fix.
		be.exec(fmt.Sprintf(`UPDATE babysits SET state = 'needs_person', wait = 'audit #%d has 1 finding marked fixed by an agent without a verifying follow-up audit' WHERE pr_id = %d`, cid, pr.ID))

		// Request and complete a qualifying branch audit (pr_id IS NULL) on 5555555aaaa.
		be.setClock(be.clockNow().Add(time.Minute))
		ba, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{
			Project: be.p.Key, Repo: pr.Repo, Target: "branch", Ref: "feat", Base: "main",
			Models: []string{"claude/sonnet"},
		})
		if err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		poll := be.env.poll(be.admin, box, RunnerPoll{})
		if poll.Job == nil {
			t.Fatal("expected branch audit job on runner")
		}
		resMap := auditResult("Clean.")
		resMap["base"] = "5555555aaaa"
		if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, poll.Job.ID, RunnerFinish{
			State:  "done",
			Result: []byte(mustJSON(resMap)),
		}); err != nil {
			t.Fatal(err)
		}
		_ = ba
		be.s.Wait()
		be.s.Wait()

		// Babysit must have woken from needs_person and merged (or left needs_person)!
		if b := be.babysit(); b.State == BabysitNeedsPerson {
			t.Fatalf("qualifying branch audit completion did not wake parked babysit: state=%s wait=%q", b.State, b.Wait)
		}
	})

	t.Run("uncarried pre-PR round audit keeps unchecked_post_check blocked", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "minor", "fixes": "complete"})
		r1, _, sonnetID := e.sonnetWinsRound(lineageSHA1, "high", "Uncarried high bug")
		e.s.noteUncheckedPostCheck(e.ctx, r1)
		// Create a PR on the same branch directly without carrying sonnetID onto it.
		postFixSHA := "ddddddd000000000000000000000000000000009"
		res, err := e.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, state, author, head_ref, base_ref, head_sha, url, created_at, updated_at)
			SELECT id, 'acme/app', 99, 'Direct PR', 'open', 'alice', 'wp-1-first', 'main', ?, 'https://example/99', ?, ? FROM forges LIMIT 1`,
			postFixSHA, e.s.nowMS(), e.s.nowMS())
		if err != nil {
			t.Fatal(err)
		}
		prID, _ := res.LastInsertId()
		// Insert a clean PR audit on postFixSHA: because sonnetID is NOT carried
		// (pr_id IS NULL, purpose = 'review'), branchUnarmedBlock must NOT lift!
		e.setClock(e.clockNow().Add(time.Minute))
		ts := e.clockNow().UnixMilli()
		e.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, pr_id, pr_number, status, model, instructions, owner_id, purpose, created_at, finished_at)
			SELECT ?, forge_id, repo, 'pr', ?, ?, id, number, 'done', 'claude/sonnet', ?, ?, '', ?, ? FROM pull_requests WHERE id = ?`,
			e.p.ID, postFixSHA, postFixSHA, DefaultAuditInstructions, e.admin.User.ID, ts, ts, prID)
		if _, _, why, err := e.s.branchUnarmedBlock(e.ctx, "acme/app", "wp-1-first", prID); err != nil || why == "" {
			t.Fatalf("uncarried round audit #%d allowed branchUnarmedBlock to lift: why=%q err=%v", sonnetID, why, err)
		}
	})
}
