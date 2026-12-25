//go:build !windows

package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// A stand-in for claude that edits the checkout, and, as a person's session
// would, pushes another commit to the branch while it works.
const movingClaude = `#!/bin/sh
cat > /dev/null
echo "made by claude" > made-by-claude.txt
R="$MOVE_REMOTE"
blob=$(echo "$MOVE_CONTENT" | git -C "$R" hash-object -w --stdin)
tree=$( (git -C "$R" ls-tree feat | grep -v "	$MOVE_FILE$"; printf '100644 blob %s\t%s\n' "$blob" "$MOVE_FILE") | git -C "$R" mktree)
c=$(git -C "$R" -c user.name=t -c user.email=t@t commit-tree "$tree" -p feat -m "someone else pushed")
git -C "$R" update-ref refs/heads/feat "$c"
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"done","usage":{"input_tokens":1,"output_tokens":1}}'
`

func movedBranchJob(t *testing.T, file, content string) (*runnerProc, string, agentJob) {
	t.Helper()
	fakeCLI(t, "claude", movingClaude)
	remote := newGitRepo(t)
	gitOut(t, remote, "config", "receive.denyCurrentBranch", "ignore")
	gitOut(t, remote, "branch", "feat")
	t.Setenv("MOVE_REMOTE", remote)
	t.Setenv("MOVE_FILE", file)
	t.Setenv("MOVE_CONTENT", content)
	passTestEnv(t, "MOVE_REMOTE", "MOVE_FILE", "MOVE_CONTENT")
	return newTestProc(t), remote, agentJob{CLI: "claude", Prompt: "Add a file.", Repo: remote, Base: "feat", Branch: "feat", Push: true, CommitMessage: "Add the file"}
}

// A push refused because the branch moved during the round isn't thrown
// away: the round's commits are rebased onto the new tip and pushed (WP-1914).
func TestRoundPushRebasesOntoAMovedBranch(t *testing.T) {
	p, remote, job := movedBranchJob(t, "other.txt", "theirs")
	run := newRun(time.Minute)
	o := p.execAgent(context.Background(), run, "agent", job)
	if o.State != "done" {
		t.Fatalf("outcome = %+v\n%s", o, run.out.text())
	}
	res := o.Result.(map[string]any)
	if res["pushed"] != true || res["rebased"] != true {
		t.Errorf("result = %v", res)
	}
	// The round's own change is what it made, not what it was rebased onto.
	if own, _ := res["own_files"].([]string); !slices.Equal(own, []string{"made-by-claude.txt"}) || res["lines"] != 1 {
		t.Errorf("own files %v lines %v", res["own_files"], res["lines"])
	}
	if got := gitOut(t, remote, "log", "--format=%s", "-2", "feat"); got != "Add the file\nsomeone else pushed" {
		t.Errorf("branch = %q", got)
	}
	if got := gitOut(t, remote, "rev-parse", "feat"); res["commit"] != got {
		t.Errorf("reported commit %v, branch at %s", res["commit"], got)
	}
	for _, f := range []string{"made-by-claude.txt", "other.txt"} {
		if gitOut(t, remote, "cat-file", "-t", "feat:"+f) != "blob" {
			t.Errorf("%s isn't on the branch", f)
		}
	}
}

