package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

const (
	// prePRFixSource tags runner jobs dispatched to address open pre-PR review
	// findings on the pushed branch before opening an armed pull request (WP-2378).
	prePRFixSource = "review_fix"
	// prePRFixMaxAttempts bounds pre-PR runner fixer attempts per round before
	// escalating to a person via wp request (branch kept pushed, no PR opened).
	// Two attempts correspond to Waypoint's bounded escalation ladder before
	// human handoff (attempt 1 on babysitModel/Sonnet, attempt 2 escalated to
	// assessorModel on Antigravity when ready or babysitModel otherwise).
	prePRFixMaxAttempts = 2
	// prePRRequestKey keys deduplicated human requests filed when a pre-PR
	// review round cannot settle (auto:review-held:<roundID>).
	prePRRequestKey = "auto:review-held:"
)

// lookupPrePRFixJob reads a pre-PR fixer runner job from runner_jobs first
// (where EnqueueRunnerJob always persists it), falling back to lookupRunnerJob
// for mocked test seams.
func (s *Service) lookupPrePRFixJob(ctx context.Context, id int64) (*RunnerJob, error) {
	if id == 0 {
		return nil, ErrNotFound
	}
	var owner int64
	if err := s.db.R.QueryRowContext(ctx, `SELECT owner_id FROM runner_jobs WHERE id = ?`, id).Scan(&owner); err == nil {
		return s.RunnerJobByID(ctx, &Actor{User: &User{ID: owner}}, id)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return lookupRunnerJob(ctx, s, id)
}

// dispatchPrePRFixer queues a bounded runner agent job on the round's pushed
// branch to address undecided pre-PR review findings (or check disagreements /
// unpushed post-check fixes) so review & ship can finish and open an armed PR.
// If bounded attempts are exhausted or no fixer can be dispatched, it escalates
// cleanly with a deduplicated human request and opens NO unarmed PR (WP-2378).
func (s *Service) dispatchPrePRFixer(ctx context.Context, roundID int64, why string) error {
	defer s.shipLocks.lock(roundID)()
	r, err := roundByID(ctx, s.db.R, roundID)
	if err != nil || r == nil {
		return err
	}
	bp := roundBeforePR(ctx, s.db.R, roundID)
	if bp == nil || bp.ShipDone || bp.ShipStop != "" {
		return nil
	}
	if bp.FixJobID != 0 {
		job, jerr := s.lookupPrePRFixJob(ctx, bp.FixJobID)
		if jerr != nil && !errors.Is(jerr, ErrNotFound) && !errors.Is(jerr, sql.ErrNoRows) {
			return jerr
		}
		if jerr == nil && job != nil && (job.State == "queued" || job.State == "running") {
			return nil
		}
	}
	// Guard directly against runner_jobs so a prior failed bookkeeping write
	// cannot allow a second concurrent fixer job on the same branch (c10352, c10379).
	var activeFixJob int64
	if err := s.db.R.QueryRowContext(ctx, `SELECT id FROM runner_jobs WHERE source = ? AND source_id = ? AND state IN ('queued', 'running') ORDER BY id DESC LIMIT 1`, prePRFixSource, roundID).Scan(&activeFixJob); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	} else if activeFixJob != 0 {
		return nil
	}
	if bp.FixAttempts >= prePRFixMaxAttempts {
		return s.escalateUnsettledRoundLocked(ctx, roundID, r, bp, why)
	}
	aid, err := s.effectiveRoundAuditID(ctx, s.db.R, roundID)
	if err != nil {
		return err
	}
	var findings []CodeAuditFinding
	seenFinding := map[string]bool{}
	addFinding := func(f CodeAuditFinding) {
		if seenFinding[f.ID] {
			return
		}
		seenFinding[f.ID] = true
		findings = append(findings, f)
	}
	if aid != 0 {
		todo, terr := s.findingsToDo(ctx, aid, false)
		if terr != nil {
			return terr
		}
		for _, f := range todo {
			addFinding(f)
		}
	}
	doneChecks, err := s.allRoundCheckIDs(ctx, s.db.R, roundID, true)
	if err != nil {
		return err
	}
	for _, chkID := range doneChecks {
		ctodo, terr := s.findingsToDo(ctx, chkID, false)
		if terr != nil {
			return terr
		}
		for _, f := range ctodo {
			addFinding(f)
		}
	}
	cid, err := s.latestRoundCheckID(ctx, s.db.R, roundID)
	if err != nil {
		return err
	}
	var pushNeeded []CodeAuditFinding
	if cid != 0 && len(findings) == 0 {
		if ca, aerr := s.auditRow(ctx, cid); aerr == nil && ca != nil && ca.Status == AuditDone {
			if fixedPost, _, ferr := s.fixedAfterCheck(ctx, s.db.R, roundID, aid, cid, ca.CreatedAt.UnixMilli()); ferr == nil && fixedPost {
				seenPush := map[string]bool{}
				addPush := func(f CodeAuditFinding) {
					if seenPush[f.ID] {
						return
					}
					seenPush[f.ID] = true
					pushNeeded = append(pushNeeded, f)
				}
				if aid != 0 {
					if a, err := s.auditRow(ctx, aid); err == nil && a != nil && s.loadFindings(ctx, a) == nil {
						for _, f := range a.Findings {
							if f.State == "fixed" {
								addPush(f)
							}
						}
					}
				}
				for _, chkID := range doneChecks {
					if ca2, err := s.auditRow(ctx, chkID); err == nil && ca2 != nil && s.loadFindings(ctx, ca2) == nil {
						for _, f := range ca2.Findings {
							if f.State == "fixed" {
								addPush(f)
							}
						}
					}
				}
			}
		}
	}
	if len(findings) == 0 && len(pushNeeded) == 0 {
		in, ierr := s.roundInOf(ctx, roundID)
		if ierr != nil {
			return ierr
		}
		if decideRound(in).Do == doFix {
			return s.escalateUnsettledRoundLocked(ctx, roundID, r, bp, why+" (no actionable audit findings found to dispatch)")
		}
		return nil
	}
	proj, err := s.projectByRef(ctx, s.db.R, bp.Project)
	if err != nil || proj == nil {
		return s.escalateUnsettledRoundLocked(ctx, roundID, r, bp, why+" (couldn't resolve project "+bp.Project+")")
	}
	var forgeID int64
	if err := s.db.R.QueryRowContext(ctx, `SELECT forge_id FROM project_repos WHERE project_id = ? AND repo = ? COLLATE NOCASE ORDER BY id LIMIT 1`, proj.ID, bp.Repo).Scan(&forgeID); err != nil || forgeID == 0 {
		return s.escalateUnsettledRoundLocked(ctx, roundID, r, bp, why+" (repository "+bp.Repo+" is not attached to "+bp.Project+")")
	}
	f, err := s.forgeByID(ctx, forgeID)
	if err != nil || f == nil {
		return s.escalateUnsettledRoundLocked(ctx, roundID, r, bp, why+" (couldn't resolve forge for "+bp.Repo+")")
	}
	shIn := s.endingShip(ctx, r)
	actor, _, err := s.shipAuthority(ctx, r, bp, &shIn)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "review: read ship authority for pre-PR fixer", "round", roundID, "err", err)
		}
		return err
	}
	ownerID := shIn.userID
	if actor != nil && actor.User != nil {
		ownerID = actor.User.ID
	}
	if ownerID != 0 {
		if resolved, rerr := s.resolveBabysitRunnerOwner(ctx, proj.ID, ownerID); rerr == nil && resolved != 0 {
			ownerID = resolved
		}
	} else {
		if fb, ferr := s.projectFallbackRunnerOwner(ctx, proj.ID, "claude"); ferr == nil && fb != 0 {
			ownerID = fb
		}
	}
	if ownerID == 0 {
		return s.escalateUnsettledRoundLocked(ctx, roundID, r, bp, why+" (no runner owner found for "+bp.Project+")")
	}
	var sessionModel string
	if r.sessionID.Valid && r.sessionID.Int64 != 0 {
		_ = s.db.R.QueryRowContext(ctx, `SELECT coalesce(model, '') FROM agent_sessions WHERE id = ?`, r.sessionID.Int64).Scan(&sessionModel)
	}
	cli := "claude"
	model := babysitModel
	effort := babysitEffort
	if bp.FixAttempts >= 1 || strings.Contains(strings.ToLower(sessionModel), "sonnet") {
		if runners, rerr := s.ownerRunners(ctx, ownerID); rerr == nil && slices.ContainsFunc(runners, cliReady(assessorCLI)) {
			cli = assessorCLI
			model = assessorModel
			effort = assessorEffort
		}
	}
	attempt := bp.FixAttempts + 1
	prompt := buildPrePRFixPrompt(r, bp, aid, cid, attempt, findings, pushNeeded)
	repo := &stepRepo{Forge: f, Repo: bp.Repo}
	aj := AgentJob{
		CLI:           cli,
		Model:         model,
		Effort:        effort,
		Prompt:        prompt,
		Repo:          repo.cloneURL(),
		Base:          bp.Branch,
		Branch:        bp.Branch,
		Push:          true,
		Permission:    AgentEditRun,
		CommitMessage: fmt.Sprintf("Address pre-PR audit findings for %s (attempt %d)", r.label(), attempt),
		Target:        bp.Base,
		WorkTimeout:   babysitJobTimeout,
		KeepOnTimeout: true,
	}
	raw, err := json.Marshal(aj)
	if err != nil {
		return err
	}
	job, err := s.EnqueueRunnerJob(ctx, SystemActor(), RunnerJobInput{
		Kind:      JobAgent,
		OwnerID:   ownerID,
		Input:     raw,
		Source:    prePRFixSource,
		SourceID:  roundID,
		Timeout:   roundWallTimeout(babysitJobTimeout),
		ProjectID: proj.ID,
	})
	if err != nil {
		return s.escalateUnsettledRoundLocked(ctx, roundID, r, bp, why+" (couldn't dispatch pre-PR fixer: "+err.Error()+")")
	}
	recorded := false
	writeErr := s.write(ctx, SystemActor(), func(t *tx) error {
		cur := roundBeforePR(ctx, t, roundID)
		if cur == nil {
			return nil
		}
		next := *cur
		next.FixJobID = job.ID
		next.FixAttempts++
		next.FixModel = model
		enc, merr := json.Marshal(next)
		if merr != nil {
			return merr
		}
		if _, err := t.ExecContext(ctx, `UPDATE work_log SET before_pr = ? WHERE id = ?`, string(enc), roundID); err != nil {
			return err
		}
		t.audit(AuditEntry{
			Action:     "review.fix_dispatched",
			Category:   AuditControl,
			ProjectID:  proj.ID,
			TargetType: "work_log",
			TargetID:   roundID,
			Target:     r.label(),
			Actor:      "pre-PR review",
			Detail: fmt.Sprintf("dispatched pre-PR review fixer job #%d (%s, attempt %d/%d) on %s: %s",
				job.ID, model, next.FixAttempts, prePRFixMaxAttempts, bp.Branch, why),
		})
		recorded = true
		return nil
	})
	if writeErr != nil || !recorded {
		// Roll back the queued runner job so a failed/missing bookkeeping write
		// never orphans an untracked fixer or bypasses the attempt bound (c10352).
		if _, cerr := s.writeRows(ctx, `UPDATE runner_jobs SET state = 'cancelled', error = 'pre-PR fixer bookkeeping write failed', finished_at = ? WHERE id = ? AND state = 'queued'`, s.nowMS(), job.ID); cerr != nil {
			s.log.WarnContext(ctx, "review: cancel orphaned pre-PR fixer job after bookkeeping failure", "round", roundID, "job", job.ID, "err", cerr)
		}
		if writeErr != nil {
			return writeErr
		}
		return nil
	}
	s.log.InfoContext(ctx, "review: dispatched pre-PR fixer job", "round", roundID, "task", r.label(), "job", job.ID, "model", model, "attempt", attempt)
	return nil
}

