package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/periodicreview"
)

// PeriodicHealthSnapshot is the deterministic point-in-time health snapshot
// with baseline deltas and rendered Markdown returned by HealthSnapshot
// (`wp report health`) and injected into periodic review prompts (WP-2355).
type PeriodicHealthSnapshot struct {
	Snapshot periodicreview.Snapshot `json:"snapshot"`
	Delta    periodicreview.Delta    `json:"delta"`
	Markdown string                  `json:"markdown"`
}

// HealthSnapshot collects a deterministic health snapshot for projectRef,
// compares it against the project's most recent completed periodic review run,
// and renders a compact Markdown summary.
func (s *Service) HealthSnapshot(ctx context.Context, actor *Actor, projectRef string, windowDays int) (*PeriodicHealthSnapshot, error) {
	p, err := s.projectByRef(ctx, s.db.R, projectRef)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleViewer); err != nil {
		return nil, err
	}
	if windowDays <= 0 {
		windowDays = 7
	}
	windowDays = min(max(windowDays, 1), 90)

	includeServerWide := actor.IsAdmin()
	snap := s.collectHealthSnapshot(ctx, p.ID, p.Key, windowDays, includeServerWide)
	prev := s.latestPeriodicSnapshot(ctx, p.ID, "", includeServerWide)
	delta := periodicreview.ComputeDelta(prev, snap)
	md := periodicreview.FormatSnapshotMarkdown(snap, delta)
	return &PeriodicHealthSnapshot{
		Snapshot: snap,
		Delta:    delta,
		Markdown: md,
	}, nil
}

func (s *Service) collectHealthSnapshot(ctx context.Context, projectID int64, projectKey string, windowDays int, includeServerWide bool) periodicreview.Snapshot {
	now := s.now()
	nowMS := now.UnixMilli()
	if windowDays <= 0 {
		windowDays = 7
	}
	cutoffMS := now.Add(-time.Duration(windowDays) * 24 * time.Hour).UnixMilli()
	cutoff24hMS := now.Add(-24 * time.Hour).UnixMilli()

	snap := periodicreview.Snapshot{
		ProjectKey: projectKey,
		CapturedAt: now,
		WindowDays: windowDays,
		ServerWide: includeServerWide,
	}

	recordErr := func(source string, err error) {
		if err != nil {
			snap.Errors = append(snap.Errors, periodicreview.CheckError{
				Source: source,
				Error:  err.Error(),
			})
		}
	}

	s.collectCISnapshot(ctx, projectID, nowMS, cutoffMS, cutoff24hMS, &snap.CI, recordErr)
	s.collectProblemsSnapshot(ctx, projectID, nowMS, cutoffMS, includeServerWide, &snap.Problems, &snap.Usage, recordErr)
	s.collectDuplicatesSnapshot(ctx, projectID, nowMS, cutoff24hMS, &snap.Duplicates, recordErr)
	s.collectStrandedSnapshot(ctx, projectID, nowMS, cutoff24hMS, &snap.Stranded, recordErr)
	s.collectReviewsSnapshot(ctx, projectID, nowMS, cutoffMS, &snap.Reviews, recordErr)
	s.collectRequestsSnapshot(ctx, projectID, nowMS, cutoffMS, &snap.Requests, recordErr)
	if includeServerWide {
		s.collectResourcesSnapshot(ctx, &snap.Resources)
	}
	s.collectUsageSnapshot(ctx, projectID, cutoffMS, includeServerWide, &snap.Usage, recordErr)
	s.collectBacklogSnapshot(ctx, projectID, nowMS, &snap.Backlog, recordErr)

	cfg, _, _, _, cfgErr := s.loadPeriodicReviewConfig(ctx, projectID)
	if cfgErr != nil {
		recordErr("heartbeats", cfgErr)
	} else {
		hbs, hbErr := s.collectPeriodicHeartbeats(ctx, projectID, cfg, now)
		if hbErr != nil {
			recordErr("heartbeats", hbErr)
		} else {
			snap.Heartbeats = hbs
		}
	}

	periodicreview.DetectAnomalies(&snap)
	return snap
}

