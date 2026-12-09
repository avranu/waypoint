package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Verdicts.
const (
	tidyRemovable = "removable"
	tidyKeep      = "keep"
	tidyProtected = "protected"
	tidyStale     = "stale"
)

const tidyStaleAfter = 30 * 24 * time.Hour

// tidyQuiet is how long a merged branch or worktree must have been left alone
// before it is removable: a worktree an agent just made from the default
// branch has nothing of its own yet and is "merged" until it commits.
const tidyQuiet = 2 * time.Hour

// touchedAgo is how long since the newest of refs' reflogs (read in dir)
// moved; -1 when there is no reflog to say.
func touchedAgo(ctx context.Context, dir string, now time.Time, refs ...string) time.Duration {
	newest := time.Duration(-1)
	for _, ref := range refs {
		if ref == "" {
			continue
		}
		out, err := tidyGit(ctx, dir, "reflog", "show", "-1", "--format=%ct", ref)
		if err != nil {
			continue
		}
		if ts, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64); err == nil {
			d := now.Sub(time.Unix(ts, 0))
			if d < 0 {
				d = 0
			}
			if newest < 0 || d < newest {
				newest = d
			}
		}
	}
	return newest
}

// tidyNow is tidy's clock (a seam for tests).
var tidyNow = time.Now

var tidyCmd = &command{
	name: "tidy", group: "Code and CI", args: "[--all [DIR...]] [--apply] [--explain BRANCH] [--worktrees-only|--branches-only] [--remote]",
	summary: "list merged local branches and worktrees; --apply removes them",
	about: `Gives each local branch and worktree a verdict and reason: removable
(merged, clean, nothing unpushed, not where you or a process are, not
locked), keep (needs
a person), protected (default branch, release/*, where you are), stale
(unmerged, no commit for 30 days; reported, never removed). Merged includes
squash and rebase merges Waypoint knows of. Anything touched in the last two
hours is kept. An unmerged worktree is removable too when it is clean, every
commit is on a remote, no process is in it, and every session Waypoint
recorded in it on this machine has ended; its branch stays.

Only reads until --apply: it fetches --prune, removes removable worktrees
(never --force) and deletes their branches. Remote branches are never touched.
--all sweeps the local repositories wp can find (or those under DIRs):
the current one, those up to 4 folders below the runner's allowed folders
(else Claude Code's work folders), those of ~/.t3/worktrees, and those
recorded in Waypoint's state on this machine; not the runner's own cache.
Each is swept once (by git common directory), dry-run by default and
removing with --apply; what it passed over and per-repo errors are noted
without aborting the sweep. Pass DIRs for repositories elsewhere.
--remote lists the forge's branches Waypoint's daily sweep deletes or keeps.
--explain BRANCH lists every rule for it.`,
	examples: []string{"wp tidy --apply", "wp tidy --all", "wp tidy --all --apply", "wp tidy --explain wp-12-calmer-ui", "wp tidy --remote"},
	run:      cmdTidy,
}

// tidyRow is one worktree or branch with its verdict.
type tidyRow struct {
	Kind      string   `json:"kind"` // worktree or branch
	Branch    string   `json:"branch,omitempty"`
	Path      string   `json:"path,omitempty"`
	Tip       string   `json:"tip,omitempty"`
	Verdict   string   `json:"verdict"`
	Reason    string   `json:"reason"`
	MergedBy  string   `json:"merged_by,omitempty"` // "origin/main" or "PR #12"
	Checks    []string `json:"checks,omitempty"`    // every rule, for --explain
	Action    string   `json:"action,omitempty"`    // after --apply
	idle      time.Duration
	prunable  bool
	staleLock string
	stays     string
	dirty     string
	unpushed  int
}

func (r *tidyRow) name() string {
	switch {
	case r.Kind == "worktree" && r.Branch != "":
		return r.Path + " (" + r.Branch + ")"
	case r.Kind == "worktree":
		return r.Path
	}
	return r.Branch
}

// tidyPR is a merged pull request, as far as tidy needs it.
type tidyPR struct {
	Number  int    `json:"number"`
	HeadRef string `json:"head_ref"`
	HeadSHA string `json:"head_sha"`
	Base    string `json:"base_ref"`
	State   string `json:"state"`
}

// tidyReport is what wp tidy found.
type tidyReport struct {
	Repo    string         `json:"repo,omitempty"`
	Default string         `json:"default_branch"`
	Rows    []*tidyRow     `json:"rows"`
	Counts  map[string]int `json:"counts"`
	Notes   []string       `json:"notes,omitempty"`
}

// tidyOpts select what a scan covers.
type tidyOpts struct {
	worktrees, branches bool
	now                 time.Time
	quick               bool
	ended               string
	worktreeBranches    bool
	noPrune             bool
	sessionEnded        func(path, branch string) bool
	activeStage         func(path, branch string) string
	intoDefault         bool
	// When hereChecked is true, hereTop/hereCwd/hereBranch identify the caller's
	// real current checkout rather than dir (used by wp tidy --all so scanning
	// from another repo's root protects the caller's actual worktree, including
	// when cwd is inside a submodule or nested repo, and does not mark every
	// other repo's checkout as "the worktree you are in").
	hereChecked bool
	hereTop     string
	hereCwd     string
	hereBranch  string
}

