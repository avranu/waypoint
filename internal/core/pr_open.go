package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// OpenPRInput says what to open. Repo and Base are optional: the project's
// only repo, and the repo's default branch.
type OpenPRInput struct {
	Project string
	Repo    string
	Head    string
	Base    string
	Title   string
	Body    string
	Draft   bool
	// NoArm records that the caller explicitly passed --no-arm so server-side
	// automation (including Layer 2 recovery) never auto-arms the PR (Audit 7213.3).
	NoArm bool
	// Ready opens an agent's pull request ready; by default it opens as a
	// draft ("WIP: ") that Waypoint marks ready (WP-158).
	Ready bool
	Issue string // an issue key: the pull request is linked to it
	// For is the task the opener is finishing (wp ship, WP-608), when it
	// isn't Issue: a pull request already open for other tasks is theirs.
	For string
	// Also are the other tasks this change does (wp ship A B: A is Issue,
	// B is Also). The pull request is linked to each, and its adversarial
	// review is given each one's description (WP-1426). They are checked
	// before anything is opened: each exists, is open and is in the project,
	// and the pull request names at most maxShipTasks tasks.
	Also []string
	// Urgent opens it with the ci-urgent label, so its first CI run is
	// already on the urgent lane (WP-528); one already open gets the label.
	// A new pull request for a task tagged ci-urgent gets it anyway (WP-697).
	Urgent bool
	// Review is wp ship's intent about the task's adversarial review before
	// its pull request (WP-688): ShipAuto, ShipReview, ShipPR (the same as
	// ShipAuto) or ShipSkip (Reason says why). "" is a CLI from before intents: a held pull
	// request is its error. Force reviews again a change already reviewed.
	Review     string
	Reason     string
	noSweep    bool
	facts      *shipFacts
	byWaypoint bool
	holdOnly   bool
	// requireReview marks a mandatory pre-PR adversarial review (e.g. when a
	// task's structured workflow fell back to full pre-PR review) so
	// reviewFirstIntent fails closed if no review can be scheduled (WP-2834).
	requireReview   bool
	expectedHeadSHA string
	stillMay        func(context.Context) string
	Force           bool
	// HeadTime is the branch head's commit time (unix seconds; 0: unknown),
	// to tell whether anything was committed since a review finished.
	HeadTime int64
	// StackedOn are the branches Head was built on, nearest first, when
	// Base isn't given: the first with a pull request open becomes the base,
	// so the new pull request shows only its own change (WP-ADR153, WP-1670).
	StackedOn []string
	// HeadSHA is the head's commit (empty: an older wp), which tells two
	// heads committed in the same second apart (roundBehind).
	HeadSHA string
	// Message (-m) and Summary (--summary, the reply to the person with
	// {task} {pr} {url} unfilled) are kept with a held ship, so a pull
	// request Waypoint opens for it carries them (WP-1370). nil is a ship
	// that gave none (what the round holds stays); "" clears it.
	Message *string
	Summary *string
	// Change is what the checkout says about the change, for review
	// triage (WP-692); nil from an older wp, which keeps the review.
	Change *ChangeFacts
	// BodyInputs: Waypoint rendered Body from these, so a model may reword
	// its Summary (WP-55); nil for a description the opener wrote.
	BodyInputs *PRBodyInputs
	// AllowDuplicate opts in to opening a second non-stacked pull request in
	// the same repository for an issue that already has an open/draft PR
	// (WP-2511).
	AllowDuplicate bool
}

// OpenPRResult is the pull request, whether it was already open, and a
// warning when the issue could not be linked.
type OpenPRResult struct {
	// AlsoLinked are the Also tasks the pull request is linked to now.
	AlsoLinked []string  `json:"also_linked,omitempty"`
	Existing   bool      `json:"existing"`
	Warning    string    `json:"warning,omitempty"`
	Pull       *PRDetail `json:"pull"`
	// ShipReply is the template for the opener's last message after wp
	// ship (WP-390), filled in by the CLI.
	ShipReply string `json:"ship_reply,omitempty"`
	// PutOff quotes the linked task's steps that may not be done (WP-479),
	// for wp ship to show before the reply.
	PutOff *PutOffSteps `json:"put_off,omitempty"`
	// OtherTasks are the tasks an already-open pull request is linked to
	// when the task being finished (For, else Issue) isn't one of them: it
	// is their work, so wp ship neither arms nor babysits it (WP-608). Issue,
	// when it names the task shipped, is linked to it all the same and
	// stays In Review until the merge (WP-1426).
	OtherTasks []string `json:"other_tasks,omitempty"`
	// Held: the branch is pushed but no pull request opened, because the
	// task's adversarial review comes first (WP-688); what to tell the
	// agent. Pull is nil then.
	Held string `json:"held,omitempty"`
	// HeldNeedsAgent: Held asks the agent to act (marks to make, then wp
	// ship), so --summary doesn't end its turn (WP-1370).
	HeldNeedsAgent bool `json:"held_needs_agent"`
	// NoticeNeedsAgent: Notice is something to act on, not only news. A
	// ship whose Held and Notice need nothing ends the turn (WP-1370).
	NoticeNeedsAgent bool `json:"notice_needs_agent"`
	// Reviewed: the pull request opened after the task's review round for
	// this branch ran (WP-1370): the round's completeness check was given
	// the task's put-off notes, so wp ship doesn't ask the agent again.
	Reviewed bool `json:"reviewed,omitempty"`
	// Notice goes before the rest: what wp ship did that its intent didn't
	// say, and how to override it.
	Notice string `json:"notice,omitempty"`
	// UrgentHeld: it is urgent because the wp ship --urgent its review held
	// asked for that, so the CLI says what that costs (WP-543).
	UrgentHeld bool `json:"urgent_held,omitempty"`
	// UrgentPR: the open pull request a held wp ship --urgent put on the
	// urgent lane before its review (WP-774), for the CLI's note.
	UrgentPR int `json:"urgent_pr,omitempty"`
	// ClaimWarning: another session holds this pull request (WP-117).
	ClaimWarning string `json:"claim_warning,omitempty"`
	// QualityWarnings and QualityChecks report zero-token deterministic pre-ship
	// gate findings and verdicts so warnings are never silently discarded (WP-2069).
	QualityWarnings []string                      `json:"quality_warnings,omitempty"`
	QualityChecks   []PipelineDeterministicResult `json:"quality_checks,omitempty"`
	// UnarmedReason is set when the PR must not be armed for auto-merge
	// (e.g. review loop hit its cap with standing critical/high defects, WP-2121).
	UnarmedReason string `json:"unarmed_reason,omitempty"`
	// Stopped: why the pull request was recorded and nothing more was done
	// with it (the opener's authority went while the forge call was out).
	Stopped string `json:"-"`
	// HeadMoved is set to the new branch tip when expectedHeadSHA didn't match
	// the forge before mutating or opening a pull request, so no pull request
	// was opened or changed (WP-2546). The caller handles disarming any owned
	// open pull requests on the branch and scheduling any follow-up review.
	HeadMoved string `json:"-"`
	// HeadUnverified says the ship was pinned to a reviewed commit
	// (expectedHeadSHA) and the forge didn't say the pull request is at it: it
	// named another commit, or none. The recorded head_sha is not asked, since
	// recordPR keeps an older one when the forge names none (audit 5093.1); the
	// caller must not arm it.
	HeadUnverified bool `json:"-"`
}

