package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/prchurn"
	"git.jmann.me/claude/waypoint/internal/opencode"
)

const (
	// prChurnDiagnoseSource identifies bounded one-shot architectural diagnosis
	// runner jobs automatically dispatched when a PR enters CHURN HOLD (WP-2953).
	prChurnDiagnoseSource = "pr_churn_diagnose"

	// EvPRChurnDiagnoseDispatched is emitted when Waypoint dispatches a bounded
	// one-shot architectural diagnosis job for a churn-held PR (WP-2953).
	EvPRChurnDiagnoseDispatched = "pr.churn_diagnose_dispatched"

	// churnDiagnoseTimeout caps automatic one-shot architectural diagnosis jobs
	// at 30 minutes so a stalled diagnosis cannot monopolize a runner.
	churnDiagnoseTimeout = 30 * 60

	// churnDiagnoseTimeline caps the chronological finding timeline embedded in
	// the diagnosis prompt.
	churnDiagnoseTimeline = 24_000

	// churnDiagnoseWaitPrefix starts the babysit wait while an automatic
	// architectural diagnosis job is queued or running.
	churnDiagnoseWaitPrefix = "running automatic architectural diagnosis"
)

// churnDiagnoseRecord persists the single automatic diagnosis attempt allowed
// per churn escalation epoch (0 before any diagnosis, else LatestDiagnosis.ID)
// so runner_jobs retention pruning can never cause a dispatch loop.
type churnDiagnoseRecord struct {
	Epoch        int64     `json:"epoch"`
	JobID        int64     `json:"job_id"`
	HeadSHA      string    `json:"head_sha"`
	DispatchedAt time.Time `json:"dispatched_at"`
}

func churnDiagnoseKey(prID int64) string {
	return fmt.Sprintf("churn_diagnose:%d", prID)
}

func churnDiagnoseStepKey(prID, epoch int64) string {
	return fmt.Sprintf("churn-diagnose:%d:%d", prID, epoch)
}

func churnEscalationEpoch(st *PRChurnStatus) int64 {
	if st != nil && st.LatestDiagnosis != nil {
		return st.LatestDiagnosis.ID
	}
	return 0
}

// activeChurnDiagnosisJob returns the ID of any queued or running automatic
// architectural diagnosis job for prID (0 when none is active).
func (s *Service) activeChurnDiagnosisJob(ctx context.Context, prID int64) (int64, error) {
	var id int64
	err := s.db.R.QueryRowContext(ctx,
		`SELECT id FROM runner_jobs WHERE source = ? AND source_id = ? AND state IN ('queued','running') ORDER BY id DESC LIMIT 1`,
		prChurnDiagnoseSource, prID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// waitForActiveChurnDiagnosis keeps a babysit in BabysitWatching while a
// one-shot automatic architectural diagnosis job is queued or running for pr,
// preventing competing babysit rounds from running alongside it.
func (s *Service) waitForActiveChurnDiagnosis(ctx context.Context, b *Babysit, pr *PullRequest) bool {
	if pr == nil {
		return false
	}
	jobID, err := s.activeChurnDiagnosisJob(ctx, pr.ID)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read active churn diagnosis job", "pr", pr.ID, "err", err)
		}
		return false
	}
	if jobID == 0 {
		return false
	}
	s.setState(ctx, b, pr, BabysitWatching, fmt.Sprintf("%s (job #%d)", churnDiagnoseWaitPrefix, jobID))
	return true
}

// churnDiagnosisAttempted reports whether an automatic architectural diagnosis
// has already been dispatched for pr's current churn escalation epoch — either
// via a dedicated pr_churn_diagnose job (checked in both server_settings and
// runner_jobs) or via a ChurnHold Assessor babysit round started after the
// previous diagnosis. Fails closed on DB read errors so dispatches never loop.
func (s *Service) churnDiagnosisAttempted(ctx context.Context, b *Babysit, pr *PullRequest, st *PRChurnStatus) (bool, error) {
	if pr == nil || st == nil {
		return true, nil
	}
	epoch := churnEscalationEpoch(st)

	raw, err := s.serverSetting(ctx, s.db.R, churnDiagnoseKey(pr.ID))
	if err != nil {
		return true, err
	}
	if raw != "" {
		var rec churnDiagnoseRecord
		if json.Unmarshal([]byte(raw), &rec) == nil && rec.Epoch == epoch && rec.JobID != 0 {
			return true, nil
		}
	}

	var existing int
	if err := s.db.R.QueryRowContext(ctx,
		`SELECT count(*) FROM runner_jobs WHERE source = ? AND source_id = ? AND step_key = ?`,
		prChurnDiagnoseSource, pr.ID, churnDiagnoseStepKey(pr.ID, epoch)).Scan(&existing); err != nil {
		return true, err
	}
	if existing > 0 {
		return true, nil
	}

	if b != nil {
		var since time.Time
		if st.LatestDiagnosis != nil {
			since = st.LatestDiagnosis.CreatedAt
		}
		for _, r := range b.Rounds {
			if r.Assessor && r.ChurnHold && (since.IsZero() || r.At.After(since)) {
				return true, nil
			}
		}
	}
	return false, nil
}

