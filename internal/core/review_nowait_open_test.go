package core

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// finishAuditAtSHA polls the next audit job on box and finishes it through
// FinishRunnerJob with to_sha set to the reviewed commit SHA.
func finishAuditAtSHA(t *testing.T, a *apEnv, box *Runner, sha string, titles ...string) {
	t.Helper()
	a.s.Wait()
	w := a.poll(a.admin, box, RunnerPoll{})
	if w.Job == nil || w.Job.Kind != JobAudit {
		t.Fatalf("no audit job queued: %+v", w.Job)
	}
	var list []map[string]any
	for i, title := range titles {
		list = append(list, map[string]any{
			"title": title, "path": "internal/merge.go", "line": 10 + i, "severity": "high",
			"problem": "Problem of " + title, "confirm": "Reproduce it",
		})
	}
	res := auditResult("Read all changed files; no defects found.", list...)
	if sha != "" {
		res["to_sha"] = sha
	}
	if _, err := a.s.FinishRunnerJob(a.ctx, a.admin, w.Job.ID, RunnerFinish{
		State:  "done",
		Result: []byte(mustJSON(res)),
	}); err != nil {
		t.Fatal(err)
	}
	a.s.Wait()
	a.s.Wait()
}

// cliNoWaitEnv sets up a CLI-polled (non-Claude) agent session with autopilot
// OFF in the project and only an audit runner (no local tmux runner), matching
// JOBH-798 / Audit #3266.
func cliNoWaitEnv(t *testing.T, branch, headSHA string) (*apEnv, *Runner, *shipForge, *Actor, *IssueDetail) {
	t.Helper()
	a, box, g := firstEnv(t)
	// Remove local tmux runner; keep only the audit runner.
	if _, err := a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`); err != nil {
		t.Fatal(err)
	}
	// Turn autopilot OFF in the project (reviews before PRs remain ON).
	off, on := false, true
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
		Enabled: &off, Limits: AutopilotLimits{Review: &on},
	}); err != nil {
		t.Fatal(err)
	}
	g.sm.Lock()
	if g.tips == nil {
		g.tips = map[string]string{}
	}
	if g.heads == nil {
		g.heads = map[string]string{}
	}
	g.tips[branch] = headSHA
	g.heads[branch] = headSHA
	g.sm.Unlock()

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "antigravity-nowait-"+branch, "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid
	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "CLI --no-wait 0-to-do ship", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	return a, box, g, ag, task
}

// WP-2236: reproduces JOBH-798 / Audit #3266. A CLI/non-autopilot session runs
// `wp ship --base release-2 --urgent --no-wait` and exits (session ends or run
// ends) without calling AwaitShipNews. When the pre-PR audit finishes 0 to do,
// decideRound opens the PR automatically with --base and --urgent preserved,
// enforces ADR147 §4 SHA verification, arms merge pinned to the exact reviewed
// SHA, and babysits it.
func TestNoWaitZeroToDoSessionExitsOpensWithBaseUrgentAndPinnedArm(t *testing.T) {
	const reviewedSHA = "f5104a465f872c89c99cb4a5231320e93d458c0d"
	for _, tc := range []struct {
		name        string
		exitBeforeQ bool // session exits before audit is even queued
		endRunToo   bool // agent_runs.ended_at is also set (run expired/released)
	}{
		{"session exits before audit queues", true, false},
		{"session exits while audit runs", false, false},
		{"session and run end while audit runs", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			branch := "t3/jobh-798"
			a, box, g, ag, task := cliNoWaitEnv(t, branch, reviewedSHA)
			res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: branch, Base: "release-2", Title: task.Title, Body: "Performance refactor.",
				Issue: task.Key, For: task.Key, Urgent: true, Review: ShipAuto,
				HeadSHA: reviewedSHA, HeadTime: shippedHeadTime,
			})
			if err != nil {
				t.Fatal(err)
			}
			if res.Held == "" || res.Pull != nil {
				t.Fatalf("expected held pre-PR ship, got %+v", res)
			}
			var roundID int64
			if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
				t.Fatal(err)
			}

			endSession := func() {
				if _, err := a.s.SessionHook(a.ctx, a.admin, []HookEvent{
					hook("laptop", "antigravity-nowait-"+branch, "SessionEnd", func(h *HookEvent) { h.EndReason = "prompt_input_exit" }),
				}); err != nil {
					t.Fatal(err)
				}
			}

			if tc.exitBeforeQ {
				endSession()
				// Server must still queue the audit even after the session exited.
				a.tick(time.Second)
			} else {
				a.tick(time.Second)
				endSession()
				if tc.endRunToo {
					if _, err := a.s.db.W.Exec(`UPDATE agent_runs SET ended_at = ?, outcome = 'released' WHERE issue_id = ? AND ended_at IS NULL`, a.clockNow().UnixMilli(), task.ID); err != nil {
						t.Fatal(err)
					}
					// Sweep while audit is still running must wait, NOT skip/release unarmed.
					a.s.sweepRounds(a.ctx)
					if created, _, _, _ := g.snapshot(); len(created) != 0 {
						t.Fatalf("PR opened before audit finished: %+v", created)
					}
					if r := a.round(roundID); r.state != RoundPending {
						t.Fatalf("round state = %q while audit running, want %q", r.state, RoundPending)
					}
				}
			}

			// Audit finishes 0 to do on the exact reviewed SHA.
			finishAuditAtSHA(t, a, box, reviewedSHA)
			a.tick(time.Second)
			a.s.sweepRounds(a.ctx)
			a.s.Wait()

			created, _, _, _ := g.snapshot()
			if len(created) != 1 {
				t.Fatalf("opened %d PRs, want 1 (round=%+v)", len(created), a.round(roundID))
			}
			if created[0].Base != "release-2" {
				t.Errorf("PR base = %q, want %q", created[0].Base, "release-2")
			}
			if !slices.Contains(created[0].Labels, CIUrgentLabel) {
				t.Errorf("PR labels = %v, want %q (--urgent preserved)", created[0].Labels, CIUrgentLabel)
			}
			if strings.Contains(created[0].Body, "without an adversarial review") || strings.Contains(created[0].Body, "left unarmed") {
				t.Errorf("clean 0-to-do PR body wrongly claims unreviewed/unarmed:\n%s", created[0].Body)
			}

			pr, err := a.s.prByID(a.ctx, a.s.db.R, 1)
			if err != nil {
				t.Fatal(err)
			}
			if pr.ArmedAt == nil {
				t.Fatalf("PR was not armed after clean 0-to-do pre-PR audit")
			}
			if pr.HeadSHA != reviewedSHA {
				t.Errorf("PR head_sha = %q, want exact reviewed SHA %q (ADR147 §4)", pr.HeadSHA, reviewedSHA)
			}
			if !pr.urgent() {
				t.Errorf("PR urgent() = false, want true")
			}
			if r := a.round(roundID); r.state != RoundDone {
				t.Errorf("round state = %q, want %q", r.state, RoundDone)
			}
			if bp := roundBeforePR(a.ctx, a.s.db.R, roundID); bp == nil || !bp.ShipDone {
				t.Errorf("before_pr.ship_done = false, want true: %+v", bp)
			}
			if got := a.get(a.admin, task.Key); got.Status.Name != "In Review" {
				t.Errorf("task status = %q, want In Review", got.Status.Name)
			}
		})
	}
}

// WP-2236 (ADR147 §4 & ADR166 #2): a 0-to-do --no-wait ship MUST refuse to open
// when the forge branch tip moved away from the reviewed SHA, and MUST refuse
// to arm if the branch moved between BranchHead and CreatePR.
func TestNoWaitZeroToDoSHAMismatchRefusesOpenAndArm(t *testing.T) {
	const (
		reviewedSHA = "f5104a465f872c89c99cb4a5231320e93d458c0d"
		movedSHA    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	)

	t.Run("tip moved before PR open refuses to create PR", func(t *testing.T) {
		branch := "t3/sha-mismatch-pre"
		a, box, g, ag, task := cliNoWaitEnv(t, branch, reviewedSHA)
		if _, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: branch, Base: "release-2", Title: task.Title, Body: "Changes.",
			Issue: task.Key, For: task.Key, Urgent: true, Review: ShipAuto,
			HeadSHA: reviewedSHA, HeadTime: shippedHeadTime,
		}); err != nil {
			t.Fatal(err)
		}
		var roundID int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
			t.Fatal(err)
		}
		a.tick(time.Second)
		if _, err := a.s.SessionHook(a.ctx, a.admin, []HookEvent{
			hook("laptop", "antigravity-nowait-"+branch, "SessionEnd", func(h *HookEvent) { h.EndReason = "prompt_input_exit" }),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`UPDATE agent_runs SET ended_at = ?, outcome = 'released' WHERE issue_id = ? AND ended_at IS NULL`, a.clockNow().UnixMilli(), task.ID); err != nil {
			t.Fatal(err)
		}

		// Branch tip moves to a new unreviewed commit before the audit finishes.
		g.sm.Lock()
		g.tips[branch] = movedSHA
		g.heads[branch] = movedSHA
		g.sm.Unlock()

		finishAuditAtSHA(t, a, box, reviewedSHA)
		a.tick(time.Second)
		a.s.sweepRounds(a.ctx)
		a.s.sweepRounds(a.ctx)
		a.s.Wait()

		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("opened %d PRs despite branch tip %s != reviewed SHA %s: %+v", len(created), movedSHA, reviewedSHA, created)
		}
		if r := a.round(roundID); r.state != RoundInterrupted {
			t.Errorf("round state = %q, want %q", r.state, RoundInterrupted)
		}
		var reason string
		_ = a.s.db.R.QueryRow(`SELECT reason FROM work_log WHERE id = ?`, roundID).Scan(&reason)
		if reason != roundRestarted {
			t.Errorf("round reason = %q, want %q", reason, roundRestarted)
		}
		// Subsequent sweeps must never fall back to opening an unarmed PR for the moved head.
		a.lapse(10 * time.Minute)
		a.s.sweepRounds(a.ctx)
		a.s.Wait()
		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("sweep opened PR after SHA-mismatch refusal: %+v", created)
		}
	})

	t.Run("tip moved between BranchHead and CreatePR refuses to arm", func(t *testing.T) {
		branch := "t3/sha-mismatch-toctou"
		a, box, g, ag, task := cliNoWaitEnv(t, branch, reviewedSHA)
		if _, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: branch, Base: "release-2", Title: task.Title, Body: "Changes.",
			Issue: task.Key, For: task.Key, Urgent: true, Review: ShipAuto,
			HeadSHA: reviewedSHA, HeadTime: shippedHeadTime,
		}); err != nil {
			t.Fatal(err)
		}
		a.tick(time.Second)
		if _, err := a.s.SessionHook(a.ctx, a.admin, []HookEvent{
			hook("laptop", "antigravity-nowait-"+branch, "SessionEnd", func(h *HookEvent) { h.EndReason = "prompt_input_exit" }),
		}); err != nil {
			t.Fatal(err)
		}
		// BranchHead sees reviewedSHA, but CreatePR returns a PR at movedSHA (TOCTOU push).
		g.sm.Lock()
		g.tips[branch] = reviewedSHA
		g.heads[branch] = movedSHA
		g.sm.Unlock()

		finishAuditAtSHA(t, a, box, reviewedSHA)
		a.tick(time.Second)
		a.s.sweepRounds(a.ctx)
		a.s.Wait()

		pr, err := a.s.prByID(a.ctx, a.s.db.R, 1)
		if err != nil {
			t.Fatal(err)
		}
		if pr.ArmedAt != nil {
			t.Fatalf("PR was armed despite CreatePR head %s != reviewed SHA %s (head=%q)", movedSHA, reviewedSHA, pr.HeadSHA)
		}
	})
}

// WP-2236: a 0-to-do --no-wait ship opens and arms pinned to the reviewed SHA
// even when the session moved on to another task (overwriting its single
// autopilot_steps row and setting movedOnAt > 0), without disturbing the new task.
func TestNoWaitZeroToDoWhenSessionMovedToAnotherTaskOpensPinned(t *testing.T) {
	const reviewedSHA = "1111111111111111111111111111111111111111"
	branch := "t3/moved-on-branch"
	a, box, g, ag, task1 := cliNoWaitEnv(t, branch, reviewedSHA)

	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: branch, Base: "release-3", Title: task1.Title, Body: "Task 1 changes.",
		Issue: task1.Key, For: task1.Key, Urgent: true, Review: ShipAuto,
		HeadSHA: reviewedSHA, HeadTime: shippedHeadTime,
	})
	if err != nil || res.Held == "" {
		t.Fatalf("ship task1 = %+v, %v", res, err)
	}
	a.tick(time.Second) // queues task1's review audit

	// Agent moves on to task2 in the same session, overwriting/stopping task1's step.
	task2 := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Second task", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task2.Key, ""); err != nil {
		t.Fatal(err)
	}

	// Task 1's audit finishes 0 to do.
	finishAuditAtSHA(t, a, box, reviewedSHA)
	a.tick(time.Second)
	a.s.sweepRounds(a.ctx)
	a.s.Wait()

	created, _, _, _ := g.snapshot()
	if len(created) != 1 {
		t.Fatalf("opened %d PRs for task1, want 1", len(created))
	}
	if created[0].Base != "release-3" || !slices.Contains(created[0].Labels, CIUrgentLabel) {
		t.Errorf("PR = %+v, want base=release-3 and ci-urgent", created[0])
	}
	pr, err := a.s.prByID(a.ctx, a.s.db.R, 1)
	if err != nil {
		t.Fatal(err)
	}
	if pr.ArmedAt == nil || pr.HeadSHA != reviewedSHA {
		t.Fatalf("PR armed=%v head_sha=%q, want armed pinned to %q", pr.ArmedAt != nil, pr.HeadSHA, reviewedSHA)
	}
	// Task 2 must remain claimed by the session.
	if got := a.get(a.admin, task2.Key); got.ClaimedBy != ag.Agent {
		t.Errorf("task2 claimed_by = %q, want %q", got.ClaimedBy, ag.Agent)
	}
}

// WP-2236: a 0-to-do --no-wait ship is NOT blocked by an autopilot spend/pace
// limit (opening a PR for a finished clean review uses zero LLM tokens).
func TestNoWaitZeroToDoWhenAutopilotPausedOpensImmediately(t *testing.T) {
	const reviewedSHA = "2222222222222222222222222222222222222222"
	branch := "t3/paused-ap-branch"
	a, box, g, ag, task := cliNoWaitEnv(t, branch, reviewedSHA)

	if _, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: branch, Base: "main", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto,
		HeadSHA: reviewedSHA, HeadTime: shippedHeadTime,
	}); err != nil {
		t.Fatal(err)
	}
	a.tick(time.Second) // queues audit

	// Trigger an hourly spend pause while the audit is running.
	lowCap := 0.01
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
		Limits: AutopilotLimits{MaxHourlyUSD: &lowCap}, Merge: true,
	}); err != nil {
		t.Fatal(err)
	}
	hour := a.clockNow().UnixMilli() - a.clockNow().UnixMilli()%3_600_000
	if _, err := a.s.db.W.Exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, hour, "laptop", "s", "", "claude-opus-5-5", 5_000_000); err != nil {
		t.Fatal(err)
	}

	finishAuditAtSHA(t, a, box, reviewedSHA)
	a.tick(time.Second)
	a.s.Wait()

	if created, _, _, _ := g.snapshot(); len(created) != 1 {
		t.Fatalf("opened %d PRs under hourly pause, want 1", len(created))
	}
	pr, err := a.s.prByID(a.ctx, a.s.db.R, 1)
	if err != nil {
		t.Fatal(err)
	}
	if pr.ArmedAt == nil || pr.HeadSHA != reviewedSHA {
		t.Fatalf("PR armed=%v head_sha=%q, want armed pinned to %q", pr.ArmedAt != nil, pr.HeadSHA, reviewedSHA)
	}
}

// WP-2236 (ADR166 #2): when a --no-wait session exits and its audit finishes
// WITH findings (>0 to do), the PR opens fail-closed UNARMED with the audit
// carried to its review gate.
func TestNoWaitFindingsAfterSessionExitOpensUnarmedFailClosed(t *testing.T) {
	const reviewedSHA = "3333333333333333333333333333333333333333"
	branch := "t3/findings-exited"
	a, box, g, ag, task := cliNoWaitEnv(t, branch, reviewedSHA)

	if _, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: branch, Base: "main", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto,
		HeadSHA: reviewedSHA, HeadTime: shippedHeadTime,
	}); err != nil {
		t.Fatal(err)
	}
	a.tick(time.Second)
	if _, err := a.s.SessionHook(a.ctx, a.admin, []HookEvent{
		hook("laptop", "antigravity-nowait-"+branch, "SessionEnd", func(h *HookEvent) { h.EndReason = "prompt_input_exit" }),
	}); err != nil {
		t.Fatal(err)
	}

	// Audit finishes with a high-severity defect.
	finishAuditAtSHA(t, a, box, reviewedSHA, "Nil pointer dereference in handler")
	a.tick(time.Second)
	a.s.sweepRounds(a.ctx)
	a.s.Wait()

	if created, _, _, _ := g.snapshot(); len(created) != 1 {
		t.Fatalf("opened %d PRs, want 1 unarmed failover PR", len(created))
	}
	pr, err := a.s.prByID(a.ctx, a.s.db.R, 1)
	if err != nil {
		t.Fatal(err)
	}
	if pr.ArmedAt != nil {
		t.Fatalf("PR with unaddressed findings was armed after session exit (violates ADR166 #2)")
	}
	var carried int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE pr_id = ? AND purpose = ''`, pr.ID).Scan(&carried); err != nil {
		t.Fatal(err)
	}
	if carried != 1 {
		t.Errorf("carried audits = %d, want 1", carried)
	}
}