// OpenPullRequest opens a pull request from a branch already pushed to the
// project's repo, or returns the one open from that branch. Editors of the
// project may; an agent's pull request is remembered as its own so it can
// arm it.
func (s *Service) OpenPullRequest(ctx context.Context, actor *Actor, in OpenPRInput) (*OpenPRResult, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	if err := actor.Need(PermPullsWrite); err != nil {
		return nil, err
	}
	in.Head, in.Title = strings.TrimSpace(in.Head), strings.TrimSpace(in.Title)
	in.facts = &shipFacts{holdOnly: in.holdOnly}
	if in.Head == "" {
		return nil, permanentShip("say which branch to open the pull request from")
	}
	for _, w := range []struct {
		name string
		v    *string
	}{{"message", in.Message}, {"summary", in.Summary}} {
		if w.v != nil && len(*w.v) > maxCommentLen {
			return nil, permanentShip("the %s is too long (%d bytes; at most %d)", w.name, len(*w.v), maxCommentLen)
		}
	}
	p, err := s.projectByRef(ctx, s.db.R, in.Project)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleEditor); err != nil {
		return nil, err
	}
	if err := s.shipAlso(ctx, actor, p, &in); err != nil {
		return nil, err
	}
	if err := s.refuseDiagnoseShip(ctx, actor, append([]string{in.Issue, in.For}, in.Also...)); err != nil {
		return nil, err
	}
	var shipIssueIDs []int64
	var pendingStageRecoveries []*failedStageRecovery
	seenShipIssue := map[int64]bool{}
	var gateKeys []string
	if taskKey := cmp(in.For, in.Issue); taskKey != "" {
		gateKeys = append(gateKeys, taskKey)
	}
	gateKeys = append(gateKeys, in.Also...)
	for _, taskKey := range gateKeys {
		iss, _, ierr := s.getIssueFor(ctx, s.db.R, actor, taskKey, RoleViewer, false)
		// A failed or cancelled read must not skip the gate; only a missing or
		// hidden task is left for the later checks to handle.
		if ierr != nil {
			if !missingOrDenied(ierr) {
				return nil, ierr
			}
			continue
		}
		rec, blockMsg := s.planFailedStageRecoveryForShip(ctx, actor, p, iss, in.Review)
		if blockMsg != "" {
			// Not permanent, even for a skipped review: the stopped stage
			// can be aborted, or the task taken, and the same ship pass.
			return nil, invalid("%s", blockMsg)
		}
		if rec != nil {
			pendingStageRecoveries = append(pendingStageRecoveries, rec)
			in.requireReview = true
			if !in.byWaypoint && (in.Review == "" || in.Review == ShipAuto || in.Review == ShipPR) {
				in.Review = ShipReview
			}
		} else {
			if msg := s.checkStructuredShipGateFor(ctx, actor, iss.ID, iss.Key); msg != "" {
				return nil, invalid("%s", msg)
			}
			needsReview, rerr := s.structuredRequiresShipReview(ctx, iss.ID)
			if rerr != nil {
				return nil, rerr
			}
			if needsReview && !isDirectPerson(actor) {
				if in.Review == ShipSkip {
					return nil, permanentShip(skipReviewRefused, iss.Key)
				}
				in.requireReview = true
				if !in.byWaypoint && (in.Review == "" || in.Review == ShipAuto || in.Review == ShipPR) {
					in.Review = ShipReview
				}
			}
		}
		if !seenShipIssue[iss.ID] {
			seenShipIssue[iss.ID] = true
			shipIssueIDs = append(shipIssueIDs, iss.ID)
		}
	}
	repos, err := s.ListProjectRepos(ctx, actor, p.Key)
	if err != nil {
		return nil, err
	}
	var pick *ProjectRepo
	for i, r := range repos {
		if in.Repo != "" && strings.EqualFold(r.Repo, in.Repo) {
			pick = &repos[i]
		}
	}
	switch {
	case pick != nil:
	case in.Repo != "":
		return nil, invalid("%s isn't attached to %s", in.Repo, p.Key)
	case len(repos) == 1:
		pick = &repos[0]
	case len(repos) == 0:
		return nil, invalid("%s has no repository attached, so there is nowhere to open a pull request", p.Key)
	default:
		return nil, invalid("%s has several repositories; say which with --repo", p.Key)
	}
	defer s.branchLocks.lock(fmt.Sprintf("%d/%s/%s", pick.ForgeID, strings.ToLower(pick.Repo), in.Head))()
	fctx, cancel := context.WithTimeout(forgePatient(ctx), openPRBudget)
	defer cancel()
	existing := s.openFrom(ctx, fctx, pick, in.Head)
	if existing != 0 {
		if err := s.refuseChurnShip(ctx, existing); err != nil {
			return nil, err
		}
	}
	alreadyOpen := existing != 0
	task := cmp(in.For, in.Issue)
	detRep, err := s.evalShipDeterministic(ctx, actor, p.ID, pick.Repo, task, in.Head, in.HeadSHA, in.Change, true)
	if err != nil {
		return nil, err
	}
	if detRep != nil && detRep.Blocked {
		note := ""
		if existing != 0 {
			note = s.disarmBlocked(ctx, actor, existing, task)
		}
		return nil, invalid("pre-ship quality gate blocked: %s%s", strings.Join(detRep.Failures, "; "), note)
	}
	// Headless RunnerJob actors (Session == 0) cannot hold an interactive
	// pre-PR review round via gateForBranch. If this branch has an unresolved
	// quota-deferred pre-PR review on the current head, require a completed
	// post-reset adversarial branch audit before opening a PR so headless
	// continuations never bypass pre-PR review (Audit 7269.1).
	var carriedPostResetAuditID int64
	if existing == 0 && actor != nil && actor.RunnerJob != 0 && actor.Session == 0 && !in.byWaypoint && in.Review != ShipSkip {
		var deferSHA string
		var deferAt int64
		qerr := s.db.R.QueryRowContext(ctx, `SELECT coalesce(e.head_sha, ''), coalesce(e.created_at, 0)
			FROM review_quota_events e
			JOIN issues i ON i.id = e.retro_issue_id
			JOIN statuses st ON st.id = i.status_id
			WHERE e.retro_issue_id IS NOT NULL
				AND e.id = (SELECT MAX(e2.id) FROM review_quota_events e2 WHERE e2.retro_issue_id = e.retro_issue_id)
				AND e.strategy = ?
				AND i.title LIKE ?
				AND st.category NOT IN (?, ?)
				AND lower(e.repo) = lower(?)
				AND e.branch = ?
			ORDER BY e.id DESC LIMIT 1`,
			QuotaStrategySkipped, quotaFollowupTitlePrefix+"%", CatDone, CatCanceled, pick.Repo, in.Head).Scan(&deferSHA, &deferAt)
		if qerr == nil {
			checkSHA := cmp(strings.TrimSpace(in.HeadSHA), strings.TrimSpace(deferSHA))
			if checkSHA == "" {
				return nil, invalid("cannot open pull request for quota-deferred branch %s without a known head commit and completed post-reset adversarial audit; run wp audit --branch %s --wait first", in.Head, in.Head)
			}
			var auditID int64
			aerr := s.db.R.QueryRowContext(ctx, `SELECT a.id FROM code_audits a
				WHERE lower(a.repo) = lower(?) AND a.status = ?
					AND coalesce(a.commit_count, -1) != 0
					AND coalesce(a.attempts, '') NOT LIKE '%"outcome":"nothing"%'
					AND a.created_at >= ?
					AND (lower(a.to_sha) = lower(?) OR lower(a.ref) = lower(?))
					AND NOT EXISTS (SELECT 1 FROM code_audit_findings f WHERE f.audit_id = a.id AND f.state = 'open' AND f.severity IN ('critical', 'high'))
				ORDER BY a.id DESC LIMIT 1`,
				pick.Repo, AuditDone, deferAt, checkSHA, checkSHA).Scan(&auditID)
			if aerr != nil || auditID == 0 {
				return nil, invalid("cannot open pull request for quota-deferred branch %s without a completed post-reset adversarial audit on %s; run wp audit --branch %s --wait first", in.Head, short(checkSHA), in.Head)
			}
			carriedPostResetAuditID = auditID
		}
	}
	res := &OpenPRResult{}
	if detRep != nil {
		res.QualityWarnings = detRep.Warnings
		res.QualityChecks = detRep.Results
	}
	tagged := ""
	linked := false
	// headAsked: the forge's own answer about the pull request's head was
	// compared with expectedHeadSHA.
	headAsked := false
	if existing == 0 && in.Title == "" {
		return nil, permanentShip("the pull request needs a title")
	}
	if existing != 0 {
		if in.holdOnly {
			return &OpenPRResult{Existing: true}, nil
		}
		if in.expectedHeadSHA != "" {
			f, err := s.forgeByID(ctx, pick.ForgeID)
			if err != nil {
				return nil, err
			}
			tip, err := s.pinnedTip(fctx, f, pick.Repo, in)
			if err != nil {
				return nil, err
			}
			headAsked = true
			if !sameSHA(tip, in.expectedHeadSHA) {
				return &OpenPRResult{Existing: true, HeadMoved: tip, HeadUnverified: true}, nil
			}
		}
		res.Existing = true
		if !in.AllowDuplicate {
			cur, perr := s.prByID(ctx, s.db.R, existing)
			if perr != nil {
				return nil, perr
			}
			candRefs := append([]string{in.Issue, in.For}, in.Also...)
			linkedIDs, lerr := s.prLinkedIssueIDs(ctx, cur)
			if lerr != nil {
				return nil, lerr
			}
			effBase := cmp(strings.TrimSpace(in.Base), cur.BaseRef)
			if conflicts, derr := s.duplicateIssueConflicts(ctx, fctx, pick.ForgeID, pick.Repo, existing, cur.HeadRef, effBase, candRefs, linkedIDs, true); derr != nil {
				return nil, derr
			} else if len(conflicts) > 0 {
				return nil, formatDuplicateArmError(cur, conflicts)
			}
		}
		if len(pendingStageRecoveries) > 0 {
			if err := validateFailedStageRecoveries(pendingStageRecoveries, pick.Repo, in.Head); err != nil {
				return nil, err
			}
		}
		if res.Notice, err = s.moveToBase(ctx, actor, existing, in.Base, task); err != nil {
			return nil, err
		}
		if len(pendingStageRecoveries) > 0 {
			if err := s.commitFailedStageRecoveries(ctx, pendingStageRecoveries, pick.Repo, in.Head); err != nil {
				return nil, err
			}
		}
		if in.Review == ShipReview || in.Review == ShipSkip {
			pr, err := s.prByID(ctx, s.db.R, existing)
			if err != nil {
				return nil, err
			}
			open, held, notice, err := s.reviewFirstOnce(ctx, actor, p, in, pick.Repo, in.Head, pr.BaseRef, existing)
			if err != nil {
				return nil, err
			}
			if !open {
				hr := &OpenPRResult{Existing: true, Held: held, Notice: joinNotes(res.Notice, notice), HeldNeedsAgent: in.facts.heldAsks(held), NoticeNeedsAgent: in.facts.noticeAsksAgent(notice), QualityWarnings: res.QualityWarnings, QualityChecks: res.QualityChecks}
				if in.Urgent {
					if _, err := s.SetPRUrgent(ctx, actor, existing, true); err != nil {
						hr.Warning = "couldn't put it on the urgent CI lane: " + err.Error()
					} else {
						hr.UrgentPR = pr.Number
					}
				}
				hr.ClaimWarning = s.claimPR(ctx, actor, existing)
				return hr, nil
			}
			res.Notice = joinNotes(res.Notice, notice)
		}
	} else {
		cl, ok := s.Forges.(ForgeCommitter)
		if !ok {
			return nil, invalid("this forge client can't open pull requests")
		}
		f, err := s.forgeByID(ctx, pick.ForgeID)
		if err != nil {
			return nil, err
		}
		if f.token == "" {
			return nil, invalid("the forge has no API token; add one in Admin → Forges")
		}
		if strings.TrimSpace(in.Base) == "" {
			in.Base = s.askedBase(ctx, actor, task, in.Head)
		}
		base, stackNote, stackedOn := strings.TrimSpace(in.Base), "", 0
		if base == "" {
			start := time.Now()
			if base, err = cl.DefaultBranch(fctx, f, pick.Repo); err != nil {
				return nil, s.forgeUnanswered(f, time.Since(start), err)
			}
			base, stackNote, stackedOn = s.stackBase(ctx, fctx, pick, in.Head, base, in.StackedOn)
		}
		if base == in.Head {
			return nil, permanentShip("%s is the base branch; open the pull request from a feature branch", base)
		}
		if !in.AllowDuplicate {
			candRefs := append([]string{in.Issue, in.For}, in.Also...)
			if conflicts, derr := s.duplicateIssueConflicts(ctx, fctx, pick.ForgeID, pick.Repo, 0, in.Head, base, candRefs, nil, true); derr != nil {
				return nil, derr
			} else if len(conflicts) > 0 {
				return nil, formatDuplicateOpenError(pick.Repo, conflicts)
			}
		}
		if !in.Urgent && s.heldUrgent(ctx, actor, cmp(in.For, in.Issue), in.Head) {
			in.Urgent, res.UrgentHeld = true, true
		}
		if len(pendingStageRecoveries) > 0 {
			if err := s.commitFailedStageRecoveries(ctx, pendingStageRecoveries, pick.Repo, in.Head); err != nil {
				return nil, err
			}
		}
		open, held, notice, err := s.reviewFirstOnce(ctx, actor, p, in, pick.Repo, in.Head, base, 0)
		if err != nil {
			return nil, err
		}
		if !open {
			if in.Review == "" {
				return nil, invalid("%s", strings.TrimSpace(notice+" "+held))
			}
			return &OpenPRResult{Held: held, Notice: joinNotes(stackNote, notice), HeldNeedsAgent: in.facts.heldAsks(held), NoticeNeedsAgent: in.facts.noticeAsksAgent(notice), QualityWarnings: res.QualityWarnings, QualityChecks: res.QualityChecks}, nil
		}
		if in.holdOnly {
			if in.facts != nil && in.facts.capNoOpen {
				return &OpenPRResult{Stopped: cmp(notice, "reached the pre-PR review cap on an unchecked commit")}, nil
			}
			return &OpenPRResult{}, nil
		}
		res.Notice = joinNotes(stackNote, notice)
		if id, err := s.resolveIssueID(ctx, s.db.R, cmp(in.For, in.Issue)); err == nil && in.Review != ShipSkip && actor.Session != 0 {
			if run, err := s.openRunIn(ctx, s.db.R, actor.Session, id); err != nil {
				s.log.WarnContext(ctx, "read the session's open run", "session", actor.Session, "err", err)
			} else {
				res.Reviewed = s.reviewedRound(ctx, id, run, in.Head)
			}
		}
		if !in.Urgent && s.taskUrgent(ctx, actor, task) {
			in.Urgent, tagged = true, task
		}
		tip, err := s.pinnedTip(fctx, f, pick.Repo, in)
		if err != nil {
			return nil, err
		}
		if tip != "" && !sameSHA(tip, in.expectedHeadSHA) {
			// Nothing is opened for a commit the review didn't read; the caller
			// (shipOpen) disarms owned open PRs on the branch and restarts.
			return &OpenPRResult{HeadMoved: tip}, nil
		}
		managed := actor.AgentName() != "" && !in.Draft && !in.Ready && s.draftFirstRepo(fctx, f, pick.Repo, base)
		if managed {
			defer s.expectOwnDraft(f.ID, pick.Repo, in.Head)()
		}
		np := NewPR{Title: in.Title, Body: in.Body, Head: in.Head, Base: base, Draft: in.Draft || managed}
		if in.Urgent {
			np.Labels = []string{CIUrgentLabel}
		}
		if !in.AllowDuplicate {
			candRefs := append([]string{in.Issue, in.For}, in.Also...)
			lockIDs, lerr := s.resolveCandidateIssueIDs(ctx, s.db.R, candRefs)
			if lerr != nil {
				return nil, lerr
			}
			if len(lockIDs) > 0 {
				unlockIssues := s.lockIssueOpens(pick.ForgeID, pick.Repo, lockIDs)
				defer unlockIssues()
				if conflicts, derr := s.duplicateIssueConflicts(ctx, fctx, pick.ForgeID, pick.Repo, 0, in.Head, base, nil, lockIDs, true); derr != nil {
					return nil, derr
				} else if len(conflicts) > 0 {
					return nil, formatDuplicateOpenError(pick.Repo, conflicts)
				}
			}
		}
		start := time.Now()
		var fp *ForgePR
		if open := s.openOnForge(fctx, f, pick.Repo, in.Head, base); open != nil {
			open.wipAuto = managed && open.State == "draft"
			fp, res.Existing = open, true
		} else {
			fp, err = cl.CreatePR(fctx, f, pick.Repo, np)
		}
		if err == nil && !res.Existing {
			fp.wipAuto = managed
		}
		if err != nil {
			if again := s.openFrom(ctx, fctx, pick, in.Head); again != 0 {
				existing, res.Existing = again, true
			} else if open := s.openOnForge(fctx, f, pick.Repo, in.Head, base); open != nil {
				open.wipAuto = managed && open.State == "draft"
				fp, res.Existing = open, true
			} else {
				var ae *forgeAPIError
				if errors.As(err, &ae) && (ae.status == 409 || ae.status == 422) && strings.Contains(strings.ToLower(err.Error()), "already exist") {
					return nil, fmt.Errorf("open the pull request: %w", &forgeDownError{
						what: fmt.Sprintf("the forge says one from %s may already exist (%v), but didn't list it", in.Head, err),
						then: "try again in a minute",
						err:  errors.New(err.Error()),
					})
				}
				return nil, fmt.Errorf("open the pull request: %w", s.forgeUnanswered(f, time.Since(start), err))
			}
		}
		if fp != nil {
			// An unreviewed release or a head-move race during CreatePR is
			// declined as it is recorded, so Merge automatically can't arm it
			// first; the end of the open declines it again for a pull request
			// recorded before (WP-1908, WP-2546).
			unreviewed, _ := s.unreviewedRelease(ctx, in, pick.Repo)
			headMismatch := in.expectedHeadSHA != "" && !sameSHA(fp.HeadSHA, in.expectedHeadSHA)
			if existing, err = s.recordOpened(ctx, actor, p.ID, f, pick.Repo, fp, res.Existing, stackedOn, unreviewed || headMismatch || in.NoArm); err != nil {
				return nil, err
			}
			if carriedPostResetAuditID != 0 && existing != 0 {
				if cerr := s.write(ctx, SystemActor(), func(t *tx) error {
					_, err := t.ExecContext(ctx, `UPDATE code_audits SET pr_id = ? WHERE id = ? AND pr_id IS NULL`, existing, carriedPostResetAuditID)
					return err
				}); cerr != nil {
					s.log.WarnContext(ctx, "link post-reset branch audit onto opened pull request", "audit", carriedPostResetAuditID, "pr", existing, "err", cerr)
				}
			}
			res.HeadUnverified, headAsked = headMismatch, true
			if !res.Existing {
				s.queuePRBody(ctx, existing, in.Issue, in.Body, in.BodyInputs)
				if in.Issue != "" {
					linked = true
					if pr, err := s.prByID(ctx, s.db.R, existing); err != nil {
						res.Warning = "couldn't link " + in.Issue + ": " + err.Error()
					} else if _, err := s.AddLink(ctx, actor, in.Issue, pr.URL, ""); err != nil {
						res.Warning = strings.TrimPrefix(res.Warning+"; couldn't link "+in.Issue+": "+err.Error(), "; ")
					}
				}
			}
		}
	}
	if in.expectedHeadSHA != "" && !headAsked {
		// The pull request was recorded before (open from the start, or found
		// after CreatePR failed), so no forge answer about its head is in
		// hand: its head is the branch's tip, which is asked, not the record
		// (a push's webhook may not be in yet). A tip the forge can't say is
		// an error, never a match (audit 5093.1).
		f, err := s.forgeByID(ctx, pick.ForgeID)
		if err != nil {
			return nil, err
		}
		tip, err := s.pinnedTip(fctx, f, pick.Repo, in)
		if err != nil {
			return nil, err
		}
		res.HeadUnverified = !sameSHA(tip, in.expectedHeadSHA)
	}
	if in.stillMay != nil {
		if why := in.stillMay(ctx); why != "" {
			res.Stopped = why
			if res.Pull, err = s.GetPullRequest(ctx, actor, existing); err != nil {
				return nil, err
			}
			return res, nil
		}
	}
	if pr, err := s.prByID(ctx, s.db.R, existing); err == nil {
		s.settleStack(fctx, pr, false)
	}
	if in.Urgent {
		pr, err := s.prByID(ctx, s.db.R, existing)
		if err != nil {
			return nil, err
		}
		if !pr.urgent() {
			if _, err := s.SetPRUrgent(ctx, actor, pr.ID, true); err != nil {
				res.Warning = "couldn't put it on the urgent CI lane: " + err.Error()
			}
		}
		if tagged != "" && res.Warning == "" {
			res.Notice = strings.TrimSpace(res.Notice + " " + taggedUrgentNotice(tagged, pr.Number))
		}
	}
	if res.Existing {
		res.OtherTasks = s.otherTasks(ctx, actor, existing, task)
		if !alreadyOpen {
			note, err := s.moveToBase(ctx, actor, existing, in.Base, task)
			if err != nil {
				return nil, err
			}
			res.Notice = joinNotes(res.Notice, note)
		}
	}
	if (in.Issue != "" && !linked) || len(in.Also) > 0 {
		pr, err := s.prByID(ctx, s.db.R, existing)
		if err != nil {
			return nil, err
		}
		if in.Issue != "" && !linked {
			if _, err := s.AddLink(ctx, actor, in.Issue, pr.URL, ""); err != nil {
				res.Warning = strings.TrimPrefix(res.Warning+"; couldn't link "+in.Issue+": "+err.Error(), "; ")
			}
		}
		for _, k := range in.Also {
			if _, err := s.AddLink(ctx, actor, k, pr.URL, ""); err != nil {
				res.Warning = strings.TrimPrefix(res.Warning+"; couldn't link "+k+": "+err.Error()+" (link it with wp link "+k+" "+pr.URL+")", "; ")
				continue
			}
			res.AlsoLinked = append(res.AlsoLinked, k)
		}
	}
	if res.Pull, err = s.GetPullRequest(ctx, actor, existing); err != nil {
		return nil, err
	}
	if in.facts != nil && in.facts.released != 0 {
		s.carryAudits(ctx, in.facts.released, res.Pull.ID, res.Pull.Number)
	}
	var blockRound int64
	var blockBlocking int
	var blockReason string
	quotaHold := false
	switch {
	case in.facts != nil && in.facts.capUnarmed != 0:
		blockRound = in.facts.capUnarmed
		blockBlocking = in.facts.capBlocking
		blockReason = fmt.Sprintf("the pre-PR review loop hit its round cap with %s still standing (carried to the PR review gate)", plural1(in.facts.capBlocking, "critical or high finding"))
	case in.facts != nil && in.facts.uncheckedPostCheck != 0:
		blockRound = in.facts.uncheckedPostCheck
		blockReason = "the follow-up mark check on the post-fix commit could not run (carried to the PR review gate)"
	default:
		if rID, blk, why, cerr := s.branchUnarmedBlock(ctx, pick.Repo, in.Head, existing); cerr != nil {
			s.log.WarnContext(ctx, "read branch unarmed hold state", "repo", pick.Repo, "branch", in.Head, "err", cerr)
			res.UnarmedReason = "couldn't read the branch's pre-PR review hold state; kept unarmed"
			if derr := s.declineAutoArmAfter(ctx, actor, existing, 0); derr != nil {
				s.log.WarnContext(ctx, "decline auto-merge after unarmed pre-PR review hold read error", "pr", existing, "err", derr)
			}
		} else if why == quotaSkipArmHold {
			// The skipped head's hold (audit 4123.4): nothing of the round
			// is carried, a review gate has no findings of it to take.
			blockRound, blockReason, quotaHold = rID, why, true
		} else if rID != 0 && why != "" {
			blockRound = rID
			blockBlocking = blk
			blockReason = why + " (carried to the PR review gate)"
		}
	}
	if (blockRound != 0 || quotaHold) && blockReason != "" {
		if !quotaHold {
			s.carryAudits(ctx, blockRound, res.Pull.ID, res.Pull.Number)
		}
		decidedAt := s.roundDecidedAt(ctx, blockRound)
		cur, perr := s.prByID(ctx, s.db.R, existing)
		if perr != nil || !humanArmedAfter(cur, decidedAt) {
			res.UnarmedReason = blockReason
			if derr := s.declineAutoArmAfter(ctx, actor, existing, decidedAt); derr != nil {
				s.log.WarnContext(ctx, "decline auto-merge after unarmed pre-PR review hold", "pr", existing, "err", derr)
			}
		}
		if blockBlocking > 0 {
			s.notifyCapOpenedOnce(ctx, actor, blockRound, blockBlocking, res.Pull)
		}
	} else if unreviewed, why := s.unreviewedRelease(ctx, in, pick.Repo); unreviewed {
		// Every open of an unreviewed release, not only the one that records
		// it: a retry finds the pull request already recorded (WP-1908).
		if res.UnarmedReason == "" {
			res.UnarmedReason = why
		}
		if derr := s.declineAutoArmAfter(ctx, actor, existing, 0); derr != nil {
			s.log.WarnContext(ctx, "decline auto-merge on an unreviewed release", "pr", existing, "err", derr)
		}
	} else if in.NoArm && len(res.OtherTasks) == 0 {
		// Persist explicit --no-arm even when reusing an existing draft PR or
		// retrying after a CreatePR error so Layer 2 never auto-arms it (Audit 7213.3).
		if err := s.write(ctx, actor, func(t *tx) error {
			_, err := t.ExecContext(ctx, `UPDATE pull_requests SET arm_declined = 1 WHERE id = ? AND armed_at IS NULL`, existing)
			return err
		}); err != nil {
			s.log.WarnContext(ctx, "record --no-arm on existing pull request", "pr", existing, "err", err)
		}
	}
	res.ClaimWarning = s.claimPR(ctx, actor, existing)
	if res.Notice != "" {
		res.NoticeNeedsAgent = true
	}
	for _, id := range shipIssueIDs {
		s.recordShippedOutcome(ctx, id)
	}
	return res, nil
}

