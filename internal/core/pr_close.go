package core

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/prcloseassess"
	"git.jmann.me/claude/waypoint/internal/core/strength"
)

// prCloseAssessSchema is registered in schema_strict_test.go (wplint
// schemachain).
var prCloseAssessSchema = prcloseassess.Schema

const (
	prCloseAssessTimeout = 45 * time.Second
	minAgentCloseReason  = 15
	closedBotRunPrefix   = "Closed: "
)

// ClosePRInput is what wp pr close takes (WP-2987).
type ClosePRInput struct {
	// Reason explains why the pull request is being closed. Required for
	// agents (at least 15 characters) and posted as a comment on the forge.
	Reason string `json:"reason"`
}

// ClosePRResult reports what ClosePullRequest did (WP-2987).
type ClosePRResult struct {
	PR              *PRDetail `json:"pr"`
	Closed          bool      `json:"closed"`
	Disarmed        bool      `json:"disarmed,omitempty"`
	StoppedBabysit  bool      `json:"stopped_babysit,omitempty"`
	CancelledAudits int       `json:"cancelled_audits,omitempty"`
	CancelledRuns   int       `json:"cancelled_runs,omitempty"`
	Commented       bool      `json:"commented,omitempty"`
	AssessorModel   string    `json:"assessor_model,omitempty"`
	Assessment      string    `json:"assessment,omitempty"`
	RequestCode     string    `json:"request_code,omitempty"`
	Warning         string    `json:"warning,omitempty"`
}

