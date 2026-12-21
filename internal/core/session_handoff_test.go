package core

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSessionHandoffPersistsOnPauseAndInjectsOnResume(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "App", "")
	tok, _, err := e.s.CreateToken(e.ctx, e.admin, TokenSpec{Name: "opus", Agent: "anthropic/claude-opus-5-5"})
	if err != nil {
		t.Fatal(err)
	}
	ag, err := e.s.TokenActor(e.ctx, tok)
	if err != nil {
		t.Fatal(err)
	}

	task := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Build deterministic handoff", Agent: "claude"})
	related := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Companion task", Agent: "claude"})
	if err := e.s.AddRelation(e.ctx, e.admin, task.Key, "blocks", related.Key); err != nil {
		t.Fatal(err)
	}

	// Linked decision note.
	dec, err := e.s.CreateDesign(e.ctx, e.admin, DesignInput{
		Project: ptr(p.Key), Kind: ptr("decision"), Title: ptr("Deterministic cross-session state"), Body: ptr("No transcripts sent to LLMs."),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AddItemLink(e.ctx, e.admin, LinkInput{From: LinkEnd{Type: KDesign, ID: dec.ID}, To: LinkEnd{Type: KIssue, Key: task.Key}, Rel: "relates"}); err != nil {
		t.Fatal(err)
	}

	// Start a session with branch + worktree + work_state uncommitted files.
	sess := sessionAgent(t, e, ag, "cli-handoff-1", "/work/wt-handoff", func(h *HookEvent) {
		h.Branch = "feat/handoff-state"
		h.Repo = "acme/app"
		h.Worktree = true
	})
	if _, err := e.s.AgentNext(e.ctx, sess, AgentQuery{Project: p.Key}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.SessionHook(e.ctx, sess, []HookEvent{hook("m1", "cli-handoff-1", "Stop", func(h *HookEvent) {
		h.Cwd = "/work/wt-handoff"
		h.Branch = "feat/handoff-state"
		h.Repo = "acme/app"
		h.Checkouts = []HookCheckout{{
			Top:       "/work/wt-handoff",
			Branch:    "feat/handoff-state",
			Files:     []string{"M internal/core/session_handoff.go", "A cmd/wp/session_state.go"},
			FileCount: 2,
			Unpushed:  1,
		}}
	})}); err != nil {
		t.Fatal(err)
	}

	// Attach a forge, PR, external link, code audit, and open + fixed findings.
	now := e.s.nowMS()
	var forgeID int64
	if err := e.s.db.W.QueryRowContext(e.ctx,
		`INSERT INTO forges(name, kind, base_url, created_at) VALUES ('gh', 'github', 'https://git.example.test', ?) RETURNING id`,
		now).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', ?)`, p.ID, forgeID, now); err != nil {
		t.Fatal(err)
	}
	var prID int64
	if err := e.s.db.W.QueryRowContext(e.ctx,
		`INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha, state, ci_state, gate_state, created_at, updated_at)
		 VALUES (?, 'acme/app', 42, 'Handoff PR', 'opus', 'https://git.example.test/acme/app/pull/42', 'main', 'feat/handoff-state', 'abc123456789', 'open', 'pass', 'needs_review', ?, ?) RETURNING id`,
		forgeID, now, now).Scan(&prID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO external_links(issue_id, kind, url, repo, number, title, state, created_at)
		 VALUES (?, 'pull', 'https://git.example.test/acme/app/pull/42', 'acme/app', 42, 'Handoff PR', 'open', ?)`,
		task.ID, now); err != nil {
		t.Fatal(err)
	}
	var auditID int64
	if err := e.s.db.W.QueryRowContext(e.ctx,
		`INSERT INTO code_audits(project_id, forge_id, repo, target, pr_id, pr_number, status, model, owner_id, created_at)
		 VALUES (?, ?, 'acme/app', 'pr', ?, 42, 'done', 'claude-sonnet-5-5', ?, ?) RETURNING id`,
		p.ID, forgeID, prID, e.admin.ID(), now).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, state) VALUES
		 (?, 1, 'Low open nit', 'cmd/wp/session_state.go', 10, 'low', 'open'),
		 (?, 2, 'High open bug', 'internal/core/session_handoff.go', 99, 'high', 'open'),
		 (?, 3, 'Already fixed issue', 'internal/core/agentwork.go', 12, 'critical', 'fixed')`,
		auditID, auditID, auditID); err != nil {
		t.Fatal(err)
	}

	// Record tree-matched test_evidence.
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO test_evidence(project_id, issue_id, repo, sha, tree, outcome, line, runs, created_at, updated_at)
		 VALUES (?, ?, 'acme/app', 'abc123456789', 'treehash1234', 'pass', '3 packages passed (go test)', '[{"command":"go test ./internal/core"}]', ?, ?)`,
		p.ID, task.ID, now, now); err != nil {
		t.Fatal(err)
	}

	// Persist tree/head via SaveSessionHandoff on-demand.
	saved, err := e.s.SaveSessionHandoff(e.ctx, sess, SessionHandoffInput{
		IssueKey: task.Key,
		Checkout: &HandoffCheckout{
			Repo:      "acme/app",
			Branch:    "feat/handoff-state",
			Worktree:  "/work/wt-handoff",
			HeadSHA:   "abc123456789",
			TreeHash:  "treehash1234",
			Files:     []string{"M internal/core/session_handoff.go", "A cmd/wp/session_state.go"},
			FileCount: 2,
			Unpushed:  1,
		},
	})
	if err != nil {
		t.Fatalf("SaveSessionHandoff: %v", err)
	}
	if saved.ID == 0 || saved.TestEvidence == nil || !saved.TestEvidence.TreeMatched {
		t.Fatalf("expected tree-matched test_evidence in saved state: %+v", saved)
	}
	if len(saved.OpenFindings) != 2 || saved.OpenFindings[0].Severity != "high" || saved.OpenFindings[1].Severity != "low" {
		t.Fatalf("expected 2 open findings sorted high then low (excluding fixed), got: %+v", saved.OpenFindings)
	}

	// Pause must persist a "pause" snapshot.
	if _, err := e.s.AgentPause(e.ctx, sess, task.Key, ""); err != nil {
		t.Fatalf("AgentPause: %v", err)
	}
	afterPause, err := e.s.LatestSessionHandoff(e.ctx, sess, task.Key)
	if err != nil || afterPause == nil || afterPause.Trigger != HandoffTriggerPause {
		t.Fatalf("expected persisted pause handoff, got %+v err=%v", afterPause, err)
	}

	// Resume must inject the compact deterministic handoff state into its response
	// and persist a "resume" snapshot.
	msg, err := e.s.AgentResume(e.ctx, sess, task.Key, "")
	if err != nil {
		t.Fatalf("AgentResume: %v", err)
	}
	if !strings.HasPrefix(msg, task.Key+" resumed.") {
		t.Errorf("AgentResume should start with %q, got:\n%s", task.Key+" resumed.", msg)
	}
	for _, want := range []string{
		"Session handoff (" + task.Key + ", resume):",
		"branch=feat/handoff-state",
		"worktree=/work/wt-handoff",
		"PR: #42 (open)",
		"ci=pass",
		"audit=done(claude-sonnet-5-5)",
		"Open findings (2):",
		fmt.Sprintf("[high] %d.2 internal/core/session_handoff.go:99 High open bug", auditID),
		"Tests: pass (tree-matched tree=treehas): 3 packages passed (go test)",
		"Uncommitted (2): M internal/core/session_handoff.go, A cmd/wp/session_state.go",
		"Linked tasks: " + related.Key,
		"Decisions:",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("AgentResume output missing %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "Already fixed issue") {
		t.Errorf("AgentResume leaked fixed finding:\n%s", msg)
	}
	if len(msg) > SessionHandoffMaxChars+64 {
		t.Errorf("AgentResume output exceeded token budget: len=%d", len(msg))
	}
	afterResume, err := e.s.LatestSessionHandoff(e.ctx, sess, task.Key)
	if err != nil || afterResume == nil || afterResume.Trigger != HandoffTriggerResume {
		t.Fatalf("expected persisted resume handoff, got %+v err=%v", afterResume, err)
	}
}

func TestSessionHandoffPersistsOnReleaseAndLapsedClaim(t *testing.T) {
	e := newEnv(t)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	e.s.SetClock(func() time.Time { return now })

	p := e.project(e.admin, "App", "")
	tok, _, err := e.s.CreateToken(e.ctx, e.admin, TokenSpec{Name: "opus", Agent: "anthropic/claude-opus-5-5"})
	if err != nil {
		t.Fatal(err)
	}
	ag, err := e.s.TokenActor(e.ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	task := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Release and lapse handoff", Agent: "claude"})

	sess1 := sessionAgent(t, e, ag, "cli-rel-1", "/work/rel-1", func(h *HookEvent) {
		h.Branch = "feat/rel-1"
		h.Repo = "acme/app"
	})
	if _, err := e.s.AgentNext(e.ctx, sess1, AgentQuery{Project: p.Key}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.SaveSessionHandoff(e.ctx, sess1, SessionHandoffInput{
		IssueKey: task.Key,
		Checkout: &HandoffCheckout{
			Branch:    "feat/rel-1",
			Worktree:  "/work/rel-1",
			Files:     []string{"M a.go"},
			FileCount: 1,
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Release persists a "release" handoff snapshot.
	if _, err := e.s.AgentRelease(e.ctx, sess1, task.Key, ReleaseInput{Comment: "pausing work"}); err != nil {
		t.Fatalf("AgentRelease: %v", err)
	}
	relSnap, err := e.s.LatestSessionHandoff(e.ctx, e.admin, task.Key)
	if err != nil || relSnap == nil || relSnap.Trigger != HandoffTriggerRelease || relSnap.Branch != "feat/rel-1" {
		t.Fatalf("expected release snapshot with branch feat/rel-1, got %+v err=%v", relSnap, err)
	}

	// Take again in session 2, advance clock past ClaimLease, run expireRuns -> "lapsed" snapshot persisted.
	sess2 := sessionAgent(t, e, ag, "cli-lap-2", "/work/lap-2", func(h *HookEvent) {
		h.Branch = "feat/lap-2"
		h.Repo = "acme/app"
	})
	if _, err := e.s.AgentTake(e.ctx, sess2, task.Key, ""); err != nil {
		t.Fatalf("AgentTake: %v", err)
	}
	now = now.Add(ClaimLease + 5*time.Minute)
	if err := e.s.expireRuns(e.ctx); err != nil {
		t.Fatalf("expireRuns: %v", err)
	}
	lapsedSnap, err := e.s.LatestSessionHandoff(e.ctx, e.admin, task.Key)
	if err != nil || lapsedSnap == nil || lapsedSnap.Trigger != HandoffTriggerLapsed || lapsedSnap.Branch != "feat/lap-2" {
		t.Fatalf("expected lapsed snapshot with branch feat/lap-2, got %+v err=%v", lapsedSnap, err)
	}

	// Resuming after lapse on feat/lap-2 must NOT carry stale uncommitted files
	// or TreeHash from the earlier feat/rel-1 checkout.
	msg, err := e.s.AgentResume(e.ctx, sess2, task.Key, "")
	if err != nil {
		t.Fatalf("AgentResume after lapse: %v", err)
	}
	if !strings.Contains(msg, "branch=feat/lap-2") {
		t.Errorf("resumed message after lapse missing feat/lap-2:\n%s", msg)
	}
	if strings.Contains(msg, "M a.go") {
		t.Errorf("resumed message on feat/lap-2 leaked stale uncommitted file from feat/rel-1:\n%s", msg)
	}
}

func TestSessionHandoffReviewRegressions(t *testing.T) {
	e := newEnv(t)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	e.s.SetClock(func() time.Time { return now })

	pub := e.project(e.admin, "Public", "")
	priv := e.project(e.admin, "Private", "")
	viewer, err := e.s.CreateUser(e.ctx, SystemActor(), CreateUserInput{
		Username: "viewer1", Email: "v1@example.com", Password: "correct-horse-battery",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetMember(e.ctx, e.admin, pub.Key, viewer.Username, "editor"); err != nil {
		t.Fatal(err)
	}
	viewerActor := &Actor{User: viewer}

	tok, _, err := e.s.CreateToken(e.ctx, e.admin, TokenSpec{Name: "opus", Agent: "anthropic/claude-opus-5-5"})
	if err != nil {
		t.Fatal(err)
	}
	ag, err := e.s.TokenActor(e.ctx, tok)
	if err != nil {
		t.Fatal(err)
	}

	taskA := e.issue(e.admin, IssueInput{Project: pub.Key, Title: "Task A", Agent: "claude"})
	taskB := e.issue(e.admin, IssueInput{Project: pub.Key, Title: "Task B", Agent: "claude"})
	privTask := e.issue(e.admin, IssueInput{Project: priv.Key, Title: "Private Task", Agent: "claude"})
	if err := e.s.AddRelation(e.ctx, e.admin, taskA.Key, "relates", privTask.Key); err != nil {
		t.Fatal(err)
	}
	privDec, err := e.s.CreateDesign(e.ctx, e.admin, DesignInput{
		Project: ptr(priv.Key), Kind: ptr("decision"), Title: ptr("Private ADR"), Body: ptr("secret"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AddItemLink(e.ctx, e.admin, LinkInput{From: LinkEnd{Type: KDesign, ID: privDec.ID}, To: LinkEnd{Type: KIssue, Key: taskA.Key}, Rel: "relates"}); err != nil {
		t.Fatal(err)
	}

	// 1. Clean Stop work_state after dirty snapshot clears Uncommitted/Unpushed
	// and invalidates stale TreeHash so old test_evidence is NOT tree-matched.
	sessA := sessionAgent(t, e, ag, "cli-reg-a", "/work/reg-a", func(h *HookEvent) {
		h.Branch = "feat/reg-a"
		h.Repo = "acme/app"
	})
	if _, err := e.s.AgentTake(e.ctx, sessA, taskA.Key, ""); err != nil {
		t.Fatal(err)
	}
	nowMS := e.s.nowMS()
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO test_evidence(project_id, issue_id, repo, sha, tree, outcome, line, runs, created_at, updated_at)
		 VALUES (?, ?, 'acme/app', 'sha-a1', 'tree-a1', 'pass', 'all passed', '[]', ?, ?)`,
		pub.ID, taskA.ID, nowMS, nowMS); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.SaveSessionHandoff(e.ctx, sessA, SessionHandoffInput{
		IssueKey: taskA.Key,
		Checkout: &HandoffCheckout{
			Repo: "acme/app", Branch: "feat/reg-a", Worktree: "/work/reg-a",
			HeadSHA: "sha-a1", TreeHash: "tree-a1", Files: []string{"M dirty.go"}, FileCount: 1, Unpushed: 1, HasStatus: true,
		},
	}); err != nil {
		t.Fatal(err)
	}
	// Clean commit & push reported by Stop hook.
	if _, err := e.s.SessionHook(e.ctx, sessA, []HookEvent{hook("m1", "cli-reg-a", "Stop", func(h *HookEvent) {
		h.Cwd = "/work/reg-a"
		h.Branch = "feat/reg-a"
		h.Repo = "acme/app"
		h.Checkouts = []HookCheckout{{Top: "/work/reg-a", Branch: "feat/reg-a", FileCount: 0, Unpushed: 0}}
	})}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AgentPause(e.ctx, sessA, taskA.Key, ""); err != nil {
		t.Fatal(err)
	}
	pausedSnap, err := e.s.LatestSessionHandoff(e.ctx, sessA, taskA.Key)
	if err != nil || pausedSnap == nil {
		t.Fatalf("latest after clean pause: %+v err=%v", pausedSnap, err)
	}
	if pausedSnap.UncommittedCount != 0 || len(pausedSnap.Uncommitted) != 0 || pausedSnap.Unpushed != 0 {
		t.Errorf("clean checkout restored zombie dirty state from prev: %+v", pausedSnap)
	}
	if pausedSnap.TestEvidence != nil && pausedSnap.TestEvidence.TreeMatched {
		t.Errorf("stale tree-a1 should NOT be marked tree-matched after checkout changed: %+v", pausedSnap.TestEvidence)
	}

	// 2. Repeated AgentResumeOwn on an already-open run must NOT write redundant
	// snapshots or evict earlier rows.
	if _, err := e.s.AgentResume(e.ctx, sessA, taskA.Key, ""); err != nil {
		t.Fatal(err)
	}
	var beforeCount int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM session_handoff_states WHERE issue_id = ?`, taskA.ID).Scan(&beforeCount); err != nil {
		t.Fatal(err)
	}
	for range 12 {
		if _, err := e.s.AgentResumeOwn(e.ctx, sessA, taskA.Key, ""); err != nil {
			t.Fatalf("AgentResumeOwn on active run: %v", err)
		}
	}
	var afterCount int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM session_handoff_states WHERE issue_id = ?`, taskA.ID).Scan(&afterCount); err != nil {
		t.Fatal(err)
	}
	if afterCount != beforeCount {
		t.Errorf("AgentResumeOwn on already-open run wrote %d redundant handoff rows", afterCount-beforeCount)
	}

	// 3. Cross-issue session isolation: sessA (bound to taskA) inspecting taskB
	// must NOT contaminate taskB with taskA's branch/worktree.
	stB, err := e.s.GetSessionHandoff(e.ctx, sessA, taskB.Key, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if stB.Branch == "feat/reg-a" || stB.Worktree == "/work/reg-a" {
		t.Errorf("taskB contaminated with taskA's session checkout: %+v", stB)
	}

	// 4. HeadSHA match with empty TreeHash must NOT set TreeMatched=true.
	shaOnly, err := e.s.GetSessionHandoff(e.ctx, e.admin, taskA.Key, &HandoffCheckout{
		Repo: "acme/app", HeadSHA: "sha-a1", TreeHash: "",
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if shaOnly.TestEvidence == nil || shaOnly.TestEvidence.TreeMatched || !strings.Contains(shaOnly.CompactText, "(sha-matched") {
		t.Errorf("expected sha-matched with TreeMatched=false, got %+v\n%s", shaOnly.TestEvidence, shaOnly.CompactText)
	}

	// 5. LatestSessionHandoff filters out private cross-project linked tasks and
	// private design notes captured by SystemActor on lapsed claim.
	now = now.Add(ClaimLease + 5*time.Minute)
	if err := e.s.expireRuns(e.ctx); err != nil {
		t.Fatal(err)
	}
	visSnap, err := e.s.LatestSessionHandoff(e.ctx, viewerActor, taskA.Key)
	if err != nil || visSnap == nil {
		t.Fatalf("viewer LatestSessionHandoff: %+v err=%v", visSnap, err)
	}
	for _, lt := range visSnap.LinkedTasks {
		if lt.Key == privTask.Key {
			t.Errorf("LatestSessionHandoff leaked private linked task %s", privTask.Key)
		}
	}
	for _, d := range visSnap.Decisions {
		if d.ID == privDec.ID {
			t.Errorf("LatestSessionHandoff leaked private decision #%d", privDec.ID)
		}
	}
	if strings.Contains(visSnap.CompactText, privTask.Key) || strings.Contains(visSnap.CompactText, "Private ADR") {
		t.Errorf("LatestSessionHandoff CompactText leaked private items:\n%s", visSnap.CompactText)
	}

	// 6. findingToDoSQL: confirmed critical finding with issue_id set AND confirmed
	// medium finding whose filed issue was canceled must both remain in OpenFindings.
	var forgeID, prID, auditID int64
	if err := e.s.db.W.QueryRowContext(e.ctx, `INSERT INTO forges(name, kind, base_url, created_at) VALUES ('gh2', 'github', 'https://git2.example.test', ?) RETURNING id`, nowMS).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}
	if err := e.s.db.W.QueryRowContext(e.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha, state, created_at, updated_at) VALUES (?, 'acme/app', 99, 'PR 99', 'opus', 'https://git2.example.test/acme/app/pull/99', 'main', 'feat/reg-a', 'sha-a1', 'open', ?, ?) RETURNING id`, forgeID, nowMS, nowMS).Scan(&prID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO external_links(issue_id, kind, url, repo, number, title, state, created_at) VALUES (?, 'pull', 'https://git2.example.test/acme/app/pull/99', 'acme/app', 99, 'PR 99', 'open', ?)`, taskA.ID, nowMS); err != nil {
		t.Fatal(err)
	}
	if err := e.s.db.W.QueryRowContext(e.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, pr_id, pr_number, status, model, owner_id, created_at) VALUES (?, ?, 'acme/app', 'pr', ?, 99, 'done', 'sonnet', ?, ?) RETURNING id`, pub.ID, forgeID, prID, e.admin.ID(), nowMS).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	canceledFollowup := e.issue(e.admin, IssueInput{Project: pub.Key, Title: "Canceled followup"})
	if _, err := e.s.Transition(e.ctx, e.admin, canceledFollowup.Key, "Canceled", ""); err != nil {
		t.Fatal(err)
	}
	openFollowup := e.issue(e.admin, IssueInput{Project: pub.Key, Title: "Open followup"})
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO code_audit_findings(audit_id, ordinal, title, severity, state, issue_id) VALUES
		 (?, 1, 'Critical cannot defer', 'critical', 'confirmed', ?),
		 (?, 2, 'Medium void filing', 'medium', 'confirmed', ?),
		 (?, 3, 'Medium valid filing', 'medium', 'confirmed', ?)`,
		auditID, openFollowup.ID,
		auditID, canceledFollowup.ID,
		auditID, openFollowup.ID); err != nil {
		t.Fatal(err)
	}
	withFindings, err := e.s.GetSessionHandoff(e.ctx, e.admin, taskA.Key, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(withFindings.OpenFindings) != 2 {
		t.Fatalf("expected 2 unsettled findings via findingToDoSQL (critical + void medium), got %+v", withFindings.OpenFindings)
	}

	// 7. resolveHandoffIssue skips inaccessible claimed issues and finds actor's
	// accessible claim under the same agent identity.
	viewerTok, _, err := e.s.CreateToken(e.ctx, viewerActor, TokenSpec{Name: "opus-v", Agent: "anthropic/claude-opus-5-5"})
	if err != nil {
		t.Fatal(err)
	}
	viewerAg, err := e.s.TokenActor(e.ctx, viewerTok)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AgentTake(e.ctx, viewerAg, taskB.Key, ""); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if _, err := e.s.AgentTake(e.ctx, ag, privTask.Key, ""); err != nil {
		t.Fatal(err)
	}
	resolved, err := e.s.GetSessionHandoff(e.ctx, viewerAg, "", nil, 0)
	if err != nil || resolved.IssueKey != taskB.Key {
		t.Fatalf("resolveHandoffIssue should pick accessible %s over newer private claim %s, got %+v err=%v", taskB.Key, privTask.Key, resolved, err)
	}

	// 8. FormatCompact keeps Tests and Uncommitted ahead of 12 findings so they
	// are not dropped under tight budgets.
	crowded := &SessionHandoffState{
		IssueKey:         taskA.Key,
		IssueTitle:       "Crowded",
		Status:           "In Progress",
		Trigger:          HandoffTriggerResume,
		Branch:           "feat/crowded",
		TestEvidence:     &HandoffTestEvidence{Outcome: "pass", Line: "all ok", Tree: "abc1234", TreeMatched: true},
		Uncommitted:      []string{"M main.go"},
		UncommittedCount: 1,
	}
	for i := range 12 {
		crowded.OpenFindings = append(crowded.OpenFindings, HandoffFinding{
			ID: fmt.Sprintf("1.%d", i+1), Severity: "high", State: "open",
			Path: fmt.Sprintf("internal/core/mod_%d.go", i), Line: 42,
			Title: strings.Repeat("finding detail ", 6),
		})
	}
	compact, truncated := crowded.FormatCompact(600)
	if !truncated || len(compact) > 600 {
		t.Fatalf("expected truncated<=600, got truncated=%v len=%d", truncated, len(compact))
	}
	if !strings.Contains(compact, "Tests: pass (tree-matched") || !strings.Contains(compact, "Uncommitted (1): M main.go") {
		t.Errorf("FormatCompact dropped Tests/Uncommitted before findings:\n%s", compact)
	}
}

func TestSessionHandoffTreeMatchedTestEvidence(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "App", "")
	task := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Tree matching"})
	now := e.s.nowMS()
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO test_evidence(project_id, issue_id, repo, sha, tree, outcome, line, runs, created_at, updated_at) VALUES
		 (?, ?, 'acme/app', 'sha-old', 'tree-old', 'pass', 'old tree passed', '[]', ?, ?),
		 (?, ?, 'acme/app', 'sha-new', 'tree-new', 'fail', 'new tree failed', '[]', ?, ?)`,
		p.ID, task.ID, now-1000, now-1000,
		p.ID, task.ID, now, now); err != nil {
		t.Fatal(err)
	}

	matched, err := e.s.GetSessionHandoff(e.ctx, e.admin, task.Key, &HandoffCheckout{Repo: "acme/app", TreeHash: "tree-old"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if matched.TestEvidence == nil || !matched.TestEvidence.TreeMatched || matched.TestEvidence.Outcome != "pass" || matched.TestEvidence.Tree != "tree-old" {
		t.Fatalf("expected exact tree-old pass match, got %+v", matched.TestEvidence)
	}

	stale, err := e.s.GetSessionHandoff(e.ctx, e.admin, task.Key, &HandoffCheckout{Repo: "acme/app", TreeHash: "tree-untested"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if stale.TestEvidence == nil || stale.TestEvidence.TreeMatched || stale.TestEvidence.Outcome != "fail" || !strings.Contains(stale.CompactText, "(stale") {
		t.Fatalf("expected stale fallback to latest fail, got %+v\n%s", stale.TestEvidence, stale.CompactText)
	}
}

func TestSessionHandoffTokenBudgetSanitizationAndAccess(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "PrivateProj", "")
	task := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Budget\nFAKE HEADER: injected"})

	// Non-member cannot read or save handoff state.
	outsider, err := e.s.CreateUser(e.ctx, SystemActor(), CreateUserInput{
		Username: "outsider", Email: "out@example.com", Password: "correct-horse-battery",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.GetSessionHandoff(e.ctx, &Actor{User: outsider}, task.Key, nil, 0); !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrForbidden) {
		t.Errorf("expected ErrNotFound/ErrForbidden for outsider read, got %v", err)
	}
	if _, err := e.s.SaveSessionHandoff(e.ctx, &Actor{User: e.admin.User, ReadOnly: true}, SessionHandoffInput{IssueKey: task.Key}); !errors.Is(err, ErrForbidden) {
		t.Errorf("expected ErrForbidden for read-only save, got %v", err)
	}

	// Verify strict budget and newline sanitization.
	st := &SessionHandoffState{
		IssueKey:   task.Key,
		IssueTitle: "Title\nFAKE: header",
		Status:     "In Progress",
		Trigger:    HandoffTriggerManual,
		Branch:     "feat/very-long-branch-name",
		Worktree:   "/some/worktree/path",
	}
	for i := range 12 {
		st.OpenFindings = append(st.OpenFindings, HandoffFinding{
			ID:       fmt.Sprintf("99.%d", i+1),
			Severity: "high",
			State:    "open",
			Path:     fmt.Sprintf("internal/core/file_%d.go", i),
			Line:     i * 10,
			Title:    fmt.Sprintf("Finding %d with lots of descriptive detail that pushes over budget\nInjectedLine", i),
		})
	}
	compact, truncated := st.FormatCompact(400)
	if !truncated {
		t.Errorf("expected truncated=true at 400-char budget")
	}
	if len(compact) > 400 {
		t.Errorf("compact text len=%d exceeded 400-char budget:\n%s", len(compact), compact)
	}
	if strings.Contains(compact, "\nFAKE:") || strings.Contains(compact, "\nInjectedLine") {
		t.Errorf("newline injection survived sanitization:\n%s", compact)
	}
}

func TestAgentResumeWithoutTransitionPersistsHandoff(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "App", "")
	tok, _, err := e.s.CreateToken(e.ctx, e.admin, TokenSpec{Name: "opus", Agent: "anthropic/claude-opus-5-5"})
	if err != nil {
		t.Fatal(err)
	}
	ag, err := e.s.TokenActor(e.ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	task := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Resume already-active task", Agent: "claude"})
	sess := sessionAgent(t, e, ag, "cli-active-resume", "/work/wt-active", func(h *HookEvent) {
		h.Branch = "feat/active-resume"
		h.Repo = "acme/app"
	})
	// AgentNext claims the task and opens an active run, so an explicit
	// AgentResume has transitioned == false (already held, active run, no paused timer).
	if _, err := e.s.AgentNext(e.ctx, sess, AgentQuery{Project: p.Key}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.SessionHook(e.ctx, sess, []HookEvent{hook("m1", "cli-active-resume", "Stop", func(h *HookEvent) {
		h.Cwd = "/work/wt-active"
		h.Branch = "feat/active-resume"
		h.Repo = "acme/app"
		h.Checkouts = []HookCheckout{{
			Top:       "/work/wt-active",
			Branch:    "feat/active-resume",
			Files:     []string{"M fresh.go"},
			FileCount: 1,
		}}
	})}); err != nil {
		t.Fatal(err)
	}

	msg, err := e.s.AgentResume(e.ctx, sess, task.Key, "")
	if err != nil {
		t.Fatalf("AgentResume on active run: %v", err)
	}
	if !strings.Contains(msg, "Session handoff ("+task.Key+", resume):") || !strings.Contains(msg, "M fresh.go") {
		t.Fatalf("AgentResume output missing expected handoff:\n%s", msg)
	}

	latest, err := e.s.LatestSessionHandoff(e.ctx, sess, task.Key)
	if err != nil {
		t.Fatalf("LatestSessionHandoff: %v", err)
	}
	if latest == nil || latest.Trigger != HandoffTriggerResume {
		t.Fatalf("expected persisted resume handoff snapshot, got %+v", latest)
	}
	if !strings.Contains(latest.CompactText, "M fresh.go") {
		t.Errorf("persisted snapshot missing M fresh.go:\n%s", latest.CompactText)
	}
	if !strings.HasSuffix(msg, latest.CompactText) {
		t.Errorf("AgentResume returned text diverging from persisted snapshot:\nmsg=%s\npersisted=%s", msg, latest.CompactText)
	}
}

// With no key and no session of its own, a caller's task is the one its
// agent holds; of two it is a guess, and a snapshot saved on a guess carries
// the caller's checkout into another task's record (audit #5181.4).
func TestSessionHandoffRefusesToGuessAmongHeldTasks(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "App", "")
	tok, _, err := e.s.CreateToken(e.ctx, e.admin, TokenSpec{Name: "opus", Agent: "anthropic/claude-opus-5-5"})
	if err != nil {
		t.Fatal(err)
	}
	ag, err := e.s.TokenActor(e.ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	first := e.issue(e.admin, IssueInput{Project: p.Key, Title: "First held"})
	second := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Second held"})
	if _, err := e.s.AgentTake(e.ctx, ag, first.Key, ""); err != nil {
		t.Fatal(err)
	}
	co := &HandoffCheckout{Branch: "feat/first", Worktree: "/work/first", Files: []string{"M first.go"}, FileCount: 1, HasStatus: true}
	st, err := e.s.SaveSessionHandoff(e.ctx, ag, SessionHandoffInput{Checkout: co})
	if err != nil || st.IssueKey != first.Key {
		t.Fatalf("the one held task: got %+v, %v; want %s", st, err, first.Key)
	}

	if _, err := e.s.AgentTake(e.ctx, ag, second.Key, ""); err != nil {
		t.Fatal(err)
	}
	if st, err := e.s.SaveSessionHandoff(e.ctx, ag, SessionHandoffInput{Checkout: co}); err == nil ||
		!strings.Contains(err.Error(), first.Key) || !strings.Contains(err.Error(), second.Key) {
		t.Fatalf("two held tasks and no key: got %+v, %v; want a refusal naming both", st, err)
	}
	if st, err := e.s.GetSessionHandoff(e.ctx, ag, "", co, 0); err == nil || !strings.Contains(err.Error(), "which task?") {
		t.Fatalf("reading with two held tasks and no key: got %+v, %v; want a refusal", st, err)
	}
	if latest, err := e.s.LatestSessionHandoff(e.ctx, ag, second.Key); err != nil || latest != nil {
		t.Fatalf("the refused save left a snapshot on %s: %+v, %v", second.Key, latest, err)
	}
	// Named, either is saved.
	if st, err := e.s.SaveSessionHandoff(e.ctx, ag, SessionHandoffInput{IssueKey: second.Key, Checkout: co}); err != nil || st.IssueKey != second.Key {
		t.Fatalf("named task: got %+v, %v", st, err)
	}
}

// Handoff snapshots are advisory context, written under a savepoint inside the
// lifecycle write transaction: a failure while building or persisting one must
// never roll back AgentResume (leaving a lapsed claim re-taken with no open run
// or timer), AgentPause, or AgentRelease (audit #5310.1).
func TestLifecycleMutationsSurviveHandoffFailure(t *testing.T) {
	t.Run("build failure does not abort lapsed resume, pause, or release", func(t *testing.T) {
		e := newEnv(t)
		now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
		e.s.SetClock(func() time.Time { return now })

		p := e.project(e.admin, "App", "")
		tok, _, err := e.s.CreateToken(e.ctx, e.admin, TokenSpec{Name: "opus", Agent: "anthropic/claude-opus-5-5"})
		if err != nil {
			t.Fatal(err)
		}
		ag, err := e.s.TokenActor(e.ctx, tok)
		if err != nil {
			t.Fatal(err)
		}
		task := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Survive handoff read failure", Agent: "claude"})
		sess := sessionAgent(t, e, ag, "cli-fail-read", "/work/fail-read", func(h *HookEvent) {
			h.Branch = "feat/fail-read"
			h.Repo = "acme/app"
		})
		if _, err := e.s.AgentTake(e.ctx, sess, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		// Start an agent timer and pause it so we also verify timer resume survives.
		if _, err := e.s.db.W.ExecContext(e.ctx,
			`INSERT INTO time_entries(user_id, agent, issue_id, project_id, note, started_at, ended_at, paused, created_at)
			 VALUES (?, ?, ?, ?, 'work', ?, ?, 1, ?)`,
			sess.ID(), "anthropic/claude-opus-5-5", task.ID, p.ID, now.UnixMilli()-1000, now.UnixMilli(), now.UnixMilli()-1000); err != nil {
			t.Fatal(err)
		}
		// Expire the claim so AgentResume hits the lapsed-claim path (claimIssue + resume tx).
		now = now.Add(ClaimLease + 5*time.Minute)
		if err := e.s.expireRuns(e.ctx); err != nil {
			t.Fatal(err)
		}

		// Break buildHandoffState by dropping session_handoff_states.
		if _, err := e.s.db.W.ExecContext(e.ctx, `DROP TABLE session_handoff_states`); err != nil {
			t.Fatal(err)
		}

		// 1. AgentResume on a lapsed claim must still succeed, keep the claim,
		// open an agent_runs row, and restart the paused timer.
		msg, err := e.s.AgentResume(e.ctx, sess, task.Key, "")
		if err != nil {
			t.Fatalf("AgentResume failed when handoff build failed: %v", err)
		}
		if msg != task.Key+" resumed." {
			t.Errorf("AgentResume fallback message = %q, want %q", msg, task.Key+" resumed.")
		}
		var openRuns, openTimers int
		var claimedBy string
		if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT claimed_by FROM issues WHERE id = ?`, task.ID).Scan(&claimedBy); err != nil {
			t.Fatal(err)
		}
		if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM agent_runs WHERE issue_id = ? AND ended_at IS NULL`, task.ID).Scan(&openRuns); err != nil {
			t.Fatal(err)
		}
		if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM time_entries WHERE issue_id = ? AND ended_at IS NULL`, task.ID).Scan(&openTimers); err != nil {
			t.Fatal(err)
		}
		if claimedBy == "" || openRuns != 1 || openTimers != 1 {
			t.Fatalf("after lapsed AgentResume: claimed_by=%q openRuns=%d openTimers=%d, want non-empty/1/1", claimedBy, openRuns, openTimers)
		}

		// 2. AgentPause must still succeed and pause both run and timer.
		if _, err := e.s.AgentPause(e.ctx, sess, task.Key, ""); err != nil {
			t.Fatalf("AgentPause failed when handoff build failed: %v", err)
		}
		if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM agent_runs WHERE issue_id = ? AND ended_at IS NULL`, task.ID).Scan(&openRuns); err != nil {
			t.Fatal(err)
		}
		if openRuns != 0 {
			t.Fatalf("after AgentPause: openRuns=%d, want 0", openRuns)
		}

		// 3. AgentResume on a paused claim must still reopen the run.
		if _, err := e.s.AgentResume(e.ctx, sess, task.Key, ""); err != nil {
			t.Fatalf("AgentResume on paused claim failed when handoff build failed: %v", err)
		}
		if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM agent_runs WHERE issue_id = ? AND ended_at IS NULL`, task.ID).Scan(&openRuns); err != nil {
			t.Fatal(err)
		}
		if openRuns != 1 {
			t.Fatalf("after paused AgentResume: openRuns=%d, want 1", openRuns)
		}

		// 4. AgentRelease must still succeed and clear the claim.
		if _, err := e.s.AgentRelease(e.ctx, sess, task.Key, ReleaseInput{Comment: "releasing"}); err != nil {
			t.Fatalf("AgentRelease failed when handoff build failed: %v", err)
		}
		if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT claimed_by FROM issues WHERE id = ?`, task.ID).Scan(&claimedBy); err != nil {
			t.Fatal(err)
		}
		if claimedBy != "" {
			t.Fatalf("after AgentRelease: claimed_by=%q, want empty", claimedBy)
		}
	})

	t.Run("insert failure still returns built handoff on AgentResume", func(t *testing.T) {
		e := newEnv(t)
		p := e.project(e.admin, "App", "")
		tok, _, err := e.s.CreateToken(e.ctx, e.admin, TokenSpec{Name: "opus", Agent: "anthropic/claude-opus-5-5"})
		if err != nil {
			t.Fatal(err)
		}
		ag, err := e.s.TokenActor(e.ctx, tok)
		if err != nil {
			t.Fatal(err)
		}
		task := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Survive handoff write failure", Agent: "claude"})
		sess := sessionAgent(t, e, ag, "cli-fail-write", "/work/fail-write", func(h *HookEvent) {
			h.Branch = "feat/fail-write"
			h.Repo = "acme/app"
		})
		if _, err := e.s.AgentTake(e.ctx, sess, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.AgentPause(e.ctx, sess, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		// Inject a write-only failure on session_handoff_states so build succeeds but INSERT fails.
		if _, err := e.s.db.W.ExecContext(e.ctx, `CREATE TRIGGER fail_handoff_insert BEFORE INSERT ON session_handoff_states
			BEGIN SELECT RAISE(ABORT, 'injected handoff insert failure'); END`); err != nil {
			t.Fatal(err)
		}

		msg, err := e.s.AgentResume(e.ctx, sess, task.Key, "")
		if err != nil {
			t.Fatalf("AgentResume failed when handoff insert failed: %v", err)
		}
		if !strings.Contains(msg, "Session handoff ("+task.Key+", resume):") || !strings.Contains(msg, "branch=feat/fail-write") {
			t.Fatalf("AgentResume should still return built compact handoff when insert fails, got:\n%s", msg)
		}
	})
}

// A snapshot is stored whole, whoever's pause, release or lapse wrote it, and
// cut to what each reader may see when it is read: a pause by a token without
// pulls.read or design.read used to store a snapshot without the PRs, findings
// and decisions, which the next full-permission reader then never saw (review
// c10866), and what a lapse stores is no more than any reader is shown of it
// (audit #5345.1).
func TestSessionHandoffStoredWholeShownPerReader(t *testing.T) {
	e := newEnv(t)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	e.s.SetClock(func() time.Time { return now })

	pub := e.project(e.admin, "Public", "")
	priv := e.project(e.admin, "Private", "")
	member, err := e.s.CreateUser(e.ctx, SystemActor(), CreateUserInput{
		Username: "member1", Email: "m1@example.com", Password: "correct-horse-battery",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetMember(e.ctx, e.admin, pub.Key, member.Username, "editor"); err != nil {
		t.Fatal(err)
	}
	memberActor := &Actor{User: member}

	tok, _, err := e.s.CreateToken(e.ctx, e.admin, TokenSpec{Name: "opus", Agent: "anthropic/claude-opus-5-5"})
	if err != nil {
		t.Fatal(err)
	}
	ag, err := e.s.TokenActor(e.ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	task := e.issue(e.admin, IssueInput{Project: pub.Key, Title: "Whole snapshot", Agent: "claude"})
	privTask := e.issue(e.admin, IssueInput{Project: priv.Key, Title: "Private Task"})
	if err := e.s.AddRelation(e.ctx, e.admin, task.Key, "relates", privTask.Key); err != nil {
		t.Fatal(err)
	}
	dec, err := e.s.CreateDesign(e.ctx, e.admin, DesignInput{
		Project: ptr(pub.Key), Kind: ptr("decision"), Title: ptr("Public ADR"), Body: ptr("body"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AddItemLink(e.ctx, e.admin, LinkInput{From: LinkEnd{Type: KDesign, ID: dec.ID}, To: LinkEnd{Type: KIssue, Key: task.Key}, Rel: "relates"}); err != nil {
		t.Fatal(err)
	}
	nowMS := e.s.nowMS()
	var forgeID int64
	if err := e.s.db.W.QueryRowContext(e.ctx, `INSERT INTO forges(name, kind, base_url, created_at) VALUES ('gh3', 'github', 'https://git3.example.test', ?) RETURNING id`, nowMS).Scan(&forgeID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha, state, created_at, updated_at) VALUES (?, 'acme/app', 77, 'PR 77', 'opus', 'https://git3.example.test/acme/app/pull/77', 'main', 'feat/whole', 'sha-w1', 'open', ?, ?)`, forgeID, nowMS, nowMS); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO external_links(issue_id, kind, url, repo, number, title, state, created_at) VALUES (?, 'pull', 'https://git3.example.test/acme/app/pull/77', 'acme/app', 77, 'PR 77', 'open', ?)`, task.ID, nowMS); err != nil {
		t.Fatal(err)
	}

	sess := sessionAgent(t, e, ag, "cli-whole", "/work/whole", func(h *HookEvent) {
		h.Branch = "feat/whole"
		h.Repo = "acme/app"
	})
	if _, err := e.s.AgentTake(e.ctx, sess, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	// The same session on a token that may read neither pull requests nor
	// design notes.
	narrow := *sess
	narrow.Permissions = permissionSet([]Permission{PermIssuesRead, PermIssuesEdit})

	whole := func(when string) {
		t.Helper()
		st, err := e.s.LatestSessionHandoff(e.ctx, e.admin, task.Key)
		if err != nil || st == nil {
			t.Fatalf("%s: latest for the admin: %+v, %v", when, st, err)
		}
		linked := false
		for _, lt := range st.LinkedTasks {
			linked = linked || lt.Key == privTask.Key
		}
		if len(st.PullRequests) != 1 || len(st.Decisions) != 1 || !linked {
			t.Errorf("%s: the stored snapshot is not whole: prs=%+v decisions=%+v linked=%+v", when, st.PullRequests, st.Decisions, st.LinkedTasks)
		}
		if !strings.Contains(st.CompactText, "#77") || !strings.Contains(st.CompactText, "Public ADR") || !strings.Contains(st.CompactText, privTask.Key) {
			t.Errorf("%s: the stored summary is not whole:\n%s", when, st.CompactText)
		}
	}
	cut := func(when string, st *SessionHandoffState, text string) {
		t.Helper()
		if st != nil && (len(st.PullRequests) != 0 || len(st.OpenFindings) != 0 || len(st.Decisions) != 0) {
			t.Errorf("%s: the narrow token was handed prs=%+v findings=%+v decisions=%+v", when, st.PullRequests, st.OpenFindings, st.Decisions)
		}
		if strings.Contains(text, "#77") || strings.Contains(text, "Public ADR") {
			t.Errorf("%s: the narrow token was shown what it may not read:\n%s", when, text)
		}
	}

	if _, err := e.s.AgentPause(e.ctx, &narrow, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	whole("pause by the narrow token")

	msg, err := e.s.AgentResume(e.ctx, &narrow, task.Key, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "Session handoff ("+task.Key+", resume):") {
		t.Fatalf("the narrow token's resume carries no handoff:\n%s", msg)
	}
	cut("resume", nil, msg)
	whole("resume by the narrow token")

	saved, err := e.s.SaveSessionHandoff(e.ctx, &narrow, SessionHandoffInput{IssueKey: task.Key})
	if err != nil {
		t.Fatal(err)
	}
	cut("save", saved, saved.CompactText)
	whole("save by the narrow token")
	got, err := e.s.GetSessionHandoff(e.ctx, &narrow, task.Key, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	cut("get", got, got.CompactText)

	if _, err := e.s.AgentRelease(e.ctx, &narrow, task.Key, ReleaseInput{Comment: "back later"}); err != nil {
		t.Fatal(err)
	}
	whole("release by the narrow token")

	// A lapse stores the same whole snapshot, and each reader is shown their
	// own cut of it.
	if _, err := e.s.AgentTake(e.ctx, sess, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	now = now.Add(ClaimLease + 5*time.Minute)
	if err := e.s.expireRuns(e.ctx); err != nil {
		t.Fatal(err)
	}
	whole("lapse")
	latest, err := e.s.LatestSessionHandoff(e.ctx, &narrow, task.Key)
	if err != nil || latest == nil || latest.Trigger != HandoffTriggerLapsed {
		t.Fatalf("latest for the narrow token after the lapse: %+v, %v", latest, err)
	}
	cut("lapsed", latest, latest.CompactText)
	forMember, err := e.s.LatestSessionHandoff(e.ctx, memberActor, task.Key)
	if err != nil || forMember == nil {
		t.Fatalf("latest for the member after the lapse: %+v, %v", forMember, err)
	}
	for _, lt := range forMember.LinkedTasks {
		if lt.Key == privTask.Key {
			t.Errorf("the member was handed the private linked task %s", privTask.Key)
		}
	}
	if strings.Contains(forMember.CompactText, privTask.Key) {
		t.Errorf("the member was shown the private linked task:\n%s", forMember.CompactText)
	}
	if len(forMember.PullRequests) != 1 || len(forMember.Decisions) != 1 {
		t.Errorf("the member lost what they may read: prs=%+v decisions=%+v", forMember.PullRequests, forMember.Decisions)
	}
}

// A lifecycle snapshot commits with the change it records or not at all, so
// rows land in the order the changes did and none describes a change that
// never happened: written after the commit, a pause's row could land behind
// the next resume's, and a claim renewed during the lapse sweep still got a
// "lapsed" row (audit #5345.2).
func TestSessionHandoffCommitsWithItsLifecycleChange(t *testing.T) {
	e := newEnv(t)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	e.s.SetClock(func() time.Time { return now })

	p := e.project(e.admin, "App", "")
	tok, _, err := e.s.CreateToken(e.ctx, e.admin, TokenSpec{Name: "opus", Agent: "anthropic/claude-opus-5-5"})
	if err != nil {
		t.Fatal(err)
	}
	ag, err := e.s.TokenActor(e.ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	task := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Atomic snapshot", Agent: "claude"})
	sess := sessionAgent(t, e, ag, "cli-atomic", "/work/atomic", func(h *HookEvent) {
		h.Branch = "feat/atomic"
		h.Repo = "acme/app"
	})
	if _, err := e.s.AgentTake(e.ctx, sess, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	triggers := func() []string {
		t.Helper()
		rows, err := e.s.db.R.QueryContext(e.ctx, `SELECT trigger FROM session_handoff_states WHERE issue_id = ? ORDER BY created_at, id`, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	claimedBy := func() string {
		t.Helper()
		var by string
		if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT claimed_by FROM issues WHERE id = ?`, task.ID).Scan(&by); err != nil {
			t.Fatal(err)
		}
		return by
	}
	// Refuse to clear the claim: the release and the lapse both fail after
	// their snapshot was written inside the transaction.
	if _, err := e.s.db.W.ExecContext(e.ctx, `CREATE TRIGGER keep_claim BEFORE UPDATE OF claimed_by ON issues
		WHEN NEW.claimed_by = '' AND OLD.claimed_by != ''
		BEGIN SELECT RAISE(ABORT, 'injected claim clear failure'); END`); err != nil {
		t.Fatal(err)
	}

	if _, err := e.s.AgentRelease(e.ctx, sess, task.Key, ReleaseInput{Comment: "giving it back"}); err == nil {
		t.Fatal("the release went through with the claim clear refused")
	}
	if got := triggers(); len(got) != 0 || claimedBy() == "" {
		t.Fatalf("a release that failed left snapshots %v (claimed by %q)", got, claimedBy())
	}

	now = now.Add(ClaimLease + 5*time.Minute)
	if err := e.s.expireRuns(e.ctx); err == nil {
		t.Fatal("the lapse sweep went through with the claim clear refused")
	}
	if got := triggers(); len(got) != 0 || claimedBy() == "" {
		t.Fatalf("a lapse sweep that failed left snapshots %v (claimed by %q)", got, claimedBy())
	}

	// A claim renewed before the sweep is neither cleared nor snapshotted.
	if _, err := e.s.db.W.ExecContext(e.ctx, `DROP TRIGGER keep_claim`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AgentResume(e.ctx, sess, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	if err := e.s.expireRuns(e.ctx); err != nil {
		t.Fatal(err)
	}
	if got := triggers(); len(got) != 1 || got[0] != HandoffTriggerResume || claimedBy() == "" {
		t.Fatalf("after a renewed claim's sweep: snapshots %v (claimed by %q), want [resume] and the claim kept", got, claimedBy())
	}

	// Each change's row lands with it, in the order the changes were made.
	if _, err := e.s.AgentPause(e.ctx, sess, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AgentResume(e.ctx, sess, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AgentRelease(e.ctx, sess, task.Key, ReleaseInput{Comment: "done for now"}); err != nil {
		t.Fatal(err)
	}
	want := []string{HandoffTriggerResume, HandoffTriggerPause, HandoffTriggerResume, HandoffTriggerRelease}
	if got := triggers(); !slices.Equal(got, want) {
		t.Fatalf("snapshots in order = %v, want %v", got, want)
	}
}
