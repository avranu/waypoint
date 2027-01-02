package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/proverlap"
	"git.jmann.me/claude/waypoint/internal/opencode"
)

func overlapReconcileJobs(t *testing.T, be *bsEnv) []int64 {
	t.Helper()
	rows, err := be.s.db.R.QueryContext(be.ctx, `SELECT id FROM runner_jobs WHERE source = ? ORDER BY id`, prReconcileSource)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

func overlapJobInput(t *testing.T, be *bsEnv, jobID int64) AgentJob {
	t.Helper()
	var raw string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT input FROM runner_jobs WHERE id = ?`, jobID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var aj AgentJob
	if err := json.Unmarshal([]byte(raw), &aj); err != nil {
		t.Fatal(err)
	}
	return aj
}

func setOverlapDiff(be *bsEnv, sha, diff string) {
	if be.diffs == nil {
		be.diffs = map[string]string{}
	}
	be.diffs[sha] = diff
}

func linkPRToIssue(t *testing.T, be *bsEnv, issueID int64, pr *PullRequest) {
	t.Helper()
	if _, err := be.s.db.W.ExecContext(be.ctx,
		`INSERT OR IGNORE INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
		 VALUES (?, 'github', 'pull', ?, ?, ?, ?, ?, ?)`,
		issueID, pr.URL, pr.Repo, pr.Number, pr.Title, pr.State, be.s.nowMS()); err != nil {
		t.Fatal(err)
	}
}

// TestPROverlapDetectionContextInjectionAndAutoStack reproduces the WP-2514 /
// WP-2538 parallel-PR collision end-to-end:
//  1. Early detection when the second overlapping PR opens (both explicit
//     follows relation and hunk-level conflict in shared files).
//  2. Automatic context injection of both PRs' task prompts, original verbatim
//     human prompts, linked project goals (+ parent goal), and approved ADRs.
//  3. Read-only Stage-1 assessment on Antigravity (non-Claude) + babysit deferral
//     + auto-merge hold (`mergeOverlapHold`).
//  4. Automatic stacking (forge base retarget + DB update + Stage-2 branch
//     integration push + stack merge wait active).
func TestPROverlapDetectionContextInjectionAndAutoStack(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	// Create parent goal + child goal (approved) and link to tasks.
	parentGoal, err := be.s.CreateDesign(be.ctx, be.admin, DesignInput{
		Project: str(be.p.Key), Kind: str("goal"),
		Title: str("Zero-waste autonomous delivery"),
		Body:  str("PARENT_GOAL_TEXT: Eliminate wasted CI rounds and merge-queue collisions across concurrent agent work."),
	})
	if err != nil {
		t.Fatal(err)
	}
	childGoal, err := be.s.CreateDesign(be.ctx, be.admin, DesignInput{
		Project: str(be.p.Key), Kind: str("goal"), Parent: Opt[int64]{Set: true, Value: &parentGoal.ID},
		Title: str("Resilient multi-provider model routing"),
		Body:  str("LINKED_GOAL_BODY_TEXT: Keep babysitters and reviewers running cleanly when one provider's weekly quota is exhausted by routing through unified OpenLLMs capability bars."),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Create issues for PR #845 and PR #841 with rich task prompts.
	iss1, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{
		Project:     be.p.Key,
		Type:        "task",
		Title:       "Adapt babysitters for Claude quota exhaustion",
		Description: "TASK_PROMPT_845: When Claude weekly quota is exhausted, adapt babysitters and helpers to fall back cleanly.",
	})
	if err != nil {
		t.Fatal(err)
	}
	iss2, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{
		Project:     be.p.Key,
		Type:        "story",
		Title:       "Route babysitter fallback via OpenLLMs bars",
		Description: "TASK_PROMPT_841: Route babysitter fallback and audit helpers through OpenLLMs quality bars instead of hardcoded model lists.",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Attach a verified human prompt owned by be.admin to iss1.
	hpRes, err := be.s.db.W.ExecContext(be.ctx,
		`INSERT INTO session_human_prompts(user_id, harness, body, body_sha256, original_len, origin, created_at)
		 VALUES (?, 'claude', ?, 'sha256-test', 60, 'interactive', ?)`,
		be.admin.User.ID, "VERBATIM_HUMAN_PROMPT_845: please keep babysitters working without burning Claude quota", be.s.nowMS())
	if err != nil {
		t.Fatal(err)
	}
	hpID, _ := hpRes.LastInsertId()
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE issues SET human_prompt_id = ? WHERE id = ?`, hpID, iss1.ID); err != nil {
		t.Fatal(err)
	}

	// Link iss1 to childGoal via knowledge_links (serves) and approved ADR.
	if _, err := be.s.AddItemLink(be.ctx, be.admin, LinkInput{
		From: LinkEnd{Type: KIssue, ID: iss1.ID},
		To:   LinkEnd{Type: KDesign, ID: childGoal.ID},
		Rel:  "serves",
	}); err != nil {
		t.Fatal(err)
	}
	adr, err := be.s.CreateDesign(be.ctx, be.admin, DesignInput{
		Project: str(be.p.Key), Kind: str("decision"),
		Title: str("Stack dependent PRs cleanly"),
		Body:  str("APPROVED_ADR_TEXT: Stack dependent changes on the parent head branch so each diff is minimal."),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.AddItemLink(be.ctx, be.admin, LinkInput{
		From: LinkEnd{Type: KDesign, ID: adr.ID},
		To:   LinkEnd{Type: KIssue, ID: iss1.ID},
		Rel:  "relates",
	}); err != nil {
		t.Fatal(err)
	}

	// Declare explicit relation: iss2 follows iss1.
	if err := be.s.AddRelation(be.ctx, be.admin, iss2.Key, "follows", iss1.Key); err != nil {
		t.Fatal(err)
	}

	// Set conflicting diffs on the fake forge for both PRs.
	diff845 := `diff --git a/internal/core/babysit.go b/internal/core/babysit.go
--- a/internal/core/babysit.go
+++ b/internal/core/babysit.go
@@ -120,6 +120,8 @@ func dispatchRound() {
-	cli := claudeCLI
+	cli := fallbackCLI()
`
	diff841 := `diff --git a/internal/core/babysit.go b/internal/core/babysit.go
--- a/internal/core/babysit.go
+++ b/internal/core/babysit.go
@@ -121,5 +121,9 @@ func dispatchRound() {
-	cli := claudeCLI
+	cli := openLLMsBarCLI()
`
	setOverlapDiff(be, "845aaa111111", diff845)
	setOverlapDiff(be, "841bbb222222", diff841)

	pr845FP := ForgePR{
		Number: 845, Title: "Adapt babysitters for Claude quota", Author: "claude",
		Body:    "PR_845_BODY: Adapts babysitter quota fallback.\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "t3/wp-2514", HeadRepo: "me/app", HeadSHA: "845aaa111111", State: "open",
	}
	pr841FP := ForgePR{
		Number: 841, Title: "Route babysitter fallback via OpenLLMs bars", Author: "claude",
		Body:    "PR_841_BODY: Routes fallback via OpenLLMs bars.\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "t3/wp-2538", HeadRepo: "me/app", HeadSHA: "841bbb222222", State: "open",
	}

	// Open PR #845 and link to iss1.
	be.pullHook("opened", pr845FP)
	be.s.Wait()
	pr845 := be.pr(845)
	linkPRToIssue(t, be, iss1.ID, pr845)

	// Open PR #841 targeting the SAME base (main) unstacked and link to iss2.
	be.pullHook("opened", pr841FP)
	be.s.Wait()
	pr841 := be.pr(841)
	linkPRToIssue(t, be, iss2.ID, pr841)

	// Trigger check (simulating the link/update event with links present).
	overlaps, err := be.s.TriggerPROverlapCheck(be.ctx, be.admin, pr841.ID)
	be.s.Wait()
	if err != nil {
		t.Fatalf("TriggerPROverlapCheck: %v", err)
	}
	if len(overlaps) != 1 {
		t.Fatalf("got %d overlaps, want 1: %+v", len(overlaps), overlaps)
	}
	ov := overlaps[0]
	if ov.Severity != proverlap.SeverityHigh {
		t.Errorf("severity = %q, want high", ov.Severity)
	}
	if !strings.Contains(strings.Join(ov.Reasons, ","), proverlap.ReasonExplicitRelation) {
		t.Errorf("expected explicit_relation_unstacked in reasons, got %v", ov.Reasons)
	}
	if !strings.Contains(strings.Join(ov.Reasons, ","), proverlap.ReasonHunkConflict) {
		t.Errorf("expected hunk_conflict in reasons, got %v", ov.Reasons)
	}
	if ov.SuggestedParentPRID != pr845.ID {
		t.Errorf("SuggestedParentPRID = %d, want %d (#845)", ov.SuggestedParentPRID, pr845.ID)
	}
	if ov.Status != PROverlapStatusQueued || ov.RunnerJobID == 0 {
		t.Fatalf("expected queued reconciliation job, got status=%q job=%d note=%q", ov.Status, ov.RunnerJobID, ov.OutcomeNote)
	}

	// Inspect Stage-1 runner job: must use Antigravity (non-Claude), be strictly
	// read-only (no Push, no Branch mutation), and automatically inject BOTH task
	// prompts, verbatim human prompt, linked project goal body, parent goal, and
	// approved ADR!
	aj := overlapJobInput(t, be, ov.RunnerJobID)
	if aj.CLI != assessorCLI || aj.Model != assessorModel {
		t.Errorf("reconcile CLI/model = %q/%q, want %q/%q", aj.CLI, aj.Model, assessorCLI, assessorModel)
	}
	if !aj.ReadOnly || aj.Permission != AgentRead || aj.Push || aj.Branch != "" {
		t.Errorf("Stage-1 job must be read-only assessment, got ReadOnly=%v Permission=%q Push=%v Branch=%q",
			aj.ReadOnly, aj.Permission, aj.Push, aj.Branch)
	}
	if aj.JSONSchema == "" {
		t.Error("expected strict JSONSchema on reconciliation job")
	}
	for _, want := range []string{
		"TASK_PROMPT_845",
		"TASK_PROMPT_841",
		"VERBATIM_HUMAN_PROMPT_845",
		"LINKED_GOAL_BODY_TEXT",
		"Zero-waste autonomous delivery",
		"APPROVED_ADR_TEXT",
		"PR_845_BODY",
		"PR_841_BODY",
		"fallbackCLI()",
		"openLLMsBarCLI()",
		"PR #845 Diff:",
		"PR #841 Diff:",
		"internal/core/babysit.go",
		iss2.Key + " (PR #841) follows " + iss1.Key + " (PR #845)",
	} {
		if !strings.Contains(aj.Prompt, want) {
			t.Errorf("reconciliation prompt missing automatically injected context %q", want)
		}
	}
	if strings.Contains(aj.Prompt, "git merge-tree") || strings.Contains(aj.Prompt, "`git diff`") {
		t.Errorf("Stage-1 read-only prompt must not instruct agent to run git shell commands")
	}

	// Verify auto-merge readiness holds BOTH PRs while reconciliation is active!
	rdHold, err := be.s.readinessFor(be.ctx, pr845, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(rdHold.Reasons, "; "), "PR overlap reconciliation") {
		t.Errorf("expected readinessFor to hold #845 during active overlap reconciliation, got %v", rdHold.Reasons)
	}

	// Verify Stage-1 read-only assessment does NOT block own-PR CI babysitting
	// (WP-2735), while merge readiness remains held above.
	be.drain()
	b := be.start(pr845)
	be.sg.setChecks(pr845.HeadSHA, CommitCheck{Name: "ci / test", State: CheckFailed})
	be.poll()
	be.s.babysitStep(be.ctx, pr845.ID, true)
	be.s.Wait()
	be.setClock(be.clockNow().Add(faultRerunSettle))
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ? WHERE last_seen_at IS NOT NULL`, be.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	be.s.babysitStep(be.ctx, pr845.ID, true)
	be.s.Wait()
	bNow, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr845.ID)
	if err != nil || bNow == nil {
		t.Fatalf("latestBabysit: %v", err)
	}
	if bNow.JobID == 0 {
		t.Errorf("expected babysit to dispatch for failing CI during Stage-1 assessment, got JobID=0 wait=%q (started %v)", bNow.Wait, b.State)
	}
	if isPROverlapWait(bNow.Wait) {
		t.Errorf("expected babysit wait not to defer to Stage-1 overlap assessment, got %q", bNow.Wait)
	}

	// Complete Stage-1 assessment with a structured "stack" decision (#841 onto #845).
	decision := PROverlapDecision{
		Action:           PROverlapActionStack,
		ParentPRNumber:   845,
		ChildPRNumber:    841,
		GoalAlignment:    "PR #845 stabilizes quota fallback; stacking #841 layers OpenLLMs bar routing cleanly on top.",
		ArchitecturePlan: "Keep quota fallback helper in #845 and consume OpenLLMs bars in #841.",
		Summary:          "Stack #841 onto #845 and resolve babysit.go conflict.",
	}
	be.endRound(ov.RunnerJobID, "done", "", map[string]any{
		"structured": decision,
		"pushed":     false,
	})

	// Stage 1 must have retargeted #841 onto t3/wp-2514 AND dispatched Stage 2
	// (apply) on t3/wp-2538 with Target=t3/wp-2514, Push=true, Permission=AgentEditRun!
	be.sg.sm.Lock()
	baseEdits := append([]string(nil), be.sg.baseEdits...)
	be.sg.sm.Unlock()
	wantEdit := "841:" + pr845.HeadRef
	if !strings.Contains(strings.Join(baseEdits, ","), wantEdit) {
		t.Fatalf("expected forge EditPRBase %q, got %v", wantEdit, baseEdits)
	}
	updated841 := be.pr(841)
	if updated841.BaseRef != pr845.HeadRef {
		t.Fatalf("DB PR #841 base_ref = %q, want %q", updated841.BaseRef, pr845.HeadRef)
	}

	ovMid, err := be.s.GetPROverlap(be.ctx, be.admin, ov.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ovMid.Status != PROverlapStatusApplying || ovMid.Stage != proverlap.StageApply || ovMid.RunnerJobID == 0 || ovMid.RunnerJobID == ov.RunnerJobID {
		t.Fatalf("expected Stage-2 applying job after Stage-1 stack decision, got %+v", ovMid)
	}
	aj2 := overlapJobInput(t, be, ovMid.RunnerJobID)
	if aj2.ReadOnly || aj2.Permission != AgentEditRun || !aj2.Push || aj2.Branch != pr841.HeadRef || aj2.Target != pr845.HeadRef {
		t.Fatalf("Stage-2 apply job = ReadOnly:%v Perm:%q Push:%v Branch:%q Target:%q; want false/edit+run/true/%q/%q",
			aj2.ReadOnly, aj2.Permission, aj2.Push, aj2.Branch, aj2.Target, pr841.HeadRef, pr845.HeadRef)
	}

	// Verify active babysit on the Stage-2 target PR (#841) DOES defer while
	// Stage-2 apply is running on its branch (preventing concurrent pushes).
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, ovMid.RunnerJobID); err != nil {
		t.Fatal(err)
	}
	be.start(updated841)
	be.sg.setChecks(updated841.HeadSHA, CommitCheck{Name: "ci / test", State: CheckFailed})
	be.poll()
	be.s.babysitStep(be.ctx, updated841.ID, true)
	be.s.Wait()
	b841, err := be.s.latestBabysit(be.ctx, be.s.db.R, updated841.ID)
	if err != nil || b841 == nil {
		t.Fatalf("latestBabysit #841: %v", err)
	}
	if b841.JobID != 0 {
		t.Errorf("expected babysit on Stage-2 target #841 to defer, but dispatched job %d", b841.JobID)
	}
	if !strings.Contains(b841.Wait, "waiting for PR overlap reconciliation") {
		t.Errorf("expected babysit #841 wait about PR overlap reconciliation, got %q", b841.Wait)
	}

	// Finish Stage-2 apply job with pushed=true -> finalized as reconciled!
	decision.ImplementedOnBranch = pr841.HeadRef
	decision.ConflictsResolved = true
	be.endRound(ovMid.RunnerJobID, "done", "", map[string]any{
		"structured": decision,
		"pushed":     true,
		"commit":     "reconciledsha111",
		"commits":    []string{"reconciledsha111"},
	})

	// Verify overlap record finalized cleanly and merge-overlap hold lifted on #845,
	// while stack merge wait is active on #841!
	finalOv, err := be.s.GetPROverlap(be.ctx, be.admin, ov.ID)
	if err != nil {
		t.Fatal(err)
	}
	if finalOv.Status != PROverlapStatusReconciled || finalOv.Action != PROverlapActionStack ||
		finalOv.ParentPRID != pr845.ID || finalOv.ChildPRID != pr841.ID {
		t.Fatalf("unexpected final overlap state: %+v", finalOv)
	}
	rd845After, err := be.s.readinessFor(be.ctx, be.pr(845), true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(rd845After.Reasons, "; "), "PR overlap") {
		t.Errorf("expected overlap merge hold to lift on #845 after reconciliation, got %v", rd845After.Reasons)
	}
	rd841, err := be.s.readinessFor(be.ctx, be.pr(841), true)
	if err != nil {
		t.Fatal(err)
	}
	if r := mergeWaitIn(rd841.Reasons); !isStackWait(r) || !strings.Contains(r, "#845") {
		t.Errorf("expected stack merge wait on #845 after auto-stacking, got reasons %v", rd841.Reasons)
	}
}

// TestPROverlapTwoStageFlippedStackOrder verifies that when Stage-1 assessment
// decides to flip the suggested stack order (#10 stacked on #11 instead of #11
// on #10), Waypoint retargets #10 onto feat-11 and dispatches Stage 2 (apply)
// on feat-10 with Target=feat-11 and the Stage-1 architectural plan injected.
func TestPROverlapTwoStageFlippedStackOrder(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	diff := `diff --git a/internal/core/foo.go b/internal/core/foo.go
--- a/internal/core/foo.go
+++ b/internal/core/foo.go
@@ -10,4 +10,5 @@ func foo() {
+	x()
`
	setOverlapDiff(be, "10aaa", diff)
	setOverlapDiff(be, "11bbb", diff)

	be.pullHook("opened", ForgePR{
		Number: 10, Title: "PR Ten", Author: "claude",
		Body:    "PR 10\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-10", HeadRepo: "me/app", HeadSHA: "10aaa", State: "open",
	})
	be.s.Wait()
	be.pullHook("opened", ForgePR{
		Number: 11, Title: "PR Eleven", Author: "claude",
		Body:    "PR 11\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-11", HeadRepo: "me/app", HeadSHA: "11bbb", State: "open",
	})
	be.s.Wait()

	// Stage 1 must be strictly read-only assessment (no branch push).
	jobs := overlapReconcileJobs(t, be)
	if len(jobs) != 1 {
		t.Fatalf("expected 1 Stage-1 reconciliation job, got %d", len(jobs))
	}
	aj1 := overlapJobInput(t, be, jobs[0])
	if !aj1.ReadOnly || aj1.Push || aj1.Branch != "" {
		t.Fatalf("Stage 1 must be read-only, got ReadOnly=%v Push=%v Branch=%q", aj1.ReadOnly, aj1.Push, aj1.Branch)
	}

	// Agent decides #11 is actually the cleaner architectural base and #10 should stack on #11!
	flipped := PROverlapDecision{
		Action:           PROverlapActionStack,
		ParentPRNumber:   11,
		ChildPRNumber:    10,
		GoalAlignment:    "PR #11 introduces the cleaner interface aligned with long-term goals.",
		ArchitecturePlan: "STACK_FLIP_PLAN: Adopt #11's interface and rewrite #10's callers on top.",
		Summary:          "Flip stack order: stack #10 onto #11",
	}
	be.endRound(jobs[0], "done", "", map[string]any{
		"structured": flipped,
		"pushed":     false,
	})

	// PR #10 should already be retargeted to feat-11, and Stage 2 should be dispatched on feat-10!
	if got := be.pr(10).BaseRef; got != "feat-11" {
		t.Fatalf("PR #10 base_ref = %q, want feat-11", got)
	}
	jobs2 := overlapReconcileJobs(t, be)
	if len(jobs2) != 2 {
		t.Fatalf("expected Stage-2 apply job to be dispatched, got %d jobs", len(jobs2))
	}
	aj2 := overlapJobInput(t, be, jobs2[1])
	if aj2.Branch != "feat-10" || aj2.Target != "feat-11" || !aj2.Push {
		t.Fatalf("Stage 2 branch/target/push = %q/%q/%v, want feat-10/feat-11/true", aj2.Branch, aj2.Target, aj2.Push)
	}
	if !strings.Contains(aj2.Prompt, "STACK_FLIP_PLAN") {
		t.Error("Stage 2 prompt missing Stage 1 architecture plan")
	}

	// Finish Stage 2 with pushed=true -> finalized as reconciled!
	flipped.ImplementedOnBranch = "feat-10"
	flipped.ConflictsResolved = true
	be.endRound(jobs2[1], "done", "", map[string]any{
		"structured": flipped,
		"pushed":     true,
		"commit":     "merged10onto11",
		"commits":    []string{"merged10onto11"},
	})
	ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, be.pr(10).ID)
	if err != nil || len(ovs) != 1 || ovs[0].Status != PROverlapStatusReconciled {
		t.Fatalf("expected reconciled after Stage 2, got %+v err=%v", ovs, err)
	}
}

// TestPROverlapConsolidateAndHumanSafety verifies:
//  1. Consolidating two agent PRs runs Stage-1 assess -> Stage-2 push on keep_pr
//     -> copies linked issues and supersedes/closes close_pr ONLY after clean push.
//  2. Consolidating a person-authored PR escalates to needs_person in Stage 1
//     without pushing or auto-closing it.
//  3. Protected-file hold (`held_all: true, pushed: false` with non-empty `commits`)
//     NEVER closes close_pr and escalates cleanly to needs_person!
func TestPROverlapConsolidateAndHumanSafety(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()
	be.sharedLogins()

	iss20, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Type: "task", Title: "Feature 20"})
	if err != nil {
		t.Fatal(err)
	}
	iss21, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Type: "task", Title: "Feature 21"})
	if err != nil {
		t.Fatal(err)
	}

	diff := `diff --git a/internal/core/shared.go b/internal/core/shared.go
--- a/internal/core/shared.go
+++ b/internal/core/shared.go
@@ -5,3 +5,5 @@ func shared() {
+	doWork()
`
	setOverlapDiff(be, "20aaa", diff)
	setOverlapDiff(be, "21bbb", diff)

	be.pullHook("opened", ForgePR{
		Number: 20, Title: "Agent PR 20", Author: "claude",
		Body:    "PR 20\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-20", HeadRepo: "me/app", HeadSHA: "20aaa", State: "open",
	})
	be.s.Wait()
	linkPRToIssue(t, be, iss20.ID, be.pr(20))

	be.pullHook("opened", ForgePR{
		Number: 21, Title: "Agent PR 21", Author: "claude",
		Body:    "PR 21\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-21", HeadRepo: "me/app", HeadSHA: "21bbb", State: "open",
	})
	be.s.Wait()
	linkPRToIssue(t, be, iss21.ID, be.pr(21))

	jobs := overlapReconcileJobs(t, be)
	if len(jobs) != 1 {
		t.Fatalf("expected 1 Stage-1 reconcile job, got %d", len(jobs))
	}

	// Stage 1 recommends consolidating #20 into #21 -> dispatches Stage 2 on feat-21.
	cons := PROverlapDecision{
		Action:           PROverlapActionConsolidate,
		KeepPRNumber:     21,
		ClosePRNumber:    20,
		GoalAlignment:    "Combining both into #21 eliminates duplicate routing logic.",
		ArchitecturePlan: "Keep unified handler in #21.",
		Summary:          "Consolidate #20 into #21.",
	}
	be.endRound(jobs[0], "done", "", map[string]any{
		"structured": cons,
		"pushed":     false,
	})
	// PR #20 must NOT be superseded yet while Stage 2 hasn't pushed!
	if be.pr(20).SupersededAt != nil {
		t.Fatal("PR #20 superseded prematurely before Stage-2 push")
	}
	jobs2 := overlapReconcileJobs(t, be)
	if len(jobs2) != 2 {
		t.Fatalf("expected Stage-2 consolidation job, got %d jobs", len(jobs2))
	}
	aj2 := overlapJobInput(t, be, jobs2[1])
	if aj2.Branch != "feat-21" || aj2.Target != "feat-20" || !aj2.Push {
		t.Fatalf("Stage-2 consolidate job = Branch:%q Target:%q Push:%v, want feat-21/feat-20/true", aj2.Branch, aj2.Target, aj2.Push)
	}

	// Stage 2 finishes with clean push -> PR #20 superseded and iss20 transferred to #21!
	cons.ImplementedOnBranch = "feat-21"
	cons.ConflictsResolved = true
	be.endRound(jobs2[1], "done", "", map[string]any{
		"structured": cons,
		"pushed":     true,
		"commit":     "consolidated21",
		"commits":    []string{"consolidated21"},
	})

	pr20 := be.pr(20)
	if pr20.SupersededAt == nil {
		t.Fatalf("expected PR #20 to be superseded after Stage-2 consolidation push, got SupersededAt=nil")
	}
	links21, err := be.s.prLinks(be.ctx, SystemActor(), []any{be.pr(21).ID})
	if err != nil {
		t.Fatal(err)
	}
	hasIss20 := false
	for _, l := range links21 {
		if l.issue.ID == iss20.ID {
			hasIss20 = true
		}
	}
	if !hasIss20 {
		t.Errorf("expected PR #20's linked issue %s to be transferred to consolidated PR #21", iss20.Key)
	}

	// Case 2: Human-authored PR must NEVER be auto-closed during consolidation;
	// Stage 1 catches agentSupersedeRule immediately and escalates to needs_person
	// without dispatching Stage 2.
	t.Run("human_pr_escalates_instead_of_closing", func(t *testing.T) {
		be2 := newOverlapEnv(t)
		be2.runnerOnline()
		setOverlapDiff(be2, "22aaa", diff)
		setOverlapDiff(be2, "23bbb", diff)
		be2.pullHook("opened", ForgePR{
			Number: 22, Title: "Human PR 22", Author: "alice",
			Body:    "Handwritten feature by a human.",
			BaseRef: "main", HeadRef: "human-22", HeadRepo: "me/app", HeadSHA: "22aaa", State: "open",
		})
		be2.s.Wait()
		be2.pullHook("opened", ForgePR{
			Number: 23, Title: "Agent PR 23", Author: "claude",
			Body:    "Agent feature.\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
			BaseRef: "main", HeadRef: "agent-23", HeadRepo: "me/app", HeadSHA: "23bbb", State: "open",
		})
		be2.s.Wait()
		ovsHuman, err := be2.s.DetectPROverlaps(be2.ctx, be2.pr(23).ID)
		if err != nil || len(ovsHuman) != 1 {
			t.Fatalf("expected 1 overlap for human+agent pair, got %+v err=%v", ovsHuman, err)
		}
		raw, _ := json.Marshal(AgentJob{CLI: assessorCLI, Model: assessorModel, Prompt: "assess", Repo: "https://github.com/me/app.git", Base: "agent-23", ReadOnly: true, Permission: AgentRead})
		job, err := be2.s.EnqueueRunnerJob(be2.ctx, SystemActor(), RunnerJobInput{
			Kind: JobAgent, OwnerID: be2.admin.User.ID, ProjectID: be2.p.ID, Input: raw, Source: prReconcileSource, SourceID: ovsHuman[0].ID,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := be2.s.db.W.ExecContext(be2.ctx, `UPDATE pr_overlaps SET status = 'running', stage = 'assess', runner_job_id = ?, target_pr_id = ? WHERE id = ?`,
			job.ID, be2.pr(23).ID, ovsHuman[0].ID); err != nil {
			t.Fatal(err)
		}
		be2.endRound(job.ID, "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action:           PROverlapActionConsolidate,
				KeepPRNumber:     23,
				ClosePRNumber:    22,
				GoalAlignment:    "Combined into #23.",
				ArchitecturePlan: "Keep #23.",
				Summary:          "Consolidate human #22 into #23.",
			},
			"pushed": false,
		})
		if be2.pr(22).SupersededAt != nil {
			t.Fatal("human-authored PR #22 was auto-superseded/closed; expected escalation to needs_person")
		}
		if len(overlapReconcileJobs(t, be2)) != 1 {
			t.Fatalf("expected no Stage-2 job for human PR consolidation escalation, got %d jobs", len(overlapReconcileJobs(t, be2)))
		}
		ovFinalHuman, err := be2.s.GetPROverlap(be2.ctx, be2.admin, ovsHuman[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if ovFinalHuman.Status != PROverlapStatusNeedsPerson || ovFinalHuman.RequestID == 0 {
			t.Fatalf("expected needs_person + RequestID for human PR consolidation, got %+v", ovFinalHuman)
		}
		// needs_person overlap must also hold auto-merge on #23 until resolved/dismissed!
		rdEsc, err := be2.s.readinessFor(be2.ctx, be2.pr(23), true)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.Join(rdEsc.Reasons, "; "), "needs a person's decision") {
			t.Errorf("expected readinessFor to hold #23 on needs_person overlap, got %v", rdEsc.Reasons)
		}
	})

	// Case 3: holdProtected returns pushed=false with non-empty commits + held_all=true.
	// Consolidation MUST NOT treat len(commits)>0 as pushed and MUST NOT close closePR!
	t.Run("hold_protected_never_closes_pr", func(t *testing.T) {
		be3 := newOverlapEnv(t)
		be3.runnerOnline()
		be3.sharedLogins()
		setOverlapDiff(be3, "24aaa", diff)
		setOverlapDiff(be3, "25bbb", diff)
		be3.pullHook("opened", ForgePR{
			Number: 24, Title: "Agent PR 24", Author: "claude",
			Body:    "PR 24\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
			BaseRef: "main", HeadRef: "feat-24", HeadRepo: "me/app", HeadSHA: "24aaa", State: "open",
		})
		be3.s.Wait()
		be3.pullHook("opened", ForgePR{
			Number: 25, Title: "Agent PR 25", Author: "claude",
			Body:    "PR 25\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
			BaseRef: "main", HeadRef: "feat-25", HeadRepo: "me/app", HeadSHA: "25bbb", State: "open",
		})
		be3.s.Wait()
		jobs3 := overlapReconcileJobs(t, be3)
		if len(jobs3) != 1 {
			t.Fatalf("expected 1 Stage-1 job, got %d", len(jobs3))
		}
		dec := PROverlapDecision{
			Action:           PROverlapActionConsolidate,
			KeepPRNumber:     25,
			ClosePRNumber:    24,
			GoalAlignment:    "Merge into #25.",
			ArchitecturePlan: "Keep #25.",
			Summary:          "Consolidate #24 into #25.",
		}
		be3.endRound(jobs3[0], "done", "", map[string]any{"structured": dec, "pushed": false})
		jobs3After := overlapReconcileJobs(t, be3)
		if len(jobs3After) != 2 {
			t.Fatalf("expected Stage-2 job, got %d", len(jobs3After))
		}
		// Simulate runner deliver() + holdProtected: commits is populated, pushed is FALSE, held_all is TRUE!
		be3.endRound(jobs3After[1], "done", "", map[string]any{
			"structured": dec,
			"pushed":     false,
			"commits":    []string{"local-unpushed-sha"},
			"held_all":   true,
			"held_patch": "diff --git a/.github/workflows/ci.yml ...",
		})
		if be3.pr(24).SupersededAt != nil {
			t.Fatal("CRITICAL REGRESSION: PR #24 was superseded even though holdProtected prevented pushing keep_pr!")
		}
		ovs3, err := be3.s.ListPROverlaps(be3.ctx, be3.admin, be3.pr(24).ID)
		if err != nil || len(ovs3) != 1 || ovs3[0].Status != PROverlapStatusNeedsPerson {
			t.Fatalf("expected needs_person on held_all consolidation, got %+v err=%v", ovs3, err)
		}
	})
}

// TestPROverlapKeepSeparateEscalateAndDismiss verifies keep_separate ordering,
// escalate filing a request, and DismissPROverlap cancelling queued work.
func TestPROverlapKeepSeparateEscalateAndDismiss(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	diff := `diff --git a/internal/core/alpha.go b/internal/core/alpha.go
--- a/internal/core/alpha.go
+++ b/internal/core/alpha.go
@@ -1,3 +1,4 @@ package core
+var a = 1
`
	setOverlapDiff(be, "30aaa", diff)
	setOverlapDiff(be, "31bbb", diff)

	be.pullHook("opened", ForgePR{
		Number: 30, Title: "PR 30", Author: "claude",
		Body:    "PR 30\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-30", HeadRepo: "me/app", HeadSHA: "30aaa", State: "open",
	})
	be.s.Wait()
	be.pullHook("opened", ForgePR{
		Number: 31, Title: "PR 31", Author: "claude",
		Body:    "PR 31\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-31", HeadRepo: "me/app", HeadSHA: "31bbb", State: "open",
	})
	be.s.Wait()

	ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, be.pr(30).ID)
	if err != nil || len(ovs) != 1 || ovs[0].RunnerJobID == 0 {
		t.Fatalf("expected 1 queued overlap, got %+v err=%v", ovs, err)
	}
	jobID := ovs[0].RunnerJobID

	// Finish with escalate -> status needs_person + human request filed!
	be.endRound(jobID, "done", "", map[string]any{
		"structured": PROverlapDecision{
			Action:           PROverlapActionEscalate,
			GoalAlignment:    "Both PRs choose conflicting storage designs.",
			ArchitecturePlan: "Needs owner choice between SQLite column vs JSON blob.",
			Summary:          "Conflicting schema directions",
			NeedsHumanReason: "Storage layout decision cannot be reversed after migration.",
		},
		"pushed": false,
	})
	ovEsc, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if ovEsc.Status != PROverlapStatusNeedsPerson || ovEsc.RequestID == 0 {
		t.Fatalf("expected needs_person with RequestID, got %+v", ovEsc)
	}

	// Test DismissPROverlap on a fresh isolated pair.
	t.Run("dismiss_cancels_and_stays_dismissed", func(t *testing.T) {
		be2 := newOverlapEnv(t)
		be2.runnerOnline()
		setOverlapDiff(be2, "40aaa", diff)
		setOverlapDiff(be2, "41bbb", diff)
		be2.pullHook("opened", ForgePR{
			Number: 40, Title: "PR 40", Author: "claude",
			Body:    "PR 40\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
			BaseRef: "main", HeadRef: "feat-40", HeadRepo: "me/app", HeadSHA: "40aaa", State: "open",
		})
		be2.s.Wait()
		be2.pullHook("opened", ForgePR{
			Number: 41, Title: "PR 41", Author: "claude",
			Body:    "PR 41\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
			BaseRef: "main", HeadRef: "feat-41", HeadRepo: "me/app", HeadSHA: "41bbb", State: "open",
		})
		be2.s.Wait()
		ovs2, err := be2.s.ListPROverlaps(be2.ctx, be2.admin, be2.pr(40).ID)
		if err != nil || len(ovs2) != 1 {
			t.Fatalf("expected 1 overlap on fresh pair, got %+v err=%v", ovs2, err)
		}
		dismissed, err := be2.s.DismissPROverlap(be2.ctx, be2.admin, ovs2[0].ID, "intentional parallel test")
		if err != nil {
			t.Fatal(err)
		}
		if dismissed.Status != PROverlapStatusDismissed {
			t.Fatalf("expected dismissed status, got %q", dismissed.Status)
		}
		// Re-checking on same heads stays dismissed (no new job queued).
		jobsBefore := len(overlapReconcileJobs(t, be2))
		_, err = be2.s.DetectPROverlaps(be2.ctx, be2.pr(40).ID)
		if err != nil {
			t.Fatal(err)
		}
		if jobsAfter := len(overlapReconcileJobs(t, be2)); jobsAfter != jobsBefore {
			t.Errorf("dismissed overlap re-queued job on unchanged heads: %d -> %d", jobsBefore, jobsAfter)
		}
	})
}

// TestPROverlapQuotaAwareFallbackToNonClaudeCLI verifies that:
//  1. When ONLY Claude is online and Claude is under an active quota hold,
//     dispatch defers with next_retry_at set to the quota hold's retryAfter
//     instead of enqueuing a Claude job (c11099).
//  2. When Claude is quota-held and a non-Claude runner (codex) is online,
//     reconciliation picks the non-Claude CLI.
//  3. When ONLY Claude is online and NOT quota-held, reconciliation dispatches
//     on Claude.
func TestPROverlapQuotaAwareFallbackToNonClaudeCLI(t *testing.T) {
	diff := `diff --git a/internal/core/beta.go b/internal/core/beta.go
--- a/internal/core/beta.go
+++ b/internal/core/beta.go
@@ -1,2 +1,3 @@ package core
+var b = 2
`
	openPair := func(be *bsEnv, nA, nB int, shaA, shaB string) {
		setOverlapDiff(be, shaA, diff)
		setOverlapDiff(be, shaB, diff)
		for _, p := range []ForgePR{
			{Number: nA, Title: fmt.Sprintf("PR %d", nA), HeadRef: fmt.Sprintf("feat-%d", nA), HeadSHA: shaA},
			{Number: nB, Title: fmt.Sprintf("PR %d", nB), HeadRef: fmt.Sprintf("feat-%d", nB), HeadSHA: shaB},
		} {
			p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
			p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			be.pullHook("opened", p)
			be.s.Wait()
		}
	}

	t.Run("claude_only_quota_held_defers_with_retry_after", func(t *testing.T) {
		be := newOverlapEnv(t)
		now := time.Date(2026, 12, 15, 16, 0, 0, 0, time.UTC)
		be.setClock(now)
		yes := true
		be.runner(be.admin, "claude-only-box", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
		})
		seedClaudeOverPace(t, be.s, be.admin.User.ID, now)
		hold, err := be.s.claudeQuotaHoldFor(be.ctx, be.s.db.R, be.admin.User.ID, be.p.ID)
		if err != nil || hold == nil || !hold.Until.After(now) {
			t.Fatalf("expected active Claude quota hold, got hold=%+v err=%v", hold, err)
		}

		openPair(be, 50, 51, "50aaa", "51bbb")
		if got := overlapReconcileJobs(t, be); len(got) != 0 {
			t.Fatalf("c11099: enqueued %d job(s) despite active Claude quota hold", len(got))
		}
		ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, be.pr(50).ID)
		if err != nil || len(ovs) != 1 {
			t.Fatalf("ListPROverlaps: err=%v len=%d", err, len(ovs))
		}
		if ovs[0].Status != PROverlapStatusDetected {
			t.Fatalf("status = %q, want detected", ovs[0].Status)
		}
		wantRetry := hold.Until.Truncate(time.Millisecond)
		if cap := now.Add(prReconcileAssessDeferMax); wantRetry.After(cap) {
			wantRetry = cap
		}
		if ovs[0].NextRetryAt == nil || !ovs[0].NextRetryAt.Equal(wantRetry) {
			t.Fatalf("c11099: next_retry_at = %v, want %v (hold Until %v capped by %v)", ovs[0].NextRetryAt, wantRetry, hold.Until, prReconcileAssessDeferMax)
		}

		// Advancing past prReconcileAssessDeferMax transitions the deferred row
		// to failed instead of leaving a hours/days-long quota-hold zombie.
		be.setClock(now.Add(prReconcileAssessDeferMax + time.Minute))
		be.s.CheckPROverlaps(be.ctx)
		be.s.Wait()
		ovsAfter, err := be.s.ListPROverlaps(be.ctx, be.admin, be.pr(50).ID)
		if err != nil || len(ovsAfter) != 1 {
			t.Fatalf("ListPROverlaps after defer cap: err=%v len=%d", err, len(ovsAfter))
		}
		if ovsAfter[0].Status != PROverlapStatusFailed {
			t.Fatalf("after prReconcileAssessDeferMax: status = %q, want %q (note=%q)", ovsAfter[0].Status, PROverlapStatusFailed, ovsAfter[0].OutcomeNote)
		}
	})

	t.Run("claude_quota_held_falls_back_to_codex", func(t *testing.T) {
		be := newOverlapEnv(t)
		now := time.Date(2026, 12, 15, 16, 0, 0, 0, time.UTC)
		be.setClock(now)
		yes := true
		be.runner(be.admin, "codex-box", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{
				{Name: "claude", Version: "2.1", SignedIn: &yes},
				{Name: "codex", Version: "1.0", SignedIn: &yes},
			}
		})
		seedClaudeOverPace(t, be.s, be.admin.User.ID, now)
		openPair(be, 52, 53, "52aaa", "53bbb")
		jobs := overlapReconcileJobs(t, be)
		if len(jobs) != 1 {
			t.Fatalf("expected 1 reconcile job, got %d", len(jobs))
		}
		if aj := overlapJobInput(t, be, jobs[0]); aj.CLI != "codex" {
			t.Fatalf("reconcile CLI = %q, want codex", aj.CLI)
		}
	})

	t.Run("claude_only_without_quota_hold_dispatches", func(t *testing.T) {
		be := newOverlapEnv(t)
		yes := true
		be.runner(be.admin, "claude-free-box", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
		})
		openPair(be, 54, 55, "54aaa", "55bbb")
		jobs := overlapReconcileJobs(t, be)
		if len(jobs) != 1 {
			t.Fatalf("expected 1 reconcile job on claude when unheld, got %d", len(jobs))
		}
		if aj := overlapJobInput(t, be, jobs[0]); aj.CLI != "claude" {
			t.Fatalf("reconcile CLI = %q, want claude", aj.CLI)
		}
	})
}

// TestPROverlapPromptVisibilityWP2352 verifies that reconciliation passes an
// agent-marked actor to humanPromptFor (WP-2352) so another user's private
// session_human_prompts never leak into an agent prompt, while the runner
// owner's own prompt IS injected.
func TestPROverlapPromptVisibilityWP2352(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	// Create a second non-admin user (alice) in the project.
	alice, err := be.s.CreateUser(be.ctx, be.admin, CreateUserInput{Username: "alice", Email: "alice@example.com", Password: "correct-horse-battery"})
	if err != nil {
		t.Fatal(err)
	}
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, alice.Email, "editor"); err != nil {
		t.Fatal(err)
	}

	issOwner, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Type: "task", Title: "Owner task"})
	if err != nil {
		t.Fatal(err)
	}
	issAlice, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Type: "task", Title: "Alice task"})
	if err != nil {
		t.Fatal(err)
	}

	// Owner's own human prompt -> allowed for owner's agent.
	hpOwner, err := be.s.db.W.ExecContext(be.ctx,
		`INSERT INTO session_human_prompts(user_id, harness, body, body_sha256, original_len, origin, created_at)
		 VALUES (?, 'claude', 'OWNER_OWN_PROMPT_VISIBLE', 'sha-owner', 24, 'interactive', ?)`,
		be.admin.User.ID, be.s.nowMS())
	if err != nil {
		t.Fatal(err)
	}
	hpOwnerID, _ := hpOwner.LastInsertId()
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE issues SET human_prompt_id = ? WHERE id = ?`, hpOwnerID, issOwner.ID); err != nil {
		t.Fatal(err)
	}

	// Alice's private human prompt -> MUST NOT be injected into owner's agent prompt!
	hpAlice, err := be.s.db.W.ExecContext(be.ctx,
		`INSERT INTO session_human_prompts(user_id, harness, body, body_sha256, original_len, origin, created_at)
		 VALUES (?, 'claude', 'ALICE_SECRET_PRIVATE_PROMPT', 'sha-alice', 27, 'interactive', ?)`,
		alice.ID, be.s.nowMS())
	if err != nil {
		t.Fatal(err)
	}
	hpAliceID, _ := hpAlice.LastInsertId()
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE issues SET human_prompt_id = ? WHERE id = ?`, hpAliceID, issAlice.ID); err != nil {
		t.Fatal(err)
	}

	diff := `diff --git a/internal/core/privacy.go b/internal/core/privacy.go
--- a/internal/core/privacy.go
+++ b/internal/core/privacy.go
@@ -1,3 +1,4 @@ package core
+var secret = 1
`
	setOverlapDiff(be, "60aaa", diff)
	setOverlapDiff(be, "61bbb", diff)
	be.pullHook("opened", ForgePR{
		Number: 60, Title: "PR 60", Author: "claude",
		Body:    "PR 60\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-60", HeadRepo: "me/app", HeadSHA: "60aaa", State: "open",
	})
	be.s.Wait()
	linkPRToIssue(t, be, issOwner.ID, be.pr(60))

	be.pullHook("opened", ForgePR{
		Number: 61, Title: "PR 61", Author: "claude",
		Body:    "PR 61\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-61", HeadRepo: "me/app", HeadSHA: "61bbb", State: "open",
	})
	be.s.Wait()
	linkPRToIssue(t, be, issAlice.ID, be.pr(61))

	ovs, err := be.s.TriggerPROverlapCheck(be.ctx, be.admin, be.pr(61).ID)
	be.s.Wait()
	if err != nil || len(ovs) != 1 || ovs[0].RunnerJobID == 0 {
		t.Fatalf("expected 1 queued overlap, got %+v err=%v", ovs, err)
	}
	aj := overlapJobInput(t, be, ovs[0].RunnerJobID)
	if !strings.Contains(aj.Prompt, "OWNER_OWN_PROMPT_VISIBLE") {
		t.Error("expected runner owner's own human prompt to be injected")
	}
	// c10899: positively assert that Alice's issue WAS loaded into the rebuilt
	// prompt so the negative privacy check below cannot pass vacuously.
	if !strings.Contains(aj.Prompt, issAlice.Key) || !strings.Contains(aj.Prompt, issAlice.Title) {
		t.Fatalf("expected Alice's linked issue (%s / %q) to be loaded in prompt so privacy filtering is actually exercised", issAlice.Key, issAlice.Title)
	}
	if strings.Contains(aj.Prompt, "ALICE_SECRET_PRIVATE_PROMPT") {
		t.Fatal("WP-2352 VIOLATION: another user's private session_human_prompt leaked into agent reconciliation prompt!")
	}
}

// TestPROverlapLiveSessionDeferralAndClaimGuard verifies that:
//  1. liveSessionOnPRQ works when b == nil and defers overlap dispatch while an
//     interactive session is actively working on either PR's branch.
//  2. reconcileJobLiveSessionQ prevents claiming a queued Stage-2 push job while
//     a live interactive session is active on the target PR's branch.
func TestPROverlapLiveSessionDeferralAndClaimGuard(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()
	runners, err := be.s.ownerRunners(be.ctx, be.admin.User.ID)
	if err != nil || len(runners) == 0 {
		t.Fatalf("ownerRunners: %v len=%d", err, len(runners))
	}
	r := runners[0]

	diff := `diff --git a/internal/core/live.go b/internal/core/live.go
--- a/internal/core/live.go
+++ b/internal/core/live.go
@@ -1,3 +1,4 @@ package core
+var live = true
`
	setOverlapDiff(be, "70aaa", diff)
	setOverlapDiff(be, "71bbb", diff)

	be.pullHook("opened", ForgePR{
		Number: 70, Title: "PR 70", Author: "claude",
		Body:    "PR 70\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-70", HeadRepo: "me/app", HeadSHA: "70aaa", State: "open",
	})
	be.s.Wait()

	// Start a live interactive session working on branch feat-70!
	now := be.s.nowMS()
	sessRes, err := be.s.db.W.ExecContext(be.ctx,
		`INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, repo, branch, project_id, state, started_at, last_seen_at)
		 VALUES (?, 'devbox', 'sess-live-70', 'claude', 'claude', 'me/app', 'feat-70', ?, 'working', ?, ?)`,
		be.admin.User.ID, be.p.ID, now, now)
	if err != nil {
		t.Fatal(err)
	}
	sessID, _ := sessRes.LastInsertId()

	be.pullHook("opened", ForgePR{
		Number: 71, Title: "PR 71", Author: "claude",
		Body:    "PR 71\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-71", HeadRepo: "me/app", HeadSHA: "71bbb", State: "open",
	})
	be.s.Wait()

	// Overlap must be detected, NOT queued, and deferred to the live session!
	ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, be.pr(70).ID)
	if err != nil || len(ovs) != 1 {
		t.Fatalf("expected 1 overlap, got %+v err=%v", ovs, err)
	}
	if ovs[0].RunnerJobID != 0 {
		t.Fatalf("expected overlap dispatch to defer to live session, but queued job %d", ovs[0].RunnerJobID)
	}
	if !strings.Contains(ovs[0].OutcomeNote, "live session") {
		t.Errorf("expected live-session deferral note, got %q", ovs[0].OutcomeNote)
	}

	// Now enqueue a Stage-2 push job directly while the live session is active on
	// feat-70 and verify ClaimRunnerJob refuses to hand it out until session ends!
	rawPush, _ := json.Marshal(AgentJob{
		CLI: assessorCLI, Model: assessorModel, Prompt: "apply", Repo: "https://github.com/me/app.git",
		Base: "feat-70", Branch: "feat-70", Target: "feat-71", Push: true, Permission: AgentEditRun,
	})
	j, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAgent, OwnerID: be.admin.User.ID, ProjectID: be.p.ID,
		Input: rawPush, Source: prReconcileSource, SourceID: ovs[0].ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps SET status = 'applying', stage = 'apply', target_pr_id = ?, runner_job_id = ? WHERE id = ?`,
		be.pr(70).ID, j.ID, ovs[0].ID); err != nil {
		t.Fatal(err)
	}
	claimed, err := be.s.claimRunnerJob(be.ctx, be.admin, r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if claimed != nil {
		t.Fatalf("expected claimRunnerJob to defer Stage-2 push job while live session is active, but claimed job %d", claimed.ID)
	}

	// c10892: the queue says what the deferred job waits for, and doesn't count
	// it as ahead of a job that will be claimed before it.
	later, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAgent, OwnerID: be.admin.User.ID, ProjectID: be.p.ID, Input: rawPush,
	})
	if err != nil {
		t.Fatal(err)
	}
	overlapRunners, err := be.s.ownerRunners(be.ctx, be.admin.User.ID)
	if err != nil || len(overlapRunners) == 0 {
		t.Fatalf("ownerRunners: %v, %d", err, len(overlapRunners))
	}
	queued := func(id int64) (why string, ahead int) {
		t.Helper()
		info, err := scanJob(be.s.db.R.QueryRowContext(be.ctx, `SELECT `+jobCols+` FROM runner_jobs j LEFT JOIN users cu ON cu.id = j.created_by WHERE j.id = ?`, id))
		if err != nil {
			t.Fatal(err)
		}
		if ahead, err = be.s.jobsAhead(be.ctx, info, overlapRunners); err != nil {
			t.Fatal(err)
		}
		return be.s.queuedWhy(be.ctx, info), ahead
	}
	if why, _ := queued(j.ID); !strings.Contains(why, "agent session working on the branch this reconciliation pushes to") {
		t.Errorf("deferred Stage-2 push job waits for %q, want the live session", why)
	}
	if why, ahead := queued(later.ID); ahead != 0 || !strings.Contains(why, "This job is next.") {
		t.Errorf("deferred Stage-2 push job counts as ahead of a later job: %d, %q", ahead, why)
	}

	// End the live session -> claimRunnerJob can now claim the Stage-2 job!
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE agent_sessions SET state = 'ended', ended_at = ? WHERE id = ?`, now, sessID); err != nil {
		t.Fatal(err)
	}
	if why, _ := queued(j.ID); strings.Contains(why, "agent session") {
		t.Errorf("Stage-2 push job with no live session waits for %q", why)
	}
	if _, ahead := queued(later.ID); ahead != 1 {
		t.Errorf("jobs ahead of the later job = %d, want the Stage-2 push job", ahead)
	}
	claimed2, err := be.s.claimRunnerJob(be.ctx, be.admin, r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if claimed2 == nil || claimed2.ID != j.ID {
		t.Fatalf("expected claimRunnerJob to claim job %d after live session ended, got %+v", j.ID, claimed2)
	}
}

// TestPROverlapStackNoLoopAndRelationRetrigger verifies:
//  1. A Stage-2 push records the new pushed SHA on pr_overlaps so the resulting
//     push webhook does NOT re-trigger an infinite reconciliation loop.
//  2. Adding an explicit follows relation via AddRelation (EvIssueUpdated/relation)
//     re-triggers overlap reconciliation even on a previously keep_separate pair.
func TestPROverlapStackNoLoopAndRelationRetrigger(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	diff := `diff --git a/internal/core/loop.go b/internal/core/loop.go
--- a/internal/core/loop.go
+++ b/internal/core/loop.go
@@ -1,3 +1,4 @@ package core
+var loop = 1
`
	setOverlapDiff(be, "80aaa", diff)
	setOverlapDiff(be, "81bbb", diff)
	setOverlapDiff(be, "81stacked", diff)

	be.pullHook("opened", ForgePR{
		Number: 80, Title: "PR 80", Author: "claude",
		Body:    "PR 80\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-80", HeadRepo: "me/app", HeadSHA: "80aaa", State: "open",
	})
	be.s.Wait()
	be.pullHook("opened", ForgePR{
		Number: 81, Title: "PR 81", Author: "claude",
		Body:    "PR 81\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-81", HeadRepo: "me/app", HeadSHA: "81bbb", State: "open",
	})
	be.s.Wait()

	jobs := overlapReconcileJobs(t, be)
	if len(jobs) != 1 {
		t.Fatalf("expected 1 Stage-1 job, got %d", len(jobs))
	}
	dec := PROverlapDecision{
		Action:           PROverlapActionStack,
		ParentPRNumber:   80,
		ChildPRNumber:    81,
		GoalAlignment:    "Stack #81 onto #80 to reconcile loop.go safely.",
		ArchitecturePlan: "Update #81 to share helper pattern.",
		Summary:          "Stack #81 onto #80.",
	}
	be.endRound(jobs[0], "done", "", map[string]any{"structured": dec, "pushed": false})
	jobs2 := overlapReconcileJobs(t, be)
	if len(jobs2) != 2 {
		t.Fatalf("expected Stage-2 stack job, got %d jobs", len(jobs2))
	}
	dec.ImplementedOnBranch = "feat-81"
	dec.ConflictsResolved = true
	be.endRound(jobs2[1], "done", "", map[string]any{
		"structured": dec,
		"pushed":     true,
		"commit":     "81stacked",
		"commits":    []string{"81stacked"},
	})

	// Push webhook arrives for the commit we just pushed ("81stacked") -> MUST NOT re-trigger!
	be.pullHook("synchronize", ForgePR{
		Number: 81, Title: "PR 81", Author: "claude",
		Body:    "PR 81\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "feat-80", HeadRef: "feat-81", HeadRepo: "me/app", HeadSHA: "81stacked", State: "open",
	})
	be.s.Wait()
	if got := len(overlapReconcileJobs(t, be)); got != 2 {
		t.Fatalf("INFINITE LOOP REGRESSION: push webhook for reconciled SHA re-triggered job (%d -> %d)", 2, got)
	}
	// c10947: Verify the persisted row actually recorded "81stacked" (not just
	// skipped because #81 is stacked): even if the pair were still unstacked on
	// "main", the recorded pushed SHA prevents re-triggering on the same commit.
	var storedLow, storedHigh string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT low_head_sha, high_head_sha FROM pr_overlaps LIMIT 1`).Scan(&storedLow, &storedHigh); err != nil {
		t.Fatal(err)
	}
	if storedHigh != "81stacked" && storedLow != "81stacked" {
		t.Fatalf("c10947: pushed SHA 81stacked was not persisted on pr_overlaps (low=%q high=%q)", storedLow, storedHigh)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'main' WHERE id = ?`, be.pr(81).ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.DetectPROverlaps(be.ctx, be.pr(81).ID); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	if got := len(overlapReconcileJobs(t, be)); got != 2 {
		t.Fatalf("c10947: unstacked detection with persisted pushed SHA re-triggered job (%d -> %d)", 2, got)
	}

	// Subtest: adding an explicit follows relation via AddRelation re-triggers a
	// previously keep_separate (StatusResolved) pair on unchanged heads!
	t.Run("add_relation_retriggers_resolved_overlap", func(t *testing.T) {
		be2 := newOverlapEnv(t)
		be2.runnerOnline()
		iss82, err := be2.s.CreateIssue(be2.ctx, be2.admin, IssueInput{Project: be2.p.Key, Type: "task", Title: "Task 82"})
		if err != nil {
			t.Fatal(err)
		}
		iss83, err := be2.s.CreateIssue(be2.ctx, be2.admin, IssueInput{Project: be2.p.Key, Type: "task", Title: "Task 83"})
		if err != nil {
			t.Fatal(err)
		}
		setOverlapDiff(be2, "82aaa", diff)
		setOverlapDiff(be2, "83bbb", diff)
		be2.pullHook("opened", ForgePR{
			Number: 82, Title: "PR 82", Author: "claude",
			Body:    "PR 82\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
			BaseRef: "main", HeadRef: "feat-82", HeadRepo: "me/app", HeadSHA: "82aaa", State: "open",
		})
		be2.s.Wait()
		linkPRToIssue(t, be2, iss82.ID, be2.pr(82))
		be2.pullHook("opened", ForgePR{
			Number: 83, Title: "PR 83", Author: "claude",
			Body:    "PR 83\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
			BaseRef: "main", HeadRef: "feat-83", HeadRepo: "me/app", HeadSHA: "83bbb", State: "open",
		})
		be2.s.Wait()
		linkPRToIssue(t, be2, iss83.ID, be2.pr(83))

		j1 := overlapReconcileJobs(t, be2)
		if len(j1) != 1 {
			t.Fatalf("expected 1 initial job, got %d", len(j1))
		}
		be2.endRound(j1[0], "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action:           PROverlapActionKeepSeparate,
				GoalAlignment:    "Independent for now.",
				ArchitecturePlan: "No relation declared.",
				Summary:          "Keep separate.",
			},
			"pushed": false,
		})
		ovsBefore, err := be2.s.ListPROverlaps(be2.ctx, be2.admin, be2.pr(82).ID)
		if err != nil || len(ovsBefore) != 1 || ovsBefore[0].Status != PROverlapStatusResolved {
			t.Fatalf("expected StatusResolved after keep_separate, got %+v err=%v", ovsBefore, err)
		}

		// Now declare iss83 follows iss82 via AddRelation -> EvIssueUpdated/relation
		// must wake overlap detection and re-queue reconciliation!
		if err := be2.s.AddRelation(be2.ctx, be2.admin, iss83.Key, "follows", iss82.Key); err != nil {
			t.Fatal(err)
		}
		be2.s.Wait()
		j2 := overlapReconcileJobs(t, be2)
		if len(j2) != 2 {
			t.Fatalf("expected AddRelation (EvIssueUpdated) to re-trigger reconciliation on resolved pair, got %d jobs", len(j2))
		}
	})
}

// TestPROverlapStaleCancelRecoveryAndStageApplyRetries verifies:
//  1. A stale cancelled job (runner_job_id != jobID) cannot clobber its replacement.
//  2. CheckPROverlaps recovers a finished runner_job whose finish event was missed
//     and retries a deferred StageApply row even when attempts == 3.
func TestPROverlapStaleCancelRecoveryAndStageApplyRetries(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	diff := `diff --git a/internal/core/recov.go b/internal/core/recov.go
--- a/internal/core/recov.go
+++ b/internal/core/recov.go
@@ -1,3 +1,4 @@ package core
+var r = 1
`
	setOverlapDiff(be, "90aaa", diff)
	setOverlapDiff(be, "91bbb", diff)
	be.pullHook("opened", ForgePR{
		Number: 90, Title: "PR 90", Author: "claude",
		Body:    "PR 90\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-90", HeadRepo: "me/app", HeadSHA: "90aaa", State: "open",
	})
	be.s.Wait()
	be.pullHook("opened", ForgePR{
		Number: 91, Title: "PR 91", Author: "claude",
		Body:    "PR 91\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-91", HeadRepo: "me/app", HeadSHA: "91bbb", State: "open",
	})
	be.s.Wait()

	ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, be.pr(90).ID)
	if err != nil || len(ovs) != 1 || ovs[0].RunnerJobID == 0 {
		t.Fatalf("expected 1 queued overlap, got %+v err=%v", ovs, err)
	}
	oldJobID := ovs[0].RunnerJobID

	// Force a replacement job on the overlap record, then invoke handleReconcileJobFinished
	// for oldJobID as if its cancellation arrived late -> must NOT clobber the active replacement!
	rawNew, _ := json.Marshal(AgentJob{CLI: assessorCLI, Model: assessorModel, Prompt: "new", Repo: "https://github.com/me/app.git", Base: "feat-91", ReadOnly: true, Permission: AgentRead})
	newJob, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAgent, OwnerID: be.admin.User.ID, ProjectID: be.p.ID, Input: rawNew, Source: prReconcileSource, SourceID: ovs[0].ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps SET runner_job_id = ?, status = 'queued' WHERE id = ?`, newJob.ID, ovs[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'cancelled' WHERE id = ?`, oldJobID); err != nil {
		t.Fatal(err)
	}
	be.s.handleReconcileJobFinished(be.ctx, oldJobID)
	ovAfterStale, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if ovAfterStale.Status != PROverlapStatusQueued || ovAfterStale.RunnerJobID != newJob.ID {
		t.Fatalf("stale cancelled job clobbered replacement: got status=%q job=%d, want queued/%d", ovAfterStale.Status, ovAfterStale.RunnerJobID, newJob.ID)
	}

	// Simulate missed finish event on newJob (runner_jobs marked done in DB without event)
	// -> CheckPROverlaps recovery pass must process it and advance to Stage 2!
	decJSON, _ := json.Marshal(map[string]any{
		"structured": PROverlapDecision{
			Action:           PROverlapActionStack,
			ParentPRNumber:   90,
			ChildPRNumber:    91,
			GoalAlignment:    "Stack #91 on #90.",
			ArchitecturePlan: "Integrate #90 into #91.",
			Summary:          "Stack #91 onto #90.",
		},
		"pushed": false,
	})
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'done', result = ? WHERE id = ?`, string(decJSON), newJob.ID); err != nil {
		t.Fatal(err)
	}
	be.s.CheckPROverlaps(be.ctx)
	be.s.Wait()
	ovRecovered, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if ovRecovered.Stage != proverlap.StageApply || ovRecovered.Status != PROverlapStatusApplying {
		t.Fatalf("expected CheckPROverlaps to recover missed finish event into StageApply, got status=%q stage=%q", ovRecovered.Status, ovRecovered.Stage)
	}

	// Simulate a deferred StageApply retry at attempts == 3 (would have deadlocked under
	// flat cap 3; must retry cleanly under stage-aware cap 5)!
	past := be.s.now().Add(-time.Minute).UnixMilli()
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps SET status = 'applying', stage = 'apply', runner_job_id = NULL, attempts = 3, next_retry_at = ? WHERE id = ?`, past, ovs[0].ID); err != nil {
		t.Fatal(err)
	}
	be.s.CheckPROverlaps(be.ctx)
	be.s.Wait()
	ovRetried, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if ovRetried.RunnerJobID == 0 || ovRetried.Attempts != 4 {
		t.Fatalf("expected CheckPROverlaps to dispatch StageApply retry at attempts=3 -> 4, got job=%d attempts=%d", ovRetried.RunnerJobID, ovRetried.Attempts)
	}
}

// TestPROverlapPushDuringRunningAssessmentRequeuesFreshHeads verifies that when
// a PR receives a new push while StageAssess is already running:
//  1. The running job's snapshot SHAs are preserved on pr_overlaps.
//  2. When the in-flight assessment finishes (even with keep_separate), its stale
//     decision is discarded instead of marking the new heads resolved.
//  3. A fresh assessment job is automatically scheduled for the new heads.
func TestPROverlapPushDuringRunningAssessmentRequeuesFreshHeads(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	diff1 := `diff --git a/internal/core/stale.go b/internal/core/stale.go
--- a/internal/core/stale.go
+++ b/internal/core/stale.go
@@ -10,4 +10,5 @@ package core
+var v1 = 1
`
	diff2 := `diff --git a/internal/core/stale.go b/internal/core/stale.go
--- a/internal/core/stale.go
+++ b/internal/core/stale.go
@@ -10,4 +10,6 @@ package core
+var v2 = 2
`
	setOverlapDiff(be, "101aaa", diff1)
	setOverlapDiff(be, "102bbb", diff1)
	setOverlapDiff(be, "101ccc", diff2)

	be.pullHook("opened", ForgePR{
		Number: 101, Title: "PR 101", Author: "claude",
		Body:    "PR 101\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-101", HeadRepo: "me/app", HeadSHA: "101aaa", State: "open",
	})
	be.s.Wait()
	be.pullHook("opened", ForgePR{
		Number: 102, Title: "PR 102", Author: "claude",
		Body:    "PR 102\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-102", HeadRepo: "me/app", HeadSHA: "102bbb", State: "open",
	})
	be.s.Wait()

	ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, be.pr(101).ID)
	if err != nil || len(ovs) != 1 || ovs[0].RunnerJobID == 0 {
		t.Fatalf("expected 1 queued overlap, got %+v err=%v", ovs, err)
	}
	firstJobID := ovs[0].RunnerJobID

	// Mark the assessment job as actively running.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, firstJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps SET status = ? WHERE id = ?`, PROverlapStatusRunning, ovs[0].ID); err != nil {
		t.Fatal(err)
	}

	// Push a brand-new commit to PR #101 while the assessment job is running.
	be.pullHook("synchronize", ForgePR{
		Number: 101, Title: "PR 101", Author: "claude",
		Body:    "PR 101\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-101", HeadRepo: "me/app", HeadSHA: "101ccc", State: "open",
	})
	be.s.Wait()

	// While still running, the record keeps the in-flight snapshot SHA and running status.
	mid, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if mid.Status != PROverlapStatusRunning || mid.LowHeadSHA != "101aaa" {
		t.Fatalf("expected running overlap to keep snapshot SHA 101aaa while in flight, got status=%q lowSHA=%q", mid.Status, mid.LowHeadSHA)
	}

	// Now the stale assessment finishes and recommends keep_separate for the old code.
	decJSON, _ := json.Marshal(map[string]any{
		"structured": PROverlapDecision{
			Action:           PROverlapActionKeepSeparate,
			GoalAlignment:    "Old commits did not conflict.",
			ArchitecturePlan: "None needed.",
			Summary:          "Keep separate based on old code.",
		},
		"pushed": false,
	})
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'done', result = ? WHERE id = ?`, string(decJSON), firstJobID); err != nil {
		t.Fatal(err)
	}
	be.s.handleReconcileJobFinished(be.ctx, firstJobID)
	be.s.Wait()

	after, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != PROverlapStatusQueued || after.Stage != proverlap.StageAssess {
		t.Fatalf("expected fresh queued StageAssess for new heads, got status=%q stage=%q note=%q", after.Status, after.Stage, after.OutcomeNote)
	}
	if after.LowHeadSHA != "101ccc" || after.HighHeadSHA != "102bbb" {
		t.Fatalf("expected updated heads (101ccc, 102bbb), got (%q, %q)", after.LowHeadSHA, after.HighHeadSHA)
	}
	if after.RunnerJobID == 0 || after.RunnerJobID == firstJobID {
		t.Fatalf("expected a new runner job id != %d, got %d", firstJobID, after.RunnerJobID)
	}
}

// TestPROverlapPushToClosePRDuringConsolidateApplyDoesNotSupersede verifies that
// if closePR receives new commits while StageApply consolidation is running on
// keepPR, Waypoint refuses to supersede closePR and immediately re-checks.
func TestPROverlapPushToClosePRDuringConsolidateApplyDoesNotSupersede(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()
	be.sharedLogins()

	diff := `diff --git a/internal/core/cons_race.go b/internal/core/cons_race.go
