package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// baseBranchTip reads pr's base branch tip and previous SHA from
// branch_activity. Missing rows return empty strings with nil error.
func (s *Service) baseBranchTip(ctx context.Context, pr *PullRequest) (tip, before string, err error) {
	err = s.db.R.QueryRowContext(ctx, `SELECT head_sha, before_sha FROM branch_activity WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND branch = ?`,
		pr.ForgeID, pr.Repo, pr.BaseRef).Scan(&tip, &before)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	return tip, before, nil
}

// baseFailing reads the jobs that fail on pr's base's tip, as its CI last
// reported them; none while it runs or when the tip isn't known. A read that
// failed is an error, not "none fail": the line would take a failure of the
// base for the pull request's own and eject it.
func (s *Service) baseFailing(ctx context.Context, pr *PullRequest) (string, map[string]bool, error) {
	tip, _, err := s.baseBranchTip(ctx, pr)
	if err != nil || tip == "" {
		return "", nil, err
	}
	failing, err := s.baseFailingAt(ctx, pr, tip)
	return tip, failing, err
}

// baseFailingAt is baseFailing for a tip the caller already chose.
func (s *Service) baseFailingAt(ctx context.Context, pr *PullRequest, tip string) (map[string]bool, error) {
	checks, err := s.shaChecks(ctx, pr.ForgeID, pr.Repo, tip)
	if err != nil {
		return nil, err
	}
	failing, _ := baseJobStates(checks)
	return failing, nil
}

// baseJobStates extracts failing and non-skipped passing base jobs from checks.
func baseJobStates(checks []CommitCheck) (failing, passed map[string]bool) {
	failing = map[string]bool{}
	passed = map[string]bool{}
	for _, c := range dropSuperseded(checks) {
		if ownCheck(c.Name) || checkJobName(c.Name) == advisoriesJob {
			continue
		}
		switch {
		case c.State == CheckFailed:
			failing[checkJob(c.Name)] = true
		case c.State == CheckSuccess && !skippedCheck(c):
			passed[checkJob(c.Name)] = true
		}
	}
	return failing, passed
}

// checkJob is a check's job, the same on a push and on a pull request.
func checkJob(name string) string {
	if job, ok := jobOf(name); ok {
		return job
	}
	return name
}

// checkJobName is the workflow job a check is, as the forge's job list
// (ci_jobs) names it: "ci / backend shard 1 (pull_request)" is
// "backend shard 1".
func checkJobName(name string) string {
	job := checkJob(name)
	if _, j, ok := strings.Cut(job, " / "); ok {
		return j
	}
	return job
}

