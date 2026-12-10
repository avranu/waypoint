package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/codeindex"
)

const (
	// tidyAllWalkDepth bounds how far below a project root wp tidy --all looks
	// for git repositories.
	tidyAllWalkDepth = 4
	// tidyAllWorktreesWalkDepth bounds how far below ~/.t3/worktrees wp tidy
	// --all looks for linked worktrees (<project>/<worktree>).
	tidyAllWorktreesWalkDepth = 2
	// tidyAllProbeTimeout bounds per-path git discovery commands so one wedged
	// mount or checkout cannot hang discovery.
	tidyAllProbeTimeout = 10 * time.Second
	// tidyAllScanTimeout bounds scanning a single repository so one wedged
	// checkout cannot hang the entire sweep.
	tidyAllScanTimeout = 5 * time.Minute
	// tidyAllFetchTimeout bounds git fetch --prune per repository.
	tidyAllFetchTimeout = 30 * time.Second
)

type tidyAllOpts struct {
	apply     bool
	worktrees bool
	branches  bool
	verbose   bool
}

// tidyDiscoveredRepo is one deduplicated local git repository to sweep.
type tidyDiscoveredRepo struct {
	CommonDir string // canonical resolved --git-common-dir (dedup key)
	Root      string // canonical main checkout path (or bare repo dir)
	ScanDir   string // directory to run git commands in
	InfoDir   string // checkout or repo dir for remote/slug inspection
	Bare      bool
}

// tidyAllRepoReport is one repository's outcome in a wp tidy --all sweep.
type tidyAllRepoReport struct {
	Root    string      `json:"root"`
	Repo    string      `json:"repo,omitempty"`
	Common  string      `json:"common_dir,omitempty"`
	Report  *tidyReport `json:"report,omitempty"`
	Error   string      `json:"error,omitempty"`
	Removed int         `json:"removed,omitempty"`
	Failed  int         `json:"failed,omitempty"`
	// Kept counts removable rows --apply left in place (the branch moved, a
	// live lock).
	Kept int `json:"kept,omitempty"`
}

// tidyAllTotals aggregates counts across all swept repositories.
type tidyAllTotals struct {
	Repos   int            `json:"repos"`
	Errors  int            `json:"errors"`
	Counts  map[string]int `json:"counts"`
	Removed int            `json:"removed,omitempty"`
	Failed  int            `json:"failed,omitempty"`
	Kept    int            `json:"kept,omitempty"`
}

// tidyAllReport is the full output of wp tidy --all.
type tidyAllReport struct {
	Applied bool                 `json:"applied"`
	Repos   []*tidyAllRepoReport `json:"repos"`
	Totals  tidyAllTotals        `json:"totals"`
	Notes   []string             `json:"notes,omitempty"`
}

// tidyHere records the caller's actual git checkout (if cwd is inside one) so
// multi-repo sweeps always protect the worktree and branch the caller is in.
type tidyHere struct {
	common string
	top    string
	cwd    string
	branch string
}

// tidyPathKey normalizes a resolved path for map/equality comparison, folding
// case on case-insensitive OSes (macOS and Windows).
func tidyPathKey(p string) string {
	p = filepath.Clean(p)
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return strings.ToLower(p)
	}
	return p
}

// tidySamePath reports whether a and b refer to the same directory/file,
// handling case-insensitive filesystems and hard links via os.SameFile.
func tidySamePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b || tidyPathKey(a) == tidyPathKey(b) {
		return true
	}
	fa, errA := os.Stat(a) // #nosec G703 -- comparing resolved local worktree paths
	fb, errB := os.Stat(b) // #nosec G703 -- comparing resolved local worktree paths
	if errA == nil && errB == nil {
		return os.SameFile(fa, fb)
	}
	return false
}

// tidyInside reports whether path is dir or below it, folding case on
// case-insensitive OSes.
func tidyInside(path, dir string) bool {
	if path == "" || dir == "" {
		return false
	}
	return inside(tidyPathKey(path), tidyPathKey(dir))
}

