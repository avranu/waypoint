package verifyloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// ListedItem is the adapter-supplied live item returned by Adapter.ListItems.
// Full adapter payloads may live in Payload (in-memory only; never persisted to state.json).
type ListedItem struct {
	ID        any
	Key       string
	Project   string
	Kind      string
	Title     string
	URL       string
	CreatedAt string
	UpdatedAt string
	Payload   any
}

// CommandSpec describes a deterministic kind:"command" gate.
type CommandSpec struct {
	Cmd     string
	Args    []string
	Cwd     string
	Repos   []string
	Timeout time.Duration
}

// StageContext provides file paths, rubric text, and mount settings to stage callbacks.
type StageContext struct {
	EvidenceFile         string
	OutputFile           string
	StepDir              string
	RubricExtensionsFile string
	RubricText           string
	Config               Config
	WritableRepos        []string
	ReadOnlyRepos        []string
	WorkspaceAccess      string
	DockerImage          string
	SandboxMode          string
	AllowUnsafeHost      bool
	Repos                []string
}

// StageDecision is returned by Stage.Resolve to update an ItemRecord.
type StageDecision struct {
	Done                      bool
	Bucket                    string
	FinalReason               string
	HasFinalReason            bool
	Meta                      map[string]any
	IncrementRetry            bool
	IncrementStageRetry       string
	StageRetries              map[string]int
	ResetStageIDs             []string
	PauseModelRoleOnRateLimit bool
}

// Stage defines one deterministic command gate or LLM verification stage.
type Stage struct {
	ID                string
	Kind              string // "llm" (default) | "command"
	ModelRole         string
	WorkspaceAccess   string
	RubricWritable    bool
	ShouldRun         func(rec *ItemRecord, stageFilter map[string]bool, cfg Config) bool
	BuildCommand      func(rec *ItemRecord, ctx StageContext) CommandSpec
	BuildPrompt       func(rec *ItemRecord, ctx StageContext) string
	Validate          func(obj map[string]any) (map[string]any, error)
	ValidateGrounding func(val map[string]any, rec *ItemRecord) error
	Resolve           func(rec *ItemRecord, res StageResult, cfg Config) StageDecision
}

// OuterPassResult is returned by an adapter's optional OuterPass hook.
type OuterPassResult struct {
	Incremented   bool
	UpdatedRubric bool
	ContinueLoop  bool
	RequeuedKeys  []string
}

// PreflightResult is returned by an adapter's optional PreflightApply hook.
type PreflightResult struct {
	OK    bool
	Error string
}

// ApplyResult is returned by an adapter's optional ApplyAction hook.
type ApplyResult struct {
	OK           bool
	Skipped      bool
	NoSideEffect bool
	NextBucket   string
	Note         string
	Error        string
}

// Adapter is the pluggable workload interface implemented by pr-fleet and waypoint-requests.
type Adapter interface {
	Name() string
	KnownBuckets() []string
	InProgressBuckets() []string
	ExternalCloseBucket() string
	AppliedBucket() string
	EscalatedBucket() string
	ResumeStageIDs() []string
	BucketTones() map[string]string
	StateDirSlug(opts AdapterOpts) string
	GetSourceVersion(item ListedItem) string
	SummarizeStage0ForDashboard(rec *ItemRecord) any
	ListItems(ctx context.Context, cfg Config) ([]ListedItem, error)
	CollectEvidence(ctx context.Context, item ListedItem, rec *ItemRecord, cfg Config) (map[string]any, error)
	Stages() []Stage
	FormatReport(state *State, summary StateSummary, cfg Config) string
}

// ApplyScriptAdapter is an optional interface for adapters that generate apply-actions.sh.
type ApplyScriptAdapter interface {
	FormatApplyScript(state *State, cfg Config) string
}

// ActionAdapter is an optional interface for adapters that support explicit --apply-actions.
type ActionAdapter interface {
	ApplyEligibleBuckets(includeDeterministic, includeVerified bool) []string
	PreflightApply(ctx context.Context, cfg Config, logFn func(string)) PreflightResult
	ApplyAction(ctx context.Context, rec *ItemRecord, cfg Config) ApplyResult
}

// OuterPassAdapter is an optional interface for nested inner/outer refinement loops.
type OuterPassAdapter interface {
	OuterPass(ctx context.Context, state *State, cfg Config, outerIter int, pausedRoles map[string]bool, runStage StageRunnerFunc, logFn func(string)) (OuterPassResult, error)
}

var unsafeItemKeyRe = regexp.MustCompile(`[^a-zA-Z0-9_.-]+`)

// ItemStepDir returns the per-item artifact directory <stateDir>/items/<sanitized-key>.
func ItemStepDir(stateDir, itemKey string) string {
	safe := unsafeItemKeyRe.ReplaceAllString(itemKey, "_")
	return filepath.Join(stateDir, "items", safe)
}

