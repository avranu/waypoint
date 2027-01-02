package verifyloop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type Stage0Result struct {
	Raw  json.RawMessage
	Info Stage0Info
}

type StageSpec struct {
	ID              string
	Kind            StageKind // StageKindLLM (default) | StageKindCommand
	ModelRole       string
	WorkspaceAccess WorkspaceAccess
	RubricWritable  bool
	EnvelopeRules   EnvelopeRules
	ShouldRun       func(rec *ItemRecord, cfg *Config) bool

	// Populated by the orchestrator immediately before calling BuildPrompt:
	OutputFile   string
	EvidenceFile string
	StepDir      string
	RubricText   string
}

type DeterministicCheckResult struct {
	Passed      bool
	DiffHash    string
	Summary     string
	Error       string
	StageResult StageResult
}

type StageDecision struct {
	NextStatus            string
	FinalVerdict          string
	FinalReason           string
	Done                  bool
	ContinueNextRound     bool
	DiffHash              string
	IncrementStageRetry   bool
	ResetStageIDs         []string
	PauseModelRoleOnLimit bool
	AdapterMeta           json.RawMessage
}

type OuterPassResult struct {
	Incremented   bool
	UpdatedRubric bool
	ContinueLoop  bool
	RequeuedIDs   []string
}

// Adapter is the strongly-typed domain adapter interface driven by RunVerifyLoop.
type Adapter interface {
	Name() string
	DiscoverItems(ctx context.Context) ([]DiscoveredItem, error)
	CollectStage0(ctx context.Context, item DiscoveredItem) (Stage0Result, error)
	Stages(item *ItemRecord) []StageSpec
	CheckDeterministic(ctx context.Context, item *ItemRecord, round int) (DeterministicCheckResult, error)
	BuildPrompt(stage StageSpec, item *ItemRecord, state *LoopState) (string, error)
	ValidateStage(stage StageSpec, item *ItemRecord, env *StageEnvelope) (StageDecision, error)
	WriteReports(stateDir string, state *LoopState) error
}

// OuterPassAdapter is optionally implemented by adapters supporting nested outer passes.
type OuterPassAdapter interface {
	OuterPass(ctx context.Context, state *LoopState, cfg *Config, outerIter int) (OuterPassResult, error)
}

// StatusMetadataAdapter optionally declares custom status buckets.
type StatusMetadataAdapter interface {
	KnownStatuses() []string
	InProgressStatuses() []string
	TerminalAppliedStatus() string
	EscalatedStatus() string
}

type StageRunnerFunc func(ctx context.Context, opts StageRunOptions) StageResult
type ReadOnlyVerifyFunc func(ctx context.Context, repoDir string) error

type RunOptions struct {
	Config           Config
	Adapter          Adapter
	Stage0Only       bool
	OnlyStageIDs     []string
	StageRunner      StageRunnerFunc
	ReadOnlyVerifyFn ReadOnlyVerifyFunc
	Log              func(format string, args ...any)
}

type RunResult struct {
	State   *LoopState
	Summary Summary
}

// BuildStopAndRethinkNotice creates the prompt injection emitted when an item
// hits repeated identical failures across consecutive rounds.
func BuildStopAndRethinkNotice(rec *ItemRecord) string {
	return strings.Join([]string{
		"=== STOP & RETHINK (REPEAT FAILURE DETECTED) ===",
		fmt.Sprintf("Item %s has repeated the same failure signature (%s) %d consecutive times (round %d).",
			rec.ID, rec.LastDiffHash, rec.RepeatCount, rec.Rounds),
		"Do NOT repeat the previous patch or hypothesis.",
		"Step back, re-read the underlying code and failing evidence from first principles, and propose a fundamentally different root-cause fix (or report the real blocker fail-closed).",
		"=== END STOP & RETHINK ===",
	}, "\n")
}

// VerifyRepoClean verifies zero working-tree diff in repoDir (used by --read-only).
func VerifyRepoClean(ctx context.Context, repoDir string) error {
	if repoDir == "" {
		return nil
	}
	qctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	// #nosec G204 -- intentional git status check on validated repository directory
	out, err := exec.CommandContext(qctx, "git", "-C", repoDir, "status", "--porcelain").Output()
	if err != nil {
		return fmt.Errorf("read-only 0-diff verify failed for %s: %w", repoDir, err)
	}
	if trimmed := strings.TrimSpace(string(out)); trimmed != "" {
		return fmt.Errorf("read-only invariant violated: repository %s has uncommitted changes:\n%s", repoDir, trimmed)
	}
	return nil
}

