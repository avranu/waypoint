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

// automationBabysit starts a babysit of #7 from a rule of be's project
// that bob, an owner of it with a Claude runner, saved, and then removes
// bob from the project. Bob is a viewer of another project the repository
// is attached to as well (audit #2858.5).
func automationBabysit(t *testing.T, be *bsEnv) (*Actor, *PullRequest) {
	t.Helper()
	pr := be.open()
	bob := be.user("bob", false)
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, "bob", "owner"); err != nil {
		t.Fatal(err)
	}
	other := be.project(be.admin, "Other", "kanban")
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, ?, 0)`, other.ID, be.f.ID, pr.Repo); err != nil {
		t.Fatal(err)
	}
	// Only be's project reviews the pull request.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE automations SET enabled = 0 WHERE project_id = ?`, other.ID); err != nil {
		t.Fatal(err)
	}
	if err := be.s.SetMember(be.ctx, be.admin, other.Key, "bob", "viewer"); err != nil {
		t.Fatal(err)
	}
	yes := true
	be.runner(bob, "bobs", func(r *RunnerRegistration) { r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}} })
	a := &Automation{ID: 1, ProjectID: be.p.ID, Name: "Babysit", savedBy: bob.User.ID}
	b, err := be.s.StartBabysit(be.ctx, &Actor{User: be.admin.User, Automation: a.ref()}, pr.ID, BabysitInput{})
	if err != nil {
		t.Fatal(err)
	}
	if b.ownerID != bob.User.ID || b.ownerProject != be.p.ID {
		t.Fatalf("babysit owner = %d in project %d", b.ownerID, b.ownerProject)
	}
	be.s.Wait()
	if err := be.s.RemoveMember(be.ctx, be.admin, be.p.Key, "bob"); err != nil {
		t.Fatal(err)
	}
	return bob, pr
}

// WP-2190, audit #2858.3 and .5: an automation's babysit stops sending
// rounds to a saver removed from the rule's project, though they can still
// see another project of the repository, and the refusal is handed to a
// person once rather than repeated round after round.
func TestAutomationBabysitRoundsRecheckSaver(t *testing.T) {
	be := newBabysitEnv(t)
	automationBabysit(t, be)
	be.ci("7777777aaaa", CheckFailed)
	for range 3 {
		be.setClock(be.clockNow().Add(10 * time.Minute))
		be.step()
	}
	b := be.babysit()
	if n := len(be.jobs()); n != 0 {
		t.Fatalf("removed saver's runner was given %d rounds", n)
	}
	if len(b.Rounds) != 1 || b.Rounds[0].Recoverable || b.State != BabysitNeedsPerson || !strings.Contains(b.Wait, "member") {
		t.Fatalf("babysit = %s %q, rounds %+v", b.State, b.Wait, b.Rounds)
	}
}

// WP-2190, audit #2858.1: a resumed babysit keeps the rule's project, so its
// rounds still check the saver's membership.
func TestResumedAutomationBabysitRechecksSaver(t *testing.T) {
	be := newBabysitEnv(t)
	bob, pr := automationBabysit(t, be)
	now := be.clockNow().UnixMilli()
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET armed_at = ? WHERE id = ?`, now, pr.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET state = ?, ended_at = ? WHERE pr_id = ?`, BabysitGaveUp, now, pr.ID); err != nil {
		t.Fatal(err)
	}
	if !be.s.resumeBabysit(be.ctx, pr.ID) {
		t.Fatal("not resumed")
	}
	b := be.babysit()
	if b.Via != viaResume || b.ownerID != bob.User.ID || b.ownerProject != be.p.ID {
		t.Fatalf("resumed babysit = via %q owner %d project %d", b.Via, b.ownerID, b.ownerProject)
	}
	if why, _ := be.s.babysitGateFor(be.ctx, b, be.pr(7)); !strings.Contains(why, "member") {
		t.Fatalf("resumed babysit's round gate = %q", why)
	}
}