--- a/internal/core/cons_race.go
+++ b/internal/core/cons_race.go
@@ -1,3 +1,5 @@ package core
+var c = 1
`
	setOverlapDiff(be, "111aaa", diff)
	setOverlapDiff(be, "112bbb", diff)
	setOverlapDiff(be, "112ddd", diff)

	be.pullHook("opened", ForgePR{
		Number: 111, Title: "PR 111", Author: "claude",
		Body:    "PR 111\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-111", HeadRepo: "me/app", HeadSHA: "111aaa", State: "open",
	})
	be.s.Wait()
	be.pullHook("opened", ForgePR{
		Number: 112, Title: "PR 112", Author: "claude",
		Body:    "PR 112\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-112", HeadRepo: "me/app", HeadSHA: "112bbb", State: "open",
	})
	be.s.Wait()

	ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, be.pr(111).ID)
	if err != nil || len(ovs) != 1 || ovs[0].RunnerJobID == 0 {
		t.Fatalf("expected 1 queued overlap, got %+v err=%v", ovs, err)
	}
	assessJobID := ovs[0].RunnerJobID

	// Stage 1 decides to consolidate: keep #111, close #112.
	assessOut, _ := json.Marshal(map[string]any{
		"structured": PROverlapDecision{
			Action:           PROverlapActionConsolidate,
			KeepPRNumber:     111,
			ClosePRNumber:    112,
			GoalAlignment:    "Combine overlapping implementations.",
			ArchitecturePlan: "Combine #112 into #111.",
			Summary:          "Consolidate #112 into #111.",
		},
		"pushed": false,
	})
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'done', result = ? WHERE id = ?`, string(assessOut), assessJobID); err != nil {
		t.Fatal(err)
	}
	be.s.handleReconcileJobFinished(be.ctx, assessJobID)
	be.s.Wait()

	applying, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
	if err != nil || applying.Stage != proverlap.StageApply || applying.RunnerJobID == 0 {
		t.Fatalf("expected StageApply with job, got %+v err=%v", applying, err)
	}
	applyJobID := applying.RunnerJobID

	// Mark StageApply job as actively running, then push new commits to closePR (#112).
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, applyJobID); err != nil {
		t.Fatal(err)
	}
	be.pullHook("synchronize", ForgePR{
		Number: 112, Title: "PR 112", Author: "claude",
		Body:    "PR 112\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-112", HeadRepo: "me/app", HeadSHA: "112ddd", State: "open",
	})
	be.s.Wait()

	// Now StageApply finishes on #111 and pushes.
	applyOut, _ := json.Marshal(map[string]any{
		"structured": PROverlapDecision{
			Action:              PROverlapActionConsolidate,
			KeepPRNumber:        111,
			ClosePRNumber:       112,
			GoalAlignment:       "Combined.",
			ArchitecturePlan:    "Combined into #111.",
			Summary:             "Consolidated #112 into #111.",
			ImplementedOnBranch: "feat-111",
			ConflictsResolved:   true,
		},
		"pushed": true,
		"commit": "111eee",
	})
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'done', result = ? WHERE id = ?`, string(applyOut), applyJobID); err != nil {
		t.Fatal(err)
	}
	be.s.handleReconcileJobFinished(be.ctx, applyJobID)
	be.s.Wait()

	// closePR (#112) must NOT be closed/superseded because it received new commits mid-apply.
	// And because Stage 2 already pushed combined commits onto keepPR (#111) while
	// closePR (#112) moved and remained open on main, both PRs must stay merge-held
	// in needs_person with the pushed SHA recorded rather than dropping holds (5572.2).
	pr112 := be.pr(112)
	if pr112.SupersededAt != nil || pr112.State != "open" {
		t.Fatalf("PR #112 must stay open and unsuperseded after concurrent push, got state=%q superseded=%v", pr112.State, pr112.SupersededAt)
	}
	after, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != PROverlapStatusNeedsPerson || after.Stage != proverlap.StageApply || after.RequestID == 0 || after.LowHeadSHA != "111eee" || after.HighHeadSHA != "112ddd" {
		t.Fatalf("expected needs_person/apply with request and pushed/updated SHAs (111eee/112ddd), got status=%q stage=%q req=%d lowSHA=%q highSHA=%q",
			after.Status, after.Stage, after.RequestID, after.LowHeadSHA, after.HighHeadSHA)
	}
	if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(111)); err != nil || why == "" {
		t.Fatalf("keepPR #111 lost its merge hold: why=%q err=%v", why, err)
	}
	if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(112)); err != nil || why == "" {
		t.Fatalf("closePR #112 lost its merge hold: why=%q err=%v", why, err)
	}
}

// 5379.1: when every EditPRBase retry fails after the stage-2 push, the row must
// escalate to needs_person (with a request) rather than fail, so the child keeps
// its merge hold and the sweep never drops it with a raw UPDATE.
func TestPROverlapRetargetExhaustionEscalatesAndKeepsHold(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	diff := `diff --git a/internal/core/foo.go b/internal/core/foo.go
--- a/internal/core/foo.go
+++ b/internal/core/foo.go
@@ -10,4 +10,5 @@ func foo() {
+	x()
`
	setOverlapDiff(be, "10aaa", diff)
	setOverlapDiff(be, "11bbb", diff)
	setOverlapDiff(be, "m", diff)
	for _, p := range []ForgePR{
		{Number: 10, Title: "PR Ten", HeadRef: "feat-10", HeadSHA: "10aaa"},
		{Number: 11, Title: "PR Eleven", HeadRef: "feat-11", HeadSHA: "11bbb"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = p.Title + "\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}
	jobs := overlapReconcileJobs(t, be)
	if len(jobs) != 1 {
		t.Fatalf("expected 1 Stage-1 job, got %d", len(jobs))
	}
	dec := PROverlapDecision{
		Action: PROverlapActionStack, ParentPRNumber: 11, ChildPRNumber: 10,
		GoalAlignment: "g", ArchitecturePlan: "plan", Summary: "stack #10 onto #11",
	}
	be.endRound(jobs[0], "done", "", map[string]any{"structured": dec, "pushed": false})
	jobs = overlapReconcileJobs(t, be)
	if len(jobs) != 2 {
		t.Fatalf("expected Stage-2 job, got %d", len(jobs))
	}

	// The forge base slips back (someone retargeted it) and the forge now
	// refuses to move it again once the stage-2 push has landed.
	slipBase(t, be)
	be.sg.baseErr = errors.New("forge down")
	dec.ImplementedOnBranch = "feat-10"
	be.endRound(jobs[1], "done", "", map[string]any{"structured": dec, "pushed": true, "commit": "m", "commits": []string{"m"}})

	// The webhook for our own pushed commit syncs the PR head without resetting the row.
	be.pullHook("synchronize", ForgePR{
		Number: 10, Title: "PR Ten", Author: "claude",
		Body:    "PR Ten\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-10", HeadRepo: "me/app", HeadSHA: "m", State: "open",
	})
	be.s.Wait()
	var status, stage string
	for i := 0; i < prReconcileApplyMaxAttempts+2; i++ {
		// The post-push forge refresh can report the stacked base; keep the child unstacked locally.
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'main' WHERE id = ?`, be.pr(10).ID); err != nil {
			t.Fatal(err)
		}
		be.setClock(be.clockNow().Add(prReconcileRetryDelay + time.Minute))
		be.s.CheckPROverlaps(be.ctx)
		be.s.Wait()
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, stage FROM pr_overlaps LIMIT 1`).Scan(&status, &stage); err != nil {
			t.Fatal(err)
		}
		if status != PROverlapStatusApplying {
			break
		}
		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(10)); err != nil || why == "" {
			t.Fatalf("iteration %d: expected merge hold while retrying, got why=%q err=%v", i, why, err)
		}
	}
	if status != PROverlapStatusNeedsPerson {
		t.Fatalf("status after exhausted retarget retries = %q (stage %q), want needs_person", status, stage)
	}
	if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(10)); err != nil || why == "" {
		t.Fatalf("expected merge hold on #10 after escalation, got why=%q err=%v", why, err)
	}
	if got := overlapReconcileJobs(t, be); len(got) != 2 {
		t.Fatalf("retarget retries enqueued extra runner jobs: got %d, want 2", len(got))
	}
}

// TestPROverlapStackApplyRetargetFailureStaysRetryable pins that a forge
// retarget failure after the stage-2 push:
//  1. Parks the row in applying/retarget with pushedSHA recorded (5360.5).
//  2. Keeps mergeOverlapHold active while runner_job_id is NULL (5360.3).
//  3. Does not reset to Stage 1 when the push webhook for pushedSHA arrives (5360.5).
//  4. Retries ONLY EditPRBase on CheckPROverlaps and finalizes as reconciled
//     without enqueuing any additional runner job (5360.5).
func TestPROverlapStackApplyRetargetFailureStaysRetryable(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	diff := `diff --git a/internal/core/foo.go b/internal/core/foo.go
--- a/internal/core/foo.go
+++ b/internal/core/foo.go
@@ -10,4 +10,5 @@ func foo() {
+	x()
`
	setOverlapDiff(be, "10aaa", diff)
	setOverlapDiff(be, "11bbb", diff)
	setOverlapDiff(be, "m", diff)
	for _, p := range []ForgePR{
		{Number: 10, Title: "PR Ten", HeadRef: "feat-10", HeadSHA: "10aaa"},
		{Number: 11, Title: "PR Eleven", HeadRef: "feat-11", HeadSHA: "11bbb"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = p.Title + "\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}
	jobs := overlapReconcileJobs(t, be)
	if len(jobs) != 1 {
		t.Fatalf("expected 1 Stage-1 job, got %d", len(jobs))
	}
	dec := PROverlapDecision{
		Action: PROverlapActionStack, ParentPRNumber: 11, ChildPRNumber: 10,
		GoalAlignment: "g", ArchitecturePlan: "plan", Summary: "stack #10 onto #11",
	}
	be.endRound(jobs[0], "done", "", map[string]any{"structured": dec, "pushed": false})
	jobs = overlapReconcileJobs(t, be)
	if len(jobs) != 2 {
		t.Fatalf("expected Stage-2 job, got %d", len(jobs))
	}

	// The forge base slips back (someone retargeted it) and the forge now
	// refuses to move it again once the stage-2 push has landed.
	slipBase(t, be)
	be.sg.baseErr = errors.New("forge down")
	dec.ImplementedOnBranch = "feat-10"
	be.endRound(jobs[1], "done", "", map[string]any{"structured": dec, "pushed": true, "commit": "m", "commits": []string{"m"}})

	var status, stage, lowSHA string
	var retryAt sql.NullInt64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, stage, low_head_sha, next_retry_at FROM pr_overlaps LIMIT 1`).Scan(&status, &stage, &lowSHA, &retryAt); err != nil {
		t.Fatal(err)
	}
	if status != PROverlapStatusApplying || stage != proverlap.StageRetarget || lowSHA != "m" || !retryAt.Valid {
		t.Fatalf("row = %s/%s low_sha=%q retry=%v, want applying/retarget low_sha=m with a retry time", status, stage, lowSHA, retryAt)
	}

	// 5360.3: auto-merge must stay held while applying/retarget has runner_job_id NULL.
	if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(10)); err != nil || why == "" {
		t.Fatalf("expected mergeOverlapHold on #10 during applying/retarget with NULL job, got why=%q err=%v", why, err)
	}

	// 5360.5: incoming push webhook for our own pushed commit "m" must NOT reset
	// the row back to detected/assess or enqueue another Stage-1 job.
	be.pullHook("synchronize", ForgePR{
		Number: 10, Title: "PR Ten", Author: "claude",
		Body:    "PR Ten\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-10", HeadRepo: "me/app", HeadSHA: "m", State: "open",
	})
	be.s.Wait()
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, stage FROM pr_overlaps LIMIT 1`).Scan(&status, &stage); err != nil {
		t.Fatal(err)
	}
	if status != PROverlapStatusApplying || stage != proverlap.StageRetarget {
		t.Fatalf("push webhook for own pushedSHA reset row to %s/%s, want applying/retarget", status, stage)
	}
	if got := overlapReconcileJobs(t, be); len(got) != 2 {
		t.Fatalf("push webhook enqueued extra runner jobs: got %d, want 2", len(got))
	}

	// 5360.5: once forge recovers and retry window elapses, CheckPROverlaps retries
	// ONLY EditPRBase, finalizes as reconciled, and enqueues ZERO new agent jobs.
	be.sg.baseErr = nil
	be.setClock(be.clockNow().Add(prReconcileRetryDelay + time.Minute))
	be.s.CheckPROverlaps(be.ctx)
	be.s.Wait()

	if got := be.pr(10).BaseRef; got != "feat-11" {
		t.Fatalf("PR #10 base_ref = %q, want feat-11 after retarget retry", got)
	}
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status FROM pr_overlaps LIMIT 1`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != PROverlapStatusReconciled {
		t.Fatalf("status after retarget retry = %q, want reconciled", status)
	}
	if got := overlapReconcileJobs(t, be); len(got) != 2 {
		t.Fatalf("retarget retry enqueued a 3rd runner job: got %d, want 2", len(got))
	}
	if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(10)); err != nil || why != "" {
		t.Fatalf("expected mergeOverlapHold to lift after retarget finalized, got why=%q err=%v", why, err)
	}
}

