package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/needsperson"
)

type transientGetPRForge struct {
	*shipForge
	fail *atomic.Bool
}

func (f transientGetPRForge) GetPR(ctx context.Context, fg *Forge, repo string, number int) (*ForgePR, error) {
	if f.fail.Load() {
		return nil, errors.New("HTTP 502 bad gateway")
	}
	return f.shipForge.GetPR(ctx, fg, repo, number)
}

// seedCarriedUnverifiedFix sets up an armed PR #7 with a carried pre-PR audit
// on 7777777aaaa whose high finding was marked fixed by an agent after pushing
// to newHead (with CI green on newHead and any auto-queued PR audit cleared so
// each test controls what sits on newHead).
func seedCarriedUnverifiedFix(t *testing.T, be *bsEnv, newHead string) (*PullRequest, int64) {
	t.Helper()
	pr := be.openMine()
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET armed_at = %d, armed_by = %d, armed_style = 'merge' WHERE id = %d`,
		be.s.nowMS(), be.admin.User.ID, pr.ID))
	be.start(be.pr(7))

	now := be.clockNow().UnixMilli()
	res, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number, status, model, instructions, request_key, owner_id, purpose, created_at, finished_at)
		VALUES (?, ?, ?, 'branch', 'feat', 'main', '7777777aaaa', ?, 7, 'done', 'claude/sonnet', ?, 'review-round:502', ?, '', ?, ?)`,
		be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now, now)
	if err != nil {
		t.Fatal(err)
	}
	carriedID, _ := res.LastInsertId()
	be.exec(fmt.Sprintf(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state)
		VALUES (%d, 1, 'High bug', 'a.go', 10, 'high', 'p1', 'open')`, carriedID))

	be.setClock(be.clockNow().Add(time.Minute))
	be.pushMine(newHead)
	be.setClock(be.clockNow().Add(time.Minute))
	agentActor := *be.admin
	agentActor.Agent = "google/antigravity"
	if _, err := be.s.MarkAuditFindings(be.ctx, &agentActor, MarkFindings{
		IDs: []string{itoa64(carriedID) + ".1"}, State: "fixed", Note: "Fixed in " + newHead,
	}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.ci(newHead, CheckSuccess)
	be.s.Wait()
	// Remove any auto-queued audit from push/mark so the test controls the state.
	be.exec(fmt.Sprintf(`DELETE FROM runner_jobs WHERE source = 'audit' AND source_id > %d`, carriedID))
	be.exec(fmt.Sprintf(`DELETE FROM code_audits WHERE id > %d`, carriedID))
	return be.pr(7), carriedID
}

// WP-2734: when a PR with unverified agent-marked fixes moves to a new head
// whose forge mergeability is still "checking", babysitStep must stay in
// BabysitWatching instead of immediately parking in BabysitNeedsPerson, and
// enqueue the verifying follow-up audit once mergeability resolves.
func TestVerifyingAuditCheckingMergeabilityDoesNotParkInNeedsPerson(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	pr, _ := seedCarriedUnverifiedFix(t, be, "8a45f38aaaa")

	// Simulate forge still computing mergeability on the new head: Forgejo
	// reports mergeable=false right after a push while calculating mergeability
	// (mergeState returns conflict=false, checking=true).
	be.sg.mu.Lock()
	if fp := be.sg.prs[mk(be.f, pr.Repo, pr.Number)]; fp != nil {
		f := false
		fp.Mergeable = &f
	}
	be.sg.mu.Unlock()
	nowMS := be.s.nowMS()
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET mergeable = 0, mergeable_since = %d, mergeable_read_at = NULL, head_at = %d, updated_at = %d WHERE id = %d`,
		nowMS, nowMS, nowMS, pr.ID))
	be.step()

	b := be.babysit()
	if b.State != BabysitWatching {
		t.Fatalf("babysit parked during mergeability checking: state=%s wait=%q, want watching", b.State, b.Wait)
	}
	if !strings.Contains(b.Wait, "mergeability") {
		t.Fatalf("expected mergeability wait note, got %q", b.Wait)
	}

	// Once forge finishes computing mergeable=1, babysitStep enqueues the
	// verifying follow-up audit and clears the hold when it finishes cleanly.
	be.sg.mu.Lock()
	if fp := be.sg.prs[mk(be.f, pr.Repo, pr.Number)]; fp != nil {
		tr := true
		fp.Mergeable = &tr
	}
	be.sg.mu.Unlock()
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET mergeable = 1, updated_at = %d WHERE id = %d`, be.s.nowMS(), pr.ID))
	be.setClock(be.clockNow().Add(time.Minute))
	be.step()
	if got := be.audits(); len(got) != 2 || !strings.Contains(got[1], "8a45f38aaaa") {
		t.Fatalf("expected verifying follow-up audit queued after mergeable=1, got %v", got)
	}
	be.endAudit(box, "done")
	be.step()
	if r := be.reasons(7); strings.Contains(r, "marked fixed by an agent") {
		t.Fatalf("unverified hold remained after verifying audit finished: %q", r)
	}
}

// WP-2734: a handed-over target='branch' verifying audit queued past
// auditQueueWait (15m) must keep the PR in BabysitWatching (not needs_person)
// until auditWaitMax (5h) elapses, matching target='pr' behavior.
func TestVerifyingAuditHandedBranchAuditPastQueueWaitDoesNotParkInNeedsPerson(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	be.auditBox()
	pr, _ := seedCarriedUnverifiedFix(t, be, "8a45f38aaaa")

	// Seed a queued handed-over target='branch' audit covering 8a45f38aaaa via
	// before_pr (empty to_sha, as while queued/running) created strictly after
	// the agent fix mark.
	be.setClock(be.clockNow().Add(time.Minute))
	ts := be.s.nowMS()
	res, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number, status, model, instructions, request_key, owner_id, purpose, created_at)
		VALUES (?, ?, ?, 'branch', 'feat', 'main', '', ?, 7, 'queued', 'claude/sonnet', ?, 'review-round:503', ?, '', ?)`,
		be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, ts)
	if err != nil {
		t.Fatal(err)
	}
	handedID, _ := res.LastInsertId()
	bpJSON, _ := json.Marshal(beforePR{HeadSHA: "8a45f38aaaa"})
	be.exec(fmt.Sprintf(`INSERT INTO work_log(project_id, kind, audit_id, before_pr, created_at, updated_at) VALUES (%d, 'review', %d, '%s', %d, %d)`,
		be.p.ID, handedID, string(bpJSON), ts, ts))

	// Advance 45m (> auditQueueWait=15m, < auditWaitMax=5h).
	be.setClock(be.clockNow().Add(45 * time.Minute))
	be.step()
	if b := be.babysit(); b.State != BabysitWatching {
		t.Fatalf("handed-over branch audit past 15m parked in %s (%q), want watching", b.State, b.Wait)
	}

	// Past auditWaitMax (5h): escalates to needs_person with structured metadata.
	be.setClock(be.clockNow().Add(auditWaitMax + time.Minute))
	be.step()
	b := be.babysit()
	if b.State != BabysitNeedsPerson {
		t.Fatalf("handed-over branch audit did not escalate after auditWaitMax: state=%s wait=%q", b.State, b.Wait)
	}
	if b.NeedsPersonReasonKind != needsperson.ReasonAuditUnverifiedFix || b.NeedsPersonTriggerSite != needsperson.SiteBabysitPersonal {
		t.Fatalf("metadata = (%q, %q), want (%q, %q)", b.NeedsPersonReasonKind, b.NeedsPersonTriggerSite, needsperson.ReasonAuditUnverifiedFix, needsperson.SiteBabysitPersonal)
	}
}

