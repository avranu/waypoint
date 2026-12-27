package core

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func churnDiagnoseJobs(t *testing.T, be *bsEnv) []int64 {
	t.Helper()
	rows, err := be.s.db.R.QueryContext(be.ctx, `SELECT id FROM runner_jobs WHERE source = ? ORDER BY id`, prChurnDiagnoseSource)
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

// WP-2953: When an armed babysat PR hits CHURN HOLD after pre-churn Assessor
// rounds already exhausted the assessor cap (as on Jess/waypoint#882 and #943),
// Waypoint must dispatch a bounded one-shot architectural diagnosis job instead
// of parking silently in BabysitResting — and cap strictly to 1 attempt per
// churn escalation so it never loops, while allowing 1 fresh diagnosis if
// post-diagnosis churn re-trips a new escalation.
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

	jobs := churnDiagnoseJobs(t, be)
	if len(jobs) != 1 {
		b := be.babysit()
		t.Fatalf("expected 1 automatic one-shot diagnosis job when pre-churn assessors exhausted, got %d (state=%q wait=%q)", len(jobs), b.State, b.Wait)
	}
	var source string
	var sourceID int64
	if err := be.s.db.R.QueryRowContext(be.ctx, `SELECT source, source_id FROM runner_jobs WHERE id = ?`, jobs[0]).Scan(&source, &sourceID); err != nil {
		t.Fatal(err)
	}
	if source != "pr_churn_diagnose" || sourceID != pr.ID {
		t.Fatalf("expected job source=pr_churn_diagnose source_id=%d, got source=%q source_id=%d", pr.ID, source, sourceID)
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
	if b := be.babysit(); b.State != BabysitWatching {
		t.Fatalf("expected babysit watching active diagnosis job, got state=%q wait=%q", b.State, b.Wait)
	}

	// Repeated sweeps while the diagnosis job is queued/running must not duplicate it.
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()
	if got := len(allAgentJobs(t, be)); got != 1 {
		t.Fatalf("expected no duplicate diagnosis job while active, got %d", got)
	}

	// Finish the diagnosis job WITHOUT recording a diagnosis: the PR must NOT
	// dispatch a second automatic diagnosis job for the same churn escalation.
	be.finish(jobs[0], false)
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()
	if got := len(churnDiagnoseJobs(t, be)); got != 1 {
		b := be.babysit()
		t.Fatalf("expected strict 1-attempt cap per churn escalation (no loop), got %d jobs (state=%q wait=%q)", got, b.State, b.Wait)
	}
	if b := be.babysit(); b.State != BabysitResting {
		t.Fatalf("expected babysit to park/rest cleanly after unsuccessful one-shot diagnosis, got state=%q wait=%q", b.State, b.Wait)
	}

	// Another sweep still never loops.
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()
	if got := len(churnDiagnoseJobs(t, be)); got != 1 {
		t.Fatalf("expected still 1 job on subsequent sweep, got %d", got)
	}

	// Recording a diagnosis clears epoch 0. Disarm temporarily while seeding
	// post-diagnosis churn so the PR does not auto-merge before re-tripping
	// CHURN HOLD (new escalation epoch); verify exactly 1 new diagnosis job is
	// allowed for the new escalation.
	be.disarm(pr.Number)
	if _, err := be.s.RecordPRDiagnosis(be.ctx, be.admin, pr.ID, PRDiagnosisInput{
		Verdict: "simplify",
		Summary: "Initial simplification plan.",
	}); err != nil {
		t.Fatalf("RecordPRDiagnosis: %v", err)
	}
	be.s.Wait()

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

	// Because RecordPRDiagnosis lifted the park (setting Reply), the babysit's
	// assessor budget reset and dispatches 1 fresh ChurnHold Assessor diagnosis
	// round (job #2) for the new escalation epoch — and when it finishes
	// without diagnosing, the new escalation is also strictly capped to 1
	// automatic diagnosis attempt (no looping pr_churn_diagnose job).
	allJobs := allAgentJobs(t, be)
	if len(allJobs) != 2 {
		b := be.babysit()
		t.Fatalf("expected 1 new diagnosis job for post-diagnosis re-tripped churn escalation (2 total agent jobs), got %d (state=%q wait=%q)", len(allJobs), b.State, b.Wait)
	}
	be.finish(allJobs[1], false)
	be.s.CheckBabysits(be.ctx)
	be.s.Wait()
	if got := len(allAgentJobs(t, be)); got != 2 {
		t.Fatalf("expected second escalation also capped at 1 automatic diagnosis attempt, got %d total jobs", got)
	}
	if b := be.babysit(); b.State != BabysitResting {
		t.Fatalf("expected babysit resting after 2nd escalation's single diagnosis attempt, got state=%q wait=%q", b.State, b.Wait)
	}
}

// WP-2953: A PR already resting on a pre-churn park (or an armed PR with no
// babysitter yet) dispatches 1 automatic architectural diagnosis job when CHURN
// HOLD is active, rather than sitting stranded until RestUntil expires.
func TestChurnHoldAutoDispatchesOneShotDiagnosisForRestingAndUnbabysatPRs(t *testing.T) {
	t.Run("restingPR", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)

		// Put babysit into a pre-churn BabysitResting state for 12h first,
		// then seed CHURN HOLD on pr.HeadSHA so no setup event dispatches a job.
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

		jobs := churnDiagnoseJobs(t, be)
		if len(jobs) != 1 {
			b = be.babysit()
			t.Fatalf("expected resting PR entering CHURN HOLD to dispatch 1 diagnosis job immediately, got %d (state=%q wait=%q)", len(jobs), b.State, b.Wait)
		}
		in := be.jobInput(jobs[0])
		if !strings.Contains(in.Prompt, "wp pr diagnose 7") || !strings.Contains(in.Prompt, "internal/application/extract.go") {
			t.Errorf("diagnosis prompt missing expected churn details:\n%s", in.Prompt)
		}
	})

	t.Run("unbabysatArmedPR", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.openMine()
		if _, err := be.s.db.W.ExecContext(be.ctx,
			`UPDATE pull_requests SET armed_at = ?, armed_by = ?, arm_declined = 0 WHERE id = ?`,
			be.clockNow().UnixMilli(), be.admin.User.ID, pr.ID); err != nil {
			t.Fatal(err)
		}
		// End any auto-enrolled babysit (and ensure an ended row exists) so
		// enrollArmedBabysits won't recreate one and checkChurnDiagnosisPRs
		// drives the unbabysat armed PR directly.
		nowMS := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.ExecContext(be.ctx,
			`UPDATE babysits SET state = ?, ended_at = ?, end_reason = ? WHERE pr_id = ? AND ended_at IS NULL`,
			BabysitStopped, nowMS-30000, "stopped earlier", pr.ID); err != nil {
			t.Fatal(err)
		}
		var bCount int
		_ = be.s.db.R.QueryRowContext(be.ctx, `SELECT count(*) FROM babysits WHERE pr_id = ?`, pr.ID).Scan(&bCount)
		if bCount == 0 {
			if _, err := be.s.db.W.ExecContext(be.ctx,
				`INSERT INTO babysits(pr_id, state, owner_id, created_at, updated_at, ended_at, end_reason) VALUES (?,?,?,?,?,?,?)`,
				pr.ID, BabysitStopped, be.admin.User.ID, nowMS-60000, nowMS-60000, nowMS-30000, "stopped earlier"); err != nil {
				t.Fatal(err)
			}
		}
		start := be.clockNow().Add(-2 * time.Hour)
		seedJobHunt376Churn(t, be, pr, 4, start)

		be.s.CheckBabysits(be.ctx)
		be.s.Wait()

		jobs := churnDiagnoseJobs(t, be)
		if len(jobs) != 1 {
			cur, _ := be.s.prByID(be.ctx, be.s.db.R, pr.ID)
			bAct, _ := be.s.activeBabysit(be.ctx, be.s.db.R, pr.ID)
			ch := be.s.prChurnStatus(be.ctx, cur)
			owner := be.s.babysitOwnerFor(be.ctx, cur)
			gate, _ := be.s.babysitGateFor(be.ctx, &Babysit{PRID: cur.ID, ownerID: owner}, cur)
			t.Fatalf("expected armed PR in CHURN HOLD without active babysit to dispatch 1 diagnosis job, got %d (activeBabysit=%v churn=%+v owner=%d gate=%q allJobs=%v)",
				len(jobs), bAct != nil, ch, owner, gate, allAgentJobs(t, be))
		}

		// Finish without diagnosing -> strictly capped to 1.
		be.finish(jobs[0], false)
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if got := len(churnDiagnoseJobs(t, be)); got != 1 {
			t.Fatalf("expected no second diagnosis job after first ended, got %d", got)
		}
	})
}

