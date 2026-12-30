package core

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestAgentShellWithoutAgentHeaderCannotBypassRejectionGuards(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	// Simulate WAYPOINT_AGENT=none inside an agent shell/session using a person's token.
	shellActor := *re.admin
	shellActor.Agent = ""
	shellActor.AgentEnv = "claude"
	// Without a note -> refused.
	if _, err := re.s.MarkAuditFindings(re.ctx, &shellActor, MarkFindings{IDs: []string{re.id(1)}, State: "rejected"}); err == nil || !strings.Contains(err.Error(), "note") {
		t.Fatalf("expected note requirement for AgentEnv actor, got %v", err)
	}
	// With note but without evidence -> refused.
	if _, err := re.s.MarkAuditFindings(re.ctx, &shellActor, MarkFindings{IDs: []string{re.id(1)}, State: "rejected", Note: "not real"}); err == nil || !strings.Contains(err.Error(), "evidence") {
		t.Fatalf("expected evidence requirement for AgentEnv actor, got %v", err)
	}
	// With Haiku session and empty Agent header -> refused by model strength.
	sessActor := re.session("claude-haiku-5-5", "high")
	sessActor.Agent = ""
	if err := re.reject(sessActor, 1, "a.go:1 holds the lock"); err == nil || !strings.Contains(err.Error(), "can't reject") {
		t.Fatalf("expected strength refusal for Session actor with empty Agent, got %v", err)
	}
}

func TestAuditedBeforeIgnoresScopedAndReadNothingAudits(t *testing.T) {
	ae := newAgentEnv(t)
	ae.prHook("opened", ForgePR{Number: 12, Title: "Test PR", HeadRef: "feat", HeadSHA: "1111111111111111111111111111111111111111", HeadRepo: "me/app", Author: ae.admin.User.Username})
	pr := ae.pr(12)
	// Insert a scoped audit (paths != '[]') and a readNothing audit on earlier heads.
	ae.exec(`INSERT INTO code_audits(project_id, forge_id, repo, pr_id, pr_number, target, ref, status, owner_id, purpose, paths, exclude, min_severity, attempts, created_at)
		VALUES (?, ?, ?, ?, 12, 'pr', '1111111111111111111111111111111111111111', 'done', ?, '', '["docs"]', '[]', '', '[]', 10)`, ae.p.ID, pr.ForgeID, pr.Repo, pr.ID, ae.admin.User.ID)
	ae.exec(`INSERT INTO code_audits(project_id, forge_id, repo, pr_id, pr_number, target, ref, status, owner_id, purpose, paths, exclude, min_severity, attempts, created_at)
		VALUES (?, ?, ?, ?, 12, 'pr', '2222222222222222222222222222222222222222', 'done', ?, '', '[]', '[]', '', '[{"outcome":"nothing"}]', 11)`, ae.p.ID, pr.ForgeID, pr.Repo, pr.ID, ae.admin.User.ID)

	pr.HeadSHA = "3333333333333333333333333333333333333333"
	got, err := ae.s.auditedBefore(ae.ctx, pr)
	if err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Fatalf("auditedBefore returned %q for scoped/readNothing audits, want empty", got)
	}
	// A genuine full done audit IS returned.
	ae.exec(`INSERT INTO code_audits(project_id, forge_id, repo, pr_id, pr_number, target, ref, status, owner_id, purpose, paths, exclude, min_severity, attempts, created_at)
		VALUES (?, ?, ?, ?, 12, 'pr', '4444444444444444444444444444444444444444', 'done', ?, '', '[]', '[]', '', '[{"outcome":"done"}]', 12)`, ae.p.ID, pr.ForgeID, pr.Repo, pr.ID, ae.admin.User.ID)
	got, err = ae.s.auditedBefore(ae.ctx, pr)
	if err != nil {
		t.Fatal(err)
	}
	if got != "4444444444444444444444444444444444444444" {
		t.Fatalf("auditedBefore = %q, want 4444...", got)
	}
}

