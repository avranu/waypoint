package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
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
	modelsFlag := fs.String("models", "", "comma-separated cheap scout `MODELS` (default claude/haiku)")
	fallbackFlag := fs.String("fallback", "", "optional cross-model fallback `MODEL` on rate/plan limits")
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
	budget := fs.Float64("budget", scout.DefaultBudgetUSD, "soft dispatch budget cap in USD on reported or priced spend (unpriced and failed calls are listed, not counted)")
	baseRef := fs.String("base", "", "git base `REF` for merge-base diff-scope tagging")
	noConfine := fs.Bool("no-confine", false, "allow CLIs or checkouts that cannot be confined (e.g. codex, antigravity)")
	dryRun := fs.Bool("dry-run", false, "validate manifest, cheap-model rules, and CLI binary availability on PATH without invoking models")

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
	if verifyEnabled && verifyModel != nil {
		allModels = append(allModels, *verifyModel)
	}
	if !noDedup && dedupModel != nil {
		allModels = append(allModels, *dedupModel)
	}
	if err := checkScoutConfinement(allModels, confine); err != nil {
		return err
	}

	repoRoot, repoSlug := scoutRepoContext()
	if confine {
		if escaping, serr := findEscapingSymlinks(repoRoot); serr != nil {
			return fmt.Errorf("scan checkout symlinks: %w", serr)
		} else if len(escaping) > 0 {
			shown := escaping
			more := ""
			if len(shown) > 5 {
				more = fmt.Sprintf(" (+%d more)", len(shown)-5)
				shown = shown[:5]
			}
			return fmt.Errorf("confined scout refused: checkout contains symlink(s) escaping %s: %s%s; remove the symlink(s) or pass --no-confine", repoRoot, strings.Join(shown, ", "), more)
		}
	}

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

var scoutSymlinkSkipDirs = map[string]bool{
	".git": true,
}

func isWithinDir(root, target string) bool {
	if target == root {
		return true
	}
	sep := string(filepath.Separator)
	if strings.HasSuffix(root, sep) {
		return strings.HasPrefix(target, root)
	}
	return strings.HasPrefix(target, root+sep)
}

func symlinkEscapesRoot(realRoot, linkPath string) bool {
	resolved, err := filepath.EvalSymlinks(linkPath)
	if err == nil {
		return !isWithinDir(realRoot, resolved)
	}
	dest, lerr := os.Readlink(linkPath)
	if lerr != nil {
		return true
	}
	if !filepath.IsAbs(dest) {
		dest = filepath.Join(filepath.Dir(linkPath), dest)
	}
	dest = filepath.Clean(dest)
	if !isWithinDir(realRoot, dest) {
		return true
	}
	anc := filepath.Dir(dest)
	for anc != realRoot && anc != filepath.Dir(anc) {
		if resolvedAnc, aerr := filepath.EvalSymlinks(anc); aerr == nil {
			return !isWithinDir(realRoot, resolvedAnc)
		}
		anc = filepath.Dir(anc)
	}
	return false
}

// findEscapingSymlinks performs a fast read-only scan of repoRoot (skipping
// .git only: dependency directories are scanned because the model's
// tools can follow their symlinks too) and returns sorted repo-relative
// paths of any symlinks pointing outside the resolved repoRoot.
func findEscapingSymlinks(repoRoot string) ([]string, error) {
	absRoot, err := filepath.Abs(repoRoot)
	if err != nil {
		return nil, err
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, err
	}
	var escaping []string
	err = filepath.WalkDir(realRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if path != realRoot && d.IsDir() && scoutSymlinkSkipDirs[d.Name()] {
			return filepath.SkipDir
		}
		if d.Type()&os.ModeSymlink != 0 && symlinkEscapesRoot(realRoot, path) {
			rel, rerr := filepath.Rel(realRoot, path)
			if rerr != nil {
				rel = path
			}
			escaping = append(escaping, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(escaping)
	return escaping, nil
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

	if r.confine && !confinedCLIs[req.Model.CLI] {
		return scout.WorkerResponse{}, fmt.Errorf("CLI %q cannot be confined to the checkout; use claude or opencode, or pass --no-confine", req.Model.CLI)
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
		pl, rl := classifyScoutLimit(stderrTail.String(), cause)
		resp := scout.WorkerResponse{
			ToolCalls:   drv.calls.Total(),
			RateLimited: rl,
			PlanLimit:   pl,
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
		// Never inspect the model's answer text for rate/plan limits.
		pl, rl := classifyScoutLimit(stderrTail.String(), ferr)
		if rl {
			resp.RateLimited = true
			resp.PlanLimit = pl
			resp.ErrorKind = scout.StatusRateLimited
		}
		if runErr != nil && stderrTail.String() != "" {
			ferr = fmt.Errorf("%v (%s)", ferr, excerpt(stderrTail.String(), 200))
		}
		return resp, ferr
	}

	if runErr != nil && len(structured) == 0 && strings.TrimSpace(answer) == "" {
		pl, rl := classifyScoutLimit(stderrTail.String(), runErr)
		if rl {
			resp.RateLimited = true
			resp.PlanLimit = pl
			resp.ErrorKind = scout.StatusRateLimited
		}
		return resp, fmt.Errorf("%s exited with error: %w (%s)", bin, runErr, excerpt(stderrTail.String(), 200))
	}

	return resp, nil
}

func scoutPriceKnown(prices []burnPrice, model string) (burnPrice, bool) {
	best, n := -1, 0
	for i, p := range prices {
		if strings.HasPrefix(model, p.Model) && len(p.Model) > n {
			best, n = i, len(p.Model)
		}
	}
	if best >= 0 {
		return prices[best], true
	}
	// Do not let DeepSeek model names (e.g. deepseek-v4.1-flash) fall through
	// to burnFallbackFamily's Gemini "flash" row.
	if strings.Contains(strings.ToLower(model), "deepseek") {
		return burnPrice{}, false
	}
	return burnPriceKnown(prices, model)
}

func scoutUsageFromTokens(tokens tokenUse, model string, prices []burnPrice) scout.TokenUsage {
	u := scout.TokenUsage{
		Input:     tokens.Input,
		Output:    tokens.Output,
		CacheRead: tokens.CacheRead,
		CostUSD:   tokens.CostUSD,
	}
	if u.CostUSD == 0 && (u.Input > 0 || u.Output > 0 || u.CacheRead > 0) {
		low := strings.ToLower(strings.TrimSpace(model))
		if strings.HasSuffix(low, "-free") || strings.HasSuffix(low, ":free") {
			return u
		}
		p, known := scoutPriceKnown(prices, model)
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
