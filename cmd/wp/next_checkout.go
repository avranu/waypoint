package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/codeindex"
	"git.jmann.me/claude/waypoint/internal/core"
)

// fetchTimeout bounds the fetch wp next starts: a hung remote shows as a
// note, not a stuck command.
const fetchTimeout = 20 * time.Second

// startFetch fetches the checkout's remote in the background while the
// server answers; the returned func waits for it. nil outside a git work tree.
func startFetch(dir string) func() error {
	top := gitTop(dir)
	if top == "" {
		return nil
	}
	remote := fetchRemote(top)
	if remote == "" {
		return func() error { return nil }
	}
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "git", "-C", top, "fetch", "--quiet", remote) // #nosec G204 -- fixed subcommand; the remote name comes from git itself
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		cmd.WaitDelay = 2 * time.Second
		var errb bytes.Buffer
		cmd.Stderr = &errb
		err := cmd.Run()
		if err == nil {
			head := exec.CommandContext(ctx, "git", "-C", top, "remote", "set-head", "--auto", remote) // #nosec G204 -- fixed subcommand; the remote name comes from git itself
			head.Env = cmd.Env
			head.WaitDelay = cmd.WaitDelay
			_ = head.Run()
		}
		switch {
		case ctx.Err() != nil:
			err = fmt.Errorf("no answer from %s in %s", remote, fetchTimeout)
		case err != nil:
			if msg := lastLine(errb.String()); msg != "" {
				err = fmt.Errorf("%s", msg)
			}
		}
		done <- err
	}()
	return func() error { return <-done }
}

// fetchHere starts the fetch for the checkout this command runs in, unless
// turned off (--no-git, WP_NO_GIT=1) or the answer is JSON for a tool.
func (c *cli) fetchHere(on bool) func() error {
	if !on || c.asJSON || os.Getenv("WP_NO_GIT") != "" {
		return nil
	}
	dir, err := os.Getwd()
	if err != nil {
		return nil
	}
	return startFetch(dir)
}

// fetchRemote is origin, else the first remote, else "".
func fetchRemote(top string) string {
	out, err := gitIn(top, "remote")
	if err != nil {
		return ""
	}
	names := strings.Split(out, "\n")
	usable := names[:0]
	for _, n := range names {
		if n != "" && codeindex.CheckRef(n) == nil {
			usable = append(usable, n)
		}
	}
	for _, n := range usable {
		if n == "origin" {
			return n
		}
	}
	if len(usable) > 0 {
		return usable[0]
	}
	return ""
}

// nextCheckout holds the pieces of checkout and pre-task state collected for
// wp next so the output compiler can prioritize critical warnings and worktree
// instructions ahead of decorative extras when the calling tool truncates stdout.
type nextCheckout struct {
	worktree      string
	reportCore    string
	reportFull    string
	criticalNotes []string
	baselineNotes []string
}

