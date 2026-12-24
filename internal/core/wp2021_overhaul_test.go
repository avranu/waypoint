package core

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// Pillar A (WP-1420, WP-1982, WP-2021): babysit defers while a live session
// is actively working on the PR's branch, then resumes once the session goes
// idle or the defer cap expires so a wedged session never strands the PR.
func TestBabysitDefersToLiveSessionAndResumesAfterBound(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
	if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
		t.Fatal(err)
	}
	b, err := be.s.StartBabysit(be.ctx, be.admin, pr.ID, BabysitInput{Via: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	now := be.s.nowMS()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, title, repo, branch, state, started_at, last_seen_at)
		VALUES (?, 'devbox', 'live-1', 'claude', 'anthropic/claude-code', 'Fixing PR 7', ?, ?, 'working', ?, ?)`,
		be.admin.User.ID, pr.Repo, pr.HeadRef, now, now); err != nil {
		t.Fatal(err)
	}

	be.s.babysitStep(be.ctx, pr.ID, false)
	cur, err := be.s.activeBabysit(be.ctx, be.s.db.R, pr.ID)
	if err != nil || cur == nil {
		t.Fatalf("activeBabysit: %v, %v", cur, err)
	}
	if cur.JobID != 0 || cur.State != BabysitWatching || !strings.HasPrefix(cur.Wait, liveSessionWaitPrefix) {
		t.Fatalf("expected defer to live session, got state=%q wait=%q job=%d", cur.State, cur.Wait, cur.JobID)
	}

	// A repeat deferral mid-window where the session title changes must NOT
	// reset WaitSince and extend the 20m defer cap.
	mid := be.s.now().Add(12 * time.Minute)
	be.setClock(mid)
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE agent_sessions SET title = 'Still fixing PR 7', last_seen_at = ? WHERE cli_id = 'live-1'`, mid.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	be.s.babysitStep(be.ctx, pr.ID, false)
	curMid, err := be.s.activeBabysit(be.ctx, be.s.db.R, pr.ID)
	if err != nil || curMid == nil || !strings.HasPrefix(curMid.Wait, liveSessionWaitPrefix) {
		t.Fatalf("mid-window defer: %+v, %v", curMid, err)
	}
	if !curMid.WaitSince.Equal(cur.WaitSince) {
		t.Fatalf("WaitSince reset on repeat deferral: got %v, want %v", curMid.WaitSince, cur.WaitSince)
	}

	// Keep session fresh past liveSessionDeferMax on the same head: babysit must
	// eventually take over rather than wedging indefinitely.
	be.sg.noRetry = true
	later := cur.WaitSince.Add(liveSessionDeferMax + time.Minute)
	be.setClock(later)
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE agent_sessions SET last_seen_at = ? WHERE cli_id = 'live-1'`, later.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runners SET last_seen_at = ?`, later.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	be.s.babysitStep(be.ctx, pr.ID, false)
	cur, err = be.s.activeBabysit(be.ctx, be.s.db.R, pr.ID)
	if err != nil || cur == nil {
		t.Fatalf("activeBabysit after bound: %v, %v", cur, err)
	}
	if cur.ID != b.ID || cur.Round == 0 {
		t.Fatalf("expected babysit to resume after defer bound, got state=%q wait=%q round=%d", cur.State, cur.Wait, cur.Round)
	}
}

// Pillar A regression: a session that arms (MergePR records a pr_claims row
// for the arming session and ensures an armed babysit with that session_id)
// must NOT defer its own babysitter when it isn't actively checked out on the
// PR's branch, whereas a DIFFERENT live session holding a pr_claims row still
// defers it.
func TestBabysitDoesNotDeferToOwnShippingClaim(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	if _, err := be.s.MergePR(be.ctx, be.agent, pr.ID, MergeInput{WhenReady: true, Style: "merge"}); err != nil {
		t.Fatal(err)
	}
	// Do NOT call be.start(pr): verify the arm-started babysit recorded the
	// arming session_id and does not self-defer to its own pr_claims row.
	be.sg.noRetry = true
	be.sg.setChecks(pr.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
	if err := be.s.refreshHead(be.ctx, be.f, "me/app", pr.HeadSHA); err != nil {
		t.Fatal(err)
	}
	be.s.babysitStep(be.ctx, pr.ID, false)
	cur, err := be.s.activeBabysit(be.ctx, be.s.db.R, pr.ID)
	if err != nil || cur == nil {
		t.Fatalf("activeBabysit: %v, %v", cur, err)
	}
	if cur.Round == 0 {
		t.Fatalf("own shipping claim blocked arm-started babysit round: state=%q wait=%q round=%d", cur.State, cur.Wait, cur.Round)
	}

	// A DIFFERENT live session holding a pr_claims row on a PR still defers babysit.
	be2 := newBabysitEnv(t)
	be2.runnerOnline()
	pr2 := be2.open()
	b2 := be2.start(pr2)
	now := be2.s.nowMS()
	res, err := be2.s.db.W.ExecContext(be2.ctx, `INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, title, repo, branch, state, started_at, last_seen_at)
		VALUES (?, 'devbox', 'other-live', 'claude', 'anthropic/claude-code', 'Other session', '', '', 'working', ?, ?)`,
		be2.admin.User.ID, now, now)
	if err != nil {
		t.Fatal(err)
	}
	otherSID, _ := res.LastInsertId()
	if _, err := be2.s.db.W.ExecContext(be2.ctx, `INSERT INTO pr_claims(pull_id, session_id, claimed_at, expires_at) VALUES (?, ?, ?, ?)`,
		pr2.ID, otherSID, now, now+ClaimLease.Milliseconds()); err != nil {
		t.Fatal(err)
	}
	be2.sg.setChecks(pr2.HeadSHA, CommitCheck{Name: "test", State: CheckFailed})
	if err := be2.s.refreshHead(be2.ctx, be2.f, "me/app", pr2.HeadSHA); err != nil {
		t.Fatal(err)
	}
	be2.s.babysitStep(be2.ctx, pr2.ID, false)
	cur2, err := be2.s.activeBabysit(be2.ctx, be2.s.db.R, pr2.ID)
	if err != nil || cur2 == nil {
		t.Fatalf("activeBabysit(pr2): %v, %v", cur2, err)
	}
	if cur2.ID != b2.ID || cur2.Round != 0 || !strings.HasPrefix(cur2.Wait, liveSessionWaitPrefix) {
		t.Fatalf("expected different live session pr_claims to defer babysit, got state=%q wait=%q round=%d", cur2.State, cur2.Wait, cur2.Round)
	}
}

// Pillar A (WP-1982, WP-2021): when a babysitter round is actively queued or
// running on a PR, claimPR / prClaimWarning warns live sessions so they don't
// push over an in-flight round.
func TestBabysitActiveWarningOnPRClaim(t *testing.T) {
	be := newBabysitEnv(t)
	pr := be.open()
	res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO runner_jobs(owner_id, kind, title, state, input, timeout, source, source_id, created_at)
		VALUES (?, ?, 'babysit round', 'running', '{}', 600, ?, 1, ?)`, be.admin.User.ID, JobAgent, babysitSource, be.s.nowMS())
	if err != nil {
		t.Fatal(err)
	}
	jobID, _ := res.LastInsertId()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO babysits(pr_id, owner_id, state, round, round_sha, head_sha, job_id, created_at, updated_at, wait_at)
		VALUES (?, ?, ?, 2, ?, ?, ?, ?, ?, ?)`, pr.ID, be.admin.User.ID, BabysitWorking, pr.HeadSHA, pr.HeadSHA, jobID, be.s.nowMS(), be.s.nowMS(), be.s.nowMS()); err != nil {
		t.Fatal(err)
	}
	warn := be.s.prClaimWarning(be.ctx, be.admin, pr.ID)
	if !strings.Contains(warn, "round 2 running") || !strings.Contains(warn, fmt.Sprintf("job #%d", jobID)) {
		t.Fatalf("prClaimWarning = %q, want active babysit warning", warn)
	}
}