// ClosePullRequest closes a pull request without merging it (WP-2987).
//
// People with project editor rights close any visible pull request directly
// (with an optional reason comment). Agents (including a person's token in an
// agent's shell, session, or automation) must supply a concrete reason and
// pass an independent cross-family adversarial assessment before the pull
// request is closed:
//   - Outside, fork, mirror-account, and person-only-login pull requests stay
//     a person's call.
//   - Competent agents (>= sonnet 5.5 medium) are reviewed by an independent
//     cross-family assessor at or above sonnet 5.5; weaker/unranked agents
//     require an independent flagship+ cross-family assessor.
//   - If the assessor agrees, Waypoint atomically disarms auto-merge, stops
//     babysitting, cancels queued/running automatic PR audits and bot runs,
//     posts the reason comment, and closes the pull request on the forge.
//   - If the assessor disagrees or is unavailable, the pull request stays open
//     and Waypoint files a Waypoint question Request for a person with the
//     proposed close reason and the assessor's response.
func (s *Service) ClosePullRequest(ctx context.Context, actor *Actor, prID int64, in ClosePRInput) (*ClosePRResult, error) {
	if err := actor.Need(PermPullsWrite); err != nil {
		return nil, err
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return nil, err
	}
	projectID, err := s.mayEditPRIn(ctx, actor, pr)
	if err != nil {
		return nil, err
	}
	if pr.State == "merged" {
		return nil, invalid("this pull request is already merged")
	}
	if pr.State == "closed" {
		return nil, invalid("this pull request is already closed")
	}

	reason := strings.TrimSpace(excerpt(in.Reason, 1000))
	asAgent := actor.WritesAsAgent()
	var assessorModel, assessment string
	var closerModel strength.Model

	if asAgent {
		if utf8.RuneCountInString(reason) < minAgentCloseReason {
			return nil, invalid("closing a pull request as an agent requires a concrete reason (-m, at least %d characters)", minAgentCloseReason)
		}
		f, err := s.forgeByID(ctx, pr.ForgeID)
		if err != nil {
			return nil, err
		}
		if err := s.agentMayClosePR(ctx, s.db.R, f, pr); err != nil {
			return nil, err
		}
		closerModel, err = s.actorPRModel(ctx, s.db.R, actor)
		if err != nil {
			return nil, err
		}
		competent, _ := checkPRAgentCompetence(closerModel)

		// Run independent cross-family adversarial assessment outside any write tx.
		verdict, assessErr := s.assessAgentPRClose(ctx, actor, pr, reason, closerModel, competent)
		assessorModel = verdict.AssessorModel
		assessment = verdict.Assessment
		if assessErr != nil || !verdict.Approved {
			why := assessment
			if why == "" && assessErr != nil {
				why = kernel.Excerpt(assessErr.Error(), 300)
			}
			reqCode, reqWarn := s.filePRCloseRequest(ctx, actor, projectID, pr, reason, closerModel, competent, assessorModel, why)
			detail, derr := s.GetPullRequest(ctx, actor, pr.ID)
			if derr != nil {
				return nil, derr
			}
			return &ClosePRResult{
				PR:            detail,
				Closed:        false,
				AssessorModel: assessorModel,
				Assessment:    why,
				RequestCode:   reqCode,
				Warning:       reqWarn,
			}, nil
		}
	}

	res := &ClosePRResult{
		AssessorModel: assessorModel,
		Assessment:    assessment,
	}

	type cancelledBotRun struct {
		id   int64
		kind string
	}
	var cancelledRuns []cancelledBotRun

	unlockBabysit := s.babysitLocks.lock(pr.ID)
	unlockMerge := forgeLocks.lock(fmt.Sprintf("merge:%d", pr.ID))
	err = s.write(ctx, actor, func(t *tx) error {
		cur, err := s.prByID(ctx, t, pr.ID)
		if err != nil {
			return err
		}
		if cur.State == "merged" {
			return invalid("this pull request is already merged")
		}
		if cur.State == "closed" {
			return invalid("this pull request is already closed")
		}
		res.Disarmed = cur.ArmedAt != nil
		hasAutoLabel := slices.ContainsFunc(cur.Labels, func(l string) bool { return strings.EqualFold(l, automergeLabel) })
		if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET
			armed_at = NULL, armed_by = NULL, armed_agent = '', armed_style = '', armed_note = '',
			armed_label = CASE WHEN armed_label = 1 OR ? THEN 2 ELSE armed_label END,
			arm_declined = 1, merge_wake_at = NULL, merge_retry_n = 0, queued_at = NULL,
			wip_auto = 0, ready_cand = 0
			WHERE id = ?`, hasAutoLabel, pr.ID); err != nil {
			return err
		}
		cancelledRuns = cancelledRuns[:0]
		runNote := closedBotRunPrefix + cmp(excerpt(reason, 200), "closed via Waypoint")
		rrows, rerr := t.QueryContext(ctx, `UPDATE bot_runs
			SET status = 'cancelled', summary = ?, error = '', finished_at = ?, dropped_files = 0, diff_cut = 0
			WHERE pr_id = ? AND status IN ('queued', 'running')
			RETURNING id, project_id, kind`, runNote, s.nowMS(), pr.ID)
		if rerr != nil {
			return rerr
		}
		for rrows.Next() {
			var rid, rpid int64
			var rkind string
			if err := rrows.Scan(&rid, &rpid, &rkind); err != nil {
				_ = rrows.Close()
				return err
			}
			cancelledRuns = append(cancelledRuns, cancelledBotRun{id: rid, kind: rkind})
			t.emit(&Event{Kind: EvBotRun, ProjectID: rpid, New: "cancelled", Data: map[string]any{"run_id": rid, "bot_run": rid}})
		}
		if err := rrows.Err(); err != nil {
			_ = rrows.Close()
			return err
		}
		if err := rrows.Close(); err != nil {
			return err
		}
		if err := closeLineSpan(ctx, t, pr.ID, s.now(), "closed"); err != nil {
			return err
		}
		detail := fmt.Sprintf("closed “%s”", excerpt(cur.Title, 120))
		if reason != "" {
			detail += ": " + excerpt(reason, 200)
		}
		if asAgent && assessorModel != "" {
			detail += fmt.Sprintf(" [assessed by %s: %s]", assessorModel, excerpt(assessment, 160))
		}
		t.audit(AuditEntry{Action: "pr.close", Category: AuditControl, ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
			Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL, Detail: detail, About: actor.AgentName()})
		t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: "closed", Data: map[string]any{"pr_id": pr.ID}})
		return nil
	})
	unlockMerge()
	if err != nil {
		unlockBabysit()
		return nil, err
	}

	bg := context.WithoutCancel(ctx)
	who := actorName(actor)

	// Stop active or gave-up babysitting (cancelling any active round job).
	if b, berr := s.latestBabysit(ctx, s.db.R, pr.ID); berr == nil && b != nil && (b.Active || b.State == BabysitGaveUp) {
		if b.JobID != 0 {
			s.cancelStepJob(bg, b.JobID, fmt.Sprintf("Pull request #%d was closed (%s).", pr.Number, who))
		}
		s.settleHandoffs(bg, b, pr, handoffCleared)
		if err := s.endBabysit(bg, b, pr, BabysitStopped, "closed by "+who); err != nil {
			s.log.WarnContext(ctx, "stop babysit for closed pull request", "pr", pr.ID, "err", err)
		} else {
			res.StoppedBabysit = true
			s.audit(bg, actor, AuditEntry{Action: "pr.babysit", ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
				Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL, Detail: "stopped (pull request closed)"})
			if !actor.IsAgent() || actor.Session != b.sessionID {
				s.babysitTell(bg, b, pr, "stopped", fmt.Sprintf("Waypoint stopped babysitting %s#%d: closed by %s.", pr.Repo, pr.Number, who))
			}
		}
	}
	unlockBabysit()

	// Cancel queued or running PR audits (agents cancel only automatic pr-audit:*).
	auditQuery := `SELECT id FROM code_audits WHERE pr_id = ? AND purpose = '' AND status IN (?, ?) ORDER BY id`
	if asAgent {
		auditQuery = `SELECT id FROM code_audits WHERE pr_id = ? AND purpose = '' AND request_key LIKE 'pr-audit:%' AND status IN (?, ?) ORDER BY id`
	}
	if rows, qerr := s.db.R.QueryContext(ctx, auditQuery, pr.ID, AuditQueued, AuditRunning); qerr == nil {
		var auditIDs []int64
		for rows.Next() {
			var id int64
			if rows.Scan(&id) == nil {
				auditIDs = append(auditIDs, id)
			}
		}
		_ = rows.Close()
		jobReason := fmt.Sprintf("Pull request #%d was closed.", pr.Number)
		for _, id := range auditIDs {
			if _, cerr := s.cancelAudit(bg, SystemActor(), id, supersededAuditPrefix+"pull request closed.", jobReason, true); cerr == nil {
				res.CancelledAudits++
			}
		}
	}

	// Cancel in-flight bot run contexts/jobs.
	evalGateNeeded := false
	for _, r := range cancelledRuns {
		s.botMu.Lock()
		if cancel := s.botCancels[r.id]; cancel != nil {
			cancel()
		}
		s.botMu.Unlock()
		s.cancelBotRunJobs(bg, r.id)
		res.CancelledRuns++
		if r.kind == "review" || r.kind == "reply" {
			evalGateNeeded = true
		}
	}
	if evalGateNeeded {
		if gerr := s.evalGate(bg, pr.ID); gerr != nil {
			s.log.WarnContext(ctx, "review gate", "pull request", pr.ID, "err", gerr)
			s.markGatePending(bg, pr.ID)
		}
	}

	// Post forge comment and close on the forge (outside locks and s.write).
	var warnings []string
	f, ferr := s.forgeByID(ctx, pr.ForgeID)
	if ferr != nil {
		warnings = append(warnings, "could not look up forge: "+ferr.Error())
	} else {
		if reason != "" {
			if prc, ok := s.Forges.(ForgePRs); ok {
				comment := "Closing pull request.\n\n" + reason
				if asAgent && assessorModel != "" {
					comment += fmt.Sprintf("\n\n*(Independent close review by %s: %s)*", assessorModel, excerpt(assessment, 240))
				}
				c, cerr := prc.PostPRComment(ctx, f, pr.Repo, pr.Number, comment)
				if cerr != nil {
					s.log.WarnContext(ctx, "post close comment on forge", "repo", pr.Repo, "number", pr.Number, "err", cerr)
					warnings = append(warnings, "could not post forge comment: "+cerr.Error())
				} else {
					res.Commented = true
					s.noteOwnComment(bg, pr.ID, c, 0, "", "")
				}
			}
		}
		if cl, ok := s.Forges.(prCloser); ok {
			if cerr := cl.ClosePR(ctx, f, pr.Repo, pr.Number); cerr != nil {
				s.log.WarnContext(ctx, "close pull request on forge", "repo", pr.Repo, "number", pr.Number, "err", cerr)
				warnings = append(warnings, "could not close on the forge (left open and disarmed): "+cerr.Error())
			} else {
				res.Closed = true
				recordedClosed := false
				if prc, ok := s.Forges.(ForgePRs); ok {
					if fresh, gerr := prc.GetPR(bg, f, pr.Repo, pr.Number); gerr == nil && fresh != nil && fresh.State == "closed" {
						if _, rerr := s.recordPR(bg, f, pr.Repo, fresh, false); rerr != nil {
							s.log.WarnContext(ctx, "record closed pull request", "repo", pr.Repo, "number", pr.Number, "err", rerr)
						} else {
							recordedClosed = true
						}
						s.applyLinkState(bg, fresh.URL, s.linkItem(bg, f, &ForgeItem{Number: fresh.Number, Title: fresh.Title, State: fresh.State, URL: fresh.URL, IsPR: true, Author: fresh.Author}))
					}
				}
				if !recordedClosed {
					now := s.nowMS()
					if werr := s.write(bg, SystemActor(), func(t *tx) error {
						if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET state = 'closed', closed_at = coalesce(closed_at, ?), updated_at = ? WHERE id = ? AND state IN ('open', 'draft')`,
							now, now, pr.ID); err != nil {
							return err
						}
						t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: "closed", Data: map[string]any{"pr_id": pr.ID}})
						return nil
					}); werr != nil {
						s.log.WarnContext(ctx, "mark closed pull request", "repo", pr.Repo, "number", pr.Number, "err", werr)
					}
					s.nudgeMergeWaiters(bg, pr)
					s.clearPRAuditDeferred(bg, pr.ID)
				}
			}
		} else {
			warnings = append(warnings, "this forge client can't close pull requests; left open and disarmed")
		}
	}

	s.nudgeLine(bg, pr)
	res.Warning = strings.Join(warnings, "; ")
	detail, err := s.GetPullRequest(ctx, actor, pr.ID)
	if err != nil {
		return nil, err
	}
	res.PR = detail
	return res, nil
}

