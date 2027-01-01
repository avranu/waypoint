package verifyloop

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

const stallProbeFallbackModel = "basalt-eshu/qwen4-35b-a3b-abliterated"

var (
	activeContainersMu sync.Mutex
	activeContainers   = map[string]string{} // containerName -> dockerBin
	signalCleanupOnce  sync.Once
)

func installSignalCleanup() {
	signalCleanupOnce.Do(func() {
		ch := make(chan os.Signal, 2)
		signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
		go func() {
			sig := <-ch
			activeContainersMu.Lock()
			snapshot := make(map[string]string, len(activeContainers))
			for k, v := range activeContainers {
				snapshot[k] = v
			}
			activeContainers = map[string]string{}
			activeContainersMu.Unlock()

			for name, bin := range snapshot {
				StopDockerContainerSafe(name, bin)
			}
			if sig == syscall.SIGINT {
				os.Exit(130)
			}
			os.Exit(143)
		}()
	})
}

// CommandInvocation holds a command binary and its argument vector.
type CommandInvocation struct {
	Cmd  string
	Args []string
}

// BuildOpenCodeInvocation builds the standalone archived `opencode run` command.
func BuildOpenCodeInvocation(cfg Config, model, prompt, title string) CommandInvocation {
	if title == "" {
		title = "verify"
	}
	return CommandInvocation{
		Cmd: cfg.OpenCodeBin,
		Args: []string{
			"run",
			"--standalone",
			"--auto",
			"--archived",
			"--title",
			title,
			"--model",
			model,
			prompt,
		},
	}
}

// ModelTiers separates free/local models from opt-in paid fallback models.
type ModelTiers struct {
	FreeModels []string
	PaidModels []string
}

// ResolveModelTiers splits a ModelSpec into free/local models vs opt-in paid models
// so paid fallbacks are ONLY ever used after ALL free models fail with confirmed
// quota/rate-limit exhaustion (never after schema errors, crashes, or timeouts).
func ResolveModelTiers(spec ModelSpec, allowGoFallback bool) ModelTiers {
	var freeModels []string
	if spec.Model != "" {
		freeModels = append(freeModels, spec.Model)
	}
	for _, m := range spec.FreeFallbacks {
		if m != "" && !slices.Contains(freeModels, m) {
			freeModels = append(freeModels, m)
		}
	}
	var paidModels []string
	if allowGoFallback {
		for _, m := range spec.PaidFallbacks {
			if m != "" && !slices.Contains(freeModels, m) && !slices.Contains(paidModels, m) {
				paidModels = append(paidModels, m)
			}
		}
	}
	return ModelTiers{FreeModels: freeModels, PaidModels: paidModels}
}

// ResolveModelChain returns the concatenated free + optional paid model list.
func ResolveModelChain(spec ModelSpec, allowGoFallback bool) []string {
	t := ResolveModelTiers(spec, allowGoFallback)
	out := make([]string, 0, len(t.FreeModels)+len(t.PaidModels))
	out = append(out, t.FreeModels...)
	out = append(out, t.PaidModels...)
	return out
}

// BuildStallProbeChain returns every free stall-investigator model in order,
// always ending with the local basalt Qwen4 fallback (no free-tier quota needed).
func BuildStallProbeChain(spec ModelSpec) []string {
	t := ResolveModelTiers(spec, false)
	chain := slices.Clone(t.FreeModels)
	if !slices.Contains(chain, stallProbeFallbackModel) {
		chain = append(chain, stallProbeFallbackModel)
	}
	return chain
}

// rollingTailBuffer retains up to maxBytes of trailing output without unbounded memory.
type rollingTailBuffer struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	maxBytes int
}

func newRollingTailBuffer(maxBytes int) *rollingTailBuffer {
	return &rollingTailBuffer{maxBytes: maxBytes}
}

func (r *rollingTailBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(p) >= r.maxBytes {
		r.buf.Reset()
		r.buf.Write(p[len(p)-r.maxBytes:])
		return len(p), nil
	}
	if r.buf.Len()+len(p) > r.maxBytes {
		drop := r.buf.Len() + len(p) - r.maxBytes
		r.buf.Next(drop)
	}
	r.buf.Write(p)
	return len(p), nil
}

