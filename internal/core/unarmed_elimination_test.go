package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// Helper: ensure box runner has claude CLI registered so JobAgent (pre-PR fixer)
// can enqueue onto it in loopEnv tests.
func ensureClaudeRunner(t *testing.T, e *loopEnv) {
	t.Helper()
	clis, _ := json.Marshal([]RunnerCLI{{Name: "claude"}})
	if _, err := e.s.db.W.Exec(`UPDATE runners SET clis = ?, last_seen_at = ? WHERE id = ?`, string(clis), e.s.nowMS(), e.box.ID); err != nil {
		t.Fatal(err)
	}
}

func finishPrePRFixJob(t *testing.T, e *loopEnv, jobID int64, state string, result any, errText string) {
	t.Helper()
	var raw json.RawMessage
	if result != nil {
		b, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		raw = b
	}
	if err := e.s.write(e.ctx, SystemActor(), func(t *tx) error {
		return t.finishRunnerJob(e.ctx, jobID, state, nil, raw, errText)
	}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
}

// Path 3.1: Pre-PR audit finds a defect, originating session ends with finding
// undecided -> advanceRound does NOT open an unarmed PR. Instead it dispatches
// a prePRFixSource JobAgent on the pushed branch -> fixer resolves finding and
// pushes -> mark check agrees -> PR opens ARMED.
func TestPath31UnsettledReviewDispatchesPrePRFixerAndShipsArmed(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	ensureClaudeRunner(t, e)
	round := e.review("Merge loses an update")
	e.exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.head_sha', ?) WHERE id = ?`, tipAudited, round)
	ra, _ := e.roundAuditRow(round)
	e.exec(`UPDATE code_audits SET to_sha = ? WHERE id = ?`, tipAudited, ra.id)
	e.doneRound(round)
	e.endSession()
	e.g.tips = map[string]string{"wp-1-first": tipAudited}
	e.g.heads = map[string]string{"wp-1-first": tipAudited}

	out, err := e.s.advanceRound(e.ctx, round)
	if err != nil {
		t.Fatalf("advanceRound: %v", err)
	}
	if out.Do != doFix {
		t.Fatalf("advanceRound decision = %+v, want doFix (%d)", out, doFix)
	}
	if len(e.g.created) != 0 {
		t.Fatalf("unsettled review opened %d PRs, want 0 (must dispatch fixer instead of unarmed fallback PR)", len(e.g.created))
	}

	bp := roundBeforePR(e.ctx, e.s.db.R, round)
	if bp == nil || bp.FixJobID == 0 || bp.FixAttempts != 1 {
		t.Fatalf("before_pr after dispatch = %+v, want FixJobID!=0 FixAttempts=1", bp)
	}
	var jobKind, jobSource, jobInput string
	if err := e.s.db.R.QueryRow(`SELECT kind, source, input FROM runner_jobs WHERE id = ?`, bp.FixJobID).Scan(&jobKind, &jobSource, &jobInput); err != nil {
		t.Fatalf("query fixer job: %v", err)
	}
	if jobKind != JobAgent || jobSource != prePRFixSource {
		t.Fatalf("fixer job kind=%q source=%q, want %q / %q", jobKind, jobSource, JobAgent, prePRFixSource)
	}
	var aj AgentJob
	if err := json.Unmarshal([]byte(jobInput), &aj); err != nil {
		t.Fatalf("unmarshal AgentJob: %v", err)
	}
	if aj.Branch != "wp-1-first" || !aj.Push || !strings.Contains(aj.Prompt, "Merge loses an update") {
		t.Fatalf("AgentJob = %+v, want pushed branch wp-1-first with finding in prompt", aj)
	}

	// While fixer job is queued/running, decideRound waits and does NOT open a PR.
	in, err := e.s.roundInOf(e.ctx, round)
	if err != nil {
		t.Fatal(err)
	}
	if !in.FixJobActive {
		t.Fatalf("FixJobActive = false while job #%d is queued", bp.FixJobID)
	}
	if waitOut := decideRound(in); waitOut.Do != doWait {
		t.Fatalf("decideRound while fixer active = %+v, want doWait", waitOut)
	}

	// Fixer marks finding fixed and pushes tipPushed.
	e.mark(round, "fixed")
	e.g.tips["wp-1-first"] = tipPushed
	e.g.heads["wp-1-first"] = tipPushed
	finishPrePRFixJob(t, e, bp.FixJobID, "done", map[string]any{
		"pushed":  true,
		"commit":  tipPushed,
		"commits": []string{tipPushed},
	}, "")

	// prePRFixJobFinished should have recorded ShippedHeadSHA and queued a mark check.
	bpAfter := roundBeforePR(e.ctx, e.s.db.R, round)
	if bpAfter == nil || bpAfter.FixJobID != 0 || !sameSHA(bpAfter.ShippedHeadSHA, tipPushed) {
		t.Fatalf("before_pr after fixer finish = %+v, want FixJobID=0 ShippedHeadSHA=%s", bpAfter, tipPushed)
	}
	cid, err := e.s.latestRoundCheckID(e.ctx, e.s.db.R, round)
	if err != nil || cid == 0 {
		t.Fatalf("expected mark check after fixer pushed fix; cid=%d err=%v", cid, err)
	}

	// Mark check finishes cleanly on tipPushed -> continueAfterCheck -> advanceRound -> PR opens ARMED!
	checkClaim := e.poll(e.admin, e.box, RunnerPoll{})
	if checkClaim.Job == nil {
		t.Fatal("expected runner job for mark check after fixer pushed fix")
	}
	e.finishAuditAtSHA(checkClaim.Job, tipPushed, "low")
	e.s.Wait()
	if len(e.g.created) != 1 {
		t.Fatalf("opened %d PRs after fixer+check settled, want 1", len(e.g.created))
	}
	var armedAt *int64
	if err := e.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&armedAt); err != nil {
		t.Fatal(err)
	}
	if armedAt == nil {
		t.Fatal("PR opened after pre-PR fixer settled was NOT armed; want armed_at != NULL")
	}
}

