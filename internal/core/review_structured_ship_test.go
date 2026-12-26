package core

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"
)

func insertStructuredFallback(t *testing.T, a *apEnv, issueID int64) {
	t.Helper()
	var pid int64
	if err := a.s.db.R.QueryRow(`SELECT project_id FROM issues WHERE id = ?`, issueID).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	now := a.s.nowMS()
	if _, err := a.s.db.W.Exec(`INSERT INTO structured_stage_runs
		(issue_id, project_id, stage_index, stage_id, stage_name, state, review_enabled, blind, max_rounds, reflexion_json, updated_at)
		VALUES (?, ?, 0, 'plan', 'Plan', ?, 1, 1, 2, '[]', ?),
		       (?, ?, 1, 'ship', 'Verify & Ship', ?, 0, 1, 1, '[]', ?)`,
		issueID, pid, StructuredStageFallback, now, issueID, pid, StructuredStageWorking, now); err != nil {
		t.Fatal(err)
	}
	need, err := a.s.structuredRequiresShipReview(a.ctx, issueID)
	if err != nil || !need {
		t.Fatalf("setup: structuredRequiresShipReview = (%v, %v), want (true, nil)", need, err)
	}
}

func setupCLIPolledStructuredEnv(t *testing.T, branch string) (*apEnv, *shipForge, *Actor, *IssueDetail) {
	t.Helper()
	a, _, g := firstEnv(t)
	// Keep only the remote audit runner (no local tmux FeatureAutopilot runner).
	if _, err := a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`); err != nil {
		t.Fatal(err)
	}
	g.heads[branch] = shippedHead
	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "antigravity-thr-"+branch, "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid
	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Task " + branch, Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	insertStructuredFallback(t, a, task.ID)
	return a, g, ag, task
}

func deliverOneFindingRound(t *testing.T, a *apEnv, ag *Actor, task *IssueDetail, branch string) (roundID, auditID int64) {
	t.Helper()
	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto,
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil {
		t.Fatalf("initial ship: %v", err)
	}
	if res.Held == "" || res.Pull != nil {
		t.Fatalf("expected held pre-PR ship, got %+v", res)
	}
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&roundID); err != nil {
		t.Fatal(err)
	}
	a.tick(time.Second)
	a.s.Wait()
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE ? ORDER BY id DESC LIMIT 1`, fmt.Sprintf("review-round:%d%%", roundID)).Scan(&auditID); err != nil {
		t.Fatalf("expected review audit for round %d: %v", roundID, err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1 issue', to_sha = ?, finished_at = ? WHERE id = ?`,
		shippedHead, a.s.nowMS(), auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 1, 'Stale overlap check', 'internal/core/overlap.go', 42, 'high', 'Potential edge case.')`, auditID); err != nil {
		t.Fatal(err)
	}
	a.tick(reviewAuditRecheck + time.Second)
	var state string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != RoundRunning {
		t.Fatalf("round %d state = %q after deliverCLIReview, want %q", roundID, state, RoundRunning)
	}
	return roundID, auditID
}

// WP-2834: on a task whose structured workflow fell back to full pre-PR review
// (structuredRequiresShipReview == true), a non-Claude (cliPolledSession)
// session must be able to report and settle an in-flight RoundRunning review
// round via wp ship (ShipAuto or ShipReview without --force) instead of getting
// trapped in "A review of this change is already under way".
func TestCLIPolledStructuredFallbackShipReportsRunningRound(t *testing.T) {
	for _, tc := range []struct {
		name   string
		review string
	}{
		{name: "ShipAuto reports RoundRunning", review: ShipAuto},
		{name: "ShipReview without force reports RoundRunning on cliPolledSession", review: ShipReview},
	} {
		t.Run(tc.name, func(t *testing.T) {
			branch := "wp-2834-" + tc.review
			a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
			roundID, auditID := deliverOneFindingRound(t, a, ag, task, branch)

			// 1. Before marking the finding, shipping must report the undecided
			// finding (HeldNeedsAgent=true), not trap the agent with "already under way".
			summary := "Addressed all findings."
			res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
				Issue: task.Key, For: task.Key, Review: tc.review,
				HeadSHA: shippedHead, HeadTime: shippedHeadTime, Summary: &summary,
			})
			if err != nil {
				t.Fatalf("ship with undecided finding: %v", err)
			}
			if res.Pull != nil || !res.HeldNeedsAgent || !strings.Contains(res.Held, fmt.Sprintf("audit #%d", auditID)) {
				t.Fatalf("expected undecided finding hold, got %+v", res)
			}
			if strings.Contains(res.Notice, "already under way") {
				t.Fatalf("trapped in already-under-way notice: %+v", res)
			}

			// 2. Mark the finding rejected and ship again: reviewAgain settles
			// the RoundRunning round (queueing mark check or opening the PR).
			if _, err := a.s.MarkAuditFindings(a.ctx, ag, MarkFindings{
				IDs: []string{fmt.Sprintf("%d.1", auditID)}, State: "rejected", Note: "false positive: guarded by lock",
			}); err != nil {
				t.Fatalf("mark finding: %v", err)
			}
			res, err = a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
				Issue: task.Key, For: task.Key, Review: tc.review,
				HeadSHA: shippedHead, HeadTime: shippedHeadTime, Summary: &summary,
			})
			if err != nil {
				t.Fatalf("ship after marking finding: %v", err)
			}
			if strings.Contains(res.Notice, "already under way") {
				t.Fatalf("still trapped in already-under-way notice after marking findings: %+v", res)
			}

			// Summary must be persisted onto before_pr.
			bp := roundBeforePR(a.ctx, a.s.db.R, roundID)
			if bp == nil || bp.Summary != summary {
				t.Fatalf("before_pr.Summary = %v, want %q", bp, summary)
			}

			// If checkMarks queued a check audit, finish it cleanly and let
			// autopilot open the PR; otherwise the PR opened directly.
			if res.Pull == nil {
				if res.Held == "" || res.HeldNeedsAgent {
					t.Fatalf("expected idle mark-check hold (Held != '', HeldNeedsAgent=false), got %+v", res)
				}
				a.s.Wait()
				var checkID int64
				if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ? ORDER BY id DESC LIMIT 1`,
					fmt.Sprintf(checkAuditKey, roundID)).Scan(&checkID); err != nil {
					t.Fatalf("expected either opened PR or queued mark check audit, got res=%+v (err=%v)", res, err)
				}
				if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Marks agreed', to_sha = ?, finished_at = ? WHERE id = ?`,
					shippedHead, a.s.nowMS(), checkID); err != nil {
					t.Fatal(err)
				}
				a.tick(reviewAuditRecheck + time.Second)
				a.s.Wait()
			}

			created, _, _, _ := g.snapshot()
			if len(created) != 1 {
				t.Fatalf("opened %d PRs, want 1", len(created))
			}
			var decisions int
			if err := a.s.db.R.QueryRow(`SELECT count(*) FROM review_again_decisions WHERE round_id = ?`, roundID).Scan(&decisions); err != nil || decisions != 1 {
				t.Fatalf("review_again_decisions count = (%d, %v), want 1", decisions, err)
			}
			// Round must NOT have failed or stopped with skipReviewRefused.
			bpAfter := roundBeforePR(a.ctx, a.s.db.R, roundID)
			if bpAfter != nil && bpAfter.ShipStop != "" {
				t.Fatalf("unexpected ship_stop = %q", bpAfter.ShipStop)
			}
		})
	}

	t.Run("ShipReview with force still replaces RoundRunning on cliPolledSession", func(t *testing.T) {
		branch := "wp-2834-force"
		a, _, ag, task := setupCLIPolledStructuredEnv(t, branch)
		roundID, _ := deliverOneFindingRound(t, a, ag, task, branch)

		res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
			Issue: task.Key, For: task.Key, Review: ShipReview, Force: true,
			HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		})
		if err != nil {
			t.Fatalf("forced ship: %v", err)
		}
		if res.Pull != nil || !strings.Contains(res.Notice, "replaced") {
			t.Fatalf("expected replaced round hold, got %+v", res)
		}
		var state string
		if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != RoundInterrupted {
			t.Fatalf("replaced round state = %q, want %q", state, RoundInterrupted)
		}
	})
}

