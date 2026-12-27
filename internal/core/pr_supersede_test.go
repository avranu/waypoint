package core

import (
	"context"
	"errors"
	"fmt"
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
	be.sharedLogins()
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
	be.sharedLogins()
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
	be.sharedLogins()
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

	// Clear any completed bot_run from be.open() (after draining async durable
	// automation runs) so only our queued run exists on #7.
	be.settle()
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

	// A person's token in an agent's session supersedes #7 by #20 with
	// KeepOpen=true: it writes as an agent, so it cancels what an agent may.
	sess := *be.admin
	sess.Session = be.agent.Session
	if sess.IsAgent() || !sess.WritesAsAgent() {
		t.Fatal("test invariant: a session actor writes as an agent without being one")
	}
	res, err := be.s.SupersedePullRequest(be.ctx, &sess, oldPR.ID, SupersedePRInput{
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
	be.s.Wait()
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

type whoAmICloseForge struct {
	*closeForge
	mainLogin string
	botLogin  string
	onLogin   func() // runs on each lookup, between the check and the write
}

func (f *whoAmICloseForge) TokenLogin(_ context.Context, fg *Forge) (string, error) {
	if f.onLogin != nil {
		f.onLogin()
	}
	if fg.token == "bot-tok" {
		return f.botLogin, nil
	}
	return f.mainLogin, nil
}

// WP-2278: anything that writes as an agent may supersede a pull request
// Waypoint opened for an agent, one whose description names a coding agent
// under a login agents also write as, or one an agent or bot account opened
// in its own repo (by a replacement in that repo). People's pull requests
// (person_only logins, shared-login ones with no agent line, unlisted logins),
// and outside, mirror, fork and spoofed-author ones, stay a person's.
func TestSupersedePullRequestAgentRules(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	cf := &whoAmICloseForge{
		closeForge: &closeForge{shipForge: be.sg},
		mainLogin:  "sam",
		botLogin:   "waypoint-svc",
	}
	be.s.Forges = cf

	// Attach a second repo on the same forge to test cross-repo replacements.
	if _, err := be.s.AddProjectRepo(be.ctx, be.admin, be.p.Key, be.f.ID, "me/other", false); err != nil {
		t.Fatal(err)
	}

	// Configure realistic forge_people entries:
	// - sam: person-only human login (also mainLogin for token test)
	// - someone-bot: person-only human login ending in "-bot" (WP-947)
	// - shared: person login agents may also write as (person_only = 0)
	// - release-please: a person's login named like a trusted bot
	// - claude: admin-configured forge agent account (user_id NULL)
	// - mirror: mirror account listed as agent to verify D14 mirror guard wins
	if _, err := be.s.SetForgePeople(be.ctx, be.admin, be.f.ID, []ForgePersonInput{
		{Login: "sam", User: be.admin.User.Username, PersonOnly: true},
		{Login: "someone-bot", User: be.admin.User.Username, PersonOnly: true},
		{Login: "shared", User: be.admin.User.Username, PersonOnly: false},
		{Login: "release-please", User: be.admin.User.Username, PersonOnly: false},
		{Login: "claude", Agent: true},
		{Login: "mirror", Agent: true},
	}); err != nil {
		t.Fatal(err)
	}

	record := func(repo string, fp ForgePR) *PullRequest {
		t.Helper()
		if fp.HeadRepo == "" {
			fp.HeadRepo = repo
		}
		if fp.BaseRef == "" {
			fp.BaseRef = "main"
		}
		if fp.State == "" {
			fp.State = "open"
		}
		be.sg.setPR(be.f, repo, fp, sampleDiff)
		pr, err := be.s.recordPR(be.ctx, be.f, repo, &fp, false)
		if err != nil {
			t.Fatalf("recordPR %s#%d: %v", repo, fp.Number, err)
		}
		return pr
	}

	// A same-repo replacement (#416, merged) and a cross-repo one (me/other#50).
	repMerged := record("me/app", ForgePR{
		Number: 416, Title: "Merged fix", Author: "claude", HeadRef: "fix-v2", HeadSHA: "4164164aaaa", State: "merged",
		Body: "Generated with [Claude Code](https://claude.com/claude-code)",
	})
	repCrossMerged := record("me/other", ForgePR{
		Number: 50, Title: "Cross-repo merged replacement", Author: "claude", HeadRef: "cross-fix", HeadSHA: "4164164aaaa", State: "merged",
	})

	approve := func(p *PullRequest) {
		t.Helper()
		var id int64
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT id FROM outside_pr_text WHERE pr_id = ? AND state = 'held'`, p.ID).Scan(&id); err != nil {
			t.Fatalf("held text of #%d: %v", p.Number, err)
		}
		if err := be.s.ApproveOutsidePR(be.ctx, be.admin, id); err != nil {
			t.Fatalf("approve #%d: %v", p.Number, err)
		}
		if be.pr(p.Number).Outside {
			t.Fatalf("#%d still outside after approval", p.Number)
		}
	}

	// 1. Admin-configured forge agent account ("claude", user_id NULL) with empty pr.Agent
	// (mirrors Assistant/JobHunt#415 replaced by merged #416).
	prClaude := record("me/app", ForgePR{
		Number: 415, Title: "Obsolete duplicate", Author: "claude", HeadRef: "fix-v1", HeadSHA: "4154154aaaa", Body: "No trailer here.",
	})
	if prClaude.Agent != "" {
		t.Fatalf("expected empty pr.Agent for #415, got %q", prClaude.Agent)
	}
	res, err := be.s.SupersedePullRequest(be.ctx, be.agent, prClaude.ID, SupersedePRInput{
		By:   []SupersedeTarget{{Number: repMerged.Number}},
		Note: "duplicate of merged #416",
	})
	if err != nil {
		t.Fatalf("agent supersede on configured forge agent account PR #415 failed: %v", err)
	}
	if !res.Closed || !res.Commented || res.PR == nil || res.PR.SupersededAt == nil {
		t.Fatalf("unexpected result for #415: %+v", res)
	}
	if be.agent.Agent == "" {
		t.Fatal("test invariant: expected non-empty be.agent.Agent")
	}
	var auditActor, auditAction string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT action, agent FROM audit_log WHERE target_type = 'pr' AND target_id = ? AND action = 'pr.supersede' ORDER BY id DESC LIMIT 1`, prClaude.ID).Scan(&auditAction, &auditActor); err != nil {
		t.Fatalf("missing audit_log entry for #415 supersede: %v", err)
	}
	if auditActor != be.agent.Agent {
		t.Errorf("audit_log agent = %q, want %q", auditActor, be.agent.Agent)
	}
	// Agent still cannot clear superseded state after an agent-authorized supersede.
	if _, err := be.s.UnsupersedePullRequest(be.ctx, be.agent, prClaude.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("agent UnsupersedePullRequest after #415 supersede: got %v, want ErrForbidden", err)
	}

	// 2. Strictly trusted non-person bot logins ("renovate[bot]" and exact "dependabot",
	// approved from outside so agents can see them) with empty pr.Agent.
	for _, tc := range []struct {
		num   int
		login string
	}{
		{417, "renovate[bot]"},
		{431, "dependabot"},
	} {
		p := record("me/app", ForgePR{
			Number: tc.num, Title: "chore(deps): bump", Author: tc.login, HeadRef: "deps/bump", HeadSHA: "4174174aaaa",
		})
		if !p.Outside {
			t.Fatalf("expected %s PR #%d to start outside", tc.login, tc.num)
		}
		approve(p)
		if res, err := be.s.SupersedePullRequest(be.ctx, be.agent, p.ID, SupersedePRInput{
			By: []SupersedeTarget{{Number: repMerged.Number}}, KeepOpen: true,
		}); err != nil || res.PR == nil || res.PR.SupersededAt == nil {
			t.Fatalf("agent supersede on trusted bot login %q PR #%d failed: res=%+v err=%v", tc.login, tc.num, res, err)
		}
	}

	// 3. Forge token accounts:
	// 3a. Main token owned by a mapped person ("sam") with no bot token: DENIED.
	prMainTokPerson := record("me/app", ForgePR{
		Number: 418, Title: "Personal PR by token owner", Author: "sam", HeadRef: "sam-change", HeadSHA: "4184184aaaa",
	})
	if _, err := be.s.SupersedePullRequest(be.ctx, be.agent, prMainTokPerson.ID, SupersedePRInput{
		By: []SupersedeTarget{{Number: repMerged.Number}}, KeepOpen: true,
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("person-mapped main token PR should be forbidden: got %v", err)
	}
	// 3b. Dedicated botToken owned by non-person login ("waypoint-svc"): ALLOWED.
	if _, err := be.s.UpdateForge(be.ctx, be.admin, be.f.ID, ForgeInput{BotToken: str("bot-tok")}); err != nil {
		t.Fatal(err)
	}
	if be.f, err = be.s.forgeByID(be.ctx, be.f.ID); err != nil {
		t.Fatal(err)
	}
	// The decision is made again in the write: a pull request whose recorded
	// author changes after the first check (here while the bot token's login
	// is read) is refused.
	prRetold := record("me/app", ForgePR{
		Number: 454, Title: "Bot PR, author retold", Author: "waypoint-svc", HeadRef: "rescue-454", HeadSHA: "4544544aaaa",
	})
	be.s.botLogins.Delete(tokenLoginKey{be.f.ID, true})
	cf.onLogin = func() {
		cf.onLogin = nil
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET forge_author = 'sam', author = 'sam' WHERE id = ?`, prRetold.ID); err != nil {
			t.Error(err)
		}
	}
	if _, err := be.s.SupersedePullRequest(be.ctx, be.agent, prRetold.ID, SupersedePRInput{
		By: []SupersedeTarget{{Number: repMerged.Number}}, KeepOpen: true,
	}); !errors.Is(err, errAgentSupersedePerson) {
		t.Fatalf("author changed between the check and the write: got %v, want %v", err, errAgentSupersedePerson)
	}
	if cf.onLogin != nil {
		t.Fatal("test invariant: the bot token's login was not read")
	}
	prDedicatedBot := record("me/app", ForgePR{
		Number: 419, Title: "Automated rescue PR", Author: "waypoint-svc", HeadRef: "rescue-branch", HeadSHA: "4194194aaaa",
	})
	if _, err := be.s.SupersedePullRequest(be.ctx, be.agent, prDedicatedBot.ID, SupersedePRInput{
		By: []SupersedeTarget{{Number: repMerged.Number}}, KeepOpen: true,
	}); err != nil {
		t.Fatalf("agent supersede on dedicated bot token PR #419 failed: %v", err)
	}

	// 3c. Unlisted main-token service account ("claude-main", not in forge_people,
	// no separate botToken): DENIED, the main token may be a person's own.
	cf.mainLogin = "claude-main"
	if _, err := be.s.UpdateForge(be.ctx, be.admin, be.f.ID, ForgeInput{Token: str("tok-main-2"), BotToken: str("")}); err != nil {
		t.Fatal(err)
	}
	if be.f, err = be.s.forgeByID(be.ctx, be.f.ID); err != nil {
		t.Fatal(err)
	}
	prUnlistedMainTok := record("me/app", ForgePR{
		Number: 432, Title: "Unlisted main-token bot PR", Author: "claude-main", HeadRef: "fix-432", HeadSHA: "4324324aaaa",
	})
	if prUnlistedMainTok.Outside {
		t.Fatalf("expected unlisted main-token bot PR to be non-outside via prVoice.isBot")
	}
	if _, err := be.s.SupersedePullRequest(be.ctx, be.agent, prUnlistedMainTok.ID, SupersedePRInput{
		By: []SupersedeTarget{{Number: repMerged.Number}}, KeepOpen: true,
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unlisted main-token PR should be forbidden: got %v", err)
	}

	// 4. Waypoint's own record that it opened a pull request for an agent
	// holds whatever its login: here the main token's, which is sam's alone
	// (4085.2). A webhook-only one under that login stays sam's (3a).
	fpOpened := ForgePR{Number: 450, Title: "Opened by wp ship", Author: "sam", HeadRef: "t3/opened", HeadSHA: "4504504aaaa",
		BaseRef: "main", HeadRepo: "me/app", State: "open"}
	be.sg.setPR(be.f, "me/app", fpOpened, sampleDiff)
	if _, err := be.s.recordOpened(be.ctx, be.agent, be.p.ID, be.f, "me/app", &fpOpened, false, 0, false); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.SupersedePullRequest(be.ctx, be.agent, be.pr(450).ID, SupersedePRInput{
		By: []SupersedeTarget{{Repo: repCrossMerged.Repo, Number: repCrossMerged.Number}}, KeepOpen: true,
	}); err != nil {
		t.Fatalf("agent superseding a pull request Waypoint opened for it under a person_only login: %v", err)
	}
	var detail string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT detail FROM audit_log WHERE action = 'pr.supersede' AND target_id = ?`, be.pr(450).ID).Scan(&detail); err != nil ||
		!strings.Contains(detail, string(agentRuleOpened)) || !strings.Contains(detail, "forge author sam") {
		t.Fatalf("audit detail = %q (%v), want the rule and forge author", detail, err)
	}

	// An agent or bot account's pull request is replaced only by ones in its
	// own repo.
	prClaudeCross := record("me/app", ForgePR{
		Number: 443, Title: "Agent account PR", Author: "claude", HeadRef: "fix-443", HeadSHA: "4434434aaaa",
	})
	if _, err := be.s.SupersedePullRequest(be.ctx, be.agent, prClaudeCross.ID, SupersedePRInput{
		By: []SupersedeTarget{{Repo: repCrossMerged.Repo, Number: repCrossMerged.Number}}, KeepOpen: true,
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("agent account PR replaced from another repo: got %v, want ErrForbidden", err)
	}
	if _, err := be.s.SupersedePullRequest(be.ctx, be.agent, prClaudeCross.ID, SupersedePRInput{
		By: []SupersedeTarget{{Number: repMerged.Number}, {Repo: repCrossMerged.Repo, Number: repCrossMerged.Number}}, KeepOpen: true,
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("agent account PR replaced by one same-repo and one cross-repo PR: got %v, want ErrForbidden", err)
	}

	// A description under a login agents also write as names an agent's work;
	// an agent can't add that line to a person's pull request, and it doesn't
	// open a person_only one.
	trailer := "Generated with [Claude Code](https://claude.com/claude-code)"
	prSharedAgent := record("me/app", ForgePR{
		Number: 451, Title: "Agent's PR under the shared login", Author: "shared", HeadRef: "fix-451", HeadSHA: "4514514aaaa", Body: trailer,
	})
	if _, err := be.s.SupersedePullRequest(be.ctx, be.agent, prSharedAgent.ID, SupersedePRInput{
		By: []SupersedeTarget{{Repo: repCrossMerged.Repo, Number: repCrossMerged.Number}}, KeepOpen: true,
	}); err != nil {
		t.Fatalf("agent-attributed PR under a shared login: %v", err)
	}
	// One an agent's ship only found already open is not one Waypoint opened,
	// and the name that gave it is no attribution: it may be a person's.
	for _, tc := range []struct {
		num   int
		login string
	}{{455, "sam"}, {456, "shared"}} {
		fp := ForgePR{Number: tc.num, Title: "Found already open", Author: tc.login, HeadRef: fmt.Sprintf("found-%d", tc.num),
			HeadSHA: fmt.Sprintf("%d%daaaa", tc.num, tc.num), BaseRef: "main", HeadRepo: "me/app", State: "open"}
		be.sg.setPR(be.f, "me/app", fp, sampleDiff)
		if _, err := be.s.recordOpened(be.ctx, be.agent, be.p.ID, be.f, "me/app", &fp, true, 0, false); err != nil {
			t.Fatal(err)
		}
		if be.pr(tc.num).Agent == "" {
			t.Fatalf("test invariant: adopting #%d names its agent", tc.num)
		}
		if _, err := be.s.SupersedePullRequest(be.ctx, be.agent, be.pr(tc.num).ID, SupersedePRInput{
			By: []SupersedeTarget{{Number: repMerged.Number}}, KeepOpen: true,
		}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("agent superseding adopted #%d under %s: got %v, want ErrForbidden", tc.num, tc.login, err)
		}
	}

	prEdit := record("me/app", ForgePR{
		Number: 448, Title: "Person's PR", Author: "shared", HeadRef: "my-feature", HeadSHA: "4484484aaaa",
	})
	if err := be.s.EditPullRequest(be.ctx, be.agent, prEdit.ID, EditPRInput{Body: &trailer}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("agent added an agent attribution to a person's PR: got %v, want ErrForbidden", err)
	}
	prPersonTrailer := record("me/app", ForgePR{
		Number: 449, Title: "Person's PR with a trailer", Author: "sam", HeadRef: "sam-trailer", HeadSHA: "4494494aaaa", Body: trailer,
	})
	if prPersonTrailer.Agent == "" {
		t.Fatal("test invariant: expected the trailer to set pr.Agent")
	}

	// 5. Refusals, each for its own reason, with no side effects. The spoofed
	// and mirrored ones are under logins agents also write as, so only the
	// guard for them refuses them.
	prPersonOnlyWT := record("me/app", ForgePR{
		Number: 422, Title: "Human on worktree branch", Author: "sam", HeadRef: "worktree-wp-99", HeadSHA: repMerged.HeadSHA,
	})
	prHumanDashBot := record("me/app", ForgePR{
		Number: 423, Title: "Human with -bot username", Author: "someone-bot", HeadRef: "feature-x", HeadSHA: "4234234aaaa",
	})
	prSharedT3 := record("me/app", ForgePR{
		Number: 420, Title: "Shared login on a t3 branch, no agent line", Author: "shared", HeadRef: "t3/156990ed", HeadSHA: repMerged.HeadSHA,
	})
	prSharedHumanBranch := record("me/app", ForgePR{
		Number: 424, Title: "Shared account manual branch", Author: "shared", HeadRef: "fix-login", HeadSHA: repMerged.HeadSHA,
	})
	// A trusted bot's name mapped to a person is that person's login.
	prPersonDependabot := record("me/app", ForgePR{
		Number: 452, Title: "Person named like a bot", Author: "release-please", HeadRef: "rp", HeadSHA: "4524524aaaa",
	})
	// Mirror PRs (both with pr.Agent == "" and with pr.Agent != "" from a Claude Code trailer).
	prMirror := record("me/app", ForgePR{
		Number: 425, Title: "Mirrored GitHub PR", Author: "mirror", HeadRef: "t3/mirrored", HeadSHA: repMerged.HeadSHA,
		Body: "_Opened on GitHub by **sam** as #12._\n\nHuman work.",
	})
	prMirrorWithTrailer := record("me/app", ForgePR{
		Number: 436, Title: "Mirrored GitHub PR with trailer", Author: "mirror", HeadRef: "t3/mirrored-2", HeadSHA: repMerged.HeadSHA,
		Body: "_Opened on GitHub by **sam** as #14._\n\n" + trailer,
	})
	prMirrorPlain := record("me/app", ForgePR{
		Number: 430, Title: "Plain mirror account PR", Author: "mirror", HeadRef: "mirror-sync", HeadSHA: "4304304aaaa",
		Body: "Synced PR.",
	})
	// Spoofed effectiveAuthor body (both without and with pr.Agent trailer).
	// Under WP-2706, effectiveAuthor never unwraps non-mirror accounts at
	// ingestion; we assert that first, then simulate legacy diverged rows
	// (author != forge_author) to also keep the defense-in-depth foreign guard
	// in agentSupersedeRule under test.
	prSpoofBody := record("me/app", ForgePR{
		Number: 426, Title: "Spoofed effective author", Author: "shared", HeadRef: "spoof", HeadSHA: "4264264aaaa",
		Body: "_Opened on GitHub by **claude** as #13._\n\nSpoofed.",
	})
	prSpoofBodyWithTrailer := record("me/app", ForgePR{
		Number: 437, Title: "Spoofed effective author with trailer", Author: "shared", HeadRef: "spoof-2", HeadSHA: "4374374aaaa",
		Body: "_Opened on GitHub by **claude** as #15._\n\n" + trailer,
	})
	if prSpoofBody.Author != "shared" || prSpoofBodyWithTrailer.Author != "shared" {
		t.Fatalf("non-mirror shared login unwrapped mirror header: got %q and %q", prSpoofBody.Author, prSpoofBodyWithTrailer.Author)
	}
	for _, p := range []*PullRequest{prSpoofBody, prSpoofBodyWithTrailer} {
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET author = 'claude' WHERE id = ?`, p.ID); err != nil {
			t.Fatal(err)
		}
	}
	prSpoofBody = be.pr(426)
	prSpoofBodyWithTrailer = be.pr(437)
	// Fork PRs (both without and with pr.Agent trailer).
	prFork := record("me/app", ForgePR{
		Number: 427, Title: "Fork bot PR", Author: "renovate[bot]", HeadRef: "t3/forked", HeadRepo: "stranger/app", HeadSHA: repMerged.HeadSHA,
	})
	prForkWithTrailer := record("me/app", ForgePR{
		Number: 438, Title: "Fork PR with trailer", Author: "shared", HeadRef: "fork-agent", HeadRepo: "stranger/app", HeadSHA: "4384384aaaa",
		Body: trailer,
	})
	// Unknown headRepo ("", e.g. deleted fork) on an inferred agent-account PR.
	prUnknownHeadRepo := record("me/app", ForgePR{
		Number: 439, Title: "Deleted-fork PR", Author: "claude", HeadRef: "t3/deleted-fork", HeadSHA: repMerged.HeadSHA,
	})
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET head_repo = '' WHERE id = ?`, prUnknownHeadRepo.ID); err != nil {
		t.Fatal(err)
	}
	// Missing forge_author on an inferred PR (even if author is "claude").
	prEmptyForgeAuthor := record("me/app", ForgePR{
		Number: 440, Title: "Missing forge_author PR", Author: "claude", HeadRef: "fix-440", HeadSHA: "4404404aaaa",
	})
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET forge_author = '' WHERE id = ?`, prEmptyForgeAuthor.ID); err != nil {
		t.Fatal(err)
	}
	// Approved unlisted bot-lookalike logins (WP-947: evil-bot, renovate-x, a
	// bare "[bot]") and non-bot stranger.
	prEvilBot := record("me/app", ForgePR{
		Number: 441, Title: "Unlisted -bot stranger", Author: "evil-bot", HeadRef: "evil", HeadSHA: "4414414aaaa",
	})
	prRenovatePrefix := record("me/app", ForgePR{
		Number: 442, Title: "Unlisted renovate-x stranger", Author: "renovate-x", HeadRef: "evil-2", HeadSHA: "4424424aaaa",
	})
	prBareBot := record("me/app", ForgePR{
		Number: 453, Title: "Bare [bot] login", Author: "[bot]", HeadRef: "evil-3", HeadSHA: "4534534aaaa",
	})
	prStranger := record("me/app", ForgePR{
		Number: 428, Title: "Approved outside contributor PR", Author: "external-dev", HeadRef: "worktree-contrib", HeadSHA: repMerged.HeadSHA,
	})
	// An agent line doesn't make an unlisted login's approved text an agent's.
	prStrangerTrailer := record("me/app", ForgePR{
		Number: 457, Title: "Approved outside PR with a trailer", Author: "external-dev", HeadRef: "contrib-457", HeadSHA: "4574574aaaa", Body: trailer,
	})
	if prStrangerTrailer.Agent == "" {
		t.Fatal("test invariant: expected the trailer to set pr.Agent")
	}
	for _, p := range []*PullRequest{prMirror, prMirrorWithTrailer, prMirrorPlain, prSpoofBody, prSpoofBodyWithTrailer, prFork, prEvilBot, prRenovatePrefix, prBareBot, prStranger, prStrangerTrailer} {
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET outside = 0 WHERE id = ?`, p.ID); err != nil {
			t.Fatal(err)
		}
	}
	prHuman := record("me/app", ForgePR{
		Number: 429, Title: "Human PR", Author: "sam", HeadRef: "sam-part-2", HeadSHA: "4294294aaaa",
	})

	denied := []struct {
		name   string
		target *PullRequest
		want   error
	}{
		{"person_only worktree branch", prPersonOnlyWT, errAgentSupersedePerson},
		{"person_only -bot login", prHumanDashBot, errAgentSupersedePerson},
		{"person_only login with an agent trailer", prPersonTrailer, errAgentSupersedePerson},
		{"shared login t3 branch, no agent line", prSharedT3, errAgentSupersedeNotAgents},
		{"shared login normal branch", prSharedHumanBranch, errAgentSupersedeNotAgents},
		{"trusted bot name mapped to a person", prPersonDependabot, errAgentSupersedeNotAgents},
		{"mirror account PR", prMirror, errAgentSupersedeForeign},
		{"mirror account PR with agent trailer", prMirrorWithTrailer, errAgentSupersedeForeign},
		{"plain mirror account PR", prMirrorPlain, errAgentSupersedeForeign},
		{"spoofed effectiveAuthor body", prSpoofBody, errAgentSupersedeForeign},
		{"spoofed effectiveAuthor body with agent trailer", prSpoofBodyWithTrailer, errAgentSupersedeForeign},
		{"fork PR with bot/agent branch", prFork, errAgentSupersedeForeign},
		{"fork PR with agent trailer", prForkWithTrailer, errAgentSupersedeForeign},
		{"unknown empty headRepo on agent account", prUnknownHeadRepo, errAgentSupersedeNotAgents},
		{"empty forge_author on agent account", prEmptyForgeAuthor, errAgentSupersedeNotAgents},
		{"approved unlisted evil-bot (WP-947)", prEvilBot, errAgentSupersedeNotAgents},
		{"approved unlisted renovate-x (WP-947)", prRenovatePrefix, errAgentSupersedeNotAgents},
		{"approved bare [bot] login", prBareBot, errAgentSupersedeNotAgents},
		{"approved unlisted stranger PR", prStranger, errAgentSupersedeNotAgents},
		{"approved unlisted stranger PR with agent trailer", prStrangerTrailer, errAgentSupersedeNotAgents},
		{"person's PR", prHuman, errAgentSupersedePerson},
	}
	closedBefore := len(cf.closedNumbers())
	for _, tc := range denied {
		t.Run("deny/"+tc.name, func(t *testing.T) {
			if _, err := be.s.SupersedePullRequest(be.ctx, be.agent, tc.target.ID, SupersedePRInput{
				By: []SupersedeTarget{{Number: repMerged.Number}},
			}); !errors.Is(err, tc.want) {
				t.Fatalf("agent supersede on %s: got %v, want %v", tc.name, err, tc.want)
			}
			if cur := be.pr(tc.target.Number); cur.SupersededAt != nil {
				t.Fatalf("denied supersede mutated superseded_at on #%d", tc.target.Number)
			}
		})
	}
	if got := len(cf.closedNumbers()); got != closedBefore {
		t.Fatalf("denied supersedes called ClosePR: closed count grew from %d to %d", closedBefore, got)
	}

	// 6. Error precedence: categorically forbidden PR returns ErrForbidden BEFORE
	// validating empty/unknown --by.
	if _, err := be.s.SupersedePullRequest(be.ctx, be.agent, prHuman.ID, SupersedePRInput{}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("forbidden PR with empty By: got %v, want ErrForbidden", err)
	}
	if _, err := be.s.SupersedePullRequest(be.ctx, be.agent, prHuman.ID, SupersedePRInput{
		By: []SupersedeTarget{{Number: 99999}},
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("forbidden PR with unknown By: got %v, want ErrForbidden", err)
	}

	// 7. All WritesAsAgent actors (AgentEnv, Session, MCP, Permissions, Automation)
	// are held to the same supersede and unsupersede restrictions as named agents.
	envActor := *be.admin
	envActor.AgentEnv = "claude-code"
	sessActor := *be.admin
	sessActor.Session = be.agent.Session
	mcpActor := *be.admin
	mcpActor.MCP = true
	permActor := *be.admin
	permActor.Permissions = PermissionSet{PermPullsWrite: true}
	autoActor := *be.admin
	autoActor.Automation = &AutomationRef{ID: 1, Name: "auto"}
	for _, tc := range []struct {
		name  string
		actor *Actor
	}{
		{"AgentEnv", &envActor},
		{"Session", &sessActor},
		{"MCP", &mcpActor},
		{"Permissions", &permActor},
		{"Automation", &autoActor},
	} {
		t.Run("writesAsAgent/"+tc.name, func(t *testing.T) {
			if _, err := be.s.SupersedePullRequest(be.ctx, tc.actor, prHuman.ID, SupersedePRInput{
				By: []SupersedeTarget{{Number: repMerged.Number}}, KeepOpen: true,
			}); !errors.Is(err, ErrForbidden) {
				t.Fatalf("%s superseded human PR: got %v, want ErrForbidden", tc.name, err)
			}
			if _, err := be.s.UnsupersedePullRequest(be.ctx, tc.actor, prClaude.ID); !errors.Is(err, ErrForbidden) {
				t.Fatalf("%s cleared superseded PR: got %v, want ErrForbidden", tc.name, err)
			}
		})
	}

	// 8. Contrast: a person acting directly CAN still supersede human PRs and clear superseded state.
	if _, err := be.s.SupersedePullRequest(be.ctx, be.admin, prHuman.ID, SupersedePRInput{
		By: []SupersedeTarget{{Number: repMerged.Number}}, KeepOpen: true,
	}); err != nil {
		t.Fatalf("person supersede on human PR failed: %v", err)
	}
	if _, err := be.s.UnsupersedePullRequest(be.ctx, be.admin, prHuman.ID); err != nil {
		t.Fatalf("person UnsupersedePullRequest failed: %v", err)
	}
}

// sharedLogins lets agents write as the "claude" and "sam" logins, which the
// test forge lists as a person's alone: those are a person's to supersede.
func (be *bsEnv) sharedLogins() {
	be.t.Helper()
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE forge_people SET person_only = 0 WHERE login IN ('claude', 'sam')`); err != nil {
		be.t.Fatal(err)
	}
}

// A babysit's owner is told it stopped when the supersede comes from an
// automation or an agent's shell that isn't the babysitting session.
func TestSupersedeByAutomationTellsBabysitOwner(t *testing.T) {
	be := newBabysitEnv(t)
	be.sharedLogins()
	pr := be.open()
	if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	rep := ForgePR{Number: 10, Title: "Replacement", Author: "claude", HeadRef: "rep", HeadSHA: "1010101aaaa", BaseRef: "main", State: "open", HeadRepo: "me/app"}
	be.sg.setPR(be.f, "me/app", rep, sampleDiff)
	if _, err := be.s.recordPR(be.ctx, be.f, "me/app", &rep, false); err != nil {
		t.Fatal(err)
	}
	auto := *be.admin
	auto.Automation = &AutomationRef{ID: 1, Name: "auto"}
	if _, err := be.s.SupersedePullRequest(be.ctx, &auto, pr.ID, SupersedePRInput{By: []SupersedeTarget{{Number: 10}}, KeepOpen: true}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	var n int
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM notifications WHERE title || ' ' || body LIKE '%stopped babysitting%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("the babysit's owner was not told it stopped")
	}
}

// WP-2491, WP-2612: SupersedePullRequest must cancel queued/running bot_runs in
// the same transaction that sets superseded_at so concurrent skipStaleRuns
// sweeps (from recordPR or claimRun) cannot mark them 'skipped' first, causing
// CancelledRuns:0 and letting a skipped run satisfy reviewerReports after an
// unsupersede.
func TestSupersedePullRequestCancelsBotRunsAtomicallyAgainstSkipStaleRuns(t *testing.T) {
	be := newBabysitEnv(t)
	be.sharedLogins()
	be.runnerOnline()
	be.policy(MergePolicyInput{AutoMerge: ptr(true), ReviewWaitMinutes: ptr(0), QuietMinutes: ptr(0)})

	rule := be.onlyRule("Review bot", Rule{
		Trigger: Trigger{Event: "pr_updated"},
		PR:      &PRFilter{Paths: []string{"app/**"}},
		Actions: []Action{{Type: "review"}},
	})

	rep := ForgePR{Number: 200, Title: "Replacement", Author: "sam", HeadRef: "rep", HeadSHA: "2002002aaaa", BaseRef: "main", State: "open", HeadRepo: "me/app"}
	be.sg.setPR(be.f, "me/app", rep, sampleDiff)
	if _, err := be.s.recordPR(be.ctx, be.f, "me/app", &rep, false); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()

	for i := range 4 {
		num := 100 + i
		sha := fmt.Sprintf("%07daaaa", num)
		fp := ForgePR{
			Number: num, Title: fmt.Sprintf("PR %d", num), Author: "claude",
			HeadRef: fmt.Sprintf("feat-%d", num), HeadSHA: sha, BaseRef: "main", State: "open", HeadRepo: "me/app",
			Body: "Generated with [Claude Code](https://claude.com/claude-code)",
		}
		be.sg.setPR(be.f, "me/app", fp, sampleDiff)
		pr, err := be.s.recordPR(be.ctx, be.f, "me/app", &fp, false)
		if err != nil {
			t.Fatal(err)
		}
		be.settle()
		if _, err := be.s.db.W.ExecContext(be.ctx, `DELETE FROM bot_runs WHERE pr_id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{}); err != nil {
			t.Fatal(err)
		}
		now := be.s.nowMS()
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, ref, pr_id, pr_number, status, owner_id, purpose, request_key, created_at)
			VALUES (?, ?, ?, 'pr', ?, ?, ?, ?, ?, '', ?, ?)`,
			be.p.ID, be.f.ID, pr.Repo, pr.HeadSHA, pr.ID, pr.Number, AuditQueued, be.admin.User.ID, fmt.Sprintf("pr-audit:%d", num), now); err != nil {
			t.Fatal(err)
		}
		var runID int64
		if err := be.s.db.W.QueryRowContext(be.ctx, `INSERT INTO bot_runs(project_id, automation_id, pr_id, kind, status, head_sha, created_at)
			VALUES (?, ?, ?, 'review', 'queued', ?, ?) RETURNING id`,
			be.p.ID, rule.ID, pr.ID, pr.HeadSHA, now).Scan(&runID); err != nil {
			t.Fatal(err)
		}

		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					be.s.skipStaleRuns(be.ctx)
				}
			}
		}()

		res, err := be.s.SupersedePullRequest(be.ctx, be.agent, pr.ID, SupersedePRInput{
			By:       []SupersedeTarget{{Number: rep.Number}},
			KeepOpen: true,
		})
		close(stop)
		wg.Wait()
		if err != nil {
			t.Fatalf("iter %d: SupersedePullRequest: %v", i, err)
		}
		if res.CancelledRuns != 1 {
			t.Fatalf("iter %d: CancelledRuns = %d, want 1", i, res.CancelledRuns)
		}
		var status, summary string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, summary FROM bot_runs WHERE id = ?`, runID).Scan(&status, &summary); err != nil {
			t.Fatal(err)
		}
		if status != "cancelled" || !strings.HasPrefix(summary, supersededBotRunPrefix) {
			t.Fatalf("iter %d: bot_run = (%q, %q), want cancelled with %q prefix", i, status, summary, supersededBotRunPrefix)
		}
		if _, err := be.s.UnsupersedePullRequest(be.ctx, be.admin, pr.ID); err != nil {
			t.Fatalf("iter %d: UnsupersedePullRequest: %v", i, err)
		}
		cur := be.pr(num)
		pol, _, _ := be.s.repoMergePolicy(be.ctx, cur.ForgeID, cur.Repo)
		_, missing, err := be.s.reviewerReports(be.ctx, cur, pol, nil, time.Time{})
		if err != nil {
			t.Fatalf("iter %d: reviewerReports: %v", i, err)
		}
		if len(missing) == 0 {
			t.Fatalf("iter %d: supersede-cancelled review counted as satisfied after unsupersede", i)
		}
	}
}