// Path 3.1: Bounded pre-PR fixer fails twice (prePRFixMaxAttempts=2) -> ZERO
// PRs opened, branch stays pushed, round stops cleanly, and one deduplicated
// human request (auto:review-held:<round>) is filed.
func TestPath31BoundedPrePRFixExhaustionEscalatesWithRequestNoPR(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	ensureClaudeRunner(t, e)
	round := e.review("Merge loses an update")
	e.doneRound(round)
	e.endSession()

	// Attempt 1 dispatched.
	out, err := e.s.advanceRound(e.ctx, round)
	if err != nil || out.Do != doFix {
		t.Fatalf("attempt 1 advanceRound = (%+v, %v), want doFix", out, err)
	}
	bp1 := roundBeforePR(e.ctx, e.s.db.R, round)
	if bp1.FixAttempts != 1 || bp1.FixJobID == 0 {
		t.Fatalf("attempt 1 before_pr = %+v", bp1)
	}
	if len(e.g.created) != 0 {
		t.Fatalf("attempt 1 opened %d PRs, want 0", len(e.g.created))
	}

	// Attempt 1 fails without resolving finding -> automatically dispatches attempt 2 on escalateModel.
	finishPrePRFixJob(t, e, bp1.FixJobID, "failed", map[string]any{"pushed": false}, "tests failed")
	bp2 := roundBeforePR(e.ctx, e.s.db.R, round)
	if bp2.FixAttempts != 2 || bp2.FixJobID == 0 || bp2.FixModel != escalateModel {
		t.Fatalf("attempt 2 before_pr = %+v, want FixAttempts=2 FixJobID!=0 FixModel=%q", bp2, escalateModel)
	}
	if len(e.g.created) != 0 {
		t.Fatalf("attempt 2 opened %d PRs, want 0", len(e.g.created))
	}

	// Attempt 2 fails -> escalates cleanly with NO PR opened and a deduplicated human request.
	finishPrePRFixJob(t, e, bp2.FixJobID, "failed", map[string]any{"pushed": false}, "still failing")
	if len(e.g.created) != 0 {
		t.Fatalf("after bounded fixer exhaustion opened %d PRs, want 0", len(e.g.created))
	}
	bp3 := roundBeforePR(e.ctx, e.s.db.R, round)
	if bp3 == nil || bp3.ShipStop == "" {
		t.Fatalf("expected bp.ShipStop set after escalation, got %+v", bp3)
	}
	toolKey := fmt.Sprintf("%s%d", prePRRequestKey, round)
	var reqCount int
	var reqKind string
	if err := e.s.db.R.QueryRow(`SELECT count(*), coalesce(min(kind), '') FROM requests WHERE tool_use_id = ?`, toolKey).Scan(&reqCount, &reqKind); err != nil {
		t.Fatal(err)
	}
	if reqCount != 1 || reqKind != RequestAction {
		t.Fatalf("escalation request count=%d kind=%q (tool_use_id=%q), want 1 %q", reqCount, reqKind, toolKey, RequestAction)
	}

	// Calling escalateUnsettledRound again is idempotent (no duplicate request).
	if err := e.s.escalateUnsettledRound(e.ctx, round, nil, "retry"); err != nil {
		t.Fatal(err)
	}
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE tool_use_id = ?`, toolKey).Scan(&reqCount); err != nil {
		t.Fatal(err)
	}
	if reqCount != 1 {
		t.Fatalf("duplicate escalation requests created: count=%d, want 1", reqCount)
	}
}

// Path 3.1: Pre-PR review fails / times out with no audit findings -> ZERO PRs
// opened, deduplicated human wp request filed, held run released so autopilot moves on.
func TestPath31TimeoutOrNoReportNeverOpensUnarmedPR(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	if res, err := e.ship(e.task.Key, ShipAuto); err != nil || res.Held == "" {
		t.Fatalf("ship = %+v, %v", res, err)
	}
	e.stopWith("Pushed; review comes first.")
	round := e.step().reviewID.Int64
	e.s.setRoundNow(e.ctx, round, []string{RoundPending}, RoundFailed, "runner timed out before audit reported")

	out, err := e.s.advanceRound(e.ctx, round)
	if err != nil {
		t.Fatalf("advanceRound: %v", err)
	}
	if out.Do != doEscalate {
		t.Fatalf("advanceRound = %+v, want doEscalate (%d)", out, doEscalate)
	}
	if len(e.g.created) != 0 {
		t.Fatalf("failed pre-PR review opened %d PRs, want 0", len(e.g.created))
	}
	bp := roundBeforePR(e.ctx, e.s.db.R, round)
	if bp == nil || bp.ShipStop == "" {
		t.Fatalf("expected bp.ShipStop set, got %+v", bp)
	}
	var reqCount int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE tool_use_id = ?`, fmt.Sprintf("%s%d", prePRRequestKey, round)).Scan(&reqCount); err != nil {
		t.Fatal(err)
	}
	if reqCount != 1 {
		t.Fatalf("escalation request count = %d, want 1", reqCount)
	}
	var openRuns int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM agent_runs WHERE issue_id = ? AND ended_at IS NULL`, e.task.ID).Scan(&openRuns); err != nil {
		t.Fatal(err)
	}
	if openRuns != 0 {
		t.Fatalf("held run still open (%d) after escalation; autopilot must be able to move on", openRuns)
	}
}

// Path 3.1: Cleanly finished RoundDone (0 undecided findings, check agreed/absent)
// whose originating session ended before ship -> advanceRound opens PR REVIEWED & ARMED.
func TestPath31CleanRoundDoneAfterSessionEndedStillShipsArmed(t *testing.T) {
	e, round := tipRound(t)
	e.g.tips = map[string]string{"wp-1-first": tipAudited}
	e.g.heads = map[string]string{"wp-1-first": tipAudited}
	e.doneRound(round)
	e.endSession()
	e.exec(`UPDATE agent_runs SET ended_at = ? WHERE issue_id = ? AND ended_at IS NULL`, e.s.nowMS(), e.task.ID)

	out, err := e.s.advanceRound(e.ctx, round)
	if err != nil {
		t.Fatalf("advanceRound: %v", err)
	}
	if out.Do != doShip {
		t.Fatalf("clean ended RoundDone decision = %+v, want doShip (%d)", out, doShip)
	}
	e.s.Wait()
	if len(e.g.created) != 1 {
		t.Fatalf("opened %d PRs, want 1", len(e.g.created))
	}
	var armedAt *int64
	if err := e.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&armedAt); err != nil {
		t.Fatal(err)
	}
	if armedAt == nil {
		t.Fatal("clean RoundDone after session ended was NOT armed; want armed_at != NULL")
	}
}

// headMoveRaceForge wraps shipForge so we can control BranchHead on sequential
// calls and inject HeadRepo on CreatePR.
type headMoveRaceForge struct {
	*shipForge
	mu             sync.Mutex
	branchHeadSeq  []string
	branchHeadCall int
	setHeadRepo    bool
}

func (f *headMoveRaceForge) BranchHead(ctx context.Context, fg *Forge, repo, branch string) (string, error) {
	f.mu.Lock()
	idx := f.branchHeadCall
	f.branchHeadCall++
	var seqTip string
	if idx < len(f.branchHeadSeq) {
		seqTip = f.branchHeadSeq[idx]
	}
	f.mu.Unlock()
	if seqTip != "" {
		return seqTip, nil
	}
	return f.shipForge.BranchHead(ctx, fg, repo, branch)
}

func (f *headMoveRaceForge) CreatePR(ctx context.Context, fg *Forge, repo string, in NewPR) (*ForgePR, error) {
	fp, err := f.shipForge.CreatePR(ctx, fg, repo, in)
	if err == nil && fp != nil && f.setHeadRepo && fp.HeadRepo == "" {
		fp.HeadRepo = repo
	}
	return fp, err
}

// Path 3.4: Push arrives AFTER shipAuthorize's branchMovedSinceReview check and
// BEFORE CreatePR -> OpenPullRequest's expectedHeadSHA check aborts CreatePR
// (0 PRs created!) and schedules a successor pre-PR review round on tipPushed.
func TestPath34MovedHeadBeforeCreatePROpensZeroPRsAndSchedulesSuccessor(t *testing.T) {
	e, round := tipRound(t)
	e.g.tips = map[string]string{"wp-1-first": tipAudited}
	rf := &headMoveRaceForge{
		shipForge:     e.g,
		branchHeadSeq: []string{tipAudited, tipPushed},
	}
	e.s.Forges = rf

	e.tick(time.Second)
	e.s.Wait()

	if len(e.g.created) != 0 {
		t.Fatalf("CreatePR was called %d times despite branch moving right before CreatePR, want 0", len(e.g.created))
	}
	if r := e.round(round); r.state != RoundInterrupted || e.roundReason(round) != roundRestarted {
		t.Fatalf("round %d = %s (%s), want interrupted (%s)", round, r.state, e.roundReason(round), roundRestarted)
	}
	var nextID int64
	var nextBP string
	if err := e.s.db.R.QueryRow(`SELECT id, before_pr FROM work_log WHERE kind = 'review' AND issue_id = ? AND id > ? ORDER BY id DESC LIMIT 1`, e.task.ID, round).Scan(&nextID, &nextBP); err != nil {
		t.Fatalf("expected successor review round after head move before CreatePR: %v", err)
	}
	if !strings.Contains(nextBP, tipPushed) {
		t.Fatalf("successor round #%d before_pr = %s, want head_sha %s", nextID, nextBP, tipPushed)
	}
}

// Path 3.4: Push lands DURING CreatePR WITH HeadRepo populated and AutoMerge=true
// -> recordOpened refuses autoArm (arm_declined=1, armed_at=NULL), shipOpen
// disarms, AND startOverAfterMove still links a successor review round on tipPushed.
func TestPath34PostCreatePRRaceDisarmsWithHeadRepoAndSchedulesSuccessor(t *testing.T) {
	e, round := tipRound(t)
	// Turn Merge automatically on for the repo so autoArm WOULD arm if not guarded!
	if _, err := e.s.db.W.Exec(`UPDATE project_repos SET auto_merge = 1`); err != nil {
		t.Fatal(err)
	}
	e.g.tips = map[string]string{"wp-1-first": tipAudited}
	e.g.heads = map[string]string{"wp-1-first": tipPushed}
	rf := &headMoveRaceForge{
		shipForge:   e.g,
		setHeadRepo: true,
	}
	e.s.Forges = rf

	e.tick(time.Second)
	e.s.Wait()

	if len(e.g.created) != 1 {
		t.Fatalf("created = %d, want 1 (post-CreatePR race)", len(e.g.created))
	}
	var armedAt *int64
	var armDeclined int
	var headRepo string
	if err := e.s.db.R.QueryRow(`SELECT armed_at, arm_declined, head_repo FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&armedAt, &armDeclined, &headRepo); err != nil {
		t.Fatal(err)
	}
	if headRepo == "" {
		t.Fatal("test fixture bug: expected HeadRepo populated on CreatePR")
	}
	if armedAt != nil || armDeclined != 1 {
		t.Fatalf("raced PR armed_at=%v arm_declined=%d, want armed_at=nil arm_declined=1", armedAt, armDeclined)
	}
	if r := e.round(round); r.state != RoundInterrupted || e.roundReason(round) != roundRestarted {
		t.Fatalf("round %d = %s (%s), want interrupted (%s)", round, r.state, e.roundReason(round), roundRestarted)
	}
	var nextID int64
	var nextBP string
	if err := e.s.db.R.QueryRow(`SELECT id, before_pr FROM work_log WHERE kind = 'review' AND issue_id = ? AND id > ? ORDER BY id DESC LIMIT 1`, e.task.ID, round).Scan(&nextID, &nextBP); err != nil {
		t.Fatalf("expected successor review round after post-CreatePR race: %v", err)
	}
	if !strings.Contains(nextBP, tipPushed) {
		t.Fatalf("successor round #%d before_pr = %s, want head_sha %s", nextID, nextBP, tipPushed)
	}
}

