package core

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core/stages"
)

func attachTestRepo(t *testing.T, e *env, p *Project, repo string) int64 {
	t.Helper()
	var forgeID int64
	if err := e.s.db.W.QueryRowContext(e.ctx, `INSERT INTO forges(name, kind, base_url, created_at) VALUES (?, 'forgejo', 'https://git.example.test', ?) RETURNING id`,
		"forge-"+repo, e.s.nowMS()).Scan(&forgeID); err != nil {
		t.Fatalf("insert forge: %v", err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?,?,?,?)`,
		p.ID, forgeID, repo, e.s.nowMS()); err != nil {
		t.Fatalf("insert project_repo: %v", err)
	}
	return forgeID
}

func registerAuditRunner(a *apEnv) {
	a.runner(a.admin, "audit-box", func(r *RunnerRegistration) {
		r.Features = []string{FeatureAutopilot, "audit", "audit-scope"}
		r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
	})
}

// TestStructuredStageLaunchesRealAuditAndAutoSettles proves C5 fixes end-to-end:
//  1. FinishStructuredStage launches a real independent code_audits row (purpose=stage_review)
//     with Round 1 competent model pinning.
//  2. When that real audit finishes with findings, onStageAuditEvent transitions the stage to
//     revising, records findings in Reflexion, and queues a blind revision prompt on the session.
//  3. When the final allowed round still returns findings, the stage FAILS (never falls through
//     to done/passed) and records outcome='failed' on structured_decisions.
func TestStructuredStageLaunchesRealAuditAndAutoSettles(t *testing.T) {
	a := newAPEnv(t)
	registerAuditRunner(a)
	e := a.env
	attachTestRepo(t, e, a.p, "jess/app")

	// Configure a 2-stage workflow with max_review_rounds=2 and explicit Round 1 & Round 2 models.
	cfg := stages.DefaultConfig()
	cfg.Stages = []StructuredStageSpec{
		{
			ID:                  "plan",
			Name:                "Plan",
			Enabled:             true,
			FreshSession:        true,
			Blind:               true,
			NonDiffReview:       true,
			ReviewEnabled:       true,
			FirstReviewModel:    "cursor/grok-4.7-high",
			FollowupReviewModel: "claude/sonnet",
			MaxReviewRounds:     2,
			Instructions:        "Write the plan.",
			DoneCondition:       "Plan covers edge cases.",
		},
		{
			ID:            "implement",
			Name:          "Implement",
			Enabled:       true,
			FreshSession:  true,
			Blind:         true,
			ReviewEnabled: false,
			Instructions:  "Build it.",
		},
	}
	if _, err := e.s.SaveStructuredConfig(e.ctx, e.admin, a.p.Key, "", SaveStructuredConfigIn{Config: cfg}); err != nil {
		t.Fatalf("save config: %v", err)
	}

	iss := e.issue(e.admin, IssueInput{Project: a.p.Key, Title: "Harden OAuth token flow", Agent: "claude"})
	agentActor := &Actor{User: e.admin.User, Agent: "anthropic/claude-opus-5-5", Session: a.session}

	runs, err := e.s.StartStructuredWorkflow(e.ctx, agentActor, a.p.Key, iss.Key, "jess/app", "feat/oauth", "/tmp/wt-oauth")
	if err != nil || len(runs) != 2 {
		t.Fatalf("start workflow: runs=%d err=%v", len(runs), err)
	}

	// Round 1: finish plan -> MUST launch a real code_audits row with FirstReviewModel.
	fin1, err := e.s.FinishStructuredStage(e.ctx, agentActor, a.p.Key, iss.Key, StageFinishInput{
		Summary:     "Drafted plan for OAuth token validation",
		ArtifactRef: "PL42",
	})
	if err != nil {
		t.Fatalf("finish round 1: %v", err)
	}
	if !fin1.ReviewWait || fin1.AuditID == 0 {
		t.Fatalf("expected real audit launched on round 1, got %+v", fin1)
	}
	if fin1.ReviewerModel != "cursor/grok-4.7-high" {
		t.Fatalf("expected Round 1 competent model cursor/grok-4.7-high, got %q", fin1.ReviewerModel)
	}
	aud1, err := e.s.auditRow(e.ctx, fin1.AuditID)
	if err != nil || aud1.Purpose != AuditStageReview {
		t.Fatalf("expected stage_review code_audit, got %+v err=%v", aud1, err)
	}

	// Simulate real audit #1 settling with 1 high finding -> auto-transitions to revising with Reflexion.
	e.s.endAudit(e.ctx, aud1, AuditDone, "cursor/grok-4.7-high", &auditAnswer{
		Summary: "Found gap",
		Findings: []CodeAuditFinding{
			{Severity: "high", Path: "internal/auth/oauth.go", Line: 42, Title: "Missing state nonce check", Problem: "CSRF risk on callback"},
		},
	})

	after1, err := e.s.GetIssueStageRuns(e.ctx, e.admin, a.p.Key, iss.Key)
	if err != nil || len(after1) != 2 {
		t.Fatalf("get stages after round 1: %+v err=%v", after1, err)
	}
	if after1[0].State != StructuredStageRevising {
		t.Fatalf("expected stage 0 state=revising after round 1 finding, got %q", after1[0].State)
	}
	if len(after1[0].Reflexion) != 1 || after1[0].Reflexion[0].Findings != 1 {
		t.Fatalf("expected Reflexion ledger recorded, got %+v", after1[0].Reflexion)
	}

	// Verify the revision prompt delivered to session_messages contains the Reflexion finding
	// and does NOT leak upcoming stage names ("Implement") or stage counts ("1/2").
	var deliveredBody string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT body FROM session_messages WHERE session_id = ? AND step_key LIKE 'stage:%' ORDER BY id DESC LIMIT 1`, a.session).Scan(&deliveredBody); err != nil {
		t.Fatalf("expected revision prompt queued on session: %v", err)
	}
	if !strings.Contains(deliveredBody, "Missing state nonce check") {
		t.Fatalf("revision prompt missing Reflexion finding:\n%s", deliveredBody)
	}
	if strings.Contains(deliveredBody, "1/2") || strings.Contains(deliveredBody, "Implement") {
		t.Fatalf("blind revision prompt leaked workflow structure:\n%s", deliveredBody)
	}

	// Round 2 (final round): finish plan again -> launches follow-up model (claude/sonnet).
	fin2, err := e.s.FinishStructuredStage(e.ctx, agentActor, a.p.Key, iss.Key, StageFinishInput{
		Summary: "Updated plan with nonce validation",
	})
	if err != nil {
		t.Fatalf("finish round 2: %v", err)
	}
	if fin2.ReviewerModel != "claude/sonnet" || fin2.AuditID == fin1.AuditID {
		t.Fatalf("expected round 2 follow-up model claude/sonnet & new audit, got %+v", fin2)
	}

	// Simulate real audit #2 STILL finding an issue on the final round -> MUST FAIL, never pass!
	aud2, err := e.s.auditRow(e.ctx, fin2.AuditID)
	if err != nil {
		t.Fatalf("load audit 2: %v", err)
	}
	e.s.endAudit(e.ctx, aud2, AuditDone, "claude/sonnet", &auditAnswer{
		Summary: "Still broken",
		Findings: []CodeAuditFinding{
			{Severity: "high", Path: "internal/auth/oauth.go", Line: 55, Title: "Nonce not bound to session"},
		},
	})

	after2, err := e.s.GetIssueStageRuns(e.ctx, e.admin, a.p.Key, iss.Key)
	if err != nil {
		t.Fatalf("get stages after final round: %v", err)
	}
	if after2[0].State != StructuredStageFailed {
		t.Fatalf("CRITICAL C5: final-round findings MUST fail the stage, got state=%q", after2[0].State)
	}
	if after2[1].State != StructuredStageSkipped {
		t.Fatalf("expected remaining pending stage to be skipped after failure, got %q", after2[1].State)
	}
	stats, err := e.s.GetStrategyOutcomes(e.ctx, e.admin, a.p.Key, "", 30)
	if err != nil || len(stats.Buckets) != 1 || stats.Buckets[0].Failed != 1 || stats.Buckets[0].TotalFindings != 2 {
		t.Fatalf("expected failed outcome with 2 findings recorded, got %+v err=%v", stats, err)
	}
}

