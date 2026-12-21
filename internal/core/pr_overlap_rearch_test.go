package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/proverlap"
)

// 5455.1 & c10934: A Stage-2 stack partial protected-file escalation must keep
// holding the child PR even after the parent PR merges and afterStackMerge
// retargets the child onto main — until a person answers or dismisses the
// escalation request in Waypoint.
func TestPROverlapPartialProtectedHoldSurvivesParentMergeAndResolvesOnRequest(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	diff := "diff --git a/internal/prot.go b/internal/prot.go\n--- a/internal/prot.go\n+++ b/internal/prot.go\n@@ -1,2 +1,3 @@\n+func prot() {}\n"
	setOverlapDiff(be, "250aaa", diff)
	setOverlapDiff(be, "251bbb", diff)
	setOverlapDiff(be, "251pushed", diff)
	for _, p := range []ForgePR{
		{Number: 250, Title: "Parent PR 250", HeadRef: "feat-250", HeadSHA: "250aaa"},
		{Number: 251, Title: "Child PR 251", HeadRef: "feat-251", HeadSHA: "251bbb"},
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
	dec := PROverlapDecision{
		Action: PROverlapActionStack, ParentPRNumber: 250, ChildPRNumber: 251,
		GoalAlignment: "PRIVATE_GOAL_TEXT", ArchitecturePlan: "PRIVATE_ARCH_TEXT", Summary: "stack #251 onto #250",
	}
	be.endRound(jobs[0], "done", "", map[string]any{"structured": dec, "pushed": false})
	jobs = overlapReconcileJobs(t, be)
	if len(jobs) != 2 {
		t.Fatalf("expected Stage-2 job, got %d", len(jobs))
	}

	// Stage 2 pushes partial commits while holding protected-file changes back.
	dec.ImplementedOnBranch = "feat-251"
	dec.ConflictsResolved = true
	be.endRound(jobs[1], "done", "", map[string]any{
		"structured": dec,
		"pushed":     true,
		"commit":     "251pushed",
		"commits":    []string{"251pushed"},
		"held_all":   false,
		"held_patch": "diff --git a/AGENTS.md b/AGENTS.md\n+rule\n",
	})

	// Simulate parent #250 merging and afterStackMerge retargeting #251 onto main.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET state = 'merged' WHERE id = ?`, be.pr(250).ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'main' WHERE id = ?`, be.pr(251).ID); err != nil {
		t.Fatal(err)
	}

	// 5455.1: Child #251 MUST remain held and stale cleanup MUST NOT resolve it!
	be.s.resolveStaleOverlapsForPR(be.ctx, be.pr(251))
	be.s.resolveStaleOverlapsSweep(be.ctx)
	var status string
	var reqID int64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, coalesce(request_id, 0) FROM pr_overlaps LIMIT 1`).Scan(&status, &reqID); err != nil {
		t.Fatal(err)
	}
	if status != PROverlapStatusNeedsPerson || reqID == 0 {
		t.Fatalf("5455.1: after parent merged, row = status=%q reqID=%d, want needs_person with open request", status, reqID)
	}
	if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(251)); err != nil || why == "" {
		t.Fatalf("5455.1: child #251 lost merge hold after parent merged: why=%q err=%v", why, err)
	}

	// c10951: Forge comments posted on PRs must NOT contain private LLM prose.
	for _, list := range be.sg.comments {
		for _, c := range list {
			if strings.Contains(c.Body, "PRIVATE_GOAL_TEXT") || strings.Contains(c.Body, "PRIVATE_ARCH_TEXT") {
				t.Fatalf("c10951: forge comment leaked private LLM prose: %q", c.Body)
			}
		}
	}

	// c10934: Answering the escalation request as a person clears the hold!
	if _, err := be.s.DecideRequest(be.ctx, be.admin, fmt.Sprintf("%d", reqID), RequestDecision{
		Decision: "answer",
		Text:     "Reviewed and applied manually; proceed.",
	}); err != nil {
		t.Fatalf("DecideRequest: %v", err)
	}
	be.s.Wait()

	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status FROM pr_overlaps LIMIT 1`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != PROverlapStatusDismissed {
		t.Fatalf("c10934: answering escalation request left status=%q, want dismissed", status)
	}
	if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(251)); err != nil || why != "" {
		t.Fatalf("c10934: child #251 still held after person answered request: why=%q err=%v", why, err)
	}
}