// Pillar C (WP-1434, WP-2021): large diffs over 4 chunks are reviewed whole
// instead of silently dropping tail files, and when a review still leaves
// files unreviewed (dropped_files > 0) the review gate fails instead of
// turning green.
func TestLargeDiffChunkingAndHonestReviewGate(t *testing.T) {
	var ten []fileDiff
	body := "diff --git a/f.go b/f.go\n@@ -1,1 +1,1 @@\n+" + strings.Repeat("x", 28_000) + "\n"
	for i := 0; i < 10; i++ {
		ten = append(ten, fileDiff{path: fmt.Sprintf("pkg/file%02d.go", i), text: body})
	}
	chunks, dropped := chunkDiff(ten)
	if len(dropped) != 0 || len(chunks) != 10 {
		t.Fatalf("10-file diff: chunks=%d dropped=%d, want 10 and 0", len(chunks), len(dropped))
	}

	var huge []fileDiff
	for i := 0; i < reviewMaxChunks+3; i++ {
		huge = append(huge, fileDiff{path: fmt.Sprintf("pkg/huge%02d.go", i), text: body})
	}
	chunks, dropped = chunkDiff(huge)
	if len(chunks) != reviewMaxChunks || len(dropped) != 3 {
		t.Fatalf("overflow diff: chunks=%d dropped=%d, want %d and 3", len(chunks), len(dropped), reviewMaxChunks)
	}

	se := newShipEnv(t, "forgejo")
	se.gate("high")
	se.pullHook("opened", ForgePR{Number: 21, Title: "Large diff", Author: "dev", HeadRef: "big", HeadRepo: "me/app", HeadSHA: "sha-incomplete", State: "open"})
	se.s.Wait()
	pr := se.pr(21)
	res, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO bot_runs(project_id, pr_id, kind, head_sha, status, summary, dropped_files, created_at, finished_at)
		VALUES (?, ?, 'review', ?, 'done', 'Nothing found in what was reviewed by m', 3, 1, 2)`,
		se.p.ID, pr.ID, pr.HeadSHA)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = res.LastInsertId()
	state, note, open, _, err := se.s.computeGate(se.ctx, pr, "high")
	if err != nil {
		t.Fatal(err)
	}
	if state != GateFailure || open != 0 || !strings.Contains(note, "Incomplete review: 3 files left unreviewed") || !strings.Contains(note, "@waypoint full review") {
		t.Fatalf("computeGate = (%q, %q, open=%d), want GateFailure naming 3 unreviewed files and @waypoint full review", state, note, open)
	}
	// A stale/queued retry on the same head must NOT clear the incomplete-review GateFailure.
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO bot_runs(project_id, pr_id, kind, head_sha, status, summary, created_at)
		VALUES (?, ?, 'review', ?, 'queued', '', 3)`, se.p.ID, pr.ID, pr.HeadSHA); err != nil {
		t.Fatal(err)
	}
	se.setClock(se.clockNow().Add(time.Hour))
	state, note, _, _, err = se.s.computeGate(se.ctx, pr, "high")
	if err != nil {
		t.Fatal(err)
	}
	if state != GateFailure || !strings.Contains(note, "Incomplete review: 3 files left unreviewed") {
		t.Fatalf("stale queued retry cleared incomplete-review gate: (%q, %q)", state, note)
	}

	// A review skipped because the diff is too large must also fail closed (audit 2260.3).
	se.pullHook("opened", ForgePR{Number: 23, Title: "Too large diff", Author: "dev", HeadRef: "huge", HeadRepo: "me/app", HeadSHA: "sha-huge", State: "open"})
	se.s.Wait()
	prHuge := se.pr(23)
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO bot_runs(project_id, pr_id, kind, head_sha, status, summary, created_at, finished_at)
		VALUES (?, ?, 'review', ?, 'skipped', ?, 1, 2)`,
		se.p.ID, prHuge.ID, prHuge.HeadSHA, diffTooLargeSummary); err != nil {
		t.Fatal(err)
	}
	state, note, _, _, err = se.s.computeGate(se.ctx, prHuge, "high")
	if err != nil {
		t.Fatal(err)
	}
	if state != GateFailure || !strings.Contains(note, diffTooLargeSummary) {
		t.Fatalf("diff-too-large skipped review gate = (%q, %q), want GateFailure", state, note)
	}

	// A truncated file diff (diff_cut = 1, dropped_files = 0) must also fail the gate.
	se.pullHook("opened", ForgePR{Number: 22, Title: "Truncated diff", Author: "dev", HeadRef: "cut", HeadRepo: "me/app", HeadSHA: "sha-cut", State: "open"})
	se.s.Wait()
	prCut := se.pr(22)
	if _, err := se.s.db.W.ExecContext(se.ctx, `INSERT INTO bot_runs(project_id, pr_id, kind, head_sha, status, summary, dropped_files, diff_cut, created_at, finished_at)
		VALUES (?, ?, 'review', ?, 'done', 'Nothing found in what was reviewed by m', 0, 1, 1, 2)`,
		se.p.ID, prCut.ID, prCut.HeadSHA); err != nil {
		t.Fatal(err)
	}
	state, note, open, _, err = se.s.computeGate(se.ctx, prCut, "high")
	if err != nil {
		t.Fatal(err)
	}
	if state != GateFailure || open != 0 || !strings.Contains(note, "Incomplete review: a file diff was truncated") {
		t.Fatalf("computeGate(diff_cut) = (%q, %q, open=%d), want GateFailure for truncated diff", state, note, open)
	}
}

// Pillar D (WP-1544, WP-2021, WP-2398): a concurrent sibling reviewer audit of
// the same round never has its Haiku panel stripped to run blind. While a
// sibling's panel is actively in-flight (and no prior runs exist yet), claiming
// the second sibling defers without blocking unrelated jobs or mutating
// runner_jobs.input; once the first sibling finishes and records panel runs,
// the deferred sibling claims immediately with Helpers.Prior attached and
// Helpers.Panel intact.
func TestConcurrentSiblingDefersThenReusesPriorPanel(t *testing.T) {
	fx := newHelperFixture(t)
	r := fx.runner(fx.admin, "devhost", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}}
		r.Features = []string{FeatureAudit}
	})
	proj := fx.project(fx.admin, "Sibling", "kanban")
	// Round 55 is still pending, as a live review round is, so the failed
	// first sibling leaves its confirmed panel leads to the round (WP-2391)
	// and the deferred sibling reuses them as prior rather than finding them
	// promoted and answered underneath it.
	first := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (?, 0, '', 'repo', ?, 1, 'review-round:55:sonnet', 'running')`, proj.ID, fx.admin.User.ID)
	fx.exec(`INSERT INTO work_log(id, kind, state, audit_id, created_at, updated_at) VALUES (55, 'review', 'pending', ?, 1, 1)`, first)
	second := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (?, 0, '', 'repo', ?, 1, 'review-round:55', 'running')`, proj.ID, fx.admin.User.ID)
	other := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (?, 0, '', 'repo', ?, 1, 'review-round:56', 'running')`, proj.ID, fx.admin.User.ID)
	in, _ := json.Marshal(AgentJob{CLI: "cursor", Prompt: "audit", Repo: "https://x.test/a/b.git",
		Helpers: &AuditHelpers{Panel: []PanelCheck{{Name: "goals"}, {Name: "tests"}}, CLI: "cursor", Model: "m"}})
	j1 := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: first})
	j2 := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: second})
	jOther := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: other})
	fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, j1.ID, first)
	fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, j2.ID, second)
	fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, jOther.ID, other)

	// First claim takes j1 with its full panel.
	zero := 0.0
	w1 := fx.poll(fx.admin, r, RunnerPoll{Wait: &zero})
	if w1.Job == nil || w1.Job.ID != j1.ID {
		t.Fatalf("first claim = %+v, want job %d", w1.Job, j1.ID)
	}
	var got1 AgentJob
	if err := json.Unmarshal(w1.Job.Input, &got1); err != nil {
		t.Fatal(err)
	}
	if got1.Helpers == nil || len(got1.Helpers.Panel) != 2 {
		t.Fatalf("first sibling helpers = %+v, want 2 panel checks", got1.Helpers)
	}

	// Second poll must NOT strip j2's panel and run it blind; it defers j2
	// without head-of-line blocking unrelated jOther, and jobsAhead does not
	// count deferred j2 as ahead of jOther.
	infoOther, err := fx.s.GetRunnerJob(fx.ctx, fx.admin, jOther.ID, -1)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(infoOther.Waiting, "This job is next.") {
		t.Fatalf("unrelated job waiting = %q, want deferred sibling excluded from jobsAhead", infoOther.Waiting)
	}
	w2 := fx.poll(fx.admin, r, RunnerPoll{Wait: &zero})
	if w2.Job == nil || w2.Job.ID != jOther.ID {
		t.Fatalf("second claim = %+v, want unrelated job %d (not blind sibling %d)", w2.Job, jOther.ID, j2.ID)
	}
	// With only deferred j2 remaining, poll returns nil and j2 stays queued
	// with its persisted runner_jobs.input intact.
	w3 := fx.poll(fx.admin, r, RunnerPoll{Wait: &zero})
	if w3.Job != nil {
		t.Fatalf("third poll claimed %+v while sibling panel is still in-flight, want nil", w3.Job)
	}
	info2, err := fx.s.GetRunnerJob(fx.ctx, fx.admin, j2.ID, -1)
	if err != nil {
		t.Fatal(err)
	}
	if info2.State != "queued" || !strings.Contains(strings.ToLower(info2.Waiting), "sibling") {
		t.Fatalf("deferred sibling job = state:%q waiting:%q, want queued waiting on sibling panel", info2.State, info2.Waiting)
	}
	var j2InputDB string
	if err := fx.s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE id = ?`, j2.ID).Scan(&j2InputDB); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(j2InputDB, `"panel"`) {
		t.Fatalf("j2 runner_jobs.input in SQLite lost its panel: %s", j2InputDB)
	}

	// Once j1 finishes with completed panel runs, j2 claims immediately and
	// receives the confirmed prior leads while keeping its panel intact so the
	// runner reuses done checks and runs any missing ones.
	resJSON, _ := json.Marshal(map[string]any{
		"helpers": []AuditHelperRun{{
			Check: "goals", State: "done", From: "aaaaaaa", To: "bbbbbbb", CostUSD: 0.02,
			Leads: []PanelLead{{ID: "goals.1", Title: "Real bug", Severity: "high", Confirmed: true, Problem: "p"}},
		}},
	})
	if _, err := fx.s.FinishRunnerJob(fx.ctx, fx.admin, j1.ID, RunnerFinish{State: "failed", Error: "reviewer timed out", Result: resJSON}); err != nil {
		t.Fatal(err)
	}
	fx.s.Wait()
	w4 := fx.poll(fx.admin, r, RunnerPoll{Wait: &zero})
	if w4.Job == nil || w4.Job.ID != j2.ID {
		t.Fatalf("poll after sibling panel finished = %+v, want job %d", w4.Job, j2.ID)
	}
	var got2 AgentJob
	if err := json.Unmarshal(w4.Job.Input, &got2); err != nil {
		t.Fatal(err)
	}
	if got2.Helpers == nil || len(got2.Helpers.Panel) != 2 {
		t.Fatalf("claimed sibling lost its panel checks: %+v", got2.Helpers)
	}
	if len(got2.Helpers.Prior) != 1 || got2.Helpers.Prior[0].Check != "goals" || len(got2.Helpers.Prior[0].Leads) != 1 || !got2.Helpers.Prior[0].Leads[0].Confirmed {
		t.Fatalf("claimed sibling helpers.prior = %+v, want confirmed goals lead from j1", got2.Helpers.Prior)
	}
	// Stored runner_jobs.input for j2 must remain intact (panel kept, prior not persisted).
	if err := fx.s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE id = ?`, j2.ID).Scan(&j2InputDB); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(j2InputDB, `"panel"`) || strings.Contains(j2InputDB, `"prior"`) {
		t.Fatalf("j2 stored input mutated unexpectedly: %s", j2InputDB)
	}
}