// WP-2236 (Audit #3384.2, R1 WP-1370, ADR166 #2): a pending pre-PR round whose
// audit read nothing (directly or after a RequeuedAs chain), had an unreadable
// final attempt, or still has an unsettled multi-model council sibling MUST
// NEVER return doShip or open/arm a PR.
func TestNoWaitPendingReadNothingOrUnansweredNeverShips(t *testing.T) {
	const reviewedSHA = "5555555555555555555555555555555555555555"
	for _, tc := range []struct {
		name   string
		branch string
		setup  func(t *testing.T, a *apEnv, roundID, auditID int64)
	}{
		{
			name:   "direct read_nothing",
			branch: "t3/pending-read-nothing",
			setup: func(t *testing.T, a *apEnv, _, auditID int64) {
				if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = ?, to_sha = ?, attempts = '[{"model":"cursor/grok-4.7-high","outcome":"nothing"}]', summary = 'nothing to read', finished_at = ?, settled_at = ? WHERE id = ?`,
					AuditDone, reviewedSHA, a.clockNow().UnixMilli(), a.clockNow().UnixMilli(), auditID); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:   "requeued audit read_nothing",
			branch: "t3/pending-requeued-read-nothing",
			setup: func(t *testing.T, a *apEnv, roundID, auditID int64) {
				now := a.clockNow().UnixMilli()
				res, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, status, model, attempts, summary, request_key, purpose, owner_id, created_at, finished_at, settled_at)
					SELECT project_id, forge_id, repo, target, ref, base, ?, ?, 'cursor/grok-4.7-high', '[{"model":"cursor/grok-4.7-high","outcome":"nothing"}]', 'nothing to read', '', purpose, owner_id, ?, ?, ?
					FROM code_audits WHERE id = ?`,
					reviewedSHA, AuditDone, now, now, now, auditID)
				if err != nil {
					t.Fatal(err)
				}
				requeuedID, err := res.LastInsertId()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = ?, requeued_as = ? WHERE id = ?`, AuditCancelled, requeuedID, auditID); err != nil {
					t.Fatal(err)
				}
				_ = roundID
			},
		},
		{
			name:   "unreadable final attempt on AuditDone",
			branch: "t3/pending-unreadable-done",
			setup: func(t *testing.T, a *apEnv, _, auditID int64) {
				if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = ?, to_sha = ?, attempts = '[{"model":"cursor/grok-4.7-high","outcome":"unreadable"}]', summary = '', finished_at = ?, settled_at = ? WHERE id = ?`,
					AuditDone, reviewedSHA, a.clockNow().UnixMilli(), a.clockNow().UnixMilli(), auditID); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:   "unsettled council sibling",
			branch: "t3/pending-council-unsettled",
			setup: func(t *testing.T, a *apEnv, roundID, auditID int64) {
				now := a.clockNow().UnixMilli()
				if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = ?, to_sha = ?, attempts = '[{"model":"cursor/grok-4.7-high","outcome":"answered"}]', summary = 'Clean', finished_at = ?, settled_at = ? WHERE id = ?`,
					AuditDone, reviewedSHA, now, now, auditID); err != nil {
					t.Fatal(err)
				}
				if _, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, status, request_key, purpose, owner_id, created_at)
					SELECT project_id, forge_id, repo, target, ref, base, ?, ?, purpose, owner_id, ?
					FROM code_audits WHERE id = ?`,
					AuditRunning, fmt.Sprintf("review-round:%d:family:claude", roundID), now, auditID); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, g, ag, task := cliNoWaitEnv(t, tc.branch, reviewedSHA)
			if _, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: tc.branch, Base: "main", Title: task.Title, Body: "Changes.",
				Issue: task.Key, For: task.Key, Review: ShipAuto,
				HeadSHA: reviewedSHA, HeadTime: shippedHeadTime,
			}); err != nil {
				t.Fatal(err)
			}
			// Queue the primary audit via advanceStep, then end the session and run.
			a.tick(time.Second)
			var roundID, auditID int64
			if err := a.s.db.R.QueryRow(`SELECT id, coalesce(audit_id, 0) FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID, &auditID); err != nil {
				t.Fatal(err)
			}
			if auditID == 0 {
				t.Fatalf("round %d has no audit_id", roundID)
			}
			if _, err := a.s.db.W.Exec(`UPDATE agent_runs SET ended_at = ?, outcome = 'expired' WHERE issue_id = ? AND ended_at IS NULL`, a.clockNow().UnixMilli(), task.ID); err != nil {
				t.Fatal(err)
			}
			tc.setup(t, a, roundID, auditID)

			in, err := a.s.roundInOf(a.ctx, roundID)
			if err != nil {
				t.Fatal(err)
			}
			out := decideRound(in)
			if out.Do == doShip {
				t.Fatalf("%s: decideRound returned doShip on %+v (violates R1 / ADR166 #2)", tc.name, in)
			}
			if tc.name == "unsettled council sibling" && out.Do != doWait {
				t.Fatalf("%s: decideRound returned %+v, want doWait while council sibling runs", tc.name, out)
			}
			if _, err := a.s.advanceRound(a.ctx, roundID); err != nil {
				t.Fatal(err)
			}
			a.s.Wait()
			if created, _, _, _ := g.snapshot(); len(created) != 0 {
				t.Fatalf("%s: opened %d PRs, want 0", tc.name, len(created))
			}
			if tc.name == "unsettled council sibling" && a.round(roundID).state != RoundPending {
				t.Fatalf("%s: round state = %q, want %q (must not skip while council sibling runs)", tc.name, a.round(roundID).state, RoundPending)
			}
		})
	}
}

// WP-2236 (ADR147 §4): when a pending pre-PR round's primary audit is cancelled
// and requeued_as a replacement audit that finishes 0 to do, effectiveRoundAuditID,
// reviewedHead, and reviewFacts all resolve the replacement audit and pin to its ToSHA.
func TestNoWaitRequeuedCleanAuditOpensAndPinsToReplacementSHA(t *testing.T) {
	const oldSHA = "6666666666666666666666666666666666666666"
	const replacementSHA = "7777777777777777777777777777777777777777"
	branch := "t3/requeued-clean-audit"
	a, _, g, ag, task := cliNoWaitEnv(t, branch, oldSHA)

	if _, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: branch, Base: "main", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto,
		HeadSHA: oldSHA, HeadTime: shippedHeadTime,
	}); err != nil {
		t.Fatal(err)
	}
	a.tick(time.Second)
	var roundID, auditID int64
	if err := a.s.db.R.QueryRow(`SELECT id, coalesce(audit_id, 0) FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID, &auditID); err != nil {
		t.Fatal(err)
	}
	// End the run, advance branch to replacementSHA, cancel A1 with requeued_as -> A2 (done at replacementSHA).
	now := a.clockNow().UnixMilli()
	if _, err := a.s.db.W.Exec(`UPDATE agent_runs SET ended_at = ?, outcome = 'expired' WHERE issue_id = ? AND ended_at IS NULL`, now, task.ID); err != nil {
		t.Fatal(err)
	}
	g.sm.Lock()
	g.tips[branch] = replacementSHA
	g.heads[branch] = replacementSHA
	g.sm.Unlock()
	res, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, status, model, attempts, summary, request_key, purpose, owner_id, created_at, finished_at, settled_at)
		SELECT project_id, forge_id, repo, target, ref, base, ?, ?, 'cursor/grok-4.7-high', '[{"model":"cursor/grok-4.7-high","outcome":"answered"}]', 'Clean requeued audit', '', purpose, owner_id, ?, ?, ?
		FROM code_audits WHERE id = ?`,
		replacementSHA, AuditDone, now, now, now, auditID)
	if err != nil {
		t.Fatal(err)
	}
	requeuedID, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = ?, requeued_as = ? WHERE id = ?`, AuditCancelled, requeuedID, auditID); err != nil {
		t.Fatal(err)
	}

	a.s.sweepRounds(a.ctx)
	a.s.Wait()

	if created, _, _, _ := g.snapshot(); len(created) != 1 {
		t.Fatalf("opened %d PRs after requeued clean audit, want 1", len(created))
	}
	pr, err := a.s.prByID(a.ctx, a.s.db.R, 1)
	if err != nil {
		t.Fatal(err)
	}
	if pr.ArmedAt == nil || pr.HeadSHA != replacementSHA {
		t.Fatalf("PR armed=%v head_sha=%q, want armed pinned to replacement SHA %q", pr.ArmedAt != nil, pr.HeadSHA, replacementSHA)
	}
}