// Path 3.5: Explicit wp ship --skip-review WHY opens and arms normally, even
// when a prior round on the branch recorded quota_unreviewed.
func TestPath35SkipReviewOpensAndArmsPR(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	// Seed a prior round on the branch with quota_unreviewed set.
	if res, err := e.ship(e.task.Key, ShipAuto); err != nil || res.Held == "" {
		t.Fatalf("initial ship = %+v, %v", res, err)
	}
	var r1 int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, e.task.ID).Scan(&r1); err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE work_log SET state = 'skipped', before_pr = json_set(before_pr, '$.quota_unreviewed', 'usage limit held the review') WHERE id = ?`, r1)

	res, err := e.s.OpenPullRequest(e.ctx, e.ag, OpenPRInput{
		Project: e.p.Key, Head: "wp-1-first", Title: "Trivial typo fix",
		Issue: e.task.Key, For: e.task.Key, Review: ShipSkip, Reason: "trivial typo fix",
	})
	if err != nil {
		t.Fatalf("OpenPullRequest(--skip-review): %v", err)
	}
	if res.Pull == nil {
		t.Fatalf("expected PR opened, got %+v", res)
	}
	if res.UnarmedReason != "" {
		t.Fatalf("explicit --skip-review returned UnarmedReason = %q, want empty", res.UnarmedReason)
	}
	var armDeclined int
	if err := e.s.db.R.QueryRow(`SELECT arm_declined FROM pull_requests WHERE id = ?`, res.Pull.ID).Scan(&armDeclined); err != nil {
		t.Fatal(err)
	}
	if armDeclined != 0 {
		t.Fatalf("explicit --skip-review set arm_declined = %d, want 0", armDeclined)
	}
	mr, err := e.s.MergePR(e.ctx, e.ag, res.Pull.ID, MergeInput{WhenReady: true})
	if err != nil {
		t.Fatalf("MergePR(WhenReady: true): %v", err)
	}
	if mr.ByHand {
		t.Fatalf("MergePR refused to arm: %+v", mr)
	}
	var armedAt *int64
	if err := e.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, res.Pull.ID).Scan(&armedAt); err != nil {
		t.Fatal(err)
	}
	if armedAt == nil {
		t.Fatal("PR opened with --skip-review was not armed after MergePR(WhenReady: true)")
	}
}

// Path 3.5: Cross-task branch ships join active pre-PR review instead of
// bypassing it or refusing, and shared multi-task PRs stay armed and babysat.
func TestPath35CrossTaskBranchJoinsActiveReviewAndArmsSharedPR(t *testing.T) {
	t.Run("second task joins active pre-PR review round and opens one armed shared PR", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		taskB := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Sibling task on shared branch", Agent: "claude"})
		sharedBranch := "t3/shared"

		// Task A starts a pre-PR review round on t3/shared.
		resA, err := e.s.OpenPullRequest(e.ctx, e.ag, OpenPRInput{
			Project: e.p.Key, Head: sharedBranch, Title: "Shared work",
			Issue: e.task.Key, For: e.task.Key, Review: ShipAuto, HeadSHA: tipAudited,
		})
		if err != nil || resA.Held == "" {
			t.Fatalf("task A ship = %+v, %v", resA, err)
		}
		e.stopWith("Pushed; review comes first.")
		roundA := e.step().reviewID.Int64

		// Task B ships on the SAME branch (even from an actor without an agent session!)
		// Must NOT bypass Task A's review and must NOT refuse: joins Task A's round!
		resB, err := e.s.OpenPullRequest(e.ctx, e.admin, OpenPRInput{
			Project: e.p.Key, Head: sharedBranch, Title: "Task B work",
			Issue: taskB.Key, For: taskB.Key, Review: ShipAuto,
		})
		if err != nil {
			t.Fatalf("task B ship failed: %v", err)
		}
		if resB.Held == "" || resB.Pull != nil {
			t.Fatalf("task B ship bypassed active review on shared branch: %+v", resB)
		}
		if resB.HeldNeedsAgent {
			t.Fatalf("task B join hold should be idle (HeldNeedsAgent=false), got true")
		}
		bp := roundBeforePR(e.ctx, e.s.db.R, roundA)
		if bp == nil || !strings.Contains(strings.Join(bp.Also, ","), taskB.Key) {
			t.Fatalf("expected %s joined onto round #%d before_pr.Also, got %+v", taskB.Key, roundA, bp)
		}
		if len(e.g.created) != 0 {
			t.Fatalf("expected 0 PRs while shared branch review is active, got %d", len(e.g.created))
		}

		// Finish Task A's pre-PR review cleanly -> ONE shared PR opens linked to both A & B, ARMED and BABYSAT!
		e.tick(61 * time.Second)
		e.endAudit(e.box, "done")
		ra, _ := e.roundAuditRow(roundA)
		e.exec(`UPDATE code_audits SET to_sha = ? WHERE id = ?`, tipAudited, ra.id)
		e.g.tips = map[string]string{sharedBranch: tipAudited}
		e.g.heads = map[string]string{sharedBranch: tipAudited}
		e.tick(time.Second)
		e.s.Wait()

		if len(e.g.created) != 1 {
			t.Fatalf("expected 1 shared PR after review settled, got %d", len(e.g.created))
		}
		var prID int64
		var armedAt *int64
		if err := e.s.db.R.QueryRow(`SELECT id, armed_at FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&prID, &armedAt); err != nil {
			t.Fatal(err)
		}
		if armedAt == nil {
			t.Fatal("shared PR was NOT armed")
		}
		var babysits int
		if err := e.s.db.R.QueryRow(`SELECT count(*) FROM babysits WHERE pr_id = ? AND ended_at IS NULL`, prID).Scan(&babysits); err != nil {
			t.Fatal(err)
		}
		if babysits != 1 {
			t.Fatalf("shared PR active babysits = %d, want 1", babysits)
		}
		for _, k := range []string{e.task.Key, taskB.Key} {
			iss, err := e.s.GetIssue(e.ctx, e.admin, k)
			if err != nil {
				t.Fatalf("GetIssue(%s): %v", k, err)
			}
			if iss.Status.Name != "In Review" || len(iss.Links) != 1 {
				t.Fatalf("%s status=%q links=%d, want In Review with 1 link", k, iss.Status.Name, len(iss.Links))
			}
		}
	})

	t.Run("shipping task B onto an already-open shared PR links B and keeps PR armed", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		taskB := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Follow-up on open PR", Agent: "claude"})
		sharedBranch := "t3/shared-open"

		// Open an already-existing agent-opened PR linked to Task A (unarmed initially).
		resA, err := e.s.OpenPullRequest(e.ctx, e.ag, OpenPRInput{
			Project: e.p.Key, Head: sharedBranch, Title: "Task A PR",
			Issue: e.task.Key, For: e.task.Key, Review: ShipSkip, Reason: "seed open PR",
		})
		if err != nil || resA.Pull == nil {
			t.Fatalf("seed PR for Task A = %+v, %v", resA, err)
		}
		// Now create a reviewed round for Task B on the same branch and ship via shipRound.
		if _, err := e.s.AgentTake(e.ctx, e.ag, taskB.Key, ""); err != nil {
			t.Fatal(err)
		}
		var runB int64
		if err := e.s.db.R.QueryRow(`SELECT id FROM agent_runs WHERE issue_id = ? AND ended_at IS NULL ORDER BY id DESC LIMIT 1`, taskB.ID).Scan(&runB); err != nil {
			t.Fatal(err)
		}
		bpRaw, _ := json.Marshal(beforePR{
			Project: e.p.Key, Repo: "acme/app", Branch: sharedBranch, Base: "main",
			Title: "Task B PR", HeadSHA: resA.Pull.HeadSHA,
		})
		res, err := e.s.db.W.Exec(`INSERT INTO work_log(kind, project_id, issue_id, session_id, run_id, state, before_pr, created_at, updated_at) VALUES ('review', ?, ?, ?, ?, 'done', ?, ?, ?)`,
			e.p.ID, taskB.ID, e.ag.Session, runB, string(bpRaw), e.s.nowMS(), e.s.nowMS())
		if err != nil {
			t.Fatal(err)
		}
		roundB, _ := res.LastInsertId()
		e.g.tips = map[string]string{sharedBranch: resA.Pull.HeadSHA}
		if err := e.s.shipRound(e.ctx, shipRoundIn{round: roundB}); err != nil {
			t.Fatalf("shipRound for Task B on shared open PR: %v", err)
		}
		e.s.Wait()
		var armedAt *int64
		if err := e.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, resA.Pull.ID).Scan(&armedAt); err != nil {
			t.Fatal(err)
		}
		if armedAt == nil {
			t.Fatal("shared open PR was left unarmed after Task B shipped onto it")
		}
		issB, err := e.s.GetIssue(e.ctx, e.admin, taskB.Key)
		if err != nil {
			t.Fatal(err)
		}
		if issB.Status.Name != "In Review" || len(issB.Links) != 1 {
			t.Fatalf("task B status=%q links=%d, want In Review with 1 link", issB.Status.Name, len(issB.Links))
		}
	})
}