// WriteReports writes verify-summary.json, REPORT.md, and optional apply-actions.sh.
func WriteReports(cfg Config, adapter Adapter, state *State) (StateSummary, error) {
	if err := os.MkdirAll(cfg.StateDir, 0o750); err != nil {
		return StateSummary{}, err
	}
	summary := SummarizeState(state, adapter.KnownBuckets(), adapter.InProgressBuckets())
	sumBytes, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		return summary, err
	}
	sumBytes = append(sumBytes, '\n')
	if err := os.WriteFile(filepath.Join(cfg.StateDir, "verify-summary.json"), sumBytes, 0o600); err != nil {
		return summary, err
	}
	md := adapter.FormatReport(state, summary, cfg)
	if md != "" {
		if err := os.WriteFile(filepath.Join(cfg.StateDir, "REPORT.md"), []byte(md), 0o600); err != nil {
			return summary, err
		}
	}
	if sa, ok := adapter.(ApplyScriptAdapter); ok {
		if sh := sa.FormatApplyScript(state, cfg); sh != "" {
			shPath := filepath.Join(cfg.StateDir, "apply-actions.sh")
			if err := os.WriteFile(shPath, []byte(sh), 0o700); err != nil { // #nosec G306 -- intentionally executable user-only script
				return summary, err
			}
		}
	}
	return summary, nil
}

// DeterministicCommandInvocation wraps SandboxInvocation with the CommandSpec.
type DeterministicCommandInvocation struct {
	*SandboxInvocation
	Spec CommandSpec
}

// BuildDeterministicCommandInvocation builds the zero-egress Docker invocation
// for a kind:"command" gate (networkMode:"none", no opencode auth).
func BuildDeterministicCommandInvocation(stage Stage, rec *ItemRecord, sctx StageContext) (*DeterministicCommandInvocation, error) {
	if stage.BuildCommand == nil {
		return nil, fmt.Errorf("command stage %q missing BuildCommand", stage.ID)
	}
	spec := stage.BuildCommand(rec, sctx)
	cfg := sctx.Config
	stepDir := sctx.StepDir
	if stepDir == "" {
		stepDir = spec.Cwd
	}
	if stepDir == "" {
		stepDir = cfg.StateDir
	}
	if stepDir == "" {
		return nil, errors.New("BuildDeterministicCommandInvocation requires StageContext.StepDir")
	}
	wsAccess := sctx.WorkspaceAccess
	if wsAccess == "" {
		wsAccess = stage.WorkspaceAccess
	}
	if wsAccess == "" {
		wsAccess = cfg.WorkspaceAccess
	}
	if wsAccess == "" {
		wsAccess = WorkspaceAccessRO
	}
	writableRepos := sctx.WritableRepos
	if len(writableRepos) == 0 && rec != nil && rec.Stage0 != nil {
		writableRepos = AnyStringSlice(rec.Stage0["writableRepos"])
	}
	readOnlyRepos := sctx.ReadOnlyRepos
	if len(readOnlyRepos) == 0 && rec != nil && rec.Stage0 != nil {
		readOnlyRepos = AnyStringSlice(rec.Stage0["readOnlyRepos"])
	}
	dockerBin := cfg.DockerBin
	if dockerBin == "" {
		dockerBin = "docker"
	}
	image := sctx.DockerImage
	if image == "" {
		image = cfg.DockerImage
	}
	if image == "" {
		image = SelectDockerImage("", dockerBin, nil)
	}
	if image == "" {
		return nil, errors.New("fail-closed sandbox error: deterministic command stage in docker mode requires a Docker image")
	}
	noAuth := false
	workdir := spec.Cwd
	if workdir == "" {
		workdir = stepDir
	}
	repos := sctx.Repos
	if len(repos) == 0 {
		repos = spec.Repos
	}
	stageID := stage.ID
	if stageID == "" {
		stageID = "command"
	}
	inv, err := BuildSandboxInvocation(SandboxInvocationOptions{
		Image:               image,
		ContainerName:       SanitizeContainerName("wp-verify-cmd", stageID),
		InnerCmd:            spec.Cmd,
		InnerArgs:           spec.Args,
		StepDir:             stepDir,
		StateDir:            cfg.StateDir,
		WorkspaceAccess:     wsAccess,
		WritableRepos:       writableRepos,
		ReadOnlyRepos:       readOnlyRepos,
		Repos:               repos,
		Workdir:             workdir,
		NetworkMode:         "none",
		IncludeOpencodeAuth: &noAuth,
		MemoryLimit:         cfg.DockerMemory,
		CPULimit:            cfg.DockerCPUs,
		HostHome:            cfg.HostHome,
		DockerBin:           dockerBin,
	})
	if err != nil {
		return nil, err
	}
	return &DeterministicCommandInvocation{
		SandboxInvocation: inv,
		Spec:              spec,
	}, nil
}

