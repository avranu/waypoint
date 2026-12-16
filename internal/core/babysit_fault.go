package core

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// A round whose job ended before its agent started did no work and says
// nothing about the pull request: a clone that couldn't sign in, a runner
// lost, a checkout that timed out. Counting it spent the cap and, on the same
// head, sent the retry to a stronger model for items nobody had looked at
// (WP-1914, 20 of 237 rounds in #520 to #618). It is taken back as a usage
// limit's drop is (babysit_limit.go) and tried again on the same rung.

const (
	faultWaitFirst = 2 * time.Minute
	faultWaitMax   = 30 * time.Minute
	// faultsToTell is how many faults in a row on one babysit reach the admins.
	faultsToTell = 3
	// faultsUncounted is how many faults in a row go uncounted: with the waits
	// above, about three and a half hours of an outage. A fault that persists
	// past it (a base branch that is gone) counts, so the round cap ends it.
	faultsUncounted = 10
)

// faultTexts are what the runner said before it set a fault in its result
// (runners that haven't upgraded), and what Waypoint says for a job it ended.
var faultTexts = []string{"can't get the repository:", "isn't signed in on this machine", "isn't installed on this machine", "while preparing the checkout.", jobUntakenError}

// roundFaultLost is the fault of a job the runner lost or that was stopped: its
// agent may have run, and a round that itself kills the runner would go
// again for ever, so only the first faultsToTell in a row go uncounted.
const roundFaultLost = "lost"

// roundFault is the fault that ended the round's job before its agent
// started, or "". An agent's own error and a work timeout aren't faults.
func roundFault(job *RunnerJob) string {
	if job.State == "done" {
		return ""
	}
	var res struct {
		Fault string `json:"fault"`
	}
	if len(job.Result) > 0 && json.Unmarshal(job.Result, &res) == nil && res.Fault != "" {
		return res.Fault
	}
	if job.State == "failed" && agentFailure.MatchString(job.Error) {
		return ""
	}
	if slices.ContainsFunc(faultTexts, func(t string) bool { return strings.Contains(job.Error, t) }) {
		return "runner"
	}
	if strings.Contains(job.Error, "The runner lost this job") || strings.Contains(job.Error, runnerStoppedError) {
		return roundFaultLost
	}
	return ""
}

// uncountHeldRound drops the round of job jobID, which expired while Claude
// quota held it back, from the babysit. Nothing failed, so it is no fault and
// sets no wait: the next round rests for quota (dispatchRound) if it still
// holds. It reports false when the babysit has no such round.
func (s *Service) uncountHeldRound(ctx context.Context, b *Babysit, jobID int64) bool {
	i := slices.IndexFunc(b.Rounds, func(r BabysitRound) bool { return r.Job == jobID })
	if i < 0 {
		return false
	}
	r := takeBackRound(b, i)
	b.JobID = 0
	rounds, _ := json.Marshal(b.Rounds)
	st, _ := json.Marshal(b.streaks)
	if _, err := s.db.W.ExecContext(ctx, `UPDATE babysits SET job_id = NULL, round = ?, round_sha = ?, rounds = ?, streaks = ?, updated_at = ? WHERE id = ?`,
		b.Round, b.RoundSHA, string(rounds), string(st), s.nowMS(), b.ID); err != nil {
		s.log.WarnContext(ctx, "record a babysit round", "babysit", b.ID, "err", err)
		return true
	}
	s.log.InfoContext(ctx, "babysit round expired under a Claude quota hold; not counted", "babysit", b.ID, "round", r.N, "job", jobID)
	return true
}

// roundFaultBackoff is the wait after the nth fault in a row.
func roundFaultBackoff(n int) time.Duration {
	d := faultWaitFirst
	for ; n > 1 && d < faultWaitMax; n-- {
		d *= 2
	}
	return min(d, faultWaitMax)
}

