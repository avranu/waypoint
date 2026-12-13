package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/lazyre"
	"git.jmann.me/claude/waypoint/internal/scout"
)

var scoutCmd = &command{
	name:    "scout",
	group:   "Code and CI",
	args:    "[MANIFEST.json | -]",
	summary: "run parallel read-only scouts with deterministic evidence verification",
	about: `Runs a manifest of bounded read-only scout probes across cheap models,
verifies every cited code quote deterministically, optionally verifies and
deduplicates findings, and saves a reusable evidence bundle.`,
	examples: []string{
		"wp scout manifest.json",
		"wp scout - --models haiku,deepseek --verify",
		"wp scout ls",
		"wp scout show 20261213-203000-abc123 --slice auth",
		"wp scout check 20261213-203000-abc123",
	},
	run:  cmdScoutRun,
	subs: []*command{scoutShowCmd, scoutLsCmd, scoutCheckCmd},
}

var scoutShowCmd = &command{
	name:     "show",
	args:     "ID",
	summary:  "display a saved scout report or one slice",
	examples: []string{"wp scout show ID", "wp scout show ID --slice s1 --raw"},
	run:      cmdScoutShow,
}

var scoutLsCmd = &command{
	name:     "ls",
	aliases:  []string{"list"},
	summary:  "list recent scout bundles",
	examples: []string{"wp scout ls", "wp scout ls --all --limit 20"},
	run:      cmdScoutLs,
}

var scoutCheckCmd = &command{
	name:     "check",
	args:     "ID",
	summary:  "re-verify cited quotes and check bundle staleness",
	examples: []string{"wp scout check ID", "wp scout check ID --json"},
	run:      cmdScoutCheck,
}

