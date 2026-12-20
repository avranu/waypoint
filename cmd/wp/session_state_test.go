package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestSessionStateCLI(t *testing.T) {
	// Create a real temp git repo with one committed file and one uncommitted file.
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "feat/handoff-cli")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "initial")
	if err := os.WriteFile(filepath.Join(repo, "dirty.go"), []byte("package dirty\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var gotMethod, gotPath string
	var gotBody core.SessionHandoffInput
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.RequestURI()
		if r.Method == http.MethodPost {
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
		}
		w.Header().Set("Content-Type", "application/json")
		resp := core.SessionHandoffState{
			ID:               7,
			IssueKey:         "WP-2522",
			IssueTitle:       "Handoff state",
			Trigger:          core.HandoffTriggerManual,
			Branch:           "feat/handoff-cli",
			Worktree:         repo,
			Uncommitted:      []string{"?? dirty.go"},
			UncommittedCount: 1,
			CompactText:      "Session handoff (WP-2522, manual):\nCheckout: branch=feat/handoff-cli",
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(repo); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "wpt_test")
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())

	// 1. Default `wp session state WP-2522` persists via POST with local git metadata.
	var stdout, stderr bytes.Buffer
	if code := run([]string{"session", "state", "WP-2522"}, &stdout, &stderr); code != 0 {
		t.Fatalf("wp session state exit=%d stderr=%s", code, stderr.String())
	}
	if gotMethod != http.MethodPost || gotPath != "/api/v1/sessions/state" {
		t.Fatalf("unexpected request: %s %s", gotMethod, gotPath)
	}
	if gotBody.IssueKey != "WP-2522" || gotBody.Checkout == nil || gotBody.Checkout.Branch != "feat/handoff-cli" || gotBody.Checkout.HeadSHA == "" || gotBody.Checkout.TreeHash == "" {
		t.Fatalf("missing local checkout fields in POST body: %+v", gotBody)
	}
	if gotBody.Checkout.FileCount != 1 || len(gotBody.Checkout.Files) != 1 || !strings.Contains(gotBody.Checkout.Files[0], "dirty.go") {
		t.Fatalf("expected uncommitted dirty.go, got %+v", gotBody.Checkout)
	}
	if !strings.Contains(stdout.String(), "Session handoff (WP-2522, manual):") {
		t.Errorf("unexpected stdout:\n%s", stdout.String())
	}

	// 2. `--no-save --json` uses GET and prints JSON.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"session", "state", "WP-2522", "--no-save", "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("wp session state --no-save --json exit=%d stderr=%s", code, stderr.String())
	}
	if gotMethod != http.MethodGet || !strings.HasPrefix(gotPath, "/api/v1/sessions/state?") || !strings.Contains(gotPath, "key=WP-2522") || !strings.Contains(gotPath, "tree=") || !strings.Contains(gotPath, "file_count=1") || !strings.Contains(gotPath, "dirty.go") {
		t.Fatalf("unexpected GET request: %s %s", gotMethod, gotPath)
	}
	var parsed core.SessionHandoffState
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil || parsed.IssueKey != "WP-2522" {
		t.Fatalf("invalid JSON output: %v\n%s", err, stdout.String())
	}
}

// sessionStateRepo makes a git repo with one commit, makes it the working
// directory for the test, and returns its path and a git runner for it.
func sessionStateRepo(t *testing.T) (string, func(args ...string) string) {
	t.Helper()
	repo := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "feat/handoff-cli")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "initial")
	t.Chdir(repo)
	return repo, runGit
}