// Path 3.6: RescueStrandedBranches opens ready (or managed draft on draft-first
// repos), runs afterPRRecorded (review gate), arms when AutoMerge=true, enrolls
// babysitting, and respects AutoMerge=false.
func TestPath36RescueStrandedBranchesReviewsAndArmsInsteadOfDeadDraft(t *testing.T) {
	setup := func(t *testing.T, branch string, autoMerge, draftFirst bool) (*shipEnv, *strandedForge) {
		t.Helper()
		se := newShipEnv(t, "forgejo")
		se.policy(MergePolicyInput{AutoMerge: ptrOf(autoMerge), ReviewWaitMinutes: ptrOf(0), QuietMinutes: ptrOf(0)})
		// Register an online runner for admin so ensureArmedBabysit attaches cleanly.
		if _, err := se.s.RegisterRunner(se.ctx, se.admin, RunnerRegistration{
			Name:     "box",
			CLIs:     []RunnerCLI{{Name: "claude"}},
			Features: []string{FeatureAudit},
		}); err != nil {
			t.Fatal(err)
		}
		sf := &strandedForge{
			shipForge: se.sg,
			branches:  []ForgeBranch{{Name: branch, SHA: "deadbeef1234", Protected: false}},
			ahead:     map[string]int{"deadbeef1234": 3},
		}
		sf.afterCreate = func(pr ForgePR) error {
			pr.HeadRepo = "me/app"
			se.sg.setPR(se.f, "me/app", pr, sampleDiff)
			return nil
		}
		if draftFirst {
			// A workflow file with pull_request types: [edited] makes draftFirstRepo return true on Forgejo.
			sf.files = map[string]string{
				".forgejo/workflows/ci.yml": "on:\n  pull_request:\n    types: [opened, synchronize, edited]\n",
			}
		}
		se.s.Forges = sf
		parentAt := se.s.nowMS() - int64(2*time.Hour/time.Millisecond)
		childAt := se.s.nowMS() - int64(time.Hour/time.Millisecond)
		se.prHook("opened", ForgePR{Number: 10, Title: "Parent", Author: "sam", HeadRef: branch, HeadSHA: "1111aaaa", BaseRef: "main", State: "open"})
		se.prHook("opened", ForgePR{Number: 11, Title: "Child", Author: "sam", HeadRef: "child", HeadSHA: "2222bbbb", BaseRef: branch, State: "open"})
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', merged_at = ?, updated_at = ?, opened_at = ? WHERE number = 10`, parentAt, parentAt, parentAt-1000); err != nil {
			t.Fatal(err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', merged_at = ?, updated_at = ?, opened_at = ? WHERE number = 11`, childAt, childAt, parentAt-500); err != nil {
			t.Fatal(err)
		}
		return se, sf
	}

	t.Run("non-draft-first repo with AutoMerge opens ready, arms, and enrolls babysit", func(t *testing.T) {
		se, sf := setup(t, "feat-ready-rescue", true, false)
		se.s.RescueStrandedBranches(se.ctx)
		se.s.Wait()
		if len(sf.created) != 1 {
			t.Fatalf("created = %d, want 1", len(sf.created))
		}
		if sf.created[0].Draft {
			t.Fatalf("non-draft-first rescue PR opened as dead Draft=true, want Draft=false")
		}
		var prID int64
		var state, armedAgent string
		var armedAt *int64
		var wipAuto bool
		if err := se.s.db.R.QueryRow(`SELECT id, state, armed_at, armed_agent, wip_auto FROM pull_requests WHERE head_ref = 'feat-ready-rescue' AND state IN ('open', 'draft') ORDER BY id DESC LIMIT 1`).Scan(&prID, &state, &armedAt, &armedAgent, &wipAuto); err != nil {
			t.Fatal(err)
		}
		if state != "open" || wipAuto || armedAt == nil || armedAgent != mergeSettingAgent {
			t.Fatalf("rescue PR state=%q wipAuto=%v armedAt=%v armedAgent=%q, want open, wipAuto=false, armed by %q", state, wipAuto, armedAt, armedAgent, mergeSettingAgent)
		}
		var babysits int
		if err := se.s.db.R.QueryRow(`SELECT count(*) FROM babysits WHERE pr_id = ? AND ended_at IS NULL`, prID).Scan(&babysits); err != nil {
			t.Fatal(err)
		}
		if babysits != 1 {
			t.Fatalf("rescue PR active babysits = %d, want 1", babysits)
		}
	})

	t.Run("Forgejo draft-first repo with AutoMerge opens managed wip_auto draft, arms, and enrolls babysit", func(t *testing.T) {
		se, sf := setup(t, "feat-managed-rescue", true, true)
		se.s.RescueStrandedBranches(se.ctx)
		se.s.Wait()
		if len(sf.created) != 1 {
			t.Fatalf("created = %d, want 1", len(sf.created))
		}
		if !sf.created[0].Draft {
			t.Fatalf("draft-first rescue PR Draft=false, want managed Draft=true")
		}
		var prID int64
		var state, armedAgent string
		var armedAt *int64
		var wipAuto bool
		if err := se.s.db.R.QueryRow(`SELECT id, state, armed_at, armed_agent, wip_auto FROM pull_requests WHERE head_ref = 'feat-managed-rescue' AND state IN ('open', 'draft') ORDER BY id DESC LIMIT 1`).Scan(&prID, &state, &armedAt, &armedAgent, &wipAuto); err != nil {
			t.Fatal(err)
		}
		if state != "draft" || !wipAuto || armedAt == nil || armedAgent != mergeSettingAgent {
			t.Fatalf("managed draft rescue PR state=%q wipAuto=%v armedAt=%v armedAgent=%q, want draft, wipAuto=true, armed by %q", state, wipAuto, armedAt, armedAgent, mergeSettingAgent)
		}
		var babysits int
		if err := se.s.db.R.QueryRow(`SELECT count(*) FROM babysits WHERE pr_id = ? AND ended_at IS NULL`, prID).Scan(&babysits); err != nil {
			t.Fatal(err)
		}
		if babysits != 1 {
			t.Fatalf("managed draft rescue PR active babysits = %d, want 1", babysits)
		}
	})

	t.Run("AutoMerge=false respects repo merge policy and leaves rescue PR unarmed", func(t *testing.T) {
		se, sf := setup(t, "feat-noauto-rescue", false, false)
		se.s.RescueStrandedBranches(se.ctx)
		se.s.Wait()
		if len(sf.created) != 1 {
			t.Fatalf("created = %d, want 1", len(sf.created))
		}
		if sf.created[0].Draft {
			t.Fatalf("non-draft-first rescue PR Draft=true, want false")
		}
		var armedAt *int64
		if err := se.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE head_ref = 'feat-noauto-rescue' AND state IN ('open', 'draft') ORDER BY id DESC LIMIT 1`).Scan(&armedAt); err != nil {
			t.Fatal(err)
		}
		if armedAt != nil {
			t.Fatalf("rescue PR was armed despite AutoMerge=false: armed_at=%d", *armedAt)
		}
	})
}

// Finding #1 regression: shipAuthorize refuses (stopShip) to adopt/arm a
// human-opened PR (agent == "" authored by someone else) or an outside PR on
// the same branch linked to another task, while adopting an agent-opened
// sibling PR in the same project.
func TestPath35ShipAuthorizeOwnershipAndAuthority(t *testing.T) {
	seedDoneRoundForTask := func(t *testing.T, e *loopEnv, task *IssueDetail, branch, sha string) int64 {
		t.Helper()
		if _, err := e.s.AgentTake(e.ctx, e.ag, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		var runID int64
		if err := e.s.db.R.QueryRow(`SELECT id FROM agent_runs WHERE issue_id = ? AND ended_at IS NULL ORDER BY id DESC LIMIT 1`, task.ID).Scan(&runID); err != nil {
			t.Fatal(err)
		}
		bpRaw, _ := json.Marshal(beforePR{
			Project: e.p.Key, Repo: "acme/app", Branch: branch, Base: "main",
			Title: task.Title, HeadSHA: sha,
		})
		res, err := e.s.db.W.Exec(`INSERT INTO work_log(kind, project_id, issue_id, session_id, run_id, state, before_pr, created_at, updated_at) VALUES ('review', ?, ?, ?, ?, 'done', ?, ?, ?)`,
			e.p.ID, task.ID, e.ag.Session, runID, string(bpRaw), e.s.nowMS(), e.s.nowMS())
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}

	t.Run("refuses to adopt or arm a human-opened PR linked to another task", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		taskB := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Sibling task B", Agent: "claude"})
		branch := "t3/human-pr-branch"
		e.g.createAuthor = "alice"

		// Human opens PR linked to Task A (agent == "", forge_author == "alice" != admin).
		resA, err := e.s.OpenPullRequest(e.ctx, e.admin, OpenPRInput{
			Project: e.p.Key, Head: branch, Title: "Alice hand-opened PR",
			Issue: e.task.Key, For: e.task.Key, Review: ShipSkip, Reason: "human PR",
		})
		if err != nil || resA.Pull == nil {
			t.Fatalf("seed human PR = %+v, %v", resA, err)
		}
		var agent string
		if err := e.s.db.R.QueryRow(`SELECT agent FROM pull_requests WHERE id = ?`, resA.Pull.ID).Scan(&agent); err != nil {
			t.Fatal(err)
		}
		if agent != "" {
			t.Fatalf("fixture bug: expected human PR agent='', got %q", agent)
		}

		roundB := seedDoneRoundForTask(t, e, taskB, branch, resA.Pull.HeadSHA)
		e.g.tips = map[string]string{branch: resA.Pull.HeadSHA}
		if err := e.s.shipRound(e.ctx, shipRoundIn{round: roundB}); err != nil {
			t.Fatalf("shipRound: %v", err)
		}
		bp := roundBeforePR(e.ctx, e.s.db.R, roundB)
		if bp == nil || !strings.Contains(bp.ShipStop, "so Waypoint didn't arm or babysit it or take it over") {
			t.Fatalf("expected stopShip refusal on human PR, got before_pr = %+v", bp)
		}
		var armedAt *int64
		if err := e.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, resA.Pull.ID).Scan(&armedAt); err != nil {
			t.Fatal(err)
		}
		if armedAt != nil {
			t.Fatalf("human-opened PR was wrongly armed: armed_at=%d", *armedAt)
		}
		issB, err := e.s.GetIssue(e.ctx, e.admin, taskB.Key)
		if err != nil {
			t.Fatal(err)
		}
		if len(issB.Links) != 0 {
			t.Fatalf("task B was wrongly linked onto human PR: %+v", issB.Links)
		}
	})

	t.Run("adopts and arms an agent-opened sibling PR in the same project", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		taskB := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Sibling task B", Agent: "claude"})
		branch := "t3/agent-pr-branch"

		resA, err := e.s.OpenPullRequest(e.ctx, e.ag, OpenPRInput{
			Project: e.p.Key, Head: branch, Title: "Agent PR",
			Issue: e.task.Key, For: e.task.Key, Review: ShipSkip, Reason: "agent PR",
		})
		if err != nil || resA.Pull == nil {
			t.Fatalf("seed agent PR = %+v, %v", resA, err)
		}
		roundB := seedDoneRoundForTask(t, e, taskB, branch, resA.Pull.HeadSHA)
		e.g.tips = map[string]string{branch: resA.Pull.HeadSHA}
		if err := e.s.shipRound(e.ctx, shipRoundIn{round: roundB}); err != nil {
			t.Fatalf("shipRound: %v", err)
		}
		var armedAt *int64
		if err := e.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, resA.Pull.ID).Scan(&armedAt); err != nil {
			t.Fatal(err)
		}
		if armedAt == nil {
			t.Fatal("agent-opened sibling PR was NOT armed")
		}
		issB, err := e.s.GetIssue(e.ctx, e.admin, taskB.Key)
		if err != nil {
			t.Fatal(err)
		}
		if issB.Status.Name != "In Review" || len(issB.Links) != 1 {
			t.Fatalf("task B status=%q links=%d, want In Review with 1 link", issB.Status.Name, len(issB.Links))
		}
	})

	t.Run("refuses to adopt an outside PR even if agent column is set", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		taskB := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Sibling task B", Agent: "claude"})
		branch := "t3/outside-pr-branch"

		resA, err := e.s.OpenPullRequest(e.ctx, e.ag, OpenPRInput{
			Project: e.p.Key, Head: branch, Title: "Outside PR",
			Issue: e.task.Key, For: e.task.Key, Review: ShipSkip, Reason: "outside PR",
		})
		if err != nil || resA.Pull == nil {
			t.Fatalf("seed PR = %+v, %v", resA, err)
		}
		e.exec(`UPDATE pull_requests SET outside = 1 WHERE id = ?`, resA.Pull.ID)

		roundB := seedDoneRoundForTask(t, e, taskB, branch, resA.Pull.HeadSHA)
		e.g.tips = map[string]string{branch: resA.Pull.HeadSHA}
		if err := e.s.shipRound(e.ctx, shipRoundIn{round: roundB}); err != nil {
			t.Fatalf("shipRound: %v", err)
		}
		bp := roundBeforePR(e.ctx, e.s.db.R, roundB)
		if bp == nil || !strings.Contains(bp.ShipStop, "so Waypoint didn't arm or babysit it or take it over") {
			t.Fatalf("expected stopShip refusal on outside PR, got before_pr = %+v", bp)
		}
	})
}

// Finding #2 regression: project scoping, Also key authorization validation in
// reviewFirst, and TOCTOU ShipDone return value in joinBranchReviewRound.
func TestPath35CrossTaskJoinAuthProjectAndTOCTOU(t *testing.T) {
	t.Run("branchActiveReviewRound does not join another project's round on the same repo and branch", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		projB, err := e.s.CreateProject(e.ctx, e.admin, ProjectInput{Key: ptrOf("OTH"), Name: ptrOf("Other Project")})
		if err != nil {
			t.Fatal(err)
		}
		var forgeID int64
		if err := e.s.db.R.QueryRow(`SELECT forge_id FROM project_repos WHERE project_id = ? LIMIT 1`, e.p.ID).Scan(&forgeID); err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.AddProjectRepo(e.ctx, e.admin, projB.Key, forgeID, "acme/app", false); err != nil {
			t.Fatal(err)
		}
		taskOther := e.issue(e.admin, IssueInput{Project: projB.Key, Title: "Other project task"})
		branch := "t3/same-repo-branch"

		// Active round in e.p (WP).
		resA, err := e.s.OpenPullRequest(e.ctx, e.ag, OpenPRInput{
			Project: e.p.Key, Head: branch, Title: "WP work",
			Issue: e.task.Key, For: e.task.Key, Review: ShipAuto, HeadSHA: tipAudited,
		})
		if err != nil || resA.Held == "" {
			t.Fatalf("WP ship = %+v, %v", resA, err)
		}

		// Same project finds it; different project (OTH) must NOT find/join it.
		ridSame, _, err := e.s.branchActiveReviewRound(e.ctx, e.admin, e.p.Key, "acme/app", branch, 0)
		if err != nil || ridSame == 0 {
			t.Fatalf("same project branchActiveReviewRound = (%d, %v), want non-zero", ridSame, err)
		}
		ridOther, _, err := e.s.branchActiveReviewRound(e.ctx, e.admin, projB.Key, "acme/app", branch, taskOther.ID)
		if err != nil {
			t.Fatalf("other project branchActiveReviewRound err: %v", err)
		}
		if ridOther != 0 {
			t.Fatalf("other project wrongly saw active round #%d from %s", ridOther, e.p.Key)
		}
	})

	t.Run("reviewFirst rejects unauthorized or nonexistent Also keys before joining", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		// Create a second non-admin user who is editor of e.p ONLY, and a private project they have no access to.
		bob, err := e.s.CreateUser(e.ctx, e.admin, CreateUserInput{Username: "bob", Email: "bob@example.com", Password: "password1234"})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.s.SetMember(e.ctx, e.admin, e.p.Key, "bob", "editor"); err != nil {
			t.Fatal(err)
		}
		secretProj, err := e.s.CreateProject(e.ctx, e.admin, ProjectInput{Key: ptrOf("SEC"), Name: ptrOf("Secret")})
		if err != nil {
			t.Fatal(err)
		}
		secretTask := e.issue(e.admin, IssueInput{Project: secretProj.Key, Title: "Secret task"})
		taskB := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Bob task"})
		branch := "t3/also-auth"

		resA, err := e.s.OpenPullRequest(e.ctx, e.ag, OpenPRInput{
			Project: e.p.Key, Head: branch, Title: "Primary work",
			Issue: e.task.Key, For: e.task.Key, Review: ShipAuto, HeadSHA: tipAudited,
		})
		if err != nil || resA.Held == "" {
			t.Fatalf("primary ship = %+v, %v", resA, err)
		}
		var roundA int64
		if err := e.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, e.task.ID).Scan(&roundA); err != nil {
			t.Fatal(err)
		}

		bobActor := &Actor{User: bob}
		_, _, _, err = e.s.reviewFirst(e.ctx, bobActor, e.p, OpenPRInput{
			Project: e.p.Key, Head: branch, Issue: taskB.Key, For: taskB.Key,
			Also: []string{secretTask.Key}, Review: ShipAuto, facts: &shipFacts{},
		}, "acme/app", branch, "main", 0)
		if err == nil {
			t.Fatalf("expected error when unauthorized key %s passed in Also, got nil", secretTask.Key)
		}
		bp := roundBeforePR(e.ctx, e.s.db.R, roundA)
		if bp != nil && strings.Contains(strings.Join(bp.Also, ","), secretTask.Key) {
			t.Fatalf("unauthorized key %s was smuggled into before_pr.Also: %+v", secretTask.Key, bp.Also)
		}
	})

	t.Run("joinBranchReviewRound returns joined=false when round already transitioned to ShipDone", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		taskB := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Late joiner"})
		branch := "t3/toctou-join"

		resA, err := e.s.OpenPullRequest(e.ctx, e.ag, OpenPRInput{
			Project: e.p.Key, Head: branch, Title: "Primary work",
			Issue: e.task.Key, For: e.task.Key, Review: ShipAuto, HeadSHA: tipAudited,
		})
		if err != nil || resA.Held == "" {
			t.Fatalf("primary ship = %+v, %v", resA, err)
		}
		var roundA int64
		if err := e.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, e.task.ID).Scan(&roundA); err != nil {
			t.Fatal(err)
		}

		// Simulate shipRound marking ShipDone right before joinBranchReviewRound acquires shipLocks.
		e.exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.ship_done', json('true')) WHERE id = ?`, roundA)

		joined, err := e.s.joinBranchReviewRound(e.ctx, e.admin, roundA, []string{taskB.Key}, false)
		if err != nil {
			t.Fatalf("joinBranchReviewRound err: %v", err)
		}
		if joined {
			t.Fatalf("joinBranchReviewRound returned joined=true after ShipDone was set; want false")
		}
		bp := roundBeforePR(e.ctx, e.s.db.R, roundA)
		if bp != nil && strings.Contains(strings.Join(bp.Also, ","), taskB.Key) {
			t.Fatalf("task %s was written to ShipDone round: %+v", taskB.Key, bp.Also)
		}
	})
}