// shaChecks reads the checks Waypoint has stored for a commit.
func (s *Service) shaChecks(ctx context.Context, forgeID int64, repo, sha string) ([]CommitCheck, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT c.name, c.state, c.description FROM ci_checks c JOIN ci_heads h ON h.id = c.head_id
		WHERE h.forge_id = ? AND h.repo = ? COLLATE NOCASE AND h.sha = ?`, forgeID, repo, sha)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CommitCheck
	for rows.Next() {
		var c CommitCheck
		if err := rows.Scan(&c.Name, &c.State, &c.Description); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// fixesBaseChecks reports whether pr's head passed (ran, not skipped) at least
// one failing base job and failed or left pending none of them, using only
// stored SQLite checks.
func (s *Service) fixesBaseChecks(ctx context.Context, pr *PullRequest, failing map[string]bool) (bool, error) {
	checks, err := s.shaChecks(ctx, pr.ForgeID, pr.Repo, pr.HeadSHA)
	if err != nil {
		return false, fmt.Errorf("read a head's checks: %w", err)
	}
	passed := false
	for _, c := range dropSuperseded(checks) {
		if !failing[checkJob(c.Name)] {
			continue
		}
		switch {
		case c.State == CheckFailed, c.State == CheckPending:
			return false, nil
		case c.State == CheckSuccess && !skippedCheck(c):
			passed = true
		}
	}
	return passed, nil
}

// fixesBaseCached is fixesBase without outbound forge calls: it checks stored
// SQLite CI checks and trusts only the s.baseRed ancestry cache populated by
// the merge line (WP-2867).
func (s *Service) fixesBaseCached(ctx context.Context, pr *PullRequest, tip string, failing map[string]bool) (bool, error) {
	ok, err := s.fixesBaseChecks(ctx, pr, failing)
	if err != nil || !ok {
		return false, err
	}
	v, cached := s.baseRed.Load("holds:" + tip + ":" + pr.HeadSHA)
	return cached && v.(bool), nil
}

// fixesBase: pr's head passes (ran, not skipped) a job of failing and fails
// none of them, and holds the base's tip, so it passed on top of what fails.
func (s *Service) fixesBase(ctx context.Context, pr *PullRequest, tip string, failing map[string]bool) (bool, error) {
	ok, err := s.fixesBaseChecks(ctx, pr, failing)
	if err != nil || !ok {
		return false, err
	}
	key := "holds:" + tip + ":" + pr.HeadSHA
	if v, ok := s.baseRed.Load(key); ok {
		return v.(bool), nil
	}
	cl, ok := s.Forges.(ForgeUpToDate)
	if !ok {
		return false, nil
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil || f.token == "" {
		return false, nil
	}
	holds, err := cl.Contains(ctx, f, pr.Repo, tip, pr.HeadSHA)
	if err != nil {
		s.log.WarnContext(ctx, "ask whether a head holds the base's tip", "pr", pr.ID, "err", err)
		return false, nil
	}
	s.baseRed.Store(key, holds)
	return holds, nil
}

// allFailedBaseRed reports whether failed is non-empty and every check in it
// matches a job already failing on the base branch.
func allFailedBaseRed(failed []string, baseRed map[string]bool) bool {
	if len(failed) == 0 || len(baseRed) == 0 {
		return false
	}
	for _, name := range failed {
		if !baseRed[checkJob(name)] {
			return false
		}
	}
	return true
}

// anyFailedBaseRed reports whether any check in failed matches a job currently
// failing on the base branch.
func anyFailedBaseRed(failed []string, baseRed map[string]bool) bool {
	if len(failed) == 0 || len(baseRed) == 0 {
		return false
	}
	for _, name := range failed {
		if baseRed[checkJob(name)] {
			return true
		}
	}
	return false
}

const baseRedWaitPrefix = "waiting for failing base check"

func baseRedWaitText(baseRef string, failed []string) string {
	return fmt.Sprintf("%s%s on %s to pass: %s", baseRedWaitPrefix, plural(len(failed)), cmp(baseRef, "its base"), joinAnd(failed))
}

func baseRedPendingWaitText(baseRef, tip string, failed []string) string {
	base := cmp(baseRef, "its base")
	return fmt.Sprintf("%s (new %s tip %s CI is still pending)", baseRedWaitText(baseRef, failed), base, short(tip))
}

// baseBranchRed remembers the last observed failing jobs on a base branch
// (keyed by forge, repo, and branch rather than per babysit) so pending CI
// windows — both new pushes and CI re-runs on an already-broken tip — carry
// forward failing base jobs until the base tip settles or each job passes
// (WP-2832, audits 6107.5, 6122.4, 6145.2, 6160.1).
type baseBranchRed struct {
	Tip  string   `json:"tip"`
	Jobs []string `json:"jobs"`
}

func baseBranchRedKey(forgeID int64, repo, branch string) string {
	return fmt.Sprintf("base_red:%d:%s:%s", forgeID, strings.ToLower(repo), branch)
}

func (s *Service) loadBaseBranchRed(ctx context.Context, forgeID int64, repo, branch string) baseBranchRed {
	var st baseBranchRed
	if v, err := s.serverSetting(ctx, s.db.R, baseBranchRedKey(forgeID, repo, branch)); err == nil && v != "" {
		_ = json.Unmarshal([]byte(v), &st)
	}
	return st
}

func (s *Service) saveBaseBranchRed(ctx context.Context, forgeID int64, repo, branch string, st baseBranchRed) {
	st.Jobs = slices.Clone(st.Jobs)
	slices.Sort(st.Jobs)
	st.Jobs = slices.Compact(st.Jobs)
	cur := s.loadBaseBranchRed(ctx, forgeID, repo, branch)
	if sameSHA(cur.Tip, st.Tip) && slices.Equal(cur.Jobs, st.Jobs) {
		return
	}
	v, err := json.Marshal(st)
	if err != nil {
		s.log.WarnContext(ctx, "marshal base-branch red state", "repo", repo, "branch", branch, "err", err)
		return
	}
	s.putSetting(ctx, baseBranchRedKey(forgeID, repo, branch), string(v))
}

func (s *Service) clearBaseBranchRed(ctx context.Context, forgeID int64, repo, branch string) {
	if st := s.loadBaseBranchRed(ctx, forgeID, repo, branch); st.Tip != "" || len(st.Jobs) > 0 {
		s.dropSetting(ctx, baseBranchRedKey(forgeID, repo, branch))
	}
}

// syncBaseBranchRedTx keeps branch-scoped base_red state aligned with CI
// refreshes on tracked branch tips. It runs inside refreshHead's write
// transaction before ci_checks and ci_heads are overwritten, so a CI re-run
// transitioning a broken base tip from failed to pending snapshots the tip's
// failing jobs atomically before they become pending (audit 6160.1).
func (s *Service) syncBaseBranchRedTx(ctx context.Context, t *tx, forgeID int64, repo, sha string, headID int64, state string, checks []CommitCheck) {
	rows, err := t.QueryContext(ctx, `SELECT branch FROM branch_activity WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND head_sha = ?`,
		forgeID, repo, sha)
	if err != nil {
		s.log.DebugContext(ctx, "read tracked branches for base-red sync", "repo", repo, "sha", short(sha), "err", err)
		return
	}
	var branches []string
	for rows.Next() {
		var branch string
		if rows.Scan(&branch) == nil && branch != "" {
			branches = append(branches, branch)
		}
	}
	rows.Close()
	if len(branches) == 0 {
		return
	}

	upsert := func(jobs []string) {
		v, merr := json.Marshal(baseBranchRed{Tip: sha, Jobs: jobs})
		if merr != nil {
			s.log.WarnContext(ctx, "marshal base-branch red state during CI refresh", "repo", repo, "sha", short(sha), "err", merr)
			return
		}
		for _, branch := range branches {
			if _, err := t.ExecContext(ctx, `INSERT INTO server_settings(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
				baseBranchRedKey(forgeID, repo, branch), string(v)); err != nil {
				s.log.WarnContext(ctx, "save base-branch red state during CI refresh", "repo", repo, "branch", branch, "err", err)
			}
		}
	}
	clearAll := func() {
		for _, branch := range branches {
			if _, err := t.ExecContext(ctx, `DELETE FROM server_settings WHERE key = ?`,
				baseBranchRedKey(forgeID, repo, branch)); err != nil {
				s.log.WarnContext(ctx, "clear base-branch red state during CI refresh", "repo", repo, "branch", branch, "err", err)
			}
		}
	}

	switch state {
	case CIFailed:
		failing, _ := baseJobStates(checks)
		if len(failing) > 0 {
			upsert(slices.Sorted(maps.Keys(failing)))
		} else {
			clearAll()
		}
	case CIPassed, CINone:
		clearAll()
	case CIPending:
		var prevState string
		if err := t.QueryRowContext(ctx, `SELECT state FROM ci_heads WHERE id = ?`, headID).Scan(&prevState); err != nil || prevState != CIFailed {
			return
		}
		crows, err := t.QueryContext(ctx, `SELECT name, state, description FROM ci_checks WHERE head_id = ?`, headID)
		if err != nil {
			return
		}
		var prevChecks []CommitCheck
		for crows.Next() {
			var c CommitCheck
			if crows.Scan(&c.Name, &c.State, &c.Description) == nil {
				prevChecks = append(prevChecks, c)
			}
		}
		crows.Close()
		prevFailing, _ := baseJobStates(prevChecks)
		if len(prevFailing) > 0 {
			upsert(slices.Sorted(maps.Keys(prevFailing)))
		}
	}
}

