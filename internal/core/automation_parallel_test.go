package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func parallelStrPtr(v string) *string { return &v }
func parallelBoolPtr(v bool) *bool    { return &v }

// TestAutomationParallelRaceFreeAndUniquePositions exercises the parallel
// automation step concurrently under -race and verifies non-colliding positions,
// declaration-order output merge, and validation against nested blocks and retry.
func TestAutomationParallelRaceFreeAndUniquePositions(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	p := e.project(e.admin, "WP", "kanban")

	// Reject nested parallel block.
	badRule := Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{
			Type: "parallel",
			Steps: []Action{{
				Type:  "parallel",
				Steps: []Action{{Type: "create_issue", Title: "nested"}},
			}},
		}},
	}
	if _, err := e.s.CreateAutomation(ctx, e.admin, p.Key, AutomationInput{
		Name: parallelStrPtr("Bad nested"), Rule: &badRule, Enabled: parallelBoolPtr(true),
	}); err == nil {
		t.Fatalf("expected nested parallel block to fail validation")
	}

	// Reject on_error=retry on parallel block.
	badRetry := Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{
			Type:    "parallel",
			OnError: "retry",
			Steps:   []Action{{Type: "create_issue", Title: "branch"}},
		}},
	}
	if _, err := e.s.CreateAutomation(ctx, e.admin, p.Key, AutomationInput{
		Name: parallelStrPtr("Bad retry"), Rule: &badRetry, Enabled: parallelBoolPtr(true),
	}); err == nil {
		t.Fatalf("expected parallel block with on_error=retry to fail validation")
	}

	// Create valid parallel automation with 6 concurrent create_issue branches.
	branches := make([]Action, 6)
	for i := range branches {
		branches[i] = Action{
			Type:  "create_issue",
			ID:    fmt.Sprintf("b%d", i+1),
			Title: fmt.Sprintf("Parallel branch %d", i+1),
		}
	}
	rule := Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{
			{
				Type:  "parallel",
				ID:    "fanout",
				Extra: map[string]any{"max_concurrency": 3},
				Steps: branches,
			},
			{
				Type:  "create_issue",
				ID:    "after",
				Title: "Joined {{.Steps.fanout.Succeeded}}/{{.Steps.fanout.Branches}} ({{.Steps.b1.Key}} {{.Steps.b2.Key}} {{.Steps.b3.Key}} {{.Steps.b4.Key}} {{.Steps.b5.Key}} {{.Steps.b6.Key}})",
			},
		},
	}
	a, err := e.s.CreateAutomation(ctx, e.admin, p.Key, AutomationInput{
		Name: parallelStrPtr("Parallel fanout"), Rule: &rule, Enabled: parallelBoolPtr(true),
	})
	if err != nil {
		t.Fatalf("CreateAutomation: %v", err)
	}
	run := e.manual(a, nil)
	e.s.DrainAutomationRuns(ctx)

	got := e.run(run.ID)
	if got.Status != RunSucceeded {
		t.Fatalf("expected parallel run to succeed, got %s (err=%s)", got.Status, got.Error)
	}

	positions := map[int]string{}
	var afterKey string
	for _, st := range got.Steps {
		if prev, dup := positions[st.Position]; dup {
			t.Fatalf("colliding step position %d between %q and %q", st.Position, prev, st.StepID)
		}
		positions[st.Position] = st.StepID
		if st.StepID == "after" {
			afterKey, _ = st.Outputs["Key"].(string)
		}
	}
	if len(got.Steps) != 8 {
		t.Fatalf("expected 8 run steps (1 parallel + 6 branches + 1 join), got %d", len(got.Steps))
	}
	if afterKey == "" {
		t.Fatalf("expected join step to create summary issue")
	}
	joined, err := e.s.GetIssue(ctx, e.admin, afterKey)
	if err != nil {
		t.Fatalf("GetIssue(%s): %v", afterKey, err)
	}
	if !strings.Contains(joined.Title, "Joined 6/6") {
		t.Fatalf("expected joined summary to see parallel outputs, got %q", joined.Title)
	}
	for _, st := range got.Steps {
		if strings.HasPrefix(st.StepID, "b") {
			k, _ := st.Outputs["Key"].(string)
			if k == "" || !strings.Contains(joined.Title, k) {
				t.Fatalf("joined summary %q missing branch %s output key %q", joined.Title, st.StepID, k)
			}
		}
	}
}