// humanArmedPR reports whether a person explicitly armed pr (as opposed to an
// agent, Merge automatically, an automation, or the automerge label).
func humanArmedPR(pr *PullRequest) bool {
	return pr != nil && pr.ArmedAt != nil && pr.ArmedAgent == "" && !pr.ArmedLabel
}

// humanArmedAfter reports whether a person explicitly armed pr at or after
// afterMS (when a pre-PR review block was recorded). A human arm predating
// unreviewed commits or a new cap/unchecked block must still be disarmed
// (WP-1908, WP-2021, Audit #2817.1); a human arm placed after reviewing the
// block is preserved (Audit #2800.1).
func humanArmedAfter(pr *PullRequest, afterMS int64) bool {
	return afterMS > 0 && humanArmedPR(pr) && pr.ArmedAt.UnixMilli() >= afterMS
}

// roundDecidedAt returns when roundID's review_again_decisions row was written
// (unix ms), falling back to work_log's ended_at/updated_at for released rounds
// without a decision row (0 if none).
func (s *Service) roundDecidedAt(ctx context.Context, roundID int64) int64 {
	if roundID == 0 {
		return 0
	}
	var at int64
	if err := s.db.R.QueryRowContext(ctx, `SELECT created_at FROM review_again_decisions WHERE round_id = ?`, roundID).Scan(&at); err == nil && at > 0 {
		return at
	}
	_ = s.db.R.QueryRowContext(ctx, `SELECT coalesce(ended_at, updated_at, 0) FROM work_log WHERE id = ?`, roundID).Scan(&at)
	return at
}

