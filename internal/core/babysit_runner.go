package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// runnerWaitPrefix starts the wait message while a babysit waits for an
// eligible runner to come online or sign in (WP-501, WP-2152).
const runnerWaitPrefix = "waiting for a runner of "

func isRunnerWait(wait string) bool {
	return strings.HasPrefix(wait, runnerWaitPrefix)
}

func runnerHasCLI(r *Runner, cli string) bool {
	return slices.ContainsFunc(r.CLIs, func(c RunnerCLI) bool { return c.Name == cli })
}

func runnerCLIReady(r *Runner, cli string) bool {
	return r.Online && slices.ContainsFunc(r.CLIs, func(c RunnerCLI) bool {
		return c.Name == cli && (c.SignedIn == nil || *c.SignedIn)
	})
}

// claudeRunnerUnavailableWhy explains why none of owner's runners can take a
// Claude Code babysit round, distinguishing 0 registered runners, all runners
// offline, online runners without Claude Code signed in, and online runners
// without Claude Code installed (WP-2152).
func claudeRunnerUnavailableWhy(owner string, runners []*Runner) string {
	if len(runners) == 0 {
		return "no runner of " + owner + " is registered"
	}
	var online, onlineHasClaude, anyHasClaude bool
	for _, r := range runners {
		has := runnerHasCLI(r, "claude")
		if has {
			anyHasClaude = true
		}
		if r.Online {
			online = true
			if has {
				onlineHasClaude = true
			}
		}
	}
	switch {
	case !online && !anyHasClaude:
		return "no runner of " + owner + " is online (and none has Claude Code installed)"
	case !online:
		return "no runner of " + owner + " is online"
	case onlineHasClaude:
		return "no runner of " + owner + " has Claude Code signed in"
	default:
		return "no online runner of " + owner + " has Claude Code installed"
	}
}

// claudeRunnerWaitText is the wait text while a round waits during
// babysitRunnerGrace for one of owner's runners to come online or sign in.
func claudeRunnerWaitText(owner string, runners []*Runner) string {
	var online, onlineHasClaude bool
	for _, r := range runners {
		if r.Online {
			online = true
			if runnerHasCLI(r, "claude") {
				onlineHasClaude = true
			}
		}
	}
	switch {
	case !online:
		return runnerWaitPrefix + owner + " to come online to take the next round"
	case onlineHasClaude:
		return runnerWaitPrefix + owner + " with Claude Code signed in to take the next round"
	default:
		return runnerWaitPrefix + owner + " with Claude Code to come online to take the next round"
	}
}