// WP-2398: when the panel-owning sibling fails, is cancelled, or has
// cancellation requested before completing its panel, the surviving sibling
// immediately claims and runs the full panel instead of running blind.
func TestSiblingRunsFullPanelWhenPanelOwnerFailsOrCancelsMidPanel(t *testing.T) {
	for _, mode := range []string{"failed_empty", "audit_cancelled", "job_cancel_requested"} {
		t.Run(mode, func(t *testing.T) {
			fx := newHelperFixture(t)
			r := fx.runner(fx.admin, "devhost", func(r *RunnerRegistration) {
				r.CLIs = []RunnerCLI{{Name: "cursor"}}
				r.Features = []string{FeatureAudit}
			})
			r2 := fx.runner(fx.admin, "devhost2", func(r *RunnerRegistration) {
				r.CLIs = []RunnerCLI{{Name: "cursor"}}
				r.Features = []string{FeatureAudit}
			})
			proj := fx.project(fx.admin, "MidPanel", "kanban")
			first := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (?, 0, '', 'repo', ?, 1, 'review-round:61:sonnet', 'running')`, proj.ID, fx.admin.User.ID)
			second := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (?, 0, '', 'repo', ?, 1, 'review-round:61', 'running')`, proj.ID, fx.admin.User.ID)
			in, _ := json.Marshal(AgentJob{CLI: "cursor", Prompt: "audit", Repo: "https://x.test/a/b.git",
				Helpers: &AuditHelpers{Panel: []PanelCheck{{Name: "goals"}, {Name: "quality"}}, CLI: "cursor", Model: "m"}})
			j1 := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: first})
			j2 := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: second})
			fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, j1.ID, first)
			fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, j2.ID, second)

			zero := 0.0
			if w1 := fx.poll(fx.admin, r, RunnerPoll{Wait: &zero}); w1.Job == nil || w1.Job.ID != j1.ID {
				t.Fatalf("first claim = %+v, want %d", w1.Job, j1.ID)
			}
			// Deferred while panel owner is actively running.
			if wMid := fx.poll(fx.admin, r2, RunnerPoll{Wait: &zero}); wMid.Job != nil {
				t.Fatalf("sibling claimed while panel owner still active: %+v", wMid.Job)
			}

			switch mode {
			case "failed_empty":
				if _, err := fx.s.FinishRunnerJob(fx.ctx, fx.admin, j1.ID, RunnerFinish{State: "failed", Error: "runner crashed"}); err != nil {
					t.Fatal(err)
				}
			case "audit_cancelled":
				if _, err := fx.s.CancelAudit(fx.ctx, SystemActor(), first); err != nil {
					t.Fatal(err)
				}
			case "job_cancel_requested":
				if _, err := fx.s.CancelRunnerJob(fx.ctx, fx.admin, j1.ID); err != nil {
					t.Fatal(err)
				}
			}
			fx.s.Wait()

			w2 := fx.poll(fx.admin, r2, RunnerPoll{Wait: &zero})
			if w2.Job == nil || w2.Job.ID != j2.ID {
				t.Fatalf("surviving sibling after %s = %+v, want job %d", mode, w2.Job, j2.ID)
			}
			var got2 AgentJob
			if err := json.Unmarshal(w2.Job.Input, &got2); err != nil {
				t.Fatal(err)
			}
			if got2.Helpers == nil || len(got2.Helpers.Panel) != 2 {
				t.Fatalf("surviving sibling after %s ran blind: %+v", mode, got2.Helpers)
			}
		})
	}
}

