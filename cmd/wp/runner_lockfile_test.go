package main

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// WP-2219: On a dependency-update PR where uv.lock is explicitly exempted in
// ProtectPaths, the runner allows pushing pyproject.toml + uv.lock when
// `uv lock --check` passes, holds uv.lock like any protected file when it
// fails (review c8366), and still holds CI workflow edits.
func TestAgentJobDepUpdateLockfileAllowedAndVerified(t *testing.T) {
	done := `printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"done"}'` + "\n"
	setup := func(t *testing.T) string {
		t.Helper()
		remote := newGitRepo(t)
		gitOut(t, remote, "config", "receive.denyCurrentBranch", "ignore")
		main := strings.TrimSpace(gitOut(t, remote, "symbolic-ref", "--short", "HEAD"))
		gitOut(t, remote, "checkout", "-q", "-b", "renovate/deps")
		if err := os.WriteFile(filepath.Join(remote, "pyproject.toml"), []byte("[project]\ndependencies = ['httpx==0.27.0']\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(remote, "uv.lock"), []byte("version = 1\n# old\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "-A")
		gitOut(t, remote, "commit", "-q", "-m", "Update dep")
		gitOut(t, remote, "checkout", "-q", main)
		return remote
	}

	protectWithUVExempt := []string{".github/**", "**/uv.lock", "**/package-lock.json", "!uv.lock"}

	t.Run("uv lock --check passes and lockfile pushes without hold", func(t *testing.T) {
		fakeCLI(t, "uv", "#!/bin/sh\nif [ \"$1\" = \"lock\" ] && [ \"$2\" = \"--check\" ]; then exit 0; fi\nexit 1\n")
		fakeCLI(t, "claude", "#!/bin/sh\ncat > /dev/null\necho 'version = 1\n# regenerated' > uv.lock\ngit add uv.lock && git -c user.name=a -c user.email=a@example.com commit -qm 'Regenerate uv.lock'\n"+done)
		remote := setup(t)
		p := newTestProc(t)
		job := agentJob{CLI: "claude", Prompt: "fix", Repo: remote, Base: "renovate/deps", Branch: "renovate/deps",
			Push: true, Permission: "edit_run", CommitMessage: "Fix", ProtectPaths: protectWithUVExempt}
		o := p.execAgent(context.Background(), newRun(time.Minute), "agent", job)
		if o.State != "done" {
			t.Fatalf("job failed: %+v", o)
		}
		res := resultOf(o)
		if pushed, _ := res["pushed"].(bool); !pushed {
			t.Fatalf("expected uv.lock to push: %+v", res)
		}
		if _, held := res["held_patch"]; held {
			t.Fatalf("expected uv.lock not to be held: %+v", res)
		}
		if got := gitOut(t, remote, "show", "renovate/deps:uv.lock"); !strings.Contains(got, "# regenerated") {
			t.Errorf("remote uv.lock = %q, want regenerated content", got)
		}
	})

	t.Run("uv lock --check failure holds the lockfile", func(t *testing.T) {
		fakeCLI(t, "uv", "#!/bin/sh\necho 'The lockfile at uv.lock needs to be updated' >&2\nexit 1\n")
		fakeCLI(t, "claude", "#!/bin/sh\ncat > /dev/null\necho 'version = 1\n# drifted' > uv.lock\ngit add uv.lock && git -c user.name=a -c user.email=a@example.com commit -qm 'Hand-edit uv.lock'\n"+done)
		remote := setup(t)
		p := newTestProc(t)
		job := agentJob{CLI: "claude", Prompt: "fix", Repo: remote, Base: "renovate/deps", Branch: "renovate/deps",
			Push: true, Permission: "edit_run", CommitMessage: "Fix", ProtectPaths: protectWithUVExempt}
		o := p.execAgent(context.Background(), newRun(time.Minute), "agent", job)
		if o.State != "done" {
			t.Fatalf("job failed: %+v", o)
		}
		res := resultOf(o)
		if _, held := res["held_patch"]; !held {
			t.Fatalf("expected the unverified uv.lock to be held: %+v", res)
		}
		if got := fmt.Sprint(res["unverified_lockfiles"]); got != "[uv.lock]" {
			t.Errorf("unverified_lockfiles = %v, want [uv.lock]", res["unverified_lockfiles"])
		}
		if failed, _ := res["failed_lockfiles"].(map[string]string); failed["uv.lock"] == "" {
			t.Errorf("failed_lockfiles = %v, want uv.lock in it", res["failed_lockfiles"])
		}
		if got := gitOut(t, remote, "show", "renovate/deps:uv.lock"); strings.Contains(got, "# drifted") {
			t.Errorf("drifted uv.lock was pushed to remote:\n%s", got)
		}
	})

	// Audit 3094.2: deleting an exempted lockfile is no regeneration.
	t.Run("a deleted lockfile is held, not pushed", func(t *testing.T) {
		fakeCLI(t, "uv", "#!/bin/sh\nexit 0\n")
		fakeCLI(t, "claude", "#!/bin/sh\ncat > /dev/null\ngit rm -q uv.lock && git -c user.name=a -c user.email=a@example.com commit -qm 'Drop uv.lock'\n"+done)
		remote := setup(t)
		// The default branch has a uv.lock too, so the deletion isn't the base's.
		if err := os.WriteFile(filepath.Join(remote, "uv.lock"), []byte("version = 1\n# main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitOut(t, remote, "add", "uv.lock")
		gitOut(t, remote, "commit", "-q", "-m", "Lock on main")
		p := newTestProc(t)
		job := agentJob{CLI: "claude", Prompt: "fix", Repo: remote, Base: "renovate/deps", Branch: "renovate/deps",
			Push: true, Permission: "edit_run", CommitMessage: "Fix", ProtectPaths: protectWithUVExempt}
		o := p.execAgent(context.Background(), newRun(time.Minute), "agent", job)
		if o.State != "done" {
			t.Fatalf("job failed: %+v", o)
		}
		res := resultOf(o)
		if _, held := res["held_patch"]; !held {
			t.Fatalf("expected the deletion of uv.lock to be held: %+v", res)
		}
		if failed, _ := res["failed_lockfiles"].(map[string]string); failed["uv.lock"] == "" {
			t.Errorf("failed_lockfiles = %v, want uv.lock in it", res["failed_lockfiles"])
		}
		if got := gitOut(t, remote, "show", "renovate/deps:uv.lock"); !strings.Contains(got, "# old") {
			t.Errorf("uv.lock was deleted on the remote: %q", got)
		}
	})

	t.Run("CI workflow remains protected alongside exempted uv.lock", func(t *testing.T) {
		fakeCLI(t, "uv", "#!/bin/sh\nexit 0\n")
		fakeCLI(t, "claude", "#!/bin/sh\ncat > /dev/null\nmkdir -p .github/workflows\necho 'on: push' > .github/workflows/ci.yml\necho 'version = 1\n# ok' > uv.lock\ngit add -A && git -c user.name=a -c user.email=a@example.com commit -qm 'Both'\n"+done)
		remote := setup(t)
		p := newTestProc(t)
		job := agentJob{CLI: "claude", Prompt: "fix", Repo: remote, Base: "renovate/deps", Branch: "renovate/deps",
			Push: true, Permission: "edit_run", CommitMessage: "Fix", ProtectPaths: protectWithUVExempt}
		o := p.execAgent(context.Background(), newRun(time.Minute), "agent", job)
		if o.State != "done" {
			t.Fatalf("job failed: %+v", o)
		}
		res := resultOf(o)
		if _, held := res["held_patch"]; !held {
			t.Fatalf("expected .github/workflows/ci.yml to be held: %+v", res)
		}
		if got := gitOut(t, remote, "show", "renovate/deps:uv.lock"); !strings.Contains(got, "# ok") {
			t.Errorf("uv.lock should have pushed while CI file was held: %q", got)
		}
	})
}

// Review c8366: an exempted lockfile is verified only by its package
// manager's own check. One with no such check (package-lock.json,
// pnpm-lock.yaml), or whose tool is missing, stays unverified; one whose
// check fails, or that the round deleted (audit 3094.2), is also reported
// as failed (review c8378).
func TestUnverifiedLockfiles(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	globs := []string{"**/package-lock.json", "**/pnpm-lock.yaml", "**/Cargo.lock", "**/uv.lock", "!web/package-lock.json", "!pnpm-lock.yaml", "!Cargo.lock", "!my app/uv.lock", "!py/uv.lock"}
	write("web/package-lock.json", `{"lockfileVersion": 3, "packages": {}}`)
	write("pnpm-lock.yaml", "lockfileVersion: '9.0'\n")
	write("Cargo.lock", "version = 3\n")
	write("my app/uv.lock", "version = 1\n")
	fakeCLI(t, "uv", "#!/bin/sh\nexit 0\n")
	fakeCLI(t, "cargo", "#!/bin/sh\necho 'the lock file needs to be updated' >&2\nexit 101\n")
	// py/uv.lock is exempt and listed, but the round deleted it.
	files := []string{"web/package-lock.json", "pnpm-lock.yaml", "Cargo.lock", "my app/uv.lock", "gone/uv.lock", "py/uv.lock"}
	got := unverifiedLockfiles(context.Background(), nil, dir, nil, globs, files)
	want := []string{"web/package-lock.json", "pnpm-lock.yaml", "Cargo.lock", "py/uv.lock"}
	if !slices.Equal(got.Unverified, want) {
		t.Fatalf("unverified = %v, want %v", got.Unverified, want)
	}
	failed := slices.Sorted(maps.Keys(got.Failed))
	if !slices.Equal(failed, []string{"Cargo.lock", "py/uv.lock"}) {
		t.Fatalf("failed = %v, want [Cargo.lock py/uv.lock]", got.Failed)
	}
	if !strings.Contains(got.Failed["Cargo.lock"], "the lock file needs to be updated") || !strings.Contains(got.Failed["py/uv.lock"], "deleted") {
		t.Errorf("failed reasons = %v", got.Failed)
	}
	t.Setenv("PATH", t.TempDir())
	if got := unverifiedLockfiles(context.Background(), nil, dir, nil, globs, []string{"my app/uv.lock"}); !slices.Equal(got.Unverified, []string{"my app/uv.lock"}) || len(got.Failed) != 0 {
		t.Errorf("with no uv installed, verdicts = %+v, want my app/uv.lock unverified, not failed", got)
	}
}

// Audit 3094.1: go.sum is checked against go.mod with the real go command.
// A go.sum with a line go.mod doesn't need passes `go mod verify` (which
// only checks the module cache against go.sum's hashes) but is held.
func TestUnverifiedGoSum(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go isn't installed")
	}
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOTOOLCHAIN", "local")
	t.Setenv("GOFLAGS", "")
	dir := t.TempDir()
	mod := filepath.Join(dir, "mod")
	if err := os.MkdirAll(mod, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"go.mod": "module example.com/y\n\ngo 1.21\n",
		"y.go":   "package y\n",
		"go.sum": "",
	} {
		if err := os.WriteFile(filepath.Join(mod, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	globs := []string{"**/go.sum", "!mod/go.sum"}
	if got := unverifiedLockfiles(context.Background(), nil, dir, nil, globs, []string{"mod/go.sum"}); len(got.Unverified) != 0 {
		t.Fatalf("tidy go.sum held: %+v", got)
	}
	stale := "golang.org/x/text v0.3.0 h1:g61tztE5qeGQ89tm6NTjjM9VPIm088od1l6aSorWRWg=\n"
	if err := os.WriteFile(filepath.Join(mod, "go.sum"), []byte(stale), 0o644); err != nil {
		t.Fatal(err)
	}
	verify := exec.Command(goBin, "mod", "verify")
	verify.Dir = mod
	if out, err := verify.CombinedOutput(); err != nil {
		t.Fatalf("go mod verify should pass the drifted go.sum (that is the bug): %v %s", err, out)
	}
	got := unverifiedLockfiles(context.Background(), nil, dir, nil, globs, []string{"mod/go.sum"})
	if !slices.Equal(got.Unverified, []string{"mod/go.sum"}) || got.Failed["mod/go.sum"] == "" {
		t.Fatalf("drifted go.sum verdicts = %+v, want it failed", got)
	}
}
