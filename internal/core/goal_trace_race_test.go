package core

import (
	"context"
	"sync"
	"testing"
	"time"
)

type staleGoalPass struct{}

// A trace pass that read the graph before a link was made doesn't write its
// rows over those of a pass that read it after: once a direct
// RecomputeGoalTraces returns, the task traces to the goal it was just
// linked to, whatever pass was under way beside it. Without the store lock a
// goals view could show, and a test could read, the stale grounding
// (TestGoalContextDraws failed on it in CI).
func TestGoalTracesStalePassLosesNoLink(t *testing.T) {
	e := newGoalCtxEnv(t)
	i := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Restyle the save button"})
	e.s.quiesceGoals(t)
	e.exec(`DELETE FROM goal_traces WHERE item_type = 'issue' AND item_id = ?`, i.ID)

	held, release := make(chan struct{}), make(chan struct{})
	e.s.goals.beforeStore = func(ctx context.Context) {
		if ctx.Value(staleGoalPass{}) != nil {
			close(held)
			<-release
		}
	}
	t.Cleanup(func() {
		e.s.quiesceGoals(t)
		e.s.goals.beforeStore = nil
	})
	stale := make(chan error, 1)
	go func() {
		_, err := e.s.storeGoalTraces(context.WithValue(e.ctx, staleGoalPass{}, true))
		stale <- err
	}()
	<-held

	e.serve(e.admin, i.Key, e.leaf.ID)
	direct := make(chan error, 1)
	go func() {
		_, err := e.s.RecomputeGoalTraces(e.ctx)
		direct <- err
	}()
	select {
	case err := <-direct:
		direct <- err
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	if err := <-stale; err != nil {
		t.Fatal(err)
	}
	if err := <-direct; err != nil {
		t.Fatal(err)
	}
	var grounding string
	var goal int64
	if err := e.s.db.R.QueryRow(`SELECT grounding, coalesce(goal_id, 0) FROM goal_traces WHERE item_type = 'issue' AND item_id = ?`, i.ID).Scan(&grounding, &goal); err != nil {
		t.Fatal(err)
	}
	if grounding != GroundPersonGoal || goal != e.leaf.ID {
		t.Fatalf("%s traces as %q to goal %d after it was linked to %d", i.Key, grounding, goal, e.leaf.ID)
	}
}

// A concurrent ListGoals call while the first restart recompute is still in
// storeGoalTraces must not see checked==true before the traces are committed
// and serve stale groundings (audit 3404.1).
func TestListGoalsConcurrentDoesNotServeStaleTraces(t *testing.T) {
	e := newGoalCtxEnv(t)
	i := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Keep traces fresh on restart"})
	e.serve(e.admin, i.Key, e.leaf.ID)
	e.s.quiesceGoals(t)

	// Simulate a restart with stale goal_traces: clear the issue's trace row
	// and mark goals unchecked so the next ListGoals recomputes synchronously.
	e.exec(`DELETE FROM goal_traces WHERE item_type = 'issue' AND item_id = ?`, i.ID)
	e.s.goals.mu.Lock()
	e.s.goals.checked = false
	e.s.goals.mu.Unlock()

	held, release := make(chan struct{}), make(chan struct{})
	var holdOnce, releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(func() { close(release) }) }
	e.s.goals.beforeStore = func(context.Context) {
		holdOnce.Do(func() {
			close(held)
			<-release
		})
	}
	t.Cleanup(func() {
		unlock()
		e.s.quiesceGoals(t)
		e.s.goals.beforeStore = nil
	})

	type res struct {
		ov  *GoalsOverview
		err error
	}
	first := make(chan res, 1)
	go func() {
		ov, err := e.s.ListGoals(e.ctx, e.admin, e.p.Key)
		first <- res{ov, err}
	}()
	<-held

	second := make(chan res, 1)
	go func() {
		ov, err := e.s.ListGoals(e.ctx, e.admin, e.p.Key)
		second <- res{ov, err}
	}()

	var r2 res
	select {
	case r2 = <-second:
		unlock()
	case <-time.After(100 * time.Millisecond):
		unlock()
		r2 = <-second
	}
	r1 := <-first
	if r1.err != nil {
		t.Fatalf("first ListGoals: %v", r1.err)
	}
	if r2.err != nil {
		t.Fatalf("second ListGoals: %v", r2.err)
	}
	if got := r2.ov.Totals[GroundPersonGoal]; got < 1 {
		t.Fatalf("concurrent ListGoals served stale totals %v (want %s >= 1)", r2.ov.Totals, GroundPersonGoal)
	}
}
