package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestSessionBranchHeadersAndHeartbeat(t *testing.T) {
	e, d, claudeSessID := newBundleAPIEnv(t)
	ctx := context.Background()

	// 1. Non-Claude CLI write records X-Waypoint-Branch + X-Waypoint-Repo on agent_sessions.
	agyTok, _, err := e.svc.CreateToken(ctx, e.robin, core.TokenSpec{Name: "agy", Agent: "google/antigravity"})
	if err != nil {
		t.Fatal(err)
	}
	agy := &reqClient{
		t:     t,
		base:  e.ts,
		token: agyTok,
		headers: map[string]string{
			"X-Waypoint-Machine":     "box",
			"X-Waypoint-Session":     "agy-branch-1",
			"X-Waypoint-Session-CLI": "antigravity",
			"X-Waypoint-Cwd":         "/work/app",
			"X-Waypoint-Branch":      "feat/wp-2458",
			"X-Waypoint-Repo":        "acme/app",
		},
	}
	var created core.Issue
	if code := agy.json("POST", "/api/v1/issues", map[string]any{"project": e.project.Key, "title": "Branch header check"}, &created); code != 200 && code != 201 {
		t.Fatalf("create issue as Antigravity: %d", code)
	}
	var gotBranch, gotRepo string
	var agySessID int64
	if err := d.R.QueryRow(`SELECT id, branch, repo FROM agent_sessions WHERE cli_id = 'agy-branch-1'`).Scan(&agySessID, &gotBranch, &gotRepo); err != nil {
		t.Fatal(err)
	}
	if gotBranch != "feat/wp-2458" || gotRepo != "acme/app" {
		t.Fatalf("antigravity session branch/repo = (%q, %q), want (feat/wp-2458, acme/app)", gotBranch, gotRepo)
	}

	// 2. Working session GET refreshes branch and last_seen_at (not skipped as poll path).
	if _, err := d.W.Exec(`UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, time.Now().Add(-5*time.Minute).UnixMilli(), claudeSessID); err != nil {
		t.Fatal(err)
	}
	var beforeSeen int64
	if err := d.R.QueryRow(`SELECT last_seen_at FROM agent_sessions WHERE id = ?`, claudeSessID).Scan(&beforeSeen); err != nil {
		t.Fatal(err)
	}
	e.agent.headers["X-Waypoint-Branch"] = "feat/working-get"
	e.agent.headers["X-Waypoint-Repo"] = "acme/app"
	var issuesResp struct {
		Issues []core.Issue `json:"issues"`
	}
	if code := e.agent.json("GET", "/api/v1/issues?project="+e.project.Key, nil, &issuesResp); code != http.StatusOK {
		t.Fatalf("GET issues as working Claude: %d", code)
	}
	var afterSeen int64
	if err := d.R.QueryRow(`SELECT last_seen_at, branch FROM agent_sessions WHERE id = ?`, claudeSessID).Scan(&afterSeen, &gotBranch); err != nil {
		t.Fatal(err)
	}
	if afterSeen <= beforeSeen || gotBranch != "feat/working-get" {
		t.Fatalf("working GET did not refresh session: before=%d after=%d branch=%q", beforeSeen, afterSeen, gotBranch)
	}

	// An idle session's write changes neither its state nor when it was last
	// seen, but still records where its messages are delivered (WP-2361).
	if _, err := d.W.Exec(`UPDATE agent_sessions SET state = 'idle', last_seen_at = ?, t3_thread_id = '', tmux_pane = '' WHERE id = ?`, beforeSeen, claudeSessID); err != nil {
		t.Fatal(err)
	}
	e.agent.headers["X-Waypoint-T3-Thread"] = "idle-thread-1"
	if code := e.agent.json("POST", "/api/v1/issues", map[string]any{"project": e.project.Key, "title": "Idle write"}, &created); code != 200 && code != 201 {
		t.Fatalf("create issue as idle Claude: %d", code)
	}
	delete(e.agent.headers, "X-Waypoint-T3-Thread")
	var gotState, gotThread string
	if err := d.R.QueryRow(`SELECT state, last_seen_at, t3_thread_id FROM agent_sessions WHERE id = ?`, claudeSessID).Scan(&gotState, &afterSeen, &gotThread); err != nil {
		t.Fatal(err)
	}
	if gotState != "idle" || afterSeen != beforeSeen || gotThread != "idle-thread-1" {
		t.Fatalf("idle write: state=%q seen=%d (was %d) thread=%q", gotState, afterSeen, beforeSeen, gotThread)
	}

	// 3. POST /api/v1/sessions/heartbeat updates last_seen_at and branch immediately.
	oldSeen := time.Now().Add(-4 * time.Minute).UnixMilli()
	if _, err := d.W.Exec(`UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, oldSeen, agySessID); err != nil {
		t.Fatal(err)
	}
	var hbResp struct {
		OK      bool  `json:"ok"`
		Session int64 `json:"session"`
	}
	if code := agy.json("POST", "/api/v1/sessions/heartbeat", map[string]any{
		"branch": "feat/hb-branch",
		"repo":   "acme/app",
	}, &hbResp); code != http.StatusOK || !hbResp.OK || hbResp.Session != agySessID {
		t.Fatalf("heartbeat: code=%d resp=%+v want ok=true session=%d", code, hbResp, agySessID)
	}
	if err := d.R.QueryRow(`SELECT last_seen_at, branch FROM agent_sessions WHERE id = ?`, agySessID).Scan(&afterSeen, &gotBranch); err != nil {
		t.Fatal(err)
	}
	if afterSeen <= oldSeen || gotBranch != "feat/hb-branch" {
		t.Fatalf("heartbeat did not update DB: old=%d after=%d branch=%q", oldSeen, afterSeen, gotBranch)
	}

	// 4. Non-agent (human) token is forbidden on /api/v1/sessions/heartbeat.
	if code := e.person.json("POST", "/api/v1/sessions/heartbeat", map[string]any{"branch": "main"}, nil); code != http.StatusForbidden {
		t.Fatalf("human heartbeat = %d, want 403", code)
	}

	// 5. Runner job token cannot register a CLI session or call /api/v1/sessions/heartbeat.
	yes := true
	rReg, err := e.svc.RegisterRunner(ctx, e.robin, core.RunnerRegistration{
		Name: "box-runner",
		CLIs: []core.RunnerCLI{{Name: "claude", SignedIn: &yes}},
	})
	if err != nil {
		t.Fatal(err)
	}
	rawJob, _ := json.Marshal(core.AgentJob{
		CLI:        "claude",
		Prompt:     "hi",
		Repo:       "https://git.example.com/acme/app.git",
		Permission: core.AgentEditRun,
	})
	if _, err := e.svc.EnqueueRunnerJob(ctx, core.SystemActor(), core.RunnerJobInput{
		Kind:      core.JobAgent,
		OwnerID:   e.robin.User.ID,
		ProjectID: e.project.ID,
		Input:     rawJob,
		Timeout:   600,
	}); err != nil {
		t.Fatal(err)
	}
	zero := 0.0
	work, err := e.svc.RunnerPoll(ctx, e.robin, core.RunnerPoll{Runner: rReg.ID, Wait: &zero})
	if err != nil || work.Job == nil || work.Job.Token == "" {
		t.Fatalf("RunnerPoll for job token: %v, %+v", err, work)
	}
	runnerClient := &reqClient{
		t:     t,
		base:  e.ts,
		token: work.Job.Token,
		headers: map[string]string{
			"X-Waypoint-Machine":     "runner-box",
			"X-Waypoint-Session":     "runner-should-not-register",
			"X-Waypoint-Session-CLI": "antigravity",
			"X-Waypoint-Branch":      "feat/wp-2458",
			"X-Waypoint-Repo":        "acme/app",
		},
	}
	var runnerIssue core.Issue
	if code := runnerClient.json("POST", "/api/v1/issues", map[string]any{"project": e.project.Key, "title": "From runner job"}, &runnerIssue); code != 200 && code != 201 {
		t.Fatalf("runner job create issue: %d", code)
	}
	var count int
	if err := d.R.QueryRow(`SELECT count(*) FROM agent_sessions WHERE cli_id = 'runner-should-not-register'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("runner job token registered %d CLI session rows, want 0", count)
	}
	if code := runnerClient.json("POST", "/api/v1/sessions/heartbeat", map[string]any{"branch": "feat/wp-2458"}, nil); code != http.StatusForbidden {
		t.Fatalf("runner job heartbeat = %d, want 403", code)
	}

	// 6. Audit 4743.1: Runner job token with X-Waypoint-Session pointing to an
	// existing session STILL resolves actor.Session (e.g. GET /api/v1/sessions/current
	// with no cli_id query param) without modifying last_seen_at/branch/repo.
	staleSeen := time.Now().Add(-7 * time.Minute).UnixMilli()
	if _, err := d.W.Exec(`UPDATE agent_sessions SET last_seen_at = ?, branch = 'feat/original', repo = 'acme/original', model = 'claude-opus-5-5' WHERE id = ?`, staleSeen, agySessID); err != nil {
		t.Fatal(err)
	}
	runnerExistingSess := &reqClient{
		t:     t,
		base:  e.ts,
		token: work.Job.Token,
		headers: map[string]string{
			"X-Waypoint-Machine":     "box",
			"X-Waypoint-Session":     "agy-branch-1",
			"X-Waypoint-Session-CLI": "antigravity",
			"X-Waypoint-Branch":      "feat/should-not-overwrite",
			"X-Waypoint-Repo":        "acme/should-not-overwrite",
			"X-Waypoint-Model":       "claude-haiku-5-5",
			"X-Waypoint-Effort":      "low",
		},
	}
	observed := func() (model string, n int) {
		t.Helper()
		if err := d.R.QueryRow(`SELECT model, (SELECT count(*) FROM session_observed o WHERE o.session_id = s.id) FROM agent_sessions s WHERE id = ?`, agySessID).Scan(&model, &n); err != nil {
			t.Fatal(err)
		}
		return model, n
	}
	_, observedBefore := observed()
	var curSess core.AgentSession
	if code := runnerExistingSess.json("GET", "/api/v1/sessions/current", nil, &curSess); code != http.StatusOK {
		t.Fatalf("runner job GET /api/v1/sessions/current = %d, want 200", code)
	}
	if curSess.ID != agySessID {
		t.Fatalf("runner job resolved session = %d, want %d", curSess.ID, agySessID)
	}
	var runnerIssue2 core.Issue
	if code := runnerExistingSess.json("POST", "/api/v1/issues", map[string]any{"project": e.project.Key, "title": "From runner job with existing session"}, &runnerIssue2); code != 200 && code != 201 {
		t.Fatalf("runner job create issue with existing session: %d", code)
	}
	var gotSeen int64
	if err := d.R.QueryRow(`SELECT last_seen_at, branch, repo FROM agent_sessions WHERE id = ?`, agySessID).Scan(&gotSeen, &gotBranch, &gotRepo); err != nil {
		t.Fatal(err)
	}
	if gotSeen != staleSeen || gotBranch != "feat/original" || gotRepo != "acme/original" {
		t.Fatalf("runner job mutated existing session: seen=%d (want %d) branch=%q repo=%q", gotSeen, staleSeen, gotBranch, gotRepo)
	}
	// Audit 4823.2: nor may it say which model or effort that session runs,
	// except for the session its own CLI runs.
	if model, n := observed(); model != "claude-opus-5-5" || n != observedBefore {
		t.Fatalf("runner job recorded a model on another's session: model=%q observations=%d (want claude-opus-5-5, %d)", model, n, observedBefore)
	}
	if _, err := d.W.Exec(`UPDATE agent_sessions SET runner_job = ? WHERE id = ?`, work.Job.ID, agySessID); err != nil {
		t.Fatal(err)
	}
	if code := runnerExistingSess.json("POST", "/api/v1/issues", map[string]any{"project": e.project.Key, "title": "From the job's own session"}, &runnerIssue2); code != 200 && code != 201 {
		t.Fatalf("runner job create issue from its own session: %d", code)
	}
	if model, _ := observed(); model != "claude-haiku-5-5" {
		t.Fatalf("runner job's own session model = %q, want claude-haiku-5-5", model)
	}

	// 7. Audit 4743.10: Poll endpoints (GET /api/v1/sessions/current and
	// GET /api/v1/sessions/pause) must NOT refresh last_seen_at or branch.
	pollSeen := time.Now().Add(-6 * time.Minute).UnixMilli()
	if _, err := d.W.Exec(`UPDATE agent_sessions SET last_seen_at = ?, branch = 'feat/poll-orig' WHERE id = ?`, pollSeen, claudeSessID); err != nil {
		t.Fatal(err)
	}
	e.agent.headers["X-Waypoint-Branch"] = "feat/poll-should-not-write"
	var curClaude core.AgentSession
	if code := e.agent.json("GET", "/api/v1/sessions/current", nil, &curClaude); code != http.StatusOK || curClaude.ID != claudeSessID {
		t.Fatalf("GET /api/v1/sessions/current: code=%d id=%d want %d", code, curClaude.ID, claudeSessID)
	}
	var pauseResp any
	if code := e.agent.json("GET", "/api/v1/sessions/pause", nil, &pauseResp); code != http.StatusOK {
		t.Fatalf("GET /api/v1/sessions/pause: code=%d want 200", code)
	}
	if err := d.R.QueryRow(`SELECT last_seen_at, branch FROM agent_sessions WHERE id = ?`, claudeSessID).Scan(&gotSeen, &gotBranch); err != nil {
		t.Fatal(err)
	}
	if gotSeen != pollSeen || gotBranch != "feat/poll-orig" {
		t.Fatalf("session poll endpoints mutated session: seen=%d (want %d) branch=%q (want feat/poll-orig)", gotSeen, pollSeen, gotBranch)
	}
}

// WP-2458: POST /api/v1/sessions/heartbeat does not revive an explicitly ended
// non-Claude session, while a brand-new non-Claude session whose first request
// is /api/v1/sessions/heartbeat is registered with branch and repo in one step.
func TestNonClaudeHeartbeatEndedNotRevivedAndNewSessionRegistered(t *testing.T) {
	e, d, _ := newBundleAPIEnv(t)
	ctx := context.Background()

	agyTok, _, err := e.svc.CreateToken(ctx, e.robin, core.TokenSpec{Name: "agy-hb", Agent: "google/antigravity"})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Brand-new non-Claude session whose first request is POST /api/v1/sessions/heartbeat.
	freshClient := &reqClient{
		t:     t,
		base:  e.ts,
		token: agyTok,
		headers: map[string]string{
			"X-Waypoint-Machine":     "box",
			"X-Waypoint-Session":     "agy-first-hb",
			"X-Waypoint-Session-CLI": "antigravity",
			"X-Waypoint-Cwd":         "/work/app",
			"X-Waypoint-Branch":      "feat/header-branch",
			"X-Waypoint-Repo":        "acme/header-repo",
		},
	}
	var hbResp struct {
		OK      bool  `json:"ok"`
		Session int64 `json:"session"`
	}
	if code := freshClient.json("POST", "/api/v1/sessions/heartbeat", map[string]any{
		"branch": "feat/first-hb",
		"repo":   "acme/app",
	}, &hbResp); code != http.StatusOK || !hbResp.OK || hbResp.Session == 0 {
		t.Fatalf("first heartbeat for new non-Claude session: code=%d resp=%+v", code, hbResp)
	}
	var state, branch, repo string
	var endedAt *int64
	if err := d.R.QueryRow(`SELECT state, ended_at, branch, repo FROM agent_sessions WHERE id = ?`, hbResp.Session).
		Scan(&state, &endedAt, &branch, &repo); err != nil {
		t.Fatal(err)
	}
	if state != core.SessionWorking || endedAt != nil || branch != "feat/first-hb" || repo != "acme/app" {
		t.Fatalf("new session row = (state=%q ended=%v branch=%q repo=%q), want (working, nil, feat/first-hb, acme/app)",
			state, endedAt, branch, repo)
	}

	// 2. Explicitly end that non-Claude session; a subsequent heartbeat must NOT revive it.
	endedMS := time.Now().Add(-2 * time.Minute).UnixMilli()
	if _, err := d.W.Exec(`UPDATE agent_sessions SET state = 'ended', ended_at = ?, last_seen_at = ? WHERE id = ?`, endedMS, endedMS, hbResp.Session); err != nil {
		t.Fatal(err)
	}
	var afterHB struct {
		OK      bool  `json:"ok"`
		Session int64 `json:"session"`
	}
	if code := freshClient.json("POST", "/api/v1/sessions/heartbeat", map[string]any{
		"branch": "feat/should-not-revive",
		"repo":   "acme/other",
	}, &afterHB); code != http.StatusOK {
		t.Fatalf("heartbeat on ended non-Claude session: code=%d", code)
	}
	var lastSeen int64
	if err := d.R.QueryRow(`SELECT state, ended_at, last_seen_at, branch, repo FROM agent_sessions WHERE id = ?`, hbResp.Session).
		Scan(&state, &endedAt, &lastSeen, &branch, &repo); err != nil {
		t.Fatal(err)
	}
	if state != core.SessionEnded || endedAt == nil || *endedAt != endedMS || lastSeen != endedMS || branch != "feat/first-hb" || repo != "acme/app" {
		t.Fatalf("ended non-Claude session was revived by heartbeat: state=%q ended=%v seen=%d (want %d) branch=%q repo=%q",
			state, endedAt, lastSeen, endedMS, branch, repo)
	}
}

// Audit 4742.23: a heartbeat is scoped to the caller. A second user sending the
// first user's session id and machine neither touches the first user's row nor
// gets a response naming it.
func TestHeartbeatIsolatedBetweenUsers(t *testing.T) {
	e, d, _ := newBundleAPIEnv(t)
	ctx := context.Background()

	robinTok, _, err := e.svc.CreateToken(ctx, e.robin, core.TokenSpec{Name: "agy-a", Agent: "google/antigravity"})
	if err != nil {
		t.Fatal(err)
	}
	hdr := func() map[string]string {
		return map[string]string{
			"X-Waypoint-Machine":     "box",
			"X-Waypoint-Session":     "shared-cli-id",
			"X-Waypoint-Session-CLI": "antigravity",
			"X-Waypoint-Cwd":         "/work/app",
		}
	}
	robinC := &reqClient{t: t, base: e.ts, token: robinTok, headers: hdr()}
	var a struct {
		OK      bool  `json:"ok"`
		Session int64 `json:"session"`
	}
	if code := robinC.json("POST", "/api/v1/sessions/heartbeat", map[string]any{"branch": "feat/a", "repo": "acme/app"}, &a); code != http.StatusOK || a.Session == 0 {
		t.Fatalf("owner heartbeat: code=%d resp=%+v", code, a)
	}
	staleSeen := time.Now().Add(-8 * time.Minute).UnixMilli()
	if _, err := d.W.Exec(`UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, staleSeen, a.Session); err != nil {
		t.Fatal(err)
	}

	casey, err := e.svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{
		Username: "casey", Email: "casey@example.com", Password: "correct horse battery",
	})
	if err != nil {
		t.Fatal(err)
	}
	caseyTok, _, err := e.svc.CreateToken(ctx, &core.Actor{User: casey}, core.TokenSpec{Name: "agy-b", Agent: "google/antigravity"})
	if err != nil {
		t.Fatal(err)
	}
	caseyC := &reqClient{t: t, base: e.ts, token: caseyTok, headers: hdr()}
	var b struct {
		OK      bool  `json:"ok"`
		Session int64 `json:"session"`
	}
	if code := caseyC.json("POST", "/api/v1/sessions/heartbeat", map[string]any{"branch": "feat/b", "repo": "other/repo"}, &b); code != http.StatusOK {
		t.Fatalf("second user heartbeat: code=%d", code)
	}
	if b.Session == a.Session {
		t.Fatalf("second user's heartbeat resolved the first user's session %d", a.Session)
	}
	var gotSeen, owner int64
	var gotBranch, gotRepo string
	if err := d.R.QueryRow(`SELECT last_seen_at, branch, repo, user_id FROM agent_sessions WHERE id = ?`, a.Session).Scan(&gotSeen, &gotBranch, &gotRepo, &owner); err != nil {
		t.Fatal(err)
	}
	if gotSeen != staleSeen || gotBranch != "feat/a" || gotRepo != "acme/app" || owner != e.robin.User.ID {
		t.Fatalf("first user's session was touched by another user: seen=%d (want %d) branch=%q repo=%q owner=%d", gotSeen, staleSeen, gotBranch, gotRepo, owner)
	}
	var theirs int64
	if err := d.R.QueryRow(`SELECT user_id FROM agent_sessions WHERE id = ?`, b.Session).Scan(&theirs); err != nil || theirs != casey.ID {
		t.Fatalf("second user's session owner = %d (err %v), want %d", theirs, err, casey.ID)
	}
}

