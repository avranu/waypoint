package core

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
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
	e.s.DisableFleetRecovery = true
	now := time.Date(2026, 12, 29, 13, 0, 0, 0, time.UTC)
	e.setClock(now)

	proj := e.project(e.admin, "WP", "kanban")
	seedOnlineRunnerWithCLIs(t, e, e.admin, "box1", "antigravity")
	f := e.forge("forgejo", "https://git.example", true)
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

	// 2. gwHealth.noteCreateRefused engages backpressure on no_model_at_bar.
	e.s.gwHealth.noteCreateRefused(now, gatewayNoModelAtBar, "nothing at bar", 0)
	e.s.gwHealth.mu.Lock()
	bpKind := e.s.gwHealth.backpressureKind
	bpUntil := e.s.gwHealth.backpressureUntil
	e.s.gwHealth.mu.Unlock()
	if bpKind != gatewayNoModelAtBar || !bpUntil.After(now) {
		t.Fatalf("gwHealth backpressure = (%q, %v), want (%q, >now)", bpKind, bpUntil, gatewayNoModelAtBar)
	}

	// 3. parkGatewayBar / gatewayMeetsBar parks reviewFloorBar for bounded TTL.
	e.s.parkGatewayBar(e.ctx, &CodeAudit{ID: 1, Weakest: reviewFloorBar, targetFamily: "gemini"}, 0)
	if e.s.gatewayMeetsBar(reviewFloorBar, "gemini") {
		t.Fatalf("expected reviewFloorBar to be parked after parkGatewayBar")
	}

	// 4. Audit helper per-bar cooldown engages cleanly.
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
	now := time.Date(2026, 12, 29, 13, 30, 0, 0, time.UTC)
	e.setClock(now)

	proj := e.project(e.admin, "WP", "kanban")
	seedOnlineRunnerWithCLIs(t, e, e.admin, "box1", "antigravity")
	f := e.forge("forgejo", "https://git.example", true)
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

	// 3. Resolve comment -> genuinely green clean WipAuto draft -> Layer 2 arms
	// using an agent actor (ArmedAgent != ""), never impersonating a human.
	if _, err := be.s.db.W.Exec(`UPDATE review_comments SET verdict = 'verified', resolved = 1 WHERE pr_id = ?`, pr.ID); err != nil {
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
	now := time.Date(2026, 12, 29, 14, 0, 0, 0, time.UTC)
	e.setClock(now)

	proj := e.project(e.admin, "WP", "kanban")
	seedOnlineRunnerWithCLIs(t, e, e.admin, "box1", "antigravity")
	f := e.forge("forgejo", "https://git.example", true)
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
