package core

import (
	stdcmp "cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

const (
	doctorRecent      = 3 * time.Hour
	doctorTrend       = 6 * time.Hour
	doctorWeek        = 7 * 24 * time.Hour
	doctorStallMin    = time.Hour
	doctorStallTimes  = 3
	doctorFrontWait   = 45 * time.Minute
	doctorRoundLong   = time.Hour
	doctorQueueLong   = 20 * time.Minute
	doctorJobMinRuns  = 4
	doctorSlowPerRepo = 3
	doctorMergesShown = 8
	// A line's per-merge cost falls back to the week's median only with this
	// many merges in it: one or two merges that waited days for a person
	// would make a quiet line look like the slowest.
	doctorWeekMinMerges = 3
	doctorStacksFailing = 3
)

// Merge steps, in the order they happen.
const (
	StepUpdate     = "update"
	StepBeforeFull = "before_full"
	StepRunnerWait = "runner_wait"
	StepFullRun    = "full_run"
	StepAfterGreen = "after_green"
)

// CIDoctor is wp ci doctor.
type CIDoctor struct {
	GeneratedAt time.Time          `json:"generated_at"`
	Verdict     string             `json:"verdict"` // ok, warn, problem
	Bottleneck  CIBottleneck       `json:"bottleneck"`
	Findings    []CIFinding        `json:"findings"` // problems first
	Pool        CIDoctorPool       `json:"pool"`
	Lines       []CILine           `json:"lines"` // longest to drain first
	Mains       []CIMain           `json:"mains"`
	Jobs        []CIDoctorJob      `json:"jobs"` // unreliable, then each repo's slowest full-tier jobs
	Pipeline    []CIPipelineHealth `json:"pipeline,omitempty"`
	// Missing: parts of the answer the doctor couldn't read in time (WP-1851).
	Missing []string   `json:"missing,omitempty"`
	CIWork  []CIWorkPR `json:"ci_work"` // armed pull requests that work on CI
	// UrgentLane: how a fix can cut the line, only where CI is stuck
	// (WP-544)
	UrgentLane []CIUrgentLane `json:"urgent_lane,omitempty"`
	// forgeUnread: the forge's runs and jobs weren't read this time, so
	// what the pool's numbers say is old or empty.
	forgeUnread bool
}

// CIUrgentLane tells how to put a fix for stuck CI on the urgent lane. The
// doctor says it only where CI is stuck (a stalled line, a red base, the
// runners) and no pull request about CI there is urgent yet, so it isn't
// an invitation the rest of the time.
type CIUrgentLane struct {
	Repo    string `json:"repo,omitempty"` // empty: the shared runners, every repo
	Why     string `json:"why"`
	Command string `json:"command"` // marks an armed pull request about CI, else ships one
	Text    string `json:"text"`
}

// CIBottleneck is what limits how fast work merges.
type CIBottleneck struct {
	Kind     string   `json:"kind"` // runner, stalled, runners, line, none
	ForgeID  int64    `json:"forge_id,omitempty"`
	Repo     string   `json:"repo,omitempty"`
	Base     string   `json:"base,omitempty"`
	Step     string   `json:"step,omitempty"` // a line's: update, before_full, runner_wait, full_run, after_green
	Summary  string   `json:"summary"`
	Evidence []string `json:"evidence,omitempty"`
}

// CIFinding is something wrong, or worth a look, and what to do about it.
type CIFinding struct {
	Level  string `json:"level"` // problem, warn, info
	Kind   string `json:"kind"`  // line_stalled, front_waiting, round_long, needs_person, gave_up, armed_no_babysitter, green_unarmed_draft, duplicate_issue_prs, renumber_duplicate_suffix, unclosed_superseded_pr, stranded_audit, main_red, main_advisories, stacks_failing, stacks_paused, stacks_churning, stacks_base_red, unreliable_job, near_limit, queue_long, runners_busy, pool, host_no_progress, pool_no_progress, host_slow, job_time_limit, verify_audit_exhausted, audit_hold_slow, urgent_lane_missed
	Repo   string `json:"repo,omitempty"`
	PR     int    `json:"pr,omitempty"`
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
	Next   string `json:"next,omitempty"` // the command or click that deals with it
	URL    string `json:"url,omitempty"`
	// Key is a stable, canonical deduplication identity for this finding across
	// ticks even as counts, durations, or optional clauses in Title change.
	Key string `json:"key,omitempty"`
}

// CIDoctorPool is how the shared runners keep up.
type CIDoctorPool struct {
	Capacity   int     `json:"capacity"`
	Running    int     `json:"running"`
	Waiting    int     `json:"waiting"` // ready, waiting for a runner
	Blocked    int     `json:"blocked"` // waiting for other jobs of their run
	OldestWait int64   `json:"oldest_wait"`
	Busy24h    float64 `json:"busy_24h"` // busy time over capacity
	// Since24h is where the 24h figures start: later than a day ago when
	// the jobs kept have a hole (CISummary.Since)
	Since24h       time.Time `json:"since_24h"`
	Busy3h         float64   `json:"busy_3h"`
	AvgWaiting3h   float64   `json:"avg_waiting_3h"`
	PeakWaiting3h  float64   `json:"peak_waiting_3h"` // a 15-minute slice's average
	PeakWaiting24h float64   `json:"peak_waiting_24h"`
	WaitP50_24h    int64     `json:"wait_p50_24h"` // seconds a job waited for a runner
	WaitP90_24h    int64     `json:"wait_p90_24h"`
	WaitP50_3h     int64     `json:"wait_p50_3h"`
	WaitP90_3h     int64     `json:"wait_p90_3h"`
	Jobs24h        int       `json:"jobs_24h"`
	Failed24h      int       `json:"failed_24h"`
	Cancelled24h   int       `json:"cancelled_24h"`
	Saturated      bool      `json:"saturated"` // jobs wait for runners: more runners would merge faster
}

// CILine is one merge line: a base of a repo.
type CILine struct {
	ForgeID      int64      `json:"forge_id"`
	Repo         string     `json:"repo"`
	Base         string     `json:"base"`
	Project      string     `json:"project,omitempty"`
	Armed        int        `json:"armed"`
	Moving       int        `json:"moving"` // with a babysit that moves it on
	NeedsPerson  []CILinePR `json:"needs_person,omitempty"`
	Resting      int        `json:"resting,omitempty"`       // out of the line, nobody asked, tried again by Waypoint (WP-930)
	GaveUp       []CILinePR `json:"gave_up,omitempty"`       // in the last day, still armed
	NoBabysitter []CILinePR `json:"no_babysitter,omitempty"` // armed with no eligible babysit member or runner (WP-2220)
	Unwatched    int        `json:"unwatched"`               // armed with no babysit
	Front        *CILinePR  `json:"front,omitempty"`
	AtFront      int64      `json:"at_front"` // seconds since the front could start (the last merge, or its start)
	LastMerge    *time.Time `json:"last_merge,omitempty"`
	Merges6h     int        `json:"merges_6h"`
	Merges24h    int        `json:"merges_24h"`
	Merges7d     int        `json:"merges_7d"`
	// A merge's usual cost, seconds: the median of merges in the window.
	PerMerge6h  int64 `json:"per_merge_6h"`
	PerMerge24h int64 `json:"per_merge_24h"`
	PerMerge7d  int64 `json:"per_merge_7d"`
	PerMerge    int64 `json:"per_merge"` // the one used: 24h, else 7d
	Drain       int64 `json:"drain"`     // seconds to merge every moving pull request
	// Steps are the medians of the last day's merges whose full run is known.
	Steps CIMergeSteps `json:"steps"`
	// EndedBy are the jobs those full runs ended on, most often first: the
	// full run waits for them.
	EndedBy []CILineJob `json:"ended_by,omitempty"`
	// HeldAfterGreen is what held those merges after green, most time
	// first, of the HeldOf merges since Waypoint began keeping holds.
	HeldAfterGreen []CIHoldStat    `json:"held_after_green,omitempty"`
	HeldOf         int             `json:"held_of,omitempty"`
	Early          []int           `json:"early,omitempty"` // merged before their full run passed: the base's push run tests them again
	Merged         []CIMergeTiming `json:"merged"`          // the last day's, newest first
	Stalled        bool            `json:"stalled,omitempty"`
	StallFrom      int64           `json:"stall_after,omitempty"` // seconds: at the front longer is stalled
	// Stacks is how the line's stacks and batches (WP-404, WP-509) fared
	// over the trend window.
	Stacks CIStackStats `json:"stacks"`
	// positions maps PR number -> 1-based position in this line's ordered
	// moving list (WP-2867) so doctorCIWork agrees with Front.
	positions map[int]int
}

// CIStackStats counts a line's candidate rows (one per pull request a
// candidate, stack or batch tested) that started in the window, by how they
// ended.
type CIStackStats struct {
	Tried     int    `json:"tried"`
	Running   int    `json:"running"`
	Passed    int    `json:"passed"` // passed, marked ready on it, or merged (on it, or its heads on their own)
	Failed    int    `json:"failed"`
	Conflicts int    `json:"conflicts"` // its head didn't merge onto the ones before it (WP-535)
	Cancelled int    `json:"cancelled"` // ended with no verdict on its heads: the base or the line moved, the base is red, its run never came
	LastFail  string `json:"last_fail,omitempty"`
	LastRun   string `json:"last_run,omitempty"` // the run of the latest that failed
	// Reasons counts the ended ones by end_reason; rows from before
	// 0187_merge_line_candidates.sql have none and are left out (WP-1707).
	Reasons map[string]int `json:"reasons,omitempty"`
	// FailedBy and CancelledBy are Reasons of the failed and of the
	// cancelled ones alone: what StackFates prints.
	FailedBy    map[string]int `json:"failed_by,omitempty"`
	CancelledBy map[string]int `json:"cancelled_by,omitempty"`
	// Reran: those whose failed jobs were run again; RerunPassed: those of
	// them whose own run then passed (passed, ready, or merged on it), so
	// the re-run saved the candidate. One ended merged because its heads
	// merged on their own is not one: its run never went green.
	Reran       int `json:"reran,omitempty"`
	RerunPassed int `json:"rerun_passed,omitempty"`
	// PausedUntil: the line builds no candidates until then (lineFallbackUntil).
	PausedUntil *time.Time `json:"paused_until,omitempty"`
}

// CILinePR is a pull request of a line and what its babysit waits on.
type CILinePR struct {
	Number   int    `json:"number"`
	Title    string `json:"title"`
	URL      string `json:"url"`
	State    string `json:"state"` // the babysit's
	Wait     string `json:"wait,omitempty"`
	WaitFor  int64  `json:"wait_for"` // seconds on this state and wait
	Ready    bool   `json:"ready,omitempty"`
	Draft    bool   `json:"draft,omitempty"`
	CI       string `json:"ci,omitempty"`
	Round    int    `json:"round,omitempty"`
	Position int    `json:"position,omitempty"` // in its line, from 1
	// Queued is the babysit's round job when no runner has taken it yet
	// (WP-1618, WP-ADR149); only a line's front has it.
	Queued *CIQueuedRound `json:"queued,omitempty"`
}

// CIQueuedRound is a round of a babysit that waits in the runners' queue.
type CIQueuedRound struct {
	Job   int64     `json:"job"`
	Since time.Time `json:"since"`         // when the job was queued
	For   int64     `json:"for"`           // seconds queued
	Ahead int       `json:"ahead"`         // jobs a runner takes before it; -1 when it can't be read
	Why   string    `json:"why,omitempty"` // queuedWhy: which runner is busy with what, and its limit
}

// doctorRunnerQueued is how long a front's round may sit in the runners'
// queue before the doctor names the runner as the bottleneck (WP-1618).
const doctorRunnerQueued = 5 * time.Minute

// CIMergeSteps is where a merge's time went, seconds.
type CIMergeSteps struct {
	N          int   `json:"n"` // merges measured
	Update     int64 `json:"update"`
	BeforeFull int64 `json:"before_full"`
	RunnerWait int64 `json:"runner_wait"`
	FullRun    int64 `json:"full_run"`
	AfterGreen int64 `json:"after_green"`
	Total      int64 `json:"total"`
}

// CIMergeTiming is one merge.
type CIMergeTiming struct {
	Number   int       `json:"number"`
	Title    string    `json:"title"`
	MergedAt time.Time `json:"merged_at"`
	CIMergeSteps
	Known  bool `json:"known"`  // its full run was found; else only Total
	Reruns int  `json:"reruns"` // jobs of its full run run again
	// EndedBy is the job its full run ended on, and that job's time.
	EndedBy     string `json:"ended_by,omitempty"`
	EndedByTook int64  `json:"ended_by_took,omitempty"`
	Early       bool   `json:"early,omitempty"` // merged before its full run passed
	// Held is what held it after green, most time first (merge_holds).
	Held []CIHold `json:"held,omitempty"`
}

// CIHold is a reason an armed pull request didn't merge, and for how many
// seconds after green it held it.
type CIHold struct {
	What    string `json:"what"`
	Seconds int64  `json:"seconds"`
}

// CIHoldStat is a hold across a line's merges: in how many, and its median
// time in those.
type CIHoldStat struct {
	What   string `json:"what"`
	Merges int    `json:"merges"`
	P50    int64  `json:"p50"`
}

// CILineJob is a job a line's full runs ended on: in how many, and its
// median time in those.
type CILineJob struct {
	Name   string `json:"name"`
	Merges int    `json:"merges"`
	P50    int64  `json:"p50"`
}

// CIMain is a repo's base branch's latest push run.
type CIMain struct {
	ForgeID int64     `json:"forge_id"`
	Repo    string    `json:"repo"`
	Branch  string    `json:"branch"`
	Run     int64     `json:"run"`
	Status  string    `json:"status"`
	SHA     string    `json:"sha"`
	At      time.Time `json:"at"`
	URL     string    `json:"url,omitempty"`
	Red24h  int       `json:"red_24h"` // push runs of the last day that failed or were cancelled
	// OnlyAdvisories: every job of the latest run that failed or was cancelled
	// is the advisories job (npm audit, govulncheck), which no release or
	// deploy waits for (WP-1660): the tip is released and deployed.
	OnlyAdvisories bool `json:"only_advisories,omitempty"`
	Runs           int  `json:"runs_24h"`
	// SchedAdvRun is the newest finished schedule or workflow_dispatch run of
	// the branch, when it is newer than Run and its advisories job failed:
	// the daily run is the one that finds a new advisory on a quiet branch
	// (WP-1660).
	SchedAdvRun   int64  `json:"scheduled_advisories_run,omitempty"`
	SchedAdvEvent string `json:"scheduled_advisories_event,omitempty"`
	SchedAdvURL   string `json:"scheduled_advisories_url,omitempty"`
}

// CIDoctorJob is a job worth knowing: unreliable, or among a repo's slowest
// in its full tier (its full run waits for the slowest).
type CIDoctorJob struct {
	Repo     string `json:"repo"`
	Workflow string `json:"workflow"`
	Name     string `json:"name"`
	Runs     int    `json:"runs"`
	Success  int    `json:"success"`
	// Failure counts a job the forge calls cancelled whose own step failed
	// first (it stopped its run, WP-424); Cancelled leaves out the jobs
	// such a failure, or another job's, stopped: StoppedByFailure, most
	// often by StoppedBy's.
	Failure          int    `json:"failure"`
	Cancelled        int    `json:"cancelled"`
	StoppedByFailure int    `json:"stopped_by_failure,omitempty"`
	StoppedBy        string `json:"stopped_by,omitempty"`
	P50              int64  `json:"p50"` // full tier, passed runs of the last day
	P90              int64  `json:"p90"`
	Unreliable       bool   `json:"unreliable,omitempty"`
	SlowRank         int    `json:"slow_rank,omitempty"` // 1: its repo's slowest full-tier job; 0: not among the slowest
	// LastBad is the run of its latest own failure (the forge says failure,
	// else a failure that stopped its run), or with none, of its latest
	// failure or cancel: a run whose log names what failed (WP-586).
	LastBad int64 `json:"last_bad_run,omitempty"`
	// Tests are the job's failing tests: for unreliable jobs with stored test
	// evidence, repeat-failing tests (>= 3 own failing runs in the window,
	// most frequent first, WP-2256); for OnePR jobs whose latest own failure
	// has stored failing rows, that failure's failing tests; otherwise, the
	// failing tests LastBad's log names.
	Tests []string `json:"tests,omitempty"`
	// RepeatTests is the stored-evidence detail behind Tests for unreliable
	// jobs: failure counts in the doctor window and any open issue in the
	// repo's owning project that mentions the test (WP-2256).
	RepeatTests []CIDoctorTest `json:"repeat_tests,omitempty"`
	// Project is the key of the repo's owning project checked for open issues
	// tracking RepeatTests.
	Project string `json:"project,omitempty"`
	// OnePR: every own failure of the window that would have marked it
	// unreliable ran with this pull request's head (its own run, or merge
	// queue stacks and batches with it): the pull request's failure, not
	// the job's, so it isn't marked unreliable for them (WP-586).
	OnePR        int `json:"one_pr,omitempty"`
	forgeIDs     []int64
	lastFail     failRef
	notOwnTasks  map[doctorTaskKey]bool
	ownFailTasks map[doctorTaskKey]bool
	// FailedAfter counts failures that came after another job of their run
	// failed (an aggregate of shards, a job that needs another): not its own.
	FailedAfter   int    `json:"failed_after,omitempty"`
	FailedAfterBy string `json:"failed_after_by,omitempty"`
	// QueueCancelled counts cancels of merge-queue stack runs (wp-queue/
	// branches) no failure explains: the queue dropped the stack.
	QueueCancelled int `json:"queue_cancelled,omitempty"`
	// Conflicts counts failures of stack runs whose heads didn't merge.
	Conflicts int `json:"conflicts,omitempty"`
	// PassStreak is how many of its newest finished runs passed in a row;
	// Recovered: it passes again, after failing (fixed, not flaky).
	PassStreak int  `json:"pass_streak,omitempty"`
	Recovered  bool `json:"recovered,omitempty"`
}

// CIDoctorTest is a repeat-failing test of an unreliable job from stored test
// evidence, with its failing run count in the doctor window and any open issue
// in the repo's owning project that mentions it (WP-2256).
type CIDoctorTest struct {
	Package      string `json:"package,omitempty"`
	Name         string `json:"name"`
	Fails        int    `json:"fails"`
	Issue        string `json:"issue,omitempty"`
	IssueChecked bool   `json:"issue_checked,omitempty"`
}

// CIWorkPR is an armed pull request that works on CI.
type CIWorkPR struct {
	Repo     string `json:"repo"`
	Number   int    `json:"number"`
	Title    string `json:"title"`
	URL      string `json:"url"`
	Issue    string `json:"issue,omitempty"`
	Position int    `json:"position,omitempty"` // in its line; 0 when not moving
	State    string `json:"state,omitempty"`
	Urgent   bool   `json:"urgent,omitempty"` // labelled ci-urgent
}

// ciDoctorBudgets is the time the doctor gives the whole answer and each
// step of it (WP-1851). The client waits a minute: the answer comes before
// that, with what was read and a line for what wasn't, because the doctor is
// asked while CI is busy and the forge slow, which is when a failed answer
// helps least. Every read has a step's budget, so none runs to the whole's;
// the longest chain (snapshot, pools, layout, lines, jobs, tests) fits in
// Whole. A variable so the tests can shorten it.
var ciDoctorBudgets = struct {
	Whole, Snapshot, Pools, Layout, Lines, Mains, Jobs, Tests, Limits, CIWork, Runners, Timeouts, Drafts, Audits, Churn, VerifyHolds, Duplicates, Pipeline time.Duration
}{
	Whole: 50 * time.Second, Snapshot: 20 * time.Second, Pools: 2 * time.Second, Layout: 3 * time.Second, Lines: 10 * time.Second,
	Mains: 5 * time.Second, Jobs: 5 * time.Second, Tests: 10 * time.Second,
	Limits: 10 * time.Second, CIWork: 10 * time.Second, Runners: 10 * time.Second, Timeouts: 10 * time.Second, Drafts: 10 * time.Second, Audits: 10 * time.Second, Churn: 10 * time.Second, VerifyHolds: 10 * time.Second, Duplicates: 10 * time.Second, Pipeline: 5 * time.Second,
}

// doctorSteps times the doctor's steps and keeps what each couldn't read.
type doctorSteps struct {
	mu      sync.Mutex
	ms      map[string]int64
	missing []string
}

// step runs fn within budget (and the whole's time), and says in missing what
// it couldn't read when it ran out of time or failed. fn gets a context that
// ends with the budget: what it had computed by then stays. A step that
// returns nil after its budget ended still counts as missing, because the
// steps swallow read errors, so lateness is the only sign a read was cut short.
func (t *doctorSteps) step(s *Service, ctx context.Context, name, what string, budget time.Duration, fn func(ctx context.Context) error) {
	sctx, cancel := context.WithTimeout(ctx, budget)
	start := time.Now()
	err := fn(sctx)
	late := sctx.Err() != nil
	cancel()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ms[name] = time.Since(start).Milliseconds()
	switch {
	case late || doctorLate(err):
		t.missing = append(t.missing, what+" (not read in time)")
	case err != nil:
		s.log.WarnContext(ctx, "ci doctor: a step failed", "step", name, "err", err)
		t.missing = append(t.missing, what+" ("+doctorWhy(err)+")")
	}
}

// doctorLate: a read ended because its time ran out.
func doctorLate(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// doctorWhy is why a doctor read is missing: late, or how it failed.
func doctorWhy(err error) string {
	if doctorLate(err) {
		return "not read in time"
	}
	return "failed: " + kernel.Excerpt(err.Error(), 120)
}

// CIDoctor reads the CI board and the merge lines and says what's wrong. The
// steps after the snapshot read the database, and run side by side; each has
// its own time, and one that runs out leaves its part out and says so in
// Missing and in a finding, rather than failing the answer (WP-1851).
func (s *Service) CIDoctor(ctx context.Context, actor *Actor) (*CIDoctor, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	ctx, cancelAll := context.WithTimeout(ctx, ciDoctorBudgets.Whole)
	defer cancelAll()
	bud := ciDoctorBudgets
	t := &doctorSteps{ms: map[string]int64{}}
	began := time.Now()

	var snap *ciSnapshot
	stale, unread := false, false
	{
		sctx, cancel := context.WithTimeout(ctx, bud.Snapshot)
		start := time.Now()
		var staleWhy, err error
		snap, staleWhy, err = s.ciSnapshotRead(sctx)
		cancel()
		t.ms["snapshot"] = time.Since(start).Milliseconds()
		// The read failed, or this caller's time ran out before it ended.
		if failed := stdcmp.Or(err, staleWhy); failed != nil {
			unread = true
			why := doctorWhy(failed)
			var age time.Duration
			if snap, age = s.staleCISnapshot(); snap != nil {
				stale = true
				t.missing = append(t.missing, fmt.Sprintf("the forge's runs and jobs are from the last read, %s ago (%s)", ShortDuration(age), why))
			} else {
				snap = &ciSnapshot{at: s.now(), runners: map[int64]ciRunners{}, prs: map[string]CIPRRef{}}
				t.missing = append(t.missing, fmt.Sprintf("the forge's runs and jobs, so the pool, the main branches and the job timings (%s)", why))
				// Its own budget: the snapshot's has ended (WP-1851).
				t.step(s, ctx, "pools", "the runner pools", bud.Pools, func(c context.Context) error {
					pools, err := s.ciPools(c)
					if err == nil {
						snap.pools = pools
					}
					return err
				})
			}
		}
	}
	var b *CIBoard // its role reads have a budget too; cut short, it hides the repos it didn't read
	t.step(s, ctx, "layout", "which repos of the pool you may see", bud.Layout, func(c context.Context) error {
		b = s.layoutCIBoard(c, actor, snap)
		return nil
	})
	now := b.GeneratedAt
	if stale { // the database steps read rows of now, not of the last read
		now = s.now()
	}
	d := &CIDoctor{GeneratedAt: now, Findings: []CIFinding{}, Lines: []CILine{}, Mains: []CIMain{}, Jobs: []CIDoctorJob{}, CIWork: []CIWorkPR{}, forgeUnread: unread}
	d.Pool = doctorPool(b, now)

	var seenMu sync.Mutex
	seen := map[int64]bool{}
	type repoVisEntry struct {
		key string
		ok  bool
	}
	repoVis := map[string]repoVisEntry{} // under seenMu
	// visibleIn is visible within a step's context: its reads end with the
	// step's budget.
	var roleErr error // a role read that failed, not cut short
	visibleIn := func(c context.Context) func(int64, string) (string, bool) {
		return func(forgeID int64, repo string) (string, bool) {
			rk := ciRepoKey(forgeID, repo)
			seenMu.Lock()
			v, cached := repoVis[rk]
			seenMu.Unlock()
			if cached {
				return v.key, v.ok
			}
			keep := func(v repoVisEntry) (string, bool) {
				seenMu.Lock()
				repoVis[rk] = v
				seenMu.Unlock()
				return v.key, v.ok
			}
			ids, err := s.projectsOfRepo(c, forgeID, repo)
			if err != nil {
				return "", false
			}
			answered := true // every read gave an answer, so a "no" can be kept
			for _, id := range ids {
				seenMu.Lock()
				ok, known := seen[id]
				seenMu.Unlock()
				if !known {
					err := s.requireProjectRole(c, s.db.R, actor, id, RoleViewer)
					ok = err == nil
					// A failed read isn't a "no" for the other steps: only
					// an answer is kept, and a failure is said in Missing.
					if ok || kernel.MissingOrDenied(err) {
						seenMu.Lock()
						seen[id] = ok
						seenMu.Unlock()
					} else {
						answered = false
						if c.Err() == nil {
							seenMu.Lock()
							if roleErr == nil {
								roleErr = err
							}
							seenMu.Unlock()
						}
					}
				}
				if ok {
					p, err := s.projectByID(c, s.db.R, id)
					if err == nil {
						return keep(repoVisEntry{key: p.Key, ok: true})
					}
					answered = false
				}
			}
			if answered {
				return keep(repoVisEntry{})
			}
			return "", false
		}
	}
	hist := map[string]*ciRepoData{}
	for _, r := range snap.repos {
		if r.hist != nil {
			hist[ciRepoKey(r.ref.forge.ID, r.ref.repo)] = r
		}
	}

	var wg sync.WaitGroup
	side := func(fn func()) {
		wg.Add(1)
		go func() { defer wg.Done(); fn() }()
	}
	var limits CIDoctor
	var runnerFindings []CIFinding
	side(func() { // lines first: the jobs, the CI work and the mains read them
		t.step(s, ctx, "lines", "the merge lines", bud.Lines, func(c context.Context) error {
			return s.doctorLines(c, d, now, visibleIn(c), hist)
		})
		var inner sync.WaitGroup
		inner.Add(3)
		go func() { // after the lines: their bases say which branches to show
			defer inner.Done()
			t.step(s, ctx, "mains", "the main branches", bud.Mains, func(c context.Context) error {
				doctorMains(d, snap, now, visibleIn(c))
				return nil
			})
		}()
		go func() {
			defer inner.Done()
			t.step(s, ctx, "jobs", "the unreliable and slow jobs", bud.Jobs, func(c context.Context) error {
				window := now.Add(-2 * ciHistoryWindow)
				self, err1 := s.selfStoppedJobsErr(c, window)
				conf, err2 := s.conflictedStacksErr(c, window)
				heads, err3 := s.commitHeadsErr(c, window)
				doctorJobs(d, b, snap, self, conf, heads, now, visibleIn(c))
				return firstErr(err1, err2, err3)
			})
			t.step(s, ctx, "tests", "the failing tests of the unreliable jobs", bud.Tests, func(c context.Context) error {
				return s.doctorTests(c, actor, d, hist)
			})
		}()
		go func() {
			defer inner.Done()
			t.step(s, ctx, "ci_work", "the armed pull requests that work on CI", bud.CIWork, func(c context.Context) error {
				return s.doctorCIWork(c, actor, d, now)
			})
		}()
		inner.Wait()
	})
	side(func() {
		t.step(s, ctx, "limits", "the jobs' time limits", bud.Limits, func(c context.Context) error {
			return s.doctorLimits(c, &limits, snap, visibleIn(c)) // WP-922
		})
	})
	var timeoutFindings []CIFinding
	var draftFindings []CIFinding
	var auditFindings []CIFinding
	var churnFindings []CIFinding
	shown := func(c context.Context) func(int64, string) bool {
		visible := visibleIn(c)
		return func(forgeID int64, repo string) bool {
			_, ok := visible(forgeID, repo)
			return ok
		}
	}
	var openllmsRunnerFindings []CIFinding
	side(func() {
		t.step(s, ctx, "runners", "the hosts' runs", bud.Runners, func(c context.Context) error {
			var err error
			runnerFindings, err = s.doctorRunnerFindings(c, d.Pool, now, shown(c))
			return err
		})
	})
	side(func() {
		t.step(s, ctx, "openllms_runners", "the runners' OpenLLMs status", bud.Runners, func(c context.Context) error {
			var err error
			openllmsRunnerFindings, err = s.doctorOpenLLMsRunnerFindings(c, actor)
			return err
		})
	})
	side(func() {
		t.step(s, ctx, "timeouts", "the jobs that ran out of time", bud.Timeouts, func(c context.Context) error {
			var err error
			timeoutFindings, err = s.timeLimitFindings(c, now, shown(c))
			return err
		})
	})
	side(func() {
		t.step(s, ctx, "drafts", "the idle green draft pull requests", bud.Drafts, func(c context.Context) error {
			var err error
			draftFindings, err = s.doctorGreenDrafts(c, now, visibleIn(c))
			return err
		})
	})
	side(func() {
		t.step(s, ctx, "audits", "the stranded pre-PR audits", bud.Audits, func(c context.Context) error {
			var err error
			auditFindings, err = s.doctorStrandedAudits(c, actor, now)
			if err != nil {
				return err
			}
			gwFindings, gerr := s.doctorGatewayAudits(c, actor, now)
			if gerr != nil {
				return gerr
			}
			auditFindings = append(auditFindings, gwFindings...)
			return nil
		})
		t.step(s, ctx, "churn", "pull requests in review churn", bud.Churn, func(c context.Context) error {
			var err error
			churnFindings, err = s.doctorPRChurn(c, visibleIn(c))
			return err
		})
	})
	var verifyFindings []CIFinding
	var dupFindings []CIFinding
	var pipelineFindings []CIFinding
	side(func() {
		t.step(s, ctx, "verify_holds", "the stuck pull request audit holds", bud.VerifyHolds, func(c context.Context) error {
			var err error
			verifyFindings, err = s.doctorVerifyAuditHolds(c, now, visibleIn(c))
			return err
		})
	})
	side(func() {
		t.step(s, ctx, "duplicates", "duplicate and unclosed superseded pull requests", bud.Duplicates, func(c context.Context) error {
			vis := visibleIn(c)
			issueDups, err1 := s.doctorDuplicateIssuePRs(c, vis)
			clashDups, err2 := s.doctorRenumberClashes(c, vis)
			unclosedSup, err3 := s.doctorUnclosedSupersededPRs(c, vis)
			dupFindings = append(dupFindings, issueDups...)
			dupFindings = append(dupFindings, clashDups...)
			dupFindings = append(dupFindings, unclosedSup...)
			return firstErr(err1, err2, err3)
		})
	})
	side(func() {
		t.step(s, ctx, "pipeline", "pipeline stacking, candidate yield, and round efficiency", bud.Pipeline, func(c context.Context) error {
			var err error
			d.Pipeline, pipelineFindings, err = s.doctorPipeline(c, now, visibleIn(c))
			return err
		})
	})
	wg.Wait()
	d.Findings = append(d.Findings, limits.Findings...)

	if roleErr != nil {
		s.log.WarnContext(ctx, "ci doctor: read a project role", "err", roleErr)
		t.missing = append(t.missing, "what you may see of some repos ("+doctorWhy(roleErr)+")")
	}
	t.missing = append(t.missing, d.Missing...)
	slices.Sort(t.missing)
	d.Missing = t.missing
	extra := append(timeoutFindings, runnerFindings...)
	extra = append(extra, openllmsRunnerFindings...)
	extra = append(extra, draftFindings...)
	extra = append(extra, auditFindings...)
	extra = append(extra, churnFindings...)
	extra = append(extra, verifyFindings...)
	extra = append(extra, dupFindings...)
	extra = append(extra, pipelineFindings...)
	if len(t.missing) > 0 {
		extra = append(extra, CIFinding{Level: "warn", Kind: "doctor_partial", Key: "doctor_partial",
			Title:  "The doctor could not read all of CI: " + strings.Join(t.missing, "; "),
			Detail: "What follows is what was read; what is missing is not reported as fine.", Next: "wp ci doctor, again in a minute"})
	}
	doctorFindings(d, b, now, extra...)
	doctorBottleneck(d)
	doctorUrgentLane(d)
	steps := make([]any, 0, 2*len(t.ms)+4)
	for _, k := range slices.Sorted(maps.Keys(t.ms)) {
		steps = append(steps, k+"_ms", t.ms[k])
	}
	s.log.InfoContext(ctx, "ci doctor", append(steps, "total_ms", time.Since(began).Milliseconds(), "missing", len(t.missing))...)
	return d, nil
}

func ciRepoKey(forgeID int64, repo string) string {
	return fmt.Sprintf("%d|%s", forgeID, strings.ToLower(repo))
}

// doctorPool reads the pool's numbers off the board.
func doctorPool(b *CIBoard, now time.Time) CIDoctorPool {
	sm := b.Summary
	p := CIDoctorPool{Capacity: sm.Capacity, Running: sm.Running, Waiting: sm.Waiting, Blocked: sm.Blocked,
		Busy24h: round2(sm.Utilization24h), Since24h: sm.Since, WaitP50_24h: sm.WaitP50, WaitP90_24h: sm.WaitP90,
		Jobs24h: sm.Finished24h, Failed24h: sm.Failed24h, Cancelled24h: sm.Cancelled24h}
	if sm.OldestWaiting != nil {
		p.OldestWait = int64(now.Sub(*sm.OldestWaiting).Seconds())
	}
	from := now.Add(-doctorRecent)
	var run, wait float64
	n := 0
	for _, pt := range b.Timeline {
		p.PeakWaiting24h = max(p.PeakWaiting24h, pt.Waiting)
		if pt.At.Before(from) {
			continue
		}
		n++
		run += pt.Running
		wait += pt.Waiting
		p.PeakWaiting3h = max(p.PeakWaiting3h, pt.Waiting)
	}
	if n > 0 {
		p.AvgWaiting3h = round2(wait / float64(n))
		if p.Capacity > 0 {
			p.Busy3h = round2(busyShare(run / float64(n) / float64(p.Capacity)))
		}
	}
	p.PeakWaiting3h, p.PeakWaiting24h = round2(p.PeakWaiting3h), round2(p.PeakWaiting24h)
	p.WaitP50_3h, p.WaitP90_3h = sm.WaitP50_3h, sm.WaitP90_3h
	p.Saturated = poolSaturated(p)
	return p
}

// poolSaturated: jobs wait for runners, now or over the last hours, so
// runners hold work up.
func poolSaturated(p CIDoctorPool) bool {
	switch {
	case p.WaitP50_3h >= 600:
		return true
	case p.Busy3h >= 0.8 && p.AvgWaiting3h >= 1:
		return true
	case p.Capacity > 0 && p.Waiting >= p.Capacity && p.OldestWait >= int64(15*60):
		return true
	}
	return false
}

type doctorPR struct {
	pr         *PullRequest
	b          *Babysit
	firstStart time.Time
}

func (s *Service) doctorLines(ctx context.Context, d *CIDoctor, now time.Time, visible func(int64, string) (string, bool), hist map[string]*ciRepoData) error {
	weekAgo := now.Add(-doctorWeek).UnixMilli()
	rows, err := s.db.R.QueryContext(ctx, `SELECT forge_id, min(repo), base_ref FROM pull_requests
		WHERE (armed_at IS NOT NULL AND state IN ('open','draft')) OR (state = 'merged' AND merged_at >= ?)
		GROUP BY forge_id, lower(repo), base_ref ORDER BY forge_id, lower(repo), base_ref`, weekAgo)
	if err != nil {
		return err
	}
	var refs []lineRef
	for rows.Next() {
		var l lineRef
		if err := rows.Scan(&l.forge, &l.repo, &l.base); err != nil {
			rows.Close()
			return err
		}
		refs = append(refs, l)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	var firstFixerErr error
	byKey := map[string]int{}
	var deferredStacked []struct {
		ref     lineRef
		project string
		line    *CILine
	}
	foldStacked := func(dst, src *CILine) {
		dst.Armed += src.Armed
		dst.Moving += src.Moving
		dst.Resting += src.Resting
		dst.Unwatched += src.Unwatched
		dst.NeedsPerson = append(dst.NeedsPerson, src.NeedsPerson...)
		dst.GaveUp = append(dst.GaveUp, src.GaveUp...)
		dst.NoBabysitter = append(dst.NoBabysitter, src.NoBabysitter...)
		dst.Drain = int64(dst.Moving) * dst.PerMerge
	}
	for _, ref := range refs {
		key, ok := visible(ref.forge, ref.repo)
		if !ok {
			continue
		}
		l, fixerErr, err := s.doctorLine(ctx, ref, key, now, hist[ciRepoKey(ref.forge, ref.repo)])
		if err != nil {
			return err
		}
		firstFixerErr = firstErr(firstFixerErr, fixerErr)
		if l.Armed == 0 && l.Merges24h == 0 {
			continue
		}
		// Stacked PRs whose base is another open/draft PR's ephemeral head
		// branch ride the root base's merge line (WP-ADR153 pt 3, WP-ADR179);
		// fold their armed counts and parked/babysitter findings into their
		// root merge line instead of reporting each ephemeral parent branch as
		// a separate stalled line (7319.4).
		if l.Merges7d == 0 && s.isEphemeralStackBranch(ctx, ref) {
			if root := s.rootLineOf(ctx, ref.stub()); root.base != "" && root.base != ref.base {
				deferredStacked = append(deferredStacked, struct {
					ref     lineRef
					project string
					line    *CILine
				}{ref: root, project: key, line: l})
				continue
			}
		}
		byKey[ref.key()] = len(d.Lines)
		d.Lines = append(d.Lines, *l)
	}
	for _, st := range deferredStacked {
		if idx, ok := byKey[st.ref.key()]; ok {
			foldStacked(&d.Lines[idx], st.line)
			continue
		}
		// Root branch had 0 direct armed PRs and 0 merges in 24h; materialize
		// it so armed stacked PRs in quiet repos are never dropped (7262.17, 7319.4).
		l, fixerErr, err := s.doctorLine(ctx, st.ref, st.project, now, hist[ciRepoKey(st.ref.forge, st.ref.repo)])
		if err != nil {
			return err
		}
		firstFixerErr = firstErr(firstFixerErr, fixerErr)
		foldStacked(l, st.line)
		byKey[st.ref.key()] = len(d.Lines)
		d.Lines = append(d.Lines, *l)
	}
	if firstFixerErr != nil {
		d.Missing = append(d.Missing, "red-base fixer order for the merge lines ("+doctorWhy(firstFixerErr)+")")
	}
	slices.SortStableFunc(d.Lines, func(x, y CILine) int {
		if c := stdcmp.Compare(y.Drain, x.Drain); c != 0 {
			return c
		}
		return stdcmp.Compare(y.Armed, x.Armed)
	})
	return nil
}

func (s *Service) doctorLine(ctx context.Context, ref lineRef, project string, now time.Time, repo *ciRepoData) (*CILine, error, error) {
	l := &CILine{ForgeID: ref.forge, Repo: ref.repo, Base: ref.base, Project: project, Merged: []CIMergeTiming{}}
	rows, err := s.db.R.QueryContext(ctx, `SELECT p.id, p.number, p.title, p.head_sha, p.merged_at, coalesce(p.head_at, 0),
		  coalesce((SELECT min(b.created_at) FROM babysits b WHERE b.pr_id = p.id), 0), coalesce(p.opened_at, p.updated_at)
		FROM pull_requests p WHERE p.forge_id = ? AND p.repo = ? COLLATE NOCASE AND p.base_ref = ? AND p.state = 'merged' AND p.merged_at >= ?
		ORDER BY p.merged_at`, ref.forge, ref.repo, ref.base, now.Add(-doctorWeek-24*time.Hour).UnixMilli())
	if err != nil {
		return nil, nil, err
	}
	type merge struct {
		id                    int64
		number                int
		title, head           string
		merged, headAt, start int64
		opened                int64
	}
	var merges []merge
	for rows.Next() {
		var m merge
		if err := rows.Scan(&m.id, &m.number, &m.title, &m.head, &m.merged, &m.headAt, &m.start, &m.opened); err != nil {
			rows.Close()
			return nil, nil, err
		}
		merges = append(merges, m)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, err
	}
	var holdsSince int64
	_ = s.db.R.QueryRowContext(ctx, `SELECT coalesce(min(first_at), 0) FROM merge_holds`).Scan(&holdsSince)
	candSHAsByPR := s.mergedCandidateSHAs(ctx, ref, now.Add(-doctorWeek-24*time.Hour))
	var tot6, tot24, tot7 []float64
	var timed []CIMergeTiming
	for i, m := range merges {
		merged := msTime(m.merged)
		if merged.Before(now.Add(-doctorWeek)) {
			continue
		}
		from := msTime(stdcmp.Or(m.start, m.opened))
		if i > 0 && msTime(merges[i-1].merged).After(from) {
			from = msTime(merges[i-1].merged)
		}
		mt := CIMergeTiming{Number: m.number, Title: m.title, MergedAt: merged}
		var run ciFullRun
		if repo != nil {
			run = fullRunForMerge(repo.hist, m.head, candSHAsByPR[m.id])
		}
		headAt := msTime(m.headAt)
		if m.headAt == 0 {
			headAt = from
		}
		mt.CIMergeSteps = mergeSteps(from, headAt, run, merged)
		mt.Known, mt.Reruns = run.ok, run.reruns
		if run.ok {
			mt.EndedBy, mt.EndedByTook = run.last, run.lastTook
			mt.Early = !run.passed || run.end.After(merged)
		}
		total := float64(mt.Total)
		tot7 = append(tot7, total)
		l.Merges7d++
		if !merged.Before(now.Add(-24 * time.Hour)) {
			tot24 = append(tot24, total)
			l.Merges24h++
			if run.ok && holdsSince > 0 && m.merged >= holdsSince {
				l.HeldOf++
				green := merged.Add(-time.Duration(mt.AfterGreen) * time.Second)
				if mt.Held, err = s.mergeHolds(ctx, m.id, m.head, green, merged); err != nil {
					return nil, nil, err
				}
			}
			if mt.Early {
				l.Early = append(l.Early, m.number)
			}
			timed = append(timed, mt)
		}
		if !merged.Before(now.Add(-doctorTrend)) {
			tot6 = append(tot6, total)
			l.Merges6h++
		}
	}
	if len(merges) > 0 {
		t := msTime(merges[len(merges)-1].merged)
		l.LastMerge = &t
	}
	med := func(xs []float64) int64 {
		if len(xs) == 0 {
			return 0
		}
		return int64(percentile(xs, 50))
	}
	l.PerMerge6h, l.PerMerge24h, l.PerMerge7d = med(tot6), med(tot24), med(tot7)
	l.PerMerge = l.PerMerge24h
	if len(tot24) < 2 {
		l.PerMerge = 0
		if len(tot7) >= doctorWeekMinMerges {
			l.PerMerge = l.PerMerge7d
		}
	}
	l.Steps = medianSteps(timed)
	l.EndedBy, l.HeldAfterGreen = endedByStats(timed), heldStats(timed)
	slices.Reverse(timed)
	slices.Reverse(l.Early)
	l.Merged = timed

	// #nosec G202 -- a fixed column list; values are bound
	prows, err := s.db.R.QueryContext(ctx, `SELECT `+prColsAs("p")+` FROM pull_requests p
		WHERE p.forge_id = ? AND p.repo = ? COLLATE NOCASE AND p.base_ref = ? AND p.armed_at IS NOT NULL AND p.state IN ('open','draft')
		ORDER BY coalesce(p.queued_at, p.armed_at), p.number`, ref.forge, ref.repo, ref.base)
	if err != nil {
		return nil, nil, err
	}
	var prs []*PullRequest
	for prows.Next() {
		p, err := scanPR(prows)
		if err != nil {
			prows.Close()
			return nil, nil, err
		}
		prs = append(prs, p)
	}
	err = prows.Err()
	prows.Close()
	if err != nil {
		return nil, nil, err
	}
	var projectID int64
	if len(prs) > 0 {
		projectID, err = s.attachedProject(ctx, s.db.R, ref.forge, ref.repo)
		if err != nil {
			return nil, nil, err
		}
	}
	var moving []doctorPR
	for _, p := range prs {
		l.Armed++
		b, err := s.activeBabysit(ctx, s.db.R, p.ID)
		if err != nil {
			return nil, nil, err
		}
		if b == nil {
			last, err := s.latestBabysit(ctx, s.db.R, p.ID)
			if err != nil {
				return nil, nil, err
			}
			if last != nil && last.State == BabysitGaveUp && last.EndedAt != nil && now.Sub(*last.EndedAt) < 24*time.Hour {
				lp := linePR(p, last, now)
				lp.Wait = last.EndReason
				l.GaveUp = append(l.GaveUp, lp)
			} else {
				l.Unwatched++
				if last == nil {
					if why := s.armedBabysitMissingWhy(ctx, p, nil, projectID, project); why != "" {
						var waitFor int64
						if p.ArmedAt != nil {
							waitFor = max(0, int64(now.Sub(*p.ArmedAt).Seconds()))
						}
						l.NoBabysitter = append(l.NoBabysitter, CILinePR{
							Number: p.Number, Title: p.Title, URL: p.URL,
							State: "no_babysitter", Wait: why, WaitFor: waitFor,
							Draft: p.State == "draft", CI: p.CIState,
						})
					}
				}
			}
			continue
		}
		if b.State == BabysitNeedsPerson {
			l.NeedsPerson = append(l.NeedsPerson, linePR(p, b, now))
			continue
		}
		if why := s.armedBabysitMissingWhy(ctx, p, b, projectID, project); why != "" {
			lp := linePR(p, b, now)
			lp.Wait = why
			l.NoBabysitter = append(l.NoBabysitter, lp)
		}
		if b.State == BabysitResting {
			l.Resting++
			continue
		}
		if !slices.Contains(queueStates, b.State) {
			continue
		}
		var first int64
		_ = s.db.R.QueryRowContext(ctx, `SELECT coalesce(min(created_at), 0) FROM babysits WHERE pr_id = ?`, p.ID).Scan(&first)
		moving = append(moving, doctorPR{pr: p, b: b, firstStart: msTime(first)})
	}
	l.Moving = len(moving)
	l.positions = make(map[int]int, len(moving))
	var fixerErr error
	if len(moving) > 0 {
		movingPRs := make([]*PullRequest, len(moving))
		byID := make(map[int64]doctorPR, len(moving))
		for i, m := range moving {
			movingPRs[i] = m.pr
			byID[m.pr.ID] = m
		}
		ordered, fErr, ctxErr := s.orderDoctorMoving(ctx, movingPRs)
		if ctxErr != nil {
			return nil, nil, ctxErr
		}
		if fErr != nil {
			s.log.WarnContext(ctx, "ci doctor: order merge line with base fixer", "repo", ref.repo, "base", ref.base, "err", fErr)
			fixerErr = fErr
		}
		for i, p := range ordered {
			l.positions[p.Number] = i + 1
		}
		f := byID[ordered[0].ID]
		lp := linePR(f.pr, f.b, now)
		lp.Position = 1
		lp.Queued = s.queuedRound(ctx, f.b.JobID, now)
		l.Front = &lp
		since := f.firstStart
		if a := f.pr.ArmedAt; a != nil && a.After(since) {
			since = *a
		}
		if l.LastMerge != nil && l.LastMerge.After(since) {
			since = *l.LastMerge
		}
		l.AtFront = int64(now.Sub(since).Seconds())
	}
	l.Drain = int64(l.Moving) * l.PerMerge
	if l.Stacks, err = s.lineStacks(ctx, ref, now.Add(-doctorTrend)); err != nil {
		return nil, nil, err
	}
	stall := max(doctorStallMin, doctorStallTimes*secs(float64(stdcmp.Or(l.PerMerge7d, l.PerMerge))))
	l.StallFrom = int64(stall.Seconds())
	l.Stalled = l.Front != nil && l.AtFront > l.StallFrom
	return l, fixerErr, nil
}

// orderDoctorMoving orders a line's moving pull requests using the canonical
// merge-line order (queueHolder -> red-base fixer -> ci-urgent -> armed_at ->
// number, WP-2867) without outbound forge calls. Holders and queued PRs precede
// unqueued moving PRs so an unqueued PR cannot displace a queued member or
// claim its fixer slot.
//
// On context cancellation, ctxErr is non-nil and ordered is nil. On a
// non-context DB error reading red-base fixer state, ordered still returns the
// lineSort(prs, 0) fallback alongside fixerErr so callers keep the line while
// surfacing the incompleteness in CIDoctor.Missing.
func (s *Service) orderDoctorMoving(ctx context.Context, prs []*PullRequest) (ordered []*PullRequest, fixerErr, ctxErr error) {
	if len(prs) == 0 {
		return nil, nil, nil
	}
	var queuedOrHeld, unqueued []*PullRequest
	for _, p := range prs {
		if queueHolder(p) || p.QueuedAt != nil {
			queuedOrHeld = append(queuedOrHeld, p)
		} else {
			unqueued = append(unqueued, p)
		}
	}
	orderGroup := func(group []*PullRequest, withFixer bool) error {
		if len(group) <= 1 {
			return nil
		}
		lineSort(group, 0)
		if !withFixer {
			return nil
		}
		if _, _, err := s.lineOrderCached(ctx, group, ""); err != nil {
			if ctx.Err() != nil {
				return err
			}
			if fixerErr == nil {
				fixerErr = err
			}
		}
		return nil
	}
	if err := orderGroup(queuedOrHeld, true); err != nil {
		return nil, nil, err
	}
	if err := orderGroup(unqueued, len(queuedOrHeld) == 0); err != nil {
		return nil, nil, err
	}
	ordered = make([]*PullRequest, 0, len(prs))
	ordered = append(ordered, queuedOrHeld...)
	ordered = append(ordered, unqueued...)
	return ordered, fixerErr, nil
}

// doctorLinePositions loads the current moving pull requests for ref from
// SQLite and returns their 1-based canonical positions via orderDoctorMoving.
// Used by doctorCIWork when a line has no precomputed positions (e.g. a
// synthetic CILine) or its moving membership changed after doctorLine ran.
func (s *Service) doctorLinePositions(ctx context.Context, ref lineRef) (positions map[int]int, fixerErr, err error) {
	// #nosec G202 -- a fixed column list; values are bound
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+prColsAs("p")+` FROM pull_requests p
		JOIN babysits b ON b.pr_id = p.id AND b.ended_at IS NULL AND b.state IN (?, ?, ?, ?)
		WHERE p.forge_id = ? AND p.repo = ? COLLATE NOCASE AND p.base_ref = ? AND p.armed_at IS NOT NULL AND p.state IN ('open','draft')
		ORDER BY coalesce(p.queued_at, p.armed_at), p.number`,
		queueStates[0], queueStates[1], queueStates[2], queueStates[3], ref.forge, ref.repo, ref.base)
	if err != nil {
		return nil, nil, err
	}
	var prs []*PullRequest
	for rows.Next() {
		p, scanErr := scanPR(rows)
		if scanErr != nil {
			rows.Close()
			return nil, nil, scanErr
		}
		prs = append(prs, p)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, err
	}
	ordered, fixerErr, ctxErr := s.orderDoctorMoving(ctx, prs)
	if ctxErr != nil {
		return nil, nil, ctxErr
	}
	positions = make(map[int]int, len(ordered))
	for i, p := range ordered {
		positions[p.Number] = i + 1
	}
	return positions, fixerErr, nil
}

// lineStacks counts the merge-queue candidates of a line that started since since.
func (s *Service) lineStacks(ctx context.Context, ref lineRef, since time.Time) (CIStackStats, error) {
	var st CIStackStats
	rows, err := s.db.R.QueryContext(ctx, `SELECT state, ended_at IS NOT NULL, note, run_url, end_reason,
		typeof(reran) = 'integer' AND reran != 0 FROM queue_stacks
		WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND base_ref = ? AND created_at >= ? ORDER BY created_at, id`,
		ref.forge, ref.repo, ref.base, since.UnixMilli())
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var state, note, run, reason string
		// reran: a value that isn't a time (no production path writes one)
		// reads as not re-run instead of failing the doctor (audit 1671.1).
		var ended, reran bool
		if err := rows.Scan(&state, &ended, &note, &run, &reason, &reran); err != nil {
			return st, err
		}
		st.Tried++
		if reran {
			st.Reran++
		}
		count := func(m *map[string]int) {
			if !ended || reason == "" {
				return
			}
			if *m == nil {
				*m = map[string]int{}
			}
			(*m)[reason]++
		}
		count(&st.Reasons)
		switch {
		case state == stackPassed || state == stackReady || state == stackMerged:
			st.Passed++
			if reran && (state != stackMerged || strings.HasPrefix(note, ciLineMergedPrefix)) {
				st.RerunPassed++
			}
		case !ended:
			st.Running++
		case state == stackConflict:
			st.Conflicts++
			st.LastFail, st.LastRun = note, run
		case state == stackCancelled:
			st.Cancelled++
			count(&st.CancelledBy)
		default: // failed, refused
			st.Failed++
			count(&st.FailedBy)
			st.LastFail, st.LastRun = note, run
		}
	}
	if err := rows.Err(); err != nil {
		return st, err
	}
	if until, paused, err := s.lineFallbackUntil(ctx, ref); err != nil {
		s.log.WarnContext(ctx, "read whether a line's candidates are paused", "repo", ref.repo, "base", ref.base, "err", err)
	} else if paused {
		st.PausedUntil = &until
	}
	return st, nil
}

func stacksPausedNote(until, now time.Time) string {
	return fmt.Sprintf("A candidate of this line found no run, no merge of its heads, or was refused its merge, so it builds none for %s (until %s UTC): each pull request is tested on its own branch meanwhile (WP-1659).",
		ShortDuration(until.Sub(now)), until.UTC().Format("15:04"))
}

// stacksFailing: enough of a line's stacks ended on a failure or conflict
// and none passed, so stacking buys it nothing.
func stacksFailing(st CIStackStats) bool {
	return st.Passed == 0 && stacksBad(st) >= doctorStacksFailing
}

// stacksChurning reports when a line's merge-train candidate health targets
// regress (high line_changed/batch_split churn or low candidate pass survival
// with meaningful churn over at least 6 non-external ended candidates;
// WP-2589, 7262.25/7278.1/7319.6). External cancellations (base_red,
// head_moved/head_moved_ahead) are excluded so red-base or author-push episodes
// never emit false-positive "0% line_changed/batch_split" churning warnings.
func stacksChurning(st CIStackStats) (lineChanged, batchSplit, ended int, ok bool) {
	ended = st.Passed + st.Failed + st.Conflicts + st.Cancelled
	external := st.Reasons[endBaseRed] + st.Reasons[endHeadMoved] + st.Reasons[endHeadMovedAhead]
	denom := ended - external
	if denom < 6 {
		return 0, 0, ended, false
	}
	lineChanged = st.Reasons[endLineChanged] + st.Reasons[endHeadAddedAhead] + st.Reasons[endHeadLeftLine] + st.Reasons[endReordered]
	batchSplit = st.Reasons[endBatchSplit]
	churn := lineChanged + batchSplit
	if churn == 0 {
		return 0, 0, ended, false
	}
	if churn*2 >= denom || (churn*4 >= denom && st.Passed*4 < denom) {
		return lineChanged, batchSplit, ended, true
	}
	return lineChanged, batchSplit, ended, false
}

// baseRedSays counts a line's candidates that ended base_red.
func baseRedSays(n int, base string) string {
	return fmt.Sprintf("%d candidate%s started in the last %s ended because %s was red, a full run each",
		n, plural(n), ShortDuration(doctorTrend), base)
}

// stacksBad is what stacksFailing counts: the candidates that failed or
// conflicted. The cancelled ones had no verdict on their heads.
func stacksBad(st CIStackStats) int { return st.Failed + st.Conflicts }

// stacksFailingSays is the stacks_failing title's and the bottleneck
// evidence's count, in one place so both say what the trigger counts.
func stacksFailingSays(st CIStackStats) string {
	return fmt.Sprintf("%d candidates failed or conflicted and none passed in the last %s: %s",
		stacksBad(st), ShortDuration(doctorTrend), StackFates(st))
}

// mergeHolds is what held a merge between green and its merge: each hold
// on its merged head, the time it overlapped that span (merge_holds).
func (s *Service) mergeHolds(ctx context.Context, prID int64, head string, green, merged time.Time) ([]CIHold, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT what, first_at, coalesce(cleared_at, ?) FROM merge_holds
		WHERE pr_id = ? AND head_sha = ? AND first_at < ? AND coalesce(cleared_at, ?) > ?`,
		merged.UnixMilli(), prID, head, merged.UnixMilli(), merged.UnixMilli(), green.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	by := map[string]int64{}
	for rows.Next() {
		var what string
		var from, to int64
		if err := rows.Scan(&what, &from, &to); err != nil {
			return nil, err
		}
		from, to = max(from, green.UnixMilli()), min(to, merged.UnixMilli())
		if to > from {
			by[what] += (to - from) / 1000
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []CIHold
	for what, sec := range by {
		if sec > 0 {
			out = append(out, CIHold{What: what, Seconds: sec})
		}
	}
	slices.SortFunc(out, func(x, y CIHold) int {
		return stdcmp.Or(stdcmp.Compare(y.Seconds, x.Seconds), strings.Compare(x.What, y.What))
	})
	return out, nil
}

// endedByStats are the jobs a line's full runs ended on, most often first.
func endedByStats(ms []CIMergeTiming) []CILineJob {
	took := map[string][]float64{}
	for _, m := range ms {
		if m.Known && m.EndedBy != "" {
			took[m.EndedBy] = append(took[m.EndedBy], float64(m.EndedByTook))
		}
	}
	var out []CILineJob
	for name, xs := range took {
		out = append(out, CILineJob{Name: name, Merges: len(xs), P50: int64(percentile(xs, 50))})
	}
	slices.SortFunc(out, func(x, y CILineJob) int {
		return stdcmp.Or(stdcmp.Compare(y.Merges, x.Merges), stdcmp.Compare(y.P50, x.P50), strings.Compare(x.Name, y.Name))
	})
	return out
}

// heldStats is what held a line's merges after green, most time first.
func heldStats(ms []CIMergeTiming) []CIHoldStat {
	secs := map[string][]float64{}
	for _, m := range ms {
		for _, h := range m.Held {
			secs[h.What] = append(secs[h.What], float64(h.Seconds))
		}
	}
	var out []CIHoldStat
	total := map[string]float64{}
	for what, xs := range secs {
		out = append(out, CIHoldStat{What: what, Merges: len(xs), P50: int64(percentile(xs, 50))})
		for _, x := range xs {
			total[what] += x
		}
	}
	slices.SortFunc(out, func(x, y CIHoldStat) int {
		return stdcmp.Or(stdcmp.Compare(total[y.What], total[x.What]), strings.Compare(x.What, y.What))
	})
	return out
}

func linePR(p *PullRequest, b *Babysit, now time.Time) CILinePR {
	lp := CILinePR{Number: p.Number, Title: p.Title, URL: p.URL, CI: p.CIState, Draft: p.State == "draft", Ready: queueHolder(p)}
	if b != nil {
		lp.State, lp.Wait, lp.Round = b.State, b.Wait, b.Round
		lp.WaitFor = int64(now.Sub(b.WaitSince).Seconds())
	}
	return lp
}

// ciFullRun is a head's full-tier CI run, as the board's history has it.
type ciFullRun struct {
	ok                  bool
	trigger, start, end time.Time
	reruns              int
	last                string
	lastTook            int64
	passed              bool
}

// isQueuePushRun reports whether task t belongs to a merge-queue candidate
// push run (wp-queue/* branch). On draft-first repos these push runs carry
// the actual full-tier CI validation for merged PRs.
func isQueuePushRun(h *ciHistory, t ActionTask) bool {
	if t.Event != "push" {
		return false
	}
	if b := strings.TrimPrefix(t.Branch, "refs/heads/"); strings.HasPrefix(b, stackPrefix) {
		return true
	}
	if h == nil {
		return false
	}
	r, ok := h.runs[t.RunNumber]
	if !ok {
		return false
	}
	ref := strings.TrimPrefix(r.PrettyRef, "refs/heads/")
	return strings.HasPrefix(ref, stackPrefix)
}

// mergedCandidateSHAs returns recent merged merge-queue candidate commit SHAs
// keyed by pull request ID (newest first), so fullRunForMerge can time the
// actual wp-queue/* full CI run on draft-first repos instead of only the tiny
// post-ready `current` pull_request job.
func (s *Service) mergedCandidateSHAs(ctx context.Context, ref lineRef, since time.Time) map[int64][]string {
	out := map[int64][]string{}
	rows, err := s.db.R.QueryContext(ctx, `SELECT heads, commit_sha FROM queue_stacks
		WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND base_ref = ? AND state = ? AND note LIKE ? AND commit_sha != '' AND ended_at >= ?
		ORDER BY ended_at DESC, id DESC`,
		ref.forge, ref.repo, ref.base, stackMerged, ciLineMergedPrefix+"%", since.UnixMilli())
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read merged merge-queue candidate SHAs", "repo", ref.repo, "base", ref.base, "err", err)
		}
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var raw, sha string
		if rows.Scan(&raw, &sha) != nil || sha == "" {
			continue
		}
		var heads []stackHead
		if json.Unmarshal([]byte(raw), &heads) != nil {
			continue
		}
		for _, h := range heads {
			if h.PRID != 0 {
				out[h.PRID] = append(out[h.PRID], sha)
			}
		}
	}
	return out
}

// fullRunForMerge finds the full-tier CI run for a merged pull request: on
// draft-first repos that merged on a wp-queue/* candidate, it prefers the
// candidate's full-tier push run over the post-ready pull_request stub; else
// it falls back to fullRunOf(h, sha).
func fullRunForMerge(h *ciHistory, sha string, candSHAs []string) ciFullRun {
	for _, csha := range candSHAs {
		if r := queuePushFullRunOf(h, csha); r.ok {
			return r
		}
	}
	return fullRunOf(h, sha)
}

// queuePushFullRunOf finds the full-tier CI run of a wp-queue/* merge-queue
// candidate push commit (Audit #7340.19).
func queuePushFullRunOf(h *ciHistory, sha string) ciFullRun {
	return scanFullRun(h, sha, func(t ActionTask) bool {
		return isQueuePushRun(h, t)
	})
}

// fullRunOf finds the full-tier run of a pull request's head: its jobs'
// first start and last end, when it was made, how many jobs ran again, the
// job it ended on and whether it passed.
func fullRunOf(h *ciHistory, sha string) ciFullRun {
	return scanFullRun(h, sha, func(t ActionTask) bool {
		return t.Event != "push"
	})
}

func scanFullRun(h *ciHistory, sha string, accept func(ActionTask) bool) ciFullRun {
	var r ciFullRun
	if h == nil || sha == "" {
		return r
	}
	runs := map[int64]bool{}
	tries := map[string]int{}
	latest := map[string]ActionTask{}
	for _, t := range h.tasks {
		if !strings.EqualFold(t.SHA, sha) || !accept(t) || h.tierOf(t) == ciDraftTier || !validTime(t.Started) || ciPending(t.Status) {
			continue
		}
		runs[t.RunNumber] = true
		k := t.WorkflowID + "\x00" + t.Name
		tries[k]++
		if l, ok := latest[k]; !ok || t.Started.After(l.Started) {
			latest[k] = t
		}
		if !r.ok || t.Started.Before(r.start) {
			r.start = t.Started
		}
		if !r.ok || t.Updated.After(r.end) {
			r.end = t.Updated
			r.last, r.lastTook = t.Name, int64(t.Updated.Sub(t.Started).Seconds())
		}
		r.ok = true
	}
	if !r.ok {
		return r
	}
	r.passed = true
	for _, t := range latest {
		if t.Status != "success" && t.Status != "skipped" {
			r.passed = false
		}
	}
	r.trigger = r.start
	for n := range runs {
		if run, ok := h.runs[n]; ok && validTime(run.Created) && run.Created.Before(r.trigger) {
			r.trigger = run.Created
		}
	}
	for _, n := range tries {
		r.reruns += n - 1
	}
	return r
}

// mergeSteps splits from→merged at the head's arrival and its full run.
// Each point is clamped to the one before, so steps never go negative (a
// head tested before its turn costs its turn nothing).
func mergeSteps(from, headAt time.Time, run ciFullRun, merged time.Time) CIMergeSteps {
	clamp := func(t, lo time.Time) time.Time {
		if t.Before(lo) {
			return lo
		}
		return t
	}
	sec := func(a, b time.Time) int64 { return int64(b.Sub(a).Seconds()) }
	merged = clamp(merged, from)
	st := CIMergeSteps{N: 1, Total: sec(from, merged)}
	if !run.ok {
		return st
	}
	t1 := clamp(headAt, from)
	t2 := clamp(run.trigger, t1)
	t3 := clamp(run.start, t2)
	t4 := clamp(run.end, t3)
	for _, t := range []*time.Time{&t1, &t2, &t3, &t4} {
		if t.After(merged) {
			*t = merged
		}
	}
	st.Update, st.BeforeFull, st.RunnerWait, st.FullRun, st.AfterGreen = sec(from, t1), sec(t1, t2), sec(t2, t3), sec(t3, t4), sec(t4, merged)
	return st
}

// medianSteps is each step's median over the merges whose full run is known.
func medianSteps(ms []CIMergeTiming) CIMergeSteps {
	var u, bf, rw, fr, ag, tot []float64
	for _, m := range ms {
		if !m.Known {
			continue
		}
		u, bf, rw = append(u, float64(m.Update)), append(bf, float64(m.BeforeFull)), append(rw, float64(m.RunnerWait))
		fr, ag, tot = append(fr, float64(m.FullRun)), append(ag, float64(m.AfterGreen)), append(tot, float64(m.Total))
	}
	if len(tot) == 0 {
		return CIMergeSteps{}
	}
	p := func(xs []float64) int64 { return int64(percentile(xs, 50)) }
	return CIMergeSteps{N: len(tot), Update: p(u), BeforeFull: p(bf), RunnerWait: p(rw), FullRun: p(fr), AfterGreen: p(ag), Total: p(tot)}
}

// biggestStep is the step that costs a merge most, and its seconds.
func biggestStep(st CIMergeSteps) (string, int64) {
	best, at := "", int64(-1)
	for _, c := range []struct {
		name string
		v    int64
	}{{StepUpdate, st.Update}, {StepBeforeFull, st.BeforeFull}, {StepRunnerWait, st.RunnerWait}, {StepFullRun, st.FullRun}, {StepAfterGreen, st.AfterGreen}} {
		if c.v > at {
			best, at = c.name, c.v
		}
	}
	return best, at
}

// StepWords names a merge step for people.
func StepWords(step string) string {
	switch step {
	case StepUpdate:
		return "bringing the front up to date and its rounds"
	case StepBeforeFull:
		return "waiting for the full run to start (draft tier, marking it ready)"
	case StepRunnerWait:
		return "the full run waiting for a runner"
	case StepFullRun:
		return "the full run"
	case StepAfterGreen:
		return "the review gate and merge after green"
	}
	return step
}

// selfStoppedJobs are the jobs the forge calls cancelled whose own log
// shows a step failed first: the job failed and stopped its run (WP-424),
// as Waypoint read them on heads seen since then, or on the kept jobs that
// ended since then (WP-513). Keyed by selfStoppedKey.
func (s *Service) selfStoppedJobs(ctx context.Context, since time.Time) map[string]bool {
	out, err := s.selfStoppedJobsErr(ctx, since)
	if err != nil {
		s.log.WarnContext(ctx, "ci doctor: self-stopped jobs", "err", err)
	}
	return out
}

func (s *Service) selfStoppedJobsErr(ctx context.Context, since time.Time) (map[string]bool, error) {
	out := map[string]bool{}
	s.stepFailedJobs(ctx, since, out)
	rows, err := s.db.R.QueryContext(ctx, `SELECT h.forge_id, h.repo, h.sha, c.name FROM ci_checks c JOIN ci_heads h ON h.id = c.head_id
		WHERE c.description = ? AND h.seen_at >= ?`, failedThenStopped, since.UnixMilli())
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var forge int64
		var repo, sha, name string
		if rows.Scan(&forge, &repo, &sha, &name) == nil {
			out[selfStoppedKey(forge, repo, sha, checkJobName(name))] = true
		}
	}
	return out, rows.Err()
}

// conflictedStacksErr are the stack run commits of the window whose heads
// didn't merge onto the ones before them (WP-535), by stackConflictKey.
func (s *Service) conflictedStacksErr(ctx context.Context, since time.Time) (map[string]bool, error) {
	out := map[string]bool{}
	rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT forge_id, repo, commit_sha FROM queue_stacks WHERE state = ? AND commit_sha != '' AND created_at >= ?`, stackConflict, since.UnixMilli())
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var forge int64
		var repo, sha string
		if rows.Scan(&forge, &repo, &sha) == nil {
			out[stackConflictKey(forge, repo, sha)] = true
		}
	}
	return out, rows.Err()
}

