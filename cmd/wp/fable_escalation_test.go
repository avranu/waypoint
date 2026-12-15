package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestGuardTempFableRunnerExemptionAndAutoRevert(t *testing.T) {
	expiry := time.Date(2027, 1, 14, 18, 0, 0, 0, time.UTC)
	active := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	// Cross-boundary JSON round-trip: server core.GuardPolicy -> CLI guardPolicyCopy (4613.24).
	srvPol := core.GuardPolicy{
		ChurnUSD:          20,
		SessionUSD:        60,
		Hours:             12,
		IdleHours:         8,
		ModelUSD:          3,
		Models:            []string{"claude-sonnet-5-5"},
		TempAllowedModels: []string{"claude-fable-5-2"},
		TempAllowedUntil:  &expiry,
		BurstUSD:          60,
		Pace:              true,
	}
	rawPol, err := json.Marshal(srvPol)
	if err != nil {
		t.Fatal(err)
	}
	policy := func() *guardPolicyCopy {
		var p guardPolicyCopy
		if err := json.Unmarshal(rawPol, &p); err != nil {
			t.Fatal(err)
		}
		return &p
	}
	if p := policy(); !slices.Equal(p.TempAllowedModels, []string{"claude-fable-5-2"}) || p.TempAllowedUntil == nil || !p.TempAllowedUntil.Equal(expiry) {
		t.Fatalf("server->CLI GuardPolicy JSON mismatch: %+v", p)
	}

	// Escalated runner job on claude-fable-5-2 during the authorized window: no model alert or stop.
	g := &guardLocal{}
	g.decide(guardLook{now: active, cost: 0, auto: true, runnerJob: true, escalatedModel: "claude-fable-5-2", model: "claude-fable-5-2", policy: policy(), prices: burnFallbackPrices, task: "WP-2405"})
	if text, stop, trip := g.decide(guardLook{now: active.Add(time.Minute), cost: 15, auto: true, runnerJob: true, escalatedModel: "claude-fable-5-2", progress: true, model: "claude-fable-5-2", policy: policy(), prices: burnFallbackPrices, task: "WP-2405"}); text != "" || stop != "" || trip != nil || g.ModelCost != 0 {
		t.Fatalf("authorized escalated runner job on fable tripped guard: text=%q stop=%q trip=%+v modelCost=%v", text, stop, trip, g.ModelCost)
	}

	// Non-escalated (manual) runner job on claude-fable-5-2 during the window: NOT exempt (4613.4).
	g = &guardLocal{}
	g.decide(guardLook{now: active, cost: 0, auto: true, runnerJob: true, escalatedModel: "", model: "claude-fable-5-2", policy: policy(), prices: burnFallbackPrices, task: "WP-2405"})
	if _, stop, trip := g.decide(guardLook{now: active.Add(time.Minute), cost: 12, auto: true, runnerJob: true, escalatedModel: "", progress: true, model: "claude-fable-5-2", policy: policy(), prices: burnFallbackPrices, task: "WP-2405"}); !strings.Contains(stop, "claude-fable-5-2") || trip == nil || trip.Rule != "model" || trip.Action != "stopped" {
		t.Fatalf("non-escalated manual runner job on fable should still stop: stop=%q trip=%+v", stop, trip)
	}

	// Non-runner automation session on claude-fable-5-2 during the window: still flagged and stopped.
	g = &guardLocal{}
	g.decide(guardLook{now: active, cost: 0, auto: true, runnerJob: false, escalatedModel: "claude-fable-5-2", model: "claude-fable-5-2", policy: policy(), prices: burnFallbackPrices, task: "WP-2405"})
	if text, stop, trip := g.decide(guardLook{now: active.Add(time.Minute), cost: 4, auto: true, runnerJob: false, escalatedModel: "claude-fable-5-2", progress: true, model: "claude-fable-5-2", policy: policy(), prices: burnFallbackPrices, task: "WP-2405"}); !strings.Contains(text, "runs on claude-fable-5-2") || stop != "" || trip == nil || trip.Rule != "model" {
		t.Fatalf("non-runner session on fable should still tell: text=%q stop=%q trip=%+v", text, stop, trip)
	}
	if _, stop, trip := g.decide(guardLook{now: active.Add(2 * time.Minute), cost: 12, auto: true, runnerJob: false, escalatedModel: "claude-fable-5-2", progress: true, model: "claude-fable-5-2", policy: policy(), prices: burnFallbackPrices, task: "WP-2405"}); !strings.Contains(stop, "claude-fable-5-2") || trip == nil || trip.Rule != "model" || trip.Action != "stopped" {
		t.Fatalf("non-runner session on fable should still stop: stop=%q trip=%+v", stop, trip)
	}
	// stopStands uses the session's stored runner flag, not the checking process's env (4613.6, 4613.23).
	t.Setenv(runnerJobEnv, "1")
	t.Setenv(escalatedModelEnv, "claude-fable-5-2")
	if !g.stopStands(policy(), nil, active.Add(3*time.Minute), 12) {
		t.Fatal("non-runner session model stop was wrongly cleared by checking process env")
	}

	// Strict model matching: reject reverse-prefixes ("claude", "claude-fable"), allow exact and dated/context suffixes (4613.14).
	for _, bad := range []string{"claude", "claude-f", "claude-fable", "claude-fable-5", "claude-fable-5-20"} {
		if guardTempModelAllowed(bad, active, true, "claude-fable-5-2", policy()) {
			t.Errorf("guardTempModelAllowed wrongly accepted %q", bad)
		}
	}
	for _, ok := range []string{"claude-fable-5-2", "claude-fable-5-2-20261201", "claude-fable-5-2[1m]"} {
		if !guardTempModelAllowed(ok, active, true, "claude-fable-5-2", policy()) {
			t.Errorf("guardTempModelAllowed rejected valid variant %q", ok)
		}
	}

	// Unrelated expensive models (mythos, opus) in an escalated runner job are NOT exempted.
	for _, other := range []string{"claude-mythos-5-2", "claude-opus-5-5"} {
		g = &guardLocal{}
		g.decide(guardLook{now: active, cost: 0, auto: true, runnerJob: true, escalatedModel: "claude-fable-5-2", model: other, policy: policy(), prices: burnFallbackPrices, task: "WP-2405"})
		if _, stop, trip := g.decide(guardLook{now: active.Add(time.Minute), cost: 12, auto: true, runnerJob: true, escalatedModel: "claude-fable-5-2", progress: true, model: other, policy: policy(), prices: burnFallbackPrices, task: "WP-2405"}); !strings.Contains(stop, other) || trip == nil || trip.Rule != "model" || trip.Action != "stopped" {
			t.Fatalf("runner job on unauthorized %s should still trip model rule: stop=%q trip=%+v", other, stop, trip)
		}
	}

	// At exact expiry (2027-01-14T18:00:00Z), even a cached policy stops exempting fable.
	g = &guardLocal{}
	g.decide(guardLook{now: expiry, cost: 0, auto: true, runnerJob: true, escalatedModel: "claude-fable-5-2", model: "claude-fable-5-2", policy: policy(), prices: burnFallbackPrices, task: "WP-2405"})
	if text, stop, trip := g.decide(guardLook{now: expiry.Add(time.Minute), cost: 4, auto: true, runnerJob: true, escalatedModel: "claude-fable-5-2", progress: true, model: "claude-fable-5-2", policy: policy(), prices: burnFallbackPrices, task: "WP-2405"}); !strings.Contains(text, "runs on claude-fable-5-2") || stop != "" || trip == nil || trip.Rule != "model" {
		t.Fatalf("expired runner job on fable should tell: text=%q stop=%q trip=%+v", text, stop, trip)
	}
	if _, stop, trip := g.decide(guardLook{now: expiry.Add(2 * time.Minute), cost: 12, auto: true, runnerJob: true, escalatedModel: "claude-fable-5-2", progress: true, model: "claude-fable-5-2", policy: policy(), prices: burnFallbackPrices, task: "WP-2405"}); !strings.Contains(stop, "claude-fable-5-2") || trip == nil || trip.Rule != "model" || trip.Action != "stopped" {
		t.Fatalf("expired runner job on fable should stop: stop=%q trip=%+v", stop, trip)
	}

	// CLI live guard display shows temporary runner escalation while active and hides it after expiry.
	rep := guardLiveReport{Who: "jess", Policy: policy(), Days: 7}
	if txt := guardLiveText(&rep, active); !strings.Contains(txt, "temp runner escalation: claude-fable-5-2 until 2027-01-14 18:00 UTC") {
		t.Errorf("active guardLiveText missing temp escalation note:\n%s", txt)
	}
	if txt := guardLiveText(&rep, expiry); strings.Contains(txt, "temp runner escalation") {
		t.Errorf("expired guardLiveText still showed temp escalation note:\n%s", txt)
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
		"Running claude (may run commands, model claude-fable-5-2, effort high)",
		"Temporary Fable escalation: opus -> claude-fable-5-2 (babysit strong rung)",
	} {
		if !strings.Contains(logText, want) {
			t.Errorf("job log missing %q:\n%s", want, logText)
		}
	}
	res := o.Result.(map[string]any)
	if res["model"] != "claude-fable-5-2" || res["escalated_from"] != "opus" || res["escalated_reason"] != "babysit strong rung" {
		t.Errorf("result missing escalation fields: %+v", res)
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
