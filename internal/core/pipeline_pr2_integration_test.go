package core

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core/pipeline"
)

// TestPR2TriagePathsReachTestsChecklistAndGateDiffTypes proves end-to-end that
// TriageFeatures.Paths serializes into review_triage, roundHelpers reads it
// (and falls back across rounds), injects all matched WP-2064 domain checklists
// into the tests prompt, gates inapplicable checks on docs_only diffs, honors
// reporter_agent for unstated_expectations, and includes <author_claims>.
func TestPR2TriagePathsReachTestsChecklistAndGateDiffTypes(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	p := e.project(e.admin, "WP", "kanban")
	now := e.s.nowMS()

	// Opt user in to expanded checks.
	if _, err := e.s.SaveUserPipelineDefaults(ctx, e.admin, SaveUserPipelineDefaultsInput{ExpandedChecks: boolPtr(true)}); err != nil {
		t.Fatalf("SaveUserPipelineDefaults: %v", err)
	}

	// Create human-filed issue and agent-filed issue.
	humanIssue, err := e.s.CreateIssue(ctx, e.admin, IssueInput{Project: p.Key, Title: "Human task"})
	if err != nil {
		t.Fatalf("CreateIssue human: %v", err)
	}
	agentActor := &Actor{User: e.admin.User, Agent: "claude/sonnet"}
	agentIssue, err := e.s.CreateIssue(ctx, agentActor, IssueInput{Project: p.Key, Title: "Agent task"})
	if err != nil {
		t.Fatalf("CreateIssue agent: %v", err)
	}

	sRes, err := e.s.db.W.ExecContext(ctx,
		`INSERT INTO agent_sessions(user_id, machine, cli_id, issue_id, started_at, last_seen_at) VALUES (?, 'box', 'c1', ?, ?, ?)`,
		e.admin.ID(), humanIssue.ID, now, now)
	if err != nil {
		t.Fatalf("insert session: %v", err)
	}
	sessID, _ := sRes.LastInsertId()

	makeRound := func(issueID int64, numstat string, bp beforePR) *roundRow {
		bpRaw, _ := json.Marshal(bp)
		var roundID int64
		err := e.s.write(ctx, e.admin, func(t *tx) error {
			if err := t.QueryRowContext(ctx,
				`INSERT INTO work_log(kind, session_id, issue_id, state, before_pr, created_at, updated_at) VALUES ('review', ?, ?, 'pending', ?, ?, ?) RETURNING id`,
				sessID, issueID, string(bpRaw), now, now).Scan(&roundID); err != nil {
				return err
			}
			feats := triageFeatures(&ChangeFacts{Numstat: numstat})
			tr := &triageRow{
				issueID:   issueID,
				projectID: p.ID,
				repo:      bp.Repo,
				head:      bp.Branch,
				base:      bp.Base,
				decision:  triageDecision{Rule: triageNormal, Action: triageReview},
				features:  feats,
				at:        now,
			}
			return tr.insert(ctx, t, roundID)
		})
		if err != nil {
			t.Fatalf("insert round+triage: %v", err)
		}
		return &roundRow{id: roundID, issueID: issueID, sessionID: sql.NullInt64{Int64: sessID, Valid: true}}
	}

	// 1. Multi-domain code diff on human-filed task.
	numstat := strings.Join([]string{
		"12\t0\tinternal/db/migrations/0232_foo.sql",
		"15\t2\tinternal/api/auth_handler.go",
		"10\t1\tinternal/core/worker_pool.go",
		"8\t0\tweb/src/pages/Settings.tsx",
		"5\t0\tinternal/core/json_parser.go",
	}, "\n")
	bp := beforePR{
		Project: p.Key,
		Repo:    "owner/app",
		Branch:  "feat/multi",
		Base:    "main",
		Message: "Implemented full auth and parser",
		Summary: "All tests pass 100%",
	}
	rHuman := makeRound(humanIssue.ID, numstat, bp)
	h, err := e.s.roundHelpers(ctx, rHuman, "Task context")
	if err != nil {
		t.Fatalf("roundHelpers(human): %v", err)
	}
	if h.DiffType != pipeline.DiffCode && h.DiffType != pipeline.DiffMixed {
		t.Fatalf("expected code/mixed diff_type, got %q", h.DiffType)
	}
	if !strings.Contains(h.Context, "<author_claims>") || !strings.Contains(h.Context, "Implemented full auth and parser") {
		t.Fatalf("expected <author_claims> with ship message in helper context, got: %s", h.Context)
	}
	var testsAsk string
	hasUnstated, hasImprove := false, false
	for _, pc := range h.Panel {
		switch pc.Name {
		case "tests":
			testsAsk = pc.Ask
		case "unstated_expectations":
			hasUnstated = true
		case "improve":
			hasImprove = true
			if pc.Tier != pipeline.TierProposeJudge || pc.JudgePrompt == "" || pc.JudgeModel == "" {
				t.Fatalf("expected improve check to carry propose_judge tier + judge prompt/model, got %+v", pc)
			}
		}
	}
	if !hasUnstated || !hasImprove {
		t.Fatalf("expected unstated_expectations (%v) and improve (%v) for human task with expanded_checks=true", hasUnstated, hasImprove)
	}
	for _, want := range []string{"Domain: Data & persistence", "Domain: API & security", "Domain: Concurrency", "Domain: Frontend UI", "Domain: Parsers, codecs & data transforms"} {
		if !strings.Contains(testsAsk, want) {
			t.Fatalf("tests check ask missing %q (triage Paths failed to reach prompt)", want)
		}
	}

	// 2. Agent-filed task must NOT include human-only unstated_expectations.
	rAgent := makeRound(agentIssue.ID, "10\t0\tinternal/core/foo.go\n", beforePR{Project: p.Key, Repo: "owner/app", Branch: "feat/agent", Base: "main"})
	hAgent, err := e.s.roundHelpers(ctx, rAgent, "")
	if err != nil {
		t.Fatalf("roundHelpers(agent): %v", err)
	}
	for _, pc := range hAgent.Panel {
		if pc.Name == "unstated_expectations" {
			t.Fatalf("agent-filed issue should not include human-only unstated_expectations check")
		}
	}

	// 3. Pure docs_only diff must gate off code-only checks (tests, design, concurrency, improve).
	rDocs := makeRound(humanIssue.ID, "5\t1\tdocs/DEPLOY.md\n", beforePR{Project: p.Key, Repo: "owner/app", Branch: "docs/only", Base: "main"})
	hDocs, err := e.s.roundHelpers(ctx, rDocs, "")
	if err != nil {
		t.Fatalf("roundHelpers(docs): %v", err)
	}
	if hDocs.DiffType != pipeline.DiffDocsOnly {
		t.Fatalf("expected DiffType=%q, got %q", pipeline.DiffDocsOnly, hDocs.DiffType)
	}
	for _, pc := range hDocs.Panel {
		if pc.Name == "tests" || pc.Name == "design" || pc.Name == "concurrency" || pc.Name == "improve" {
			t.Fatalf("docs_only diff should have gated off %q", pc.Name)
		}
	}
}

