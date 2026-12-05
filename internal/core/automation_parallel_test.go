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

	// Reject on_error=retry on parallel block (Retries=1 bypasses the generic
	// retry-count check so we prove the parallel-specific guard fires).
	badRetry := Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{
			Type:    "parallel",
			OnError: "retry",
			Retries: 1,
			Steps:   []Action{{Type: "create_issue", Title: "branch"}},
		}},
	}
	if _, err := e.s.CreateAutomation(ctx, e.admin, p.Key, AutomationInput{
		Name: parallelStrPtr("Bad retry"), Rule: &badRetry, Enabled: parallelBoolPtr(true),
	}); err == nil || !strings.Contains(err.Error(), "parallel blocks do not support on_error=retry") {
		t.Fatalf("expected parallel retry-specific error, got: %v", err)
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
	// max_concurrency=1 serializes the two branches (whichever runs second
	// must not see the first branch's outputs or Previous).
	a := e.addAuto(p, "Siblings", Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{
			{Type: "create_issue", ID: "pre", Title: "Before parallel"},
			{
				Type: "parallel", ID: "fan",
				Extra: map[string]any{"max_concurrency": 1},
				Steps: []Action{
					{Type: "create_issue", ID: "first", Title: "pre={{.Steps.pre.Key}} prev={{.Previous.Key}} sib={{.Steps.second.Key}}"},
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
	var preKey, firstKey, secondKey string
	for _, st := range run.Steps {
		switch st.StepID {
		case "pre":
			preKey, _ = st.Outputs["Key"].(string)
		case "first":
			firstKey, _ = st.Outputs["Key"].(string)
		case "second":
			secondKey, _ = st.Outputs["Key"].(string)
		}
	}
	wantTitle := fmt.Sprintf("pre=%s prev=%s sib=", preKey, preKey)
	for _, pair := range []struct{ name, key string }{{"first", firstKey}, {"second", secondKey}} {
		gotIss, err := e.s.GetIssue(ctx, e.admin, pair.key)
		if err != nil {
			t.Fatalf("GetIssue(%s): %v", pair.key, err)
		}
		if gotIss.Title != wantTitle {
			t.Fatalf("branch %s saw %q, want %q (must see pre-parallel snapshot only, never sibling output)", pair.name, gotIss.Title, wantTitle)
		}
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
	flakyMu.Lock()
	flakyCalls[key] = 0
	flakyMu.Unlock()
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

// TestAutomationParallelDryRunAdoptsBranchOutputs proves TestAutomation (dry
// run) adopts "would_run" parallel branch outputs so downstream only_if checks
// match sequential dry runs.
func TestAutomationParallelDryRunAdoptsBranchOutputs(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "DryPar", "")
	a := e.addAuto(p, "DryParallel", Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{
			{
				Type: "parallel", ID: "fan",
				Steps: []Action{
					{Type: "create_issue", ID: "b1", Title: "Branch 1"},
				},
			},
			{
				Type:   "create_issue",
				ID:     "after",
				OnlyIf: "{{.Steps.b1.OK}}",
				Title:  "After dry parallel",
			},
		},
	})
	res, err := e.s.TestAutomation(e.ctx, e.admin, a.ID, TestInput{})
	if err != nil {
		t.Fatalf("TestAutomation: %v", err)
	}
	after := stepByID(&AutomationRun{Steps: res.Steps}, "after")
	if after == nil || after.Status != "would_run" {
		t.Fatalf("after step in dry run = %+v, want would_run", after)
	}
}

// TestAutomationParallelShutdownResumeVsUserCancel proves that cancelling a
// run's parent context mid-step (as graceful shutdown does before svc.Close
// cancels bgCtx) leaves the in-flight branch 'running' so resumeRuns re-runs
// it, whereas user cancel (errRunCancelledByUser) marks it 'cancelled'.
func TestAutomationParallelShutdownResumeVsUserCancel(t *testing.T) {
	registerTestActions()
	e := newEnv(t)
	p := e.project(e.admin, "ShutdownPar", "")
	key := t.Name()
	started := make(chan struct{}, 1)
	flakyMu.Lock()
	flakyCalls[key] = 0
	ctxBlockStart[key] = started
	flakyMu.Unlock()
	defer func() {
		flakyMu.Lock()
		delete(ctxBlockStart, key)
		flakyMu.Unlock()
	}()

	a := e.addAuto(p, "ShutdownParallel", Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{
			{
				Type: "parallel", ID: "fan",
				Steps: []Action{
					{Type: "test_ctx_block", ID: "slow", Extra: map[string]any{"key": key}},
					{Type: "create_issue", ID: "quick", Title: "Quick branch"},
				},
			},
			{Type: "create_issue", ID: "after", Title: "After {{.Steps.fan.Succeeded}}/{{.Steps.fan.Branches}}"},
		},
	})
	run := e.manual(a, nil)

	// Simulate graceful shutdown: cancel the run's parent ctx (NOT bgCtx, NOT user cancel).
	shutCtx, shutCancel := context.WithCancel(e.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		r, err := e.s.claimAutomationRun(shutCtx)
		if err != nil || r == nil {
			t.Errorf("claimAutomationRun: r=%v err=%v", r, err)
			return
		}
		e.s.executeRun(shutCtx, r)
	}()
	<-started
	shutCancel()
	<-done

	mid := e.run(run.ID)
	if mid.Status != RunRunning {
		t.Fatalf("after shutdown cancel: run status = %s, want running", mid.Status)
	}
	if slow := stepByID(mid, "slow"); slow == nil || slow.Status != "running" {
		t.Fatalf("after shutdown cancel: slow step = %+v, want running (not cancelled)", slow)
	}

	// Simulate restart: resumeRuns requeues running runs and slow re-executes to completion.
	e.s.resumeRuns(e.ctx)
	e.s.DrainAutomationRuns(e.ctx)
	fin := e.run(run.ID)
	if fin.Status != RunSucceeded {
		t.Fatalf("after restart resume: run status = %s (%s), want succeeded", fin.Status, fin.Error)
	}
	if slow := stepByID(fin, "slow"); slow == nil || slow.Status != "succeeded" {
		t.Fatalf("after restart resume: slow step = %+v, want succeeded", slow)
	}
	if flakyCount(key) != 2 {
		t.Fatalf("slow step calls = %d, want 2 (interrupted once, re-executed on resume)", flakyCount(key))
	}
	after := stepByID(fin, "after")
	if after == nil || after.Status != "succeeded" {
		t.Fatalf("after step = %+v, want succeeded", after)
	}
	afterIss, err := e.s.GetIssue(e.ctx, e.admin, after.Outputs["Key"].(string))
	if err != nil {
		t.Fatalf("GetIssue(after): %v", err)
	}
	if afterIss.Title != "After 2/2" {
		t.Fatalf("after title = %q, want %q", afterIss.Title, "After 2/2")
	}

	// Shutdown before executeRun loads automation/rule also leaves the run 'running'.
	aPreLoad := e.addAuto(p, "ShutdownBeforeLoad", Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{Type: "parallel", ID: "p0", Steps: []Action{{Type: "create_issue", ID: "c0", Title: "PreLoad"}}}},
	})
	preRun := e.manual(aPreLoad, nil)
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE automation_runs SET status = 'running' WHERE id = ?`, preRun.ID); err != nil {
		t.Fatalf("mark running: %v", err)
	}
	preLoaded := e.run(preRun.ID)
	preCtx, preCancel := context.WithCancel(e.ctx)
	preCancel()
	e.s.executeRun(preCtx, preLoaded)
	if got := e.run(preRun.ID); got.Status != RunRunning {
		t.Fatalf("shutdown before load: run status = %s (%s), want running", got.Status, got.Error)
	}
	e.s.resumeRuns(e.ctx)
	e.s.DrainAutomationRuns(e.ctx)
	if got := e.run(preRun.ID); got.Status != RunSucceeded {
		t.Fatalf("shutdown before load resumed: run status = %s (%s), want succeeded", got.Status, got.Error)
	}

	// Contrast: explicit CancelAutomationRun through executeRun marks the step and run cancelled.
	keyUser := t.Name() + "_user"
	startedUser := make(chan struct{}, 1)
	flakyMu.Lock()
	flakyCalls[keyUser] = 0
	ctxBlockStart[keyUser] = startedUser
	flakyMu.Unlock()
	defer func() {
		flakyMu.Lock()
		delete(ctxBlockStart, keyUser)
		flakyMu.Unlock()
	}()
	aUser := e.addAuto(p, "UserCancelParallel", Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{
			Type: "parallel", ID: "fan",
			Steps: []Action{
				{Type: "test_ctx_block", ID: "u1", Extra: map[string]any{"key": keyUser}},
				{Type: "delay", ID: "u2", Extra: map[string]any{"duration": "5m"}},
			},
		}},
	})
	uRun := e.manual(aUser, nil)
	uDone := make(chan struct{})
	go func() {
		e.s.DrainAutomationRuns(e.ctx)
		close(uDone)
	}()
	<-startedUser
	if _, err := e.s.CancelAutomationRun(e.ctx, e.admin, uRun.ID); err != nil {
		t.Fatalf("CancelAutomationRun: %v", err)
	}
	<-uDone
	gotUser := e.run(uRun.ID)
	if gotUser.Status != RunCancelled {
		t.Fatalf("user-cancelled run status = %s (%s), want cancelled", gotUser.Status, gotUser.Error)
	}
	if row := stepByID(gotUser, "u1"); row == nil || row.Status != "cancelled" {
		t.Fatalf("user-cancelled step u1 = %+v, want status=cancelled", row)
	}
}

// TestAutomationParallelStopFailureResumeAndBudgetCleanup verifies:
// (1) on_error=stop with a failing branch and a waiting sibling still parks,
//
//	lets the sibling finish, then fails the block/run;
//
// (2) a post-parallel wait/resume restores parallel child outputs via adoptParallelChildren;
// (3) budget exhaustion settles waiting sibling rows in DB to 'cancelled' and marks
//
//	the over-budget branch 'failed';
//
// (4) parallel only_if false skips, only_if error honors on_error=continue,
//
//	branch-level retry works inside parallel, and Rule.isDurable() is order-independent
//	for parallel([comment, review]) vs parallel([review, comment]).
func TestAutomationParallelStopFailureResumeAndBudgetCleanup(t *testing.T) {
	registerTestActions()
	e := newEnv(t)
	p := e.project(e.admin, "EdgePar", "")

	// 1. on_error=stop (default) with one failing branch + one waiting branch.
	aStop := e.addAuto(p, "StopFailWait", Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{
			Type: "parallel", ID: "fan",
			Steps: []Action{
				{Type: "delay", ID: "wait_b", Extra: map[string]any{"duration": "5m"}},
				{Type: "comment", ID: "fail_b", Body: "no issue"},
			},
		}},
	})
	rStop := e.manual(aStop, nil)
	e.s.DrainAutomationRuns(e.ctx)
	if got := e.run(rStop.ID); got.Status != RunWaiting {
		t.Fatalf("stop+wait initial status = %s, want waiting", got.Status)
	}
	e.setClock(e.clockNow().Add(10 * time.Minute))
	e.s.DrainAutomationRuns(e.ctx)
	gotStop := e.run(rStop.ID)
	if gotStop.Status != RunFailed {
		t.Fatalf("stop+wait resumed status = %s, want failed", gotStop.Status)
	}
	if wb := stepByID(gotStop, "wait_b"); wb == nil || wb.Status != "succeeded" {
		t.Fatalf("wait_b must finish before block fails: %+v", wb)
	}

	// 2. Resume after a completed parallel block restores child outputs into .Steps.
	aPost := e.addAuto(p, "PostParallelWait", Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{
			{
				Type: "parallel", ID: "fan",
				Steps: []Action{{Type: "create_issue", ID: "p1", Title: "Parallel child"}},
			},
			{Type: "delay", ID: "pause", Extra: map[string]any{"duration": "5m"}},
			{Type: "create_issue", ID: "after", OnlyIf: "{{.Steps.p1.OK}}", Title: "Saw {{.Steps.p1.Key}}"},
		},
	})
	rPost := e.manual(aPost, nil)
	e.s.DrainAutomationRuns(e.ctx)
	if got := e.run(rPost.ID); got.Status != RunWaiting {
		t.Fatalf("post-parallel wait status = %s, want waiting", got.Status)
	}
	e.setClock(e.clockNow().Add(10 * time.Minute))
	e.s.DrainAutomationRuns(e.ctx)
	gotPost := e.run(rPost.ID)
	if gotPost.Status != RunSucceeded {
		t.Fatalf("post-parallel resumed status = %s (%s), want succeeded", gotPost.Status, gotPost.Error)
	}
	afterStep := stepByID(gotPost, "after")
	if afterStep == nil || afterStep.Status != "succeeded" {
		t.Fatalf("post-parallel after step = %+v, want succeeded", afterStep)
	}

	// 3. Budget exhaustion alongside a waiting sibling settles the waiting sibling row to 'cancelled'.
	// Burn 49 of the 50 action budget before parallel (leaving budget=1): delay (cost 1)
	// always reserves its slot and parks in 'waiting', while create_subtasks (cost 5 > 1)
	// always hits budgetError regardless of goroutine scheduling order.
	mkTitles := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("t%d", i)
		}
		return out
	}
	aBud := e.addAuto(p, "BudgetWithWait", Rule{
		Trigger: Trigger{Event: "created"},
		Actions: []Action{
			{Type: "create_issue", ID: "burn0", Title: "Burn 1"},
			{Type: "create_subtasks", ID: "burn1", Titles: mkTitles(16)},
			{Type: "create_subtasks", ID: "burn2", Titles: mkTitles(16)},
			{Type: "create_subtasks", ID: "burn3", Titles: mkTitles(16)},
			{
				Type: "parallel", ID: "fan",
				Steps: []Action{
					{Type: "delay", ID: "wait_b", Extra: map[string]any{"duration": "10m"}},
					{Type: "create_subtasks", ID: "over", Titles: mkTitles(5)},
				},
			},
		},
	})
	if _, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: p.Key, Title: "Trigger budget test"}); err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	e.s.Wait()
	e.s.DrainAutomationRuns(e.ctx)
	budRuns := e.runs(aBud)
	if len(budRuns) != 1 {
		t.Fatalf("expected 1 BudgetWithWait run, got %d", len(budRuns))
	}
	gotBud := e.run(budRuns[0].ID)
	if gotBud.Status != RunFailed {
		t.Fatalf("budget+wait status = %s, want failed", gotBud.Status)
	}
	if wb := stepByID(gotBud, "wait_b"); wb == nil || wb.Status != "cancelled" {
		t.Fatalf("waiting sibling row must be settled to cancelled after budget failure: %+v", wb)
	}
	if ov := stepByID(gotBud, "over"); ov == nil || ov.Status != "failed" {
		t.Fatalf("over-budget branch must be recorded failed: %+v", ov)
	}

	// 4. parallel only_if false -> skipped; only_if error with on_error=continue -> continues.
	aOnly := e.addAuto(p, "OnlyIfPar", Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{
			{Type: "parallel", ID: "skip_p", OnlyIf: "false", Steps: []Action{{Type: "create_issue", ID: "s1", Title: "Never"}}},
			{Type: "parallel", ID: "err_p", OnlyIf: "{{.NoSuchField.Boom}}", OnError: "continue", Steps: []Action{{Type: "create_issue", ID: "s2", Title: "Never"}}},
			{Type: "create_issue", ID: "done", Title: "Reached end"},
		},
	})
	rOnly := e.manual(aOnly, nil)
	e.s.DrainAutomationRuns(e.ctx)
	gotOnly := e.run(rOnly.ID)
	if gotOnly.Status != RunSucceeded {
		t.Fatalf("only_if parallel status = %s (%s), want succeeded", gotOnly.Status, gotOnly.Error)
	}
	if sp := stepByID(gotOnly, "skip_p"); sp == nil || sp.Status != "skipped" {
		t.Fatalf("skip_p = %+v, want skipped", sp)
	}
	if ep := stepByID(gotOnly, "err_p"); ep == nil || ep.Status != "failed" {
		t.Fatalf("err_p = %+v, want failed", ep)
	}
	if dn := stepByID(gotOnly, "done"); dn == nil || dn.Status != "succeeded" {
		t.Fatalf("done = %+v, want succeeded", dn)
	}

	// 5. Branch-level on_error=retry inside parallel succeeds after retry wait.
	retryKey := t.Name() + "_retry"
	flakyMu.Lock()
	flakyCalls[retryKey] = 0
	flakyMu.Unlock()
	aRetry := e.addAuto(p, "BranchRetry", Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{
			Type: "parallel", ID: "fan",
			Steps: []Action{
				{Type: "test_flaky", ID: "flaky", OnError: "retry", Retries: 2, RetryDelay: "1m", Extra: map[string]any{"key": retryKey, "fail": 1}},
				{Type: "create_issue", ID: "ok_b", Title: "OK branch"},
			},
		}},
	})
	rRetry := e.manual(aRetry, nil)
	e.s.DrainAutomationRuns(e.ctx)
	if got := e.run(rRetry.ID); got.Status != RunWaiting {
		t.Fatalf("branch retry initial status = %s, want waiting", got.Status)
	}
	e.setClock(e.clockNow().Add(2 * time.Minute))
	e.s.DrainAutomationRuns(e.ctx)
	if got := e.run(rRetry.ID); got.Status != RunSucceeded {
		t.Fatalf("branch retry resumed status = %s (%s), want succeeded", got.Status, got.Error)
	}

	// 6. Rule.isDurable() treats review inside parallel as durable regardless of branch order.
	r1 := Rule{Trigger: Trigger{Event: "manual"}, Actions: []Action{{Type: "parallel", Steps: []Action{{Type: "comment", Body: "hi"}, {Type: "review"}}}}}
	r2 := Rule{Trigger: Trigger{Event: "manual"}, Actions: []Action{{Type: "parallel", Steps: []Action{{Type: "review"}, {Type: "comment", Body: "hi"}}}}}
	if !r1.isDurable() || !r2.isDurable() {
		t.Fatalf("expected both parallel([comment, review]) and parallel([review, comment]) to be durable: r1=%v r2=%v", r1.isDurable(), r2.isDurable())
	}
}

type dupHeadForge struct {
	*shipForge
	dupMu  sync.Mutex
	opened map[string]bool
	gate   chan struct{}
	hits   int
}

func (g *dupHeadForge) CreatePR(ctx context.Context, f *Forge, repo string, in NewPR) (*ForgePR, error) {
	key := repo + "|" + in.Head
	g.dupMu.Lock()
	g.hits++
	first := !g.opened[key]
	if first {
		g.opened[key] = true
		g.dupMu.Unlock()
		fp, err := g.shipForge.CreatePR(ctx, f, repo, in)
		close(g.gate)
		return fp, err
	}
	g.dupMu.Unlock()
	// Wait until the winning branch has created the PR on the fake forge
	// (before it may have recorded it in DB), then reject as duplicate.
	<-g.gate
	return nil, errors.New("pull request already exists for head " + in.Head)
}

// TestParallelOpenPRDuplicateHeadAdoptsExisting proves two parallel open_pr
// branches racing to open the same head branch both succeed by adopting the
// open pull request when the forge rejects the duplicate CreatePR call.
func TestParallelOpenPRDuplicateHeadAdoptsExisting(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "DupPR", "")
	sf := &dupHeadForge{shipForge: newShipForge(), opened: map[string]bool{}, gate: make(chan struct{})}
	e.s.Forges = sf
	f := e.forge("forgejo", "https://git.example.com", false)
	if _, err := e.s.AddProjectRepo(e.ctx, e.admin, p.Key, f.ID, "me/app", false); err != nil {
		t.Fatal(err)
	}
	a := e.addAuto(p, "ParallelOpenPR", Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{
			Type: "parallel", ID: "fan",
			Steps: []Action{
				{Type: "open_pr", ID: "pr1", Extra: map[string]any{"head": "feat/same", "title": "Same PR 1"}},
				{Type: "open_pr", ID: "pr2", Extra: map[string]any{"head": "feat/same", "title": "Same PR 2"}},
			},
		}},
	})
	run := e.manual(a, nil)
	e.s.DrainAutomationRuns(e.ctx)
	got := e.run(run.ID)
	if got.Status != RunSucceeded {
		t.Fatalf("parallel duplicate open_pr run = %s (%s), want succeeded", got.Status, got.Error)
	}
	s1, s2 := stepByID(got, "pr1"), stepByID(got, "pr2")
	if s1 == nil || s2 == nil || s1.Status != "succeeded" || s2.Status != "succeeded" {
		t.Fatalf("expected both open_pr branches succeeded: s1=%+v s2=%+v", s1, s2)
	}
	if s1.Outputs["URL"] == "" || s1.Outputs["URL"] != s2.Outputs["URL"] {
		t.Fatalf("expected both branches to reference the same PR URL: s1=%v s2=%v", s1.Outputs, s2.Outputs)
	}
	ex1, _ := s1.Outputs["Existing"].(bool)
	ex2, _ := s2.Outputs["Existing"].(bool)
	if ex1 == ex2 {
		t.Fatalf("expected one opener (Existing=false) and one adopter (Existing=true), got ex1=%v ex2=%v", ex1, ex2)
	}
}

// TestParallelLongStepQuotaCheckedBeforeBudget proves a long branch denied by
// the hourly long-step quota never reserves (and transiently starves) the last
// action-budget slot from a short sibling branch.
func TestParallelLongStepQuotaCheckedBeforeBudget(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "QuotaOrder", "")
	// Fill the project's hourly long-step quota (60/60).
	now := e.s.nowMS()
	aSeed := e.addAuto(p, "QuotaSeed", Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{Type: "delay", Extra: map[string]any{"duration": "1m"}}},
	})
	seedRun := e.manual(aSeed, nil)
	for i := range longStepsPerHour {
		if _, err := e.s.db.W.ExecContext(e.ctx,
			`INSERT INTO automation_run_steps(run_id, step_id, iteration, position, type, status, long, started_at, finished_at) VALUES (?,?,?,?,?,?,1,?,?)`,
			seedRun.ID, fmt.Sprintf("seed_%d", i), 1, i+1, "delay", "succeeded", now-1000, now-500); err != nil {
			t.Fatalf("seed long step %d: %v", i, err)
		}
	}
	// Run parallel([delay, create_issue]) with exactly 1 action budget remaining.
	// delay must fail the hourly long-step quota without touching the 1 budget
	// slot so create_issue always succeeds.
	budget := 1
	a := e.addAuto(p, "QuotaVsShort", Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{
			Type: "parallel", ID: "fan", OnError: "continue",
			Steps: []Action{
				{Type: "delay", ID: "long_b", Extra: map[string]any{"duration": "5m"}},
				{Type: "create_issue", ID: "short_b", Title: "Must not starve"},
			},
		}},
	})
	x := &execution{
		s: e.s, run: &AutomationRun{ID: seedRun.ID, ProjectID: p.ID}, a: a,
		rule: &a.Rule, ev: &Event{Kind: EvManual, ProjectID: p.ID}, budget: &budget,
		actor: e.admin, steps: map[string]map[string]any{}, prev: map[string]any{}, rows: map[string]*RunStep{},
	}
	if err := x.walk(e.ctx); err != nil {
		t.Fatalf("walk failed: %v", err)
	}
	if sb := x.rows[rowKey("short_b", 1)]; sb == nil || sb.Status != "succeeded" {
		t.Fatalf("short sibling must succeed without budget starvation: %+v", sb)
	}
	if lb := x.rows[rowKey("long_b", 1)]; lb == nil || lb.Status != "failed" || !strings.Contains(lb.Error, "limit reached") {
		t.Fatalf("long sibling must fail on hourly limit: %+v", lb)
	}
	if budget != 0 {
		t.Fatalf("remaining budget = %d, want 0 (spent only by short_b)", budget)
	}
}

// TestReconcileWaitingRunsRecoversStrandedWait proves reconcileWaitingRuns
// requeues a waiting run whose step wait resolved without requeuing (e.g. after
// a failed requeue write in endDurable) and does NOT spuriously requeue a
// legitimately waiting run whose remaining waiting step still has an open wait.
func TestReconcileWaitingRunsRecoversStrandedWait(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "Reconcile", "")
	a := e.addAuto(p, "TwoDelays", Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{
			Type: "parallel", ID: "fan",
			Steps: []Action{
				{Type: "delay", ID: "d_short", Extra: map[string]any{"duration": "5m"}},
				{Type: "delay", ID: "d_long", Extra: map[string]any{"duration": "1h"}},
			},
		}},
	})
	run := e.manual(a, nil)
	e.s.DrainAutomationRuns(e.ctx)
	if got := e.run(run.ID); got.Status != RunWaiting {
		t.Fatalf("initial status = %s, want waiting", got.Status)
	}
	// Simulate d_short's wait resolving while the run's requeue write failed:
	// automation_waits.resolved_at is set, but automation_runs stays 'waiting'.
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`UPDATE automation_waits SET resolved_at = ?, outcome = 'timeout' WHERE run_id = ? AND step_id = 'd_short'`,
		e.s.nowMS(), run.ID); err != nil {
		t.Fatalf("resolve d_short wait directly: %v", err)
	}
	// Reconciler must requeue the stranded run; draining completes d_short and
	// leaves the run parked on d_long.
	e.s.reconcileWaitingRuns(e.ctx)
	if got := e.run(run.ID); got.Status != RunQueued {
		t.Fatalf("after reconcileWaitingRuns: status = %s, want queued", got.Status)
	}
	e.s.DrainAutomationRuns(e.ctx)
	mid := e.run(run.ID)
	if mid.Status != RunWaiting {
		t.Fatalf("after draining reconciled run: status = %s, want waiting (for d_long)", mid.Status)
	}
	if ds := stepByID(mid, "d_short"); ds == nil || ds.Status != "succeeded" {
		t.Fatalf("d_short = %+v, want succeeded", ds)
	}
	// Calling reconcileWaitingRuns again while d_short is succeeded and d_long's
	// wait is still open must NOT spuriously requeue the run.
	e.s.reconcileWaitingRuns(e.ctx)
	if got := e.run(run.ID); got.Status != RunWaiting {
		t.Fatalf("legitimately waiting run was spuriously requeued: status = %s, want waiting", got.Status)
	}
}

// TestAutomationParallelMultipleWaitForChildren verifies a parallel block with
// two or more event-driven wait_for children parks all waits, wakes on the
// first resolved wait while keeping the remaining wait parked, and completes
// once every wait resolves (WP-2103 / 2382.29).
func TestAutomationParallelMultipleWaitForChildren(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	p := e.project(e.admin, "MultiWait", "")
	i1 := e.issue(e.admin, IssueInput{Project: p.Key, Title: "First watched"})
	i2 := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Second watched"})
	other := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Unrelated"})

	a := e.addAuto(p, "ParallelTwoWaitFor", Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{
			{
				Type: "parallel", ID: "fan",
				Steps: []Action{
					{Type: "wait_for", ID: "w1", Extra: map[string]any{"event": EvIssueCommented, "key": "issue:" + i1.Key, "timeout": "1h"}},
					{Type: "wait_for", ID: "w2", Extra: map[string]any{"event": EvIssueCommented, "key": "issue:" + i2.Key, "timeout": "1h"}},
				},
			},
			{
				Type:  "create_issue",
				ID:    "joined",
				Title: "Both resolved: {{.Steps.w1.Event.IssueKey}} & {{.Steps.w2.Event.IssueKey}} ({{.Steps.fan.Succeeded}}/{{.Steps.fan.Branches}})",
			},
		},
	})

	run := e.manual(a, nil)
	e.s.DrainAutomationRuns(ctx)

	openWaits := func() int {
		t.Helper()
		var n int
		if err := e.s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM automation_waits WHERE run_id = ? AND resolved_at IS NULL`, run.ID).Scan(&n); err != nil {
			t.Fatalf("count open waits: %v", err)
		}
		return n
	}

	got := e.run(run.ID)
	if got.Status != RunWaiting || openWaits() != 2 {
		t.Fatalf("initial park: status=%s openWaits=%d, want waiting with 2 open waits", got.Status, openWaits())
	}
	if w1, w2 := stepByID(got, "w1"), stepByID(got, "w2"); w1 == nil || w1.Status != "waiting" || w2 == nil || w2.Status != "waiting" {
		t.Fatalf("expected both w1 and w2 waiting, got w1=%+v w2=%+v", w1, w2)
	}

	// Unrelated issue comment must not wake the run.
	if _, err := e.s.AddComment(ctx, e.admin, other.Key, "noise"); err != nil {
		t.Fatalf("comment other: %v", err)
	}
	e.s.DrainAutomationRuns(ctx)
	if got = e.run(run.ID); got.Status != RunWaiting || openWaits() != 2 {
		t.Fatalf("unrelated event changed wait state: status=%s openWaits=%d", got.Status, openWaits())
	}

	// First watched issue resolves w1: run wakes to queued, completes w1, and stays parked on w2.
	if _, err := e.s.AddComment(ctx, e.admin, i1.Key, "first done"); err != nil {
		t.Fatalf("comment i1: %v", err)
	}
	if got = e.run(run.ID); got.Status != RunQueued {
		t.Fatalf("after first wait_for event: status=%s, want queued", got.Status)
	}
	e.s.DrainAutomationRuns(ctx)
	got = e.run(run.ID)
	if got.Status != RunWaiting || openWaits() != 1 {
		t.Fatalf("after draining first wait: status=%s openWaits=%d, want waiting with 1 open wait", got.Status, openWaits())
	}
	if w1 := stepByID(got, "w1"); w1 == nil || w1.Status != "succeeded" {
		t.Fatalf("w1 after first event = %+v, want succeeded", w1)
	}
	if w2 := stepByID(got, "w2"); w2 == nil || w2.Status != "waiting" {
		t.Fatalf("w2 after first event = %+v, want waiting", w2)
	}

	// Second watched issue resolves w2: parallel joins and downstream step sees both events.
	if _, err := e.s.AddComment(ctx, e.admin, i2.Key, "second done"); err != nil {
		t.Fatalf("comment i2: %v", err)
	}
	e.s.DrainAutomationRuns(ctx)
	got = e.run(run.ID)
	if got.Status != RunSucceeded || openWaits() != 0 {
		t.Fatalf("after second wait: status=%s (%s) openWaits=%d, want succeeded with 0 open waits", got.Status, got.Error, openWaits())
	}
	joinedStep := stepByID(got, "joined")
	if joinedStep == nil || joinedStep.Status != "succeeded" {
		t.Fatalf("joined step = %+v, want succeeded", joinedStep)
	}
	joinedIss, err := e.s.GetIssue(ctx, e.admin, joinedStep.Outputs["Key"].(string))
	if err != nil {
		t.Fatalf("GetIssue joined: %v", err)
	}
	wantTitle := fmt.Sprintf("Both resolved: %s & %s (2/2)", i1.Key, i2.Key)
	if joinedIss.Title != wantTitle {
		t.Fatalf("joined title = %q, want %q", joinedIss.Title, wantTitle)
	}
}

