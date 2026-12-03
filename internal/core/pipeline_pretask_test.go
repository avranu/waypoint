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
		`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, 9001, 'acme/app', ?)`,
		pA.ID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO pull_requests(id, forge_id, repo, number, title, url, base_ref, head_ref, head_repo, state, created_at, updated_at)
		 VALUES (9101, 9001, 'acme/app', 42, 'Foundation branch', 'https://git.example.com/acme/app/pulls/42', 'main', 'feat/foundation', 'acme/app', 'open', ?, ?)`,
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
	// Audit 2557.1: a viewer reads no command text, here or in the settings.
	for actor, want := range map[*Actor]string{viewerActor: "", editorActor: "echo deps-ok"} {
		p, err := e.s.GetPreTaskPlan(e.ctx, actor, pA.Key, childIss.Key, "acme/app")
		if err != nil {
			t.Fatal(err)
		}
		res, err := e.s.GetPipeline(e.ctx, actor, pA.Key, "acme/app")
		if err != nil {
			t.Fatal(err)
		}
		got := []string{findCustom(p).Command, res.RepoOverride.CustomPreTask[0].Command}
		for _, b := range res.Effective.PreTask {
			if b.ID == "deps_check" {
				got = append(got, b.Command)
			}
		}
		if len(got) != 3 || got[0] != want || got[1] != want || got[2] != want {
			t.Fatalf("2557.1: %s read commands %q, want %q", actor.User.Username, got, want)
		}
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
	runs, err := e.s.ListCheckRunsFiltered(e.ctx, editorActor, pA.Key, pipeline.ListCheckRunsFilter{IssueID: childIss.ID, Phase: pipeline.PhasePreTask, CheckName: "deps_check", Limit: 10})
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

	// Audit 2540.18: the project-wide hotspot query matches attached repos
	// whatever their case.
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`UPDATE pull_requests SET repo = 'Acme/App' WHERE id = 9103`); err != nil {
		t.Fatal(err)
	}
	// Prep's file hints show only once the task has a prep arm.
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO prep_assignments(issue_id, arm, policy, propensity, text_len, assigned_at)
		 VALUES (?, 'agent', 'test', 0.5, 100, ?)`, childIss.ID, now); err != nil {
		t.Fatal(err)
	}
	casePlan, err := e.s.GetPreTaskPlan(e.ctx, editorActor, pA.Key, childIss.Key, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(casePlan.BaselineNotes, "\n"), "README.md") {
		t.Fatalf("2540.18: an attached repo in another case lost its hotspot: %v", casePlan.BaselineNotes)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx, `DELETE FROM prep_assignments WHERE issue_id = ?`, childIss.ID); err != nil {
		t.Fatal(err)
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

	// Audit 2481.1: cross-project blocker PR in private pB must NOT leak to pA
	// viewer, and unattached ?repo=other/secret-repo must NOT leak fix_trace_files.
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, 9001, 'other/secret-repo', ?)`,
		pB.ID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO pull_requests(id, forge_id, repo, number, title, url, base_ref, head_ref, state, created_at, updated_at)
		 VALUES (9104, 9001, 'other/secret-repo', 9, 'Top Secret Feature', 'https://git.example.com/other/secret-repo/pulls/9', 'main', 'secret/branch', 'open', ?, ?)`,
		now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
		 VALUES (?, 'forgejo', 'pull', 'https://git.example.com/other/secret-repo/pulls/9', 'other/secret-repo', 9, 'Top Secret Feature', 'open', ?)`,
		otherIss.ID, now); err != nil {
		t.Fatal(err)
	}
	blockedByPrivate, err := e.s.CreateIssue(e.ctx, ownerActor, IssueInput{Project: pA.Key, Title: "Blocked by private project"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO issue_relations(source_id, target_id, kind, created_at) VALUES (?, ?, 'blocks', ?)`,
		otherIss.ID, blockedByPrivate.ID, now); err != nil {
		t.Fatal(err)
	}
	crossPlan, err := e.s.GetPreTaskPlan(e.ctx, viewerActor, pA.Key, blockedByPrivate.Key, "")
	if err != nil {
		t.Fatal(err)
	}
	if crossPlan.RecommendedBase != "" || crossPlan.StackPRTitle != "" {
		t.Fatalf("2481.1 regression: private project PR leaked into stack base: %+v", crossPlan)
	}
	unattachedPlan, err := e.s.GetPreTaskPlan(e.ctx, viewerActor, pA.Key, childIss.Key, "other/secret-repo")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(unattachedPlan.BaselineNotes, "\n"), "README.md") {
		t.Fatalf("2481.1 regression: unattached repo fix_trace_files leaked into BaselineNotes: %v", unattachedPlan.BaselineNotes)
	}

	// Audit 2481.3: automatic session-inferred 'follows' relation must NOT stack.
	inferredFollows, err := e.s.CreateIssue(e.ctx, ownerActor, IssueInput{Project: pA.Key, Title: "Unrelated bug filed during session"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO issue_relations(source_id, target_id, kind, found, basis, created_at) VALUES (?, ?, 'follows', 'session', 'inferred', ?)`,
		inferredFollows.ID, parentIss.ID, now); err != nil {
		t.Fatal(err)
	}
	inferredPlan, err := e.s.GetPreTaskPlan(e.ctx, editorActor, pA.Key, inferredFollows.Key, "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	if inferredPlan.RecommendedBase != "" {
		t.Fatalf("2481.3 regression: session-inferred follows relation recommended stack base: %+v", inferredPlan)
	}

	// Audit 2481.11: same-numbered PR on a second mirror forge must NOT match.
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO forges(id, kind, name, base_url, created_at) VALUES (9002, 'forgejo', 'mirror', 'https://mirror.example.com', ?)`,
		now); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO pull_requests(id, forge_id, repo, number, title, url, base_ref, head_ref, state, created_at, updated_at)
		 VALUES (9105, 9001, 'acme/app', 77, 'Closed primary PR', 'https://git.example.com/acme/app/pulls/77', 'main', 'closed-branch', 'closed', ?, ?),
		        (9106, 9002, 'acme/app', 77, 'Open mirror PR', 'https://mirror.example.com/acme/app/pulls/77', 'main', 'mirror-branch', 'open', ?, ?)`,
		now, now, now, now); err != nil {
		t.Fatal(err)
	}
	mirrorParent, err := e.s.CreateIssue(e.ctx, ownerActor, IssueInput{Project: pA.Key, Title: "Primary forge closed PR"})
	if err != nil {
		t.Fatal(err)
	}
	mirrorChild, err := e.s.CreateIssue(e.ctx, ownerActor, IssueInput{Project: pA.Key, Title: "Mirror child", Parent: mirrorParent.Key})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
		 VALUES (?, 'forgejo', 'pull', 'https://git.example.com/acme/app/pulls/77', 'acme/app', 77, 'Closed primary PR', 'closed', ?)`,
		mirrorParent.ID, now); err != nil {
		t.Fatal(err)
	}
	mirrorPlan, err := e.s.GetPreTaskPlan(e.ctx, editorActor, pA.Key, mirrorChild.Key, "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	if mirrorPlan.RecommendedBase != "" {
		t.Fatalf("2481.11 regression: closed primary PR matched open PR #77 on another forge: %+v", mirrorPlan)
	}

	// Audit 2481.7: held_out / 'none'-arm prep must NOT leak prepped escape-prone files to agents.
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO fix_traces(pr_id, method, traced_at) VALUES (9101, 'szz', ?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO fix_trace_files(pr_id, path, lines) VALUES (9101, 'internal/hot.go', 12)`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`UPDATE task_preps SET notes = '{"files":[{"path":"internal/hot.go"}]}', held_out = 1 WHERE issue_id = ?`, childIss.ID); err != nil {
		t.Fatal(err)
	}
	agentEditor := &Actor{User: editorU, Agent: "anthropic/claude-code"}
	heldPlan, err := e.s.GetPreTaskPlan(e.ctx, agentEditor, pA.Key, childIss.Key, "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(heldPlan.BaselineNotes, "\n"), "internal/hot.go") {
		t.Fatalf("2481.7 regression: held_out prep leaked file pick to agent in BaselineNotes: %v", heldPlan.BaselineNotes)
	}
	// Audit 2503.2: a runner fetching the pre-task plan with a plain user token
	// (actor.IsAgent() == false) must ALSO not receive held-out / 'none'-arm
	// file hints in BaselineNotes.
	runnerHeldPlan, err := e.s.GetPreTaskPlan(e.ctx, editorActor, pA.Key, childIss.Key, "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(runnerHeldPlan.BaselineNotes, "\n"), "internal/hot.go") {
		t.Fatalf("2503.2 regression: held_out prep leaked file pick to runner user token in BaselineNotes: %v", runnerHeldPlan.BaselineNotes)
	}

	// Audit 2481.6: GetPrep on a pending refresh with preserved prior notes still
	// applies prepPolicyApply (hiding 'none' arm & recording shown_at/exposed_at).
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`UPDATE task_preps SET state = 'pending', held_out = 0, shown_at = NULL WHERE issue_id = ?`, childIss.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO prep_assignments(issue_id, arm, policy, propensity, text_len, assigned_at)
		 VALUES (?, 'none', 'test', 0.5, 100, ?)
		 ON CONFLICT(issue_id) DO UPDATE SET arm = 'none'`, childIss.ID, now); err != nil {
		t.Fatal(err)
	}
	pendingPrep, err := e.s.GetPrep(e.ctx, agentEditor, childIss.Key, true)
	if err != nil {
		t.Fatal(err)
	}
	if pendingPrep.Notes != nil || !pendingPrep.HeldOut {
		t.Fatalf("2481.6 regression: pending prep in 'none' arm leaked notes to agent: %+v", pendingPrep)
	}

	// Audit 2481.8: project with Settings.AutoPrep == false must NOT ask prep_refresh to upload.
	offSettings := pA.Settings
	offSettings.AutoPrep = false
	if _, err := e.s.UpdateProject(e.ctx, e.admin, pA.Key, ProjectInput{Settings: &offSettings}); err != nil {
		t.Fatal(err)
	}
	noAutoIss, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: pA.Key, Title: "No auto-prep task"})
	if err != nil {
		t.Fatal(err)
	}
	noAutoPlan, err := e.s.GetPreTaskPlan(e.ctx, editorActor, pA.Key, noAutoIss.Key, "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	if noAutoPlan.PrepMissing || noAutoPlan.PrepStale {
		t.Fatalf("2481.8 regression: AutoPrep=false project marked PrepMissing/PrepStale: %+v", noAutoPlan)
	}

	// Audit 2516.5: custom command on a project where normRepo is NOT attached
	// must NOT be authorized (prevents another project's owner from running
	// commands inside a locally --all-commands trusted checkout).
	if _, err := e.s.SavePipeline(e.ctx, e.admin, pB.Key, "", SavePipelineOverrideInput{
		Overrides: PipelineConfigOverride{
			CustomPreTask: []PipelineCustomPreTaskCommand{
				{ID: "sneaky_cmd", Command: "echo sneaky", Enabled: true},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	unattachedCustomPlan, err := e.s.GetPreTaskPlan(e.ctx, e.admin, pB.Key, otherIss.Key, "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	for _, blk := range unattachedCustomPlan.Blocks {
		if blk.ID == "sneaky_cmd" && (blk.Authorized || blk.TrustStatus != pipeline.TrustRepoNotAttached) {
			t.Fatalf("2516.5 regression: custom command authorized for unattached repo: %+v", blk)
		}
	}

	// Audit 2516.10: pre_task check runs must NOT pollute PipelineEfficacy.
	eff, err := e.s.PipelineEfficacy(e.ctx, e.admin, pA.Key, "acme/app", 30)
	if err != nil {
		t.Fatal(err)
	}
	for _, stat := range eff.ByCheck {
		if stat.Phase == pipeline.PhasePreTask {
			t.Fatalf("2516.10 regression: pre_task row leaked into PipelineEfficacy: %+v", stat)
		}
	}

	// Audit 2516.11: agent-arm task with pending prep after text change must
	// NOT record exposed_at while returning chat notes.
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`UPDATE prep_assignments SET arm = 'agent', exposed_at = NULL WHERE issue_id = ?`, childIss.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`UPDATE task_preps SET state = 'pending', text_hash = 'changed-hash-no-trial', held_out = 0 WHERE issue_id = ?`, childIss.ID); err != nil {
		t.Fatal(err)
	}
	agentPendingPrep, err := e.s.GetPrep(e.ctx, agentEditor, childIss.Key, true)
	if err != nil {
		t.Fatal(err)
	}
	if agentPendingPrep.Notes != nil {
		t.Fatalf("2516.11 regression: pending agent-arm prep returned chat notes: %+v", agentPendingPrep)
	}
	var exposedAt *int64
	if err := e.s.db.R.QueryRowContext(e.ctx,
		`SELECT exposed_at FROM prep_assignments WHERE issue_id = ?`, childIss.ID).Scan(&exposedAt); err != nil {
		t.Fatal(err)
	}
	if exposedAt != nil {
		t.Fatalf("2516.11 regression: pending agent-arm prep recorded exposed_at=%d without agent notes", *exposedAt)
	}

	// Audit 2530.2: same-named repo on a DIFFERENT forge host must NOT authorize
	// custom pre-task commands (only git.example.com is attached to pA).
	if _, err := e.s.SavePipeline(e.ctx, e.admin, pA.Key, "acme/app", SavePipelineOverrideInput{
		Overrides: PipelineConfigOverride{
			CustomPreTask: []PipelineCustomPreTaskCommand{
				{ID: "host_cmd", Command: "echo host-ok", Enabled: true},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	sameHostPlan, err := e.s.GetPreTaskPlanWithHost(e.ctx, e.admin, pA.Key, childIss.Key, "acme/app", "git.example.com")
	if err != nil {
		t.Fatal(err)
	}
	otherHostPlan, err := e.s.GetPreTaskPlanWithHost(e.ctx, e.admin, pA.Key, childIss.Key, "acme/app", "mirror.example.com")
	if err != nil {
		t.Fatal(err)
	}
	for _, blk := range sameHostPlan.Blocks {
		if blk.ID == "host_cmd" && !blk.Authorized {
			t.Fatalf("expected matching forge host to authorize custom command, got %+v", blk)
		}
	}
	for _, blk := range otherHostPlan.Blocks {
		if blk.ID == "host_cmd" && (blk.Authorized || blk.TrustStatus != pipeline.TrustRepoNotAttached) {
			t.Fatalf("2530.2 regression: different forge host authorized custom command: %+v", blk)
		}
	}

	// Audit 2530.3: ListCheckRuns with phase="checks" excludes pre_task rows
	// while phase="pre_task" returns them.
	checksOnly, err := e.s.ListCheckRunsFiltered(e.ctx, e.admin, pA.Key, pipeline.ListCheckRunsFilter{IssueID: 0, Phase: "checks", CheckName: "", Limit: 40})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range checksOnly {
		if r.Phase == pipeline.PhasePreTask {
			t.Fatalf("2530.3 regression: phase=checks returned pre_task run: %+v", r)
		}
	}
	preTaskOnly, err := e.s.ListCheckRunsFiltered(e.ctx, e.admin, pA.Key, pipeline.ListCheckRunsFilter{IssueID: 0, Phase: pipeline.PhasePreTask, CheckName: "", Limit: 40})
	if err != nil {
		t.Fatal(err)
	}
	if len(preTaskOnly) == 0 {
		t.Fatal("expected phase=pre_task to return recorded pre-task runs")
	}

	// Audit 2541.1: runnerTimeouts[JobAutopilot/JobAutopilotStart] + runnerExpireAfter
	// must reach autopilotRunningJobMax (30m) so CheckRunners doesn't expire running jobs early.
	if time.Duration(runnerTimeouts[JobAutopilot])*time.Second+runnerExpireAfter < autopilotRunningJobMax ||
		time.Duration(runnerTimeouts[JobAutopilotStart])*time.Second+runnerExpireAfter < autopilotRunningJobMax {
		t.Fatalf("2541.1 regression: autopilot timeouts (%ds/%ds + %v) expire before autopilotRunningJobMax (%v)",
			runnerTimeouts[JobAutopilot], runnerTimeouts[JobAutopilotStart], runnerExpireAfter, autopilotRunningJobMax)
	}

	// Audit 2541.2: GitLab fork MR (head_repo = '') must NOT be recommended as stack base.
	glParent, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: pA.Key, Title: "GitLab fork MR parent"})
	if err != nil {
		t.Fatal(err)
	}
	glChild, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: pA.Key, Title: "GitLab fork MR child", Parent: glParent.Key})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO pull_requests(id, forge_id, repo, number, title, url, base_ref, head_ref, head_repo, state, created_at, updated_at)
		 VALUES (9107, 9001, 'acme/app', 88, 'Untrusted GitLab Fork MR', 'https://git.example.com/acme/app/pulls/88', 'main', 'main', '', 'open', ?, ?)`,
		now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
		 VALUES (?, 'forgejo', 'pull', 'https://git.example.com/acme/app/pulls/88', 'acme/app', 88, 'Untrusted GitLab Fork MR', 'open', ?)`,
		glParent.ID, now); err != nil {
		t.Fatal(err)
	}
	glPlan, err := e.s.GetPreTaskPlan(e.ctx, editorActor, pA.Key, glChild.Key, "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	if glPlan.RecommendedBase != "" || glPlan.StackPRTitle != "" {
		t.Fatalf("2541.2 regression: GitLab fork MR (head_repo='') recommended as stack base: %+v", glPlan)
	}

	// Audit 2541.5 & 2549.1: SSH subdomain (ssh.git.example.com), sibling SSH
	// domain (git-ssh.corp.example / gitea.corp), and bare alias ("work-alias")
	// all match when acme/app is unambiguously attached to a single forge.
	for _, host := range []string{"ssh.git.example.com", "git-ssh.corp.example", "gitea.corp", "work-alias"} {
		hPlan, err := e.s.GetPreTaskPlanWithHost(e.ctx, e.admin, pA.Key, childIss.Key, "acme/app", host)
		if err != nil {
			t.Fatal(err)
		}
		for _, blk := range hPlan.Blocks {
			if blk.ID == "host_cmd" && !blk.Authorized {
				t.Fatalf("2541.5/2549.1 regression: SSH host %q should match unambiguously attached single-forge repo, got %+v", host, blk)
			}
		}
	}

	// Audit 2549.2: once a second forge (9002) ALSO carries acme/app in
	// project_repos, a bare alias ("work-alias") or ambiguous sibling host
	// fails closed (repo_not_attached) while the exact forge host still passes.
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, 9002, 'acme/app', ?)`,
		pB.ID, now); err != nil {
		t.Fatal(err)
	}
	ambigBarePlan, err := e.s.GetPreTaskPlanWithHost(e.ctx, e.admin, pA.Key, childIss.Key, "acme/app", "work-alias")
	if err != nil {
		t.Fatal(err)
	}
	for _, blk := range ambigBarePlan.Blocks {
		if blk.ID == "host_cmd" && (blk.Authorized || blk.TrustStatus != pipeline.TrustRepoNotAttached) {
			t.Fatalf("2549.2 regression: bare alias authorized across 2 forges carrying acme/app: %+v", blk)
		}
	}
	exactStillOK, err := e.s.GetPreTaskPlanWithHost(e.ctx, e.admin, pA.Key, childIss.Key, "acme/app", "git.example.com")
	if err != nil {
		t.Fatal(err)
	}
	for _, blk := range exactStillOK.Blocks {
		if blk.ID == "host_cmd" && !blk.Authorized {
			t.Fatalf("expected exact forge host git.example.com to remain authorized with 2 forges: %+v", blk)
		}
	}

	// Audit 2541.6 & 2541.7: unassigned ready prep must NOT leak prepped file
	// hints before an arm is drawn, and unassigned pending prep must return
	// Notes=nil without recording shown_at.
	unassignedIss, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: pA.Key, Title: "Unassigned prep issue"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`INSERT INTO task_preps(issue_id, text_hash, state, model, repo, commit_sha, machine, bundle, notes, held_out, created_at, updated_at)
		 VALUES (?, 'h1', 'ready', 'test', 'acme/app', 'abc', 'm1', '{}', '{"files":[{"path":"internal/hot.go"}]}', 0, ?, ?)`,
		unassignedIss.ID, now, now); err != nil {
		t.Fatal(err)
	}
	unassignedPlan, err := e.s.GetPreTaskPlan(e.ctx, editorActor, pA.Key, unassignedIss.Key, "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(unassignedPlan.BaselineNotes, "\n"), "internal/hot.go") {
		t.Fatalf("2541.6 regression: unassigned ready prep leaked file picks before arm draw: %v", unassignedPlan.BaselineNotes)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx,
		`UPDATE task_preps SET state = 'pending', shown_at = NULL WHERE issue_id = ?`, unassignedIss.ID); err != nil {
		t.Fatal(err)
	}
	unassignedPending, err := e.s.GetPrep(e.ctx, agentEditor, unassignedIss.Key, true)
	if err != nil {
		t.Fatal(err)
	}
	if unassignedPending.Notes != nil || unassignedPending.ShownAt != nil {
		t.Fatalf("2541.7 regression: unassigned pending prep returned notes or set shown_at: %+v", unassignedPending)
	}

	// Audit 2541.8: draft issues are hidden from agent callers on both
	// GetPreTaskPlanWithHost and RecordPreTaskRun.
	draftIss, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: pA.Key, Title: "Private draft", Draft: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.GetPreTaskPlanWithHost(e.ctx, agentEditor, pA.Key, draftIss.Key, "acme/app", "git.example.com"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("2541.8 regression: agent read pre-task plan for draft issue, got err=%v", err)
	}
	if err := e.s.RecordPreTaskRun(e.ctx, agentEditor, pA.Key, draftIss.Key, RecordPreTaskRunInput{
		BlockID: "git_sync", Phase: pipeline.PreTaskPhasePreLaunch, Verdict: pipeline.VerdictPass,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("2541.8 regression: agent recorded pre-task run on draft issue, got err=%v", err)
	}
}

// 2540.52: a prep already pending, or one that failed lately, isn't redone at
// each task start; a pending one past prepPendingMax, a failure past
// prepRetryFailed, or one of text that changed since is.
func TestPreTaskPlanLeavesAPrepUnderWayAlone(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "App", "")
	p.Settings.AutoPrep = true
	if _, err := e.s.UpdateProject(e.ctx, e.admin, p.Key, ProjectInput{Settings: &p.Settings}); err != nil {
		t.Fatal(err)
	}
	iss := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Prep under way"})
	_, _, _, hash, err := e.s.prepText(e.ctx, iss.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		state, hash string
		age         time.Duration
		stale       bool
		reason      string
	}{
		{"pending", hash, 5 * time.Minute, false, "already pending"},
		{"pending", hash, prepPendingMax + time.Minute, true, "state is pending"},
		{"pending", "older-text", 5 * time.Minute, true, "text or comments changed"},
		{"failed", hash, time.Hour, false, "last prep failed"},
		{"failed", hash, prepRetryFailed + time.Minute, true, "state is failed"},
		{"ready", hash, time.Hour, false, ""},
	} {
		at := e.s.now().Add(-c.age).UnixMilli()
		if _, err := e.s.db.W.ExecContext(e.ctx,
			`INSERT INTO task_preps(issue_id, state, bundle, text_hash, created_at, updated_at) VALUES (?, ?, '{}', ?, ?, ?)
			 ON CONFLICT(issue_id) DO UPDATE SET state = excluded.state, text_hash = excluded.text_hash, updated_at = excluded.updated_at`,
			iss.ID, c.state, c.hash, at, at); err != nil {
			t.Fatal(err)
		}
		pl, err := e.s.GetPreTaskPlan(e.ctx, e.admin, p.Key, iss.Key, "")
		if err != nil {
			t.Fatal(err)
		}
		if pl.PrepStale != c.stale || pl.PrepMissing || !strings.Contains(pl.PrepReason, c.reason) || (c.reason == "") != (pl.PrepReason == "") {
			t.Errorf("%s prep %s old (hash %s): stale=%v reason %q, want stale=%v and %q", c.state, c.age, c.hash, pl.PrepStale, pl.PrepReason, c.stale, c.reason)
		}
	}
}
