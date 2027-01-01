package verifyloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

func TestContractsValidateFinalEnvelopeAndScanner(t *testing.T) {
	// Reject provisional draft (final != true).
	if _, err := ValidateFinalEnvelope(map[string]any{
		"final":      false,
		"verdict":    "PASS",
		"confidence": "high",
		"summary":    "This is a substantive summary explaining the check.",
		"evidence":   []any{map[string]any{"source": "evidence.json", "detail": "observed clean check"}},
	}, EnvelopeOptions{Verdicts: []string{"PASS", "FAIL"}}); err == nil {
		t.Fatal("expected provisional draft to be rejected")
	}

	// Reject bare string evidence.
	if _, err := ValidateFinalEnvelope(map[string]any{
		"final":      true,
		"verdict":    "PASS",
		"confidence": "high",
		"summary":    "This is a substantive summary explaining the check.",
		"evidence":   []any{"just a string"},
	}, EnvelopeOptions{Verdicts: []string{"PASS", "FAIL"}}); err == nil {
		t.Fatal("expected bare string evidence to be rejected")
	}

	// Low-confidence downgrade + preserve secondary summary fields (#13223).
	val, err := ValidateFinalEnvelope(map[string]any{
		"final":      true,
		"verdict":    "APPROVE",
		"confidence": "low",
		"critique":   "Uncertain whether this approval is safe given missing context.",
		"summary":    "Secondary summary text preserved.",
		"evidence":   []any{map[string]any{"source": "evidence.json", "detail": "verified test fact"}},
	}, EnvelopeOptions{
		StageLabel:             "Stage 2",
		Verdicts:               []string{"APPROVE", "ESCALATE"},
		UppercaseVerdict:       true,
		SummaryFields:          []string{"critique", "summary"},
		LowConfidenceDowngrade: map[string]string{"APPROVE": "ESCALATE"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if val["verdict"] != "ESCALATE" || val["original_verdict"] != "APPROVE" || val["downgraded_from_low_confidence"] != true {
		t.Fatalf("unexpected downgrade result: %+v", val)
	}
	if val["summary"] != "Secondary summary text preserved." {
		t.Fatalf("secondary summary field dropped: %+v", val)
	}

	// Forward JSON scanner: leading }, escaped quotes, nested objects, returns LAST valid object.
	raw := `} junk {"first": true, "msg": "with \"escaped\" } brace"} middle {"final": true, "nested": {"k": "v"}} trailing`
	obj, src, err := ReadOrExtractJSONObject("", raw)
	if err != nil {
		t.Fatalf("scanner error: %v", err)
	}
	if src != "stdout_scan" || obj["final"] != true {
		t.Fatalf("got src=%q obj=%+v, want last valid object", src, obj)
	}

	// Rate-limit detector: explicit quota errors vs false-positive topics.
	for _, positive := range []string{
		"Error: Free usage limit reached for this account",
		"HTTP 429 Too Many Requests",
		"status: 429 from upstream",
		"rate_limit_exceeded",
		"insufficient_quota",
	} {
		if limited, _ := DetectRateOrQuotaLimit(positive); !limited {
			t.Errorf("expected rate limit match for %q", positive)
		}
	}
	for _, negative := range []string{
		"PR #429 fixes rate limiting middleware in the API",
		"Discussed rate limit design in docs/architecture.md",
	} {
		if limited, m := DetectRateOrQuotaLimit(negative); limited {
			t.Errorf("false positive rate limit match %q on %q", m, negative)
		}
	}

	// ReadLogTail reads exact trailing bytes with zero NUL padding (#13234).
	logPath := filepath.Join(t.TempDir(), "worker.log")
	if err := os.WriteFile(logPath, []byte("abcdef0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ReadLogTail(logPath, 6); got != "456789" {
		t.Fatalf("ReadLogTail=%q, want 456789", got)
	}
}

func TestConfigAndRunnerQuotaFallbackInvariant(t *testing.T) {
	cfg := BuildConfig(ConfigOptions{
		Adapter:         "pr-fleet",
		StateDir:        t.TempDir(),
		AllowGoFallback: true,
	})
	if cfg.Timeouts.StepTimeout >= cfg.Timeouts.HardTimeout || cfg.Timeouts.ForceLLMStallAfter >= cfg.Timeouts.StepTimeout {
		t.Fatalf("misaligned timeouts: %+v", cfg.Timeouts)
	}

	chain := BuildStallProbeChain(cfg.Models["stallInvestigator"])
	if len(chain) < 2 || chain[len(chain)-1] != "basalt-eshu/qwen4-35b-a3b-abliterated" {
		t.Fatalf("stall probe chain missing local Qwen4 fallback: %v", chain)
	}

	validPayload := `{"final":true,"verdict":"PASS","confidence":"high","summary":"Valid verdict discussing HTTP 429 rate limits.","evidence":[{"source":"evidence.json","detail":"confirmed clean test output"}]}`
	validate := func(obj map[string]any) (map[string]any, error) {
		return ValidateFinalEnvelope(obj, EnvelopeOptions{Verdicts: []string{"PASS", "FAIL"}})
	}

	// 1. Valid JSON beats rate-limit text in output tail (never triggers paid fallback).
	var called []string
	res := RunValidatedStage(context.Background(), StageRunOptions{
		Config:     cfg,
		ModelSpec:  cfg.Models["crossVerifier"],
		Prompt:     "test",
		OutputFile: filepath.Join(t.TempDir(), "out.json"),
		Validate:   validate,
		StepDir:    t.TempDir(),
		LogPath:    filepath.Join(t.TempDir(), "s.log"),
		AttemptRunner: func(_ context.Context, opts AttemptOptions) (AttemptResult, error) {
			called = append(called, opts.Model)
			return AttemptResult{
				OK:             true,
				RateLimited:    true,
				RateLimitMatch: "HTTP 429",
				Model:          opts.Model,
				OutputTail:     "HTTP 429 mentioned in reasoning\n" + validPayload,
			}, nil
		},
	})
	if !res.OK || len(called) != 1 || called[0] != "opencode/deepseek-v4.1-flash-free" {
		t.Fatalf("expected valid JSON to win without paid fallback: res=%+v called=%v", res, called)
	}

	// 2. Schema error on free models MUST NOT trigger paid fallback.
	called = nil
	res = RunValidatedStage(context.Background(), StageRunOptions{
		Config:     cfg,
		ModelSpec:  cfg.Models["crossVerifier"],
		Prompt:     "test",
		OutputFile: filepath.Join(t.TempDir(), "out2.json"),
		Validate:   validate,
		StepDir:    t.TempDir(),
		LogPath:    filepath.Join(t.TempDir(), "s2.log"),
		AttemptRunner: func(_ context.Context, opts AttemptOptions) (AttemptResult, error) {
			called = append(called, opts.Model)
			return AttemptResult{OK: true, Model: opts.Model, OutputTail: `{"final":false}`}, nil
		},
	})
	if res.OK {
		t.Fatal("expected schema failure")
	}
	for _, m := range called {
		if strings.HasPrefix(m, "opencode-go/") {
			t.Fatalf("paid fallback fired on schema error! called=%v", called)
		}
	}

	// 3. Confirmed quota exhaustion across ALL free models DOES trigger opt-in paid fallback.
	called = nil
	res = RunValidatedStage(context.Background(), StageRunOptions{
		Config:     cfg,
		ModelSpec:  cfg.Models["crossVerifier"],
		Prompt:     "test",
		OutputFile: filepath.Join(t.TempDir(), "out3.json"),
		Validate:   validate,
		StepDir:    t.TempDir(),
		LogPath:    filepath.Join(t.TempDir(), "s3.log"),
		AttemptRunner: func(_ context.Context, opts AttemptOptions) (AttemptResult, error) {
			called = append(called, opts.Model)
			if strings.HasPrefix(opts.Model, "opencode-go/") {
				return AttemptResult{OK: true, Model: opts.Model, OutputTail: validPayload}, nil
			}
			return AttemptResult{OK: false, ExitCode: 1, RateLimited: true, RateLimitMatch: "Free usage limit reached", Model: opts.Model}, nil
		},
	})
	if !res.OK || !strings.HasPrefix(res.Model, "opencode-go/") {
		t.Fatalf("expected paid fallback after all free models exhausted: res=%+v called=%v", res, called)
	}
}

func TestSandboxHardeningGitIsolationAndWorktree(t *testing.T) {
	if _, err := ValidateSandboxMode("podman"); err == nil {
		t.Fatal("expected invalid sandboxMode error")
	}
	if _, err := ValidateNetworkMode("macvlan"); err == nil {
		t.Fatal("expected invalid networkMode error")
	}

	cfg := BuildConfig(ConfigOptions{StateDir: t.TempDir()})
	if m, err := ResolveNetworkModeForModel(cfg, "opencode/deepseek-v4.1-flash-free"); err != nil || m != "bridge" {
		t.Fatalf("cloud model networkMode=(%q,%v), want bridge", m, err)
	}
	if m, err := ResolveNetworkModeForModel(cfg, "basalt-eshu/qwen4-35b-a3b-abliterated"); err != nil || m != "host" {
		t.Fatalf("local basalt model networkMode=(%q,%v), want host", m, err)
	}

	// Create fake hostHome with auth.json and symlinked opencode config (#13233).
	root := t.TempDir()
	hostHome := filepath.Join(root, "home")
	dotfiles := filepath.Join(root, "dotfiles")
	_ = os.MkdirAll(filepath.Join(hostHome, ".local", "share", "opencode"), 0o750)
	_ = os.MkdirAll(filepath.Join(hostHome, ".config", "opencode"), 0o750)
	_ = os.MkdirAll(dotfiles, 0o750)
	_ = os.WriteFile(filepath.Join(hostHome, ".local", "share", "opencode", "auth.json"), []byte(`{"k":"v"}`), 0o600)
	_ = os.WriteFile(filepath.Join(dotfiles, "opencode.jsonc"), []byte(`{}`), 0o600)
	if err := os.Symlink(filepath.Join(dotfiles, "opencode.jsonc"), filepath.Join(hostHome, ".config", "opencode", "opencode.jsonc")); err != nil {
		t.Fatal(err)
	}

	// Host-mode PrepareSandboxHome follows symlinks and copies auth.json.
	hostSb, err := PrepareSandboxHome(filepath.Join(root, "sb-host"), hostHome, SandboxHomeOptions{
		IncludeOpencodeAuth: true,
		ForHostMode:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer CleanupSandboxHome(hostSb)
	if _, err := os.Stat(filepath.Join(hostSb.XDGConfig, "opencode", "opencode.jsonc")); err != nil {
		t.Fatalf("symlinked opencode config missing in host sandbox: %v", err)
	}
	if _, err := os.Stat(filepath.Join(hostSb.XDGData, "opencode", "auth.json")); err != nil {
		t.Fatalf("auth.json missing in host sandbox: %v", err)
	}
	sanEnv := BuildSanitizedWaypointEnv(hostSb)
	if sanEnv["WP_TOKEN"] != "" || sanEnv["WAYPOINT_TOKEN"] != "" || !strings.Contains(sanEnv["WAYPOINT_CONFIG_DIR"], "waypoint-disabled") {
		t.Fatalf("sanitized waypoint env leaked credentials: %+v", sanEnv)
	}

	// Plain clone + linked worktree mounts in RW mode must mount .git / gitdir / commondir strictly :ro!
	plainRepo := filepath.Join(root, "plain-repo")
	_ = os.MkdirAll(filepath.Join(plainRepo, ".git"), 0o750)
	roRepo := filepath.Join(root, "ro-repo")
	_ = os.MkdirAll(filepath.Join(roRepo, ".git"), 0o750)

	mainGit := filepath.Join(root, "main-repo", ".git")
	wtGitDir := filepath.Join(mainGit, "worktrees", "wt1")
	wtPath := filepath.Join(root, "wt1")
	_ = os.MkdirAll(wtGitDir, 0o750)
	_ = os.MkdirAll(wtPath, 0o750)
	_ = os.WriteFile(filepath.Join(wtGitDir, "commondir"), []byte("../..\n"), 0o600)
	_ = os.WriteFile(filepath.Join(wtPath, ".git"), []byte("gitdir: "+wtGitDir+"\n"), 0o600)

	rubricPath := filepath.Join(root, "state", "rubric-extensions.md")
	stepDir := filepath.Join(root, "state", "step1")
	includeAuth := false
	inv, err := BuildSandboxInvocation(SandboxInvocationOptions{
		Image:                "node:24.20.0-trixie-slim",
		ContainerName:        "wp-verify-test",
		InnerCmd:             "opencode",
		InnerArgs:            []string{"run", "hi"},
		StepDir:              stepDir,
		StateDir:             filepath.Join(root, "state"),
		WorkspaceAccess:      WorkspaceAccessRW,
		WritableRepos:        []string{plainRepo, wtPath},
		ReadOnlyRepos:        []string{roRepo},
		RubricExtensionsFile: rubricPath,
		RubricWritable:       true,
		HostHome:             hostHome,
		NetworkMode:          "bridge",
		IncludeOpencodeAuth:  &includeAuth,
	})
	if err != nil {
		t.Fatalf("BuildSandboxInvocation: %v", err)
	}
	defer CleanupSandboxHome(inv.SandboxHome)

	joined := strings.Join(inv.Args, " ")
	for _, want := range []string{
		"--entrypoint ",
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--network=bridge",
		fmt.Sprintf("type=bind,src=%s,dst=%s,readonly", filepath.Join(plainRepo, ".git"), filepath.Join(plainRepo, ".git")),
		fmt.Sprintf("type=bind,src=%s,dst=%s,readonly", filepath.Join(wtPath, ".git"), filepath.Join(wtPath, ".git")),
		fmt.Sprintf("type=bind,src=%s,dst=%s,readonly", wtGitDir, wtGitDir),
		fmt.Sprintf("type=bind,src=%s,dst=%s,readonly", mainGit, mainGit),
		fmt.Sprintf("type=bind,src=%s,dst=%s,readonly", roRepo, roRepo),
		fmt.Sprintf("type=bind,src=%s,dst=%s", rubricPath, rubricPath),
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("docker args missing %q\nfull: %s", want, joined)
		}
	}
	if strings.Contains(joined, "auth.json") {
		t.Errorf("auth.json should not be mounted when IncludeOpencodeAuth=false: %s", joined)
	}
	if _, err := os.Stat(rubricPath); err != nil {
		t.Fatalf("expected writable rubric to be pre-created: %v", err)
	}

	// SelectDockerImage prefers pinned images ahead of floating tags.
	picked := SelectDockerImage("", "docker", func(_ context.Context, _ string, args ...string) ([]byte, error) {
		img := args[len(args)-1]
		if img == "golang:1.27-bookworm" || img == "debian:bookworm-slim" {
			return []byte("{}"), nil
		}
		return nil, errors.New("not found")
	})
	if picked != "golang:1.27-bookworm" {
		t.Fatalf("SelectDockerImage=%q, want golang:1.27-bookworm", picked)
	}
}

func TestSandboxRealDockerRunWithEntrypointAndRoUsrLocal(t *testing.T) {
	if !IsDockerAvailable("docker") {
		t.Skip("docker daemon unavailable")
	}
	img := SelectDockerImage("", "docker", nil)
	if img == "" {
		t.Skip("no cached verify-loop docker image available")
	}
	tmp := t.TempDir()
	stepDir := filepath.Join(tmp, "step")
	noAuth := false
	inv, err := BuildSandboxInvocation(SandboxInvocationOptions{
		Image:               img,
		ContainerName:       SanitizeContainerName("wp-verify-it", "smoke"),
		InnerCmd:            "/bin/sh",
		InnerArgs:           []string{"-c", "echo sandbox-ok"},
		StepDir:             stepDir,
		StateDir:            tmp,
		WorkspaceAccess:     WorkspaceAccessNone,
		NetworkMode:         "none",
		IncludeOpencodeAuth: &noAuth,
	})
	if err != nil {
		t.Fatalf("BuildSandboxInvocation: %v", err)
	}
	defer CleanupSandboxHome(inv.SandboxHome)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, inv.Cmd, inv.Args...).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "sandbox-ok") {
		t.Fatalf("real docker sandbox failed: err=%v out=%q", err, string(out))
	}
}

func TestStateLockMigrationUpsertAndFreshReset(t *testing.T) {
	dir := t.TempDir()
	unlock, err := AcquireStateLock(dir)
	if err != nil {
		t.Fatalf("AcquireStateLock: %v", err)
	}
	// Second acquire while live PID holds lock MUST fail.
	if _, err := AcquireStateLock(dir); err == nil {
		t.Fatal("expected live lock contention error")
	}
	unlock()

	// Dead PID lock is atomically reclaimed.
	deadLock := LockFilePath(dir)
	_ = os.WriteFile(deadLock, []byte(`{"pid":999999,"startedAt":"2020-01-01T00:00:00Z"}`+"\n"), 0o600)
	unlock2, err := AcquireStateLock(dir)
	if err != nil {
		t.Fatalf("expected dead PID reclaim, got: %v", err)
	}
	unlock2()

	// Fresh empty lock (<5s) is refused; aged corrupt lock (>5s) is reclaimed.
	_ = os.WriteFile(deadLock, nil, 0o600)
	if _, err := AcquireStateLock(dir); err == nil || !strings.Contains(err.Error(), "fresh/empty") {
		t.Fatalf("expected fresh/empty refusal, got: %v", err)
	}
	old := time.Now().Add(-10 * time.Second)
	_ = os.Chtimes(deadLock, old, old)
	unlock3, err := AcquireStateLock(dir)
	if err != nil {
		t.Fatalf("expected aged corrupt reclaim, got: %v", err)
	}
	unlock3()

	// v1 state migration + corrupt detection.
	v1 := `{"version":1,"adapter":"test","status":"idle","order":["K-1"],"items":{"K-1":{"key":"K-1","bucket":"pending","stage1":{"ok":true},"dismissMessage":"old msg"}}}`
	_ = os.WriteFile(StateFilePath(dir), []byte(v1), 0o600)
	st, err := LoadState(dir, "test")
	if err != nil {
		t.Fatalf("LoadState v1: %v", err)
	}
	if st.Version != StateSchemaVersion || st.Items["K-1"].Stages["stage1"] == nil || st.Items["K-1"].Meta["dismissMessage"] != "old msg" {
		t.Fatalf("v1 migration incomplete: %+v", st.Items["K-1"])
	}

	// Upsert sourceVersion invalidation + closed_external reappearance clearing appliedAt.
	st.Items["K-1"].Bucket = "verified_dismiss"
	st.Items["K-1"].SourceVersion = "v1"
	st.Items["K-1"].AppliedAt = "2026-01-01T00:00:00Z"
	UpsertItems(st, []ListedItem{{ID: 1, Key: "K-1", Title: "T", UpdatedAt: "v2"}}, UpsertOptions{TerminalAppliedBucket: "applied_dismiss"})
	if st.Items["K-1"].Bucket != BucketPending || st.Items["K-1"].AppliedAt != "" || st.Items["K-1"].Round != 2 {
		t.Fatalf("sourceVersion change did not reset item: %+v", st.Items["K-1"])
	}
	// Vanish -> closed_external, then reappear -> pending.
	UpsertItems(st, nil, UpsertOptions{})
	if st.Items["K-1"].Bucket != BucketClosedExternal {
		t.Fatalf("vanished item bucket=%q, want closed_external", st.Items["K-1"].Bucket)
	}
	UpsertItems(st, []ListedItem{{ID: 1, Key: "K-1", Title: "T", UpdatedAt: "v2"}}, UpsertOptions{})
	if st.Items["K-1"].Bucket != BucketPending || st.Items["K-1"].Round != 3 {
		t.Fatalf("reappeared item not reset: %+v", st.Items["K-1"])
	}

	// ResetStateDirForFreshRun cleans apply-actions.sh, worker.log, worker.pid too (#13267).
	for _, f := range []string{"REPORT.md", "apply-actions.sh", "worker.log", "worker.pid", "fleet-summary.json"} {
		_ = os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600)
	}
	if err := ResetStateDirForFreshRun(dir); err != nil {
		t.Fatalf("ResetStateDirForFreshRun: %v", err)
	}
	for _, f := range []string{"REPORT.md", "apply-actions.sh", "worker.log", "worker.pid", "fleet-summary.json", "state.json"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			t.Errorf("expected %s to be deleted by ResetStateDirForFreshRun", f)
		}
	}
}

type fakeAdapter struct {
	listed      []ListedItem
	outerCalls  int
	applyCalls  int
	nextBucket  string
	noSideEff   bool
	preflightOK bool
}

func (f *fakeAdapter) Name() string { return "fake" }
func (f *fakeAdapter) KnownBuckets() []string {
	return []string{BucketPending, BucketDeferred, BucketClosedExternal, "passed", "applied", "escalated"}
}
func (f *fakeAdapter) InProgressBuckets() []string                 { return []string{BucketPending, BucketDeferred} }
func (f *fakeAdapter) ExternalCloseBucket() string                 { return BucketClosedExternal }
func (f *fakeAdapter) AppliedBucket() string                       { return "applied" }
func (f *fakeAdapter) EscalatedBucket() string                     { return "escalated" }
func (f *fakeAdapter) ResumeStageIDs() []string                    { return nil }
func (f *fakeAdapter) BucketTones() map[string]string              { return nil }
func (f *fakeAdapter) StateDirSlug(_ AdapterOpts) string           { return "" }
func (f *fakeAdapter) GetSourceVersion(it ListedItem) string       { return it.UpdatedAt }
func (f *fakeAdapter) SummarizeStage0ForDashboard(*ItemRecord) any { return nil }
func (f *fakeAdapter) ListItems(_ context.Context, _ Config) ([]ListedItem, error) {
	return f.listed, nil
}
func (f *fakeAdapter) CollectEvidence(_ context.Context, _ ListedItem, _ *ItemRecord, _ Config) (map[string]any, error) {
	return map[string]any{"shortCircuit": false, "ruleId": "collected"}, nil
}
func (f *fakeAdapter) Stages() []Stage {
	return []Stage{
		{
			ID:              "cmdgate",
			Kind:            "command",
			WorkspaceAccess: WorkspaceAccessRO,
			ShouldRun: func(rec *ItemRecord, _ map[string]bool, _ Config) bool {
				return rec.Stages["cmdgate"] == nil && rec.Bucket == BucketPending
			},
			BuildCommand: func(_ *ItemRecord, _ StageContext) CommandSpec {
				return CommandSpec{Cmd: "/bin/sh", Args: []string{"-c", "echo gate-ok"}}
			},
			Resolve: func(_ *ItemRecord, res StageResult, _ Config) StageDecision {
				if res.OK {
					return StageDecision{Done: true, Bucket: "passed", FinalReason: "gate passed"}
				}
				return StageDecision{Done: true, Bucket: "escalated", FinalReason: res.Error}
			},
		},
	}
}
func (f *fakeAdapter) FormatReport(_ *State, _ StateSummary, _ Config) string {
	return "# Fake Report\n"
}
func (f *fakeAdapter) OuterPass(_ context.Context, state *State, _ Config, _ int, _ map[string]bool, _ StageRunnerFunc, _ func(string)) (OuterPassResult, error) {
	f.outerCalls++
	if f.outerCalls == 1 && len(state.Order) > 0 {
		return OuterPassResult{Incremented: true, ContinueLoop: true, RequeuedKeys: []string{state.Order[0]}}, nil
	}
	return OuterPassResult{}, nil
}
func (f *fakeAdapter) ApplyEligibleBuckets(_, _ bool) []string { return []string{"passed"} }
func (f *fakeAdapter) PreflightApply(_ context.Context, _ Config, _ func(string)) PreflightResult {
	if !f.preflightOK {
		return PreflightResult{OK: false, Error: "restricted token"}
	}
	return PreflightResult{OK: true}
}
func (f *fakeAdapter) ApplyAction(_ context.Context, _ *ItemRecord, _ Config) ApplyResult {
	f.applyCalls++
	return ApplyResult{OK: true, NextBucket: f.nextBucket, NoSideEffect: f.noSideEff, Note: "done"}
}

func TestOrchestratorCommandGateOuterPassAndApplyGuards(t *testing.T) {
	stateDir := t.TempDir()
	ad := &fakeAdapter{
		listed:      []ListedItem{{ID: 1, Key: "ITEM-1", Title: "Test Item", UpdatedAt: "2026-01-01T00:00:00Z"}},
		preflightOK: true,
		nextBucket:  "applied",
	}
	cfg := BuildConfig(ConfigOptions{
		Adapter:         "fake",
		StateDir:        stateDir,
		SandboxMode:     SandboxModeHost,
		AllowUnsafeHost: true,
	})

	// Docker invocation builder sets --network=none and excludes auth.json.
	inv, err := BuildDeterministicCommandInvocation(ad.Stages()[0], &ItemRecord{Key: "ITEM-1"}, StageContext{
		StepDir:     filepath.Join(stateDir, "s"),
		Config:      cfg,
		DockerImage: "ubuntu:24.04",
	})
	if err != nil {
		t.Fatalf("BuildDeterministicCommandInvocation: %v", err)
	}
	defer CleanupSandboxHome(inv.SandboxHome)
	if !slices.Contains(inv.Args, "--network=none") {
		t.Fatalf("expected --network=none in deterministic command docker args: %v", inv.Args)
	}

	res, err := RunVerifyLoop(context.Background(), RunLoopOptions{
		Config:  cfg,
		Adapter: ad,
		Log:     func(string) {},
	})
	if err != nil {
		t.Fatalf("RunVerifyLoop: %v", err)
	}
	if res.State.Status != "completed" || res.State.OuterPass != 1 || res.State.Items["ITEM-1"].Round != 2 {
		t.Fatalf("unexpected orchestrator state: status=%s outer=%d round=%d", res.State.Status, res.State.OuterPass, res.State.Items["ITEM-1"].Round)
	}
	if res.Summary.Stage0RuleHits["collected"] != 1 {
		t.Fatalf("expected stage0RuleHits[collected]=1, got %+v", res.Summary.Stage0RuleHits)
	}

	// DryRun guard refuses ApplyAdapterActions.
	if _, err := ApplyAdapterActions(context.Background(), ApplyActionsOptions{
		Config:          cfg,
		Adapter:         ad,
		EligibleBuckets: []string{"passed"},
		Log:             func(string) {},
	}); err == nil {
		t.Fatal("expected dryRun=true refusal")
	}

	// Unknown bucket stamps appliedAt before throwing so side effect is never repeated.
	dryFalse := false
	cfgApply := cfg
	cfgApply.DryRun = dryFalse
	ad.nextBucket = "bogus_bucket"
	if _, err := ApplyAdapterActions(context.Background(), ApplyActionsOptions{
		Config:          cfgApply,
		Adapter:         ad,
		EligibleBuckets: []string{"passed"},
		Log:             func(string) {},
	}); err == nil {
		t.Fatal("expected unknown bucket error")
	}
	stAfter, err := LoadState(stateDir, "fake")
	if err != nil {
		t.Fatal(err)
	}
	if stAfter.Items["ITEM-1"].AppliedAt == "" {
		t.Fatal("expected appliedAt to be stamped before unknown-bucket error")
	}

	// Subsequent apply skips already-applied item (applyCalls stays 1).
	ad.nextBucket = "applied"
	appRes, err := ApplyAdapterActions(context.Background(), ApplyActionsOptions{
		Config:          cfgApply,
		Adapter:         ad,
		EligibleBuckets: []string{"passed"},
		Log:             func(string) {},
	})
	if err != nil || appRes.Attempted != 0 || ad.applyCalls != 1 {
		t.Fatalf("expected already-applied item to be skipped: res=%+v calls=%d err=%v", appRes, ad.applyCalls, err)
	}
}

func TestDashboardCorruptStateReturns500AndLiveEndpoints(t *testing.T) {
	dir := t.TempDir()
	srv, err := StartDashboardServer(DashboardOptions{
		StateDir:    dir,
		AdapterName: "pr-fleet",
		Host:        "127.0.0.1",
		Port:        0, // ephemeral port
	})
	if err != nil {
		t.Fatalf("StartDashboardServer: %v", err)
	}
	defer func() { _ = srv.Close() }()

	// Clean empty state returns 200 JSON + HTML.
	resp, err := http.Get("http://" + srv.Addr + "/api/summary")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("/api/summary: err=%v status=%v", err, resp)
	}
	_ = resp.Body.Close()

	// Corrupt state.json returns HTTP 500 without crashing server.
	_ = os.WriteFile(StateFilePath(dir), []byte("{corrupt"), 0o600)
	resp2, err := http.Get("http://" + srv.Addr + "/api/state")
	if err != nil {
		t.Fatalf("/api/state on corrupt: %v", err)
	}
	body, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != 500 || !strings.Contains(string(body), "corrupt") {
		t.Fatalf("expected 500 on corrupt state, got %d %q", resp2.StatusCode, string(body))
	}
}

