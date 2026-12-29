package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/udiff"
)

// reqEnv is a project with ana (editor), her agent's session in it, and
// bob (a viewer) who sees none of it.
type reqEnv struct {
	*env
	p       *Project
	ana     *Actor
	bob     *Actor
	agent   *Actor
	session int64
}

func newReqEnv(t *testing.T) *reqEnv {
	e := newEnv(t)
	r := &reqEnv{env: e}
	r.ana, r.bob = e.user("ana", false), e.user("bob", false)
	r.p = e.project(e.admin, "Acme", "kanban")
	for u, role := range map[string]string{"ana": "editor", "bob": "viewer"} {
		if err := e.s.SetMember(e.ctx, e.admin, r.p.Key, u, role); err != nil {
			t.Fatal(err)
		}
	}
	ag := agentActor(r.ana, "anthropic/claude-code")
	res, err := e.s.SessionHook(e.ctx, ag, []HookEvent{hook("box", "cli-1", "SessionStart", func(h *HookEvent) { h.Branch = "main" })})
	if err != nil {
		t.Fatal(err)
	}
	r.session = res.Session
	if _, err := e.s.db.W.Exec(`UPDATE agent_sessions SET project_id = ?, repo = 'acme/app' WHERE id = ?`, r.p.ID, r.session); err != nil {
		t.Fatal(err)
	}
	c := *ag
	c.Session = r.session
	r.agent = &c
	return r
}

func (r *reqEnv) ask(in RequestInput) *Request {
	r.t.Helper()
	req, created, err := r.s.CreateRequest(r.ctx, r.agent, in)
	if err != nil {
		r.t.Fatalf("create %q: %v", in.Title, err)
	}
	if !created {
		r.t.Fatalf("%q wasn't new", in.Title)
	}
	return req
}

func (r *reqEnv) stop() *HookResult {
	r.t.Helper()
	res, err := r.s.SessionHook(r.ctx, agentActor(r.ana, "anthropic/claude-code"), []HookEvent{hook("box", "cli-1", "Stop", nil)})
	if err != nil {
		r.t.Fatal(err)
	}
	return res
}

func choiceQ() []Question {
	return []Question{{Question: "Which database?", Choices: []Choice{{Label: "sqlite"}, {Label: "postgres"}}}}
}

func TestQuestionRequestFlow(t *testing.T) {
	r := newReqEnv(t)
	q := r.ask(RequestInput{Kind: RequestQuestion, Title: "Which database?", Questions: choiceQ(), Body: "It matters for **tests**."})
	if q.Code != "R-1" || q.Ref != r.p.Key+":R-1" || q.State != RequestOpen || q.Project == nil || q.Session == nil || q.Session.Machine != "box" {
		t.Fatalf("request: %+v", q)
	}
	if q.Agent != "anthropic/claude-code" || q.User.Username != "ana" {
		t.Fatalf("who: %q %+v", q.Agent, q.User)
	}
	if q2 := r.ask(RequestInput{Kind: RequestAction, Title: "Set the DEPLOY_KEY secret"}); q2.Code != "R-2" {
		t.Fatalf("second request is %s", q2.Code)
	}
	personal, _, err := r.s.CreateRequest(r.ctx, agentActor(r.ana, "anthropic/claude-code"), RequestInput{Kind: RequestAction, Title: "Renew the certificate"})
	if err != nil {
		t.Fatal(err)
	}
	if personal.Project != nil || personal.Ref != "me:R-1" || personal.Code != "R-1" {
		t.Fatalf("personal: %+v", personal)
	}

	if _, err := r.s.GetRequest(r.ctx, r.bob, q.Ref, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob (viewer) reads: %v", err)
	}
	if _, err := r.s.DecideRequest(r.ctx, r.agent, q.Ref, RequestDecision{Decision: "answer", Text: "sqlite"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("an agent answered its own question: %v", err)
	}
	if _, err := r.s.DecideRequest(r.ctx, r.bob, q.Ref, RequestDecision{Decision: "answer", Text: "sqlite"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob decided: %v", err)
	}
	if _, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "answer", Answers: []Answer{{Choices: []string{"mysql"}}}}); !IsInvalid(err) {
		t.Fatalf("a bad choice: %v", err)
	}
	if _, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "approve"}); !IsInvalid(err) {
		t.Fatalf("approve a question: %v", err)
	}
	if _, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "answer"}); !IsInvalid(err) {
		t.Fatalf("empty answer: %v", err)
	}

	if n := r.s.AnsweredRequests(r.ctx, r.agent); n != 0 {
		t.Fatalf("answered before deciding: %d", n)
	}
	if res := r.stop(); len(res.Deliver) != 0 {
		t.Fatalf("delivered %d before any decision", len(res.Deliver))
	}
	got, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "answer", Answers: []Answer{{Choices: []string{"sqlite"}, Text: "for now"}}, Note: "keep it simple"})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != RequestAnswered || got.Answer != "sqlite: for now" || got.DecidedBy.Username != "ana" || got.Note != "keep it simple" {
		t.Fatalf("decided: %+v", got)
	}
	if _, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "dismiss"}); !IsInvalid(err) {
		t.Fatalf("decided twice: %v", err)
	}
	if n := r.s.AnsweredRequests(r.ctx, r.agent); n != 1 {
		t.Fatalf("answered requests: %d", n)
	}

	if res, _ := r.s.SessionHook(r.ctx, agentActor(r.ana, "anthropic/claude-code"), []HookEvent{hook("box", "cli-1", "Stop", func(h *HookEvent) { h.StopHookActive = true })}); len(res.Deliver) != 0 {
		t.Fatal("a Stop that already continued was blocked again")
	}
	res := r.stop()
	if len(res.Deliver) != 1 || !strings.Contains(res.Text, "sqlite: for now") || !strings.Contains(res.Text, "keep it simple") || !strings.Contains(res.Text, q.Ref) {
		t.Fatalf("delivered: %d\n%s", len(res.Deliver), res.Text)
	}
	if res := r.stop(); len(res.Deliver) != 0 {
		t.Fatal("delivered twice")
	}
	if n := r.s.AnsweredRequests(r.ctx, r.agent); n != 0 {
		t.Fatalf("answered after delivery: %d", n)
	}

	page, err := r.s.ListAudit(r.ctx, r.admin, AuditQuery{Category: AuditApproval})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range page.Entries {
		found = found || (a.Action == "request.answer" && strings.Contains(a.Target, "Which database?"))
	}
	if !found {
		t.Fatalf("no audit entry: %+v", page.Entries)
	}
	ns, _, _ := r.s.ListNotifications(r.ctx, r.ana, false, 20)
	var asked *Notification
	for i := range ns {
		if ns[i].Kind == NotifyRequest && strings.Contains(ns[i].Title, "Which database?") {
			asked = &ns[i]
		}
	}
	if asked == nil || asked.URL != "/requests/"+q.Ref || !strings.Contains(asked.Body, "claude-code") {
		t.Fatalf("notification: %+v", ns)
	}
}

func TestSessionStartListsDecisionsOfEarlierSessions(t *testing.T) {
	r := newReqEnv(t)
	q := r.ask(RequestInput{Kind: RequestQuestion, Title: "Use tabs?", Questions: []Question{{Question: "Use tabs?"}}})
	r.s.SessionHook(r.ctx, agentActor(r.ana, "anthropic/claude-code"), []HookEvent{hook("box", "cli-1", "SessionEnd", nil)})
	if _, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "answer", Text: "spaces"}); err != nil {
		t.Fatal(err)
	}
	res, err := r.s.SessionHook(r.ctx, agentActor(r.ana, "anthropic/claude-code"), []HookEvent{hook("box", "cli-2", "SessionStart", nil)})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Deliver) != 1 || !strings.Contains(res.Text, "spaces") {
		t.Fatalf("session start: %d %q", len(res.Deliver), res.Text)
	}
	r.ask(RequestInput{Kind: RequestAction, Title: "x"})
	other, _ := r.s.SessionHook(r.ctx, agentActor(r.ana, "anthropic/claude-code"), []HookEvent{hook("box", "cli-3", "SessionStart", func(h *HookEvent) { h.Cwd = "/elsewhere" })})
	if len(other.Deliver) != 0 {
		t.Fatalf("another worktree heard %d", len(other.Deliver))
	}
}