// WP-2190, audit #2858.2: a held change isn't pushed from a removed saver's
// runner, even once a person approved it.
func TestHeldPushRechecksSaver(t *testing.T) {
	be := newBabysitEnv(t)
	automationBabysit(t, be)
	b := be.babysit()
	r := &BabysitRound{N: 1, SHA: "7777777aaaa", Held: &HeldEdit{Files: []string{".github/workflows/ci.yml"}, Patch: "x", State: heldAsked}}
	b.Rounds = append(b.Rounds, *r)
	be.s.applyHeld(be.ctx, b, be.pr(7), &b.Rounds[len(b.Rounds)-1], true)
	var n int
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM runner_jobs WHERE source = ?`, babysitHeldSource).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if h := b.Rounds[len(b.Rounds)-1].Held; n != 0 || h.State != heldFailed || !strings.Contains(h.Why, "member") {
		t.Fatalf("held push: %d jobs, %s %q", n, h.State, h.Why)
	}
}

// WP-2190, audit #2858.4: an automation's audit queued before its saver left
// the project isn't handed to their runner afterwards.
func TestQueuedAuditRechecksOwner(t *testing.T) {
	ae := newAgentEnv(t)
	bob, box, rule := removedSaver(t, ae, Action{Type: "audit", ID: "audit", Extra: map[string]any{"target": "recent", "since": "3d"}})
	saved := &Automation{ID: rule.ID, ProjectID: ae.p.ID, Name: rule.Name, savedBy: bob.User.ID}
	a, err := ae.s.RequestAudit(ae.ctx, &Actor{User: ae.admin.User, Automation: saved.ref()}, AuditInput{Project: ae.p.Key, Target: "recent", Since: "3d", Models: []string{"claude/sonnet"}})
	if err != nil {
		t.Fatal(err)
	}
	ae.s.Wait()
	// It waits for a retry, its first job gone.
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `DELETE FROM runner_jobs WHERE source = ?`, auditSource); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `UPDATE code_audits SET status = ?, job_id = NULL WHERE id = ?`, AuditQueued, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := ae.s.RemoveMember(ae.ctx, ae.admin, ae.p.Key, "bob"); err != nil {
		t.Fatal(err)
	}
	ae.s.advanceAuditNow(ae.ctx, a.ID)
	ae.work()
	if w := ae.rpoll(bob, box); w.Job != nil {
		t.Fatalf("removed owner's runner was handed the audit: %+v", w.Job)
	}
	if got := ae.audit(a.ID); got.Status != AuditFailed || !strings.Contains(got.Error, "member") {
		t.Fatalf("audit = %s %q", got.Status, got.Error)
	}
}

// WP-2190, audit #2882.1: a babysit arming started on the armer's runner
// stops sending them rounds once they leave the project.
func TestArmedBabysitRechecksArmer(t *testing.T) {
	be := newBabysitEnv(t)
	pr := be.open()
	if _, err := be.s.db.W.ExecContext(be.ctx, `DELETE FROM babysits WHERE pr_id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	bob := be.user("bob", false)
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, "bob", "editor"); err != nil {
		t.Fatal(err)
	}
	yes := true
	be.runner(bob, "bobs", func(r *RunnerRegistration) { r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}} })
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET armed_at = ?, armed_by = ?, armed_agent = '' WHERE id = ?`, be.s.nowMS(), bob.User.ID, pr.ID); err != nil {
		t.Fatal(err)
	}
	be.s.maybeAutoMerge(be.ctx, pr.ID)
	be.s.Wait()
	b := be.babysit()
	if b == nil || b.ownerID != bob.User.ID || b.ownerProject != be.p.ID {
		t.Fatalf("armed babysit = %+v", b)
	}
	if err := be.s.RemoveMember(be.ctx, be.admin, be.p.Key, "bob"); err != nil {
		t.Fatal(err)
	}
	be.ci("7777777aaaa", CheckFailed)
	be.step()
	if n := len(be.jobs()); n != 0 {
		t.Fatalf("removed armer's runner was given %d rounds", n)
	}
	if b := be.babysit(); b.State != BabysitNeedsPerson || !strings.Contains(b.Wait, "member") {
		t.Fatalf("babysit = %s %q", b.State, b.Wait)
	}
}

// WP-2190, audit #2882.1: a rule with no project (an admin's) holds its
// saver to the pull request's project.
func TestAdminRuleBabysitRechecksSaver(t *testing.T) {
	be := newBabysitEnv(t)
	pr := be.open()
	bob := be.user("bob", false)
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, "bob", "editor"); err != nil {
		t.Fatal(err)
	}
	a := &Automation{ID: 1, Name: "Babysit everything", savedBy: bob.User.ID}
	b, err := be.s.StartBabysit(be.ctx, &Actor{User: be.admin.User, Automation: a.ref()}, pr.ID, BabysitInput{})
	if err != nil {
		t.Fatal(err)
	}
	if b.ownerID != bob.User.ID || b.ownerProject != be.p.ID {
		t.Fatalf("babysit owner = %d in project %d", b.ownerID, b.ownerProject)
	}
	be.s.Wait()
	if err := be.s.RemoveMember(be.ctx, be.admin, be.p.Key, "bob"); err != nil {
		t.Fatal(err)
	}
	if why, _ := be.s.babysitGateFor(be.ctx, be.babysit(), be.pr(7)); !strings.Contains(why, "member") {
		t.Fatalf("round gate = %q", why)
	}
}

// WP-2190, audit #2882.1: a babysit recovered onto the project's fallback
// owner holds that owner to the project.
func TestRecoveredBabysitHoldsFallbackOwner(t *testing.T) {
	be := newBabysitEnv(t)
	pr := be.open()
	bob := be.user("bob", false)
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, "bob", "editor"); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.StartBabysit(be.ctx, bob, pr.ID, BabysitInput{}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	b := be.babysit()
	if b.ownerProject != 0 {
		t.Fatalf("a person's own babysit is held to project %d", b.ownerProject)
	}
	be.runnerOnline()
	if !be.s.maybeRecoverBabysitOwner(be.ctx, b, be.pr(7), claudeCLI) {
		t.Fatal("not recovered onto the project's owner")
	}
	if b := be.babysit(); b.ownerID != be.admin.User.ID || b.ownerProject != be.p.ID {
		t.Fatalf("recovered babysit = owner %d project %d", b.ownerID, b.ownerProject)
	}
}

// WP-2190, audit #2882.5: the saver taking a rule's babysit on as their own
// (they can still edit through another project) drops the rule's project.
func TestTakingOverARulesBabysitDropsItsProject(t *testing.T) {
	be := newBabysitEnv(t)
	bob, pr := automationBabysit(t, be)
	other := be.project(be.admin, "Third", "kanban")
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, ?, 0)`, other.ID, be.f.ID, pr.Repo); err != nil {
		t.Fatal(err)
	}
	if err := be.s.SetMember(be.ctx, be.admin, other.Key, "bob", "editor"); err != nil {
		t.Fatal(err)
	}
	// It was resumed since, so the rule no longer pins it.
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET started_via = ?, started_by = NULL, state = ? WHERE pr_id = ?`, viaResume, BabysitNeedsPerson, pr.ID); err != nil {
		t.Fatal(err)
	}
	if why, _ := be.s.babysitGateFor(be.ctx, be.babysit(), be.pr(7)); !strings.Contains(why, "member") {
		t.Fatalf("before: round gate = %q", why)
	}
	if _, err := be.s.StartBabysit(be.ctx, bob, pr.ID, BabysitInput{}); err != nil {
		t.Fatal(err)
	}
	b := be.babysit()
	if b.ownerID != bob.User.ID || b.ownerProject != 0 || b.StartedBy != "bob" {
		t.Fatalf("taken over: owner %d project %d by %q", b.ownerID, b.ownerProject, b.StartedBy)
	}
	if why, _ := be.s.babysitOwnerAccess(be.ctx, b); why != "" {
		t.Fatalf("after: owner access = %q", why)
	}
}

// heldRound adds a held change to b's rounds and returns it.
func heldRound(b *Babysit, state string) *BabysitRound {
	b.Rounds = append(b.Rounds, BabysitRound{N: 1, SHA: "7777777aaaa", Held: &HeldEdit{Files: []string{".github/workflows/ci.yml"}, Patch: "x", State: state}})
	return &b.Rounds[len(b.Rounds)-1]
}

// WP-2190, audit #2882.3: a held change judged safe for a removed saver
// isn't asked of them (they couldn't file it, nor have it pushed): it fails,
// once.
func TestHeldChangeOfRemovedSaverIsntAsked(t *testing.T) {
	be := newBabysitEnv(t)
	automationBabysit(t, be)
	b := be.babysit()
	r := heldRound(b, heldJudging)
	be.s.applyHeld(be.ctx, b, be.pr(7), r, false)
	var reqs, jobs int
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT (SELECT count(*) FROM requests WHERE tool_use_id LIKE ?), (SELECT count(*) FROM runner_jobs WHERE source = ?)`, heldRequestKey+"%", babysitHeldSource).Scan(&reqs, &jobs); err != nil {
		t.Fatal(err)
	}
	if reqs != 0 || jobs != 0 || r.Held.State != heldFailed || !strings.Contains(r.Held.Why, "member") {
		t.Fatalf("held: %d requests, %d jobs, %s %q", reqs, jobs, r.Held.State, r.Held.Why)
	}
	if be.s.heldWait(be.ctx, b, be.pr(7), r) {
		t.Fatal("a failed held change still holds the babysit")
	}
}

