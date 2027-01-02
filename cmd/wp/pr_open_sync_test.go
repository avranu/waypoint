package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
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
		merged, err := (&cli{err: &errb}).syncBaseBeforePush("origin/main")
		if err != nil || !merged {
			t.Fatalf("expected clean merge, merged=%v err=%v stderr=%q", merged, err, errb.String())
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
		if _, err := (&cli{err: &errb}).syncBaseBeforePush("origin/main"); err != nil {
			t.Fatal(err)
		}
		head, _ := localGit("rev-parse", "HEAD")
		errb.Reset()
		if merged, err := (&cli{err: &errb}).syncBaseBeforePush("origin/main"); err != nil || merged {
			t.Fatalf("expected no-op when already up to date, merged=%v err=%v stderr=%q", merged, err, errb.String())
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
		if merged, err := (&cli{err: &errb}).syncBaseBeforePush("origin/main"); err != nil || merged {
			t.Fatalf("expected false, nil on conflict; got merged=%v err=%v", merged, err)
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
		if merged, err := (&cli{err: &errb}).syncBaseBeforePush("origin/main"); err != nil || merged {
			t.Fatalf("expected skip with dirty tracked file, merged=%v err=%v", merged, err)
		}
		if now, _ := localGit("rev-parse", "HEAD"); now != head {
			t.Fatalf("HEAD moved with dirty tracked file: %s -> %s", head, now)
		}
	})

	t.Run("failed fetch skips merging stale local origin ref quietly", func(t *testing.T) {
		dir, _ := setup(t)
		// Fetch once so local origin/main is ahead of HEAD, then break the origin remote.
		sh(t, dir, "fetch", "-q", "origin", "main")
		sh(t, dir, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "missing.git"))
		head, _ := localGit("rev-parse", "HEAD")
		var errb strings.Builder
		merged, err := (&cli{err: &errb}).syncBaseBeforePush("origin/main")
		if err != nil || merged {
			t.Fatalf("expected skip on failed fetch, merged=%v err=%v stderr=%q", merged, err, errb.String())
		}
		if now, _ := localGit("rev-parse", "HEAD"); now != head {
			t.Fatalf("HEAD moved despite failed fetch: %s -> %s", head, now)
		}
		if errb.Len() != 0 {
			t.Errorf("expected quiet skip on failed fetch (so pushInsteadOf/unreachable fetch URLs don't pollute output), got %q", errb.String())
		}
	})

	t.Run("local-only non-origin target ref is never merged", func(t *testing.T) {
		dir, _ := setup(t)
		sh(t, dir, "checkout", "-q", "-b", "local-base", "main")
		write(t, dir, "local_secret.txt", "only-local\n")
		sh(t, dir, "checkout", "-q", "feat")
		head, _ := localGit("rev-parse", "HEAD")
		var errb strings.Builder
		merged, err := (&cli{err: &errb}).syncBaseBeforePush("local-base")
		if err != nil || merged {
			t.Fatalf("expected no-op for local-only ref, merged=%v err=%v stderr=%q", merged, err, errb.String())
		}
		if now, _ := localGit("rev-parse", "HEAD"); now != head {
			t.Fatalf("HEAD moved on local-only ref: %s -> %s", head, now)
		}
	})

	t.Run("failed merge abort returns error so openPR refuses to push", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("shell wrapper test is unix-only")
		}
		realGit, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		dir, bare := setup(t)
		write(t, dir, "base.txt", "feat-side\n")
		other := gitRepo(t, bare)
		sh(t, other, "fetch", "-q", "origin", "main")
		sh(t, other, "checkout", "-q", "-b", "main", "origin/main")
		write(t, other, "base.txt", "main-side\n")
		sh(t, other, "push", "-q", "origin", "main")
		t.Chdir(dir)

		// Wrap git so merge-tree reports unsupported (exit 129) and merge --abort fails.
		fakeBin := t.TempDir()
		script := "#!/bin/sh\n" +
			"if [ \"$1\" = \"merge-tree\" ]; then exit 129; fi\n" +
			"if [ \"$1\" = \"merge\" ] && [ \"$2\" = \"--abort\" ]; then echo 'abort refused' >&2; exit 1; fi\n" +
			"exec " + realGit + " \"$@\"\n"
		if err := os.WriteFile(filepath.Join(fakeBin, "git"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", fakeBin+":"+os.Getenv("PATH"))

		var errb strings.Builder
		merged, serr := (&cli{err: &errb}).syncBaseBeforePush("origin/main")
		if merged || serr == nil || !strings.Contains(serr.Error(), "could not be aborted cleanly") {
			t.Fatalf("expected error on failed abort, merged=%v err=%v stderr=%q", merged, serr, errb.String())
		}
	})
}

