package core

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func allAgentJobs(t *testing.T, be *bsEnv) []int64 {
	t.Helper()
	rows, err := be.s.db.R.QueryContext(be.ctx, `SELECT id FROM runner_jobs WHERE kind = ? ORDER BY id`, JobAgent)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		out = append(out, id)
	}
	return out
}

func runnerJobState(t *testing.T, be *bsEnv, jobID int64) string {
	t.Helper()
	var st string
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT state FROM runner_jobs WHERE id = ?`, jobID).Scan(&st); err != nil {
		t.Fatal(err)
	}
	return st
}

// WP-2953: When an armed babysat PR hits CHURN HOLD after pre-churn Assessor
// rounds already exhausted the assessor cap (as on Jess/waypoint#882 and #943),
// Waypoint must dispatch a bounded one-shot architectural diagnosis round on
// the babysitter instead of resting silently — cap strictly to 1 attempt per
// churn escalation and escalate to a person if unresolved, while allowing 1
// fresh diagnosis if post-diagnosis churn re-trips a new escalation.
func TestChurnHoldAutoDispatchesOneShotDiagnosisWhenPreChurnAssessorsExhausted(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)

	start := be.clockNow().Add(-3 * time.Hour)
	seedJobHunt376Churn(t, be, pr, 4, start)

	// Seed babysitMaxAssessors (3) pre-churn Assessor rounds (ChurnHold: false)
	// so assessorBlockedFor would otherwise jump straight to rungPark.
	var preRounds []BabysitRound
	for i := 1; i <= babysitMaxAssessors; i++ {
		at := start.Add(time.Duration(i*15) * time.Minute)
		preRounds = append(preRounds, BabysitRound{
			N:        i,
			SHA:      "pre000" + string(rune('0'+i)) + "111",
			At:       at,
			EndedAt:  at.Add(5 * time.Minute),
			Assessor: true,
			To:       "runner",
			Outcome:  "pushed 1 commit",
			Pushed:   true,
			PushSHA:  pr.HeadSHA,
		})
	}
	rawRounds, _ := json.Marshal(preRounds)
	if _, err := be.s.db.W.ExecContext(be.ctx,
		`UPDATE babysits SET round = ?, round_sha = ?, head_sha = ?, rounds = ? WHERE pr_id = ? AND ended_at IS NULL`,
		babysitMaxAssessors, "pre0003111", pr.HeadSHA, string(rawRounds), pr.ID); err != nil {
		t.Fatal(err)
	}
	be.push(pr.HeadSHA)
	be.ci(pr.HeadSHA, CheckSuccess)

	be.s.CheckBabysits(be.ctx)
	be.s.Wait()

	jobs := be.jobs()
	if len(jobs) != 1 {
		b := be.babysit()
		t.Fatalf("expected 1 automatic one-shot diagnosis babysit job when pre-churn assessors exhausted, got %d (state=%q wait=%q allJobs=%v)",
			len(jobs), b.State, b.Wait, allAgentJobs(t, be))
	}
	b := be.babysit()
	if b.State != BabysitWorking || b.JobID != jobs[0] {
		t.Fatalf("expected babysit working on diagnosis job #%d, got state=%q job=%d wait=%q", jobs[0], b.State, b.JobID, b.Wait)
	}
	diagRound := lastRound(b)
	if diagRound == nil || !diagRound.Assessor || !diagRound.ChurnHold || !diagRound.ChurnDiagnose || diagRound.ChurnEpoch != 0 {
		t.Fatalf("expected first-class ChurnDiagnose round for epoch 0, got %+v", diagRound)
	}
	in := be.jobInput(jobs[0])
	for _, want := range []string{
		"ARCHITECTURAL CHURN ESCALATION",
		"internal/application/extract.go",
		"proseRE",
		"Chronological finding timeline",
		"wp pr diagnose 7",
	} {
		if !strings.Contains(in.Prompt, want) {
			t.Errorf("diagnosis prompt missing %q:\n%s", want, in.Prompt)
		}
	}

	// Repeated sweeps while the diagnosis round is queued/running must not duplicate it.
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()
	if got := len(allAgentJobs(t, be)); got != 1 {
		t.Fatalf("expected no duplicate diagnosis job while active, got %d", got)
	}

	// Finish the diagnosis round WITHOUT recording a diagnosis: must NOT loop,
	// and MUST escalate to BabysitNeedsPerson with a park request + notification (6955.8).
	be.finish(jobs[0], false)
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()
	if got := len(allAgentJobs(t, be)); got != 1 {
		b = be.babysit()
		t.Fatalf("expected strict 1-attempt cap per churn escalation (no loop), got %d jobs (state=%q wait=%q)", got, b.State, b.Wait)
	}
	b = be.babysit()
	if b.State != BabysitNeedsPerson {
		t.Fatalf("expected unresolved one-shot diagnosis to escalate to BabysitNeedsPerson, got state=%q wait=%q", b.State, b.Wait)
	}
	if n := openParkQuestions(t, be); n != 1 {
		t.Fatalf("expected 1 open escalation request for owner, got %d", n)
	}

	// Another sweep still never loops.
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()
	if got := len(allAgentJobs(t, be)); got != 1 || be.babysit().State != BabysitNeedsPerson {
		t.Fatalf("expected escalated PR to stay in needs_person with 1 job, got jobs=%d state=%q", len(allAgentJobs(t, be)), be.babysit().State)
	}

	// Recording a diagnosis clears epoch 0, lifts the escalation, and withdraws
	// the escalation request. Disarm temporarily so we can verify a fresh
	// post-diagnosis churn re-trip gets 1 new diagnosis attempt.
	be.disarm(pr.Number)
	if _, err := be.s.RecordPRDiagnosis(be.ctx, be.admin, pr.ID, PRDiagnosisInput{
		Verdict: "simplify",
		Summary: "Initial simplification plan.",
	}); err != nil {
		t.Fatalf("RecordPRDiagnosis: %v", err)
	}
	be.s.Wait()
	if n := openParkQuestions(t, be); n != 0 {
		t.Fatalf("expected escalation request withdrawn once diagnosis recorded, got %d open", n)
	}

	be.push("post004111")
	postStart := be.clockNow().Add(time.Minute)
	be.setClock(postStart.Add(30 * time.Minute))
	prevPost := "aaa0004111"
	for round := 1; round <= 4; round++ {
		sha := "bbb000" + string(rune('0'+round)) + "111"
		atFind := postStart.Add(time.Duration(round*5-2) * time.Minute)
		atPush := postStart.Add(time.Duration(round*5) * time.Minute)
		res, err := be.s.db.W.ExecContext(be.ctx,
			`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, pr_id, pr_number, title, status, model, owner_id, created_at, finished_at)
			 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			be.p.ID, be.f.ID, pr.Repo, "pr", prevPost, "main", pr.ID, pr.Number,
			"Post-diagnosis audit", AuditDone, "grok", be.admin.User.ID, atFind.UnixMilli(), atFind.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		aid, _ := res.LastInsertId()
		if _, err := be.s.db.W.ExecContext(be.ctx,
			`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state)
			 VALUES (?,?,?,?,?,?,?,?)`,
			aid, 1, "post-diagnosis regex finding", "internal/application/extract.go", 42, "low",
			"Another post-diagnosis phrasing edge case", "fixed"); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx,
			`INSERT OR IGNORE INTO pr_events(pr_id, kind, actor, bot, sha, ext_id, created_at) VALUES (?,?,?,?,?,?,?)`,
			pr.ID, "pushed", "agent", 0, sha, "pushed:"+sha, atPush.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		prevPost = sha
	}
	if _, err := be.s.db.W.ExecContext(be.ctx,
		`UPDATE pull_requests SET armed_at = ?, armed_by = ?, arm_declined = 0, ci_state = ?, ci_sha = ? WHERE id = ?`,
		be.clockNow().UnixMilli(), be.admin.User.ID, CIPassed, "post004111", pr.ID); err != nil {
		t.Fatal(err)
	}
	be.runnerOnline()
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()

	jobs = be.jobs()
	if len(jobs) != 2 {
		b = be.babysit()
		t.Fatalf("expected 1 new ChurnHold Assessor job for post-diagnosis re-trip (2 babysit jobs total), got %d (state=%q wait=%q)", len(jobs), b.State, b.Wait)
	}
	r2 := lastRound(be.babysit())
	if r2 == nil || !r2.Assessor || !r2.ChurnHold {
		t.Fatalf("expected round 2 for new churn epoch to be Assessor+ChurnHold, got %+v", r2)
	}
	be.finish(jobs[1], false)
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()
	if got := len(allAgentJobs(t, be)); got != 2 {
		t.Fatalf("expected second escalation also capped at 1 automatic diagnosis attempt, got %d total jobs", got)
	}
}

