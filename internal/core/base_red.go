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

// baseFailingForLedger returns the failing base jobs for classifying a live
// round's ledger: tip's own failing jobs when present or once tip's CI has
// settled, falling back to branch_activity.before_sha while a newly pushed
// base tip's CI is still pending so mixed-work rounds don't misclassify
// base-red checks as RoundCIConflict during the pending window (audit 6145.2).
func (s *Service) baseFailingForLedger(ctx context.Context, pr *PullRequest) (map[string]bool, error) {
	tip, before, err := s.baseBranchTip(ctx, pr)
	if err != nil || tip == "" {
		return nil, err
	}
	failing, err := s.baseFailingAt(ctx, pr, tip)
	if err != nil || len(failing) > 0 || before == "" {
		return failing, err
	}
	settled, serr := s.baseTipCISettled(ctx, pr, tip)
	if serr != nil || settled {
		return failing, serr
	}
	return s.baseFailingAt(ctx, pr, before)
}

// baseFailingAt is baseFailing for a tip the caller already chose.
func (s *Service) baseFailingAt(ctx context.Context, pr *PullRequest, tip string) (map[string]bool, error) {
	checks, err := s.shaChecks(ctx, pr.ForgeID, pr.Repo, tip)
	if err != nil {
		return nil, err
	}
	failing := map[string]bool{}
	for _, c := range dropSuperseded(checks) {
		if c.State == CheckFailed && !ownCheck(c.Name) && checkJobName(c.Name) != advisoriesJob {
			failing[checkJob(c.Name)] = true
		}
	}
	return failing, nil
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

// fixesBase: pr's head passes (ran, not skipped) a job of failing and fails
// none of them, and holds the base's tip, so it passed on top of what fails.
func (s *Service) fixesBase(ctx context.Context, pr *PullRequest, tip string, failing map[string]bool) (bool, error) {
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
	if !passed {
		return false, nil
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

const (
	baseRedWaitPrefix = "waiting for failing base check"
	baseRedHoldPrefix = "base_red_hold:"
)

func baseRedWaitText(baseRef string, failed []string) string {
	return fmt.Sprintf("%s%s on %s to pass: %s", baseRedWaitPrefix, plural(len(failed)), cmp(baseRef, "its base"), joinAnd(failed))
}

func baseRedPendingWaitText(baseRef, tip string, failed []string) string {
	base := cmp(baseRef, "its base")
	return fmt.Sprintf("%s (new %s tip %s CI is still pending)", baseRedWaitText(baseRef, failed), base, short(tip))
}

// baseRedHold records the structured set of failing base jobs that placed a
// babysit into a base-red hold, so a pending new base tip keeps holding
// without ever reparsing check names out of human prose in b.Wait (audits
// 6107.5, 6122.4, 6145.2).
type baseRedHold struct {
	HeadSHA string   `json:"head_sha"`
	BaseRef string   `json:"base_ref"`
	Jobs    []string `json:"jobs"`
}

func baseRedHoldKey(babysitID int64) string {
	return baseRedHoldPrefix + strconv.FormatInt(babysitID, 10)
}

func (s *Service) baseRedHoldState(ctx context.Context, b *Babysit) baseRedHold {
	var st baseRedHold
	if v, err := s.serverSetting(ctx, s.db.R, baseRedHoldKey(b.ID)); err == nil && v != "" {
		_ = json.Unmarshal([]byte(v), &st)
	}
	return st
}

func (s *Service) saveBaseRedHold(ctx context.Context, b *Babysit, st baseRedHold) {
	st.Jobs = slices.Clone(st.Jobs)
	slices.Sort(st.Jobs)
	st.Jobs = slices.Compact(st.Jobs)
	cur := s.baseRedHoldState(ctx, b)
	if sameSHA(cur.HeadSHA, st.HeadSHA) && cur.BaseRef == st.BaseRef && slices.Equal(cur.Jobs, st.Jobs) {
		return
	}
	v, err := json.Marshal(st)
	if err != nil {
		s.log.WarnContext(ctx, "marshal base-red hold state", "babysit", b.ID, "err", err)
		return
	}
	s.putSetting(ctx, baseRedHoldKey(b.ID), string(v))
}

// baseRedHoldOver forgets a babysit's structured base-red hold record once its
// checks pass, the hold releases, or the babysit ends.
func (s *Service) baseRedHoldOver(ctx context.Context, b *Babysit) {
	if st := s.baseRedHoldState(ctx, b); st.HeadSHA != "" || len(st.Jobs) > 0 {
		s.dropSetting(ctx, baseRedHoldKey(b.ID))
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

func jobMap(jobs []string) map[string]bool {
	m := make(map[string]bool, len(jobs))
	for _, j := range jobs {
		m[j] = true
	}
	return m
}

func (s *Service) baseRedHoldCovers(ctx context.Context, b *Babysit, pr *PullRequest, failed []string) (baseRedHold, bool) {
	if len(failed) == 0 {
		return baseRedHold{}, false
	}
	st := s.baseRedHoldState(ctx, b)
	if !sameSHA(st.HeadSHA, pr.HeadSHA) || st.BaseRef != pr.BaseRef {
		return baseRedHold{}, false
	}
	return st, allFailedBaseRed(failed, jobMap(st.Jobs))
}

// baseTipCISettled reports whether tip has a settled CI state stored in
// ci_heads (passed, failed, or none). Missing or pending rows return false so
// a base-red hold is not dropped when the base moves before the new tip's CI
// completes (audits 6107.5, 6145.2).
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

// baseBeforeRecovered reports whether branch_activity.before_sha already
// settled without failing all of failed, meaning the base had recovered before
// the current pending push arrived.
func (s *Service) baseBeforeRecovered(ctx context.Context, pr *PullRequest, before string, failed []string) (bool, error) {
	if before == "" {
		return false, nil
	}
	settled, err := s.baseTipCISettled(ctx, pr, before)
	if err != nil || !settled {
		return false, err
	}
	prevRed, err := s.baseFailingAt(ctx, pr, before)
	if err != nil {
		return false, err
	}
	return !allFailedBaseRed(failed, prevRed), nil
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

// waitForBaseRed holds a pull request in BabysitWatching (leaving the merge
// line and returning a WipAuto front PR to draft if needed) while live
// allFailedBaseRed holds on pr.BaseRef's current tip (or while a newly pushed
// base tip's CI has not settled yet and the structured base-red hold or
// previous base tip covers every failing check) and the PR is not itself
// fixing the base, avoiding futile runner rounds and needs_person parking
// (WP-2832, audits 6107.5, 6122.4, 6145.2). While already holding, it
// periodically re-reads the base tip so a missed webhook turning the base
// green releases the hold (audit 6107.6).
func (s *Service) waitForBaseRed(ctx context.Context, b *Babysit, pr *PullRequest, failed []string, churn *PRChurnStatus) bool {
	if pr.Outside || len(failed) == 0 || (b.State == BabysitNeedsPerson && isInvalidJobWait(b.Wait)) {
		return false
	}
	tip, before, err := s.baseBranchTip(ctx, pr)
	if err != nil {
		s.log.WarnContext(ctx, "read base branch tip before dispatching a round", "pr", pr.ID, "err", err)
		return false
	}
	if tip == "" {
		return false
	}
	baseRed, err := s.baseFailingAt(ctx, pr, tip)
	if err != nil {
		s.log.WarnContext(ctx, "read what fails on the base before dispatching a round", "pr", pr.ID, "err", err)
		return false
	}
	waitingBaseRed := b.State == BabysitWatching && strings.HasPrefix(b.Wait, baseRedWaitPrefix)
	if waitingBaseRed && s.refreshBaseTipIfStale(ctx, pr, tip, parkReread) {
		baseRed, err = s.baseFailingAt(ctx, pr, tip)
		if err != nil {
			s.log.WarnContext(ctx, "re-read what fails on the base after refresh", "pr", pr.ID, "err", err)
			return false
		}
	}
	if !allFailedBaseRed(failed, baseRed) {
		settled, serr := s.baseTipCISettled(ctx, pr, tip)
		if serr != nil {
			s.log.WarnContext(ctx, "read base tip CI state before dropping base-red hold", "pr", pr.ID, "tip", short(tip), "err", serr)
			return false
		}
		if !settled && !s.prChurnTripped(ctx, pr, churn) {
			var pendingJobs []string
			if waitingBaseRed {
				if st, ok := s.baseRedHoldCovers(ctx, b, pr, failed); ok {
					recovered, rerr := s.baseBeforeRecovered(ctx, pr, before, failed)
					if rerr != nil {
						s.log.WarnContext(ctx, "read previous base tip CI state before keeping base-red hold", "pr", pr.ID, "before", short(before), "err", rerr)
					} else if !recovered {
						pendingJobs = st.Jobs
					}
				}
			}
			if len(pendingJobs) == 0 && before != "" {
				prevRed, perr := s.baseFailingAt(ctx, pr, before)
				if perr == nil && allFailedBaseRed(failed, prevRed) {
					fixes, ferr := s.fixesBase(ctx, pr, before, prevRed)
					if ferr == nil && !fixes {
						pendingJobs = slices.Sorted(maps.Keys(prevRed))
					}
				}
			}
			if len(pendingJobs) > 0 {
				s.saveBaseRedHold(ctx, b, baseRedHold{HeadSHA: pr.HeadSHA, BaseRef: pr.BaseRef, Jobs: pendingJobs})
				s.baseRed.LoadOrStore(baseRedRereadKey(pr.ForgeID, pr.Repo, tip), s.now())
				s.holdBaseRed(ctx, b, pr, baseRedPendingWaitText(pr.BaseRef, tip, failed))
				return true
			}
		}
		if waitingBaseRed {
			s.baseRedHoldOver(ctx, b)
		}
		return false
	}
	if s.prChurnTripped(ctx, pr, churn) {
		if waitingBaseRed {
			s.baseRedHoldOver(ctx, b)
		}
		return false
	}
	fixes, err := s.fixesBase(ctx, pr, tip, baseRed)
	if err != nil {
		s.log.WarnContext(ctx, "check whether a pull request fixes the base before holding for base-red checks", "pr", pr.ID, "err", err)
		return false
	}
	if fixes {
		if waitingBaseRed {
			s.baseRedHoldOver(ctx, b)
		}
		return false
	}
	s.saveBaseRedHold(ctx, b, baseRedHold{HeadSHA: pr.HeadSHA, BaseRef: pr.BaseRef, Jobs: slices.Sorted(maps.Keys(baseRed))})
	s.baseRed.LoadOrStore(baseRedRereadKey(pr.ForgeID, pr.Repo, tip), s.now())
	s.holdBaseRed(ctx, b, pr, baseRedWaitText(pr.BaseRef, failed))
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
// every currently failing check either still fails on pr.BaseRef (with no base
// fix) or was recorded as RoundBase on the parked round, and no live conflict,
// comment work, audit work, or churn hold remains (audits 6107.2, 6122.1,
// 6122.2, 6145.1, 6145.2, WP-2832). An explicit assessor question or request
// wait is preserved unless the parked round itself was solely RoundBase (or,
// for a request wait without an explicit question, every failing check was
// RoundBase and the wait came from sharedWaits rather than a named request).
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
	tip, before, err := s.baseBranchTip(ctx, pr)
	if err != nil {
		return false
	}
	var baseRed map[string]bool
	if tip != "" {
		baseRed, err = s.baseFailingAt(ctx, pr, tip)
		if err != nil {
			return false
		}
	}
	liveBaseRed := tip != "" && allFailedBaseRed(failed, baseRed)
	var msg string
	var holdJobs []string
	if liveBaseRed {
		fixes, err := s.fixesBase(ctx, pr, tip, baseRed)
		if err != nil || fixes {
			return false
		}
		msg = baseRedWaitText(pr.BaseRef, failed)
		holdJobs = slices.Sorted(maps.Keys(baseRed))
	} else {
		if !baseParked {
			return false
		}
		pendingBase := false
		if tip != "" {
			settled, serr := s.baseTipCISettled(ctx, pr, tip)
			if serr != nil {
				return false
			}
			if !settled {
				recovered, rerr := s.baseBeforeRecovered(ctx, pr, before, failed)
				if rerr != nil {
					return false
				}
				pendingBase = !recovered
			}
		}
		if pendingBase {
			msg = baseRedPendingWaitText(pr.BaseRef, tip, failed)
			holdJobs = failedJobList(failed)
		} else {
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
	if len(holdJobs) > 0 {
		s.saveBaseRedHold(ctx, b, baseRedHold{HeadSHA: pr.HeadSHA, BaseRef: pr.BaseRef, Jobs: holdJobs})
		s.baseRed.LoadOrStore(baseRedRereadKey(pr.ForgeID, pr.Repo, tip), s.now())
	} else {
		s.baseRedHoldOver(ctx, b)
	}
	s.holdBaseRed(ctx, b, pr, msg)
	return true
}