// WP-2236: a limit-paused RoundPending round whose audit has NOT finished must
// NOT be released prematurely at heldScreenWait (2h) by shipSettledRounds;
// roundLimitWait (24h) patience is preserved.
func TestNoWaitLimitPausedPendingWithoutFinishedAuditPreservesRoundLimitWait(t *testing.T) {
	const reviewedSHA = "8888888888888888888888888888888888888888"
	branch := "t3/limit-paused-pending"
	a, _, g, ag, task := cliNoWaitEnv(t, branch, reviewedSHA)
	lowCap := 0.01
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
		Limits: AutopilotLimits{MaxHourlyUSD: &lowCap}, Merge: true,
	}); err != nil {
		t.Fatal(err)
	}
	hour := a.clockNow().UnixMilli() - a.clockNow().UnixMilli()%3_600_000
	if _, err := a.s.db.W.Exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, hour, "laptop", "s", "", "claude-opus-5-5", 5_000_000); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: branch, Base: "main", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto,
		HeadSHA: reviewedSHA, HeadTime: shippedHeadTime,
	}); err != nil {
		t.Fatal(err)
	}
	// Put step into hourly pause without starting an audit, then advance past heldScreenWait (2h).
	a.tick(time.Second)
	a.clock = a.clock.Add(heldScreenWait + 10*time.Minute)
	a.s.shipSettledRounds(a.ctx)
	a.s.Wait()

	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("limit-paused pending round without finished audit released at 2h: opened %d PRs, want 0", len(created))
	}
}