// projectFallbackRunnerOwner selects an active owner of projectID who has a
// registered runner, preferring an owner with an online runner ready for cli,
// then one with any runner that has cli installed, then one with any
// registered runner (tie-broken by user id). Returns 0 when no project owner
// has a registered runner (WP-2152).
func (s *Service) projectFallbackRunnerOwner(ctx context.Context, projectID int64, cli string) (int64, error) {
	if projectID == 0 {
		return 0, nil
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT u.id FROM project_members m JOIN users u ON u.id = m.user_id
		WHERE m.project_id = ? AND m.role = 'owner' AND u.disabled = 0 ORDER BY m.user_id`, projectID)
	if err != nil {
		return 0, err
	}
	var owners []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			owners = append(owners, id)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	var bestID int64
	bestRank := 0
	for _, uid := range owners {
		runners, err := s.ownerRunners(ctx, uid)
		if err != nil {
			return 0, err
		}
		if len(runners) == 0 {
			continue
		}
		rank := 1
		for _, r := range runners {
			if cli == "" {
				if r.Online && rank < 3 {
					rank = 3
				}
				continue
			}
			if runnerHasCLI(r, cli) && rank < 2 {
				rank = 2
			}
			if runnerCLIReady(r, cli) && rank < 3 {
				rank = 3
			}
		}
		if rank > bestRank {
			bestRank = rank
			bestID = uid
			if bestRank == 3 {
				break
			}
		}
	}
	return bestID, nil
}

// resolveBabysitRunnerOwner keeps owner when they have at least one registered
// runner; when owner has 0 registered runners (such as a bot/service user), it
// falls back to an active owner of projectID who has a registered runner. If
// no project owner has a runner either, it returns owner unchanged so status
// messages report clearly whose runner is missing (WP-2152).
func (s *Service) resolveBabysitRunnerOwner(ctx context.Context, projectID, owner int64) (int64, error) {
	if owner == 0 || projectID == 0 {
		return owner, nil
	}
	runners, err := s.ownerRunners(ctx, owner)
	if err != nil {
		return 0, err
	}
	if len(runners) > 0 {
		return owner, nil
	}
	fb, err := s.projectFallbackRunnerOwner(ctx, projectID, "claude")
	if err != nil {
		return 0, err
	}
	if fb != 0 {
		return fb, nil
	}
	return owner, nil
}

// maybeRecoverBabysitOwner reassigns an active babysit whose current owner has
// 0 registered runners onto an eligible project owner who has a registered
// runner. User-defined automations (Via == "automation" with StartedBy != "")
// stay pinned to the person who saved them (D17). Returns true when b.ownerID
// changed (WP-2152).
func (s *Service) maybeRecoverBabysitOwner(ctx context.Context, b *Babysit, pr *PullRequest) bool {
	if b == nil || b.JobID != 0 || pr == nil || pr.Outside {
		return false
	}
	if b.Via == "automation" && b.StartedBy != "" {
		return false
	}
	if b.ownerID != 0 {
		runners, err := s.ownerRunners(ctx, b.ownerID)
		if err != nil || len(runners) > 0 {
			return false
		}
	}
	projectID, err := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo)
	if err != nil {
		return false
	}
	fb, err := s.projectFallbackRunnerOwner(ctx, projectID, "claude")
	if err != nil || fb == 0 || fb == b.ownerID {
		return false
	}
	if _, err := s.db.W.ExecContext(ctx, `UPDATE babysits SET owner_id = ?, updated_at = ? WHERE id = ? AND ended_at IS NULL`, fb, s.nowMS(), b.ID); err != nil {
		s.log.WarnContext(ctx, "recover babysit runner owner", "babysit", b.ID, "from", b.ownerID, "to", fb, "err", err)
		return false
	}
	oldOwner := b.ownerID
	b.ownerID = fb
	b.Owner.ID = fb
	if u, err := s.userByID(ctx, s.db.R, fb); err == nil {
		b.Owner = u.Ref()
	}
	s.log.InfoContext(ctx, "babysit recovered onto project runner owner", "repo", pr.Repo, "number", pr.Number, "babysit", b.ID, "from", oldOwner, "to", fb)
	return true
}

// isProjectEditor reports whether userID is an active owner or editor of
// projectID.
func (s *Service) isProjectEditor(ctx context.Context, projectID, userID int64) (bool, error) {
	if projectID == 0 || userID == 0 {
		return false, nil
	}
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM project_members m JOIN users u ON u.id = m.user_id
		WHERE m.project_id = ? AND m.user_id = ? AND m.role IN ('owner','editor') AND u.disabled = 0`, projectID, userID).Scan(&n)
	return n > 0, err
}