// TestPR2DeterministicGatesBlockAcrossAllShipPathsAndSurfaceWarnings proves
// that deterministic gates run on human open, --skip-review, PreflightShip,
// and record server-derived telemetry without discarding warnings.
func TestPR2DeterministicGatesBlockAcrossAllShipPathsAndSurfaceWarnings(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	sf := newShipForge()
	e.s.Forges = sf
	p := e.project(e.admin, "App", "")
	f, err := e.s.CreateForge(ctx, e.admin, ForgeInput{Kind: str("forgejo"), BaseURL: str("https://git.example.com")})
	if err != nil {
		t.Fatalf("CreateForge: %v", err)
	}
	if _, err := e.s.AddProjectRepo(ctx, e.admin, p.Key, f.ID, "owner/app", false); err != nil {
		t.Fatalf("AddProjectRepo: %v", err)
	}
	if _, err := e.s.UpdateForge(ctx, e.admin, f.ID, ForgeInput{Token: str("tok")}); err != nil {
		t.Fatalf("UpdateForge: %v", err)
	}
	iss, err := e.s.CreateIssue(ctx, e.admin, IssueInput{Project: p.Key, Title: "Ship gated change"})
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}

	secretDiff := "diff --git a/internal/app/cfg.go b/internal/app/cfg.go\n" +
		"--- a/internal/app/cfg.go\n+++ b/internal/app/cfg.go\n" +
		"@@ -0,0 +1,2 @@\n+package app\n+const key = \"ghp_1234567890abcdef1234567890abcdef1234\"\n" // wp:allow-secret

	// 1. PreflightShip detects blocking secret BEFORE push.
	pre, err := e.s.PreflightShip(ctx, e.admin, PreflightShipInput{
		Project: p.Key, Repo: "owner/app", Head: "feat/secret", Issue: iss.Key,
		Change: &ChangeFacts{Numstat: "2\t0\tinternal/app/cfg.go\n", Diff: secretDiff},
	})
	if err != nil {
		t.Fatalf("PreflightShip: %v", err)
	}
	if !pre.Blocked || len(pre.Failures) == 0 {
		t.Fatalf("expected PreflightShip to block leaked secret, got %+v", pre)
	}

	// 2. OpenPullRequest ALSO blocks even with --skip-review (human or agent cannot bypass!).
	_, err = e.s.OpenPullRequest(ctx, e.admin, OpenPRInput{
		Project: p.Key, Repo: "owner/app", Head: "feat/secret", Title: "Secret PR",
		Issue: iss.Key, Review: ShipSkip, Reason: "urgent",
		Change: &ChangeFacts{Numstat: "2\t0\tinternal/app/cfg.go\n", Diff: secretDiff},
	})
	if !IsInvalid(err) || !strings.Contains(err.Error(), "pre-ship quality gate blocked") {
		t.Fatalf("expected OpenPullRequest(--skip-review) to block leaked secret, got: %v", err)
	}

	// 3. Clean diff without test_evidence warns (never discards warnings!) and records deterministic check runs.
	cleanDiff := "diff --git a/internal/app/ok.go b/internal/app/ok.go\n" +
		"--- a/internal/app/ok.go\n+++ b/internal/app/ok.go\n" +
		"@@ -0,0 +1,2 @@\n+package app\n+func Ok() int { return 1 }\n"
	res, err := e.s.OpenPullRequest(ctx, e.admin, OpenPRInput{
		Project: p.Key, Repo: "owner/app", Head: "feat/ok", Title: "Clean PR",
		Issue: iss.Key, HeadSHA: "abcdef1234567",
		Change: &ChangeFacts{Numstat: "2\t0\tinternal/app/ok.go\n", Diff: cleanDiff},
	})
	if err != nil {
		t.Fatalf("OpenPullRequest(clean): %v", err)
	}
	if len(res.QualityWarnings) == 0 {
		t.Fatalf("expected deterministic warnings (e.g. targeted_tests) to be surfaced, got empty")
	}
	runs, err := e.s.ListCheckRuns(ctx, e.admin, p.Key, iss.ID, pipeline.PhasePreShip, "", 20)
	if err != nil {
		t.Fatalf("ListCheckRuns: %v", err)
	}
	detCount := 0
	for _, r := range runs {
		if r.Category == pipeline.CategoryDeterministic {
			detCount++
		}
	}
	if detCount < 5 {
		t.Fatalf("expected deterministic check runs recorded in quality_check_runs, got %d", detCount)
	}
}

