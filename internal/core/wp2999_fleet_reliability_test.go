package core

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/fleetrecovery"
)

type wp2999UpToDateForge struct {
	ForgeClient
	updated int
}

func (f *wp2999UpToDateForge) BehindBase(context.Context, *Forge, string, string, string) (string, bool, error) {
	return "new-base", true, nil
}

func (f *wp2999UpToDateForge) UpdateBranch(context.Context, *Forge, string, int) error {
	f.updated++
	return nil
}

func (f *wp2999UpToDateForge) Contains(context.Context, *Forge, string, string, string) (bool, error) {
	return false, nil
}

func seedOnlineRunnerWithCLIs(t *testing.T, e *env, u *Actor, name string, clis ...string) *Runner {
	t.Helper()
	yes := true
	cliList := make([]RunnerCLI, 0, len(clis))
	for _, c := range clis {
		cliList = append(cliList, RunnerCLI{Name: c, Version: "1.0", SignedIn: &yes})
	}
	features := []string{FeatureConfine, FeatureAudit}
	for _, c := range clis {
		if c == assessorCLI {
			features = append(features, FeatureConfineAntigravity)
			break
		}
	}
	r, err := e.s.RegisterRunner(e.ctx, u, RunnerRegistration{
		Name:     name,
		Hostname: name,
		OS:       "linux",
		Arch:     "amd64",
		MaxJobs:  4,
		Features: features,
		CLIs:     cliList,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.runnerSeen(r, true)
	return r
}

func attachWP2999Repo(t *testing.T, e *env, projectID, forgeID int64, repo string) {
	t.Helper()
	if _, err := e.s.db.W.Exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, ?, ?)`,
		projectID, forgeID, repo, e.s.nowMS()); err != nil {
		t.Fatal(err)
	}
}

func seedOpenNeedsPersonRequest(t *testing.T, s *Service, projectID, userID, issueID int64, now time.Time) {
	t.Helper()
	var iid any
	if issueID != 0 {
		iid = issueID
	}
	if _, err := s.db.W.Exec(`INSERT INTO requests(project_id, number, user_id, issue_id, kind, state, title, body, created_at, updated_at)
		VALUES (?, (SELECT coalesce(max(number), 0) + 1 FROM requests WHERE project_id = ?), ?, ?, 'question', 'open', 'Human decision needed', 'Please confirm', ?, ?)`,
		projectID, projectID, userID, iid, now.UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
}

// ============================================================================
// SUITE 1: LAYER 1 ALONE (with Layer 2 fleet recovery explicitly disabled)
// ============================================================================

func TestWP2999_L1_BabysitPaceHoldFailsOverToAntigravity(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	be.s.DisableFleetRecovery = true
	now := time.Date(2026, 12, 29, 13, 0, 0, 0, time.UTC)
	be.setClock(now)

	// Online runner with claude + antigravity (no OpenLLMs available).
	be.runnerOnline()
	// Claude is over weekly pace (+23 pts > +15 limit), Antigravity pools are healthy.
	seedClaudeOverPace(t, be.s, be.admin.User.ID, now)

	pr := be.open()
	be.arm(pr.Number)
	be.start(pr)
	be.ci(pr.HeadSHA, CheckFailed)

	// Layer 1 alone must fail over directly to Antigravity instead of resting on Claude quota.
	jobs := be.jobs()
	if len(jobs) != 1 {
		b := be.babysit()
		t.Fatalf("expected 1 dispatched Antigravity round job, got %d (babysit state=%q wait=%q)", len(jobs), b.State, b.Wait)
	}
	in := be.jobInput(jobs[0])
	if in.CLI != assessorCLI {
		t.Fatalf("dispatched CLI = %q, want %q fallback under Claude pace hold", in.CLI, assessorCLI)
	}

	// Verify fleet-wide opencode no_model_at_bar cooldown activates cleanly.
	be.s.noteOpencodeNoBar(now.Add(5 * time.Minute))
	if until, active := be.s.opencodeNoBarActive(now); !active || !until.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("opencodeNoBarActive = (%v, %v), want active until +5m", until, active)
	}
}

func TestWP2999_L1_PrePRAuditPaceHoldRoutesOffClaude(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	be.s.DisableFleetRecovery = true
	now := time.Date(2026, 12, 29, 13, 0, 0, 0, time.UTC)
	be.setClock(now)

	if !nonGatewayModelMeetsBar(AgentModel{CLI: assessorCLI, Model: assessorModel}, trustedAuditBar) {
		t.Fatalf("expected %s/%s to meet trustedAuditBar", assessorCLI, assessorModel)
	}
	if !nonGatewayModelMeetsBar(AgentModel{CLI: assessorCLI, Model: "claude-sonnet-5-5-high"}, trustedAuditBar) {
		t.Fatalf("expected antigravity claude-sonnet to meet trustedAuditBar")
	}

	seedOnlineRunnerWithCLIs(t, be.env, be.admin, "box1", "claude", "antigravity")
	seedClaudeOverPace(t, be.s, be.admin.User.ID, now)

	// Create a single-slot [claude/sonnet] audit directly and advance it while Claude is pace-held.
	modelsRaw, _ := json.Marshal([]AgentModel{{CLI: "claude", Model: "sonnet"}})
	res, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, prompt, author_model, models, slot, status, owner_id, created_at)
		VALUES (?, ?, ?, 'commit', 'head1', 'base1', 'Review this change', 'claude-sonnet-5-5', ?, 0, 'queued', ?, ?)`,
		be.p.ID, be.f.ID, be.repo.Repo, string(modelsRaw), be.admin.User.ID, now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	auditID, _ := res.LastInsertId()

	be.s.advanceAudit(be.ctx, auditID)
	be.s.Wait()

	got, err := be.s.GetAudit(be.ctx, be.admin, auditID)
	if err != nil {
		t.Fatal(err)
	}
	if got.JobID == nil {
		t.Fatalf("expected audit %d to dispatch Antigravity fallback job, got status=%s err=%q", auditID, got.Status, got.Error)
	}
	var jobCLI, jobInputRaw string
	if err := be.s.db.R.QueryRow(`SELECT cli, input FROM runner_jobs WHERE id = ?`, *got.JobID).Scan(&jobCLI, &jobInputRaw); err != nil {
		t.Fatal(err)
	}
	if jobCLI != assessorCLI {
		t.Fatalf("audit dispatched to cli=%q, want %q (must not trap in single-model claude/sonnet hold)", jobCLI, assessorCLI)
	}
}

func TestWP2999_L1_BotReviewLocalFallbackDemotesPaceHeldClaude(t *testing.T) {
	e := newEnv(t)
	e.s.DisableFleetRecovery = true
	now := time.Date(2026, 12, 29, 13, 0, 0, 0, time.UTC)
	e.setClock(now)

	proj := e.project(e.admin, "WP", "kanban")
	seedOnlineRunnerWithCLIs(t, e, e.admin, "box1", "claude", "antigravity")
	seedClaudeOverPace(t, e.s, e.admin.User.ID, now)

	scCtx := withRunnerScope(e.ctx, &runnerScope{
		owner:      e.admin.User.ID,
		projectID:  proj.ID,
		systemRule: true,
	})
	cands, owner, draining := e.s.localReviewFallback(scCtx, nil, nil)
	if draining || owner != e.admin.User.ID || len(cands) == 0 {
		t.Fatalf("localReviewFallback = (%+v, owner=%d, draining=%v), want antigravity candidate", cands, owner, draining)
	}
	if cands[0].CLI != assessorCLI {
		t.Fatalf("first fallback candidate = %+v, want %s ahead of pace-held claude", cands[0], assessorCLI)
	}
}

func TestWP2999_L1_DeferredFollowupAutopilotOffAndPRReconcile(t *testing.T) {
	e := newEnv(t)
	e.s.Forges = &prForge{}
	e.s.DisableFleetRecovery = true
	now := time.Date(2026, 12, 29, 13, 0, 0, 0, time.UTC)
	e.setClock(now)

	proj := e.project(e.admin, "WP", "kanban")
	seedOnlineRunnerWithCLIs(t, e, e.admin, "box1", "antigravity")
	f := e.forge("forgejo", "https://git.example.com", true)
	attachWP2999Repo(t, e, proj.ID, f.ID, "org/repo")

	// Ensure autopilot is explicitly OFF on the project.
	if _, err := e.s.db.W.Exec(`INSERT INTO autopilot_settings(user_id, project_id, enabled, updated_at) VALUES (?, ?, 0, ?)`,
		e.admin.User.ID, proj.ID, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}

	// Create two deferred "Resume review and ship" tasks past their reset timestamp.
	iss1 := e.issue(e.admin, IssueInput{Project: proj.Key, Title: "Resume review and ship: wp/branch-a"})
	iss2 := e.issue(e.admin, IssueInput{Project: proj.Key, Title: "Resume review and ship: wp/branch-b"})
	pastReset := now.Add(-30 * time.Minute).UnixMilli()
	for _, tc := range []struct {
		id     int64
		branch string
		sha    string
	}{
		{iss1.ID, "wp/branch-a", "aaa1111"},
		{iss2.ID, "wp/branch-b", "bbb1111"},
	} {
		if _, err := e.s.db.W.Exec(`UPDATE issues SET hold_at = ?, hold_until = ?, hold_note = 'waiting for reset' WHERE id = ?`,
			now.Add(-2*time.Hour).UnixMilli(), pastReset, tc.id); err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.db.W.Exec(`INSERT INTO review_quota_events(project_id, retro_issue_id, user_id, repo, branch, head_sha, strategy, trigger_source, reset_at, created_at)
			VALUES (?, ?, ?, 'org/repo', ?, ?, ?, 'pre_pr', ?, ?)`,
			proj.ID, tc.id, e.admin.User.ID, tc.branch, tc.sha, QuotaStrategySkipped, pastReset, now.Add(-2*time.Hour).UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}

	// Verify branch-level deduplication reuses iss1 even when headSHA changes on wp/branch-a.
	foundID, _, err := e.s.findOpenQuotaFollowup(e.ctx, e.s.db.R, proj.ID, 0, 0, "org/repo", "wp/branch-a", "aaa2222", "")
	if err != nil || foundID != iss1.ID {
		t.Fatalf("findOpenQuotaFollowup(new sha on same branch) = (%d, %v), want %d", foundID, err, iss1.ID)
	}

	// Open a PR on wp/branch-b; reconcileQuotaFollowupsOnPR must close iss2 automatically.
	prRes, err := e.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, state, head_ref, base_ref, head_sha, url, created_at, updated_at)
		VALUES (?, 'org/repo', 953, 'Branch B PR', 'draft', 'wp/branch-b', 'main', 'bbb2222', 'https://git.example/org/repo/pulls/953', ?, ?)`,
		f.ID, now.UnixMilli(), now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	prID, _ := prRes.LastInsertId()

	resumed := e.s.resumeDueQuotaFollowups(e.ctx)
	if resumed != 2 {
		t.Fatalf("resumeDueQuotaFollowups = %d, want 2 (1 dispatched + 1 reconciled)", resumed)
	}
	// iss1 must have a queued continuation job even with autopilot OFF.
	var jobCount int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM runner_jobs WHERE source = 'quota_followup_resume' AND source_id = ?`, iss1.ID).Scan(&jobCount); err != nil {
		t.Fatal(err)
	}
	if jobCount != 1 {
		t.Fatalf("expected 1 continuation job for %s with autopilot off, got %d", iss1.Key, jobCount)
	}
	// iss2 must be closed in CatDone and linked in review_quota_events.pr_id.
	var cat string
	var linkedPR int64
	if err := e.s.db.R.QueryRow(`SELECT st.category FROM issues i JOIN statuses st ON st.id = i.status_id WHERE i.id = ?`, iss2.ID).Scan(&cat); err != nil {
		t.Fatal(err)
	}
	if cat != CatDone {
		t.Fatalf("iss2 status category = %q, want %q after PR opened on same branch", cat, CatDone)
	}
	if err := e.s.db.R.QueryRow(`SELECT coalesce(pr_id, 0) FROM review_quota_events WHERE retro_issue_id = ?`, iss2.ID).Scan(&linkedPR); err != nil {
		t.Fatal(err)
	}
	if linkedPR != prID {
		t.Fatalf("review_quota_events.pr_id = %d, want %d", linkedPR, prID)
	}
}

func TestWP2999_L1_NoModelAtBarBackpressureAndUsageGuardBounds(t *testing.T) {
	e := newEnv(t)
	e.s.DisableFleetRecovery = true
	now := time.Date(2026, 12, 29, 13, 0, 0, 0, time.UTC)
	e.setClock(now)

	// 1. Headerless 503 no_model_at_bar preserves noteWait == nil (so
	// request_review same-family fallback and bot_runs errProvidersDown
	// recovery keep working), while explicit Retry-After parks cleanly.
	leHeaderless := &llmError{status: http.StatusServiceUnavailable, errCode: gatewayNoModelAtBar, hasEnvelope: true, body: "nothing at the quality bar"}
	if waitErr := e.s.noteWait(aiContext(e.ctx, "review"), 42, "review,free", leHeaderless); waitErr != nil {
		t.Fatalf("noteWait(headerless 503 no_model_at_bar) = %+v, want nil", waitErr)
	}
	leRetry := &llmError{status: http.StatusServiceUnavailable, errCode: gatewayNoModelAtBar, hasEnvelope: true, retryAfter: 5 * time.Minute, body: "nothing at the quality bar"}
	if waitErr := e.s.noteWait(aiContext(e.ctx, "review"), 42, "review,free", leRetry); waitErr == nil || waitErr.why != "busy" || !waitErr.until.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("noteWait(503 no_model_at_bar with Retry-After) = %+v, want busy cooldown +5m", waitErr)
	}

	// 2. Narrow per-bar parking (not global gwHealth backpressure) parks reviewFloorBar for bounded TTL (Audit 7213.11).
	e.s.parkGatewayBar(e.ctx, &CodeAudit{ID: 1, Weakest: reviewFloorBar, targetFamily: "gemini"}, 0)
	if e.s.gatewayMeetsBar(reviewFloorBar, "gemini") {
		t.Fatalf("expected reviewFloorBar to be parked after parkGatewayBar")
	}

	// 3. Audit helper per-bar cooldown engages cleanly.
	e.s.noteHelperBarCooldown(reviewFloorBar, 0)
	if until, cooled := e.s.helperBarCooldownUntil(reviewFloorBar, now); !cooled || !until.After(now) {
		t.Fatalf("helperBarCooldownUntil = (%v, %v), want active cooldown", until, cooled)
	}

	// 5. EXPLAIN QUERY PLAN verifies new usage_guard indexes are used.
	uid := e.admin.User.ID
	for _, tc := range []struct {
		name string
		sql  string
		args []any
		want string
	}{
		{
			name: "usage_sessions_user_session",
			sql:  `SELECT DISTINCT session, machine FROM usage_sessions WHERE user_id = ? AND machine != '' AND session IN ('s1','s2')`,
			args: []any{uid},
			want: "usage_sessions_user_session",
		},
		{
			name: "agent_sessions_user_nonclaude_seen",
			sql:  `SELECT machine, cli_id FROM agent_sessions WHERE user_id = ? AND cli != '' AND cli != 'claude' AND last_seen_at >= ?`,
			args: []any{uid, now.Add(-24 * time.Hour).UnixMilli()},
			want: "agent_sessions_user_nonclaude_seen",
		},
		{
			name: "agent_sessions_user_nonclaude_open",
			sql:  `SELECT machine, cli_id FROM agent_sessions WHERE user_id = ? AND cli != '' AND cli != 'claude' AND ended_at IS NULL`,
			args: []any{uid},
			want: "agent_sessions_user_nonclaude_open",
		},
	} {
		rows, err := e.s.db.R.QueryContext(e.ctx, "EXPLAIN QUERY PLAN "+tc.sql, tc.args...)
		if err != nil {
			t.Fatalf("explain %s: %v", tc.name, err)
		}
		var plan strings.Builder
		for rows.Next() {
			var a, b, c int
			var d string
			_ = rows.Scan(&a, &b, &c, &d)
			plan.WriteString(d + "\n")
		}
		_ = rows.Close()
		if !strings.Contains(plan.String(), tc.want) {
			t.Fatalf("%s query plan did not use %s:\n%s", tc.name, tc.want, plan.String())
		}
	}
}

