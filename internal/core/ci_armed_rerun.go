package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

// maxArmedHeadReruns caps automatic server-side re-runs per head for armed PRs
// without an active babysit (WP-2239, WP-1851, WP-1899, matching
// cancelledReruns and maxManualReruns).
const maxArmedHeadReruns = 2

// armedRerunState is the per-head JSON state kept in ci_heads.armed_rerun_state
// for armed, own-repo pull requests with no active babysit.
type armedRerunState struct {
	Flake     flakeRerun `json:"flake,omitempty"`
	Fault     string     `json:"fault,omitempty"`
	Cancelled string     `json:"cancelled,omitempty"`
}

func parseArmedRerunState(v string) armedRerunState {
	var st armedRerunState
	if v != "" {
		_ = json.Unmarshal([]byte(v), &st)
	}
	return st
}

func (s *Service) loadArmedHeadRerun(ctx context.Context, forgeID int64, repo, sha string) (headID int64, count int, state armedRerunState, ok bool) {
	if sha == "" {
		return 0, 0, armedRerunState{}, false
	}
	var raw string
	err := s.db.R.QueryRowContext(ctx, `SELECT id, armed_reruns, armed_rerun_state FROM ci_heads
		WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND sha = ?`, forgeID, repo, sha).Scan(&headID, &count, &raw)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) && kernel.ReadFault(err) {
			s.log.WarnContext(ctx, "read armed head rerun state", "repo", repo, "sha", kernel.ShortSHA(sha), "err", err)
		}
		return 0, 0, armedRerunState{}, false
	}
	return headID, count, parseArmedRerunState(raw), true
}

func (s *Service) saveArmedRerunState(ctx context.Context, headID int64, state armedRerunState) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	_, err = s.db.W.ExecContext(ctx, `UPDATE ci_heads SET armed_rerun_state = ? WHERE id = ?`, string(raw), headID)
	if err != nil {
		s.log.WarnContext(ctx, "save armed head rerun state", "head_id", headID, "err", err)
	}
	return err
}

// claimArmedRerun atomically consumes one of a head's server-side re-run slots
// up to maxArmedHeadReruns.
func (s *Service) claimArmedRerun(ctx context.Context, headID int64) (int, bool, error) {
	count, claimed := 0, false
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		res, err := t.ExecContext(ctx, `UPDATE ci_heads SET armed_reruns = armed_reruns + 1 WHERE id = ? AND armed_reruns < ?`, headID, maxArmedHeadReruns)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		claimed = n == 1
		return t.QueryRowContext(ctx, `SELECT armed_reruns FROM ci_heads WHERE id = ?`, headID).Scan(&count)
	})
	return count, claimed, err
}

