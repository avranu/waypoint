package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStateCorruptSavedAsideAndUnreadableRefused(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	corrupt := []byte(`{"update": `)
	if err := os.WriteFile(path, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	c := &cli{dir: dir}
	// recordUpdate uses claimStateWithin (mustRead=true): must leave corrupt file untouched.
	c.recordUpdate("v1.2.3", "ok", false)
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, corrupt) {
		t.Fatalf("recordUpdate overwrote corrupt state.json: got %q", got)
	}
	// updateState (mustRead=false) sets corrupt JSON aside to state.json.bad before replacing.
	if err := c.updateState(func(s *State) { s.Drops = map[string]int64{"overflow/Stop": 7} }); err != nil {
		t.Fatalf("updateState on corrupt JSON: %v", err)
	}
	bad, err := os.ReadFile(path + ".bad")
	if err != nil {
		t.Fatalf("state.json.bad missing: %v", err)
	}
	if !bytes.Equal(bad, corrupt) {
		t.Fatalf("state.json.bad = %q, want %q", bad, corrupt)
	}
	// A second corruption keeps the first copy and saves its own beside it.
	second := []byte(`{"update": 3}`)
	if err := os.WriteFile(path, second, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.updateState(func(*State) {}); err != nil {
		t.Fatalf("updateState on a second corrupt file: %v", err)
	}
	if bad, err = os.ReadFile(path + ".bad"); err != nil || !bytes.Equal(bad, corrupt) {
		t.Fatalf("first state.json.bad was replaced: %q, %v", bad, err)
	}
	later, err := filepath.Glob(path + ".bad.*")
	if err != nil || len(later) != 1 {
		t.Fatalf("want one later backup, got %v, %v", later, err)
	}
	if got, err := os.ReadFile(later[0]); err != nil || !bytes.Equal(got, second) {
		t.Fatalf("later backup = %q, %v, want %q", got, err, second)
	}

	// Non-JSON error (directory at state.json): updateState must return error without mutating.
	dir2 := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir2, "state.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	c2 := &cli{dir: dir2}
	called := false
	if err := c2.updateState(func(s *State) { called = true }); err == nil {
		t.Fatal("expected error when state.json is a directory")
	}
	if called {
		t.Fatal("change callback ran despite unreadable state.json")
	}
}

func TestFetchPublicEnforcesHTTPSForNonLoopbackAndBlocksCrossHostRedirect(t *testing.T) {
	c := &cli{cfg: Config{Server: "http://example.com"}}
	var buf bytes.Buffer
	err := c.fetchPublic(context.Background(), "/cli/SHA256SUMS", &buf, 1024)
	if err == nil || !strings.Contains(err.Error(), "refusing insecure http download") {
		t.Fatalf("expected non-loopback http refusal, got %v", err)
	}

	// Loopback HTTP is allowed (local dev / tests), but cross-host redirects are refused.
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("evil"))
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/cli/wp", http.StatusFound)
	}))
	defer srv.Close()

	c2 := &cli{cfg: Config{Server: srv.URL}}
	err = c2.fetchPublic(context.Background(), "/cli/wp", &buf, 1024)
	if err == nil || !strings.Contains(err.Error(), "refusing cross-host redirect") {
		t.Fatalf("expected cross-host redirect refusal, got %v", err)
	}
}

func TestSaveTestOutputRedactsSecrets(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WAYPOINT_TESTOUT_DIR", dir)
	secret := "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQ==\n-----END PRIVATE KEY-----\n"
	p, _, ok := saveTestOutput([]byte("FAIL TestSecret\n" + secret))
	if !ok {
		t.Fatal("saveTestOutput returned ok=false")
	}
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), "MIIEvQIBADAN") {
		t.Fatalf("saved test output leaked unredacted private key: %q", string(got))
	}
}

func TestSelectGoTestsIncludesTestdataGoFiles(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/m\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pkgDir := filepath.Join(root, "internal", "wplint")
	tdDir := filepath.Join(pkgDir, "testdata", "src", "rule")
	if err := os.MkdirAll(tdDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "lint.go"), []byte("package wplint\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tdDir, "fixture.go"), []byte("package rule\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var warn bytes.Buffer
	sel := selectGoTestsIn(root, []string{"internal/wplint/testdata/src/rule/fixture.go"}, nil, nil, nil, &warn)
	found := false
	for _, pkg := range sel.Packages {
		if pkg == "./internal/wplint" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected ./internal/wplint to be selected for testdata/*.go edit, got packages=%+v", sel.Packages)
	}
}

func TestSaTestReMatchesWPTest(t *testing.T) {
	if !saTestRe.MatchString("wp test ./internal/core") {
		t.Fatal("saTestRe did not match wp test")
	}
	if !saTestRe.MatchString("wp testsum -- go test ./...") {
		t.Fatal("saTestRe did not match wp testsum")
	}
}

func TestCommitsAllNameAnyMultiTask(t *testing.T) {
	if _, ok := commitsAllNameAny("main", "feat", nil); ok {
		t.Fatal("empty keys should return false")
	}
	root := tempRepo(t)
	gitDo(t, "checkout", "-q", "-b", "misc-work")
	putFiles(t, root, map[string]string{"multi1.txt": "one\n"})
	gitDo(t, "add", "multi1.txt")
	gitDo(t, "commit", "-q", "-m", "WP-100: first change")
	putFiles(t, root, map[string]string{"multi2.txt": "two\n"})
	gitDo(t, "add", "multi2.txt")
	gitDo(t, "commit", "-q", "-m", "WP-200: second change")

	matched, ok := commitsAllNameAny("main", "misc-work", []string{"WP-100", "WP-200"})
	if !ok || len(matched) != 2 {
		t.Fatalf("expected both WP-100 and WP-200 matched, got matched=%v ok=%v", matched, ok)
	}
	// If an extra key WP-300 has zero commits on the branch, it must NOT be in matched.
	matched, ok = commitsAllNameAny("main", "misc-work", []string{"WP-100", "WP-200", "WP-300"})
	if !ok || len(matched) != 2 {
		t.Fatalf("expected only commits' keys in matched (not WP-300), got matched=%v ok=%v", matched, ok)
	}
	// If only WP-100 is passed, the WP-200 commit does not match -> ok=false.
	if _, ok := commitsAllNameAny("main", "misc-work", []string{"WP-100"}); ok {
		t.Fatal("expected false when a commit names an unlisted task")
	}
}