type loopExec struct {
	cfg                Config
	adapter            Adapter
	stage0Only         bool
	stageFilter        map[string]bool
	stageRunner        StageRunnerFunc
	roVerify           ReadOnlyVerifyFunc
	logf               func(string, ...any)
	state              *LoopState
	discoveredByID     map[string]DiscoveredItem
	pausedModelRoles   map[string]bool
	knownStatuses      []string
	inProgressStatuses []string
	terminalApplied    string
	escalatedStatus    string
}

// RunVerifyLoop executes the multi-stage, multi-round, nested-outer-pass loop:
//   - validates Config (including MaxRounds <= 150)
//   - acquires exclusive flock BEFORE any --fresh reset
//   - checks ctx.Err() at outer-pass, item, round, and stage boundaries (7680.3)
//   - uses `continue` (not `break`) when a stage's ModelRole is paused (c13360)
//   - injects STOP & RETHINK on repeat failures and enforces --read-only 0-diff
func RunVerifyLoop(ctx context.Context, opts RunOptions) (*RunResult, error) {
	if opts.Adapter == nil {
		return nil, fmt.Errorf("run verify loop: nil adapter")
	}
	cfg := opts.Config
	defaultStr(&cfg.Adapter, opts.Adapter.Name())
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	// Acquire lock BEFORE any --fresh reset!
	lock, err := AcquireStateLock(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	logf := opts.Log
	if logf == nil {
		logf = func(string, ...any) {}
	}
	defer func() {
		if relErr := lock.Release(); relErr != nil {
			logf("[verify-loop] lock release error: %v", relErr)
		}
	}()

	if cfg.Fresh {
		if err := ResetStateForFreshRun(cfg.StateDir); err != nil {
			return nil, err
		}
	}

	state, err := LoadState(cfg.StateDir, opts.Adapter.Name())
	if err != nil {
		return nil, err
	}

	ex := &loopExec{
		cfg:                cfg,
		adapter:            opts.Adapter,
		stage0Only:         opts.Stage0Only,
		stageFilter:        make(map[string]bool, len(opts.OnlyStageIDs)),
		stageRunner:        opts.StageRunner,
		roVerify:           opts.ReadOnlyVerifyFn,
		logf:               logf,
		state:              state,
		discoveredByID:     map[string]DiscoveredItem{},
		pausedModelRoles:   map[string]bool{},
		inProgressStatuses: []string{StatusPending, StatusDeferred},
		escalatedStatus:    "escalated",
	}
	if ex.stageRunner == nil {
		ex.stageRunner = RunValidatedStage
	}
	if ex.roVerify == nil {
		ex.roVerify = VerifyRepoClean
	}
	for _, id := range opts.OnlyStageIDs {
		if id != "" {
			ex.stageFilter[id] = true
		}
	}
	if meta, ok := opts.Adapter.(StatusMetadataAdapter); ok {
		ex.knownStatuses = meta.KnownStatuses()
		if ip := meta.InProgressStatuses(); len(ip) > 0 {
			ex.inProgressStatuses = ip
		}
		ex.terminalApplied = meta.TerminalAppliedStatus()
		if esc := meta.EscalatedStatus(); esc != "" {
			ex.escalatedStatus = esc
		}
	}

	now := time.Now().UTC()
	state.Status = LoopStatusRunning
	if state.StartedAt == nil {
		state.StartedAt = &now
	}
	if err := ctx.Err(); err != nil {
		return ex.finishError(ctx, err)
	}

	discovered, err := opts.Adapter.DiscoverItems(ctx)
	if err != nil {
		return ex.finishError(ctx, fmt.Errorf("discover items: %w", err))
	}
	for _, item := range discovered {
		if id := firstNonEmpty(item.ID, item.Key); id != "" {
			ex.discoveredByID[id] = item
		}
	}
	UpsertItems(state, discovered, UpsertOptions{ExternalCloseStatus: StatusClosedExternal, TerminalAppliedStatus: ex.terminalApplied})
	if err := SaveStateAtomic(cfg.StateDir, state); err != nil {
		return ex.finishError(ctx, err)
	}

	totalProcessed := 0
	for outerIter := 1; outerIter <= cfg.MaxOuterPasses; outerIter++ {
		if err := ctx.Err(); err != nil { // 7680.3: outer-pass boundary
			return ex.finishError(ctx, err)
		}
		ex.pausedModelRoles = map[string]bool{}
		hitLimit := false

		for _, id := range state.Order {
			if err := ctx.Err(); err != nil { // 7680.3: item boundary
				return ex.finishError(ctx, err)
			}
			if cfg.Limit > 0 && totalProcessed >= cfg.Limit {
				hitLimit = true
				break
			}
			worked, itemErr := ex.processItem(ctx, state.Items[id])
			if itemErr != nil {
				return ex.finishError(ctx, itemErr)
			}
			if worked {
				totalProcessed++
			}
		}

		continueOuter, outerErr := ex.runOuterPass(ctx, outerIter, hitLimit)
		if outerErr != nil {
			return ex.finishError(ctx, outerErr)
		}
		if !continueOuter {
			break
		}
	}

	return ex.finishSuccess(ctx)
}

func (ex *loopExec) finishError(ctx context.Context, runErr error) (*RunResult, error) {
	if ctx.Err() != nil {
		ex.state.Status = LoopStatusCanceled
	} else {
		ex.state.Status = LoopStatusError
	}
	ex.state.Heartbeat = nil
	if err := SaveStateAtomic(ex.cfg.StateDir, ex.state); err != nil {
		ex.logf("[verify-loop] save state on error: %v", err)
	}
	if err := SaveHeartbeatAtomic(ex.cfg.StateDir, nil); err != nil {
		ex.logf("[verify-loop] clear heartbeat on error: %v", err)
	}
	return nil, runErr
}

func (ex *loopExec) finishSuccess(ctx context.Context) (*RunResult, error) {
	ex.state.Heartbeat = nil
	if err := SaveHeartbeatAtomic(ex.cfg.StateDir, nil); err != nil {
		return ex.finishError(ctx, err)
	}
	summary := SummarizeState(ex.state, ex.knownStatuses, ex.inProgressStatuses)
	if summary.Done == summary.Total {
		doneAt := time.Now().UTC()
		ex.state.Status = LoopStatusCompleted
		ex.state.CompletedAt = &doneAt
	} else if len(ex.pausedModelRoles) > 0 {
		ex.state.Status = LoopStatusPausedRateLimit
	} else {
		ex.state.Status = LoopStatusIdle
	}
	if err := SaveStateAtomic(ex.cfg.StateDir, ex.state); err != nil {
		return ex.finishError(ctx, err)
	}
	if err := ex.adapter.WriteReports(ex.cfg.StateDir, ex.state); err != nil {
		return ex.finishError(ctx, fmt.Errorf("write reports: %w", err))
	}
	finalSummary := SummarizeState(ex.state, ex.knownStatuses, ex.inProgressStatuses)
	data, err := json.MarshalIndent(finalSummary, "", "  ")
	if err != nil {
		return ex.finishError(ctx, err)
	}
	if err := writeFileAtomic(filepath.Join(ex.cfg.StateDir, "verify-summary.json"), append(data, '\n'), 0o600); err != nil {
		return ex.finishError(ctx, err)
	}
	return &RunResult{State: ex.state, Summary: finalSummary}, nil
}

func (ex *loopExec) processItem(ctx context.Context, rec *ItemRecord) (bool, error) {
	if rec == nil {
		return false, nil
	}
	if rec.Stages == nil {
		rec.Stages = map[string]StageResult{}
	}
	if rec.StageRetries == nil {
		rec.StageRetries = map[string]int{}
	}
	if rec.Status == StatusClosedExternal {
		return false, nil
	}
	stage0Eligible := rec.Status == StatusPending || rec.Status == StatusDeferred
	if !stage0Eligible && len(ex.stageFilter) == 0 && !slices.Contains(ex.inProgressStatuses, rec.Status) {
		return false, nil
	}
	needsStage0 := len(rec.Stage0Raw) == 0 && rec.Stage0Info == nil && len(ex.stageFilter) == 0 && stage0Eligible
	if !needsStage0 && (ex.stage0Only || !ex.hasEligibleStage(rec)) {
		return false, nil
	}

	stepDir := ItemStepDir(ex.cfg.StateDir, rec.ID)
	if err := os.MkdirAll(stepDir, 0o750); err != nil {
		return false, fmt.Errorf("create item dir %s: %w", stepDir, err)
	}
	evidenceFile := filepath.Join(stepDir, "evidence.json")
	stage0Worked := false
	if needsStage0 {
		doneItem, err := ex.runStage0(ctx, rec, evidenceFile)
		if err != nil {
			return false, err
		}
		stage0Worked = true
		if doneItem || ex.stage0Only {
			return true, nil
		}
	}

	ranStages, err := ex.runItemRounds(ctx, rec, stepDir, evidenceFile)
	if err != nil {
		return false, err
	}
	return ranStages || stage0Worked, nil
}

func (ex *loopExec) hasEligibleStage(rec *ItemRecord) bool {
	for _, st := range ex.adapter.Stages(rec) {
		if len(ex.stageFilter) > 0 && !ex.stageFilter[st.ID] {
			continue
		}
		if st.ModelRole != "" && ex.pausedModelRoles[st.ModelRole] {
			continue
		}
		if st.ShouldRun == nil || st.ShouldRun(rec, &ex.cfg) {
			return true
		}
	}
	return false
}

func (ex *loopExec) runStage0(ctx context.Context, rec *ItemRecord, evidenceFile string) (shortCircuitedOrFailed bool, err error) {
	disc, ok := ex.discoveredByID[rec.ID]
	if !ok {
		disc = DiscoveredItem{ID: rec.ID, Key: rec.Key, Title: rec.Title, Kind: rec.Kind, URL: rec.URL, SourceVersion: rec.SourceVersion}
	}
	s0, s0Err := ex.adapter.CollectStage0(ctx, disc)
	if s0Err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		rec.StageRetries["stage0"]++
		if rec.StageRetries["stage0"] <= ex.cfg.MaxStageRetries {
			rec.Status = StatusDeferred
			rec.FinalReason = fmt.Sprintf("Stage 0 failed (retry %d/%d): %v", rec.StageRetries["stage0"], ex.cfg.MaxStageRetries, s0Err)
		} else {
			rec.Status = ex.escalatedStatus
			rec.FinalReason = fmt.Sprintf("Stage 0 failed closed: %v", s0Err)
		}
		rec.Attempts = append(rec.Attempts, AttemptRecord{
			Round: max(1, rec.Rounds), StageID: "stage0", Verdict: rec.Status,
			Model: "deterministic", Error: truncateStr(s0Err.Error(), 240), At: time.Now().UTC(),
		})
		rec.UpdatedAt = time.Now().UTC()
		return true, SaveStateAtomic(ex.cfg.StateDir, ex.state)
	}

	if s0.Info.CollectedAt.IsZero() {
		s0.Info.CollectedAt = time.Now().UTC()
	}
	rec.Stage0Info = &s0.Info
	if len(s0.Raw) > 0 {
		rec.Stage0Raw = append(json.RawMessage(nil), s0.Raw...)
	} else {
		raw, mErr := json.Marshal(s0.Info)
		if mErr != nil {
			return false, mErr
		}
		rec.Stage0Raw = raw
	}
	if err := writeFileAtomic(evidenceFile, append(rec.Stage0Raw, '\n'), 0o600); err != nil {
		return false, err
	}
	if s0.Info.ShortCircuit {
		rec.Status = firstNonEmpty(s0.Info.Status, "short_circuit")
		rec.FinalVerdict = s0.Info.FinalVerdict
		rec.FinalReason = s0.Info.FinalReason
		rec.Attempts = append(rec.Attempts, AttemptRecord{
			Round: max(1, rec.Rounds), StageID: "stage0", OK: true, Verdict: rec.Status, Model: "deterministic", At: time.Now().UTC(),
		})
		rec.UpdatedAt = time.Now().UTC()
		return true, SaveStateAtomic(ex.cfg.StateDir, ex.state)
	}
	if rec.Status == StatusDeferred {
		rec.Status = StatusPending
		rec.FinalReason = ""
	}
	return false, SaveStateAtomic(ex.cfg.StateDir, ex.state)
}

