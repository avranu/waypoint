package core

import (
	"database/sql"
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
		rows, err := a.s.db.R.Query(`SELECT target_family FROM code_audits WHERE request_key LIKE ? ORDER BY id`, roundFamilyPrefix(roundID))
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
	if _, err := a.s.requestRoundAudit(withQuotaSkipOnly(a.ctx), round, AuditInput{requestKey: fmt.Sprintf(reviewerAuditKey, roundID)}); err == nil {
		t.Fatal("a skip-only pass asked for a Claude reviewer")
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
// spends the quota on it (audit 3976.1).
func TestLowQuotaSkipLeavesAStartedClaudeReviewerTheRound(t *testing.T) {
	cases := []struct {
		name     string
		pct      float64 // the five-hour sample: 93 is past the 90% cap (paused), 87 only low
		reviewer string  // "finding", "clean", "running", "queued"
		skips    bool
		ends     bool // the round ends without a skip
	}{
		{name: "finished with a finding", pct: 93, reviewer: "finding"},
		{name: "running", pct: 93, reviewer: "running"},
		{name: "finished clean, paused", pct: 93, reviewer: "clean", ends: true},
		{name: "queued, paused", pct: 93, reviewer: "queued", skips: true},
		{name: "queued, low", pct: 87, reviewer: "queued", skips: true},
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

			fiveReset := a.clockNow().Add(3 * time.Hour).UTC().Truncate(time.Second)
			if _, err := a.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?)`,
				a.admin.User.ID, a.clockNow().UnixMilli(), "five_hour", tc.pct, fiveReset.UnixMilli(), "box"); err != nil {
				t.Fatal(err)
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
			}
			a.finishAudit(primaryJob, "failed")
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
			rv, err := a.s.roundReviewer(a.ctx, roundID)
			if err != nil || rv == nil {
				t.Fatalf("reviewer = %+v (%v)", rv, err)
			}
			r := a.round(roundID)

			switch {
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
			if tc.reviewer == "running" && !strings.Contains(plan.wait, reviewerLabel(rv)) {
				t.Fatalf("the round doesn't wait for its reviewer: %+v", plan)
			}
		})
	}
}
