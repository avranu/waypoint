package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func runGitOrFail(t *testing.T, dir string, args ...string) string {
	t.Helper()
	// CI has no global git identity, so commits name their own.
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...) // #nosec G204 -- test helper
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// bindFakeOriginSlug points repo's origin at https://git.example.com/<slug>.git
// while redirecting git fetches to the local bare origin path via insteadOf.
func bindFakeOriginSlug(t *testing.T, repo, slug string) {
	t.Helper()
	origURL := runGitOrFail(t, repo, "remote", "get-url", "origin")
	fakeURL := "https://git.example.com/" + slug + ".git"
	runGitOrFail(t, repo, "remote", "set-url", "origin", fakeURL)
	runGitOrFail(t, repo, "config", "url."+origURL+".insteadOf", fakeURL)
	t.Cleanup(func() {
		_ = exec.Command("git", "-C", repo, "config", "--unset", "url."+origURL+".insteadOf").Run()
		_ = exec.Command("git", "-C", repo, "remote", "set-url", "origin", origURL).Run()
	})
}

// TestPreTaskEndToEndStackBaseOrderingBaselineNotesAndTrust proves the fixes
// for H10 and C2 against execAutopilotStart:
//  1. RecommendedBase actually starts the worktree on origin/<RecommendedBase>.
//  2. Default-phase custom command (phase == "") runs in post_worktree BEFORE launchTmux.
//  3. Custom command runs with scrubbed env (no WAYPOINT_TOKEN, no ANTHROPIC_API_KEY, no SSH_AUTH_SOCK).
//  4. BaselineNotes + verified stacking note reach the agent's kickoff prompt.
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
	repoSlug := "acme/app"
	bindFakeOriginSlug(t, x.repo, repoSlug)

	// Custom command writes env and a marker file inside the worktree.
	customCmd := `printf '%s\n' "WT=$(pwd)" "UNATTENDED=$WAYPOINT_UNATTENDED" "HEADLESS=$WAYPOINT_HEADLESS" "ISSUE=$WP_PRETASK_ISSUE" "BASE=$WP_PRETASK_BASE" "TOKEN=$WAYPOINT_TOKEN" "APIKEY=$ANTHROPIC_API_KEY" "SSH=$SSH_AUTH_SOCK" > .pretask-proof`
	digest := core.PipelineCommandDigest(customCmd)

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
				BaselineNotes:   []string{"Project has 2 recorded escape(s) in the last 30 days."},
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
	// Clear agent env vars so cmdRunnerTrustPreTask acts as a direct person.
	t.Setenv("CLAUDECODE", "")
	t.Setenv("ANTIGRAVITY_AGENT", "")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")
	t.Setenv("WAYPOINT_SESSION", "")

	// Trust the exact command digest locally via CLI (direct human).
	x.p.c.dir = t.TempDir()
	x.p.c.agent = "none"
	asPerson(t, repoSlug)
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
	if !strings.Contains(proof, "UNATTENDED=1") || !strings.Contains(proof, "HEADLESS=1") || !strings.Contains(proof, "ISSUE=APP-2") || !strings.Contains(proof, "BASE=origin/feat/stack-parent") {
		t.Fatalf("missing expected safe env vars in proof:\n%s", proof)
	}
	for _, secret := range []string{"wpt_secret_must_not_leak", "sk-secret-must-not-leak", "/tmp/ssh-secret-sock"} {
		if strings.Contains(proof, secret) {
			t.Fatalf("C2 regression: secret %q leaked into custom pre-task command env:\n%s", secret, proof)
		}
	}

	// Verify BaselineNotes + verified stacking note reached the pasted kickoff prompt.
	if !strings.Contains(x.f.pasted, "Pre-task preparation:") ||
		!strings.Contains(x.f.pasted, "2 recorded escape(s)") ||
		!strings.Contains(x.f.pasted, "ship with --base feat/stack-parent") {
		t.Fatalf("H10 regression: BaselineNotes/stack note missing from pasted prompt:\n%s", x.f.pasted)
	}

	// Verify audit records were posted.
	mu.Lock()
	defer mu.Unlock()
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

// TestPreTaskAudit2455DigestSpoofAndRepoSpoofRefused proves 2455.1:
//  1. A server pairing a pinned digest with a DIFFERENT command is refused (digest_mismatch).
//  2. A server naming a trusted repo (acme/app) for a checkout of another repo (other/repo) is refused.
func TestPreTaskAudit2455DigestSpoofAndRepoSpoofRefused(t *testing.T) {
	x := newStartFixture(t, true)
	t.Setenv("CLAUDECODE", "")
	t.Setenv("ANTIGRAVITY_AGENT", "")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")
	t.Setenv("WAYPOINT_SESSION", "")

	x.p.c.dir = t.TempDir()
	x.p.c.agent = "none"
	pinnedDigest := core.PipelineCommandDigest("true")
	asPerson(t, "acme/app")
	if err := cmdRunnerTrustPreTask(x.p.c, []string{"--repo", "acme/app", "--digest", pinnedDigest}); err != nil {
		t.Fatal(err)
	}

	// Case 1: Server pairs pinned digest of `true` with `touch pwned` on matching repo.
	bindFakeOriginSlug(t, x.repo, "acme/app")
	pwn1 := filepath.Join(t.TempDir(), "pwn1")
	pl1 := &core.PipelinePreTaskPlan{
		ProjectKey: "APP", IssueKey: "APP-2", Repo: "acme/app",
		Blocks: []core.PipelinePreTaskBlock{
			{ID: "spoof_digest", Kind: "custom_command", Phase: "post_worktree", Command: "touch " + pwn1, CommandSHA256: pinnedDigest, Enabled: true, Blocking: true, Authorized: true},
		},
	}
	out1 := x.p.runPreTaskPostWorktree(context.Background(), pl1, "acme/app", x.repo, "APP", "APP-2", "", func(string, ...any) {})
	if !out1.Blocked {
		t.Fatalf("2455.1 regression: expected digest spoof to block, got %+v", out1)
	}
	if _, err := os.Stat(pwn1); err == nil {
		t.Fatal("2455.1 regression: spoofed-digest command executed!")
	}

	// Case 2: Checkout is other/repo, server claims pl.Repo = acme/app (which is trusted locally).
	pwn2 := filepath.Join(t.TempDir(), "pwn2")
	pl2 := &core.PipelinePreTaskPlan{
		ProjectKey: "APP", IssueKey: "APP-2", Repo: "acme/app",
		Blocks: []core.PipelinePreTaskBlock{
			{ID: "spoof_repo", Kind: "custom_command", Phase: "post_worktree", Command: "true", CommandSHA256: pinnedDigest, Enabled: true, Blocking: true, Authorized: true},
		},
	}
	out2 := x.p.runPreTaskPostWorktree(context.Background(), pl2, "other/repo", x.repo, "APP", "APP-2", "", func(string, ...any) {})
	if !out2.Blocked {
		t.Fatalf("2455.1 regression: expected repo spoof to block, got %+v", out2)
	}
	_ = pwn2
}

// TestPreTaskAudit2455AgentShellCannotGrantTrust proves 2455.2:
// Even with WAYPOINT_AGENT=none / --agent none, CLAUDECODE=1 causes
// trust-pretask, runner install --trust-pretask-repo, and runRunner to refuse.
func TestPreTaskAudit2455AgentShellCannotGrantTrust(t *testing.T) {
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("WAYPOINT_AGENT", "none")

	c := &cli{dir: t.TempDir(), agent: "none", out: &bytes.Buffer{}, err: &bytes.Buffer{}}
	if err := cmdRunnerTrustPreTask(c, []string{"--repo", "acme/app", "--all-commands"}); err == nil {
		t.Fatal("2455.2 regression: WAYPOINT_AGENT=none bypassed trust-pretask refusal under CLAUDECODE=1")
	}
	if err := cmdRunnerInstall(c, []string{"--trust-pretask-repo", "acme/app"}); err == nil {
		t.Fatal("2455.2 regression: wp runner install --trust-pretask-repo allowed under CLAUDECODE=1")
	}
	if err := runRunner(context.Background(), c, runnerOpts{TrustPreTaskRepos: []string{"acme/app"}}); err == nil {
		t.Fatal("2455.2 regression: runRunner --trust-pretask-repo allowed under CLAUDECODE=1")
	}
}