// agentMayClosePR enforces the hard trust boundaries on agent PR closures:
// outside/fork/mirror PRs and PRs opened under a person_only forge login stay
// a person's call (WP-2987). Any project-internal PR opened under a shared,
// agent, or bot login is eligible for adversarial close review.
func (s *Service) agentMayClosePR(ctx context.Context, q queryer, f *Forge, pr *PullRequest) error {
	author := strings.TrimSpace(pr.forgeAuthor)
	switch {
	case pr.Outside,
		f.MirrorAccount != "" && (strings.EqualFold(author, f.MirrorAccount) || strings.EqualFold(strings.TrimSpace(pr.Author), f.MirrorAccount)),
		author != "" && pr.Author != "" && !strings.EqualFold(strings.TrimSpace(pr.Author), author),
		pr.headRepo != "" && !strings.EqualFold(pr.headRepo, pr.Repo):
		return kernel.Forbidden("this pull request comes from outside, a fork or a mirror, so a person closes it")
	}
	kind, personOnly, err := s.forgeAccountErr(ctx, q, f, cmp(author, pr.Author))
	if err != nil {
		return err
	}
	if kind == forgeLoginPerson && personOnly {
		return kernel.Forbidden("this pull request's forge login is a person's alone (no agent writes as it), so a person closes it")
	}
	return nil
}

