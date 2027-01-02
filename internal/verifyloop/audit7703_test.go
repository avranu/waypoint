//go:build unix

package verifyloop

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestAudit7703_1_WPClientUsesRealV1RoutesAndSchemas verifies WPClient hits
// Waypoint's real /api/v1 endpoints and decodes RequestPage, nested Project/Status,
// numeric Priority, and strict /decide payload (finding 7703.1).
func TestAudit7703_1_WPClientUsesRealV1RoutesAndSchemas(t *testing.T) {
	var listPath, listQuery, issuePath, decidePath string
	var decideBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/requests":
			listPath = r.URL.Path
			listQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			if _, err := io.WriteString(w, `{
				"requests": [{
					"id": 1000042,
					"code": "R-42",
					"ref": "WP:R-42",
					"number": 42,
					"project": {"id": 7, "key": "WP", "name": "Waypoint"},
					"kind": "question",
					"title": "Confirm schema",
					"body": "Body text",
					"state": "open",
					"created_at": "2027-01-01T00:00:00Z",
					"updated_at": "2027-01-02T00:00:00Z"
				}],
				"total": 1
			}`); err != nil {
				t.Errorf("write list response: %v", err)
			}
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/issues/WP-123":
			issuePath = r.URL.Path
			w.Header().Set("Content-Type", "application/json")
			if _, err := io.WriteString(w, `{
				"id": 2000123,
				"key": "WP-123",
				"project_key": "WP",
				"title": "Native Go verify-loop",
				"description": "Port engine",
				"status": {"id": 1, "name": "In Progress", "kind": "in_progress"},
				"priority": 2,
				"updated_at": "2027-01-02T00:00:00Z"
			}`); err != nil {
				t.Errorf("write issue response: %v", err)
			}
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/requests/WP:R-42/decide":
			decidePath = r.URL.Path
			if err := json.NewDecoder(r.Body).Decode(&decideBody); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if _, err := io.WriteString(w, `{"id": 1000042, "ref": "WP:R-42", "state": "dismissed"}`); err != nil {
				t.Errorf("write decide response: %v", err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewWPClient(WPConfig{Server: srv.URL, Token: "test-tok"}, srv.Client().Transport)
	if err != nil {
		t.Fatalf("NewWPClient: %v", err)
	}

	reqs, err := client.ListRequests(context.Background(), "open")
	if err != nil {
		t.Fatalf("ListRequests failed against /api/v1/requests: %v", err)
	}
	if listPath != "/api/v1/requests" || listQuery != "state=open" {
		t.Fatalf("unexpected ListRequests route: %s?%s", listPath, listQuery)
	}
	if len(reqs) != 1 || reqs[0].ID != 1000042 || reqs[0].Ref != "WP:R-42" || reqs[0].Code != "R-42" || reqs[0].State != "open" || reqs[0].ProjectKey() != "WP" {
		t.Fatalf("unexpected decoded request: %+v", reqs)
	}

	issue, err := client.GetIssue(context.Background(), "WP-123")
	if err != nil {
		t.Fatalf("GetIssue failed against /api/v1/issues/WP-123: %v", err)
	}
	if issuePath != "/api/v1/issues/WP-123" || issue.ID != 2000123 || issue.Status.Name != "In Progress" || issue.Priority != 2 {
		t.Fatalf("unexpected decoded issue: %+v", issue)
	}

	if err := client.DismissRequest(context.Background(), "WP:R-42", "already resolved"); err != nil {
		t.Fatalf("DismissRequest failed against /api/v1/requests/WP:R-42/decide: %v", err)
	}
	if decidePath != "/api/v1/requests/WP:R-42/decide" {
		t.Fatalf("unexpected DismissRequest path: %s", decidePath)
	}
	if decideBody["decision"] != "dismiss" || decideBody["note"] != "already resolved" {
		t.Fatalf("unexpected decide payload: %#v", decideBody)
	}
	if len(decideBody) != 2 {
		t.Fatalf("decide payload must not include unknown fields: %#v", decideBody)
	}
}

// TestAudit7703_2_ReadRegularFileNoFollowRejectsFIFOWithoutBlocking verifies
// O_NONBLOCK prevents indefinite deadlock when a container drops a FIFO at OutputFile.
func TestAudit7703_2_ReadRegularFileNoFollowRejectsFIFOWithoutBlocking(t *testing.T) {
	fifoPath := filepath.Join(t.TempDir(), "out.json")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}

	type readRes struct {
		exists bool
		err    error
	}
	ch := make(chan readRes, 1)
	go func() {
		_, exists, err := ReadRegularFileNoFollow(fifoPath)
		ch <- readRes{exists: exists, err: err}
	}()

	select {
	case res := <-ch:
		if !res.exists || res.err == nil {
			t.Fatalf("expected non-regular-file error for FIFO, got exists=%v err=%v", res.exists, res.err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("ReadRegularFileNoFollow blocked on FIFO (missing O_NONBLOCK)")
	}
}

// TestAudit7703_3_And_11_CancelKillsSIGTERMResistantGrandchild verifies
// configureCommandCancel sends SIGKILL to the surviving process group even after
// the direct child exits on SIGTERM, and checks the actual grandchild PID (not -gcPID).
func TestAudit7703_3_And_11_CancelKillsSIGTERMResistantGrandchild(t *testing.T) {
	stateDir := t.TempDir()
	stepDir := filepath.Join(stateDir, "step")
	if err := os.MkdirAll(stepDir, 0o750); err != nil {
		t.Fatal(err)
	}

	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	fakeBin := filepath.Join(t.TempDir(), "fake-opencode.sh")
	script := "#!/bin/sh\n" +
		"sh -c 'trap \"\" TERM; sleep 30' &\n" +
		"GC=$!\n" +
		"echo \"$GC\" > " + pidFile + "\n" +
		"trap 'exit 0' TERM\n" +
		"while true; do sleep 1; done\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig("cancel-sigkill", stateDir)
	cfg.SandboxMode = SandboxHost
	cfg.AllowUnsafeHost = true
	cfg.OpenCodeBin = fakeBin
	cfg.Timeouts.KillGrace = 200 * time.Millisecond
	cfg.Timeouts.HeartbeatInterval = 50 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan AttemptResult, 1)
	go func() {
		doneCh <- RunSingleAttempt(ctx, AttemptOptions{
			Config:          cfg,
			Model:           "basalt-eshu/qwen4-35b",
			Prompt:          "hello",
			StepDir:         stepDir,
			WorkspaceAccess: AccessRO,
			Title:           "sigkill-gc",
			ItemID:          "item-1",
			StageID:         "stage1",
			HardTimeout:     15 * time.Second,
		})
	}()

	var gcPID int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if n, pErr := strconv.Atoi(strings.TrimSpace(string(raw))); pErr == nil && n > 1 {
				gcPID = n
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if gcPID <= 1 {
		cancel()
		t.Fatal("grandchild PID file never populated")
	}
	if err := syscall.Kill(gcPID, 0); err != nil {
		cancel()
		t.Fatalf("expected grandchild pid %d alive before cancel, got %v", gcPID, err)
	}

	cancel()
	res := <-doneCh
	if !res.Canceled {
		t.Fatalf("expected Canceled result, got %+v", res)
	}

	dead := false
	for i := 0; i < 40; i++ {
		if err := syscall.Kill(gcPID, 0); err == syscall.ESRCH {
			dead = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !dead {
		if killErr := syscall.Kill(gcPID, syscall.SIGKILL); killErr != nil {
			t.Logf("cleanup kill gcPID %d: %v", gcPID, killErr)
		}
		t.Fatalf("SIGTERM-ignoring grandchild pid %d survived cancellation", gcPID)
	}
}

// TestAudit7703_4_ResetItemForNewRoundDoesNotStrandAtMaxRounds verifies outer-pass
// requeue and SourceVersion updates do not double-increment rec.Rounds and strand items.
func TestAudit7703_4_ResetItemForNewRoundDoesNotStrandAtMaxRounds(t *testing.T) {
	stateDir := t.TempDir()
	stageCalls := 0
	outerCalls := 0
	adapter := &stubAdapter{
		name: "reset-rounds",
		items: []DiscoveredItem{
			{ID: "item-1", Key: "WP-1", Title: "Reset test", SourceVersion: "v1"},
		},
		stages: []StageSpec{
			{
				ID:              "audit",
				Kind:            StageKindLLM,
				ModelRole:       "investigator",
				WorkspaceAccess: AccessRO,
				EnvelopeRules:   EnvelopeRules{AllowedVerdicts: []string{"PASS"}},
			},
		},
		validateFn: func(_ StageSpec, _ *ItemRecord, _ *StageEnvelope) (StageDecision, error) {
			return StageDecision{Done: true, NextStatus: "done", FinalVerdict: "PASS"}, nil
		},
		outerPassFn: func(_ context.Context, _ *LoopState, _ *Config, _ int) (OuterPassResult, error) {
			outerCalls++
			if outerCalls == 1 {
				return OuterPassResult{
					Incremented:  true,
					ContinueLoop: true,
					RequeuedIDs:  []string{"item-1"},
				}, nil
			}
			return OuterPassResult{}, nil
		},
	}

	cfg := DefaultConfig("reset-rounds", stateDir)
	cfg.MaxRounds = 1
	cfg.MaxOuterPasses = 2
	res, err := RunVerifyLoop(context.Background(), RunOptions{
		Config:  cfg,
		Adapter: adapter,
		StageRunner: func(_ context.Context, _ StageRunOptions) StageResult {
			stageCalls++
			return StageResult{
				OK: true,
				Envelope: &StageEnvelope{
					Final:      true,
					Verdict:    "PASS",
					Confidence: ConfidenceHigh,
					Summary:    "Completed cleanly in round.",
				},
			}
		},
	})
	if err != nil {
		t.Fatalf("RunVerifyLoop pass 1/2: %v", err)
	}
	if stageCalls != 2 {
		t.Fatalf("expected item-1 to execute in both outer passes with MaxRounds=1, got stageCalls=%d status=%s rounds=%d",
			stageCalls, res.State.Items["item-1"].Status, res.State.Items["item-1"].Rounds)
	}
	if res.State.Items["item-1"].Status != "done" {
		t.Fatalf("expected item-1 done after outer pass requeue, got %s", res.State.Items["item-1"].Status)
	}

	// Now update SourceVersion v1 -> v2 after item reached MaxRounds: must run again, not strand in pending.
	adapter.items[0].SourceVersion = "v2"
	adapter.outerPassFn = nil
	res2, err := RunVerifyLoop(context.Background(), RunOptions{
		Config:  cfg,
		Adapter: adapter,
		StageRunner: func(_ context.Context, _ StageRunOptions) StageResult {
			stageCalls++
			return StageResult{
				OK: true,
				Envelope: &StageEnvelope{
					Final:      true,
					Verdict:    "PASS",
					Confidence: ConfidenceHigh,
					Summary:    "Completed cleanly on source version v2.",
				},
			}
		},
	})
	if err != nil {
		t.Fatalf("RunVerifyLoop sourceVersion v2: %v", err)
	}
	if stageCalls != 3 {
		t.Fatalf("expected stage to re-run on SourceVersion v2, got stageCalls=%d status=%s rounds=%d",
			stageCalls, res2.State.Items["item-1"].Status, res2.State.Items["item-1"].Rounds)
	}
	if res2.State.Items["item-1"].Status != "done" {
		t.Fatalf("expected done on v2, got %s", res2.State.Items["item-1"].Status)
	}
}

// TestAudit7703_6_RunValidatedStageWiresStallProbeFn verifies StageRunOptions
// wires StallProbeFn into RunSingleAttempt so a stalled worker gets killed.
func TestAudit7703_6_RunValidatedStageWiresStallProbeFn(t *testing.T) {
	stateDir := t.TempDir()
	stepDir := filepath.Join(stateDir, "step")
	if err := os.MkdirAll(stepDir, 0o750); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(stepDir, "out.json")

	fakeBin := filepath.Join(t.TempDir(), "silent-opencode.sh")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig("stall-wire", stateDir)
	cfg.SandboxMode = SandboxHost
	cfg.AllowUnsafeHost = true
	cfg.OpenCodeBin = fakeBin
	cfg.Timeouts.HeartbeatInterval = 30 * time.Millisecond
	cfg.Timeouts.StallProbeInterval = 50 * time.Millisecond
	cfg.Timeouts.StallProbeIdle = 80 * time.Millisecond
	cfg.Timeouts.LongRunProbe = 80 * time.Millisecond
	cfg.Timeouts.ForceLLMStallAfter = 80 * time.Millisecond
	cfg.Timeouts.KillGrace = 100 * time.Millisecond
	cfg.Timeouts.HardTimeout = 10 * time.Second

	probeCalled := 0
	res := RunValidatedStage(context.Background(), StageRunOptions{
		Config:     cfg,
		ModelSpec:  ModelSpec{Model: "basalt-eshu/qwen4-35b"},
		Prompt:     "work",
		OutputFile: outFile,
		EnvelopeRules: EnvelopeRules{
			StageLabel:      "Audit",
			AllowedVerdicts: []string{"PASS"},
		},
		StepDir:         stepDir,
		WorkspaceAccess: AccessRO,
		Title:           "stall-test",
		ItemID:          "item-stall",
		StageID:         "stage1",
		StallProbeFn: func(_ context.Context, _ string) (StallVerdict, error) {
			probeCalled++
			return StallVerdict{Action: "kill_and_retry", Diagnosis: "wedged worker"}, nil
		},
	})
	if probeCalled == 0 {
		t.Fatalf("expected StallProbeFn to be invoked by RunValidatedStage, got probeCalled=0 res=%+v", res)
	}
	if !res.TimedOut || !strings.Contains(res.TimeoutReason, "stall_diagnosed:wedged worker") {
		t.Fatalf("expected stall_diagnosed kill reason, got timedOut=%v reason=%q", res.TimedOut, res.TimeoutReason)
	}
}

// TestAudit7703_9_RelativePathsAbsolutizedForOverlapAndMounts verifies
// pathsOverlapResolved and BuildSandboxInvocation absolutize relative paths.
func TestAudit7703_9_RelativePathsAbsolutizedForOverlapAndMounts(t *testing.T) {
	tmp := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmp); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if chErr := os.Chdir(origWD); chErr != nil {
			t.Errorf("restore cwd: %v", chErr)
		}
	}()

	hostLogs := filepath.Join(tmp, "host-logs")
	if err := os.MkdirAll(hostLogs, 0o700); err != nil {
		t.Fatal(err)
	}
	if !pathsOverlapResolved("host-logs/a.log", hostLogs) {
		t.Fatalf("expected relative path host-logs/a.log to overlap absolute %s", hostLogs)
	}

	stepRel := ".verify-state/items/i1"
	repoRel := "repo-rel"
	if err := os.MkdirAll(stepRel, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoRel, 0o750); err != nil {
		t.Fatal(err)
	}
	// Mounting "." (parent of .verify-state/host-logs) must be refused because HostLogDir overlaps ".".
	if _, err := BuildSandboxInvocation(SandboxOptions{
		Image:           "ubuntu:24.04",
		InnerCmd:        "echo",
		InnerArgs:       []string{"ok"},
		StateDir:        ".verify-state",
		StepDir:         stepRel,
		WorkspaceAccess: AccessRO,
		ReadOnlyRepos:   []string{"."},
		Model:           "basalt-eshu/qwen4-35b",
	}); err == nil {
		t.Fatal("expected refusal when relative repo '.' contains .verify-state/host-logs")
	}

	inv, err := BuildSandboxInvocation(SandboxOptions{
		Image:           "ubuntu:24.04",
		InnerCmd:        "echo",
		InnerArgs:       []string{"ok"},
		StateDir:        ".verify-state",
		StepDir:         stepRel,
		WorkspaceAccess: AccessRO,
		ReadOnlyRepos:   []string{repoRel},
		Model:           "basalt-eshu/qwen4-35b",
	})
	if err != nil {
		t.Fatalf("BuildSandboxInvocation relative paths: %v", err)
	}
	defer func() {
		if cErr := CleanupSandboxHome(inv.SandboxHome); cErr != nil {
			t.Errorf("cleanup sandbox home: %v", cErr)
		}
	}()
	for i := 0; i < len(inv.Args)-1; i++ {
		if inv.Args[i] == "--mount" {
			spec := inv.Args[i+1]
			for _, part := range strings.Split(spec, ",") {
				if strings.HasPrefix(part, "src=") {
					src := strings.TrimPrefix(part, "src=")
					if !filepath.IsAbs(src) {
						t.Fatalf("expected absolute docker mount src, got %q in %q", src, spec)
					}
				}
				if strings.HasPrefix(part, "dst=") {
					dst := strings.TrimPrefix(part, "dst=")
					if !filepath.IsAbs(dst) {
						t.Fatalf("expected absolute docker mount dst, got %q in %q", dst, spec)
					}
				}
			}
		}
	}
}

// TestAudit7703_10_ProcessItemSkipsClosedExternalAndShortCircuited verifies
// RunVerifyLoop does not re-run stages on closed_external or completed/short-circuited
// items when StageSpec.ShouldRun is nil.
func TestAudit7703_10_ProcessItemSkipsClosedExternalAndShortCircuited(t *testing.T) {
	stateDir := t.TempDir()
	stageCalls := map[string]int{}

	adapter := &stubAdapter{
		name: "skip-terminal",
		items: []DiscoveredItem{
			{ID: "item-done", Key: "WP-1", Title: "Done item", SourceVersion: "v1"},
			{ID: "item-short", Key: "WP-2", Title: "Short circuit item", SourceVersion: "v1"},
		},
		stage0Fn: func(_ context.Context, item DiscoveredItem) (Stage0Result, error) {
			if item.ID == "item-short" {
				return Stage0Result{
					Info: Stage0Info{
						ShortCircuit: true,
						Status:       "short_circuit",
						FinalVerdict: "SKIP",
						FinalReason:  "deterministic skip",
					},
				}, nil
			}
			return Stage0Result{Info: Stage0Info{}}, nil
		},
		stages: []StageSpec{
			{
				ID:              "audit",
				Kind:            StageKindLLM,
				ModelRole:       "investigator",
				WorkspaceAccess: AccessRO,
				EnvelopeRules:   EnvelopeRules{AllowedVerdicts: []string{"PASS"}},
				ShouldRun:       nil,
			},
		},
		validateFn: func(_ StageSpec, _ *ItemRecord, _ *StageEnvelope) (StageDecision, error) {
			return StageDecision{Done: true, NextStatus: "done", FinalVerdict: "PASS"}, nil
		},
	}

	cfg := DefaultConfig("skip-terminal", stateDir)
	runner := func(_ context.Context, opts StageRunOptions) StageResult {
		stageCalls[opts.ItemID]++
		return StageResult{
			OK: true,
			Envelope: &StageEnvelope{
				Final:      true,
				Verdict:    "PASS",
				Confidence: ConfidenceHigh,
				Summary:    "Completed cleanly.",
			},
		}
	}

	if _, err := RunVerifyLoop(context.Background(), RunOptions{Config: cfg, Adapter: adapter, StageRunner: runner}); err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if stageCalls["item-done"] != 1 || stageCalls["item-short"] != 0 {
		t.Fatalf("unexpected run 1 calls: %+v", stageCalls)
	}

	// Run 2: omit item-done so UpsertItems marks it closed_external; keep item-short.
	adapter.items = []DiscoveredItem{
		{ID: "item-short", Key: "WP-2", Title: "Short circuit item", SourceVersion: "v1"},
	}
	if _, err := RunVerifyLoop(context.Background(), RunOptions{Config: cfg, Adapter: adapter, StageRunner: runner}); err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if stageCalls["item-done"] != 1 {
		t.Fatalf("expected closed_external item-done NOT to re-run, got calls=%d", stageCalls["item-done"])
	}
	if stageCalls["item-short"] != 0 {
		t.Fatalf("expected Stage-0-short-circuited item-short NOT to run stages on run 2, got calls=%d", stageCalls["item-short"])
	}
}