func failedJobList(failed []string) []string {
	jobs := make([]string, 0, len(failed))
	for _, name := range failed {
		jobs = append(jobs, checkJob(name))
	}
	slices.Sort(jobs)
	return slices.Compact(jobs)
}

// baseTipCISettled reports whether tip has a settled CI state stored in
// ci_heads (passed, failed, or none). Missing or pending rows return false so
// a base-red hold is not dropped while CI is still running (audits 6107.5,
// 6145.2).
func (s *Service) baseTipCISettled(ctx context.Context, pr *PullRequest, tip string) (bool, error) {
	var state string
	err := s.db.R.QueryRowContext(ctx, `SELECT state FROM ci_heads WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND sha = ?`,
		pr.ForgeID, pr.Repo, tip).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return state == CIPassed || state == CIFailed || state == CINone, nil
}

// effectiveBaseRed returns the base branch's current tip, the reference tip
// for fixesBase checks, the jobs currently considered failing on pr.BaseRef,
// and whether tip's CI is still unsettled (pending).
//
// When tip's CI has settled, failing is strictly tip's live failing jobs. When
// tip's CI is pending, failing is the union of tip's already-failed jobs and
// carried prior failing jobs (from tip itself on a CI re-run, or from
// before_sha / branch memory on a newly pushed tip), minus any job that has
// already passed (non-skipped) on tip (audits 6107.5, 6145.2, 6160.1).
func (s *Service) effectiveBaseRed(ctx context.Context, pr *PullRequest, syncMem bool) (tip, refTip string, failing map[string]bool, pending bool, err error) {
	tip, before, err := s.baseBranchTip(ctx, pr)
	if err != nil || tip == "" {
		return "", "", nil, false, err
	}
	checks, err := s.shaChecks(ctx, pr.ForgeID, pr.Repo, tip)
	if err != nil {
		return "", "", nil, false, err
	}
	settled, err := s.baseTipCISettled(ctx, pr, tip)
	if err != nil {
		return "", "", nil, false, err
	}
	liveFailing, livePassed := baseJobStates(checks)
	if settled {
		if syncMem {
			if len(liveFailing) > 0 {
				s.saveBaseBranchRed(ctx, pr.ForgeID, pr.Repo, pr.BaseRef, baseBranchRed{
					Tip:  tip,
					Jobs: slices.Sorted(maps.Keys(liveFailing)),
				})
			} else {
				s.clearBaseBranchRed(ctx, pr.ForgeID, pr.Repo, pr.BaseRef)
			}
		}
		return tip, tip, liveFailing, false, nil
	}

	mem := s.loadBaseBranchRed(ctx, pr.ForgeID, pr.Repo, pr.BaseRef)
	var prior []string
	refTip = tip
	switch {
	case mem.Tip != "" && sameSHA(mem.Tip, tip):
		// CI is being re-run on the same tip already observed failing;
		// before_sha is an older commit and must not clear this hold.
		prior = mem.Jobs
	case before != "" && !sameSHA(before, tip):
		beforeSettled, berr := s.baseTipCISettled(ctx, pr, before)
		if berr != nil {
			return "", "", nil, false, berr
		}
		prevRed, perr := s.baseFailingAt(ctx, pr, before)
		if perr != nil {
			return "", "", nil, false, perr
		}
		if beforeSettled {
			if len(prevRed) > 0 {
				prior = slices.Sorted(maps.Keys(prevRed))
				refTip = before
				if syncMem {
					s.saveBaseBranchRed(ctx, pr.ForgeID, pr.Repo, pr.BaseRef, baseBranchRed{
						Tip:  before,
						Jobs: prior,
					})
				}
			} else if syncMem {
				s.clearBaseBranchRed(ctx, pr.ForgeID, pr.Repo, pr.BaseRef)
			}
		} else {
			merged := maps.Clone(prevRed)
			if merged == nil {
				merged = map[string]bool{}
			}
			for _, j := range mem.Jobs {
				merged[j] = true
			}
			prior = slices.Sorted(maps.Keys(merged))
			if mem.Tip != "" {
				refTip = mem.Tip
			} else {
				refTip = before
			}
		}
	default:
		prior = mem.Jobs
		if mem.Tip != "" {
			refTip = mem.Tip
		}
	}

	combined := maps.Clone(liveFailing)
	if combined == nil {
		combined = map[string]bool{}
	}
	for _, j := range prior {
		if !livePassed[j] {
			combined[j] = true
		}
	}
	if len(liveFailing) > 0 && len(prior) == 0 {
		refTip = tip
	}
	return tip, refTip, combined, true, nil
}

