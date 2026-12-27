package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

const (
	mainRecoveryKeyPrefix   = "ci_main_recovery:"
	mainRecoveryWindow      = 14 * 24 * time.Hour
	mainRecoveryMaxReruns   = 2
	mainRecoverySettle      = faultRerunSettle
	mainRecoveryJobSettle   = 5 * time.Minute
	mainRecoveryExcerptMax  = 3000
	mainRecoveryFlakeWindow = evidenceKeep
)

// mainRecoveryState is the durable recovery bookkeeping for one repo's default
// branch (WP-2954), kept as JSON in server_settings under mainRecoveryKeyPrefix.
// Per-SHA retry counts and settle state reset when the default-branch tip SHA
// advances; IssueKey and NotedSig carry across SHAs so persistent
// failures update one deduplicated #ci-urgent bug task and auto-resolve it once
// a subsequent push goes green.
type mainRecoveryState struct {
	SHA        string         `json:"sha,omitempty"`
	Reruns     map[string]int `json:"reruns,omitempty"`
	LastRerun  int64          `json:"last_rerun,omitempty"`
	Settled    bool           `json:"settled,omitempty"`
	SettledRun int64          `json:"settled_run,omitempty"`
	IssueKey   string         `json:"issue_key,omitempty"`
	NotedSig   string         `json:"noted_sig,omitempty"`
}

func (st mainRecoveryState) clone() mainRecoveryState {
	out := st
	if st.Reruns != nil {
		out.Reruns = maps.Clone(st.Reruns)
	}
	return out
}

func parseMainRecoveryState(v string) mainRecoveryState {
	var st mainRecoveryState
	if v != "" {
		_ = json.Unmarshal([]byte(v), &st)
	}
	return st
}

func encodeMainRecoveryState(st mainRecoveryState) string {
	b, err := json.Marshal(st)
	if err != nil {
		return ""
	}
	return string(b)
}

func mainRecoverySettingKey(forgeID int64, repo, branch string) string {
	return fmt.Sprintf("%s%d|%s|%s", mainRecoveryKeyPrefix, forgeID, strings.ToLower(repo), branch)
}

func mainRecoveryRerunKey(r ActionRun) string {
	if wf := strings.TrimSpace(r.WorkflowID); wf != "" {
		return "wf:" + wf
	}
	return fmt.Sprintf("run:%d", r.ID)
}

func mainRedTaskTitle(repo, branch string) string {
	return kernel.Excerpt("Fix broken "+branch+" CI on "+repo, 200)
}

func isMainRedStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failure", "failed", "error", "timed_out", "cancelled":
		return true
	}
	return false
}

func isMainFailedJob(j ActionJob) bool {
	return actionJobFailed(j) || isMainRedStatus(j.Status)
}

func isDeployOrReleaseJob(name string) bool {
	return hasJobWord(name, "deploy") || hasJobWord(name, "release")
}

func hasJobWord(name, word string) bool {
	low := strings.ToLower(name)
	for _, part := range strings.FieldsFunc(low, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	}) {
		if part == word {
			return true
		}
	}
	return false
}

// containsTestToken reports whether text mentions testName as a standalone
// identifier token (not as a prefix/suffix of a longer identifier).
func containsTestToken(text, testName string) bool {
	if text == "" || testName == "" {
		return false
	}
	isIdent := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
	}
	for start := 0; start < len(text); {
		idx := strings.Index(text[start:], testName)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(testName)
		beforeOK := pos == 0 || !isIdent(text[pos-1])
		afterOK := end == len(text) || !isIdent(text[end])
		if beforeOK && afterOK {
			return true
		}
		start = pos + 1
	}
	return false
}

type mainFailedJob struct {
	RunIndex int64
	RunURL   string
	Workflow string
	JobName  string
	Status   string
	Tests    []string
	Excerpt  string
}

type mainRunVerdict int

const (
	mainVerdictDeterministic mainRunVerdict = iota
	mainVerdictFlaky
	mainVerdictCancelled
	mainVerdictRunnerFault
	mainVerdictAdvisories
)

type mainClassifiedRun struct {
	run     ActionRun
	verdict mainRunVerdict
	reason  string
	jobs    []mainFailedJob
}

