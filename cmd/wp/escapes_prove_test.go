package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// A fix whose proof keeps failing is held, so the round reaches older fixes.
func TestProofRoundsPassOverFailingFixes(t *testing.T) {
	due := []proofDue{{escapeDue: escapeDue{PR: 3, Repo: "o/r", Number: 3}}, {escapeDue: escapeDue{PR: 2, Repo: "o/r", Number: 2}}, {escapeDue: escapeDue{PR: 1, Repo: "o/r", Number: 1}}}
	sent, failed, err := proveDue(context.Background(), nil, due[:1], "m", func(escapeDue) (string, error) { return "", errors.New("no such dir") }, func(string, ...any) {})
	if sent != 0 || !slices.Equal(failed, []int64{3}) || err == nil {
		t.Fatalf("sent %d, failed %v, err %v", sent, failed, err)
	}

	now := time.Now()
	held := map[int64]time.Time{3: now.Add(proveHold), 9: now.Add(-time.Minute)}
	var prs []int64
	for _, d := range pickProofs(due, held, now, proveRound) {
		prs = append(prs, d.PR)
	}
	if !slices.Equal(prs, []int64{2, 1}) {
		t.Fatalf("picked %v", prs)
	}
	if _, ok := held[9]; ok || len(held) != 1 {
		t.Fatalf("an expired hold stayed: %v", held)
	}
	prs = nil
	for _, d := range pickProofs(due, held, now.Add(proveHold), proveRound) {
		prs = append(prs, d.PR)
	}
	if !slices.Equal(prs, []int64{3, 2}) {
		t.Fatalf("after the hold: %v", prs)
	}
}

// WP-2191: wp escapes trace and wp escapes prove document -n N and must accept
// it as the short alias for --limit.
func TestEscapesTraceAndProveAcceptShortLimitFlag(t *testing.T) {
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Path+"?"+r.URL.RawQuery)
		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("WAYPOINT_SERVER", srv.URL)

	dir := gitRepo(t, "https://git.example/acme/app.git")
	t.Chdir(dir)

	runCmd := func(fn func(*cli, []string) error, args ...string) error {
		var out bytes.Buffer
		c, err := newCLI(&out, &out)
		if err != nil {
			t.Fatal(err)
		}
		c.cfg = Config{Server: srv.URL, Token: "wpt_x"}
		return fn(c, args)
	}

	if err := runCmd(cmdEscapesTrace, "-n", "7"); err != nil {
		t.Fatalf("escapes trace -n 7 failed: %v", err)
	}
	if err := runCmd(cmdEscapesProve, "-n", "3"); err != nil {
		t.Fatalf("escapes prove -n 3 failed: %v", err)
	}
	if len(seen) != 2 || seen[0] != "/api/v1/escapes/due?limit=7&repo=acme%2Fapp" || seen[1] != "/api/v1/escapes/proofs/due?limit=3&repo=acme%2Fapp" {
		t.Fatalf("requests = %v", seen)
	}
}

// WP-2541: proveDue must route codeindex.ProveFix's `go test` runs through
// wp slot's CPU bound (and respect WAYPOINT_SLOT_CPU) instead of running
// unthrottled in app.slice.
func TestProveDueAppliesSlotCPUBound(t *testing.T) {
	slotEnv(t)
	t.Setenv(slotHeldEnv, "")
	probesAre(t, false, false, false) // deterministic env bound
	t.Setenv(slotCPUEnv, "200")
	t.Setenv("GOMAXPROCS", "")
	t.Setenv("GOFLAGS", "")

	repo := gitRepo(t, "https://git.example/acme/app.git")
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("config", "user.name", "test")
	runGit("config", "user.email", "test@example.com")
	writeFile := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("go.mod", "module example.com/provebound\n\ngo 1.24\n")
	writeFile("calc.go", "package provebound\n\nfunc Add(a, b int) int { return a - b }\n")
	runGit("add", ".")
	runGit("commit", "-q", "-m", "buggy")

	// The fix test verifies BOTH the fix and that proveDue applied the slot
	// CPU bound (GOMAXPROCS=2 and GOFLAGS containing -p=2 under WAYPOINT_SLOT_CPU=200).
	writeFile("calc.go", "package provebound\n\nfunc Add(a, b int) int { return a + b }\n")
	writeFile("calc_test.go", `package provebound

import (
	"os"
	"strings"
	"testing"
)

func TestAddBound(t *testing.T) {
	if got := os.Getenv("GOMAXPROCS"); got != "2" {
		t.Fatalf("GOMAXPROCS = %q, want 2 (slot CPU bound missing)", got)
	}
	if got := os.Getenv("GOFLAGS"); !strings.Contains(got, "-p=2") {
		t.Fatalf("GOFLAGS = %q, want -p=2 (slot CPU bound missing)", got)
	}
	if Add(2, 3) != 5 {
		t.Fatalf("Add(2, 3) = %d, want 5", Add(2, 3))
	}
}
`)
	runGit("add", ".")
	runGit("commit", "-q", "-m", "fix Add")
	fixSHA := runGit("rev-parse", "HEAD")
	// Set up bare origin so fetchOrigin inside proveDue succeeds cleanly.
	originDir := t.TempDir()
	if out, err := exec.Command("git", "clone", "--bare", "-q", repo, originDir).CombinedOutput(); err != nil {
		t.Fatalf("git clone --bare: %v\n%s", err, out)
	}
	runGit("remote", "set-url", "origin", originDir)

	var uploaded fixProofUpload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path == "/api/v1/escapes/proofs" {
			_ = json.NewDecoder(r.Body).Decode(&uploaded)
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("WAYPOINT_SERVER", srv.URL)

	var out bytes.Buffer
	c, err := newCLI(&out, &out)
	if err != nil {
		t.Fatal(err)
	}
	c.cfg = Config{Server: srv.URL, Token: "wpt_x"}

	due := []proofDue{{
		escapeDue: escapeDue{
			PR: 42, Repo: originRepo(repo), Number: 42, Dir: repo,
			Merge: fixSHA, Commits: 1,
			FiledAt: time.Now().UnixMilli(),
		},
	}}
	sent, failed, err := proveDue(context.Background(), c, due, "test-host",
		func(d escapeDue) (string, error) { return d.Dir, nil },
		func(string, ...any) {},
	)
	if err != nil || sent != 1 || len(failed) != 0 {
		t.Fatalf("proveDue: sent=%d failed=%v err=%v", sent, failed, err)
	}
	if uploaded.FixProof == nil || uploaded.Outcome != "proven" {
		t.Fatalf("uploaded proof = %+v, want outcome=proven (would be head_fails if CPU bound were missing)", uploaded.FixProof)
	}
}