func (r *rollingTailBuffer) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}

// AttemptOptions configures a single LLM worker invocation.
type AttemptOptions struct {
	Config                   Config
	Model                    string
	Prompt                   string
	StepDir                  string
	WritableRepos            []string
	ReadOnlyRepos            []string
	WorkspaceAccess          string
	RubricExtensionsFile     string
	RubricWritable           bool
	LogPath                  string
	Title                    string
	HardTimeout              time.Duration
	OnHeartbeat              func(Heartbeat)
	EnableStallInvestigation bool
}

// AttemptResult captures the result of one worker attempt.
type AttemptResult struct {
	OK             bool
	ExitCode       int
	TimedOut       bool
	TimeoutReason  string
	RateLimited    bool
	RateLimitMatch string
	Duration       time.Duration
	Model          string
	LogPath        string
	OutputTail     string
}

// AttemptRunnerFunc is a test seam for RunValidatedStage.
type AttemptRunnerFunc func(ctx context.Context, opts AttemptOptions) (AttemptResult, error)

// RunSingleAttempt runs one sandboxed (or explicit host-mode) LLM worker attempt
// with rolling 512 KiB log capture, heartbeat updates, and two-stage stall probing.
func RunSingleAttempt(ctx context.Context, opts AttemptOptions) (AttemptResult, error) {
	if ctx.Err() != nil {
		return AttemptResult{
			OK:            false,
			ExitCode:      143,
			TimedOut:      true,
			TimeoutReason: "aborted_by_parent",
			Model:         opts.Model,
			LogPath:       opts.LogPath,
		}, nil
	}

	if err := os.MkdirAll(filepath.Dir(opts.LogPath), 0o750); err != nil {
		return AttemptResult{}, err
	}
	if err := os.MkdirAll(opts.StepDir, 0o750); err != nil {
		return AttemptResult{}, err
	}

	cfg := opts.Config
	sandboxMode := cfg.SandboxMode
	if sandboxMode == "" {
		sandboxMode = SandboxModeDocker
	}
	mode, err := ValidateSandboxMode(sandboxMode)
	if err != nil {
		return AttemptResult{}, err
	}
	wsAccess := opts.WorkspaceAccess
	if wsAccess == "" {
		wsAccess = WorkspaceAccessRO
	}

	baseInv := BuildOpenCodeInvocation(cfg, opts.Model, opts.Prompt, opts.Title)
	cmdBin := baseInv.Cmd
	cmdArgs := baseInv.Args
	containerName := ""
	sandboxTag := "host"
	var ephemeralSb *SandboxHome
	spawnEnv := os.Environ()
	if len(cfg.Env) > 0 {
		spawnEnv = slices.Clone(cfg.Env)
	}

	includeAuth := !strings.HasPrefix(opts.Model, "basalt-")
	if mode == SandboxModeDocker {
		dockerOk := IsDockerAvailable(cfg.DockerBin)
		img := ""
		if dockerOk {
			img = SelectDockerImage(cfg.DockerImage, cfg.DockerBin, nil)
		}
		if !dockerOk || img == "" {
			imgLabel := img
			if imgLabel == "" {
				imgLabel = "none"
			}
			return AttemptResult{}, fmt.Errorf(
				"fail-closed sandbox error: sandboxMode=docker requires Docker and a cached image (dockerOk=%v, image=%s); pass --sandbox host --allow-unsafe-host explicitly to override",
				dockerOk, imgLabel,
			)
		}
		installSignalCleanup()
		containerName = SanitizeContainerName("wp-verify", opts.Title)
		netMode, err := ResolveNetworkModeForModel(cfg, opts.Model)
		if err != nil {
			return AttemptResult{}, err
		}
		rubricFile := opts.RubricExtensionsFile
		if rubricFile == "" {
			rubricFile = cfg.RubricExtensionsFile
		}
		wrapped, err := BuildSandboxInvocation(SandboxInvocationOptions{
			Image:                img,
			ContainerName:        containerName,
			InnerCmd:             baseInv.Cmd,
			InnerArgs:            baseInv.Args,
			StepDir:              opts.StepDir,
			StateDir:             cfg.StateDir,
			WorkspaceAccess:      wsAccess,
			WritableRepos:        opts.WritableRepos,
			ReadOnlyRepos:        opts.ReadOnlyRepos,
			RubricExtensionsFile: rubricFile,
			RubricWritable:       opts.RubricWritable,
			MemoryLimit:          cfg.DockerMemory,
			CPULimit:             cfg.DockerCPUs,
			HostHome:             cfg.HostHome,
			DockerBin:            cfg.DockerBin,
			NetworkMode:          netMode,
			IncludeOpencodeAuth:  &includeAuth,
		})
		if err != nil {
			return AttemptResult{}, err
		}
		cmdBin = wrapped.Cmd
		cmdArgs = wrapped.Args
		ephemeralSb = wrapped.SandboxHome
		sandboxTag = fmt.Sprintf("docker:%s:%s(rw=%d,ro=%d)", img, wsAccess, len(wrapped.WritableRepos), len(wrapped.ReadOnlyRepos))
	} else {
		if wsAccess != WorkspaceAccessRW && !cfg.AllowUnsafeHost {
			return AttemptResult{}, fmt.Errorf(
				"fail-closed sandbox error: sandboxMode=host cannot enforce workspaceAccess=%s; use --sandbox docker or explicitly pass --allow-unsafe-host",
				wsAccess,
			)
		}
		ephemeralSb, err = PrepareSandboxHome(filepath.Join(cfg.StateDir, ".sandbox-homes"), cfg.HostHome, SandboxHomeOptions{
			IncludeOpencodeAuth: includeAuth,
			ForHostMode:         true,
		})
		if err != nil {
			return AttemptResult{}, err
		}
		spawnEnv = mergeEnvOverrides(spawnEnv, BuildSanitizedWaypointEnv(ephemeralSb))
	}
	defer CleanupSandboxHome(ephemeralSb)

	logFile, err := os.OpenFile(opts.LogPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) // #nosec G304 -- step log path in stateDir
	if err != nil {
		return AttemptResult{}, err
	}
	var logMu sync.Mutex
	writeLog := func(s string) {
		logMu.Lock()
		defer logMu.Unlock()
		_, _ = logFile.WriteString(s)
	}

	startedAt := time.Now()
	writeLog(fmt.Sprintf("\n=== VERIFY WORKER START title=%s model=%s sandbox=%s stepDir=%s at %s ===\n",
		opts.Title, opts.Model, sandboxTag, opts.StepDir, startedAt.UTC().Format(time.RFC3339)))

	if containerName != "" {
		activeContainersMu.Lock()
		activeContainers[containerName] = cfg.DockerBin
		activeContainersMu.Unlock()
	}

	cmd := exec.Command(cmdBin, cmdArgs...) // #nosec G204 -- validated docker or opencode binary with structured argv
	cmd.Dir = opts.StepDir
	cmd.Env = spawnEnv
	setProcessGroup(cmd)

	tailBuf := newRollingTailBuffer(512 * 1024)
	stderrBuf := newRollingTailBuffer(64 * 1024)

	var stateMu sync.Mutex
	lastOutputAt := startedAt
	totalBytes := int64(0)
	timedOut := false
	timeoutReason := ""
	workerExited := false
	var activeProbeCancel context.CancelFunc

	stdoutWriter := &streamSink{
		onChunk: func(b []byte) {
			stateMu.Lock()
			lastOutputAt = time.Now()
			totalBytes += int64(len(b))
			stateMu.Unlock()
			logMu.Lock()
			_, _ = logFile.Write(b)
			logMu.Unlock()
			_, _ = tailBuf.Write(b)
		},
	}
	stderrWriter := &streamSink{
		onChunk: func(b []byte) {
			stateMu.Lock()
			lastOutputAt = time.Now()
			totalBytes += int64(len(b))
			stateMu.Unlock()
			logMu.Lock()
			_, _ = logFile.Write(b)
			logMu.Unlock()
			_, _ = tailBuf.Write(b)
			_, _ = stderrBuf.Write(b)
		},
	}
	cmd.Stdout = stdoutWriter
	cmd.Stderr = stderrWriter

	if err := cmd.Start(); err != nil {
		writeLog(fmt.Sprintf("\n=== WORKER SPAWN ERROR: %v ===\n", err))
		_ = logFile.Close()
		if containerName != "" {
			activeContainersMu.Lock()
			delete(activeContainers, containerName)
			activeContainersMu.Unlock()
		}
		return AttemptResult{
			OK:       false,
			ExitCode: 127,
			Duration: time.Since(startedAt),
			Model:    opts.Model,
			LogPath:  opts.LogPath,
		}, nil
	}

	pid := cmd.Process.Pid
	terminate := func(reason string) {
		stateMu.Lock()
		if workerExited {
			stateMu.Unlock()
			return
		}
		timedOut = true
		timeoutReason = reason
		stateMu.Unlock()

		writeLog(fmt.Sprintf("\n=== WORKER KILLED (%s) ===\n", reason))
		if containerName != "" {
			StopDockerContainerSafe(containerName, cfg.DockerBin)
			activeContainersMu.Lock()
			delete(activeContainers, containerName)
			activeContainersMu.Unlock()
		}
		killProcessGroupSafe(pid)
	}

	emitBeat := func() {
		if opts.OnHeartbeat == nil {
			return
		}
		stateMu.Lock()
		lo := lastOutputAt
		stateMu.Unlock()
		opts.OnHeartbeat(Heartbeat{
			PID:           pid,
			ContainerName: containerName,
			Model:         opts.Model,
			Title:         opts.Title,
			LogPath:       opts.LogPath,
			StartedAt:     startedAt.UTC().Format(time.RFC3339),
			LastOutputAt:  lo.UTC().Format(time.RFC3339),
		})
	}
	emitBeat()

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	hardTimeout := opts.HardTimeout
	if hardTimeout <= 0 {
		hardTimeout = cfg.Timeouts.HardTimeout
	}
	if hardTimeout <= 0 {
		hardTimeout = DefaultHardTimeout
	}

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	lastProbeAt := startedAt
	lastProbeBytes := int64(0)
	probeInFlight := false
	var waitErr error

loop:
	for {
		select {
		case waitErr = <-waitCh:
			break loop
		case <-ctx.Done():
			terminate("aborted_by_parent")
			waitErr = <-waitCh
			break loop
		case <-ticker.C:
			now := time.Now()
			elapsed := now.Sub(startedAt)
			stateMu.Lock()
			idle := now.Sub(lastOutputAt)
			curBytes := totalBytes
			inFlight := probeInFlight
			stateMu.Unlock()
			emitBeat()

			if elapsed > hardTimeout {
				terminate(fmt.Sprintf("hard_timeout_%ds", int(math.Round(hardTimeout.Seconds()))))
				continue
			}

			if opts.EnableStallInvestigation &&
				!inFlight &&
				now.Sub(lastProbeAt) >= cfg.Timeouts.StallProbeInterval &&
				(idle >= cfg.Timeouts.StallProbeIdle || elapsed >= cfg.Timeouts.LongRunProbe) {
				stateMu.Lock()
				probeInFlight = true
				stateMu.Unlock()
				lastProbeAt = now
				logGrew := curBytes > lastProbeBytes
				lastProbeBytes = curBytes

				health := InspectWorkerHealth(pid, containerName, cfg.DockerBin)
				stage1 := EvaluateDeterministicStallProbe(
					idle, elapsed, logGrew, health.CPUPercent,
					cfg.Timeouts.StallProbeIdle, cfg.Timeouts.ForceLLMStallAfter,
				)
				writeLog(fmt.Sprintf("\n=== STALL PROBE stage1=%s reason=%s elapsed=%dm idle=%dm cpu=%.1f%% ===\n",
					stage1.Decision, stage1.Reason, int(math.Round(elapsed.Minutes())), int(math.Round(idle.Minutes())), health.CPUPercent))
				if stage1.Decision != "investigate_llm" {
					stateMu.Lock()
					probeInFlight = false
					stateMu.Unlock()
					continue
				}

				invChain := BuildStallProbeChain(cfg.Models["stallInvestigator"])
				if len(invChain) == 0 {
					stateMu.Lock()
					probeInFlight = false
					stateMu.Unlock()
					continue
				}
				stallPrompt := BuildStallInvestigationPrompt(StallPromptInput{
					Title:          opts.Title,
					ModelLabel:     opts.Model,
					ElapsedMinutes: int(math.Round(elapsed.Minutes())),
					IdleMinutes:    int(math.Round(idle.Minutes())),
					CPUPercent:     health.CPUPercent,
					Procs:          health.Procs,
					LogTail:        ReadLogTail(opts.LogPath, 6000),
				})
				probeCtx, probeCancel := context.WithCancel(ctx)
				stateMu.Lock()
				activeProbeCancel = probeCancel
				stateMu.Unlock()

				go func() {
					defer func() {
						probeCancel()
						stateMu.Lock()
						probeInFlight = false
						activeProbeCancel = nil
						stateMu.Unlock()
					}()
					for idx, invModel := range invChain {
						stateMu.Lock()
						exited := workerExited
						stateMu.Unlock()
						if exited || probeCtx.Err() != nil {
							return
						}
						probeLog := strings.TrimSuffix(opts.LogPath, ".log") + ".stall-probe.log"
						probeRes, err := RunSingleAttempt(probeCtx, AttemptOptions{
							Config:                   cfg,
							Model:                    invModel,
							Prompt:                   stallPrompt,
							StepDir:                  filepath.Join(opts.StepDir, "stall-probe"),
							WorkspaceAccess:          WorkspaceAccessNone,
							LogPath:                  probeLog,
							Title:                    "probe-" + opts.Title,
							HardTimeout:              2 * time.Minute,
							EnableStallInvestigation: false,
						})
						stateMu.Lock()
						exited = workerExited
						stateMu.Unlock()
						if exited {
							return
						}
						if err != nil {
							if idx < len(invChain)-1 {
								continue
							}
							return
						}
						if probeRes.RateLimited && idx < len(invChain)-1 {
							continue
						}
						parsed, _, _ := ReadOrExtractJSONObject("", probeRes.OutputTail)
						verdict := NormalizeStallVerdict(parsed)
						writeLog(fmt.Sprintf("\n=== STALL PROBE stage2=%s diagnosis=%q ===\n", verdict.Action, verdict.Diagnosis))
						if verdict.Action == "kill_and_retry" {
							diag := verdict.Diagnosis
							if len(diag) > 120 {
								diag = diag[:120]
							}
							terminate("stall_diagnosed:" + diag)
						}
						return
					}
				}()
			}
		}
	}

	// Cancel any in-flight stall probe BEFORE closing the log file.
	stateMu.Lock()
	workerExited = true
	cancelFn := activeProbeCancel
	wasTimedOut := timedOut
	reasonCopy := timeoutReason
	stateMu.Unlock()
	if cancelFn != nil {
		cancelFn()
	}

	exitCode := 0
	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			exitCode = ee.ExitCode()
			if exitCode < 0 {
				exitCode = 143
			}
		} else {
			exitCode = 1
		}
	}
	writeLog(fmt.Sprintf("\n=== WORKER EXIT code=%d duration=%ds ===\n", exitCode, int(math.Round(time.Since(startedAt).Seconds()))))
	_ = logFile.Close()

	if containerName != "" {
		StopDockerContainerSafe(containerName, cfg.DockerBin)
		activeContainersMu.Lock()
		delete(activeContainers, containerName)
		activeContainersMu.Unlock()
	}
	killProcessGroupSafe(pid)

	outputTail := tailBuf.String()
	stderrTail := stderrBuf.String()
	limited, match := DetectRateOrQuotaLimit(stderrTail)
	if !limited {
		limited, match = DetectRateOrQuotaLimit(outputTail)
	}

	return AttemptResult{
		OK:             !wasTimedOut && exitCode == 0,
		ExitCode:       exitCode,
		TimedOut:       wasTimedOut,
		TimeoutReason:  reasonCopy,
		RateLimited:    limited,
		RateLimitMatch: match,
		Duration:       time.Since(startedAt),
		Model:          opts.Model,
		LogPath:        opts.LogPath,
		OutputTail:     outputTail,
	}, nil
}