func buildPrePRFixPrompt(r *roundRow, bp *beforePR, aid, cid int64, attempt int, findings, pushNeeded []CodeAuditFinding) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are fixing pre-PR adversarial review findings for %s on branch `%s` (targeting `%s` in `%s`), attempt %d/%d.\n",
		r.label(), bp.Branch, bp.Base, bp.Repo, attempt, prePRFixMaxAttempts)
	b.WriteString("The branch is already pushed and NO pull request is open yet. Do NOT open a pull request manually — Waypoint opens and arms it once the review settles.\n\n")
	if len(findings) > 0 {
		fmt.Fprintf(&b, "Undecided findings to verify and resolve (%d):\n", len(findings))
		for _, f := range findings {
			loc := cmp(f.Path, "(no file)")
			if f.Line > 0 {
				loc = fmt.Sprintf("%s:%d", loc, f.Line)
			}
			fmt.Fprintf(&b, "- [%s] (%s) %s: %s\n  %s\n", f.ID, f.Severity, loc, strings.TrimSpace(f.Title), clipText(strings.TrimSpace(f.Problem), 1200))
		}
		b.WriteString("\nFor each finding above:\n")
		b.WriteString("1. Read the relevant code carefully before deciding.\n")
		b.WriteString("2. If the finding is valid, fix the bug cleanly, run the targeted tests, commit your fix on this branch, and mark it:\n")
		b.WriteString("   `wp audit mark <ID> fixed -m \"what you changed and verified\"`\n")
		b.WriteString("3. If the finding is a false positive or already handled, mark it with concrete code evidence:\n")
		b.WriteString("   `wp audit mark <ID> rejected -m \"why the claim is false\"`\n")
		b.WriteString("4. Leave every finding marked (`fixed` or `rejected`) before finishing. Do not run `wp ship` or create a PR.\n")
	} else if len(pushNeeded) > 0 {
		fmt.Fprintf(&b, "The previous session marked %s fixed after the mark check (audit #%d / check #%d) without pushing the fix to `%s`:\n",
			plural1(len(pushNeeded), "finding"), aid, cid, bp.Branch)
		for _, f := range pushNeeded {
			loc := cmp(f.Path, "(no file)")
			if f.Line > 0 {
				loc = fmt.Sprintf("%s:%d", loc, f.Line)
			}
			fmt.Fprintf(&b, "- [%s] (%s) %s: %s\n  Note: %s\n", f.ID, f.Severity, loc, strings.TrimSpace(f.Title), clipText(strings.TrimSpace(f.Note), 600))
		}
		b.WriteString("\nVerify each fix is present on the branch; implement any missing fix, run targeted tests, and commit your changes cleanly. Do not open a PR manually.\n")
	}
	return b.String()
}