// TestStructuredStageAuthFreshSessionAndCrossProject proves:
//   - Agents cannot self-settle their own review with [] (C5) or abort (H8).
//   - Cross-project SettleStructuredStage / StartStructuredWorkflow returns ErrNotFound (C3).
//   - Direct human clean settle advances next stage and enqueues a fresh-session JobAutopilot
//     carrying the pinned Worktree when FreshSession=true (C5).
func TestStructuredStageAuthFreshSessionAndCrossProject(t *testing.T) {
	a := newAPEnv(t)
	registerAuditRunner(a)
	e := a.env
	attachTestRepo(t, e, a.p, "jess/app")
	otherProj := e.project(e.admin, "Other", "")

	iss := e.issue(e.admin, IssueInput{Project: a.p.Key, Title: "Auth migration", Agent: "claude"})
	agentActor := &Actor{User: e.admin.User, Agent: "anthropic/claude-opus-5-5", Session: a.session}

	// Cross-project StartStructuredWorkflow must fail with ErrNotFound (C3).
	if _, err := e.s.StartStructuredWorkflow(e.ctx, e.admin, otherProj.Key, iss.Key, "", "", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound on cross-project StartStructuredWorkflow, got %v", err)
	}

	if _, err := e.s.StartStructuredWorkflow(e.ctx, agentActor, a.p.Key, iss.Key, "jess/app", "wp-auth", "/tmp/.claude/worktrees/wp-auth"); err != nil {
		t.Fatalf("start workflow: %v", err)
	}
	if _, err := e.s.FinishStructuredStage(e.ctx, agentActor, a.p.Key, iss.Key, StageFinishInput{Summary: "Plan done"}); err != nil {
		t.Fatalf("finish plan: %v", err)
	}

	// C5: Agent trying to self-settle with [] MUST be rejected with ErrForbidden.
	if _, err := e.s.SettleStructuredStage(e.ctx, agentActor, a.p.Key, iss.Key, nil); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden when agent tries to self-settle, got %v", err)
	}
	// H8: Agent trying to abort its own structured workflow MUST be rejected with ErrForbidden.
	if _, err := e.s.AbortStructuredWorkflow(e.ctx, agentActor, a.p.Key, iss.Key, "skip"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden when agent tries to abort, got %v", err)
	}
	// C3: Cross-project SettleStructuredStage MUST return ErrNotFound.
	if _, err := e.s.SettleStructuredStage(e.ctx, e.admin, otherProj.Key, iss.Key, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound on cross-project settle, got %v", err)
	}

	// Direct human settles cleanly -> advances to Stage 2 (tdd_tests) and enqueues a fresh
	// session JobAutopilot carrying the same Worktree.
	jobsBefore := len(a.jobs)
	res, err := e.s.SettleStructuredStage(e.ctx, e.admin, a.p.Key, iss.Key, nil)
	if err != nil {
		t.Fatalf("human settle: %v", err)
	}
	if res.NextStage == nil || res.NextStage.StageID != "tdd_tests" || res.NextStage.Worktree != "/tmp/.claude/worktrees/wp-auth" {
		t.Fatalf("expected advance to tdd_tests preserving worktree, got %+v", res.NextStage)
	}
	foundFreshJob := false
	for _, j := range a.jobs[jobsBefore:] {
		if j.Kind == JobAutopilot && j.Source == "structured_stage" {
			var payload AutopilotJob
			if json.Unmarshal(j.Input, &payload) == nil && payload.Worktree == "/tmp/.claude/worktrees/wp-auth" && payload.Key == iss.Key {
				foundFreshJob = true
			}
		}
	}
	if !foundFreshJob {
		t.Fatalf("expected FreshSession=true to enqueue JobAutopilot carrying worktree, jobs=%+v", a.jobs[jobsBefore:])
	}
}