// tidyGitCommonDir returns the canonical absolute --git-common-dir for dir,
// falling back to older git (<2.31) without --path-format=absolute.
func tidyGitCommonDir(ctx context.Context, dir string) (string, error) {
	out, err := tidyGit(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err == nil && out != "" {
		return tidyReal(out), nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	out, err = tidyGit(ctx, dir, "rev-parse", "--git-common-dir")
	if err != nil || out == "" {
		return "", err
	}
	if !filepath.IsAbs(out) {
		out = filepath.Join(dir, out)
	}
	return tidyReal(out), nil
}

func tidyCurrentCheckout(ctx context.Context, cwd string) tidyHere {
	if cwd == "" {
		return tidyHere{}
	}
	here := tidyHere{cwd: tidyReal(cwd)}
	pctx, cancel := context.WithTimeout(ctx, tidyAllProbeTimeout)
	defer cancel()

	if top, err := tidyGit(pctx, cwd, "rev-parse", "--show-toplevel"); err == nil && top != "" {
		here.top = tidyReal(top)
	} else if gd, err := tidyGit(pctx, cwd, "rev-parse", "--absolute-git-dir"); err == nil && gd != "" {
		// If cwd is inside <common>/worktrees/<name>, git writes a "gitdir"
		// file there pointing back to <worktree>/.git.
		if b, rerr := os.ReadFile(filepath.Join(gd, "gitdir")); rerr == nil { // #nosec G304 G703 -- reading git's own worktree gitdir pointer
			wtDotGit := strings.TrimSpace(string(b))
			if wtDotGit != "" {
				if !filepath.IsAbs(wtDotGit) {
					wtDotGit = filepath.Join(gd, wtDotGit)
				}
				here.top = tidyReal(filepath.Dir(wtDotGit))
			}
		}
	}
	if common, err := tidyGitCommonDir(pctx, cwd); err == nil && common != "" {
		here.common = common
	}
	if here.top != "" {
		here.branch, _ = tidyGit(pctx, here.top, "symbolic-ref", "-q", "--short", "HEAD")
	}
	return here
}

type tidyRepoCollector struct {
	// seen holds the common git directories of the repositories taken (and
	// of bare mirrors, never taken): only those are passed over later.
	seen      map[string]bool
	repos     []tidyDiscoveredRepo
	notes     []string
	skipCache string
	home      string
	// What discovery passed over that another source may still take; said
	// in notes at the end only for the repositories none took.
	deep    []tidyDeepRepo
	outside []tidyOutsideRepo
	// gone are recorded repository paths that no longer exist (a clone
	// moved or deleted, a disk not mounted).
	gone []string
}

// tidyDeepRepo is a repository found below a walk's depth limit.
type tidyDeepRepo struct {
	under string
	depth int
	path  string
}

// tidyOutsideRepo is a repository only a linked worktree of which is in the
// folders wp tidy --all was given.
type tidyOutsideRepo struct {
	key, root, found string
}

type tidyAddOpts struct {
	// skipRunnerCache leaves out repositories in Waypoint's runner cache: other
	// jobs run in their worktrees, and the runner sweeps those itself.
	skipRunnerCache bool
	// noteRunnerCache says so in a note (for the current directory, where the
	// skip is a surprise).
	noteRunnerCache bool
	keepBrokenDir   bool
	// walkWorktreeRoot disables skipping directory names like "target" or
	// "dist" when walking ~/.t3/worktrees/<project>/<worktree>, where the
	// directory name is a project name rather than a build output folder.
	walkWorktreeRoot bool
	// within, when set, are the folders wp tidy --all was given: a repository
	// is swept only if its main checkout (or bare directory) is in one of
	// them, the path found is that checkout itself (a symlink to it), or the
	// path found is one of the folders (naming a checkout names its repository,
	// as plain wp tidy run there does). A linked worktree inside them whose
	// repository lives elsewhere is noted and skipped, since sweeping would
	// remove that repository's worktrees and branches outside the folders.
	within []string
}

// outside reports whether root is outside every folder in within, and found
// (the path discovery came across) is neither root itself nor one of them.
func (o tidyAddOpts) outside(root, found string) bool {
	if len(o.within) == 0 {
		return false
	}
	found = tidyReal(found)
	if tidySamePath(found, root) {
		return false
	}
	return !slices.ContainsFunc(o.within, func(d string) bool { return tidyInside(root, d) || tidySamePath(found, d) })
}

func (rc *tidyRepoCollector) skipOutside(key, root, found string) {
	rc.outside = append(rc.outside, tidyOutsideRepo{key: key, root: root, found: tidyReal(found)})
}

// passedOver turns what discovery passed over into notes, leaving out the
// repositories another source took after all.
func (rc *tidyRepoCollector) passedOver(ctx context.Context) []string {
	var notes []string
	said := map[string]bool{}
	for _, o := range rc.outside {
		if rc.seen[o.key] || said[o.key] {
			continue
		}
		said[o.key] = true
		notes = append(notes, fmt.Sprintf("skipped %s: only its worktree %s is in the folders given; pass %s to sweep it", o.root, o.found, o.root))
	}
	switch len(rc.gone) {
	case 0:
	case 1:
		notes = append(notes, fmt.Sprintf("skipped %s, recorded in Waypoint's state on this machine: no such folder", rc.gone[0]))
	default:
		notes = append(notes, fmt.Sprintf("skipped %d repositories recorded in Waypoint's state on this machine: no such folders (%s, …)", len(rc.gone), rc.gone[0]))
	}
	var under []string
	byRoot := map[string][]string{}
	depth := map[string]int{}
	for _, d := range rc.deep {
		key := fastGitCommonDir(d.path)
		if key == "" {
			pctx, cancel := context.WithTimeout(ctx, tidyAllProbeTimeout)
			if common, err := tidyGitCommonDir(pctx, d.path); err == nil && common != "" {
				key = tidyPathKey(common)
			}
			cancel()
		}
		if key != "" && rc.seen[key] {
			continue
		}
		if _, ok := byRoot[d.under]; !ok {
			under = append(under, d.under)
		}
		byRoot[d.under] = append(byRoot[d.under], d.path)
		depth[d.under] = d.depth
	}
	for _, root := range under {
		deep := byRoot[root]
		if len(deep) == 1 {
			notes = append(notes, fmt.Sprintf("skipped %s: it is more than %d folders below %s; pass it to wp tidy --all to sweep it", deep[0], depth[root], root))
		} else {
			notes = append(notes, fmt.Sprintf("skipped %d repositories more than %d folders below %s (%s, …); pass them to wp tidy --all to sweep them", len(deep), depth[root], root, deep[0]))
		}
	}
	return notes
}

func newTidyRepoCollector() *tidyRepoCollector {
	home, _ := os.UserHomeDir()
	if home != "" {
		home = tidyReal(home)
	}
	skipCache := ""
	if cache, err := os.UserCacheDir(); err == nil && cache != "" {
		skipCache = tidyReal(filepath.Join(cache, "waypoint", "runner"))
	}
	return &tidyRepoCollector{
		seen:      map[string]bool{},
		skipCache: skipCache,
		home:      home,
	}
}

// isBareGitDir reports whether dir looks like a bare git repository directory
// (HEAD file plus objects/ and refs/ directories).
func isBareGitDir(dir string) bool {
	fi, err := os.Stat(filepath.Join(dir, "HEAD")) // #nosec G703 -- checking candidate local git dir
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	return dirExists(filepath.Join(dir, "objects")) && dirExists(filepath.Join(dir, "refs"))
}

// fastGitCommonDir inspects dir/.git without spawning git for standard
// checkouts and linked worktrees. Returns a normalized path key when certain
// and "" otherwise so the caller falls back to git rev-parse.
func fastGitCommonDir(dir string) string {
	dotGit := filepath.Join(dir, ".git")
	fi, err := os.Lstat(dotGit) // #nosec G703 -- inspecting discovered local checkout
	if err != nil {
		return ""
	}
	if fi.IsDir() {
		if _, err := os.Stat(filepath.Join(dotGit, "HEAD")); err == nil { // #nosec G703 -- checking .git/HEAD inside local checkout
			return tidyPathKey(tidyReal(dotGit))
		}
		return ""
	}
	if !fi.Mode().IsRegular() {
		return ""
	}
	f, err := os.Open(dotGit) // #nosec G304 G703 -- reading .git gitfile inside discovered local worktree
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	buf, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(string(buf), "\n")
	gd, ok := strings.CutPrefix(strings.TrimSpace(line), "gitdir:")
	if !ok {
		return ""
	}
	gd = strings.TrimSpace(gd)
	if !filepath.IsAbs(gd) {
		return ""
	}
	wtDir := filepath.Dir(gd)
	if filepath.Base(wtDir) != "worktrees" {
		return ""
	}
	if _, err := os.Stat(filepath.Join(gd, "commondir")); err != nil { // #nosec G703 -- verifying git worktree admin dir
		return ""
	}
	return tidyPathKey(tidyReal(filepath.Dir(wtDir)))
}

func (rc *tidyRepoCollector) addPath(ctx context.Context, p string, opts tidyAddOpts) {
	if p == "" {
		return
	}
	fi, err := os.Stat(p) // #nosec G703 -- checking candidate local repository path
	if err != nil || !fi.IsDir() {
		return
	}
	// State entries (e.g. c.state.Tidy) store --git-common-dir paths like
	// /repo/.git; prefer the parent checkout when present, falling back to p
	// if p itself is a standalone git dir named .git.
	orig := p
	if filepath.Base(p) == ".git" && dirExists(filepath.Dir(p)) {
		p = filepath.Dir(p)
	}
	if fast := fastGitCommonDir(p); fast != "" && rc.seen[fast] {
		return
	}
	pctx, cancel := context.WithTimeout(ctx, tidyAllProbeTimeout)
	defer cancel()

	common, err := tidyGitCommonDir(pctx, p)
	if (err != nil || common == "") && p != orig {
		p = orig
		common, err = tidyGitCommonDir(pctx, p)
	}
	if err != nil || common == "" {
		// If a walked directory has a .git directory of its own that git cannot
		// parse (corrupt/unreadable), still include it so the sweep reports a
		// per-repo error instead of silently hiding it.
		if opts.keepBrokenDir {
			dotGit := filepath.Join(p, ".git")
			if gfi, gerr := os.Lstat(dotGit); gerr == nil && gfi.IsDir() { // #nosec G703 -- checking broken .git dir
				commonPath := tidyReal(dotGit)
				key := tidyPathKey(commonPath)
				if !rc.seen[key] {
					rc.seen[key] = true
					realP := tidyReal(p)
					rc.repos = append(rc.repos, tidyDiscoveredRepo{
						CommonDir: commonPath,
						Root:      realP,
						ScanDir:   realP,
						InfoDir:   realP,
					})
				}
			}
		}
		return
	}
	if opts.skipRunnerCache && rc.skipCache != "" && tidyInside(common, rc.skipCache) {
		if opts.noteRunnerCache {
			rc.notes = append(rc.notes, fmt.Sprintf("skipped %s: it is a clone in Waypoint's runner cache, whose job worktrees the runner sweeps itself; pass it to wp tidy --all to sweep it anyway", common))
		}
		return
	}
	key := tidyPathKey(common)
	if rc.seen[key] {
		return
	}

	wtOut, err := tidyGit(pctx, p, "worktree", "list", "--porcelain")
	if err != nil {
		rc.seen[key] = true
		realP := tidyReal(p)
		rc.repos = append(rc.repos, tidyDiscoveredRepo{
			CommonDir: common,
			Root:      realP,
			ScanDir:   realP,
			InfoDir:   realP,
		})
		return
	}
	wts := parseWorktrees(wtOut)
	if len(wts) == 0 {
		rc.seen[key] = true
		realP := tidyReal(p)
		rc.repos = append(rc.repos, tidyDiscoveredRepo{
			CommonDir: common,
			Root:      realP,
			ScanDir:   realP,
			InfoDir:   realP,
		})
		return
	}
	if !wts[0].bare {
		root := tidyReal(wts[0].path)
		if tidySamePath(root, common) {
			// A --separate-git-dir clone: git lists its git directory as the
			// main worktree. When p is in the main checkout, that is the root.
			if gd, err := tidyGit(pctx, p, "rev-parse", "--absolute-git-dir"); err == nil && tidySamePath(tidyReal(gd), common) {
				if top, err := tidyGit(pctx, p, "rev-parse", "--show-toplevel"); err == nil && top != "" {
					root = tidyReal(top)
				}
			}
		}
		if opts.outside(root, p) {
			rc.skipOutside(key, root, p)
			return
		}
		rc.seen[key] = true
		scanDir := root
		infoDir := root
		if !dirExists(scanDir) {
			// Main checkout is missing (e.g. moved --separate-git-dir repo):
			// run git in the common dir so tidyApply never deletes its own ScanDir.
			scanDir = common
			infoDir = tidyReal(p)
		}
		rc.repos = append(rc.repos, tidyDiscoveredRepo{
			CommonDir: common,
			Root:      root,
			ScanDir:   scanDir,
			InfoDir:   infoDir,
		})
		return
	}
	// Bare repository: only include if it has at least one existing non-bare
	// linked worktree (skip pure bare mirrors like origin.git).
	infoDir := ""
	for _, w := range wts[1:] {
		if !w.bare && !w.prunable && dirExists(w.path) {
			infoDir = tidyReal(w.path)
			break
		}
	}
	if infoDir == "" {
		rc.seen[key] = true
		return
	}
	bareRoot := tidyReal(wts[0].path)
	if opts.outside(bareRoot, p) {
		rc.skipOutside(key, bareRoot, p)
		return
	}
	rc.seen[key] = true
	rc.repos = append(rc.repos, tidyDiscoveredRepo{
		CommonDir: common,
		Root:      bareRoot,
		ScanDir:   bareRoot,
		InfoDir:   infoDir,
		Bare:      true,
	})
}

func walkRelDepth(root, path string) int {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." {
		return 0
	}
	return strings.Count(rel, string(filepath.Separator)) + 1
}

func (rc *tidyRepoCollector) walkRoot(ctx context.Context, root string, maxDepth int, opts tidyAddOpts) {
	root = tidyReal(root)
	if !dirExists(root) {
		return
	}
	// If root itself is a git repo (regular, linked worktree, or bare), handle
	// it directly without descending into its source tree or git objects.
	if _, err := os.Lstat(filepath.Join(root, ".git")); err == nil || isBareGitDir(root) { // #nosec G703 -- checking root/.git
		rc.addPath(ctx, root, opts)
		return
	}
	// Folders the walk couldn't read, said in a note per root rather than
	// dropped silently (repositories below the depth limit go to rc.deep).
	var unread []string
	var unreadErr error
	defer func() {
		if len(unread) > 0 {
			rc.notes = append(rc.notes, fmt.Sprintf("couldn't read %s below %s, so any repository in it wasn't swept (%s: %v)",
				plural1(len(unread), "folder"), root, unread[0], unreadErr))
		}
	}()
	// #nosec G703 -- walking local project roots configured or passed by the user
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() {
				if !errors.Is(err, fs.ErrNotExist) {
					if len(unread) == 0 {
						unreadErr = err
					}
					unread = append(unread, path)
				}
				return filepath.SkipDir
			}
			return nil
		}
		depth := walkRelDepth(root, path)
		if depth > maxDepth {
			if d.IsDir() {
				if _, gerr := os.Lstat(filepath.Join(path, ".git")); gerr == nil || isBareGitDir(path) { // #nosec G703 -- checking .git in walked local root
					rc.deep = append(rc.deep, tidyDeepRepo{under: root, depth: maxDepth, path: path})
				}
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 && !strings.HasPrefix(d.Name(), ".") {
			if _, serr := os.Stat(filepath.Join(path, ".git")); serr == nil || isBareGitDir(path) { // #nosec G703 -- checking symlinked local project checkout
				rc.addPath(ctx, path, opts)
			}
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		if path != root {
			// Always skip .git and .claude internals before inspecting them;
			// also skip top-level dot-directories and non-project folders when
			// walking $HOME itself (e.g. WAYPOINT_RUNNER_ALLOW=~ or wp tidy --all ~).
			if d.Name() == ".git" || d.Name() == ".claude" {
				return filepath.SkipDir
			}
			if rc.home != "" && tidySamePath(filepath.Dir(path), rc.home) {
				if strings.HasPrefix(d.Name(), ".") || homeSkip[strings.ToLower(d.Name())] {
					return filepath.SkipDir
				}
			}
		}
		// Check whether path is itself a git repo before skipping build-artifact
		// directory names, so a project clone named e.g. "target" or "dist" is
		// still discovered while non-repo build folders are skipped.
		if _, gerr := os.Lstat(filepath.Join(path, ".git")); gerr == nil || isBareGitDir(path) { // #nosec G703 -- checking .git in walked local root
			rc.addPath(ctx, path, opts)
			return filepath.SkipDir
		}
		if path != root && !opts.walkWorktreeRoot {
			switch d.Name() {
			// The folders wp kit sync --all (findCheckouts) passes over, so
			// both commands find the same repositories under a root.
			case "node_modules", ".cache", ".venv", "venv", "vendor", "target":
				return filepath.SkipDir
			}
		}
		return nil
	})
}

func isHomeHiddenDir(dir, home string) bool {
	if home == "" || !tidyInside(dir, home) {
		return false
	}
	rel, err := filepath.Rel(tidyPathKey(home), tidyPathKey(dir))
	if err != nil || rel == "." {
		return false
	}
	first := strings.Split(rel, string(filepath.Separator))[0]
	return strings.HasPrefix(first, ".")
}

func expandHomeDir(d, home string) string {
	if home == "" {
		return d
	}
	if d == "~" {
		return home
	}
	if strings.HasPrefix(d, "~/") || strings.HasPrefix(d, `~\`) {
		return filepath.Join(home, d[2:])
	}
	return d
}

// tidyDiscoverRepos finds local project clones and deduplicates them by
// resolved --git-common-dir. When explicitDirs is non-empty, only repositories
// whose main checkout is at or below those directories are discovered; notes
// name the ones skipped because only a worktree of theirs was there.
func tidyDiscoverRepos(ctx context.Context, c *cli, cwd string, explicitDirs []string) ([]tidyDiscoveredRepo, []string) {
	rc := newTidyRepoCollector()

	if len(explicitDirs) > 0 {
		opts := tidyAddOpts{keepBrokenDir: true}
		for _, d := range explicitDirs {
			abs, err := filepath.Abs(expandHomeDir(d, rc.home))
			if err != nil {
				continue
			}
			opts.within = append(opts.within, tidyReal(abs))
		}
		for _, d := range opts.within {
			rc.walkRoot(ctx, d, tidyAllWalkDepth, opts)
		}
		sort.Slice(rc.repos, func(i, j int) bool { return rc.repos[i].Root < rc.repos[j].Root })
		return rc.repos, append(rc.notes, rc.passedOver(ctx)...)
	}

	autoOpts := tidyAddOpts{skipRunnerCache: true, keepBrokenDir: true}
	wtOpts := tidyAddOpts{skipRunnerCache: true}

	// 1. Current working directory (if inside a git repo).
	if cwd != "" {
		rc.addPath(ctx, cwd, tidyAddOpts{skipRunnerCache: true, noteRunnerCache: true})
	}

	// 2. Waypoint runner allowed project roots (WAYPOINT_RUNNER_ALLOW overrides
	// c.state.Runner.Allow, matching wp kit sync --all), falling back to Claude
	// Code work roots when no project root is configured/walked.
	var allowRoots []string
	if env := os.Getenv("WAYPOINT_RUNNER_ALLOW"); env != "" {
		allowRoots = filepath.SplitList(env)
	} else if c != nil && c.state.Runner != nil {
		allowRoots = c.state.Runner.Allow
	}
	t3Worktrees := ""
	if rc.home != "" {
		t3Worktrees = tidyReal(filepath.Join(rc.home, ".t3", "worktrees"))
	}
	walkedAnyAllow := false
	if len(allowRoots) > 0 {
		seenRoots := map[string]bool{}
		for _, raw := range allowRoots {
			if raw == "" {
				continue
			}
			abs, err := filepath.Abs(expandHomeDir(raw, rc.home))
			if err != nil {
				continue
			}
			real := tidyReal(abs)
			rkey := tidyPathKey(real)
			if seenRoots[rkey] {
				continue
			}
			seenRoots[rkey] = true
			if !dirExists(real) {
				rc.notes = append(rc.notes, fmt.Sprintf("skipped the runner's allowed folder %s: no such folder", raw))
				continue
			}
			if filepath.Dir(real) == real {
				rc.notes = append(rc.notes, fmt.Sprintf("skipped the runner's allowed folder %s: it is the whole disk", raw))
				continue
			}
			if rc.skipCache != "" && tidyInside(real, rc.skipCache) {
				continue
			}
			// Handled specifically in step 3 at depth 2 with worktree rules.
			if t3Worktrees != "" && tidyInside(real, t3Worktrees) {
				continue
			}
			// Skip walking hidden harness config dirs under $HOME (e.g. ~/.claude,
			// ~/.gemini/config) which can hold tens of thousands of session files
			// and temporary plugin caches rather than project clones.
			if isHomeHiddenDir(real, rc.home) {
				if _, err := os.Lstat(filepath.Join(real, ".git")); err == nil { // #nosec G703 -- checking direct repo at allowed dir
					rc.addPath(ctx, real, wtOpts)
				}
				continue
			}
			walkedAnyAllow = true
			rc.walkRoot(ctx, real, tidyAllWalkDepth, autoOpts)
		}
	}
	if !walkedAnyAllow && rc.home != "" {
		for _, r := range claudeWorkRoots(claudeDir(""), rc.home) {
			rc.walkRoot(ctx, r, tidyAllWalkDepth, autoOpts)
		}
	}

	// 3. Common worktree roots (~/.t3/worktrees/*) resolved back to their main
	// repository common-dir.
	if t3Worktrees != "" && dirExists(t3Worktrees) {
		t3Opts := wtOpts
		t3Opts.walkWorktreeRoot = true
		rc.walkRoot(ctx, t3Worktrees, tidyAllWorktreesWalkDepth, t3Opts)
	}

	// 4. Repositories previously recorded in Waypoint's local state.
	if c != nil {
		gone := map[string]bool{}
		// note: p records a repository (Tidy, Kit), not a worktree a claim
		// was in, which state drops once it is gone.
		addState := func(p string, note bool) {
			if p == "" || !filepath.IsAbs(p) {
				return
			}
			if !dirExists(p) {
				if !note {
					return
				}
				// A recorded common directory names the checkout above it.
				if filepath.Base(p) == ".git" {
					p = filepath.Dir(p)
				}
				if k := tidyPathKey(p); !gone[k] && !(rc.skipCache != "" && tidyInside(p, rc.skipCache)) {
					gone[k] = true
					rc.gone = append(rc.gone, p)
				}
				return
			}
			real := tidyReal(p)
			if rc.skipCache != "" && tidyInside(real, rc.skipCache) {
				return
			}
			rc.addPath(ctx, real, wtOpts)
		}
		for _, k := range tidyMapKeys(c.state.Tidy) {
			addState(k, true)
		}
		for _, k := range tidyMapKeys(c.state.Claims) {
			addState(k, false)
			if cl := c.state.Claims[k]; cl != nil && cl.Top != "" {
				addState(cl.Top, false)
			}
		}
		for _, k := range tidyMapKeys(c.state.Kit) {
			addState(k, true)
		}
	}

	sort.Slice(rc.repos, func(i, j int) bool { return rc.repos[i].Root < rc.repos[j].Root })
	return rc.repos, append(rc.notes, rc.passedOver(ctx)...)
}

func tidyMapKeys[V any](m map[string]V) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// tidyRepoSlug reads the repository's owner/name slug from its git remote
// using a context-bounded git call (works on both regular and bare repos).
func tidyRepoSlug(ctx context.Context, dir string) string {
	remote, err := tidyGit(ctx, dir, "remote", "get-url", "origin")
	if err != nil || remote == "" {
		if out, rerr := tidyGit(ctx, dir, "remote"); rerr == nil {
			if first := strings.Fields(out); len(first) > 0 && codeindex.CheckRef(first[0]) == nil {
				remote, _ = tidyGit(ctx, dir, "remote", "get-url", first[0])
			}
		}
	}
	if remote == "" {
		return ""
	}
	if r, err := repoFromRemote(remote); err == nil {
		return r
	}
	return ""
}

// tidyHasMirrorFetchRefspec reports whether any configured remote.*.fetch
// refspec writes directly into refs/heads/ (mirror-style refspec where
// `git fetch --prune` would delete unpushed local branches).
func tidyHasMirrorFetchRefspec(ctx context.Context, dir string) bool {
	out, err := tidyGit(ctx, dir, "config", "--get-regexp", `^remote\..*\.fetch$`)
	if err != nil || out == "" {
		return false
	}
	for _, line := range strings.Split(out, "\n") {
		_, spec, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		_, dst, hasColon := strings.Cut(strings.TrimSpace(spec), ":")
		if !hasColon {
			continue
		}
		dst = strings.TrimSpace(dst)
		if dst == "refs/heads/*" || strings.HasPrefix(dst, "refs/heads/") || dst == "refs/*" {
			return true
		}
	}
	return false
}

func tidyApplyOutcome(rep *tidyReport) (removed, failed, kept int) {
	if rep == nil {
		return 0, 0, 0
	}
	for _, r := range rep.Rows {
		if r.Verdict != tidyRemovable || r.Action == "" {
			continue
		}
		switch {
		case strings.HasPrefix(r.Action, "failed:"):
			failed++
		case strings.HasPrefix(r.Action, "kept:"):
			// Safely left in place (a moved branch, a live lock): not a
			// failure, but not done either.
			kept++
		default:
			removed++
			if strings.Contains(r.Action, "branch failed:") {
				failed++
			}
		}
	}
	return removed, failed, kept
}

func isTransportErr(err error) bool {
	if err == nil {
		return false
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne)
}

func tidyAllApplyHint(dirs []string, o tidyAllOpts) string {
	parts := []string{"wp", "tidy", "--all", "--apply"}
	if o.worktrees && !o.branches {
		parts = append(parts, "--worktrees-only")
	} else if o.branches && !o.worktrees {
		parts = append(parts, "--branches-only")
	}
	if slices.ContainsFunc(dirs, func(d string) bool { return strings.HasPrefix(d, "-") }) {
		parts = append(parts, "--")
	}
	for _, d := range dirs {
		if strings.ContainsAny(d, " \t\n\r'\"\\$`!&|;()<>*?[]{}#") {
			parts = append(parts, "'"+strings.ReplaceAll(d, "'", `'\''`)+"'")
		} else {
			parts = append(parts, d)
		}
	}
	return strings.Join(parts, " ")
}

