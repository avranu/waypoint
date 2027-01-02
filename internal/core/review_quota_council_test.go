package core

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/pipeline"
)

// TestQuotaSkipOnlyPassLaunchesNoCouncilSibling: a pass let through a quota
// pause only to skip (c9416) reaches settleCouncilSiblings as well as the
// direct launches in planReview. There it launches no sibling (no floor retry,
// no deferred family), and the families it would have launched keep the
// council waiting instead of settling without them (audit 3960.2). Out of
// skip-only, the same call launches the family.
func TestQuotaSkipOnlyPassLaunchesNoCouncilSibling(t *testing.T) {
	a, box := auditAPEnv(t)
	gw := &taskLLM{LLM: a.s.LLM, tasks: map[string]*gatewayTask{}}
	a.s.LLM = gw
	if err := a.s.EnsureLLMGateway(a.ctx, GatewaySetup{BaseURL: "https://openllms.test", APIKey: "k", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	// One gateway slot besides the primary's: gemini takes it, claude waits.
	on := true
	maxGW := 2
	fams := []string{"grok", "gemini", "claude"}
	stakes := []string{"high", "elevated"}
	if _, err := a.s.SavePipeline(a.ctx, a.admin, a.p.Key, "", pipeline.SaveOverrideInput{
		Overrides: pipeline.ConfigOverride{MultiModel: &pipeline.MultiModelOverride{
			Enabled: &on, Families: &fams, TriggerStakes: &stakes, MaxConcurrentGateway: &maxGW,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "High-risk auth change", Agent: "claude", Priority: "urgent"})
	a.finish(first.Key)
	a.grokPR(first.ID, 12, "abc123")
	a.stopWith("Shipped #12.")
	st := a.step()
	roundID := st.reviewID.Int64
	if _, err := a.s.db.W.Exec(`INSERT INTO review_triage(round_id, issue_id, project_id, repo, head, rule, action, features, created_at)
		VALUES (?, ?, ?, 'acme/app', 'abc123', 'floor:sensitive_path', 'review', '{"files":2,"added":25,"sensitive":["internal/auth/login.go"]}', 0)`,
		roundID, first.ID, a.p.ID); err != nil {
		t.Fatal(err)
	}
	a.tick(61 * time.Second)
	a.s.Wait()

	siblings := func() []string {
		t.Helper()
		famLo, famHi := roundFamilyRange(roundID)
		rows, err := a.s.db.R.Query(`SELECT target_family FROM code_audits WHERE request_key >= ? AND request_key < ? ORDER BY id`, famLo, famHi)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var f string
			if err := rows.Scan(&f); err != nil {
				t.Fatal(err)
			}
			out = append(out, f)
		}
		return out
	}
	if got := siblings(); !slices.Equal(got, []string{"gemini"}) {
		t.Fatalf("siblings at launch = %v, want [gemini] (claude deferred by the cap)", got)
	}

	// Gemini's job fails: a gateway slot is free for claude.
	for range 4 {
		w := a.poll(a.admin, box, RunnerPoll{})
		if w.Job == nil {
			break
		}
		if agentJobOf(t, w.Job).GatewayTargetFamily == "gemini" {
			if _, err := a.s.FinishRunnerJob(a.ctx, a.admin, w.Job.ID, RunnerFinish{State: "failed", Error: "refused"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	a.s.Wait()

	ra, primary := a.roundAuditRow(roundID)
	if primary == nil {
		t.Fatal("no primary audit")
	}
	round := a.round(roundID)
	now := a.clockNow().UnixMilli()
	wait, err := a.s.settleCouncilSiblings(withQuotaSkipOnly(a.ctx), st, round, nil, primary, ra.at, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := siblings(); !slices.Equal(got, []string{"gemini"}) {
		t.Fatalf("a skip-only pass launched council siblings: %v", got)
	}
	if wait == "" {
		t.Fatal("skip-only settlement didn't wait for the family it held back")
	}
	var settled sql.NullInt64
	if err := a.s.db.R.QueryRow(`SELECT council_settled_at FROM work_log WHERE id = ?`, roundID).Scan(&settled); err != nil {
		t.Fatal(err)
	}
	if settled.Valid {
		t.Fatal("a skip-only pass settled the council without the family it held back")
	}
	// The round's audits by any other key: none starts on a skip-only pass.
	// The guard is what refuses it, not a request too thin to make: any
	// other refusal would pass without the guard (audit 4123.8).
	if _, err := a.s.requestRoundAudit(withQuotaSkipOnly(a.ctx), round, AuditInput{requestKey: fmt.Sprintf(reviewerAuditKey, roundID)}); !errors.Is(err, errQuotaPausedNoAudit) {
		t.Fatalf("a skip-only pass asking for a Claude reviewer: err = %v, want %v", err, errQuotaPausedNoAudit)
	}
	if rv, err := a.s.roundReviewer(a.ctx, roundID); err != nil || rv != nil {
		t.Fatalf("reviewer = %+v err=%v, want none", rv, err)
	}

	// Out of the pause, the same settlement launches claude.
	if _, err := a.s.settleCouncilSiblings(a.ctx, st, round, nil, primary, ra.at, now); err != nil {
		t.Fatal(err)
	}
	if got := siblings(); !slices.Contains(got, "claude") {
		t.Fatalf("siblings after the pause = %v, want claude launched", got)
	}
}

// TestLowQuotaSkipLeavesAStartedClaudeReviewerTheRound: a Claude reviewer
// started beside a slow audit while quota was healthy, then quota runs low
// and the audit fails. A reviewer a runner is running, or one done with a
// finding, is the round's review: no skip, no retrospective task, and once
// planned the round waits for it or types its finding (audit 3960.1). One done
// with nothing found ends the round through the pause, with nothing spent. One
// no runner has taken has spent nothing: the round skips, through the pause or
// at low quota short of it, and the reviewer is cancelled before a runner
// spends the quota on it (audit 3976.1), also when the audit failed while
// quota was still healthy and the round was already noted to its reviewer
// (audit 4005.1). One whose job a runner finished, but whose result isn't
// settled into the audit yet, has spent the quota: it stands (audit 4005.2).
// With the audit only slow, a council sibling that found something takes the
// round in place of the skip, and the queued reviewer is cancelled all the
// same (audit 4005.3).
func TestLowQuotaSkipLeavesAStartedClaudeReviewerTheRound(t *testing.T) {
	cases := []struct {
		name     string
		pct      float64 // the five-hour sample: 93 is past the 90% cap (paused), 87 only low
		reviewer string  // "finding", "clean", "running", "unsettled", "queued"
		noted    bool    // the primary audit fails before quota runs low
		sibling  bool    // the primary audit stays slow; a council sibling found something
		skips    bool
		ends     bool // the round ends without a skip
	}{
		{name: "queued, a sibling's finding, paused", pct: 93, reviewer: "queued", sibling: true},
		{name: "finished with a finding", pct: 93, reviewer: "finding"},
		{name: "running", pct: 93, reviewer: "running"},
		{name: "finished, not yet settled", pct: 93, reviewer: "unsettled"},
		{name: "finished clean, paused", pct: 93, reviewer: "clean", ends: true},
		{name: "queued, paused", pct: 93, reviewer: "queued", skips: true},
		{name: "queued, low", pct: 87, reviewer: "queued", skips: true},
		{name: "queued, noted, paused", pct: 93, reviewer: "queued", noted: true, skips: true},
		{name: "queued, noted, low", pct: 87, reviewer: "queued", noted: true, skips: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a, box := auditAPEnv(t)
			first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Reviewer beside the audit", Agent: "claude", Priority: "urgent"})
			a.finish(first.Key)
			a.grokPR(first.ID, 7, "eee555")
			a.stopWith("Shipped as #7.")
			st := a.step()
			roundID := st.reviewID.Int64
			a.tick(61 * time.Second)
			a.s.Wait()
			primaryJob := a.poll(a.admin, box, RunnerPoll{}).Job
			if primaryJob == nil {
				t.Fatal("no audit job")
			}
			for range 7 {
				a.tick(10 * time.Minute)
			}
			if rv, err := a.s.roundReviewer(a.ctx, roundID); err != nil || rv == nil {
				t.Fatalf("no reviewer beside the slow audit: %+v (%v); step %q", rv, err, a.step().detail)
			}
			if tc.noted {
				// Healthy quota: the round falls back to its reviewer and
				// waits for a runner to take it.
				a.finishAudit(primaryJob, "failed")
				a.tick(reviewAuditRecheck + time.Second)
				a.s.Wait()
				if note := a.roundNote(roundID); note == "" {
					t.Fatalf("the round wasn't noted to its reviewer; step %q", a.step().detail)
				}
				if r := a.round(roundID); r.state != RoundPending {
					t.Fatalf("round %q before quota ran low, want pending", r.state)
				}
			}

			switch tc.reviewer {
			case "finding":
				a.endReviewer(box, "done", "Lost update on merge")
			case "clean":
				a.endReviewer(box, "done")
			case "running":
				a.s.Wait()
				if w := a.poll(a.admin, box, RunnerPoll{}); w.Job == nil || w.Job.Kind != JobAudit {
					t.Fatalf("no reviewer job to take: %+v", w.Job)
				}
			case "unsettled":
				// The runner's job ended; settleAudit hasn't read it yet.
				a.s.Wait()
				w := a.poll(a.admin, box, RunnerPoll{})
				if w.Job == nil || w.Job.Kind != JobAudit {
					t.Fatalf("no reviewer job to take: %+v", w.Job)
				}
				if _, err := a.s.db.W.Exec(`UPDATE runner_jobs SET state = 'done', finished_at = ? WHERE id = ?`, a.clockNow().UnixMilli(), w.Job.ID); err != nil {
					t.Fatal(err)
				}
			}
			// Quota runs low only now: a runner isn't handed a Claude reviewer while
			// quota is held (WP-2460), so one a runner took was taken before.
			fiveReset := a.clockNow().Add(3 * time.Hour).UTC().Truncate(time.Second)
			if _, err := a.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?)`,
				a.admin.User.ID, a.clockNow().UnixMilli(), "five_hour", tc.pct, fiveReset.UnixMilli(), "box"); err != nil {
				t.Fatal(err)
			}
			var sibID int64
			if tc.sibling {
				_, primary := a.roundAuditRow(roundID)
				now := a.clockNow().UnixMilli()
				res, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, status, model, request_key, purpose, owner_id, created_at, finished_at)
					SELECT project_id, forge_id, repo, target, ref, 'done', 'gateway/mistral/mistral-large', ?, 'review', owner_id, ?, ? FROM code_audits WHERE id = ?`,
					fmt.Sprintf(familyAuditKey, roundID, "mistral"), now, now, primary.ID)
				if err != nil {
					t.Fatal(err)
				}
				sibID, _ = res.LastInsertId()
				if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state) VALUES (?, 1, 'Sibling finding', 'a.go', 1, 'high', 'Bug.', 'open')`, sibID); err != nil {
					t.Fatal(err)
				}
			} else if !tc.noted {
				a.finishAudit(primaryJob, "failed")
			}
			a.tick(reviewAuditRecheck + time.Second)
			a.tick(reviewAuditRecheck + time.Second)
			a.s.Wait()

			var skipRows, retro int
			if err := a.s.db.R.QueryRow(`SELECT count(*) FROM review_quota_events WHERE round_id = ? AND strategy = ?`, roundID, QuotaStrategySkipped).Scan(&skipRows); err != nil {
				t.Fatal(err)
			}
			if err := a.s.db.R.QueryRow(`SELECT count(*) FROM issues WHERE title LIKE 'Retrospective adversarial review:%'`).Scan(&retro); err != nil {
				t.Fatal(err)
			}
			rv := a.firstReviewer(roundID)
			r := a.round(roundID)

			switch {
			case tc.sibling:
				ra, _ := a.roundAuditRow(roundID)
				if r.state != RoundPending || skipRows != 0 || retro != 0 || ra.id != sibID {
					t.Fatalf("round %q, skip rows %d, retro tasks %d, audit %d; want it pending on sibling %d, unskipped (step %q)", r.state, skipRows, retro, ra.id, sibID, a.step().detail)
				}
				if rv.Status != AuditCancelled {
					t.Fatalf("reviewer status = %q, want cancelled: the sibling is the round's review", rv.Status)
				}
				if w := a.poll(a.admin, box, RunnerPoll{}); w.Job != nil && agentJobOf(t, w.Job).CLI == "claude" {
					t.Fatalf("a runner was handed the Claude reviewer's job %d", w.Job.ID)
				}
				return
			case tc.skips:
				if r.state != RoundDone || skipRows != 1 || retro != 1 {
					t.Fatalf("round %q, skip rows %d, retro tasks %d; want skipped with one retro task (step %q)", r.state, skipRows, retro, a.step().detail)
				}
				if rv.Status != AuditCancelled {
					t.Fatalf("reviewer status = %q, want cancelled before a runner spends quota on it", rv.Status)
				}
				if w := a.poll(a.admin, box, RunnerPoll{}); w.Job != nil {
					t.Fatalf("a runner was handed %s job %d after the skip", w.Job.Kind, w.Job.ID)
				}
				return
			case tc.ends:
				if r.state != RoundDone || skipRows != 0 || retro != 0 {
					t.Fatalf("round %q, skip rows %d, retro tasks %d; want it ended on its clean reviewer, unskipped (step %q)", r.state, skipRows, retro, a.step().detail)
				}
				return
			}
			if r.state != RoundPending {
				t.Fatalf("round state = %q, want pending: its reviewer is its review", r.state)
			}
			if skipRows != 0 || retro != 0 {
				t.Fatalf("skipped_low_quota rows = %d, retro tasks = %d; want none", skipRows, retro)
			}
			if rv.Status == AuditCancelled {
				t.Fatalf("reviewer = %+v, want it left alone", rv)
			}
			plan, err := a.s.planReview(a.ctx, a.step(), r, a.clockNow().UnixMilli())
			if err != nil {
				t.Fatal(err)
			}
			if plan.done {
				t.Fatalf("plan = %+v: the round ended without its reviewer", plan)
			}
			if tc.reviewer == "finding" && !strings.Contains(plan.prompt, "Lost update on merge") {
				t.Fatalf("the reviewer's finding isn't put to the session: %+v", plan)
			}
			if (tc.reviewer == "running" || tc.reviewer == "unsettled") && !strings.Contains(plan.wait, a.s.reviewerLabel(a.ctx, rv)) {
				t.Fatalf("the round doesn't wait for its reviewer: %+v", plan)
			}
		})
	}
}

// TestLowQuotaNeverSkipsASessionReviewedRound: a round the person set to
// review itself (review_model "session") asks no other model, so it is no
// Claude fallback for the low-quota skip to stand in for. Planned again while
// the session is busy, with quota low, it is still the session's own review:
// no skip, no retrospective task, no quota event (audit 4029.1).
func TestLowQuotaNeverSkipsASessionReviewedRound(t *testing.T) {
	a, _ := auditAPEnv(t)
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{Merge: true,
		Limits: AutopilotLimits{ReviewModel: ptrOf("session")}}); err != nil {
		t.Fatal(err)
	}
	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Session reviews itself", Agent: "claude"})
	a.finish(first.Key)
	a.grokPR(first.ID, 7, "abc111")
	a.stopWith("Shipped as #7.")
	roundID := a.step().reviewID.Int64
	fiveReset := a.clockNow().Add(2 * time.Hour).UTC().Truncate(time.Second)
	if _, err := a.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?)`,
		a.admin.User.ID, a.clockNow().UnixMilli(), "five_hour", 87.0, fiveReset.UnixMilli(), "box"); err != nil {
		t.Fatal(err)
	}
	for pass := range 2 {
		plan, err := a.s.planReview(a.ctx, a.step(), a.round(roundID), a.clockNow().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		if plan.done || plan.prompt == "" {
			t.Fatalf("pass %d: plan = %+v, want the session's own review", pass+1, plan)
		}
	}
	if note := a.roundNote(roundID); note != reviewBySession {
		t.Fatalf("note = %q, want %q", note, reviewBySession)
	}
	var events, retro int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM review_quota_events WHERE round_id = ?`, roundID).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM issues WHERE title LIKE 'Retrospective adversarial review:%'`).Scan(&retro); err != nil {
		t.Fatal(err)
	}
	if events != 0 || retro != 0 || a.round(roundID).state != RoundPending {
		t.Fatalf("quota events %d, retro tasks %d, round %q; want none, none, pending", events, retro, a.round(roundID).state)
	}
}

// TestLowQuotaIdleReviewerWithdrawnWhileTheAuditGoesOn: a Claude reviewer
// asked for beside the round's audit, early and not yet taken, when quota
// runs low while the audit still runs well inside the round's patience. The
// audit costs no Claude quota and isn't late, so the round waits for it: the
// idle reviewer is withdrawn (no runner spends the quota on it) and nothing is
// skipped (audit 4029.2). Once the audit is late, the round skips, as a
// timed-out audit.
func TestLowQuotaIdleReviewerWithdrawnWhileTheAuditGoesOn(t *testing.T) {
	a, box := auditAPEnv(t)
	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Reviewer asked early", Agent: "claude", Priority: "urgent"})
	a.finish(first.Key)
	a.grokPR(first.ID, 7, "abc222")
	a.stopWith("Shipped as #7.")
	st := a.step()
	roundID := st.reviewID.Int64
	a.tick(61 * time.Second)
	a.s.Wait()
	if a.poll(a.admin, box, RunnerPoll{}).Job == nil {
		t.Fatal("no audit job")
	}
	// As when the audit's odds read unlikely: the reviewer starts beside it.
	if _, err := a.s.auditForRound(a.ctx, st, a.round(roundID), roundBeforePR(a.ctx, a.s.db.R, roundID), reviewerAuditKey); err != nil {
		t.Fatal(err)
	}
	fiveReset := a.clockNow().Add(3 * time.Hour).UTC().Truncate(time.Second)
	if _, err := a.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?)`,
		a.admin.User.ID, a.clockNow().UnixMilli(), "five_hour", 87.0, fiveReset.UnixMilli(), "box"); err != nil {
		t.Fatal(err)
	}
	a.tick(reviewAuditRecheck + time.Second)
	a.s.Wait()

	skipRows := func() int {
		t.Helper()
		var n int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM review_quota_events WHERE round_id = ? AND strategy = ?`, roundID, QuotaStrategySkipped).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if r := a.round(roundID); r.state != RoundPending || skipRows() != 0 {
		t.Fatalf("round %q with %d skip rows; want it pending on its audit (step %q)", r.state, skipRows(), a.step().detail)
	}
	if _, audit := a.roundAuditRow(roundID); audit == nil || audit.Status != AuditRunning {
		t.Fatalf("round audit %+v; want it still running", audit)
	}
	if rv := a.firstReviewer(roundID); rv.Status != AuditCancelled {
		t.Fatalf("reviewer = %+v, want withdrawn before a runner spends quota on it", rv)
	}

	// Past the round's patience with the audit still running: the skip.
	for range 7 {
		a.tick(10 * time.Minute)
	}
	a.s.Wait()
	var trigger string
	if err := a.s.db.R.QueryRow(`SELECT trigger_source FROM review_quota_events WHERE round_id = ? AND strategy = ?`, roundID, QuotaStrategySkipped).Scan(&trigger); err != nil {
		t.Fatalf("no skip once the audit was late: %v (round %q, step %q)", err, a.round(roundID).state, a.step().detail)
	}
	if trigger != QuotaTriggerOpenLLMsTimeout {
		t.Fatalf("trigger = %q, want %q", trigger, QuotaTriggerOpenLLMsTimeout)
	}
}

// TestLowQuotaWithdrawnReviewerIsAskedAgainOnceQuotaRecovers: a Claude
// reviewer withdrawn for low quota while the round's audit still had time
// withdraws nothing for good. Quota recovers, then the audit fails and no
// other audit can answer: the round asks a fresh Claude reviewer, as it would
// have with no withdrawal, rather than handing the change to the session to
// review itself (audit 4056.1). And a round withdraws once: the fresh
// reviewer, asked knowing quota's state, stands when quota reads low again,
// rather than being asked and withdrawn on every pass.
func TestLowQuotaWithdrawnReviewerIsAskedAgainOnceQuotaRecovers(t *testing.T) {
	a, box := auditAPEnv(t)
	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Reviewer asked early", Agent: "claude", Priority: "urgent"})
	a.finish(first.Key)
	a.grokPR(first.ID, 7, "abc333")
	a.stopWith("Shipped as #7.")
	st := a.step()
	roundID := st.reviewID.Int64
	a.tick(61 * time.Second)
	a.s.Wait()
	primaryJob := a.poll(a.admin, box, RunnerPoll{}).Job
	if primaryJob == nil {
		t.Fatal("no audit job")
	}
	if _, err := a.s.auditForRound(a.ctx, st, a.round(roundID), roundBeforePR(a.ctx, a.s.db.R, roundID), reviewerAuditKey); err != nil {
		t.Fatal(err)
	}
	// The low samples are of one five-hour window; the healthy one is of the
	// next (a reading within a window only climbs).
	sample := func(pct float64, in time.Duration) {
		t.Helper()
		reset := a.clockNow().Add(in).UTC().Truncate(time.Second)
		if _, err := a.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?)`,
			a.admin.User.ID, a.clockNow().UnixMilli(), "five_hour", pct, reset.UnixMilli(), "box"); err != nil {
			t.Fatal(err)
		}
	}
	plan := func() reviewPlan {
		t.Helper()
		p, err := a.s.planReview(a.ctx, a.step(), a.round(roundID), a.clockNow().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	withdrawn := a.firstReviewer(roundID)
	sample(87, 3*time.Hour)
	a.tick(time.Second)
	plan()
	if rv := a.firstReviewer(roundID); rv.ID != withdrawn.ID || rv.Status != AuditCancelled {
		t.Fatalf("reviewer = %+v, want #%d withdrawn for low quota", rv, withdrawn.ID)
	}
	if r := a.round(roundID); r.state != RoundPending {
		t.Fatalf("round %q, want pending on its audit", r.state)
	}

	// Quota recovers; the audit fails, and the round may ask no other.
	a.tick(time.Minute)
	sample(10, 5*time.Hour)
	a.finishAudit(primaryJob, "failed")
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET audit_alt = 'tried' WHERE id = ?`, roundID); err != nil {
		t.Fatal(err)
	}
	p := plan()
	if p.prompt != "" || p.done {
		t.Fatalf("plan = %+v, want a wait for a fresh Claude reviewer, not the session's own review (round %q, note %q)", p, a.round(roundID).state, a.roundNote(roundID))
	}
	fresh, err := a.s.roundReviewer(a.ctx, roundID)
	if err != nil || fresh == nil || fresh.ID == withdrawn.ID || !reviewerIdle(fresh) {
		t.Fatalf("reviewer = %+v (%v), want a fresh one queued after #%d", fresh, err, withdrawn.ID)
	}
	if !strings.Contains(p.wait, a.s.reviewerLabel(a.ctx, fresh)) {
		t.Fatalf("plan = %+v, want it waiting for %s", p, a.s.reviewerLabel(a.ctx, fresh))
	}
	var events int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM review_quota_events WHERE round_id = ?`, roundID).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 0 {
		t.Fatalf("%d quota events, want none: quota was healthy", events)
	}

	// Quota low again: the fresh reviewer stands.
	a.tick(time.Minute)
	sample(87, 5*time.Hour)
	plan()
	if rv, err := a.s.roundReviewer(a.ctx, roundID); err != nil || rv == nil || rv.ID != fresh.ID || rv.Status == AuditCancelled {
		t.Fatalf("reviewer = %+v (%v), want #%d left to run", rv, err, fresh.ID)
	}
}

// firstReviewer is the first Claude reviewer the round asked for: its
// standing one, or the one withdrawn for low quota (its key released,
// reviewerWithdrawnKeys).
func (a *apEnv) firstReviewer(roundID int64) *CodeAudit {
	a.t.Helper()
	from, to := reviewerWithdrawnKeys(roundID)
	var id int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ? OR (request_key >= ? AND request_key < ?) ORDER BY id LIMIT 1`,
		fmt.Sprintf(reviewerAuditKey, roundID), from, to).Scan(&id); err != nil {
		a.t.Fatalf("no reviewer for round %d: %v", roundID, err)
	}
	rv, err := a.s.auditRow(a.ctx, id)
	if err != nil {
		a.t.Fatal(err)
	}
	return rv
}
