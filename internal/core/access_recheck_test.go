package core

import (
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/users"
)

// removedSaver is a rule bob saved before being removed from the project,
// and bob's runner.
func removedSaver(t *testing.T, ae *agentEnv, action Action) (*Actor, *Runner, *Automation) {
	t.Helper()
	bob := ae.user("bob", false)
	if err := ae.s.SetMember(ae.ctx, ae.admin, ae.p.Key, "bob", "owner"); err != nil {
		t.Fatal(err)
	}
	box := ae.runner(bob, "bobs", func(r *RunnerRegistration) {
		r.AllowedDirs = []string{"/work"}
		r.CLIs = []RunnerCLI{{Name: "claude"}}
		r.Features = []string{FeatureConfine, FeatureAudit}
	})
	name := "Bob's rule"
	a, err := ae.s.CreateAutomation(ae.ctx, bob, ae.p.Key, AutomationInput{Name: &name, Rule: &Rule{Trigger: Trigger{Event: "manual"}, Actions: []Action{action}}})
	if err != nil {
		t.Fatal(err)
	}
	return bob, box, a
}

// WP-2190: an automation's audit isn't sent to a saver who was removed.
func TestAutomationAuditRefusesRemovedSaver(t *testing.T) {
	ae := newAgentEnv(t)
	bob, box, a := removedSaver(t, ae, Action{Type: "audit", ID: "audit", Extra: map[string]any{"target": "recent", "since": "3d"}})
	if err := ae.s.RemoveMember(ae.ctx, ae.admin, ae.p.Key, "bob"); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.RunAutomationNow(ae.ctx, ae.admin, a.ID, nil, ""); err != nil {
		t.Fatal(err)
	}
	ae.work()
	if w := ae.rpoll(bob, box); w.Job != nil {
		t.Fatalf("removed saver's runner was handed an audit: %+v", w.Job)
	}
	runs := ae.env.runs(a)
	if len(runs) != 1 {
		t.Fatalf("runs = %+v", runs)
	}
	if r := ae.runStatus(runs[0]); r.Status != RunFailed || !strings.Contains(r.Error, "member") {
		t.Fatalf("run = %s %q", r.Status, r.Error)
	}
}

// WP-2190: nor is an automation's babysit.
func TestAutomationBabysitRefusesRemovedSaver(t *testing.T) {
	be := newBabysitEnv(t)
	pr := be.open()
	bob := be.user("bob", false)
	a := &Automation{ID: 1, ProjectID: be.p.ID, Name: "Babysit", savedBy: bob.User.ID}
	_, err := be.s.StartBabysit(be.ctx, &Actor{User: be.admin.User, Automation: a.ref()}, pr.ID, BabysitInput{})
	if err == nil || !strings.Contains(err.Error(), "member") {
		t.Fatalf("a removed saver's automation started a babysit: %v", err)
	}
}

// WP-2190: a job already queued is still collected after its owner left.
func TestAutomationStepCollectsJobAfterSaverRemoved(t *testing.T) {
	ae := newAgentEnv(t)
	bob, box, a := removedSaver(t, ae, Action{Type: "run_command", Extra: map[string]any{"command": "echo hi", "dir": "/work"}})
	if _, err := ae.s.RunAutomationNow(ae.ctx, ae.admin, a.ID, nil, ""); err != nil {
		t.Fatal(err)
	}
	ae.work()
	w := ae.rpoll(bob, box)
	if w.Job == nil {
		t.Fatal("no job")
	}
	if err := ae.s.RemoveMember(ae.ctx, ae.admin, ae.p.Key, "bob"); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.FinishRunnerJob(ae.ctx, bob, w.Job.ID, RunnerFinish{State: "done", Result: []byte(`{"exit_code":0,"output":"hi"}`)}); err != nil {
		t.Fatal(err)
	}
	ae.work()
	if r := ae.runStatus(ae.env.runs(a)[0]); r.Status != RunSucceeded {
		t.Fatalf("run = %s %q", r.Status, r.Error)
	}
}

