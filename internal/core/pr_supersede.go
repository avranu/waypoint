package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

const (
	maxSupersedeBy         = 20
	supersededBotRunPrefix = "Superseded by "
)

type prCloser interface {
	ClosePR(ctx context.Context, f *Forge, repo string, number int) error
}

// SupersedeTarget names a replacement pull request (same repo when Repo is "").
type SupersedeTarget struct {
	Repo   string `json:"repo,omitempty"`
	Number int    `json:"number"`
}

// SupersedePRInput is what wp pr supersede takes (WP-2157).
type SupersedePRInput struct {
	// By names one or more replacement pull requests.
	By []SupersedeTarget `json:"by"`
	// KeepOpen leaves the pull request open on the forge instead of closing it.
	KeepOpen bool `json:"keep_open,omitempty"`
	// Note is an optional explanation added to the forge comment and audit log.
	Note string `json:"note,omitempty"`
}

// SupersedePRResult reports what SupersedePullRequest did.
type SupersedePRResult struct {
	PR              *PRDetail `json:"pr"`
	Disarmed        bool      `json:"disarmed"`
	StoppedBabysit  bool      `json:"stopped_babysit"`
	CancelledAudits int       `json:"cancelled_audits"`
	CancelledRuns   int       `json:"cancelled_runs"`
	Commented       bool      `json:"commented"`
	Closed          bool      `json:"closed"`
	Warning         string    `json:"warning,omitempty"`
}