// prHasHumanHoldLabel reports whether pr carries a label signalling a person
// intentionally put the PR on hold (e.g. do-not-merge, hold, on-hold, parked).
func prHasHumanHoldLabel(pr *PullRequest) bool {
	if pr == nil {
		return false
	}
	for _, lbl := range pr.Labels {
		norm := strings.ToLower(strings.TrimSpace(lbl))
		for _, hold := range parkedDraftLabels {
			if norm == hold {
				return true
			}
		}
	}
	return false
}

// churnDiagnosisBlockedByHumanOrHold reports whether pr has a human/outside
// hold, active session, overlap apply, or active babysit round that must block
// automatic one-shot churn diagnosis dispatch.
func (s *Service) churnDiagnosisBlockedByHumanOrHold(ctx context.Context, b, bRef *Babysit, pr *PullRequest) bool {
	if pr == nil || pr.Outside || pr.SupersededAt != nil || pr.ArmedAt == nil {
		return true
	}
	if pr.State != "open" && pr.State != "draft" {
		return true
	}
	if pr.HeadSHA == "" || pr.HeadRef == "" || invalidBabysitPRRefs(pr) != "" {
		return true
	}
	if prHasHumanHoldLabel(pr) {
		return true
	}
	if active, _ := s.activePROverlapApplyFor(ctx, pr.ID); active != nil {
		return true
	}
	if _, deferring := s.liveSessionOnPR(ctx, bRef, pr); deferring {
		return true
	}
	if comments, err := s.reviewComments(ctx, s.db.R, pr.ID); err != nil {
		return true
	} else {
		for _, rc := range comments {
			if rc.Dealt || rc.Gone || rc.Verdict != VerdictNeedsPerson {
				continue
			}
			byPerson, verr := s.verdictByPerson(ctx, s.db.R, rc.id)
			if verr != nil || byPerson {
				return true
			}
		}
	}
	if b != nil {
		if b.JobID != 0 {
			return true
		}
		if b.State == BabysitNeedsPerson {
			return true
		}
		if r := lastRound(b); r != nil && r.Parked != "" && r.Reply == "" {
			if asksPerson(r) && !s.parkQuestionClosed(ctx, b, r) {
				return true
			}
			if len(r.WaitsOn) > 0 {
				return true
			}
		}
	}
	return false
}

