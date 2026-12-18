package core

import (
	"encoding/json"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core/proverlap"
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
//  3. Non-Claude (Antigravity) reconciliation dispatch + babysit deferral.
//  4. Automatic stacking (forge base retarget + DB update + stack merge wait).
func TestPROverlapDetectionContextInjectionAndAutoStack(t *testing.T) {
	be := newBabysitEnv(t)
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

	// Attach a verified human prompt to iss1.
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

	// Inspect the queued runner job: must use Antigravity (non-Claude), check out
	// the suggested child (#841) with Target=#845's branch, and automatically inject
	// BOTH task prompts, verbatim human prompt, linked project goal body, parent
	// goal, and approved ADR!
	aj := overlapJobInput(t, be, ov.RunnerJobID)
	if aj.CLI != assessorCLI || aj.Model != assessorModel {
		t.Errorf("reconcile CLI/model = %q/%q, want %q/%q", aj.CLI, aj.Model, assessorCLI, assessorModel)
	}
	if aj.Branch != pr841.HeadRef || aj.Target != pr845.HeadRef || !aj.Push {
		t.Errorf("job branch/target/push = %q/%q/%v, want %q/%q/true", aj.Branch, aj.Target, aj.Push, pr841.HeadRef, pr845.HeadRef)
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
		"internal/core/babysit.go",
		iss2.Key + " (PR #841) follows " + iss1.Key + " (PR #845)",
	} {
		if !strings.Contains(aj.Prompt, want) {
			t.Errorf("reconciliation prompt missing automatically injected context %q", want)
		}
	}

	// Verify active babysit defers while reconciliation is queued/running.
	be.drain()
	b := be.start(pr845)
	be.sg.setChecks(pr845.HeadSHA, CommitCheck{Name: "ci / test", State: CheckFailed})
	be.poll()
	be.s.babysitStep(be.ctx, pr845.ID, true)
	be.s.Wait()
	bNow, err := be.s.latestBabysit(be.ctx, be.s.db.R, pr845.ID)
	if err != nil || bNow == nil {
		t.Fatalf("latestBabysit: %v", err)
	}
	if bNow.JobID != 0 {
		t.Errorf("expected babysit to defer while reconciliation is active, but dispatched job %d", bNow.JobID)
	}
	if !strings.Contains(bNow.Wait, "waiting for PR overlap reconciliation") {
		t.Errorf("expected babysit wait about PR overlap reconciliation, got %q (started %v)", bNow.Wait, b.State)
	}

	// Complete the reconciliation job with a structured "stack" decision + pushed commits.
	decision := PROverlapDecision{
		Action:              PROverlapActionStack,
		ParentPRNumber:      845,
		ChildPRNumber:       841,
		GoalAlignment:       "PR #845 stabilizes quota fallback; stacking #841 layers OpenLLMs bar routing cleanly on top.",
		ArchitecturePlan:    "Keep quota fallback helper in #845 and consume OpenLLMs bars in #841.",
		Summary:             "Stacked #841 onto #845 and resolved babysit.go conflict.",
		ImplementedOnBranch: pr841.HeadRef,
		ConflictsResolved:   true,
	}
	be.endRound(ov.RunnerJobID, "done", "", map[string]any{
		"structured": decision,
		"pushed":     true,
		"commits":    []string{"reconciledsha111"},
	})

	// Verify automatic stacking: forge base retargeted + DB updated + stack wait active!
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
	rd, err := be.s.readinessFor(be.ctx, updated841, true)
	if err != nil {
		t.Fatal(err)
	}
	if r := mergeWaitIn(rd.Reasons); !isStackWait(r) || !strings.Contains(r, "#845") {
		t.Errorf("expected stack merge wait on #845 after auto-stacking, got reasons %v", rd.Reasons)
	}

	// Verify overlap record finalized cleanly.
	finalOv, err := be.s.GetPROverlap(be.ctx, be.admin, ov.ID)
	if err != nil {
		t.Fatal(err)
	}
	if finalOv.Status != PROverlapStatusReconciled || finalOv.Action != PROverlapActionStack ||
		finalOv.ParentPRID != pr845.ID || finalOv.ChildPRID != pr841.ID {
		t.Fatalf("unexpected final overlap state: %+v", finalOv)
	}
}

// TestPROverlapTwoStageFlippedStackOrder verifies that when the reconciliation
// agent decides to flip the suggested stack order (so the chosen child was NOT
// the checked-out branch in Stage 1), Waypoint retargets the chosen child and
// automatically dispatches Stage 2 (apply) on that child branch with the Stage 1
// architectural plan injected.
func TestPROverlapTwoStageFlippedStackOrder(t *testing.T) {
	be := newBabysitEnv(t)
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

	// Stage 1 should be queued automatically on #11 (suggested child).
	jobs := overlapReconcileJobs(t, be)
	if len(jobs) != 1 {
		t.Fatalf("expected 1 Stage-1 reconciliation job, got %d", len(jobs))
	}
	aj1 := overlapJobInput(t, be, jobs[0])
	if aj1.Branch != "feat-11" {
		t.Fatalf("Stage 1 branch = %q, want feat-11", aj1.Branch)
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
	if aj2.Branch != "feat-10" || aj2.Target != "feat-11" {
		t.Fatalf("Stage 2 branch/target = %q/%q, want feat-10/feat-11", aj2.Branch, aj2.Target)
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
		"commits":    []string{"merged10onto11"},
	})
	ovs, err := be.s.ListPROverlaps(be.ctx, be.admin, be.pr(10).ID)
	if err != nil || len(ovs) != 1 || ovs[0].Status != PROverlapStatusReconciled {
		t.Fatalf("expected reconciled after Stage 2, got %+v err=%v", ovs, err)
	}
}

// TestPROverlapConsolidateAndHumanSafety verifies:
//  1. Consolidating two agent PRs copies linked issues and supersedes/closes
//     close_pr ONLY after keep_pr's push succeeds.
//  2. Consolidating a person-authored PR escalates to needs_person instead of
//     auto-closing it.
func TestPROverlapConsolidateAndHumanSafety(t *testing.T) {
	be := newBabysitEnv(t)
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
		t.Fatalf("expected 1 reconcile job, got %d", len(jobs))
	}

	// Stage 1 checked out feat-21 (#21). Consolidate into #21 with pushed=true.
	cons := PROverlapDecision{
		Action:              PROverlapActionConsolidate,
		KeepPRNumber:        21,
		ClosePRNumber:       20,
		GoalAlignment:       "Combining both into #21 eliminates duplicate routing logic.",
		ArchitecturePlan:    "Keep unified handler in #21.",
		Summary:             "Consolidated #20 into #21.",
		ImplementedOnBranch: "feat-21",
		ConflictsResolved:   true,
	}
	be.endRound(jobs[0], "done", "", map[string]any{
		"structured": cons,
		"pushed":     true,
		"commits":    []string{"consolidated21"},
	})

	// PR #20 must now be superseded by #21, and iss20 must now be linked to #21!
	pr20 := be.pr(20)
	if pr20.SupersededAt == nil {
		t.Fatalf("expected PR #20 to be superseded after consolidation, got SupersededAt=nil")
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
	// instead it escalates cleanly to needs_person with a human request.
	t.Run("human_pr_escalates_instead_of_closing", func(t *testing.T) {
		be2 := newBabysitEnv(t)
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
		raw, _ := json.Marshal(AgentJob{CLI: assessorCLI, Model: assessorModel, Prompt: "reconcile", Repo: "https://github.com/me/app.git", Base: "agent-23", Branch: "agent-23", Push: true, Permission: AgentEditRun})
		job, err := be2.s.EnqueueRunnerJob(be2.ctx, SystemActor(), RunnerJobInput{
			Kind: JobAgent, OwnerID: be2.admin.User.ID, ProjectID: be2.p.ID, Input: raw, Source: prReconcileSource, SourceID: ovsHuman[0].ID,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := be2.s.db.W.ExecContext(be2.ctx, `UPDATE pr_overlaps SET status = 'running', runner_job_id = ?, target_pr_id = ? WHERE id = ?`,
			job.ID, be2.pr(23).ID, ovsHuman[0].ID); err != nil {
			t.Fatal(err)
		}
		be2.endRound(job.ID, "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action:              PROverlapActionConsolidate,
				KeepPRNumber:        23,
				ClosePRNumber:       22,
				GoalAlignment:       "Combined into #23.",
				ArchitecturePlan:    "Keep #23.",
				Summary:             "Consolidate human #22 into #23.",
				ImplementedOnBranch: "agent-23",
				ConflictsResolved:   true,
			},
			"pushed":  true,
			"commits": []string{"combined23"},
		})
		if be2.pr(22).SupersededAt != nil {
			t.Fatal("human-authored PR #22 was auto-superseded/closed; expected escalation to needs_person")
		}
		ovFinalHuman, err := be2.s.GetPROverlap(be2.ctx, be2.admin, ovsHuman[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if ovFinalHuman.Status != PROverlapStatusNeedsPerson || ovFinalHuman.RequestID == 0 {
			t.Fatalf("expected needs_person + RequestID for human PR consolidation, got %+v", ovFinalHuman)
		}
	})
}

// TestPROverlapKeepSeparateEscalateAndDismiss verifies keep_separate ordering,
// escalate filing a request, and DismissPROverlap cancelling queued work.
func TestPROverlapKeepSeparateEscalateAndDismiss(t *testing.T) {
	be := newBabysitEnv(t)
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
		be2 := newBabysitEnv(t)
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

// TestPROverlapQuotaAwareFallbackToNonClaudeCLI verifies that when Claude is
// quota-held and a non-Claude runner (codex) is online, reconciliation picks
// the non-Claude CLI instead of blocking on Claude quota.
func TestPROverlapQuotaAwareFallbackToNonClaudeCLI(t *testing.T) {
	be := newBabysitEnv(t)
	yes := true
	be.runner(be.admin, "codex-box", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{
			{Name: "claude", Version: "2.1", SignedIn: &yes},
			{Name: "codex", Version: "1.0", SignedIn: &yes},
		}
	})

	diff := `diff --git a/internal/core/beta.go b/internal/core/beta.go
--- a/internal/core/beta.go
+++ b/internal/core/beta.go
@@ -1,2 +1,3 @@ package core
+var b = 2
`
	setOverlapDiff(be, "50aaa", diff)
	setOverlapDiff(be, "51bbb", diff)
	be.pullHook("opened", ForgePR{
		Number: 50, Title: "PR 50", Author: "claude",
		Body:    "PR 50\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-50", HeadRepo: "me/app", HeadSHA: "50aaa", State: "open",
	})
	be.s.Wait()
	be.pullHook("opened", ForgePR{
		Number: 51, Title: "PR 51", Author: "claude",
		Body:    "PR 51\n\n🤖 Generated with [Claude Code](https://claude.com/claude-code)",
		BaseRef: "main", HeadRef: "feat-51", HeadRepo: "me/app", HeadSHA: "51bbb", State: "open",
	})
	be.s.Wait()

	jobs := overlapReconcileJobs(t, be)
	if len(jobs) != 1 {
		t.Fatalf("expected 1 reconcile job, got %d", len(jobs))
	}
	aj := overlapJobInput(t, be, jobs[0])
	if aj.CLI != "codex" {
		t.Fatalf("reconcile CLI = %q, want codex (avoiding Claude)", aj.CLI)
	}
}
