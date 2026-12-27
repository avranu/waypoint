package core

import (
	stdcmp "cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

const (
	ciBackfillKey      = "ci_history_backfill:"
	ciRetierKey        = "ci_history_retier:"
	ciDefaultBranchKey = "ci_default_branch:"
	ciBackfillPages    = 200
	ciRetierBatch      = 200
	ciHistoryMaxDays   = 730
	ciHistoryDefault   = 30
	ciHistoryCompare   = 7 * 24 * time.Hour
	ciHistoryJobsMax   = 25
	ciHistoryWeekFrom  = 120
)

// ciHistoryBusy keeps two scheduled reads or backfills from overlapping.
var ciHistoryBusy, ciBackfillBusy, ciRetierBusy atomic.Bool

// recordCIHistory keeps the finished runs and tasks of a fresh read.
func (s *Service) recordCIHistory(ctx context.Context, forgeID int64, repo string, tasks []ActionTask, runs map[int64]ActionRun) error {
	errRuns := s.recordCIRuns(ctx, forgeID, repo, runs)
	if errRuns != nil {
		s.log.WarnContext(ctx, "record CI runs", "repo", repo, "err", errRuns)
	}
	errTasks := s.recordCITasks(ctx, forgeID, repo, tasks, runs)
	if errTasks != nil {
		s.log.WarnContext(ctx, "record CI jobs", "repo", repo, "err", errTasks)
	}
	return errors.Join(errRuns, errTasks)
}

func (s *Service) recordCIRuns(ctx context.Context, forgeID int64, repo string, runs map[int64]ActionRun) error {
	if len(runs) == 0 {
		return nil
	}
	tx, err := s.db.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, r := range runs {
		if ciPending(r.Status) || !validTime(r.Created) {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO ci_runs(forge_id, repo, number, workflow, event, ref, sha, title, tier, status, created_at, started_at, stopped_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(forge_id, repo, number) DO UPDATE SET status = excluded.status, started_at = excluded.started_at, stopped_at = excluded.stopped_at`,
			forgeID, repo, r.Index, r.WorkflowID, r.Event, r.PrettyRef, r.CommitSHA, r.Title, r.tier(), r.Status,
			r.Created.UnixMilli(), msOrNil(r.Started), msOrNil(r.Stopped)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func msOrNil(t time.Time) any {
	if !validTime(t) {
		return nil
	}
	return t.UnixMilli()
}

// recordCITasks keeps the finished tasks not kept yet, each with how long
// it waited for a runner: from when it was ready (its run was made, or the
// last task of its run before it ended, as the board reckons) to its start.
// A run's creation comes from runs, else from ci_runs.
func (s *Service) recordCITasks(ctx context.Context, forgeID int64, repo string, tasks []ActionTask, runs map[int64]ActionRun) error {
	var done []ActionTask
	first := time.Time{}
	for _, t := range tasks {
		if ciPending(t.Status) || !validTime(t.Started) || !validTime(t.Updated) {
			continue
		}
		done = append(done, t)
		if first.IsZero() || t.Started.Before(first) {
			first = t.Started
		}
	}
	if len(done) == 0 {
		return nil
	}
	kept := map[int64]bool{}
	rows, err := s.db.R.QueryContext(ctx, `SELECT task_id FROM ci_jobs WHERE forge_id = ? AND repo = ? AND started_at >= ?`, forgeID, repo, first.UnixMilli())
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			kept[id] = true
		}
	}
	rows.Close()
	done = slices.DeleteFunc(done, func(t ActionTask) bool { return kept[t.ID] })
	if len(done) == 0 {
		return nil
	}
	created := map[int64]time.Time{}
	for _, t := range done {
		if _, ok := created[t.RunNumber]; ok {
			continue
		}
		if r, ok := runs[t.RunNumber]; ok && validTime(r.Created) {
			created[t.RunNumber] = r.Created
			continue
		}
		var ms int64
		switch err := s.db.R.QueryRowContext(ctx, `SELECT created_at FROM ci_runs WHERE forge_id = ? AND repo = ? AND number = ?`, forgeID, repo, t.RunNumber).Scan(&ms); {
		case err == nil:
			created[t.RunNumber] = msTime(ms)
		case errors.Is(err, sql.ErrNoRows):
			created[t.RunNumber] = time.Time{}
		default:
			return err
		}
	}
	byRun := map[int64][]ActionTask{}
	for _, t := range tasks {
		byRun[t.RunNumber] = append(byRun[t.RunNumber], t)
	}
	drafts, err := s.keptDraftRuns(ctx, forgeID, repo, done, runs)
	if err != nil {
		return err
	}
	tiers := ciHistory{runs: runs, draftRuns: drafts}
	tx, err := s.db.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, t := range done {
		var wait any
		if ready := created[t.RunNumber]; validTime(ready) {
			for _, o := range byRun[t.RunNumber] {
				if o.ID != t.ID && !ciPending(o.Status) && o.Updated.Before(t.Created) && o.Updated.After(ready) {
					ready = o.Updated
				}
			}
			wait = int64(max(0, t.Started.Sub(ready).Seconds()))
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO ci_jobs(forge_id, repo, task_id, run_number, workflow, name, event, ref, sha, tier, status, started_at, ended_at, wait_s)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
			forgeID, repo, t.ID, t.RunNumber, t.WorkflowID, t.Name, t.Event, t.Branch, t.SHA, tiers.tierOf(t), t.Status,
			t.Started.UnixMilli(), max(t.Updated.UnixMilli(), t.Started.UnixMilli()), wait); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// keptDraftRuns finds which runs named by tasks but missing from runs are
// kept at the draft tier.
func (s *Service) keptDraftRuns(ctx context.Context, forgeID int64, repo string, tasks []ActionTask, runs map[int64]ActionRun) (map[int64]bool, error) {
	out := map[int64]bool{}
	var lo, hi int64
	for _, t := range tasks {
		if _, ok := runs[t.RunNumber]; ok {
			continue
		}
		if lo == 0 || t.RunNumber < lo {
			lo = t.RunNumber
		}
		hi = max(hi, t.RunNumber)
	}
	if hi == 0 {
		return out, nil
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT number FROM ci_runs WHERE forge_id = ? AND repo = ? AND number BETWEEN ? AND ? AND tier = ?`, forgeID, repo, lo, hi, ciDraftTier)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out[n] = true
	}
	return out, rows.Err()
}

// RecordCIHistory reads each attached repo's recent runs and tasks, which
// keeps the finished ones, so the history has no holes while nobody looks
// at the CI page; then re-runs a base branch's runner-fault failures
// (WP-551) and keeps the test evidence of finished jobs (WP-704).
func (s *Service) RecordCIHistory(ctx context.Context) {
	cl, ok := s.Forges.(ForgeActions)
	if !ok {
		jobSkip(ctx, "the forge client cannot read CI runs")
		return
	}
	if !ciHistoryBusy.CompareAndSwap(false, true) {
		jobBusy(ctx, "the last pass is still going")
		return
	}
	defer ciHistoryBusy.Store(false)
	repos, err := s.ciRepos(ctx)
	if err != nil {
		s.log.WarnContext(ctx, "CI history: list repos", "err", err)
		return
	}
	direct := func(fn func() error) error { return fn() }
	for _, r := range repos {
		if r.forge.token == "" || ctx.Err() != nil {
			continue
		}
		key := ciGateKey(r.forge.ID, r.repo)
		s.ciBoard.mu.Lock()
		idle := s.ciBoard.idle(key, s.now(), false)
		s.ciBoard.mu.Unlock()
		// Where nothing has run, the forge isn't asked for runs and tasks
		// until ciIdleReread (WP-1980). What the kept jobs still owe (their
		// logs, the limits) goes on every pass; it asks nothing when
		// nothing is owed.
		var h *ciHistory
		if !idle {
			h = s.ciRepoHistory(ctx, cl, r.forge, r.repo, direct)
			if h.err != nil {
				if noActions(h.err) {
					s.noteCIHistoryRead(key, h, false)
				}
				if !errors.Is(h.err, ErrNotFound) {
					s.log.Debug("CI history: read", "repo", r.repo, "err", h.err)
				}
				continue
			}
		}
		if err := s.readStepFailed(ctx, r.forge, r.repo); err != nil && ctx.Err() == nil {
			s.log.Debug("CI history: read cancelled jobs' logs", "repo", r.repo, "err", err)
		}
		if h != nil {
			// a base branch still owed a re-run or a task keeps its repo read
			workLeft := s.checkBaseFaults(ctx, r.forge, r.repo, h.runs)
			if s.checkMainRecovery(ctx, r.forge, r.repo, h.runs) {
				workLeft = true
			}
			s.noteCIHistoryRead(key, h, workLeft)
			s.recordDefaultBranch(ctx, r.forge, r.repo)
		}
		if err := s.readCIEvidence(ctx, r.forge, r.repo); err != nil && ctx.Err() == nil {
			s.log.Debug("CI history: read jobs' evidence", "repo", r.repo, "err", err)
		}
		s.watchCILimits(ctx, r.forge, r.repo)
	}
}

// recordDefaultBranch caches a repo's default branch in server_settings so
// CIHistory can classify default-branch runs even when ci_coverage is empty.
func (s *Service) recordDefaultBranch(ctx context.Context, f *Forge, repo string) {
	def := strings.TrimPrefix(s.defaultBranchOf(ctx, f, repo), "refs/heads/")
	if def == "" {
		return
	}
	key := ciDefaultBranchKey + strconv.FormatInt(f.ID, 10) + "|" + strings.ToLower(repo)
	var cur string
	if s.db.R.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key = ?`, key).Scan(&cur) == nil && cur == def {
		return
	}
	if _, err := s.db.W.ExecContext(ctx, `INSERT INTO server_settings(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, def); err != nil {
		s.log.WarnContext(ctx, "best-effort write failed", "err", err)
	}
}

// BackfillCIHistory reads, once per repo, every run and task the forge
// still lists (up to ciBackfillPages pages of each), so the history starts
// before Waypoint began keeping it. A repo whose read fails is tried again
// the next hour.
func (s *Service) BackfillCIHistory(ctx context.Context) {
	cl, ok := s.Forges.(ForgeActions)
	if !ok {
		jobSkip(ctx, "the forge client cannot read CI runs")
		return
	}
	if !ciBackfillBusy.CompareAndSwap(false, true) {
		jobBusy(ctx, "the last backfill is still going")
		return
	}
	defer ciBackfillBusy.Store(false)
	repos, err := s.ciRepos(ctx)
	if err != nil {
		s.log.WarnContext(ctx, "CI history backfill: list repos", "err", err)
		return
	}
	for _, r := range repos {
		if r.forge.token == "" || ctx.Err() != nil {
			continue
		}
		key := ciBackfillKey + strconv.FormatInt(r.forge.ID, 10) + "|" + strings.ToLower(r.repo)
		var v string
		if s.db.R.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key = ?`, key).Scan(&v) == nil {
			continue
		}
		runs, tasks, err := s.ciBackfillRead(ctx, cl, r.forge, r.repo)
		if err != nil && !errors.Is(err, ErrNotFound) {
			s.log.WarnContext(ctx, "CI history backfill", "repo", r.repo, "err", err)
			continue
		}
		if s.recordCIHistory(ctx, r.forge.ID, r.repo, tasks, runs) != nil {
			continue
		}
		var oldest time.Time
		if len(tasks) >= ciBackfillPages*50 {
			oldest = tasks[len(tasks)-1].Created
		}
		s.noteCIWhole(ctx, r.forge.ID, r.repo, oldest)
		if _, err := s.db.W.ExecContext(ctx, `INSERT INTO server_settings(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			key, itoa64(s.nowMS())); err != nil {
			s.log.WarnContext(ctx, "best-effort write failed", "err", err)
		}
		s.log.Info("CI history backfilled", "repo", r.repo, "runs", len(runs), "tasks", len(tasks))
	}
}

func (s *Service) ciBackfillRead(ctx context.Context, cl ForgeActions, f *Forge, repo string) (map[int64]ActionRun, []ActionTask, error) {
	runs, err := ciAllRuns(ctx, cl, f, repo)
	if err != nil {
		return nil, nil, err
	}
	var tasks []ActionTask
	seen := map[int64]bool{}
	for page := 1; page <= ciBackfillPages; page++ {
		list, err := cl.ActionTasks(ctx, f, repo, nil, page, 50)
		if err != nil {
			return nil, nil, err
		}
		for _, t := range list {
			if !seen[t.ID] {
				seen[t.ID] = true
				tasks = append(tasks, t)
			}
		}
		if len(list) < 50 {
			break
		}
	}
	return runs, tasks, nil
}

// ciAllRuns reads every run the forge still lists, up to ciBackfillPages.
func ciAllRuns(ctx context.Context, cl ForgeActions, f *Forge, repo string) (map[int64]ActionRun, error) {
	runs := map[int64]ActionRun{}
	for page := 1; page <= ciBackfillPages; page++ {
		list, err := cl.ActionRuns(ctx, f, repo, nil, page, 50)
		if err != nil {
			return nil, err
		}
		for _, r := range list {
			runs[r.Index] = r
		}
		if len(list) < 50 {
			break
		}
	}
	return runs, nil
}

// RetierCIHistory corrects, once per repo, the tier of what was kept before
// WP-849, when no run was ever called a draft. It asks the forge which of the
// runs it still lists were started for a draft pull request and marks those
// runs, their jobs and their tests' results. It only moves rows from full to
// draft, so a run the forge no longer lists stays as it was. A repo whose
// read fails is tried again the next hour.
func (s *Service) RetierCIHistory(ctx context.Context) {
	cl, ok := s.Forges.(ForgeActions)
	if !ok {
		jobSkip(ctx, "the forge client cannot read CI runs")
		return
	}
	if !ciRetierBusy.CompareAndSwap(false, true) {
		jobBusy(ctx, "the last re-tier is still going")
		return
	}
	defer ciRetierBusy.Store(false)
	repos, err := s.ciRepos(ctx)
	if err != nil {
		s.log.WarnContext(ctx, "CI history re-tier: list repos", "err", err)
		return
	}
	for _, r := range repos {
		if r.forge.token == "" || ctx.Err() != nil {
			continue
		}
		key := ciRetierKey + strconv.FormatInt(r.forge.ID, 10) + "|" + strings.ToLower(r.repo)
		var v string
		if s.db.R.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key = ?`, key).Scan(&v) == nil {
			continue
		}
		runs, err := ciAllRuns(ctx, cl, r.forge, r.repo)
		if err != nil {
			s.log.WarnContext(ctx, "CI history re-tier: read runs", "repo", r.repo, "err", err)
			continue
		}
		var drafts []int64
		for n, run := range runs {
			if run.Draft {
				drafts = append(drafts, n)
			}
		}
		if err := s.markDraftRuns(ctx, r.forge.ID, r.repo, drafts, key); err != nil {
			s.log.WarnContext(ctx, "CI history re-tier", "repo", r.repo, "err", err)
			continue
		}
		s.log.Info("CI history re-tiered", "repo", r.repo, "runs", len(runs), "draft", len(drafts))
	}
}

// markDraftRuns moves a repo's kept runs to the draft tier, then notes that it
// was done. Other writers wait on each statement, so it isn't one transaction
// and a test's results are written a batch of tests at a time; a pass that
// stops part way is repeated whole, which changes only what's left.
func (s *Service) markDraftRuns(ctx context.Context, forgeID int64, repo string, numbers []int64, key string) error {
	if len(numbers) > 0 {
		list, err := json.Marshal(numbers)
		if err != nil {
			return err
		}
		if _, err := s.db.W.ExecContext(ctx, `UPDATE ci_runs SET tier = ? WHERE tier = '' AND forge_id = ? AND repo = ?
			AND number IN (SELECT value FROM json_each(?))`, ciDraftTier, forgeID, repo, string(list)); err != nil {
			return err
		}
		if _, err := s.db.W.ExecContext(ctx, `UPDATE ci_jobs SET tier = ? WHERE tier = '' AND forge_id = ? AND repo = ?
			AND run_number IN (SELECT value FROM json_each(?))`, ciDraftTier, forgeID, repo, string(list)); err != nil {
			return err
		}
		if err := s.markDraftTests(ctx, forgeID, repo); err != nil {
			return err
		}
	}
	_, err := s.db.W.ExecContext(ctx, `INSERT INTO server_settings(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, itoa64(s.nowMS()))
	return err
}

// markDraftTests moves to the draft tier the results of a repo's tests in its
// draft jobs. Nothing indexes ci_test_runs by job, so it walks them by test;
// the + keeps SQLite from seeking every test and job pair instead.
func (s *Service) markDraftTests(ctx context.Context, forgeID int64, repo string) error {
	rows, err := s.db.R.QueryContext(ctx, `SELECT id FROM ci_tests WHERE forge_id = ? AND repo = ?`, forgeID, repo)
	if err != nil {
		return err
	}
	defer rows.Close()
	var tests []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		tests = append(tests, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for batch := range slices.Chunk(tests, ciRetierBatch) {
		list, err := json.Marshal(batch)
		if err != nil {
			return err
		}
		if _, err := s.db.W.ExecContext(ctx, `UPDATE ci_test_runs SET tier = ? WHERE tier = ''
			AND test_id IN (SELECT value FROM json_each(?))
			AND +task_id IN (SELECT task_id FROM ci_jobs WHERE forge_id = ? AND repo = ? AND tier = ?)`,
			ciDraftTier, string(list), forgeID, repo, ciDraftTier); err != nil {
			return err
		}
	}
	return nil
}

// CIHistoryInput picks what CIHistory covers: one repo or all, how many
// days back, and day or week buckets.
type CIHistoryInput struct {
	Repo   string
	Days   int
	Bucket string // day, week; '' picks by Days
}

// CIHistory is how CI fared over time (the CI page's history, wp ci
// history). Durations are seconds; a nil percentile had no samples.
type CIHistory struct {
	GeneratedAt time.Time          `json:"generated_at"`
	From        time.Time          `json:"from"`
	To          time.Time          `json:"to"`
	Bucket      string             `json:"bucket"`
	Days        int                `json:"days"`
	Repo        string             `json:"repo,omitempty"`
	Repos       []string           `json:"repos"`           // the repos you can see that have history
	Since       *time.Time         `json:"since,omitempty"` // the oldest job kept of those
	Points      []CIHistoryPoint   `json:"points"`
	Now         CIHistoryStats     `json:"now"`    // the last seven days
	Before      CIHistoryStats     `json:"before"` // the seven before them
	Jobs        []CIHistoryJobDiff `json:"jobs"`   // most runner time now first
}

// CIHistoryStats is one bucket's or period's numbers.
type CIHistoryStats struct {
	From      time.Time `json:"from"`
	To        time.Time `json:"to"`
	Jobs      int       `json:"jobs"` // finished, not skipped
	Failed    int       `json:"failed"`
	Cancelled int       `json:"cancelled"`
	Busy      int64     `json:"busy"` // runner seconds
	WaitP50   *int64    `json:"wait_p50"`
	WaitP90   *int64    `json:"wait_p90"`
	// Full-tier runs (not the draft tier): how many finished, and the wall
	// time of the green ones, made to done, runner waits included.
	Runs   int    `json:"runs"`
	RunP50 *int64 `json:"run_p50"`
	RunP90 *int64 `json:"run_p90"`
	// Merges of the repos' pull requests, and the time each took in its
	// merge line: from its babysit's start (or opening), or the merge
	// before it when later, to its merge (as wp ci doctor reckons it).
	Merges   int    `json:"merges"`
	MergeP50 *int64 `json:"merge_p50"`
	// OpenMergeP50 is opened to merged, whole: what a pull request waited
	// from its opening, `wp pr flow` splits it by stage (WP-1910).
	OpenMergeP50 *int64 `json:"open_merge_p50"`
	// First-attempt CI pass rate: full-tier runs with a verdict (passed,
	// failed, or cancelled and known to have failed first: cancelledRunFate)
	// that passed on their first attempt: no job of the run failed before a
	// re-run in place (passedRunEarlier), no earlier run of the same
	// workflow+SHA didn't pass, and nothing re-ran its failed jobs
	// (ci_heads.manual_reruns, queue_stacks.reran) (WP-2520).
	FirstAttemptTotal  int      `json:"first_attempt_total,omitempty"`
	FirstAttemptPassed int      `json:"first_attempt_passed,omitempty"`
	FirstAttemptRate   *float64 `json:"first_attempt_rate,omitempty"`
	// FirstAttemptUnverified are the first attempts that ended cancelled
	// (the run, or the attempt a re-run in place then replaced) with nothing
	// kept to say whether a step failed first (a fail-fast failure) or they
	// were only stopped: the log isn't read yet, or the forge no longer has
	// it. They are in neither side of the rate, and are counted here so the
	// rate is never read as covering them.
	FirstAttemptUnverified int `json:"first_attempt_unverified,omitempty"`
	// Main-branch green rate: full-tier push runs on the default branch
	// with a verdict (as above) that passed (WP-2520).
	MainRuns       int      `json:"main_runs,omitempty"`
	MainRunsPassed int      `json:"main_runs_passed,omitempty"`
	MainGreenRate  *float64 `json:"main_green_rate,omitempty"`
	// MainRunsUnverified are the default-branch push runs that ended
	// cancelled with no verdict kept, as FirstAttemptUnverified.
	MainRunsUnverified int `json:"main_runs_unverified,omitempty"`
	// Revert / main-repair rate on the default branch: distinct revert
	// commits/PRs and red-to-green repair merges over default-branch push
	// landings (including pushes whose CI run was superseded/cancelled, since
	// the commit still landed on the default branch) (WP-2520).
	MainLandings     int      `json:"main_landings,omitempty"`
	Reverts          int      `json:"reverts,omitempty"`
	MainRepairs      int      `json:"main_repairs,omitempty"`
	RevertRepair     int      `json:"revert_repair,omitempty"`
	RevertRepairRate *float64 `json:"revert_repair_rate,omitempty"`
}

// CIHistoryPoint is one bucket.
type CIHistoryPoint struct {
	At time.Time `json:"at"`
	CIHistoryStats
}

// CIHistoryJobDiff is one job's full-tier numbers now and before.
type CIHistoryJobDiff struct {
	Repo         string `json:"repo"`
	Workflow     string `json:"workflow"`
	Name         string `json:"name"`
	Runs         int    `json:"runs"`
	Failed       int    `json:"failed"`
	P50          *int64 `json:"p50"`
	Busy         int64  `json:"busy"`
	BeforeRuns   int    `json:"before_runs"`
	BeforeFailed int    `json:"before_failed"`
	BeforeP50    *int64 `json:"before_p50"`
}

// ciStatsAcc gathers one bucket's samples.
type ciStatsAcc struct {
	st                       CIHistoryStats
	waits, runs, merge, open []float64
	mainRunKeys              map[string]bool
	revertKeys               map[string]bool
	repairKeys               map[string]bool
}

func newCIStatsAcc(from, to time.Time) *ciStatsAcc {
	return &ciStatsAcc{
		st:          CIHistoryStats{From: from, To: to},
		mainRunKeys: map[string]bool{},
		revertKeys:  map[string]bool{},
		repairKeys:  map[string]bool{},
	}
}

func (a *ciStatsAcc) done() CIHistoryStats {
	st := a.st
	st.WaitP50, st.WaitP90 = pctPtr(a.waits, 50), pctPtr(a.waits, 90)
	st.RunP50, st.RunP90 = pctPtr(a.runs, 50), pctPtr(a.runs, 90)
	st.MergeP50 = pctPtr(a.merge, 50)
	if len(a.open) > 0 {
		// The quantile wp pr flow prints, so the two agree.
		v := flowQuantile(a.open, .5)
		st.OpenMergeP50 = &v
	}
	if st.FirstAttemptTotal > 0 {
		v := float64(st.FirstAttemptPassed) / float64(st.FirstAttemptTotal)
		st.FirstAttemptRate = &v
	}
	if st.MainRuns > 0 {
		v := float64(st.MainRunsPassed) / float64(st.MainRuns)
		st.MainGreenRate = &v
	}
	st.Reverts = len(a.revertKeys)
	st.MainRepairs = len(a.repairKeys)
	if len(a.revertKeys) > 0 || len(a.repairKeys) > 0 {
		union := make(map[string]bool, len(a.revertKeys)+len(a.repairKeys))
		for k := range a.revertKeys {
			union[k] = true
		}
		for k := range a.repairKeys {
			union[k] = true
		}
		st.RevertRepair = len(union)
	}
	st.MainLandings = len(a.mainRunKeys)
	if st.MainLandings > 0 {
		v := float64(st.RevertRepair) / float64(st.MainLandings)
		st.RevertRepairRate = &v
	}
	return st
}

// ciRunJobs is what a run's full-tier jobs (ci_jobs) say of it. A re-run in
// place keeps the jobs of the attempt before it, so they are every attempt's.
type ciRunJobs struct {
	// failed: a job failed, or was cancelled after a step of its own failed
	// (step_failed = 1).
	failed bool
	// cancelled jobs; those of them whose log, read, shows they were only
	// stopped (step_failed = 0); and those whose log is still to be read
	// (step_failed NULL). The rest have a log the forge no longer serves
	// (step_failed = -1).
	cancelled, onlyStopped, unread int
}

// What a cancelled run was.
const (
	// ciCancelFailed: a job failed first and stopped the run (fail-fast).
	ciCancelFailed = iota
	// ciCancelStopped: nothing failed. A newer push, a person or the merge
	// line stopped it.
	ciCancelStopped
	// ciCancelUnverified: nothing kept says which.
	ciCancelUnverified
)

// cancelledRunFate says what a cancelled full-tier run was, from what is
// kept of it. On Forgejo a run that fails fast ends cancelled like one that
// was only stopped, and only a job's log tells the two apart
// (0120_ci_job_stopped.sql). So the run's own jobs are asked first, and what
// is known only of its commit never stands in for a log of its own, read or
// still to be read: a commit has other runs (another workflow, a re-run),
// which the merge line stops when its candidate there ends, whichever way.
//
//   - failed, when a job of it failed or its log shows a step failed first
//     (js.failed);
//   - stopped, when every cancelled job's log was read and shows it was only
//     stopped, or it never started (the forge gives it no start and no job
//     of it is kept: nothing ran, so nothing failed);
//   - unverified while a cancelled job's log is still to be read
//     (readStepFailed reads the newest of the doctor's window first): the log
//     is waited for, nothing answers in its place; one older than that window
//     may stay unverified;
//   - failed, when no log of its own is left to ask (none kept, or the forge
//     no longer has them) and proof says a job of it failed first
//     (commitFailed): a check Waypoint read as failed-then-stopped at its
//     commit, or the merge line's candidate there failed, and no other run
//     there can be the one that proof is of (ciCommitProof);
//   - unverified otherwise. Counting those as failures would call every
//     stopped run red, and dropping them silently would hide every fail-fast
//     failure whose log is gone, so they are counted apart.
//
// That the merge line dropped the candidate at its commit is no verdict: it
// says who stopped the run, not that no job of it had failed first.
func cancelledRunFate(js *ciRunJobs, started, commitFailed bool) int {
	switch {
	case js != nil && js.failed:
		return ciCancelFailed
	case js != nil && js.cancelled > 0 && js.onlyStopped == js.cancelled:
		return ciCancelStopped
	case js != nil && js.unread > 0:
		return ciCancelUnverified
	case js == nil && !started:
		return ciCancelStopped
	case commitFailed:
		return ciCancelFailed
	}
	return ciCancelUnverified
}

// commitProofWanted: nothing of a cancelled run's own says how it ended, so
// only proof of a failure at its commit could call it failed.
func commitProofWanted(js *ciRunJobs, started bool) bool {
	return cancelledRunFate(js, started, false) == ciCancelUnverified &&
		cancelledRunFate(js, started, true) == ciCancelFailed
}

// ciCommitProof is who, of the runs at one commit, proof of a failure there
// can be of.
type ciCommitProof struct {
	// own: a run there failed by its own word (it ended failed, or a job of
	// it did), so the proof is of that run.
	own bool
	// wanting: the cancelled runs there with no word of their own
	// (commitProofWanted).
	wanting int
}

// sole: the proof is of the one run there that wants it. With a run that
// failed on its own it is that run's, and with several wanting it nothing
// says which of them failed and which were stopped with it, so none of them
// is called failed on it: they stay unverified.
func (p *ciCommitProof) sole() bool {
	return p != nil && !p.own && p.wanting == 1
}

// passedRunEarlier says what came before the pass of a run that ended
// passed, from its own jobs: failed, when a job of it failed or was
// cancelled after a step of its own failed, so a re-run in place made it
// pass; unverified, when a job of it was cancelled and its log isn't read
// yet or the forge no longer has it, so nothing says whether the attempt
// before the re-run failed or was only stopped. Neither when no job of it
// was cancelled, or every one that was is read as only stopped: that attempt
// was no attempt, as a run that was only stopped is none (cancelledRunFate).
func passedRunEarlier(js *ciRunJobs) (failed, unverified bool) {
	switch {
	case js == nil:
		return false, false
	case js.failed:
		return true, false
	}
	return false, js.cancelled > js.onlyStopped
}

// isRevertTitle reports whether a pull request or commit title describes a
// revert commit (including Forgejo's "Merge pull request 'Revert ...'" form).
func isRevertTitle(title string) bool {
	s := strings.TrimSpace(title)
	if s == "" {
		return false
	}
	low := strings.ToLower(s)
	if strings.HasPrefix(low, "merge pull request '") {
		if rest, _, ok := strings.Cut(s[len("Merge pull request '"):], "'"); ok {
			s = strings.TrimSpace(rest)
			low = strings.ToLower(s)
		}
	}
	for _, p := range []string{"wip:", "draft:"} {
		if strings.HasPrefix(low, p) {
			s = strings.TrimSpace(s[len(p):])
			low = strings.ToLower(s)
		}
	}
	return strings.HasPrefix(low, "revert ") || strings.HasPrefix(low, "revert:") || strings.HasPrefix(low, "revert(")
}

func pctPtr(xs []float64, p float64) *int64 {
	if len(xs) == 0 {
		return nil
	}
	v := int64(percentile(xs, p))
	return &v
}

// ciBucketStart is the UTC day, or the Monday of its week, t falls in.
func ciBucketStart(t time.Time, bucket string) time.Time {
	d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	if bucket == "week" {
		d = d.AddDate(0, 0, -((int(d.Weekday()) + 6) % 7))
	}
	return d
}

func ciBucketNext(t time.Time, bucket string) time.Time {
	if bucket == "week" {
		return t.AddDate(0, 0, 7)
	}
	return t.AddDate(0, 0, 1)
}

// CIHistory buckets the kept runs, jobs and merges of the repos actor can
// see.
func (s *Service) CIHistory(ctx context.Context, actor *Actor, in CIHistoryInput) (*CIHistory, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	days := in.Days
	if days <= 0 {
		days = ciHistoryDefault
	}
	if days > ciHistoryMaxDays {
		return nil, invalid("days: at most %d", ciHistoryMaxDays)
	}
	bucket := in.Bucket
	switch bucket {
	case "":
		bucket = "day"
		if days >= ciHistoryWeekFrom {
			bucket = "week"
		}
	case "day", "week":
	default:
		return nil, invalid("bucket: day or week")
	}
	visible, err := s.ciVisibleRepos(ctx, actor)
	if err != nil {
		return nil, err
	}
	want := func(forgeID int64, repo string) (string, bool) {
		r, ok := visible[strconv.FormatInt(forgeID, 10)+"|"+strings.ToLower(repo)]
		name := r.repo
		if !ok || (in.Repo != "" && !strings.EqualFold(in.Repo, name)) {
			return "", false
		}
		return name, true
	}

	now := s.now().UTC()
	h := &CIHistory{GeneratedAt: now, Bucket: bucket, Days: days, Repo: in.Repo, Repos: []string{}, Points: []CIHistoryPoint{}, Jobs: []CIHistoryJobDiff{}}
	h.From = ciBucketStart(now.AddDate(0, 0, -(days-1)), bucket)
	h.To = now
	nowFrom, beforeFrom := now.Add(-ciHistoryCompare), now.Add(-2*ciHistoryCompare)
	from := h.From
	if beforeFrom.Before(from) {
		from = beforeFrom
	}

	rows, err := s.db.R.QueryContext(ctx, `SELECT forge_id, repo, min(started_at) FROM ci_jobs GROUP BY forge_id, repo`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var fid, first int64
		var repo string
		if err := rows.Scan(&fid, &repo, &first); err != nil {
			rows.Close()
			return nil, err
		}
		r, ok := visible[strconv.FormatInt(fid, 10)+"|"+strings.ToLower(repo)]
		if !ok {
			continue
		}
		name := r.repo
		if !slices.Contains(h.Repos, name) {
			h.Repos = append(h.Repos, name)
		}
		if _, ok := want(fid, repo); ok && (h.Since == nil || msTime(first).Before(*h.Since)) {
			h.Since = tptr(msTime(first))
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(h.Repos, func(a, b string) int { return stdcmp.Compare(strings.ToLower(a), strings.ToLower(b)) })

	var accs []*ciStatsAcc
	for t := h.From; t.Before(now); t = ciBucketNext(t, bucket) {
		end := ciBucketNext(t, bucket)
		if end.After(now) {
			end = now
		}
		accs = append(accs, newCIStatsAcc(t, end))
	}
	nowAcc := newCIStatsAcc(nowFrom, now)
	beforeAcc := newCIStatsAcc(beforeFrom, nowFrom)
	into := func(t time.Time) []*ciStatsAcc {
		var out []*ciStatsAcc
		if !t.Before(h.From) && t.Before(now) {
			i := 0
			if bucket == "day" {
				i = int(t.Sub(h.From) / (24 * time.Hour))
			} else {
				i = int(t.Sub(h.From) / (7 * 24 * time.Hour))
			}
			if i >= 0 && i < len(accs) {
				out = append(out, accs[i])
			}
		}
		switch {
		case !t.Before(nowFrom) && !t.After(now):
			out = append(out, nowAcc)
		case !t.Before(beforeFrom) && t.Before(nowFrom):
			out = append(out, beforeAcc)
		}
		return out
	}

	defaultBranches := map[string]string{}
	rows, err = s.db.R.QueryContext(ctx, `SELECT key, value FROM server_settings WHERE key >= ? AND key < ?`, ciDefaultBranchKey, ciDefaultBranchKey+"\xff")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			rows.Close()
			return nil, err
		}
		if v != "" {
			defaultBranches[strings.TrimPrefix(k, ciDefaultBranchKey)] = strings.TrimPrefix(v, "refs/heads/")
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	defaultChecked := map[string]bool{}
	isDefault := func(rk, ref string) bool {
		if defaultBranches[rk] == "" && !defaultChecked[rk] {
			defaultChecked[rk] = true
			if r, ok := visible[rk]; ok {
				if d := strings.TrimPrefix(s.defaultBranchOf(ctx, r.forge, r.repo), "refs/heads/"); d != "" {
					defaultBranches[rk] = d
				} else {
					var covRef string
					if err := s.db.R.QueryRowContext(ctx, ciHistoryCoverageDefaultSQL, r.forge.ID, r.repo).Scan(&covRef); err == nil && covRef != "" {
						defaultBranches[rk] = strings.TrimPrefix(covRef, "refs/heads/")
					}
				}
			}
		}
		return onDefaultBranch(strings.TrimPrefix(ref, "refs/heads/"), defaultBranches[rk])
	}

	lookback := from.Add(-7 * 24 * time.Hour)

	type jobAcc struct {
		CIHistoryJobDiff
		durs, before []float64
	}
	jobs := map[string]*jobAcc{}
	runJobs := map[string]*ciRunJobs{}
	rows, err = s.db.R.QueryContext(ctx, `SELECT forge_id, repo, run_number, workflow, name, tier, status, started_at, ended_at, wait_s, step_failed
		FROM ci_jobs WHERE started_at >= ? AND status != 'skipped'`, lookback.UnixMilli())
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var fid, runNum, started, ended int64
		var repo, workflow, name, tier, status string
		var wait, stepFailed sql.NullInt64
		if err := rows.Scan(&fid, &repo, &runNum, &workflow, &name, &tier, &status, &started, &ended, &wait, &stepFailed); err != nil {
			rows.Close()
			return nil, err
		}
		repoName, ok := want(fid, repo)
		if !ok {
			continue
		}
		rk := strconv.FormatInt(fid, 10) + "|" + strings.ToLower(repo)
		if tier == "" && runNum > 0 {
			rjk := rk + "|" + strconv.FormatInt(runNum, 10)
			js := runJobs[rjk]
			if js == nil {
				js = &ciRunJobs{}
				runJobs[rjk] = js
			}
			// A failed job, or one cancelled after a step of its own failed,
			// on a run that then passed is an attempt a re-run in place
			// replaced; a cancelled one says so only once its log is read
			// (passedRunEarlier, cancelledRunFate).
			if status == "failure" || (stepFailed.Valid && stepFailed.Int64 == 1) {
				js.failed = true
			}
			if status == "cancelled" {
				js.cancelled++
				switch {
				case !stepFailed.Valid:
					js.unread++
				case stepFailed.Int64 == 0:
					js.onlyStopped++
				}
			}
		}
		start := msTime(started)
		if start.Before(from) {
			continue
		}
		dur := float64(max(0, ended-started)) / 1000
		for _, a := range into(start) {
			a.st.Jobs++
			a.st.Busy += int64(dur)
			switch status {
			case "failure":
				a.st.Failed++
			case "cancelled":
				a.st.Cancelled++
			}
			if wait.Valid {
				a.waits = append(a.waits, float64(wait.Int64))
			}
		}
		if tier != "" || start.Before(beforeFrom) {
			continue
		}
		k := ciJobKey(repoName, workflow, name)
		j := jobs[k]
		if j == nil {
			j = &jobAcc{CIHistoryJobDiff: CIHistoryJobDiff{Repo: repoName, Workflow: workflow, Name: name}}
			jobs[k] = j
		}
		if start.Before(nowFrom) {
			j.BeforeRuns++
			if status == "failure" {
				j.BeforeFailed++
			}
			if status == "success" {
				j.before = append(j.before, dur)
			}
			continue
		}
		j.Runs++
		j.Busy += int64(dur)
		if status == "failure" {
			j.Failed++
		}
		if status == "success" {
			j.durs = append(j.durs, dur)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, j := range jobs {
		if j.Runs == 0 {
			continue
		}
		j.P50, j.BeforeP50 = pctPtr(j.durs, 50), pctPtr(j.before, 50)
		h.Jobs = append(h.Jobs, j.CIHistoryJobDiff)
	}
	slices.SortFunc(h.Jobs, func(a, b CIHistoryJobDiff) int {
		return stdcmp.Or(cmpInt64(b.Busy, a.Busy), stdcmp.Compare(a.Repo+a.Workflow+a.Name, b.Repo+b.Workflow+b.Name))
	})
	if len(h.Jobs) > ciHistoryJobsMax {
		h.Jobs = h.Jobs[:ciHistoryJobsMax]
	}

	revertMergeSHAs, err := s.ciHistoryMerges(ctx, from, lookback, want, isDefault, into)
	if err != nil {
		return nil, err
	}

	type ciRunRow struct {
		fid, num, created            int64
		began, stopped               sql.NullInt64
		rk, sk, workflow, event, ref string
		sha, title, status           string
	}
	var ciRuns []ciRunRow
	shaSeen := map[string]bool{}
	var runSHAs []string
	cancelledSHAs := map[string]bool{}
	rows, err = s.db.R.QueryContext(ctx, `SELECT forge_id, repo, number, workflow, event, ref, sha, title, status, created_at, started_at, stopped_at FROM ci_runs
		WHERE created_at >= ? AND tier = '' AND status IN ('success', 'failure', 'cancelled') ORDER BY created_at, number`, lookback.UnixMilli())
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r ciRunRow
		var repo string
		if err := rows.Scan(&r.fid, &repo, &r.num, &r.workflow, &r.event, &r.ref, &r.sha, &r.title, &r.status, &r.created, &r.began, &r.stopped); err != nil {
			rows.Close()
			return nil, err
		}
		if _, ok := want(r.fid, repo); !ok {
			continue
		}
		r.rk = strconv.FormatInt(r.fid, 10) + "|" + strings.ToLower(repo)
		if r.sha != "" {
			lo := strings.ToLower(r.sha)
			r.sk = r.rk + "|" + lo
			if r.status == "success" || r.status == "cancelled" {
				if !shaSeen[r.sha] {
					shaSeen[r.sha] = true
					runSHAs = append(runSHAs, r.sha)
				}
				if lo != r.sha && !shaSeen[lo] {
					shaSeen[lo] = true
					runSHAs = append(runSHAs, lo)
				}
				if r.status == "cancelled" {
					cancelledSHAs[r.sk] = true
				}
			}
		}
		ciRuns = append(ciRuns, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	aux, err := s.ciHistoryRunAux(ctx, runSHAs, cancelledSHAs, want)
	if err != nil {
		return nil, err
	}

	// Proof of a failure at a commit is of one run there, never of each
	// (cancelledRunFate).
	commitProof := map[string]*ciCommitProof{}
	for _, r := range ciRuns {
		if r.sk == "" {
			continue
		}
		js := runJobs[r.rk+"|"+strconv.FormatInt(r.num, 10)]
		own := r.status == "failure" || (js != nil && js.failed)
		wants := !own && r.status == "cancelled" && commitProofWanted(js, r.began.Valid && r.began.Int64 > 0)
		if !own && !wants {
			continue
		}
		p := commitProof[r.sk]
		if p == nil {
			p = &ciCommitProof{}
			commitProof[r.sk] = p
		}
		p.own = p.own || own
		if wants {
			p.wanting++
		}
	}

	type mainPrev struct {
		red bool
		sha string
	}
	prevMain := map[string]mainPrev{}
	priorFailedWFSHA := map[string]bool{}
	for _, r := range ciRuns {
		rk, sk := r.rk, r.sk
		num, created := r.num, r.created
		began, stopped := r.began, r.stopped
		workflow, event, ref, sha, title, status := r.workflow, r.event, r.ref, r.sha, r.title, r.status
		js := runJobs[rk+"|"+strconv.FormatInt(num, 10)]
		mainPush := event == "push" && isDefault(rk, ref)

		// On Forgejo a workflow that fails fast ends cancelled, its failed
		// job with it (WP-424), so a cancelled run is one of three things, and
		// which is asked of what is kept, never assumed (cancelledRunFate).
		// One with no verdict is in neither side of a rate: it is counted as
		// unverified beside them.
		effectiveFailed, unverified := status == "failure", false
		if status == "cancelled" {
			switch cancelledRunFate(js, began.Valid && began.Int64 > 0,
				sk != "" && (aux.selfStoppedSHA[sk] || aux.failedStacks[sk]) && commitProof[sk].sole()) {
			case ciCancelFailed:
				effectiveFailed = true
			case ciCancelUnverified:
				unverified = true
			}
		}
		counted := status == "success" || effectiveFailed

		wfSHAKey := ""
		if sha != "" {
			wfSHAKey = rk + "|" + workflow + "|" + strings.ToLower(sha)
		}
		// The first attempt of a workflow at a commit is its first run that
		// wasn't only stopped. Once that one didn't pass (it failed, a re-run
		// made it pass, or nothing says how it ended), no later run of the
		// two is a first attempt: a pass after an unverified cancel isn't
		// credited as one, as it isn't after a failure.
		//
		// A run that passed after a re-run in place is asked the same of the
		// attempt before it, never assumed: its failed jobs, or a re-run of
		// failed jobs recorded for its commit, say the first attempt failed;
		// a cancelled job whose log is read as only stopped says there was
		// none before the pass; one with no log read is unverified, in
		// neither side of the rate like a cancelled run with no verdict.
		hadPriorWFSHAFailure := wfSHAKey != "" && priorFailedWFSHA[wfSHAKey]
		earlierFailed, earlierUnverified := false, false
		if status == "success" {
			earlierFailed, earlierUnverified = passedRunEarlier(js)
		}
		reran := sk != "" && (aux.manualReruns[sk] > 0 || aux.candReruns[sk])
		firstPass := status == "success" && !hadPriorWFSHAFailure &&
			!earlierFailed && !earlierUnverified && !reran
		firstUnverified := unverified || (earlierUnverified && !reran)
		if ((counted && !firstPass) || unverified) && wfSHAKey != "" {
			priorFailedWFSHA[wfSHAKey] = true
		}

		at := msTime(created)
		isRepair := false
		if mainPush && counted {
			wfKey := rk + "|" + workflow
			if prev, ok := prevMain[wfKey]; ok && prev.red && status == "success" && prev.sha != "" && sha != "" && !sameSHA(prev.sha, sha) {
				isRepair = true
			}
			prevMain[wfKey] = mainPrev{red: effectiveFailed, sha: sha}
		}
		if at.Before(from) {
			continue
		}
		buckets := into(at)
		for _, a := range buckets {
			a.st.Runs++
			if status == "success" && stopped.Valid && stopped.Int64 > created {
				a.runs = append(a.runs, float64(stopped.Int64-created)/1000)
			}
		}
		if !hadPriorWFSHAFailure {
			for _, a := range buckets {
				switch {
				case firstUnverified:
					a.st.FirstAttemptUnverified++
				case counted:
					a.st.FirstAttemptTotal++
					if firstPass {
						a.st.FirstAttemptPassed++
					}
				}
			}
		}
		if mainPush {
			commitKey := rk + "|run|" + strconv.FormatInt(num, 10)
			if sha != "" {
				commitKey = rk + "|sha|" + strings.ToLower(sha)
			}
			revert := isRevertTitle(title) || revertMergeSHAs[commitKey]
			for _, a := range buckets {
				switch {
				case counted:
					a.st.MainRuns++
					if status == "success" {
						a.st.MainRunsPassed++
					}
				case unverified:
					a.st.MainRunsUnverified++
				}
				a.mainRunKeys[commitKey] = true
				if revert {
					a.revertKeys[commitKey] = true
				}
				if isRepair {
					a.repairKeys[commitKey] = true
				}
			}
		}
	}

	for i, a := range accs {
		h.Points = append(h.Points, CIHistoryPoint{At: accs[i].st.From, CIHistoryStats: a.done()})
	}
	h.Now, h.Before = nowAcc.done(), beforeAcc.done()
	return h, nil
}

const ciHistoryCoverageDefaultSQL = `SELECT ref FROM ci_coverage
	WHERE forge_id = ? AND repo = ? AND on_default = 1 ORDER BY updated_at DESC LIMIT 1`

const ciHistoryAuxChunk = 500

func ciHistoryHeadsBySHASQL(n int) string {
	// #nosec G202 -- placeholders only; values are bound
	return `SELECT id, forge_id, repo, sha, manual_reruns FROM ci_heads WHERE sha IN (` + kernel.Placeholders(n) + `)`
}

func ciHistorySelfStoppedChecksSQL(n int) string {
	// #nosec G202 -- placeholders only; values are bound
	return `SELECT DISTINCT head_id FROM ci_checks WHERE head_id IN (` + kernel.Placeholders(n) + `) AND description = ?`
}

func ciHistoryStacksBySHASQL(n int) string {
	// #nosec G202 -- placeholders only; values are bound
	return `SELECT forge_id, repo, commit_sha, state, reran FROM queue_stacks WHERE commit_sha IN (` + kernel.Placeholders(n) + `) AND (reran > 0 OR state = ?)`
}

type ciHistoryAux struct {
	manualReruns   map[string]int
	selfStoppedSHA map[string]bool
	candReruns     map[string]bool
	failedStacks   map[string]bool
}

// ciHistoryRunAux loads manual rerun, failed-then-stopped check, and merge-line
// stack evidence strictly for the commit SHAs present in the window's ci_runs.
// Looking up by SHA via indexes (ci_heads_sha, ci_checks PK, queue_stacks_commit)
// covers long-lived PR heads/stacks whose seen_at/created_at predates lookback
// without scanning growing tables.
func (s *Service) ciHistoryRunAux(ctx context.Context, shas []string, cancelledSHAs map[string]bool, want func(int64, string) (string, bool)) (ciHistoryAux, error) {
	aux := ciHistoryAux{
		manualReruns:   map[string]int{},
		selfStoppedSHA: map[string]bool{},
		candReruns:     map[string]bool{},
		failedStacks:   map[string]bool{},
	}
	if len(shas) == 0 {
		return aux, nil
	}
	headSK := map[int64]string{}
	var cancelledHeadIDs []int64
	for start := 0; start < len(shas); start += ciHistoryAuxChunk {
		chunk := shas[start:min(start+ciHistoryAuxChunk, len(shas))]
		args := make([]any, len(chunk))
		for i, sha := range chunk {
			args[i] = sha
		}
		// #nosec G202 -- placeholders only; values are bound
		rows, err := s.db.R.QueryContext(ctx, ciHistoryHeadsBySHASQL(len(chunk)), args...)
		if err != nil {
			return aux, err
		}
		for rows.Next() {
			var headID, fid int64
			var repo, sha string
			var manual int
			if err := rows.Scan(&headID, &fid, &repo, &sha, &manual); err != nil {
				rows.Close()
				return aux, err
			}
			if _, ok := want(fid, repo); !ok || sha == "" {
				continue
			}
			sk := strconv.FormatInt(fid, 10) + "|" + strings.ToLower(repo) + "|" + strings.ToLower(sha)
			if manual > 0 {
				aux.manualReruns[sk] = manual
			}
			if cancelledSHAs[sk] {
				if _, seen := headSK[headID]; !seen {
					headSK[headID] = sk
					cancelledHeadIDs = append(cancelledHeadIDs, headID)
				}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return aux, err
		}

		// A candidate the line dropped (stackCancelled) is not read: its state
		// says the line stopped its runs, not how they stood (cancelledRunFate).
		stackArgs := append(args, stackFailed)
		// #nosec G202 -- placeholders only; values are bound
		rows, err = s.db.R.QueryContext(ctx, ciHistoryStacksBySHASQL(len(chunk)), stackArgs...)
		if err != nil {
			return aux, err
		}
		for rows.Next() {
			var fid, reran int64
			var repo, sha, state string
			if err := rows.Scan(&fid, &repo, &sha, &state, &reran); err != nil {
				rows.Close()
				return aux, err
			}
			if _, ok := want(fid, repo); !ok || sha == "" {
				continue
			}
			sk := strconv.FormatInt(fid, 10) + "|" + strings.ToLower(repo) + "|" + strings.ToLower(sha)
			if reran > 0 {
				aux.candReruns[sk] = true
			}
			if state == stackFailed {
				aux.failedStacks[sk] = true
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return aux, err
		}
	}
	for start := 0; start < len(cancelledHeadIDs); start += ciHistoryAuxChunk {
		chunk := cancelledHeadIDs[start:min(start+ciHistoryAuxChunk, len(cancelledHeadIDs))]
		args := append(kernel.Int64Args(chunk), failedThenStopped)
		// #nosec G202 -- placeholders only; values are bound
		rows, err := s.db.R.QueryContext(ctx, ciHistorySelfStoppedChecksSQL(len(chunk)), args...)
		if err != nil {
			return aux, err
		}
		for rows.Next() {
			var headID int64
			if err := rows.Scan(&headID); err != nil {
				rows.Close()
				return aux, err
			}
			if sk, ok := headSK[headID]; ok {
				aux.selfStoppedSHA[sk] = true
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return aux, err
		}
	}
	return aux, nil
}

// ciHistoryMerges buckets merged pull requests and returns the set of
// default-branch revert merge SHAs across [lookback, now] (keyed like
// ci_runs's commitKey) so CIHistory attributes each revert to the bucket
// holding its push run even when merged_at and created_at straddle a bucket
// or window boundary.
func (s *Service) ciHistoryMerges(ctx context.Context, from, lookback time.Time, want func(int64, string) (string, bool), isDefault func(string, string) bool, into func(time.Time) []*ciStatsAcc) (map[string]bool, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT p.forge_id, p.repo, p.base_ref, p.title, p.merge_sha, p.merged_at,
		  coalesce((SELECT min(b.created_at) FROM babysits b WHERE b.pr_id = p.id), 0), coalesce(p.opened_at, p.updated_at)
		FROM pull_requests p WHERE p.state = 'merged' AND p.merged_at >= ?
		ORDER BY p.merged_at`, lookback.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	last := map[string]int64{}
	revertMergeSHAs := map[string]bool{}
	for rows.Next() {
		var fid, merged, start, opened int64
		var repo, base, title, mergeSHA string
		if err := rows.Scan(&fid, &repo, &base, &title, &mergeSHA, &merged, &start, &opened); err != nil {
			return nil, err
		}
		if _, ok := want(fid, repo); !ok {
			continue
		}
		rk := strconv.FormatInt(fid, 10) + "|" + strings.ToLower(repo)
		if mergeSHA != "" && isDefault(rk, base) && isRevertTitle(title) {
			revertMergeSHAs[rk+"|sha|"+strings.ToLower(mergeSHA)] = true
		}
		line := rk + "|" + base
		openedAt := opened
		begin := stdcmp.Or(start, opened)
		if prev, ok := last[line]; ok && prev > begin {
			begin = prev
		}
		last[line] = merged
		at := msTime(merged)
		if at.Before(from) {
			continue
		}
		for _, a := range into(at) {
			a.st.Merges++
			if merged > begin {
				a.merge = append(a.merge, float64(merged-begin)/1000)
			}
			if merged > openedAt {
				a.open = append(a.open, float64(merged-openedAt)/1000)
			}
		}
	}
	return revertMergeSHAs, rows.Err()
}

// ciWholeKey + forge id|repo in server_settings is "from|to" (ms; 0 for
// from: since the first job): the jobs kept of the repo have no hole
// between them, as far as the reads tell.
const ciWholeKey = "ci_history_whole:"

// noteCIWhole records a read that kept every finished job of the repo from
// oldest (zero: from the first) until now, and returns since when the kept
// jobs have no hole: a read that reaches back to the last one carries its
// start on, one that doesn't (Waypoint was down longer than the read
// reaches) starts over. Kept jobs a hole cuts off are left out of the
// board's last day rather than counted short.
func (s *Service) noteCIWhole(ctx context.Context, forgeID int64, repo string, oldest time.Time) time.Time {
	suffix := itoa64(forgeID) + "|" + strings.ToLower(repo)
	from := oldest
	var v string
	switch err := s.db.R.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key = ?`, ciWholeKey+suffix).Scan(&v); {
	case err == nil:
		if pf, pt, ok := parseCIWhole(v); ok && !pt.Before(oldest) && pf.Before(from) {
			from = pf
		}
	case errors.Is(err, sql.ErrNoRows):
	default:
		s.log.WarnContext(ctx, "read CI history coverage", "repo", repo, "err", err)
		return oldest
	}
	fromMS := int64(0)
	if !from.IsZero() {
		fromMS = from.UnixMilli()
	}
	if _, err := s.db.W.ExecContext(ctx, `INSERT INTO server_settings(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		ciWholeKey+suffix, itoa64(fromMS)+"|"+itoa64(s.nowMS())); err != nil {
		s.log.WarnContext(ctx, "best-effort write failed", "err", err)
	}
	return from
}

func parseCIWhole(v string) (from, to time.Time, ok bool) {
	a, b, found := strings.Cut(v, "|")
	f, errF := strconv.ParseInt(a, 10, 64)
	t, errT := strconv.ParseInt(b, 10, 64)
	if !found || errF != nil || errT != nil {
		return time.Time{}, time.Time{}, false
	}
	if f > 0 {
		from = msTime(f)
	}
	return from, msTime(t), true
}

// keptCIJobs reads the repo's kept jobs that ran in the last day into h:
// those its read left out as kept, and every one's wait.
func (s *Service) keptCIJobs(ctx context.Context, forgeID int64, repo string, since time.Time, h *ciHistory) error {
	live := make(map[int64]bool, len(h.tasks))
	for _, t := range h.tasks {
		live[t.ID] = true
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT task_id, run_number, workflow, name, event, ref, sha, tier, status, started_at, ended_at, wait_s
		FROM ci_jobs WHERE forge_id = ? AND repo = ? AND started_at >= ? AND ended_at >= ?`,
		forgeID, repo, since.Add(-ciTaskLongest).UnixMilli(), since.UnixMilli())
	if err != nil {
		return err
	}
	defer rows.Close()
	h.kept, h.waits = nil, map[int64]int64{}
	for rows.Next() {
		var k ciKeptJob
		var started, ended int64
		var wait sql.NullInt64
		if err := rows.Scan(&k.ID, &k.RunNumber, &k.WorkflowID, &k.Name, &k.Event, &k.Branch, &k.SHA, &k.tier, &k.Status, &started, &ended, &wait); err != nil {
			return err
		}
		if wait.Valid {
			h.waits[k.ID] = wait.Int64
			k.wait = &wait.Int64
		}
		if live[k.ID] {
			continue
		}
		k.Started, k.Updated = msTime(started), msTime(ended)
		k.Created = k.Started
		h.kept = append(h.kept, k)
	}
	return rows.Err()
}