func TestWP2999_L1_ObsoleteCandidatePushSupersededWithoutMaskingRealFailures(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	be.s.DisableFleetRecovery = true
	now := time.Date(2026, 12, 29, 13, 0, 0, 0, time.UTC)
	be.setClock(now)

	pr := be.open()
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET base_ref = 'main' WHERE id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	pr.BaseRef = "main"
	if _, err := be.s.db.W.Exec(`INSERT INTO branch_activity(forge_id, repo, branch, head_sha, before_sha, pushed_at)
		VALUES (?, ?, 'main', 'new-base', 'old-base', ?)
		ON CONFLICT(forge_id, repo, branch) DO UPDATE SET head_sha = excluded.head_sha, pushed_at = excluded.pushed_at`,
		pr.ForgeID, pr.Repo, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	// Record an ended failed merge-queue candidate on an older base_sha ("old-base").
	headsRaw, _ := json.Marshal([]stackHead{{PRID: pr.ID, SHA: pr.HeadSHA}})
	if _, err := be.s.db.W.Exec(`INSERT INTO queue_stacks(forge_id, repo, base_ref, base_sha, heads, branch, state, pr_id, created_at, ended_at)
		VALUES (?, ?, ?, 'old-base', ?, 'wp-queue/main/7-abc', ?, ?, ?, ?)`,
		pr.ForgeID, pr.Repo, pr.BaseRef, string(headsRaw), stackFailed, pr.ID, now.UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	checks := []CommitCheck{
		{Name: "ci / lint (pull_request)", State: CheckSuccess},
		{Name: "ci / lint (push)", State: CheckFailed, Description: candFailDescPrefix + "wp-queue/main/910-abc"},
	}
	filtered := be.s.dropObsoleteCandidateChecks(be.ctx, pr.ForgeID, pr.Repo, pr.HeadSHA, checks)
	if len(filtered) != 1 || filtered[0].Name != "ci / lint (pull_request)" {
		t.Fatalf("dropObsoleteCandidateChecks = %+v, want obsolete candidate push failure dropped", filtered)
	}

	// Genuine (pull_request) failure must NEVER be dropped.
	realFail := []CommitCheck{
		{Name: "ci / lint (pull_request)", State: CheckFailed, Description: "lint error"},
	}
	if got := be.s.dropObsoleteCandidateChecks(be.ctx, pr.ForgeID, pr.Repo, pr.HeadSHA, realFail); len(got) != 1 {
		t.Fatalf("genuine pull_request failure was dropped: %+v", got)
	}
}

// ============================================================================
// SUITE 2: LAYER 2 ALONE (Layer 1 bypassed via direct broken DB state injection)
// ============================================================================

func TestWP2999_L2_RecoversStuckSingleModelClaudeAuditAndRespectsNeedsPerson(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := time.Date(2026, 12, 29, 13, 30, 0, 0, time.UTC)
	be.setClock(now)

	seedOnlineRunnerWithCLIs(t, be.env, be.admin, "box1", "claude", "antigravity")
	seedClaudeOverPace(t, be.s, be.admin.User.ID, now)

	// Bypass Layer 1: inject two stuck queued 1-slot ["claude/sonnet"] audits directly in DB (25m old).
	modelsRaw, _ := json.Marshal([]AgentModel{{CLI: "claude", Model: "sonnet"}})
	oldAt := now.Add(-25 * time.Minute).UnixMilli()
	injectAudit := func(issueID int64) (auditID, jobID int64) {
		jres, err := be.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, source, cli, state, input, timeout, created_at)
			VALUES (?, ?, 'audit', 'claude', 'queued', '{}', 600, ?)`, be.admin.User.ID, JobAudit, oldAt)
		if err != nil {
			t.Fatal(err)
		}
		jobID, _ = jres.LastInsertId()
		ares, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, fix_issue_id, forge_id, repo, target, ref, base, prompt, author_model, models, slot, status, job_id, owner_id, created_at)
			VALUES (?, ?, ?, ?, 'commit', 'head1', 'base1', 'Review this change', 'claude-sonnet-5-5', ?, 0, 'queued', ?, ?, ?)`,
			be.p.ID, issueID, be.f.ID, be.repo.Repo, string(modelsRaw), jobID, be.admin.User.ID, oldAt)
		if err != nil {
			t.Fatal(err)
		}
		auditID, _ = ares.LastInsertId()
		return auditID, jobID
	}

	issRecover := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Recoverable audit task"})
	issHuman := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Human-blocked audit task"})
	seedOpenNeedsPersonRequest(t, be.s, be.p.ID, be.admin.User.ID, issHuman.ID, now)

	aRecover, oldJob := injectAudit(issRecover.ID)
	aHuman, humanJob := injectAudit(issHuman.ID)

	rep := be.s.RunFleetRecoveryOnce(be.ctx)
	be.s.Wait()
	if rep.Executed < 1 {
		t.Fatalf("expected Layer 2 to recover stuck audit, got rep=%+v", rep)
	}

	// Blocked Claude job on aRecover must be cancelled and replaced with Antigravity.
	var oldState string
	if err := be.s.db.R.QueryRow(`SELECT state FROM runner_jobs WHERE id = ?`, oldJob).Scan(&oldState); err != nil {
		t.Fatal(err)
	}
	if oldState != "cancelled" {
		t.Fatalf("old stuck Claude job state = %q, want cancelled", oldState)
	}
	got, err := be.s.GetAudit(be.ctx, be.admin, aRecover)
	if err != nil {
		t.Fatal(err)
	}
	if got.JobID == nil || *got.JobID == oldJob {
		t.Fatalf("expected new Antigravity job on audit %d, got jobID=%v status=%s err=%q", aRecover, got.JobID, got.Status, got.Error)
	}
	var newCLI string
	if err := be.s.db.R.QueryRow(`SELECT cli FROM runner_jobs WHERE id = ?`, *got.JobID).Scan(&newCLI); err != nil {
		t.Fatal(err)
	}
	if newCLI != assessorCLI {
		t.Fatalf("recovered audit job CLI = %q, want %q", newCLI, assessorCLI)
	}

	// Human-blocked audit must remain completely untouched.
	var humanJobState string
	if err := be.s.db.R.QueryRow(`SELECT state FROM runner_jobs WHERE id = ?`, humanJob).Scan(&humanJobState); err != nil {
		t.Fatal(err)
	}
	if humanJobState != "queued" {
		t.Fatalf("human-blocked audit job state = %q (audit %d), want untouched queued", humanJobState, aHuman)
	}
}

func TestWP2999_L2_RecoversStrandedDeferredTaskAutopilotOffAndHumanExclusion(t *testing.T) {
	e := newEnv(t)
	e.s.Forges = &prForge{}
	now := time.Date(2026, 12, 29, 13, 30, 0, 0, time.UTC)
	e.setClock(now)

	proj := e.project(e.admin, "WP", "kanban")
	seedOnlineRunnerWithCLIs(t, e, e.admin, "box1", "antigravity")
	f := e.forge("forgejo", "https://git.example.com", true)
	attachWP2999Repo(t, e, proj.ID, f.ID, "org/repo")

	// Autopilot OFF.
	_, _ = e.s.db.W.Exec(`INSERT INTO autopilot_settings(user_id, project_id, enabled, updated_at) VALUES (?, ?, 0, ?)`, e.admin.User.ID, proj.ID, now.UnixMilli())

	issStranded := e.issue(e.admin, IssueInput{Project: proj.Key, Title: "Resume review and ship: wp/stranded"})
	issHumanHeld := e.issue(e.admin, IssueInput{Project: proj.Key, Title: "Resume review and ship: wp/human-held"})
	pastReset := now.Add(-2 * time.Hour).UnixMilli()
	_, _ = e.s.db.W.Exec(`UPDATE issues SET hold_at = ?, hold_until = ? WHERE id = ?`, pastReset, pastReset, issStranded.ID)
	_, _ = e.s.db.W.Exec(`UPDATE issues SET hold_at = ?, hold_until = ?, hold_person = 1 WHERE id = ?`, pastReset, pastReset, issHumanHeld.ID)
	for _, tc := range []struct {
		id     int64
		branch string
	}{{issStranded.ID, "wp/stranded"}, {issHumanHeld.ID, "wp/human-held"}} {
		_, err := e.s.db.W.Exec(`INSERT INTO review_quota_events(project_id, retro_issue_id, user_id, repo, branch, head_sha, strategy, trigger_source, reset_at, created_at)
			VALUES (?, ?, ?, 'org/repo', ?, 'abc1234', ?, 'pre_pr', ?, ?)`,
			proj.ID, tc.id, e.admin.User.ID, tc.branch, QuotaStrategySkipped, pastReset, pastReset)
		if err != nil {
			t.Fatal(err)
		}
	}

	rep := e.s.RunFleetRecoveryOnce(e.ctx)
	if rep.Executed != 1 {
		t.Fatalf("expected 1 Layer 2 deferred dispatch, got rep=%+v", rep)
	}
	var cnt int
	_ = e.s.db.R.QueryRow(`SELECT count(*) FROM runner_jobs WHERE source = 'fleet_recovery' AND source_id = ?`, issStranded.ID).Scan(&cnt)
	if cnt != 1 {
		t.Fatalf("expected fleet_recovery job for stranded task, got %d", cnt)
	}
	_ = e.s.db.R.QueryRow(`SELECT count(*) FROM runner_jobs WHERE source = 'fleet_recovery' AND source_id = ?`, issHumanHeld.ID).Scan(&cnt)
	if cnt != 0 {
		t.Fatalf("human-held task must not be dispatched by Layer 2, got %d jobs", cnt)
	}
}

func TestWP2999_L2_RecoversUnarmedWipAutoDraftAndWakesRestingBabysitter(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := time.Date(2026, 12, 29, 13, 30, 0, 0, time.UTC)
	be.setClock(now)

	be.runnerOnline()
	seedClaudeOverPace(t, be.s, be.admin.User.ID, now)

	// 1. Inject an unarmed WipAuto draft with dead session + completed audit finding + no babysitter.
	prUnarmed := be.open()
	oldAt := now.Add(-30 * time.Minute).UnixMilli()
	_, err := be.s.db.W.Exec(`UPDATE pull_requests SET state = 'draft', wip_auto = 1, armed_at = NULL, updated_at = ? WHERE id = ?`, oldAt, prUnarmed.ID)
	if err != nil {
		t.Fatal(err)
	}
	modelsRaw, _ := json.Marshal([]AgentModel{{CLI: "claude", Model: "sonnet"}})
	ares, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, pr_id, forge_id, repo, target, ref, base, models, slot, status, owner_id, created_at)
		VALUES (?, ?, ?, ?, 'pr', ?, 'base1', ?, 0, 'done', ?, ?)`,
		be.p.ID, prUnarmed.ID, prUnarmed.ForgeID, prUnarmed.Repo, prUnarmed.HeadSHA, string(modelsRaw), be.admin.User.ID, oldAt)
	if err != nil {
		t.Fatal(err)
	}
	aid, _ := ares.LastInsertId()
	if _, err := be.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, severity, state, path, title, problem)
		VALUES (?, 1, 'high', 'open', 'a.go', 'Bug', 'Fix me')`, aid); err != nil {
		t.Fatal(err)
	}

	// 2. Inject a resting babysitter on a second PR (bypassing Layer 1).
	pr2 := bsPR
	pr2.Number = 8
	pr2.HeadRef = "branch-8"
	pr2.HeadSHA = "8888888aaaa"
	be.pullHook("opened", pr2)
	be.s.Wait()
	be.drain()
	prRest := be.pr(8)
	be.arm(prRest.Number)
	be.start(prRest)
	var bRestID int64
	if err := be.s.db.R.QueryRow(`SELECT id FROM babysits WHERE pr_id = ? AND ended_at IS NULL`, prRest.ID).Scan(&bRestID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`UPDATE babysits SET state = ?, wait = ?, updated_at = ? WHERE id = ?`,
		BabysitResting, babysitQuotaWaitPrefix+"week over pace", oldAt, bRestID); err != nil {
		t.Fatal(err)
	}

	rep := be.s.RunFleetRecoveryOnce(be.ctx)
	be.s.Wait()
	if rep.Executed < 2 {
		t.Fatalf("expected Layer 2 to recover both unarmed draft and resting babysit, got rep=%+v", rep)
	}

	// Unarmed draft must now have an active babysitter.
	var bsCount int
	_ = be.s.db.R.QueryRow(`SELECT count(*) FROM babysits WHERE pr_id = ? AND ended_at IS NULL`, prUnarmed.ID).Scan(&bsCount)
	if bsCount != 1 {
		t.Fatalf("expected active babysitter enrolled on unarmed draft PR #%d, got %d", prUnarmed.Number, bsCount)
	}

	// Resting babysit must be woken from BabysitResting.
	var restState string
	_ = be.s.db.R.QueryRow(`SELECT state FROM babysits WHERE id = ?`, bRestID).Scan(&restState)
	if restState == BabysitResting {
		t.Fatalf("resting babysit was not woken by Layer 2")
	}
}