// SupersedePullRequest marks prID as replaced by in.By (WP-2157): it disarms
// auto-merge and declines future auto-arming, leaves the merge queue, clears
// draft-first promotion, stops babysitting (cancelling any active round job),
// cancels queued/running PR audits (without waiving them) and bot review runs,
// posts a comment on the forge, and closes the pull request on the forge unless
// in.KeepOpen is set. An actor that writes as an agent (WritesAsAgent: an
// agent, or a person's token in an agent's shell, session or automation) may
// supersede only what agentSupersedeRule admits, by the replacements its rule
// allows, and cancels only automatic PR audits; it can't unsupersede.
func (s *Service) SupersedePullRequest(ctx context.Context, actor *Actor, prID int64, in SupersedePRInput) (*SupersedePRResult, error) {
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
	// Anything that isn't a person's own act (an agent, or a person's token in
	// an agent's shell, session or automation) is held to the agent rules.
	asAgent := actor.WritesAsAgent()
	var agentForge *Forge
	var botLogin string
	var rule agentSupersedeRule
	if asAgent {
		if agentForge, botLogin, rule, err = s.prepareAgentSupersede(ctx, pr); err != nil {
			return nil, err
		}
	}
	if pr.State == "merged" {
		return nil, invalid("this pull request is already merged")
	}
	if len(in.By) == 0 {
		return nil, invalid("name at least one replacement pull request (--by)")
	}
	if len(in.By) > maxSupersedeBy {
		return nil, invalid("at most %d replacement pull requests may be named", maxSupersedeBy)
	}

	vis, visArgs := prVisible(actor, 0)
	refs := make([]SupersededRef, 0, len(in.By))
	replacements := make([]*PullRequest, 0, len(in.By))
	for _, target := range in.By {
		if target.Number <= 0 {
			return nil, invalid("replacement pull request number must be positive")
		}
		repo := cmp(strings.TrimSpace(target.Repo), pr.Repo)
		other, err := scanPR(s.db.R.QueryRowContext(ctx, `SELECT `+prCols+` FROM pull_requests WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND number = ?`,
			pr.ForgeID, repo, target.Number))
		unknown := notFound(fmt.Sprintf("pull request %s#%d (Waypoint knows only the repos attached to it)", repo, target.Number))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, unknown
		} else if err != nil {
			return nil, err
		}
		var n int
		// #nosec G202 -- vis is a fixed condition; values are bound
		if err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM pull_requests p WHERE p.id = ? AND `+vis, append([]any{other.ID}, visArgs...)...).Scan(&n); err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, unknown
		}
		if other.ID == pr.ID {
			return nil, invalid("a pull request can't supersede itself")
		}
		if other.State == "closed" {
			return nil, invalid("%s#%d is closed without merging and can't supersede #%d", other.Repo, other.Number, pr.Number)
		}
		if other.SupersededAt != nil {
			return nil, invalid("%s#%d is itself superseded and can't supersede #%d", other.Repo, other.Number, pr.Number)
		}
		if slices.ContainsFunc(refs, func(r SupersededRef) bool { return r.PRID == other.ID }) {
			continue
		}
		var apart bool
		// #nosec G202 -- the joined SQL is fixed text; values are bound
		if err := s.db.R.QueryRowContext(ctx, `SELECT `+mergeWaitApart+` FROM pull_requests o WHERE o.id = ?`,
			pr.ForgeID, pr.Repo, pr.ForgeID, pr.Repo, other.ID).Scan(&apart); err != nil {
			return nil, err
		}
		refs = append(refs, SupersededRef{PRID: other.ID, Repo: other.Repo, Number: other.Number, Apart: apart})
		replacements = append(replacements, other)
	}
	if err := rule.allows(pr, replacements); err != nil {
		return nil, err
	}

	note := strings.TrimSpace(excerpt(in.Note, 500))
	rawRefs, _ := json.Marshal(refs)
	byText := formatSupersededBy(pr.Repo, refs)
	res := &SupersedePRResult{}

	// Hold babysitLocks across the supersede write and babysit stop so an
	// in-flight babysitStepHeld (or the EvPRActivity wakeup from step 1)
	// cannot race ahead or queue a new round before babysit is stopped.
	unlockBabysit := s.babysitLocks.lock(pr.ID)

	// 1. Mark superseded, disarm, leave merge line, and clear draft-first under merge lock.
	var alreadySame bool
	var prState string
	type cancelledBotRun struct {
		id   int64
		kind string
	}
	var cancelledRuns []cancelledBotRun
	unlockMerge := forgeLocks.lock(fmt.Sprintf("merge:%d", pr.ID))
	err = s.write(ctx, actor, func(t *tx) error {
		cur, err := s.prByID(ctx, t, pr.ID)
		if err != nil {
			return err
		}
		if cur.State == "merged" {
			return invalid("this pull request is already merged")
		}
		curReplacements := make([]*PullRequest, 0, len(refs))
		for _, ref := range refs {
			other, err := s.prByID(ctx, t, ref.PRID)
			if err != nil {
				return err
			}
			if other.State == "closed" {
				return invalid("%s#%d is closed without merging and can't supersede #%d", other.Repo, other.Number, cur.Number)
			}
			if other.SupersededAt != nil {
				return invalid("%s#%d is itself superseded and can't supersede #%d", other.Repo, other.Number, cur.Number)
			}
			curReplacements = append(curReplacements, other)
		}
		if asAgent {
			// Re-decide on what the transaction reads, with the forge and bot
			// login read before it: it makes no forge calls.
			curRule, err := s.agentSupersedeRule(ctx, t, agentForge, cur, func() string { return botLogin })
			if err != nil {
				return err
			}
			if err := curRule.allows(cur, curReplacements); err != nil {
				return err
			}
			// Never let automated overlap consolidation close a ci-urgent PR into
			// a non-urgent PR without an explicit prerequisite (WP-2906, 7456.4).
			// Checked inside this write transaction so concurrent labelPRUrgent
			// and forge-webhook recordPR writes are strictly ordered without an
			// extra mutex that could deadlock with babysitLocks.
			if actor.Agent == "waypoint/pr-reconcile" && cur.urgent() {
				for _, other := range curReplacements {
					if !other.urgent() {
						if why := s.prBlockedForAutoParentQ(ctx, t, other, cur); why != "" {
							return &urgentConsolidateBlockedError{why: why}
						}
					}
				}
			}
			rule = curRule
		}
		prState = cur.State
		res.Disarmed = cur.ArmedAt != nil
		alreadySame = cur.SupersededAt != nil && sameSupersededRefs(cur.supersededBy, refs)
		hasAutoLabel := slices.ContainsFunc(cur.Labels, func(l string) bool { return strings.EqualFold(l, automergeLabel) })
		if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET
			superseded_at = coalesce(superseded_at, ?), superseded_by = ?, superseded_note = ?,
			armed_at = NULL, armed_by = NULL, armed_agent = '', armed_style = '', armed_note = '',
			armed_label = CASE WHEN armed_label = 1 OR ? THEN 2 ELSE armed_label END,
			arm_declined = 1, merge_wake_at = NULL, merge_retry_n = 0, queued_at = NULL,
			wip_auto = 0, ready_cand = 0
			WHERE id = ?`, s.nowMS(), string(rawRefs), note, hasAutoLabel, pr.ID); err != nil {
			return err
		}
		// Cancel queued/running bot runs atomically with setting superseded_at
		// so concurrent skipStaleRuns sweeps (from recordPR or claimRun) cannot
		// race and mark them 'skipped' before SupersedePullRequest cancels them
		// (WP-2491, WP-2612).
		cancelledRuns = cancelledRuns[:0]
		rrows, rerr := t.QueryContext(ctx, `UPDATE bot_runs
			SET status = 'cancelled', summary = ?, error = '', finished_at = ?, dropped_files = 0, diff_cut = 0
			WHERE pr_id = ? AND status IN ('queued', 'running')
			RETURNING id, project_id, kind`, supersededBotRunPrefix+byText+".", s.nowMS(), pr.ID)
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
		if err := closeLineSpan(ctx, t, pr.ID, s.now(), "superseded"); err != nil {
			return err
		}
		detail := fmt.Sprintf("superseded “%s” by %s", excerpt(cur.Title, 120), byText)
		if note != "" {
			detail += ": " + excerpt(note, 200)
		}
		if asAgent {
			detail += fmt.Sprintf(" [agent allowed: %s; forge author %s]", rule, cmp(cur.forgeAuthor, cmp(cur.Author, "unknown")))
		}
		t.audit(AuditEntry{Action: "pr.supersede", Category: AuditControl, ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
			Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL, Detail: detail})
		t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: "superseded", Data: map[string]any{"pr_id": pr.ID}})
		return nil
	})
	unlockMerge()
	if err != nil {
		unlockBabysit()
		return nil, err
	}

	bg := context.WithoutCancel(ctx)
	who := actorName(actor)

	// 2. Stop active or gave-up babysitting (cancelling any running round job).
	b, berr := s.latestBabysit(ctx, s.db.R, pr.ID)
	if berr == nil && b != nil && (b.Active || b.State == BabysitGaveUp) {
		if b.JobID != 0 {
			s.cancelStepJob(bg, b.JobID, fmt.Sprintf("Pull request #%d was superseded by %s (%s).", pr.Number, byText, who))
		}
		s.settleHandoffs(bg, b, pr, handoffCleared)
		if err := s.endBabysit(bg, b, pr, BabysitStopped, "superseded by "+byText); err != nil {
			s.log.WarnContext(ctx, "stop babysit for superseded pull request", "pr", pr.ID, "err", err)
		} else {
			res.StoppedBabysit = true
			s.audit(bg, actor, AuditEntry{Action: "pr.babysit", ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
				Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL, Detail: "stopped (superseded by " + byText + ")"})
			if !actor.IsAgent() || actor.Session != b.sessionID {
				s.babysitTell(bg, b, pr, "stopped", fmt.Sprintf("Waypoint stopped babysitting %s#%d: superseded by %s (%s).", pr.Repo, pr.Number, byText, who))
			}
		}
	}
	unlockBabysit()

	// 3. Cancel queued or running PR audits on this PR using the superseded
	// auto-cancel marker + request_key release so they neither count as
	// headAudited nor shadow older audits if a person later unsupersedes it.
	// Agents cancel only automatic PR audits (pr-audit:*); never AuditCheck
	// or AuditObjective.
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
		reason := supersededAuditPrefix + "pull request superseded by " + byText + "."
		jobReason := fmt.Sprintf("Pull request #%d was superseded by %s.", pr.Number, byText)
		for _, id := range auditIDs {
			if _, cerr := s.cancelAudit(bg, SystemActor(), id, reason, jobReason, true); cerr == nil {
				res.CancelledAudits++
			}
		}
	}

	// 4. Cancel contexts/jobs for the bot runs cancelled in Step 1 (plus any
	// straggler queued concurrently).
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
			s.log.WarnContext(bg, "review gate", "pull request", pr.ID, "err", gerr)
			s.markGatePending(bg, pr.ID)
		}
	}
	if rows, qerr := s.db.R.QueryContext(ctx, `SELECT id FROM bot_runs WHERE pr_id = ? AND status IN ('queued', 'running') ORDER BY id`, pr.ID); qerr == nil {
		var runIDs []int64
		for rows.Next() {
			var id int64
			if rows.Scan(&id) == nil {
				runIDs = append(runIDs, id)
			}
		}
		_ = rows.Close()
		for _, id := range runIDs {
			ended, cerr := s.endBotRun(bg, id, "cancelled", supersededBotRunPrefix+byText+".", "", nil, "")
			if cerr == nil && ended {
				s.botMu.Lock()
				if cancel := s.botCancels[id]; cancel != nil {
					cancel()
				}
				s.botMu.Unlock()
				s.cancelBotRunJobs(bg, id)
				res.CancelledRuns++
			}
		}
	}

	// 5. Post forge comment and optionally close on the forge (outside locks and s.write).
	var warnings []string
	f, ferr := s.forgeByID(ctx, pr.ForgeID)
	if ferr != nil {
		warnings = append(warnings, "could not look up forge: "+ferr.Error())
	} else {
		needComment := !alreadySame
		if !needComment {
			var prior int
			if s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM pr_events WHERE pr_id = ? AND own = 1 AND body LIKE 'Superseded by %'`, pr.ID).Scan(&prior) == nil && prior == 0 {
				needComment = true
			}
		}
		if needComment {
			if prc, ok := s.Forges.(ForgePRs); ok {
				comment := "Superseded by " + byText + "."
				if note != "" {
					comment += "\n\n" + note
				}
				c, cerr := prc.PostPRComment(ctx, f, pr.Repo, pr.Number, comment)
				if cerr != nil {
					s.log.WarnContext(ctx, "post supersede comment on forge", "repo", pr.Repo, "number", pr.Number, "err", cerr)
					warnings = append(warnings, "could not post forge comment: "+cerr.Error())
				} else {
					res.Commented = true
					s.noteOwnComment(bg, pr.ID, c, 0, "", "")
				}
			}
		}
		if !in.KeepOpen && prState != "closed" {
			if cl, ok := s.Forges.(prCloser); ok {
				if cerr := cl.ClosePR(ctx, f, pr.Repo, pr.Number); cerr != nil {
					s.log.WarnContext(ctx, "close superseded pull request on forge", "repo", pr.Repo, "number", pr.Number, "err", cerr)
					warnings = append(warnings, "could not close on the forge (left open and disarmed): "+cerr.Error())
				} else {
					res.Closed = true
					recordedClosed := false
					if prc, ok := s.Forges.(ForgePRs); ok {
						if fresh, gerr := prc.GetPR(bg, f, pr.Repo, pr.Number); gerr == nil && fresh != nil && fresh.State == "closed" {
							rec, rerr := s.recordPR(bg, f, pr.Repo, fresh, false)
							if rerr != nil {
								s.log.WarnContext(ctx, "record closed superseded pull request", "repo", pr.Repo, "number", pr.Number, "err", rerr)
							} else {
								recordedClosed = true
							}
							title := fresh.Title
							if fresh.botSkippedText && rec != nil {
								title = rec.Title
							}
							s.applyLinkState(bg, fresh.URL, s.linkItem(bg, f, &ForgeItem{Number: fresh.Number, Title: title, State: fresh.State, URL: fresh.URL, IsPR: true, Author: fresh.Author}))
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
							s.log.WarnContext(ctx, "mark superseded pull request closed", "repo", pr.Repo, "number", pr.Number, "err", werr)
						}
						s.nudgeMergeWaiters(bg, pr)
						s.clearPRAuditDeferred(bg, pr.ID)
					}
				}
			} else {
				warnings = append(warnings, "this forge client can't close pull requests; left open and disarmed")
			}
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

// UnsupersedePullRequest clears the superseded state on a pull request
// (WP-2157). Only a person may clear it so an agent cannot use supersede +
// unsupersede to cancel running reviews or lift review-comment holds.
func (s *Service) UnsupersedePullRequest(ctx context.Context, actor *Actor, prID int64) (*PRDetail, error) {
	if err := actor.Need(PermPullsWrite); err != nil {
		return nil, err
	}
	if actor.WritesAsAgent() {
		return nil, forbidden("only a person can clear a superseded pull request")
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return nil, err
	}
	projectID, err := s.mayEditPRIn(ctx, actor, pr)
	if err != nil {
		return nil, err
	}
	unlock := forgeLocks.lock(fmt.Sprintf("merge:%d", pr.ID))
	err = s.write(ctx, actor, func(t *tx) error {
		cur, err := s.prByID(ctx, t, pr.ID)
		if err != nil {
			return err
		}
		if cur.SupersededAt == nil {
			return nil
		}
		if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET superseded_at = NULL, superseded_by = '', superseded_note = '' WHERE id = ?`, pr.ID); err != nil {
			return err
		}
		t.audit(AuditEntry{Action: "pr.unsupersede", Category: AuditControl, ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
			Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL, Detail: "cleared superseded state on “" + excerpt(cur.Title, 120) + "”"})
		t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: "unsuperseded", Data: map[string]any{"pr_id": pr.ID}})
		return nil
	})
	unlock()
	if err != nil {
		return nil, err
	}
	return s.GetPullRequest(ctx, actor, pr.ID)
}

