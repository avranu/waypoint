package core

import (
	"errors"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/users"
)

// A permission token's change can set off an automation, but the run can do
// no more than the token: its runner step is refused (WP-111).
func TestAutomationKeepsTokenPermissions(t *testing.T) {
	ae := newAgentEnv(t)
	a := ae.addAuto(ae.p, "Echo", Rule{Trigger: Trigger{Event: "created"}, Actions: []Action{
		{Type: "run_command", Extra: map[string]any{"command": "echo {{.Issue.Title}}", "dir": "/work"}},
	}})
	assistant := users.PermissionPresets[0].Permissions
	hermes := &Actor{User: ae.admin.User, Agent: "nous/hermes", Permissions: permissionSet(assistant), TokenID: 1}
	if !hermes.IsAgent() || !(&Actor{User: ae.admin.User, Permissions: PermissionSet{}}).IsAgent() {
		t.Fatal("a permission token should count as an agent")
	}
	ae.issue(hermes, IssueInput{Project: ae.p.Key, Title: "x; touch /tmp/pwned"})
	ae.work()
	if w := ae.rpoll(ae.admin, ae.box); w.Job != nil {
		t.Fatalf("the token's issue queued a runner job: %+v", w.Job)
	}
	runs, err := ae.s.ListAutomationRuns(ae.ctx, ae.admin, a.ID, 5, 0)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %v %v", runs, err)
	}
	if r := ae.runStatus(runs[0]); r.Status != RunFailed || !strings.Contains(r.Error, "runners.run") {
		t.Errorf("run = %s %q", r.Status, r.Error)
	}
	ae.issue(ae.admin, IssueInput{Project: ae.p.Key, Title: "hello"})
	ae.work()
	if w := ae.rpoll(ae.admin, ae.box); w.Job == nil {
		t.Error("Robin's issue should queue the job")
	}
}

// Delegating an issue to agents needs the queue permission.
func TestDelegationNeedsQueuePermission(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "Home", "")
	hermes := &Actor{User: e.admin.User, Agent: "nous/hermes", Permissions: permissionSet(users.PermissionPresets[0].Permissions)}
	if _, err := e.s.CreateIssue(e.ctx, hermes, IssueInput{Project: p.Key, Title: "x", Agent: "any"}); err == nil {
		t.Error("created a delegated issue without agents.manage")
	}
	i := e.issue(hermes, IssueInput{Project: p.Key, Title: "y"})
	any := "any"
	if _, err := e.s.UpdateIssue(e.ctx, hermes, i.Key, IssuePatch{Agent: &any}); err == nil {
		t.Error("delegated an issue without agents.manage")
	}
	if _, err := e.s.UpdateIssue(e.ctx, hermes, i.Key, IssuePatch{Comment: "hi"}); err != nil {
		t.Errorf("assistant comment with an edit: %v", err)
	}
	noComment := &Actor{User: e.admin.User, Agent: "x/y", Permissions: permissionSet([]Permission{PermIssuesEdit})}
	if _, err := e.s.UpdateIssue(e.ctx, noComment, i.Key, IssuePatch{Comment: "hi"}); err == nil {
		t.Error("commented through an edit without issues.comment")
	}
}

