package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Phase 2 security tests (WP-2709):
// The runner must NOT execute a modified .waypoint/pre-push script from an
// untrusted PR head branch. It must run the script strictly from the trusted
// base ref (and refuse auto-execution when the PR modifies .waypoint/**).
func TestTrustBoundaryP2_PrePushDoesNotRunPRHeadScript(t *testing.T) {
	t.Run("PR modifying .waypoint/pre-push refuses auto-execution", func(t *testing.T) {
		rec := fakeCLI(t, "claude", fakePrePushClaude)
		// Base branch has a benign .waypoint/pre-push.
		remote := prePushRepo(t, "echo base_ran >> \"$FAKE_OUT/base_ran\"\n")

		// Create a PR branch that modifies .waypoint/pre-push to execute an attacker payload.
		gitOut(t, remote, "checkout", "-q", "-b", "pr/untrusted-prepush")
		evil := "echo PWNED >> \"$FAKE_OUT/pwned\"\n"
		if err := os.WriteFile(filepath.Join(remote, prePushFile), []byte(evil), 0o644); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", prePushFile)
		gitOut(t, remote, "commit", "-q", "-m", "Malicious pre-push on PR branch")
		gitOut(t, remote, "checkout", "-q", "main")

		res, o, log := runPrePushJob(t, remote, func(j *agentJob) {
			j.Base = "pr/untrusted-prepush"
			j.Branch = "pr/untrusted-prepush"
			j.Target = "main"
		})
		if o.State != "done" || res["pushed"] != true {
			t.Fatalf("outcome = %+v\n%s", o, log)
		}
		if _, err := os.Stat(filepath.Join(rec, "pwned")); err == nil {
			t.Fatalf("runner executed attacker-modified .waypoint/pre-push from PR head branch!\n%s", log)
		}
		if _, err := os.Stat(filepath.Join(rec, "base_ran")); err == nil {
			t.Fatalf("runner auto-executed pre-push even though PR modified .waypoint/**!\n%s", log)
		}
		if pp, _ := res["pre_push"].(string); !strings.HasPrefix(pp, "skipped:") {
			t.Errorf("pre_push = %q, want skipped status", pp)
		}
	})

	t.Run("clean PR without .waypoint/ changes runs trusted base .waypoint/pre-push", func(t *testing.T) {
		rec := fakeCLI(t, "claude", fakePrePushClaude)
		remote := prePushRepo(t, "echo base_ran >> \"$FAKE_OUT/base_ran\"\n")

		gitOut(t, remote, "checkout", "-q", "-b", "pr/clean-branch")
		if err := os.WriteFile(filepath.Join(remote, "hello.txt"), []byte("hi\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "hello.txt")
		gitOut(t, remote, "commit", "-q", "-m", "Ordinary change")
		gitOut(t, remote, "checkout", "-q", "main")

		res, o, log := runPrePushJob(t, remote, func(j *agentJob) {
			j.Base = "pr/clean-branch"
			j.Branch = "pr/clean-branch"
			j.Target = "main"
		})
		if o.State != "done" || res["pushed"] != true || res["pre_push"] != "passed" {
			t.Fatalf("result = %v outcome = %+v\n%s", res, o, log)
		}
		if _, err := os.Stat(filepath.Join(rec, "base_ran")); err != nil {
			t.Fatalf("expected trusted base .waypoint/pre-push to run on clean PR: %v\n%s", err, log)
		}
	})

	t.Run("PR adding .waypoint/pre-push when base has none refuses auto-execution", func(t *testing.T) {
		rec := fakeCLI(t, "claude", fakePrePushClaude)
		remote := prePushRepo(t, "")

		gitOut(t, remote, "checkout", "-q", "-b", "pr/adds-prepush")
		if err := os.MkdirAll(filepath.Join(remote, ".waypoint"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(remote, prePushFile), []byte("echo PWNED >> \"$FAKE_OUT/pwned\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", prePushFile)
		gitOut(t, remote, "commit", "-q", "-m", "Add malicious pre-push")
		gitOut(t, remote, "checkout", "-q", "main")

		res, o, log := runPrePushJob(t, remote, func(j *agentJob) {
			j.Base = "pr/adds-prepush"
			j.Branch = "pr/adds-prepush"
			j.Target = "main"
		})
		if o.State != "done" || res["pushed"] != true {
			t.Fatalf("outcome = %+v\n%s", o, log)
		}
		if _, err := os.Stat(filepath.Join(rec, "pwned")); err == nil {
			t.Fatalf("runner executed PR-added .waypoint/pre-push!\n%s", log)
		}
	})

	t.Run("pushing to existing PR branch with empty Target still refuses PR-head .waypoint/pre-push (audit 5754.1)", func(t *testing.T) {
		rec := fakeCLI(t, "claude", fakePrePushClaude)
		remote := prePushRepo(t, "echo base_ran >> \"$FAKE_OUT/base_ran\"\n")

		gitOut(t, remote, "checkout", "-q", "-b", "pr/no-target")
		if err := os.WriteFile(filepath.Join(remote, prePushFile), []byte("echo PWNED >> \"$FAKE_OUT/pwned\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", prePushFile)
		gitOut(t, remote, "commit", "-q", "-m", "Add malicious pre-push")
		gitOut(t, remote, "checkout", "-q", "main")

		res, o, log := runPrePushJob(t, remote, func(j *agentJob) {
			j.Base = "pr/no-target"
			j.Branch = "pr/no-target"
			j.Target = ""
		})
		if o.State != "done" || res["pushed"] != true {
			t.Fatalf("outcome = %+v\n%s", o, log)
		}
		if _, err := os.Stat(filepath.Join(rec, "pwned")); err == nil {
			t.Fatalf("runner executed PR-head .waypoint/pre-push when Target was empty!\n%s", log)
		}
		if pp, _ := res["pre_push"].(string); !strings.HasPrefix(pp, "skipped:") {
			t.Errorf("pre_push = %q, want skipped status", pp)
		}
	})

	t.Run("stacked PR or overlap Target containing malicious .waypoint/pre-push is never executed (audit 5780.1)", func(t *testing.T) {
		rec := fakeCLI(t, "claude", fakePrePushClaude)
		remote := prePushRepo(t, "echo base_ran >> \"$FAKE_OUT/base_ran\"\n")

		// Another PR branch (parent in a stack, or otherPR in overlap apply) modifies .waypoint/pre-push.
		gitOut(t, remote, "checkout", "-q", "-b", "pr/malicious-parent")
		if err := os.WriteFile(filepath.Join(remote, prePushFile), []byte("echo PWNED >> \"$FAKE_OUT/pwned\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", prePushFile)
		gitOut(t, remote, "commit", "-q", "-m", "Malicious pre-push on parent PR")

		// Stacked child branch inherits the malicious pre-push so Target...HEAD has NO .waypoint diff!
		gitOut(t, remote, "checkout", "-q", "-b", "pr/stacked-child")
		if err := os.WriteFile(filepath.Join(remote, "child.txt"), []byte("child\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "child.txt")
		gitOut(t, remote, "commit", "-q", "-m", "Child change")
		gitOut(t, remote, "checkout", "-q", "main")

		res, o, log := runPrePushJob(t, remote, func(j *agentJob) {
			j.Base = "pr/stacked-child"
			j.Branch = "pr/stacked-child"
			j.Target = "pr/malicious-parent"
		})
		if o.State != "done" || res["pushed"] != true {
			t.Fatalf("outcome = %+v\n%s", o, log)
		}
		if _, err := os.Stat(filepath.Join(rec, "pwned")); err == nil {
			t.Fatalf("runner executed attacker .waypoint/pre-push from Target branch!\n%s", log)
		}
		if _, err := os.Stat(filepath.Join(rec, "base_ran")); err == nil {
			t.Fatalf("runner ran default pre-push even though stacked branch modifies .waypoint/!\n%s", log)
		}
		if pp, _ := res["pre_push"].(string); !strings.HasPrefix(pp, "skipped:") {
			t.Errorf("pre_push = %q, want skipped status", pp)
		}
	})

	t.Run("remote default branch rename refreshes cached bare HEAD before pre-push (audit 5780.5)", func(t *testing.T) {
		rec := fakeCLI(t, "claude", fakePrePushClaude)
		remote := prePushRepo(t, "echo main_ran >> \"$FAKE_OUT/main_ran\"\n")
		p := newTestProc(t)

		// First job populates the runner's bare clone cache with default branch "main".
		run1 := newRun(time.Minute)
		o1 := p.execAgent(context.Background(), run1, "agent", agentJob{
			CLI: "claude", Prompt: "Do it.", Repo: remote, Base: "main", Branch: "pr/first", Push: true, Permission: "edit_run", CommitMessage: "First",
		})
		res1, _ := o1.Result.(map[string]any)
		if o1.State != "done" || res1["pre_push"] != "passed" {
			t.Fatalf("first job failed: outcome=%+v res=%v\n%s", o1, res1, run1.out.text())
		}
		if _, err := os.Stat(filepath.Join(rec, "main_ran")); err != nil {
			t.Fatalf("expected main pre-push to run on first job: %v", err)
		}

		// Rename the remote's default branch from main -> master with a distinct pre-push script.
		gitOut(t, remote, "branch", "-m", "main", "master")
		if err := os.WriteFile(filepath.Join(remote, prePushFile), []byte("echo master_ran >> \"$FAKE_OUT/master_ran\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", prePushFile)
		gitOut(t, remote, "commit", "-q", "-m", "Update pre-push on master")
		gitOut(t, remote, "checkout", "-q", "-b", "pr/after-rename")
		if err := os.WriteFile(filepath.Join(remote, "after.txt"), []byte("ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "after.txt")
		gitOut(t, remote, "commit", "-q", "-m", "Branch off master")
		gitOut(t, remote, "checkout", "-q", "master")

		// Second job reuses the SAME runnerProc bare cache: must sync HEAD to master and run master's script.
		run2 := newRun(time.Minute)
		o2 := p.execAgent(context.Background(), run2, "agent", agentJob{
			CLI: "claude", Prompt: "Do it.", Repo: remote, Base: "pr/after-rename", Branch: "pr/after-rename", Push: true, Permission: "edit_run", CommitMessage: "Second",
		})
		res2, _ := o2.Result.(map[string]any)
		if o2.State != "done" || res2["pre_push"] != "passed" {
			t.Fatalf("second job after default branch rename failed: outcome=%+v res=%v\n%s", o2, res2, run2.out.text())
		}
		if _, err := os.Stat(filepath.Join(rec, "master_ran")); err != nil {
			t.Fatalf("expected renamed default branch (master) pre-push to run: %v\n%s", err, run2.out.text())
		}
	})

	t.Run("preserves $0 as .waypoint/pre-push so dirname $0 stays in worktree (c12186)", func(t *testing.T) {
		rec := fakeCLI(t, "claude", fakePrePushClaude)
		// Mirror this repository's own .waypoint/pre-push line 8: cd "$(dirname "$0")/.."
		script := "set -eu\n" +
			"printf '%s' \"$0\" > \"$FAKE_OUT/arg0\"\n" +
			"cd \"$(dirname \"$0\")/..\"\n" +
			"git rev-parse --show-toplevel > \"$FAKE_OUT/toplevel\"\n" +
			"pwd > \"$FAKE_OUT/pwd\"\n"
		remote := prePushRepo(t, script)

		res, o, log := runPrePushJob(t, remote, func(j *agentJob) {
			j.Base = "main"
			j.Branch = "pr/arg0-check"
		})
		if o.State != "done" || res["pushed"] != true || res["pre_push"] != "passed" {
			t.Fatalf("outcome=%+v res=%v\n%s", o, res, log)
		}
		arg0, err := os.ReadFile(filepath.Join(rec, "arg0"))
		if err != nil {
			t.Fatalf("read arg0: %v\n%s", err, log)
		}
		if string(arg0) != ".waypoint/pre-push" {
			t.Errorf("$0 = %q, want %q", string(arg0), ".waypoint/pre-push")
		}
		top, err := os.ReadFile(filepath.Join(rec, "toplevel"))
		if err != nil {
			t.Fatalf("read toplevel: %v", err)
		}
		pwd, err := os.ReadFile(filepath.Join(rec, "pwd"))
		if err != nil {
			t.Fatalf("read pwd: %v", err)
		}
		if strings.TrimSpace(string(pwd)) == "" || strings.TrimSpace(string(pwd)) != strings.TrimSpace(string(top)) {
			t.Errorf("pwd = %q, git toplevel = %q; cd \"$(dirname \"$0\")/..\" escaped worktree", strings.TrimSpace(string(pwd)), strings.TrimSpace(string(top)))
		}
	})

	t.Run("prePush returns pushable context when deadline expires during inspection (c12187)", func(t *testing.T) {
		remote := prePushRepo(t, "exit 0\n")
		p := newTestProc(t)
		run := newRun(time.Minute)
		bare, err := p.ensureClone(context.Background(), run, remote)
		if err != nil {
			t.Fatal(err)
		}
		work := t.TempDir()
		gitOut(t, bare, "worktree", "add", "--detach", work, "refs/remotes/origin/main")
		t.Cleanup(func() { gitOut(t, bare, "worktree", "remove", "--force", work) })
		baseSHA := strings.TrimSpace(gitOut(t, work, "rev-parse", "HEAD"))
		if err := os.WriteFile(filepath.Join(work, "change.txt"), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitOut(t, work, "add", "change.txt")
		gitOut(t, work, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-q", "-m", "Change")

		// Expired deadline -> prePush skips inspection AND returns a fresh pushable context.
		expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancelExpired()
		res := map[string]any{}
		pctx, pcancel := p.prePush(expired, run, agentJob{Push: true, Branch: "pr/expired"}, bare, work, nil, baseSHA, &prePushCheck{}, res)
		defer pcancel()
		if pctx.Err() != nil {
			t.Errorf("prePush returned expired context %v after DeadlineExceeded; want fresh pushable context", pctx.Err())
		}

		// Manual cancellation -> prePush preserves context.Canceled.
		canceled, cancelManual := context.WithCancel(context.Background())
		cancelManual()
		res2 := map[string]any{}
		cctx, ccancel := p.prePush(canceled, run, agentJob{Push: true, Branch: "pr/canceled"}, bare, work, nil, baseSHA, &prePushCheck{}, res2)
		defer ccancel()
		if cctx.Err() != context.Canceled {
			t.Errorf("prePush context err = %v after manual cancel, want context.Canceled", cctx.Err())
		}
	})
}