// TestPR2LoopPolicyWiredIntoAgainPolicyFor proves that saved LoopPolicy
// overrides in the 3-tier pipeline directly govern reviewAgain's policy.
func TestPR2LoopPolicyWiredIntoAgainPolicyFor(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	p := e.project(e.admin, "WP", "kanban")

	maxR := 2
	nb := 3
	ng := 4
	yf := 0.5
	noProbe := true
	if _, err := e.s.SavePipeline(ctx, e.admin, p.Key, "owner/app", SavePipelineOverrideInput{
		Overrides: PipelineConfigOverride{
			Loop: &PipelineLoopPolicyOverride{
				MaxRounds:     &maxR,
				NeedBase:      &nb,
				NeedGrowth:    &ng,
				YieldFloor:    &yf,
				DisableProbes: &noProbe,
			},
		},
	}); err != nil {
		t.Fatalf("SavePipeline: %v", err)
	}

	pol, err := e.s.againPolicyFor(ctx, e.admin.ID(), p.ID, "owner/app")
	if err != nil {
		t.Fatalf("againPolicyFor: %v", err)
	}
	if pol.cap != 2 || pol.needBase != 3 || pol.needGrowth != 4 || pol.yieldFloor != 0.5 || !pol.disableProbes {
		t.Fatalf("againPolicyFor did not apply saved LoopPolicy: %+v", pol)
	}
	// Verify settle honors disableProbes=true: a probeable round stays AgainEnough instead of probing.
	d := againDecision{round: 1, index: 1, audit: 1, findings: 1, fixed: 1}
	fs := []againFinding{{id: 1, audit: 1, ordinal: 1, severity: "medium", state: "fixed", verdict: VerdictConfirmed}}
	facts := againFacts{tier: StakesNormal, fixed: 1, trusted: true, probeYield: againYieldRead{p: 0.9, n: 20}}
	ans := map[string]jevAnswer{
		"s1":    {Choice: "minor", Probabilities: map[string]float64{"minor": 1}},
		"fixes": {Choice: "complete", Probabilities: map[string]float64{"complete": 1}},
	}
	probe, err := pol.settle(&d, fs, nil, ans, true, false, facts)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if probe {
		t.Fatalf("expected disableProbes=true to prevent probe arm, got probe=true")
	}
}