// When git can't write the working tree's hash, a checkout with uncommitted
// files has no known tree: HEAD's would mark evidence recorded on the commit
// as matching work it never ran on (audit #5181.2). A clean one is HEAD's.
func TestSessionStateSendsNoTreeForDirtyCheckoutGitCannotHash(t *testing.T) {
	repo, runGit := sessionStateRepo(t)
	var gotBody core.SessionHandoffInput
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody = core.SessionHandoffInput{}
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(core.SessionHandoffState{IssueKey: "WP-2522", CompactText: "Session handoff (WP-2522, manual):"})
	}))
	defer srv.Close()
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "wpt_test")
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	state := func() *core.HandoffCheckout {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := run([]string{"session", "state", "WP-2522"}, &stdout, &stderr); code != 0 {
			t.Fatalf("wp session state exit=%d stderr=%s", code, stderr.String())
		}
		if gotBody.Checkout == nil {
			t.Fatalf("no checkout sent: %+v", gotBody)
		}
		return gotBody.Checkout
	}
	headTree := runGit("rev-parse", "HEAD^{tree}")
	if co := state(); co.FileCount != 0 || co.TreeHash != headTree {
		t.Fatalf("clean checkout sent %+v, want HEAD's tree %s", co, headTree)
	}

	// A repository with no commit inside the work tree is one thing git add
	// refuses whoever runs it, so the working tree can't be hashed.
	runGit("init", "nested")
	if err := os.WriteFile(filepath.Join(repo, "nested", "x.go"), []byte("package x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if tree := workingTree(); tree != "" {
		t.Skipf("this git hashes the tree anyway (%s): nothing to check", tree)
	}
	co := state()
	if co.FileCount == 0 {
		t.Fatalf("the checkout should read as dirty: %+v", co)
	}
	if co.TreeHash != "" {
		t.Fatalf("dirty checkout git can't hash sent tree %q (HEAD's is %s), want none", co.TreeHash, headTree)
	}
}

// With several tasks held in the directory and no KEY, which one the
// snapshot is for is the caller's to say: nothing is sent for the server to
// guess at (audit #5181.4). With one, it is that one.
func TestSessionStateAsksWhichOfSeveralHeldTasks(t *testing.T) {
	repo, _ := sessionStateRepo(t)
	var posts []core.SessionHandoffInput
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/api/v1/issues/") {
			_, _ = w.Write([]byte(`{"claimed_by":"anthropic/claude-code","status":{"category":"started"}}`))
			return
		}
		var in core.SessionHandoffInput
		_ = json.NewDecoder(r.Body).Decode(&in)
		posts = append(posts, in)
		_ = json.NewEncoder(w).Encode(core.SessionHandoffState{IssueKey: in.IssueKey, CompactText: "Session handoff (" + in.IssueKey + ", manual):"})
	}))
	defer srv.Close()
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "wpt_test")
	t.Setenv("WAYPOINT_SESSION", "")
	cfg := t.TempDir()
	t.Setenv("WAYPOINT_CONFIG_DIR", cfg)
	hold := func(cl *claim) {
		t.Helper()
		cc := &cli{dir: cfg}
		if err := cc.updateState(func(s *State) { s.Claims = map[string]*claim{repo: cl} }); err != nil {
			t.Fatal(err)
		}
	}

	hold(&claim{Key: "WP-2", Also: []string{"WP-1"}, Checked: true})
	var stdout, stderr bytes.Buffer
	if code := run([]string{"session", "state"}, &stdout, &stderr); code == 0 || !strings.Contains(stderr.String(), "WP-1") || !strings.Contains(stderr.String(), "WP-2") {
		t.Fatalf("two held tasks and no KEY: exit=%d stdout=%s stderr=%s; want a refusal naming both", code, stdout.String(), stderr.String())
	}
	if len(posts) != 0 {
		t.Fatalf("a snapshot was sent for the server to place: %+v", posts)
	}

	hold(&claim{Key: "WP-2", Checked: true})
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"session", "state"}, &stdout, &stderr); code != 0 {
		t.Fatalf("one held task: exit=%d stderr=%s", code, stderr.String())
	}
	if len(posts) != 1 || posts[0].IssueKey != "WP-2" {
		t.Fatalf("one held task: sent %+v, want WP-2", posts)
	}
}