// WP-2236: a taskless `--no-wait` ship whose session exits before the audit
// queues must survive an intervening sweepRounds tick and still open and arm
// pinned once its audit finishes 0 to do.
func TestNoWaitTasklessExitBeforeQueueSurvivesSweepAndOpensPinned(t *testing.T) {
	const reviewedSHA = "9999999999999999999999999999999999999999"
	branch := "t3/taskless-exit-before-queue"
	a, box, g, ag, _ := cliNoWaitEnv(t, branch, reviewedSHA)

	if _, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: branch, Base: "main", Title: "Taskless fix", Body: "Changes.",
		Review: ShipAuto, HeadSHA: reviewedSHA, HeadTime: shippedHeadTime,
	}); err != nil {
		t.Fatal(err)
	}
	// Session exits BEFORE advanceStep queues the audit.
	if _, err := a.s.SessionHook(a.ctx, a.admin, []HookEvent{
		hook("laptop", "antigravity-nowait-"+branch, "SessionEnd", func(h *HookEvent) { h.EndReason = "prompt_input_exit" }),
	}); err != nil {
		t.Fatal(err)
	}
	// Intervening sweepRounds must NOT skip the pending round while its step is alive.
	a.s.sweepRounds(a.ctx)
	var state string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != RoundPending {
		t.Fatalf("taskless round state after sweepRounds before queue = %q, want %q", state, RoundPending)
	}
	// Now advanceStep queues the audit, audit finishes 0 to do, PR opens and arms pinned.
	a.tick(time.Second)
	finishAuditAtSHA(t, a, box, reviewedSHA)
	a.tick(time.Second)
	a.s.Wait()

	if created, _, _, _ := g.snapshot(); len(created) != 1 {
		t.Fatalf("opened %d PRs for taskless --no-wait exit, want 1", len(created))
	}
	pr, err := a.s.prByID(a.ctx, a.s.db.R, 1)
	if err != nil {
		t.Fatal(err)
	}
	if pr.ArmedAt == nil || pr.HeadSHA != reviewedSHA {
		t.Fatalf("taskless PR armed=%v head_sha=%q, want armed pinned to %q", pr.ArmedAt != nil, pr.HeadSHA, reviewedSHA)
	}
}