// prePRFixJobFinished handles completion of a prePRFixSource runner job:
// clears FixJobID, records any pushed commit on before_pr.ShippedHeadSHA,
// triggers a mark check if all findings are now decided and need verification,
// and otherwise advances the round (to ship armed, retry on opus, or escalate).
func (s *Service) prePRFixJobFinished(ctx context.Context, e *Event) {
	roundID, _ := e.Data["source_id"].(int64)
	jobID, _ := e.Data["job"].(int64)
	if roundID == 0 || jobID == 0 {
		return
	}
	s.goBG(func() {
		bg, cancel := context.WithTimeout(context.Background(), shipBudget)
		defer cancel()
		s.handlePrePRFixJobFinished(bg, roundID, jobID)
	})
}

func (s *Service) handlePrePRFixJobFinished(ctx context.Context, roundID, jobID int64) {
	shouldAdvance := false
	func() {
		defer s.shipLocks.lock(roundID)()
		r, err := roundByID(ctx, s.db.R, roundID)
		if err != nil || r == nil {
			return
		}
		bp := roundBeforePR(ctx, s.db.R, roundID)
		if bp == nil || bp.ShipDone || bp.ShipStop != "" {
			return
		}
		job, jerr := s.lookupPrePRFixJob(ctx, jobID)
		if jerr != nil && !errors.Is(jerr, ErrNotFound) && !errors.Is(jerr, sql.ErrNoRows) {
			s.log.WarnContext(ctx, "review: read pre-PR fixer job on finish", "round", roundID, "job", jobID, "err", jerr)
			return
		}
		var res struct {
			Commits []string `json:"commits"`
			Commit  string   `json:"commit"`
			Pushed  bool     `json:"pushed"`
		}
		jobState := "unknown"
		if jerr == nil && job != nil {
			if job.State != "" {
				jobState = job.State
			}
			if len(job.Result) > 0 {
				_ = json.Unmarshal(job.Result, &res)
			}
		}
		var newHead string
		if res.Pushed {
			if strings.TrimSpace(res.Commit) != "" {
				newHead = strings.TrimSpace(res.Commit)
			} else if len(res.Commits) > 0 {
				newHead = strings.TrimSpace(res.Commits[len(res.Commits)-1])
			} else {
				shIn := s.endingShip(ctx, r)
				if actor, why, aerr := s.shipAuthority(ctx, r, bp, &shIn); aerr == nil && why == "" && actor != nil {
					if tip, terr := s.branchTip(ctx, actor, bp); terr == nil && tip != "" {
						newHead = tip
					}
				}
			}
		}
		var projectID int64
		if bp.Project != "" {
			if p, perr := s.projectByRef(ctx, s.db.R, bp.Project); perr == nil && p != nil {
				projectID = p.ID
			}
		}
		now := s.nowMS()
		if err := s.write(ctx, SystemActor(), func(t *tx) error {
			cur := roundBeforePR(ctx, t, roundID)
			if cur == nil {
				return nil
			}
			next := *cur
			if next.FixJobID == jobID {
				next.FixJobID = 0
			}
			if newHead != "" {
				next.ShippedHeadSHA = newHead
				next.ShippedHeadTime = now / 1000
			}
			if reflect.DeepEqual(next, *cur) {
				return nil
			}
			enc, merr := json.Marshal(next)
			if merr != nil {
				return merr
			}
			if _, err := t.ExecContext(ctx, `UPDATE work_log SET before_pr = ? WHERE id = ?`, string(enc), roundID); err != nil {
				return err
			}
			t.audit(AuditEntry{
				Action:     "review.fix_finished",
				Category:   AuditControl,
				ProjectID:  projectID,
				TargetType: "work_log",
				TargetID:   roundID,
				Target:     r.label(),
				Actor:      "pre-PR review",
				Detail:     fmt.Sprintf("pre-PR fixer job #%d finished (%s; pushed=%v, head=%s)", jobID, jobState, res.Pushed, short(newHead)),
			})
			return nil
		}); err != nil {
			s.log.WarnContext(ctx, "review: record pre-PR fixer finish", "round", roundID, "job", jobID, "err", err)
			return
		}
		shouldAdvance = true
	}()
	if !shouldAdvance {
		return
	}
	aid, err := s.effectiveRoundAuditID(ctx, s.db.R, roundID)
	if err != nil {
		s.log.WarnContext(ctx, "review: read round audit after pre-PR fixer", "round", roundID, "err", err)
		return
	}
	undecided := 0
	if aid != 0 {
		if todo, terr := s.findingsToDo(ctx, aid, false); terr == nil {
			undecided += len(todo)
		}
	}
	if doneChecks, cerr := s.allRoundCheckIDs(ctx, s.db.R, roundID, true); cerr == nil {
		for _, chkID := range doneChecks {
			if ctodo, terr := s.findingsToDo(ctx, chkID, false); terr == nil {
				undecided += len(ctodo)
			}
		}
	}
	if undecided == 0 && aid != 0 {
		if checking, cerr := s.ensurePrePRFixMarkCheck(ctx, roundID); cerr != nil {
			s.log.WarnContext(ctx, "review: launch mark check after pre-PR fixer", "round", roundID, "err", cerr)
		} else if checking {
			return
		}
	}
	if _, aerr := s.advanceRound(ctx, roundID); aerr != nil {
		s.log.WarnContext(ctx, "review: advance round after pre-PR fixer", "round", roundID, "err", aerr)
	}
}