func TestWPClientEnvOverrideAndUnreadableBodyError(t *testing.T) {
	// Works without config.json when both env vars are set.
	wcfg, err := ReadWaypointConfig(t.TempDir(), []string{
		"WAYPOINT_SERVER=https://wp.example.test/",
		"WAYPOINT_TOKEN=tok-123",
	})
	if err != nil {
		t.Fatalf("ReadWaypointConfig env-only: %v", err)
	}
	if wcfg.Server != "https://wp.example.test" || wcfg.Token != "tok-123" {
		t.Fatalf("unexpected wcfg: %+v", wcfg)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-123" {
			w.WriteHeader(401)
			return
		}
		if r.URL.Path == "/ok" {
			_ = json.NewEncoder(w).Encode(map[string]string{"hello": "world"})
			return
		}
		w.WriteHeader(502)
		_, _ = w.Write([]byte("upstream bad gateway"))
	}))
	defer ts.Close()

	client, err := NewWPClient(BuildConfig(ConfigOptions{
		HostHome:   t.TempDir(),
		Env:        []string{"WAYPOINT_SERVER=" + ts.URL, "WAYPOINT_TOKEN=tok-123"},
		HTTPClient: ts.Client(),
	}))
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]string
	if err := client.GetJSON(context.Background(), "/ok", &out); err != nil || out["hello"] != "world" {
		t.Fatalf("GetJSON /ok: out=%+v err=%v", out, err)
	}
	if err := client.GetJSON(context.Background(), "/err", &out); err == nil || !strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("expected HTTP 502 error, got: %v", err)
	}
}
