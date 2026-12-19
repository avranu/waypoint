package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

// WP-904 / Audit 4897.1, 4897.3, 4897.5, 4897.15, 4897.21, 4897.29, 4897.30.
func TestRunnerAllowStateReconciliationAndSafety(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("WAYPOINT_SESSION", "")
	t.Setenv("WAYPOINT_UNATTENDED", "")
	t.Setenv("CLAUDECODE", "")

	dirA := t.TempDir()
	dirB := t.TempDir()
	dirC := t.TempDir()

	var out bytes.Buffer
	c := &cli{dir: cfgDir, out: &out, err: &out, cfg: Config{Server: "https://wp.example"}}

	// 1. Terminal runner (no installed service): wp runner allow B preserves CLI --allow A (4897.3).
	if err := cmdRunnerAllow(c, []string{dirB}); err != nil {
		t.Fatalf("terminal allow: %v", err)
	}
	eff := effectiveAllowedFromState([]string{dirA}, "box", readRunnerState(c), nil)
	if !slices.Contains(eff, dirA) || !slices.Contains(eff, dirB) {
		t.Fatalf("terminal runner dropped CLI root: got %v, want %s and %s", eff, dirA, dirB)
	}

	// 2. Managed runner: disallow survives self-update (effectiveAllowedFromState overrides old CLI flags, 4897.1)
	// and a deleted directory does not block disallowing another directory (4897.5).
	dirDeleted := filepath.Join(t.TempDir(), "gone")
	if err := os.MkdirAll(dirDeleted, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := c.updateState(func(s *State) {
		s.Runner = &runnerInstalled{Name: "runner1", Allow: []string{dirA, dirDeleted}, AllowManaged: true}
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dirDeleted); err != nil {
		t.Fatal(err)
	}
	if err := cmdRunnerDisallow(c, []string{dirA}); err != nil {
		t.Fatalf("disallow with deleted sibling: %v", err)
	}
	// Simulates restartSelf re-execing with original `--allow dirA --allow dirDeleted`.
	afterRestart := effectiveAllowedFromState([]string{dirA, dirDeleted}, "runner1", readRunnerState(c), nil)
	if len(afterRestart) != 0 {
		t.Fatalf("after disallow + restartSelf, expected empty allowed list, got %v", afterRestart)
	}

	// 3. Both allow and disallow refuse running inside an agent shell (4897.21).
	t.Setenv("WAYPOINT_SESSION", "s-123")
	if err := cmdRunnerAllow(c, []string{dirC}); err == nil || !strings.Contains(err.Error(), "agent shell") {
		t.Fatalf("allow in agent shell: %v", err)
	}
	if err := cmdRunnerDisallow(c, []string{dirC}); err == nil || !strings.Contains(err.Error(), "agent shell") {
		t.Fatalf("disallow in agent shell: %v", err)
	}
	t.Setenv("WAYPOINT_SESSION", "")

	// 4. Authoritative work-dir refusal: refuses actual cache/work, allows unrelated .../runner/work/job1-2 (4897.30).
	cacheDir := t.TempDir()
	t.Setenv("WAYPOINT_RUNNER_CACHE", cacheDir)
	realJobDir := filepath.Join(cacheDir, "work", "job22121-4112851049")
	unrelatedDir := filepath.Join(t.TempDir(), "runner", "work", "job1-2")
	for _, d := range []string{realJobDir, unrelatedDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := cmdRunnerAllow(c, []string{realJobDir}); err == nil || !strings.Contains(err.Error(), "temporary work directory") {
		t.Fatalf("real job workdir should be refused: %v", err)
	}
	if err := cmdRunnerAllow(c, []string{unrelatedDir}); err != nil {
		t.Fatalf("unrelated dir outside cache should be allowed: %v", err)
	}

	// 5. Direct mergeAllowedDirs deduplication and removal check (4897.21).
	merged := mergeAllowedDirs([]string{dirA, dirB, dirA}, []string{dirC, dirB}, []string{dirB})
	if !slices.Equal(merged, []string{dirA, dirC}) {
		t.Fatalf("mergeAllowedDirs = %v, want [%s %s]", merged, dirA, dirC)
	}

	// 6. resolveDir includes current allowed roots and wp runner allow command (4897.29),
	// and rejects runner job worktrees without suggesting wp runner allow (4896.9).
	if _, err := resolveDir(dirC, []string{dirA, dirB}); err == nil ||
		!strings.Contains(err.Error(), dirA) || !strings.Contains(err.Error(), "wp runner allow") {
		t.Fatalf("resolveDir error = %v", err)
	}
	if _, err := resolveDir(realJobDir, []string{dirA}); err == nil ||
		!strings.Contains(err.Error(), "temporary runner job worktree") || strings.Contains(err.Error(), "wp runner allow") {
		t.Fatalf("resolveDir job worktree error = %v", err)
	}
	// Custom runner CacheDir overrides WAYPOINT_RUNNER_CACHE when detecting job worktrees (c10590).
	customCache := t.TempDir()
	customJobDir := filepath.Join(customCache, "work", "job99-custom")
	if err := os.MkdirAll(customJobDir, 0o755); err != nil {
		t.Fatal(err)
	}
	procCustom := &runnerProc{opts: runnerOpts{CacheDir: customCache}, allowed: []string{dirA}}
	if _, err := procCustom.resolveDir(customJobDir); err == nil ||
		!strings.Contains(err.Error(), "temporary runner job worktree") || strings.Contains(err.Error(), "wp runner allow") {
		t.Fatalf("procCustom.resolveDir custom CacheDir job worktree error = %v", err)
	}

	// Foreground CLI roots + AllowAdded exceeding maxRunnerAllowedDirs is capped at 50 (c10596).
	baseRoot := t.TempDir()
	var cliRoots, addedRoots []string
	for i := range 30 {
		d1 := filepath.Join(baseRoot, "cli", string(rune('a'+i/26))+string(rune('a'+i%26)))
		d2 := filepath.Join(baseRoot, "add", string(rune('a'+i/26))+string(rune('a'+i%26)))
		if err := os.MkdirAll(d1, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(d2, 0o755); err != nil {
			t.Fatal(err)
		}
		cliRoots = append(cliRoots, d1)
		addedRoots = append(addedRoots, d2)
	}
	capped := effectiveAllowedFromState(cliRoots, "box", &runnerInstalled{AllowAdded: addedRoots}, nil)
	if len(capped) != maxRunnerAllowedDirs {
		t.Fatalf("effectiveAllowedFromState len = %d, want capped at %d", len(capped), maxRunnerAllowedDirs)
	}

	// 7. replacePlistAllow preserves EnvironmentVariables and updates --allow in-place (#10582).
	plist := "<?xml version=\"1.0\"?>\n<plist version=\"1.0\"><dict>\n" +
		"\t<key>Label</key><string>net.example.waypoint.runner</string>\n" +
		"\t<key>ProgramArguments</key>\n\t<array>\n" +
		"\t\t<string>/usr/local/bin/wp</string>\n\t\t<string>runner</string>\n" +
		"\t\t<string>--allow</string>\n\t\t<string>" + dirA + "</string>\n" +
		"\t\t<string>--max-jobs</string>\n\t\t<string>2</string>\n\t</array>\n" +
		"\t<key>EnvironmentVariables</key><dict><key>CUSTOM</key><string>1</string></dict>\n" +
		"</dict></plist>\n"
	updatedPlist, ok := replacePlistAllow(plist, []string{dirA, dirB})
	if !ok {
		t.Fatal("replacePlistAllow returned ok=false")
	}
	for _, want := range []string{dirA, dirB, "<string>--max-jobs</string>", "<key>CUSTOM</key><string>1</string>"} {
		if !strings.Contains(updatedPlist, want) {
			t.Errorf("updated plist missing %q:\n%s", want, updatedPlist)
		}
	}
}

func TestRunnerProcRunAllowOpsEnforcesHostInvariants(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dirA := t.TempDir()
	dirB := t.TempDir()
	cacheDir := t.TempDir()
	jobDir := filepath.Join(cacheDir, "work", "job99-12345")
	if err := os.MkdirAll(jobDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var regDirs [][]string
	var failReg atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/runner/register" {
			if failReg.Load() {
				http.Error(w, `{"error":"a runner can allow at most 50 directories"}`, http.StatusBadRequest)
				return
			}
			var body struct {
				AllowedDirs []string `json:"allowed_dirs"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			regDirs = append(regDirs, body.AllowedDirs)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":1,"server_version":"v0.195.0"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	// 1. Checkout-only runner (zero local --allow dirs) refuses remote allow ops and logs locally (4897.23).
	var zeroLog bytes.Buffer
	zero := &runnerProc{
		c:     &cli{dir: t.TempDir(), out: &zeroLog, err: &zeroLog, cfg: Config{Server: srv.URL, Token: "tok"}},
		opts:  runnerOpts{Name: "checkout-only", MaxJobs: 1, CacheDir: cacheDir},
		clis:  []runnerCLI{},
		freed: make(chan struct{}, 1),
		host:  "checkout-only",
		id:    1,
	}
	zero.runAllowOps(context.Background(), []core.RunnerAllowOp{{ID: 1, Dir: dirB}})
	done, _ := zero.takeAllowDone()
	if len(done) != 1 || !strings.Contains(done[0].Error, "no local --allow directories") || len(zero.allowedDirs()) != 0 {
		t.Fatalf("zero-allow runner should refuse remote allow: done=%+v allowed=%v", done, zero.allowedDirs())
	}
	if !strings.Contains(zeroLog.String(), "Refused live allow") {
		t.Errorf("expected local refusal log, got %q", zeroLog.String())
	}

	// 2. Runner with local --allow dir accepts valid dirB, refuses jobDir and missing dir, re-registers with dirA+dirB.
	var pLog bytes.Buffer
	p := &runnerProc{
		c:       &cli{dir: t.TempDir(), out: &pLog, err: &pLog, cfg: Config{Server: srv.URL, Token: "tok"}},
		opts:    runnerOpts{Name: "runner1", MaxJobs: 1, CacheDir: cacheDir},
		allowed: []string{dirA},
		clis:    []runnerCLI{},
		freed:   make(chan struct{}, 1),
		host:    "runner1",
		id:      1,
	}
	p.runAllowOps(context.Background(), []core.RunnerAllowOp{
		{ID: 10, Dir: jobDir},
		{ID: 11, Dir: filepath.Join(dirB, "does-not-exist")},
		{ID: 12, Dir: dirB},
	})
	done, _ = p.takeAllowDone()
	if len(done) != 3 {
		t.Fatalf("expected 3 results, got %+v", done)
	}
	if !strings.Contains(done[0].Error, "temporary runner job worktree") {
		t.Errorf("jobDir result = %+v", done[0])
	}
	if done[1].Error == "" {
		t.Errorf("missing dir should fail, got %+v", done[1])
	}
	if done[2].Error != "" || done[2].Resolved != filepath.ToSlash(dirB) {
		t.Errorf("valid dirB result = %+v", done[2])
	}
	if !slices.Contains(p.allowedDirs(), dirB) || !slices.Contains(p.allowedDirs(), dirA) {
		t.Fatalf("runner allowedDirs = %v", p.allowedDirs())
	}
	mu.Lock()
	gotReg := slices.Clone(regDirs)
	mu.Unlock()
	if len(gotReg) == 0 || !slices.Contains(gotReg[len(gotReg)-1], filepath.ToSlash(dirB)) {
		t.Fatalf("expected re-register with %s, got %v", dirB, gotReg)
	}

	// 3. Re-allowing an already-allowed dir is a no-op that skips /runner/register (#10583).
	mu.Lock()
	regsBeforeNoop := len(regDirs)
	mu.Unlock()
	p.runAllowOps(context.Background(), []core.RunnerAllowOp{{ID: 121, Dir: dirB}})
	done, _ = p.takeAllowDone()
	if len(done) != 1 || done[0].Error != "" || done[0].Resolved != filepath.ToSlash(dirB) {
		t.Fatalf("already-allowed noop result = %+v", done)
	}
	mu.Lock()
	regsAfterNoop := len(regDirs)
	mu.Unlock()
	if regsAfterNoop != regsBeforeNoop {
		t.Fatalf("already-allowed op re-registered unnecessarily: before=%d after=%d", regsBeforeNoop, regsAfterNoop)
	}

	// 4. Register failure rolls back p.allowed and returns error in allowDone (4897.15).
	dirC := t.TempDir()
	failReg.Store(true)
	p.runAllowOps(context.Background(), []core.RunnerAllowOp{{ID: 13, Dir: dirC}})
	done, _ = p.takeAllowDone()
	if len(done) != 1 || done[0].Error == "" || slices.Contains(p.allowedDirs(), dirC) {
		t.Fatalf("register failure should roll back and report error: done=%+v allowed=%v", done, p.allowedDirs())
	}
	// The failed op leaves nothing saved for the state watcher to apply later (c10761).
	st := readRunnerState(p.c)
	if st == nil || slices.Contains(st.AllowAdded, dirC) || slices.Contains(st.Allow, dirC) || !slices.Contains(st.AllowAdded, dirB) {
		t.Fatalf("register failure must take the saved directory back and keep earlier ones: state=%+v", st)
	}
	p.syncAllowedFromState(context.Background())
	if slices.Contains(p.allowedDirs(), dirC) {
		t.Fatalf("a failed live allow took effect on the next state sync: allowed=%v", p.allowedDirs())
	}
	// The server is told the list again once it answers, in case it took the failed registration.
	if !p.allowAnnounceDue.Load() {
		t.Fatal("a failed registration should be due again")
	}
	failReg.Store(false)
	p.retryAnnounceAllowed(context.Background())
	mu.Lock()
	lastReg := slices.Clone(regDirs[len(regDirs)-1])
	mu.Unlock()
	if p.allowAnnounceDue.Load() || slices.Contains(lastReg, filepath.ToSlash(dirC)) || !slices.Contains(lastReg, filepath.ToSlash(dirB)) {
		t.Fatalf("retry should register the rolled-back list: due=%v last=%v", p.allowAnnounceDue.Load(), lastReg)
	}

	// 5. Concurrent runAllowOps calls are serialized safely without racing (#10576).
	failReg.Store(false)
	dirD := t.TempDir()
	dirE := t.TempDir()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		p.runAllowOps(context.Background(), []core.RunnerAllowOp{{ID: 14, Dir: dirD}})
	}()
	go func() {
		defer wg.Done()
		p.runAllowOps(context.Background(), []core.RunnerAllowOp{{ID: 15, Dir: dirE}})
	}()
	wg.Wait()
	done, _ = p.takeAllowDone()
	if len(done) != 2 || !slices.Contains(p.allowedDirs(), dirD) || !slices.Contains(p.allowedDirs(), dirE) {
		t.Fatalf("concurrent runAllowOps failed: done=%+v allowed=%v", done, p.allowedDirs())
	}

	// 6. State persistence failure rolls back p.allowed, re-announces prior list, and reports error (c10589).
	badCfgDir := t.TempDir()
	// Make state.json a directory so updateState fails to write it.
	if err := os.Mkdir(filepath.Join(badCfgDir, "state.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	var badLog bytes.Buffer
	pBad := &runnerProc{
		c:       &cli{dir: badCfgDir, out: &badLog, err: &badLog, cfg: Config{Server: srv.URL, Token: "tok"}},
		opts:    runnerOpts{Name: "runner-bad-state", MaxJobs: 1, CacheDir: cacheDir},
		allowed: []string{dirA},
		clis:    []runnerCLI{},
		freed:   make(chan struct{}, 1),
		host:    "runner-bad-state",
		id:      1,
	}
	dirF := t.TempDir()
	pBad.runAllowOps(context.Background(), []core.RunnerAllowOp{{ID: 16, Dir: dirF}})
	done, _ = pBad.takeAllowDone()
	if len(done) != 1 || !strings.Contains(done[0].Error, "saving allowed directory failed") || slices.Contains(pBad.allowedDirs(), dirF) {
		t.Fatalf("persist failure should roll back and report error: done=%+v allowed=%v", done, pBad.allowedDirs())
	}
}

// WP-904 / Audit 4897.12, 4897.22: poll allow_done 400 retry preserves results
// when retry also fails, and drops allow_done only when retry without it succeeds.
func TestPollAllowDoneRetryAndRestore(t *testing.T) {
	var mode atomic.Int32 // 0: always 400; 1: reject allow_done with 400, accept without
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/runner/poll" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			_, hasAllowDone := body["allow_done"]
			if mode.Load() == 0 {
				http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
				return
			}
			if hasAllowDone {
				http.Error(w, `{"error":"json: unknown field \"allow_done\""}`, http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"cancel":[],"server_version":"v0.194.6"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	p := &runnerProc{
		c:             &cli{out: &bytes.Buffer{}, err: &bytes.Buffer{}, cfg: Config{Server: srv.URL, Token: "tok"}},
		opts:          runnerOpts{Name: "runner1", MaxJobs: 1, PollWait: 0},
		id:            1,
		serverVersion: "v0.194.6",
		allowDone:     []core.RunnerAllowResult{{ID: 42, Error: "boom"}},
	}

	// Case 1: both attempts fail with 400 -> allowDone is restored, not lost!
	mode.Store(0)
	if _, err := p.poll(context.Background(), 1, []string{laneHeavy}); err == nil {
		t.Fatal("expected poll error")
	}
	if len(p.allowDone) != 1 || p.allowDone[0].ID != 42 || p.noAllowDone {
		t.Fatalf("failed retry must restore allowDone and not latch noAllowDone: done=%+v latch=%v", p.allowDone, p.noAllowDone)
	}

	// Case 2: server rejects allow_done with 400, accepts retry without it -> latches noAllowDone.
	mode.Store(1)
	if _, err := p.poll(context.Background(), 1, []string{laneHeavy}); err != nil {
		t.Fatalf("expected legacy fallback poll to succeed: %v", err)
	}
	if !p.noAllowDone || len(p.allowDone) != 0 {
		t.Fatalf("legacy fallback should latch noAllowDone and drop allowDone: done=%+v latch=%v", p.allowDone, p.noAllowDone)
	}
}
