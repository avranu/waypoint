package core

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

type closeForge struct {
	*shipForge
	cm       sync.Mutex
	closed   []int
	closeErr error
}

func (f *closeForge) ClosePR(_ context.Context, _ *Forge, repo string, number int) error {
	f.cm.Lock()
	defer f.cm.Unlock()
	if f.closeErr != nil {
		return f.closeErr
	}
	f.closed = append(f.closed, number)
	f.mu.Lock()
	if p, ok := f.prs[repo+"#"+itoa(number)]; ok {
		cp := *p
		cp.State = "closed"
		f.prs[repo+"#"+itoa(number)] = &cp
	}
	f.mu.Unlock()
	return nil
}

func (f *closeForge) closedNumbers() []int {
	f.cm.Lock()
	defer f.cm.Unlock()
	out := make([]int, len(f.closed))
	copy(out, f.closed)
	return out
}

// WP-2157: Superseding an armed, babysat PR with undealt review comments,
// an active round job, a queued PR audit, and a queued review bot run disarms
// auto-merge, stops babysitting, cancels audits & bot runs, pauses bots,
// blocks re-arming/merging/babysitting, and prevents agents from clearing it.
func TestSupersedePullRequestDisarmsStopsBabysitCancelsWorkAndBlocksMerge(t *testing.T) {
	be := newBabysitEnv(t)
	cf := &closeForge{shipForge: be.sg}
	be.s.Forges = cf
	be.runnerOnline()
	be.policy(MergePolicyInput{AutoMerge: ptr(true), ReviewWaitMinutes: ptr(0), QuietMinutes: ptr(0)})

	// Seed an undealt review comment on #7 (normally blocks agent StopBabysit!).
	be.sg.setNotes(PRNote{ID: "801", Kind: "comment", Author: "carol", Body: "Split this PR up.", At: time.Now()})
	oldPR := be.open() // #7
	if _, err := be.s.MergePR(be.ctx, be.admin, oldPR.ID, MergeInput{WhenReady: true}); err != nil {
		t.Fatal(err)
	}
	// Mark wip_auto=1 to ensure supersede clears draft-first promotion too.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET wip_auto = 1 WHERE id = ?`, oldPR.ID); err != nil {
		t.Fatal(err)
	}
	be.start(oldPR)
	be.ci("7777777aaaa", CheckFailed)
	bBefore := be.babysit()
	if bBefore == nil || !bBefore.Active || bBefore.JobID == 0 {
		t.Fatalf("expected active babysit with round job before supersede, got %+v", bBefore)
	}
	roundJobID := bBefore.JobID

	// Queue a PR audit and a bot review run on #7.
	now := be.s.nowMS()
	var auditID int64
	if err := be.s.db.W.QueryRowContext(be.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, ref, pr_id, pr_number, status, owner_id, purpose, request_key, created_at)
		VALUES (?, ?, ?, 'pr', ?, ?, ?, ?, ?, '', 'pr-audit:7', ?) RETURNING id`,
		be.p.ID, be.f.ID, oldPR.Repo, oldPR.HeadSHA, oldPR.ID, oldPR.Number, AuditQueued, be.admin.User.ID, now).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	var botRunID int64
	if err := be.s.db.W.QueryRowContext(be.ctx, `INSERT INTO bot_runs(project_id, pr_id, kind, status, head_sha, created_at)
		VALUES (?, ?, 'review', 'queued', ?, ?) RETURNING id`,
		be.p.ID, oldPR.ID, oldPR.HeadSHA, now).Scan(&botRunID); err != nil {
		t.Fatal(err)
	}

	// Open two replacement PRs (#8 open, #9 already merged).
	rep1 := ForgePR{Number: 8, Title: "Part 1", Author: "sam", HeadRef: "part-1", HeadSHA: "8888888aaaa", BaseRef: "main", State: "open", HeadRepo: "me/app"}
	rep2 := ForgePR{Number: 9, Title: "Part 2", Author: "sam", HeadRef: "part-2", HeadSHA: "9999999aaaa", BaseRef: "main", State: "merged", HeadRepo: "me/app"}
	be.sg.setPR(be.f, "me/app", rep1, sampleDiff)
	be.sg.setPR(be.f, "me/app", rep2, sampleDiff)
	if _, err := be.s.recordPR(be.ctx, be.f, "me/app", &rep1, false); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.recordPR(be.ctx, be.f, "me/app", &rep2, false); err != nil {
		t.Fatal(err)
	}

	// An agent supersedes #7 by #8 and #9 with KeepOpen=true.
	res, err := be.s.SupersedePullRequest(be.ctx, be.agent, oldPR.ID, SupersedePRInput{
		By:       []SupersedeTarget{{Number: 8}, {Number: 9}},
		KeepOpen: true,
		Note:     "split into focused PRs",
	})
	if err != nil {
		t.Fatalf("SupersedePullRequest: %v", err)
	}
	if !res.Disarmed || !res.StoppedBabysit || res.CancelledAudits != 1 || res.CancelledRuns != 1 || !res.Commented || res.Closed {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.PR == nil || res.PR.SupersededAt == nil || len(res.PR.SupersededBy) != 2 || res.PR.SupersededNote != "split into focused PRs" {
		t.Fatalf("PRDetail missing supersede metadata: %+v", res.PR)
	}
	if len(cf.closedNumbers()) != 0 {
		t.Fatalf("KeepOpen=true closed PR on forge: %v", cf.closedNumbers())
	}

	// Verify DB state: disarmed, arm_declined=1, wip_auto=0, babysit stopped, round job cancelled, audit & bot_run cancelled.
	cur := be.pr(7)
	if cur.ArmedAt != nil || cur.armDeclined != 1 || cur.WipAuto {
		t.Fatalf("PR not fully disarmed/cleared: armed=%v declined=%d wipAuto=%v", cur.ArmedAt, cur.armDeclined, cur.WipAuto)
	}
	bAfter := be.babysit()
	if bAfter == nil || bAfter.Active || bAfter.State != BabysitStopped || !strings.Contains(bAfter.EndReason, "superseded by #8, #9") {
		t.Fatalf("babysit not stopped cleanly: %+v", bAfter)
	}
	var jobState, auditStatus, runStatus string
	_ = be.s.db.R.QueryRowContext(be.ctx, `SELECT state FROM runner_jobs WHERE id = ?`, roundJobID).Scan(&jobState)
	_ = be.s.db.R.QueryRowContext(be.ctx, `SELECT status FROM code_audits WHERE id = ?`, auditID).Scan(&auditStatus)
	_ = be.s.db.R.QueryRowContext(be.ctx, `SELECT status FROM bot_runs WHERE id = ?`, botRunID).Scan(&runStatus)
	if jobState != "cancelled" {
		t.Errorf("round job state = %q, want cancelled", jobState)
	}
	if auditStatus != AuditCancelled {
		t.Errorf("audit status = %q, want cancelled", auditStatus)
	}
	if runStatus != "cancelled" {
		t.Errorf("bot_run status = %q, want cancelled", runStatus)
	}

	// Forge comment was posted naming both replacements and note.
	if got := strings.Join(be.posted(), "\n"); !strings.Contains(got, "Superseded by #8, #9.") || !strings.Contains(got, "split into focused PRs") {
		t.Errorf("missing supersede comment on forge: %q", got)
	}

	// Superseded PR cannot merge, cannot arm, cannot auto-arm, cannot start babysit, and is skipped by PRFilter.
	rd, err := be.s.PRReadiness(be.ctx, be.admin, oldPR.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rd.Ready || !strings.Contains(strings.Join(rd.Reasons, "; "), "superseded by #8, #9") {
		t.Errorf("readiness did not report superseded: ready=%v reasons=%v", rd.Ready, rd.Reasons)
	}
	if _, err := be.s.MergePR(be.ctx, be.admin, oldPR.ID, MergeInput{WhenReady: true}); !IsInvalid(err) {
		t.Errorf("MergePR --when-ready succeeded on superseded PR: %v", err)
	}
	if _, err := be.s.MergePR(be.ctx, be.admin, oldPR.ID, MergeInput{}); !IsInvalid(err) {
		t.Errorf("MergePR now succeeded on superseded PR: %v", err)
	}
	if be.s.autoArm(be.ctx, oldPR.ID) {
		t.Error("autoArm re-armed a superseded PR")
	}
	if _, err := be.s.StartBabysit(be.ctx, be.admin, oldPR.ID, BabysitInput{}); !IsInvalid(err) {
		t.Errorf("StartBabysit succeeded on superseded PR: %v", err)
	}
	if why := (&PRFilter{}).skip(cur, EvPRUpdated); why != "superseded" {
		t.Errorf("PRFilter.skip = %q, want superseded", why)
	}

	// An agent CANNOT clear superseded (prevents review-evasion via supersede + unsupersede).
	if _, err := be.s.UnsupersedePullRequest(be.ctx, be.agent, oldPR.ID); !errors.Is(err, ErrForbidden) {
		t.Errorf("agent UnsupersedePullRequest = %v, want ErrForbidden", err)
	}

	// A person CAN clear superseded; arm_declined remains set so it does not unexpectedly auto-arm.
	cleared, err := be.s.UnsupersedePullRequest(be.ctx, be.admin, oldPR.ID)
	if err != nil {
		t.Fatalf("person UnsupersedePullRequest: %v", err)
	}
	if cleared.SupersededAt != nil || len(cleared.SupersededBy) != 0 {
		t.Errorf("UnsupersedePullRequest did not clear metadata: %+v", cleared)
	}
	if be.pr(7).armDeclined != 1 {
		t.Errorf("arm_declined cleared unexpectedly after unsupersede")
	}
}

// WP-2157: By default (KeepOpen=false), SupersedePullRequest closes the PR on
// the forge and marks it closed in Waypoint. When forge ClosePR fails, local
// disarm/stop protections still apply and a Warning is returned.
func TestSupersedePullRequestClosesOnForgeAndHandlesCloseFailure(t *testing.T) {
	be := newBabysitEnv(t)
	cf := &closeForge{shipForge: be.sg}
	be.s.Forges = cf
	be.policy(MergePolicyInput{AutoMerge: ptr(true), ReviewWaitMinutes: ptr(0), QuietMinutes: ptr(0)})

	old1 := be.open() // #7
	rep := ForgePR{Number: 10, Title: "Replacement", Author: "sam", HeadRef: "rep", HeadSHA: "1010101aaaa", BaseRef: "main", State: "open", HeadRepo: "me/app"}
	be.sg.setPR(be.f, "me/app", rep, sampleDiff)
	if _, err := be.s.recordPR(be.ctx, be.f, "me/app", &rep, false); err != nil {
		t.Fatal(err)
	}

	res, err := be.s.SupersedePullRequest(be.ctx, be.agent, old1.ID, SupersedePRInput{
		By: []SupersedeTarget{{Number: 10}},
	})
	if err != nil {
		t.Fatalf("SupersedePullRequest default close: %v", err)
	}
	if !res.Closed || res.Warning != "" {
		t.Fatalf("expected clean close, got closed=%v warning=%q", res.Closed, res.Warning)
	}
	if nums := cf.closedNumbers(); len(nums) != 1 || nums[0] != 7 {
		t.Fatalf("forge closed = %v, want [7]", nums)
	}
	if st := be.pr(7).State; st != "closed" {
		t.Fatalf("PR state = %q, want closed", st)
	}

	// Now simulate a forge ClosePR failure on #11: local disarm/supersede must still succeed.
	old2FP := ForgePR{Number: 11, Title: "Old 2", Author: "sam", HeadRef: "old-2", HeadSHA: "1111111aaaa", BaseRef: "main", State: "open", HeadRepo: "me/app",
		Body: "Generated with [Claude Code](https://claude.com/claude-code)"}
	be.sg.setPR(be.f, "me/app", old2FP, sampleDiff)
	old2, err := be.s.recordPR(be.ctx, be.f, "me/app", &old2FP, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.MergePR(be.ctx, be.admin, old2.ID, MergeInput{WhenReady: true}); err != nil {
		t.Fatal(err)
	}
	cf.closeErr = errors.New("forge 500")
	res2, err := be.s.SupersedePullRequest(be.ctx, be.agent, old2.ID, SupersedePRInput{
		By: []SupersedeTarget{{Number: 10}},
	})
	if err != nil {
		t.Fatalf("SupersedePullRequest with ClosePR failure returned error: %v", err)
	}
	if res2.Closed || !res2.Disarmed || !strings.Contains(res2.Warning, "could not close on the forge") {
		t.Fatalf("expected disarmed with warning, got %+v", res2)
	}
	if cur := be.pr(11); cur.ArmedAt != nil || cur.SupersededAt == nil {
		t.Fatalf("PR #11 not safely disarmed/superseded despite close failure: armed=%v superseded=%v", cur.ArmedAt, cur.SupersededAt)
	}
}

// WP-2157: Validation and permission checks on SupersedePullRequest.
func TestSupersedePullRequestValidationAndPermissions(t *testing.T) {
	be := newBabysitEnv(t)
	oldPR := be.open() // #7

	closedFP := ForgePR{Number: 12, Title: "Abandoned", Author: "sam", HeadRef: "dead", HeadSHA: "1212121aaaa", BaseRef: "main", State: "closed", HeadRepo: "me/app"}
	mergedFP := ForgePR{Number: 13, Title: "Already merged", Author: "sam", HeadRef: "done", HeadSHA: "1313131aaaa", BaseRef: "main", State: "merged", HeadRepo: "me/app"}
	openFP := ForgePR{Number: 14, Title: "Active", Author: "sam", HeadRef: "act", HeadSHA: "1414141aaaa", BaseRef: "main", State: "open", HeadRepo: "me/app"}
	for _, fp := range []ForgePR{closedFP, mergedFP, openFP} {
		be.sg.setPR(be.f, "me/app", fp, sampleDiff)
		if _, err := be.s.recordPR(be.ctx, be.f, "me/app", &fp, false); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := be.s.SupersedePullRequest(be.ctx, be.admin, oldPR.ID, SupersedePRInput{}); !IsInvalid(err) {
		t.Errorf("empty By: got %v, want invalid", err)
	}
	if _, err := be.s.SupersedePullRequest(be.ctx, be.admin, oldPR.ID, SupersedePRInput{By: []SupersedeTarget{{Number: 7}}}); !IsInvalid(err) {
		t.Errorf("self supersede: got %v, want invalid", err)
	}
	if _, err := be.s.SupersedePullRequest(be.ctx, be.admin, oldPR.ID, SupersedePRInput{By: []SupersedeTarget{{Number: 12}}}); !IsInvalid(err) {
		t.Errorf("closed replacement: got %v, want invalid", err)
	}
	if _, err := be.s.SupersedePullRequest(be.ctx, be.admin, be.pr(13).ID, SupersedePRInput{By: []SupersedeTarget{{Number: 14}}}); !IsInvalid(err) {
		t.Errorf("supersede already merged PR: got %v, want invalid", err)
	}
	if _, err := be.s.SupersedePullRequest(be.ctx, be.admin, oldPR.ID, SupersedePRInput{By: []SupersedeTarget{{Number: 999}}}); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown replacement: got %v, want ErrNotFound", err)
	}

	viewer := be.user("bob", false)
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, viewer.User.Username, "viewer"); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.SupersedePullRequest(be.ctx, viewer, oldPR.ID, SupersedePRInput{By: []SupersedeTarget{{Number: 14}}}); !errors.Is(err, ErrForbidden) {
		t.Errorf("viewer supersede: got %v, want ErrForbidden", err)
	}
}

// WP-2157 (M1, M2, M5): After supersede + person unsupersede, supersede-cancelled
// audits and bot runs must not satisfy headAudited or reviewerReports; adding the
// automerge label to a superseded PR must not arm it; agents cannot supersede a
// person's PR or cancel AuditCheck; and supersede cycles are rejected.
func TestSupersedeGuardsAgainstReviewBypassLabelRearmAgentScopeAndCycles(t *testing.T) {
	be := newBabysitEnv(t)
	be.policy(MergePolicyInput{AutoMerge: ptr(false), ReviewWaitMinutes: ptr(30), QuietMinutes: ptr(0)})

	rule := be.onlyRule("Backend review", Rule{
		Trigger: Trigger{Event: "pr_updated"},
		PR:      &PRFilter{Paths: []string{"app/**"}},
		Actions: []Action{{Type: "review"}},
	})

	oldPR := be.open() // #7 (agent-authored)
	repFP := ForgePR{Number: 20, Title: "Replacement", Author: "sam", HeadRef: "rep", HeadSHA: "2020202aaaa", BaseRef: "main", State: "open", HeadRepo: "me/app",
		Body: "Generated with [Claude Code](https://claude.com/claude-code)"}
	personFP := ForgePR{Number: 21, Title: "Human PR", Author: "sam", HeadRef: "human", HeadSHA: "2121212aaaa", BaseRef: "main", State: "open", HeadRepo: "me/app"}
	be.sg.setPR(be.f, "me/app", repFP, sampleDiff)
	be.sg.setPR(be.f, "me/app", personFP, sampleDiff)
	if _, err := be.s.recordPR(be.ctx, be.f, "me/app", &repFP, false); err != nil {
		t.Fatal(err)
	}
	personPR, err := be.s.recordPR(be.ctx, be.f, "me/app", &personFP, false)
	if err != nil {
		t.Fatal(err)
	}

	// M5: Agent cannot supersede a person-authored PR.
	if _, err := be.s.SupersedePullRequest(be.ctx, be.agent, personPR.ID, SupersedePRInput{
		By: []SupersedeTarget{{Number: 20}}, KeepOpen: true,
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("agent superseding person PR: got %v, want ErrForbidden", err)
	}

	// Clear any completed bot_run from be.open() so only our queued run exists on #7.
	if _, err := be.s.db.W.ExecContext(be.ctx, `DELETE FROM bot_runs WHERE pr_id = ?`, oldPR.ID); err != nil {
		t.Fatal(err)
	}
	// Seed an automatic PR audit, a manual audit, an AuditCheck, and a queued bot run on #7.
	now := be.s.nowMS()
	var autoAuditID, manualAuditID, checkAuditID, runID int64
	if err := be.s.db.W.QueryRowContext(be.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, ref, pr_id, pr_number, status, owner_id, purpose, request_key, created_at)
		VALUES (?, ?, ?, 'pr', ?, ?, ?, ?, ?, '', 'pr-audit:7:head', ?) RETURNING id`,
		be.p.ID, be.f.ID, oldPR.Repo, oldPR.HeadSHA, oldPR.ID, oldPR.Number, AuditQueued, be.admin.User.ID, now).Scan(&autoAuditID); err != nil {
		t.Fatal(err)
	}
	if err := be.s.db.W.QueryRowContext(be.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, ref, pr_id, pr_number, status, owner_id, purpose, request_key, created_at)
		VALUES (?, ?, ?, 'pr', ?, ?, ?, ?, ?, '', '', ?) RETURNING id`,
		be.p.ID, be.f.ID, oldPR.Repo, oldPR.HeadSHA, oldPR.ID, oldPR.Number, AuditQueued, be.admin.User.ID, now).Scan(&manualAuditID); err != nil {
		t.Fatal(err)
	}
	if err := be.s.db.W.QueryRowContext(be.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, ref, pr_id, pr_number, status, owner_id, purpose, request_key, created_at)
		VALUES (?, ?, ?, 'pr', ?, ?, ?, ?, ?, ?, 'check:7', ?) RETURNING id`,
		be.p.ID, be.f.ID, oldPR.Repo, oldPR.HeadSHA, oldPR.ID, oldPR.Number, AuditQueued, be.admin.User.ID, AuditCheck, now).Scan(&checkAuditID); err != nil {
		t.Fatal(err)
	}
	if err := be.s.db.W.QueryRowContext(be.ctx, `INSERT INTO bot_runs(project_id, automation_id, pr_id, kind, status, head_sha, created_at)
		VALUES (?, ?, ?, 'review', 'queued', ?, ?) RETURNING id`,
		be.p.ID, rule.ID, oldPR.ID, oldPR.HeadSHA, now).Scan(&runID); err != nil {
		t.Fatal(err)
	}

	// Agent supersedes #7 by #20 with KeepOpen=true.
	res, err := be.s.SupersedePullRequest(be.ctx, be.agent, oldPR.ID, SupersedePRInput{
		By: []SupersedeTarget{{Number: 20}}, KeepOpen: true,
	})
	if err != nil {
		t.Fatalf("SupersedePullRequest: %v", err)
	}
	if res.CancelledAudits != 1 {
		t.Fatalf("agent cancelled %d audits, want 1 (only automatic pr-audit:*)", res.CancelledAudits)
	}
	var stAuto, stManual, stCheck string
	_ = be.s.db.R.QueryRowContext(be.ctx, `SELECT status FROM code_audits WHERE id = ?`, autoAuditID).Scan(&stAuto)
	_ = be.s.db.R.QueryRowContext(be.ctx, `SELECT status FROM code_audits WHERE id = ?`, manualAuditID).Scan(&stManual)
	_ = be.s.db.R.QueryRowContext(be.ctx, `SELECT status FROM code_audits WHERE id = ?`, checkAuditID).Scan(&stCheck)
	if stAuto != AuditCancelled || stManual != AuditQueued || stCheck != AuditQueued {
		t.Errorf("audit statuses = auto:%s manual:%s check:%s, want cancelled/queued/queued", stAuto, stManual, stCheck)
	}

	// M5: Cycle check — #20 cannot be superseded by already-superseded #7.
	if _, err := be.s.SupersedePullRequest(be.ctx, be.agent, be.pr(20).ID, SupersedePRInput{
		By: []SupersedeTarget{{Number: 7}}, KeepOpen: true,
	}); !IsInvalid(err) {
		t.Fatalf("supersede cycle allowed: %v", err)
	}

	// M2: Adding automerge label to superseded PR #7 must not arm it.
	labeled := bsPR
	labeled.Labels = []string{automergeLabel}
	be.sg.setPR(be.f, "me/app", labeled, sampleDiff)
	if _, err := be.s.recordPR(be.ctx, be.f, "me/app", &labeled, false); err != nil {
		t.Fatal(err)
	}
	if be.pr(7).ArmedAt != nil {
		t.Fatal("automerge label armed a superseded PR")
	}

	// M1: After a person unsupersedes #7, neither the supersede-cancelled audit
	// nor the supersede-cancelled bot run counts as satisfied (remove the
	// uncancelled manual audit first so only the supersede-cancelled auto audit
	// remains on this head).
	if _, err := be.s.db.W.ExecContext(be.ctx, `DELETE FROM code_audits WHERE id = ?`, manualAuditID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.UnsupersedePullRequest(be.ctx, be.admin, oldPR.ID); err != nil {
		t.Fatal(err)
	}
	cur := be.pr(7)
	audited, err := be.s.headAudited(be.ctx, cur)
	if err != nil {
		t.Fatal(err)
	}
	if audited {
		t.Error("superseded-cancelled audit still counted as headAudited after unsupersede")
	}
	if newestID, _, err := be.s.newestAudit(be.ctx, cur.ID); err != nil || newestID == autoAuditID {
		t.Errorf("superseded-cancelled audit became newestAudit: id=%d err=%v", newestID, err)
	}
	pol, _, _ := be.s.repoMergePolicy(be.ctx, cur.ForgeID, cur.Repo)
	missing, err := be.s.reviewersMissing(be.ctx, cur, pol, nil, cur.UpdatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(missing, "; "), "Backend review") {
		t.Errorf("superseded-cancelled bot_run satisfied reviewerReports after unsupersede: missing=%v", missing)
	}
}
