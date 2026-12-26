package core

import (
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func (e *env) auditJobFor(owner *Actor, projectID, forgeID int64, prID sql.NullInt64, purpose, requestKey, cli string) (int64, *RunnerJob) {
	e.t.Helper()
	target := "branch"
	if prID.Valid {
		target = "pr"
	}
	now := e.s.nowMS()
	res, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO code_audits(project_id, forge_id, repo, target, ref, pr_id, status, owner_id, purpose, request_key, created_at)
		VALUES (?, ?, 'acme/app', ?, 'head', ?, 'queued', ?, ?, ?, ?)`,
		projectID, forgeID, target, prID, owner.User.ID, purpose, requestKey, now)
	if err != nil {
		e.t.Fatal(err)
	}
	aid, _ := res.LastInsertId()
	aj := AgentJob{CLI: cli, Prompt: "audit", Repo: "https://x.test/acme/app.git"}
	if cli == GatewayCLI {
		aj.Model = "gateway/audit"
	}
	in, _ := json.Marshal(aj)
	job := e.enqueue(owner, RunnerJobInput{Kind: JobAudit, Input: in, Source: auditSource, SourceID: aid})
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE code_audits SET job_id = ? WHERE id = ?`, job.ID, aid); err != nil {
		e.t.Fatal(err)
	}
	return aid, job
}

func (e *env) auditJob(projectID, forgeID int64, prID sql.NullInt64, purpose, requestKey, cli string) (int64, *RunnerJob) {
	return e.auditJobFor(e.admin, projectID, forgeID, prID, purpose, requestKey, cli)
}