func sameSupersededRefs(a, b []SupersededRef) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].PRID != b[i].PRID || !strings.EqualFold(a[i].Repo, b[i].Repo) || a[i].Number != b[i].Number {
			return false
		}
	}
	return true
}

// filterVisibleSuperseded strips cross-repo replacement refs the actor cannot
// see so PRDetail / PRList never leak pull requests from hidden projects.
func (s *Service) filterVisibleSuperseded(ctx context.Context, actor *Actor, prs []*PRSummary) error {
	var checkIDs []any
	seen := map[int64]bool{}
	for _, p := range prs {
		for _, r := range p.SupersededBy {
			if r.PRID != 0 && !strings.EqualFold(r.Repo, p.Repo) && !seen[r.PRID] {
				seen[r.PRID] = true
				checkIDs = append(checkIDs, r.PRID)
			}
		}
	}
	if len(checkIDs) == 0 {
		return nil
	}
	vis, visArgs := prVisible(actor, 0)
	args := append(checkIDs, visArgs...)
	// #nosec G202 -- idList and vis are fixed SQL fragments; values are bound
	rows, err := s.db.R.QueryContext(ctx, `SELECT p.id FROM pull_requests p WHERE p.id IN (`+idList(len(checkIDs))+`) AND `+vis, args...)
	if err != nil {
		return err
	}
	visible := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		visible[id] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, p := range prs {
		if len(p.SupersededBy) == 0 {
			continue
		}
		var kept []SupersededRef
		for _, r := range p.SupersededBy {
			if strings.EqualFold(r.Repo, p.Repo) || r.PRID == 0 || visible[r.PRID] {
				kept = append(kept, r)
			}
		}
		p.SupersededBy = kept
	}
	return nil
}