func (s *Service) collectCISnapshot(
	ctx context.Context,
	projectID, nowMS, cutoffMS, cutoff24hMS int64,
	out *periodicreview.CISnapshot,
	recordErr func(string, error),
) {
	// Queued/pending CI runs come from open pull_requests with ci_state = 'pending'
	// (ci_runs only records runs once fetched/finished).
	err := s.db.R.QueryRowContext(ctx, `
		SELECT count(*)
		FROM pull_requests p
		JOIN project_repos pr ON pr.forge_id = p.forge_id AND lower(pr.repo) = lower(p.repo)
		WHERE pr.project_id = ?
			AND p.state IN ('open', 'draft')
			AND lower(p.ci_state) = 'pending'`,
		projectID,
	).Scan(&out.QueuedRuns)
	recordErr("ci.queued_runs", err)

	// What runs now, however long ago it started, comes from the CI board's read
	// of the forge: ci_runs keeps finished runs only (recordCIRuns).
	out.RunningRuns, err = s.ciRunningRuns(ctx, projectID)
	recordErr("ci.running_runs", err)

	// Finished runs of the last 24h, and how many of them failed.
	err = s.db.R.QueryRowContext(ctx, `
		SELECT
			count(*),
			coalesce(sum(CASE WHEN lower(r.status) IN ('failure','failed','error','timed_out') THEN 1 ELSE 0 END), 0)
		FROM ci_runs r
		JOIN project_repos pr ON pr.forge_id = r.forge_id AND lower(pr.repo) = lower(r.repo)
		WHERE pr.project_id = ? AND r.created_at >= ?`,
		projectID, cutoff24hMS,
	).Scan(&out.TotalRuns24h, &out.FailedRuns24h)
	recordErr("ci.runs", err)

	// Stalled merges: open PRs armed or queued for merge for > 2 hours.
	stalledBefore := nowMS - (2 * time.Hour).Milliseconds()
	err = s.db.R.QueryRowContext(ctx, `
		SELECT count(*)
		FROM pull_requests p
		JOIN project_repos pr ON pr.forge_id = p.forge_id AND lower(pr.repo) = lower(p.repo)
		WHERE pr.project_id = ?
			AND p.state = 'open'
			AND ((p.armed_at IS NOT NULL AND p.armed_at < ?) OR (p.queued_at IS NOT NULL AND p.queued_at < ?))`,
		projectID, stalledBefore, stalledBefore,
	).Scan(&out.StalledMerges)
	recordErr("ci.stalled_merges", err)

	// Queue wait seconds (ci_jobs.wait_s in window, falling back to ci_runs started_at - created_at).
	var waitVals []float64
	rows, err := s.db.R.QueryContext(ctx, `
		SELECT j.wait_s
		FROM ci_jobs j
		JOIN project_repos pr ON pr.forge_id = j.forge_id AND lower(pr.repo) = lower(j.repo)
		WHERE pr.project_id = ? AND j.started_at >= ? AND j.wait_s IS NOT NULL AND j.wait_s >= 0`,
		projectID, cutoffMS,
	)
	if err != nil {
		recordErr("ci.queue_wait", err)
	} else {
		for rows.Next() {
			var w int64
			if scanErr := rows.Scan(&w); scanErr != nil {
				recordErr("ci.queue_wait", scanErr)
				break
			}
			waitVals = append(waitVals, float64(w))
		}
		recordErr("ci.queue_wait", rows.Err())
		_ = rows.Close()
	}
	if len(waitVals) == 0 {
		rows2, err2 := s.db.R.QueryContext(ctx, `
			SELECT r.started_at - r.created_at
			FROM ci_runs r
			JOIN project_repos pr ON pr.forge_id = r.forge_id AND lower(pr.repo) = lower(r.repo)
			WHERE pr.project_id = ? AND r.created_at >= ? AND r.started_at IS NOT NULL AND r.started_at >= r.created_at`,
			projectID, cutoffMS,
		)
		if err2 != nil {
			recordErr("ci.queue_wait_runs", err2)
		} else {
			for rows2.Next() {
				var diffMS int64
				if scanErr := rows2.Scan(&diffMS); scanErr != nil {
					recordErr("ci.queue_wait_runs", scanErr)
					break
				}
				waitVals = append(waitVals, float64(diffMS)/1000.0)
			}
			recordErr("ci.queue_wait_runs", rows2.Err())
			_ = rows2.Close()
		}
	}
	out.QueueWaitP50Sec = percentileFloat64(waitVals, 50)
	out.QueueWaitP90Sec = percentileFloat64(waitVals, 90)

	// Run duration seconds (stopped_at - started_at).
	var durVals []float64
	rows, err = s.db.R.QueryContext(ctx, `
		SELECT r.stopped_at - r.started_at
		FROM ci_runs r
		JOIN project_repos pr ON pr.forge_id = r.forge_id AND lower(pr.repo) = lower(r.repo)
		WHERE pr.project_id = ? AND r.created_at >= ? AND r.started_at IS NOT NULL AND r.stopped_at IS NOT NULL AND r.stopped_at >= r.started_at`,
		projectID, cutoffMS,
	)
	if err != nil {
		recordErr("ci.run_duration", err)
	} else {
		for rows.Next() {
			var diffMS int64
			if scanErr := rows.Scan(&diffMS); scanErr != nil {
				recordErr("ci.run_duration", scanErr)
				break
			}
			durVals = append(durVals, float64(diffMS)/1000.0)
		}
		recordErr("ci.run_duration", rows.Err())
		_ = rows.Close()
	}
	out.RunDurationP50Sec = percentileFloat64(durVals, 50)
	out.RunDurationP90Sec = percentileFloat64(durVals, 90)

	// PR open-to-merge minutes.
	var mergeVals []float64
	rows, err = s.db.R.QueryContext(ctx, `
		SELECT p.merged_at - coalesce(p.opened_at, p.created_at)
		FROM pull_requests p
		JOIN project_repos pr ON pr.forge_id = p.forge_id AND lower(pr.repo) = lower(p.repo)
		WHERE pr.project_id = ? AND p.state = 'merged' AND p.merged_at IS NOT NULL AND p.merged_at >= ?
			AND coalesce(p.opened_at, p.created_at) > 0 AND p.merged_at >= coalesce(p.opened_at, p.created_at)`,
		projectID, cutoffMS,
	)
	if err != nil {
		recordErr("ci.open_to_merge", err)
	} else {
		for rows.Next() {
			var diffMS int64
			if scanErr := rows.Scan(&diffMS); scanErr != nil {
				recordErr("ci.open_to_merge", scanErr)
				break
			}
			mergeVals = append(mergeVals, float64(diffMS)/60000.0)
		}
		recordErr("ci.open_to_merge", rows.Err())
		_ = rows.Close()
	}
	out.OpenToMergeP50Min = percentileFloat64(mergeVals, 50)
	out.OpenToMergeP90Min = percentileFloat64(mergeVals, 90)

	// Top 5 slowest tests in window.
	rows, err = s.db.R.QueryContext(ctx, `
		SELECT t.name, t.package, MAX(tr.ms), COUNT(*)
		FROM ci_test_runs tr
		JOIN ci_tests t ON t.id = tr.test_id
		JOIN project_repos pr ON pr.forge_id = t.forge_id AND lower(pr.repo) = lower(t.repo)
		WHERE pr.project_id = ? AND tr.at >= ?
		GROUP BY t.id
		ORDER BY MAX(tr.ms) DESC
		LIMIT 5`,
		projectID, cutoffMS,
	)
	if err != nil {
		recordErr("ci.slowest_tests", err)
	} else {
		for rows.Next() {
			var st periodicreview.SlowTest
			var maxMS int64
			if scanErr := rows.Scan(&st.Name, &st.Package, &maxMS, &st.Count); scanErr != nil {
				recordErr("ci.slowest_tests", scanErr)
				break
			}
			st.DurationSec = math.Round(float64(maxMS)/100.0) / 10.0
			out.SlowestTests = append(out.SlowestTests, st)
		}
		recordErr("ci.slowest_tests", rows.Err())
		_ = rows.Close()
	}
}