func cmdScoutRun(c *cli, args []string) error {
	fs := c.flags()
	modelsFlag := fs.String("models", "", "comma-separated cheap scout models (default claude/haiku)")
	fallbackFlag := fs.String("fallback", "", "optional cross-model fallback on rate/plan limits")
	verifyFlag := fs.Bool("verify", false, "run Stage 3 anti-sycophancy verification on verified findings")
	verifyModelFlag := fs.String("verify-model", "", "cheap model for Stage 3 verification")
	dedupFlag := fs.Bool("dedup", false, "force Stage 4 exact-partition deduplication")
	noDedupFlag := fs.Bool("no-dedup", false, "disable automatic Stage 4 deduplication")
	dedupModelFlag := fs.String("dedup-model", "", "cheap model for Stage 4 deduplication")
	dedupThreshold := fs.Int("dedup-threshold", scout.DefaultDedupThreshold, "auto-dedup threshold on surviving findings")
	parallel := fs.Int("parallel", 0, "override per-provider concurrency cap (0 = provider defaults)")
	timeout := fs.Duration("timeout", scout.DefaultSliceTimeout, "per-slice timeout")
	batchTimeout := fs.Duration("batch-timeout", scout.DefaultBatchTimeout, "overall batch timeout")
	maxSlices := fs.Int("max-slices", scout.DefaultMaxSlices, "hard cap on total slice×model runs")
	budget := fs.Float64("budget", scout.DefaultBudgetUSD, "soft dispatch budget cap in USD")
	baseRef := fs.String("base", "", "git base ref for merge-base diff-scope tagging")
	noConfine := fs.Bool("no-confine", false, "allow CLIs that cannot be confined to the checkout (e.g. codex)")
	dryRun := fs.Bool("dry-run", false, "validate manifest, models, and CLI availability without running models")

	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return c.usage("manifest path (or '-' for stdin) is required")
	}

	manifestRaw, err := readBody(pos[0])
	if err != nil {
		return fmt.Errorf("read manifest: %w", err)
	}
	var manifest scout.Manifest
	if err := json.Unmarshal([]byte(manifestRaw), &manifest); err != nil {
		return fmt.Errorf("parse manifest JSON: %w", err)
	}

	rawModels := splitCommaList(*modelsFlag)
	if len(rawModels) == 0 {
		rawModels = manifest.Models
	}
	if len(rawModels) == 0 {
		rawModels = []string{"claude/haiku"}
	}
	models, err := scout.ParseModelSpecs(rawModels)
	if err != nil {
		return err
	}

	var fallback *scout.ModelSpec
	fallbackRaw := strings.TrimSpace(*fallbackFlag)
	if fallbackRaw == "" {
		fallbackRaw = strings.TrimSpace(manifest.Fallback)
	}
	if fallbackRaw != "" {
		fb, err := scout.ParseModelSpec(fallbackRaw)
		if err != nil {
			return fmt.Errorf("invalid --fallback: %w", err)
		}
		fallback = &fb
	}

	verifyEnabled := *verifyFlag
	verifyModelRaw := strings.TrimSpace(*verifyModelFlag)
	if manifest.Verify != nil {
		if !verifyEnabled && manifest.Verify.Enabled {
			verifyEnabled = true
		}
		if verifyModelRaw == "" {
			verifyModelRaw = strings.TrimSpace(manifest.Verify.Model)
		}
	}
	if verifyModelRaw != "" {
		verifyEnabled = true
	}
	var verifyModel *scout.ModelSpec
	if verifyModelRaw != "" {
		vm, err := scout.ParseModelSpec(verifyModelRaw)
		if err != nil {
			return fmt.Errorf("invalid --verify-model: %w", err)
		}
		verifyModel = &vm
	}

	dedupEnabled := *dedupFlag
	noDedup := *noDedupFlag
	dedupModelRaw := strings.TrimSpace(*dedupModelFlag)
	threshold := *dedupThreshold
	if manifest.Dedup != nil {
		if !dedupEnabled && manifest.Dedup.Enabled {
			dedupEnabled = true
		}
		if !noDedup && manifest.Dedup.NoDedup {
			noDedup = true
		}
		if dedupModelRaw == "" {
			dedupModelRaw = strings.TrimSpace(manifest.Dedup.Model)
		}
		if threshold == scout.DefaultDedupThreshold && manifest.Dedup.Threshold > 0 {
			threshold = manifest.Dedup.Threshold
		}
	}
	var dedupModel *scout.ModelSpec
	if dedupModelRaw != "" {
		dm, err := scout.ParseModelSpec(dedupModelRaw)
		if err != nil {
			return fmt.Errorf("invalid --dedup-model: %w", err)
		}
		dedupModel = &dm
	}

	if err := scout.ValidateManifest(&manifest, models, *maxSlices); err != nil {
		return err
	}

	confine := !*noConfine
	allModels := append([]scout.ModelSpec{}, models...)
	for _, s := range manifest.Slices {
		sm, serr := scout.SliceModels(s, models)
		if serr != nil {
			return serr
		}
		allModels = append(allModels, sm...)
	}
	if fallback != nil {
		allModels = append(allModels, *fallback)
	}
	if verifyModel != nil {
		allModels = append(allModels, *verifyModel)
	}
	if dedupModel != nil {
		allModels = append(allModels, *dedupModel)
	}
	if err := checkScoutConfinement(allModels, confine); err != nil {
		return err
	}

	repoRoot, repoSlug := scoutRepoContext()

	if *dryRun {
		return c.emitScoutDryRun(manifest, models, fallback, verifyEnabled, verifyModel, dedupEnabled, noDedup, dedupModel, threshold, repoRoot, repoSlug, confine)
	}

	if p := c.activePause(); p != nil {
		msg := "sessions are paused"
		if strings.TrimSpace(p.Note) != "" {
			msg += ": " + strings.TrimSpace(p.Note)
		} else if strings.TrimSpace(p.Spec) != "" {
			msg += " (" + strings.TrimSpace(p.Spec) + ")"
		}
		return errors.New(msg)
	}

	storeRoot, err := scout.DefaultStoreDir()
	if err != nil {
		return err
	}
	store := scout.NewStore(storeRoot)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	runner := newCLIScoutRunner(c, confine)
	cfg := scout.RunConfig{
		RepoRoot:       repoRoot,
		RepoSlug:       repoSlug,
		Models:         models,
		Fallback:       fallback,
		Verify:         verifyEnabled,
		VerifyModel:    verifyModel,
		Dedup:          dedupEnabled,
		NoDedup:        noDedup,
		DedupModel:     dedupModel,
		DedupThreshold: threshold,
		Parallel:       *parallel,
		SliceTimeout:   *timeout,
		BatchTimeout:   *batchTimeout,
		MaxSlices:      *maxSlices,
		BudgetUSD:      *budget,
		BaseRef:        strings.TrimSpace(*baseRef),
	}

	bundle, err := scout.Run(ctx, cfg, manifest, runner, store)
	if err != nil {
		return err
	}
	if c.asJSON {
		raw, merr := json.Marshal(bundle)
		if merr != nil {
			return merr
		}
		return c.emit(raw, nil)
	}
	c.print(scout.RenderMarkdown(bundle))
	return nil
}