func TestApprovedBodyAndOutsideCommentsCapAtReviewedExcerpt(t *testing.T) {
	ae := newAgentEnv(t)
	longBody := strings.Repeat("a", 20050) + "HIDDEN_INJECTION_TAIL"
	fp := &ForgePR{Number: 44, Title: "External PR", Body: longBody, HeadRef: "ext", HeadSHA: "aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111", HeadRepo: "stranger/app", Author: "outsider"}
	ae.prHook("opened", *fp)
	pr := ae.pr(44)
	// Approve the held PR text as admin.
	ae.exec(`UPDATE outside_pr_text SET state = 'approved' WHERE pr_id = ? AND external_id = ''`, pr.ID)
	f, err := ae.s.forgeByID(ae.ctx, pr.ForgeID)
	if err != nil {
		t.Fatal(err)
	}
	gotBody := ae.s.approvedBody(ae.ctx, f, pr, fp)
	if strings.Contains(gotBody, "HIDDEN_INJECTION_TAIL") {
		t.Fatalf("approvedBody leaked unseen bytes past 20000-char excerpt")
	}
	if len(gotBody) == 0 {
		t.Fatal("approvedBody unexpectedly returned empty")
	}

	// Same check for outside PR conversation comment via screenNotes.
	notes := []PRNote{{ID: "c1", Kind: "comment", Author: "outsider", Body: longBody}}
	if out, err := ae.s.screenNotes(ae.ctx, f, pr, notes); err != nil || len(out) != 0 {
		t.Fatalf("unapproved outside comment should be held, got %d err=%v", len(out), err)
	}
	ae.exec(`UPDATE outside_pr_text SET state = 'approved' WHERE pr_id = ? AND external_id = 'c1'`, pr.ID)
	out, err := ae.s.screenNotes(ae.ctx, f, pr, []PRNote{{ID: "c1", Kind: "comment", Author: "outsider", Body: longBody}})
	if err != nil || len(out) != 1 {
		t.Fatalf("approved outside comment missing, got %d err=%v", len(out), err)
	}
	if strings.Contains(out[0].Body, "HIDDEN_INJECTION_TAIL") {
		t.Fatalf("screenNotes leaked unseen bytes past 20000-char excerpt")
	}
}

func TestJobLedgerLastTookSurvivesHealthFlush(t *testing.T) {
	now := time.Now()
	l := newJobLedger(nil, func() time.Time { return now })
	run := l.start("forge sync", 10*time.Minute, now.Add(-35*time.Second))
	l.end(run, now)
	if got := l.lastTook("forge sync"); got < 30*time.Second {
		t.Fatalf("before flush lastTook = %v", got)
	}
	// Simulate the 1-minute saveJobHealth flush that clears st.ended.
	_ = l.take()
	if got := l.lastTook("forge sync"); got < 30*time.Second {
		t.Fatalf("after flush lastTook = %v, want >= 30s", got)
	}
}