// 5455.2 & c10935: A clean pre-push Stage-2 ActionEscalate on an already-stacked
// child PR must hold BOTH parent and child and must NOT be wiped to resolved
// by stale cleanup ("pull requests are now stacked").
func TestPROverlapStage2CleanEscalateOnStackedPRKeepsHold(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	diff := "diff --git a/internal/esc.go b/internal/esc.go\n--- a/internal/esc.go\n+++ b/internal/esc.go\n@@ -1,2 +1,3 @@\n+func esc() {}\n"
	setOverlapDiff(be, "252aaa", diff)
	setOverlapDiff(be, "253bbb", diff)
	for _, p := range []ForgePR{
		{Number: 252, Title: "Parent PR 252", HeadRef: "feat-252", HeadSHA: "252aaa"},
		{Number: 253, Title: "Child PR 253", HeadRef: "feat-253", HeadSHA: "253bbb"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}

	jobs := overlapReconcileJobs(t, be)
	be.endRound(jobs[0], "done", "", map[string]any{
		"structured": PROverlapDecision{
			Action: PROverlapActionStack, ParentPRNumber: 252, ChildPRNumber: 253,
			GoalAlignment: "g", ArchitecturePlan: "stack", Summary: "stack #253 onto #252",
		},
		"pushed": false,
	})
	jobs = overlapReconcileJobs(t, be)
	if len(jobs) != 2 {
		t.Fatalf("expected Stage-2 job, got %d", len(jobs))
	}
	if got := be.pr(253).BaseRef; got != "feat-252" {
		t.Fatalf("#253 base_ref = %q, want feat-252", got)
	}

	// Stage 2 answers clean escalate without pushing.
	be.endRound(jobs[1], "done", "", map[string]any{
		"structured": PROverlapDecision{
			Action: PROverlapActionEscalate, NeedsHumanReason: "incompatible architectures",
			GoalAlignment: "conflict", ArchitecturePlan: "needs person", Summary: "cannot merge cleanly",
		},
		"pushed": false,
	})

	// Both parent #252 and stacked child #253 must be held immediately.
	if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(252)); err != nil || why == "" {
		t.Fatalf("5455.2: parent #252 lost merge hold after Stage-2 escalate: why=%q err=%v", why, err)
	}
	if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(253)); err != nil || why == "" {
		t.Fatalf("5455.2: child #253 lost merge hold after Stage-2 escalate: why=%q err=%v", why, err)
	}

	// Stale cleanup and detection must preserve needs_person.
	be.s.resolveStaleOverlapsSweep(be.ctx)
	be.s.resolveStaleOverlapsForPR(be.ctx, be.pr(252))
	be.s.resolveStaleOverlapsForPR(be.ctx, be.pr(253))
	var status string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status FROM pr_overlaps LIMIT 1`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != PROverlapStatusNeedsPerson {
		t.Fatalf("5455.2/c10935: stale cleanup wiped Stage-2 escalate to %q, want needs_person", status)
	}
}

// 5455.3: handleReconcileJobFinished must honor NoPROverlapReconcile if a
// project opts out while a Stage-1 or Stage-2 job is already in flight.
func TestPROverlapFinishHonorsProjectOptOut(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	diff := "diff --git a/internal/optout.go b/internal/optout.go\n--- a/internal/optout.go\n+++ b/internal/optout.go\n@@ -1,2 +1,3 @@\n+func optout() {}\n"
	setOverlapDiff(be, "254aaa", diff)
	setOverlapDiff(be, "255bbb", diff)
	for _, p := range []ForgePR{
		{Number: 254, Title: "PR 254", HeadRef: "feat-254", HeadSHA: "254aaa"},
		{Number: 255, Title: "PR 255", HeadRef: "feat-255", HeadSHA: "255bbb"},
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

	// Project opts out while Stage 1 is in flight.
	be.setPROverlapReconcile(false)

	be.endRound(jobs[0], "done", "", map[string]any{
		"structured": PROverlapDecision{
			Action: PROverlapActionStack, ParentPRNumber: 254, ChildPRNumber: 255,
			GoalAlignment: "g", ArchitecturePlan: "stack", Summary: "stack #255 onto #254",
		},
		"pushed": false,
	})
	if got := be.pr(255).BaseRef; got != "main" {
		t.Fatalf("5455.3: child #255 was retargeted to %q despite NoPROverlapReconcile=true", got)
	}
	if len(overlapReconcileJobs(t, be)) != 1 {
		t.Fatalf("5455.3: Stage-2 job enqueued despite NoPROverlapReconcile=true")
	}
	var status string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status FROM pr_overlaps LIMIT 1`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != PROverlapStatusResolved {
		t.Fatalf("5455.3: status = %q, want resolved", status)
	}
}

// c10933, c10936 & c10934: DismissPROverlap must reject agents (and agent
// shells) so an agent cannot clear a needs_person hold; when a person dismisses
// an overlap, its open escalation request is closed automatically.
func TestPROverlapDismissRejectsAgentsAndClosesOpenRequest(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	diff := "diff --git a/internal/dismiss.go b/internal/dismiss.go\n--- a/internal/dismiss.go\n+++ b/internal/dismiss.go\n@@ -1,2 +1,3 @@\n+func dis() {}\n"
	setOverlapDiff(be, "256aaa", diff)
	setOverlapDiff(be, "257bbb", diff)
	for _, p := range []ForgePR{
		{Number: 256, Title: "PR 256", HeadRef: "feat-256", HeadSHA: "256aaa"},
		{Number: 257, Title: "PR 257", HeadRef: "feat-257", HeadSHA: "257bbb"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}
	jobs := overlapReconcileJobs(t, be)
	be.endRound(jobs[0], "done", "", map[string]any{
		"structured": PROverlapDecision{
			Action: PROverlapActionEscalate, NeedsHumanReason: "needs human",
			GoalAlignment: "g", ArchitecturePlan: "p", Summary: "escalate",
		},
		"pushed": false,
	})
	var ovID, reqID int64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT id, coalesce(request_id, 0) FROM pr_overlaps LIMIT 1`).Scan(&ovID, &reqID); err != nil {
		t.Fatal(err)
	}
	if reqID == 0 {
		t.Fatal("expected open escalation request_id")
	}

	// Agent actor and agent-shell actor must both be refused.
	agentActor := &Actor{User: be.admin.User, Agent: "claude"}
	if _, err := be.s.DismissPROverlap(be.ctx, agentActor, ovID, "agent bypass"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("c10933: agent DismissPROverlap err=%v, want ErrForbidden", err)
	}
	shellActor := &Actor{User: be.admin.User, AgentEnv: "claude"}
	if _, err := be.s.DismissPROverlap(be.ctx, shellActor, ovID, "shell bypass"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("c10936: agent-shell DismissPROverlap err=%v, want ErrForbidden", err)
	}

	// Hold is still active after rejected agent attempts.
	if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(256)); err != nil || why == "" {
		t.Fatalf("expected merge hold intact after rejected agent dismiss, got why=%q err=%v", why, err)
	}

	// Person acting directly succeeds AND closes the linked open request.
	if _, err := be.s.DismissPROverlap(be.ctx, be.admin, ovID, "person reviewed"); err != nil {
		t.Fatalf("person DismissPROverlap: %v", err)
	}
	var reqState string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT state FROM requests WHERE id = ?`, reqID).Scan(&reqState); err != nil {
		t.Fatal(err)
	}
	if reqState == RequestOpen {
		t.Fatalf("c10934: DismissPROverlap left linked request #%d open (state=%q)", reqID, reqState)
	}
}