func (s *Service) releaseArmedRerun(ctx context.Context, headID int64) error {
	return s.write(ctx, SystemActor(), func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE ci_heads SET armed_reruns = MAX(armed_reruns - 1, 0) WHERE id = ?`, headID)
		return err
	})
}

// armedOwnRepoPR reports whether pr is known to come from its own repository
// and is not from outside (WP-ADR11, WP-ADR14). Unknown head repos fail closed.
func (s *Service) armedOwnRepoPR(ctx context.Context, pr *PullRequest) bool {
	if pr == nil || pr.Outside {
		return false
	}
	if pr.headRepo != "" {
		return strings.EqualFold(pr.headRepo, pr.Repo)
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	cl, ok := s.Forges.(ForgePRs)
	if err != nil || !ok {
		return false
	}
	fp, err := cl.GetPR(ctx, f, pr.Repo, pr.Number)
	if err != nil || fp == nil || isForkPR(fp, pr.Repo) {
		return false
	}
	hr := headRepoOf(fp, pr.Repo)
	return hr != "" && strings.EqualFold(hr, pr.Repo)
}

// armedRerunOwner is who a proven flake bug is attributed to when no babysit is
// active on pr.
func (s *Service) armedRerunOwner(ctx context.Context, pr *PullRequest) int64 {
	if id := s.babysitOwnerFor(ctx, pr); id != 0 {
		return id
	}
	return s.repoProjectOwner(ctx, pr.ForgeID, pr.Repo)
}

// checkArmedNoBabysitCI sweeps armed, own-repo pull requests that have no
// active babysit and applies bounded server-side flake, runner-fault, and
// cancelled-check re-runs (WP-2239). It never starts an LLM round and never
// bypasses an explicit person stop.
func (s *Service) checkArmedNoBabysitCI(ctx context.Context) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT p.id FROM pull_requests p
		WHERE p.armed_at IS NOT NULL
		  AND p.state IN ('open','draft')
		  AND p.superseded_at IS NULL
		  AND p.outside = 0
		  AND p.head_sha != ''
		  AND p.ci_sha = p.head_sha
		  AND (
			p.ci_state = 'failed'
			OR (p.ci_state = 'passed' AND EXISTS (
				SELECT 1 FROM ci_heads h
				WHERE h.forge_id = p.forge_id AND h.repo = p.repo COLLATE NOCASE AND h.sha = p.head_sha
				  AND h.armed_rerun_state != ''
			))
		  )
		  AND NOT EXISTS (SELECT 1 FROM babysits b WHERE b.pr_id = p.id AND b.ended_at IS NULL)
		ORDER BY p.updated_at LIMIT 200`)
	if err != nil {
		if kernel.ReadFault(err) {
			s.log.WarnContext(ctx, "list armed pull requests without active babysit for CI reruns", "err", err)
		}
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		unlock, free := s.babysitLocks.tryLock(id)
		if !free {
			continue
		}
		func() {
			defer unlock()
			s.armedNoBabysitCIStepHeld(ctx, id)
		}()
	}
}

func (s *Service) armedNoBabysitCIStep(ctx context.Context, prID int64) {
	defer s.babysitLocks.lock(prID)()
	s.armedNoBabysitCIStepHeld(ctx, prID)
}

func (s *Service) armedNoBabysitCIStepHeld(ctx context.Context, prID int64) {
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return
	}
	if pr.SupersededAt != nil || pr.Outside || pr.HeadSHA == "" || !kernel.SameSHA(pr.ciSHA, pr.HeadSHA) {
		return
	}
	if !s.armedOwnRepoPR(ctx, pr) {
		return
	}
	if pr.State == "merged" {
		if pr.CIState == CIPassed {
			if headID, _, state, ok := s.loadArmedHeadRerun(ctx, pr.ForgeID, pr.Repo, pr.HeadSHA); ok {
				s.armedFlakeProven(ctx, headID, pr, &state)
			}
		}
		return
	}
	if pr.ArmedAt == nil {
		return
	}
	b, err := s.latestBabysit(ctx, s.db.R, pr.ID)
	if err != nil {
		if kernel.ReadFault(err) {
			s.log.WarnContext(ctx, "read latest babysit for armed CI rerun", "pr", pr.ID, "err", err)
		}
		return
	}
	if b != nil {
		// Active babysits own their own reruns; explicit person stops and
		// gave-up babysits are never bypassed.
		if b.Active || b.State == BabysitGaveUp || (b.State == BabysitStopped && b.EndReason != resumeEnded) {
			return
		}
	}
	headID, armedCount, state, ok := s.loadArmedHeadRerun(ctx, pr.ForgeID, pr.Repo, pr.HeadSHA)
	if !ok {
		headID, err = s.trackHead(ctx, pr.ForgeID, pr.Repo, pr.HeadSHA)
		if err != nil {
			return
		}
		armedCount, state = 0, armedRerunState{}
	}
	if pr.CIState == CIPassed {
		if pr.State == "open" || pr.State == "draft" || pr.State == "merged" {
			s.armedFlakeProven(ctx, headID, pr, &state)
		}
		return
	}
	if (pr.State != "open" && pr.State != "draft") || pr.CIState != CIFailed {
		return
	}
	checks, err := s.prChecks(ctx, pr)
	if err != nil {
		if kernel.ReadFault(err) {
			s.log.WarnContext(ctx, "read PR checks for armed CI rerun", "pr", pr.ID, "err", err)
		}
		return
	}
	var failed, cancelled []string
	for _, c := range checks {
		switch {
		case c.State != CheckFailed:
		case cancelledCheck(c.Description):
			cancelled = append(cancelled, c.Name)
		default:
			failed = append(failed, c.Name)
		}
	}
	if len(failed) > 0 {
		rawFaults := s.rawHeadRunnerFaults(ctx, pr)
		if hasServiceFault(rawFaults) && s.prTouchesServiceDef(ctx, pr) {
			// WP-1162: the PR itself edited CI workflow/compose files and hit a
			// service container health check failure; never re-run it.
			return
		}
		if len(rawFaults) > 0 {
			s.armedRerunRunnerFaults(ctx, headID, pr, rawFaults, &state, armedCount)
			return
		}
		if _, _, _, cleared, depOK := s.headDepAgeWait(ctx, pr); depOK && !cleared {
			return
		}
		s.armedRerunForFlake(ctx, headID, pr, failed, &state, armedCount)
		return
	}
	if len(cancelled) > 0 {
		s.armedRerunCancelled(ctx, headID, pr, cancelled, &state, armedCount)
	}
}