// WP-2834: keeping ShipAuto intact on structuredRequiresShipReview tasks must
// never allow bypassing mandatory pre-PR review (off lim.Review, triage skip
// rules, ShipSkip, prior skipped/interrupted/unstarted-failed rounds).
func TestStructuredFallbackStillEnforcesMandatoryReview(t *testing.T) {
	t.Run("lim.Review off and triage skip cannot bypass review", func(t *testing.T) {
		branch := "wp-2834-enforce-settings"
		a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
		// Turn off autopilot pre-PR reviews and turn on triage skip for docs.
		if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
			Limits: AutopilotLimits{Review: ptrOf(false), ReviewSkip: ptrOf(ReviewSkipOn)},
		}); err != nil {
			t.Fatal(err)
		}

		// ShipSkip is still permanently refused.
		if _, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: branch, Title: task.Title, Body: "Docs.",
			Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "just docs",
			Change: docsChange(), HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		}); err == nil || !shipRefused(err) {
			t.Fatalf("ShipSkip err = %v, want permanent refusal", err)
		}

		// Plain ShipAuto with docs-only change and lim.Review=false must STILL hold
		// and schedule a mandatory review round (not open unreviewed PR).
		res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: branch, Title: task.Title, Body: "Docs.",
			Issue: task.Key, For: task.Key, Review: ShipAuto,
			Change: docsChange(), HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		})
		if err != nil {
			t.Fatalf("ShipAuto: %v", err)
		}
		if res.Pull != nil || res.Held == "" {
			t.Fatalf("expected mandatory review hold despite lim.Review=false and docs triage, got %+v", res)
		}
		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("opened %d PRs without review, want 0", len(created))
		}
	})

	t.Run("skipped, interrupted, and unstarted-failed rounds cannot bypass review", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			setup func(t *testing.T, a *apEnv, roundID int64)
		}{
			{
				name: "RoundSkipped",
				setup: func(t *testing.T, a *apEnv, roundID int64) {
					if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'skipped', reason = 'autopilot moved on without it' WHERE id = ?`, roundID); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name: "RoundInterrupted at max",
				setup: func(t *testing.T, a *apEnv, roundID int64) {
					var issueID, projID, sessID, runID, userID int64
					var bp string
					if err := a.s.db.R.QueryRow(`SELECT issue_id, project_id, session_id, run_id, user_id, before_pr FROM work_log WHERE id = ?`, roundID).
						Scan(&issueID, &projID, &sessID, &runID, &userID, &bp); err != nil {
						t.Fatal(err)
					}
					if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'interrupted', reason = 'session ended' WHERE id = ?`, roundID); err != nil {
						t.Fatal(err)
					}
					for i := 0; i < reviewInterruptsMax; i++ {
						if _, err := a.s.db.W.Exec(`INSERT INTO work_log(issue_id, project_id, kind, state, session_id, run_id, user_id, agent, reason, before_pr, created_at, updated_at)
							VALUES (?, ?, 'review', 'interrupted', ?, ?, ?, 'google/antigravity', 'session ended', ?, ?, ?)`,
							issueID, projID, sessID, runID, userID, bp, a.s.nowMS(), a.s.nowMS()); err != nil {
							t.Fatal(err)
						}
					}
				},
			},
			{
				name: "unstarted RoundFailed",
				setup: func(t *testing.T, a *apEnv, roundID int64) {
					if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'failed', started_at = NULL, reason = 'failed before start' WHERE id = ?`, roundID); err != nil {
						t.Fatal(err)
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				branch := "wp-2834-state-" + strings.ReplaceAll(strings.ToLower(tc.name), " ", "-")
				a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
				res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
					Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
					Issue: task.Key, For: task.Key, Review: ShipAuto,
					HeadSHA: shippedHead, HeadTime: shippedHeadTime,
				})
				if err != nil || res.Held == "" {
					t.Fatalf("initial ship = (%+v, %v)", res, err)
				}
				var roundID int64
				if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&roundID); err != nil {
					t.Fatal(err)
				}
				tc.setup(t, a, roundID)

				res2, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
					Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
					Issue: task.Key, For: task.Key, Review: ShipAuto,
					HeadSHA: shippedHead, HeadTime: shippedHeadTime,
				})
				if err != nil {
					t.Fatalf("second ship: %v", err)
				}
				if res2.Pull != nil || res2.Held == "" {
					t.Fatalf("expected mandatory review re-schedule after %s, got %+v", tc.name, res2)
				}
				if created, _, _, _ := g.snapshot(); len(created) != 0 {
					t.Fatalf("opened %d PRs without review after %s, want 0", len(created), tc.name)
				}
			})
		}
	})

	t.Run("new commit after zero-finding review cannot bypass re-review", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			state    string
			review   string
			headSHA  string
			tipSHA   string
			headTime int64 // 0 = ended/1000 + 60, -1 = literal 0
			emptyTo  bool
			wantHold string
		}{
			{
				name:     "RoundDone ShipAuto with new SHA schedules full review",
				state:    RoundDone,
				review:   ShipAuto,
				headSHA:  "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				wantHold: "end your turn",
			},
			{
				name:     "RoundDone ShipAuto with empty to_sha and new SHA",
				state:    RoundDone,
				review:   ShipAuto,
				headSHA:  "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				emptyTo:  true,
				wantHold: "end your turn",
			},
			{
				name:     "RoundDone ShipAuto with empty HeadSHA and zero HeadTime on moved forge tip",
				state:    RoundDone,
				review:   ShipAuto,
				headSHA:  "",
				tipSHA:   "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				headTime: -1,
				wantHold: "end your turn",
			},
			{
				name:     "RoundRunning cliPolled ShipReview with new SHA",
				state:    RoundRunning,
				review:   ShipReview,
				headSHA:  "cccccccccccccccccccccccccccccccccccccccc",
				wantHold: "end your turn",
			},
			{
				name:     "RoundRunning cliPolled ShipReview with empty to_sha and new SHA",
				state:    RoundRunning,
				review:   ShipReview,
				headSHA:  "cccccccccccccccccccccccccccccccccccccccc",
				emptyTo:  true,
				wantHold: "end your turn",
			},
			{
				name:     "RoundDone ShipAuto older CLI without HeadSHA",
				state:    RoundDone,
				review:   ShipAuto,
				headSHA:  "",
				wantHold: "end your turn",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				branch := "wp-2834-moved-" + strings.ReplaceAll(strings.ToLower(tc.name), " ", "-")
				a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
				res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
					Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
					Issue: task.Key, For: task.Key, Review: ShipAuto,
					HeadSHA: shippedHead, HeadTime: shippedHeadTime,
				})
				if err != nil || res.Held == "" {
					t.Fatalf("initial ship = (%+v, %v)", res, err)
				}
				var roundID, auditID int64
				if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&roundID); err != nil {
					t.Fatal(err)
				}
				a.tick(time.Second)
				a.s.Wait()
				if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE ? ORDER BY id DESC LIMIT 1`, fmt.Sprintf("review-round:%d%%", roundID)).Scan(&auditID); err != nil {
					t.Fatal(err)
				}
				ended := a.s.nowMS()
				toSHA := shippedHead
				if tc.emptyTo {
					toSHA = ""
				}
				if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Looks good', to_sha = ?, finished_at = ? WHERE id = ?`,
					toSHA, ended, auditID); err != nil {
					t.Fatal(err)
				}
				if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, started_at = coalesce(started_at, ?), ended_at = ?, updated_at = ? WHERE id = ?`,
					tc.state, ended-1000, ended, ended, roundID); err != nil {
					t.Fatal(err)
				}
				if tc.headSHA != "" {
					g.heads[branch] = tc.headSHA
				}
				if tc.tipSHA != "" {
					g.tips = map[string]string{branch: tc.tipSHA}
				}
				ht := ended/1000 + 60
				if tc.headTime == -1 {
					ht = 0
				}
				res2, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
					Project: a.p.Key, Head: branch, Title: task.Title, Body: "New changes.",
					Issue: task.Key, For: task.Key, Review: tc.review,
					HeadSHA: tc.headSHA, HeadTime: ht,
				})
				if err != nil {
					t.Fatalf("second ship: %v", err)
				}
				if res2.Pull != nil || !strings.Contains(res2.Held, tc.wantHold) {
					t.Fatalf("expected hold containing %q, got %+v", tc.wantHold, res2)
				}
				if created, _, _, _ := g.snapshot(); len(created) != 0 {
					t.Fatalf("opened %d PRs for unreviewed commit, want 0", len(created))
				}
			})
		}
	})

	t.Run("undecided findings past heldScreenWait cannot silently release on fallback task", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			state  string
			review string
		}{
			{name: "RoundRunning ShipAuto", state: RoundRunning, review: ShipAuto},
			{name: "started RoundFailed ShipAuto", state: RoundFailed, review: ShipAuto},
			{name: "RoundRunning cliPolled ShipReview", state: RoundRunning, review: ShipReview},
		} {
			t.Run(tc.name, func(t *testing.T) {
				branch := "wp-2834-undecided-" + strings.ReplaceAll(strings.ToLower(tc.name), " ", "-")
				a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
				roundID, auditID := deliverOneFindingRound(t, a, ag, task, branch)
				old := a.clockNow().Add(-heldScreenWait - time.Minute).UnixMilli()
				if tc.state == RoundFailed {
					if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'failed', started_at = ?, ended_at = ?, reason = 'no report came back' WHERE id = ?`, old-1000, old, roundID); err != nil {
						t.Fatal(err)
					}
				} else {
					if _, err := a.s.db.W.Exec(`UPDATE work_log SET started_at = ?, created_at = ? WHERE id = ?`, old, old, roundID); err != nil {
						t.Fatal(err)
					}
				}

				res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
					Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
					Issue: task.Key, For: task.Key, Review: tc.review,
					HeadSHA: shippedHead, HeadTime: shippedHeadTime,
				})
				if err != nil {
					t.Fatalf("ship past heldScreenWait: %v", err)
				}
				if res.Pull != nil || !res.HeldNeedsAgent || !strings.Contains(res.Held, fmt.Sprintf("audit #%d", auditID)) {
					t.Fatalf("expected undecided findings hold past heldScreenWait, got %+v", res)
				}
				if created, _, _, _ := g.snapshot(); len(created) != 0 {
					t.Fatalf("opened %d PRs despite undecided findings past heldScreenWait, want 0", len(created))
				}
			})
		}
	})

	t.Run("direct lim.Review off, ownReview, Force with ShipAuto, and existing PR enforce mandatory review", func(t *testing.T) {
		// 1. Direct lim.Review = false without docs change still holds.
		branch := "wp-2834-lim-off"
		a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
		if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
			Limits: AutopilotLimits{Review: ptrOf(false)},
		}); err != nil {
			t.Fatal(err)
		}
		// Insert a fresh ownReview row; mandatory review must NOT substitute it.
		var runID int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM agent_runs WHERE issue_id = ? AND ended_at IS NULL ORDER BY id DESC LIMIT 1`, task.ID).Scan(&runID); err != nil {
			t.Fatal(err)
		}
		now := a.s.nowMS()
		if _, err := a.s.db.W.Exec(`INSERT INTO work_log(issue_id, project_id, kind, state, session_id, run_id, user_id, agent, body, found, read_state, created_at, ended_at, updated_at)
			VALUES (?, ?, ?, 'done', ?, ?, ?, 'google/antigravity', 'own review found nothing', 0, 'done', ?, ?, ?)`,
			task.ID, a.p.ID, WorkOwnReview, ag.Session, runID, a.admin.User.ID, now, now, now); err != nil {
			t.Fatal(err)
		}
		res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: branch, Title: task.Title, Body: "Code change.",
			Issue: task.Key, For: task.Key, Review: ShipAuto,
			HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		})
		if err != nil || res.Pull != nil || res.Held == "" {
			t.Fatalf("expected mandatory review hold despite lim.Review=false and ownReview, got (%+v, %v)", res, err)
		}
		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("opened %d PRs, want 0", len(created))
		}

		// 2. Force: true with ShipAuto on RoundRunning replaces the round.
		branchForce := "wp-2834-auto-force"
		af, _, agf, taskf := setupCLIPolledStructuredEnv(t, branchForce)
		roundID, _ := deliverOneFindingRound(t, af, agf, taskf, branchForce)
		resF, err := af.s.OpenPullRequest(af.ctx, agf, OpenPRInput{
			Project: af.p.Key, Head: branchForce, Title: taskf.Title, Body: "Changes.",
			Issue: taskf.Key, For: taskf.Key, Review: ShipAuto, Force: true,
			HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		})
		if err != nil || resF.Pull != nil || !strings.Contains(resF.Notice, "replaced") {
			t.Fatalf("Force with ShipAuto = (%+v, %v), want replaced hold", resF, err)
		}
		var state string
		if err := af.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil || state != RoundInterrupted {
			t.Fatalf("replaced round state = (%q, %v), want %q", state, err, RoundInterrupted)
		}

		// 3. Existing open PR on fallback task holds on initial ShipAuto and settles RoundRunning.
		branchEx := "wp-2834-existing"
		ae, ge, age, taske := setupCLIPolledStructuredEnv(t, branchEx)
		repos, err := ae.s.ListProjectRepos(ae.ctx, ae.admin, ae.p.Key)
		if err != nil || len(repos) == 0 {
			t.Fatalf("ListProjectRepos: %+v, %v", repos, err)
		}
		f, err := ae.s.forgeByID(ae.ctx, repos[0].ForgeID)
		if err != nil {
			t.Fatal(err)
		}
		fp := &ForgePR{
			Number: 77, Title: "Existing PR", State: "open",
			HeadRef: branchEx, HeadSHA: shippedHead, BaseRef: "main",
			URL: "https://git.example/acme/app/pulls/77",
		}
		ge.prs[mk(f, "acme/app", fp.Number)] = fp
		if _, err := ae.s.recordPR(ae.ctx, f, "acme/app", fp, false); err != nil {
			t.Fatal(err)
		}
		roundEx, auditEx := deliverOneFindingRound(t, ae, age, taske, branchEx)
		// Audit #6175.4: autopilot ticks while finding auditEx.1 is undecided on
		// an existing PR must wait cleanly (ShipTries == 0, ShipErr == "", no
		// false "Waypoint can't open" notice, round still RoundRunning).
		ae.tick(reviewAuditRecheck + time.Second)
		ae.tick(heldShipRetry + time.Minute)
		if bpEx := roundBeforePR(ae.ctx, ae.s.db.R, roundEx); bpEx == nil || bpEx.ShipTries != 0 || bpEx.ShipErr != "" {
			t.Fatalf("existing PR undecided round ticked into ship error: %+v", bpEx)
		}
		var stateEx string
		if err := ae.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundEx).Scan(&stateEx); err != nil || stateEx != RoundRunning {
			t.Fatalf("existing PR round state after ticks = (%q, %v), want %q", stateEx, err, RoundRunning)
		}
		var alertCount int
		if err := ae.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE title LIKE '%can''t open%'`).Scan(&alertCount); err != nil || alertCount != 0 {
			t.Fatalf("false can't-open notifications = (%d, %v), want 0", alertCount, err)
		}

		if _, err := ae.s.MarkAuditFindings(ae.ctx, age, MarkFindings{
			IDs: []string{fmt.Sprintf("%d.1", auditEx)}, State: "rejected", Note: "verified safe",
		}); err != nil {
			t.Fatal(err)
		}
		resEx, err := ae.s.OpenPullRequest(ae.ctx, age, OpenPRInput{
			Project: ae.p.Key, Head: branchEx, Title: taske.Title, Body: "Changes.",
			Issue: taske.Key, For: taske.Key, Review: ShipAuto,
			HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		})
		if err != nil {
			t.Fatalf("existing PR ship after mark: %v", err)
		}
		if strings.Contains(resEx.Notice, "already under way") {
			t.Fatalf("existing PR trapped in already-under-way: %+v", resEx)
		}
		if resEx.Pull != nil || resEx.Held == "" {
			t.Fatalf("existing PR ship after mark must hold for mark check, got %+v", resEx)
		}
		ae.s.Wait()
		var checkID int64
		if err := ae.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ? ORDER BY id DESC LIMIT 1`,
			fmt.Sprintf(checkAuditKey, roundEx)).Scan(&checkID); err != nil {
			t.Fatalf("expected queued mark check on existing PR round %d: %v", roundEx, err)
		}
		// Ticking while check audit is running must also not increment ShipTries.
		ae.tick(reviewAuditRecheck + time.Second)
		if bpEx := roundBeforePR(ae.ctx, ae.s.db.R, roundEx); bpEx == nil || bpEx.ShipTries != 0 || bpEx.ShipErr != "" {
			t.Fatalf("existing PR checking round ticked into ship error: %+v", bpEx)
		}
	})

	// Audit #6175.1: pushing a new commit after a completed RoundDone review
	// with decided findings and a clean mark check must schedule a full new
	// adversarial review round, never a commit-keyed :check:<sha> mark check.
	t.Run("new commit after RoundDone decided findings schedules full review instead of mark check", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			sameHeadTime bool
		}{
			{name: "newer HeadTime", sameHeadTime: false},
			{name: "older HeadTime with moved HeadSHA", sameHeadTime: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				branch := "wp-2834-decided-moved-" + strings.ReplaceAll(strings.ToLower(tc.name), " ", "-")
				a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
				roundID, auditID := deliverOneFindingRound(t, a, ag, task, branch)
				if _, err := a.s.MarkAuditFindings(a.ctx, ag, MarkFindings{
					IDs: []string{fmt.Sprintf("%d.1", auditID)}, State: "rejected", Note: "guarded",
				}); err != nil {
					t.Fatal(err)
				}
				// Seed a clean mark check and completed RoundDone decision at shippedHead.
				ended := a.s.nowMS()
				var projID, forgeID int64
				if err := a.s.db.R.QueryRow(`SELECT project_id, forge_id FROM code_audits WHERE id = ?`, auditID).Scan(&projID, &forgeID); err != nil {
					t.Fatal(err)
				}
				if _, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, title, instructions, models,
					post_comment, fix, status, model, summary, owner_id, request_key, created_at, started_at, finished_at, settled_at, purpose)
					VALUES (?, ?, 'acme/app', 'branch', ?, 'main', ?, 'check', 'check', '["cursor/test"]', 0, 0, 'done', 'cursor/test', 'ok', ?, ?, ?, ?, ?, ?, ?)`,
					projID, forgeID, branch, shippedHead, a.admin.User.ID, fmt.Sprintf(checkAuditKey, roundID), ended-1000, ended-1000, ended, ended, AuditCheck); err != nil {
					t.Fatal(err)
				}
				if _, err := a.s.db.W.Exec(`INSERT INTO review_again_decisions(round_id, issue_id, project_id, audit_id, findings, fixed, rejected, left_open, filed, round_index, yield_p, checked, arm, created_at)
					VALUES (?, ?, ?, ?, 1, 0, 1, 0, 0, 1, 0, 'scored', ?, ?)`,
					roundID, task.ID, projID, auditID, AgainRejected, ended); err != nil {
					t.Fatal(err)
				}
				if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'done', ended_at = ?, updated_at = ?, before_pr = json_set(before_pr, '$.decided_head_sha', ?) WHERE id = ?`,
					ended, ended, shippedHead, roundID); err != nil {
					t.Fatal(err)
				}

				newSHA := "dddddddddddddddddddddddddddddddddddddddd"
				g.heads[branch] = newSHA
				ht := ended/1000 + 60
				if tc.sameHeadTime {
					ht = ended/1000 - 60
				}
				res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
					Project: a.p.Key, Head: branch, Title: task.Title, Body: "New feature commit.",
					Issue: task.Key, For: task.Key, Review: ShipAuto,
					HeadSHA: newSHA, HeadTime: ht,
				})
				if err != nil {
					t.Fatalf("ship new commit: %v", err)
				}
				if res.Pull != nil || !strings.Contains(res.Held, "end your turn") {
					t.Fatalf("expected full review round hold, got %+v", res)
				}
				var rounds int
				if err := a.s.db.R.QueryRow(`SELECT count(*) FROM work_log WHERE kind = 'review' AND issue_id = ?`, task.ID).Scan(&rounds); err != nil || rounds != 2 {
					t.Fatalf("review rounds = (%d, %v), want 2 (full new round scheduled)", rounds, err)
				}
				var commitChecks int
				if err := a.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE request_key LIKE ?`, fmt.Sprintf(checkAuditKey, roundID)+":%").Scan(&commitChecks); err != nil || commitChecks != 0 {
					t.Fatalf("commit-keyed mark checks = (%d, %v), want 0", commitChecks, err)
				}
			})
		}
	})

	// Audit #6175.2: session own-report (own != 0, 0 findings), empty to_sha +
	// empty before_pr.head_sha, and branchTip errors must never fail open.
	t.Run("zero-finding own-review, missing SHAs, and branchTip error fail closed", func(t *testing.T) {
		for _, state := range []string{RoundDone, RoundRunning} {
			t.Run("own-review "+state, func(t *testing.T) {
				branch := "wp-2834-own-" + state
				a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
				res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
					Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
					Issue: task.Key, For: task.Key, Review: ShipAuto,
					HeadSHA: shippedHead, HeadTime: shippedHeadTime,
				})
				if err != nil || res.Held == "" {
					t.Fatalf("initial ship = (%+v, %v)", res, err)
				}
				var roundID int64
				if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&roundID); err != nil {
					t.Fatal(err)
				}
				ended := a.s.nowMS()
				if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, started_at = ?, ended_at = CASE WHEN ? = 'done' THEN ? ELSE NULL END, updated_at = ? WHERE id = ?`,
					state, ended-1000, state, ended, ended, roundID); err != nil {
					t.Fatal(err)
				}
				// Insert an own-report audit with empty to_sha and 0 findings.
				var forgeID int64
				if err := a.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&forgeID); err != nil {
					t.Fatal(err)
				}
				if _, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, title, instructions, models,
					post_comment, fix, status, model, summary, owner_id, request_key, created_at, started_at, finished_at, purpose)
					VALUES (?, ?, 'acme/app', 'branch', ?, 'main', '', 'own', 'own', '[{"cli":"session"}]', 0, 0, 'done', ?, 'clean', ?, ?, ?, ?, ?, ?)`,
					a.p.ID, forgeID, branch, ownReportModel, a.admin.User.ID, fmt.Sprintf(ownReportKey, roundID), ended-500, ended-500, ended, AuditReview); err != nil {
					t.Fatal(err)
				}

				newSHA := "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
				g.heads[branch] = newSHA
				res2, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
					Project: a.p.Key, Head: branch, Title: task.Title, Body: "New changes.",
					Issue: task.Key, For: task.Key, Review: ShipAuto,
					HeadSHA: newSHA, HeadTime: ended/1000 + 60,
				})
				if err != nil {
					t.Fatalf("second ship: %v", err)
				}
				if res2.Pull != nil || res2.Held == "" {
					t.Fatalf("own-review %s allowed unreviewed moved commit: %+v", state, res2)
				}
				if created, _, _, _ := g.snapshot(); len(created) != 0 {
					t.Fatalf("opened %d PRs, want 0", len(created))
				}
			})
		}

		t.Run("missing both to_sha and before_pr head_sha fails closed", func(t *testing.T) {
			branch := "wp-2834-missing-both-shas"
			a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
			res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
				Issue: task.Key, For: task.Key, Review: ShipAuto,
				HeadSHA: "", HeadTime: shippedHeadTime,
			})
			if err != nil || res.Held == "" {
				t.Fatalf("initial ship = (%+v, %v)", res, err)
			}
			var roundID, auditID int64
			if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&roundID); err != nil {
				t.Fatal(err)
			}
			a.tick(time.Second)
			a.s.Wait()
			if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE ? ORDER BY id DESC LIMIT 1`, fmt.Sprintf("review-round:%d%%", roundID)).Scan(&auditID); err != nil {
				t.Fatal(err)
			}
			ended := a.s.nowMS()
			if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'ok', to_sha = '', finished_at = ? WHERE id = ?`, ended, auditID); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'running', started_at = ?, updated_at = ? WHERE id = ?`, ended-1000, ended, roundID); err != nil {
				t.Fatal(err)
			}
			res2, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
				Issue: task.Key, For: task.Key, Review: ShipAuto,
				HeadSHA: "ffffffffffffffffffffffffffffffffffffffff", HeadTime: shippedHeadTime,
			})
			if err != nil {
				t.Fatalf("second ship: %v", err)
			}
			if res2.Pull != nil || !strings.Contains(res2.Held, "end your turn") {
				t.Fatalf("expected new full review round hold on unverifiable SHAs, got %+v", res2)
			}
			if created, _, _, _ := g.snapshot(); len(created) != 0 {
				t.Fatalf("opened %d PRs, want 0", len(created))
			}
			var rounds int
			if err := a.s.db.R.QueryRow(`SELECT count(*) FROM work_log WHERE kind = 'review' AND issue_id = ?`, task.ID).Scan(&rounds); err != nil || rounds != 2 {
				t.Fatalf("review rounds = (%d, %v), want 2", rounds, err)
			}
		})

		t.Run("branchTip error fails closed on mandatory review", func(t *testing.T) {
			branch := "wp-2834-tip-err"
			a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
			res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
				Issue: task.Key, For: task.Key, Review: ShipAuto,
				HeadSHA: shippedHead, HeadTime: shippedHeadTime,
			})
			if err != nil || res.Held == "" {
				t.Fatalf("initial ship = (%+v, %v)", res, err)
			}
			var roundID, auditID int64
			if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&roundID); err != nil {
				t.Fatal(err)
			}
			a.tick(time.Second)
			a.s.Wait()
			if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE ? ORDER BY id DESC LIMIT 1`, fmt.Sprintf("review-round:%d%%", roundID)).Scan(&auditID); err != nil {
				t.Fatal(err)
			}
			ended := a.s.nowMS()
			if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'ok', to_sha = ?, finished_at = ? WHERE id = ?`, shippedHead, ended, auditID); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'running', started_at = ?, updated_at = ? WHERE id = ?`, ended-1000, ended, roundID); err != nil {
				t.Fatal(err)
			}
			g.tipErr = fmt.Errorf("forge 503 unavailable")
			res2, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
				Issue: task.Key, For: task.Key, Review: ShipAuto,
				HeadSHA: "", HeadTime: shippedHeadTime,
			})
			if err == nil || res2 != nil {
				t.Fatalf("expected error on branchTip failure, got (%+v, %v)", res2, err)
			}
			if created, _, _, _ := g.snapshot(); len(created) != 0 {
				t.Fatalf("opened %d PRs despite branchTip error, want 0", len(created))
			}
		})
	})

	// Audit #6175.3: a post-PR review round (before_pr == '') on an open run
	// must never allow ShipReview or requireReview ShipAuto to open a brand-new
	// PR unreviewed.
	t.Run("post-PR round with empty before_pr cannot bypass pre-PR review", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			state  string
			review string
		}{
			{name: "RoundRunning ShipReview", state: RoundRunning, review: ShipReview},
			{name: "RoundRunning ShipAuto requireReview", state: RoundRunning, review: ShipAuto},
			{name: "RoundDone ShipAuto requireReview", state: RoundDone, review: ShipAuto},
		} {
			t.Run(tc.name, func(t *testing.T) {
				branch := "wp-2834-postpr-" + strings.ReplaceAll(strings.ToLower(tc.name), " ", "-")
				a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
				var runID int64
				if err := a.s.db.R.QueryRow(`SELECT id FROM agent_runs WHERE issue_id = ? AND ended_at IS NULL ORDER BY id DESC LIMIT 1`, task.ID).Scan(&runID); err != nil {
					t.Fatal(err)
				}
				now := a.s.nowMS()
				if _, err := a.s.db.W.Exec(`INSERT INTO work_log(issue_id, project_id, kind, state, session_id, run_id, user_id, agent, prompt, before_pr, started_at, created_at, updated_at)
					VALUES (?, ?, 'review', ?, ?, ?, ?, 'google/antigravity', 'post-pr review', '', ?, ?, ?)`,
					task.ID, a.p.ID, tc.state, ag.Session, runID, a.admin.User.ID, now-1000, now-1000, now); err != nil {
					t.Fatal(err)
				}
				res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
					Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
					Issue: task.Key, For: task.Key, Review: tc.review,
					HeadSHA: shippedHead, HeadTime: shippedHeadTime,
				})
				if err != nil {
					t.Fatalf("ship with post-PR round: %v", err)
				}
				if res.Pull != nil || res.Held == "" {
					t.Fatalf("post-PR round bypassed pre-PR review: %+v", res)
				}
				if created, _, _, _ := g.snapshot(); len(created) != 0 {
					t.Fatalf("opened %d PRs unreviewed, want 0", len(created))
				}
				var prePRRounds int
				if err := a.s.db.R.QueryRow(`SELECT count(*) FROM work_log WHERE kind = 'review' AND run_id = ? AND before_pr != ''`, runID).Scan(&prePRRounds); err != nil || prePRRounds != 1 {
					t.Fatalf("scheduled pre-PR rounds = (%d, %v), want 1", prePRRounds, err)
				}
			})
		}
	})

	// Review c12028: direct reviewFirstIntent call with in.facts == nil and
	// requireReview == true must still set noUndecidedRelease and hold past
	// heldScreenWait instead of silently releasing undecided findings.
	t.Run("reviewFirstIntent with nil facts still enforces noUndecidedRelease", func(t *testing.T) {
		branch := "wp-2834-nil-facts"
		a, _, ag, task := setupCLIPolledStructuredEnv(t, branch)
		roundID, auditID := deliverOneFindingRound(t, a, ag, task, branch)
		old := a.clockNow().Add(-heldScreenWait - time.Minute).UnixMilli()
		if _, err := a.s.db.W.Exec(`UPDATE work_log SET started_at = ?, created_at = ? WHERE id = ?`, old, old, roundID); err != nil {
			t.Fatal(err)
		}
		open, held, _, err := a.s.reviewFirstIntent(a.ctx, ag, a.p, OpenPRInput{
			Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
			Issue: task.Key, For: task.Key, Review: ShipAuto, requireReview: true,
			HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		}, "acme/app", branch, "main", 0)
		if err != nil {
			t.Fatalf("reviewFirstIntent: %v", err)
		}
		if open || !strings.Contains(held, fmt.Sprintf("audit #%d", auditID)) {
			t.Fatalf("reviewFirstIntent with nil facts = (open=%v, held=%q), want (false, undecided audit #%d hold)", open, held, auditID)
		}
	})

	// Audit #6207.1: pushing a new commit after a decided RoundRunning review
	// (the state reviewAgain's record() leaves it in) must schedule a full new
	// adversarial review round for both ShipAuto and ShipReview without Force,
	// transitioning the settled RoundRunning round to RoundDone rather than
	// queuing a commit-keyed :check:<sha> mark check.
	t.Run("new commit after decided RoundRunning review schedules full review instead of mark check", func(t *testing.T) {
		for _, review := range []string{ShipAuto, ShipReview} {
			t.Run(review, func(t *testing.T) {
				branch := "wp-2834-decided-running-" + review
				a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
				roundID, auditID := deliverOneFindingRound(t, a, ag, task, branch)
				if _, err := a.s.MarkAuditFindings(a.ctx, ag, MarkFindings{
					IDs: []string{fmt.Sprintf("%d.1", auditID)}, State: "rejected", Note: "guarded",
				}); err != nil {
					t.Fatal(err)
				}
				now := a.s.nowMS()
				var projID, forgeID int64
				if err := a.s.db.R.QueryRow(`SELECT project_id, forge_id FROM code_audits WHERE id = ?`, auditID).Scan(&projID, &forgeID); err != nil {
					t.Fatal(err)
				}
				if _, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, title, instructions, models,
					post_comment, fix, status, model, summary, owner_id, request_key, created_at, started_at, finished_at, settled_at, purpose)
					VALUES (?, ?, 'acme/app', 'branch', ?, 'main', ?, 'check', 'check', '["cursor/test"]', 0, 0, 'done', 'cursor/test', 'ok', ?, ?, ?, ?, ?, ?, ?)`,
					projID, forgeID, branch, shippedHead, a.admin.User.ID, fmt.Sprintf(checkAuditKey, roundID), now-1000, now-1000, now, now, AuditCheck); err != nil {
					t.Fatal(err)
				}
				if _, err := a.s.db.W.Exec(`INSERT INTO review_again_decisions(round_id, issue_id, project_id, audit_id, findings, fixed, rejected, left_open, filed, round_index, yield_p, checked, arm, created_at)
					VALUES (?, ?, ?, ?, 1, 0, 1, 0, 0, 1, 0, 'scored', ?, ?)`,
					roundID, task.ID, projID, auditID, AgainRejected, now); err != nil {
					t.Fatal(err)
				}
				// Keep state = 'running' (exactly as reviewAgain's record() leaves it).
				if _, err := a.s.db.W.Exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.decided_head_sha', ?) WHERE id = ?`,
					shippedHead, roundID); err != nil {
					t.Fatal(err)
				}

				newSHA := "abababababababababababababababababababab"
				g.heads[branch] = newSHA
				res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
					Project: a.p.Key, Head: branch, Title: task.Title, Body: "New commit after decided running round.",
					Issue: task.Key, For: task.Key, Review: review,
					HeadSHA: newSHA, HeadTime: now/1000 + 60,
				})
				if err != nil {
					t.Fatalf("ship new commit (%s): %v", review, err)
				}
				if res.Pull != nil || !strings.Contains(res.Held, "end your turn") {
					t.Fatalf("expected full review round hold (%s), got %+v", review, res)
				}
				var rounds int
				if err := a.s.db.R.QueryRow(`SELECT count(*) FROM work_log WHERE kind = 'review' AND issue_id = ?`, task.ID).Scan(&rounds); err != nil || rounds != 2 {
					t.Fatalf("review rounds = (%d, %v), want 2", rounds, err)
				}
				var r1State string
				if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&r1State); err != nil || r1State != RoundDone {
					t.Fatalf("settled round 1 state = (%q, %v), want %q", r1State, err, RoundDone)
				}
				if bp1 := roundBeforePR(a.ctx, a.s.db.R, roundID); bp1 == nil || !bp1.ShipDone {
					t.Fatalf("superseded round 1 must set ship_done=true so shipSettledRounds ignores it: %+v", bp1)
				}
				// Running shipSettledRounds while round 2 is pending must not
				// resurrect round 1 or open a PR / schedule a spurious round 3.
				a.s.shipSettledRounds(a.ctx)
				if err := a.s.db.R.QueryRow(`SELECT count(*) FROM work_log WHERE kind = 'review' AND issue_id = ?`, task.ID).Scan(&rounds); err != nil || rounds != 2 {
					t.Fatalf("review rounds after shipSettledRounds = (%d, %v), want 2", rounds, err)
				}
				if created, _, _, _ := g.snapshot(); len(created) != 0 {
					t.Fatalf("shipSettledRounds opened %d PRs from superseded round 1, want 0", len(created))
				}
				var commitChecks int
				if err := a.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE request_key LIKE ?`, fmt.Sprintf(checkAuditKey, roundID)+":%").Scan(&commitChecks); err != nil || commitChecks != 0 {
					t.Fatalf("commit-keyed mark checks = (%d, %v), want 0", commitChecks, err)
				}
			})
		}

		// Non-cliPolled (Claude) session with a decided RoundRunning round must
		// also schedule a full new review round on ShipReview with a new commit
		// instead of returning "already under way".
		t.Run("Claude session decided RoundRunning ShipReview schedules new round", func(t *testing.T) {
			a, _, g := firstEnv(t)
			task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Claude decided running", Agent: "claude"})
			if _, err := a.s.AgentTake(a.ctx, a.ag, task.Key, ""); err != nil {
				t.Fatal(err)
			}
			insertStructuredFallback(t, a, task.ID)
			res, err := a.ship(task.Key, ShipAuto)
			if err != nil || res.Held == "" {
				t.Fatalf("initial ship = (%+v, %v)", res, err)
			}
			var roundID int64
			if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&roundID); err != nil {
				t.Fatal(err)
			}
			now := a.s.nowMS()
			var forgeID int64
			if err := a.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&forgeID); err != nil {
				t.Fatal(err)
			}
			var auditID int64
			if err := a.s.db.W.QueryRow(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, title, instructions, models,
				post_comment, fix, status, model, summary, owner_id, request_key, created_at, started_at, finished_at, purpose)
				VALUES (?, ?, 'acme/app', 'branch', 'wp-1-first', 'main', ?, 'review', 'review', '["cursor/test"]', 0, 0, 'done', 'cursor/test', 'ok', ?, ?, ?, ?, ?, ?) RETURNING id`,
				a.p.ID, forgeID, shippedHead, a.admin.User.ID, fmt.Sprintf("review-round:%d", roundID), now-2000, now-2000, now-1000, AuditReview).Scan(&auditID); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, note, decided_at)
				VALUES (?, 1, 'Finding', 'a.go', 1, 'low', 'Detail.', 'rejected', 'guarded', ?)`, auditID, now-500); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`INSERT INTO review_again_decisions(round_id, issue_id, project_id, audit_id, findings, fixed, rejected, left_open, filed, round_index, yield_p, checked, arm, created_at)
				VALUES (?, ?, ?, ?, 1, 0, 1, 0, 0, 1, 0, 'not_asked', ?, ?)`,
				roundID, task.ID, a.p.ID, auditID, AgainRejected, now); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET audit_id = ?, state = 'running', started_at = ?, updated_at = ?, before_pr = json_set(before_pr, '$.decided_head_sha', ?) WHERE id = ?`,
				auditID, now-2000, now, shippedHead, roundID); err != nil {
				t.Fatal(err)
			}
			newSHA := "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"
			g.heads["wp-1-first"] = newSHA
			res2, err := a.ship(task.Key, ShipReview, func(in *OpenPRInput) {
				in.HeadSHA = newSHA
				in.HeadTime = now/1000 + 60
			})
			if err != nil {
				t.Fatalf("Claude ShipReview on moved commit: %v", err)
			}
			if res2.Pull != nil || !strings.Contains(res2.Held, "end your turn") || strings.Contains(res2.Notice, "already under way") {
				t.Fatalf("expected new full review round on Claude decided RoundRunning, got %+v", res2)
			}
			var rounds int
			if err := a.s.db.R.QueryRow(`SELECT count(*) FROM work_log WHERE kind = 'review' AND issue_id = ?`, task.ID).Scan(&rounds); err != nil || rounds != 2 {
				t.Fatalf("rounds = (%d, %v), want 2", rounds, err)
			}
		})

		// Zero-finding own-report with an active/disagreed checkLeftOut mark
		// check must NOT be treated as settled and abandoned when a fix commit
		// is pushed.
		t.Run("zero-finding own-report with active check audit is not abandoned", func(t *testing.T) {
			branch := "wp-2834-own-check-inflight"
			a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
			res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: branch, Title: task.Title, Body: "Initial.",
				Issue: task.Key, For: task.Key, Review: ShipAuto,
				HeadSHA: shippedHead, HeadTime: shippedHeadTime,
			})
			if err != nil || res.Held == "" {
				t.Fatalf("initial ship = (%+v, %v)", res, err)
			}
			var roundID int64
			if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&roundID); err != nil {
				t.Fatal(err)
			}
			ended := a.s.nowMS()
			var forgeID int64
			if err := a.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&forgeID); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'done', started_at = ?, ended_at = ?, read_state = 'done', updated_at = ? WHERE id = ?`,
				ended-2000, ended, ended, roundID); err != nil {
				t.Fatal(err)
			}
			// Own-report audit with 0 findings + a running checkLeftOut check audit.
			if _, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, title, instructions, models,
				post_comment, fix, status, model, summary, owner_id, request_key, created_at, started_at, finished_at, purpose)
				VALUES (?, ?, 'acme/app', 'branch', ?, 'main', ?, 'own', 'own', '[{"cli":"session"}]', 0, 0, 'done', ?, 'clean', ?, ?, ?, ?, ?, ?)`,
				a.p.ID, forgeID, branch, shippedHead, ownReportModel, a.admin.User.ID, fmt.Sprintf(ownReportKey, roundID), ended-1500, ended-1500, ended-1000, AuditReview); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, title, instructions, models,
				post_comment, fix, status, model, summary, owner_id, request_key, created_at, started_at, purpose)
				VALUES (?, ?, 'acme/app', 'branch', ?, 'main', '', 'check', 'check', '["cursor/test"]', 0, 0, 'running', 'cursor/test', '', ?, ?, ?, ?, ?)`,
				a.p.ID, forgeID, branch, a.admin.User.ID, fmt.Sprintf(checkAuditKey, roundID), ended-500, ended-500, AuditCheck); err != nil {
				t.Fatal(err)
			}
			fixSHA := "efefefefefefefefefefefefefefefefefefefef"
			g.heads[branch] = fixSHA
			res2, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: branch, Title: task.Title, Body: "Fix.",
				Issue: task.Key, For: task.Key, Review: ShipAuto,
				HeadSHA: fixSHA, HeadTime: ended/1000 + 60,
			})
			if err != nil {
				t.Fatalf("ship while own-report check running: %v", err)
			}
			if res2.Pull != nil || !strings.Contains(res2.Held, "checking") {
				t.Fatalf("expected mark-check hold on running own-report check, got %+v", res2)
			}
			var rounds int
			if err := a.s.db.R.QueryRow(`SELECT count(*) FROM work_log WHERE kind = 'review' AND issue_id = ?`, task.ID).Scan(&rounds); err != nil || rounds != 1 {
				t.Fatalf("own-report check round abandoned into %d rounds, want 1", rounds)
			}
		})
	})

	// Audit #6207.2: undecided RoundDone rounds (after shipAudited or Claude Stop)
	// must NOT be abandoned when fix commits are pushed or mark checks are
	// running/agreed; they must go through reviewAgain / checkMarks and settle
	// Round 1 instead of scheduling a redundant Round 2.
	t.Run("undecided RoundDone rounds keep in-flight marks and checks on fix commits", func(t *testing.T) {
		for _, review := range []string{ShipAuto, ShipReview} {
			t.Run(review, func(t *testing.T) {
				branch := "wp-2834-undecided-done-" + review
				a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
				// Seed Round 1 in RoundDone with 1 finding at AAA (simulating
				// shipAudited or reviewFirstAtStop before reviewAgain decided it).
				res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
					Project: a.p.Key, Head: branch, Title: task.Title, Body: "Initial.",
					Issue: task.Key, For: task.Key, Review: ShipAuto,
					HeadSHA: shippedHead, HeadTime: shippedHeadTime,
				})
				if err != nil || res.Held == "" {
					t.Fatalf("initial ship = (%+v, %v)", res, err)
				}
				var roundID, auditID int64
				if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&roundID); err != nil {
					t.Fatal(err)
				}
				a.tick(time.Second)
				a.s.Wait()
				if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE ? ORDER BY id DESC LIMIT 1`, fmt.Sprintf("review-round:%d%%", roundID)).Scan(&auditID); err != nil {
					t.Fatal(err)
				}
				ended := a.s.nowMS()
				if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1 issue', to_sha = ?, finished_at = ? WHERE id = ?`,
					shippedHead, ended, auditID); err != nil {
					t.Fatal(err)
				}
				if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
					VALUES (?, 1, 'Minor nit', 'internal/core/a.go', 12, 'low', 'Small issue.')`, auditID); err != nil {
					t.Fatal(err)
				}
				if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'done', started_at = ?, ended_at = ?, read_state = 'done', updated_at = ? WHERE id = ?`,
					ended-1000, ended, ended, roundID); err != nil {
					t.Fatal(err)
				}
				// Mark the finding rejected/fixed and push fix commit BBB after ended.
				if _, err := a.s.MarkAuditFindings(a.ctx, ag, MarkFindings{
					IDs: []string{fmt.Sprintf("%d.1", auditID)}, State: "rejected", Note: "fixed/checked",
				}); err != nil {
					t.Fatal(err)
				}
				fixSHA := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
				g.heads[branch] = fixSHA
				// First ship on fix commit BBB queues check #1 on Round 1 (does NOT schedule Round 2).
				resFix, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
					Project: a.p.Key, Head: branch, Title: task.Title, Body: "Fix commit BBB.",
					Issue: task.Key, For: task.Key, Review: review,
					HeadSHA: fixSHA, HeadTime: ended/1000 + 60,
				})
				if err != nil {
					t.Fatalf("ship fix commit BBB (%s): %v", review, err)
				}
				if resFix.Pull != nil || !strings.Contains(resFix.Held, "checking") {
					t.Fatalf("expected mark-check hold on fix commit BBB (%s), got %+v", review, resFix)
				}
				var rounds int
				if err := a.s.db.R.QueryRow(`SELECT count(*) FROM work_log WHERE kind = 'review' AND issue_id = ?`, task.ID).Scan(&rounds); err != nil || rounds != 1 {
					t.Fatalf("undecided RoundDone abandoned into %d rounds (want 1)", rounds)
				}
				// Complete check #1 cleanly at BBB (DecidedHeadSHA is still "").
				a.s.Wait()
				var checkID int64
				if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, roundID)).Scan(&checkID); err != nil {
					t.Fatalf("expected mark check on round %d: %v", roundID, err)
				}
				if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'ok', to_sha = ?, finished_at = ?, settled_at = ? WHERE id = ?`,
					fixSHA, ended+5000, ended+5000, checkID); err != nil {
					t.Fatal(err)
				}
				// Second ship at BBB must decide Round 1 and open the PR (NOT schedule Round 2).
				resOpen, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
					Project: a.p.Key, Head: branch, Title: task.Title, Body: "Fix commit BBB.",
					Issue: task.Key, For: task.Key, Review: review,
					HeadSHA: fixSHA, HeadTime: ended/1000 + 60,
				})
				if err != nil {
					t.Fatalf("ship after clean check at BBB (%s): %v", review, err)
				}
				if resOpen.Pull == nil {
					t.Fatalf("expected PR to open after clean check on undecided RoundDone (%s), got %+v", review, resOpen)
				}
				if err := a.s.db.R.QueryRow(`SELECT count(*) FROM work_log WHERE kind = 'review' AND issue_id = ?`, task.ID).Scan(&rounds); err != nil || rounds != 1 {
					t.Fatalf("rounds after settling undecided RoundDone = (%d, %v), want 1", rounds, err)
				}
			})
		}
	})

	// Audit #6207.3: matching HeadSHA must not falsely reject on same-second,
	// zero, or slightly skewed HeadTime; check_err CreatePR retry at
	// DecidedHeadSHA must retry cleanly while a new commit schedules a review.
	t.Run("same-second or zero HeadTime with matching SHA and check_err retry do not loop re-reviews", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			headTime int64
			endedMS  int64
		}{
			{name: "same unix second", headTime: shippedHeadTime, endedMS: shippedHeadTime*1000 + 500},
			{name: "zero HeadTime with matching HeadSHA", headTime: 0, endedMS: shippedHeadTime*1000 + 5000},
			{name: "client clock 2s ahead with matching HeadSHA", headTime: shippedHeadTime + 2, endedMS: shippedHeadTime*1000 + 500},
		} {
			t.Run(tc.name, func(t *testing.T) {
				branch := "wp-2834-ts-" + strings.ReplaceAll(strings.ToLower(tc.name), " ", "-")
				a, _, ag, task := setupCLIPolledStructuredEnv(t, branch)
				res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
					Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
					Issue: task.Key, For: task.Key, Review: ShipAuto,
					HeadSHA: shippedHead, HeadTime: shippedHeadTime,
				})
				if err != nil || res.Held == "" {
					t.Fatalf("initial ship = (%+v, %v)", res, err)
				}
				var roundID, auditID int64
				if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&roundID); err != nil {
					t.Fatal(err)
				}
				a.tick(time.Second)
				a.s.Wait()
				if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE ? ORDER BY id DESC LIMIT 1`, fmt.Sprintf("review-round:%d%%", roundID)).Scan(&auditID); err != nil {
					t.Fatal(err)
				}
				if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'clean', to_sha = ?, finished_at = ? WHERE id = ?`,
					shippedHead, tc.endedMS, auditID); err != nil {
					t.Fatal(err)
				}
				if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'done', started_at = ?, ended_at = ?, updated_at = ? WHERE id = ?`,
					tc.endedMS-1000, tc.endedMS, tc.endedMS, roundID); err != nil {
					t.Fatal(err)
				}
				res2, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
					Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
					Issue: task.Key, For: task.Key, Review: ShipAuto,
					HeadSHA: shippedHead, HeadTime: tc.headTime,
				})
				if err != nil {
					t.Fatalf("ship same commit: %v", err)
				}
				if res2.Pull == nil {
					t.Fatalf("same reviewed commit falsely re-reviewed (%s): %+v", tc.name, res2)
				}
			})
		}

		t.Run("check_err CreatePR retry at DecidedHeadSHA opens cleanly while moved commit re-reviews", func(t *testing.T) {
			branch := "wp-2834-checkerr-retry"
			a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
			roundID, auditID := deliverOneFindingRound(t, a, ag, task, branch)
			if _, err := a.s.MarkAuditFindings(a.ctx, ag, MarkFindings{
				IDs: []string{fmt.Sprintf("%d.1", auditID)}, State: "fixed", Note: "Fixed in BBB",
			}); err != nil {
				t.Fatal(err)
			}
			ended := a.s.nowMS()
			var projID int64
			if err := a.s.db.R.QueryRow(`SELECT project_id FROM code_audits WHERE id = ?`, auditID).Scan(&projID); err != nil {
				t.Fatal(err)
			}
			decidedSHA := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			if _, err := a.s.db.W.Exec(`INSERT INTO review_again_decisions(round_id, issue_id, project_id, audit_id, findings, fixed, rejected, left_open, filed, round_index, yield_p, checked, arm, created_at)
				VALUES (?, ?, ?, ?, 1, 1, 0, 0, 0, 1, 0, 'passed', ?, ?)`,
				roundID, task.ID, projID, auditID, AgainEnough, ended); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'done', ended_at = ?, updated_at = ?, before_pr = json_set(before_pr, '$.check_err', 'runner offline', '$.decided_head_sha', ?) WHERE id = ?`,
				ended, ended, decidedSHA, roundID); err != nil {
				t.Fatal(err)
			}
			// Retry at exact DecidedHeadSHA BBB succeeds (opens PR).
			g.heads[branch] = decidedSHA
			resRetry, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: branch, Title: task.Title, Body: "Retry BBB.",
				Issue: task.Key, For: task.Key, Review: ShipAuto,
				HeadSHA: decidedSHA, HeadTime: ended/1000 + 5,
			})
			if err != nil {
				t.Fatalf("retry at DecidedHeadSHA: %v", err)
			}
			if resRetry.Pull == nil {
				t.Fatalf("expected check_err retry at DecidedHeadSHA to open PR, got %+v", resRetry)
			}
			// Pushing a NEW commit CCC after DecidedHeadSHA schedules a full new review.
			movedSHA := "cccccccccccccccccccccccccccccccccccccccc"
			g.heads[branch] = movedSHA
			resMoved, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: branch, Title: task.Title, Body: "Moved CCC.",
				Issue: task.Key, For: task.Key, Review: ShipAuto,
				HeadSHA: movedSHA, HeadTime: ended/1000 + 60,
			})
			if err != nil {
				t.Fatalf("ship moved commit CCC: %v", err)
			}
			if resMoved.Pull != nil || !strings.Contains(resMoved.Held, "end your turn") {
				t.Fatalf("expected new review round on moved commit CCC, got %+v", resMoved)
			}
		})
	})

	// Review c12032 & Audit #6207.4: roundInOf must evaluate open-PR deferral
	// AFTER endedFacts, reviewFacts, and roundCheckState so moved-on sessions
	// settle as PROpen (doNothing, never doReleaseAfterRunEnded) and already-
	// settled RoundRunning rounds without check audits finish via doFinish
	// instead of falling into endOf/RoundFailed and disarming their PR.
	t.Run("roundInOf open-PR deferral handles moved-on sessions and settled cid==0 rounds", func(t *testing.T) {
		t.Run("moved-on session with finished round on open PR stays PROpen (c12032)", func(t *testing.T) {
			branch := "wp-2834-moved-on-open-pr"
			a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
			repos, err := a.s.ListProjectRepos(a.ctx, a.admin, a.p.Key)
			if err != nil || len(repos) == 0 {
				t.Fatal(err)
			}
			f, err := a.s.forgeByID(a.ctx, repos[0].ForgeID)
			if err != nil {
				t.Fatal(err)
			}
			fp := &ForgePR{
				Number: 79, Title: "Open PR", State: "open",
				HeadRef: branch, HeadSHA: shippedHead, BaseRef: "main",
				URL: "https://git.example/acme/app/pulls/79",
			}
			g.prs[mk(f, "acme/app", fp.Number)] = fp
			if _, err := a.s.recordPR(a.ctx, f, "acme/app", fp, false); err != nil {
				t.Fatal(err)
			}
			roundID, _ := deliverOneFindingRound(t, a, ag, task, branch)
			now := a.s.nowMS()
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'done', ended_at = ?, updated_at = ? WHERE id = ?`, now, now, roundID); err != nil {
				t.Fatal(err)
			}
			// Session moves on to a second task while its first run row is still open.
			other := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Other task", Agent: "google/antigravity"})
			if _, err := a.s.AgentTake(a.ctx, ag, other.Key, ""); err != nil {
				t.Fatal(err)
			}
			in, err := a.s.roundInOf(a.ctx, roundID)
			if err != nil {
				t.Fatalf("roundInOf: %v", err)
			}
			if in.RunOpen || !in.PROpen {
				t.Fatalf("moved-on finished round: RunOpen=%v PROpen=%v, want (false, true)", in.RunOpen, in.PROpen)
			}
			if out := decideRound(in); out.Do != doNothing {
				t.Fatalf("decideRound(moved-on open PR) = %+v, want doNothing", out)
			}
		})

		t.Run("settled RoundRunning rounds without check audits stay PROpen and do not fail (6207.4)", func(t *testing.T) {
			for _, tc := range []struct {
				name string
				mode string
			}{
				{name: "zero-finding RoundRunning on open PR", mode: "zero"},
				{name: "confirmed-only decided RoundRunning on open PR", mode: "confirmed"},
				{name: "check_err decided RoundRunning on open PR", mode: "check_err"},
				{name: "taskless zero-finding RoundRunning on open PR", mode: "taskless"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					branch := "wp-2834-settled-propen-" + tc.mode
					a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
					repos, err := a.s.ListProjectRepos(a.ctx, a.admin, a.p.Key)
					if err != nil || len(repos) == 0 {
						t.Fatal(err)
					}
					f, err := a.s.forgeByID(a.ctx, repos[0].ForgeID)
					if err != nil {
						t.Fatal(err)
					}
					fp := &ForgePR{
						Number: 81, Title: "Armed PR", State: "open",
						HeadRef: branch, HeadSHA: shippedHead, BaseRef: "main",
						URL: "https://git.example/acme/app/pulls/81",
					}
					g.prs[mk(f, "acme/app", fp.Number)] = fp
					if _, err := a.s.recordPR(a.ctx, f, "acme/app", fp, false); err != nil {
						t.Fatal(err)
					}
					res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
						Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
						Issue: task.Key, For: task.Key, Review: ShipAuto,
						HeadSHA: shippedHead, HeadTime: shippedHeadTime,
					})
					if err != nil || res.Held == "" {
						t.Fatalf("initial ship = (%+v, %v)", res, err)
					}
					var roundID, auditID int64
					if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&roundID); err != nil {
						t.Fatal(err)
					}
					a.tick(time.Second)
					a.s.Wait()
					if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE ? ORDER BY id DESC LIMIT 1`, fmt.Sprintf("review-round:%d%%", roundID)).Scan(&auditID); err != nil {
						t.Fatal(err)
					}
					now := a.s.nowMS()
					if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'done', to_sha = ?, finished_at = ? WHERE id = ?`,
						shippedHead, now, auditID); err != nil {
						t.Fatal(err)
					}
					if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'running', started_at = ?, updated_at = ? WHERE id = ?`, now-1000, now, roundID); err != nil {
						t.Fatal(err)
					}
					switch tc.mode {
					case "confirmed":
						followup := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Follow-up"})
						if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, issue_id, decided_at)
							VALUES (?, 1, 'Later cleanup', 'a.go', 1, 'low', 'Later.', 'confirmed', ?, ?)`, auditID, followup.ID, now); err != nil {
							t.Fatal(err)
						}
						if _, err := a.s.db.W.Exec(`INSERT INTO review_again_decisions(round_id, issue_id, project_id, audit_id, findings, fixed, rejected, left_open, filed, round_index, yield_p, checked, arm, created_at)
							VALUES (?, ?, ?, ?, 1, 0, 0, 1, 1, 1, 0, 'not_asked', ?, ?)`,
							roundID, task.ID, a.p.ID, auditID, AgainEnough, now); err != nil {
							t.Fatal(err)
						}
					case "check_err":
						if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, note, decided_at)
							VALUES (?, 1, 'Nit', 'a.go', 1, 'low', 'Nit.', 'fixed', 'fixed', ?)`, auditID, now); err != nil {
							t.Fatal(err)
						}
						if _, err := a.s.db.W.Exec(`INSERT INTO review_again_decisions(round_id, issue_id, project_id, audit_id, findings, fixed, rejected, left_open, filed, round_index, yield_p, checked, arm, created_at)
							VALUES (?, ?, ?, ?, 1, 1, 0, 0, 0, 1, 0, 'passed', ?, ?)`,
							roundID, task.ID, a.p.ID, auditID, AgainEnough, now); err != nil {
							t.Fatal(err)
						}
						if _, err := a.s.db.W.Exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.check_err', 'runner offline', '$.decided_head_sha', ?) WHERE id = ?`,
							shippedHead, roundID); err != nil {
							t.Fatal(err)
						}
					case "taskless":
						if _, err := a.s.db.W.Exec(`UPDATE work_log SET issue_id = NULL, run_id = NULL WHERE id = ?`, roundID); err != nil {
							t.Fatal(err)
						}
					}

					in, err := a.s.roundInOf(a.ctx, roundID)
					if err != nil {
						t.Fatalf("roundInOf: %v", err)
					}
					if !in.PROpen {
						t.Fatalf("settled %s round cleared PROpen (would fail via endOf): %+v", tc.mode, in)
					}
					if out := decideRound(in); out.Do != doFinish {
						t.Fatalf("decideRound(settled %s) = %+v, want doFinish", tc.mode, out)
					}
				})
			}
		})

		// Audit #6278.2: a superseded Round 1 on an open PR whose Round 2
		// successor is RoundDone (undecided) or RoundInterrupted must still
		// defer PROpen (doWait) instead of firing doFinish on Round 1.
		t.Run("superseded round on open PR waits when successor is done/interrupted (6278.2)", func(t *testing.T) {
			branch := "wp-2834-superseded-open-pr"
			a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
			repos, err := a.s.ListProjectRepos(a.ctx, a.admin, a.p.Key)
			if err != nil || len(repos) == 0 {
				t.Fatal(err)
			}
			f, err := a.s.forgeByID(a.ctx, repos[0].ForgeID)
			if err != nil {
				t.Fatal(err)
			}
			fp := &ForgePR{
				Number: 83, Title: "Open PR", State: "open",
				HeadRef: branch, HeadSHA: shippedHead, BaseRef: "main",
				URL: "https://git.example/acme/app/pulls/83",
			}
			g.prs[mk(f, "acme/app", fp.Number)] = fp
			if _, err := a.s.recordPR(a.ctx, f, "acme/app", fp, false); err != nil {
				t.Fatal(err)
			}
			r1, audit1 := deliverOneFindingRound(t, a, ag, task, branch)
			now := a.s.nowMS()
			var runID int64
			var rawBP string
			if err := a.s.db.R.QueryRow(`SELECT run_id, before_pr FROM work_log WHERE id = ?`, r1).Scan(&runID, &rawBP); err != nil {
				t.Fatal(err)
			}
			var r2 int64
			if err := a.s.db.W.QueryRow(`INSERT INTO work_log(issue_id, project_id, kind, state, session_id, run_id, user_id, agent, prompt, before_pr, started_at, ended_at, created_at, updated_at)
				VALUES (?, ?, 'review', 'done', ?, ?, ?, 'google/antigravity', 'round 2', ?, ?, ?, ?, ?) RETURNING id`,
				task.ID, a.p.ID, ag.Session, runID, a.admin.User.ID, rawBP, now-500, now, now-500, now).Scan(&r2); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'done', ended_at = ?, updated_at = ? WHERE id = ?`, now-600, now-600, r1); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`INSERT INTO review_again_decisions(round_id, issue_id, project_id, audit_id, findings, fixed, rejected, left_open, filed, round_index, yield_p, checked, arm, next_round_id, created_at)
				VALUES (?, ?, ?, ?, 1, 1, 0, 0, 0, 1, 0.5, 'scored', ?, ?, ?)`,
				r1, task.ID, a.p.ID, audit1, AgainReview, r2, now-600); err != nil {
				t.Fatal(err)
			}
			in, err := a.s.roundInOf(a.ctx, r1)
			if err != nil {
				t.Fatalf("roundInOf(r1): %v", err)
			}
			if !in.Superseded || in.SuccessorLive || in.PROpen {
				t.Fatalf("superseded round 1 facts = (Superseded=%v, SuccessorLive=%v, PROpen=%v), want (true, false, false)", in.Superseded, in.SuccessorLive, in.PROpen)
			}
			if out := decideRound(in); out.Do != doWait {
				t.Fatalf("decideRound(superseded r1) = %+v, want doWait", out)
			}
		})

		// Audit #6278.3: when a newer CheckErr supersedes an earlier clean
		// AuditDone check audit (AAA), roundSettledCoverage must prefer
		// DecidedHeadSHA (BBB) so CreatePR retries at BBB do not re-review.
		t.Run("newer CheckErr supersedes stale AuditDone check ToSHA in roundSettledCoverage (6278.3)", func(t *testing.T) {
			branch := "wp-2834-checkerr-supersedes-check"
			a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
			roundID, auditID := deliverOneFindingRound(t, a, ag, task, branch)
			if _, err := a.s.MarkAuditFindings(a.ctx, ag, MarkFindings{
				IDs: []string{fmt.Sprintf("%d.1", auditID)}, State: "rejected", Note: "verified",
			}); err != nil {
				t.Fatal(err)
			}
			now := a.s.nowMS()
			var projID, forgeID int64
			if err := a.s.db.R.QueryRow(`SELECT project_id, forge_id FROM code_audits WHERE id = ?`, auditID).Scan(&projID, &forgeID); err != nil {
				t.Fatal(err)
			}
			// Earlier clean check #1 finished at shippedHead (AAA) at T1 = now-2000.
			if _, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, title, instructions, models,
				post_comment, fix, status, model, summary, owner_id, request_key, created_at, started_at, finished_at, settled_at, purpose)
				VALUES (?, ?, 'acme/app', 'branch', ?, 'main', ?, 'check', 'check', '["cursor/test"]', 0, 0, 'done', 'cursor/test', 'ok', ?, ?, ?, ?, ?, ?, ?)`,
				projID, forgeID, branch, shippedHead, a.admin.User.ID, fmt.Sprintf(checkAuditKey, roundID), now-2000, now-2000, now-1500, now-1500, AuditCheck); err != nil {
				t.Fatal(err)
			}
			decidedSHA := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			if _, err := a.s.db.W.Exec(`INSERT INTO review_again_decisions(round_id, issue_id, project_id, audit_id, findings, fixed, rejected, left_open, filed, round_index, yield_p, checked, arm, created_at)
				VALUES (?, ?, ?, ?, 1, 0, 1, 0, 0, 1, 0, 'passed', ?, ?)`,
				roundID, task.ID, projID, auditID, AgainRejected, now); err != nil {
				t.Fatal(err)
			}
			// Newer CheckErr at T2 = now-500 >= T1 superseded check #1, with DecidedHeadSHA = BBB.
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'done', ended_at = ?, updated_at = ?, before_pr = json_set(before_pr, '$.check_err', 'runner offline', '$.check_err_at', ?, '$.decided_head_sha', ?) WHERE id = ?`,
				now, now, now-500, decidedSHA, roundID); err != nil {
				t.Fatal(err)
			}
			g.heads[branch] = decidedSHA
			resRetry, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: branch, Title: task.Title, Body: "Retry BBB.",
				Issue: task.Key, For: task.Key, Review: ShipAuto,
				HeadSHA: decidedSHA, HeadTime: now/1000 + 5,
			})
			if err != nil {
				t.Fatalf("OpenPullRequest retry at DecidedHeadSHA: %v", err)
			}
			if strings.Contains(resRetry.Notice, "another is scheduled") {
				t.Fatalf("stale AuditDone check ToSHA overrode newer CheckErr/DecidedHeadSHA and scheduled new review: %+v", resRetry)
			}
			var rounds int
			if err := a.s.db.R.QueryRow(`SELECT count(*) FROM work_log WHERE kind = 'review' AND issue_id = ?`, task.ID).Scan(&rounds); err != nil || rounds != 1 {
				t.Fatalf("rounds = (%d, %v), want 1 (must not schedule full Round 2 on exact DecidedHeadSHA retry)", rounds, err)
			}
		})
	})

	// Audit #6207.5: non-mandatory (strict == false) zero-finding reviews must
	// still propagate branchTip errors and catch commits pushed between
	// audit.finished_at and work_log.ended_at.
	t.Run("non-mandatory zeroFindingMovedHeadHold fails closed on branchTip errors and post-audit commits", func(t *testing.T) {
		t.Run("branchTip error propagates when strict is false", func(t *testing.T) {
			a, _, g := firstEnv(t)
			task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Normal task", Agent: "claude"})
			if _, err := a.s.AgentTake(a.ctx, a.ag, task.Key, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := a.ship(task.Key, ShipAuto); err != nil {
				t.Fatal(err)
			}
			var roundID int64
			if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&roundID); err != nil {
				t.Fatal(err)
			}
			now := a.s.nowMS()
			var forgeID int64
			if err := a.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&forgeID); err != nil {
				t.Fatal(err)
			}
			var auditID int64
			if err := a.s.db.W.QueryRow(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, title, instructions, models,
				post_comment, fix, status, model, summary, owner_id, request_key, created_at, started_at, finished_at, purpose)
				VALUES (?, ?, 'acme/app', 'branch', 'wp-1-first', 'main', ?, 'review', 'review', '["cursor/test"]', 0, 0, 'done', 'cursor/test', 'ok', ?, ?, ?, ?, ?, ?) RETURNING id`,
				a.p.ID, forgeID, shippedHead, a.admin.User.ID, fmt.Sprintf("review-round:%d", roundID), now-2000, now-2000, now-1000, AuditReview).Scan(&auditID); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET audit_id = ?, state = 'done', started_at = ?, ended_at = ?, updated_at = ? WHERE id = ?`,
				auditID, now-2000, now, now, roundID); err != nil {
				t.Fatal(err)
			}
			g.tipErr = fmt.Errorf("forge 503")
			res, err := a.s.OpenPullRequest(a.ctx, a.ag, OpenPRInput{
				Project: a.p.Key, Repo: "acme/app", Head: "wp-1-first", Title: "First",
				Issue: task.Key, For: task.Key, Ready: true, Review: ShipAuto,
				HeadSHA: "", HeadTime: shippedHeadTime,
			})
			if err == nil || res != nil {
				t.Fatalf("expected branchTip error to propagate when strict=false, got (%+v, %v)", res, err)
			}
		})

		t.Run("post-audit pre-end commit held when SHAs absent and strict is false", func(t *testing.T) {
			a, _, g := firstEnv(t)
			task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Normal task 2", Agent: "claude"})
			if _, err := a.s.AgentTake(a.ctx, a.ag, task.Key, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := a.ship(task.Key, ShipAuto); err != nil {
				t.Fatal(err)
			}
			var roundID int64
			if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&roundID); err != nil {
				t.Fatal(err)
			}
			tAudit := a.s.nowMS()
			tCommitSec := tAudit/1000 + 300 // 5m after audit finished
			tRoundEnd := tAudit + 600_000   // 10m after audit finished
			var forgeID int64
			if err := a.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&forgeID); err != nil {
				t.Fatal(err)
			}
			var auditID int64
			if err := a.s.db.W.QueryRow(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, title, instructions, models,
				post_comment, fix, status, model, summary, owner_id, request_key, created_at, started_at, finished_at, purpose)
				VALUES (?, ?, 'acme/app', 'branch', 'wp-1-first', 'main', '', 'review', 'review', '["cursor/test"]', 0, 0, 'done', 'cursor/test', 'ok', ?, ?, ?, ?, ?, ?) RETURNING id`,
				a.p.ID, forgeID, a.admin.User.ID, fmt.Sprintf("review-round:%d", roundID), tAudit-1000, tAudit-1000, tAudit, AuditReview).Scan(&auditID); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET audit_id = ?, state = 'done', started_at = ?, ended_at = ?, updated_at = ?, before_pr = json_set(before_pr, '$.head_sha', '') WHERE id = ?`,
				auditID, tAudit-1000, tRoundEnd, tRoundEnd, roundID); err != nil {
				t.Fatal(err)
			}
			res, err := a.s.OpenPullRequest(a.ctx, a.ag, OpenPRInput{
				Project: a.p.Key, Repo: "acme/app", Head: "wp-1-first", Title: "First",
				Issue: task.Key, For: task.Key, Ready: true, Review: ShipAuto,
				HeadSHA: shippedHead, HeadTime: tCommitSec,
			})
			if err != nil {
				t.Fatalf("ship post-audit commit: %v", err)
			}
			if res.Pull != nil || !strings.Contains(res.Held, "newer commits") {
				t.Fatalf("expected hold for commit pushed between audit.finished_at and work_log.ended_at, got %+v", res)
			}
			if created, _, _, _ := g.snapshot(); len(created) != 0 {
				t.Fatalf("opened %d PRs, want 0", len(created))
			}
		})
	})

	// Audit #6315.1: cleanly agreed checkLeftOut zero-finding own-report rounds
	// are permanently settled (decisions stays 0), so pushing a new commit BBB
	// and running wp ship (requireReview) or wp ship --review schedules Round 2
	// cleanly instead of deadlocking in checkMarks or trapping Claude sessions.
	t.Run("cleanly agreed checkLeftOut zero-finding own-report schedules Round 2 on new commit (6315.1)", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			state  string
			intent string
		}{
			{name: "RoundDone with ShipAuto requireReview", state: RoundDone, intent: ShipAuto},
			{name: "RoundDone with ShipReview", state: RoundDone, intent: ShipReview},
			{name: "RoundRunning with ShipReview", state: RoundRunning, intent: ShipReview},
		} {
			t.Run(tc.name, func(t *testing.T) {
				branch := "wp-2834-clean-checkleftout-" + strings.ReplaceAll(strings.ToLower(tc.name), " ", "-")
				a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
				res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
					Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
					Issue: task.Key, For: task.Key, Review: ShipAuto,
					HeadSHA: shippedHead, HeadTime: shippedHeadTime,
				})
				if err != nil || res.Held == "" {
					t.Fatalf("initial ship = (%+v, %v)", res, err)
				}
				var roundID int64
				if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&roundID); err != nil {
					t.Fatal(err)
				}
				now := a.s.nowMS()
				var forgeID int64
				if err := a.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&forgeID); err != nil {
					t.Fatal(err)
				}
				// Zero-finding own-report audit (:own) at shippedHead (AAA).
				if _, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, title, instructions, models,
					post_comment, fix, status, model, summary, owner_id, request_key, created_at, started_at, finished_at, purpose)
					VALUES (?, ?, 'acme/app', 'branch', ?, 'main', ?, 'own', 'own', '[{"cli":"session"}]', 0, 0, 'done', ?, 'clean', ?, ?, ?, ?, ?, ?)`,
					a.p.ID, forgeID, branch, shippedHead, ownReportModel, a.admin.User.ID, fmt.Sprintf(ownReportKey, roundID), now-3000, now-3000, now-2000, AuditReview); err != nil {
					t.Fatal(err)
				}
				// Cleanly agreed checkLeftOut check audit (AuditDone, 0 findings, to_sha=AAA).
				if _, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, title, instructions, models,
					post_comment, fix, status, model, summary, owner_id, request_key, created_at, started_at, finished_at, settled_at, purpose)
					VALUES (?, ?, 'acme/app', 'branch', ?, 'main', ?, 'check', ?, '["cursor/test"]', 0, 0, 'done', 'cursor/test', 'agreed', ?, ?, ?, ?, ?, ?, ?)`,
					a.p.ID, forgeID, branch, shippedHead, checkInstructions+checkLeftOut, a.admin.User.ID, fmt.Sprintf(checkAuditKey, roundID), now-2000, now-2000, now-1000, now-1000, AuditCheck); err != nil {
					t.Fatal(err)
				}
				if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, started_at = ?, ended_at = CASE WHEN ? = 'done' THEN ? ELSE NULL END, updated_at = ? WHERE id = ?`,
					tc.state, now-3000, tc.state, now-1000, now-1000, roundID); err != nil {
					t.Fatal(err)
				}

				settled, covered, _, err := a.s.roundSettledCoverage(a.ctx, roundID, now-1000, true)
				if err != nil || !settled || !sameSHA(covered, shippedHead) {
					t.Fatalf("roundSettledCoverage = (settled=%v, covered=%q, err=%v), want (true, %s, nil)", settled, covered, err, shippedHead)
				}

				newHead := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
				g.heads[branch] = newHead
				res2, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
					Project: a.p.Key, Head: branch, Title: task.Title, Body: "Commit BBB.",
					Issue: task.Key, For: task.Key, Review: tc.intent,
					HeadSHA: newHead, HeadTime: now/1000 + 10,
				})
				if err != nil {
					t.Fatalf("ship new commit BBB: %v", err)
				}
				if res2.Pull != nil || res2.Held == "" {
					t.Fatalf("expected held Round 2, got %+v", res2)
				}
				if strings.Contains(res2.Held, "no open marks to re-check") || strings.Contains(res2.Notice, "already under way") {
					t.Fatalf("deadlocked instead of scheduling Round 2: %+v", res2)
				}
				var rounds int
				if err := a.s.db.R.QueryRow(`SELECT count(*) FROM work_log WHERE kind = 'review' AND issue_id = ?`, task.ID).Scan(&rounds); err != nil || rounds != 2 {
					t.Fatalf("rounds = (%d, %v), want 2", rounds, err)
				}
			})
		}

		// Guard against 6278.4 regression: zero-finding own-reports with
		// in-flight, disagreed, rejected-but-unscored, or prior-check findings
		// must remain unsettled (settled=false).
		t.Run("non-agreed or finding-bearing checkLeftOut stays unsettled", func(t *testing.T) {
			for _, mode := range []string{"running", "disagreed", "rejected_unscored", "prior_check_finding"} {
				t.Run(mode, func(t *testing.T) {
					branch := "wp-2834-unsettled-checkleftout-" + mode
					a, _, ag, task := setupCLIPolledStructuredEnv(t, branch)
					if _, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
						Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
						Issue: task.Key, For: task.Key, Review: ShipAuto,
						HeadSHA: shippedHead, HeadTime: shippedHeadTime,
					}); err != nil {
						t.Fatal(err)
					}
					var roundID int64
					if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&roundID); err != nil {
						t.Fatal(err)
					}
					now := a.s.nowMS()
					var forgeID int64
					if err := a.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&forgeID); err != nil {
						t.Fatal(err)
					}
					if _, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, title, instructions, models,
						post_comment, fix, status, model, summary, owner_id, request_key, created_at, started_at, finished_at, purpose)
						VALUES (?, ?, 'acme/app', 'branch', ?, 'main', ?, 'own', 'own', '[{"cli":"session"}]', 0, 0, 'done', ?, 'clean', ?, ?, ?, ?, ?, ?)`,
						a.p.ID, forgeID, branch, shippedHead, ownReportModel, a.admin.User.ID, fmt.Sprintf(ownReportKey, roundID), now-3000, now-3000, now-2000, AuditReview); err != nil {
						t.Fatal(err)
					}
					status := AuditDone
					if mode == "running" {
						status = AuditRunning
					}
					var chkID int64
					if err := a.s.db.W.QueryRow(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, title, instructions, models,
						post_comment, fix, status, model, summary, owner_id, request_key, created_at, started_at, finished_at, settled_at, purpose)
						VALUES (?, ?, 'acme/app', 'branch', ?, 'main', ?, 'check', ?, '["cursor/test"]', 0, 0, ?, 'cursor/test', 'checked', ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
						a.p.ID, forgeID, branch, shippedHead, checkInstructions+checkLeftOut, status, a.admin.User.ID, fmt.Sprintf(checkAuditKey, roundID), now-2000, now-2000, now-1500, now-1500, AuditCheck).Scan(&chkID); err != nil {
						t.Fatal(err)
					}
					switch mode {
					case "disagreed":
						if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state)
							VALUES (?, 1, '[left out] Missing guard', 'a.go', 1, 'high', 'Left out.', 'open')`, chkID); err != nil {
							t.Fatal(err)
						}
					case "rejected_unscored":
						if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, note, decided_at)
							VALUES (?, 1, '[left out] Missing guard', 'a.go', 1, 'high', 'Left out.', 'rejected', 'disagree', ?)`, chkID, now-1200); err != nil {
							t.Fatal(err)
						}
					case "prior_check_finding":
						if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, note, decided_at)
							VALUES (?, 1, '[left out] Missing guard', 'a.go', 1, 'high', 'Left out.', 'fixed', 'fixed', ?)`, chkID, now-1200); err != nil {
							t.Fatal(err)
						}
						// Second follow-up check finished cleanly with 0 findings, but decisions is still 0.
						if _, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, title, instructions, models,
							post_comment, fix, status, model, summary, owner_id, request_key, created_at, started_at, finished_at, settled_at, purpose)
							VALUES (?, ?, 'acme/app', 'branch', ?, 'main', ?, 'check2', ?, '["cursor/test"]', 0, 0, 'done', 'cursor/test', 'ok', ?, ?, ?, ?, ?, ?, ?)`,
							a.p.ID, forgeID, branch, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", checkInstructions, a.admin.User.ID, checkAuditKeyFor(roundID, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"), now-1000, now-1000, now-500, now-500, AuditCheck); err != nil {
							t.Fatal(err)
						}
					}
					if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'done', started_at = ?, ended_at = ?, updated_at = ? WHERE id = ?`,
						now-3000, now-1000, now-1000, roundID); err != nil {
						t.Fatal(err)
					}
					settled, _, _, err := a.s.roundSettledCoverage(a.ctx, roundID, now-1000, true)
					if err != nil || settled {
						t.Fatalf("mode %s: roundSettledCoverage = (settled=%v, err=%v), want (false, nil)", mode, settled, err)
					}
				})
			}
		})
	})

	// Audit #6315.2: a superseded Round 1 whose successor Round 2 already
	// settled cleanly or halted at AgainCap must return doNothing even past
	// heldScreenWait (2h), never releasing Round 1 to disarm an open PR or
	// stop the open run.
	t.Run("superseded round returns doNothing past heldScreenWait when successor settled or cap-halted (6315.2)", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			mandatory bool
			mode      string // "settled_decided", "settled_ship_done", "cap_halted_ship_stop", "cap_halted_transient"
		}{
			{name: "mandatory open PR with settled Round 2", mandatory: true, mode: "settled_decided"},
			{name: "non-mandatory open PR with ship_done Round 2", mandatory: false, mode: "settled_ship_done"},
			{name: "mandatory open PR with AgainCap ship_stop Round 2", mandatory: true, mode: "cap_halted_ship_stop"},
			{name: "non-mandatory open PR with AgainCap ship_stop Round 2", mandatory: false, mode: "cap_halted_ship_stop"},
			{name: "mandatory open PR with AgainCap transient CapBlocking Round 2", mandatory: true, mode: "cap_halted_transient"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				branch := "wp-2834-sup-settled-" + strings.ReplaceAll(strings.ToLower(tc.name), " ", "-")
				a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
				repos, err := a.s.ListProjectRepos(a.ctx, a.admin, a.p.Key)
				if err != nil || len(repos) == 0 {
					t.Fatal(err)
				}
				f, err := a.s.forgeByID(a.ctx, repos[0].ForgeID)
				if err != nil {
					t.Fatal(err)
				}
				fp := &ForgePR{
					Number: 84, Title: "Armed PR", State: "open",
					HeadRef: branch, HeadSHA: shippedHead, BaseRef: "main",
					URL: "https://git.example/acme/app/pulls/84",
				}
				g.prs[mk(f, "acme/app", fp.Number)] = fp
				prRow, err := a.s.recordPR(a.ctx, f, "acme/app", fp, false)
				if err != nil {
					t.Fatal(err)
				}
				now := a.s.nowMS()
				if _, err := a.s.db.W.Exec(`UPDATE pull_requests SET armed_at = ? WHERE id = ?`, now, prRow.ID); err != nil {
					t.Fatal(err)
				}
				r1, audit1 := deliverOneFindingRound(t, a, ag, task, branch)
				if !tc.mandatory {
					if _, err := a.s.db.W.Exec(`DELETE FROM structured_stage_runs WHERE issue_id = ?`, task.ID); err != nil {
						t.Fatal(err)
					}
				}
				var runID int64
				var rawBP string
				if err := a.s.db.R.QueryRow(`SELECT run_id, before_pr FROM work_log WHERE id = ?`, r1).Scan(&runID, &rawBP); err != nil {
					t.Fatal(err)
				}
				if !tc.mandatory {
					if _, err := a.s.db.W.Exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.pr_id', ?) WHERE id = ?`, prRow.ID, r1); err != nil {
						t.Fatal(err)
					}
					if err := a.s.db.R.QueryRow(`SELECT before_pr FROM work_log WHERE id = ?`, r1).Scan(&rawBP); err != nil {
						t.Fatal(err)
					}
				}
				var r2 int64
				if err := a.s.db.W.QueryRow(`INSERT INTO work_log(issue_id, project_id, kind, state, session_id, run_id, user_id, agent, prompt, before_pr, started_at, ended_at, created_at, updated_at)
					VALUES (?, ?, 'review', 'done', ?, ?, ?, 'google/antigravity', 'round 2', ?, ?, ?, ?, ?) RETURNING id`,
					task.ID, a.p.ID, ag.Session, runID, a.admin.User.ID, rawBP, now-500, now, now-500, now).Scan(&r2); err != nil {
					t.Fatal(err)
				}
				var forgeID int64
				if err := a.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&forgeID); err != nil {
					t.Fatal(err)
				}
				var audit2 int64
				if err := a.s.db.W.QueryRow(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, title, instructions, models,
					post_comment, fix, status, model, summary, owner_id, request_key, created_at, started_at, finished_at, purpose)
					VALUES (?, ?, 'acme/app', 'branch', ?, 'main', ?, 'review 2', 'review', '["cursor/test"]', 0, 0, 'done', 'cursor/test', 'ok', ?, ?, ?, ?, ?, ?) RETURNING id`,
					a.p.ID, forgeID, branch, shippedHead, a.admin.User.ID, fmt.Sprintf("review-round:%d", r2), now-500, now-500, now, AuditReview).Scan(&audit2); err != nil {
					t.Fatal(err)
				}
				if _, err := a.s.db.W.Exec(`UPDATE work_log SET audit_id = ? WHERE id = ?`, audit2, r2); err != nil {
					t.Fatal(err)
				}
				switch tc.mode {
				case "settled_decided":
					if _, err := a.s.db.W.Exec(`INSERT INTO review_again_decisions(round_id, issue_id, project_id, audit_id, findings, fixed, rejected, left_open, filed, round_index, yield_p, checked, arm, created_at)
						VALUES (?, ?, ?, ?, 1, 1, 0, 0, 0, 2, 0, 'scored', ?, ?)`,
						r2, task.ID, a.p.ID, audit2, AgainEnough, now); err != nil {
						t.Fatal(err)
					}
				case "settled_ship_done":
					if _, err := a.s.db.W.Exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.ship_done', json('true')) WHERE id = ?`, r2); err != nil {
						t.Fatal(err)
					}
				case "cap_halted_ship_stop":
					if _, err := a.s.db.W.Exec(`INSERT INTO review_again_decisions(round_id, issue_id, project_id, audit_id, findings, fixed, rejected, left_open, filed, round_index, yield_p, checked, arm, created_at)
						VALUES (?, ?, ?, ?, 1, 0, 0, 1, 0, 4, 0, 'scored', ?, ?)`,
						r2, task.ID, a.p.ID, audit2, AgainCap, now); err != nil {
						t.Fatal(err)
					}
					if _, err := a.s.db.W.Exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.ship_stop', 'cap halt escalated', '$.cap_blocking', 1) WHERE id = ?`, r2); err != nil {
						t.Fatal(err)
					}
				case "cap_halted_transient":
					if _, err := a.s.db.W.Exec(`INSERT INTO review_again_decisions(round_id, issue_id, project_id, audit_id, findings, fixed, rejected, left_open, filed, round_index, yield_p, checked, arm, created_at)
						VALUES (?, ?, ?, ?, 1, 0, 0, 1, 0, 4, 0, 'scored', ?, ?)`,
						r2, task.ID, a.p.ID, audit2, AgainCap, now); err != nil {
						t.Fatal(err)
					}
					if _, err := a.s.db.W.Exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.cap_blocking', 1) WHERE id = ?`, r2); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'done', ended_at = ?, updated_at = ? WHERE id = ?`, now-600, now-600, r1); err != nil {
					t.Fatal(err)
				}
				if _, err := a.s.db.W.Exec(`INSERT INTO review_again_decisions(round_id, issue_id, project_id, audit_id, findings, fixed, rejected, left_open, filed, round_index, yield_p, checked, arm, next_round_id, created_at)
					VALUES (?, ?, ?, ?, 1, 1, 0, 0, 0, 1, 0.5, 'scored', ?, ?, ?)`,
					r1, task.ID, a.p.ID, audit1, AgainReview, r2, now-600); err != nil {
					t.Fatal(err)
				}

				// Advance past heldScreenWait (2h) and check r1 (and r2 if cap-halted).
				a.setClock(a.clockNow().Add(heldScreenWait + 10*time.Minute))
				in, err := a.s.roundInOf(a.ctx, r1)
				if err != nil {
					t.Fatalf("roundInOf(r1): %v", err)
				}
				if !in.Superseded || !in.SuccessorSettled {
					t.Fatalf("r1 facts = (Superseded=%v, SuccessorSettled=%v), want (true, true)", in.Superseded, in.SuccessorSettled)
				}
				if out := decideRound(in); out.Do != doNothing {
					t.Fatalf("decideRound(r1 past heldScreenWait) = %+v, want doNothing", out)
				}
				if tc.mode == "cap_halted_ship_stop" {
					in2, err := a.s.roundInOf(a.ctx, r2)
					if err != nil {
						t.Fatalf("roundInOf(r2): %v", err)
					}
					if out2 := decideRound(in2); out2.Do != doNothing {
						t.Fatalf("decideRound(halted r2 on open PR) = %+v, want doNothing", out2)
					}
				}
				// Run shipSettledRounds (via advanceRound on r1) and verify PR stays armed and run stays open.
				if out, err := a.s.advanceRound(a.ctx, r1); err != nil || out.Do != doNothing {
					t.Fatalf("advanceRound(r1) = (%+v, %v), want (doNothing, nil)", out, err)
				}
				var armedAt sql.NullInt64
				if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, prRow.ID).Scan(&armedAt); err != nil || !armedAt.Valid {
					t.Fatalf("open PR was disarmed: armed_at=(%v, %v)", armedAt, err)
				}
				var runEnded sql.NullInt64
				if err := a.s.db.R.QueryRow(`SELECT ended_at FROM agent_runs WHERE id = ?`, runID).Scan(&runEnded); err != nil || runEnded.Valid {
					t.Fatalf("open run was falsely ended: ended_at=(%v, %v)", runEnded, err)
				}
			})
		}
	})

	// Audit #6315.3: forced RoundDone cancels in-flight mark-check audits,
	// preserves taskless undecided rounds in againLoopOf/earlierFindingsRounds,
	// and scheduleSettled retires started RoundFailed rounds.
	t.Run("forced RoundDone check cancellation, taskless loop ledger, and started RoundFailed retirement (6315.3)", func(t *testing.T) {
		t.Run("forced RoundDone cancels running mark-check audit and blocks stale tellCheck", func(t *testing.T) {
			branch := "wp-2834-force-done-cancel-check"
			a, _, ag, task := setupCLIPolledStructuredEnv(t, branch)
			r1, audit1 := deliverOneFindingRound(t, a, ag, task, branch)
			now := a.s.nowMS()
			var forgeID int64
			if err := a.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&forgeID); err != nil {
				t.Fatal(err)
			}
			var chkID int64
			if err := a.s.db.W.QueryRow(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, title, instructions, models,
				post_comment, fix, status, model, summary, owner_id, session_id, request_key, created_at, started_at, purpose)
				VALUES (?, ?, 'acme/app', 'branch', ?, 'main', ?, 'check', ?, '["cursor/test"]', 0, 0, 'running', 'cursor/test', '', ?, ?, ?, ?, ?, ?) RETURNING id`,
				a.p.ID, forgeID, branch, shippedHead, checkInstructions, a.admin.User.ID, ag.Session, fmt.Sprintf(checkAuditKey, r1), now-500, now-500, AuditCheck).Scan(&chkID); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'done', ended_at = ?, updated_at = ? WHERE id = ?`, now-400, now-400, r1); err != nil {
				t.Fatal(err)
			}
			_ = audit1
			res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: branch, Title: task.Title, Body: "Force re-review.",
				Issue: task.Key, For: task.Key, Review: ShipReview, Force: true,
				HeadSHA: shippedHead, HeadTime: now/1000 + 5,
			})
			if err != nil || res.Held == "" {
				t.Fatalf("forced ShipReview = (%+v, %v)", res, err)
			}
			var chkStatus string
			if err := a.s.db.R.QueryRow(`SELECT status FROM code_audits WHERE id = ?`, chkID).Scan(&chkStatus); err != nil || chkStatus != AuditCancelled {
				t.Fatalf("running check audit status after forced RoundDone = (%q, %v), want %q", chkStatus, err, AuditCancelled)
			}
			// Even if the old check raced and finished with a finding, tellCheck must not queue a blocking message.
			if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', finished_at = ?, settled_at = ? WHERE id = ?`, now, now, chkID); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state)
				VALUES (?, 1, 'Stale check disagreement', 'a.go', 1, 'high', 'Stale.', 'open')`, chkID); err != nil {
				t.Fatal(err)
			}
			ca, err := a.s.auditRow(a.ctx, chkID)
			if err != nil {
				t.Fatal(err)
			}
			a.s.tellCheck(a.ctx, ca)
			var msgs int
			if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE step_key = ?`, fmt.Sprintf("check:%d:%s", chkID, AuditDone)).Scan(&msgs); err != nil || msgs != 0 {
				t.Fatalf("stale tellCheck queued %d messages (err=%v), want 0", msgs, err)
			}
		})

		t.Run("taskless undecided RoundDone with Force stays in againLoopOf and earlierFindingsRounds without shipSettledRounds resurrection", func(t *testing.T) {
			branch := "wp-2834-taskless-force-ledger"
			a, _, g := firstEnv(t)
			g.heads[branch] = shippedHead
			res1, err := a.s.OpenPullRequest(a.ctx, a.ag, OpenPRInput{
				Project: a.p.Key, Repo: "acme/app", Head: branch, Title: "Taskless",
				Review: ShipReview, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
			})
			if err != nil || res1.Held == "" {
				t.Fatalf("initial taskless ship = (%+v, %v)", res1, err)
			}
			var r1 int64
			if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&r1); err != nil {
				t.Fatal(err)
			}
			now := a.s.nowMS()
			var forgeID int64
			if err := a.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&forgeID); err != nil {
				t.Fatal(err)
			}
			var audit1 int64
			if err := a.s.db.W.QueryRow(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, title, instructions, models,
				post_comment, fix, status, model, summary, owner_id, request_key, created_at, started_at, finished_at, purpose)
				VALUES (?, ?, 'acme/app', 'branch', ?, 'main', ?, 'review 1', 'review', '["cursor/test"]', 0, 0, 'done', 'cursor/test', '1 finding', ?, ?, ?, ?, ?, ?) RETURNING id`,
				a.p.ID, forgeID, branch, shippedHead, a.admin.User.ID, fmt.Sprintf("review-round:%d", r1), now-2000, now-2000, now-1000, AuditReview).Scan(&audit1); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state)
				VALUES (?, 1, 'Nil deref', 'a.go', 10, 'high', 'Nil deref.', 'open')`, audit1); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET audit_id = ?, state = 'done', started_at = ?, ended_at = ?, updated_at = ? WHERE id = ?`,
				audit1, now-2000, now-1000, now-1000, r1); err != nil {
				t.Fatal(err)
			}
			res2, err := a.s.OpenPullRequest(a.ctx, a.ag, OpenPRInput{
				Project: a.p.Key, Repo: "acme/app", Head: branch, Title: "Taskless",
				Review: ShipReview, Force: true, HeadSHA: shippedHead, HeadTime: now/1000 + 5,
			})
			if err != nil || res2.Held == "" {
				t.Fatalf("forced taskless ship = (%+v, %v)", res2, err)
			}
			var r2 int64
			if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&r2); err != nil || r2 <= r1 {
				t.Fatalf("r2 = (%d, %v), want > %d", r2, err, r1)
			}
			if bp1 := roundBeforePR(a.ctx, a.s.db.R, r1); bp1 == nil || bp1.ShipDone {
				t.Fatalf("undecided taskless r1 must keep ship_done=false, got %+v", bp1)
			}
			loop, err := a.s.againLoopOf(a.ctx, r2, 0)
			if err != nil || len(loop.earlier) != 1 || loop.earlier[0] != r1 {
				t.Fatalf("againLoopOf(r2) = (%+v, %v), want earlier=[%d]", loop, err, r1)
			}
			ledger, _, _, _, err := a.s.earlierFindingsRounds(a.ctx, r2, 0)
			if err != nil || len(ledger.earlier) != 1 || ledger.earlier[0] != r1 {
				t.Fatalf("earlierFindingsRounds(r2) = (%+v, %v), want earlier=[%d]", ledger, err, r1)
			}
			in1, err := a.s.roundInOf(a.ctx, r1)
			if err != nil {
				t.Fatalf("roundInOf(r1): %v", err)
			}
			if !in1.NewerBeforePR {
				t.Fatalf("r1 NewerBeforePR = false, want true")
			}
			if out1 := decideRound(in1); out1.Do != doNothing {
				t.Fatalf("decideRound(superseded taskless r1) = %+v, want doNothing", out1)
			}
		})

		t.Run("started RoundFailed with zero-finding audit and ship_first is retired by scheduleSettled", func(t *testing.T) {
			branch := "wp-2834-started-failed-retire"
			a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
			res1, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
				Issue: task.Key, For: task.Key, Review: ShipAuto,
				HeadSHA: shippedHead, HeadTime: shippedHeadTime,
			})
			if err != nil || res1.Held == "" {
				t.Fatalf("initial ship = (%+v, %v)", res1, err)
			}
			var r1 int64
			if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&r1); err != nil {
				t.Fatal(err)
			}
			now := a.s.nowMS()
			var forgeID int64
			if err := a.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&forgeID); err != nil {
				t.Fatal(err)
			}
			var audit1 int64
			if err := a.s.db.W.QueryRow(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, title, instructions, models,
				post_comment, fix, status, model, summary, owner_id, request_key, created_at, started_at, finished_at, purpose)
				VALUES (?, ?, 'acme/app', 'branch', ?, 'main', ?, 'review 1', 'review', '["cursor/test"]', 0, 0, 'done', 'cursor/test', 'clean', ?, ?, ?, ?, ?, ?) RETURNING id`,
				a.p.ID, forgeID, branch, shippedHead, a.admin.User.ID, fmt.Sprintf("review-round:%d", r1), now-2000, now-2000, now-1000, AuditReview).Scan(&audit1); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET audit_id = ?, state = 'failed', reason = 'no report came back', started_at = ?, ended_at = ?, updated_at = ?,
				before_pr = json_set(before_pr, '$.ship_first', ?, '$.ship_next', ?) WHERE id = ?`,
				audit1, now-2000, now-1000, now-1000, now-500, now-100, r1); err != nil {
				t.Fatal(err)
			}
			newHead := "cccccccccccccccccccccccccccccccccccccccc"
			g.heads[branch] = newHead
			res2, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: branch, Title: task.Title, Body: "Commit CCC.",
				Issue: task.Key, For: task.Key, Review: ShipAuto,
				HeadSHA: newHead, HeadTime: now/1000 + 10,
			})
			if err != nil || res2.Held == "" {
				t.Fatalf("second ship = (%+v, %v)", res2, err)
			}
			var r2 int64
			if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&r2); err != nil || r2 <= r1 {
				t.Fatalf("r2 = (%d, %v), want > %d", r2, err, r1)
			}
			if bp1 := roundBeforePR(a.ctx, a.s.db.R, r1); bp1 == nil || !bp1.ShipDone {
				t.Fatalf("started RoundFailed r1 must set ship_done=true when retired by scheduleSettled, got %+v", bp1)
			}
			in1, err := a.s.roundInOf(a.ctx, r1)
			if err != nil {
				t.Fatalf("roundInOf(r1): %v", err)
			}
			if out1 := decideRound(in1); out1.Do != doNothing {
				t.Fatalf("decideRound(retired started RoundFailed r1) = %+v, want doNothing", out1)
			}
		})
	})
}