// notifyCapOpenedOnce notifies a person once after a PR has actually been
// opened unarmed at reviewRoundsCap (Audit #2855.3), gated atomically on
// before_pr.cap_notified so failed CreatePR calls never send a false notice
// and later retries send it once.
func (s *Service) notifyCapOpenedOnce(ctx context.Context, actor *Actor, roundID int64, blocking int, pr *PRDetail) {
	if roundID == 0 || blocking <= 0 || pr == nil {
		return
	}
	// Audit #2864.5: resolve the recipient BEFORE flipping cap_notified so a
	// missing user never silently burns the one-shot flag without notifying.
	var userID int64
	if actor != nil && actor.User != nil {
		userID = actor.User.ID
	}
	label := pr.HeadRef
	if r, rerr := roundByID(ctx, s.db.R, roundID); rerr == nil && r != nil {
		if l := r.label(); l != "" {
			label = l
		}
		if userID == 0 && r.sessionID.Valid {
			_ = s.db.R.QueryRowContext(ctx, `SELECT coalesce(user_id, 0) FROM agent_sessions WHERE id = ?`, r.sessionID.Int64).Scan(&userID)
		}
	}
	if userID == 0 {
		s.log.WarnContext(ctx, "cap-opened notice skipped: no recipient user found", "round", roundID, "pr", pr.ID)
		return
	}
	var notified bool
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		res, err := t.ExecContext(ctx, `UPDATE work_log SET before_pr = json_set(before_pr, '$.cap_notified', json('true'))
			WHERE id = ? AND before_pr != '' AND json_valid(before_pr)
			AND coalesce(json_extract(before_pr, '$.cap_notified'), 0) = 0`, roundID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		notified = n > 0
		return nil
	})
	if err != nil || !notified {
		return
	}
	s.notifyURL(ctx, userID, nil, NotifyAutopilot, label+": review loop hit cap without converging",
		fmt.Sprintf("%s reached the pre-PR review cap with %s still standing. Waypoint opened %s#%d unarmed with unresolved findings carried to its review gate.",
			label, plural1(blocking, "critical or high finding"), pr.Repo, pr.Number), "/agents?tab=autopilot")
}