// WP-2953: Automatic CHURN HOLD diagnosis must never bypass outside/fork trust
// boundaries, human holds (asksPerson, do-not-merge label, unarmed PR), or
// active live sessions.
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
		seedJobHunt376Churn(t, be, pr, 4, be.clockNow().Add(-2*time.Hour))
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE pull_requests SET labels = '["do-not-merge"]' WHERE id = ?`, pr.ID); err != nil {
			t.Fatal(err)
		}
		be.s.CheckBabysits(be.ctx)
		be.s.Wait()
		if got := len(allAgentJobs(t, be)); got != 0 {
			t.Fatalf("do-not-merge PR must never auto-dispatch diagnosis, got %d jobs", got)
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

	// Record main at oldMain before the candidate ran.
	if _, err := be.s.db.W.ExecContext(be.ctx,
		`INSERT INTO branch_activity(forge_id, repo, branch, head_sha, before_sha, pushed_at) VALUES (?,?,?,?,?,?)
		 ON CONFLICT(forge_id, repo, branch) DO UPDATE SET head_sha = excluded.head_sha, before_sha = excluded.before_sha, pushed_at = excluded.pushed_at`,
		pr.ForgeID, pr.Repo, "main", oldMain, "older000000", now.Add(-2*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	// Record the failed merge-queue candidate built on oldMain for pr.HeadSHA.
	headsJSON, _ := json.Marshal([]stackHead{{PRID: pr.ID, Number: pr.Number, SHA: pr.HeadSHA}})
	if _, err := be.s.db.W.ExecContext(be.ctx,
		`INSERT INTO queue_stacks(forge_id, repo, base_ref, pr_id, base_sha, heads, pos, branch, commit_sha, state, note, created_at, ended_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		pr.ForgeID, pr.Repo, "main", pr.ID, oldMain, string(headsJSON), 0,
		"waypoint/stack/main/7-old", "candsha1111", stackFailed, "ci / backend shard 1 (push) failed",
		now.Add(-90*time.Minute).UnixMilli(), now.Add(-80*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}

	// All pull_request checks passed on pr.HeadSHA; ONLY the merge-line
	// candidate's posted push status failed (mirroring lineEjectAct on #910).
	be.sg.setChecks(pr.HeadSHA,
		CommitCheck{Name: "ci / backend shard 1 (pull_request)", State: CheckSuccess},
		CommitCheck{Name: "ci / lint (pull_request)", State: CheckSuccess},
		CommitCheck{
			Name:        "ci / backend shard 1 (push)",
			State:       CheckFailed,
			Description: "failed on the merge line's candidate #7",
			URL:         "https://ci.example.com/run/old-cand",
		},
	)
	if err := be.s.refreshHead(be.ctx, be.f, pr.Repo, pr.HeadSHA); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()

	// Put babysit into BabysitResting for 12h with WorkClass=RoundCIConflict
	// (NOT RoundBase, matching #910 where base_red hadn't tagged the round).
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

	// While main is still at oldMain, PR #7 must remain resting (no wake loop).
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
	if len(be.jobs()) != 0 {
		t.Fatalf("expected 0 LLM rounds when syncing past obsolete candidate failure, got %d", len(be.jobs()))
	}
}

