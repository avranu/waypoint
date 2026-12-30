package core

import (
	"encoding/json"
	"testing"
	"time"
)

// recallAudit is a standalone audit of a codex-authored PR, Cursor 60% used a
// fifth into its cycle, on a box running cursor and claude: the Cursor slot
// yields to claude/sonnet.
func recallAudit(t *testing.T) (*bsEnv, int64, *Runner) {
	t.Helper()
	be := newBabysitEnv(t)
	box := be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
		r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
	})
	pr := be.openMine()
	seedCursorQuotaSample(t, be.s, be.admin, be.clockNow().Add(24*24*time.Hour), 60.0)
	a, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID, authorModel: "codex-gpt-5"})
	if err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	return be, a.ID, box
}

// takeAuditJob has r claim its next audit job, which must be one for cli.
func takeAuditJob(be *bsEnv, r *Runner, cli string) int64 {
	be.t.Helper()
	w := be.env.poll(be.admin, r, RunnerPoll{})
	if w.Job == nil {
		be.t.Fatalf("no job, want one for %s", cli)
	}
	var j AgentJob
	if err := json.Unmarshal(w.Job.Input, &j); err != nil {
		be.t.Fatal(err)
	}
	if j.CLI != cli {
		be.t.Fatalf("dispatched %s/%s, want %s", j.CLI, j.Model, cli)
	}
	return w.Job.ID
}

func finishAuditJob(be *bsEnv, job int64, in RunnerFinish) {
	be.t.Helper()
	if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, job, in); err != nil {
		be.t.Fatal(err)
	}
	be.s.Wait()
}

// leaveUntaken lets auditRunnerWait pass with runners online and claiming
// nothing.
func leaveUntaken(be *bsEnv, runners ...*Runner) {
	be.setClock(be.clockNow().Add(auditRunnerWait + time.Minute))
	zero := 0
	for _, r := range runners {
		be.env.poll(be.admin, r, RunnerPoll{Free: &zero, Lanes: []string{}})
	}
	be.s.CheckAudits(be.ctx)
	be.s.Wait()
}

// TestRecalledCursorIsTheLastSlot verifies audit #6897.2 and #6897.4: the
// substitute that trails a recalled Cursor slot has had its turn, so Cursor
// waits for a runner and gets its unreadable retry as the chain's last model.
func TestRecalledCursorIsTheLastSlot(t *testing.T) {
	t.Run("an untaken Cursor job keeps waiting", func(t *testing.T) {
		be, id, box := recallAudit(t)
		finishAuditJob(be, takeAuditJob(be, box, claudeCLI), RunnerFinish{State: "failed", Error: "model crashed"})
		leaveUntaken(be, box)
		got, err := be.s.GetAudit(be.ctx, be.admin, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != AuditRunning {
			t.Fatalf("audit = %s attempts=%+v, want still running", got.Status, got.Attempts)
		}
		takeAuditJob(be, box, "cursor")
	})
	t.Run("an unreadable answer is retried once", func(t *testing.T) {
		be, id, box := recallAudit(t)
		finishAuditJob(be, takeAuditJob(be, box, claudeCLI), RunnerFinish{State: "failed", Error: "model crashed"})
		bad, _ := json.Marshal(map[string]any{"answer": "not json"})
		finishAuditJob(be, takeAuditJob(be, box, "cursor"), RunnerFinish{State: "done", Result: bad})
		finishAuditJob(be, takeAuditJob(be, box, "cursor"), RunnerFinish{State: "done", Result: bad})
		got, err := be.s.GetAudit(be.ctx, be.admin, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status == AuditRunning || got.Status == AuditQueued {
			t.Fatalf("audit = %s attempts=%+v, want ended after one retry", got.Status, got.Attempts)
		}
	})
}

// TestUntakenSubstituteBeforeCursorRecall verifies audit #6897.3: an untaken
// substitute gives way to a busy gateway's retry, or to another local model,
// before the audit spends ahead-of-pace Cursor quota.
func TestUntakenSubstituteBeforeCursorRecall(t *testing.T) {
	setup := func(t *testing.T) (*bsEnv, int64, *Runner) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		gw := be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit}
		})
		box := be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
		})
		pr := be.openMine()
		seedCursorQuotaSample(t, be.s, be.admin, be.clockNow().Add(24*24*time.Hour), 60.0)
		a, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID, authorModel: "codex-gpt-5"})
		if err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		w := be.env.poll(be.admin, gw, RunnerPoll{})
		if w.Job == nil {
			t.Fatal("expected the gateway job")
		}
		res, _ := json.Marshal(map[string]any{"gateway_error": "rate_limit"})
		finishAuditJob(be, w.Job.ID, RunnerFinish{State: "failed", Result: res, Error: "rate limited"})
		return be, a.ID, box
	}
	t.Run("a busy gateway is retried", func(t *testing.T) {
		be, id, box := setup(t)
		leaveUntaken(be, box)
		got, err := be.s.GetAudit(be.ctx, be.admin, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Retries != 1 {
			t.Fatalf("audit = %s retries=%d attempts=%+v, want the chain run again", got.Status, got.Retries, got.Attempts)
		}
		if w := be.env.poll(be.admin, box, RunnerPoll{}); w.Job != nil {
			t.Fatalf("dispatched to the box instead of retrying the gateway: %s", w.Job.Input)
		}
	})
	t.Run("another local model is asked", func(t *testing.T) {
		be, _, box := setup(t)
		agy := be.runner(be.admin, "agybox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "antigravity"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
		})
		seedMeteredPoolSample(t, be.s, be.admin, QuotaPoolAntigravityGemini, be.clockNow(), 0.50, 10.0)
		leaveUntaken(be, box, agy)
		takeAuditJob(be, agy, assessorCLI)
	})
}