// crossFamilyPRCloseAssessChain returns a cross-family LLM chain for assessing
// agent PR closures, preferring "review" and falling back to "task_safety",
// excluding the closing agent's own model family and any non-gateway model
// below the required strength bar.
func (s *Service) crossFamilyPRCloseAssessChain(ctx context.Context, closerModel string, requireFlagship bool) ([]ChainModel, error) {
	gwID := s.gatewayID(ctx)
	for _, task := range []string{"review", "task_safety"} {
		rawChain, err := s.taskChain(ctx, task)
		if err != nil {
			return nil, err
		}
		chain := make([]ChainModel, 0, len(rawChain))
		for _, m := range rawChain {
			isGateway := (gwID != 0 && m.ProviderID == gwID) || m.CLI == GatewayCLI
			if !isGateway && (m.CLI != "" || m.ProviderID == 0) {
				continue
			}
			if closerModel != "" && sameModelFamily(AgentModel{CLI: m.CLI, Model: m.Model}, closerModel) {
				continue
			}
			if !isGateway {
				if strength.IsFreeModel(m.Model) {
					continue
				}
				parsed := s.resolveStrengthAt(ctx, strength.Parse(m.Model, ""), time.Time{})
				if ok, _ := prcloseassess.AssessorMeetsStrength(parsed, requireFlagship); !ok {
					continue
				}
			}
			chain = append(chain, m)
		}
		if len(chain) > 0 {
			return chain, nil
		}
	}
	return nil, nil
}

