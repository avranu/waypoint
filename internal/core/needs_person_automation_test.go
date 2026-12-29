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
	"git.jmann.me/claude/waypoint/internal/core/periodicreview"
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

// Audit #5863.1: on the ordinary AuditPRs path (no unverified agent fix), a
// done canonical audit with Outcome="nothing" (empty diff vs base) must still
// satisfy headAudited and let the merge line settle instead of waiting forever.
func TestOrdinaryAuditPRsEmptyDiffStillSettles(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	be.auditBox()
	be.auditOn()
	pr := be.openMine()
	be.ci("7777777aaaa", CheckSuccess)
	emptyAttempts, _ := json.Marshal([]AuditAttempt{{Model: "claude/sonnet", Outcome: "nothing"}})
	be.exec(fmt.Sprintf(`UPDATE runner_jobs SET state = 'done', finished_at = %d WHERE source = 'audit'`, be.s.nowMS()))
	be.exec(fmt.Sprintf(`UPDATE code_audits SET status = 'done', attempts = '%s', finished_at = %d WHERE pr_id = %d`,
		string(emptyAttempts), be.s.nowMS(), pr.ID))

	read, err := be.s.headAudited(be.ctx, be.pr(7))
	if err != nil || !read {
		t.Fatalf("ordinary headAudited for empty-diff audit = (%v, %v), want (true, nil)", read, err)
	}
	owner, err := be.s.auditOwed(be.ctx, be.pr(7))
	if err != nil || owner != 0 {
		t.Fatalf("ordinary auditOwed for empty-diff audit = (%d, %v), want (0, nil)", owner, err)
	}
	if why, _ := be.s.unsettled(be.ctx, be.pr(7)); strings.Contains(why, "hasn't been audited") {
		t.Fatalf("ordinary empty-diff audit kept merge line unsettled: why=%q", why)
	}
}

// Audit #5863.12: an armed, CI-green PR with carried agent-marked-fixed
// findings on a moved head SHA and no verifying follow-up audit automatically
// enqueues the verifying audit and stays out of needs_person.
func TestArmedCIGreenUnverifiedFixAutoEnqueuesWithoutNeedsPerson(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	_, _ = seedCarriedUnverifiedFix(t, be, "7de93faaaaa")

	be.step()
	b := be.babysit()
	if b.State == BabysitNeedsPerson {
		t.Fatalf("armed CI-green PR with missing verifying audit parked in needs_person: %q", b.Wait)
	}
	if got := be.audits(); len(got) != 2 || !strings.Contains(got[1], "7de93faaaaa") {
		t.Fatalf("expected verifying audit auto-enqueued on moved head, got %v", got)
	}
	be.endAudit(box, "done")
	be.step()
	if r := be.reasons(7); strings.Contains(r, "marked fixed by an agent") {
		t.Fatalf("unverified hold lingered after verifying audit passed: %q", r)
	}
}

// Audit #5863.5 & #5863.22: permanent prepareAudit refusals must NOT trigger
// transient retryLater, while consecutive transient prepareAudit errors must
// escalate to needs_person once verifyAuditMaxRetries is reached.
func TestVerifyingAuditPrepareErrorPermanentVsTransientExhaustion(t *testing.T) {
	t.Run("permanent refusal escalates immediately", func(t *testing.T) {
		if isTransientVerifyPrepareErr(invalid("this forge can't show pull requests")) {
			t.Fatal("invalid() policy refusal falsely classified as transient")
		}
		if isTransientVerifyPrepareErr(ErrForbidden) || isTransientVerifyPrepareErr(ErrNotFound) || isTransientVerifyPrepareErr(context.Canceled) {
			t.Fatal("permanent/canceled error falsely classified as transient")
		}
		if !isTransientVerifyPrepareErr(invalid("can't read me/app#7 from the forge: HTTP 502")) {
			t.Fatal("forge read failure not classified as transient")
		}
		if !isTransientVerifyPrepareErr(ErrUnavailable) || !isTransientVerifyPrepareErr(context.DeadlineExceeded) {
			t.Fatal("unavailable/deadline error not classified as transient")
		}
	})

	t.Run("second consecutive transient failure escalates to needs_person", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		be.auditBox()
		_, _ = seedCarriedUnverifiedFix(t, be, "8a45f38aaaa")

		var failGetPR atomic.Bool
		failGetPR.Store(true)
		orig := be.s.Forges
		be.s.Forges = transientGetPRForge{shipForge: be.sg, fail: &failGetPR}
		defer func() { be.s.Forges = orig }()

		beforeExhausted := counterValue(t, babysitSelfRecoveryRetries.WithLabelValues("verify_prepare", "exhausted"))

		// 1st failure: stays watching.
		be.step()
		if b := be.babysit(); b.State != BabysitWatching {
			t.Fatalf("1st failure state=%s (%q), want watching", b.State, b.Wait)
		}
		// 2nd consecutive failure past cooldown: reaches verifyAuditMaxRetries and
		// escalates to needs_person without looping.
		be.setClock(be.clockNow().Add(verifyAuditRetryCooldown + time.Minute))
		be.step()
		b := be.babysit()
		if b.State != BabysitNeedsPerson || b.NeedsPersonReasonKind != needsperson.ReasonAuditUnverifiedFix {
			t.Fatalf("2nd failure state=%s kind=%q wait=%q, want needs_person/audit_unverified_fix", b.State, b.NeedsPersonReasonKind, b.Wait)
		}
		if after := counterValue(t, babysitSelfRecoveryRetries.WithLabelValues("verify_prepare", "exhausted")); after <= beforeExhausted {
			t.Fatalf("verify_prepare exhausted counter did not increment: before=%v after=%v", beforeExhausted, after)
		}
	})
}

