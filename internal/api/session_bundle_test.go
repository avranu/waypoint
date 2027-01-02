package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/db"
)

func newBundleAPIEnv(t *testing.T) (*reqEnv, *db.DB, int64) {
	t.Helper()
	ts, svc, d := setupServerDB(t, nil)
	ctx := context.Background()
	u, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{
		Username: "robin", Email: "j@example.com", Password: "correct horse battery", IsAdmin: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	robin := &core.Actor{User: u}
	name := "Acme"
	p, err := svc.CreateProject(ctx, robin, core.ProjectInput{Name: &name})
	if err != nil {
		t.Fatal(err)
	}
	human, _, _ := svc.CreateAPIToken(ctx, robin, "person", false, 0)
	agentTok, _, err := svc.CreateToken(ctx, robin, core.TokenSpec{Name: "agent", Agent: "anthropic/claude-code"})
	if err != nil {
		t.Fatal(err)
	}
	e := &reqEnv{
		t:       t,
		ts:      ts.URL,
		svc:     svc,
		robin:   robin,
		project: p,
		person:  &reqClient{t: t, base: ts.URL, token: human},
		agent:   &reqClient{t: t, base: ts.URL, token: agentTok, headers: map[string]string{"X-Waypoint-Machine": "box"}},
	}
	var res core.HookResult
	if code := e.agent.json("POST", "/api/v1/sessions/hook", map[string]any{"events": []map[string]any{
		{"event": "SessionStart", "session_id": "cli-1", "machine": "box", "cwd": "/work/app", "repo": "acme/app", "branch": "main", "model": "claude-opus-5"},
		{"event": "UserPromptSubmit", "session_id": "cli-1", "machine": "box", "cwd": "/work/app", "prompt": "do it", "title": "Doing it"},
	}}, &res); code != 200 || res.Session == 0 {
		t.Fatalf("hook: %d %+v", code, res)
	}
	e.agent.headers["X-Waypoint-Session"] = "cli-1"
	return e, d, res.Session
}

func seedSessionMessage(t *testing.T, d *db.DB, sessionID int64, stepKey, body string, passive bool) int64 {
	t.Helper()
	p := 0
	if passive {
		p = 1
	}
	res, err := d.W.Exec(
		`INSERT INTO session_messages(session_id, body, step_key, state, created_at, passive) VALUES (?, ?, ?, 'queued', ?, ?)`,
		sessionID, body, stepKey, time.Now().UnixMilli(), p,
	)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func TestSessionBundleRoutesAndAck(t *testing.T) {
	e, d, sessID := newBundleAPIEnv(t)
	ctx := context.Background()

	var created core.Request
	if code := e.agent.json("POST", "/api/v1/requests", map[string]any{
		"project": e.project.Key,
		"kind":    "action",
		"title":   "Approve staging cutover",
		"body":    "Flip DNS to staging-2.",
	}, &created); code != 200 {
		t.Fatalf("create request: %d", code)
	}
	if _, err := e.svc.DecideRequest(ctx, e.robin, created.Ref, core.RequestDecision{Decision: "done", Note: "approved"}); err != nil {
		t.Fatal(err)
	}
	msgID := seedSessionMessage(t, d, sessID, "babysit:1:gave_up", "Waypoint gave up babysitting acme/app#7.", false)

	var b core.SessionBundle
	if code := e.agent.json("POST", "/api/v1/sessions/bundle", map[string]any{"room": 4000}, &b); code != 200 {
		t.Fatalf("bundle: %d", code)
	}
	if len(b.RequestIDs) != 1 || b.RequestIDs[0] != created.ID || len(b.MessageIDs) != 1 || b.MessageIDs[0] != msgID {
		t.Fatalf("bundle IDs = reqs:%v msgs:%v, want [%d] [%d]", b.RequestIDs, b.MessageIDs, created.ID, msgID)
	}
	if !strings.Contains(b.Text, "Approve staging cutover") || !strings.Contains(b.Text, "Waypoint gave up babysitting") {
		t.Fatalf("bundle text missing items:\n%s", b.Text)
	}

	// Ack enforces the 50-item cap on both requests and messages.
	many := make([]int64, 51)
	if code, _ := e.agent.do("POST", "/api/v1/sessions/bundle/ack", map[string]any{"requests": many}); code != 400 {
		t.Errorf("bundle/ack 51 requests = %d, want 400", code)
	}
	if code, _ := e.agent.do("POST", "/api/v1/sessions/bundle/ack", map[string]any{"messages": many}); code != 400 {
		t.Errorf("bundle/ack 51 messages = %d, want 400", code)
	}

	// Ack delivers both and leaves the next bundle empty.
	if code, body := e.agent.do("POST", "/api/v1/sessions/bundle/ack", map[string]any{
		"requests": b.RequestIDs,
		"messages": b.MessageIDs,
	}); code != 204 {
		t.Fatalf("bundle/ack: %d %s", code, body)
	}
	var after core.SessionBundle
	if code := e.agent.json("POST", "/api/v1/sessions/bundle", map[string]any{}, &after); code != 200 {
		t.Fatalf("bundle after ack: %d", code)
	}
	if !after.Empty() {
		t.Fatalf("expected empty bundle after ack, got %+v", after)
	}
}

func TestSessionOutstandingWithMessagesFindingsOnlyAndTold(t *testing.T) {
	e, d, sessID := newBundleAPIEnv(t)
	ctx := context.Background()

	var created core.Request
	if code := e.agent.json("POST", "/api/v1/requests", map[string]any{
		"project": e.project.Key,
		"kind":    "action",
		"title":   "Run smoke check",
	}, &created); code != 200 {
		t.Fatalf("create request: %d", code)
	}
	if _, err := e.svc.DecideRequest(ctx, e.robin, created.Ref, core.RequestDecision{Decision: "done"}); err != nil {
		t.Fatal(err)
	}
	msgID := seedSessionMessage(t, d, sessID, "babysit:2:gave_up", "CI failed on acme/app#9.", false)

	// Old client ({}) gets decisions only, never messages.
	var oldOut core.SessionOutstanding
	if code := e.agent.json("POST", "/api/v1/sessions/outstanding", map[string]any{}, &oldOut); code != 200 {
		t.Fatalf("outstanding {}: %d", code)
	}
	if len(oldOut.RequestIDs) != 1 || len(oldOut.MessageIDs) != 0 {
		t.Fatalf("old client outstanding = reqs:%v msgs:%v, want 1 req 0 msgs", oldOut.RequestIDs, oldOut.MessageIDs)
	}

	// Parallel hook that already claimed the bundle sends findings_only:true and gets neither decisions nor messages.
	var findOnly core.SessionOutstanding
	if code := e.agent.json("POST", "/api/v1/sessions/outstanding", map[string]any{"findings_only": true}, &findOnly); code != 200 {
		t.Fatalf("outstanding findings_only: %d", code)
	}
	if len(findOnly.RequestIDs) != 0 || len(findOnly.MessageIDs) != 0 {
		t.Fatalf("findings_only leaked decisions/messages: %+v", findOnly)
	}

	// Tight room bounds what /outstanding includes so hooks with existing context fit.
	var tight core.SessionOutstanding
	if code := e.agent.json("POST", "/api/v1/sessions/outstanding", map[string]any{"with_messages": true, "room": 100}, &tight); code != 200 {
		t.Fatalf("outstanding tight room=100: %d", code)
	}
	if len(tight.Lines) > 100 || len(tight.MessageIDs) != 0 {
		t.Fatalf("outstanding ignored room=100: len=%d reqs=%v msgs=%v", len(tight.Lines), tight.RequestIDs, tight.MessageIDs)
	}
	var tiny core.SessionOutstanding
	if code := e.agent.json("POST", "/api/v1/sessions/outstanding", map[string]any{"with_messages": true, "room": 20}, &tiny); code != 200 {
		t.Fatalf("outstanding tiny room=20: %d", code)
	}
	if !tiny.Empty() {
		t.Fatalf("outstanding ignored room=20: %+v", tiny)
	}

	// New wait hook (with_messages:true) gets both decisions and messages.
	var bundled core.SessionOutstanding
	if code := e.agent.json("POST", "/api/v1/sessions/outstanding", map[string]any{"with_messages": true}, &bundled); code != 200 {
		t.Fatalf("outstanding with_messages: %d", code)
	}
	if len(bundled.RequestIDs) != 1 || bundled.RequestIDs[0] != created.ID || len(bundled.MessageIDs) != 1 || bundled.MessageIDs[0] != msgID {
		t.Fatalf("with_messages outstanding = reqs:%v msgs:%v", bundled.RequestIDs, bundled.MessageIDs)
	}

	// /outstanding/told marks both requests and messages delivered.
	if code, body := e.agent.do("POST", "/api/v1/sessions/outstanding/told", map[string]any{
		"requests": bundled.RequestIDs,
		"messages": bundled.MessageIDs,
	}); code != 204 {
		t.Fatalf("outstanding/told: %d %s", code, body)
	}
	var after core.SessionOutstanding
	if code := e.agent.json("POST", "/api/v1/sessions/outstanding", map[string]any{"with_messages": true}, &after); code != 200 {
		t.Fatalf("outstanding after told: %d", code)
	}
	if !after.Empty() {
		t.Fatalf("expected empty outstanding after told, got %+v", after)
	}
}

func TestUnregisteredSessionBundleRoutesNotCountedAsDrop(t *testing.T) {
	ts, svc := setup(t)
	ctx := context.Background()
	u, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{
		Username: "robin", Email: "robin@example.com", Password: "correct-horse-battery", IsAdmin: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	robin := &core.Actor{User: u}
	tok, _, _ := svc.CreateAPIToken(ctx, robin, "robin", false, 0)
	c := &client{
		t:     t,
		base:  ts.URL,
		http:  &http.Client{Transport: headerTransport{"X-Waypoint-Machine": "box", "X-Waypoint-Session": "ghost-bundle"}},
		token: tok,
	}
	if code, body := c.do("POST", "/api/v1/sessions/bundle", map[string]any{"room": 4000}); code != 200 {
		t.Fatalf("bundle unknown session: %d %s", code, body)
	}
	if code, body := c.do("POST", "/api/v1/sessions/bundle/ack", map[string]any{"requests": []int64{1}, "messages": []int64{1}}); code != 204 {
		t.Fatalf("bundle/ack unknown session: %d %s", code, body)
	}
	ds, err := svc.HookDrops(ctx, robin)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range ds {
		if d.Reason == core.DropUnregisteredWrite && d.Dropped > 0 {
			t.Fatalf("bundle routes from unknown session counted as unregistered write: %+v", d)
		}
	}
}

func TestSessionPollRoutesDoNotReviveOrCreateNonClaudeSession(t *testing.T) {
	ts, svc, d := setupServerDB(t, nil)
	ctx := context.Background()
	u, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{
		Username: "robin", Email: "robin@example.com", Password: "correct-horse-battery", IsAdmin: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	robin := &core.Actor{User: u}
	agentTok, _, err := svc.CreateToken(ctx, robin, core.TokenSpec{Name: "agy", Agent: "google/antigravity"})
	if err != nil {
		t.Fatal(err)
	}
	ag := &reqClient{
		t:     t,
		base:  ts.URL,
		token: agentTok,
		headers: map[string]string{
			"X-Waypoint-Machine":     "chiron",
			"X-Waypoint-Session":     "ag-stopped-1",
			"X-Waypoint-Session-CLI": "antigravity",
			"X-Waypoint-Cwd":         "/work/app",
		},
	}

	// Register and stop the session via hooks so its stored state is 'idle'.
	var hookRes core.HookResult
	if code := ag.json("POST", "/api/v1/sessions/hook", map[string]any{"events": []map[string]any{
		{"event": "SessionStart", "session_id": "ag-stopped-1", "machine": "chiron", "cli": "antigravity", "cwd": "/work/app"},
		{"event": "Stop", "session_id": "ag-stopped-1", "machine": "chiron", "cli": "antigravity", "cwd": "/work/app"},
	}}, &hookRes); code != 200 || hookRes.Session == 0 {
		t.Fatalf("hook start+stop: %d %+v", code, hookRes)
	}

	// Polling bundle, outstanding, or pulse after Stop must not revive the idle session.
	if code, body := ag.do("POST", "/api/v1/sessions/bundle", map[string]any{"room": 4000}); code != 200 {
		t.Fatalf("bundle: %d %s", code, body)
	}
	if code, body := ag.do("POST", "/api/v1/sessions/outstanding", map[string]any{"with_messages": true}); code != 200 {
		t.Fatalf("outstanding: %d %s", code, body)
	}
	if code, body := ag.do("POST", "/api/v1/sessions/pulse", map[string]any{"machine": "chiron"}); code != 200 {
		t.Fatalf("pulse: %d %s", code, body)
	}

	var state string
	if err := d.R.QueryRow(`SELECT state FROM agent_sessions WHERE id = ?`, hookRes.Session).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != core.SessionIdle {
		t.Fatalf("stopped non-Claude session revived by poll route: state = %q, want %q", state, core.SessionIdle)
	}

	// Poll routes from an unregistered non-Claude session must not create a phantom row.
	ag.headers["X-Waypoint-Session"] = "ag-phantom-1"
	if code, body := ag.do("POST", "/api/v1/sessions/bundle", map[string]any{"room": 4000}); code != 200 {
		t.Fatalf("phantom bundle: %d %s", code, body)
	}
	if code, body := ag.do("POST", "/api/v1/sessions/pulse", map[string]any{"machine": "chiron"}); code != 200 {
		t.Fatalf("phantom pulse: %d %s", code, body)
	}
	var count int
	if err := d.R.QueryRow(`SELECT count(*) FROM agent_sessions WHERE cli_id = 'ag-phantom-1'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("poll routes created %d phantom agent_sessions rows, want 0", count)
	}
	// Poll routes (including /pulse) must not record unregistered_session/api drops.
	ds, err := svc.HookDrops(ctx, robin)
	if err != nil {
		t.Fatal(err)
	}
	for _, drop := range ds {
		if drop.Reason == core.DropUnregisteredWrite && drop.Dropped > 0 {
			t.Fatalf("poll routes from unknown session counted as unregistered write: %+v", drop)
		}
	}
}
