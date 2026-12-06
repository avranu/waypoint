package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// WP-2219: On a dependency-update PR where uv.lock is explicitly exempted in
// ProtectPaths, the runner allows pushing pyproject.toml + uv.lock when
// `uv lock --check` passes, refuses the push when `uv lock --check` fails,
// and still holds CI workflow edits.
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

	t.Run("uv lock --check failure refuses push", func(t *testing.T) {
		fakeCLI(t, "uv", "#!/bin/sh\necho 'The lockfile at uv.lock needs to be updated' >&2\nexit 1\n")
		fakeCLI(t, "claude", "#!/bin/sh\ncat > /dev/null\necho 'version = 1\n# drifted' > uv.lock\ngit add uv.lock && git -c user.name=a -c user.email=a@example.com commit -qm 'Hand-edit uv.lock'\n"+done)
		remote := setup(t)
		p := newTestProc(t)
		job := agentJob{CLI: "claude", Prompt: "fix", Repo: remote, Base: "renovate/deps", Branch: "renovate/deps",
			Push: true, Permission: "edit_run", CommitMessage: "Fix", ProtectPaths: protectWithUVExempt}
		o := p.execAgent(context.Background(), newRun(time.Minute), "agent", job)
		if o.State != "failed" || !strings.Contains(o.Error, "lockfile check failed for uv.lock") {
			t.Fatalf("expected lockfile check failure, got state=%q err=%q", o.State, o.Error)
		}
		if got := gitOut(t, remote, "show", "renovate/deps:uv.lock"); strings.Contains(got, "# drifted") {
			t.Errorf("drifted uv.lock was pushed to remote:\n%s", got)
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

func TestVerifyExemptLockfilesFormats(t *testing.T) {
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
	globs := []string{"**/package-lock.json", "**/pnpm-lock.yaml", "**/go.sum", "!web/package-lock.json", "!pnpm-lock.yaml", "!go.sum"}

	write("web/package-lock.json", `{"lockfileVersion": 3, "packages": {}}`)
	write("pnpm-lock.yaml", "lockfileVersion: '9.0'\n")
	write("go.sum", "example.com/a v1.0.0 h1:abc=\n")
	if err := verifyExemptLockfiles(context.Background(), nil, dir, nil, globs, []string{"web/package-lock.json", "pnpm-lock.yaml", "go.sum"}); err != nil {
		t.Fatalf("valid lockfiles failed: %v", err)
	}

	write("web/package-lock.json", `{not json`)
	if err := verifyExemptLockfiles(context.Background(), nil, dir, nil, globs, []string{"web/package-lock.json"}); err == nil {
		t.Error("invalid package-lock.json passed")
	}

	write("go.sum", "not-a-valid-gosum-line\n")
	if err := verifyExemptLockfiles(context.Background(), nil, dir, nil, globs, []string{"go.sum"}); err == nil {
		t.Error("malformed go.sum passed")
	}
}