func (c *cli) cmdTidyAll(dirs []string, o tidyAllOpts) error {
	home, _ := os.UserHomeDir()
	for _, d := range dirs {
		expanded := expandHomeDir(d, home)
		if !dirExists(expanded) {
			return c.usage("wp tidy --all: no folder %s", d)
		}
		if abs, err := filepath.Abs(expanded); err == nil {
			if real := tidyReal(abs); filepath.Dir(real) == real {
				return c.usage("wp tidy --all: %s is the whole disk; pass a projects folder instead", d)
			}
		}
	}
	ctx := context.Background()
	cwd, _ := os.Getwd()
	here := tidyCurrentCheckout(ctx, cwd)
	repos, discoverNotes := tidyDiscoverRepos(ctx, c, cwd, dirs)

	activeStage := c.tidyActiveStage()

	res := &tidyAllReport{
		Applied: o.apply,
		Repos:   make([]*tidyAllRepoReport, 0, len(repos)),
		Totals: tidyAllTotals{
			Repos:  len(repos),
			Counts: map[string]int{},
		},
		Notes: discoverNotes,
	}

	loggedIn := c.server() != "" && c.token() != ""
	var globalPRErr error
	if !loggedIn {
		globalPRErr = errors.New("not logged in to Waypoint")
		if len(repos) > 0 {
			res.Notes = append(res.Notes, "Waypoint's merged pull requests unavailable (not logged in to Waypoint): squash and rebase merges aren't recognised")
		}
	}

	type prEntry struct {
		prs []tidyPR
		err error
	}
	prCache := map[string]prEntry{}
	mergedFor := func(slug string) ([]tidyPR, error, bool) {
		if globalPRErr != nil {
			return nil, globalPRErr, true
		}
		if slug == "" {
			return nil, errors.New("the repo has no remote Waypoint can match"), false
		}
		key := strings.ToLower(slug)
		if hit, ok := prCache[key]; ok {
			return hit.prs, hit.err, false
		}
		prs, err := c.tidyMergedPRs(slug)
		if isTransportErr(err) {
			globalPRErr = err
			res.Notes = append(res.Notes, "Waypoint's merged pull requests unavailable ("+err.Error()+"): squash and rebase merges aren't recognised")
			return nil, err, true
		}
		prCache[key] = prEntry{prs: prs, err: err}
		return prs, err, false
	}

	for _, target := range repos {
		rr := &tidyAllRepoReport{
			Root:   target.Root,
			Common: target.CommonDir,
		}
		sctx, scancel := context.WithTimeout(ctx, tidyAllScanTimeout)
		var notes []string
		if o.apply {
			if target.Bare || tidyHasMirrorFetchRefspec(sctx, target.ScanDir) {
				notes = append(notes, "skipped fetch --prune (bare or mirror-refspec repository); judging by local refs as they are")
			} else {
				fctx, fcancel := context.WithTimeout(sctx, tidyAllFetchTimeout)
				if _, err := tidyGit(fctx, target.ScanDir, "fetch", "--prune", "--quiet"); err != nil {
					notes = append(notes, "fetch --prune failed ("+err.Error()+"); judging by the refs as they are")
				}
				fcancel()
			}
		}

		slug := tidyRepoSlug(sctx, target.InfoDir)
		rr.Repo = slug
		merged, perr, globalNote := mergedFor(slug)

		// Capture tidyNow per repo after fetch --prune so worktrees created
		// while earlier repos fetched never get a negative reflog age, and
		// refresh procCwds lazily per repo via a fresh tidySessionEnded closure.
		scanOpts := tidyOpts{
			worktrees:    o.worktrees,
			branches:     o.branches,
			now:          tidyNow(),
			sessionEnded: c.tidySessionEnded(),
			activeStage:  activeStage,
			hereChecked:  true,
			hereTop:      here.top,
			hereCwd:      here.cwd,
		}
		if here.common != "" && tidySamePath(here.common, target.CommonDir) {
			scanOpts.hereBranch = here.branch
		}

		rep, err := tidyScan(sctx, target.ScanDir, merged, scanOpts)
		if err != nil {
			scancel()
			rr.Error = err.Error()
			res.Totals.Errors++
			res.Repos = append(res.Repos, rr)
			continue
		}
		rep.Repo = slug
		if len(notes) > 0 {
			rep.Notes = append(notes, rep.Notes...)
		}
		if perr != nil && !globalNote {
			rep.Notes = append(rep.Notes, "Waypoint's merged pull requests unavailable ("+perr.Error()+"): squash and rebase merges aren't recognised")
		}
		scancel()
		tidyKeepBusy(rep)

		if o.apply {
			// No deadline: see tidyApply. Only the read-only scan above has one.
			tidyApply(ctx, target.ScanDir, rep, scanOpts)
			rr.Removed, rr.Failed, rr.Kept = tidyApplyOutcome(rep)
			res.Totals.Removed += rr.Removed
			res.Totals.Failed += rr.Failed
			res.Totals.Kept += rr.Kept
		}
		if !target.Bare {
			bctx, bcancel := context.WithTimeout(ctx, tidyAllProbeTimeout)
			if n := worktreesBeside(bctx, target.ScanDir, rep); n > 0 {
				rep.Notes = append(rep.Notes, fmt.Sprintf("%d kept worktree(s) sit beside the main checkout: `wp worktree move` puts them under .claude/worktrees/ with their work (WP-563)", n))
			}
			bcancel()
		}

		rr.Report = rep
		for k, v := range rep.Counts {
			res.Totals.Counts[k] += v
		}
		res.Repos = append(res.Repos, rr)
	}

	if c.asJSON {
		if err := c.emitValue(res); err != nil {
			return err
		}
	} else {
		c.println(tidyAllText(res, o.verbose, tidyAllApplyHint(dirs, o)))
	}
	if res.Totals.Errors > 0 || res.Totals.Failed > 0 {
		return exitCode(1)
	}
	return nil
}