// collectCheckout waits for the fetch, sets up any task worktree, and gathers
// the checkout report and pre-task notes without writing to stdout. Progress
// notices from worktree setup still stream immediately to stderr via c.note.
func (c *cli) collectCheckout(key string, wait func() error) nextCheckout {
	var out nextCheckout
	if key == "" {
		return out
	}
	dir, err := os.Getwd()
	if err != nil {
		return out
	}
	if wait == nil {
		// Git is off (--no-git, WP_NO_GIT): no worktree is made, but the plan
		// needs no git, so the session still hears it (audit 2540.50).
		plan, planErr := c.bestEffortPreTaskPlan(dir, key)
		if planErr != nil {
			out.criticalNotes = append(out.criticalNotes, planFetchWarning(planErr))
		}
		if plan == nil || os.Getenv("WP_PRETASK_HANDLED") != "" {
			return out
		}
		out.baselineNotes = append(out.baselineNotes, plan.BaselineNotes...)
		if stackBaseEnabled(plan) && plan.RecommendedBase != "" {
			n := fmt.Sprintf("Warning: git is off here (--no-git or WP_NO_GIT), so nothing checked that this checkout is based on origin/%s (%s), which the pre-task plan builds on.", plan.RecommendedBase, plan.StackReason)
			if hasBlockingStackBase(plan) {
				n += fmt.Sprintf(" It is blocking: STOP and make sure your branch is based on origin/%s before making changes.", plan.RecommendedBase)
			}
			out.criticalNotes = append(out.criticalNotes, n)
		}
		out.criticalNotes = append(out.criticalNotes, leftToRunnerNote(plan, key)...)
		return out
	}
	fetchErr := wait()
	plan, planErr := c.bestEffortPreTaskPlan(dir, key)
	stackBase := verifiedStackBase(dir, plan)
	blockingStackMissing := plan != nil && plan.RecommendedBase != "" && stackBase == "" && hasBlockingStackBase(plan)
	// Always isolate the agent in the task's own worktree (or reuse an existing
	// one for key) rather than leaving it in the main checkout or another task's
	// worktree, while emitting an unmistakable STOP warning when a blocking
	// stack base ref is missing locally (audit 2503.3, 2516.7).
	var wtBuf strings.Builder
	origOut := c.out
	c.out = &wtBuf
	at := c.ownWorktree(dir, key, stackBase)
	c.out = origOut
	out.worktree = strings.TrimLeft(wtBuf.String(), "\n")
	out.reportCore, out.reportFull = checkoutReportPair(at, key, fetchErr)
	if planErr != nil {
		out.criticalNotes = append(out.criticalNotes, planFetchWarning(planErr))
	}
	// Autopilot runners append their own verified Pre-task preparation block
	// directly to the kickoff prompt and set WP_PRETASK_HANDLED=1 so baseline
	// notes are not duplicated (audit 2481.12). However, if ownWorktree just
	// created/switched to a stacked worktree itself (at != dir, e.g. on an
	// untrusted-root restart where rl.worktree was false), still emit the
	// stacking --base note so the agent knows its branch is stacked (2541.10).
	if plan != nil {
		handled := os.Getenv("WP_PRETASK_HANDLED") != ""
		if !handled {
			out.baselineNotes = append(out.baselineNotes, plan.BaselineNotes...)
		}
		if !handled || tidyReal(at) != tidyReal(dir) {
			switch {
			case blockingStackMissing:
				out.criticalNotes = append(out.criticalNotes, fmt.Sprintf("Warning: blocking stack_base_detect requires origin/%s (%s), which is missing locally; STOP before editing — run `git fetch origin` and rebase %s onto %s (or wait for the parent PR branch to be pushed) before making changes.", plan.RecommendedBase, plan.StackReason, at, shellJoin([]string{"origin/" + plan.RecommendedBase})))
			case stackBase != "" && gitRefIsAncestor(context.Background(), at, stackBase):
				// Only emit the stacking note when the active checkout actually sits on
				// stackBase (audit 2455.7).
				if note := stackNoteForWorktree(plan, true); note != "" {
					out.criticalNotes = append(out.criticalNotes, note)
				}
			case stackBase != "" && hasBlockingStackBase(plan):
				out.criticalNotes = append(out.criticalNotes, fmt.Sprintf("Warning: blocking stack_base_detect requires origin/%s (%s), but active checkout %s is not based on it; STOP and rebase onto %s before making changes.", plan.RecommendedBase, plan.StackReason, at, shellJoin([]string{"origin/" + plan.RecommendedBase})))
			}
		}
		if !handled {
			out.criticalNotes = append(out.criticalNotes, leftToRunnerNote(plan, key)...)
		}
	}
	return out
}

// printCheckout waits for the fetch and prints the full checkout report and
// pre-task notes for key. Kept for direct callers/tests; wp next uses
// collectCheckout through compileAndPrintTask for tool-budget-aware assembly.
func (c *cli) printCheckout(key string, wait func() error) {
	ck := c.collectCheckout(key, wait)
	if ck.worktree != "" {
		c.println()
		c.print(ck.worktree)
	}
	if ck.reportFull != "" {
		c.println()
		c.print(ck.reportFull)
	}
	notes := append([]string(nil), ck.baselineNotes...)
	notes = append(notes, ck.criticalNotes...)
	if s := renderPreTaskNotes(notes); s != "" {
		c.print(s)
	}
}

