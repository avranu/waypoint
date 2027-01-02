package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"git.jmann.me/claude/waypoint/internal/core/proverlap"
)

// CIUrgentLabel is the pull request label that sends its CI to the urgent
// lane.
const CIUrgentLabel = "ci-urgent"

const (
	ciUrgentRunnerLabel   = "forgejo-ci-urgent"
	ciPriorityRunnerLabel = "forgejo-ci-priority"
)

var (
	ciUrgentCandidatesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "waypoint_ci_urgent_candidates_total",
		Help: "Merge-line candidates started by lane (urgent or normal).",
	}, []string{"lane"})
	ciUrgentLaneRuns = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "waypoint_ci_urgent_lane_runs",
		Help: "Active urgent CI runs by routing status (routed or missed).",
	}, []string{"status"})
)

// ciRefWantsUrgent reports whether r should be routed to forgejo-ci-urgent,
// matching .forgejo/workflows/ci.yml: push runs on wp-queue/...-urgent branches
// and pull_request runs whose event payload (when known) or linked PR carries
// ci-urgent (WP-2851). Using the run's event_payload prevents false positives
// on PR runs that started before ci-urgent was added.
func ciRefWantsUrgent(r CIRef) bool {
	switch r.Event {
	case "push", "":
		return isUrgentStackBranch(r.Ref)
	case "pull_request", "pull_request_target":
		if r.eventPRKnown {
			return r.eventPRUrgent
		}
		return r.PR != nil && r.PR.Urgent
	default:
		return false
	}
}

type urgentLaneCounts struct {
	routed int
	missed int
}

type forgeUrgentState uint8

const (
	forgeUrgentNo forgeUrgentState = iota
	forgeUrgentYes
	forgeUrgentUnknown
)

// forgeUrgentCapability reports whether a forge's runner pool advertises
// forgejo-ci-urgent, or forgeUrgentUnknown when no configured/reported pool
// exists and live runner discovery failed transiently.
func forgeUrgentCapability(hosts []CIHost, configured []CIPoolRunner, rr ciRunners) forgeUrgentState {
	var forgeRunners []ActionRunner
	if rr.err == nil {
		forgeRunners = rr.list
	}
	_, runners := ciPoolModel(configured, forgeRunners, 1)
	if rp := reportedPool(hosts, configured, 1); rp != nil {
		runners = rp
	} else if len(configured) == 0 && rr.err != nil {
		if errors.Is(rr.err, errRunnersHidden) || noActions(rr.err) {
			return forgeUrgentNo
		}
		return forgeUrgentUnknown
	}
	for _, rn := range runners {
		if len(rn.Labels) > 0 && hasLabel(rn.Labels, ciUrgentRunnerLabel) {
			return forgeUrgentYes
		}
	}
	return forgeUrgentNo
}

// urgentLaneRepoCounts computes active routed/missed urgent runs for one repo
// on an urgent-lane forge. ok is false when this repo's snapshot data is
// incomplete (ActionRuns failed, ActionJobs failed for an urgent run, or PR
// labels were unread for a PR run without event_payload), signaling the caller
// to retain this repo's last complete reading rather than clobbering it or
// freezing unrelated repos.
func urgentLaneRepoCounts(d *ciRepoData, snap *ciSnapshot) (urgentLaneCounts, bool) {
	if d.err != nil && d.jobs == nil {
		return urgentLaneCounts{}, false
	}
	fid := d.ref.forge.ID
	var out urgentLaneCounts
	for _, run := range d.active {
		ref := CIRef{ForgeID: fid, Repo: d.ref.repo, Ref: run.PrettyRef, Event: run.Event, SHA: run.CommitSHA,
			eventPRKnown: run.EventHasPR, eventPRUrgent: run.EventUrgent}
		if pr, found := snap.prs[ciPRKey(fid, d.ref.repo, ref.SHA)]; found {
			ref.PR = &pr
		}
		if snap.prsUnread && !run.EventHasPR && (run.Event == "pull_request" || run.Event == "pull_request_target") {
			return urgentLaneCounts{}, false
		}
		if !ciRefWantsUrgent(ref) {
			continue
		}
		jobs, ok := d.jobs[run.ID]
		if !ok {
			return urgentLaneCounts{}, false
		}
		if runTerminalFailed(jobs) {
			continue
		}
		var active, urgent bool
		for _, j := range jobs {
			if (j.Status != "running" && j.Status != "waiting") || len(j.RunsOn) == 0 {
				continue
			}
			active = true
			if hasLabel(j.RunsOn, ciUrgentRunnerLabel) {
				urgent = true
			}
		}
		if !active {
			continue
		}
		if urgent {
			out.routed++
		} else {
			out.missed++
		}
	}
	return out, true
}

