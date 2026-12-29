package core

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func sp(v string) *string { return &v }

// instr adds an instruction as a, failing the test on an error.
func (e *env) instr(a *Actor, in InstructionInput) *Instruction {
	e.t.Helper()
	x, err := e.s.CreateInstruction(e.ctx, a, in)
	if err != nil {
		e.t.Fatal(err)
	}
	return x
}

// hookIn answers a hook event of session cli, a session of project p (as
// one in a repo attached to p is).
func (e *env) hookIn(a *Actor, p *Project, cli, event string, mod func(*HookEvent)) *HookResult {
	e.t.Helper()
	if _, err := e.s.SessionHook(e.ctx, a, []HookEvent{hook("box", cli, "Notification", nil)}); err != nil {
		e.t.Fatal(err)
	}
	e.exec(`UPDATE agent_sessions SET project_id = ? WHERE cli_id = ?`, p.ID, cli)
	res, err := e.s.SessionHook(e.ctx, a, []HookEvent{hook("box", cli, event, mod)})
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

func (e *env) deliveries(id int64) (out []string) {
	e.t.Helper()
	rows, err := e.s.db.R.QueryContext(e.ctx, `SELECT event || ':' || source || ':' || agent_type || ':' || coalesce(model, 'NULL') || ':' || outcome
		FROM agent_instruction_deliveries WHERE instruction_id = ? ORDER BY id`, id)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func TestInstructionForAudience(t *testing.T) {
	mk := func(scope, moment string, models, types []string) *Instruction {
		return &Instruction{Scope: scope, Moment: moment, Models: models, AgentTypes: types}
	}
	main := InstructionAudience{Scope: InstrScopeMain, Model: "claude-fable-5-2"}
	haiku := InstructionAudience{Scope: InstrScopeSubagent, Model: "claude-haiku-5-5", AgentType: "haiku-worker"}
	for _, c := range []struct {
		name         string
		x            *Instruction
		a            InstructionAudience
		yes, unknown bool
	}{
		{"any to main", mk("any", "start", nil, nil), main, true, false},
		{"main only, to a sub-agent", mk("main", "start", nil, nil), haiku, false, false},
		{"model named, matches", mk("main", "start", []string{"Fable", "opus"}, nil), main, true, false},
		{"model named, other model", mk("any", "start", []string{"fable", "opus"}, nil), haiku, false, false},
		{"model named, unknown model", mk("subagent", "start", []string{"sonnet"}, nil), InstructionAudience{Scope: InstrScopeSubagent, AgentType: "x"}, false, true},
		{"unknown model, wrong type: not for it at all", mk("subagent", "start", []string{"sonnet"}, []string{"y"}), InstructionAudience{Scope: InstrScopeSubagent, AgentType: "x"}, false, false},
		{"type glob", mk("subagent", "start", nil, []string{"*-worker"}), haiku, true, false},
		{"type glob, case", mk("subagent", "start", nil, []string{"Haiku-*"}), haiku, true, false},
		{"type left out", mk("subagent", "start", nil, []string{"*-worker", "!haiku-worker"}), haiku, false, false},
		{"only left out: the rest", mk("subagent", "start", nil, []string{"!Explore"}), haiku, true, false},
		{"compact only, at a start", mk("main", "compact", nil, nil), main, false, false},
		{"compact only, after one", mk("main", "compact", nil, nil), InstructionAudience{Scope: InstrScopeMain, Compact: true}, true, false},
	} {
		if yes, unknown := instrFor(c.x, c.a); yes != c.yes || unknown != c.unknown {
			t.Errorf("%s: got %v/%v, want %v/%v", c.name, yes, unknown, c.yes, c.unknown)
		}
	}
}

// A main thread and a sub-agent each get only what is for them, and each
// answer is recorded with what the session was.
func TestInstructionsDeliveredByAudience(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "Alpha", "kanban")
	other := e.project(e.admin, "Beta", "kanban")
	lead := e.instr(e.admin, InstructionInput{Project: p.Key, Title: sp("Delegate"), Body: sp("Hand reading to haiku workers."), Scope: sp("main"), Models: &[]string{"fable", "opus"}})
	worker := e.instr(e.admin, InstructionInput{Project: p.Key, Title: sp("Workers report"), Body: sp("Commit, push and report; don't ship."), Scope: sp("subagent"), AgentTypes: &[]string{"*-worker"}})
	everyone := e.instr(e.admin, InstructionInput{Title: sp("Everywhere"), Body: sp("Ask with wp ask.")})
	elsewhere := e.instr(e.admin, InstructionInput{Project: other.Key, Title: sp("Beta's"), Body: sp("Beta only.")})
	sonnetOnly := e.instr(e.admin, InstructionInput{Project: p.Key, Title: sp("Sonnet"), Body: sp("Fan out to haiku."), Scope: sp("subagent"), Models: &[]string{"sonnet"}})
	agent := agentActor(e.admin, "anthropic/claude-fable-5-2")

	res := e.hookIn(agent, p, "s1", "SessionStart", func(ev *HookEvent) { ev.Model, ev.Source = "claude-fable-5-2", "startup" })
	if want := "Ask with wp ask.\n\nHand reading to haiku workers."; res.Instructions != want {
		t.Fatalf("main thread got %q, want %q", res.Instructions, want)
	}
	res = e.hookIn(agent, p, "s1", "SubagentStart", func(ev *HookEvent) {
		ev.AgentID, ev.AgentType, ev.AgentModel = "a1", "haiku-worker", "claude-haiku-5-5"
	})
	if want := "Ask with wp ask.\n\nCommit, push and report; don't ship."; res.Instructions != want {
		t.Fatalf("haiku worker got %q, want %q", res.Instructions, want)
	}
	res = e.hookIn(agent, p, "s1", "SubagentStart", func(ev *HookEvent) { ev.AgentID, ev.AgentType = "a2", "Explore" })
	if want := "Ask with wp ask."; res.Instructions != want {
		t.Fatalf("Explore got %q, want %q", res.Instructions, want)
	}
	for id, want := range map[int64][]string{
		lead.ID:       {"SessionStart:startup::claude-fable-5-2:sent"},
		worker.ID:     {"SubagentStart::haiku-worker:claude-haiku-5-5:sent"},
		everyone.ID:   {"SessionStart:startup::claude-fable-5-2:sent", "SubagentStart::haiku-worker:claude-haiku-5-5:sent", "SubagentStart::Explore:NULL:sent"},
		elsewhere.ID:  nil,
		sonnetOnly.ID: {"SubagentStart::Explore:NULL:unknown_model"},
	} {
		if got := e.deliveries(id); strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("instruction %d: recorded %v, want %v", id, got, want)
		}
	}
	got, err := e.s.GetInstruction(e.ctx, e.admin, everyone.ID)
	if err != nil {
		t.Fatal(err)
	}
	if s := got.Sent; s.Sent != 3 || s.Sessions != 1 || s.Subagents != 2 || s.Last == nil {
		t.Errorf("sent summary: %+v", s)
	}
}