func baseRedRereadKey(forgeID int64, repo, tip string) string {
	return "reread:" + strconv.FormatInt(forgeID, 10) + ":" + strings.ToLower(repo) + ":" + tip
}

// refreshBaseTipIfStale re-reads tip's CI from the forge at most once per
// every interval across all PRs waiting on that base tip (audit 6107.6).
func (s *Service) refreshBaseTipIfStale(ctx context.Context, pr *PullRequest, tip string, every time.Duration) bool {
	key := baseRedRereadKey(pr.ForgeID, pr.Repo, tip)
	now := s.now()
	if at, ok := s.baseRed.Load(key); ok && now.Sub(at.(time.Time)) < every {
		return false
	}
	s.baseRed.Store(key, now)
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return false
	}
	if err := s.refreshHead(ctx, f, pr.Repo, tip); err != nil {
		s.log.DebugContext(ctx, "refresh base tip checks", "repo", pr.Repo, "tip", short(tip), "err", err)
		return false
	}
	return true
}

func (s *Service) holdBaseRed(ctx context.Context, b *Babysit, pr *PullRequest, msg string) {
	nudged := false
	if pr.WipAuto && pr.State == "open" {
		if err := s.markDraft(ctx, pr); err != nil {
			s.log.WarnContext(ctx, "put a pull request back to draft", "pr", pr.ID, "err", err)
		} else {
			pr.State, pr.ReadyAt = "draft", nil
			nudged = true
		}
	}
	if pr.QueuedAt != nil {
		s.leaveQueueWhy(ctx, pr, msg)
		pr.QueuedAt = nil
		nudged = true
	}
	if nudged {
		s.nudgeLine(ctx, pr)
	}
	s.setState(ctx, b, pr, BabysitWatching, msg)
}

