package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
	// prCloseAssessBudget bounds the whole chain, fallbacks included, inside
	// the CLI's deadline for wp pr close.
	prCloseAssessBudget   = 3 * time.Minute
	minAgentCloseReason   = 15
	closedBotRunPrefix    = "Closed: "
	prCloseChoiceApprove  = "Close pull request"
	prCloseChoiceKeepOpen = "Keep pull request open"
	// prCloseFlagshipBar is the Tier-3 flagship gateway bar used when
	// escalating a weaker/unranked agent's PR close to a flagship cross-family
	// assessor (#7228.29).
	prCloseFlagshipBar = strongVerifierBar
)

// ClosePRInput is what wp pr close takes (WP-2987).
type ClosePRInput struct {
	// Reason explains why the pull request is being closed. Required for
	// agents (at least 15 characters) and posted as a comment on the forge.
	Reason string `json:"reason"`
	// ExpectedHeadSHA, when non-empty, requires the pull request's current head
	// (locally and on the forge) to still match before closing (#7228.3).
	ExpectedHeadSHA string `json:"expected_head_sha,omitempty"`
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
	RequestExisting bool      `json:"request_existing,omitempty"`
	Warning         string    `json:"warning,omitempty"`
}

// ClosePullRequest closes a pull request without merging it (WP-2987).
//
// People with project editor rights close any visible pull request directly
// (with an optional reason comment). Coding agents must supply a concrete
// reason and pass an independent cross-family adversarial assessment before
// the pull request is closed:
//   - Outside, fork, mirror-account, and person-only-login pull requests stay
//     a person's call.
//   - If a person already answered "Keep pull request open" (or dismissed a
//     close Request) on the current PR head, agent retries are refused.
//   - Competent agents (>= sonnet 5.5 medium) are reviewed by an independent
//     cross-family assessor at or above sonnet 5.5; weaker/unranked agents
//     require an independent flagship+ cross-family assessor.
//   - If the assessor agrees, Waypoint re-checks state and head SHA under a
//     per-PR close lock, closes the pull request on the forge FIRST (returning
//     an error with zero local side effects if the forge rejects or fails),
//     then commits DB closure, disarms auto-merge, stops babysitting
//     (preserving stopped_by_agent for agents), cancels automatic PR audits
//     and bot runs, and posts the close reason comment.
//   - If the assessor disagrees or is unavailable, the pull request stays open,
//     a pr.close.held audit entry is recorded, and Waypoint files a durable
//     Request linked via pr_close_requests so selecting "Close pull request"
//     executes the close automatically (if the assessed head hasn't moved).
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

	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return nil, err
	}
	if f.token == "" {
		return nil, invalid("the forge has no API token; add one in Admin → Forges")
	}
	cl, ok := s.Forges.(prCloser)
	if !ok {
		return nil, invalid("this forge client can't close pull requests")
	}

	reason := strings.TrimSpace(excerpt(in.Reason, 1000))
	expectedHead := strings.TrimSpace(in.ExpectedHeadSHA)
	if expectedHead != "" && pr.HeadSHA != "" && !sameSHA(pr.HeadSHA, expectedHead) {
		return nil, invalid("pull request head moved from %s to %s; re-evaluate before closing", short(expectedHead), short(pr.HeadSHA))
	}
	assessedHead := pr.HeadSHA
	asAgent := isPRGateAgent(actor)
	var assessorModel, assessment string
	var closerModel strength.Model

	if asAgent {
		if utf8.RuneCountInString(reason) < minAgentCloseReason {
			return nil, invalid("closing a pull request as an agent requires a concrete reason (-m, at least %d characters)", minAgentCloseReason)
		}
		if err := s.agentMayClosePR(ctx, s.db.R, f, pr); err != nil {
			return nil, err
		}
		// Enforce prior close-review state on this PR head (#7134.5, #7228.6):
		// a person's "Keep pull request open" / dismissal, or an agent's
		// withdrawn/expired close Request, blocks reworded agent retries on the
		// same head; an already-open close Request avoids duplicate filings.
		if priorCode, priorDec, derr := s.priorPRCloseRequest(ctx, pr.ID, pr.HeadSHA); derr != nil {
			return nil, derr
		} else if priorDec == "keep_open" {
			return nil, invalid("a person already decided to keep %s#%d open at head %s (%s); push new commits or have a person close it", pr.Repo, pr.Number, short(pr.HeadSHA), priorCode)
		} else if priorDec == "withdrawn" {
			return nil, invalid("a prior close review for %s#%d at head %s (%s) was withdrawn or expired without approval; push new commits or have a person close it", pr.Repo, pr.Number, short(pr.HeadSHA), priorCode)
		} else if priorDec == "open" {
			detail, derr := s.GetPullRequest(ctx, actor, pr.ID)
			if derr != nil {
				return nil, derr
			}
			return &ClosePRResult{
				PR:              detail,
				Closed:          false,
				Assessment:      fmt.Sprintf("A close review request (%s) is already open for %s#%d at head %s.", priorCode, pr.Repo, pr.Number, short(pr.HeadSHA)),
				RequestCode:     priorCode,
				RequestExisting: true,
			}, nil
		}

		closerModel, err = s.actorPRModel(ctx, s.db.R, actor)
		if err != nil {
			return nil, err
		}
		competent, _ := checkPRAgentCompetence(closerModel)

		// Run independent cross-family adversarial assessment outside any write tx.
		verdict, assessErr := s.assessAgentPRClose(ctx, actor, f, pr, reason, closerModel, competent)
		assessorModel = verdict.AssessorModel
		assessment = verdict.Assessment
		if assessErr != nil || !verdict.Approved {
			why := assessment
			if why == "" && assessErr != nil {
				why = kernel.Excerpt(assessErr.Error(), 300)
			}
			if assessErr != nil {
				s.log.WarnContext(ctx, "agent PR close assessor unavailable or refused chain",
					"repo", pr.Repo, "number", pr.Number, "closer", closerModel.String(), "agent", actor.AgentName(), "err", assessErr)
			} else {
				s.log.InfoContext(ctx, "agent PR close declined by independent assessor",
					"repo", pr.Repo, "number", pr.Number, "closer", closerModel.String(), "assessor", assessorModel, "assessment", why)
			}
			// Serialize declining close-Request filing per PR so concurrent
			// declining calls do not create duplicate Requests, and re-check
			// whether a person decided keep_open while assessment was in flight
			// (#7260.6).
			unlockClose := forgeLocks.lock(fmt.Sprintf("close:%d", pr.ID))
			if priorCode, priorDec, derr := s.priorPRCloseRequest(ctx, pr.ID, pr.HeadSHA); derr != nil {
				unlockClose()
				return nil, derr
			} else if priorDec == "keep_open" {
				unlockClose()
				return nil, invalid("a person already decided to keep %s#%d open at head %s (%s); push new commits or have a person close it", pr.Repo, pr.Number, short(pr.HeadSHA), priorCode)
			} else if priorDec == "withdrawn" {
				unlockClose()
				return nil, invalid("a prior close review for %s#%d at head %s (%s) was withdrawn or expired without approval; push new commits or have a person close it", pr.Repo, pr.Number, short(pr.HeadSHA), priorCode)
			} else if priorDec == "open" {
				unlockClose()
				detail, derr := s.GetPullRequest(ctx, actor, pr.ID)
				if derr != nil {
					return nil, derr
				}
				return &ClosePRResult{
					PR:              detail,
					Closed:          false,
					AssessorModel:   assessorModel,
					Assessment:      fmt.Sprintf("A close review request (%s) is already open for %s#%d at head %s.", priorCode, pr.Repo, pr.Number, short(pr.HeadSHA)),
					RequestCode:     priorCode,
					RequestExisting: true,
				}, nil
			}
			reqCode, reqWarn := s.filePRCloseRequest(ctx, actor, projectID, pr, reason, closerModel, competent, assessorModel, why)
			// Always persist an audit record even if CreateRequest failed (#7134.11, #7134.16, #7134.17).
			heldDetail := fmt.Sprintf("held close of “%s” by %s (assessor=%s, request=%s): %s",
				excerpt(pr.Title, 100),
				cmp(closerModel.String(), cmp(actor.AgentName(), "unknown")),
				cmp(assessorModel, "unavailable"),
				cmp(reqCode, "failed"),
				excerpt(why, 200))
			if reqWarn != "" {
				heldDetail += " [" + excerpt(reqWarn, 140) + "]"
			}
			s.audit(ctx, actor, AuditEntry{
				Action:     "pr.close.held",
				Category:   AuditControl,
				ProjectID:  projectID,
				TargetType: "pr",
				TargetID:   pr.ID,
				Target:     fmt.Sprintf("%s#%d", pr.Repo, pr.Number),
				URL:        pr.URL,
				Detail:     heldDetail,
				About:      actor.AgentName(),
			})
			unlockClose()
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

	// Serialize concurrent ClosePullRequest calls per PR (#7228.24) and
	// re-verify state and head SHA right before closing on the forge so commits
	// pushed during the assessment window or after a close Request are never
	// closed under an outdated review (#7228.3, #7228.5).
	unlockClose := forgeLocks.lock(fmt.Sprintf("close:%d", pr.ID))
	curCheck, err := s.prByID(ctx, s.db.R, pr.ID)
	if err != nil {
		unlockClose()
		return nil, err
	}
	if curCheck.State == "merged" {
		unlockClose()
		return nil, invalid("this pull request is already merged")
	}
	if curCheck.State == "closed" {
		unlockClose()
		return nil, invalid("this pull request is already closed")
	}
	wantHead := cmp(expectedHead, assessedHead)
	if asAgent {
		// Re-check prior close-review decisions under the close lock so a
		// keep_open decision made while assessment was in flight blocks closure
		// (#7260.6).
		if priorCode, priorDec, derr := s.priorPRCloseRequest(ctx, pr.ID, cmp(wantHead, curCheck.HeadSHA)); derr != nil {
			unlockClose()
			return nil, derr
		} else if priorDec == "keep_open" {
			unlockClose()
			return nil, invalid("a person already decided to keep %s#%d open at head %s (%s); push new commits or have a person close it", pr.Repo, pr.Number, short(cmp(wantHead, curCheck.HeadSHA)), priorCode)
		} else if priorDec == "withdrawn" {
			unlockClose()
			return nil, invalid("a prior close review for %s#%d at head %s (%s) was withdrawn or expired without approval; push new commits or have a person close it", pr.Repo, pr.Number, short(cmp(wantHead, curCheck.HeadSHA)), priorCode)
		}
	}
	if (asAgent || expectedHead != "") && wantHead != "" {
		if curCheck.HeadSHA != "" && !sameSHA(curCheck.HeadSHA, wantHead) {
			unlockClose()
			return nil, invalid("pull request head moved from %s to %s; re-evaluate before closing", short(wantHead), short(curCheck.HeadSHA))
		}
		if prc, ok := s.Forges.(ForgePRs); ok {
			fctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			fp, gerr := prc.GetPR(fctx, f, pr.Repo, pr.Number)
			cancel()
			if gerr != nil || fp == nil || fp.HeadSHA == "" {
				unlockClose()
				return nil, fmt.Errorf("verify %s#%d head on the forge before closing: %w", pr.Repo, pr.Number, cmpErr(gerr, errors.New("forge did not return pull request head")))
			}
			if !sameSHA(fp.HeadSHA, wantHead) {
				unlockClose()
				return nil, invalid("pull request head moved from %s to %s on the forge; re-evaluate before closing", short(wantHead), short(fp.HeadSHA))
			}
		}
	}

	// Close on the forge FIRST so a forge failure (5xx, permissions, network)
	// leaves local state, arming, babysitting, review-comment holds, comments,
	// and audit_log completely untouched (#7134.2, #7134.13).
	if err := cl.ClosePR(ctx, f, pr.Repo, pr.Number); err != nil {
		unlockClose()
		return nil, fmt.Errorf("close %s#%d on the forge: %w", pr.Repo, pr.Number, err)
	}

	res := &ClosePRResult{
		Closed:        true,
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
		res.Disarmed = cur.ArmedAt != nil
		hasAutoLabel := slices.ContainsFunc(cur.Labels, func(l string) bool { return strings.EqualFold(l, automergeLabel) })
		now := s.nowMS()
		if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET
			state = 'closed', closed_at = coalesce(closed_at, ?), updated_at = ?,
			armed_at = NULL, armed_by = NULL, armed_agent = '', armed_style = '', armed_note = '',
			armed_label = CASE WHEN armed_label = 1 OR ? THEN 2 ELSE armed_label END,
			arm_declined = 1, merge_wake_at = NULL, merge_retry_n = 0, queued_at = NULL,
			wip_auto = 0, ready_cand = 0
			WHERE id = ?`, now, now, hasAutoLabel, pr.ID); err != nil {
			return err
		}
		cancelledRuns = cancelledRuns[:0]
		runNote := closedBotRunPrefix + cmp(excerpt(reason, 200), "closed via Waypoint")
		rrows, rerr := t.QueryContext(ctx, `UPDATE bot_runs
			SET status = 'cancelled', summary = ?, error = '', finished_at = ?, dropped_files = 0, diff_cut = 0
			WHERE pr_id = ? AND status IN ('queued', 'running')
			RETURNING id, project_id, kind`, runNote, now, pr.ID)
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
		// Its history gets the close; closing fires no bot events.
		if err := s.noteLocalPRChange(ctx, t, cur, nil); err != nil {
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
		unlockClose()
		s.reconcilePRFromForgeAsync(ctx, f, pr.Repo, pr.Number, "close", err, nil)
		return nil, err
	}
	unlockClose()

	bg := context.WithoutCancel(ctx)
	who := actorName(actor)

	// Stop active or gave-up babysitting, preserving stopped_by_agent=asAgent
	// so reopening an agent-closed PR cannot drop its review-comment hold (#7134.12).
	if b, berr := s.latestBabysit(ctx, s.db.R, pr.ID); berr == nil && b != nil && (b.Active || b.State == BabysitGaveUp) {
		if b.JobID != 0 {
			s.cancelStepJob(bg, b.JobID, fmt.Sprintf("Pull request #%d was closed (%s).", pr.Number, who))
		}
		s.settleHandoffs(bg, b, pr, handoffCleared)
		if err := s.endBabysitWithStopper(bg, b, pr, BabysitStopped, "closed by "+who, asAgent); err != nil {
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

	// Post forge comment and sync closed link state (best-effort after close).
	var warnings []string
	if prc, ok := s.Forges.(ForgePRs); ok {
		if reason != "" {
			comment := "Closing pull request.\n\n" + reason
			if asAgent && assessorModel != "" {
				comment += fmt.Sprintf("\n\n*(Independent close review by %s: %s)*", assessorModel, excerpt(assessment, 240))
			}
			c, cerr := prc.PostPRComment(bg, f, pr.Repo, pr.Number, comment)
			if cerr != nil {
				s.log.WarnContext(bg, "post close comment on forge", "repo", pr.Repo, "number", pr.Number, "err", cerr)
				warnings = append(warnings, "closed on forge, but could not post forge comment: "+cerr.Error())
			} else {
				res.Commented = true
				s.noteOwnComment(bg, pr.ID, c, 0, "", "")
			}
		}
		if fresh, gerr := prc.GetPR(bg, f, pr.Repo, pr.Number); gerr == nil && fresh != nil && fresh.State == "closed" {
			// The forge's close takes no head, so a push can land between the
			// check above and the close.
			if asAgent && wantHead != "" && fresh.HeadSHA != "" && !sameSHA(fresh.HeadSHA, wantHead) {
				moved := fmt.Sprintf("its head moved from %s to %s while it was being closed, so the new commits were not reviewed: reopen it on the forge if they matter", short(wantHead), short(fresh.HeadSHA))
				warnings = append(warnings, moved)
				s.audit(bg, actor, AuditEntry{Action: "pr.close.head_moved", Category: AuditControl, ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
					Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL, Detail: moved, About: actor.AgentName()})
			}
			if _, rerr := s.recordPR(bg, f, pr.Repo, fresh, false); rerr != nil {
				s.log.WarnContext(bg, "record closed pull request", "repo", pr.Repo, "number", pr.Number, "err", rerr)
			}
			s.applyLinkState(bg, fresh.URL, s.linkItem(bg, f, &ForgeItem{Number: fresh.Number, Title: fresh.Title, State: fresh.State, URL: fresh.URL, IsPR: true, Author: fresh.Author}))
		}
	}

	s.nudgeMergeWaiters(bg, pr)
	s.clearPRAuditDeferred(bg, pr.ID)
	s.nudgeLine(bg, pr)
	s.closeOpenPRCloseRequests(bg, pr.ID, fmt.Sprintf("Closed automatically: pull request %s#%d was closed without merging, so this close review request is moot.", pr.Repo, pr.Number))
	res.Warning = strings.Join(warnings, "; ")
	detail, err := s.GetPullRequest(ctx, actor, pr.ID)
	if err != nil {
		return nil, err
	}
	res.PR = detail
	return res, nil
}

// priorPRCloseRequest checks whether prID already has a human "keep_open"
// decision, a withdrawn/expired prior close Request, or an open close-review
// Request for headSHA (#7134.5, #7228.6).
func (s *Service) priorPRCloseRequest(ctx context.Context, prID int64, headSHA string) (ref, decision string, err error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT r.number, coalesce(p.key, ''), r.state, pcr.decision
		FROM pr_close_requests pcr
		JOIN requests r ON r.id = pcr.request_id
		LEFT JOIN projects p ON p.id = r.project_id
		WHERE pcr.pr_id = ? AND pcr.head_sha = ?
		ORDER BY pcr.request_id DESC`, prID, headSHA)
	if err != nil {
		return "", "", err
	}
	defer rows.Close()
	var openRef, withdrawnRef string
	for rows.Next() {
		var num int
		var pkey, rstate, dec string
		if err := rows.Scan(&num, &pkey, &rstate, &dec); err != nil {
			return "", "", err
		}
		// closeOpenPRCloseRequests dismissed it because the pull request
		// ended: nobody decided to keep it open.
		if dec == "pr_closed" {
			continue
		}
		code := requestRef(pkey, num)
		if dec == "keep_open" || rstate == RequestDismissed || rstate == RequestDenied {
			return code, "keep_open", nil
		}
		if rstate == RequestOpen && openRef == "" {
			openRef = code
		}
		if (rstate == RequestWithdrawn || rstate == RequestExpired) && withdrawnRef == "" {
			withdrawnRef = code
		}
	}
	if err := rows.Err(); err != nil {
		return "", "", err
	}
	if openRef != "" {
		return openRef, "open", nil
	}
	if withdrawnRef != "" {
		return withdrawnRef, "withdrawn", nil
	}
	return "", "", nil
}

// recordPRCloseRequestFailure records why an approved PR close Request could
// not execute (stale head, forge error, missing/disabled decider, etc.) on the
// Request's error column, pr_close_requests.decision, and audit_log (#7228.3,
// #7228.4, #7228.11, #7228.30).
func (s *Service) recordPRCloseRequestFailure(ctx context.Context, actor *Actor, reqID, prID int64, decision, msg string) {
	msg = excerpt(strings.TrimSpace(msg), 500)
	now := s.nowMS()
	if _, err := s.db.W.ExecContext(ctx, `UPDATE pr_close_requests SET decision = ?, decided_at = ? WHERE request_id = ?`, decision, now, reqID); err != nil {
		s.log.WarnContext(ctx, "record pr_close_requests failure decision", "request", reqID, "decision", decision, "err", err)
	}
	if _, err := s.db.W.ExecContext(ctx, `UPDATE requests SET error = ?, updated_at = ? WHERE id = ?`, msg, now, reqID); err != nil {
		s.log.WarnContext(ctx, "record PR close failure on request", "request", reqID, "err", err)
	}
	var pid int64
	var target, url string
	pr, perr := s.prByID(ctx, s.db.R, prID)
	if perr != nil {
		if readFault(perr) {
			s.log.WarnContext(ctx, "read PR for close failure audit", "request", reqID, "pr", prID, "err", perr)
		}
	} else if pr != nil {
		var aerr error
		pid, aerr = s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo)
		if aerr != nil && readFault(aerr) {
			s.log.WarnContext(ctx, "read project for close failure audit", "request", reqID, "pr", prID, "err", aerr)
		}
		target, url = fmt.Sprintf("%s#%d", pr.Repo, pr.Number), pr.URL
	}
	auditActor := actor
	if auditActor == nil {
		auditActor = SystemActor()
	}
	s.audit(ctx, auditActor, AuditEntry{
		Action:     "pr.close.failed",
		Category:   AuditControl,
		ProjectID:  pid,
		TargetType: "pr",
		TargetID:   prID,
		Target:     target,
		URL:        url,
		Detail:     fmt.Sprintf("approved close request #%d failed (%s): %s", reqID, decision, msg),
	})
}