// RunDeterministicCommandStage executes a deterministic kind:"command" gate
// with streaming rolling-tail capture (no 1 MiB ENOBUFS, fixing #13221) and
// strict Docker/host sandbox enforcement.
func RunDeterministicCommandStage(ctx context.Context, stage Stage, rec *ItemRecord, sctx StageContext) StageResult {
	cfg := sctx.Config
	startedAt := time.Now()
	mode := sctx.SandboxMode
	if mode == "" {
		mode = cfg.SandboxMode
	}
	if mode == "" {
		mode = SandboxModeDocker
	}

	failResult := func(exitCode int, stdoutTail, stderrTail, errMsg string, transient bool) StageResult {
		if exitCode == 0 {
			exitCode = 1
		}
		return StageResult{
			OK:         false,
			ExitCode:   exitCode,
			Transient:  transient,
			DurationMs: time.Since(startedAt).Milliseconds(),
			Error:      tailString(errMsg, 4000),
			Value: map[string]any{
				"final":      true,
				"verdict":    "FAIL",
				"stdoutTail": tailString(stdoutTail, 2000),
				"stderrTail": tailString(stderrTail, 2000),
			},
		}
	}

	validatedMode, err := ValidateSandboxMode(mode)
	if err != nil {
		return failResult(1, "", err.Error(), err.Error(), false)
	}

	runStreaming := func(cmdBin string, cmdArgs []string, cwd string, env []string, timeout time.Duration) (string, string, int, error) {
		if timeout <= 0 {
			timeout = 10 * time.Minute
		}
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		cmd := exec.CommandContext(cctx, cmdBin, cmdArgs...) // #nosec G204 -- validated docker or adapter command gate
		cmd.Dir = cwd
		if len(env) > 0 {
			cmd.Env = env
		}
		outBuf := newRollingTailBuffer(64 * 1024)
		errBuf := newRollingTailBuffer(64 * 1024)
		cmd.Stdout = outBuf
		cmd.Stderr = errBuf
		err := cmd.Run()
		code := 0
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = ee.ExitCode()
			} else {
				code = 1
			}
		}
		return outBuf.String(), errBuf.String(), code, err
	}

	if validatedMode == SandboxModeDocker {
		if !IsDockerAvailable(cfg.DockerBin) {
			msg := "fail-closed sandbox error: deterministic command stage in docker mode requires a running Docker daemon"
			return failResult(1, "", msg, msg, true)
		}
		built, err := BuildDeterministicCommandInvocation(stage, rec, sctx)
		if err != nil {
			return failResult(1, "", err.Error(), err.Error(), true)
		}
		defer CleanupSandboxHome(built.SandboxHome)
		cwd := sctx.StepDir
		if cwd == "" {
			cwd = built.Spec.Cwd
		}
		stdoutTail, stderrTail, exitCode, runErr := runStreaming(built.Cmd, built.Args, cwd, nil, built.Spec.Timeout)
		if runErr != nil {
			StopDockerContainerSafe(built.ContainerName, cfg.DockerBin)
			errMsg := stderrTail
			if errMsg == "" {
				errMsg = runErr.Error()
			}
			return failResult(exitCode, stdoutTail, stderrTail, errMsg, errors.Is(runErr, context.DeadlineExceeded))
		}
		return StageResult{
			OK:         true,
			ExitCode:   0,
			DurationMs: time.Since(startedAt).Milliseconds(),
			Value: map[string]any{
				"final":      true,
				"verdict":    "PASS",
				"stdoutTail": tailString(stdoutTail, 4000),
			},
		}
	}

	// Explicit host mode: refuse ro/none workspaces without AllowUnsafeHost.
	hostAccess := sctx.WorkspaceAccess
	if hostAccess == "" {
		hostAccess = stage.WorkspaceAccess
	}
	if hostAccess == "" {
		hostAccess = cfg.WorkspaceAccess
	}
	if hostAccess == "" {
		hostAccess = WorkspaceAccessRO
	}
	if hostAccess != WorkspaceAccessRW && !cfg.AllowUnsafeHost && !sctx.AllowUnsafeHost {
		msg := fmt.Sprintf("fail-closed sandbox error: deterministic command stage in host mode cannot enforce workspaceAccess=%s; use sandboxMode=docker or pass --allow-unsafe-host", hostAccess)
		return failResult(1, "", msg, msg, false)
	}
	spec := stage.BuildCommand(rec, sctx)
	sbBase := filepath.Join(cfg.StateDir, ".sandbox-homes")
	if cfg.StateDir == "" {
		base := sctx.StepDir
		if base == "" {
			base = os.TempDir()
		}
		sbBase = filepath.Join(base, ".sandbox-homes")
	}
	ephemeralSb, err := PrepareSandboxHome(sbBase, cfg.HostHome, SandboxHomeOptions{
		IncludeOpencodeAuth: false,
		ForHostMode:         true,
	})
	if err != nil {
		return failResult(1, "", err.Error(), err.Error(), true)
	}
	defer CleanupSandboxHome(ephemeralSb)

	cwd := spec.Cwd
	if cwd == "" {
		cwd = sctx.StepDir
	}
	env := mergeEnvOverrides(os.Environ(), BuildSanitizedWaypointEnv(ephemeralSb))
	stdoutTail, stderrTail, exitCode, runErr := runStreaming(spec.Cmd, spec.Args, cwd, env, spec.Timeout)
	if runErr != nil {
		errMsg := stderrTail
		if errMsg == "" {
			errMsg = runErr.Error()
		}
		return failResult(exitCode, stdoutTail, stderrTail, errMsg, errors.Is(runErr, context.DeadlineExceeded))
	}
	return StageResult{
		OK:         true,
		ExitCode:   0,
		DurationMs: time.Since(startedAt).Milliseconds(),
		Value: map[string]any{
			"final":      true,
			"verdict":    "PASS",
			"stdoutTail": tailString(stdoutTail, 4000),
		},
	}
}