func (s *Service) prChurnTripped(ctx context.Context, pr *PullRequest, churn *PRChurnStatus) bool {
	if churn == nil {
		churn = s.prChurnStatus(ctx, pr)
	}
	return churn != nil && churn.HoldActive && churn.Report.Tripped
}

// syncAfterBaseRecovery merges pr's recovered base branch into pr before
// falling through to flake retries or LLM rounds, so a PR held or unparked on
// a broken base picks up the green base fix cleanly with zero LLM rounds.
func (s *Service) syncAfterBaseRecovery(ctx context.Context, b *Babysit, pr *PullRequest) bool {
	base := cmp(pr.BaseRef, "its base")
	switch s.syncBranchBeforeRerun(ctx, b, pr, true) {
	case syncUpdated, syncWaiting:
		s.setState(ctx, b, pr, BabysitWatching, checksWait+" after merging "+base+" into it")
		return true
	case syncLanded:
		s.setState(ctx, b, pr, BabysitWatching, "its work is already on "+base+"; finishing it")
		return true
	case syncConflict:
		s.dropLineForConflict(ctx, b, pr)
		return true
	default:
		return false
	}
}

// waitForBaseRed holds a pull request in BabysitWatching (leaving the merge
// line and returning a WipAuto front PR to draft if needed) while
// effectiveBaseRed covers every failing check on pr and the PR is not itself
// fixing the base, avoiding futile runner rounds and needs_person parking
// (WP-2832, audits 6107.5, 6122.4, 6145.2, 6160.1). While already holding, it
// periodically re-reads the base tip so a missed webhook turning the base
// green releases the hold (audit 6107.6); when the base settles and recovers,
// it syncs a behind PR onto the green base before falling through to retries
// or runner rounds.
func (s *Service) waitForBaseRed(ctx context.Context, b *Babysit, pr *PullRequest, failed []string, churn *PRChurnStatus) bool {
	if pr.Outside || len(failed) == 0 || (b.State == BabysitNeedsPerson && isInvalidJobWait(b.Wait)) {
		return false
	}
	tip, _, err := s.baseBranchTip(ctx, pr)
	if err != nil {
		s.log.WarnContext(ctx, "read base branch tip before dispatching a round", "pr", pr.ID, "err", err)
		return false
	}
	if tip == "" {
		if s.updatePendingForHead(pr) && !s.prChurnTripped(ctx, pr, churn) {
			return s.syncAfterBaseRecovery(ctx, b, pr)
		}
		return false
	}
	waitingBaseRed := b.State == BabysitWatching && strings.HasPrefix(b.Wait, baseRedWaitPrefix)
	tip, refTip, baseRed, pending, err := s.effectiveBaseRed(ctx, pr, true)
	if err != nil {
		s.log.WarnContext(ctx, "read what fails on the base before dispatching a round", "pr", pr.ID, "err", err)
		return false
	}
	if waitingBaseRed && tip != "" && allFailedBaseRed(failed, baseRed) && s.refreshBaseTipIfStale(ctx, pr, tip, parkReread) {
		tip, refTip, baseRed, pending, err = s.effectiveBaseRed(ctx, pr, true)
		if err != nil {
			s.log.WarnContext(ctx, "read what fails on the base after refreshing base tip", "pr", pr.ID, "err", err)
			return false
		}
	}
	if tip == "" || s.prChurnTripped(ctx, pr, churn) {
		return false
	}
	if !allFailedBaseRed(failed, baseRed) {
		if (waitingBaseRed && !pending && !anyFailedBaseRed(failed, baseRed)) || s.updatePendingForHead(pr) {
			return s.syncAfterBaseRecovery(ctx, b, pr)
		}
		return false
	}
	fixes, err := s.fixesBase(ctx, pr, refTip, baseRed)
	if err != nil {
		s.log.WarnContext(ctx, "check whether a pull request fixes the base before holding for base-red checks", "pr", pr.ID, "err", err)
		return false
	}
	if fixes {
		return false
	}
	s.baseRed.LoadOrStore(baseRedRereadKey(pr.ForgeID, pr.Repo, tip), s.now())
	msg := baseRedWaitText(pr.BaseRef, failed)
	if pending {
		msg = baseRedPendingWaitText(pr.BaseRef, tip, failed)
	}
	s.holdBaseRed(ctx, b, pr, msg)
	return true
}

