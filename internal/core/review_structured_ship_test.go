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
// round via wp ship (ShipAuto, ShipPR, "", or ShipReview without --force)
// instead of getting trapped in "A review of this change is already under way".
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
			// autopilot (shipReviewed -> byWaypoint OpenPullRequest) open the PR.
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
			bpAfter := roundBeforePR(a.ctx, a.s.db.R, roundID)
			if bpAfter != nil && bpAfter.ShipStop != "" {
				t.Fatalf("unexpected ship_stop = %q", bpAfter.ShipStop)
			}
		})
	}

	t.Run("ShipReview and ShipAuto with force replace RoundRunning cleanly without mutating to Done", func(t *testing.T) {
		for _, review := range []string{ShipReview, ShipAuto} {
			t.Run(review, func(t *testing.T) {
				branch := "wp-2834-force-" + review
				a, _, ag, task := setupCLIPolledStructuredEnv(t, branch)
				roundID, _ := deliverOneFindingRound(t, a, ag, task, branch)

				res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
					Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
					Issue: task.Key, For: task.Key, Review: review, Force: true,
					HeadSHA: shippedHead, HeadTime: shippedHeadTime,
				})
				if err != nil {
					t.Fatalf("forced ship (%s): %v", review, err)
				}
				if res.Pull != nil || !strings.Contains(res.Notice, "replaced") {
					t.Fatalf("expected replaced round hold (%s), got %+v", review, res)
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
	})
}

// WP-2834: mandatory pre-PR review invariants on structuredRequiresShipReview
// tasks, including regressions for c12140, c12141, c12285, and c12286.
func TestStructuredFallbackStillEnforcesMandatoryReview(t *testing.T) {
	t.Run("lim.Review off, triage skip, and ownReview cannot bypass review", func(t *testing.T) {
		branch := "wp-2834-enforce-settings"
		a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
		if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
			Limits: AutopilotLimits{Review: ptrOf(false), ReviewSkip: ptrOf(ReviewSkipOn)},
		}); err != nil {
			t.Fatal(err)
		}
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

		// ShipSkip is permanently refused.
		if _, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: branch, Title: task.Title, Body: "Docs.",
			Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "just docs",
			Change: docsChange(), HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		}); err == nil || !shipRefused(err) {
			t.Fatalf("ShipSkip err = %v, want permanent refusal", err)
		}

		// Plain ShipAuto with docs-only change, lim.Review=false, and ownReview
		// must STILL schedule a mandatory review round.
		res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: branch, Title: task.Title, Body: "Docs.",
			Issue: task.Key, For: task.Key, Review: ShipAuto,
			Change: docsChange(), HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		})
		if err != nil {
			t.Fatalf("ShipAuto: %v", err)
		}
		if res.Pull != nil || res.Held == "" {
			t.Fatalf("expected mandatory review hold, got %+v", res)
		}
		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("opened %d PRs without review, want 0", len(created))
		}
	})

	// Review c12285: skipped, interrupted (at max), unstarted-failed, AND
	// started-failed rounds must all schedule a fresh review round on plain
	// wp ship (ShipAuto), never opening unreviewed or trapping in reportHold.
	t.Run("skipped, interrupted, unstarted-failed, and started-failed rounds schedule new review", func(t *testing.T) {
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
			{
				name: "started RoundFailed without review (c12285)",
				setup: func(t *testing.T, a *apEnv, roundID int64) {
					now := a.s.nowMS()
					if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'failed', started_at = ?, ended_at = ?, reason = 'no report came back: the session went idle without one' WHERE id = ?`, now-5000, now, roundID); err != nil {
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
				var latestPrior int64
				if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&latestPrior); err != nil {
					t.Fatal(err)
				}

				res2, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
					Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
					Issue: task.Key, For: task.Key, Review: ShipAuto,
					HeadSHA: shippedHead, HeadTime: shippedHeadTime,
				})
				if err != nil {
					t.Fatalf("second ship: %v", err)
				}
				if res2.Pull != nil || !strings.Contains(res2.Held, "end your turn") {
					t.Fatalf("expected new review round scheduled after %s, got %+v", tc.name, res2)
				}
				if created, _, _, _ := g.snapshot(); len(created) != 0 {
					t.Fatalf("opened %d PRs without review after %s, want 0", len(created), tc.name)
				}
				if bpPrior := roundBeforePR(a.ctx, a.s.db.R, latestPrior); bpPrior == nil || !bpPrior.ShipDone {
					t.Fatalf("retired prior round %d must have ship_done=true so shipSettledRounds ignores it: %+v", latestPrior, bpPrior)
				}
			})
		}
	})

	// Review c12140: when gateForBranch cannot schedule a review (g.no != "",
	// e.g. no audit runner online or sessionless/ended actor), mandatory review
	// on structuredRequiresShipReview tasks must refuse rather than opening an
	// unreviewed PR.
	t.Run("mandatory review refuses when gate cannot schedule review (c12140)", func(t *testing.T) {
		t.Run("no audit runner online", func(t *testing.T) {
			branch := "wp-2834-no-runner"
			a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
			if _, err := a.s.db.W.Exec(`DELETE FROM runners`); err != nil {
				t.Fatal(err)
			}
			res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
				Issue: task.Key, For: task.Key, Review: ShipAuto,
				HeadSHA: shippedHead, HeadTime: shippedHeadTime,
			})
			if err == nil || !strings.Contains(err.Error(), "Cannot schedule mandatory adversarial review") {
				t.Fatalf("ship without runner = (%+v, %v), want mandatory review refusal", res, err)
			}
			if created, _, _, _ := g.snapshot(); len(created) != 0 {
				t.Fatalf("opened %d PRs without review, want 0", len(created))
			}
		})

		t.Run("sessionless agent shell actor", func(t *testing.T) {
			branch := "wp-2834-sessionless"
			a, g, _, task := setupCLIPolledStructuredEnv(t, branch)
			shellActor := &Actor{User: a.admin.User, AgentEnv: "antigravity"}
			res, err := a.s.OpenPullRequest(a.ctx, shellActor, OpenPRInput{
				Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
				Issue: task.Key, For: task.Key, Review: ShipAuto,
				HeadSHA: shippedHead, HeadTime: shippedHeadTime,
			})
			if err == nil || !strings.Contains(err.Error(), "Cannot schedule mandatory adversarial review") {
				t.Fatalf("sessionless ship = (%+v, %v), want mandatory review refusal", res, err)
			}
			if created, _, _, _ := g.snapshot(); len(created) != 0 {
				t.Fatalf("opened %d PRs without review, want 0", len(created))
			}
		})

		t.Run("byWaypoint shipReviewed still opens after session ends", func(t *testing.T) {
			branch := "wp-2834-bywaypoint-ended-session"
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
			if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Clean', to_sha = ?, finished_at = ? WHERE id = ?`,
				shippedHead, ended, auditID); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'done', started_at = ?, ended_at = ?, updated_at = ? WHERE id = ?`,
				ended-1000, ended, ended, roundID); err != nil {
				t.Fatal(err)
			}
			// End the session after the review completed; Waypoint's shipReviewed
			// (byWaypoint=true) must still open the already-reviewed PR.
			if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET ended_at = ? WHERE id = ?`, ended+1000, ag.Session); err != nil {
				t.Fatal(err)
			}
			if err := a.s.shipReviewed(a.ctx, roundID); err != nil {
				t.Fatalf("shipReviewed after session ended: %v", err)
			}
			if created, _, _, _ := g.snapshot(); len(created) != 1 {
				t.Fatalf("opened %d PRs, want 1", len(created))
			}
		})
	})

	t.Run("undecided findings past heldScreenWait cannot silently release on fallback task", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			review   string
			nilFacts bool
		}{
			{name: "RoundRunning ShipAuto", review: ShipAuto},
			{name: "RoundRunning cliPolled ShipReview", review: ShipReview},
			{name: "direct reviewFirstIntent with nil facts", review: ShipReview, nilFacts: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				branch := "wp-2834-undecided-" + strings.ReplaceAll(strings.ToLower(tc.name), " ", "-")
				a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
				roundID, auditID := deliverOneFindingRound(t, a, ag, task, branch)
				old := a.clockNow().Add(-heldScreenWait - time.Minute).UnixMilli()
				if _, err := a.s.db.W.Exec(`UPDATE work_log SET started_at = ?, created_at = ? WHERE id = ?`, old, old, roundID); err != nil {
					t.Fatal(err)
				}

				if tc.nilFacts {
					open, held, _, err := a.s.reviewFirstIntent(a.ctx, ag, a.p, OpenPRInput{
						Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
						Issue: task.Key, For: task.Key, Review: tc.review, requireReview: true,
						HeadSHA: shippedHead, HeadTime: shippedHeadTime,
					}, "acme/app", branch, "main", 0)
					if err != nil {
						t.Fatalf("reviewFirstIntent: %v", err)
					}
					if open || !strings.Contains(held, fmt.Sprintf("audit #%d", auditID)) {
						t.Fatalf("reviewFirstIntent with nil facts = (open=%v, held=%q), want undecided hold", open, held)
					}
					return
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

	t.Run("post-PR round with empty before_pr cannot bypass pre-PR review", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			state  string
			review string
		}{
			{name: "RoundRunning ShipReview", state: RoundRunning, review: ShipReview},
			{name: "RoundRunning ShipAuto", state: RoundRunning, review: ShipAuto},
			{name: "RoundDone ShipAuto", state: RoundDone, review: ShipAuto},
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
			})
		}
	})

	t.Run("new commit after zero-finding or decided review cannot bypass re-review", func(t *testing.T) {
		t.Run("RoundDone zero-finding with new SHA schedules Round 2 and retires Round 1", func(t *testing.T) {
			branch := "wp-2834-done-zero-moved"
			a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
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
			if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Looks good', to_sha = ?, finished_at = ? WHERE id = ?`,
				shippedHead, ended, auditID); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'done', started_at = ?, ended_at = ?, updated_at = ? WHERE id = ?`,
				ended-1000, ended, ended, roundID); err != nil {
				t.Fatal(err)
			}

			newSHA := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			g.heads[branch] = newSHA
			res2, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: branch, Title: task.Title, Body: "New changes.",
				Issue: task.Key, For: task.Key, Review: ShipAuto,
				HeadSHA: newSHA, HeadTime: ended/1000 - 60, // even with backdated HeadTime, SHA mismatch triggers re-review
			})
			if err != nil {
				t.Fatalf("second ship: %v", err)
			}
			if res2.Pull != nil || !strings.Contains(res2.Held, "end your turn") {
				t.Fatalf("expected Round 2 hold, got %+v", res2)
			}
			if bp1 := roundBeforePR(a.ctx, a.s.db.R, roundID); bp1 == nil || !bp1.ShipDone {
				t.Fatalf("retired RoundDone round 1 must have ship_done=true: %+v", bp1)
			}
			// shipSettledRounds must not resurrect retired Round 1.
			a.s.shipSettledRounds(a.ctx)
			if created, _, _, _ := g.snapshot(); len(created) != 0 {
				t.Fatalf("shipSettledRounds opened %d PRs from retired Round 1, want 0", len(created))
			}
		})

		t.Run("RoundRunning zero-finding own-report, missing SHAs, and branchTip error fail closed", func(t *testing.T) {
			branch := "wp-2834-running-own-moved"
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
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'running', started_at = ?, updated_at = ? WHERE id = ?`, ended-1000, ended, roundID); err != nil {
				t.Fatal(err)
			}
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
			if res2.Pull != nil || !strings.Contains(res2.Held, "wp ship --review --force") {
				t.Fatalf("expected moved-head force hold, got %+v", res2)
			}
			// branchTip error when HeadSHA is omitted must fail closed.
			g.tipErr = fmt.Errorf("forge 503 unavailable")
			res3, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: branch, Title: task.Title, Body: "Changes.",
				Issue: task.Key, For: task.Key, Review: ShipAuto,
				HeadSHA: "", HeadTime: shippedHeadTime,
			})
			if err == nil || res3 != nil {
				t.Fatalf("expected branchTip error, got (%+v, %v)", res3, err)
			}
		})

		t.Run("RoundRunning decided open holds on new commit instead of running stale mark-check", func(t *testing.T) {
			branch := "wp-2834-decided-running-moved"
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
			if _, err := a.s.db.W.Exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.decided_head_sha', ?) WHERE id = ?`,
				shippedHead, roundID); err != nil {
				t.Fatal(err)
			}

			newSHA := "abababababababababababababababababababab"
			g.heads[branch] = newSHA
			res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: branch, Title: task.Title, Body: "New feature commit.",
				Issue: task.Key, For: task.Key, Review: ShipAuto,
				HeadSHA: newSHA, HeadTime: now/1000 + 60,
			})
			if err != nil {
				t.Fatalf("ship new commit: %v", err)
			}
			if res.Pull != nil || !strings.Contains(res.Held, "wp ship --review --force") {
				t.Fatalf("expected moved-head force hold, got %+v", res)
			}
			var commitChecks int
			if err := a.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE request_key LIKE ?`, fmt.Sprintf(checkAuditKey, roundID)+":%").Scan(&commitChecks); err != nil || commitChecks != 0 {
				t.Fatalf("commit-keyed mark checks = (%d, %v), want 0", commitChecks, err)
			}
			// Running with --force replaces RoundRunning -> RoundInterrupted (never half-Done, c12141).
			resForce, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: branch, Title: task.Title, Body: "New feature commit.",
				Issue: task.Key, For: task.Key, Review: ShipReview, Force: true,
				HeadSHA: newSHA, HeadTime: now/1000 + 60,
			})
			if err != nil {
				t.Fatalf("forced ship: %v", err)
			}
			if resForce.Pull != nil || !strings.Contains(resForce.Notice, "replaced") {
				t.Fatalf("expected replaced round hold, got %+v", resForce)
			}
			var r1State string
			if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&r1State); err != nil || r1State != RoundInterrupted {
				t.Fatalf("round 1 state = (%q, %v), want %q", r1State, err, RoundInterrupted)
			}
		})
	})

	t.Run("undecided RoundDone rounds keep in-flight marks and checks on fix commits", func(t *testing.T) {
		branch := "wp-2834-undecided-done"
		a, g, ag, task := setupCLIPolledStructuredEnv(t, branch)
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
		if _, err := a.s.MarkAuditFindings(a.ctx, ag, MarkFindings{
			IDs: []string{fmt.Sprintf("%d.1", auditID)}, State: "rejected", Note: "fixed/checked",
		}); err != nil {
			t.Fatal(err)
		}
		fixSHA := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		g.heads[branch] = fixSHA
		resFix, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: branch, Title: task.Title, Body: "Fix commit BBB.",
			Issue: task.Key, For: task.Key, Review: ShipAuto,
			HeadSHA: fixSHA, HeadTime: ended/1000 + 60,
		})
		if err != nil {
			t.Fatalf("ship fix commit BBB: %v", err)
		}
		if resFix.Pull != nil || !strings.Contains(resFix.Held, "checking") {
			t.Fatalf("expected mark-check hold on fix commit BBB, got %+v", resFix)
		}
		var rounds int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM work_log WHERE kind = 'review' AND issue_id = ?`, task.ID).Scan(&rounds); err != nil || rounds != 1 {
			t.Fatalf("undecided RoundDone abandoned into %d rounds, want 1", rounds)
		}
		a.s.Wait()
		var checkID int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, fmt.Sprintf(checkAuditKey, roundID)).Scan(&checkID); err != nil {
			t.Fatalf("expected mark check on round %d: %v", roundID, err)
		}
		if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'ok', to_sha = ?, finished_at = ?, settled_at = ? WHERE id = ?`,
			fixSHA, ended+5000, ended+5000, checkID); err != nil {
			t.Fatal(err)
		}
		resOpen, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: branch, Title: task.Title, Body: "Fix commit BBB.",
			Issue: task.Key, For: task.Key, Review: ShipAuto,
			HeadSHA: fixSHA, HeadTime: ended/1000 + 60,
		})
		if err != nil {
			t.Fatalf("ship after clean check at BBB: %v", err)
		}
		if resOpen.Pull == nil {
			t.Fatalf("expected PR to open after clean check on undecided RoundDone, got %+v", resOpen)
		}
	})

	t.Run("same-second or zero HeadTime with matching SHA and check_err retry do not loop re-reviews", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			headTime int64
			endedMS  int64
		}{
			{name: "same unix second", headTime: shippedHeadTime, endedMS: shippedHeadTime*1000 + 500},
			{name: "zero HeadTime with matching HeadSHA", headTime: 0, endedMS: shippedHeadTime*1000 + 5000},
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

	// Review c12286: two repos for the same task using the same branch name must
	// not interfere with each other's decideRound outcome.
	t.Run("multi-repo task with same branch name does not block earlier repo round (c12286)", func(t *testing.T) {
		branch := "wp-2834-multirepo"
		a, _, ag, task := setupCLIPolledStructuredEnv(t, branch)
		res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: branch, Title: task.Title, Body: "Repo A.",
			Issue: task.Key, For: task.Key, Review: ShipAuto,
			HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		})
		if err != nil || res.Held == "" {
			t.Fatalf("repo A ship = (%+v, %v)", res, err)
		}
		var rA, runID int64
		if err := a.s.db.R.QueryRow(`SELECT id, run_id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&rA, &runID); err != nil {
			t.Fatal(err)
		}
		now := a.s.nowMS()
		var forgeID int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM forges LIMIT 1`).Scan(&forgeID); err != nil {
			t.Fatal(err)
		}
		var auditA int64
		if err := a.s.db.W.QueryRow(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, title, instructions, models,
			post_comment, fix, status, model, summary, owner_id, request_key, created_at, started_at, finished_at, purpose)
			VALUES (?, ?, 'acme/app', 'branch', ?, 'main', ?, 'review', 'review', '["cursor/test"]', 0, 0, 'done', 'cursor/test', 'ok', ?, ?, ?, ?, ?, ?) RETURNING id`,
			a.p.ID, forgeID, branch, shippedHead, a.admin.User.ID, fmt.Sprintf("review-round:%d", rA), now-2000, now-2000, now-1000, AuditReview).Scan(&auditA); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'done', audit_id = ?, started_at = ?, ended_at = ?, read_state = 'done', updated_at = ? WHERE id = ?`,
			auditA, now-2000, now-1000, now-1000, rA); err != nil {
			t.Fatal(err)
		}
		// Insert a newer round for the same task and same branch name in repo B.
		bpB := fmt.Sprintf(`{"project":%q,"repo":"acme/other","branch":%q,"base":"main","title":"Repo B"}`, a.p.Key, branch)
		if _, err := a.s.db.W.Exec(`INSERT INTO work_log(issue_id, project_id, kind, state, session_id, run_id, user_id, agent, prompt, before_pr, created_at, updated_at)
			VALUES (?, ?, 'review', 'pending', ?, ?, ?, 'google/antigravity', 'review B', ?, ?, ?)`,
			task.ID, a.p.ID, ag.Session, runID, a.admin.User.ID, bpB, now, now); err != nil {
			t.Fatal(err)
		}
		inA, err := a.s.roundInOf(a.ctx, rA)
		if err != nil {
			t.Fatalf("roundInOf(rA): %v", err)
		}
		if out := decideRound(inA); out.Do != doShip {
			t.Fatalf("decideRound(repo A round) = %+v, want doShip (must not be silenced by repo B)", out)
		}
	})
}