// A refused tool call is logged for audit, not filed as a request (WP-232,
// WP-ADR115).
func TestRefusedCallsAreLoggedNotAsked(t *testing.T) {
	r := newReqEnv(t)
	ag := agentActor(r.ana, "anthropic/claude-code")
	denied := func(input string) {
		t.Helper()
		_, err := r.s.SessionHook(r.ctx, ag, []HookEvent{hook("box", "cli-1", "PermissionDenied", func(h *HookEvent) {
			h.Tool, h.ToolInput, h.ToolUseID, h.Reason = "Bash", json.RawMessage(input), fmt.Sprint("tu-", len(input), r.clockNow().UnixNano()), "auto mode denied it"
		})})
		if err != nil {
			t.Fatal(err)
		}
	}
	log := func(a *Actor, q RefusalQuery) *RefusalPage {
		t.Helper()
		page, err := r.s.ListRefusals(r.ctx, a, q)
		if err != nil {
			t.Fatal(err)
		}
		return page
	}
	denied(`{"command":"rm -rf build","description":"clean"}`)
	if page, _ := r.s.ListRequests(r.ctx, r.ana, RequestQuery{State: "all"}); page.Total != 0 {
		t.Fatalf("a refused call filed %d requests", page.Total)
	}
	if x := sessionsFor(t, r.env, r.ana, AgentSessionQuery{})[0]; x.State == SessionWaiting || x.OpenRequests != 0 {
		t.Fatalf("session: %s open %d", x.State, x.OpenRequests)
	}
	if res := r.stop(); len(res.Deliver) != 0 {
		t.Fatalf("delivered: %q", res.Text)
	}
	page := log(r.ana, RefusalQuery{})
	if len(page.Refusals) != 1 {
		t.Fatalf("refusals: %+v", page.Refusals)
	}
	f := page.Refusals[0]
	if f.Tool != "Bash" || f.Command != "rm -rf build" || f.Reason != "auto mode denied it" || f.Repeats != 1 || f.Session == nil || f.Session.ID != r.session ||
		f.Project == nil || f.Project.Key != r.p.Key || !strings.Contains(f.Agent, "claude-code") || f.RanAt != nil {
		t.Fatalf("refusal: %+v", f)
	}
	r.setClock(r.clockNow().Add(5 * time.Minute))
	denied(`{"description":"clean","command":"rm -rf build"}`)
	if page := log(r.ana, RefusalQuery{}); len(page.Refusals) != 1 || page.Refusals[0].Repeats != 2 {
		t.Fatalf("a repeat within ten minutes: %+v", page.Refusals)
	}
	denied(`{"command":"make deploy"}`)
	r.setClock(r.clockNow().Add(11 * time.Minute))
	denied(`{"command":"rm -rf build","description":"clean"}`)
	page = log(r.ana, RefusalQuery{})
	if c := page.Counts; len(page.Refusals) != 3 || c == nil || c.Refusals != 3 || c.Calls != 4 || c.Sessions != 1 || c.Tools["Bash"] != 4 {
		t.Fatalf("log %d rows, counts %+v", len(page.Refusals), page.Counts)
	}
	if page, _ := r.s.ListRequests(r.ctx, r.ana, RequestQuery{State: "all"}); page.Total != 0 {
		t.Fatalf("refused calls filed %d requests", page.Total)
	}
	if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{hook("box", "cli-1", "PostToolUse", func(h *HookEvent) {
		h.Tool, h.ToolInput, h.ToolUseID = "Bash", json.RawMessage(`{"command":"make deploy"}`), "tu-ran"
	})}); err != nil {
		t.Fatal(err)
	}
	page = log(r.ana, RefusalQuery{})
	for _, f := range page.Refusals {
		if (f.RanAt != nil) != (f.Command == "make deploy") {
			t.Errorf("%q ran_at %v", f.Command, f.RanAt)
		}
	}
	if page.Counts.Ran != 1 {
		t.Errorf("counts ran %d", page.Counts.Ran)
	}
	first := log(r.ana, RefusalQuery{Limit: 2})
	if len(first.Refusals) != 2 || !first.More {
		t.Fatalf("first page %d more %v", len(first.Refusals), first.More)
	}
	if rest := log(r.ana, RefusalQuery{Limit: 2, Before: first.Refusals[1].ID}); len(rest.Refusals) != 1 || rest.More || rest.Counts != nil {
		t.Fatalf("second page %+v", rest)
	}
	if n := len(log(r.ana, RefusalQuery{Agent: "claude-code"}).Refusals); n != 3 {
		t.Errorf("agent claude-code: %d", n)
	}
	if n := len(log(r.ana, RefusalQuery{Agent: "codex"}).Refusals); n != 0 {
		t.Errorf("agent codex: %d", n)
	}
	if n := len(log(r.ana, RefusalQuery{Project: r.p.Key, Session: r.session}).Refusals); n != 3 {
		t.Errorf("project and session: %d", n)
	}
	if n := len(log(r.admin, RefusalQuery{}).Refusals); n != 3 {
		t.Errorf("admin sees %d", n)
	}
	if n := len(log(r.bob, RefusalQuery{}).Refusals); n != 0 {
		t.Errorf("bob, a viewer, sees %d", n)
	}
	for who, want := range map[*Actor]bool{r.ana: true, r.bob: false} {
		sum, err := r.s.GetAgentSession(r.ctx, who, r.session)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, te := range sum.Timeline {
			if te.Kind == "refused" {
				n++
				if (te.Detail != "") != want || te.Label != "Bash" {
					t.Errorf("%s's timeline line %+v", who.User.Username, te)
				}
			}
		}
		if n != 3 {
			t.Errorf("%s's timeline has %d refused lines", who.User.Username, n)
		}
	}
	q := r.ask(RequestInput{Kind: RequestAction, Title: "Clean the build"})
	got, err := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Refused) != 3 || got.Refused[0].Command != "rm -rf build" || got.Refused[1].Command != "make deploy" || got.Refused[1].RanAt == nil {
		t.Fatalf("refused before it: %+v", got.Refused)
	}
	if mine, _ := r.s.GetRequest(r.ctx, r.agent, q.Ref, 0); len(mine.Refused) != 0 {
		t.Fatalf("the agent reads %d refusals", len(mine.Refused))
	}
	r.setClock(r.clockNow().Add(2 * time.Hour))
	q2 := r.ask(RequestInput{Kind: RequestAction, Title: "Rotate the key"})
	if got, _ := r.s.GetRequest(r.ctx, r.ana, q2.Ref, 0); len(got.Refused) != 0 {
		t.Fatalf("stale refusals: %+v", got.Refused)
	}
}