// WP-2953: When main advances to a new commit whose CI is still pending while
// base_red remembers the old base's failure, the resting PR waits until the new
// main tip settles green (via refreshHead) and then wakes and syncs immediately.
func TestMainAdvanceWaitsWhileNewBaseTipStillRedThenWakesWhenMainTurnsGreen(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := openPRWithBase(be, "main")
	be.start(pr)

	now := be.clockNow()
	const oldMain = "03da0c0red1"
	const newMain = "wp2919fix22"

	// oldMain is known red on ci / backend shard 1.
	seedBaseChecks(t, be, pr, oldMain, "ci / backend shard 1 (push)")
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
			Description: "failed on the merge line's candidate #7",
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
		t.Fatalf("expected no premature sync while new main tip CI is still pending over red before_sha, got updates=%d", be.sg.updated())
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
	if len(be.jobs()) != 0 {
		t.Fatalf("expected 0 LLM rounds, got %d", len(be.jobs()))
	}
}

// WP-2953: Advancing main must NOT prematurely wake a resting PR whose own
// branch's pull_request check failed (even if a candidate push check also failed)
// or a PR parked on an explicit human question.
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
				Description: "failed on the merge line's candidate #7",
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
			CommitCheck{Name: "ci / backend shard 1 (push)", State: CheckFailed, Description: "failed on the merge line's candidate #7"},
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