// TestStructuredRepoOverrideAndAbort proves H8 fixes:
// - FinishStructuredStage honors the repository's config override (not project default "").
// - AbortStructuredWorkflow cancels active stages and in-flight audits and unblocks ship.
func TestStructuredRepoOverrideAndAbort(t *testing.T) {
	a := newAPEnv(t)
	registerAuditRunner(a)
	e := a.env
	attachTestRepo(t, e, a.p, "jess/fast-repo")
	attachTestRepo(t, e, a.p, "jess/strict-repo")

	// Repo override disables review on plan for jess/fast-repo.
	fastCfg := stages.DefaultConfig()
	fastCfg.Stages[0].ReviewEnabled = false
	if _, err := e.s.SaveStructuredConfig(e.ctx, e.admin, a.p.Key, "jess/fast-repo", SaveStructuredConfigIn{Config: fastCfg}); err != nil {
		t.Fatalf("save repo override: %v", err)
	}

	issFast := e.issue(e.admin, IssueInput{Project: a.p.Key, Title: "Fast repo task", Agent: "claude"})
	if _, err := e.s.StartStructuredWorkflow(e.ctx, e.admin, a.p.Key, issFast.Key, "jess/fast-repo", "feat/fast", "/tmp/wt-fast"); err != nil {
		t.Fatalf("start fast workflow: %v", err)
	}
	fin, err := e.s.FinishStructuredStage(e.ctx, e.admin, a.p.Key, issFast.Key, StageFinishInput{Summary: "Plan done"})
	if err != nil {
		t.Fatalf("finish fast stage: %v", err)
	}
	if fin.ReviewWait || fin.NextStage == nil || fin.NextStage.StageID != "tdd_tests" {
		t.Fatalf("H8: expected repo override (review_enabled=false) to advance immediately, got %+v", fin)
	}

	// Abort on strict-repo cancels the active audit and unblocks checkStructuredShipGate.
	issStrict := e.issue(e.admin, IssueInput{Project: a.p.Key, Title: "Strict repo task", Agent: "claude"})
	if _, err := e.s.StartStructuredWorkflow(e.ctx, e.admin, a.p.Key, issStrict.Key, "jess/strict-repo", "feat/strict", "/tmp/wt-strict"); err != nil {
		t.Fatalf("start strict workflow: %v", err)
	}
	finStrict, err := e.s.FinishStructuredStage(e.ctx, e.admin, a.p.Key, issStrict.Key, StageFinishInput{Summary: "Plan ready"})
	if err != nil || finStrict.AuditID == 0 {
		t.Fatalf("finish strict stage: %+v err=%v", finStrict, err)
	}
	if gate := e.s.checkStructuredShipGate(e.ctx, issStrict.ID, issStrict.Key); gate == "" {
		t.Fatalf("expected ship gate to block while stage review is running")
	}
	aborted, err := e.s.AbortStructuredWorkflow(e.ctx, e.admin, a.p.Key, issStrict.Key, "human override")
	if err != nil || aborted.AbortedStages != 5 || aborted.CancelledAudits != 1 {
		t.Fatalf("abort workflow: %+v err=%v", aborted, err)
	}
	aud, err := e.s.auditRow(e.ctx, finStrict.AuditID)
	if err != nil || aud.Status != AuditCancelled {
		t.Fatalf("expected in-flight stage audit to be cancelled on abort, got %+v err=%v", aud, err)
	}
	if gate := e.s.checkStructuredShipGate(e.ctx, issStrict.ID, issStrict.Key); gate != "" {
		t.Fatalf("expected ship gate cleared after abort, got %q", gate)
	}
}