type streamSink struct {
	onChunk func([]byte)
}

func (s *streamSink) Write(p []byte) (int, error) {
	if len(p) > 0 && s.onChunk != nil {
		cp := make([]byte, len(p))
		copy(cp, p)
		s.onChunk(cp)
	}
	return len(p), nil
}

func mergeEnvOverrides(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, drop := overrides[k]; drop {
				continue
			}
		}
		out = append(out, entry)
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		out = append(out, k+"="+overrides[k])
	}
	return out
}

// StageRunOptions configures RunValidatedStage.
type StageRunOptions struct {
	Config               Config
	ModelSpec            ModelSpec
	Prompt               string
	OutputFile           string
	Validate             func(obj map[string]any) (map[string]any, error)
	ValidateGrounding    func(val map[string]any) error
	StepDir              string
	WritableRepos        []string
	ReadOnlyRepos        []string
	WorkspaceAccess      string
	RubricExtensionsFile string
	RubricWritable       bool
	LogPath              string
	Title                string
	OnHeartbeat          func(Heartbeat)
	AttemptRunner        AttemptRunnerFunc
}

// StageResult is the persisted outcome of a command or LLM stage.
type StageResult struct {
	OK          bool           `json:"ok"`
	Value       map[string]any `json:"value,omitempty"`
	Error       string         `json:"error,omitempty"`
	RateLimited bool           `json:"rateLimited,omitempty"`
	Transient   bool           `json:"transient,omitempty"`
	Model       string         `json:"model,omitempty"`
	DurationMs  int64          `json:"durationMs,omitempty"`
	Source      string         `json:"source,omitempty"`
	Recovered   bool           `json:"recovered,omitempty"`
	LogPath     string         `json:"logPath,omitempty"`
	ExitCode    int            `json:"exitCode,omitempty"`
}