// WP-2281: refusing CreateIssue with --for / Agent tells restricted agents to
// omit --for to file directly under agent provenance rather than asking a person.
func TestDelegationRefusalGuidesOmitFor(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "Home", "")
	babysitter := &Actor{
		User:        e.admin.User,
		Agent:       "anthropic/claude-opus-5-5",
		Permissions: permissionSet(jobTokenPermissions),
	}
	for _, spec := range []string{"claude", "any", "none", "anyone"} {
		_, err := e.s.CreateIssue(e.ctx, babysitter, IssueInput{Project: p.Key, Title: "Follow-up", Agent: spec})
		if err == nil {
			t.Fatalf("CreateIssue(Agent=%q) succeeded without agents.manage", spec)
		}
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("CreateIssue(Agent=%q): err %v does not unwrap to ErrForbidden", spec, err)
		}
		var pe *PermissionError
		if !errors.As(err, &pe) || pe.Permission != PermAgentsManage {
			t.Fatalf("CreateIssue(Agent=%q): err %v is not PermissionError(agents.manage)", spec, err)
		}
		msg := err.Error()
		for _, want := range []string{"agents.manage", "Omit --for", "agent provenance", "never ask a person"} {
			if !strings.Contains(msg, want) {
				t.Errorf("CreateIssue(Agent=%q) error lacks %q: %s", spec, want, msg)
			}
		}
		if strings.Contains(msg, "Settings → API tokens") {
			t.Errorf("CreateIssue(Agent=%q) error should not tell agents to ask owner for Settings → API tokens: %s", spec, msg)
		}
	}

	// Omitting Agent (or whitespace-only Agent) succeeds directly under agent provenance.
	for _, agentIn := range []string{"", "   "} {
		created, err := e.s.CreateIssue(e.ctx, babysitter, IssueInput{Project: p.Key, Title: "Follow-up", Agent: agentIn})
		if err != nil {
			t.Fatalf("CreateIssue(Agent=%q): %v", agentIn, err)
		}
		if created.ReporterAgent != babysitter.Agent || created.Agent != babysitter.Agent {
			t.Errorf("CreateIssue(Agent=%q): ReporterAgent=%q Agent=%q, want %q", agentIn, created.ReporterAgent, created.Agent, babysitter.Agent)
		}
	}
	created, err := e.s.CreateIssue(e.ctx, babysitter, IssueInput{Project: p.Key, Title: "Follow-up target"})
	if err != nil {
		t.Fatalf("CreateIssue target: %v", err)
	}

	// UpdateIssue and BulkUpdate still refuse with PermissionError(agents.manage)
	// for both named specs and clearing to "" (AgentAnyone), and clarify that
	// changing --for requires it (while new tasks omit --for).
	for _, spec := range []string{"claude", ""} {
		s := spec
		for name, fn := range map[string]func() error{
			"UpdateIssue": func() error {
				_, err := e.s.UpdateIssue(e.ctx, babysitter, created.Key, IssuePatch{Agent: &s})
				return err
			},
			"BulkUpdate": func() error {
				_, err := e.s.BulkUpdate(e.ctx, babysitter, []string{created.Key}, IssuePatch{Agent: &s}, false)
				return err
			},
		} {
			err := fn()
			var pe *PermissionError
			if !errors.Is(err, ErrForbidden) || !errors.As(err, &pe) || pe.Permission != PermAgentsManage {
				t.Fatalf("%s(Agent=%q): err = %v, want PermissionError(agents.manage)", name, spec, err)
			}
			msg := err.Error()
			for _, want := range []string{"agents.manage", "--for", "omit --for", "never ask a person"} {
				if !strings.Contains(msg, want) {
					t.Errorf("%s(Agent=%q) error lacks %q: %s", name, spec, want, msg)
				}
			}
		}
	}

	// Positive control: a restricted token that grants PermAgentsManage may set
	// or change Agent on CreateIssue, UpdateIssue, and BulkUpdate.
	manager := &Actor{
		User:        e.admin.User,
		Agent:       "anthropic/claude-opus-5-5",
		Permissions: permissionSet([]Permission{PermIssuesCreate, PermIssuesEdit, PermIssuesRead, PermAgentsManage}),
	}
	managed, err := e.s.CreateIssue(e.ctx, manager, IssueInput{Project: p.Key, Title: "Delegated", Agent: "claude"})
	if err != nil || managed.Agent != "claude" {
		t.Fatalf("CreateIssue with agents.manage = %+v, %v", managed, err)
	}
	anySpec := "any"
	if updated, err := e.s.UpdateIssue(e.ctx, manager, managed.Key, IssuePatch{Agent: &anySpec}); err != nil || updated.Agent != "any" {
		t.Fatalf("UpdateIssue with agents.manage = %+v, %v", updated, err)
	}
	noneSpec := "none"
	if _, err := e.s.BulkUpdate(e.ctx, manager, []string{managed.Key}, IssuePatch{Agent: &noneSpec}, false); err != nil {
		t.Fatalf("BulkUpdate with agents.manage: %v", err)
	}
}