func TestWP2999_L2_ObsoleteCandidateRecoveryAndSingleEscalationCap(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := time.Date(2026, 12, 29, 13, 30, 0, 0, time.UTC)
	be.setClock(now)

	pr := be.open()
	be.arm(pr.Number)
	oldAt := now.Add(-30 * time.Minute).UnixMilli()
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET base_ref = 'main' WHERE id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	pr.BaseRef = "main"
	if _, err := be.s.db.W.Exec(`INSERT INTO branch_activity(forge_id, repo, branch, head_sha, before_sha, pushed_at)
		VALUES (?, ?, 'main', 'new-base', 'old-base', ?)
		ON CONFLICT(forge_id, repo, branch) DO UPDATE SET head_sha = excluded.head_sha, pushed_at = excluded.pushed_at`,
		pr.ForgeID, pr.Repo, oldAt); err != nil {
		t.Fatal(err)
	}
	// Inject failed CI head with synthetic merge-queue candidate failure on an old base_sha.
	var hid int64
	if err := be.s.db.W.QueryRow(`INSERT INTO ci_heads(forge_id, repo, sha, state, seen_at, checked_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(forge_id, repo, sha) DO UPDATE SET state = excluded.state, checked_at = excluded.checked_at
		RETURNING id`,
		pr.ForgeID, pr.Repo, pr.HeadSHA, CIFailed, oldAt, oldAt).Scan(&hid); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`INSERT INTO ci_checks(head_id, name, state, description, updated_at) VALUES (?, 'ci / lint (push)', 'failed', ?, ?)
		ON CONFLICT(head_id, name) DO UPDATE SET state = excluded.state, description = excluded.description, updated_at = excluded.updated_at`,
		hid, candFailDescPrefix+"wp-queue/main/910-abc", oldAt); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET ci_state = ?, updated_at = ? WHERE id = ?`, CIFailed, oldAt, pr.ID); err != nil {
		t.Fatal(err)
	}
	headsRaw, _ := json.Marshal([]stackHead{{PRID: pr.ID, SHA: pr.HeadSHA}})
	if _, err := be.s.db.W.Exec(`INSERT INTO queue_stacks(forge_id, repo, base_ref, base_sha, heads, branch, state, pr_id, created_at, ended_at)
		VALUES (?, ?, ?, 'old-base', ?, 'wp-queue/main/7-abc', ?, ?, ?, ?)`,
		pr.ForgeID, pr.Repo, pr.BaseRef, string(headsRaw), stackFailed, pr.ID, oldAt, oldAt); err != nil {
		t.Fatal(err)
	}

	cfg := fleetrecovery.DefaultConfig()
	cfg.BackoffBase = time.Minute
	cfg.MaxAttempts = 2

	// Attempt 1
	r1 := be.s.RunFleetRecoveryWithConfig(be.ctx, cfg)
	if r1.Executed != 1 {
		t.Fatalf("tick 1: got %+v, want 1 executed attempt", r1)
	}
	// Immediate tick within backoff window -> 0 actions.
	rImmediate := be.s.RunFleetRecoveryWithConfig(be.ctx, cfg)
	if rImmediate.Planned != 0 {
		t.Fatalf("immediate retry ignored backoff: %+v", rImmediate)
	}
	// Attempt 2 after backoff.
	now = now.Add(2 * time.Minute)
	be.setClock(now)
	r2 := be.s.RunFleetRecoveryWithConfig(be.ctx, cfg)
	if r2.Executed != 1 {
		t.Fatalf("tick 2: got %+v, want 2nd bounded attempt", r2)
	}
	// Attempt 3 (cap reached) -> emits exactly 1 escalation alert.
	now = now.Add(5 * time.Minute)
	be.setClock(now)
	r3 := be.s.RunFleetRecoveryWithConfig(be.ctx, cfg)
	if r3.Escalated != 1 {
		t.Fatalf("tick 3: got %+v, want 1 escalation after cap reached", r3)
	}
	// Tick 4 -> already escalated, must NOT spam alerts.
	now = now.Add(10 * time.Minute)
	be.setClock(now)
	r4 := be.s.RunFleetRecoveryWithConfig(be.ctx, cfg)
	if r4.Planned != 0 || r4.Escalated != 0 {
		t.Fatalf("tick 4: got %+v, want 0 after escalation already sent", r4)
	}
}

func TestWP2999_PreservesWP1081PostPRRetroTasks(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := time.Date(2026, 12, 29, 14, 0, 0, 0, time.UTC)
	be.setClock(now)

	pr := be.open()
	retro := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Retrospective adversarial review: WP-1"})
	pastReset := now.Add(-1 * time.Hour).UnixMilli()
	if _, err := be.s.db.W.Exec(`INSERT INTO review_quota_events(project_id, pr_id, retro_issue_id, user_id, repo, branch, head_sha, strategy, trigger_source, reset_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'openllms_timeout', ?, ?)`,
		be.p.ID, pr.ID, retro.ID, be.admin.User.ID, pr.Repo, pr.HeadRef, pr.HeadSHA, QuotaStrategySkipped, pastReset, pastReset); err != nil {
		t.Fatal(err)
	}

	// Neither Layer 1 reconciliation, Layer 1 post-reset resume, nor Layer 2
	// fleet recovery may auto-close or hijack a post-PR WP-1081 retrospective
	// adversarial review task.
	if n := be.s.reconcileQuotaFollowupsOnPR(be.ctx, pr.ID); n != 0 {
		t.Fatalf("reconcileQuotaFollowupsOnPR closed %d WP-1081 retro tasks, want 0", n)
	}
	if n := be.s.resumeDueQuotaFollowups(be.ctx); n != 0 {
		t.Fatalf("resumeDueQuotaFollowups touched %d WP-1081 retro tasks, want 0", n)
	}
	rep := be.s.RunFleetRecoveryOnce(be.ctx)
	if rep.Executed != 0 {
		t.Fatalf("RunFleetRecoveryOnce executed %+v on WP-1081 retro task, want 0", rep)
	}
	got, err := be.s.GetIssue(be.ctx, be.admin, retro.Key)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Category != CatTodo {
		t.Fatalf("WP-1081 retro task status = %q, want %q untouched", got.Status.Category, CatTodo)
	}
}

func TestWP2999_L2_GreenDraftRespectsManualMergeAndUsesAgentActor(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := time.Date(2026, 12, 29, 14, 0, 0, 0, time.UTC)
	be.setClock(now)

	pr := be.open()
	oldAt := now.Add(-30 * time.Minute).UnixMilli()
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET state = 'draft', wip_auto = 1, armed_at = NULL, ci_state = ?, updated_at = ? WHERE id = ?`,
		CIPassed, oldAt, pr.ID); err != nil {
		t.Fatal(err)
	}

	// 1. Manual-merge repo policy (AutoMerge=false) -> Layer 2 MUST NOT arm it.
	if _, err := be.s.db.W.Exec(`UPDATE project_repos SET auto_merge = 0 WHERE forge_id = ? AND repo = ? COLLATE NOCASE`, pr.ForgeID, pr.Repo); err != nil {
		t.Fatal(err)
	}
	repManual := be.s.RunFleetRecoveryOnce(be.ctx)
	if repManual.Executed != 0 {
		t.Fatalf("Layer 2 armed a manual-merge repo draft: rep=%+v", repManual)
	}
	if cur, _ := be.s.prByID(be.ctx, be.s.db.R, pr.ID); cur.ArmedAt != nil {
		t.Fatalf("manual-merge repo draft was armed")
	}

	// 2. Enable AutoMerge, add an unresolved review comment -> still MUST NOT arm.
	if _, err := be.s.db.W.Exec(`UPDATE project_repos SET auto_merge = 1 WHERE forge_id = ? AND repo = ? COLLATE NOCASE`, pr.ForgeID, pr.Repo); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`INSERT INTO review_comments(pr_id, kind, ext_id, author, body, verdict, seen_at, created_at, updated_at)
		VALUES (?, 'inline', 'rc-open-1', 'reviewer', 'Please fix this', 'new', ?, ?, ?)`, pr.ID, oldAt, oldAt, oldAt); err != nil {
		t.Fatal(err)
	}
	if repComment := be.s.RunFleetRecoveryOnce(be.ctx); repComment.Executed != 0 {
		t.Fatalf("Layer 2 armed a draft with unresolved review comment: rep=%+v", repComment)
	}

	// 3. Resolve comment and seed completed clean audit on head_sha -> genuinely
	// green clean reviewed WipAuto draft -> Layer 2 arms using an agent actor.
	if _, err := be.s.db.W.Exec(`UPDATE review_comments SET verdict = 'verified', resolved = 1 WHERE pr_id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	modelsRaw, _ := json.Marshal([]AgentModel{{CLI: "claude", Model: "sonnet"}})
	if _, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, pr_id, forge_id, repo, target, ref, base, models, slot, status, owner_id, created_at)
		VALUES (?, ?, ?, ?, 'pr', ?, 'base1', ?, 0, 'done', ?, ?)`,
		be.p.ID, pr.ID, pr.ForgeID, pr.Repo, pr.HeadSHA, string(modelsRaw), be.admin.User.ID, oldAt); err != nil {
		t.Fatal(err)
	}
	repGreen := be.s.RunFleetRecoveryOnce(be.ctx)
	if repGreen.Executed != 1 {
		t.Fatalf("expected Layer 2 to arm green clean draft, got rep=%+v", repGreen)
	}
	cur, err := be.s.prByID(be.ctx, be.s.db.R, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cur.ArmedAt == nil {
		t.Fatalf("expected green clean WipAuto draft to be armed")
	}
	if cur.ArmedAgent != "waypoint-fleet-recovery" {
		t.Fatalf("ArmedAgent = %q, want waypoint-fleet-recovery (must not impersonate human)", cur.ArmedAgent)
	}
}

func TestWP2999_L2_HealthyAuditUntouchedAndClaimRaceSafe(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := time.Date(2026, 12, 29, 14, 0, 0, 0, time.UTC)
	be.setClock(now)

	// Both Claude and Antigravity healthy (NO pace hold on Claude).
	be.runnerOnline()
	oldAt := now.Add(-20 * time.Minute).UnixMilli()
	modelsRaw, _ := json.Marshal([]AgentModel{{CLI: "claude", Model: "sonnet"}})
	jres, err := be.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, source, cli, state, input, timeout, created_at)
		VALUES (?, ?, 'audit', 'claude', 'queued', '{}', 600, ?)`, be.admin.User.ID, JobAudit, oldAt)
	if err != nil {
		t.Fatal(err)
	}
	jobID, _ := jres.LastInsertId()
	ares, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, prompt, author_model, models, slot, status, job_id, owner_id, created_at)
		VALUES (?, ?, ?, 'commit', 'head1', 'base1', 'Review', 'claude-sonnet-5-5', ?, 0, 'queued', ?, ?, ?)`,
		be.p.ID, be.f.ID, be.repo.Repo, string(modelsRaw), jobID, be.admin.User.ID, oldAt)
	if err != nil {
		t.Fatal(err)
	}
	auditID, _ := ares.LastInsertId()

	// 1. Healthy Claude backlog >10m MUST NOT be cancelled/rerouted.
	if rep := be.s.RunFleetRecoveryOnce(be.ctx); rep.Planned != 0 {
		t.Fatalf("Layer 2 planned reroute for healthy queued audit: %+v", rep)
	}

	// 2. Simulate concurrent claim (state='running') before recoverStuckAudit runs:
	// CAS check must abort without clearing code_audits.job_id or cancelling running job.
	if _, err := be.s.db.W.Exec(`UPDATE runner_jobs SET state = 'running' WHERE id = ?`, jobID); err != nil {
		t.Fatal(err)
	}
	outcome, _ := be.s.recoverStuckAudit(be.ctx, fleetrecovery.PlanAction{
		TargetID:    auditID,
		TargetCLI:   assessorCLI,
		TargetModel: assessorModel,
	}, now)
	if outcome != "already_claimed" {
		t.Fatalf("recoverStuckAudit on running job = %q, want already_claimed", outcome)
	}
	var stillJob int64
	if err := be.s.db.R.QueryRow(`SELECT coalesce(job_id, 0) FROM code_audits WHERE id = ?`, auditID).Scan(&stillJob); err != nil {
		t.Fatal(err)
	}
	if stillJob != jobID {
		t.Fatalf("code_audits.job_id = %d after CAS abort, want %d preserved", stillJob, jobID)
	}
}

func TestWP2999_DeferredFailedJobRecoveredByLayer2(t *testing.T) {
	e := newEnv(t)
	e.s.Forges = &prForge{}
	now := time.Date(2026, 12, 29, 14, 0, 0, 0, time.UTC)
	e.setClock(now)

	proj := e.project(e.admin, "WP", "kanban")
	seedOnlineRunnerWithCLIs(t, e, e.admin, "box1", "antigravity")
	f := e.forge("forgejo", "https://git.example.com", true)
	attachWP2999Repo(t, e, proj.ID, f.ID, "org/repo")

	iss := e.issue(e.admin, IssueInput{Project: proj.Key, Title: "Resume review and ship: wp/retry-after-fail"})
	pastReset := now.Add(-2 * time.Hour).UnixMilli()
	if _, err := e.s.db.W.Exec(`INSERT INTO review_quota_events(project_id, retro_issue_id, user_id, repo, branch, head_sha, strategy, trigger_source, reset_at, created_at)
		VALUES (?, ?, ?, 'org/repo', 'wp/retry-after-fail', 'abc1234', ?, 'pre_pr', ?, ?)`,
		proj.ID, iss.ID, e.admin.User.ID, QuotaStrategySkipped, pastReset, pastReset); err != nil {
		t.Fatal(err)
	}

	// Layer 1 dispatches and moves to In Progress.
	if n := e.s.resumeDueQuotaFollowups(e.ctx); n != 1 {
		t.Fatalf("Layer 1 resumeDueQuotaFollowups = %d, want 1", n)
	}
	// Simulate the dispatched continuation job failing.
	if _, err := e.s.db.W.Exec(`UPDATE runner_jobs SET state = 'failed', finished_at = ? WHERE source = 'quota_followup_resume' AND source_id = ?`, now.UnixMilli(), iss.ID); err != nil {
		t.Fatal(err)
	}
	// Layer 2 Detector B must detect the abandoned In Progress deferred task and dispatch a recovery retry.
	rep := e.s.RunFleetRecoveryOnce(e.ctx)
	if rep.Executed != 1 {
		t.Fatalf("Layer 2 failed to recover abandoned In Progress deferred task: %+v", rep)
	}
	var cnt int
	_ = e.s.db.R.QueryRow(`SELECT count(*) FROM runner_jobs WHERE source = 'fleet_recovery' AND source_id = ? AND state = 'queued'`, iss.ID).Scan(&cnt)
	if cnt != 1 {
		t.Fatalf("expected 1 queued fleet_recovery retry job, got %d", cnt)
	}
}

func TestWP2999_L2_ObsoleteCandidateHappyPathAndOverrideSurvival(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := time.Date(2026, 12, 29, 14, 0, 0, 0, time.UTC)
	be.setClock(now)
	be.runnerOnline()

	// 1. Verify fleetRecoveryOverrides survives multiple resolveRoundFallbackInfo
	// calls within dispatchRound until EnqueueRunnerJob succeeds.
	pr := be.open()
	be.arm(pr.Number)
	be.start(pr)
	b := be.babysit()
	be.s.fleetRecoveryOverrides.Store(pr.ID, fleetRecoveryPoolOverride{
		cli:     assessorCLI,
		model:   assessorModel,
		expires: now.Add(15 * time.Minute),
	})
	fb1 := be.s.resolveRoundFallbackInfo(be.ctx, b, pr, rungBase)
	fb2 := be.s.resolveRoundFallbackInfo(be.ctx, b, pr, rungStrong)
	if fb1.cli != assessorCLI || fb2.cli != assessorCLI {
		t.Fatalf("Layer 2 override dropped before dispatch: fb1=%+v fb2=%+v", fb1, fb2)
	}
	be.s.fleetRecoveryOverrides.Delete(pr.ID)

	// 2. Verify Detector E happy path (syncUpdated) when forge merges base cleanly.
	oldAt := now.Add(-30 * time.Minute).UnixMilli()
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET base_ref = 'main' WHERE id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	pr.BaseRef = "main"
	if _, err := be.s.db.W.Exec(`INSERT INTO branch_activity(forge_id, repo, branch, head_sha, before_sha, pushed_at)
		VALUES (?, ?, 'main', 'new-base', 'old-base', ?)
		ON CONFLICT(forge_id, repo, branch) DO UPDATE SET head_sha = excluded.head_sha, pushed_at = excluded.pushed_at`,
		pr.ForgeID, pr.Repo, oldAt); err != nil {
		t.Fatal(err)
	}
	var hid int64
	if err := be.s.db.W.QueryRow(`INSERT INTO ci_heads(forge_id, repo, sha, state, seen_at, checked_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(forge_id, repo, sha) DO UPDATE SET state = excluded.state, checked_at = excluded.checked_at
		RETURNING id`,
		pr.ForgeID, pr.Repo, pr.HeadSHA, CIFailed, oldAt, oldAt).Scan(&hid); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`INSERT INTO ci_checks(head_id, name, state, description, updated_at) VALUES (?, 'ci / lint (push)', 'failed', ?, ?)
		ON CONFLICT(head_id, name) DO UPDATE SET state = excluded.state, description = excluded.description, updated_at = excluded.updated_at`,
		hid, candFailDescPrefix+"wp-queue/main/910-abc", oldAt); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET ci_state = ?, updated_at = ? WHERE id = ?`, CIFailed, oldAt, pr.ID); err != nil {
		t.Fatal(err)
	}
	headsRaw, _ := json.Marshal([]stackHead{{PRID: pr.ID, SHA: pr.HeadSHA}})
	if _, err := be.s.db.W.Exec(`INSERT INTO queue_stacks(forge_id, repo, base_ref, base_sha, heads, branch, state, pr_id, created_at, ended_at)
		VALUES (?, ?, ?, 'old-base', ?, 'wp-queue/main/7-abc', ?, ?, ?, ?)`,
		pr.ForgeID, pr.Repo, pr.BaseRef, string(headsRaw), stackFailed, pr.ID, oldAt, oldAt); err != nil {
		t.Fatal(err)
	}
	// Wrap forge with ForgeUpToDate so UpdateBranch (plumbing base merge) succeeds.
	utd := &wp2999UpToDateForge{ForgeClient: be.s.Forges}
	be.s.Forges = utd
	outcome, detail := be.s.recoverObsoleteCandidatePR(be.ctx, fleetrecovery.PlanAction{TargetID: pr.ID})
	if outcome != "merged_base" || utd.updated != 1 {
		t.Fatalf("recoverObsoleteCandidatePR happy path = (%q, %q, updated=%d), want merged_base/updated=1", outcome, detail, utd.updated)
	}
}

// ============================================================================
// AUDIT #7213 TDD REGRESSION SUITE (RED-BEFORE-GREEN)
// ============================================================================

func TestWP2999_Audit7213_GatewayAuditNotReroutedByLayer2(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	be.setClock(now)
	be.runnerOnline()

	oldAt := now.Add(-15 * time.Minute).UnixMilli()
	modelsRaw, _ := json.Marshal([]AgentModel{{CLI: GatewayCLI, Model: gatewayAuditModel}})
	jres, err := be.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, source, cli, state, input, timeout, created_at)
		VALUES (?, ?, 'audit', ?, 'queued', '{}', 600, ?)`, be.admin.User.ID, JobAudit, GatewayCLI, oldAt)
	if err != nil {
		t.Fatal(err)
	}
	jobID, _ := jres.LastInsertId()
	if _, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, prompt, author_model, models, slot, status, job_id, owner_id, created_at)
		VALUES (?, ?, ?, 'commit', 'head1', 'base1', 'Review', 'claude-sonnet-5-5', ?, 0, 'queued', ?, ?, ?)`,
		be.p.ID, be.f.ID, be.repo.Repo, string(modelsRaw), jobID, be.admin.User.ID, oldAt); err != nil {
		t.Fatal(err)
	}

	// Healthy gateway audit queued >10m under ordinary backlog MUST NOT be cancelled/rerouted (7213.1).
	if rep := be.s.RunFleetRecoveryOnce(be.ctx); rep.Planned != 0 || rep.Executed != 0 {
		t.Fatalf("Layer 2 rerouted healthy gateway audit: rep=%+v", rep)
	}
	var st string
	if err := be.s.db.R.QueryRow(`SELECT state FROM runner_jobs WHERE id = ?`, jobID).Scan(&st); err != nil {
		t.Fatal(err)
	}
	if st != "queued" {
		t.Fatalf("gateway job state = %q, want untouched queued", st)
	}
}

func TestWP2999_Audit7213_OldMergedPROnReusedBranchDoesNotCloseNewFollowup(t *testing.T) {
	e := newEnv(t)
	e.s.Forges = &prForge{}
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	e.setClock(now)

	proj := e.project(e.admin, "WP", "kanban")
	seedOnlineRunnerWithCLIs(t, e, e.admin, "box1", "antigravity")
	f := e.forge("forgejo", "https://git.example.com", true)
	attachWP2999Repo(t, e, proj.ID, f.ID, "org/repo")

	// Insert an OLD merged PR on branch wp/reused at t-3h with old SHA.
	oldPRAt := now.Add(-3 * time.Hour).UnixMilli()
	if _, err := e.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, state, head_ref, base_ref, head_sha, url, created_at, updated_at)
		VALUES (?, 'org/repo', 100, 'Old PR', 'merged', 'wp/reused', 'main', 'sha-old-111', 'https://git.example.com/org/repo/pulls/100', ?, ?)`,
		f.ID, oldPRAt, oldPRAt); err != nil {
		t.Fatal(err)
	}

	// Now defer a NEW commit on reused branch wp/reused at t-1h with sha-new-222.
	iss := e.issue(e.admin, IssueInput{Project: proj.Key, Title: "Resume review and ship: wp/reused"})
	deferAt := now.Add(-1 * time.Hour).UnixMilli()
	resetAt := now.Add(-10 * time.Minute).UnixMilli()
	if _, err := e.s.db.W.Exec(`INSERT INTO review_quota_events(project_id, retro_issue_id, user_id, repo, branch, head_sha, strategy, trigger_source, reset_at, created_at)
		VALUES (?, ?, ?, 'org/repo', 'wp/reused', 'sha-new-222', ?, 'pre_pr', ?, ?)`,
		proj.ID, iss.ID, e.admin.User.ID, QuotaStrategySkipped, resetAt, deferAt); err != nil {
		t.Fatal(err)
	}

	// Layer 1 MUST dispatch a continuation job, NOT close the follow-up as Done against the old merged PR (7213.2).
	if n := e.s.resumeDueQuotaFollowups(e.ctx); n != 1 {
		t.Fatalf("resumeDueQuotaFollowups = %d, want 1 dispatched", n)
	}
	got, err := e.s.GetIssue(e.ctx, e.admin, iss.Key)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Category == CatDone {
		t.Fatalf("new follow-up on reused branch was wrongly closed as Done by old merged PR")
	}
	var jobCnt int
	_ = e.s.db.R.QueryRow(`SELECT count(*) FROM runner_jobs WHERE source = 'quota_followup_resume' AND source_id = ?`, iss.ID).Scan(&jobCnt)
	if jobCnt != 1 {
		t.Fatalf("expected 1 dispatched continuation job, got %d", jobCnt)
	}
}