// WP-2236 (ADR166 #2): a RoundDone round with decided findings after session
// exit MUST NOT bypass reviewAgain to arm; it opens fail-closed UNARMED.
func TestNoWaitEndedSessionWithDecidedFindingsFailsClosedUnarmed(t *testing.T) {
	const reviewedSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	branch := "t3/decided-findings-exited"
	a, box, g, ag, task := cliNoWaitEnv(t, branch, reviewedSHA)

	if _, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: branch, Base: "main", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto,
		HeadSHA: reviewedSHA, HeadTime: shippedHeadTime,
	}); err != nil {
		t.Fatal(err)
	}
	a.tick(time.Second)
	finishAuditAtSHA(t, a, box, reviewedSHA, "Critical race in merge queue")
	// Mark the finding fixed (Decided=1, Undecided=0), mark round done, end session+run.
	var roundID, auditID int64
	if err := a.s.db.R.QueryRow(`SELECT id, coalesce(audit_id, 0) FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID, &auditID); err != nil {
		t.Fatal(err)
	}
	now := a.clockNow().UnixMilli()
	if _, err := a.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'fixed', decided_at = ? WHERE audit_id = ?`, now, auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, read_state = ?, ended_at = ? WHERE id = ?`, RoundDone, readDone, now, roundID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.SessionHook(a.ctx, a.admin, []HookEvent{
		hook("laptop", "antigravity-nowait-"+branch, "SessionEnd", func(h *HookEvent) { h.EndReason = "prompt_input_exit" }),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_runs SET ended_at = ?, outcome = 'expired' WHERE issue_id = ? AND ended_at IS NULL`, now, task.ID); err != nil {
		t.Fatal(err)
	}

	a.s.sweepRounds(a.ctx)
	a.s.Wait()

	if created, _, _, _ := g.snapshot(); len(created) != 1 {
		t.Fatalf("opened %d PRs, want 1 unarmed failover PR", len(created))
	}
	pr, err := a.s.prByID(a.ctx, a.s.db.R, 1)
	if err != nil {
		t.Fatal(err)
	}
	if pr.ArmedAt != nil {
		t.Fatalf("RoundDone with decided findings after session/run exit was armed without reviewAgain (violates ADR166 #2)")
	}
}