// TestAutomationParallelCancelWaitJoinAndResume verifies:
// (1) parked waits are never dropped when a sibling fails under on_error=continue;
// (2) FailedBranches reports branches that failed under on_error=continue;
// (3) cancelled parallel blocks do not mark failed;
// (4) budgetError is never swallowed under on_error=continue and ends the block failed.
func TestAutomationParallelCancelWaitJoinAndResume(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	p := e.project(e.admin, "WP", "kanban")

	// 1. Parallel block with on_error=continue containing one waiting branch and one failing branch.
	rule := Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{
			{
				Type:    "parallel",
				ID:      "mix",
				OnError: "continue",
				Steps: []Action{
					{Type: "delay", ID: "wait_b", Extra: map[string]any{"duration": "10m"}},
					{Type: "comment", ID: "fail_b", OnError: "continue", Body: "no issue attached"},
				},
			},
			{
				Type:  "create_issue",
				ID:    "after_mix",
				Title: "After mix ok={{.Steps.mix.Succeeded}} fail={{.Steps.mix.FailedBranches}}",
			},
		},
	}
	a, err := e.s.CreateAutomation(ctx, e.admin, p.Key, AutomationInput{
		Name: parallelStrPtr("Mix wait+fail"), Rule: &rule, Enabled: parallelBoolPtr(true),
	})
	if err != nil {
		t.Fatalf("CreateAutomation mix: %v", err)
	}
	run := e.manual(a, nil)
	e.s.DrainAutomationRuns(ctx)

	got := e.run(run.ID)
	if got.Status != RunWaiting {
		t.Fatalf("expected run to park in 'waiting' so delay branch is never abandoned, got %s (err=%s)", got.Status, got.Error)
	}

	// Advance clock past delay so wait resolves and run resumes to completion.
	e.setClock(e.clockNow().Add(15 * time.Minute))
	e.s.DrainAutomationRuns(ctx)

	got2 := e.run(run.ID)
	if got2.Status != RunSucceeded {
		t.Fatalf("expected resumed parallel run to succeed under on_error=continue, got %s (err=%s)", got2.Status, got2.Error)
	}
	var afterKey string
	for _, st := range got2.Steps {
		if st.StepID == "wait_b" && st.Status != "succeeded" {
			t.Fatalf("expected wait_b to complete after resume, got %s", st.Status)
		}
		if st.StepID == "after_mix" {
			afterKey, _ = st.Outputs["Key"].(string)
		}
	}
	if afterKey == "" {
		t.Fatalf("expected after_mix step to run after parallel join")
	}
	afterIss, err := e.s.GetIssue(ctx, e.admin, afterKey)
	if err != nil {
		t.Fatalf("GetIssue(%s): %v", afterKey, err)
	}
	if afterIss.Title != "After mix ok=1 fail=1" {
		t.Fatalf("after_mix title = %q, want %q", afterIss.Title, "After mix ok=1 fail=1")
	}

	// 2. Cancelled context inside parallel() must return errCancelled and leave the row running.
	cancelRule := &Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{
			Type:    "parallel",
			ID:      "p_cancel",
			OnError: "continue",
			Steps:   []Action{{Type: "create_issue", ID: "c1", Title: "Should cancel"}},
		}},
	}
	n := automationBudget
	xCancel := &execution{
		s: e.s, run: &AutomationRun{ProjectID: p.ID}, a: &Automation{Name: "CancelTest", ProjectID: p.ID},
		rule: cancelRule, ev: &Event{Kind: EvManual, ProjectID: p.ID}, budget: &n,
		actor: e.admin, steps: map[string]map[string]any{}, prev: map[string]any{}, rows: map[string]*RunStep{},
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := xCancel.parallel(cctx, cancelRule.Actions[0], "p_cancel", 0, nil); !errors.Is(err, errCancelled) {
		t.Fatalf("expected errCancelled from cancelled parallel(), got %v", err)
	}
	row := xCancel.rows[rowKey("p_cancel", 1)]
	if row == nil || row.Status != "running" {
		t.Fatalf("cancelled parallel block must remain running for resume, got %+v", row)
	}

	// 3. budgetError is never swallowed by parallel(on_error=continue) and ends the block failed.
	zeroBudget := 0
	xBud := &execution{
		s: e.s, run: &AutomationRun{ProjectID: p.ID}, a: &Automation{Name: "budget-test", ProjectID: p.ID},
		rule: &Rule{
			Trigger: Trigger{Event: "manual"},
			Actions: []Action{{
				Type: "parallel", ID: "pb", OnError: "continue",
				Steps: []Action{{Type: "create_issue", ID: "c1", Title: "Over budget"}},
			}},
		},
		ev: &Event{Kind: EvManual, ProjectID: p.ID}, budget: &zeroBudget,
		actor: e.admin, steps: map[string]map[string]any{}, prev: map[string]any{}, rows: map[string]*RunStep{},
	}
	var berr budgetError
	if err := xBud.walk(ctx); !errors.As(err, &berr) {
		t.Fatalf("expected budgetError not to be swallowed by parallel(on_error=continue), got %v", err)
	}
	if brow := xBud.rows[rowKey("pb", 1)]; brow == nil || brow.Status != "failed" || brow.FinishedAt == nil {
		t.Fatalf("parallel block over budget must end failed: %+v", brow)
	}
}