// TestPR2QualityAutomationAdapters proves quality_check and aggregate
// automation steps execute end-to-end through the real automation engine
// (CreateAutomation + RunAutomation) and produce structured outputs.
func TestPR2QualityAutomationAdapters(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	p := e.project(e.admin, "WP", "kanban")

	aggInputs := `[
		{"title":"Bug A","path":"a.go","line":10,"severity":"medium","problem":"concurrent map write race in handler cache","from":["quality.1"]},
		{"title":"Bug A dup","path":"a.go","line":12,"severity":"high","problem":"concurrent map write race in handler cache","from":["concurrency.1"]},
		{"title":"Low nit","path":"b.go","line":5,"severity":"low","problem":"unused comment in helper file","from":["leftovers.1"]}
	]`
	aggRule := Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{
			ID:    "agg",
			Type:  "aggregate",
			Extra: map[string]any{"inputs": aggInputs, "max_findings": 1},
		}},
	}
	aAgg, err := e.s.CreateAutomation(ctx, e.admin, p.Key, AutomationInput{
		Name:    strPtr("Aggregate quality findings"),
		Enabled: boolPtr(true),
		Rule:    &aggRule,
	})
	if err != nil {
		t.Fatalf("CreateAutomation(aggregate): %v", err)
	}
	runAgg, err := e.s.RunAutomationNow(ctx, e.admin, aAgg.ID, nil, "manual")
	if err != nil {
		t.Fatalf("RunAutomationNow(aggregate): %v", err)
	}
	e.s.DrainAutomationRuns(ctx)
	runAgg = e.run(runAgg.ID)
	if runAgg.Status != RunSucceeded {
		t.Fatalf("aggregate run status = %q (%s), want succeeded", runAgg.Status, runAgg.Error)
	}
	outAgg := runAgg.Steps[0].Outputs
	if outAgg["Count"] != float64(1) || outAgg["Dropped"] != float64(1) || outAgg["Worst"] != "high" {
		t.Fatalf("unexpected aggregate outputs: %+v", outAgg)
	}

	secretDiff := "diff --git a/x.go b/x.go\n--- a/x.go\n+++ b/x.go\n@@ -0,0 +1,1 @@\n+const k = \"AKIAIOSFODNN7REALKEY\"\n" // wp:allow-secret
	blockRule := Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{
			ID:    "qc1",
			Type:  "quality_check",
			Extra: map[string]any{"numstat": "1\t0\tx.go\n", "diff": secretDiff, "fail_on_block": true},
		}},
	}
	aBlock, err := e.s.CreateAutomation(ctx, e.admin, p.Key, AutomationInput{
		Name:    strPtr("Quality check block"),
		Enabled: boolPtr(true),
		Rule:    &blockRule,
	})
	if err != nil {
		t.Fatalf("CreateAutomation(qc1): %v", err)
	}
	runBlock, err := e.s.RunAutomationNow(ctx, e.admin, aBlock.ID, nil, "manual")
	if err != nil {
		t.Fatalf("RunAutomationNow(qc1): %v", err)
	}
	e.s.DrainAutomationRuns(ctx)
	runBlock = e.run(runBlock.ID)
	if runBlock.Status != RunFailed {
		t.Fatalf("expected quality_check with secret and fail_on_block=true to fail run, got status=%q", runBlock.Status)
	}

	noFailRule := Rule{
		Trigger: Trigger{Event: "manual"},
		Actions: []Action{{
			ID:    "qc2",
			Type:  "quality_check",
			Extra: map[string]any{"numstat": "1\t0\tx.go\n", "diff": secretDiff, "fail_on_block": false},
		}},
	}
	aNoFail, err := e.s.CreateAutomation(ctx, e.admin, p.Key, AutomationInput{
		Name:    strPtr("Quality check inspect"),
		Enabled: boolPtr(true),
		Rule:    &noFailRule,
	})
	if err != nil {
		t.Fatalf("CreateAutomation(qc2): %v", err)
	}
	runNoFail, err := e.s.RunAutomationNow(ctx, e.admin, aNoFail.ID, nil, "manual")
	if err != nil {
		t.Fatalf("RunAutomationNow(qc2): %v", err)
	}
	e.s.DrainAutomationRuns(ctx)
	runNoFail = e.run(runNoFail.ID)
	if runNoFail.Status != RunSucceeded {
		t.Fatalf("expected fail_on_block=false run to succeed, got status=%q (%s)", runNoFail.Status, runNoFail.Error)
	}
	outQC := runNoFail.Steps[0].Outputs
	if outQC["Blocked"] != true || outQC["Passed"] != false {
		t.Fatalf("unexpected quality_check outputs: %+v", outQC)
	}

	// Ensure every registered action's Group (including Quality) appears in BuildCatalog().ActionGroups.
	cat := BuildCatalog(true)
	groupSet := make(map[string]bool, len(cat.ActionGroups))
	for _, g := range cat.ActionGroups {
		groupSet[g] = true
	}
	for _, a := range cat.Actions {
		if !groupSet[a.Group] {
			t.Fatalf("automation action %q uses group %q missing from ActionGroups (%v)", a.Name, a.Group, cat.ActionGroups)
		}
	}
}