// ensurePrePRFixMarkCheck verifies marks made by the pre-PR fixer using
// checkMarks when any finding was marked fixed/rejected without an agreeing
// mark check on the latest pushed commit. Returns checking=true when a check
// audit is now queued/running (continueAfterCheck will advance once it settles).
func (s *Service) ensurePrePRFixMarkCheck(ctx context.Context, roundID int64) (checking bool, err error) {
	r, err := roundByID(ctx, s.db.R, roundID)
	if err != nil || r == nil {
		return false, err
	}
	bp := roundBeforePR(ctx, s.db.R, roundID)
	if bp == nil || bp.ShipDone || bp.ShipStop != "" {
		return false, nil
	}
	in, err := s.roundInOf(ctx, roundID)
	if err != nil || in.AuditID == 0 {
		return false, err
	}
	var sess *AgentSession
	if r.sessionID.Valid && r.sessionID.Int64 != 0 {
		sess, _ = scanSession(s.db.R.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, r.sessionID.Int64), s.nowMS())
	}
	shIn := s.endingShip(ctx, r)
	if shIn.session != 0 && (sess == nil || sess.EndedAt != nil) {
		shIn.ended = true
	}
	actor, why, err := s.shipAuthority(ctx, r, bp, &shIn)
	if err != nil || why != "" || actor == nil {
		return false, err
	}
	g := &reviewGate{x: sess, issueID: r.issueID, key: r.key, branch: bp.Branch}
	bpCheck := *bp
	if bpCheck.ShippedHeadSHA != "" {
		bpCheck.HeadSHA = bpCheck.ShippedHeadSHA
	}
	_, _, held, _, _, err := s.checkMarks(ctx, actor, g, bpCheck, roundID, in.AuditID, in.Own)
	if err != nil {
		return false, err
	}
	return held != "", nil
}