// WP-2190: a request_waiting watch started by a restricted token (or disabled
// user) must NOT escalate to unrestricted SystemActor on timeout.
func TestRequestWaitingWatchKeepsTokenPermissionsAndActor(t *testing.T) {
	ae := newAgentEnv(t)
	a := ae.addAuto(ae.p, "Late runner", Rule{
		Trigger: Trigger{Event: "request_waiting", Extra: map[string]any{"after": "15m"}},
		Actions: []Action{{Type: "run_command", Extra: map[string]any{"command": "echo {{.Trigger.Data.request}}", "dir": "/work"}}},
	})
	assistant := users.PermissionPresets[0].Permissions
	hermes := &Actor{User: ae.admin.User, Agent: "nous/hermes", Permissions: permissionSet(assistant), TokenID: 1}
	ae.s.automate(ae.ctx, hermes, &Event{
		Kind: EvRequestCreated, ProjectID: ae.p.ID,
		Data: map[string]any{"request": "R-hermes", "kind": RequestQuestion},
	})
	ae.setClock(ae.clockNow().Add(20 * time.Minute))
	ae.s.ExpireAutomationWaits(ae.ctx)
	ae.work()
	if w := ae.rpoll(ae.admin, ae.box); w.Job != nil {
		t.Fatalf("restricted token's request_waiting watch escalated to queue a runner job: %+v", w.Job)
	}
	runs, err := ae.s.ListAutomationRuns(ae.ctx, ae.admin, a.ID, 5, 0)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %+v %v", runs, err)
	}
	if r := ae.runStatus(runs[0]); r.Status != RunFailed || !strings.Contains(r.Error, "runners.run") {
		t.Fatalf("run = %s %q, want failed due to runners.run", r.Status, r.Error)
	}

	// A non-admin user disabled before the watch times out must not escalate to SystemActor.
	bob := ae.user("bob", false)
	if err := ae.s.SetMember(ae.ctx, ae.admin, ae.p.Key, "bob", "editor"); err != nil {
		t.Fatal(err)
	}
	ae.s.automate(ae.ctx, bob, &Event{
		Kind: EvRequestCreated, ProjectID: ae.p.ID,
		Data: map[string]any{"request": "R-bob", "kind": RequestQuestion},
	})
	disabled := true
	if _, err := ae.s.UpdateUser(ae.ctx, ae.admin, bob.User.ID, UserPatch{Disabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	ae.setClock(ae.clockNow().Add(20 * time.Minute))
	ae.s.ExpireAutomationWaits(ae.ctx)
	ae.work()
	if w := ae.rpoll(ae.admin, ae.box); w.Job != nil {
		t.Fatalf("disabled user's watch escalated to queue a runner job: %+v", w.Job)
	}

	// Unrestricted admin request still queues the runner job on timeout.
	ae.s.automate(ae.ctx, ae.admin, &Event{
		Kind: EvRequestCreated, ProjectID: ae.p.ID,
		Data: map[string]any{"request": "R-admin", "kind": RequestQuestion},
	})
	ae.setClock(ae.clockNow().Add(20 * time.Minute))
	ae.s.ExpireAutomationWaits(ae.ctx)
	ae.work()
	if w := ae.rpoll(ae.admin, ae.box); w.Job == nil {
		t.Fatal("admin's request_waiting watch should queue the runner job")
	}
}
