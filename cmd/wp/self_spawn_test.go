//go:build !windows

package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/codeindex"
)

// fakeSelf makes selfExe a shell script at dir/name that appends
// "name args|stdin" to runs when run.
func fakeSelf(t *testing.T, runs, dir, name string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, name)
	script := "#!/bin/sh\nstdin=$(cat)\nprintf '%s %s|%s\\n' " + name + " \"$*\" \"$stdin\" >> " + runs + "\n"
	if err := os.WriteFile(exe, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	old := selfExe
	selfExe = func() (string, error) { return exe, nil }
	t.Cleanup(func() { selfExe = old })
}

// selfSpawnEnv sets up what every detached self-spawn needs to want to start:
// a Waypoint to talk to, a fan-out package, and a checkout on its default
// branch whose code index is due an upload. It returns that checkout's index.
func selfSpawnEnv(t *testing.T) (*cli, *codeindex.Index) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	wpDir := t.TempDir()
	t.Setenv("WP_TEST_MAIN", "1")
	t.Setenv("XDG_CONFIG_HOME", wpDir)
	t.Setenv("WAYPOINT_DIR", wpDir)
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "wpt_test_token")
	t.Setenv("WP_CODE_UPLOAD", "")
	t.Setenv(uploadChildEnv, "")
	t.Setenv("WP_FANOUT", "42")
	t.Setenv("WP_TASK", "WP-2413")

	repo := t.TempDir()
	git(t, repo, "init", "-b", "main", "-q")
	git(t, repo, "config", "user.email", "t@example.com")
	git(t, repo, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(repo, "a.go"), []byte("package a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "a.go")
	git(t, repo, "commit", "-q", "-m", "init")
	git(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD")
	git(t, repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	dbDir := filepath.Join(repo, ".git", "waypoint")
	if err := os.MkdirAll(dbDir, 0o700); err != nil {
		t.Fatal(err)
	}
	c := &cli{dir: wpDir, out: io.Discard, err: io.Discard, cfg: Config{Server: srv.URL, Token: "wpt_test_token"}}
	return c, &codeindex.Index{Root: repo, DBPath: filepath.Join(dbDir, "code.db")}
}

// spawnAllDetached calls every detached self-spawn of wp and returns how many
// of them say whether they started, and how many did.
func spawnAllDetached(t *testing.T, c *cli, ix *codeindex.Index) (said, started int) {
	t.Helper()
	spawnGuardPulse()
	spawnStatusPost([]byte(`{"ok":1}`))
	fanoutEnded("budget", "", 1.25)
	c.maybeUpload(ix)
	for _, ok := range []bool{
		detachWP([]byte("x"), nil, "statusline", "--post"),
		backgroundStart(must(selfExe()), "hook", "claude-pause", "--now"),
	} {
		said++
		if ok {
			started++
		}
	}
	said++
	if _, err := startPreviewKeeper(t.TempDir()); err == nil {
		started++
	}
	return said, started
}

func must(s string, err error) string {
	if err != nil {
		panic(err)
	}
	return s
}

// wantSpawns is what spawnAllDetached runs of a wp that may be started.
var wantSpawns = []string{
	"hook claude-pause --now|",
	`statusline --post|{"ok":1}`,
	"fanout next 42 --ended WP-2413 --outcome budget --spent 1.2500|",
	"code index --upload --db ",
	"statusline --post|x",
	"preview serve ",
}

// WP-2413: no detached self-spawn starts a throwaway build. Under go test the
// binary is .../go-build.../wp.test, which ignores the arguments and runs the
// whole test suite again in the background, for good. selfExe is a script
// under a go-build directory that logs each run, so a start by any route (a
// wrapper or a bare exec.Command) shows in its log. The same calls are then
// made with a copy of it outside go-build, which every one of them starts:
// once all of those have run, a refused build's runs would have shown.
func TestDetachedSelfSpawnsRefuseThrowawayBuild(t *testing.T) {
	c, ix := selfSpawnEnv(t)
	base := t.TempDir()
	runs := filepath.Join(base, "runs")
	fakeSelf(t, runs, filepath.Join(base, "go-build123", "b001"), "throwaway")
	if said, started := spawnAllDetached(t, c, ix); started != 0 {
		t.Errorf("%d of %d detached self-spawns said they started a throwaway build", started, said)
	}
	if _, err := os.Stat(uploadStampPath(ix)); err == nil {
		t.Errorf("maybeUpload stamped an upload it didn't start")
	}
	fakeSelf(t, runs, filepath.Join(base, "installed"), "real")
	if said, started := spawnAllDetached(t, c, ix); started != said {
		t.Errorf("%d of %d detached self-spawns started a real build", started, said)
	}
	var got string
	var missing []string
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		b, _ := os.ReadFile(runs) // #nosec G304 -- test file
		got, missing = string(b), nil
		for _, w := range wantSpawns {
			if !strings.Contains(got, "real "+w) {
				missing = append(missing, w)
			}
		}
		if len(missing) == 0 || time.Now().After(deadline) {
			break
		}
	}
	if len(missing) > 0 {
		t.Fatalf("the real build's self-spawns didn't all run: missing %q in\n%s", missing, got)
	}
	if strings.Contains(got, "throwaway ") {
		t.Errorf("a throwaway build was started:\n%s", got)
	}
}

// WP-2413: a run of wp that the caller waits for isn't made of a go test
// binary either (it would run the test suite, not wp). The error must be the
// refusal: a run that was started fails here too, for want of a repository.
func TestSelfRunsRefuseTestBinary(t *testing.T) {
	c, _ := selfSpawnEnv(t)
	t.Chdir(t.TempDir())
	const refusal = "won't run the test binary"
	if _, err := shipScopedCheck(c); err == nil || !strings.Contains(err.Error(), refusal) {
		t.Errorf("shipScopedCheck: %v; want %q", err, refusal)
	}
	if _, err := realRunWpNext(context.Background(), t.TempDir(), os.Environ(), "WP-2413", "--assigned"); err == nil || !strings.Contains(err.Error(), refusal) {
		t.Errorf("runWpNext: %v; want %q", err, refusal)
	}
}

// WP-2413: maybeUpload stamps the upload before it starts it, so a command
// that runs meanwhile doesn't start a second one, and the stamp the upload
// writes when it ends isn't overwritten. A start that fails shows the order:
// the stamp is there all the same.
func TestMaybeUploadStampsBeforeStart(t *testing.T) {
	c, ix := selfSpawnEnv(t)
	old := selfExe
	selfExe = func() (string, error) { return filepath.Join(ix.Root, "no-such-wp"), nil }
	t.Cleanup(func() { selfExe = old })
	c.maybeUpload(ix)
	if s := readUploadStamp(uploadStampPath(ix)); uploadDue(s, time.Now()) {
		t.Errorf("stamp after maybeUpload = %+v; the next command would start another upload", s)
	}
}

// WP-2413: a renamed test binary (go test -c -o /tmp/runner) is refused as
// well, though its path has neither ".test" nor "go-build" in it.
func TestSelfRunRefusesRenamedTestBinary(t *testing.T) {
	cur, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "custom-runner")
	if err := os.Symlink(cur, link); err != nil {
		t.Fatal(err)
	}
	// Were it started after all, it runs wp's main, not the test suite again.
	t.Setenv("WP_TEST_MAIN", "1")
	old := selfExe
	selfExe = func() (string, error) { return link, nil }
	t.Cleanup(func() { selfExe = old })
	if exe, err := selfToRun(); err == nil {
		t.Errorf("selfToRun() = %q, a renamed test binary; want an error", exe)
	}
	if err := startDetached(exec.Command(link, "version")); err == nil { // #nosec G204 -- this test binary
		t.Errorf("startDetached started a renamed test binary")
	}
}

// WP-2413 (audit 4598.11 / 4605.8): When writing payload to detachWP's stdin
// pipe fails (child closes stdin while staying alive), detachWP kills, reaps,
// and returns false rather than leaking the child process.
func TestDetachWPKillsChildOnWriteFailure(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	fakeWP := filepath.Join(dir, "wp")
	// Write our PID, close stdin (causing EPIPE on parent's write), then stay
	// alive in sleep 60 so only detachWP's Kill+Wait can terminate us.
	script := "#!/bin/sh\necho $$ > " + pidFile + "\nexec 0<&-\nexec sleep 60\n"
	if err := os.WriteFile(fakeWP, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	oldExe := selfExe
	selfExe = func() (string, error) { return fakeWP, nil }
	t.Cleanup(func() { selfExe = oldExe })

	var childPID int
	t.Cleanup(func() {
		if childPID > 0 {
			_ = syscall.Kill(childPID, syscall.SIGKILL)
		}
	})

	// 1 MiB exceeds the Linux/macOS pipe buffer so Write blocks until the child
	// closes stdin and then fails with EPIPE.
	big := bytes.Repeat([]byte("x"), 1<<20)
	if detachWP(big, nil, "statusline", "--post") {
		t.Fatalf("detachWP returned true after broken stdin pipe")
	}

	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("child never wrote pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		t.Fatalf("bad child pid %q: %v", string(b), err)
	}
	childPID = pid
	if slotPidRunning(childPID) {
		t.Fatalf("detachWP left child pid %d running after write failure", childPID)
	}
}