// TestParallelBranchSnapshotIsolation verifies that parallel branches see only
// the immutable pre-parallel snapshot: never sibling outputs, never sibling
// open_pr rows (even on resume after a sibling finished), while steps after the
// parallel block see all branch outputs and pick open_pr by highest position.
func TestParallelBranchSnapshotIsolation(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	p := e.project(e.admin, "WP", "kanban")

	// 1. Sibling outputs stay invisible during parallel execution even when
	// max_concurrency=1 forces branch b to start after branch a finishes.
	a := e.addAuto(p, "Siblings", Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{
			{Type: "create_issue", ID: "pre", Title: "Before parallel"},
			{
				Type: "parallel", ID: "fan",
				Extra: map[string]any{"max_concurrency": 1},
				Steps: []Action{
					{Type: "create_issue", ID: "first", Title: "Branch A"},
					{Type: "create_issue", ID: "second", Title: "pre={{.Steps.pre.Key}} prev={{.Previous.Key}} sib={{.Steps.first.Key}}"},
				},
			},
		},
	})
	run := e.manual(a, nil)
	e.s.DrainAutomationRuns(ctx)
	run = e.run(run.ID)
	if run.Status != RunSucceeded {
		t.Fatalf("run %s: %s", run.Status, run.Error)
	}
	var preKey, secondKey string
	for _, st := range run.Steps {
		switch st.StepID {
		case "pre":
			preKey, _ = st.Outputs["Key"].(string)
		case "second":
			secondKey, _ = st.Outputs["Key"].(string)
		}
	}
	gotIss, err := e.s.GetIssue(ctx, e.admin, secondKey)
	if err != nil {
		t.Fatalf("GetIssue(%s): %v", secondKey, err)
	}
	wantTitle := fmt.Sprintf("pre=%s prev=%s sib=", preKey, preKey)
	if gotIss.Title != wantTitle {
		t.Fatalf("branch B saw %q, want %q (must see pre-parallel snapshot only, never sibling output)", gotIss.Title, wantTitle)
	}

	// 2. Snapshot open_pr isolation (including resume when a sibling's open_pr
	// row already exists in x.order with Position > blockPos) + post-block PR order.
	now := e.s.nowMS()
	insert := func(query string, args ...any) int64 {
		t.Helper()
		res, err := e.s.db.W.ExecContext(ctx, query, args...)
		if err != nil {
			t.Fatalf("setup insert: %v", err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatalf("setup insert id: %v", err)
		}
		return id
	}
	fid := insert(`INSERT INTO forges(name, kind, base_url, created_at) VALUES ('gh-pos', 'github', 'https://github.com', ?)`, now)
	insert(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'org/app', ?)`, p.ID, fid, now)
	pr1ID := insert(`INSERT INTO pull_requests(forge_id, repo, number, title, state, url, created_at, updated_at) VALUES (?, 'org/app', 101, 'First', 'open', 'https://github.com/org/app/pull/101', ?, ?)`, fid, now, now)
	pr2ID := insert(`INSERT INTO pull_requests(forge_id, repo, number, title, state, url, created_at, updated_at) VALUES (?, 'org/app', 102, 'Second', 'open', 'https://github.com/org/app/pull/102', ?, ?)`, fid, now, now)

	x := &execution{
		s: e.s, run: &AutomationRun{ProjectID: p.ID}, a: &Automation{Name: "pos-test", ProjectID: p.ID},
		actor: e.admin, steps: map[string]map[string]any{}, prev: map[string]any{},
		order: []*RunStep{
			{StepID: "pre_pr", Position: 0, Iteration: 1, Type: "open_pr", Outputs: map[string]any{"ID": float64(pr1ID)}},
			{StepID: "fan", Position: 100, Iteration: 1, Type: "parallel"},
			{StepID: "fan.1", Position: 101, Iteration: 1, Type: "open_pr", Outputs: map[string]any{"ID": float64(pr2ID)}},
		},
	}
	snap := x.snapshotForParallel(100)
	if snap.openPR != pr1ID {
		t.Fatalf("snapshotForParallel(100) openPR = %d, want pre-parallel PR %d (must exclude sibling at pos 101)", snap.openPR, pr1ID)
	}
	scIn := &StepCtx{
		Ctx: ctx, S: e.s, Actor: e.admin, Automation: x.a, Run: x.run, Event: &Event{ProjectID: p.ID},
		def: &ActionDef{Name: "merge_pr"}, x: x, inParallel: true, snapOpenPR: snap.openPR, data: tplData{},
	}
	if got, err := scIn.PullRequest(""); err != nil || got == nil || got.Number != 101 {
		t.Fatalf("parallel branch must pick pre-parallel PR #101, got %+v (%v)", got, err)
	}
	// After the parallel block joins, a subsequent step picks the highest-position PR (#102).
	scOut := &StepCtx{
		Ctx: ctx, S: e.s, Actor: e.admin, Automation: x.a, Run: x.run, Event: &Event{ProjectID: p.ID},
		def: &ActionDef{Name: "merge_pr"}, x: x, data: tplData{},
	}
	if got, err := scOut.PullRequest(""); err != nil || got == nil || got.Number != 102 {
		t.Fatalf("post-parallel step must pick highest-position PR #102, got %+v (%v)", got, err)
	}
}

// TestParallelBranchStaysParkedOnSiblingWakeup proves a waiting branch whose
// own wait is still open does not re-run its action when a sibling's wait wakes
// the run (2463.1).
func TestParallelBranchStaysParkedOnSiblingWakeup(t *testing.T) {
	registerTestActions()
	e := newEnv(t)
	p := e.project(e.admin, "Wake", "")
	key := t.Name()
	calls := func() int {
		flakyMu.Lock()
		defer flakyMu.Unlock()
		return flakyCalls[key]
	}
	a := e.addAuto(p, "TwoWaits", Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{
			Type: "parallel", ID: "fan",
			Steps: []Action{
				{Type: "test_wait_count", ID: "long_wait", Extra: map[string]any{"key": key}},
				{Type: "delay", ID: "short_wait", Extra: map[string]any{"duration": "5m"}},
			},
		}},
	})
	run := e.manual(a, nil)
	e.s.DrainAutomationRuns(e.ctx)
	if run = e.run(run.ID); run.Status != RunWaiting || calls() != 1 {
		t.Fatalf("initial park: want waiting with 1 call, got %s with %d (%s)", run.Status, calls(), run.Error)
	}
	// Short delay wakes the run; long_wait's wait is still open so it must not re-run.
	e.setClock(e.clockNow().Add(10 * time.Minute))
	e.s.DrainAutomationRuns(e.ctx)
	if run = e.run(run.ID); run.Status != RunWaiting || calls() != 1 {
		t.Fatalf("after sibling wakeup: want still waiting with 1 call, got %s with %d (%s)", run.Status, calls(), run.Error)
	}
	// Advance past long_wait's 1h timeout so it finishes cleanly.
	e.setClock(e.clockNow().Add(2 * time.Hour))
	e.s.DrainAutomationRuns(e.ctx)
	if run = e.run(run.ID); run.Status != RunSucceeded || calls() != 2 {
		t.Fatalf("after own wait ended: want succeeded with 2 calls, got %s with %d (%s)", run.Status, calls(), run.Error)
	}
}

// TestLongStepLimitRefundsActionBudget verifies a step stopped by the hourly
// long-step limit returns the action budget it reserved.
func TestLongStepLimitRefundsActionBudget(t *testing.T) {
	registerTestActions()
	e := newEnv(t)
	p := e.project(e.admin, "Limits", "")
	a := e.addAuto(p, "Many", Rule{Trigger: Trigger{Event: "manual"}, Actions: []Action{{Type: "test_flaky", Extra: map[string]any{"key": "refund"}}}})
	for range longStepsPerHour {
		e.manual(a, nil)
		e.s.DrainAutomationRuns(e.ctx)
	}
	n := 5
	x := &execution{
		s: e.s, run: &AutomationRun{ProjectID: p.ID}, a: &Automation{Name: "refund-test", ProjectID: p.ID},
		rule: &Rule{Trigger: Trigger{Event: "manual"}, Actions: []Action{
			{Type: "test_flaky", ID: "long", OnError: "continue", Extra: map[string]any{"key": "refund"}},
		}},
		ev: &Event{Kind: EvManual, ProjectID: p.ID}, budget: &n,
		actor: e.admin, steps: map[string]map[string]any{}, prev: map[string]any{}, rows: map[string]*RunStep{},
	}
	if err := x.walk(e.ctx); err != nil {
		t.Fatalf("walk: %v", err)
	}
	row := x.rows[rowKey("long", 1)]
	if row == nil || row.Status != "failed" || !strings.Contains(row.Error, "limit reached") {
		t.Fatalf("long step should hit hourly limit: %+v", row)
	}
	if n != 5 {
		t.Fatalf("budget = %d after a step that never ran, want 5", n)
	}
}
