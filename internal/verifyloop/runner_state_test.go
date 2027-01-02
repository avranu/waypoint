package verifyloop

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestFlockLockingAndFreshOrdering(t *testing.T) {
	stateDir := t.TempDir()

	// Pre-populate state.json to verify lock contention prevents --fresh from wiping it.
	seed := NewInitialState("seed")
	seed.Order = []string{"item-1"}
	seed.Items["item-1"] = &ItemRecord{ID: "item-1", Status: StatusPending, UpdatedAt: time.Now().UTC()}
	if err := SaveStateAtomic(stateDir, seed); err != nil {
		t.Fatal(err)
	}

	lock, err := AcquireStateLock(stateDir)
	if err != nil {
		t.Fatalf("first AcquireStateLock failed: %v", err)
	}

	// Second acquire fails while held.
	if _, err := AcquireStateLock(stateDir); err == nil {
		t.Fatal("expected second AcquireStateLock to fail while lock held")
	}

	// RunVerifyLoop with Fresh: true MUST fail to acquire lock BEFORE resetting state.json!
	cfg := DefaultConfig("test", stateDir)
	cfg.Fresh = true
	_, runErr := RunVerifyLoop(context.Background(), RunOptions{
		Config:  cfg,
		Adapter: &stubAdapter{name: "test"},
	})
	if runErr == nil {
		t.Fatal("expected RunVerifyLoop(--fresh) to fail while another process holds state.lock")
	}
	loaded, err := LoadState(stateDir, "test")
	if err != nil {
		t.Fatalf("LoadState after blocked --fresh: %v", err)
	}
	if _, exists := loaded.Items["item-1"]; !exists {
		t.Fatal("blocked --fresh wiped existing state.json before acquiring lock!")
	}

	if err := lock.Release(); err != nil {
		t.Fatalf("Release lock: %v", err)
	}

	// Once released, ResetStateForFreshRun clears all run artifacts cleanly.
	for _, extra := range []string{
		HeartbeatFilePath(stateDir),
		filepath.Join(stateDir, "verify-summary.json"),
		filepath.Join(stateDir, "REPORT.md"),
		filepath.Join(stateDir, "apply-actions.sh"),
	} {
		if err := os.WriteFile(extra, []byte("old\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	itemDir := ItemStepDir(stateDir, "item-1")
	if err := os.MkdirAll(itemDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(itemDir, "evidence.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	lock2, err := AcquireStateLock(stateDir)
	if err != nil {
		t.Fatalf("AcquireStateLock after release: %v", err)
	}
	defer lock2.Release()

	if err := ResetStateForFreshRun(stateDir); err != nil {
		t.Fatalf("ResetStateForFreshRun: %v", err)
	}
	for _, gone := range []string{
		StateFilePath(stateDir),
		HeartbeatFilePath(stateDir),
		filepath.Join(stateDir, "verify-summary.json"),
		filepath.Join(stateDir, "REPORT.md"),
		filepath.Join(stateDir, "apply-actions.sh"),
		filepath.Join(stateDir, "items"),
	} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("expected %s removed by ResetStateForFreshRun, got err=%v", gone, err)
		}
	}
}

func TestUpsertItemsSourceVersionInvalidation(t *testing.T) {
	st := NewInitialState("test")
	UpsertItems(st, []DiscoveredItem{
		{ID: "A", Key: "WP-1", Title: "Item A", SourceVersion: "v1"},
		{ID: "B", Key: "WP-2", Title: "Item B", SourceVersion: "v1"},
	}, UpsertOptions{TerminalAppliedStatus: "applied"})

	st.Items["A"].Status = "done"
	st.Items["A"].Stage0Raw = json.RawMessage(`{"cached":true}`)
	st.Items["A"].Stages["stage1"] = StageResult{OK: true}
	st.Items["B"].Status = "done"

	// A changes version -> invalidated and reset to pending; B disappears -> closed_external.
	UpsertItems(st, []DiscoveredItem{
		{ID: "A", Key: "WP-1", Title: "Item A edited", SourceVersion: "v2"},
	}, UpsertOptions{TerminalAppliedStatus: "applied"})

	if st.Items["A"].Status != StatusPending || len(st.Items["A"].Stage0Raw) != 0 || len(st.Items["A"].Stages) != 0 {
		t.Fatalf("expected item A reset on SourceVersion change, got %+v", st.Items["A"])
	}
	if st.Items["A"].SourceVersion != "v2" || st.Items["A"].Rounds != 0 {
		t.Fatalf("expected item A version=v2 rounds=0 (fresh round budget), got %+v", st.Items["A"])
	}
	if st.Items["B"].Status != StatusClosedExternal {
		t.Fatalf("expected vanished item B -> closed_external, got %q", st.Items["B"].Status)
	}

	// B reappears -> reset to pending.
	UpsertItems(st, []DiscoveredItem{
		{ID: "A", Key: "WP-1", SourceVersion: "v2"},
		{ID: "B", Key: "WP-2", SourceVersion: "v1"},
	}, UpsertOptions{TerminalAppliedStatus: "applied"})
	if st.Items["B"].Status != StatusPending {
		t.Fatalf("expected reappearing item B -> pending, got %q", st.Items["B"].Status)
	}
}

func TestRunSingleAttemptHostLogIsolationAndProcessGroupCancel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix process-group cancellation test")
	}
	stateDir := t.TempDir()
	stepDir := filepath.Join(stateDir, "items", "x", "work", "s1")

	// 1. Refuses log path inside container-mounted stepDir (7680.1).
	cfg := DefaultConfig("test", stateDir)
	cfg.SandboxMode = SandboxHost
	cfg.AllowUnsafeHost = true
	cfg.OpenCodeBin = "/bin/sh"
	badRes := RunSingleAttempt(context.Background(), AttemptOptions{
		Config:          cfg,
		Model:           "basalt-eshu/qwen4-35b",
		StepDir:         stepDir,
		LogPath:         filepath.Join(stepDir, "bad.log"),
		WorkspaceAccess: AccessRO,
		Title:           "bad-log-loc",
	})
	if badRes.OK || !strings.Contains(badRes.Error, "refusing to write host log") {
		t.Fatalf("expected refusal when LogPath overlaps stepDir, got %+v", badRes)
	}

	// 2. Spawns child + grandchild in own session (Setsid) and cancels via ctx:
	//    verifies -pgid killed BEFORE cmd.Wait() returns, log written to HostLogDir,
	//    and zero race on monitor goroutine / logFile.Close().
	fakeBin := filepath.Join(t.TempDir(), "fake-opencode.sh")
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	script := "#!/bin/sh\nsleep 30 &\necho $! > " + pidFile + "\necho started\nwait\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg.OpenCodeBin = fakeBin
	cfg.Timeouts.HeartbeatInterval = 20 * time.Millisecond
	cfg.Timeouts.KillGrace = 150 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	var hbMu sync.Mutex
	hbCount := 0

	doneCh := make(chan AttemptResult, 1)
	go func() {
		doneCh <- RunSingleAttempt(ctx, AttemptOptions{
			Config:                   cfg,
			Model:                    "basalt-eshu/qwen4-35b",
			Prompt:                   "hello",
			StepDir:                  stepDir,
			WorkspaceAccess:          AccessRO,
			Title:                    "cancel-test",
			ItemID:                   "item-cancel",
			StageID:                  "stage1",
			HardTimeout:              15 * time.Second,
			EnableStallInvestigation: true,
			OnHeartbeat: func(Heartbeat) {
				hbMu.Lock()
				hbCount++
				hbMu.Unlock()
			},
		})
	}()

	// Wait until grandchild PID file appears.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(pidFile); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()

	res := <-doneCh
	if res.OK || !res.Canceled {
		t.Fatalf("expected Canceled attempt result, got %+v", res)
	}
	// Verify grandchild process in the session/process group was killed BEFORE Wait returned.
	if rawPID, readErr := os.ReadFile(pidFile); readErr == nil {
		if gcPID, parseErr := strconv.Atoi(strings.TrimSpace(string(rawPID))); parseErr == nil && gcPID > 1 {
			if processAlive(gcPID) {
				t.Fatalf("grandchild pid %d survived process-group cancellation", gcPID)
			}
		}
	}
	if !strings.HasPrefix(res.LogPath, HostLogDirPath(stateDir)) {
		t.Fatalf("expected log path inside HostLogDir %s, got %s", HostLogDirPath(stateDir), res.LogPath)
	}
	logBytes, err := os.ReadFile(res.LogPath)
	if err != nil || !strings.Contains(string(logBytes), "WORKER EXIT") {
		t.Fatalf("expected host log finalized with exit footer, err=%v content=%q", err, string(logBytes))
	}
	hbMu.Lock()
	gotHB := hbCount
	hbMu.Unlock()
	if gotHB == 0 {
		t.Fatal("expected at least one heartbeat emitted")
	}
}

func TestRunValidatedStageRecoveryAndPaidFallbackGating(t *testing.T) {
	dir := t.TempDir()
	outFile := filepath.Join(dir, "out.json")
	rules := EnvelopeRules{
		StageLabel:       "Audit",
		AllowedVerdicts:  []string{"PASS", "FAIL"},
		MinSummaryLength: 20,
	}

	// 1. Recovery turn succeeds after clean exit with invalid JSON; paid model NEVER called.
	var calls []string
	cfg := DefaultConfig("test", dir)
	cfg.AllowGoFallback = true
	res := RunValidatedStage(context.Background(), StageRunOptions{
		Config: cfg,
		ModelSpec: ModelSpec{
			Model:         "opencode/free-1",
			PaidFallbacks: []string{"opencode-go/paid-1"},
		},
		Prompt:        "check item",
		OutputFile:    outFile,
		EnvelopeRules: rules,
		StepDir:       dir,
		Title:         "stage1",
		AttemptRunner: func(_ context.Context, opts AttemptOptions) AttemptResult {
			calls = append(calls, opts.Model+":"+opts.Title)
			if len(calls) == 1 {
				return AttemptResult{OK: true, ExitCode: 0, Model: opts.Model, OutputTail: "not json at all"}
			}
			return AttemptResult{
				OK:         true,
				ExitCode:   0,
				Model:      opts.Model,
				OutputTail: `{"final":true,"verdict":"PASS","confidence":"high","summary":"Recovered with valid structured JSON output."}`,
			}
		},
	})
	if !res.OK || !res.Recovered || res.Model != "opencode/free-1" {
		t.Fatalf("expected recovered PASS on free model, got %+v", res)
	}
	if len(calls) != 2 || strings.Contains(strings.Join(calls, ","), "paid-1") {
		t.Fatalf("unexpected call sequence: %v", calls)
	}

	// 2. Paid fallback IS used ONLY when ALL free models fail with confirmed rate limit.
	calls = nil
	res = RunValidatedStage(context.Background(), StageRunOptions{
		Config: cfg,
		ModelSpec: ModelSpec{
			Model:         "opencode/free-1",
			FreeFallbacks: []string{"opencode/free-2"},
			PaidFallbacks: []string{"opencode-go/paid-1"},
		},
		Prompt:        "check item",
		OutputFile:    outFile,
		EnvelopeRules: rules,
		StepDir:       dir,
		Title:         "stage2",
		AttemptRunner: func(_ context.Context, opts AttemptOptions) AttemptResult {
			calls = append(calls, opts.Model)
			if strings.HasPrefix(opts.Model, "opencode/") {
				return AttemptResult{OK: false, ExitCode: 1, Model: opts.Model, RateLimited: true, RateLimitMatch: "free usage limit reached"}
			}
			return AttemptResult{
				OK:         true,
				ExitCode:   0,
				Model:      opts.Model,
				OutputTail: `{"final":true,"verdict":"PASS","confidence":"high","summary":"Paid fallback succeeded after all free models hit quota."}`,
			}
		},
	})
	if !res.OK || res.Model != "opencode-go/paid-1" {
		t.Fatalf("expected paid fallback success, got %+v", res)
	}
	if len(calls) != 3 {
		t.Fatalf("expected free-1, free-2, paid-1 calls, got %v", calls)
	}

	// 3. Strict exit-code check: non-zero exit with valid JSON file on disk is REJECTED.
	res = RunValidatedStage(context.Background(), StageRunOptions{
		Config:        cfg,
		ModelSpec:     ModelSpec{Model: "basalt-eshu/qwen4"},
		Prompt:        "check",
		OutputFile:    outFile,
		EnvelopeRules: rules,
		StepDir:       dir,
		Title:         "stage3",
		AttemptRunner: func(_ context.Context, opts AttemptOptions) AttemptResult {
			if wErr := os.WriteFile(outFile, []byte(`{"final":true,"verdict":"PASS","confidence":"high","summary":"Should not be accepted on exit code 1."}`), 0o600); wErr != nil {
				t.Errorf("write outFile: %v", wErr)
			}
			return AttemptResult{OK: false, ExitCode: 1, Model: opts.Model}
		},
	})
	if res.OK {
		t.Fatal("expected non-zero exit code to be rejected even when output file exists")
	}
}

func TestRollingTailBuffer(t *testing.T) {
	b := NewRollingTailBuffer(8)
	if _, err := b.Write([]byte("12345")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write([]byte("67890")); err != nil {
		t.Fatal(err)
	}
	if got := b.String(); got != "34567890" {
		t.Fatalf("expected tail 34567890, got %q", got)
	}
	if _, err := b.Write([]byte("abcdefghijkl")); err != nil {
		t.Fatal(err)
	}
	if got := b.String(); got != "efghijkl" {
		t.Fatalf("expected tail efghijkl, got %q", got)
	}
}

func TestRunValidatedStagePropagatesTimeoutReason(t *testing.T) {
	dir := t.TempDir()
	outFile := filepath.Join(dir, "out.json")
	rules := EnvelopeRules{StageLabel: "Audit", AllowedVerdicts: []string{"PASS", "FAIL"}, MinSummaryLength: 20}
	cfg := DefaultConfig("test", dir)

	// 1. Primary attempt timeout reason propagated.
	res := RunValidatedStage(context.Background(), StageRunOptions{
		Config:        cfg,
		ModelSpec:     ModelSpec{Model: "basalt-eshu/qwen4"},
		Prompt:        "check",
		OutputFile:    outFile,
		EnvelopeRules: rules,
		StepDir:       dir,
		Title:         "timeout-primary",
		AttemptRunner: func(_ context.Context, opts AttemptOptions) AttemptResult {
			return AttemptResult{OK: false, TimedOut: true, TimeoutReason: "stall_diagnosed:wedged", Model: opts.Model}
		},
	})
	if res.OK || !res.TimedOut || res.TimeoutReason != "stall_diagnosed:wedged" {
		t.Fatalf("expected primary TimeoutReason propagated, got %+v", res)
	}

	// 2. Recovery attempt timeout reason propagated.
	calls := 0
	res = RunValidatedStage(context.Background(), StageRunOptions{
		Config:        cfg,
		ModelSpec:     ModelSpec{Model: "basalt-eshu/qwen4"},
		Prompt:        "check",
		OutputFile:    outFile,
		EnvelopeRules: rules,
		StepDir:       dir,
		Title:         "timeout-recovery",
		AttemptRunner: func(_ context.Context, opts AttemptOptions) AttemptResult {
			calls++
			if calls == 1 {
				return AttemptResult{OK: true, ExitCode: 0, Model: opts.Model, OutputTail: "not json"}
			}
			return AttemptResult{OK: false, TimedOut: true, TimeoutReason: "hard_timeout_300s", Model: opts.Model}
		},
	})
	if res.OK || !res.TimedOut || res.TimeoutReason != "hard_timeout_300s" {
		t.Fatalf("expected recovery TimeoutReason propagated, got %+v", res)
	}
}

func TestRunDeterministicCommandContextCancelAndStepDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell command test")
	}
	stateDir := t.TempDir()
	cfg := DefaultConfig("det-test", stateDir)
	cfg.SandboxMode = SandboxHost
	cfg.AllowUnsafeHost = true

	// 1. Pre-canceled context short-circuits immediately as InfraError + Transient + Verdict ERROR.
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	res := RunDeterministicCommand(canceledCtx, CommandStageOptions{
		Config: cfg,
		Cmd:    "/bin/sh",
		Args:   []string{"-c", "echo should-not-run"},
		Title:  "pre-canceled",
	})
	if res.OK || !res.InfraError || !res.Transient || res.Envelope == nil || res.Envelope.Verdict != "ERROR" {
		t.Fatalf("expected pre-canceled command to fail as transient ERROR, got %+v", res)
	}
	if strings.Contains(res.OutputTail, "should-not-run") {
		t.Fatalf("command should not have executed on canceled ctx: %q", res.OutputTail)
	}

	// 2. Empty StepDir defaults to dedicated ephemeral temp dir, NEVER cfg.StateDir.
	pwdRes := RunDeterministicCommand(context.Background(), CommandStageOptions{
		Config: cfg,
		Cmd:    "/bin/sh",
		Args:   []string{"-c", "pwd"},
		Title:  "ephemeral-stepdir",
	})
	if !pwdRes.OK {
		t.Fatalf("expected pwd command OK, got %+v", pwdRes)
	}
	gotPwd := strings.TrimSpace(pwdRes.OutputTail)
	if gotPwd == "" || filepath.Clean(gotPwd) == filepath.Clean(stateDir) {
		t.Fatalf("expected dedicated ephemeral stepDir (not stateDir %s), got %q", stateDir, gotPwd)
	}
	if _, statErr := os.Stat(gotPwd); !os.IsNotExist(statErr) {
		t.Fatalf("expected ephemeral stepDir %s cleaned up after command, stat err=%v", gotPwd, statErr)
	}

	// 3. Mid-flight context cancel returns InfraError + Transient + Verdict ERROR (even with non-zero exit code).
	runCtx, runCancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(120 * time.Millisecond)
		runCancel()
	}()
	cancelRes := RunDeterministicCommand(runCtx, CommandStageOptions{
		Config:  cfg,
		Cmd:     "/bin/sh",
		Args:    []string{"-c", "sleep 10"},
		Title:   "mid-cancel",
		Timeout: 10 * time.Second,
	})
	if cancelRes.OK || !cancelRes.InfraError || !cancelRes.Transient || cancelRes.Envelope == nil || cancelRes.Envelope.Verdict != "ERROR" {
		t.Fatalf("expected mid-flight canceled command to return InfraError+Transient+ERROR, got %+v", cancelRes)
	}
}