// Audit #5863.7: sweepVerifyingFollowUpAudits selects an unbabysat PR whose
// canonical head audit finished with Outcome="nothing" and rotates it.
func TestSweepVerifyingFollowUpSelectsAndRotatesReadNothingAudit(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	be.auditBox()
	pr, _ := seedCarriedUnverifiedFix(t, be, "8a45f38aaaa")
	// End the babysit so only sweepVerifyingFollowUpAudits can rescue the PR.
	if err := be.s.endBabysit(be.ctx, be.babysit(), pr, BabysitStopped, "test"); err != nil {
		t.Fatal(err)
	}
	be.setClock(be.clockNow().Add(time.Minute))
	ts := be.s.nowMS()
	emptyAttempts, _ := json.Marshal([]AuditAttempt{{Model: "claude/sonnet", Outcome: "nothing"}})
	reqKey := fmt.Sprintf(prAuditKey, pr.ID, "8a45f38aaaa")
	if _, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number, status, model, instructions, request_key, owner_id, purpose, attempts, created_at, finished_at)
		VALUES (?, ?, ?, 'pr', '8a45f38aaaa', 'main', '8a45f38aaaa', ?, 7, 'done', 'claude/sonnet', ?, ?, ?, '', ?, ?, ?)`,
		be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, reqKey, be.admin.User.ID, string(emptyAttempts), ts, ts); err != nil {
		t.Fatal(err)
	}

	be.setClock(be.clockNow().Add(time.Minute))
	be.s.sweepVerifyingFollowUpAudits(be.ctx)
	be.s.Wait()
	if got := be.audits(); len(got) != 3 {
		t.Fatalf("sweepVerifyingFollowUpAudits did not rotate readNothing audit on unbabysat PR: %v", got)
	}
}

// Audit #5863.4: transient forge errors in waitForCancelled use their own
// streak counter and do NOT consume the successful cancelledReruns budget.
func TestWaitForCancelledTransientErrorDoesNotConsumeSuccessfulRerunBudget(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	be.checks("7777777aaaa", cancelledJob("ci / test"))
	be.step()
	be.setClock(be.clockNow().Add(faultRerunSettle))

	// 1st attempt: transient RetryChecks error -> stays watching, st.n stays 0.
	be.sg.sm.Lock()
	be.sg.retryErr = errors.New("HTTP 503 temporary outage")
	be.sg.sm.Unlock()
	be.step()
	if b := be.babysit(); b.State != BabysitWatching {
		t.Fatalf("transient error state=%s (%q), want watching", b.State, b.Wait)
	}

	// Forge recovers: PR must still get BOTH full successful re-runs (1 of 2 and 2 of 2).
	be.sg.sm.Lock()
	be.sg.retryErr = nil
	be.sg.sm.Unlock()
	be.setClock(be.clockNow().Add(faultRerunSettle))
	be.step()
	if b := be.babysit(); b.State != BabysitWatching || !strings.Contains(b.Wait, "(1 of 2)") {
		t.Fatalf("after recovery expected 1 of 2 re-run, got state=%s wait=%q", b.State, b.Wait)
	}
	be.setClock(be.clockNow().Add(faultRerunSettle))
	be.step()
	if b := be.babysit(); b.State != BabysitWatching || !strings.Contains(b.Wait, "(2 of 2)") {
		t.Fatalf("expected full 2 of 2 re-run budget intact, got state=%s wait=%q", b.State, b.Wait)
	}
}

// Audit #5863.3, #5863.9 & #5863.24: repeated wait-text updates on a single
// PR staying in needs_person must NOT inflate Count24h, and legacy empty
// reason_kind rows using real parkWait/reasonDraft text must classify as human_gate.
func TestNeedsPersonWaitTextUpdatesDoNotInflate24hCountAndLegacyRowsClassify(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	b := be.babysit()

	// Update wait text 4 times in place while staying in needs_person with the
	// same automation_gap reason_kind: must count as 1 entry (not 4).
	for i := 1; i <= 4; i++ {
		be.setClock(be.clockNow().Add(time.Minute))
		be.s.setNeedsPerson(be.ctx, b, pr, fmt.Sprintf("couldn't merge: attempt %d", i), needsperson.ReasonMergeRefused, needsperson.SiteBabysitMergeRefused)
	}
	// Also seed legacy empty reason_kind rows using real production wait text.
	ts := be.s.nowMS()
	if _, err := be.s.db.W.Exec(`INSERT INTO babysit_waits(pr_id, babysit_id, state, wait, reason_kind, trigger_site, at) VALUES
		(?, ?, 'watching', 'watching', '', '', ?),
		(?, ?, 'needs_person', ?, '', '', ?),
		(?, ?, 'watching', 'watching', '', '', ?),
		(?, ?, 'needs_person', ?, '', '', ?)`,
		pr.ID, b.ID, ts+1,
		pr.ID, b.ID, parkWait+"which approach?", ts+2,
		pr.ID, b.ID, ts+3,
		pr.ID, b.ID, reasonDraft, ts+4); err != nil {
		t.Fatal(err)
	}
	be.setClock(be.clockNow().Add(time.Minute))

	snap, err := be.s.HealthSnapshot(be.ctx, be.admin, be.p.Key, 1)
	if err != nil {
		t.Fatalf("HealthSnapshot: %v", err)
	}
	bh := snap.Snapshot.Problems.Babysitters
	if bh.NeedsPersonGap24h != 1 {
		t.Fatalf("NeedsPersonGap24h = %d, want 1 (in-place wait edits must not inflate count); triggers=%+v", bh.NeedsPersonGap24h, bh.NeedsPersonTriggers)
	}
	for _, a := range snap.Snapshot.Anomalies {
		if a.Code == "needs_person_automation_gap" {
			t.Fatalf("single PR wait-text edits falsely triggered recurring anomaly: %+v", a)
		}
	}
	var sawPark, sawDraft bool
	for _, tr := range bh.NeedsPersonTriggers {
		if tr.ReasonKind == needsperson.ReasonParkedQuestion && tr.Category == needsperson.CategoryHumanGate {
			sawPark = true
		}
		if tr.ReasonKind == needsperson.ReasonArmedDraft && tr.Category == needsperson.CategoryHumanGate {
			sawDraft = true
		}
	}
	if !sawPark || !sawDraft {
		t.Fatalf("legacy parkWait/reasonDraft rows not classified as human_gate: %+v", bh.NeedsPersonTriggers)
	}
}

// Audit #5863.19, #5863.25 & #5863.26: pin ClassifyBabysitWait against real
// production wait constants, exercise every classifyPersonalReason branch
// (including checkingMerge with a non-audit personal reason), and verify
// Prometheus counter + reason_kind re-entry on unchanged wait text.
func TestClassifyPersonalReasonProductionConstantsAndMetrics(t *testing.T) {
	// Pin periodicreview category constants against needsperson constants.
	if periodicreview.NeedsPersonCategoryAutomationGap != needsperson.CategoryAutomationGap ||
		periodicreview.NeedsPersonCategoryHumanGate != needsperson.CategoryHumanGate {
		t.Fatalf("periodicreview category constants drifted from needsperson")
	}

	// Pin real production constants into ClassifyBabysitWait.
	pinCases := []struct {
		wait     string
		wantKind string
		wantCat  string
	}{
		{outsidePRWait, needsperson.ReasonOutsidePR, needsperson.CategoryHumanGate},
		{invalidJobWait("bad branch"), needsperson.ReasonInvalidJobInput, needsperson.CategoryHumanGate},
		{parkWait + "which option?", needsperson.ReasonParkedQuestion, needsperson.CategoryHumanGate},
		{parkWait + "R-9, asked already", needsperson.ReasonParkedWaitsOnRequest, needsperson.CategoryHumanGate},
		{reasonDraft, needsperson.ReasonArmedDraft, needsperson.CategoryHumanGate},
		{driftStopReason + "drifted", needsperson.ReasonGoalDriftStop, needsperson.CategoryHumanGate},
		{stackClosedPrefix + " (#4)", needsperson.ReasonStackParentClosed, needsperson.CategoryHumanGate},
		{mergeFailedNote + "protected", needsperson.ReasonMergeRefused, needsperson.CategoryAutomationGap},
		{noCIRunWait + "abc1234 in 60m", needsperson.ReasonCINoRun, needsperson.CategoryAutomationGap},
		{cancelledChecksWait + "ci / test), not failed", needsperson.ReasonCICancelledChecks, needsperson.CategoryAutomationGap},
	}
	for _, tc := range pinCases {
		kind, cat := needsperson.ClassifyBabysitWait(tc.wait)
		if kind != tc.wantKind || cat != tc.wantCat {
			t.Errorf("ClassifyBabysitWait(%q) = (%q, %q), want (%q, %q)", tc.wait, kind, cat, tc.wantKind, tc.wantCat)
		}
	}

	now := time.Now()
	armedPR := &PullRequest{ArmedAt: &now, WipAuto: false}
	wipDraftPR := &PullRequest{ArmedAt: &now, WipAuto: true}
	personalCases := []struct {
		name         string
		pr           *PullRequest
		why          string
		verifyOutage bool
		want         string
	}{
		{"verify outage precedence", armedPR, "audit #1 has 1 finding marked fixed by an agent without a verifying follow-up audit (1.1)", true, needsperson.ReasonAuditVerifyOutage},
		{"review gate", armedPR, "review gate: 1 critical finding", false, needsperson.ReasonReviewGate},
		{"changes requested", armedPR, "alice asked for changes", false, needsperson.ReasonChangesRequested},
		{"goal drift stop", armedPR, driftStopReason + "out of scope", false, needsperson.ReasonGoalDriftStop},
		{"stack closed", armedPR, stackClosedPrefix + " (#9)", false, needsperson.ReasonStackParentClosed},
		{"armed human draft", armedPR, reasonDraft, false, needsperson.ReasonArmedDraft},
		{"wip auto draft fallback", wipDraftPR, reasonDraft, false, needsperson.ReasonArmedDraft},
		{"audit footprint", armedPR, "audit #5, a footprint check, named 1 change beyond the task (5.1)", false, needsperson.ReasonAuditFootprint},
		{"audit disputed", armedPR, "audit #1 has 1 finding marked fixed by an agent without a verifying follow-up audit (1.1); follow-up audit #2 ran on abc1234 but couldn't verify because critical/high finding (2.1) was rejected by an agent without confirmation", false, needsperson.ReasonAuditVerifyDisputed},
		{"audit unverified", armedPR, "audit #1 has 1 finding marked fixed by an agent without a verifying follow-up audit (1.1)", false, needsperson.ReasonAuditUnverifiedFix},
		{"audit open findings", armedPR, "audit #7 has 1 critical or high finding still to do (7.1)", false, needsperson.ReasonAuditOpenFindings},
	}
	for _, tc := range personalCases {
		if got := classifyPersonalReason(tc.pr, tc.why, tc.verifyOutage); got != tc.want {
			t.Errorf("%s: classifyPersonalReason = %q, want %q", tc.name, got, tc.want)
		}
	}

	// Verify metric increments and reason_kind change with identical wait text.
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	b := be.babysit()

	beforeMetric := counterValue(t, babysitNeedsPersonTransitions.WithLabelValues(needsperson.ReasonAuditUnverifiedFix, needsperson.SiteBabysitPersonal, needsperson.CategoryAutomationGap))
	be.s.setNeedsPerson(be.ctx, b, pr, "same wait", needsperson.ReasonAuditUnverifiedFix, needsperson.SiteBabysitPersonal)
	afterMetric := counterValue(t, babysitNeedsPersonTransitions.WithLabelValues(needsperson.ReasonAuditUnverifiedFix, needsperson.SiteBabysitPersonal, needsperson.CategoryAutomationGap))
	if afterMetric != beforeMetric+1 {
		t.Fatalf("babysitNeedsPersonTransitions = %v, want %v", afterMetric, beforeMetric+1)
	}
	// Changing reason_kind with identical wait text must update stored metadata and increment new label.
	beforeReentry := counterValue(t, babysitNeedsPersonTransitions.WithLabelValues(needsperson.ReasonAuditVerifyDisputed, needsperson.SiteBabysitPersonal, needsperson.CategoryHumanGate))
	be.s.setNeedsPerson(be.ctx, b, pr, "same wait", needsperson.ReasonAuditVerifyDisputed, needsperson.SiteBabysitPersonal)
	if b.NeedsPersonReasonKind != needsperson.ReasonAuditVerifyDisputed {
		t.Fatalf("reason_kind did not update on identical wait text: %q", b.NeedsPersonReasonKind)
	}
	if got := counterValue(t, babysitNeedsPersonTransitions.WithLabelValues(needsperson.ReasonAuditVerifyDisputed, needsperson.SiteBabysitPersonal, needsperson.CategoryHumanGate)); got != beforeReentry+1 {
		t.Fatalf("re-entry metric = %v, want %v", got, beforeReentry+1)
	}
}

// Audit #5896.1, #5896.3, #5896.4, #5896.5:
//   - waitForCancelled isolates transient errors in faultRerun.cancelErrs without
//     reading or clobbering runner-fault streak (5896.1) and retries transient
//     forgeByID errors bounded (5896.3).
//   - linkedIssueIDForPR prefers exact PR URL match over an older different-URL
//     link with the same repo/number (5896.4).
//   - StartBabysit resume clears needs_person_reason_kind and
//     needs_person_trigger_site immediately in SQLite and in memory (5896.5).
func TestAudit5896Fixes(t *testing.T) {
	t.Run("cancelled transient errors preserve runner-fault streak", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		be.checks("7777777aaaa", cancelledJob("ci / test"))
		now := be.s.nowMS()
		seed := faultRerun{sha: "7777777aaaa", n: 0, first: now - faultRerunSettle.Milliseconds() - 1000, last: now - faultRerunSettle.Milliseconds() - 1000, streak: 1, kinds: faultTimeLimit}
		be.exec(fmt.Sprintf(`UPDATE babysits SET fault_reruns = '%s' WHERE pr_id = %d`, seed.String(), pr.ID))

		be.sg.sm.Lock()
		be.sg.retryErr = errors.New("HTTP 503 temporary outage")
		be.sg.sm.Unlock()
		// Two transient errors: both stay watching and preserve streak=1.
		for i := 1; i <= cancelledReruns; i++ {
			be.step()
			b := be.babysit()
			if b.State != BabysitWatching {
				t.Fatalf("transient error %d state=%s (%q), want watching", i, b.State, b.Wait)
			}
			got := parseFaultRerun(b.faultReruns)
			if got.streak != 1 || got.kinds != faultTimeLimit || got.cancelErrs != i {
				t.Fatalf("after error %d faultRerun = %+v, want streak=1 kinds=%q cancelErrs=%d", i, got, faultTimeLimit, i)
			}
			be.setClock(be.clockNow().Add(faultRerunSettle))
		}
		// Recovery succeeds: cancelErrs resets to 0, n increments to 1, and streak stays 1.
		be.sg.sm.Lock()
		be.sg.retryErr = nil
		be.sg.sm.Unlock()
		be.step()
		got := parseFaultRerun(be.babysit().faultReruns)
		if got.streak != 1 || got.kinds != faultTimeLimit || got.cancelErrs != 0 || got.n != 1 {
			t.Fatalf("after recovery faultRerun = %+v, want streak=1 kinds=%q cancelErrs=0 n=1", got, faultTimeLimit)
		}
	})

	t.Run("linkedIssueIDForPR prefers exact URL match", func(t *testing.T) {
		be := newBabysitEnv(t)
		iOld := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Other forge PR"})
		iExact := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Exact URL PR"})
		pr := be.open()
		now := be.s.nowMS()
		if _, err := be.s.db.W.Exec(`INSERT INTO external_links(issue_id, kind, repo, number, url, created_at) VALUES
			(?, 'pull', ?, ?, 'https://other-forge.example.com/me/app/pulls/7', ?),
			(?, 'pull', ?, ?, ?, ?)`,
			iOld.ID, pr.Repo, pr.Number, now,
			iExact.ID, pr.Repo, pr.Number, pr.URL, now); err != nil {
			t.Fatal(err)
		}
		if got := be.s.linkedIssueIDForPR(be.ctx, be.s.db.R, pr); got != iExact.ID {
			t.Fatalf("linkedIssueIDForPR = %d, want exact URL match %d (not %d)", got, iExact.ID, iOld.ID)
		}
	})

	t.Run("resume clears needs_person metadata immediately", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		b := be.babysit()
		be.s.setNeedsPerson(be.ctx, b, pr, "couldn't merge: temp", needsperson.ReasonMergeRefused, needsperson.SiteBabysitMergeRefused)
		if cur := be.babysit(); cur.NeedsPersonReasonKind != needsperson.ReasonMergeRefused {
			t.Fatalf("setup failed: kind=%q", cur.NeedsPersonReasonKind)
		}
		resumed, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Via: "cli"})
		if err != nil {
			t.Fatalf("resume: %v", err)
		}
		if resumed.NeedsPersonReasonKind != "" || resumed.NeedsPersonTriggerSite != "" {
			t.Fatalf("resumed in-memory metadata not cleared: kind=%q site=%q", resumed.NeedsPersonReasonKind, resumed.NeedsPersonTriggerSite)
		}
		var dbKind, dbSite string
		if err := be.s.db.R.QueryRow(`SELECT needs_person_reason_kind, needs_person_trigger_site FROM babysits WHERE id = ?`, resumed.ID).Scan(&dbKind, &dbSite); err != nil {
			t.Fatal(err)
		}
		if dbKind != "" || dbSite != "" {
			t.Fatalf("resumed DB metadata not cleared: kind=%q site=%q", dbKind, dbSite)
		}
	})

	t.Run("heldUnasked permanent askHeld error escalates immediately to needs_person", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		b := be.babysit()
		r := BabysitRound{
			N:   1,
			SHA: pr.HeadSHA,
			Held: &HeldEdit{
				Files: []string{".github/workflows/ci.yml"},
				Patch: "diff --git a/x b/x\n",
				State: heldUnasked,
				Why:   "touches CI",
			},
		}
		b.Round = 1
		b.RoundSHA = pr.HeadSHA
		b.Rounds = []BabysitRound{r}
		be.s.saveRounds(be.ctx, b)
		b.ownerID = 999999 // userByID returns ErrNotFound (permanent)
		if ok := be.s.heldWait(be.ctx, b, pr, &b.Rounds[0]); !ok {
			t.Fatal("heldWait returned false for heldUnasked")
		}
		cur := be.babysit()
		if cur.State != BabysitNeedsPerson {
			t.Fatalf("heldUnasked permanent error state=%s (%q), want needs_person", cur.State, cur.Wait)
		}
		if cur.NeedsPersonReasonKind != needsperson.ReasonProtectedFilesReqFailed || cur.NeedsPersonTriggerSite != needsperson.SiteHeldWaitUnasked {
			t.Fatalf("metadata=(%q, %q), want (%q, %q)", cur.NeedsPersonReasonKind, cur.NeedsPersonTriggerSite, needsperson.ReasonProtectedFilesReqFailed, needsperson.SiteHeldWaitUnasked)
		}
	})

	t.Run("heldUnasked transient askHeld failure retries bounded and recovers", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		b := be.babysit()
		r := BabysitRound{
			N:   1,
			SHA: pr.HeadSHA,
			Held: &HeldEdit{
				Files: []string{".github/workflows/ci.yml"},
				Patch: "diff --git a/x b/x\n",
				State: heldUnasked,
				Why:   "touches CI",
			},
		}
		b.Round = 1
		b.RoundSHA = pr.HeadSHA
		b.Rounds = []BabysitRound{r}
		be.s.saveRounds(be.ctx, b)

		// Inject a transient DB write failure on requests INSERT.
		be.exec(`CREATE TRIGGER fail_req_insert BEFORE INSERT ON requests BEGIN SELECT RAISE(ABORT, 'database is locked'); END`)
		if ok := be.s.heldWait(be.ctx, b, pr, &b.Rounds[0]); !ok {
			t.Fatal("heldWait returned false on transient failure")
		}
		cur := be.babysit()
		if cur.State != BabysitWatching {
			t.Fatalf("try 1 transient askHeld error parked in %s (%q), want watching", cur.State, cur.Wait)
		}
		if cur.Rounds[0].Held.AskTries != 1 {
			t.Fatalf("AskTries = %d, want 1", cur.Rounds[0].Held.AskTries)
		}

		// Clear transient fault: next step files the request and moves cleanly to heldAsked (needs_person approval).
		be.exec(`DROP TRIGGER fail_req_insert`)
		beforeRec := counterValue(t, babysitSelfRecoveryRetries.WithLabelValues("held_request", "recovered"))
		if ok := be.s.heldWait(be.ctx, cur, pr, &cur.Rounds[0]); !ok {
			t.Fatal("heldWait returned false after transient recovery")
		}
		after := be.babysit()
		if after.State != BabysitNeedsPerson || after.NeedsPersonReasonKind != needsperson.ReasonProtectedFilesApproval || after.NeedsPersonTriggerSite != needsperson.SiteHeldWaitAsked {
			t.Fatalf("after recovery: state=%s kind=%q site=%q, want needs_person/%s/%s", after.State, after.NeedsPersonReasonKind, after.NeedsPersonTriggerSite, needsperson.ReasonProtectedFilesApproval, needsperson.SiteHeldWaitAsked)
		}
		if after.Rounds[0].Held.AskTries != 0 {
			t.Fatalf("AskTries after recovery = %d, want 0", after.Rounds[0].Held.AskTries)
		}
		if got := counterValue(t, babysitSelfRecoveryRetries.WithLabelValues("held_request", "recovered")); got != beforeRec+1 {
			t.Fatalf("held_request recovered delta = %v, want 1", got-beforeRec)
		}
	})

	t.Run("heldUnasked repeated transient askHeld failure exhausts and escalates once", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		b := be.babysit()
		b.Round = 1
		b.RoundSHA = pr.HeadSHA
		b.Rounds = []BabysitRound{{
			N:   1,
			SHA: pr.HeadSHA,
			Held: &HeldEdit{
				Files: []string{".github/workflows/ci.yml"},
				Patch: "diff --git a/x b/x\n",
				State: heldUnasked,
				Why:   "touches CI",
			},
		}}
		be.s.saveRounds(be.ctx, b)

		be.exec(`CREATE TRIGGER fail_req_insert_perm BEFORE INSERT ON requests BEGIN SELECT RAISE(ABORT, 'database is locked'); END`)
		defer be.exec(`DROP TRIGGER IF EXISTS fail_req_insert_perm`)

		beforeExh := counterValue(t, babysitSelfRecoveryRetries.WithLabelValues("held_request", "exhausted"))
		for try := 1; try < heldAskMaxRetries; try++ {
			cur := be.babysit()
			be.s.heldWait(be.ctx, cur, pr, &cur.Rounds[0])
			if got := be.babysit().State; got != BabysitWatching {
				t.Fatalf("try %d parked in %s, want watching", try, got)
			}
		}
		// Final try exhausts retry budget and escalates to needs_person.
		cur := be.babysit()
		be.s.heldWait(be.ctx, cur, pr, &cur.Rounds[0])
		escalated := be.babysit()
		if escalated.State != BabysitNeedsPerson || escalated.NeedsPersonReasonKind != needsperson.ReasonProtectedFilesReqFailed || escalated.NeedsPersonTriggerSite != needsperson.SiteHeldWaitUnasked {
			t.Fatalf("exhausted state=%s kind=%q site=%q, want needs_person/%s/%s", escalated.State, escalated.NeedsPersonReasonKind, escalated.NeedsPersonTriggerSite, needsperson.ReasonProtectedFilesReqFailed, needsperson.SiteHeldWaitUnasked)
		}
		// Calling again must not double-increment exhausted.
		be.s.heldWait(be.ctx, escalated, pr, &escalated.Rounds[0])
		if got := counterValue(t, babysitSelfRecoveryRetries.WithLabelValues("held_request", "exhausted")); got != beforeExh+1 {
			t.Fatalf("held_request exhausted delta = %v, want 1", got-beforeExh)
		}
	})

	t.Run("waitForCancelled retries transient forgeByID error in watching", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		b := be.babysit()
		now := be.s.nowMS()
		seed := faultRerun{sha: pr.HeadSHA, first: now - faultRerunSettle.Milliseconds() - 1000}
		b.faultReruns = seed.String()
		// Temporarily pass a canceled context? No, waitForCancelled uses ctx for
		// forgeByID and setState; trigger a non-ErrNotFound forgeByID scan error
		// by corrupting forges.token via a temp trigger? Even simpler: cancel a
		// derived context only fails setState too, so verify with a second forge
		// whose encrypted token cannot decrypt (forgeByID returns non-ErrNotFound!).
		res, err := be.s.db.W.Exec(`INSERT INTO forges(kind, name, base_url, token, webhook_secret, created_at) VALUES ('forgejo', 'bad', 'https://bad.example.com', 'tok', '', 'not-an-int')`)
		if err != nil {
			t.Fatal(err)
		}
		badForgeID, _ := res.LastInsertId()
		badPR := *pr
		badPR.ForgeID = badForgeID
		be.s.waitForCancelled(be.ctx, b, &badPR, []string{"ci / test"})
		if cur := be.babysit(); cur.State != BabysitWatching || parseFaultRerun(cur.faultReruns).cancelErrs != 1 {
			t.Fatalf("transient forgeByID error: state=%s fault_reruns=%q wait=%q, want watching with cancelErrs=1", cur.State, cur.faultReruns, cur.Wait)
		}
	})

	t.Run("re-hold after resume counts as a new 24h needs_person entry", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		b := be.babysit()
		be.s.setNeedsPerson(be.ctx, b, pr, "couldn't merge: temp", needsperson.ReasonMergeRefused, needsperson.SiteBabysitMergeRefused)
		be.setClock(be.clockNow().Add(time.Minute))
		if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Via: "cli"}); err != nil {
			t.Fatalf("resume: %v", err)
		}
		be.setClock(be.clockNow().Add(time.Minute))
		b = be.babysit()
		be.s.setNeedsPerson(be.ctx, b, pr, "couldn't merge: temp", needsperson.ReasonMergeRefused, needsperson.SiteBabysitMergeRefused)
		snap, err := be.s.HealthSnapshot(be.ctx, be.admin, be.p.Key, 1)
		if err != nil {
			t.Fatalf("HealthSnapshot: %v", err)
		}
		if got := snap.Snapshot.Problems.Babysitters.NeedsPersonGap24h; got != 2 {
			t.Fatalf("NeedsPersonGap24h after resume + re-hold = %d, want 2", got)
		}
	})

	t.Run("parked empty reason_kind backfill does not inflate 24h count", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		b := be.babysit()
		b.Round = 1
		b.RoundSHA = pr.HeadSHA
		b.Rounds = []BabysitRound{{N: 1, SHA: pr.HeadSHA, Parked: "ambiguous", ParkSHA: pr.HeadSHA, Question: "which way?", Because: "owner call"}}
		be.s.saveRounds(be.ctx, b)
		now := be.s.nowMS()
		be.exec(fmt.Sprintf(`UPDATE babysits SET state = 'needs_person', wait = 'waiting for a person''s answer: which way?', needs_person_reason_kind = '', needs_person_trigger_site = '' WHERE id = %d`, b.ID))
		if _, err := be.s.db.W.Exec(`INSERT INTO babysit_waits(pr_id, babysit_id, state, wait, reason_kind, trigger_site, at) VALUES (?, ?, 'needs_person', ?, '', '', ?)`,
			pr.ID, b.ID, parkWait+"which way?", now); err != nil {
			t.Fatal(err)
		}
		be.setClock(be.clockNow().Add(time.Minute))
		be.step()
		if cur := be.babysit(); cur.NeedsPersonReasonKind != needsperson.ReasonParkedQuestion {
			t.Fatalf("parked backfill did not set reason_kind: %q", cur.NeedsPersonReasonKind)
		}
		snap, err := be.s.HealthSnapshot(be.ctx, be.admin, be.p.Key, 1)
		if err != nil {
			t.Fatalf("HealthSnapshot: %v", err)
		}
		if got := snap.Snapshot.Problems.Babysitters.NeedsPerson24h; got != 1 {
			t.Fatalf("NeedsPerson24h after parked backfill = %d, want 1", got)
		}
	})

	t.Run("read-nothing exhaustion metric increments once per stuck head", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		be.auditBox()
		pr, _ := seedCarriedUnverifiedFix(t, be, "9b55f38aaaa")
		reqKey := fmt.Sprintf(prAuditKey, pr.ID, "9b55f38aaaa")
		emptyAttempts, _ := json.Marshal([]AuditAttempt{{Model: "claude/sonnet", Outcome: "nothing"}})
		ts := be.s.nowMS() + 1000
		// Seed verifyAuditMaxRetries prior rotations + current empty canonical audit.
		for i := range verifyAuditMaxRetries {
			if _, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number, status, model, instructions, request_key, owner_id, purpose, attempts, created_at, finished_at)
				VALUES (?, ?, ?, 'pr', '9b55f38aaaa', 'main', '9b55f38aaaa', ?, 7, 'done', 'claude/sonnet', ?, ?, ?, '', ?, ?, ?)`,
				be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, fmt.Sprintf("%s:prior-verify:%d", reqKey, 100+i), be.admin.User.ID, string(emptyAttempts), ts, ts); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number, status, model, instructions, request_key, owner_id, purpose, attempts, created_at, finished_at)
			VALUES (?, ?, ?, 'pr', '9b55f38aaaa', 'main', '9b55f38aaaa', ?, 7, 'done', 'claude/sonnet', ?, ?, ?, '', ?, ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, reqKey, be.admin.User.ID, string(emptyAttempts), ts+1, ts+1); err != nil {
			t.Fatal(err)
		}
		before := counterValue(t, babysitSelfRecoveryRetries.WithLabelValues("verify_read_nothing", "exhausted"))
		be.s.ensureVerifyingFollowUpAuditState(be.ctx, be.pr(7))
		be.s.ensureVerifyingFollowUpAuditState(be.ctx, be.pr(7))
		if got := counterValue(t, babysitSelfRecoveryRetries.WithLabelValues("verify_read_nothing", "exhausted")); got != before+1 {
			t.Fatalf("verify_read_nothing exhausted incremented by %v on 2 calls, want 1", got-before)
		}
	})

	t.Run("forced verifying audit transient insert error schedules bounded retry", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		be.auditBox()
		_, _ = seedCarriedUnverifiedFix(t, be, "9c55f38aaaa")

		// Inject a transient SQLite write error during insertAuditTx.
		be.exec(`CREATE TRIGGER fail_audit_insert BEFORE INSERT ON code_audits BEGIN SELECT RAISE(ABORT, 'database is locked'); END`)
		be.step()
		b := be.babysit()
		if b.State != BabysitWatching || !strings.Contains(b.Wait, "couldn't start verifying follow-up audit yet") {
			t.Fatalf("transient insertAuditTx error parked in %s (%q), want watching with retry note", b.State, b.Wait)
		}

		// Clear transient fault and advance past cooldown: verifying audit queues cleanly.
		be.exec(`DROP TRIGGER fail_audit_insert`)
		be.setClock(be.clockNow().Add(verifyAuditRetryCooldown + time.Minute))
		be.step()
		if got := be.audits(); len(got) != 2 || !strings.Contains(got[1], "9c55f38aaaa") {
			t.Fatalf("expected verifying audit enqueued after insert fault cleared, got %v", got)
		}
	})

	t.Run("verify prepare cooldown honored when earlier same-change head has failed audit", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		be.auditBox()
		pr, _ := seedCarriedUnverifiedFix(t, be, "9d55f38aaaa")

		// Seed a failed verifying audit on earlier head 9d55f38aaaa, then push
		// same-content head 9d55f38bbbb (content_sha='9d55f38aaaa') so
		// verifyRetryPlanFor finds a plan for the current head.
		now := be.s.nowMS()
		if _, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, pr_id, pr_number, status, model, instructions, request_key, owner_id, purpose, error, created_at, finished_at)
			VALUES (?, ?, ?, 'pr', '9d55f38aaaa', 'main', '9d55f38aaaa', ?, 7, 'failed', 'claude/sonnet', ?, ?, ?, '', 'runner crashed', ?, ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, fmt.Sprintf(prAuditKey, pr.ID, "9d55f38aaaa"), be.admin.User.ID, now+500, now+1000); err != nil {
			t.Fatal(err)
		}
		be.pushMine("9d55f38bbbb")
		be.ci("9d55f38bbbb", CheckSuccess)
		be.exec("DELETE FROM code_audits WHERE ref = '9d55f38bbbb'")
		be.exec(fmt.Sprintf(`UPDATE pull_requests SET carried_sha = '9d55f38bbbb', carried_from_sha = '9d55f38aaaa' WHERE id = %d`, pr.ID))

		var failGetPR atomic.Bool
		failGetPR.Store(true)
		orig := be.s.Forges
		be.s.Forges = transientGetPRForge{shipForge: be.sg, fail: &failGetPR}
		defer func() { be.s.Forges = orig }()

		prNow := be.pr(7)
		if _, found := be.s.verifyRetryPlanFor(be.ctx, prNow); !found {
			t.Fatal("setup error: expected verifyRetryPlanFor to find failed earlier-head audit")
		}

		// Two steps 10 seconds apart must both return retryLater (honoring cooldown)
		// instead of burning both prepare retries back-to-back.
		st1 := be.s.ensureVerifyingFollowUpAuditState(be.ctx, prNow)
		if !st1.retryLater {
			t.Fatalf("first transient prepare error: %+v, want retryLater=true", st1)
		}
		be.setClock(be.clockNow().Add(10 * time.Second))
		st2 := be.s.ensureVerifyingFollowUpAuditState(be.ctx, prNow)
		if !st2.retryLater {
			t.Fatalf("second step inside cooldown burned retry budget: %+v, want retryLater=true", st2)
		}
	})

	t.Run("runner offline past grace records ReasonRunnerUnavailable", func(t *testing.T) {
		be := newBabysitEnv(t)
		pr := be.open()
		be.runnerOnline()
		be.online, be.away = false, true
		be.setClock(be.clockNow().Add(2 * time.Minute))
		be.start(pr)
		be.ci("7777777aaaa", CheckFailed)
		be.setClock(be.clockNow().Add(babysitRunnerGrace + time.Minute))
		be.step()
		b := be.babysit()
		if b.State != BabysitNeedsPerson {
			t.Fatalf("state=%s (%q), want needs_person", b.State, b.Wait)
		}
		if b.NeedsPersonReasonKind != needsperson.ReasonRunnerUnavailable || b.NeedsPersonTriggerSite != needsperson.SiteBabysitRoundHandover {
			t.Fatalf("metadata=(%q, %q), want (%q, %q)", b.NeedsPersonReasonKind, b.NeedsPersonTriggerSite, needsperson.ReasonRunnerUnavailable, needsperson.SiteBabysitRoundHandover)
		}
		if got := needsperson.CategoryFor(b.NeedsPersonReasonKind); got != needsperson.CategoryAutomationGap {
			t.Fatalf("category=%q, want %q", got, needsperson.CategoryAutomationGap)
		}
	})

	t.Run("protectedHandoff records ReasonProtectedFilesHandoff as human_gate", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		b := be.babysit()
		r := BabysitRound{
			N:       1,
			SHA:     pr.HeadSHA,
			To:      "runner",
			At:      be.clockNow(),
			Outcome: "changed protected files (.github/workflows/ci.yml)",
		}
		be.s.protectedHandoff(be.ctx, b, pr, &r, ".github/workflows/ci.yml", "ci / test fails")
		cur := be.babysit()
		if cur.State != BabysitNeedsPerson {
			t.Fatalf("state=%s (%q), want needs_person", cur.State, cur.Wait)
		}
		if cur.NeedsPersonReasonKind != needsperson.ReasonProtectedFilesHandoff || cur.NeedsPersonTriggerSite != needsperson.SiteProtectedHandoff {
			t.Fatalf("metadata=(%q, %q), want (%q, %q)", cur.NeedsPersonReasonKind, cur.NeedsPersonTriggerSite, needsperson.ReasonProtectedFilesHandoff, needsperson.SiteProtectedHandoff)
		}
		if got := needsperson.CategoryFor(cur.NeedsPersonReasonKind); got != needsperson.CategoryHumanGate {
			t.Fatalf("category=%q, want %q", got, needsperson.CategoryHumanGate)
		}
	})
}