// WP-2398: sibling panel deferral is bounded so a slow multi-hour primary never
// deadlocks a fallback reviewer, and when the bound expires (or when the
// primary already ran past the bound before the sibling was queued) the sibling
// claims WITH its full panel intact — never stripped. Siblings without a panel
// neither defer nor are deferred.
func TestSiblingPanelDeferralIsBoundedAndNeverStrips(t *testing.T) {
	t.Run("expires after defer window with full panel intact", func(t *testing.T) {
		fx := newHelperFixture(t)
		r := fx.runner(fx.admin, "devhost", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}}
			r.Features = []string{FeatureAudit}
		})
		first := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:62:sonnet', 'running')`)
		second := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:62', 'running')`)
		in, _ := json.Marshal(AgentJob{CLI: "cursor", Prompt: "audit", Repo: "https://x.test/a/b.git",
			Helpers: &AuditHelpers{Panel: []PanelCheck{{Name: "goals"}}, CLI: "cursor", Model: "m"}})
		j1 := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: first})
		j2 := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: second})
		fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, j1.ID, first)
		fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, j2.ID, second)

		zero := 0.0
		if w1 := fx.poll(fx.admin, r, RunnerPoll{Wait: &zero}); w1.Job == nil || w1.Job.ID != j1.ID {
			t.Fatalf("first claim = %+v", w1.Job)
		}
		// Still deferred just before the window elapses.
		fx.pass(siblingPanelDeferWindow - time.Minute)
		if wMid := fx.poll(fx.admin, r, RunnerPoll{Wait: &zero}); wMid.Job != nil {
			t.Fatalf("claimed before defer window elapsed: %+v", wMid.Job)
		}
		// Once the window elapses, j2 claims WITH its full panel intact (never stripped).
		fx.pass(time.Minute)
		w2 := fx.poll(fx.admin, r, RunnerPoll{Wait: &zero})
		if w2.Job == nil || w2.Job.ID != j2.ID {
			t.Fatalf("poll after defer window = %+v, want job %d", w2.Job, j2.ID)
		}
		var got2 AgentJob
		if err := json.Unmarshal(w2.Job.Input, &got2); err != nil {
			t.Fatal(err)
		}
		if got2.Helpers == nil || len(got2.Helpers.Panel) != 1 || got2.Helpers.Panel[0].Name != "goals" {
			t.Fatalf("after defer window sibling ran blind: %+v", got2.Helpers)
		}
	})

	t.Run("late fallback sibling after long-running primary claims immediately with panel", func(t *testing.T) {
		fx := newHelperFixture(t)
		r := fx.runner(fx.admin, "devhost", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}}
			r.Features = []string{FeatureAudit}
		})
		first := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:63', 'running')`)
		second := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:63:sonnet', 'running')`)
		in, _ := json.Marshal(AgentJob{CLI: "cursor", Prompt: "audit", Repo: "https://x.test/a/b.git",
			Helpers: &AuditHelpers{Panel: []PanelCheck{{Name: "goals"}}, CLI: "cursor", Model: "m"}})
		j1 := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: first})
		fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, j1.ID, first)

		zero := 0.0
		if w1 := fx.poll(fx.admin, r, RunnerPoll{Wait: &zero}); w1.Job == nil || w1.Job.ID != j1.ID {
			t.Fatalf("first claim = %+v", w1.Job)
		}
		// Primary runs past reviewAuditPatience (60m) before :sonnet is queued.
		fx.pass(reviewAuditPatience)
		j2 := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: second})
		fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, j2.ID, second)

		w2 := fx.poll(fx.admin, r, RunnerPoll{Wait: &zero})
		if w2.Job == nil || w2.Job.ID != j2.ID {
			t.Fatalf("late fallback sibling = %+v, want immediate claim of job %d", w2.Job, j2.ID)
		}
		var got2 AgentJob
		if err := json.Unmarshal(w2.Job.Input, &got2); err != nil {
			t.Fatal(err)
		}
		if got2.Helpers == nil || len(got2.Helpers.Panel) != 1 {
			t.Fatalf("late fallback sibling lost its panel: %+v", got2.Helpers)
		}
	})

	t.Run("panel-less sibling neither defers nor is deferred", func(t *testing.T) {
		fx := newHelperFixture(t)
		r := fx.runner(fx.admin, "devhost", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}}
			r.Features = []string{FeatureAudit}
		})
		primary := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:64', 'running')`)
		sonnet := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:64:sonnet', 'running')`)
		council := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:64:family:gemini', 'running')`)
		noPanelIn, _ := json.Marshal(AgentJob{CLI: "cursor", Prompt: "audit", Repo: "https://x.test/a/b.git",
			Helpers: &AuditHelpers{Verify: true, CLI: "cursor", Model: "m"}})
		withPanelIn, _ := json.Marshal(AgentJob{CLI: "cursor", Prompt: "audit", Repo: "https://x.test/a/b.git",
			Helpers: &AuditHelpers{Panel: []PanelCheck{{Name: "goals"}}, Verify: true, CLI: "cursor", Model: "m"}})
		jPrimary := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: noPanelIn, Source: auditSource, SourceID: primary})
		jSonnet := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: withPanelIn, Source: auditSource, SourceID: sonnet})
		jCouncil := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: noPanelIn, Source: auditSource, SourceID: council})
		fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, jPrimary.ID, primary)
		fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, jSonnet.ID, sonnet)
		fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, jCouncil.ID, council)

		zero := 0.0
		// Primary without panel claims first, does NOT defer Sonnet (which owns the panel).
		if w1 := fx.poll(fx.admin, r, RunnerPoll{Wait: &zero}); w1.Job == nil || w1.Job.ID != jPrimary.ID {
			t.Fatalf("first claim = %+v", w1.Job)
		}
		w2 := fx.poll(fx.admin, r, RunnerPoll{Wait: &zero})
		if w2.Job == nil || w2.Job.ID != jSonnet.ID {
			t.Fatalf("sonnet blocked by panel-less primary: %+v", w2.Job)
		}
		var gotSonnet AgentJob
		if err := json.Unmarshal(w2.Job.Input, &gotSonnet); err != nil {
			t.Fatal(err)
		}
		if gotSonnet.Helpers == nil || len(gotSonnet.Helpers.Panel) != 1 {
			t.Fatalf("sonnet lost panel: %+v", gotSonnet.Helpers)
		}
		// Council sibling (no panel) is NOT deferred even while Sonnet's panel is running.
		if w3 := fx.poll(fx.admin, r, RunnerPoll{Wait: &zero}); w3.Job == nil || w3.Job.ID != jCouncil.ID {
			t.Fatalf("panel-less council sibling was deferred: %+v", w3.Job)
		}
	})

	t.Run("held poll wakes immediately when panel owner ends without helper runs", func(t *testing.T) {
		for _, mode := range []string{"finish_failed", "check_runners_expired", "runner_seen_lost"} {
			t.Run(mode, func(t *testing.T) {
				fx := newHelperFixture(t)
				r := fx.runner(fx.admin, "devhost", func(r *RunnerRegistration) {
					r.CLIs = []RunnerCLI{{Name: "cursor"}}
					r.Features = []string{FeatureAudit}
				})
				r2 := fx.runner(fx.admin, "devhost2", func(r *RunnerRegistration) {
					r.CLIs = []RunnerCLI{{Name: "cursor"}}
					r.Features = []string{FeatureAudit}
				})
				first := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:65', 'running')`)
				second := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:65:sonnet', 'running')`)
				in, _ := json.Marshal(AgentJob{CLI: "cursor", Prompt: "audit", Repo: "https://x.test/a/b.git",
					Helpers: &AuditHelpers{Panel: []PanelCheck{{Name: "goals"}}, CLI: "cursor", Model: "m"}})
				j1 := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: first, Timeout: 60})
				j2 := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: second})
				fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, j1.ID, first)
				fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, j2.ID, second)

				zero := 0.0
				if w1 := fx.poll(fx.admin, r, RunnerPoll{Wait: &zero}); w1.Job == nil || w1.Job.ID != j1.ID {
					t.Fatalf("first claim = %+v", w1.Job)
				}
				waitSecs := 5.0
				doneCh := make(chan *RunnerWork, 1)
				go func() {
					doneCh <- fx.poll(fx.admin, r2, RunnerPoll{Wait: &waitSecs})
				}()
				// Wait deterministically for the poll goroutine to enter select on wake.
				deadline := time.Now().Add(2 * time.Second)
				for {
					fx.s.runners.mu.Lock()
					waiting := fx.s.runners.wake != nil
					fx.s.runners.mu.Unlock()
					if waiting {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("polling goroutine never registered wake channel")
					}
					time.Sleep(5 * time.Millisecond)
				}
				switch mode {
				case "finish_failed":
					if _, err := fx.s.FinishRunnerJob(fx.ctx, fx.admin, j1.ID, RunnerFinish{State: "failed", Error: "boom"}); err != nil {
						t.Fatal(err)
					}
				case "check_runners_expired":
					fx.pass(time.Minute + runnerExpireAfter + time.Second)
					fx.s.CheckRunners(fx.ctx)
				case "runner_seen_lost":
					fx.pass(runnerLostGrace + time.Second)
					if err := fx.s.runnerSeen(fx.ctx, fx.admin, r, RunnerPoll{Runner: r.ID, Running: []int64{}}); err != nil {
						t.Fatal(err)
					}
				}
				select {
				case w := <-doneCh:
					if w.Job == nil || w.Job.ID != j2.ID {
						t.Fatalf("woken poll (%s) = %+v, want job %d", mode, w.Job, j2.ID)
					}
					var got AgentJob
					if err := json.Unmarshal(w.Job.Input, &got); err != nil {
						t.Fatal(err)
					}
					if got.Helpers == nil || len(got.Helpers.Panel) != 1 {
						t.Fatalf("woken sibling (%s) lost panel: %+v", mode, got.Helpers)
					}
				case <-time.After(2 * time.Second):
					t.Fatalf("held poll did not wake promptly after %s", mode)
				}
			})
		}
	})

	t.Run("queued sibling older than defer window claims even when panel owner is freshly started", func(t *testing.T) {
		fx := newHelperFixture(t)
		r := fx.runner(fx.admin, "devhost", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}}
			r.Features = []string{FeatureAudit}
		})
		first := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:68', 'running')`)
		second := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:68:other', 'running')`)
		in, _ := json.Marshal(AgentJob{CLI: "cursor", Prompt: "audit", Repo: "https://x.test/a/b.git",
			Helpers: &AuditHelpers{Panel: []PanelCheck{{Name: "goals"}}, CLI: "cursor", Model: "m"}})
		j1 := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: first})
		j2 := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: second})
		fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, j1.ID, first)
		fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, j2.ID, second)

		// Both queued at t=0; neither claimed until t=15m when j1 claims freshly.
		fx.pass(siblingPanelDeferWindow)
		zero := 0.0
		if w1 := fx.poll(fx.admin, r, RunnerPoll{Wait: &zero}); w1.Job == nil || w1.Job.ID != j1.ID {
			t.Fatalf("first claim = %+v", w1.Job)
		}
		// j2 has already waited siblingPanelDeferWindow since creation, so it
		// claims immediately with its panel intact (never hitting auditRunnerWait).
		w2 := fx.poll(fx.admin, r, RunnerPoll{Wait: &zero})
		if w2.Job == nil || w2.Job.ID != j2.ID {
			t.Fatalf("old queued sibling = %+v, want immediate claim of job %d", w2.Job, j2.ID)
		}
		var got2 AgentJob
		if err := json.Unmarshal(w2.Job.Input, &got2); err != nil {
			t.Fatal(err)
		}
		if got2.Helpers == nil || len(got2.Helpers.Panel) != 1 {
			t.Fatalf("old queued sibling lost panel: %+v", got2.Helpers)
		}
	})

	t.Run("malformed json in sibling input does not error deferral queries", func(t *testing.T) {
		fx := newHelperFixture(t)
		r := fx.runner(fx.admin, "devhost", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}}
			r.Features = []string{FeatureAudit}
		})
		first := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:69', 'running')`)
		second := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:69:sonnet', 'running')`)
		badJobID := fx.exec(`INSERT INTO runner_jobs(owner_id, kind, title, state, input, timeout, source, source_id, created_at, started_at)
			VALUES (?, ?, 'bad', 'running', 'not-valid-json', 600, ?, ?, ?, ?)`, fx.admin.User.ID, JobAudit, auditSource, first, fx.s.nowMS(), fx.s.nowMS())
		fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, badJobID, first)
		in, _ := json.Marshal(AgentJob{CLI: "cursor", Prompt: "audit", Repo: "https://x.test/a/b.git",
			Helpers: &AuditHelpers{Panel: []PanelCheck{{Name: "goals"}}, CLI: "cursor", Model: "m"}})
		j2 := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: second})
		fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, j2.ID, second)

		d := fx.s.panelDeferralsQ(fx.s.db.R)
		if d.defers(fx.ctx, j2.ID) || len(d.holds) != 0 {
			t.Fatalf("panel deferrals beside malformed json = %v, want none held", d.holds)
		}
		zero := 0.0
		w := fx.poll(fx.admin, r, RunnerPoll{Wait: &zero})
		if w.Job == nil || w.Job.ID != j2.ID {
			t.Fatalf("poll with malformed sibling = %+v, want job %d", w.Job, j2.ID)
		}
	})

	t.Run("claimable skips more than 10 deferred siblings without starving later claimable jobs", func(t *testing.T) {
		fx := newHelperFixture(t)
		r := fx.runner(fx.admin, "devhost", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}}
			r.Features = []string{FeatureAudit}
		})
		in, _ := json.Marshal(AgentJob{CLI: "cursor", Prompt: "audit", Repo: "https://x.test/a/b.git",
			Helpers: &AuditHelpers{Panel: []PanelCheck{{Name: "goals"}}, CLI: "cursor", Model: "m"}})
		// Create 12 rounds where each round's primary is already running with a
		// panel and its :sonnet sibling is queued (all 12 deferred).
		for i := range 12 {
			round := 100 + i
			prim := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, ?, 'running')`, fmt.Sprintf("review-round:%d", round))
			sib := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, ?, 'running')`, fmt.Sprintf("review-round:%d:sonnet", round))
			jPrim := fx.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, state, input, timeout, source, source_id, created_at, started_at) VALUES (?, ?, 'prim', 'cursor', 'running', ?, 600, ?, ?, ?, ?)`,
				fx.admin.User.ID, JobAudit, string(in), auditSource, prim, fx.s.nowMS(), fx.s.nowMS())
			fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, jPrim, prim)
			jSib := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: sib})
			fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, jSib.ID, sib)
		}
		// Queue a 13th independent audit behind the 12 deferred siblings: it
		// must NOT be hidden by the 10-candidate cap.
		readyAudit := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:200', 'running')`)
		jReady := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: readyAudit})
		fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, jReady.ID, readyAudit)

		zero := 0.0
		w := fx.poll(fx.admin, r, RunnerPoll{Wait: &zero})
		if w.Job == nil || w.Job.ID != jReady.ID {
			t.Fatalf("poll behind 12 deferred siblings = %+v, want ready job %d", w.Job, jReady.ID)
		}
	})
}

