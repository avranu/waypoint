package core

import (
	"context"
	"path"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

// commandDir is where a request's command runs on ownerID's runner on
// machine (WP-2279). dir is what the request names: the cell's own
// directory, else its session's cwd. A directory inside a runner job's
// worktree (…/runner/work/job<id>-…, which the runner removes when the job
// ends and never allows) moves to the same place in a persistent checkout of
// repo that the runner allows. A command from a job with no repository runs
// in the runner's allowed directory when it has exactly one. Anything else
// is an error that says what to do, never a guess. Every other directory is
// returned as it is, for the runner's --allow check to judge.
func (s *Service) commandDir(ctx context.Context, ownerID int64, machine, dir, repo string) (string, error) {
	c, ok := cleanDir(dir)
	if !ok {
		return dir, nil
	}
	rel, job := jobWorktreeSubdir(c)
	if !job {
		return dir, nil
	}
	rn := s.runnerOnMachine(ctx, ownerID, machine)
	if rn == nil {
		return "", ErrNoRunner
	}
	if co := s.allowedCheckout(ctx, ownerID, rn, repo); co != "" {
		if rel == "" {
			return co, nil
		}
		return co + "/" + rel, nil
	}
	switch {
	case repo != "":
		return "", kernel.Invalid("it was filed from runner job worktree %s, which is removed when the job ends, and %s allows no checkout of %s to run it in instead; file it again with --dir naming an allowed directory", c, rn.Name, repo)
	case rel != "" || len(rn.AllowedDirs) != 1:
		return "", kernel.Invalid("it was filed from runner job worktree %s, which is removed when the job ends, and names no repository; file it again with --dir naming an allowed directory", c)
	}
	return rn.AllowedDirs[0], nil
}

// jobWorktreeSubdir reports whether the clean absolute dir is, or is inside,
// a runner job's worktree: <cache>/runner/work/job<id>-<n> (an agent job) or
// job<id>-obj-<n> (an objective run), as the runner makes them with
// os.MkdirTemp. rel is the part of dir below the worktree.
func jobWorktreeSubdir(dir string) (rel string, ok bool) {
	parts := strings.Split(dir, "/")
	for i := 0; i+2 < len(parts); i++ {
		if strings.EqualFold(parts[i], "runner") && strings.EqualFold(parts[i+1], "work") && isJobWorktreeName(parts[i+2]) {
			return strings.Join(parts[i+3:], "/"), true
		}
	}
	return "", false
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

// allowedCheckout is a persistent checkout of repo (owner/name) that rn
// allows, found by its name: an --allow directory named after the
// repository, else the directory of that name holding the cwd of ownerID's
// latest session on rn's machine in a checkout (not a git worktree, not a
// runner job's) of repo. "" when there is none.
func (s *Service) allowedCheckout(ctx context.Context, ownerID int64, rn *Runner, repo string) string {
	if repo == "" {
		return ""
	}
	name := path.Base(repo)
	for _, d := range rn.AllowedDirs {
		if strings.EqualFold(path.Base(d), name) {
			return d
		}
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT cwd FROM agent_sessions
		WHERE user_id = ? AND machine = ? COLLATE NOCASE AND repo = ? COLLATE NOCASE AND worktree = 0 AND cwd != ''
		ORDER BY last_seen_at DESC LIMIT 20`, ownerID, rn.Name, repo)
	if err != nil {
		return ""
	}
	defer rows.Close()
	for rows.Next() {
		var cwd string
		if rows.Scan(&cwd) != nil {
			continue
		}
		c, ok := cleanDir(cwd)
		if _, job := jobWorktreeSubdir(c); !ok || job {
			continue
		}
		// The session may have started in a subdirectory of the checkout.
		for d := c; !isRootDir(d) && d != "."; d = path.Dir(d) {
			if strings.EqualFold(path.Base(d), name) {
				if dirAllowed(d, rn.AllowedDirs) {
					return d
				}
				break
			}
		}
	}
	return ""
}
