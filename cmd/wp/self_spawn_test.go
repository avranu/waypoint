//go:build !windows

package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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
// WP_TEST_MAIN=1 is set here so that, before the fix, a leaked self-spawn
// executes the single CLI subcommand against the local httptest server instead
// of recursively launching m.Run().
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

	gotHits := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := make([]string, len(hits))
		copy(out, hits)
		return out
	}

	// 1. spawnGuardPulse (cmd/wp/quota_guard_hook.go)
	spawnGuardPulse()

	// 2. spawnStatusPost (cmd/wp/usage_statusline.go)
	spawnStatusPost([]byte(`{"session_id":"s1","model":"claude-sonnet-5-5","rate_limits":{"five_hour":{"used_percentage":10,"resets_at":1900000000}}}`))

	// 3. fanoutEnded (cmd/wp/fanout.go)
	fanoutEnded("budget", "", 1.25)

	// 4. maybeUpload (cmd/wp/code_upload.go) on a clean checkout on its default branch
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
	if backgroundStart(fakeTestBin, "hook", "claude-pause", "--now") {
		t.Errorf("backgroundStart returned true for throwaway binary %s", fakeTestBin)
	}

	// 7. shipScopedCheck refuses to exec the test binary
	t.Chdir(t.TempDir())
	if _, err := shipScopedCheck(c); err == nil {
		t.Errorf("shipScopedCheck succeeded from test binary; want error")
	}

	// Give any leaked detached child a short window to hit the server or write
	// files before asserting nothing spawned.
	deadline := time.Now().Add(600 * time.Millisecond)
	for time.Now().Before(deadline) {
		if len(gotHits()) > 0 {
			break
		}
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if _, err := os.Stat(filepath.Join(dbDir, "upload.log")); err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	if h := gotHits(); len(h) > 0 {
		t.Errorf("detached self-spawn(s) executed under go test and hit server: %v", h)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Errorf("backgroundStart executed throwaway binary %s", fakeTestBin)
	}
	if _, err := os.Stat(filepath.Join(dbDir, "upload.log")); err == nil {
		t.Errorf("maybeUpload created upload.log / spawned under go test")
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
		return !processAlive(childPID)
	})
}