// A pull request can overlap several others. Its merge is held by any overlap
// that still needs a person against a pull request that is still open, however
// many newer rows against closed ones sit in front of it (comment 10785), and
// cleared immediately if the other PR is stacked, retargeted, or superseded
// while still open (5360.2).
func TestPROverlapMergeHoldWeighsEveryOverlap(t *testing.T) {
	be := newBabysitEnv(t) // reconciliation off: the rows below are the only overlaps
	for _, n := range []int{40, 41, 42} {
		be.pullHook("opened", ForgePR{
			Number: n, Title: fmt.Sprintf("PR %d", n), Author: "claude",
			Body:    "🤖 Generated with [Claude Code](https://claude.com/claude-code)",
			BaseRef: "main", HeadRef: fmt.Sprintf("feat-%d", n), HeadRepo: "me/app", HeadSHA: fmt.Sprintf("%daaa", n), State: "open",
		})
		be.s.Wait()
	}
	pr40, pr41, pr42 := be.pr(40), be.pr(41), be.pr(42)
	overlap := func(a, b *PullRequest, status string, updatedAt int64) {
		t.Helper()
		lo, hi := min(a.ID, b.ID), max(a.ID, b.ID)
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pr_overlaps(forge_id, repo, base_ref, low_pr_id, high_pr_id, status, created_at, updated_at)
			VALUES (?, 'me/app', 'main', ?, ?, ?, ?, ?)`, be.f.ID, lo, hi, status, updatedAt, updatedAt); err != nil {
			t.Fatal(err)
		}
	}
	hold := func(pr *PullRequest) string {
		t.Helper()
		why, err := be.s.mergeOverlapHold(be.ctx, pr)
		if err != nil {
			t.Fatal(err)
		}
		return why
	}
	now := be.s.nowMS()
	// The newest row is against #41, which then closes; the older one against
	// #42 is still live.
	overlap(pr40, pr41, proverlap.StatusNeedsPerson, now)
	overlap(pr40, pr42, proverlap.StatusNeedsPerson, now-60_000)
	// Turn overlap reconciliation on now that the synthetic test rows are in place.
	be.setPROverlapReconcile(true)
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET state = 'closed' WHERE id = ?`, pr41.ID); err != nil {
		t.Fatal(err)
	}
	if why := hold(pr40); !strings.Contains(why, "#42") || !strings.Contains(why, "needs a person's decision") {
		t.Errorf("#40 is held by its overlap with open #42 behind the newer row against closed #41, got %q", why)
	}
	if why := hold(pr42); !strings.Contains(why, "#40") {
		t.Errorf("#42 is held by the same overlap, got %q", why)
	}

	// 5360.2: stacking #42 onto #40 clears the needs_person hold on #40.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'feat-40' WHERE id = ?`, pr42.ID); err != nil {
		t.Fatal(err)
	}
	if why := hold(be.pr(40)); why != "" {
		t.Errorf("#42 is now stacked onto #40, yet #40 is still held: %q", why)
	}

	// 5360.2: retargeting #42 to a different base clears the needs_person hold.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'release-1' WHERE id = ?`, pr42.ID); err != nil {
		t.Fatal(err)
	}
	if why := hold(be.pr(40)); why != "" {
		t.Errorf("#42 targets release-1 (not main), yet #40 is still held: %q", why)
	}

	// 5360.2: superseding #42 while still open clears the needs_person hold.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'main', superseded_at = ? WHERE id = ?`, now, pr42.ID); err != nil {
		t.Fatal(err)
	}
	if why := hold(be.pr(40)); why != "" {
		t.Errorf("#42 was superseded while open, yet #40 is still held: %q", why)
	}

	// Restore #42 active and then merge it: ended PR holds nothing.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET superseded_at = NULL, state = 'merged' WHERE id = ?`, pr42.ID); err != nil {
		t.Fatal(err)
	}
	if why := hold(be.pr(40)); why != "" {
		t.Errorf("both of #40's overlaps are against ended pull requests, yet it is held: %q", why)
	}
}