func (ex *loopExec) runItemRounds(ctx context.Context, rec *ItemRecord, stepDir, evidenceFile string) (bool, error) {
	var writableRepos, readOnlyRepos []string
	if rec.Stage0Info != nil {
		writableRepos = append(writableRepos, rec.Stage0Info.WritableRepos...)
		readOnlyRepos = append(readOnlyRepos, rec.Stage0Info.ReadOnlyRepos...)
	}
	if ex.cfg.RepoDir != "" {
		if ex.cfg.ReadOnly || ex.cfg.WorkspaceAccess != AccessRW {
			readOnlyRepos = appendUnique(readOnlyRepos, ex.cfg.RepoDir)
		} else {
			writableRepos = appendUnique(writableRepos, ex.cfg.RepoDir)
		}
	}
	var roVerifyRepos []string
	if ex.cfg.RepoDir != "" {
		roVerifyRepos = appendUnique(roVerifyRepos, ex.cfg.RepoDir)
	}
	for _, r := range writableRepos {
		if strings.TrimSpace(r) != "" {
			roVerifyRepos = appendUnique(roVerifyRepos, r)
		}
	}
	for _, r := range readOnlyRepos {
		if strings.TrimSpace(r) != "" {
			roVerifyRepos = appendUnique(roVerifyRepos, r)
		}
	}
	rubricText, rubricErr := readRubricText(ex.cfg.RubricExtensionsFile)
	if rubricErr != nil {
		return false, fmt.Errorf("read rubric extensions %s: %w", ex.cfg.RubricExtensionsFile, rubricErr)
	}
	onHeartbeat := func(hb Heartbeat) {
		hb.ItemID = rec.ID
		ex.state.Heartbeat = &hb
		if err := SaveHeartbeatAtomic(ex.cfg.StateDir, &hb); err != nil {
			ex.logf("[verify-loop] heartbeat save error: %v", err)
		}
	}

	ranAny := false
	for rec.Rounds < ex.cfg.MaxRounds {
		if err := ctx.Err(); err != nil {
			return ranAny, err
		}
		rec.Rounds++
		round := rec.Rounds
		roundNeedsRepeat, ranThisRound, repeatTrackedThisRound := false, false, false

		for _, st := range ex.adapter.Stages(rec) {
			if err := ctx.Err(); err != nil { // 7680.3: stage boundary
				return ranAny, err
			}
			if len(ex.stageFilter) > 0 && !ex.stageFilter[st.ID] {
				continue
			}
			if st.ShouldRun != nil && !st.ShouldRun(rec, &ex.cfg) {
				continue
			}
			// c13360: MUST use `continue` (not `break`) when a stage's ModelRole is paused.
			if st.ModelRole != "" && ex.pausedModelRoles[st.ModelRole] {
				ex.logf("[%s] %s deferred (model role %s paused in this pass)", st.ID, rec.ID, st.ModelRole)
				continue
			}

			stageRes, stCopy, detDiffHash, err := ex.executeStage(ctx, st, rec, round, stepDir, evidenceFile, rubricText, writableRepos, readOnlyRepos, onHeartbeat)
			if err != nil {
				return ranAny, err
			}
			if ctx.Err() != nil {
				return ranAny, ctx.Err()
			}
			if ex.cfg.ReadOnly {
				for _, repoPath := range roVerifyRepos {
					if err := ex.roVerify(ctx, repoPath); err != nil {
						return ranAny, err
					}
				}
			}

			ranAny, ranThisRound = true, true
			rec.Stages[st.ID] = stageRes
			rec.Attempts = append(rec.Attempts, buildAttemptRecord(round, st.ID, stageRes))
			if stageRes.RateLimited && st.ModelRole != "" {
				ex.pausedModelRoles[st.ModelRole] = true
			}

			dec, valErr := ex.adapter.ValidateStage(stCopy, rec, stageRes.Envelope)
			if valErr != nil {
				return ranAny, fmt.Errorf("validate stage %s for %s: %w", st.ID, rec.ID, valErr)
			}
			applyStageDecision(rec, st, stageRes, dec, ex.pausedModelRoles)
			if dec.ContinueNextRound {
				roundNeedsRepeat = true
			}
			if !repeatTrackedThisRound {
				diffHash := firstNonEmpty(dec.DiffHash, detDiffHash)
				if st.Kind == StageKindCommand && !stageRes.OK {
					updateRepeatTracking(rec, diffHash, stageRes.Error)
					repeatTrackedThisRound = true
				} else if dec.ContinueNextRound && (diffHash != "" || !stageRes.OK) {
					updateRepeatTracking(rec, diffHash, stageRes.Error)
					repeatTrackedThisRound = true
				}
			}
			rec.UpdatedAt = time.Now().UTC()
			if err := SaveStateAtomic(ex.cfg.StateDir, ex.state); err != nil {
				return ranAny, err
			}
			if dec.Done {
				roundNeedsRepeat = false
				break
			}
		}

		if !ranThisRound || !roundNeedsRepeat {
			break
		}
	}
	return ranAny, nil
}

