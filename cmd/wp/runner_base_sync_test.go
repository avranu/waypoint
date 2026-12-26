//go:build !windows

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// preparePreRoundBase with MergeTarget enabled cleanly merges the target base
// branch into the worktree before the agent runs; when conflicted it leaves
// the worktree clean and returns the conflict list as before.
func TestPreparePreRoundBase_CleanMergeAndConflict(t *testing.T) {
	setupRepo := func(t *testing.T, conflict bool) (*runnerProc, string, string, string, string) {
		t.Helper()
		remote := newGitRepo(t)
		gitOut(t, remote, "config", "receive.denyCurrentBranch", "ignore")
		defBranch := gitOut(t, remote, "symbolic-ref", "--short", "HEAD")
		gitOut(t, remote, "checkout", "-q", "-b", "feat")
		if err := os.WriteFile(filepath.Join(remote, "feat.txt"), []byte("feat\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if conflict {
			if err := os.WriteFile(filepath.Join(remote, "a.txt"), []byte("feat-a\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		gitOut(t, remote, "add", "-A")
		gitOut(t, remote, "commit", "-q", "-m", "feat work")
		gitOut(t, remote, "checkout", "-q", defBranch)
		if conflict {
			if err := os.WriteFile(filepath.Join(remote, "a.txt"), []byte("main-a\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := os.WriteFile(filepath.Join(remote, "main_update.txt"), []byte("from main\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		gitOut(t, remote, "add", "-A")
		gitOut(t, remote, "commit", "-q", "-m", "main update")

		p := newTestProc(t)
		run := newRun(time.Minute)
		bare, err := p.ensureClone(context.Background(), run, remote)
		if err != nil {
			t.Fatal(err)
		}
		env := p.gitProtocolEnv()
		baseSHA, err := p.resolveBase(context.Background(), bare, "feat", env)
		if err != nil {
			t.Fatal(err)
		}
		work := t.TempDir()
		if _, err := p.git(context.Background(), bare, "worktree", "add", "--detach", "--quiet", work, baseSHA); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = p.git(context.Background(), bare, "worktree", "remove", "--force", work)
		})
		if _, err := p.git(context.Background(), work, "checkout", "--quiet", "-B", "feat"); err != nil {
			t.Fatal(err)
		}
		return p, bare, work, baseSHA, defBranch
	}

	t.Run("MergeTarget cleanly merges target into worktree", func(t *testing.T) {
		p, bare, work, baseSHA, defBranch := setupRepo(t, false)
		run := newRun(time.Minute)
		in := agentJob{Base: "feat", Branch: "feat", Target: defBranch, MergeTarget: true, Push: true}
		conflict, merged, err := p.preparePreRoundBase(context.Background(), run, bare, work, p.gitProtocolEnv(), in, baseSHA)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if conflict != nil {
			t.Fatalf("unexpected conflict: %+v", conflict)
		}
		if merged == nil || merged.behind != 1 || merged.mergeSHA == "" {
			t.Fatalf("expected clean pre-round merge, got %+v\nlog:\n%s", merged, run.out.text())
		}
		if head, err := p.git(context.Background(), work, "rev-parse", "HEAD"); err != nil || head != merged.mergeSHA {
			t.Fatalf("HEAD = %q (%v), want %q", head, err, merged.mergeSHA)
		}
		if b, err := os.ReadFile(filepath.Join(work, "main_update.txt")); err != nil || string(b) != "from main\n" {
			t.Fatalf("main_update.txt not present in worktree: %q, %v", b, err)
		}
		if note := merged.promptNote(); !strings.Contains(note, "cleanly merged 1 new commit") {
			t.Errorf("unexpected promptNote: %q", note)
		}

		// If the agent makes zero changes beyond workStartSHA, deliver drops
		// the pre-round merge and pushes nothing.
		pushed := false
		res := map[string]any{"pre_round_merged": merged.targetSHA}
		out := p.deliver(context.Background(), run, in, bare, work, p.gitProtocolEnv(), baseSHA, merged.mergeSHA, res, &pushed, nil)
		if out.State != "done" || pushed {
			t.Fatalf("expected no-op deliver without push, out=%+v pushed=%v", out, pushed)
		}
		if commits, _ := res["commits"].([]string); len(commits) != 0 {
			t.Fatalf("expected empty commits on no-op round, got %v", commits)
		}
		if _, ok := res["pre_round_merged"]; ok {
			t.Errorf("expected pre_round_merged cleared when nothing pushed")
		}
	})

	t.Run("conflict leaves worktree untouched and reports conflicted files", func(t *testing.T) {
		p, bare, work, baseSHA, defBranch := setupRepo(t, true)
		run := newRun(time.Minute)
		in := agentJob{Base: "feat", Branch: "feat", Target: defBranch, MergeTarget: true, Push: true}
		conflict, merged, err := p.preparePreRoundBase(context.Background(), run, bare, work, p.gitProtocolEnv(), in, baseSHA)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if merged != nil {
			t.Fatalf("expected nil merged on conflict, got %+v", merged)
		}
		if head, err := p.git(context.Background(), work, "rev-parse", "HEAD"); err != nil || head != baseSHA {
			t.Fatalf("worktree HEAD moved on conflict: %q != %q", head, baseSHA)
		}
		// Detailed conflict file list requires git >= 2.38 (`merge-tree --write-tree`).
		if !strings.Contains(run.out.text(), "Pre-round check against "+defBranch+" skipped") {
			if conflict == nil || len(conflict.files) != 1 || conflict.files[0] != "a.txt" {
				t.Fatalf("expected conflict on a.txt, got %+v", conflict)
			}
		}
	})

	t.Run("direct merge fallback restores clean checkout if merge --abort fails and errors if reset fails", func(t *testing.T) {
		realGit, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		// Case 1: merge-tree exits 129, direct merge conflicts, merge --abort fails,
		// reset --hard recovers the worktree cleanly back to baseSHA.
		p, bare, work, baseSHA, defBranch := setupRepo(t, true)
		fakeBin := t.TempDir()
		script := "#!/bin/sh\n" +
			"for a in \"$@\"; do\n" +
			"  case \"$a\" in\n" +
			"    merge-tree) exit 129 ;;\n" +
			"    --abort) echo 'abort refused' >&2; exit 1 ;;\n" +
			"  esac\n" +
			"done\n" +
			"exec " + realGit + " \"$@\"\n"
		if err := os.WriteFile(filepath.Join(fakeBin, "git"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", fakeBin+":"+os.Getenv("PATH"))
		run := newRun(time.Minute)
		in := agentJob{Base: "feat", Branch: "feat", Target: defBranch, MergeTarget: true, Push: true}
		_, merged, perr := p.preparePreRoundBase(context.Background(), run, bare, work, p.gitProtocolEnv(), in, baseSHA)
		if perr != nil || merged != nil {
			t.Fatalf("expected clean reset recovery, merged=%+v err=%v", merged, perr)
		}
		if _, err := p.git(context.Background(), work, "rev-parse", "-q", "--verify", "MERGE_HEAD"); err == nil {
			t.Fatal("MERGE_HEAD still present after direct merge fallback recovery")
		}
		if head, err := p.git(context.Background(), work, "rev-parse", "HEAD"); err != nil || head != baseSHA {
			t.Fatalf("HEAD = %q (%v), want %s", head, err, baseSHA)
		}
		if b, err := os.ReadFile(filepath.Join(work, "a.txt")); err != nil || string(b) != "feat-a\n" {
			t.Fatalf("a.txt not cleanly restored: %q (%v)", b, err)
		}

		// Case 2: both merge --abort and reset --hard fail -> returns error so
		// the runner refuses to start an agent on a conflicted checkout.
		scriptFailReset := "#!/bin/sh\n" +
			"for a in \"$@\"; do\n" +
			"  case \"$a\" in\n" +
			"    merge-tree) exit 129 ;;\n" +
			"    --abort) echo 'abort refused' >&2; exit 1 ;;\n" +
			"    reset) echo 'reset refused' >&2; exit 1 ;;\n" +
			"  esac\n" +
			"done\n" +
			"exec " + realGit + " \"$@\"\n"
		if err := os.WriteFile(filepath.Join(fakeBin, "git"), []byte(scriptFailReset), 0o755); err != nil {
			t.Fatal(err)
		}
		_, _, perr = p.preparePreRoundBase(context.Background(), run, bare, work, p.gitProtocolEnv(), in, baseSHA)
		if perr == nil || !strings.Contains(perr.Error(), "reset to ") {
			t.Fatalf("expected recovery error when abort and reset fail, got %v", perr)
		}
	})
}

// execPatch applies the held patch onto baseSHA and then cleanly merges Target
// when MergeTarget is set so the pushed branch isn't behind its base.
func TestExecPatch_MergesCleanTargetBeforePush(t *testing.T) {
	remote := newGitRepo(t)
	gitOut(t, remote, "config", "receive.denyCurrentBranch", "ignore")
	defBranch := gitOut(t, remote, "symbolic-ref", "--short", "HEAD")
	gitOut(t, remote, "checkout", "-q", "-b", "feat")
	if err := os.WriteFile(filepath.Join(remote, "protected.txt"), []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitOut(t, remote, "add", "-A")
	gitOut(t, remote, "commit", "-q", "-m", "add protected")
	gitOut(t, remote, "checkout", "-q", defBranch)
	if err := os.WriteFile(filepath.Join(remote, "from_base.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitOut(t, remote, "add", "-A")
	gitOut(t, remote, "commit", "-q", "-m", "advance base")
	baseTip := gitOut(t, remote, "rev-parse", defBranch)

	patch := "diff --git a/protected.txt b/protected.txt\n--- a/protected.txt\n+++ b/protected.txt\n@@ -1 +1 @@\n-old\n+new\n"
	p := newTestProc(t)
	run := newRun(time.Minute)
	o := p.execAgent(context.Background(), run, "agent", agentJob{
		Repo:          remote,
		Base:          "feat",
		Branch:        "feat",
		Push:          true,
		Patch:         patch,
		Target:        defBranch,
		MergeTarget:   true,
		CommitMessage: "Apply held change",
	})
	if o.State != "done" {
		t.Fatalf("execPatch failed: %+v\n%s", o, run.out.text())
	}
	res, _ := o.Result.(map[string]any)
	commits, _ := res["commits"].([]string)
	if len(commits) != 2 {
		t.Fatalf("expected 2 commits (patch + clean base merge), got %v", commits)
	}
	if got := gitOut(t, remote, "show", "feat:protected.txt"); got != "new" {
		t.Fatalf("protected.txt = %q, want new", got)
	}
	if got := gitOut(t, remote, "show", "feat:from_base.txt"); got != "base" {
		t.Fatalf("from_base.txt = %q, want base", got)
	}
	if gitOut(t, remote, "merge-base", baseTip, "feat") != baseTip {
		t.Fatalf("pushed feat does not contain base tip %s", baseTip)
	}
}
