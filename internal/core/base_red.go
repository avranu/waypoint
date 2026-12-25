package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// baseFailing reads the jobs that fail on pr's base's tip, as its CI last
// reported them; none while it runs or when the tip isn't known. A read that
// failed is an error, not "none fail": the line would take a failure of the
// base for the pull request's own and eject it.
func (s *Service) baseFailing(ctx context.Context, pr *PullRequest) (string, map[string]bool, error) {
	var tip string
	err := s.db.R.QueryRowContext(ctx, `SELECT head_sha FROM branch_activity WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND branch = ?`,
		pr.ForgeID, pr.Repo, pr.BaseRef).Scan(&tip)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && tip == "") {
		return "", nil, nil
	}
	if err != nil {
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

const baseRedWaitPrefix = "waiting for failing base check"

func baseRedWaitText(baseRef string, failed []string) string {
	return fmt.Sprintf("%s%s on %s to pass: %s", baseRedWaitPrefix, plural(len(failed)), cmp(baseRef, "its base"), joinAnd(failed))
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
// allFailedBaseRed holds on pr.BaseRef's current tip and the PR is not itself
// fixing the base, avoiding futile runner rounds and needs_person parking
// (WP-2832). While already holding, it periodically re-reads the base tip so a
// missed webhook turning the base green releases the hold (audit 6107.6).
func (s *Service) waitForBaseRed(ctx context.Context, b *Babysit, pr *PullRequest, failed []string, churn *PRChurnStatus) bool {
	if pr.Outside || len(failed) == 0 || (b.State == BabysitNeedsPerson && isInvalidJobWait(b.Wait)) {
		return false
	}
	tip, baseRed, err := s.baseFailing(ctx, pr)
	if err != nil {
		s.log.WarnContext(ctx, "read what fails on the base before dispatching a round", "pr", pr.ID, "err", err)
		return false
	}
	if tip == "" {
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
		return false
	}
	if s.prChurnTripped(ctx, pr, churn) {
		return false
	}
	fixes, err := s.fixesBase(ctx, pr, tip, baseRed)
	if err != nil {
		s.log.WarnContext(ctx, "check whether a pull request fixes the base before holding for base-red checks", "pr", pr.ID, "err", err)
		return false
	}
	if fixes {
		return false
	}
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

// unparkBaseRed releases a PR already parked solely over failed checks (never
// withdrawing an explicit assessor question or request wait) when every
// currently failing check either still fails on pr.BaseRef (with no base fix)
// or was recorded as RoundBase on the parked round, and no live conflict,
// comment work, audit work, or churn hold remains (audits 6107.2, 6122.1,
// 6122.2, WP-2832).
func (s *Service) unparkBaseRed(ctx context.Context, b *Babysit, pr *PullRequest) bool {
	r := lastRound(b)
	if r == nil || pr.Outside || r.Parked == "" || r.Reply != "" ||
		asksPerson(r) || len(r.WaitsOn) > 0 ||
		len(r.ParkedOn) > 0 || len(r.ParkNamed) > 0 || r.ParkedChurn || r.ParkedAuditVerify ||
		len(r.ParkedChecks) == 0 {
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
	tip, baseRed, err := s.baseFailing(ctx, pr)
	if err != nil {
		return false
	}
	liveBaseRed := tip != "" && allFailedBaseRed(failed, baseRed)
	var msg string
	if liveBaseRed {
		fixes, err := s.fixesBase(ctx, pr, tip, baseRed)
		if err != nil || fixes {
			return false
		}
		msg = baseRedWaitText(pr.BaseRef, failed)
	} else {
		if !parkedChecksBase(r, failed) {
			return false
		}
		msg = fmt.Sprintf("rechecking previously base-red check%s on %s: %s", plural(len(failed)), short(pr.HeadSHA), joinAnd(failed))
	}
	r.Reply = capText(fmt.Sprintf("Released from park: %s.", msg), 4000)
	raw, _ := json.Marshal(b.Rounds)
	if err := s.setBabysit(ctx, b, map[string]any{"rounds": string(raw)}); err != nil {
		r.Reply = ""
		return false
	}
	s.withdrawParkRequest(ctx, b, r)
	if liveBaseRed {
		s.baseRed.LoadOrStore(baseRedRereadKey(pr.ForgeID, pr.Repo, tip), s.now())
	}
	s.holdBaseRed(ctx, b, pr, msg)
	return true
}
