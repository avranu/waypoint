package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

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
deduplicates findings, and saves a reusable evidence bundle.

With neither --models nor the manifest's models, the Waypoint server picks the
scout model and a fallback on another CLI from those this machine can run.
When it can't be asked, a recent answer is reused, else openllms/free, else
claude/haiku.`,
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
	modelsFlag := fs.String("models", "", "comma-separated cheap scout `MODELS` (default: picked by the server)")
	fallbackFlag := fs.String("fallback", "", "cross-model fallback `MODEL` on rate or plan limits and setup errors")
	verifyFlag := fs.Bool("verify", false, "run Stage 3 anti-sycophancy verification on verified findings")
	noVerifyFlag := fs.Bool("no-verify", false, "disable Stage 3 verification even if enabled in manifest")
	verifyModelFlag := fs.String("verify-model", "", "cheap `MODEL` for Stage 3 verification")
	dedupFlag := fs.Bool("dedup", false, "force Stage 4 exact-partition deduplication")
	noDedupFlag := fs.Bool("no-dedup", false, "disable automatic Stage 4 deduplication")
	dedupModelFlag := fs.String("dedup-model", "", "cheap `MODEL` for Stage 4 deduplication")
	dedupThreshold := fs.Int("dedup-threshold", scout.DefaultDedupThreshold, "auto-dedup threshold on surviving findings")
	parallel := fs.Int("parallel", 0, "override per-provider concurrency cap (0 = provider defaults)")
	timeout := fs.Duration("timeout", scout.DefaultSliceTimeout, "per-slice timeout")
	batchTimeout := fs.Duration("batch-timeout", scout.DefaultBatchTimeout, "overall batch timeout")
	maxSlices := fs.Int("max-slices", scout.DefaultMaxSlices, "hard cap on total slice×model runs")
	budget := fs.Float64("budget", scout.DefaultBudgetUSD, "soft dispatch budget cap in USD (calls that report no cost or have no price are charged an estimate)")
	baseRef := fs.String("base", "", "git base `REF` for merge-base diff-scope tagging")
	noConfine := fs.Bool("no-confine", false, "allow CLIs that cannot be confined (e.g. codex, antigravity) and read the live checkout instead of a snapshot of its tracked and unignored files")
	dryRun := fs.Bool("dry-run", false, "check what would stop a real run (manifest, cheap-model rules, confinement, a pause, the snapshot listing) and CLI binaries on PATH, without invoking models")

	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return c.usage("manifest path (or '-' for stdin) is required")
	}
	if *budget <= 0 {
		return c.usage("--budget must be > 0")
	}
	if *verifyFlag && *noVerifyFlag {
		return c.usage("--verify and --no-verify conflict")
	}
	if *dedupFlag && *noDedupFlag {
		return c.usage("--dedup and --no-dedup conflict")
	}

	setFlags := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })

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
	fallbackRaw := strings.TrimSpace(*fallbackFlag)
	if fallbackRaw == "" {
		fallbackRaw = strings.TrimSpace(manifest.Fallback)
	}

	var models []scout.ModelSpec
	var fallback *scout.ModelSpec
	// A --models or --fallback given empty still counts as given.
	if len(rawModels) == 0 && !setFlags["models"] {
		primary, other, err := c.routeScout(context.Background(), !*noConfine)
		if err != nil {
			return err
		}
		models = []scout.ModelSpec{primary}
		if !setFlags["fallback"] && fallbackRaw == "" {
			fallback = other
		}
	} else {
		if len(rawModels) == 0 {
			rawModels = []string{"claude/haiku"}
		}
		models, err = scout.ParseModelSpecs(rawModels)
		if err != nil {
			return err
		}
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
		if !verifyEnabled && !*noVerifyFlag && manifest.Verify.Enabled {
			verifyEnabled = true
		}
		if verifyModelRaw == "" {
			verifyModelRaw = strings.TrimSpace(manifest.Verify.Model)
		}
	}
	if setFlags["verify-model"] && verifyModelRaw != "" && !*noVerifyFlag {
		verifyEnabled = true
	}
	if *noVerifyFlag {
		verifyEnabled = false
	}
	var verifyModel *scout.ModelSpec
	if verifyModelRaw != "" {
		vm, err := scout.ParseModelSpec(verifyModelRaw)
		if err != nil {
			return fmt.Errorf("invalid --verify-model: %w", err)
		}
		verifyModel = &vm
	}

	// An explicit CLI switch overrides the manifest's dedup and no_dedup
	// settings; with neither switch, a manifest no_dedup wins over enabled.
	dedupEnabled := *dedupFlag
	noDedup := *noDedupFlag
	dedupModelRaw := strings.TrimSpace(*dedupModelFlag)
	threshold := *dedupThreshold
	if manifest.Dedup != nil {
		if !*dedupFlag && !*noDedupFlag {
			dedupEnabled = manifest.Dedup.Enabled
			noDedup = manifest.Dedup.NoDedup
		}
		if dedupModelRaw == "" {
			dedupModelRaw = strings.TrimSpace(manifest.Dedup.Model)
		}
		if !setFlags["dedup-threshold"] && manifest.Dedup.Threshold > 0 {
			threshold = manifest.Dedup.Threshold
		}
	}
	if noDedup {
		dedupEnabled = false
	}
	var dedupModel *scout.ModelSpec
	if dedupModelRaw != "" {
		dm, err := scout.ParseModelSpec(dedupModelRaw)
		if err != nil {
			return fmt.Errorf("invalid --dedup-model: %w", err)
		}
		dedupModel = &dm
	}

	repoRoot, repoSlug := scoutRepoContext()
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
	// Everything below up to scout.Run is what a dry run checks too: what
	// would stop the real run before it pays a model must stop the dry run.
	if err := scout.CheckRunConfig(cfg, &manifest); err != nil {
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
	if verifyEnabled && verifyModel != nil {
		allModels = append(allModels, *verifyModel)
	}
	if !noDedup && dedupModel != nil {
		allModels = append(allModels, *dedupModel)
	}
	if err := checkScoutConfinement(allModels, confine); err != nil {
		return err
	}
	if err := checkScoutOpenLLMs(allModels); err != nil {
		return err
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

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *dryRun {
		// The confined run copies what git lists; a checkout git can't list
		// would stop it, so the dry run lists it too (without copying).
		snapshotFiles := -1
		if confine {
			_, paths, lerr := listScoutSnapshot(ctx, repoRoot)
			if lerr != nil {
				return lerr
			}
			snapshotFiles = len(paths)
		}
		return c.emitScoutDryRun(manifest, models, fallback, verifyEnabled, verifyModel, dedupEnabled, noDedup, dedupModel, threshold, repoRoot, repoSlug, confine, snapshotFiles)
	}

	store := scout.NewStore(storeRoot)
	cfg.WorkDir = repoRoot
	if confine {
		snap, cleanup, serr := scoutSnapshot(ctx, repoRoot)
		if serr != nil {
			return serr
		}
		defer cleanup()
		cfg.WorkDir = snap
	}

	runner := newCLIScoutRunner(c, confine)
	runner.parentSession = c.scoutParentSession(repoRoot)
	runner.repoRoot = repoRoot
	bundle, err := scout.Run(ctx, cfg, manifest, runner, store)
	if err != nil {
		return err
	}
	if c.asJSON {
		raw, merr := json.Marshal(bundle)
		if merr != nil {
			return merr
		}
		if err := c.emit(raw, nil); err != nil {
			return err
		}
	} else {
		c.print(scout.RenderMarkdown(bundle))
	}
	if len(bundle.Slices) > 0 {
		okCount := 0
		for _, sr := range bundle.Slices {
			if sr.Status == scout.StatusOK {
				okCount++
			}
		}
		if okCount == 0 {
			return fmt.Errorf("all %d scout slices failed", len(bundle.Slices))
		}
	}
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
	snapshotFiles int,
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
	if verify && verifyModel != nil {
		checkModel(*verifyModel)
	}
	if !noDedup && dedupModel != nil {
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
	if snapshotFiles >= 0 {
		payload["snapshot_files"] = snapshotFiles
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
		if snapshotFiles >= 0 {
			fmt.Fprintf(c.out, "Snapshot: %d files git lists would be copied\n", snapshotFiles)
		}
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
	sliceID := fs.String("slice", "", "show only results for this slice `ID`")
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
				fmt.Fprintf(c.out, "Error: %s\n", scout.OneLine(sr.Error))
			}
			if sr.Output != nil {
				fmt.Fprintf(c.out, "Summary: %s\n", scout.OneLine(sr.Output.Summary))
				if len(sr.CheckedChecks) > 0 {
					c.println("Checked:")
					for _, qc := range sr.CheckedChecks {
						fmt.Fprintf(c.out, "  - %s:%d-%d [%s] %s\n", qc.Evidence.Path, qc.Evidence.StartLine, qc.Evidence.EndLine, qc.Status, scout.OneLine(qc.Evidence.Quote))
					}
				}
				if len(sr.Output.Claims) > 0 {
					c.println("Claims:")
					for _, cl := range sr.Output.Claims {
						fmt.Fprintf(c.out, "  - %s\n", scout.OneLine(cl.Statement))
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
		more := ""
		if m.TotalUsage.Unpriced || m.TotalUsage.Unmeasured {
			more = "+" // spend the total leaves out (scout show says which)
		}
		fmt.Fprintf(c.out, "%-28s  %s  %-24s  %s  $%.4f%s%s\n",
			m.ID, m.CreatedAt.UTC().Format("2006-01-02 15:04"), m.RepoSlug, head, m.TotalUsage.CostUSD, more, partial)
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
	if rep.WorktreeUnknown {
		fmt.Fprintf(c.out, "  Worktree local changes could not be listed, so they cannot be shown unchanged\n")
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
		return fmt.Errorf("CLI %q cannot be confined to the checkout; use claude or opencode, or pass --no-confine", m.CLI)
	}
	return nil
}

func checkScoutOpenLLMs(models []scout.ModelSpec) error {
	checkedOpenLLMs := false
	for _, m := range models {
		if scout.IsDirectOpenCodeZen(m) {
			return scout.CheckCheapModel(m)
		}
		if !checkedOpenLLMs {
			if _, ok := scout.OpenLLMsModelID(m); ok {
				if _, err := resolveOpenLLMsConfig(); err != nil {
					return fmt.Errorf("model %q requires OpenLLMs configuration: %w", m.Canonical(), err)
				}
				checkedOpenLLMs = true
			}
		}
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
	// parentSession is the agent session that asked for these scouts, so what
	// they spend counts toward its task (WP-ADR129).
	parentSession string
	// repoRoot is the checkout root reported when registering scout sessions
	// with the server (so confined snapshot paths do not leak into session cwd).
	repoRoot string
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
	if scout.IsDirectOpenCodeZen(req.Model) {
		return scout.WorkerResponse{NotStarted: true}, scout.CheckCheapModel(req.Model)
	}
	if req.Model.CLI == "cursor" {
		// cursorDriver requires runner job<id>-* checkout naming (runner_drivers.go).
		return scout.WorkerResponse{NotStarted: true}, fmt.Errorf("CLI %q is not supported by wp scout", req.Model.CLI)
	}
	bin, ok := cliBinaries[req.Model.CLI]
	if !ok {
		return scout.WorkerResponse{NotStarted: true}, fmt.Errorf("unknown scout CLI %q", req.Model.CLI)
	}
	if r.confine && !confinedCLIs[req.Model.CLI] {
		return scout.WorkerResponse{NotStarted: true}, fmt.Errorf("CLI %q cannot be confined to the checkout; use claude or opencode, or pass --no-confine", req.Model.CLI)
	}
	binPath, err := exec.LookPath(bin)
	if err != nil {
		return scout.WorkerResponse{NotStarted: true}, fmt.Errorf("scout CLI %q (%s) not found on PATH: %w", req.Model.CLI, bin, err)
	}

	job := agentJob{
		CLI:            req.Model.CLI,
		Model:          req.Model.Model,
		Effort:         req.Model.Effort,
		Prompt:         req.Prompt,
		ReadOnly:       true,
		Permission:     "read",
		JSONSchema:     req.SchemaJSON,
		Confine:        r.confine,
		MaxBudgetUSD:   req.MaxBudgetUSD,
		GatewayWeakest: req.Model.GatewayWeakest,
		GatewayPaid:    req.Model.GatewayPaid,
	}

	var schemaTmp string
	if (req.Model.CLI == "antigravity" || req.Model.CLI == "codex") && req.SchemaJSON != "" {
		f, terr := os.CreateTemp("", "wp-scout-schema-*.json")
		if terr != nil {
			return scout.WorkerResponse{NotStarted: true}, fmt.Errorf("create temp schema file: %w", terr)
		}
		schemaTmp = f.Name()
		_ = f.Close()
		defer func() { _ = os.Remove(schemaTmp) }()
		job.SchemaFile = schemaTmp
	}

	drv, err := r.proc.buildDriver(ctx, job, binPath, req.WorkDir)
	if err != nil {
		return scout.WorkerResponse{NotStarted: true}, err
	}
	if drv.close != nil {
		defer drv.close()
	}

	drvEnv := map[string]string{}
	maps.Copy(drvEnv, drv.env)
	drvEnv[runnerJobEnv] = "1"
	drvEnv[runnerReadJobEnv] = "1"
	// Never WP_TASK: a session launched with it takes over the run that the
	// parent holds on that task. Preserve WAYPOINT_MACHINE when set so the
	// child session's machine matches the parent's in taskAttribution.
	if r.parentSession != "" {
		drvEnv[scoutParentSessionEnv] = r.parentSession
	}
	if m := strings.TrimSpace(os.Getenv("WAYPOINT_MACHINE")); m != "" {
		drvEnv["WAYPOINT_MACHINE"] = m
	}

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

	startedAt := time.Now().UnixMilli()
	runErr := runIsolatedProc(runCtx, cmd)
	if lw, ok := cmd.Stdout.(*lineWriter); ok {
		lw.flush()
	}
	if errLines != nil {
		errLines.flush()
	}
	r.reportScoutSession(req.Model, req.WorkDir, drv.sessionID, startedAt, time.Now().UnixMilli())

	if ctx.Err() != nil {
		kind := scout.StatusCanceled
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			kind = scout.StatusTimeout
		}
		return scout.WorkerResponse{ToolCalls: drv.calls.Total(), ErrorKind: kind}, ctx.Err()
	}

	if cause := context.Cause(runCtx); cause != nil && !errors.Is(cause, context.Canceled) {
		pl, rl := classifyScoutLimit(stderrTail.String(), cause)
		resp := scout.WorkerResponse{
			ToolCalls:   drv.calls.Total(),
			RateLimited: rl,
			PlanLimit:   pl,
		}
		if rl {
			resp.ErrorKind = scout.StatusRateLimited
		} else if printed := !drv.isStream && strings.TrimSpace(stdout.String()) != ""; cliFailedBeforeWork(cause, nil, tokenUse{}, drv.calls.Total(), drv.spoke || printed, nil) {
			resp.ErrorKind = scout.StatusSetupError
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
		// Never inspect the model's answer text for rate/plan limits.
		pl, rl := classifyScoutLimit(stderrTail.String(), ferr)
		if rl {
			resp.RateLimited = true
			resp.PlanLimit = pl
			resp.ErrorKind = scout.StatusRateLimited
		} else if cliFailedBeforeWork(runErr, ferr, tokens, drv.calls.Total(), drv.spoke, structured) {
			resp.ErrorKind = scout.StatusSetupError
		}
		if runErr != nil && stderrTail.String() != "" {
			ferr = fmt.Errorf("%w (%s)", ferr, excerpt(stderrTail.String(), 200))
		}
		return resp, ferr
	}

	if runErr != nil && len(structured) == 0 && strings.TrimSpace(answer) == "" {
		pl, rl := classifyScoutLimit(stderrTail.String(), runErr)
		if rl {
			resp.RateLimited = true
			resp.PlanLimit = pl
			resp.ErrorKind = scout.StatusRateLimited
		} else if cliFailedBeforeWork(runErr, nil, tokens, drv.calls.Total(), drv.spoke, structured) {
			resp.ErrorKind = scout.StatusSetupError
		}
		return resp, fmt.Errorf("%s exited with error: %w (%s)", bin, runErr, excerpt(stderrTail.String(), 200))
	}

	return resp, nil
}

var scoutSessionReportTimeout = 2 * time.Second

// reportScoutSession registers a scout child's session on Waypoint directly
// from the parent wp scout process, which already holds the server URL and
// token. This keeps confined child CLIs free of WAYPOINT_TOKEN while ensuring
// task attribution works even when auth came from env (runner jobs, overrides)
// or for CLIs without hooks (WP-2722, WP-ADR129).
func (r *cliScoutRunner) reportScoutSession(model scout.ModelSpec, workDir, sessionID string, startedAt, endedAt int64) {
	sessionID = strings.TrimSpace(sessionID)
	if r.c == nil || r.parentSession == "" || sessionID == "" {
		return
	}
	if r.c.server() == "" || r.c.token() == "" {
		return
	}
	if endedAt < startedAt {
		endedAt = startedAt
	}
	cwd := r.repoRoot
	if cwd == "" {
		cwd = workDir
	}
	machine := machineName()
	spawned := core.ScoutSpawnedByPrefix + r.parentSession
	startEv := sessionEvent{
		Event:     "SessionStart",
		At:        startedAt,
		SessionID: sessionID,
		Machine:   machine,
		CLI:       model.CLI,
		Model:     model.Model,
		Cwd:       cwd,
		Source:    "scout",
		ReadOnly:  true,
		SpawnedBy: spawned,
	}
	endEv := sessionEvent{
		Event:     "SessionEnd",
		At:        endedAt,
		SessionID: sessionID,
		Machine:   machine,
		CLI:       model.CLI,
		Model:     model.Model,
		Cwd:       cwd,
		EndReason: "scout",
		SpawnedBy: spawned,
	}
	ctx, cancel := context.WithTimeout(context.Background(), scoutSessionReportTimeout)
	defer cancel()
	_, _ = r.c.callCtxTimeout(ctx, scoutSessionReportTimeout, "POST", "/api/v1/sessions/hook", map[string]any{
		"events": []sessionEvent{startEv, endEv},
	})
}

// cliFailedBeforeWork reports whether a CLI process failed before producing
// any model work (no streamed model output, zero tool calls, zero tokens, zero
// cost, no structured output). Either a non-zero exit (runErr != nil) or an explicit CLI error
// result (errors.Is(drvErr, errCLIError)) counts as a failure; a clean exit
// with empty output does not. The driver's answer isn't looked at: on an error
// it can hold the CLI's own error text, so spoke (cliDriver.spoke) says
// whether the model wrote anything (WP-2722).
func cliFailedBeforeWork(runErr, drvErr error, tokens tokenUse, toolCalls int, spoke bool, structured json.RawMessage) bool {
	if runErr == nil && !errors.Is(drvErr, errCLIError) {
		return false
	}
	return !spoke && toolCalls == 0 &&
		tokens.Input == 0 && tokens.Output == 0 && tokens.CacheRead == 0 &&
		tokens.CacheWrite == 0 && tokens.CacheWrite5m == 0 && tokens.CacheWrite1h == 0 &&
		tokens.CostUSD == 0 &&
		len(structured) == 0
}

func scoutUsageFromTokens(tokens tokenUse, model string, prices []burnPrice) scout.TokenUsage {
	u := scout.TokenUsage{
		Input:     tokens.Input,
		Output:    tokens.Output,
		CacheRead: tokens.CacheRead,
		CostUSD:   tokens.CostUSD,
	}
	if u.CostUSD == 0 {
		low := strings.ToLower(strings.TrimSpace(model))
		if strings.HasSuffix(low, "-free") || strings.HasSuffix(low, ":free") || strings.HasSuffix(low, "/free") {
			return u
		}
		if u.Input == 0 && u.Output == 0 && u.CacheRead == 0 {
			// A model call always spends tokens, so none reported means the
			// driver couldn't read them (opencode's plain-text finish), not
			// that the call was free.
			u.Unmeasured = true
			return u
		}
		p, known := burnPriceKnown(prices, model)
		if !known {
			u.Unpriced = true
			return u
		}
		u.CostUSD = float64(u.Input)*p.Input/1e6 +
			float64(u.Output)*p.Output/1e6 +
			float64(u.CacheRead)*p.CacheRead/1e6
		u.Estimated = true
	}
	return u
}

var scoutHTTP429RE = lazyre.New(`(?i)\b(?:http|status|error|code)\b[^\n\d]{0,16}\b429\b|\b429\s+too\s+many\s+requests\b`)

var scoutPlanLimitPhrases = []string{
	"free usage limit",
	"usage limit",
	"quota exceeded",
	"out of usage",
	"credit balance",
	"insufficient credits",
	"spend limit",
	"weekly limit",
	"plan limit",
}

var scoutTransientRateLimitPhrases = []string{
	"too many requests",
	"rate limit",
	"rate_limit",
}

func classifyScoutLimit(text string, cause error) (planLimit, rateLimited bool) {
	check := func(s string) {
		if s == "" {
			return
		}
		if core.PlanLimitText(s) {
			planLimit = true
			rateLimited = true
		}
		low := strings.ToLower(s)
		for _, w := range scoutPlanLimitPhrases {
			if strings.Contains(low, w) {
				planLimit = true
				rateLimited = true
				break
			}
		}
		if !planLimit {
			for _, line := range strings.Split(s, "\n") {
				if opencodeOutOfUsage([]byte(line)) != nil {
					planLimit = true
					rateLimited = true
					break
				}
			}
		}
		if !rateLimited {
			if scoutHTTP429RE.MatchString(s) {
				rateLimited = true
				return
			}
			for _, w := range scoutTransientRateLimitPhrases {
				if strings.Contains(low, w) {
					rateLimited = true
					return
				}
			}
		}
	}
	if cause != nil {
		check(cause.Error())
	}
	check(text)
	return planLimit, rateLimited
}

// scoutParentSessionEnv names the agent session that launched a scout.
const scoutParentSessionEnv = "WP_SCOUT_PARENT_SESSION"

// scoutParentSession is the session to count scouts launched here toward: the
// one a scout running wp scout was given, else this one.
func (c *cli) scoutParentSession(cwd string) string {
	if id := strings.TrimSpace(os.Getenv(scoutParentSessionEnv)); id != "" {
		return id
	}
	id, _ := c.resolveSession(cwd, true)
	return id
}

// Auto-routing: which models to scout with when none were named (WP-2722).

var scoutRouteTimeout = 2 * time.Second

const (
	scoutRouteCacheTTL  = 10 * time.Minute
	scoutAuthCheckLimit = 1500 * time.Millisecond
)

type scoutRouteCandidate struct {
	CLI                string `json:"cli"`
	ProviderInstanceID string `json:"provider_instance_id,omitempty"`
	Model              string `json:"model"`
	Effort             string `json:"effort,omitempty"`
	Pool               string `json:"pool"`
	Family             string `json:"family"`
	GatewayWeakest     string `json:"gateway_weakest,omitempty"`
	GatewayPaid        string `json:"gateway_paid,omitempty"`
}

type scoutRouteResponse struct {
	Role       string                `json:"role"`
	Surface    string                `json:"surface"`
	Candidates []scoutRouteCandidate `json:"candidates"`
}

type scoutRouteCacheEntry struct {
	CachedAt time.Time          `json:"cached_at"`
	Response scoutRouteResponse `json:"response"`
}

// scoutLocalReadyFn says whether this machine can run a routed model; tests
// replace it.
var scoutLocalReadyFn = scoutLocalReady

func scoutLocalReady(ctx context.Context, m scout.ModelSpec, confine bool) bool {
	if scout.CheckCheapModel(m) != nil || (confine && !confinedCLIs[m.CLI]) {
		return false
	}
	bin, ok := cliBinaries[m.CLI]
	if !ok {
		return false
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		return false
	}
	switch m.CLI {
	case "opencode":
		if _, viaGateway := scout.OpenLLMsModelID(m); viaGateway {
			_, err := resolveOpenLLMsConfig()
			return err == nil
		}
		if _, viaGo := scout.OpenCodeGoModelID(m); viaGo {
			return openCodeGoLocalReady(ctx, path)
		}
	case "claude":
		// Only a clear "signed out" rules it out: a slow or unreadable
		// answer is unknown, and a failed call still fails over.
		ctx, cancel := context.WithTimeout(ctx, scoutAuthCheckLimit)
		defer cancel()
		out, _ := cliProbe(ctx, path, "auth", "status")
		var st struct {
			LoggedIn *bool `json:"loggedIn"`
		}
		if json.Unmarshal([]byte(out), &st) == nil && st.LoggedIn != nil {
			return *st.LoggedIn
		}
	}
	return true
}

// openCodeGoLocalReady reports whether OpenCode Go has local credentials or
// provider configuration on this machine, so scout auto-routing skips
// opencode-go/* when opencode is only configured for OpenLLMs (6460.4).
func openCodeGoLocalReady(ctx context.Context, binPath string) bool {
	if configured, disabled := openCodeGoConfigStatus(); disabled {
		return false
	} else if configured {
		return true
	}
	if strings.TrimSpace(os.Getenv("OPENCODE_API_KEY")) != "" || strings.TrimSpace(os.Getenv("OPENCODE_GO_API_KEY")) != "" {
		return true
	}
	if openCodeGoAuthFileReady() {
		return true
	}
	pctx, cancel := context.WithTimeout(ctx, scoutAuthCheckLimit)
	defer cancel()
	out, code := cliProbe(pctx, binPath, "auth", "list")
	if code == 0 {
		low := strings.ToLower(out)
		return strings.Contains(low, "opencode-go") || strings.Contains(low, "opencode go")
	}
	return false
}

func openCodeGoAuthFileReady() bool {
	dataDir := strings.TrimSpace(os.Getenv("XDG_DATA_HOME"))
	if dataDir == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			dataDir = filepath.Join(home, ".local", "share")
		}
	}
	if dataDir == "" {
		return false
	}
	raw := readTrimmedConfigFile(filepath.Join(dataDir, "opencode", "auth.json"))
	if raw == "" {
		return false
	}
	var auth map[string]any
	if json.Unmarshal([]byte(raw), &auth) != nil {
		return false
	}
	v, ok := auth["opencode-go"]
	if !ok || v == nil {
		return false
	}
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val) != ""
	case map[string]any:
		return openCodeAuthEntryReady(val)
	default:
		return false
	}
}

func openCodeCredValueReady(raw any) bool {
	s, ok := raw.(string)
	if !ok {
		return false
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	if strings.HasPrefix(s, "{env:") && strings.HasSuffix(s, "}") {
		name := strings.TrimSpace(s[len("{env:") : len(s)-1])
		return name != "" && strings.TrimSpace(os.Getenv(name)) != ""
	}
	return true
}

func openCodeAuthEntryReady(entry map[string]any) bool {
	hasField := func(keys ...string) bool {
		for _, k := range keys {
			if openCodeCredValueReady(entry[k]) {
				return true
			}
		}
		return false
	}
	authType, _ := entry["type"].(string)
	switch strings.ToLower(strings.TrimSpace(authType)) {
	case "api":
		return hasField("key", "apiKey", "api_key")
	case "oauth":
		return hasField("access", "refresh", "access_token", "refresh_token", "token")
	case "wellknown":
		return hasField("key") && hasField("token")
	default:
		return hasField("key", "apiKey", "api_key", "token", "access", "refresh", "access_token", "refresh_token")
	}
}

func openCodeProviderHasCredentials(raw any) bool {
	m, ok := raw.(map[string]any)
	if !ok {
		return false
	}
	if openCodeAuthEntryReady(m) {
		return true
	}
	if opts, ok := m["options"].(map[string]any); ok {
		return openCodeAuthEntryReady(opts)
	}
	return false
}

func openCodeGoConfigStatus() (configured, disabled bool) {
	cfgDir := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME"))
	if cfgDir == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			cfgDir = filepath.Join(home, ".config")
		}
	}
	if cfgDir == "" {
		return false, false
	}
	for _, name := range []string{"opencode.json", "opencode.jsonc"} {
		raw := readTrimmedConfigFile(filepath.Join(cfgDir, "opencode", name))
		if raw == "" {
			continue
		}
		var cfg struct {
			Provider          map[string]any `json:"provider"`
			DisabledProviders []string       `json:"disabled_providers"`
		}
		if json.Unmarshal([]byte(stripJSONCComments(raw)), &cfg) != nil {
			continue
		}
		for _, d := range cfg.DisabledProviders {
			if strings.EqualFold(strings.TrimSpace(d), "opencode-go") {
				return false, true
			}
		}
		if entry, ok := cfg.Provider["opencode-go"]; ok && openCodeProviderHasCredentials(entry) {
			configured = true
		}
	}
	return configured, false
}

func stripJSONCComments(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inStr := false
	for i := 0; i < len(s); i++ {
		if inStr {
			b.WriteByte(s[i])
			if s[i] == '\\' && i+1 < len(s) {
				i++
				b.WriteByte(s[i])
			} else if s[i] == '"' {
				inStr = false
			}
			continue
		}
		if s[i] == '"' {
			inStr = true
			b.WriteByte(s[i])
			continue
		}
		if s[i] == '/' && i+1 < len(s) {
			if s[i+1] == '/' {
				for i += 2; i < len(s) && s[i] != '\n'; i++ {
				}
				if i < len(s) {
					b.WriteByte('\n')
				}
				continue
			}
			if s[i+1] == '*' {
				for i += 2; i+1 < len(s) && (s[i] != '*' || s[i+1] != '/'); i++ {
				}
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// scoutProviderKey identifies the independent CLI/provider backend behind m so
// routeScout can pair opencode/opencode-go/* with an opencode/openllms/*
// fallback (and vice versa) while still avoiding same-provider duplicates.
func scoutProviderKey(m scout.ModelSpec) string {
	if m.CLI == "opencode" {
		if _, ok := scout.OpenLLMsModelID(m); ok {
			return "opencode:openllms"
		}
		if _, ok := scout.OpenCodeGoModelID(m); ok {
			return "opencode:opencode-go"
		}
	}
	return m.CLI
}

// routeScout picks the scout model and a fallback on another CLI or independent
// provider (nil when there is none): from the server's candidates when the
// server (or a fresh cached server response for this exact scope and token)
// answered — never overriding a server hold with local defaults — else what is
// set up here.
func (c *cli) routeScout(ctx context.Context, confine bool) (primary scout.ModelSpec, fallback *scout.ModelSpec, err error) {
	var picked []scout.ModelSpec
	// add takes the first usable model, then the first on another CLI/provider.
	add := func(cands ...scoutRouteCandidate) {
		for _, cand := range cands {
			if len(picked) == 2 {
				return
			}
			m, err := scout.ParseModelSpec(cand.CLI + "/" + cand.Model)
			if err != nil || (len(picked) == 1 && scoutProviderKey(picked[0]) == scoutProviderKey(m)) {
				continue
			}
			m.Effort = cand.Effort
			m.GatewayWeakest = cand.GatewayWeakest
			m.GatewayPaid = cand.GatewayPaid
			if scoutLocalReadyFn(ctx, m, confine) {
				picked = append(picked, m)
			}
		}
	}
	cands, authoritative := c.scoutRouteCandidates(confine)
	add(cands...)
	if !authoritative {
		// Only when no server is configured, or the server could not be reached
		// with no fresh cache for this scope, fall back to local defaults.
		add(
			scoutRouteCandidate{CLI: "opencode", Model: scout.DefaultOpenLLMsDeepSeekModel},
			scoutRouteCandidate{CLI: "claude", Model: "haiku"},
		)
	}
	switch len(picked) {
	case 0:
		if authoritative {
			return scout.ModelSpec{}, nil, errors.New("no eligible scout model from the server can run on this machine (configure another CLI or override with --models)")
		}
		return scout.ModelSpec{}, nil, errors.New("no scout model can run here: sign in to claude, or install opencode and configure OpenLLMs (or name one with --models)")
	case 1:
		return picked[0], nil, nil
	}
	return picked[0], &picked[1], nil
}

// scoutRouteCandidates asks the server for scout candidates in a single
// request (passing local project or repo so project limits apply server-side),
// caching every valid JSON response — including an empty list when all pools
// are held — keyed by server, auth token fingerprint, confinement, and local
// scope. authoritative is true for both a live answer and a fresh cache hit.
func (c *cli) scoutRouteCandidates(confine bool) (cands []scoutRouteCandidate, authoritative bool) {
	if c.server() == "" {
		return nil, false
	}
	project, repo := c.scoutRouteLocalScope()
	q := url.Values{"role": {"scout"}, "surface": {"cli"}, "confined": {strconv.FormatBool(confine)}}
	key := fmt.Sprintf("confined=%t project=%s repo=%s server=%s auth=%s", confine, project, repo, c.server(), c.scoutRouteAuthKey())

	ctx, cancel := context.WithTimeout(context.Background(), scoutRouteTimeout)
	defer cancel()
	var resp scoutRouteResponse
	raw, err := c.callModelSelectResolve(ctx, q, "", project, repo)
	if err == nil && json.Unmarshal(raw, &resp) == nil {
		authoritative = true
		writeScoutRouteCache(key, resp)
	} else {
		entries := readScoutRouteCache()
		if e, ok := entries[key]; ok && time.Since(e.CachedAt) < scoutRouteCacheTTL {
			resp = e.Response
			authoritative = true
		}
	}
	return resp.Candidates, authoritative
}

// scoutRouteLocalScope returns the local project key or git repo slug without
// any network call, so online resolution and offline cache lookup share one
// deterministic scope key.
func (c *cli) scoutRouteLocalScope() (project, repo string) {
	if ref := strings.TrimSpace(os.Getenv("WAYPOINT_PROJECT")); ref != "" {
		return ref, ""
	}
	r, inRepo := gitRepoHere()
	if !inRepo {
		return strings.TrimSpace(c.cfg.Project), ""
	}
	return "", r
}

func (c *cli) scoutRouteAuthKey() string {
	tok := strings.TrimSpace(c.token())
	if tok == "" {
		return "anon"
	}
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:8])
}

func scoutRouteCachePath() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "waypoint", "route-scout.json"), nil
}

func readScoutRouteCache() map[string]scoutRouteCacheEntry {
	entries := map[string]scoutRouteCacheEntry{}
	path, err := scoutRouteCachePath()
	if err != nil {
		return entries
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- wp's own cache file
	if err != nil || json.Unmarshal(raw, &entries) != nil {
		return map[string]scoutRouteCacheEntry{}
	}
	return entries
}

// writeScoutRouteCache saves an answer; a cache that can't be written only
// costs the next outage its memory.
func writeScoutRouteCache(key string, resp scoutRouteResponse) {
	path, err := scoutRouteCachePath()
	if err != nil {
		return
	}
	entries := readScoutRouteCache()
	maps.DeleteFunc(entries, func(_ string, e scoutRouteCacheEntry) bool { return time.Since(e.CachedAt) >= scoutRouteCacheTTL })
	entries[key] = scoutRouteCacheEntry{CachedAt: time.Now().UTC(), Response: resp}
	raw, err := json.Marshal(entries)
	if err != nil {
		return
	}
	_ = writeFileAtomic(path, raw, 0o600)
}
