package core

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

// commandDir is where a request's command runs on ownerID's runner on
// machine (WP-2279); see commandDirOn.
func (s *Service) commandDir(ctx context.Context, ownerID int64, machine, dir, repo string) (string, error) {
	return s.commandDirOn(ctx, ownerID, s.runnerOnMachine(ctx, ownerID, machine), dir, repo)
}

// commandDirOn is where a request's command runs on rn, ownerID's runner on
// the machine it was filed from (nil: there is none). dir is what the
// request names: the cell's own directory, else its session's cwd. A
// directory inside a runner job's worktree (see jobWorktreeSubdir), which
// the runner removes when the job ends and never allows, moves to the same
// place in a checkout of repo that a session on that machine recorded (its
// root, from git, not guessed from names) and rn allows. With none, a
// command filed at the top of the worktree runs in rn's allowed directory
// when it allows exactly one: the request shows that before anyone runs it
// (RequestCell.RunsIn). Anything else is an error that says what to do.
// Every other directory is returned as it is, for the runner's --allow
// check to judge.
func (s *Service) commandDirOn(ctx context.Context, ownerID int64, rn *Runner, dir, repo string) (string, error) {
	c, ok := cleanDir(dir)
	if !ok {
		return dir, nil
	}
	var work []string
	if rn != nil {
		work = []string{rn.WorkDir}
	}
	rel, job := jobWorktreeSubdir(c, work...)
	if !job {
		return dir, nil
	}
	if rn == nil {
		return "", ErrNoRunner
	}
	if co := s.allowedCheckout(ctx, ownerID, rn, repo, work); co != "" {
		return path.Join(co, rel), nil
	}
	if rel == "" && len(rn.AllowedDirs) == 1 {
		return rn.AllowedDirs[0], nil
	}
	what := "names no repository"
	if repo != "" {
		what = "no session on " + rn.Name + " recorded a checkout of " + repo + " that it allows"
	}
	return "", kernel.Invalid("it was filed in runner job worktree %s, which is removed when the job ends, and %s (%s allows %s); file it again with --dir naming an allowed directory",
		c, what, rn.Name, orNone(rn.AllowedDirs))
}

func orNone(dirs []string) string {
	if len(dirs) == 0 {
		return "no directories"
	}
	return strings.Join(dirs, ", ")
}

// isJobWorktree reports whether dir is inside a temporary runner job worktree
// (either under rn.WorkDir when rn is known, or the default .../runner/work/job* layout).
func isJobWorktree(dir string, rn *Runner) (clean string, ok bool) {
	c, valid := cleanDir(dir)
	if !valid {
		return "", false
	}
	var work []string
	if rn != nil && rn.WorkDir != "" {
		work = []string{rn.WorkDir}
	}
	if _, job := jobWorktreeSubdir(c, work...); job {
		return c, true
	}
	return c, false
}

// changeTargetDir returns the directory a change request applies to on a runner
// and whether the change targets files outside a git repository.
func changeTargetDir(r *Request) (dir string, outside bool) {
	if len(r.files) > 0 && r.files[0].Outside {
		return path.Dir(r.files[0].Path), true
	}
	if r.Session != nil {
		return r.Session.Cwd, false
	}
	return "", false
}

// RunnerAllowCommand formats the copy-pasteable command that adds dir to a
// runner's allowed directories without restarting or dropping existing roots.
func RunnerAllowCommand(dir string) string {
	if dir == "" {
		return "wp runner allow DIR"
	}
	if strings.ContainsAny(dir, " \t\n'\"\\$`!&|;()<>*?[]{}~#") {
		return "wp runner allow " + shQuote(dir)
	}
	return "wp runner allow " + dir
}

// allowRemediation returns the remediation fields for a directory that rn does
// not allow (excluding temporary runner job worktrees, which must never be
// added to --allow). Shared by fillRunsIn and fillRunner (WP-904).
func allowRemediation(rn *Runner, dir string) (allowDir, allowCmd string, runnerID int64, canAllow bool, blocked bool) {
	if rn == nil || dir == "" {
		return "", "", 0, false, false
	}
	clean, valid := cleanDir(dir)
	if !valid {
		return "", "", 0, false, false
	}
	if dirAllowed(clean, rn.AllowedDirs) {
		return "", "", 0, false, false
	}
	if _, job := jobWorktreeSubdir(clean, rn.WorkDir); job {
		return "", "", 0, false, false
	}
	return clean, RunnerAllowCommand(clean), rn.ID, canRemoteAllow(rn), true
}

// canRemoteAllow reports whether a runner's owner can add an allowed directory
// from Waypoint. Requires an online runner that supports live allow and already
// has at least one locally-configured --allow directory, so a checkout-only
// runner with zero --allow dirs can never be unlocked remotely.
func canRemoteAllow(r *Runner) bool {
	return r != nil && r.Online && len(r.AllowedDirs) > 0 && slices.Contains(r.Features, FeatureLiveAllow)
}