func tailString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[len(s)-maxLen:]
}

// StageRunnerFunc is a test seam for RunVerifyLoop.
type StageRunnerFunc func(ctx context.Context, opts StageRunOptions) StageResult

// CommandStageRunnerFunc is a test seam for RunVerifyLoop.
type CommandStageRunnerFunc func(ctx context.Context, stage Stage, rec *ItemRecord, sctx StageContext) StageResult

// RunLoopOptions configures RunVerifyLoop.
type RunLoopOptions struct {
	Config            Config
	Adapter           Adapter
	Stage0Only        bool
	OnlyStageIDs      []string
	RunStageFn        StageRunnerFunc
	RunCommandStageFn CommandStageRunnerFunc
	Log               func(string)
}

// RunLoopResult returns the final persisted State and StateSummary.
type RunLoopResult struct {
	State   *State
	Summary StateSummary
}

// RunVerifyLoop executes the adapter-agnostic Stage 0 + multi-stage command/LLM +
// optional nested outerPass verification loop under state.lock.
func RunVerifyLoop(ctx context.Context, opts RunLoopOptions) (*RunLoopResult, error) {
	cfg := opts.Config
	adapter := opts.Adapter
	runStageFn := opts.RunStageFn
	if runStageFn == nil {
		runStageFn = RunValidatedStage
	}
	runCmdFn := opts.RunCommandStageFn
	if runCmdFn == nil {
		runCmdFn = RunDeterministicCommandStage
	}
	logFn := opts.Log
	if logFn == nil {
		logFn = func(msg string) { _, _ = fmt.Fprintln(os.Stdout, msg) }
	}

	unlock, err := AcquireStateLock(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	defer unlock()

	state, err := LoadState(cfg.StateDir, adapter.Name())
	if err != nil {
		return nil, err
	}

	var pausedModelRoles map[string]bool
	failState := func(runErr error) (*RunLoopResult, error) {
		state.Status = "error"
		state.Heartbeat = nil
		_ = SaveHeartbeatAtomic(cfg.StateDir, nil)
		_ = SaveStateAtomic(cfg.StateDir, state)
		return nil, runErr
	}

	state.Status = "running"
	if state.StartedAt == "" {
		state.StartedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}

	logFn(fmt.Sprintf("[verify-loop] Listing items via adapter=%s...", adapter.Name()))
	listed, err := adapter.ListItems(ctx, cfg)
	if err != nil {
		return failState(err)
	}
	listedByKey := make(map[string]ListedItem, len(listed))
	for _, it := range listed {
		listedByKey[it.Key] = it
	}
	UpsertItems(state, listed, UpsertOptions{
		ExternalCloseBucket:   adapter.ExternalCloseBucket(),
		TerminalAppliedBucket: adapter.AppliedBucket(),
		GetSourceVersion:      adapter.GetSourceVersion,
	})
	if err := SaveStateAtomic(cfg.StateDir, state); err != nil {
		return failState(err)
	}
	logFn(fmt.Sprintf("[verify-loop] Loaded %d items.", len(state.Order)))

	stages := adapter.Stages()
	var stageFilter map[string]bool
	if len(opts.OnlyStageIDs) > 0 {
		stageFilter = make(map[string]bool, len(opts.OnlyStageIDs))
		for _, sid := range opts.OnlyStageIDs {
			stageFilter[sid] = true
		}
	}
	maxOuter := cfg.MaxOuterPasses
	if maxOuter < 1 {
		maxOuter = 1
	}

	totalProcessed := 0
	for outerIter := 1; outerIter <= maxOuter; outerIter++ {
		pausedModelRoles = map[string]bool{}
		passProcessed := 0
		hitLimit := false

		for _, key := range state.Order {
			if cfg.Limit > 0 && totalProcessed >= cfg.Limit {
				hitLimit = true
				break
			}
			rec := state.Items[key]
			if rec == nil {
				continue
			}
			if rec.Stages == nil {
				rec.Stages = map[string]*StageResult{}
			}
			if rec.Meta == nil {
				rec.Meta = map[string]any{}
			}
			if rec.StageRetries == nil {
				rec.StageRetries = map[string]int{}
			}

			// Stage 0 eligibility is bucket-scoped (Audit #7563.2): never resurrect
			// closed_external items or infinitely retry Stage-0-escalated items.
			stage0Eligible := rec.Bucket == BucketPending || rec.Bucket == BucketDeferred
			needsStage0 := rec.Stage0 == nil && stageFilter == nil && stage0Eligible
			eligibleStage := false
			if !opts.Stage0Only {
				for _, st := range stages {
					if stageFilter != nil && !stageFilter[st.ID] {
						continue
					}
					if st.ModelRole != "" && pausedModelRoles[st.ModelRole] {
						continue
					}
					if st.ShouldRun != nil && st.ShouldRun(rec, stageFilter, cfg) {
						eligibleStage = true
						break
					}
				}
			}
			if !needsStage0 && !eligibleStage {
				continue
			}

			stepDir := ItemStepDir(cfg.StateDir, rec.Key)
			if err := os.MkdirAll(stepDir, 0o750); err != nil {
				return failState(err)
			}
			evidenceFile := filepath.Join(stepDir, "evidence.json")

			// --- STAGE 0: Deterministic evidence collection (0 LLM tokens) ---
			if rec.Stage0 == nil && needsStage0 {
				logFn(fmt.Sprintf("[stage0] Collecting deterministic evidence for %s...", rec.Key))
				listedItem, hasListed := listedByKey[rec.Key]
				if !hasListed {
					listedItem = ListedItem{
						ID:        rec.ID,
						Key:       rec.Key,
						Project:   rec.Project,
						Kind:      rec.Kind,
						Title:     rec.Title,
						URL:       rec.URL,
						CreatedAt: rec.CreatedAt,
						UpdatedAt: rec.Raw.UpdatedAt,
					}
				}
				stage0, s0Err := adapter.CollectEvidence(ctx, listedItem, rec, cfg)
				if s0Err != nil {
					// Fail closed (Audit #7528.2/#7528.10): leave stage0 nil, defer while retries remain, else escalate.
					rec.Stage0 = nil
					rec.StageRetries["stage0"]++
					rec.RetryCount++
					maxRetries := cfg.MaxStageRetries
					errText := s0Err.Error()
					if rec.StageRetries["stage0"] <= maxRetries {
						rec.Bucket = BucketDeferred
						rec.FinalReason = fmt.Sprintf("Stage 0 evidence collection transient failure (retry %d/%d): %s",
							rec.StageRetries["stage0"], maxRetries, errText)
					} else {
						esc := adapter.EscalatedBucket()
						if esc == "" {
							esc = "escalated"
						}
						known := adapter.KnownBuckets()
						if len(known) == 0 || slices.Contains(known, esc) {
							rec.Bucket = esc
						} else {
							rec.Bucket = BucketDeferred
						}
						rec.FinalReason = "Stage 0 evidence collection failed closed: " + errText
					}
					okFalse := false
					rec.Attempts = append(rec.Attempts, AttemptRecord{
						Round:   maxInt(rec.Round, 1),
						StageID: "stage0",
						OK:      &okFalse,
						Verdict: rec.Bucket,
						Model:   "deterministic",
						Error:   truncateStr(errText, 240),
						At:      time.Now().UTC().Format(time.RFC3339Nano),
					})
					rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
					if err := SaveStateAtomic(cfg.StateDir, state); err != nil {
						return failState(err)
					}
					logFn(fmt.Sprintf("[stage0] %s -> %s (%s)", rec.Key, rec.Bucket, rec.FinalReason))
					totalProcessed++
					passProcessed++
					continue
				}

				rec.Stage0 = stage0
				if evBytes, err := json.MarshalIndent(stage0, "", "  "); err == nil {
					_ = os.WriteFile(evidenceFile, append(evBytes, '\n'), 0o600)
				}

				if sc, _ := stage0["shortCircuit"].(bool); sc {
					okTrue := true
					rec.Attempts = append(rec.Attempts, AttemptRecord{
						Round:   maxInt(rec.Round, 1),
						StageID: "stage0",
						OK:      &okTrue,
						Verdict: AnyString(stage0["bucket"]),
						RuleID:  AnyString(stage0["ruleId"]),
						Model:   "deterministic",
						At:      time.Now().UTC().Format(time.RFC3339Nano),
					})
					if b := AnyString(stage0["bucket"]); b != "" {
						rec.Bucket = b
					}
					if fr := AnyString(stage0["finalReason"]); fr != "" {
						rec.FinalReason = fr
					} else {
						rec.FinalReason = "Deterministic Stage 0 resolution"
					}
					if metaMap, ok := stage0["meta"].(map[string]any); ok {
						for mk, mv := range metaMap {
							rec.Meta[mk] = mv
						}
					}
					rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
					if err := SaveStateAtomic(cfg.StateDir, state); err != nil {
						return failState(err)
					}
					logFn(fmt.Sprintf("[stage0] %s -> %s (%s)", rec.Key, rec.Bucket, rec.FinalReason))
					totalProcessed++
					passProcessed++
					continue
				}

				// Deferred item recovered at Stage 0 -> re-enter triage as pending (Audit #7563.2).
				if rec.Bucket == BucketDeferred {
					rec.Bucket = BucketPending
					rec.FinalReason = ""
				}
				if err := SaveStateAtomic(cfg.StateDir, state); err != nil {
					return failState(err)
				}
			}

			if opts.Stage0Only {
				totalProcessed++
				passProcessed++
				continue
			}

			// Never launch Stage 1-3 without collected Stage 0 evidence (Audit #7528.2).
			if rec.Stage0 == nil {
				continue
			}

			writableRepos := AnyStringSlice(rec.Stage0["writableRepos"])
			readOnlyRepos := AnyStringSlice(rec.Stage0["readOnlyRepos"])

			onHeartbeat := func(hb Heartbeat) {
				hb.ItemKey = rec.Key
				state.Heartbeat = &hb
				_ = SaveHeartbeatAtomic(cfg.StateDir, &hb)
			}

			rubricText := ""
			if cfg.RubricExtensionsFile != "" {
				if b, err := os.ReadFile(cfg.RubricExtensionsFile); err == nil { // #nosec G304 -- configured rubric extensions file
					rubricText = strings.TrimSpace(string(b))
				}
			}

			ranAnyStage := false
			for _, st := range stages {
				if stageFilter != nil && !stageFilter[st.ID] {
					continue
				}
				if st.ShouldRun == nil || !st.ShouldRun(rec, stageFilter, cfg) {
					continue
				}
				if st.ModelRole != "" && pausedModelRoles[st.ModelRole] {
					logFn(fmt.Sprintf("[%s] %s deferred (model role %s rate-limited in this pass)", st.ID, rec.Key, st.ModelRole))
					break
				}

				outFile := filepath.Join(stepDir, st.ID+"-output.json")
				logFile := filepath.Join(stepDir, st.ID+".log")
				wsAccess := st.WorkspaceAccess
				if wsAccess == "" {
					wsAccess = cfg.WorkspaceAccess
				}
				if wsAccess == "" {
					wsAccess = WorkspaceAccessRO
				}
				sctx := StageContext{
					EvidenceFile:         evidenceFile,
					OutputFile:           outFile,
					StepDir:              stepDir,
					RubricExtensionsFile: cfg.RubricExtensionsFile,
					RubricText:           rubricText,
					Config:               cfg,
					WritableRepos:        writableRepos,
					ReadOnlyRepos:        readOnlyRepos,
					WorkspaceAccess:      wsAccess,
				}

				var result StageResult
				if st.Kind == "command" {
					logFn(fmt.Sprintf("[%s:command] Running deterministic gate on %s...", st.ID, rec.Key))
					result = runCmdFn(ctx, st, rec, sctx)
				} else {
					modelSpec, hasRole := cfg.Models[st.ModelRole]
					if !hasRole || modelSpec.Model == "" {
						result = StageResult{
							OK:    false,
							Error: fmt.Sprintf("stage %q modelRole %q is not configured in config.Models", st.ID, st.ModelRole),
						}
					} else {
						prompt := st.BuildPrompt(rec, sctx)
						var groundingFn func(map[string]any) error
						if st.ValidateGrounding != nil {
							vg := st.ValidateGrounding
							groundingFn = func(val map[string]any) error { return vg(val, rec) }
						}
						logFn(fmt.Sprintf("[%s:%s] Running on %s...", st.ID, st.ModelRole, rec.Key))
						result = runStageFn(ctx, StageRunOptions{
							Config:               cfg,
							ModelSpec:            modelSpec,
							Prompt:               prompt,
							OutputFile:           outFile,
							Validate:             st.Validate,
							ValidateGrounding:    groundingFn,
							StepDir:              stepDir,
							WritableRepos:        writableRepos,
							ReadOnlyRepos:        readOnlyRepos,
							WorkspaceAccess:      wsAccess,
							RubricExtensionsFile: cfg.RubricExtensionsFile,
							RubricWritable:       st.RubricWritable,
							LogPath:              logFile,
							Title:                st.ID + "-" + rec.Key,
							OnHeartbeat:          onHeartbeat,
						})
					}
				}

				ranAnyStage = true
				resCopy := result
				rec.Stages[st.ID] = &resCopy

				okVal := result.OK
				verdict := ""
				conf := ""
				origVerdict := ""
				downgraded := false
				var usage any
				if result.Value != nil {
					verdict = AnyString(result.Value["verdict"])
					conf = AnyString(result.Value["confidence"])
					origVerdict = AnyString(result.Value["original_verdict"])
					if origVerdict == "" {
						origVerdict = AnyString(result.Value["originalVerdict"])
					}
					if origVerdict == "" {
						origVerdict = verdict
					}
					if d, ok := result.Value["downgraded_from_low_confidence"].(bool); ok {
						downgraded = d
					} else if d, ok := result.Value["downgraded"].(bool); ok {
						downgraded = d
					}
					usage = result.Value["usage"]
				}
				modelLabel := result.Model
				if modelLabel == "" {
					modelLabel = st.Kind
				}
				errMsg := ""
				if !result.OK {
					errMsg = truncateStr(result.Error, 240)
				}
				rec.Attempts = append(rec.Attempts, AttemptRecord{
					Round:           maxInt(rec.Round, 1),
					StageID:         st.ID,
					OK:              &okVal,
					Verdict:         verdict,
					Confidence:      conf,
					OriginalVerdict: origVerdict,
					Downgraded:      downgraded,
					Usage:           usage,
					Model:           modelLabel,
					DurationMs:      result.DurationMs,
					Error:           errMsg,
					At:              time.Now().UTC().Format(time.RFC3339Nano),
				})

				decision := st.Resolve(rec, result, cfg)
				if decision.Bucket != "" {
					rec.Bucket = decision.Bucket
				}
				if decision.HasFinalReason || decision.FinalReason != "" {
					rec.FinalReason = decision.FinalReason
				}
				for mk, mv := range decision.Meta {
					rec.Meta[mk] = mv
				}
				if decision.IncrementStageRetry != "" {
					rec.StageRetries[decision.IncrementStageRetry]++
					if decision.IncrementRetry {
						rec.RetryCount++
					}
				} else if decision.IncrementRetry {
					rec.RetryCount++
				}
				for sid, cnt := range decision.StageRetries {
					rec.StageRetries[sid] = cnt
				}
				for _, rid := range decision.ResetStageIDs {
					delete(rec.Stages, rid)
				}
				if decision.PauseModelRoleOnRateLimit && !result.OK && result.RateLimited && st.ModelRole != "" {
					pausedModelRoles[st.ModelRole] = true
					logFn(fmt.Sprintf("[%s] Free-tier rate limit hit on %s (%s); deferring remaining %s checks without spending paid quota.",
						st.ID, st.ModelRole, result.Error, st.ID))
				}
				rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
				if err := SaveStateAtomic(cfg.StateDir, state); err != nil {
					return failState(err)
				}
				if decision.Done {
					logFn(fmt.Sprintf("[%s] %s -> %s", st.ID, rec.Key, rec.Bucket))
					break
				}
			}

			if ranAnyStage {
				totalProcessed++
				passProcessed++
				if passProcessed%5 == 0 {
					_, _ = WriteReports(cfg, adapter, state)
				}
			}
		}

		continueOuter := false
		if !opts.Stage0Only && stageFilter == nil && !hitLimit {
			if opa, ok := adapter.(OuterPassAdapter); ok {
				outerRes, oErr := opa.OuterPass(ctx, state, cfg, outerIter, pausedModelRoles, runStageFn, logFn)
				if oErr != nil {
					return failState(oErr)
				}
				if outerRes.Incremented || outerRes.UpdatedRubric || outerRes.ContinueLoop {
					state.OuterPass++
				}
				for _, rk := range outerRes.RequeuedKeys {
					if rec := state.Items[rk]; rec != nil {
						ResetItemForNewRound(rec, "outer_pass_requeue", false)
					}
				}
				if err := SaveStateAtomic(cfg.StateDir, state); err != nil {
					return failState(err)
				}
				continueOuter = outerRes.ContinueLoop
			}
		}
		if !continueOuter {
			break
		}
	}

	state.Heartbeat = nil
	_ = SaveHeartbeatAtomic(cfg.StateDir, nil)

	// Compute summary once, stamp final status/completedAt, save, then write reports once (fixes #13230).
	preSummary := SummarizeState(state, adapter.KnownBuckets(), adapter.InProgressBuckets())
	inProg := adapter.InProgressBuckets()
	if len(inProg) == 0 {
		inProg = []string{BucketPending, BucketDeferred}
	}
	remaining := 0
	for _, b := range inProg {
		remaining += preSummary.Counts[b]
	}
	if remaining == 0 {
		state.Status = "completed"
		state.CompletedAt = time.Now().UTC().Format(time.RFC3339Nano)
	} else if len(pausedModelRoles) > 0 {
		state.Status = "paused_rate_limit"
	} else {
		state.Status = "idle"
	}
	if err := SaveStateAtomic(cfg.StateDir, state); err != nil {
		return failState(err)
	}
	finalSummary, err := WriteReports(cfg, adapter, state)
	if err != nil {
		return failState(err)
	}
	return &RunLoopResult{State: state, Summary: finalSummary}, nil
}

// ApplyActionsOptions configures ApplyAdapterActions.
type ApplyActionsOptions struct {
	Config          Config
	Adapter         Adapter
	EligibleBuckets []string
	Limit           int
	Log             func(string)
}

// ApplyActionsSummary reports counts and final StateSummary from ApplyAdapterActions.
type ApplyActionsSummary struct {
	Attempted int          `json:"attempted"`
	Applied   int          `json:"applied"`
	Skipped   int          `json:"skipped"`
	Failed    int          `json:"failed"`
	Summary   StateSummary `json:"summary"`
}

// ApplyAdapterActions executes explicit opt-in adapter side effects under state.lock.
// Enforces cfg.DryRun == false and never re-applies items with AppliedAt set.
func ApplyAdapterActions(ctx context.Context, opts ApplyActionsOptions) (*ApplyActionsSummary, error) {
	if opts.Config.DryRun {
		return nil, errors.New("refusing to apply actions while config.DryRun is true; pass dryRun: false explicitly")
	}
	actionAdapter, ok := opts.Adapter.(ActionAdapter)
	if !ok {
		return nil, fmt.Errorf("adapter %q does not support applyAction", opts.Adapter.Name())
	}
	logFn := opts.Log
	if logFn == nil {
		logFn = func(msg string) { _, _ = fmt.Fprintln(os.Stdout, msg) }
	}

	unlock, err := AcquireStateLock(opts.Config.StateDir)
	if err != nil {
		return nil, err
	}
	defer unlock()

	if pre := actionAdapter.PreflightApply(ctx, opts.Config, logFn); !pre.OK {
		return nil, fmt.Errorf("apply preflight failed: %s", pre.Error)
	}

	state, err := LoadState(opts.Config.StateDir, opts.Adapter.Name())
	if err != nil {
		return nil, err
	}
	knownBuckets := opts.Adapter.KnownBuckets()
	if len(knownBuckets) > 0 && opts.Adapter.AppliedBucket() != "" && !slices.Contains(knownBuckets, opts.Adapter.AppliedBucket()) {
		return nil, fmt.Errorf("adapter %q appliedBucket %q is not in knownBuckets (%s)",
			opts.Adapter.Name(), opts.Adapter.AppliedBucket(), strings.Join(knownBuckets, ", "))
	}

	allowed := make(map[string]bool, len(opts.EligibleBuckets))
	for _, b := range opts.EligibleBuckets {
		allowed[b] = true
	}

	var attempted, applied, skipped, failed int
	for _, key := range state.Order {
		if opts.Limit > 0 && attempted >= opts.Limit {
			break
		}
		rec := state.Items[key]
		if rec == nil || !allowed[rec.Bucket] || rec.AppliedAt != "" {
			continue
		}
		attempted++
		res := actionAdapter.ApplyAction(ctx, rec, opts.Config)
		if res.OK {
			nextBucket := res.NextBucket
			if nextBucket == "" {
				nextBucket = opts.Adapter.AppliedBucket()
			}
			if nextBucket == "" {
				nextBucket = "applied"
			}
			if len(knownBuckets) > 0 && !slices.Contains(knownBuckets, nextBucket) {
				applyErr := fmt.Sprintf("applyAction for %s returned unknown bucket %q not in adapter.knownBuckets (%s)",
					rec.Key, nextBucket, strings.Join(knownBuckets, ", "))
				if !res.NoSideEffect {
					rec.AppliedAt = time.Now().UTC().Format(time.RFC3339Nano)
				}
				rec.ApplyError = applyErr
				rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
				_ = SaveStateAtomic(opts.Config.StateDir, state)
				logFn(fmt.Sprintf("[apply] %s: %s", rec.Key, applyErr))
				return nil, errors.New(applyErr)
			}
			rec.Bucket = nextBucket
			if !res.NoSideEffect {
				rec.AppliedAt = time.Now().UTC().Format(time.RFC3339Nano)
			}
			rec.ApplyError = ""
			applied++
			logFn(fmt.Sprintf("[apply] %s -> %s: %s", rec.Key, rec.Bucket, res.Note))
		} else if res.Skipped {
			skipped++
			if res.Error != "" {
				rec.ApplyError = res.Error
			} else {
				rec.ApplyError = "Skipped by freshness guard"
			}
			logFn(fmt.Sprintf("[apply] Skipped %s: %s", rec.Key, rec.ApplyError))
		} else {
			failed++
			if res.Error != "" {
				rec.ApplyError = res.Error
			} else {
				rec.ApplyError = "unknown error"
			}
			logFn(fmt.Sprintf("[apply] Failed %s: %s", rec.Key, rec.ApplyError))
		}
		rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		if err := SaveStateAtomic(opts.Config.StateDir, state); err != nil {
			return nil, err
		}
	}

	summary, err := WriteReports(opts.Config, opts.Adapter, state)
	if err != nil {
		return nil, err
	}
	return &ApplyActionsSummary{
		Attempted: attempted,
		Applied:   applied,
		Skipped:   skipped,
		Failed:    failed,
		Summary:   summary,
	}, nil
}

func truncateStr(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