// WP-2190, audit #2882.6: an approved held change whose owner can't be read
// for a moment stays approved, and the next step pushes it.
func TestApprovedHeldPushSurvivesUnreadableOwner(t *testing.T) {
	be := newBabysitEnv(t)
	pr := be.open()
	bob := be.user("bob", false)
	if err := be.s.SetMember(be.ctx, be.admin, be.p.Key, "bob", "owner"); err != nil {
		t.Fatal(err)
	}
	yes := true
	be.runner(bob, "bobs", func(r *RunnerRegistration) { r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}} })
	a := &Automation{ID: 1, ProjectID: be.p.ID, Name: "Babysit", savedBy: bob.User.ID}
	if _, err := be.s.StartBabysit(be.ctx, &Actor{User: be.admin.User, Automation: a.ref()}, pr.ID, BabysitInput{}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	b := be.babysit()
	r := heldRound(b, heldJudging)
	if err := be.s.askHeld(be.ctx, b, be.pr(7), r); err != nil || r.Held.State != heldAsked {
		t.Fatalf("asked: %s %v", r.Held.State, err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE requests SET state = ?, answer = ? WHERE id = ?`, RequestAnswered, heldPush, r.Held.Request); err != nil {
		t.Fatal(err)
	}
	unreadable := func(v any) {
		t.Helper()
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE users SET disabled = ? WHERE id = ?`, v, bob.User.ID); err != nil {
			t.Fatal(err)
		}
	}
	unreadable("unreadable")
	be.s.applyHeld(be.ctx, b, be.pr(7), r, true)
	unreadable(0)
	if r.Held.State != heldAsked {
		t.Fatalf("held after a failed read = %s %q", r.Held.State, r.Held.Why)
	}
	b = be.babysit()
	r = &b.Rounds[len(b.Rounds)-1]
	if !be.s.heldWait(be.ctx, b, be.pr(7), r) || r.Held.State != heldApplying || r.Held.Job == 0 {
		t.Fatalf("held on the next step = %s %q", r.Held.State, r.Held.Why)
	}
}

