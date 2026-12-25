package core

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// Cancelling a wedged PR audit with requeue stops the old job, releases its
// per-head key, links requeued_as, and atomically creates a replacement audit
// so an armed pull request cannot slip through auto-merge without audit
// coverage (WP-2155).
func TestCancelAndRequeuePRAuditHoldsArmedMergeAndPreservesCoverage(t *testing.T) {
	be := newBabysitEnv(t)
	box := be.auditBox()
	be.auditOn()
	pr := be.openMine()
	be.ci(pr.HeadSHA, CheckSuccess)

	// Take the initial PR audit job so it is actively running ("wedged").
	be.s.Wait()
	firstID := be.auditID()
	firstJob := be.env.poll(be.admin, box, RunnerPoll{}).Job
	if firstJob == nil {
		t.Fatal("expected initial PR audit job")
	}

	// Arm the PR for auto-merge while the audit is running: it must stay held.
	res, err := be.s.MergePR(be.ctx, be.admin, pr.ID, MergeInput{WhenReady: true})
	if err != nil {
		t.Fatalf("arm PR: %v", err)
	}
	if res.Merged || !res.Armed {
		t.Fatalf("expected PR to stay armed while audit #%d runs: %+v", firstID, res)
	}

	// Atomically cancel and requeue the wedged audit.
	repl, err := be.s.CancelAndRequeueAudit(be.ctx, be.admin, firstID, "cli")
	if err != nil {
		t.Fatalf("CancelAndRequeueAudit: %v", err)
	}
	be.s.Wait()

	if repl.ID == firstID || repl.PRID == nil || *repl.PRID != pr.ID {
		t.Fatalf("unexpected replacement audit: %+v", repl)
	}
	if !sameSHA(repl.Ref, pr.HeadSHA) {
		t.Fatalf("replacement ref = %q, want %q", repl.Ref, pr.HeadSHA)
	}

	// Old audit is cancelled, linked via requeued_as, and its runner job stopped.
	old, err := be.s.GetAudit(be.ctx, be.admin, firstID)
	if err != nil {
		t.Fatal(err)
	}
	if old.Status != AuditCancelled || old.RequeuedAs == nil || *old.RequeuedAs != repl.ID {
		t.Fatalf("old audit = status:%s requeued_as:%v, want cancelled -> %d", old.Status, old.RequeuedAs, repl.ID)
	}
	var jobState string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT state FROM runner_jobs WHERE id = ?`, firstJob.ID).Scan(&jobState); err != nil {
		t.Fatal(err)
	}
	if jobState != "cancelled" {
		t.Fatalf("old runner job state = %q, want cancelled", jobState)
	}

	// The armed PR must NOT have merged on the cancel event, and readiness must
	// hold on the replacement audit (not report "ended cancelled").
	if cur := be.pr(7); cur.State == "merged" {
		t.Fatal("armed PR merged after CancelAndRequeueAudit bypassed coverage")
	}
	rd, err := be.s.PRReadiness(be.ctx, be.admin, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rd.Ready || !slicesHas(rd.Reasons, "waiting for audit #"+itoa64(repl.ID)) {
		t.Fatalf("readiness while replacement runs = ready:%v reasons:%q notes:%q", rd.Ready, rd.Reasons, rd.Notes)
	}
	for _, note := range rd.Notes {
		if strings.Contains(note, "ended cancelled") {
			t.Errorf("requeued cancelled audit leaked into readiness notes: %q", note)
		}
	}

	// Requeued-cancelled audit does not satisfy headAudited on its own or
	// shadow newestOf.
	if id, st, err := be.s.newestAudit(be.ctx, pr.ID); err != nil || id != 0 || st != "" {
		t.Fatalf("newestAudit with only requeued-cancelled + active replacement = (%d, %q, %v), want (0, \"\", nil)", id, st, err)
	}

	// Complete the replacement audit with a high finding: merge stays held.
	be.endAudit(box, "done", [2]string{"high", "Race on cancel"})
	if cur := be.pr(7); cur.State == "merged" {
		t.Fatal("PR merged despite high finding on replacement audit")
	}
	rd, err = be.s.PRReadiness(be.ctx, be.admin, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rd.Ready || !slicesHas(rd.Reasons, "audit #"+itoa64(repl.ID)+" has 1 critical or high") {
		t.Fatalf("readiness with replacement finding = ready:%v reasons:%q", rd.Ready, rd.Reasons)
	}

	// A person confirming the finding fixed unblocks auto-merge.
	if _, err := be.s.MarkAuditFindings(be.ctx, be.admin, MarkFindings{IDs: []string{itoa64(repl.ID) + ".1"}, State: "fixed", Note: "verified"}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if cur := be.pr(7); cur.State != "merged" {
		t.Fatalf("PR state after fixing replacement audit finding = %q, want merged", cur.State)
	}
}

// Plain CancelAudit keeps its fail-open waive semantics so operators can still
// waive an audit without triggering an automatic re-queue loop, while a
// requeued-cancelled audit never satisfies headAudited on its own.
func TestPlainCancelWaivesWhileRequeuedCancelDoesNotSatisfyHeadAudited(t *testing.T) {
	be := newBabysitEnv(t)
	be.auditBox()
	be.auditOn()
	pr := be.openMine()
	firstID := be.auditID()

	// Requeue #1 -> #2.
	second, err := be.s.CancelAndRequeueAudit(be.ctx, be.admin, firstID, "cli")
	if err != nil {
		t.Fatalf("CancelAndRequeueAudit: %v", err)
	}
	be.s.Wait()

	// Verify #1 alone would not satisfy headAudited (if #2 were absent).
	if _, err := be.s.db.W.ExecContext(be.ctx, `DELETE FROM code_audits WHERE id = ?`, second.ID); err != nil {
		t.Fatal(err)
	}
	if audited, err := be.s.headAudited(be.ctx, pr); err != nil || audited {
		t.Fatalf("requeued-cancelled audit #%d satisfied headAudited: audited=%v err=%v", firstID, audited, err)
	}
	if !be.owes(pr) {
		t.Fatal("head with only a requeued-cancelled audit should still owe an audit")
	}

	// Because #1 released its pr-audit key, requestHeadAudit can cleanly queue
	// a new canonical PR audit for the same head.
	if waiting, err := be.s.requestHeadAudit(be.ctx, pr); err != nil || !waiting {
		t.Fatalf("requestHeadAudit after requeued cancel = (%v, %v), want (true, nil)", waiting, err)
	}
	thirdID := be.auditID()
	if thirdID == firstID {
		t.Fatal("requestHeadAudit reused the cancelled audit instead of creating a fresh one")
	}

	// Plain CancelAudit on #3 waives coverage (fail-open).
	if _, err := be.s.CancelAudit(be.ctx, be.admin, thirdID); err != nil {
		t.Fatalf("plain CancelAudit: %v", err)
	}
	be.s.Wait()
	if audited, err := be.s.headAudited(be.ctx, pr); err != nil || !audited {
		t.Fatalf("plain cancelled audit should waive headAudited: audited=%v err=%v", audited, err)
	}
	if be.owes(pr) {
		t.Fatal("plain cancelled (waived) audit should not keep owing an audit")
	}
	rd, err := be.s.PRReadiness(be.ctx, be.admin, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slicesHas(rd.Notes, "audit #"+itoa64(thirdID)+" ended cancelled: not holding the merge") {
		t.Fatalf("expected waived-cancel readiness note, got %q", rd.Notes)
	}
}

// Plain-cancelling a stale older audit (e.g. wedged on H1) after a newer head's
// audit finished done with open critical/high findings must never shadow the
// newer done audit in newestOf or let auto-merge bypass those findings (WP-2155).
func TestPlainCancelStaleOlderAuditDoesNotShadowNewerDoneAudit(t *testing.T) {
	be := newBabysitEnv(t)
	box := be.auditBox()
	be.auditOn()
	be.openMine()
	oldID := be.auditID()

	// Take audit #1 so it stays wedged in running.
	be.s.Wait()
	if job := be.env.poll(be.admin, box, RunnerPoll{}).Job; job == nil {
		t.Fatal("expected audit #1 job")
	}

	// Push H2, trigger audit #2, and finish #2 with an open high finding.
	be.pushMine("8888888bbbb")
	pr := be.pr(7)
	be.ci(pr.HeadSHA, CheckSuccess)
	be.ready(pr)
	newID := be.auditID()
	if newID == oldID {
		t.Fatal("expected a second audit for H2")
	}
	be.endAudit(box, "done", [2]string{"high", "Real defect on H2"})

	// Arm the PR: held by #2's high finding.
	if _, err := be.s.MergePR(be.ctx, be.admin, pr.ID, MergeInput{WhenReady: true}); err != nil {
		t.Fatalf("arm PR: %v", err)
	}

	// Advance clock so cancelling stale #1 records a later finished_at than #2.
	be.setClock(be.clockNow().Add(5 * time.Minute))
	if _, err := be.s.CancelAudit(be.ctx, be.admin, oldID); err != nil {
		t.Fatalf("plain cancel stale #1: %v", err)
	}
	be.s.Wait()

	// #2 must still be newestAudit, and the armed PR must NOT merge!
	if id, st, err := be.s.newestAudit(be.ctx, pr.ID); err != nil || id != newID || st != AuditDone {
		t.Fatalf("newestAudit after cancelling stale #1 = (%d, %q, %v), want (%d, done, nil)", id, st, err, newID)
	}
	if cur := be.pr(7); cur.State == "merged" {
		t.Fatal("armed PR merged after plain-cancelling stale audit #1 shadowed #2's high finding")
	}
	rd, err := be.s.PRReadiness(be.ctx, be.admin, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rd.Ready || !slicesHas(rd.Reasons, "audit #"+itoa64(newID)+" has 1 critical or high") {
		t.Fatalf("readiness = ready:%v reasons:%q notes:%q", rd.Ready, rd.Reasons, rd.Notes)
	}
}

// Requeueing the same head multiple times releases each canonical pr-audit key
// cleanly and keeps followUpGoing pointed at the active replacement, without
// letting a requeued-cancelled audit shadow an earlier done audit's findings.
func TestCancelAndRequeueRepeatedPreservesFollowUpAndPriorFindings(t *testing.T) {
	be := newBabysitEnv(t)
	box := be.auditBox()
	be.auditOn()
	be.openMine()

	// Finish an audit on head 1 with an open high finding.
	be.endAudit(box, "done", [2]string{"high", "Old head defect"})
	firstDone := be.auditID()

	// Push head 2 and start its follow-up PR audit.
	be.pushMine("8888888bbbb")
	pr := be.pr(7)
	be.ready(pr)
	a2 := be.auditID()

	// Requeue head 2's audit twice: #a2 -> #a3 -> #a4.
	a3, err := be.s.CancelAndRequeueAudit(be.ctx, be.admin, a2, "cli")
	if err != nil {
		t.Fatalf("first requeue: %v", err)
	}
	be.s.Wait()
	a4, err := be.s.CancelAndRequeueAudit(be.ctx, be.admin, a3.ID, "cli")
	if err != nil {
		t.Fatalf("second requeue: %v", err)
	}
	be.s.Wait()

	// Canonical pr-audit key belongs to #a4, so followUpGoing finds it.
	if going, err := be.s.followUpGoing(be.ctx, pr); err != nil || !going {
		t.Fatalf("followUpGoing after repeated requeue = (%v, %v), want (true, nil)", going, err)
	}

	// Neither #a2 nor #a3 shadows #firstDone in newestAudit.
	if id, st, err := be.s.newestAudit(be.ctx, pr.ID); err != nil || id != firstDone || st != AuditDone {
		t.Fatalf("newestAudit = (%d, %q, %v), want (%d, done, nil)", id, st, err, firstDone)
	}
	if a4.overRef == "" {
		t.Error("replacement follow-up audit lost overRef")
	}
}

// When the PR has moved to a newer head since a wedged audit started, requeue
// audits the new head if unaudited, or refuses cleanly without cancelling the
// old audit if the new head already has its own audit.
func TestCancelAndRequeueOnMovedHead(t *testing.T) {
	be := newBabysitEnv(t)
	be.auditBox()
	be.auditOn()
	pr := be.openMine()
	oldHead := pr.HeadSHA
	oldID := be.auditID()

	// Push a new head (not yet audited).
	be.pushMine("8888888bbbb")
	pr = be.pr(7)

	repl, err := be.s.CancelAndRequeueAudit(be.ctx, be.admin, oldID, "cli")
	if err != nil {
		t.Fatalf("requeue onto unaudited new head: %v", err)
	}
	be.s.Wait()
	if !sameSHA(repl.Ref, "8888888bbbb") {
		t.Fatalf("replacement ref = %q, want 8888888bbbb", repl.Ref)
	}
	// If the branch were reset back to oldHead, oldID does not satisfy headAudited.
	prOld := *pr
	prOld.HeadSHA = oldHead
	if audited, err := be.s.headAudited(be.ctx, &prOld); err != nil || audited {
		t.Fatalf("cancelled old-head audit should not satisfy headAudited on reset: audited=%v err=%v", audited, err)
	}

	// Push a third head and audit it so it already has a canonical pr-audit row.
	be.pushMine("9999999cccc")
	be.ready(be.pr(7))
	thirdID := be.auditID()
	if thirdID == repl.ID {
		t.Fatal("expected a new audit for third head")
	}

	// Requeueing #repl now must fail cleanly because third head already has #thirdID,
	// and #repl must remain untouched.
	if _, err := be.s.CancelAndRequeueAudit(be.ctx, be.admin, repl.ID, "cli"); !IsInvalid(err) || !strings.Contains(err.Error(), "already covers this head") {
		t.Fatalf("requeue onto already-audited head err = %v, want invalid already covers", err)
	}
	curRepl, err := be.s.GetAudit(be.ctx, be.admin, repl.ID)
	if err != nil {
		t.Fatal(err)
	}
	if curRepl.Status == AuditCancelled {
		t.Fatal("refused requeue must not cancel the original audit")
	}
}

type hookGetPRForge struct {
	ForgeClient
	ForgePRs
	onGetPR func(ctx context.Context, fg *Forge, repo string, number int) (*ForgePR, error)
}

func (f hookGetPRForge) GetPR(ctx context.Context, fg *Forge, repo string, number int) (*ForgePR, error) {
	return f.onGetPR(ctx, fg, repo, number)
}

// TOCTOU protection: if the forge already reports the PR merged/closed while
// local DB still says open, or if pull_requests.head_sha moves while GetPR is
// in flight, CancelAndRequeueAudit aborts cleanly and leaves the original audit
// intact (WP-2155).
func TestCancelAndRequeueForgeMergedOrHeadMovedInFlight(t *testing.T) {
	be := newBabysitEnv(t)
	be.auditBox()
	be.auditOn()
	pr := be.openMine()
	id := be.auditID()
	origForge := be.s.Forges
	origPRs := origForge.(ForgePRs)

	// 1. Forge says merged while local DB still says open.
	be.s.Forges = hookGetPRForge{
		ForgeClient: origForge,
		ForgePRs:    origPRs,
		onGetPR: func(ctx context.Context, fg *Forge, repo string, number int) (*ForgePR, error) {
			fp, err := origPRs.GetPR(ctx, fg, repo, number)
			if err != nil {
				return nil, err
			}
			cp := *fp
			cp.State = "merged"
			cp.MergeSHA = "deadbeef1234"
			return &cp, nil
		},
	}
	if _, err := be.s.CancelAndRequeueAudit(be.ctx, be.admin, id, "cli"); !IsInvalid(err) || !strings.Contains(err.Error(), "is merged") {
		t.Fatalf("forge-merged requeue err = %v, want invalid is merged", err)
	}
	if got, err := be.s.GetAudit(be.ctx, be.admin, id); err != nil || got.Status == AuditCancelled {
		t.Fatalf("audit cancelled despite forge reporting merged: %+v %v", got, err)
	}

	// 2. DB head_sha moves while prepareAudit's GetPR call is in flight.
	be.s.Forges = hookGetPRForge{
		ForgeClient: origForge,
		ForgePRs:    origPRs,
		onGetPR: func(ctx context.Context, fg *Forge, repo string, number int) (*ForgePR, error) {
			fp, err := origPRs.GetPR(ctx, fg, repo, number)
			if err != nil {
				return nil, err
			}
			be.exec(`UPDATE pull_requests SET head_sha = 'fedcba987654' WHERE id = ` + itoa64(pr.ID))
			return fp, nil
		},
	}
	if _, err := be.s.CancelAndRequeueAudit(be.ctx, be.admin, id, "cli"); !IsInvalid(err) || !strings.Contains(err.Error(), "moved to") {
		t.Fatalf("in-flight head move err = %v, want invalid moved to", err)
	}
	be.s.Forges = origForge
	if got, err := be.s.GetAudit(be.ctx, be.admin, id); err != nil || got.Status == AuditCancelled {
		t.Fatalf("audit cancelled despite head moving mid-requeue: %+v %v", got, err)
	}
}

// Failures while preparing the replacement (forge down, no capable runner,
// merged PR, already-ended audit, or internal/managed audits) leave the
// original audit untouched instead of silently cancelling it.
func TestCancelAndRequeueFailureLeavesOriginalAuditIntact(t *testing.T) {
	be := newBabysitEnv(t)
	box := be.auditBox()
	be.auditOn()
	pr := be.openMine()
	id := be.auditID()

	// 1. Forge error leaves original audit active.
	origForge := be.s.Forges
	be.s.Forges = hookGetPRForge{
		ForgeClient: origForge,
		ForgePRs:    origForge.(ForgePRs),
		onGetPR:     func(context.Context, *Forge, string, int) (*ForgePR, error) { return nil, errors.New("forge 503") },
	}
	if _, err := be.s.CancelAndRequeueAudit(be.ctx, be.admin, id, "cli"); err == nil {
		t.Fatal("expected error when forge GetPR fails")
	}
	be.s.Forges = origForge
	if got, err := be.s.GetAudit(be.ctx, be.admin, id); err != nil || got.Status == AuditCancelled {
		t.Fatalf("audit cancelled despite forge failure: %+v %v", got, err)
	}

	// 2. No capable runner leaves original audit active.
	be.exec(`UPDATE runners SET clis = '[]' WHERE id = ` + itoa64(box.ID))
	if _, err := be.s.CancelAndRequeueAudit(be.ctx, be.admin, id, "cli"); !IsInvalid(err) {
		t.Fatalf("requeue with no capable runner err = %v, want invalid", err)
	}
	be.exec(`UPDATE runners SET clis = '[{"name":"cursor"}]' WHERE id = ` + itoa64(box.ID))
	if got, err := be.s.GetAudit(be.ctx, be.admin, id); err != nil || got.Status == AuditCancelled {
		t.Fatalf("audit cancelled despite missing runner: %+v %v", got, err)
	}

	// 3. Merged PR refuses requeue and leaves original audit intact.
	be.exec(`UPDATE pull_requests SET state = 'merged' WHERE id = ` + itoa64(pr.ID))
	if _, err := be.s.CancelAndRequeueAudit(be.ctx, be.admin, id, "cli"); !IsInvalid(err) || !strings.Contains(err.Error(), "is merged") {
		t.Fatalf("requeue on merged PR err = %v", err)
	}
	be.exec(`UPDATE pull_requests SET state = 'open' WHERE id = ` + itoa64(pr.ID))

	// 4. Internal Waypoint-managed purpose audits cannot be requeued directly,
	// and non-persons receive ErrForbidden on AuditObjective.
	for _, purpose := range []string{AuditFootprint, AuditCheck, AuditReview} {
		be.exec(`UPDATE code_audits SET purpose = '` + purpose + `' WHERE id = ` + itoa64(id))
		if _, err := be.s.CancelAndRequeueAudit(be.ctx, be.admin, id, "cli"); !IsInvalid(err) || !strings.Contains(err.Error(), "managed by Waypoint") {
			t.Fatalf("requeue on %s audit err = %v", purpose, err)
		}
	}
	be.exec(`UPDATE code_audits SET purpose = 'objective' WHERE id = ` + itoa64(id))
	if _, err := be.s.CancelAndRequeueAudit(be.ctx, be.agent, id, "cli"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("agent requeue on objective audit err = %v, want ErrForbidden", err)
	}
	if _, err := be.s.CancelAndRequeueAudit(be.ctx, be.admin, id, "cli"); !IsInvalid(err) || !strings.Contains(err.Error(), "managed by Waypoint") {
		t.Fatalf("person requeue on objective audit err = %v, want invalid", err)
	}
	be.exec(`UPDATE code_audits SET purpose = '' WHERE id = ` + itoa64(id))

	// 5. Already-ended audit is refused with a rerun hint.
	if _, err := be.s.CancelAudit(be.ctx, be.admin, id); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.CancelAndRequeueAudit(be.ctx, be.admin, id, "cli"); !IsInvalid(err) || !strings.Contains(err.Error(), "rerun") {
		t.Fatalf("requeue on ended audit err = %v", err)
	}
}

// Review-round keyed audits and automation/workflow keyed audits are refused
// cleanly so CancelAndRequeueAudit never detaches a round or orphans an
// automation step (WP-2155).
func TestCancelAndRequeueRefusesManagedKeyedAudits(t *testing.T) {
	be := newBabysitEnv(t)
	be.auditBox()
	be.auditOn()
	pr := be.openMine()
	be.exec(`DELETE FROM code_audits WHERE pr_id = ` + itoa64(pr.ID))

	insert := func(key string) int64 {
		res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
			project_id, forge_id, repo, target, ref, base, pr_id, pr_number, title, instructions, prompt, models,
			post_comment, fix, owner_id, requested_via, request_key, status, purpose, created_at)
			VALUES (?, ?, ?, 'branch', ?, 'main', ?, ?, 'managed audit', 'look', 'prompt', '[{"cli":"cursor","model":"grok-4.7-high"}]',
			0, 0, ?, 'system', ?, 'running', '', ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.HeadSHA, pr.ID, pr.Number, be.admin.User.ID, key, be.s.nowMS())
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}

	roundID := insert("review-round:42")
	if _, err := be.s.CancelAndRequeueAudit(be.ctx, be.admin, roundID, "cli"); !IsInvalid(err) || !strings.Contains(err.Error(), "review round") {
		t.Fatalf("review-round requeue err = %v, want invalid review round", err)
	}
	if got, err := be.s.GetAudit(be.ctx, be.admin, roundID); err != nil || got.Status != AuditRunning {
		t.Fatalf("review-round audit changed: %+v %v", got, err)
	}

	autoID := insert("auto:7:step1")
	if _, err := be.s.CancelAndRequeueAudit(be.ctx, be.admin, autoID, "cli"); !IsInvalid(err) || !strings.Contains(err.Error(), "automation") {
		t.Fatalf("automation-keyed requeue err = %v, want invalid automation", err)
	}
	if got, err := be.s.GetAudit(be.ctx, be.admin, autoID); err != nil || got.Status != AuditRunning {
		t.Fatalf("automation audit changed: %+v %v", got, err)
	}
}

// Active waiting review rounds reusing a canonical pr-audit:* row are
// atomically repointed to the replacement audit so the round tracks it rather
// than falling back on the cancellation (WP-2155).
func TestCancelAndRequeueRepointsActiveReviewRound(t *testing.T) {
	be := newBabysitEnv(t)
	be.auditBox()
	be.auditOn()
	be.openMine()
	firstID := be.auditID()

	iss, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Review task"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO work_log(issue_id, kind, state, audit_id, audit_at, audit_note, created_at, updated_at)
		VALUES (?, 'review', 'pending', ?, ?, '', ?, ?)`,
		iss.ID, firstID, be.s.nowMS(), be.s.nowMS(), be.s.nowMS())
	if err != nil {
		t.Fatal(err)
	}
	roundID, _ := res.LastInsertId()

	repl, err := be.s.CancelAndRequeueAudit(be.ctx, be.admin, firstID, "cli")
	if err != nil {
		t.Fatalf("CancelAndRequeueAudit: %v", err)
	}
	be.s.Wait()

	var auditID int64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT audit_id FROM work_log WHERE id = ?`, roundID).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	if auditID != repl.ID {
		t.Fatalf("work_log.audit_id = %d, want repointed replacement %d", auditID, repl.ID)
	}
	if be.s.roundHoldsAudit(be.ctx, firstID) {
		t.Fatal("cancelled audit should no longer be held by review round")
	}
	if !be.s.roundHoldsAudit(be.ctx, repl.ID) {
		t.Fatal("replacement audit should be held by the active review round")
	}
}

// Another project editor without their own audit runner can safely requeue a
// PR's own audit (using the PR's babysit owner's runner), while a viewer is
// refused, and a disabled or removed previous owner is never selected.
func TestCancelAndRequeuePermissionsAndOwnerResolution(t *testing.T) {
	be := newBabysitEnv(t)
	be.auditBox()
	be.auditOn()
	be.openMine()
	id := be.auditID()

	viewerU, err := be.s.CreateUser(be.ctx, SystemActor(), CreateUserInput{Username: "viewer", Email: "v@example.com", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	editorU, err := be.s.CreateUser(be.ctx, SystemActor(), CreateUserInput{Username: "editor", Email: "e@example.com", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	formerU, err := be.s.CreateUser(be.ctx, SystemActor(), CreateUserInput{Username: "former", Email: "f@example.com", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, viewerU.Username, "viewer"); err != nil {
		t.Fatal(err)
	}
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, editorU.Username, "editor"); err != nil {
		t.Fatal(err)
	}

	if _, err := be.s.CancelAndRequeueAudit(be.ctx, &Actor{User: viewerU}, id, "cli"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("viewer requeue err = %v, want ErrForbidden", err)
	}
	repl, err := be.s.CancelAndRequeueAudit(be.ctx, &Actor{User: editorU}, id, "cli")
	if err != nil {
		t.Fatalf("editor requeue of PR audit failed: %v", err)
	}
	if repl.ownerID != be.admin.User.ID {
		t.Fatalf("replacement ownerID = %d, want babysit owner %d", repl.ownerID, be.admin.User.ID)
	}
	if repl.RequestedBy != nil {
		t.Fatalf("replacement requested_by = %+v, want nil for session-less system PR audit (audit 2706.2)", repl.RequestedBy)
	}

	// If babysit owner has no runner and prevOwner is not an active project
	// editor, prevOwner's runner must NOT be used.
	be.runner(&Actor{User: formerU}, "former-box", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}}
		r.Features = []string{FeatureConfine, FeatureAudit}
	})
	be.exec(`UPDATE runners SET clis = '[]' WHERE owner_id = ` + itoa64(be.admin.User.ID))
	be.exec(`UPDATE code_audits SET owner_id = ` + itoa64(formerU.ID) + ` WHERE id = ` + itoa64(repl.ID))
	if _, err := be.s.CancelAndRequeueAudit(be.ctx, &Actor{User: editorU}, repl.ID, "cli"); !IsInvalid(err) {
		t.Fatalf("requeue with non-member prevOwner err = %v, want invalid", err)
	}
}

// Concurrent CancelAndRequeueAudit calls on the same audit produce exactly one
// replacement and fail the loser cleanly.
func TestCancelAndRequeueConcurrentRace(t *testing.T) {
	be := newBabysitEnv(t)
	be.auditBox()
	be.auditOn()
	be.openMine()
	id := be.auditID()

	var wg sync.WaitGroup
	errs := make([]error, 2)
	repls := make([]*CodeAudit, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			repls[idx], errs[idx] = be.s.CancelAndRequeueAudit(be.ctx, be.admin, id, "cli")
		}(i)
	}
	wg.Wait()
	be.s.Wait()

	ok, failed := 0, 0
	for i := range 2 {
		if errs[i] == nil {
			ok++
		} else if IsInvalid(errs[i]) {
			failed++
		} else {
			t.Errorf("unexpected error from goroutine %d: %v", i, errs[i])
		}
	}
	if ok != 1 || failed != 1 {
		t.Fatalf("concurrent requeue results: ok=%d failed=%d errs=%v", ok, failed, errs)
	}
	if got := be.audits(); len(got) != 2 {
		t.Fatalf("audits after concurrent requeue = %v, want exactly 2", got)
	}
}

// Requeueing a session-linked blocking audit as a different person (no session)
// carries session_id, blocking, requested_by, and requested_agent onto the
// replacement, suppresses premature cancellation wakeups for the replaced row,
// and delivers the replacement's findings to the original waiting session
// (WP-2155, audits 2701.1 & 2705.1).
func TestCancelAndRequeuePreservesSessionAndBlocking(t *testing.T) {
	be := newBabysitEnv(t)
	be.auditBox()

	// Create a second project editor with their own audit runner who will
	// requeue the agent's wedged session-linked audit.
	otherU, err := be.s.CreateUser(be.ctx, SystemActor(), CreateUserInput{Username: "ops", Email: "ops@example.com", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, otherU.Username, "editor"); err != nil {
		t.Fatal(err)
	}
	otherActor := &Actor{User: otherU}
	otherBox := be.runner(otherActor, "ops-box", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}}
		r.Features = []string{FeatureConfine, FeatureAudit}
	})

	// Ask for a blocking repo audit from the agent's session (owned by be.admin).
	orig, err := be.s.RequestAudit(be.ctx, be.agent, AuditInput{
		Project:  be.p.Key,
		Repo:     "me/app",
		Target:   "repo",
		Ref:      "main",
		Blocking: true,
		Via:      "cli",
	})
	if err != nil {
		t.Fatalf("RequestAudit: %v", err)
	}
	be.s.Wait()
	if orig.sessionID != be.agent.Session || !orig.blocking {
		t.Fatalf("original audit = session:%d blocking:%v, want session:%d blocking:true", orig.sessionID, orig.blocking, be.agent.Session)
	}

	// A different person with no session requeues the wedged audit.
	repl, err := be.s.CancelAndRequeueAudit(be.ctx, otherActor, orig.ID, "cli")
	if err != nil {
		t.Fatalf("CancelAndRequeueAudit: %v", err)
	}
	be.s.Wait()

	if repl.sessionID != be.agent.Session || !repl.blocking {
		t.Fatalf("replacement audit = session:%d blocking:%v, want session:%d blocking:true", repl.sessionID, repl.blocking, be.agent.Session)
	}
	if repl.RequestedBy == nil || repl.RequestedBy.ID != be.agent.User.ID {
		t.Fatalf("replacement requested_by = %+v, want original asker %d (not requeuer %d)", repl.RequestedBy, be.agent.User.ID, otherU.ID)
	}
	if repl.Agent != be.agent.AgentName() {
		t.Fatalf("replacement agent = %q, want original asking agent %q", repl.Agent, be.agent.AgentName())
	}

	// The replaced cancellation must not prematurely wake the waiting session.
	var cancelMsgs int
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM session_messages WHERE session_id = ? AND step_key = ?`,
		be.agent.Session, auditNewsKey(orig.ID, AuditCancelled)).Scan(&cancelMsgs); err != nil {
		t.Fatal(err)
	}
	if cancelMsgs != 0 {
		t.Fatalf("requeued cancellation sent %d premature message(s) to waiting session", cancelMsgs)
	}

	// Finish the replacement audit on ops-box: the waiting session receives its news.
	w := be.env.poll(otherActor, otherBox, RunnerPoll{})
	if w.Job == nil {
		t.Fatal("expected replacement audit job on ops-box")
	}
	res := auditResult("Read it.", map[string]any{"title": "Missing guard", "path": "internal/export.go", "line": 10, "severity": "medium", "problem": "p", "confirm": "c"})
	if _, err := be.s.FinishRunnerJob(be.ctx, otherActor, w.Job.ID, RunnerFinish{State: "done", Result: []byte(mustJSON(res))}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.s.Wait()

	var doneMsgs int
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM session_messages WHERE session_id = ? AND step_key = ?`,
		be.agent.Session, auditNewsKey(repl.ID, AuditDone)).Scan(&doneMsgs); err != nil {
		t.Fatal(err)
	}
	if doneMsgs != 1 {
		t.Fatalf("replacement done messages to waiting session = %d, want 1", doneMsgs)
	}
}

// Rerunning an already plain-cancelled canonical PR audit (e.g. a wedged audit
// cancelled without --requeue) repairs coverage by releasing its pr-audit key,
// linking requeued_as, and creating a canonical pr-audit replacement without
// attributing the requester to the operator (WP-2155, audits 2706.1 & 2706.2).
func TestRerunCancelledPRAuditRestoresCanonicalCoverage(t *testing.T) {
	be := newBabysitEnv(t)
	box := be.auditBox()
	be.auditOn()
	pr := be.openMine()
	firstID := be.auditID()

	// Plain-cancel the wedged PR audit first.
	if _, err := be.s.CancelAudit(be.ctx, be.admin, firstID); err != nil {
		t.Fatalf("plain CancelAudit: %v", err)
	}
	be.s.Wait()

	// Another editor without their own runner repairs it via RerunAudit.
	opsU, err := be.s.CreateUser(be.ctx, SystemActor(), CreateUserInput{Username: "ops2", Email: "ops2@example.com", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, opsU.Username, "editor"); err != nil {
		t.Fatal(err)
	}
	opsActor := &Actor{User: opsU}

	repl, err := be.s.RerunAudit(be.ctx, opsActor, firstID, "cli")
	if err != nil {
		t.Fatalf("RerunAudit on cancelled PR audit: %v", err)
	}
	be.s.Wait()

	wantKey := "pr-audit:" + itoa64(pr.ID) + ":" + strings.ToLower(pr.HeadSHA)
	if repl.ID == firstID || repl.requestKey != wantKey {
		t.Fatalf("replacement = id:%d key:%q, want new id with key %q", repl.ID, repl.requestKey, wantKey)
	}
	if repl.RequestedBy != nil {
		t.Fatalf("repaired system PR audit should keep requested_by=nil, got %+v", repl.RequestedBy)
	}
	old, err := be.s.GetAudit(be.ctx, be.admin, firstID)
	if err != nil {
		t.Fatal(err)
	}
	if old.RequeuedAs == nil || *old.RequeuedAs != repl.ID {
		t.Fatalf("old cancelled audit requeued_as = %v, want %d", old.RequeuedAs, repl.ID)
	}

	// Finishing the replacement audit must not send an unsolicited notification
	// to the operator who ran rerun.
	be.endAudit(box, "done")
	var notices int
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM notifications WHERE user_id = ? AND kind = ?`, opsU.ID, NotifyAudit).Scan(&notices); err != nil {
		t.Fatal(err)
	}
	if notices != 0 {
		t.Fatalf("operator received %d unsolicited audit notifications, want 0", notices)
	}
}

