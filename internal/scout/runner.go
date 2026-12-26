package scout

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

const (
	DefaultMaxSlices      = 60
	DefaultBudgetUSD      = 2.00
	DefaultDedupThreshold = 12
	DefaultSliceTimeout   = 2 * time.Minute
	DefaultBatchTimeout   = 8 * time.Minute
)

// WorkerRequest is one isolated read-only LLM call executed by a WorkerRunner.
type WorkerRequest struct {
	Stage        string // "leaf" | "verify" | "dedup"
	SliceID      string
	Model        ModelSpec
	Prompt       string
	SchemaJSON   string
	WorkDir      string
	Timeout      time.Duration
	MaxBudgetUSD float64
}

// WorkerResponse is the result of one WorkerRunner invocation.
type WorkerResponse struct {
	RawText     string
	Structured  json.RawMessage
	Usage       TokenUsage
	ToolCalls   int
	RateLimited bool
	PlanLimit   bool
	ErrorKind   string // optional: "timeout" | "rate_limited" | "canceled" | "setup_error" | "error"
	// NotStarted: the call failed before any model process was launched
	// (unknown or missing CLI, refused confinement), so nothing was spent.
	NotStarted bool
}

// WorkerRunner abstracts the underlying CLI execution so tests can substitute
// deterministic fakes without spawning processes.
type WorkerRunner interface {
	Run(ctx context.Context, req WorkerRequest) (WorkerResponse, error)
}

// RunConfig configures a `wp scout` batch execution.
type RunConfig struct {
	RepoRoot string
	// WorkDir is where the models run (a confined snapshot of RepoRoot);
	// evidence is always checked against RepoRoot. Empty means RepoRoot.
	WorkDir        string
	RepoSlug       string
	Models         []ModelSpec
	Fallback       *ModelSpec
	Verify         bool
	VerifyModel    *ModelSpec
	Dedup          bool
	NoDedup        bool
	DedupModel     *ModelSpec
	DedupThreshold int
	Parallel       int
	SliceTimeout   time.Duration
	BatchTimeout   time.Duration
	MaxSlices      int
	BudgetUSD      float64
	BaseRef        string
	Now            func() time.Time
}

func (cfg RunConfig) workDir() string {
	if cfg.WorkDir != "" {
		return cfg.WorkDir
	}
	return cfg.RepoRoot
}

var validSliceIDRE = lazyre.New(`^[a-zA-Z0-9._-]+$`)

// SliceModels resolves the effective model list for slice s (per-slice models
// when specified, else defaultModels).
func SliceModels(s Slice, defaultModels []ModelSpec) ([]ModelSpec, error) {
	if len(s.Models) == 0 {
		return defaultModels, nil
	}
	return ParseModelSpecs(s.Models)
}

// ValidateManifest checks manifest structure, slice IDs, kinds, model specs,
// and total slice×model count before any worker is launched.
func ValidateManifest(m *Manifest, models []ModelSpec, maxSlices int) error {
	if m == nil {
		return errors.New("manifest is nil")
	}
	if strings.TrimSpace(m.Goal) == "" && strings.TrimSpace(m.Brief) != "" {
		m.Goal = strings.TrimSpace(m.Brief)
	}
	if len(m.Slices) == 0 {
		return errors.New("manifest must contain at least one slice")
	}
	if len(models) == 0 {
		return errors.New("at least one scout model is required")
	}
	for _, ms := range models {
		if err := CheckCheapModel(ms); err != nil {
			return err
		}
	}
	if maxSlices <= 0 {
		maxSlices = DefaultMaxSlices
	}
	total := 0
	seen := map[string]bool{}
	for i := range m.Slices {
		s := &m.Slices[i]
		if strings.TrimSpace(s.Question) == "" && strings.TrimSpace(s.Prompt) != "" {
			s.Question = strings.TrimSpace(s.Prompt)
		}
		if len(s.Paths) == 0 && len(s.FocusPaths) > 0 {
			s.Paths = append([]string(nil), s.FocusPaths...)
		}
		if !validSliceIDRE.MatchString(s.ID) {
			return fmt.Errorf("slice[%d] id %q is invalid (must match [a-zA-Z0-9._-]+)", i, s.ID)
		}
		if seen[s.ID] {
			return fmt.Errorf("duplicate slice id %q", s.ID)
		}
		seen[s.ID] = true
		if strings.TrimSpace(s.Question) == "" {
			return fmt.Errorf("slice %q is missing a question", s.ID)
		}
		switch s.Kind {
		case "":
			s.Kind = "probe"
		case "probe", "verify-claims", "explore":
		default:
			return fmt.Errorf("slice %q has unsupported kind %q (allowed: probe, verify-claims, explore)", s.ID, s.Kind)
		}
		sm, err := SliceModels(*s, models)
		if err != nil {
			return fmt.Errorf("slice %q models: %w", s.ID, err)
		}
		total += len(sm)
	}
	if total > maxSlices {
		return fmt.Errorf("manifest expands to %d slice×model runs, exceeding max-slices cap of %d",
			total, maxSlices)
	}
	return nil
}

// spentModel is why a batch stopped calling a model: the status its calls now
// end with, and the message they report.
type spentModel struct{ status, msg string }

type batchState struct {
	mu            sync.Mutex
	sems          map[string]chan struct{}
	parallel      int
	spentModels   map[string]spentModel // models no later call may use
	spentUSD      float64
	reservedUSD   float64
	budgetUSD     float64
	measuredUSD   float64 // reported or priced spend, for the mean an unknown call is charged
	measuredCalls int
	inFlightByCLI map[string]int
	budgetWake    chan struct{}
	fallback      *ModelSpec
}

func newBatchState(cfg RunConfig) *batchState {
	return &batchState{
		sems:          map[string]chan struct{}{},
		parallel:      cfg.Parallel,
		spentModels:   map[string]spentModel{},
		budgetUSD:     cfg.BudgetUSD,
		inFlightByCLI: map[string]int{},
		budgetWake:    make(chan struct{}),
		fallback:      cfg.Fallback,
	}
}

func (bs *batchState) semFor(cli string) chan struct{} {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	if ch, ok := bs.sems[cli]; ok {
		return ch
	}
	ch := make(chan struct{}, ProviderConcurrency(cli, bs.parallel))
	bs.sems[cli] = ch
	return ch
}