func (ex *loopExec) executeStage(
	ctx context.Context, st StageSpec, rec *ItemRecord, round int,
	stepDir, evidenceFile, rubricText string, writableRepos, readOnlyRepos []string,
	onHeartbeat func(Heartbeat),
) (StageResult, StageSpec, string, error) {
	safeStage := sanitizePathSegment(st.ID)
	stageWorkDir := filepath.Join(stepDir, "work", safeStage)
	if err := os.MkdirAll(stageWorkDir, 0o750); err != nil {
		return StageResult{}, st, "", fmt.Errorf("create stage work dir: %w", err)
	}
	stCopy := st
	stCopy.OutputFile = filepath.Join(stageWorkDir, safeStage+"-output.json")
	stCopy.EvidenceFile = evidenceFile
	stCopy.StepDir = stageWorkDir
	stCopy.RubricText = rubricText

	if st.Kind == StageKindCommand {
		detRes, err := ex.adapter.CheckDeterministic(ctx, rec, round)
		if err != nil {
			if ctx.Err() != nil {
				return StageResult{}, stCopy, "", ctx.Err()
			}
			return StageResult{InfraError: true, Source: "command", Error: err.Error(), UpdatedAt: time.Now().UTC()}, stCopy, "", nil
		}
		res := detRes.StageResult
		if res.UpdatedAt.IsZero() {
			res.UpdatedAt = time.Now().UTC()
		}
		if res.Envelope == nil {
			v := "FAIL"
			if detRes.Passed {
				v = "PASS"
			}
			res.Envelope = &StageEnvelope{Final: true, Verdict: v, Confidence: ConfidenceHigh, Summary: detRes.Summary}
		}
		res.OK = detRes.Passed
		detDiffHash := ""
		if !detRes.Passed {
			defaultStr(&res.Error, detRes.Error)
			detDiffHash = detRes.DiffHash
		} else {
			rec.LastDiffHash, rec.RepeatCount = "", 0
		}
		return res, stCopy, detDiffHash, nil
	}

	modelSpec, ok := ex.cfg.Models[st.ModelRole]
	if !ok || strings.TrimSpace(modelSpec.Model) == "" {
		return StageResult{Model: st.ModelRole, Error: fmt.Sprintf("stage %q requires missing model role %q", st.ID, st.ModelRole), UpdatedAt: time.Now().UTC()}, stCopy, "", nil
	}
	prompt, err := ex.adapter.BuildPrompt(stCopy, rec, ex.state)
	if err != nil {
		return StageResult{}, stCopy, "", fmt.Errorf("build prompt for stage %s: %w", st.ID, err)
	}
	if rubricText != "" && !strings.Contains(prompt, rubricText) {
		prompt += "\n\n## Rubric Extensions\n" + rubricText
	}
	if rec.RepeatCount >= 2 {
		prompt = BuildStopAndRethinkNotice(rec) + "\n\n" + prompt
	}

	var roFiles []string
	if _, statErr := os.Stat(evidenceFile); statErr == nil {
		roFiles = append(roFiles, evidenceFile)
	}
	access := st.WorkspaceAccess
	if access == "" {
		access = ex.cfg.WorkspaceAccess
	}
	if ex.cfg.ReadOnly {
		access = AccessRO
	}
	// 7680.1: host log lives exclusively in cfg.HostLogDir (never bind-mounted).
	logFile := filepath.Join(ex.cfg.HostLogDir, fmt.Sprintf("%s-%s-r%d.log", sanitizePathSegment(rec.ID), safeStage, round))
	res := ex.stageRunner(ctx, StageRunOptions{
		Config: ex.cfg, ModelSpec: modelSpec, Prompt: prompt, OutputFile: stCopy.OutputFile,
		EnvelopeRules: st.EnvelopeRules, StepDir: stageWorkDir,
		WritableRepos: writableRepos, ReadOnlyRepos: readOnlyRepos, ReadOnlyFiles: roFiles,
		WorkspaceAccess: access, RubricExtensionsFile: ex.cfg.RubricExtensionsFile,
		RubricWritable: st.RubricWritable && !ex.cfg.ReadOnly, LogPath: logFile,
		Title: fmt.Sprintf("%s-%s-r%d", st.ID, rec.ID, round), ItemID: rec.ID, StageID: st.ID,
		OnHeartbeat: onHeartbeat,
	})
	return res, stCopy, "", nil
}