// WP-2236: when a session moves on to another task after `wp ship --no-wait`
// (overwriting its autopilot_steps row) and a multi-model council sibling
// finishes 0 to do after the primary audit, settleOrphanCouncil stamps
// council_settled_at and decideRound opens and arms the PR pinned without
// stranding for 5 hours.
func TestNoWaitCouncilSettlesAndOpensPinnedAfterSessionMovedOn(t *testing.T) {
	const reviewedSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	branch := "t3/council-moved-on"
	a, box, g, ag, task1 := cliNoWaitEnv(t, branch, reviewedSHA)

	if _, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: branch, Base: "main", Title: task1.Title, Body: "Changes.",
		Issue: task1.Key, For: task1.Key, Review: ShipAuto,
		HeadSHA: reviewedSHA, HeadTime: shippedHeadTime,
	}); err != nil {
		t.Fatal(err)
	}
	a.tick(time.Second)
	var roundID, auditID int64
	if err := a.s.db.R.QueryRow(`SELECT id, coalesce(audit_id, 0) FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task1.ID).Scan(&roundID, &auditID); err != nil {
		t.Fatal(err)
	}
	now := a.clockNow().UnixMilli()
	// Add a running multi-model council sibling for roundID.
	res, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, status, model, request_key, purpose, owner_id, created_at)
		SELECT project_id, forge_id, repo, target, ref, base, ?, ?, 'claude/sonnet', ?, purpose, owner_id, ?
		FROM code_audits WHERE id = ?`,
		reviewedSHA, AuditRunning, fmt.Sprintf("review-round:%d:family:claude", roundID), now, auditID)
	if err != nil {
		t.Fatal(err)
	}
	sibID, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}

	// Session moves on to a second task (clearing the autopilot_steps row for roundID).
	task2 := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Second council task", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task2.Key, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`DELETE FROM autopilot_steps WHERE review_id = ?`, roundID); err != nil {
		t.Fatal(err)
	}

	// Primary finishes 0 to do while sibling is still running: must wait, not open yet.
	finishAuditAtSHA(t, a, box, reviewedSHA)
	a.s.sweepRounds(a.ctx)
	a.s.Wait()
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("opened %d PRs while council sibling still running, want 0", len(created))
	}

	// Now sibling finishes 0 to do; sweepRounds settles orphan council and opens+arms pinned.
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = ?, attempts = '[{"model":"claude/sonnet","outcome":"answered"}]', summary = 'Clean sibling', finished_at = ?, settled_at = ? WHERE id = ?`,
		AuditDone, now+1000, now+1000, sibID); err != nil {
		t.Fatal(err)
	}
	a.s.sweepRounds(a.ctx)
	a.s.Wait()

	if created, _, _, _ := g.snapshot(); len(created) != 1 {
		in, _ := a.s.roundInOf(a.ctx, roundID)
		t.Fatalf("opened %d PRs after council settled, want 1 (round=%+v in=%+v out=%+v)", len(created), a.round(roundID), in, decideRound(in))
	}
	pr, err := a.s.prByID(a.ctx, a.s.db.R, 1)
	if err != nil {
		t.Fatal(err)
	}
	if pr.ArmedAt == nil || pr.HeadSHA != reviewedSHA {
		t.Fatalf("PR armed=%v head_sha=%q, want armed pinned to %q", pr.ArmedAt != nil, pr.HeadSHA, reviewedSHA)
	}
}

// WP-2236: when a session exits before its pending `--no-wait` audit queues
// and the task is resolved before advanceStep ticks, advanceStep must consult
// decideRound's settlement guards and stop the step without launching an audit.
func TestNoWaitEndedSessionSkipsAuditLaunchForResolvedTask(t *testing.T) {
	const reviewedSHA = "cccccccccccccccccccccccccccccccccccccccc"
	branch := "t3/resolved-after-exit"
	a, _, _, ag, task := cliNoWaitEnv(t, branch, reviewedSHA)

	if _, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: branch, Base: "main", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto,
		HeadSHA: reviewedSHA, HeadTime: shippedHeadTime,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.SessionHook(a.ctx, a.admin, []HookEvent{
		hook("laptop", "antigravity-nowait-"+branch, "SessionEnd", func(h *HookEvent) { h.EndReason = "prompt_input_exit" }),
	}); err != nil {
		t.Fatal(err)
	}
	// Resolve the task before advanceStep ticks.
	if _, err := a.s.db.W.Exec(`UPDATE issues SET resolved_at = ? WHERE id = ?`, a.clockNow().UnixMilli(), task.ID); err != nil {
		t.Fatal(err)
	}

	a.tick(time.Second)
	a.s.Wait()

	var audits int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM code_audits`).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 0 {
		t.Fatalf("launched %d audits for resolved task after session exit, want 0", audits)
	}
}