// escalateUnsettledRound halts an unsettled pre-PR review round without
// opening an unarmed PR: the branch stays pushed, the round stops cleanly,
// a comment/notice explains why, and a deduplicated human wp request is filed.
func (s *Service) escalateUnsettledRound(ctx context.Context, roundID int64, r *roundRow, why string) error {
	defer s.shipLocks.lock(roundID)()
	if r == nil {
		var err error
		r, err = roundByID(ctx, s.db.R, roundID)
		if err != nil || r == nil {
			return err
		}
	}
	bp := roundBeforePR(ctx, s.db.R, roundID)
	return s.escalateUnsettledRoundLocked(ctx, roundID, r, bp, why)
}

func (s *Service) escalateUnsettledRoundLocked(ctx context.Context, roundID int64, r *roundRow, bp *beforePR, why string) error {
	ctx = context.WithoutCancel(ctx)
	if r == nil || bp == nil || bp.ShipDone || bp.ShipStop != "" {
		return nil
	}
	why = strings.TrimSpace(cmp(why, "pre-PR review did not settle"))
	if r.state == RoundPending || r.state == RoundRunning {
		s.setRoundNow(ctx, roundID, []string{r.state}, RoundFailed, why)
		if updated, err := roundByID(ctx, s.db.R, roundID); err == nil && updated != nil {
			r = updated
		}
	}
	in := s.endingShip(ctx, r)
	aid, err := s.effectiveRoundAuditID(ctx, s.db.R, roundID)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "review: read round audit for escalation", "round", roundID, "err", err)
		}
		aid = 0
	}
	var panel string
	if n, panelAudit := s.panelConfirmed(ctx, r.id); n > 0 {
		panel = fmt.Sprintf(" Before the reviewing model failed, Waypoint's Haiku checks confirmed %s against the code; audit #%d holds them (`wp audit show %d`).", plural1(n, "problem"), panelAudit, panelAudit)
	}
	var body strings.Builder
	fmt.Fprintf(&body, "Pre-PR adversarial review for %s on branch `%s` (`%s`) did not settle: %s. ", r.label(), bp.Branch, bp.Repo, why)
	body.WriteString("The branch remains pushed; Waypoint did not open an unarmed pull request.")
	if aid != 0 {
		fmt.Fprintf(&body, " Review audit: #%d (`wp audit show %d`).", aid, aid)
	}
	if bp.FixAttempts > 0 {
		fmt.Fprintf(&body, " Pre-PR fixer attempts: %d/%d.", bp.FixAttempts, prePRFixMaxAttempts)
	}
	body.WriteString(panel)
	body.WriteString(" Next step: inspect the branch or audit findings, then run `wp ship`.")
	commentBody := body.String()

	if err := s.stopShipWith(ctx, r, in, commentBody, "pre-PR review did not settle (branch kept pushed, no PR opened)", why); err != nil {
		return err
	}
	if r.issueID != 0 && r.key != "" {
		if _, cerr := s.AddComment(ctx, SystemActor(), r.key, commentBody); cerr != nil {
			s.log.WarnContext(ctx, "review: post escalation comment on task", "round", roundID, "task", r.key, "err", cerr)
		}
	}
	userID := s.resolveEscalationUser(ctx, r, bp, in)
	var reqID int64
	var reqRef string
	if userID != 0 {
		reqID, reqRef = s.createPrePRRequest(ctx, userID, bp, r, aid, why, panel)
	}
	if r.issueID != 0 {
		s.holdEscalatedIssue(ctx, r.issueID, reqID, reqRef, why)
	}
	var projectID int64
	if bp.Project != "" {
		if p, perr := s.projectByRef(ctx, s.db.R, bp.Project); perr == nil && p != nil {
			projectID = p.ID
		}
	}
	detail := fmt.Sprintf("escalated unsettled pre-PR review on %s (attempts=%d/%d): %s", bp.Branch, bp.FixAttempts, prePRFixMaxAttempts, why)
	if reqID != 0 {
		detail += fmt.Sprintf(" (request #%d)", reqID)
	}
	if aerr := s.write(ctx, SystemActor(), func(t *tx) error {
		t.audit(AuditEntry{
			Action:     "review.escalated",
			Category:   AuditControl,
			ProjectID:  projectID,
			TargetType: "work_log",
			TargetID:   roundID,
			Target:     r.label(),
			Actor:      "pre-PR review",
			Detail:     detail,
		})
		return nil
	}); aerr != nil {
		s.log.WarnContext(ctx, "review: record escalation audit entry", "round", roundID, "err", aerr)
	}
	s.cancelEndedRoundNews(ctx, roundID, r)
	return nil
}

