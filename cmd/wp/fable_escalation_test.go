package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The quota guard leaves alone the model Waypoint raised a runner job to, and
// nothing else: another model, or a session no runner started, is told of and
// stopped as before. It goes by the job, not the clock, so a job that outlives
// the escalation's end isn't stopped for what Waypoint started it on.
func TestQuotaGuardLeavesARaisedModelAlone(t *testing.T) {
	const fable = "claude-fable-5-2"
	now := time.Date(2027, 1, 14, 17, 59, 0, 0, time.UTC)
	policy := &guardPolicyCopy{ModelUSD: 3, Models: []string{"claude-sonnet-5-5"}}
	for name, tc := range map[string]struct {
		job, env, model string
		stopped         bool
	}{
		"the raised model":                  {"1", fable, fable, false},
		"with its context suffix":           {"1", fable, fable + "[1m]", false},
		"another dear model in that job":    {"1", fable, "claude-mythos-5-2", true},
		"a newer model of the same family":  {"1", fable, fable + "-1", true},
		"a job nobody raised":               {"1", "", fable, true},
		"the marker outside a runner's job": {"", fable, fable, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(slotWaitsEnv, "") // the test may run in a runner's job
			t.Setenv(runnerJobEnv, tc.job)
			t.Setenv(escalatedModelEnv, tc.env)
			look := func(at time.Time, cost float64) guardLook {
				return guardLook{now: at, cost: cost, auto: true, progress: true, model: tc.model, raised: escalatedModel(), policy: policy, prices: burnFallbackPrices, task: "WP-2405"}
			}
			g := &guardLocal{}
			g.decide(look(now, 0))
			text, stop, trip := g.decide(look(now.Add(5*time.Minute), 12))
			if !tc.stopped {
				if text != "" || stop != "" || trip != nil || g.ModelCost != 0 {
					t.Fatalf("text %q, stop %q, trip %+v, model cost %v: want none", text, stop, trip, g.ModelCost)
				}
				return
			}
			if !strings.Contains(stop, tc.model) || trip == nil || trip.Rule != "model" || trip.Action != "stopped" {
				t.Fatalf("stop %q, trip %+v: want the model rule's stop", stop, trip)
			}
		})
	}
}

func TestRunnerExecAgentLogsTemporaryFableEscalation(t *testing.T) {
	script := strings.Replace(fakeClaude, `pwd > "$out/cwd"`, "pwd > \"$out/cwd\"\nenv > \"$out/env\"", 1)
	rec := fakeCLI(t, "claude", script)
	remote := newGitRepo(t)
	gitOut(t, remote, "config", "receive.denyCurrentBranch", "ignore")
	p := newTestProc(t)
	run := newRun(time.Minute)
	o := p.execAgent(context.Background(), run, "agent", agentJob{
		CLI: "claude", Model: "claude-fable-5-2", Effort: "high",
		EscalatedFrom: "opus", EscalatedReason: "babysit strong rung",
		Prompt: "Fix the failing test.", Repo: remote, Branch: "agent/fable-fix", Push: true,
		Permission: "edit_run", CommitMessage: "Fix test",
	})
	if o.State != "done" {
		t.Fatalf("outcome = %+v\nlog:\n%s", o, run.out.text())
	}
	logText := run.out.text()
	for _, want := range []string{
		"Running claude (may run commands)\n",
		"Temporary Fable escalation: opus -> claude-fable-5-2 (babysit strong rung)",
	} {
		if !strings.Contains(logText, want) {
			t.Errorf("job log missing %q:\n%s", want, logText)
		}
	}
	args, _ := os.ReadFile(filepath.Join(rec, "args"))
	if !strings.Contains(string(args), "--model claude-fable-5-2") || !strings.Contains(string(args), "--effort high") {
		t.Errorf("claude args = %q, want --model claude-fable-5-2 --effort high", string(args))
	}
	envBytes, _ := os.ReadFile(filepath.Join(rec, "env"))
	if !strings.Contains(string(envBytes), escalatedModelEnv+"=claude-fable-5-2\n") {
		t.Errorf("escalated runner job missing %s=claude-fable-5-2 in env:\n%s", escalatedModelEnv, string(envBytes))
	}
	// Non-escalated runner job must NOT receive WAYPOINT_ESCALATED_MODEL.
	runPlain := newRun(time.Minute)
	o2 := p.execAgent(context.Background(), runPlain, "agent", agentJob{
		CLI: "claude", Model: "claude-fable-5-2", Prompt: "Manual run.", Repo: remote, Branch: "agent/manual-fable", Push: true,
		Permission: "edit_run", CommitMessage: "Manual",
	})
	if o2.State != "done" {
		t.Fatalf("plain outcome = %+v", o2)
	}
	envBytes2, _ := os.ReadFile(filepath.Join(rec, "env"))
	if strings.Contains(string(envBytes2), escalatedModelEnv+"=") {
		t.Errorf("non-escalated runner job unexpectedly received %s:\n%s", escalatedModelEnv, string(envBytes2))
	}
	// Verify JSON round-trip of jobMeta preserves escalation fields.
	meta := jobMeta{Job: 1, Kind: "agent", CLI: "claude", Model: "claude-fable-5-2", EscalatedFrom: "opus", EscalatedReason: "babysit strong rung"}
	b, _ := json.Marshal(meta)
	if !strings.Contains(string(b), `"escalated_from":"opus"`) || !strings.Contains(string(b), `"escalated_reason":"babysit strong rung"`) {
		t.Errorf("jobMeta json = %s", string(b))
	}
}