// WP-2236: a requeued audit (work_log.audit_id cancelled -> requeued_as active/done
// with empty request_key) is recognized by roundHasLiveAudit/roundHasFinishedAudit
// even under an hourly spend pause and opens+arms pinned to its ToSHA.
func TestNoWaitRequeuedAuditSurvivesSpendPauseAndOpensPinned(t *testing.T) {
	const reviewedSHA = "dddddddddddddddddddddddddddddddddddddddd"
	branch := "t3/requeued-under-pause"
	a, _, g, ag, task := cliNoWaitEnv(t, branch, reviewedSHA)

	if _, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: branch, Base: "main", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto,
		HeadSHA: reviewedSHA, HeadTime: shippedHeadTime,
	}); err != nil {
		t.Fatal(err)
	}
	a.tick(time.Second)
	var roundID, auditID int64
	if err := a.s.db.R.QueryRow(`SELECT id, coalesce(audit_id, 0) FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID, &auditID); err != nil {
		t.Fatal(err)
	}
	// Requeue auditID -> requeuedID (request_key = '') finished 0 to do, then trigger hourly spend pause.
	now := a.clockNow().UnixMilli()
	res, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, to_sha, status, model, attempts, summary, request_key, purpose, owner_id, created_at, finished_at, settled_at)
		SELECT project_id, forge_id, repo, target, ref, base, ?, ?, 'cursor/grok-4.7-high', '[{"model":"cursor/grok-4.7-high","outcome":"answered"}]', 'Clean requeued', '', purpose, owner_id, ?, ?, ?
		FROM code_audits WHERE id = ?`,
		reviewedSHA, AuditDone, now, now, now, auditID)
	if err != nil {
		t.Fatal(err)
	}
	requeuedID, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = ?, requeued_as = ? WHERE id = ?`, AuditCancelled, requeuedID, auditID); err != nil {
		t.Fatal(err)
	}
	lowCap := 0.01
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
		Limits: AutopilotLimits{MaxHourlyUSD: &lowCap}, Merge: true,
	}); err != nil {
		t.Fatal(err)
	}
	hour := a.clockNow().UnixMilli() - a.clockNow().UnixMilli()%3_600_000
	if _, err := a.s.db.W.Exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		a.admin.User.ID, hour, "laptop", "s", "", "claude-opus-5-5", 5_000_000); err != nil {
		t.Fatal(err)
	}

	if !a.s.roundHasFinishedAudit(a.ctx, roundID) {
		t.Fatalf("roundHasFinishedAudit(%d) = false for requeued finished audit", roundID)
	}
	a.tick(reviewAuditRecheck + time.Second)
	a.s.shipSettledRounds(a.ctx)
	a.s.Wait()

	if created, _, _, _ := g.snapshot(); len(created) != 1 {
		t.Fatalf("opened %d PRs for requeued audit under spend pause, want 1", len(created))
	}
	pr, err := a.s.prByID(a.ctx, a.s.db.R, 1)
	if err != nil {
		t.Fatal(err)
	}
	if pr.ArmedAt == nil || pr.HeadSHA != reviewedSHA {
		t.Fatalf("PR armed=%v head_sha=%q, want armed pinned to %q", pr.ArmedAt != nil, pr.HeadSHA, reviewedSHA)
	}
}