// pinnedTip is the tip of in.Head on the forge, for a ship pinned to the
// commit its review read (expectedHeadSHA): "" only when nothing is pinned. A
// tip the forge can't say, or a forge client that can't read one, is an
// error, never a match, so nothing is opened or armed on it (WP-2546, review
// c10774).
func (s *Service) pinnedTip(ctx context.Context, f *Forge, repo string, in OpenPRInput) (string, error) {
	if in.expectedHeadSHA == "" {
		return "", nil
	}
	kr, ok := s.Forges.(ForgeKitReader)
	if !ok {
		return "", fmt.Errorf("this forge client can't say where %s is, so Waypoint didn't open its pull request at the commit its review read", in.Head)
	}
	tip, err := kr.BranchHead(ctx, f, repo, in.Head)
	if err != nil {
		return "", fmt.Errorf("read %s tip before opening pull request: %w", in.Head, err)
	}
	if tip = strings.TrimSpace(tip); tip == "" {
		return "", fmt.Errorf("forge returned empty tip for %s before opening pull request", in.Head)
	}
	return tip, nil
}

// declineAutoArmAfter marks a pull request so Merge automatically will not arm
// it, and disarms any existing arm except an explicit human arm placed at or
// after afterMS (afterMS == 0 disarms every existing arm, including pre-existing
// human arms on unreviewed releases, WP-1908 / Audit #2817.1). An arm the
// actor couldn't take off is taken off as Waypoint, whatever the refusal: the
// caller's commits must not merge by themselves (audit 5093.2).
func (s *Service) declineAutoArmAfter(ctx context.Context, actor *Actor, prID, afterMS int64) error {
	// An arm can land between the read and the decline (a sync's autoArm, a
	// webhook): the decline then changes no row, so the pull request is read
	// again and that arm taken off, never left on (audit 5311.2).
	for try := 0; try < 3; try++ {
		cur, err := s.prByID(ctx, s.db.R, prID)
		if err != nil {
			return err
		}
		if humanArmedAfter(cur, afterMS) {
			return nil
		}
		if cur.ArmedAt != nil {
			derr := s.DisarmMerge(ctx, actor, prID)
			if derr != nil {
				derr = s.DisarmMerge(ctx, SystemActor(), prID)
			}
			return derr
		}
		if cur.armDeclined == 1 {
			return nil
		}
		var declined int64
		err = s.write(ctx, SystemActor(), func(t *tx) error {
			res, err := t.ExecContext(ctx, `UPDATE pull_requests SET arm_declined = 1 WHERE id = ? AND armed_at IS NULL`, prID)
			if err != nil {
				return err
			}
			declined, err = res.RowsAffected()
			return err
		})
		if err != nil || declined > 0 {
			return err
		}
	}
	return fmt.Errorf("pull request %d was armed again each time Waypoint declined merge when ready on it", prID)
}