// commitHeads lists, by stackConflictKey, the pull requests whose heads
// each commit of the window runs (WP-586): a pull request's heads (the one
// it has, and those its events name), and a merge queue stack's or batch's
// heads, front first.
func (s *Service) commitHeads(ctx context.Context, since time.Time) map[string][]int {
	out, err := s.commitHeadsErr(ctx, since)
	if err != nil {
		s.log.WarnContext(ctx, "ci doctor: commit heads", "err", err)
	}
	return out
}

func (s *Service) commitHeadsErr(ctx context.Context, since time.Time) (map[string][]int, error) {
	out := map[string][]int{}
	add := func(forge int64, repo, sha string, n int) {
		if sha == "" || n <= 0 {
			return
		}
		k := stackConflictKey(forge, repo, sha)
		if !slices.Contains(out[k], n) {
			out[k] = append(out[k], n)
		}
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT forge_id, repo, commit_sha, heads FROM queue_stacks WHERE commit_sha != '' AND created_at >= ?`, since.UnixMilli())
	if err != nil {
		s.log.WarnContext(ctx, "ci doctor: stack heads", "err", err)
		return out, err
	}
	for rows.Next() {
		var forge int64
		var repo, sha, raw string
		var heads []stackHead
		if rows.Scan(&forge, &repo, &sha, &raw) == nil && json.Unmarshal([]byte(raw), &heads) == nil {
			for _, h := range heads {
				add(forge, repo, sha, h.Number)
			}
		}
	}
	rowsErr := rows.Err()
	rows.Close()
	rows, err = s.db.R.QueryContext(ctx, `SELECT p.forge_id, p.repo, p.number, p.head_sha FROM pull_requests p
		WHERE p.head_sha != '' AND (p.state IN ('open', 'draft') OR p.updated_at >= ?)
		UNION SELECT p.forge_id, p.repo, p.number, e.sha FROM pull_requests p JOIN pr_events e ON e.pr_id = p.id
		WHERE e.sha != '' AND e.created_at >= ? AND (p.state IN ('open', 'draft') OR p.updated_at >= ?)`,
		since.UnixMilli(), since.UnixMilli(), since.UnixMilli())
	if err != nil {
		s.log.WarnContext(ctx, "ci doctor: pull request heads", "err", err)
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var forge int64
		var repo, sha string
		var n int
		if rows.Scan(&forge, &repo, &n, &sha) == nil {
			add(forge, repo, sha, n)
		}
	}
	if rowsErr != nil {
		return out, rowsErr
	}
	return out, rows.Err()
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

const (
	// doctorTestReads bounds the job logs one doctor call reads from the forge
	// when a job has no stored test evidence.
	doctorTestReads = 4
	// doctorRepeatTestMin is how many failing runs within the doctor window a
	// test must appear in before unreliable_job names it from stored evidence
	// (WP-2256).
	doctorRepeatTestMin = 3
	// doctorRepeatTestsShown bounds how many repeat-failing tests are listed in
	// repeatTestsDetail.
	doctorRepeatTestsShown = 3
	// doctorTestIssueLookups bounds how many top repeat-failing tests per job
	// are checked for open tracking issues in the repo's owning project.
	doctorTestIssueLookups = 3
)

// jobLogReader reads the jobs of a run and a job's log.
type jobLogReader interface {
	forgeRunJobs
	ActionJobLog(ctx context.Context, f *Forge, repo string, jobID int64) (string, error)
}

// doctorTests names the failing tests of the unreliable jobs, and of those
// failing only with one pull request: from stored test evidence when the job
// has any (WP-2256), falling back to the latest own failure's log otherwise
// (WP-586).
func (s *Service) doctorTests(ctx context.Context, actor *Actor, d *CIDoctor, hist map[string]*ciRepoData) error {
	var cl jobLogReader
	if r, ok := s.Forges.(jobLogReader); ok {
		cl = r
	}
	return s.readDoctorTests(ctx, actor, cl, d, hist)
}

type doctorTaskKey struct {
	forge int64
	task  int64
}

type doctorRepoEvidence struct {
	forgeID          int64
	ev               *ciRepoTestEvidence
	taskJob          map[int64]string
	jobsWithEvidence map[string]bool
	// keptFails are the window's failed tasks the forge no longer lists,
	// read from ci_jobs (as the board's kept jobs are): the board counts them
	// in a job's Failure, but fatesOf, which reads only the listed tasks,
	// can't put them in ownFailTasks.
	keptFails  map[int64]bool
	projectID  int64
	projectKey string
	issueCache map[string]string
}

func (s *Service) readDoctorTests(ctx context.Context, actor *Actor, cl jobLogReader, d *CIDoctor, hist map[string]*ciRepoData) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	now := d.GeneratedAt
	if now.IsZero() && s.k != nil {
		now = s.now()
	}
	since := now.Add(-ciHistoryWindow)
	c := &s.ciBoard
	reads := 0
	readers := map[string]*runJobs{}
	repoEv := map[string]*doctorRepoEvidence{}
	var errs []error
	for i := range d.Jobs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		j := &d.Jobs[i]
		if !j.Unreliable && j.OnePR == 0 {
			continue
		}
		lf := j.lastFail
		fids := jobForgeIDs(j)
		if !now.IsZero() && s.db != nil && s.db.R != nil && len(fids) > 0 {
			var res []*doctorRepoEvidence
			var jk string
			var hasEvidence, lfHasFails bool
			for _, fid := range fids {
				rk := ciRepoKey(fid, j.Repo)
				r := hist[rk]
				if r == nil || r.ref.forge == nil {
					continue
				}
				re, loaded := repoEv[rk]
				if !loaded {
					var err error
					re, err = s.loadDoctorRepoEvidence(ctx, actor, r, since, d.Jobs)
					if err != nil {
						errs = append(errs, fmt.Errorf("%s: %w", r.ref.repo, err))
					}
					repoEv[rk] = re
				}
				if re == nil {
					continue
				}
				jk = ciJobKey(r.ref.repo, j.Workflow, j.Name)
				if re.jobsWithEvidence[jk] {
					hasEvidence = true
				}
				// Only a stored failing row says what the latest failure
				// was: a task with passing rows alone (partial recording, a
				// timeout after some tests passed) still needs its log.
				if lf.task != 0 && lf.forge == fid && re.ev.failTasks[lf.task] {
					lfHasFails = true
				}
				res = append(res, re)
			}
			// For OnePR jobs, use stored evidence only when the latest own
			// failure itself has stored failing rows (otherwise fall through
			// to read its log, preserving WP-586). For unreliable jobs, use
			// stored evidence across the window whenever the job has any.
			useEvidence := hasEvidence
			if j.OnePR > 0 {
				useEvidence = lfHasFails
			}
			if useEvidence {
				minFails := doctorRepeatTestMin
				if j.OnePR > 0 {
					minFails = 1
				}
				rep := doctorRepeatTests(res, j, jk, minFails)
				if len(rep) > 0 {
					j.Tests = doctorTestLabels(rep)
					if j.Unreliable && j.OnePR == 0 {
						// Use open-issue hints only when one owning project is
						// unambiguous across the job's forge(s).
						var projRE *doctorRepoEvidence
						for _, re := range res {
							if re.projectID != 0 {
								if projRE == nil {
									projRE = re
								} else if projRE.projectID != re.projectID {
									projRE = nil
									break
								}
							}
						}
						if projRE != nil {
							j.Project = projRE.projectKey
							if actor != nil {
								for k := 0; k < len(rep) && k < doctorTestIssueLookups; k++ {
									if ctx.Err() != nil {
										break
									}
									name := rep[k].Name
									if issue, cached := projRE.issueCache[name]; cached {
										rep[k].Issue = issue
										rep[k].IssueChecked = true
										continue
									}
									issue, ok := s.doctorTestOpenIssue(ctx, actor, projRE.projectID, name)
									if ok {
										projRE.issueCache[name] = issue
										rep[k].Issue = issue
										rep[k].IssueChecked = true
									}
								}
							}
						}
						j.RepeatTests = rep
					}
					continue
				}
				// Stored failing rows already cover the latest failing task
				// (so < 3 filtering is authoritative); skip raw log fallback.
				if lfHasFails {
					continue
				}
			}
		}
		if cl == nil || lf.task == 0 || lf.forge == 0 {
			continue
		}
		lfk := ciRepoKey(lf.forge, j.Repo)
		lr := hist[lfk]
		if lr == nil || lr.ref.forge == nil || lr.ref.forge.token == "" {
			continue
		}
		key := fmt.Sprintf("%s|%d", lfk, lf.task)
		c.mu.Lock()
		tests, known := c.tests[key]
		c.mu.Unlock()
		if known {
			j.Tests = tests
			continue
		}
		if reads >= doctorTestReads {
			continue
		}
		reads++
		if readers[lfk] == nil {
			readers[lfk] = newRunJobs(cl, lr.ref.forge, lr.ref.repo)
		}
		aj, found, err := readers[lfk].job(ctx, lf.run, lf.task, j.Name)
		if err != nil {
			continue
		}
		if found {
			log, err := cl.ActionJobLog(ctx, lr.ref.forge, lr.ref.repo, aj.ID)
			if err != nil {
				continue
			}
			tests = failingTests(cleanLog(log))
		}
		c.mu.Lock()
		if c.tests == nil || len(c.tests) >= 500 {
			c.tests = map[string][]string{}
		}
		c.tests[key] = tests
		c.mu.Unlock()
		j.Tests = tests
	}
	return errors.Join(errs...)
}

func jobForgeIDs(j *CIDoctorJob) []int64 {
	if len(j.forgeIDs) > 0 {
		if j.lastFail.forge != 0 && !slices.Contains(j.forgeIDs, j.lastFail.forge) {
			out := append(slices.Clone(j.forgeIDs), j.lastFail.forge)
			slices.Sort(out)
			return out
		}
		return j.forgeIDs
	}
	if j.lastFail.forge != 0 {
		return []int64{j.lastFail.forge}
	}
	return nil
}

func (s *Service) loadDoctorRepoEvidence(ctx context.Context, actor *Actor, r *ciRepoData, since time.Time, jobs []CIDoctorJob) (*doctorRepoEvidence, error) {
	ev, err := s.ciRepoEvidence(ctx, r.ref, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	re := &doctorRepoEvidence{
		forgeID:          r.ref.forge.ID,
		ev:               ev,
		taskJob:          map[int64]string{},
		jobsWithEvidence: map[string]bool{},
		keptFails:        map[int64]bool{},
		issueCache:       map[string]string{},
	}
	if r.hist != nil {
		for _, t := range r.hist.tasks {
			re.taskJob[t.ID] = ciJobKey(r.ref.repo, t.WorkflowID, t.Name)
		}
		for _, k := range r.hist.kept {
			if re.taskJob[k.ID] == "" {
				re.taskJob[k.ID] = ciJobKey(r.ref.repo, k.WorkflowID, k.Name)
			}
		}
	}
	// Seed task-to-job entries from every doctor job of this repo up front so
	// per-job evidence attribution never depends on job iteration order.
	for i := range jobs {
		j := &jobs[i]
		if !strings.EqualFold(j.Repo, r.ref.repo) || !slices.Contains(jobForgeIDs(j), r.ref.forge.ID) {
			continue
		}
		jk := ciJobKey(r.ref.repo, j.Workflow, j.Name)
		if j.lastFail.task != 0 && j.lastFail.forge == r.ref.forge.ID && re.taskJob[j.lastFail.task] == "" {
			re.taskJob[j.lastFail.task] = jk
		}
		for tk := range j.ownFailTasks {
			if tk.forge == r.ref.forge.ID && re.taskJob[tk.task] == "" {
				re.taskJob[tk.task] = jk
			}
		}
	}
	var readErr error
	if len(ev.tasks) > 0 {
		var listed map[int64]bool
		if r.hist != nil {
			listed = make(map[int64]bool, len(r.hist.tasks))
			for _, t := range r.hist.tasks {
				listed[t.ID] = true
			}
		}
		rows, err := s.db.R.QueryContext(ctx, `SELECT task_id, workflow, name, status FROM ci_jobs
			WHERE forge_id = ? AND repo = ? AND started_at >= ? AND ended_at >= ?`,
			r.ref.forge.ID, r.ref.repo, since.Add(-ciTaskLongest).UnixMilli(), since.UnixMilli())
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var taskID int64
			var workflow, name, status string
			if err := rows.Scan(&taskID, &workflow, &name, &status); err != nil {
				rows.Close()
				return nil, err
			}
			if re.taskJob[taskID] == "" {
				re.taskJob[taskID] = ciJobKey(r.ref.repo, workflow, name)
			}
			if status == "failure" && !listed[taskID] {
				re.keptFails[taskID] = true
			}
		}
		rowsErr := rows.Err()
		rows.Close()
		if rowsErr != nil {
			return nil, rowsErr
		}
		for taskID := range ev.tasks {
			if k := re.taskJob[taskID]; k != "" {
				re.jobsWithEvidence[k] = true
			}
		}
		// Resolve the first attached project the actor can view (ordered by
		// project_id, matching CIDoctor's visibleIn) so open-issue hints stay
		// scoped to one owning project without cross-project lookup noise.
		if actor != nil {
			pids, err := s.projectsOfRepo(ctx, r.ref.forge.ID, r.ref.repo)
			if err != nil {
				readErr = err
			} else {
				for _, pid := range pids {
					err := s.requireProjectRole(ctx, s.db.R, actor, pid, RoleViewer)
					if err != nil {
						if !kernel.MissingOrDenied(err) && readErr == nil {
							readErr = err
						}
						continue
					}
					p, err := s.projectByID(ctx, s.db.R, pid)
					if err != nil {
						if !kernel.MissingOrDenied(err) && readErr == nil {
							readErr = err
						}
						continue
					}
					re.projectID, re.projectKey = pid, p.Key
					break
				}
			}
		}
	}
	return re, readErr
}

// doctorRepeatTests aggregates failing test runs for jobKey from stored
// evidence across the job's forge(s), filtering to tests with at least
// minFails distinct failing runs and sorting by failure frequency descending.
// Only the job's own failures are counted, the runs its Failure counts:
// fatesOf's ownFailTasks, or a failure the forge no longer lists that is
// mapped to jobKey (unmapped tasks are never guessed). A passing, cancelled
// or not-own task (conflicted stack, failed-after) that stored failing rows
// (a test rerun that passed, a run stopped after a test failed) is not one
// of the job's failing runs. OnePR jobs count only the pull request's
// latest own failure (lastFail), the run whose log WP-586 names: earlier own
// failures may be of tests the pull request has since fixed.
// readDoctorTests calls it for OnePR jobs only once lastFail has stored
// failing rows.
func doctorRepeatTests(res []*doctorRepoEvidence, j *CIDoctorJob, jobKey string, minFails int) []CIDoctorTest {
	if len(res) == 0 {
		return nil
	}
	onePROnly := j.OnePR > 0
	var allowTasks map[doctorTaskKey]bool
	if onePROnly {
		if j.lastFail.task == 0 || j.lastFail.forge == 0 {
			return nil
		}
		allowTasks = map[doctorTaskKey]bool{{forge: j.lastFail.forge, task: j.lastFail.task}: true}
	}
	counts := map[testKey]map[doctorTaskKey]bool{}
	for _, re := range res {
		if re == nil || re.ev == nil {
			continue
		}
		for _, f := range re.ev.fails {
			tk := doctorTaskKey{forge: re.forgeID, task: f.taskID}
			if onePROnly {
				if !allowTasks[tk] {
					continue
				}
			} else if !j.ownFailTasks[tk] && (!re.keptFails[f.taskID] || re.taskJob[f.taskID] != jobKey || j.notOwnTasks[tk]) {
				continue
			}
			k := testKey{pkg: f.pkg, name: f.name}
			if counts[k] == nil {
				counts[k] = map[doctorTaskKey]bool{}
			}
			counts[k][tk] = true
		}
	}
	var out []CIDoctorTest
	for k, tasks := range counts {
		if len(tasks) >= minFails {
			out = append(out, CIDoctorTest{Package: k.pkg, Name: k.name, Fails: len(tasks)})
		}
	}
	slices.SortFunc(out, func(a, b CIDoctorTest) int {
		return stdcmp.Or(stdcmp.Compare(b.Fails, a.Fails), stdcmp.Compare(a.Name, b.Name), stdcmp.Compare(a.Package, b.Package))
	})
	return out
}

// doctorTestLabels formats each repeat-failing test's display label, adding
// the package prefix only when two entries share the same test name so title
// and detail always list the same items and "and N more" count.
func doctorTestLabels(tests []CIDoctorTest) []string {
	nameCount := make(map[string]int, len(tests))
	for _, t := range tests {
		nameCount[t.Name]++
	}
	labels := make([]string, len(tests))
	for i, t := range tests {
		if nameCount[t.Name] > 1 && t.Package != "" {
			labels[i] = t.Package + ": " + t.Name
		} else {
			labels[i] = t.Name
		}
	}
	return labels
}

const doctorTestOpenIssueLimit = 200

const doctorTestOpenIssueSQL = `SELECT i.id, p.key || '-' || i.number, i.title, i.description
	FROM issues i
	JOIN projects p ON p.id = i.project_id
	WHERE i.project_id = ?
	  AND i.status_id IN (SELECT id FROM statuses WHERE project_id = ? AND category NOT IN ('done', 'canceled'))
	  AND (? = 0 OR i.draft = 0)
	  AND (instr(i.title, ?) > 0 OR instr(i.description, ?) > 0)
	ORDER BY (instr(i.title, ?) > 0) DESC, i.id DESC
	LIMIT 201`

// doctorTestOpenIssue returns the key of a visible open issue in projectID
// mentioning testName (title match preferred) and whether the check completed
// cleanly. Non-blocking: any lookup error or truncated scan returns ("", false)
// so callers do not render an unestablished negative hint.
func (s *Service) doctorTestOpenIssue(ctx context.Context, actor *Actor, projectID int64, testName string) (string, bool) {
	if projectID == 0 || actor == nil || testName == "" {
		return "", false
	}
	hideDrafts := 0
	if actor.HidesDrafts() {
		hideDrafts = 1
	}
	rows, err := s.db.R.QueryContext(ctx, doctorTestOpenIssueSQL, projectID, projectID, hideDrafts, testName, testName, testName)
	if err != nil {
		return "", false
	}
	type candidate struct {
		id      int64
		key     string
		inTitle bool
	}
	var cands []candidate
	scanned := 0
	truncated := false
	for rows.Next() {
		scanned++
		if scanned > doctorTestOpenIssueLimit {
			truncated = true
			break
		}
		var id int64
		var key, title, desc string
		if err := rows.Scan(&id, &key, &title, &desc); err != nil {
			rows.Close()
			return "", false
		}
		if mentionsTestName(title, testName) {
			cands = append(cands, candidate{id: id, key: key, inTitle: true})
		} else if mentionsTestName(desc, testName) {
			cands = append(cands, candidate{id: id, key: key})
		}
	}
	rowsErr := rows.Err()
	rows.Close()
	if rowsErr != nil {
		return "", false
	}
	var descMatch string
	for _, c := range cands {
		if ctx.Err() != nil {
			return "", false
		}
		role, err := s.issueRole(ctx, s.db.R, actor, &Issue{ID: c.id, ProjectID: projectID})
		if err != nil {
			return "", false
		}
		if role == RoleNone {
			continue
		}
		if c.inTitle {
			return c.key, true
		}
		if descMatch == "" {
			descMatch = c.key
		}
	}
	if ctx.Err() != nil {
		return "", false
	}
	if descMatch == "" && truncated {
		return "", false
	}
	return descMatch, true
}

// mentionsTestName reports whether text contains name as a standalone Go
// identifier (not embedded inside a longer identifier like TestFooBar or
// ÉTestFoo).
func mentionsTestName(text, name string) bool {
	if name == "" || text == "" {
		return false
	}
	isIdent := func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
	}
	for off := 0; off < len(text); {
		i := strings.Index(text[off:], name)
		if i < 0 {
			return false
		}
		start := off + i
		end := start + len(name)
		leftOK := true
		if start > 0 {
			r, _ := utf8.DecodeLastRuneInString(text[:start])
			leftOK = !isIdent(r)
		}
		rightOK := true
		if end < len(text) {
			r, _ := utf8.DecodeRuneInString(text[end:])
			rightOK = !isIdent(r)
		}
		if leftOK && rightOK {
			return true
		}
		off = start + 1
	}
	return false
}

func selfStoppedKey(forge int64, repo, sha, job string) string {
	return strings.ToLower(fmt.Sprintf("%d|%s|%s|%s", forge, repo, sha, job))
}

// jobFates sorts a repo's cancelled tasks of the last day as the board
// counts them (finished, not skipped, ended since then): those that failed
// themselves and stopped their run, and those another job's failure in
// their run stopped, with that job.
//
// Of its failures, it also sorts out those that came after another job of
// their run failed (an aggregate of shards: not its own) and those of stack
// runs whose heads didn't merge (conflicts); of its cancels, those of stack
// runs the merge queue dropped. And how many of its newest finished runs
// passed in a row, and whether it passes again after failing; the pull
// request whose head every own failure ran with, if one did; and its latest
// own failure.
type jobFates struct {
	selfStopped map[string]int
	stopped     map[string]int
	stoppedBy   map[string]map[string]int
	after       map[string]int
	afterBy     map[string]map[string]int
	queue       map[string]int
	conflicts   map[string]int
	conflictsC  map[string]int
	streak      map[string]int
	recovered   map[string]bool
	onePR       map[string]int
	lastFail    map[string]failRef
	forges      map[string][]int64
	notOwn      map[string]map[doctorTaskKey]bool
	ownFails    map[string]map[doctorTaskKey]bool
}

// failRef is a job's own failure in one run: the task, to read its log.
type failRef struct {
	forge   int64
	run     int64
	task    int64
	at      time.Time
	stopped bool
}

// better: r is a better pick than o for the run whose log names the
// failure: a job the forge calls failed before one it calls cancelled,
// then the newer.
func (r failRef) better(o failRef) bool {
	if o.task == 0 {
		return true
	}
	if r.stopped != o.stopped {
		return !r.stopped
	}
	return r.at.After(o.at)
}

func newJobFates() jobFates {
	return jobFates{selfStopped: map[string]int{}, stopped: map[string]int{}, stoppedBy: map[string]map[string]int{},
		after: map[string]int{}, afterBy: map[string]map[string]int{}, queue: map[string]int{}, conflicts: map[string]int{}, conflictsC: map[string]int{},
		streak: map[string]int{}, recovered: map[string]bool{}, onePR: map[string]int{}, lastFail: map[string]failRef{},
		forges: map[string][]int64{}, notOwn: map[string]map[doctorTaskKey]bool{}, ownFails: map[string]map[doctorTaskKey]bool{}}
}

func (f jobFates) add(o jobFates) {
	maps.Copy(f.selfStopped, o.selfStopped)
	maps.Copy(f.stopped, o.stopped)
	maps.Copy(f.stoppedBy, o.stoppedBy)
	maps.Copy(f.after, o.after)
	maps.Copy(f.afterBy, o.afterBy)
	maps.Copy(f.queue, o.queue)
	maps.Copy(f.conflicts, o.conflicts)
	maps.Copy(f.conflictsC, o.conflictsC)
	maps.Copy(f.streak, o.streak)
	maps.Copy(f.recovered, o.recovered)
	maps.Copy(f.onePR, o.onePR)
	for k, ref := range o.lastFail {
		if ref.better(f.lastFail[k]) {
			f.lastFail[k] = ref
		}
	}
	for k, ids := range o.forges {
		for _, id := range ids {
			if !slices.Contains(f.forges[k], id) {
				f.forges[k] = append(f.forges[k], id)
			}
		}
		slices.Sort(f.forges[k])
	}
	for k, m := range o.notOwn {
		if f.notOwn[k] == nil {
			f.notOwn[k] = map[doctorTaskKey]bool{}
		}
		maps.Copy(f.notOwn[k], m)
	}
	for k, m := range o.ownFails {
		if f.ownFails[k] == nil {
			f.ownFails[k] = map[doctorTaskKey]bool{}
		}
		maps.Copy(f.ownFails[k], m)
	}
}

// stackConflictKey keys conflicts by commit: a stack run's commit whose
// heads didn't merge.
func stackConflictKey(forge int64, repo, sha string) string {
	return strings.ToLower(fmt.Sprintf("%d|%s|%s", forge, repo, sha))
}

// contains lists, by stackConflictKey, the pull requests whose heads a
// commit runs: a pull request's own head, or a stack's or batch's heads.
func fatesOf(r *ciRepoData, selfStopped, conflicted map[string]bool, contains map[string][]int, since time.Time) jobFates {
	f := newJobFates()
	byRun := map[int64][]ActionTask{}
	for _, t := range r.hist.tasks {
		byRun[t.RunNumber] = append(byRun[t.RunNumber], t)
	}
	self := func(t ActionTask) bool {
		return t.Status == "cancelled" && selfStopped[selfStoppedKey(r.ref.forge.ID, r.ref.repo, t.SHA, t.Name)]
	}
	addForge := func(k string) {
		if !slices.Contains(f.forges[k], r.ref.forge.ID) {
			f.forges[k] = append(f.forges[k], r.ref.forge.ID)
		}
	}
	for _, k := range r.hist.kept {
		addForge(ciJobKey(r.ref.repo, k.WorkflowID, k.Name))
	}
	notOwn := map[int64]bool{}
	markNotOwn := func(k string, id int64) {
		notOwn[id] = true
		if f.notOwn[k] == nil {
			f.notOwn[k] = map[doctorTaskKey]bool{}
		}
		f.notOwn[k][doctorTaskKey{forge: r.ref.forge.ID, task: id}] = true
	}
	for _, t := range r.hist.tasks {
		if !validTime(t.Started) || t.Updated.Before(since) {
			continue
		}
		k := ciJobKey(r.ref.repo, t.WorkflowID, t.Name)
		addForge(k)
		if t.Status == "failure" || self(t) {
			if strings.HasPrefix(t.Branch, stackPrefix) && conflicted[stackConflictKey(r.ref.forge.ID, r.ref.repo, t.SHA)] {
				if t.Status == "failure" {
					f.conflicts[k]++
				} else {
					f.conflictsC[k]++
				}
				markNotOwn(k, t.ID)
				continue
			}
		}
		if t.Status == "failure" {
			for _, o := range byRun[t.RunNumber] {
				if o.ID != t.ID && o.Name != t.Name && (o.Status == "failure" || self(o)) && validTime(o.Updated) && !o.Updated.After(t.Started) {
					f.after[k]++
					if f.afterBy[k] == nil {
						f.afterBy[k] = map[string]int{}
					}
					f.afterBy[k][o.Name]++
					markNotOwn(k, t.ID)
					break
				}
			}
			continue
		}
		if t.Status != "cancelled" {
			continue
		}
		if self(t) {
			f.selfStopped[k]++
			continue
		}
		var by string
		for _, o := range byRun[t.RunNumber] {
			if o.ID != t.ID && o.Name != t.Name && (o.Status == "failure" || self(o)) && !o.Updated.After(t.Updated.Add(time.Minute)) {
				by = o.Name
				break
			}
		}
		if by != "" {
			f.stopped[k]++
			if f.stoppedBy[k] == nil {
				f.stoppedBy[k] = map[string]int{}
			}
			f.stoppedBy[k][by]++
		} else if strings.HasPrefix(t.Branch, stackPrefix) {
			f.queue[k]++
		}
	}
	type outcome struct {
		at   time.Time
		pass bool
	}
	runs := map[string][]outcome{}
	own := map[string]int{}
	withPR := map[string]map[int]int{}
	passedWith := map[string]map[int]bool{}
	for _, t := range r.hist.tasks {
		if !validTime(t.Started) || t.Updated.Before(since) || notOwn[t.ID] {
			continue
		}
		if t.Status == "success" || t.Status == "failure" || self(t) {
			k := ciJobKey(r.ref.repo, t.WorkflowID, t.Name)
			runs[k] = append(runs[k], outcome{t.Updated, t.Status == "success"})
			heads := contains[stackConflictKey(r.ref.forge.ID, r.ref.repo, t.SHA)]
			if t.Status == "success" {
				for _, n := range heads {
					if passedWith[k] == nil {
						passedWith[k] = map[int]bool{}
					}
					passedWith[k][n] = true
				}
				continue
			}
			own[k]++
			if f.ownFails[k] == nil {
				f.ownFails[k] = map[doctorTaskKey]bool{}
			}
			f.ownFails[k][doctorTaskKey{forge: r.ref.forge.ID, task: t.ID}] = true
			for _, n := range heads {
				if withPR[k] == nil {
					withPR[k] = map[int]int{}
				}
				withPR[k][n]++
			}
			ref := failRef{forge: r.ref.forge.ID, run: t.RunNumber, task: t.ID, at: t.Updated, stopped: t.Status != "failure"}
			if ref.better(f.lastFail[k]) {
				f.lastFail[k] = ref
			}
		}
	}
	for k, n := range own {
		if n < 2 {
			continue
		}
		var only []int
		for pr, c := range withPR[k] {
			if c == n && !passedWith[k][pr] {
				only = append(only, pr)
			}
		}
		if len(only) == 1 {
			f.onePR[k] = only[0]
		}
	}
	for k, os := range runs {
		slices.SortStableFunc(os, func(x, y outcome) int { return y.at.Compare(x.at) })
		n := 0
		for n < len(os) && os[n].pass {
			n++
		}
		f.streak[k] = n
		failedBefore := n < len(os)
		passedBefore := slices.ContainsFunc(os[n:], func(o outcome) bool { return o.pass })
		f.recovered[k] = failedBefore && (n >= 3 || (n >= 2 && !passedBefore))
	}
	return f
}

func doctorJobs(d *CIDoctor, b *CIBoard, snap *ciSnapshot, selfStopped, conflicted map[string]bool, contains map[string][]int, now time.Time, visible func(int64, string) (string, bool)) {
	since := now.Add(-ciHistoryWindow)
	lastBad := map[string]int64{}
	for _, j := range b.Recent {
		if j.Hidden || (j.Status != "failure" && j.Status != "cancelled") {
			continue
		}
		k := ciJobKey(j.Repo, j.Workflow, j.Name)
		if _, ok := lastBad[k]; !ok {
			lastBad[k] = j.RunNumber
		}
	}
	full := map[string][]float64{}
	fates := newJobFates()
	for _, r := range snap.repos {
		if r.hist == nil {
			continue
		}
		if _, ok := visible(r.ref.forge.ID, r.ref.repo); !ok {
			continue
		}
		for _, t := range r.hist.tasks {
			if t.Status != "success" || (t.Event == "push" && !isQueuePushRun(r.hist, t)) || r.hist.tierOf(t) == ciDraftTier || !validTime(t.Started) || t.Updated.Before(since) {
				continue
			}
			k := ciJobKey(r.ref.repo, t.WorkflowID, t.Name)
			full[k] = append(full[k], t.Updated.Sub(t.Started).Seconds())
		}
		fates.add(fatesOf(r, selfStopped, conflicted, contains, since))
	}
	jobs := map[string]*CIDoctorJob{}
	var order []string
	for _, st := range b.Stats {
		if st.Hidden {
			continue
		}
		k := ciJobKey(st.Repo, st.Workflow, st.Name)
		j := &CIDoctorJob{Repo: st.Repo, Workflow: st.Workflow, Name: st.Name, Runs: st.Runs, Success: st.Success, Failure: st.Failure, Cancelled: st.Cancelled, LastBad: lastBad[k]}
		if n := min(fates.selfStopped[k], j.Cancelled); n > 0 {
			j.Failure, j.Cancelled = j.Failure+n, j.Cancelled-n
		}
		if n := min(fates.stopped[k], j.Cancelled); n > 0 {
			j.Cancelled, j.StoppedByFailure = j.Cancelled-n, n
			j.StoppedBy = mostOften(fates.stoppedBy[k])
		}
		if n := min(fates.after[k], j.Failure); n > 0 {
			j.Failure, j.FailedAfter = j.Failure-n, n
			j.FailedAfterBy = mostOften(fates.afterBy[k])
		}
		if n := min(fates.conflicts[k], j.Failure); n > 0 {
			j.Failure, j.Conflicts = j.Failure-n, n
		}
		if n := min(fates.conflictsC[k], j.Cancelled); n > 0 {
			j.Cancelled, j.Conflicts = j.Cancelled-n, j.Conflicts+n
		}
		if n := min(fates.queue[k], j.Cancelled); n > 0 {
			j.Cancelled, j.QueueCancelled = j.Cancelled-n, n
		}
		j.PassStreak, j.Recovered = fates.streak[k], fates.recovered[k]
		j.forgeIDs = fates.forges[k]
		j.notOwnTasks = fates.notOwn[k]
		j.ownFailTasks = fates.ownFails[k]
		if xs := full[k]; len(xs) > 0 {
			j.P50, j.P90 = int64(percentile(xs, 50)), int64(percentile(xs, 90))
		}
		if lf, ok := fates.lastFail[k]; ok {
			j.LastBad, j.lastFail = lf.run, lf
		}
		j.Unreliable = unreliableJob(j.Runs, j.Failure, j.Cancelled)
		if pr := fates.onePR[k]; pr > 0 && j.Unreliable {
			j.OnePR, j.Unreliable = pr, unreliableJob(j.Runs, 0, j.Cancelled)
		}
		jobs[k] = j
		order = append(order, k)
	}
	byRepo := map[string][]*CIDoctorJob{}
	for _, k := range order {
		j := jobs[k]
		if j.P50 > 0 {
			byRepo[strings.ToLower(j.Repo)] = append(byRepo[strings.ToLower(j.Repo)], j)
		}
	}
	for _, js := range byRepo {
		slices.SortStableFunc(js, func(x, y *CIDoctorJob) int { return stdcmp.Compare(y.P50, x.P50) })
		for i := 0; i < len(js) && i < doctorSlowPerRepo; i++ {
			js[i].SlowRank = i + 1
		}
	}
	for _, k := range order {
		if j := jobs[k]; j.Unreliable || j.OnePR > 0 || j.SlowRank > 0 {
			d.Jobs = append(d.Jobs, *j)
		}
	}
	slices.SortStableFunc(d.Jobs, func(x, y CIDoctorJob) int {
		if c := stdcmp.Compare(jobRank(y), jobRank(x)); c != 0 {
			return c
		}
		if c := strings.Compare(strings.ToLower(x.Repo), strings.ToLower(y.Repo)); c != 0 {
			return c
		}
		return stdcmp.Compare(y.P50, x.P50)
	})
}

// jobRank orders the doctor's jobs: unreliable, then failing only with one
// pull request, then the slow.
func jobRank(j CIDoctorJob) int {
	switch {
	case j.Unreliable:
		return 2
	case j.OnePR > 0:
		return 1
	}
	return 0
}

// mostOften is the name counted most, the first by name on a tie.
func mostOften(counts map[string]int) string {
	best, out := 0, ""
	for name, c := range counts {
		if c > best || (c == best && name < out) {
			out, best = name, c
		}
	}
	return out
}

// unreliableJob: of enough runs, a quarter failed, or half failed or were
// cancelled. Cancelled counts only cancels no failure explains (a newer
// push, a person, a timeout): a job another's failure stopped isn't at
// fault.
func unreliableJob(runs, failure, cancelled int) bool {
	if runs < doctorJobMinRuns {
		return false
	}
	return (failure >= 2 && 4*failure >= runs) || 2*(failure+cancelled) >= runs
}

func doctorMains(d *CIDoctor, snap *ciSnapshot, now time.Time, visible func(int64, string) (string, bool)) {
	bases := map[string]map[string]bool{}
	for _, l := range d.Lines {
		k := ciRepoKey(l.ForgeID, l.Repo)
		if bases[k] == nil {
			bases[k] = map[string]bool{}
		}
		bases[k][l.Base] = true
	}
	for _, r := range snap.repos {
		if r.hist == nil {
			continue
		}
		if _, ok := visible(r.ref.forge.ID, r.ref.repo); !ok {
			continue
		}
		want := bases[ciRepoKey(r.ref.forge.ID, r.ref.repo)]
		if len(want) == 0 {
			want = map[string]bool{"main": true}
		}
		for branch := range want {
			m := CIMain{ForgeID: r.ref.forge.ID, Repo: r.ref.repo, Branch: branch}
			found := false
			var sched ActionRun
			for _, run := range r.hist.runs {
				if run.PrettyRef == branch && (run.Event == "schedule" || run.Event == "workflow_dispatch") &&
					(run.Status == "success" || run.Status == "failure") && run.Index > sched.Index {
					sched = run
				}
				if run.Event != "push" || run.PrettyRef != branch {
					continue
				}
				if validTime(run.Created) && now.Sub(run.Created) < 24*time.Hour {
					m.Runs++
					if run.Status == "failure" || run.Status == "cancelled" {
						m.Red24h++
					}
				}
				if !found || run.Index > m.Run {
					m.Run, m.Status, m.SHA, m.At, m.URL = run.Index, run.Status, run.CommitSHA, run.Created, run.HTMLURL
					found = true
				}
			}
			if found {
				tasks := slices.Clone(r.hist.tasks)
				for _, k := range r.hist.kept {
					tasks = append(tasks, k.ActionTask)
				}
				m.OnlyAdvisories = m.Status == "failure" && onlyAdvisoriesFailed(tasks, m.Run)
				if sched.Index > m.Run && slices.ContainsFunc(tasks, func(t ActionTask) bool {
					return t.RunNumber == sched.Index && t.Name == advisoriesJob && t.Status == "failure"
				}) {
					m.SchedAdvRun, m.SchedAdvEvent, m.SchedAdvURL = sched.Index, sched.Event, sched.HTMLURL
				}
				d.Mains = append(d.Mains, m)
			}
		}
	}
	slices.SortFunc(d.Mains, func(x, y CIMain) int {
		return stdcmp.Or(strings.Compare(strings.ToLower(x.Repo), strings.ToLower(y.Repo)), strings.Compare(x.Branch, y.Branch))
	})
}

// ciWorkRE: words a pull request or its task about CI uses.
var ciWorkRE = lazyre.New(`(?i)\b(ci|runners?|merge (line|queue)|babysit\w*|flak(y|e|es)|full[- ]run|draft[- ]tier|workflows?|pipelines?|re-?runs?)\b`)

type doctorCIWorkRow struct {
	w      CIWorkPR
	issues string
}

// linePositionsMatch reports whether precomputed canonical positions from
// doctorLine still cover the exact set of currently moving PRs in rows.
func linePositionsMatch(positions map[int]int, rows []doctorCIWorkRow) bool {
	if positions == nil {
		return false
	}
	moving := 0
	for _, r := range rows {
		if !slices.Contains(queueStates, r.w.State) {
			continue
		}
		if _, ok := positions[r.w.Number]; !ok {
			return false
		}
		moving++
	}
	return moving == len(positions)
}

// doctorCIWork lists the armed pull requests of the lines whose title, task,
// or task's parent is about CI. Only linked tasks and parents the actor can
// open count: the pull request's project being visible says nothing about
// a task in another project, or a draft.
func (s *Service) doctorCIWork(ctx context.Context, actor *Actor, d *CIDoctor, now time.Time) error {
	var firstFixerErr error
	for i := range d.Lines {
		l := &d.Lines[i]
		if l.Armed == 0 {
			continue
		}
		// #nosec G202 -- a fixed column list; values are bound
		rows, err := s.db.R.QueryContext(ctx, `SELECT p.number, p.title, p.url, coalesce(b.state, ''), p.labels,
			  coalesce((SELECT group_concat(pr.key || '-' || i.number || char(31) || i.title || char(31) ||
			      coalesce((SELECT group_concat(lb.name, ' ') FROM issue_labels il JOIN labels lb ON lb.id = il.label_id WHERE il.issue_id = i.id), '') || char(31) ||
			      i.id || char(31) || i.project_id || char(31) || coalesce(par.id, 0) || char(31) || coalesce(par.project_id, 0) || char(31) || coalesce(par.title, '') || char(31) ||
			      coalesce((SELECT group_concat(lb.name, ' ') FROM issue_labels il JOIN labels lb ON lb.id = il.label_id WHERE il.issue_id = par.id), ''), char(30))
			    FROM external_links el JOIN issues i ON i.id = el.issue_id JOIN projects pr ON pr.id = i.project_id LEFT JOIN issues par ON par.id = i.parent_id
			    WHERE el.kind = 'pull' AND (el.url = p.url OR (el.repo = p.repo COLLATE NOCASE AND el.number = p.number))), '')
			FROM pull_requests p LEFT JOIN babysits b ON b.pr_id = p.id AND b.ended_at IS NULL
			WHERE p.forge_id = ? AND p.repo = ? COLLATE NOCASE AND p.base_ref = ? AND p.armed_at IS NOT NULL AND p.state IN ('open','draft')`,
			l.ForgeID, l.Repo, l.Base)
		if err != nil {
			return err
		}
		var got []doctorCIWorkRow
		for rows.Next() {
			var f doctorCIWorkRow
			var labels string
			if err := rows.Scan(&f.w.Number, &f.w.Title, &f.w.URL, &f.w.State, &labels, &f.issues); err != nil {
				rows.Close()
				return err
			}
			var ls []string
			_ = json.Unmarshal([]byte(labels), &ls)
			f.w.Urgent = hasLabel(ls, CIUrgentLabel)
			got = append(got, f)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		var hits []CIWorkPR
		hasMovingHit := false
		for _, g := range got {
			w := g.w
			w.Repo = l.Repo
			hit := ciWorkRE.MatchString(w.Title)
			for _, is := range strings.Split(g.issues, "\x1e") {
				f := strings.Split(is, "\x1f")
				if len(f) < 9 {
					continue
				}
				id, _ := strconv.ParseInt(f[3], 10, 64)
				pj, _ := strconv.ParseInt(f[4], 10, 64)
				if !s.canSee(ctx, s.db.R, actor, id, pj) {
					continue
				}
				if w.Issue == "" {
					w.Issue = f[0]
				}
				about := ciWorkRE.MatchString(f[1]) || slices.Contains(strings.Fields(strings.ToLower(f[2])), "ci")
				parID, _ := strconv.ParseInt(f[5], 10, 64)
				parPJ, _ := strconv.ParseInt(f[6], 10, 64)
				if parID != 0 && s.canSee(ctx, s.db.R, actor, parID, parPJ) {
					about = about || ciWorkRE.MatchString(f[7]) || slices.Contains(strings.Fields(strings.ToLower(f[8])), "ci")
				}
				if about {
					hit = true
					w.Issue = f[0]
				}
			}
			if hit {
				if slices.Contains(queueStates, w.State) {
					hasMovingHit = true
				}
				hits = append(hits, w)
			}
		}
		if len(hits) == 0 {
			continue
		}
		var positions map[int]int
		if hasMovingHit {
			positions = l.positions
			if !linePositionsMatch(positions, got) {
				refreshed, fErr, err := s.doctorLinePositions(ctx, lineRef{forge: l.ForgeID, repo: l.Repo, base: l.Base})
				if err != nil {
					return err
				}
				positions = refreshed
				if fErr != nil {
					s.log.WarnContext(ctx, "ci doctor: order merge line with base fixer for CI work", "repo", l.Repo, "base", l.Base, "err", fErr)
					firstFixerErr = firstErr(firstFixerErr, fErr)
				}
			}
		}
		for _, w := range hits {
			if slices.Contains(queueStates, w.State) {
				w.Position = positions[w.Number]
			}
			d.CIWork = append(d.CIWork, w)
		}
	}
	slices.SortStableFunc(d.CIWork, func(x, y CIWorkPR) int {
		px, py := x.Position, y.Position
		if px == 0 {
			px = 1 << 30
		}
		if py == 0 {
			py = 1 << 30
		}
		return stdcmp.Or(strings.Compare(strings.ToLower(x.Repo), strings.ToLower(y.Repo)), stdcmp.Compare(px, py), stdcmp.Compare(x.Number, y.Number))
	})
	_ = now
	return firstFixerErr
}

func doctorFindings(d *CIDoctor, b *CIBoard, now time.Time, extra ...CIFinding) {
	add := func(f CIFinding) { d.Findings = append(d.Findings, f) }
	dur := func(sec int64) string { return ShortDuration(secs(float64(sec))) }
	for _, l := range d.Lines {
		where := l.Repo
		if l.Base != "main" {
			where += " " + l.Base
		}
		if l.Stalled {
			f := l.Front
			last := "nothing merged this week"
			if l.LastMerge != nil {
				last = "the last merge was " + dur(int64(now.Sub(*l.LastMerge).Seconds())) + " ago"
			}
			usual := ""
			if l.PerMerge7d > 0 {
				usual = ", a merge usually takes " + dur(l.PerMerge7d)
			}
			add(CIFinding{Level: "problem", Kind: "line_stalled", Repo: l.Repo, PR: f.Number, Key: fmt.Sprintf("line_stalled:%d:%s:%s", l.ForgeID, strings.ToLower(l.Repo), l.Base),
				Title:  fmt.Sprintf("%s's merge line is stalled: its front #%d has held it %s with %d waiting behind (%s%s)", where, f.Number, dur(l.AtFront), l.Moving-1, last, usual),
				Detail: fmt.Sprintf("#%d %s: %s for %s: %s", f.Number, f.Title, strings.ReplaceAll(f.State, "_", " "), dur(f.WaitFor), stdcmp.Or(f.Wait, "no wait recorded")),
				Next:   fmt.Sprintf("wp pr babysit %d -p %s --status", f.Number, l.Repo), URL: f.URL})
		} else if f := l.Front; f != nil && f.State != BabysitWorking && f.WaitFor > int64(max(doctorFrontWait, 3*secs(float64(l.PerMerge))/2).Seconds()) {
			add(CIFinding{Level: "warn", Kind: "front_waiting", Repo: l.Repo, PR: f.Number,
				Key:    fmt.Sprintf("front_waiting:%d:%s:%d", l.ForgeID, strings.ToLower(l.Repo), f.Number),
				Title:  fmt.Sprintf("%s's front #%d has waited %s on one thing", where, f.Number, dur(f.WaitFor)),
				Detail: fmt.Sprintf("%s: %s", strings.ReplaceAll(f.State, "_", " "), stdcmp.Or(f.Wait, "no wait recorded")),
				Next:   fmt.Sprintf("wp pr babysit %d -p %s --status", f.Number, l.Repo), URL: f.URL})
		}
		if f := l.Front; f != nil && f.State == BabysitWorking && f.WaitFor > int64(doctorRoundLong.Seconds()) {
			add(CIFinding{Level: "warn", Kind: "round_long", Repo: l.Repo, PR: f.Number,
				Key:    fmt.Sprintf("round_long:%d:%s:%d", l.ForgeID, strings.ToLower(l.Repo), f.Number),
				Title:  fmt.Sprintf("%s's front #%d has had an agent round at work for %s", where, f.Number, dur(f.WaitFor)),
				Detail: f.Wait, Next: fmt.Sprintf("wp pr babysit %d -p %s --status", f.Number, l.Repo), URL: f.URL})
		}
		if n := len(l.NeedsPerson); n > 0 {
			var parts []string
			for _, p := range l.NeedsPerson {
				parts = append(parts, fmt.Sprintf("#%d (%s ago) %s", p.Number, dur(p.WaitFor), clipLine(p.Wait, 110)))
			}
			add(CIFinding{Level: "warn", Kind: "needs_person", Repo: l.Repo,
				Key:    fmt.Sprintf("needs_person:%d:%s:%s", l.ForgeID, strings.ToLower(l.Repo), l.Base),
				Title:  fmt.Sprintf("%s: %d armed pull request%s wait%s for a person, out of the line", where, n, plural(n), map[bool]string{true: "s", false: ""}[n == 1]),
				Detail: strings.Join(parts, "\n"), Next: "wp pr todo N, then wp pr ack/reply, or fix it"})
		}
		if n := len(l.GaveUp); n > 0 {
			var parts []string
			for _, p := range l.GaveUp {
				parts = append(parts, fmt.Sprintf("#%d after %d round%s: %s", p.Number, p.Round, plural(p.Round), clipLine(p.Wait, 110)))
			}
			add(CIFinding{Level: "warn", Kind: "gave_up", Repo: l.Repo,
				Key:    fmt.Sprintf("gave_up:%d:%s:%s", l.ForgeID, strings.ToLower(l.Repo), l.Base),
				Title:  fmt.Sprintf("%s: Waypoint gave up on %d armed pull request%s in the last day", where, n, plural(n)),
				Detail: strings.Join(parts, "\n"), Next: "wp pr babysit N -p " + l.Repo + " to start again once the cause is fixed"})
		}
		if n := len(l.NoBabysitter); n > 0 {
			var parts []string
			for _, p := range l.NoBabysitter {
				parts = append(parts, fmt.Sprintf("#%d: %s", p.Number, clipLine(p.Wait, 140)))
			}
			proj := stdcmp.Or(l.Project, l.Repo)
			add(CIFinding{Level: "warn", Kind: "armed_no_babysitter", Repo: l.Repo,
				Key:    fmt.Sprintf("armed_no_babysitter:%d:%s:%s", l.ForgeID, strings.ToLower(l.Repo), l.Base),
				Title:  fmt.Sprintf("%s: %d armed pull request%s %s no eligible babysit member or runner", where, n, plural(n), map[bool]string{true: "has", false: "have"}[n == 1]),
				Detail: strings.Join(parts, "\n"),
				Next:   fmt.Sprintf("add the missing member to project %s or register a Claude Code runner for an owner; Waypoint auto-attaches on the next sweep", proj)})
		}
		if n := len(l.Early); n > 0 {
			nums := make([]string, n)
			for i, x := range l.Early {
				nums[i] = "#" + strconv.Itoa(x)
			}
			add(CIFinding{Level: "info", Kind: "early_merge", Repo: l.Repo,
				Key:    fmt.Sprintf("early_merge:%d:%s:%s", l.ForgeID, strings.ToLower(l.Repo), l.Base),
				Title:  fmt.Sprintf("%s: %d merge%s in the last day didn't wait for the full run to pass (%s)", where, n, plural(n), strings.Join(nums, " ")),
				Detail: "Merged by hand, or with the run cancelled or failed: the base's push run then tests them in full, on the shared runners."})
		}
		if st := l.Stacks; stacksFailing(st) {
			f := CIFinding{Level: "warn", Kind: "stacks_failing", Repo: l.Repo,
				Key:    fmt.Sprintf("stacks_failing:%d:%s:%s", l.ForgeID, strings.ToLower(l.Repo), l.Base),
				Title:  fmt.Sprintf("%s: %s; the line merges one full run at a time", where, stacksFailingSays(st)),
				Detail: "A candidate is built from the base and the first places of the merge line and gets a full run, so the front can merge on it; when they all fail, each costs a full run of runners and saves no time.",
				URL:    st.LastRun}
			if st.LastFail != "" {
				f.Detail += "\nLatest: " + clipLine(st.LastFail, 160)
			}
			if st.Conflicts > 0 {
				f.Detail += "\nConflicts: the pull requests touch the same lines; the conflicting one yields its place (WP-535) and is resolved at the front."
			}
			if st.LastRun != "" {
				f.Next = "open the latest failed stack run: " + st.LastRun
			}
			if st.PausedUntil != nil {
				f.Detail += "\n" + stacksPausedNote(*st.PausedUntil, now)
			}
			add(f)
		} else if st.PausedUntil != nil {
			add(CIFinding{Level: "info", Kind: "stacks_paused", Repo: l.Repo,
				Key:    fmt.Sprintf("stacks_paused:%d:%s:%s", l.ForgeID, strings.ToLower(l.Repo), l.Base),
				Title:  fmt.Sprintf("%s: stacks and batches are paused for %s", where, ShortDuration(st.PausedUntil.Sub(now))),
				Detail: stacksPausedNote(*st.PausedUntil, now), URL: st.LastRun})
		} else if lc, bs, ended, churn := stacksChurning(st); churn {
			proj := stdcmp.Or(l.Project, l.Repo)
			passPct := 100 * st.Passed / ended
			churnPct := 100 * (lc + bs) / ended
			detail := fmt.Sprintf("%d of %d ended candidates passed (%d%% survival); %d%% churn (%d line_changed/reordered/head_added_ahead/head_left_line, %d batch_split).",
				st.Passed, ended, passPct, churnPct, lc, bs)
			if l.Merges6h > 0 && st.Tried > 0 {
				detail += fmt.Sprintf(" %.1f candidates tried per merge in the trend window (%d merges).", float64(st.Tried)/float64(l.Merges6h), l.Merges6h)
			}
			add(CIFinding{Level: "warn", Kind: "stacks_churning", Repo: l.Repo,
				Key:    fmt.Sprintf("stacks_churning:%d:%s:%s", l.ForgeID, strings.ToLower(l.Repo), l.Base),
				Title:  fmt.Sprintf("%s: merge-line candidates are churning (%d/%d passed, %d%% line_changed/batch_split)", where, st.Passed, ended, churnPct),
				Detail: detail,
				Next:   "wp report ci line -p " + proj})
		}
	}
	told := map[int]bool{} // the lines whose base_red count a main_red carries
	for _, m := range d.Mains {
		if m.OnlyAdvisories || m.SchedAdvRun != 0 {
			run, url, found := m.Run, m.URL, ""
			if m.SchedAdvRun != 0 {
				run, url, found = m.SchedAdvRun, m.SchedAdvURL, fmt.Sprintf("Run #%d (%s) found it. ", m.SchedAdvRun, m.SchedAdvEvent)
			}
			add(CIFinding{Level: "warn", Kind: "main_advisories", Repo: m.Repo,
				Key:    fmt.Sprintf("main_advisories:%d:%s:%s", m.ForgeID, strings.ToLower(m.Repo), m.Branch),
				Title:  fmt.Sprintf("%s %s has known advisories (run #%d)", m.Repo, m.Branch, run),
				Detail: fmt.Sprintf("%snpm audit or govulncheck found a vulnerability on %s. It is still released and deployed; pull requests fail only for advisories they add. Waypoint files one urgent task for it (%q): upgrade or replace the dependency there.", found, m.Branch, advisoriesTaskTitle(m.Repo, m.Branch)),
				Next:   fmt.Sprintf("wp ci log --repo %s --run %d --job advisories", m.Repo, run), URL: url})
		}
		if m.OnlyAdvisories {
			continue
		}
		if m.Status == "failure" || m.Status == "cancelled" {
			detail := mainRedDetail(m)
			// What it cost the merge line: candidates that failed only
			// what the base fails (WP-1707). Not a finding of its own:
			// the cause and what to do are this one's.
			for i, l := range d.Lines {
				if n := l.Stacks.Reasons[endBaseRed]; n > 0 && l.ForgeID == m.ForgeID && strings.EqualFold(l.Repo, m.Repo) && l.Base == m.Branch {
					detail += "\nMerge line: " + baseRedSays(n, m.Branch) + "."
					told[i] = true
					break
				}
			}
			add(CIFinding{Level: "problem", Kind: "main_red", Repo: m.Repo,
				Key:    fmt.Sprintf("main_red:%d:%s:%s", m.ForgeID, strings.ToLower(m.Repo), m.Branch),
				Title:  fmt.Sprintf("%s %s's latest push run #%d (%s) ended %s %s ago", m.Repo, m.Branch, m.Run, short(m.SHA), m.Status, ShortDuration(now.Sub(m.At))),
				Detail: detail,
				Next:   fmt.Sprintf("wp ci log --repo %s --run %d", m.Repo, m.Run), URL: m.URL})
		}
	}
	// Ends on a red base that no red main above carries: its latest push run
	// is green again, or another run's job on the tip failed. The cost is
	// still the line's, so it stays in the findings for the window (audit
	// 1670.5, 1670.22).
	for i, l := range d.Lines {
		if n := l.Stacks.Reasons[endBaseRed]; n >= doctorStacksFailing && !told[i] {
			add(CIFinding{Level: "info", Kind: "stacks_base_red", Repo: l.Repo,
				Key:    fmt.Sprintf("stacks_base_red:%d:%s:%s", l.ForgeID, strings.ToLower(l.Repo), l.Base),
				Title:  fmt.Sprintf("%s %s: %s", l.Repo, l.Base, baseRedSays(n, l.Base)),
				Detail: fmt.Sprintf("Each failed only what %s's tip failed: a full run of runners that said nothing about its heads.", l.Base),
			})
		}
	}
	for _, j := range d.Jobs {
		var next string
		if j.LastBad > 0 {
			next = fmt.Sprintf("wp ci log --repo %s --run %d --job %q", j.Repo, j.LastBad, j.Name)
		}
		if j.OnePR > 0 {
			add(CIFinding{Level: "info", Kind: "job_fails_with_pr", Repo: j.Repo, PR: j.OnePR,
				Key:   fmt.Sprintf("job_fails_with_pr:%s:%s:%s:%d", strings.ToLower(j.Repo), j.Workflow, j.Name, j.OnePR),
				Title: fmt.Sprintf("%s %s fails only with #%d in it%s", j.Repo, j.Name, j.OnePR, testsSuffix(j.Tests)),
				Detail: fmt.Sprintf("Each of its own failures in the last day ran #%d's head: its own run, or merge queue stacks and batches with it. "+
					"That is the pull request's failure, not a flaky job, so it isn't marked unreliable for them (it passed %d of %d runs: %s).",
					j.OnePR, j.Success, j.Runs, JobFates(j)),
				Next: next})
		}
		if !j.Unreliable {
			continue
		}
		unreliableTests := j.Tests
		if j.OnePR > 0 {
			unreliableTests = nil
		}
		f := CIFinding{Level: "warn", Kind: "unreliable_job", Repo: j.Repo,
			Title:  fmt.Sprintf("%s %s passed %d of %d runs in the last day (%s)%s", j.Repo, j.Name, j.Success, j.Runs, JobFates(j), testsSuffix(unreliableTests)),
			Detail: "Failures are the job's own, counting a job that failed and then stopped its run; a cancel no failure explains is a newer push's, a person's or a timeout's."}
		if j.Recovered {
			f.Level, f.Kind = "info", "job_recovered"
			f.Title += fmt.Sprintf("; it passes again: its last %d runs passed", j.PassStreak)
		}
		f.Key = fmt.Sprintf("%s:%s:%s:%s", f.Kind, strings.ToLower(j.Repo), j.Workflow, j.Name)
		if j.P50 > 0 {
			f.Detail += fmt.Sprintf(" Its full-tier runs take %s (%s at p90).", dur(j.P50), dur(j.P90))
		}
		if line := repeatTestsDetail(j.RepeatTests, j.Project); line != "" {
			f.Detail += "\n" + line
		}
		f.Next = next
		add(f)
	}
	p := d.Pool
	if p.Saturated {
		add(CIFinding{Level: "warn", Kind: "runners_busy", Key: "runners_busy",
			Title: fmt.Sprintf("Jobs wait for runners: %s typical wait over the last 3h (%s at p90), %.1f waiting on average, pool %.0f%% busy",
				dur(p.WaitP50_3h), dur(p.WaitP90_3h), p.AvgWaiting3h, p.Busy3h*100),
			Next: "more runner capacity, or fewer jobs per run (wp ci lint)"})
	} else if p.Waiting > 0 && p.OldestWait > int64(doctorQueueLong.Seconds()) {
		add(CIFinding{Level: "warn", Kind: "queue_long", Key: "queue_long", Title: fmt.Sprintf("A job has waited %s for a runner; %d wait", dur(p.OldestWait), p.Waiting),
			Next: "wp ci status"})
	}
	for _, a := range b.Alerts {
		if strings.HasPrefix(a.key, "urgent_lane_missed:") {
			continue // surfaced as Kind "urgent_lane_missed" by doctorUrgentLaneRouting below
		}
		level := map[string]string{"error": "problem", "warn": "warn"}[a.Level]
		if level == "" {
			continue
		}
		add(CIFinding{Level: level, Kind: "pool", Title: a.Title, Detail: a.Body, URL: a.URL, Key: a.key})
	}
	doctorUrgentLaneRouting(b, add)
	d.Findings = append(d.Findings, extra...)
	rank := map[string]int{"problem": 0, "warn": 1, "info": 2}
	slices.SortStableFunc(d.Findings, func(x, y CIFinding) int { return stdcmp.Compare(rank[x.Level], rank[y.Level]) })
	d.Verdict = "ok"
	for _, f := range d.Findings {
		if f.Level == "problem" {
			d.Verdict = "problem"
			break
		}
		if f.Level == "warn" {
			d.Verdict = "warn"
		}
	}
}

func doctorBottleneck(d *CIDoctor) {
	dur := func(sec int64) string { return ShortDuration(secs(float64(sec))) }
	var queued *CILine
	for i := range d.Lines {
		if l := &d.Lines[i]; l.Front != nil && l.Front.Queued != nil && l.Front.Queued.For > int64(doctorRunnerQueued.Seconds()) &&
			(queued == nil || l.Front.Queued.For > queued.Front.Queued.For) {
			queued = l
		}
	}
	if queued != nil {
		f, q := queued.Front, queued.Front.Queued
		kind, head := "runner", "The runner"
		if strings.HasPrefix(q.Why, jobQuotaWaitPrefix) {
			kind, head = "quota", "Claude quota"
		}
		sum := fmt.Sprintf("%s: %s's front #%d has had a round queued since %s UTC (%s)", head, queued.Repo, f.Number, q.Since.UTC().Format("15:04"), dur(q.For))
		switch {
		case q.Why != "":
			sum += ": " + strings.TrimSuffix(q.Why, ".")
		case q.Ahead >= 0:
			sum += fmt.Sprintf(", %d job%s ahead", q.Ahead, plural(q.Ahead))
		}
		bn := CIBottleneck{Kind: kind, ForgeID: queued.ForgeID, Repo: queued.Repo, Base: queued.Base, Summary: sum}
		verb := "wait"
		if queued.Moving-1 == 1 {
			verb = "waits"
		}
		bn.Evidence = append(bn.Evidence, fmt.Sprintf("%d pull request%s %s behind it", queued.Moving-1, plural(queued.Moving-1), verb))
		d.Bottleneck = bn
		return
	}
	var stalled *CILine
	for i := range d.Lines {
		if l := &d.Lines[i]; l.Stalled && (stalled == nil || l.Moving > stalled.Moving) {
			stalled = l
		}
	}
	if stalled != nil {
		f := stalled.Front
		d.Bottleneck = CIBottleneck{Kind: "stalled", ForgeID: stalled.ForgeID, Repo: stalled.Repo, Base: stalled.Base,
			Summary: fmt.Sprintf("%s's merge line is stalled on #%d, %d waiting behind it: %s", stalled.Repo, f.Number, stalled.Moving-1, stdcmp.Or(f.Wait, strings.ReplaceAll(f.State, "_", " "))),
			Evidence: []string{fmt.Sprintf("its front has held the line %s; stalled after %s", dur(stalled.AtFront), dur(stalled.StallFrom)),
				fmt.Sprintf("its babysit has been %s for %s", strings.ReplaceAll(f.State, "_", " "), dur(f.WaitFor))}}
		return
	}
	p := d.Pool
	if p.Saturated {
		d.Bottleneck = CIBottleneck{Kind: "runners",
			Summary: fmt.Sprintf("The runners: jobs waited %s typically over the last 3h, with the pool %.0f%% busy", dur(p.WaitP50_3h), p.Busy3h*100),
			Evidence: []string{fmt.Sprintf("%d of %d slots running, %d jobs waiting now", p.Running, p.Capacity, p.Waiting),
				fmt.Sprintf("%.1f jobs waited on average over the last 3h (peak %.1f)", p.AvgWaiting3h, p.PeakWaiting3h)}}
		return
	}
	var worst *CILine
	queue := func(l *CILine) bool { return l.Moving > 1 }
	for i := range d.Lines {
		l := &d.Lines[i]
		if l.Moving == 0 {
			continue
		}
		if worst == nil || (queue(l) && !queue(worst)) || (queue(l) == queue(worst) && l.Drain > worst.Drain) {
			worst = l
		}
	}
	if worst == nil {
		d.Bottleneck = CIBottleneck{Kind: "none", Summary: "Nothing: no merge line has work waiting, and the runners keep up"}
		return
	}
	bn := CIBottleneck{Kind: "line", ForgeID: worst.ForgeID, Repo: worst.Repo, Base: worst.Base}
	head := fmt.Sprintf("%s's merge line: %d to merge one at a time", worst.Repo, worst.Moving)
	if worst.PerMerge > 0 {
		head += fmt.Sprintf(" at %s a merge, about %s to drain", dur(worst.PerMerge), dur(worst.Drain))
	}
	if worst.Steps.N > 0 {
		step, v := biggestStep(worst.Steps)
		bn.Step = step
		share := 0.0
		if worst.Steps.Total > 0 {
			share = float64(v) / float64(worst.Steps.Total) * 100
		}
		head += fmt.Sprintf("; most of a merge is %s (%s, %.0f%%)", StepWords(step), dur(v), share)
		st := worst.Steps
		bn.Evidence = append(bn.Evidence, fmt.Sprintf("median of %d merges: update and rounds %s, before the full run %s, runner wait %s, full run %s, after green %s",
			st.N, dur(st.Update), dur(st.BeforeFull), dur(st.RunnerWait), dur(st.FullRun), dur(st.AfterGreen)))
		if step == StepFullRun || step == StepRunnerWait {
			if e := worst.EndedBy; len(e) > 0 {
				bn.Evidence = append(bn.Evidence, fmt.Sprintf("its full runs end on %s in %d of %d (the job takes %s)", e[0].Name, e[0].Merges, st.N, dur(e[0].P50)))
			}
		}
		if step == StepAfterGreen {
			if h := worst.HeldAfterGreen; len(h) > 0 {
				bn.Evidence = append(bn.Evidence, fmt.Sprintf("after green it is held most by %s: %s in %d of %d merges", h[0].What, dur(h[0].P50), h[0].Merges, worst.HeldOf))
			} else if worst.HeldOf == 0 {
				bn.Evidence = append(bn.Evidence, "what holds it after green isn't known: no merge since Waypoint began keeping holds")
			}
		}
	}
	if st := worst.Stacks; stacksFailing(st) {
		bn.Evidence = append(bn.Evidence, "its stacks don't help: "+stacksFailingSays(st))
	}
	bn.Evidence = append(bn.Evidence, fmt.Sprintf("the runners are not it: %.0f%% busy over the last 3h, typical wait %s", p.Busy3h*100, dur(p.WaitP50_3h)))
	bn.Summary = head
	d.Bottleneck = bn
}

// doctorUrgentLaneRouting warns when an active urgent pull request or urgent
// merge-queue candidate push (wp-queue/...-urgent) is running or waiting on a
// forge whose pool advertises forgejo-ci-urgent, yet none of its active jobs
// asks for forgejo-ci-urgent (WP-2851).
func doctorUrgentLaneRouting(b *CIBoard, add func(CIFinding)) {
	missed, _ := ciUrgentLaneAudit(b)
	for _, r := range missed {
		what := r.Ref
		prNum := 0
		if r.PR != nil {
			what = fmt.Sprintf("#%d", r.PR.Number)
			prNum = r.PR.Number
		}
		add(CIFinding{Level: "problem", Kind: "urgent_lane_missed", Repo: r.Repo, PR: prNum,
			Title:  fmt.Sprintf("%s run #%d (%s) is urgent but its jobs are not on %s", r.Repo, r.RunNumber, what, ciUrgentRunnerLabel),
			Detail: "Urgent pull requests and merge-queue candidates (`wp-queue/...-urgent`) should route `runs-on` to `forgejo-ci-urgent` so they skip the regular runner queue.",
			Next:   "update the repo's workflow runs-on expression to check both pull_request ci-urgent labels and refs/heads/wp-queue/*-urgent",
			URL:    r.URL,
			Key:    urgentLaneMissedKey(r)})
	}
}

// doctorUrgentLane says, for each place CI is stuck, how a fix there can
// cut the line (WP-544): with an armed pull request about CI that isn't at
// its line's front, the command that marks it, else wp ship --urgent.
// Where CI isn't stuck, or a pull request about CI there is already
// urgent, it says nothing, so the lane isn't suggested for anything else.
func doctorUrgentLane(d *CIDoctor) {
	type stuck struct{ repo, why string }
	var at []stuck
	seen := map[string]bool{}
	add := func(repo, why string) {
		if k := strings.ToLower(repo); !seen[k] {
			seen[k] = true
			at = append(at, stuck{repo, why})
		}
	}
	for _, l := range d.Lines {
		if l.Stalled {
			add(l.Repo, "its merge line is stalled")
		}
	}
	for _, m := range d.Mains {
		if (m.Status == "failure" || m.Status == "cancelled") && !m.OnlyAdvisories {
			add(m.Repo, m.Branch+" is red")
		}
	}
	if d.Pool.Saturated {
		add("", "jobs wait for runners")
	}
	for _, s := range at {
		in := func(w CIWorkPR) bool { return s.repo == "" || strings.EqualFold(w.Repo, s.repo) }
		if slices.ContainsFunc(d.CIWork, func(w CIWorkPR) bool { return in(w) && w.Urgent }) {
			continue
		}
		cmd, who := `wp ship --urgent -m "SUMMARY"`, "its pull request"
		if i := slices.IndexFunc(d.CIWork, func(w CIWorkPR) bool { return in(w) && w.Position != 1 }); i >= 0 {
			w := d.CIWork[i]
			cmd, who = fmt.Sprintf("wp pr urgent %d --repo %s", w.Number, w.Repo), fmt.Sprintf("#%d", w.Number)
		}
		where := s.repo
		if where == "" {
			where = "CI"
		}
		d.UrgentLane = append(d.UrgentLane, CIUrgentLane{Repo: s.repo, Why: s.why, Command: cmd,
			Text: fmt.Sprintf("%s is stuck (%s). For a task that fixes it, `%s` puts %s on the urgent lane: it delays non-urgent CI so the fix can cut the line.", where, s.why, cmd, who)})
	}
}

// advisoriesJob is the ci.yml job that runs npm audit and govulncheck on main.
// TestAdvisoriesJobIsInWorkflow checks ci.yml has it.
const advisoriesJob = "advisories"

// onlyAdvisoriesFailed: the advisories job failed in run and no other job
// failed or was cancelled. A cancelled advisories job found nothing, and with
// no job of the run on record it is false: a red run nobody can explain is
// main_red.
func onlyAdvisoriesFailed(tasks []ActionTask, run int64) bool {
	failed := false
	for _, t := range tasks {
		if t.RunNumber != run || (t.Status != "failure" && t.Status != "cancelled") {
			continue
		}
		if t.Name != advisoriesJob || t.Status != "failure" {
			return false
		}
		failed = true
	}
	return failed
}

func mainRedDetail(m CIMain) string {
	runs := fmt.Sprintf("%d of %d %s push runs in the last day failed or were cancelled.", m.Red24h, m.Runs, m.Branch)
	if m.Runs == 0 {
		runs = fmt.Sprintf("No %s push run in the last day: nothing has merged since.", m.Branch)
	}
	return runs + " Until one passes, its tip isn't released or deployed."
}

// clipLine shortens s to n runes on one line.
func clipLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// testsSuffix names a job's failing tests after a finding's title: ": A, B
// and 2 more".
func testsSuffix(tests []string) string {
	const show = 3
	if len(tests) == 0 {
		return ""
	}
	if len(tests) <= show {
		return ": " + strings.Join(tests, ", ")
	}
	return fmt.Sprintf(": %s and %d more", strings.Join(tests[:show], ", "), len(tests)-show)
}

// repeatTestsDetail formats stored-evidence repeat-failing test counts and
// open-issue hints for unreliable_job findings (WP-2256).
func repeatTestsDetail(tests []CIDoctorTest, project string) string {
	if len(tests) == 0 {
		return ""
	}
	labels := doctorTestLabels(tests)
	n := min(len(tests), doctorRepeatTestsShown)
	parts := make([]string, n)
	for i := range n {
		t := tests[i]
		hint := ""
		switch {
		case t.Issue != "":
			hint = "; open issue " + t.Issue
		case t.IssueChecked && project != "":
			hint = "; no open issue in " + project
		}
		parts[i] = fmt.Sprintf("%s (%d failing runs%s)", labels[i], t.Fails, hint)
	}
	line := "Repeat failures (last 24h): " + strings.Join(parts, ", ")
	if len(tests) > doctorRepeatTestsShown {
		line += fmt.Sprintf(" and %d more", len(tests)-doctorRepeatTestsShown)
	}
	return line + "."
}

// StackFates says how a line's merge-queue candidates that didn't pass ended:
// "7 conflicts, 2 failed (1 refused), 4 cancelled (3 base moved, 1 base red)".
func StackFates(st CIStackStats) string {
	var parts []string
	if st.Conflicts > 0 {
		parts = append(parts, fmt.Sprintf("%d conflict%s", st.Conflicts, plural(st.Conflicts)))
	}
	if st.Failed > 0 {
		// "failed" itself adds nothing to "N failed": only the others.
		parts = append(parts, fmt.Sprintf("%d failed", st.Failed)+endReasons(st.FailedBy, endFailed, st.Failed))
	}
	if st.Cancelled > 0 {
		parts = append(parts, fmt.Sprintf("%d cancelled", st.Cancelled)+endReasons(st.CancelledBy, "", st.Cancelled))
	}
	if len(parts) == 0 {
		return "none failed"
	}
	return strings.Join(parts, ", ")
}

// endReasons words counts by end_reason, most frequent first, leaving skip
// out: " (2 base moved, 1 base red)", "" when there are none (WP-1707).
// total is every row of the state: rows with no end_reason (from before
// it was stored) are the "unrecorded" rest, so the parts add up.
func endReasons(by map[string]int, skip string, total int) string {
	why := slices.DeleteFunc(slices.Collect(maps.Keys(by)), func(r string) bool { return r == skip })
	rest := total
	for _, n := range by {
		rest -= n
	}
	if len(by) == 0 {
		rest = 0 // none has a reason: nothing to add up
	}
	if len(why) == 0 && rest <= 0 {
		return ""
	}
	slices.SortFunc(why, func(a, b string) int {
		return stdcmp.Or(by[b]-by[a], strings.Compare(a, b))
	})
	for i, r := range why {
		why[i] = fmt.Sprintf("%d %s", by[r], endReasonWords(r))
	}
	if rest > 0 {
		why = append(why, fmt.Sprintf("%d unrecorded", rest))
	}
	return " (" + strings.Join(why, ", ") + ")"
}

// endReasonWords words a candidate's end_reason for people.
func endReasonWords(r string) string { return strings.ReplaceAll(r, "_", " ") }

// JobFates says how a job's runs that didn't pass ended: "2 failed, 1
// cancelled, 6 stopped when e2e failed".
func JobFates(j CIDoctorJob) string {
	out := fmt.Sprintf("%d failed, %d cancelled", j.Failure, j.Cancelled)
	if j.StoppedByFailure > 0 {
		out += fmt.Sprintf(", %d stopped when %s failed", j.StoppedByFailure, stdcmp.Or(j.StoppedBy, "another job"))
	}
	if j.FailedAfter > 0 {
		out += fmt.Sprintf(", %d failed after %s failed", j.FailedAfter, stdcmp.Or(j.FailedAfterBy, "another job"))
	}
	if j.Conflicts > 0 {
		out += fmt.Sprintf(", %d on stack conflicts", j.Conflicts)
	}
	if j.QueueCancelled > 0 {
		out += fmt.Sprintf(", %d stack runs the merge queue dropped", j.QueueCancelled)
	}
	return out
}

// queuedRound reads babysit round job id: nil unless a runner hasn't taken
// it. The count of jobs ahead is -1 when it can't be read.
func (s *Service) queuedRound(ctx context.Context, id int64, now time.Time) *CIQueuedRound {
	if id == 0 {
		return nil
	}
	j, err := scanJob(s.db.R.QueryRowContext(ctx, `SELECT `+jobCols+` FROM runner_jobs j LEFT JOIN users cu ON cu.id = j.created_by WHERE j.id = ?`, id))
	if err != nil || j.State != "queued" {
		return nil
	}
	return &CIQueuedRound{Job: id, Since: j.CreatedAt, For: max(0, int64(now.Sub(j.CreatedAt).Seconds())), Ahead: s.aheadOf(ctx, j), Why: s.queuedWhy(ctx, j)}
}