// isForgeAgentAccount reports whether fp.Author is an admin-configured agent or
// service login on f (forge_people with user_id IS NULL), excluding the forge's
// mirror account and mirror copies whose PR author differs from the forge login.
func (s *Service) isForgeAgentAccount(ctx context.Context, f *Forge, pr *PullRequest, fp *ForgePR) (bool, error) {
	if f == nil || fp == nil || pr == nil || pr.Outside || strings.TrimSpace(fp.Author) == "" {
		return false, nil
	}
	if f.MirrorAccount != "" && strings.EqualFold(fp.Author, f.MirrorAccount) {
		return false, nil
	}
	if pr.Author != "" && !strings.EqualFold(pr.Author, fp.Author) {
		return false, nil
	}
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM forge_people WHERE forge_id = ? AND login = ? COLLATE NOCASE AND user_id IS NULL`, f.ID, fp.Author).Scan(&n)
	return n > 0, err
}

// babysitGateFor is babysitGateRead with awareness of the babysit's explicit
// editor opt-in and admin-configured forge agent accounts (WP-2152). Forks and
// outside PRs are always refused.
func (s *Service) babysitGateFor(ctx context.Context, b *Babysit, pr *PullRequest) (why string, transient bool) {
	f, err := s.forgeByID(ctx, pr.ForgeID)
	cl, ok := s.Forges.(ForgePRs)
	if err != nil || !ok {
		return "Waypoint can't read the pull request from its forge to check who wrote it", true
	}
	fp, err := cl.GetPR(ctx, f, pr.Repo, pr.Number)
	if err != nil {
		return "Waypoint couldn't read the pull request from its forge to check who wrote it", true
	}
	if fp.HeadRepo == "" || !strings.EqualFold(fp.HeadRepo, pr.Repo) {
		if pr.Agent != "" {
			return "it comes from a fork, and a round pushes to a branch of the repository itself", false
		}
		return "this pull request comes from a fork (or its source repository isn't known), and a fork's text isn't handed to a coding agent on a runner; use a provider model for it", false
	}
	if pr.Outside {
		return "this pull request is from outside and must be approved by a person before babysitting", false
	}
	if pr.Agent != "" {
		return "", false
	}
	if s.openedByWaypoint(ctx, pr) {
		return "", false
	}
	projectID, err := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read the project to check a pull request's runner", "repo", pr.Repo, "number", pr.Number, "err", err)
		}
		return "Waypoint couldn't read which project the pull request belongs to, to check its runner", true
	}
	gateWhy := s.runnerGate(ctx, projectID, pr.Repo, fp)
	if gateWhy == "" {
		return "", false
	}
	if b != nil && b.Via != "automation" && b.StartedBy != "" && b.ownerID != 0 {
		editor, err := s.isProjectEditor(ctx, projectID, b.ownerID)
		if err != nil {
			if readFault(err) {
				s.log.WarnContext(ctx, "read whether babysit owner is a project editor", "project", projectID, "owner", b.ownerID, "err", err)
			}
			return "Waypoint couldn't read whether the babysit owner can edit this project", true
		}
		if editor {
			// A person directly opting in via wp pr babysit or web Start approves
			// running this in-repo, non-outside PR on their own runner (D17).
			if b.Agent == "" {
				return "", false
			}
			// An agent opting in on behalf of an editor is allowed when the forge
			// author is an admin-configured agent/service account (not a mirror).
			agentAcct, err := s.isForgeAgentAccount(ctx, f, pr, fp)
			if err != nil {
				if readFault(err) {
					s.log.WarnContext(ctx, "read whether forge author is an agent account", "forge", f.ID, "author", fp.Author, "err", err)
				}
				return "Waypoint couldn't read whether the pull request author is a configured agent account", true
			}
			if agentAcct {
				return "", false
			}
		}
	}
	return gateWhy, false
}

// isRecoverableHandoverWhy reports whether a session-handed-over round failed
// due to runner unavailability or a gate/forge read reason that may have since
// cleared.
func isRecoverableHandoverWhy(why string) bool {
	return strings.Contains(why, "no runner of") ||
		strings.Contains(why, "no online runner of") ||
		strings.Contains(why, "isn't a member") ||
		strings.Contains(why, "couldn't read") ||
		strings.Contains(why, "can't read")
}

// canRecoverSessionRound reports whether a babysit whose last round fell back
// to "session" (and whose session is no longer active) can now recover onto an
// eligible runner — including via project fallback ownership (WP-2152).
func (s *Service) canRecoverSessionRound(ctx context.Context, b *Babysit, pr *PullRequest, last BabysitRound) (bool, error) {
	if why, _ := s.babysitGateFor(ctx, b, pr); why != "" {
		return false, nil
	}
	recoveredOwner := s.maybeRecoverBabysitOwner(ctx, b, pr)
	if !recoveredOwner && !isRecoverableHandoverWhy(last.Why) {
		return false, nil
	}
	runners, err := s.ownerRunners(ctx, b.ownerID)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(runners, claudeReady), nil
}

// strandedSessionWait builds a clear needs_person wait message when a round
// fell back to "session" but there is no active session to receive it.
func (s *Service) strandedSessionWait(ctx context.Context, b *Babysit, pr *PullRequest, last BabysitRound) string {
	reason, _ := s.babysitGateFor(ctx, b, pr)
	if reason == "" {
		if runners, err := s.ownerRunners(ctx, b.ownerID); err == nil && !slices.ContainsFunc(runners, claudeReady) {
			reason = claudeRunnerUnavailableWhy(cmp(b.Owner.DisplayName, "its owner"), runners)
		}
	}
	if reason == "" {
		reason = cmp(last.Why, "no runner available")
	}
	return fmt.Sprintf("round %d needs a person (no live session): %s", last.N, reason)
}

// memberByForgeAuthor finds an active owner or editor of projectID matching
// login by Waypoint username.
func (s *Service) memberByForgeAuthor(ctx context.Context, projectID int64, login string) (int64, error) {
	if projectID == 0 || login == "" {
		return 0, nil
	}
	var id int64
	err := s.db.R.QueryRowContext(ctx, `SELECT u.id FROM project_members m JOIN users u ON u.id = m.user_id
		WHERE m.project_id = ? AND m.role IN ('owner','editor') AND u.disabled = 0 AND u.username = ? COLLATE NOCASE`, projectID, login).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}
