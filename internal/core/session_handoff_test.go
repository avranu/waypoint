package core

import (
	"errors"
	"fmt"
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

	// Resuming after lapse injects the preserved handoff state.
	msg, err := e.s.AgentResume(e.ctx, sess2, task.Key, "")
	if err != nil {
		t.Fatalf("AgentResume after lapse: %v", err)
	}
	if !strings.Contains(msg, "branch=feat/lap-2") || !strings.Contains(msg, "M a.go") {
		t.Errorf("resumed message after lapse missing carried checkout state:\n%s", msg)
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
