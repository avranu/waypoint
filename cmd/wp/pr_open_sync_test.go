package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// syncBaseBeforePush fetches and cleanly merges the target base branch into
// HEAD before pushing when HEAD is behind, without disturbing dirty tracked
// files, in-progress merges, or conflicting branches.
func TestSyncBaseBeforePush(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, k := range []string{"GIT_AUTHOR", "GIT_COMMITTER"} {
		t.Setenv(k+"_NAME", "T")
		t.Setenv(k+"_EMAIL", "t@example.com")
	}
	write := func(t *testing.T, dir, name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		sh(t, dir, "add", name)
		sh(t, dir, "commit", "-q", "-m", "change "+name)
	}
	setup := func(t *testing.T) (dir string, bare string) {
		t.Helper()
		bare = filepath.Join(t.TempDir(), "origin.git")
		sh(t, "", "init", "-q", "--bare", bare)
		dir = gitRepo(t, bare)
		sh(t, dir, "checkout", "-q", "-b", "main")
		write(t, dir, "base.txt", "one\n")
		sh(t, dir, "push", "-q", "origin", "main")
		sh(t, dir, "checkout", "-q", "-b", "feat")
		write(t, dir, "feat.txt", "feat\n")
		// Advance main on origin via a second clone so local origin/main is stale too.
		other := gitRepo(t, bare)
		sh(t, other, "fetch", "-q", "origin", "main")
		sh(t, other, "checkout", "-q", "-b", "main", "origin/main")
		write(t, other, "upstream.txt", "from main\n")
		sh(t, other, "push", "-q", "origin", "main")
		t.Chdir(dir)
		return dir, bare
	}

	t.Run("cleanly merges behind base after fetching", func(t *testing.T) {
		dir, _ := setup(t)
		var errb strings.Builder
		merged := (&cli{err: &errb}).syncBaseBeforePush("origin/main")
		if !merged {
			t.Fatalf("expected clean merge, err=%q", errb.String())
		}
		if !strings.Contains(errb.String(), "Merged origin/main in") {
			t.Errorf("unexpected output: %q", errb.String())
		}
		if _, err := localGit("merge-base", "--is-ancestor", "origin/main", "HEAD"); err != nil {
			t.Fatalf("origin/main is not an ancestor of HEAD after merge: %v", err)
		}
		if b, err := os.ReadFile(filepath.Join(dir, "upstream.txt")); err != nil || string(b) != "from main\n" {
			t.Fatalf("upstream.txt missing after merge: %q, %v", b, err)
		}
	})

	t.Run("up to date is a no-op", func(t *testing.T) {
		setup(t)
		var errb strings.Builder
		(&cli{err: &errb}).syncBaseBeforePush("origin/main")
		head, _ := localGit("rev-parse", "HEAD")
		errb.Reset()
		if merged := (&cli{err: &errb}).syncBaseBeforePush("origin/main"); merged {
			t.Fatalf("expected no-op when already up to date, err=%q", errb.String())
		}
		if now, _ := localGit("rev-parse", "HEAD"); now != head || errb.Len() != 0 {
			t.Fatalf("HEAD moved %s -> %s or printed %q", head, now, errb.String())
		}
	})

	t.Run("conflict leaves HEAD and worktree untouched with notice", func(t *testing.T) {
		dir, bare := setup(t)
		write(t, dir, "base.txt", "feat-side\n")
		other := gitRepo(t, bare)
		sh(t, other, "fetch", "-q", "origin", "main")
		sh(t, other, "checkout", "-q", "-b", "main", "origin/main")
		write(t, other, "base.txt", "main-side\n")
		sh(t, other, "push", "-q", "origin", "main")
		t.Chdir(dir)

		head, _ := localGit("rev-parse", "HEAD")
		var errb strings.Builder
		if merged := (&cli{err: &errb}).syncBaseBeforePush("origin/main"); merged {
			t.Fatalf("expected false on conflict")
		}
		if now, _ := localGit("rev-parse", "HEAD"); now != head {
			t.Fatalf("HEAD moved on conflict: %s -> %s", head, now)
		}
		if _, err := localGit("rev-parse", "-q", "--verify", "MERGE_HEAD"); err == nil {
			t.Fatal("left MERGE_HEAD behind on conflict")
		}
		if !strings.Contains(errb.String(), "with conflicts; skipping automatic merge") {
			t.Errorf("expected conflict notice, got %q", errb.String())
		}
	})

	t.Run("dirty tracked working tree skips automatic merge", func(t *testing.T) {
		dir, _ := setup(t)
		if err := os.WriteFile(filepath.Join(dir, "feat.txt"), []byte("uncommitted\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		head, _ := localGit("rev-parse", "HEAD")
		var errb strings.Builder
		if merged := (&cli{err: &errb}).syncBaseBeforePush("origin/main"); merged {
			t.Fatal("expected skip with dirty tracked file")
		}
		if now, _ := localGit("rev-parse", "HEAD"); now != head {
			t.Fatalf("HEAD moved with dirty tracked file: %s -> %s", head, now)
		}
	})
}