// The pre-push check ran before the rebase, so its verdict isn't reported as
// one on the pushed commits.
func TestRoundPushRebaseDropsThePrePushVerdict(t *testing.T) {
	p, remote, job := movedBranchJob(t, "other.txt", "theirs")
	if err := os.MkdirAll(filepath.Join(remote, ".waypoint"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remote, prePushFile), []byte("true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitOut(t, remote, "add", "-A")
	gitOut(t, remote, "commit", "-q", "-m", "Add the check")
	gitOut(t, remote, "branch", "-f", "feat")
	job.Permission = "edit_run"
	run := newRun(time.Minute)
	o := p.execAgent(context.Background(), run, "agent", job)
	res, _ := o.Result.(map[string]any)
	if v, _ := res["pre_push"].(string); o.State != "done" || !strings.HasPrefix(v, "not run on the pushed commits:") || !strings.Contains(v, "(it had passed)") {
		t.Fatalf("outcome = %+v\n%s", o, run.out.text())
	}
}

func TestRoundPushFailsWhenTheRebaseConflicts(t *testing.T) {
	p, remote, job := movedBranchJob(t, "made-by-claude.txt", "theirs")
	run := newRun(time.Minute)
	o := p.execAgent(context.Background(), run, "agent", job)
	if o.State != "failed" || !strings.HasPrefix(o.Error, "pushing feat failed: ") || !strings.Contains(o.Error, "don't rebase") {
		t.Fatalf("outcome = %+v", o)
	}
	if got := gitOut(t, remote, "log", "-1", "--format=%s", "feat"); got != "someone else pushed" {
		t.Errorf("branch = %q", got)
	}
	if left, _ := os.ReadDir(p.cacheDir() + "/work"); len(left) != 0 {
		t.Errorf("work trees left: %v", left)
	}
}

// A moved branch that already has the round's change leaves nothing to push:
// the round is done, and reports no commit of its own.
func TestRoundPushWithNothingLeftAfterTheRebase(t *testing.T) {
	p, remote, job := movedBranchJob(t, "made-by-claude.txt", "made by claude")
	run := newRun(time.Minute)
	o := p.execAgent(context.Background(), run, "agent", job)
	if o.State != "done" {
		t.Fatalf("outcome = %+v\n%s", o, run.out.text())
	}
	res := o.Result.(map[string]any)
	if commits, _ := res["commits"].([]string); len(commits) != 0 || res["commit"] != nil || res["pushed"] == true {
		t.Errorf("result = %v", res)
	}
	if got := gitOut(t, remote, "log", "-1", "--format=%s", "feat"); got != "someone else pushed" {
		t.Errorf("branch = %q", got)
	}
}

// A job that ends before its agent starts says so in its result, so the
// round isn't counted.
func TestAgentJobFaultsBeforeTheAgentStarts(t *testing.T) {
	fakeCLI(t, "claude", fakeClaude)
	p := newTestProc(t)
	o := p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{CLI: "claude", Prompt: "x", Repo: "/no/such/repository"})
	if res, _ := o.Result.(map[string]any); o.State != "failed" || res["fault"] != "checkout" || !strings.Contains(o.Error, "can't get the repository") {
		t.Fatalf("clone failure = %+v", o)
	}
	no := false
	p.clis = []runnerCLI{{Name: "claude", SignedIn: &no}}
	if res, _ := p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{CLI: "claude", Prompt: "x", Repo: "/x"}).Result.(map[string]any); res["fault"] != "cli" {
		t.Errorf("signed out: %v", res)
	}
}

// End-to-end git checkout, commit, and push on a Renovate-style grouped branch
// containing parentheses and plus signs (WP-2640).
func TestAgentJobBranchWithParenthesesCheckoutAndPush(t *testing.T) {
	fakeCLI(t, "claude", `#!/bin/sh
cat > /dev/null
echo "updated" > rclone.txt
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"done","usage":{"input_tokens":1,"output_tokens":1}}'
`)
	remote := newGitRepo(t)
	gitOut(t, remote, "config", "receive.denyCurrentBranch", "ignore")
	branch := "renovate/rclone-(binary-+-image)"
	gitOut(t, remote, "branch", branch)
	p := newTestProc(t)
	run := newRun(time.Minute)
	o := p.execAgent(context.Background(), run, "agent", agentJob{
		CLI: "claude", Prompt: "Update rclone.", Repo: remote,
		Base: branch, Branch: branch, Target: "main", Push: true,
		CommitMessage: "Fix rclone check",
	})
	if o.State != "done" {
		t.Fatalf("outcome = %+v\n%s", o, run.out.text())
	}
	res, _ := o.Result.(map[string]any)
	if res["pushed"] != true || res["branch"] != branch {
		t.Fatalf("result = %v, want pushed=true branch=%q", res, branch)
	}
	if got := gitOut(t, remote, "log", "-1", "--format=%s", branch); got != "Fix rclone check" {
		t.Fatalf("remote branch %q tip subject = %q", branch, got)
	}
	if got := gitOut(t, remote, "show", branch+":rclone.txt"); got != "updated" {
		t.Fatalf("remote branch %q rclone.txt = %q", branch, got)
	}
}