// ciRunningRuns counts the workflow runs going on now in the project's repos.
// A repo whose forge has no token is never read, so it isn't an error here.
func (s *Service) ciRunningRuns(ctx context.Context, projectID int64) (int, error) {
	board, err := s.ciSnapshot(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, d := range board.repos {
		if !slices.ContainsFunc(d.ref.projects, func(p ciProject) bool { return p.id == projectID }) {
			continue
		}
		if d.err != nil && d.ref.forge.token != "" {
			errs = append(errs, fmt.Errorf("%s: %w", d.ref.repo, d.err))
		}
		for _, r := range d.active {
			if r.Status == "running" {
				n++
			}
		}
	}
	return n, errors.Join(errs...)
}

func (s *Service) collectProblemsSnapshot(
	ctx context.Context,
	projectID, nowMS, cutoffMS int64,
	includeServerWide bool,
	out *periodicreview.ProblemsSnapshot,
	usage *periodicreview.UsageSnapshot,
	recordErr func(string, error),
) {
	// Project-scoped active (unsettled) stalled background spells.
	var projectStalled int
	err := s.db.R.QueryRowContext(ctx, `
		SELECT count(*) FROM stalled_jobs
		WHERE project_id = ? AND settled_at IS NULL`,
		projectID,
	).Scan(&projectStalled)
	recordErr("problems.stalled_jobs", err)
	out.StalledJobs += projectStalled

	// Project-scoped stale babysits (>24h untouched while active).
	staleBefore := nowMS - (24 * time.Hour).Milliseconds()
	err = s.db.R.QueryRowContext(ctx, `
		SELECT count(*)
		FROM babysits b
		JOIN pull_requests p ON p.id = b.pr_id
		JOIN project_repos pr ON pr.forge_id = p.forge_id AND lower(pr.repo) = lower(p.repo)
		WHERE pr.project_id = ?
			AND b.state IN ('watching','working','waiting_review','ready')
			AND b.updated_at < ?`,
		projectID, staleBefore,
	).Scan(&out.StaleBabysits)
	recordErr("problems.stale_babysits", err)

	// Project-scoped stuck sessions (>24h since last_seen_at while active).
	err = s.db.R.QueryRowContext(ctx, `
		SELECT count(*)
		FROM agent_sessions
		WHERE project_id = ? AND state IN ('working','waiting') AND last_seen_at < ?`,
		projectID, staleBefore,
	).Scan(&out.StuckSessions)
	recordErr("problems.stuck_sessions", err)

	if !includeServerWide {
		return
	}

	// Unacked job_problems (total + top 5).
	err = s.db.R.QueryRowContext(ctx, `
		SELECT count(*) FROM job_problems WHERE acked_at IS NULL AND cleared_at IS NULL`,
	).Scan(&out.UnackedProblems)
	recordErr("problems.job_problems_count", err)

	rows, err := s.db.R.QueryContext(ctx, `
		SELECT id, source, target, level, message, count, first_at, last_at
		FROM job_problems
		WHERE acked_at IS NULL AND cleared_at IS NULL
		ORDER BY count DESC, last_at DESC
		LIMIT 5`,
	)
	if err != nil {
		recordErr("problems.job_problems", err)
	} else {
		for rows.Next() {
			var id, firstAt, lastAt int64
			var item periodicreview.ProblemItem
			if scanErr := rows.Scan(&id, &item.Kind, &item.Subject, &item.Severity, &item.Summary, &item.Count, &firstAt, &lastAt); scanErr != nil {
				recordErr("problems.job_problems", scanErr)
				break
			}
			item.ID = strconv.FormatInt(id, 10)
			item.FirstSeen = msTime(firstAt)
			item.LastSeen = msTime(lastAt)
			out.Problems = append(out.Problems, item)
		}
		recordErr("problems.job_problems", rows.Err())
		_ = rows.Close()
	}

	// Unhealthy job_health entries: the last run failed or crashed, or the job
	// is stuck by the job ledger's own rule (jobTrouble): one run, or runs
	// skipped because the last was still going, for longer than jobOverdue
	// allows its period. A job that is merely running or busy is healthy.
	rows, err = s.db.R.QueryContext(ctx, `
		SELECT name, period_ms, last_result, last_note, last_end, running_since, busy_since
		FROM job_health
		WHERE last_result IN ('failed','crashed') OR running_since IS NOT NULL OR busy_since IS NOT NULL
		ORDER BY name`)
	if err != nil {
		recordErr("problems.job_health", err)
	} else {
		for rows.Next() {
			var name, res, note string
			var periodMS int64
			var lastEnd, runSince, busySince sql.NullInt64
			if scanErr := rows.Scan(&name, &periodMS, &res, &note, &lastEnd, &runSince, &busySince); scanErr != nil {
				recordErr("problems.job_health", scanErr)
				break
			}
			overdueBefore := nowMS - jobOverdue(time.Duration(periodMS)*time.Millisecond).Milliseconds()
			item := periodicreview.JobHealthItem{Name: name, Status: res, LastError: note}
			if lastEnd.Valid {
				item.LastRunAt = msTime(lastEnd.Int64)
			}
			switch {
			case runSince.Valid && runSince.Int64 < overdueBefore:
				item.StalledSince = msTime(runSince.Int64)
			case busySince.Valid && busySince.Int64 < overdueBefore:
				item.StalledSince = msTime(busySince.Int64)
			case res != "failed" && res != "crashed":
				continue
			}
			// Failed or crashed jobs that aren't stuck are listed but not
			// counted as stalled.
			if !item.StalledSince.IsZero() {
				item.Status = jobStuck
				out.StalledJobs++
			}
			out.Jobs = append(out.Jobs, item)
		}
		recordErr("problems.job_health", rows.Err())
		_ = rows.Close()
	}

	// Stalled collectors & dropped session records.
	waitOldBefore := nowMS - (2 * time.Hour).Milliseconds()
	rows, err = s.db.R.QueryContext(ctx, `
		SELECT name, stalled_since, waiting, oldest_wait_at, last_output_at, coalesce(dropped, 0), coalesce(off, 0)
		FROM collector_health
		ORDER BY name`,
	)
	if err != nil {
		recordErr("problems.collector_health", err)
	} else {
		for rows.Next() {
			var name string
			var stalledSince, oldestWait, lastOut sql.NullInt64
			var waiting, dropped, off int
			if scanErr := rows.Scan(&name, &stalledSince, &waiting, &oldestWait, &lastOut, &dropped, &off); scanErr != nil {
				recordErr("problems.collector_health", scanErr)
				break
			}
			if dropped > 0 {
				out.DroppedSessions += dropped
			}
			isStalled := (stalledSince.Valid && off == 0) || (off == 0 && waiting > 0 && oldestWait.Valid && oldestWait.Int64 < waitOldBefore)
			if isStalled {
				out.StalledCollectors++
				ci := periodicreview.CollectorItem{
					Name:   name,
					Status: "stalled",
				}
				if lastOut.Valid {
					ci.LastOKAt = msTime(lastOut.Int64)
				}
				if oldestWait.Valid && nowMS > oldestWait.Int64 {
					ci.LagSec = math.Round(float64(nowMS-oldestWait.Int64)/100.0) / 10.0
				} else if stalledSince.Valid && nowMS > stalledSince.Int64 {
					ci.LagSec = math.Round(float64(nowMS-stalledSince.Int64)/100.0) / 10.0
				}
				out.Collectors = append(out.Collectors, ci)
			}
		}
		recordErr("problems.collector_health", rows.Err())
		_ = rows.Close()
	}

	// AI calls in window: rate limits, zero-token ok calls, failing (task, model) groups >= 2.
	var rateLimited, zeroTokOK int
	err = s.db.R.QueryRowContext(ctx, `
		SELECT
			coalesce(sum(CASE WHEN outcome IN ('rate_limit','quota') THEN 1 ELSE 0 END), 0),
			coalesce(sum(CASE WHEN outcome = 'ok' AND tokens_in = 0 AND tokens_out = 0 THEN 1 ELSE 0 END), 0)
		FROM ai_calls
		WHERE at >= ?`,
		cutoffMS,
	).Scan(&rateLimited, &zeroTokOK)
	recordErr("problems.ai_calls_summary", err)
	usage.RateLimit429Count += rateLimited

	// outcome is the latest failure's: SQLite takes a bare column from the row
	// that has the query's one max().
	rows, err = s.db.R.QueryContext(ctx, `
		SELECT task, model, COUNT(*), MAX(at), outcome
		FROM ai_calls
		WHERE at >= ? AND outcome != 'ok'
		GROUP BY task, model
		HAVING COUNT(*) >= 2
		ORDER BY COUNT(*) DESC
		LIMIT 10`,
		cutoffMS,
	)
	if err != nil {
		recordErr("problems.ai_calls_failures", err)
	} else {
		for rows.Next() {
			var af periodicreview.AITaskFailure
			var lastAt int64
			if scanErr := rows.Scan(&af.Kind, &af.Model, &af.Count, &lastAt, &af.LastError); scanErr != nil {
				recordErr("problems.ai_calls_failures", scanErr)
				break
			}
			af.LastAt = msTime(lastAt)
			out.AITaskFailures = append(out.AITaskFailures, af)
			out.FailingAITasks++
		}
		recordErr("problems.ai_calls_failures", rows.Err())
		_ = rows.Close()
	}
	if zeroTokOK > 0 {
		out.AITaskFailures = append(out.AITaskFailures, periodicreview.AITaskFailure{
			Kind:      "zero_token_ok",
			Count:     zeroTokOK,
			LastError: "ai_calls outcome=ok with 0 tokens_in and 0 tokens_out",
		})
		out.FailingAITasks++
	}
}

func (s *Service) collectDuplicatesSnapshot(
	ctx context.Context,
	projectID, nowMS, cutoff24hMS int64,
	out *periodicreview.DuplicatesSnapshot,
	recordErr func(string, error),
) {
	byKey := map[string]*periodicreview.DuplicateIssue{}
	order := []string{}
	ensure := func(key string) *periodicreview.DuplicateIssue {
		if d, ok := byKey[key]; ok {
			return d
		}
		d := &periodicreview.DuplicateIssue{IssueKey: key}
		byKey[key] = d
		order = append(order, key)
		return d
	}

	// Issues with >=2 agent_sessions started within 1 hour of each other or
	// overlapping in [started_at, coalesce(ended_at, now)] (avoids false positives
	// from legitimate retries hours apart).
	type sessSpan struct {
		cliID     string
		startedAt int64
		endedAt   int64
	}
	rows, err := s.db.R.QueryContext(ctx, `
		SELECT p.key || '-' || i.number, s.cli_id, s.started_at,
			coalesce(s.ended_at, CASE WHEN s.state = 'ended' THEN s.last_seen_at ELSE ? END)
		FROM agent_sessions s
		JOIN issues i ON i.id = s.issue_id
		JOIN projects p ON p.id = i.project_id
		WHERE i.project_id = ? AND s.started_at >= ?
		ORDER BY i.number ASC, s.started_at ASC, s.id ASC`,
		nowMS, projectID, cutoff24hMS,
	)
	if err != nil {
		recordErr("duplicates.sessions", err)
	} else {
		var issueOrder []string
		byIssue := map[string][]sessSpan{}
		for rows.Next() {
			var key string
			var sp sessSpan
			if scanErr := rows.Scan(&key, &sp.cliID, &sp.startedAt, &sp.endedAt); scanErr != nil {
				recordErr("duplicates.sessions", scanErr)
				break
			}
			if _, ok := byIssue[key]; !ok {
				issueOrder = append(issueOrder, key)
			}
			byIssue[key] = append(byIssue[key], sp)
		}
		recordErr("duplicates.sessions", rows.Err())
		_ = rows.Close()

		hourMS := time.Hour.Milliseconds()
		for _, key := range issueOrder {
			spans := byIssue[key]
			if len(spans) < 2 {
				continue
			}
			isDup := false
			maxEnd := spans[0].endedAt
			for idx := 1; idx < len(spans); idx++ {
				if spans[idx].startedAt-spans[idx-1].startedAt <= hourMS || spans[idx].startedAt <= maxEnd {
					isDup = true
					break
				}
				if spans[idx].endedAt > maxEnd {
					maxEnd = spans[idx].endedAt
				}
			}
			if !isDup {
				continue
			}
			out.DuplicateDispatchCount++
			d := ensure(key)
			d.SessionCount = len(spans)
			ids := make([]string, 0, min(len(spans), 5))
			for i := 0; i < len(spans) && i < 5; i++ {
				if spans[i].cliID != "" {
					ids = append(ids, spans[i].cliID)
				}
			}
			d.SessionIDs = ids
		}
	}

	// Issues linked to >1 open/draft pull_requests via external_links.
	rows, err = s.db.R.QueryContext(ctx, `
		SELECT p.key || '-' || i.number, COUNT(DISTINCT pr.id), group_concat(DISTINCT pr.number)
		FROM external_links el
		JOIN issues i ON i.id = el.issue_id
		JOIN projects p ON p.id = i.project_id
		JOIN pull_requests pr ON el.kind = 'pull'
			AND (el.url = pr.url OR (lower(el.repo) = lower(pr.repo) AND el.number = pr.number))
		WHERE i.project_id = ? AND pr.state IN ('open', 'draft')
		GROUP BY i.id
		HAVING COUNT(DISTINCT pr.id) > 1
		ORDER BY COUNT(DISTINCT pr.id) DESC, i.number ASC`,
		projectID,
	)
	if err != nil {
		recordErr("duplicates.prs", err)
	} else {
		for rows.Next() {
			var key, numsRaw string
			var cnt int
			if scanErr := rows.Scan(&key, &cnt, &numsRaw); scanErr != nil {
				recordErr("duplicates.prs", scanErr)
				break
			}
			out.DuplicatePRCount++
			d := ensure(key)
			d.OpenPRCount = cnt
			for _, part := range strings.Split(numsRaw, ",") {
				if n, parseErr := strconv.Atoi(strings.TrimSpace(part)); parseErr == nil && n > 0 {
					d.PRNumbers = append(d.PRNumbers, n)
				}
			}
			slices.Sort(d.PRNumbers)
		}
		recordErr("duplicates.prs", rows.Err())
		_ = rows.Close()
	}

	for _, key := range order {
		d := byKey[key]
		var parts []string
		if d.SessionCount > 1 {
			parts = append(parts, fmt.Sprintf("%d sessions in 24h", d.SessionCount))
		}
		if d.OpenPRCount > 1 {
			parts = append(parts, fmt.Sprintf("%d open PRs", d.OpenPRCount))
		}
		d.Detail = strings.Join(parts, ", ")
		out.Issues = append(out.Issues, *d)
	}
}

func (s *Service) collectStrandedSnapshot(
	ctx context.Context,
	projectID, nowMS, cutoff24hMS int64,
	out *periodicreview.StrandedSnapshot,
	recordErr func(string, error),
) {
	const maxSamples = 5
	cutoff30dMS := nowMS - (30 * 24 * time.Hour).Milliseconds()

	// Unpushed / unrecovered stranded_work rows for open issues in the last 30d.
	rows, err := s.db.R.QueryContext(ctx, `
		SELECT p.key || '-' || i.number, sw.branch, sw.top, sw.unpushed, sw.file_count, sw.why
		FROM stranded_work sw
		JOIN issues i ON i.id = sw.issue_id
		JOIN projects p ON p.id = i.project_id
		JOIN statuses st ON st.id = i.status_id
		WHERE i.project_id = ?
			AND sw.pushed = ''
			AND st.category NOT IN ('done', 'canceled')
			AND sw.at >= ?
		ORDER BY sw.at DESC`,
		projectID, cutoff30dMS,
	)
	if err != nil {
		recordErr("stranded.work", err)
	} else {
		for rows.Next() {
			var key, branch, top, why string
			var unpushed, fileCount int
			if scanErr := rows.Scan(&key, &branch, &top, &unpushed, &fileCount, &why); scanErr != nil {
				recordErr("stranded.work", scanErr)
				break
			}
			out.TotalStranded++
			kind := "branch_without_pr"
			switch {
			case unpushed > 0:
				out.UnpushedBranches++
				kind = "unpushed_branch"
			case fileCount > 0:
				out.DirtyIdleWorktrees++
				kind = "dirty_worktree"
			default:
				out.BranchesWithoutPR++
			}
			if len(out.Samples) < maxSamples {
				out.Samples = append(out.Samples, periodicreview.StrandedSample{
					Kind:     kind,
					IssueKey: key,
					Branch:   branch,
					Path:     top,
					Detail:   fmt.Sprintf("unpushed=%d dirty_files=%d why=%s", unpushed, fileCount, cmp(why, "stranded")),
				})
			}
		}
		recordErr("stranded.work", rows.Err())
		_ = rows.Close()
	}

	// In-progress issues untouched >24h with no active agent session.
	rows, err = s.db.R.QueryContext(ctx, `
		SELECT p.key || '-' || i.number, i.title
		FROM issues i
		JOIN projects p ON p.id = i.project_id
		JOIN statuses st ON st.id = i.status_id
		WHERE i.project_id = ?
			AND st.category = 'in_progress'
			AND i.updated_at < ?
			AND NOT EXISTS (
				SELECT 1 FROM agent_sessions s
				WHERE s.issue_id = i.id AND s.state IN ('working', 'waiting')
			)
		ORDER BY i.updated_at ASC`,
		projectID, cutoff24hMS,
	)
	if err != nil {
		recordErr("stranded.stale_in_progress", err)
	} else {
		for rows.Next() {
			var key, title string
			if scanErr := rows.Scan(&key, &title); scanErr != nil {
				recordErr("stranded.stale_in_progress", scanErr)
				break
			}
			out.TotalStranded++
			if len(out.Samples) < maxSamples {
				out.Samples = append(out.Samples, periodicreview.StrandedSample{
					Kind:     "stale_in_progress",
					IssueKey: key,
					Detail:   fmt.Sprintf("in_progress untouched >24h with no active session: %s", excerpt(title, 80)),
				})
			}
		}
		recordErr("stranded.stale_in_progress", rows.Err())
		_ = rows.Close()
	}

	// Done issues that still have open child issues.
	rows, err = s.db.R.QueryContext(ctx, `
		SELECT p.key || '-' || parent.number, COUNT(child.id)
		FROM issues parent
		JOIN projects p ON p.id = parent.project_id
		JOIN statuses pst ON pst.id = parent.status_id
		JOIN issues child ON child.parent_id = parent.id
		JOIN statuses cst ON cst.id = child.status_id
		WHERE parent.project_id = ?
			AND pst.category = 'done'
			AND cst.category NOT IN ('done', 'canceled')
		GROUP BY parent.id
		ORDER BY parent.number ASC`,
		projectID,
	)
	if err != nil {
		recordErr("stranded.done_with_open_child", err)
	} else {
		for rows.Next() {
			var key string
			var openChildren int
			if scanErr := rows.Scan(&key, &openChildren); scanErr != nil {
				recordErr("stranded.done_with_open_child", scanErr)
				break
			}
			out.DoneWithOpenChild++
			out.TotalStranded++
			if len(out.Samples) < maxSamples {
				out.Samples = append(out.Samples, periodicreview.StrandedSample{
					Kind:     "done_with_open_child",
					IssueKey: key,
					Detail:   fmt.Sprintf("marked done with %d open child issue(s)", openChildren),
				})
			}
		}
		recordErr("stranded.done_with_open_child", rows.Err())
		_ = rows.Close()
	}
}

func (s *Service) collectReviewsSnapshot(
	ctx context.Context,
	projectID, nowMS, cutoffMS int64,
	out *periodicreview.ReviewsSnapshot,
	recordErr func(string, error),
) {
	// work_log review rounds: interrupted or skipped in the window, and, however
	// long ago they began, the ones still pending or running past the time
	// Waypoint gives them. A round that is merely under way is not unfinished.
	var wlSkipped int
	err := s.db.R.QueryRowContext(ctx, `
		SELECT
			coalesce(sum(CASE
				WHEN state = 'interrupted' THEN created_at >= ?1
				WHEN state = 'pending' THEN created_at < ?2
				WHEN state = 'running' THEN coalesce(started_at, created_at) < ?3
				ELSE 0 END), 0),
			coalesce(sum(CASE WHEN state = 'skipped' AND created_at >= ?1 AND id NOT IN (SELECT round_id FROM review_quota_events WHERE round_id IS NOT NULL) THEN 1 ELSE 0 END), 0)
		FROM work_log
		WHERE project_id = ?4 AND kind = 'review' AND (created_at >= ?1 OR state IN ('pending','running'))`,
		cutoffMS, nowMS-reviewHoldPending.Milliseconds(), nowMS-reviewHoldRunning.Milliseconds(), projectID,
	).Scan(&out.UnfinishedRounds, &wlSkipped)
	recordErr("reviews.work_log", err)

	// review_quota_events skips and missing retros.
	var quotaSkipped int
	err = s.db.R.QueryRowContext(ctx, `
		SELECT
			coalesce(sum(CASE WHEN strategy = 'skipped_low_quota' THEN 1 ELSE 0 END), 0),
			coalesce(sum(CASE WHEN strategy = 'skipped_low_quota' AND retro_issue_id IS NULL THEN 1 ELSE 0 END), 0)
		FROM review_quota_events
		WHERE project_id = ? AND created_at >= ?`,
		projectID, cutoffMS,
	).Scan(&quotaSkipped, &out.SkipMissingRetro)
	recordErr("reviews.quota_events", err)
	out.SkipReviewCount = quotaSkipped + wlSkipped

	// PRs merged in window with zero work_log review rounds and zero code_audits.
	err = s.db.R.QueryRowContext(ctx, `
		SELECT count(*)
		FROM pull_requests p
		JOIN project_repos pr ON pr.forge_id = p.forge_id AND lower(pr.repo) = lower(p.repo)
		WHERE pr.project_id = ?
			AND p.state = 'merged'
			AND p.merged_at IS NOT NULL AND p.merged_at >= ?
			AND NOT EXISTS (SELECT 1 FROM code_audits ca WHERE ca.pr_id = p.id)
			AND NOT EXISTS (
				SELECT 1 FROM work_log wl
				JOIN external_links el ON el.issue_id = wl.issue_id AND el.kind = 'pull'
				WHERE wl.kind = 'review' AND wl.project_id = pr.project_id
					AND (el.url = p.url OR (lower(el.repo) = lower(p.repo) AND el.number = p.number))
			)`,
		projectID, cutoffMS,
	).Scan(&out.ZeroGateMerges)
	recordErr("reviews.zero_gate_merges", err)

	// CodeRabbit presence: only check if this project's repos show evidence of
	// CodeRabbit usage (historical CodeRabbit comment or coderabbit_deferred row).
	var hasCodeRabbit int
	err = s.db.R.QueryRowContext(ctx, `
		SELECT CASE WHEN EXISTS (
			SELECT 1
			FROM review_comments rc
			JOIN pull_requests p ON p.id = rc.pr_id
			JOIN project_repos pr ON pr.forge_id = p.forge_id AND lower(pr.repo) = lower(p.repo)
			WHERE pr.project_id = ?
				AND (lower(rc.author) LIKE '%coderabbit%' OR lower(rc.relay_author) LIKE '%coderabbit%')
		) OR EXISTS (
			SELECT 1
			FROM coderabbit_deferred cd
			JOIN pull_requests p ON p.id = cd.pr_id
			JOIN project_repos pr ON pr.forge_id = p.forge_id AND lower(pr.repo) = lower(p.repo)
			WHERE pr.project_id = ?
		) THEN 1 ELSE 0 END`,
		projectID, projectID,
	).Scan(&hasCodeRabbit)
	recordErr("reviews.coderabbit_evidence", err)
	if err == nil && hasCodeRabbit == 1 {
		err = s.db.R.QueryRowContext(ctx, `
			SELECT count(*)
			FROM pull_requests p
			JOIN project_repos pr ON pr.forge_id = p.forge_id AND lower(pr.repo) = lower(p.repo)
			WHERE pr.project_id = ?
				AND p.state IN ('open', 'merged')
				AND (coalesce(p.opened_at, p.created_at) >= ? OR (p.merged_at IS NOT NULL AND p.merged_at >= ?))
				AND NOT EXISTS (
					SELECT 1 FROM review_comments rc
					WHERE rc.pr_id = p.id
						AND (lower(rc.author) LIKE '%coderabbit%' OR lower(rc.relay_author) LIKE '%coderabbit%')
				)`,
			projectID, cutoffMS, cutoffMS,
		).Scan(&out.CodeRabbitMissing)
		recordErr("reviews.coderabbit", err)
	}

	// Forge sync lagging: repos with sync_issues enabled and stale/missing last_synced_at (>2h).
	syncBefore := nowMS - (2 * time.Hour).Milliseconds()
	err = s.db.R.QueryRowContext(ctx, `
		SELECT count(*)
		FROM project_repos
		WHERE project_id = ? AND sync_issues = 1 AND (last_synced_at IS NULL OR last_synced_at < ?)`,
		projectID, syncBefore,
	).Scan(&out.ForgeSyncLagging)
	recordErr("reviews.forge_sync", err)

	// Unexplained rejected code_audit_findings in window (blank or <8 char rationale).
	err = s.db.R.QueryRowContext(ctx, `
		SELECT count(*)
		FROM code_audit_findings f
		JOIN code_audits a ON a.id = f.audit_id
		WHERE a.project_id = ?
			AND f.state = 'rejected'
			AND coalesce(f.decided_at, a.created_at) >= ?
			AND length(trim(coalesce(f.note, ''))) < 8`,
		projectID, cutoffMS,
	).Scan(&out.RejectedUnexplained)
	recordErr("reviews.unexplained_rejections", err)

	// High-churn open PRs (>=4 audit/review rounds).
	rows, err := s.db.R.QueryContext(ctx, `
		SELECT p.number, p.title, p.state, coalesce(p.commits, 0),
			(SELECT count(*) FROM code_audits ca WHERE ca.pr_id = p.id) +
			(SELECT count(*) FROM work_log wl
			 JOIN external_links el ON el.issue_id = wl.issue_id AND el.kind = 'pull'
			 WHERE wl.kind = 'review' AND wl.project_id = pr.project_id
			   AND (el.url = p.url OR (lower(el.repo) = lower(p.repo) AND el.number = p.number))) AS rounds
		FROM pull_requests p
		JOIN project_repos pr ON pr.forge_id = p.forge_id AND lower(pr.repo) = lower(p.repo)
		WHERE pr.project_id = ? AND p.state IN ('open', 'draft')
		GROUP BY p.id
		HAVING rounds >= 4
		ORDER BY rounds DESC, p.number ASC
		LIMIT 10`,
		projectID,
	)
	if err != nil {
		recordErr("reviews.churn_prs", err)
	} else {
		for rows.Next() {
			var cp periodicreview.ChurnPR
			if scanErr := rows.Scan(&cp.Number, &cp.Title, &cp.State, &cp.Commits, &cp.Rounds); scanErr != nil {
				recordErr("reviews.churn_prs", scanErr)
				break
			}
			out.ChurnPRs = append(out.ChurnPRs, cp)
		}
		recordErr("reviews.churn_prs", rows.Err())
		_ = rows.Close()
		out.ChurnPRCount = len(out.ChurnPRs)
	}

	// Bug-fix test-proof rate in window.
	var proofTotal, proofProven int
	err = s.db.R.QueryRowContext(ctx, `
		SELECT count(*), coalesce(sum(CASE WHEN fp.outcome = 'proven' THEN 1 ELSE 0 END), 0)
		FROM fix_proofs fp
		JOIN pull_requests p ON p.id = fp.pr_id
		JOIN project_repos pr ON pr.forge_id = p.forge_id AND lower(pr.repo) = lower(p.repo)
		WHERE pr.project_id = ? AND fp.proved_at >= ?`,
		projectID, cutoffMS,
	).Scan(&proofTotal, &proofProven)
	recordErr("reviews.fix_proofs", err)
	if proofTotal > 0 {
		out.HasFixProofRate = true
		out.FixProofRatePct = math.Round(float64(proofProven)*1000.0/float64(proofTotal)) / 10.0
	}
}

var nonHumanRequestHints = []string{
	"agents.manage",
	"lacks permission",
	"token lacks",
	"missing permission",
	"permission denied",
	"please run:",
	"run this command",
	"copy and paste",
}

func (s *Service) collectRequestsSnapshot(
	ctx context.Context,
	projectID, nowMS, cutoffMS int64,
	out *periodicreview.RequestsSnapshot,
	recordErr func(string, error),
) {
	const maxFlagged = 10
	dayMS := (24 * time.Hour).Milliseconds()
	stale14dMS := 14 * dayMS

	rows, err := s.db.R.QueryContext(ctx, `
		SELECT id, number, kind, title, body, created_at
		FROM requests
		WHERE project_id = ? AND state = 'open'
		ORDER BY created_at ASC`,
		projectID,
	)
	if err != nil {
		recordErr("requests.open", err)
	} else {
		for rows.Next() {
			var id, number, createdAt int64
			var kind, title, body string
			if scanErr := rows.Scan(&id, &number, &kind, &title, &body, &createdAt); scanErr != nil {
				recordErr("requests.open", scanErr)
				break
			}
			out.OpenCount++
			ageMS := nowMS - createdAt
			ageDays := int(ageMS / dayMS)
			isStale := ageMS > stale14dMS
			if isStale {
				out.StaleOver14dCount++
			}
			lowerText := strings.ToLower(title + "\n" + body)
			isNonHumanCandidate := false
			for _, hint := range nonHumanRequestHints {
				if strings.Contains(lowerText, hint) {
					isNonHumanCandidate = true
					break
				}
			}
			if isNonHumanCandidate {
				out.QuestionableCount++
			}
			if (isStale || isNonHumanCandidate) && len(out.Flagged) < maxFlagged {
				var reasons []string
				if isNonHumanCandidate {
					reasons = append(reasons, "heuristic candidate: may not need human action (LLM verify)")
				}
				if isStale {
					reasons = append(reasons, fmt.Sprintf("open >14d (%dd)", ageDays))
				}
				out.Flagged = append(out.Flagged, periodicreview.FlaggedRequest{
					ID:        fmt.Sprintf("R-%d", number),
					Kind:      kind,
					Title:     excerpt(title, 120),
					Reason:    strings.Join(reasons, "; "),
					AgeDays:   ageDays,
					CreatedAt: msTime(createdAt),
				})
			}
		}
		recordErr("requests.open", rows.Err())
		_ = rows.Close()
	}

	// Refused risky commands in window without an accompanying request.
	err = s.db.R.QueryRowContext(ctx, `
		SELECT count(*)
		FROM risky_commands rc
		LEFT JOIN issues i ON i.id = rc.issue_id
		WHERE rc.outcome = 'refused'
			AND rc.at >= ?
			AND (i.project_id = ? OR (rc.issue_id IS NULL AND lower(rc.repo) IN (SELECT lower(repo) FROM project_repos WHERE project_id = ?)))
			AND (rc.issue_id IS NULL OR NOT EXISTS (
				SELECT 1 FROM requests req
				WHERE req.issue_id = rc.issue_id AND req.created_at >= rc.at - 3600000
			))`,
		cutoffMS, projectID, projectID,
	).Scan(&out.GuardBlocksNoReq)
	recordErr("requests.risky_commands", err)
}

func (s *Service) collectResourcesSnapshot(ctx context.Context, out *periodicreview.ResourcesSnapshot) {
	const mb = 1024.0 * 1024.0
	for _, r := range s.readResources(ctx) {
		switch r.Resource {
		case "disk":
			freeBytes, totalBytes := r.Bytes, r.Total
			if s.diskSpace != nil {
				if df, dt, err := s.diskSpace(filepath.Dir(s.db.Path())); err == nil {
					freeBytes, totalBytes = df, dt
				}
			}
			out.DiskFreeMB = math.Round(float64(freeBytes)/mb*10) / 10
			out.DiskTotalMB = math.Round(float64(totalBytes)/mb*10) / 10
			if totalBytes > 0 {
				out.DiskUsedPct = math.Round(float64(totalBytes-freeBytes)*1000.0/float64(totalBytes)) / 10.0
			}
		case "database":
			out.DBSizeMB = math.Round(float64(r.Bytes)/mb*10) / 10
		case "transcripts":
			out.TranscriptSizeMB = math.Round(float64(r.Bytes)/mb*10) / 10
		case "memory":
			out.MemFreeMB = math.Round(float64(r.Bytes)/mb*10) / 10
			out.MemTotalMB = math.Round(float64(r.Total)/mb*10) / 10
		}
	}
}

func (s *Service) collectUsageSnapshot(
	ctx context.Context,
	projectID, cutoffMS int64,
	includeServerWide bool,
	out *periodicreview.UsageSnapshot,
	recordErr func(string, error),
) {
	// Sessions and empty model telemetry gaps.
	rows, err := s.db.R.QueryContext(ctx, `
		SELECT trim(coalesce(model, '')), COUNT(*)
		FROM agent_sessions
		WHERE project_id = ? AND started_at >= ?
		GROUP BY trim(coalesce(model, ''))`,
		projectID, cutoffMS,
	)
	if err != nil {
		recordErr("usage.sessions", err)
	} else {
		for rows.Next() {
			var model string
			var cnt int
			if scanErr := rows.Scan(&model, &cnt); scanErr != nil {
				recordErr("usage.sessions", scanErr)
				break
			}
			out.SessionsCount += cnt
			if model == "" {
				out.EmptyModelSessions += cnt
			} else {
				if out.ModelSessions == nil {
					out.ModelSessions = map[string]int{}
				}
				out.ModelSessions[model] = cnt
			}
		}
		recordErr("usage.sessions", rows.Err())
		_ = rows.Close()
	}

	// Heavy frontier models used for routine babysits.
	err = s.db.R.QueryRowContext(ctx, `
		SELECT count(*)
		FROM babysits b
		JOIN pull_requests p ON p.id = b.pr_id
		JOIN project_repos pr ON pr.forge_id = p.forge_id AND lower(pr.repo) = lower(p.repo)
		WHERE pr.project_id = ? AND b.created_at >= ?
			AND (lower(b.model) LIKE '%opus%' OR lower(b.model) LIKE '%fable%')`,
		projectID, cutoffMS,
	).Scan(&out.HeavyModelBabysits)
	recordErr("usage.heavy_babysits", err)

	if !includeServerWide {
		return
	}

	// Multi-compaction sessions from usage_sessions (cross-user telemetry; admin-only).
	err = s.db.R.QueryRowContext(ctx, `
		SELECT
			coalesce(sum(CASE WHEN compactions >= 2 THEN 1 ELSE 0 END), 0),
			coalesce(sum(compactions), 0)
		FROM usage_sessions
		WHERE last_at >= ?
			AND lower(repo) IN (SELECT lower(repo) FROM project_repos WHERE project_id = ?)`,
		cutoffMS, projectID,
	).Scan(&out.MultiCompactionSessions, &out.TotalCompactions)
	recordErr("usage.compactions", err)

	// wp CLI command error rates: prefer fact_tool_calls when populated, else cli_hours
	// (cross-user; admin-only). Both count only sessions in the project's repos: a
	// session with no repo, or a project with none, can't be told apart from the
	// rest of the server.
	var factTotal, factErr int
	err = s.db.R.QueryRowContext(ctx, `
		SELECT
			count(*),
			coalesce(sum(CASE WHEN f.is_error = 1 THEN 1 ELSE 0 END), 0)
		FROM fact_tool_calls f
		JOIN usage_sessions u ON u.user_id = f.user_id AND u.machine = f.machine AND u.session = f.session
		WHERE f.at >= ? AND f.tool = 'Bash' AND (f.target = 'wp' OR f.target LIKE 'wp %' OR f.detail LIKE 'wp %')
			AND lower(u.repo) IN (SELECT lower(repo) FROM project_repos WHERE project_id = ?)`,
		cutoffMS, projectID,
	).Scan(&factTotal, &factErr)
	recordErr("usage.fact_tool_calls", err)
	if factTotal > 0 {
		out.WPCommandCount = factTotal
		out.WPErrorRatePct = math.Round(float64(factErr)*1000.0/float64(factTotal)) / 10.0
	} else {
		var cliCalls, cliErrs int
		err = s.db.R.QueryRowContext(ctx, `
			SELECT
				coalesce(sum(CASE WHEN kind = 'wp' THEN n ELSE 0 END), 0),
				coalesce(sum(CASE WHEN kind = 'error' THEN n ELSE 0 END), 0)
			FROM cli_hours
			WHERE hour >= ?
				AND lower(repo) IN (SELECT lower(repo) FROM project_repos WHERE project_id = ?)`,
			cutoffMS, projectID,
		).Scan(&cliCalls, &cliErrs)
		recordErr("usage.cli_hours", err)
		if cliCalls > 0 {
			out.WPCommandCount = cliCalls
			out.WPErrorRatePct = math.Round(float64(cliErrs)*1000.0/float64(cliCalls)) / 10.0
		}
	}
}

func (s *Service) collectBacklogSnapshot(
	ctx context.Context,
	projectID, nowMS int64,
	out *periodicreview.BacklogSnapshot,
	recordErr func(string, error),
) {
	stale30dBefore := nowMS - (30 * 24 * time.Hour).Milliseconds()

	err := s.db.R.QueryRowContext(ctx, `
		SELECT
			coalesce(sum(CASE WHEN st.category NOT IN ('done','canceled') THEN 1 ELSE 0 END), 0),
			coalesce(sum(CASE WHEN st.category = 'todo' AND i.updated_at < ? THEN 1 ELSE 0 END), 0)
		FROM issues i
		JOIN statuses st ON st.id = i.status_id
		WHERE i.project_id = ?`,
		stale30dBefore, projectID,
	).Scan(&out.OpenIssues, &out.StaleTodoOver30d)
	recordErr("backlog.issues", err)

	// Active goals (project or global) total and zero-work goals (ignoring goal self-rows in goal_traces).
	var goalsTotal int
	err = s.db.R.QueryRowContext(ctx, `
		SELECT
			count(*),
			coalesce(sum(CASE WHEN NOT EXISTS (
				SELECT 1 FROM goal_traces gt
				WHERE gt.goal_id = d.id AND gt.item_type = 'issue'
			) THEN 1 ELSE 0 END), 0)
		FROM design_notes d
		WHERE (d.project_id = ? OR d.project_id IS NULL)
			AND d.kind = 'goal'
			AND d.status = 'active'`,
		projectID,
	).Scan(&goalsTotal, &out.ZeroWorkGoals)
	recordErr("backlog.goals", err)

	// Open issues untraceable to any goal (only meaningful when active goals exist and trace is scoped).
	if goalsTotal > 0 {
		err = s.db.R.QueryRowContext(ctx, `
			SELECT count(*)
			FROM issues i
			JOIN statuses st ON st.id = i.status_id
			JOIN goal_traces gt ON gt.item_type = 'issue' AND gt.item_id = i.id
			WHERE i.project_id = ?
				AND st.category NOT IN ('done','canceled')
				AND gt.scoped = 1
				AND (gt.grounding = '' OR gt.grounding = 'none')`,
			projectID,
		).Scan(&out.UngroundedOpenIssues)
		recordErr("backlog.ungrounded", err)
	}

	// Open recurring mistake classes without a landed deterministic check,
	// by the same rule as MistakeClasses: a class whose task was deleted is
	// declined, not open.
	// #nosec G202 -- mistakeClassOpenSQL is a constant; values are bound
	err = s.db.R.QueryRowContext(ctx, `
		SELECT count(*)
		FROM mistake_classes c
		LEFT JOIN issues i ON i.id = c.issue_id
		LEFT JOIN statuses st ON st.id = i.status_id
		WHERE c.project_id = ? AND `+mistakeClassOpenSQL,
		projectID,
	).Scan(&out.OpenMistakeClasses)
	recordErr("backlog.mistake_classes", err)
	out.MistakesNoDetCheck = out.OpenMistakeClasses
}

func (s *Service) collectPeriodicHeartbeats(
	ctx context.Context,
	projectID int64,
	cfg periodicreview.Config,
	now time.Time,
) ([]periodicreview.CadenceHeartbeat, error) {
	cadences := []string{periodicreview.CadenceDaily, periodicreview.CadenceWeekly, periodicreview.CadenceMonthly}
	out := make([]periodicreview.CadenceHeartbeat, 0, len(cadences))
	for _, cad := range cadences {
		sched := cfg.ScheduleFor(cad)
		hb := periodicreview.CadenceHeartbeat{
			Cadence: cad,
			Enabled: cfg.Enabled && sched.Enabled,
		}
		var lastStatus string
		var lastStarted int64
		err := s.db.R.QueryRowContext(ctx, `
			SELECT status, started_at
			FROM periodic_review_runs
			WHERE project_id = ? AND cadence = ?
			ORDER BY started_at DESC, id DESC
			LIMIT 1`,
			projectID, cad,
		).Scan(&lastStatus, &lastStarted)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			t := msTime(lastStarted)
			hb.LastRunAt = &t
			hb.LastStatus = lastStatus
		}

		var lastSuccess int64
		err = s.db.R.QueryRowContext(ctx, `
			SELECT coalesce(finished_at, started_at)
			FROM periodic_review_runs
			WHERE project_id = ? AND cadence = ? AND status IN (?, ?)
			ORDER BY started_at DESC, id DESC
			LIMIT 1`,
			projectID, cad, periodicreview.StatusDone, periodicreview.StatusQuiet,
		).Scan(&lastSuccess)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			t := msTime(lastSuccess)
			hb.LastSuccessAt = &t
		}

		// With no success yet, measure from the first run so a cadence whose
		// every run fails still goes overdue.
		baseline := hb.LastSuccessAt
		if baseline == nil {
			var first int64
			err = s.db.R.QueryRowContext(ctx, `
				SELECT min(started_at) FROM periodic_review_runs
				WHERE project_id = ? AND cadence = ? AND started_at IS NOT NULL`,
				projectID, cad,
			).Scan(&first)
			if err == nil && first > 0 {
				t := msTime(first)
				baseline = &t
			}
		}
		hb.Overdue = hb.Enabled && periodicreview.IsOverdue(cad, sched, cfg.TimeZone, baseline, now)
		out = append(out, hb)
	}
	return out, nil
}

