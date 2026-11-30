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
	if !strings.Contains(joinedNotes, "feat/foundation") || !strings.Contains(joinedNotes, "1 recorded escape") {
		t.Fatalf("expected stack + escape baseline notes, got %q", joinedNotes)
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
}
