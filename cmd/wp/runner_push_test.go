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

// When preparePreRoundBase cleanly merges Target before the agent runs and the
// agent edits protected files, held_patch must always apply cleanly to the
// branch as the round leaves it on the forge — both when the agent only edited
// protected files (clean base merge pushed, held_patch contains only the
// agent's own edit) and when a conflicted protected-file resolution holds the
// entire round (held_all=true, nothing pushed, held_patch diffed from baseSHA).
func TestRoundPreRoundBaseMergeWithHeldProtectedFiles(t *testing.T) {
	t.Run("protected-only edit on pre-round merge pushes clean merge and held_patch applies in execPatch", func(t *testing.T) {
		fakeCLI(t, "claude", `#!/bin/sh
cat > /dev/null
printf 'v2\nagent-fix\n' > .forgejo/workflows/ci.yml
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"done","usage":{"input_tokens":1,"output_tokens":1}}'
`)
		remote := newGitRepo(t)
		gitOut(t, remote, "config", "receive.denyCurrentBranch", "ignore")
		defBranch := gitOut(t, remote, "symbolic-ref", "--short", "HEAD")
		if err := os.MkdirAll(filepath.Join(remote, ".forgejo", "workflows"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(remote, ".forgejo", "workflows", "ci.yml"), []byte("v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "-A")
		gitOut(t, remote, "commit", "-q", "-m", "add ci v1")
		gitOut(t, remote, "branch", "feat")

		if err := os.WriteFile(filepath.Join(remote, ".forgejo", "workflows", "ci.yml"), []byte("v2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "-A")
		gitOut(t, remote, "commit", "-q", "-m", "main updates ci to v2")
		mainTip := gitOut(t, remote, "rev-parse", defBranch)

		p := newTestProc(t)
		run := newRun(time.Minute)
		o := p.execAgent(context.Background(), run, "agent", agentJob{
			CLI: "claude", Prompt: "Fix workflow.", Repo: remote,
			Base: "feat", Branch: "feat", Target: defBranch, MergeTarget: true,
			ProtectPaths: []string{".forgejo/**"},
			Push:         true, CommitMessage: "Fix workflow",
		})
		if o.State != "done" {
			t.Fatalf("execAgent outcome = %+v\n%s", o, run.out.text())
		}
		res, _ := o.Result.(map[string]any)
		if res["pushed"] != true {
			t.Fatalf("expected clean pre-round merge pushed, result=%v", res)
		}
		patch, _ := res["held_patch"].(string)
		if patch == "" {
			t.Fatalf("expected held_patch, result=%v", res)
		}
		if strings.Contains(patch, "-v1") || !strings.Contains(patch, "+agent-fix") {
			t.Fatalf("held_patch should hold only agent's own edit on top of v2, got:\n%s", patch)
		}
		if got := gitOut(t, remote, "show", "feat:.forgejo/workflows/ci.yml"); got != "v2" {
			t.Fatalf("remote feat ci.yml before execPatch = %q, want v2", got)
		}

		// Feeding held_patch into execPatch must apply cleanly onto feat.
		po := p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{
			Repo: remote, Base: "feat", Branch: "feat", Target: defBranch,
			MergeTarget: true, Push: true, Patch: patch, CommitMessage: "Apply held workflow fix",
		})
		if po.State != "done" {
			t.Fatalf("execPatch failed: %+v\npatch:\n%s", po, patch)
		}
		if got := gitOut(t, remote, "show", "feat:.forgejo/workflows/ci.yml"); got != "v2\nagent-fix" {
			t.Fatalf("remote feat ci.yml after execPatch = %q, want v2\\nagent-fix", got)
		}
		if gitOut(t, remote, "merge-base", mainTip, "feat") != mainTip {
			t.Fatalf("feat does not contain mainTip %s after execPatch", mainTip)
		}
	})

	t.Run("conflicted protected resolution after pre-round merge diffs held_all patch from baseSHA", func(t *testing.T) {
		remote := newGitRepo(t)
		gitOut(t, remote, "config", "receive.denyCurrentBranch", "ignore")
		defBranch := gitOut(t, remote, "symbolic-ref", "--short", "HEAD")
		if err := os.MkdirAll(filepath.Join(remote, ".forgejo", "workflows"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(remote, ".forgejo", "workflows", "ci.yml"), []byte("line: v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "-A")
		gitOut(t, remote, "commit", "-q", "-m", "add ci v1")
		gitOut(t, remote, "checkout", "-q", "-b", "feat")
		if err := os.WriteFile(filepath.Join(remote, ".forgejo", "workflows", "ci.yml"), []byte("line: feat-v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "-A")
		gitOut(t, remote, "commit", "-q", "-m", "feat edits ci")
		featStart := gitOut(t, remote, "rev-parse", "feat")

		// Advance main on a disjoint file so preparePreRoundBase performs a clean merge (W).
		gitOut(t, remote, "checkout", "-q", defBranch)
		if err := os.WriteFile(filepath.Join(remote, "from_main.txt"), []byte("hello from main\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "-A")
		gitOut(t, remote, "commit", "-q", "-m", "main adds from_main.txt")

		// During the round, main moves again changing ci.yml (conflicting with
		// W's feat-v1), and the agent merges main with a non-union resolution.
		t.Setenv("MOVE_REMOTE", remote)
		t.Setenv("MOVE_DEF", defBranch)
		passTestEnv(t, "MOVE_REMOTE", "MOVE_DEF")
		fakeCLI(t, "claude", `#!/bin/sh
cat > /dev/null
(cd "$MOVE_REMOTE" && printf 'line: main-v3\n' > .forgejo/workflows/ci.yml && git -c user.name=a -c user.email=a@example.com commit -qam 'main v3')
git fetch -q origin "+refs/heads/$MOVE_DEF:refs/remotes/origin/$MOVE_DEF"
git -c user.name=a -c user.email=a@example.com merge -q --no-edit "refs/remotes/origin/$MOVE_DEF" || true
printf 'line: v3-custom\n' > .forgejo/workflows/ci.yml
git add .forgejo/workflows/ci.yml
git -c user.name=a -c user.email=a@example.com commit -q --no-edit
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"done","usage":{"input_tokens":1,"output_tokens":1}}'
`)

		p := newTestProc(t)
		run := newRun(time.Minute)
		o := p.execAgent(context.Background(), run, "agent", agentJob{
			CLI: "claude", Prompt: "Resolve conflict.", Repo: remote,
			Base: "feat", Branch: "feat", Target: defBranch, MergeTarget: true,
			ProtectPaths: []string{".forgejo/**"},
			Push:         true, CommitMessage: "Resolve",
		})
		if o.State != "done" {
			t.Fatalf("execAgent outcome = %+v\n%s", o, run.out.text())
		}
		res, _ := o.Result.(map[string]any)
		if res["pushed"] == true || res["held_all"] != true {
			t.Fatalf("expected pushed=false held_all=true, got %v", res)
		}
		if _, hasMerged := res["pre_round_merged"]; hasMerged {
			t.Errorf("pre_round_merged should be cleared when nothing is pushed: %v", res)
		}
		if got := gitOut(t, remote, "rev-parse", "feat"); got != featStart {
			t.Fatalf("remote feat moved despite held_all: %s != %s", got, featStart)
		}
		patch, _ := res["held_patch"].(string)
		if patch == "" {
			t.Fatalf("expected held_patch, got %v", res)
		}

		// Feeding held_patch into execPatch must apply cleanly onto baseSHA (featStart)
		// and preserve both from_main.txt (from baseSHA..workStartSHA) and ci.yml.
		po := p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{
			Repo: remote, Base: "feat", Branch: "feat", Target: defBranch,
			MergeTarget: true, Push: true, Patch: patch, CommitMessage: "Apply held all",
		})
		if po.State != "done" {
			t.Fatalf("execPatch failed on held_all patch: %+v\npatch:\n%s", po, patch)
		}
		if got := gitOut(t, remote, "show", "feat:.forgejo/workflows/ci.yml"); got != "line: v3-custom" {
			t.Fatalf("feat ci.yml after execPatch = %q, want line: v3-custom", got)
		}
		if got := gitOut(t, remote, "show", "feat:from_main.txt"); got != "hello from main" {
			t.Fatalf("feat from_main.txt after execPatch = %q, want hello from main", got)
		}
	})

	t.Run("protected-only edit on pre-round merge survives concurrent remote push via pushMoved", func(t *testing.T) {
		remote := newGitRepo(t)
		gitOut(t, remote, "config", "receive.denyCurrentBranch", "ignore")
		defBranch := gitOut(t, remote, "symbolic-ref", "--short", "HEAD")
		if err := os.MkdirAll(filepath.Join(remote, ".forgejo", "workflows"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(remote, ".forgejo", "workflows", "ci.yml"), []byte("v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "-A")
		gitOut(t, remote, "commit", "-q", "-m", "add ci v1")
		gitOut(t, remote, "branch", "feat")

		if err := os.WriteFile(filepath.Join(remote, ".forgejo", "workflows", "ci.yml"), []byte("v2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "-A")
		gitOut(t, remote, "commit", "-q", "-m", "main v2")
		mainTip := gitOut(t, remote, "rev-parse", defBranch)

		t.Setenv("MOVE_REMOTE", remote)
		passTestEnv(t, "MOVE_REMOTE")
		fakeCLI(t, "claude", `#!/bin/sh
cat > /dev/null
printf 'v2\nagent-fix\n' > .forgejo/workflows/ci.yml
R="$MOVE_REMOTE"
blob=$(echo "concurrent" | git -C "$R" hash-object -w --stdin)
tree=$( (git -C "$R" ls-tree feat | grep -v "	other.txt$"; printf '100644 blob %s\t%s\n' "$blob" "other.txt") | git -C "$R" mktree)
c=$(git -C "$R" -c user.name=t -c user.email=t@t commit-tree "$tree" -p feat -m "someone else pushed")
git -C "$R" update-ref refs/heads/feat "$c"
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"done","usage":{"input_tokens":1,"output_tokens":1}}'
`)

		p := newTestProc(t)
		run := newRun(time.Minute)
		o := p.execAgent(context.Background(), run, "agent", agentJob{
			CLI: "claude", Prompt: "Fix workflow.", Repo: remote,
			Base: "feat", Branch: "feat", Target: defBranch, MergeTarget: true,
			ProtectPaths: []string{".forgejo/**"},
			Push:         true, CommitMessage: "Fix workflow",
		})
		if o.State != "done" {
			t.Fatalf("execAgent outcome = %+v\n%s", o, run.out.text())
		}
		res, _ := o.Result.(map[string]any)
		if res["pushed"] != true || res["rebased"] != true {
			t.Fatalf("expected pushed=true rebased=true, got %v", res)
		}
		patch, _ := res["held_patch"].(string)
		po := p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{
			Repo: remote, Base: "feat", Branch: "feat", Target: defBranch,
			MergeTarget: true, Push: true, Patch: patch, CommitMessage: "Apply held workflow fix",
		})
		if po.State != "done" {
			t.Fatalf("execPatch after pushMoved failed: %+v\npatch:\n%s", po, patch)
		}
		if got := gitOut(t, remote, "show", "feat:.forgejo/workflows/ci.yml"); got != "v2\nagent-fix" {
			t.Fatalf("feat ci.yml = %q", got)
		}
		if got := gitOut(t, remote, "show", "feat:other.txt"); got != "concurrent" {
			t.Fatalf("feat other.txt = %q", got)
		}
		if gitOut(t, remote, "merge-base", mainTip, "feat") != mainTip {
			t.Fatalf("feat does not contain mainTip %s", mainTip)
		}
	})

	t.Run("protected-only edit on pre-round merge records remote tip when concurrent push already merged target", func(t *testing.T) {
		remote := newGitRepo(t)
		gitOut(t, remote, "config", "receive.denyCurrentBranch", "ignore")
		defBranch := gitOut(t, remote, "symbolic-ref", "--short", "HEAD")
		if err := os.MkdirAll(filepath.Join(remote, ".forgejo", "workflows"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(remote, ".forgejo", "workflows", "ci.yml"), []byte("v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "-A")
		gitOut(t, remote, "commit", "-q", "-m", "add ci v1")
		gitOut(t, remote, "checkout", "-q", "-b", "feat")
		if err := os.WriteFile(filepath.Join(remote, "feat.txt"), []byte("feat work\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "-A")
		gitOut(t, remote, "commit", "-q", "-m", "feat commit")
		gitOut(t, remote, "checkout", "-q", defBranch)

		if err := os.WriteFile(filepath.Join(remote, ".forgejo", "workflows", "ci.yml"), []byte("v2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "-A")
		gitOut(t, remote, "commit", "-q", "-m", "main v2")
		mainTip := gitOut(t, remote, "rev-parse", defBranch)

		t.Setenv("MOVE_REMOTE", remote)
		t.Setenv("MOVE_DEF", defBranch)
		passTestEnv(t, "MOVE_REMOTE", "MOVE_DEF")
		// Concurrent remote push merges defBranch (mainTip) into feat so remote
		// tip diverges from the runner's pre-round merge while already
		// containing targetParent (pushMoved hits errOnBranch).
		fakeCLI(t, "claude", `#!/bin/sh
cat > /dev/null
printf 'v2\nagent-fix\n' > .forgejo/workflows/ci.yml
R="$MOVE_REMOTE"
(cd "$R" && git checkout -q feat && git -c user.name=other -c user.email=other@example.com merge -q -m "concurrent merge main into feat" "$MOVE_DEF" && git checkout -q "$MOVE_DEF")
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"done","usage":{"input_tokens":1,"output_tokens":1}}'
`)

		p := newTestProc(t)
		run := newRun(time.Minute)
		o := p.execAgent(context.Background(), run, "agent", agentJob{
			CLI: "claude", Prompt: "Fix workflow.", Repo: remote,
			Base: "feat", Branch: "feat", Target: defBranch, MergeTarget: true,
			ProtectPaths: []string{".forgejo/**"},
			Push:         true, CommitMessage: "Fix workflow",
		})
		if o.State != "done" {
			t.Fatalf("execAgent outcome = %+v\n%s", o, run.out.text())
		}
		remoteTip := gitOut(t, remote, "rev-parse", "feat")
		res, _ := o.Result.(map[string]any)
		if res["pushed"] == true {
			t.Fatalf("expected pushed unset on errOnBranch, got %v", res)
		}
		if got, _ := res["commit"].(string); got != remoteTip {
			t.Fatalf("result[commit] = %q, want remoteTip %q (result=%v)", got, remoteTip, res)
		}
		patch, _ := res["held_patch"].(string)
		if patch == "" || !strings.Contains(patch, "+agent-fix") {
			t.Fatalf("expected held_patch with +agent-fix, got %q", patch)
		}
		po := p.execAgent(context.Background(), newRun(time.Minute), "agent", agentJob{
			Repo: remote, Base: "feat", Branch: "feat", Target: defBranch,
			MergeTarget: true, Push: true, Patch: patch, CommitMessage: "Apply held workflow fix",
		})
		if po.State != "done" {
			t.Fatalf("execPatch after errOnBranch failed: %+v\npatch:\n%s", po, patch)
		}
		if got := gitOut(t, remote, "show", "feat:.forgejo/workflows/ci.yml"); got != "v2\nagent-fix" {
			t.Fatalf("feat ci.yml = %q, want v2\\nagent-fix", got)
		}
		if gitOut(t, remote, "merge-base", mainTip, "feat") != mainTip {
			t.Fatalf("feat does not contain mainTip %s", mainTip)
		}
	})

	t.Run("timed-out round clears held_patch when pushMoved rejects held protected edit", func(t *testing.T) {
		remote := newGitRepo(t)
		gitOut(t, remote, "config", "receive.denyCurrentBranch", "ignore")
		defBranch := gitOut(t, remote, "symbolic-ref", "--short", "HEAD")
		if err := os.MkdirAll(filepath.Join(remote, ".forgejo", "workflows"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(remote, ".forgejo", "workflows", "ci.yml"), []byte("v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "-A")
		gitOut(t, remote, "commit", "-q", "-m", "add ci v1")
		gitOut(t, remote, "branch", "feat")

		if err := os.WriteFile(filepath.Join(remote, ".forgejo", "workflows", "ci.yml"), []byte("v2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "-A")
		gitOut(t, remote, "commit", "-q", "-m", "main v2")

		t.Setenv("MOVE_REMOTE", remote)
		t.Setenv("MOVE_DEF", defBranch)
		passTestEnv(t, "MOVE_REMOTE", "MOVE_DEF")
		// Agent commits a protected-file edit on top of the clean pre-round
		// merge, a concurrent remote push merges defBranch and edits the same
		// protected file differently so pushMoved fails git apply --check, and
		// the agent then hangs until timeout triggers salvage -> deliver.
		fakeCLI(t, "claude", `#!/bin/sh
cat > /dev/null
printf 'v2\nagent-fix\n' > .forgejo/workflows/ci.yml
git add .forgejo/workflows/ci.yml
git -c user.name=a -c user.email=a@example.com commit -q -m "agent edits ci"
R="$MOVE_REMOTE"
(cd "$R" && git checkout -q feat && git -c user.name=t -c user.email=t@t merge -q --no-edit "$MOVE_DEF" && printf 'conflict-on-remote\n' > .forgejo/workflows/ci.yml && git -c user.name=t -c user.email=t@t commit -qam "concurrent ci edit" && git checkout -q "$MOVE_DEF")
sleep 60
`)

		p := newTestProc(t)
		run := newRun(4 * time.Second)
		o := p.execAgent(context.Background(), run, "agent", agentJob{
			CLI: "claude", Prompt: "Fix workflow.", Repo: remote,
			Base: "feat", Branch: "feat", Target: defBranch, MergeTarget: true,
			ProtectPaths: []string{".forgejo/**"},
			Push:         true, KeepOnTimeout: true, CommitMessage: "Fix workflow",
		})
		if o.State != "failed" || !strings.Contains(o.Error, "timed out") {
			t.Fatalf("execAgent outcome = %+v\n%s", o, run.out.text())
		}
		res, _ := o.Result.(map[string]any)
		if res["timed_out"] != true {
			t.Fatalf("expected timed_out=true, got %v", res)
		}
		for _, k := range []string{"held_patch", "held_files", "held_all", "held_merge", "commit", "pre_round_merged"} {
			if _, ok := res[k]; ok {
				t.Errorf("failed salvage push left %q in result: %v", k, res[k])
			}
		}
	})
}
