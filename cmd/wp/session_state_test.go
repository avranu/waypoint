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