func TestWP2999_Audit7213_UnreviewedAndNoArmDraftsNotAutoArmed(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	be.setClock(now)

	pr := be.open()
	oldAt := now.Add(-45 * time.Minute).UnixMilli()
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET state = 'draft', wip_auto = 1, armed_at = NULL, arm_declined = 0, ci_state = ?, updated_at = ? WHERE id = ?`,
		CIPassed, oldAt, pr.ID); err != nil {
		t.Fatal(err)
	}

	// 1. Draft with CIPassed but ZERO completed audits on head_sha MUST NOT be auto-armed (7213.3).
	if rep := be.s.RunFleetRecoveryOnce(be.ctx); rep.Executed != 0 {
		t.Fatalf("Layer 2 auto-armed an unreviewed draft with no completed audit: rep=%+v", rep)
	}
	if cur, _ := be.s.prByID(be.ctx, be.s.db.R, pr.ID); cur.ArmedAt != nil {
		t.Fatalf("unreviewed draft was armed")
	}

	// 2. Add completed clean audit on head_sha, but mark arm_declined = 1 (e.g. --no-arm) -> MUST NOT be auto-armed.
	modelsRaw, _ := json.Marshal([]AgentModel{{CLI: "claude", Model: "sonnet"}})
	if _, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, pr_id, forge_id, repo, target, ref, base, models, slot, status, owner_id, created_at)
		VALUES (?, ?, ?, ?, 'pr', ?, 'base1', ?, 0, 'done', ?, ?)`,
		be.p.ID, pr.ID, pr.ForgeID, pr.Repo, pr.HeadSHA, string(modelsRaw), be.admin.User.ID, oldAt); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET arm_declined = 1 WHERE id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	if rep := be.s.RunFleetRecoveryOnce(be.ctx); rep.Executed != 0 {
		t.Fatalf("Layer 2 auto-armed a --no-arm (arm_declined=1) draft: rep=%+v", rep)
	}
}

func TestWP2999_Audit7213_NoArmPersistedOnExistingPRAndHeldReview(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	be.setClock(now)

	// Enable AutoMerge on the repo.
	if _, err := be.s.db.W.Exec(`UPDATE project_repos SET auto_merge = 1 WHERE id = ?`, be.repo.ID); err != nil {
		t.Fatal(err)
	}

	// 1. Existing unarmed WipAuto draft PR with clean CI + completed audit:
	//    calling OpenPullRequest with NoArm: true MUST persist arm_declined = 1
	//    so Layer 2 Detector C never auto-arms it (Audit 7213.3).
	pr := be.open()
	oldAt := now.Add(-45 * time.Minute).UnixMilli()
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET state = 'draft', wip_auto = 1, armed_at = NULL, arm_declined = 0, ci_state = ?, updated_at = ? WHERE id = ?`,
		CIPassed, oldAt, pr.ID); err != nil {
		t.Fatal(err)
	}
	modelsRaw, _ := json.Marshal([]AgentModel{{CLI: "claude", Model: "sonnet"}})
	if _, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, pr_id, forge_id, repo, target, ref, base, models, slot, status, owner_id, created_at)
		VALUES (?, ?, ?, ?, 'pr', ?, 'main', ?, 0, 'done', ?, ?)`,
		be.p.ID, pr.ID, pr.ForgeID, pr.Repo, pr.HeadSHA, string(modelsRaw), be.admin.User.ID, oldAt); err != nil {
		t.Fatal(err)
	}

	openRes, err := be.s.OpenPullRequest(be.ctx, be.admin, OpenPRInput{
		Project: be.p.Key, Repo: be.repo.Repo, Head: pr.HeadRef, Base: "main",
		HeadSHA: pr.HeadSHA, Title: pr.Title, Review: ShipSkip, Reason: "already audited", NoArm: true,
	})
	if err != nil {
		t.Fatalf("OpenPullRequest(existing, NoArm:true): %v", err)
	}
	var declined int
	if err := be.s.db.R.QueryRow(`SELECT coalesce(arm_declined, 0) FROM pull_requests WHERE id = ?`, pr.ID).Scan(&declined); err != nil {
		t.Fatal(err)
	}
	if declined != 1 {
		t.Fatalf("OpenPullRequest(existing, NoArm:true) left arm_declined=%d, want 1", declined)
	}
	if rep := be.s.RunFleetRecoveryOnce(be.ctx); rep.Executed != 0 {
		t.Fatalf("Layer 2 auto-armed existing draft after OpenPullRequest(NoArm:true): rep=%+v", rep)
	}

	// 2. Held pre-PR review round with bp.NoArm=true MUST NOT arm via shipArm,
	//    and carryDeferredBeforePR MUST preserve NoArm across deferrals.
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET state = 'open', armed_at = NULL, arm_declined = 1 WHERE id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	openRes.Pull.State = "open"
	sh := &shipRun{
		r:        &roundRow{id: 1, projectID: be.p.ID},
		bp:       &beforePR{Project: be.p.Key, Repo: be.repo.Repo, Branch: pr.HeadRef, Base: "main", NoArm: true},
		in:       shipRoundIn{},
		reviewed: true,
		actor:    be.admin,
		res:      openRes,
	}
	be.s.shipArm(be.ctx, sh)
	after2, err := be.s.prByID(be.ctx, be.s.db.R, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after2.ArmedAt != nil {
		t.Fatalf("shipArm armed PR #%d despite bp.NoArm=true", pr.ID)
	}

	// 3. carryDeferredBeforePR preserves NoArm from a deferred skipped round.
	issCarry := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Carry NoArm"})
	prevBP, _ := json.Marshal(beforePR{
		Project: be.p.Key, Repo: be.repo.Repo, Branch: "wp/carry-no-arm", Base: "main",
		NoArm: true, QuotaDeferred: true,
	})
	if _, err := be.s.db.W.Exec(`INSERT INTO work_log(user_id, project_id, issue_id, kind, state, before_pr, created_at, updated_at)
		VALUES (?, ?, ?, 'review', ?, ?, ?, ?)`,
		be.admin.User.ID, be.p.ID, issCarry.ID, RoundSkipped, string(prevBP), oldAt, oldAt); err != nil {
		t.Fatal(err)
	}
	carried := beforePR{Project: be.p.Key, Repo: be.repo.Repo, Branch: "wp/carry-no-arm", Base: "main"}
	be.s.carryDeferredBeforePR(be.ctx, &carried, false, issCarry.ID)
	if !carried.NoArm {
		t.Fatalf("carryDeferredBeforePR dropped NoArm=true")
	}

	// 4. nextRoundBeforePR carries prev.NoArm into round N+1 when follow-up omits --no-arm.
	r2 := nextRoundBeforePR(
		beforePR{Project: be.p.Key, Repo: be.repo.Repo, Branch: "wp/carry-no-arm", Base: "main"},
		&beforePR{Project: be.p.Key, Repo: be.repo.Repo, Branch: "wp/carry-no-arm", Base: "main", NoArm: true},
		false, "", "",
	)
	if !r2.NoArm {
		t.Fatalf("nextRoundBeforePR dropped prev.NoArm=true")
	}

	// 5. refreshBeforePR merges fresh.NoArm onto an existing held round.
	baseBP, _ := json.Marshal(beforePR{Project: be.p.Key, Repo: be.repo.Repo, Branch: "wp/refresh-no-arm", Base: "main"})
	rres, err := be.s.db.W.Exec(`INSERT INTO work_log(user_id, project_id, issue_id, kind, state, before_pr, created_at, updated_at)
		VALUES (?, ?, ?, 'review', ?, ?, ?, ?)`,
		be.admin.User.ID, be.p.ID, issCarry.ID, RoundRunning, string(baseBP), oldAt, oldAt)
	if err != nil {
		t.Fatal(err)
	}
	roundID, _ := rres.LastInsertId()
	be.s.refreshBeforePR(be.ctx, be.admin, roundID, beforePR{Branch: "wp/refresh-no-arm", NoArm: true}, nil, nil)
	if refreshed := roundBeforePR(be.ctx, be.s.db.R, roundID); refreshed == nil || !refreshed.NoArm {
		t.Fatalf("refreshBeforePR dropped fresh.NoArm=true: got %+v", refreshed)
	}
}

func TestWP2999_Audit7213_AntigravityJobAuditIsConfinedAndFeatureGated(t *testing.T) {
	e := newEnv(t)
	e.s.Forges = &prForge{}
	yes := true
	// Register an older runner with FeatureAudit + FeatureConfine but WITHOUT FeatureConfineAntigravity.
	oldRunner, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name: "old-box", Hostname: "old-box", OS: "linux", Arch: "amd64", MaxJobs: 2,
		Features: []string{FeatureConfine, FeatureAudit},
		CLIs:     []RunnerCLI{{Name: assessorCLI, Version: "1.0", SignedIn: &yes}},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.runnerSeen(oldRunner, true)

	raw, _ := json.Marshal(AgentJob{
		CLI: assessorCLI, Model: assessorModel, Repo: "https://git.example.com/me/app.git",
		Prompt: "audit PR diff", ReadOnly: true, Permission: AgentRead,
	})
	// With ONLY an older runner lacking FeatureConfineAntigravity, enqueue must refuse (7213.4).
	if _, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{
		OwnerID: e.admin.User.ID, Kind: JobAudit, Source: "audit", Input: raw, Timeout: 300,
	}); err == nil {
		t.Fatalf("EnqueueRunnerJob(JobAudit, antigravity) with only old runner succeeded, want error (7213.4)")
	}
	// Register a runner advertising FeatureConfineAntigravity; now enqueue succeeds with Confine=true,
	// oldRunner still cannot claim it, and newRunner claims it.
	newRunner, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name: "new-box", Hostname: "new-box", OS: "linux", Arch: "amd64", MaxJobs: 2,
		Features: []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit},
		CLIs:     []RunnerCLI{{Name: assessorCLI, Version: "1.0", SignedIn: &yes}},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.runnerSeen(newRunner, true)

	job, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{
		OwnerID: e.admin.User.ID, Kind: JobAudit, Source: "audit", Input: raw, Timeout: 300,
	})
	if err != nil {
		t.Fatalf("EnqueueRunnerJob(JobAudit, antigravity): %v", err)
	}
	var storedRaw string
	if err := e.s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE id = ?`, job.ID).Scan(&storedRaw); err != nil {
		t.Fatal(err)
	}
	var stored AgentJob
	if err := json.Unmarshal([]byte(storedRaw), &stored); err != nil {
		t.Fatal(err)
	}
	if !stored.Confine {
		t.Fatalf("Antigravity JobAudit stored Confine=false, want true (7213.4)")
	}
	// Old runner lacking FeatureConfineAntigravity MUST NOT claim confined Antigravity JobAudit.
	zero := 0.0
	w, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: oldRunner.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if w.Job != nil {
		t.Fatalf("runner without FeatureConfineAntigravity claimed confined Antigravity JobAudit #%d", w.Job.ID)
	}
	wNew, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: newRunner.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if wNew.Job == nil || wNew.Job.ID != job.ID {
		t.Fatalf("runner with FeatureConfineAntigravity claimed %+v, want job #%d", wNew.Job, job.ID)
	}
}

func TestWP2999_Audit7213_DoneWithoutShipExtendedHoldAndResolvedAt(t *testing.T) {
	e := newEnv(t)
	e.s.Forges = &prForge{}
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	e.setClock(now)

	proj := e.project(e.admin, "WP", "kanban")
	seedOnlineRunnerWithCLIs(t, e, e.admin, "box1", "antigravity")
	f := e.forge("forgejo", "https://git.example.com", true)
	attachWP2999Repo(t, e, proj.ID, f.ID, "org/repo")

	// 1. Extended hold_until in the future with past e.reset_at -> Layer 2 MUST wait (7213.8).
	issHeld := e.issue(e.admin, IssueInput{Project: proj.Key, Title: "Resume review and ship: wp/extended-hold"})
	pastReset := now.Add(-1 * time.Hour).UnixMilli()
	futureHold := now.Add(2 * time.Hour).UnixMilli()
	if _, err := e.s.db.W.Exec(`UPDATE issues SET hold_at = ?, hold_until = ? WHERE id = ?`, pastReset, futureHold, issHeld.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.Exec(`INSERT INTO review_quota_events(project_id, retro_issue_id, user_id, repo, branch, head_sha, strategy, trigger_source, reset_at, created_at)
		VALUES (?, ?, ?, 'org/repo', 'wp/extended-hold', 'sha1', ?, 'pre_pr', ?, ?)`,
		proj.ID, issHeld.ID, e.admin.User.ID, QuotaStrategySkipped, pastReset, pastReset); err != nil {
		t.Fatal(err)
	}
	if rep := e.s.RunFleetRecoveryOnce(e.ctx); rep.Planned != 0 {
		t.Fatalf("Layer 2 dispatched deferred task despite future hold_until: %+v", rep)
	}

	// 2. Continuation job finished 'done' without shipping PR -> Layer 2 MUST detect & retry (7213.7).
	issDoneNoPR := e.issue(e.admin, IssueInput{Project: proj.Key, Title: "Resume review and ship: wp/done-no-pr"})
	if _, err := e.s.db.W.Exec(`INSERT INTO review_quota_events(project_id, retro_issue_id, user_id, repo, branch, head_sha, strategy, trigger_source, reset_at, created_at)
		VALUES (?, ?, ?, 'org/repo', 'wp/done-no-pr', 'sha2', ?, 'pre_pr', ?, ?)`,
		proj.ID, issDoneNoPR.ID, e.admin.User.ID, QuotaStrategySkipped, pastReset, pastReset); err != nil {
		t.Fatal(err)
	}
	if n := e.s.resumeDueQuotaFollowups(e.ctx); n != 1 {
		t.Fatalf("Layer 1 resumeDueQuotaFollowups = %d, want 1", n)
	}
	doneAt := now.Add(-5 * time.Minute).UnixMilli()
	if _, err := e.s.db.W.Exec(`UPDATE runner_jobs SET state = 'done', finished_at = ? WHERE source = 'quota_followup_resume' AND source_id = ?`, doneAt, issDoneNoPR.ID); err != nil {
		t.Fatal(err)
	}
	if rep := e.s.RunFleetRecoveryOnce(e.ctx); rep.Executed != 1 {
		t.Fatalf("Layer 2 failed to recover continuation that finished 'done' without shipping: %+v", rep)
	}

	// 3. Reconciling a follow-up on PR open MUST go through setStatus and set resolved_at (7213.22).
	issReconcile := e.issue(e.admin, IssueInput{Project: proj.Key, Title: "Resume review and ship: wp/reconcile-resolved"})
	if _, err := e.s.db.W.Exec(`INSERT INTO review_quota_events(project_id, retro_issue_id, user_id, repo, branch, head_sha, strategy, trigger_source, reset_at, created_at)
		VALUES (?, ?, ?, 'org/repo', 'wp/reconcile-resolved', 'sha3', ?, 'pre_pr', ?, ?)`,
		proj.ID, issReconcile.ID, e.admin.User.ID, QuotaStrategySkipped, pastReset, pastReset); err != nil {
		t.Fatal(err)
	}
	pres, err := e.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, state, head_ref, base_ref, head_sha, url, created_at, updated_at)
		VALUES (?, 'org/repo', 501, 'Shipped', 'open', 'wp/reconcile-resolved', 'main', 'sha3', 'https://git.example.com/org/repo/pulls/501', ?, ?)`,
		f.ID, now.UnixMilli(), now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	prID, _ := pres.LastInsertId()
	if n := e.s.reconcileQuotaFollowupsOnPR(e.ctx, prID); n != 1 {
		t.Fatalf("reconcileQuotaFollowupsOnPR = %d, want 1", n)
	}
	var resolvedAt *int64
	if err := e.s.db.R.QueryRow(`SELECT resolved_at FROM issues WHERE id = ?`, issReconcile.ID).Scan(&resolvedAt); err != nil {
		t.Fatal(err)
	}
	if resolvedAt == nil || *resolvedAt == 0 {
		t.Fatalf("reconciled Done follow-up has NULL resolved_at (7213.22)")
	}
}