// openPR must not auto-merge base and move HEAD when HEAD is already pushed to
// origin/<branch> or when server preflight reports skip_base_sync (e.g. a
// direct post-review `wp ship` without new commits), and must never merge an
// unpushed local-only --base branch carrying secrets into HEAD before push.
func TestOpenPRBaseSyncGuards(t *testing.T) {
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
	makeFakeServer := func(t *testing.T, skipBaseSync bool) (*httptest.Server, *map[string]any) {
		t.Helper()
		var lastOpen map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/projects/by-repo"):
				_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 1, "key": "WP", "name": "Waypoint"}})
			case r.Method == http.MethodGet && (r.URL.Path == "/api/v1/projects" || r.URL.Path == "/api/v1/projects/WP"):
				if r.URL.Path == "/api/v1/projects" {
					_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 1, "key": "WP", "name": "Waypoint", "matched_by": "project"}})
				} else {
					_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "key": "WP", "name": "Waypoint"})
				}
			case strings.HasSuffix(r.URL.Path, "/pulls/base-sync"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"skip_base_sync": skipBaseSync,
				})
			case strings.HasSuffix(r.URL.Path, "/pulls/preflight"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"blocked":        false,
					"skip_base_sync": skipBaseSync,
					"results":        []map[string]any{{"check": "secrets", "mode": "block", "verdict": "pass"}},
				})
			case strings.HasSuffix(r.URL.Path, "/pulls"):
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				lastOpen = body
				_ = json.NewEncoder(w).Encode(map[string]any{
					"pull": map[string]any{"repo": "me/app", "number": 1, "title": "t", "url": "https://git.example/me/app/pulls/1", "state": "open"},
				})
			case strings.Contains(r.URL.Path, "/test-evidence"):
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)
		return srv, &lastOpen
	}
	newOpenFlags := func(baseFlag string) prOpenFlags {
		empty := ""
		fFalse := false
		repo := "me/app"
		title := "Fix it"
		body := "body"
		proj := "WP"
		return prOpenFlags{
			sf:             scopeFlags{project: &proj, all: &fFalse},
			title:          &title,
			body:           &body,
			file:           &empty,
			issue:          &empty,
			repo:           &repo,
			base:           &baseFlag,
			check:          &empty,
			draft:          &fFalse,
			ready:          &fFalse,
			noPush:         &fFalse,
			urgent:         &fFalse,
			allowDuplicate: &fFalse,
			review:         &fFalse,
			pr:             &fFalse,
			force:          &fFalse,
			skipReview:     &empty,
			skipGiven:      &fFalse,
		}
	}

	newTestCLI := func(t *testing.T, srvURL string) (*cli, *strings.Builder) {
		t.Helper()
		t.Setenv("WAYPOINT_SERVER", srvURL)
		t.Setenv("WAYPOINT_TOKEN", "tok")
		t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
		var outb, errb strings.Builder
		c, err := newCLI(&outb, &errb)
		if err != nil {
			t.Fatalf("newCLI: %v", err)
		}
		return c, &errb
	}

	t.Run("skips base sync on direct post-review ship when HEAD is already pushed", func(t *testing.T) {
		bare := filepath.Join(t.TempDir(), "origin.git")
		sh(t, "", "init", "-q", "--bare", bare)
		dir := gitRepo(t, bare)
		sh(t, dir, "checkout", "-q", "-b", "main")
		write(t, dir, "base.txt", "one\n")
		sh(t, dir, "push", "-q", "origin", "main")
		sh(t, dir, "checkout", "-q", "-b", "feat")
		write(t, dir, "feat.txt", "feat\n")
		// Simulate first wp ship pushing H1 before review holds.
		sh(t, dir, "push", "-q", "--set-upstream", "origin", "feat")
		h1 := gitOut(t, dir, "rev-parse", "HEAD")

		// Advance origin/main while review ran.
		other := gitRepo(t, bare)
		sh(t, other, "fetch", "-q", "origin", "main")
		sh(t, other, "checkout", "-q", "-b", "main", "origin/main")
		write(t, other, "upstream.txt", "new main commit\n")
		sh(t, other, "push", "-q", "origin", "main")

		t.Chdir(dir)
		srv, lastOpen := makeFakeServer(t, false)
		c, errb := newTestCLI(t, srv.URL)
		if _, _, err := c.openPR(newOpenFlags("")); err != nil {
			t.Fatalf("openPR failed: %v\nstderr=%s", err, errb.String())
		}
		if now := gitOut(t, dir, "rev-parse", "HEAD"); now != h1 {
			t.Fatalf("HEAD moved from reviewed commit %s to %s", h1, now)
		}
		if got, _ := (*lastOpen)["head_sha"].(string); got != h1 {
			t.Fatalf("postOpen sent head_sha=%q, want %q", got, h1)
		}
	})

	t.Run("skips base sync when preflight reports skip_base_sync even without local remote tracking ref", func(t *testing.T) {
		bare := filepath.Join(t.TempDir(), "origin.git")
		sh(t, "", "init", "-q", "--bare", bare)
		dir := gitRepo(t, bare)
		sh(t, dir, "checkout", "-q", "-b", "main")
		write(t, dir, "base.txt", "one\n")
		sh(t, dir, "push", "-q", "origin", "main")
		sh(t, dir, "checkout", "-q", "-b", "feat")
		write(t, dir, "feat.txt", "feat\n")
		h1 := gitOut(t, dir, "rev-parse", "HEAD")
		// Deliberately do NOT push feat yet so refs/remotes/origin/feat does not exist;
		// rely on server preflight skip_base_sync=true.
		other := gitRepo(t, bare)
		sh(t, other, "fetch", "-q", "origin", "main")
		sh(t, other, "checkout", "-q", "-b", "main", "origin/main")
		write(t, other, "upstream.txt", "new main commit\n")
		sh(t, other, "push", "-q", "origin", "main")

		t.Chdir(dir)
		srv, lastOpen := makeFakeServer(t, true)
		c, errb := newTestCLI(t, srv.URL)
		if _, _, err := c.openPR(newOpenFlags("")); err != nil {
			t.Fatalf("openPR failed: %v\nstderr=%s", err, errb.String())
		}
		if now := gitOut(t, dir, "rev-parse", "HEAD"); now != h1 {
			t.Fatalf("HEAD moved despite skip_base_sync: %s -> %s", h1, now)
		}
		if got, _ := (*lastOpen)["head_sha"].(string); got != h1 {
			t.Fatalf("postOpen sent head_sha=%q, want %q", got, h1)
		}
	})

	t.Run("unpushed local --base with synthetic secret is never merged into HEAD before push", func(t *testing.T) {
		bare := filepath.Join(t.TempDir(), "origin.git")
		sh(t, "", "init", "-q", "--bare", bare)
		dir := gitRepo(t, bare)
		sh(t, dir, "checkout", "-q", "-b", "main")
		write(t, dir, "base.txt", "one\n")
		sh(t, dir, "push", "-q", "origin", "main")

		// Create an unpushed local base branch containing a synthetic secret.
		sh(t, dir, "checkout", "-q", "-b", "local-base")
		secretToken := "ghp_" + strings.Repeat("a", 36)
		write(t, dir, "secret.txt", "TOKEN="+secretToken+"\n")
		localBaseTip := gitOut(t, dir, "rev-parse", "local-base")

		// Branch feat from main (ancestor of local-base).
		sh(t, dir, "checkout", "-q", "-b", "feat", "main")
		write(t, dir, "feat.txt", "clean feat\n")
		featBefore := gitOut(t, dir, "rev-parse", "HEAD")

		t.Chdir(dir)
		srv, _ := makeFakeServer(t, false)
		c, errb := newTestCLI(t, srv.URL)
		if _, _, err := c.openPR(newOpenFlags("local-base")); err != nil {
			t.Fatalf("openPR failed: %v\nstderr=%s", err, errb.String())
		}
		if now := gitOut(t, dir, "rev-parse", "HEAD"); now != featBefore {
			t.Fatalf("HEAD unexpectedly merged unpushed local-base: %s -> %s", featBefore, now)
		}
		// Ensure the secret commit from local-base was never uploaded to origin.
		if _, err := exec.Command("git", "--git-dir", bare, "cat-file", "-e", localBaseTip).CombinedOutput(); err == nil {
			t.Fatalf("unpushed local-base secret commit %s was uploaded to origin", localBaseTip)
		}
	})
}

