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
	"slices"
	"strings"
	"testing"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v (dir=%s): %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func makeLocalClone(t *testing.T, root, owner, name string) (cloneDir, commitSHA string) {
	t.Helper()
	bare := filepath.Join(root, owner, name+".git")
	if err := os.MkdirAll(filepath.Dir(bare), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "init", "--bare", "-b", "main", bare)
	cloneDir = filepath.Join(root, owner, name)
	runGit(t, root, "clone", bare, cloneDir)
	if err := os.WriteFile(filepath.Join(cloneDir, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, cloneDir, "add", "a.txt")
	runGit(t, cloneDir, "commit", "-q", "-m", "initial")
	commitSHA = runGit(t, cloneDir, "rev-parse", "HEAD")
	runGit(t, cloneDir, "push", "-q", "-u", "origin", "main")
	return cloneDir, commitSHA
}

func TestEscapeDueUnmarshalDirs(t *testing.T) {
	raw := []byte(`{"pr_id":42,"repo":"acme/app","dir":"/d1","dirs":["/d2","/d3"]}`)
	var ed escapeDue
	if err := json.Unmarshal(raw, &ed); err != nil {
		t.Fatal(err)
	}
	if ed.Dir != "/d1" || !slices.Equal(ed.Dirs, []string{"/d2", "/d3"}) {
		t.Fatalf("escapeDue = %+v", ed)
	}
	var pd proofDue
	if err := json.Unmarshal(raw, &pd); err != nil {
		t.Fatal(err)
	}
	if pd.Dir != "/d1" || !slices.Equal(pd.Dirs, []string{"/d2", "/d3"}) {
		t.Fatalf("proofDue = %+v (embedded=%+v)", pd, pd.escapeDue)
	}
}

func TestTraceDueFallsBackToDirsWhenPrimaryMissing(t *testing.T) {
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	allowed := t.TempDir()
	cloneDir, sha := makeLocalClone(t, allowed, "acme", "app")
	repo := originRepo(cloneDir)
	if repo == "" {
		t.Fatalf("originRepo(%q) returned empty", cloneDir)
	}
	deletedDir := filepath.Join(allowed, "deleted-worktree")

	var posted int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/escapes/traces" {
			posted++
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)

	var out bytes.Buffer
	c, err := newCLI(&out, &out)
	if err != nil {
		t.Fatal(err)
	}
	c.cfg = Config{Server: srv.URL, Token: "wpt_x"}

	due := []escapeDue{{
		PR:     7,
		Repo:   repo,
		Number: 7,
		Merge:  sha,
		Base:   "main",
		Dir:    deletedDir,
		Dirs:   []string{filepath.Join(allowed, "also-deleted"), cloneDir},
	}}
	sent, err := traceDue(context.Background(), c, due, "test-box", func(d escapeDue) (string, error) {
		return resolveDir(d.Dir, []string{allowed})
	})
	if err != nil {
		t.Fatalf("traceDue failed instead of falling back to Dirs: %v", err)
	}
	if sent != 1 || posted != 1 {
		t.Fatalf("sent=%d posted=%d, want 1", sent, posted)
	}
}

func TestTraceDueFallsBackToDirsWhenPrimaryWrongRepo(t *testing.T) {
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	allowed := t.TempDir()
	wrongDir, _ := makeLocalClone(t, allowed, "other", "repo")
	rightDir, sha := makeLocalClone(t, allowed, "acme", "app")
	repo := originRepo(rightDir)
	if repo == "" || strings.EqualFold(repo, originRepo(wrongDir)) {
		t.Fatalf("unexpected repos: right=%q wrong=%q", repo, originRepo(wrongDir))
	}
	deletedDir := filepath.Join(allowed, "deleted-worktree")

	var posted int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/escapes/traces" {
			posted++
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)

	var out bytes.Buffer
	c, err := newCLI(&out, &out)
	if err != nil {
		t.Fatal(err)
	}
	c.cfg = Config{Server: srv.URL, Token: "wpt_x"}

	due := []escapeDue{{
		PR:     8,
		Repo:   repo,
		Number: 8,
		Merge:  sha,
		Base:   "main",
		Dir:    wrongDir,
		Dirs:   []string{deletedDir, rightDir},
	}}
	sent, err := traceDue(context.Background(), c, due, "test-box", func(d escapeDue) (string, error) {
		return resolveDir(d.Dir, []string{allowed})
	})
	if err != nil {
		t.Fatalf("traceDue failed instead of falling back to matching repo in Dirs: %v", err)
	}
	if sent != 1 || posted != 1 {
		t.Fatalf("sent=%d posted=%d, want 1", sent, posted)
	}
}

func TestTraceDueReportsErrorWhenAllDirsMissing(t *testing.T) {
	allowed := t.TempDir()
	due := []escapeDue{{
		PR:     9,
		Repo:   "acme/app",
		Number: 9,
		Dir:    filepath.Join(allowed, "deleted-1"),
		Dirs:   []string{filepath.Join(allowed, "deleted-2")},
	}}
	sent, err := traceDue(context.Background(), nil, due, "test-box", func(d escapeDue) (string, error) {
		return resolveDir(d.Dir, []string{allowed})
	})
	if sent != 0 || err == nil {
		t.Fatalf("sent=%d err=%v, want 0 and error", sent, err)
	}
}