// onPRCloseRequestAnswered handles EvRequestUpdated for Requests filed by
// filePRCloseRequest (#7134.5): explicitly selecting the "Close pull request"
// choice executes the close as the deciding person if the assessed head hasn't
// moved (#7228.2, #7228.3); free-text answers without selecting the approve
// choice, selecting "Keep pull request open", or dismissing/denying record
// keep_open to prevent agent retry loops on that head.
func (s *Service) onPRCloseRequestAnswered(ctx context.Context, actor *Actor, e *Event) {
	if e == nil || e.Kind != EvRequestUpdated {
		return
	}
	reqID, _ := e.Data["request"].(int64)
	if reqID == 0 {
		return
	}
	state, _ := e.Data["state"].(string)
	if state != RequestAnswered && state != RequestDismissed && state != RequestDenied {
		return
	}
	var prID int64
	var headSHA, reason, prevDec, rawPayload string
	var decidedBy sql.NullInt64
	err := s.db.R.QueryRowContext(ctx, `SELECT pcr.pr_id, pcr.head_sha, pcr.reason, pcr.decision, coalesce(r.payload, ''), r.decided_by
		FROM pr_close_requests pcr
		JOIN requests r ON r.id = pcr.request_id
		WHERE pcr.request_id = ?`, reqID).Scan(&prID, &headSHA, &reason, &prevDec, &rawPayload, &decidedBy)
	if errors.Is(err, sql.ErrNoRows) || prevDec != "" {
		return
	}
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read pr_close_requests on request update", "request", reqID, "err", err)
		}
		return
	}

	// Only explicit selection of the "Close pull request" choice approves;
	// free-text answers such as "Do not Close pull request" fail closed (#7228.2).
	var pay requestPayload
	_ = json.Unmarshal([]byte(rawPayload), &pay)
	approve := state == RequestAnswered &&
		len(pay.Answers) == 1 &&
		len(pay.Answers[0].Choices) == 1 &&
		pay.Answers[0].Choices[0] == prCloseChoiceApprove

	var personActor *Actor
	if approve {
		if actor != nil && actor.User != nil && !isPRGateAgent(actor) {
			personActor = &Actor{User: actor.User}
		} else if decidedBy.Valid && decidedBy.Int64 != 0 {
			if u, uerr := s.userByID(ctx, s.db.R, decidedBy.Int64); uerr == nil && u != nil && !u.Disabled {
				personActor = &Actor{User: u}
			}
		}
		if personActor == nil {
			msg := "cannot execute approved close: deciding person could not be resolved or is disabled"
			s.log.WarnContext(ctx, msg, "request", reqID, "pr", prID)
			s.recordPRCloseRequestFailure(ctx, SystemActor(), reqID, prID, "close_failed", msg)
			return
		}
	}

	decision := "keep_open"
	if approve {
		decision = "close"
	}
	if _, err := s.db.W.ExecContext(ctx, `UPDATE pr_close_requests SET decision = ?, decided_at = ? WHERE request_id = ? AND decision = ''`, decision, s.nowMS(), reqID); err != nil {
		s.log.WarnContext(ctx, "record pr_close_requests decision", "request", reqID, "decision", decision, "err", err)
		if approve {
			s.recordPRCloseRequestFailure(ctx, personActor, reqID, prID, "close_failed", "failed to record close decision: "+err.Error())
		}
		return
	}
	if !approve {
		return
	}

	bg := withoutLineLocks(context.WithoutCancel(ctx))
	s.goBG(func() {
		closeReason := reason
		if closeReason == "" {
			closeReason = "Approved via Waypoint close review request."
		}
		if _, cerr := s.ClosePullRequest(bg, personActor, prID, ClosePRInput{
			Reason:          closeReason,
			ExpectedHeadSHA: headSHA,
		}); cerr != nil {
			failDec := "close_failed"
			if strings.Contains(cerr.Error(), "head moved") {
				failDec = "stale"
			}
			s.log.WarnContext(bg, "close pull request after person approved close request", "request", reqID, "pr", prID, "decision", failDec, "err", cerr)
			s.recordPRCloseRequestFailure(bg, personActor, reqID, prID, failDec, cerr.Error())
		}
	})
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
func (s *Service) crossFamilyPRCloseAssessChain(ctx context.Context, excludeIdentity string, requireFlagship bool) ([]ChainModel, error) {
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
			if sameModelFamily(AgentModel{CLI: m.CLI, Model: m.Model}, excludeIdentity) {
				continue
			}
			if !isGateway && strength.IsFreeModel(m.Model) {
				continue
			}
			parsed := s.resolveStrengthAt(ctx, strength.Parse(m.Model, ""), time.Time{})
			// Filter both non-gateway models and concrete ranked gateway models
			// so a weak concrete model ahead of a strong fallback falls through
			// instead of failing closed after answering (#7260.8). Gateway route
			// names (parsed.Known() == false) pass through with weakestBar.
			if !isGateway || parsed.Known() {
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

func (s *Service) assessAgentPRClose(ctx context.Context, actor *Actor, f *Forge, pr *PullRequest, reason string, closer strength.Model, competent bool) (prcloseassess.Verdict, error) {
	// Always determine the closing agent's family for cross-family exclusion,
	// even when session model observation is empty (falling back to TokenAgent
	// or AgentName). Fail closed if no family identity can be determined (#7134.8).
	excludeIdentity := cmp(closer.Name, cmp(actor.TokenAgent, actor.AgentName()))
	if excludeIdentity == "" || excludeIdentity == "mcp" || excludeIdentity == "agent" {
		return prcloseassess.Verdict{}, fmt.Errorf("cannot verify cross-family independence: closing agent's model family is unknown")
	}

	requireFlagship := !competent
	filtered, err := s.crossFamilyPRCloseAssessChain(ctx, excludeIdentity, requireFlagship)
	if err != nil {
		return prcloseassess.Verdict{}, fmt.Errorf("failed to load PR close assessment chain: %s", kernel.Excerpt(err.Error(), 120))
	}
	if len(filtered) == 0 {
		return prcloseassess.Verdict{}, fmt.Errorf("no independent cross-family PR close assessor is configured")
	}

	linkedIssues := s.visibleLinkedIssuesForPR(ctx, actor, pr, 25)

	openComments := 0
	var commentsUnavailable bool
	var commentLines []string
	if list, cerr := s.reviewComments(ctx, s.db.R, pr.ID); cerr != nil {
		commentsUnavailable = true
		s.log.WarnContext(ctx, "read review comments for PR close assessment", "repo", pr.Repo, "number", pr.Number, "err", cerr)
	} else {
		for _, rc := range list {
			if rc.Dealt {
				continue
			}
			openComments++
			if len(commentLines) < 10 {
				loc := ""
				if rc.Path != "" {
					loc = " (" + rc.Path
					if rc.Line > 0 {
						loc += fmt.Sprintf(":%d", rc.Line)
					}
					loc += ")"
				}
				commentLines = append(commentLines, fmt.Sprintf("- %s by %s%s: %s", rc.Ref, cmp(rc.Author, "reviewer"), loc, excerpt(oneLine(rc.Body), 180)))
			}
		}
	}

	// Best-effort fetch of PR body and diff excerpt so the assessor can verify
	// claims against the PR's actual contents (#7134.7). Explicitly flag read
	// failures so the assessor never treats missing evidence as empty (#7228.16).
	var prBody, diffExcerpt string
	var bodyUnavailable, diffUnavailable bool
	if prc, ok := s.Forges.(ForgePRs); ok && f != nil {
		fctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		fp, gerr := prc.GetPR(fctx, f, pr.Repo, pr.Number)
		if gerr != nil || fp == nil {
			bodyUnavailable, diffUnavailable = true, true
			s.log.WarnContext(ctx, "read PR details for close assessment", "repo", pr.Repo, "number", pr.Number, "err", gerr)
		} else {
			prBody = strings.TrimSpace(fp.Body)
			if diff, derr := prc.PRDiff(fctx, f, pr.Repo, fp); derr != nil {
				diffUnavailable = true
				s.log.WarnContext(ctx, "read PR diff for close assessment", "repo", pr.Repo, "number", pr.Number, "err", derr)
			} else {
				diffExcerpt = kernel.ClipRunes(strings.TrimSpace(diff), 4000)
			}
		}
		cancel()
	}

	ac := prcloseassess.Context{
		Repo:                pr.Repo,
		Number:              pr.Number,
		Title:               pr.Title,
		Body:                prBody,
		BodyUnavailable:     bodyUnavailable,
		DiffExcerpt:         diffExcerpt,
		DiffUnavailable:     diffUnavailable,
		State:               pr.State,
		HeadRef:             pr.HeadRef,
		BaseRef:             pr.BaseRef,
		Author:              cmp(pr.forgeAuthor, pr.Author),
		CIState:             pr.CIState,
		LinkedIssues:        linkedIssues,
		OpenCommentCount:    openComments,
		CommentsUnavailable: commentsUnavailable,
		OpenComments:        commentLines,
		CloserAgent:         actor.AgentName(),
		CloserModel:         closer.Name,
		CloserEffort:        closer.Effort,
		MeetsCompetenceBar:  competent,
		CloseReason:         reason,
	}
	prompt := prcloseassess.BuildPrompt(ac)
	weakestBar := trustedAuditBar
	if requireFlagship {
		weakestBar = prCloseFlagshipBar
	}
	// safetyFloor + perRequestExclude (#7260.1): weakest here is a hard close
	// floor and the per-request family exclude can make the constraint set
	// unsatisfiable without indicating global gateway exhaustion — never park
	// the shared review,free gateway route for it.
	callCtx := withGatewayExclude(
		withGatewayRouting(aiContext(ctx, "pr_close_assess"), &gatewayRouting{
			prefix:            fmt.Sprintf("wp-pr-close-%d", pr.ID),
			paid:              "allowed",
			weakest:           weakestBar,
			safetyFloor:       true,
			perRequestExclude: true,
		}),
		rejectionGatewayExclude(excludeIdentity),
	)

	var ans prcloseassess.Answer
	callCtx, cancelCall := context.WithTimeout(callCtx, prCloseAssessBudget)
	defer cancelCall()
	used, _, err := s.runChain(callCtx, filtered, prcloseassess.SystemPrompt, prompt, prCloseAssessSchema, &ans, prCloseAssessTimeout)
	if err != nil {
		return prcloseassess.Verdict{}, fmt.Errorf("independent PR close assessment unavailable: %s", kernel.Excerpt(err.Error(), 160))
	}
	if sameModelFamily(AgentModel{CLI: used.CLI, Model: used.Model}, excludeIdentity) {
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
	reqActor := SystemActor()
	if actor != nil && actor.User != nil {
		reqActor = &Actor{
			User:        actor.User,
			Agent:       actor.Agent,
			Session:     actor.Session,
			RunnerJob:   actor.RunnerJob,
			Scope:       actor.Scope,
			Permissions: PermissionSet{PermRequestsCreate: true, PermRequestsRead: true},
		}
	}
	// Only attach a linked issue that is non-draft, forge-scoped, and visible
	// to reqActor so CreateRequest never fails with ErrNotFound or leaks
	// private/draft issues (#7260.3).
	issueKey := s.firstVisibleLinkedIssueKeyForPR(ctx, reqActor, pr)

	closerDesc := cmp(closer.String(), cmp(actor.AgentName(), "agent"))
	if !competent {
		closerDesc += " (below sonnet 5.5 medium floor)"
	}
	var body strings.Builder
	headDesc := ""
	if pr.HeadSHA != "" {
		headDesc = fmt.Sprintf(" at head `%s`", short(pr.HeadSHA))
	}
	fmt.Fprintf(&body, "Agent **%s** proposed closing %s#%d%s (%s) without merging.\n\n", closerDesc, pr.Repo, pr.Number, headDesc, pr.URL)
	fmt.Fprintf(&body, "**Proposed reason:**\n%s\n\n", reason)
	if assessorModel != "" {
		fmt.Fprintf(&body, "**Independent assessor (%s) did not approve automatic closure:**\n%s\n\n", assessorModel, objection)
	} else {
		fmt.Fprintf(&body, "**Automatic closure was held for a person:**\n%s\n\n", objection)
	}
	body.WriteString("Choosing **Close pull request** closes it automatically (unless new commits were pushed); choosing **Keep pull request open** (or dismissing) keeps it open and blocks agent close retries on this head.")

	// Do NOT set Source: requestAuto — auto questions expire on the next prompt,
	// SessionEnd, or daily quiet sweep (requests_expire.go), which would drop a
	// pending close-review Request before a person answers it (#7228.1).
	r, _, err := s.CreateRequest(ctx, reqActor, RequestInput{
		Kind:    "question",
		Project: projKey,
		Issue:   issueKey,
		Title:   fmt.Sprintf("Close %s#%d without merging?", pr.Repo, pr.Number),
		Body:    body.String(),
		Questions: []Question{{
			Question: fmt.Sprintf("Should %s#%d be closed without merging?", pr.Repo, pr.Number),
			Choices: []Choice{
				{Label: prCloseChoiceApprove},
				{Label: prCloseChoiceKeepOpen},
			},
		}},
		Followup: "never",
		Force:    true,
		// No ClosesWhen watch: it matches repo#number on every forge.
		// closeOpenPRCloseRequests dismisses this when this pull request ends.
	})
	if err != nil {
		s.log.WarnContext(ctx, "file PR close review request", "repo", pr.Repo, "number", pr.Number, "err", err)
		return "", "PR was not closed, and filing a human review request failed: " + err.Error()
	}
	if _, err := s.db.W.ExecContext(ctx, `INSERT OR REPLACE INTO pr_close_requests(request_id, pr_id, head_sha, reason, decision) VALUES (?, ?, ?, ?, '')`,
		r.ID, pr.ID, pr.HeadSHA, reason); err != nil {
		s.log.WarnContext(ctx, "link pr_close_requests row", "request", r.ID, "pr", pr.ID, "err", err)
		// Unlinked, answering it would close nothing: take it back.
		if werr := s.write(ctx, SystemActor(), func(t *tx) error {
			_, cerr := s.closeStaleRequestTx(ctx, t, r.ID, "Closed automatically: it couldn't be linked to its pull request, so answering it would not close anything.")
			return cerr
		}); werr != nil {
			s.log.WarnContext(ctx, "dismiss unlinked PR close request", "request", r.ID, "pr", pr.ID, "err", werr)
		}
		return "", "PR was not closed, and filing a human review request failed: could not link it to the pull request"
	}
	return r.Ref, ""
}

// visibleLinkedIssuesForPR returns up to limit formatted non-draft linked
// issues for pr that are forge-scoped and visible to actor (#7260.3, #7260.20).
func (s *Service) visibleLinkedIssuesForPR(ctx context.Context, actor *Actor, pr *PullRequest, limit int) []string {
	if pr == nil || limit <= 0 {
		return nil
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT i.project_id, p.key || '-' || i.number, st.name, i.title
		FROM external_links el
		JOIN issues i ON i.id = el.issue_id
		JOIN projects p ON p.id = i.project_id
		JOIN statuses st ON st.id = i.status_id
		WHERE el.kind = 'pull'
		  AND i.draft = 0
		  AND (
		    (el.url != '' AND el.url = ?)
		    OR (el.repo = ? COLLATE NOCASE AND el.number = ? AND EXISTS (
		      SELECT 1 FROM project_repos rr
		      WHERE rr.project_id = i.project_id AND rr.forge_id = ? AND rr.repo = ? COLLATE NOCASE
		    ))
		  )
		ORDER BY el.id
		LIMIT ?`, pr.URL, pr.Repo, pr.Number, pr.ForgeID, pr.Repo, limit*2)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read linked issues for PR close assessment", "repo", pr.Repo, "number", pr.Number, "err", err)
		}
		return nil
	}
	defer rows.Close()
	seen := map[string]bool{}
	var out []string
	for rows.Next() {
		var pid int64
		var key, statusName, title string
		if err := rows.Scan(&pid, &key, &statusName, &title); err != nil {
			continue
		}
		if seen[key] {
			continue
		}
		role, rerr := s.projectRole(ctx, s.db.R, actor, pid)
		if rerr != nil {
			if readFault(rerr) {
				s.log.WarnContext(ctx, "check linked issue project visibility", "project", pid, "err", rerr)
			}
			continue
		}
		if role < RoleViewer {
			continue
		}
		seen[key] = true
		out = append(out, fmt.Sprintf("%s [%s] %s", key, statusName, title))
		if len(out) >= limit {
			break
		}
	}
	return out
}

// firstVisibleLinkedIssueKeyForPR returns the first non-draft, forge-scoped
// linked issue key for pr visible to actor, or "" if none (#7260.3).
func (s *Service) firstVisibleLinkedIssueKeyForPR(ctx context.Context, actor *Actor, pr *PullRequest) string {
	lines := s.visibleLinkedIssuesForPR(ctx, actor, pr, 1)
	if len(lines) == 0 {
		return ""
	}
	key, _, _ := strings.Cut(lines[0], " ")
	return key
}

// closeOpenPRCloseRequests dismisses any open pr_close_requests for prID once
// the pull request is closed or merged, recording decision='pr_closed' before
// closing the Request so onPRCloseRequestAnswered does not mark keep_open
// (#7260.9).
func (s *Service) closeOpenPRCloseRequests(ctx context.Context, prID int64, note string) int {
	rows, err := s.db.R.QueryContext(ctx, `SELECT r.id
		FROM pr_close_requests pcr
		JOIN requests r ON r.id = pcr.request_id
		WHERE pcr.pr_id = ? AND r.state = 'open'
		ORDER BY r.id`, prID)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "find open pr_close_requests on PR close", "pr", prID, "err", err)
		}
		return 0
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	_ = rows.Close()
	closed := 0
	for _, id := range ids {
		var did bool
		if werr := s.write(ctx, SystemActor(), func(t *tx) error {
			if _, err := t.ExecContext(ctx, `UPDATE pr_close_requests SET decision = 'pr_closed', decided_at = ? WHERE request_id = ? AND decision = ''`, s.nowMS(), id); err != nil {
				return err
			}
			var cerr error
			did, cerr = s.closeStaleRequestTx(ctx, t, id, note)
			return cerr
		}); werr != nil {
			s.log.WarnContext(ctx, "close moot pr_close_request", "request", id, "pr", prID, "err", werr)
			continue
		}
		if did {
			closed++
		}
	}
	return closed
}

// closeStalePRCloseRequests sweeps any remaining open pr_close_requests whose
// pull request is already closed or merged (#7260.9).
func (s *Service) closeStalePRCloseRequests(ctx context.Context) int {
	total := 0
	var cursor int64
	for {
		rows, err := s.db.R.QueryContext(ctx, `SELECT r.id, pr.repo, pr.number, pr.state
			FROM pr_close_requests pcr
			JOIN requests r ON r.id = pcr.request_id
			JOIN pull_requests pr ON pr.id = pcr.pr_id
			WHERE r.state = 'open' AND pr.state IN ('closed', 'merged') AND r.id > ?
			ORDER BY r.id LIMIT ?`, cursor, staleSweepBatch)
		if err != nil {
			if readFault(err) {
				s.log.WarnContext(ctx, "sweep stale pr_close_requests", "err", err)
			}
			return total
		}
		type item struct {
			id    int64
			repo  string
			num   int
			state string
		}
		var list []item
		for rows.Next() {
			var x item
			if rows.Scan(&x.id, &x.repo, &x.num, &x.state) == nil {
				list = append(list, x)
			}
		}
		_ = rows.Close()
		if len(list) == 0 {
			return total
		}
		for _, x := range list {
			cursor = x.id
			note := fmt.Sprintf("Closed automatically: pull request %s#%d is %s, so this close review request is moot.", x.repo, x.num, x.state)
			var did bool
			if werr := s.write(ctx, SystemActor(), func(t *tx) error {
				if _, err := t.ExecContext(ctx, `UPDATE pr_close_requests SET decision = 'pr_closed', decided_at = ? WHERE request_id = ? AND decision = ''`, s.nowMS(), x.id); err != nil {
					return err
				}
				var cerr error
				did, cerr = s.closeStaleRequestTx(ctx, t, x.id, note)
				return cerr
			}); werr != nil {
				s.log.WarnContext(ctx, "sweep close moot pr_close_request", "request", x.id, "err", werr)
				continue
			}
			if did {
				total++
			}
		}
		if len(list) < staleSweepBatch {
			return total
		}
	}
}