// WP-2953: A PR already resting on a pre-churn park dispatches 1 automatic
// architectural diagnosis round when CHURN HOLD is active rather than sitting
// stranded until RestUntil expires; stopping the babysitter (StopBabysit) must
// NEVER dispatch any job (6955.1).
func TestChurnHoldAutoDispatchesForRestingPRAndRespectsStoppedBabysit(t *testing.T) {
	t.Run("restingPR", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)

		start := be.clockNow().Add(-3 * time.Hour)
		seedJobHunt376Churn(t, be, pr, 4, start)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET ci_state = ?, ci_sha = ? WHERE id = ?`, CIPassed, pr.HeadSHA, pr.ID); err != nil {
			t.Fatal(err)
		}

		b := be.babysit()
		now := be.clockNow()
		b.Rounds = []BabysitRound{{
			N:         1,
			SHA:       pr.HeadSHA,
			At:        now.Add(-30 * time.Minute),
			Assessor:  true,
			ChurnHold: false, // pre-churn park
			Parked:    "pre-churn assessor round didn't settle it",
			ParkSHA:   pr.HeadSHA,
			RestedAt:  now.Add(-10 * time.Minute),
			RestUntil: now.Add(12 * time.Hour),
		}}
		b.Round = 1
		b.RoundSHA = pr.HeadSHA
		raw, _ := json.Marshal(b.Rounds)
		if err := be.s.setBabysit(be.ctx, b, map[string]any{
			"round": 1, "round_sha": pr.HeadSHA, "head_sha": pr.HeadSHA, "rounds": string(raw),
		}); err != nil {
			t.Fatal(err)
		}
		be.s.setState(be.ctx, b, pr, BabysitResting, restWaitText(&b.Rounds[0]))
		if len(allAgentJobs(t, be)) != 0 {
			t.Fatalf("setup should start with 0 jobs, got %d", len(allAgentJobs(t, be)))
		}

		be.s.CheckBabysits(be.ctx)
		be.s.Wait()

		jobs := be.jobs()
		if len(jobs) != 1 {
			b = be.babysit()
			t.Fatalf("expected resting PR entering CHURN HOLD to dispatch 1 diagnosis round immediately, got %d (state=%q wait=%q)", len(jobs), b.State, b.Wait)
		}
		r := lastRound(be.babysit())
		if r == nil || !r.ChurnDiagnose || !r.Assessor || !r.ChurnHold {
			t.Fatalf("expected ChurnDiagnose Assessor round, got %+v", r)
		}
		in := be.jobInput(jobs[0])
		if !strings.Contains(in.Prompt, "wp pr diagnose 7") || !strings.Contains(in.Prompt, "internal/application/extract.go") {
			t.Errorf("diagnosis prompt missing expected churn details:\n%s", in.Prompt)
		}
	})

	t.Run("stoppedBabysitNeverDispatches", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.openMine()
		if _, err := be.s.db.W.ExecContext(be.ctx,
			`UPDATE pull_requests SET armed_at = ?, armed_by = ?, arm_declined = 0 WHERE id = ?`,
			be.clockNow().UnixMilli(), be.admin.User.ID, pr.ID); err != nil {
			t.Fatal(err)
		}
		if b, _ := be.s.activeBabysit(be.ctx, be.s.db.R, pr.ID); b == nil {
			be.start(pr)
		}
		if _, err := be.s.StopBabysit(be.ctx, be.admin, pr.ID); err != nil {
			t.Fatalf("StopBabysit: %v", err)
		}
		be.s.Wait()
		seedJobHunt376Churn(t, be, pr, 4, be.clockNow().Add(-2*time.Hour))

		be.s.CheckBabysits(be.ctx)
		be.s.Wait()

		if got := len(allAgentJobs(t, be)); got != 0 {
			t.Fatalf("stopped babysitter must never dispatch an automatic diagnosis job (6955.1), got %d jobs", got)
		}
	})
}

// WP-2953 (6955.2, 6955.3, 6955.6, 6955.7, 6955.9): First-class babysit round
// guarantees for one-shot CHURN HOLD diagnosis:
//   - StopBabysit, disarm, and do-not-merge cancel an active/queued diagnosis job
//   - Protected-file held_patch results are preserved as HeldEdit (not discarded)
//   - Auto-merge stays blocked while the diagnosis round is still running even
//     after RecordPRDiagnosis is called mid-run
//   - Infra/usage-limit failures uncount the round so the single attempt is not
//     permanently burned
//   - Live-session and Stage-2 overlap push gating apply automatically
func TestChurnHoldDiagnosisLifecycleCancelHeldPatchMergeGateAndUncount(t *testing.T) {
	setupDiagnoseRound := func(t *testing.T) (*bsEnv, *PullRequest, int64) {
		t.Helper()
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		seedJobHunt376Churn(t, be, pr, 4, be.clockNow().Add(-3*time.Hour))
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET ci_state = ?, ci_sha = ? WHERE id = ?`, CIPassed, pr.HeadSHA, pr.ID); err != nil {
			t.Fatal(err)
		}
		b := be.babysit()
		now := be.clockNow()
		b.Rounds = []BabysitRound{{
			N: 1, SHA: pr.HeadSHA, At: now.Add(-30 * time.Minute),
			Assessor: true, Parked: "pre-churn park", ParkSHA: pr.HeadSHA,
			RestedAt: now.Add(-10 * time.Minute), RestUntil: now.Add(12 * time.Hour),
		}}
		b.Round, b.RoundSHA = 1, pr.HeadSHA
		raw, _ := json.Marshal(b.Rounds)
		if err := be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "round_sha": pr.HeadSHA, "head_sha": pr.HeadSHA, "rounds": string(raw)}); err != nil {
			t.Fatal(err)
		}
		be.s.setState(be.ctx, b, pr, BabysitResting, restWaitText(&b.Rounds[0]))
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		jobs := be.jobs()
		if len(jobs) != 1 {
			t.Fatalf("expected 1 diagnosis job, got %d", len(jobs))
		}
		return be, pr, jobs[0]
	}

	t.Run("stopBabysitCancelsDiagnosisJob", func(t *testing.T) {
		be, pr, jobID := setupDiagnoseRound(t)
		if _, err := be.s.StopBabysit(be.ctx, be.admin, pr.ID); err != nil {
			t.Fatalf("StopBabysit: %v", err)
		}
		be.s.Wait()
		if st := runnerJobState(t, be, jobID); st != "cancelled" {
			t.Fatalf("expected StopBabysit to cancel diagnosis job #%d, got state=%q", jobID, st)
		}
	})

	t.Run("disarmCancelsDiagnosisJob", func(t *testing.T) {
		be, pr, jobID := setupDiagnoseRound(t)
		be.disarm(pr.Number)
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if st := runnerJobState(t, be, jobID); st != "cancelled" {
			t.Fatalf("expected disarm to cancel queued diagnosis job #%d, got state=%q", jobID, st)
		}
	})

	t.Run("doNotMergeLabelCancelsDiagnosisJob", func(t *testing.T) {
		be, pr, jobID := setupDiagnoseRound(t)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET labels = '["do-not-merge"]' WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if st := runnerJobState(t, be, jobID); st != "cancelled" {
			t.Fatalf("expected do-not-merge label to cancel queued diagnosis job #%d, got state=%q", jobID, st)
		}
	})

	t.Run("protectedFileHeldPatchPreserved", func(t *testing.T) {
		be, _, jobID := setupDiagnoseRound(t)
		resRaw, _ := json.Marshal(map[string]any{
			"answer":     "Fixed CI workflow",
			"held_patch": "diff --git a/.forgejo/workflows/ci.yml b/.forgejo/workflows/ci.yml\n--- a/.forgejo/workflows/ci.yml\n+++ b/.forgejo/workflows/ci.yml\n@@ -1 +1 @@\n-old\n+new\n",
			"held_files": []string{".forgejo/workflows/ci.yml"},
			"held_all":   true,
		})
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'done', result = ?, finished_at = ? WHERE id = ?`,
			string(resRaw), be.clockNow().UnixMilli(), jobID); err != nil {
			t.Fatal(err)
		}
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		r := lastRound(be.babysit())
		if r == nil || r.Held == nil || len(r.Held.Files) != 1 || r.Held.Files[0] != ".forgejo/workflows/ci.yml" {
			t.Fatalf("expected protected-file held_patch preserved in HeldEdit (6955.3), got round=%+v", r)
		}
	})

	t.Run("autoMergeBlockedWhileDiagnosisRoundStillRunning", func(t *testing.T) {
		be, pr, jobID := setupDiagnoseRound(t)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'running' WHERE id = ?`, jobID); err != nil {
			t.Fatal(err)
		}
		// Mid-run, the agent records `wp pr diagnose` before committing its fix.
		if _, err := be.s.RecordPRDiagnosis(be.ctx, be.admin, pr.ID, PRDiagnosisInput{
			Verdict: "simplify",
			Summary: "Simplifying extractor before committing structural fix.",
		}); err != nil {
			t.Fatalf("RecordPRDiagnosis: %v", err)
		}
		within(t, "auto-merge check while diagnosis running", be.s.Wait)
		if len(be.sg.merged()) != 0 {
			t.Fatalf("PR auto-merged while diagnosis round #%d was still running (6955.6/6955.19)!", jobID)
		}
	})

	t.Run("usageLimitUncountsAndAllowsRetry", func(t *testing.T) {
		be, _, jobID := setupDiagnoseRound(t)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE runner_jobs SET state = 'failed', error = ?, finished_at = ? WHERE id = ?`,
			"antigravity reported an error: You've hit your limit · resets 1pm (UTC)", be.clockNow().UnixMilli(), jobID); err != nil {
			t.Fatal(err)
		}
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		// After limit expires, the diagnosis round was uncounted so 1 fresh attempt dispatches (6955.7).
		be.setClock(be.clockNow().Add(2 * time.Hour))
		be.runnerOnline()
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if got := len(be.jobs()); got != 2 {
			b := be.babysit()
			t.Fatalf("expected usage-limited diagnosis round to be uncounted and retried after limit lifts (6955.7), got %d jobs (state=%q wait=%q)", got, b.State, b.Wait)
		}
	})

	t.Run("liveSessionDefersQueuedDiagnosisJobClaim", func(t *testing.T) {
		be, pr, jobID := setupDiagnoseRound(t)
		var src string
		if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT source FROM runner_jobs WHERE id = ?`, jobID).Scan(&src); err != nil {
			t.Fatal(err)
		}
		if !isBabysitPushJob(src, JobAgent) {
			t.Fatalf("expected diagnosis job source %q to satisfy isBabysitPushJob (6955.9)", src)
		}
		// Start a live working session on pr.HeadRef; CheckBabysits must withdraw the queued diagnosis job.
		if _, err := be.s.db.W.ExecContext(be.ctx,
			`UPDATE agent_sessions SET state = 'working', repo = ?, branch = ?, title = 'Human fixing PR', last_seen_at = ? WHERE id = ?`,
			pr.Repo, pr.HeadRef, be.clockNow().UnixMilli(), be.agent.Session); err != nil {
			t.Fatal(err)
		}
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if st := runnerJobState(t, be, jobID); st != "cancelled" {
			t.Fatalf("expected live session on branch to withdraw queued diagnosis job #%d, got state=%q", jobID, st)
		}
	})
}