// WP-2734: a done canonical audit on the new head that read nothing
// (readNothing() == true) cannot verify agent-marked fixes; Waypoint must
// rotate it and auto-enqueue a real verifying follow-up audit (bounded by
// verifyAuditMaxRetries so a perpetually-empty model cannot loop).
func TestVerifyingAuditReadNothingRotatedBoundedAndEnqueuesFollowUp(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	pr, _ := seedCarriedUnverifiedFix(t, be, "8a45f38aaaa")

	// Seed a canonical AuditDone row on 8a45f38aaaa that read nothing.
	be.setClock(be.clockNow().Add(time.Minute))
	ts := be.s.nowMS()
	emptyAttempts, _ := json.Marshal([]AuditAttempt{{Model: "claude/sonnet", Outcome: "nothing"}})
	reqKey := fmt.Sprintf(prAuditKey, pr.ID, "8a45f38aaaa")
	if _, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number, status, model, instructions, request_key, owner_id, purpose, attempts, created_at, finished_at)
		VALUES (?, ?, ?, 'pr', '8a45f38aaaa', 'main', '8a45f38aaaa', ?, 7, 'done', 'claude/sonnet', ?, ?, ?, '', ?, ?, ?)`,
		be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, reqKey, be.admin.User.ID, string(emptyAttempts), ts, ts); err != nil {
		t.Fatal(err)
	}

	// Attempt 1: babysitStep must rotate the readNothing row and enqueue a fresh
	// verifying follow-up audit instead of parking in needs_person.
	be.setClock(be.clockNow().Add(time.Minute))
	be.step()
	if b := be.babysit(); b.State != BabysitWatching && b.State != BabysitWaitingReview {
		t.Fatalf("readNothing audit parked in %s (%q), want watching/waiting_review", b.State, b.Wait)
	}
	if got := be.audits(); len(got) != 3 {
		t.Fatalf("expected rotated readNothing + fresh verifying audit (3 total), got %d: %v", len(got), got)
	}

	// Simulate each replacement audit ALSO finishing with readNothing() == true
	// (verifyAuditMaxRetries=2 rotations total). Finish directly with
	// Outcome="nothing" so the armed PR does not auto-merge as if it verified.
	finishAsReadNothing := func() {
		t.Helper()
		lastID := be.auditID()
		now := be.s.nowMS()
		be.exec(fmt.Sprintf(`UPDATE runner_jobs SET state = 'done', finished_at = %d WHERE source = 'audit' AND source_id = %d`, now, lastID))
		be.exec(fmt.Sprintf(`UPDATE code_audits SET status = 'done', attempts = '%s', finished_at = %d WHERE id = %d`, string(emptyAttempts), now, lastID))
	}
	for i := 1; i < verifyAuditMaxRetries; i++ {
		finishAsReadNothing()
		be.setClock(be.clockNow().Add(time.Minute))
		be.step()
		if got := be.audits(); len(got) != 3+i {
			t.Fatalf("rotation %d did not enqueue replacement: %d audits (%v)", i+1, len(got), got)
		}
	}

	// Make the final replacement also read nothing: once verifyAuditMaxRetries
	// rotations are spent, it must stop looping and escalate to needs_person.
	finishAsReadNothing()
	beforeCount := len(be.audits())
	be.setClock(be.clockNow().Add(time.Minute))
	be.step()
	if got := be.audits(); len(got) != beforeCount {
		t.Fatalf("exceeded bounded readNothing rotations: got %d audits, want %d", len(got), beforeCount)
	}
	if b := be.babysit(); b.State != BabysitNeedsPerson {
		t.Fatalf("after exhausting readNothing rotations babysit=%s (%q), want needs_person", b.State, b.Wait)
	}
	_ = box
}

// WP-2734: a transient forge read error during prepareAudit of a forced
// verifying follow-up audit must retry bounded in BabysitWatching instead of
// immediately parking in BabysitNeedsPerson, and recover once the forge answers.
func TestVerifyingAuditTransientPrepareErrorRetriesBoundedBeforeNeedsPerson(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	_, _ = seedCarriedUnverifiedFix(t, be, "8a45f38aaaa")

	var failGetPR atomic.Bool
	failGetPR.Store(true)
	orig := be.s.Forges
	be.s.Forges = transientGetPRForge{shipForge: be.sg, fail: &failGetPR}
	defer func() { be.s.Forges = orig }()

	// First transient failure: must stay BabysitWatching (retry 2 of 2 scheduled),
	// NOT park in BabysitNeedsPerson.
	be.step()
	b := be.babysit()
	if b.State != BabysitWatching {
		t.Fatalf("first transient prepareAudit error parked in %s (%q), want watching", b.State, b.Wait)
	}
	if !strings.Contains(b.Wait, "couldn't start verifying follow-up audit yet") {
		t.Fatalf("unexpected wait note: %q", b.Wait)
	}

	// Forge recovers before the retry window expires; once cooldown passes,
	// babysitStep enqueues the verifying audit cleanly.
	failGetPR.Store(false)
	be.setClock(be.clockNow().Add(verifyAuditRetryCooldown + time.Minute))
	be.step()
	if got := be.audits(); len(got) != 2 || !strings.Contains(got[1], "8a45f38aaaa") {
		t.Fatalf("expected verifying audit enqueued after transient forge recovery, got %v", got)
	}
	be.endAudit(box, "done")
	be.step()
	if r := be.reasons(7); strings.Contains(r, "marked fixed by an agent") {
		t.Fatalf("hold remained after verifying audit finished: %q", r)
	}
}

// WP-2734: models Assistant/JobHunt#502 where follow-up audit #5728 ran on the
// new head and reported a high finding that an agent rejected without
// confirmation. The security gate stays intact (needs_person), the wait message
// explicitly names the blocking follow-up audit and finding, and reason_kind is
// classified as audit_verify_disputed.
func TestDisputedVerifyingAuditExplainsAgentRejectedFindingAndClassifiesDisputed(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	be.auditBox()
	pr, _ := seedCarriedUnverifiedFix(t, be, "7de93faaaaa")

	be.setClock(be.clockNow().Add(time.Minute))
	ts := be.s.nowMS()
	reqKey := fmt.Sprintf(prAuditKey, pr.ID, "7de93faaaaa")
	res, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number, status, model, instructions, request_key, owner_id, purpose, created_at, finished_at)
		VALUES (?, ?, ?, 'pr', '7de93faaaaa', 'main', '7de93faaaaa', ?, 7, 'done', 'claude/sonnet', ?, ?, ?, '', ?, ?)`,
		be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, reqKey, be.admin.User.ID, ts, ts)
	if err != nil {
		t.Fatal(err)
	}
	followID, _ := res.LastInsertId()
	be.exec(fmt.Sprintf(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, decided_by, verdict)
		VALUES (%d, 1, 'Disputed high bug', 'guard.go', 237, 'high', 'p', 'rejected', NULL, '')`, followID))

	be.step()
	b := be.babysit()
	if b.State != BabysitNeedsPerson {
		t.Fatalf("disputed follow-up audit must still hold for a person: state=%s wait=%q", b.State, b.Wait)
	}
	wantFinding := fmt.Sprintf("%d.1", followID)
	if !strings.Contains(b.Wait, fmt.Sprintf("follow-up audit #%d", followID)) || !strings.Contains(b.Wait, wantFinding) || !strings.Contains(b.Wait, "rejected by an agent without confirmation") {
		t.Fatalf("wait did not explain disputed follow-up audit #%d (%s): %q", followID, wantFinding, b.Wait)
	}
	if b.NeedsPersonReasonKind != needsperson.ReasonAuditVerifyDisputed || b.NeedsPersonTriggerSite != needsperson.SiteBabysitPersonal {
		t.Fatalf("metadata = (%q, %q), want (%q, %q)", b.NeedsPersonReasonKind, b.NeedsPersonTriggerSite, needsperson.ReasonAuditVerifyDisputed, needsperson.SiteBabysitPersonal)
	}
}

// WP-2734: a transient forge error in waitForCancelled (RetryChecks /
// CanRetryChecks) must retry bounded in BabysitWatching instead of parking in
// BabysitNeedsPerson on the very first blip, while still escalating once
// cancelledReruns attempts are exhausted.
func TestWaitForCancelledRetriesTransientForgeErrorBeforeNeedsPerson(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	be.checks("7777777aaaa", cancelledJob("ci / test"))
	be.step()
	be.setClock(be.clockNow().Add(faultRerunSettle))

	// First RetryChecks attempt hits a transient forge 503: must stay Watching.
	be.sg.sm.Lock()
	be.sg.retryErr = errors.New("HTTP 503 temporary outage")
	be.sg.sm.Unlock()
	be.step()
	b := be.babysit()
	if b.State != BabysitWatching {
		t.Fatalf("first transient RetryChecks error parked in %s (%q), want watching", b.State, b.Wait)
	}

	// Second attempt also hits transient error (attempt 2 of 2): stays watching.
	be.setClock(be.clockNow().Add(faultRerunSettle))
	be.step()
	if b := be.babysit(); b.State != BabysitWatching {
		t.Fatalf("second transient RetryChecks error parked prematurely in %s (%q)", b.State, b.Wait)
	}

	// Third attempt after cancelledReruns spent: escalates cleanly to needs_person
	// with structured metadata.
	be.setClock(be.clockNow().Add(faultRerunSettle))
	be.step()
	b = be.babysit()
	if b.State != BabysitNeedsPerson {
		t.Fatalf("after exhausting transient retries babysit=%s (%q), want needs_person", b.State, b.Wait)
	}
	if b.NeedsPersonReasonKind != needsperson.ReasonCICancelledChecks || b.NeedsPersonTriggerSite != needsperson.SiteBabysitWaitForCancelled {
		t.Fatalf("metadata = (%q, %q), want (%q, %q)", b.NeedsPersonReasonKind, b.NeedsPersonTriggerSite, needsperson.ReasonCICancelledChecks, needsperson.SiteBabysitWaitForCancelled)
	}
}

// WP-2734: proves structured needs_person metadata (reason_kind, trigger_site,
// pr_id, issue_id) is recorded on babysits, babysit_waits, and EvBabysit,
// cleared on exit, surfaces automation-gap holds in wp server problems
// (Service.JobProblems) without polluting it on genuine human gates, and
// surfaces recurring triggers + anomaly in periodic health review snapshots.
func TestNeedsPersonMetadataPersistedAndSurfacedInProblemsAndHealthSnapshot(t *testing.T) {
	be := newBabysitEnv(t)
	// Wire the real jobLedger slog handler so JobProblems captures WarnContext.
	be.s.log = slog.New(&sourceHandler{ledger: be.s.jobs, next: slog.NewTextHandler(io.Discard, nil)})
	be.runnerOnline()

	// Capture EvBabysit events via Hub.
	sub := be.s.Hub.Subscribe(be.admin.User.ID)
	defer be.s.Hub.Unsubscribe(sub)

	// 1. Genuine human gate: outside PR -> must record human_gate metadata and
	// must NOT pollute wp server problems.
	issue1 := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Linked task 1"})
	pr1 := be.open()
	be.exec(fmt.Sprintf(`INSERT INTO external_links(issue_id, kind, repo, number, url, created_at) VALUES (%d, 'pull', '%s', %d, '%s', %d)`,
		issue1.ID, pr1.Repo, pr1.Number, pr1.URL, be.s.nowMS()))
	be.start(pr1)
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET outside = 1 WHERE id = %d`, pr1.ID))
	be.step()
	b1 := be.babysit()
	if b1.State != BabysitNeedsPerson || b1.NeedsPersonReasonKind != needsperson.ReasonOutsidePR || b1.NeedsPersonTriggerSite != needsperson.SiteBabysitOutsidePR {
		t.Fatalf("outside PR babysit = state=%s kind=%q site=%q", b1.State, b1.NeedsPersonReasonKind, b1.NeedsPersonTriggerSite)
	}
	if ps, err := be.s.JobProblems(be.ctx, be.admin, JobProblemQuery{All: true, Source: sourceNeedsPerson}); err != nil || len(ps) != 0 {
		t.Fatalf("genuine human gate polluted JobProblems: %+v, err=%v", ps, err)
	}

	// Verify EvBabysit carried reason_kind, trigger_site, category, pr_id, issue_id.
	var outsideEv *Event
	for drain := true; drain; {
		select {
		case ev := <-sub.C:
			if ev.Kind == EvBabysit && ev.New == BabysitNeedsPerson && ev.Data["reason_kind"] == needsperson.ReasonOutsidePR {
				outsideEv = ev
			}
		default:
			drain = false
		}
	}
	if outsideEv == nil {
		t.Fatalf("missing EvBabysit with reason_kind=%q", needsperson.ReasonOutsidePR)
	}
	if outsideEv.Data["trigger_site"] != needsperson.SiteBabysitOutsidePR ||
		outsideEv.Data["category"] != needsperson.CategoryHumanGate ||
		outsideEv.Data["pr_id"] != pr1.ID ||
		outsideEv.Data["issue_id"] != issue1.ID {
		t.Fatalf("outside EvBabysit data = %+v", outsideEv.Data)
	}

	// Leaving needs_person (e.g. moving to watching for cancelled checks settle
	// wait) clears the structured columns on babysits.
	be.sg.sm.Lock()
	be.sg.noRetry = true
	be.sg.sm.Unlock()
	be.exec(fmt.Sprintf(`UPDATE pull_requests SET outside = 0 WHERE id = %d`, pr1.ID))
	be.checks("7777777aaaa", cancelledJob("ci / test"))
	be.step()
	if bCleared := be.babysit(); bCleared.State != BabysitWatching || bCleared.NeedsPersonReasonKind != "" || bCleared.NeedsPersonTriggerSite != "" {
		t.Fatalf("leaving needs_person did not clear metadata: state=%s kind=%q site=%q wait=%q", bCleared.State, bCleared.NeedsPersonReasonKind, bCleared.NeedsPersonTriggerSite, bCleared.Wait)
	}

	// 2. Recurring automation-gap needs_person across 2 PRs (noRetry cancelled checks).
	be.setClock(be.clockNow().Add(faultRerunSettle))
	be.step()
	if b := be.babysit(); b.State != BabysitNeedsPerson || b.NeedsPersonReasonKind != needsperson.ReasonCICancelledChecks {
		t.Fatalf("PR #7 cancelled check babysit = state=%s kind=%q wait=%q", b.State, b.NeedsPersonReasonKind, b.Wait)
	}

	// Open a second PR #8 and trigger the same automation_gap reason_kind.
	p2 := bsPR
	p2.Number = 8
	p2.HeadRef = "feat-2"
	p2.HeadSHA = "9999999cccc"
	p2.URL = "https://git.example.com/me/app/pulls/8"
	be.sg.setPR(be.f, pr1.Repo, p2, sampleDiff)
	be.pullHook("opened", p2)
	be.s.Wait()
	be.drain()
	pr2 := be.pr(8)
	be.start(pr2)
	be.sg.setChecks("9999999cccc", cancelledJob("ci / test"))
	be.poll()
	be.s.Wait()
	be.s.babysitStep(be.ctx, pr2.ID, false)
	be.s.Wait()
	be.setClock(be.clockNow().Add(faultRerunSettle))
	be.s.babysitStep(be.ctx, pr2.ID, false)
	be.s.Wait()

	// Verify babysit_waits recorded structured reason_kind & trigger_site.
	var waitRows int
	if err := be.s.db.R.QueryRow(`SELECT count(*) FROM babysit_waits WHERE state = ? AND reason_kind = ? AND trigger_site = ?`,
		BabysitNeedsPerson, needsperson.ReasonCICancelledChecks, needsperson.SiteBabysitWaitForCancelled).Scan(&waitRows); err != nil || waitRows < 2 {
		t.Fatalf("babysit_waits structured rows = %d (err=%v), want >= 2", waitRows, err)
	}

	// Verify wp server problems (Service.JobProblems) surfaces the recurring
	// automation gap grouped by target = reason_kind.
	ps, err := be.s.JobProblems(be.ctx, be.admin, JobProblemQuery{All: true, Source: sourceNeedsPerson})
	if err != nil {
		t.Fatalf("JobProblems: %v", err)
	}
	var gapProb *JobProblem
	for i := range ps {
		if ps[i].Target == needsperson.ReasonCICancelledChecks && ps[i].Message == needsPersonAutomationGapMsg {
			gapProb = &ps[i]
			break
		}
	}
	if gapProb == nil {
		t.Fatalf("expected JobProblem for target=%q, got %+v", needsperson.ReasonCICancelledChecks, ps)
	}
	if gapProb.Count < 2 {
		t.Fatalf("gapProb.Count = %d, want >= 2", gapProb.Count)
	}
	if !strings.Contains(gapProb.Detail, "trigger_site="+needsperson.SiteBabysitWaitForCancelled) {
		t.Fatalf("gapProb.Detail missing trigger_site: %q", gapProb.Detail)
	}

	// Verify periodic health review snapshot aggregates NeedsPersonTriggers,
	// emits the needs_person_automation_gap anomaly, and renders Markdown.
	snap, err := be.s.HealthSnapshot(be.ctx, be.admin, be.p.Key, 1)
	if err != nil {
		t.Fatalf("HealthSnapshot: %v", err)
	}
	bh := snap.Snapshot.Problems.Babysitters
	if bh.NeedsPersonGap24h < 2 || len(bh.NeedsPersonTriggers) == 0 {
		t.Fatalf("BabysitterHealth missing needs_person gap telemetry: %+v", bh)
	}
	var foundTrigger bool
	for _, tr := range bh.NeedsPersonTriggers {
		if tr.ReasonKind == needsperson.ReasonCICancelledChecks && tr.Category == needsperson.CategoryAutomationGap && tr.DistinctPRs >= 2 && tr.ActivePRs >= 2 {
			foundTrigger = true
		}
	}
	if !foundTrigger {
		t.Fatalf("expected NeedsPersonTrigger for %s with >=2 distinct/active PRs, got %+v", needsperson.ReasonCICancelledChecks, bh.NeedsPersonTriggers)
	}
	var foundAnomaly bool
	for _, a := range snap.Snapshot.Anomalies {
		if a.Code == "needs_person_automation_gap" && a.Severity == "high" {
			foundAnomaly = true
		}
	}
	if !foundAnomaly {
		t.Fatalf("expected high-severity needs_person_automation_gap anomaly, got %+v", snap.Snapshot.Anomalies)
	}
	if !strings.Contains(snap.Markdown, "automation_gaps=") || !strings.Contains(snap.Markdown, needsperson.ReasonCICancelledChecks) {
		t.Fatalf("FormatSnapshotMarkdown missing needs_person automation gap summary:\n%s", snap.Markdown)
	}
}