func TestWP2999_Audit7213_ProjectQuotaLimitsOverrideRecheckAndReset(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	be.setClock(now)
	be.runnerOnline()

	// 1. Project-level Claude weekly ceiling below current usage (owner default higher) ->
	// Layer 2 MUST NOT dispatch a stranded deferred task on Claude for this project (7213.9).
	weekReset := now.Add(3 * 24 * time.Hour).UnixMilli()
	if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine)
		VALUES (?, ?, ?, 'seven_day', 50, ?, 'box')`, be.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, weekReset); err != nil {
		t.Fatal(err)
	}
	// Stricter project ceiling: week_max = 40 (current usage 50% exceeds it).
	if _, err := be.s.db.W.Exec(`DELETE FROM autopilot_settings WHERE user_id = ? AND project_id = ?`, be.admin.User.ID, be.p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`INSERT INTO autopilot_settings(user_id, project_id, enabled, limits, updated_at)
		VALUES (?, ?, 0, '{"week_max":40}', ?)`, be.admin.User.ID, be.p.ID, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	// Remove Antigravity from runner so ONLY Claude is online -> project ceiling must block dispatch.
	if _, err := be.s.db.W.Exec(`UPDATE runners SET clis = '[{"name":"claude","version":"2.1","signed_in":true}]'`); err != nil {
		t.Fatal(err)
	}
	iss := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Resume review and ship: wp/proj-limit"})
	pastReset := now.Add(-1 * time.Hour).UnixMilli()
	if _, err := be.s.db.W.Exec(`INSERT INTO review_quota_events(project_id, retro_issue_id, user_id, repo, branch, head_sha, strategy, trigger_source, reset_at, created_at)
		VALUES (?, ?, ?, ?, 'wp/proj-limit', 'sha1', ?, 'pre_pr', ?, ?)`,
		be.p.ID, iss.ID, be.admin.User.ID, be.repo.Repo, QuotaStrategySkipped, pastReset, pastReset); err != nil {
		t.Fatal(err)
	}
	if rep := be.s.RunFleetRecoveryOnce(be.ctx); rep.Executed != 0 {
		t.Fatalf("Layer 2 bypassed project-level quota_week_max and dispatched on Claude: %+v", rep)
	}

	// 2. Layer 2 override MUST recheck poolAvailabilityAt (e.g. b.limits backoff) instead of blindly returning override (7213.15).
	be.runnerOnline()
	pr := be.open()
	be.arm(pr.Number)
	be.start(pr)
	b := be.babysit()
	b.limits = map[string]cliLimit{
		QuotaPoolAntigravityGemini: {Until: now.Add(30 * time.Minute).UnixMilli()},
	}
	be.s.fleetRecoveryOverrides.Store(pr.ID, fleetRecoveryPoolOverride{
		cli:     assessorCLI,
		model:   assessorModel,
		expires: now.Add(15 * time.Minute),
	})
	fb := be.s.resolveRoundFallbackInfo(be.ctx, b, pr, rungBase)
	if fb.cli == assessorCLI && fb.model == assessorModel {
		t.Fatalf("resolveRoundFallbackInfo blindly returned rate-limited override target %s/%s (7213.15)", fb.cli, fb.model)
	}

	// 3. Claude auditSpent MUST honor early quota reset in poolAvailabilityAt (7213.19).
	if _, err := be.s.db.W.Exec(`DELETE FROM quota_samples`); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(`DELETE FROM autopilot_settings`); err != nil {
		t.Fatal(err)
	}
	resetAt := now.Add(2 * time.Hour)
	be.s.auditSpent.noteUntil(now.Add(-20*time.Minute), resetAt, be.admin.User.ID, claudeCLI, "sonnet")
	// Quota sample at 100% before spent, then a sustained drop (5% -> 6% -> 7%) with same resets_at after spent (early reset).
	if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine)
		VALUES (?, ?, ?, 'five_hour', 100, ?, 'box'),
		       (?, ?, ?, 'five_hour', 5, ?, 'box'),
		       (?, ?, ?, 'five_hour', 6, ?, 'box'),
		       (?, ?, ?, 'five_hour', 7, ?, 'box')`,
		be.admin.User.ID, now.Add(-30*time.Minute).UnixMilli(), QuotaPoolClaude, resetAt.UnixMilli(),
		be.admin.User.ID, now.Add(-15*time.Minute).UnixMilli(), QuotaPoolClaude, resetAt.UnixMilli(),
		be.admin.User.ID, now.Add(-8*time.Minute).UnixMilli(), QuotaPoolClaude, resetAt.UnixMilli(),
		be.admin.User.ID, now.Add(-1*time.Minute).UnixMilli(), QuotaPoolClaude, resetAt.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	avail := be.s.poolAvailabilityAt(be.ctx, be.s.db.R, be.admin.User.ID, 0, QuotaPoolClaude, claudeCLI, "sonnet", nil, nil, true, now)
	if !avail.Usable() {
		t.Fatalf("poolAvailabilityAt kept Claude spent after early quota reset: %+v (7213.19)", avail)
	}
}

func TestWP2999_Audit7213_GlobalGatewayBackpressureNotTrippedByNoBar(t *testing.T) {
	e := newEnv(t)
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	e.setClock(now)

	// A single high-bar no_model_at_bar refusal MUST NOT engage global gwHealth backpressure
	// blocking unrelated low-bar gateway audits (7213.11).
	e.s.gwHealth.noteCreateRefused(now, gatewayNoModelAtBar, "nothing at bar", 0)
	e.s.gwHealth.mu.Lock()
	bpUntil := e.s.gwHealth.backpressureUntil
	e.s.gwHealth.mu.Unlock()
	if bpUntil.After(now) {
		t.Fatalf("gwHealth global backpressure tripped until %v by single no_model_at_bar refusal (7213.11)", bpUntil)
	}
}

func TestWP2999_Audit7213_LedgerResetOnResolvedStallAndDraftStarvationAndPersonalReason(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	be.setClock(now)

	// 1. isPersonalReason covers arm_declined != 0 on unarmed WipAuto draft (7213.23).
	wipDeclined := &PullRequest{WipAuto: true, ArmedAt: nil, armDeclined: 1}
	if !isPersonalReason(wipDeclined, reasonDraft) {
		t.Fatalf("isPersonalReason(unarmed arm_declined WipAuto draft, reasonDraft) = false, want true")
	}
	wipNormal := &PullRequest{WipAuto: true, ArmedAt: nil, armDeclined: 0}
	if isPersonalReason(wipNormal, reasonDraft) {
		t.Fatalf("isPersonalReason(normal WipAuto draft, reasonDraft) = true, want false")
	}

	// 2. Live PauseGuard rests cleanly when OpenLLMs is unavailable even if Antigravity is online (7213.25).
	be.runnerOnline()
	seedGuardHold(t, be.s, be.admin.User.ID, now, now.Add(15*time.Minute), "burst spend")
	pr := be.open()
	be.arm(pr.Number)
	be.start(pr)
	b := be.babysit()
	fb := be.s.resolveRoundFallbackInfo(be.ctx, b, pr, rungBase)
	if fb.cli != claudeCLI || fb.fellBack {
		t.Fatalf("live PauseGuard without OpenLLMs fell back to %+v, want planned claudeCLI resting (7213.25)", fb)
	}
	_, _ = be.s.db.W.Exec(`DELETE FROM quota_guard_state`)

	// 3. Stale resolved ledger rows are pruned after recovery so later separate stalls recover (7213.10).
	oldAttempt := now.Add(-3 * time.Hour).UnixMilli()
	if _, err := be.s.db.W.Exec(`INSERT INTO fleet_recovery_actions(kind, target_type, target_id, fingerprint, attempts, last_attempt_at, next_attempt_at, escalated_at, last_outcome)
		VALUES (?, ?, 9999, 'sha:old:blocked:claude:alt:antigravity:gemini', 2, ?, ?, ?, 'escalated')`,
		fleetrecovery.KindRestingBabysit, fleetrecovery.TargetBabysit, oldAttempt, oldAttempt, oldAttempt); err != nil {
		t.Fatal(err)
	}
	_ = be.s.RunFleetRecoveryOnce(be.ctx)
	var rem int
	_ = be.s.db.R.QueryRow(`SELECT count(*) FROM fleet_recovery_actions WHERE target_id = 9999`).Scan(&rem)
	if rem != 0 {
		t.Fatalf("resolved stale fleet_recovery_actions row was not pruned, count=%d (7213.10)", rem)
	}

	// 4. 50 old babysat wip_auto drafts MUST NOT starve a newer stalled draft from Detector C (7213.21).
	oldAt := now.Add(-3 * time.Hour).UnixMilli()
	for i := range 55 {
		res, err := be.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, state, head_ref, base_ref, head_sha, url, wip_auto, ci_state, created_at, updated_at)
			VALUES (?, ?, ?, 'Old draft', 'draft', ?, 'main', 'shaold', ?, 1, 'passed', ?, ?)`,
			be.f.ID, be.repo.Repo, 200+i, "b-"+itoa64(int64(i)), "https://git.example.com/me/app/pulls/"+itoa64(int64(200+i)), oldAt, oldAt+int64(i))
		if err != nil {
			t.Fatal(err)
		}
		pid, _ := res.LastInsertId()
		if _, err := be.s.db.W.Exec(`INSERT INTO babysits(pr_id, owner_id, state, created_at, updated_at) VALUES (?, ?, 'watching', ?, ?)`,
			pid, be.admin.User.ID, oldAt, oldAt); err != nil {
			t.Fatal(err)
		}
	}
	newerAt := now.Add(-30 * time.Minute).UnixMilli()
	nres, err := be.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, state, head_ref, base_ref, head_sha, url, wip_auto, ci_state, created_at, updated_at)
		VALUES (?, ?, 999, 'Newer stalled draft', 'draft', 'b-stalled', 'main', 'shanew', 'https://git.example.com/me/app/pulls/999', 1, ?, ?, ?)`,
		be.f.ID, be.repo.Repo, CIFailed, newerAt, newerAt)
	if err != nil {
		t.Fatal(err)
	}
	stalledPRID, _ := nres.LastInsertId()
	rep := be.s.RunFleetRecoveryOnce(be.ctx)
	var bsNew int
	_ = be.s.db.R.QueryRow(`SELECT count(*) FROM babysits WHERE pr_id = ? AND ended_at IS NULL`, stalledPRID).Scan(&bsNew)
	if bsNew != 1 {
		t.Fatalf("newer stalled draft #%d was starved behind 55 old drafts (rep=%+v) (7213.21)", stalledPRID, rep)
	}
}