func (c *cli) emitScoutDryRun(
	manifest scout.Manifest,
	models []scout.ModelSpec,
	fallback *scout.ModelSpec,
	verify bool,
	verifyModel *scout.ModelSpec,
	dedup, noDedup bool,
	dedupModel *scout.ModelSpec,
	dedupThreshold int,
	repoRoot, repoSlug string,
	confine bool,
) error {
	cliStatus := map[string]string{}
	var missing []string
	checkModel := func(m scout.ModelSpec) {
		if _, done := cliStatus[m.CLI]; done {
			return
		}
		bin, ok := cliBinaries[m.CLI]
		if !ok {
			cliStatus[m.CLI] = "unknown"
			missing = append(missing, m.CLI)
			return
		}
		p, err := exec.LookPath(bin)
		if err != nil {
			cliStatus[m.CLI] = "missing"
			missing = append(missing, fmt.Sprintf("%s (%s)", m.CLI, bin))
			return
		}
		cliStatus[m.CLI] = p
	}
	totalRuns := 0
	for _, s := range manifest.Slices {
		sm, _ := scout.SliceModels(s, models)
		totalRuns += len(sm)
		for _, m := range sm {
			checkModel(m)
		}
	}
	for _, m := range models {
		checkModel(m)
	}
	if fallback != nil {
		checkModel(*fallback)
	}
	if verifyModel != nil {
		checkModel(*verifyModel)
	}
	if dedupModel != nil {
		checkModel(*dedupModel)
	}

	modelNames := make([]string, len(models))
	for i, m := range models {
		modelNames[i] = m.Canonical()
	}
	payload := map[string]any{
		"dry_run":         true,
		"repo_root":       repoRoot,
		"repo_slug":       repoSlug,
		"slices":          len(manifest.Slices),
		"models":          modelNames,
		"total_runs":      totalRuns,
		"confine":         confine,
		"verify":          verify,
		"dedup":           dedup,
		"no_dedup":        noDedup,
		"dedup_threshold": dedupThreshold,
		"clis":            cliStatus,
	}
	if fallback != nil {
		payload["fallback"] = fallback.Canonical()
	}
	if len(missing) > 0 {
		payload["missing_clis"] = missing
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if c.asJSON {
		if err := c.emit(raw, nil); err != nil {
			return err
		}
	} else {
		fmt.Fprintf(c.out, "Scout dry run: %d slices, %d total runs\n", len(manifest.Slices), totalRuns)
		fmt.Fprintf(c.out, "Repo: %s (%s)\n", repoSlug, repoRoot)
		fmt.Fprintf(c.out, "Models: %s\n", strings.Join(modelNames, ", "))
		if fallback != nil {
			fmt.Fprintf(c.out, "Fallback: %s\n", fallback.Canonical())
		}
		fmt.Fprintf(c.out, "Confine: %v | Verify: %v | Dedup: %v (no-dedup=%v, threshold=%d)\n", confine, verify, dedup, noDedup, dedupThreshold)
		for cliName, loc := range cliStatus {
			fmt.Fprintf(c.out, "  CLI %-12s %s\n", cliName+":", loc)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required CLI binaries: %s", strings.Join(missing, ", "))
	}
	return nil
}

func cmdScoutShow(c *cli, args []string) error {
	fs := c.flags()
	sliceID := fs.String("slice", "", "show only results for this slice ID")
	raw := fs.Bool("raw", false, "show raw JSON or raw worker output")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return c.usage("bundle ID is required")
	}
	storeRoot, err := scout.DefaultStoreDir()
	if err != nil {
		return err
	}
	store := scout.NewStore(storeRoot)
	id := pos[0]

	if strings.TrimSpace(*sliceID) != "" {
		b, err := store.LoadBundle(id)
		if err != nil {
			return err
		}
		var matches []scout.SliceResult
		for _, sr := range b.Slices {
			if sr.SliceID == *sliceID {
				matches = append(matches, sr)
			}
		}
		if len(matches) == 0 {
			return fmt.Errorf("slice %q not found in bundle %s", *sliceID, id)
		}
		if c.asJSON || *raw {
			if c.asJSON {
				data, err := json.Marshal(matches)
				if err != nil {
					return err
				}
				return c.emit(data, nil)
			}
			for _, sr := range matches {
				fmt.Fprintf(c.out, "=== slice %s (%s) status=%s ===\n", sr.SliceID, sr.Model, sr.Status)
				if sr.RawText != "" {
					c.println(sr.RawText)
				} else if sr.Output != nil {
					data, _ := json.MarshalIndent(sr.Output, "", "  ")
					c.println(string(data))
				}
			}
			return nil
		}
		for _, sr := range matches {
			fmt.Fprintf(c.out, "Slice: %s | Model: %s | Status: %s | Verdict: %s", sr.SliceID, sr.Model, sr.Status, sr.EffectiveVerdict)
			if sr.OriginalVerdict != "" && sr.OriginalVerdict != sr.EffectiveVerdict {
				fmt.Fprintf(c.out, " (original: %s)", sr.OriginalVerdict)
			}
			c.println()
			if len(sr.Flags) > 0 {
				fmt.Fprintf(c.out, "Flags: %s\n", strings.Join(sr.Flags, ", "))
			}
			if sr.Error != "" {
				fmt.Fprintf(c.out, "Error: %s\n", sr.Error)
			}
			if sr.Output != nil {
				fmt.Fprintf(c.out, "Summary: %s\n", sr.Output.Summary)
				if len(sr.CheckedChecks) > 0 {
					c.println("Checked:")
					for _, qc := range sr.CheckedChecks {
						fmt.Fprintf(c.out, "  - %s:%d-%d [%s] %s\n", qc.Evidence.Path, qc.Evidence.StartLine, qc.Evidence.EndLine, qc.Status, qc.Evidence.Quote)
					}
				}
				if len(sr.Output.Claims) > 0 {
					c.println("Claims:")
					for _, cl := range sr.Output.Claims {
						fmt.Fprintf(c.out, "  - %s\n", cl.Statement)
					}
				}
			}
		}
		return nil
	}

	if c.asJSON {
		b, err := store.LoadBundle(id)
		if err != nil {
			return err
		}
		data, err := json.Marshal(b)
		if err != nil {
			return err
		}
		return c.emit(data, nil)
	}
	if *raw {
		b, err := store.LoadBundle(id)
		if err != nil {
			return err
		}
		data, err := json.MarshalIndent(b, "", "  ")
		if err != nil {
			return err
		}
		c.println(string(data))
		return nil
	}
	rep, err := store.LoadReport(id)
	if err != nil {
		return err
	}
	c.print(rep)
	return nil
}

func cmdScoutLs(c *cli, args []string) error {
	fs := c.flags()
	limit := fs.Int("limit", 20, "maximum number of bundles to list")
	all := fs.Bool("all", false, "list bundles across all repositories")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	storeRoot, err := scout.DefaultStoreDir()
	if err != nil {
		return err
	}
	store := scout.NewStore(storeRoot)
	_, repoSlug := scoutRepoContext()
	metas, err := store.List(repoSlug, *all, *limit)
	if err != nil {
		return err
	}
	if c.asJSON {
		if metas == nil {
			metas = []scout.BundleMeta{}
		}
		data, err := json.Marshal(metas)
		if err != nil {
			return err
		}
		return c.emit(data, nil)
	}
	if len(metas) == 0 {
		c.println("No scout bundles found.")
		return nil
	}
	for _, m := range metas {
		head := m.HeadSHA
		if len(head) > 10 {
			head = head[:10]
		}
		if head == "" {
			head = "-"
		}
		partial := ""
		if m.Partial {
			partial = " [partial]"
		}
		fmt.Fprintf(c.out, "%-28s  %s  %-24s  %s  $%.4f%s\n",
			m.ID, m.CreatedAt.UTC().Format("2006-01-02 15:04"), m.RepoSlug, head, m.TotalUsage.CostUSD, partial)
	}
	return nil
}

func cmdScoutCheck(c *cli, args []string) error {
	fs := c.flags()
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return c.usage("bundle ID is required")
	}
	storeRoot, err := scout.DefaultStoreDir()
	if err != nil {
		return err
	}
	store := scout.NewStore(storeRoot)
	b, err := store.LoadBundle(pos[0])
	if err != nil {
		return err
	}
	rep, err := scout.CheckBundle(context.Background(), b)
	if err != nil {
		return err
	}
	if c.asJSON {
		data, err := json.Marshal(rep)
		if err != nil {
			return err
		}
		return c.emit(data, nil)
	}
	state := "FRESH"
	if rep.Stale {
		state = "STALE"
	}
	fmt.Fprintf(c.out, "Bundle %s: %s (reverified quotes: %d, broken: %d, changed files: %d)\n",
		rep.BundleID, state, rep.ReverifiedQuotes, len(rep.BrokenQuotes), len(rep.ChangedFiles))
	if rep.HeadChanged {
		fmt.Fprintf(c.out, "  HEAD changed: %s -> %s\n", scoutShortSHA(rep.BundleHeadSHA), scoutShortSHA(rep.CurrentHeadSHA))
	}
	if rep.DirtyChanged {
		fmt.Fprintf(c.out, "  Worktree dirty state changed\n")
	}
	for _, f := range rep.ChangedFiles {
		fmt.Fprintf(c.out, "  File %-10s %s\n", f.Status+":", f.Path)
	}
	for _, bq := range rep.BrokenQuotes {
		fmt.Fprintf(c.out, "  Quote broken (%s): %s:%d-%d -> %s (%s)\n",
			bq.Source, bq.Check.Evidence.Path, bq.Check.Evidence.StartLine, bq.Check.Evidence.EndLine, bq.Check.Status, bq.Check.Reason)
	}
	return nil
}

func scoutShortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	if s == "" {
		return "(none)"
	}
	return s
}

func splitCommaList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func scoutRepoContext() (repoRoot, repoSlug string) {
	cwd, _ := os.Getwd()
	repoRoot = cwd
	if out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output(); err == nil {
		if top := strings.TrimSpace(string(out)); top != "" {
			repoRoot = top
		}
	}
	if abs, err := filepath.Abs(repoRoot); err == nil {
		repoRoot = abs
	}
	if slug, _ := gitRepoHere(); slug != "" {
		repoSlug = slug
	} else {
		repoSlug = repoRoot
	}
	return repoRoot, repoSlug
}

func checkScoutConfinement(models []scout.ModelSpec, confine bool) error {
	if !confine {
		return nil
	}
	checked := map[string]bool{}
	for _, m := range models {
		if checked[m.CLI] {
			continue
		}
		checked[m.CLI] = true
		if confinedCLIs[m.CLI] {
			continue
		}
		if m.CLI == "antigravity" {
			if err := agyReadGuard(); err != nil {
				return fmt.Errorf("antigravity cannot run confined scout jobs: %w", err)
			}
			continue
		}
		return fmt.Errorf("CLI %q cannot be confined to the checkout; use claude, opencode, or antigravity (with wp hooks), or pass --no-confine", m.CLI)
	}
	return nil
}