func TestCompactionRestoresStoppedAt(t *testing.T) {
	ae := newAgentEnv(t)
	now := time.Now().UnixMilli()
	res, err := ae.s.db.W.ExecContext(ae.ctx, `INSERT INTO agent_sessions(user_id, machine, cli_id, cli, model, state, warm_state, stopped_at, started_at, last_seen_at)
		VALUES (?, 'dev', 'cli-compact-1', 'claude', 'claude-opus-5-5', ?, ?, ?, ?, ?)`,
		ae.admin.User.ID, SessionIdle, warmCompacting, now-1000, now-5000, now-1000)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	x := &AgentSession{ID: id}
	// 1. UserPromptSubmit for /compact clears stopped_at.
	if err := ae.s.write(ae.ctx, SystemActor(), func(tx *tx) error {
		quiet, err := ae.s.warmQuietPrompt(ae.ctx, tx, x, &HookEvent{typed: TypedCompact})
		if err != nil || !quiet {
			t.Fatalf("warmQuietPrompt quiet=%v err=%v", quiet, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// 2. SessionStart(source="compact") must restore stopped_at so deferredUntold/deferredSweep see it idle.
	if err := ae.s.write(ae.ctx, SystemActor(), func(tx *tx) error {
		quiet, err := ae.s.warmSessionStart(ae.ctx, tx, x, &HookEvent{Source: "compact"}, now)
		if err != nil || !quiet {
			t.Fatalf("warmSessionStart quiet=%v err=%v", quiet, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var stoppedAt *int64
	if err := ae.s.db.R.QueryRowContext(ae.ctx, `SELECT stopped_at FROM agent_sessions WHERE id = ?`, id).Scan(&stoppedAt); err != nil {
		t.Fatal(err)
	}
	if stoppedAt == nil || *stoppedAt != now {
		t.Fatalf("stopped_at after SessionStart(compact) = %v, want %d", stoppedAt, now)
	}
}

func TestMarkDraftClearsReadySHA(t *testing.T) {
	ae := newAgentEnv(t)
	ae.prHook("opened", ForgePR{Number: 55, Title: "Ready PR", HeadRef: "feat", HeadSHA: "deadbeef11111111111111111111111111111111", HeadRepo: "me/app", Author: ae.admin.User.Username})
	pr := ae.pr(55)
	ae.exec(`UPDATE pull_requests SET state = 'open', ready_at = 100, ready_sha = ?, ready_cand = 9 WHERE id = ?`, pr.HeadSHA, pr.ID)
	pr = ae.pr(55)
	if err := ae.s.markDraft(ae.ctx, pr); err != nil {
		t.Fatal(err)
	}
	got := ae.pr(55)
	var readyCand int64
	if err := ae.s.db.R.QueryRowContext(ae.ctx, `SELECT ready_cand FROM pull_requests WHERE id = ?`, pr.ID).Scan(&readyCand); err != nil {
		t.Fatal(err)
	}
	if got.State != "draft" || got.ReadyAt != nil || got.readySHA != "" || readyCand != 0 {
		t.Fatalf("markDraft left stale ready fields: state=%q readyAt=%v readySHA=%q readyCand=%d", got.State, got.ReadyAt, got.readySHA, readyCand)
	}
}

func TestSystemActorDeleteUserRefusesSoleOwner(t *testing.T) {
	ae := newAgentEnv(t)
	u, err := ae.s.CreateUser(ae.ctx, ae.admin, CreateUserInput{Username: "sole", Email: "sole@example.com", Password: "password1234"})
	if err != nil {
		t.Fatal(err)
	}
	uActor := &Actor{User: u}
	key, name := "SOL", "Sole"
	if _, err := ae.s.CreateProject(ae.ctx, uActor, ProjectInput{Key: &key, Name: &name}); err != nil {
		t.Fatal(err)
	}
	if err := ae.s.DeleteUser(ae.ctx, SystemActor(), u.ID); err == nil || !strings.Contains(err.Error(), "only owner") {
		t.Fatalf("expected refusal when SystemActor deletes sole project owner, got %v", err)
	}
}

// WP-2191: headAudited must ignore manual scoped audits (paths, exclude,
// min_severity, focus, max_findings, or non-pr targets) so they do not suppress
// the automatic full PR audit in auditOwed.
func TestHeadAuditedIgnoresScopedAudits(t *testing.T) {
	ae := newAgentEnv(t)
	proj, err := ae.s.GetProject(ae.ctx, ae.admin, ae.p.Key)
	if err != nil {
		t.Fatal(err)
	}
	st := proj.Settings
	st.AuditPRs = true
	if _, err := ae.s.UpdateProject(ae.ctx, ae.admin, ae.p.Key, ProjectInput{Settings: &st}); err != nil {
		t.Fatal(err)
	}
	head := "1111111111111111111111111111111111111111"
	ae.prHook("opened", ForgePR{Number: 61, Title: "Scoped test PR", HeadRef: "feat-scoped", HeadSHA: head, HeadRepo: "me/app", Author: ae.admin.User.Username})
	pr := ae.pr(61)
	// Clear any automatic audit triggered on hook so we test scoped audits cleanly.
	ae.exec(`DELETE FROM code_audits WHERE pr_id = ?`, pr.ID)

	scopedCases := []struct {
		name        string
		target      string
		paths       string
		exclude     string
		minSeverity string
		focus       string
		maxFindings int
	}{
		{"paths", "pr", `["docs"]`, `[]`, "", `[]`, 0},
		{"exclude", "pr", `[]`, `["web"]`, "", `[]`, 0},
		{"min_severity", "pr", `[]`, `[]`, "high", `[]`, 0},
		{"focus", "pr", `[]`, `[]`, "", `["security"]`, 0},
		{"max_findings", "pr", `[]`, `[]`, "", `[]`, 5},
		{"target_commit", "commit", `[]`, `[]`, "", `[]`, 0},
	}
	for i, tc := range scopedCases {
		ae.exec(`INSERT INTO code_audits(project_id, forge_id, repo, pr_id, pr_number, target, ref, status, owner_id, purpose, paths, exclude, min_severity, focus, max_findings, attempts, created_at)
			VALUES (?, ?, ?, ?, 61, ?, ?, 'done', ?, '', ?, ?, ?, ?, ?, '[{"outcome":"done"}]', ?)`,
			ae.p.ID, pr.ForgeID, pr.Repo, pr.ID, tc.target, head, ae.admin.User.ID, tc.paths, tc.exclude, tc.minSeverity, tc.focus, tc.maxFindings, 100+i)
		owner, err := ae.s.auditOwed(ae.ctx, pr)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if owner == 0 {
			t.Fatalf("%s: auditOwed returned 0 (suppressed) for scoped audit", tc.name)
		}
	}

	// An unscoped full PR audit on the head satisfies headAudited and auditOwed.
	ae.exec(`INSERT INTO code_audits(project_id, forge_id, repo, pr_id, pr_number, target, ref, status, owner_id, purpose, paths, exclude, min_severity, focus, max_findings, attempts, created_at)
		VALUES (?, ?, ?, ?, 61, 'pr', ?, 'done', ?, '', '[]', '[]', '', '[]', 0, '[{"outcome":"done"}]', 200)`,
		ae.p.ID, pr.ForgeID, pr.Repo, pr.ID, head, ae.admin.User.ID)
	owner, err := ae.s.auditOwed(ae.ctx, pr)
	if err != nil {
		t.Fatal(err)
	}
	if owner != 0 {
		t.Fatalf("auditOwed returned %d after full unscoped PR audit, want 0", owner)
	}
}

// WP-2191: roundAuditEnded must still return the fallback reviewer's finish
// time when the primary audit was refused (work_log.audit_id IS NULL).
func TestRoundAuditEndedSeesFallbackReviewerWhenPrimaryAuditIsNull(t *testing.T) {
	ae := newAgentEnv(t)
	issue := ae.issue(ae.admin, IssueInput{Project: ae.p.Key, Title: "Fallback reviewer round"})
	now := ae.s.nowMS()
	res, err := ae.s.db.W.ExecContext(ae.ctx, `INSERT INTO work_log(issue_id, kind, state, audit_id, created_at, updated_at) VALUES (?, 'review', 'running', NULL, ?, ?)`,
		issue.ID, now-60_000, now-60_000)
	if err != nil {
		t.Fatal(err)
	}
	roundID, _ := res.LastInsertId()
	finishedAt := now - 5_000
	ae.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, owner_id, purpose, request_key, finished_at, created_at)
		VALUES (?, ?, 'me/app', 'branch', 'feat', 'done', ?, 'review', ?, ?, ?)`,
		ae.p.ID, ae.f.ID, ae.admin.User.ID, fmt.Sprintf(reviewerAuditKey, roundID), finishedAt, now-30_000)

	if got := ae.s.roundAuditEnded(ae.ctx, roundID); got != finishedAt {
		t.Fatalf("roundAuditEnded(%d) = %d, want fallback reviewer finished_at %d", roundID, got, finishedAt)
	}
}
