//go:build !windows

package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/codeindex"
	"git.jmann.me/claude/waypoint/internal/core"
)

// WP-2413: Detached self-spawns must never re-execute a throwaway/go-test
// binary. Under `go test`, os.Executable() is .../go-build.../wp.test; spawning
// it detached with CLI positional args ("hook claude-pause --now", etc.) causes
// Go's test binary to ignore positional args and re-run the entire test suite
// recursively in the background.
//
// WP_TEST_MAIN=1 is set so a regressed spawn cannot recursively invoke m.Run(),
// and every spawner is verified synchronously with no fixed sleep window.
func TestDetachedSelfSpawnsRefuseTestBinary(t *testing.T) {
	var mu sync.Mutex
	var hits []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	wpDir := t.TempDir()
	t.Setenv("WP_TEST_MAIN", "1")
	t.Setenv("XDG_CONFIG_HOME", wpDir)
	t.Setenv("WAYPOINT_DIR", wpDir)
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "wpt_test_token")
	t.Setenv("WP_CODE_UPLOAD", "")
	t.Setenv("WP_FANOUT", "42")
	t.Setenv("WP_TASK", "WP-2413")

	// Wrap the real backgroundStart to observe every actual return value
	// synchronously without replacing its production throwawayBuild check.
	origBackgroundStart := backgroundStart
	var bgStarted atomic.Int32
	var bgCalls atomic.Int32
	backgroundStart = func(exe string, args ...string) bool {
		bgCalls.Add(1)
		ok := origBackgroundStart(exe, args...)
		if ok {
			bgStarted.Add(1)
		}
		return ok
	}
	t.Cleanup(func() { backgroundStart = origBackgroundStart })

	// 1. spawnGuardPulse (cmd/wp/quota_guard_hook.go): must refuse before backgroundStart.
	spawnGuardPulse()
	if bgCalls.Load() != 0 || bgStarted.Load() != 0 {
		t.Errorf("spawnGuardPulse attempted/started detached child under go test (calls=%d started=%d)", bgCalls.Load(), bgStarted.Load())
	}

	// 2. detachWP / spawnStatusPost (cmd/wp/hook_harness_state.go, cmd/wp/usage_statusline.go)
	payload := []byte(`{"session_id":"s1","model":"claude-sonnet-5-5","rate_limits":{"five_hour":{"used_percentage":10,"resets_at":1900000000}}}`)
	if detachWP(payload, nil, "statusline", "--post") {
		t.Errorf("detachWP returned true for test binary")
	}
	spawnStatusPost(payload)

	// 3. fanoutEnded (cmd/wp/fanout.go): delegates to real backgroundStart, which must return false.
	fanoutEnded("budget", "", 1.25)
	if bgStarted.Load() != 0 {
		t.Errorf("fanoutEnded started a detached child under go test (started=%d)", bgStarted.Load())
	}

	// 4. maybeUpload (cmd/wp/code_upload.go): returns before writing upload.json or upload.log.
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
	c.maybeUpload(&codeindex.Index{Root: repo, DBPath: filepath.Join(dbDir, "code.db")})
	if _, err := os.Stat(filepath.Join(dbDir, "upload.json")); err == nil {
		t.Errorf("maybeUpload wrote upload.json under go test (bypassed throwawayBuild)")
	}
	if _, err := os.Stat(filepath.Join(dbDir, "upload.log")); err == nil {
		t.Errorf("maybeUpload created upload.log / spawned under go test")
	}

	// 5. startPreviewKeeper (cmd/wp/preview.go)
	prevDir := t.TempDir()
	if pid, err := startPreviewKeeper(prevDir); err == nil {
		t.Errorf("startPreviewKeeper succeeded from test binary (pid=%d); want error", pid)
	}

	// 6. backgroundStart with an explicit throwaway script path
	throwawayDir := filepath.Join(t.TempDir(), "go-build99999", "b001")
	if err := os.MkdirAll(throwawayDir, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	fakeTestBin := filepath.Join(throwawayDir, "wp.test")
	if err := os.WriteFile(fakeTestBin, []byte("#!/bin/sh\necho ran > "+marker+"\n"), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	if origBackgroundStart(fakeTestBin, "hook", "claude-pause", "--now") {
		t.Errorf("backgroundStart returned true for throwaway binary %s", fakeTestBin)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Errorf("backgroundStart executed throwaway binary %s", fakeTestBin)
	}

	// 7. shipScopedCheck and runWpNextDefault refuse to exec the test binary
	t.Chdir(t.TempDir())
	if _, err := shipScopedCheck(c); err == nil {
		t.Errorf("shipScopedCheck succeeded from test binary; want error")
	}
	if _, err := runWpNextDefault(context.Background(), t.TempDir(), os.Environ(), "WP-2413", "--assigned"); err == nil {
		t.Errorf("runWpNextDefault succeeded from test binary; want error")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(hits) > 0 {
		t.Errorf("detached self-spawn(s) executed under go test and hit server: %v", hits)
	}
}

// WP-2413 (audit 4598.8): isTestBinary also catches a renamed test binary
// (e.g. `go test -c -o /tmp/custom-runner`) via the runningTests + EvalSymlinks
// check, even when the invoked path has no ".test" suffix or "go-build" segment.
func TestIsTestBinaryCatchesRenamedSelf(t *testing.T) {
	cur, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "custom-runner")
	if err := os.Symlink(cur, link); err != nil {
		t.Fatal(err)
	}
	if !isTestBinary(link) {
		t.Errorf("isTestBinary(%q) = false while runningTests=true; want true", link)
	}
	prev := runningTests
	runningTests = false
	t.Cleanup(func() { runningTests = prev })
	if isTestBinary(link) {
		t.Errorf("isTestBinary(%q) = true while runningTests=false; want false", link)
	}
}

// WP-2413 (audit 4598.11): When writing payload to detachWP's stdin pipe fails
// (e.g. child closes stdin / exits before reading), detachWP kills, reaps, and
// returns false.
func TestDetachWPKillsChildOnWriteFailure(t *testing.T) {
	dir := t.TempDir()
	fakeWP := filepath.Join(dir, "wp")
	if err := os.WriteFile(fakeWP, []byte("#!/bin/sh\nexec 0<&-\nexit 0\n"), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	oldExe := selfExe
	selfExe = func() (string, error) { return fakeWP, nil }
	t.Cleanup(func() { selfExe = oldExe })

	// 1 MiB exceeds the Linux/macOS pipe buffer so Write hits EPIPE once the
	// child closes stdin and exits.
	big := bytes.Repeat([]byte("x"), 1<<20)
	if detachWP(big, nil, "statusline", "--post") {
		t.Fatalf("detachWP returned true after broken stdin pipe")
	}
}

// Positive check: real (non-throwaway) binaries still spawn detached as expected.
func TestDetachedSelfSpawnsAllowRealBinary(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "invocations")
	fakeWP := filepath.Join(dir, "wp")
	script := "#!/bin/sh\nstdin=$(cat)\nprintf '%s|%s\\n' \"$*\" \"$stdin\" >> " + out + "\n"
	if err := os.WriteFile(fakeWP, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}

	oldExe := selfExe
	selfExe = func() (string, error) { return fakeWP, nil }
	t.Cleanup(func() { selfExe = oldExe })

	spawnGuardPulse()
	spawnStatusPost([]byte(`{"ok":1}`))

	waitFor(t, "fake wp detached invocations", 5*time.Second, func() bool {
		b, err := os.ReadFile(out)
		if err != nil {
			return false
		}
		s := string(b)
		return strings.Contains(s, "hook claude-pause --now|") &&
			strings.Contains(s, `statusline --post|{"ok":1}`)
	})
}

// WP-2413: Cancelling a runner's context while a polling shell loop job (like
// TestRunLoopUpdatesDrainsAndRestarts's `while [ ! -f flag ]`) is running must
// terminate the child shell process even when the release flag is never written.
func TestRunLoopCleansUpShellJobOnEarlyCancel(t *testing.T) {
	e := newEnv(t)
	me := e.runnerUser("robin")
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	flag := filepath.Join(dir, "never-created")
	ctx := context.Background()

	if _, err := e.svc.RegisterRunner(ctx, me, core.RunnerRegistration{Name: "box", AllowedDirs: []string{dir}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.EnqueueRunnerJob(ctx, me, core.RunnerJobInput{
		Kind:  core.JobCommand,
		Input: cmdJobInput("echo $$ > "+pidFile+"; while [ -d "+dir+" ] && [ ! -f "+flag+" ]; do sleep 0.1; done", dir),
	}); err != nil {
		t.Fatal(err)
	}

	rctx, cancel := context.WithCancel(ctx)
	var out syncBuffer
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		_ = runRunner(rctx, &cli{dir: e.dir, out: &out, err: &out}, runnerOpts{
			Name: "box", Allow: []string{dir}, MaxJobs: 1, PollWait: -1,
			NoUsageSync: true, NoPrep: true, NoAutoUpdate: true, CacheDir: t.TempDir(),
		})
	}()
	var childPID int
	t.Cleanup(func() {
		cancel()
		select {
		case <-exited:
		case <-time.After(15 * time.Second):
		}
		if childPID > 0 {
			_ = syscall.Kill(childPID, syscall.SIGKILL)
		}
	})

	waitFor(t, "shell loop child to write its pid", 15*time.Second, func() bool {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || pid <= 0 {
			return false
		}
		childPID = pid
		return true
	})

	// Simulate early failure/timeout: cancel the runner without writing flag.
	cancel()
	select {
	case <-exited:
	case <-time.After(15 * time.Second):
		t.Fatalf("runner did not stop after cancel\n%s", out.String())
	}

	waitFor(t, "shell loop child to exit after runner cancel", 5*time.Second, func() bool {
		return !slotPidRunning(childPID)
	})
}