func pluralRepo(n int) string {
	if n == 1 {
		return "1 repository"
	}
	return fmt.Sprintf("%d repositories", n)
}

func tidyAllRepoCounts(rr *tidyAllRepoReport, applied bool) string {
	var parts []string
	if applied {
		parts = tidyApplyCounts(rr.Removed, rr.Kept, rr.Failed)
	} else {
		parts = append(parts, fmt.Sprintf("%d removable", rr.Report.Counts[tidyRemovable]))
	}
	for _, v := range []string{tidyKeep, tidyStale, tidyProtected} {
		if n := rr.Report.Counts[v]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, v))
		}
	}
	return strings.Join(parts, ", ")
}

// tidyApplyCounts is what --apply did: removed always, and the removable rows
// it left (kept) or couldn't remove (failed) when there are any.
func tidyApplyCounts(removed, kept, failed int) []string {
	parts := []string{fmt.Sprintf("%d removed", removed)}
	if kept > 0 {
		parts = append(parts, fmt.Sprintf("%d removable left in place", kept))
	}
	if failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", failed))
	}
	return parts
}

// tidyAllText formats the per-repo and aggregate summary for wp tidy --all.
func tidyAllText(res *tidyAllReport, verbose bool, applyCmd string) string {
	if len(res.Repos) == 0 {
		msg := "No local git repositories found."
		for _, n := range res.Notes {
			msg += "\nnote: " + n
		}
		return msg
	}
	var b strings.Builder
	for _, rr := range res.Repos {
		label := rr.Root
		if rr.Repo != "" {
			label = rr.Repo + " (" + rr.Root + ")"
		}
		if rr.Error != "" && rr.Report == nil {
			fmt.Fprintf(&b, "%s: error: %s\n", label, rr.Error)
			continue
		}
		rep := rr.Report
		var showRows []*tidyRow
		if verbose {
			showRows = rep.Rows
		} else {
			for _, r := range rep.Rows {
				if r.Verdict == tidyRemovable {
					showRows = append(showRows, r)
				}
			}
		}
		counts := tidyAllRepoCounts(rr, res.Applied)
		if !verbose && len(showRows) == 0 && len(rep.Notes) == 0 && rr.Error == "" {
			fmt.Fprintf(&b, "%s: %s (default branch: %s)\n", label, counts, rep.Default)
			continue
		}
		b.WriteString(label + "\n")
		displayed := showRows
		if !verbose && !res.Applied && len(displayed) > tidyRowCap {
			displayed = displayed[:tidyRowCap]
		}
		w := 0
		for _, r := range displayed {
			w = max(w, len(r.name()))
		}
		w = min(w, 60)
		for _, r := range displayed {
			fmt.Fprintf(&b, "  %-9s %-8s %-*s  %s", strings.ToUpper(r.Verdict), r.Kind, w, r.name(), r.Reason)
			if r.Action != "" {
				fmt.Fprintf(&b, "  -> %s", r.Action)
			}
			b.WriteString("\n")
		}
		if len(displayed) < len(showRows) {
			fmt.Fprintf(&b, "  +%d more (-v)\n", len(showRows)-len(displayed))
		}
		fmt.Fprintf(&b, "  %s (default branch: %s)\n", counts, rep.Default)
		if rr.Error != "" {
			b.WriteString("  error: " + rr.Error + "\n")
		}
		for _, n := range rep.Notes {
			b.WriteString("  note: " + n + "\n")
		}
	}

	t := res.Totals
	var totalParts []string
	if res.Applied {
		totalParts = tidyApplyCounts(t.Removed, t.Kept, t.Failed)
	} else {
		totalParts = append(totalParts, fmt.Sprintf("%d removable", t.Counts[tidyRemovable]))
	}
	for _, v := range []string{tidyKeep, tidyStale, tidyProtected} {
		if n := t.Counts[v]; n > 0 {
			totalParts = append(totalParts, fmt.Sprintf("%d %s", n, v))
		}
	}
	if t.Errors > 0 {
		totalParts = append(totalParts, plural1(t.Errors, "error"))
	}
	fmt.Fprintf(&b, "\nTotal across %s: %s.\n", pluralRepo(t.Repos), strings.Join(totalParts, ", "))
	for _, n := range res.Notes {
		b.WriteString("note: " + n + "\n")
	}
	if !res.Applied && t.Counts[tidyRemovable] > 0 {
		if applyCmd == "" {
			applyCmd = "wp tidy --all --apply"
		}
		b.WriteString("Remove the removable ones: " + applyCmd + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}
