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
		r.Features = []string{FeatureConfine, FeatureAudit}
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
			r.Features = []string{FeatureConfine, FeatureAudit}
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
			r.Features = []string{FeatureConfine, FeatureAudit}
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
		r.Features = []string{FeatureConfine, FeatureAudit}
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