// Why an agent may not supersede a pull request (WP-2157, WP-2278). Each
// names its reason, so an agent knows whether anything it could do would help.
var (
	errAgentSupersedeNotAgents = kernel.Forbidden("agents supersede only pull requests an agent opened or an agent or bot account wrote; a person supersedes this one")
	errAgentSupersedeForeign   = kernel.Forbidden("this pull request comes from outside, a fork or a mirror, so a person supersedes it")
	errAgentSupersedePerson    = kernel.Forbidden("this pull request's forge login is a person's alone (no agent writes as it), so a person supersedes it")
)

// agentSupersedeRule is what lets an agent supersede a pull request, and so
// which replacements it may name. It is recorded in the audit row.
type agentSupersedeRule string

const (
	// agentRuleOpened: Waypoint opened it for an agent (recordOpened).
	agentRuleOpened agentSupersedeRule = "opened by an agent through Waypoint"
	// agentRuleAttributed: its description names a coding agent, under a
	// login agents also write as.
	agentRuleAttributed agentSupersedeRule = "agent-attributed pull request"
	// agentRuleAccount: the forge says an agent or bot account opened it.
	agentRuleAccount agentSupersedeRule = "agent or bot account"
)

// allows checks the replacements against the rule: an agent or bot account's
// pull request (which nothing ties to an agent's own work) is replaced only by
// one in its own repo; the others by any the agent can see.
func (r agentSupersedeRule) allows(pr *PullRequest, replacements []*PullRequest) error {
	if r != agentRuleAccount {
		return nil
	}
	for _, other := range replacements {
		if !strings.EqualFold(other.Repo, pr.Repo) {
			return kernel.Forbidden("an agent supersedes this pull request only by ones in %s", pr.Repo)
		}
	}
	return nil
}