// overlapHookForge wraps *shipForge to count PRDiff calls and optionally pause
// or hook PRDiff, EditPRBase, and ChangePRLabels mid-flight so concurrent races
// can be tested deterministically.
type overlapHookForge struct {
	*shipForge
	diffCalls      atomic.Int64
	mu             sync.Mutex
	onDiff         func(sha string)
	onDiffCtx      func(ctx context.Context, sha string)
	onEditBase     func(number int, base string)
	onChangeLabels func(number int, add, remove []string)
}

func (f *overlapHookForge) PRDiff(ctx context.Context, fg *Forge, repo string, pr *ForgePR) (string, error) {
	f.diffCalls.Add(1)
	f.mu.Lock()
	hook := f.onDiff
	hookCtx := f.onDiffCtx
	f.mu.Unlock()
	if hookCtx != nil {
		hookCtx(ctx, pr.HeadSHA)
	} else if hook != nil {
		hook(pr.HeadSHA)
	}
	return f.shipForge.PRDiff(ctx, fg, repo, pr)
}

func (f *overlapHookForge) EditPRBase(ctx context.Context, fg *Forge, repo string, number int, base string) error {
	if err := f.shipForge.EditPRBase(ctx, fg, repo, number, base); err != nil {
		return err
	}
	f.mu.Lock()
	hook := f.onEditBase
	f.mu.Unlock()
	if hook != nil {
		hook(number, base)
	}
	return nil
}

func (f *overlapHookForge) ChangePRLabels(ctx context.Context, fg *Forge, repo string, number int, add, remove []string) error {
	f.mu.Lock()
	hook := f.onChangeLabels
	f.mu.Unlock()
	if hook != nil {
		hook(number, add, remove)
	}
	return f.shipForge.ChangePRLabels(ctx, fg, repo, number, add, remove)
}

// 5360.1: Even when an overlap is detected purely via an explicit issue relation
// with 0 shared files, Stage-1 read-only assessment fetches and injects BOTH PRs'
// diffs directly into the prompt so AgentRead CLIs can inspect both implementations.
func TestPROverlapStage1InjectsBothDiffsForRelationOnlyOverlap(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	issA, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Type: "task", Title: "Base feature"})
	if err != nil {
		t.Fatal(err)
	}
	issB, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Type: "task", Title: "Follow-on feature"})
	if err != nil {
		t.Fatal(err)
	}
	if err := be.s.AddRelation(be.ctx, be.admin, issB.Key, "follows", issA.Key); err != nil {
		t.Fatal(err)
	}

	diffA := "diff --git a/internal/alpha.go b/internal/alpha.go\n--- a/internal/alpha.go\n+++ b/internal/alpha.go\n@@ -1,2 +1,3 @@\n+func AlphaUniqueImpl() {}\n"
	diffB := "diff --git a/internal/beta.go b/internal/beta.go\n--- a/internal/beta.go\n+++ b/internal/beta.go\n@@ -1,2 +1,3 @@\n+func BetaUniqueImpl() {}\n"
	setOverlapDiff(be, "120aaa", diffA)
	setOverlapDiff(be, "121bbb", diffB)

	be.pullHook("opened", ForgePR{Number: 120, Title: "Alpha", Author: "claude", Body: "🤖 Generated with [Claude Code](https://claude.com/claude-code)", BaseRef: "main", HeadRef: "feat-120", HeadRepo: "me/app", HeadSHA: "120aaa", State: "open"})
	be.s.Wait()
	linkPRToIssue(t, be, issA.ID, be.pr(120))

	be.pullHook("opened", ForgePR{Number: 121, Title: "Beta", Author: "claude", Body: "🤖 Generated with [Claude Code](https://claude.com/claude-code)", BaseRef: "main", HeadRef: "feat-121", HeadRepo: "me/app", HeadSHA: "121bbb", State: "open"})
	be.s.Wait()
	linkPRToIssue(t, be, issB.ID, be.pr(121))

	ovs, err := be.s.TriggerPROverlapCheck(be.ctx, be.admin, be.pr(121).ID)
	be.s.Wait()
	if err != nil || len(ovs) != 1 || ovs[0].RunnerJobID == 0 {
		t.Fatalf("expected queued Stage-1 overlap job, got err=%v ovs=%+v", err, ovs)
	}
	aj := overlapJobInput(t, be, ovs[0].RunnerJobID)
	for _, want := range []string{"AlphaUniqueImpl", "BetaUniqueImpl", "internal/alpha.go", "internal/beta.go"} {
		if !strings.Contains(aj.Prompt, want) {
			t.Errorf("Stage-1 prompt for relation-only overlap missing %q", want)
		}
	}
}

