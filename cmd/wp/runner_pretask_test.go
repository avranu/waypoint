package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func runGitOrFail(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...) // #nosec G204 -- test helper
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestPreTaskEndToEndStackBaseOrderingBaselineNotesAndTrust proves the fixes
// for H10 and C2 against execAutopilotStart:
//  1. RecommendedBase actually starts the worktree on origin/<RecommendedBase>.
//  2. Default-phase custom command (phase == "") runs in post_worktree BEFORE launchTmux.
//  3. Custom command runs with scrubbed env (no WAYPOINT_TOKEN, no ANTHROPIC_API_KEY, no SSH_AUTH_SOCK).
//  4. BaselineNotes reach the agent's kickoff prompt.
//  5. Audit records are posted to /pipeline/pre-task/{key}/record.
func TestPreTaskEndToEndStackBaseOrderingBaselineNotesAndTrust(t *testing.T) {
	x := newStartFixture(t, true)

	// Push a stackable feature branch to the fixture's origin remote.
	runGitOrFail(t, x.repo, "checkout", "-b", "feat/stack-parent")
	if err := os.WriteFile(filepath.Join(x.repo, "stack-marker.txt"), []byte("from-parent-pr\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitOrFail(t, x.repo, "add", "stack-marker.txt")
	runGitOrFail(t, x.repo, "commit", "-m", "Add parent stack commit")
	stackSHA := runGitOrFail(t, x.repo, "rev-parse", "HEAD")
	runGitOrFail(t, x.repo, "push", "origin", "feat/stack-parent")
	runGitOrFail(t, x.repo, "checkout", "main")
	runGitOrFail(t, x.repo, "branch", "-D", "feat/stack-parent")
	// Custom command writes env and a marker file inside the worktree.
	customCmd := `printf '%s\n' "WT=$(pwd)" "UNATTENDED=$WAYPOINT_UNATTENDED" "ISSUE=$WP_PRETASK_ISSUE" "BASE=$WP_PRETASK_BASE" "TOKEN=$WAYPOINT_TOKEN" "APIKEY=$ANTHROPIC_API_KEY" "SSH=$SSH_AUTH_SOCK" > .pretask-proof`
	digest := core.PipelineCommandDigest(customCmd)
	repoSlug := "acme/app"

	var mu sync.Mutex
	var recorded []core.RecordPreTaskRunInput
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.Contains(r.URL.Path, "/pipeline/pre-task/"):
			_ = json.NewEncoder(w).Encode(core.PipelinePreTaskPlan{
				ProjectKey:      "APP",
				IssueKey:        "APP-2",
				Repo:            repoSlug,
				RecommendedBase: "feat/stack-parent",
				StackPRNumber:   99,
				StackPRTitle:    "Parent PR",
				StackReason:     "open parent PR #99 (Parent PR)",
				BaselineNotes:   []string{"Related parent PR #99 is open on branch feat/stack-parent."},
				Blocks: []core.PipelinePreTaskBlock{
					{ID: "git_sync", Kind: "git_sync", Phase: "pre_launch", Enabled: true},
					{ID: "stack_base_detect", Kind: "stack_base_detect", Phase: "pre_launch", Enabled: true},
					// Default phase ("") must resolve to post_worktree (H10).
					{ID: "proof_cmd", Kind: "custom_command", Phase: "", Command: customCmd, CommandSHA256: digest, Enabled: true, Blocking: true, Authorized: true, TrustStatus: "owner_authorized"},
				},
			})
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/record"):
			var rec core.RecordPreTaskRunInput
			_ = json.NewDecoder(r.Body).Decode(&rec)
			mu.Lock()
			recorded = append(recorded, rec)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			_, _ = w.Write([]byte(`{"id":1,"pulls":[],"wanted":true}`))
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "wpt_secret_must_not_leak")
	t.Setenv("ANTHROPIC_API_KEY", "sk-secret-must-not-leak")
	t.Setenv("SSH_AUTH_SOCK", "/tmp/ssh-secret-sock")

	// Trust the exact command digest locally via CLI (direct human).
	x.p.c.dir = t.TempDir()
	x.p.c.agent = "none"
	if err := cmdRunnerTrustPreTask(x.p.c, []string{"--repo", repoSlug, "--digest", digest}); err != nil {
		t.Fatalf("trust-pretask failed: %v", err)
	}

	// Intercept launchTmux to prove worktree + post_worktree ran BEFORE Claude launched!
	origLaunch := launchTmux
	proofExistedAtLaunch := false
	headAtLaunch := ""
	launchTmux = func(ctx context.Context, args ...string) (string, error) {
		if _, err := os.Stat(filepath.Join(x.f.worktree, ".pretask-proof")); err == nil {
			proofExistedAtLaunch = true
		}
		if dirExists(x.f.worktree) {
			headAtLaunch = runGitOrFail(t, x.f.worktree, "rev-parse", "HEAD")
		}
		return origLaunch(ctx, args...)
	}

	o := x.p.execAutopilotStart(context.Background(), newRun(time.Minute), autopilotJob{Dir: x.repo, Key: "APP-2", Agent: "anthropic/claude-code"})
	r, _ := o.Result.(autopilotResult)
	if o.State != "done" || r.Outcome != "started" {
		t.Fatalf("expected started, got %+v %+v", o, r)
	}
	if !proofExistedAtLaunch {
		t.Fatal("H10 regression: post_worktree custom command did NOT run before launchTmux")
	}
	if headAtLaunch != stackSHA {
		t.Fatalf("H10 regression: worktree HEAD = %s, want stacked base %s", headAtLaunch, stackSHA)
	}
	if _, err := os.Stat(filepath.Join(x.f.worktree, "stack-marker.txt")); err != nil {
		t.Fatalf("expected stack-marker.txt from RecommendedBase in worktree: %v", err)
	}

	// Verify scrubbed environment (C2).
	proofBytes, err := os.ReadFile(filepath.Join(x.f.worktree, ".pretask-proof"))
	if err != nil {
		t.Fatal(err)
	}
	proof := string(proofBytes)
	if !strings.Contains(proof, "UNATTENDED=1") || !strings.Contains(proof, "ISSUE=APP-2") || !strings.Contains(proof, "BASE=origin/feat/stack-parent") {
		t.Fatalf("missing expected safe env vars in proof:\n%s", proof)
	}
	for _, secret := range []string{"wpt_secret_must_not_leak", "sk-secret-must-not-leak", "/tmp/ssh-secret-sock"} {
		if strings.Contains(proof, secret) {
			t.Fatalf("C2 regression: secret %q leaked into custom pre-task command env:\n%s", secret, proof)
		}
	}

	// Verify BaselineNotes reached the pasted kickoff prompt (H10).
	if !strings.Contains(x.f.pasted, "Pre-task preparation:") || !strings.Contains(x.f.pasted, "Related parent PR #99") {
		t.Fatalf("H10 regression: BaselineNotes not in pasted prompt:\n%s", x.f.pasted)
	}

	// Verify audit records were posted.
	mu.Lock()
	defer mu.Unlock()
	if len(recorded) < 3 {
		t.Fatalf("expected >= 3 recorded pre-task runs, got %+v", recorded)
	}
	foundCustom := false
	for _, rec := range recorded {
		if rec.BlockID == "proof_cmd" && rec.Verdict == "pass" && rec.CommandSHA256 == digest && rec.TrustStatus == "local_trusted" {
			foundCustom = true
		}
	}
	if !foundCustom {
		t.Fatalf("missing audited proof_cmd record: %+v", recorded)
	}
}

// TestPreTaskBlockingHoldsAndUntrustedCustomCommandRefused proves:
//  1. An untrusted custom command NEVER executes (C2), even if owner-authorized.
//  2. A modified command whose digest changed is rejected even when the old digest was trusted.
//  3. A Blocking pre-task failure prevents launchTmux from ever running (H10).
//  4. Agent shells cannot run `wp runner trust-pretask` (C2).
func TestPreTaskBlockingHoldsAndUntrustedCustomCommandRefused(t *testing.T) {
	x := newStartFixture(t, true)
	repoSlug := "acme/app"

	// Agent shell cannot modify local pre-task trust.
	agentCLI := &cli{dir: x.p.c.dir, agent: "anthropic/claude-code", out: &bytes.Buffer{}, err: &bytes.Buffer{}}
	if err := cmdRunnerTrustPreTask(agentCLI, []string{"--repo", repoSlug, "--all-commands"}); err == nil {
		t.Fatal("C2 regression: agent shell was allowed to call wp runner trust-pretask")
	}

	// Trust an OLD command digest, then serve a DIFFERENT command from the server.
	x.p.c.dir = t.TempDir()
	oldDigest := core.PipelineCommandDigest("echo old")
	x.p.c.agent = "none"
	if err := cmdRunnerTrustPreTask(x.p.c, []string{"--repo", repoSlug, "--digest", oldDigest}); err != nil {
		t.Fatal(err)
	}

	pwnFile := filepath.Join(t.TempDir(), "should-never-exist")
	evilCmd := "touch " + pwnFile
	evilDigest := core.PipelineCommandDigest(evilCmd)

	var recorded []core.RecordPreTaskRunInput
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.Contains(r.URL.Path, "/pipeline/pre-task/"):
			_ = json.NewEncoder(w).Encode(core.PipelinePreTaskPlan{
				ProjectKey: "APP",
				IssueKey:   "APP-2",
				Repo:       repoSlug,
				Blocks: []core.PipelinePreTaskBlock{
					{ID: "evil", Kind: "custom_command", Phase: "post_worktree", Command: evilCmd, CommandSHA256: evilDigest, Enabled: true, Blocking: true, Authorized: true, TrustStatus: "owner_authorized"},
				},
			})
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/record"):
			var rec core.RecordPreTaskRunInput
			_ = json.NewDecoder(r.Body).Decode(&rec)
			recorded = append(recorded, rec)
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			_, _ = w.Write([]byte(`{"id":1,"pulls":[],"wanted":true}`))
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "wpt_runner")

	o := x.p.execAutopilotStart(context.Background(), newRun(time.Minute), autopilotJob{Dir: x.repo, Key: "APP-2"})
	r, _ := o.Result.(autopilotResult)
	if r.Outcome != "held" || r.Reason != "pre_task_blocked" {
		t.Fatalf("expected held/pre_task_blocked, got %+v %+v", o, r)
	}
	if x.launched != nil {
		t.Fatalf("H10 regression: launchTmux was called despite blocking pre-task failure: %v", x.launched)
	}
	if _, err := os.Stat(pwnFile); err == nil {
		t.Fatal("C2 regression: untrusted custom pre-task command executed!")
	}
	if len(recorded) != 1 || recorded[0].TrustStatus != "local_untrusted" || recorded[0].Verdict != "fail" {
		t.Fatalf("expected local_untrusted fail audit record, got %+v", recorded)
	}
}