func (bs *batchState) acquire(ctx context.Context, cli string) error {
	ch := bs.semFor(cli)
	select {
	case ch <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (bs *batchState) release(cli string) {
	ch := bs.semFor(cli)
	<-ch
}

func (bs *batchState) budgetExceeded() bool {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	return bs.budgetUSD > 0 && bs.spentUSD >= bs.budgetUSD-1e-9
}

func (bs *batchState) reserveBudget(ctx context.Context, cli string) (share float64, exceeded bool, err error) {
	for {
		bs.mu.Lock()
		if bs.budgetUSD <= 0 {
			bs.inFlightByCLI[cli]++
			bs.mu.Unlock()
			return 0, false, nil
		}
		if bs.spentUSD >= bs.budgetUSD-1e-9 {
			bs.mu.Unlock()
			return 0, true, nil
		}
		avail := bs.budgetUSD - bs.spentUSD - bs.reservedUSD
		if avail > 1e-9 {
			remSlots := ProviderConcurrency(cli, bs.parallel) - bs.inFlightByCLI[cli]
			if remSlots < 1 {
				remSlots = 1
			}
			share = avail / float64(remSlots)
			if share > avail {
				share = avail
			}
			bs.reservedUSD += share
			bs.inFlightByCLI[cli]++
			bs.mu.Unlock()
			return share, false, nil
		}
		wake := bs.budgetWake
		bs.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return 0, false, ctx.Err()
		}
	}
}

// reconcileBudget releases a call's reservation and charges it actual, which
// is its reported or priced cost when measured is set and otherwise the
// estimate unknownSpendEstimate gave.
func (bs *batchState) reconcileBudget(cli string, reserved, actual float64, measured bool) {
	bs.mu.Lock()
	if bs.inFlightByCLI[cli] > 0 {
		bs.inFlightByCLI[cli]--
	}
	bs.reservedUSD -= reserved
	if bs.reservedUSD < 1e-9 {
		bs.reservedUSD = 0
	}
	if actual > 0 {
		bs.spentUSD += actual
		if measured {
			bs.measuredUSD += actual
			bs.measuredCalls++
		}
	}
	close(bs.budgetWake)
	bs.budgetWake = make(chan struct{})
	bs.mu.Unlock()
}

// Spend a call ran up but didn't report (it failed, timed out, its CLI gave
// no usage, or its model has no price) is charged to --budget at an estimate,
// so the cap still bounds a batch on such a CLI, without charging the call's
// reserved share (the whole remaining budget at Parallel=1). Tokens are priced
// at a Sonnet-class rate, above the cheap models scout runs, and a call with
// no token figure at all is charged the larger of the batch's mean measured
// call and its prompt plus a typical leaf's tool reads and answer.
const (
	unknownInputUSDPerMTok     = 3.00
	unknownOutputUSDPerMTok    = 15.00
	unknownCacheReadUSDPerMTok = 0.30
	unknownToolReadTokens      = 8000
	unknownAnswerTokens        = 2000
)

func priceUnknownTokens(input, output, cacheRead int64) float64 {
	return float64(input)*unknownInputUSDPerMTok/1e6 +
		float64(output)*unknownOutputUSDPerMTok/1e6 +
		float64(cacheRead)*unknownCacheReadUSDPerMTok/1e6
}

// spendKind is what a finished call is charged to --budget. classifySpend
// is the one place that decides it; invoke charges and labels the call's
// usage from its answer alone.
type spendKind int

const (
	// spendNothing: no model was launched, or a rate or plan limit or a setup
	// error refused the call before it reported any usage.
	spendNothing spendKind = iota
	// spendMeasured: the call's reported or priced CostUSD ($0 for a free
	// model's tokens).
	spendMeasured
	// spendUnpricedTokens: tokens reported for a model with no price.
	spendUnpricedTokens
	// spendUnknown: a model ran but reported no figure (it failed, timed
	// out, or its CLI's output carried no usage).
	spendUnknown
)

// classifySpend decides what call r (ending with err) spent. Spend a call
// reported is charged whatever ended it, a limit included; a limit that
// refused it with no figure spent nothing, however the worker labeled the
// missing figure.
func classifySpend(r WorkerResponse, err error) spendKind {
	u := r.Usage
	switch {
	case u.CostUSD > 0:
		return spendMeasured
	case r.NotStarted:
		return spendNothing
	case u.Unpriced:
		return spendUnpricedTokens
	case r.RateLimited || r.PlanLimit || r.ErrorKind == StatusRateLimited || r.ErrorKind == StatusSetupError:
		return spendNothing
	case err != nil || u.Unmeasured:
		return spendUnknown
	}
	return spendMeasured
}

// charge settles what --budget is charged for a call of kind k with usage
// u for prompt, capped at the call's share when share > 0, and returns u
// labeled to match: Unmeasured only for spendUnknown, Unpriced only for
// spendUnpricedTokens, and BudgetEstimateUSD holding any estimate.
func (bs *batchState) charge(k spendKind, u TokenUsage, prompt string, share float64) (TokenUsage, float64) {
	u.Unmeasured = k == spendUnknown
	u.Unpriced = k == spendUnpricedTokens
	switch k {
	case spendMeasured:
		return u, u.CostUSD
	case spendNothing:
		return u, 0
	}
	est := bs.unknownSpendEstimate(k, u, prompt)
	if share > 0 && est > share {
		est = share
	}
	u.BudgetEstimateUSD = est
	return u, est
}

// unknownSpendEstimate is what --budget charges a call of kind
// spendUnpricedTokens or spendUnknown with usage u for prompt.
func (bs *batchState) unknownSpendEstimate(k spendKind, u TokenUsage, prompt string) float64 {
	est := priceUnknownTokens(u.Input, u.Output, u.CacheRead)
	if k != spendUnknown {
		return est
	}
	est = max(est, priceUnknownTokens(int64(len(prompt)/4)+unknownToolReadTokens, unknownAnswerTokens, 0))
	bs.mu.Lock()
	if bs.measuredCalls > 0 {
		est = max(est, bs.measuredUSD/float64(bs.measuredCalls))
	}
	bs.mu.Unlock()
	return est
}

func (bs *batchState) spentReason(m ModelSpec) (spentModel, bool) {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	why, ok := bs.spentModels[m.Canonical()]
	return why, ok
}

func (bs *batchState) markSpent(m ModelSpec, status, msg string) {
	bs.mu.Lock()
	bs.spentModels[m.Canonical()] = spentModel{status, msg}
	bs.mu.Unlock()
}

func (bs *batchState) usableLocked(m ModelSpec) bool {
	_, spent := bs.spentModels[m.Canonical()]
	return !spent
}

func (bs *batchState) chooseModel(primary ModelSpec) (active ModelSpec, fallbackFrom, fallbackReason string, ok bool) {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	if bs.usableLocked(primary) {
		return primary, "", "", true
	}
	if bs.fallback != nil && bs.fallback.Canonical() != primary.Canonical() && bs.usableLocked(*bs.fallback) {
		return *bs.fallback, primary.Canonical(), bs.spentModels[primary.Canonical()].status, true
	}
	return ModelSpec{}, "", "", false
}

func (bs *batchState) fallbackFor(active, primary ModelSpec) (ModelSpec, bool) {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	if bs.fallback == nil {
		return ModelSpec{}, false
	}
	fb := *bs.fallback
	if fb.Canonical() == active.Canonical() || fb.Canonical() == primary.Canonical() {
		return ModelSpec{}, false
	}
	if !bs.usableLocked(fb) {
		return ModelSpec{}, false
	}
	return fb, true
}

// CheckRunConfig is everything Run refuses a configuration for before it
// starts: the manifest, the budget, and the cheap-model rule on every model it
// may call (slice, fallback, verify and dedup models). wp scout --dry-run calls
// it too, so a dry run passes only what a real run would start.
func CheckRunConfig(cfg RunConfig, manifest *Manifest) error {
	if cfg.BudgetUSD < 0 {
		return errors.New("budget must be >= 0")
	}
	if err := ValidateManifest(manifest, cfg.Models, cfg.MaxSlices); err != nil {
		return err
	}
	for _, m := range []*ModelSpec{cfg.Fallback, cfg.VerifyModel, cfg.DedupModel} {
		if m == nil {
			continue
		}
		if err := CheckCheapModel(*m); err != nil {
			return err
		}
	}
	return nil
}

// Run executes the 4-stage scout pipeline:
//  1. Parallel read-only leaf probes with per-provider concurrency, circuit
//     breaker + fallback, soft budget cap, and strict JSON validation (+1 repair).
//  2. Deterministic checks (quote verification, lazy-CLEAN downgrade, diff-scope
//     tagging, conflict detection, cited file hashing).
//  3. Optional anti-sycophancy verification over deterministically verified
//     claims from FINDING slices.
//  4. Optional exact-partition deduplication with code-computed max severity.
func Run(ctx context.Context, cfg RunConfig, manifest Manifest, runner WorkerRunner, store *Store) (*Bundle, error) {
	if runner == nil {
		return nil, errors.New("worker runner is nil")
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	start := nowFn()

	if cfg.MaxSlices <= 0 {
		cfg.MaxSlices = DefaultMaxSlices
	}
	if cfg.SliceTimeout <= 0 {
		cfg.SliceTimeout = DefaultSliceTimeout
	}
	if cfg.BatchTimeout <= 0 {
		cfg.BatchTimeout = DefaultBatchTimeout
	}
	if cfg.DedupThreshold <= 0 {
		cfg.DedupThreshold = DefaultDedupThreshold
	}
	if err := CheckRunConfig(cfg, &manifest); err != nil {
		return nil, err
	}
	if cfg.BudgetUSD == 0 {
		cfg.BudgetUSD = DefaultBudgetUSD
	}

	effectiveBase := cfg.BaseRef
	if effectiveBase == "" {
		effectiveBase = manifest.Base
	}

	manifestBytes, _ := json.Marshal(manifest)
	mSum := sha256.Sum256(manifestBytes)
	manifestHash := hex.EncodeToString(mSum[:])

	bundleID := start.UTC().Format("20060102-150405")
	bundleDir := ""
	if store != nil {
		var err error
		bundleID, bundleDir, err = store.CreateBundleDir(start)
		if err != nil {
			return nil, fmt.Errorf("create scout bundle dir: %w", err)
		}
	}

	modelNames := make([]string, len(cfg.Models))
	for i, m := range cfg.Models {
		modelNames[i] = m.Canonical()
	}
	fallbackName := ""
	if cfg.Fallback != nil {
		fallbackName = cfg.Fallback.Canonical()
	}

	if store != nil && bundleDir != "" {
		// Without this file a killed run leaves nothing List can find, so a
		// store that cannot take it stops the run before any model is paid.
		if err := store.SaveInitialBundle(bundleDir, &Bundle{
			Meta: BundleMeta{
				ID:           bundleID,
				CreatedAt:    start.UTC(),
				RepoSlug:     cfg.RepoSlug,
				RepoRoot:     cfg.RepoRoot,
				BaseRef:      effectiveBase,
				ManifestHash: manifestHash,
				Models:       modelNames,
				Fallback:     fallbackName,
				Partial:      true,
			},
			Manifest: manifest,
		}); err != nil {
			return nil, fmt.Errorf("save initial scout bundle: %w", err)
		}
	}

	// Split BatchTimeout across stages: reserve up to 20% for verify and 10%
	// for dedup (when enabled/possible), leaving >= 70% for Stage 1.
	verifyReserve := time.Duration(0)
	if cfg.Verify {
		verifyReserve = cfg.BatchTimeout / 5
	}
	dedupReserve := time.Duration(0)
	if !cfg.NoDedup {
		dedupReserve = cfg.BatchTimeout / 10
	}
	stage1Budget := cfg.BatchTimeout - verifyReserve - dedupReserve
	if stage1Budget < cfg.BatchTimeout/2 {
		stage1Budget = cfg.BatchTimeout / 2
	}

	batchCtx, batchCancel := context.WithTimeout(ctx, cfg.BatchTimeout)
	defer batchCancel()

	stage1Ctx, stage1Cancel := context.WithTimeout(batchCtx, stage1Budget)
	defer stage1Cancel()

	bs := newBatchState(cfg)

	type sliceTask struct {
		idx   int
		slice Slice
		model ModelSpec
	}
	var tasks []sliceTask
	idx := 0
	for _, s := range manifest.Slices {
		sm, err := SliceModels(s, cfg.Models)
		if err != nil {
			return nil, err
		}
		for _, m := range sm {
			tasks = append(tasks, sliceTask{idx: idx, slice: s, model: m})
			idx++
		}
	}

	results := make([]SliceResult, len(tasks))
	var wg sync.WaitGroup
	var saveMu sync.Mutex
	var checkpointErrs []string

	for _, task := range tasks {
		wg.Add(1)
		go func(t sliceTask) {
			defer wg.Done()
			sr := runLeafTask(stage1Ctx, bs, cfg, manifest.Goal, t.slice, t.model, runner)
			results[t.idx] = sr
			if store != nil && bundleDir != "" {
				saveMu.Lock()
				if err := store.SaveSlice(bundleDir, t.idx, sr); err != nil {
					checkpointErrs = append(checkpointErrs, fmt.Sprintf("slice %s (%s): %v", sr.SliceID, sr.Model, err))
				}
				saveMu.Unlock()
			}
		}(task)
	}
	wg.Wait()

	// Stage 2: Deterministic checks (use a fresh background context capped at
	// 30s so git diff/worktree inspection succeeds even if Stage 1 hit timeout
	// or SIGINT cancelled the run).
	checkCtx, checkCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer checkCancel()

	diffScope, _ := LoadDiffScope(checkCtx, cfg.RepoRoot, effectiveBase)
	wtState := ComputeWorktreeState(checkCtx, cfg.RepoRoot, effectiveBase)
	citedHashes := map[string]string{}

	var claims []ClaimRecord
	claimSeq := 0
	for i := range results {
		sr := &results[i]
		if sr.Status != StatusOK || sr.Output == nil {
			continue
		}
		ApplyLazyCleanCheck(sr, cfg.RepoRoot, diffScope)
		for _, qc := range sr.CheckedChecks {
			if qc.FileSHA256 != "" && qc.Evidence.Path != "" {
				citedHashes[qc.Evidence.Path] = qc.FileSHA256
			}
		}
		for _, lc := range sr.Output.Claims {
			claimSeq++
			checks := make([]QuoteCheck, 0, len(lc.Evidence))
			anyVerified := false
			for _, ev := range lc.Evidence {
				qc := VerifyEvidence(cfg.RepoRoot, ev)
				if qc.Status == QuoteVerified {
					anyVerified = true
					qc.DiffScope = diffScope.Tag(qc.Evidence.Path, qc.MatchedStart, qc.MatchedEnd)
				} else {
					qc.DiffScope = DiffUnknown
				}
				if qc.FileSHA256 != "" && qc.Evidence.Path != "" {
					citedHashes[qc.Evidence.Path] = qc.FileSHA256
				}
				checks = append(checks, qc)
			}
			sev := ""
			if lc.Severity != nil {
				sev = *lc.Severity
			}
			scen := ""
			if lc.Scenario != nil {
				scen = *lc.Scenario
			}
			claims = append(claims, ClaimRecord{
				ID:               fmt.Sprintf("C%d", claimSeq),
				SliceIndex:       i,
				SliceID:          sr.SliceID,
				SliceVerdict:     sr.EffectiveVerdict,
				Model:            sr.Model,
				Statement:        lc.Statement,
				Severity:         normalizeSeverity(sev),
				RawSeverity:      lc.Severity,
				Scenario:         scen,
				Evidence:         lc.Evidence,
				Checks:           checks,
				EvidenceVerified: anyVerified,
				DiffScope:        bestDiffScope(checks),
			})
		}
	}

	conflicts := DetectConflicts(results, claims)

	// Determine which claims belong to FINDING slices (for Stage 3 & Stage 4).
	isFindingClaim := func(cl ClaimRecord) bool {
		return cl.SliceVerdict == VerdictFinding && cl.EvidenceVerified
	}

	// Stage 3: Optional anti-sycophancy verification pass.
	if cfg.Verify && batchCtx.Err() == nil {
		pickVerifyModel := func(cl ClaimRecord) ModelSpec {
			if cfg.VerifyModel != nil {
				return *cfg.VerifyModel
			}
			// Prefer a genuinely different model family first, then a different
			// canonical model, then fall back to cfg.Models[0].
			if len(cfg.Models) > 1 {
				claimFamily := ModelFamilyFromCanonical(cl.Model)
				for _, m := range cfg.Models {
					if ModelFamily(m) != claimFamily {
						return m
					}
				}
				for _, m := range cfg.Models {
					if m.Canonical() != cl.Model {
						return m
					}
				}
			}
			return cfg.Models[0]
		}
		var verifyIdxs []int
		for i, cl := range claims {
			if isFindingClaim(cl) {
				verifyIdxs = append(verifyIdxs, i)
			}
		}
		if len(verifyIdxs) > 0 {
			verifyCtx := batchCtx
			var vCancel context.CancelFunc
			if !cfg.NoDedup {
				if dl, ok := batchCtx.Deadline(); ok {
					rem := time.Until(dl)
					if rem > dedupReserve {
						verifyCtx, vCancel = context.WithTimeout(batchCtx, rem-dedupReserve)
					}
				}
			}
			if vCancel != nil {
				defer vCancel()
			}
			var vwg sync.WaitGroup
			var hashMu sync.Mutex
			for _, ci := range verifyIdxs {
				vwg.Add(1)
				go func(claimIdx int) {
					defer vwg.Done()
					vModel := pickVerifyModel(claims[claimIdx])
					vr := runVerifyTask(verifyCtx, bs, cfg, claims[claimIdx], vModel, runner, diffScope)
					claims[claimIdx].Verify = vr
					hashMu.Lock()
					for _, qc := range vr.Checks {
						if qc.FileSHA256 != "" && qc.Evidence.Path != "" {
							citedHashes[qc.Evidence.Path] = qc.FileSHA256
						}
					}
					hashMu.Unlock()
				}(ci)
			}
			vwg.Wait()
		}
	}

	// Stage 4: Optional exact-partition deduplication.
	var surviving []ClaimRecord
	for _, cl := range claims {
		if !isFindingClaim(cl) {
			continue
		}
		if cl.Verify != nil && cl.Verify.EffectiveVerdict == VerifyContested {
			continue
		}
		surviving = append(surviving, cl)
	}

	var dedupGroups []DedupGroup
	var dedupModel string
	var dedupErr string
	var dedupUsage TokenUsage

	shouldDedup := !cfg.NoDedup && len(surviving) > 0 && (cfg.Dedup || len(surviving) > cfg.DedupThreshold)
	if shouldDedup && batchCtx.Err() == nil {
		dModel := cfg.Models[0]
		if cfg.DedupModel != nil {
			dModel = *cfg.DedupModel
		}
		groups, usedModel, u, err := runDedupTask(batchCtx, bs, cfg, surviving, dModel, runner)
		dedupUsage = u
		dedupModel = usedModel
		if err != nil {
			dedupErr = err.Error()
		} else {
			dedupGroups = NormalizeDedupGroups(groups, surviving)
		}
	}

	// Aggregate total usage and partial status.
	var totalUsage TokenUsage
	partial := ctx.Err() != nil || batchCtx.Err() != nil
	for _, sr := range results {
		totalUsage.Add(sr.Usage)
		if sr.Status != StatusOK {
			partial = true
		}
	}
	for _, cl := range claims {
		if cl.Verify != nil {
			totalUsage.Add(cl.Verify.Usage)
		}
	}
	totalUsage.Add(dedupUsage)

	bundle := &Bundle{
		Meta: BundleMeta{
			ID:               bundleID,
			CreatedAt:        start.UTC(),
			RepoSlug:         cfg.RepoSlug,
			RepoRoot:         cfg.RepoRoot,
			BaseRef:          diffScope.BaseRef,
			MergeBaseSHA:     diffScope.MergeBaseSHA,
			ScopeKnown:       diffScope.ScopeKnown,
			HeadSHA:          wtState.HeadSHA,
			Dirty:            wtState.Dirty,
			DirtyHash:        wtState.DirtyHash,
			ManifestHash:     manifestHash,
			Models:           modelNames,
			Fallback:         fallbackName,
			CitedFileHashes:  citedHashes,
			Partial:          partial,
			DurationMS:       nowFn().Sub(start).Milliseconds(),
			TotalUsage:       totalUsage,
			CheckpointErrors: checkpointErrs,
		},
		Manifest:    manifest,
		Slices:      results,
		Claims:      claims,
		Conflicts:   conflicts,
		DedupGroups: dedupGroups,
		DedupModel:  dedupModel,
		DedupError:  dedupErr,
	}

	if store != nil && bundleDir != "" {
		if err := store.SaveBundle(bundleDir, bundle); err != nil {
			return bundle, fmt.Errorf("save scout bundle: %w", err)
		}
	}
	return bundle, nil
}

func runLeafTask(ctx context.Context, bs *batchState, cfg RunConfig, goal string, s Slice, primary ModelSpec, runner WorkerRunner) SliceResult {
	t0 := time.Now()
	sr := SliceResult{
		SliceID:  s.ID,
		Kind:     s.Kind,
		Question: s.Question,
		Paths:    s.Paths,
		Model:    primary.Canonical(),
	}
	if ctx.Err() != nil {
		sr.Status = statusFromCtxErr(ctx.Err())
		sr.Error = ctx.Err().Error()
		sr.DurationMS = time.Since(t0).Milliseconds()
		return sr
	}

	prompt := BuildLeafPrompt(goal, s)
	schema := CompactSchema(LeafSchemaJSON)

	resp, usedModel, fallbackFrom, fallbackReason, repaired, status, errMsg := runWithResilience(
		ctx, bs, cfg, "leaf", s.ID, primary, prompt, schema, runner,
		func(raw []byte) error {
			_, err := ValidateLeafOutput(raw)
			return err
		},
	)
	sr.Model = usedModel.Canonical()
	sr.FallbackFrom = fallbackFrom
	sr.FallbackReason = fallbackReason
	sr.Repaired = repaired
	sr.Usage = resp.Usage
	sr.ToolCalls = resp.ToolCalls
	sr.RawText = resp.RawText
	sr.DurationMS = time.Since(t0).Milliseconds()

	if status != StatusOK {
		sr.Status = status
		sr.Error = errMsg
		return sr
	}

	rawJSON := extractCandidateJSON(resp)
	out, err := ValidateLeafOutput(rawJSON)
	if err != nil {
		sr.Status = StatusSchemaError
		sr.Error = err.Error()
		return sr
	}
	sr.Status = StatusOK
	sr.Output = out
	sr.OriginalVerdict = out.Verdict
	sr.EffectiveVerdict = out.Verdict
	return sr
}

func markVerifyFailed(vr *VerifyResult, status, errMsg string) {
	vr.Status = status
	vr.Error = errMsg
	vr.EffectiveVerdict = VerifyInconclusive
	vr.Flags = appendUnique(vr.Flags, "verify_failed_"+status)
}

func runVerifyTask(ctx context.Context, bs *batchState, cfg RunConfig, cl ClaimRecord, primary ModelSpec, runner WorkerRunner, scope *DiffScope) *VerifyResult {
	t0 := time.Now()
	vr := &VerifyResult{
		ClaimID: cl.ID,
		Model:   primary.Canonical(),
	}
	if ctx.Err() != nil {
		markVerifyFailed(vr, statusFromCtxErr(ctx.Err()), ctx.Err().Error())
		vr.DurationMS = time.Since(t0).Milliseconds()
		return vr
	}

	prompt := BuildVerifyPrompt(cl)
	schema := CompactSchema(VerifySchemaJSON)

	resp, usedModel, fallbackFrom, fallbackReason, repaired, status, errMsg := runWithResilience(
		ctx, bs, cfg, "verify", cl.ID, primary, prompt, schema, runner,
		func(raw []byte) error {
			_, err := ValidateVerifyOutput(raw)
			return err
		},
	)
	vr.Model = usedModel.Canonical()
	vr.FallbackFrom = fallbackFrom
	vr.FallbackReason = fallbackReason
	vr.Repaired = repaired
	vr.Usage = resp.Usage
	vr.DurationMS = time.Since(t0).Milliseconds()

	if status != StatusOK {
		markVerifyFailed(vr, status, errMsg)
		return vr
	}

	out, err := ValidateVerifyOutput(extractCandidateJSON(resp))
	if err != nil {
		markVerifyFailed(vr, StatusSchemaError, err.Error())
		return vr
	}

	vr.Status = StatusOK
	vr.OriginalVerdict = out.Verdict
	vr.EffectiveVerdict = out.Verdict
	vr.Reason = out.Reason
	vr.Evidence = out.Evidence
	vr.Checks = make([]QuoteCheck, 0, len(out.Evidence))
	verifiedCount := 0
	for _, ev := range out.Evidence {
		qc := VerifyEvidence(cfg.RepoRoot, ev)
		if qc.Status == QuoteVerified {
			verifiedCount++
			qc.DiffScope = scope.Tag(qc.Evidence.Path, qc.MatchedStart, qc.MatchedEnd)
		} else {
			qc.DiffScope = DiffUnknown
		}
		vr.Checks = append(vr.Checks, qc)
	}
	if vr.OriginalVerdict == VerifyContested && verifiedCount == 0 {
		vr.EffectiveVerdict = VerifyInconclusive
		vr.Flags = appendUnique(vr.Flags, "contested_without_verified_counter_evidence")
	}
	if vr.OriginalVerdict == VerifyConfirmed && verifiedCount == 0 {
		vr.EffectiveVerdict = VerifyInconclusive
		vr.Flags = appendUnique(vr.Flags, "confirmed_without_verified_evidence")
	}
	return vr
}

func runDedupTask(ctx context.Context, bs *batchState, cfg RunConfig, surviving []ClaimRecord, primary ModelSpec, runner WorkerRunner) ([]DedupGroup, string, TokenUsage, error) {
	prompt := BuildDedupPrompt(surviving)
	schema := CompactSchema(DedupSchemaJSON)

	resp, usedModel, _, _, _, status, errMsg := runWithResilience(
		ctx, bs, cfg, "dedup", "dedup", primary, prompt, schema, runner,
		func(raw []byte) error {
			_, err := ValidateDedupOutput(raw)
			return err
		},
	)
	if status != StatusOK {
		return nil, usedModel.Canonical(), resp.Usage, fmt.Errorf("dedup %s: %s", status, errMsg)
	}
	out, err := ValidateDedupOutput(extractCandidateJSON(resp))
	if err != nil {
		return nil, usedModel.Canonical(), resp.Usage, err
	}
	return out.Groups, usedModel.Canonical(), resp.Usage, nil
}

// runWithResilience handles circuit-breaker model selection, budget checks,
// per-provider concurrency acquisition, fallback on a rate limit or setup error,
// and at most 1 bounded schema repair retry.
func runWithResilience(
	ctx context.Context,
	bs *batchState,
	cfg RunConfig,
	stage, sliceID string,
	primary ModelSpec,
	prompt, schema string,
	runner WorkerRunner,
	validate func([]byte) error,
) (resp WorkerResponse, usedModel ModelSpec, fallbackFrom, fallbackReason string, repaired bool, status string, errMsg string) {
	active, fbFrom, fbReason, ok := bs.chooseModel(primary)
	if !ok {
		why, _ := bs.spentReason(primary)
		return WorkerResponse{}, primary, "", "", false, why.status, why.msg
	}
	usedModel = active
	fallbackFrom = fbFrom
	fallbackReason = fbReason

	var totalUsage TokenUsage
	var totalToolCalls int

	invoke := func(m ModelSpec, p string) (WorkerResponse, string, error) {
		if bs.budgetExceeded() {
			return WorkerResponse{}, StatusBudgetSkipped, nil
		}
		if err := bs.acquire(ctx, m.CLI); err != nil {
			return WorkerResponse{}, statusFromCtxErr(err), err
		}
		defer bs.release(m.CLI)

		// Re-check circuit breaker and reserve budget share after acquiring semaphore.
		if why, spent := bs.spentReason(m); spent {
			return WorkerResponse{}, why.status, errors.New(why.msg)
		}
		share, exceeded, rerr := bs.reserveBudget(ctx, m.CLI)
		if rerr != nil {
			return WorkerResponse{}, statusFromCtxErr(rerr), rerr
		}
		if exceeded {
			return WorkerResponse{}, StatusBudgetSkipped, nil
		}
		actualCost, measured := 0.0, false
		defer func() {
			bs.reconcileBudget(m.CLI, share, actualCost, measured)
		}()

		callCtx, cancel := context.WithTimeout(ctx, cfg.SliceTimeout)
		defer cancel()

		r, err := runner.Run(callCtx, WorkerRequest{
			Stage:        stage,
			SliceID:      sliceID,
			Model:        m,
			Prompt:       p,
			SchemaJSON:   schema,
			WorkDir:      cfg.workDir(),
			Timeout:      cfg.SliceTimeout,
			MaxBudgetUSD: share,
		})
		kind := classifySpend(r, err)
		measured = kind == spendMeasured
		r.Usage, actualCost = bs.charge(kind, r.Usage, p, share)
		totalUsage.Add(r.Usage)
		totalToolCalls += r.ToolCalls
		if r.PlanLimit || r.RateLimited || r.ErrorKind == StatusRateLimited {
			if r.PlanLimit {
				bs.markSpent(m, StatusRateLimited, fmt.Sprintf("model %s rate-limited earlier in batch", m.Canonical()))
			}
			return r, StatusRateLimited, err
		}
		// A call that never launched, or was refused for how the CLI is set up.
		setup := r.NotStarted || r.ErrorKind == StatusSetupError
		if err != nil || setup {
			if errors.Is(ctx.Err(), context.Canceled) {
				return r, StatusCanceled, err
			}
			if errors.Is(callCtx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) || r.ErrorKind == StatusTimeout {
				return r, StatusTimeout, err
			}
			if setup {
				// Mark spent before defer bs.release(m.CLI) runs so queued
				// siblings see the circuit breaker as soon as they acquire
				// the provider slot, instead of retrying the broken model.
				if bs.fallback != nil {
					bs.markSpent(m, StatusSetupError, fmt.Sprintf("model %s could not start earlier in batch: %s", m.Canonical(), invokeFailure(StatusSetupError, err, m, cfg.BudgetUSD)))
				}
				return r, StatusSetupError, err
			}
			return r, StatusError, err
		}
		return r, StatusOK, nil
	}

	// failover is the model to retry on after m ended with st.
	failover := func(m ModelSpec, st string) (ModelSpec, bool) {
		if st != StatusRateLimited && st != StatusSetupError {
			return ModelSpec{}, false
		}
		return bs.fallbackFor(m, primary)
	}

	r, st, err := invoke(active, prompt)
	if fb, hasFB := failover(active, st); hasFB {
		usedModel = fb
		fallbackFrom = primary.Canonical()
		fallbackReason = st
		r, st, err = invoke(fb, prompt)
	}

	if st != StatusOK {
		r.Usage = totalUsage
		r.ToolCalls = totalToolCalls
		return r, usedModel, fallbackFrom, fallbackReason, false, st, invokeFailure(st, err, usedModel, cfg.BudgetUSD)
	}

	// Validate structured JSON output strictly; perform at most 1 repair retry.
	if verr := validate(extractCandidateJSON(r)); verr != nil {
		repairPrompt := BuildRepairPrompt(prompt, r.RawText, verr.Error(), schema)
		rr, rst, rerr := invoke(usedModel, repairPrompt)
		if fb, hasFB := failover(usedModel, rst); hasFB {
			usedModel = fb
			fallbackFrom = primary.Canonical()
			fallbackReason = rst
			rr, rst, rerr = invoke(fb, repairPrompt)
		}
		rr.Usage = totalUsage
		rr.ToolCalls = totalToolCalls
		if rst != StatusOK {
			msg := fmt.Sprintf("schema validation failed (%v); repair failed: %s", verr, invokeFailure(rst, rerr, usedModel, cfg.BudgetUSD))
			return rr, usedModel, fallbackFrom, fallbackReason, false, StatusSchemaError, msg
		}
		if verr2 := validate(extractCandidateJSON(rr)); verr2 != nil {
			return rr, usedModel, fallbackFrom, fallbackReason, false, StatusSchemaError, fmt.Sprintf("schema validation failed after repair: %v", verr2)
		}
		return rr, usedModel, fallbackFrom, fallbackReason, true, StatusOK, ""
	}

	r.Usage = totalUsage
	r.ToolCalls = totalToolCalls
	return r, usedModel, fallbackFrom, fallbackReason, false, StatusOK, ""
}

// invokeFailure says why an invoke ended with status st. A runner may report
// a rate or plan limit through the response alone, with a nil error, so the
// message never depends on err being set.
func invokeFailure(st string, err error, m ModelSpec, budgetUSD float64) string {
	if err != nil {
		return err.Error()
	}
	switch st {
	case StatusBudgetSkipped:
		return fmt.Sprintf("dispatch budget cap ($%.2f) reached", budgetUSD)
	case StatusRateLimited:
		return fmt.Sprintf("model %s hit a rate or plan limit", m.Canonical())
	case StatusSetupError:
		return fmt.Sprintf("model %s could not be used as set up", m.Canonical())
	}
	return st
}

func statusFromCtxErr(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return StatusTimeout
	}
	return StatusCanceled
}

var codeFenceRE = lazyre.New(`(?s)^\s*` + "```" + `(?:json)?\s*(.*?)\s*` + "```" + `\s*$`)

func extractCandidateJSON(resp WorkerResponse) []byte {
	if len(bytes.TrimSpace(resp.Structured)) > 0 {
		return bytes.TrimSpace(resp.Structured)
	}
	t := strings.TrimSpace(resp.RawText)
	if m := codeFenceRE.FindStringSubmatch(t); m != nil {
		t = strings.TrimSpace(m[1])
	}
	if len(t) > 0 && t[0] == '{' {
		return []byte(t)
	}
	return nil
}

// Strict JSON validators enforcing the exact schema contracts in types.go.

func decodeStrictObject(raw []byte, required []string) (map[string]json.RawMessage, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, errors.New("empty JSON response")
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("invalid JSON object: %w", err)
	}
	if m == nil {
		return nil, errors.New("expected JSON object, got null")
	}
	allowed := make(map[string]bool, len(required))
	for _, k := range required {
		allowed[k] = true
		if _, ok := m[k]; !ok {
			return nil, fmt.Errorf("missing required property %q", k)
		}
	}
	for k := range m {
		if !allowed[k] {
			return nil, fmt.Errorf("unexpected additional property %q", k)
		}
	}
	return m, nil
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func decodeStrictString(raw json.RawMessage, field string, requireNonEmpty bool) (string, error) {
	if isJSONNull(raw) {
		return "", fmt.Errorf("%s must be a string, not null", field)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("%s: %w", field, err)
	}
	if requireNonEmpty && strings.TrimSpace(s) == "" {
		return "", fmt.Errorf("%s must not be empty", field)
	}
	return s, nil
}

func decodeStrictInt(raw json.RawMessage, field string) (int, error) {
	if isJSONNull(raw) {
		return 0, fmt.Errorf("%s must be an integer, not null", field)
	}
	var n int
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, fmt.Errorf("%s: %w", field, err)
	}
	return n, nil
}

