package core

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// RunnerAllowOp asks an online runner to add Dir to its allowed directories
// live (WP-904). Only delivered to runners that advertise FeatureLiveAllow
// and already have locally-configured --allow roots.
type RunnerAllowOp struct {
	ID  int64  `json:"id"`
	Dir string `json:"dir"`
}

// RunnerAllowResult reports the outcome of a RunnerAllowOp back to the server.
type RunnerAllowResult struct {
	ID       int64  `json:"id"`
	Resolved string `json:"resolved,omitempty"`
	Error    string `json:"error,omitempty"`
}

type allowOpOutcome struct {
	errMsg   string
	resolved string
}

type pendingAllowOp struct {
	id       int64
	runnerID int64
	dir      string
	sent     bool
	settled  bool
	done     chan allowOpOutcome
}

// runnerAllowWait is how long AllowRunnerDir waits for the runner to confirm
// the new directory (tests shorten it).
var runnerAllowWait = 12 * time.Second

// AllowRunnerDir asks a person's online runner to add rawDir to its allowed
// directories live without restarting (WP-904). Only the runner's owner acting
// directly as a person may call it, never agents or automations, and never on
// a checkout-only runner that has no locally-configured --allow directories.
func (s *Service) AllowRunnerDir(ctx context.Context, actor *Actor, runnerID int64, rawDir string) (*Runner, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	if err := actor.Need(PermRunnersHost); err != nil {
		return nil, err
	}
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	if err := actor.RequirePersonDirect("allowing a directory on a runner"); err != nil {
		return nil, err
	}
	r, err := s.runnerByID(ctx, s.db.R, runnerID)
	if err != nil {
		return nil, err
	}
	if r.Owner.ID != actor.User.ID {
		if actor.IsAdmin() {
			return nil, fmt.Errorf("you can only change allowed directories on your own runners: %w", ErrForbidden)
		}
		return nil, notFound("runner")
	}
	dir, ok := cleanDir(rawDir)
	if !ok || isRootDir(dir) {
		return nil, invalid("directory must be an absolute non-root path")
	}
	if _, isWT := isJobWorktree(dir, r); isWT {
		return nil, invalid("%s is a temporary runner job worktree that is removed when the job ends and can't be added to --allow", dir)
	}
	if dirAllowed(dir, r.AllowedDirs) {
		return r, nil
	}
	if !r.Online {
		return nil, invalid("%s is offline; on %s, run: %s", r.Name, r.Name, RunnerAllowCommand(dir))
	}
	if len(r.AllowedDirs) == 0 {
		return nil, invalid("%s has no --allow directories yet, so the first one must be added on %s itself: %s", r.Name, r.Name, RunnerAllowCommand(dir))
	}
	if len(r.AllowedDirs) >= 50 {
		return nil, invalid("%s already allows the maximum of 50 directories; remove one on %s with wp runner disallow DIR first", r.Name, r.Name)
	}
	if !slices.Contains(r.Features, FeatureLiveAllow) {
		return nil, invalid("%s is running an older wp that doesn't support live allow yet; on %s, run: %s", r.Name, r.Name, RunnerAllowCommand(dir))
	}
	op := s.enqueueAllowOp(r.ID, dir)
	defer s.removeAllowOp(op)
	s.kickRunners()

	timer := time.NewTimer(runnerAllowWait)
	defer timer.Stop()
	select {
	case out := <-op.done:
		if out.errMsg != "" {
			return nil, invalid("%s couldn't allow %s: %s", r.Name, dir, out.errMsg)
		}
		updated, err := s.runnerByID(ctx, s.db.R, r.ID)
		if err != nil {
			return nil, err
		}
		// Every directory the runner came to allow is audited, also when the
		// answer is an error about the path it was asked by.
		audit := func(allowed string) {
			if err := s.write(ctx, actor, func(t *tx) error {
				t.audit(AuditEntry{
					Action:     "runner.allow",
					Category:   AuditControl,
					TargetType: "runner",
					TargetID:   r.ID,
					Target:     r.Name,
					Detail:     "allowed " + allowed + " on " + r.Name,
				})
				return nil
			}); err != nil {
				s.log.WarnContext(ctx, "audit runner.allow failed", "runner", r.ID, "dir", allowed, "err", err)
			}
		}
		if dirAllowed(dir, updated.AllowedDirs) {
			audit(dir)
			return updated, nil
		}
		if res, ok := cleanDir(out.resolved); ok && res != dir && dirAllowed(res, updated.AllowedDirs) {
			if !dirAllowed(res, r.AllowedDirs) {
				audit(res)
			}
			return nil, invalid("%s is a symlink to %s on %s; %s is now allowed, but requests must target the real path %s", dir, res, r.Name, res, res)
		}
		return nil, invalid("%s resolved %s to a different symlink target; allow and target its real path instead", r.Name, dir)
	case <-timer.C:
		if !s.allowOpSent(op) {
			// Never handed to the runner, and removed from its queue on
			// return: nothing will change.
			return nil, invalid("%s didn't pick up the request to allow %s in time, so nothing changed; on %s, run: %s", r.Name, dir, r.Name, RunnerAllowCommand(dir))
		}
		// The runner has the op and may still finish it after this answer.
		return nil, invalid("%s didn't confirm allowing %s in time, and may still allow it: check its allowed directories before trying again; if it isn't there, on %s, run: %s", r.Name, dir, r.Name, RunnerAllowCommand(dir))
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Service) enqueueAllowOp(runnerID int64, dir string) *pendingAllowOp {
	s.runners.mu.Lock()
	defer s.runners.mu.Unlock()
	s.runners.nextAllowOp++
	op := &pendingAllowOp{
		id:       s.runners.nextAllowOp,
		runnerID: runnerID,
		dir:      dir,
		done:     make(chan allowOpOutcome, 1),
	}
	if s.runners.allowOps == nil {
		s.runners.allowOps = map[int64][]*pendingAllowOp{}
	}
	if s.runners.allowByID == nil {
		s.runners.allowByID = map[int64]*pendingAllowOp{}
	}
	s.runners.allowOps[runnerID] = append(s.runners.allowOps[runnerID], op)
	s.runners.allowByID[op.id] = op
	return op
}

func (s *Service) removeAllowOp(op *pendingAllowOp) {
	s.runners.mu.Lock()
	defer s.runners.mu.Unlock()
	delete(s.runners.allowByID, op.id)
	list := s.runners.allowOps[op.runnerID]
	for i, cur := range list {
		if cur == op {
			list = slices.Delete(list, i, i+1)
			break
		}
	}
	if len(list) == 0 {
		delete(s.runners.allowOps, op.runnerID)
	} else {
		s.runners.allowOps[op.runnerID] = list
	}
}

// allowOpSent reports whether op went out to its runner in a poll answer.
func (s *Service) allowOpSent(op *pendingAllowOp) bool {
	s.runners.mu.Lock()
	defer s.runners.mu.Unlock()
	return op.sent
}

func (s *Service) takeAllowOps(runnerID int64) []RunnerAllowOp {
	s.runners.mu.Lock()
	defer s.runners.mu.Unlock()
	list := s.runners.allowOps[runnerID]
	var out []RunnerAllowOp
	for _, op := range list {
		if op.sent || op.settled {
			continue
		}
		op.sent = true
		out = append(out, RunnerAllowOp{ID: op.id, Dir: op.dir})
	}
	return out
}

func (s *Service) finishAllowOps(runnerID int64, results []RunnerAllowResult) {
	s.runners.mu.Lock()
	defer s.runners.mu.Unlock()
	for _, res := range results {
		op, ok := s.runners.allowByID[res.ID]
		if !ok || op.runnerID != runnerID || op.settled {
			continue
		}
		op.settled = true
		op.done <- allowOpOutcome{errMsg: strings.TrimSpace(res.Error), resolved: strings.TrimSpace(res.Resolved)}
	}
}

func (s *Service) settleAllowOpsOnRegister(runnerID int64, allowedDirs []string) {
	s.runners.mu.Lock()
	defer s.runners.mu.Unlock()
	for _, op := range s.runners.allowOps[runnerID] {
		if op.settled || !op.sent {
			continue
		}
		if dirAllowed(op.dir, allowedDirs) {
			op.settled = true
			op.done <- allowOpOutcome{}
		}
	}
}

func (s *Service) cancelAllowOps(runnerID int64, reason string) {
	s.runners.mu.Lock()
	defer s.runners.mu.Unlock()
	for _, op := range s.runners.allowOps[runnerID] {
		if op.settled {
			continue
		}
		op.settled = true
		op.done <- allowOpOutcome{errMsg: reason}
	}
}