// Manual PR audits (no pr-audit:* key) also enforce the merged/closed PR guard
// on CancelAndRequeueAudit (WP-2155, audit 2706.3).
func TestCancelAndRequeueManualPRAuditRefusesMergedOrClosedPR(t *testing.T) {
	be := newBabysitEnv(t)
	be.auditBox()
	pr := be.openMine()

	manual, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{
		Project: be.p.Key,
		Repo:    pr.Repo,
		Target:  "pr",
		PR:      pr.Number,
		Via:     "cli",
	})
	if err != nil {
		t.Fatalf("RequestAudit manual PR: %v", err)
	}
	be.s.Wait()

	// 1. Forge reports closed while DB still says open -> refused, manual intact.
	origForge := be.s.Forges
	origPRs := origForge.(ForgePRs)
	be.s.Forges = hookGetPRForge{
		ForgeClient: origForge,
		ForgePRs:    origPRs,
		onGetPR: func(ctx context.Context, fg *Forge, repo string, number int) (*ForgePR, error) {
			fp, err := origPRs.GetPR(ctx, fg, repo, number)
			if err != nil {
				return nil, err
			}
			cp := *fp
			cp.State = "closed"
			return &cp, nil
		},
	}
	if _, err := be.s.CancelAndRequeueAudit(be.ctx, be.admin, manual.ID, "cli"); !IsInvalid(err) || !strings.Contains(err.Error(), "is closed") {
		t.Fatalf("manual PR requeue on forge-closed PR err = %v, want invalid is closed", err)
	}
	be.s.Forges = origForge

	// 2. DB says merged -> refused inside tx, manual intact.
	be.exec(`UPDATE pull_requests SET state = 'merged' WHERE id = ` + itoa64(pr.ID))
	if _, err := be.s.CancelAndRequeueAudit(be.ctx, be.admin, manual.ID, "cli"); !IsInvalid(err) || !strings.Contains(err.Error(), "is merged") {
		t.Fatalf("manual PR requeue on DB-merged PR err = %v, want invalid is merged", err)
	}
	got, err := be.s.GetAudit(be.ctx, be.admin, manual.ID)
	if err != nil || got.Status == AuditCancelled {
		t.Fatalf("manual PR audit cancelled despite closed/merged refusal: %+v %v", got, err)
	}
}