func (s *Service) assessAgentPRClose(ctx context.Context, actor *Actor, pr *PullRequest, reason string, closer strength.Model, competent bool) (prcloseassess.Verdict, error) {
	requireFlagship := !competent
	filtered, err := s.crossFamilyPRCloseAssessChain(ctx, closer.Name, requireFlagship)
	if err != nil {
		return prcloseassess.Verdict{}, fmt.Errorf("failed to load PR close assessment chain: %s", kernel.Excerpt(err.Error(), 120))
	}
	if len(filtered) == 0 {
		return prcloseassess.Verdict{}, fmt.Errorf("no independent cross-family PR close assessor is configured")
	}

	var linkedIssues []string
	if rows, qerr := s.db.R.QueryContext(ctx, `SELECT DISTINCT p.key || '-' || i.number || ' [' || st.name || '] ' || i.title
		FROM external_links el
		JOIN issues i ON i.id = el.issue_id
		JOIN projects p ON p.id = i.project_id
		JOIN statuses st ON st.id = i.status_id
		WHERE el.kind = 'pull' AND (el.url = ? OR (el.repo = ? COLLATE NOCASE AND el.number = ?))
		ORDER BY 1`, pr.URL, pr.Repo, pr.Number); qerr == nil {
		for rows.Next() {
			var line string
			if rows.Scan(&line) == nil {
				linkedIssues = append(linkedIssues, line)
			}
		}
		_ = rows.Close()
	}
	openComments := 0
	if list, cerr := s.reviewComments(ctx, s.db.R, pr.ID); cerr == nil {
		for _, rc := range list {
			if !rc.Dealt {
				openComments++
			}
		}
	}

	ac := prcloseassess.Context{
		Repo:               pr.Repo,
		Number:             pr.Number,
		Title:              pr.Title,
		State:              pr.State,
		HeadRef:            pr.HeadRef,
		BaseRef:            pr.BaseRef,
		Author:             cmp(pr.forgeAuthor, pr.Author),
		CIState:            pr.CIState,
		LinkedIssues:       linkedIssues,
		OpenCommentCount:   openComments,
		CloserAgent:        actor.AgentName(),
		CloserModel:        closer.Name,
		CloserEffort:       closer.Effort,
		MeetsCompetenceBar: competent,
		CloseReason:        reason,
	}
	prompt := prcloseassess.BuildPrompt(ac)
	weakestBar := trustedAuditBar
	if requireFlagship {
		weakestBar = "gemini-4-neon"
	}
	callCtx := withGatewayExclude(
		withGatewayRouting(aiContext(ctx, "pr_close_assess"), &gatewayRouting{
			prefix:  fmt.Sprintf("wp-pr-close-%d", pr.ID),
			paid:    "allowed",
			weakest: weakestBar,
		}),
		rejectionGatewayExclude(closer.Name),
	)

	var ans prcloseassess.Answer
	used, _, err := s.runChain(callCtx, filtered, prcloseassess.SystemPrompt, prompt, prCloseAssessSchema, &ans, prCloseAssessTimeout)
	if err != nil {
		return prcloseassess.Verdict{}, fmt.Errorf("independent PR close assessment unavailable: %s", kernel.Excerpt(err.Error(), 160))
	}
	if closer.Name != "" && sameModelFamily(AgentModel{CLI: used.CLI, Model: used.Model}, closer.Name) {
		return prcloseassess.Verdict{AssessorModel: used.Model}, fmt.Errorf("assessor answered from the closing agent's own model family (%s)", used.Model)
	}
	assessorStrength := s.resolveStrengthAt(ctx, strength.Parse(used.Model, ""), time.Time{})
	if ok, why := prcloseassess.AssessorMeetsStrength(assessorStrength, requireFlagship); !ok {
		return prcloseassess.Verdict{AssessorModel: used.Model}, fmt.Errorf("%s", why)
	}
	verdict := ans.Settle(used.Model)
	if !verdict.Approved {
		return verdict, nil
	}
	s.log.InfoContext(ctx, "agent PR close approved by independent assessor",
		"repo", pr.Repo, "number", pr.Number, "closer", closer.String(), "assessor", used.Model)
	return verdict, nil
}