// WP-2734 (c11673, c11674, 5895.4): legacy pre-0408 needs_person rows across
// all trigger sites (not only parked repair) must backfill metadata in place
// without writing duplicate babysit_waits rows, firing spurious transition
// metrics, or inflating 24h HealthSnapshot counts; non-needs_person states
// must not trigger spurious state transitions on stale needs_person metadata.
func TestLegacyNeedsPersonBackfillAndNonNeedsPersonStateCheck(t *testing.T) {
	t.Run("non-parked legacy needs_person row backfills in place on unchanged wait", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		b := be.babysit()
		holdAt := be.clockNow().UnixMilli()
		be.exec(fmt.Sprintf(`UPDATE babysits SET state = 'needs_person', wait = '%s', wait_at = %d, needs_person_reason_kind = '', needs_person_trigger_site = '' WHERE id = %d`,
			outsidePRWait, holdAt, b.ID))
		if _, err := be.s.db.W.Exec(`INSERT INTO babysit_waits(pr_id, babysit_id, state, wait, reason_kind, trigger_site, at) VALUES (?, ?, 'needs_person', ?, '', '', ?)`,
			pr.ID, b.ID, outsidePRWait, holdAt); err != nil {
			t.Fatal(err)
		}
		var waitsBefore int
		if err := be.s.db.R.QueryRow(`SELECT count(*) FROM babysit_waits WHERE babysit_id = ?`, b.ID).Scan(&waitsBefore); err != nil {
			t.Fatal(err)
		}
		beforeMetric := counterValue(t, babysitNeedsPersonTransitions.WithLabelValues(
			needsperson.ReasonOutsidePR, needsperson.SiteBabysitOutsidePR, needsperson.CategoryHumanGate))

		be.setClock(be.clockNow().Add(5 * time.Minute))
		// Mark PR as from outside repo and run a normal babysit step.
		be.exec(fmt.Sprintf(`UPDATE pull_requests SET outside = 1 WHERE id = %d`, pr.ID))
		be.step()

		cur := be.babysit()
		if cur.State != BabysitNeedsPerson {
			t.Fatalf("state=%s, want needs_person", cur.State)
		}
		if cur.NeedsPersonReasonKind != needsperson.ReasonOutsidePR || cur.NeedsPersonTriggerSite != needsperson.SiteBabysitOutsidePR {
			t.Fatalf("backfilled metadata=(%q, %q), want (%q, %q)", cur.NeedsPersonReasonKind, cur.NeedsPersonTriggerSite, needsperson.ReasonOutsidePR, needsperson.SiteBabysitOutsidePR)
		}
		if cur.WaitSince.UnixMilli() != holdAt {
			t.Fatalf("wait_at clobbered: got %d, want %d", cur.WaitSince.UnixMilli(), holdAt)
		}
		var waitsAfter int
		if err := be.s.db.R.QueryRow(`SELECT count(*) FROM babysit_waits WHERE babysit_id = ?`, b.ID).Scan(&waitsAfter); err != nil {
			t.Fatal(err)
		}
		if waitsAfter != waitsBefore {
			t.Fatalf("babysit_waits rows grew from %d to %d on legacy backfill", waitsBefore, waitsAfter)
		}
		if got := counterValue(t, babysitNeedsPersonTransitions.WithLabelValues(
			needsperson.ReasonOutsidePR, needsperson.SiteBabysitOutsidePR, needsperson.CategoryHumanGate)); got != beforeMetric {
			t.Fatalf("babysitNeedsPersonTransitions incremented on legacy backfill: got %v, want %v", got, beforeMetric)
		}
		snap, err := be.s.HealthSnapshot(be.ctx, be.admin, be.p.Key, 1)
		if err != nil {
			t.Fatalf("HealthSnapshot: %v", err)
		}
		if got := snap.Snapshot.Problems.Babysitters.NeedsPerson24h; got != 1 {
			t.Fatalf("NeedsPerson24h = %d, want 1", got)
		}
	})

	t.Run("legacy needs_person row wait update for same reason does not inflate 24h count or metric", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		b := be.babysit()
		holdAt := be.clockNow().UnixMilli()
		be.exec(fmt.Sprintf(`UPDATE babysits SET state = 'needs_person', wait = 'couldn''t merge: attempt 1', wait_at = %d, needs_person_reason_kind = '', needs_person_trigger_site = '' WHERE id = %d`,
			holdAt, b.ID))
		if _, err := be.s.db.W.Exec(`INSERT INTO babysit_waits(pr_id, babysit_id, state, wait, reason_kind, trigger_site, at) VALUES (?, ?, 'needs_person', 'couldn''t merge: attempt 1', '', '', ?)`,
			pr.ID, b.ID, holdAt); err != nil {
			t.Fatal(err)
		}
		beforeMetric := counterValue(t, babysitNeedsPersonTransitions.WithLabelValues(
			needsperson.ReasonMergeRefused, needsperson.SiteBabysitMergeRefused, needsperson.CategoryAutomationGap))

		be.setClock(be.clockNow().Add(5 * time.Minute))
		b = be.babysit()
		be.s.setNeedsPerson(be.ctx, b, pr, "couldn't merge: attempt 2", needsperson.ReasonMergeRefused, needsperson.SiteBabysitMergeRefused)

		if got := counterValue(t, babysitNeedsPersonTransitions.WithLabelValues(
			needsperson.ReasonMergeRefused, needsperson.SiteBabysitMergeRefused, needsperson.CategoryAutomationGap)); got != beforeMetric {
			t.Fatalf("babysitNeedsPersonTransitions incremented on same-reason wait update from legacy row: got %v, want %v", got, beforeMetric)
		}
		snap, err := be.s.HealthSnapshot(be.ctx, be.admin, be.p.Key, 1)
		if err != nil {
			t.Fatalf("HealthSnapshot: %v", err)
		}
		bh := snap.Snapshot.Problems.Babysitters
		if bh.NeedsPerson24h != 1 || bh.NeedsPersonGap24h != 1 {
			t.Fatalf("24h counts inflated after legacy wait update: NeedsPerson24h=%d NeedsPersonGap24h=%d, want 1/1; triggers=%+v",
				bh.NeedsPerson24h, bh.NeedsPersonGap24h, bh.NeedsPersonTriggers)
		}
	})

	// Audits 5977.1 & 5977.2: the wait text of these holds classifies as a
	// different reason from the one the live code records for them.
	for _, tc := range []struct{ name, legacyWait, wait, reason, site string }{
		{"recoverable handover", "round 1 needs a person (no live session): no runner online",
			"round 1 needs a person (no live session): the runner is still offline",
			needsperson.ReasonRunnerUnavailable, needsperson.SiteBabysitRoundHandover},
		{"parked with no round", parkWait + "why it stopped", parkWait + "why it stopped, reworded",
			needsperson.ReasonParkedNoRound, needsperson.SiteParkNoRound},
	} {
		t.Run("legacy "+tc.name+" wait update is the same hold", func(t *testing.T) {
			be := newBabysitEnv(t)
			be.runnerOnline()
			pr := be.open()
			be.start(pr)
			b := be.babysit()
			holdAt := be.clockNow().UnixMilli()
			if _, err := be.s.db.W.Exec(`UPDATE babysits SET state = 'needs_person', wait = ?, wait_at = ?, needs_person_reason_kind = '', needs_person_trigger_site = '' WHERE id = ?`,
				tc.legacyWait, holdAt, b.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := be.s.db.W.Exec(`INSERT INTO babysit_waits(pr_id, babysit_id, state, wait, reason_kind, trigger_site, at) VALUES (?, ?, 'needs_person', ?, '', '', ?)`,
				pr.ID, b.ID, tc.legacyWait, holdAt); err != nil {
				t.Fatal(err)
			}
			metric := babysitNeedsPersonTransitions.WithLabelValues(tc.reason, tc.site, needsperson.CategoryFor(tc.reason))
			before := counterValue(t, metric)

			be.setClock(be.clockNow().Add(5 * time.Minute))
			be.s.setNeedsPerson(be.ctx, be.babysit(), pr, tc.wait, tc.reason, tc.site)

			if got := counterValue(t, metric); got != before {
				t.Fatalf("babysitNeedsPersonTransitions = %v, want %v", got, before)
			}
			snap, err := be.s.HealthSnapshot(be.ctx, be.admin, be.p.Key, 1)
			if err != nil {
				t.Fatalf("HealthSnapshot: %v", err)
			}
			bh := snap.Snapshot.Problems.Babysitters
			if bh.NeedsPerson24h != 1 {
				t.Fatalf("NeedsPerson24h = %d, want 1; triggers=%+v", bh.NeedsPerson24h, bh.NeedsPersonTriggers)
			}
		})
	}

	t.Run("non-needs_person state ignores stale metadata without writing duplicate transition", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		b := be.babysit()
		origWaitAt := be.clockNow().UnixMilli()
		be.exec(fmt.Sprintf(`UPDATE babysits SET state = 'watching', wait = 'checks running', wait_at = %d, needs_person_reason_kind = 'outside_pr', needs_person_trigger_site = 'babysit.outsidePR' WHERE id = %d`,
			origWaitAt, b.ID))
		var waitsBefore int
		if err := be.s.db.R.QueryRow(`SELECT count(*) FROM babysit_waits WHERE babysit_id = ?`, b.ID).Scan(&waitsBefore); err != nil {
			t.Fatal(err)
		}

		be.setClock(be.clockNow().Add(5 * time.Minute))
		b = be.babysit()
		be.s.setState(be.ctx, b, pr, BabysitWatching, "checks running")

		cur := be.babysit()
		if cur.NeedsPersonReasonKind != "" || cur.NeedsPersonTriggerSite != "" {
			t.Fatalf("stale metadata not cleared: (%q, %q)", cur.NeedsPersonReasonKind, cur.NeedsPersonTriggerSite)
		}
		if cur.WaitSince.UnixMilli() != origWaitAt {
			t.Fatalf("wait_at clobbered on same watching state: got %d, want %d", cur.WaitSince.UnixMilli(), origWaitAt)
		}
		var waitsAfter int
		if err := be.s.db.R.QueryRow(`SELECT count(*) FROM babysit_waits WHERE babysit_id = ?`, b.ID).Scan(&waitsAfter); err != nil {
			t.Fatal(err)
		}
		if waitsAfter != waitsBefore {
			t.Fatalf("babysit_waits rows grew from %d to %d on non-needs_person state", waitsBefore, waitsAfter)
		}
	})
}