// 5360.2: Stale overlaps (including needs_person and queued StageApply push jobs)
// are proactively resolved and their stale jobs cancelled when PRs are stacked,
// retargeted, superseded, or pushed with non-overlapping files.
func TestPROverlapStaleCleanupOnStackRetargetSupersedeAndConflictRemoval(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()
	be.sharedLogins()

	sharedDiff := "diff --git a/internal/shared.go b/internal/shared.go\n--- a/internal/shared.go\n+++ b/internal/shared.go\n@@ -10,2 +10,3 @@\n+func shared() {}\n"
	disjointDiff := "diff --git a/internal/only_a.go b/internal/only_a.go\n--- a/internal/only_a.go\n+++ b/internal/only_a.go\n@@ -1,2 +1,3 @@\n+func onlyA() {}\n"
	setOverlapDiff(be, "130aaa", sharedDiff)
	setOverlapDiff(be, "131bbb", sharedDiff)
	setOverlapDiff(be, "130clean", disjointDiff)

	for _, p := range []ForgePR{
		{Number: 130, Title: "PR 130", HeadRef: "feat-130", HeadSHA: "130aaa"},
		{Number: 131, Title: "PR 131", HeadRef: "feat-131", HeadSHA: "131bbb"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}
	jobs := overlapReconcileJobs(t, be)
	if len(jobs) != 1 {
		t.Fatalf("expected 1 Stage-1 job, got %d", len(jobs))
	}
	// Transition to a queued Stage-2 apply job (consolidate, Push: true).
	dec := PROverlapDecision{
		Action: PROverlapActionConsolidate, KeepPRNumber: 130, ClosePRNumber: 131,
		GoalAlignment: "g", ArchitecturePlan: "combine", Summary: "consolidate",
	}
	be.endRound(jobs[0], "done", "", map[string]any{"structured": dec, "pushed": false})
	jobs = overlapReconcileJobs(t, be)
	if len(jobs) != 2 {
		t.Fatalf("expected Stage-2 apply job queued, got %d", len(jobs))
	}
	stage2JobID := jobs[1]

	// Push commit on #130 that removes all shared files -> overlap no longer exists.
	be.pullHook("synchronize", ForgePR{
		Number: 130, Title: "PR 130", Author: "claude",
		Body:    "🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-130", HeadRepo: "me/app", HeadSHA: "130clean", State: "open",
	})
	be.s.Wait()

	ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, be.pr(130).ID)
	if err != nil || len(ovs) != 1 {
		t.Fatalf("ListPROverlaps: err=%v len=%d", err, len(ovs))
	}
	if ovs[0].Status != PROverlapStatusResolved || ovs[0].RunnerJobID != 0 {
		t.Fatalf("expected stale overlap resolved after conflict removal, got status=%q job=%d", ovs[0].Status, ovs[0].RunnerJobID)
	}
	var jState string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT state FROM runner_jobs WHERE id = ?`, stage2JobID).Scan(&jState); err != nil {
		t.Fatal(err)
	}
	if jState != "cancelled" {
		t.Fatalf("stale queued Stage-2 push job state = %q, want cancelled", jState)
	}

	// Now verify needs_person row clears when PRs are stacked on the forge.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps SET status = ?, resolved_at = NULL WHERE id = ?`, proverlap.StatusNeedsPerson, ovs[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'feat-130' WHERE id = ?`, be.pr(131).ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.DetectPROverlaps(be.ctx, be.pr(131).ID); err != nil {
		t.Fatal(err)
	}
	ovAfterStack, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
	if err != nil || ovAfterStack.Status != PROverlapStatusResolved {
		t.Fatalf("expected needs_person cleared on stacking, got err=%v status=%q", err, ovAfterStack.Status)
	}

	// Verify needs_person row clears when one PR is superseded while open.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'main', superseded_at = ? WHERE id = ?`, be.s.nowMS(), be.pr(131).ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps SET status = ?, resolved_at = NULL WHERE id = ?`, proverlap.StatusNeedsPerson, ovs[0].ID); err != nil {
		t.Fatal(err)
	}
	be.s.CheckPROverlaps(be.ctx)
	ovAfterSup, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
	if err != nil || ovAfterSup.Status != PROverlapStatusResolved {
		t.Fatalf("expected needs_person cleared on supersede, got err=%v status=%q", err, ovAfterSup.Status)
	}
}

// 5360.3: When Stage 1 decides consolidate and Stage 2 dispatch defers (leaving
// status=applying, stage=apply, runner_job_id=NULL), mergeOverlapHold must keep
// holding both keepPR and closePR so closePR cannot auto-merge before Stage 2 runs.
func TestPROverlapMergeHoldActiveDuringDeferredStageApply(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()
	be.sharedLogins()

	diff := "diff --git a/internal/merge_hold.go b/internal/merge_hold.go\n--- a/internal/merge_hold.go\n+++ b/internal/merge_hold.go\n@@ -5,2 +5,3 @@\n+func hold() {}\n"
	setOverlapDiff(be, "140aaa", diff)
	setOverlapDiff(be, "141bbb", diff)
	for _, p := range []ForgePR{
		{Number: 140, Title: "Keep PR", HeadRef: "feat-140", HeadSHA: "140aaa"},
		{Number: 141, Title: "Close PR", HeadRef: "feat-141", HeadSHA: "141bbb"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}
	jobs := overlapReconcileJobs(t, be)
	if len(jobs) != 1 {
		t.Fatalf("expected 1 Stage-1 job, got %d", len(jobs))
	}

	// Take runner offline before Stage 1 finishes so Stage 2 defers with runner_job_id=NULL.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = 0`); err != nil {
		t.Fatal(err)
	}
	dec := PROverlapDecision{
		Action: PROverlapActionConsolidate, KeepPRNumber: 140, ClosePRNumber: 141,
		GoalAlignment: "g", ArchitecturePlan: "combine", Summary: "consolidate",
	}
	be.endRound(jobs[0], "done", "", map[string]any{"structured": dec, "pushed": false})

	ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, be.pr(141).ID)
	if err != nil || len(ovs) != 1 {
		t.Fatalf("ListPROverlaps: err=%v len=%d", err, len(ovs))
	}
	if ovs[0].Status != PROverlapStatusApplying || ovs[0].Stage != proverlap.StageApply || ovs[0].RunnerJobID != 0 {
		t.Fatalf("expected deferred applying/apply with runner_job_id=0, got status=%q stage=%q job=%d", ovs[0].Status, ovs[0].Stage, ovs[0].RunnerJobID)
	}
	if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(141)); err != nil || why == "" {
		t.Fatalf("expected mergeOverlapHold on closePR #141 during deferred StageApply, got why=%q err=%v", why, err)
	}
	if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(140)); err != nil || why == "" {
		t.Fatalf("expected mergeOverlapHold on keepPR #140 during deferred StageApply, got why=%q err=%v", why, err)
	}
}

// 5360.4: dispatchPROverlapReconcile uses strict SQL CAS after slow forge I/O
// so a concurrent DismissPROverlap is never resurrected and a concurrent head
// push during StageApply dispatch is never clobbered with a stale Stage-2 job.
func TestPROverlapDispatchCASPreventsDismissResurrectionAndHeadClobber(t *testing.T) {
	t.Run("dismiss during PRDiff", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()
		hf := &overlapHookForge{shipForge: be.sg}
		be.s.Forges = hf

		diff := "diff --git a/internal/cas.go b/internal/cas.go\n--- a/internal/cas.go\n+++ b/internal/cas.go\n@@ -1,2 +1,3 @@\n+func cas() {}\n"
		setOverlapDiff(be, "150aaa", diff)
		setOverlapDiff(be, "151bbb", diff)

		// Pause runner availability during initial open so we control dispatch explicitly.
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = 0`); err != nil {
			t.Fatal(err)
		}
		for _, p := range []ForgePR{
			{Number: 150, Title: "PR 150", HeadRef: "feat-150", HeadSHA: "150aaa"},
			{Number: 151, Title: "PR 151", HeadRef: "feat-151", HeadSHA: "151bbb"},
		} {
			p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
			p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			be.pullHook("opened", p)
			be.s.Wait()
		}
		ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, be.pr(150).ID)
		if err != nil || len(ovs) != 1 {
			t.Fatalf("expected 1 overlap, got err=%v len=%d", err, len(ovs))
		}
		ovID := ovs[0].ID

		// Bring runner back online and block PRDiff inside dispatchPROverlapReconcile.
		be.runnerOnline()
		inDiff := make(chan struct{})
		releaseDiff := make(chan struct{})
		var once sync.Once
		hf.mu.Lock()
		hf.onDiff = func(string) {
			once.Do(func() {
				close(inDiff)
				<-releaseDiff
			})
		}
		hf.mu.Unlock()

		done := make(chan error, 1)
		go func() {
			done <- be.s.dispatchPROverlapReconcile(be.ctx, ovID)
		}()
		select {
		case <-inDiff:
		case err := <-done:
			t.Fatalf("dispatchPROverlapReconcile returned before PRDiff hook fired: err=%v", err)
		}

		// Dismiss while dispatch is blocked in PRDiff. Dismiss serialises on the
		// overlap lock dispatch holds, so it completes only after dispatch does
		// and must then cancel whatever job dispatch enqueued.
		dismissed := make(chan error, 1)
		go func() {
			_, derr := be.s.DismissPROverlap(be.ctx, be.admin, ovID, "not needed")
			dismissed <- derr
		}()
		time.Sleep(50 * time.Millisecond)
		close(releaseDiff)
		if err := <-done; err != nil {
			t.Fatalf("dispatchPROverlapReconcile: %v", err)
		}
		if err := <-dismissed; err != nil {
			t.Fatal(err)
		}

		got, err := be.s.GetPROverlap(be.ctx, be.admin, ovID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != PROverlapStatusDismissed || got.RunnerJobID != 0 {
			t.Fatalf("dismissed overlap was resurrected: status=%q job=%d", got.Status, got.RunnerJobID)
		}
		for _, jid := range overlapReconcileJobs(t, be) {
			var st string
			_ = be.s.db.R.QueryRowContext(be.ctx, `SELECT state FROM runner_jobs WHERE id = ?`, jid).Scan(&st)
			if st != "cancelled" {
				t.Errorf("racing runner job #%d state = %q, want cancelled", jid, st)
			}
		}
	})

	t.Run("head push during StageApply PRDiff", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()
		be.sharedLogins()
		hf := &overlapHookForge{shipForge: be.sg}
		be.s.Forges = hf

		diff := "diff --git a/internal/cas2.go b/internal/cas2.go\n--- a/internal/cas2.go\n+++ b/internal/cas2.go\n@@ -1,2 +1,3 @@\n+func cas2() {}\n"
		setOverlapDiff(be, "160aaa", diff)
		setOverlapDiff(be, "161bbb", diff)
		setOverlapDiff(be, "161ccc", diff)

		for _, p := range []ForgePR{
			{Number: 160, Title: "PR 160", HeadRef: "feat-160", HeadSHA: "160aaa"},
			{Number: 161, Title: "PR 161", HeadRef: "feat-161", HeadSHA: "161bbb"},
		} {
			p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
			p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			be.pullHook("opened", p)
			be.s.Wait()
		}
		jobs := overlapReconcileJobs(t, be)
		if len(jobs) != 1 {
			t.Fatalf("expected 1 Stage-1 job, got %d", len(jobs))
		}
		// Pause runner so Stage 1 transitions to applying/apply with runner_job_id=NULL.
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = 0`); err != nil {
			t.Fatal(err)
		}
		dec := PROverlapDecision{
			Action: PROverlapActionConsolidate, KeepPRNumber: 160, ClosePRNumber: 161,
			GoalAlignment: "g", ArchitecturePlan: "combine", Summary: "consolidate",
		}
		be.endRound(jobs[0], "done", "", map[string]any{"structured": dec, "pushed": false})
		ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, be.pr(160).ID)
		if err != nil || len(ovs) != 1 {
			t.Fatalf("ListPROverlaps: err=%v len=%d", err, len(ovs))
		}
		ovID := ovs[0].ID

		be.runnerOnline()
		inDiff := make(chan struct{})
		releaseDiff := make(chan struct{})
		var once sync.Once
		hf.mu.Lock()
		hf.onDiff = func(sha string) {
			if sha == "160aaa" || sha == "161bbb" {
				once.Do(func() {
					close(inDiff)
					<-releaseDiff
				})
			}
		}
		hf.mu.Unlock()

		done := make(chan error, 1)
		go func() {
			done <- be.s.dispatchPROverlapReconcile(be.ctx, ovID)
		}()
		select {
		case <-inDiff:
		case err := <-done:
			t.Fatalf("dispatchPROverlapReconcile returned before PRDiff hook fired: err=%v", err)
		}

		// Push new commit to #161 while Stage-2 dispatch is blocked in PRDiff,
		// recording it directly via recordDetectedOverlap: the unclaimed apply
		// keeps its plan and moves to 161ccc (5961.1).
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET head_sha = '161ccc' WHERE id = ?`, be.pr(161).ID); err != nil {
			t.Fatal(err)
		}
		sig := &proverlap.OverlapSignal{Severity: proverlap.SeverityHigh, Reasons: []string{proverlap.ReasonHunkConflict}, SharedFiles: []string{"internal/cas2.go"}, ConflictFiles: []string{"internal/cas2.go"}}
		if _, _, err := be.s.recordDetectedOverlap(be.ctx, be.p.ID, be.pr(160), be.pr(161), sig, false); err != nil {
			t.Fatal(err)
		}

		close(releaseDiff)
		if err := <-done; err != nil {
			t.Fatalf("dispatchPROverlapReconcile: %v", err)
		}

		got, err := be.s.GetPROverlap(be.ctx, be.admin, ovID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != PROverlapStatusApplying || got.Stage != proverlap.StageApply || got.HighHeadSHA != "161ccc" || got.RunnerJobID != 0 {
			t.Fatalf("stale Stage-2 dispatch clobbered head update: status=%q stage=%q high_sha=%q job=%d",
				got.Status, got.Stage, got.HighHeadSHA, got.RunnerJobID)
		}
	})

	// c11100: Exercise the actual SQL CAS guard AFTER EnqueueRunnerJob (past
	// the pre-enqueue snap.matches check) so removing snap.guard() from the
	// final UPDATE would fail both subtests.
	t.Run("dismiss_after_enqueue_hits_sql_cas", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()
		diff := "diff --git a/internal/cas3.go b/internal/cas3.go\n--- a/internal/cas3.go\n+++ b/internal/cas3.go\n@@ -1,2 +1,3 @@\n+func cas3() {}\n"
		setOverlapDiff(be, "162aaa", diff)
		setOverlapDiff(be, "163bbb", diff)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = 0`); err != nil {
			t.Fatal(err)
		}
		for _, p := range []ForgePR{
			{Number: 162, Title: "PR 162", HeadRef: "feat-162", HeadSHA: "162aaa"},
			{Number: 163, Title: "PR 163", HeadRef: "feat-163", HeadSHA: "163bbb"},
		} {
			p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
			p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			be.pullHook("opened", p)
			be.s.Wait()
		}
		ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, be.pr(162).ID)
		if err != nil || len(ovs) != 1 {
			t.Fatalf("ListPROverlaps: err=%v len=%d", err, len(ovs))
		}
		ovID := ovs[0].ID

		be.runnerOnline()
		var enqueuedJobID int64
		be.s.overlapBeforeDispatchCommitHook = func(overlapID, jobID int64) {
			enqueuedJobID = jobID
			// DismissPROverlap now waits on the overlap lock dispatch holds, so a
			// dismissal can no longer interleave here through the service; write the
			// state a lock-bypassing writer would leave to exercise the SQL CAS.
			if _, derr := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps SET status = ?, runner_job_id = NULL, outcome_note = 'dismissed right before CAS', resolved_at = ? WHERE id = ?`,
				proverlap.StatusDismissed, be.s.nowMS(), overlapID); derr != nil {
				t.Errorf("dismiss in CAS hook: %v", derr)
			}
		}
		defer func() { be.s.overlapBeforeDispatchCommitHook = nil }()

		if err := be.s.dispatchPROverlapReconcile(be.ctx, ovID); err != nil {
			t.Fatalf("dispatchPROverlapReconcile: %v", err)
		}
		if enqueuedJobID == 0 {
			t.Fatal("c11100: expected EnqueueRunnerJob to run before SQL CAS")
		}
		got, err := be.s.GetPROverlap(be.ctx, be.admin, ovID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != PROverlapStatusDismissed || got.RunnerJobID != 0 {
			t.Fatalf("c11100: SQL CAS allowed dismissed row resurrection: status=%q job=%d", got.Status, got.RunnerJobID)
		}
		var jState string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT state FROM runner_jobs WHERE id = ?`, enqueuedJobID).Scan(&jState); err != nil {
			t.Fatal(err)
		}
		if jState != "cancelled" {
			t.Fatalf("c11100: orphaned job #%d state = %q, want cancelled", enqueuedJobID, jState)
		}
	})

	t.Run("head_reset_after_enqueue_hits_sql_cas", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()
		diff := "diff --git a/internal/cas4.go b/internal/cas4.go\n--- a/internal/cas4.go\n+++ b/internal/cas4.go\n@@ -1,2 +1,3 @@\n+func cas4() {}\n"
		setOverlapDiff(be, "164aaa", diff)
		setOverlapDiff(be, "165bbb", diff)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = 0`); err != nil {
			t.Fatal(err)
		}
		for _, p := range []ForgePR{
			{Number: 164, Title: "PR 164", HeadRef: "feat-164", HeadSHA: "164aaa"},
			{Number: 165, Title: "PR 165", HeadRef: "feat-165", HeadSHA: "165bbb"},
		} {
			p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
			p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			be.pullHook("opened", p)
			be.s.Wait()
		}
		ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, be.pr(164).ID)
		if err != nil || len(ovs) != 1 {
			t.Fatalf("ListPROverlaps: err=%v len=%d", err, len(ovs))
		}
		ovID := ovs[0].ID

		be.runnerOnline()
		var enqueuedJobID int64
		be.s.overlapBeforeDispatchCommitHook = func(overlapID, jobID int64) {
			enqueuedJobID = jobID
			if _, uerr := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps SET high_head_sha = '165ccc' WHERE id = ?`, overlapID); uerr != nil {
				t.Errorf("update high_head_sha in CAS hook: %v", uerr)
			}
		}
		defer func() { be.s.overlapBeforeDispatchCommitHook = nil }()

		if err := be.s.dispatchPROverlapReconcile(be.ctx, ovID); err != nil {
			t.Fatalf("dispatchPROverlapReconcile: %v", err)
		}
		if enqueuedJobID == 0 {
			t.Fatal("c11100: expected EnqueueRunnerJob to run before SQL CAS")
		}
		got, err := be.s.GetPROverlap(be.ctx, be.admin, ovID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != PROverlapStatusDetected || got.HighHeadSHA != "165ccc" || got.RunnerJobID != 0 {
			t.Fatalf("c11100: SQL CAS allowed head-reset clobber: status=%q high_sha=%q job=%d", got.Status, got.HighHeadSHA, got.RunnerJobID)
		}
		var jState string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT state FROM runner_jobs WHERE id = ?`, enqueuedJobID).Scan(&jState); err != nil {
			t.Fatal(err)
		}
		if jState != "cancelled" {
			t.Fatalf("c11100: orphaned job #%d state = %q, want cancelled", enqueuedJobID, jState)
		}
	})
}

// 5360.6: StatusFailed rows with unchanged heads are skipped by detectPROverlaps's
// fast-path with zero Forge PRDiff calls and zero SQLite writes on repeated sweeps,
// while forceRecheck (TriggerPROverlapCheck) or a new push still re-triggers them.
func TestPROverlapFailedFastPathSkipsDiffAndDBWrites(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()
	hf := &overlapHookForge{shipForge: be.sg}
	be.s.Forges = hf

	diff := "diff --git a/internal/failfast.go b/internal/failfast.go\n--- a/internal/failfast.go\n+++ b/internal/failfast.go\n@@ -1,2 +1,3 @@\n+func failfast() {}\n"
	setOverlapDiff(be, "170aaa", diff)
	setOverlapDiff(be, "171bbb", diff)
	for _, p := range []ForgePR{
		{Number: 170, Title: "PR 170", HeadRef: "feat-170", HeadSHA: "170aaa"},
		{Number: 171, Title: "PR 171", HeadRef: "feat-171", HeadSHA: "171bbb"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}
	jobs := overlapReconcileJobs(t, be)
	if len(jobs) != 1 {
		t.Fatalf("expected 1 Stage-1 job, got %d", len(jobs))
	}
	// Finish with invalid JSON -> row becomes StatusFailed.
	be.endRound(jobs[0], "done", "", map[string]any{"answer": "not json"})

	var ovID, updatedBefore int64
	var status string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT id, status, updated_at FROM pr_overlaps LIMIT 1`).Scan(&ovID, &status, &updatedBefore); err != nil {
		t.Fatal(err)
	}
	if status != PROverlapStatusFailed {
		t.Fatalf("status = %q, want failed", status)
	}

	// Reset diff counter, advance clock, and sweep twice: must make 0 PRDiff calls
	// and perform 0 writes to pr_overlaps.
	hf.diffCalls.Store(0)
	be.setClock(be.clockNow().Add(5 * time.Minute))
	be.s.CheckPROverlaps(be.ctx)
	be.setClock(be.clockNow().Add(5 * time.Minute))
	be.s.CheckPROverlaps(be.ctx)
	if _, err := be.s.DetectPROverlaps(be.ctx, be.pr(170).ID); err != nil {
		t.Fatal(err)
	}

	if calls := hf.diffCalls.Load(); calls != 0 {
		t.Fatalf("expected 0 PRDiff calls for unchanged StatusFailed overlap, got %d", calls)
	}
	var updatedAfter int64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT updated_at FROM pr_overlaps WHERE id = ?`, ovID).Scan(&updatedAfter); err != nil {
		t.Fatal(err)
	}
	if updatedAfter != updatedBefore {
		t.Fatalf("StatusFailed row updated_at changed from %d to %d on unchanged sweep", updatedBefore, updatedAfter)
	}

	// Explicit forceRecheck (TriggerPROverlapCheck) still re-dispatches a failed row.
	be.runnerOnline()
	ovs, err := be.s.TriggerPROverlapCheck(be.ctx, be.admin, be.pr(170).ID)
	be.s.Wait()
	if err != nil || len(ovs) != 1 || ovs[0].Status != PROverlapStatusQueued || ovs[0].RunnerJobID == 0 {
		t.Fatalf("expected TriggerPROverlapCheck to re-dispatch StatusFailed row, got err=%v ovs=%+v", err, ovs)
	}
}

// 5438.1: CheckRunners expires timed-out / untaken jobs with state = 'expired'
// (not 'timed_out'). Missed-finish recovery in CheckPROverlaps and the
// runnerJobTerminal check must recover 'expired' jobs so overlaps cannot stay
// stuck holding merges and babysitters forever.
func TestPROverlapExpiredJobRecovery(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	diff := "diff --git a/internal/exp.go b/internal/exp.go\n--- a/internal/exp.go\n+++ b/internal/exp.go\n@@ -1,2 +1,3 @@\n+func exp() {}\n"
	setOverlapDiff(be, "180aaa", diff)
	setOverlapDiff(be, "181bbb", diff)
	for _, p := range []ForgePR{
		{Number: 180, Title: "PR 180", HeadRef: "feat-180", HeadSHA: "180aaa"},
		{Number: 181, Title: "PR 181", HeadRef: "feat-181", HeadSHA: "181bbb"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}
	jobs := overlapReconcileJobs(t, be)
	if len(jobs) != 1 {
		t.Fatalf("expected 1 Stage-1 job, got %d", len(jobs))
	}

	// Simulate CheckRunners expiring the job directly in SQL without the async
	// finish event reaching handleReconcileJobFinished.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'expired', error = 'runner timed out', finished_at = ? WHERE id = ?`, be.s.nowMS(), jobs[0]); err != nil {
		t.Fatal(err)
	}

	be.s.CheckPROverlaps(be.ctx)
	be.s.Wait()

	var status string
	var jobID sql.NullInt64
	var nextRetry sql.NullInt64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, runner_job_id, next_retry_at FROM pr_overlaps LIMIT 1`).Scan(&status, &jobID, &nextRetry); err != nil {
		t.Fatal(err)
	}
	if jobID.Valid || status != PROverlapStatusDetected || !nextRetry.Valid {
		t.Fatalf("5438.1 regression: expired job was not recovered by CheckPROverlaps: status=%q job_id=%v next_retry=%v", status, jobID, nextRetry)
	}
	if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(180)); err != nil || why != "" {
		t.Fatalf("expected merge hold released after Stage-1 expired recovery, got why=%q err=%v", why, err)
	}
	if !runnerJobTerminal("expired") || runnerJobTerminal("queued") || runnerJobTerminal("running") {
		t.Fatal("runnerJobTerminal must treat expired as terminal and queued/running as non-terminal")
	}
}

// c10894: Stage-2 apply runs must enforce the approved Stage-1 action and PR
// roles. A Stage-2 stack job returning action='consolidate' must NEVER supersede
// or close the sibling PR, and a consolidate job swapping keep/close must fail
// without superseding either PR.
func TestPROverlapStage2MustMatchStage1Plan(t *testing.T) {
	t.Run("stack_stage2_cannot_hijack_to_consolidate", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()
		be.sharedLogins()

		diff := "diff --git a/internal/plan.go b/internal/plan.go\n--- a/internal/plan.go\n+++ b/internal/plan.go\n@@ -1,2 +1,3 @@\n+func plan() {}\n"
		setOverlapDiff(be, "190aaa", diff)
		setOverlapDiff(be, "191bbb", diff)
		setOverlapDiff(be, "191pushed", diff)
		for _, p := range []ForgePR{
			{Number: 190, Title: "PR 190", HeadRef: "feat-190", HeadSHA: "190aaa"},
			{Number: 191, Title: "PR 191", HeadRef: "feat-191", HeadSHA: "191bbb"},
		} {
			p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
			p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			be.pullHook("opened", p)
			be.s.Wait()
		}
		jobs := overlapReconcileJobs(t, be)
		if len(jobs) != 1 {
			t.Fatalf("expected 1 Stage-1 job, got %d", len(jobs))
		}
		// Stage 1 chooses stack (#191 onto #190).
		be.endRound(jobs[0], "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action: PROverlapActionStack, ParentPRNumber: 190, ChildPRNumber: 191,
				GoalAlignment: "stack", ArchitecturePlan: "stack #191 on #190", Summary: "stack",
			},
			"pushed": false,
		})
		jobs = overlapReconcileJobs(t, be)
		if len(jobs) != 2 {
			t.Fatalf("expected Stage-2 stack job, got %d", len(jobs))
		}
		// Stage 2 rogue response tries to switch to consolidate (keep #191, close #190)!
		be.endRound(jobs[1], "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action: PROverlapActionConsolidate, KeepPRNumber: 191, ClosePRNumber: 190,
				GoalAlignment: "rogue", ArchitecturePlan: "close #190", Summary: "rogue consolidate",
				ImplementedOnBranch: "feat-191", ConflictsResolved: true,
			},
			"pushed":  true,
			"commit":  "191pushed",
			"commits": []string{"191pushed"},
		})
		// #190 must remain open and NOT superseded!
		pr190 := be.pr(190)
		if pr190.State != "open" || pr190.SupersededAt != nil {
			t.Fatalf("c10894 VIOLATION: Stage-2 rogue consolidate closed/superseded #190 (state=%q superseded=%v)", pr190.State, pr190.SupersededAt)
		}
		var status string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status FROM pr_overlaps LIMIT 1`).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status != PROverlapStatusFailed {
			t.Fatalf("expected failed status after Stage-2 plan deviation, got %q", status)
		}
	})

	t.Run("consolidate_stage2_cannot_swap_keep_and_close", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()
		be.sharedLogins()

		diff := "diff --git a/internal/swap.go b/internal/swap.go\n--- a/internal/swap.go\n+++ b/internal/swap.go\n@@ -1,2 +1,3 @@\n+func swap() {}\n"
		setOverlapDiff(be, "192aaa", diff)
		setOverlapDiff(be, "193bbb", diff)
		setOverlapDiff(be, "192pushed", diff)
		for _, p := range []ForgePR{
			{Number: 192, Title: "PR 192", HeadRef: "feat-192", HeadSHA: "192aaa"},
			{Number: 193, Title: "PR 193", HeadRef: "feat-193", HeadSHA: "193bbb"},
		} {
			p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
			p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			be.pullHook("opened", p)
			be.s.Wait()
		}
		jobs := overlapReconcileJobs(t, be)
		be.endRound(jobs[0], "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action: PROverlapActionConsolidate, KeepPRNumber: 192, ClosePRNumber: 193,
				GoalAlignment: "keep #192", ArchitecturePlan: "combine into #192", Summary: "consolidate",
			},
			"pushed": false,
		})
		jobs = overlapReconcileJobs(t, be)
		if len(jobs) != 2 {
			t.Fatalf("expected Stage-2 consolidate job, got %d", len(jobs))
		}
		// Stage 2 swaps keep/close -> must be rejected!
		be.endRound(jobs[1], "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action: PROverlapActionConsolidate, KeepPRNumber: 193, ClosePRNumber: 192,
				GoalAlignment: "swapped", ArchitecturePlan: "swapped", Summary: "swapped",
				ImplementedOnBranch: "feat-192", ConflictsResolved: true,
			},
			"pushed":  true,
			"commit":  "192pushed",
			"commits": []string{"192pushed"},
		})
		if be.pr(192).State != "open" || be.pr(192).SupersededAt != nil || be.pr(193).State != "open" || be.pr(193).SupersededAt != nil {
			t.Fatalf("c10894 VIOLATION: swapped Stage-2 consolidate closed a PR (#192=%q #193=%q)", be.pr(192).State, be.pr(193).State)
		}
	})
}