// WP-2190: a question filed from a restricted token's session runs its
// automations with that token's permissions when it is announced later.
func TestAutoQuestionAutomationsKeepTokenPermissions(t *testing.T) {
	ae := newAgentEnv(t)
	run := []Action{{Type: "run_command", Extra: map[string]any{"command": "echo hi", "dir": "/work"}}}
	now := ae.addAuto(ae.p, "On request", Rule{Trigger: Trigger{Event: "request_created"}, Actions: run})
	late := ae.addAuto(ae.p, "Late", Rule{Trigger: Trigger{Event: "request_waiting", Extra: map[string]any{"after": "15m"}}, Actions: run})
	hermes := &Actor{User: ae.admin.User, Agent: "nous/hermes", Permissions: permissionSet(users.PermissionPresets[0].Permissions), TokenID: 1}
	for _, ev := range []HookEvent{
		hook("box", "cli-1", "SessionStart", func(h *HookEvent) { h.Repo = "me/app" }),
		hook("box", "cli-1", "Stop", func(h *HookEvent) { h.Repo, h.LastMessage = "me/app", autoMsg }),
	} {
		if _, err := ae.s.SessionHook(ae.ctx, hermes, []HookEvent{ev}); err != nil {
			t.Fatal(err)
		}
	}
	ae.setClock(ae.clockNow().Add(autoQuestionDelay + time.Second))
	ae.s.NotifyAutoQuestions(ae.ctx)
	ae.work()
	ae.setClock(ae.clockNow().Add(20 * time.Minute))
	ae.work()
	if w := ae.rpoll(ae.admin, ae.box); w.Job != nil {
		t.Fatalf("restricted token's auto question queued a runner job: %+v", w.Job)
	}
	for _, a := range []*Automation{now, late} {
		runs := ae.env.runs(a)
		if len(runs) != 1 {
			t.Fatalf("%s: runs = %+v", a.Name, runs)
		}
		if r := ae.runStatus(runs[0]); r.Status != RunFailed || !strings.Contains(r.Error, "runners.run") {
			t.Fatalf("%s: run = %s %q", a.Name, r.Status, r.Error)
		}
	}
}

// WP-2190: a failed read of the triggering user loses neither a timed-out
// watch nor a queued run.
func TestAutomationSurvivesUnreadableTriggeringUser(t *testing.T) {
	ae := newAgentEnv(t)
	a := ae.addAuto(ae.p, "Late", Rule{Trigger: Trigger{Event: "request_waiting", Extra: map[string]any{"after": "15m"}},
		Actions: []Action{{Type: "run_command", Extra: map[string]any{"command": "echo hi", "dir": "/work"}}}})
	bob := ae.user("bob", false)
	broken := func(v any) {
		t.Helper()
		if _, err := ae.s.db.W.ExecContext(ae.ctx, `UPDATE users SET disabled = ? WHERE id = ?`, v, bob.User.ID); err != nil {
			t.Fatal(err)
		}
	}
	ae.s.automate(ae.ctx, bob, &Event{Kind: EvRequestCreated, ProjectID: ae.p.ID, Data: map[string]any{"request": "R-1", "kind": RequestQuestion}})
	ae.setClock(ae.clockNow().Add(20 * time.Minute))
	broken("unreadable")
	ae.s.ExpireAutomationWaits(ae.ctx)
	if n := len(ae.env.runs(a)); n != 0 {
		t.Fatalf("runs while unreadable: %d", n)
	}
	broken(0)
	ae.s.ExpireAutomationWaits(ae.ctx)
	if n := len(ae.env.runs(a)); n != 1 {
		t.Fatalf("the watch was lost: %d runs", n)
	}
	broken("unreadable")
	ae.work()
	broken(0)
	if r := ae.env.runs(a)[0]; r.Status != RunQueued {
		t.Fatalf("run = %s %q, want queued again", r.Status, r.Error)
	}
	ae.setClock(ae.clockNow().Add(time.Minute))
	ae.work()
	if r := ae.runStatus(ae.env.runs(a)[0]); r.Status == RunQueued || strings.Contains(r.Error, "disabled or gone") {
		t.Fatalf("run = %s %q", r.Status, r.Error)
	}
}