// Finding #3 regression: dispatchPrePRFixer gathers open findings from older
// done check audits (not only latestRoundCheckID), and escalates cleanly if
// decideRound still returns doFix with zero dispatchable findings.
func TestPath31PrePRFixerOlderCheckAndNoopEscalation(t *testing.T) {
	t.Run("gathers open finding from an older done check audit", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		ensureClaudeRunner(t, e)
		round := e.review("Initial finding")
		e.mark(round, "rejected")
		e.doneRound(round)
		e.endSession()

		now := e.s.nowMS()
		var forgeID int64
		if err := e.s.db.R.QueryRow(`SELECT forge_id FROM project_repos WHERE project_id = ? LIMIT 1`, e.p.ID).Scan(&forgeID); err != nil {
			t.Fatal(err)
		}
		// Insert an older done check audit with an open finding, and a newer done check audit with 0 findings.
		olderKey := fmt.Sprintf(checkAuditKey+":old", round)
		newerKey := fmt.Sprintf(checkAuditKey+":new", round)
		resOld, err := e.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, status, owner_id, request_key, created_at, settled_at) VALUES (?, ?, 'acme/app', 'branch', 'wp-1-first', ?, 'done', ?, ?, ?, ?)`,
			e.p.ID, forgeID, tipAudited, e.admin.User.ID, olderKey, now-2000, now-1500)
		if err != nil {
			t.Fatal(err)
		}
		oldCheckID, _ := resOld.LastInsertId()
		if _, err := e.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, severity, path, line, title, problem, state) VALUES (?, 1, 'high', 'foo.go', 42, 'Older check disagreement', 'Rejection does not match code', 'open')`,
			oldCheckID); err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, status, owner_id, request_key, created_at, settled_at) VALUES (?, ?, 'acme/app', 'branch', 'wp-1-first', ?, 'done', ?, ?, ?, ?)`,
			e.p.ID, forgeID, tipAudited, e.admin.User.ID, newerKey, now-1000, now-500); err != nil {
			t.Fatal(err)
		}

		out, err := e.s.advanceRound(e.ctx, round)
		if err != nil {
			t.Fatalf("advanceRound: %v", err)
		}
		if out.Do != doFix {
			t.Fatalf("advanceRound = %+v, want doFix", out)
		}
		bp := roundBeforePR(e.ctx, e.s.db.R, round)
		if bp == nil || bp.FixJobID == 0 || bp.FixAttempts != 1 {
			t.Fatalf("expected pre-PR fixer dispatched for older check finding, got before_pr = %+v", bp)
		}
		var jobInput string
		if err := e.s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE id = ?`, bp.FixJobID).Scan(&jobInput); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(jobInput, "Older check disagreement") {
			t.Fatalf("fixer prompt missing older check finding: %s", jobInput)
		}
	})

	t.Run("escalates cleanly instead of looping no-op when doFix has nothing dispatchable", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		ensureClaudeRunner(t, e)
		round := e.review("Initial finding")
		e.mark(round, "rejected")
		e.doneRound(round)
		e.endSession()

		now := e.s.nowMS()
		var forgeID int64
		if err := e.s.db.R.QueryRow(`SELECT forge_id FROM project_repos WHERE project_id = ? LIMIT 1`, e.p.ID).Scan(&forgeID); err != nil {
			t.Fatal(err)
		}
		// An older failed check audit with a finding marked fixed after a newer done
		// check audit causes roundCheckState/fixedAfterCheck to report checkResolvedFixed
		// (so decideRound -> doFix), while doneChecks has zero dispatchable findings ->
		// triggers the no-op escalation guard instead of looping forever.
		oldFailedKey := fmt.Sprintf(checkAuditKey+":failed", round)
		resFail, err := e.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, status, owner_id, request_key, created_at, settled_at) VALUES (?, ?, 'acme/app', 'branch', 'wp-1-first', ?, 'failed', ?, ?, ?, ?)`,
			e.p.ID, forgeID, tipAudited, e.admin.User.ID, oldFailedKey, now-3000, now-2500)
		if err != nil {
			t.Fatal(err)
		}
		failChkID, _ := resFail.LastInsertId()
		chkKey := fmt.Sprintf(checkAuditKey, round)
		if _, err := e.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, status, owner_id, request_key, created_at, settled_at) VALUES (?, ?, 'acme/app', 'branch', 'wp-1-first', ?, 'done', ?, ?, ?, ?)`,
			e.p.ID, forgeID, tipAudited, e.admin.User.ID, chkKey, now-1000, now-500); err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, severity, path, line, title, problem, state, decided_at) VALUES (?, 1, 'high', 'bar.go', 10, 'Post-check fixed finding in failed check', 'Fixed after check', 'fixed', ?)`,
			failChkID, now-200); err != nil {
			t.Fatal(err)
		}

		out, err := e.s.advanceRound(e.ctx, round)
		if err != nil {
			t.Fatalf("advanceRound: %v", err)
		}
		if out.Do != doFix {
			t.Fatalf("advanceRound = %+v, want doFix", out)
		}
		bp := roundBeforePR(e.ctx, e.s.db.R, round)
		if bp == nil || !strings.Contains(bp.ShipStop, "no actionable audit findings found to dispatch") {
			t.Fatalf("expected escalation ShipStop on no-op doFix, got before_pr = %+v", bp)
		}
		if len(e.g.created) != 0 {
			t.Fatalf("no-op doFix escalation opened %d PRs, want 0", len(e.g.created))
		}
	})
}

// Finding #4 regression: on a pre-existing PR, shipOpen's head-mismatch branch
// preserves an explicit human arm placed at/after headAt while disarming a
// stale pre-push human arm.
func TestPath34ShipOpenHeadMismatchPreservesPostPushHumanArm(t *testing.T) {
	runCase := func(t *testing.T, armedAfterHead bool) {
		e, round := tipRound(t)
		branch := "wp-1-first"
		// Open a pre-existing PR on the branch at tipPushed linked to e.task.
		e.g.heads = map[string]string{branch: tipPushed}
		resOpen, err := e.s.OpenPullRequest(e.ctx, e.ag, OpenPRInput{
			Project: e.p.Key, Head: branch, Title: "Existing PR",
			Issue: e.task.Key, For: e.task.Key, Review: ShipSkip, Reason: "pre-existing PR",
		})
		if err != nil || resOpen.Pull == nil {
			t.Fatalf("seed existing PR = %+v, %v", resOpen, err)
		}
		prID := resOpen.Pull.ID
		headAtMS := e.s.nowMS()
		armedAtMS := headAtMS - 5000
		if armedAfterHead {
			armedAtMS = headAtMS + 5000
		}
		// Mark explicit human arm (armed_agent='', armed_label=0) relative to head_at.
		e.exec(`UPDATE pull_requests SET head_sha = ?, head_at = ?, armed_at = ?, armed_agent = '', armed_label = 0, arm_declined = 0 WHERE id = ?`,
			tipPushed, headAtMS, armedAtMS, prID)

		// BranchHead returns tipAudited so shipAuthorize passes branchMovedSinceReview,
		// while existing PR in DB is at tipPushed -> triggers shipOpen's head-mismatch branch!
		e.g.tips = map[string]string{branch: tipAudited}
		if err := e.s.shipRound(e.ctx, shipRoundIn{round: round}); err != nil {
			t.Fatalf("shipRound: %v", err)
		}
		var armedAt *int64
		var armDeclined int
		if err := e.s.db.R.QueryRow(`SELECT armed_at, arm_declined FROM pull_requests WHERE id = ?`, prID).Scan(&armedAt, &armDeclined); err != nil {
			t.Fatal(err)
		}
		if armedAfterHead {
			if armedAt == nil {
				t.Fatal("explicit human arm placed AFTER headAt was wrongly disarmed")
			}
		} else {
			if armedAt != nil || armDeclined != 1 {
				t.Fatalf("stale human arm placed BEFORE headAt was not disarmed: armed_at=%v arm_declined=%d", armedAt, armDeclined)
			}
		}
	}

	t.Run("preserves human arm placed after headAt", func(t *testing.T) {
		runCase(t, true)
	})
	t.Run("disarms stale human arm placed before headAt", func(t *testing.T) {
		runCase(t, false)
	})
}

// Finding #6 regression: direct OpenPullRequest on a branch with
// unchecked_post_check still carries audits onto the PR and sets arm_declined=1.
func TestWP2120DirectOpenPullRequestUncheckedPostCheckCarriesAuditsAndDeclinesArm(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	round := e.review("Unchecked post-fix defect")
	e.doneRound(round)
	e.exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.unchecked_post_check', json('true')) WHERE id = ?`, round)
	ra, _ := e.roundAuditRow(round)

	res, err := e.s.OpenPullRequest(e.ctx, e.admin, OpenPRInput{
		Project: e.p.Key, Head: "wp-1-first", Title: "Direct open with unchecked post-check",
		Issue: e.task.Key, For: e.task.Key, Review: ShipSkip, Reason: "direct open check",
	})
	if err != nil {
		t.Fatalf("OpenPullRequest: %v", err)
	}
	if res.Pull == nil {
		t.Fatalf("expected PR opened, got %+v", res)
	}
	if res.UnarmedReason == "" {
		t.Fatalf("expected non-empty UnarmedReason for unchecked_post_check, got empty")
	}
	var carriedPR int64
	if err := e.s.db.R.QueryRow(`SELECT coalesce(pr_id, 0) FROM code_audits WHERE id = ?`, ra.id).Scan(&carriedPR); err != nil {
		t.Fatal(err)
	}
	if carriedPR != res.Pull.ID {
		t.Fatalf("round audit #%d pr_id = %d, want %d (carried to PR)", ra.id, carriedPR, res.Pull.ID)
	}
	var armDeclined int
	if err := e.s.db.R.QueryRow(`SELECT arm_declined FROM pull_requests WHERE id = ?`, res.Pull.ID).Scan(&armDeclined); err != nil {
		t.Fatal(err)
	}
	if armDeclined != 1 {
		t.Fatalf("arm_declined = %d, want 1", armDeclined)
	}
}