func TestWP2999_Audit7213_ConcurrentDeferredResumeDedupe(t *testing.T) {
	e := newEnv(t)
	e.s.Forges = &prForge{}
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	e.setClock(now)

	proj := e.project(e.admin, "WP", "kanban")
	seedOnlineRunnerWithCLIs(t, e, e.admin, "box1", "antigravity")
	f := e.forge("forgejo", "https://git.example.com", true)
	attachWP2999Repo(t, e, proj.ID, f.ID, "org/repo")

	iss := e.issue(e.admin, IssueInput{Project: proj.Key, Title: "Resume review and ship: wp/race"})
	pastReset := now.Add(-1 * time.Hour).UnixMilli()
	if _, err := e.s.db.W.Exec(`INSERT INTO review_quota_events(project_id, retro_issue_id, user_id, repo, branch, head_sha, strategy, trigger_source, reset_at, created_at)
		VALUES (?, ?, ?, 'org/repo', 'wp/race', 'sharace', ?, 'pre_pr', ?, ?)`,
		proj.ID, iss.ID, e.admin.User.ID, QuotaStrategySkipped, pastReset, pastReset); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = e.s.resumeDueQuotaFollowups(e.ctx)
	}()
	go func() {
		defer wg.Done()
		_ = e.s.RunFleetRecoveryOnce(e.ctx)
	}()
	wg.Wait()

	var jobs int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM runner_jobs WHERE source IN ('quota_followup_resume', 'fleet_recovery') AND source_id = ?`, iss.ID).Scan(&jobs); err != nil {
		t.Fatal(err)
	}
	if jobs != 1 {
		t.Fatalf("concurrent Layer 1 + Layer 2 enqueued %d jobs for follow-up #%d, want exactly 1 (7213.20)", jobs, iss.ID)
	}
}

func TestWP2999_Audit7269_DeferredResumeTargetsOriginalTaskAndEnforcesAuditAndSetStatus(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	be.setClock(now)
	be.runnerOnline()

	orig := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Original feature task"})
	followup := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Resume review and ship: wp/orig-task"})
	pastReset := now.Add(-1 * time.Hour).UnixMilli()
	if _, err := be.s.db.W.Exec(`INSERT INTO review_quota_events(project_id, issue_id, retro_issue_id, user_id, repo, branch, head_sha, strategy, trigger_source, reset_at, created_at)
		VALUES (?, ?, ?, ?, ?, 'wp/orig-task', 'shaorig123', ?, 'pre_pr', ?, ?)`,
		be.p.ID, orig.ID, followup.ID, be.admin.User.ID, be.repo.Repo, QuotaStrategySkipped, pastReset, pastReset); err != nil {
		t.Fatal(err)
	}

	if n := be.s.resumeDueQuotaFollowups(be.ctx); n != 1 {
		t.Fatalf("resumeDueQuotaFollowups = %d, want 1", n)
	}

	// 1. Continuation job MUST instruct shipping original task key (orig.Key), NOT throwaway followup.Key (7269.1).
	var rawIn string
	var timeout int
	if err := be.s.db.R.QueryRow(`SELECT input, timeout FROM runner_jobs WHERE source = 'quota_followup_resume' AND source_id = ?`, followup.ID).Scan(&rawIn, &timeout); err != nil {
		t.Fatal(err)
	}
	var jobIn AgentJob
	if err := json.Unmarshal([]byte(rawIn), &jobIn); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(jobIn.Prompt, "wp ship "+orig.Key) {
		t.Fatalf("continuation prompt must target original task %q, got: %s (7269.1)", orig.Key, jobIn.Prompt)
	}
	if strings.Contains(jobIn.Prompt, "wp ship "+followup.Key) {
		t.Fatalf("continuation prompt targeted throwaway follow-up key %q instead of %q: %s (7269.1)", followup.Key, orig.Key, jobIn.Prompt)
	}
	if timeout < 5400 {
		t.Fatalf("headless deferred resume job timeout = %d, want >= 5400 (7269.1)", timeout)
	}

	// 2. Status transition to In Progress MUST go through setStatus and emit EvIssueStatus (7269.6).
	var statusEv int
	if err := be.s.db.R.QueryRow(`SELECT count(*) FROM events WHERE issue_id = ? AND kind = ?`, followup.ID, EvIssueStatus).Scan(&statusEv); err != nil {
		t.Fatal(err)
	}
	if statusEv == 0 {
		t.Fatalf("resumeDueQuotaFollowups did not emit EvIssueStatus via setStatus (7269.6)")
	}

	// 3. Headless RunnerJob actor (RunnerJob != 0, Session == 0) MUST NOT bypass pre-PR audit
	//    on a quota-deferred branch head, even after pushing a new commit (HeadSHA != deferSHA) (7269.1, 7287.2).
	headlessActor := &Actor{User: be.admin.User, Agent: "claude", RunnerJob: 99}
	if _, err := be.s.OpenPullRequest(be.ctx, headlessActor, OpenPRInput{
		Project: be.p.Key, Repo: be.repo.Repo, Head: "wp/orig-task", Base: "main",
		HeadSHA: "shaorig123", Title: "Original feature", Issue: orig.Key,
	}); err == nil || !strings.Contains(err.Error(), "post-reset adversarial audit") {
		t.Fatalf("OpenPullRequest(shaorig123) = %v, want post-reset adversarial audit refusal (7269.1, 7287.2)", err)
	}
	if _, err := be.s.OpenPullRequest(be.ctx, headlessActor, OpenPRInput{
		Project: be.p.Key, Repo: be.repo.Repo, Head: "wp/orig-task", Base: "main",
		HeadSHA: "shanewcommit456", Title: "Original feature", Issue: orig.Key,
	}); err == nil || !strings.Contains(err.Error(), "post-reset adversarial audit") {
		t.Fatalf("OpenPullRequest(shanewcommit456) = %v, want post-reset adversarial audit refusal (7269.1, 7287.2)", err)
	}

	// 4. Empty-diff (commit_count = 0) audit and audits with open critical/high findings MUST NOT
	//    satisfy the gate, while a clean completed post-reset branch audit allows opening (7269.1, 7287.2, 7287.3).
	modelsRaw, _ := json.Marshal([]AgentModel{{CLI: assessorCLI, Model: assessorModel}})
	if _, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, base, models, slot, status, commit_count, owner_id, created_at)
		VALUES (?, ?, ?, 'branch', 'wp/orig-task', 'shanewcommit456', 'main', ?, 0, 'done', 0, ?, ?)`,
		be.p.ID, be.f.ID, be.repo.Repo, string(modelsRaw), be.admin.User.ID, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.OpenPullRequest(be.ctx, headlessActor, OpenPRInput{
		Project: be.p.Key, Repo: be.repo.Repo, Head: "wp/orig-task", Base: "main",
		HeadSHA: "shanewcommit456", Title: "Original feature", Issue: orig.Key,
	}); err == nil || !strings.Contains(err.Error(), "post-reset adversarial audit") {
		t.Fatalf("OpenPullRequest(commit_count=0) = %v, want post-reset adversarial audit refusal (7269.1, 7287.2)", err)
	}
	// Completed post-reset audit with an open HIGH finding must still be blocked (7287.3).
	ares, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, base, models, slot, status, commit_count, owner_id, created_at)
		VALUES (?, ?, ?, 'branch', 'wp/orig-task', 'shanewcommit456', 'main', ?, 0, 'done', 2, ?, ?)`,
		be.p.ID, be.f.ID, be.repo.Repo, string(modelsRaw), be.admin.User.ID, now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	highAuditID, _ := ares.LastInsertId()
	if _, err := be.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, severity, state, path, title, problem)
		VALUES (?, 1, 'high', 'open', 'a.go', 'Open high finding blocks ship', 'Fix me')`, highAuditID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.OpenPullRequest(be.ctx, headlessActor, OpenPRInput{
		Project: be.p.Key, Repo: be.repo.Repo, Head: "wp/orig-task", Base: "main",
		HeadSHA: "shanewcommit456", Title: "Original feature", Issue: orig.Key,
	}); err == nil || !strings.Contains(err.Error(), "post-reset adversarial audit") {
		t.Fatalf("OpenPullRequest(open high finding) = %v, want post-reset adversarial audit refusal (7287.3)", err)
	}
	// Mark the high finding fixed -> now the post-reset audit is clean and opens the PR.
	if _, err := be.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'fixed' WHERE audit_id = ?`, highAuditID); err != nil {
		t.Fatal(err)
	}
	openRes, err := be.s.OpenPullRequest(be.ctx, headlessActor, OpenPRInput{
		Project: be.p.Key, Repo: be.repo.Repo, Head: "wp/orig-task", Base: "main",
		HeadSHA: "shanewcommit456", Title: "Original feature", Issue: orig.Key,
	})
	if err != nil {
		t.Fatalf("OpenPullRequest after post-reset clean audit failed: %v", err)
	}
	held, _, herr := be.s.prQuotaSkipArmHold(be.ctx, openRes.Pull.ID)
	if herr != nil || held {
		t.Fatalf("prQuotaSkipArmHold after carried post-reset branch audit = (%v, %v), want (false, nil)", held, herr)
	}

	// 5. Detached JobSession with live spawned_by_job agent_session MUST NOT be duplicated
	//    by Layer 2 Detector B after 2 minutes (7269.1).
	orig2 := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Original task 2"})
	followup2 := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Resume review and ship: wp/live-sess"})
	if _, err := be.s.db.W.Exec(`INSERT INTO review_quota_events(project_id, issue_id, retro_issue_id, user_id, repo, branch, head_sha, strategy, trigger_source, reset_at, created_at)
		VALUES (?, ?, ?, ?, ?, 'wp/live-sess', 'shalivesess', ?, 'pre_pr', ?, ?)`,
		be.p.ID, orig2.ID, followup2.ID, be.admin.User.ID, be.repo.Repo, QuotaStrategySkipped, pastReset, pastReset); err != nil {
		t.Fatal(err)
	}
	inProgID, _ := be.s.categoryStatusID(be.ctx, be.p.ID, CatInProgress)
	if _, err := be.s.db.W.Exec(`UPDATE issues SET status_id = ? WHERE id = ?`, inProgID, followup2.ID); err != nil {
		t.Fatal(err)
	}
	jres, err := be.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, source_id, created_at, finished_at)
		VALUES (?, ?, 'resume', 'claude', '{}', 'done', 120, 'quota_followup_resume', ?, ?, ?)`,
		be.admin.User.ID, JobSession, followup2.ID, now.Add(-15*time.Minute).UnixMilli(), now.Add(-15*time.Minute).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	sessJobID, _ := jres.LastInsertId()
	if _, err := be.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, cli_id, machine, kind, started_at, last_seen_at, spawned_by_job)
		VALUES (?, 'cli-live', 'box', 'interactive', ?, ?, ?)`,
		be.admin.User.ID, now.Add(-14*time.Minute).UnixMilli(), now.Add(-1*time.Minute).UnixMilli(), sessJobID); err != nil {
		t.Fatal(err)
	}
	if rep := be.s.RunFleetRecoveryOnce(be.ctx); rep.Planned != 0 {
		t.Fatalf("Layer 2 Detector B duplicated live spawned JobSession: %+v (7269.1)", rep)
	}
}

func TestWP2999_Audit7269_PaceHoldAuditRespectsTargetFamilyExplicitAndPauseGuard(t *testing.T) {
	e := newBabysitEnvOn(t, "forgejo")
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	e.setClock(now)
	yes := true
	e.runner(e.admin, "dualbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{
			{Name: claudeCLI, Version: "2.1", SignedIn: &yes},
			{Name: assessorCLI, Version: "1.0", SignedIn: &yes},
		}
		r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
	})

	// Put Claude over weekly pace (60% with 6 days left -> pace hold) and antigravity:3p spent
	// so only antigravity:gemini (family "gemini") is healthy.
	if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine)
		VALUES (?, ?, ?, 'seven_day', 60, ?, 'dualbox')`,
		e.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, now.Add(6*24*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	e.s.auditSpent.noteUntil(now, now.Add(24*time.Hour), e.admin.User.ID, assessorCLI, antigravitySonnetAuditModel.Model)

	// 1. Explicit model audit (explicitModels=true) MUST NOT fail over from claude/sonnet to antigravity/gemini in L1 or L2 (7269.2).
	aExp, err := e.s.RequestAudit(e.ctx, e.admin, AuditInput{
		Project: e.p.Key, Repo: e.repo.Repo, Target: "branch", Ref: "feat-exp", Base: "main",
		Instructions: "audit", Models: []string{"claude/sonnet"}, owner: e.admin.User.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	gotExp, err := e.s.GetAudit(e.ctx, e.admin, aExp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotExp.Models) != 1 || gotExp.Models[0] != "claude/sonnet" {
		t.Fatalf("Layer 1 failed over explicit claude/sonnet audit to %v (7269.2)", gotExp.Models)
	}
	// Advance clock 20m and run Layer 2 Detector A: must NOT reroute explicitModels=1 audit.
	e.setClock(now.Add(20 * time.Minute))
	if rep := e.s.RunFleetRecoveryOnce(e.ctx); rep.Executed != 0 {
		t.Fatalf("Layer 2 rerouted explicit-model audit: %+v (7269.2)", rep)
	}

	// 2. targetFamily="claude" audit MUST NOT switch to Gemini (family mismatch) in L1 or L2 when antigravity:3p is spent (7269.2).
	e.setClock(now)
	aFam, err := e.s.RequestAudit(e.ctx, e.admin, AuditInput{
		Project: e.p.Key, Repo: e.repo.Repo, Target: "branch", Ref: "feat-fam", Base: "main",
		Instructions: "audit", chain: []AgentModel{claudeSonnetAuditModel}, targetFamily: "claude", owner: e.admin.User.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	gotFam, err := e.s.GetAudit(e.ctx, e.admin, aFam.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotFam.Models) != 1 || gotFam.Models[0] != "claude/sonnet" {
		t.Fatalf("Layer 1 switched targetFamily=claude audit to non-claude %v (7269.2)", gotFam.Models)
	}
	e.setClock(now.Add(20 * time.Minute))
	if rep := e.s.RunFleetRecoveryOnce(e.ctx); rep.Executed != 0 {
		t.Fatalf("Layer 2 switched targetFamily=claude audit to Gemini: %+v (7269.2)", rep)
	}

	// 3. Live PauseGuard on Claude MUST halt Antigravity failover in both Layer 1 and Layer 2 (7269.2).
	e.setClock(now)
	_, _ = e.s.db.W.Exec(`DELETE FROM quota_samples`)
	_, _ = e.s.db.W.Exec(`DELETE FROM code_audits`)
	_, _ = e.s.db.W.Exec(`DELETE FROM runner_jobs`)
	e.s.auditSpent.clear(e.admin.User.ID, assessorCLI, antigravitySonnetAuditModel.Model)
	seedGuardHold(t, e.s, e.admin.User.ID, now, now.Add(2*time.Hour), "runaway spend")
	aGuard, err := e.s.RequestAudit(e.ctx, e.admin, AuditInput{
		Project: e.p.Key, Repo: e.repo.Repo, Target: "branch", Ref: "feat-guard", Base: "main",
		Instructions: "audit", chain: []AgentModel{claudeSonnetAuditModel}, owner: e.admin.User.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	gotGuard, err := e.s.GetAudit(e.ctx, e.admin, aGuard.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotGuard.Models) != 1 || gotGuard.Models[0] != "claude/sonnet" {
		t.Fatalf("Layer 1 failed over Claude audit to Antigravity under live PauseGuard: %v (7269.2)", gotGuard.Models)
	}
	e.setClock(now.Add(20 * time.Minute))
	if rep := e.s.RunFleetRecoveryOnce(e.ctx); rep.Executed != 0 {
		t.Fatalf("Layer 2 rerouted Claude audit to Antigravity under live PauseGuard: %+v (7269.2)", rep)
	}
}

func TestWP2999_Audit7269_MultiEventDeferredFollowupUsesLatestRowOnly(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	be.setClock(now)
	be.runnerOnline()

	pr := be.open() // open PR on be.repo.Repo, head_ref = pr.HeadRef
	followup := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Resume review and ship: " + pr.HeadRef})
	// Row 1 (older): pre-PR deferral (pr_id = 0), expired reset_at (now - 1h).
	oldReset := now.Add(-1 * time.Hour).UnixMilli()
	if _, err := be.s.db.W.Exec(`INSERT INTO review_quota_events(project_id, retro_issue_id, user_id, pr_id, repo, branch, head_sha, strategy, trigger_source, reset_at, created_at)
		VALUES (?, ?, ?, NULL, ?, ?, 'sha1', ?, 'pre_pr', ?, ?)`,
		be.p.ID, followup.ID, be.admin.User.ID, be.repo.Repo, pr.HeadRef, QuotaStrategySkipped, oldReset, oldReset); err != nil {
		t.Fatal(err)
	}
	// Row 2 (newer): push-time deferral on already-open PR (pr_id = pr.ID), future reset_at (now + 2h).
	futureReset := now.Add(2 * time.Hour).UnixMilli()
	if _, err := be.s.db.W.Exec(`INSERT INTO review_quota_events(project_id, retro_issue_id, user_id, pr_id, repo, branch, head_sha, strategy, trigger_source, reset_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, 'sha2', ?, 'pre_pr', ?, ?)`,
		be.p.ID, followup.ID, be.admin.User.ID, pr.ID, be.repo.Repo, pr.HeadRef, QuotaStrategySkipped, futureReset, now.Add(-5*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}

	// 1. reconcileQuotaFollowupsOnPR MUST NOT match stale Row 1 (pr_id = 0) and close the follow-up (7269.3).
	if n := be.s.reconcileQuotaFollowupsOnPR(be.ctx, pr.ID); n != 0 {
		t.Fatalf("reconcileQuotaFollowupsOnPR closed reused follow-up using stale event row 1: n=%d (7269.3)", n)
	}
	// 2. Layer 1 listDueQuotaFollowups MUST read Row 2's future reset_at and return 0 due items (7269.3).
	due, err := be.s.listDueQuotaFollowups(be.ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 0 {
		t.Fatalf("listDueQuotaFollowups returned stale event row 1: %+v (7269.3)", due)
	}
	// 3. Layer 2 Detector B MUST read Row 2's future reset_at and plan 0 actions (7269.3).
	if rep := be.s.RunFleetRecoveryOnce(be.ctx); rep.Planned != 0 {
		t.Fatalf("Layer 2 Detector B planned recovery from stale event row 1: %+v (7269.3)", rep)
	}
}

func TestWP2999_Audit7269_DetectorDRespectsBabysitCLILimitsBackoff(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	be.setClock(now)
	be.runnerOnline()

	pr := be.open()
	be.arm(pr.Number)
	be.start(pr)
	b := be.babysit()

	// Put Claude over weekly pace while Antigravity is healthy in quota_samples,
	// BUT this specific babysit has active cli_limits backoffs on BOTH Antigravity pools.
	if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine)
		VALUES (?, ?, ?, 'seven_day', 60, ?, 'box')`,
		be.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, now.Add(6*24*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	limitsRaw, _ := json.Marshal(map[string]cliLimit{
		QuotaPoolAntigravityGemini: {Until: now.Add(30 * time.Minute).UnixMilli()},
		QuotaPoolAntigravity3P:     {Until: now.Add(30 * time.Minute).UnixMilli()},
	})
	oldAt := now.Add(-30 * time.Minute).UnixMilli()
	if _, err := be.s.db.W.Exec(`UPDATE babysits SET state = ?, wait = ?, cli_limits = ?, updated_at = ? WHERE id = ?`,
		BabysitResting, babysitQuotaWaitPrefix+"weekly pace", string(limitsRaw), oldAt, b.ID); err != nil {
		t.Fatal(err)
	}

	if rep := be.s.RunFleetRecoveryOnce(be.ctx); rep.Planned != 0 || rep.Executed != 0 {
		t.Fatalf("Layer 2 Detector D ignored babysit cli_limits backoff and planned/executed wake: %+v (7269.4)", rep)
	}
}

func TestWP2999_Audit7269_ConfinedAntigravityJobAgentRequiresFeatureAtClaimTime(t *testing.T) {
	e := newEnv(t)
	e.s.Forges = &prForge{}
	yes := true
	oldRunner, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name: "old-ag", Hostname: "old-ag", OS: "linux", Arch: "amd64", MaxJobs: 2,
		Features: []string{FeatureConfine},
		CLIs:     []RunnerCLI{{Name: assessorCLI, Version: "1.0", SignedIn: &yes}},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.runnerSeen(oldRunner, true)
	newRunner, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name: "new-ag", Hostname: "new-ag", OS: "linux", Arch: "amd64", MaxJobs: 2,
		Features: []string{FeatureConfine, FeatureConfineAntigravity},
		CLIs:     []RunnerCLI{{Name: assessorCLI, Version: "1.0", SignedIn: &yes}},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.runnerSeen(newRunner, true)

	raw, _ := json.Marshal(AgentJob{
		CLI: assessorCLI, Model: assessorModel, Repo: "https://git.example.com/me/app.git",
		Prompt: "read-only confined agent", ReadOnly: true, Confine: true, Permission: AgentRead,
	})
	job, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{
		OwnerID: e.admin.User.ID, Kind: JobAgent, Source: "manual", Input: raw, Timeout: 300,
	})
	if err != nil {
		t.Fatalf("EnqueueRunnerJob(confined JobAgent, antigravity): %v", err)
	}
	zero := 0.0
	wOld, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: oldRunner.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if wOld.Job != nil {
		t.Fatalf("runner lacking FeatureConfineAntigravity claimed confined Antigravity JobAgent #%d (7269.5)", wOld.Job.ID)
	}
	wNew, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: newRunner.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if wNew.Job == nil || wNew.Job.ID != job.ID {
		t.Fatalf("runner with FeatureConfineAntigravity claimed %+v, want job #%d", wNew.Job, job.ID)
	}
}

func TestWP2999_Audit7269_DetectorCRecognizesCarriedPrePRBranchAuditToSHA(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	be.setClock(now)

	if _, err := be.s.db.W.Exec(`UPDATE project_repos SET auto_merge = 1 WHERE id = ?`, be.repo.ID); err != nil {
		t.Fatal(err)
	}
	pr := be.open()
	oldAt := now.Add(-45 * time.Minute).UnixMilli()
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET state = 'draft', wip_auto = 1, armed_at = NULL, arm_declined = 0, ci_state = ?, updated_at = ? WHERE id = ?`,
		CIPassed, oldAt, pr.ID); err != nil {
		t.Fatal(err)
	}
	// Carried pre-PR branch audit: target='branch', ref=pr.HeadRef (branch name), to_sha=pr.HeadSHA.
	modelsRaw, _ := json.Marshal([]AgentModel{{CLI: assessorCLI, Model: assessorModel}})
	if _, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, pr_id, forge_id, repo, target, ref, to_sha, base, models, slot, status, owner_id, created_at)
		VALUES (?, ?, ?, ?, 'branch', ?, ?, 'main', ?, 0, 'done', ?, ?)`,
		be.p.ID, pr.ID, pr.ForgeID, pr.Repo, pr.HeadRef, pr.HeadSHA, string(modelsRaw), be.admin.User.ID, oldAt); err != nil {
		t.Fatal(err)
	}

	rep := be.s.RunFleetRecoveryOnce(be.ctx)
	if rep.Executed != 1 {
		t.Fatalf("Detector C missed green WipAuto draft with carried pre-PR branch audit (to_sha=%s): rep=%+v (7269.7)", pr.HeadSHA, rep)
	}
	if cur, _ := be.s.prByID(be.ctx, be.s.db.R, pr.ID); cur.ArmedAt == nil {
		t.Fatalf("green WipAuto draft with carried pre-PR branch audit was not armed (7269.7)")
	}
}

func TestWP2999_Audit7287_OpencodeNoBarEventuallyReachesLimitCap(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	be.setClock(now)
	pr := be.open()
	be.arm(pr.Number)
	be.start(pr)
	b := be.babysit()

	jobIn, _ := json.Marshal(AgentJob{CLI: "opencode", Model: "openllms/code"})
	for try := range opencodeNoBarLimitTries {
		jres, err := be.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, source_id, created_at)
			VALUES (?, ?, 'babysit', 'opencode', ?, 'failed', 300, 'babysit', ?, ?)`,
			be.admin.User.ID, JobAgent, string(jobIn), b.ID, now.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		jid, _ := jres.LastInsertId()
		b.Rounds = append(b.Rounds, BabysitRound{N: try + 1, Job: jid, SHA: pr.HeadSHA})
		if ok := be.s.uncountLimitedRound(be.ctx, b, jid, "no_model_at_bar: nothing at the quality bar", json.RawMessage(jobIn)); !ok {
			t.Fatalf("try %d/%d should have been uncounted, got false", try+1, opencodeNoBarLimitTries)
		}
		now = now.Add(35 * time.Minute)
		be.setClock(now)
	}
	// The next persistent unknown-reset no_model_at_bar failure MUST hit the cap and return false
	// so it counts toward needs_person escalation (Audit 7287.1).
	jresLast, err := be.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, source_id, created_at)
		VALUES (?, ?, 'babysit', 'opencode', ?, 'failed', 300, 'babysit', ?, ?)`,
		be.admin.User.ID, JobAgent, string(jobIn), b.ID, now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	lastJID, _ := jresLast.LastInsertId()
	b.Rounds = append(b.Rounds, BabysitRound{N: opencodeNoBarLimitTries + 1, Job: lastJID, SHA: pr.HeadSHA})
	if ok := be.s.uncountLimitedRound(be.ctx, b, lastJID, "no_model_at_bar: nothing at the quality bar", json.RawMessage(jobIn)); ok {
		t.Fatalf("persistent OpenLLMs no_model_at_bar exceeded opencodeNoBarLimitTries=%d without counting toward needs_person (7287.1)", opencodeNoBarLimitTries)
	}
}

func TestWP2999_Audit7296_OverrideSweepAndPoolPolicyExpiryClamps(t *testing.T) {
	e := newEnv(t)
	e.s.Forges = &prForge{}
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	e.setClock(now)

	// 1. Expired fleetRecoveryOverrides are purged by RunFleetRecoveryOnce (7296.2).
	e.s.fleetRecoveryOverrides.Store(int64(101), fleetRecoveryPoolOverride{cli: assessorCLI, model: assessorModel, expires: now.Add(-1 * time.Minute)})
	e.s.fleetRecoveryOverrides.Store(int64(102), fleetRecoveryPoolOverride{cli: assessorCLI, model: assessorModel, expires: now.Add(10 * time.Minute)})
	_ = e.s.RunFleetRecoveryOnce(e.ctx)
	if _, ok := e.s.fleetRecoveryOverrides.Load(int64(101)); ok {
		t.Fatalf("expired fleetRecoveryOverrides entry 101 was not swept (7296.2)")
	}
	if _, ok := e.s.fleetRecoveryOverrides.Load(int64(102)); !ok {
		t.Fatalf("active fleetRecoveryOverrides entry 102 was prematurely swept (7296.2)")
	}

	// 2. opencodeNoBarActive clears on expiry, and noteOpencodeNoBar falls back for past/zero until (7296.7).
	e.s.noteOpencodeNoBar(time.Time{})
	until, active := e.s.opencodeNoBarActive(now)
	if !active || !until.Equal(now.Add(opencodeFleetNoBarCooldown)) {
		t.Fatalf("noteOpencodeNoBar(zero) = (%v, %v), want (%v, true) (7296.7)", until, active, now.Add(opencodeFleetNoBarCooldown))
	}
	if _, still := e.s.opencodeNoBarActive(until); still {
		t.Fatalf("opencodeNoBarActive returned true at expiry boundary (7296.7)")
	}

	// 3. helperBarCooldownUntil expiry+deletion, wait > maxBusyWait clamp to helperNoBarCooldown, and empty-bar 'default' normalization (7296.7).
	e.s.noteHelperBarCooldown("", 24*time.Hour)
	hUntil, hOK := e.s.helperBarCooldownUntil("", now)
	if !hOK || !hUntil.Equal(now.Add(helperNoBarCooldown)) {
		t.Fatalf("helperBarCooldownUntil('', 24h) = (%v, %v), want clamped (%v, true) (7296.7)", hUntil, hOK, now.Add(helperNoBarCooldown))
	}
	if _, still := e.s.helperBarCooldownUntil("", hUntil); still {
		t.Fatalf("helperBarCooldownUntil did not expire at boundary (7296.7)")
	}
	e.s.helperBarMu.Lock()
	_, exists := e.s.helperBarUntil["default"]
	e.s.helperBarMu.Unlock()
	if exists {
		t.Fatalf("expired helperBarUntil['default'] entry was not deleted (7296.7)")
	}
}

func TestWP2999_Audit7301_InFlightLedgerNotPrunedAndHumanStoppedBabysitAndNothingAuditAndPauseGuard(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	be.setClock(now)
	be.runnerOnline()

	// 1. In-flight 90m deferred continuation MUST NOT have its ledger row pruned at 61m (7301.1).
	iss := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Resume review and ship: wp/inflight-cap"})
	pastReset := now.Add(-1 * time.Hour).UnixMilli()
	if _, err := be.s.db.W.Exec(`INSERT INTO review_quota_events(project_id, retro_issue_id, user_id, repo, branch, head_sha, strategy, trigger_source, reset_at, created_at)
		VALUES (?, ?, ?, ?, 'wp/inflight-cap', 'shacap1', ?, 'pre_pr', ?, ?)`,
		be.p.ID, iss.ID, be.admin.User.ID, be.repo.Repo, QuotaStrategySkipped, pastReset, pastReset); err != nil {
		t.Fatal(err)
	}
	rep1 := be.s.RunFleetRecoveryOnce(be.ctx)
	if rep1.Executed != 1 {
		t.Fatalf("attempt 1 executed = %d, want 1", rep1.Executed)
	}
	// Job is still queued/running 61 minutes later; tick MUST NOT prune its ledger row!
	be.setClock(now.Add(61 * time.Minute))
	_ = be.s.RunFleetRecoveryOnce(be.ctx)
	var attempts int
	if err := be.s.db.R.QueryRow(`SELECT attempts FROM fleet_recovery_actions WHERE kind = ? AND target_id = ?`,
		fleetrecovery.KindStrandedDeferred, iss.ID).Scan(&attempts); err != nil {
		t.Fatalf("in-flight deferred continuation ledger row was prematurely pruned at 61m: %v (7301.1)", err)
	}
	if attempts != 1 {
		t.Fatalf("in-flight ledger attempts = %d, want 1 (7301.1)", attempts)
	}
	// Human CancelRunnerJob on the continuation MUST NOT be re-dispatched by Detector B (7301.1).
	var contJobID int64
	if err := be.s.db.R.QueryRow(`SELECT id FROM runner_jobs WHERE source = 'fleet_recovery' AND source_id = ? ORDER BY id DESC LIMIT 1`, iss.ID).Scan(&contJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.CancelRunnerJob(be.ctx, be.admin, contJobID); err != nil {
		t.Fatalf("CancelRunnerJob: %v", err)
	}
	be.setClock(now.Add(70 * time.Minute))
	if repCancel := be.s.RunFleetRecoveryOnce(be.ctx); repCancel.Executed != 0 {
		t.Fatalf("Layer 2 Detector B re-dispatched a human-cancelled continuation job: %+v (7301.1)", repCancel)
	}
	// Clean up follow-up before next sub-case.
	_, _ = be.s.db.W.Exec(`DELETE FROM review_quota_events WHERE retro_issue_id = ?`, iss.ID)
	_, _ = be.s.db.W.Exec(`DELETE FROM runner_jobs WHERE source_id = ?`, iss.ID)
	_, _ = be.s.db.W.Exec(`DELETE FROM fleet_recovery_actions`)

	// 2. Detector C MUST NOT restart a babysitter that a person explicitly stopped (7301.2).
	be.setClock(now)
	prStopped := be.open()
	oldAt := now.Add(-45 * time.Minute).UnixMilli()
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET state = 'draft', wip_auto = 1, armed_at = NULL, ci_state = ?, updated_at = ? WHERE id = ?`,
		CIFailed, oldAt, prStopped.ID); err != nil {
		t.Fatal(err)
	}
	be.start(prStopped)
	if _, err := be.s.StopBabysit(be.ctx, be.admin, prStopped.ID); err != nil {
		t.Fatalf("StopBabysit: %v", err)
	}
	if rep := be.s.RunFleetRecoveryOnce(be.ctx); rep.Executed != 0 {
		t.Fatalf("Layer 2 restarted a human-stopped babysitter on draft #%d: %+v (7301.2)", prStopped.ID, rep)
	}
	var activeBS int
	_ = be.s.db.R.QueryRow(`SELECT count(*) FROM babysits WHERE pr_id = ? AND ended_at IS NULL`, prStopped.ID).Scan(&activeBS)
	if activeBS != 0 {
		t.Fatalf("human-stopped babysitter was restarted: active=%d (7301.2)", activeBS)
	}
	// Also test CIPassed + completed head audit with open high finding + human-stopped babysitter:
	// MUST NOT slip through the second OR branch of Detector C and restart the babysitter (7301.2).
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET ci_state = ?, arm_declined = 0 WHERE id = ?`, CIPassed, prStopped.ID); err != nil {
		t.Fatal(err)
	}
	modelsStopped, _ := json.Marshal([]AgentModel{{CLI: assessorCLI, Model: assessorModel}})
	sres, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, pr_id, forge_id, repo, target, ref, to_sha, base, models, slot, status, commit_count, owner_id, created_at)
		VALUES (?, ?, ?, ?, 'pr', ?, ?, 'main', ?, 0, 'done', 2, ?, ?)`,
		be.p.ID, prStopped.ID, be.f.ID, be.repo.Repo, prStopped.HeadSHA, prStopped.HeadSHA, string(modelsStopped), be.admin.User.ID, oldAt)
	if err != nil {
		t.Fatal(err)
	}
	sAuditID, _ := sres.LastInsertId()
	if _, err := be.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, severity, state, path, title, problem)
		VALUES (?, 1, 'high', 'open', 'a.go', 'Open finding on stopped PR', 'Fix me')`, sAuditID); err != nil {
		t.Fatal(err)
	}
	if rep := be.s.RunFleetRecoveryOnce(be.ctx); rep.Executed != 0 {
		t.Fatalf("Layer 2 restarted human-stopped babysitter on CIPassed+open-finding draft #%d: %+v (7301.2)", prStopped.ID, rep)
	}

	// 3. Detector C MUST NOT count a read-nothing audit (commit_count=0 / outcome='nothing') as reviewed (7301.3).
	if _, err := be.s.db.W.Exec(`UPDATE project_repos SET auto_merge = 1 WHERE id = ?`, be.repo.ID); err != nil {
		t.Fatal(err)
	}
	prNothing := bsPR
	prNothing.Number = 88
	prNothing.HeadRef = "wp/nothing-audit"
	prNothing.HeadSHA = "shanothing88"
	nres, err := be.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, state, head_ref, base_ref, head_sha, url, wip_auto, arm_declined, ci_state, created_at, updated_at)
		VALUES (?, ?, 88, 'Nothing audit draft', 'draft', 'wp/nothing-audit', 'main', 'shanothing88', 'https://git.example.com/me/app/pulls/88', 1, 0, ?, ?, ?)`,
		be.f.ID, be.repo.Repo, CIPassed, oldAt, oldAt)
	if err != nil {
		t.Fatal(err)
	}
	prNothingID, _ := nres.LastInsertId()
	modelsRaw, _ := json.Marshal([]AgentModel{{CLI: assessorCLI, Model: assessorModel}})
	nothingAttempts, _ := json.Marshal([]AuditAttempt{{Model: auditModelName(antigravityAuditModel), Outcome: "nothing"}})
	if _, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, pr_id, forge_id, repo, target, ref, to_sha, base, models, slot, status, commit_count, attempts, owner_id, created_at)
		VALUES (?, ?, ?, ?, 'pr', 'shanothing88', 'shanothing88', 'main', ?, 0, 'done', 0, ?, ?, ?)`,
		be.p.ID, prNothingID, be.f.ID, be.repo.Repo, string(modelsRaw), string(nothingAttempts), be.admin.User.ID, oldAt); err != nil {
		t.Fatal(err)
	}
	if rep := be.s.RunFleetRecoveryOnce(be.ctx); rep.Executed != 0 {
		t.Fatalf("Layer 2 auto-armed draft whose only audit read nothing: %+v (7301.3)", rep)
	}

	// 4. Live PauseGuard on Claude MUST halt deferred resume in BOTH Layer 1 and Layer 2 Detector B (7301.4).
	seedGuardHold(t, be.s, be.admin.User.ID, now, now.Add(2*time.Hour), "runaway spend")
	issGuard := be.issue(be.admin, IssueInput{Project: be.p.Key, Title: "Resume review and ship: wp/guard-stop"})
	if _, err := be.s.db.W.Exec(`INSERT INTO review_quota_events(project_id, retro_issue_id, user_id, repo, branch, head_sha, strategy, trigger_source, reset_at, created_at)
		VALUES (?, ?, ?, ?, 'wp/guard-stop', 'shaguard', ?, 'pre_pr', ?, ?)`,
		be.p.ID, issGuard.ID, be.admin.User.ID, be.repo.Repo, QuotaStrategySkipped, pastReset, pastReset); err != nil {
		t.Fatal(err)
	}
	if n := be.s.resumeDueQuotaFollowups(be.ctx); n != 0 {
		t.Fatalf("Layer 1 resumeDueQuotaFollowups dispatched %d Antigravity jobs during live PauseGuard (7301.4)", n)
	}
	if rep := be.s.RunFleetRecoveryOnce(be.ctx); rep.Planned != 0 || rep.Executed != 0 {
		t.Fatalf("Layer 2 Detector B dispatched Antigravity continuation during live PauseGuard: %+v (7301.4)", rep)
	}
	_, _ = be.s.db.W.Exec(`DELETE FROM quota_guard_state`)

	// 5. Candidate hygiene equal-base_sha keep branch & rowPRID fallback (7301.5).
	prCand := be.open()
	if _, err := be.s.db.W.Exec(`INSERT INTO queue_stacks(forge_id, repo, base_ref, base_sha, heads, branch, state, pr_id, created_at, ended_at)
		VALUES (?, ?, 'main', 'tip-eq-sha', '', 'wp-queue/main/eq-abc', ?, ?, ?, ?)`,
		be.f.ID, be.repo.Repo, stackFailed, prCand.ID, oldAt, oldAt); err != nil {
		t.Fatal(err)
	}
	if _, obs, err := be.s.obsoleteCandidateBaseSHA(be.ctx, prCand, "tip-eq-sha"); err != nil || obs {
		t.Fatalf("obsoleteCandidateBaseSHA(equal tip) = (obs=%v, err=%v), want (false, nil) (7301.5)", obs, err)
	}
	if base, obs, err := be.s.obsoleteCandidateBaseSHA(be.ctx, prCand, "newer-tip-sha"); err != nil || !obs || base != "tip-eq-sha" {
		t.Fatalf("obsoleteCandidateBaseSHA(rowPRID fallback, moved tip) = (%q, %v, %v), want ('tip-eq-sha', true, nil) (7301.5)", base, obs, err)
	}

	// 6. Direct sweepExpiredFleetRecoveryOverrides boundary (expires == now) and non-matching type branch (7301.6).
	be.s.fleetRecoveryOverrides.Store(int64(201), fleetRecoveryPoolOverride{cli: assessorCLI, model: assessorModel, expires: now})
	be.s.fleetRecoveryOverrides.Store(int64(202), "unexpected-type")
	be.s.fleetRecoveryOverrides.Store(int64(203), fleetRecoveryPoolOverride{cli: assessorCLI, model: assessorModel, expires: now.Add(time.Second)})
	be.s.sweepExpiredFleetRecoveryOverrides(now)
	if _, ok := be.s.fleetRecoveryOverrides.Load(int64(201)); ok {
		t.Fatalf("expires == now boundary entry 201 was not swept (7301.6)")
	}
	if _, ok := be.s.fleetRecoveryOverrides.Load(int64(202)); ok {
		t.Fatalf("non-fleetRecoveryPoolOverride entry 202 was not swept (7301.6)")
	}
	if _, ok := be.s.fleetRecoveryOverrides.Load(int64(203)); !ok {
		t.Fatalf("active entry 203 was prematurely swept (7301.6)")
	}
}

// TestWP2999_PR962_StackReconciliation verifies cross-PR invariants between
// PR #962 (WP-2987 agent PR actions, competence gates, stopped_by_agent,
// pr_close_requests) and PR #964 (WP-2999 Layer 2 fleet recovery & --no-arm).
func TestWP2999_PR962_StackReconciliation(t *testing.T) {
	newCompetentAgent := func(t *testing.T, be *bsEnv, cliID string) *Actor {
		t.Helper()
		nowMS := be.s.nowMS()
		res, err := be.s.db.W.ExecContext(be.ctx,
			`INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, model, title, state, started_at, last_seen_at)
			 VALUES (?, 'box', ?, 'antigravity', 'google/antigravity', 'gemini-4-neon', ?, 'working', ?, ?)`,
			be.admin.User.ID, cliID, cliID, nowMS, nowMS)
		if err != nil {
			t.Fatalf("insert competent session: %v", err)
		}
		sessID, err := res.LastInsertId()
		if err != nil {
			t.Fatalf("last insert id: %v", err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx,
			`INSERT INTO session_observed(session_id, kind, value, source, at) VALUES (?, 'effort', 'high', 'hook', ?)`,
			sessID, nowMS); err != nil {
			t.Fatalf("insert effort: %v", err)
		}
		a := agentActorFor(be.admin, "google/antigravity")
		a.Session = sessID
		return a
	}

	seedGreenCleanDraft := func(t *testing.T, be *bsEnv, now time.Time) *PullRequest {
		t.Helper()
		pr := be.open()
		oldAt := now.Add(-30 * time.Minute).UnixMilli()
		if _, err := be.s.db.W.Exec(`UPDATE project_repos SET auto_merge = 1 WHERE forge_id = ? AND repo = ? COLLATE NOCASE`, pr.ForgeID, pr.Repo); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET state = 'draft', wip_auto = 1, arm_declined = 0, armed_at = NULL, ci_state = ?, updated_at = ? WHERE id = ?`,
			CIPassed, oldAt, pr.ID); err != nil {
			t.Fatal(err)
		}
		modelsRaw, _ := json.Marshal([]AgentModel{{CLI: assessorCLI, Model: assessorModel}})
		if _, err := be.s.db.W.Exec(`INSERT INTO code_audits(project_id, pr_id, forge_id, repo, target, ref, to_sha, base, models, slot, status, commit_count, owner_id, created_at)
			VALUES (?, ?, ?, ?, 'pr', ?, ?, 'main', ?, 0, 'done', 1, ?, ?)`,
			be.p.ID, pr.ID, pr.ForgeID, pr.Repo, pr.HeadSHA, pr.HeadSHA, string(modelsRaw), be.admin.User.ID, oldAt); err != nil {
			t.Fatal(err)
		}
		return pr
	}

	t.Run("open PR-close Request blocks Layer 2 and clearing it lets fleet recovery arm under #962 competence gate", func(t *testing.T) {
		be := newBabysitEnvOn(t, "forgejo")
		now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
		be.setClock(now)

		pr := seedGreenCleanDraft(t, be, now)
		// File a real open PR-close Request (unlinked to any issue so only
		// pr_close_requests associates the Request with pr.ID).
		r, _, err := be.s.CreateRequest(be.ctx, be.admin, RequestInput{
			Kind:    "question",
			Project: be.p.Key,
			Title:   "Close PR without merging?",
			Questions: []Question{{
				Question: "Should this PR be closed?",
				Choices:  []Choice{{Label: prCloseChoiceApprove}, {Label: prCloseChoiceKeepOpen}},
			}},
			Followup: "never",
			Force:    true,
		})
		if err != nil {
			t.Fatalf("CreateRequest: %v", err)
		}
		if _, err := be.s.db.W.Exec(`INSERT INTO pr_close_requests(request_id, pr_id, head_sha, reason, decision) VALUES (?, ?, ?, 'superseded', '')`,
			r.ID, pr.ID, pr.HeadSHA); err != nil {
			t.Fatalf("insert pr_close_requests: %v", err)
		}

		if !be.s.hasOpenHumanRequest(be.ctx, 0, pr.ID) {
			t.Fatalf("hasOpenHumanRequest(0, pr=%d) = false, want true while pr_close_requests row is open", pr.ID)
		}
		if rep := be.s.RunFleetRecoveryOnce(be.ctx); rep.Planned != 0 || rep.Executed != 0 {
			t.Fatalf("Layer 2 acted on PR with open PR-close Request: rep=%+v", rep)
		}
		if cur, _ := be.s.prByID(be.ctx, be.s.db.R, pr.ID); cur.ArmedAt != nil {
			t.Fatalf("PR was armed while open PR-close Request was pending")
		}

		// Human answers "Keep pull request open": Request closes, clearing the
		// human hold. Layer 2 should now arm the clean WipAuto draft via
		// MergePR(WhenReady: true) under #962's competence gate using the
		// internal fleet recovery agent actor.
		if _, err := be.s.DecideRequest(be.ctx, be.admin, r.Ref, RequestDecision{
			Decision: "answer",
			Answers:  []Answer{{Choices: []string{prCloseChoiceKeepOpen}}},
		}); err != nil {
			t.Fatalf("DecideRequest: %v", err)
		}
		be.s.Wait()
		if be.s.hasOpenHumanRequest(be.ctx, 0, pr.ID) {
			t.Fatalf("hasOpenHumanRequest(0, pr=%d) = true after PR-close Request was answered", pr.ID)
		}
		rep := be.s.RunFleetRecoveryOnce(be.ctx)
		if rep.Executed != 1 {
			t.Fatalf("expected Layer 2 to arm green clean draft after PR-close Request resolved, got rep=%+v", rep)
		}
		cur, err := be.s.prByID(be.ctx, be.s.db.R, pr.ID)
		if err != nil {
			t.Fatal(err)
		}
		if cur.ArmedAt == nil {
			t.Fatalf("expected clean WipAuto draft to be armed")
		}
		if cur.ArmedAgent != "waypoint-fleet-recovery" {
			t.Fatalf("ArmedAgent = %q, want waypoint-fleet-recovery", cur.ArmedAgent)
		}
	})

	t.Run("recoverGreenDraft respects branchUnarmedBlock under #962 isPRGateAgent", func(t *testing.T) {
		be := newBabysitEnvOn(t, "forgejo")
		now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
		be.setClock(now)

		pr := seedGreenCleanDraft(t, be, now)
		// Seed a capped pre-PR review round on pr's branch with blocking findings
		// so branchUnarmedBlock holds it for agent actors.
		oldAt := now.Add(-30 * time.Minute).UnixMilli()
		bpRaw, _ := json.Marshal(map[string]any{
			"repo":         pr.Repo,
			"branch":       pr.HeadRef,
			"cap_blocking": 2,
		})
		wres, err := be.s.db.W.Exec(`INSERT INTO work_log(issue_id, kind, state, before_pr, created_at, updated_at)
			VALUES (NULL, 'review', 'done', ?, ?, ?)`,
			string(bpRaw), oldAt, oldAt)
		if err != nil {
			t.Fatalf("insert capped work_log: %v", err)
		}
		roundID, _ := wres.LastInsertId()
		if _, err := be.s.db.W.Exec(`INSERT INTO review_again_decisions(round_id, arm, created_at)
			VALUES (?, ?, ?)`, roundID, AgainCap, oldAt); err != nil {
			t.Fatalf("insert review_again_decisions: %v", err)
		}
		if _, _, why, err := be.s.branchUnarmedBlock(be.ctx, pr.Repo, pr.HeadRef, pr.ID); err != nil || why == "" {
			t.Fatalf("precondition failed: branchUnarmedBlock = (%q, %v), want non-empty block", why, err)
		}

		// Both Layer 2 snapshot gating AND direct recoverGreenDraft -> MergePR
		// must respect branchUnarmedBlock and leave the PR unarmed.
		if rep := be.s.RunFleetRecoveryOnce(be.ctx); rep.Executed != 0 {
			t.Fatalf("Layer 2 armed branchUnarmedBlock-held draft: rep=%+v", rep)
		}
		outcome, _ := be.s.recoverGreenDraft(be.ctx, fleetrecovery.PlanAction{
			TargetID:  pr.ID,
			ProjectID: be.p.ID,
			OwnerID:   be.admin.User.ID,
		})
		if outcome != "by_hand" {
			t.Fatalf("direct recoverGreenDraft on branchUnarmedBlock PR = %q, want by_hand", outcome)
		}
		if cur, _ := be.s.prByID(be.ctx, be.s.db.R, pr.ID); cur.ArmedAt != nil {
			t.Fatalf("PR blocked by branchUnarmedBlock was armed")
		}
	})

	t.Run("SetPRDraft clears wip_auto and preserves arm_declined; StopBabysit stopped_by_agent keeps Detector C off", func(t *testing.T) {
		be := newBabysitEnvOn(t, "forgejo")
		now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
		be.setClock(now)
		agent := newCompetentAgent(t, be, "sess-reconcile-draft")

		// 1. SetPRDraft(true) on a green clean WipAuto draft clears wip_auto=0
		// and sets arm_declined=1 so Layer 2 does not auto-arm or wake it.
		prDraft := seedGreenCleanDraft(t, be, now)
		if _, err := be.s.SetPRDraft(be.ctx, agent, prDraft.ID, true); err != nil {
			t.Fatalf("SetPRDraft(true): %v", err)
		}
		curDraft, err := be.s.prByID(be.ctx, be.s.db.R, prDraft.ID)
		if err != nil {
			t.Fatal(err)
		}
		if curDraft.WipAuto || curDraft.armDeclined == 0 {
			t.Fatalf("after SetPRDraft(true): WipAuto=%v armDeclined=%d, want false and !=0", curDraft.WipAuto, curDraft.armDeclined)
		}
		if rep := be.s.RunFleetRecoveryOnce(be.ctx); rep.Executed != 0 {
			t.Fatalf("Layer 2 acted on explicitly drafted PR: rep=%+v", rep)
		}

		// 2. SetPRDraft(false) on a --no-arm draft does NOT clear arm_declined
		// or arm auto-merge.
		if _, err := be.s.SetPRDraft(be.ctx, agent, prDraft.ID, false); err != nil {
			t.Fatalf("SetPRDraft(false): %v", err)
		}
		curReady, err := be.s.prByID(be.ctx, be.s.db.R, prDraft.ID)
		if err != nil {
			t.Fatal(err)
		}
		if curReady.State != "open" || curReady.armDeclined == 0 || curReady.ArmedAt != nil {
			t.Fatalf("after SetPRDraft(false): state=%q armDeclined=%d armed=%v, want open, arm_declined!=0, unarmed",
				curReady.State, curReady.armDeclined, curReady.ArmedAt)
		}

		// 3. Agent StopBabysit sets stopped_by_agent=1 and state=BabysitStopped;
		// Detector C respects it and does not restart babysitting.
		prStop := be.open()
		oldAt := now.Add(-30 * time.Minute).UnixMilli()
		if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET state = 'draft', wip_auto = 1, armed_at = NULL, ci_state = ?, updated_at = ? WHERE id = ?`,
			CIFailed, oldAt, prStop.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.StartBabysit(be.ctx, be.s.fleetRecoveryAgentActor(be.ctx, be.p.ID, be.admin.User.ID), prStop.ID, BabysitInput{Via: "automation"}); err != nil {
			t.Fatalf("StartBabysit with fleetRecoveryAgentActor: %v", err)
		}
		stopped, err := be.s.StopBabysit(be.ctx, agent, prStop.ID)
		if err != nil {
			t.Fatalf("StopBabysit by competent agent: %v", err)
		}
		if stopped.State != BabysitStopped || !stopped.StoppedByAgent {
			t.Fatalf("StopBabysit = (state=%q, stopped_by_agent=%v), want (%q, true)", stopped.State, stopped.StoppedByAgent, BabysitStopped)
		}
		if rep := be.s.RunFleetRecoveryOnce(be.ctx); rep.Executed != 0 {
			t.Fatalf("Layer 2 restarted agent-stopped babysitter: rep=%+v", rep)
		}
	})
}