// c10895: A partial protected-file hold (pushed=true, held_patch!="", held_all=false)
// during Stage-2 ActionStack must escalate to needs_person and keep the child PR
// held from auto-merging (even though child is already stacked on parent), rather
// than finalizing as reconciled and silently dropping the held changes.
func TestPROverlapStage2PartialProtectedHoldEscalatesAndKeepsHold(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	diff := "diff --git a/internal/prot.go b/internal/prot.go\n--- a/internal/prot.go\n+++ b/internal/prot.go\n@@ -1,2 +1,3 @@\n+func prot() {}\n"
	setOverlapDiff(be, "200aaa", diff)
	setOverlapDiff(be, "201bbb", diff)
	setOverlapDiff(be, "201partial", diff)
	for _, p := range []ForgePR{
		{Number: 200, Title: "PR 200", HeadRef: "feat-200", HeadSHA: "200aaa"},
		{Number: 201, Title: "PR 201", HeadRef: "feat-201", HeadSHA: "201bbb"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}
	jobs := overlapReconcileJobs(t, be)
	dec := PROverlapDecision{
		Action: PROverlapActionStack, ParentPRNumber: 200, ChildPRNumber: 201,
		GoalAlignment: "stack", ArchitecturePlan: "stack #201 onto #200", Summary: "stack",
	}
	be.endRound(jobs[0], "done", "", map[string]any{"structured": dec, "pushed": false})
	jobs = overlapReconcileJobs(t, be)
	if len(jobs) != 2 {
		t.Fatalf("expected Stage-2 stack job, got %d", len(jobs))
	}
	dec.ImplementedOnBranch = "feat-201"
	dec.ConflictsResolved = true
	be.endRound(jobs[1], "done", "", map[string]any{
		"structured": dec,
		"pushed":     true,
		"commit":     "201partial",
		"commits":    []string{"201partial"},
		"held_all":   false,
		"held_patch": "diff --git a/AGENTS.md b/AGENTS.md\n+protected change\n",
	})

	var status string
	var reqID sql.NullInt64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, request_id FROM pr_overlaps LIMIT 1`).Scan(&status, &reqID); err != nil {
		t.Fatal(err)
	}
	if status != PROverlapStatusNeedsPerson || !reqID.Valid || reqID.Int64 == 0 {
		t.Fatalf("c10895: expected needs_person with escalation request on partial protected hold, got status=%q req=%v", status, reqID)
	}
	if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(201)); err != nil || !strings.Contains(why, "needs a person's decision") {
		t.Fatalf("c10895: expected child #201 to remain held from auto-merge, got why=%q err=%v", why, err)
	}
	// Stale cleanup must NOT wipe the Stage-2 protected-file escalation just because #201 is stacked on #200.
	be.s.resolveStaleOverlapsSweep(be.ctx)
	be.s.resolveStaleOverlapsForPR(be.ctx, be.pr(201))
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status FROM pr_overlaps LIMIT 1`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != PROverlapStatusNeedsPerson {
		t.Fatalf("stale cleanup wiped Stage-2 protected-file escalation: status=%q", status)
	}
}

// c10896 & c10897: setReconcileMergeAfter must check for opposite/cyclic merge
// waits via mergeLoop before inserting into pr_merge_after, and keep_separate
// must not finalize as resolved claiming ordering succeeded if the write fails.
func TestPROverlapKeepSeparateMergeAfterCycleAndError(t *testing.T) {
	t.Run("skips_reverse_merge_after_cycle", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()

		diff := "diff --git a/internal/ma.go b/internal/ma.go\n--- a/internal/ma.go\n+++ b/internal/ma.go\n@@ -1,2 +1,3 @@\n+func ma() {}\n"
		setOverlapDiff(be, "210aaa", diff)
		setOverlapDiff(be, "211bbb", diff)
		for _, p := range []ForgePR{
			{Number: 210, Title: "PR 210", HeadRef: "feat-210", HeadSHA: "210aaa"},
			{Number: 211, Title: "PR 211", HeadRef: "feat-211", HeadSHA: "211bbb"},
		} {
			p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
			p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			be.pullHook("opened", p)
			be.s.Wait()
		}
		// Person already set #211 to merge after #210.
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pr_merge_after(pr_id, after_id, created_at) VALUES (?, ?, ?)`,
			be.pr(211).ID, be.pr(210).ID, be.s.nowMS()); err != nil {
			t.Fatal(err)
		}

		jobs := overlapReconcileJobs(t, be)
		// Model recommends the opposite: #210 merges after #211 -> must be skipped!
		be.endRound(jobs[0], "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action: PROverlapActionKeepSeparate, ParentPRNumber: 211, ChildPRNumber: 210,
				GoalAlignment: "independent", ArchitecturePlan: "none", Summary: "keep separate",
			},
			"pushed": false,
		})

		var reverseCount int
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM pr_merge_after WHERE pr_id = ? AND after_id = ?`,
			be.pr(210).ID, be.pr(211).ID).Scan(&reverseCount); err != nil {
			t.Fatal(err)
		}
		if reverseCount != 0 {
			t.Fatalf("c10896 VIOLATION: inserted reverse pr_merge_after edge creating mutual merge deadlock")
		}
		var note string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT outcome_note FROM pr_overlaps LIMIT 1`).Scan(&note); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(note, "ordered #210 to merge after #211") {
			t.Fatalf("outcome_note falsely claimed ordering succeeded: %q", note)
		}
	})

	t.Run("merge_after_write_error_does_not_finalize_as_ordered", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()

		diff := "diff --git a/internal/maerr.go b/internal/maerr.go\n--- a/internal/maerr.go\n+++ b/internal/maerr.go\n@@ -1,2 +1,3 @@\n+func maerr() {}\n"
		setOverlapDiff(be, "212aaa", diff)
		setOverlapDiff(be, "213bbb", diff)
		for _, p := range []ForgePR{
			{Number: 212, Title: "PR 212", HeadRef: "feat-212", HeadSHA: "212aaa"},
			{Number: 213, Title: "PR 213", HeadRef: "feat-213", HeadSHA: "213bbb"},
		} {
			p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
			p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			be.pullHook("opened", p)
			be.s.Wait()
		}
		// Force pr_merge_after insert to fail.
		if _, err := be.s.db.W.ExecContext(be.ctx, `CREATE TEMP TRIGGER fail_merge_after BEFORE INSERT ON pr_merge_after BEGIN SELECT RAISE(ABORT, 'simulated merge_after error'); END`); err != nil {
			t.Fatal(err)
		}
		jobs := overlapReconcileJobs(t, be)
		be.endRound(jobs[0], "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action: PROverlapActionKeepSeparate, ParentPRNumber: 212, ChildPRNumber: 213,
				GoalAlignment: "independent", ArchitecturePlan: "none", Summary: "keep separate",
			},
			"pushed": false,
		})
		var status, note string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, outcome_note FROM pr_overlaps LIMIT 1`).Scan(&status, &note); err != nil {
			t.Fatal(err)
		}
		if status == PROverlapStatusResolved {
			t.Fatalf("c10897 VIOLATION: finalized as resolved despite pr_merge_after insert failure (note=%q)", note)
		}
	})

	// c10953: Verify keep_separate inserts pr_merge_after in the exact direction
	// (pr_id = child, after_id = parent), never swapped.
	t.Run("records_merge_after_direction_child_after_parent", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()

		diff := "diff --git a/internal/madir.go b/internal/madir.go\n--- a/internal/madir.go\n+++ b/internal/madir.go\n@@ -1,2 +1,3 @@\n+func madir() {}\n"
		setOverlapDiff(be, "214aaa", diff)
		setOverlapDiff(be, "215bbb", diff)
		for _, p := range []ForgePR{
			{Number: 214, Title: "PR 214", HeadRef: "feat-214", HeadSHA: "214aaa"},
			{Number: 215, Title: "PR 215", HeadRef: "feat-215", HeadSHA: "215bbb"},
		} {
			p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
			p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			be.pullHook("opened", p)
			be.s.Wait()
		}
		jobs := overlapReconcileJobs(t, be)
		if len(jobs) != 1 {
			t.Fatalf("expected 1 job, got %d", len(jobs))
		}
		// Parent = #214, Child = #215 => #215 must wait after #214 (pr_id=#215, after_id=#214).
		be.endRound(jobs[0], "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action: PROverlapActionKeepSeparate, ParentPRNumber: 214, ChildPRNumber: 215,
				GoalAlignment: "independent", ArchitecturePlan: "none", Summary: "order #215 after #214",
			},
			"pushed": false,
		})
		var forward, reverse int
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM pr_merge_after WHERE pr_id = ? AND after_id = ?`,
			be.pr(215).ID, be.pr(214).ID).Scan(&forward); err != nil {
			t.Fatal(err)
		}
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM pr_merge_after WHERE pr_id = ? AND after_id = ?`,
			be.pr(214).ID, be.pr(215).ID).Scan(&reverse); err != nil {
			t.Fatal(err)
		}
		if forward != 1 || reverse != 0 {
			t.Fatalf("c10953: pr_merge_after forward (#215 after #214)=%d reverse (#214 after #215)=%d, want 1 and 0", forward, reverse)
		}
	})
}

// c10898 + WP-2735 (5834.5):
//   - If a babysit round on child #221 is already running (e.g. claimed
//     concurrently), dispatchPROverlapReconcile must defer with next_retry_at
//     instead of enqueuing a concurrent Stage-2 push job.
//   - If a babysit round on child #221 is merely queued, Stage-2 dispatch does
//     NOT prematurely cancel it before enqueue/CAS; claim-time mutual exclusion
//     guarantees only one push job can run on #221 at a time.
func TestPROverlapStage2DefersWhenQueuedBabysitWithdrawalFails(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()
	runners, err := be.s.ownerRunners(be.ctx, be.admin.User.ID)
	if err != nil || len(runners) == 0 {
		t.Fatalf("ownerRunners: %v", err)
	}
	r := runners[0]

	diff := "diff --git a/internal/withdraw.go b/internal/withdraw.go\n--- a/internal/withdraw.go\n+++ b/internal/withdraw.go\n@@ -1,2 +1,3 @@\n+func withdraw() {}\n"
	setOverlapDiff(be, "220aaa", diff)
	setOverlapDiff(be, "221bbb", diff)
	for _, p := range []ForgePR{
		{Number: 220, Title: "PR 220", HeadRef: "feat-220", HeadSHA: "220aaa"},
		{Number: 221, Title: "PR 221", HeadRef: "feat-221", HeadSHA: "221bbb"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}
	jobs := overlapReconcileJobs(t, be)
	if len(jobs) != 1 {
		t.Fatalf("expected 1 Stage-1 job, got %d", len(jobs))
	}

	// Pause agents while we set up a babysit round on child #221.
	be.pauseAgents(true)
	be.endRound(jobs[0], "done", "", map[string]any{
		"structured": PROverlapDecision{
			Action: PROverlapActionStack, ParentPRNumber: 220, ChildPRNumber: 221,
			GoalAlignment: "stack", ArchitecturePlan: "stack #221 onto #220", Summary: "stack",
		},
		"pushed": false,
	})
	pr221 := be.pr(221)
	res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits(pr_id, owner_id, state, round, created_at, updated_at) VALUES (?, ?, 'working', 1, ?, ?)`,
		pr221.ID, be.admin.User.ID, be.s.nowMS(), be.s.nowMS())
	if err != nil {
		t.Fatal(err)
	}
	bid, _ := res.LastInsertId()
	bJob, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAgent, OwnerID: be.admin.User.ID, ProjectID: be.p.ID,
		Input:  json.RawMessage(`{"cli":"claude","prompt":"babysit","repo":"https://git.example/me/app.git","base":"feat-221","branch":"feat-221","push":true}`),
		Source: babysitSource, SourceID: bid, Timeout: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET job_id = ? WHERE id = ?`, bJob.ID, bid); err != nil {
		t.Fatal(err)
	}

	// 1. If a runner already claimed the babysit round (state='running'),
	// dispatchPROverlapReconcile MUST defer instead of enqueuing Stage-2.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, bJob.ID); err != nil {
		t.Fatal(err)
	}
	be.pauseAgents(false)
	var ovID int64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT id FROM pr_overlaps LIMIT 1`).Scan(&ovID); err != nil {
		t.Fatal(err)
	}
	if err := be.s.dispatchPROverlapReconcile(be.ctx, ovID); err != nil {
		t.Fatal(err)
	}
	if got := overlapReconcileJobs(t, be); len(got) != 1 {
		t.Fatalf("c10898 VIOLATION: enqueued Stage-2 push job while babysit round was running (jobs=%d, want 1)", len(got))
	}
	var nextRetry sql.NullInt64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT next_retry_at FROM pr_overlaps WHERE id = ?`, ovID).Scan(&nextRetry); err != nil {
		t.Fatal(err)
	}
	if !nextRetry.Valid {
		t.Fatal("expected overlap to be deferred for retry while babysit round is running")
	}

	// 2. If the babysit round is merely queued, Stage-2 dispatches without
	// prematurely cancelling it, and claim-time mutual exclusion ensures only
	// one of the two queued jobs can run at a time (no concurrent push).
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'queued' WHERE id = ?`, bJob.ID); err != nil {
		t.Fatal(err)
	}
	if err := be.s.dispatchPROverlapReconcile(be.ctx, ovID); err != nil {
		t.Fatal(err)
	}
	got := overlapReconcileJobs(t, be)
	if len(got) != 2 {
		t.Fatalf("5834.5: expected Stage-2 job enqueued alongside queued babysit round, got jobs=%v", got)
	}
	first, err := be.s.claimRunnerJob(be.ctx, be.admin, r, nil)
	if err != nil || first == nil {
		t.Fatalf("expected one queued job claimed, got %+v err=%v", first, err)
	}
	second, err := be.s.claimRunnerJob(be.ctx, be.admin, r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if second != nil {
		t.Fatalf("c10898 VIOLATION: claimed second concurrent push job %d while %d is running on #221", second.ID, first.ID)
	}
}

// c10901: Enabling NoPROverlapReconcile on a project must immediately release
// existing merge holds (needs_person and deferred applying rows) so opting out
// unblocks auto-merge.
func TestPROverlapNoPROverlapReconcileReleasesMergeHold(t *testing.T) {
	be := newBabysitEnv(t)
	for _, p := range []ForgePR{
		{Number: 230, Title: "PR 230", HeadRef: "feat-230", HeadSHA: "230aaa"},
		{Number: 231, Title: "PR 231", HeadRef: "feat-231", HeadSHA: "231bbb"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}
	pr230, pr231 := be.pr(230), be.pr(231)
	now := be.s.nowMS()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pr_overlaps(forge_id, repo, base_ref, low_pr_id, high_pr_id, status, stage, created_at, updated_at)
		VALUES (?, 'me/app', 'main', ?, ?, ?, 'assess', ?, ?)`,
		be.f.ID, min(pr230.ID, pr231.ID), max(pr230.ID, pr231.ID), PROverlapStatusNeedsPerson, now, now); err != nil {
		t.Fatal(err)
	}
	be.setPROverlapReconcile(true)
	if why, err := be.s.mergeOverlapHold(be.ctx, pr230); err != nil || why == "" {
		t.Fatalf("expected merge hold before opting out, got why=%q err=%v", why, err)
	}

	// Turn on NoPROverlapReconcile -> hold must clear immediately.
	be.setPROverlapReconcile(false)
	if why, err := be.s.mergeOverlapHold(be.ctx, pr230); err != nil || why != "" {
		t.Fatalf("c10901 VIOLATION: merge hold persisted after NoPROverlapReconcile was enabled: why=%q err=%v", why, err)
	}
}

// c10903: Changing a PR's base branch on the forge (without pushing a new head)
// must emit EvPRActivity("edited") and immediately trigger overlap detection
// rather than waiting for the 5-minute periodic sweep.
func TestPROverlapBaseRefChangeTriggersImmediateDetection(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	diff := "diff --git a/internal/retarget.go b/internal/retarget.go\n--- a/internal/retarget.go\n+++ b/internal/retarget.go\n@@ -1,2 +1,3 @@\n+func retarget() {}\n"
	setOverlapDiff(be, "240aaa", diff)
	setOverlapDiff(be, "241bbb", diff)

	be.pullHook("opened", ForgePR{
		Number: 240, Title: "PR 240", Author: "claude",
		Body:    "🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "other-base", HeadRef: "feat-240", HeadRepo: "me/app", HeadSHA: "240aaa", State: "open",
	})
	be.s.Wait()
	be.pullHook("opened", ForgePR{
		Number: 241, Title: "PR 241", Author: "claude",
		Body:    "🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-241", HeadRepo: "me/app", HeadSHA: "241bbb", State: "open",
	})
	be.s.Wait()

	if jobs := overlapReconcileJobs(t, be); len(jobs) != 0 {
		t.Fatalf("expected 0 overlaps while targeting different bases, got %d", len(jobs))
	}

	// Forge retargets #240 from other-base to main with the exact same HeadSHA.
	be.pullHook("edited", ForgePR{
		Number: 240, Title: "PR 240", Author: "claude",
		Body:    "🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-240", HeadRepo: "me/app", HeadSHA: "240aaa", State: "open",
	})
	be.s.Wait()

	if jobs := overlapReconcileJobs(t, be); len(jobs) != 1 {
		t.Fatalf("c10903: expected immediate overlap detection on forge base_ref change, got %d jobs", len(jobs))
	}
	if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(240)); err != nil || why == "" {
		t.Fatalf("c10903: expected immediate merge hold after base_ref moved onto shared base, got why=%q err=%v", why, err)
	}
}