// tidyGit runs git in dir; stdout trimmed.
func tidyGit(ctx context.Context, dir string, args ...string) (string, error) {
	return tidyGitEnv(ctx, dir, nil, args...)
}

// tidyGitEnv is tidyGit with extra environment.
func tidyGitEnv(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...) // #nosec G204 G702 -- fixed git subcommands; dir is the user's repo
	cmd.Env = append(append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "GIT_OPTIONAL_LOCKS=0"), env...)
	// Cancelled, git gets SIGTERM first, as on Ctrl-C, so it removes the
	// lock files it holds (packed-refs.lock, index.lock, ref locks); a SIGKILL
	// would leave them behind and block later git commands in the repository.
	cmd.Cancel = func() error { return tidyInterrupt(cmd.Process) }
	cmd.WaitDelay = 5 * time.Second
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(errb.String()); msg != "" {
			return "", fmt.Errorf("git %s: %s", args[0], msg)
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return strings.TrimRight(out.String(), "\n"), nil
}

// tidyInterrupt asks a cancelled git to stop the way Ctrl-C does (SIGTERM),
// so it cleans up its lock files; Windows has no such signal, so it kills.
func tidyInterrupt(p *os.Process) error {
	if runtime.GOOS == "windows" {
		return p.Kill()
	}
	return p.Signal(syscall.SIGTERM)
}

// tidyWorktree is one entry of git worktree list.
type tidyWorktree struct {
	path, head, branch string
	locked, prunable   bool
	lockReason         string
	bare, main         bool
}

func parseWorktrees(porcelain string) []tidyWorktree {
	var out []tidyWorktree
	var cur *tidyWorktree
	for _, line := range strings.Split(porcelain, "\n") {
		key, val, _ := strings.Cut(line, " ")
		switch key {
		case "worktree":
			out = append(out, tidyWorktree{path: val})
			cur = &out[len(out)-1]
		case "HEAD":
			cur.head = val
		case "branch":
			cur.branch = strings.TrimPrefix(val, "refs/heads/")
		case "locked":
			cur.locked = true
			cur.lockReason = strings.TrimSpace(val)
		case "prunable":
			cur.prunable = true
		case "bare":
			cur.bare = true
		}
	}
	if len(out) > 0 {
		out[0].main = true
	}
	return out
}