// When openPR cleanly merges an updated base before pushing, test evidence,
// changeFacts, and preflightServer must all evaluate the post-merge commit M
// (carrying forward pre-sync tree test runs so sha-keyed targeted_tests passes
// on M in both PreflightShip and OpenPullRequest), and a blocking preflight on
// M must roll back local HEAD without pushing.
func TestOpenPRBaseSyncEvaluatesPostMergeCommitAndPreservesTestEvidence(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, k := range []string{"GIT_AUTHOR", "GIT_COMMITTER"} {
		t.Setenv(k+"_NAME", "T")
		t.Setenv(k+"_EMAIL", "t@example.com")
	}
	write := func(t *testing.T, dir, name, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		sh(t, dir, "add", name)
		sh(t, dir, "commit", "-q", "-m", "change "+name)
	}
	setupBehind := func(t *testing.T) (dir, bare, preHead, preTree string) {
		t.Helper()
		bare = filepath.Join(t.TempDir(), "origin.git")
		sh(t, "", "init", "-q", "--bare", bare)
		dir = gitRepo(t, bare)
		sh(t, dir, "checkout", "-q", "-b", "main")
		write(t, dir, "base.txt", "one\n")
		sh(t, dir, "push", "-q", "origin", "main")
		sh(t, dir, "checkout", "-q", "-b", "feat")
		write(t, dir, "pkg/foo/foo.go", "package foo\nfunc X() int { return 1 }\n")
		preHead = gitOut(t, dir, "rev-parse", "HEAD")
		preTree = gitOut(t, dir, "rev-parse", "HEAD^{tree}")

		other := gitRepo(t, bare)
		sh(t, other, "fetch", "-q", "origin", "main")
		sh(t, other, "checkout", "-q", "-b", "main", "origin/main")
		write(t, other, "upstream.txt", "new main commit\n")
		sh(t, other, "push", "-q", "origin", "main")
		return dir, bare, preHead, preTree
	}
	newOpenFlags := func(baseFlag string) prOpenFlags {
		empty := ""
		fFalse := false
		repo := "me/app"
		title := "Fix it"
		body := "body"
		proj := "WP"
		return prOpenFlags{
			sf:             scopeFlags{project: &proj, all: &fFalse},
			title:          &title,
			body:           &body,
			file:           &empty,
			issue:          &empty,
			repo:           &repo,
			base:           &baseFlag,
			check:          &empty,
			draft:          &fFalse,
			ready:          &fFalse,
			noPush:         &fFalse,
			urgent:         &fFalse,
			allowDuplicate: &fFalse,
			review:         &fFalse,
			pr:             &fFalse,
			force:          &fFalse,
			skipReview:     &empty,
			skipGiven:      &fFalse,
		}
	}

	t.Run("records test_evidence and runs preflightServer against post-merge commit M", func(t *testing.T) {
		dir, _, preHead, preTree := setupBehind(t)
		cfgDir := t.TempDir()
		t.Setenv("WAYPOINT_CONFIG_DIR", cfgDir)
		t.Chdir(dir)
		appendTestRun(testRun{
			At:       1,
			Tree:     preTree,
			Command:  "go test ./pkg/foo",
			Outcome:  runPass,
			Passed:   2,
			Units:    1,
			UnitName: "packages",
			Packages: []string{"example.com/app/pkg/foo"},
		})

		var evidenceBody, preflightBody, openBody map[string]any
		var callOrder []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/projects/by-repo"):
				_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 1, "key": "WP", "name": "Waypoint"}})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects":
				_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 1, "key": "WP", "name": "Waypoint", "matched_by": "project"}})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/WP":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "key": "WP", "name": "Waypoint"})
			case strings.HasSuffix(r.URL.Path, "/pulls/base-sync"):
				callOrder = append(callOrder, "base-sync")
				if got := r.URL.Query().Get("head_sha"); got != preHead {
					t.Errorf("base-sync head_sha = %q, want pre-merge %q", got, preHead)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"skip_base_sync": false})
			case strings.Contains(r.URL.Path, "/test-evidence"):
				callOrder = append(callOrder, "test-evidence")
				_ = json.NewDecoder(r.Body).Decode(&evidenceBody)
				_ = json.NewEncoder(w).Encode(map[string]any{"outcome": "pass", "line": "go test ./pkg/foo: 2 passed"})
			case strings.HasSuffix(r.URL.Path, "/pulls/preflight"):
				callOrder = append(callOrder, "preflight")
				_ = json.NewDecoder(r.Body).Decode(&preflightBody)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"blocked": false,
					"results": []map[string]any{
						{"check": "secrets", "mode": "block", "verdict": "pass"},
						{"check": "targeted_tests", "mode": "block", "verdict": "pass"},
					},
				})
			case strings.HasSuffix(r.URL.Path, "/pulls"):
				callOrder = append(callOrder, "pulls")
				_ = json.NewDecoder(r.Body).Decode(&openBody)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"pull": map[string]any{"repo": "me/app", "number": 1, "title": "t", "url": "https://git.example/me/app/pulls/1", "state": "open"},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		t.Setenv("WAYPOINT_SERVER", srv.URL)
		t.Setenv("WAYPOINT_TOKEN", "tok")
		var outb, errb strings.Builder
		c, err := newCLI(&outb, &errb)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := c.openPR(newOpenFlags("")); err != nil {
			t.Fatalf("openPR failed: %v\nstderr=%s", err, errb.String())
		}
		postHead := gitOut(t, dir, "rev-parse", "HEAD")
		if postHead == preHead {
			t.Fatalf("expected HEAD to advance to merge commit, stayed at %s", preHead)
		}
		wantOrder := "base-sync,test-evidence,preflight,pulls"
		if got := strings.Join(callOrder, ","); got != wantOrder {
			t.Fatalf("call order = %q, want %q", got, wantOrder)
		}
		if got, _ := evidenceBody["sha"].(string); got != postHead {
			t.Fatalf("test-evidence sha = %q, want post-merge %q", got, postHead)
		}
		runs, _ := evidenceBody["runs"].([]any)
		if len(runs) != 1 {
			t.Fatalf("expected pre-sync passing run carried onto post-merge test-evidence, got runs=%v", evidenceBody["runs"])
		}
		if got, _ := preflightBody["head_sha"].(string); got != postHead {
			t.Fatalf("preflight head_sha = %q, want post-merge %q", got, postHead)
		}
		if got, _ := openBody["head_sha"].(string); got != postHead {
			t.Fatalf("postOpen head_sha = %q, want post-merge %q", got, postHead)
		}
	})

	t.Run("blocking preflight on post-merge commit M rolls back HEAD without pushing", func(t *testing.T) {
		dir, bare, preHead, _ := setupBehind(t)
		t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
		t.Chdir(dir)

		var preflightSHA string
		openCalled := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/projects/by-repo"):
				_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 1, "key": "WP", "name": "Waypoint"}})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects":
				_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 1, "key": "WP", "name": "Waypoint", "matched_by": "project"}})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/WP":
				_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "key": "WP", "name": "Waypoint"})
			case strings.HasSuffix(r.URL.Path, "/pulls/base-sync"):
				_ = json.NewEncoder(w).Encode(map[string]any{"skip_base_sync": false})
			case strings.Contains(r.URL.Path, "/test-evidence"):
				_ = json.NewEncoder(w).Encode(map[string]any{"outcome": "none", "line": "No test run recorded"})
			case strings.HasSuffix(r.URL.Path, "/pulls/preflight"):
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				preflightSHA, _ = body["head_sha"].(string)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"blocked":  true,
					"failures": []string{"[targeted_tests] No test run recorded on the shipped commit"},
					"results":  []map[string]any{{"check": "targeted_tests", "mode": "block", "verdict": "fail", "blocked": true}},
				})
			case strings.HasSuffix(r.URL.Path, "/pulls"):
				openCalled = true
				_ = json.NewEncoder(w).Encode(map[string]any{})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		t.Setenv("WAYPOINT_SERVER", srv.URL)
		t.Setenv("WAYPOINT_TOKEN", "tok")
		var outb, errb strings.Builder
		c, err := newCLI(&outb, &errb)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = c.openPR(newOpenFlags(""))
		if err == nil || !strings.Contains(err.Error(), "pre-ship quality gate blocked before push") {
			t.Fatalf("expected preflight block error, got %v", err)
		}
		if preflightSHA == "" || preflightSHA == preHead {
			t.Fatalf("preflight should have evaluated post-merge commit M, got %q (preHead=%q)", preflightSHA, preHead)
		}
		if now := gitOut(t, dir, "rev-parse", "HEAD"); now != preHead {
			t.Fatalf("HEAD was not rolled back after preflight block: got %s, want %s", now, preHead)
		}
		if openCalled {
			t.Fatal("postOpen was called despite blocking preflight")
		}
		if _, err := exec.Command("git", "--git-dir", bare, "rev-parse", "--verify", "refs/heads/feat").CombinedOutput(); err == nil {
			t.Fatal("blocked branch feat was unexpectedly pushed to origin")
		}
	})

	t.Run("end-to-end against real server with targeted_tests=block passes after clean base sync", func(t *testing.T) {
		e := newEnv(t)
		me := e.login()
		ctx := context.Background()
		fg := &openForge{}
		e.svc.Forges = fg
		kind, baseURL, token := "forgejo", "https://git.example.com", "tok"
		f, err := e.svc.CreateForge(ctx, me, core.ForgeInput{Kind: &kind, BaseURL: &baseURL, Token: &token})
		if err != nil {
			t.Fatal(err)
		}
		forgePeople(t, e, me, f)
		p, err := e.svc.CreateProject(ctx, me, core.ProjectInput{Name: ptr("SyncGate")})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.AddProjectRepo(ctx, me, p.Key, f.ID, "robin/syncgate", false); err != nil {
			t.Fatal(err)
		}
		e.svc.Wait()
		iss, err := e.svc.CreateIssue(ctx, me, core.IssueInput{Project: p.Key, Title: "Sync behind base"})
		if err != nil {
			t.Fatal(err)
		}

		// Enable targeted_tests=block on the project pipeline.
		modeBlock := "block"
		expVer := 0
		if _, err := e.svc.SavePipeline(ctx, me, p.Key, "", core.SavePipelineOverrideInput{
			ExpectedVersion: &expVer,
			Overrides: core.PipelineConfigOverride{
				Deterministic: map[string]core.PipelineDeterministicOverride{
					"targeted_tests": {Mode: &modeBlock},
				},
			},
		}); err != nil {
			t.Fatalf("SaveProjectPipeline: %v", err)
		}

		dir, bare, preHead, preTree := setupBehind(t)
		sh(t, dir, "remote", "set-url", "origin", "git@git.example.com:robin/syncgate.git")
		sh(t, dir, "config", "url."+bare+".insteadOf", "git@git.example.com:robin/syncgate.git")
		t.Chdir(dir)
		appendTestRun(testRun{
			At:       1,
			Tree:     preTree,
			Command:  "go test ./pkg/foo",
			Outcome:  runPass,
			Passed:   2,
			Units:    1,
			UnitName: "packages",
			Packages: []string{"example.com/app/pkg/foo"},
		})

		var outb, errb strings.Builder
		c, err := newCLI(&outb, &errb)
		if err != nil {
			t.Fatal(err)
		}
		flags := newOpenFlags("")
		projKey := p.Key
		repoName := "robin/syncgate"
		issKey := iss.Key
		flags.sf.project = &projKey
		flags.repo = &repoName
		flags.issue = &issKey
		o, _, err := c.openPR(flags)
		if err != nil {
			t.Fatalf("openPR with targeted_tests=block after base sync failed: %v\nstderr=%s", err, errb.String())
		}
		postHead := gitOut(t, dir, "rev-parse", "HEAD")
		if postHead == preHead {
			t.Fatalf("expected HEAD to merge origin/main, stayed at %s", preHead)
		}
		if o.Pull == nil {
			t.Fatalf("expected opened PR, got %+v", o)
		}
		for _, w := range o.QualityWarnings {
			if strings.Contains(w, "targeted_tests") || strings.Contains(w, "No test run") {
				t.Errorf("unexpected targeted_tests warning after clean base sync: %q", w)
			}
		}
	})
}
