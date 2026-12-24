package core

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// Regression tests for WP-2036 items 1, 2, and 3:
// - Item 1: touchSession and rejecterModel prevent self-reported model spoofing
//   via POST /api/v1/sessions/hook before rejecting audit findings.
// - Item 2: Agents cannot mark PR audit findings fixed while the PR is still at
//   the audited commit, and the merge gate still holds if an agent-marked fixed
//   finding has no new commit on the PR.
// - Item 3: Panel findings validated or produced by a stronger check model or
//   judge_model in audit_helper_runs are not downgraded to haiku.

func TestSessionHookCannotSpoofStrongerModelToRejectFindings(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	ag := *re.admin
	ag.Agent = "anthropic/claude-code"

	// Session starts legitimately as Haiku.
	res, err := re.s.SessionHook(re.ctx, &ag, []HookEvent{
		hook("devhost", "spoof-1", "SessionStart", func(ev *HookEvent) {
			ev.Model = "claude-haiku-5-5"
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	ag.Session = res.Session

	// 1. Non-model hook events (Stop) must not overwrite agent_sessions.model.
	if _, err := re.s.SessionHook(re.ctx, &ag, []HookEvent{
		hook("devhost", "spoof-1", "Stop", func(ev *HookEvent) {
			ev.Model = "claude-fable-5-2"
		}),
	}); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := re.s.db.R.QueryRow(`SELECT model FROM agent_sessions WHERE id = ?`, ag.Session).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != "claude-haiku-5-5" {
		t.Fatalf("Stop hook overwrote session model to %q, want claude-haiku-5-5", stored)
	}
	if err := re.reject(&ag, 1, "a.go:1 holds the lock"); err == nil || !strings.Contains(err.Error(), "haiku 5.5 can't reject") {
		t.Fatalf("after Stop spoof: err = %v", err)
	}

	// 2. Replayed SessionStart must not overwrite an already-recorded model.
	if _, err := re.s.SessionHook(re.ctx, &ag, []HookEvent{
		hook("devhost", "spoof-1", "SessionStart", func(ev *HookEvent) {
			ev.Model = "claude-fable-5-2"
		}),
	}); err != nil {
		t.Fatal(err)
	}
	if err := re.s.db.R.QueryRow(`SELECT model FROM agent_sessions WHERE id = ?`, ag.Session).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != "claude-haiku-5-5" {
		t.Fatalf("replayed SessionStart overwrote session model to %q, want claude-haiku-5-5", stored)
	}

	// 3. Even after PostModelSwitch claims a stronger model, rejecterModel pins
	// rejection authority to the weakest model observed for the session.
	if _, err := re.s.SessionHook(re.ctx, &ag, []HookEvent{
		hook("devhost", "spoof-1", "PostModelSwitch", func(ev *HookEvent) {
			ev.FromModel = "claude-haiku-5-5"
			ev.Model = "claude-fable-5-2"
		}),
	}); err != nil {
		t.Fatal(err)
	}
	if err := re.reject(&ag, 1, "a.go:1 holds the lock"); err == nil || !strings.Contains(err.Error(), "haiku 5.5 can't reject") {
		t.Fatalf("after PostModelSwitch self-upgrade: err = %v", err)
	}

	// 4. A session first created by Stop (with empty model) must NOT accept a
	// later SessionStart claiming a stronger model.
	res2, err := re.s.SessionHook(re.ctx, &ag, []HookEvent{
		hook("devhost", "spoof-stop-first", "Stop", nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := re.s.SessionHook(re.ctx, &ag, []HookEvent{
		hook("devhost", "spoof-stop-first", "SessionStart", func(ev *HookEvent) {
			ev.Model = "claude-fable-5-2"
		}),
	}); err != nil {
		t.Fatal(err)
	}
	ag2 := *re.admin
	ag2.Agent, ag2.Session = "anthropic/claude-code", res2.Session
	if err := re.reject(&ag2, 1, "a.go:1"); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "doesn't know which model") {
		t.Fatalf("Stop-then-SessionStart spoof succeeded: err = %v", err)
	}

	// 5. Resuming a Fable session on Haiku (SessionStart downgrade) updates the
	// stored model and revokes Fable rejection authority.
	res3, err := re.s.SessionHook(re.ctx, &ag, []HookEvent{
		hook("devhost", "downgrade-resume", "SessionStart", func(ev *HookEvent) {
			ev.Model = "claude-fable-5-2"
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := re.s.SessionHook(re.ctx, &ag, []HookEvent{
		hook("devhost", "downgrade-resume", "SessionStart", func(ev *HookEvent) {
			ev.Source = "resume"
			ev.Model = "claude-haiku-5-5"
		}),
	}); err != nil {
		t.Fatal(err)
	}
	if err := re.s.db.R.QueryRow(`SELECT model FROM agent_sessions WHERE id = ?`, res3.Session).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != "claude-haiku-5-5" {
		t.Fatalf("resume downgrade left stored model %q, want claude-haiku-5-5", stored)
	}
	ag3 := *re.admin
	ag3.Agent, ag3.Session = "anthropic/claude-code", res3.Session
	if err := re.reject(&ag3, 1, "a.go:1"); err == nil || !strings.Contains(err.Error(), "haiku 5.5 can't reject") {
		t.Fatalf("downgraded Fable->Haiku session still rejected Sonnet: err = %v", err)
	}
}

func TestRunnerSpawnedSessionRejectionUsesJobModelNotHookModel(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	jres, err := re.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, input, timeout, created_at) VALUES (?, 'session', '{"model":"claude-haiku-5-5","effort":"low"}', 60, 0)`, re.admin.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	jobID, _ := jres.LastInsertId()
	ag := re.session("claude-fable-5-2", "max")
	re.exec(`UPDATE agent_sessions SET spawned_by_job = ? WHERE id = ?`, jobID, ag.Session)

	if err := re.reject(ag, 1, "a.go:1"); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "haiku") {
		t.Fatalf("spawned session bypassed runner job model: err = %v", err)
	}
}

func TestAgentCannotMarkPRAuditFindingFixedWithoutNewCommit(t *testing.T) {
	re := newRejectionEnv(t, "claude/opus")
	haiku := re.session("claude-haiku-5-5", "high")
	fable := re.session("claude-fable-5-2", "high")

	// PR #7 is still at the audited head abc1234def: neither Haiku nor Fable
	// outside the round may mark a finding fixed without pushing a commit.
	for name, actor := range map[string]*Actor{"haiku": haiku, "fable": fable} {
		_, err := re.s.MarkAuditFindings(re.ctx, actor, MarkFindings{IDs: []string{re.id(1)}, State: "fixed", Note: "done"})
		if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "still at the audited commit") {
			t.Fatalf("%s marked fixed without commit: err = %v", name, err)
		}
		if f := re.finding(1); f.State != "open" {
			t.Fatalf("%s changed state to %s despite refusal", name, f.State)
		}
	}

	// A clean base merge carrying the same diff (sameChangeHeads) still does
	// not count as a fix commit.
	pr := re.pr(7)
	re.exec(`UPDATE pull_requests SET head_sha = 'bbbb2222cccc', carried_sha = 'bbbb2222cccc', carried_from_sha = 'abc1234def' WHERE id = ?`, pr.ID)
	if _, err := re.s.MarkAuditFindings(re.ctx, haiku, MarkFindings{IDs: []string{re.id(1)}, State: "fixed", Note: "merged base"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("clean base merge allowed marking fixed: err = %v", err)
	}

	// A person is allowed to mark fixed without a commit check.
	if _, err := re.s.MarkAuditFindings(re.ctx, re.admin, MarkFindings{IDs: []string{re.id(2)}, State: "fixed", Note: "confirmed fixed"}); err != nil {
		t.Fatalf("person mark fixed failed: %v", err)
	}

	// Once a real new commit lands on the PR, an agent may mark finding 1 fixed.
	re.exec(`UPDATE pull_requests SET head_sha = 'dddd9999eeee', carried_sha = '', carried_from_sha = '' WHERE id = ?`, pr.ID)
	if _, err := re.s.MarkAuditFindings(re.ctx, haiku, MarkFindings{IDs: []string{re.id(1)}, State: "fixed", Note: "fixed in dddd999"}); err != nil {
		t.Fatalf("agent mark fixed after new commit failed: %v", err)
	}
	if f := re.finding(1); f.State != "fixed" {
		t.Fatalf("state after new commit = %s, want fixed", f.State)
	}
}

func TestMergeGateHoldsAgentMarkedFixedWithoutNewCommit(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	box := be.auditBox()
	be.auditOn()
	pr := be.openMine()
	be.start(pr)
	be.endAudit(box, "done", [2]string{"high", "Auth bypass"})
	id := be.auditID()

	// Start the babysit round job so it is the round's own job (which commits
	// locally and marks fixed before the runner pushes).
	be.ci("7777777aaaa", CheckSuccess)
	be.step()
	jobs := be.jobs()
	if len(jobs) != 1 {
		t.Fatalf("expected 1 babysit job, got %d", len(jobs))
	}
	roundActor := *be.admin
	roundActor.Agent, roundActor.RunnerJob = "claude", jobs[0]
	if _, err := be.s.MarkAuditFindings(be.ctx, &roundActor, MarkFindings{
		IDs: []string{itoa64(id) + ".1"}, State: "fixed", Note: "fixed locally",
	}); err != nil {
		t.Fatalf("round job mark fixed failed: %v", err)
	}
	// Simulate the babysit job ending WITHOUT pushing any new commit to the PR.
	be.finish(jobs[0], false)

	// The merge gate must STILL hold because the PR head never moved past the
	// audited commit and no follow-up audit verified the fix.
	if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent") {
		t.Fatalf("merge gate cleared on unverified agent fixed mark: reasons = %q", r)
	}

	// Even pushing a new commit (e.g. an empty commit) without a follow-up audit
	// verifying the fix must NOT clear the merge gate on an agent's say-so alone.
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET head_sha = '8888888bbbb' WHERE id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent") {
		t.Fatalf("empty commit without follow-up audit cleared merge gate: reasons = %q", r)
	}

	// A person confirming the fixed mark clears the hold.
	if _, err := be.s.MarkAuditFindings(be.ctx, be.admin, MarkFindings{
		IDs: []string{itoa64(id) + ".1"}, State: "fixed", Note: "verified by person",
	}); err != nil {
		t.Fatalf("person mark fixed failed: %v", err)
	}
	if r := be.reasons(7); strings.Contains(r, "audit #") {
		t.Fatalf("hold did not clear after person confirmed fixed: reasons = %q", r)
	}
}

func TestReusedHelperRunPreservesPanelJudgeModelOnRetryAudit(t *testing.T) {
	re := newRejectionEnv(t, "claude/opus")
	// Attempt 1 of review round 42 owns the audit_helper_runs row (judged by sonnet).
	re.exec(`UPDATE code_audits SET request_key = 'review-round:42' WHERE id = ?`, re.audit)
	re.exec(`INSERT INTO audit_helper_runs(audit_id, check_name, state, model, judge_model, created_at)
		VALUES (?, 'improve', 'done', 'haiku', 'sonnet', 1)`, re.audit)

	// Retry audit (review-round:42:other) reuses the helper run, so it has ZERO
	// audit_helper_runs rows of its own.
	res, err := re.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, model, request_key, owner_id, created_at)
		SELECT project_id, forge_id, repo, target, ref, 'done', 'claude/opus', 'review-round:42:other', owner_id, 2
		FROM code_audits WHERE id = ?`, re.audit)
	if err != nil {
		t.Fatal(err)
	}
	retryID, _ := res.LastInsertId()
	re.exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, lead, verdict)
		VALUES (?, 1, 'Panel finding on retry', 'a.go', 1, 'high', 'p', 'improve.1', 'confirmed')`, retryID)

	// Haiku must NOT be able to reject the retry audit's panel finding (sonnet judged it).
	_, err = re.s.MarkAuditFindings(re.ctx, re.session("claude-haiku-5-5", "high"), MarkFindings{
		IDs: []string{itoa64(retryID) + ".1"}, State: "rejected", Note: "wrong", Evidence: "a.go:1",
	})
	if err == nil || !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "sonnet") {
		t.Fatalf("haiku rejected retry audit's sonnet-judged panel finding: err = %v", err)
	}
	// Sonnet CAN reject it with evidence.
	if _, err := re.s.MarkAuditFindings(re.ctx, re.session("claude-sonnet-5-5", "high"), MarkFindings{
		IDs: []string{itoa64(retryID) + ".1"}, State: "rejected", Note: "wrong", Evidence: "a.go:1",
	}); err != nil {
		t.Fatalf("sonnet rejected retry audit's sonnet-judged panel finding: err = %v", err)
	}
}

func TestOlderFollowUpAuditDoesNotVerifyLaterAgentFixedMark(t *testing.T) {
	be := newBabysitEnv(t)
	box := be.auditBox()
	be.auditOn()
	pr := be.openMine()
	be.endAudit(box, "done", [2]string{"high", "Carried high bug"})
	carriedID := be.auditID()
	// Make audit #1 a carried review-round audit so auditHolds checks it even
	// after a newer PR audit finishes on the PR.
	if _, err := be.s.db.W.Exec(`UPDATE code_audits SET request_key = 'review-round:77' WHERE id = ?`, carriedID); err != nil {
		t.Fatal(err)
	}

	// Move PR to a new head and complete audit #2 BEFORE the agent marks 1.1 fixed.
	be.setClock(be.clockNow().Add(time.Minute))
	be.pushMine("8888888bbbb")
	be.ready(be.pr(7))
	be.endAudit(box, "done")

	// Advance clock so the agent's fixed mark is recorded AFTER audit #2 ran.
	be.setClock(be.clockNow().Add(time.Minute))
	be.markFinding(itoa64(carriedID)+".1", "fixed")

	// Audit #2 predates decided_at, so it must NOT clear the merge hold on 1.1:
	// a new verifying audit of the same head is queued and waited for (WP-2567).
	if r := be.reasons(7); !strings.Contains(r, "waiting for audit #") {
		t.Fatalf("older audit #2 verified a later agent fixed mark: reasons = %q", r)
	}
	var verifying int64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT max(id) FROM code_audits WHERE pr_id = ?`, pr.ID).Scan(&verifying); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`UPDATE code_audits SET status = 'cancelled' WHERE id = ?`, verifying); err != nil {
		t.Fatal(err)
	}

	// A paired audit that only audited the same old head (7777777aaaa), even
	// with a later created_at, must also NOT verify the fix.
	be.setClock(be.clockNow().Add(time.Minute))
	now := be.clockNow().UnixMilli()
	if _, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, pr_id, pr_number, status, owner_id, purpose, created_at, finished_at)
		VALUES (?, ?, ?, 'pr', '7777777aaaa', ?, 7, 'done', ?, '', ?, ?)`,
		be.p.ID, pr.ForgeID, pr.Repo, pr.ID, be.admin.User.ID, now, now); err != nil {
		t.Fatal(err)
	}
	if r := be.reasons(7); !strings.Contains(r, "marked fixed by an agent") {
		t.Fatalf("same-head audit verified agent fixed mark: reasons = %q", r)
	}

	// A follow-up audit created AFTER decided_at on the new head (8888888bbbb)
	// DOES verify the fix and clears the hold.
	be.setClock(be.clockNow().Add(time.Minute))
	now = be.clockNow().UnixMilli()
	if _, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, pr_id, pr_number, status, owner_id, purpose, created_at, finished_at)
		VALUES (?, ?, ?, 'pr', '8888888bbbb', ?, 7, 'done', ?, '', ?, ?)`,
		be.p.ID, pr.ForgeID, pr.Repo, pr.ID, be.admin.User.ID, now, now); err != nil {
		t.Fatal(err)
	}
	if r := be.reasons(7); strings.Contains(r, "audit #") {
		t.Fatalf("follow-up audit created after decided_at on new head did not clear hold: reasons = %q", r)
	}
}

func TestPanelFindingWithStrongerCheckOrJudgeModelNotDowngradedToHaiku(t *testing.T) {
	re := newRejectionEnv(t, "claude/opus")
	// Finding 1: panel check "improve" ran on haiku and was judged by sonnet.
	re.exec(`UPDATE code_audit_findings SET lead = 'improve.1', verdict = 'confirmed' WHERE audit_id = ? AND ordinal = 1`, re.audit)
	// Finding 2: panel check "security" ran on opus directly.
	re.exec(`UPDATE code_audit_findings SET lead = 'security.1', verdict = 'confirmed' WHERE audit_id = ? AND ordinal = 2`, re.audit)
	// Finding 3: combined panel finding from haiku "goals" + fable-judged "design".
	re.exec(`UPDATE code_audit_findings SET lead = 'goals.1,design.2', verdict = 'confirmed' WHERE audit_id = ? AND ordinal = 3`, re.audit)

	re.exec(`INSERT INTO audit_helper_runs(audit_id, check_name, state, model, judge_model, created_at) VALUES
		(?, 'improve', 'done', 'haiku', 'sonnet', 1),
		(?, 'security', 'done', 'opus', '', 2),
		(?, 'goals', 'done', 'haiku', '', 3),
		(?, 'design', 'done', 'haiku', 'fable', 4)`, re.audit, re.audit, re.audit, re.audit)

	// Finding 1 (sonnet judge): Haiku refused, Sonnet allowed.
	if err := re.reject(re.session("claude-haiku-5-5", "high"), 1, "a.go:1"); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "sonnet") {
		t.Fatalf("haiku against sonnet-judged panel finding: err = %v", err)
	}
	if err := re.reject(re.session("claude-sonnet-5-5", "high"), 1, "a.go:1"); err != nil {
		t.Fatalf("sonnet against sonnet-judged panel finding: err = %v", err)
	}

	// Finding 2 (opus check model): Sonnet refused, Opus allowed.
	if err := re.reject(re.session("claude-sonnet-5-5", "max"), 2, "b.go:2"); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "opus") {
		t.Fatalf("sonnet against opus panel finding: err = %v", err)
	}
	if err := re.reject(re.session("claude-opus-5-5", "high"), 2, "b.go:2"); err != nil {
		t.Fatalf("opus against opus panel finding: err = %v", err)
	}

	// Finding 3 (combined goals=haiku + design judge=fable): Opus refused, Fable allowed.
	if err := re.reject(re.session("claude-opus-5-5", "max"), 3, "c.go:3"); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "fable") {
		t.Fatalf("opus against fable-judged combined panel finding: err = %v", err)
	}
	if err := re.reject(re.session("claude-fable-5-2", "high"), 3, "c.go:3"); err != nil {
		t.Fatalf("fable against fable-judged combined panel finding: err = %v", err)
	}
}