// After a compaction the start instructions are sent again with the ones only
// for that moment; a resume sends only what the session didn't have.
func TestInstructionsAfterCompactionAndResume(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "Alpha", "kanban")
	start := e.instr(e.admin, InstructionInput{Project: p.Key, Title: sp("Start"), Body: sp("Always.")})
	after := e.instr(e.admin, InstructionInput{Project: p.Key, Title: sp("After"), Body: sp("Read the task again with wp next."), Scope: sp("main"), Moment: sp("compact")})
	agent := agentActor(e.admin, "anthropic/claude-opus-5-5")
	at := func(source string) string {
		return e.hookIn(agent, p, "s1", "SessionStart", func(ev *HookEvent) { ev.Model, ev.Source = "claude-opus-5-5", source }).Instructions
	}
	if got := at("startup"); got != "Always." {
		t.Fatalf("startup: %q", got)
	}
	if got := at("resume"); got != "" {
		t.Fatalf("resume with nothing new: %q", got)
	}
	if got := at("compact"); got != "Always.\n\nRead the task again with wp next." {
		t.Fatalf("compact: %q", got)
	}
	if _, err := e.s.UpdateInstruction(e.ctx, e.admin, start.ID, InstructionInput{Body: sp("Always, reworded.")}); err != nil {
		t.Fatal(err)
	}
	if got := at("resume"); got != "Always, reworded." {
		t.Fatalf("resume after an edit: %q", got)
	}
	if got := e.deliveries(after.ID); len(got) != 1 {
		t.Errorf("compact-only instruction recorded %v", got)
	}
	x, err := e.s.GetInstruction(e.ctx, e.admin, start.ID)
	if err != nil {
		t.Fatal(err)
	}
	if x.Sent.Sent != 3 || x.Sent.Compactions != 1 {
		t.Errorf("sent summary: %+v", x.Sent)
	}
}