// filePRCloseRequest files a Waypoint question Request when an agent's
// proposed PR closure is declined by the independent assessor or cannot be
// assessed automatically, leaving the PR open for a person to decide (WP-2987).
func (s *Service) filePRCloseRequest(ctx context.Context, actor *Actor, projectID int64, pr *PullRequest, reason string, closer strength.Model, competent bool, assessorModel, objection string) (reqCode, warn string) {
	var projKey string
	if err := s.db.R.QueryRowContext(ctx, `SELECT key FROM projects WHERE id = ?`, projectID).Scan(&projKey); err != nil {
		return "", "PR was not closed, and filing a human review request failed: could not look up project"
	}
	var issueKey string
	_ = s.db.R.QueryRowContext(ctx, `SELECT p.key || '-' || i.number
		FROM external_links el
		JOIN issues i ON i.id = el.issue_id
		JOIN projects p ON p.id = i.project_id
		WHERE el.kind = 'pull' AND (el.url = ? OR (el.repo = ? COLLATE NOCASE AND el.number = ?))
		ORDER BY el.id LIMIT 1`, pr.URL, pr.Repo, pr.Number).Scan(&issueKey)

	closerDesc := cmp(closer.String(), cmp(actor.AgentName(), "agent"))
	if !competent {
		closerDesc += " (below sonnet 5.5 medium floor)"
	}
	var body strings.Builder
	fmt.Fprintf(&body, "Agent **%s** proposed closing %s#%d (%s) without merging.\n\n", closerDesc, pr.Repo, pr.Number, pr.URL)
	fmt.Fprintf(&body, "**Proposed reason:**\n%s\n\n", reason)
	if assessorModel != "" {
		fmt.Fprintf(&body, "**Independent assessor (%s) did not approve automatic closure:**\n%s\n\n", assessorModel, objection)
	} else {
		fmt.Fprintf(&body, "**Automatic closure was held for a person:**\n%s\n\n", objection)
	}
	body.WriteString("The pull request was left open. Close it if you agree, or dismiss this request to keep it open.")

	reqActor := SystemActor()
	if actor != nil && actor.User != nil {
		reqActor = &Actor{
			User:        actor.User,
			Agent:       actor.Agent,
			Session:     actor.Session,
			RunnerJob:   actor.RunnerJob,
			Permissions: PermissionSet{PermRequestsCreate: true, PermRequestsRead: true},
		}
	}
	r, _, err := s.CreateRequest(ctx, reqActor, RequestInput{
		Kind:    "question",
		Project: projKey,
		Issue:   issueKey,
		Title:   fmt.Sprintf("Close %s#%d without merging?", pr.Repo, pr.Number),
		Body:    body.String(),
		Questions: []Question{{
			Question: fmt.Sprintf("Should %s#%d be closed without merging?", pr.Repo, pr.Number),
			Choices: []Choice{
				{Label: "Close pull request"},
				{Label: "Keep pull request open"},
			},
		}},
		Followup: "never",
		ClosesWhen: []WatchInput{{
			Kind:   WatchPRMerged,
			Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number),
		}},
		Source: requestAuto,
	})
	if err != nil {
		s.log.WarnContext(ctx, "file PR close review request", "repo", pr.Repo, "number", pr.Number, "err", err)
		return "", "PR was not closed, and filing a human review request failed: " + err.Error()
	}
	return r.Ref, ""
}