// TestPR2ReviewRegressionsCore covers M1 (diff-content domains stored & passed
// to roundHelpers), H6 (strict branch matching, round-2 beforePR paths/domains),
// L3 (stripping judge checks for runners without FeatureTieredHelpers), M4/M6
// (cutCapped vs cutJoined telemetry & unjoined), and L2 (project-scoped test_evidence).
func TestPR2ReviewRegressionsCore(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	p1 := e.project(e.admin, "P1", "kanban")
	p2 := e.project(e.admin, "P2", "kanban")
	now := e.s.nowMS()

	iss, err := e.s.CreateIssue(ctx, e.admin, IssueInput{Project: p1.Key, Title: "Core regressions"})
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	sRes, err := e.s.db.W.ExecContext(ctx,
		`INSERT INTO agent_sessions(user_id, machine, cli_id, issue_id, started_at, last_seen_at) VALUES (?, 'box', 'c2', ?, ?, ?)`,
		e.admin.ID(), iss.ID, now, now)
	if err != nil {
		t.Fatalf("insert session: %v", err)
	}
	sessID, _ := sRes.LastInsertId()

	// M1: diff-content domains on a generic file path (internal/core/util.go with sync.Mutex + SELECT)
	// are persisted in TriageFeatures.Domains and reach roundHelpers' tests checklist.
	diffContent := "diff --git a/internal/core/util.go b/internal/core/util.go\n" +
		"--- a/internal/core/util.go\n+++ b/internal/core/util.go\n" +
		"@@ -1,0 +1,3 @@\n+var mu sync.Mutex\n+q := \"SELECT id FROM issues\"\n+go worker()\n"
	tf := triageFeatures(&ChangeFacts{Numstat: "3\t0\tinternal/core/util.go\n", Diff: diffContent})
	if len(tf.Domains) == 0 {
		t.Fatalf("expected diff-content domains in TriageFeatures, got empty")
	}
	bp := beforePR{Project: p1.Key, Repo: "owner/app", Branch: "feat/r2", Base: "main", Paths: tf.Paths, Domains: tf.Domains}
	bpRaw, _ := json.Marshal(bp)
	var roundID int64
	if err := e.s.db.W.QueryRowContext(ctx,
		`INSERT INTO work_log(kind, session_id, issue_id, state, before_pr, created_at, updated_at) VALUES ('review', ?, ?, 'pending', ?, ?, ?) RETURNING id`,
		sessID, iss.ID, string(bpRaw), now, now).Scan(&roundID); err != nil {
		t.Fatalf("insert round: %v", err)
	}
	h, err := e.s.roundHelpers(ctx, &roundRow{id: roundID, issueID: iss.ID, sessionID: sql.NullInt64{Int64: sessID, Valid: true}}, "")
	if err != nil {
		t.Fatalf("roundHelpers: %v", err)
	}
	var testsAsk string
	for _, pc := range h.Panel {
		if pc.Name == "tests" {
			testsAsk = pc.Ask
		}
	}
	if !strings.Contains(testsAsk, "Domain: Concurrency") || !strings.Contains(testsAsk, "Domain: Data & persistence") {
		t.Fatalf("expected diff-content domains (Concurrency + Data & persistence) in tests prompt, got:\n%s", testsAsk)
	}

	// H6: latestBranchDiffMetadata must NOT fall back across branches.
	if otherPaths, _ := e.s.latestBranchDiffMetadata(ctx, iss.ID, "owner/app", "feat/unrelated"); len(otherPaths) != 0 {
		t.Fatalf("latestBranchDiffMetadata crossed branches: got %v", otherPaths)
	}

	// L3: stripTieredJudgeChecks removes checks with JudgePrompt for old runners.
	rawJob, _ := json.Marshal(map[string]any{
		"helpers": AuditHelpers{
			Panel: []PanelCheck{
				{Name: "quality", Ask: "check quality"},
				{Name: "improve", Ask: "propose", JudgePrompt: "judge bar", JudgeModel: "sonnet"},
			},
		},
	})
	stripped := stripTieredJudgeChecks(rawJob)
	var parsed struct {
		Helpers AuditHelpers `json:"helpers"`
	}
	if err := json.Unmarshal(stripped, &parsed); err != nil {
		t.Fatalf("unmarshal stripped: %v", err)
	}
	if len(parsed.Helpers.Panel) != 1 || parsed.Helpers.Panel[0].Name != "quality" {
		t.Fatalf("expected only non-judge check to remain for old runner, got %+v", parsed.Helpers.Panel)
	}

	// M4/M6: helperRunCounts counts capped as raised+confirmed, judge outcomes as raised,
	// and unjoined() must NOT resurrect capped leads!
	hr := AuditHelperRun{
		Check: "improve",
		Leads: []PanelLead{{ID: "improve.1", Title: "Kept", Confirmed: true}},
		Cut: []PanelLead{
			{ID: "improve.2", Title: "Capped", Why: "capped by panel aggregator (limit 1)"},
			{ID: "improve.3", Title: "Rejected", Why: "judge rejected: weak"},
			{ID: "improve.4", Title: "Followup", Why: "below merge bar (follow-up candidate): later"},
			{ID: "improve.5", Title: "Omitted", Why: "judge omitted decision"},
			{ID: "improve.6", Title: "Failed", Why: "judge failed: timeout"},
		},
	}
	raised, confirmed := helperRunCounts(hr)
	if raised != 6 || confirmed != 2 {
		t.Fatalf("helperRunCounts = (raised=%d, confirmed=%d), want (6, 2)", raised, confirmed)
	}
	if got := unjoined(hr); len(got.Leads) != 1 || got.Leads[0].ID != "improve.1" {
		t.Fatalf("unjoined must NOT resurrect capped lead, got %+v", got.Leads)
	}

	// L2: shipTestEvidenceSnapshot is scoped by project_id (P2 evidence never satisfies P1).
	if _, err := e.s.db.W.ExecContext(ctx,
		`INSERT INTO test_evidence(project_id, repo, sha, tree, outcome, line, runs, created_at, updated_at) VALUES (?, 'owner/app', 'deadbeef', 't1', 'pass', '1 passed', '[]', ?, ?)`,
		p2.ID, now, now); err != nil {
		t.Fatalf("insert p2 test_evidence: %v", err)
	}
	snap, err := e.s.shipTestEvidenceSnapshot(ctx, p1.ID, "owner/app", "deadbeef", 0)
	if err != nil {
		t.Fatalf("shipTestEvidenceSnapshot: %v", err)
	}
	if snap != nil {
		t.Fatalf("expected nil test_evidence for P1 when only P2 recorded sha, got %+v", snap)
	}
}