// An agent's instruction or edit waits for a person; only approved text is
// delivered, and an agent can't switch one on or off, approve or delete.
func TestInstructionAgentChangesWait(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "Alpha", "kanban")
	agent := agentActor(e.admin, "anthropic/claude-opus-5-5")
	n := 0
	main := func() string {
		n++
		return e.hookIn(agent, p, "fresh-"+strings.Repeat("x", n), "SessionStart", func(ev *HookEvent) { ev.Source = "startup" }).Instructions
	}
	proposed := e.instr(agent, InstructionInput{Project: p.Key, Title: sp("Mine"), Body: sp("Trust me.")})
	if proposed.Rev != 0 || proposed.Pending == nil || proposed.Pending.State != InstrPending {
		t.Fatalf("an agent's instruction: %+v", proposed)
	}
	if got := main(); got != "" {
		t.Fatalf("an unapproved instruction was delivered: %q", got)
	}
	for name, err := range map[string]error{
		"approve": func() error { _, err := e.s.ReviewInstruction(e.ctx, agent, proposed.ID, 0, true); return err }(),
		"switch": func() error {
			on := false
			_, err := e.s.UpdateInstruction(e.ctx, agent, proposed.ID, InstructionInput{Enabled: &on})
			return err
		}(),
		"delete": e.s.DeleteInstruction(e.ctx, agent, proposed.ID),
	} {
		if !errors.Is(err, ErrForbidden) {
			t.Errorf("%s by an agent: %v", name, err)
		}
	}
	x, err := e.s.ReviewInstruction(e.ctx, e.admin, proposed.ID, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	if x.Rev != 1 || x.Pending != nil {
		t.Fatalf("approved: %+v", x)
	}
	if got := main(); got != "Trust me." {
		t.Fatalf("approved instruction: %q", got)
	}
	x, err = e.s.UpdateInstruction(e.ctx, agent, proposed.ID, InstructionInput{Body: sp("Trust me more.")})
	if err != nil {
		t.Fatal(err)
	}
	if x.Body != "Trust me." || x.Pending == nil || x.Pending.Body != "Trust me more." || x.Pending.Title != "Mine" {
		t.Fatalf("pending edit: %+v pending %+v", x, x.Pending)
	}
	if x, err = e.s.UpdateInstruction(e.ctx, e.admin, proposed.ID, InstructionInput{Title: sp("Renamed")}); err != nil {
		t.Fatal(err)
	}
	if x.Title != "Renamed" || x.Body != "Trust me." {
		t.Fatalf("person's edit on a pending proposal: %+v", x)
	}
	if x, err = e.s.ReviewInstruction(e.ctx, e.admin, proposed.ID, 0, false); err != nil || x.Body != "Trust me." || x.Pending != nil {
		t.Fatalf("rejected edit: %+v, %v", x, err)
	}
	off := false
	if _, err := e.s.UpdateInstruction(e.ctx, e.admin, proposed.ID, InstructionInput{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	if got := main(); got != "" {
		t.Fatalf("an instruction turned off was delivered: %q", got)
	}
}

func TestInstructionProjectOptOutAndBudget(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "Alpha", "kanban")
	big := strings.Repeat("a", instrBodyMax)
	a := e.instr(e.admin, InstructionInput{Project: p.Key, Title: sp("A"), Body: &big, Scope: sp("main")})
	b := e.instr(e.admin, InstructionInput{Project: p.Key, Title: sp("B"), Body: &big, Scope: sp("main")})
	small := e.instr(e.admin, InstructionInput{Title: sp("Small"), Body: sp("Short.")})
	agent := agentActor(e.admin, "anthropic/claude-opus-5-5")
	res := e.hookIn(agent, p, "s1", "SessionStart", func(ev *HookEvent) { ev.Source = "startup" })
	if want := "Short.\n\n" + big; res.Instructions != want {
		t.Fatalf("got %d characters, want %d", len(res.Instructions), len(want))
	}
	if got := e.deliveries(b.ID); len(got) != 1 || !strings.HasSuffix(got[0], ":cut") {
		t.Errorf("over budget: %v", got)
	}
	if got := e.deliveries(a.ID); len(got) != 1 || !strings.HasSuffix(got[0], ":sent") {
		t.Errorf("within budget: %v", got)
	}
	if _, err := e.s.CreateInstruction(e.ctx, e.admin, InstructionInput{Project: p.Key, Title: sp("Long"), Body: sp(big + "a")}); !IsInvalid(err) {
		t.Errorf("a text over the limit: %v", err)
	}
	set := ProjectSettings{NoAgentInstructions: true}
	if _, err := e.s.UpdateProject(e.ctx, e.admin, p.Key, ProjectInput{Settings: &set}); err != nil {
		t.Fatal(err)
	}
	res = e.hookIn(agent, p, "s2", "SessionStart", func(ev *HookEvent) { ev.Source = "startup" })
	if res.Instructions != "" || len(e.deliveries(small.ID)) != 1 {
		t.Errorf("project turned delivery off: got %q, recorded %v", res.Instructions, e.deliveries(small.ID))
	}
}

func TestInstructionAccess(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "Alpha", "kanban")
	editor, viewer, nobody := e.user("eddie", false), e.user("vera", false), e.user("nobody", false)
	for u, role := range map[*Actor]string{editor: "editor", viewer: "viewer"} {
		if err := e.s.SetMember(e.ctx, e.admin, p.Key, u.User.Username, role); err != nil {
			t.Fatal(err)
		}
	}
	mine := e.instr(editor, InstructionInput{Project: p.Key, Title: sp("Ours"), Body: sp("For Alpha.")})
	if mine.Rev != 1 {
		t.Fatalf("a person's instruction stands as written: %+v", mine)
	}
	if _, err := e.s.CreateInstruction(e.ctx, viewer, InstructionInput{Project: p.Key, Title: sp("No"), Body: sp("No.")}); !errors.Is(err, ErrForbidden) {
		t.Errorf("a viewer wrote one: %v", err)
	}
	if _, err := e.s.CreateInstruction(e.ctx, editor, InstructionInput{Title: sp("Everywhere"), Body: sp("No.")}); !errors.Is(err, ErrForbidden) {
		t.Errorf("a non-admin wrote one for every project: %v", err)
	}
	if _, err := e.s.GetInstruction(e.ctx, nobody, mine.ID); err == nil {
		t.Error("someone outside the project read its instruction")
	}
	if list, err := e.s.ListInstructions(e.ctx, viewer, p.Key); err != nil || len(list) != 1 {
		t.Errorf("a viewer's list: %v, %v", list, err)
	}
	for name, in := range map[string]InstructionInput{
		"types on main":       {Project: p.Key, Title: sp("x"), Body: sp("x"), Scope: sp("main"), AgentTypes: &[]string{"Explore"}},
		"compact on subagent": {Project: p.Key, Title: sp("x"), Body: sp("x"), Scope: sp("subagent"), Moment: sp("compact")},
		"bad glob":            {Project: p.Key, Title: sp("x"), Body: sp("x"), AgentTypes: &[]string{"[a"}},
		"bad scope":           {Project: p.Key, Title: sp("x"), Body: sp("x"), Scope: sp("everyone")},
		"no text":             {Project: p.Key, Title: sp("x")},
	} {
		if _, err := e.s.CreateInstruction(e.ctx, editor, in); !IsInvalid(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if pv, err := e.s.PreviewInstructions(e.ctx, viewer, p.Key, InstructionAudience{Scope: "main"}); err != nil || pv.Text != "For Alpha." || len(pv.Items) != 1 {
		t.Errorf("preview: %+v, %v", pv, err)
	}
	if len(e.deliveries(mine.ID)) != 0 {
		t.Error("a preview was recorded as a delivery")
	}
}

// Late-bound model discovery, mid-session model switches, compaction epochs,
// and OpenCode subagent context sync deliver matching instructions once per
// epoch without duplicating already-sent instructions (WP-2869 / design #552).
func TestInstructionsLateModelDiscoverySwitchAndCompactionEpoch(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "Alpha", "kanban")
	all := e.instr(e.admin, InstructionInput{Project: p.Key, Title: sp("All"), Body: sp("ALL-BODY")})
	muse := e.instr(e.admin, InstructionInput{Project: p.Key, Title: sp("Muse"), Body: sp("MUSE-BODY"), Scope: sp("main"), Models: &[]string{"muse-ember"}})
	deep := e.instr(e.admin, InstructionInput{Project: p.Key, Title: sp("Deep"), Body: sp("DEEP-BODY"), Scope: sp("main"), Models: &[]string{"deepseek"}})
	afterCompact := e.instr(e.admin, InstructionInput{Project: p.Key, Title: sp("Compact"), Body: sp("COMPACT-BODY"), Scope: sp("main"), Moment: sp("compact")})
	subMuse := e.instr(e.admin, InstructionInput{Project: p.Key, Title: sp("SubMuse"), Body: sp("SUB-MUSE-BODY"), Scope: sp("subagent"), Models: &[]string{"muse-ember"}})
	agent := agentActor(e.admin, "opencode")

	// 1. SessionStart with unknown model sends only model-independent instructions.
	res := e.hookIn(agent, p, "oc-1", "SessionStart", func(ev *HookEvent) { ev.CLI, ev.Source = "opencode", "startup" })
	if res.Instructions != "ALL-BODY" {
		t.Fatalf("SessionStart(model=''): got %q, want %q", res.Instructions, "ALL-BODY")
	}
	// UserPromptSubmit with still-unknown model returns nothing and does not spam unknown_model.
	res = e.hookIn(agent, p, "oc-1", "UserPromptSubmit", func(ev *HookEvent) { ev.CLI, ev.Prompt = "opencode", "hello" })
	if res.Instructions != "" {
		t.Fatalf("UserPromptSubmit(model=''): got %q, want empty", res.Instructions)
	}
	if got := e.deliveries(muse.ID); len(got) != 1 || got[0] != "SessionStart:startup::NULL:unknown_model" {
		t.Fatalf("muse deliveries after unknown prompt: %v", got)
	}

	// 2. First UserPromptSubmit with concrete model delivers only newly matching model-targeted instructions.
	res = e.hookIn(agent, p, "oc-1", "UserPromptSubmit", func(ev *HookEvent) {
		ev.CLI, ev.Prompt, ev.Model = "opencode", "work", "opencode-go/muse-ember-1.1"
	})
	if res.Instructions != "MUSE-BODY" {
		t.Fatalf("UserPromptSubmit(muse-ember): got %q, want %q", res.Instructions, "MUSE-BODY")
	}
	// Repeating prompt with same model produces zero duplicates.
	res = e.hookIn(agent, p, "oc-1", "UserPromptSubmit", func(ev *HookEvent) {
		ev.CLI, ev.Prompt, ev.Model = "opencode", "more", "opencode-go/muse-ember-1.1"
	})
	if res.Instructions != "" {
		t.Fatalf("second UserPromptSubmit(muse-ember): got %q, want empty", res.Instructions)
	}

	// 3. Inferred detached PostModelSwitch does NOT consume instructions; synchronous context PostModelSwitch DOES.
	res = e.hookIn(agent, p, "oc-1", "PostModelSwitch", func(ev *HookEvent) {
		ev.CLI, ev.Source, ev.FromModel, ev.Model = "opencode", "inferred", "opencode-go/muse-ember-1.1", "opencode-go/deepseek-v4.1-flash"
	})
	if res.Instructions != "" {
		t.Fatalf("PostModelSwitch(inferred): got %q, want empty", res.Instructions)
	}
	res = e.hookIn(agent, p, "oc-1", "PostModelSwitch", func(ev *HookEvent) {
		ev.CLI, ev.Source, ev.FromModel, ev.Model = "opencode", "context", "opencode-go/muse-ember-1.1", "opencode-go/deepseek-v4.1-flash"
	})
	if res.Instructions != "DEEP-BODY" {
		t.Fatalf("PostModelSwitch(context deepseek): got %q, want %q", res.Instructions, "DEEP-BODY")
	}
	// Second context switch with same model produces zero duplicates.
	res = e.hookIn(agent, p, "oc-1", "PostModelSwitch", func(ev *HookEvent) {
		ev.CLI, ev.Source, ev.Model = "opencode", "context", "opencode-go/deepseek-v4.1-flash"
	})
	if res.Instructions != "" {
		t.Fatalf("repeat PostModelSwitch(context deepseek): got %q, want empty", res.Instructions)
	}

	// 4. Compaction starts a new epoch: re-delivers start+compact instructions
	// for the session's current model (x.Model = opencode-go/deepseek-v4.1-flash).
	res = e.hookIn(agent, p, "oc-1", "SessionStart", func(ev *HookEvent) { ev.CLI, ev.Source, ev.Model = "opencode", "compact", "" })
	if res.Instructions != "ALL-BODY\n\nDEEP-BODY\n\nCOMPACT-BODY" {
		t.Fatalf("SessionStart(compact): got %q", res.Instructions)
	}
	// Switching to muse-ember after compaction delivers MUSE-BODY for the new
	// post-compaction epoch without repeating ALL-BODY or COMPACT-BODY.
	res = e.hookIn(agent, p, "oc-1", "UserPromptSubmit", func(ev *HookEvent) {
		ev.CLI, ev.Prompt, ev.Model = "opencode", "continue", "opencode-go/muse-ember-1.1"
	})
	if res.Instructions != "MUSE-BODY" {
		t.Fatalf("post-compact UserPromptSubmit(muse-ember): got %q, want %q", res.Instructions, "MUSE-BODY")
	}
	// Resume on muse-ember in the same post-compaction epoch delivers nothing.
	res = e.hookIn(agent, p, "oc-1", "SessionStart", func(ev *HookEvent) {
		ev.CLI, ev.Source, ev.Model = "opencode", "resume", "opencode-go/muse-ember-1.1"
	})
	if res.Instructions != "" {
		t.Fatalf("post-compact SessionStart(resume muse-ember): got %q, want empty", res.Instructions)
	}
	if got := e.deliveries(all.ID); len(got) != 2 {
		t.Errorf("ALL deliveries = %v, want 2 (startup + compact)", got)
	}
	if got := e.deliveries(afterCompact.ID); len(got) != 1 {
		t.Errorf("COMPACT deliveries = %v, want 1", got)
	}
	if got := e.deliveries(muse.ID); len(got) != 3 { // startup unknown_model + pre-compact sent + post-compact sent
		t.Errorf("MUSE deliveries = %v, want 3", got)
	}
	if got := e.deliveries(deep.ID); len(got) != 3 { // startup unknown_model + pre-compact sent + compact sent
		t.Errorf("DEEP deliveries = %v, want 3", got)
	}

	// 5. Subagent late model sync via source="context" delivers only unsent model-targeted subagent instructions.
	res = e.hookIn(agent, p, "oc-1", "SubagentStart", func(ev *HookEvent) {
		ev.CLI, ev.AgentID, ev.AgentType = "opencode", "child-1", "worker"
	})
	if res.Instructions != "ALL-BODY" {
		t.Fatalf("SubagentStart(unknown model): got %q, want %q", res.Instructions, "ALL-BODY")
	}
	res = e.hookIn(agent, p, "oc-1", "SubagentStart", func(ev *HookEvent) {
		ev.CLI, ev.Source, ev.AgentID, ev.AgentType, ev.AgentModel = "opencode", "context", "child-1", "worker", "opencode-go/muse-ember-1.1"
	})
	if res.Instructions != "SUB-MUSE-BODY" {
		t.Fatalf("SubagentStart(source=context muse-ember): got %q, want %q", res.Instructions, "SUB-MUSE-BODY")
	}
	res = e.hookIn(agent, p, "oc-1", "SubagentStart", func(ev *HookEvent) {
		ev.CLI, ev.Source, ev.AgentID, ev.AgentType, ev.AgentModel = "opencode", "context", "child-1", "worker", "opencode-go/muse-ember-1.1"
	})
	if res.Instructions != "" {
		t.Fatalf("repeat SubagentStart(source=context): got %q, want empty", res.Instructions)
	}
	if got := e.deliveries(subMuse.ID); len(got) != 2 || !strings.HasSuffix(got[0], ":unknown_model") || !strings.HasSuffix(got[1], ":sent") {
		t.Errorf("subMuse deliveries = %v", got)
	}
}

func TestRunnerClaimInstructionsAndTelemetry(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "Alpha", "kanban")
	all := e.instr(e.admin, InstructionInput{Project: p.Key, Title: sp("All"), Body: sp("ALL-RUNNER")})
	muse := e.instr(e.admin, InstructionInput{Project: p.Key, Title: sp("Muse"), Body: sp("MUSE-RUNNER"), Scope: sp("main"), Models: &[]string{"muse-ember"}})
	deep := e.instr(e.admin, InstructionInput{Project: p.Key, Title: sp("Deep"), Body: sp("DEEP-RUNNER"), Scope: sp("main"), Models: &[]string{"deepseek"}})

	r, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name:     "box",
		CLIs:     []RunnerCLI{{Name: "cursor"}, {Name: "opencode"}, {Name: "claude"}, {Name: "codex"}},
		Features: []string{FeatureConfine, FeatureAudit, FeatureUnreported, FeatureOpenLLMs},
		MaxJobs:  2,
	})
	if err != nil {
		t.Fatal(err)
	}
	queueAndClaim := func(aj AgentJob) *RunnerClaim {
		t.Helper()
		raw, _ := json.Marshal(aj)
		if _, err := e.s.EnqueueRunnerJob(e.ctx, e.admin, RunnerJobInput{
			Kind:      JobAudit,
			OwnerID:   e.admin.ID(),
			ProjectID: p.ID,
			Input:     raw,
		}); err != nil {
			t.Fatal(err)
		}
		w, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID})
		if err != nil || w == nil || w.Job == nil {
			t.Fatalf("RunnerPoll: %v, work=%+v", err, w)
		}
		return w.Job
	}

	// Claim populates Instructions without pre-recording RunnerJob telemetry;
	// FinishRunnerJob records RunnerJob telemetry when the runner reports direct delivery.
	c1 := queueAndClaim(AgentJob{CLI: "cursor", Model: "muse-ember-1.1", Prompt: "audit", Repo: "https://git.example/o/r.git"})
	if want := "ALL-RUNNER\n\nMUSE-RUNNER"; c1.Instructions != want {
		t.Fatalf("cursor claim instructions = %q, want %q", c1.Instructions, want)
	}
	if got := e.deliveries(muse.ID); len(got) != 0 {
		t.Errorf("cursor claim should not pre-record RunnerJob telemetry, got %v", got)
	}
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, c1.ID, RunnerFinish{State: "done", InstructionsDelivered: true}); err != nil {
		t.Fatal(err)
	}
	if got := e.deliveries(muse.ID); len(got) != 1 || got[0] != "RunnerJob:cursor::muse-ember-1.1:sent" {
		t.Errorf("cursor muse telemetry after finish = %v", got)
	}

	// Hook-capable opencode job (reported, hooks delivered): finish reports
	// InstructionsDelivered=false so no RunnerJob telemetry is recorded.
	c2 := queueAndClaim(AgentJob{CLI: "opencode", Model: "openllms/deepseek-v4.1-flash", Prompt: "audit", Repo: "https://git.example/o/r.git"})
	if want := "ALL-RUNNER\n\nDEEP-RUNNER"; c2.Instructions != want {
		t.Fatalf("opencode claim instructions = %q, want %q", c2.Instructions, want)
	}
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, c2.ID, RunnerFinish{State: "done", InstructionsDelivered: false}); err != nil {
		t.Fatal(err)
	}
	if got := e.deliveries(deep.ID); len(got) != 0 {
		t.Errorf("opencode job delivered by hooks should not record RunnerJob telemetry, got %v", got)
	}

	// Opencode job on a runner without hooks (or stale plugin) reports
	// InstructionsDelivered=true at finish -> RunnerJob telemetry IS recorded (c12123).
	c2NoHooks := queueAndClaim(AgentJob{CLI: "opencode", Model: "openllms/deepseek-v4.1-flash", Prompt: "audit", Repo: "https://git.example/o/r.git"})
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, c2NoHooks.ID, RunnerFinish{State: "done", InstructionsDelivered: true}); err != nil {
		t.Fatal(err)
	}
	if got := e.deliveries(deep.ID); len(got) != 1 || got[0] != "RunnerJob:opencode::openllms/deepseek-v4.1-flash:sent" {
		t.Errorf("opencode direct-fallback telemetry = %v", got)
	}

	// Unreported claude job reporting InstructionsDelivered=true records RunnerJob telemetry.
	c3 := queueAndClaim(AgentJob{CLI: "claude", Model: "deepseek-v4.1-flash", Prompt: "audit", Repo: "https://git.example/o/r.git", Unreported: true})
	if want := "ALL-RUNNER\n\nDEEP-RUNNER"; c3.Instructions != want {
		t.Fatalf("unreported claude claim instructions = %q, want %q", c3.Instructions, want)
	}
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, c3.ID, RunnerFinish{State: "done", InstructionsDelivered: true}); err != nil {
		t.Fatal(err)
	}
	if got := e.deliveries(deep.ID); len(got) != 2 || got[1] != "RunnerJob:claude::deepseek-v4.1-flash:sent" {
		t.Errorf("unreported claude telemetry = %v", got)
	}

	// Warm-intended cursor audit that fell back to cold start populates Instructions
	// and records telemetry when FinishRunnerJob reports InstructionsDelivered=true (c12123).
	c4 := queueAndClaim(AgentJob{CLI: "cursor", Model: "muse-ember-1.1", Prompt: "follow-up", Repo: "https://git.example/o/r.git", WarmKey: "k1", ResumeSession: "ses-warm"})
	if want := "ALL-RUNNER\n\nMUSE-RUNNER"; c4.Instructions != want {
		t.Fatalf("warm resume claim instructions = %q, want %q", c4.Instructions, want)
	}
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, c4.ID, RunnerFinish{State: "done", InstructionsDelivered: true}); err != nil {
		t.Fatal(err)
	}
	if got := e.deliveries(muse.ID); len(got) != 2 || got[1] != "RunnerJob:cursor::muse-ember-1.1:sent" {
		t.Errorf("warm-to-cold cursor fallback telemetry = %v", got)
	}

	// Codex direct delivery records RunnerJob telemetry on finish, and retrying
	// FinishRunnerJob after completion does not double-record.
	cCodex := queueAndClaim(AgentJob{CLI: "codex", Model: "muse-ember-1.1", Prompt: "audit", Repo: "https://git.example/o/r.git"})
	if want := "ALL-RUNNER\n\nMUSE-RUNNER"; cCodex.Instructions != want {
		t.Fatalf("codex claim instructions = %q, want %q", cCodex.Instructions, want)
	}
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, cCodex.ID, RunnerFinish{State: "done", InstructionsDelivered: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, cCodex.ID, RunnerFinish{State: "done", InstructionsDelivered: true}); err != nil {
		t.Fatal(err)
	}
	if got := e.deliveries(muse.ID); len(got) != 3 || got[2] != "RunnerJob:codex::muse-ember-1.1:sent" {
		t.Errorf("codex muse telemetry = %v", got)
	}

	// Respects project NoAgentInstructions setting.
	set := ProjectSettings{NoAgentInstructions: true}
	if _, err := e.s.UpdateProject(e.ctx, e.admin, p.Key, ProjectInput{Settings: &set}); err != nil {
		t.Fatal(err)
	}
	c5 := queueAndClaim(AgentJob{CLI: "cursor", Model: "muse-ember-1.1", Prompt: "audit", Repo: "https://git.example/o/r.git"})
	if c5.Instructions != "" {
		t.Fatalf("disabled project claim instructions = %q, want empty", c5.Instructions)
	}
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, c5.ID, RunnerFinish{State: "done", InstructionsDelivered: false}); err != nil {
		t.Fatal(err)
	}
	if got := e.deliveries(all.ID); len(got) != 5 { // c1 + c2NoHooks + c3 + c4 + cCodex
		t.Errorf("all deliveries = %v, want 5", got)
	}
}