// Finding #9 regression: OpenPullRequest with expectedHeadSHA fails closed
// (returns error, creates 0 PRs) when BranchHead returns an error.
func TestPath34ExpectedHeadSHABranchHeadErrorFailsClosed(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	e.g.tipErr = fmt.Errorf("forge 502 bad gateway")

	res, err := e.s.OpenPullRequest(e.ctx, e.ag, OpenPRInput{
		Project: e.p.Key, Head: "wp-1-first", Title: "Should fail closed",
		Issue: e.task.Key, For: e.task.Key, Review: ShipSkip, Reason: "test fail closed",
		expectedHeadSHA: tipAudited,
	})
	if err == nil {
		t.Fatalf("OpenPullRequest succeeded (%+v) despite BranchHead error; want fail-closed error", res)
	}
	if !strings.Contains(err.Error(), "tip before opening pull request") {
		t.Fatalf("unexpected error = %v, want tip before opening pull request error", err)
	}
	if len(e.g.created) != 0 {
		t.Fatalf("CreatePR called %d times despite BranchHead error, want 0", len(e.g.created))
	}
}

// Finding #7 regression: shipRead preserves in.ended = !live when allowEnded is
// true, so a live session whose run ended still receives its shipped message.
func TestPath31CleanRoundDoneLiveSessionRunEndedStillNotifiesSession(t *testing.T) {
	e, round := tipRound(t)
	e.g.tips = map[string]string{"wp-1-first": tipAudited}
	e.g.heads = map[string]string{"wp-1-first": tipAudited}
	e.doneRound(round)
	// End the run while keeping the session live (ended_at IS NULL).
	e.exec(`UPDATE agent_runs SET ended_at = ? WHERE issue_id = ? AND ended_at IS NULL`, e.s.nowMS(), e.task.ID)

	if err := e.s.shipRound(e.ctx, shipRoundIn{round: round, allowEnded: true}); err != nil {
		t.Fatalf("shipRound(allowEnded: true): %v", err)
	}
	var queued int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND step_key = ?`,
		e.ag.Session, fmt.Sprintf("shipped:%d", round)).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if queued != 1 {
		t.Fatalf("shipped session message count = %d, want 1 for live session with ended run", queued)
	}
}

// emptyHeadCreateForge wraps strandedForge to simulate a forge CreatePR response
// that omits HeadSHA so RescueStrandedBranches must populate fp.HeadSHA = tip.
type emptyHeadCreateForge struct {
	*strandedForge
}

func (f *emptyHeadCreateForge) CreatePR(ctx context.Context, fg *Forge, repo string, in NewPR) (*ForgePR, error) {
	fp, err := f.strandedForge.CreatePR(ctx, fg, repo, in)
	if err == nil && fp != nil {
		fp.HeadSHA = ""
	}
	return fp, err
}

// Audit #4654.2: When AuditPRs is on, RescueStrandedBranches must populate
// fp.HeadSHA = tip if empty, synchronously queue a PR audit BEFORE arming so
// readiness holds "waiting for audit", and fail closed (leave UNARMED) when
// AuditPRs is on yet no audit can be queued and the head is not already audited.
func TestPath36RescueAuditPRsQueuesAuditBeforeArmAndFailsClosedWithoutAudit(t *testing.T) {
	setup := func(t *testing.T, branch, createAuthor string, withAuditRunner, emptyHead bool) (*shipEnv, *strandedForge) {
		t.Helper()
		se := newShipEnv(t, "forgejo")
		se.policy(MergePolicyInput{AutoMerge: ptrOf(true), ReviewWaitMinutes: ptrOf(0), QuietMinutes: ptrOf(0)})
		p, err := se.s.GetProject(se.ctx, se.admin, se.p.Key)
		if err != nil {
			t.Fatal(err)
		}
		st := p.Settings
		st.AuditPRs = true
		if _, err := se.s.UpdateProject(se.ctx, se.admin, se.p.Key, ProjectInput{Settings: &st}); err != nil {
			t.Fatal(err)
		}
		if withAuditRunner {
			if _, err := se.s.RegisterRunner(se.ctx, se.admin, RunnerRegistration{
				Name:     "auditbox",
				CLIs:     []RunnerCLI{{Name: "claude"}, {Name: "cursor"}},
				Features: []string{FeatureConfine, FeatureAudit},
			}); err != nil {
				t.Fatal(err)
			}
		}
		se.sg.createAuthor = createAuthor
		sf := &strandedForge{
			shipForge: se.sg,
			branches:  []ForgeBranch{{Name: branch, SHA: "deadbeef1234", Protected: false}},
			ahead:     map[string]int{"deadbeef1234": 2},
		}
		sf.afterCreate = func(pr ForgePR) error {
			pr.HeadRepo = "me/app"
			pr.HeadSHA = "deadbeef1234"
			se.sg.setPR(se.f, "me/app", pr, sampleDiff)
			return nil
		}
		if emptyHead {
			se.s.Forges = &emptyHeadCreateForge{strandedForge: sf}
		} else {
			se.s.Forges = sf
		}
		parentAt := se.s.nowMS() - int64(2*time.Hour/time.Millisecond)
		childAt := se.s.nowMS() - int64(time.Hour/time.Millisecond)
		se.prHook("opened", ForgePR{Number: 10, Title: "Parent", Author: "sam", HeadRef: branch, HeadSHA: "1111aaaa", BaseRef: "main", State: "open"})
		se.prHook("opened", ForgePR{Number: 11, Title: "Child", Author: "sam", HeadRef: "child", HeadSHA: "2222bbbb", BaseRef: branch, State: "open"})
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', merged_at = ?, updated_at = ?, opened_at = ? WHERE number = 10`, parentAt, parentAt, parentAt-1000); err != nil {
			t.Fatal(err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', merged_at = ?, updated_at = ?, opened_at = ? WHERE number = 11`, childAt, childAt, parentAt-500); err != nil {
			t.Fatal(err)
		}
		return se, sf
	}

	t.Run("synchronously queues PR audit on tip before arming and holds readiness", func(t *testing.T) {
		// CreatePR returns empty HeadSHA; RescueStrandedBranches must fill fp.HeadSHA = tip,
		// synchronously queue a PR audit BEFORE arming, and readiness must hold "waiting for audit".
		se, sf := setup(t, "feat-audit-rescue", "robin", true, true)
		se.s.RescueStrandedBranches(se.ctx)
		// Check synchronously BEFORE se.s.Wait() that the code_audits row already exists!
		if len(sf.created) != 1 {
			t.Fatalf("created = %d, want 1", len(sf.created))
		}
		var prID int64
		var headSHA string
		var armedAt *int64
		if err := se.s.db.R.QueryRow(`SELECT id, head_sha, armed_at FROM pull_requests WHERE head_ref = 'feat-audit-rescue' AND state IN ('open', 'draft') ORDER BY id DESC LIMIT 1`).Scan(&prID, &headSHA, &armedAt); err != nil {
			t.Fatal(err)
		}
		if !sameSHA(headSHA, "deadbeef1234") {
			t.Fatalf("recorded rescue PR head_sha = %q, want deadbeef1234 (fallback to tip)", headSHA)
		}
		var auditID int64
		var auditRef, auditStatus string
		if err := se.s.db.R.QueryRow(`SELECT id, ref, status FROM code_audits WHERE pr_id = ? ORDER BY id DESC LIMIT 1`, prID).Scan(&auditID, &auditRef, &auditStatus); err != nil {
			t.Fatalf("expected PR audit row synchronously persisted before arming: %v", err)
		}
		if !sameSHA(auditRef, "deadbeef1234") || (auditStatus != AuditQueued && auditStatus != AuditRunning) {
			t.Fatalf("PR audit #%d = (ref=%q, status=%q), want (deadbeef1234, queued|running)", auditID, auditRef, auditStatus)
		}
		if armedAt == nil {
			t.Fatal("rescue PR with queued PR audit was not armed")
		}
		pr, err := se.s.prByID(se.ctx, se.s.db.R, prID)
		if err != nil {
			t.Fatal(err)
		}
		rd, err := se.s.readiness(se.ctx, pr)
		if err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(rd.Reasons, "; ")
		if !strings.Contains(joined, "waiting for audit") {
			t.Fatalf("readiness reasons = %q, want 'waiting for audit' hold", joined)
		}
		se.s.Wait()
	})

	t.Run("fails closed and stays unarmed when AuditPRs is on and no audit can be queued", func(t *testing.T) {
		// Author "wp-bot" has no mapped project member (babysitOwnerErr == 0) and no audit runner.
		se, sf := setup(t, "feat-no-audit-owner", "wp-bot", false, false)
		se.s.RescueStrandedBranches(se.ctx)
		se.s.Wait()
		if len(sf.created) != 1 {
			t.Fatalf("created = %d, want 1", len(sf.created))
		}
		var prID int64
		var armedAt *int64
		if err := se.s.db.R.QueryRow(`SELECT id, armed_at FROM pull_requests WHERE head_ref = 'feat-no-audit-owner' AND state IN ('open', 'draft') ORDER BY id DESC LIMIT 1`).Scan(&prID, &armedAt); err != nil {
			t.Fatal(err)
		}
		if armedAt != nil {
			t.Fatalf("rescue PR #%d was armed despite AuditPRs=true with no queued audit and unaudited head", prID)
		}
	})
}