// WP-2398: deterministically force two runners past claimable() before either
// writes so the second runner hits the in-transaction deferral guard on attempt
// 0 and retries on attempt 1 to claim lower-tier unrelated work instead of
// claiming the sibling blind or returning nil.
func TestConcurrentPollRaceDoesNotClaimBlindSibling(t *testing.T) {
	fx := newHelperFixture(t)
	r1 := fx.runner(fx.admin, "host1", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}}
		r.Features = []string{FeatureAudit}
	})
	r2 := fx.runner(fx.admin, "host2", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}}
		r.Features = []string{FeatureAudit}
	})
	// Put j1 and j2 in the PR-audit tier (higher than standalone audit jOther)
	// so attempt 0 selects [j1, j2], r1 claims j1 inside s.write(), r2 hits
	// the in-tx deferral guard on j2, and r2 retries attempt 1 to fall through
	// to jOther.
	prID := fx.exec(`INSERT INTO pull_requests(forge_id, repo, number, title, state, head_ref, head_sha, base_ref, url, created_at, updated_at) VALUES (0, 'me/app', 1, 'PR', 'open', 'feat', 'aaa', 'main', 'https://x.test/1', 1, 1)`)
	first := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, pr_id, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', ?, 0, 1, 'review-round:67:sonnet', 'running')`, prID)
	second := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, pr_id, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', ?, 0, 1, 'review-round:67', 'running')`, prID)
	other := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:68', 'running')`)
	in, _ := json.Marshal(AgentJob{CLI: "cursor", Prompt: "audit", Repo: "https://x.test/a/b.git",
		Helpers: &AuditHelpers{Panel: []PanelCheck{{Name: "goals"}}, CLI: "cursor", Model: "m"}})
	j1 := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: first})
	j2 := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: second})
	jOther := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: other})
	fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, j1.ID, first)
	fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, j2.ID, second)
	fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, jOther.ID, other)

	// Barrier: force both pollers to finish claimable() on attempt 0 before
	// either enters s.write(), guaranteeing the second poller exercises the
	// in-transaction deferral guard and attempt-1 retry.
	reached := make(chan struct{}, 2)
	release := make(chan struct{})
	fx.s.runners.claimBeforeWrite = func(attempt int) {
		if attempt == 0 {
			reached <- struct{}{}
			<-release
		}
	}
	defer func() { fx.s.runners.claimBeforeWrite = nil }()

	zero := 0.0
	resCh := make(chan *RunnerClaim, 2)
	for _, r := range []*Runner{r1, r2} {
		go func(runner *Runner) {
			w := fx.poll(fx.admin, runner, RunnerPoll{Wait: &zero})
			resCh <- w.Job
		}(r)
	}
	<-reached
	<-reached
	close(release)

	claimedIDs := map[int64]*RunnerClaim{}
	for range 2 {
		c := <-resCh
		if c == nil {
			t.Fatal("expected second poller to retry attempt 1 and claim jOther, got nil")
		}
		claimedIDs[c.ID] = c
	}
	if _, gotJ2 := claimedIDs[j2.ID]; gotJ2 {
		t.Fatalf("second poller claimed deferred sibling j2 (%d) despite in-tx guard: %+v", j2.ID, claimedIDs)
	}
	if _, gotJ1 := claimedIDs[j1.ID]; !gotJ1 {
		t.Fatalf("expected j1 (%d) to be claimed, got %+v", j1.ID, claimedIDs)
	}
	if _, gotOther := claimedIDs[jOther.ID]; !gotOther {
		t.Fatalf("expected attempt-1 retry to claim lower-tier jOther (%d), got %+v", jOther.ID, claimedIDs)
	}
	var got AgentJob
	if err := json.Unmarshal(claimedIDs[j1.ID].Input, &got); err != nil {
		t.Fatal(err)
	}
	if got.Helpers == nil || len(got.Helpers.Panel) != 1 {
		t.Fatalf("winning sibling lost panel: %+v", got.Helpers)
	}
	for _, id := range []int64{j1.ID, j2.ID} {
		var dbInput string
		if err := fx.s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE id = ?`, id).Scan(&dbInput); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(dbInput, `"panel"`) {
			t.Fatalf("job %d input stripped in SQLite: %s", id, dbInput)
		}
	}
}

// Pillar D (WP-1520, WP-2021): cross-check duplicate leads in checks-only
// delivery are merged instead of repeated.
func TestPanelProblemsTextDeduplicatesCrossCheckLeads(t *testing.T) {
	runs := []AuditHelperRun{
		{Check: "goals", State: "done", Leads: []PanelLead{{
			ID: "goals.1", Title: "Missing nil check on session", Severity: "medium",
			Path: "internal/core/auth.go", Line: 42,
			Problem: "Token validation dereferences session pointer without checking for nil.", Confirmed: true,
		}}},
		{Check: "security", State: "done", Leads: []PanelLead{{
			ID: "security.1", Title: "Nil pointer dereference on session", Severity: "high",
			Path: "./internal/core/auth.go", Line: 45,
			Problem: "Token validation dereferences session pointer without checking for nil, causing a panic on expired token.", Confirmed: true,
			Evidence: "internal/core/auth.go:45 uses s.User directly",
		}}},
		{Check: "tests", State: "done", Leads: []PanelLead{{
			ID: "tests.1", Title: "Different file issue", Severity: "low",
			Path: "internal/core/other.go", Line: 10,
			Problem: "Test helper ignores write error.", Confirmed: true,
		}}},
	}
	text, n := panelProblemsText(runs, 19)
	if n != 2 {
		t.Fatalf("n = %d, want 2 after deduplicating cross-check overlap:\n%s", n, text)
	}
	if !strings.Contains(text, "[goals, security]") || !strings.Contains(text, "high") || !strings.Contains(text, "Evidence:") {
		t.Errorf("merged entry missing combined checks, higher severity, or evidence:\n%s", text)
	}
}

// Pillar D (WP-1358, WP-2021): a late FinishRunnerJob on a server-cancelled
// audit job still saves completed Haiku helper runs for reuse by retries.
func TestCancelledAuditPreservesLateHelperRuns(t *testing.T) {
	fx := newHelperFixture(t)
	r := fx.runner(fx.admin, "devhost", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}}
		r.Features = []string{FeatureAudit}
	})
	auditID := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:66:sonnet', 'running')`)
	in, _ := json.Marshal(AgentJob{CLI: "cursor", Prompt: "audit", Repo: "https://x.test/a/b.git"})
	j := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: auditID})
	w := fx.poll(fx.admin, r, RunnerPoll{})
	if w.Job == nil || w.Job.ID != j.ID {
		t.Fatalf("claim = %+v", w.Job)
	}
	// Server marks the job cancelled immediately (as CancelAudit / offline cancel does).
	fx.exec(`UPDATE runner_jobs SET state = 'cancelled', finished_at = 2, error = 'cancelled by server' WHERE id = ?`, j.ID)

	// Runner reports back late with completed Haiku helper runs.
	resJSON, _ := json.Marshal(map[string]any{
		"helpers": []AuditHelperRun{{
			Check: "goals", State: "done", From: "aaaaaaa", To: "bbbbbbb", CostUSD: 0.02,
			Leads: []PanelLead{{ID: "goals.1", Title: "Bug", Severity: "high", Confirmed: true, Problem: "p"}},
		}},
	})
	st, err := fx.s.FinishRunnerJob(fx.ctx, fx.admin, j.ID, RunnerFinish{State: "cancelled", Result: resJSON})
	if err != nil {
		t.Fatal(err)
	}
	if st != "cancelled" {
		t.Fatalf("state = %q, want cancelled", st)
	}
	prior := fx.s.priorPanel(fx.ctx, auditID)
	if len(prior) != 1 || prior[0].Check != "goals" || len(prior[0].Leads) != 1 || !prior[0].Leads[0].Confirmed {
		t.Fatalf("prior = %+v, want saved helper run from cancelled job", prior)
	}

	// Calling FinishRunnerJob again on the same cancelled job must be idempotent
	// (no duplicate audit_helper_runs rows or doubled cost_usd).
	if _, err := fx.s.FinishRunnerJob(fx.ctx, fx.admin, j.ID, RunnerFinish{State: "cancelled", Result: resJSON}); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := fx.s.db.R.QueryRow(`SELECT COUNT(*) FROM audit_helper_runs WHERE audit_id = ?`, auditID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("duplicate FinishRunnerJob inserted %d audit_helper_runs rows, want 1", count)
	}
}