// noteUrgentLaneMetrics updates waypoint_ci_urgent_lane_runs from the full,
// unfiltered fleet snapshot, caching the last complete (routed, missed) counts
// per repo in ciBoardCache so a partial read failure on one repo or forge
// preserves that repo's last reading without clobbering it to 0 or freezing
// unrelated healthy repos (WP-2851).
func (s *Service) noteUrgentLaneMetrics(ctx context.Context, snap *ciSnapshot) {
	if snap == nil {
		return
	}
	hosts, err := s.ciHosts(ctx)
	if err != nil {
		s.log.WarnContext(ctx, "read CI hosts for urgent-lane metrics", "err", err)
		return
	}
	forgeState := map[int64]forgeUrgentState{}
	for _, d := range snap.repos {
		if d == nil || d.ref.forge == nil {
			continue
		}
		fid := d.ref.forge.ID
		if _, seen := forgeState[fid]; seen {
			continue
		}
		forgeState[fid] = forgeUrgentCapability(hosts[fid], snap.pools[fid], snap.runners[fid])
	}
	activeKeys := make(map[string]bool, len(snap.repos))
	updates := make(map[string]urgentLaneCounts, len(snap.repos))
	failed := 0
	for _, d := range snap.repos {
		if d == nil || d.ref.forge == nil {
			continue
		}
		fid := d.ref.forge.ID
		k := ciRepoKey(fid, d.ref.repo)
		activeKeys[k] = true
		switch forgeState[fid] {
		case forgeUrgentUnknown:
			delete(updates, k)
			failed++
		case forgeUrgentNo:
			updates[k] = urgentLaneCounts{}
		case forgeUrgentYes:
			if cnt, ok := urgentLaneRepoCounts(d, snap); ok {
				updates[k] = cnt
			} else {
				delete(updates, k)
				failed++
			}
		}
	}
	c := &s.ciBoard
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.urgentLane == nil {
		c.urgentLane = map[string]urgentLaneCounts{}
	}
	for k, cnt := range updates {
		c.urgentLane[k] = cnt
	}
	pruned := false
	for k := range c.urgentLane {
		if !activeKeys[k] {
			delete(c.urgentLane, k)
			pruned = true
		}
	}
	if len(updates) == 0 && failed > 0 && !pruned {
		return
	}
	var routed, missed int
	for _, cnt := range c.urgentLane {
		routed += cnt.routed
		missed += cnt.missed
	}
	ciUrgentLaneRuns.WithLabelValues("routed").Set(float64(routed))
	ciUrgentLaneRuns.WithLabelValues("missed").Set(float64(missed))
}