func TestAskUserQuestionHooks(t *testing.T) {
	r := newReqEnv(t)
	ag := agentActor(r.ana, "anthropic/claude-code")
	input := json.RawMessage(`{"questions":[{"question":"Which approach?","header":"Approach","multiSelect":false,"options":[{"label":"A","description":"fast"},{"label":"B","description":"safe"}]}]}`)
	if _, err := r.s.SessionHook(r.ctx, ag, []HookEvent{hook("box", "cli-1", "PreToolUse", func(h *HookEvent) { h.Tool, h.ToolUseID, h.ToolInput = "AskUserQuestion", "toolu_1", input })}); err != nil {
		t.Fatal(err)
	}
	page, _ := r.s.ListRequests(r.ctx, r.ana, RequestQuery{})
	if page.Total != 1 || page.Requests[0].Kind != RequestQuestion || len(page.Requests[0].Questions[0].Choices) != 2 || page.Requests[0].Questions[0].Header != "Approach" {
		t.Fatalf("question request: %+v", page.Requests)
	}
	if x := sessionsFor(t, r.env, r.ana, AgentSessionQuery{})[0]; x.State != SessionWaiting || x.OpenRequests != 1 {
		t.Fatalf("session: %s open %d", x.State, x.OpenRequests)
	}
	r.s.SessionHook(r.ctx, ag, []HookEvent{hook("box", "cli-1", "PreToolUse", func(h *HookEvent) { h.Tool, h.ToolUseID, h.ToolInput = "AskUserQuestion", "toolu_1", input })})
	if p, _ := r.s.ListRequests(r.ctx, r.ana, RequestQuery{State: "all"}); p.Total != 1 {
		t.Fatalf("asked twice: %d", p.Total)
	}
	r.s.SessionHook(r.ctx, ag, []HookEvent{hook("box", "cli-1", "PreToolUse", func(h *HookEvent) { h.Tool, h.ToolUseID = "Bash", "toolu_2" })})
	if p, _ := r.s.ListRequests(r.ctx, r.ana, RequestQuery{State: "all"}); p.Total != 1 {
		t.Fatalf("a Bash call became a request: %d", p.Total)
	}
	r.s.SessionHook(r.ctx, ag, []HookEvent{hook("box", "cli-1", "PostToolUse", func(h *HookEvent) {
		h.Tool, h.ToolUseID = "AskUserQuestion", "toolu_1"
		h.ToolResponse = json.RawMessage(`{"answers":{"Which approach?":"B"}}`)
	})})
	got, err := r.s.GetRequest(r.ctx, r.ana, page.Requests[0].Ref, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != RequestAnswered || got.Via != "terminal" || !strings.Contains(got.Answer, "B") {
		t.Fatalf("after terminal answer: %s via %q answer %q", got.State, got.Via, got.Answer)
	}
	if res := r.stop(); len(res.Deliver) != 0 {
		t.Fatalf("an answer the agent saw was delivered: %q", res.Text)
	}
	if x := sessionsFor(t, r.env, r.ana, AgentSessionQuery{})[0]; x.OpenRequests != 0 {
		t.Fatalf("open requests: %d", x.OpenRequests)
	}
}

func TestWithdrawSnoozeAndWaiting(t *testing.T) {
	r := newReqEnv(t)
	a := r.ask(RequestInput{Kind: RequestAction, Title: "Rotate the key"})
	b := r.ask(RequestInput{Kind: RequestAction, Title: "Approve the plan"})
	w, err := r.s.WaitingOnYou(r.ctx, r.ana)
	if err != nil || len(w.Requests) != 2 || w.Total < 2 {
		t.Fatalf("waiting: %+v %v", w, err)
	}
	until := r.clockNow().Add(time.Hour)
	if _, err := r.s.SnoozeRequest(r.ctx, r.ana, a.Ref, &until); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.SnoozeRequest(r.ctx, r.agent, a.Ref, &until); !errors.Is(err, ErrForbidden) {
		t.Fatalf("an agent snoozed: %v", err)
	}
	w, _ = r.s.WaitingOnYou(r.ctx, r.ana)
	if len(w.Requests) != 1 || w.Requests[0].Ref != b.Ref {
		t.Fatalf("waiting while snoozed: %+v", w.Requests)
	}
	if p, _ := r.s.ListRequests(r.ctx, r.ana, RequestQuery{State: "snoozed"}); p.Total != 1 {
		t.Fatalf("snoozed list: %d", p.Total)
	}
	if x := sessionsFor(t, r.env, r.ana, AgentSessionQuery{})[0]; x.OpenRequests != 1 {
		t.Fatalf("session open requests %d, snoozed ones don't count", x.OpenRequests)
	}
	sum, _ := r.s.GetAgentSession(r.ctx, r.ana, r.session)
	if len(sum.Waiting) != 1 || len(sum.Deferred.Requests) != 1 {
		t.Fatalf("session summary: waiting %d deferred %d", len(sum.Waiting), len(sum.Deferred.Requests))
	}
	r.setClock(r.clockNow().Add(2 * time.Hour))
	w, _ = r.s.WaitingOnYou(r.ctx, r.ana)
	if len(w.Requests) != 2 {
		t.Fatalf("after the snooze: %d", len(w.Requests))
	}
	past := r.clockNow().Add(-time.Hour)
	if _, err := r.s.SnoozeRequest(r.ctx, r.ana, a.Ref, &past); !IsInvalid(err) {
		t.Fatalf("snooze into the past: %v", err)
	}

	cara := r.user("cara", false)
	if err := r.s.SetMember(r.ctx, r.admin, r.p.Key, "cara", "editor"); err != nil {
		t.Fatal(err)
	}
	// A non-owner editor cannot withdraw another user's request (WP-1983 allows
	// project owners and global admins, not editors).
	if _, err := r.s.WithdrawRequest(r.ctx, cara, a.Ref, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-owner editor withdrew: %v", err)
	}
	got, err := r.s.WithdrawRequest(r.ctx, r.agent, a.Ref, "")
	if err != nil || got.State != RequestWithdrawn {
		t.Fatalf("withdraw: %v %+v", err, got)
	}
	if _, err := r.s.DecideRequest(r.ctx, r.ana, a.Ref, RequestDecision{Decision: "done"}); !IsInvalid(err) {
		t.Fatalf("decided a withdrawn request: %v", err)
	}
	if res := r.stop(); len(res.Deliver) != 0 {
		t.Fatal("a withdrawn request was delivered")
	}
	if got, err := r.s.DecideRequest(r.ctx, cara, b.Ref, RequestDecision{Decision: "done"}); err != nil || got.DecidedBy.Username != "cara" {
		t.Fatalf("editor decides: %v", err)
	}
}

func TestRequestRefs(t *testing.T) {
	r := newReqEnv(t)
	other := r.project(r.admin, "Other", "kanban")
	if err := r.s.SetMember(r.ctx, r.admin, other.Key, "ana", "editor"); err != nil {
		t.Fatal(err)
	}
	mine := r.ask(RequestInput{Kind: RequestAction, Title: "In the session's project"})
	elsewhere, _, err := r.s.CreateRequest(r.ctx, agentActor(r.ana, "anthropic/claude-code"), RequestInput{Kind: RequestAction, Title: "In another project", Project: other.Key})
	if err != nil {
		t.Fatal(err)
	}
	if mine.Number != 1 || elsewhere.Number != 1 {
		t.Fatalf("numbers %d %d", mine.Number, elsewhere.Number)
	}
	if got, err := r.s.GetRequest(r.ctx, r.agent, "R-1", 0); err != nil || got.ID != mine.ID {
		t.Fatalf("R-1 in the session: %v", err)
	}
	if _, err := r.s.GetRequest(r.ctx, r.ana, "r1", 0); !IsInvalid(err) {
		t.Fatalf("an ambiguous reference: %v", err)
	}
	for ref, want := range map[string]int64{other.Key + ":R-1": elsewhere.ID, strings.ToLower(r.p.Key) + ":r-1": mine.ID, fmt.Sprint(elsewhere.ID): elsewhere.ID} {
		if got, err := r.s.GetRequest(r.ctx, r.ana, ref, 0); err != nil || got.ID != want {
			t.Fatalf("%s: %v", ref, err)
		}
	}
	if _, err := r.s.GetRequest(r.ctx, r.ana, "R-99", 0); !errors.Is(err, ErrNotFound) {
		t.Fatal("R-99 exists")
	}
}

func TestGetRequestWaitsForADecision(t *testing.T) {
	r := newReqEnv(t)
	q := r.ask(RequestInput{Kind: RequestAction, Title: "Do the thing"})
	go func() {
		time.Sleep(300 * time.Millisecond)
		_, _ = r.s.DecideRequest(context.Background(), r.ana, q.Ref, RequestDecision{Decision: "done"})
	}()
	start := time.Now()
	got, err := r.s.GetRequest(r.ctx, r.agent, q.Ref, 5*time.Second)
	if err != nil || got.State != RequestDone {
		t.Fatalf("wait: %v %+v", err, got)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatal("waited the whole time")
	}
	if res := r.stop(); len(res.Deliver) != 0 {
		t.Fatal("delivered what the agent already read")
	}
}

func TestRequestValidation(t *testing.T) {
	r := newReqEnv(t)
	bad := []RequestInput{
		{Kind: "wish", Title: "x"},
		{Kind: RequestQuestion, Title: ""},
		{Kind: RequestQuestion, Title: "x"},
		{Kind: RequestQuestion, Title: "x", Questions: []Question{{Question: "q", Choices: []Choice{{Label: "a"}}, Default: "b"}}},
		{Kind: RequestQuestion, Title: "x", Questions: []Question{{Question: "q", Choices: []Choice{{Label: "a"}, {Label: "a"}}}}},
		{Kind: RequestCommand, Title: "x"},
		{Kind: RequestCommand, Title: "x", Cells: []CellInput{{Command: "  "}}},
		{Kind: RequestPermission, Title: "x"},
		{Kind: RequestChange, Title: "x"},
		{Kind: RequestChange, Title: "x", Files: []RequestFileInput{{Path: "../etc/passwd", Content: "x"}}},
		{Kind: RequestChange, Title: "x", Files: []RequestFileInput{{Path: "/abs", Content: "x"}}},
		{Kind: RequestChange, Title: "x", Files: []RequestFileInput{{Path: ".git/config", Content: "x"}}},
		{Kind: RequestChange, Title: "x", Files: []RequestFileInput{{Path: "a.txt", BaseSHA: udiff.GitBlobSHA("one"), Base: "two", Content: "x"}}},
		{Kind: RequestChange, Title: "x", Files: []RequestFileInput{{Path: "a.txt", Base: "no sha", Content: "x"}}},
		{Kind: RequestChange, Title: "x", Files: []RequestFileInput{{Path: "a.txt", Content: "x"}, {Path: "./a.txt", Content: "y"}}},
		{Kind: RequestChange, Title: "x", Files: []RequestFileInput{{Path: "bin", Content: "a\x00b"}}},
		{Kind: RequestAction, Title: "x", Project: "nope"},
	}
	for i, in := range bad {
		if _, _, err := r.s.CreateRequest(r.ctx, r.agent, in); err == nil {
			t.Errorf("bad input %d (%s %q) was accepted", i, in.Kind, in.Title)
		}
	}
	ro := *r.agent
	ro.ReadOnly = true
	if _, _, err := r.s.CreateRequest(r.ctx, &ro, RequestInput{Kind: RequestAction, Title: "x"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("read-only: %v", err)
	}
	if _, _, err := r.s.CreateRequest(r.ctx, agentActor(r.bob, "x/y"), RequestInput{Kind: RequestAction, Title: "x", Project: "nope"}); err == nil {
		t.Fatal("unknown project")
	}
}

func TestChangeRequestDiffIsComputedHere(t *testing.T) {
	r := newReqEnv(t)
	base := "# Rules\nbe nice\n"
	q := r.ask(RequestInput{Kind: RequestChange, Title: "Update CLAUDE.md", Message: "docs: tighten rules", Files: []RequestFileInput{
		{Path: "CLAUDE.md", BaseSHA: udiff.GitBlobSHA(base), Base: base, Content: "# Rules\nbe nice\nbe brief\n"},
		{Path: "docs/new.md", Content: "hello\n"},
		{Path: "old.txt", BaseSHA: udiff.GitBlobSHA("bye\n"), Base: "bye\n", Delete: true},
	}})
	got, err := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Files) != 3 || got.Message != "docs: tighten rules" {
		t.Fatalf("files: %+v", got.Files)
	}
	f := got.Files[0]
	if f.Path != "CLAUDE.md" || f.Additions != 1 || f.Deletions != 0 || !strings.Contains(f.Diff, "+be brief") || strings.Contains(f.Diff, "-be nice") {
		t.Fatalf("diff: %+v", f)
	}
	if !got.Files[1].New || !got.Files[2].Delete || got.Files[2].Deletions != 1 {
		t.Fatalf("new/delete: %+v %+v", got.Files[1], got.Files[2])
	}
	page, _ := r.s.ListRequests(r.ctx, r.ana, RequestQuery{})
	b, _ := json.Marshal(page)
	if strings.Contains(string(b), "be brief") {
		t.Fatalf("the list carries file contents: %s", b)
	}
	b, _ = json.Marshal(got)
	if strings.Contains(string(b), `"content"`) {
		t.Fatalf("the request carries file contents: %s", b)
	}
}

type fakeForgejo struct {
	t      *testing.T
	mu     sync.Mutex
	blobs  map[string]string
	commit []map[string]any
	prs    []map[string]any
	calls  []string
	failPR bool
}

func (f *fakeForgejo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.EscapedPath(), "/api/v1")
	f.calls = append(f.calls, r.Method+" "+path)
	var body map[string]any
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == "GET" && path == "/repos/acme/app":
		_, _ = w.Write([]byte(`{"default_branch":"main"}`))
	case r.Method == "GET" && strings.HasPrefix(path, "/repos/acme/app/contents/"):
		p := strings.TrimPrefix(path, "/repos/acme/app/contents/")
		if sha, ok := f.blobs[p]; ok {
			_, _ = fmt.Fprintf(w, `{"sha":%q,"type":"file"}`, sha)
			return
		}
		w.WriteHeader(404)
	case r.Method == "POST" && path == "/repos/acme/app/contents":
		f.commit = append(f.commit, body)
		_, _ = w.Write([]byte(`{"commit":{"sha":"c0ffee1234567"}}`))
	case r.Method == "POST" && path == "/repos/acme/app/pulls" && f.failPR:
		w.WriteHeader(500)
	case r.Method == "POST" && path == "/repos/acme/app/pulls":
		f.prs = append(f.prs, body)
		_, _ = fmt.Fprintf(w, `{"number":7,"title":%q,"html_url":"https://git.example.com/acme/app/pulls/7","state":"open"}`, body["title"])
	default:
		f.t.Errorf("unexpected %s %s", r.Method, path)
		w.WriteHeader(500)
	}
}