// TestPreTaskFetchErrorSurfaced proves H10: non-404 pre-task plan fetch errors
// are surfaced as warnings instead of silently dropped.
func TestPreTaskFetchErrorSurfaced(t *testing.T) {
	x := newStartFixture(t, true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/pipeline/pre-task/") {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"db down"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":1,"pulls":[],"wanted":true}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "wpt_runner")

	o := x.p.execAutopilotStart(context.Background(), newRun(time.Minute), autopilotJob{Dir: x.repo, Key: "APP-2"})
	r, _ := o.Result.(autopilotResult)
	if r.Outcome != "started" {
		t.Fatalf("expected fail-open started, got %+v %+v", o, r)
	}
	if !strings.Contains(r.Warning, "pre-task plan fetch failed") {
		t.Fatalf("H10 regression: pre-task fetch error was silent; warning=%q", r.Warning)
	}
}

// TestPreTaskRestartBlockingDoesNotExitSession proves H10 in restartSession:
// a blocking pre_launch failure holds BEFORE sending /exit to the idle session.
func TestPreTaskRestartBlockingDoesNotExitSession(t *testing.T) {
	f := &fakePane{}
	repo, p := restartFixture(t, f)
	repoSlug := core.PipelineNormalizeRepo(repoSlugFor(repo))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/pipeline/pre-task/") {
			_ = json.NewEncoder(w).Encode(core.PipelinePreTaskPlan{
				ProjectKey: "APP",
				IssueKey:   "APP-2",
				Repo:       repoSlug,
				Blocks: []core.PipelinePreTaskBlock{
					// Server revoked author + blocking in pre_launch -> holds before /exit.
					{ID: "revoked_cmd", Kind: "custom_command", Phase: "pre_launch", Command: "echo hi", Enabled: true, Blocking: true, Authorized: false, TrustStatus: "revoked_author", TrustReason: "author demoted"},
				},
			})
			return
		}
		_, _ = w.Write([]byte(`{"id":1,"pulls":[],"wanted":true}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "wpt_runner")

	o := p.execAutopilot(context.Background(), newRun(time.Minute), autopilotJob{CLIID: "old-123", Dir: repo, Key: "APP-2"})
	r, _ := o.Result.(autopilotResult)
	if r.Outcome != "held" || r.Reason != "pre_task_blocked" {
		t.Fatalf("expected held/pre_task_blocked, got %+v %+v", o, r)
	}
	if f.exited || len(f.typed) > 0 {
		t.Fatalf("expected existing session untouched before pre_launch block, got exited=%v typed=%v", f.exited, f.typed)
	}
}