// WP-2953: Automatic CHURN HOLD diagnosis must never bypass outside/fork trust
// boundaries, human holds (asksPerson, do-not-merge label, [hold]/[do-not-merge]
// title markers, unarmed PR), or active live sessions.
func TestChurnHoldAutoDiagnosisRespectsHumanOutsideAndTrustBoundaryHolds(t *testing.T) {
	t.Run("outsidePR", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		seedJobHunt376Churn(t, be, pr, 4, be.clockNow().Add(-2*time.Hour))
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET outside = 1 WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if got := len(allAgentJobs(t, be)); got != 0 {
			t.Fatalf("outside PR must never auto-dispatch diagnosis, got %d jobs", got)
		}
	})

	t.Run("forkPR", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		seedJobHunt376Churn(t, be, pr, 4, be.clockNow().Add(-2*time.Hour))
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET head_repo = 'stranger/app' WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.fg.mu.Lock()
		be.fg.prs[mk(be.f, pr.Repo, pr.Number)].HeadRepo = "stranger/app"
		be.fg.mu.Unlock()
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if got := len(allAgentJobs(t, be)); got != 0 {
			t.Fatalf("fork PR must never auto-dispatch diagnosis, got %d jobs", got)
		}
	})

	t.Run("doNotMergeLabel", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		seedJobHunt376Churn(t, be, pr, 4, be.clockNow().Add(-2*time.Hour))
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET labels = '["do-not-merge"]', ci_state = ?, ci_sha = ? WHERE id = ?`, CIPassed, pr.HeadSHA, pr.ID); err != nil {
			t.Fatal(err)
		}
		b := be.babysit()
		now := be.clockNow()
		b.Rounds = []BabysitRound{{N: 1, SHA: pr.HeadSHA, At: now.Add(-20 * time.Minute), Assessor: true, Parked: "pre-churn", ParkSHA: pr.HeadSHA, RestedAt: now.Add(-10 * time.Minute), RestUntil: now.Add(12 * time.Hour)}}
		b.Round, b.RoundSHA = 1, pr.HeadSHA
		raw, _ := json.Marshal(b.Rounds)
		_ = be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "round_sha": pr.HeadSHA, "head_sha": pr.HeadSHA, "rounds": string(raw)})
		be.s.setState(be.ctx, b, pr, BabysitResting, restWaitText(&b.Rounds[0]))
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if got := len(allAgentJobs(t, be)); got != 0 {
			t.Fatalf("do-not-merge PR must never auto-dispatch diagnosis, got %d jobs", got)
		}
	})

	t.Run("holdTitleMarker", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		seedJobHunt376Churn(t, be, pr, 4, be.clockNow().Add(-2*time.Hour))
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET title = '[hold] Add export', ci_state = ?, ci_sha = ? WHERE id = ?`, CIPassed, pr.HeadSHA, pr.ID); err != nil {
			t.Fatal(err)
		}
		b := be.babysit()
		now := be.clockNow()
		b.Rounds = []BabysitRound{{N: 1, SHA: pr.HeadSHA, At: now.Add(-20 * time.Minute), Assessor: true, Parked: "pre-churn", ParkSHA: pr.HeadSHA, RestedAt: now.Add(-10 * time.Minute), RestUntil: now.Add(12 * time.Hour)}}
		b.Round, b.RoundSHA = 1, pr.HeadSHA
		raw, _ := json.Marshal(b.Rounds)
		_ = be.s.setBabysit(be.ctx, b, map[string]any{"round": 1, "round_sha": pr.HeadSHA, "head_sha": pr.HeadSHA, "rounds": string(raw)})
		be.s.setState(be.ctx, b, pr, BabysitResting, restWaitText(&b.Rounds[0]))
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if got := len(allAgentJobs(t, be)); got != 0 {
			t.Fatalf("[hold] titled PR must never auto-dispatch diagnosis (6955.24), got %d jobs", got)
		}
	})

	t.Run("humanQuestionPark", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		seedJobHunt376Churn(t, be, pr, 4, be.clockNow().Add(-2*time.Hour))
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET ci_state = ?, ci_sha = ? WHERE id = ?`, CIPassed, pr.HeadSHA, pr.ID); err != nil {
			t.Fatal(err)
		}

		b := be.babysit()
		now := be.clockNow()
		b.Rounds = []BabysitRound{{
			N:        1,
			SHA:      pr.HeadSHA,
			At:       now.Add(-20 * time.Minute),
			Assessor: true,
			Question: "Should we change the public API?",
			Because:  "Product decision for a person.",
			Parked:   "the assessor says a person has to settle it",
			ParkSHA:  pr.HeadSHA,
		}}
		b.Round = 1
		b.RoundSHA = pr.HeadSHA
		raw, _ := json.Marshal(b.Rounds)
		if err := be.s.setBabysit(be.ctx, b, map[string]any{
			"round": 1, "round_sha": pr.HeadSHA, "head_sha": pr.HeadSHA, "rounds": string(raw),
		}); err != nil {
			t.Fatal(err)
		}
		be.s.setNeedsPerson(be.ctx, b, pr, parkWait+"Should we change the public API?", "", "")

		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if got := len(allAgentJobs(t, be)); got != 0 {
			t.Fatalf("PR parked on a human question must never auto-dispatch diagnosis, got %d jobs", got)
		}
	})

	t.Run("unarmedPR", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.disarm(pr.Number)
		seedJobHunt376Churn(t, be, pr, 4, be.clockNow().Add(-2*time.Hour))

		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if got := len(allAgentJobs(t, be)); got != 0 {
			t.Fatalf("unarmed PR must never auto-dispatch diagnosis, got %d jobs", got)
		}
	})
}

// WP-2953: Reproduces Jess/waypoint#910 — a resting PR whose only failing check
// came from an obsolete merge-queue candidate push run (while all pull_request
// checks passed on the PR's own branch) must stay resting while main has not
// moved, and deterministically wake and sync onto main as soon as main advances
// past the failed candidate's base SHA, with zero LLM rounds.
func TestMainAdvanceWakesRestingPROnObsoleteCandidatePushCheck(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := openPRWithBase(be, "main")
	be.start(pr)

	now := be.clockNow()
	const oldMain = "03da0c0aaaa"
	const newMain = "wp2919fixbb"

	if _, err := be.s.db.W.ExecContext(be.ctx,
		`INSERT INTO branch_activity(forge_id, repo, branch, head_sha, before_sha, pushed_at) VALUES (?,?,?,?,?,?)
		 ON CONFLICT(forge_id, repo, branch) DO UPDATE SET head_sha = excluded.head_sha, before_sha = excluded.before_sha, pushed_at = excluded.pushed_at`,
		pr.ForgeID, pr.Repo, "main", oldMain, "older000000", now.Add(-2*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	headsJSON, _ := json.Marshal([]stackHead{{PRID: pr.ID, Number: pr.Number, SHA: pr.HeadSHA}})
	if _, err := be.s.db.W.ExecContext(be.ctx,
		`INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, heads, pos, branch, commit_sha, state, note, created_at, ended_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		pr.ForgeID, pr.Repo, "main", pr.ID, oldMain, string(headsJSON), 0,
		"waypoint/stack/main/7-old", "candsha1111", stackFailed, "ci / backend shard 1 (push) failed",
		now.Add(-90*time.Minute).UnixMilli(), now.Add(-80*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}

	be.sg.setChecks(pr.HeadSHA,
		CommitCheck{Name: "ci / backend shard 1 (pull_request)", State: CheckSuccess},
		CommitCheck{Name: "ci / lint (pull_request)", State: CheckSuccess},
		CommitCheck{
			Name:        "ci / backend shard 1 (push)",
			State:       CheckFailed,
			Description: candFailDescPrefix + "#7",
			URL:         "https://ci.example.com/run/old-cand",
		},
	)
	if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, pr.HeadSHA); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()

	b := be.babysit()
	b.Rounds = []BabysitRound{{
		N:            1,
		SHA:          pr.HeadSHA,
		At:           now.Add(-time.Hour),
		Assessor:     true,
		Checks:       []string{"ci / backend shard 1 (push)"},
		Parked:       "the assessor's round 1 on this head (done, nothing pushed) didn't settle it",
		ParkSHA:      pr.HeadSHA,
		ParkedChecks: []string{"ci / backend shard 1 (push)"},
		Class:        RoundNothingPushed,
		WorkClass:    RoundCIConflict,
		Ledger:       []LedgerEntry{{ID: "ci / backend shard 1 (push)", Kind: "check", Class: RoundCIConflict}},
		RestedAt:     now.Add(-30 * time.Minute),
		RestUntil:    now.Add(12 * time.Hour),
	}}
	b.Round = 1
	b.RoundSHA = pr.HeadSHA
	raw, _ := json.Marshal(b.Rounds)
	if err := be.s.setBabysit(be.ctx, b, map[string]any{
		"round": 1, "round_sha": pr.HeadSHA, "head_sha": pr.HeadSHA, "rounds": string(raw),
	}); err != nil {
		t.Fatal(err)
	}
	be.s.setState(be.ctx, b, pr, BabysitResting, restWaitText(&b.Rounds[0]))
	be.sg.behind = map[string]bool{pr.HeadSHA: true}

	// While main is still at oldMain, PR #7 must remain resting.
	be.step()
	if b = be.babysit(); b.State != BabysitResting || be.sg.updated() != 0 {
		t.Fatalf("PR must stay resting while main is still at candidate base %s: state=%q updates=%d wait=%q", oldMain, b.State, be.sg.updated(), b.Wait)
	}

	// Now main advances past oldMain to newMain with green checks.
	be.sg.setChecks(newMain,
		CommitCheck{Name: "ci / backend shard 1 (push)", State: CheckSuccess},
		CommitCheck{Name: "ci / lint (push)", State: CheckSuccess},
	)
	be.s.onPush(be.ctx, be.f, &forgeEvent{
		repo:   pr.Repo,
		ref:    "refs/heads/main",
		before: oldMain,
		after:  newMain,
		pusher: "jess",
	})
	within(t, "base advance wakes resting PR", be.s.Wait)

	b = be.babysit()
	if be.sg.updated() != 1 {
		t.Fatalf("expected advancing main to wake resting PR and sync branch once, updates=%d state=%q wait=%q", be.sg.updated(), b.State, b.Wait)
	}
	if b.State != BabysitWatching || !strings.Contains(b.Wait, "after merging main into it") {
		t.Fatalf("expected BabysitWatching after merging main, got state=%q wait=%q", b.State, b.Wait)
	}
	if b.Rounds[0].Reply == "" {
		t.Errorf("expected rest reply recorded when woken by main advancing")
	}
	if len(allAgentJobs(t, be)) != 0 {
		t.Fatalf("expected 0 LLM rounds when syncing past obsolete candidate failure, got %d", len(allAgentJobs(t, be)))
	}
}