func (r *reqEnv) forgejo(blobs map[string]string) *fakeForgejo {
	f := &fakeForgejo{t: r.t, blobs: blobs}
	srv := httptest.NewServer(f)
	r.t.Cleanup(srv.Close)
	forge, err := r.s.CreateForge(r.ctx, r.admin, ForgeInput{Kind: ptr("forgejo"), BaseURL: ptr(srv.URL), Token: ptr("tok")})
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?,?,'acme/app',1)`, r.p.ID, forge.ID); err != nil {
		r.t.Fatal(err)
	}
	return f
}

func claudeMDChange(r *reqEnv, base, content string) *Request {
	return r.ask(RequestInput{Kind: RequestChange, Title: "Update CLAUDE.md", Body: "A hook blocks me editing it.", Message: "Tighten the rules", Files: []RequestFileInput{
		{Path: "CLAUDE.md", BaseSHA: udiff.GitBlobSHA(base), Base: base, Content: content},
		{Path: "docs/new.md", Content: "hello\n"},
	}})
}

func TestApproveChangeThroughTheForge(t *testing.T) {
	r := newReqEnv(t)
	base := "# Rules\n"
	fake := r.forgejo(map[string]string{"CLAUDE.md": udiff.GitBlobSHA(base)})
	q := claudeMDChange(r, base, "# Rules\nbe brief\n")

	if _, err := r.s.DecideRequest(r.ctx, r.agent, q.Ref, RequestDecision{Decision: "approve", ApplyPath: "pr"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("an agent approved: %v", err)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("the forge was called without a decision: %v", fake.calls)
	}
	got, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "approve", ApplyPath: "pr"})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != RequestApplied || got.ApplyPath != "pr" || got.Result.PRURL != "https://git.example.com/acme/app/pulls/7" || got.Result.Commit != "c0ffee1234567" {
		t.Fatalf("applied: %s %+v err %q", got.State, got.Result, got.Error)
	}
	if !strings.HasPrefix(got.Result.Branch, "waypoint/update-claude-md-r1-") {
		t.Fatalf("branch %q", got.Result.Branch)
	}
	if len(fake.commit) != 1 || len(fake.prs) != 1 {
		t.Fatalf("commits %d prs %d", len(fake.commit), len(fake.prs))
	}
	c := fake.commit[0]
	files := c["files"].([]any)
	if c["branch"] != "main" || c["new_branch"] != got.Result.Branch || c["message"] != "Tighten the rules" || len(files) != 2 {
		t.Fatalf("commit body: %+v", c)
	}
	first := files[0].(map[string]any)
	second := files[1].(map[string]any)
	if first["operation"] != "update" || first["sha"] != udiff.GitBlobSHA(base) || second["operation"] != "create" {
		t.Fatalf("operations: %+v %+v", first, second)
	}
	pr := fake.prs[0]
	if pr["head"] != got.Result.Branch || pr["base"] != "main" || pr["title"] != "Update CLAUDE.md" || !strings.Contains(pr["body"].(string), q.Ref) {
		t.Fatalf("pr: %+v", pr)
	}
	res := r.stop()
	if len(res.Deliver) != 1 || !strings.Contains(res.Text, "pulls/7") || !strings.Contains(res.Text, "not in your worktree") {
		t.Fatalf("delivery: %q", res.Text)
	}
	if _, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "approve"}); !IsInvalid(err) {
		t.Fatalf("approved twice: %v", err)
	}
	page, _ := r.s.ListAudit(r.ctx, r.admin, AuditQuery{})
	actions := map[string]bool{}
	for _, a := range page.Entries {
		actions[a.Action] = true
	}
	if !actions["request.approve"] || !actions["request.apply"] {
		t.Fatalf("audit: %v", actions)
	}
}

func TestApproveChangeWithoutAPRIsNotApplied(t *testing.T) {
	r := newReqEnv(t)
	base := "# Rules\n"
	fake := r.forgejo(map[string]string{"CLAUDE.md": udiff.GitBlobSHA(base)})
	fake.failPR = true
	q := claudeMDChange(r, base, "# Rules\nbe brief\n")
	got, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "approve", ApplyPath: "pr"})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != RequestFailed || got.Result.PRURL != "" || got.Result.Branch == "" || !strings.Contains(got.Error, "could not open the PR") || !strings.Contains(got.Error, got.Result.Branch) {
		t.Fatalf("a pushed branch without a PR: %s %+v %q", got.State, got.Result, got.Error)
	}
	fake.failPR = false
	if again, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "approve", ApplyPath: "pr"}); err != nil || again.State != RequestApplied {
		t.Fatalf("retry: %v %+v", err, again)
	}
}

func TestApproveChangeConflictWritesNothing(t *testing.T) {
	r := newReqEnv(t)
	base := "# Rules\n"
	fake := r.forgejo(map[string]string{"CLAUDE.md": udiff.GitBlobSHA("# Rules\nsomeone else's edit\n"), "docs/new.md": "abc"})
	q := claudeMDChange(r, base, "# Rules\nbe brief\n")
	got, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "approve", ApplyPath: "pr"})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != RequestConflict || len(got.Result.Conflicts) != 2 || !strings.Contains(got.Error, "CLAUDE.md") {
		t.Fatalf("conflict: %s %+v %q", got.State, got.Result, got.Error)
	}
	if len(fake.commit) != 0 || len(fake.prs) != 0 {
		t.Fatalf("something was written: %d commits, %d prs", len(fake.commit), len(fake.prs))
	}
	res := r.stop()
	if !strings.Contains(res.Text, "nothing was written") {
		t.Fatalf("delivery: %q", res.Text)
	}
	if _, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "approve"}); !IsInvalid(err) {
		t.Fatalf("approved a conflict: %v", err)
	}
}

func TestApproveChangeAuthorisation(t *testing.T) {
	r := newReqEnv(t)
	fake := r.forgejo(map[string]string{"CLAUDE.md": udiff.GitBlobSHA("x")})
	bobAgent := agentActor(r.bob, "anthropic/claude-code")
	q, _, err := r.s.CreateRequest(r.ctx, bobAgent, RequestInput{Kind: RequestChange, Title: "Edit", Project: r.p.Key,
		Files: []RequestFileInput{{Path: "CLAUDE.md", BaseSHA: udiff.GitBlobSHA("x"), Base: "x", Content: "y"}}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.s.DecideRequest(r.ctx, r.bob, q.Ref, RequestDecision{Decision: "approve", ApplyPath: "pr"})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != RequestFailed || !strings.Contains(got.Error, "edit the project") {
		t.Fatalf("viewer approval: %s %q", got.State, got.Error)
	}
	if len(fake.commit) != 0 {
		t.Fatal("a viewer wrote to the repository")
	}
}

type fakeRunner struct {
	mu       sync.Mutex
	jobs     []RunnerInput
	noRunner bool
	nextID   int64
	online   bool
	stored   map[int64]*RunnerJob
}

type RunnerInput struct {
	In RunnerJobInput
}

func (r *reqEnv) runner() *fakeRunner {
	f := &fakeRunner{online: true, stored: map[int64]*RunnerJob{}}
	oldEnq, oldLook, oldOnline := enqueueRunnerJob, lookupRunnerJob, runnerOnline
	enqueueRunnerJob = func(ctx context.Context, s *Service, a *Actor, in RunnerJobInput) (*RunnerJob, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.noRunner {
			return nil, ErrNoRunner
		}
		f.nextID++
		f.jobs = append(f.jobs, RunnerInput{in})
		return &RunnerJob{ID: f.nextID, Kind: in.Kind, State: "queued", Source: in.Source, SourceID: in.SourceID}, nil
	}
	lookupRunnerJob = func(ctx context.Context, s *Service, id int64) (*RunnerJob, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.stored[id], nil
	}
	runnerOnline = func(ctx context.Context, s *Service, owner int64, machine string) bool {
		return f.online && !f.noRunner
	}
	r.t.Cleanup(func() { enqueueRunnerJob, lookupRunnerJob, runnerOnline = oldEnq, oldLook, oldOnline })
	return f
}

// finish ends job id the way the runner slice does: with an event.
func (f *fakeRunner) finish(r *reqEnv, id int64, job RunnerJob) {
	f.mu.Lock()
	job.ID = id
	f.stored[id] = &job
	jobs := f.jobs
	f.mu.Unlock()
	in := jobs[id-1].In
	r.s.dispatch(r.ctx, SystemActor(), []*Event{{Kind: EvRunnerJobFinished, Data: map[string]any{"job": id, "kind": in.Kind, "state": job.State, "source": in.Source, "source_id": in.SourceID}}})
}

func TestApproveChangeOnTheRunner(t *testing.T) {
	r := newReqEnv(t)
	run := r.runner()
	base := "# Rules\n"
	q := claudeMDChange(r, base, "# Rules\nbe brief\n")
	if got, _ := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0); got.Runner == nil || !got.Runner.Online || got.Runner.Machine != "box" {
		t.Fatalf("runner info: %+v", got.Runner)
	}
	got, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != RequestApplying || got.ApplyPath != "runner" || len(run.jobs) != 1 {
		t.Fatalf("applying: %s %q jobs %d", got.State, got.ApplyPath, len(run.jobs))
	}
	j := run.jobs[0].In
	var apply ApplyJob
	if err := json.Unmarshal(j.Input, &apply); err != nil {
		t.Fatal(err)
	}
	if j.Kind != JobApply || j.OwnerID != r.ana.ID() || j.Label != "box" || j.Source != "request_apply" || j.SourceID != q.ID ||
		apply.Dir != "/work/app" || apply.Commit != "Tighten the rules" || len(apply.Files) != 2 || apply.Files[0].BaseSHA != udiff.GitBlobSHA(base) || apply.Files[0].Content != "# Rules\nbe brief\n" || apply.Push {
		t.Fatalf("job: %+v apply %+v", j, apply)
	}
	if res := r.stop(); len(res.Deliver) != 0 {
		t.Fatal("told the agent before it was applied")
	}
	run.finish(r, 1, RunnerJob{State: "done", Result: json.RawMessage(`{"commit":"abcdef0123","branch":"main"}`)})
	got, _ = r.s.GetRequest(r.ctx, r.ana, q.Ref, 0)
	if got.State != RequestApplied || got.Result.Commit != "abcdef0123" {
		t.Fatalf("after the job: %s %+v", got.State, got.Result)
	}
	res := r.stop()
	if len(res.Deliver) != 1 || !strings.Contains(res.Text, "applied in your worktree as commit abcdef01") {
		t.Fatalf("delivery: %q", res.Text)
	}
	run.finish(r, 1, RunnerJob{State: "failed", Error: "boom"})
	if got, _ = r.s.GetRequest(r.ctx, r.ana, q.Ref, 0); got.State != RequestApplied {
		t.Fatalf("a repeated event changed the state to %s", got.State)
	}
}

func TestJobThatFinishesAtOnceIsNotOverwrittenByTheQueuedNote(t *testing.T) {
	r := newReqEnv(t)
	run := r.runner()
	enq := enqueueRunnerJob
	enqueueRunnerJob = func(ctx context.Context, s *Service, a *Actor, in RunnerJobInput) (*RunnerJob, error) {
		j, err := enq(ctx, s, a, in)
		if err == nil {
			run.finish(r, j.ID, RunnerJob{State: "done", Result: json.RawMessage(`{"commit":"abcdef0123"}`)})
		}
		return j, err
	}
	q := claudeMDChange(r, "# a\n", "# b\n")
	if _, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "approve", ApplyPath: "runner"}); err != nil {
		t.Fatal(err)
	}
	got, _ := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0)
	if got.State != RequestApplied || got.Result.Commit != "abcdef0123" {
		t.Fatalf("after a job that finished at once: %s %+v", got.State, got.Result)
	}
}

func TestRunnerFailureAndConflict(t *testing.T) {
	r := newReqEnv(t)
	run := r.runner()
	q1 := claudeMDChange(r, "# a\n", "# b\n")
	r.s.DecideRequest(r.ctx, r.ana, q1.Ref, RequestDecision{Decision: "approve", ApplyPath: "runner"})
	run.finish(r, 1, RunnerJob{State: "failed", Error: "git commit failed"})
	got, _ := r.s.GetRequest(r.ctx, r.ana, q1.Ref, 0)
	if got.State != RequestFailed || got.Error != "git commit failed" {
		t.Fatalf("failed: %s %q", got.State, got.Error)
	}
	again, err := r.s.DecideRequest(r.ctx, r.ana, q1.Ref, RequestDecision{Decision: "approve", ApplyPath: "runner"})
	if err != nil || again.State != RequestApplying {
		t.Fatalf("retry: %v %+v", err, again)
	}
	run.finish(r, 2, RunnerJob{State: "failed", Error: "Not applied, nothing was written", Result: json.RawMessage(`{"conflicts":[{"path":"CLAUDE.md","reason":"changed"}]}`)})
	got, _ = r.s.GetRequest(r.ctx, r.ana, q1.Ref, 0)
	if got.State != RequestConflict {
		t.Fatalf("runner conflict: %s", got.State)
	}
}

func TestNoRunnerOnTheMachine(t *testing.T) {
	r := newReqEnv(t)
	run := r.runner()
	run.noRunner = true
	q := claudeMDChange(r, "# a\n", "# b\n")
	got, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "approve", ApplyPath: "runner"})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != RequestFailed || got.Error != "No runner online on box; connect one or open a PR instead" {
		t.Fatalf("explicit runner: %s %q", got.State, got.Error)
	}
	fake := r.forgejo(map[string]string{"CLAUDE.md": udiff.GitBlobSHA("# a\n")})
	q2 := claudeMDChange(r, "# a\n", "# c\n")
	got, err = r.s.DecideRequest(r.ctx, r.ana, q2.Ref, RequestDecision{Decision: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != RequestApplied || got.ApplyPath != "pr" || len(fake.prs) != 1 {
		t.Fatalf("default path: %s %q prs %d (%q)", got.State, got.ApplyPath, len(fake.prs), got.Error)
	}
}

func TestCommandCells(t *testing.T) {
	r := newReqEnv(t)
	run := r.runner()
	q := r.ask(RequestInput{Kind: RequestCommand, Title: "Run the migration", Cells: []CellInput{{Command: "make migrate", Dir: "/work/app/db"}, {Command: "make seed"}}})
	if len(q.Cells) != 2 || q.Cells[0].N != 1 || q.Cells[0].Machine != "box" || q.Cells[1].Command != "make seed" {
		t.Fatalf("cells: %+v", q.Cells)
	}
	if _, err := r.s.RunCell(r.ctx, r.agent, q.Ref, 1, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("an agent ran a command: %v", err)
	}
	if len(run.jobs) != 0 {
		t.Fatal("a job was queued for an agent")
	}
	if _, err := r.s.RunCell(r.ctx, r.bob, q.Ref, 1, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob ran a command: %v", err)
	}
	if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 9, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no such cell: %v", err)
	}
	got, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 1, "make migrate ARGS=--dry-run")
	if err != nil {
		t.Fatal(err)
	}
	var cj CommandJob
	_ = json.Unmarshal(run.jobs[0].In.Input, &cj)
	if run.jobs[0].In.Kind != JobCommand || run.jobs[0].In.Source != "request_cell" || run.jobs[0].In.OwnerID != r.ana.ID() || run.jobs[0].In.Label != "box" ||
		cj.Command != "make migrate ARGS=--dry-run" || cj.Dir != "/work/app/db" {
		t.Fatalf("job: %+v %+v", run.jobs[0].In, cj)
	}
	if len(got.Cells[0].Runs) != 1 || got.Cells[0].Runs[0].State != "queued" || got.Cells[0].Runs[0].Command != "make migrate ARGS=--dry-run" {
		t.Fatalf("run: %+v", got.Cells[0].Runs)
	}
	if loaded, err := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0); err != nil || loaded.Cells[0].Command != "make migrate" ||
		len(loaded.Cells[0].Runs) != 1 || loaded.Cells[0].Runs[0].Command != "make migrate ARGS=--dry-run" {
		t.Fatalf("reloaded cell: %+v %v", loaded.Cells[0], err)
	}
	if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 2, ""); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(run.jobs[1].In.Input, &cj)
	if cj.Dir != "/work/app" || cj.Command != "make seed" {
		t.Fatalf("second job: %+v", cj)
	}
	big := strings.Repeat("0123456789", 40_000)
	exit := 3
	run.finish(r, 1, RunnerJob{State: "failed", ExitCode: &exit, Output: big})
	got, _ = r.s.GetRequest(r.ctx, r.ana, q.Ref, 0)
	cr := got.Cells[0].Runs[0]
	if cr.State != "failed" || cr.ExitCode == nil || *cr.ExitCode != 3 || !cr.Truncated || len(cr.Output) > maxCellOutput+100 || !strings.HasSuffix(cr.Output, "0123456789") || cr.FinishedAt == nil {
		t.Fatalf("saved run: state %s exit %v truncated %v len %d", cr.State, cr.ExitCode, cr.Truncated, len(cr.Output))
	}
	if got.State != RequestFailed {
		t.Fatalf("a run that exited 3 left it %s", got.State)
	}
	if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 2, ""); err != nil {
		t.Fatal(err)
	}
	run.finish(r, 3, RunnerJob{})
	got, _ = r.s.GetRequest(r.ctx, r.ana, q.Ref, 0)
	if st := got.Cells[1].Runs[0].State; st != "failed" || got.Cells[1].Runs[0].Error == "" {
		t.Fatalf("a run with no state was saved as %q (%q)", st, got.Cells[1].Runs[0].Error)
	}
	if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 1, ""); err != nil {
		t.Fatal(err)
	}
	zero := 0
	run.finish(r, 4, RunnerJob{State: "done", ExitCode: &zero, Output: "ok\n"})
	got, _ = r.s.GetRequest(r.ctx, r.ana, q.Ref, 0)
	runs := got.Cells[0].Runs
	if len(runs) != 2 || runs[0].Output != "ok\n" || *runs[0].ExitCode != 0 || runs[1].ExitCode == nil || *runs[1].ExitCode != 3 || runs[0].RunBy.Username != "ana" {
		t.Fatalf("history: %+v", runs)
	}
	page, _ := r.s.ListRequests(r.ctx, r.ana, RequestQuery{})
	if len(page.Requests[0].Cells[0].Runs) != 1 {
		t.Fatalf("list has %d runs", len(page.Requests[0].Cells[0].Runs))
	}
	if _, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "done"}); err != nil {
		t.Fatal(err)
	}
	res := r.stop()
	if !strings.Contains(res.Text, "$ make migrate") || !strings.Contains(res.Text, "(exit 0)") {
		t.Fatalf("delivery: %q", res.Text)
	}
	if _, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 1, ""); !IsInvalid(err) {
		t.Fatalf("ran after done: %v", err)
	}
}

// A run that exits non-zero sends the request back to the agent with the
// output (WP-170); Run again reopens it. Runs that never ran the command, or
// were cancelled, and action requests stay with the person.
func TestFailedRunGoesBackToTheAgent(t *testing.T) {
	r := newReqEnv(t)
	run := r.runner()
	q := r.ask(RequestInput{Kind: RequestCommand, Title: "Roll out devhost", Cells: []CellInput{{Command: "bin/host-rollout.sh --host devhost --apply"}}})
	runIt := func(ref string) int64 {
		t.Helper()
		if _, err := r.s.RunCell(r.ctx, r.ana, ref, 1, ""); err != nil {
			t.Fatal(err)
		}
		return int64(len(run.jobs))
	}
	state := func(ref string) *Request {
		t.Helper()
		got, err := r.s.GetRequest(r.ctx, r.ana, ref, 0)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	one, zero := 1, 0
	run.finish(r, runIt(q.Ref), RunnerJob{State: "failed", Error: "no such directory"})
	if got := state(q.Ref); got.State != RequestOpen {
		t.Fatalf("a run with no exit code made it %s", got.State)
	}
	run.finish(r, runIt(q.Ref), RunnerJob{State: "cancelled", ExitCode: &one})
	if got := state(q.Ref); got.State != RequestOpen {
		t.Fatalf("a cancelled run made it %s", got.State)
	}
	run.finish(r, runIt(q.Ref), RunnerJob{State: "failed", ExitCode: &one, Output: "STOP: this checkout has uncommitted changes.\n"})
	got := state(q.Ref)
	if got.State != RequestFailed || got.Error != "exit 1" || got.DecidedBy == nil || got.DecidedBy.Username != "ana" || got.DecidedAt == nil {
		t.Fatalf("sent back: %s %q %+v", got.State, got.Error, got.DecidedBy)
	}
	res := r.stop()
	if !strings.Contains(res.Text, "ran it and it failed (exit 1)") || !strings.Contains(res.Text, "STOP: this checkout has uncommitted changes.") {
		t.Fatalf("delivery: %q", res.Text)
	}
	if _, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "done"}); !IsInvalid(err) {
		t.Fatalf("decided a request that went back: %v", err)
	}
	// Running again reopens the failed request while it runs, and once every
	// cell finishes with exit 0 it auto-completes as done and notifies the agent (WP-2856).
	jobID := runIt(q.Ref)
	if got := state(q.Ref); got.State != RequestOpen || got.DecidedAt != nil || got.Error != "" || len(got.Cells[0].Runs) != 4 {
		t.Fatalf("reopened while running: %s %v %q runs %d", got.State, got.DecidedAt, got.Error, len(got.Cells[0].Runs))
	}
	if res := r.stop(); strings.Contains(res.Text, "Roll out devhost") {
		t.Fatalf("a reopened request was delivered before finishing: %q", res.Text)
	}
	run.finish(r, jobID, RunnerJob{State: "done", ExitCode: &zero, Output: "ok\n"})
	if got := state(q.Ref); got.State != RequestDone || got.Decision != "ran" || got.DecidedBy == nil || got.DecidedBy.Username != "ana" || got.DecidedAt == nil || got.Error != "" || len(got.Cells[0].Runs) != 4 {
		t.Fatalf("after exit 0: %s decision=%q by=%+v at=%v err=%q runs=%d", got.State, got.Decision, got.DecidedBy, got.DecidedAt, got.Error, len(got.Cells[0].Runs))
	}
	if res := r.stop(); !strings.Contains(res.Text, "Roll out devhost") || !strings.Contains(res.Text, "(exit 0)") {
		t.Fatalf("auto-completed command not delivered to agent: %q", res.Text)
	}
	a := r.ask(RequestInput{Kind: RequestAction, Title: "Set the secret, then check", Cells: []CellInput{{Command: "make check-secret"}}})
	run.finish(r, runIt(a.Ref), RunnerJob{State: "failed", ExitCode: &one})
	if got := state(a.Ref); got.State != RequestOpen {
		t.Fatalf("an action went %s", got.State)
	}
}

func TestRunCellWithoutARunner(t *testing.T) {
	r := newReqEnv(t)
	run := r.runner()
	run.noRunner = true
	q := r.ask(RequestInput{Kind: RequestCommand, Title: "x", Cells: []CellInput{{Command: "ls"}}})
	_, err := r.s.RunCell(r.ctx, r.ana, q.Ref, 1, "")
	if !IsInvalid(err) || !strings.Contains(err.Error(), "No runner online on box") {
		t.Fatalf("no runner: %v", err)
	}
	got, _ := r.s.GetRequest(r.ctx, r.ana, q.Ref, 0)
	if len(got.Cells[0].Runs) != 1 || got.Cells[0].Runs[0].State != "failed" || !strings.Contains(got.Cells[0].Runs[0].Error, "No runner online") {
		t.Fatalf("the failed run isn't kept: %+v", got.Cells[0].Runs)
	}
}

func TestRequestEventsReachOnlyThoseWhoCanDecide(t *testing.T) {
	r := newReqEnv(t)
	cara := r.user("cara", false)
	if err := r.s.SetMember(r.ctx, r.admin, r.p.Key, "cara", "editor"); err != nil {
		t.Fatal(err)
	}
	subs := map[string]*Subscription{}
	for name, a := range map[string]*Actor{"ana": r.ana, "bob": r.bob, "cara": cara} {
		subs[name] = r.s.Hub.Subscribe(a.ID())
		defer r.s.Hub.Unsubscribe(subs[name])
	}
	r.ask(RequestInput{Kind: RequestAction, Title: "Look at this"})
	saw := func(name string) bool {
		for {
			select {
			case e := <-subs[name].C:
				if e.Kind == EvRequestCreated {
					return true
				}
			case <-time.After(200 * time.Millisecond):
				return false
			}
		}
	}
	if !saw("ana") || !saw("cara") {
		t.Fatal("the person it is for and a project editor should see it")
	}
	if saw("bob") {
		t.Fatal("a viewer saw a request event")
	}
}

// An approved change that alters no file must not read as an ordinary
// "applied" (WP-948).
func TestNoChangeApplyIsSaidPlainly(t *testing.T) {
	same := storedFile{RequestFile: RequestFile{Path: "a.txt", BaseSHA: udiff.GitBlobSHA("x\n")}, Content: "x\n"}
	edit := storedFile{RequestFile: RequestFile{Path: "b.txt", BaseSHA: udiff.GitBlobSHA("x\n")}, Content: "y\n"}
	if !changesNothing([]storedFile{same}) || changesNothing([]storedFile{same, edit}) || changesNothing(nil) {
		t.Fatal("changesNothing")
	}
	if changesNothing([]storedFile{{RequestFile: RequestFile{Path: "n", Delete: true, BaseSHA: udiff.GitBlobSHA("")}}}) {
		t.Fatal("a delete is a change")
	}
	res := noChangeResult()
	text := DecisionsText([]*Request{{Ref: "R-1", Kind: RequestChange, Title: "fix", State: RequestApplied, Result: res}})
	if !strings.Contains(text, "changed nothing") || !strings.Contains(text, "NOT landed") {
		t.Fatalf("text: %s", text)
	}
	if strings.Contains(text, "and it was applied") {
		t.Fatalf("reads as applied: %s", text)
	}
}

// A no-op change goes to no runner and no forge: it ends at once as changing
// nothing, and the agent is told the fix has not landed (WP-948).
func TestApproveNoOpChangeGoesNowhere(t *testing.T) {
	r := newReqEnv(t)
	run := r.runner()
	base := "# Rules\n"
	q := r.ask(RequestInput{Kind: RequestChange, Title: "Same", Message: "Same", Files: []RequestFileInput{
		{Path: "CLAUDE.md", BaseSHA: udiff.GitBlobSHA(base), Base: base, Content: base},
	}})
	got, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != RequestApplied || !got.Result.NoChange || got.ApplyPath != "" || len(run.jobs) != 0 {
		t.Fatalf("no-op: %s %q %+v jobs %d", got.State, got.ApplyPath, got.Result, len(run.jobs))
	}
	if res := r.stop(); len(res.Deliver) != 1 || !strings.Contains(res.Text, "NOT landed") {
		t.Fatalf("delivery: %q", res.Text)
	}
}

// An agent closing its own request (done, dismiss) withdraws it, its note
// kept as the reason; it still can't decide anyone else's, nor answer or
// approve its own (WP-198).
func TestAgentClosesOwnRequest(t *testing.T) {
	r := newReqEnv(t)
	a := r.ask(RequestInput{Kind: RequestAction, Title: "Create the repo"})
	got, err := r.s.DecideRequest(r.ctx, r.agent, a.Ref, RequestDecision{Decision: " Done ", Note: "  The repo exists and main is pushed.  "})
	if err != nil || got.State != RequestWithdrawn || got.Decision != "withdraw" || got.Note != "The repo exists and main is pushed." || got.DecidedBy != nil {
		t.Fatalf("agent's done: %v %+v", err, got)
	}
	if res := r.stop(); len(res.Deliver) != 0 {
		t.Fatal("a withdrawn request was delivered back to the agent")
	}
	if _, err := r.s.DecideRequest(r.ctx, r.agent, a.Ref, RequestDecision{Decision: "dismiss"}); !IsInvalid(err) {
		t.Fatalf("withdrew it twice: %v", err)
	}

	// A coding-agent shell with WAYPOINT_AGENT=none (Agent=="", AgentEnv!="")
	// and no session must NOT bypass withdrawal gates via DecideRequest(dismiss)
	// on an agent's session-bound request (WP-2858, audit 6379.1).
	shell := *r.ana
	shell.AgentEnv = "anthropic/claude-code"
	b := r.ask(RequestInput{Kind: RequestCommand, Title: "Run the migration", Cells: []CellInput{{Command: "make migrate"}}})
	if _, err := r.s.DecideRequest(r.ctx, &shell, b.Ref, RequestDecision{Decision: "dismiss"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("agent shell WAYPOINT_AGENT=none dismissed command: err=%v, want ErrForbidden", err)
	}
	if got, err := r.s.DecideRequest(r.ctx, r.agent, b.Ref, RequestDecision{Decision: "dismiss"}); err != nil || got.State != RequestWithdrawn || got.Note != "" {
		t.Fatalf("asking session's dismiss: %v %+v", err, got)
	}

	q := r.ask(RequestInput{Kind: RequestQuestion, Title: "Which database?", Questions: choiceQ()})
	_, err = r.s.DecideRequest(r.ctx, r.agent, q.Ref, RequestDecision{Decision: "answer", Answers: []Answer{{Choices: []string{"sqlite"}}}})
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "wp request withdraw "+q.Ref) {
		t.Fatalf("agent answered its own: %v", err)
	}

	for _, op := range []string{"done", "dismiss"} {
		if _, err := r.s.DecideRequest(r.ctx, agentActor(r.ana, "openai/codex"), q.Ref, RequestDecision{Decision: op, Note: "x"}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("another agent on the same token %s it: %v", op, err)
		}
	}
	if _, err := r.s.WithdrawRequest(r.ctx, agentActor(r.ana, "openai/codex"), q.Ref, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("another agent on the same token withdrew it: %v", err)
	}
	other := agentActor(r.ana, "openai/codex")
	other.Session = r.session
	other.Permissions = PermissionSet{PermRequestsCreate: true}
	_, err = r.s.DecideRequest(r.ctx, other, q.Ref, RequestDecision{Decision: "done"})
	if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "deciding a request is for people") {
		t.Fatalf("another agent closed it: %v", err)
	}
	cara := agentActor(r.user("cara", false), "anthropic/claude-code")
	if err := r.s.SetMember(r.ctx, r.admin, r.p.Key, "cara", "editor"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.DecideRequest(r.ctx, cara, q.Ref, RequestDecision{Decision: "dismiss"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("another person's agent closed it: %v", err)
	}

	noCreate := *r.agent
	noCreate.Permissions = PermissionSet{PermRequestsRead: true}
	var perm *PermissionError
	if _, err := r.s.DecideRequest(r.ctx, &noCreate, q.Ref, RequestDecision{Decision: "done"}); !errors.As(err, &perm) || perm.Permission != PermRequestsCreate {
		t.Fatalf("token without requests.create: %v", err)
	}

	if got, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{Decision: "dismiss", Note: "not now"}); err != nil || got.State != RequestDismissed {
		t.Fatalf("person's dismiss: %v %+v", err, got)
	}
}

// An authorized supervisor agent on the same user's account may withdraw
// another agent's moot `question` request once the asking session has ended,
// citing the resolution reason (WP-2459). Change (protected files/hooks/config),
// permission, command, action, env-vouch, server/babysit, live-session,
// restricted-token, scoped-job, MCP, and cross-user requests remain forbidden.
func TestSupervisorWithdrawsMootEndedAskAndForbidsChange(t *testing.T) {
	r := newReqEnv(t)
	supervisor := agentActor(r.ana, "google/antigravity")

	q := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Title:     "What should happen to WP-1401?",
		Questions: choiceQ(),
		Followup:  "never",
	})
	chg := r.ask(RequestInput{
		Kind:  RequestChange,
		Title: "Update protected AGENTS.md",
		Files: []RequestFileInput{{Path: "AGENTS.md", BaseSHA: udiff.GitBlobSHA("old\n"), Base: "old\n", Content: "new\n"}},
	})
	perm := r.ask(RequestInput{
		Kind:      RequestPermission,
		Title:     "Allow Bash: rm -rf",
		Tool:      "Bash",
		ToolInput: json.RawMessage(`{"command":"rm -rf /tmp/x"}`),
	})
	cmdReq := r.ask(RequestInput{
		Kind:  RequestCommand,
		Title: "Run prod migration",
		Cells: []CellInput{{Command: "make migrate"}},
	})
	act := r.ask(RequestInput{
		Kind:  RequestAction,
		Title: "Rotate API secret",
	})
	envVouch, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:    RequestQuestion,
		Title:   "Allow reads on production",
		envRead: &EnvReadAsk{Environment: "production", URL: "https://app.example.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	sysQ, _, err := r.s.CreateRequest(r.ctx, &Actor{User: r.ana.User, Agent: "waypoint/babysit"}, RequestInput{
		Kind:      RequestQuestion,
		Title:     "Approve protected-file push on PR #7?",
		Questions: choiceQ(),
		ToolUseID: "auto:babysit-held:42:1",
		Project:   r.p.Key,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Session-bearing requests exercising the waypoint/ prefix and reserved
	// auto: tool_use_id guards independently of session_id IS NULL (Audit 4700.8/4700.9).
	wpAgentSess := &Actor{User: r.ana.User, Agent: "waypoint/babysit", Session: r.session}
	wpSessQ, _, err := r.s.CreateRequest(r.ctx, wpAgentSess, RequestInput{
		Kind:      RequestQuestion,
		Title:     "Babysit question on session?",
		Questions: choiceQ(),
		Project:   r.p.Key,
	})
	if err != nil {
		t.Fatal(err)
	}
	autoIDSessQ := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Title:     "Reserved auto-key question on session?",
		Questions: choiceQ(),
	})
	if _, err := r.s.db.W.Exec(`UPDATE requests SET tool_use_id = 'auto:babysit-held:99:1' WHERE id = ?`, autoIDSessQ.ID); err != nil {
		t.Fatal(err)
	}

	// While the asking session is still active, even a plain question is forbidden.
	if _, err := r.s.WithdrawRequest(r.ctx, supervisor, q.Ref, "WP-1401 retargeted"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("withdraw while session live: got %v, want ErrForbidden", err)
	}

	// End the asking session explicitly via SessionEnd.
	if _, err := r.s.SessionHook(r.ctx, agentActor(r.ana, "anthropic/claude-code"), []HookEvent{
		hook("box", "cli-1", "SessionEnd", nil),
	}); err != nil {
		t.Fatal(err)
	}

	// Negative security tests: change, permission, command, action, env-vouch,
	// and babysit/system requests remain strictly forbidden even after session end.
	for _, tc := range []struct {
		name string
		ref  string
	}{
		{"change", chg.Ref},
		{"permission", perm.Ref},
		{"command", cmdReq.Ref},
		{"action", act.Ref},
		{"env-vouch", envVouch.Ref},
		{"babysit-system", sysQ.Ref},
		{"waypoint-prefix-on-ended-session", wpSessQ.Ref},
		{"reserved-auto-id-on-ended-session", autoIDSessQ.Ref},
	} {
		if _, err := r.s.WithdrawRequest(r.ctx, supervisor, tc.ref, "resolved"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("supervisor withdrew %s (%s): got %v, want ErrForbidden", tc.name, tc.ref, err)
		}
	}
	for _, op := range []string{"approve", "deny", "dismiss", "done"} {
		if _, err := r.s.DecideRequest(r.ctx, supervisor, chg.Ref, RequestDecision{Decision: op, Note: "nope"}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("supervisor decided change (%s): got %v, want ErrForbidden", op, err)
		}
	}
	for _, op := range []string{"approve", "deny"} {
		if _, err := r.s.DecideRequest(r.ctx, r.agent, chg.Ref, RequestDecision{Decision: op}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("asking agent decided own change (%s): got %v, want ErrForbidden", op, err)
		}
	}
	// DecideRequest (answer, dismiss, done) stays forbidden for another agent even on ended ask.
	for _, op := range []string{"answer", "dismiss", "done"} {
		if _, err := r.s.DecideRequest(r.ctx, supervisor, q.Ref, RequestDecision{Decision: op, Text: "x", Note: "WP-1401 retargeted"}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("supervisor DecideRequest(%s) on ended ask: got %v, want ErrForbidden", op, err)
		}
	}

	// Restricted permission token, scoped job token, MCP, read-only, and another
	// user's agent (even an admin!) are all forbidden from withdrawing q.
	restricted := agentActor(r.ana, "google/antigravity")
	restricted.Permissions = PermissionSet{PermRequestsRead: true, PermRequestsCreate: true}
	if _, err := r.s.WithdrawRequest(r.ctx, restricted, q.Ref, "resolved"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("restricted token withdrew ended ask: got %v, want ErrForbidden", err)
	}
	jobTok := agentActor(r.ana, "google/antigravity")
	jobTok.RunnerJob = 99
	jobTok.Scope = map[int64]int{r.p.ID: RoleEditor}
	if _, err := r.s.WithdrawRequest(r.ctx, jobTok, q.Ref, "resolved"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("runner job token withdrew ended ask: got %v, want ErrForbidden", err)
	}
	mcpActor := agentActor(r.ana, "google/antigravity")
	mcpActor.MCP = true
	if _, err := r.s.WithdrawRequest(r.ctx, mcpActor, q.Ref, "resolved"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("MCP agent withdrew ended ask: got %v, want ErrForbidden", err)
	}
	roActor := agentActor(r.ana, "google/antigravity")
	roActor.ReadOnly = true
	if _, err := r.s.WithdrawRequest(r.ctx, roActor, q.Ref, "resolved"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("read-only agent withdrew ended ask: got %v, want ErrForbidden", err)
	}
	otherAdmin := agentActor(r.admin, "google/antigravity")
	if _, err := r.s.WithdrawRequest(r.ctx, otherAdmin, q.Ref, "resolved"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("other user's admin agent withdrew ended ask: got %v, want ErrForbidden", err)
	}

	// Withdrawing another agent's ended ask without a reason is rejected as invalid.
	if _, err := r.s.WithdrawRequest(r.ctx, supervisor, q.Ref, "   "); !IsInvalid(err) {
		t.Fatalf("withdraw without reason: got %v, want invalid", err)
	}

	// With a concrete resolution reason, the authorized supervisor withdraws q,
	// recording withdrawn_by on the event and the withdrawer/asker in audit_log.
	sub := r.s.Hub.Subscribe(r.ana.User.ID)
	defer r.s.Hub.Unsubscribe(sub)
	got, err := r.s.WithdrawRequest(r.ctx, supervisor, q.Ref, "WP-1401 retargeted per #6945")
	if err != nil {
		t.Fatalf("supervisor withdraw ended ask: %v", err)
	}
	if got.State != RequestWithdrawn || got.Decision != "withdraw" || got.Note != "WP-1401 retargeted per #6945" || got.DecidedBy != nil || got.DeliveredAt == nil {
		t.Fatalf("withdrawn state: %+v", got)
	}
	sawWithdrawnBy := false
	for {
		select {
		case ev := <-sub.C:
			if ev.Kind == EvRequestUpdated && ev.Data["withdrawn_by"] == "google/antigravity" {
				sawWithdrawnBy = true
			}
		default:
			goto checkedEvent
		}
	}
checkedEvent:
	if !sawWithdrawnBy {
		t.Fatalf("EvRequestUpdated missing withdrawn_by=google/antigravity")
	}
	// Withdrawing an already-withdrawn request cross-agent returns invalid (Audit 4700.9).
	if _, err := r.s.WithdrawRequest(r.ctx, supervisor, q.Ref, "again"); !IsInvalid(err) {
		t.Fatalf("second cross-agent withdraw: got %v, want invalid", err)
	}
	var auditAgent, auditAbout, auditDetail string
	if err := r.s.db.R.QueryRow(`SELECT agent, about_agent, detail FROM audit_log WHERE action = 'request.withdraw' AND target_id = ? ORDER BY id DESC LIMIT 1`, q.ID).
		Scan(&auditAgent, &auditAbout, &auditDetail); err != nil {
		t.Fatalf("audit row: %v", err)
	}
	if auditAgent != "google/antigravity" || auditAbout != "anthropic/claude-code" || !strings.Contains(auditDetail, "WP-1401 retargeted") {
		t.Fatalf("audit row = agent:%q about:%q detail:%q", auditAgent, auditAbout, auditDetail)
	}

	// A session idle between 30m and 24h stays forbidden; once >= 24h quiet
	// (sessionEndedAfter), it counts as ended (Audit 4700.9).
	ag2 := agentActor(r.ana, "anthropic/claude-code")
	res2, err := r.s.SessionHook(r.ctx, ag2, []HookEvent{hook("box", "cli-quiet", "SessionStart", nil)})
	if err != nil {
		t.Fatal(err)
	}
	asker2 := *ag2
	asker2.Session = res2.Session
	qQuiet, _, err := r.s.CreateRequest(r.ctx, &asker2, RequestInput{
		Kind:      RequestQuestion,
		Project:   r.p.Key,
		Title:     "Stale quiet-session ask?",
		Questions: choiceQ(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.WithdrawRequest(r.ctx, supervisor, qQuiet.Ref, "superseded"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("withdraw while working: got %v, want ErrForbidden", err)
	}
	r.setClock(r.clockNow().Add(sessionIdleAfter + time.Minute))
	if _, err := r.s.WithdrawRequest(r.ctx, supervisor, qQuiet.Ref, "superseded while idle"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("withdraw while merely idle (< 24h): got %v, want ErrForbidden", err)
	}
	r.setClock(r.clockNow().Add(sessionEndedAfter))
	got2, err := r.s.WithdrawRequest(r.ctx, supervisor, qQuiet.Ref, "superseded after 24h")
	if err != nil || got2.State != RequestWithdrawn || got2.Note != "superseded after 24h" {
		t.Fatalf("withdraw after quiet expiry: %v %+v", err, got2)
	}

	// Missing agent_sessions row must fail closed (ErrForbidden, Audit 4700.13).
	res3, err := r.s.SessionHook(r.ctx, ag2, []HookEvent{hook("box", "cli-gone", "SessionStart", nil)})
	if err != nil {
		t.Fatal(err)
	}
	asker3 := *ag2
	asker3.Session = res3.Session
	qGone, _, err := r.s.CreateRequest(r.ctx, &asker3, RequestInput{
		Kind:      RequestQuestion,
		Project:   r.p.Key,
		Title:     "Orphaned session ask?",
		Questions: choiceQ(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`PRAGMA foreign_keys = OFF; DELETE FROM agent_sessions WHERE id = ?; PRAGMA foreign_keys = ON`, res3.Session); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.WithdrawRequest(r.ctx, supervisor, qGone.Ref, "session row missing"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("missing session row must fail closed: got %v, want ErrForbidden", err)
	}
}

func TestResolveRequestDisambiguatesByProject(t *testing.T) {
	r := newReqEnv(t)
	other := r.project(r.admin, "JobHub", "kanban")
	third := r.project(r.admin, "Third", "kanban")
	secret := r.project(r.admin, "Secret", "kanban")
	for _, p := range []*Project{other, third} {
		if err := r.s.SetMember(r.ctx, r.admin, p.Key, "ana", "editor"); err != nil {
			t.Fatal(err)
		}
	}

	acmeR1 := r.ask(RequestInput{Kind: RequestAction, Title: "Acme first", Project: r.p.Key})
	otherR1, _, err := r.s.CreateRequest(r.ctx, r.ana, RequestInput{Kind: RequestAction, Title: "JobHub first", Project: other.Key})
	if err != nil {
		t.Fatal(err)
	}
	otherR2, _, err := r.s.CreateRequest(r.ctx, r.ana, RequestInput{Kind: RequestAction, Title: "JobHub second", Project: other.Key})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.s.CreateRequest(r.ctx, r.admin, RequestInput{Kind: RequestAction, Title: "Secret first", Project: secret.Key}); err != nil {
		t.Fatal(err)
	}

	// Subagent actor with no session.
	sub := agentActor(r.ana, "anthropic/claude-code")

	// Without a project hint, bare R-1 is ambiguous between Acme and JobHub.
	if _, err := r.s.GetRequest(r.ctx, sub, "R-1", 0); err == nil || !strings.Contains(err.Error(), "R-1 could be") {
		t.Fatalf("bare R-1 without project hint: got %v, want ambiguity error", err)
	}
	// With WithRequestProject(ctx, Acme key or name), bare R-1 resolves to Acme:R-1.
	for _, hint := range []string{r.p.Key, "Acme"} {
		got, err := r.s.GetRequest(WithRequestProject(r.ctx, hint), sub, "R-1", 0)
		if err != nil || got.ID != acmeR1.ID {
			t.Fatalf("WithRequestProject(%q) R-1 = %+v, %v; want %s", hint, got, err, acmeR1.Ref)
		}
	}
	// Explicit PROJ:R-1 overrides project hint.
	got, err := r.s.GetRequest(WithRequestProject(r.ctx, r.p.Key), sub, other.Key+":R-1", 0)
	if err != nil || got.ID != otherR1.ID {
		t.Fatalf("explicit %s:R-1 = %+v, %v; want %s", other.Key, got, err, otherR1.Ref)
	}
	// Unambiguous cross-project bare R-2 resolves even when hint points at Acme.
	got, err = r.s.GetRequest(WithRequestProject(r.ctx, r.p.Key), sub, "R-2", 0)
	if err != nil || got.ID != otherR2.ID {
		t.Fatalf("unambiguous cross-project R-2 = %+v, %v; want %s", got, err, otherR2.Ref)
	}
	// Hint pointing at a project with no R-1 (or an inaccessible project) falls back to ambiguity without leaking secret.
	for _, hint := range []string{third.Key, secret.Key} {
		_, err := r.s.GetRequest(WithRequestProject(r.ctx, hint), sub, "R-1", 0)
		if err == nil || !strings.Contains(err.Error(), "R-1 could be") || strings.Contains(err.Error(), secret.Key) {
			t.Fatalf("WithRequestProject(%q) R-1 = %v", hint, err)
		}
	}
	// A different session belonging to Acme (that did not file Acme:R-1) still disambiguates to Acme:R-1.
	res2, err := r.s.SessionHook(r.ctx, sub, []HookEvent{hook("box", "cli-sub", "SessionStart", nil)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET project_id = ? WHERE id = ?`, r.p.ID, res2.Session); err != nil {
		t.Fatal(err)
	}
	otherSess := *sub
	otherSess.Session = res2.Session
	got, err = r.s.GetRequest(r.ctx, &otherSess, "R-1", 0)
	if err != nil || got.ID != acmeR1.ID {
		t.Fatalf("other session in Acme bare R-1 = %+v, %v; want %s", got, err, acmeR1.Ref)
	}

	// 5678.1: The session that actually filed Acme:R-1 still gets its own request
	// even when cwd sends a project hint for another project (JobHub).
	got, err = r.s.GetRequest(WithRequestProject(r.ctx, other.Key), r.agent, "R-1", 0)
	if err != nil || got.ID != acmeR1.ID {
		t.Fatalf("session's own request beaten by project hint: got %+v, %v; want %s", got, err, acmeR1.Ref)
	}

	// 5678.15: "me" project hint disambiguates bare R-1 to the actor's personal request.
	personalR1, _, err := r.s.CreateRequest(r.ctx, sub, RequestInput{Kind: RequestAction, Title: "Personal first"})
	if err != nil {
		t.Fatal(err)
	}
	if personalR1.Ref != "me:R-1" {
		t.Fatalf("expected me:R-1, got %s", personalR1.Ref)
	}
	got, err = r.s.GetRequest(WithRequestProject(r.ctx, "me"), sub, "R-1", 0)
	if err != nil || got.ID != personalR1.ID {
		t.Fatalf("WithRequestProject(me) R-1 = %+v, %v; want %s", got, err, personalR1.Ref)
	}

	// c11350: A project-scoped actor must NOT see personal (project_id IS NULL)
	// requests via either WithRequestProject("me") or explicit "me:R-1".
	scoped := *sub
	scoped.Scope = map[int64]int{r.p.ID: RoleEditor, other.ID: RoleEditor}
	if got, err := r.s.GetRequest(WithRequestProject(r.ctx, "me"), &scoped, "R-1", 0); err == nil || !strings.Contains(err.Error(), "R-1 could be") {
		t.Fatalf("scoped actor WithRequestProject(me) R-1 = %+v, %v; want ambiguity error (not hidden personal request)", got, err)
	}
	if got, err := r.s.GetRequest(r.ctx, &scoped, "me:R-1", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("scoped actor explicit me:R-1 = %+v, %v; want ErrNotFound", got, err)
	}
}