// renderPreTaskNotes formats non-empty notes under one heading, or "" if none.
func renderPreTaskNotes(notes []string) string {
	var kept []string
	for _, n := range notes {
		if n = strings.TrimSpace(n); n != "" {
			kept = append(kept, n)
		}
	}
	if len(kept) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Pre-task notes:\n")
	for _, n := range kept {
		b.WriteString("  - " + n + "\n")
	}
	return b.String()
}

func planFetchWarning(err error) string {
	return fmt.Sprintf("Warning: the pre-task plan couldn't be fetched (%v): the stack base and any blocking steps are unchecked.", err)
}

// leftToRunnerNote names plan's blocking steps that wp next doesn't run.
func leftToRunnerNote(plan *core.PipelinePreTaskPlan, key string) []string {
	ids := blockingStepsLeftToRunner(plan)
	if len(ids) == 0 {
		return nil
	}
	return []string{fmt.Sprintf("Warning: only a Waypoint runner runs pre-task steps, so these blocking steps have not run here: %s (see `wp pipeline pre-task %s`).", strings.Join(ids, ", "), key)}
}

// stackBaseEnabled says whether plan's stack_base_detect step is on.
func stackBaseEnabled(plan *core.PipelinePreTaskPlan) bool {
	for _, b := range plan.Blocks {
		if b.ID == core.PipelinePreTaskStackBase && b.Enabled {
			return true
		}
	}
	return false
}

// blockingStepsLeftToRunner are plan's enabled blocking steps that wp next
// doesn't act on itself (stack_base_detect it does).
func blockingStepsLeftToRunner(plan *core.PipelinePreTaskPlan) []string {
	var ids []string
	for _, b := range plan.Blocks {
		if b.Enabled && b.Blocking && b.ID != core.PipelinePreTaskStackBase {
			ids = append(ids, b.ID)
		}
	}
	return ids
}

// bestEffortPreTaskPlan fetches the issue's pre-task plan for wp next so
// interactive/direct sessions also receive stack-base detection and baseline
// notes (WP-2075). It never fails wp next.
func (c *cli) bestEffortPreTaskPlan(dir, key string) (*core.PipelinePreTaskPlan, error) {
	if c == nil || c.server() == "" || c.asJSON || key == "" {
		return nil, nil
	}
	proj, _, ok := strings.Cut(key, "-")
	if !ok || proj == "" {
		return nil, nil
	}
	path := fmt.Sprintf("/api/v1/projects/%s/pipeline/pre-task/%s", url.PathEscape(proj), url.PathEscape(key))
	q := url.Values{}
	if repo := core.PipelineNormalizeRepo(repoSlugFor(dir)); repo != "" {
		q.Set("repo", repo)
	}
	if host := repoHostFor(dir); host != "" {
		q.Set("host", host)
	}
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var pl core.PipelinePreTaskPlan
	if err := c.do("GET", path, nil, &pl); err != nil {
		// An older server has no plan to give (404); anything else is worth
		// saying (audit 2540.6).
		var ae *apiError
		if errors.As(err, &ae) && ae.status == 404 {
			return nil, nil
		}
		return nil, err
	}
	if pl.IssueKey == "" {
		return nil, nil
	}
	return &pl, nil
}

// verifiedStackBase returns "origin/<RecommendedBase>" when stack_base_detect
// is enabled in plan and the remote ref exists in dir's git repo.
func verifiedStackBase(dir string, plan *core.PipelinePreTaskPlan) string {
	if plan == nil || plan.RecommendedBase == "" {
		return ""
	}
	if !stackBaseEnabled(plan) || codeindex.CheckRef(plan.RecommendedBase) != nil {
		return ""
	}
	top := gitTop(dir)
	if top == "" {
		return ""
	}
	ref := "origin/" + plan.RecommendedBase
	if _, err := gitIn(top, "rev-parse", "--verify", "--quiet", "refs/remotes/"+ref); err != nil {
		return ""
	}
	return ref
}