// maybeDispatchChurnDiagnosisHeld dispatches a bounded one-shot architectural
// diagnosis job for pr when CHURN HOLD is active, no diagnosis job is active,
// no human/outside hold applies, trust boundaries pass, and no automatic
// diagnosis has yet been attempted for this churn escalation epoch.
// Callers must hold s.babysitLocks.lock(pr.ID).
func (s *Service) maybeDispatchChurnDiagnosisHeld(ctx context.Context, b *Babysit, pr *PullRequest) (int64, bool) {
	if pr == nil || pr.Outside || pr.SupersededAt != nil || pr.ArmedAt == nil {
		return 0, false
	}
	if pr.State != "open" && pr.State != "draft" {
		return 0, false
	}
	data, err := s.loadPRChurnData(ctx, pr)
	if err != nil || data == nil || data.status == nil || !data.status.HoldActive || !data.status.Report.Tripped {
		return 0, false
	}
	if activeID, err := s.activeChurnDiagnosisJob(ctx, pr.ID); err != nil || activeID != 0 {
		return activeID, false
	}
	attempted, err := s.churnDiagnosisAttempted(ctx, b, pr, data.status)
	if err != nil || attempted {
		return 0, false
	}

	bRef := b
	if b != nil {
		s.maybeRecoverBabysitOwner(ctx, b, pr, assessorCLI)
	} else {
		ownerID := s.babysitOwnerFor(ctx, pr)
		if ownerID == 0 {
			ownerID = s.armedOwnerFor(ctx, pr)
		}
		if ownerID == 0 {
			return 0, false
		}
		ownerProject, err := s.babysitOwnerProject(ctx, s.db.R, pr, ownerID)
		if err != nil {
			return 0, false
		}
		u, err := s.userByID(ctx, s.db.R, ownerID)
		if err != nil || u.Disabled {
			return 0, false
		}
		bRef = &Babysit{
			PRID:         pr.ID,
			ownerID:      ownerID,
			ownerProject: ownerProject,
			Owner:        UserRef{ID: u.ID, Username: u.Username, DisplayName: cmp(u.DisplayName, u.Username)},
		}
	}
	if s.churnDiagnosisBlockedByHumanOrHold(ctx, b, bRef, pr) {
		return 0, false
	}
	if why, _ := s.babysitGateFor(ctx, bRef, pr); why != "" {
		return 0, false
	}

	fb := s.resolveRoundFallbackInfo(ctx, bRef, pr, rungAssessor)
	if fb.fallbackWait != "" || fb.runnersErr != nil {
		return 0, false
	}
	runners := fb.runners
	if !fb.hasRunners {
		runners, err = s.ownerRunners(ctx, bRef.ownerID)
		if err != nil {
			return 0, false
		}
	}
	cli := fb.cli
	if !slices.ContainsFunc(runners, runnerReadyForCLI(cli)) {
		return 0, false
	}

	model, effort := assessorModel, assessorEffort
	var gatewayWeakest, gatewayPaid string
	if fb.fellBack && cli == "opencode" {
		model = opencode.OpenLLMsCode
		effort = ""
		gatewayWeakest = babysitStrongBar
		gatewayPaid = "never"
	} else {
		cli = assessorCLI
	}

	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return 0, false
	}
	projectID, err := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read project for churn diagnosis dispatch", "pr", pr.ID, "err", err)
		}
		return 0, false
	}

	if isDependencyUpdateBranch(pr.HeadRef) && !pr.Outside {
		s.loadPRFiles(ctx, pr)
	}
	protectGlobs, _ := babysitProtectPaths(pr)
	repo := &stepRepo{Forge: f, Repo: pr.Repo}
	prompt := s.churnDiagnosePrompt(ctx, b, bRef, pr, data)
	in := AgentJob{
		CLI:            cli,
		Model:          model,
		Effort:         effort,
		Prompt:         prompt,
		Repo:           repo.cloneURL(),
		Base:           pr.HeadRef,
		Branch:         pr.HeadRef,
		Push:           true,
		Permission:     AgentEditRun,
		CommitMessage:  fmt.Sprintf("Architectural diagnosis and structural fix for PR #%d", pr.Number),
		ProtectPaths:   protectGlobs,
		Target:         pr.BaseRef,
		MergeTarget:    true,
		WorkTimeout:    churnDiagnoseTimeout,
		KeepOnTimeout:  true,
		GatewayWeakest: gatewayWeakest,
		GatewayPaid:    gatewayPaid,
	}
	raw, _ := json.Marshal(in)
	epoch := churnEscalationEpoch(data.status)
	job, err := s.EnqueueRunnerJob(ctx, SystemActor(), RunnerJobInput{
		Kind:      JobAgent,
		OwnerID:   bRef.ownerID,
		Input:     raw,
		Source:    prChurnDiagnoseSource,
		SourceID:  pr.ID,
		StepKey:   churnDiagnoseStepKey(pr.ID, epoch),
		Timeout:   roundWallTimeout(churnDiagnoseTimeout),
		ProjectID: projectID,
		Complex:   "PR churn hold architectural diagnosis",
	})
	if err != nil {
		if !errors.Is(err, ErrNoRunner) && readFault(err) {
			s.log.WarnContext(ctx, "enqueue churn diagnosis job", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "err", err)
		}
		return 0, false
	}

	rec := churnDiagnoseRecord{
		Epoch:        epoch,
		JobID:        job.ID,
		HeadSHA:      pr.HeadSHA,
		DispatchedAt: s.now(),
	}
	recRaw, _ := json.Marshal(rec)
	err = s.write(ctx, SystemActor(), func(t *tx) error {
		if _, err := t.ExecContext(ctx,
			`INSERT INTO server_settings(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			churnDiagnoseKey(pr.ID), string(recRaw)); err != nil {
			return err
		}
		t.Audit(AuditEntry{
			Action:     "pr.churn_diagnose_dispatched",
			Category:   kernel.AuditControl,
			ProjectID:  projectID,
			TargetType: "pr",
			TargetID:   pr.ID,
			Target:     fmt.Sprintf("%s#%d", pr.Repo, pr.Number),
			URL:        pr.URL,
			Detail:     fmt.Sprintf("dispatched bounded one-shot architectural diagnosis job #%d for CHURN HOLD (epoch %d)", job.ID, epoch),
		})
		t.Emit(&Event{
			Kind:      EvPRChurnDiagnoseDispatched,
			ProjectID: projectID,
			New:       strconv.FormatInt(job.ID, 10),
			Data: map[string]any{
				"pr_id":    pr.ID,
				"repo":     pr.Repo,
				"number":   pr.Number,
				"head_sha": pr.HeadSHA,
				"job_id":   job.ID,
				"epoch":    epoch,
			},
		})
		return nil
	})
	if err != nil {
		s.log.WarnContext(ctx, "record churn diagnosis dispatch", "repo", pr.Repo, "number", pr.Number, "job", job.ID, "err", err)
		s.cancelStepJob(context.WithoutCancel(ctx), job.ID, "Waypoint couldn't record the churn diagnosis attempt.")
		return 0, false
	}

	s.log.InfoContext(ctx, "dispatched one-shot architectural diagnosis for CHURN HOLD PR",
		"repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "job", job.ID, "epoch", epoch)
	if pr.QueuedAt != nil {
		s.leaveQueueWhy(ctx, pr, churnHoldReason(pr.Number))
		s.nudgeLine(ctx, pr)
	}
	if b != nil {
		s.setState(ctx, b, pr, BabysitWatching, fmt.Sprintf("%s (job #%d)", churnDiagnoseWaitPrefix, job.ID))
	}
	return job.ID, true
}

// churnDiagnosePrompt builds the bounded one-shot architectural diagnosis
// prompt carrying the PR intent, full finding timeline, hot files/hunks,
// babysit round history, and explicit `wp pr diagnose` mandate.
func (s *Service) churnDiagnosePrompt(ctx context.Context, b, bRef *Babysit, pr *PullRequest, data *prChurnData) string {
	var p strings.Builder
	fmt.Fprintf(&p, "PR %d %s, branch %s (base %s) at %s entered CHURN HOLD.\n\n",
		pr.Number, promptPRTitle(pr.Title),
		quoteTitle(untrusted(excerpt(oneLine(pr.HeadRef), 200))),
		quoteTitle(untrusted(excerpt(oneLine(cmp(pr.BaseRef, "main")), 120))),
		short(pr.HeadSHA))
	fmt.Fprintf(&p, "This is a bounded ONE-SHOT automatic architectural diagnosis job (strictly capped to 1 automatic attempt per churn escalation).\n"+
		"Your job is to step back from symptom-patching, read the full finding history and hot files/hunks below, identify the structural root cause of the review churn, and unblock this PR cleanly:\n"+
		"1. Record your architectural diagnosis verdict via:\n"+
		"   `wp pr diagnose %d --verdict rearchitect|simplify|narrow|defer|proceed -m \"root cause and architectural plan\"`\n"+
		"2. If a clean structural fix or simplification is straightforward within this bounded run, implement it, verify with targeted tests, and commit (Waypoint pushes committed work when you finish).\n"+
		"3. If the right architectural tradeoff changes task requirements or requires a product/scope call only a person can make, file a concise request with `wp request ask` instead of symptom-patching.\n"+
		"%s\n%s\n%s\n%s\n%s\n\n",
		pr.Number,
		depLockfilePromptRule(babysitExemptLockfiles(pr), true),
		dependencyAgeRule,
		followUpTaskRule,
		noPollLoopRule,
		targetedReadRule)
	s.writeIntent(ctx, &p, bRef, pr)
	p.WriteString(prchurn.RenderAssessorSection(data.status.Report, data.findings, pr.Number, churnDiagnoseTimeline, untrusted))
	if b != nil {
		writeAllRounds(&p, b)
	}
	if packet, err := s.assessorPacket(ctx, pr); err == nil && packet != nil && packet.work != "" {
		p.WriteString(packet.work)
	}
	return p.String()
}

// maybeDispatchChurnDiagnosisIfUnbabysat checks an armed PR that has no active
// babysit and dispatches 1 bounded architectural diagnosis job if it is under an
// active CHURN HOLD. Babysat PRs are driven through babysitStepHeld so normal
// ChurnHold Assessor rounds and babysit locking stay authoritative.
func (s *Service) maybeDispatchChurnDiagnosisIfUnbabysat(ctx context.Context, prID int64) {
	if prID == 0 {
		return
	}
	unlock, free := s.babysitLocks.tryLock(prID)
	if !free {
		return
	}
	defer unlock()
	b, err := s.activeBabysit(ctx, s.db.R, prID)
	if err != nil || b != nil {
		return
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil || pr == nil {
		return
	}
	s.maybeDispatchChurnDiagnosisHeld(ctx, nil, pr)
}

// checkChurnDiagnosisPRs sweeps armed open/draft PRs without an active babysit
// so PRs that entered CHURN HOLD outside babysitting (or after a babysit ended)
// still receive their single automatic architectural diagnosis attempt.
func (s *Service) checkChurnDiagnosisPRs(ctx context.Context) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT p.id FROM pull_requests p
		WHERE p.armed_at IS NOT NULL AND p.state IN ('open','draft') AND p.superseded_at IS NULL AND p.outside = 0
		  AND NOT EXISTS (SELECT 1 FROM babysits b WHERE b.pr_id = p.id AND b.ended_at IS NULL)
		ORDER BY p.updated_at DESC LIMIT 100`)
	if err != nil {
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		s.maybeDispatchChurnDiagnosisIfUnbabysat(ctx, id)
	}
}
