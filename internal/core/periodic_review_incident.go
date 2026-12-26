package core

import (
	stdcmp "cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/needsperson"
	"git.jmann.me/claude/waypoint/internal/core/periodicreview"
	"git.jmann.me/claude/waypoint/internal/core/strength"
	"git.jmann.me/claude/waypoint/internal/opencode"
)

const (
	recentAuditWindow      = 2 * time.Hour
	urgentAuditLookback    = 6 * time.Hour
	maxFleetStalledLines   = 20
	maxFleetUrgentPRStalls = 20
	maxFleetGreenDrafts    = 20
	maxFleetBrokenMains    = 20
	maxLinePRNumbersShown  = 5
)

// collectMergeLineStatuses reuses ci_doctor's pure-SQLite doctorLines analysis
// (hist == nil, zero forge API calls) to build deterministic merge-line stall
// diagnostics for projectID and, when includeServerWide is true, stalled or
// abnormal merge lines across other non-archived projects (WP-2568).
func (s *Service) collectMergeLineStatuses(
	ctx context.Context,
	projectID int64,
	now time.Time,
	includeServerWide bool,
) (projectLines, fleetLines []periodicreview.MergeLineStatus, projErr, fleetErr error) {
	type repoKey struct {
		forgeID int64
		repo    string
	}
	projRepos := map[repoKey]string{}
	allRepos := map[repoKey]string{}

	rows, err := s.db.R.QueryContext(ctx, `
		SELECT pr.project_id, p.key, pr.forge_id, pr.repo
		FROM project_repos pr
		JOIN projects p ON p.id = pr.project_id
		WHERE p.archived = 0
		ORDER BY pr.project_id, pr.forge_id, lower(pr.repo)`)
	if err != nil {
		return nil, nil, err, err
	}
	for rows.Next() {
		var pid, fid int64
		var pkey, repo string
		if scanErr := rows.Scan(&pid, &pkey, &fid, &repo); scanErr != nil {
			_ = rows.Close()
			return nil, nil, scanErr, scanErr
		}
		rk := repoKey{forgeID: fid, repo: strings.ToLower(repo)}
		if pid == projectID {
			projRepos[rk] = pkey
		}
		if _, exists := allRepos[rk]; !exists {
			allRepos[rk] = pkey
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, err, err
	}
	_ = rows.Close()

	visibleProject := func(forgeID int64, repo string) (string, bool) {
		rk := repoKey{forgeID: forgeID, repo: strings.ToLower(repo)}
		key, ok := projRepos[rk]
		return key, ok
	}

	var projDoc CIDoctor
	if err := s.doctorLines(ctx, &projDoc, now, visibleProject, nil); err != nil {
		projErr = err
	} else {
		for _, l := range projDoc.Lines {
			projectLines = append(projectLines, s.toMergeLineStatus(ctx, l, now))
		}
	}

	if includeServerWide {
		visibleFleet := func(forgeID int64, repo string) (string, bool) {
			rk := repoKey{forgeID: forgeID, repo: strings.ToLower(repo)}
			if _, inProject := projRepos[rk]; inProject {
				return "", false
			}
			key, ok := allRepos[rk]
			return key, ok
		}
		var fleetDoc CIDoctor
		if err := s.doctorLines(ctx, &fleetDoc, now, visibleFleet, nil); err != nil {
			fleetErr = err
		} else {
			for _, l := range fleetDoc.Lines {
				ml := s.toMergeLineStatus(ctx, l, now)
				if isAbnormalMergeLine(ml) {
					fleetLines = append(fleetLines, ml)
				}
			}
			// Prioritize stalled and frozen lines ahead of non-incident
			// needs_person/gave_up lines before applying the display cap.
			slices.SortStableFunc(fleetLines, func(a, b periodicreview.MergeLineStatus) int {
				if c := stdcmp.Compare(mergeLineSeverityRank(a), mergeLineSeverityRank(b)); c != 0 {
					return c
				}
				if c := stdcmp.Compare(b.Armed, a.Armed); c != 0 {
					return c
				}
				return stdcmp.Compare(b.AtFrontSec, a.AtFrontSec)
			})
			if len(fleetLines) > maxFleetStalledLines {
				fleetLines = fleetLines[:maxFleetStalledLines]
			}
		}
	}
	return projectLines, fleetLines, projErr, fleetErr
}

func mergeLineSeverityRank(l periodicreview.MergeLineStatus) int {
	switch {
	case l.Stalled || l.LineFrozen:
		return 0
	case l.FrontWaiting:
		return 1
	case l.NoBabysitterCount > 0:
		return 2
	default:
		return 3
	}
}

func (s *Service) toMergeLineStatus(ctx context.Context, l CILine, now time.Time) periodicreview.MergeLineStatus {
	ml := periodicreview.MergeLineStatus{
		ProjectKey:        l.Project,
		Repo:              l.Repo,
		Base:              l.Base,
		Armed:             l.Armed,
		Moving:            l.Moving,
		Resting:           l.Resting,
		Unwatched:         l.Unwatched,
		NeedsPersonCount:  len(l.NeedsPerson),
		GaveUpCount:       len(l.GaveUp),
		NoBabysitterCount: len(l.NoBabysitter),
		Stalled:           l.Stalled,
		AtFrontSec:        l.AtFront,
		StallThresholdSec: l.StallFrom,
		LastMergeAt:       l.LastMerge,
		Merges24h:         l.Merges24h,
		NeedsPersonPRs:    linePRNumbers(l.NeedsPerson, maxLinePRNumbersShown),
		GaveUpPRs:         linePRNumbers(l.GaveUp, maxLinePRNumbersShown),
		NoBabysitterPRs:   linePRNumbers(l.NoBabysitter, maxLinePRNumbersShown),
	}
	for _, nb := range l.NoBabysitter {
		if nb.WaitFor > ml.NoBabysitterOldestSec {
			ml.NoBabysitterOldestSec = nb.WaitFor
		}
	}

	if f := l.Front; f != nil {
		ml.FrontPR = f.Number
		ml.FrontTitle = excerpt(f.Title, 100)
		ml.FrontDraft = f.Draft
		ml.FrontState = f.State
		ml.FrontWait = excerpt(f.Wait, 180)
		ml.FrontWaitSec = f.WaitFor
		ml.FrontRound = f.Round
		frontWaitThresh := int64(max(doctorFrontWait, 3*secs(float64(l.PerMerge))/2).Seconds())
		ml.FrontWaiting = f.State != BabysitWorking && f.WaitFor > frontWaitThresh
	}

	// Detect a frozen merge line where armed PRs exist, zero are moving, and
	// at least one is blocked on automated machinery (resting/quota, no
	// babysitter, or gave_up — excluding needs_person and manually stopped
	// babysits when measuring the blockage age).
	if l.Armed > 0 && l.Moving == 0 && (l.Resting > 0 || len(l.NoBabysitter) > 0 || len(l.GaveUp) > 0) {
		var oldestMS sql.NullInt64
		err := s.db.R.QueryRowContext(ctx, `
			SELECT min(coalesce(p.queued_at, p.armed_at))
			FROM pull_requests p
			LEFT JOIN babysits ba ON ba.pr_id = p.id AND ba.ended_at IS NULL
			WHERE p.forge_id = ? AND p.repo = ? COLLATE NOCASE AND p.base_ref = ?
				AND p.armed_at IS NOT NULL AND p.state IN ('open', 'draft')
				AND (
					ba.state = ?
					OR (ba.id IS NULL AND coalesce((SELECT b2.state FROM babysits b2 WHERE b2.pr_id = p.id ORDER BY b2.id DESC LIMIT 1), '') != ?)
				)`,
			l.ForgeID, l.Repo, l.Base, BabysitResting, BabysitStopped,
		).Scan(&oldestMS)
		if err == nil && oldestMS.Valid && oldestMS.Int64 > 0 {
			since := msTime(oldestMS.Int64)
			if l.LastMerge != nil && l.LastMerge.After(since) {
				since = *l.LastMerge
			}
			frozenSec := max(int64(0), int64(now.Sub(since).Seconds()))
			threshold := l.StallFrom
			if threshold <= 0 {
				threshold = int64(doctorStallMin.Seconds())
			}
			ml.AtFrontSec = frozenSec
			ml.StallThresholdSec = threshold
			if frozenSec > threshold {
				ml.LineFrozen = true
			}
		}
	}

	return ml
}

func isAbnormalMergeLine(l periodicreview.MergeLineStatus) bool {
	return l.Stalled || l.LineFrozen || l.FrontWaiting || l.NoBabysitterCount > 0 || l.NeedsPersonCount > 0 || l.GaveUpCount > 0
}

// collectGreenUnarmedDrafts reuses ci_doctor's pure-SQLite doctorGreenDrafts
// analysis (zero forge API calls) to detect reviewed green draft PRs left
// unarmed past doctorGreenDraftIdle for projectID and, when includeServerWide
// is true, across other non-archived projects (WP-2853).
func (s *Service) collectGreenUnarmedDrafts(
	ctx context.Context,
	projectID int64,
	now time.Time,
	includeServerWide bool,
) (projectDrafts, fleetDrafts []periodicreview.GreenUnarmedDraft, projErr, fleetErr error) {
	type repoKey struct {
		forgeID int64
		repo    string
	}
	projRepos := map[repoKey]string{}
	allRepos := map[repoKey]string{}

	rows, err := s.db.R.QueryContext(ctx, `
		SELECT pr.project_id, p.key, pr.forge_id, pr.repo
		FROM project_repos pr
		JOIN projects p ON p.id = pr.project_id
		WHERE p.archived = 0
		ORDER BY pr.project_id, pr.forge_id, lower(pr.repo)`)
	if err != nil {
		return nil, nil, err, err
	}
	for rows.Next() {
		var pid, fid int64
		var pkey, repo string
		if scanErr := rows.Scan(&pid, &pkey, &fid, &repo); scanErr != nil {
			_ = rows.Close()
			return nil, nil, scanErr, scanErr
		}
		rk := repoKey{forgeID: fid, repo: strings.ToLower(repo)}
		if pid == projectID {
			projRepos[rk] = pkey
		}
		if _, exists := allRepos[rk]; !exists {
			allRepos[rk] = pkey
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, err, err
	}
	_ = rows.Close()

	toDrafts := func(fid int64, findings []CIFinding, keyFor func(string) string) []periodicreview.GreenUnarmedDraft {
		out := make([]periodicreview.GreenUnarmedDraft, 0, len(findings))
		for _, f := range findings {
			out = append(out, periodicreview.GreenUnarmedDraft{
				ProjectKey: keyFor(f.Repo),
				ForgeID:    fid,
				Repo:       f.Repo,
				Number:     f.PR,
				Title:      f.Title,
				URL:        f.URL,
			})
		}
		return out
	}

	projKeyByRepo := map[repoKey]string{}
	projForges := map[int64]bool{}
	for rk, pkey := range projRepos {
		projKeyByRepo[rk] = pkey
		projForges[rk.forgeID] = true
	}
	collectPerForge := func(forges map[int64]bool, keys map[repoKey]string) ([]periodicreview.GreenUnarmedDraft, error) {
		fids := make([]int64, 0, len(forges))
		for fid := range forges {
			fids = append(fids, fid)
		}
		slices.Sort(fids)
		var out []periodicreview.GreenUnarmedDraft
		var allErr error
		for _, fid := range fids {
			findings, err := s.doctorGreenDrafts(ctx, now, func(forgeID int64, repo string) (string, bool) {
				if forgeID != fid {
					return "", false
				}
				key, ok := keys[repoKey{forgeID: forgeID, repo: strings.ToLower(repo)}]
				return key, ok
			})
			if err != nil {
				allErr = errors.Join(allErr, err)
				continue
			}
			out = append(out, toDrafts(fid, findings, func(repo string) string {
				return keys[repoKey{forgeID: fid, repo: strings.ToLower(repo)}]
			})...)
		}
		slices.SortStableFunc(out, func(a, b periodicreview.GreenUnarmedDraft) int {
			return stdcmp.Or(
				strings.Compare(strings.ToLower(a.Repo), strings.ToLower(b.Repo)),
				stdcmp.Compare(a.ForgeID, b.ForgeID),
				stdcmp.Compare(a.Number, b.Number),
			)
		})
		return out, allErr
	}

	projectDrafts, projErr = collectPerForge(projForges, projKeyByRepo)

	if includeServerWide {
		fleetKeyByRepo := map[repoKey]string{}
		fleetForges := map[int64]bool{}
		for rk, pkey := range allRepos {
			if _, inProj := projRepos[rk]; !inProj {
				fleetKeyByRepo[rk] = pkey
				fleetForges[rk.forgeID] = true
			}
		}
		fleetDrafts, fleetErr = collectPerForge(fleetForges, fleetKeyByRepo)
		if len(fleetDrafts) > maxFleetGreenDrafts {
			fleetDrafts = fleetDrafts[:maxFleetGreenDrafts]
		}
	}
	return projectDrafts, fleetDrafts, projErr, fleetErr
}

// collectBrokenDefaultBranches checks the latest finished push runs recorded in
// ci_runs for each tracked repo's default branch (zero forge API calls, WP-2853).
// Default branches come from server_settings (ci_default_branch:*), falling back
// to ci_coverage on_default=1 and finally the most recently pushed of main/master.
// All workflows on the tip push SHA are inspected (latest run per workflow) so a
// passing secondary workflow cannot mask a failed CI workflow. Runs where only
// the advisories job failed are skipped to match ci_doctor's main_red semantics.
func (s *Service) collectBrokenDefaultBranches(
	ctx context.Context,
	projectID int64,
	now time.Time,
	includeServerWide bool,
) (projectMains, fleetMains []periodicreview.BrokenDefaultBranch, projErr, fleetErr error) {
	type repoSpec struct {
		projectKey string
		forgeID    int64
		repo       string
		inProject  bool
	}
	type repoKey struct {
		forgeID int64
		repo    string
	}
	type pushRun struct {
		number    int
		workflow  string
		status    string
		sha       string
		createdAt int64
	}
	specs := map[repoKey]*repoSpec{}
	rows, err := s.db.R.QueryContext(ctx, `
		SELECT pr.project_id, p.key, pr.forge_id, pr.repo
		FROM project_repos pr
		JOIN projects p ON p.id = pr.project_id
		WHERE p.archived = 0
		ORDER BY pr.project_id, pr.forge_id, lower(pr.repo)`)
	if err != nil {
		return nil, nil, err, err
	}
	for rows.Next() {
		var pid, fid int64
		var pkey, repo string
		if scanErr := rows.Scan(&pid, &pkey, &fid, &repo); scanErr != nil {
			_ = rows.Close()
			return nil, nil, scanErr, scanErr
		}
		if pid != projectID && !includeServerWide {
			continue
		}
		rk := repoKey{forgeID: fid, repo: strings.ToLower(repo)}
		sp, exists := specs[rk]
		if !exists {
			specs[rk] = &repoSpec{projectKey: pkey, forgeID: fid, repo: repo, inProject: pid == projectID}
		} else if pid == projectID {
			sp.inProject = true
			sp.projectKey = pkey
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, err, err
	}
	_ = rows.Close()

	// Load recorded default branches from server_settings (ci_default_branch:*),
	// matching CIHistory (internal/core/ci_history.go). Propagate query/scan errors
	// so failed discovery is never silently masked as clean (WP-ADR139).
	defaultBranches := map[string]string{}
	defRows, err := s.db.R.QueryContext(ctx, `
		SELECT key, value
		FROM server_settings
		WHERE key >= ? AND key < ?`,
		ciDefaultBranchKey, ciDefaultBranchKey+"\xff")
	if err != nil {
		projErr = errors.Join(projErr, err)
		if includeServerWide {
			fleetErr = errors.Join(fleetErr, err)
		}
	} else {
		for defRows.Next() {
			var k, v string
			if scanErr := defRows.Scan(&k, &v); scanErr != nil {
				projErr = errors.Join(projErr, scanErr)
				if includeServerWide {
					fleetErr = errors.Join(fleetErr, scanErr)
				}
				break
			}
			if trimmed := strings.TrimPrefix(strings.TrimSpace(v), "refs/heads/"); trimmed != "" {
				defaultBranches[strings.TrimPrefix(k, ciDefaultBranchKey)] = trimmed
			}
		}
		if rowsErr := defRows.Err(); rowsErr != nil {
			projErr = errors.Join(projErr, rowsErr)
			if includeServerWide {
				fleetErr = errors.Join(fleetErr, rowsErr)
			}
		}
		_ = defRows.Close()
	}

	recordErr := func(sp *repoSpec, err error) {
		if sp.inProject {
			projErr = errors.Join(projErr, err)
		} else {
			fleetErr = errors.Join(fleetErr, err)
		}
	}

	sortedKeys := make([]repoKey, 0, len(specs))
	for rk := range specs {
		sortedKeys = append(sortedKeys, rk)
	}
	slices.SortFunc(sortedKeys, func(a, b repoKey) int {
		return stdcmp.Or(strings.Compare(a.repo, b.repo), stdcmp.Compare(a.forgeID, b.forgeID))
	})

	for _, rk := range sortedKeys {
		sp := specs[rk]
		branch := defaultBranches[ciRepoKey(sp.forgeID, sp.repo)]
		if branch == "" {
			var covRef string
			err := s.db.R.QueryRowContext(ctx, `
				SELECT ref
				FROM ci_coverage
				WHERE forge_id = ? AND lower(repo) = lower(?) AND on_default = 1
				ORDER BY updated_at DESC
				LIMIT 1`,
				sp.forgeID, sp.repo,
			).Scan(&covRef)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				recordErr(sp, err)
				continue
			}
			branch = strings.TrimPrefix(strings.TrimSpace(covRef), "refs/heads/")
		}

		// Find the latest push run on the repo's default branch. When no explicit
		// default branch is recorded yet, look at the most recently pushed of
		// main/master (matching onDefaultBranch).
		var tip pushRun
		var tipRef string
		if branch != "" {
			err = s.db.R.QueryRowContext(ctx, `
				SELECT number, workflow, status, sha, created_at, ref
				FROM ci_runs
				WHERE forge_id = ? AND lower(repo) = lower(?) AND event = 'push' AND ref IN (?, ?)
				ORDER BY number DESC
				LIMIT 1`,
				sp.forgeID, sp.repo, branch, "refs/heads/"+branch,
			).Scan(&tip.number, &tip.workflow, &tip.status, &tip.sha, &tip.createdAt, &tipRef)
		} else {
			err = s.db.R.QueryRowContext(ctx, `
				SELECT number, workflow, status, sha, created_at, ref
				FROM ci_runs
				WHERE forge_id = ? AND lower(repo) = lower(?) AND event = 'push'
				  AND ref IN ('main', 'refs/heads/main', 'master', 'refs/heads/master')
				ORDER BY created_at DESC, number DESC
				LIMIT 1`,
				sp.forgeID, sp.repo,
			).Scan(&tip.number, &tip.workflow, &tip.status, &tip.sha, &tip.createdAt, &tipRef)
			branch = strings.TrimPrefix(strings.TrimSpace(tipRef), "refs/heads/")
		}
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			recordErr(sp, err)
			continue
		}

		// Inspect the latest run per workflow on the tip push SHA so a passing
		// secondary workflow (e.g. docs.yml) cannot mask a failed CI workflow.
		var latestPerWorkflow []pushRun
		if strings.TrimSpace(tip.sha) != "" {
			wfRows, err := s.db.R.QueryContext(ctx, `
				SELECT number, workflow, status, sha, created_at
				FROM ci_runs
				WHERE forge_id = ? AND lower(repo) = lower(?) AND event = 'push'
				  AND ref IN (?, ?) AND sha = ?
				ORDER BY number DESC`,
				sp.forgeID, sp.repo, branch, "refs/heads/"+branch, tip.sha,
			)
			if err != nil {
				recordErr(sp, err)
				continue
			}
			seenWF := map[string]bool{}
			for wfRows.Next() {
				var r pushRun
				if scanErr := wfRows.Scan(&r.number, &r.workflow, &r.status, &r.sha, &r.createdAt); scanErr != nil {
					_ = wfRows.Close()
					recordErr(sp, scanErr)
					latestPerWorkflow = nil
					break
				}
				wfKey := strings.TrimSpace(r.workflow)
				if seenWF[wfKey] {
					continue
				}
				seenWF[wfKey] = true
				latestPerWorkflow = append(latestPerWorkflow, r)
			}
			if rowsErr := wfRows.Err(); rowsErr != nil {
				_ = wfRows.Close()
				recordErr(sp, rowsErr)
				continue
			}
			_ = wfRows.Close()
		} else {
			latestPerWorkflow = []pushRun{tip}
		}

		for _, r := range latestPerWorkflow {
			low := strings.ToLower(strings.TrimSpace(r.status))
			if low != "failure" && low != "failed" && low != "error" && low != "timed_out" && low != "cancelled" {
				continue
			}
			// Match ci_doctor: skip push runs where only the advisories job failed.
			if low == "failure" && s.ciRunOnlyAdvisoriesFailed(ctx, sp.forgeID, sp.repo, r.number) {
				continue
			}
			ageSec := int64(0)
			if r.createdAt > 0 {
				ageSec = max(int64(0), int64(now.Sub(msTime(r.createdAt)).Seconds()))
			}
			item := periodicreview.BrokenDefaultBranch{
				ProjectKey: sp.projectKey,
				ForgeID:    sp.forgeID,
				Repo:       sp.repo,
				Branch:     branch,
				RunNumber:  r.number,
				Status:     low,
				SHA:        r.sha,
				AgeSec:     ageSec,
			}
			if sp.inProject {
				projectMains = append(projectMains, item)
			} else if len(fleetMains) < maxFleetBrokenMains {
				fleetMains = append(fleetMains, item)
			}
			break
		}
	}
	return projectMains, fleetMains, projErr, fleetErr
}

// ciRunOnlyAdvisoriesFailed reports whether the recorded jobs for a ci_runs
// entry include at least one failed advisories job and no other failed or
// cancelled jobs (matching ci_doctor's onlyAdvisoriesFailed semantics).
func (s *Service) ciRunOnlyAdvisoriesFailed(ctx context.Context, forgeID int64, repo string, runNumber int) bool {
	rows, err := s.db.R.QueryContext(ctx, `
		SELECT name, status
		FROM ci_jobs
		WHERE forge_id = ? AND lower(repo) = lower(?) AND run_number = ?`,
		forgeID, repo, runNumber,
	)
	if err != nil {
		return false
	}
	defer rows.Close()
	sawAdvFail := false
	for rows.Next() {
		var name, status string
		if err := rows.Scan(&name, &status); err != nil {
			return false
		}
		st := strings.ToLower(strings.TrimSpace(status))
		if st != "failure" && st != "cancelled" && st != "failed" && st != "error" && st != "timed_out" {
			continue
		}
		if name != advisoriesJob || st != "failure" {
			return false
		}
		sawAdvFail = true
	}
	return sawAdvFail && rows.Err() == nil
}

func linePRNumbers(prs []CILinePR, limit int) []int {
	if len(prs) == 0 {
		return nil
	}
	n := min(len(prs), limit)
	out := make([]int, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, prs[i].Number)
	}
	return out
}

