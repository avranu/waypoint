package core

import (
	"errors"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/pipeline"
)

func TestPreTaskPlanTrustModelStackBasePrepAndAudit(t *testing.T) {
	e := newEnv(t)

	// Create a project owner, an editor, and a viewer.
	ownerU, err := e.s.CreateUser(e.ctx, e.admin, CreateUserInput{Username: "owner1", Email: "owner1@example.com", DisplayName: "Owner One", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	editorU, err := e.s.CreateUser(e.ctx, e.admin, CreateUserInput{Username: "editor1", Email: "editor1@example.com", DisplayName: "Editor One", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	viewerU, err := e.s.CreateUser(e.ctx, e.admin, CreateUserInput{Username: "viewer1", Email: "viewer1@example.com", DisplayName: "Viewer One", Password: "password123"})
	if err != nil {
		t.Fatal(err)
	}
	ownerActor := &Actor{User: ownerU}
	editorActor := &Actor{User: editorU}
	viewerActor := &Actor{User: viewerU}

	pA, err := e.s.CreateProject(e.ctx, ownerActor, ProjectInput{Key: ptr("PTKA"), Name: ptr("PreTask A")})
	if err != nil {
		t.Fatal(err)
	}
	pB, err := e.s.CreateProject(e.ctx, ownerActor, ProjectInput{Key: ptr("PTKB"), Name: ptr("PreTask B")})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetMember(e.ctx, ownerActor, pA.Key, editorU.Username, "editor"); err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetMember(e.ctx, ownerActor, pA.Key, viewerU.Username, "viewer"); err != nil {
		t.Fatal(err)
	}

	// Create parent + child issues in pA, and an unrelated issue in pB.
	parentIss, err := e.s.CreateIssue(e.ctx, ownerActor, IssueInput{Project: pA.Key, Title: "Foundation PR task"})
	if err != nil {
		t.Fatal(err)
	}
	childIss, err := e.s.CreateIssue(e.ctx, ownerActor, IssueInput{Project: pA.Key, Title: "Stacked child task", Parent: parentIss.Key})
	if err != nil {
		t.Fatal(err)
	}
	otherIss, err := e.s.CreateIssue(e.ctx, ownerActor, IssueInput{Project: pB.Key, Title: "Other project task"})
	if err != nil {
		t.Fatal(err)
	}

	// Attach an open PR on parentIss in repo "acme/app".
	now := e.s.nowMS()
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO forges(id, kind, name, base_url, created_at) VALUES (9001, 'forgejo', 'test', 'https://git.example.com', ?)`,
		now); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO pull_requests(id, forge_id, repo, number, title, url, base_ref, head_ref, state, created_at, updated_at)
		 VALUES (9101, 9001, 'acme/app', 42, 'Foundation branch', 'https://git.example.com/acme/app/pulls/42', 'main', 'feat/foundation', 'open', ?, ?)`,
		now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
		 VALUES (?, 'forgejo', 'pull', 'https://git.example.com/acme/app/pulls/42', 'acme/app', 42, 'Foundation branch', 'open', ?)`,
		parentIss.ID, now); err != nil {
		t.Fatal(err)
	}
	// Seed a recent escape so BaselineNotes surfaces it.
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO escapes(issue_id, pr_id, project_id, stage, detector, fixed_at, created_at)
		 VALUES (?, 9101, ?, 'prod', 'human', ?, ?)`,
		parentIss.ID, pA.ID, now, now); err != nil {
		t.Fatal(err)
	}

	// Agent actor cannot save custom pre-task commands (C2: RequirePersonDirect).
	agentOwner := &Actor{User: ownerU, Agent: "anthropic/claude-code"}
	if _, err := e.s.SavePipeline(e.ctx, agentOwner, pA.Key, "acme/app", SavePipelineOverrideInput{
		Overrides: PipelineConfigOverride{
			CustomPreTask: []PipelineCustomPreTaskCommand{{ID: "deps", Command: "echo ok", Enabled: true}},
		},
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for agent saving custom pre-task command, got %v", err)
	}

	// Direct human owner saves a default-phase custom command + custom prep stale hours.
	stale6 := 6
	if _, err := e.s.SavePipeline(e.ctx, ownerActor, pA.Key, "acme/app", SavePipelineOverrideInput{
		Overrides: PipelineConfigOverride{
			PreTask: map[string]PipelinePreTaskBlockOverride{
				pipeline.PreTaskPrepRefresh: {StaleHours: &stale6},
			},
			CustomPreTask: []PipelineCustomPreTaskCommand{
				{ID: "deps_check", Command: "echo deps-ok", Enabled: true, Blocking: true},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Cross-project check: pA cannot query pB's issue.
	if _, err := e.s.GetPreTaskPlan(e.ctx, ownerActor, pA.Key, otherIss.Key, "acme/app"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for cross-project GetPreTaskPlan, got %v", err)
	}

	// Editor gets authorized custom command, RecommendedBase, PrepMissing, and BaselineNotes.
	plan, err := e.s.GetPreTaskPlan(e.ctx, editorActor, pA.Key, childIss.Key, "Acme/App.git")
	if err != nil {
		t.Fatal(err)
	}
	if plan.RecommendedBase != "feat/foundation" || plan.StackPRNumber != 42 {
		t.Fatalf("unexpected stack base: %+v", plan)
	}
	if !plan.PrepMissing {
		t.Fatalf("expected PrepMissing=true, got %+v", plan)
	}
	joinedNotes := strings.Join(plan.BaselineNotes, "\n")
	if !strings.Contains(joinedNotes, "1 recorded escape") {
		t.Fatalf("expected escape baseline note, got %q", joinedNotes)
	}
	// Audit 2455.7: server must NOT inject blanket "ship with --base" into
	// BaselineNotes before the runner verifies the worktree sits on that branch.
	if strings.Contains(joinedNotes, "--base feat/foundation") {
		t.Fatalf("server should not unconditionally emit --base note: %q", joinedNotes)
	}

	findCustom := func(pl *PipelinePreTaskPlan) PipelinePreTaskBlock {
		for _, b := range pl.Blocks {
			if b.ID == "deps_check" {
				return b
			}
		}
		t.Fatalf("custom block deps_check missing from plan: %+v", pl.Blocks)
		return PipelinePreTaskBlock{}
	}

	cb := findCustom(plan)
	if !cb.Authorized || cb.TrustStatus != pipeline.TrustOwnerAuthorized || cb.Phase != pipeline.PreTaskPhasePostWorktree || cb.ConfiguredBy != "owner1" || cb.CommandSHA256 != pipeline.CommandDigest("echo deps-ok") {
		t.Fatalf("unexpected custom block for editor: %+v", cb)
	}

	// C2: Viewer is NOT allowed to execute custom commands or record pre-task runs.
	viewerPlan, err := e.s.GetPreTaskPlan(e.ctx, viewerActor, pA.Key, childIss.Key, "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	vcb := findCustom(viewerPlan)
	if vcb.Authorized || vcb.TrustStatus != pipeline.TrustViewerNotAllowed {
		t.Fatalf("expected viewer custom block refused, got %+v", vcb)
	}
	if err := e.s.RecordPreTaskRun(e.ctx, viewerActor, pA.Key, childIss.Key, RecordPreTaskRunInput{
		Repo: "acme/app", BlockID: "deps_check", Verdict: pipeline.VerdictPass, DurationMS: 10,
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for viewer RecordPreTaskRun, got %v", err)
	}

	// Editor records a custom pre-task run -> creates quality_check_runs row AND audit event.
	if err := e.s.RecordPreTaskRun(e.ctx, editorActor, pA.Key, childIss.Key, RecordPreTaskRunInput{
		Repo:          "acme/app",
		BlockID:       "deps_check",
		Phase:         pipeline.PreTaskPhasePostWorktree,
		Verdict:       pipeline.VerdictPass,
		DurationMS:    42,
		Summary:       "deps ok",
		CommandSHA256: cb.CommandSHA256,
		RunnerName:    "box-1",
		TrustStatus:   pipeline.TrustLocalTrusted,
	}); err != nil {
		t.Fatal(err)
	}
	runs, err := e.s.ListCheckRuns(e.ctx, editorActor, pA.Key, childIss.ID, pipeline.PhasePreTask, "deps_check", 10)
	if err != nil || len(runs) != 1 || runs[0].Category != pipeline.CategoryPreTaskCustom || runs[0].Verdict != pipeline.VerdictPass {
		t.Fatalf("unexpected recorded check runs: %+v err=%v", runs, err)
	}
	var auditCount int
	if err := e.s.db.R.QueryRowContext(e.ctx,
		`SELECT count(*) FROM events WHERE project_id = ? AND issue_id = ? AND kind = 'pipeline.pretask.custom_command'`,
		pA.ID, childIss.ID).Scan(&auditCount); err != nil || auditCount != 1 {
		t.Fatalf("expected 1 custom pre-task audit event, got %d (err=%v)", auditCount, err)
	}

	// Cross-project RecordPreTaskRun is rejected.
	if err := e.s.RecordPreTaskRun(e.ctx, editorActor, pA.Key, otherIss.Key, RecordPreTaskRunInput{
		Repo: "acme/app", BlockID: pipeline.PreTaskGitSync, Verdict: pipeline.VerdictPass, DurationMS: 5,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for cross-project RecordPreTaskRun, got %v", err)
	}

	// C2: Demote the command's author from owner -> editor (keeping admin as owner).
	// Command MUST immediately be revoked!
	if err := e.s.SetMember(e.ctx, e.admin, pA.Key, e.admin.User.Username, "owner"); err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetMember(e.ctx, e.admin, pA.Key, ownerU.Username, "editor"); err != nil {
		t.Fatal(err)
	}
	afterDemote, err := e.s.GetPreTaskPlan(e.ctx, editorActor, pA.Key, childIss.Key, "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	dcb := findCustom(afterDemote)
	if dcb.Authorized || dcb.TrustStatus != pipeline.TrustRevokedAuthor {
		t.Fatalf("expected revoked_author after owner demotion, got %+v", dcb)
	}

	// Prep staleness check against custom StaleHours (6h).
	_, _, _, hash, err := e.s.prepText(e.ctx, childIss.ID)
	if err != nil {
		t.Fatal(err)
	}
	oldTS := e.s.now().Add(-10 * time.Hour).UnixMilli()
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO task_preps(issue_id, state, bundle, text_hash, created_at, updated_at) VALUES (?, 'ready', '{}', ?, ?, ?)`,
		childIss.ID, hash, oldTS, oldTS); err != nil {
		t.Fatal(err)
	}
	stalePlan, err := e.s.GetPreTaskPlan(e.ctx, editorActor, pA.Key, childIss.Key, "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	if stalePlan.PrepMissing || !stalePlan.PrepStale || !strings.Contains(stalePlan.PrepReason, "limit 6h") {
		t.Fatalf("expected prep stale against 6h limit, got %+v", stalePlan)
	}

	// Audit 2455.10: an unrelated save by another owner (resending the unchanged
	// custom command) MUST NOT re-authorize the demoted owner's command!
	curPipe, err := e.s.GetPipeline(e.ctx, e.admin, pA.Key, "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	expTrue := true
	ovUnrelated := curPipe.RepoOverride
	ovUnrelated.ExpandedChecks = &expTrue
	if _, err := e.s.SavePipeline(e.ctx, e.admin, pA.Key, "acme/app", SavePipelineOverrideInput{
		ExpectedVersion: &curPipe.Version,
		Overrides:       ovUnrelated,
	}); err != nil {
		t.Fatal(err)
	}
	afterUnrelatedSave, err := e.s.GetPreTaskPlan(e.ctx, editorActor, pA.Key, childIss.Key, "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	if ucb := findCustom(afterUnrelatedSave); ucb.Authorized || ucb.TrustStatus != pipeline.TrustRevokedAuthor {
		t.Fatalf("2455.10 regression: unrelated owner save re-authorized demoted owner's command: %+v", ucb)
	}

	// Audit 2455.13: fork PR (head_repo != repo) must NOT be recommended as stack base.
	forkParent, err := e.s.CreateIssue(e.ctx, ownerActor, IssueInput{Project: pA.Key, Title: "Fork PR parent"})
	if err != nil {
		t.Fatal(err)
	}
	forkChild, err := e.s.CreateIssue(e.ctx, ownerActor, IssueInput{Project: pA.Key, Title: "Fork child", Parent: forkParent.Key})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO pull_requests(id, forge_id, repo, number, title, url, base_ref, head_ref, head_repo, state, created_at, updated_at)
		 VALUES (9102, 9001, 'acme/app', 43, 'Fork branch', 'https://git.example.com/acme/app/pulls/43', 'main', 'develop', 'other/fork', 'open', ?, ?)`,
		now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
		 VALUES (?, 'forgejo', 'pull', 'https://git.example.com/acme/app/pulls/43', 'acme/app', 43, 'Fork branch', 'open', ?)`,
		forkParent.ID, now); err != nil {
		t.Fatal(err)
	}
	forkPlan, err := e.s.GetPreTaskPlan(e.ctx, editorActor, pA.Key, forkChild.Key, "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	if forkPlan.RecommendedBase != "" {
		t.Fatalf("2455.13 regression: fork PR recommended as stack base: %+v", forkPlan)
	}

	// Audit 2455.14: fix_trace_files from another repository must NOT leak into
	// this project's hotspot baseline notes.
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO pull_requests(id, forge_id, repo, number, title, url, base_ref, head_ref, state, created_at, updated_at)
		 VALUES (9103, 9001, 'other/secret-repo', 1, 'Other fix', 'https://git.example.com/other/secret-repo/pulls/1', 'main', 'fix', 'merged', ?, ?)`,
		now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO fix_traces(pr_id, method, traced_at) VALUES (9103, 'szz', ?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO fix_trace_files(pr_id, path, lines) VALUES (9103, 'README.md', 5)`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`UPDATE task_preps SET notes = '{"files":[{"path":"README.md"}]}' WHERE issue_id = ?`, childIss.ID); err != nil {
		t.Fatal(err)
	}
	hotspotPlan, err := e.s.GetPreTaskPlan(e.ctx, editorActor, pA.Key, childIss.Key, "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(hotspotPlan.BaselineNotes, "\n"), "README.md") {
		t.Fatalf("2455.14 regression: cross-repo fix_trace_files leaked into BaselineNotes: %v", hotspotPlan.BaselineNotes)
	}

	// Audit 2472.3: a legacy custom command row with AuthorID == 0 must NOT
	// fall back to scope-level updated_by, and an unrelated save by an active
	// owner must NOT promote curUpdatedBy into AuthorID.
	legacyJSON := `{"custom_pre_task":[{"id":"legacy_cmd","command":"echo legacy","phase":"post_worktree","enabled":true,"blocking":true}]}`
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`UPDATE quality_pipelines SET overrides_json = ?, updated_by = ?, version = version + 1 WHERE project_id = ? AND repo = ?`,
		legacyJSON, e.admin.ID(), pA.ID, "acme/app"); err != nil {
		t.Fatal(err)
	}
	legacyPlan, err := e.s.GetPreTaskPlan(e.ctx, editorActor, pA.Key, childIss.Key, "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	var legacyBlk *PipelinePreTaskBlock
	for i := range legacyPlan.Blocks {
		if legacyPlan.Blocks[i].ID == "legacy_cmd" {
			legacyBlk = &legacyPlan.Blocks[i]
			break
		}
	}
	if legacyBlk == nil || legacyBlk.Authorized || legacyBlk.TrustStatus != pipeline.TrustRevokedAuthor {
		t.Fatalf("2472.3 regression: AuthorID==0 command should not fall back to updated_by: %+v", legacyBlk)
	}
	// Now perform an unrelated save as e.admin (active owner); legacy_cmd is
	// unchanged so its AuthorID must remain 0 (unauthorized).
	curLegacy, err := e.s.GetPipeline(e.ctx, e.admin, pA.Key, "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	expFalse := false
	ovLegacy := curLegacy.RepoOverride
	ovLegacy.ExpandedChecks = &expFalse
	if _, err := e.s.SavePipeline(e.ctx, e.admin, pA.Key, "acme/app", SavePipelineOverrideInput{
		ExpectedVersion: &curLegacy.Version,
		Overrides:       ovLegacy,
	}); err != nil {
		t.Fatal(err)
	}
	afterLegacySave, err := e.s.GetPreTaskPlan(e.ctx, editorActor, pA.Key, childIss.Key, "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	legacyBlk = nil
	for i := range afterLegacySave.Blocks {
		if afterLegacySave.Blocks[i].ID == "legacy_cmd" {
			legacyBlk = &afterLegacySave.Blocks[i]
			break
		}
	}
	if legacyBlk == nil || legacyBlk.Authorized || legacyBlk.TrustStatus != pipeline.TrustRevokedAuthor {
		t.Fatalf("2472.3 regression: unrelated save promoted legacy command to active owner: %+v", legacyBlk)
	}
}