// uncountFaultedRound drops the round of job jobID, which ended in a fault,
// from the babysit and sets when the next may go, leaving the usage limits it
// may have run beside (another CLI's) as they are. After faultsToTell in a row
// it tells the admins, once. It reports false, leaving the round to be
// counted, past faultsUncounted in a row (faultsToTell for a lost job).
func (s *Service) uncountFaultedRound(ctx context.Context, b *Babysit, jobID int64, msg, kind string) bool {
	i := slices.IndexFunc(b.Rounds, func(r BabysitRound) bool { return r.Job == jobID })
	if i < 0 {
		return false
	}
	var tries int
	if err := s.db.R.QueryRowContext(ctx, `SELECT fault_tries FROM babysits WHERE id = ?`, b.ID).Scan(&tries); err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read babysit fault count", "babysit", b.ID, "err", err)
		}
		return false
	}
	limit := faultsUncounted
	if kind == roundFaultLost {
		limit = faultsToTell
	}
	if tries >= limit {
		return false
	}
	tries++
	r := takeBackRound(b, i)
	until := s.now().Add(roundFaultBackoff(tries))
	b.faultUntil, b.JobID = until.UnixMilli(), 0
	rounds, _ := json.Marshal(b.Rounds)
	st, _ := json.Marshal(b.streaks)
	if _, err := s.db.W.ExecContext(ctx, `UPDATE babysits SET job_id = NULL, round = ?, round_sha = ?, rounds = ?, streaks = ?, fault_until = ?, fault_tries = ?, fault_text = ?, updated_at = ? WHERE id = ?`,
		b.Round, b.RoundSHA, string(rounds), string(st), b.faultUntil, tries, excerpt(msg, 300), s.nowMS(), b.ID); err != nil {
		s.log.WarnContext(ctx, "record a babysit round", "babysit", b.ID, "err", err)
		return true
	}
	s.log.Info("babysit round ended before its agent started; not counted", "babysit", b.ID, "round", r.N, "job", jobID, "faults", tries, "until", until, "err", excerpt(msg, 200))
	if tries == faultsToTell {
		s.tellFaultedRounds(ctx, b, tries, msg)
	}
	return true
}

// tellFaultedRounds tells the admins a babysit's rounds keep failing before
// their agent starts: the owner's runner or its checkout is what to fix.
func (s *Service) tellFaultedRounds(ctx context.Context, b *Babysit, tries int, msg string) {
	var repo string
	var number int
	_ = s.db.R.QueryRowContext(ctx, `SELECT repo, number FROM pull_requests WHERE id = ?`, b.PRID).Scan(&repo, &number)
	title := fmt.Sprintf("%s#%d: %d babysit rounds in a row failed before their agent started", repo, number, tries)
	body := fmt.Sprintf("%s. Up to %d in a row aren't counted (%d for a job the runner lost), each at most %s after the last; further ones count towards the round cap. Look at the runner (wp server status, wp server log --level warn).", excerpt(msg, 300), faultsUncounted, faultsToTell, ShortDuration(faultWaitMax))
	for _, id := range s.userIDsWhere(ctx, `SELECT id FROM users WHERE is_admin = 1 AND disabled = 0 ORDER BY id`) {
		s.notifyURL(ctx, id, nil, NotifyJobs, title, body, "")
	}
}

// faultWait is what the next round waits for after a round ended in a fault,
// or "" once the wait is over.
func (s *Service) faultWait(ctx context.Context, b *Babysit) string {
	if b.faultUntil <= s.nowMS() {
		return ""
	}
	var text string
	var tries int
	if err := s.db.R.QueryRowContext(ctx, `SELECT fault_text, fault_tries FROM babysits WHERE id = ?`, b.ID).Scan(&text, &tries); err != nil || tries == 0 {
		return ""
	}
	return fmt.Sprintf("the last round didn't start, so it isn't counted (%s); the next goes after %s", text, msTime(b.faultUntil).Format("15:04 UTC"))
}

// pushRefused finds, in a round's error, that the runner couldn't push its
// commits (cmd/wp/runner_agent.go): at its start, or after notPushedMarker
// for a timed-out round's commits.
var pushRefused = lazyre.New(`(^|` + notPushedMarker + `)pushing \S+ failed: `)

// lastPushFailed: the last round's push was refused, so the head it left
// is not evidence that the model's work failed to fix anything.
func lastPushFailed(b *Babysit) bool {
	r := lastRound(b)
	return r != nil && r.PushFailed
}