// checkMainRecovery inspects the default branch's latest push runs on repo and
// auto-recovers red or cancelled runs (WP-2954):
//   - Purely cancelled runs and runs failing solely on known flaky test(s) get
//     a bounded idempotent rerun (at most mainRecoveryMaxReruns per workflow/run
//     on a commit SHA, persisted before RetryRun is called).
//   - Runs that remain red after bounded reruns or fail deterministically
//     (including deploy/release failures) file or update one deduplicated
//     #ci-urgent bug task in the repo's owning project with failing job excerpts.
//   - Once a subsequent default-branch push (or passing rerun) goes green, any
//     open auto-filed task is automatically resolved with a recovery note.
//
// Runner-fault-only failures stay owned by checkBaseFaults and advisories-only
// failures stay owned by checkBaseAdvisories. Returns true when follow-up work
// remains for a later pass (in-flight rerun, settle wait, or transient error).
func (s *Service) checkMainRecovery(ctx context.Context, f *Forge, repo string, fresh map[int64]ActionRun) (workLeft bool) {
	cl, ok := s.Forges.(ForgeActionLogs)
	if !ok || f.token == "" {
		return false
	}
	states, err := s.mainRecoveryStates(ctx, f.ID, repo)
	if err != nil {
		if kernel.ReadFault(err) {
			s.log.WarnContext(ctx, "main recovery: read stored state", "repo", repo, "err", err)
		}
		return true
	}
	runsByBranch, err := s.mainPushRuns(ctx, f.ID, repo, fresh)
	if err != nil {
		if kernel.ReadFault(err) {
			s.log.WarnContext(ctx, "main recovery: read push runs", "repo", repo, "err", err)
		}
		return true
	}
	if len(runsByBranch) == 0 && len(states) == 0 {
		return false
	}
	branch := s.mainRecoveryDefaultBranch(ctx, f, repo)
	if branch == "" {
		return true
	}
	key := mainRecoverySettingKey(f.ID, repo, branch)
	st, had := states[branch]
	tipSHA, greenRun, red, running := mainTipRuns(runsByBranch[branch])
	if running {
		if had && st.Settled && kernel.SameSHA(st.SHA, tipSHA) {
			st.Settled = false
			if encoded := encodeMainRecoveryState(st); encoded != "" {
				s.putSetting(ctx, key, encoded)
			}
		}
		return true
	}
	if len(red) == 0 {
		if greenRun != nil {
			if !s.resolveMainRedTask(ctx, f, repo, branch, tipSHA, *greenRun, st.IssueKey) {
				return true
			}
			if had {
				s.dropSetting(ctx, key)
			}
		}
		return false
	}
	maxRun := maxRunIndex(red)
	if !kernel.SameSHA(st.SHA, tipSHA) {
		st.SHA = tipSHA
		st.Reruns = nil
		st.LastRerun = 0
		st.Settled = false
		st.SettledRun = 0
	}
	if st.Settled && maxRun <= st.SettledRun {
		return false
	}
	now := s.now()
	if st.LastRerun > 0 && now.Sub(kernel.MillisToTime(st.LastRerun)) < mainRecoverySettle {
		return true
	}

	var deterministicRuns []mainClassifiedRun
	var rerunnableRuns []mainClassifiedRun
	sawRunnerFaultOnly := false
	sawAdvisoriesOnly := false

	for _, r := range red {
		cur, err := cl.ActionRunNumber(ctx, f, repo, r.Index)
		if err != nil {
			return !errors.Is(err, ErrUnsupported)
		}
		if ciPending(cur.Status) || !kernel.SameSHA(cur.CommitSHA, tipSHA) {
			return true
		}
		if !isMainRedStatus(cur.Status) {
			continue
		}
		cr, ready := s.classifyMainRedRun(ctx, cl, f, repo, *cur, r.Created)
		if !ready {
			return true
		}
		switch cr.verdict {
		case mainVerdictDeterministic:
			deterministicRuns = append(deterministicRuns, cr)
		case mainVerdictFlaky, mainVerdictCancelled:
			rerunnableRuns = append(rerunnableRuns, cr)
		case mainVerdictRunnerFault:
			sawRunnerFaultOnly = true
		case mainVerdictAdvisories:
			sawAdvisoriesOnly = true
		}
	}

	var toRerun []mainClassifiedRun
	var exhausted []mainClassifiedRun
	for _, cr := range rerunnableRuns {
		rk := mainRecoveryRerunKey(cr.run)
		if st.Reruns[rk] < mainRecoveryMaxReruns {
			toRerun = append(toRerun, cr)
		} else {
			exhausted = append(exhausted, cr)
		}
	}

	rc, _ := s.Forges.(ForgeRunRetry)
	rerunErrWhy := ""
	if len(toRerun) > 0 {
		rerunErrWhy = s.rerunRefused(ctx, f, rc)
		if rerunErrWhy != "" {
			exhausted = append(exhausted, toRerun...)
			toRerun = nil
		}
	}

	reranAny := false
	if len(toRerun) > 0 {
		s.keepFailedEvidence(ctx, f, repo, tipSHA)
		prev := st.clone()
		if st.Reruns == nil {
			st.Reruns = map[string]int{}
		}
		for _, cr := range toRerun {
			st.Reruns[mainRecoveryRerunKey(cr.run)]++
		}
		st.LastRerun = now.UnixMilli()
		if err := s.keepSetting(ctx, key, encodeMainRecoveryState(st)); err != nil {
			st = prev
			return true
		}
		s.noteCIActive(f.ID, repo)
		for _, cr := range toRerun {
			rk := mainRecoveryRerunKey(cr.run)
			n, rerr := rc.RetryRun(ctx, f, repo, cr.run.ID)
			if rerr != nil {
				s.log.WarnContext(ctx, "main recovery: re-run default-branch push run", "repo", repo, "branch", branch, "run", cr.run.Index, "sha", kernel.ShortSHA(tipSHA), "reason", cr.reason, "attempt", st.Reruns[rk], "err", rerr)
				continue
			}
			reranAny = true
			s.log.InfoContext(ctx, "main recovery: re-ran default-branch push run", "repo", repo, "branch", branch, "run", cr.run.Index, "sha", kernel.ShortSHA(tipSHA), "reason", cr.reason, "jobs", n, "attempt", st.Reruns[rk])
		}
	}

	reportRuns := append(deterministicRuns, exhausted...)
	if len(reportRuns) > 0 {
		if !s.fileOrUpdateMainRedTask(ctx, f, repo, branch, tipSHA, reportRuns, rerunErrWhy, &st) {
			return true
		}
		if len(toRerun) == 0 {
			st.Settled = true
			st.SettledRun = maxRun
		}
		if err := s.keepSetting(ctx, key, encodeMainRecoveryState(st)); err != nil {
			return true
		}
		return len(toRerun) > 0 || reranAny
	}

	if len(toRerun) > 0 {
		return true
	}
	if sawAdvisoriesOnly && !sawRunnerFaultOnly {
		st.Settled = true
		st.SettledRun = maxRun
		if err := s.keepSetting(ctx, key, encodeMainRecoveryState(st)); err != nil {
			return true
		}
		return false
	}
	return false
}