// dirNotAllowedError explains why no candidate runner allows dir, naming what
// the candidate runner(s) currently allow and the exact command to fix it—
// except for temporary runner job worktrees, which must never be added to
// --allow (WP-904).
func dirNotAllowedError(dir string, candidates []*Runner) error {
	var work []string
	for _, r := range candidates {
		if r.WorkDir != "" {
			work = append(work, r.WorkDir)
		}
	}
	if c, ok := cleanDir(dir); ok {
		if _, job := jobWorktreeSubdir(c, work...); job {
			return invalid("no runner allows %s: it is a temporary runner job worktree that is removed when the job ends (use a persistent checkout or open a pull request instead)", dir)
		}
	}
	if len(candidates) == 0 {
		return invalid("no runner allows %s (run: %s)", dir, RunnerAllowCommand(dir))
	}
	pick := candidates[0]
	for _, r := range candidates {
		if r.Online {
			pick = r
			break
		}
	}
	parts := make([]string, 0, len(candidates))
	for _, r := range candidates {
		parts = append(parts, fmt.Sprintf("%s allows %s", r.Name, orNone(r.AllowedDirs)))
	}
	return invalid("no runner allows %s (%s). On %s, run: %s", dir, strings.Join(parts, "; "), pick.Name, RunnerAllowCommand(dir))
}

// jobWorktreeSubdir reports whether the clean absolute, slash-separated dir
// is, or is inside, a runner job's worktree: job<id>-<n> (an agent job's
// checkout) or job<id>-obj-<n> (an objective run's, holding checkouts head
// and base), which the runner makes with os.MkdirTemp in its work
// directory, <cache>/work. workDirs are the work directories runners
// reported (Runner.WorkDir); the default cache layout, …/runner/work, is
// recognised as well, for a runner too old to report its own. rel is where
// dir is in the checkout.
func jobWorktreeSubdir(dir string, workDirs ...string) (rel string, ok bool) {
	for _, w := range workDirs {
		w = strings.TrimSuffix(w, "/")
		if w == "" {
			continue
		}
		if below, in := strings.CutPrefix(dir, w+"/"); in {
			seg, rest, _ := strings.Cut(below, "/")
			if isJobWorktreeName(seg) {
				return inCheckout(seg, rest), true
			}
		}
	}
	parts := strings.Split(dir, "/")
	for i := 0; i+2 < len(parts); i++ {
		if strings.EqualFold(parts[i], "runner") && strings.EqualFold(parts[i+1], "work") && isJobWorktreeName(parts[i+2]) {
			return inCheckout(parts[i+2], strings.Join(parts[i+3:], "/")), true
		}
	}
	return "", false
}

// inCheckout is where rest, a path in job worktree seg, is in its checkout.
func inCheckout(seg, rest string) string {
	if strings.Contains(seg, "-obj-") {
		_, rest, _ = strings.Cut(rest, "/")
	}
	return rest
}

func isJobWorktreeName(seg string) bool {
	rest, ok := strings.CutPrefix(seg, "job")
	if !ok {
		return false
	}
	id, tail, ok := strings.Cut(rest, "-")
	return ok && allDigits(id) && allDigits(strings.TrimPrefix(tail, "obj-"))
}

func allDigits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

// allowedCheckout is the checkout of repo (owner/name) that rn allows, as
// the latest of ownerID's sessions on rn's machine to record one says: the
// root git reports for the session's cwd (agent_sessions.root), never a
// directory picked by its name. "" when there is none.
func (s *Service) allowedCheckout(ctx context.Context, ownerID int64, rn *Runner, repo string, work []string) string {
	if repo == "" {
		return ""
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT root FROM agent_sessions
		WHERE user_id = ? AND machine = ? COLLATE NOCASE AND repo = ? COLLATE NOCASE AND root != ''
		GROUP BY root ORDER BY max(last_seen_at) DESC LIMIT 20`, ownerID, rn.Name, repo)
	if err != nil {
		return ""
	}
	defer rows.Close()
	for rows.Next() {
		var root string
		if rows.Scan(&root) != nil {
			continue
		}
		c, ok := cleanDir(root)
		if !ok {
			continue
		}
		if _, job := jobWorktreeSubdir(c, work...); !job && dirAllowed(c, rn.AllowedDirs) {
			return c
		}
	}
	return ""
}

// fillRunsIn sets RunsIn or CantRunIn on list's command cells as RunCell
// would decide them for actor now, so a person sees where Run runs a
// command before running it (WP-2279).
func (s *Service) fillRunsIn(ctx context.Context, actor *Actor, list []*Request) error {
	if actor == nil || actor.User == nil {
		return nil
	}
	var all []*Runner
	loaded := false
	for _, r := range list {
		for _, c := range r.Cells {
			dir, repo := c.Dir, ""
			if r.Session != nil {
				repo = r.Session.Repo
				if dir == "" {
					dir = r.Session.Cwd
				}
			}
			if !loaded {
				var err error
				if all, err = s.ownerRunners(ctx, actor.ID()); err != nil {
					return err
				}
				loaded = true
			}
			rn := runnerNamed(all, c.Machine)
			got, err := s.commandDirOn(ctx, actor.ID(), rn, dir, repo)
			switch {
			case errors.Is(err, ErrNoRunner):
				// The page says there is no runner there already.
			case err != nil:
				c.CantRunIn = err.Error()
			default:
				if got != dir {
					c.RunsIn = got
				}
				if allowDir, allowCmd, runnerID, canAllow, blocked := allowRemediation(rn, got); blocked {
					c.AllowDir = allowDir
					c.AllowCmd = allowCmd
					c.RunnerID = runnerID
					c.CanAllow = canAllow
					c.AllowedDirs = slices.Clone(rn.AllowedDirs)
					online := rn.Online
					c.RunnerOnline = &online
				}
			}
		}
	}
	return nil
}