// A ship a gate blocks, onto another task's open pull request, says whose
// auto-merge it took off, and leaves an unarmed one as it was (audit
// 2467.12).
func TestBlockedShipOntoAnotherTasksPullRequestSaysSo(t *testing.T) {
	a, _ := shipEnvOnForgeHost(t)
	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "First"})
	second := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Second"})
	res, err := a.ship(first.Key, ShipSkip, skipWhy)
	if err != nil || res.Pull == nil {
		t.Fatalf("first: %v", err)
	}
	leak := func(in *OpenPRInput) {
		skipWhy(in)
		in.Change = &ChangeFacts{Numstat: "1\t0\tcfg.go\n", Diff: "diff --git a/cfg.go b/cfg.go\n--- a/cfg.go\n+++ b/cfg.go\n@@ -0,0 +1,1 @@\n+const k = \"ghp_" + "1234567890abcdef1234567890abcdef1234\"\n"}
	}
	declined := func() (n int) {
		if err := a.s.db.R.QueryRowContext(a.ctx, `SELECT arm_declined FROM pull_requests WHERE id = ?`, res.Pull.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	_, err = a.ship(second.Key, ShipSkip, leak)
	if !IsInvalid(err) || strings.Contains(err.Error(), "merge when ready") || declined() != 0 {
		t.Fatalf("unarmed: err %v, arm_declined %d", err, declined())
	}
	if _, err := a.s.db.W.ExecContext(a.ctx, `UPDATE pull_requests SET armed_at = ? WHERE id = ?`, a.s.nowMS(), res.Pull.ID); err != nil {
		t.Fatal(err)
	}
	_, err = a.ship(second.Key, ShipSkip, leak)
	if !IsInvalid(err) || !strings.Contains(err.Error(), "took merge when ready off") || !strings.Contains(err.Error(), first.Key+"'s pull request") {
		t.Fatalf("armed: %v", err)
	}
	pr, err := a.s.prByID(a.ctx, a.s.db.R, res.Pull.ID)
	if err != nil || pr.ArmedAt != nil {
		t.Fatalf("still armed: %v %+v", err, pr)
	}
}