// isTrustedBotLogin matches accounts that cannot be confused with ordinary
// person logins: GitHub App "[bot]" accounts and the exact automation logins
// in supersedeTrustedBots. Unlike isBotLogin, "-bot"/"_bot" suffixes and
// prefix variants are not trusted (WP-947); a custom bot account is listed in
// forge_people as an agent account (user_id NULL).
func isTrustedBotLogin(login string) bool {
	l := strings.ToLower(strings.TrimSpace(login))
	if name, ok := strings.CutSuffix(l, "[bot]"); ok {
		return name != ""
	}
	return slices.Contains(supersedeTrustedBots, l)
}

// supersedeTrustedBots are the logins agents may supersede the pull requests
// of without their being listed in forge_people. It is its own list, not
// knownBots: widening what counts as a bot's comment mustn't widen this.
var supersedeTrustedBots = []string{"renovate", "dependabot", "github-actions", "forgejo-actions", "llm-review", "automerge", "release-please"}

// agentOpenRecord reads recordOpened's audit rows, written in the transaction
// that names the agent. opened: Waypoint opened pr for an agent. adopted: pr's
// agent name came from an agent's ship finding it already open, so it says
// nothing of who opened it.
func agentOpenRecord(ctx context.Context, q kernel.Queryer, prID int64) (opened, adopted bool, err error) {
	err = q.QueryRowContext(ctx, `SELECT coalesce(max(action = 'pr.open'), 0), coalesce(max(action = 'pr.adopt'), 0) FROM audit_log
		WHERE action IN ('pr.open', 'pr.adopt') AND target_type = 'pr' AND target_id = ? AND about_agent != ''`, prID).Scan(&opened, &adopted)
	return opened, adopted, err
}