const (
	statusLines = 8
	baseCommits = 3
)

// checkoutReport is the git state of the work tree at dir for someone about
// to work on task key: the branch against the default branch, uncommitted
// files, the default branch's latest commits, branches and worktrees already
// named for the task, and how many worktrees there are. "" outside a work tree.
func checkoutReport(dir, key string, fetchErr error) string {
	_, full := checkoutReportPair(dir, key, fetchErr)
	return full
}

// checkoutReportPair builds the core checkout report (branch, ahead/behind,
// uncommitted files, existing branches for key) and the full report (also
// adding recent commits on base and total worktree count) in one pass over git.
func checkoutReportPair(dir, key string, fetchErr error) (core, full string) {
	top := gitTop(dir)
	if top == "" {
		return "", ""
	}
	git := func(args ...string) string {
		out, err := gitIn(top, args...)
		if err != nil {
			return ""
		}
		return out
	}
	var cb, fb strings.Builder
	writeBoth := func(s string) {
		cb.WriteString(s)
		fb.WriteString(s)
	}
	writeBoth("Checkout")
	if fetchErr != nil {
		writeBoth(fmt.Sprintf(" (fetch failed: %s; remote branches as of the last fetch)", fetchErr))
	} else if fetchRemote(top) != "" {
		writeBoth(" (just fetched)")
	}
	writeBoth(":\n")

	remote := fetchRemote(top)
	base := checkoutBase(top, remote)
	branch := git("symbolic-ref", "--short", "-q", "HEAD")
	where := "on " + branch
	if branch == "" {
		where = "detached at " + git("rev-parse", "--short", "HEAD")
	}
	if _, _, wt := gitInfo(top); wt {
		where += " (a linked worktree)"
	}
	line := fmt.Sprintf("  %s %s", top, where)
	if base != "" && base != branch {
		line += ", " + aheadBehind(top, base, "HEAD")
	}
	if up := git("rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}"); up != "" && up != base {
		if n, _ := strconv.Atoi(git("rev-list", "--count", up+"..HEAD")); n > 0 {
			line += fmt.Sprintf("; %d commit%s not pushed to %s", n, plural(n), up)
		}
	}
	writeBoth(line + "\n")
	if base == "" && remote != "" {
		writeBoth("  Default branch not found on " + remote + "; comparison with it skipped\n")
	}

	status, statusErr := gitOutput(top, "status", "--porcelain")
	if statusErr != nil {
		writeBoth("  Uncommitted files unknown: git status failed: " + statusErr.Error() + "\n")
	} else if strings.TrimSpace(status) != "" {
		files := strings.Split(status, "\n")
		writeBoth(fmt.Sprintf("  Uncommitted (%d file%s):\n", len(files), plural(len(files))))
		for i, f := range files {
			if i == statusLines {
				writeBoth(fmt.Sprintf("    +%d more (git status)\n", len(files)-statusLines))
				break
			}
			writeBoth("    " + f + "\n")
		}
	}

	if base != "" {
		if log := git("log", "-"+strconv.Itoa(baseCommits), "--format=%h%x09%cr%x09%s", base); log != "" {
			fmt.Fprintf(&fb, "  Latest on %s:\n", base)
			for _, l := range strings.Split(log, "\n") {
				if f := strings.SplitN(l, "\t", 3); len(f) == 3 {
					subj := f[2]
					if t := truncRunes(subj, 80); t != subj {
						subj = strings.TrimSpace(t) + "…"
					}
					fmt.Fprintf(&fb, "    %s %s (%s)\n", f[0], subj, f[1])
				}
			}
		}
	}

	wts, nwt := worktrees(top)
	for _, ref := range branchesFor(top, key) {
		if ref == branch {
			continue
		}
		line := "  Already named for " + key + ": " + ref
		if p := wts[ref]; p != "" {
			line += " (worktree " + p + ")"
		}
		if base != "" {
			line += ", " + aheadBehind(top, base, ref)
		}
		writeBoth(line + "\n")
	}
	if nwt > 1 {
		fmt.Fprintf(&fb, "  %d worktrees of this repo (wp tidy lists the merged ones)\n", nwt)
	}
	return cb.String(), fb.String()
}