func (s *Service) mainRecoveryDefaultBranch(ctx context.Context, f *Forge, repo string) string {
	key := ciDefaultBranchKey + kernel.Itoa64(f.ID) + "|" + strings.ToLower(repo)
	if v, err := s.serverSetting(ctx, s.db.R, key); err == nil && strings.TrimSpace(v) != "" {
		return strings.TrimPrefix(strings.TrimSpace(v), "refs/heads/")
	}
	if d := strings.TrimPrefix(s.baseDefaultBranch(ctx, f, repo), "refs/heads/"); d != "" {
		return d
	}
	return ""
}

func (s *Service) mainRecoveryStates(ctx context.Context, forgeID int64, repo string) (map[string]mainRecoveryState, error) {
	prefix := mainRecoverySettingKey(forgeID, repo, "")
	rows, err := s.db.R.QueryContext(ctx, `SELECT key, value FROM server_settings WHERE key >= ? AND key < ?`, prefix, prefix+"\xff")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]mainRecoveryState{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[strings.TrimPrefix(k, prefix)] = parseMainRecoveryState(v)
	}
	return out, rows.Err()
}

func (s *Service) mainPushRuns(ctx context.Context, forgeID int64, repo string, fresh map[int64]ActionRun) (map[string][]ActionRun, error) {
	since := s.now().Add(-mainRecoveryWindow)
	byNum := map[int64]ActionRun{}
	rows, err := s.db.R.QueryContext(ctx, `SELECT number, workflow, ref, sha, status, created_at, event FROM ci_runs
		WHERE forge_id = ? AND repo = ? AND event = 'push' AND created_at >= ?`, forgeID, repo, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r ActionRun
		var created int64
		if err := rows.Scan(&r.Index, &r.WorkflowID, &r.PrettyRef, &r.CommitSHA, &r.Status, &created, &r.Event); err != nil {
			rows.Close()
			return nil, err
		}
		r.Created = kernel.MillisToTime(created)
		byNum[r.Index] = r
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, r := range fresh {
		if r.Event == "push" && validTime(r.Created) && r.Created.After(since) {
			byNum[r.Index] = r
		}
	}
	out := map[string][]ActionRun{}
	for _, r := range byNum {
		r.PrettyRef = strings.TrimPrefix(r.PrettyRef, "refs/heads/")
		if r.PrettyRef != "" && r.CommitSHA != "" {
			out[r.PrettyRef] = append(out[r.PrettyRef], r)
		}
	}
	return out, nil
}

// mainTipRuns inspects the newest pushed commit on a branch (by run index) and
// returns its tip SHA, newest passing run (if any), red runs (newest non-skipped
// per workflow), and whether any workflow on the tip is still pending.
func mainTipRuns(runs []ActionRun) (tipSHA string, greenRun *ActionRun, red []ActionRun, running bool) {
	if len(runs) == 0 {
		return "", nil, nil, false
	}
	sorted := slices.Clone(runs)
	slices.SortFunc(sorted, func(a, b ActionRun) int { return int(b.Index - a.Index) })
	tipSHA = sorted[0].CommitSHA
	seen := map[string]bool{}
	for _, r := range sorted {
		if r.CommitSHA != tipSHA || strings.EqualFold(r.Status, "skipped") || seen[r.WorkflowID] {
			continue
		}
		seen[r.WorkflowID] = true
		switch {
		case ciPending(r.Status):
			return tipSHA, nil, nil, true
		case isMainRedStatus(r.Status):
			red = append(red, r)
		case strings.EqualFold(strings.TrimSpace(r.Status), "success"):
			if greenRun == nil || r.Index > greenRun.Index {
				cp := r
				greenRun = &cp
			}
		}
	}
	return tipSHA, greenRun, red, false
}

func maxRunIndex(runs []ActionRun) int64 {
	var mx int64
	for _, r := range runs {
		if r.Index > mx {
			mx = r.Index
		}
	}
	return mx
}

func buildMainFailedJob(run ActionRun, j ActionJob, tests []string, log string) mainFailedJob {
	fj := mainFailedJob{
		RunIndex: run.Index,
		RunURL:   run.HTMLURL,
		Workflow: run.WorkflowID,
		JobName:  j.Name,
		Status:   j.Status,
		Tests:    tests,
	}
	if strings.TrimSpace(log) != "" {
		fj.Excerpt = strings.ToValidUTF8(excerptKeepLines(failingExcerpt(log, 60).Text, mainRecoveryExcerptMax), "")
	}
	return fj
}

// classifyMainRedRun reads a red default-branch push run's jobs and logs and
// classifies why it failed. ready is false when a transient read error occurred
// or the forge has not yet finished populating jobs/logs.
func (s *Service) classifyMainRedRun(ctx context.Context, cl ForgeActionLogs, f *Forge, repo string, cur ActionRun, createdFallback time.Time) (cr mainClassifiedRun, ready bool) {
	cr.run = cur
	jobs, err := cl.ActionJobs(ctx, f, repo, cur.ID)
	if err != nil {
		return mainClassifiedRun{}, false
	}
	stopped := cur.Stopped
	if !validTime(stopped) {
		stopped = createdFallback
	}
	if len(jobs) == 0 && validTime(stopped) && s.now().Sub(stopped) < mainRecoveryJobSettle {
		return mainClassifiedRun{}, false
	}

	var deterministicJobs []mainFailedJob
	var flakyJobs []mainFailedJob
	var cancelledJobs []mainFailedJob
	sawRunnerFault := false
	sawAdvisories := false

	for _, j := range jobs {
		if !isMainFailedJob(j) {
			continue
		}
		if j.Name == advisoriesJob {
			sawAdvisories = true
			continue
		}
		log, err := cl.ActionJobLog(ctx, f, repo, j.ID)
		if err != nil {
			if errors.Is(err, ErrNotFound) && strings.EqualFold(j.Status, "cancelled") {
				cancelledJobs = append(cancelledJobs, buildMainFailedJob(cur, j, nil, ""))
				continue
			}
			return mainClassifiedRun{}, false
		}
		if strings.TrimSpace(log) == "" && !strings.EqualFold(j.Status, "cancelled") && validTime(stopped) && s.now().Sub(stopped) < mainRecoveryJobSettle {
			return mainClassifiedRun{}, false
		}
		if logRunnerFault(log) != nil {
			sawRunnerFault = true
			continue
		}
		if derivedFailure(log) {
			continue
		}
		if strings.EqualFold(j.Status, "cancelled") && !stepFailedLog(log) {
			cancelledJobs = append(cancelledJobs, buildMainFailedJob(cur, j, nil, log))
			continue
		}
		tests := failingTests(cleanLog(log))
		fj := buildMainFailedJob(cur, j, tests, log)
		if !isDeployOrReleaseJob(j.Name) && len(tests) > 0 {
			allKnown := true
			for _, tn := range tests {
				known, kerr := s.isKnownFlakyTest(ctx, f.ID, repo, tn)
				if kerr != nil {
					if kernel.ReadFault(kerr) {
						s.log.WarnContext(ctx, "main recovery: check flaky test history", "repo", repo, "test", tn, "err", kerr)
					}
					return mainClassifiedRun{}, false
				}
				if !known {
					allKnown = false
					break
				}
			}
			if allKnown {
				flakyJobs = append(flakyJobs, fj)
				continue
			}
		}
		deterministicJobs = append(deterministicJobs, fj)
	}

	switch {
	case len(deterministicJobs) > 0:
		cr.verdict = mainVerdictDeterministic
		cr.reason = "deterministic failure"
		cr.jobs = append(deterministicJobs, flakyJobs...)
	case len(flakyJobs) > 0:
		cr.verdict = mainVerdictFlaky
		var names []string
		for _, fj := range flakyJobs {
			for _, tn := range fj.Tests {
				if !slices.Contains(names, tn) {
					names = append(names, tn)
				}
			}
		}
		cr.reason = "known flaky test(s): " + joinAnd(names)
		cr.jobs = flakyJobs
	case sawRunnerFault:
		cr.verdict = mainVerdictRunnerFault
		cr.reason = "runner fault"
	case strings.EqualFold(strings.TrimSpace(cur.Status), "cancelled"):
		cr.verdict = mainVerdictCancelled
		cr.reason = "cancelled"
		if len(cancelledJobs) > 0 {
			cr.jobs = cancelledJobs
		} else {
			cr.jobs = []mainFailedJob{{RunIndex: cur.Index, RunURL: cur.HTMLURL, Workflow: cur.WorkflowID, JobName: cur.WorkflowID, Status: cur.Status}}
		}
	case sawAdvisories:
		cr.verdict = mainVerdictAdvisories
		cr.reason = "advisories only"
	default:
		cr.verdict = mainVerdictDeterministic
		cr.reason = "failed"
		cr.jobs = []mainFailedJob{{RunIndex: cur.Index, RunURL: cur.HTMLURL, Workflow: cur.WorkflowID, JobName: cur.WorkflowID, Status: cur.Status}}
	}
	return cr, true
}

// isKnownFlakyTest reports whether testName is a known flaky test for (forgeID,
// repo), either from stored ci_test_runs evidence (passed and failed on the
// same commit and tier within mainRecoveryFlakeWindow) or from an open #flaky /
// "Flaky in CI:" issue in the repo's attached project.
func (s *Service) isKnownFlakyTest(ctx context.Context, forgeID int64, repo, testName string) (bool, error) {
	testName = strings.TrimSpace(testName)
	if testName == "" {
		return false, nil
	}
	top, _, _ := strings.Cut(testName, "/")
	candidates := []string{testName}
	if top != "" && top != testName {
		candidates = append(candidates, top)
	}

	since := s.now().Add(-mainRecoveryFlakeWindow).UnixMilli()
	var one int
	var err error
	if len(candidates) == 1 {
		err = s.db.R.QueryRowContext(ctx, `SELECT 1
			FROM ci_tests t
			JOIN ci_test_runs r ON r.test_id = t.id
			WHERE t.forge_id = ? AND t.repo = ? AND t.name = ? AND r.at >= ?
			GROUP BY r.test_id, r.sha, r.tier
			HAVING sum(r.outcome = 'pass') > 0 AND sum(r.outcome = 'fail') > 0
			LIMIT 1`, forgeID, repo, candidates[0], since).Scan(&one)
	} else {
		err = s.db.R.QueryRowContext(ctx, `SELECT 1
			FROM ci_tests t
			JOIN ci_test_runs r ON r.test_id = t.id
			WHERE t.forge_id = ? AND t.repo = ? AND t.name IN (?, ?) AND r.at >= ?
			GROUP BY r.test_id, r.sha, r.tier
			HAVING sum(r.outcome = 'pass') > 0 AND sum(r.outcome = 'fail') > 0
			LIMIT 1`, forgeID, repo, candidates[0], candidates[1], since).Scan(&one)
	}
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}

	projectID, err := s.attachedProject(ctx, s.db.R, forgeID, repo)
	if err != nil {
		return false, err
	}
	if projectID == 0 {
		return false, nil
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT i.title, i.description
		FROM issues i
		JOIN statuses st ON st.id = i.status_id
		WHERE i.project_id = ? AND st.category NOT IN ('done', 'canceled')
		  AND (i.title LIKE 'Flaky in CI:%' OR EXISTS (
			SELECT 1 FROM issue_labels il JOIN labels l ON l.id = il.label_id
			WHERE il.issue_id = i.id AND l.name = 'flaky' COLLATE NOCASE))
		ORDER BY i.id DESC LIMIT 200`, projectID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var title, desc string
		if err := rows.Scan(&title, &desc); err != nil {
			return false, err
		}
		for _, cand := range candidates {
			if containsTestToken(title, cand) || (len(cand) >= 4 && containsTestToken(desc, cand)) {
				return true, nil
			}
		}
	}
	return false, rows.Err()
}

func (s *Service) mainRecoveryWriter(ctx context.Context, forgeID int64, repo, branch, sha string) (writer *Actor, projectID int64, retry bool) {
	pid, err := s.attachedProject(ctx, s.db.R, forgeID, repo)
	if err != nil {
		if kernel.ReadFault(err) {
			s.log.WarnContext(ctx, "main recovery: read attached project", "repo", repo, "err", err)
			return nil, 0, true
		}
		return nil, 0, false
	}
	if pid == 0 {
		return nil, 0, false
	}
	ownerID := s.baseFaultOwner(ctx, forgeID, repo, branch, sha)
	if ownerID == 0 {
		if _, rerr := s.repoProjectOwnerRead(ctx, forgeID, repo); kernel.ReadFault(rerr) {
			return nil, 0, true
		}
		s.log.WarnContext(ctx, "main recovery: no enabled project owner to file or update task", "repo", repo, "branch", branch)
		return nil, 0, false
	}
	owner, err := s.userByID(ctx, s.db.R, ownerID)
	if err != nil {
		s.log.WarnContext(ctx, "main recovery: read owner", "repo", repo, "branch", branch, "err", err)
		return nil, 0, true
	}
	if owner.Disabled {
		s.log.WarnContext(ctx, "main recovery: project owner is disabled", "repo", repo, "branch", branch)
		return nil, 0, false
	}
	a := &Actor{User: owner}
	a.TextAgent = "waypoint"
	return a, pid, false
}

func (s *Service) openMainRedTask(ctx context.Context, projectID int64, preferredKey, title string) (string, error) {
	if preferredKey != "" {
		var key string
		err := s.db.R.QueryRowContext(ctx, `SELECT p.key || '-' || i.number
			FROM issues i JOIN projects p ON p.id = i.project_id JOIN statuses st ON st.id = i.status_id
			WHERE i.project_id = ? AND p.key || '-' || i.number = ? AND st.category NOT IN ('done','canceled')
			LIMIT 1`, projectID, preferredKey).Scan(&key)
		if err == nil {
			return key, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	var key string
	err := s.db.R.QueryRowContext(ctx, `SELECT p.key || '-' || i.number
		FROM issues i JOIN projects p ON p.id = i.project_id JOIN statuses st ON st.id = i.status_id
		WHERE i.project_id = ? AND i.title = ? AND st.category NOT IN ('done','canceled')
		ORDER BY i.id DESC LIMIT 1`, projectID, title).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return key, err
}

func mainRedReportSig(sha string, runs []mainClassifiedRun) string {
	nums := make([]int64, 0, len(runs))
	for _, cr := range runs {
		nums = append(nums, cr.run.Index)
	}
	slices.Sort(nums)
	nums = slices.Compact(nums)
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = kernel.Itoa64(n)
	}
	return sha + ":" + strings.Join(parts, ",")
}

// fileOrUpdateMainRedTask files a new deduplicated #ci-urgent bug task (or
// comments on the existing open one) when a default-branch push run fails
// deterministically or stays red after bounded reruns. Returns settled=false on
// transient DB errors so the next pass retries.
func (s *Service) fileOrUpdateMainRedTask(ctx context.Context, f *Forge, repo, branch, sha string, runs []mainClassifiedRun, rerunErrWhy string, st *mainRecoveryState) (settled bool) {
	writer, projectID, retry := s.mainRecoveryWriter(ctx, f.ID, repo, branch, sha)
	if retry {
		return false
	}
	if writer == nil || projectID == 0 {
		return true
	}
	title := mainRedTaskTitle(repo, branch)
	openKey, err := s.openMainRedTask(ctx, projectID, st.IssueKey, title)
	if err != nil {
		s.log.WarnContext(ctx, "main recovery: look up open main-red task", "repo", repo, "branch", branch, "err", err)
		return false
	}
	sig := mainRedReportSig(sha, runs)
	details := formatMainRedDetails(repo, branch, sha, runs, st.Reruns, rerunErrWhy, s.now())
	if openKey != "" {
		st.IssueKey = openKey
		if st.NotedSig == sig {
			return true
		}
		if !s.taskUrgent(ctx, SystemActor(), openKey) {
			if _, err := s.UpdateIssue(ctx, writer, openKey, IssuePatch{AddLabels: []string{CIUrgentLabel}}); err != nil {
				s.log.WarnContext(ctx, "main recovery: add ci-urgent label to open task", "task", openKey, "err", err)
			}
		}
		if _, err := s.AddComment(ctx, writer, openKey, "Default-branch CI failure update.\n\n"+details); err != nil {
			s.log.WarnContext(ctx, "main recovery: comment on open main-red task", "task", openKey, "err", err)
			return false
		}
		st.NotedSig = sig
		s.log.InfoContext(ctx, "main recovery: updated open main-red task", "repo", repo, "branch", branch, "sha", kernel.ShortSHA(sha), "task", openKey)
		return true
	}

	desc := fmt.Sprintf("Default-branch push CI is red on %s (%s) and requires a fix so releases/deploys and the merge queue are not blocked.\n\n%s\n"+
		"While this task is open, Waypoint updates it with newer red pushes on %s and resolves it automatically once a later %s push succeeds.\n",
		faultCode(repo), faultCode(branch), details, faultCode(branch), faultCode(branch))
	made, err := s.CreateIssue(ctx, writer, IssueInput{
		Project:     kernel.Itoa64(projectID),
		Type:        "bug",
		Agent:       "claude",
		Priority:    "urgent",
		Labels:      []string{"ci", CIUrgentLabel},
		Title:       title,
		Description: desc,
	})
	if err != nil {
		s.log.WarnContext(ctx, "main recovery: file main-red task", "repo", repo, "branch", branch, "err", err)
		return false
	}
	st.IssueKey = made.Key
	st.NotedSig = sig
	s.log.InfoContext(ctx, "main recovery: filed #ci-urgent main-red task", "repo", repo, "branch", branch, "sha", kernel.ShortSHA(sha), "task", made.Key)
	return true
}

func formatMainRedDetails(repo, branch, sha string, runs []mainClassifiedRun, reruns map[string]int, rerunErrWhy string, now time.Time) string {
	var b strings.Builder
	var runRefs []string
	firstRun := int64(0)
	for _, cr := range runs {
		if firstRun == 0 {
			firstRun = cr.run.Index
		}
		ref := fmt.Sprintf("#%d", cr.run.Index)
		if cr.run.WorkflowID != "" {
			ref += " (" + faultCode(cr.run.WorkflowID) + ")"
		}
		if cr.run.HTMLURL != "" {
			ref += " " + faultCode(cr.run.HTMLURL)
		}
		runRefs = append(runRefs, ref)
	}
	fmt.Fprintf(&b, "Observed on %s %s at %s (%s) in run %s.\n",
		faultCode(repo), faultCode(branch), faultCode(kernel.ShortSHA(sha)), now.UTC().Format("2006-01-02 15:04 UTC"), strings.Join(runRefs, ", "))

	var rerunNotes []string
	for _, cr := range runs {
		if n := reruns[mainRecoveryRerunKey(cr.run)]; n > 0 {
			rerunNotes = append(rerunNotes, fmt.Sprintf("run #%d (%s) remained red after %d bounded automatic rerun%s", cr.run.Index, cr.reason, n, kernel.PluralS(n)))
		} else if cr.verdict == mainVerdictFlaky || cr.verdict == mainVerdictCancelled {
			if rerunErrWhy != "" {
				rerunNotes = append(rerunNotes, fmt.Sprintf("run #%d (%s) could not be rerun automatically (%s)", cr.run.Index, cr.reason, rerunErrWhy))
			}
		}
	}
	if len(rerunNotes) > 0 {
		fmt.Fprintf(&b, "\nAutomatic recovery: %s.\n", strings.Join(rerunNotes, "; "))
	}

	for _, cr := range runs {
		for _, j := range cr.jobs {
			fmt.Fprintf(&b, "\n**%s** (run #%d, status %s)", faultCode(j.JobName), j.RunIndex, faultCode(j.Status))
			if len(j.Tests) > 0 {
				var safeTests []string
				for _, t := range j.Tests {
					safeTests = append(safeTests, faultCode(t))
				}
				fmt.Fprintf(&b, ": %s", joinAnd(safeTests))
			}
			b.WriteString("\n")
			if j.Excerpt != "" {
				fmt.Fprintf(&b, "\n````text\n%s\n````\n", strings.ReplaceAll(j.Excerpt, "````", "'''"))
			}
		}
	}
	if firstRun > 0 {
		fmt.Fprintf(&b, "\nInspect full logs with `wp ci log --repo %s --run %d`.\n", ShellWord(repo), firstRun)
	}
	return b.String()
}

// resolveMainRedTask auto-resolves an open auto-filed main-red task once a
// subsequent push (or passing rerun) on the default branch succeeds. Returns
// settled=false on transient read/write errors so the next pass retries.
func (s *Service) resolveMainRedTask(ctx context.Context, f *Forge, repo, branch, sha string, greenRun ActionRun, preferredKey string) (settled bool) {
	projectID, err := s.attachedProject(ctx, s.db.R, f.ID, repo)
	if err != nil {
		if kernel.ReadFault(err) {
			s.log.WarnContext(ctx, "main recovery: read attached project for resolve", "repo", repo, "err", err)
			return false
		}
		return true
	}
	if projectID == 0 {
		return true
	}
	openKey, err := s.openMainRedTask(ctx, projectID, preferredKey, mainRedTaskTitle(repo, branch))
	if err != nil {
		s.log.WarnContext(ctx, "main recovery: look up open task to resolve", "repo", repo, "branch", branch, "err", err)
		return false
	}
	if openKey == "" {
		return true
	}
	writer, _, retry := s.mainRecoveryWriter(ctx, f.ID, repo, branch, sha)
	if retry {
		return false
	}
	if writer == nil {
		return true
	}
	note := fmt.Sprintf("Resolved automatically: %s %s push run #%d at %s succeeded", faultCode(repo), faultCode(branch), greenRun.Index, faultCode(kernel.ShortSHA(sha)))
	if greenRun.HTMLURL != "" {
		note += " (" + faultCode(greenRun.HTMLURL) + ")"
	}
	note += "."
	done := "done"
	if _, err := s.UpdateIssue(ctx, writer, openKey, IssuePatch{Status: &done, RemLabels: []string{CIUrgentLabel}, Comment: note}); err != nil {
		if kernel.ReadFault(err) {
			s.log.WarnContext(ctx, "main recovery: resolve open main-red task", "task", openKey, "err", err)
			return false
		}
		// Non-transient status transition refusal: untag ci-urgent and note recovery.
		if _, uerr := s.UpdateIssue(ctx, writer, openKey, IssuePatch{RemLabels: []string{CIUrgentLabel}, Comment: note}); uerr != nil {
			s.log.WarnContext(ctx, "main recovery: note recovery on main-red task", "task", openKey, "err", uerr)
			if kernel.ReadFault(uerr) {
				return false
			}
		}
	}
	s.log.InfoContext(ctx, "main recovery: auto-resolved main-red task", "repo", repo, "branch", branch, "sha", kernel.ShortSHA(sha), "run", greenRun.Index, "task", openKey)
	return true
}