// parkedChecksBase reports whether every currently failing check was recorded
// as RoundBase on the parked round r (in r.Ledger, or via r.WorkClass when
// r.Ledger is empty and r.ParkedChecks covers every failing check).
func parkedChecksBase(r *BabysitRound, failed []string) bool {
	if len(failed) == 0 {
		return false
	}
	if len(r.Ledger) > 0 {
		baseJobs := map[string]bool{}
		for _, e := range r.Ledger {
			if e.Kind == "check" && e.Class == RoundBase {
				baseJobs[checkJob(e.ID)] = true
			}
		}
		return allFailedBaseRed(failed, baseJobs)
	}
	if r.WorkClass != RoundBase {
		return false
	}
	parkedJobs := map[string]bool{}
	for _, name := range r.ParkedChecks {
		parkedJobs[checkJob(name)] = true
	}
	return allFailedBaseRed(failed, parkedJobs)
}

// unparkBaseRed releases a PR already parked solely over failed checks when
// every currently failing check either is covered by effectiveBaseRed (with no
// base fix) or was recorded as RoundBase on the parked round, and no live
// conflict, comment work, audit work, or churn hold remains (audits 6107.2,
// 6122.1, 6122.2, 6145.1, 6145.2, 6160.1, WP-2832). An explicit assessor
// question or request wait is preserved unless the parked round itself was
// solely RoundBase (or, for a request wait without an explicit question, every
// failing check was RoundBase and the wait came from sharedWaits rather than a
// named request).
func (s *Service) unparkBaseRed(ctx context.Context, b *Babysit, pr *PullRequest) bool {
	r := lastRound(b)
	if r == nil || pr.Outside || r.Parked == "" || r.Reply != "" ||
		len(r.ParkedOn) > 0 || len(r.ParkNamed) > 0 || r.ParkedChurn || r.ParkedAuditVerify ||
		len(r.ParkedChecks) == 0 {
		return false
	}
	if r.RestUntil.IsZero() && s.parkAnswer(ctx, b, r) != "" {
		return false
	}
	if pr.ciSHA != pr.HeadSHA || pr.CIState != CIFailed {
		return false
	}
	checks, err := s.prChecks(ctx, pr)
	if err != nil {
		return false
	}
	var failed []string
	for _, c := range checks {
		if c.State == CheckFailed && !cancelledCheck(c.Description) {
			failed = append(failed, c.Name)
		}
	}
	if len(failed) == 0 || s.roundConflict(ctx, pr) || len(s.auditRoundWork(ctx, b, pr.ID)) > 0 {
		return false
	}
	comments, err := s.reviewComments(ctx, s.db.R, pr.ID)
	if err != nil {
		return false
	}
	if work, _, person := s.commentWork(ctx, pr, b, comments); len(work) > 0 || len(person) > 0 {
		return false
	}
	if s.prChurnTripped(ctx, pr, nil) {
		return false
	}
	baseParked := parkedChecksBase(r, failed)
	if asksPerson(r) {
		if !baseParked || !roundIsBaseOnly(*r) {
			return false
		}
	} else if len(r.WaitsOn) > 0 {
		if !baseParked || (!roundIsBaseOnly(*r) && len(s.namedRequests(ctx, pr, r.Question+"\n"+r.Answer)) > 0) {
			return false
		}
	}
	tip, refTip, baseRed, pending, err := s.effectiveBaseRed(ctx, pr, true)
	if err != nil {
		return false
	}
	var msg string
	var seedPending []string
	coveredByBase := tip != "" && allFailedBaseRed(failed, baseRed) && (!pending || baseParked)
	if coveredByBase {
		fixes, err := s.fixesBase(ctx, pr, refTip, baseRed)
		if err != nil || fixes {
			return false
		}
		if pending {
			msg = baseRedPendingWaitText(pr.BaseRef, tip, failed)
		} else {
			msg = baseRedWaitText(pr.BaseRef, failed)
		}
	} else {
		if !baseParked {
			return false
		}
		if tip != "" && pending {
			_, before, berr := s.baseBranchTip(ctx, pr)
			if berr != nil {
				return false
			}
			beforeRecovered := false
			if before != "" && !sameSHA(before, tip) {
				if settled, serr := s.baseTipCISettled(ctx, pr, before); serr != nil {
					return false
				} else if settled {
					prevRed, perr := s.baseFailingAt(ctx, pr, before)
					if perr != nil {
						return false
					}
					beforeRecovered = !allFailedBaseRed(failed, prevRed)
				}
			}
			if !beforeRecovered {
				msg = baseRedPendingWaitText(pr.BaseRef, tip, failed)
				seedPending = failedJobList(failed)
			}
		}
		if msg == "" {
			msg = fmt.Sprintf("rechecking previously base-red check%s on %s: %s", plural(len(failed)), short(pr.HeadSHA), joinAnd(failed))
		}
	}
	r.Reply = capText(fmt.Sprintf("Released from park: %s.", msg), 4000)
	raw, err := json.Marshal(b.Rounds)
	if err != nil {
		s.log.WarnContext(ctx, "marshal babysit rounds while releasing base-red park", "pr", pr.ID, "err", err)
		r.Reply = ""
		return false
	}
	if err := s.setBabysit(ctx, b, map[string]any{"rounds": string(raw)}); err != nil {
		r.Reply = ""
		return false
	}
	s.withdrawParkRequest(ctx, b, r)
	if len(seedPending) > 0 && tip != "" {
		mem := s.loadBaseBranchRed(ctx, pr.ForgeID, pr.Repo, pr.BaseRef)
		merged := map[string]bool{}
		if sameSHA(mem.Tip, tip) {
			for _, j := range mem.Jobs {
				merged[j] = true
			}
		}
		for _, j := range seedPending {
			merged[j] = true
		}
		s.saveBaseBranchRed(ctx, pr.ForgeID, pr.Repo, pr.BaseRef, baseBranchRed{
			Tip:  tip,
			Jobs: slices.Sorted(maps.Keys(merged)),
		})
	}
	if coveredByBase || len(seedPending) > 0 {
		s.baseRed.LoadOrStore(baseRedRereadKey(pr.ForgeID, pr.Repo, tip), s.now())
	} else if tip != "" && !pending && !anyFailedBaseRed(failed, baseRed) {
		if s.syncAfterBaseRecovery(ctx, b, pr) {
			return true
		}
	}
	s.holdBaseRed(ctx, b, pr, msg)
	return true
}