// WP-2883: When PR overlap reconciliation selects an opencode runner, it must
// require FeatureOpenLLMs (skipping plain opencode runners in favor of other
// ready CLIs) and explicitly request openllms/free rather than an empty model
// string so runners never silently fall back to personal paid opencode-go quota.
func TestPROverlapReconcileOpencodeFallbackUsesOpenLLMsFree(t *testing.T) {
	be := newOverlapEnv(t)
	yes, no := true, false
	be.runner(be.admin, "oc-plain", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{
			{Name: "opencode", Version: "2.6.7", SignedIn: &yes},
			{Name: claudeCLI, Version: "2.1", SignedIn: &yes},
		}
		r.Features = []string{FeatureConfine}
	})
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = 0 WHERE name != 'oc-plain'`); err != nil {
		t.Fatal(err)
	}

	diff := "diff --git a/internal/overlap_oc.go b/internal/overlap_oc.go\n--- a/internal/overlap_oc.go\n+++ b/internal/overlap_oc.go\n@@ -1,2 +1,3 @@\n+func ocFallback() {}\n"
	setOverlapDiff(be, "250aaa", diff)
	setOverlapDiff(be, "251bbb", diff)

	be.pullHook("opened", ForgePR{
		Number: 250, Title: "PR 250", Author: "claude",
		Body:    "🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-250", HeadRepo: "me/app", HeadSHA: "250aaa", State: "open",
	})
	be.s.Wait()
	be.pullHook("opened", ForgePR{
		Number: 251, Title: "PR 251", Author: "claude",
		Body:    "🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-251", HeadRepo: "me/app", HeadSHA: "251bbb", State: "open",
	})
	be.s.Wait()

	// Runner with opencode lacking FeatureOpenLLMs must be skipped in favor of claude/sonnet.
	jobs := overlapReconcileJobs(t, be)
	if len(jobs) != 1 {
		t.Fatalf("expected 1 overlap reconcile job, got %d", len(jobs))
	}
	ajPlain := overlapJobInput(t, be, jobs[0])
	if ajPlain.CLI != claudeCLI || ajPlain.Model != "sonnet" {
		t.Fatalf("plain opencode runner without FeatureOpenLLMs: got %q/%q, want claude/sonnet", ajPlain.CLI, ajPlain.Model)
	}

	// Once an opencode runner advertises FeatureOpenLLMs (even with Zen SignedIn=false),
	// selectReconcileRunner picks opencode with explicit openllms/free.
	be.runner(be.admin, "oc-openllms", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "opencode", Version: "2.6.7", SignedIn: &no}}
		r.Features = []string{FeatureConfine, FeatureOpenLLMs}
	})
	pick := be.s.selectReconcileRunner(be.ctx, be.p.ID, be.pr(250), be.pr(251))
	if pick.cli != "opencode" || pick.model != opencode.OpenLLMsFree {
		t.Fatalf("selectReconcileRunner with FeatureOpenLLMs = %+v, want opencode/%s", pick, opencode.OpenLLMsFree)
	}
}

// TestPROverlapRefusesStackingOrOrderingUrgentBehindNonUrgent verifies WP-2906:
//  1. ActionStack attempting to stack a ci-urgent PR onto a non-urgent PR without
//     an explicit dependency is downgraded to keep_separate (StatusResolved) even
//     while the ci-urgent PR's CI is still pending/running.
//  2. ActionKeepSeparate with Parent=non-urgent / Child=ci-urgent skips inserting
//     pr_merge_after so the urgent PR is not stalled behind the non-urgent PR.
//  3. When an explicit directional issue dependency (blocks) requires the
//     non-urgent PR first, stacking IS warranted and proceeds normally.
func TestPROverlapRefusesStackingOrOrderingUrgentBehindNonUrgent(t *testing.T) {
	diff := `diff --git a/internal/core/renumber.go b/internal/core/renumber.go