func (s *Service) holdEscalatedIssue(ctx context.Context, issueID, reqID int64, reqRef, why string) {
	when := &HoldWhen{Person: true}
	if reqID != 0 && reqRef != "" {
		when = &HoldWhen{Requests: []HoldRef{{ID: reqID, Ref: reqRef}}}
	}
	note := "pre-PR review did not settle: " + why
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		i, err := s.issueByID(ctx, t, issueID, false)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			return err
		}
		if i.Closed() || i.Hold.on(s.now()) {
			return nil
		}
		return s.placeHold(ctx, t, SystemActor(), i, nil, when, note)
	}); err != nil {
		s.log.WarnContext(ctx, "review: hold escalated task", "issue", issueID, "err", err)
	}
}

func (s *Service) resolveEscalationUser(ctx context.Context, r *roundRow, bp *beforePR, in shipRoundIn) int64 {
	userID := in.userID
	if in.user != nil {
		userID = in.user.ID
	}
	if userID != 0 {
		if u, err := s.userByID(ctx, s.db.R, userID); err == nil && u != nil && !u.Disabled {
			return userID
		}
	}
	if r.issueID != 0 {
		var rep int64
		if s.db.R.QueryRowContext(ctx, `SELECT coalesce(reporter_id, 0) FROM issues WHERE id = ?`, r.issueID).Scan(&rep) == nil && rep != 0 {
			if u, err := s.userByID(ctx, s.db.R, rep); err == nil && u != nil && !u.Disabled {
				return rep
			}
		}
	}
	if bp != nil && bp.Project != "" {
		if p, err := s.projectByRef(ctx, s.db.R, bp.Project); err == nil && p != nil {
			var owner int64
			if s.db.R.QueryRowContext(ctx, `SELECT u.id FROM project_members m JOIN users u ON u.id = m.user_id
				WHERE m.project_id = ? AND m.role = 'owner' AND u.disabled = 0 ORDER BY m.user_id LIMIT 1`, p.ID).Scan(&owner) == nil && owner != 0 {
				return owner
			}
		}
	}
	return 0
}