// WP-2190: an admin's rule runs on its saver's runners only while they are
// an admin.
func TestAdminRuleRunnerStepRechecksAdmin(t *testing.T) {
	ae := newAgentEnv(t)
	carol := ae.user("carol", true)
	box := ae.runner(carol, "carols", func(r *RunnerRegistration) {
		r.AllowedDirs = []string{"/work"}
		r.CLIs = []RunnerCLI{{Name: "claude"}}
	})
	name := "Carol's rule"
	a, err := ae.s.CreateAdminAutomation(ae.ctx, carol, AutomationInput{Name: &name, Rule: &Rule{Trigger: Trigger{Event: "manual"},
		Actions: []Action{{Type: "run_command", Extra: map[string]any{"command": "echo hi", "dir": "/work"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.db.W.ExecContext(ae.ctx, `UPDATE users SET is_admin = 0 WHERE id = ?`, carol.User.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ae.s.RunAutomationNow(ae.ctx, ae.admin, a.ID, nil, ""); err != nil {
		t.Fatal(err)
	}
	ae.work()
	if w := ae.rpoll(carol, box); w.Job != nil {
		t.Fatalf("a former admin's runner was handed the admin rule's job: %+v", w.Job)
	}
	runs := ae.env.runs(a)
	if len(runs) != 1 {
		t.Fatalf("runs = %+v", runs)
	}
	if r := ae.runStatus(runs[0]); r.Status != RunFailed || !strings.Contains(r.Error, "admin") {
		t.Fatalf("run = %s %q", r.Status, r.Error)
	}
}