// Pillar E (WP-2021): non-Claude harnesses (Antigravity, Codex, OpenCode,
// Gemini CLI) auto-register a CLI-polled session and go through pre-PR
// adversarial review without needing a local tmux FeatureAutopilotReview
// runner, receiving findings via AwaitShipNews.
func TestCLIPolledSessionGetsAdversarialReviewWithoutTmux(t *testing.T) {
	a, _, g := firstEnv(t)
	// Remove the local tmux runner on box; keep ONLY the remote auditbox runner
	// (FeatureAudit, no FeatureAutopilot / FeatureAutopilotReview).
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "antigravity-thr_42", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid
	// Calling EnsureCLISession again returns the same session id.
	if sid2 := a.s.EnsureCLISession(a.ctx, ag, "antigravity-thr_42", "laptop", "antigravity", "/work/app"); sid2 != sid {
		t.Fatalf("EnsureCLISession returned %d, want %d", sid2, sid)
	}

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Non-Claude review test", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}

	// wp ship from Antigravity must HOLD for adversarial review (not bypass it).
	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-ag-branch", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Held == "" || res.Pull != nil {
		t.Fatalf("expected ship to be held for adversarial review, got res=%+v", res)
	}
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("PR opened before adversarial review: %+v", created)
	}

	// Advancing autopilot queues the audit on auditbox even with no tmux runner
	// and without a Claude Stop hook.
	a.tick(time.Second)
	var auditID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE 'review-round:%' ORDER BY id DESC LIMIT 1`).Scan(&auditID); err != nil {
		t.Fatalf("expected review audit to be queued for CLI-polled session: %v", err)
	}

	// Finish the audit with one finding, then advance step: findings must be
	// delivered as a review:<round> session message (not a tmux JobAutopilot)
	// and immediately returned by AwaitShipNews.
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1 issue', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 1, 'Race condition on cache write', 'internal/core/cache.go', 88, 'high', 'Map written without lock.')`, auditID); err != nil {
		t.Fatal(err)
	}
	a.tick(reviewAuditRecheck + time.Second)
	if len(a.jobs) != 0 {
		t.Fatalf("unexpected tmux autopilot jobs queued for CLI-polled session: %+v", a.jobs)
	}
	news, err := a.s.AwaitShipNews(a.ctx, ag, "antigravity-thr_42", "laptop", task.Key, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if news.Outcome != ShipNewsFindings || !strings.Contains(news.Text, "Race condition on cache write") || len(news.IDs) == 0 {
		t.Fatalf("AwaitShipNews = %+v, want ShipNewsFindings with finding text", news)
	}
	if err := a.s.AckShipNews(a.ctx, ag, "antigravity-thr_42", "laptop", task.Key, news.IDs); err != nil {
		t.Fatal(err)
	}

	// Ticking autopilot past reviewAuditRecheck (2m) while the CLI-polled agent
	// is still addressing findings must keep the round Running and NOT fail or
	// ship the PR unreviewed.
	a.tick(reviewAuditRecheck + time.Minute)
	a.tick(10 * time.Minute)
	var roundState string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&roundState); err != nil {
		t.Fatal(err)
	}
	if roundState != RoundRunning {
		t.Fatalf("after 13m of CLI-polled work, round state = %q, want %q", roundState, RoundRunning)
	}
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("PR opened unreviewed while CLI-polled session was addressing findings: %+v", created)
	}

	// EnsureCLISession must refresh last_seen_at after the 5m cache TTL so long-running
	// non-Claude sessions never decay to idle/ended.
	var beforeSeen int64
	if err := a.s.db.R.QueryRow(`SELECT last_seen_at FROM agent_sessions WHERE id = ?`, sid).Scan(&beforeSeen); err != nil {
		t.Fatal(err)
	}
	gotSID := a.s.EnsureCLISession(a.ctx, ag, "antigravity-thr_42", "laptop", "antigravity", "/repo")
	if gotSID != sid {
		t.Fatalf("EnsureCLISession refresh returned %d, want %d", gotSID, sid)
	}
	var afterSeen int64
	if err := a.s.db.R.QueryRow(`SELECT last_seen_at FROM agent_sessions WHERE id = ?`, sid).Scan(&afterSeen); err != nil {
		t.Fatal(err)
	}
	if afterSeen <= beforeSeen {
		t.Fatalf("EnsureCLISession did not refresh last_seen_at: before=%d after=%d", beforeSeen, afterSeen)
	}

	// hasOnlineAuditRunner must reject a gateway-only runner lacking FeatureAudit.
	if _, err := a.s.db.W.Exec(`UPDATE runners SET features = '["gateway_audit"]' WHERE name = 'auditbox'`); err != nil {
		t.Fatal(err)
	}
	if a.s.hasOnlineAuditRunner(a.ctx, a.admin.User.ID) {
		t.Fatalf("hasOnlineAuditRunner admitted gateway-only runner without FeatureAudit")
	}
}

// isActiveCapNotice reports whether msg is the 64-active-in-30m refusal, not
// the daily creation-cap one, which also speaks of a CLI session limit.
func isActiveCapNotice(msg string) bool {
	return strings.Contains(msg, "active CLI session limit") && strings.Contains(msg, "64 active in 30m")
}