// TestAutomationParallelConcurrencyLimitStopDryRunAndRepeatBlock verifies:
// (1) semaphore enforces max_concurrency strictly (peak == 2 across 5 branches);
// (2) max_concurrency defaults to 4 when unset/non-positive, clamps to 8 in engine,
//
//	and >8 is rejected at save time;
//
// (3) on_error=stop fails the parallel block and skips downstream steps;
// (4) dry-run marks parallel, branches, and downstream steps would_run without side effects;
// (5) shared startBlockStep handles repeat only_if skip and on_error=continue (WP-2103 / 2382.30, WP-2104 / 2382.40).
func TestAutomationParallelConcurrencyLimitStopDryRunAndRepeatBlock(t *testing.T) {
	registerTestActions()
	e := newEnv(t)
	ctx := e.ctx
	p := e.project(e.admin, "ConcPar", "")

	// 1. Semaphore enforcement: 5 branches with max_concurrency=2 must peak at exactly 2.
	probeKey := t.Name() + "_sem"
	probe := &concProbe{
		entered: make(chan struct{}, 10),
		release: make(chan struct{}),
	}
	flakyMu.Lock()
	concProbes[probeKey] = probe
	flakyMu.Unlock()
	defer func() {
		flakyMu.Lock()
		delete(concProbes, probeKey)
		flakyMu.Unlock()
	}()

	semBranches := make([]Action, 5)
	for i := range semBranches {
		semBranches[i] = Action{Type: "test_conc_probe", ID: fmt.Sprintf("p%d", i+1), Extra: map[string]any{"key": probeKey}}
	}
	aSem := e.addAuto(p, "SemLimit", Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{
			Type:  "parallel",
			ID:    "fan",
			Extra: map[string]any{"max_concurrency": 2},
			Steps: semBranches,
		}},
	})
	semRun := e.manual(aSem, nil)
	done := make(chan struct{})
	go func() {
		e.s.DrainAutomationRuns(ctx)
		close(done)
	}()
	for range 2 {
		select {
		case <-probe.entered:
		case <-time.After(5 * time.Second):
			close(probe.release)
			<-done
			t.Fatalf("timed out waiting for 2 concurrent branches to start")
		}
	}
	select {
	case <-probe.entered:
		close(probe.release)
		<-done
		t.Fatalf("3rd branch started while 2 were held; semaphore failed to enforce max_concurrency=2")
	case <-time.After(40 * time.Millisecond):
	}
	close(probe.release)
	<-done
	if got := e.run(semRun.ID); got.Status != RunSucceeded {
		t.Fatalf("semaphore run status = %s (%s), want succeeded", got.Status, got.Error)
	}
	probe.mu.Lock()
	peak := probe.peak
	probe.mu.Unlock()
	if peak != 2 {
		t.Fatalf("peak concurrency = %d, want exactly 2", peak)
	}

	// 1b. Unset max_concurrency also enforces real semaphore parallelism at parallelMaxConcurrencyDefault (4) (2840.26).
	defProbeKey := t.Name() + "_default_sem"
	defProbe := &concProbe{
		entered: make(chan struct{}, 10),
		release: make(chan struct{}),
	}
	flakyMu.Lock()
	concProbes[defProbeKey] = defProbe
	flakyMu.Unlock()
	defer func() {
		flakyMu.Lock()
		delete(concProbes, defProbeKey)
		flakyMu.Unlock()
	}()
	defBranches := make([]Action, 6)
	for i := range defBranches {
		defBranches[i] = Action{Type: "test_conc_probe", ID: fmt.Sprintf("d%d", i+1), Extra: map[string]any{"key": defProbeKey}}
	}
	aDefSem := e.addAuto(p, "DefaultSemLimit", Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{Type: "parallel", ID: "fan", Steps: defBranches}},
	})
	defSemRun := e.manual(aDefSem, nil)
	defDone := make(chan struct{})
	go func() {
		e.s.DrainAutomationRuns(ctx)
		close(defDone)
	}()
	for range parallelMaxConcurrencyDefault {
		select {
		case <-defProbe.entered:
		case <-time.After(5 * time.Second):
			close(defProbe.release)
			<-defDone
			t.Fatalf("timed out waiting for %d default-concurrency branches to start", parallelMaxConcurrencyDefault)
		}
	}
	select {
	case <-defProbe.entered:
		close(defProbe.release)
		<-defDone
		t.Fatalf("5th branch started while %d were held; default semaphore failed", parallelMaxConcurrencyDefault)
	case <-time.After(40 * time.Millisecond):
	}
	close(defProbe.release)
	<-defDone
	if got := e.run(defSemRun.ID); got.Status != RunSucceeded {
		t.Fatalf("default semaphore run status = %s (%s), want succeeded", got.Status, got.Error)
	}
	defProbe.mu.Lock()
	defPeak := defProbe.peak
	defProbe.mu.Unlock()
	if defPeak != parallelMaxConcurrencyDefault {
		t.Fatalf("default peak concurrency = %d, want %d", defPeak, parallelMaxConcurrencyDefault)
	}

	// 2. max_concurrency default (4) when omitted, save-time rejection above cap (8),
	// and engine-side clamp to parallelMaxConcurrencyCap (8) and default (4) for <=0.
	badCapRule := Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{
			Type:  "parallel",
			Extra: map[string]any{"max_concurrency": parallelMaxConcurrencyCap + 1},
			Steps: []Action{{Type: "create_issue", Title: "Too wide"}},
		}},
	}
	if _, err := e.s.CreateAutomation(ctx, e.admin, p.Key, AutomationInput{
		Name: parallelStrPtr("BadCap"), Rule: &badCapRule, Enabled: parallelBoolPtr(true),
	}); err == nil {
		t.Fatalf("expected max_concurrency=%d to fail validation", parallelMaxConcurrencyCap+1)
	}
	for _, tc := range []struct {
		name  string
		extra map[string]any
		want  int
	}{
		{"unset defaults to 4", nil, parallelMaxConcurrencyDefault},
		{"zero defaults to 4", map[string]any{"max_concurrency": 0}, parallelMaxConcurrencyDefault},
		{"over cap clamps to 8", map[string]any{"max_concurrency": 99}, parallelMaxConcurrencyCap},
	} {
		n := automationBudget
		rule := &Rule{
			Trigger: Trigger{Event: "manual"},
			Actions: []Action{{
				Type:  "parallel",
				ID:    "fan",
				Extra: tc.extra,
				Steps: []Action{{Type: "test_count", ID: "b1", Extra: map[string]any{"key": t.Name() + tc.name}}},
			}},
		}
		x := &execution{
			s: e.s, run: &AutomationRun{ProjectID: p.ID}, a: &Automation{Name: tc.name, ProjectID: p.ID},
			rule: rule, ev: &Event{Kind: EvManual, ProjectID: p.ID}, budget: &n,
			actor: e.admin, steps: map[string]map[string]any{}, prev: map[string]any{}, rows: map[string]*RunStep{},
		}
		if err := x.walk(ctx); err != nil {
			t.Fatalf("%s: walk: %v", tc.name, err)
		}
		row := x.rows[rowKey("fan", 1)]
		if row == nil || row.Inputs["max_concurrency"] != tc.want {
			t.Fatalf("%s: recorded max_concurrency = %v, want %d", tc.name, row.Inputs["max_concurrency"], tc.want)
		}
	}

	// 3. on_error=stop fails the parallel block and prevents downstream steps from running.
	aStop := e.addAuto(p, "StopSkipsDownstream", Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{
			{
				Type:    "parallel",
				ID:      "fan",
				OnError: "stop",
				Steps: []Action{
					{Type: "comment", ID: "bad_branch", Body: "no issue attached"},
					{Type: "create_issue", ID: "ok_branch", Title: "Sibling created"},
				},
			},
			{Type: "create_issue", ID: "never_runs", Title: "Must not run after on_error=stop"},
		},
	})
	rStop := e.manual(aStop, nil)
	e.s.DrainAutomationRuns(ctx)
	gotStop := e.run(rStop.ID)
	if gotStop.Status != RunFailed {
		t.Fatalf("on_error=stop run status = %s, want failed", gotStop.Status)
	}
	if fan := stepByID(gotStop, "fan"); fan == nil || fan.Status != "failed" {
		t.Fatalf("on_error=stop parallel row = %+v, want failed", fan)
	}
	if okb := stepByID(gotStop, "ok_branch"); okb == nil || okb.Status != "succeeded" {
		t.Fatalf("on_error=stop sibling ok_branch = %+v, want succeeded", okb)
	}
	if badb := stepByID(gotStop, "bad_branch"); badb == nil || badb.Status != "failed" || !strings.Contains(badb.Error, "no issue") {
		t.Fatalf("on_error=stop failing bad_branch = %+v, want failed with 'no issue'", badb)
	}
	if nr := stepByID(gotStop, "never_runs"); nr != nil {
		t.Fatalf("downstream step ran after on_error=stop parallel failure: %+v", nr)
	}

	// 4. Dry-run marks parallel, every branch, and downstream step as would_run and creates no issues.
	aDry := e.addAuto(p, "DryRunAll", Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{
			{
				Type: "parallel", ID: "fan",
				Steps: []Action{
					{Type: "create_issue", ID: "b1", Title: "Dry branch 1"},
					{Type: "create_issue", ID: "b2", Title: "Dry branch 2"},
				},
			},
			{Type: "create_issue", ID: "after", OnlyIf: "{{.Steps.b1.OK}}", Title: "Dry after"},
		},
	})
	var beforeCount int
	if err := e.s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM issues WHERE project_id = ?`, p.ID).Scan(&beforeCount); err != nil {
		t.Fatal(err)
	}
	dryRes, err := e.s.TestAutomation(ctx, e.admin, aDry.ID, TestInput{})
	if err != nil {
		t.Fatalf("TestAutomation: %v", err)
	}
	dryRun := &AutomationRun{Steps: dryRes.Steps}
	for _, sid := range []string{"fan", "b1", "b2", "after"} {
		st := stepByID(dryRun, sid)
		if st == nil || st.Status != "would_run" {
			t.Fatalf("dry-run step %q = %+v, want would_run", sid, st)
		}
	}
	var afterCount int
	if err := e.s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM issues WHERE project_id = ?`, p.ID).Scan(&afterCount); err != nil {
		t.Fatal(err)
	}
	if afterCount != beforeCount {
		t.Fatalf("dry-run created %d issues, want 0", afterCount-beforeCount)
	}

	// 5. Shared startBlockStep on repeat: only_if false skips; only_if error with on_error=continue continues.
	aRep := e.addAuto(p, "RepeatOnlyIf", Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{
			{Type: "repeat", ID: "skip_r", OnlyIf: "false", Extra: map[string]any{"max": 2}, Steps: []Action{{Type: "create_issue", ID: "rs1", Title: "Never"}}},
			{Type: "repeat", ID: "err_r", OnlyIf: "{{.NoSuchField.Boom}}", OnError: "continue", Extra: map[string]any{"max": 2}, Steps: []Action{{Type: "create_issue", ID: "rs2", Title: "Never"}}},
			{Type: "create_issue", ID: "after_r", Title: "After repeat blocks"},
		},
	})
	rRep := e.manual(aRep, nil)
	e.s.DrainAutomationRuns(ctx)
	gotRep := e.run(rRep.ID)
	if gotRep.Status != RunSucceeded {
		t.Fatalf("repeat only_if run = %s (%s), want succeeded", gotRep.Status, gotRep.Error)
	}
	if sr := stepByID(gotRep, "skip_r"); sr == nil || sr.Status != "skipped" {
		t.Fatalf("skip_r = %+v, want skipped", sr)
	}
	if er := stepByID(gotRep, "err_r"); er == nil || er.Status != "failed" {
		t.Fatalf("err_r = %+v, want failed", er)
	}
	if ar := stepByID(gotRep, "after_r"); ar == nil || ar.Status != "succeeded" {
		t.Fatalf("after_r = %+v, want succeeded", ar)
	}

	// Shared startBlockStep on repeat: a deleted trigger issue during only_if skips cleanly.
	goneBudget := automationBudget
	goneRule := &Rule{
		Trigger: Trigger{Event: "created"},
		Actions: []Action{{
			Type:   "repeat",
			ID:     "gone_r",
			OnlyIf: "{{.Issue.Title}}",
			Extra:  map[string]any{"max": 2},
			Steps:  []Action{{Type: "create_issue", ID: "gs1", Title: "Never"}},
		}},
	}
	xGone := &execution{
		s: e.s, run: &AutomationRun{ProjectID: p.ID}, a: &Automation{Name: "RepeatIssueGone", ProjectID: p.ID},
		rule: goneRule, ev: &Event{Kind: EvIssueCreated, ProjectID: p.ID, IssueID: 999999}, budget: &goneBudget,
		actor: e.admin, steps: map[string]map[string]any{}, prev: map[string]any{}, rows: map[string]*RunStep{},
	}
	if err := xGone.walk(ctx); err != nil {
		t.Fatalf("repeat deleted issue walk: %v", err)
	}
	if gr := xGone.rows[rowKey("gone_r", 1)]; gr == nil || gr.Status != "skipped" || gr.Log != "the issue was deleted" {
		t.Fatalf("repeat deleted issue row = %+v, want skipped (the issue was deleted)", gr)
	}
}