// ciUrgentLaneAudit checks active non-hidden urgent runs on forges whose pool
// advertises forgejo-ci-urgent, returning those whose active jobs did not ask
// for forgejo-ci-urgent and the count of urgent runs routed onto it.
func ciUrgentLaneAudit(b *CIBoard) (missed []CIRun, routed int) {
	urgentForge := map[int64]bool{}
	for _, pool := range b.Pools {
		for _, rn := range pool.Runners {
			if len(rn.Labels) > 0 && hasLabel(rn.Labels, ciUrgentRunnerLabel) {
				urgentForge[pool.ForgeID] = true
				break
			}
		}
	}
	if len(urgentForge) == 0 {
		return nil, 0
	}
	type runKey struct {
		forge int64
		repo  string
		id    int64
	}
	type laneCheck struct {
		active, urgent bool
	}
	lanes := map[runKey]*laneCheck{}
	record := func(j CIJob) {
		if j.Hidden || (j.Status != "running" && j.Status != "waiting") || len(j.RunsOn) == 0 {
			return
		}
		k := runKey{j.ForgeID, strings.ToLower(j.Repo), j.RunID}
		lc := lanes[k]
		if lc == nil {
			lc = &laneCheck{}
			lanes[k] = lc
		}
		lc.active = true
		if hasLabel(j.RunsOn, ciUrgentRunnerLabel) {
			lc.urgent = true
		}
	}
	for _, j := range b.Running {
		record(j)
	}
	for _, j := range b.Queued {
		record(j)
	}
	for _, r := range b.Runs {
		if r.Hidden || !urgentForge[r.ForgeID] || !ciRefWantsUrgent(r.CIRef) {
			continue
		}
		lc := lanes[runKey{r.ForgeID, strings.ToLower(r.Repo), r.RunID}]
		if lc == nil || !lc.active {
			continue
		}
		if lc.urgent {
			routed++
		} else {
			missed = append(missed, r)
		}
	}
	return missed, routed
}

func hasLabel(labels []string, name string) bool {
	return slices.ContainsFunc(labels, func(l string) bool { return strings.EqualFold(l, name) })
}

// urgent: its CI runs on the urgent lane.
func (pr *PullRequest) urgent() bool { return hasLabel(pr.Labels, CIUrgentLabel) }

// taskUrgent is true when the task, as actor may see it, is tagged
// ci-urgent. No task, or one that can't be read, isn't.
func (s *Service) taskUrgent(ctx context.Context, actor *Actor, ref string) bool {
	if strings.TrimSpace(ref) == "" {
		return false
	}
	i, _, err := s.getIssueFor(ctx, s.db.R, actor, ref, RoleViewer, false)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(i.Labels, func(l Label) bool { return strings.EqualFold(l.Name, CIUrgentLabel) })
}

// taggedUrgentNotice tells whoever opened pull request n why it is urgent
// when they didn't ask, and how to undo that.
func taggedUrgentNotice(task string, n int) string {
	return fmt.Sprintf("%s is tagged %s, so this pull request is too: it delays other CI runs to cut the line. If that isn't wanted, run `wp pr urgent %d --off`.", task, CIUrgentLabel, n)
}

// urgentFromLink labels a pull request opened on the forge, whose own text
// (branch, title, closing verb) just linked it to a task tagged ci-urgent
// (WP-697). wp ship's pull requests open with the label; one from outside
// stays where it is, so naming a tagged task doesn't jump the line.
func (s *Service) urgentFromLink(ctx context.Context, e *Event) {
	l := hint[*pullRef](e)
	if !s.taskUrgent(ctx, SystemActor(), e.IssueKey) {
		return
	}
	pr, err := s.prByNumber(ctx, s.db.R, l.forgeID, l.repo, l.number)
	if err != nil {
		s.log.WarnContext(ctx, "read a pull request linked to an urgent task", "repo", l.repo, "number", l.number, "err", err)
		return
	}
	if pr == nil || pr.Outside || pr.urgent() || (pr.State != "open" && pr.State != "draft") {
		return
	}
	if err := s.labelPRUrgent(ctx, SystemActor(), pr, true); err != nil {
		s.log.WarnContext(ctx, "label a pull request linked to an urgent task", "pr", pr.ID, "task", e.IssueKey, "err", err)
	}
}

func urgentPRAs(alias string) string {
	return alias + `.labels LIKE '%"` + CIUrgentLabel + `"%'`
}

// urgentPR is SQL true for a pull_requests row of alias p labelled
// ci-urgent. Labels are a JSON array of strings; LIKE ignores case.
const urgentPR = `p.labels LIKE '%"` + CIUrgentLabel + `"%'`