func TestConfigureCommandCancelSignalsBeforeDockerStop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix process group cancel ordering test")
	}
	dir := t.TempDir()
	orderFile := filepath.Join(dir, "order.log")
	readyFile := filepath.Join(dir, "ready")

	// Child traps SIGTERM, records "sigterm", and exits cleanly.
	childScript := filepath.Join(dir, "child.sh")
	childSrc := "#!/bin/sh\ntrap 'echo sigterm >> " + orderFile + "; exit 0' TERM\ntouch " + readyFile + "\nwhile true; do sleep 1; done\n"
	if err := os.WriteFile(childScript, []byte(childSrc), 0o700); err != nil {
		t.Fatal(err)
	}

	// Fake docker binary waits briefly and records "docker_stop".
	fakeDocker := filepath.Join(dir, "fake-docker.sh")
	dockerSrc := "#!/bin/sh\nsleep 0.05\necho docker_stop >> " + orderFile + "\nexit 0\n"
	if err := os.WriteFile(fakeDocker, []byte(dockerSrc), 0o700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, childScript)
	configureProcessGroup(cmd)
	configureCommandCancel(cmd, "fake-container-1", fakeDocker, 200*time.Millisecond)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	cancel()
	_ = cmd.Wait()

	rawOrder, err := os.ReadFile(orderFile)
	if err != nil {
		t.Fatalf("read order log: %v", err)
	}
	lines := strings.Fields(strings.TrimSpace(string(rawOrder)))
	if len(lines) < 2 || lines[0] != "sigterm" || lines[1] != "docker_stop" {
		t.Fatalf("expected SIGTERM sent before StopDockerContainer, got order=%v", lines)
	}
}