// cliScoutRunner executes scout WorkerRequests using Waypoint's existing
// read-only CLI drivers from runner_drivers.go.
type cliScoutRunner struct {
	c       *cli
	confine bool
	prices  []burnPrice
	proc    *runnerProc
}

func newCLIScoutRunner(c *cli, confine bool) *cliScoutRunner {
	return &cliScoutRunner{
		c:       c,
		confine: confine,
		prices:  c.loadBurnPrices(false),
		proc:    &runnerProc{c: c},
	}
}

func (r *cliScoutRunner) Run(ctx context.Context, req scout.WorkerRequest) (scout.WorkerResponse, error) {
	bin, ok := cliBinaries[req.Model.CLI]
	if !ok {
		return scout.WorkerResponse{}, fmt.Errorf("unknown scout CLI %q", req.Model.CLI)
	}
	binPath, err := exec.LookPath(bin)
	if err != nil {
		return scout.WorkerResponse{}, fmt.Errorf("scout CLI %q (%s) not found on PATH: %w", req.Model.CLI, bin, err)
	}

	job := agentJob{
		CLI:          req.Model.CLI,
		Model:        req.Model.Model,
		Prompt:       req.Prompt,
		ReadOnly:     true,
		Permission:   "read",
		JSONSchema:   req.SchemaJSON,
		Confine:      r.confine,
		MaxBudgetUSD: req.MaxBudgetUSD,
	}

	var schemaTmp string
	if (req.Model.CLI == "antigravity" || req.Model.CLI == "codex") && req.SchemaJSON != "" {
		f, terr := os.CreateTemp("", "wp-scout-schema-*.json")
		if terr != nil {
			return scout.WorkerResponse{}, fmt.Errorf("create temp schema file: %w", terr)
		}
		schemaTmp = f.Name()
		_ = f.Close()
		defer func() { _ = os.Remove(schemaTmp) }()
		job.SchemaFile = schemaTmp
	}

	var drv *cliDriver
	switch req.Model.CLI {
	case "claude":
		drv, err = claudeDriver(job, job.Prompt, req.WorkDir)
	case "opencode":
		drv = r.proc.opencodeDriver(ctx, job, job.Prompt, binPath, req.WorkDir)
	case "antigravity":
		drv, err = antigravityDriver(job, job.Prompt, req.WorkDir)
	case "codex":
		if r.confine {
			return scout.WorkerResponse{}, errors.New("codex cannot be confined to the checkout; pass --no-confine to allow it")
		}
		drv, err = codexDriver(job, job.Prompt, req.WorkDir)
	default:
		return scout.WorkerResponse{}, fmt.Errorf("unsupported scout CLI %q", req.Model.CLI)
	}
	if err != nil {
		return scout.WorkerResponse{}, err
	}

	drvEnv := make(map[string]string, len(drv.env)+2)
	maps.Copy(drvEnv, drv.env)
	drvEnv[runnerJobEnv] = "1"
	drvEnv[runnerReadJobEnv] = "1"

	runCtx, stop := context.WithCancelCause(ctx)
	defer stop(nil)

	cmd := procCommand(runCtx, binPath, drv.args...)
	cmd.Dir = req.WorkDir
	cmd.Env = jobEnv(os.Environ(), drvEnv, drv.keepKeys)
	if drv.stdin != "" {
		cmd.Stdin = strings.NewReader(drv.stdin)
	}

	sink := newLogSink()
	var stdout bytes.Buffer
	var stderrTail tailBuffer
	if drv.isStream {
		lw := &lineWriter{fn: func(l []byte) { drv.line(l, sink) }}
		cmd.Stdout = lw
		defer lw.flush()
	} else {
		cmd.Stdout = &stdout
	}
	cmd.Stderr = &stderrTail
	var errLines *lineWriter
	if drv.errLine != nil {
		errLines = &lineWriter{fn: func(l []byte) {
			if e := drv.errLine(l); e != nil {
				stop(e)
			}
		}}
		cmd.Stderr = io.MultiWriter(&stderrTail, errLines)
	}

	runErr := runIsolatedProc(runCtx, cmd)
	if lw, ok := cmd.Stdout.(*lineWriter); ok {
		lw.flush()
	}
	if errLines != nil {
		errLines.flush()
	}

	if ctx.Err() != nil {
		kind := scout.StatusCanceled
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			kind = scout.StatusTimeout
		}
		return scout.WorkerResponse{ToolCalls: drv.calls.Total(), ErrorKind: kind}, ctx.Err()
	}

	if cause := context.Cause(runCtx); cause != nil && !errors.Is(cause, context.Canceled) {
		rl := isScoutRateLimit(cause.Error()+"\n"+stderrTail.String(), cause)
		resp := scout.WorkerResponse{
			ToolCalls:   drv.calls.Total(),
			RateLimited: rl,
		}
		if rl {
			resp.ErrorKind = scout.StatusRateLimited
		}
		return resp, cause
	}

	answer, structured, tokens, ferr := drv.finish(stdout.Bytes())
	usage := scoutUsageFromTokens(tokens, req.Model.Model, r.prices)

	resp := scout.WorkerResponse{
		RawText:    answer,
		Structured: structured,
		Usage:      usage,
		ToolCalls:  drv.calls.Total(),
	}

	if ferr != nil {
		combined := ferr.Error() + "\n" + answer + "\n" + stderrTail.String()
		if isScoutRateLimit(combined, nil) {
			resp.RateLimited = true
			resp.ErrorKind = scout.StatusRateLimited
		}
		if runErr != nil && stderrTail.String() != "" {
			ferr = fmt.Errorf("%v (%s)", ferr, excerpt(stderrTail.String(), 200))
		}
		return resp, ferr
	}

	if runErr != nil && len(structured) == 0 && strings.TrimSpace(answer) == "" {
		combined := runErr.Error() + "\n" + stderrTail.String()
		if isScoutRateLimit(combined, nil) {
			resp.RateLimited = true
			resp.ErrorKind = scout.StatusRateLimited
		}
		return resp, fmt.Errorf("%s exited with error: %w (%s)", bin, runErr, excerpt(stderrTail.String(), 200))
	}

	return resp, nil
}