// latestPeriodicSnapshot returns the snapshot from the most recent completed
// ('done', excluding 'quiet') run for projectID (optionally restricted to cadence),
// or nil if none exists. When includeServerWide is false, server-wide fields are
// stripped from the baseline so non-admin deltas match project scope.
func (s *Service) latestPeriodicSnapshot(ctx context.Context, projectID int64, cadence string, includeServerWide bool) *periodicreview.Snapshot {
	// The baseline is the last run a reviewer saw (done), so a delta reads
	// "since the last review" and gradual drift across quiet runs still adds
	// up. With none yet (wake_only_on_change and every run so far quiet), it is
	// the first quiet run: "since we started watching", or no run would ever
	// have a baseline to wake on.
	cadenceCond, args := "", []any{projectID}
	if cadence != "" {
		cadenceCond, args = " AND cadence = ?", append(args, cadence)
	}
	done := periodicreview.StatusDone
	args = append(args, done, periodicreview.StatusQuiet, done, done)
	var raw string
	// #nosec G202 -- cadenceCond is a fixed condition; values are bound
	err := s.db.R.QueryRowContext(ctx, `
		SELECT snapshot_json
		FROM periodic_review_runs
		WHERE project_id = ?`+cadenceCond+` AND status IN (?, ?)
		ORDER BY status = ? DESC,
			CASE WHEN status = ? THEN -started_at ELSE started_at END,
			id DESC
		LIMIT 1`,
		args...,
	).Scan(&raw)
	if err != nil || strings.TrimSpace(raw) == "" || strings.TrimSpace(raw) == "{}" {
		return nil
	}
	var snap periodicreview.Snapshot
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		return nil
	}
	if snap.CapturedAt.IsZero() && snap.ProjectKey == "" {
		return nil
	}
	if !includeServerWide {
		periodicreview.StripServerWide(&snap)
	}
	return &snap
}

func percentileFloat64(vals []float64, pct float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := slices.Clone(vals)
	slices.Sort(cp)
	idx := int(math.Ceil(pct/100.0*float64(len(cp)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return math.Round(cp[idx]*10) / 10
}