func (s *Service) createPrePRRequest(ctx context.Context, userID int64, bp *beforePR, r *roundRow, aid int64, why, panel string) (int64, string) {
	toolKey := fmt.Sprintf("%s%d", prePRRequestKey, r.id)
	var existingID int64
	var existingNum int
	var existingPKey sql.NullString
	if s.db.R.QueryRowContext(ctx, `SELECT r.id, r.number, p.key FROM requests r LEFT JOIN projects p ON p.id = r.project_id
		WHERE r.tool_use_id = ? AND r.state = ? ORDER BY r.id DESC LIMIT 1`, toolKey, RequestOpen).Scan(&existingID, &existingNum, &existingPKey) == nil && existingID != 0 {
		return existingID, requestRef(existingPKey.String, existingNum)
	}
	u, err := s.userByID(ctx, s.db.R, userID)
	if err != nil || u == nil || u.Disabled {
		return 0, ""
	}
	var body strings.Builder
	fmt.Fprintf(&body, "Pre-PR adversarial review for %s did not settle, so Waypoint kept branch `%s` pushed in `%s` without opening an unarmed pull request.\n\n", r.label(), bp.Branch, bp.Repo)
	fmt.Fprintf(&body, "- Reason: %s\n", why)
	if aid != 0 {
		fmt.Fprintf(&body, "- Audit: #%d (`wp audit show %d`)\n", aid, aid)
	}
	if bp.FixAttempts > 0 {
		fmt.Fprintf(&body, "- Pre-PR fixer attempts: %d/%d\n", bp.FixAttempts, prePRFixMaxAttempts)
	}
	if panel != "" {
		fmt.Fprintf(&body, "- Confirmed panel findings:%s\n", panel)
	}
	body.WriteString("\nNext step: inspect the pushed branch and audit findings, resolve anything remaining, and run `wp ship`.")
	reqIn := RequestInput{
		Kind:      RequestAction,
		Title:     fmt.Sprintf("Pre-PR review stalled for %s (%s)", r.label(), bp.Branch),
		Body:      body.String(),
		Project:   bp.Project,
		Issue:     r.key,
		ToolUseID: toolKey,
		Followup:  "never",
	}
	req, _, err := s.CreateRequest(ctx, &Actor{User: u, Agent: "waypoint/review"}, reqIn)
	if err != nil {
		s.log.WarnContext(ctx, "review: create human escalation request", "round", r.id, "task", r.label(), "err", err)
		return 0, ""
	}
	if req == nil {
		return 0, ""
	}
	return req.ID, req.Ref
}