// c10937, c10939 & c10941: Private-project issues, relations, and goals must
// never enter the reconciliation prompt or leak through ListPROverlaps /
// GetPROverlap to viewers lacking access to those projects.
func TestPROverlapVisibilityScopingAndViewerSanitization(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	// Create a private project PRIV (only admin/runner owner can see it) and a
	// second project PUB2 attached to the same repo for a viewer with no access
	// to the primary project be.p.
	privKey, privName := "PRIV", "Private"
	privProj, err := be.s.CreateProject(be.ctx, be.admin, ProjectInput{Key: &privKey, Name: &privName})
	if err != nil {
		t.Fatal(err)
	}
	pub2Key, pub2Name := "PUB2", "Public Two"
	pub2Proj, err := be.s.CreateProject(be.ctx, be.admin, ProjectInput{Key: &pub2Key, Name: &pub2Name})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.AddProjectRepo(be.ctx, be.admin, pub2Proj.Key, be.f.ID, "me/app", false); err != nil {
		t.Fatal(err)
	}
	viewerA, err := be.s.CreateUser(be.ctx, be.admin, CreateUserInput{Username: "viewa", Email: "viewa@example.com", Password: "correct-horse-battery"})
	if err != nil {
		t.Fatal(err)
	}
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, viewerA.Email, "viewer"); err != nil {
		t.Fatal(err)
	}
	viewerB, err := be.s.CreateUser(be.ctx, be.admin, CreateUserInput{Username: "viewb", Email: "viewb@example.com", Password: "correct-horse-battery"})
	if err != nil {
		t.Fatal(err)
	}
	if err := be.s.SetMember(be.ctx, be.admin, pub2Proj.Key, viewerB.Email, "viewer"); err != nil {
		t.Fatal(err)
	}

	issPub, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Type: "task", Title: "Public task"})
	if err != nil {
		t.Fatal(err)
	}
	issPriv, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: privProj.Key, Type: "task", Title: "SECRET_PRIVATE_TASK_TITLE"})
	if err != nil {
		t.Fatal(err)
	}
	if err := be.s.AddRelation(be.ctx, be.admin, issPriv.Key, "blocks", issPub.Key); err != nil {
		t.Fatal(err)
	}

	diff := "diff --git a/internal/vis.go b/internal/vis.go\n--- a/internal/vis.go\n+++ b/internal/vis.go\n@@ -1,2 +1,3 @@\n+func vis() {}\n"
	setOverlapDiff(be, "258aaa", diff)
	setOverlapDiff(be, "259bbb", diff)
	for _, p := range []ForgePR{
		{Number: 258, Title: "PR 258", HeadRef: "feat-258", HeadSHA: "258aaa"},
		{Number: 259, Title: "PR 259", HeadRef: "feat-259", HeadSHA: "259bbb"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}
	linkPRToIssue(t, be, issPriv.ID, be.pr(258))
	linkPRToIssue(t, be, issPub.ID, be.pr(259))

	ovs, err := be.s.TriggerPROverlapCheck(be.ctx, be.admin, be.pr(259).ID)
	be.s.Wait()
	if err != nil || len(ovs) != 1 || ovs[0].RunnerJobID == 0 {
		t.Fatalf("TriggerPROverlapCheck: ovs=%+v err=%v", ovs, err)
	}

	// c10941: Private-project issue and relation must NOT enter the prompt.
	aj := overlapJobInput(t, be, ovs[0].RunnerJobID)
	if strings.Contains(aj.Prompt, issPriv.Key) || strings.Contains(aj.Prompt, "SECRET_PRIVATE_TASK_TITLE") {
		t.Fatalf("c10941: private project issue/relation leaked into reconciliation prompt")
	}

	// Complete with a decision containing private text.
	be.endRound(ovs[0].RunnerJobID, "done", "", map[string]any{
		"structured": PROverlapDecision{
			Action: PROverlapActionKeepSeparate, GoalAlignment: "PRIMARY_PROJECT_RATIONALE",
			ArchitecturePlan: "PRIMARY_ARCH", Summary: "PRIMARY_SUMMARY",
		},
		"pushed": false,
	})

	// c10939: Viewer of be.p must NOT see PRIV-1 in Relations.
	listA, err := be.s.ListPROverlaps(be.ctx, &Actor{User: viewerA}, be.pr(259).ID)
	if err != nil || len(listA) != 1 {
		t.Fatalf("ListPROverlaps(viewerA): len=%d err=%v", len(listA), err)
	}
	for _, rel := range listA[0].Relations {
		if strings.Contains(rel.Summary, issPriv.Key) || rel.SourceIssue == issPriv.Key || rel.TargetIssue == issPriv.Key {
			t.Fatalf("c10939: ListPROverlaps leaked private relation %+v to viewerA", rel)
		}
	}

	// c10937: Viewer of PUB2 (no access to primary project be.p) must get
	// redacted ContextSummary and Decision prose, and no private Relations.
	gotB, err := be.s.GetPROverlap(be.ctx, &Actor{User: viewerB}, ovs[0].ID)
	if err != nil {
		t.Fatalf("GetPROverlap(viewerB): %v", err)
	}
	if gotB.ContextSummary != "" {
		t.Fatalf("c10937: viewerB saw primary project ContextSummary=%q", gotB.ContextSummary)
	}
	if gotB.Decision != nil && (gotB.Decision.Summary != "" || gotB.Decision.GoalAlignment != "" || gotB.Decision.ArchitecturePlan != "") {
		t.Fatalf("c10937: viewerB saw primary project Decision prose=%+v", gotB.Decision)
	}
	if len(gotB.Relations) != 0 {
		t.Fatalf("c10937: viewerB saw unreadable relations=%+v", gotB.Relations)
	}
}