// WP-2953 (6955.16): When main advances to an unsettled/pending tip — whether
// base_red remembers a prior failure OR no base_red memory exists at all — the
// resting PR must wait until the new main tip passes the failing job or settles
// green via refreshHead, then wake and sync immediately.
func TestMainAdvanceWaitsWhileNewBaseTipStillPendingThenWakesWhenMainTurnsGreen(t *testing.T) {
	for _, tc := range []struct {
		name       string
		seedOldRed bool
	}{
		{"withBaseRedMemory", true},
		{"withoutBaseRedMemory", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := newBabysitEnv(t)
			be.runnerOnline()
			pr := openPRWithBase(be, "main")
			be.start(pr)

			now := be.clockNow()
			const oldMain = "03da0c0red1"
			const newMain = "wp2919fix22"

			if tc.seedOldRed {
				seedBaseChecks(t, be, pr, oldMain, "ci / backend shard 1 (push)")
			} else {
				if _, err := be.s.db.W.ExecContext(be.ctx,
					`INSERT INTO branch_activity(forge_id, repo, branch, head_sha, before_sha, pushed_at) VALUES (?,?,?,?,?,?)
					 ON CONFLICT(forge_id, repo, branch) DO UPDATE SET head_sha = excluded.head_sha, before_sha = excluded.before_sha, pushed_at = excluded.pushed_at`,
					pr.ForgeID, pr.Repo, "main", oldMain, "older000000", now.Add(-2*time.Hour).UnixMilli()); err != nil {
					t.Fatal(err)
				}
			}
			headsJSON, _ := json.Marshal([]stackHead{{PRID: pr.ID, Number: pr.Number, SHA: pr.HeadSHA}})
			if _, err := be.s.db.W.ExecContext(be.ctx,
				`INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, heads, pos, branch, commit_sha, state, note, created_at, ended_at)
				 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				pr.ForgeID, pr.Repo, "main", pr.ID, oldMain, string(headsJSON), 0,
				"waypoint/stack/main/7-red", "candsha2222", stackFailed, "ci / backend shard 1 (push) failed",
				now.Add(-90*time.Minute).UnixMilli(), now.Add(-80*time.Minute).UnixMilli()); err != nil {
				t.Fatal(err)
			}

			be.sg.setChecks(pr.HeadSHA,
				CommitCheck{Name: "ci / backend shard 1 (pull_request)", State: CheckSuccess},
				CommitCheck{
					Name:        "ci / backend shard 1 (push)",
					State:       CheckFailed,
					Description: candFailDescPrefix + "#7",
				},
			)
			if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, pr.HeadSHA); err != nil {
				t.Fatal(err)
			}
			be.s.Wait()

			b := be.babysit()
			b.Rounds = []BabysitRound{{
				N:            1,
				SHA:          pr.HeadSHA,
				At:           now.Add(-time.Hour),
				Assessor:     true,
				Checks:       []string{"ci / backend shard 1 (push)"},
				Parked:       "the assessor's round 1 on this head didn't settle it",
				ParkSHA:      pr.HeadSHA,
				ParkedChecks: []string{"ci / backend shard 1 (push)"},
				Class:        RoundNothingPushed,
				WorkClass:    RoundCIConflict,
				Ledger:       []LedgerEntry{{ID: "ci / backend shard 1 (push)", Kind: "check", Class: RoundCIConflict}},
				RestedAt:     now.Add(-30 * time.Minute),
				RestUntil:    now.Add(12 * time.Hour),
			}}
			b.Round = 1
			b.RoundSHA = pr.HeadSHA
			raw, _ := json.Marshal(b.Rounds)
			if err := be.s.setBabysit(be.ctx, b, map[string]any{
				"round": 1, "round_sha": pr.HeadSHA, "head_sha": pr.HeadSHA, "rounds": string(raw),
			}); err != nil {
				t.Fatal(err)
			}
			be.s.setState(be.ctx, b, pr, BabysitResting, restWaitText(&b.Rounds[0]))
			be.sg.behind = map[string]bool{pr.HeadSHA: true}

			// Push newMain while its checks are still pending: must NOT prematurely sync.
			be.sg.setChecks(newMain,
				CommitCheck{Name: "ci / backend shard 1 (push)", State: CheckPending},
			)
			be.s.onPush(be.ctx, be.f, &forgeEvent{
				repo:   pr.Repo,
				ref:    "refs/heads/main",
				before: oldMain,
				after:  newMain,
				pusher: "jess",
			})
			within(t, "pending main push", be.s.Wait)
			if be.sg.updated() != 0 {
				t.Fatalf("expected no premature sync while new main tip CI is still pending (6955.16), got updates=%d", be.sg.updated())
			}

			// Now newMain's CI passes and settles: refreshHead wakes the resting PR and syncs it!
			be.sg.setChecks(newMain,
				CommitCheck{Name: "ci / backend shard 1 (push)", State: CheckSuccess},
			)
			if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, newMain); err != nil {
				t.Fatal(err)
			}
			within(t, "green main CI wakes resting PR", be.s.Wait)

			b = be.babysit()
			if be.sg.updated() != 1 {
				t.Fatalf("expected green main refreshHead to wake resting PR and sync once, updates=%d state=%q wait=%q", be.sg.updated(), b.State, b.Wait)
			}
			if b.State != BabysitWatching || !strings.Contains(b.Wait, "after merging main into it") {
				t.Fatalf("expected BabysitWatching after merging main, got state=%q wait=%q", b.State, b.Wait)
			}
			if len(allAgentJobs(t, be)) != 0 {
				t.Fatalf("expected 0 LLM rounds, got %d", len(allAgentJobs(t, be)))
			}
		})
	}
}

// WP-2953 (6955.10, 6955.13): Advancing main must NOT prematurely wake:
//   - a resting PR whose own branch's pull_request check failed,
//   - a resting PR whose own branch's push run failed with no queue_stacks candidate,
//   - a PR parked on an explicit human question.
func TestMainAdvanceDoesNotWakeRestingPROnOwnBranchFailureOrHumanQuestion(t *testing.T) {
	t.Run("ownPullRequestFailure", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := openPRWithBase(be, "main")
		be.start(pr)

		now := be.clockNow()
		const oldMain = "03da0c0own1"
		const newMain = "wp2919own22"

		be.sg.setChecks(pr.HeadSHA,
			CommitCheck{Name: "ci / backend shard 1 (pull_request)", State: CheckFailed},
			CommitCheck{
				Name:        "ci / backend shard 1 (push)",
				State:       CheckFailed,
				Description: candFailDescPrefix + "#7",
			},
		)
		if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		b := be.babysit()
		b.Rounds = []BabysitRound{{
			N:            1,
			SHA:          pr.HeadSHA,
			At:           now.Add(-time.Hour),
			Assessor:     true,
			Checks:       []string{"ci / backend shard 1 (pull_request)", "ci / backend shard 1 (push)"},
			Parked:       "the assessor's round 1 didn't settle it",
			ParkSHA:      pr.HeadSHA,
			ParkedChecks: []string{"ci / backend shard 1 (pull_request)", "ci / backend shard 1 (push)"},
			Class:        RoundNothingPushed,
			WorkClass:    RoundCIConflict,
			RestedAt:     now.Add(-30 * time.Minute),
			RestUntil:    now.Add(12 * time.Hour),
		}}
		b.Round = 1
		b.RoundSHA = pr.HeadSHA
		raw, _ := json.Marshal(b.Rounds)
		if err := be.s.setBabysit(be.ctx, b, map[string]any{
			"round": 1, "round_sha": pr.HeadSHA, "head_sha": pr.HeadSHA, "rounds": string(raw),
		}); err != nil {
			t.Fatal(err)
		}
		be.s.setState(be.ctx, b, pr, BabysitResting, restWaitText(&b.Rounds[0]))
		be.sg.behind = map[string]bool{pr.HeadSHA: true}

		be.sg.setChecks(newMain, CommitCheck{Name: "ci / backend shard 1 (push)", State: CheckSuccess})
		be.s.onPush(be.ctx, be.f, &forgeEvent{repo: pr.Repo, ref: "refs/heads/main", before: oldMain, after: newMain, pusher: "jess"})
		within(t, "main push with own PR failure", be.s.Wait)

		if b = be.babysit(); b.State != BabysitResting || be.sg.updated() != 0 {
			t.Fatalf("PR with own failing pull_request check must stay resting, got state=%q updates=%d wait=%q", b.State, be.sg.updated(), b.Wait)
		}
	})

	t.Run("ownPushFailureWithoutQueueCandidate", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := openPRWithBase(be, "main")
		be.start(pr)

		now := be.clockNow()
		const oldMain = "03da0c0psh1"
		const newMain = "wp2919psh22"

		// Ordinary push check failure on the PR's own branch (NO candidate
		// description, NO queue_stacks row), even though pull_request passed.
		be.sg.setChecks(pr.HeadSHA,
			CommitCheck{Name: "ci / backend shard 1 (pull_request)", State: CheckSuccess},
			CommitCheck{Name: "ci / backend shard 1 (push)", State: CheckFailed, Description: "TestPushEnv failed"},
		)
		if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		b := be.babysit()
		b.Rounds = []BabysitRound{{
			N:            1,
			SHA:          pr.HeadSHA,
			At:           now.Add(-time.Hour),
			Assessor:     true,
			Checks:       []string{"ci / backend shard 1 (push)"},
			Parked:       "the assessor's round 1 didn't settle it",
			ParkSHA:      pr.HeadSHA,
			ParkedChecks: []string{"ci / backend shard 1 (push)"},
			Class:        RoundNothingPushed,
			WorkClass:    RoundCIConflict,
			RestedAt:     now.Add(-30 * time.Minute),
			RestUntil:    now.Add(12 * time.Hour),
		}}
		b.Round = 1
		b.RoundSHA = pr.HeadSHA
		raw, _ := json.Marshal(b.Rounds)
		if err := be.s.setBabysit(be.ctx, b, map[string]any{
			"round": 1, "round_sha": pr.HeadSHA, "head_sha": pr.HeadSHA, "rounds": string(raw),
		}); err != nil {
			t.Fatal(err)
		}
		be.s.setState(be.ctx, b, pr, BabysitResting, restWaitText(&b.Rounds[0]))
		be.sg.behind = map[string]bool{pr.HeadSHA: true}

		be.sg.setChecks(newMain, CommitCheck{Name: "ci / backend shard 1 (push)", State: CheckSuccess})
		be.s.onPush(be.ctx, be.f, &forgeEvent{repo: pr.Repo, ref: "refs/heads/main", before: oldMain, after: newMain, pusher: "jess"})
		within(t, "main push with own PR push failure", be.s.Wait)

		if b = be.babysit(); b.State != BabysitResting || be.sg.updated() != 0 {
			t.Fatalf("PR with ordinary own-branch push failure and no queue_stacks candidate must stay resting (6955.10/6955.13), got state=%q updates=%d wait=%q", b.State, be.sg.updated(), b.Wait)
		}
	})

	t.Run("asksPersonPreserved", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := openPRWithBase(be, "main")
		be.start(pr)

		now := be.clockNow()
		const oldMain = "03da0c0hum1"
		const newMain = "wp2919hum22"

		headsJSON, _ := json.Marshal([]stackHead{{PRID: pr.ID, Number: pr.Number, SHA: pr.HeadSHA}})
		if _, err := be.s.db.W.ExecContext(be.ctx,
			`INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, heads, pos, branch, commit_sha, state, note, created_at, ended_at)
			 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			pr.ForgeID, pr.Repo, "main", pr.ID, oldMain, string(headsJSON), 0,
			"waypoint/stack/main/7-hum", "candsha3333", stackFailed, "ci / backend shard 1 (push) failed",
			now.Add(-90*time.Minute).UnixMilli(), now.Add(-80*time.Minute).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		be.sg.setChecks(pr.HeadSHA,
			CommitCheck{Name: "ci / backend shard 1 (pull_request)", State: CheckSuccess},
			CommitCheck{Name: "ci / backend shard 1 (push)", State: CheckFailed, Description: candFailDescPrefix + "#7"},
		)
		if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, pr.HeadSHA); err != nil {
			t.Fatal(err)
		}
		be.s.Wait()

		b := be.babysit()
		b.Rounds = []BabysitRound{{
			N:            1,
			SHA:          pr.HeadSHA,
			At:           now.Add(-time.Hour),
			Assessor:     true,
			Checks:       []string{"ci / backend shard 1 (push)"},
			Question:     "Should we keep this compatibility flag?",
			Because:      "Product decision for a person.",
			Parked:       "the assessor says a person has to settle it",
			ParkSHA:      pr.HeadSHA,
			ParkedChecks: []string{"ci / backend shard 1 (push)"},
			WorkClass:    RoundCIConflict,
		}}
		b.Round = 1
		b.RoundSHA = pr.HeadSHA
		raw, _ := json.Marshal(b.Rounds)
		if err := be.s.setBabysit(be.ctx, b, map[string]any{
			"round": 1, "round_sha": pr.HeadSHA, "head_sha": pr.HeadSHA, "rounds": string(raw),
		}); err != nil {
			t.Fatal(err)
		}
		be.s.setNeedsPerson(be.ctx, b, pr, parkWait+"Should we keep this compatibility flag?", "", "")
		be.sg.behind = map[string]bool{pr.HeadSHA: true}

		be.sg.setChecks(newMain, CommitCheck{Name: "ci / backend shard 1 (push)", State: CheckSuccess})
		be.s.onPush(be.ctx, be.f, &forgeEvent{repo: pr.Repo, ref: "refs/heads/main", before: oldMain, after: newMain, pusher: "jess"})
		within(t, "main push with human question", be.s.Wait)

		if b = be.babysit(); b.State != BabysitNeedsPerson || be.sg.updated() != 0 {
			t.Fatalf("PR parked on a human question must stay in BabysitNeedsPerson, got state=%q updates=%d wait=%q", b.State, be.sg.updated(), b.Wait)
		}
	})
}

// WP-2953 (6955.12): restFlakeRerun must refuse to flake-rerun or sync when
// every failing check on the resting PR is already covered by effectiveBaseRed.
func TestRestFlakeRerunRefusesWhenAllFailedChecksAreBaseRed(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := openPRWithBase(be, "main")
	be.start(pr)

	seedBaseChecks(t, be, pr, "basered1111", "ci / backend shard 1 (push)")
	be.sg.setChecks(pr.HeadSHA,
		CommitCheck{Name: "ci / backend shard 1 (pull_request)", State: CheckFailed},
	)
	if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, pr.HeadSHA); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	be.sg.behind = map[string]bool{pr.HeadSHA: true}

	b := be.babysit()
	pr = be.pr(7)
	if be.s.restFlakeRerun(be.ctx, b, pr) {
		t.Fatalf("expected restFlakeRerun to refuse when all failed checks are base-red (6955.12)")
	}
	if be.sg.updated() != 0 || len(be.retries()) != 0 {
		t.Fatalf("expected 0 branch updates and 0 check retries on base-red refusal, got updates=%d retries=%v", be.sg.updated(), be.retries())
	}
}