func (s *Service) armedFlakeProven(ctx context.Context, headID int64, pr *PullRequest, state *armedRerunState) {
	fr := state.Flake
	if fr.Filed || fr.Cannot || fr.SHA == "" || !kernel.SameSHA(fr.SHA, pr.HeadSHA) || pr.CIState != CIPassed || !kernel.SameSHA(pr.ciSHA, pr.HeadSHA) {
		return
	}
	ownerID := s.armedRerunOwner(ctx, pr)
	if ownerID == 0 {
		return
	}
	key, err := s.fileFlakeAs(ctx, ownerID, pr, fr)
	if err != nil {
		s.log.WarnContext(ctx, "file a flaky check from armed PR rerun", "pr", pr.ID, "err", err)
		return
	}
	if key == "" {
		return
	}
	state.Flake.Filed = true
	if err := s.saveArmedRerunState(ctx, headID, *state); err != nil {
		s.log.WarnContext(ctx, "save a filed armed flake", "pr", pr.ID, "err", err)
	}
}

func (s *Service) armedRerunForFlake(ctx context.Context, headID int64, pr *PullRequest, failed []string, state *armedRerunState, armedCount int) {
	now := s.now()
	fr := state.Flake
	if kernel.SameSHA(fr.SHA, pr.HeadSHA) {
		if fr.Cannot {
			return
		}
		if now.Sub(kernel.MillisToTime(fr.At)) < faultRerunSettle {
			return
		}
		if !fr.Read {
			state.Flake.Read = true
			if err := s.saveArmedRerunState(ctx, headID, *state); err != nil {
				s.log.WarnContext(ctx, "save armed flake read state", "pr", pr.ID, "err", err)
			}
			if f, err := s.forgeByID(ctx, pr.ForgeID); err == nil && s.refreshHead(ctx, f, pr.Repo, pr.HeadSHA) == nil {
				if fresh, err := s.prByID(ctx, s.db.R, pr.ID); err == nil && fresh.CIState == CIPassed && kernel.SameSHA(fresh.ciSHA, pr.HeadSHA) {
					s.armedFlakeProven(ctx, headID, fresh, state)
				}
			}
		}
		return
	}
	if armedCount >= maxArmedHeadReruns {
		return
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	cl, ok := s.Forges.(ForgeCIRetry)
	if err != nil || !ok || f.token == "" {
		return
	}
	if can, err := cl.CanRetryChecks(ctx, f); err != nil || !can {
		return
	}
	checks, err := s.flakeChecks(ctx, pr)
	if err != nil {
		s.log.WarnContext(ctx, "read failed checks before armed flake re-run", "pr", pr.ID, "err", err)
		return
	}
	count, claimed, err := s.claimArmedRerun(ctx, headID)
	if err != nil {
		s.log.WarnContext(ctx, "claim armed flake re-run", "pr", pr.ID, "err", err)
		return
	}
	if !claimed {
		return
	}
	state.Flake = flakeRerun{SHA: pr.HeadSHA, At: now.UnixMilli(), Checks: checks}
	if err := s.saveArmedRerunState(ctx, headID, *state); err != nil {
		if rerr := s.releaseArmedRerun(ctx, headID); rerr != nil {
			s.log.WarnContext(ctx, "release armed flake re-run after save error", "pr", pr.ID, "err", rerr)
		}
		return
	}
	s.keepFailedEvidence(ctx, f, pr.Repo, pr.HeadSHA)
	s.noteCIActive(f.ID, pr.Repo)
	n, err := cl.RetryChecks(ctx, f, pr.Repo, pr.HeadSHA)
	if err != nil {
		s.log.WarnContext(ctx, "re-run failed checks on armed PR to rule out a flake", "pr", pr.ID, "asked", n, "err", err)
	}
	if n == 0 {
		if rerr := s.releaseArmedRerun(ctx, headID); rerr != nil {
			s.log.WarnContext(ctx, "release armed flake re-run after zero jobs", "pr", pr.ID, "err", rerr)
		}
		if err == nil {
			state.Flake = flakeRerun{SHA: pr.HeadSHA, At: now.UnixMilli(), Cannot: true}
		} else {
			state.Flake = flakeRerun{}
		}
		if serr := s.saveArmedRerunState(ctx, headID, *state); serr != nil {
			s.log.WarnContext(ctx, "clear armed flake re-run state", "pr", pr.ID, "err", serr)
		}
		return
	}
	s.log.InfoContext(ctx, "re-ran failed checks to rule out a flake on armed PR without active babysit",
		"repo", pr.Repo, "number", pr.Number, "head", kernel.ShortSHA(pr.HeadSHA), "checks", joinAnd(failed), "jobs", n, "count", count, "max", maxArmedHeadReruns)
}

func (s *Service) armedRerunRunnerFaults(ctx context.Context, headID int64, pr *PullRequest, faults map[string]*RunnerFault, state *armedRerunState, armedCount int) {
	if fresh := s.rereadHead(ctx, pr, faultRerunSettle); fresh != nil {
		if fresh.CIState != CIFailed || !kernel.SameSHA(fresh.HeadSHA, pr.HeadSHA) {
			return
		}
		rawFaults := s.rawHeadRunnerFaults(ctx, fresh)
		if len(rawFaults) == 0 || (hasServiceFault(rawFaults) && s.prTouchesServiceDef(ctx, fresh)) {
			return
		}
		faults = rawFaults
	}
	now := s.now()
	limit := timeLimitOnly(faults)
	st := parseFaultRerun(state.Fault)
	save := func() error {
		state.Fault = st.String()
		return s.saveArmedRerunState(ctx, headID, *state)
	}
	if st.begin(pr.HeadSHA, now.UnixMilli()) {
		_ = save()
	}
	if st.noteKinds(faultKinds(faults)) {
		_ = save()
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return
	}
	cl, _ := s.Forges.(ForgeCIRetry)
	if s.rerunRefused(ctx, f, cl) != "" {
		return
	}
	if st.last > 0 && now.Sub(kernel.MillisToTime(st.last)) < faultRerunSettle {
		return
	}
	if armedCount >= maxArmedHeadReruns {
		return
	}
	if limit && (s.timeLimitRerunsSpent(ctx, pr.ForgeID, pr.Repo, faults, st.streak) || timeLimitAttemptsCapped(st)) {
		return
	}
	if at := st.nextTry(); now.Before(at) {
		return
	}
	sick, hostWait, _ := s.faultHosts(ctx, pr.ForgeID, faults, now.Sub(kernel.MillisToTime(max(st.first, st.last))))
	if sick != "" || hostWait {
		return
	}
	count, claimed, err := s.claimArmedRerun(ctx, headID)
	if err != nil {
		s.log.WarnContext(ctx, "claim armed runner-fault re-run", "pr", pr.ID, "err", err)
		return
	}
	if !claimed {
		return
	}
	prev := st
	st.n++
	st.streak++
	st.last = now.UnixMilli()
	if save() != nil {
		st = prev
		if rerr := s.releaseArmedRerun(ctx, headID); rerr != nil {
			s.log.WarnContext(ctx, "release armed runner-fault re-run after save error", "pr", pr.ID, "err", rerr)
		}
		return
	}
	s.noteCIActive(f.ID, pr.Repo)
	n, err := cl.RetryChecks(ctx, f, pr.Repo, pr.HeadSHA)
	if err != nil {
		s.log.WarnContext(ctx, "re-run runner-fault jobs on armed PR without active babysit", "repo", pr.Repo, "pr", pr.Number, "err", err)
	}
	if n == 0 {
		if rerr := s.releaseArmedRerun(ctx, headID); rerr != nil {
			s.log.WarnContext(ctx, "release armed runner-fault re-run after zero jobs", "pr", pr.ID, "err", rerr)
		}
		if limit && err != nil {
			st.streak--
			_ = save()
		}
		return
	}
	s.log.InfoContext(ctx, "re-ran runner-fault checks on armed PR without active babysit",
		"repo", pr.Repo, "number", pr.Number, "head", kernel.ShortSHA(pr.HeadSHA), "faults", faultSummary(faults), "jobs", n, "count", count, "max", maxArmedHeadReruns)
}

func (s *Service) armedRerunCancelled(ctx context.Context, headID int64, pr *PullRequest, names []string, state *armedRerunState, armedCount int) {
	now := s.now()
	st := parseFaultRerun(state.Cancelled)
	save := func() error {
		state.Cancelled = st.String()
		return s.saveArmedRerunState(ctx, headID, *state)
	}
	if st.begin(pr.HeadSHA, now.UnixMilli()) {
		_ = save()
	}
	if now.Sub(kernel.MillisToTime(max(st.first, st.last))) < faultRerunSettle {
		return
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err == nil && s.refreshHead(ctx, f, pr.Repo, pr.HeadSHA) == nil {
		if fresh, err := s.prByID(ctx, s.db.R, pr.ID); err == nil {
			if cs, err := s.prChecks(ctx, fresh); err == nil && !cancelledOnly(cs) {
				return
			}
		}
	}
	cl, ok := s.Forges.(ForgeCIRetry)
	if err != nil || !ok || f.token == "" {
		return
	}
	if can, err := cl.CanRetryChecks(ctx, f); err != nil || !can {
		return
	}
	if armedCount >= maxArmedHeadReruns || st.n >= cancelledReruns {
		return
	}
	count, claimed, err := s.claimArmedRerun(ctx, headID)
	if err != nil {
		s.log.WarnContext(ctx, "claim armed cancelled re-run", "pr", pr.ID, "err", err)
		return
	}
	if !claimed {
		return
	}
	prev := st
	st.n++
	st.last = now.UnixMilli()
	if save() != nil {
		st = prev
		if rerr := s.releaseArmedRerun(ctx, headID); rerr != nil {
			s.log.WarnContext(ctx, "release armed cancelled re-run after save error", "pr", pr.ID, "err", rerr)
		}
		return
	}
	s.noteCIActive(f.ID, pr.Repo)
	n, err := cl.RetryChecks(ctx, f, pr.Repo, pr.HeadSHA)
	if err != nil {
		s.log.WarnContext(ctx, "re-run cancelled checks on armed PR without active babysit", "repo", pr.Repo, "pr", pr.Number, "err", err)
	}
	if n == 0 {
		if rerr := s.releaseArmedRerun(ctx, headID); rerr != nil {
			s.log.WarnContext(ctx, "release armed cancelled re-run after zero jobs", "pr", pr.ID, "err", rerr)
		}
		st.n--
		_ = save()
		return
	}
	s.log.InfoContext(ctx, "re-ran cancelled checks on armed PR without active babysit",
		"repo", pr.Repo, "number", pr.Number, "head", kernel.ShortSHA(pr.HeadSHA), "checks", strings.Join(names, ", "), "jobs", n, "count", count, "max", maxArmedHeadReruns)
}
