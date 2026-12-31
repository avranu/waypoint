package core

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"git.jmann.me/claude/waypoint/internal/core/modelselect"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// limitRetry is how long a round waits when nothing says when the limit
// lifts: a rate limit is over by then, and a spent plan costs one quick
// failed job per try.
const limitRetry = 30 * time.Minute

// limitTries is how many rounds in a row may be dropped on a limit whose
// reset neither the error nor the owner's quota told. Matching an error's
// words can be wrong (a test about rate limits, a quota table), and a
// dropped round never climbs the ladder, so after these the next counts
// like any failed round and the pull request still reaches a person.
const limitTries = 4

// cliLimit is a usage limit a round stopped on, kept per CLI in
// babysits.cli_limits.
type cliLimit struct {
	Until int64 `json:"until"`           // when the next round on that CLI may go (ms)
	At    int64 `json:"at"`              // when the round stopped (ms), 0 when not known
	Tries int   `json:"tries,omitempty"` // dropped in a row with no reset known (limitTries)
}

// backingOff: a fault or a usage limit of any CLI holds rounds back at now (ms).
func (b *Babysit) backingOff(now int64) bool {
	if b.faultUntil > now {
		return true
	}
	for _, l := range b.limits {
		if l.Until > now {
			return true
		}
	}
	return false
}

// agentFailure starts the error of a run its agent's CLI ended ("claude
// reported an error: …", "codex exited with an error: …", or "opencode's model
// refused: …"). The runner's own failures (a clone, a push, a protected file)
// name branches and paths, which a limit's words can turn up in; and they come
// after the agent ran.
var agentFailure = lazyre.New(`^(?:[\w-]+ (?:reported|exited with) an error: |opencode's model refused: )`)

// roundLimited: the round's agent stopped on a usage, rate, or capability-bar limit.
func roundLimited(job *RunnerJob) bool {
	if job.State != "failed" {
		return false
	}
	if e, ok := escalationOf(job.Input); ok {
		return escalationRefused(job.Error, cmp(e.CLI, claudeCLI), e.Model)
	}
	at := agentFailure.FindStringIndex(job.Error)
	if at == nil {
		return false
	}
	body := job.Error[at[1]:]
	return limitText(body) || noModelAtBarText(body)
}