// c10938: A Stage-2 push must defer while a babysit_held push job is queued or
// running on targetPR, and babysit_held must defer while an overlap job is
// active on the PR.
func TestPROverlapConcurrencyWithBabysitHeld(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	diff := "diff --git a/internal/conc.go b/internal/conc.go\n--- a/internal/conc.go\n+++ b/internal/conc.go\n@@ -1,2 +1,3 @@\n+func conc() {}\n"
	setOverlapDiff(be, "260aaa", diff)
	setOverlapDiff(be, "261bbb", diff)
	for _, p := range []ForgePR{
		{Number: 260, Title: "PR 260", HeadRef: "feat-260", HeadSHA: "260aaa"},
		{Number: 261, Title: "PR 261", HeadRef: "feat-261", HeadSHA: "261bbb"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}

	// Insert an active babysit and a queued babysit_held job on #261.
	res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits(pr_id, owner_id, state, head_sha, created_at, updated_at)
		VALUES (?, ?, ?, '261bbb', ?, ?)`, be.pr(261).ID, be.admin.User.ID, BabysitWatching, be.s.nowMS(), be.s.nowMS())
	if err != nil {
		t.Fatal(err)
	}
	bid, _ := res.LastInsertId()
	if _, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAgent, OwnerID: be.admin.User.ID, ProjectID: be.p.ID,
		Input:  json.RawMessage(`{"cli":"claude","prompt":"held","repo":"https://git.example/me/app.git","base":"feat-261","branch":"feat-261","push":true}`),
		Source: babysitHeldSource, SourceID: bid, Timeout: 600,
	}); err != nil {
		t.Fatal(err)
	}

	// Stage 1 decides stack #261 onto #260 -> Stage 2 targets #261, which has a
	// queued babysit_held job -> dispatch must defer instead of enqueuing!
	jobs := overlapReconcileJobs(t, be)
	be.endRound(jobs[0], "done", "", map[string]any{
		"structured": PROverlapDecision{
			Action: PROverlapActionStack, ParentPRNumber: 260, ChildPRNumber: 261,
			GoalAlignment: "g", ArchitecturePlan: "stack", Summary: "stack #261 onto #260",
		},
		"pushed": false,
	})
	be.s.Wait()
	if got := len(overlapReconcileJobs(t, be)); got != 1 {
		t.Fatalf("c10938: Stage-2 job enqueued concurrently with queued babysit_held job (jobs=%d, want 1)", got)
	}
	var note string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT outcome_note FROM pr_overlaps LIMIT 1`).Scan(&note); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(note, "protected-file push") {
		t.Fatalf("expected deferral note mentioning protected-file push, got %q", note)
	}
}