// urgentRoundJob is SQL true for a runner_jobs row (table runner_jobs, no alias)
// that is a round of a babysit, still going, of an urgent pull request.
// Correlated EXISTS probes babysits and pull_requests by primary key instead of
// scanning pull_requests on every runner poll.
const urgentRoundJob = `(kind != '` + JobAudit + `' AND source = '` + babysitSource + `' AND EXISTS (SELECT 1 FROM babysits b JOIN pull_requests p ON p.id = b.pr_id
	WHERE b.id = runner_jobs.source_id AND b.ended_at IS NULL AND ` + urgentPR + `))`

// urgentTaskWorkLog and urgentTaskStage are SQL true when w.issue_id or
// ssr.issue_id carries the ci-urgent label (labels.name is COLLATE NOCASE).
const (
	urgentTaskWorkLog = `EXISTS (SELECT 1 FROM issue_labels il JOIN labels l ON l.id = il.label_id WHERE il.issue_id = w.issue_id AND l.name = '` + CIUrgentLabel + `' COLLATE NOCASE)`
	urgentTaskStage   = `EXISTS (SELECT 1 FROM issue_labels il JOIN labels l ON l.id = il.label_id WHERE il.issue_id = ssr.issue_id AND l.name = '` + CIUrgentLabel + `' COLLATE NOCASE)`
)

// urgentWorkLog is SQL true when work_log row w is an urgent review round:
// when before_pr records an existing PR (pr_id > 0), only that PR's live
// open/draft ci-urgent label counts (so held wp ship rounds on existing PRs
// follow both `wp pr urgent` and `wp pr urgent --off`); otherwise (no PR, or
// the recorded one is closed or merged, as carried into a later round by
// nextRoundBeforePR), either before_pr.urgent is JSON true or w.issue_id carries ci-urgent.
// json_extract stays strictly inside the THEN branch of CASE WHEN json_valid
// because SQLite does not guarantee short-circuit evaluation of AND operands.
const urgentWorkLog = `(CASE` +
	` WHEN w.before_pr != '' AND json_valid(w.before_pr) THEN` +
	` (CASE` +
	` WHEN coalesce(json_extract(w.before_pr, '$.pr_id'), 0) > 0 AND EXISTS (SELECT 1 FROM pull_requests p WHERE p.id = CAST(json_extract(w.before_pr, '$.pr_id') AS INTEGER) AND p.state IN ('open', 'draft'))` +
	` THEN EXISTS (SELECT 1 FROM pull_requests p WHERE p.id = CAST(json_extract(w.before_pr, '$.pr_id') AS INTEGER) AND ` + urgentPR + `)` +
	` ELSE json_extract(w.before_pr, '$.urgent') = 1 OR (w.issue_id IS NOT NULL AND ` + urgentTaskWorkLog + `)` +
	` END)` +
	` ELSE (w.issue_id IS NOT NULL AND ` + urgentTaskWorkLog + `)` +
	` END)`