// WP-2191: when EnsureCLISession returns 0 because the 64-active-session/30m
// cap is hit, gateForBranch / OpenPullRequest must not silently bypass pre-PR
// review with an empty notice as if the caller were a human.
func TestEnsureCLISessionCapWarnsInsteadOfSilentBypass(t *testing.T) {
	a, _, _ := firstEnv(t)
	now := a.s.nowMS()
	for i := range maxActiveCLISessionsPerUser {
		if _, err := a.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, cwd, state, started_at, last_seen_at, kind)
			VALUES (?, 'laptop', ?, 'antigravity', 'google/antigravity', '/work/app', 'working', ?, ?, 'yours')`,
			a.admin.User.ID, fmt.Sprintf("ag-cap-%d", i), now, now); err != nil {
			t.Fatal(err)
		}
	}
	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Cap bypass regression", Agent: "google/antigravity"})
	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	if sid := a.s.EnsureCLISession(a.ctx, ag, "ag-over-cap", "laptop", "antigravity", "/work/app"); sid != 0 {
		t.Fatalf("expected EnsureCLISession to hit cap and return 0, got %d", sid)
	}

	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cap-branch", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !isActiveCapNotice(res.Notice) {
		t.Fatalf("OpenPullRequest silently bypassed review on CLI session cap: res=%+v", res)
	}
	var noteCount int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM work_log WHERE issue_id = ? AND kind = 'note' AND body LIKE '%adversarial review%'`, task.ID).Scan(&noteCount); err != nil {
		t.Fatal(err)
	}
	if noteCount == 0 {
		t.Fatal("expected unreviewed warning note to be recorded in task work_log")
	}

	// Explicit ShipReview also reports the CLI session limit instead of "this isn't an agent session".
	res2, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cap-branch-2", Title: "Explicit review cap", Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipReview, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !isActiveCapNotice(res2.Notice) {
		t.Fatalf("ShipReview on CLI session cap did not report session limit: res=%+v", res2)
	}
}

// WP-2242: idle/stale non-Claude CLI sessions within 24h (either quiet for >=
// sessionIdleAfter [30m] or stopped into state='idle') must NOT count against
// maxActiveCLISessionsPerUser, while genuinely active (working/waiting within
// 30m) non-Claude sessions still enforce the 64-session concurrency bound.
func TestEnsureCLISessionExcludesIdleAndStaleNonClaudeSessions(t *testing.T) {
	a, _, g := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	now := a.s.now()
	nowMS := now.UnixMilli()
	staleAtBoundaryMS := now.Add(-sessionIdleAfter).UnixMilli()
	staleWithin24hMS := now.Add(-45 * time.Minute).UnixMilli()
	recentMS := now.Add(-2 * time.Minute).UnixMilli()

	// 1. Seed >64 stale non-Claude sessions within 24h (ended_at IS NULL,
	// state='working', last_seen_at <= now - sessionIdleAfter), including one
	// right at the exact 30m boundary.
	for i := range maxActiveCLISessionsPerUser + 6 {
		seen := staleWithin24hMS
		if i == 0 {
			seen = staleAtBoundaryMS
		}
		if _, err := a.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, cwd, state, started_at, last_seen_at, kind)
			VALUES (?, 'runner1', ?, 'antigravity', 'google/antigravity', '/work/app', 'working', ?, ?, 'yours')`,
			a.admin.User.ID, fmt.Sprintf("ag-stale-%d", i), seen-60_000, seen); err != nil {
			t.Fatal(err)
		}
	}

	// 2. Also seed >64 recently stopped (state='idle', ended_at IS NULL,
	// last_seen_at within 30m) non-Claude sessions via SessionHook (Stop) and DB
	// rows, plus ended and Claude sessions.
	hookActor := agentActor(a.admin, "google/antigravity")
	for i := range 5 {
		cid := fmt.Sprintf("ag-hook-stopped-%d", i)
		if _, err := a.s.SessionHook(a.ctx, hookActor, []HookEvent{
			{Event: "SessionStart", SessionID: cid, Machine: "runner1", CLI: "antigravity", Cwd: "/work/app", At: recentMS - 5000},
			{Event: "Stop", SessionID: cid, Machine: "runner1", CLI: "antigravity", Cwd: "/work/app", At: recentMS},
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range maxActiveCLISessionsPerUser {
		if _, err := a.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, cwd, state, started_at, last_seen_at, kind)
			VALUES (?, 'runner1', ?, 'antigravity', 'google/antigravity', '/work/app', 'idle', ?, ?, 'yours')`,
			a.admin.User.ID, fmt.Sprintf("ag-idle-%d", i), recentMS-60_000, recentMS); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 10 {
		if _, err := a.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, cwd, state, started_at, last_seen_at, kind)
			VALUES (?, 'runner1', ?, 'claude', 'anthropic/claude-code', '/work/app', 'working', ?, ?, 'yours')`,
			a.admin.User.ID, fmt.Sprintf("claude-active-%d", i), nowMS, nowMS); err != nil {
			t.Fatal(err)
		}
	}

	// A new Antigravity session must register cleanly and hold wp ship for
	// pre-PR adversarial review (not hit the 64-session cap).
	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-fresh-1", "runner1", "antigravity", "/work/app")
	if sid == 0 || ag.SessionErr != "" {
		t.Fatalf("EnsureCLISession blocked by idle/stale sessions: sid=%d err=%q", sid, ag.SessionErr)
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Ship with idle history", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-idle-cap-branch", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Held == "" || res.Pull != nil {
		t.Fatalf("expected ship to be held for adversarial review, got res=%+v", res)
	}
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("PR opened before adversarial review: %+v", created)
	}

	// 3. Genuinely active (working/waiting, last_seen_at > now - sessionIdleAfter)
	// non-Claude sessions must still enforce the 64-session cap. We already have
	// 1 active session ("ag-fresh-1"); add 63 more (mix of working and waiting,
	// including one 1ms inside the 30m window) to reach exactly 64.
	justActiveMS := now.Add(-sessionIdleAfter).UnixMilli() + 1
	for i := range maxActiveCLISessionsPerUser - 1 {
		state := SessionWorking
		seen := nowMS
		if i%2 == 1 {
			state = SessionWaiting
		}
		if i == 0 {
			seen = justActiveMS
		}
		if _, err := a.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, cwd, state, started_at, last_seen_at, kind)
			VALUES (?, 'runner1', ?, 'codex', 'openai/codex', '/work/app', ?, ?, ?, 'yours')`,
			a.admin.User.ID, fmt.Sprintf("codex-active-%d", i), state, seen, seen); err != nil {
			t.Fatal(err)
		}
	}

	// 65th genuinely active non-Claude session must be rejected.
	over := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	if got := a.s.EnsureCLISession(a.ctx, over, "ag-over-active-cap", "runner1", "antigravity", "/work/app"); got != 0 {
		t.Fatalf("expected 65th active non-Claude session to hit cap, got sid=%d", got)
	}
	if !isActiveCapNotice(over.SessionErr) {
		t.Fatalf("SessionErr = %q, want active session limit mentioning 30m", over.SessionErr)
	}

	// An already-registered session still refreshes even while at the 64-session
	// cap (after its 5m cache expires).
	a.setClock(now.Add(6 * time.Minute))
	if got := a.s.EnsureCLISession(a.ctx, ag, "ag-fresh-1", "runner1", "antigravity", "/work/app"); got != sid || ag.SessionErr != "" {
		t.Fatalf("existing session refresh at cap failed: got=%d want=%d err=%q", got, sid, ag.SessionErr)
	}

	// Once the 63 active sessions age past sessionIdleAfter (30m), new sessions
	// register again without any manual cleanup.
	a.setClock(now.Add(sessionIdleAfter + time.Minute))
	recovered := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	if got := a.s.EnsureCLISession(a.ctx, recovered, "ag-after-idle", "runner1", "antigravity", "/work/app"); got == 0 || recovered.SessionErr != "" {
		t.Fatalf("EnsureCLISession failed after active sessions went idle: got=%d err=%q", got, recovered.SessionErr)
	}
}