// c10940 & c10942:
//   - A pair marked resolved by stale cleanup (e.g. close -> reopen) re-opens
//     on the same heads/base/relations when eligible again.
//   - A failed PRDiff must not advance a dismissed row's head SHAs or erase
//     conflicts; once PRDiff succeeds, new conflicts re-open the overlap.
func TestPROverlapStaleReopenAndDiffErrorHandling(t *testing.T) {
	t.Run("stale_resolved_reopens_with_same_heads", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()
		diff := "diff --git a/internal/reopen.go b/internal/reopen.go\n--- a/internal/reopen.go\n+++ b/internal/reopen.go\n@@ -1,2 +1,3 @@\n+func reopen() {}\n"
		setOverlapDiff(be, "262aaa", diff)
		setOverlapDiff(be, "263bbb", diff)
		for _, p := range []ForgePR{
			{Number: 262, Title: "PR 262", HeadRef: "feat-262", HeadSHA: "262aaa"},
			{Number: 263, Title: "PR 263", HeadRef: "feat-263", HeadSHA: "263bbb"},
		} {
			p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
			p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			be.pullHook("opened", p)
			be.s.Wait()
		}
		if len(overlapReconcileJobs(t, be)) != 1 {
			t.Fatal("expected initial Stage-1 job")
		}
		// Close #263 -> stale cleanup resolves the overlap.
		be.pullHook("closed", ForgePR{
			Number: 263, Title: "PR 263", Author: "claude",
			Body:    "🤖 Generated with [Claude Code](https://claude.com/claude-code)",
			BaseRef: "main", HeadRef: "feat-263", HeadRepo: "me/app", HeadSHA: "263bbb", State: "closed",
		})
		be.s.Wait()
		var status string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status FROM pr_overlaps LIMIT 1`).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status != PROverlapStatusResolved {
			t.Fatalf("after close, status=%q want resolved", status)
		}
		// Reopen #263 with the EXACT SAME heads, base, and relations -> must re-open!
		be.pullHook("reopened", ForgePR{
			Number: 263, Title: "PR 263", Author: "claude",
			Body:    "🤖 Generated with [Claude Code](https://claude.com/claude-code)",
			BaseRef: "main", HeadRef: "feat-263", HeadRepo: "me/app", HeadSHA: "263bbb", State: "open",
		})
		be.s.Wait()
		if got := len(overlapReconcileJobs(t, be)); got != 2 {
			t.Fatalf("c10940: reopened pair with same heads did not re-trigger reconciliation (jobs=%d, want 2)", got)
		}
	})

	t.Run("failed_diff_does_not_poison_dismissed_heads", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()
		failDiff := false
		df := &overlapErrDiffForge{shipForge: be.sg, failDiff: &failDiff}
		be.s.Forges = df

		nonConflictA := "diff --git a/internal/df.go b/internal/df.go\n--- a/internal/df.go\n+++ b/internal/df.go\n@@ -1,2 +1,3 @@\n+func a() {}\n"
		nonConflictB := "diff --git a/internal/df.go b/internal/df.go\n--- a/internal/df.go\n+++ b/internal/df.go\n@@ -50,2 +50,3 @@\n+func b() {}\n"
		conflictB := "diff --git a/internal/df.go b/internal/df.go\n--- a/internal/df.go\n+++ b/internal/df.go\n@@ -1,2 +1,3 @@\n+func conflict() {}\n"
		setOverlapDiff(be, "264aaa", nonConflictA)
		setOverlapDiff(be, "265bbb", nonConflictB)
		setOverlapDiff(be, "265ccc", conflictB)

		for _, p := range []ForgePR{
			{Number: 264, Title: "PR 264", HeadRef: "feat-264", HeadSHA: "264aaa"},
			{Number: 265, Title: "PR 265", HeadRef: "feat-265", HeadSHA: "265bbb"},
		} {
			p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
			p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			be.pullHook("opened", p)
			be.s.Wait()
		}
		var ovID int64
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT id FROM pr_overlaps LIMIT 1`).Scan(&ovID); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.DismissPROverlap(be.ctx, be.admin, ovID, "no conflicts yet"); err != nil {
			t.Fatal(err)
		}

		// New conflicting commit arrives while PRDiff is failing.
		failDiff = true
		be.pullHook("synchronize", ForgePR{
			Number: 265, Title: "PR 265", Author: "claude",
			Body:    "🤖 Generated with [Claude Code](https://claude.com/claude-code)",
			BaseRef: "main", HeadRef: "feat-265", HeadRepo: "me/app", HeadSHA: "265ccc", State: "open",
		})
		be.s.Wait()
		var storedHigh string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT high_head_sha FROM pr_overlaps WHERE id = ?`, ovID).Scan(&storedHigh); err != nil {
			t.Fatal(err)
		}
		if storedHigh == "265ccc" {
			t.Fatalf("c10942: failed PRDiff advanced dismissed row head SHA to 265ccc")
		}

		// Once PRDiff recovers, the next sweep detects the new hunk conflict and re-opens!
		failDiff = false
		be.s.CheckPROverlaps(be.ctx)
		be.s.Wait()
		var status string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status FROM pr_overlaps WHERE id = ?`, ovID).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status == PROverlapStatusDismissed {
			t.Fatalf("c10942: recovered PRDiff did not reopen dismissed overlap on new hunk conflict")
		}
	})
}

type overlapErrDiffForge struct {
	*shipForge
	failDiff *bool
}

func (f *overlapErrDiffForge) PRDiff(ctx context.Context, fg *Forge, repo string, pr *ForgePR) (string, error) {
	if f.failDiff != nil && *f.failDiff {
		return "", errors.New("forge diff timeout")
	}
	return f.shipForge.PRDiff(ctx, fg, repo, pr)
}