// urgentAuditJob is SQL true for a runner_jobs row (table runner_jobs, no alias)
// that is a code audit for an open/draft ci-urgent pull request (regular,
// footprint, verifying, or review audit) or, when a.pr_id IS NULL, for a
// ci-urgent review round (pre-PR shipped with --urgent / for a ci-urgent task,
// or held on an existing ci-urgent PR via before_pr.pr_id, including
// council/check sibling audits) or a structured stage review of a ci-urgent
// task (matched by both ssr.audit_id and stage-review:<id>: request_key to
// cover the brief window before UpdateStage writes audit_id, WP-2287). When
// a.pr_id is set, only the pull request's own label counts so
// `wp pr urgent N --off` and outside pull requests are respected.
const urgentAuditJob = `(kind = '` + JobAudit + `' AND source = '` + auditSource + `' AND EXISTS (` +
	`SELECT 1 FROM code_audits a WHERE a.id = runner_jobs.source_id AND (` +
	`(a.pr_id IS NOT NULL AND EXISTS (SELECT 1 FROM pull_requests p WHERE p.id = a.pr_id AND p.state IN ('open', 'draft') AND ` + urgentPR + `))` +
	` OR (a.pr_id IS NULL AND (` +
	`EXISTS (SELECT 1 FROM work_log w WHERE w.audit_id = a.id AND w.kind = 'review' AND ` + urgentWorkLog + `)` +
	` OR (a.request_key LIKE 'review-round:%' AND EXISTS (` +
	`SELECT 1 FROM work_log w WHERE w.id = CAST(substr(a.request_key, 14) AS INTEGER) AND w.kind = 'review'` +
	` AND (a.request_key = 'review-round:' || w.id OR a.request_key LIKE 'review-round:' || w.id || ':%')` +
	` AND ` + urgentWorkLog + `))` +
	` OR EXISTS (SELECT 1 FROM structured_stage_runs ssr WHERE ssr.audit_id = a.id AND ` + urgentTaskStage + `)` +
	` OR (a.request_key LIKE 'stage-review:%' AND EXISTS (` +
	`SELECT 1 FROM structured_stage_runs ssr WHERE ssr.id = CAST(substr(a.request_key, 14) AS INTEGER)` +
	` AND a.request_key LIKE 'stage-review:' || ssr.id || ':%'` +
	` AND ` + urgentTaskStage + `))` +
	`)))))`

// urgentOverlapApplyJob is SQL true for a runner_jobs row (table runner_jobs,
// no alias) that is a Stage-2 PR overlap apply gating an urgent pull request.
// It shares the tier of the rounds it holds off, so the tier's oldest-first
// order takes it before any round queued after it; otherwise each newer urgent
// round would overtake it for as long as CI stayed red (5931.2). A gated pull
// request is one of the row's pair, which keeps the probe on primary keys.
var urgentOverlapApplyJob = `(source = '` + prReconcileSource + `' AND EXISTS (SELECT 1 FROM pr_overlaps o JOIN pull_requests p ON p.id IN (o.low_pr_id, o.high_pr_id)
	WHERE o.id = runner_jobs.source_id AND o.runner_job_id = runner_jobs.id AND o.status = '` + proverlap.StatusApplying + `' AND o.stage = '` + proverlap.StageApply + `'
	AND ` + overlapStage2GatedPRSQL("p.id") + ` AND ` + urgentPR + `))`

// urgentReviewJob is SQL true for a runner_jobs row (table runner_jobs, no
// alias) that is a PR bot review/reply job for an open/draft, non-superseded
// ci-urgent pull request (WP-2884). Correlated EXISTS probes bot_runs and
// pull_requests by primary key instead of scanning pull_requests on every
// runner poll.
const urgentReviewJob = `(kind = '` + JobReview + `' AND source = '` + botRunSource + `' AND EXISTS (SELECT 1 FROM bot_runs b JOIN pull_requests p ON p.id = b.pr_id
	WHERE b.id = runner_jobs.source_id AND p.state IN ('open', 'draft') AND p.superseded_at IS NULL AND ` + urgentPR + `))`

// urgentJob is SQL true for any runner_jobs row (table runner_jobs, no alias)
// that belongs to the urgent claim tier: urgent pull requests' babysit rounds,
// urgent pull requests' bot reviews (WP-2884), urgent pull requests' / pre-PR
// tasks' audits (WP-686, WP-2287) and the Stage-2 overlap applies on urgent
// pull requests' branches.
var urgentJob = `(` + urgentRoundJob + ` OR ` + urgentReviewJob + ` OR ` + urgentAuditJob + ` OR ` + urgentOverlapApplyJob + `)`

// armedPRAuditJob is SQL true for a runner_jobs row (table runner_jobs, no
// alias) that is a code audit attached to an armed open/draft pull request
// (WP-2349). Armed PR audits are claimed ahead of unarmed PR audits so
// unarmed drafts cannot starve the merge pipeline.
const armedPRAuditJob = `(kind = '` + JobAudit + `' AND source = '` + auditSource + `' AND EXISTS (SELECT 1 FROM code_audits a JOIN pull_requests p ON p.id = a.pr_id WHERE a.id = runner_jobs.source_id AND p.armed_at IS NOT NULL AND p.state IN ('open', 'draft')))`