// A round with MergeTarget enabled merges clean base updates before the agent
// runs and pushes both the base merge and the agent's commit; when the remote
// branch moves while the round runs, pushMoved rebases only the agent's own
// commits onto the new tip without duplicating or failing on the merge commit.
func TestRoundPreRoundCleanBaseMergeAndMovedBranchRebase(t *testing.T) {
	t.Run("merges clean base before agent runs and pushes updated branch", func(t *testing.T) {
		fakeCLI(t, "claude", `#!/bin/sh
cat > /dev/null
test -f from-main.txt || exit 42
echo "agent fix" > fix.txt
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"done","usage":{"input_tokens":1,"output_tokens":1}}'
`)
		remote := newGitRepo(t)
		gitOut(t, remote, "config", "receive.denyCurrentBranch", "ignore")
		defBranch := gitOut(t, remote, "symbolic-ref", "--short", "HEAD")
		gitOut(t, remote, "branch", "feat")
		if err := os.WriteFile(filepath.Join(remote, "from-main.txt"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "-A")
		gitOut(t, remote, "commit", "-q", "-m", "main moved ahead")
		mainTip := gitOut(t, remote, "rev-parse", defBranch)

		p := newTestProc(t)
		run := newRun(time.Minute)
		o := p.execAgent(context.Background(), run, "agent", agentJob{
			CLI: "claude", Prompt: "Fix it.", Repo: remote,
			Base: "feat", Branch: "feat", Target: defBranch, MergeTarget: true,
			Push: true, CommitMessage: "Apply fix",
		})
		if o.State != "done" {
			t.Fatalf("outcome = %+v\n%s", o, run.out.text())
		}
		res, _ := o.Result.(map[string]any)
		if res["pushed"] != true || res["pre_round_merged"] != mainTip {
			t.Fatalf("result = %v, want pushed=true pre_round_merged=%s", res, mainTip)
		}
		if own, _ := res["own_files"].([]string); !slices.Equal(own, []string{"fix.txt"}) {
			t.Errorf("own_files = %v, want [fix.txt] (base merge must not inflate footprint)", own)
		}
		if commits, _ := res["commits"].([]string); len(commits) != 1 {
			t.Errorf("commits = %v, want only the agent's 1 commit (excluding base merge)", commits)
		}
		if files, _ := res["files"].([]string); !slices.Equal(files, []string{"fix.txt"}) {
			t.Errorf("files = %v, want [fix.txt] (excluding base merge files)", files)
		}
		if diff, _ := res["diff"].(string); !strings.Contains(diff, "fix.txt") || strings.Contains(diff, "from-main.txt") {
			t.Errorf("diff should contain only agent's change, got:\n%s", diff)
		}
		if got := gitOut(t, remote, "rev-parse", "feat"); res["commit"] != got {
			t.Errorf("reported commit %v, branch at %s", res["commit"], got)
		}
		if gitOut(t, remote, "merge-base", mainTip, "feat") != mainTip {
			t.Fatalf("pushed feat does not include mainTip %s", mainTip)
		}
	})

	t.Run("rebases only agent commits when remote branch moves during round", func(t *testing.T) {
		p, remote, job := movedBranchJob(t, "other.txt", "theirs")
		defBranch := gitOut(t, remote, "symbolic-ref", "--short", "HEAD")
		if err := os.WriteFile(filepath.Join(remote, "from-main.txt"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "-A")
		gitOut(t, remote, "commit", "-q", "-m", "main moved ahead")
		mainTip := gitOut(t, remote, "rev-parse", defBranch)
		job.Target = defBranch
		job.MergeTarget = true

		run := newRun(time.Minute)
		o := p.execAgent(context.Background(), run, "agent", job)
		if o.State != "done" {
			t.Fatalf("outcome = %+v\n%s", o, run.out.text())
		}
		res, _ := o.Result.(map[string]any)
		if res["pushed"] != true || res["rebased"] != true {
			t.Fatalf("result = %v", res)
		}
		if commits, _ := res["commits"].([]string); len(commits) != 1 {
			t.Errorf("commits = %v, want only the agent's 1 commit", commits)
		}
		if files, _ := res["files"].([]string); !slices.Equal(files, []string{"made-by-claude.txt"}) {
			t.Errorf("files = %v, want [made-by-claude.txt] (excluding base merge files)", files)
		}
		if diff, _ := res["diff"].(string); !strings.Contains(diff, "made-by-claude.txt") || strings.Contains(diff, "from-main.txt") {
			t.Errorf("diff should contain only agent's change, got:\n%s", diff)
		}
		if got := gitOut(t, remote, "rev-parse", "feat"); res["commit"] != got {
			t.Errorf("reported commit %v, branch at %s", res["commit"], got)
		}
		for _, f := range []string{"made-by-claude.txt", "other.txt", "from-main.txt"} {
			if gitOut(t, remote, "cat-file", "-t", "feat:"+f) != "blob" {
				t.Errorf("%s missing on remote feat", f)
			}
		}
		if gitOut(t, remote, "merge-base", mainTip, "feat") != mainTip {
			t.Fatalf("rebased feat does not include mainTip %s", mainTip)
		}
	})

	t.Run("preserves pre-round Target commits when agent edits file added by Target and remote branch moves", func(t *testing.T) {
		// Agent edits from-main.txt (added by main in the pre-round merge) while
		// remote feat advances with an unrelated commit that lacks main.
		fakeCLI(t, "claude", `#!/bin/sh
cat > /dev/null
echo "edited by agent" >> from-main.txt
R="$MOVE_REMOTE"
blob=$(echo "theirs" | git -C "$R" hash-object -w --stdin)
tree=$( (git -C "$R" ls-tree feat | grep -v "	other.txt$"; printf '100644 blob %s\t%s\n' "$blob" "other.txt") | git -C "$R" mktree)
c=$(git -C "$R" -c user.name=t -c user.email=t@t commit-tree "$tree" -p feat -m "someone else pushed")
git -C "$R" update-ref refs/heads/feat "$c"
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"done","usage":{"input_tokens":1,"output_tokens":1}}'
`)
		remote := newGitRepo(t)
		gitOut(t, remote, "config", "receive.denyCurrentBranch", "ignore")
		defBranch := gitOut(t, remote, "symbolic-ref", "--short", "HEAD")
		gitOut(t, remote, "branch", "feat")
		if err := os.WriteFile(filepath.Join(remote, "from-main.txt"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "-A")
		gitOut(t, remote, "commit", "-q", "-m", "main added from-main.txt")
		mainTip := gitOut(t, remote, "rev-parse", defBranch)

		t.Setenv("MOVE_REMOTE", remote)
		passTestEnv(t, "MOVE_REMOTE")
		p := newTestProc(t)
		run := newRun(time.Minute)
		o := p.execAgent(context.Background(), run, "agent", agentJob{
			CLI: "claude", Prompt: "Edit from-main.txt.", Repo: remote,
			Base: "feat", Branch: "feat", Target: defBranch, MergeTarget: true,
			Push: true, CommitMessage: "Edit from-main",
		})
		if o.State != "done" {
			t.Fatalf("expected clean rebase preserving Target commits, got %+v\n%s", o, run.out.text())
		}
		if got := gitOut(t, remote, "show", "feat:from-main.txt"); got != "hello\nedited by agent" {
			t.Fatalf("feat:from-main.txt = %q", got)
		}
		if got := gitOut(t, remote, "show", "feat:other.txt"); got != "theirs" {
			t.Fatalf("feat:other.txt = %q", got)
		}
		if gitOut(t, remote, "merge-base", mainTip, "feat") != mainTip {
			t.Fatalf("rebased feat does not include mainTip %s", mainTip)
		}
	})

	t.Run("refuses to drop pre-round Target commits when moved branch tip conflicts with Target", func(t *testing.T) {
		// main adds helper.txt and edits shared.txt; agent adds use_helper.txt
		// depending on helper.txt; remote feat moves with a conflicting edit to
		// shared.txt. pushMoved must fail rather than pushing use_helper.txt
		// without helper.txt.
		fakeCLI(t, "claude", `#!/bin/sh
cat > /dev/null
test -f helper.txt || exit 42
echo "uses helper" > use_helper.txt
R="$MOVE_REMOTE"
blob=$(echo "feat-conflict" | git -C "$R" hash-object -w --stdin)
tree=$( (git -C "$R" ls-tree feat | grep -v "	shared.txt$"; printf '100644 blob %s\t%s\n' "$blob" "shared.txt") | git -C "$R" mktree)
c=$(git -C "$R" -c user.name=t -c user.email=t@t commit-tree "$tree" -p feat -m "conflicting push on feat")
git -C "$R" update-ref refs/heads/feat "$c"
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"done","usage":{"input_tokens":1,"output_tokens":1}}'
`)
		remote := newGitRepo(t)
		gitOut(t, remote, "config", "receive.denyCurrentBranch", "ignore")
		defBranch := gitOut(t, remote, "symbolic-ref", "--short", "HEAD")
		if err := os.WriteFile(filepath.Join(remote, "shared.txt"), []byte("base\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "-A")
		gitOut(t, remote, "commit", "-q", "-m", "add shared.txt")
		gitOut(t, remote, "branch", "feat")
		if err := os.WriteFile(filepath.Join(remote, "shared.txt"), []byte("main-conflict\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(remote, "helper.txt"), []byte("helper\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "-A")
		gitOut(t, remote, "commit", "-q", "-m", "main adds helper and edits shared")

		t.Setenv("MOVE_REMOTE", remote)
		passTestEnv(t, "MOVE_REMOTE")
		p := newTestProc(t)
		run := newRun(time.Minute)
		o := p.execAgent(context.Background(), run, "agent", agentJob{
			CLI: "claude", Prompt: "Add use_helper.txt.", Repo: remote,
			Base: "feat", Branch: "feat", Target: defBranch, MergeTarget: true,
			Push: true, CommitMessage: "Use helper",
		})
		if o.State != "failed" || !strings.Contains(o.Error, "cannot be cleanly merged onto the new tip") {
			t.Fatalf("expected pushMoved failure on Target/tip conflict, got %+v\n%s", o, run.out.text())
		}
		if got := gitOut(t, remote, "log", "-1", "--format=%s", "feat"); got != "conflicting push on feat" {
			t.Fatalf("remote feat was unexpectedly pushed without Target: tip=%q", got)
		}
	})

	t.Run("Target-only protected file in pre-round merge is not treated as an agent protected change", func(t *testing.T) {
		fakeCLI(t, "claude", `#!/bin/sh
cat > /dev/null
echo "agent fix" > fix.txt
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"done","usage":{"input_tokens":1,"output_tokens":1}}'
`)
		remote := newGitRepo(t)
		gitOut(t, remote, "config", "receive.denyCurrentBranch", "ignore")
		defBranch := gitOut(t, remote, "symbolic-ref", "--short", "HEAD")
		gitOut(t, remote, "branch", "feat")
		if err := os.MkdirAll(filepath.Join(remote, ".forgejo", "workflows"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(remote, ".forgejo", "workflows", "ci.yml"), []byte("name: ci\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "-A")
		gitOut(t, remote, "commit", "-q", "-m", "main updated workflow")

		p := newTestProc(t)
		run := newRun(time.Minute)
		o := p.execAgent(context.Background(), run, "agent", agentJob{
			CLI: "claude", Prompt: "Fix it.", Repo: remote,
			Base: "feat", Branch: "feat", Target: defBranch, MergeTarget: true,
			ProtectPaths: []string{".forgejo/**"},
			Push:         true, CommitMessage: "Apply fix",
		})
		if o.State != "done" {
			t.Fatalf("outcome = %+v\n%s", o, run.out.text())
		}
		res, _ := o.Result.(map[string]any)
		if res["pushed"] != true {
			t.Fatalf("expected push to succeed, got %v", res)
		}
		if _, held := res["held_files"]; held {
			t.Fatalf("Target-only protected file should not be held: %v", res)
		}
		if files, _ := res["files"].([]string); !slices.Equal(files, []string{"fix.txt"}) {
			t.Errorf("files = %v, want [fix.txt]", files)
		}
	})
}