// c10943 & c10946:
//   - Issue links copied to keepPR during consolidation (via='reconcile')
//     survive takeBackLinks on the next mention scan.
//   - Automated consolidation supersedes as an agent (WritesAsAgent()==true),
//     so person-requested PR audits on closePR are NOT cancelled.
func TestPROverlapConsolidateLinksSurviveTakeBackAndUsesAgentSupersede(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()
	be.sharedLogins()

	issKeep, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Type: "task", Title: "Keep task"})
	if err != nil {
		t.Fatal(err)
	}
	issClose, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Type: "task", Title: "Close task"})
	if err != nil {
		t.Fatal(err)
	}
	diff := "diff --git a/internal/cons.go b/internal/cons.go\n--- a/internal/cons.go\n+++ b/internal/cons.go\n@@ -1,2 +1,3 @@\n+func cons() {}\n"
	setOverlapDiff(be, "266aaa", diff)
	setOverlapDiff(be, "267bbb", diff)
	setOverlapDiff(be, "266merged", diff)
	for _, p := range []ForgePR{
		{Number: 266, Title: "PR 266 " + issKeep.Key, HeadRef: "feat-266", HeadSHA: "266aaa", URL: "https://git.example.com/me/app/pulls/266"},
		{Number: 267, Title: "PR 267 " + issClose.Key, HeadRef: "feat-267", HeadSHA: "267bbb", URL: "https://git.example.com/me/app/pulls/267"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}
	linkPRToIssue(t, be, issKeep.ID, be.pr(266))
	linkPRToIssue(t, be, issClose.ID, be.pr(267))

	// Enqueue a person-requested PR audit on closePR (#267): an agent supersede
	// must NOT cancel person-requested audits (c10946).
	closePR := be.pr(267)
	var manualAuditID int64
	if err := be.s.db.W.QueryRowContext(be.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, ref, pr_id, pr_number, status, owner_id, purpose, request_key, created_at)
		VALUES (?, ?, ?, 'pr', ?, ?, ?, ?, ?, '', '', ?) RETURNING id`,
		be.p.ID, be.f.ID, closePR.Repo, closePR.HeadSHA, closePR.ID, closePR.Number, AuditQueued, be.admin.User.ID, be.s.nowMS()).Scan(&manualAuditID); err != nil {
		t.Fatal(err)
	}

	jobs := overlapReconcileJobs(t, be)
	dec := PROverlapDecision{
		Action: PROverlapActionConsolidate, KeepPRNumber: 266, ClosePRNumber: 267,
		GoalAlignment: "PRIVATE_CONSOLIDATE_GOAL", ArchitecturePlan: "combine", Summary: "PRIVATE_CONSOLIDATE_SUMMARY",
	}
	be.endRound(jobs[0], "done", "", map[string]any{"structured": dec, "pushed": false})
	jobs = overlapReconcileJobs(t, be)
	if len(jobs) != 2 {
		t.Fatalf("expected Stage-2 consolidate job, got %d", len(jobs))
	}
	dec.ImplementedOnBranch = "feat-266"
	dec.ConflictsResolved = true
	be.endRound(jobs[1], "done", "", map[string]any{
		"structured": dec, "pushed": true, "commit": "266merged", "commits": []string{"266merged"},
	})

	// Verify automated consolidation actually superseded #267.
	if be.pr(267).SupersededAt == nil {
		var status, note string
		_ = be.s.db.R.QueryRowContext(be.ctx, `SELECT status, outcome_note FROM pr_overlaps LIMIT 1`).Scan(&status, &note)
		t.Fatalf("expected #267 to be superseded by automated consolidation, got overlap status=%q note=%q", status, note)
	}

	// c10946: Person-requested PR audit on #267 must NOT be cancelled!
	var auditStatus string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status FROM code_audits WHERE id = ?`, manualAuditID).Scan(&auditStatus); err != nil {
		t.Fatal(err)
	}
	if auditStatus == AuditCancelled {
		t.Fatalf("c10946: automated consolidation cancelled person-requested PR audit (used non-agent SystemActor)")
	}

	// c10943: Simulate a subsequent mention scan on keepPR (#266) whose title/body
	// only names issKeep (NOT issClose); copied via='reconcile' link must survive!
	keepPR := be.pr(266)
	if err := be.s.write(be.ctx, SystemActor(), func(t *tx) error {
		_, err := be.s.takeBackLinks(be.ctx, t, forgeText{
			kind: "pull",
			item: &ForgeItem{URL: keepPR.URL},
		}, map[int64]*mentionHit{issKeep.ID: {}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var copied int
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM external_links WHERE issue_id = ? AND url = ? AND via = 'reconcile'`,
		issClose.ID, keepPR.URL).Scan(&copied); err != nil {
		t.Fatal(err)
	}
	if copied != 1 {
		t.Fatalf("c10943: takeBackLinks deleted copied via='reconcile' issue link on keepPR (count=%d)", copied)
	}

	// c10951: Neither the supersede comment nor the reconcile comment leaked dec.Summary.
	for _, list := range be.sg.comments {
		for _, c := range list {
			if strings.Contains(c.Body, "PRIVATE_CONSOLIDATE_SUMMARY") || strings.Contains(c.Body, "PRIVATE_CONSOLIDATE_GOAL") {
				t.Fatalf("c10951: forge comment leaked private LLM text: %q", c.Body)
			}
		}
	}
}

// c10944 & c10945:
//   - Moving only ONE PR to a different base while a job is in flight is
//     detected and prevents stale retargeting.
//   - During an already-stacked Stage-2 stack run, if parent gets a new commit
//     while Stage 2 runs:
//   - pushed=false without held files -> re-queues Stage 2 (not stranded!)
//   - held_all=true -> escalates to needs_person and keeps hold!
func TestPROverlapSingleBaseMoveAndStackedStage2HeadChanges(t *testing.T) {
	t.Run("single_pr_base_move_aborts_stale_retarget", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()
		diff := "diff --git a/internal/bm.go b/internal/bm.go\n--- a/internal/bm.go\n+++ b/internal/bm.go\n@@ -1,2 +1,3 @@\n+func bm() {}\n"
		setOverlapDiff(be, "270aaa", diff)
		setOverlapDiff(be, "271bbb", diff)
		for _, p := range []ForgePR{
			{Number: 270, Title: "PR 270", HeadRef: "feat-270", HeadSHA: "270aaa"},
			{Number: 271, Title: "PR 271", HeadRef: "feat-271", HeadSHA: "271bbb"},
		} {
			p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
			p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			be.pullHook("opened", p)
			be.s.Wait()
		}
		jobs := overlapReconcileJobs(t, be)
		// Move ONLY #271 to release-v2 before Stage 1 finishes (without stale sweep running yet).
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET base_ref = 'release-v2' WHERE id = ?`, be.pr(271).ID); err != nil {
			t.Fatal(err)
		}
		be.endRound(jobs[0], "done", "", map[string]any{
			"structured": PROverlapDecision{
				Action: PROverlapActionStack, ParentPRNumber: 270, ChildPRNumber: 271,
				GoalAlignment: "g", ArchitecturePlan: "stack", Summary: "stack #271 onto #270",
			},
			"pushed": false,
		})
		if got := be.pr(271).BaseRef; got != "release-v2" {
			t.Fatalf("c10944: stale Stage-1 stack overwrote #271 base_ref to %q, want release-v2", got)
		}
	})

	t.Run("stacked_stage2_head_change_requeues_integration", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()
		diff := "diff --git a/internal/sh.go b/internal/sh.go\n--- a/internal/sh.go\n+++ b/internal/sh.go\n@@ -1,2 +1,3 @@\n+func sh() {}\n"
		setOverlapDiff(be, "272aaa", diff)
		setOverlapDiff(be, "272new", diff)
		setOverlapDiff(be, "273bbb", diff)
		for _, p := range []ForgePR{
			{Number: 272, Title: "PR 272", HeadRef: "feat-272", HeadSHA: "272aaa"},
			{Number: 273, Title: "PR 273", HeadRef: "feat-273", HeadSHA: "273bbb"},
		} {
			p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
			p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			be.pullHook("opened", p)
			be.s.Wait()
		}
		jobs := overlapReconcileJobs(t, be)
		dec := PROverlapDecision{
			Action: PROverlapActionStack, ParentPRNumber: 272, ChildPRNumber: 273,
			GoalAlignment: "g", ArchitecturePlan: "stack", Summary: "stack #273 onto #272",
		}
		be.endRound(jobs[0], "done", "", map[string]any{"structured": dec, "pushed": false})
		jobs = overlapReconcileJobs(t, be)
		if len(jobs) != 2 {
			t.Fatalf("expected Stage-2 job, got %d", len(jobs))
		}

		// Parent #272 receives a new commit while Stage 2 is running on stacked #273.
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET head_sha = '272new' WHERE id = ?`, be.pr(272).ID); err != nil {
			t.Fatal(err)
		}
		dec.ImplementedOnBranch = "feat-273"
		dec.ConflictsResolved = false
		be.endRound(jobs[1], "done", "", map[string]any{"structured": dec, "pushed": false})
		be.s.Wait()

		// c10945: Must re-queue Stage 2 against fresh heads, NOT mark resolved!
		if got := len(overlapReconcileJobs(t, be)); got != 3 {
			t.Fatalf("c10945: stacked Stage-2 head change without push did not re-queue Stage 2 (jobs=%d, want 3)", got)
		}
		var status, lowSHA string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, low_head_sha FROM pr_overlaps LIMIT 1`).Scan(&status, &lowSHA); err != nil {
			t.Fatal(err)
		}
		if status != PROverlapStatusApplying || lowSHA != "272new" {
			t.Fatalf("c10945: expected applying with updated parent SHA 272new, got status=%q lowSHA=%q", status, lowSHA)
		}
	})

	t.Run("stacked_stage2_head_change_with_held_all_still_escalates", func(t *testing.T) {
		be := newOverlapEnv(t)
		be.runnerOnline()
		diff := "diff --git a/internal/sh2.go b/internal/sh2.go\n--- a/internal/sh2.go\n+++ b/internal/sh2.go\n@@ -1,2 +1,3 @@\n+func sh2() {}\n"
		setOverlapDiff(be, "274aaa", diff)
		setOverlapDiff(be, "274new", diff)
		setOverlapDiff(be, "275bbb", diff)
		for _, p := range []ForgePR{
			{Number: 274, Title: "PR 274", HeadRef: "feat-274", HeadSHA: "274aaa"},
			{Number: 275, Title: "PR 275", HeadRef: "feat-275", HeadSHA: "275bbb"},
		} {
			p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
			p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
			be.pullHook("opened", p)
			be.s.Wait()
		}
		jobs := overlapReconcileJobs(t, be)
		dec := PROverlapDecision{
			Action: PROverlapActionStack, ParentPRNumber: 274, ChildPRNumber: 275,
			GoalAlignment: "g", ArchitecturePlan: "stack", Summary: "stack #275 onto #274",
		}
		be.endRound(jobs[0], "done", "", map[string]any{"structured": dec, "pushed": false})
		jobs = overlapReconcileJobs(t, be)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET head_sha = '274new' WHERE id = ?`, be.pr(274).ID); err != nil {
			t.Fatal(err)
		}
		dec.ImplementedOnBranch = "feat-275"
		dec.ConflictsResolved = true
		be.endRound(jobs[1], "done", "", map[string]any{"structured": dec, "pushed": false, "held_all": true})

		var status string
		var reqID int64
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, coalesce(request_id, 0) FROM pr_overlaps LIMIT 1`).Scan(&status, &reqID); err != nil {
			t.Fatal(err)
		}
		if status != PROverlapStatusNeedsPerson || reqID == 0 {
			t.Fatalf("c10945: held_all with concurrent parent push lost escalation: status=%q reqID=%d", status, reqID)
		}
		if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(275)); err != nil || why == "" {
			t.Fatalf("c10945: child #275 lost merge hold on held_all escalation: why=%q err=%v", why, err)
		}
	})
}