// TestRecallHoldsOnPaceSubstituteToNoWaiver verifies audit #6897.1: on-pace
// Cursor's yield waives no author family, so neither does the fallback after
// its substitute fails; the audit goes back to Cursor instead.
func TestRecallHoldsOnPaceSubstituteToNoWaiver(t *testing.T) {
	be := newBabysitEnv(t)
	taskGateway(t, be.s)
	gw := be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
		r.Features = []string{FeatureAudit, FeatureGatewayAudit}
	})
	box := be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}, {Name: "antigravity"}}
		r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
	})
	pr := be.openMine() // Claude-authored
	now := be.clockNow()
	seedCursorQuotaSample(t, be.s, be.admin, now.Add(15*24*time.Hour), 50.0)
	seedMeteredPoolSample(t, be.s, be.admin, QuotaPoolClaude, now, 0.50, 10.0)
	seedMeteredPoolSample(t, be.s, be.admin, QuotaPoolAntigravityGemini, now, 0.50, 45.0)
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
			project_id, forge_id, repo, target, ref, pr_id, status, model, instructions, owner_id, purpose, created_at, finished_at)
		VALUES (?, ?, ?, 'pr', 'oldhead', ?, 'done', 'cursor/grok-4.7-medium', ?, ?, '', ?, ?)`,
		be.p.ID, pr.ForgeID, pr.Repo, pr.ID, DefaultAuditInstructions, be.admin.User.ID, now.UnixMilli()-3600_000, now.UnixMilli()-3600_000); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID, authorModel: "claude-opus-5-5"}); err != nil {
		t.Fatal(err)
	}
	be.s.Wait()
	res, _ := json.Marshal(map[string]any{"gateway_error": gatewayNoModelAtBar})
	for range 2 { // the first retries once without the soft prior-family exclude
		if w := be.env.poll(be.admin, gw, RunnerPoll{}); w.Job != nil {
			finishAuditJob(be, w.Job.ID, RunnerFinish{State: "failed", Result: res, Error: "no model at bar"})
		}
	}
	finishAuditJob(be, takeAuditJob(be, box, assessorCLI), RunnerFinish{State: "failed", Error: "model crashed"})
	takeAuditJob(be, box, "cursor")
}

// TestSkippedSubstituteLeavesCursorAsLastSlot verifies audit #6906.1: when a
// yielded local substitute is skipped in advanceAuditNow (e.g. quota held
// before dispatch), Cursor is still the chain's last slot so an untaken Cursor
// job keeps waiting and a first unreadable answer is retried once.
func TestSkippedSubstituteLeavesCursorAsLastSlot(t *testing.T) {
	setupSkippedSub := func(t *testing.T) (*bsEnv, int64, *Runner) {
		t.Helper()
		be := newBabysitEnv(t)
		box := be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
		})
		pr := be.openMine()
		now := be.clockNow()
		seedCursorQuotaSample(t, be.s, be.admin, now.Add(24*24*time.Hour), 60.0)
		// Request the audit so Cursor yields to claude/sonnet, then rewind just
		// that queued job back to AuditQueued at its current slot and record a
		// 95% Claude 5h quota hold so advanceAuditNow skips claude/sonnet with
		// Outcome:"skipped".
		a, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID, authorModel: "codex-gpt-5"})
		if err != nil {
			t.Fatal(err)
		}
		be.s.Wait()
		got, err := be.s.GetAudit(be.ctx, be.admin, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.JobID == nil {
			t.Fatalf("expected substitute job queued, got status=%s attempts=%+v", got.Status, got.Attempts)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `DELETE FROM runner_jobs WHERE id = ?`, *got.JobID); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE code_audits SET status = ?, job_id = NULL WHERE id = ?`, AuditQueued, a.ID); err != nil {
			t.Fatal(err)
		}
		// Now Claude hits a 95% 5h quota hold before advanceAuditNow dispatches it.
		if err := be.s.RecordQuota(be.ctx, be.admin, UsageQuotaInput{
			Machine:  "testbox",
			Pool:     QuotaPoolClaude,
			Session:  "claude-live",
			FiveHour: &QuotaWindow{Percent: 95.0, ResetsAt: now.Add(2 * time.Hour).UnixMilli()},
		}); err != nil {
			t.Fatal(err)
		}
		be.s.advanceAudit(be.ctx, a.ID)
		be.s.Wait()
		return be, a.ID, box
	}

	t.Run("untaken Cursor keeps waiting after quota-held substitute is skipped", func(t *testing.T) {
		be, id, box := setupSkippedSub(t)
		leaveUntaken(be, box)
		got, err := be.s.GetAudit(be.ctx, be.admin, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != AuditRunning {
			t.Fatalf("audit = %s attempts=%+v, want still running (Cursor is last slot)", got.Status, got.Attempts)
		}
		takeAuditJob(be, box, "cursor")
	})

	t.Run("unreadable Cursor is retried once after quota-held substitute is skipped", func(t *testing.T) {
		be, id, box := setupSkippedSub(t)
		bad, _ := json.Marshal(map[string]any{"answer": "not json"})
		finishAuditJob(be, takeAuditJob(be, box, "cursor"), RunnerFinish{State: "done", Result: bad})
		// Must retry Cursor once instead of advancing past it.
		finishAuditJob(be, takeAuditJob(be, box, "cursor"), RunnerFinish{State: "done", Result: bad})
		got, err := be.s.GetAudit(be.ctx, be.admin, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status == AuditRunning || got.Status == AuditQueued {
			t.Fatalf("audit = %s attempts=%+v, want ended after one retry", got.Status, got.Attempts)
		}
	})
}

// TestClaudeSubstituteFailureChainsToAntigravityAndRetriesBusyGateway verifies
// audit #6906.2:
//  1. When Cursor yields to claude/sonnet and claude/sonnet fails with error or
//     timeout, Antigravity is tried next (both under PoolPaceAhead and
//     PoolPaceExhausted) instead of skipping straight to Cursor or failing.
//  2. On an AllowClaudeSonnet chain where gateway/audit was busy (rate_limit)
//     and Cursor yielded Target A to claude/sonnet which then errored, the busy
//     gateway is retried instead of burning ahead-of-pace Cursor in round 0.
func TestClaudeSubstituteFailureChainsToAntigravityAndRetriesBusyGateway(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cursorPct float64
		jobErr    string
	}{
		{"PoolPaceAhead error chains claude substitute to antigravity", 60.0, "model crashed"},
		{"PoolPaceAhead timeout chains claude substitute to antigravity", 60.0, "the model timed out"},
		{"PoolPaceExhausted error chains claude substitute to antigravity", 100.0, "model crashed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := newBabysitEnv(t)
			taskGateway(t, be.s)
			gw := be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
				r.Features = []string{FeatureAudit, FeatureGatewayAudit}
			})
			box := be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
				r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}, {Name: "antigravity"}}
				r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
			})
			pr := be.openMine()
			now := be.clockNow()
			seedCursorQuotaSample(t, be.s, be.admin, now.Add(24*24*time.Hour), tc.cursorPct)
			// Claude has slightly more headroom than Antigravity so claude/sonnet is picked first.
			seedMeteredPoolSample(t, be.s, be.admin, QuotaPoolClaude, now, 0.50, 10.0)
			seedMeteredPoolSample(t, be.s, be.admin, QuotaPoolAntigravityGemini, now, 0.50, 20.0)

			if _, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{PRID: pr.ID, authorModel: "codex-gpt-5"}); err != nil {
				t.Fatal(err)
			}
			be.s.Wait()
			wGW := be.env.poll(be.admin, gw, RunnerPoll{})
			if wGW.Job == nil {
				t.Fatal("expected gateway job")
			}
			failRes, _ := json.Marshal(map[string]any{"gateway_error": "model"})
			finishAuditJob(be, wGW.Job.ID, RunnerFinish{State: "failed", Result: failRes, Error: "model failed"})

			// First local substitute must be claude/sonnet; fail it.
			finishAuditJob(be, takeAuditJob(be, box, claudeCLI), RunnerFinish{State: "failed", Error: tc.jobErr})

			// Next job must be Antigravity, NOT Cursor and NOT AuditFailed.
			takeAuditJob(be, box, assessorCLI)
		})
	}

	t.Run("AllowClaudeSonnet Target A error after busy gateway retries gateway before Cursor", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		allow := true
		if _, err := be.s.SetAuditModelSettings(be.ctx, be.admin, AuditModelSettingsInput{AllowClaudeSonnet: &allow}); err != nil {
			t.Fatal(err)
		}
		gw := be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit}
		})
		box := be.runner(be.admin, "curclaude", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
		})
		pr := be.openMine()
		now := be.clockNow()
		seedCursorQuotaSample(t, be.s, be.admin, now.Add(24*24*time.Hour), 60.0)
		// Seed [gateway/audit, cursor/grok-4.7-medium, claude/sonnet] on a
		// codex-authored PR so Cursor yields Target A to claude/sonnet.
		modelsJSON, _ := json.Marshal([]AgentModel{
			{CLI: GatewayCLI, Model: gatewayAuditModel},
			{CLI: "cursor", Model: "grok-4.7-medium"},
			claudeSonnetAuditModel,
		})
		res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, base, pr_id, status, models, slot, instructions, prompt, owner_id, purpose, weakest, author_model, created_at)
			VALUES (?, ?, ?, 'pr', 'head1', 'main', ?, 'queued', ?, 0, ?, 'Review this pull request.', ?, '', ?, 'codex-gpt-5', ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, string(modelsJSON), DefaultAuditInstructions, be.admin.User.ID, reviewFloorBar, now.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()

		be.s.advanceAudit(be.ctx, id)
		be.s.Wait()
		wGW := be.env.poll(be.admin, gw, RunnerPoll{})
		if wGW.Job == nil {
			t.Fatal("expected gateway job")
		}
		busyRes, _ := json.Marshal(map[string]any{"gateway_error": "rate_limit"})
		finishAuditJob(be, wGW.Job.ID, RunnerFinish{State: "failed", Result: busyRes, Error: "rate limited"})

		// Cursor yields Target A to claude/sonnet; fail claude/sonnet with an error.
		finishAuditJob(be, takeAuditJob(be, box, claudeCLI), RunnerFinish{State: "failed", Error: "model crashed"})

		// Must retry busy gateway in round 1 rather than burning ahead-of-pace Cursor in round 0.
		if wCur := be.env.poll(be.admin, box, RunnerPoll{}); wCur.Job != nil {
			t.Fatalf("burned Cursor instead of retrying busy gateway: %s", wCur.Job.Input)
		}
		got, err := be.s.GetAudit(be.ctx, be.admin, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != AuditQueued || got.Retries != 1 {
			t.Fatalf("audit = status:%s retries:%d attempts:%+v, want queued retries=1", got.Status, got.Retries, got.Attempts)
		}
	})
}