// branchActiveReviewRound finds the newest active pre-PR review round on
// (projectKey, repo, branch) belonging to another task (excluding excludeIssueID
// when != 0, or any taskful round when excludeIssueID == 0), scoped to the same
// project and verified against actor's editor authority so a cross-task wp ship
// on the same branch joins that review round instead of bypassing it (WP-2249, WP-2378).
func (s *Service) branchActiveReviewRound(ctx context.Context, actor *Actor, projectKey, repo, branch string, excludeIssueID int64) (roundID int64, ownerKey string, err error) {
	if projectKey == "" || repo == "" || branch == "" || actor == nil {
		return 0, "", nil
	}
	proj, err := s.projectByRef(ctx, s.db.R, projectKey)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return 0, "", nil
		}
		return 0, "", err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, proj.ID, RoleEditor); err != nil {
		return 0, "", nil
	}
	now := s.nowMS()
	cutoff := now - strandedShipWindow.Milliseconds()
	// #nosec G202 -- constant SQL fragments
	rows, err := s.db.R.QueryContext(ctx, `SELECT w.id, coalesce(w.issue_id, 0), coalesce(p.key || '-' || i.number, ''), w.state, w.updated_at, coalesce(x.user_id, 0)
		FROM work_log w
		LEFT JOIN issues i ON i.id = w.issue_id
		LEFT JOIN projects p ON p.id = i.project_id
		LEFT JOIN agent_sessions x ON x.id = w.session_id
		WHERE w.kind = 'review' AND w.before_pr != '' AND json_valid(w.before_pr)
			AND lower(coalesce(json_extract(w.before_pr, '$.project'), '')) = lower(?)
			AND lower(coalesce(json_extract(w.before_pr, '$.repo'), '')) = lower(?)
			AND coalesce(json_extract(w.before_pr, '$.branch'), '') = ?
			AND coalesce(json_extract(w.before_pr, '$.ship_done'), 0) = 0
			AND coalesce(json_extract(w.before_pr, '$.ship_stop'), '') = ''
			AND w.state IN (?, ?, ?)
			AND ((? != 0 AND (w.issue_id IS NULL OR w.issue_id != ?)) OR (? = 0 AND w.issue_id IS NOT NULL))
			AND NOT EXISTS (SELECT 1 FROM review_again_decisions d WHERE d.round_id = w.id AND coalesce(d.next_round_id, 0) != 0)
			AND NOT EXISTS (SELECT 1 FROM pull_requests pr WHERE lower(pr.repo) = lower(?) AND pr.head_ref = ? AND (pr.state IN ('open', 'draft') OR pr.created_at >= w.created_at))
		ORDER BY w.id DESC LIMIT 5`,
		projectKey, repo, branch, RoundPending, RoundRunning, RoundDone,
		excludeIssueID, excludeIssueID, excludeIssueID,
		repo, branch)
	if err != nil {
		return 0, "", err
	}
	type cand struct {
		id            int64
		issueID       int64
		key           string
		state         string
		updatedAt     int64
		sessionUserID int64
	}
	var cands []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.id, &c.issueID, &c.key, &c.state, &c.updatedAt, &c.sessionUserID); err != nil {
			rows.Close()
			return 0, "", err
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, "", err
	}
	rows.Close()
	for _, c := range cands {
		if c.issueID != 0 {
			if c.key == "" {
				continue
			}
			if _, _, ierr := s.getIssueFor(ctx, s.db.R, actor, c.key, RoleEditor, false); ierr != nil {
				continue
			}
		}
		if c.sessionUserID != 0 && (actor.User == nil || actor.User.ID != c.sessionUserID) {
			// Cross-user join on the same project branch requires RoleEditor on proj.ID,
			// which was verified above via requireProjectRole.
			if err := s.requireProjectRole(ctx, s.db.R, actor, proj.ID, RoleEditor); err != nil {
				continue
			}
		}
		if c.state == RoundDone {
			open, rerr := roundRunOpen(ctx, s.db.R, c.id)
			if rerr != nil {
				return 0, "", rerr
			}
			if !open && c.updatedAt < cutoff {
				continue
			}
		}
		return c.id, c.key, nil
	}
	return 0, "", nil
}

// joinBranchReviewRound appends keys (deduped case-insensitively against the
// round's primary task and existing Also list) and ORs Urgent onto roundID's
// before_pr record so all tasks on the shared branch open in one armed PR.
// Returns joined=false if the round already shipped, stopped, or left its
// active states before the lock was acquired.
func (s *Service) joinBranchReviewRound(ctx context.Context, actor *Actor, roundID int64, keys []string, urgent bool) (joined bool, err error) {
	defer s.shipLocks.lock(roundID)()
	err = s.write(ctx, actor, func(t *tx) error {
		var state, primaryKey string
		if err := t.QueryRowContext(ctx, `SELECT w.state, coalesce(p.key || '-' || i.number, '')
			FROM work_log w LEFT JOIN issues i ON i.id = w.issue_id LEFT JOIN projects p ON p.id = i.project_id
			WHERE w.id = ?`, roundID).Scan(&state, &primaryKey); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if state != RoundPending && state != RoundRunning && state != RoundDone {
			return nil
		}
		bp := roundBeforePR(ctx, t, roundID)
		if bp == nil || bp.ShipDone || bp.ShipStop != "" {
			return nil
		}
		next := *bp
		next.Also = slices.Clone(bp.Also)
		for _, k := range keys {
			k = strings.TrimSpace(k)
			if k == "" || (primaryKey != "" && strings.EqualFold(k, primaryKey)) {
				continue
			}
			if !slices.ContainsFunc(next.Also, func(x string) bool { return strings.EqualFold(x, k) }) {
				total := len(next.Also) + 1
				if primaryKey != "" {
					total++
				}
				if total > maxShipTasks {
					return invalid("a pull request is shipped for at most %d tasks: ship %s from its own branch", maxShipTasks, k)
				}
				next.Also = append(next.Also, k)
			}
		}
		next.Urgent = next.Urgent || urgent
		joined = true
		if reflect.DeepEqual(next, *bp) {
			return nil
		}
		raw, err := json.Marshal(next)
		if err != nil {
			joined = false
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE work_log SET before_pr = ? WHERE id = ?`, string(raw), roundID); err != nil {
			joined = false
			return err
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return joined, nil
}
