package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
		"the raised model":                       {"1", fable, fable, false},
		"with its context suffix":                {"1", fable, fable + "[1m]", false},
		"another dear model in that job":         {"1", fable, "claude-mythos-5-2", true},
		"a newer model of the same family":       {"1", fable, fable + "-1", true},
		"a bare alias matching canonical":        {"1", "opus", "claude-opus-5-5", false},
		"a bare alias with context suffix":       {"1", "opus", "claude-opus-5-6[1m]", false},
		"a bare alias env with context suffix":   {"1", "opus[1m]", "claude-opus-5-5", false},
		"a pinned model env with context suffix": {"1", fable + "[1m]", fable, false},
		"a bare alias stops another family":      {"1", "opus", fable, true},
		"a bare alias [1m] stops another family": {"1", "opus[1m]", fable, true},
		"a job nobody raised":                    {"1", "", fable, true},
		"the marker outside a runner's job":      {"", fable, fable, true},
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
		"Escalated model: opus -> claude-fable-5-2 (babysit strong rung)",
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

func TestRunnerEscalationCLI(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody map[string]any
	resp := map[string]any{"enabled": false, "active": false, "source": "default"}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		gotBody = nil
		if r.Method == http.MethodPut {
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer ts.Close()

	runCmd := func(args ...string) (string, error) {
		var out bytes.Buffer
		c, _ := newCLI(&out, &out)
		c.cfg.Server = ts.URL
		c.cfg.Token = "tok"
		err := cmdRunnerEscalation(c, args)
		return out.String(), err
	}

	// GET default off.
	out, err := runCmd()
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	if gotMethod != http.MethodGet || gotPath != "/api/v1/admin/job-escalation" || !strings.Contains(out, "off (default)") {
		t.Fatalf("GET got %s %s %q", gotMethod, gotPath, out)
	}

	// PUT --target + --effort enables automatically.
	resp = map[string]any{"enabled": true, "active": true, "cli": "antigravity", "model": "gemini-4-neon-high", "effort": "high", "source": "settings"}
	out, err = runCmd("--target", "antigravity/gemini-4-neon-high", "--effort", "high")
	if err != nil {
		t.Fatalf("PUT target: %v", err)
	}
	if gotMethod != http.MethodPut || gotBody["target"] != "antigravity/gemini-4-neon-high" || gotBody["effort"] != "high" || gotBody["enabled"] != true {
		t.Fatalf("PUT body = %+v", gotBody)
	}
	if !strings.Contains(out, "active") || !strings.Contains(out, "antigravity/gemini-4-neon-high") {
		t.Fatalf("PUT output = %q", out)
	}

	// PUT --reset clears back to default.
	resp = map[string]any{"enabled": false, "active": false, "source": "default"}
	if _, err := runCmd("--reset"); err != nil {
		t.Fatalf("PUT reset: %v", err)
	}
	if gotMethod != http.MethodPut || gotBody["reset"] != true {
		t.Fatalf("reset body = %+v", gotBody)
	}

	// Conflicting flags are rejected locally.
	if _, err := runCmd("--on", "--off"); err == nil {
		t.Fatal("expected error for --on --off")
	}
	if _, err := runCmd("--reset", "--off"); err == nil {
		t.Fatal("expected error for --reset --off")
	}
}