// c10952: reconcileJobLiveSessionQ must stop deferring once liveSessionDeferMax
// (30 minutes) has elapsed since the Stage-2 push job was created.
func TestPROverlapLiveSessionDeferralCappedAt30Minutes(t *testing.T) {
	be := newOverlapEnv(t)
	be.runnerOnline()

	diff := "diff --git a/internal/cap.go b/internal/cap.go\n--- a/internal/cap.go\n+++ b/internal/cap.go\n@@ -1,2 +1,3 @@\n+func capFn() {}\n"
	setOverlapDiff(be, "280aaa", diff)
	setOverlapDiff(be, "281bbb", diff)
	for _, p := range []ForgePR{
		{Number: 280, Title: "PR 280", HeadRef: "feat-280", HeadSHA: "280aaa"},
		{Number: 281, Title: "PR 281", HeadRef: "feat-281", HeadSHA: "281bbb"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}
	jobs := overlapReconcileJobs(t, be)
	be.endRound(jobs[0], "done", "", map[string]any{
		"structured": PROverlapDecision{
			Action: PROverlapActionStack, ParentPRNumber: 280, ChildPRNumber: 281,
			GoalAlignment: "g", ArchitecturePlan: "stack", Summary: "stack #281 onto #280",
		},
		"pushed": false,
	})
	jobs = overlapReconcileJobs(t, be)
	if len(jobs) != 2 {
		t.Fatalf("expected Stage-2 job, got %d", len(jobs))
	}
	stage2JobID := jobs[1]

	// Start an active interactive session on feat-281.
	now := be.clockNow().UnixMilli()
	sessRes, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, repo, branch, project_id, state, started_at, last_seen_at)
		VALUES (?, 'devbox', 'sess-cap', 'claude', 'claude', 'me/app', 'feat-281', ?, 'working', ?, ?)`,
		be.admin.User.ID, be.p.ID, now, now)
	if err != nil {
		t.Fatal(err)
	}
	sessID, _ := sessRes.LastInsertId()
	if _, deferring := be.s.reconcileJobLiveSessionQ(be.ctx, be.s.db.R, stage2JobID); !deferring {
		t.Fatal("expected Stage-2 push job to defer while interactive session is fresh")
	}

	// Advance clock past liveSessionDeferMax while keeping the session fresh.
	later := be.clockNow().Add(liveSessionDeferMax + time.Minute)
	be.setClock(later)
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, later.UnixMilli(), sessID); err != nil {
		t.Fatal(err)
	}
	if _, deferring := be.s.reconcileJobLiveSessionQ(be.ctx, be.s.db.R, stage2JobID); deferring {
		t.Fatal("c10952: Stage-2 push job kept deferring past liveSessionDeferMax (30m)")
	}
}

// A StageHeldRetarget row left in StatusApplying (e.g. if a crash occurred
// between parking and escalating after a partial protected-file push whose
// retarget failed) must never be finalized as reconciled or dropped when the
// parent merges or the child gets stacked; CheckPROverlaps must recover it to
// needs_person with an escalation request and keep mergeOverlapHold active.
func TestPROverlapHeldRetargetApplyingRecoversToNeedsPerson(t *testing.T) {
	be := newOverlapEnv(t)
	for _, p := range []ForgePR{
		{Number: 290, Title: "Parent 290", HeadRef: "feat-290", HeadSHA: "290aaa"},
		{Number: 291, Title: "Child 291", HeadRef: "feat-291", HeadSHA: "291bbb"},
	} {
		p.Author, p.BaseRef, p.HeadRepo, p.State = "claude", "main", "me/app", "open"
		p.Body = "🤖 Generated with [Claude Code](https://claude.com/claude-code)"
		be.pullHook("opened", p)
		be.s.Wait()
	}
	parent, child := be.pr(290), be.pr(291)
	now := be.clockNow().UnixMilli()
	res, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pr_overlaps
		SET status = ?, stage = ?, action = ?, parent_pr_id = ?, child_pr_id = ?, target_pr_id = ?,
		    runner_job_id = NULL, outcome_note = 'held protected-file changes', next_retry_at = ?, updated_at = ?
		WHERE low_pr_id = ? AND high_pr_id = ?`,
		PROverlapStatusApplying, proverlap.StageHeldRetarget, PROverlapActionStack,
		parent.ID, child.ID, child.ID, now-1000, now, parent.ID, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("expected 1 overlap row to update, got %d", n)
	}

	// Even if the parent merges before recovery runs, stale cleanup must not
	// resolve the row and CheckPROverlaps must recover it to needs_person.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET state = 'merged' WHERE id = ?`, parent.ID); err != nil {
		t.Fatal(err)
	}
	be.s.CheckPROverlaps(be.ctx)
	be.s.Wait()

	var status, stage string
	var reqID int64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT status, stage, coalesce(request_id, 0) FROM pr_overlaps WHERE low_pr_id = ? AND high_pr_id = ?`, parent.ID, child.ID).Scan(&status, &stage, &reqID); err != nil {
		t.Fatal(err)
	}
	if status != PROverlapStatusNeedsPerson || stage != proverlap.StageApply || reqID == 0 {
		t.Fatalf("after recovery: status=%q stage=%q reqID=%d, want needs_person/apply with request", status, stage, reqID)
	}
	if why, err := be.s.mergeOverlapHold(be.ctx, be.pr(291)); err != nil || why == "" {
		t.Fatalf("child #291 lost merge hold after held-retarget recovery: why=%q err=%v", why, err)
	}
}