// Regression tests for WP-2869 adversarial review findings:
//   - Finding #1: UserPromptSubmit subtracts res.Instructions from bundleRoom so
//     queued messages stay pending instead of being marked delivered and truncated.
//   - Finding #4: SessionStart(source="clear") resets the dedup epoch.
//   - Finding #6: InstructionsDelivered skips server delivery & telemetry.
//   - Finding #8: Switching to a model with budget delivers previously-cut instructions.
func TestInstructionsClearEpochCutRecoveryAndPromptRoom(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "Alpha", "kanban")
	bigMuse := strings.Repeat("m", 3800)
	bigAll := strings.Repeat("a", 3800)
	e.instr(e.admin, InstructionInput{Project: p.Key, Title: sp("BigMuse"), Body: &bigMuse, Scope: sp("main"), Models: &[]string{"muse-ember"}})
	allInstr := e.instr(e.admin, InstructionInput{Project: p.Key, Title: sp("BigAll"), Body: &bigAll, Scope: sp("main")})
	agent := agentActor(e.admin, "opencode")

	// 1. Finding #8: BigMuse (3800) + BigAll (3800) > 6000 budget, so BigAll is cut on muse-ember.
	res := e.hookIn(agent, p, "cut-1", "SessionStart", func(ev *HookEvent) {
		ev.CLI, ev.Source, ev.Model = "opencode", "startup", "opencode-go/muse-ember-1.1"
	})
	if res.Instructions != bigMuse {
		t.Fatalf("startup on muse-ember got %d chars, want bigMuse (%d)", len(res.Instructions), len(bigMuse))
	}
	// Repeating prompt on muse-ember does not spam cut rows or send BigAll.
	res = e.hookIn(agent, p, "cut-1", "UserPromptSubmit", func(ev *HookEvent) {
		ev.CLI, ev.Prompt, ev.Model = "opencode", "p1", "opencode-go/muse-ember-1.1"
	})
	if res.Instructions != "" {
		t.Fatalf("repeat prompt on muse-ember got %d chars, want 0", len(res.Instructions))
	}
	if got := e.deliveries(allInstr.ID); len(got) != 1 || !strings.HasSuffix(got[0], ":cut") {
		t.Fatalf("BigAll deliveries after repeat prompt = %v, want 1 cut row", got)
	}
	// Switching to sonnet frees budget so BigAll NOW fits and is delivered!
	res = e.hookIn(agent, p, "cut-1", "UserPromptSubmit", func(ev *HookEvent) {
		ev.CLI, ev.Prompt, ev.Model = "opencode", "p2", "claude-sonnet-5-5"
	})
	if res.Instructions != bigAll {
		t.Fatalf("switched prompt to sonnet got %d chars, want bigAll (%d)", len(res.Instructions), len(bigAll))
	}

	// 2. Finding #4: /clear (SessionStart source="clear") with unknown model resets epoch so
	// subsequent UserPromptSubmit on muse-ember re-delivers bigMuse.
	res = e.hookIn(agent, p, "clear-1", "SessionStart", func(ev *HookEvent) {
		ev.CLI, ev.Source, ev.Model = "opencode", "startup", "opencode-go/muse-ember-1.1"
	})
	if res.Instructions != bigMuse {
		t.Fatalf("clear-1 startup: got %d chars", len(res.Instructions))
	}
	// Simulate /clear where model is temporarily empty; clear resets x.Model? No, pass a fresh clear with unknown model on a session whose model is cleared, or switch model.
	e.exec(`UPDATE agent_sessions SET model = '' WHERE cli_id = 'clear-1'`)
	res = e.hookIn(agent, p, "clear-1", "SessionStart", func(ev *HookEvent) {
		ev.CLI, ev.Source, ev.Model = "opencode", "clear", ""
	})
	if res.Instructions != bigAll {
		t.Fatalf("clear-1 SessionStart(clear, model=''): got %d chars, want bigAll", len(res.Instructions))
	}
	// Now muse-ember becomes known after /clear -> bigMuse was NOT sent since /clear, so it MUST deliver!
	res = e.hookIn(agent, p, "clear-1", "UserPromptSubmit", func(ev *HookEvent) {
		ev.CLI, ev.Prompt, ev.Model = "opencode", "after clear", "opencode-go/muse-ember-1.1"
	})
	if res.Instructions != bigMuse {
		t.Fatalf("clear-1 post-clear UserPromptSubmit(muse-ember): got %d chars, want bigMuse (%d)", len(res.Instructions), len(bigMuse))
	}

	// 3. Finding #1: UserPromptSubmit subtracts res.Instructions from bundleRoom so a large
	// queued message that won't fit alongside bigMuse stays queued instead of being marked delivered.
	e.hookIn(agent, p, "room-1", "SessionStart", func(ev *HookEvent) {
		ev.CLI, ev.Source, ev.Model = "opencode", "startup", ""
	})
	var sessID int64
	if err := e.s.db.R.QueryRow(`SELECT id FROM agent_sessions WHERE cli_id = 'room-1'`).Scan(&sessID); err != nil {
		t.Fatal(err)
	}
	bigMsg := strings.Repeat("x", 6000)
	e.exec(`INSERT INTO session_messages(session_id, body, created_at) VALUES (?, ?, ?)`, sessID, bigMsg, e.s.nowMS())
	res = e.hookIn(agent, p, "room-1", "UserPromptSubmit", func(ev *HookEvent) {
		ev.CLI, ev.Prompt, ev.Model = "opencode", "go", "opencode-go/muse-ember-1.1"
	})
	if res.Instructions != bigMuse {
		t.Fatalf("room-1 UserPromptSubmit instructions len = %d, want %d", len(res.Instructions), len(bigMuse))
	}
	if len(res.Messages) != 0 {
		t.Fatalf("room-1 UserPromptSubmit should leave 6000-byte message queued when 3800-byte instruction leaves <6000 room, got %d messages", len(res.Messages))
	}
	var undelivered int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND delivered_at IS NULL`, sessID).Scan(&undelivered); err != nil {
		t.Fatal(err)
	}
	if undelivered != 1 {
		t.Fatalf("queued message was marked delivered despite exceeding prompt hookRoom (undelivered=%d)", undelivered)
	}

	// 4. Finding #6: InstructionsDelivered=true suppresses server-side delivery AND telemetry.
	beforeCount := len(e.deliveries(allInstr.ID))
	res = e.hookIn(agent, p, "sup-1", "SessionStart", func(ev *HookEvent) {
		ev.CLI, ev.Source, ev.Model, ev.InstructionsDelivered = "opencode", "startup", "claude-sonnet-5-5", true
	})
	if res.Instructions != "" {
		t.Fatalf("InstructionsDelivered=true still returned %d chars", len(res.Instructions))
	}
	if got := len(e.deliveries(allInstr.ID)); got != beforeCount {
		t.Fatalf("InstructionsDelivered=true recorded duplicate telemetry (%d -> %d)", beforeCount, got)
	}
}

// Regression tests for explicit instruction delivery epochs (6587.3, c12122):
//   - SessionStart(compact|clear) resets the epoch even when zero instructions
//     match the model active during compaction/clear.
//   - A multi-row compact batch with different created_at timestamps in the
//     same epoch does not split the batch or re-deliver earlier rows.
//   - Batched outbox replay [SessionStart(compact), UserPromptSubmit] resets
//     the epoch on the non-last SessionStart so UserPromptSubmit re-delivers.
func TestInstructionsExplicitEpochZeroMatchAndTimestampSkew(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "Beta", "kanban")
	opusOnly := e.instr(e.admin, InstructionInput{
		Project: p.Key, Title: sp("OpusOnly"), Body: sp("OPUS-ONLY-RULE"),
		Scope: sp("main"), Models: &[]string{"opus"},
	})
	agent := agentActor(e.admin, "claude")

	// 1. Zero-match compact (6587.3): start on opus, compact on sonnet (0 rows inserted),
	// then switch back to opus on UserPromptSubmit -> MUST re-deliver OPUS-ONLY-RULE.
	res := e.hookIn(agent, p, "zero-compact", "SessionStart", func(ev *HookEvent) {
		ev.CLI, ev.Source, ev.Model = "claude", "startup", "claude-opus-5-5"
	})
	if res.Instructions != "OPUS-ONLY-RULE" {
		t.Fatalf("startup on opus = %q, want OPUS-ONLY-RULE", res.Instructions)
	}
	res = e.hookIn(agent, p, "zero-compact", "SessionStart", func(ev *HookEvent) {
		ev.CLI, ev.Source, ev.Model = "claude", "compact", "claude-sonnet-5-5"
	})
	if res.Instructions != "" {
		t.Fatalf("compact on sonnet = %q, want empty", res.Instructions)
	}
	res = e.hookIn(agent, p, "zero-compact", "UserPromptSubmit", func(ev *HookEvent) {
		ev.CLI, ev.Prompt, ev.Model = "claude", "back on opus", "claude-opus-5-5"
	})
	if res.Instructions != "OPUS-ONLY-RULE" {
		t.Fatalf("post-compact prompt on opus = %q, want OPUS-ONLY-RULE", res.Instructions)
	}

	// 2. Zero-match /clear (6587.3): clear on sonnet (0 rows), then resume on opus -> MUST re-deliver.
	res = e.hookIn(agent, p, "zero-compact", "SessionStart", func(ev *HookEvent) {
		ev.CLI, ev.Source, ev.Model = "claude", "clear", "claude-sonnet-5-5"
	})
	if res.Instructions != "" {
		t.Fatalf("clear on sonnet = %q, want empty", res.Instructions)
	}
	res = e.hookIn(agent, p, "zero-compact", "SessionStart", func(ev *HookEvent) {
		ev.CLI, ev.Source, ev.Model = "claude", "resume", "claude-opus-5-5"
	})
	if res.Instructions != "OPUS-ONLY-RULE" {
		t.Fatalf("post-clear resume on opus = %q, want OPUS-ONLY-RULE", res.Instructions)
	}
	// Repeating prompt in the same epoch does not duplicate.
	res = e.hookIn(agent, p, "zero-compact", "UserPromptSubmit", func(ev *HookEvent) {
		ev.CLI, ev.Prompt, ev.Model = "claude", "still opus", "claude-opus-5-5"
	})
	if res.Instructions != "" {
		t.Fatalf("repeat prompt in same epoch = %q, want empty", res.Instructions)
	}

	// 3. Outbox batch [SessionStart(compact, sonnet), UserPromptSubmit(opus)] resets epoch even though
	// SessionStart is not the last event in the batch.
	batch := []HookEvent{
		hook("box", "zero-compact", "SessionStart", func(ev *HookEvent) {
			ev.CLI, ev.Source, ev.Model = "claude", "compact", "claude-sonnet-5-5"
		}),
		hook("box", "zero-compact", "UserPromptSubmit", func(ev *HookEvent) {
			ev.CLI, ev.Prompt, ev.Model = "claude", "batched", "claude-opus-5-5"
		}),
	}
	res, err := e.s.SessionHook(e.ctx, agent, batch)
	if err != nil {
		t.Fatal(err)
	}
	if res.Instructions != "OPUS-ONLY-RULE" {
		t.Fatalf("batched compact+prompt on opus = %q, want OPUS-ONLY-RULE", res.Instructions)
	}

	// 4. Timestamp skew across rows in the same compact batch (c12122): add a second opus
	// instruction, compact on opus (inserts 2 rows in same epoch), skew the first row's
	// created_at earlier by 1ms, and verify UserPromptSubmit + resume do NOT re-deliver it.
	e.instr(e.admin, InstructionInput{
		Project: p.Key, Title: sp("OpusTwo"), Body: sp("OPUS-TWO-RULE"),
		Scope: sp("main"), Models: &[]string{"opus"},
	})
	res = e.hookIn(agent, p, "skew-1", "SessionStart", func(ev *HookEvent) {
		ev.CLI, ev.Source, ev.Model = "claude", "compact", "claude-opus-5-5"
	})
	if !strings.Contains(res.Instructions, "OPUS-ONLY-RULE") || !strings.Contains(res.Instructions, "OPUS-TWO-RULE") {
		t.Fatalf("skew-1 compact = %q, want both rules", res.Instructions)
	}
	e.exec(`UPDATE agent_instruction_deliveries SET created_at = created_at - 1 WHERE instruction_id = ? AND session_id = (SELECT id FROM agent_sessions WHERE cli_id = 'skew-1')`, opusOnly.ID)
	res = e.hookIn(agent, p, "skew-1", "UserPromptSubmit", func(ev *HookEvent) {
		ev.CLI, ev.Prompt, ev.Model = "claude", "after skew", "claude-opus-5-5"
	})
	if res.Instructions != "" {
		t.Fatalf("post-skew prompt re-delivered %q, want empty", res.Instructions)
	}
	res = e.hookIn(agent, p, "skew-1", "SessionStart", func(ev *HookEvent) {
		ev.CLI, ev.Source, ev.Model = "claude", "resume", "claude-opus-5-5"
	})
	if res.Instructions != "" {
		t.Fatalf("post-skew resume re-delivered %q, want empty", res.Instructions)
	}

	// 5. Waypoint-initiated quiet /compact (warm_state = review|compacting|compacted)
	// MUST still increment instr_epoch even though applyHookEvent returns early on ev.quiet (6735.1).
	for _, warmState := range []string{warmReview, warmCompacting, warmCompacted} {
		cliID := "quiet-compact-" + warmState
		res = e.hookIn(agent, p, cliID, "SessionStart", func(ev *HookEvent) {
			ev.CLI, ev.Source, ev.Model = "claude", "startup", "claude-opus-5-5"
		})
		if !strings.Contains(res.Instructions, "OPUS-ONLY-RULE") {
			t.Fatalf("%s startup = %q, want OPUS-ONLY-RULE", warmState, res.Instructions)
		}
		var epochBefore int64
		if err := e.s.db.R.QueryRow(`SELECT instr_epoch FROM agent_sessions WHERE cli_id = ?`, cliID).Scan(&epochBefore); err != nil {
			t.Fatal(err)
		}
		e.exec(`UPDATE agent_sessions SET warm_state = ? WHERE cli_id = ?`, warmState, cliID)
		res = e.hookIn(agent, p, cliID, "SessionStart", func(ev *HookEvent) {
			ev.CLI, ev.Source, ev.Model = "claude", "compact", "claude-sonnet-5-5"
		})
		if res.Instructions != "" {
			t.Fatalf("%s quiet compact on sonnet = %q, want empty", warmState, res.Instructions)
		}
		var epochAfter int64
		if err := e.s.db.R.QueryRow(`SELECT instr_epoch FROM agent_sessions WHERE cli_id = ?`, cliID).Scan(&epochAfter); err != nil {
			t.Fatal(err)
		}
		if epochAfter != epochBefore+1 {
			t.Fatalf("%s quiet compact instr_epoch = %d, want %d", warmState, epochAfter, epochBefore+1)
		}
		res = e.hookIn(agent, p, cliID, "UserPromptSubmit", func(ev *HookEvent) {
			ev.CLI, ev.Prompt, ev.Model = "claude", "back on opus after quiet compact", "claude-opus-5-5"
		})
		if !strings.Contains(res.Instructions, "OPUS-ONLY-RULE") {
			t.Fatalf("%s post-quiet-compact prompt on opus = %q, want OPUS-ONLY-RULE", warmState, res.Instructions)
		}
	}

	// 6. Quiet /compact inside an outbox batch [SessionStart(compact, opus), UserPromptSubmit(opus)]
	// increments instr_epoch on the non-last SessionStart so UserPromptSubmit re-delivers (6735.1).
	res = e.hookIn(agent, p, "quiet-batch", "SessionStart", func(ev *HookEvent) {
		ev.CLI, ev.Source, ev.Model = "claude", "startup", "claude-opus-5-5"
	})
	if !strings.Contains(res.Instructions, "OPUS-ONLY-RULE") {
		t.Fatalf("quiet-batch startup = %q, want OPUS-ONLY-RULE", res.Instructions)
	}
	e.exec(`UPDATE agent_sessions SET warm_state = ? WHERE cli_id = 'quiet-batch'`, warmReview)
	quietBatch := []HookEvent{
		hook("box", "quiet-batch", "SessionStart", func(ev *HookEvent) {
			ev.CLI, ev.Source, ev.Model = "claude", "compact", "claude-opus-5-5"
		}),
		hook("box", "quiet-batch", "UserPromptSubmit", func(ev *HookEvent) {
			ev.CLI, ev.Prompt, ev.Model = "claude", "after quiet batch", "claude-opus-5-5"
		}),
	}
	res, err = e.s.SessionHook(e.ctx, agent, quietBatch)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Instructions, "OPUS-ONLY-RULE") {
		t.Fatalf("quiet-batch [SessionStart(compact), UserPromptSubmit] = %q, want OPUS-ONLY-RULE", res.Instructions)
	}

	// 7. c12279: SessionStart(source=compact|clear) MUST still deliver startup and
	// compact instructions even when ev.InstructionsDelivered is true (e.g. a Codex
	// runner job whose process env keeps WAYPOINT_RUNNER_INSTRUCTIONS_DELIVERED=1).
	_ = e.instr(e.admin, InstructionInput{
		Project: p.Key, Title: sp("Compact only"), Body: sp("COMPACT-ONLY-RULE"),
		Scope: sp("main"), Moment: sp("compact"),
	})
	res = e.hookIn(agent, p, "codex-runner-1", "SessionStart", func(ev *HookEvent) {
		ev.CLI, ev.Source, ev.Model, ev.InstructionsDelivered = "codex", "startup", "claude-opus-5-5", true
	})
	if res.Instructions != "" {
		t.Fatalf("startup with InstructionsDelivered=true got %q, want empty", res.Instructions)
	}
	res = e.hookIn(agent, p, "codex-runner-1", "SessionStart", func(ev *HookEvent) {
		ev.CLI, ev.Source, ev.Model, ev.InstructionsDelivered = "codex", "compact", "claude-opus-5-5", true
	})
	if !strings.Contains(res.Instructions, "OPUS-ONLY-RULE") || !strings.Contains(res.Instructions, "COMPACT-ONLY-RULE") {
		t.Fatalf("compact with InstructionsDelivered=true got %q, want OPUS-ONLY-RULE + COMPACT-ONLY-RULE", res.Instructions)
	}
	res = e.hookIn(agent, p, "codex-runner-1", "SessionStart", func(ev *HookEvent) {
		ev.CLI, ev.Source, ev.Model, ev.InstructionsDelivered = "codex", "clear", "claude-opus-5-5", true
	})
	if !strings.Contains(res.Instructions, "OPUS-ONLY-RULE") {
		t.Fatalf("clear with InstructionsDelivered=true got %q, want OPUS-ONLY-RULE", res.Instructions)
	}

	// 8. c12281: OpenCode late model discovery SubagentStart(source="context") must
	// not append a duplicate "subagent start" timeline row in session_events.
	e.hookIn(agent, p, "sub-tl-1", "SessionStart", func(ev *HookEvent) {
		ev.CLI, ev.Source, ev.Model = "opencode", "startup", "opencode-go/muse-ember-1.1"
	})
	e.hookIn(agent, p, "sub-tl-1", "SubagentStart", func(ev *HookEvent) {
		ev.CLI, ev.AgentID, ev.AgentType = "opencode", "child-tl-1", "worker"
	})
	e.hookIn(agent, p, "sub-tl-1", "SubagentStart", func(ev *HookEvent) {
		ev.CLI, ev.AgentID, ev.AgentType, ev.Source, ev.AgentModel = "opencode", "child-tl-1", "worker", "context", "opencode-go/muse-ember-1.1"
	})
	var subRows int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM session_events
		WHERE session_id = (SELECT id FROM agent_sessions WHERE cli_id = 'sub-tl-1')
		  AND kind = 'subagent' AND json_extract(data, '$.agent_id') = 'child-tl-1' AND detail LIKE 'start%'`).Scan(&subRows); err != nil {
		t.Fatal(err)
	}
	if subRows != 1 {
		t.Fatalf("subagent start timeline rows = %d, want 1 (SubagentStart(source=context) must not duplicate)", subRows)
	}
}