func (ex *loopExec) runOuterPass(ctx context.Context, outerIter int, hitLimit bool) (bool, error) {
	if ex.stage0Only || len(ex.stageFilter) > 0 || hitLimit {
		return false, nil
	}
	outerAdapter, ok := ex.adapter.(OuterPassAdapter)
	if !ok {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	outerRes, err := outerAdapter.OuterPass(ctx, ex.state, &ex.cfg, outerIter)
	if err != nil {
		return false, fmt.Errorf("outer pass %d: %w", outerIter, err)
	}
	if outerRes.Incremented || outerRes.UpdatedRubric || outerRes.ContinueLoop {
		ex.state.OuterPass++
	}
	for _, rk := range outerRes.RequeuedIDs {
		if rec := ex.state.Items[rk]; rec != nil {
			ResetItemForNewRound(rec, "outer_pass_requeue", false)
		}
	}
	return outerRes.ContinueLoop, SaveStateAtomic(ex.cfg.StateDir, ex.state)
}

func buildAttemptRecord(round int, stageID string, res StageResult) AttemptRecord {
	rec := AttemptRecord{
		Round: round, StageID: stageID, OK: res.OK, Model: res.Model,
		DurationMs: res.DurationMs, Error: truncateStr(res.Error, 240), At: time.Now().UTC(),
	}
	if res.Envelope != nil {
		rec.Verdict = res.Envelope.Verdict
		rec.Confidence = res.Envelope.Confidence
		rec.OriginalVerdict = res.Envelope.OriginalVerdict
		rec.Downgraded = res.Envelope.Downgraded
	}
	return rec
}

func applyStageDecision(rec *ItemRecord, st StageSpec, res StageResult, dec StageDecision, paused map[string]bool) {
	if dec.NextStatus != "" {
		rec.Status = dec.NextStatus
	}
	if dec.FinalVerdict != "" {
		rec.FinalVerdict = dec.FinalVerdict
	}
	if dec.FinalReason != "" {
		rec.FinalReason = dec.FinalReason
	}
	if len(dec.AdapterMeta) > 0 {
		rec.AdapterMeta = append(json.RawMessage(nil), dec.AdapterMeta...)
	}
	if dec.IncrementStageRetry {
		rec.StageRetries[st.ID]++
	}
	for _, rid := range dec.ResetStageIDs {
		delete(rec.Stages, rid)
	}
	if dec.PauseModelRoleOnLimit && !res.OK && res.RateLimited && st.ModelRole != "" {
		paused[st.ModelRole] = true
	}
}

func updateRepeatTracking(rec *ItemRecord, diffHash, fallbackText string) {
	sig := strings.TrimSpace(diffHash)
	if sig == "" {
		sum := sha256.Sum256([]byte(strings.TrimSpace(fallbackText)))
		sig = hex.EncodeToString(sum[:8])
	}
	if rec.LastDiffHash == sig {
		rec.RepeatCount++
	} else {
		rec.LastDiffHash = sig
		rec.RepeatCount = 1
	}
}

func readRubricText(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	data, exists, err := ReadRegularFileNoFollow(path)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", nil
	}
	return strings.TrimSpace(string(data)), nil
}

func appendUnique(dst []string, val string) []string {
	clean := filepath.Clean(val)
	for _, existing := range dst {
		if filepath.Clean(existing) == clean {
			return dst
		}
	}
	return append(dst, clean)
}

func truncateStr(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}