// Audit 4742.24: a heartbeat that names no session it may register (a Claude
// header, or an unknown id) is refused with 400 and registers nothing.
func TestHeartbeatWithoutSessionIs400(t *testing.T) {
	e, d, _ := newBundleAPIEnv(t)
	ctx := context.Background()
	tok, _, err := e.svc.CreateToken(ctx, e.robin, core.TokenSpec{Name: "claude-hb", Agent: "anthropic/claude-code"})
	if err != nil {
		t.Fatal(err)
	}
	for name, headers := range map[string]map[string]string{
		"claude header with an unknown session": {"X-Waypoint-Machine": "box", "X-Waypoint-Session": "never-registered", "X-Waypoint-Session-CLI": "claude"},
		"no session header":                     {"X-Waypoint-Machine": "box"},
	} {
		c := &reqClient{t: t, base: e.ts, token: tok, headers: headers}
		var before, after int
		if err := d.R.QueryRow(`SELECT count(*) FROM agent_sessions`).Scan(&before); err != nil {
			t.Fatal(err)
		}
		if code := c.json("POST", "/api/v1/sessions/heartbeat", map[string]any{"branch": "feat/x", "repo": "acme/app"}, nil); code != http.StatusBadRequest {
			t.Fatalf("%s: heartbeat = %d, want 400", name, code)
		}
		if err := d.R.QueryRow(`SELECT count(*) FROM agent_sessions`).Scan(&after); err != nil {
			t.Fatal(err)
		}
		if after != before {
			t.Fatalf("%s: heartbeat registered a session (%d -> %d rows)", name, before, after)
		}
	}
}