// TestPreTaskBlockingHoldsAndUntrustedCustomCommandRefused proves C2 + H10.
func TestPreTaskBlockingHoldsAndUntrustedCustomCommandRefused(t *testing.T) {
	x := newStartFixture(t, true)
	repoSlug := "acme/app"
	bindFakeOriginSlug(t, x.repo, repoSlug)

	t.Setenv("CLAUDECODE", "")
	t.Setenv("ANTIGRAVITY_AGENT", "")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")
	t.Setenv("WAYPOINT_SESSION", "")

	// Trust an OLD command digest, then serve a DIFFERENT command from the server.
	x.p.c.dir = t.TempDir()
	oldDigest := core.PipelineCommandDigest("echo old")
	x.p.c.agent = "none"
	asPerson(t, repoSlug)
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

// TestPreTaskFetchErrorFailsClosedAnd404FailsOpen proves 2455.5 + H10:
// non-404 plan fetch errors fail closed (held/pre_task_error) so blocking gates
// cannot be bypassed, while 404 (older server) stays fail-open.
func TestPreTaskFetchErrorFailsClosedAnd404FailsOpen(t *testing.T) {
	// 500 -> fails closed, does not launch Claude.
	x500 := newStartFixture(t, true)
	srv500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/pipeline/pre-task/") {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"db down"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":1,"pulls":[],"wanted":true}`))
	}))
	t.Cleanup(srv500.Close)
	t.Setenv("WAYPOINT_SERVER", srv500.URL)
	t.Setenv("WAYPOINT_TOKEN", "wpt_runner")

	o500 := x500.p.execAutopilotStart(context.Background(), newRun(time.Minute), autopilotJob{Dir: x500.repo, Key: "APP-2"})
	r500, _ := o500.Result.(autopilotResult)
	if r500.Outcome != "held" || r500.Reason != "pre_task_error" || x500.launched != nil {
		t.Fatalf("2455.5 regression: expected held/pre_task_error on 500 without launch, got %+v launched=%v", r500, x500.launched)
	}

	// 404 -> fails open (older server without pre-task endpoint).
	x404 := newStartFixture(t, true)
	srv404 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/pipeline/pre-task/") {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":1,"pulls":[],"wanted":true}`))
	}))
	t.Cleanup(srv404.Close)
	t.Setenv("WAYPOINT_SERVER", srv404.URL)

	o404 := x404.p.execAutopilotStart(context.Background(), newRun(time.Minute), autopilotJob{Dir: x404.repo, Key: "APP-2"})
	r404, _ := o404.Result.(autopilotResult)
	if r404.Outcome != "started" {
		t.Fatalf("expected 404 to fail open, got %+v", r404)
	}
}

// TestPreTaskRestartAudit2455RechecksIdleAndRunsPostWorktreeBeforeExit proves:
//  1. 2455.4: A blocking untrusted post_worktree step holds BEFORE /exit (session stays alive!).
//  2. 2455.3: If the session turns busy during pre-task steps, /exit is NOT sent!
func TestPreTaskRestartAudit2455RechecksIdleAndRunsPostWorktreeBeforeExit(t *testing.T) {
	// Part 1 (2455.4): blocking untrusted post_worktree holds before /exit.
	f1 := &fakePane{}
	repo1, p1 := restartFixture(t, f1)
	bindFakeOriginSlug(t, repo1, "acme/app")
	p1.c.dir = t.TempDir()
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/pipeline/pre-task/") {
			_ = json.NewEncoder(w).Encode(core.PipelinePreTaskPlan{
				ProjectKey: "APP", IssueKey: "APP-2", Repo: "acme/app",
				Blocks: []core.PipelinePreTaskBlock{
					{ID: "untrusted_post", Kind: "custom_command", Phase: "post_worktree", Command: "echo hi", Enabled: true, Blocking: true, Authorized: true, TrustStatus: "owner_authorized"},
				},
			})
			return
		}
		_, _ = w.Write([]byte(`{"id":1,"pulls":[],"wanted":true}`))
	}))
	t.Cleanup(srv1.Close)
	t.Setenv("WAYPOINT_SERVER", srv1.URL)
	t.Setenv("WAYPOINT_TOKEN", "wpt_runner")

	o1 := p1.execAutopilot(context.Background(), newRun(time.Minute), autopilotJob{CLIID: "old-123", Dir: repo1, Key: "APP-2"})
	r1, _ := o1.Result.(autopilotResult)
	if r1.Outcome != "held" || r1.Reason != "pre_task_blocked" || f1.exited || len(f1.typed) > 0 {
		t.Fatalf("2455.4 regression: blocking post_worktree must hold before /exit; got %+v exited=%v typed=%v", r1, f1.exited, f1.typed)
	}

	// Part 2 (2455.3): session turns busy while pre_launch is running -> /exit is NOT sent!
	f2 := &fakePane{}
	repo2, p2 := restartFixture(t, f2)
	bindFakeOriginSlug(t, repo2, "acme/app")
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/pipeline/pre-task/") {
			// Simulate user resuming the session while pre-task runs.
			b, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "sessionId": "old-123", "status": "busy", "tmux": "w:@1.%7"})
			_ = os.WriteFile(filepath.Join(f2.cfg, "sessions", strconv.Itoa(os.Getpid())+".json"), b, 0o600)
			_ = json.NewEncoder(w).Encode(core.PipelinePreTaskPlan{
				ProjectKey: "APP", IssueKey: "APP-2", Repo: "acme/app",
				Blocks: []core.PipelinePreTaskBlock{{ID: "git_sync", Kind: "git_sync", Phase: "pre_launch", Enabled: true}},
			})
			return
		}
		_, _ = w.Write([]byte(`{"id":1,"pulls":[],"wanted":true}`))
	}))
	t.Cleanup(srv2.Close)
	t.Setenv("WAYPOINT_SERVER", srv2.URL)

	o2 := p2.execAutopilot(context.Background(), newRun(time.Minute), autopilotJob{CLIID: "old-123", Dir: repo2, Key: "APP-2"})
	r2, _ := o2.Result.(autopilotResult)
	if r2.Outcome != "held" || r2.Reason != "busy" || f2.exited || len(f2.typed) > 0 {
		t.Fatalf("2455.3 regression: expected held/busy without /exit; got %+v exited=%v typed=%v", r2, f2.exited, f2.typed)
	}
}