// TestStructuredAutopilotOffAndSweepProtection proves H8 fixes:
// - When autopilot is OFF, autopilotAtStop does NOT fire a structured stage hold.
// - When autopilot is ON, autopilotAtStop holds the session for stage progression.
// - autopilotHeld includes active structured stage worktrees so runner sweeps keep them.
func TestStructuredAutopilotOffAndSweepProtection(t *testing.T) {
	a := newAPEnv(t)
	e := a.env
	iss := e.issue(e.admin, IssueInput{Project: a.p.Key, Title: "Stage hold check", Agent: "claude"})
	if _, err := e.s.StartStructuredWorkflow(e.ctx, e.admin, a.p.Key, iss.Key, "", "feat/hold", "/tmp/.claude/worktrees/wp-hold"); err != nil {
		t.Fatalf("start workflow: %v", err)
	}

	// Verify autopilotHeld protects the active stage's worktree.
	x, err := scanSession(e.s.db.R.QueryRowContext(e.ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, a.session), e.s.nowMS())
	if err != nil {
		t.Fatalf("load session: %v", err)
	}
	held, err := e.s.autopilotHeld(e.ctx, x)
	if err != nil {
		t.Fatalf("autopilotHeld: %v", err)
	}
	foundWT := false
	for _, h := range held {
		if h.Key == iss.Key && h.Cwd == "/tmp/.claude/worktrees/wp-hold" {
			foundWT = true
		}
	}
	if !foundWT {
		t.Fatalf("H8: expected autopilotHeld to protect active stage worktree, got %+v", held)
	}

	// Record a completed agent_runs row in this session so autopilotAtStop reaches the autopilot check.
	now := e.s.nowMS()
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_runs(issue_id, agent, session_id, started_at, ended_at, outcome)
		VALUES (?, 'anthropic/claude-code', ?, ?, ?, 'done')`, iss.ID, a.session, now-10000, now-1000); err != nil {
		t.Fatalf("insert agent_run: %v", err)
	}

	// With autopilot ON -> stage hold fires.
	var noteOn string
	if err := e.s.write(e.ctx, SystemActor(), func(t *tx) error {
		var err error
		noteOn, err = e.s.autopilotAtStop(e.ctx, t, x, &HookEvent{SessionID: x.CLIID, Event: "Stop"})
		return err
	}); err != nil {
		t.Fatalf("autopilotAtStop (on): %v", err)
	}
	if !strings.Contains(noteOn, "structured stage") {
		t.Fatalf("expected structured stage hold when autopilot is ON, got %q", noteOn)
	}

	// Turn autopilot OFF -> stage hold MUST NOT fire (H8).
	if _, err := e.s.SetAutopilot(e.ctx, e.admin, a.p.Key, AutopilotSettingInput{Enabled: ptrOf(false)}); err != nil {
		t.Fatalf("disable autopilot: %v", err)
	}
	var noteOff string
	if err := e.s.write(e.ctx, SystemActor(), func(t *tx) error {
		var err error
		noteOff, err = e.s.autopilotAtStop(e.ctx, t, x, &HookEvent{SessionID: x.CLIID, Event: "Stop"})
		return err
	}); err != nil {
		t.Fatalf("autopilotAtStop (off): %v", err)
	}
	if strings.Contains(noteOff, "structured stage") {
		t.Fatalf("H8: stage hold MUST NOT fire when autopilot is OFF, got %q", noteOff)
	}
}

// TestStructuredSignalsProjectScopedLiveAgentNextAndWorkflowSteps proves H9, C5, and H15:
//   - Escapes are strictly scoped to the issue's project (another project's escapes are excluded).
//   - Hotspots, importers, prior failures, and word-boundary sensitive area are populated live.
//   - AgentNext evaluates strategy automatically (high-risk -> structured blind prompt; low-risk -> oneshot).
//   - WorkflowStep new fields (Blind, FreshSession, ReviewEnabled, FirstReviewModel, MaxReviewRounds,
//     DoneCondition) are read live when an issue uses a Workflow.
func TestStructuredSignalsProjectScopedLiveAgentNextAndWorkflowSteps(t *testing.T) {
	e := newEnv(t)
	projA := e.project(e.admin, "Alpha", "")
	projB := e.project(e.admin, "Beta", "")
	forgeA := attachTestRepo(t, e, projA, "acme/alpha")
	forgeB := attachTestRepo(t, e, projB, "acme/beta")

	// Seed an escape on internal/billing/charge.go ONLY in projB (must NOT leak into projA).
	now := e.s.nowMS()
	issB := e.issue(e.admin, IssueInput{Project: projB.Key, Title: "Beta bug", Agent: "any"})
	var prBID int64
	if err := e.s.db.W.QueryRowContext(e.ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, state, head_ref, base_ref, url, created_at, updated_at)
		VALUES (?, 'acme/beta', 1, 'Fix beta', 'merged', 'fix/b', 'main', 'https://git.example.test/acme/beta/pulls/1', ?, ?) RETURNING id`,
		forgeB, now, now).Scan(&prBID); err != nil {
		t.Fatalf("insert prB: %v", err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO fix_traces(pr_id, fix_sha, method, traced_at) VALUES (?, 'abc123', 'szz', ?)`, prBID, now); err != nil {
		t.Fatalf("insert fix_trace: %v", err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO fix_trace_files(pr_id, path, lines) VALUES (?, 'internal/billing/charge.go', 20)`, prBID); err != nil {
		t.Fatalf("insert fix_trace_files: %v", err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO escapes(issue_id, pr_id, project_id, stage, detector, fixed_at, created_at) VALUES (?, ?, ?, 'prod', 'human', ?, ?)`,
		issB.ID, prBID, projB.ID, now, now); err != nil {
		t.Fatalf("insert escape in projB: %v", err)
	}

	// Seed code_summary_files hotspot + high importers for projA on internal/billing/charge.go.
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE project_repos SET forge_repo_id = 101 WHERE project_id = ? AND forge_id = ?`, projA.ID, forgeA); err != nil {
		t.Fatalf("set forge_repo_id: %v", err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO code_summaries(forge_id, forge_repo_id, repo, commit_sha, indexed_at, uploaded_at, files)
		VALUES (?, 101, 'acme/alpha', 'deadbeef', ?, ?, 1)`, forgeA, now, now); err != nil {
		t.Fatalf("insert code_summary: %v", err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO code_summary_files(forge_id, forge_repo_id, path, importers, hotspot, fixes)
		VALUES (?, 101, 'internal/billing/charge.go', 28, 1, 4)`, forgeA); err != nil {
		t.Fatalf("insert code_summary_files: %v", err)
	}

	// Issue in projA naming "Author" and internal/billing/charge.go:
	// - PrepEscapes MUST be 0 (projB's escape must not leak!)
	// - HasSensitiveArea MUST be false ("Author" must not match "auth"!)
	// - PrepHotspots == 1, PrepMaxImporters == 28!
	issA := e.issue(e.admin, IssueInput{
		Project:     projA.Key,
		Title:       "Update Author display in internal/billing/charge.go",
		Description: "Format author label in internal/billing/charge.go.",
		Agent:       "any",
	})
	dec, err := e.s.EvaluateTaskStrategy(e.ctx, e.admin, projA.Key, issA.Key, "acme/alpha", "", false)
	if err != nil {
		t.Fatalf("evaluate strategy: %v", err)
	}
	if dec.Signals.PrepEscapes != 0 {
		t.Fatalf("H9: projB escape leaked into projA! PrepEscapes=%d", dec.Signals.PrepEscapes)
	}
	if dec.Signals.HasSensitiveArea {
		t.Fatalf("H9: 'Author' falsely matched HasSensitiveArea!")
	}
	if dec.Signals.PrepHotspots != 1 || dec.Signals.PrepMaxImporters != 28 {
		t.Fatalf("H9: expected live code_summary_files signals (hotspots=1, importers=28), got %+v", dec.Signals)
	}

	// Live AgentNext test: routine task stays oneshot; Workflow with new WorkflowStep fields (H15)
	// launches structured stages automatically with those exact fields!
	tok, _, err := e.s.CreateToken(e.ctx, e.admin, TokenSpec{Name: "claude", Agent: "anthropic/claude-sonnet-5-5"})
	if err != nil {
		t.Fatalf("create token: %v", err)
	}
	agentActor, err := e.s.TokenActor(e.ctx, tok)
	if err != nil {
		t.Fatalf("token actor: %v", err)
	}

	wf, err := e.s.CreateWorkflow(e.ctx, e.admin, projA.Key, WorkflowInput{
		Name: ptr("Blind TDD"),
		Steps: &[]WorkflowStep{
			{
				Name:             "Design",
				Instructions:     "Write design doc.",
				FreshSession:     true,
				Blind:            true,
				ReviewEnabled:    true,
				FirstReviewModel: "claude/sonnet",
				MaxReviewRounds:  2,
				DoneCondition:    "Design covers all invariants.",
			},
			{
				Name:          "Ship",
				Instructions:  "Ship cleanly.",
				FreshSession:  true,
				Blind:         true,
				ReviewEnabled: false,
			},
		},
	})
	if err != nil {
		t.Fatalf("create workflow with new fields: %v", err)
	}
	issWF := e.issue(e.admin, IssueInput{
		Project:  projA.Key,
		Title:    "Workflow-driven task",
		Agent:    "any",
		Priority: "urgent",
		Workflow: wf.Name,
	})
	task, err := e.s.AgentNext(e.ctx, agentActor, AgentQuery{Project: projA.Key})
	if err != nil || task == nil || task.Issue.Key != issWF.Key {
		t.Fatalf("AgentNext: task=%+v err=%v", task, err)
	}
	if task.StructuredStage == nil || task.StructuredStage.StageName != "Design" || !task.StructuredStage.Blind || !task.StructuredStage.FreshSession || task.StructuredStage.FirstReviewModel != "claude/sonnet" || task.StructuredStage.MaxRounds != 2 || task.StructuredStage.DoneCondition != "Design covers all invariants." {
		t.Fatalf("H15/C5: expected WorkflowStep fields live on AgentNext StructuredStage, got %+v", task.StructuredStage)
	}
	if !strings.Contains(task.StagePrompt, "Design covers all invariants.") || strings.Contains(task.StagePrompt, "1/2") {
		t.Fatalf("expected blind StagePrompt with DoneCondition, got:\n%s", task.StagePrompt)
	}
}