// tidyScan judges the branches and worktrees of the repo containing dir.
// merged are the pull requests Waypoint knows merged (may be nil).
func tidyScan(ctx context.Context, dir string, merged []tidyPR, o tidyOpts) (*tidyReport, error) {
	g := func(args ...string) (string, error) { return tidyGit(ctx, dir, args...) }
	if o.now.IsZero() {
		o.now = time.Now()
	}
	top := ""
	if !o.hereChecked {
		var err error
		top, err = g("rev-parse", "--show-toplevel")
		if err != nil {
			return nil, fmt.Errorf("not in a git repository")
		}
		top = tidyReal(top)
	} else {
		if _, err := g("rev-parse", "--git-dir"); err != nil {
			return nil, fmt.Errorf("not in a git repository")
		}
		top = o.hereTop
	}
	rep := &tidyReport{Counts: map[string]int{}}

	def := ""
	if ref, err := g("symbolic-ref", "-q", "--short", "refs/remotes/origin/HEAD"); err == nil {
		def = strings.TrimPrefix(ref, "origin/")
	}
	has := func(ref string) bool { _, err := g("rev-parse", "-q", "--verify", ref+"^{commit}"); return err == nil }
	if def == "" {
		for _, c := range []string{"main", "master", "trunk"} {
			if has("refs/heads/" + c) {
				def = c
				break
			}
		}
	}
	if def == "" {
		return nil, fmt.Errorf("can't tell the default branch (no origin/HEAD, no main or master)")
	}
	rep.Default = def
	base := "refs/heads/" + def
	if has("refs/remotes/origin/" + def) {
		base = "refs/remotes/origin/" + def
	} else {
		rep.Notes = append(rep.Notes, "no origin/"+def+": merged is judged against the local "+def)
	}

	curBranch := o.hereBranch
	if !o.hereChecked {
		curBranch, _ = g("symbolic-ref", "-q", "--short", "HEAD")
	}

	wtOut, err := g("worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	wts := parseWorktrees(wtOut)
	common, _ := g("rev-parse", "--path-format=absolute", "--git-common-dir")
	byBranch := map[string]*tidyWorktree{}
	for i := range wts {
		if wts[i].branch != "" && !wts[i].prunable {
			byBranch[wts[i].branch] = &wts[i]
		}
	}

	type branchInfo struct {
		tip  string
		idle time.Duration
	}
	branches := map[string]branchInfo{}
	var names []string
	if out, err := g("for-each-ref", "--format=%(refname:short)%09%(objectname)%09%(committerdate:unix)", "refs/heads"); err == nil && out != "" {
		for _, line := range strings.Split(out, "\n") {
			f := strings.Split(line, "\t")
			if len(f) < 3 {
				continue
			}
			ts, _ := strconv.ParseInt(f[2], 10, 64)
			branches[f[0]] = branchInfo{tip: f[1], idle: o.now.Sub(time.Unix(ts, 0))}
			names = append(names, f[0])
		}
	}
	sort.Strings(names)

	isAncestor := func(a, b string) bool {
		if strings.HasPrefix(a, "-") || strings.HasPrefix(b, "-") {
			return false
		}
		_, err := g("merge-base", "--is-ancestor", a, b)
		return err == nil
	}
	inBase := map[string]bool{}
	if out, err := g("for-each-ref", "--merged="+base, "--format=%(refname:short)", "refs/heads"); err == nil && out != "" {
		for _, n := range strings.Split(out, "\n") {
			inBase[n] = true
		}
	}
	judge := func(branch, tip string) (by string, checks []string) {
		inBaseNow := false
		if branch != "" {
			inBaseNow = inBase[branch] && branches[branch].tip == tip
		} else {
			inBaseNow = isAncestor(tip, base)
		}
		if inBaseNow {
			checks = append(checks, "merged: the tip is in "+strings.TrimPrefix(base, "refs/remotes/"))
			return strings.TrimPrefix(strings.TrimPrefix(base, "refs/remotes/"), "refs/heads/"), checks
		}
		checks = append(checks, "merged: the tip is not in "+strings.TrimPrefix(base, "refs/remotes/"))
		if branch == "" {
			return "", checks
		}
		for _, pr := range merged {
			if pr.HeadRef != branch || pr.HeadSHA == "" || (o.intoDefault && pr.Base != def) {
				continue
			}
			switch {
			case pr.HeadSHA == tip:
				checks = append(checks, fmt.Sprintf("merged: pull request #%d merged this very commit", pr.Number))
				return fmt.Sprintf("PR #%d", pr.Number), checks
			case isAncestor(tip, pr.HeadSHA):
				checks = append(checks, fmt.Sprintf("merged: the tip is behind pull request #%d's merged head", pr.Number))
				return fmt.Sprintf("PR #%d", pr.Number), checks
			default:
				checks = append(checks, fmt.Sprintf("merged: pull request #%d merged, but this branch has commits it didn't have", pr.Number))
			}
		}
		return "", checks
	}
	unpushed := func(tip string) int {
		if o.quick {
			return 0
		}
		out, err := g("rev-list", "--count", tip, "--not", "--remotes")
		n, _ := strconv.Atoi(out)
		if err != nil {
			return 1
		}
		return n
	}
	protectedName := func(b string) string {
		switch {
		case b == def:
			return "the default branch"
		case strings.HasPrefix(b, "release/"):
			return "a release branch"
		}
		return ""
	}

	type facts struct {
		branch, tip      string
		by               string
		checks           []string
		dirty            string
		locked           bool
		inUse            string
		idle             time.Duration
		unpushedN        int
		checkedOutIn     string
		detachedUnmerged bool
		touched          time.Duration
		ended            bool
	}
	decide := func(f facts) (verdict, reason string) {
		switch {
		case f.inUse != "":
			return tidyProtected, f.inUse
		case f.branch != "" && protectedName(f.branch) != "":
			return tidyProtected, protectedName(f.branch)
		case f.locked:
			return tidyKeep, "worktree is locked"
		case f.dirty != "":
			return tidyKeep, f.dirty
		case f.checkedOutIn != "":
			return tidyKeep, "checked out in " + f.checkedOutIn
		case f.by != "" && !f.ended && f.touched >= 0 && f.touched < tidyQuiet:
			return tidyKeep, fmt.Sprintf("active: moved %d min ago", int(f.touched.Minutes()))
		case f.by != "":
			return tidyRemovable, "merged (" + f.by + "), clean, nothing unpushed"
		case f.unpushedN > 0:
			return tidyKeep, fmt.Sprintf("%d commit%s not pushed anywhere", f.unpushedN, plural(f.unpushedN))
		case f.ended && f.branch != "":
			return tidyRemovable, "its session is finished, clean, all pushed; the branch stays"
		case f.idle > tidyStaleAfter:
			return tidyStale, fmt.Sprintf("unmerged, no commit for %d days", int(f.idle.Hours()/24))
		case f.detachedUnmerged:
			return tidyKeep, "detached HEAD not in " + def
		}
		return tidyKeep, "unmerged"
	}

	if o.worktrees {
		for _, w := range wts {
			if w.bare {
				continue
			}
			row := &tidyRow{Kind: "worktree", Path: w.path, Branch: w.branch, Tip: w.head}
			staleWhy := ""
			if w.locked {
				if gone, why := lockJudge(common, w); gone {
					staleWhy = why
					row.staleLock = w.lockReason
				}
			}
			locked := w.locked && staleWhy == ""
			f := facts{branch: w.branch, tip: w.head, locked: locked, ended: o.ended != "" && tidyReal(w.path) == o.ended}
			if bi, ok := branches[w.branch]; ok {
				f.idle = bi.idle
			}
			if w.main {
				f.inUse = "the main checkout"
			}
			wReal := tidyReal(w.path)
			if (top != "" && tidySamePath(wReal, top)) || (o.hereCwd != "" && tidyInside(o.hereCwd, wReal)) {
				f.inUse = "the worktree you are in"
			}
			if f.inUse == "" && o.activeStage != nil {
				if why := o.activeStage(w.path, w.branch); why != "" {
					f.inUse = why
				}
			}
			if w.prunable || (w.locked && !dirExists(w.path)) {
				row.prunable = true
				row.Verdict, row.Reason = tidyRemovable, "the directory is gone (git worktree prune)"
				row.Checks = []string{"directory: missing, nothing to lose"}
				if locked {
					row.Verdict, row.Reason = tidyKeep, "worktree is locked"
				} else if staleWhy != "" {
					row.Checks = append(row.Checks, "lock: owner gone ("+staleWhy+")")
				}
				rep.Rows = append(rep.Rows, row)
				continue
			}
			f.by, f.checks = judge(w.branch, w.head)
			f.touched = -1
			if f.by != "" {
				f.touched = touchedAgo(ctx, w.path, o.now, "HEAD", branchRef(w.branch))
			}
			f.dirty = tidyDirty(ctx, w.path)
			if f.dirty == "" {
				f.checks = append(f.checks, "clean: nothing modified, staged, untracked or in progress")
			} else {
				f.checks = append(f.checks, "clean: no, "+f.dirty)
			}
			if f.by == "" {
				f.unpushedN = unpushed(w.head)
				f.detachedUnmerged = w.branch == ""
				if !f.ended && !o.quick && o.sessionEnded != nil && f.unpushedN == 0 && f.dirty == "" && w.branch != "" &&
					!f.locked && f.inUse == "" && protectedName(w.branch) == "" && o.sessionEnded(w.path, w.branch) {
					f.ended = true
					f.checks = append(f.checks, "sessions: every one that worked here has ended, and no process is in it")
				}
			}
			f.checks = append(f.checks, fmt.Sprintf("unpushed: %d commits on no remote", f.unpushedN),
				fmt.Sprintf("locked: %v", f.locked), "in use: "+cmpStr(f.inUse, "no"))
			if staleWhy != "" {
				f.checks = append(f.checks, "lock: owner gone ("+staleWhy+")")
			}
			row.Verdict, row.Reason = decide(f)
			row.MergedBy, row.Checks, row.idle = f.by, f.checks, f.idle
			row.dirty, row.unpushed = f.dirty, f.unpushedN
			if row.Verdict == tidyKeep && !f.locked {
				switch {
				case f.dirty != "":
					row.stays = "uncommitted"
				case f.unpushedN > 0:
					row.stays = "unpushed"
				}
			}
			rep.Rows = append(rep.Rows, row)
		}
	}
	if o.branches {
		for _, b := range names {
			bi := branches[b]
			w := byBranch[b]
			if w != nil && o.worktrees {
				continue
			}
			row := &tidyRow{Kind: "branch", Branch: b, Tip: bi.tip}
			f := facts{branch: b, tip: bi.tip, idle: bi.idle}
			f.by, f.checks = judge(b, bi.tip)
			f.touched = -1
			if f.by != "" {
				f.touched = touchedAgo(ctx, dir, o.now, "refs/heads/"+b)
			}
			if f.by == "" {
				f.unpushedN = unpushed(bi.tip)
			}
			f.checks = append(f.checks, fmt.Sprintf("unpushed: %d commits on no remote", f.unpushedN))
			if curBranch != "" && b == curBranch {
				f.inUse = "the branch you are on"
			}
			if w != nil {
				f.checkedOutIn = w.path
				f.checks = append(f.checks, "checked out in "+w.path)
				if w.main {
					f.inUse = "checked out in the main checkout"
				}
			}
			if f.inUse == "" && o.activeStage != nil {
				if why := o.activeStage("", b); why != "" {
					f.inUse = why
				}
			}
			row.Verdict, row.Reason = decide(f)
			row.MergedBy, row.Checks, row.idle = f.by, f.checks, f.idle
			row.unpushed = f.unpushedN
			rep.Rows = append(rep.Rows, row)
		}
	}
	sort.SliceStable(rep.Rows, func(i, j int) bool {
		a, b := rep.Rows[i], rep.Rows[j]
		if ra, rb := tidyRank(a.Verdict), tidyRank(b.Verdict); ra != rb {
			return ra < rb
		}
		if a.Kind != b.Kind {
			return a.Kind == "worktree"
		}
		return a.name() < b.name()
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, r := range rep.Rows {
		rep.Counts[r.Verdict]++
	}
	return rep, nil
}

func tidyRank(v string) int {
	switch v {
	case tidyRemovable:
		return 0
	case tidyKeep:
		return 1
	case tidyStale:
		return 2
	}
	return 3
}

func tidyReal(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// tidyDirty says what is uncommitted in the worktree at path; empty when
// nothing is. Ignored files don't count (git status leaves them out).
func tidyDirty(ctx context.Context, path string) string {
	if _, err := os.Stat(path); err != nil {
		return "the directory can't be read"
	}
	out, err := tidyGit(ctx, path, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return "git status failed"
	}
	if out != "" {
		var untracked, changed int
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, "??") {
				untracked++
			} else {
				changed++
			}
		}
		var bits []string
		if changed > 0 {
			bits = append(bits, fmt.Sprintf("%d modified file%s", changed, plural(changed)))
		}
		if untracked > 0 {
			bits = append(bits, fmt.Sprintf("%d untracked file%s", untracked, plural(untracked)))
		}
		return strings.Join(bits, ", ")
	}
	for _, p := range []string{"rebase-merge", "rebase-apply", "MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "BISECT_LOG"} {
		gp, err := tidyGit(ctx, path, "rev-parse", "--git-path", p)
		if err != nil {
			continue
		}
		if !filepath.IsAbs(gp) {
			gp = filepath.Join(path, gp)
		}
		if _, err := os.Stat(gp); err == nil {
			return "a " + strings.ToLower(strings.SplitN(p, "_", 2)[0]) + " is in progress"
		}
	}
	return ""
}

// tidyMergedPRs asks Waypoint for the repo's merged pull requests (the last
// year's, up to the server's cap).
func (c *cli) tidyMergedPRs(repo string) ([]tidyPR, error) {
	return c.tidyPulls(repo, "merged")
}

// tidyPulls asks Waypoint for the repo's pull requests in a state (the last
// year's, up to the server's cap).
func (c *cli) tidyPulls(repo, state string) ([]tidyPR, error) {
	if repo == "" {
		return nil, fmt.Errorf("the repo has no remote Waypoint can match")
	}
	if c.server() == "" || c.token() == "" {
		return nil, fmt.Errorf("not logged in to Waypoint")
	}
	q := url.Values{"state": {state}, "repo": {repo}, "days": {"366"}}
	raw, err := c.call("GET", "/api/v1/pulls?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	var list struct {
		Pulls []tidyPR `json:"pulls"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	return list.Pulls, nil
}

// tidyApplyOpTimeout is how long tidyApply waits for one git command before it
// stops waiting. It never kills the command: a `git worktree remove` cut off
// mid-run leaves a half-deleted checkout and a killed ref update can leave a
// stale lock file, so a command still running then is left to finish on its
// own and the rest of that repository is kept for the next run. (A variable for
// tests.)
var tidyApplyOpTimeout = 2 * time.Minute

// errTidyGitStillRunning is a git command tidyApply stopped waiting for; it was
// not killed and goes on in the background.
var errTidyGitStillRunning = errors.New("still running; left to finish on its own")

// tidyGitUnkilled runs git in dir and waits until it exits, wait passes or ctx
// is done, whichever comes first. It never signals git: if git is still running
// when wp stops waiting it carries on by itself (its output goes to files, not
// pipes, so it can't die of a closed pipe) and the error wraps
// errTidyGitStillRunning.
func tidyGitUnkilled(ctx context.Context, dir string, wait time.Duration, args ...string) (string, error) {
	outF, err := os.CreateTemp("", "wp-tidy-out-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = outF.Close(); _ = os.Remove(outF.Name()) }()
	errF, err := os.CreateTemp("", "wp-tidy-err-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = errF.Close(); _ = os.Remove(errF.Name()) }()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...) // #nosec G204 G702 -- fixed git subcommands; dir is the user's repo
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "GIT_OPTIONAL_LOCKS=0")
	cmd.Stdout, cmd.Stderr = outF, errF
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	var runErr error
	select {
	case runErr = <-done:
	case <-timer.C:
		return "", fmt.Errorf("git %s: %w (waited %s)", args[0], errTidyGitStillRunning, wait)
	case <-ctx.Done():
		return "", fmt.Errorf("git %s: %w (%v)", args[0], errTidyGitStillRunning, ctx.Err())
	}
	out, _ := os.ReadFile(outF.Name())  // #nosec G304 -- our own temp file
	errb, _ := os.ReadFile(errF.Name()) // #nosec G304 -- our own temp file
	if runErr != nil {
		if msg := strings.TrimSpace(string(errb)); msg != "" {
			return "", fmt.Errorf("git %s: %s", args[0], msg)
		}
		return "", fmt.Errorf("git %s: %w", args[0], runErr)
	}
	return strings.TrimRight(string(out), "\n"), nil
}

// tidyKeepBusy keeps the removable worktrees a process is in: removing one
// would pull its folder out from under that process. When wp can't see
// processes' folders (no /proc) a note says the worktrees weren't checked.
func tidyKeepBusy(rep *tidyReport) {
	var rows []*tidyRow
	for _, r := range rep.Rows {
		if r.Kind == "worktree" && r.Verdict == tidyRemovable && !r.prunable {
			rows = append(rows, r)
		}
	}
	if len(rows) == 0 {
		return
	}
	cwds, err := procCwds()
	if err != nil {
		rep.Notes = append(rep.Notes, "can't see which folders processes are in ("+err.Error()+"): removable worktrees weren't checked for one")
		return
	}
	for i, d := range cwds {
		cwds[i] = tidyReal(d)
	}
	for _, r := range rows {
		p := tidyReal(r.Path)
		if !slices.ContainsFunc(cwds, func(d string) bool { return inside(d, p) }) {
			continue
		}
		rep.Counts[tidyRemovable]--
		rep.Counts[tidyKeep]++
		r.Verdict, r.Reason = tidyKeep, "a process is in it"
		r.Checks = append(r.Checks, "process: one is in it now")
	}
}

// tidyRecordLeft updates the SessionStart hint's count for the repository
// whose common git directory is common to what --apply left removable, so
// the hint doesn't repeat a count from before the removal for a day.
func (c *cli) tidyRecordLeft(common string, rep *tidyReport) {
	if len(c.state.Tidy) == 0 {
		return
	}
	_, failed, kept := tidyApplyOutcome(rep)
	now := tidyNow()
	_ = c.updateState(func(s *State) {
		for k, v := range s.Tidy {
			if v != nil && tidySamePath(tidyReal(k), common) {
				v.At, v.Removable = now, failed+kept
			}
		}
	})
}

// errTidyGitNotStarted is a git command tidyApply didn't start because its
// deadline had passed.
var errTidyGitNotStarted = errors.New("not started")

// tidyApply removes the removable rows. It never touches anything else, and
// re-reads a branch's tip right before deleting it. Every wait in it ends at
// ctx's deadline: past it no git command is started (but the one putting back
// a lock it took off), none is waited for, and none is killed (see
// tidyGitUnkilled); the small lock reads and unlocks before a removal are
// interrupted with SIGTERM at worst, which git cleans up after.
func tidyApply(ctx context.Context, dir string, rep *tidyReport, o tidyOpts) {
	// stalled is set once a git command was left running: the repository is
	// mid-change, so nothing more is started in it.
	stalled := ""
	run := func(args ...string) (string, error) {
		out, err := tidyGitUnkilled(ctx, dir, tidyApplyOpTimeout, args...)
		if errors.Is(err, errTidyGitStillRunning) {
			stalled = "git " + strings.Join(args[:min(2, len(args))], " ")
		}
		return out, err
	}
	g := func(args ...string) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("git %s: %w (%v)", args[0], errTidyGitNotStarted, err)
		}
		return run(args...)
	}
	// stopped is an error that says nothing about the repository: git was
	// left running or never started.
	stopped := func(err error) bool {
		return errors.Is(err, errTidyGitStillRunning) || errors.Is(err, errTidyGitNotStarted)
	}
	lockCtx := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(ctx, tidyApplyOpTimeout)
	}
	deleteBranch := func(r *tidyRow) string {
		tip, err := g("rev-parse", "--verify", "-q", "refs/heads/"+r.Branch)
		if stopped(err) {
			return "kept: " + err.Error()
		}
		if err != nil || tip != r.Tip {
			return "kept: the branch moved since the scan"
		}
		if _, err := g("branch", "-D", "--", r.Branch); err != nil {
			return "failed: " + err.Error()
		}
		return "deleted"
	}
	var prunedRows []*tidyRow
	for _, r := range rep.Rows {
		if r.Verdict != tidyRemovable {
			continue
		}
		if stalled != "" {
			r.Action = "kept: an earlier " + stalled + " in this repository is still running"
			continue
		}
		if err := ctx.Err(); err != nil {
			r.Action = "kept: " + err.Error()
			continue
		}
		switch {
		case r.Kind == "worktree" && r.prunable:
			if o.noPrune {
				continue
			}
			if r.staleLock != "" {
				opCtx, cancel := lockCtx()
				_, err := unlockJudged(opCtx, dir, r.Path, r.staleLock)
				cancel()
				if err != nil {
					r.Action = "kept: " + err.Error()
					continue
				}
			}
			prunedRows = append(prunedRows, r)
		case r.Kind == "worktree":
			release := func() {}
			if r.staleLock != "" {
				opCtx, cancel := lockCtx()
				rel, common, err := holdReclaim(opCtx, dir)
				if err == nil {
					_, err = unlockHeld(opCtx, dir, common, r.Path, &r.staleLock)
				}
				cancel()
				if err != nil {
					if rel != nil {
						rel()
					}
					r.Action = "kept: " + err.Error()
					continue
				}
				release = rel
			}
			if _, err := g("worktree", "remove", r.Path); err != nil {
				if r.staleLock != "" && !errors.Is(err, errTidyGitStillRunning) {
					// Put the lock back: it is what keeps the worktree safe from
					// the next sweep. It is started even past the deadline, and
					// like every other git here waited for only until then and
					// never killed, so git finishes writing it on its own.
					_, _ = run(relockArgs(r.Path, r.staleLock)...)
				}
				release()
				switch {
				case errors.Is(err, errTidyGitNotStarted):
					r.Action = "kept: " + err.Error()
				case errors.Is(err, errTidyGitStillRunning):
					r.Action = "failed: " + err.Error() + "; run wp tidy again once it has finished"
				default:
					r.Action = "failed: " + err.Error()
				}
				continue
			}
			release()
			r.Action = "removed"
			if r.Branch != "" && r.MergedBy != "" && (o.branches || o.worktreeBranches) {
				r.Action += ", branch " + deleteBranch(r)
			}
		default:
			r.Action = deleteBranch(r)
		}
	}
	if !o.noPrune {
		keep := ""
		if stalled != "" {
			keep = "an earlier " + stalled + " in this repository is still running"
		} else if err := ctx.Err(); err != nil {
			keep = err.Error()
		}
		if keep != "" {
			for _, r := range prunedRows {
				r.Action = "kept: " + keep
			}
		} else if _, err := g("worktree", "prune"); err != nil {
			for _, r := range prunedRows {
				r.Action = "failed: " + err.Error()
			}
		} else {
			for _, r := range prunedRows {
				r.Action = "pruned"
			}
		}
	}
}

func cmdTidy(c *cli, args []string) error {
	fs := c.flags()
	all := fs.Bool("all", false, "sweep every local project repository (or repositories under DIRs)")
	apply := fs.Bool("apply", false, "remove what is removable")
	explain := fs.String("explain", "", "list every rule for this `BRANCH` or path")
	wtOnly := fs.Bool("worktrees-only", false, "only worktrees")
	brOnly := fs.Bool("branches-only", false, "only branches")
	remote := fs.Bool("remote", false, "list the forge branches the daily sweep deletes or keeps")
	verbose := fs.Bool("verbose", false, "list every row (default: the first 12)")
	short(fs, "v", "verbose")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if *remote {
		if *all || *apply || *explain != "" || *wtOnly || *brOnly || len(pos) > 0 {
			return c.usage("--remote only lists: Waypoint's sweep deletes the branches (no --all, --apply, --explain, --worktrees-only, --branches-only or arguments)")
		}
		return c.tidyRemote()
	}
	if *wtOnly && *brOnly {
		return c.usage("--worktrees-only and --branches-only exclude each other")
	}
	if *all {
		if *explain != "" {
			return c.usage("--all cannot be combined with --explain")
		}
		return c.cmdTidyAll(pos, tidyAllOpts{
			apply:     *apply,
			worktrees: !*brOnly,
			branches:  !*wtOnly,
			verbose:   *verbose,
		})
	}
	if len(pos) > 0 {
		return c.usage("wp tidy takes no arguments (use --explain BRANCH)")
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	ctx := context.Background()
	o := tidyOpts{worktrees: !*brOnly, branches: !*wtOnly, now: tidyNow(), sessionEnded: c.tidySessionEnded(), activeStage: c.tidyActiveStage()}
	var fetchNotes []string
	if *apply {
		if tidyHasMirrorFetchRefspec(ctx, dir) {
			fetchNotes = append(fetchNotes, "skipped fetch --prune (mirror-refspec repository); judging by local refs as they are")
		} else if _, err := tidyGit(ctx, dir, "fetch", "--prune", "--quiet"); err != nil {
			fetchNotes = append(fetchNotes, "fetch --prune failed ("+err.Error()+"); judging by the refs as they are")
		}
	}
	repo, _, _ := gitInfo(dir)
	merged, perr := c.tidyMergedPRs(repo)
	rep, err := tidyScan(ctx, dir, merged, o)
	if err != nil {
		return err
	}
	rep.Repo = repo
	if len(fetchNotes) > 0 {
		rep.Notes = append(fetchNotes, rep.Notes...)
	}
	if perr != nil {
		rep.Notes = append(rep.Notes, "Waypoint's merged pull requests unavailable ("+perr.Error()+"): squash and rebase merges aren't recognised")
	}
	tidyKeepBusy(rep)
	if *apply {
		tidyApply(ctx, dir, rep, o)
		if common, err := tidyGitCommonDir(ctx, dir); err == nil {
			c.tidyRecordLeft(common, rep)
		}
	}
	if n := worktreesBeside(ctx, dir, rep); n > 0 {
		rep.Notes = append(rep.Notes, fmt.Sprintf("%d kept worktree(s) sit beside the main checkout: `wp worktree move` puts them under .claude/worktrees/ with their work (WP-563)", n))
	}
	if *explain != "" {
		var hit []*tidyRow
		for _, r := range rep.Rows {
			if r.Branch == *explain || r.Path == *explain || filepath.Base(r.Path) == *explain && r.Path != "" {
				hit = append(hit, r)
			}
		}
		if len(hit) == 0 {
			return fmt.Errorf("no branch or worktree %q here", *explain)
		}
		rep.Rows = hit
		if c.asJSON {
			return c.emitValue(rep)
		}
		for _, r := range hit {
			c.println(fmt.Sprintf("%s %s: %s, %s", r.Kind, r.name(), strings.ToUpper(r.Verdict), r.Reason))
			for _, ch := range r.Checks {
				c.println("  " + ch)
			}
		}
		return nil
	}
	if c.asJSON {
		return c.emitValue(rep)
	}
	c.println(tidyText(rep, *apply, *verbose || *apply))
	return nil
}

const tidyRowCap = 12

// tidyText is the table, the counts and the command that applies it.
func tidyText(rep *tidyReport, applied, verbose bool) string {
	var b strings.Builder
	w := 0
	for _, r := range rep.Rows {
		w = max(w, len(r.name()))
	}
	w = min(w, 60)
	rows := rep.Rows
	if !verbose && len(rows) > tidyRowCap {
		rows = rows[:tidyRowCap]
	}
	for _, r := range rows {
		fmt.Fprintf(&b, "%-9s %-8s %-*s  %s", strings.ToUpper(r.Verdict), r.Kind, w, r.name(), r.Reason)
		if r.Action != "" {
			fmt.Fprintf(&b, "  -> %s", r.Action)
		}
		b.WriteString("\n")
	}
	if len(rep.Rows) == 0 {
		b.WriteString("Nothing here.\n")
	} else if len(rows) < len(rep.Rows) {
		fmt.Fprintf(&b, "+%d more (-v)\n", len(rep.Rows)-len(rows))
	}
	var parts []string
	for _, v := range []string{tidyRemovable, tidyKeep, tidyStale, tidyProtected} {
		if n := rep.Counts[v]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, v))
		}
	}
	if len(parts) > 0 {
		b.WriteString("\n" + strings.Join(parts, ", ") + " (default branch: " + rep.Default + ")\n")
	}
	for _, n := range rep.Notes {
		b.WriteString("note: " + n + "\n")
	}
	if !applied && rep.Counts[tidyRemovable] > 0 {
		b.WriteString("Remove the removable ones: wp tidy --apply\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// tidyRemoteRepo is a repo's branches on the forge, as Waypoint's sweep
// judges them (WP-140).
type tidyRemoteRepo struct {
	Repo    string `json:"repo"`
	Default string `json:"default_branch"`
	Enabled bool   `json:"enabled"`
	Rows    []struct {
		Branch  string `json:"branch"`
		SHA     string `json:"sha"`
		Verdict string `json:"verdict"`
		Reason  string `json:"reason"`
	} `json:"rows"`
	Counts map[string]int `json:"counts"`
	Notes  []string       `json:"notes"`
}

// tidyRemote lists what the forge sweep would delete or reports as stale.
func (c *cli) tidyRemote() error {
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	repo, _, _ := gitInfo(dir)
	if repo == "" {
		return fmt.Errorf("the repo has no remote Waypoint can match")
	}
	if c.server() == "" || c.token() == "" {
		return fmt.Errorf("not logged in to Waypoint")
	}
	raw, err := c.call("GET", "/api/v1/branches/tidy?"+url.Values{"repo": {repo}}.Encode(), nil)
	if err != nil {
		return err
	}
	var repos []tidyRemoteRepo
	if err := json.Unmarshal(raw, &repos); err != nil {
		return err
	}
	if len(repos) == 0 {
		return fmt.Errorf("no repo %s is attached in Waypoint", repo)
	}
	rep := &tidyReport{Repo: repo, Counts: map[string]int{}}
	for _, r := range repos {
		rep.Default = r.Default
		for _, b := range r.Rows {
			rep.Rows = append(rep.Rows, &tidyRow{Kind: "branch", Branch: b.Branch, Tip: b.SHA, Verdict: b.Verdict, Reason: b.Reason})
			rep.Counts[b.Verdict]++
		}
		rep.Notes = append(rep.Notes, r.Notes...)
	}
	if c.asJSON {
		return c.emitValue(rep)
	}
	text := tidyText(rep, true, true)
	c.println(strings.Replace(text, "Remove the removable ones: wp tidy --apply\n", "", 1))
	if rep.Counts[tidyRemovable] > 0 {
		c.println("Waypoint deletes the removable ones in its daily sweep; nothing here is deleted by this command.")
	}
	return nil
}

// branchRef is a branch's full ref, "" for no branch: a name that starts
// with a dash is never given to git bare.
func branchRef(branch string) string {
	if branch == "" {
		return ""
	}
	return "refs/heads/" + branch
}