// disarmBlocked takes merge when ready off the open pull request of a branch
// whose ship a pre-ship gate blocked, so the blocked commits don't merge by
// themselves, and says what it did, for the refusal. Another task's pull
// request is disarmed too when armed, its head being those commits, but the
// refusal names whose it was (audit 2467.12); unarmed, it is left alone.
func (s *Service) disarmBlocked(ctx context.Context, actor *Actor, prID int64, task string) string {
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		s.log.WarnContext(ctx, "read the pull request of a blocked ship", "pr", prID, "err", err)
		return ""
	}
	others := s.otherTasks(ctx, actor, prID, task)
	armed := pr.ArmedAt != nil
	if others != nil && !armed {
		return ""
	}
	err = s.DisarmMerge(ctx, actor, prID)
	if err != nil {
		err = s.DisarmMerge(ctx, SystemActor(), prID)
	}
	whose := fmt.Sprintf("#%d", pr.Number)
	if others != nil {
		whose += ", " + strings.Join(others, ", ") + "'s pull request"
	}
	switch {
	case err != nil:
		s.log.WarnContext(ctx, "disarm merge after pre-ship quality gate block", "pr", prID, "err", err)
		return fmt.Sprintf(" (couldn't take merge when ready off %s: %v)", whose, err)
	case armed:
		return fmt.Sprintf(" (took merge when ready off %s)", whose)
	}
	return ""
}