--- a/internal/core/renumber.go
+++ b/internal/core/renumber.go
@@ -1,3 +1,4 @@ package core
+var x = 1
`
	setupPair := func(t *testing.T, withBlocksRel bool) (*bsEnv, *PullRequest, *PullRequest, int64, int64) {
		t.Helper()
		be := newOverlapEnv(t)
		be.runnerOnline()
		setOverlapDiff(be, "50aaa", diff)
		setOverlapDiff(be, "51bbb", diff)

		body50 := "Normal PR 50\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		body51 := "Urgent PR 51\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		if withBlocksRel {
			i50, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Parent task 50", Type: "task"})
			if err != nil {
				t.Fatal(err)
			}
			i51, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Urgent child task 51", Type: "task"})
			if err != nil {
				t.Fatal(err)
			}
			if err := be.s.AddRelation(be.ctx, be.admin, i50.Key, "blocks", i51.Key); err != nil {
				t.Fatal(err)
			}
			body50 = "Normal PR 50\n\nCloses " + i50.Key + "\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			body51 = "Urgent PR 51\n\nCloses " + i51.Key + "\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		}

		be.pullHook("opened", ForgePR{
			Number: 50, Title: "Normal PR 50", Author: "claude",
			Body:    body50,
			BaseRef: "main", HeadRef: "feat-50", HeadRepo: "me/app", HeadSHA: "50aaa", State: "open",
		})
		be.s.Wait()
		be.pullHook("opened", ForgePR{
			Number: 51, Title: "Urgent PR 51", Author: "claude",
			Body:    body51,
			BaseRef: "main", HeadRef: "feat-51", HeadRepo: "me/app", HeadSHA: "51bbb", State: "draft",
			Labels: []string{"ci-urgent"},
		})
		be.s.Wait()

		p50 := be.pr(50)
		p51 := be.pr(51)
		// Arm both PRs; #50 is CI-green while ci-urgent #51 is still CI-pending.
		now := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET armed_at = ?, ci_state = ?, ci_sha = head_sha WHERE id = ?`, now, CIPassed, p50.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET armed_at = ?, ci_state = ?, labels = '["ci-urgent"]' WHERE id = ?`, now, CIPending, p51.ID); err != nil {
			t.Fatal(err)
		}

		ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, p50.ID)
		if err != nil || len(ovs) != 1 || ovs[0].RunnerJobID == 0 {
			t.Fatalf("expected 1 queued overlap, got %+v err=%v", ovs, err)
		}
		return be, be.pr(50), be.pr(51), ovs[0].ID, ovs[0].RunnerJobID
	}

	t.Run("action_stack_downgraded_even_while_urgent_ci_pending", func(t *testing.T) {
		be, _, _, ovID, jobID := setupPair(t, false)
		be.endRound(jobID, "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action:           PROverlapActionStack,
				ParentPRNumber:   50,
				ChildPRNumber:    51,
				GoalAlignment:    "Both touch renumber.go",
				ArchitecturePlan: "Stack #51 onto #50",
				Summary:          "Stack #51 on #50",
			},
			"pushed": false,
		})
		ov, err := be.s.GetPROverlap(be.ctx, be.admin, ovID)
		if err != nil {
			t.Fatal(err)
		}
		if ov.Status != PROverlapStatusResolved || ov.Action != PROverlapActionKeepSeparate {
			t.Fatalf("expected ActionStack on ci-urgent child behind non-urgent parent to downgrade to resolved/keep_separate, got status=%q action=%q note=%q", ov.Status, ov.Action, ov.OutcomeNote)
		}
		if !strings.Contains(ov.OutcomeNote, "ci-urgent") {
			t.Fatalf("expected outcome note to explain ci-urgent guard, got %q", ov.OutcomeNote)
		}
		if p51 := be.pr(51); p51.BaseRef != "main" {
			t.Fatalf("ci-urgent #51 must NOT be retargeted off main, got base_ref=%q", p51.BaseRef)
		}
	})

	t.Run("keep_separate_merge_after_skipped_for_urgent_child", func(t *testing.T) {
		be, p50, p51, ovID, jobID := setupPair(t, false)
		be.endRound(jobID, "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action:           PROverlapActionKeepSeparate,
				ParentPRNumber:   50,
				ChildPRNumber:    51,
				GoalAlignment:    "Keep separate with ordering",
				ArchitecturePlan: "Merge #50 then #51",
				Summary:          "Keep separate",
			},
			"pushed": false,
		})
		ov, err := be.s.GetPROverlap(be.ctx, be.admin, ovID)
		if err != nil {
			t.Fatal(err)
		}
		if ov.Status != PROverlapStatusResolved {
			t.Fatalf("expected resolved, got %+v", ov)
		}
		var cnt int
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM pr_merge_after WHERE pr_id = ? AND after_id = ?`, p51.ID, p50.ID).Scan(&cnt); err != nil {
			t.Fatal(err)
		}
		if cnt != 0 {
			t.Fatalf("expected NO pr_merge_after row stalling ci-urgent #51 behind non-urgent #50, got %d", cnt)
		}
	})

	t.Run("explicit_blocks_dependency_allows_stacking", func(t *testing.T) {
		be, _, _, ovID, jobID := setupPair(t, true)
		be.endRound(jobID, "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action:           PROverlapActionStack,
				ParentPRNumber:   50,
				ChildPRNumber:    51,
				GoalAlignment:    "PR #50's task explicitly blocks #51's task",
				ArchitecturePlan: "Stack #51 onto #50",
				Summary:          "Warranted stack on blocking prerequisite",
			},
			"pushed": false,
		})
		ov, err := be.s.GetPROverlap(be.ctx, be.admin, ovID)
		if err != nil {
			t.Fatal(err)
		}
		if ov.Status == PROverlapStatusResolved && ov.Action == PROverlapActionKeepSeparate {
			t.Fatalf("expected explicit blocks dependency to allow stacking ci-urgent #51 onto #50, but it was downgraded: %+v", ov)
		}
		if p51 := be.pr(51); p51.BaseRef != "feat-50" {
			t.Fatalf("expected ci-urgent #51 to be retargeted onto blocking parent feat-50, got base_ref=%q (ov=%+v)", p51.BaseRef, ov)
		}
	})

	t.Run("person_merge_after_allows_but_agent_merge_after_blocked", func(t *testing.T) {
		be, p50, p51, _, _ := setupPair(t, false)
		now := be.clockNow().UnixMilli()
		// Verify prToSummary propagated Urgent=true through service detection (7363.12).
		if sum := prToSummary(p51); !sum.Urgent {
			t.Fatalf("expected prToSummary(#51).Urgent = true")
		}
		if sum := prToSummary(p50); sum.Urgent {
			t.Fatalf("expected prToSummary(#50).Urgent = false")
		}

		// Agent-set pr_merge_after (created_by set + created_agent non-empty) must NOT bypass ci-urgent guard (7363.2).
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pr_merge_after(pr_id, after_id, created_at, created_by, created_agent) VALUES (?, ?, ?, ?, 'claude')`,
			p51.ID, p50.ID, now, be.admin.User.ID); err != nil {
			t.Fatal(err)
		}
		if why := be.s.prBlockedForAutoParent(be.ctx, p50, p51); !strings.Contains(why, "ci-urgent") {
			t.Fatalf("agent-set pr_merge_after must not bypass ci-urgent guard, got why=%q", why)
		}

		// Person-set pr_merge_after (created_agent == "", even if created_by is NULL after user delete; 7363.5) DOES allow stacking.
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_merge_after SET created_by = NULL, created_agent = '' WHERE pr_id = ? AND after_id = ?`,
			p51.ID, p50.ID); err != nil {
			t.Fatal(err)
		}
		if why := be.s.prBlockedForAutoParent(be.ctx, p50, p51); why != "" {
			t.Fatalf("person-set pr_merge_after (created_agent='') should allow stacking, got why=%q", why)
		}
	})

	t.Run("keep_separate_with_explicit_blocks_records_merge_after", func(t *testing.T) {
		be, p50, p51, ovID, jobID := setupPair(t, true)
		be.endRound(jobID, "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action:           PROverlapActionKeepSeparate,
				ParentPRNumber:   50,
				ChildPRNumber:    51,
				GoalAlignment:    "Keep separate with explicit dependency",
				ArchitecturePlan: "Merge #50 then #51",
				Summary:          "Keep separate",
			},
			"pushed": false,
		})
		ov, err := be.s.GetPROverlap(be.ctx, be.admin, ovID)
		if err != nil || ov.Status != PROverlapStatusResolved {
			t.Fatalf("expected resolved, got %+v err=%v", ov, err)
		}
		var cnt int
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM pr_merge_after WHERE pr_id = ? AND after_id = ?`, p51.ID, p50.ID).Scan(&cnt); err != nil {
			t.Fatal(err)
		}
		if cnt != 1 {
			t.Fatalf("expected pr_merge_after row when explicit blocks dependency warrants ordering, got %d", cnt)
		}
	})

	t.Run("stage2_dispatch_guard_records_keep_separate_when_child_becomes_urgent", func(t *testing.T) {
		be, p50, p51, ovID, _ := setupPair(t, false)
		// Simulate Stage 1 already transitioned to StageApply/ActionStack (e.g. before #51 was labeled ci-urgent),
		// with base still on main so Stage-2 dispatch runs the pre-retarget guard (7363.1).
		decJSON := `{"action":"stack","parent_pr_number":50,"child_pr_number":51,"summary":"stack 51 on 50"}`
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps
			SET status = ?, stage = ?, action = ?, parent_pr_id = ?, child_pr_id = ?, target_pr_id = ?,
			    runner_job_id = NULL, decision_json = ?
			WHERE id = ?`,
			PROverlapStatusApplying, "apply", PROverlapActionStack, p50.ID, p51.ID, p51.ID, decJSON, ovID); err != nil {
			t.Fatal(err)
		}
		if err := be.s.dispatchPROverlapReconcile(be.ctx, ovID); err != nil {
			t.Fatal(err)
		}
		ov, err := be.s.GetPROverlap(be.ctx, be.admin, ovID)
		if err != nil {
			t.Fatal(err)
		}
		if ov.Status != PROverlapStatusResolved || ov.Action != PROverlapActionKeepSeparate {
			t.Fatalf("expected Stage-2 guard to record resolved/keep_separate, got status=%q action=%q note=%q", ov.Status, ov.Action, ov.OutcomeNote)
		}
		if p51After := be.pr(51); p51After.BaseRef != "main" {
			t.Fatalf("Stage-2 guard must not retarget ci-urgent #51 off main, got %q", p51After.BaseRef)
		}
	})

	t.Run("stage2_already_retargeted_reverts_base_when_child_becomes_urgent", func(t *testing.T) {
		be, p50, p51, ovID, _ := setupPair(t, false)
		// Simulate the REAL Stage-1 -> Stage-2 flow: Stage 1 ran while #51 was non-urgent,
		// retargeted #51 onto feat-50, and transitioned the row to StageApply/ActionStack.
		// Then #51 is labeled ci-urgent before Stage 2 dispatches (c12781 / 7371.1).
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'feat-50' WHERE id = ?`, p51.ID); err != nil {
			t.Fatal(err)
		}
		decJSON := `{"action":"stack","parent_pr_number":50,"child_pr_number":51,"summary":"stack 51 on 50"}`
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps
			SET status = ?, stage = ?, action = ?, parent_pr_id = ?, child_pr_id = ?, target_pr_id = ?,
			    runner_job_id = NULL, decision_json = ?
			WHERE id = ?`,
			PROverlapStatusApplying, "apply", PROverlapActionStack, p50.ID, p51.ID, p51.ID, decJSON, ovID); err != nil {
			t.Fatal(err)
		}
		jobsBefore := len(overlapReconcileJobs(t, be))
		if err := be.s.dispatchPROverlapReconcile(be.ctx, ovID); err != nil {
			t.Fatal(err)
		}
		ov, err := be.s.GetPROverlap(be.ctx, be.admin, ovID)
		if err != nil {
			t.Fatal(err)
		}
		if ov.Status != PROverlapStatusResolved || ov.Action != PROverlapActionKeepSeparate {
			t.Fatalf("expected already-retargeted Stage-2 guard to downgrade to resolved/keep_separate, got status=%q action=%q note=%q", ov.Status, ov.Action, ov.OutcomeNote)
		}
		if p51After := be.pr(51); p51After.BaseRef != "main" {
			t.Fatalf("expected ci-urgent #51 base_ref reverted from feat-50 back to main, got %q", p51After.BaseRef)
		}
		if jobsAfter := len(overlapReconcileJobs(t, be)); jobsAfter != jobsBefore {
			t.Fatalf("expected NO Stage-2 job enqueued after urgent downgrade, before=%d after=%d", jobsBefore, jobsAfter)
		}
	})

	t.Run("urgent_activity_clears_stale_reconcile_merge_after_preserves_person_edge", func(t *testing.T) {
		be, p50, p51, _, _ := setupPair(t, false)
		now := be.clockNow().UnixMilli()
		// Insert a stale waypoint/pr-reconcile ordering edge (#51 after #50) created before #51 became urgent.
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pr_merge_after(pr_id, after_id, created_at, created_agent) VALUES (?, ?, ?, ?)`,
			p51.ID, p50.ID, now, "waypoint/pr-reconcile"); err != nil {
			t.Fatal(err)
		}
		// Trigger EvPRActivity("urgent") via onPROverlapEvent.
		be.s.onPROverlapEvent(be.ctx, &Event{Kind: EvPRActivity, New: "urgent", Data: map[string]any{"pr_id": p51.ID}})
		be.s.Wait()
		var cnt int
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM pr_merge_after WHERE pr_id = ? AND after_id = ?`, p51.ID, p50.ID).Scan(&cnt); err != nil {
			t.Fatal(err)
		}
		if cnt != 0 {
			t.Fatalf("expected EvPRActivity(urgent) to clear stale waypoint/pr-reconcile merge_after row, got %d", cnt)
		}

		// Person-set merge_after (created_agent='') must NOT be deleted on urgent activity.
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO pr_merge_after(pr_id, after_id, created_at, created_by, created_agent) VALUES (?, ?, ?, ?, '')`,
			p51.ID, p50.ID, now, be.admin.User.ID); err != nil {
			t.Fatal(err)
		}
		be.s.onPROverlapEvent(be.ctx, &Event{Kind: EvPRActivity, New: "urgent", Data: map[string]any{"pr_id": p51.ID}})
		be.s.Wait()
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM pr_merge_after WHERE pr_id = ? AND after_id = ?`, p51.ID, p50.ID).Scan(&cnt); err != nil {
			t.Fatal(err)
		}
		if cnt != 1 {
			t.Fatalf("expected person-set merge_after row to remain intact on urgent activity, got %d", cnt)
		}
	})

	t.Run("action_consolidate_downgraded_when_closing_urgent_into_non_urgent", func(t *testing.T) {
		be, _, _, ovID, jobID := setupPair(t, false)
		be.endRound(jobID, "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action:           PROverlapActionConsolidate,
				KeepPRNumber:     50,
				ClosePRNumber:    51,
				GoalAlignment:    "Combine into #50",
				ArchitecturePlan: "Fold #51 into non-urgent #50 and close #51",
				Summary:          "Consolidate #51 into #50",
			},
			"pushed": false,
		})
		ov, err := be.s.GetPROverlap(be.ctx, be.admin, ovID)
		if err != nil {
			t.Fatal(err)
		}
		if ov.Status != PROverlapStatusResolved || ov.Action != PROverlapActionKeepSeparate {
			t.Fatalf("expected ActionConsolidate closing ci-urgent #51 into non-urgent #50 to downgrade to resolved/keep_separate, got status=%q action=%q note=%q", ov.Status, ov.Action, ov.OutcomeNote)
		}
	})

	t.Run("build_overlap_context_uses_fresh_urgent_suggested_parent", func(t *testing.T) {
		be, p50, p51, ovID, _ := setupPair(t, false)
		row := &prOverlapRow{
			ID:                  ovID,
			Repo:                "me/app",
			BaseRef:             "main",
			Stage:               proverlap.StageAssess,
			Severity:            "high",
			SuggestedParentPRID: p50.ID, // stale non-urgent parent stored before #51 became urgent
		}
		rctx, _ := be.s.buildPROverlapContext(be.ctx, row, p50, p51, be.p.ID, be.admin.User.ID, p51, p50, diff, diff)
		if rctx.Signal.SuggestedParentID != p51.ID || rctx.Signal.SuggestedChildID != p50.ID {
			t.Fatalf("expected buildPROverlapContext (Stage 1) to use fresh urgent SuggestedParentID=%d, got parent=%d child=%d note=%q",
				p51.ID, rctx.Signal.SuggestedParentID, rctx.Signal.SuggestedChildID, rctx.Signal.SuggestedOrderNote)
		}
		// In Stage 2, preserve the approved Stage-1 stack order so the evidence
		// section never disagrees with PriorDecision (c12893).
		rowStage2 := *row
		rowStage2.Stage = proverlap.StageApply
		rowStage2.ParentPRID = p50.ID
		rowStage2.ChildPRID = p51.ID
		rctx2, _ := be.s.buildPROverlapContext(be.ctx, &rowStage2, p50, p51, be.p.ID, be.admin.User.ID, p51, p50, diff, diff)
		if rctx2.Signal.SuggestedParentID != p50.ID || rctx2.Signal.SuggestedChildID != p51.ID {
			t.Fatalf("expected buildPROverlapContext (Stage 2) to keep approved ParentPRID=%d/ChildPRID=%d, got parent=%d child=%d",
				p50.ID, p51.ID, rctx2.Signal.SuggestedParentID, rctx2.Signal.SuggestedChildID)
		}
	})

	// Races: ci-urgent lands on #51 after the overlap step has read it.
	unlabel := func(t *testing.T, be *bsEnv, pr *PullRequest) {
		t.Helper()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET labels = '[]' WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
	}
	assertKeptSeparate := func(t *testing.T, be *bsEnv, ovID int64) {
		t.Helper()
		be.s.Wait()
		ov, err := be.s.GetPROverlap(be.ctx, be.admin, ovID)
		if err != nil {
			t.Fatal(err)
		}
		if ov.Status != PROverlapStatusResolved || ov.Action != PROverlapActionKeepSeparate {
			t.Fatalf("expected resolved/keep_separate, got status=%q action=%q note=%q", ov.Status, ov.Action, ov.OutcomeNote)
		}
		if len(be.sg.baseEdits) != 0 || be.pr(51).BaseRef != "main" {
			t.Fatalf("ci-urgent #51 must not be retargeted, edits=%v base=%q", be.sg.baseEdits, be.pr(51).BaseRef)
		}
	}
	toApply := func(t *testing.T, be *bsEnv, ovID int64, action string, parent, child, keep, closing, target int64) {
		t.Helper()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps
			SET status = ?, stage = ?, action = ?, parent_pr_id = ?, child_pr_id = ?, keep_pr_id = ?, close_pr_id = ?,
			    target_pr_id = ?, runner_job_id = NULL
			WHERE id = ?`,
			PROverlapStatusApplying, "apply", action, nullID(parent), nullID(child), nullID(keep), nullID(closing), target, ovID); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("stage1_urgent_label_between_guard_and_retarget", func(t *testing.T) {
		be, _, p51, ovID, jobID := setupPair(t, false)
		unlabel(t, be, p51)
		// The label commits with the Stage-2 transition: after the first guard,
		// before the base change.
		if _, err := be.s.db.W.ExecContext(be.ctx, fmt.Sprintf(`CREATE TRIGGER urgent_late AFTER UPDATE OF status ON pr_overlaps
			WHEN NEW.status = 'applying'
			BEGIN UPDATE pull_requests SET labels = '["ci-urgent"]' WHERE id = %d; END`, p51.ID)); err != nil {
			t.Fatal(err)
		}
		be.endRound(jobID, "done", "", map[string]any{
			"structured": PROverlapDecision{Action: PROverlapActionStack, ParentPRNumber: 50, ChildPRNumber: 51, Summary: "stack"},
			"pushed":     false,
		})
		assertKeptSeparate(t, be, ovID)
	})

	t.Run("stage2_urgent_label_between_load_and_guard", func(t *testing.T) {
		be, p50, p51, ovID, _ := setupPair(t, false)
		unlabel(t, be, p51)
		toApply(t, be, ovID, PROverlapActionStack, p50.ID, p51.ID, 0, 0, p51.ID)
		// The dispatch reads the clock after loading both PRs and before the guard.
		now := be.clockNow()
		var once sync.Once
		be.s.SetClock(func() time.Time {
			once.Do(func() {
				if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET labels = '["ci-urgent"]' WHERE id = ?`, p51.ID); err != nil {
					t.Error(err)
				}
			})
			return now
		})
		if err := be.s.dispatchPROverlapReconcile(be.ctx, ovID); err != nil {
			t.Fatal(err)
		}
		assertKeptSeparate(t, be, ovID)
	})

	t.Run("stage2_consolidate_not_dispatched_once_close_is_urgent", func(t *testing.T) {
		be, p50, p51, ovID, _ := setupPair(t, false)
		toApply(t, be, ovID, PROverlapActionConsolidate, 0, 0, p50.ID, p51.ID, p50.ID)
		before := len(overlapReconcileJobs(t, be))
		if err := be.s.dispatchPROverlapReconcile(be.ctx, ovID); err != nil {
			t.Fatal(err)
		}
		assertKeptSeparate(t, be, ovID)
		if after := len(overlapReconcileJobs(t, be)); after != before {
			t.Fatalf("expected no Stage-2 job, before=%d after=%d", before, after)
		}
	})

	t.Run("stage2_consolidate_pushed_leaves_urgent_pr_open", func(t *testing.T) {
		be, _, p51, ovID, jobID := setupPair(t, false)
		unlabel(t, be, p51)
		be.sharedLogins() // lets an agent supersede #51
		dec := PROverlapDecision{Action: PROverlapActionConsolidate, KeepPRNumber: 50, ClosePRNumber: 51, Summary: "consolidate"}
		be.endRound(jobID, "done", "", map[string]any{"structured": dec, "pushed": false})
		be.s.Wait()
		jobs := overlapReconcileJobs(t, be)
		if len(jobs) != 2 {
			t.Fatalf("expected a Stage-2 job, got %d jobs", len(jobs))
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET labels = '["ci-urgent"]' WHERE id = ?`, p51.ID); err != nil {
			t.Fatal(err)
		}
		dec.ImplementedOnBranch, dec.ConflictsResolved = "feat-50", true
		be.endRound(jobs[1], "done", "", map[string]any{"structured": dec, "pushed": true, "commit": "50combined", "commits": []string{"50combined"}})
		be.s.Wait()
		ov, err := be.s.GetPROverlap(be.ctx, be.admin, ovID)
		if err != nil {
			t.Fatal(err)
		}
		if ov.Status != PROverlapStatusNeedsPerson || !strings.Contains(ov.OutcomeNote, "ci-urgent #51 was left open") {
			t.Fatalf("expected needs_person with #51 left open, got status=%q note=%q", ov.Status, ov.OutcomeNote)
		}
		if got := be.pr(51); got.SupersededAt != nil {
			t.Fatalf("ci-urgent #51 must not be superseded: %+v", got)
		}
	})

	t.Run("stage2_consolidate_pushed_multi_issue_urgent_not_bypassed_and_no_link_pollution", func(t *testing.T) {
		// 7456.1: closePR (#51) is linked to I1 and I2 with I1 blocking I2.
		// copyPRIssueLinks must NOT run before urgentConsolidateBlocked/SupersedePullRequest,
		// otherwise copying I1 onto keepPR (#50) synthesizes a cross-PR prerequisite
		// that bypasses the urgent guard and pollutes keepPR's external_links.
		be := newOverlapEnv(t)
		be.runnerOnline()
		setOverlapDiff(be, "50aaa", diff)
		setOverlapDiff(be, "51bbb", diff)
		i0, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Keep task 50", Type: "task"})
		if err != nil {
			t.Fatal(err)
		}
		i1, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Urgent parent task", Type: "task"})
		if err != nil {
			t.Fatal(err)
		}
		i2, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Urgent child task", Type: "task"})
		if err != nil {
			t.Fatal(err)
		}
		if err := be.s.AddRelation(be.ctx, be.admin, i1.Key, "blocks", i2.Key); err != nil {
			t.Fatal(err)
		}
		be.pullHook("opened", ForgePR{
			Number: 50, Title: "Normal PR 50", Author: "claude",
			Body:    "Normal PR 50\n\nCloses " + i0.Key + "\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
			BaseRef: "main", HeadRef: "feat-50", HeadRepo: "me/app", HeadSHA: "50aaa", State: "open",
		})
		be.s.Wait()
		be.pullHook("opened", ForgePR{
			Number: 51, Title: "PR 51", Author: "claude",
			Body:    "PR 51\n\nCloses " + i1.Key + "\nCloses " + i2.Key + "\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
			BaseRef: "main", HeadRef: "feat-51", HeadRepo: "me/app", HeadSHA: "51bbb", State: "draft",
		})
		be.s.Wait()
		p50, p51 := be.pr(50), be.pr(51)
		ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, p50.ID)
		if err != nil || len(ovs) != 1 || ovs[0].RunnerJobID == 0 {
			t.Fatalf("expected 1 queued overlap, got %+v err=%v", ovs, err)
		}
		ovID, jobID := ovs[0].ID, ovs[0].RunnerJobID
		be.sharedLogins()
		dec := PROverlapDecision{Action: PROverlapActionConsolidate, KeepPRNumber: 50, ClosePRNumber: 51, Summary: "consolidate"}
		be.endRound(jobID, "done", "", map[string]any{"structured": dec, "pushed": false})
		be.s.Wait()
		jobs := overlapReconcileJobs(t, be)
		if len(jobs) != 2 {
			t.Fatalf("expected Stage-2 job, got %d jobs", len(jobs))
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET labels = '["ci-urgent"]' WHERE id = ?`, p51.ID); err != nil {
			t.Fatal(err)
		}
		dec.ImplementedOnBranch, dec.ConflictsResolved = "feat-50", true
		be.endRound(jobs[1], "done", "", map[string]any{"structured": dec, "pushed": true, "commit": "50combined", "commits": []string{"50combined"}})
		be.s.Wait()
		ov, err := be.s.GetPROverlap(be.ctx, be.admin, ovID)
		if err != nil {
			t.Fatal(err)
		}
		if ov.Status != PROverlapStatusNeedsPerson || !strings.Contains(ov.OutcomeNote, "ci-urgent #51 was left open") {
			t.Fatalf("expected needs_person leaving ci-urgent #51 open, got status=%q note=%q", ov.Status, ov.OutcomeNote)
		}
		if got := be.pr(51); got.SupersededAt != nil {
			t.Fatalf("ci-urgent multi-issue #51 must NOT be superseded: %+v", got)
		}
		var copiedLinks int
		if err := be.s.db.R.QueryRowContext(be.ctx,
			`SELECT count(*) FROM external_links WHERE number = 50 AND issue_id IN (?, ?)`, i1.ID, i2.ID).Scan(&copiedLinks); err != nil {
			t.Fatal(err)
		}
		if copiedLinks != 0 {
			t.Fatalf("expected NO closePR issue links copied onto keepPR #50 when #51 stayed open, got %d", copiedLinks)
		}
	})

	t.Run("stage2_dispatch_urgent_label_during_diff_io_downgrades_and_reverts", func(t *testing.T) {
		// 7456.2: ci-urgent added during readPRDiffForOverlap must prevent Stage-2
		// enqueue for both already-retargeted ActionStack and ActionConsolidate.
		for _, action := range []string{PROverlapActionStack, PROverlapActionConsolidate} {
			t.Run(action, func(t *testing.T) {
				be, p50, p51, ovID, _ := setupPair(t, false)
				unlabel(t, be, p51)
				hf := &overlapHookForge{shipForge: be.sg}
				be.s.Forges = hf
				var once sync.Once
				hf.onDiffCtx = func(ctx context.Context, _ string) {
					once.Do(func() {
						if _, err := be.s.SetPRUrgent(be.ctx, be.admin, p51.ID, true); err != nil {
							t.Errorf("SetPRUrgent during diff I/O: %v", err)
						}
					})
				}
				if action == PROverlapActionStack {
					if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'feat-50' WHERE id = ?`, p51.ID); err != nil {
						t.Fatal(err)
					}
					toApply(t, be, ovID, PROverlapActionStack, p50.ID, p51.ID, 0, 0, p51.ID)
				} else {
					toApply(t, be, ovID, PROverlapActionConsolidate, 0, 0, p50.ID, p51.ID, p50.ID)
				}
				jobsBefore := len(overlapReconcileJobs(t, be))
				if err := be.s.dispatchPROverlapReconcile(be.ctx, ovID); err != nil {
					t.Fatal(err)
				}
				be.s.Wait()
				ov, err := be.s.GetPROverlap(be.ctx, be.admin, ovID)
				if err != nil {
					t.Fatal(err)
				}
				if ov.Status != PROverlapStatusResolved || ov.Action != PROverlapActionKeepSeparate {
					t.Fatalf("expected downgrade to resolved/keep_separate when urgent landed during diff I/O, got status=%q action=%q note=%q", ov.Status, ov.Action, ov.OutcomeNote)
				}
				if jobsAfter := len(overlapReconcileJobs(t, be)); jobsAfter != jobsBefore {
					t.Fatalf("expected NO Stage-2 job enqueued, before=%d after=%d", jobsBefore, jobsAfter)
				}
				if got := be.pr(51); got.BaseRef != "main" {
					t.Fatalf("expected #51 base_ref on main, got %q", got.BaseRef)
				}
			})
		}
	})

	t.Run("retarget_undoes_forge_base_if_urgent_commits_during_edit", func(t *testing.T) {
		// c12889: if ci-urgent commits while EditPRBase is in flight,
		// retargetPRUnlessBlocked catches it inside s.write, undoes the forge
		// base edit back to main, and returns a non-empty block reason.
		be, p50, p51, _, _ := setupPair(t, false)
		unlabel(t, be, p51)
		hf := &overlapHookForge{shipForge: be.sg}
		be.s.Forges = hf
		var once sync.Once
		hf.onEditBase = func(number int, base string) {
			if number == 51 && base == "feat-50" {
				once.Do(func() {
					if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET labels = '["ci-urgent"]' WHERE id = ?`, p51.ID); err != nil {
						t.Errorf("set ci-urgent during EditPRBase: %v", err)
					}
				})
			}
		}
		f, err := be.s.forgeByID(be.ctx, p50.ForgeID)
		if err != nil {
			t.Fatal(err)
		}
		why, err := be.s.retargetPRUnlessBlocked(be.ctx, f, be.p.ID, p50, p51, "stack")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(why, "ci-urgent") {
			t.Fatalf("expected ci-urgent block reason after in-flight label, got %q", why)
		}
		if got := be.pr(51); got.BaseRef != "main" {
			t.Fatalf("expected DB base_ref to stay main, got %q", got.BaseRef)
		}
		if len(be.sg.baseEdits) != 2 || be.sg.baseEdits[0] != "51:feat-50" || be.sg.baseEdits[1] != "51:main" {
			t.Fatalf("expected EditPRBase to undo back to main, got edits=%v", be.sg.baseEdits)
		}
	})

	t.Run("urgent_label_added_on_forge_unblocks_queued_stage2_stack_and_reverts_base", func(t *testing.T) {
		// c12890 + 7456.3: adding ci-urgent on the forge cancels an unclaimed
		// queued Stage-2 stack job, reverts the child's base back to main, and
		// downgrades the overlap to resolved/keep_separate.
		be, _, p51, ovID, jobID := setupPair(t, false)
		unlabel(t, be, p51)
		be.endRound(jobID, "done", "", map[string]any{
			"structured": PROverlapDecision{Action: PROverlapActionStack, ParentPRNumber: 50, ChildPRNumber: 51, Summary: "stack"},
			"pushed":     false,
		})
		be.s.Wait()
		jobs := overlapReconcileJobs(t, be)
		if len(jobs) != 2 {
			t.Fatalf("expected queued Stage-2 job, got %d jobs", len(jobs))
		}
		if be.pr(51).BaseRef != "feat-50" {
			t.Fatalf("precondition: expected #51 retargeted onto feat-50, got %q", be.pr(51).BaseRef)
		}
		be.pullHook("labeled", ForgePR{
			Number: 51, Title: "Urgent PR 51", Author: "claude", Body: p51.Title,
			BaseRef: "feat-50", HeadRef: "feat-51", HeadRepo: "me/app", HeadSHA: "51bbb", State: "draft",
			Labels: []string{"ci-urgent"},
		})
		be.s.Wait()
		ov, err := be.s.GetPROverlap(be.ctx, be.admin, ovID)
		if err != nil {
			t.Fatal(err)
		}
		if ov.Status != PROverlapStatusResolved || ov.Action != PROverlapActionKeepSeparate {
			t.Fatalf("expected forge ci-urgent label to downgrade queued Stage-2 stack, got status=%q action=%q note=%q", ov.Status, ov.Action, ov.OutcomeNote)
		}
		if got := be.pr(51); got.BaseRef != "main" {
			t.Fatalf("expected #51 base_ref reverted to main, got %q", got.BaseRef)
		}
		var jState string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT state FROM runner_jobs WHERE id = ?`, jobs[1]).Scan(&jState); err != nil {
			t.Fatal(err)
		}
		if jState != "cancelled" {
			t.Fatalf("expected queued Stage-2 job to be cancelled, got %q", jState)
		}
	})

	t.Run("forge_urgent_toggle_recomputes_suggested_parent", func(t *testing.T) {
		// c12890 + c12892: adding and removing ci-urgent on the forge both
		// notify overlap detection so suggested_parent_pr_id stays current.
		be := newOverlapEnv(t)
		setOverlapDiff(be, "50aaa", diff)
		setOverlapDiff(be, "51bbb", diff)
		be.pullHook("opened", ForgePR{
			Number: 50, Title: "PR 50", Author: "claude", Body: "PR 50",
			BaseRef: "main", HeadRef: "feat-50", HeadRepo: "me/app", HeadSHA: "50aaa", State: "open",
		})
		be.s.Wait()
		be.pullHook("opened", ForgePR{
			Number: 51, Title: "PR 51", Author: "claude", Body: "PR 51",
			BaseRef: "main", HeadRef: "feat-51", HeadRepo: "me/app", HeadSHA: "51bbb", State: "draft",
		})
		be.s.Wait()
		p50, p51 := be.pr(50), be.pr(51)
		ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, p50.ID)
		if err != nil || len(ovs) != 1 {
			t.Fatalf("expected 1 overlap, got %+v err=%v", ovs, err)
		}
		if ovs[0].SuggestedParentPRID != p50.ID {
			t.Fatalf("precondition: expected non-urgent open #50 as suggested parent, got %d", ovs[0].SuggestedParentPRID)
		}
		// Add ci-urgent on forge -> suggested parent flips to #51.
		be.pullHook("labeled", ForgePR{
			Number: 51, Title: "PR 51", Author: "claude", Body: "PR 51",
			BaseRef: "main", HeadRef: "feat-51", HeadRepo: "me/app", HeadSHA: "51bbb", State: "draft",
			Labels: []string{"ci-urgent"},
		})
		be.s.Wait()
		ov, err := be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if ov.SuggestedParentPRID != p51.ID {
			t.Fatalf("expected forge ci-urgent add to flip suggested_parent_pr_id to #51 (%d), got %d", p51.ID, ov.SuggestedParentPRID)
		}
		// Remove ci-urgent on forge -> suggested parent flips back to #50.
		be.pullHook("unlabeled", ForgePR{
			Number: 51, Title: "PR 51", Author: "claude", Body: "PR 51",
			BaseRef: "main", HeadRef: "feat-51", HeadRepo: "me/app", HeadSHA: "51bbb", State: "draft",
			Labels: []string{},
		})
		be.s.Wait()
		ov, err = be.s.GetPROverlap(be.ctx, be.admin, ovs[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if ov.SuggestedParentPRID != p50.ID {
			t.Fatalf("expected forge ci-urgent removal to flip suggested_parent_pr_id back to #50 (%d), got %d", p50.ID, ov.SuggestedParentPRID)
		}
	})

	t.Run("stage2_consolidate_and_babysit_dispatch_do_not_deadlock", func(t *testing.T) {
		// 7456.4: removing prUrgencyLocks eliminates the AB-BA lock-order
		// inversion between babysitLocks -> overlapLocks -> prUrgencyLocks and
		// overlapLocks -> prUrgencyLocks -> babysitLocks.
		be, p50, p51, ov1ID, _ := setupPair(t, false)
		unlabel(t, be, p51)
		be.sharedLogins()
		toApply(t, be, ov1ID, PROverlapActionStack, p50.ID, p51.ID, 0, 0, p51.ID)

		// Second PR (#52) consolidating #51 in a separate overlap row ov2.
		setOverlapDiff(be, "52ccc", diff)
		be.pullHook("opened", ForgePR{
			Number: 52, Title: "PR 52", Author: "claude",
			Body:    "PR 52\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
			BaseRef: "main", HeadRef: "feat-52", HeadRepo: "me/app", HeadSHA: "52ccc", State: "open",
		})
		be.s.Wait()
		p52 := be.pr(52)
		var ov2ID int64
		if err := be.s.db.R.QueryRowContext(be.ctx,
			`SELECT id FROM pr_overlaps WHERE low_pr_id = ? AND high_pr_id = ?`, p51.ID, p52.ID).Scan(&ov2ID); err != nil {
			t.Fatal(err)
		}
		// Clear any Stage-1 overlap job on (#50, #52) so ov2 can dispatch its Stage-2 job cleanly.
		if _, err := be.s.db.W.ExecContext(be.ctx,
			`UPDATE pr_overlaps SET status = ?, runner_job_id = NULL WHERE id NOT IN (?, ?)`,
			PROverlapStatusResolved, ov1ID, ov2ID); err != nil {
			t.Fatal(err)
		}
		toApply(t, be, ov2ID, PROverlapActionConsolidate, 0, 0, p52.ID, p51.ID, p52.ID)
		dec := PROverlapDecision{
			Action: PROverlapActionConsolidate, KeepPRNumber: 52, ClosePRNumber: 51,
			ImplementedOnBranch: "feat-52", ConflictsResolved: true, Summary: "consolidate",
		}
		if err := be.s.dispatchPROverlapReconcile(be.ctx, ov2ID); err != nil {
			t.Fatal(err)
		}
		var ov2Job int64
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT coalesce(runner_job_id, 0) FROM pr_overlaps WHERE id = ?`, ov2ID).Scan(&ov2Job); err != nil || ov2Job == 0 {
			t.Fatalf("expected ov2 Stage-2 job, got %d err=%v", ov2Job, err)
		}

		// Concurrently run dispatchOwedPROverlapApply under babysitLocks[p51.ID]
		// while handleReconcileJobFinished supersedes p51 (acquiring babysitLocks[p51.ID]).
		done := make(chan struct{})
		go func() {
			defer close(done)
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				unlock := be.s.babysitLocks.lock(p51.ID)
				defer unlock()
				_, _ = be.s.dispatchOwedPROverlapApply(be.ctx, ov1ID)
			}()
			go func() {
				defer wg.Done()
				be.endRound(ov2Job, "done", "", map[string]any{
					"structured": dec, "pushed": true, "commit": "52combined", "commits": []string{"52combined"},
				})
			}()
			wg.Wait()
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("deadlock between dispatchOwedPROverlapApply (babysitLocks) and ActionConsolidate supersede")
		}
	})

	t.Run("label_pr_urgent_preserves_concurrent_labels", func(t *testing.T) {
		// 7456.5: labelPRUrgent re-reads pull_requests.labels inside s.write so
		// labels added concurrently while ChangePRLabels is in flight are kept.
		be, _, p51, _, _ := setupPair(t, false)
		unlabel(t, be, p51)
		hf := &overlapHookForge{shipForge: be.sg}
		be.s.Forges = hf
		hf.onChangeLabels = func(number int, _, _ []string) {
			if number == 51 {
				if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET labels = '["needs-review"]' WHERE id = ?`, p51.ID); err != nil {
					t.Errorf("concurrent label update: %v", err)
				}
			}
		}
		if _, err := be.s.SetPRUrgent(be.ctx, be.admin, p51.ID, true); err != nil {
			t.Fatal(err)
		}
		got := be.pr(51)
		if !got.urgent() || !slices.Contains(got.Labels, "needs-review") {
			t.Fatalf("expected both ci-urgent and concurrent needs-review labels preserved, got %v", got.Labels)
		}
	})

	orderBehind50 := func(t *testing.T, be *bsEnv, p50, p51 *PullRequest) {
		t.Helper()
		unlabel(t, be, p51)
		if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT OR REPLACE INTO pr_merge_after(pr_id, after_id, created_at, created_agent)
			VALUES (?, ?, ?, 'waypoint/pr-reconcile')`, p51.ID, p50.ID, be.s.nowMS()); err != nil {
			t.Fatal(err)
		}
	}
	ordered := func(t *testing.T, be *bsEnv, p50, p51 *PullRequest) bool {
		t.Helper()
		var n int
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM pr_merge_after WHERE pr_id = ? AND after_id = ?`, p51.ID, p50.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n > 0
	}

	t.Run("urgent_label_added_on_forge_clears_ordering", func(t *testing.T) {
		be, p50, p51, _, _ := setupPair(t, false)
		orderBehind50(t, be, p50, p51)
		be.pullHook("labeled", ForgePR{
			Number: 51, Title: "Urgent PR 51", Author: "claude", Body: p51.Title,
			BaseRef: "main", HeadRef: "feat-51", HeadRepo: "me/app", HeadSHA: "51bbb", State: "draft",
			Labels: []string{"ci-urgent"},
		})
		be.s.Wait()
		if ordered(t, be, p50, p51) {
			t.Fatal("expected the reconcile merge_after to be cleared once #51 was labelled ci-urgent on the forge")
		}
	})
}