// Audits of open/draft ci-urgent pull requests (regular, footprint, verifying)
// are claimed ahead of older non-urgent PR audits, repo audits, front-of-line
// babysit rounds, sessions, and commands; closed/merged or unlabelled PR audits
// stay in the non-urgent PR audit tier, and tier-0 urgent rounds and urgent
// audits break ties FIFO by job ID (WP-2287).
func TestClaimPrioritizesUrgentPRAudits(t *testing.T) {
	e := newEnv(t)
	yes := true
	r := e.runner(e.admin, "worker", func(reg *RunnerRegistration) {
		reg.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
		reg.Features = []string{FeatureAudit}
	})
	p := e.project(e.admin, "App", "")
	f := e.forge("forgejo", "https://git.example.com", false)

	plainPR := e.armedPR(f.ID, "acme/app", 1, 1, "[]")
	frontPR := e.armedPR(f.ID, "acme/front", 1, 1, "[]")
	urgentOpenPR := e.armedPR(f.ID, "acme/app", 2, 2, `["bug","CI-Urgent"]`)
	urgentDraftPR := e.armedPR(f.ID, "acme/app", 3, 3, `["`+CIUrgentLabel+`"]`)
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE pull_requests SET state = 'draft' WHERE id = ?`, urgentDraftPR.pr); err != nil {
		t.Fatal(err)
	}
	urgentMergedPR := e.armedPR(f.ID, "acme/app", 4, 4, `["`+CIUrgentLabel+`"]`)
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE pull_requests SET state = 'merged' WHERE id = ?`, urgentMergedPR.pr); err != nil {
		t.Fatal(err)
	}
	urgentClosedPR := e.armedPR(f.ID, "acme/app", 5, 5, `["`+CIUrgentLabel+`"]`)
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE pull_requests SET state = 'closed' WHERE id = ?`, urgentClosedPR.pr); err != nil {
		t.Fatal(err)
	}

	// Queue older non-urgent work first: repo audit, PR audits (including merged/closed urgent PRs), command, session, front-of-line babysit round.
	_, repoAudit := e.auditJob(p.ID, f.ID, sql.NullInt64{}, "", "", "claude")
	_, plainPRAudit := e.auditJob(p.ID, f.ID, sql.NullInt64{Int64: plainPR.pr, Valid: true}, "", "", "claude")
	_, mergedUrgentAudit := e.auditJob(p.ID, f.ID, sql.NullInt64{Int64: urgentMergedPR.pr, Valid: true}, "", "", "claude")
	_, closedUrgentAudit := e.auditJob(p.ID, f.ID, sql.NullInt64{Int64: urgentClosedPR.pr, Valid: true}, "", "", "claude")
	cmd := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("make check", "/work")})
	sessIn, _ := json.Marshal(SessionJob{Dir: "/work", Prompt: "hello"})
	sess := e.enqueue(e.admin, RunnerJobInput{Kind: JobSession, Input: sessIn})
	frontRound := e.roundJob(frontPR)

	// Queue tier-0 urgent work interleaved: footprint on draft PR, urgent babysit round, regular audit on open PR.
	_, urgentFootprint := e.auditJob(p.ID, f.ID, sql.NullInt64{Int64: urgentDraftPR.pr, Valid: true}, "footprint", "", "claude")
	urgentRound := e.roundJob(urgentOpenPR)
	_, urgentRegular := e.auditJob(p.ID, f.ID, sql.NullInt64{Int64: urgentOpenPR.pr, Valid: true}, "", "", "claude")

	// Verify jobsAhead agrees with tier-0 FIFO tie-breaking and tier-1 frontRound.
	runners, err := e.s.ownerRunners(e.ctx, e.admin.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	for label, tc := range map[string]struct {
		id   int64
		want int
	}{
		"urgentFootprint": {urgentFootprint.ID, 0},
		"urgentRound":     {urgentRound.ID, 1},
		"urgentRegular":   {urgentRegular.ID, 2},
		"frontRound":      {frontRound.ID, 3},
	} {
		if got, err := e.s.jobsAhead(e.ctx, e.jobInfo(tc.id), runners); err != nil || got != tc.want {
			t.Errorf("%s: jobsAhead = %d (%v), want %d", label, got, err, tc.want)
		}
	}

	want := []int64{
		urgentFootprint.ID,
		urgentRound.ID,
		urgentRegular.ID,
		frontRound.ID,
		cmd.ID,
		sess.ID,
		plainPRAudit.ID,
		mergedUrgentAudit.ID,
		closedUrgentAudit.ID,
		repoAudit.ID,
	}
	var got []int64
	for range len(want) {
		got = append(got, e.claimed(r))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("claimed %v, want %v", got, want)
	}
}

// Pre-PR and held-ship audits for ci-urgent work jump ahead of older non-urgent
// jobs: work_log rounds with before_pr.urgent (including taskless rounds),
// rounds for a task tagged ci-urgent (including council/check sibling audits
// matched via request_key), held rounds on an existing ci-urgent PR (via
// before_pr.pr_id), and structured stage review audits (both via ssr.audit_id
// and via stage-review:<id>: request_key before audit_id is written). Non-urgent
// edge cases (malformed JSON, string "false", non-review work_log, mismatched
// request_key prefixes, and existing PRs without ci-urgent) must not jump the
// queue (WP-2287).
func TestClaimPrioritizesUrgentPrePRAudits(t *testing.T) {
	e := newEnv(t)
	yes := true
	r := e.runner(e.admin, "worker", func(reg *RunnerRegistration) {
		reg.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
		reg.Features = []string{FeatureAudit, FeatureLightLane}
	})
	p := e.project(e.admin, "App", "")
	f := e.forge("forgejo", "https://git.example.com", false)

	urgentTask := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Urgent task", Labels: []string{"CI-Urgent"}})
	plainTask := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Plain task"})
	plainPR := e.armedPR(f.ID, "acme/app", 10, 1, "[]")
	urgentExistingPR := e.armedPR(f.ID, "acme/app", 11, 2, `["`+CIUrgentLabel+`"]`)

	// Older non-urgent PR audit and non-urgent pre-PR edge-case audits.
	_, olderPRAudit := e.auditJob(p.ID, f.ID, sql.NullInt64{Int64: plainPR.pr, Valid: true}, "", "", "claude")
	now := e.s.nowMS()

	// Non-urgent pre-PR cases that must NOT be promoted:
	// - plain branch
	// - malformed JSON in before_pr
	// - {"urgent":false} and {"urgent":"false"}
	// - work_log row with kind != 'review' pointing at an audit for an urgent task
	// - request_key boundary cases: review-round:abc, review-round:0<id>
	var nonUrgentPrePR []int64
	addNonUrgentWorkLog := func(issueID sql.NullInt64, kind, beforePR, reqKey string) {
		aid, job := e.auditJob(p.ID, f.ID, sql.NullInt64{}, AuditReview, reqKey, "claude")
		if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, audit_id, before_pr, created_at, updated_at)
			VALUES (?, ?, ?, 'running', ?, ?, ?, ?)`,
			issueID, p.ID, kind, aid, beforePR, now, now); err != nil {
			t.Fatal(err)
		}
		nonUrgentPrePR = append(nonUrgentPrePR, job.ID)
	}
	addNonUrgentWorkLog(sql.NullInt64{Int64: plainTask.ID, Valid: true}, "review", `{"repo":"acme/app","branch":"plain"}`, "")
	addNonUrgentWorkLog(sql.NullInt64{Int64: plainTask.ID, Valid: true}, "review", `{not valid json`, "")
	addNonUrgentWorkLog(sql.NullInt64{Int64: plainTask.ID, Valid: true}, "review", `{"urgent":false}`, "")
	addNonUrgentWorkLog(sql.NullInt64{Int64: plainTask.ID, Valid: true}, "review", `{"urgent":"false"}`, "")
	addNonUrgentWorkLog(sql.NullInt64{Int64: urgentTask.ID, Valid: true}, "note", `{"urgent":true}`, "")

	// Held wp ship on an existing PR whose ci-urgent label was taken off (--off),
	// even though the task itself is tagged ci-urgent: before_pr.pr_id points at plainPR.
	addNonUrgentWorkLog(sql.NullInt64{Int64: urgentTask.ID, Valid: true}, "review",
		`{"repo":"acme/app","branch":"off-pr","pr_id":`+itoa64(plainPR.pr)+`}`, "")

	// 1) Taskless wp ship --urgent pre-PR round audit (before_pr.urgent = true).
	tasklessAuditID, tasklessUrgent := e.auditJob(p.ID, f.ID, sql.NullInt64{}, AuditReview, "", "claude")
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, audit_id, before_pr, created_at, updated_at)
		VALUES (NULL, ?, 'review', 'running', ?, '{"repo":"acme/app","branch":"hotfix","urgent":true}', ?, ?)`,
		p.ID, tasklessAuditID, now, now); err != nil {
		t.Fatal(err)
	}

	// 2) Pre-PR round for a task tagged ci-urgent, plus a sibling council/sonnet audit matched via request_key.
	res, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, before_pr, created_at, updated_at)
		VALUES (?, ?, 'review', 'running', '{"repo":"acme/app","branch":"urgent-branch"}', ?, ?)`,
		urgentTask.ID, p.ID, now, now)
	if err != nil {
		t.Fatal(err)
	}
	roundID, _ := res.LastInsertId()
	primaryAuditID, taskUrgentPrimary := e.auditJob(p.ID, f.ID, sql.NullInt64{}, AuditReview, "review-round:"+itoa64(roundID), "claude")
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE work_log SET audit_id = ? WHERE id = ?`, primaryAuditID, roundID); err != nil {
		t.Fatal(err)
	}
	_, taskUrgentSibling := e.auditJob(p.ID, f.ID, sql.NullInt64{}, AuditReview, "review-round:"+itoa64(roundID)+":sonnet", "claude")

	// Request-key boundary cases referencing roundID with leading zero or non-numeric suffix must NOT match.
	_, badKeyZero := e.auditJob(p.ID, f.ID, sql.NullInt64{}, AuditReview, "review-round:0"+itoa64(roundID)+":sonnet", "claude")
	_, badKeyAlpha := e.auditJob(p.ID, f.ID, sql.NullInt64{}, AuditReview, "review-round:abc", "claude")
	nonUrgentPrePR = append(nonUrgentPrePR, badKeyZero.ID, badKeyAlpha.ID)

	// 3) Held wp ship on an existing ci-urgent PR for an untagged task (before_pr.pr_id points at urgentExistingPR).
	existingUrgentAuditID, existingUrgentHeld := e.auditJob(p.ID, f.ID, sql.NullInt64{}, AuditReview, "", "claude")
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, audit_id, before_pr, created_at, updated_at)
		VALUES (?, ?, 'review', 'running', ?, ?, ?, ?)`,
		plainTask.ID, p.ID, existingUrgentAuditID, `{"repo":"acme/app","branch":"urgent-existing","pr_id":`+itoa64(urgentExistingPR.pr)+`}`, now, now); err != nil {
		t.Fatal(err)
	}

	// 4) Structured stage review audit for a ci-urgent task (linked by ssr.audit_id).
	stageAuditID, stageUrgent := e.auditJob(p.ID, f.ID, sql.NullInt64{}, AuditStageReview, "", "claude")
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO structured_stage_runs(project_id, issue_id, stage_index, stage_id, stage_name, state, audit_id, updated_at)
		VALUES (?, ?, 1, 'plan', 'Plan', 'reviewing', ?, ?)`,
		p.ID, urgentTask.ID, stageAuditID, now); err != nil {
		t.Fatal(err)
	}

	// 5) Structured stage review audit during launch race (matched by stage-review:<id>: before ssr.audit_id is written).
	res, err = e.s.db.W.ExecContext(e.ctx, `INSERT INTO structured_stage_runs(project_id, issue_id, stage_index, stage_id, stage_name, state, audit_id, updated_at)
		VALUES (?, ?, 2, 'impl', 'Impl', 'working', NULL, ?)`,
		p.ID, urgentTask.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	ssrRaceID, _ := res.LastInsertId()
	_, stageUrgentRace := e.auditJob(p.ID, f.ID, sql.NullInt64{}, AuditStageReview, "stage-review:"+itoa64(ssrRaceID)+":r1:a1:1", "claude")

	// 6) PR audit on an unlabelled PR (e.g. after `wp pr urgent --off`) linked to an urgent task's review round:
	// pr_id is set and PR is not labelled ci-urgent, so it must NOT jump ahead of olderPRAudit.
	_, unlabelledPRForUrgentTask := e.auditJob(p.ID, f.ID, sql.NullInt64{Int64: plainPR.pr, Valid: true}, AuditReview, "review-round:"+itoa64(roundID)+":after-off", "claude")

	// Also verify queuedWhy/jobsAhead for pre-PR and stage urgent audits.
	runners, err := e.s.ownerRunners(e.ctx, e.admin.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := e.s.jobsAhead(e.ctx, e.jobInfo(tasklessUrgent.ID), runners); err != nil || n != 0 {
		t.Errorf("tasklessUrgent jobsAhead = %d (%v), want 0", n, err)
	}
	if why := e.s.queuedWhy(e.ctx, e.jobInfo(tasklessUrgent.ID)); !strings.Contains(why, "This job is next.") {
		t.Errorf("tasklessUrgent queuedWhy = %q, want next", why)
	}
	if n, err := e.s.jobsAhead(e.ctx, e.jobInfo(stageUrgentRace.ID), runners); err != nil || n != 5 {
		t.Errorf("stageUrgentRace jobsAhead = %d (%v), want 5", n, err)
	}

	want := []int64{
		tasklessUrgent.ID,
		taskUrgentPrimary.ID,
		taskUrgentSibling.ID,
		existingUrgentHeld.ID,
		stageUrgent.ID,
		stageUrgentRace.ID,
		olderPRAudit.ID,
		unlabelledPRForUrgentTask.ID,
	}
	want = append(want, nonUrgentPrePR...)

	var got []int64
	for range len(want) {
		e.setClock(e.clockNow().Add(1))
		w := e.poll(e.admin, r, RunnerPoll{Lanes: []string{LaneLight}})
		if w.Job == nil {
			t.Fatalf("poll %d returned nil job; got so far %v", len(got)+1, got)
		}
		got = append(got, w.Job.ID)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("claimed %v, want %v", got, want)
	}
}

// Toggling a pull request's ci-urgent label dynamically promotes or demotes an
// already-queued audit in both claimOrder and jobsAhead (WP-2287).
func TestSetPRUrgentReordersQueuedAudit(t *testing.T) {
	e := newEnv(t)
	g := newShipForge()
	e.s.Forges = g
	yes := true
	r := e.runner(e.admin, "worker", func(reg *RunnerRegistration) {
		reg.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
		reg.Features = []string{FeatureAudit, FeatureLightLane}
	})
	p := e.project(e.admin, "App", "")
	f, err := e.s.CreateForge(e.ctx, e.admin, ForgeInput{Kind: str("forgejo"), BaseURL: str("https://git.example.com"), Token: str("t")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AddProjectRepo(e.ctx, e.admin, p.Key, f.ID, "acme/app", false); err != nil {
		t.Fatal(err)
	}
	pr1 := e.armedPR(f.ID, "acme/app", 1, 1, "[]")
	pr2 := e.armedPR(f.ID, "acme/app", 2, 2, "[]")

	_, _ = e.auditJob(p.ID, f.ID, sql.NullInt64{Int64: pr1.pr, Valid: true}, "", "", "claude")
	_, a2 := e.auditJob(p.ID, f.ID, sql.NullInt64{Int64: pr2.pr, Valid: true}, "", "", "claude")

	runners, err := e.s.ownerRunners(e.ctx, e.admin.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := e.s.jobsAhead(e.ctx, e.jobInfo(a2.ID), runners); err != nil || n != 1 {
		t.Fatalf("before urgent: a2 ahead = %d (%v), want 1", n, err)
	}
	if _, err := e.s.SetPRUrgent(e.ctx, e.admin, pr2.pr, true); err != nil {
		t.Fatal(err)
	}
	if n, err := e.s.jobsAhead(e.ctx, e.jobInfo(a2.ID), runners); err != nil || n != 0 {
		t.Fatalf("after urgent on: a2 ahead = %d (%v), want 0", n, err)
	}
	if _, err := e.s.SetPRUrgent(e.ctx, e.admin, pr2.pr, false); err != nil {
		t.Fatal(err)
	}
	if n, err := e.s.jobsAhead(e.ctx, e.jobInfo(a2.ID), runners); err != nil || n != 1 {
		t.Fatalf("after urgent off: a2 ahead = %d (%v), want 1", n, err)
	}
	if _, err := e.s.SetPRUrgent(e.ctx, e.admin, pr2.pr, true); err != nil {
		t.Fatal(err)
	}
	w := e.poll(e.admin, r, RunnerPoll{Lanes: []string{LaneLight}})
	if w.Job == nil || w.Job.ID != a2.ID {
		t.Fatalf("claimed %+v, want promoted audit %d", w.Job, a2.ID)
	}
}

// Urgent gateway audits jump ahead of older non-urgent gateway audits on LaneGateway.
func TestClaimPrioritizesUrgentGatewayAudits(t *testing.T) {
	e := newEnv(t)
	r := e.runner(e.admin, "gw", func(reg *RunnerRegistration) {
		reg.Features = []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayLane}
	})
	p := e.project(e.admin, "App", "")
	f := e.forge("forgejo", "https://git.example.com", false)
	plainPR := e.armedPR(f.ID, "acme/app", 1, 1, "[]")
	urgentPR := e.armedPR(f.ID, "acme/app", 2, 2, `["`+CIUrgentLabel+`"]`)

	_, older := e.auditJob(p.ID, f.ID, sql.NullInt64{Int64: plainPR.pr, Valid: true}, "", "", GatewayCLI)
	_, urgent := e.auditJob(p.ID, f.ID, sql.NullInt64{Int64: urgentPR.pr, Valid: true}, "footprint", "", GatewayCLI)

	w1 := e.poll(e.admin, r, RunnerPoll{Lanes: []string{LaneGateway}})
	if w1.Job == nil || w1.Job.ID != urgent.ID {
		t.Fatalf("first gateway claim = %+v, want urgent audit %d", w1.Job, urgent.ID)
	}
	w2 := e.poll(e.admin, r, RunnerPoll{Lanes: []string{LaneGateway}})
	if w2.Job == nil || w2.Job.ID != older.ID {
		t.Fatalf("second gateway claim = %+v, want older audit %d", w2.Job, older.ID)
	}
}

// queuedWhy and jobsAhead agree with claimOrder for urgent audits, both on a
// runner with an independent light lane (FeatureLightLane) and on a runner
// sharing one pool across heavy and light jobs (WP-2287).
func TestQueuedWhyAgreesWithUrgentAuditClaimOrder(t *testing.T) {
	for _, lightLane := range []bool{true, false} {
		name := "shared_pool"
		if lightLane {
			name = "light_lane"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			yes := true
			feats := []string{FeatureAudit}
			if lightLane {
				feats = append(feats, FeatureLightLane)
			}
			e.runner(e.admin, "worker", func(reg *RunnerRegistration) {
				reg.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
				reg.Features = feats
			})
			p := e.project(e.admin, "App", "")
			f := e.forge("forgejo", "https://git.example.com", false)
			plainPR := e.armedPR(f.ID, "acme/app", 1, 1, "[]")
			urgentPR := e.armedPR(f.ID, "acme/app", 2, 2, `["`+CIUrgentLabel+`"]`)

			_, repoAudit := e.auditJob(p.ID, f.ID, sql.NullInt64{}, "", "", "claude")
			_, plainPRAudit := e.auditJob(p.ID, f.ID, sql.NullInt64{Int64: plainPR.pr, Valid: true}, "", "", "claude")
			cmd := e.enqueue(e.admin, RunnerJobInput{Kind: JobCommand, Input: cmdInput("make check", "/work")})
			_, urgentAudit := e.auditJob(p.ID, f.ID, sql.NullInt64{Int64: urgentPR.pr, Valid: true}, "footprint", "", "claude")

			runners, err := e.s.ownerRunners(e.ctx, e.admin.User.ID)
			if err != nil {
				t.Fatal(err)
			}
			wantAhead := map[string]struct {
				id   int64
				want int
				text string
			}{
				"urgent PR audit": {urgentAudit.ID, 0, "This job is next."},
			}
			if lightLane {
				// Light lane is independent of heavy commands: only light jobs count against each other.
				wantAhead["command"] = struct {
					id   int64
					want int
					text string
				}{cmd.ID, 0, "This job is next."}
				wantAhead["non-urgent PR audit"] = struct {
					id   int64
					want int
					text string
				}{plainPRAudit.ID, 1, "One job is ahead of this one."}
				wantAhead["non-urgent repo audit"] = struct {
					id   int64
					want int
					text string
				}{repoAudit.ID, 2, "2 jobs are ahead of this one."}
			} else {
				// Shared pool: urgent PR audit -> command -> non-urgent PR audit -> non-urgent repo audit.
				wantAhead["command"] = struct {
					id   int64
					want int
					text string
				}{cmd.ID, 1, "One job is ahead of this one."}
				wantAhead["non-urgent PR audit"] = struct {
					id   int64
					want int
					text string
				}{plainPRAudit.ID, 2, "2 jobs are ahead of this one."}
				wantAhead["non-urgent repo audit"] = struct {
					id   int64
					want int
					text string
				}{repoAudit.ID, 3, "3 jobs are ahead of this one."}
			}
			for label, tc := range wantAhead {
				info := e.jobInfo(tc.id)
				got, err := e.s.jobsAhead(e.ctx, info, runners)
				if err != nil || got != tc.want {
					t.Errorf("%s: jobsAhead = %d (%v), want %d", label, got, err, tc.want)
				}
				if why := e.s.queuedWhy(e.ctx, info); !strings.Contains(why, tc.text) {
					t.Errorf("%s: queuedWhy = %q, want substring %q", label, why, tc.text)
				}
			}
		})
	}
}

// auditProgress reports owner-scoped queue depth in urgent -> PR -> other
// order, ignoring another owner's queued urgent audits (WP-2287).
func TestAuditProgressReflectsUrgentOrderAndOwnerScope(t *testing.T) {
	e := newEnv(t)
	other := e.user("other", false)
	yes := true
	for _, owner := range []*Actor{e.admin, other} {
		e.runner(owner, "worker-"+owner.User.Username, func(reg *RunnerRegistration) {
			reg.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
			reg.Features = []string{FeatureAudit}
		})
	}
	p := e.project(e.admin, "App", "")
	f := e.forge("forgejo", "https://git.example.com", false)
	plainPR := e.armedPR(f.ID, "acme/app", 1, 1, "[]")
	urgentPR := e.armedPR(f.ID, "acme/app", 2, 2, `["`+CIUrgentLabel+`"]`)

	plainBranchID, _ := e.auditJob(p.ID, f.ID, sql.NullInt64{}, "", "", "claude")
	plainPRID, _ := e.auditJob(p.ID, f.ID, sql.NullInt64{Int64: plainPR.pr, Valid: true}, "", "", "claude")
	urgent1ID, _ := e.auditJob(p.ID, f.ID, sql.NullInt64{Int64: urgentPR.pr, Valid: true}, "", "", "claude")
	urgent2ID, _ := e.auditJob(p.ID, f.ID, sql.NullInt64{Int64: urgentPR.pr, Valid: true}, "footprint", "", "claude")
	// Another owner's urgent audit must not inflate e.admin's counts.
	e.auditJobFor(other, p.ID, f.ID, sql.NullInt64{Int64: urgentPR.pr, Valid: true}, "", "", "claude")

	now := e.s.nowMS()
	for label, tc := range map[string]struct {
		auditID int64
		want    string
	}{
		"first urgent":  {urgent1ID, ", 0 audits queued ahead of it."},
		"second urgent": {urgent2ID, ", 1 audits queued ahead of it."},
		"plain PR":      {plainPRID, ", 2 audits queued ahead of it."},
		"plain branch":  {plainBranchID, ", 3 audits queued ahead of it."},
	} {
		lines, _ := e.s.auditProgress(e.ctx, tc.auditID, "", now)
		joined := strings.Join(lines, "\n")
		if !strings.Contains(joined, tc.want) {
			t.Errorf("%s: auditProgress =\n%s\nwant substring %q", label, joined, tc.want)
		}
	}
}

// claimOrder[claimUrgent] must not full-scan any table (runner_jobs, babysits,
// code_audits, pull_requests, work_log, structured_stage_runs, issue_labels,
// labels) on runner polls (WP-2287).
func TestClaimUrgentQueryPlanAvoidsTableScans(t *testing.T) {
	e := newEnv(t)
	rows, err := e.s.db.R.QueryContext(e.ctx, "EXPLAIN QUERY PLAN "+claimOrder[claimUrgent], e.admin.User.ID, int64(1), JobAudit, auditSource, int64(0), 100)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN failed: %v", err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	plan := strings.Join(lines, "\n")
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "SCAN" {
			t.Errorf("claimOrder[claimUrgent] query plan has full table scan %q:\n%s", line, plan)
		}
	}
}

// A before_pr that carries a pr_id of a PR that has since closed (as
// nextRoundBeforePR copies it into a later round) falls back to the round's own
// urgent flag instead of reading the dead PR's label.
func TestUrgentAuditClosedCarriedPRFallsBackToFlag(t *testing.T) {
	e := newEnv(t)
	yes := true
	e.runner(e.admin, "worker", func(reg *RunnerRegistration) {
		reg.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
		reg.Features = []string{FeatureAudit, FeatureLightLane}
	})
	p := e.project(e.admin, "App", "")
	f := e.forge("forgejo", "https://git.example.com", false)
	closedPR := e.armedPR(f.ID, "acme/app", 20, 3, "[]")
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE pull_requests SET state = 'closed' WHERE id = ?`, closedPR.pr); err != nil {
		t.Fatal(err)
	}
	now := e.s.nowMS()
	mk := func(urgent string) int64 {
		aid, job := e.auditJob(p.ID, f.ID, sql.NullInt64{}, AuditReview, "", "claude")
		if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO work_log(issue_id, project_id, kind, state, audit_id, before_pr, created_at, updated_at)
			VALUES (NULL, ?, 'review', 'running', ?, ?, ?, ?)`,
			p.ID, aid, `{"repo":"acme/app","branch":"b","pr_id":`+itoa64(closedPR.pr)+urgent+`}`, now, now); err != nil {
			t.Fatal(err)
		}
		return job.ID
	}
	urgentID, plainID := mk(`,"urgent":true`), mk("")
	for id, want := range map[int64]bool{urgentID: true, plainID: false} {
		var got bool
		if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT `+urgentAuditJob+` FROM runner_jobs WHERE id = ?`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("job %d urgent = %v, want %v", id, got, want)
		}
	}
}
