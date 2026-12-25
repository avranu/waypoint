package core

import (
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
				name:     "RoundDone ShipAuto with empty HeadSHA and zero HeadTime",
				state:    RoundDone,
				review:   ShipAuto,
				headSHA:  "",
				headTime: -1,
				wantHold: "end your turn",
			},
			{
				name:     "RoundRunning cliPolled ShipReview with new SHA",
				state:    RoundRunning,
				review:   ShipReview,
				headSHA:  "cccccccccccccccccccccccccccccccccccccccc",
				wantHold: "moved to",
			},
			{
				name:     "RoundRunning cliPolled ShipReview with empty to_sha and new SHA",
				state:    RoundRunning,
				review:   ShipReview,
				headSHA:  "cccccccccccccccccccccccccccccccccccccccc",
				emptyTo:  true,
				wantHold: "moved to",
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
		if resEx.Pull == nil {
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
			if res2.Pull != nil || !strings.Contains(res2.Held, "cannot verify") {
				t.Fatalf("expected fail-closed cannot-verify hold, got %+v", res2)
			}
			if created, _, _, _ := g.snapshot(); len(created) != 0 {
				t.Fatalf("opened %d PRs, want 0", len(created))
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
}