func minPositiveDuration(ds ...time.Duration) time.Duration {
	var best time.Duration
	for _, d := range ds {
		if d > 0 && (best == 0 || d < best) {
			best = d
		}
	}
	return best
}

// RunValidatedStage runs a fail-closed validated LLM stage with:
//   - stale output clearing before every attempt,
//   - strict exitCode == 0 check before accepting JSON output,
//   - output extraction BEFORE rate-limit classification so valid JSON about rate limits is never discarded,
//   - paid opencode-go/* fallback ONLY when ALL free models fail due to confirmed quota/rate-limit exhaustion,
//   - full sandbox option parity on recovery turns.
func RunValidatedStage(ctx context.Context, opts StageRunOptions) StageResult {
	runner := opts.AttemptRunner
	if runner == nil {
		runner = RunSingleAttempt
	}
	wsAccess := opts.WorkspaceAccess
	if wsAccess == "" {
		wsAccess = WorkspaceAccessRO
	}

	tiers := ResolveModelTiers(opts.ModelSpec, opts.Config.AllowGoFallback)
	if len(tiers.FreeModels) == 0 {
		return StageResult{OK: false, Error: "no models configured in model chain"}
	}

	checkExtracted := func(att AttemptResult) (map[string]any, string, bool, error) {
		if !att.OK {
			if att.TimedOut {
				return nil, "", true, fmt.Errorf("worker timed out (%s)", att.TimeoutReason)
			}
			return nil, "", true, fmt.Errorf("worker exited with code %d", att.ExitCode)
		}
		extracted, src, err := ReadOrExtractJSONObject(opts.OutputFile, att.OutputTail)
		if err != nil {
			return nil, "", false, err
		}
		checked, err := opts.Validate(extracted)
		if err != nil {
			return nil, "", false, err
		}
		if opts.ValidateGrounding != nil {
			if err := opts.ValidateGrounding(checked); err != nil {
				return nil, "", false, err
			}
		}
		return checked, src, false, nil
	}

	runTier := func(models []string) StageResult {
		rateLimitedCount := 0
		lastError := ""
		lastModel := models[0]
		var lastDuration time.Duration
		lastTransient := false

		for _, model := range models {
			ClearStaleOutput(opts.OutputFile)
			stepTimeout := minPositiveDuration(opts.Config.Timeouts.StepTimeout, opts.Config.Timeouts.HardTimeout)
			if stepTimeout == 0 {
				stepTimeout = DefaultStepTimeout
			}
			att, err := runner(ctx, AttemptOptions{
				Config:                   opts.Config,
				Model:                    model,
				Prompt:                   opts.Prompt,
				StepDir:                  opts.StepDir,
				WritableRepos:            opts.WritableRepos,
				ReadOnlyRepos:            opts.ReadOnlyRepos,
				WorkspaceAccess:          wsAccess,
				RubricExtensionsFile:     opts.RubricExtensionsFile,
				RubricWritable:           opts.RubricWritable,
				LogPath:                  opts.LogPath,
				Title:                    opts.Title,
				HardTimeout:              stepTimeout,
				OnHeartbeat:              opts.OnHeartbeat,
				EnableStallInvestigation: true,
			})
			if err != nil {
				return StageResult{
					OK:        false,
					Error:     err.Error(),
					Transient: false,
					Model:     model,
					LogPath:   opts.LogPath,
				}
			}
			lastModel = att.Model
			if lastModel == "" {
				lastModel = model
			}
			lastDuration = att.Duration

			if val, src, _, verr := checkExtracted(att); verr == nil {
				return StageResult{
					OK:         true,
					Value:      val,
					Model:      model,
					DurationMs: att.Duration.Milliseconds(),
					Source:     src,
					LogPath:    opts.LogPath,
				}
			} else {
				// Only treat as rate-limited AFTER failing to produce valid final JSON!
				if att.RateLimited {
					rateLimitedCount++
					lastError = fmt.Sprintf("rate/quota limit on %s: %s", model, att.RateLimitMatch)
					lastTransient = true
					continue
				}
				lastError = verr.Error()
				_, _, lastTransient, _ = checkExtracted(att)
			}

			// One constrained JSON-only recovery turn when worker exited cleanly with bad/missing JSON.
			if att.OK && !att.TimedOut {
				ClearStaleOutput(opts.OutputFile)
				recoveryPrompt := strings.Join([]string{
					opts.Prompt,
					"",
					"---",
					BuildJSONRecoveryPrompt(opts.OutputFile, lastError, wsAccess != WorkspaceAccessRW),
				}, "\n")
				recTimeout := minPositiveDuration(opts.Config.Timeouts.StepTimeout, opts.Config.Timeouts.HardTimeout, 5*time.Minute)
				recAtt, err := runner(ctx, AttemptOptions{
					Config:                   opts.Config,
					Model:                    model,
					Prompt:                   recoveryPrompt,
					StepDir:                  opts.StepDir,
					WritableRepos:            opts.WritableRepos,
					ReadOnlyRepos:            opts.ReadOnlyRepos,
					WorkspaceAccess:          wsAccess,
					RubricExtensionsFile:     opts.RubricExtensionsFile,
					RubricWritable:           opts.RubricWritable,
					LogPath:                  opts.LogPath,
					Title:                    opts.Title + "-recover",
					HardTimeout:              recTimeout,
					OnHeartbeat:              opts.OnHeartbeat,
					EnableStallInvestigation: false,
				})
				if err != nil {
					return StageResult{
						OK:        false,
						Error:     err.Error(),
						Transient: false,
						Model:     model,
						LogPath:   opts.LogPath,
					}
				}
				lastDuration = recAtt.Duration
				val, src, tr, verr := checkExtracted(recAtt)
				if verr == nil {
					return StageResult{
						OK:         true,
						Value:      val,
						Model:      model,
						DurationMs: (att.Duration + recAtt.Duration).Milliseconds(),
						Source:     src,
						Recovered:  true,
						LogPath:    opts.LogPath,
					}
				}
				if recAtt.RateLimited {
					rateLimitedCount++
					lastError = fmt.Sprintf("rate/quota limit on %s recovery: %s", model, recAtt.RateLimitMatch)
					lastTransient = true
					continue
				}
				lastError = verr.Error()
				lastTransient = tr
			}
		}

		if lastError == "" {
			lastError = "worker failed without valid JSON output"
		}
		return StageResult{
			OK:          false,
			Error:       lastError,
			RateLimited: rateLimitedCount > 0 && rateLimitedCount == len(models),
			Transient:   lastTransient,
			Model:       lastModel,
			DurationMs:  lastDuration.Milliseconds(),
			LogPath:     opts.LogPath,
		}
	}

	freeRes := runTier(tiers.FreeModels)
	if freeRes.OK {
		return freeRes
	}
	if freeRes.RateLimited && len(tiers.PaidModels) > 0 {
		return runTier(tiers.PaidModels)
	}
	return freeRes
}