func validateEvidenceArray(raw json.RawMessage, field string) ([]Evidence, error) {
	if isJSONNull(raw) {
		return nil, fmt.Errorf("%s must be an array, not null", field)
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal(raw, &rawItems); err != nil {
		return nil, fmt.Errorf("%s: %w", field, err)
	}
	out := make([]Evidence, 0, len(rawItems))
	for i, item := range rawItems {
		em, err := decodeStrictObject(item, []string{"path", "start_line", "end_line", "quote"})
		if err != nil {
			return nil, fmt.Errorf("%s[%d]: %w", field, i, err)
		}
		p, err := decodeStrictString(em["path"], fmt.Sprintf("%s[%d].path", field, i), true)
		if err != nil {
			return nil, err
		}
		sl, err := decodeStrictInt(em["start_line"], fmt.Sprintf("%s[%d].start_line", field, i))
		if err != nil {
			return nil, err
		}
		el, err := decodeStrictInt(em["end_line"], fmt.Sprintf("%s[%d].end_line", field, i))
		if err != nil {
			return nil, err
		}
		q, err := decodeStrictString(em["quote"], fmt.Sprintf("%s[%d].quote", field, i), false)
		if err != nil {
			return nil, err
		}
		out = append(out, Evidence{
			Path:      p,
			StartLine: sl,
			EndLine:   el,
			Quote:     q,
		})
	}
	return out, nil
}

func validateStringArray(raw json.RawMessage, field string) ([]string, error) {
	if isJSONNull(raw) {
		return nil, fmt.Errorf("%s must be an array, not null", field)
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal(raw, &rawItems); err != nil {
		return nil, fmt.Errorf("%s: %w", field, err)
	}
	out := make([]string, 0, len(rawItems))
	for i, item := range rawItems {
		s, err := decodeStrictString(item, fmt.Sprintf("%s[%d]", field, i), false)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// ValidateLeafOutput strictly validates a Stage 1 leaf JSON response.
func ValidateLeafOutput(raw []byte) (*LeafOutput, error) {
	m, err := decodeStrictObject(raw, []string{"verdict", "summary", "checked", "claims", "leads", "not_checked"})
	if err != nil {
		return nil, err
	}
	verdict, err := decodeStrictString(m["verdict"], "verdict", true)
	if err != nil {
		return nil, err
	}
	switch verdict {
	case VerdictClean, VerdictFinding, VerdictUnverified:
	default:
		return nil, fmt.Errorf("invalid verdict %q (want CLEAN, FINDING, or UNVERIFIED)", verdict)
	}
	summary, err := decodeStrictString(m["summary"], "summary", true)
	if err != nil {
		return nil, err
	}
	checked, err := validateEvidenceArray(m["checked"], "checked")
	if err != nil {
		return nil, err
	}
	leads, err := validateStringArray(m["leads"], "leads")
	if err != nil {
		return nil, err
	}
	notChecked, err := validateStringArray(m["not_checked"], "not_checked")
	if err != nil {
		return nil, err
	}
	if isJSONNull(m["claims"]) {
		return nil, errors.New("claims must be an array, not null")
	}
	var rawClaims []json.RawMessage
	if err := json.Unmarshal(m["claims"], &rawClaims); err != nil {
		return nil, fmt.Errorf("claims: %w", err)
	}
	if verdict == VerdictClean && len(rawClaims) > 0 {
		return nil, fmt.Errorf("verdict CLEAN is inconsistent with %d non-empty claims (use FINDING when reporting claims)", len(rawClaims))
	}
	claims := make([]LeafClaim, 0, len(rawClaims))
	for i, rc := range rawClaims {
		cm, err := decodeStrictObject(rc, []string{"statement", "severity", "scenario", "evidence"})
		if err != nil {
			return nil, fmt.Errorf("claims[%d]: %w", i, err)
		}
		stmt, err := decodeStrictString(cm["statement"], fmt.Sprintf("claims[%d].statement", i), true)
		if err != nil {
			return nil, err
		}
		var sev *string
		if !isJSONNull(cm["severity"]) {
			sv, err := decodeStrictString(cm["severity"], fmt.Sprintf("claims[%d].severity", i), true)
			if err != nil {
				return nil, err
			}
			switch sv {
			case "critical", "high", "medium", "low", "info":
			default:
				return nil, fmt.Errorf("claims[%d].severity: invalid value %q", i, sv)
			}
			sev = &sv
		}
		var scen *string
		if !isJSONNull(cm["scenario"]) {
			sc, err := decodeStrictString(cm["scenario"], fmt.Sprintf("claims[%d].scenario", i), false)
			if err != nil {
				return nil, err
			}
			scen = &sc
		}
		evs, err := validateEvidenceArray(cm["evidence"], fmt.Sprintf("claims[%d].evidence", i))
		if err != nil {
			return nil, err
		}
		claims = append(claims, LeafClaim{
			Statement: stmt,
			Severity:  sev,
			Scenario:  scen,
			Evidence:  evs,
		})
	}
	return &LeafOutput{
		Verdict:    verdict,
		Summary:    summary,
		Checked:    checked,
		Claims:     claims,
		Leads:      leads,
		NotChecked: notChecked,
	}, nil
}

// ValidateVerifyOutput strictly validates a Stage 3 verifier JSON response.
func ValidateVerifyOutput(raw []byte) (*VerifyOutput, error) {
	m, err := decodeStrictObject(raw, []string{"verdict", "reason", "evidence"})
	if err != nil {
		return nil, err
	}
	verdict, err := decodeStrictString(m["verdict"], "verdict", true)
	if err != nil {
		return nil, err
	}
	switch verdict {
	case VerifyConfirmed, VerifyContested, VerifyInconclusive:
	default:
		return nil, fmt.Errorf("invalid verifier verdict %q (want CONFIRMED, CONTESTED, or INCONCLUSIVE)", verdict)
	}
	reason, err := decodeStrictString(m["reason"], "reason", true)
	if err != nil {
		return nil, err
	}
	evs, err := validateEvidenceArray(m["evidence"], "evidence")
	if err != nil {
		return nil, err
	}
	return &VerifyOutput{
		Verdict:  verdict,
		Reason:   reason,
		Evidence: evs,
	}, nil
}

// ValidateDedupOutput strictly validates a Stage 4 dedup JSON response.
func ValidateDedupOutput(raw []byte) (*DedupOutput, error) {
	m, err := decodeStrictObject(raw, []string{"groups"})
	if err != nil {
		return nil, err
	}
	if isJSONNull(m["groups"]) {
		return nil, errors.New("groups must be an array, not null")
	}
	var rawGroups []json.RawMessage
	if err := json.Unmarshal(m["groups"], &rawGroups); err != nil {
		return nil, fmt.Errorf("groups: %w", err)
	}
	groups := make([]DedupGroup, 0, len(rawGroups))
	for i, rg := range rawGroups {
		gm, err := decodeStrictObject(rg, []string{"title", "claim_ids", "scenario", "note"})
		if err != nil {
			return nil, fmt.Errorf("groups[%d]: %w", i, err)
		}
		title, err := decodeStrictString(gm["title"], fmt.Sprintf("groups[%d].title", i), true)
		if err != nil {
			return nil, err
		}
		scenario, err := decodeStrictString(gm["scenario"], fmt.Sprintf("groups[%d].scenario", i), false)
		if err != nil {
			return nil, err
		}
		ids, err := validateStringArray(gm["claim_ids"], fmt.Sprintf("groups[%d].claim_ids", i))
		if err != nil {
			return nil, err
		}
		var note *string
		if !isJSONNull(gm["note"]) {
			n, err := decodeStrictString(gm["note"], fmt.Sprintf("groups[%d].note", i), false)
			if err != nil {
				return nil, err
			}
			note = &n
		}
		groups = append(groups, DedupGroup{
			Title:    title,
			ClaimIDs: ids,
			Scenario: scenario,
			Note:     note,
		})
	}
	return &DedupOutput{Groups: groups}, nil
}

// NormalizeDedupGroups enforces the exact-partition invariant over surviving
// claims:
//   - strips unknown claim_ids
//   - collapses duplicate claim_ids within and across groups (first wins)
//   - drops empty groups
//   - restores any omitted input claim_id as a singleton group (Restored: true)
//   - computes Severity in code as max(member.Severity) (default "medium")
//   - sorts groups by severity descending (preserving order on ties)
func NormalizeDedupGroups(raw []DedupGroup, surviving []ClaimRecord) []DedupGroup {
	byID := make(map[string]ClaimRecord, len(surviving))
	for _, cl := range surviving {
		byID[cl.ID] = cl
	}
	seen := make(map[string]bool, len(surviving))
	out := make([]DedupGroup, 0, len(raw))

	for _, g := range raw {
		var ids []string
		for _, id := range g.ClaimIDs {
			if _, ok := byID[id]; !ok || seen[id] {
				continue
			}
			seen[id] = true
			ids = append(ids, id)
		}
		if len(ids) == 0 {
			continue
		}
		maxSev := "info"
		hasSev := false
		for _, id := range ids {
			sev := normalizeSeverity(byID[id].Severity)
			if !hasSev || severityRank(sev) > severityRank(maxSev) {
				maxSev = sev
				hasSev = true
			}
		}
		if !hasSev {
			maxSev = "medium"
		}
		title := strings.TrimSpace(g.Title)
		if title == "" {
			title = byID[ids[0]].Statement
		}
		scenario := strings.TrimSpace(g.Scenario)
		if scenario == "" {
			scenario = byID[ids[0]].Scenario
		}
		out = append(out, DedupGroup{
			Title:    title,
			ClaimIDs: ids,
			Scenario: scenario,
			Note:     g.Note,
			Severity: maxSev,
		})
	}

	for _, cl := range surviving {
		if seen[cl.ID] {
			continue
		}
		out = append(out, DedupGroup{
			Title:    cl.Statement,
			ClaimIDs: []string{cl.ID},
			Scenario: cl.Scenario,
			Severity: normalizeSeverity(cl.Severity),
			Restored: true,
		})
	}

	sort.SliceStable(out, func(i, j int) bool {
		return severityRank(out[i].Severity) > severityRank(out[j].Severity)
	})
	return out
}

func normalizeSeverity(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "critical":
		return "critical"
	case "high":
		return "high"
	case "medium":
		return "medium"
	case "low":
		return "low"
	case "info":
		return "info"
	default:
		return "medium"
	}
}

func severityRank(s string) int {
	switch normalizeSeverity(s) {
	case "critical":
		return 5
	case "high":
		return 4
	case "medium":
		return 3
	case "low":
		return 2
	case "info":
		return 1
	default:
		return 3
	}
}