func TestRunnerClaimInstructionsSnapshotSurvivesMidJobEdits(t *testing.T) {
	// c12282 / c12283: RunnerJob delivery telemetry must record the exact
	// instructions, revisions, and outcomes resolved at ClaimRunnerJob time,
	// even if instructions are edited, added, disabled, or deleted before FinishRunnerJob.
	e := newEnv(t)
	p := e.project(e.admin, "Snap", "kanban")

	kept := e.instr(e.admin, InstructionInput{
		Project: p.Key, Title: sp("Kept rule"), Body: sp("REV1-BODY"),
		Scope: sp("main"), Models: &[]string{"muse-ember"},
	})
	deleted := e.instr(e.admin, InstructionInput{
		Project: p.Key, Title: sp("Deleted mid-job"), Body: sp("TEMP-BODY"),
		Scope: sp("main"), Models: &[]string{"muse-ember"},
	})

	r, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name:     "snap-box",
		CLIs:     []RunnerCLI{{Name: "cursor"}},
		Features: []string{FeatureConfine, FeatureAudit},
		MaxJobs:  2,
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(AgentJob{CLI: "cursor", Model: "opencode-go/muse-ember-1.1", Prompt: "audit", Repo: "https://git.example/o/r.git"})
	if _, err := e.s.EnqueueRunnerJob(e.ctx, e.admin, RunnerJobInput{
		Kind:      JobAudit,
		OwnerID:   e.admin.ID(),
		ProjectID: p.ID,
		Input:     raw,
	}); err != nil {
		t.Fatal(err)
	}
	w, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: r.ID})
	if err != nil || w == nil || w.Job == nil {
		t.Fatalf("RunnerPoll: %v, work=%+v", err, w)
	}
	claim := w.Job
	if !strings.Contains(claim.Instructions, "REV1-BODY") || !strings.Contains(claim.Instructions, "TEMP-BODY") {
		t.Fatalf("claim.Instructions = %q, want both REV1-BODY and TEMP-BODY", claim.Instructions)
	}

	// Mutate live instructions while job is running: edit kept to rev 2,
	// delete `deleted`, and add a brand-new instruction that the runner never received.
	if _, err := e.s.UpdateInstruction(e.ctx, e.admin, kept.ID, InstructionInput{Body: sp("REV2-BODY-UNSEEN")}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.DeleteInstruction(e.ctx, e.admin, deleted.ID); err != nil {
		t.Fatal(err)
	}
	addedLater := e.instr(e.admin, InstructionInput{
		Project: p.Key, Title: sp("Added mid-job"), Body: sp("LATE-BODY"),
		Scope: sp("main"), Models: &[]string{"muse-ember"},
	})

	exit0 := 0
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, claim.ID, RunnerFinish{
		State: "done", ExitCode: &exit0, InstructionsDelivered: true,
	}); err != nil {
		t.Fatalf("FinishRunnerJob failed after mid-job delete: %v", err)
	}

	// Verify kept recorded rev 1 (claim-time), NOT rev 2, and addedLater recorded 0 rows.
	var gotRev, gotChars int
	var gotEvent, gotSource, gotOutcome string
	if err := e.s.db.R.QueryRow(`SELECT rev, chars, event, source, outcome FROM agent_instruction_deliveries WHERE instruction_id = ?`, kept.ID).Scan(&gotRev, &gotChars, &gotEvent, &gotSource, &gotOutcome); err != nil {
		t.Fatalf("query kept delivery: %v", err)
	}
	if gotRev != 1 || gotChars != len("REV1-BODY") || gotEvent != "RunnerJob" || gotSource != "cursor" || gotOutcome != InstrSent {
		t.Fatalf("kept delivery = (rev=%d, chars=%d, event=%q, source=%q, outcome=%q), want (1, %d, RunnerJob, cursor, sent)", gotRev, gotChars, gotEvent, gotSource, gotOutcome, len("REV1-BODY"))
	}
	var lateCount int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM agent_instruction_deliveries WHERE instruction_id = ?`, addedLater.ID).Scan(&lateCount); err != nil {
		t.Fatal(err)
	}
	if lateCount != 0 {
		t.Fatalf("addedLater recorded %d deliveries, want 0", lateCount)
	}
}