// Audit #4654.5 & #4654.6: RescueStrandedBranches and armRescuePR respect
// arm_declined=1 (human disarm), branchUnarmedBlock (cap_blocking > 0),
// autoMergeBaseSkip (AutoMergeInto: IntoOthers), and quota_unreviewed, and
// use accurate PR body wording.
func TestPath36RescueRespectsArmDeclinedAndBranchUnarmedBlockAndBaseScope(t *testing.T) {
	setup := func(t *testing.T, branch string, pol MergePolicyInput) (*shipEnv, *strandedForge) {
		t.Helper()
		se := newShipEnv(t, "forgejo")
		se.policy(pol)
		if _, err := se.s.RegisterRunner(se.ctx, se.admin, RunnerRegistration{
			Name:     "box",
			CLIs:     []RunnerCLI{{Name: "claude"}},
			Features: []string{FeatureAudit},
		}); err != nil {
			t.Fatal(err)
		}
		sf := &strandedForge{
			shipForge: se.sg,
			branches:  []ForgeBranch{{Name: branch, SHA: "deadbeef1234", Protected: false}},
			ahead:     map[string]int{"deadbeef1234": 2},
		}
		sf.afterCreate = func(pr ForgePR) error {
			pr.HeadRepo = "me/app"
			se.sg.setPR(se.f, "me/app", pr, sampleDiff)
			return nil
		}
		se.s.Forges = sf
		parentAt := se.s.nowMS() - int64(2*time.Hour/time.Millisecond)
		childAt := se.s.nowMS() - int64(time.Hour/time.Millisecond)
		se.prHook("opened", ForgePR{Number: 10, Title: "Parent", Author: "sam", HeadRef: branch, HeadSHA: "1111aaaa", BaseRef: "main", State: "open"})
		se.prHook("opened", ForgePR{Number: 11, Title: "Child", Author: "sam", HeadRef: "child", HeadSHA: "2222bbbb", BaseRef: branch, State: "open"})
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', merged_at = ?, updated_at = ?, opened_at = ? WHERE number = 10`, parentAt, parentAt, parentAt-1000); err != nil {
			t.Fatal(err)
		}
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged', merged_at = ?, updated_at = ?, opened_at = ? WHERE number = 11`, childAt, childAt, parentAt-500); err != nil {
			t.Fatal(err)
		}
		return se, sf
	}

	t.Run("armRescuePR refuses to override arm_declined=1", func(t *testing.T) {
		se, sf := setup(t, "feat-declined-rescue", MergePolicyInput{AutoMerge: ptrOf(true), ReviewWaitMinutes: ptrOf(0), QuietMinutes: ptrOf(0)})
		se.s.RescueStrandedBranches(se.ctx)
		se.s.Wait()
		if len(sf.created) != 1 {
			t.Fatalf("created = %d, want 1", len(sf.created))
		}
		if strings.Contains(sf.created[0].Body, "Close this PR if the branch is intentionally kept separate") {
			t.Errorf("rescue PR body still has stale close-if-separate wording: %q", sf.created[0].Body)
		}
		if !strings.Contains(sf.created[0].Body, "Opened automatically by Waypoint so these merged changes flow through CI and the review gate into") {
			t.Errorf("rescue PR body missing updated wording: %q", sf.created[0].Body)
		}
		var prID int64
		if err := se.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE head_ref = 'feat-declined-rescue' AND state IN ('open', 'draft') ORDER BY id DESC LIMIT 1`).Scan(&prID); err != nil {
			t.Fatal(err)
		}
		// Human disarms the PR (sets armed_at = NULL, arm_declined = 1).
		if err := se.s.DisarmMerge(se.ctx, se.admin, prID); err != nil {
			t.Fatal(err)
		}
		pr, err := se.s.prByID(se.ctx, se.s.db.R, prID)
		if err != nil {
			t.Fatal(err)
		}
		if pr.armDeclined != 1 {
			t.Fatalf("fixture bug: expected armDeclined=1 after DisarmMerge, got %d", pr.armDeclined)
		}
		// Even if passed a stale struct with armDeclined=0, SQL WHERE arm_declined = 0 must refuse!
		stale := *pr
		stale.armDeclined = 0
		if se.s.armRescuePR(se.ctx, &stale) {
			t.Fatal("armRescuePR returned true and overrode arm_declined=1 in SQL")
		}
		if se.s.armRescuePR(se.ctx, pr) {
			t.Fatal("armRescuePR returned true for pr with armDeclined=1")
		}
		after, err := se.s.prByID(se.ctx, se.s.db.R, prID)
		if err != nil {
			t.Fatal(err)
		}
		if after.ArmedAt != nil || after.armDeclined != 1 {
			t.Fatalf("after armRescuePR: armed_at=%v arm_declined=%d, want nil / 1", after.ArmedAt, after.armDeclined)
		}
	})

	t.Run("stays unarmed when branchUnarmedBlock cap_blocking holds", func(t *testing.T) {
		se, sf := setup(t, "feat-cap-blocked", MergePolicyInput{AutoMerge: ptrOf(true), ReviewWaitMinutes: ptrOf(0), QuietMinutes: ptrOf(0)})
		bpRaw, _ := json.Marshal(beforePR{
			Project: se.p.Key, Repo: "me/app", Branch: "feat-cap-blocked", Base: "main", CapBlocking: 2,
		})
		resW, err := se.s.db.W.Exec(`INSERT INTO work_log(kind, project_id, state, before_pr, created_at, updated_at) VALUES ('review', ?, 'done', ?, ?, ?)`,
			se.p.ID, string(bpRaw), se.s.nowMS(), se.s.nowMS())
		if err != nil {
			t.Fatal(err)
		}
		wID, _ := resW.LastInsertId()
		if _, err := se.s.db.W.Exec(`INSERT INTO review_again_decisions(round_id, arm, created_at) VALUES (?, ?, ?)`, wID, AgainCap, se.s.nowMS()); err != nil {
			t.Fatal(err)
		}
		se.s.RescueStrandedBranches(se.ctx)
		se.s.Wait()
		if len(sf.created) != 1 {
			t.Fatalf("created = %d, want 1", len(sf.created))
		}
		var armedAt *int64
		if err := se.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE head_ref = 'feat-cap-blocked' AND state IN ('open', 'draft') ORDER BY id DESC LIMIT 1`).Scan(&armedAt); err != nil {
			t.Fatal(err)
		}
		if armedAt != nil {
			t.Fatalf("rescue PR was armed despite cap_blocking=2: armed_at=%d", *armedAt)
		}
	})

	t.Run("stays unarmed when autoMergeBaseSkip rejects default base branch", func(t *testing.T) {
		into := IntoOthers
		se, sf := setup(t, "feat-base-skip", MergePolicyInput{AutoMerge: ptrOf(true), AutoMergeInto: &into, ReviewWaitMinutes: ptrOf(0), QuietMinutes: ptrOf(0)})
		se.s.RescueStrandedBranches(se.ctx)
		se.s.Wait()
		if len(sf.created) != 1 {
			t.Fatalf("created = %d, want 1", len(sf.created))
		}
		var armedAt *int64
		if err := se.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE head_ref = 'feat-base-skip' AND state IN ('open', 'draft') ORDER BY id DESC LIMIT 1`).Scan(&armedAt); err != nil {
			t.Fatal(err)
		}
		if armedAt != nil {
			t.Fatalf("rescue PR into main was armed despite AutoMergeInto=IntoOthers: armed_at=%d", *armedAt)
		}
	})

	t.Run("stays unarmed when branch has quota_unreviewed", func(t *testing.T) {
		se, sf := setup(t, "feat-quota-unrev", MergePolicyInput{AutoMerge: ptrOf(true), ReviewWaitMinutes: ptrOf(0), QuietMinutes: ptrOf(0)})
		bpRaw, _ := json.Marshal(beforePR{
			Project: se.p.Key, Repo: "me/app", Branch: "feat-quota-unrev", Base: "main", QuotaUnreviewed: "usage limit held the review",
		})
		if _, err := se.s.db.W.Exec(`INSERT INTO work_log(kind, project_id, state, before_pr, created_at, updated_at) VALUES ('review', ?, 'skipped', ?, ?, ?)`,
			se.p.ID, string(bpRaw), se.s.nowMS(), se.s.nowMS()); err != nil {
			t.Fatal(err)
		}
		se.s.RescueStrandedBranches(se.ctx)
		se.s.Wait()
		if len(sf.created) != 1 {
			t.Fatalf("created = %d, want 1", len(sf.created))
		}
		var armedAt *int64
		if err := se.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE head_ref = 'feat-quota-unrev' AND state IN ('open', 'draft') ORDER BY id DESC LIMIT 1`).Scan(&armedAt); err != nil {
			t.Fatal(err)
		}
		if armedAt != nil {
			t.Fatalf("rescue PR was armed despite quota_unreviewed: armed_at=%d", *armedAt)
		}
	})
}

// Audit #4654: Explicit --skip-review still respects a review_quota_events
// QuotaStrategySkipped hold when an agent calls MergePR(WhenReady: true).
func TestPath35SkipReviewStillRespectsQuotaSkipEventHold(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	branch := "wp-1-quota-skip-event"
	e.g.heads = map[string]string{branch: tipAudited}

	res, err := e.s.OpenPullRequest(e.ctx, e.ag, OpenPRInput{
		Project: e.p.Key, Head: branch, Title: "Skip review with quota event",
		Issue: e.task.Key, For: e.task.Key, Review: ShipSkip, Reason: "trivial tweak",
	})
	if err != nil || res.Pull == nil {
		t.Fatalf("OpenPullRequest(--skip-review) = (%+v, %v)", res, err)
	}
	now := e.s.nowMS()
	if _, err := e.s.db.W.Exec(`INSERT INTO review_quota_events(project_id, pr_id, user_id, repo, branch, head_sha, strategy, trigger_source, reset_at, created_at)
		VALUES (?, ?, ?, 'acme/app', ?, ?, ?, 'five_hour', ?, ?)`,
		e.p.ID, res.Pull.ID, e.admin.User.ID, branch, tipAudited, QuotaStrategySkipped, now+3600_000, now); err != nil {
		t.Fatal(err)
	}

	mr, err := e.s.MergePR(e.ctx, e.ag, res.Pull.ID, MergeInput{WhenReady: true})
	if err != nil {
		t.Fatalf("MergePR(WhenReady: true): %v", err)
	}
	if !mr.ByHand || !strings.Contains(strings.Join(mr.Reasons, "; "), quotaSkipArmHold) {
		t.Fatalf("MergePR = %+v, want ByHand=true holding on %q", mr, quotaSkipArmHold)
	}
	var armedAt *int64
	if err := e.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, res.Pull.ID).Scan(&armedAt); err != nil {
		t.Fatal(err)
	}
	if armedAt != nil {
		t.Fatalf("PR was armed despite review_quota_events QuotaStrategySkipped hold: armed_at=%d", *armedAt)
	}
}