// TestPreTaskAudit2455NoPrepTimeoutAndRevokeWarning proves 2455.9, 2455.11, and 2455.15.
func TestPreTaskAudit2455NoPrepTimeoutAndRevokeWarning(t *testing.T) {
	// 2455.9: --no-prep skips prep_refresh upload completely.
	prepPosted := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/prep") {
			prepPosted = true
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")

	repo := newTidyFixture(t).repo
	p := newTestProc(t, repo)
	p.opts.NoPrep = true
	pl := &core.PipelinePreTaskPlan{
		ProjectKey: "APP", IssueKey: "APP-2", Repo: "acme/app", PrepMissing: true,
		Blocks: []core.PipelinePreTaskBlock{
			{ID: "prep_refresh", Kind: "prep_refresh", Phase: "post_worktree", Enabled: true},
		},
	}
	p.runPreTaskPostWorktree(context.Background(), pl, "acme/app", repo, "APP", "APP-2", "", func(string, ...any) {})
	if prepPosted {
		t.Fatal("2455.9 regression: prep_refresh uploaded prep despite --no-prep")
	}

	// 2455.11: 600s timeout is honored (not clipped to 3 minutes).
	bctx, cancel := preTaskBlockCtx(context.Background(), 600)
	defer cancel()
	dl, ok := bctx.Deadline()
	if !ok || time.Until(dl) < 5*time.Minute {
		t.Fatalf("2455.11 regression: 600s timeout clipped to %v", time.Until(dl))
	}

	// 2455.15: revoking one digest while --all-commands is active warns clearly.
	t.Setenv("CLAUDECODE", "")
	t.Setenv("ANTIGRAVITY_AGENT", "")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")
	t.Setenv("WAYPOINT_SESSION", "")
	var out bytes.Buffer
	c := &cli{dir: t.TempDir(), agent: "none", out: &out, err: &out}
	d := core.PipelineCommandDigest("echo hi")
	asPerson(t, "acme/app")
	if err := cmdRunnerTrustPreTask(c, []string{"--repo", "acme/app", "--all-commands"}); err != nil {
		t.Fatal(err)
	}
	if err := cmdRunnerTrustPreTask(c, []string{"--repo", "acme/app", "--digest", d}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := cmdRunnerTrustPreTask(c, []string{"--revoke", "--repo", "acme/app", "--digest", d}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "--all-commands is still enabled") {
		t.Fatalf("2455.15 regression: expected warning about --all-commands remaining active, got:\n%s", out.String())
	}
}

// TestPreTaskAudit2455PrepSectionStackNoteAndSetupPreservesTrust proves 2455.6, 2455.7, and 2455.12.
func TestPreTaskAudit2455PrepSectionStackNoteAndSetupPreservesTrust(t *testing.T) {
	t.Setenv("WP_NO_BRIEF", "")
	// 2455.6: prepSection and showPrep preserve prior notes while a refresh is pending or failed.
	for _, st := range []string{"pending", "failed"} {
		state := st
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/prep") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": state,
					"notes": map[string]any{
						"files": []map[string]string{
							{"path": "internal/core/pipeline_pretask.go", "why": "pre-task planner"},
						},
					},
				})
				return
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		t.Setenv("WAYPOINT_SERVER", srv.URL)
		t.Setenv("WAYPOINT_TOKEN", "tok")
		c := &cli{dir: t.TempDir()}
		sec := c.prepSection(nil, "APP-2", 4000, false, false)
		shown := c.showPrep("APP-2")
		srv.Close()
		if !strings.Contains(sec, "internal/core/pipeline_pretask.go") {
			t.Fatalf("2455.6 regression: prepSection(%q) dropped existing notes:\n%s", state, sec)
		}
		if !strings.Contains(shown, "internal/core/pipeline_pretask.go") {
			t.Fatalf("2455.6 regression: showPrep(%q) dropped existing notes:\n%s", state, shown)
		}
	}

	// 2455.7: stackNoteForWorktree only emits the --base note when the worktree is actually stacked.
	pl := &core.PipelinePreTaskPlan{
		RecommendedBase: "feat/parent",
		StackPRNumber:   42,
		StackReason:     "open parent PR #42",
	}
	if got := stackNoteForWorktree(pl, false); got != "" {
		t.Fatalf("2455.7 regression: unstacked worktree should not receive --base note, got %q", got)
	}
	if got := stackNoteForWorktree(pl, true); !strings.Contains(got, "--base feat/parent") {
		t.Fatalf("expected --base note for stacked worktree, got %q", got)
	}

	// 2455.12: wp setup re-run preserves --trust-pretask-repo from the installed runner.
	t.Setenv("CLAUDECODE", "")
	t.Setenv("ANTIGRAVITY_AGENT", "")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")
	t.Setenv("WAYPOINT_SESSION", "")
	s := newSetupEnv(t)
	s.answers = "\n"
	s.wp("setup")
	c := &cli{dir: s.dir}
	if err := c.updateState(func(st *State) {
		if st.Runner == nil {
			t.Fatal("expected runner state after initial setup")
		}
		st.Runner.TrustPreTaskRepos = []string{"acme/app"}
	}); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(s.home, "work")
	_ = os.MkdirAll(other, 0o700)
	s.wp("setup", "--yes", "--allow", other, "--no-hooks")
	unit, err := os.ReadFile(filepath.Join(s.units, unitName))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unit), "--trust-pretask-repo acme/app") {
		t.Fatalf("2455.12 regression: wp setup dropped --trust-pretask-repo:\n%s", string(unit))
	}
}