// prAuditJob is SQL true for a runner_jobs row (table runner_jobs, no alias)
// that is a code audit attached to a pull request, matching claimOrder's PR
// audit tiers.
const prAuditJob = `(kind = '` + JobAudit + `' AND source = '` + auditSource + `' AND EXISTS (SELECT 1 FROM code_audits a WHERE a.id = runner_jobs.source_id AND a.pr_id IS NOT NULL))`

// earlyCI is what a round sent before CI finished is told about it.
type earlyCI struct {
	running []string
	// outcome is what babysitRound did with the round, and wait, when it
	// held it back, what for.
	outcome earlyOutcome
	wait    string
}

// earlyOutcome is what earlyRound did: sent a round, held one back for
// something it names, had no round to send, or stopped short of one for a
// reason babysitRound put in the babysit's state (a protected-file change
// being decided, a park).
type earlyOutcome int

const (
	roundNone earlyOutcome = iota
	roundHeld
	roundSent
	roundStopped
)

// earlyRound starts the round for what the reviews left on a head while its
// checks still run, and says what it did (WP-686, WP-ADR163). The round's push
// replaces the head and starts the full run again, so waiting for this run
// only delays the round. It still waits for the reviews to settle, so their
// findings go in one round, and for a first check to report, so it never goes
// out on a head whose CI Waypoint knows nothing of; failed checks alone, or no
// work, wait for the run to end, as does a failed check with only audit
// findings beside it, which the runner-fault and flake gates look at first;
// and nothing merges before its checks have passed. When it holds a round
// back, why names what for.
func (s *Service) earlyRound(ctx context.Context, b *Babysit, pr *PullRequest) (earlyOutcome, string) {
	if pr.Outside || sameSHA(b.RoundSHA, pr.HeadSHA) {
		return roundNone, ""
	}
	comments, err := s.reviewComments(ctx, s.db.R, pr.ID)
	if err != nil {
		s.log.WarnContext(ctx, "read its review comments before an early round", "pr", pr.ID, "err", err)
		return roundNone, ""
	}
	findings := s.auditRoundWork(ctx, b, pr.ID)
	if len(findings) == 0 && !slices.ContainsFunc(comments, func(rc *PRReviewComment) bool { return !rc.Dealt }) {
		return roundNone, ""
	}
	checks, hold, ok := s.reviewsSettled(ctx, pr)
	if !ok {
		return roundNone, ""
	}
	if hold.why != "" {
		return roundHeld, hold.why
	}
	if len(checks) == 0 {
		return roundHeld, "a first check to report on this head"
	}
	var failed, running []string
	for _, c := range checks {
		switch c.State {
		case CheckFailed:
			if !cancelledCheck(c.Description) {
				failed = append(failed, c.Name)
			}
		case CheckPending:
			running = append(running, c.Name)
		}
	}
	if len(failed) == 0 && slices.ContainsFunc(comments, func(rc *PRReviewComment) bool { return !rc.Dealt && !rc.Gone && rc.compileClaim() }) {
		return roundHeld, "the build to report on a bot's claim that it doesn't compile"
	}
	work, late, _ := s.roundComments(ctx, b, pr, checks, comments, failed, findings)
	if len(work) == 0 && len(findings) == 0 {
		return roundNone, ""
	}
	conflict := s.roundConflict(ctx, pr)
	if len(failed) > 0 && !conflict && len(work) == 0 {
		return roundHeld, "the checks to finish, to rule out a runner fault or a flaky test first"
	}
	if who, deferring := s.liveSessionOnPR(ctx, b, pr); deferring {
		if !isLiveSessionWait(b.Wait) {
			babysitLiveSessionDeferrals.WithLabelValues("early").Inc()
		}
		// As the round after CI does: a live session on the branch pushes
		// its own fix (WP-1420).
		return roundHeld, liveSessionWait(who)
	}
	if len(work) > 0 {
		work = append(work, late...)
	}
	early := &earlyCI{running: running}
	b.early = early
	defer func() { b.early = nil }()
	prior := b.Round
	s.babysitRound(ctx, b, pr, failed, conflict, work, findings)
	if early.outcome == roundSent {
		// Only once a round went: until then the comments stay new.
		s.markSeen(ctx, b, pr, comments, prior)
	}
	return early.outcome, early.wait
}