func scoutUsageFromTokens(tokens tokenUse, model string, prices []burnPrice) scout.TokenUsage {
	u := scout.TokenUsage{
		Input:     tokens.Input,
		Output:    tokens.Output,
		CacheRead: tokens.CacheRead,
		CostUSD:   tokens.CostUSD,
	}
	if u.CostUSD == 0 && (u.Input > 0 || u.Output > 0 || u.CacheRead > 0) {
		p := burnPriceFor(prices, model)
		u.CostUSD = float64(u.Input)*p.Input/1e6 +
			float64(u.Output)*p.Output/1e6 +
			float64(u.CacheRead)*p.CacheRead/1e6
		u.Estimated = true
	}
	return u
}

var scoutHTTP429RE = lazyre.New(`(?i)\b(?:http|status|error|code)\b[^\n\d]{0,16}\b429\b|\b429\s+too\s+many\s+requests\b`)

func isScoutRateLimit(text string, cause error) bool {
	if cause != nil {
		if core.PlanLimitText(cause.Error()) || strings.Contains(strings.ToLower(cause.Error()), "usage limit") || strings.Contains(strings.ToLower(cause.Error()), "quota") {
			return true
		}
	}
	if core.PlanLimitText(text) || scoutHTTP429RE.MatchString(text) {
		return true
	}
	low := strings.ToLower(text)
	for _, w := range []string{"too many requests", "rate limit", "rate_limit", "free usage limit", "usage limit reached", "quota exceeded", "out of usage", "credit balance", "insufficient credits", "spend limit"} {
		if strings.Contains(low, w) {
			return true
		}
	}
	for _, line := range strings.Split(text, "\n") {
		if opencodeOutOfUsage([]byte(line)) != nil {
			return true
		}
	}
	return false
}