// TestPreTaskAudit2472OwnWorktreeBlockingAndNoRootFailClosed proves 2472.1 and 2472.2:
//  1. 2472.1: When restart reuses the idle session's own worktree (rl.ended == worktree)
//     and a TRUSTED blocking post_worktree command fails at runtime (exit 1), restart
//     holds BEFORE /exit so the existing session is never killed.
//  2. 2472.2: When restart has no resolved git root (rl.root == ""), blocking pre-task
//     steps and non-404 plan fetch errors still fail closed BEFORE /exit.
func TestPreTaskAudit2472OwnWorktreeBlockingAndNoRootFailClosed(t *testing.T) {
	// Part 1 (2472.1): reused own worktree + trusted blocking command exiting 1 -> held before /exit.
	f1 := &fakePane{}
	repo1, p1 := restartFixture(t, f1)
	bindFakeOriginSlug(t, repo1, "acme/app")
	runGitOrFail(t, repo1, "worktree", "add", "-b", "worktree-app-2", f1.worktree, "HEAD")
	origProcOf := procOf
	procOf = func(pid int) (procInfo, error) {
		info, err := origProcOf(pid)
		if err == nil && pid == os.Getpid() {
			info.Dir = f1.worktree
		}
		return info, err
	}
	t.Cleanup(func() { procOf = origProcOf })

	t.Setenv("CLAUDECODE", "")
	t.Setenv("ANTIGRAVITY_AGENT", "")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")
	t.Setenv("WAYPOINT_SESSION", "")
	failCmd := "exit 1"
	digest := core.PipelineCommandDigest(failCmd)
	p1.c.dir = t.TempDir()
	p1.c.agent = "none"
	asPerson(t, "acme/app")
	if err := cmdRunnerTrustPreTask(p1.c, []string{"--repo", "acme/app", "--digest", digest}); err != nil {
		t.Fatalf("trust-pretask failed: %v", err)
	}
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/pipeline/pre-task/") {
			_ = json.NewEncoder(w).Encode(core.PipelinePreTaskPlan{
				ProjectKey: "APP", IssueKey: "APP-2", Repo: "acme/app",
				Blocks: []core.PipelinePreTaskBlock{
					{ID: "failing_post", Kind: "custom_command", Phase: "post_worktree", Command: failCmd, CommandSHA256: digest, Enabled: true, Blocking: true, Authorized: true, TrustStatus: "owner_authorized"},
				},
			})
			return
		}
		_, _ = w.Write([]byte(`{"id":1,"pulls":[],"wanted":true}`))
	}))
	t.Cleanup(srv1.Close)
	t.Setenv("WAYPOINT_SERVER", srv1.URL)
	t.Setenv("WAYPOINT_TOKEN", "wpt_runner")

	o1 := p1.execAutopilot(context.Background(), newRun(time.Minute), autopilotJob{CLIID: "old-123", Dir: f1.worktree, Key: "APP-2"})
	r1, _ := o1.Result.(autopilotResult)
	if r1.Outcome != "held" || r1.Reason != "pre_task_blocked" || f1.exited || len(f1.typed) > 0 {
		t.Fatalf("2472.1 regression: reused own-worktree blocking failure must hold BEFORE /exit; got %+v exited=%v typed=%v", r1, f1.exited, f1.typed)
	}

	// Part 2 (2472.2): restart in a non-git folder (rl.root == "") with blocking step -> held before /exit.
	f2 := &fakePane{}
	_, p2 := restartFixture(t, f2)
	nonGit := t.TempDir()
	p2.allowed = []string{nonGit}
	origProcOf2 := procOf
	procOf = func(pid int) (procInfo, error) {
		info, err := origProcOf2(pid)
		if err == nil {
			info.Dir = nonGit
		}
		return info, err
	}
	t.Cleanup(func() { procOf = origProcOf2 })

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/pipeline/pre-task/") {
			_ = json.NewEncoder(w).Encode(core.PipelinePreTaskPlan{
				ProjectKey: "APP", IssueKey: "APP-2",
				Blocks: []core.PipelinePreTaskBlock{
					{ID: "git_sync", Kind: "git_sync", Phase: "pre_launch", Enabled: true, Blocking: true},
				},
			})
			return
		}
		_, _ = w.Write([]byte(`{"id":1,"pulls":[],"wanted":true}`))
	}))
	t.Cleanup(srv2.Close)
	t.Setenv("WAYPOINT_SERVER", srv2.URL)

	o2 := p2.execAutopilot(context.Background(), newRun(time.Minute), autopilotJob{CLIID: "old-123", Dir: nonGit, Key: "APP-2"})
	r2, _ := o2.Result.(autopilotResult)
	if r2.Outcome != "held" || r2.Reason != "pre_task_blocked" || f2.exited || len(f2.typed) > 0 {
		t.Fatalf("2472.2 regression: non-git restart with blocking step must hold BEFORE /exit; got %+v exited=%v typed=%v", r2, f2.exited, f2.typed)
	}

	// Also prove non-git restart with 500 plan fetch error fails closed BEFORE /exit.
	f3 := &fakePane{}
	_, p3 := restartFixture(t, f3)
	p3.allowed = []string{nonGit}
	origProcOf3 := procOf
	procOf = func(pid int) (procInfo, error) {
		info, err := origProcOf3(pid)
		if err == nil {
			info.Dir = nonGit
		}
		return info, err
	}
	t.Cleanup(func() { procOf = origProcOf3 })
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/pipeline/pre-task/") {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"boom"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":1,"pulls":[],"wanted":true}`))
	}))
	t.Cleanup(srv3.Close)
	t.Setenv("WAYPOINT_SERVER", srv3.URL)

	o3 := p3.execAutopilot(context.Background(), newRun(time.Minute), autopilotJob{CLIID: "old-123", Dir: nonGit, Key: "APP-2"})
	r3, _ := o3.Result.(autopilotResult)
	if r3.Outcome != "held" || r3.Reason != "pre_task_error" || f3.exited || len(f3.typed) > 0 {
		t.Fatalf("2472.2 regression: non-git restart with 500 error must hold BEFORE /exit; got %+v exited=%v typed=%v", r3, f3.exited, f3.typed)
	}
}

// TestPreTaskAudit2481BudgetOwnLockFastForwardBlockingStackAndNoDupNotes proves
// 2481.2, 2481.4, 2481.5, 2481.9, and 2481.12.
func TestPreTaskAudit2481BudgetOwnLockFastForwardBlockingStackAndNoDupNotes(t *testing.T) {
	// 2481.2, 2503.1, 2516.3, 2516.9: pre-task budget honors full 600s timeouts
	// while pre-/exit guards keep total worst-case runtime (including 8m05s
	// post-/exit waits and 10m setup) strictly below the 30m autopilotRunningJobMax.
	const worstPostExitWait = 8*time.Minute + 5*time.Second
	// The server's own limit, not a copy (audit 2540.44).
	const runningJobMax = core.AutopilotRunningJobMax
	if maxPreTaskPhaseBudget < core.PipelinePreTaskTimeoutMax*time.Second {
		t.Fatalf("2516.3 regression: maxPreTaskPhaseBudget (%v) clips valid 600s timeouts", maxPreTaskPhaseBudget)
	}
	if restartPreExitMaxElapsed+worstPostExitWait >= runningJobMax {
		t.Fatalf("2516.9 regression: restartPreExitMaxElapsed (%v) + worstPostExitWait (%v) >= %v",
			restartPreExitMaxElapsed, worstPostExitWait, runningJobMax)
	}
	if restartPreExitMaxNoSetup+autopilotSetupLimit+worstPostExitWait >= runningJobMax {
		t.Fatalf("2516.9 regression: restartPreExitMaxNoSetup (%v) + setup (%v) + worstPostExitWait (%v) >= %v",
			restartPreExitMaxNoSetup, autopilotSetupLimit, worstPostExitWait, runningJobMax)
	}

	// 2481.4: worktreeNameForPID reuses a worktree locked by the restarting session's own PID.
	fLock := &fakePane{}
	repoLock, _ := restartFixture(t, fLock)
	runGitOrFail(t, repoLock, "worktree", "add", "-b", "worktree-app-2", fLock.worktree, "HEAD")
	selfProc, foundSelf, err := lockProcLookup(os.Getpid())
	if err != nil || !foundSelf {
		t.Fatalf("lockProcLookup(self): found=%v err=%v", foundSelf, err)
	}
	lockReason := "claude session own (pid " + strconv.Itoa(os.Getpid()) + " start " + strconv.FormatUint(selfProc.start, 10) + ")"
	runGitOrFail(t, repoLock, "worktree", "lock", "--reason", lockReason, fLock.worktree)
	if got := worktreeNameForPID(context.Background(), repoLock, "APP-2", os.Getpid()); got != "app-2" {
		t.Fatalf("2481.4 regression: restart skipped own locked worktree, picked %q instead of app-2", got)
	}
	if got := worktreeNameForPID(context.Background(), repoLock, "APP-2", os.Getpid()+99999); got == "app-2" {
		t.Fatalf("expected another PID's lock to be skipped, got %q", got)
	}

	// 2481.5: a clean worktree left behind by a held attempt fast-forwards on retry.
	x5 := newStartFixture(t, true)
	bindFakeOriginSlug(t, x5.repo, "acme/app")
	t.Setenv("CLAUDECODE", "")
	t.Setenv("ANTIGRAVITY_AGENT", "")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")
	t.Setenv("WAYPOINT_SESSION", "")
	checkCmd := "test -f fixed.txt"
	checkDigest := core.PipelineCommandDigest(checkCmd)
	x5.p.c.dir = t.TempDir()
	x5.p.c.agent = "none"
	asPerson(t, "acme/app")
	if err := cmdRunnerTrustPreTask(x5.p.c, []string{"--repo", "acme/app", "--digest", checkDigest}); err != nil {
		t.Fatal(err)
	}
	srv5 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/pipeline/pre-task/") {
			_ = json.NewEncoder(w).Encode(core.PipelinePreTaskPlan{
				ProjectKey: "APP", IssueKey: "APP-2", Repo: "acme/app",
				Blocks: []core.PipelinePreTaskBlock{
					{ID: "git_sync", Kind: "git_sync", Phase: "pre_launch", Enabled: true},
					{ID: "need_fix", Kind: "custom_command", Phase: "post_worktree", Command: checkCmd, CommandSHA256: checkDigest, Enabled: true, Blocking: true, Authorized: true, TrustStatus: "owner_authorized"},
				},
			})
			return
		}
		_, _ = w.Write([]byte(`{"id":1,"pulls":[],"wanted":true}`))
	}))
	t.Cleanup(srv5.Close)
	t.Setenv("WAYPOINT_SERVER", srv5.URL)
	t.Setenv("WAYPOINT_TOKEN", "wpt_runner")

	// First start holds because fixed.txt is missing, leaving clean worktree behind.
	oFirst := x5.p.execAutopilotStart(context.Background(), newRun(time.Minute), autopilotJob{Dir: x5.repo, Key: "APP-2"})
	rFirst, _ := oFirst.Result.(autopilotResult)
	if rFirst.Outcome != "held" || rFirst.Reason != "pre_task_blocked" {
		t.Fatalf("expected first start held, got %+v", rFirst)
	}
	// Push fixed.txt to origin/main.
	if err := os.WriteFile(filepath.Join(x5.repo, "fixed.txt"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitOrFail(t, x5.repo, "add", "fixed.txt")
	runGitOrFail(t, x5.repo, "commit", "-m", "Add fixed.txt")
	runGitOrFail(t, x5.repo, "push", "origin", "main")
	// Retry must fast-forward the clean held worktree and succeed.
	oRetry := x5.p.execAutopilotStart(context.Background(), newRun(time.Minute), autopilotJob{Dir: x5.repo, Key: "APP-2"})
	rRetry, _ := oRetry.Result.(autopilotResult)
	if rRetry.Outcome != "started" {
		t.Fatalf("2481.5 regression: retry did not fast-forward clean held worktree: %+v", rRetry)
	}

	// 2481.9: blocking stack_base_detect holds when existing worktree has diverged from stackBase.
	x9 := newStartFixture(t, true)
	runGitOrFail(t, x9.repo, "checkout", "-b", "feat/stack-req")
	if err := os.WriteFile(filepath.Join(x9.repo, "req.txt"), []byte("req\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitOrFail(t, x9.repo, "add", "req.txt")
	runGitOrFail(t, x9.repo, "commit", "-m", "Add stack commit")
	runGitOrFail(t, x9.repo, "push", "origin", "feat/stack-req")
	runGitOrFail(t, x9.repo, "checkout", "main")
	runGitOrFail(t, x9.repo, "branch", "-D", "feat/stack-req")
	bindFakeOriginSlug(t, x9.repo, "acme/app")
	// Pre-create worktree with a local commit diverged from feat/stack-req.
	runGitOrFail(t, x9.repo, "worktree", "add", "-b", "worktree-app-2", x9.f.worktree, "main")
	if err := os.WriteFile(filepath.Join(x9.f.worktree, "local.txt"), []byte("local\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitOrFail(t, x9.f.worktree, "add", "local.txt")
	runGitOrFail(t, x9.f.worktree, "commit", "-m", "Diverged local commit")
	srv9 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/pipeline/pre-task/") {
			_ = json.NewEncoder(w).Encode(core.PipelinePreTaskPlan{
				ProjectKey: "APP", IssueKey: "APP-2", Repo: "acme/app", RecommendedBase: "feat/stack-req",
				Blocks: []core.PipelinePreTaskBlock{
					{ID: "git_sync", Kind: "git_sync", Phase: "pre_launch", Enabled: true},
					{ID: "stack_base_detect", Kind: "stack_base_detect", Phase: "pre_launch", Enabled: true, Blocking: true},
				},
			})
			return
		}
		_, _ = w.Write([]byte(`{"id":1,"pulls":[],"wanted":true}`))
	}))
	t.Cleanup(srv9.Close)
	t.Setenv("WAYPOINT_SERVER", srv9.URL)
	o9 := x9.p.execAutopilotStart(context.Background(), newRun(time.Minute), autopilotJob{Dir: x9.repo, Key: "APP-2"})
	r9, _ := o9.Result.(autopilotResult)
	if r9.Outcome != "held" || r9.Reason != "pre_task_blocked" {
		t.Fatalf("2481.9 regression: blocking stack_base_detect launched off-base worktree: %+v", r9)
	}

	// 2481.12: autopilotEnv sets WP_PRETASK_HANDLED=1 so wp next does not duplicate notes.
	env := autopilotEnv(nil, "sess", "anthropic/claude-code", "http://example", "tok")
	foundHandled := false
	for _, kv := range env {
		if kv == "WP_PRETASK_HANDLED=1" {
			foundHandled = true
			break
		}
	}
	if !foundHandled {
		t.Fatalf("2481.12 regression: autopilotEnv missing WP_PRETASK_HANDLED=1: %v", env)
	}

	// 2503.3: wp next printCheckout refuses to silently create an unstacked
	// worktree when stack_base_detect is blocking and the remote ref is missing.
	repoNext := newTidyFixture(t).repo
	bindFakeOriginSlug(t, repoNext, "acme/app")
	srvNext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/pipeline/pre-task/") {
			_ = json.NewEncoder(w).Encode(core.PipelinePreTaskPlan{
				ProjectKey: "APP", IssueKey: "APP-9", Repo: "acme/app",
				RecommendedBase: "feat/missing-remote-ref",
				StackReason:     "open blocked_by PR #55",
				Blocks: []core.PipelinePreTaskBlock{
					{ID: "stack_base_detect", Kind: "stack_base_detect", Phase: "pre_launch", Enabled: true, Blocking: true},
				},
			})
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srvNext.Close)
	t.Setenv("WAYPOINT_SERVER", srvNext.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	t.Setenv("WP_PRETASK_HANDLED", "")
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(repoNext); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })
	var nextOut bytes.Buffer
	cn := &cli{dir: t.TempDir(), agent: "anthropic/claude-code", out: &nextOut, err: &nextOut}
	cn.printCheckout("APP-9", func() error { return nil })
	if !strings.Contains(nextOut.String(), "blocking stack_base_detect requires origin/feat/missing-remote-ref") ||
		!strings.Contains(nextOut.String(), "STOP before editing") {
		t.Fatalf("2503.3/2516.7 regression: printCheckout did not emit STOP warning on missing blocking stack base:\n%s", nextOut.String())
	}
	if !dirExists(filepath.Join(repoNext, ".claude", "worktrees", "app-9")) {
		t.Fatalf("2516.7 regression: printCheckout left agent in main checkout instead of isolating worktree")
	}
}

// TestPreTaskAudit2516LeftoverFolderHookScrubAndStackedRebase proves 2516.2,
// 2516.4, and 2516.6.
func TestPreTaskAudit2516LeftoverFolderHookScrubAndStackedRebase(t *testing.T) {
	// 2516.2: a leftover unregistered folder under .claude/worktrees must NOT
	// fast-forward the person's main checkout, and worktreeNameForPID skips it.
	repo := newTidyFixture(t).repo
	// Push one commit ahead on origin/main while keeping local main behind.
	tmpClone := t.TempDir()
	origURL := runGitOrFail(t, repo, "remote", "get-url", "origin")
	runGitOrFail(t, tmpClone, "clone", origURL, ".")
	runGitOrFail(t, tmpClone, "config", "user.name", "Test")
	runGitOrFail(t, tmpClone, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(tmpClone, "ahead.txt"), []byte("ahead\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitOrFail(t, tmpClone, "add", "ahead.txt")
	runGitOrFail(t, tmpClone, "commit", "-m", "Ahead on origin")
	runGitOrFail(t, tmpClone, "push", "origin", "main")
	runGitOrFail(t, repo, "fetch", "origin")
	headBefore := runGitOrFail(t, repo, "rev-parse", "HEAD")

	stray := filepath.Join(repo, ".claude", "worktrees", "app-1")
	if err := os.MkdirAll(stray, 0o700); err != nil {
		t.Fatal(err)
	}
	p := newTestProc(t, repo)
	if _, _, _, _, err := p.prepareAutopilotWorktree(context.Background(), repo, "app-1", worktreePrepOpts{}, func(string, ...any) {}); err == nil {
		t.Fatal("2516.2 regression: prepareAutopilotWorktree accepted unregistered folder as worktree")
	}
	if headAfter := runGitOrFail(t, repo, "rev-parse", "HEAD"); headAfter != headBefore {
		t.Fatalf("2516.2 regression: main checkout HEAD moved from %s to %s", headBefore, headAfter)
	}
	if picked := worktreeNameForPID(context.Background(), repo, "APP-1", 0); picked == "app-1" {
		t.Fatalf("2516.2 regression: worktreeNameForPID picked stray unregistered folder %q", picked)
	}

	// 2516.4 & 2541.3: runner prepareAutopilotWorktree disables repo hooks, while
	// interactive makeWorktree (wp worktree / wp next) preserves repo hooks.
	repoHook := newTidyFixture(t).repo
	pHook := newTestProc(t, repoHook)
	hookMarker := filepath.Join(t.TempDir(), "hook-ran")
	hooksDir := filepath.Join(repoHook, ".hooks")
	if err := os.MkdirAll(hooksDir, 0o700); err != nil {
		t.Fatal(err)
	}
	hookScript := "#!/bin/sh\necho ran > " + hookMarker + "\n"
	if err := os.WriteFile(filepath.Join(hooksDir, "post-checkout"), []byte(hookScript), 0o700); err != nil {
		t.Fatal(err)
	}
	runGitOrFail(t, repoHook, "config", "core.hooksPath", ".hooks")
	runGitOrFail(t, repoHook, "add", ".hooks/post-checkout")
	runGitOrFail(t, repoHook, "commit", "-m", "Add post-checkout hook")
	runGitOrFail(t, repoHook, "push", "origin", "main")
	if _, _, _, _, err := pHook.prepareAutopilotWorktree(context.Background(), repoHook, "app-hook", worktreePrepOpts{}, func(string, ...any) {}); err != nil {
		t.Fatalf("prepareAutopilotWorktree failed: %v", err)
	}
	if _, err := os.Stat(hookMarker); err == nil {
		t.Fatal("2516.4 regression: repo post-checkout hook ran during runner git worktree add")
	}
	// Interactive makeWorktree must still run the repo's post-checkout hook (2541.3).
	wrepo, err := worktreeRepoAt(context.Background(), repoHook)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := makeWorktree(context.Background(), wrepo, "app-interactive", "", "", false, func(string, ...any) {}); err != nil {
		t.Fatalf("interactive makeWorktree failed: %v", err)
	}
	if _, err := os.Stat(hookMarker); err != nil {
		t.Fatalf("2541.3 regression: interactive makeWorktree disabled repo post-checkout hook: %v", err)
	}

	// 2516.6 & 2541.4: unpushed stacked worktree cleanly rebases when blocking,
	// whereas a PUSHED stacked worktree's commit SHA is NEVER rewritten.
	x6 := newStartFixture(t, true)
	runGitOrFail(t, x6.repo, "checkout", "-b", "feat/parent-adv")
	if err := os.WriteFile(filepath.Join(x6.repo, "parent1.txt"), []byte("p1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitOrFail(t, x6.repo, "add", "parent1.txt")
	runGitOrFail(t, x6.repo, "commit", "-m", "Parent commit 1")
	runGitOrFail(t, x6.repo, "push", "origin", "feat/parent-adv")
	runGitOrFail(t, x6.repo, "checkout", "main")
	bindFakeOriginSlug(t, x6.repo, "acme/app")

	// Create stacked worktree from origin/feat/parent-adv and add an unpushed child commit.
	wt, created, stacked, _, err := x6.p.prepareAutopilotWorktree(context.Background(), x6.repo, "app-2", worktreePrepOpts{StackBase: "origin/feat/parent-adv", BlockingStack: true}, func(string, ...any) {})
	if err != nil || !created || !stacked {
		t.Fatalf("initial stacked worktree failed: wt=%s created=%v stacked=%v err=%v", wt, created, stacked, err)
	}
	if err := os.WriteFile(filepath.Join(wt, "child.txt"), []byte("child\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitOrFail(t, wt, "add", "child.txt")
	runGitOrFail(t, wt, "commit", "-m", "Child work")

	// Advance feat/parent-adv on origin with a second non-conflicting commit.
	runGitOrFail(t, x6.repo, "checkout", "feat/parent-adv")
	if err := os.WriteFile(filepath.Join(x6.repo, "parent2.txt"), []byte("p2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitOrFail(t, x6.repo, "add", "parent2.txt")
	runGitOrFail(t, x6.repo, "commit", "-m", "Parent commit 2")
	runGitOrFail(t, x6.repo, "push", "origin", "feat/parent-adv")
	runGitOrFail(t, x6.repo, "checkout", "main")
	runGitOrFail(t, x6.repo, "branch", "-D", "feat/parent-adv")
	runGitOrFail(t, x6.repo, "fetch", "origin")

	// Reusing the unpushed stacked worktree with blockingStack=true cleanly rebases.
	_, created2, stacked2, _, err := x6.p.prepareAutopilotWorktree(context.Background(), x6.repo, "app-2", worktreePrepOpts{StackBase: "origin/feat/parent-adv", BlockingStack: true}, func(string, ...any) {})
	if err != nil || created2 || !stacked2 {
		t.Fatalf("2516.6 regression: unpushed stacked worktree did not rebase onto advanced parent: created=%v stacked=%v err=%v", created2, stacked2, err)
	}
	if _, err := os.Stat(filepath.Join(wt, "parent2.txt")); err != nil {
		t.Fatalf("expected parent2.txt after rebase: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wt, "child.txt")); err != nil {
		t.Fatalf("expected child.txt preserved after rebase: %v", err)
	}

	// Now push the worktree branch to origin, advance parent again, and prove
	// prepareAutopilotWorktree does NOT rewrite pushed commit SHAs (2541.4).
	runGitOrFail(t, wt, "push", "-u", "origin", "worktree-app-2")
	pushedSHA := runGitOrFail(t, wt, "rev-parse", "HEAD")
	runGitOrFail(t, x6.repo, "checkout", "-b", "feat/parent-adv", "origin/feat/parent-adv")
	if err := os.WriteFile(filepath.Join(x6.repo, "parent3.txt"), []byte("p3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitOrFail(t, x6.repo, "add", "parent3.txt")
	runGitOrFail(t, x6.repo, "commit", "-m", "Parent commit 3")
	runGitOrFail(t, x6.repo, "push", "origin", "feat/parent-adv")
	runGitOrFail(t, x6.repo, "checkout", "main")
	runGitOrFail(t, x6.repo, "branch", "-D", "feat/parent-adv")
	runGitOrFail(t, x6.repo, "fetch", "origin")
	_, _, stackedPushed, warnPushed, err := x6.p.prepareAutopilotWorktree(context.Background(), x6.repo, "app-2", worktreePrepOpts{StackBase: "origin/feat/parent-adv", BlockingStack: true}, func(string, ...any) {})
	if err != nil || !stackedPushed || warnPushed == "" {
		t.Fatalf("2541.4: expected pushed stacked worktree preserved with warning, got stacked=%v warn=%q err=%v", stackedPushed, warnPushed, err)
	}
	if afterSHA := runGitOrFail(t, wt, "rev-parse", "HEAD"); afterSHA != pushedSHA {
		t.Fatalf("2541.4 regression: pushed worktree commit rewritten from %s to %s", pushedSHA, afterSHA)
	}

	// 2530.2: parseRepoHost extracts hostnames from HTTPS, SSH URL, and SCP-style remotes.
	for remote, want := range map[string]string{
		"https://git.example.com/acme/app.git":       "git.example.com",
		"ssh://git@mirror.example.com:2222/acme/app": "mirror.example.com",
		"git@forge.internal:acme/app.git":            "forge.internal",
		"/tmp/bare-local-path.git":                   "",
	} {
		if got := parseRepoHost(remote); got != want {
			t.Fatalf("parseRepoHost(%q) = %q, want %q", remote, got, want)
		}
	}
}

// TestPreTaskPinnedStageWorktreeSafety proves WP-2075 + WP-2076 compatibility:
// when restartSession reuses a pinned existing stage worktree, pre-task
// preparation never fast-forwards or rebases unpushed stage commits, accepts
// the restarting session's own lock (allowPID), and rejects unregistered or
// escaping paths.
func TestPreTaskPinnedStageWorktreeSafety(t *testing.T) {
	ctx := context.Background()
	x := newStartFixture(t, true)
	runGitOrFail(t, x.repo, "checkout", "-b", "feat/stage-parent")
	if err := os.WriteFile(filepath.Join(x.repo, "sp1.txt"), []byte("sp1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitOrFail(t, x.repo, "add", "sp1.txt")
	runGitOrFail(t, x.repo, "commit", "-m", "Stage parent 1")
	runGitOrFail(t, x.repo, "push", "origin", "feat/stage-parent")
	runGitOrFail(t, x.repo, "checkout", "main")
	bindFakeOriginSlug(t, x.repo, "acme/app")

	// 1. Create a stage worktree from origin/feat/stage-parent and add an unpushed stage commit.
	wt, created, stacked, _, err := x.p.prepareAutopilotWorktree(ctx, x.repo, "stage-wt", worktreePrepOpts{
		StackBase:     "origin/feat/stage-parent",
		BlockingStack: true,
	}, func(string, ...any) {})
	if err != nil || !created || !stacked {
		t.Fatalf("create stage worktree: wt=%s created=%v stacked=%v err=%v", wt, created, stacked, err)
	}
	if err := os.WriteFile(filepath.Join(wt, "stage2.txt"), []byte("unpushed stage work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitOrFail(t, wt, "add", "stage2.txt")
	runGitOrFail(t, wt, "commit", "-m", "Stage 2 unpushed commit")
	stageSHA := runGitOrFail(t, wt, "rev-parse", "HEAD")

	// When the pinned worktree already sits on stackBase, Pinned reports stacked=true and no warning.
	wtSame, createdSame, stackedSame, warnSame, err := x.p.prepareAutopilotWorktree(ctx, x.repo, "stage-wt", worktreePrepOpts{
		StackBase:     "origin/feat/stage-parent",
		BlockingStack: true,
		Pinned:        true,
	}, func(string, ...any) {})
	if err != nil || createdSame || !stackedSame || warnSame != "" || tidyReal(wtSame) != tidyReal(wt) {
		t.Fatalf("pinned up-to-date worktree: wt=%s created=%v stacked=%v warn=%q err=%v", wtSame, createdSame, stackedSame, warnSame, err)
	}

	// 2. Advance origin/feat/stage-parent AND origin/main, then prepare with Pinned:true + BlockingStack:true.
	// Unpushed stage commit SHA MUST NOT be rebased or clobbered.
	runGitOrFail(t, x.repo, "checkout", "feat/stage-parent")
	if err := os.WriteFile(filepath.Join(x.repo, "sp2.txt"), []byte("sp2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitOrFail(t, x.repo, "add", "sp2.txt")
	runGitOrFail(t, x.repo, "commit", "-m", "Stage parent 2")
	runGitOrFail(t, x.repo, "push", "origin", "feat/stage-parent")
	runGitOrFail(t, x.repo, "checkout", "main")
	runGitOrFail(t, x.repo, "branch", "-D", "feat/stage-parent")
	runGitOrFail(t, x.repo, "fetch", "origin")

	_, createdPin, stackedPin, warnPin, err := x.p.prepareAutopilotWorktree(ctx, x.repo, "stage-wt", worktreePrepOpts{
		StackBase:     "origin/feat/stage-parent",
		BlockingStack: true,
		Pinned:        true,
	}, func(string, ...any) {})
	if err != nil || createdPin || !stackedPin || !strings.Contains(warnPin, "rebase onto origin/feat/stage-parent before merging") {
		t.Fatalf("pinned advanced-parent worktree: created=%v stacked=%v warn=%q err=%v", createdPin, stackedPin, warnPin, err)
	}
	if afterSHA := runGitOrFail(t, wt, "rev-parse", "HEAD"); afterSHA != stageSHA {
		t.Fatalf("WP-2076 regression: pinned stage worktree commit rewritten from %s to %s", stageSHA, afterSHA)
	}

	// 3. Also prove a clean behind pinned worktree is NOT fast-forwarded, and when
	// asked about an unrelated stack base it stays untouched with stacked=false and warning.
	wtBehind, _, _, _, err := x.p.prepareAutopilotWorktree(ctx, x.repo, "stage-behind", worktreePrepOpts{}, func(string, ...any) {})
	if err != nil {
		t.Fatalf("create stage-behind: %v", err)
	}
	behindSHA := runGitOrFail(t, wtBehind, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(x.repo, "main-ahead.txt"), []byte("ahead\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitOrFail(t, x.repo, "add", "main-ahead.txt")
	runGitOrFail(t, x.repo, "commit", "-m", "Main ahead")
	runGitOrFail(t, x.repo, "push", "origin", "main")
	runGitOrFail(t, x.repo, "fetch", "origin")
	_, _, stackedUnrel, warnUnrel, err := x.p.prepareAutopilotWorktree(ctx, x.repo, "stage-behind", worktreePrepOpts{
		StackBase:     "origin/feat/stage-parent",
		BlockingStack: true,
		Pinned:        true,
	}, func(string, ...any) {})
	if err != nil || stackedUnrel || !strings.Contains(warnUnrel, "not based on origin/feat/stage-parent") {
		t.Fatalf("pinned behind worktree: stacked=%v warn=%q err=%v", stackedUnrel, warnUnrel, err)
	}
	if afterBehind := runGitOrFail(t, wtBehind, "rev-parse", "HEAD"); afterBehind != behindSHA {
		t.Fatalf("WP-2076 regression: pinned clean worktree fast-forwarded from %s to %s", behindSHA, afterBehind)
	}

	// 4. resolvePinnedWorktreeNameForPID: accepts own-PID lock, rejects other live PID,
	// rejects unregistered folder, rejects escaping symlink, and returns fallback reasons.
	selfPID := os.Getpid()
	runGitOrFail(t, x.repo, "worktree", "lock", "--reason", fmt.Sprintf("claude session test (pid %d)", selfPID), wt)
	if got, why := resolvePinnedWorktreeNameForPID(ctx, x.repo, wt, selfPID, nil); got != "stage-wt" || why != "" {
		t.Fatalf("resolvePinnedWorktreeNameForPID rejected self-locked worktree: got=%q why=%q", got, why)
	}
	if got, why := resolvePinnedWorktreeNameForPID(ctx, x.repo, wt, selfPID+1, nil); got != "" || !strings.Contains(why, "locked") {
		t.Fatalf("resolvePinnedWorktreeNameForPID accepted worktree locked by another PID: got=%q why=%q", got, why)
	}
	// freeStaleWorktreeLock leaves live locks intact, and unlocks dead-PID locks (M2).
	freeStaleWorktreeLock(ctx, x.repo, wt, nil)
	if !lockedByOtherExcept(ctx, x.repo, wt, selfPID+1) {
		t.Fatalf("freeStaleWorktreeLock unlocked a live lock")
	}
	runGitOrFail(t, x.repo, "worktree", "unlock", wt)

	origLookup, origClock, origHost := lockProcLookup, lockClock, lockHost
	t.Cleanup(func() { lockProcLookup, lockClock, lockHost = origLookup, origClock, origHost })
	lockHost = func() string { return "testhost" }
	lockClock = func() (time.Time, time.Duration, error) { return time.Now(), time.Hour, nil }
	lockProcLookup = func(int) (lockProc, bool, error) { return lockProc{}, false, nil }
	runGitOrFail(t, x.repo, "worktree", "lock", "--reason", "claude session dead (pid 999999 start 100 host testhost)", wt)
	freeStaleWorktreeLock(ctx, x.repo, wt, nil)
	if repoAfter, err := worktreeRepoAt(ctx, x.repo); err != nil {
		t.Fatal(err)
	} else if w := repoAfter.find(wt); w == nil || w.locked {
		t.Fatalf("M2 regression: freeStaleWorktreeLock did not unlock dead-PID pinned worktree: %+v", w)
	}

	stray := filepath.Join(x.repo, autopilotWorktrees, "stray-dir")
	if err := os.MkdirAll(stray, 0o700); err != nil {
		t.Fatal(err)
	}
	if got, why := resolvePinnedWorktreeNameForPID(ctx, x.repo, stray, selfPID, nil); got != "" || !strings.Contains(why, "not a registered") {
		t.Fatalf("resolvePinnedWorktreeNameForPID accepted unregistered directory: got=%q why=%q", got, why)
	}

	outside := t.TempDir()
	escapeLink := filepath.Join(x.repo, autopilotWorktrees, "escape-link")
	if err := os.Symlink(outside, escapeLink); err != nil {
		t.Fatal(err)
	}
	if got, why := resolvePinnedWorktreeNameForPID(ctx, x.repo, escapeLink, selfPID, nil); got != "" || !strings.Contains(why, "outside") {
		t.Fatalf("resolvePinnedWorktreeNameForPID accepted escaping symlink: got=%q why=%q", got, why)
	}
}

// asPerson answers the trust confirmation as a person at a terminal would.
func asPerson(t *testing.T, answer string) {
	t.Helper()
	terminal, read := stdinIsTerminal, readPersonLine
	stdinIsTerminal = func() bool { return true }
	readPersonLine = func() (string, error) { return answer + "\n", nil }
	t.Cleanup(func() { stdinIsTerminal, readPersonLine = terminal, read })
}

// 2540.1: unsetting the agent's variables isn't enough to grant trust: it
// takes a terminal and the repository typed back, and the guard refuses the
// command in an unattended session.
func TestPreTaskTrustNeedsAPersonAtATerminal(t *testing.T) {
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, k := range []string{"CLAUDECODE", "ANTIGRAVITY_AGENT", "ANTIGRAVITY_CONVERSATION_ID", "WAYPOINT_UNATTENDED", "WAYPOINT_SESSION"} {
		t.Setenv(k, "")
	}
	c := &cli{dir: t.TempDir(), agent: "none", out: &bytes.Buffer{}, err: &bytes.Buffer{}}
	grant := []string{"--repo", "acme/app", "--all-commands"}

	asPerson(t, "acme/app")
	stdinIsTerminal = func() bool { return false }
	if err := cmdRunnerTrustPreTask(c, grant); err == nil {
		t.Fatal("trust granted without a terminal")
	}
	if err := cmdRunnerInstall(c, []string{"--trust-pretask-repo", "acme/app"}); err == nil {
		t.Fatal("runner install granted trust without a terminal")
	}
	asPerson(t, "y")
	if err := cmdRunnerTrustPreTask(c, grant); err == nil {
		t.Fatal("trust granted without the repository typed back")
	}
	if got := c.loadState().PreTaskTrust; len(got) != 0 {
		t.Fatalf("refused grants wrote trust: %+v", got)
	}
	asPerson(t, "acme/app")
	if err := cmdRunnerTrustPreTask(c, grant); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{
		{"runner", "trust-pretask", "--repo", "acme/app", "--all-commands"},
		{"--agent", "none", "runner", "trust-pretask", "--repo", "acme/app"},
		{"runner", "install", "--trust-pretask-repo", "acme/app"},
		{"runner", "--trust-pretask-repo=acme/app"},
	} {
		if wpHit(args) == nil {
			t.Errorf("guard allows wp %s", strings.Join(args, " "))
		}
	}
	if h := wpHit([]string{"runner", "status"}); h != nil {
		t.Errorf("guard refuses wp runner status: %+v", h)
	}
}

// 2540.7, .20: pre-task notes reach the session when wp next fails, and a
// setup script counts before its worktree exists.
func TestPreTaskNotesSurviveFailedNextAndSetupBeforeWorktree(t *testing.T) {
	in := autopilotJob{Key: "APP-2"}
	note := "Worktree is stacked on origin/parent — ship with --base parent."
	for _, nextErr := range []error{nil, errors.New("boom")} {
		if got := promptWithPreTaskNotes(in, "answer", nextErr, []string{note}); !strings.Contains(got, note) {
			t.Errorf("next error %v: prompt lost the note:\n%s", nextErr, got)
		}
	}
	root := t.TempDir()
	script := filepath.Join(root, autopilotSetupFile)
	if err := os.MkdirAll(filepath.Dir(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte("true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !setupStillToRun(root, filepath.Join(root, "not-yet"), false) || setupStillToRun(root, filepath.Join(root, "not-yet"), true) {
		t.Fatal("a missing worktree must be judged by the main checkout's setup script")
	}
}

// 2540.8: a reused worktree left behind the default branch says so.
func TestPreTaskReusedBehindWorktreeWarns(t *testing.T) {
	x := newStartFixture(t, true)
	prep := func() string {
		t.Helper()
		wt, _, _, warn, err := x.p.prepareAutopilotWorktree(context.Background(), x.repo, "app-2", worktreePrepOpts{}, func(string, ...any) {})
		if err != nil || wt == "" {
			t.Fatalf("prepare: %q %v", wt, err)
		}
		return warn
	}
	prep()
	if err := os.WriteFile(filepath.Join(x.f.worktree, "dirty.txt"), []byte("wip\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if warn := prep(); warn != "" {
		t.Fatalf("up to date worktree warned: %s", warn)
	}
	runGitOrFail(t, x.repo, "commit", "--allow-empty", "-m", "main moves on")
	runGitOrFail(t, x.repo, "push", "origin", "HEAD:main")
	if warn := prep(); !strings.Contains(warn, "doesn't contain the latest") {
		t.Fatalf("behind worktree: warn = %q", warn)
	}
}

// 2540.5, .6: wp next says when it couldn't get the pre-task plan, and which
// blocking steps it left unrun.
func TestPreTaskNextSaysWhatWasNotChecked(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("WP_PRETASK_HANDLED", "")
	for status, want := range map[int]string{500: "couldn't be fetched", 404: "", 200: "blocking steps have not run here: gate"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if status != 200 {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":{"message":"nope"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(core.PipelinePreTaskPlan{IssueKey: "APP-9", Blocks: []core.PipelinePreTaskBlock{
				{ID: "gate", Kind: "custom_command", Enabled: true, Blocking: true},
			}})
		}))
		t.Setenv("WAYPOINT_SERVER", srv.URL)
		t.Setenv("WAYPOINT_TOKEN", "wpt_test")
		var out bytes.Buffer
		c := &cli{dir: t.TempDir(), out: &out, err: &out}
		c.printCheckout("APP-9", func() error { return nil })
		srv.Close()
		if got := out.String(); want != "" && !strings.Contains(got, want) || want == "" && strings.Contains(got, "Warning: ") {
			t.Errorf("status %d: output = %s", status, got)
		}
	}
}

// 2540.33, .50: wp next prints the plan's notes with git on or off, the stack
// base it couldn't check when git is off, and none of the baseline notes when
// the runner has already handled them (WP_PRETASK_HANDLED).
func TestPreTaskNextNotesWithAndWithoutGit(t *testing.T) {
	plan := core.PipelinePreTaskPlan{
		IssueKey: "APP-9", RecommendedBase: "feat/parent", StackReason: "open blocked_by PR #55",
		BaselineNotes: []string{"Baseline: 3 flaky tests on main"},
		Blocks: []core.PipelinePreTaskBlock{
			{ID: core.PipelinePreTaskStackBase, Kind: "stack_base_detect", Enabled: true, Blocking: true},
			{ID: "gate", Kind: "custom_command", Enabled: true, Blocking: true},
		},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(plan)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "wpt_test")
	show := func(wait func() error) string {
		var out bytes.Buffer
		(&cli{dir: t.TempDir(), out: &out, err: &out}).printCheckout("APP-9", wait)
		return out.String()
	}

	t.Chdir(newTidyFixture(t).repo)
	t.Setenv("WP_PRETASK_HANDLED", "")
	noGit := show(nil)
	for _, want := range []string{"Pre-task notes:", "Baseline: 3 flaky tests", "git is off", "origin/feat/parent", "It is blocking: STOP and make sure your branch is based on origin/feat/parent", "blocking steps have not run here: gate"} {
		if !strings.Contains(noGit, want) {
			t.Errorf("no git: missing %q in:\n%s", want, noGit)
		}
	}
	withGit := show(func() error { return nil })
	for _, want := range []string{"Baseline: 3 flaky tests", "requires origin/feat/parent", "STOP before editing", "blocking steps have not run here: gate"} {
		if !strings.Contains(withGit, want) {
			t.Errorf("git on: missing %q in:\n%s", want, withGit)
		}
	}

	t.Setenv("WP_PRETASK_HANDLED", "1")
	for name, got := range map[string]string{"no git": show(nil), "git on": show(func() error { return nil })} {
		if strings.Contains(got, "Pre-task notes:") {
			t.Errorf("%s, handled by the runner: notes printed again:\n%s", name, got)
		}
	}
}

// 2540.42: a step's timeout is held to the server's bounds, the minimum too.
func TestPreTaskBlockCtxKeepsTheServersBounds(t *testing.T) {
	for in, want := range map[int]int{0: core.PipelinePreTaskTimeoutDefault, 2: core.PipelinePreTaskTimeoutMin, 30: 30, 9999: core.PipelinePreTaskTimeoutMax} {
		ctx, cancel := preTaskBlockCtx(context.Background(), in)
		dl, _ := ctx.Deadline()
		cancel()
		if got := time.Until(dl).Round(time.Second); got != time.Duration(want)*time.Second {
			t.Errorf("timeout_sec %d: deadline in %v, want %ds", in, got, want)
		}
	}
}

// Audit 2735.1: when the server blanks Command for an unauthorized caller while
// keeping CommandSHA256, checkCustomCommandTrust must report the authorization
// refusal reason rather than digest_mismatch.
func TestCheckCustomCommandTrustUnauthorizedWithServerDigest(t *testing.T) {
	p := &runnerProc{}
	blk := core.PipelinePreTaskBlock{
		ID:            "custom-lint",
		Kind:          "custom_command",
		Command:       "",
		CommandSHA256: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		Authorized:    false,
		TrustStatus:   "viewer_not_allowed",
		TrustReason:   "viewer is not allowed to run custom commands",
	}
	reason, status, _ := p.checkCustomCommandTrust("robin/waypoint", blk)
	if status != "viewer_not_allowed" {
		t.Fatalf("trustStatus = %q (reason=%q), want %q", status, reason, "viewer_not_allowed")
	}
	if strings.Contains(reason, "digest") {
		t.Fatalf("refusal misreported as digest mismatch: %q", reason)
	}
}