// TestCursorAfterNonFallbackGatewayFailureDoesNotFallBackLocally verifies
// audit #6906.3: when Cursor yields Target A to gateway/audit and gateway/audit
// fails with a non-fallback-eligible outcome (review-round no_model_at_bar or
// gateway unreadable output), failing Cursor afterward must NOT trigger local
// fallback.
func TestCursorAfterNonFallbackGatewayFailureDoesNotFallBackLocally(t *testing.T) {
	t.Run("review-round no_model_at_bar forbids local fallback after Cursor fails", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		gw := be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit}
		})
		box := be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}, {Name: "antigravity"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
		})
		pr := be.openMine()
		now := be.clockNow()
		seedCursorQuotaSample(t, be.s, be.admin, now.Add(24*24*time.Hour), 60.0)
		modelsJSON, _ := json.Marshal([]AgentModel{
			{CLI: "cursor", Model: "grok-4.7-medium"},
			{CLI: GatewayCLI, Model: gatewayAuditModel},
		})
		res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, base, pr_id, status, models, slot, instructions, prompt, owner_id, purpose, request_key, weakest, author_model, created_at)
			VALUES (?, ?, ?, 'pr', 'head1', 'main', ?, 'queued', ?, 0, ?, 'Review this pull request.', ?, ?, 'review-round:42', ?, 'codex-gpt-5', ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, string(modelsJSON), DefaultAuditInstructions, be.admin.User.ID, AuditReview, reviewFloorBar, now.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()

		be.s.advanceAudit(be.ctx, id)
		be.s.Wait()
		// Target A tries gateway/audit first.
		wGW := be.env.poll(be.admin, gw, RunnerPoll{})
		if wGW.Job == nil {
			t.Fatal("expected gateway job from Target A")
		}
		noBarRes, _ := json.Marshal(map[string]any{"gateway_error": gatewayNoModelAtBar})
		finishAuditJob(be, wGW.Job.ID, RunnerFinish{State: "failed", Result: noBarRes, Error: "no model at bar"})

		// Cursor runs next (local fallback is blocked by review-round no_model_at_bar); fail Cursor.
		finishAuditJob(be, takeAuditJob(be, box, "cursor"), RunnerFinish{State: "failed", Error: "model crashed"})

		if wLocal := be.env.poll(be.admin, box, RunnerPoll{}); wLocal.Job != nil {
			t.Fatalf("dispatched local fallback after review-round no_model_at_bar + Cursor failure: %s", wLocal.Job.Input)
		}
	})

	t.Run("gateway unreadable output forbids local fallback after Cursor fails", func(t *testing.T) {
		be := newBabysitEnv(t)
		taskGateway(t, be.s)
		gw := be.runner(be.admin, "gwbox", func(r *RunnerRegistration) {
			r.Features = []string{FeatureAudit, FeatureGatewayAudit}
		})
		box := be.runner(be.admin, "allbox", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}, {Name: "antigravity"}}
			r.Features = []string{FeatureConfine, FeatureConfineAntigravity, FeatureAudit}
		})
		pr := be.openMine()
		now := be.clockNow()
		seedCursorQuotaSample(t, be.s, be.admin, now.Add(24*24*time.Hour), 60.0)
		modelsJSON, _ := json.Marshal([]AgentModel{
			{CLI: "cursor", Model: "grok-4.7-medium"},
			{CLI: GatewayCLI, Model: gatewayAuditModel},
		})
		res, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO code_audits(
				project_id, forge_id, repo, target, ref, base, pr_id, status, models, slot, instructions, prompt, owner_id, purpose, weakest, author_model, created_at)
			VALUES (?, ?, ?, 'pr', 'head1', 'main', ?, 'queued', ?, 0, ?, 'Review this pull request.', ?, '', ?, 'codex-gpt-5', ?)`,
			be.p.ID, pr.ForgeID, pr.Repo, pr.ID, string(modelsJSON), DefaultAuditInstructions, be.admin.User.ID, reviewFloorBar, now.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()

		be.s.advanceAudit(be.ctx, id)
		be.s.Wait()
		bad, _ := json.Marshal(map[string]any{"answer": "not json"})
		// Gateway returns unreadable output (either once if another slot follows, or twice if last).
		for range 2 {
			if wGW := be.env.poll(be.admin, gw, RunnerPoll{}); wGW.Job != nil {
				finishAuditJob(be, wGW.Job.ID, RunnerFinish{State: "done", Result: bad})
			}
		}

		// Cursor runs next; fail Cursor.
		finishAuditJob(be, takeAuditJob(be, box, "cursor"), RunnerFinish{State: "failed", Error: "model crashed"})

		if wLocal := be.env.poll(be.admin, box, RunnerPoll{}); wLocal.Job != nil {
			t.Fatalf("dispatched local fallback after gateway unreadable + Cursor failure: %s", wLocal.Job.Input)
		}
	})
}