// prepareAgentSupersede decides, outside any write transaction, whether an
// agent may supersede pr. It returns the bot token's login when the decision
// needed it, for the re-check in the transaction, which makes no forge calls.
func (s *Service) prepareAgentSupersede(ctx context.Context, pr *PullRequest) (f *Forge, botLogin string, rule agentSupersedeRule, err error) {
	if f, err = s.forgeByID(ctx, pr.ForgeID); err != nil {
		return nil, "", "", err
	}
	rule, err = s.agentSupersedeRule(ctx, s.db.R, f, pr, func() string {
		botLogin = s.forgeBotLogin(ctx, f)
		return botLogin
	})
	return f, botLogin, rule, err
}

// agentSupersedeRule decides whether an agent may supersede pr (WP-2157,
// WP-2278), and by which rule. Who opened a pull request is taken only from
// what an agent can't write: Waypoint's record that it opened it for an
// agent, the forge's author and forge_people. A coding-agent line in the
// description counts only under a login agents also write as (listed in
// forge_people and not person_only), as only there is it known that an agent
// may have written it.
//
// Outside, mirror-account, fork and spoofed-author pull requests are always a
// person's. Otherwise an agent may supersede one
//  1. Waypoint opened for an agent (agentRuleOpened);
//  2. whose description names a coding agent, if its login is listed and not
//     person_only and its agent name didn't come from adopting it
//     (agentRuleAttributed);
//  3. opened in its own repo by a forge agent account (forge_people, no
//     user), the forge's dedicated bot token's account, or a trusted bot
//     login (isTrustedBotLogin) not mapped to a person (agentRuleAccount).
//
// botLogin is asked for the bot token's login only when rule 3 needs it.
func (s *Service) agentSupersedeRule(ctx context.Context, q kernel.Queryer, f *Forge, pr *PullRequest, botLogin func() string) (agentSupersedeRule, error) {
	author := strings.TrimSpace(pr.forgeAuthor)
	switch {
	case pr.Outside,
		f.MirrorAccount != "" && (strings.EqualFold(author, f.MirrorAccount) || strings.EqualFold(strings.TrimSpace(pr.Author), f.MirrorAccount)),
		author != "" && pr.Author != "" && !strings.EqualFold(strings.TrimSpace(pr.Author), author),
		pr.headRepo != "" && !strings.EqualFold(pr.headRepo, pr.Repo):
		return "", errAgentSupersedeForeign
	}
	opened, adopted, err := agentOpenRecord(ctx, q, pr.ID)
	if err != nil {
		return "", err
	}
	if opened {
		return agentRuleOpened, nil
	}
	kind, personOnly, err := s.forgeAccountErr(ctx, q, f, cmp(author, pr.Author))
	if err != nil {
		return "", err
	}
	if kind == forgeLoginPerson && personOnly {
		return "", errAgentSupersedePerson
	}
	if pr.Agent != "" && !adopted && kind != forgeLoginOutside {
		return agentRuleAttributed, nil
	}
	// The forge's own word on who opened it, from its own repo.
	if pr.headRepo == "" || author == "" {
		return "", errAgentSupersedeNotAgents
	}
	switch kind {
	case forgeLoginAgentAcct:
		return agentRuleAccount, nil
	case forgeLoginPerson:
		return "", errAgentSupersedeNotAgents
	}
	if isTrustedBotLogin(author) {
		return agentRuleAccount, nil
	}
	// Only a dedicated bot token's account is known to be Waypoint's own: the
	// main token is often a person's.
	if f.botToken == "" {
		return "", errAgentSupersedeNotAgents
	}
	switch bot := botLogin(); {
	case bot == "":
		return "", kernel.Invalid("couldn't read the account of the forge's bot token, so whether it opened this pull request is unknown; try again later")
	case strings.EqualFold(author, bot):
		return agentRuleAccount, nil
	}
	return "", errAgentSupersedeNotAgents
}