// checkoutBase is the default branch of the remote that was fetched
// (origin/main), so the report compares against what was just fetched. With
// no remote it is the local default branch.
func checkoutBase(top, remote string) string {
	if remote == "" {
		return defaultBranchRef(top)
	}
	if out, err := gitIn(top, "symbolic-ref", "--short", "refs/remotes/"+remote+"/HEAD"); err == nil && out != "" {
		return out
	}
	for _, r := range []string{remote + "/main", remote + "/master"} {
		if _, err := gitIn(top, "rev-parse", "--verify", "--quiet", r); err == nil {
			return r
		}
	}
	return ""
}

// aheadBehind says where ref stands against base: "even with origin/main",
// "3 behind origin/main", "2 ahead of and 3 behind origin/main".
func aheadBehind(top, base, ref string) string {
	out, err := gitIn(top, "rev-list", "--left-right", "--count", base+"..."+ref)
	if err != nil {
		return "not comparable with " + base
	}
	f := strings.Fields(out)
	if len(f) != 2 {
		return "not comparable with " + base
	}
	behind, ahead := f[0], f[1]
	switch {
	case ahead == "0" && behind == "0":
		return "even with " + base
	case ahead == "0":
		return behind + " behind " + base
	case behind == "0":
		return ahead + " ahead of " + base
	}
	return ahead + " ahead of and " + behind + " behind " + base
}

// branchesFor are the local and remote branches whose name carries the task
// key as a word (wp-301-next for WP-301, not wp-3010): work already begun on
// it. A remote branch with a local twin is left out; at most five.
func branchesFor(top, key string) []string {
	re := keyWordRE(key)
	if re == nil {
		return nil
	}
	refs := func(prefix string) []string {
		out, err := gitIn(top, "for-each-ref", "--format=%(refname:short)", prefix)
		if err != nil || out == "" {
			return nil
		}
		return strings.Split(out, "\n")
	}
	local := map[string]bool{}
	var found []string
	for _, r := range refs("refs/heads") {
		if re.MatchString(r) {
			local[r] = true
			found = append(found, r)
		}
	}
	for _, r := range refs("refs/remotes") {
		_, name, _ := strings.Cut(r, "/")
		if re.MatchString(name) && !local[name] {
			found = append(found, r)
		}
	}
	if len(found) > 5 {
		found = found[:5]
	}
	return found
}

// keyWordRE matches a branch name that carries key (WP-301) as a word:
// wp-301, wp301, feat/WP-301_x; not wp-3010 or xwp-301.
func keyWordRE(key string) *regexp.Regexp {
	prefix, num, ok := strings.Cut(strings.ToLower(key), "-")
	if !ok || prefix == "" || num == "" {
		return nil
	}
	return regexp.MustCompile(`(?i)(^|[^a-z0-9])` + regexp.QuoteMeta(prefix) + `-?` + regexp.QuoteMeta(num) + `($|[^0-9])`)
}

// worktrees are the repo's worktrees: how many, and the path of each one
// that has a branch checked out, by branch.
func worktrees(top string) (byBranch map[string]string, count int) {
	out, err := gitIn(top, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, 0
	}
	byBranch = map[string]string{}
	path := ""
	for _, l := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(l, "worktree "):
			path = filepath.Clean(strings.TrimPrefix(l, "worktree "))
			count++
		case strings.HasPrefix(l, "branch "):
			byBranch[strings.TrimPrefix(strings.TrimPrefix(l, "branch "), "refs/heads/")] = path
		}
	}
	return byBranch, count
}