// openPRBudget bounds the forge calls of opening a pull request, so the
// API answers within the CLI's minute even when every call is slow.
const openPRBudget = 50 * time.Second

// openOnForge is the open pull request from head into base the forge
// lists, or nil: one opened by an attempt whose answer never came.
func (s *Service) openOnForge(ctx context.Context, f *Forge, repo, head, base string) *ForgePR {
	var prs []*ForgePR
	if hf, ok := s.Forges.(ForgeHeadPRFinder); ok {
		list, err := hf.OpenPRsFromHead(ctx, f, repo, head)
		if err != nil {
			return nil
		}
		prs = list
	} else if pl, ok := s.Forges.(ForgePRLister); ok {
		list, err := pl.ListPRs(ctx, f, repo)
		if err != nil {
			return nil
		}
		prs = list
	} else {
		return nil
	}
	for _, fp := range prs {
		if fp.HeadRef == head && fp.BaseRef == base && (fp.State == "open" || fp.State == "draft") &&
			!isForkPR(fp, repo) {
			return fp
		}
	}
	return nil
}

// unreviewedRelease says whether in opens a pull request whose pre-PR
// adversarial review didn't run, which nothing arms on its own (WP-1908):
// Waypoint's own release of a round that didn't complete, or a non-skip ship
// whose newest pre-PR round carries a legacy pre-WP-2393 quota_unreviewed
// marker (WP-1380). An agent's explicit --skip-review (ShipSkip) arms cleanly
// per WP:R-677 / WP-ADR176. Since WP-2393, quota-blocked pre-PR ships defer
// with a follow-up task instead of opening an unreviewed PR, and shipOpen
// defers a legacy row with no pull request open the same way; this reader
// stays for a non-skip ship on a legacy row whose pull request was already
// open.
// why is for the agent's own ship; Waypoint's release says its own in shipArm.
func (s *Service) unreviewedRelease(ctx context.Context, in OpenPRInput, repo string) (unarmed bool, why string) {
	if in.byWaypoint {
		return in.Review == ShipSkip, ""
	}
	if in.Review == ShipSkip {
		return false, ""
	}
	var missed string
	err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(json_extract(before_pr, '$.quota_unreviewed'), '') FROM work_log
		WHERE kind = 'review' AND before_pr != '' AND json_valid(before_pr)
			AND lower(coalesce(json_extract(before_pr, '$.repo'), '')) = lower(?)
			AND coalesce(json_extract(before_pr, '$.branch'), '') = ?
		ORDER BY id DESC LIMIT 1`, repo, in.Head).Scan(&missed)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, ""
	case err != nil:
		s.log.WarnContext(ctx, "read whether a usage limit kept the branch's review from running", "repo", repo, "branch", in.Head, "err", err)
		return true, "couldn't read whether a usage limit kept its adversarial review from running; kept unarmed"
	case missed == "":
		return false, ""
	}
	return true, "its adversarial review didn't run (" + missed + "); a person reviews it and arms or merges it"
}

// recordOpened stores a pull request just opened and remembers an agent as
// its author. One adopted (found already open on the forge) may be a person's,
// so naming its agent is audited as pr.adopt, never pr.open: agent supersede
// trusts the one and distrusts the other (agentOpenRecord). unarmed keeps
// Merge automatically off it.
func (s *Service) recordOpened(ctx context.Context, actor *Actor, projectID int64, f *Forge, repo string, fp *ForgePR, adopted bool, stackedOn int, unarmed bool) (int64, error) {
	rec := fp
	if unarmed {
		cp := *fp
		cp.declineArm = true
		rec = &cp
	}
	pr, err := s.recordPR(ctx, f, repo, rec, true)
	if err != nil {
		return 0, err
	}
	if unarmed {
		if err := s.declineAutoArmAfter(ctx, actor, pr.ID, 0); err != nil {
			return 0, err
		}
	}
	agent := actor.AgentName()
	if agent != "" && adopted && fp.Author != "" {
		var n int
		if err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM pull_requests WHERE forge_id = ? AND agent != '' AND forge_author = ? COLLATE NOCASE AND id != ?`, f.ID, fp.Author, pr.ID).Scan(&n); err != nil {
			return 0, err
		}
		if n == 0 {
			agent = ""
		}
	}
	if agent != "" {
		detail := "opened “" + excerpt(pr.Title, 120) + "”"
		if pr.BaseRef != "" {
			detail += " into " + pr.BaseRef
			if stackedOn != 0 {
				detail += fmt.Sprintf(" (stacked on #%d)", stackedOn)
			}
		}
		err = s.write(ctx, actor, func(t *tx) error {
			res, err := t.ExecContext(ctx, `UPDATE pull_requests SET agent = ? WHERE id = ? AND agent = ''`, agent, pr.ID)
			if err != nil {
				return err
			}
			if !adopted && actor != nil && actor.Session != 0 {
				if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET session_id = coalesce(session_id, ?) WHERE id = ?`, actor.Session, pr.ID); err != nil {
					return err
				}
			}
			action := "pr.open"
			if adopted {
				// One its description already named is left as it was.
				if n, err := res.RowsAffected(); err != nil || n == 0 {
					return err
				}
				action, detail = "pr.adopt", "found already open: “"+excerpt(pr.Title, 120)+"”"
			}
			t.audit(AuditEntry{Action: action, Category: AuditControl, ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
				Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL, Detail: detail, About: agent})
			return nil
		})
		if err != nil {
			return 0, err
		}
	}
	s.afterPRRecorded(ctx, f, pr)
	return pr.ID, nil
}

// reviewFirstOnce is reviewFirst, asked once more when another ship of the
// same task changed its round in the same moment (ErrConflict): the second
// read sees where that one left it, so the session never has to run the
// same command again to find out (WP-1370).
func (s *Service) reviewFirstOnce(ctx context.Context, actor *Actor, p *Project, in OpenPRInput, repo, head, base string, existingPR int64) (bool, string, string, error) {
	open, held, notice, err := s.reviewFirst(ctx, actor, p, in, repo, head, base, existingPR)
	if errors.Is(err, ErrConflict) {
		*in.facts = shipFacts{holdOnly: in.holdOnly}
		open, held, notice, err = s.reviewFirst(ctx, actor, p, in, repo, head, base, existingPR)
	}
	return open, held, notice, err
}

// reviewedRound says whether the pull request opens after a review round of
// this ship's own run (run, the session's open run of the task: a round of an
// earlier run says nothing of this change) whose audit ran (it ended done),
// and whose completeness check, run with that audit (not left to another
// audit of the round: ranWithoutPanel), was asked about every note the task puts off
// as the notes stand now. The round's panel is fixed when its audit is
// requested, so notes written after that, or a round made before the notes
// were handed over, leave this false and the open shows them itself
// (WP-1370). A run that resumed an earlier run's round counts as unreviewed:
// the block is shown again, which is the safe side.
func (s *Service) reviewedRound(ctx context.Context, issueID, run int64, branch string) bool {
	if run == 0 {
		return false
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? AND run_id = ? AND before_pr != ''
		AND json_extract(before_pr, '$.branch') = ? AND state IN ('running', 'done') ORDER BY id DESC`, issueID, run, branch)
	if err != nil {
		return false
	}
	var rounds []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			rounds = append(rounds, id)
		}
	}
	_ = rows.Close()
	leads := s.putOffLeads(ctx, issueID)
	for _, id := range rounds {
		aid, err := s.effectiveRoundAuditID(ctx, s.db.R, id)
		if err != nil {
			s.log.WarnContext(ctx, "read a round's effective audit", "round", id, "err", err)
			continue
		}
		if aid == 0 {
			continue
		}
		au, err := s.auditRow(ctx, aid)
		if err != nil || au.Status != AuditDone {
			continue
		}
		// The panel an audit asks for is on its row, but its job may have run
		// without it (yielded to another audit of the round via
		// roundPanelHeldElsewhereQ, or omitted for exhausted Claude quota):
		// then its completeness check asked nothing (audit 4635.2, WP-2514).
		ranBare, err := s.ranWithoutPanel(ctx, au)
		if err != nil {
			s.log.WarnContext(ctx, "read whether a round's audit ran its panel", "round", id, "audit", aid, "err", err)
			continue
		}
		ask := ""
		if au.Helpers != nil && !ranBare {
			for _, c := range au.Helpers.Panel {
				if c.Name == "complete" {
					ask = c.Ask
				}
			}
		}
		asked := true
		for _, l := range leads {
			asked = asked && strings.Contains(ask, l)
		}
		if asked {
			return true
		}
	}
	return false
}