// SetPRUrgent puts the ci-urgent label on a pull request (on) or takes it
// off, on the forge and in Waypoint's record. Any editor of a project that
// has its repo (including any agent) may. Labelling an open pull request
// starts its CI again on the urgent lane in a repo whose workflow runs on
// the labeled event; taking it off changes no run already started.
func (s *Service) SetPRUrgent(ctx context.Context, actor *Actor, prID int64, on bool) (*PRDetail, error) {
	if err := actor.Need(PermPullsWrite); err != nil {
		return nil, err
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return nil, err
	}
	if _, err := s.mayEditPRIn(ctx, actor, pr); err != nil {
		return nil, err
	}
	if on && pr.State != "open" && pr.State != "draft" {
		return nil, invalid("it is %s: nothing to run", pr.State)
	}
	if pr.urgent() != on {
		if err := s.labelPRUrgent(ctx, actor, pr, on); err != nil {
			return nil, err
		}
	}
	return s.GetPullRequest(ctx, actor, pr.ID)
}

// labelPRUrgent changes the label on the forge and records it.
func (s *Service) labelPRUrgent(ctx context.Context, actor *Actor, pr *PullRequest, on bool) error {
	cl, ok := s.Forges.(ForgePRMeta)
	if !ok {
		return invalid("this forge client can't label pull requests")
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return err
	}
	if f.token == "" {
		return invalid("the forge has no API token; add one in Admin → Forges")
	}
	add, remove := []string{CIUrgentLabel}, []string(nil)
	if !on {
		add, remove = nil, add
	}
	if err := cl.ChangePRLabels(ctx, f, pr.Repo, pr.Number, add, remove); err != nil {
		return fmt.Errorf("label %s#%d: %w", pr.Repo, pr.Number, err)
	}
	detail := "took the urgent CI lane off"
	if on {
		detail = "put the urgent CI lane on"
	}
	projectID, rerr := s.prAuthority(ctx, actor, pr, RoleViewer)
	if rerr != nil {
		if readFault(rerr) && !missingOrDenied(rerr) {
			s.log.WarnContext(ctx, "pr authority failed", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "err", rerr)
		}
	}
	var linePR *PullRequest
	err = s.write(ctx, actor, func(t *tx) error {
		cur, err := s.prByID(ctx, t, pr.ID)
		if err != nil {
			return err
		}
		labels := slices.DeleteFunc(slices.Clone(cur.Labels), func(l string) bool { return strings.EqualFold(l, CIUrgentLabel) })
		if on {
			labels = append(labels, CIUrgentLabel)
		}
		lb, _ := json.Marshal(labels)
		if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET labels = ? WHERE id = ?`, string(lb), pr.ID); err != nil {
			return err
		}
		linePR = cur
		t.audit(AuditEntry{Action: "pr.urgent", Category: AuditControl, ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
			Target: fmt.Sprintf("%s#%d", cur.Repo, cur.Number), URL: cur.URL, Detail: detail + " for “" + excerpt(cur.Title, 120) + "”", About: actor.AgentName()})
		t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: map[bool]string{true: "urgent", false: "not urgent"}[on], Data: map[string]any{"pr_id": pr.ID}})
		return nil
	})
	if err != nil {
		return err
	}
	if on && linePR != nil && linePR.ArmedAt != nil && linePR.QueuedAt != nil {
		s.lineChangedAsync(lineOf(linePR))
	}
	return nil
}