// roundJobCLI is the CLI round r's job ran on: as the job says, else as the
// round does.
func (s *Service) roundJobCLI(ctx context.Context, r BabysitRound) string {
	var cli string
	if err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(cli, '') FROM runner_jobs WHERE id = ?`, r.Job).Scan(&cli); err != nil {
		s.log.WarnContext(ctx, "read a babysit round's cli", "job", r.Job, "err", err)
	}
	return cmp(cli, roundRanCLI(r))
}

// uncountLimitedRound drops the limited round with job jobID from the
// babysit and sets when the next on its CLI may go; another CLI's limit stays
// as it is. It reports false, dropping nothing, once limitTries rounds in a
// row on that CLI hit a limit nothing put a reset on: that one counts. A round
// Fable refused (input is its job's) says nothing of the model it was asked
// for, so it goes again at once on that one: escalateClaim leaves Fable out
// meanwhile. Only a limit of Fable's that came with the owner's quota read as
// full waits, as any limited round.
func (s *Service) uncountLimitedRound(ctx context.Context, b *Babysit, jobID int64, msg string, input json.RawMessage) bool {
	i := slices.IndexFunc(b.Rounds, func(r BabysitRound) bool { return r.Job == jobID })
	if i < 0 {
		if _, err := s.db.W.ExecContext(ctx, `UPDATE babysits SET job_id = NULL, updated_at = ? WHERE id = ?`, s.nowMS(), b.ID); err != nil {
			s.log.WarnContext(ctx, "record a babysit round", "babysit", b.ID, "err", err)
		}
		return true
	}
	jobCLI := s.roundJobCLI(ctx, b.Rounds[i])
	esc, escalated := escalationOf(input)
	roundModel := cmp(b.Rounds[i].Ran, b.Rounds[i].Model)
	if escalated && esc.Model != "" {
		roundModel = esc.Model
	}
	limitKey := jobCLI
	limitPool := quotaPoolForCLI(jobCLI, roundModel)
	// Non-assessor Antigravity fallback rounds track limits per pool
	// (antigravity:3p vs antigravity:gemini) so a 3P Sonnet limit falls
	// through to Gemini Neon instead of blocking all of Antigravity (WP-2514).
	if jobCLI == assessorCLI && !b.Rounds[i].Assessor && limitPool != "" {
		limitKey = limitPool
	} else if jobCLI == "opencode" && modelselect.DefaultPool(jobCLI, "", roundModel) == modelselect.PoolOpenCodeGo {
		limitKey = modelselect.PoolOpenCodeGo
	}
	until, known := s.now(), true
	if escalated && !escalatedModelMissing(msg, esc.Model) && jobCLI == claudeCLI && s.quotaFullUntil(ctx, b.ownerID, s.now()).After(s.now()) {
		// The escalated Claude model's limit came with the owner's whole Claude
		// quota spent: another model would fail the same way, so it waits like
		// any limited round. A plan without that model says nothing of the
		// quota, however full it reads, so that round goes again at once on its
		// own model.
		escalated = false
	}
	if !escalated {
		// Read reset times from the round's own quota pool (Claude for Claude
		// rounds, antigravity:gemini for assessor/Gemini rounds, antigravity:3p
		// for 3P Sonnet fallback rounds); an Antigravity or opencode/OpenLLMs
		// round's limit is never read off Claude's quota (WP-2394, WP-2514, WP-2538).
		until, known = s.limitLiftsPool(ctx, b.ownerID, msg, limitPool)
	}
	tries := b.limits[limitKey].Tries
	if !known {
		if tries >= limitTries {
			s.log.Info("babysit round hit a limit again with no reset known; counted", "babysit", b.ID, "round", b.Rounds[i].N, "job", jobID, "err", excerpt(msg, 200))
			return false
		}
		tries++
	}
	r := takeBackRound(b, i)
	if b.limits == nil {
		b.limits = map[string]cliLimit{}
	}
	// An escalated round that was refused retries immediately on its asked-for
	// model (until == now); preserve any later existing backoff on limitKey
	// (e.g. a real Antigravity assessor limit already recorded in b.limits).
	if prev := b.limits[limitKey]; !escalated || prev.Until <= until.UnixMilli() {
		b.limits[limitKey] = cliLimit{Until: until.UnixMilli(), At: s.nowMS(), Tries: tries}
	}
	// The fault wait holds rounds on every CLI (roundRunnerWait), so this one
	// only ran because it was over; that it ran ends the faults in a row.
	b.faultUntil, b.JobID = 0, 0
	rounds, _ := json.Marshal(b.Rounds)
	st, _ := json.Marshal(b.streaks)
	limits, _ := json.Marshal(b.limits)
	if _, err := s.db.W.ExecContext(ctx, `UPDATE babysits SET job_id = NULL, round = ?, round_sha = ?, rounds = ?, streaks = ?, cli_limits = ?, fault_until = 0, fault_tries = 0, updated_at = ? WHERE id = ?`,
		b.Round, b.RoundSHA, string(rounds), string(st), string(limits), s.nowMS(), b.ID); err != nil {
		s.log.WarnContext(ctx, "record a babysit round", "babysit", b.ID, "err", err)
		return true
	}
	s.log.Info("babysit round hit a usage limit; not counted", "babysit", b.ID, "round", r.N, "job", jobID, "cli", jobCLI, "until", until, "err", excerpt(msg, 200))
	if escalated {
		return true
	}
	if (jobCLI != "opencode" || limitKey == modelselect.PoolOpenCodeGo) && PlanLimitText(msg) && !strings.Contains(strings.ToLower(msg), "rate limit") {
		spentModel := roundModel
		if jobCLI == assessorCLI && spentModel == "" {
			spentModel = assessorModel
		}
		s.auditSpent.noteUntil(s.now(), until, b.ownerID, jobCLI, spentModel)
	}
	if jobCLI == claudeCLI {
		var prRepo, prBranch string
		if prErr := s.db.R.QueryRowContext(ctx, `SELECT repo, head_ref FROM pull_requests WHERE id = ?`, b.PRID).Scan(&prRepo, &prBranch); prErr != nil {
			s.log.WarnContext(ctx, "babysit limit: read pull request", "pr", b.PRID, "err", prErr)
		}
		var resetMS int64
		if known {
			resetMS = until.UnixMilli()
		}
		s.recordMidTurnQuotaExhaustion(ctx, b.ownerID, b.ownerProject, 0, 0, b.PRID, b.sessionID, prRepo, prBranch, r.SHA, QuotaTriggerBabysitRound, "", excerpt(msg, 300), resetMS)
	}
	return true
}

// claudeQuotaUnavailable reports whether uid's Claude Code quota is currently
// exhausted (>=99% on an active window that has not reset, unless quota limits
// are turned off via quotaOffUntil) or held by the live quota guard, so
// automated work should route through OpenLLMs instead (WP-2538).
func (s *Service) claudeQuotaUnavailable(ctx context.Context, uid int64) bool {
	return s.claudeQuotaUnavailableQ(ctx, s.db.R, uid)
}

func (s *Service) claudeQuotaUnavailableQ(ctx context.Context, q queryer, uid int64) bool {
	return s.claudeQuotaUnavailableAtQ(ctx, q, uid, s.now())
}

func (s *Service) claudeQuotaLimitsOffQ(ctx context.Context, q queryer, uid int64, now time.Time) bool {
	if uid == 0 {
		return false
	}
	rows, err := s.autopilotRows(ctx, q, uid)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read autopilot quota override", "user", uid, "err", err)
		}
		return false
	}
	return rows[0].quotaOffUntil > now.UnixMilli()
}

func (s *Service) claudeQuotaUnavailableAtQ(ctx context.Context, q queryer, uid int64, now time.Time) bool {
	if uid == 0 {
		return false
	}
	if h, err := s.guardHoldForQ(ctx, q, uid); err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read live quota guard hold", "user", uid, "err", err)
		}
	} else if h != nil && h.Until.After(now) {
		return true
	}
	if s.claudeQuotaLimitsOffQ(ctx, q, uid, now) {
		return false
	}
	return s.quotaFullUntilPoolQ(ctx, q, uid, QuotaPoolClaude, now).After(now)
}

// restoreStreaks puts back the streaks from before round r, the last: it
// replaced them with its own failed checks (babysitRound). A babysit whose
// round went out before prev_streaks was kept takes r's checks off instead.
func restoreStreaks(b *Babysit, r BabysitRound) {
	if b.prevStreaks != "" {
		prev := map[string]int{}
		if json.Unmarshal([]byte(b.prevStreaks), &prev) == nil {
			b.streaks = prev
			return
		}
	}
	if sameSHA(b.RoundSHA, r.SHA) {
		return
	}
	for _, c := range r.Checks {
		if b.streaks[c]--; b.streaks[c] <= 0 {
			delete(b.streaks, c)
		}
	}
}

// limitLifts is when the owner's limit lifts: as the error said, else the
// reset of a quota window their status line last read as full (a Claude Code
// round's limit only), else in limitRetry, which reports known false.
func (s *Service) limitLifts(ctx context.Context, uid int64, msg string, claude bool) (time.Time, bool) {
	pool := ""
	if claude {
		pool = QuotaPoolClaude
	}
	return s.limitLiftsPool(ctx, uid, msg, pool)
}

func (s *Service) limitLiftsPool(ctx context.Context, uid int64, msg, pool string) (time.Time, bool) {
	now := s.now()
	if t, ok := limitResetIn(msg, now); ok && t.Sub(now) <= 8*24*time.Hour {
		return t, true
	}
	if pool != "" {
		if until := s.quotaFullUntilPool(ctx, uid, pool, now); !until.IsZero() {
			return until, true
		}
	}
	return now.Add(limitRetry), false
}

// quotaPoolForCLI maps a runner CLI and model name to its quota_samples pool,
// or "" for CLIs without tracked quota pools.
func quotaPoolForCLI(cli, model string) string {
	switch cli {
	case claudeCLI:
		return QuotaPoolClaude
	case "cursor":
		return QuotaPoolCursor
	case assessorCLI:
		low := strings.ToLower(model)
		if strings.HasPrefix(low, "claude-") || strings.HasPrefix(low, "gpt-") {
			return QuotaPoolAntigravity3P
		}
		return QuotaPoolAntigravityGemini
	}
	return ""
}

// quotaFullUntil is the latest reset of a Claude Code quota window the owner's
// status line last read as full, or the zero time when none is.
func (s *Service) quotaFullUntil(ctx context.Context, uid int64, now time.Time) time.Time {
	return s.quotaFullUntilPool(ctx, uid, QuotaPoolClaude, now)
}

// quotaFullUntilPool is the latest reset of a quota window in pool that last
// read as full (>=99%), or the zero time when none is.
func (s *Service) quotaFullUntilPool(ctx context.Context, uid int64, pool string, now time.Time) time.Time {
	return s.quotaFullUntilPoolQ(ctx, s.db.R, uid, pool, now)
}

func (s *Service) quotaFullUntilPoolQ(ctx context.Context, q queryer, uid int64, pool string, now time.Time) time.Time {
	return s.quotaThresholdUntilPoolQ(ctx, q, uid, pool, 99, now)
}

func (s *Service) quotaFullyExhausted(ctx context.Context, uid int64, pool string, now time.Time) bool {
	return s.quotaThresholdUntilPoolQ(ctx, s.db.R, uid, pool, 100, now).After(now)
}

func (s *Service) quotaThresholdUntilPoolQ(ctx context.Context, q queryer, uid int64, pool string, minPct float64, now time.Time) time.Time {
	if uid == 0 || pool == "" {
		return time.Time{}
	}
	var until time.Time
	for _, sp := range quotaSpans {
		l, err := currentQuotaForPoolQ(ctx, q, uid, pool, sp.span, now)
		if err != nil {
			s.log.WarnContext(ctx, "read the quota", "user", uid, "pool", pool, "err", err)
		}
		if l == nil || l.Last().Pct < minPct {
			continue
		}
		if t := msTime(l.Reset); t.After(now) && t.After(until) {
			until = t
		}
	}
	return until
}

// formatQuotaWait formats a reset time relative to now as "15:04 UTC" (or
// "Jan 2 15:04 UTC" when more than 20h away).
func formatQuotaWait(at, now time.Time) string {
	if at.Sub(now) > 20*time.Hour {
		return at.Format("Jan 2 15:04 UTC")
	}
	return at.Format("15:04 UTC")
}

// limitWait is what the next round on cli waits for while the owner's limit
// for that CLI holds, or "" once it has lifted. A limit on Claude Code does
// not hold an Antigravity assessor round and vice versa (WP-2394).
func (s *Service) limitWait(ctx context.Context, b *Babysit, cli string) string {
	return s.limitWaitAt(ctx, b, cli, s.now())
}

// quotaPoolForLimitKey maps a babysits.cli_limits key to its metered quota
// pool, or "" for CLIs/pools without a tracked quota meter (e.g. opencode-go).
func quotaPoolForLimitKey(key string) string {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case claudeCLI:
		return QuotaPoolClaude
	case assessorCLI, QuotaPoolAntigravityGemini:
		return QuotaPoolAntigravityGemini
	case QuotaPoolAntigravity3P:
		return QuotaPoolAntigravity3P
	case "cursor":
		return QuotaPoolCursor
	}
	return ""
}

func (s *Service) limitWaitAt(ctx context.Context, b *Babysit, cli string, now time.Time) string {
	l := b.limits[cli]
	if l.Until <= now.UnixMilli() {
		return ""
	}
	if pool := quotaPoolForLimitKey(cli); pool != "" && s.limitWasResetForPool(ctx, s.db.R, b.ownerID, pool, l, now) {
		return ""
	}
	when := formatQuotaWait(msTime(l.Until), now)
	return fmt.Sprintf("%s's %s usage limit stopped a round, which doesn't count; the next goes after %s", cmp(b.Owner.DisplayName, "its owner"), cliLabel(cli), when)
}

// limitWaitFor returns the active limit wait for a round targeting cli/model,
// isolating Antigravity 3P Sonnet (antigravity:3p) from assessor/Gemini limits
// (antigravity / antigravity:gemini) while keeping Gemini rounds aware of both
// assessor and non-assessor Gemini pool limits (WP-2514).
func (s *Service) limitWaitFor(ctx context.Context, b *Babysit, cli, model string) string {
	wait, _ := s.limitWaitUntilFor(ctx, b, cli, model)
	return wait
}

// limitWaitUntilFor returns the active limit wait and matching reset timestamp
// (ms) for cli/model so callers comparing pool-specific limits against fallback
// limits compare the actual active pool key rather than b.limits[cli] (c10692).
func (s *Service) limitWaitUntilFor(ctx context.Context, b *Babysit, cli, model string) (string, int64) {
	if cli == assessorCLI {
		if model != "" && quotaPoolForCLI(assessorCLI, model) == QuotaPoolAntigravity3P {
			if w := s.limitWait(ctx, b, QuotaPoolAntigravity3P); w != "" {
				return w, b.limits[QuotaPoolAntigravity3P].Until
			}
			return "", 0
		}
		w1 := s.limitWait(ctx, b, assessorCLI)
		w2 := s.limitWait(ctx, b, QuotaPoolAntigravityGemini)
		switch {
		case w1 == "":
			if w2 == "" {
				return "", 0
			}
			return w2, b.limits[QuotaPoolAntigravityGemini].Until
		case w2 == "":
			return w1, b.limits[assessorCLI].Until
		case b.limits[QuotaPoolAntigravityGemini].Until > b.limits[assessorCLI].Until:
			return w2, b.limits[QuotaPoolAntigravityGemini].Until
		default:
			return w1, b.limits[assessorCLI].Until
		}
	}
	if cli == "opencode" && modelselect.DefaultPool(cli, "", model) == modelselect.PoolOpenCodeGo {
		if w := s.limitWait(ctx, b, modelselect.PoolOpenCodeGo); w != "" {
			return w, b.limits[modelselect.PoolOpenCodeGo].Until
		}
		return "", 0
	}
	if w := s.limitWait(ctx, b, cli); w != "" {
		return w, b.limits[cli].Until
	}
	return "", 0
}

// limitWasResetForPool reports whether uid's quota in pool was reset mid-window
// after limit l was recorded (l.At) and now has room again (WP-2998).
//
// When l.Until matches an active window's Reset (within 1h), that window itself
// must have a confirmed mid-window reset after l.At and currently be below 99%.
// When l.Until does not match any active window's Reset (e.g. a fallback
// cooldown like limitRetry or auditCLISpentCooldown where no reset time was
// parsed from the error text), a confirmed mid-window reset after l.At in any
// active window of pool clears the limit provided no active window in pool is
// still >= 99%.
func (s *Service) limitWasResetForPool(ctx context.Context, q queryer, uid int64, pool string, l cliLimit, now time.Time) bool {
	// A round stopped before its time was kept (migration 0190) waits out.
	if uid == 0 || pool == "" || l.At == 0 {
		return false
	}
	nowMS := now.UnixMilli()
	hourMS := time.Hour.Milliseconds()
	var matchedWindow, anyResetAfter, anyStillFull bool
	for _, sp := range quotaSpans {
		line, err := currentQuotaForPoolQ(ctx, q, uid, pool, sp.span, now)
		if err != nil {
			s.log.WarnContext(ctx, "read the quota", "user", uid, "pool", pool, "span", sp.span, "err", err)
			anyStillFull = true
			continue
		}
		if line == nil || line.Reset <= nowMS {
			continue
		}
		full := line.Last().Pct >= 99
		if full {
			anyStillFull = true
		}
		resetAfter := false
		for i := 1; i < len(line.Knots)-1; i++ {
			if line.Knots[i].Zeroed && line.Knots[i].From > l.At {
				resetAfter = true
				break
			}
		}
		if max(line.Reset-l.Until, l.Until-line.Reset) <= hourMS {
			matchedWindow = true
			if !full && resetAfter {
				return true
			}
		}
		if resetAfter {
			anyResetAfter = true
		}
	}
	return !matchedWindow && anyResetAfter && !anyStillFull
}

// takeBackRound removes round i from b as if it was never handed out: the
// round count and sha go back to the round before it, and the streaks to
// what they were. The caller records it.
func takeBackRound(b *Babysit, i int) BabysitRound {
	r := b.Rounds[i]
	b.Rounds = slices.Delete(b.Rounds, i, i+1)
	b.Round, b.RoundSHA = 0, ""
	if prev := lastRound(b); prev != nil {
		if r.ChurnDiagnose && prev.Reply == churnDiagnoseWakeReply {
			prev.Reply = ""
		}
		b.Round, b.RoundSHA = prev.N, prev.SHA
	}
	restoreStreaks(b, r)
	return r
}

// withdrawQueuedRound takes back the round of job jobID, the babysit's
// current job, when no runner has the job yet and the head it was for has
// moved on: a push makes it stale, and what the new head needs is decided
// afresh once its checks settle (WP-1618, WP-ADR149). The job is cancelled
// and the babysit recorded without the round in one write, so the job's end
// isn't recorded as the round's outcome and the stored babysit is never
// left with half of it. The wait's clock starts again: the round that
// replaces this one hasn't waited since this one was queued. A job a runner
// has taken is never touched. It reports whether the round was withdrawn; b
// is changed only when it was.
func (s *Service) withdrawQueuedRound(ctx context.Context, b *Babysit, pr *PullRequest, jobID int64) bool {
	return s.withdrawQueuedRoundWhy(ctx, b, pr, jobID, "Withdrawn: the pull request was pushed to before a runner took the round.", babysitRoundsWithdrawn)
}

func (s *Service) withdrawQueuedRoundWhy(ctx context.Context, b *Babysit, pr *PullRequest, jobID int64, why string, counter prometheus.Counter) bool {
	return s.withdrawRound(ctx, b, pr, jobID, why, counter, false)
}

// withdrawRound is withdrawQueuedRoundWhy that, with running, also takes back
// a round a runner already has: its job is cancelled (the runner stops the
// agent at its next poll), for a round whose work was settled by someone else
// while it ran (WP-2620).
func (s *Service) withdrawRound(ctx context.Context, b *Babysit, pr *PullRequest, jobID int64, why string, counter prometheus.Counter, running bool) bool {
	return s.withdrawRoundWith(ctx, b, pr, jobID, why, counter, running, true)
}

// withdrawRoundWith is withdrawRound with explicit control over whether a
// running job that already posted review verdicts is kept (checkActed=true for
// settled-round retirement; checkActed=false for explicit human disarm/hold
// cancellation). It verifies runner_jobs.state inside the write transaction and
// updates babysits WHERE job_id = ? BEFORE calling finishRunnerJob so a stale
// b.JobID never cancels an unrelated job and a concurrently completed job is
// always preserved (WP-2953, audits 7163.2, 7163.3, c12582).
func (s *Service) withdrawRoundWith(ctx context.Context, b *Babysit, pr *PullRequest, jobID int64, why string, counter prometheus.Counter, running, checkActed bool) bool {
	var state string
	live := func(st string) bool { return st == "queued" || running && st == "running" }
	if err := s.db.R.QueryRowContext(ctx, `SELECT state FROM runner_jobs WHERE id = ?`, jobID).Scan(&state); err != nil || !live(state) {
		return false
	}
	nb := &Babysit{Rounds: slices.Clone(b.Rounds), Round: b.Round, RoundSHA: b.RoundSHA, streaks: maps.Clone(b.streaks), prevStreaks: b.prevStreaks}
	if i := slices.IndexFunc(nb.Rounds, func(r BabysitRound) bool { return r.Job == jobID }); i >= 0 {
		takeBackRound(nb, i)
	}
	rounds, _ := json.Marshal(nb.Rounds)
	st, _ := json.Marshal(nb.streaks)
	now := s.now()
	cancelled := false
	wctx := context.WithoutCancel(ctx)
	err := s.write(wctx, SystemActor(), func(t *tx) error {
		cancelled = false
		if err := t.QueryRowContext(wctx, `SELECT state FROM runner_jobs WHERE id = ?`, jobID).Scan(&state); err != nil || !live(state) {
			return err
		}
		if running && checkActed && state == "running" {
			// Re-check inside the write transaction so a concurrent accept/partial/
			// fix from the running round cannot race with cancellation.
			acted, err := roundJobActed(wctx, t, pr.ID, jobID)
			if err != nil {
				return err
			}
			if acted {
				return nil
			}
		}
		res, err := t.ExecContext(wctx, `UPDATE babysits SET job_id = NULL, round = ?, round_sha = ?, rounds = ?, streaks = ?, wait_at = ?, updated_at = ? WHERE id = ? AND job_id = ?`,
			nb.Round, nb.RoundSHA, string(rounds), string(st), now.UnixMilli(), now.UnixMilli(), b.ID, jobID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		cancelled = true
		projectID, err := s.attachedProject(wctx, t, pr.ForgeID, pr.Repo)
		if err != nil {
			return err
		}
		t.emit(&Event{Kind: EvBabysit, ProjectID: projectID, Old: b.State, New: b.State, Data: prEventData(pr, map[string]any{"babysit": b.ID, "withdrawn": jobID})})
		return t.finishRunnerJob(wctx, jobID, "cancelled", nil, nil, why)
	})
	if err != nil {
		s.log.WarnContext(ctx, "withdraw a queued babysit round", "pr", pr.ID, "job", jobID, "err", err)
		return false
	}
	if !cancelled {
		return false
	}
	oldHead := b.RoundSHA
	b.Rounds, b.Round, b.RoundSHA, b.streaks, b.JobID, b.WaitSince = nb.Rounds, nb.Round, nb.RoundSHA, nb.streaks, 0, now
	if counter != nil {
		counter.Inc()
	}
	s.log.Info("babysit round withdrawn", "state", state, "pr", pr.ID, "job", jobID, "old_head", short(oldHead), "new_head", short(pr.HeadSHA), "why", why)
	s.kickRunners()
	return true
}