// WP-2242: idle rows must not be revived past the active cap, and rows
// registered from headers stay bounded per day even when every row goes idle,
// while sessions hooks created don't count against that bound.
func TestEnsureCLISessionRevivalAndDailyCreationBounds(t *testing.T) {
	a, _, _ := firstEnv(t)
	now := a.s.now()
	nowMS := now.UnixMilli()
	for i := range maxActiveCLISessionsPerUser {
		if _, err := a.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, cwd, state, started_at, last_seen_at, kind)
			VALUES (?, 'runner1', ?, 'codex', 'openai/codex', '/w', 'working', ?, ?, 'yours')`,
			a.admin.User.ID, fmt.Sprintf("active-%d", i), nowMS, nowMS); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, cwd, state, started_at, last_seen_at, kind)
		VALUES (?, 'runner1', 'idle-one', 'codex', 'openai/codex', '/w', 'idle', ?, ?, 'yours')`,
		a.admin.User.ID, nowMS, nowMS); err != nil {
		t.Fatal(err)
	}
	ag := &Actor{User: a.admin.User, Agent: "openai/codex"}
	if got := a.s.EnsureCLISession(a.ctx, ag, "idle-one", "runner1", "codex", "/w"); got != 0 || !isActiveCapNotice(ag.SessionErr) {
		t.Fatalf("revival past the cap: sid=%d err=%q, want 0 and session limit notice", got, ag.SessionErr)
	}
	var st string
	if err := a.s.db.W.QueryRow(`SELECT state FROM agent_sessions WHERE cli_id = 'idle-one'`).Scan(&st); err != nil {
		t.Fatal(err)
	}
	if st != "idle" {
		t.Fatalf("idle session revived past the cap: state=%q", st)
	}

	// A read (SessionForHeader) caches the idle row's id; a write right after
	// must still go through the cap, not reuse that lookup-only entry.
	if got := a.s.SessionForHeader(a.ctx, a.admin.User.ID, "idle-one", "runner1"); got == 0 {
		t.Fatal("SessionForHeader didn't find the idle row")
	}
	ag2 := &Actor{User: a.admin.User, Agent: "openai/codex"}
	if got := a.s.EnsureCLISession(a.ctx, ag2, "idle-one", "runner1", "codex", "/w"); got != 0 || !isActiveCapNotice(ag2.SessionErr) {
		t.Fatalf("write after a cached read skipped the cap: sid=%d err=%q", got, ag2.SessionErr)
	}

	// Below the cap the same idle row is revived and its id returned.
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = 'idle' WHERE cli_id = 'active-0'`); err != nil {
		t.Fatal(err)
	}
	ag3 := &Actor{User: a.admin.User, Agent: "openai/codex"}
	if got := a.s.EnsureCLISession(a.ctx, ag3, "idle-one", "runner1", "codex", "/w"); got == 0 || ag3.SessionErr != "" {
		t.Fatalf("revival under the cap: sid=%d err=%q", got, ag3.SessionErr)
	}
	if err := a.s.db.W.QueryRow(`SELECT state FROM agent_sessions WHERE cli_id = 'idle-one'`).Scan(&st); err != nil {
		t.Fatal(err)
	}
	if st != "working" {
		t.Fatalf("idle session under the cap not revived: state=%q", st)
	}

	// Daily creation bound: all rows idle, still no more than the daily limit
	// of header-registered rows. Rows hooks created are real sessions and
	// must not use it up (audit 3516.2): flood it with hook-made sessions.
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = 'idle'`); err != nil {
		t.Fatal(err)
	}
	hookActor := agentActor(a.admin, "openai/codex")
	for b := 0; b < maxCLISessionsCreatedPerDay; b += 200 {
		var evs []HookEvent
		for i := b; i < min(b+200, maxCLISessionsCreatedPerDay); i++ {
			evs = append(evs, HookEvent{Event: "SessionStart", SessionID: fmt.Sprintf("hook-%d", i), Machine: "runner1", CLI: "codex", Cwd: "/w"})
		}
		if _, err := a.s.SessionHook(a.ctx, hookActor, evs); err != nil {
			t.Fatal(err)
		}
	}
	// Let the hook sessions go stale so only the daily bound is in play.
	a.setClock(now.Add(sessionIdleAfter + time.Minute))
	fresh := &Actor{User: a.admin.User, Agent: "openai/codex"}
	if got := a.s.EnsureCLISession(a.ctx, fresh, "after-hook-flood", "runner1", "codex", "/w"); got == 0 || fresh.SessionErr != "" {
		t.Fatalf("hook-created rows used up the daily bound: sid=%d err=%q", got, fresh.SessionErr)
	}
	var viaHeader int
	if err := a.s.db.W.QueryRow(`SELECT via_header FROM agent_sessions WHERE cli_id = 'after-hook-flood'`).Scan(&viaHeader); err != nil {
		t.Fatal(err)
	}
	if viaHeader != 1 {
		t.Fatalf("header-registered row not marked: via_header=%d", viaHeader)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = 'idle'`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxCLISessionsCreatedPerDay-2; i++ {
		if _, err := a.s.db.W.Exec(`INSERT OR IGNORE INTO agent_sessions(user_id, machine, cli_id, cli, agent, cwd, state, started_at, last_seen_at, kind, via_header)
			VALUES (?, 'runner1', ?, 'codex', 'openai/codex', '/w', 'idle', ?, ?, 'yours', 1)`,
			a.admin.User.ID, fmt.Sprintf("bulk-%d", i), nowMS, nowMS); err != nil {
			t.Fatal(err)
		}
	}
	last := &Actor{User: a.admin.User, Agent: "openai/codex"}
	if got := a.s.EnsureCLISession(a.ctx, last, "last-one", "runner1", "codex", "/w"); got == 0 || last.SessionErr != "" {
		t.Fatalf("header registration under the daily bound refused: sid=%d err=%q", got, last.SessionErr)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = 'idle' WHERE cli_id = 'last-one'`); err != nil {
		t.Fatal(err)
	}
	over := &Actor{User: a.admin.User, Agent: "openai/codex"}
	if got := a.s.EnsureCLISession(a.ctx, over, "one-too-many", "runner1", "codex", "/w"); got != 0 || !strings.Contains(over.SessionErr, "1024 new sessions in 24h") {
		t.Fatalf("daily creation bound not enforced: sid=%d err=%q", got, over.SessionErr)
	}
}

// WP-2398 (audit #4609.1): whether a queued sibling defers depends only on its
// round, never on who owns the panel-holding job. When the running panel
// owner belongs to another owner, the poller's own queue has no running
// audit, and a check scoped to it would hand the deferred sibling to the
// claim, which the claim transaction then defers on both passes, idling the
// poll. The poll must fall through to lower-tier work instead, and jobsAhead
// must not count the deferred sibling.
func TestSiblingDeferralIgnoresPanelOwnersOwner(t *testing.T) {
	fx := newHelperFixture(t)
	r := fx.runner(fx.admin, "devhost", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}}
		r.Features = []string{FeatureAudit}
	})
	in, _ := json.Marshal(AgentJob{CLI: "cursor", Prompt: "audit", Repo: "https://x.test/a/b.git",
		Helpers: &AuditHelpers{Panel: []PanelCheck{{Name: "goals"}}, CLI: "cursor", Model: "m"}})
	prID := fx.exec(`INSERT INTO pull_requests(forge_id, repo, number, title, state, head_ref, head_sha, base_ref, url, created_at, updated_at) VALUES (0, 'me/app', 1, 'PR', 'open', 'feat', 'aaa', 'main', 'https://x.test/1', 1, 1)`)
	first := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, pr_id, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', ?, 0, 1, 'review-round:71', 'running')`, prID)
	second := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, pr_id, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', ?, 0, 1, 'review-round:71:sonnet', 'running')`, prID)
	other := fx.exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key, status) VALUES (0, 0, '', 'repo', 0, 1, 'review-round:72', 'running')`)
	jPrim := fx.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, state, input, timeout, source, source_id, created_at, started_at) VALUES (?, ?, 'prim', 'cursor', 'running', ?, 600, ?, ?, ?, ?)`,
		fx.admin.User.ID+1000, JobAudit, string(in), auditSource, first, fx.s.nowMS(), fx.s.nowMS())
	fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, jPrim, first)
	j2 := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: second})
	jOther := fx.enqueue(SystemActor(), RunnerJobInput{Kind: JobAudit, OwnerID: fx.admin.User.ID, Input: in, Source: auditSource, SourceID: other})
	fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, j2.ID, second)
	fx.exec(`UPDATE code_audits SET job_id = ? WHERE id = ?`, jOther.ID, other)

	info, err := fx.s.GetRunnerJob(fx.ctx, fx.admin, jOther.ID, -1)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(info.Waiting, "This job is next.") {
		t.Fatalf("lower-tier job waiting = %q, want the deferred sibling not counted ahead", info.Waiting)
	}
	zero := 0.0
	w := fx.poll(fx.admin, r, RunnerPoll{Wait: &zero})
	if w.Job == nil || w.Job.ID != jOther.ID {
		t.Fatalf("poll beside another owner's panel = %+v, want lower-tier job %d", w.Job, jOther.ID)
	}
	var state string
	if err := fx.s.db.R.QueryRow(`SELECT state FROM runner_jobs WHERE id = ?`, j2.ID).Scan(&state); err != nil || state != "queued" {
		t.Fatalf("deferred sibling state = %q (%v), want queued", state, err)
	}
}