// refuseDiagnoseShip refuses a ship for a task on a diagnose round.
func (s *Service) refuseDiagnoseShip(ctx context.Context, actor *Actor, refs []string) error {
	for _, ref := range refs {
		if ref == "" {
			continue
		}
		i, _, err := s.getIssueFor(ctx, s.db.R, actor, ref, RoleEditor, false)
		if err != nil {
			if !missingOrDenied(err) && !IsInvalid(err) {
				return err
			}
			continue
		}
		o, err := s.objectiveRow(ctx, s.db.R, i.ID)
		if err != nil {
			return err
		}
		if o != nil && o.diagnoseRound() {
			return invalid("%s's round %d is a diagnose round, which ships no code: record the diagnosis first (wp objective diagnose %s -f FILE). The same round then reopens as a work round, and that is the round to ship in. A person can skip the diagnosis with wp objective next %s",
				i.Key, o.Round, i.Key, i.Key)
		}
	}
	return nil
}

// CheckShipTasks is what wp ship A B asks before it commits or pushes
// anything: the open's own checks of the tasks (shipAlso and the diagnose
// round), so the CLI keeps no copy of them that could drift (WP-1426). Every
// key is checked as an extra task, the first one too.
func (s *Service) CheckShipTasks(ctx context.Context, actor *Actor, project string, keys []string) error {
	if actor == nil || actor.User == nil {
		return ErrUnauthorized
	}
	if err := actor.Need(PermPullsWrite); err != nil {
		return err
	}
	p, err := s.projectByRef(ctx, s.db.R, project)
	if err != nil {
		return err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleEditor); err != nil {
		return err
	}
	in := OpenPRInput{Also: keys}
	if err := s.shipAlso(ctx, actor, p, &in); err != nil {
		return err
	}
	return s.refuseDiagnoseShip(ctx, actor, in.Also)
}

// maxShipTasks is the most tasks one pull request is shipped for: the
// relation graph links a pull request naming more than six only to the task
// it was opened for (WP-ADR120), so a seventh would be linked and not related.
const maxShipTasks = 6

// shipAlso checks the extra tasks of wp ship A B before anything is opened:
// each is a task the actor can edit, is open and is in the project, and
// with the first they are at most maxShipTasks. It leaves in.Also as the
// tasks' own keys, without repeats or the first task. Each error says which
// key and what to run.
func (s *Service) shipAlso(ctx context.Context, actor *Actor, p *Project, in *OpenPRInput) error {
	if len(in.Also) == 0 {
		return nil
	}
	seen := map[string]bool{}
	for _, k := range []string{in.Issue, in.For} {
		if k = strings.ToUpper(strings.TrimSpace(k)); k != "" {
			seen[k] = true
		}
	}
	var keys []string
	for _, ref := range in.Also {
		ref = strings.ToUpper(strings.TrimSpace(ref))
		if ref == "" || seen[ref] {
			continue
		}
		i, _, err := s.getIssueFor(ctx, s.db.R, actor, ref, RoleEditor, false)
		if err != nil {
			// Only an answer about the key is a refusal of it: a read that
			// failed or was cancelled is returned, and tried again.
			if !missingOrDenied(err) && !IsInvalid(err) {
				return err
			}
			if errors.Is(err, ErrForbidden) {
				return permanentShip("you don't have edit access to %s, so you can't ship this change for it: get the editor role on its project, or leave it out of wp ship", ref)
			}
			return permanentShip("%s isn't a task you can ship this change for: check it with wp show %s, or leave it out of wp ship", ref, ref)
		}
		key := i.Key
		switch {
		case seen[strings.ToUpper(key)]:
			continue
		case i.ProjectID != p.ID:
			return permanentShip("%s isn't in %s, and one pull request is in one project: leave it out of wp ship and run wp ship %s from its own branch", key, p.Key, key)
		case i.Closed():
			return invalid("%s is closed: reopen it first (wp edit %s --status \"To Do\") if this change does it, or leave it out of wp ship", key, key)
		}
		seen[strings.ToUpper(key)] = true
		keys = append(keys, key)
	}
	if len(seen) > maxShipTasks {
		return permanentShip("a pull request is shipped for at most %d tasks (%d named): ship the rest with their own wp ship from their own branches", maxShipTasks, len(seen))
	}
	in.Also = keys
	return nil
}