// Audit #4654.7 & #4654.14: handlePrePRFixJobFinished records review.fix_finished
// in audit_log; escalateUnsettledRound records review.escalated in audit_log AND
// stopShipWith falls back to the enabled project owner for a taskless round with
// a disabled/missing session user.
func TestPath31EscalationAuditLogAndOwnerNoticeFallback(t *testing.T) {
	t.Run("handlePrePRFixJobFinished writes review.fix_finished and escalation writes review.escalated", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		ensureClaudeRunner(t, e)
		round := e.review("Merge loses an update")
		e.doneRound(round)
		e.endSession()

		if _, err := e.s.advanceRound(e.ctx, round); err != nil {
			t.Fatal(err)
		}
		bp1 := roundBeforePR(e.ctx, e.s.db.R, round)
		if bp1 == nil || bp1.FixJobID == 0 {
			t.Fatalf("expected attempt 1 FixJobID, got %+v", bp1)
		}
		finishPrePRFixJob(t, e, bp1.FixJobID, "failed", map[string]any{"pushed": false}, "tests failed")

		var fixDetail string
		if err := e.s.db.R.QueryRow(`SELECT detail FROM audit_log WHERE action = 'review.fix_finished' AND target_type = 'work_log' AND target_id = ? ORDER BY id DESC LIMIT 1`, round).Scan(&fixDetail); err != nil {
			t.Fatalf("expected review.fix_finished audit_log entry for round %d: %v", round, err)
		}
		if !strings.Contains(fixDetail, fmt.Sprintf("pre-PR fixer job #%d finished", bp1.FixJobID)) || !strings.Contains(fixDetail, "failed") {
			t.Errorf("review.fix_finished detail = %q, want job #%d and state failed", fixDetail, bp1.FixJobID)
		}

		// Exhaust attempt 2 -> escalation writes review.escalated in audit_log.
		bp2 := roundBeforePR(e.ctx, e.s.db.R, round)
		if bp2 == nil || bp2.FixJobID == 0 {
			t.Fatalf("expected attempt 2 FixJobID, got %+v", bp2)
		}
		finishPrePRFixJob(t, e, bp2.FixJobID, "failed", map[string]any{"pushed": false}, "still failing")

		var escDetail string
		if err := e.s.db.R.QueryRow(`SELECT detail FROM audit_log WHERE action = 'review.escalated' AND target_type = 'work_log' AND target_id = ? ORDER BY id DESC LIMIT 1`, round).Scan(&escDetail); err != nil {
			t.Fatalf("expected review.escalated audit_log entry for round %d: %v", round, err)
		}
		if !strings.Contains(escDetail, "wp-1-first") || !strings.Contains(escDetail, "request #") {
			t.Errorf("review.escalated detail = %q, want branch and request ID", escDetail)
		}
	})

	t.Run("stopShipWith falls back to enabled project owner on taskless round with disabled user", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		bob, err := e.s.CreateUser(e.ctx, e.admin, CreateUserInput{Username: "bob", Email: "bob@example.com", Password: "password1234"})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.s.SetMember(e.ctx, e.admin, e.p.Key, "bob", "editor"); err != nil {
			t.Fatal(err)
		}
		// Disable bob so session user is deactivated; admin remains enabled project owner.
		if _, err := e.s.db.W.Exec(`UPDATE users SET disabled = 1 WHERE id = ?`, bob.ID); err != nil {
			t.Fatal(err)
		}
		bpRaw, _ := json.Marshal(beforePR{
			Project: e.p.Key, Repo: "acme/app", Branch: "taskless-branch", Base: "main", Title: "Taskless fix",
		})
		res, err := e.s.db.W.Exec(`INSERT INTO work_log(kind, project_id, user_id, state, before_pr, created_at, updated_at) VALUES ('review', ?, ?, 'failed', ?, ?, ?)`,
			e.p.ID, bob.ID, string(bpRaw), e.s.nowMS(), e.s.nowMS())
		if err != nil {
			t.Fatal(err)
		}
		roundID, _ := res.LastInsertId()

		beforeNotices := 0
		if err := e.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE user_id = ? AND kind = ?`, e.admin.User.ID, NotifyAutopilot).Scan(&beforeNotices); err != nil {
			t.Fatal(err)
		}
		if err := e.s.escalateUnsettledRound(e.ctx, roundID, nil, "runner timed out"); err != nil {
			t.Fatalf("escalateUnsettledRound: %v", err)
		}
		afterNotices := 0
		if err := e.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE user_id = ? AND kind = ?`, e.admin.User.ID, NotifyAutopilot).Scan(&afterNotices); err != nil {
			t.Fatal(err)
		}
		if afterNotices != beforeNotices+1 {
			t.Fatalf("project owner autopilot notices = %d (before %d), want +1 via stopShipWith fallback", afterNotices, beforeNotices)
		}
		var escDetail string
		if err := e.s.db.R.QueryRow(`SELECT detail FROM audit_log WHERE action = 'review.escalated' AND target_type = 'work_log' AND target_id = ? ORDER BY id DESC LIMIT 1`, roundID).Scan(&escDetail); err != nil {
			t.Fatalf("expected review.escalated audit entry on taskless escalation: %v", err)
		}
		if !strings.Contains(escDetail, "taskless-branch") {
			t.Errorf("review.escalated detail = %q, want taskless-branch", escDetail)
		}
	})
}

// Audit #4654.10: OpenPullRequest with expectedHeadSHA fails closed (returns
// error, creates 0 PRs) when BranchHead returns an empty tip ("", nil).
func TestPath34ExpectedHeadSHAEmptyTipFailsClosed(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	e.g.tips = map[string]string{"wp-1-first": ""}

	res, err := e.s.OpenPullRequest(e.ctx, e.ag, OpenPRInput{
		Project: e.p.Key, Head: "wp-1-first", Title: "Should fail closed on empty tip",
		Issue: e.task.Key, For: e.task.Key, Review: ShipSkip, Reason: "test empty tip fail closed",
		expectedHeadSHA: tipAudited,
	})
	if err == nil {
		t.Fatalf("OpenPullRequest succeeded (%+v) despite empty BranchHead tip; want fail-closed error", res)
	}
	if !strings.Contains(err.Error(), "empty tip") {
		t.Fatalf("unexpected error = %v, want empty tip error", err)
	}
	if len(e.g.created) != 0 {
		t.Fatalf("CreatePR called %d times despite empty BranchHead tip, want 0", len(e.g.created))
	}
}

// Audit #4654.12: Behavioral coverage for auditHolds on carried pre-PR audit
// findings: holds merge while an open critical/high finding stands, holds on an
// unverified agent fix, and clears once verified by a person or follow-up audit.
func TestCarriedAuditHoldsMergeUntilFixedAndVerified(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	round := e.review("SQL injection in filter")
	ra, _ := e.roundAuditRow(round)
	e.g.heads = map[string]string{"wp-1-first": tipAudited}

	res, err := e.s.OpenPullRequest(e.ctx, e.admin, OpenPRInput{
		Project: e.p.Key, Head: "wp-1-first", Title: "PR with carried audit",
		Issue: e.task.Key, For: e.task.Key, Review: ShipSkip, Reason: "carry audit test",
	})
	if err != nil || res.Pull == nil {
		t.Fatalf("OpenPullRequest = (%+v, %v)", res, err)
	}
	prID := res.Pull.ID
	// Carry the pre-PR round audit (with high severity finding) onto the PR via
	// carryAudits, and add a newer clean PR audit so ra.id is evaluated via carriedAudits.
	e.exec(`UPDATE code_audits SET to_sha = ? WHERE id = ?`, tipAudited, ra.id)
	e.exec(`UPDATE code_audit_findings SET severity = 'high' WHERE audit_id = ?`, ra.id)
	e.s.carryAudits(e.ctx, round, prID, res.Pull.Number)
	now := e.s.nowMS()
	e.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, pr_id, purpose, status, model, owner_id, request_key, created_at, finished_at, settled_at)
		VALUES (?, 1, 'acme/app', 'pr', ?, ?, ?, '', 'done', 'claude-sonnet-5-5', ?, ?, ?, ?, ?)`,
		e.p.ID, tipAudited, tipAudited, prID, e.admin.User.ID, fmt.Sprintf(prAuditKey, prID, strings.ToLower(tipAudited)), now+1000, now+2000, now+2000)

	holds, _, err := e.s.auditHolds(e.ctx, prID, 0)
	if err != nil {
		t.Fatalf("auditHolds (open finding): %v", err)
	}
	if !strings.Contains(strings.Join(holds, "; "), "carried from the review before the pull request opened") {
		t.Fatalf("expected auditHolds to block on open carried high finding, got %v", holds)
	}

	// Agent marks finding fixed -> still held until verified (person confirm or follow-up audit).
	fid := fmt.Sprintf("%d.1", ra.id)
	if _, err := e.s.MarkAuditFindings(e.ctx, e.ag, MarkFindings{IDs: []string{fid}, State: "fixed", Note: "Parameterized query"}); err != nil {
		t.Fatalf("MarkAuditFindings(agent): %v", err)
	}
	holds, _, err = e.s.auditHolds(e.ctx, prID, 0)
	if err != nil {
		t.Fatalf("auditHolds (agent fixed, unverified): %v", err)
	}
	if !strings.Contains(strings.Join(holds, "; "), "without a verifying follow-up audit") {
		t.Fatalf("expected auditHolds to block on unverified agent fix, got %v", holds)
	}

	// Person confirms the fix -> auditHolds clears!
	if _, err := e.s.MarkAuditFindings(e.ctx, e.admin, MarkFindings{IDs: []string{fid}, State: "fixed", Note: "Verified parameterized query"}); err != nil {
		t.Fatalf("MarkAuditFindings(person): %v", err)
	}
	holds, _, err = e.s.auditHolds(e.ctx, prID, 0)
	if err != nil {
		t.Fatalf("auditHolds (person verified): %v", err)
	}
	if len(holds) != 0 {
		t.Fatalf("expected auditHolds cleared after person verification, got %v", holds)
	}
}