// collectBabysitterHealth summarizes active babysits and quota/fault pause
// clustering across open and draft PRs. Pass projectID > 0 for project scope,
// or projectID == 0 for fleet scope across all non-archived projects.
func (s *Service) collectBabysitterHealth(ctx context.Context, projectID, nowMS int64) (periodicreview.BabysitterHealth, error) {
	var out periodicreview.BabysitterHealth
	var repoFilter string
	var args []any
	if projectID > 0 {
		repoFilter = `EXISTS (
			SELECT 1 FROM project_repos pr
			WHERE pr.project_id = ? AND pr.forge_id = p.forge_id AND lower(pr.repo) = lower(p.repo)
		)`
		args = append(args, projectID)
	} else {
		repoFilter = `EXISTS (
			SELECT 1 FROM project_repos pr
			JOIN projects proj ON proj.id = pr.project_id
			WHERE proj.archived = 0 AND pr.forge_id = p.forge_id AND lower(pr.repo) = lower(p.repo)
		)`
	}

	// #nosec G202 -- repoFilter is a fixed SQL fragment; values are bound
	rows, err := s.db.R.QueryContext(ctx, `
		SELECT b.state, b.wait, coalesce(b.wait_at, 0), b.updated_at, b.cli_limits, b.fault_until,
			CASE WHEN p.armed_at IS NOT NULL THEN 1 ELSE 0 END,
			b.needs_person_reason_kind, b.needs_person_trigger_site, p.id, p.repo, p.number
		FROM babysits b
		JOIN pull_requests p ON p.id = b.pr_id
		WHERE b.ended_at IS NULL
			AND p.state IN ('open', 'draft')
			AND `+repoFilter,
		args...,
	)
	if err != nil {
		return out, err
	}
	type triggerAgg struct {
		reasonKind  string
		triggerSite string
		category    string
		count24h    int
		distinctPRs map[int64]bool
		activePRs   map[int64]bool
		samplePRs   []string
		seenSample  map[string]bool
		sampleWait  string
	}
	triggersByKey := map[string]*triggerAgg{}
	ensureTrigger := func(reasonKind, triggerSite, wait string) *triggerAgg {
		rk := strings.TrimSpace(reasonKind)
		if rk == "" {
			rk, _ = needsperson.ClassifyBabysitWait(wait)
		}
		cat := needsperson.CategoryFor(rk)
		ts := strings.TrimSpace(triggerSite)
		key := rk + "\x00" + ts
		agg, ok := triggersByKey[key]
		if !ok {
			agg = &triggerAgg{
				reasonKind:  rk,
				triggerSite: ts,
				category:    cat,
				distinctPRs: map[int64]bool{},
				activePRs:   map[int64]bool{},
				seenSample:  map[string]bool{},
			}
			triggersByKey[key] = agg
		}
		if agg.sampleWait == "" && strings.TrimSpace(wait) != "" {
			agg.sampleWait = excerpt(strings.TrimSpace(wait), 160)
		}
		return agg
	}
	addSamplePR := func(agg *triggerAgg, repo string, number int) {
		if len(agg.samplePRs) >= 5 {
			return
		}
		label := fmt.Sprintf("%s#%d", repo, number)
		if !agg.seenSample[label] {
			agg.seenSample[label] = true
			agg.samplePRs = append(agg.samplePRs, label)
		}
	}

	pausedCLISet := map[string]bool{}
	for rows.Next() {
		var state, wait, cliLimitsRaw, npReason, npSite, repo string
		var waitAt, updatedAt, faultUntil, prID int64
		var armedInt, number int
		if scanErr := rows.Scan(&state, &wait, &waitAt, &updatedAt, &cliLimitsRaw, &faultUntil, &armedInt, &npReason, &npSite, &prID, &repo, &number); scanErr != nil {
			_ = rows.Close()
			return out, scanErr
		}
		out.ActiveTotal++
		if armedInt != 0 {
			out.ArmedActive++
		}
		if state == BabysitResting {
			out.Resting++
		}
		if state == BabysitNeedsPerson {
			out.NeedsPerson++
			agg := ensureTrigger(npReason, npSite, wait)
			agg.activePRs[prID] = true
			agg.distinctPRs[prID] = true
			addSamplePR(agg, repo, number)
		}
		if faultUntil > nowMS {
			out.FaultBackoff++
		}

		// Count a babysit as quota-paused ONLY when its current wait explicitly
		// indicates a quota/usage-limit hold (including queued BabysitWorking
		// rounds held for Claude quota, BabysitWatching quota waits, and
		// dual-provider "quotas are full" waits) — never when actively working
		// on Antigravity fallback, resting for a non-quota reason with an old
		// per-CLI cli_limits entry, or awaiting a human (needs_person).
		if state != BabysitNeedsPerson {
			if babysitWaitIndicatesQuota(wait) {
				lowerWait := strings.ToLower(wait)
				mentionsClaude := strings.Contains(lowerWait, "claude")
				mentionsAntigravity := strings.Contains(lowerWait, "antigravity")
				if mentionsClaude {
					pausedCLISet[claudeCLI] = true
				}
				if mentionsAntigravity {
					pausedCLISet[assessorCLI] = true
				}

				var activeLimitAt int64
				if strings.TrimSpace(cliLimitsRaw) != "" && strings.TrimSpace(cliLimitsRaw) != "{}" {
					var limits map[string]cliLimit
					if json.Unmarshal([]byte(cliLimitsRaw), &limits) == nil {
						for cli, lim := range limits {
							if lim.Until <= nowMS {
								continue
							}
							if !cliMatchesQuotaWait(cli, mentionsClaude, mentionsAntigravity) {
								continue
							}
							pausedCLISet[cli] = true
							if lim.At > 0 && (activeLimitAt == 0 || lim.At < activeLimitAt) {
								activeLimitAt = lim.At
							}
						}
					}
				}

				out.QuotaPaused++
				var sinceMS int64
				if waitAt > 0 {
					sinceMS = waitAt
				}
				if activeLimitAt > 0 && (sinceMS == 0 || activeLimitAt < sinceMS) {
					sinceMS = activeLimitAt
				}
				if sinceMS == 0 {
					sinceMS = updatedAt
				}
				if sinceMS > 0 && nowMS > sinceMS {
					ageSec := (nowMS - sinceMS) / 1000
					if ageSec > out.OldestPausedSec {
						out.OldestPausedSec = ageSec
					}
				}
				if out.SampleWait == "" && strings.TrimSpace(wait) != "" {
					out.SampleWait = excerpt(strings.TrimSpace(wait), 180)
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return out, err
	}
	_ = rows.Close()

	if len(pausedCLISet) > 0 {
		out.PausedCLIs = make([]string, 0, len(pausedCLISet))
		for cli := range pausedCLISet {
			out.PausedCLIs = append(out.PausedCLIs, cli)
		}
		slices.Sort(out.PausedCLIs)
	}

	cutoff24hMS := nowMS - (24 * time.Hour).Milliseconds()

	// Aggregate distinct entries into needs_person over the last 24h so
	// recurring automation gaps surface in periodic health reviews without
	// inflating counts when a single held PR updates its wait text in place,
	// scanning only last-24h needs_person rows via idx_babysit_waits_needs_person_recent
	// and probing each row's immediate predecessor via idx_babysit_waits_babysit_at
	// (WP-2734, audits 5863.9 & 5895.3).
	npArgs := append([]any{BabysitNeedsPerson, cutoff24hMS}, args...)
	// #nosec G202 -- repoFilter is a fixed SQL fragment; values are bound
	npRows, npErr := s.db.R.QueryContext(ctx, `
		SELECT bw.pr_id, bw.babysit_id, bw.id, bw.at, bw.wait, bw.reason_kind, bw.trigger_site, p.repo, p.number
		FROM babysit_waits bw
		JOIN pull_requests p ON p.id = bw.pr_id
		WHERE bw.state = ? AND bw.at >= ?
			AND `+repoFilter+`
		ORDER BY bw.at DESC, bw.id DESC`,
		npArgs...,
	)
	if npErr != nil {
		return out, npErr
	}
	type npWaitRow struct {
		prID, babysitID, id, at int64
		wait, rk, ts, repo      string
		number                  int
	}
	var recentNP []npWaitRow
	for npRows.Next() {
		var r npWaitRow
		if scanErr := npRows.Scan(&r.prID, &r.babysitID, &r.id, &r.at, &r.wait, &r.rk, &r.ts, &r.repo, &r.number); scanErr != nil {
			_ = npRows.Close()
			return out, scanErr
		}
		recentNP = append(recentNP, r)
	}
	if npErr := npRows.Err(); npErr != nil {
		_ = npRows.Close()
		return out, npErr
	}
	_ = npRows.Close()

	for _, r := range recentNP {
		var prevState, prevReason string
		prevErr := s.db.R.QueryRowContext(ctx, `
			SELECT state, reason_kind FROM babysit_waits
			WHERE babysit_id = ? AND (at < ? OR (at = ? AND id < ?))
			ORDER BY at DESC, id DESC LIMIT 1`,
			r.babysitID, r.at, r.at, r.id).Scan(&prevState, &prevReason)
		if prevErr == nil && prevState == BabysitNeedsPerson {
			// An empty reason_kind (from before migration 0408) has nothing
			// to compare with, so it's the same hold, as in setStateMeta.
			if prevReason == "" || r.rk == "" || r.rk == prevReason {
				continue
			}
		} else if prevErr != nil && !errors.Is(prevErr, sql.ErrNoRows) {
			return out, prevErr
		}
		agg := ensureTrigger(r.rk, r.ts, r.wait)
		agg.count24h++
		agg.distinctPRs[r.prID] = true
		addSamplePR(agg, r.repo, r.number)
		out.NeedsPerson24h++
		if agg.category == needsperson.CategoryAutomationGap {
			out.NeedsPersonGap24h++
		}
	}

	if len(triggersByKey) > 0 {
		out.NeedsPersonTriggers = make([]periodicreview.NeedsPersonTrigger, 0, len(triggersByKey))
		for _, agg := range triggersByKey {
			out.NeedsPersonTriggers = append(out.NeedsPersonTriggers, periodicreview.NeedsPersonTrigger{
				ReasonKind:  agg.reasonKind,
				TriggerSite: agg.triggerSite,
				Category:    agg.category,
				Count24h:    agg.count24h,
				DistinctPRs: len(agg.distinctPRs),
				ActivePRs:   len(agg.activePRs),
				SamplePRs:   agg.samplePRs,
				SampleWait:  agg.sampleWait,
			})
		}
		slices.SortFunc(out.NeedsPersonTriggers, func(a, b periodicreview.NeedsPersonTrigger) int {
			aGap := a.Category == needsperson.CategoryAutomationGap
			bGap := b.Category == needsperson.CategoryAutomationGap
			if aGap != bGap {
				if aGap {
					return -1
				}
				return 1
			}
			if c := stdcmp.Compare(b.Count24h, a.Count24h); c != 0 {
				return c
			}
			if c := stdcmp.Compare(b.ActivePRs, a.ActivePRs); c != 0 {
				return c
			}
			if c := stdcmp.Compare(a.ReasonKind, b.ReasonKind); c != 0 {
				return c
			}
			return stdcmp.Compare(a.TriggerSite, b.TriggerSite)
		})
		if len(out.NeedsPersonTriggers) > 10 {
			out.NeedsPersonTriggers = out.NeedsPersonTriggers[:10]
		}
	}

	gaveUpArgs := append([]any{BabysitGaveUp, cutoff24hMS}, args...)
	// #nosec G202 -- repoFilter is a fixed SQL fragment; values are bound
	if err := s.db.R.QueryRowContext(ctx, `
		SELECT count(DISTINCT p.id)
		FROM pull_requests p
		JOIN babysits b ON b.pr_id = p.id
		WHERE p.state IN ('open', 'draft')
			AND p.armed_at IS NOT NULL
			AND b.state = ?
			AND b.ended_at >= ?
			AND NOT EXISTS (SELECT 1 FROM babysits ba WHERE ba.pr_id = p.id AND ba.ended_at IS NULL)
			AND `+repoFilter,
		gaveUpArgs...,
	).Scan(&out.GaveUp24h); err != nil {
		return out, err
	}

	noBabysitArgs := append([]any{BabysitGaveUp, cutoff24hMS}, args...)
	// #nosec G202 -- repoFilter is a fixed SQL fragment; values are bound
	if err := s.db.R.QueryRowContext(ctx, `
		SELECT count(*)
		FROM pull_requests p
		WHERE p.state IN ('open', 'draft')
			AND p.armed_at IS NOT NULL
			AND NOT EXISTS (SELECT 1 FROM babysits ba WHERE ba.pr_id = p.id AND ba.ended_at IS NULL)
			AND NOT EXISTS (SELECT 1 FROM babysits bg WHERE bg.pr_id = p.id AND bg.state = ? AND bg.ended_at >= ?)
			AND `+repoFilter,
		noBabysitArgs...,
	).Scan(&out.NoBabysitterArmed); err != nil {
		return out, err
	}

	return out, nil
}

// collectUrgentPRStalls inspects armed open/draft ci-urgent pull requests via
// pure SQLite reads (zero network/forge/LLM calls) to detect urgent PRs stalled
// outside normal merge-line progression: usage-limit waits, audit retry loops,
// unaddressed review findings with no active round, failed checks with no
// active round, missing/gave-up babysitters, or resting/parked babysitters
// (WP-2568).
func (s *Service) collectUrgentPRStalls(
	ctx context.Context,
	projectID int64,
	now time.Time,
	includeServerWide bool,
) (projectStalls, fleetStalls []periodicreview.UrgentPRStall, projErr, fleetErr error) {
	type repoKey struct {
		forgeID int64
		repo    string
	}
	projRepos := map[repoKey]string{}
	allRepos := map[repoKey]string{}

	repoRows, err := s.db.R.QueryContext(ctx, `
		SELECT pr.project_id, p.key, pr.forge_id, pr.repo
		FROM project_repos pr
		JOIN projects p ON p.id = pr.project_id
		WHERE p.archived = 0
		ORDER BY pr.project_id, pr.forge_id, lower(pr.repo)`)
	if err != nil {
		return nil, nil, err, err
	}
	for repoRows.Next() {
		var pid, fid int64
		var pkey, repo string
		if scanErr := repoRows.Scan(&pid, &pkey, &fid, &repo); scanErr != nil {
			_ = repoRows.Close()
			return nil, nil, scanErr, scanErr
		}
		rk := repoKey{forgeID: fid, repo: strings.ToLower(repo)}
		if pid == projectID {
			projRepos[rk] = pkey
		}
		if _, exists := allRepos[rk]; !exists {
			allRepos[rk] = pkey
		}
	}
	if err := repoRows.Err(); err != nil {
		_ = repoRows.Close()
		return nil, nil, err, err
	}
	_ = repoRows.Close()

	// Pre-filter on JSON labels substring, then verify exact label membership via p.urgent().
	// #nosec G202 -- fixed column list; values are bound
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+prColsAs("p")+` FROM pull_requests p
		WHERE p.state IN ('open', 'draft')
			AND p.armed_at IS NOT NULL
			AND p.superseded_at IS NULL
			AND p.outside = 0
			AND p.labels LIKE '%"ci-urgent"%'
		ORDER BY p.repo COLLATE NOCASE, p.number`)
	if err != nil {
		return nil, nil, err, err
	}
	var prs []*PullRequest
	for rows.Next() {
		p, scanErr := scanPR(rows)
		if scanErr != nil {
			_ = rows.Close()
			return nil, nil, scanErr, scanErr
		}
		if p.urgent() {
			prs = append(prs, p)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, err, err
	}
	_ = rows.Close()

	if len(prs) == 0 {
		return nil, nil, nil, nil
	}

	nowMS := now.UnixMilli()
	for _, p := range prs {
		if ctx.Err() != nil {
			return projectStalls, fleetStalls, ctx.Err(), ctx.Err()
		}
		rk := repoKey{forgeID: p.ForgeID, repo: strings.ToLower(p.Repo)}
		projKey, inProject := projRepos[rk]
		fleetKey, inFleet := "", false
		if !inProject && includeServerWide {
			fleetKey, inFleet = allRepos[rk]
		}
		if !inProject && !inFleet {
			continue
		}
		ownerKey := projKey
		if !inProject {
			ownerKey = fleetKey
		}

		stall, stalled, evalErr := s.evaluateUrgentPRStall(ctx, p, ownerKey, now, nowMS)
		if evalErr != nil {
			if inProject && projErr == nil {
				projErr = evalErr
			} else if !inProject && fleetErr == nil {
				fleetErr = evalErr
			}
			continue
		}
		if !stalled {
			continue
		}
		if inProject {
			projectStalls = append(projectStalls, stall)
		} else {
			fleetStalls = append(fleetStalls, stall)
		}
	}

	sortUrgent := func(list []periodicreview.UrgentPRStall) {
		slices.SortStableFunc(list, func(a, b periodicreview.UrgentPRStall) int {
			if c := stdcmp.Compare(b.WaitSec, a.WaitSec); c != 0 {
				return c
			}
			if c := strings.Compare(strings.ToLower(a.Repo), strings.ToLower(b.Repo)); c != 0 {
				return c
			}
			return stdcmp.Compare(a.Number, b.Number)
		})
	}
	sortUrgent(projectStalls)
	sortUrgent(fleetStalls)
	if len(fleetStalls) > maxFleetUrgentPRStalls {
		fleetStalls = fleetStalls[:maxFleetUrgentPRStalls]
	}
	return projectStalls, fleetStalls, projErr, fleetErr
}

func (s *Service) evaluateUrgentPRStall(
	ctx context.Context,
	p *PullRequest,
	projectKey string,
	now time.Time,
	nowMS int64,
) (periodicreview.UrgentPRStall, bool, error) {
	b, err := s.activeBabysit(ctx, s.db.R, p.ID)
	if err != nil {
		return periodicreview.UrgentPRStall{}, false, err
	}
	var last *Babysit
	if b == nil {
		last, err = s.latestBabysit(ctx, s.db.R, p.ID)
		if err != nil {
			return periodicreview.UrgentPRStall{}, false, err
		}
	}

	// CI's result and the review gate's count are the head's only when they
	// were worked out on it. Left over from an earlier head they say nothing
	// yet: the babysitter and the merge read them as pending (babysit.go,
	// merge.go), so they are no failed check and no open finding here either.
	ciState, gateOpen := p.CIState, p.gateOpen
	if ciState != "" && !sameSHA(p.ciSHA, p.HeadSHA) {
		ciState = CIPending
	}
	if !sameSHA(p.gateSHA, p.HeadSHA) {
		gateOpen = 0
	}

	base := periodicreview.UrgentPRStall{
		ProjectKey: projectKey,
		Repo:       p.Repo,
		Number:     p.Number,
		Title:      p.Title,
		URL:        p.URL,
		Base:       p.BaseRef,
		Draft:      p.State == "draft",
		CIState:    ciState,
		GateOpen:   gateOpen,
	}
	if b != nil {
		base.BabysitState = b.State
	} else if last != nil {
		base.BabysitState = last.State
	}

	// 1. Audit retry loop / verifying audit exhaustion / prolonged active audit hold.
	// Checked even when a babysitter exists because audit retries stall merge progression.
	if stall, ok, err := s.checkUrgentPRAuditStall(ctx, p, base, now, nowMS); err != nil {
		return periodicreview.UrgentPRStall{}, false, err
	} else if ok {
		return stall, true, nil
	}

	// 2. No active babysitter (never attached or gave up).
	if b == nil {
		if last != nil && last.State == BabysitGaveUp {
			since := last.UpdatedAt
			if last.EndedAt != nil && !last.EndedAt.IsZero() {
				since = *last.EndedAt
			} else if since.IsZero() && p.ArmedAt != nil {
				since = *p.ArmedAt
			}
			waitSec := nonNegSeconds(now, since)
			if waitSec >= periodicreview.UrgentPRStallMinAgeSec {
				base.Reason = "no_babysitter"
				base.WaitSec = waitSec
				base.Detail = "babysitter gave up"
				if strings.TrimSpace(last.EndReason) != "" {
					base.Detail += ": " + strings.TrimSpace(last.EndReason)
				}
				return base, true, nil
			}
			return periodicreview.UrgentPRStall{}, false, nil
		}
		since := p.UpdatedAt
		if p.ArmedAt != nil && !p.ArmedAt.IsZero() {
			since = *p.ArmedAt
		}
		waitSec := nonNegSeconds(now, since)
		if waitSec >= periodicreview.UrgentPRStallMinAgeSec {
			base.Reason = "no_babysitter"
			base.WaitSec = waitSec
			base.Detail = "armed ci-urgent PR has no active babysitter"
			return base, true, nil
		}
		return periodicreview.UrgentPRStall{}, false, nil
	}

	waitIndicatesQuota := babysitWaitIndicatesQuota(b.Wait)

	// Actively running a babysit round (not held for Claude quota, and not in
	// an audit retry loop): progressing normally.
	if b.State == BabysitWorking && !waitIndicatesQuota {
		return periodicreview.UrgentPRStall{}, false, nil
	}

	waitSince := b.WaitSince
	if waitSince.IsZero() {
		waitSince = b.UpdatedAt
	}
	if waitSince.IsZero() && p.ArmedAt != nil {
		waitSince = *p.ArmedAt
	}
	waitSec := nonNegSeconds(now, waitSince)

	// 3. Usage-limit / quota wait (covers BabysitResting, BabysitWatching quota
	// waits with or without cli_limits, dual-provider "quotas are full", and
	// queued BabysitWorking rounds "held for Claude quota"). Non-quota resting
	// with a retained per-CLI cli_limits entry is NOT misclassified here.
	if b.State != BabysitNeedsPerson && waitIndicatesQuota {
		lowerWait := strings.ToLower(b.Wait)
		mentionsClaude := strings.Contains(lowerWait, "claude")
		mentionsAntigravity := strings.Contains(lowerWait, "antigravity")
		var earliestLimitAt int64
		var limitCLIs []string
		for cli, lim := range b.limits {
			if lim.Until <= nowMS {
				continue
			}
			if !cliMatchesQuotaWait(cli, mentionsClaude, mentionsAntigravity) {
				continue
			}
			limitCLIs = append(limitCLIs, cli)
			if lim.At > 0 && (earliestLimitAt == 0 || lim.At < earliestLimitAt) {
				earliestLimitAt = lim.At
			}
		}
		slices.Sort(limitCLIs)
		effWaitSec := waitSec
		if earliestLimitAt > 0 {
			if limSec := max(int64(0), (nowMS-earliestLimitAt)/1000); limSec > effWaitSec {
				effWaitSec = limSec
			}
		}
		if effWaitSec >= periodicreview.UrgentPRStallMinAgeSec {
			base.Reason = "usage_limit_wait"
			base.WaitSec = effWaitSec
			detail := strings.TrimSpace(b.Wait)
			if len(limitCLIs) > 0 {
				prefix := "active usage limit on " + strings.Join(limitCLIs, ",")
				if detail != "" {
					detail = prefix + " (" + detail + ")"
				} else {
					detail = prefix
				}
			}
			base.Detail = detail
			return base, true, nil
		}
	}

	// If a queued working round is held for quota but below the minimum stall
	// age, do not fall through into non-working branches.
	if b.State == BabysitWorking {
		return periodicreview.UrgentPRStall{}, false, nil
	}

	// 4. Unaddressed review comments, open blocking audit findings, or open
	// review gate findings with no active round.
	if waitSec >= periodicreview.UrgentPRStallMinAgeSec {
		comments, cErr := s.reviewComments(ctx, s.db.R, p.ID)
		if cErr != nil {
			return periodicreview.UrgentPRStall{}, false, cErr
		}
		// Only what holds the merge counts, as undealtComments has it: a late
		// minor finding, a waived nitpick and a copied finding outside the
		// diff stay undealt on purpose, start no round and block nothing.
		openComments := len(s.holdingComments(ctx, p, b, comments, true))
		openAuditFindings := len(s.auditRoundWork(ctx, b, p.ID))
		if openComments > 0 || openAuditFindings > 0 || gateOpen > 0 {
			base.Reason = "unaddressed_comment"
			base.WaitSec = waitSec
			base.GateOpen = max(gateOpen, openComments) + openAuditFindings
			var parts []string
			if openComments > 0 {
				parts = append(parts, fmt.Sprintf("%d unaddressed review comment(s)", openComments))
			}
			if openAuditFindings > 0 {
				parts = append(parts, fmt.Sprintf("%d open audit finding(s)", openAuditFindings))
			}
			if gateOpen > 0 {
				parts = append(parts, fmt.Sprintf("%d open review gate finding(s)", gateOpen))
			}
			base.Detail = fmt.Sprintf("%s with no active round (state=%s)", strings.Join(parts, ", "), b.State)
			if w := strings.TrimSpace(b.Wait); w != "" {
				base.Detail += ": " + w
			}
			return base, true, nil
		}
	}

	// 5. Failed CI checks with no active round.
	if strings.EqualFold(ciState, CIFailed) && waitSec >= periodicreview.UrgentPRStallMinAgeSec {
		base.Reason = "failed_check"
		base.WaitSec = waitSec
		base.Detail = fmt.Sprintf("CI failed with no active round (state=%s)", b.State)
		if w := strings.TrimSpace(b.Wait); w != "" {
			base.Detail += ": " + w
		}
		return base, true, nil
	}

	// 6. Babysitter resting or parked on needs_person on a ci-urgent PR.
	if (b.State == BabysitResting || b.State == BabysitNeedsPerson) && waitSec >= periodicreview.UrgentPRStallMinAgeSec {
		base.Reason = "babysitter_stalled"
		base.WaitSec = waitSec
		base.Detail = fmt.Sprintf("babysitter %s", b.State)
		if w := strings.TrimSpace(b.Wait); w != "" {
			base.Detail += ": " + w
		}
		return base, true, nil
	}

	return periodicreview.UrgentPRStall{}, false, nil
}

func (s *Service) checkUrgentPRAuditStall(
	ctx context.Context,
	p *PullRequest,
	base periodicreview.UrgentPRStall,
	now time.Time,
	nowMS int64,
) (periodicreview.UrgentPRStall, bool, error) {
	// 1a. Exhausted verifying follow-up audit.
	if p.HeadSHA != "" {
		needed, _, err := s.unverifiedFollowUpInfo(ctx, p)
		if err != nil {
			return periodicreview.UrgentPRStall{}, false, err
		}
		if needed {
			if plan, ok := s.verifyRetryPlanFor(ctx, p); ok && plan.asks {
				base.Reason = "audit_retry_loop"
				base.AuditRetries = max(plan.retries, 2)
				if p.ArmedAt != nil {
					base.WaitSec = nonNegSeconds(now, *p.ArmedAt)
				}
				base.Detail = fmt.Sprintf("verifying follow-up audit #%d %s after %d retry(s)",
					plan.auditID, plan.endedWhy(), plan.retries)
				return base, true, nil
			}
		}
	}

	// 1b. Active PR/footprint audit on the current head in a retry loop or held >= 20m.
	// Active audits normally leave to_sha empty until completion, so resolve
	// target via coalesce(to_sha, ref) and kernel.SameSHA (matching ci_doctor_verify.go).
	activeAudits, err := s.doctorActivePRAudits(ctx, p.ID)
	if err != nil {
		return periodicreview.UrgentPRStall{}, false, err
	}
	for _, a := range activeAudits {
		if a.createdAt <= 0 {
			continue
		}
		if p.HeadSHA != "" {
			target := stdcmp.Or(strings.TrimSpace(a.toSHA), strings.TrimSpace(a.ref))
			if target == "" || !kernel.SameSHA(target, p.HeadSHA) {
				continue
			}
		}
		ageSec := max(int64(0), (nowMS-a.createdAt)/1000)
		if a.retries >= 2 || ageSec >= periodicreview.UrgentPRStallMinAgeSec {
			base.Reason = "audit_retry_loop"
			base.WaitSec = ageSec
			base.AuditRetries = a.retries
			base.Detail = fmt.Sprintf("active audit #%d (%s) stuck with %d retry(s)", a.id, a.status, a.retries)
			return base, true, nil
		}
	}

	// 1c. Multiple failed/limited audits on the current head within the lookback
	// window with no subsequent passing audit on this head.
	cutoffMS := nowMS - urgentAuditLookback.Milliseconds()
	if p.headAt != nil && p.headAt.UnixMilli() > cutoffMS {
		cutoffMS = p.headAt.UnixMilli()
	}
	failRows, err := s.db.R.QueryContext(ctx, `
		SELECT ref, to_sha, created_at
		FROM code_audits
		WHERE pr_id = ?
			AND status IN ('failed', 'limited')
			AND created_at >= ?`,
		p.ID, cutoffMS,
	)
	if err != nil {
		return periodicreview.UrgentPRStall{}, false, err
	}
	var failedCount int
	var earliestFailMS, latestFailMS int64
	for failRows.Next() {
		var ref, toSHA string
		var createdAt int64
		if scanErr := failRows.Scan(&ref, &toSHA, &createdAt); scanErr != nil {
			_ = failRows.Close()
			return periodicreview.UrgentPRStall{}, false, scanErr
		}
		if p.HeadSHA != "" {
			target := stdcmp.Or(strings.TrimSpace(toSHA), strings.TrimSpace(ref))
			if target == "" || !kernel.SameSHA(target, p.HeadSHA) {
				continue
			}
		}
		failedCount++
		if earliestFailMS == 0 || createdAt < earliestFailMS {
			earliestFailMS = createdAt
		}
		if createdAt > latestFailMS {
			latestFailMS = createdAt
		}
	}
	if err := failRows.Err(); err != nil {
		_ = failRows.Close()
		return periodicreview.UrgentPRStall{}, false, err
	}
	_ = failRows.Close()

	if failedCount >= 2 {
		passRows, err := s.db.R.QueryContext(ctx, `
			SELECT ref, to_sha
			FROM code_audits
			WHERE pr_id = ?
				AND status = 'done'
				AND requeued_as IS NULL
				AND created_at >= ?`,
			p.ID, latestFailMS,
		)
		if err != nil {
			return periodicreview.UrgentPRStall{}, false, err
		}
		passed := false
		for passRows.Next() {
			var ref, toSHA string
			if scanErr := passRows.Scan(&ref, &toSHA); scanErr != nil {
				_ = passRows.Close()
				return periodicreview.UrgentPRStall{}, false, scanErr
			}
			if p.HeadSHA == "" {
				passed = true
				break
			}
			target := stdcmp.Or(strings.TrimSpace(toSHA), strings.TrimSpace(ref))
			if target != "" && kernel.SameSHA(target, p.HeadSHA) {
				passed = true
				break
			}
		}
		if err := passRows.Err(); err != nil {
			_ = passRows.Close()
			return periodicreview.UrgentPRStall{}, false, err
		}
		_ = passRows.Close()
		if !passed {
			base.Reason = "audit_retry_loop"
			base.WaitSec = max(int64(0), (nowMS-earliestFailMS)/1000)
			base.AuditRetries = failedCount
			base.Detail = fmt.Sprintf("%d failed/limited audit(s) on current head with no passing audit", failedCount)
			return base, true, nil
		}
	}
	return periodicreview.UrgentPRStall{}, false, nil
}

func babysitWaitIndicatesQuota(wait string) bool {
	lowerWait := strings.ToLower(wait)
	return isBabysitQuotaWait(wait) ||
		strings.Contains(lowerWait, "held for claude quota") ||
		strings.Contains(lowerWait, "usage limit") ||
		strings.Contains(lowerWait, "quota is") ||
		strings.Contains(lowerWait, "quotas are")
}

func cliMatchesQuotaWait(cli string, mentionsClaude, mentionsAntigravity bool) bool {
	if !mentionsClaude && !mentionsAntigravity {
		return true
	}
	c := strings.ToLower(strings.TrimSpace(cli))
	if mentionsClaude && strings.Contains(c, "claude") {
		return true
	}
	if mentionsAntigravity && (strings.Contains(c, "antigravity") || strings.Contains(c, "gemini")) {
		return true
	}
	return false
}

func nonNegSeconds(now, since time.Time) int64 {
	if since.IsZero() {
		return 0
	}
	return max(int64(0), int64(now.Sub(since).Seconds()))
}

// collectRecentAuditCounts returns total finished/failed/limited audits and
// failed/limited audits over the last 2 hours. Pass projectID > 0 for project
// scope, or projectID == 0 for fleet scope across non-archived projects.
func (s *Service) collectRecentAuditCounts(ctx context.Context, projectID, nowMS int64) (total, failed int, err error) {
	cutoffMS := nowMS - recentAuditWindow.Milliseconds()
	if projectID > 0 {
		err = s.db.R.QueryRowContext(ctx, `
			SELECT
				count(*),
				coalesce(sum(CASE WHEN status IN ('failed', 'limited') THEN 1 ELSE 0 END), 0)
			FROM code_audits
			WHERE project_id = ? AND created_at >= ? AND status IN ('done', 'failed', 'limited')`,
			projectID, cutoffMS,
		).Scan(&total, &failed)
		return total, failed, err
	}
	err = s.db.R.QueryRowContext(ctx, `
		SELECT
			count(*),
			coalesce(sum(CASE WHEN ca.status IN ('failed', 'limited') THEN 1 ELSE 0 END), 0)
		FROM code_audits ca
		JOIN projects p ON p.id = ca.project_id
		WHERE p.archived = 0 AND ca.created_at >= ? AND ca.status IN ('done', 'failed', 'limited')`,
		cutoffMS,
	).Scan(&total, &failed)
	return total, failed, err
}

// ── Reactive incident triggering (WP-2568) ──────────────────────────────────

type periodicIncidentState struct {
	exists          bool
	activeFP        string
	activeSince     *int64
	lastTriggeredAt *int64
	lastTriggeredFP string
	triggerStreak   int
	lastClearedAt   *int64
}

func (s *Service) loadPeriodicIncidentState(ctx context.Context, q queryer, projectID int64) (periodicIncidentState, error) {
	var st periodicIncidentState
	var activeSince, lastTriggeredAt, lastClearedAt sql.NullInt64
	err := q.QueryRowContext(ctx, `
		SELECT active_fingerprint, active_since, last_triggered_at, last_triggered_fp, trigger_streak, last_cleared_at
		FROM periodic_review_incident_state
		WHERE project_id = ?`,
		projectID,
	).Scan(&st.activeFP, &activeSince, &lastTriggeredAt, &st.lastTriggeredFP, &st.triggerStreak, &lastClearedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	st.exists = true
	st.activeSince = ptrInt(activeSince)
	st.lastTriggeredAt = ptrInt(lastTriggeredAt)
	st.lastClearedAt = ptrInt(lastClearedAt)
	return st, nil
}

func (s *Service) clearPeriodicIncidentState(ctx context.Context, projectID, nowMS int64) {
	st, err := s.loadPeriodicIncidentState(ctx, s.db.R, projectID)
	if err != nil {
		s.log.WarnContext(ctx, "read periodic review incident state", "project_id", projectID, "err", err)
		return
	}
	if !st.exists || st.activeFP == "" {
		return // already healthy: zero DB writes
	}
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		_, err := t.ExecContext(ctx, `
			UPDATE periodic_review_incident_state
			SET active_fingerprint = '', active_since = NULL, trigger_streak = 0,
				last_cleared_at = ?, updated_at = ?
			WHERE project_id = ? AND active_fingerprint != ''`,
			nowMS, nowMS, projectID,
		)
		return err
	}); err != nil {
		s.log.WarnContext(ctx, "clear periodic review incident state", "project_id", projectID, "err", err)
	}
}

func upsertPeriodicIncidentTriggered(ctx context.Context, t *tx, projectID int64, fp string, nowMS int64, incrementStreak bool) error {
	var prevActiveFP, prevTriggeredFP string
	var prevActiveSince, prevTriggeredAt, prevClearedAt sql.NullInt64
	var prevStreak int
	err := t.QueryRowContext(ctx, `
		SELECT active_fingerprint, active_since, last_triggered_at, last_triggered_fp, trigger_streak, last_cleared_at
		FROM periodic_review_incident_state
		WHERE project_id = ?`,
		projectID,
	).Scan(&prevActiveFP, &prevActiveSince, &prevTriggeredAt, &prevTriggeredFP, &prevStreak, &prevClearedAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	activeSince := nowMS
	if prevActiveFP == fp && prevActiveSince.Valid && prevActiveSince.Int64 > 0 {
		activeSince = prevActiveSince.Int64
	}
	sameUnbroken := prevTriggeredFP == fp && prevTriggeredAt.Valid && (!prevClearedAt.Valid || prevClearedAt.Int64 < prevTriggeredAt.Int64)
	streak := 1
	if sameUnbroken {
		if incrementStreak {
			streak = prevStreak + 1
		} else {
			streak = max(prevStreak, 1)
		}
	}

	_, err = t.ExecContext(ctx, `
		INSERT INTO periodic_review_incident_state(
			project_id, active_fingerprint, active_since, last_triggered_at, last_triggered_fp,
			trigger_streak, last_cleared_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(project_id) DO UPDATE SET
			active_fingerprint = excluded.active_fingerprint,
			active_since = excluded.active_since,
			last_triggered_at = excluded.last_triggered_at,
			last_triggered_fp = excluded.last_triggered_fp,
			trigger_streak = excluded.trigger_streak,
			updated_at = excluded.updated_at`,
		projectID, fp, activeSince, nowMS, fp, streak, prevClearedAt, nowMS,
	)
	return err
}

func (s *Service) hasArmedPRsInScope(ctx context.Context, projectID int64, includeServerWide bool) (bool, error) {
	var n int
	var err error
	if includeServerWide {
		err = s.db.R.QueryRowContext(ctx, `
			SELECT 1 FROM pull_requests p
			WHERE p.armed_at IS NOT NULL AND p.state IN ('open', 'draft')
				AND EXISTS (
					SELECT 1 FROM project_repos pr
					JOIN projects proj ON proj.id = pr.project_id
					WHERE proj.archived = 0 AND pr.forge_id = p.forge_id AND lower(pr.repo) = lower(p.repo)
				)
			LIMIT 1`).Scan(&n)
	} else {
		err = s.db.R.QueryRowContext(ctx, `
			SELECT 1 FROM pull_requests p
			JOIN project_repos pr ON pr.forge_id = p.forge_id AND lower(pr.repo) = lower(p.repo)
			WHERE pr.project_id = ? AND p.armed_at IS NOT NULL AND p.state IN ('open', 'draft')
			LIMIT 1`,
			projectID,
		).Scan(&n)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && n == 1, err
}

// probeOperationalStalls runs a cheap, zero-network, zero-LLM SQLite stall
// check for projectID (and fleet-wide when includeServerWide is true).
func (s *Service) probeOperationalStalls(ctx context.Context, projectID int64, projectKey string, now time.Time, includeServerWide bool) (*periodicreview.IncidentAssessment, error) {
	nowMS := now.UnixMilli()
	probe := periodicreview.Snapshot{
		ProjectKey: projectKey,
		CapturedAt: now,
		ServerWide: includeServerWide,
	}

	hasArmed, err := s.hasArmedPRsInScope(ctx, projectID, includeServerWide)
	if err != nil {
		return nil, err
	}
	if hasArmed {
		projLines, fleetLines, mlErr, fleetErr := s.collectMergeLineStatuses(ctx, projectID, now, includeServerWide)
		if mlErr != nil {
			return nil, mlErr
		}
		if includeServerWide && fleetErr != nil {
			return nil, fleetErr
		}
		probe.CI.MergeLines = projLines
		probe.CI.FleetMergeLines = fleetLines

		projUrgent, fleetUrgent, uErr, fuErr := s.collectUrgentPRStalls(ctx, projectID, now, includeServerWide)
		if uErr != nil {
			return nil, uErr
		}
		if includeServerWide && fuErr != nil {
			return nil, fuErr
		}
		probe.CI.UrgentPRStalls = projUrgent
		probe.CI.FleetUrgentPRStalls = fleetUrgent
	}

	bh, err := s.collectBabysitterHealth(ctx, projectID, nowMS)
	if err != nil {
		return nil, err
	}
	probe.Problems.Babysitters = bh
	if includeServerWide {
		fbh, ferr := s.collectBabysitterHealth(ctx, 0, nowMS)
		if ferr != nil {
			return nil, ferr
		}
		probe.Problems.FleetBabysitters = &fbh
	}

	tot, fail, err := s.collectRecentAuditCounts(ctx, projectID, nowMS)
	if err != nil {
		return nil, err
	}
	probe.Reviews.Adversarial.RecentAuditsTotal = tot
	probe.Reviews.Adversarial.RecentAuditsFailed = fail
	if includeServerWide {
		ftot, ffail, ferr := s.collectRecentAuditCounts(ctx, 0, nowMS)
		if ferr != nil {
			return nil, ferr
		}
		probe.Reviews.Adversarial.FleetRecentAuditsTotal = ftot
		probe.Reviews.Adversarial.FleetRecentAuditsFailed = ffail
	}

	return periodicreview.EvaluateIncident(&probe), nil
}

// triggerIncidentPeriodicReviews evaluates cheap deterministic stall checks on
// every enabled project and queues an out-of-band admin review run when a
// critical merge-line, babysitter, or audit stall is active and passes all
// anti-storm safeguards (active-run suppression, per-fingerprint cooldown with
// backoff, min gap, and 24h cap). Healthy projects perform zero full snapshots,
// zero DB writes, and zero LLM calls.
func (s *Service) triggerIncidentPeriodicReviews(ctx context.Context) {
	type cfgRow struct {
		projectID int64
		ownerID   int64
		raw       string
	}
	rows, err := s.db.R.QueryContext(ctx, `
		SELECT c.project_id, coalesce(c.owner_user_id, 0), c.config_json
		FROM periodic_review_configs c
		JOIN projects p ON p.id = c.project_id
		WHERE p.archived = 0
		ORDER BY c.project_id`)
	if err != nil {
		s.log.WarnContext(ctx, "list periodic review configs for incident trigger", "err", err)
		return
	}
	var list []cfgRow
	for rows.Next() {
		var r cfgRow
		if scanErr := rows.Scan(&r.projectID, &r.ownerID, &r.raw); scanErr != nil {
			s.log.WarnContext(ctx, "scan periodic review config for incident trigger", "err", scanErr)
			break
		}
		list = append(list, r)
	}
	_ = rows.Close()

	now := s.now()
	nowMS := now.UnixMilli()

	for _, r := range list {
		if ctx.Err() != nil {
			return
		}
		rawCfg := periodicreview.Config{IncidentTrigger: periodicreview.DefaultIncidentTriggerConfig()}
		if err := json.Unmarshal([]byte(r.raw), &rawCfg); err != nil {
			continue
		}
		cfg, err := periodicreview.NormalizeConfig(rawCfg)
		if err != nil || !cfg.Enabled || !cfg.IncidentTrigger.Enabled {
			continue
		}
		p, err := s.projectByID(ctx, s.db.R, r.projectID)
		if err != nil {
			continue
		}
		ownerID, ownerErr := s.resolvePeriodicReviewOwner(ctx, p.ID, r.ownerID)
		if ownerErr != nil {
			s.log.WarnContext(ctx, "skipping incident periodic review: resolve owner", "project", p.Key, "err", ownerErr)
			continue
		}
		if ownerID == 0 && s.LLM == nil {
			continue
		}
		ownerIsAdmin, admErr := s.userIsAdmin(ctx, ownerID)
		if admErr != nil {
			ownerIsAdmin = false
		}
		includeServerWide := false
		if ownerIsAdmin {
			if onlyAdmins, memErr := s.projectHasOnlyAdmins(ctx, p.ID); memErr == nil {
				includeServerWide = onlyAdmins
			}
		}

		assessment, probeErr := s.probeOperationalStalls(ctx, p.ID, p.Key, now, includeServerWide)
		if probeErr != nil {
			s.log.WarnContext(ctx, "probe operational stalls", "project", p.Key, "err", probeErr)
			continue
		}
		if assessment == nil || !assessment.Triggered {
			s.clearPeriodicIncidentState(ctx, p.ID, nowMS)
			continue
		}

		allowed, reason := s.shouldTriggerPeriodicIncident(ctx, p.ID, cfg.IncidentTrigger, assessment.Fingerprint, nowMS)
		if !allowed {
			s.log.DebugContext(ctx, "suppressing incident periodic review", "project", p.Key, "fp", assessment.Fingerprint, "reason", reason)
			continue
		}

		// Collect full deterministic snapshot only once safeguards pass.
		snap := s.collectHealthSnapshot(ctx, p.ID, p.Key, periodicWindowDays(periodicreview.CadenceDaily), includeServerWide)
		snap.Cadence = periodicreview.CadenceDaily
		if snap.Incident == nil || !snap.Incident.Triggered {
			s.clearPeriodicIncidentState(ctx, p.ID, nowMS)
			continue
		}
		prev := s.latestPeriodicSnapshot(ctx, p.ID, periodicreview.CadenceDaily, includeServerWide)
		delta := periodicreview.ComputeDelta(prev, snap)

		snapBytes, err := json.Marshal(snap)
		if err != nil {
			s.log.WarnContext(ctx, "marshal incident review snapshot", "project", p.Key, "err", err)
			continue
		}
		deltaBytes, err := json.Marshal(delta)
		if err != nil {
			s.log.WarnContext(ctx, "marshal incident review delta", "project", p.Key, "err", err)
			continue
		}

		fp := snap.Incident.Fingerprint
		var runOwner any
		if ownerID > 0 {
			runOwner = ownerID
		}
		var inserted bool
		if err := s.write(ctx, SystemActor(), func(t *tx) error {
			// Re-validate active run, daily cap, min-gap, and cooldown inside
			// the write transaction for the final snapshot's fingerprint.
			ok, why := s.shouldTriggerPeriodicIncidentQ(ctx, t, p.ID, cfg.IncidentTrigger, fp, nowMS)
			if !ok {
				s.log.DebugContext(ctx, "suppressing incident periodic review in write tx", "project", p.Key, "fp", fp, "reason", why)
				return nil
			}
			periodKey, keyErr := nextIncidentPeriodKey(ctx, t, p.ID, periodicreview.CadenceDaily, nowMS, fp)
			if keyErr != nil {
				return keyErr
			}
			res, execErr := t.ExecContext(ctx, `
				INSERT INTO periodic_review_runs(
					project_id, owner_user_id, cadence, period_key, attempt, trigger_kind, status, model,
					server_wide, snapshot_json, deltas_json, report_json, report_text,
					started_at
				) VALUES (?, ?, ?, ?, 1, ?, ?, '', ?, ?, ?, '{}', '', ?)
				ON CONFLICT(project_id, cadence, period_key, attempt) DO NOTHING`,
				p.ID, runOwner, periodicreview.CadenceDaily, periodKey,
				periodicreview.TriggerIncident, periodicreview.StatusQueued,
				boolInt(snap.ServerWide), string(snapBytes), string(deltaBytes), nowMS,
			)
			if execErr != nil {
				return execErr
			}
			if n, _ := res.RowsAffected(); n > 0 {
				inserted = true
				if err := upsertPeriodicIncidentTriggered(ctx, t, p.ID, fp, nowMS, true); err != nil {
					return err
				}
				t.emit(&Event{Kind: EvPeriodicReview, ProjectID: p.ID, Field: "run", New: periodicreview.StatusQueued})
			}
			return nil
		}); err != nil {
			s.log.WarnContext(ctx, "insert incident periodic review run", "project", p.Key, "fp", fp, "err", err)
			continue
		}
		if inserted {
			s.log.InfoContext(ctx, "triggered incident periodic admin review",
				"project", p.Key, "fp", fp, "signals", len(snap.Incident.Signals), "summary", snap.Incident.Summary)
		}
	}
}

func (s *Service) shouldTriggerPeriodicIncident(ctx context.Context, projectID int64, ic periodicreview.IncidentTriggerConfig, fp string, nowMS int64) (bool, string) {
	return s.shouldTriggerPeriodicIncidentQ(ctx, s.db.R, projectID, ic, fp, nowMS)
}

func (s *Service) shouldTriggerPeriodicIncidentQ(ctx context.Context, q queryer, projectID int64, ic periodicreview.IncidentTriggerConfig, fp string, nowMS int64) (bool, string) {
	// 1. Active-run suppression (any cadence or trigger kind).
	var active int
	if err := q.QueryRowContext(ctx, `
		SELECT count(*) FROM periodic_review_runs
		WHERE project_id = ? AND status IN (?, ?, ?)`,
		projectID, periodicreview.StatusQueued, periodicreview.StatusRunning, periodicreview.StatusVerifying,
	).Scan(&active); err != nil {
		return false, "check active runs failed: " + err.Error()
	}
	if active > 0 {
		return false, "active review run already in progress"
	}

	// 2. Daily incident trigger cap (exclude manually cancelled runs).
	var recentCount int
	cutoff24h := nowMS - (24 * time.Hour).Milliseconds()
	if err := q.QueryRowContext(ctx, `
		SELECT count(*) FROM periodic_review_runs
		WHERE project_id = ? AND trigger_kind = ? AND status != ? AND started_at >= ?`,
		projectID, periodicreview.TriggerIncident, periodicreview.StatusCancelled, cutoff24h,
	).Scan(&recentCount); err != nil {
		return false, "check daily cap failed: " + err.Error()
	}
	maxPerDay := ic.MaxPerDay
	if maxPerDay <= 0 {
		maxPerDay = periodicreview.DefaultIncidentMaxPerDay
	}
	if recentCount >= maxPerDay {
		return false, fmt.Sprintf("daily incident cap reached (%d/%d)", recentCount, maxPerDay)
	}

	// 3. Durable cooldown & exponential backoff on unchanged fingerprint.
	st, err := s.loadPeriodicIncidentState(ctx, q, projectID)
	if err != nil {
		return false, "load incident state failed: " + err.Error()
	}
	if st.lastTriggeredAt != nil {
		minGap := time.Duration(stdcmp.Or(ic.MinGapMinutes, periodicreview.DefaultIncidentMinGapMin)) * time.Minute
		elapsed := nowMS - *st.lastTriggeredAt
		if elapsed < minGap.Milliseconds() {
			return false, "within minimum gap between incident triggers"
		}
		sameUnbroken := st.lastTriggeredFP == fp && (st.lastClearedAt == nil || *st.lastClearedAt < *st.lastTriggeredAt)
		if sameUnbroken {
			baseCooldown := time.Duration(stdcmp.Or(ic.CooldownMinutes, periodicreview.DefaultIncidentCooldownMin)) * time.Minute
			cooldown := periodicreview.IncidentCooldown(baseCooldown, st.triggerStreak)
			if elapsed < cooldown.Milliseconds() {
				return false, fmt.Sprintf("same incident fingerprint %s in cooldown (streak=%d)", fp, st.triggerStreak)
			}
		}
	}

	return true, ""
}

func nextIncidentPeriodKey(ctx context.Context, q queryer, projectID int64, cadence string, nowMS int64, fp string) (string, error) {
	shortFP := fp
	if len(shortFP) > 8 {
		shortFP = shortFP[:8]
	}
	base := fmt.Sprintf("incident-%d-%s", nowMS, shortFP)
	cand := base
	for i := 2; i < 1000; i++ {
		var exists int
		if err := q.QueryRowContext(ctx, `
			SELECT count(*) FROM periodic_review_runs
			WHERE project_id = ? AND cadence = ? AND period_key = ?`,
			projectID, cadence, cand,
		).Scan(&exists); err != nil {
			return "", err
		}
		if exists == 0 {
			return cand, nil
		}
		cand = fmt.Sprintf("%s-%d", base, i)
	}
	return fmt.Sprintf("%s-%d", base, nowMS), nil
}

// ── Quota-resilient model & verifier dispatch (WP-2568) ─────────────────────

var (
	periodicQuotaSafetyPrimary = []periodicreview.ModelChoice{
		{CLI: assessorCLI, Model: periodicreview.DefaultModelName, Effort: periodicreview.DefaultModelEffort},
		{CLI: assessorCLI, Model: "claude-sonnet-5-5", Effort: "high"},
	}
	// periodicQuotaSafetyVerify lists strictly confinable CLIs (reviewCLIs:
	// claude, opencode) because coverage verification runs on confined
	// JobReview jobs (WP-2865).
	periodicQuotaSafetyVerify = []periodicreview.ModelChoice{
		{CLI: "opencode", Model: opencode.OpenLLMsVerify},
		{CLI: "opencode"},
		{CLI: claudeCLI, Model: periodicreview.DefaultVerifyModel},
	}
)

// periodicSafetyModels is safety with its Antigravity Sonnet raised to the
// newest one ownerID's runners offer, at the effort safety names (WP-2677).
func (s *Service) periodicSafetyModels(ctx context.Context, ownerID int64, safety []periodicreview.ModelChoice) []periodicreview.ModelChoice {
	sonnet, _ := strength.SplitEffort(s.antigravitySonnetAuditModelFor(ctx, ownerID).Model)
	out := slices.Clone(safety)
	for i := range out {
		if isAntigravitySonnetModel(AgentModel{CLI: out[i].CLI, Model: out[i].Model}) {
			out[i].Model = sonnet
		}
	}
	return out
}

// periodicModelQuotaBlocked reports whether m is currently unavailable due to
// exhausted provider quota or an active Claude quota guard/pause hold for
// ownerID (WP-2568, reusing WP-2514 and WP-2460 primitives).
func (s *Service) periodicModelQuotaBlocked(ctx context.Context, ownerID, projectID int64, m periodicreview.ModelChoice, now time.Time) bool {
	if ownerID <= 0 || m.CLI == "" {
		return false
	}
	if s.auditModelSpent(ctx, ownerID, AgentModel{CLI: m.CLI, Model: m.Model}, now) {
		return true
	}
	if strings.EqualFold(m.CLI, claudeCLI) {
		if hold, err := s.claudeQuotaHoldFor(ctx, s.db.R, ownerID, projectID); err == nil && hold != nil {
			return true
		}
	}
	return false
}

// periodicPrimaryChain builds the ordered runner model chain for a periodic
// review run. Configured primary and fallback models come first, followed by
// deduplicated non-Claude Antigravity safety models so both quota exhaustion
// and non-quota runner failures can fall back across runners before dropping
// to the LLM gateway (WP-2568, WP-2865).
func (s *Service) periodicPrimaryChain(ctx context.Context, ownerID, projectID int64, cfg periodicreview.Config, now time.Time) []periodicreview.ModelChoice {
	chain := make([]periodicreview.ModelChoice, 0, 1+len(cfg.FallbackModels)+len(periodicQuotaSafetyPrimary))
	seen := map[string]bool{}
	add := func(m periodicreview.ModelChoice) {
		lbl := m.Label()
		if seen[lbl] {
			return
		}
		seen[lbl] = true
		chain = append(chain, m)
	}
	add(cfg.Model)
	for _, fb := range cfg.FallbackModels {
		add(fb)
	}
	for _, sf := range s.periodicSafetyModels(ctx, ownerID, periodicQuotaSafetyPrimary) {
		add(sf)
	}
	return chain
}

// periodicVerifyChain builds the ordered runner model chain for coverage
// verification. Because verification runs as a confined JobReview, only
// confinable CLIs (reviewCLIs: claude, opencode) are included, and confinable
// opencode/claude safety fallbacks are always appended (deduplicated) before
// falling back to the LLM gateway (WP-2865).
func (s *Service) periodicVerifyChain(ctx context.Context, ownerID, projectID int64, cfg periodicreview.Config, now time.Time) []periodicreview.ModelChoice {
	chain := make([]periodicreview.ModelChoice, 0, 1+len(periodicQuotaSafetyVerify))
	seen := map[string]bool{}
	add := func(m periodicreview.ModelChoice) {
		cli := strings.ToLower(strings.TrimSpace(m.CLI))
		if !slices.Contains(reviewCLIs, cli) {
			return
		}
		m.CLI = cli
		lbl := m.Label()
		if seen[lbl] {
			return
		}
		seen[lbl] = true
		chain = append(chain, m)
	}
	add(cfg.VerifyModel)
	for _, sf := range periodicQuotaSafetyVerify {
		add(sf)
	}
	return chain
}

const maxPeriodicJobAttempts = 4

// periodicRunTriedModels returns the set of cli/model labels already attempted
// for a periodic review run's runner_jobs (preventing infinite retry loops even
// if quota state or config changes mid-run) along with the total job count.
func (s *Service) periodicRunTriedModels(ctx context.Context, source string, runID int64) (map[string]bool, int) {
	tried := map[string]bool{}
	rows, err := s.db.R.QueryContext(ctx, `
		SELECT input FROM runner_jobs
		WHERE source = ? AND source_id = ?`,
		source, runID,
	)
	if err != nil {
		return tried, 0
	}
	defer func() { _ = rows.Close() }()
	count := 0
	for rows.Next() {
		var raw string
		if rows.Scan(&raw) != nil {
			continue
		}
		count++
		var aj AgentJob
		if json.Unmarshal([]byte(raw), &aj) == nil {
			lbl := periodicreview.ModelChoice{
				CLI:    strings.ToLower(strings.TrimSpace(aj.CLI)),
				Model:  strings.TrimSpace(aj.Model),
				Effort: strings.ToLower(strings.TrimSpace(aj.Effort)),
			}.Label()
			tried[lbl] = true
		}
	}
	return tried, count
}

// notePeriodicJobLimit records a runner job's plan/quota exhaustion into
// auditSpent so subsequent fallback and verification steps skip the exhausted
// CLI/model. Transient HTTP 429 / "rate limit" messages are excluded so a
// brief burst never poisons instance-wide audits or babysitters (WP-2514).
func (s *Service) notePeriodicJobLimit(ctx context.Context, ownerID int64, job *stepJob, fallbackLabel string) {
	if job == nil || ownerID <= 0 || job.State != "failed" {
		return
	}
	if !PlanLimitText(job.Error) || strings.Contains(strings.ToLower(job.Error), "rate limit") {
		return
	}
	cli, model, _ := s.periodicStepJobCLIModel(ctx, job.ID, fallbackLabel)
	if cli == "" {
		return
	}
	pool := quotaPoolForCLI(cli, model)
	until, _ := s.limitLiftsPool(ctx, ownerID, job.Error, pool)
	s.auditSpent.noteUntil(s.now(), until, ownerID, cli, model)
}

func splitPeriodicLabelEffort(s string) (base, effort string) {
	idx := strings.LastIndexByte(s, ':')
	if idx <= 0 || idx == len(s)-1 {
		return s, ""
	}
	eff := strings.ToLower(strings.TrimSpace(s[idx+1:]))
	switch eff {
	case "low", "medium", "high", "xhigh", "max":
		return strings.TrimSpace(s[:idx]), eff
	default:
		return s, ""
	}
}

func (s *Service) periodicStepJobCLIModel(ctx context.Context, jobID int64, fallbackLabel string) (cli, model, effort string) {
	if jobID > 0 {
		var rawInput string
		if err := s.db.R.QueryRowContext(ctx, `SELECT input FROM runner_jobs WHERE id = ?`, jobID).Scan(&rawInput); err == nil {
			var aj AgentJob
			if json.Unmarshal([]byte(rawInput), &aj) == nil {
				cli = strings.ToLower(strings.TrimSpace(aj.CLI))
				model = strings.TrimSpace(aj.Model)
				effort = strings.ToLower(strings.TrimSpace(aj.Effort))
			}
		}
	}
	if cli == "" && fallbackLabel != "" {
		lbl := strings.TrimSpace(fallbackLabel)
		if c, m, ok := strings.Cut(lbl, "/"); ok {
			cli = strings.ToLower(strings.TrimSpace(c))
			m = strings.TrimSpace(m)
			model, effort = splitPeriodicLabelEffort(m)
		} else {
			base, eff := splitPeriodicLabelEffort(lbl)
			cli, effort = strings.ToLower(base), eff
		}
	}
	return cli, model, effort
}

func periodicChecksForRun(rec *periodicRunRecord, cfg periodicreview.Config) []periodicreview.CheckConfig {
	if rec != nil && rec.TriggerKind == periodicreview.TriggerIncident {
		return periodicreview.IncidentChecks(cfg)
	}
	return cfg.EnabledChecks(rec.Cadence)
}

func buildPeriodicPrompts(rec *periodicRunRecord, p *Project, cfg periodicreview.Config, snap periodicreview.Snapshot, delta periodicreview.Delta) (runnerPrompt, gatewayPrompt string) {
	if rec != nil && rec.TriggerKind == periodicreview.TriggerIncident {
		return periodicreview.BuildIncidentReviewPrompt(p.Key, p.Name, cfg, snap, delta),
			periodicreview.BuildGatewayIncidentReviewPrompt(p.Key, p.Name, cfg, snap, delta)
	}
	return periodicreview.BuildReviewPrompt(p.Key, p.Name, rec.Cadence, cfg, snap, delta),
		periodicreview.BuildGatewayReviewPrompt(p.Key, p.Name, rec.Cadence, cfg, snap, delta)
}

func (s *Service) tryFallbackPeriodicVerify(
	ctx context.Context,
	rec *periodicRunRecord,
	cfg periodicreview.Config,
	ownerID int64,
	enabledChecks []periodicreview.CheckConfig,
	failedJob *stepJob,
) bool {
	if failedJob == nil {
		return false
	}
	failedCLI, failedModel, failedEffort := s.periodicStepJobCLIModel(ctx, failedJob.ID, "")
	failedLabel := ""
	if failedCLI != "" || failedModel != "" {
		failedLabel = periodicreview.ModelChoice{CLI: failedCLI, Model: failedModel, Effort: failedEffort}.Label()
	}

	tried, attempts := s.periodicRunTriedModels(ctx, periodicReviewVerifySrc, rec.ID)
	if failedLabel != "" {
		tried[failedLabel] = true
	}

	now := s.now()
	chain := s.periodicVerifyChain(ctx, ownerID, rec.ProjectID, cfg, now)

	rep := unmarshalReviewReport(rec.ReportJSON)
	logTail := ""
	if rec.RunnerJobID != nil {
		if pj, err := s.stepJobByID(ctx, *rec.RunnerJobID); err == nil && pj != nil {
			logTail = pj.Tail
		}
	}
	vPrompt := periodicreview.BuildVerifyPrompt(rec.Cadence, enabledChecks, rec.ReportText, rep, logTail)
	repoURL := s.periodicReviewRepoURL(ctx, rec.ProjectID, cfg.Repo)

	if ownerID != 0 && repoURL != "" && attempts < maxPeriodicJobAttempts {
		for _, vm := range chain {
			if tried[vm.Label()] || s.periodicModelQuotaBlocked(ctx, ownerID, rec.ProjectID, vm, now) {
				continue
			}
			verifyInBytes, err := marshalPeriodicAgentJob(vm, vPrompt, repoURL, periodicreview.VerificationSchema, AgentRead, false, rec.ServerWide)
			if err != nil || !s.hasOnlineRunner(ctx, ownerID, JobReview, verifyInBytes) {
				continue
			}
			vJob, err := s.EnqueueRunnerJob(ctx, SystemActor(), RunnerJobInput{
				Kind:      JobReview,
				OwnerID:   ownerID,
				ProjectID: rec.ProjectID,
				Source:    periodicReviewVerifySrc,
				SourceID:  rec.ID,
				Timeout:   periodicReviewVerifyTime,
				Input:     verifyInBytes,
			})
			if err != nil {
				s.log.WarnContext(ctx, "enqueue fallback periodic review verifier job", "run", rec.ID, "model", vm.Label(), "err", err)
				continue
			}
			var updated bool
			if werr := s.write(ctx, SystemActor(), func(t *tx) error {
				res, err := t.ExecContext(ctx, `
					UPDATE periodic_review_runs SET verify_job_id = ?
					WHERE id = ? AND status = ?`,
					vJob.ID, rec.ID, periodicreview.StatusVerifying,
				)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n > 0 {
					updated = true
				}
				return nil
			}); werr != nil {
				s.log.WarnContext(ctx, "update fallback periodic review verify job", "run", rec.ID, "err", werr)
			}
			if !updated {
				s.cancelStepJob(ctx, vJob.ID, "periodic review already finalized or cancelled")
				return true
			}
			s.log.InfoContext(ctx, "retrying failed periodic review verifier with fallback model", "run", rec.ID, "from", failedLabel, "to", vm.Label(), "job", vJob.ID)
			return true
		}
	}

	if s.LLM != nil {
		loadPeriodicReviewSchemas()
		var vRaw json.RawMessage
		_, vErr := s.runPeriodicFallbackAI(ctx, "periodic_verify", []string{"verify_review", "automation"},
			"You are an independent coverage verifier. Return strict JSON matching the requested schema.",
			vPrompt, periodicVerifySchema, &vRaw)
		if vErr == nil {
			s.finishVerification(ctx, rec, ownerID, enabledChecks, string(vRaw), vRaw, nil)
			return true
		}
		if ctx.Err() != nil {
			// Server shutting down: leave status=verifying so the next startup retries cleanly.
			return true
		}
		s.log.WarnContext(ctx, "gateway fallback periodic review verification failed", "run", rec.ID, "err", vErr)
	}
	return false
}
