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

	"git.jmann.me/claude/waypoint/internal/core/auditreject"
	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/pipeline"
	"git.jmann.me/claude/waypoint/internal/core/strength"
	"git.jmann.me/claude/waypoint/internal/core/udiff"
)

const (
	// auditWaitMax is how long after a runner took it an audit still holds
	// the babysitter and the merge back; auditQueueWait is how long one no
	// runner has taken yet does. A busy runner (one job at a time, a babysit
	// round on it) must not stall a pull request: the feature fails open.
	auditWaitMax   = 5 * time.Hour
	auditQueueWait = 15 * time.Minute
	// prAuditKey makes the request once for a pull request's head;
	// prAuditSecondKey is its side-by-side first-head pair from a different
	// model family when the audit chain (or multi-model council config) has one
	// (WP-1938, WP-2037).
	prAuditKey       = "pr-audit:%d:%s"
	prAuditSecondKey = "pr-audit:%d:%s:2"
	// supersededAuditPrefix begins the cancellation error on PR audits
	// auto-cancelled by a push so newestOf skips them instead of letting them
	// hide an earlier done audit's findings (WP-2153).
	supersededAuditPrefix = "Superseded by push to "
	// AuditFootprint is the purpose of the drift guard's check (WP-440):
	// not the pull request's audit, so it neither stands in for one at a
	// head nor hides one's findings.
	AuditFootprint = "footprint"
	// AuditCheck is the purpose of a review round's check of the findings
	// its session rejected or fixed (checkMarks, WP-1320): like a footprint
	// check, never the pull request's audit.
	AuditCheck = "check"

	// verifyAuditRetryCooldown is how long a failed verifying follow-up audit
	// cools down before Waypoint retries it automatically while an agent-marked
	// fix still holds the merge gate (a quota-limited one waits
	// verifyLimitedRetryAfter instead).
	verifyAuditRetryCooldown = 30 * time.Minute
	verifyAuditMaxRetries    = 2

	// verifyLimitedRetryAfter is how long after a verifying follow-up audit
	// ended limited (every model out of quota) Waypoint tries again: the audit
	// records when the soonest model is back only in its error text, so this
	// is a fixed wait, never shorter than verifyAuditRetryCooldown (WP-2337).
	// It is also the longest wait between the retries of any other outage
	// (verifyOutageWait).
	verifyLimitedRetryAfter = 6 * time.Hour
	// verifyOutageAskAfter is how many retries of one pull request head's
	// change may end in an outage (limited, or failed with verifyAuditOutage)
	// before its hold asks a person. The retries go on: the next one is what
	// finds the provider back (WP-2457). An outage doesn't count against
	// verifyAuditMaxRetries.
	verifyOutageAskAfter = 4
)

// auditStartsRound: a finding of this severity, still to do, is work for a
// babysitting round. A low one goes in the packet but starts nothing.
func auditStartsRound(severity string) bool {
	return severity == "critical" || severity == "high" || severity == "medium"
}

// auditHoldsMerge: a finding of this severity, still to do, holds the merge.
func auditHoldsMerge(severity string) bool { return severity == "critical" || severity == "high" }

// onPRAudit is dispatch's part: a pull request opened or marked ready gets
// its audit, a push cancels superseded PR audits when staleness is reliably
// detectable (WP-2153), and news of an audit moves its pull request on.
func (s *Service) onPRAudit(ctx context.Context, e *Event) {
	switch {
	case e.Kind == EvPRUpdated && e.New == "opened", e.Kind == EvPRActivity && e.New == "ready":
		prID := eventPRID(e)
		if prID == 0 || e.ProjectID == 0 {
			return
		}
		if p, err := s.projectByID(ctx, s.db.R, e.ProjectID); err != nil || !p.Settings.AuditPRs || p.Archived {
			return
		}
		s.requestPRAudit(context.WithoutCancel(ctx), prID)
	case e.Kind == EvPRActivity && e.New == "pushed":
		if prID := eventPRID(e); prID != 0 {
			s.goBG(func() {
				bg := withoutLineLocks(context.WithoutCancel(ctx))
				s.cancelSupersededPRAudits(bg, prID)
				s.requestVerifyingFollowUpAudit(bg, prID)
			})
		}
	case e.Kind == EvCodeAudit:
		ended := e.Field == "" && e.Old != e.New && slices.Contains([]string{AuditDone, AuditFailed, AuditLimited, AuditCancelled}, e.New)
		if e.Field != "findings" && e.Field != "pr" && !ended {
			return
		}
		id, _ := e.Data["audit"].(int64)
		var prID int64
		var handed bool
		var reqKey, purpose string
		if id == 0 || s.db.R.QueryRowContext(ctx, `SELECT coalesce(pr_id, 0), purpose = '' AND request_key NOT LIKE 'pr-audit:%'
				AND (request_key LIKE 'review-round:%'
					OR EXISTS (SELECT 1 FROM work_log w WHERE w.kind = 'review' AND w.audit_id = code_audits.id)),
				coalesce(request_key, ''), purpose
			FROM code_audits WHERE id = ?`, id).Scan(&prID, &handed, &reqKey, &purpose) != nil {
			return
		}
		if prID == 0 {
			if (ended && e.New == AuditDone) || e.Field == "findings" {
				if matchPRs := s.matchingOpenPRsForAudit(ctx, id); len(matchPRs) > 0 {
					s.goBG(func() {
						bg := withoutLineLocks(context.WithoutCancel(ctx))
						for _, mID := range matchPRs {
							s.maybeAutoMerge(bg, mID)
						}
					})
				}
			}
			return
		}
		if ended && handed && (e.New == AuditFailed || e.New == AuditLimited || e.New == AuditDone) && e.ProjectID != 0 {
			if p, err := s.projectByID(ctx, s.db.R, e.ProjectID); err == nil && p.Settings.AuditPRs && !p.Archived {
				s.requestPRAudit(context.WithoutCancel(ctx), prID)
			}
		}
		s.goBG(func() {
			bg := withoutLineLocks(context.WithoutCancel(ctx))
			if ended {
				s.wakePRAuditPeerSync(bg, reqKey)
			}
			if e.Field == "findings" || e.Field == "pr" || (ended && (purpose != "" || (e.New != AuditFailed && e.New != AuditLimited))) {
				s.requestVerifyingFollowUpAudit(bg, prID)
			}
			s.maybeAutoMerge(bg, prID)
		})
	}
}

func prAuditDeferredKey(prID int64) string {
	return fmt.Sprintf("pr_audit_deferred:%d", prID)
}

func (s *Service) prAuditDeferred(ctx context.Context, prID int64) (bool, error) {
	v, err := s.serverSetting(ctx, s.db.R, prAuditDeferredKey(prID))
	if err != nil {
		return false, err
	}
	return v != "", nil
}

func (s *Service) clearPRAuditDeferred(ctx context.Context, prID int64) {
	if deferred, err := s.prAuditDeferred(ctx, prID); err == nil && deferred {
		s.dropSetting(ctx, prAuditDeferredKey(prID))
	}
}

// prCIFailedOnHead reports whether CI on pr's current head is already known
// to have failed (WP-2570, WP-ADR178). Draft PRs remain audited; only heads
// whose CI has already failed defer routine PR audits until CI clears or a
// new head is pushed. The failure only counts when the CI snapshot is known to
// be for the current head: a record whose ciSHA is empty or still the
// pre-push head carries a stale CIFailed, and must not defer the new head.
func prCIFailedOnHead(pr *PullRequest) bool {
	if pr == nil || pr.CIState != CIFailed || pr.ciSHA == "" || pr.HeadSHA == "" {
		return false
	}
	return sameSHA(pr.ciSHA, pr.HeadSHA)
}

// requestPRAudit asks for the audit of a pull request's head, once. It runs
// on the runner of whoever armed the pull request, else its author, under the
// runner gate RequestAudit applies; a pull request that gate refuses (a
// stranger's, a fork's) is not audited, and nothing else is told.
func (s *Service) requestPRAudit(ctx context.Context, prID int64) {
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return
	}
	if !pr.Outside && (pr.State == "open" || pr.State == "draft") && pr.HeadSHA != "" {
		if conflict, checking := pr.mergeState(s.now()); conflict || checking {
			shouldDefer := false
			if on, err := s.auditsWanted(ctx, pr); err == nil && on {
				shouldDefer = true
			} else if needed, _, uerr := s.unverifiedFollowUpInfo(ctx, pr); uerr == nil && needed {
				if active, aerr := s.projectActiveForPR(ctx, pr); aerr == nil && active &&
					(pr.headRepo == "" || strings.EqualFold(pr.headRepo, pr.Repo)) {
					if owner, oerr := s.babysitOwnerErr(ctx, pr); oerr == nil && owner != 0 {
						shouldDefer = true
					}
				}
			}
			if shouldDefer {
				if read, err := s.headAudited(ctx, pr); err == nil && !read {
					s.putSetting(ctx, prAuditDeferredKey(pr.ID), "1")
					if checking {
						s.scheduleMergeRecheck(ctx, pr.ID)
					}
				}
			}
			return
		}
		if prCIFailedOnHead(pr) {
			if on, err := s.auditsWanted(ctx, pr); err == nil && on {
				if read, err := s.headAudited(ctx, pr); err == nil && !read {
					s.putSetting(ctx, prAuditDeferredKey(pr.ID), "1")
				}
			}
			s.ensureVerifyingFollowUpAudit(ctx, pr)
			return
		}
	}
	s.clearPRAuditDeferred(ctx, pr.ID)
	s.askHeadAudit(ctx, pr)
	s.ensureVerifyingFollowUpAudit(ctx, pr)
}

// auditOwed is who runs the audit pr's head owes and nobody has asked for yet
// (the babysit owner), 0 when it owes none: AuditPRs off in every project it
// would be asked for, an outside or fork pull request, no owner the runner
// gate accepts, or a change already audited (headAudited). The line waits for
// an owed audit (unsettled), so it shares these conditions: a pull request
// must never wait for an audit nobody will create (WP-1852). A read that
// fails is an error: whether one is owed isn't known.
func (s *Service) auditOwed(ctx context.Context, pr *PullRequest) (int64, error) {
	return s.auditOwedOpt(ctx, pr, true)
}

// auditOwedOpt is auditOwed, optionally bypassing the project AuditPRs switch
// (while still requiring an unarchived project) when Waypoint's own review
// gate requires a verifying follow-up audit for an agent-marked fix on a
// carried or PR audit (WP-2274).
func (s *Service) auditOwedOpt(ctx context.Context, pr *PullRequest, requireAuditPRs bool) (int64, error) {
	return s.auditOwedMinCreated(ctx, pr, requireAuditPRs, 0)
}

// auditOwedMinCreated is auditOwedOpt with an optional minCreatedAt cutoff so
// forced verifying follow-up audits ignore earlier done audits created before
// the fix mark (or carrying standing critical/high findings of their own).
func (s *Service) auditOwedMinCreated(ctx context.Context, pr *PullRequest, requireAuditPRs bool, minCreatedAt int64) (int64, error) {
	if pr.Outside || pr.SupersededAt != nil || (pr.State != "open" && pr.State != "draft") || pr.HeadSHA == "" {
		return 0, nil
	}
	if pr.headRepo != "" && !strings.EqualFold(pr.headRepo, pr.Repo) {
		return 0, nil
	}
	if conflict, checking := pr.mergeState(s.now()); conflict || checking {
		return 0, nil
	}
	if requireAuditPRs && prCIFailedOnHead(pr) {
		return 0, nil
	}
	if requireAuditPRs {
		if on, err := s.auditsWanted(ctx, pr); err != nil || !on {
			return 0, err
		}
	} else {
		if active, err := s.projectActiveForPR(ctx, pr); err != nil || !active {
			return 0, err
		}
	}
	if read, err := s.headAuditedOpt(ctx, pr, minCreatedAt, !requireAuditPRs); err != nil || read {
		return 0, err
	}
	// A low-quota skip holds back the head's routine PR audit until quota
	// resets, not a forced verifying follow-up audit (requireAuditPRs off):
	// the review gate waits on that one, and nothing asks for it again when
	// the hold ends (4123.3).
	if requireAuditPRs {
		if skipped, err := s.prHeadQuotaSkipped(ctx, pr); err != nil || skipped {
			return 0, err
		}
	}
	return s.babysitOwnerErr(ctx, pr) // 0: not a member's, the runner gate would refuse it
}

// projectActiveForPR reports whether at least one unarchived project hears of
// pr (attachedProject or botProjects).
func (s *Service) projectActiveForPR(ctx context.Context, pr *PullRequest) (bool, error) {
	first, err := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo)
	if err != nil {
		return false, err
	}
	ids, err := s.botProjects(ctx, pr.ForgeID, pr.Repo)
	if err != nil {
		return false, err
	}
	for _, id := range append(ids, first) {
		if id == 0 {
			continue
		}
		p, err := s.projectByID(ctx, s.db.R, id)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		if !p.Archived {
			return true, nil
		}
	}
	return false, nil
}

// auditsWanted: AuditPRs is on, unarchived, in a project that hears of pr's
// opening (botProjects) or of its ready mark (attachedProject).
func (s *Service) auditsWanted(ctx context.Context, pr *PullRequest) (bool, error) {
	first, err := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo)
	if err != nil {
		return false, err
	}
	ids, err := s.botProjects(ctx, pr.ForgeID, pr.Repo)
	if err != nil {
		return false, err
	}
	for _, id := range append(ids, first) {
		if id == 0 {
			continue
		}
		p, err := s.projectByID(ctx, s.db.R, id)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		if p.Settings.AuditPRs && !p.Archived {
			return true, nil
		}
	}
	return false, nil
}

// parsePRAuditKey parses a canonical PR audit request_key:
//   - "pr-audit:<prID>:<sha>"   -> (prID, sha, false, true)
//   - "pr-audit:<prID>:<sha>:2" -> (prID, sha, true, true)
//
// Suffixed keys (e.g. ":requeued:<id>" or ":superseded:<id>") and non-PR keys
// return ok=false.
func parsePRAuditKey(key string) (prID int64, sha string, second bool, ok bool) {
	rest, found := strings.CutPrefix(key, "pr-audit:")
	if !found {
		return 0, "", false, false
	}
	idStr, afterID, found := strings.Cut(rest, ":")
	if !found || idStr == "" {
		return 0, "", false, false
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 {
		return 0, "", false, false
	}
	if s, extra, hasExtra := strings.Cut(afterID, ":"); hasExtra {
		if extra != "2" || s == "" {
			return 0, "", false, false
		}
		return id, s, true, true
	}
	if afterID == "" {
		return 0, "", false, false
	}
	return id, afterID, false, true
}

// prAuditPeerKey returns the request_key of the paired first-head PR audit, or
// "" when key is not a canonical pr-audit key.
func prAuditPeerKey(key string) string {
	prID, sha, second, ok := parsePRAuditKey(key)
	if !ok {
		return ""
	}
	if second {
		return fmt.Sprintf(prAuditKey, prID, sha)
	}
	return fmt.Sprintf(prAuditSecondKey, prID, sha)
}

// prAuditReleaseMarkers are the suffixes stamped when a PR audit releases its
// canonical request_key for a replacement audit (retry, rerun, requeue,
// supersession, or prior same-head verification).
var prAuditReleaseMarkers = []string{":requeued:", ":superseded:", ":rerun:", ":verify-retry:", ":prior-verify:"}

// prAuditBaseKey strips any trailing release suffix from a PR audit key,
// returning the canonical key ("pr-audit:<prID>:<sha>" or "...:2") when valid.
func prAuditBaseKey(key string) (string, bool) {
	if _, _, _, ok := parsePRAuditKey(key); ok {
		return key, true
	}
	for _, marker := range prAuditReleaseMarkers {
		if base, _, ok := strings.Cut(key, marker); ok {
			if _, _, _, valid := parsePRAuditKey(base); valid {
				return base, true
			}
		}
	}
	return "", false
}

// prAuditPeerKeyForWake returns the peer key for waking a deferred paired
// audit, stripping any trailing release suffix stamped when the
// finished/cancelled audit released its canonical key.
func prAuditPeerKeyForWake(key string) string {
	if base, ok := prAuditBaseKey(key); ok {
		return prAuditPeerKey(base)
	}
	return ""
}

// prAuditPairLockBase offsets negative PR-pair lock keys in Service.auditLocks
// away from positive audit IDs and negative review-round IDs (review_helpers.go).
const prAuditPairLockBase int64 = -(1 << 40)

// isPRAuditSecondKey reports whether key is a second first-head PR audit key.
func isPRAuditSecondKey(key string) bool {
	_, _, second, ok := parsePRAuditKey(key)
	return ok && second
}

// requestHeadAudit asks for pr's audit when its head owes one, and says
// whether an audit of the head now exists to wait for: false when none is
// owed, RequestAudit refused (logged), or the request's key already names an
// audit of another commit, which nothing would replace.
//
// On a pull request's first audited head (over == ""), when the audit chain
// (or enabled multi-model council config) can run a second model family, two
// full audits from different families are inserted atomically side by side
// (WP-1938, WP-2037). Later heads get a single follow-up audit.
func (s *Service) requestHeadAudit(ctx context.Context, pr *PullRequest) (bool, error) {
	return s.requestHeadAuditOpt(ctx, pr, false, 0)
}

func (s *Service) requestHeadAuditOpt(ctx context.Context, pr *PullRequest, forceVerifying bool, minCreatedAt int64) (bool, error) {
	owedMin := int64(0)
	if forceVerifying {
		owedMin = minCreatedAt
	}
	owner, err := s.auditOwedMinCreated(ctx, pr, !forceVerifying, owedMin)
	if err != nil || owner == 0 {
		return false, err
	}
	ledger, err := s.auditLedger(ctx, pr)
	if err != nil {
		s.log.WarnContext(ctx, "read what a pull request was told before its audit", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "err", err)
		return false, err
	}
	over, err := s.auditedBefore(ctx, pr)
	if err != nil {
		s.log.WarnContext(ctx, "read what a pull request's earlier audit read", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "err", err)
		return false, err
	}
	reqKey := fmt.Sprintf(prAuditKey, pr.ID, strings.ToLower(pr.HeadSHA))
	var replacePriorID int64
	var rotatedReadNothing bool
	var priorRotations int
	if forceVerifying {
		var priorID, priorCreated int64
		var priorStatus, priorAttempts string
		if qerr := s.db.R.QueryRowContext(ctx, `SELECT a.id, a.status, a.created_at, coalesce(a.attempts, '')
			FROM code_audits a WHERE a.request_key = ?`, reqKey).Scan(&priorID, &priorStatus, &priorCreated, &priorAttempts); qerr == nil && priorStatus == AuditDone {
			if minCreatedAt > 0 && priorCreated < minCreatedAt {
				replacePriorID = priorID
			} else if auditAttemptsReadNothing(priorAttempts) {
				// A done audit that read nothing cannot verify fixes (unverifiedAgentFixDetails
				// skips it). Rotate it bounded by verifyAuditMaxRetries so a perpetually-empty
				// model cannot loop indefinitely (WP-2734).
				_ = s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM code_audits WHERE pr_id = ? AND request_key LIKE ?`,
					pr.ID, reqKey+":prior-verify:%").Scan(&priorRotations)
				if priorRotations < verifyAuditMaxRetries {
					replacePriorID = priorID
					rotatedReadNothing = true
				} else if s.markVerifyRetryExhaustedLogged(reqKey + ":read-nothing") {
					babysitSelfRecoveryRetries.WithLabelValues("verify_read_nothing", "exhausted").Inc()
				}
			}
		}
	}
	firstIn := AuditInput{
		PRID:           pr.ID,
		Via:            "system",
		owner:          owner,
		head:           pr.HeadSHA,
		ledger:         ledger,
		over:           over,
		requestKey:     reqKey,
		replaceAuditID: replacePriorID,
		minCreatedAt:   minCreatedAt,
	}
	var projectID int64
	if pid, perr := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo); perr == nil {
		projectID = pid
	} else {
		s.log.WarnContext(ctx, "read pull request project for audit council config", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "err", perr)
	}
	mm, _, hasMM := s.councilConfigFor(ctx, owner, projectID, pr.Repo)
	if hasMM && !mm.ReportOpenLLMs {
		firstIn.noOpenLLMsFeedback = true
	}
	var secondIn *AuditInput
	if over == "" {
		planPair := true
		if forceVerifying {
			if on, aerr := s.auditsWanted(ctx, pr); aerr != nil || !on {
				planPair = false
			}
		}
		if planPair {
			firstIn, secondIn = s.planFirstHeadPRAudits(ctx, pr, owner, firstIn, mm, hasMM)
		}
	}
	prep1, existing1, err := s.prepareAudit(ctx, SystemActor(), firstIn)
	if err != nil {
		s.log.Info("audit a pull request skipped", "repo", pr.Repo, "number", pr.Number, "err", err)
		if forceVerifying && isTransientVerifyPrepareErr(err) {
			return false, err
		}
		return false, nil
	}
	if existing1 != nil {
		if sameSHA(existing1.Ref, pr.HeadSHA) {
			if secondIn != nil {
				// If the primary row already existed without its paired :2 row
				// (e.g. half-built pair on retry), backfill :2 without doing an
				// extra forge call when :2 already exists (c8197).
				var dup int64
				if qerr := s.db.R.QueryRowContext(ctx, `SELECT id FROM code_audits WHERE request_key = ?`, secondIn.requestKey).Scan(&dup); errors.Is(qerr, sql.ErrNoRows) {
					if prep2, existing2, perr := s.prepareAudit(ctx, SystemActor(), *secondIn); perr == nil && existing2 == nil && prep2 != nil {
						if werr := s.write(ctx, SystemActor(), func(t *tx) error {
							var d int64
							if qerr := t.QueryRowContext(ctx, `SELECT id FROM code_audits WHERE request_key = ?`, prep2.requestKey).Scan(&d); errors.Is(qerr, sql.ErrNoRows) {
								_, ierr := s.insertAuditTx(ctx, t, prep2)
								return ierr
							} else if qerr != nil {
								return qerr
							}
							return nil
						}); werr != nil {
							s.log.WarnContext(ctx, "backfill paired pull request audit", "repo", pr.Repo, "number", pr.Number, "err", werr)
						}
					}
				}
			}
			s.clearPRAuditDeferred(ctx, pr.ID)
			s.noteAuditHeadDiff(ctx, pr)
			if forceVerifying {
				// Nothing new was created: let ensureVerifyingFollowUpAuditState
				// evaluate whether the existing row is an active qualifying
				// verifier or a failed/non-qualifying audit so a done weak-model
				// canonical audit never causes an indefinite waiting loop.
				return false, nil
			}
			return true, nil
		}
		return false, nil
	}
	var prep2 *preparedAudit
	if secondIn != nil {
		prep2 = preparePairedSecondAudit(prep1, *secondIn)
	}
	var ref string
	inserted := false
	err = s.write(ctx, SystemActor(), func(t *tx) error {
		var existingID int64
		var existingRef string
		qerr := t.QueryRowContext(ctx, `SELECT id, ref FROM code_audits WHERE request_key = ?`, prep1.requestKey).Scan(&existingID, &existingRef)
		if qerr == nil {
			if replacePriorID != 0 && existingID == replacePriorID {
				res, uerr := t.ExecContext(ctx, `UPDATE code_audits
					SET request_key = request_key || ':prior-verify:' || id
					WHERE id = ? AND request_key = ? AND status = ?`, replacePriorID, prep1.requestKey, AuditDone)
				if uerr != nil {
					return uerr
				}
				if n, _ := res.RowsAffected(); n == 0 {
					ref = existingRef
					return nil
				}
			} else {
				ref = existingRef
				if prep2 != nil && sameSHA(existingRef, pr.HeadSHA) {
					var dup int64
					if serr := t.QueryRowContext(ctx, `SELECT id FROM code_audits WHERE request_key = ?`, prep2.requestKey).Scan(&dup); errors.Is(serr, sql.ErrNoRows) {
						if _, ierr := s.insertAuditTx(ctx, t, prep2); ierr != nil {
							return ierr
						}
					} else if serr != nil {
						return serr
					}
				}
				return nil
			}
		} else if !errors.Is(qerr, sql.ErrNoRows) {
			return qerr
		}
		if _, err := s.insertAuditTx(ctx, t, prep1); err != nil {
			return err
		}
		inserted = true
		ref = prep1.audit.Ref
		if prep2 != nil {
			var dup int64
			if qerr := t.QueryRowContext(ctx, `SELECT id FROM code_audits WHERE request_key = ?`, prep2.requestKey).Scan(&dup); errors.Is(qerr, sql.ErrNoRows) {
				if _, err := s.insertAuditTx(ctx, t, prep2); err != nil {
					return err
				}
			} else if qerr != nil {
				return qerr
			}
		}
		return nil
	})
	if err != nil {
		s.log.Info("audit a pull request skipped", "repo", pr.Repo, "number", pr.Number, "err", err)
		if forceVerifying && isTransientVerifyPrepareErr(err) {
			return false, err
		}
		return false, nil
	}
	if inserted && rotatedReadNothing {
		babysitSelfRecoveryRetries.WithLabelValues("verify_read_nothing", "scheduled").Inc()
		s.log.InfoContext(ctx, "rotating empty verifying follow-up audit",
			"repo", pr.Repo, "number", pr.Number, "pr", pr.ID,
			"replaced", replacePriorID, "rotations", priorRotations+1, "limit", verifyAuditMaxRetries)
	}
	if sameSHA(ref, pr.HeadSHA) {
		s.clearPRAuditDeferred(ctx, pr.ID)
		s.noteAuditHeadDiff(ctx, pr)
		if forceVerifying && !inserted {
			return false, nil
		}
		return true, nil
	}
	return false, nil
}

// preparePairedSecondAudit builds the second first-head audit purely in memory
// from prep1's already-validated PR snapshot, repo, and prompt ("Same prompt,
// one ledger", WP-1938) and planFirstHeadPRAudits's already-validated chain.
// Making zero additional forge or database reads guarantees a transient error
// cannot silently leave the first head with only one audit (Audits #2832.4, #2836.2).
func preparePairedSecondAudit(prep1 *preparedAudit, in AuditInput) *preparedAudit {
	if prep1 == nil || len(in.chain) == 0 || len(in.chain) > auditMaxModels {
		return nil
	}
	aCopy := *prep1.audit
	aCopy.chain = slices.Clone(in.chain)
	aCopy.Weakest = in.weakest
	if slices.Contains(aCopy.chain, AgentModel{CLI: GatewayCLI, Model: gatewayAuditModel}) {
		if aCopy.Weakest == "" {
			aCopy.Weakest = reviewFloorBar
		}
	} else if aCopy.Weakest == reviewFloorBar {
		aCopy.Weakest = ""
	}
	models, _ := json.Marshal(aCopy.chain)
	p2 := *prep1
	p2.audit = &aCopy
	p2.requestKey = in.requestKey
	p2.modelsJSON = string(models)
	p2.targetFamily = strings.ToLower(strings.TrimSpace(in.targetFamily))
	p2.noOpenLLMsFeedback = in.noOpenLLMsFeedback
	p2.explicitModels = false
	return &p2
}

// planFirstHeadPRAudits selects the side-by-side second full audit for a pull
// request's first audited head when a second distinct model family can run
// (WP-1938, WP-2037). Never pairs two untargeted gateway/audit runs that could
// land on the same model family.
func (s *Service) planFirstHeadPRAudits(ctx context.Context, pr *PullRequest, owner int64, firstIn AuditInput, mm pipeline.MultiModelConfig, hasMM bool) (AuditInput, *AuditInput) {
	baseChain := s.defaultAuditChain(ctx)
	if len(baseChain) == 0 {
		return firstIn, nil
	}
	authorModel := s.prAuthorModel(ctx, pr)
	authorFam := modelFamilyOf(authorModel)
	now := s.now()
	var projID, prID int64
	if pr != nil {
		prID = pr.ID
		if pid, err := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo); err == nil {
			projID = pid
		}
	}
	customAdmin, cerr := s.hasCustomAdminAuditModels(ctx)
	if cerr != nil {
		if readFault(cerr) {
			s.log.WarnContext(ctx, "read admin audit models for first-head PR audit planning", "pr", prID, "err", cerr)
		}
		customAdmin = true
	}
	if !customAdmin && pr != nil {
		baseChain = s.routeAuditChain(ctx, baseChain, auditRoutingContext{
			ownerID:       owner,
			projectID:     projID,
			repo:          pr.Repo,
			target:        "pr",
			ref:           pr.HeadSHA,
			prID:          pr.ID,
			requestKey:    firstIn.requestKey,
			purpose:       firstIn.purpose,
			weakest:       firstIn.weakest,
			authorModel:   authorModel,
			targetFamily:  firstIn.targetFamily,
			explicitChain: false,
		})
	}
	// cursorDeferSecond keeps ahead-of-pace / exhausted Cursor out of Audit 2
	// when Audit 1 already runs another family, without pretending advanceAuditNow
	// holds unspent ahead-of-pace Cursor when predicting Audit 1 (5456.4).
	var cursorDeferSecond bool
	if !customAdmin && owner != 0 && chainHasCLI(baseChain, "cursor") {
		pace := s.CursorQuotaPace(ctx, owner, now)
		if pace.Kind == PoolPaceExhausted || (pace.Kind == PoolPaceAhead && firstIn.weakest != trustedAuditBar) {
			cursorDeferSecond = true
		}
	}
	var claudeHeld bool
	if owner != 0 {
		// Deliberate fail-open on transient DB read faults (matching claudeGateFor).
		if hold, qerr := s.claudeQuotaHoldFor(ctx, s.db.R, owner, projID); qerr != nil {
			if readFault(qerr) {
				s.log.WarnContext(ctx, "read Claude quota for first-head PR audit planning", "pr", prID, "owner", owner, "err", qerr)
			}
		} else if hold != nil {
			claudeHeld = true
		}
	}
	// modelHeld mirrors runtime quota holds in advanceAuditNow (auditQuotaPool
	// holds Claude/Antigravity, never unspent ahead-of-pace Cursor).
	modelHeld := func(m AgentModel) bool {
		return claudeHeld && strings.EqualFold(m.CLI, "claude")
	}
	secondModelHeld := func(m AgentModel) bool {
		return modelHeld(m) || (cursorDeferSecond && strings.EqualFold(m.CLI, "cursor"))
	}

	probeOnline := func(m AgentModel) bool {
		raw, _ := json.Marshal(AgentJob{
			CLI:        m.CLI,
			Model:      m.Model,
			Prompt:     "probe",
			Repo:       "https://example.invalid/probe.git",
			Base:       "main",
			ReadOnly:   true,
			Permission: AgentRead,
		})
		return s.hasOnlineRunner(ctx, owner, JobAudit, raw)
	}
	// Use online runners when predicting Audit 1's starting slot (matching
	// advanceAuditNow, falling back to registered capability when all runners are
	// momentarily offline). For Audit 2's chain, allow any registered-capable
	// runner (preferring online ones first) so a briefly offline/restarting
	// secondary runner never permanently drops the second first-head audit
	// (Audits #2839.4, #2847.1); auditQueueWait bounds how long a queued audit
	// can hold auto-merge if a runner never returns.
	anyOnline := false
	for _, m := range baseChain {
		if m.CLI == GatewayCLI {
			if s.gatewayAuditWhyFor(ctx, m.Model, "") == "" && probeOnline(m) {
				anyOnline = true
				break
			}
			continue
		}
		if probeOnline(m) {
			anyOnline = true
			break
		}
	}
	cliRegistered := func(m AgentModel) bool {
		return s.auditRunnersWhy(ctx, owner, []AgentModel{m}) == ""
	}
	cliFirst := func(m AgentModel) bool {
		if anyOnline {
			return probeOnline(m)
		}
		return cliRegistered(m)
	}
	gwRunnable := func(model, targetFam string) bool {
		if s.gatewayAuditWhyFor(ctx, model, targetFam) != "" {
			return false
		}
		return s.auditRunnersWhy(ctx, owner, []AgentModel{{CLI: GatewayCLI, Model: model}}) == ""
	}
	gwFirst := func(model, targetFam string) bool {
		if !gwRunnable(model, targetFam) {
			return false
		}
		return !anyOnline || probeOnline(AgentModel{CLI: GatewayCLI, Model: model})
	}
	hasOtherRunnable := func(afterIdx int, skipPool string) bool {
		for _, m := range baseChain[afterIdx+1:] {
			if m.CLI == GatewayCLI {
				if gwFirst(m.Model, "") {
					return true
				}
				continue
			}
			if auditSpentPoolKey(m.CLI, m.Model) == skipPool {
				continue
			}
			if !s.auditModelSpent(ctx, owner, m, now) && !modelHeld(m) && cliFirst(m) {
				return true
			}
		}
		return false
	}

	// Determine Audit 1's effective first runnable slot, matching advanceAuditNow.
	firstIdx := -1
	for i, m := range baseChain {
		if m.CLI == GatewayCLI {
			if !gwFirst(m.Model, "") {
				continue
			}
			firstIdx = i
			break
		}
		if i < len(baseChain)-1 {
			if (s.auditModelSpent(ctx, owner, m, now) || modelHeld(m)) && hasOtherRunnable(i, auditSpentPoolKey(m.CLI, m.Model)) {
				continue
			}
			if !cliFirst(m) {
				continue
			}
		}
		firstIdx = i
		break
	}
	if firstIdx < 0 {
		return firstIn, nil
	}

	firstModel := baseChain[firstIdx]
	firstFam := ""
	if firstModel.CLI != GatewayCLI || firstModel.Model != gatewayAuditModel {
		firstFam = modelFamilyOf(auditModelName(firstModel))
	}

	makeSecond := func(chain []AgentModel, targetFam string) *AuditInput {
		sec := firstIn
		sec.requestKey = fmt.Sprintf(prAuditSecondKey, pr.ID, strings.ToLower(pr.HeadSHA))
		sec.chain = chain
		sec.targetFamily = targetFam
		return &sec
	}

	type councilFamPlan struct {
		fam    string
		chain  []AgentModel
		usesGW bool
	}
	councilCandidates := func(skipFam string) []councilFamPlan {
		if !hasMM || !mm.Enabled || len(mm.Families) < 2 {
			return nil
		}
		var pref, fallback []councilFamPlan
		seenFam := map[string]bool{}
		if skipFam != "" {
			seenFam[skipFam] = true
		}
		for _, raw := range mm.Families {
			fam := strings.ToLower(strings.TrimSpace(raw))
			if fam == "" || seenFam[fam] {
				continue
			}
			seenFam[fam] = true
			fChain, usesGW := s.councilChainForFamily(ctx, fam, mm.FamilyTargets[fam], mm.ReportOpenLLMs)
			if len(fChain) == 0 {
				continue
			}
			if usesGW {
				if !gwRunnable(fChain[0].Model, fam) {
					continue
				}
			} else if s.auditRunnersWhy(ctx, owner, fChain) != "" || !slices.ContainsFunc(fChain, func(m AgentModel) bool { return !secondModelHeld(m) }) {
				continue
			}
			p := councilFamPlan{fam: fam, chain: fChain, usesGW: usesGW}
			if authorFam != "" && fam == authorFam {
				fallback = append(fallback, p)
			} else {
				pref = append(pref, p)
			}
		}
		return append(pref, fallback...)
	}
	councilMaxGW := func() int {
		maxGW := mm.MaxConcurrentGateway
		if maxGW <= 0 {
			maxGW = pipeline.DefaultMultiModelMaxConcurrentGateway
		}
		if gwLim := s.gatewayTaskLimit(ctx); maxGW > gwLim {
			maxGW = gwLim
		}
		return maxGW
	}

	if firstFam != "" {
		// Audit 1 starts on a concrete known family (e.g. cursor/grok-4.7-high
		// -> "grok", claude/sonnet -> "claude"). Build Audit 2 from remaining
		// registered-capable entries of different families (preferring online
		// and non-author entries first, including untargeted gateway/audit).
		var nonAuthorOnline, nonAuthorOffline, authorOnline, authorOffline []AgentModel
		for _, m := range baseChain {
			if m.CLI == GatewayCLI && m.Model == gatewayAuditModel {
				if gwRunnable(m.Model, "") {
					if probeOnline(m) {
						nonAuthorOnline = append(nonAuthorOnline, m)
					} else {
						nonAuthorOffline = append(nonAuthorOffline, m)
					}
				}
				continue
			}
			fam := modelFamilyOf(auditModelName(m))
			if fam == "" || fam == firstFam {
				continue
			}
			if m.CLI == GatewayCLI {
				if !gwRunnable(m.Model, "") {
					continue
				}
			} else if s.auditModelSpent(ctx, owner, m, now) || secondModelHeld(m) || !cliRegistered(m) {
				continue
			}
			online := probeOnline(m)
			switch {
			case authorFam != "" && fam == authorFam && online:
				authorOnline = append(authorOnline, m)
			case authorFam != "" && fam == authorFam:
				authorOffline = append(authorOffline, m)
			case online:
				nonAuthorOnline = append(nonAuthorOnline, m)
			default:
				nonAuthorOffline = append(nonAuthorOffline, m)
			}
		}
		var secondChain []AgentModel
		secondChain = append(secondChain, nonAuthorOnline...)
		secondChain = append(secondChain, nonAuthorOffline...)
		secondChain = append(secondChain, authorOnline...)
		secondChain = append(secondChain, authorOffline...)
		if len(secondChain) > 0 {
			return firstIn, makeSecond(secondChain, "")
		}
		// If baseChain has only one family (e.g. Cursor Grok with no gateway),
		// consult an enabled multi-model council for a second distinct family
		// (Audit #2851.4).
		maxGW := councilMaxGW()
		inFlight := -1
		for _, c := range councilCandidates(firstFam) {
			gwNeed := 0
			if firstModel.CLI == GatewayCLI {
				gwNeed++
			}
			if c.usesGW {
				gwNeed++
			}
			if gwNeed > 0 {
				if inFlight < 0 {
					inFlight = s.gatewayInFlightCount(ctx, owner)
				}
				if inFlight+gwNeed > maxGW {
					continue
				}
			}
			target := ""
			if c.usesGW {
				target = c.fam
			}
			return firstIn, makeSecond(c.chain, target)
		}
		return firstIn, nil
	}

	// Audit 1 starts on untargeted gateway/audit. First check whether baseChain
	// also has a registered-capable concrete-family entry (e.g. [gateway/audit, cursor/grok-*]).
	var nonAuthorOnline, nonAuthorOffline, authorOnline, authorOffline []AgentModel
	for _, m := range baseChain {
		if m.CLI == GatewayCLI && m.Model == gatewayAuditModel {
			continue
		}
		fam := modelFamilyOf(auditModelName(m))
		if fam == "" {
			continue
		}
		if m.CLI == GatewayCLI {
			if !gwRunnable(m.Model, "") {
				continue
			}
		} else if s.auditModelSpent(ctx, owner, m, now) || secondModelHeld(m) || !cliRegistered(m) {
			continue
		}
		online := probeOnline(m)
		switch {
		case authorFam != "" && fam == authorFam && online:
			authorOnline = append(authorOnline, m)
		case authorFam != "" && fam == authorFam:
			authorOffline = append(authorOffline, m)
		case online:
			nonAuthorOnline = append(nonAuthorOnline, m)
		default:
			nonAuthorOffline = append(nonAuthorOffline, m)
		}
	}
	var secondChain []AgentModel
	secondChain = append(secondChain, nonAuthorOnline...)
	secondChain = append(secondChain, nonAuthorOffline...)
	secondChain = append(secondChain, authorOnline...)
	secondChain = append(secondChain, authorOffline...)
	if len(secondChain) > 0 {
		return firstIn, makeSecond(secondChain, "")
	}

	// Gateway-only with multi-model council explicitly enabled on the project:
	// pick two distinct runnable families from mm.Families (preferring
	// non-author families) within MaxConcurrentGateway.
	if candidates := councilCandidates(""); len(candidates) >= 2 {
		maxGW := councilMaxGW()
		gwNeed := 0
		if candidates[0].usesGW {
			gwNeed++
		}
		if candidates[1].usesGW {
			gwNeed++
		}
		if gwNeed == 0 || s.gatewayInFlightCount(ctx, owner)+gwNeed <= maxGW {
			firstIn.chain = candidates[0].chain
			firstIn.targetFamily = candidates[0].fam
			return firstIn, makeSecond(candidates[1].chain, candidates[1].fam)
		}
	}

	return firstIn, nil
}

type prAuditPeerInfo struct {
	fam            string   // known model family of peer (e.g. "grok", "claude")
	deferWait      bool     // peer is active on untargeted gateway with unknown served_by
	peerJobExclude []string // peer's active gateway job's GatewayExclude globs (when deferWait)
	extraExclude   []string // exclude glob when peer served_by isn't in gatewayFamilies (Audit #2850.6)
}

// unknownModelExcludeGlob returns a gateway exclude glob for a model name whose
// family is outside gatewayFamilies (e.g. "qwen/qwen3-max" -> "*qwen*").
func unknownModelExcludeGlob(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	if s == "" {
		return ""
	}
	if prefix, _, ok := strings.Cut(s, "/"); ok && prefix != "" {
		return "*" + prefix + "*"
	}
	return "*" + s + "*"
}

// prAuditPeerState inspects the paired first-head PR audit (if any) of a so
// advanceAuditNow can exclude the peer's model family on untargeted gateway
// slots and avoid launching two concurrent audits of the same family (WP-2037).
// When deferWait is true because the peer has an active untargeted gateway job
// without served_by yet, peerJobExclude holds that job's GatewayExclude globs
// so a concrete-family slot already excluded by the peer (such as
// cursor/grok-4.7-medium after cursor/grok-4.7-high) can still run in parallel
// without deferring.
func (s *Service) prAuditPeerState(ctx context.Context, a *CodeAudit) prAuditPeerInfo {
	if a == nil || a.Purpose != "" {
		return prAuditPeerInfo{}
	}
	peerKey := prAuditPeerKey(a.requestKey)
	if peerKey == "" {
		return prAuditPeerInfo{}
	}
	var peerID, peerOwner int64
	var status, targetFam, model, modelsJSON string
	var slot int
	var jobID, retryAt sql.NullInt64
	err := s.db.R.QueryRowContext(ctx, `SELECT id, owner_id, status, coalesce(target_family, ''), coalesce(model, ''), coalesce(models, ''), slot, job_id, retry_at
		FROM code_audits WHERE request_key = ? AND purpose = ''`, peerKey).
		Scan(&peerID, &peerOwner, &status, &targetFam, &model, &modelsJSON, &slot, &jobID, &retryAt)
	if err != nil {
		return prAuditPeerInfo{}
	}
	if status != AuditQueued && status != AuditRunning && status != AuditDone {
		return prAuditPeerInfo{}
	}
	if fam := kernel.FirstNonEmpty(targetFam, modelFamilyOf(model)); fam != "" {
		return prAuditPeerInfo{fam: fam}
	}
	if jobID.Valid {
		var served string
		if s.db.R.QueryRowContext(ctx, `SELECT served_by FROM gateway_tasks WHERE job_id = ? AND served_by != '' ORDER BY created_at DESC, rowid DESC LIMIT 1`, jobID.Int64).Scan(&served) == nil {
			if fam := modelFamilyOf(served); fam != "" {
				return prAuditPeerInfo{fam: fam}
			}
			// Peer was served by a model outside gatewayFamilies (e.g. qwen,
			// kimi, glm, llama): stop deferring and exclude its vendor/model
			// glob on untargeted gateway retries (Audit #2850.6).
			if g := unknownModelExcludeGlob(served); g != "" {
				return prAuditPeerInfo{extraExclude: []string{g}}
			}
			return prAuditPeerInfo{}
		}
	}
	if status == AuditDone {
		if g := unknownModelExcludeGlob(model); g != "" && model != "" && model != gatewayAuditModel && !strings.HasPrefix(model, GatewayCLI+"/") {
			return prAuditPeerInfo{extraExclude: []string{g}}
		}
		return prAuditPeerInfo{}
	}
	var chain []AgentModel
	if modelsJSON != "" && json.Unmarshal([]byte(modelsJSON), &chain) == nil && len(chain) > 0 {
		idx := min(max(slot, 0), len(chain)-1)
		if !jobID.Valid {
			// Peer hasn't enqueued a job yet: skip leading non-gateway slots
			// that have no online runner or are spent, matching advanceAuditNow,
			// so an offline slot doesn't falsely represent the peer's family.
			now := s.now()
			for idx < len(chain)-1 {
				m := chain[idx]
				if m.CLI == GatewayCLI {
					break
				}
				raw, _ := json.Marshal(AgentJob{
					CLI:        m.CLI,
					Model:      m.Model,
					Prompt:     "probe",
					Repo:       "https://example.invalid/probe.git",
					Base:       "main",
					ReadOnly:   true,
					Permission: AgentRead,
				})
				if s.hasOnlineRunner(ctx, peerOwner, JobAudit, raw) && !s.auditModelSpent(ctx, peerOwner, m, now) {
					break
				}
				idx++
			}
		}
		m := chain[idx]
		if m.CLI != GatewayCLI || m.Model != gatewayAuditModel {
			if fam := modelFamilyOf(auditModelName(m)); fam != "" {
				return prAuditPeerInfo{fam: fam}
			}
		}
	}
	// Peer is active on untargeted gateway/audit and its served model is not
	// known yet. Keep deferring while peer's gateway job is queued or running
	// (never dropping exclusion on timeout so two untargeted gateway jobs can't
	// collide on the same family), or when both are jobless and peer has the
	// lower ID (acyclic tie-breaker). A peer parked on a future retry_at is not
	// active yet and will see our served_by/model when its retry wakes.
	if jobID.Valid {
		var jState string
		var jInput []byte
		if s.db.R.QueryRowContext(ctx, `SELECT state, input FROM runner_jobs WHERE id = ?`, jobID.Int64).Scan(&jState, &jInput) == nil {
			if jState == "running" || jState == "queued" {
				var aj AgentJob
				_ = json.Unmarshal(jInput, &aj)
				return prAuditPeerInfo{deferWait: true, peerJobExclude: aj.GatewayExclude}
			}
		}
		return prAuditPeerInfo{}
	}
	if retryAt.Valid && retryAt.Int64 > s.nowMS() {
		return prAuditPeerInfo{}
	}
	if peerID < a.ID {
		return prAuditPeerInfo{deferWait: true}
	}
	return prAuditPeerInfo{}
}

func (s *Service) wakePRAuditPeerForAudit(ctx context.Context, auditID int64) {
	if auditID == 0 {
		return
	}
	var reqKey string
	if s.db.R.QueryRowContext(ctx, `SELECT coalesce(request_key, '') FROM code_audits WHERE id = ?`, auditID).Scan(&reqKey) != nil {
		return
	}
	s.wakePRAuditPeer(ctx, reqKey)
}

func (s *Service) wakePRAuditPeer(ctx context.Context, reqKey string) {
	peerID := s.queuedPRAuditPeerID(ctx, reqKey)
	if peerID == 0 {
		return
	}
	bg := withoutLineLocks(context.WithoutCancel(ctx))
	s.goBG(func() { s.advanceAudit(bg, peerID) })
}

func (s *Service) wakePRAuditPeerSync(ctx context.Context, reqKey string) {
	peerID := s.queuedPRAuditPeerID(ctx, reqKey)
	if peerID == 0 {
		return
	}
	s.advanceAudit(ctx, peerID)
}

func (s *Service) queuedPRAuditPeerID(ctx context.Context, reqKey string) int64 {
	peerKey := prAuditPeerKeyForWake(reqKey)
	if peerKey == "" {
		return 0
	}
	var peerID int64
	if s.db.R.QueryRowContext(ctx, `SELECT id FROM code_audits WHERE request_key = ? AND status = ? AND job_id IS NULL`, peerKey, AuditQueued).Scan(&peerID) != nil {
		return 0
	}
	return peerID
}

// auditedBefore is the earlier head a later head's audit follows up (WP-1938):
// the resolved commit SHA (to_sha when recorded, else ref) of the pull
// request's newest finished audit of the pull request's own change — including
// handed-over pre-PR branch audits (WP-2570, WP-ADR178) — that read another
// change than the head's. "" when there is none, and the head's audit reads
// the whole change.
func (s *Service) auditedBefore(ctx context.Context, pr *PullRequest) (string, error) {
	heads, err := s.sameChangeHeads(ctx, pr)
	if err != nil {
		return "", err
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT a.target, a.base, coalesce(nullif(a.to_sha, ''), a.ref), a.model, coalesce(a.request_key, ''), a.attempts
		FROM code_audits a
		WHERE a.pr_id = ? AND a.purpose = '' AND a.status = ?
			AND a.target IN ('pr', 'branch') AND a.model != ? AND `+verifierInstructionsSQL+`
			AND a.paths = '[]' AND a.exclude = '[]' AND a.min_severity = '' AND a.focus = '[]' AND a.max_findings = 0
		ORDER BY a.id DESC`, pr.ID, AuditDone, ownReportModel, DefaultAuditInstructions)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var target, base, sha, model, reqKey, attemptsJSON string
		if err := rows.Scan(&target, &base, &sha, &model, &reqKey, &attemptsJSON); err != nil {
			return "", err
		}
		if _, _, isCheck := parseCheckAuditKey(reqKey); isCheck {
			continue
		}
		if !prVerifierModelQualifies(model) {
			continue
		}
		if target == "branch" && base != "" && pr.BaseRef != "" && base != pr.BaseRef {
			continue
		}
		var a CodeAudit
		if attemptsJSON != "" {
			_ = json.Unmarshal([]byte(attemptsJSON), &a.Attempts)
		}
		if a.readNothing() {
			continue
		}
		sha = strings.TrimSpace(sha)
		if shaRE.MatchString(sha) && !slices.ContainsFunc(heads, func(h string) bool { return sameSHA(sha, h) }) {
			return sha, nil
		}
	}
	return "", rows.Err()
}

// askHeadAudit is requestHeadAudit for a caller that doesn't wait on the
// answer: a read that fails is logged, and the next look asks again.
func (s *Service) askHeadAudit(ctx context.Context, pr *PullRequest) {
	if _, err := s.requestHeadAudit(ctx, pr); err != nil && readFault(err) {
		s.log.WarnContext(ctx, "read whether a pull request's head owes an audit", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "err", err)
	}
}

// requestVerifyingFollowUpAudit schedules (or retries after cooldown) a
// verifying follow-up audit when pr has moved past an earlier audit whose
// merge-holding finding was marked fixed by an agent.
func (s *Service) requestVerifyingFollowUpAudit(ctx context.Context, prID int64) {
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return
	}
	_, _ = s.ensureVerifyingFollowUpAudit(ctx, pr)
}

// unverifiedCandidateAudits collects the PR audits and carried audits whose
// agent-marked "fixed" findings can still want a verifying follow-up audit:
// done newest PR audits, up to two earlier done PR audits when the newest
// finished audit failed or was quota-limited (so a failed follow-up cannot hide
// an earlier unverified fix), and carried audits. It is wider than the merge
// hold (mergeHoldAudits): use it only to decide whether to ask for a follow-up
// audit, never to say what holds the merge.
func (s *Service) unverifiedCandidateAudits(ctx context.Context, pr *PullRequest) ([]int64, error) {
	newest, err := s.newestAudits(ctx, pr.ID)
	if err != nil {
		return nil, err
	}
	carried, err := s.carriedAudits(ctx, pr.ID)
	if err != nil {
		return nil, err
	}
	seen := map[int64]bool{}
	var ids []int64
	hasFailedNewest := false
	for _, a := range newest {
		if a.status == AuditDone && !seen[a.id] {
			seen[a.id] = true
			ids = append(ids, a.id)
		} else if a.status == AuditFailed || a.status == AuditLimited {
			hasFailedNewest = true
		}
	}
	if hasFailedNewest {
		// A failed or quota-limited follow-up audit on the current head must
		// not hide the earlier done PR audit whose agent-marked fix still
		// awaits verification.
		rows, qerr := s.db.R.QueryContext(ctx, `SELECT id FROM code_audits
			WHERE pr_id = ? AND purpose = '' AND status = ?
			ORDER BY coalesce(finished_at, created_at) DESC, id DESC LIMIT 2`, pr.ID, AuditDone)
		if qerr != nil {
			return nil, qerr
		}
		prevDone, serr := scanIDs(rows)
		if serr != nil {
			return nil, serr
		}
		for _, did := range prevDone {
			if !seen[did] {
				seen[did] = true
				ids = append(ids, did)
			}
		}
	}
	for _, cid := range carried {
		if !seen[cid] {
			seen[cid] = true
			ids = append(ids, cid)
		}
	}
	return ids, nil
}

// unverifiedFollowUpInfo reports whether pr currently has an agent-marked
// "fixed" merge-holding finding on an earlier head (not the current head) that
// still lacks a verifying follow-up audit, and the latest decided_at (unix ms)
// among those unverified findings.
func (s *Service) unverifiedFollowUpInfo(ctx context.Context, pr *PullRequest) (needed bool, maxDecidedAt int64, err error) {
	if pr == nil || pr.Outside || pr.SupersededAt != nil || (pr.State != "open" && pr.State != "draft") || pr.HeadSHA == "" {
		return false, 0, nil
	}
	ids, err := s.unverifiedCandidateAudits(ctx, pr)
	if err != nil {
		return false, 0, err
	}
	for _, id := range ids {
		check := s.isCheckAudit(ctx, id)
		unverified, decidedMax, err := s.unverifiedAgentFixDetails(ctx, pr, id, false, check)
		if err != nil {
			return false, 0, err
		}
		if len(unverified) == 0 {
			continue
		}
		var ref, toSHA string
		if err := s.db.R.QueryRowContext(ctx, `SELECT ref, to_sha FROM code_audits WHERE id = ?`, id).Scan(&ref, &toSHA); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return false, 0, err
		}
		if auditedSHA := auditTargetSHA(toSHA, ref); auditedSHA != "" {
			stillAtAudited, err := s.auditCoversPRHead(ctx, s.db.R, pr, auditedSHA)
			if err != nil {
				return false, 0, err
			}
			if stillAtAudited {
				continue
			}
		}
		needed = true
		if decidedMax > maxDecidedAt {
			maxDecidedAt = decidedMax
		}
	}
	if pr.ArmedAt == nil {
		if postNeeded, postAfter, perr := s.uncheckedPostCheckNeedsAudit(ctx, pr); perr != nil {
			return false, 0, perr
		} else if postNeeded {
			needed = true
			if postAfter > maxDecidedAt {
				maxDecidedAt = postAfter
			}
		}
	}
	return needed, maxDecidedAt, nil
}

// unverifiedAuditHoldFindings lists the agent-marked "fixed" finding IDs (e.g.
// "3498.1") that hold pr's merge for want of verification, and their audit IDs
// (WP-2349): exactly the ones auditHolds names, read from the same
// mergeHoldAudits set. It doesn't take unverifiedCandidateAudits' fallback to
// earlier done audits when the newest failed: that fallback decides whether to
// ask for a follow-up audit, not what holds the merge, and a park tagged over a
// finding the hold doesn't name would never lift (audit 4330.1). Unlike
// unverifiedFollowUpInfo, this includes findings on the current head so a
// person's direct confirmation also clears it.
// unverifiedFootprintFixes returns the newest done footprint check on pr and
// any of its findings marked fixed by an agent while HEAD stayed at the
// audited commit (WP-2642).
func (s *Service) unverifiedFootprintFixes(ctx context.Context, pr *PullRequest) (int64, []string, error) {
	if pr == nil || pr.Outside || pr.SupersededAt != nil || (pr.State != "open" && pr.State != "draft") || pr.HeadSHA == "" {
		return 0, nil, nil
	}
	fid, fstatus, err := s.newestOf(ctx, pr.ID, AuditFootprint)
	if err != nil || fid == 0 || fstatus != AuditDone {
		return 0, nil, err
	}
	unverified, err := s.unverifiedAgentFixes(ctx, pr, fid, true, false)
	if err != nil || len(unverified) == 0 {
		return 0, nil, err
	}
	return fid, unverified, nil
}

func (s *Service) unverifiedAuditHoldFindings(ctx context.Context, pr *PullRequest) (findings []string, audits []int64, err error) {
	if pr == nil || pr.Outside || pr.SupersededAt != nil || (pr.State != "open" && pr.State != "draft") || pr.HeadSHA == "" {
		return nil, nil, nil
	}
	if fid, unverified, uerr := s.unverifiedFootprintFixes(ctx, pr); uerr != nil {
		return nil, nil, uerr
	} else if len(unverified) > 0 {
		audits = append(audits, fid)
		findings = append(findings, unverified...)
	}
	newest, carried, err := s.mergeHoldAudits(ctx, pr.ID)
	if err != nil {
		return nil, nil, err
	}
	var ids []int64
	for _, a := range newest {
		if a.status == AuditDone {
			ids = append(ids, a.id)
		}
	}
	ids = append(ids, carried...)
	for _, id := range ids {
		check := s.isCheckAudit(ctx, id)
		unverified, uerr := s.unverifiedAgentFixes(ctx, pr, id, false, check)
		if uerr != nil {
			return nil, nil, uerr
		}
		if len(unverified) > 0 {
			audits = append(audits, id)
			findings = append(findings, unverified...)
		}
	}
	// Also include the failed/limited verifying follow-up audits that
	// unverifiedHold names ("wp audit rerun <id>") so a park question
	// referencing one matches namesUnverifiedAudit and self-heals (WP-2643),
	// also once a retry has taken its place.
	if len(findings) > 0 {
		failed, ferr := s.failedHeadAudits(ctx, pr)
		if ferr != nil {
			return nil, nil, ferr
		}
		for _, id := range failed {
			if !slices.Contains(audits, id) {
				audits = append(audits, id)
			}
		}
	}
	return findings, audits, nil
}

type verifyAuditState struct {
	started       bool
	waiting       bool
	checkingMerge bool
	retryLater    bool
	// retryNote says in words when the scheduled retry comes (retryLater).
	retryNote string
	// outageAsk reports that an outage outlasted verifyOutageAskAfter: a
	// person is asked, while Waypoint goes on retrying.
	outageAsk bool
}

func auditAttemptsReadNothing(attemptsJSON string) bool {
	if attemptsJSON == "" {
		return false
	}
	var va CodeAudit
	return json.Unmarshal([]byte(attemptsJSON), &va.Attempts) == nil && va.readNothing()
}

// isTransientVerifyPrepareErr reports whether a prepareAudit failure during a
// forced verifying follow-up audit looks transient (e.g., a temporary forge
// read error, unavailable dependency, or deadline) rather than a permanent
// policy/validation refusal (WP-2734, audit 5863.5).
func isTransientVerifyPrepareErr(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	msg := err.Error()
	if strings.HasPrefix(msg, "can't read ") && strings.Contains(msg, "from the forge:") {
		return true
	}
	if errors.Is(err, ErrUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if kernel.IsInvalid(err) || errors.Is(err, ErrForbidden) || errors.Is(err, ErrNotFound) {
		return false
	}
	return true
}

// ensureVerifyingFollowUpAudit ensures a verifying follow-up audit is queued
// when pr is held by an agent-marked fix on an earlier head. It works for
// drafts, unarmed pull requests, and projects with AuditPRs off alike (WP-2274),
// and retries a failed verifying audit of the head's change on
// verifyRetryPlanFor's schedule: an ordinary failure at most
// verifyAuditMaxRetries times, an outage for as long as it lasts.
// waiting reports that a qualifying verifying audit is now queued/running
// within auditWaitMax; retryLater reports that a failed/limited attempt is
// cooling down for automatic retry.
func (s *Service) ensureVerifyingFollowUpAudit(ctx context.Context, pr *PullRequest) (waiting bool, retryLater bool) {
	st := s.ensureVerifyingFollowUpAuditState(ctx, pr)
	return st.waiting, st.retryLater
}

func (s *Service) ensureVerifyingFollowUpAuditState(ctx context.Context, pr *PullRequest) verifyAuditState {
	if pr == nil || pr.Outside || pr.SupersededAt != nil || (pr.State != "open" && pr.State != "draft") || pr.HeadSHA == "" {
		return verifyAuditState{}
	}
	s.invalidateFalseCarry(ctx, pr)
	needed, maxDecidedAt, err := s.unverifiedFollowUpInfo(ctx, pr)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read whether a pull request needs a verifying follow-up audit", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "err", err)
		}
		return verifyAuditState{}
	}
	if !needed {
		return verifyAuditState{}
	}
	if active, err := s.verifyingAuditActive(ctx, pr, maxDecidedAt); err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read active verifying follow-up audits", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "err", err)
		}
		return verifyAuditState{}
	} else if active {
		return verifyAuditState{waiting: true}
	}
	if conflict, checking := pr.mergeState(s.now()); conflict || checking {
		if pr.headRepo == "" || strings.EqualFold(pr.headRepo, pr.Repo) {
			if active, aerr := s.projectActiveForPR(ctx, pr); aerr == nil && active {
				if owner, oerr := s.babysitOwnerErr(ctx, pr); oerr == nil && owner != 0 {
					if read, err := s.headAuditedOpt(ctx, pr, maxDecidedAt+1, true); err == nil && !read {
						s.putSetting(ctx, prAuditDeferredKey(pr.ID), "1")
						if checking {
							s.scheduleMergeRecheck(ctx, pr.ID)
						}
					}
				}
			}
		}
		if !conflict && checking {
			return verifyAuditState{checkingMerge: true}
		}
		return verifyAuditState{}
	}
	minCreatedAt := int64(0)
	if maxDecidedAt > 0 {
		minCreatedAt = maxDecidedAt + 1
	}
	baseKey := fmt.Sprintf(prAuditKey, pr.ID, strings.ToLower(pr.HeadSHA))
	priorFail := s.getVerifyRetryFail(baseKey)
	if priorFail.count > 0 && priorFail.count < verifyAuditMaxRetries {
		notBefore := priorFail.lastAt + verifyAuditRetryCooldown.Milliseconds()
		if s.nowMS() < notBefore {
			return verifyAuditState{
				retryLater: true,
				retryNote:  fmt.Sprintf("couldn't start verifying follow-up audit yet; retrying at %s UTC (try %d of %d)", time.UnixMilli(notBefore).UTC().Format("15:04"), priorFail.count+1, verifyAuditMaxRetries),
			}
		}
	}
	if ok, err := s.requestHeadAuditOpt(ctx, pr, true, minCreatedAt); err != nil {
		if isTransientVerifyPrepareErr(err) {
			s.noteVerifyRetryFail(baseKey)
			f := s.getVerifyRetryFail(baseKey)
			if f.count < verifyAuditMaxRetries {
				babysitSelfRecoveryRetries.WithLabelValues("verify_prepare", "scheduled").Inc()
				notBefore := f.lastAt + verifyAuditRetryCooldown.Milliseconds()
				return verifyAuditState{
					retryLater: true,
					retryNote:  fmt.Sprintf("couldn't start verifying follow-up audit yet; retrying at %s UTC (try %d of %d)", time.UnixMilli(notBefore).UTC().Format("15:04"), f.count+1, verifyAuditMaxRetries),
				}
			}
			babysitSelfRecoveryRetries.WithLabelValues("verify_prepare", "exhausted").Inc()
		}
		if readFault(err) {
			s.log.WarnContext(ctx, "request verifying follow-up audit", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "err", err)
		}
		return verifyAuditState{}
	} else if ok {
		if priorFail.count > 0 {
			babysitSelfRecoveryRetries.WithLabelValues("verify_prepare", "recovered").Inc()
		}
		s.clearVerifyRetryFail(baseKey)
		return verifyAuditState{started: true, waiting: true}
	}
	return s.retryFailedVerifyingAudit(ctx, pr, maxDecidedAt)
}

// verifyingAuditActive reports whether a qualifying full PR or handed-over
// branch audit on pr's current head (sameChangeHeads) created strictly after
// maxDecidedAt is currently queued or running within auditWaitMax.
func (s *Service) verifyingAuditActive(ctx context.Context, pr *PullRequest, maxDecidedAt int64) (bool, error) {
	heads, err := s.sameChangeHeads(ctx, pr)
	if err != nil {
		return false, err
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT a.id, a.target, a.base, a.ref, coalesce(a.to_sha, ''), coalesce(a.request_key, ''), a.model, a.created_at, coalesce(j.started_at, 0)
		FROM code_audits a LEFT JOIN runner_jobs j ON j.id = a.job_id
		WHERE a.pr_id = ? AND a.purpose = '' AND a.status IN (?, ?)
			AND a.target IN ('pr', 'branch') AND a.model != ? AND `+verifierInstructionsSQL+`
			AND a.paths = '[]' AND a.exclude = '[]' AND a.min_severity = '' AND a.focus = '[]' AND a.max_findings = 0
		ORDER BY a.id DESC`,
		pr.ID, AuditQueued, AuditRunning, ownReportModel, DefaultAuditInstructions)
	if err != nil {
		return false, err
	}
	type activeCand struct {
		id                            int64
		target, base, ref, toSHA, key string
		model                         string
		createdAt, startedAt          int64
	}
	var cands []activeCand
	for rows.Next() {
		var c activeCand
		if err := rows.Scan(&c.id, &c.target, &c.base, &c.ref, &c.toSHA, &c.key, &c.model, &c.createdAt, &c.startedAt); err != nil {
			_ = rows.Close()
			return false, err
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	nowMS := s.nowMS()
	for _, c := range cands {
		if _, _, isCheck := parseCheckAuditKey(c.key); isCheck {
			continue
		}
		if !prVerifierModelQualifies(c.model) {
			continue
		}
		if c.target == "branch" && c.base != "" && pr.BaseRef != "" && c.base != pr.BaseRef {
			continue
		}
		sha := strings.TrimSpace(c.toSHA)
		if sha == "" {
			sha = strings.TrimSpace(c.ref)
		}
		matched := slices.ContainsFunc(heads, func(h string) bool { return kernel.SameSHA(sha, h) })
		if !matched && c.target == "branch" && strings.TrimSpace(c.toSHA) == "" {
			if bpSHA := s.handedBranchAuditHeadSHA(ctx, c.id, c.key); bpSHA != "" &&
				slices.ContainsFunc(heads, func(h string) bool { return kernel.SameSHA(bpSHA, h) }) {
				matched = true
			}
		}
		if !matched {
			continue
		}
		anchor := max(c.createdAt, c.startedAt)
		if c.createdAt > maxDecidedAt && nowMS-anchor < auditWaitMax.Milliseconds() {
			return true, nil
		}
	}
	return false, nil
}

type verifyRetryFail struct {
	count           int
	lastAt          int64
	loggedExhausted bool
}

func (s *Service) getVerifyRetryFail(baseKey string) verifyRetryFail {
	s.verifyRetryMu.Lock()
	defer s.verifyRetryMu.Unlock()
	if s.verifyRetryFails == nil {
		return verifyRetryFail{}
	}
	return s.verifyRetryFails[baseKey]
}

func (s *Service) noteVerifyRetryFail(baseKey string) {
	s.verifyRetryMu.Lock()
	defer s.verifyRetryMu.Unlock()
	if s.verifyRetryFails == nil {
		s.verifyRetryFails = map[string]verifyRetryFail{}
	}
	f := s.verifyRetryFails[baseKey]
	f.count++
	f.lastAt = s.nowMS()
	s.verifyRetryFails[baseKey] = f
}

func (s *Service) clearVerifyRetryFail(baseKey string) {
	s.verifyRetryMu.Lock()
	defer s.verifyRetryMu.Unlock()
	delete(s.verifyRetryFails, baseKey)
}

func (s *Service) markVerifyRetryExhaustedLogged(baseKey string) bool {
	s.verifyRetryMu.Lock()
	defer s.verifyRetryMu.Unlock()
	if s.verifyRetryFails == nil {
		s.verifyRetryFails = map[string]verifyRetryFail{}
	}
	f := s.verifyRetryFails[baseKey]
	if f.loggedExhausted {
		return false
	}
	f.loggedExhausted = true
	s.verifyRetryFails[baseKey] = f
	return true
}

// verifySweepBatchMax caps how many verifying follow-up audits one
// sweepVerifyingFollowUpAudits pass starts.
const verifySweepBatchMax = 20

// verifySweepScanMax caps how many pull requests one
// sweepVerifyingFollowUpAudits pass reads and checks, started or not.
const verifySweepScanMax = 50

// sweepVerifyingFollowUpAudits retries failed or quota-limited canonical PR
// audits whose wait (verifyRetryPlanFor) has passed, including on unarmed or
// draft PRs that have no active babysit (called from CheckAudits). The query
// keeps only PRs that could need one: a finding on the PR was marked fixed,
// and a canonical audit ended without an answer, on the head itself or, when
// the head has none of its own, on an earlier head whose change it may carry
// (sameChangeHeads). Whether one is due and has retries left is the plan's to
// say, not the query's. Each pass checks at most verifySweepScanMax PRs,
// resuming after the last PR the previous pass checked (verifySweepAfter) and
// wrapping at the end, and starts at most verifySweepBatchMax audits. A pass's
// work stays bounded however many PRs sit on a failed audit, and PRs that are
// skipped (no babysit owner, audits off, not due, no retry left, nothing
// unverified) cannot starve the ones after them: every due PR is reached
// within a few passes.
func (s *Service) sweepVerifyingFollowUpAudits(ctx context.Context) {
	cutoff := s.nowMS() - verifyAuditRetryCooldown.Milliseconds()
	after := s.verifySweepAfter.Load()
	rows, err := s.db.R.QueryContext(ctx, `SELECT p.id FROM pull_requests p
		WHERE p.id > ? AND p.state IN ('open', 'draft') AND p.outside = 0 AND p.superseded_at IS NULL AND p.head_sha != ''
			AND (coalesce(p.head_repo, '') = '' OR lower(p.head_repo) = lower(p.repo))
			AND (
				(
					EXISTS (SELECT 1 FROM code_audits d JOIN code_audit_findings f ON f.audit_id = d.id
						WHERE d.pr_id = p.id AND f.state = 'fixed' AND f.decided_by IS NULL)
					AND EXISTS (SELECT 1 FROM code_audits a
						WHERE a.pr_id = p.id AND a.purpose = '' AND a.status IN (?, ?)
							AND a.request_key LIKE 'pr-audit:' || p.id || ':%'
							AND a.request_key NOT LIKE 'pr-audit:' || p.id || ':%:%'
							AND coalesce(a.finished_at, a.created_at) <= ?
							AND (a.request_key = 'pr-audit:' || p.id || ':' || lower(p.head_sha)
								OR NOT EXISTS (SELECT 1 FROM code_audits c
									WHERE c.pr_id = p.id AND c.purpose = ''
										AND c.request_key = 'pr-audit:' || p.id || ':' || lower(p.head_sha))))
				)
				OR (
					EXISTS (SELECT 1 FROM code_audits d JOIN code_audit_findings f ON f.audit_id = d.id
						WHERE d.pr_id = p.id AND d.purpose = '' AND d.status = ?
							AND f.state = 'fixed' AND f.decided_by IS NULL
							AND (f.severity IN ('critical', 'high') OR d.request_key LIKE 'review-round:%:check%')
							AND lower(coalesce(nullif(d.to_sha, ''), d.ref)) != lower(p.head_sha)
							AND NOT EXISTS (SELECT 1 FROM code_audits c
								WHERE c.pr_id = p.id AND c.purpose = ''
									AND c.request_key = 'pr-audit:' || p.id || ':' || lower(p.head_sha)
									AND NOT (c.status = 'cancelled' AND (c.requeued_as IS NOT NULL OR c.error LIKE ?))
									AND NOT (c.status = ? AND c.attempts != '' AND json_valid(c.attempts) AND coalesce(json_extract(c.attempts, '$[#-1].outcome'), '') = 'nothing')
									AND (c.status != ? OR c.created_at > coalesce(f.decided_at, 0))))
				)
			)
		ORDER BY p.id ASC LIMIT ?`,
		after, AuditFailed, AuditLimited, cutoff, AuditDone, supersededAuditPrefix+"%", AuditDone, AuditDone, verifySweepScanMax)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "list failed verifying follow-up audits to retry", "err", err)
		}
		return
	}
	ids, err := scanIDs(rows)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read failed verifying follow-up audits to retry", "err", err)
		}
		return
	}
	if len(ids) < verifySweepScanMax {
		// The end of the list: the next pass starts again from the first PR.
		s.verifySweepAfter.Store(0)
	} else {
		s.verifySweepAfter.Store(ids[len(ids)-1])
	}
	started := 0
	for i, prID := range ids {
		if ctx.Err() != nil {
			return
		}
		if started >= verifySweepBatchMax {
			// Resume after the last PR this pass checked.
			s.verifySweepAfter.Store(ids[i-1])
			return
		}
		pr, err := s.prByID(ctx, s.db.R, prID)
		if err != nil {
			continue
		}
		if plan, ok := s.verifyRetryPlanFor(ctx, pr); ok && (plan.exhausted || s.nowMS() < plan.notBeforeMS) {
			continue
		}
		if st := s.ensureVerifyingFollowUpAuditState(ctx, pr); st.started {
			started++
			pid := pr.ID
			s.goBG(func() { s.babysitStep(withoutLineLocks(context.WithoutCancel(ctx)), pid, false) })
		}
	}
}

// verifyRetryPlan is where the automatic retries of a pull request head's
// canonical audit stand once it ended failed or limited.
type verifyRetryPlan struct {
	auditID     int64
	key         string   // the request key the audit holds: an earlier head's when this head only carries its change
	keys        []string // the keys of every head with this change, the head's own first
	limited     bool     // the audit ended limited: every model out of quota or cooling down
	outage      bool     // limited, or failed as nothing could run it (verifyAuditOutage)
	exhausted   bool     // no retry is left: a person decides. Never so for an outage
	asks        bool     // a person is asked: exhausted, or an outage outlasted verifyOutageAskAfter
	retries     int      // retries made so far, all kinds
	try         int      // the number of the next retry among its kind
	of          int      // how many retries of its kind come before a person is asked
	notBeforeMS int64    // the earliest the next retry starts
}

// failedHeadAudits are the audits of pr's change that ended failed or limited,
// those a retry has since taken over from included.
func (s *Service) failedHeadAudits(ctx context.Context, pr *PullRequest) ([]int64, error) {
	heads, err := s.sameChangeHeads(ctx, pr)
	if err != nil {
		return nil, err
	}
	keys := map[string]bool{}
	for _, h := range heads {
		if h != "" {
			keys[fmt.Sprintf(prAuditKey, pr.ID, strings.ToLower(h))] = true
		}
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, request_key FROM code_audits
		WHERE pr_id = ? AND purpose = '' AND status IN (?, ?) AND request_key LIKE 'pr-audit:%'
		ORDER BY id`, pr.ID, AuditFailed, AuditLimited)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		var key string
		if err := rows.Scan(&id, &key); err != nil {
			return nil, err
		}
		if base, ok := prAuditBaseKey(key); ok && keys[base] {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

// verifyAuditOutage reports whether an audit that ended in status never got a
// model to do the work, so trying again later is all there is to do: it ended
// limited, or it failed and, in its last pass over its models, some were out
// (AuditAttempt.Outage) and none ran and failed by itself. A model that
// refused the task, or was passed over, says nothing either way. Nor does
// Fable being out (refusedEscalation): the model the chain names ran next.
// Historical pre-WP-2457 outage attempts are backfilled once at upgrade time
// (the outage backfill migration, WP-2643) so runtime code reads only
// AuditAttempt.Outage.
func verifyAuditOutage(status string, attempts []AuditAttempt) bool {
	if status == AuditLimited {
		return true
	}
	if len(attempts) == 0 {
		return false
	}
	last, outage := attempts[len(attempts)-1].Round, false
	for _, x := range attempts {
		if x.Round != last || refusedEscalation(x) {
			continue
		}
		switch {
		case x.Outage:
			outage = true
		case x.Outcome != "model" && x.Outcome != "skipped" && x.Outcome != "unavailable":
			return false
		}
	}
	return outage
}

// verifyOutageWait is how long after an outage the next retry waits, n
// retries having met one already: 30m, 1h, 2h, 4h, then every
// verifyLimitedRetryAfter.
func verifyOutageWait(n int) time.Duration {
	wait := verifyAuditRetryCooldown
	for ; n > 0 && wait < verifyLimitedRetryAfter; n-- {
		wait *= 2
	}
	return min(wait, verifyLimitedRetryAfter)
}

// verifyRetryPlanFor reads the plan for the change on pr's head: ok is false
// when no canonical audit of it has ended failed or limited. The audit may sit
// on an earlier head the change was carried from (sameChangeHeads), whose
// retries count too (WP-2457).
//
// An ordinary failure has verifyAuditMaxRetries retries, which in-memory
// pre-transaction failures share. An outage is the provider's, not the
// change's, so it spends none of those (WP-2337) and never runs out: each
// retry asks the provider again, ever further apart (verifyOutageWait), and
// after verifyOutageAskAfter a person is asked as well.
func (s *Service) verifyRetryPlanFor(ctx context.Context, pr *PullRequest) (p verifyRetryPlan, ok bool) {
	if pr == nil || pr.HeadSHA == "" {
		return p, false
	}
	p, ok, err := s.readVerifyRetryPlan(ctx, pr)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read a verifying follow-up audit's retries", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "err", err)
		}
		return verifyRetryPlan{}, false
	}
	return p, ok
}

func (s *Service) readVerifyRetryPlan(ctx context.Context, pr *PullRequest) (p verifyRetryPlan, ok bool, err error) {
	heads, err := s.sameChangeHeads(ctx, pr)
	if err != nil {
		return p, false, err
	}
	var fail verifyRetryFail
	for _, h := range heads {
		key := fmt.Sprintf(prAuditKey, pr.ID, strings.ToLower(h))
		if h == "" || slices.Contains(p.keys, key) {
			continue
		}
		p.keys = append(p.keys, key)
		f := s.getVerifyRetryFail(key)
		fail.count += f.count
		fail.lastAt = max(fail.lastAt, f.lastAt)
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, request_key, status, coalesce(finished_at, created_at), attempts FROM code_audits
		WHERE pr_id = ? AND purpose = '' AND status IN (?, ?) AND request_key LIKE 'pr-audit:%'
		ORDER BY id`, pr.ID, AuditFailed, AuditLimited)
	if err != nil {
		return p, false, err
	}
	defer rows.Close()
	var finishedAt int64
	var outages, failures int
	for rows.Next() {
		var id, ended int64
		var key, status, raw string
		if err := rows.Scan(&id, &key, &status, &ended, &raw); err != nil {
			return p, false, err
		}
		base, _, retried := strings.Cut(key, ":verify-retry:")
		if !slices.Contains(p.keys, base) {
			continue
		}
		var attempts []AuditAttempt
		_ = json.Unmarshal([]byte(raw), &attempts)
		outage := verifyAuditOutage(status, attempts)
		switch {
		case retried && outage:
			outages++
		case retried:
			failures++
		case p.key != p.keys[0]: // the head's own, else the newest
			finishedAt = ended
			p.auditID, p.key, p.limited, p.outage = id, key, status == AuditLimited, outage
		}
	}
	if err := rows.Err(); err != nil || p.auditID == 0 {
		return p, false, err
	}
	p.retries = outages + failures + fail.count
	if !p.outage {
		n := failures + fail.count
		p.try, p.of = n+1, verifyAuditMaxRetries
		p.exhausted = n >= verifyAuditMaxRetries
		p.asks = p.exhausted
		p.notBeforeMS = max(finishedAt, fail.lastAt) + verifyAuditRetryCooldown.Milliseconds()
		return p, true, nil
	}
	n := outages + fail.count
	p.try, p.of = n+1, verifyOutageAskAfter
	p.asks = n >= verifyOutageAskAfter
	wait := verifyOutageWait(outages)
	if p.limited {
		wait = verifyLimitedRetryAfter
	}
	p.notBeforeMS = finishedAt + wait.Milliseconds()
	if fail.count > 0 {
		// A retry that couldn't start waits as long as the outage's schedule
		// does at this point (never less: a failed start doesn't restart the
		// backoff), growing with each further failed start.
		failWait := verifyOutageWait(outages + fail.count - 1)
		if p.limited {
			failWait = verifyLimitedRetryAfter
		}
		p.notBeforeMS = max(p.notBeforeMS, fail.lastAt+failWait.Milliseconds())
	}
	return p, true, nil
}

// endedWhy says how the audit ended.
func (p verifyRetryPlan) endedWhy() string {
	switch {
	case p.limited:
		return "ran out of model quota"
	case p.outage:
		return "found no model or runner available"
	}
	return "failed"
}

// scheduledNote says in plain words that the retry is scheduled, and when; a
// retry already due (one held back for a while, as by a failed start) comes
// on the next check rather than at a time that has passed.
func (p verifyRetryPlan) scheduledNote(nowMS int64) string {
	at := "on its next check"
	if nowMS < p.notBeforeMS {
		at = "at " + time.UnixMilli(p.notBeforeMS).UTC().Format("15:04") + " UTC"
	}
	if p.asks {
		return fmt.Sprintf("its follow-up audit %s after %d retries; Waypoint retries it again %s", p.endedWhy(), p.retries, at)
	}
	return fmt.Sprintf("its follow-up audit %s; Waypoint retries it %s, try %d of %d", p.endedWhy(), at, p.try, p.of)
}

// verifyingRetryNote is p's scheduled note when a retry is still to come for
// pr, or "". It asks what ensureVerifyingFollowUpAuditState and
// retryFailedVerifyingAudit ask before they retry, without starting
// anything: a pull request that is closed, in conflict with its base, or
// fails verifyRetryGate (which also sees an audit queued or running on the
// head) gets no promise of a retry (audit 4227.1). Its caller, auditHolds,
// has found the unverified fixes; asking unverifiedFollowUpInfo here would
// recurse into auditHolds through branchUnarmedBlock.
func (s *Service) verifyingRetryNote(ctx context.Context, pr *PullRequest, p verifyRetryPlan, maxDecidedAt int64) string {
	if p.exhausted || pr.Outside || pr.SupersededAt != nil || (pr.State != "open" && pr.State != "draft") {
		return ""
	}
	// A conflict stops every retry until it is resolved; a merge check that
	// is still running passes.
	if conflict, _ := pr.mergeState(s.now()); conflict {
		return ""
	}
	if _, can, _ := s.verifyRetryGate(ctx, pr, maxDecidedAt); !can {
		return ""
	}
	return p.scheduledNote(s.nowMS())
}

// unverifiedHold is the merge hold of findings (ids) of one audit, named by
// subject, that an agent marked fixed and no follow-up audit has verified:
// what is being done about it, and what else would lift it.
func (s *Service) unverifiedHold(ctx context.Context, pr *PullRequest, subject string, ids []string, maxDecidedAt int64) string {
	hold := fmt.Sprintf("%s has %d finding%s marked fixed by an agent without a verifying follow-up audit (%s)",
		subject, len(ids), plural(len(ids)), strings.Join(ids, ", "))
	var note string
	p, ok := s.verifyRetryPlanFor(ctx, pr)
	if ok {
		note = s.verifyingRetryNote(ctx, pr, p, maxDecidedAt)
	}
	switch {
	case ok && p.asks && note != "":
		return fmt.Sprintf("%s; %s: Waypoint retries it automatically (a person with audits.run can re-run it sooner with wp audit rerun %d, or push a new commit or confirm)", hold, note, p.auditID)
	case ok && p.asks:
		return fmt.Sprintf("%s; automatic follow-up audit #%d %s after %d retries: a person can re-run it with wp audit rerun %d (job tokens lack audits.run), push a new commit, or confirm",
			hold, p.auditID, p.endedWhy(), p.retries, p.auditID)
	case note != "":
		return fmt.Sprintf("%s; %s: wait for it, push a new commit, or have a person confirm", hold, note)
	}
	if disputed := s.disputedVerifyingAuditNote(ctx, pr, maxDecidedAt); disputed != "" {
		return fmt.Sprintf("%s; %s: push a fix or have a person confirm", hold, disputed)
	}
	return hold + ": push the fix and wait for the follow-up audit, or have a person confirm"
}

// disputedVerifyingAuditNote reports when a qualifying full follow-up audit
// already ran on pr's current head after maxDecidedAt, has no open/confirmed
// findings left, and failed to verify only because an agent rejected a
// critical/high finding in a way the merge gate doesn't accept
// (verifierRefusedRejections); it names those findings (WP-2734).
func (s *Service) disputedVerifyingAuditNote(ctx context.Context, pr *PullRequest, maxDecidedAt int64) string {
	if pr == nil || pr.HeadSHA == "" {
		return ""
	}
	heads, err := s.sameChangeHeads(ctx, pr)
	if err != nil {
		return ""
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT a.id, a.target, a.base, a.ref, coalesce(a.to_sha, ''), a.model, a.created_at, coalesce(a.attempts, '')
		FROM code_audits a
		WHERE a.pr_id = ? AND a.purpose = '' AND a.status = ? AND a.target IN ('pr', 'branch')
			AND a.model != ? AND `+verifierInstructionsSQL+`
			AND a.paths = '[]' AND a.exclude = '[]' AND a.min_severity = '' AND a.focus = '[]' AND a.max_findings = 0
		ORDER BY a.id DESC`,
		pr.ID, AuditDone, ownReportModel, DefaultAuditInstructions)
	if err != nil {
		return ""
	}
	type cand struct {
		id                              int64
		target, base, ref, toSHA, model string
		createdAt                       int64
		attempts                        string
	}
	var cands []cand
	for rows.Next() {
		var c cand
		if rows.Scan(&c.id, &c.target, &c.base, &c.ref, &c.toSHA, &c.model, &c.createdAt, &c.attempts) == nil {
			cands = append(cands, c)
		}
	}
	_ = rows.Close()
	for _, c := range cands {
		if c.createdAt <= maxDecidedAt || !prVerifierModelQualifies(c.model) || auditAttemptsReadNothing(c.attempts) {
			continue
		}
		if c.target == "branch" && c.base != "" && pr.BaseRef != "" && c.base != pr.BaseRef {
			continue
		}
		sha := auditTargetSHA(c.toSHA, c.ref)
		if sha == "" || !slices.ContainsFunc(heads, func(h string) bool { return kernel.SameSHA(sha, h) }) {
			continue
		}
		var openCount int
		if s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM code_audit_findings
			WHERE audit_id = ? AND severity IN ('critical', 'high') AND state IN ('open', 'confirmed')`, c.id).Scan(&openCount) != nil || openCount > 0 {
			continue
		}
		refused, err := s.verifierRefusedRejections(ctx, pr.ID, c.id)
		if err != nil {
			continue
		}
		disputed := make([]string, len(refused))
		for i, ord := range refused {
			disputed[i] = fmt.Sprintf("%d.%d", c.id, ord)
		}
		if len(disputed) > 0 {
			return fmt.Sprintf("follow-up audit #%d ran on %s but couldn't verify because critical/high finding%s (%s) %s rejected by an agent without confirmation",
				c.id, short(sha), plural(len(disputed)), strings.Join(disputed, ", "), map[bool]string{true: "was", false: "were"}[len(disputed) == 1])
		}
	}
	return ""
}

// verifyRetryGate is what retryFailedVerifyingAudit checks before it retries
// pr's failed or limited verifying audit: ok is false when no retry can start
// (a fork head, an inactive project, no babysit owner, or a done, active or
// plain-cancelled full PR audit already covering the head's change). waiting
// reports such an audit queued or running, created after maxDecidedAt and
// within auditWaitMax; owner is who the retry runs for.
func (s *Service) verifyRetryGate(ctx context.Context, pr *PullRequest, maxDecidedAt int64) (owner int64, ok, waiting bool) {
	if pr.headRepo != "" && !strings.EqualFold(pr.headRepo, pr.Repo) {
		return 0, false, false
	}
	if active, err := s.projectActiveForPR(ctx, pr); err != nil || !active {
		return 0, false, false
	}
	owner, err := s.babysitOwnerErr(ctx, pr)
	if err != nil || owner == 0 {
		return 0, false, false
	}
	heads, err := s.sameChangeHeads(ctx, pr)
	if err != nil {
		return 0, false, false
	}
	// Only retry when no done, active, or plain-cancelled full PR audit already
	// covers this head's change (for a verifying retry with maxDecidedAt > 0, an
	// earlier done audit created before minCreatedAt = maxDecidedAt+1 cannot
	// verify the fix, while a done audit created at/after minCreatedAt already
	// ran for this head and its own findings must not be overwritten).
	minCreatedAt := int64(0)
	if maxDecidedAt > 0 {
		minCreatedAt = maxDecidedAt + 1
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT a.id, a.target, a.base, a.ref, coalesce(a.to_sha, ''), coalesce(a.request_key, ''), a.status, a.created_at, coalesce(j.started_at, 0), a.model, a.instructions, a.requested_via, coalesce(a.attempts, '')
		FROM code_audits a LEFT JOIN runner_jobs j ON j.id = a.job_id
		WHERE a.pr_id = ? AND a.purpose = ''
		AND a.target IN ('pr', 'branch') AND a.paths = '[]' AND a.exclude = '[]'
		AND a.min_severity = '' AND a.focus = '[]' AND a.max_findings = 0
		AND NOT `+cancelledRequeuedSQL+`
		AND NOT (a.status = ? AND a.error LIKE ?)
		ORDER BY a.id DESC`, pr.ID, AuditCancelled, supersededAuditPrefix+"%")
	if err != nil {
		return 0, false, false
	}
	type gateCand struct {
		id                                   int64
		target, base, ref, toSHA, reqKey, st string
		createdAt, startedAt                 int64
		model, instructions, via, attempts   string
	}
	var cands []gateCand
	for rows.Next() {
		var c gateCand
		if err := rows.Scan(&c.id, &c.target, &c.base, &c.ref, &c.toSHA, &c.reqKey, &c.st, &c.createdAt, &c.startedAt, &c.model, &c.instructions, &c.via, &c.attempts); err != nil {
			_ = rows.Close()
			if readFault(err) {
				s.log.WarnContext(ctx, "scan pull request audits before verifying retry", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "err", err)
			}
			return 0, false, false
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		if readFault(err) {
			s.log.WarnContext(ctx, "read pull request audits before verifying retry", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "err", err)
		}
		return 0, false, false
	}
	if err := rows.Close(); err != nil {
		return 0, false, false
	}
	nowMS := s.nowMS()
	hasNonFailed := false
	for _, c := range cands {
		if _, _, isCheck := parseCheckAuditKey(c.reqKey); isCheck {
			continue
		}
		if c.target == "branch" && c.base != "" && pr.BaseRef != "" && c.base != pr.BaseRef {
			continue
		}
		sha := strings.TrimSpace(c.toSHA)
		if sha == "" {
			sha = strings.TrimSpace(c.ref)
		}
		matched := slices.ContainsFunc(heads, func(h string) bool { return kernel.SameSHA(sha, h) })
		if !matched && c.target == "branch" && strings.TrimSpace(c.toSHA) == "" && (c.st == AuditQueued || c.st == AuditRunning || c.st == AuditCancelled) {
			if bpSHA := s.handedBranchAuditHeadSHA(ctx, c.id, c.reqKey); bpSHA != "" &&
				slices.ContainsFunc(heads, func(h string) bool { return kernel.SameSHA(bpSHA, h) }) {
				matched = true
			}
		}
		if !matched {
			continue
		}
		if !prVerifierModelQualifies(c.model) || !verifierInstructionsQualify(c.instructions, c.via, c.reqKey) {
			continue
		}
		if c.st != AuditFailed && c.st != AuditLimited {
			if c.st == AuditDone && auditAttemptsReadNothing(c.attempts) {
				continue
			}
			if minCreatedAt > 0 && c.st == AuditDone && c.createdAt < minCreatedAt {
				continue
			}
			hasNonFailed = true
			if c.st == AuditQueued || c.st == AuditRunning {
				anchor := max(c.createdAt, c.startedAt)
				if (minCreatedAt == 0 || c.createdAt >= minCreatedAt) && nowMS-anchor < auditWaitMax.Milliseconds() {
					waiting = true
				}
			}
		}
	}
	if hasNonFailed {
		return 0, false, waiting
	}
	return owner, true, false
}

// heldState is what a babysit does while p's next retry is still to come.
func (p verifyRetryPlan) heldState(nowMS int64) verifyAuditState {
	if p.exhausted {
		return verifyAuditState{}
	}
	return verifyAuditState{retryLater: true, retryNote: p.scheduledNote(nowMS), outageAsk: p.asks}
}

// verifyRetryNotStarted counts a retry that couldn't start against the
// request key baseKey, and returns how pr's retries stand after it: one that
// is still to come holds the pull request as it did before the failed start.
func (s *Service) verifyRetryNotStarted(ctx context.Context, pr *PullRequest, baseKey string) verifyAuditState {
	s.noteVerifyRetryFail(baseKey)
	plan, ok := s.verifyRetryPlanFor(ctx, pr)
	if !ok {
		return verifyAuditState{}
	}
	return plan.heldState(s.nowMS())
}

// retryFailedVerifyingAudit retries a failed or quota-limited canonical
// pr-audit of the change on pr.HeadSHA when an earlier audit's agent-marked
// fix still waits for verification (even when AuditPRs is off, WP-2274), as
// verifyRetryPlanFor schedules it. When a qualifying
// verifying audit is still queued or running within auditWaitMax, it returns
// waiting=true so babysitStep keeps watching instead of parking in needs_person.
func (s *Service) retryFailedVerifyingAudit(ctx context.Context, pr *PullRequest, maxDecidedAt int64) verifyAuditState {
	owner, ok, waiting := s.verifyRetryGate(ctx, pr, maxDecidedAt)
	if !ok {
		return verifyAuditState{waiting: waiting}
	}

	baseKey := fmt.Sprintf(prAuditKey, pr.ID, strings.ToLower(pr.HeadSHA))
	plan, found := s.verifyRetryPlanFor(ctx, pr)
	if !found {
		return verifyAuditState{}
	}
	failedID := plan.auditID
	if plan.exhausted {
		if s.markVerifyRetryExhaustedLogged(baseKey) {
			s.log.InfoContext(ctx, "verifying follow-up audit retries exhausted", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "audit", failedID, "retries", plan.retries)
		}
		return verifyAuditState{}
	}
	if s.nowMS() < plan.notBeforeMS {
		return plan.heldState(s.nowMS())
	}
	totalRetries := plan.retries

	failed, err := s.auditRow(ctx, failedID)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read failed verifying audit for retry", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "audit", failedID, "err", err)
		}
		return s.verifyRetryNotStarted(ctx, pr, baseKey)
	}
	ledger, err := s.auditLedger(ctx, pr)
	if err != nil {
		s.log.WarnContext(ctx, "build ledger for verifying follow-up audit retry", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "audit", failedID, "err", err)
		return s.verifyRetryNotStarted(ctx, pr, baseKey)
	}
	over, err := s.auditedBefore(ctx, pr)
	if err != nil {
		s.log.WarnContext(ctx, "read prior audited head for verifying follow-up audit retry", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "audit", failedID, "err", err)
		return s.verifyRetryNotStarted(ctx, pr, baseKey)
	}
	minCreatedAt := int64(0)
	if maxDecidedAt > 0 {
		minCreatedAt = maxDecidedAt + 1
	}
	in := AuditInput{
		PRID:               pr.ID,
		Via:                "system",
		owner:              owner,
		head:               pr.HeadSHA,
		ledger:             ledger,
		over:               over,
		requestKey:         baseKey,
		replaceAuditID:     failedID,
		weakest:            failed.Weakest,
		targetFamily:       failed.targetFamily,
		noOpenLLMsFeedback: failed.noOpenLLMsFeedback,
		minCreatedAt:       minCreatedAt,
	}
	if len(failed.chain) > 0 && (failed.targetFamily != "" || failed.explicitModels || !s.isDefaultAuditModels(ctx, askedModels(failed))) {
		in.chain = slices.Clone(failed.chain)
		in.explicitModels = failed.explicitModels
	}
	if !in.noOpenLLMsFeedback {
		if pid, perr := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo); perr == nil && pid != 0 {
			if mm, _, hasMM := s.councilConfigFor(ctx, owner, pid, pr.Repo); hasMM && !mm.ReportOpenLLMs {
				in.noOpenLLMsFeedback = true
			}
		}
	}
	prep, existing, err := s.prepareAudit(ctx, SystemActor(), in)
	if err != nil {
		s.log.WarnContext(ctx, "prepare verifying follow-up audit retry", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "audit", failedID, "err", err)
		return s.verifyRetryNotStarted(ctx, pr, baseKey)
	}
	if existing != nil || prep == nil {
		return verifyAuditState{}
	}

	unlock := s.auditLocks.lock(failedID)
	cur, err := s.auditRow(ctx, failedID)
	if err != nil || cur.requestKey != plan.key || (cur.Status != AuditFailed && cur.Status != AuditLimited) {
		unlock()
		return verifyAuditState{}
	}
	var newID int64
	var inserted bool
	err = s.write(ctx, SystemActor(), func(t *tx) error {
		var prState, prHead string
		if qerr := t.QueryRowContext(ctx, `SELECT state, head_sha FROM pull_requests WHERE id = ?`, pr.ID).Scan(&prState, &prHead); qerr != nil {
			if errors.Is(qerr, sql.ErrNoRows) {
				return nil
			}
			return qerr
		}
		if (prState != "open" && prState != "draft") || !kernel.SameSHA(prHead, prep.audit.Ref) {
			return nil
		}
		var clashID int64
		if qerr := t.QueryRowContext(ctx, `SELECT id FROM code_audits WHERE request_key = ? AND id != ?`, prep.requestKey, failedID).Scan(&clashID); qerr == nil {
			return nil
		} else if !errors.Is(qerr, sql.ErrNoRows) {
			return qerr
		}
		res, err := t.ExecContext(ctx, `UPDATE code_audits
			SET request_key = request_key || ':verify-retry:' || id
			WHERE id = ? AND request_key = ? AND status IN (?, ?)`,
			failedID, plan.key, AuditFailed, AuditLimited)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		newID, err = s.insertAuditTx(ctx, t, prep)
		if err != nil {
			return err
		}
		inserted = true
		return nil
	})
	unlock()
	if err != nil {
		s.log.WarnContext(ctx, "retry verifying follow-up audit", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "audit", failedID, "err", err)
		return s.verifyRetryNotStarted(ctx, pr, baseKey)
	}
	if inserted {
		for _, key := range plan.keys {
			s.clearVerifyRetryFail(key)
		}
		s.clearPRAuditDeferred(ctx, pr.ID)
		s.noteAuditHeadDiff(ctx, pr)
		s.log.InfoContext(ctx, "retrying verifying follow-up audit", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "replaced", failedID, "audit", newID, "attempt", totalRetries+1)
		return verifyAuditState{started: true, waiting: true}
	}
	return verifyAuditState{}
}

// prAuthorModel names what wrote a pull request's change, for keeping its
// audit from the same family of model (gatewayExcludeFor): the model of the
// newest agent session on its branch, and the coding agent its own text
// names. "" when neither is known (a person's pull request).
func (s *Service) prAuthorModel(ctx context.Context, pr *PullRequest) string {
	var model string
	if pr.HeadRef != "" && pr.HeadRef != pr.BaseRef {
		if err := s.db.R.QueryRowContext(ctx, `SELECT model FROM agent_sessions WHERE branch = ? AND lower(repo) = lower(?) AND model != ''
			ORDER BY last_seen_at DESC, id DESC LIMIT 1`, pr.HeadRef, pr.Repo).Scan(&model); err != nil && !errors.Is(err, sql.ErrNoRows) {
			s.log.Info("a pull request's author model", "repo", pr.Repo, "number", pr.Number, "err", err)
		}
	}
	return strings.TrimSpace(model + " " + pr.Agent)
}

// cancelledRequeuedSQL matches a cancelled audit whose slot was released for a
// replacement (CancelAndRequeueAudit, WP-2155): it neither satisfies
// headAudited nor shadows earlier or later finished audits in newestOf, while
// plain cancellations retain their fail-open waive semantics.
const cancelledRequeuedSQL = `(a.status = 'cancelled' AND a.requeued_as IS NOT NULL)`

// handedBranchAuditHeadSHA returns the pre-PR round's recorded head_sha for an
// in-flight handed-over branch audit whose to_sha is not yet populated
// (WP-2570, WP-ADR178), or "" when none is recorded.
func (s *Service) handedBranchAuditHeadSHA(ctx context.Context, auditID int64, reqKey string) string {
	if roundID := roundOfKey(reqKey); roundID != 0 {
		if bp := roundBeforePR(ctx, s.db.R, roundID); bp != nil {
			if sha := strings.TrimSpace(bp.HeadSHA); shaRE.MatchString(sha) {
				return sha
			}
		}
	}
	var raw string
	if s.db.R.QueryRowContext(ctx, `SELECT before_pr FROM work_log WHERE kind = 'review' AND audit_id = ? AND before_pr != '' ORDER BY id DESC LIMIT 1`, auditID).Scan(&raw) == nil && raw != "" {
		var bp beforePR
		if json.Unmarshal([]byte(raw), &bp) == nil {
			if sha := strings.TrimSpace(bp.HeadSHA); shaRE.MatchString(sha) {
				return sha
			}
		}
	}
	return ""
}

// headAudited: some audit of the pull request, in any state, read this
// head's change (a footprint check or mark check isn't one). Handed-over pre-PR
// branch audits (target='branch', purpose=”, pr_id set) are recognized via
// coalesce(nullif(to_sha, ”), ref) and, while still queued/running with empty
// to_sha, via their round's before_pr.head_sha
// (WP-2570, WP-ADR178). A review round's audit handed to the pull request that
// ended without an answer doesn't count: it was the change's review, and
// nothing else would replace it (WP-1250). An audit Waypoint auto-cancelled as
// superseded by a push also doesn't count, so a branch reset back to that
// commit still owes its audit (WP-2153). A cancelled audit that was requeued
// (requeued_as IS NOT NULL, WP-2155) doesn't count either: only its
// replacement covers the head. Plain cancelled audits still count (waived),
// and the pull request's own audit still counts in any other state, even when
// a round reused it: asking again by its key would only find it.
func (s *Service) headAudited(ctx context.Context, pr *PullRequest) (bool, error) {
	return s.headAuditedOpt(ctx, pr, 0, false)
}

func (s *Service) headAuditedOpt(ctx context.Context, pr *PullRequest, minCreatedAt int64, skipReadNothing bool) (bool, error) {
	heads, err := s.sameChangeHeads(ctx, pr)
	if err != nil {
		return false, err
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT a.id, a.target, a.base, a.ref, coalesce(a.to_sha, ''), a.model, a.status, coalesce(a.request_key, ''), a.created_at, coalesce(a.attempts, '')
		FROM code_audits a WHERE a.pr_id = ? AND a.purpose = ''
		AND a.target IN ('pr', 'branch') AND a.model != ? AND `+verifierInstructionsSQL+`
		AND a.paths = '[]' AND a.exclude = '[]'
		AND a.min_severity = '' AND a.focus = '[]' AND a.max_findings = 0
		AND NOT `+cancelledRequeuedSQL+`
		AND NOT (a.status = ? AND a.error LIKE ?)
		AND NOT (a.status IN (?, ?) AND a.request_key NOT LIKE 'pr-audit:%'
			AND (a.request_key LIKE 'review-round:%'
				OR EXISTS (SELECT 1 FROM work_log w WHERE w.kind = 'review' AND w.audit_id = a.id)))`, pr.ID, ownReportModel, DefaultAuditInstructions, AuditCancelled, supersededAuditPrefix+"%", AuditFailed, AuditLimited)
	if err != nil {
		return false, err
	}
	type cand struct {
		id                                                        int64
		target, base, ref, toSHA, model, status, reqKey, attempts string
		createdAt                                                 int64
	}
	var cands []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.id, &c.target, &c.base, &c.ref, &c.toSHA, &c.model, &c.status, &c.reqKey, &c.createdAt, &c.attempts); err != nil {
			_ = rows.Close()
			return false, err
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	for _, c := range cands {
		if _, _, isCheck := parseCheckAuditKey(c.reqKey); isCheck {
			continue
		}
		if !prVerifierModelQualifies(c.model) {
			continue
		}
		if skipReadNothing && c.status == AuditDone && auditAttemptsReadNothing(c.attempts) {
			continue
		}
		if minCreatedAt > 0 && c.createdAt < minCreatedAt {
			continue
		}
		if c.target == "branch" && c.base != "" && pr.BaseRef != "" && c.base != pr.BaseRef {
			continue
		}
		sha := strings.TrimSpace(c.toSHA)
		if sha == "" {
			sha = strings.TrimSpace(c.ref)
		}
		if slices.ContainsFunc(heads, func(h string) bool { return sameSHA(sha, h) }) {
			return true, nil
		}
		// A handed-over branch audit with no to_sha yet (or cancelled before it
		// had one) only covers the head its round recorded; the branch name
		// alone may now name a newer head the audit never read.
		if c.target == "branch" && strings.TrimSpace(c.toSHA) == "" && (c.status == AuditQueued || c.status == AuditRunning || c.status == AuditCancelled) {
			if bpSHA := s.handedBranchAuditHeadSHA(ctx, c.id, c.reqKey); bpSHA != "" &&
				slices.ContainsFunc(heads, func(h string) bool { return sameSHA(bpSHA, h) }) {
				return true, nil
			}
		}
	}
	return false, nil
}

// sameChangeHeads are the commits an audit of which covers pr's head: the
// head, and, when it only merged the base in cleanly or was a Waypoint
// merge-queue renumber commit, every head known to carry the same change
// (WP-1808, WP-1852, WP-2088). Projects with AuditPRs on and no review rules
// record a sentinel diff-hash row in reviewed_heads (auditCarryRuleID) so
// clean base merges carry audits there too.
func (s *Service) sameChangeHeads(ctx context.Context, pr *PullRequest) ([]string, error) {
	return s.sameChangeHeadsQ(ctx, s.db.R, pr)
}

func (s *Service) sameChangeHeadsQ(ctx context.Context, q queryer, pr *PullRequest) ([]string, error) {
	heads := []string{pr.HeadSHA}
	from := pr.contentHeadSHA()
	if from == pr.HeadSHA {
		return heads, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT head_sha FROM reviewed_heads WHERE pr_id = ? AND content_sha = ?`, pr.ID, from)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	heads = append(heads, from)
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		heads = append(heads, h)
	}
	return heads, rows.Err()
}

// auditCoversPRHead reports whether pr's current head (or a clean base merge
// carrying the same diff) is still at auditedSHA.
func (s *Service) auditCoversPRHead(ctx context.Context, q queryer, pr *PullRequest, auditedSHA string) (bool, error) {
	if auditedSHA == "" || pr == nil || pr.HeadSHA == "" {
		return false, nil
	}
	heads, err := s.sameChangeHeadsQ(ctx, q, pr)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(heads, func(h string) bool { return kernel.SameSHA(h, auditedSHA) }), nil
}

// cancelSupersededPRAudits stops queued or running PR-owned audits targeting
// older commits when Waypoint can reliably verify via the forge that the pull
// request's live head strictly supersedes the audit's target SHA and does not
// carry the same diff (WP-2153). Any ambiguity or forge error fails safe and
// leaves the audit alone.
func (s *Service) cancelSupersededPRAudits(ctx context.Context, prID int64) {
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil || pr.Outside || (pr.State != "open" && pr.State != "draft") || !shaRE.MatchString(pr.HeadSHA) {
		return
	}
	if s.renumberUncarried(ctx, pr) {
		return
	}
	heads, err := s.sameChangeHeads(ctx, pr)
	if err != nil {
		return
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, ref, coalesce(request_key, '') FROM code_audits
		WHERE pr_id = ? AND purpose = '' AND request_key LIKE 'pr-audit:%' AND status IN (?, ?) AND `+notRoundAudit+`
		ORDER BY id`, pr.ID, AuditQueued, AuditRunning)
	if err != nil {
		return
	}
	type candidate struct {
		id     int64
		ref    string
		reqKey string
	}
	var rawCands []candidate
	for rows.Next() {
		var c candidate
		if rows.Scan(&c.id, &c.ref, &c.reqKey) != nil {
			continue
		}
		if !shaRE.MatchString(c.ref) || slices.ContainsFunc(heads, func(h string) bool { return kernel.SameSHA(c.ref, h) }) {
			continue
		}
		rawCands = append(rawCands, c)
	}
	if rerr := rows.Err(); rerr != nil {
		_ = rows.Close()
		return
	}
	_ = rows.Close()
	var cands []candidate
	for _, c := range rawCands {
		// If this is one half of a paired first-head audit whose sibling on
		// that head already finished, the new head will only receive a single
		// follow-up diff audit over that head rather than another full pair;
		// let the second full audit finish so its model family still audits
		// the first head in full (Audit #2851.2).
		if peerKey := prAuditPeerKey(c.reqKey); peerKey != "" {
			var peerDone int
			if s.db.R.QueryRowContext(ctx, `SELECT 1 FROM code_audits WHERE pr_id = ? AND purpose = '' AND request_key = ? AND status = ?`,
				pr.ID, peerKey, AuditDone).Scan(&peerDone) == nil {
				continue
			}
		}
		cands = append(cands, c)
	}
	if len(cands) == 0 {
		return
	}
	refs := make([]string, len(cands))
	for i, c := range cands {
		refs[i] = c.ref
	}
	gone := s.supersededRefs(ctx, pr, refs)
	for i, c := range cands {
		if gone[i] {
			s.cancelVerifiedSupersededPRAudit(ctx, pr, c.id, c.ref)
		}
	}
}

// sweepSupersededPRAudits re-checks pull requests with active PR-owned audits
// so a missed push-time cancel (e.g. a transient forge error, in-flight
// renumber, or server restart) is retried on the periodic audit sweep (WP-2153).
func (s *Service) sweepSupersededPRAudits(ctx context.Context) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT pr_id FROM code_audits
		WHERE pr_id IS NOT NULL AND purpose = '' AND request_key LIKE 'pr-audit:%' AND status IN (?, ?) AND `+notRoundAudit+`
		ORDER BY pr_id`, AuditQueued, AuditRunning)
	if err != nil {
		return
	}
	ids, err := scanIDs(rows)
	if err != nil {
		return
	}
	// Resume after the last pull request visited, so a slow forge that ends
	// one sweep early doesn't starve the later pull requests on every cycle.
	cur := s.supersededCursor.Load()
	start := slices.IndexFunc(ids, func(id int64) bool { return id > cur })
	if start > 0 {
		ids = append(ids[start:], ids[:start]...)
	}
	for _, prID := range ids {
		if ctx.Err() != nil {
			return
		}
		s.supersededCursor.Store(prID)
		s.cancelSupersededPRAudits(ctx, prID)
	}
}

// renumberUncarried: pr's head is a Waypoint renumber commit whose carry of
// the earlier head's reviews and audits isn't recorded yet (in flight, or
// recorded without the carry), so its audits are left alone (WP-2153).
func (s *Service) renumberUncarried(ctx context.Context, pr *PullRequest) bool {
	return s.renumbering(pr.ID) || (pr.carriedSHA == "" && s.isRenumberCommit(ctx, pr.ID, pr.HeadSHA))
}

// notRoundAudit is true of a code_audits row no review round has taken as
// its audit (auditForRound can reuse the pull request's own one): the round
// owns it then, and a superseded-push cancel would end it under the round.
const notRoundAudit = `NOT EXISTS (SELECT 1 FROM work_log w WHERE w.kind = 'review' AND w.audit_id = code_audits.id)`

// supersessionTimeout bounds the forge reads of one supersession check: the
// push-time cancel, a periodic sweep, or the advanceAudit safety net (WP-2153).
const supersessionTimeout = 15 * time.Second

// supersessionCandidate is the safety net's check before advanceAudit queues
// a new runner job for a queued PR-owned audit, from the database alone: the
// audit's pull request and ref when the audit is a pr-audit no round took,
// with no job, whose ref is no longer one of the head's same-change heads, so
// the push-time cancel may have missed it (e.g. a transient forge error or an
// in-flight renumber). ok false (the common case) needs no forge call.
func (s *Service) supersessionCandidate(ctx context.Context, auditID int64) (pr *PullRequest, ref string, ok bool) {
	var prID int64
	err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(pr_id, 0), ref FROM code_audits
		WHERE id = ? AND pr_id IS NOT NULL AND purpose = '' AND request_key LIKE 'pr-audit:%' AND status = ? AND job_id IS NULL AND `+notRoundAudit,
		auditID, AuditQueued).Scan(&prID, &ref)
	if err != nil || prID == 0 || !shaRE.MatchString(ref) {
		return nil, "", false
	}
	pr, err = s.prByID(ctx, s.db.R, prID)
	if err != nil || pr.Outside || (pr.State != "open" && pr.State != "draft") || !shaRE.MatchString(pr.HeadSHA) {
		return nil, "", false
	}
	if s.renumberUncarried(ctx, pr) {
		return nil, "", false
	}
	heads, err := s.sameChangeHeads(ctx, pr)
	if err != nil || slices.ContainsFunc(heads, func(h string) bool { return kernel.SameSHA(ref, h) }) {
		return nil, "", false
	}
	return pr, ref, true
}

// cancelIfSupersededPRAudit is the safety net's forge half for a
// supersessionCandidate: it cancels the audit when supersededRefs finds ref
// superseded, rather than burning another runner slot.
func (s *Service) cancelIfSupersededPRAudit(ctx context.Context, pr *PullRequest, auditID int64, ref string) bool {
	if !s.supersededRefs(ctx, pr, []string{ref})[0] {
		return false
	}
	return s.cancelVerifiedSupersededPRAudit(ctx, pr, auditID, ref)
}

// supersededRefs is the forge half shared by the push-time cancel, the
// periodic sweep and the advanceAudit safety net: for each audited ref of
// pr, whether the forge shows pr's live head strictly supersedes it
// (strictAncestor) with a different change (headChange.doubt), and the
// forge's pull request is open at pr.HeadSHA. Any forge error or doubt
// leaves a ref false (WP-2153). Ancestry is checked first: immutable SHA
// comparisons are cached in aheadCache, so diverged force-pushed pull
// requests cost no GetPR or diff read on later sweeps.
func (s *Service) supersededRefs(ctx context.Context, pr *PullRequest, refs []string) []bool {
	out := make([]bool, len(refs))
	prc, ok1 := s.Forges.(ForgePRs)
	ucl, ok2 := s.Forges.(ForgeUpToDate)
	if !ok1 || !ok2 {
		return out
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return out
	}
	rctx, cancel := context.WithTimeout(ctx, supersessionTimeout)
	defer cancel()
	var older []int
	for i, ref := range refs {
		if ok, err := strictAncestor(rctx, ucl, f, pr.Repo, ref, pr.HeadSHA); err == nil && ok {
			older = append(older, i)
		}
	}
	if len(older) == 0 {
		return out
	}
	// The live head is read before its diff and again after (below): the
	// diff is read by pull request, not by commit.
	fp, why := livePRAtHead(rctx, prc, f, pr)
	if why != "" {
		return out
	}
	hc := &headChange{s: s, prc: prc, f: f, pr: pr, fp: fp}
	found := false
	for _, i := range older {
		if hc.doubt(rctx, refs[i]) != "" {
			continue
		}
		out[i], found = true, true
	}
	if !found {
		return out
	}
	if _, why := livePRAtHead(rctx, prc, f, pr); why != "" {
		return make([]bool, len(refs))
	}
	return out
}

// headChange is what the forge says of a pull request's live head, read at
// most once for all of the head's older audited refs: its diff's hash, and
// its parents (WP-2153).
type headChange struct {
	s   *Service
	prc ForgePRs
	f   *Forge
	pr  *PullRequest
	fp  *ForgePR

	hashRead bool
	hash     string
	hashErr  error

	parentsRead bool
	parents     []string
	parentsErr  error
}

// doubt is "" when the head's change is reliably not ref's, so ref's audit
// no longer covers it; otherwise why that can't be told. With ref's diff
// hash recorded (reviewed_heads), the head's diff is read and compared: a
// clean base merge whose carry wasn't recorded (a transient forge error in
// carryDecision) hashes the same and is left alone. With none recorded, only
// a single-parent head is told apart, since a merge may be a clean base merge
// carrying ref's diff.
func (h *headChange) doubt(ctx context.Context, ref string) string {
	hashes, err := h.s.recordedDiffHashes(ctx, h.pr.ID, ref)
	switch {
	case err != nil:
		return "the audited head's recorded diff couldn't be read: " + err.Error()
	case len(hashes) > 1:
		return "the audited head has more than one recorded diff"
	case len(hashes) == 1:
		got, err := h.diffHash(ctx)
		if err != nil {
			return "the head's diff couldn't be read: " + err.Error()
		}
		if got == hashes[0] {
			return "the head's diff is the audited head's"
		}
		return ""
	}
	ps, err := h.headParents(ctx)
	if err != nil {
		return "the head's parents couldn't be read: " + err.Error()
	}
	if len(ps) != 1 {
		return "the head is a merge over an audited head with no recorded diff"
	}
	return ""
}

func (h *headChange) diffHash(ctx context.Context) (string, error) {
	if !h.hashRead {
		h.hashRead = true
		var diff string
		diff, h.hashErr = h.prc.PRDiff(ctx, h.f, h.pr.Repo, h.fp)
		if h.hashErr == nil {
			h.hash = udiff.ChangeHash(diff)
		}
	}
	return h.hash, h.hashErr
}

func (h *headChange) headParents(ctx context.Context) ([]string, error) {
	if !h.parentsRead {
		h.parentsRead = true
		sc, ok := h.s.Forges.(commitParenter)
		if !ok {
			h.parentsErr = errors.New("forge cannot list commit parents")
		} else {
			h.parents, h.parentsErr = sc.CommitParents(ctx, h.f, h.pr.Repo, h.pr.HeadSHA)
		}
	}
	return h.parents, h.parentsErr
}

// recordedDiffHashes are the distinct diff hashes recorded for a pull
// request's head (reviewed_heads); a renumber carry's not yet hashed is none.
func (s *Service) recordedDiffHashes(ctx context.Context, prID int64, head string) ([]string, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT diff_hash FROM reviewed_heads WHERE pr_id = ? AND head_sha = ? AND diff_hash != ''`, prID, head)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// livePRAtHead is the forge's pull request when it is open (or draft) at
// pr.HeadSHA; otherwise why not, and callers fail safe.
func livePRAtHead(ctx context.Context, prc ForgePRs, f *Forge, pr *PullRequest) (*ForgePR, string) {
	fp, err := prc.GetPR(ctx, f, pr.Repo, pr.Number)
	switch {
	case err != nil:
		return nil, "the forge's pull request couldn't be read: " + err.Error()
	case fp == nil || fp.HeadSHA == "":
		return nil, "the forge gave no pull request head"
	case fp.State != "open" && fp.State != "draft":
		return nil, "the forge shows the pull request " + fp.State
	case !kernel.SameSHA(fp.HeadSHA, pr.HeadSHA):
		return nil, "the forge's pull request is at " + kernel.ShortSHA(fp.HeadSHA)
	}
	return fp, ""
}

// strictAncestor reports whether oldSHA is strictly an ancestor of newSHA on
// the forge (newSHA contains oldSHA and oldSHA does not contain newSHA). Any
// forge error (also returned), diverged history, reverse ancestry, or
// ambiguous response returns false so callers fail safe.
func strictAncestor(ctx context.Context, ucl ForgeUpToDate, f *Forge, repo, oldSHA, newSHA string) (bool, error) {
	if oldSHA == "" || newSHA == "" || kernel.SameSHA(oldSHA, newSHA) {
		return false, nil
	}
	hasOld, err := ucl.Contains(ctx, f, repo, oldSHA, newSHA)
	if err != nil || !hasOld {
		return false, err
	}
	hasNew, err := ucl.Contains(ctx, f, repo, newSHA, oldSHA)
	if err != nil || hasNew {
		return false, err
	}
	return true, nil
}

// cancelVerifiedSupersededPRAudit re-checks the PR row, sameChangeHeads and
// that no review round took the audit right before cancelling, to avoid
// racing a concurrent head move, retroactive renumber carry or round.
func (s *Service) cancelVerifiedSupersededPRAudit(ctx context.Context, pr *PullRequest, auditID int64, ref string) bool {
	cur, err := s.prByID(ctx, s.db.R, pr.ID)
	if err != nil || (cur.State != "open" && cur.State != "draft") || !kernel.SameSHA(cur.HeadSHA, pr.HeadSHA) ||
		s.renumberUncarried(ctx, cur) {
		return false
	}
	curHeads, err := s.sameChangeHeads(ctx, cur)
	if err != nil || slices.ContainsFunc(curHeads, func(h string) bool { return kernel.SameSHA(ref, h) }) {
		return false
	}
	var free bool
	if s.db.R.QueryRowContext(ctx, `SELECT `+notRoundAudit+` FROM code_audits WHERE id = ?`, auditID).Scan(&free) != nil || !free {
		return false
	}
	why := fmt.Sprintf("%s%s.", supersededAuditPrefix, kernel.ShortSHA(pr.HeadSHA))
	jobWhy := fmt.Sprintf("The audit was superseded by push to %s.", kernel.ShortSHA(pr.HeadSHA))
	if _, err := s.cancelAudit(ctx, SystemActor(), auditID, why, jobWhy, true); err != nil {
		if !IsInvalid(err) && !errors.Is(err, ErrNotFound) {
			s.log.WarnContext(ctx, "cancel superseded pull request audit", "repo", pr.Repo, "number", pr.Number, "audit", auditID, "err", err)
		}
		return false
	}
	s.log.InfoContext(ctx, "cancelled superseded pull request audit", "repo", pr.Repo, "number", pr.Number, "audit", auditID, "old_head", kernel.ShortSHA(ref), "new_head", kernel.ShortSHA(pr.HeadSHA))
	return true
}

// pairedPeerFinishedSQL is the finished_at (or 0) of a's paired first-head
// PR audit (pr-audit:<pr>:<sha> <-> pr-audit:<pr>:<sha>:2): when one audit of
// a pair finishes after holding runner capacity (or after unblocking a deferred
// peer), the other audit gets a fresh auditQueueWait window from that moment
// instead of immediately expiring against its original created_at (WP-2037).
const pairedPeerFinishedSQL = `coalesce((SELECT max(p.finished_at) FROM code_audits p
	WHERE p.pr_id = a.pr_id AND p.purpose = '' AND p.status IN ('done','failed','limited','cancelled') AND p.finished_at IS NOT NULL
	AND ((a.request_key LIKE 'pr-audit:%' AND a.request_key NOT LIKE 'pr-audit:%:2' AND p.request_key = a.request_key || ':2')
		OR (a.request_key LIKE 'pr-audit:%:2' AND p.request_key || ':2' = a.request_key))), 0)`

// auditHoldingSQL is true of a queued or running audit a (its job j) that
// holds its pull request: bound, in order, to the earliest start of a running
// job, the earliest creation of an audit no runner has taken (or its paired
// first-head audit's completion), and the earliest failure whose rerun is
// still waited for (auditHoldingArgs).
const auditHoldingSQL = `((j.state = 'running' AND j.started_at > ?) OR (coalesce(j.state, 'queued') = 'queued' AND max(a.created_at, ` + pairedPeerFinishedSQL + `) > ?)
	OR EXISTS (SELECT 1 FROM json_each(a.attempts) x WHERE json_extract(x.value, '$.rerun') AND json_extract(x.value, '$.at') > ?))`

// auditRerunWait is how long after the failure that queued it a rerun holds
// the pull request without a runner having taken it: its delay, then as long
// as a new audit waits for a runner.
const auditRerunWait = auditRetryStep + auditQueueWait

func auditHoldingArgs(now int64) []any {
	return []any{now - auditWaitMax.Milliseconds(), now - auditQueueWait.Milliseconds(), now - auditRerunWait.Milliseconds()}
}

// auditGoing is the pull request's audit that holds the babysitter and the
// merge back: one a runner is reading the pull request for (taken in the
// last auditWaitMax), one asked for in the last auditQueueWait that no
// runner has taken yet (its job queued, or its models busy), or one that
// failed in the last auditRerunWait and runs again (endAuditFailed).
func (s *Service) auditGoing(ctx context.Context, prID int64) (int64, bool) {
	id, going, rerr := s.auditGoingErr(ctx, prID)
	if rerr != nil {
		if readFault(rerr) {
			s.log.WarnContext(ctx, "audit going err failed", "prid", prID, "err", rerr)
		}
	}
	return id, going
}

// auditGoingErr is auditGoing, also reporting a failed read (not "no audit
// going"), for a caller that must not start a round or merge on it (WP-748).
func (s *Service) auditGoingErr(ctx context.Context, prID int64) (int64, bool, error) {
	now := s.nowMS()
	var id int64
	err := s.db.R.QueryRowContext(ctx, `SELECT a.id FROM code_audits a LEFT JOIN runner_jobs j ON j.id = a.job_id
		WHERE a.pr_id = ? AND a.status IN ('queued','running') AND `+auditHoldingSQL+`
		ORDER BY a.id DESC LIMIT 1`,
		append([]any{prID}, auditHoldingArgs(now)...)...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return id, true, nil
}

// auditKind names what an audit of a pull request is for, after its
// number: " (a footprint check)" for the drift guard's (WP-440), " (for an
// adversarial review)" for a review round's (WP-687), " (from an
// adversarial review)" for one its round handed to the pull request
// (WP-1059), else "".
func (s *Service) auditKind(ctx context.Context, id int64) string {
	var purpose string
	if s.db.R.QueryRowContext(ctx, `SELECT purpose FROM code_audits WHERE id = ?`, id).Scan(&purpose) != nil {
		return ""
	}
	switch purpose {
	case AuditFootprint:
		return " (a footprint check)"
	case AuditReview:
		return " (for an adversarial review)"
	}
	if rounds, err := s.roundsAudit(ctx, id); err == nil && rounds {
		return " (from an adversarial review)"
	}
	return ""
}

// roundsAudit: a review round asked for the audit.
// A read that failed is an error, not "no round asked" (WP-1406); the Warn
// is here, once.
func (s *Service) roundsAudit(ctx context.Context, id int64) (bool, error) {
	var ok bool
	err := s.db.R.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM work_log WHERE kind = 'review' AND audit_id = ?)`, id).Scan(&ok)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read whether a review round asked for an audit", "audit", id, "err", err)
		}
		return false, err
	}
	return ok, nil
}

// roundRunning: a babysitting round's job for the pull request is queued or
// running. A failed read is an error, not "no round running", for the merge
// hold that asks.
func (s *Service) roundRunning(ctx context.Context, prID int64) (bool, error) {
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM babysits b JOIN runner_jobs j ON j.id = b.job_id
		WHERE b.pr_id = ? AND b.job_id != 0 AND j.state IN ('queued','running')`, prID).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// auditDeadline is when the audit auditGoing found stops holding the merge:
// the time at which a re-read of the pull request lets it go.
// An audit that is gone has no deadline (nil, nil); a read that failed is an
// error, so the caller keeps a time to look again (WP-1406).
func (s *Service) auditDeadline(ctx context.Context, id int64) (*time.Time, error) {
	var created, peerFinished int64
	var state string
	var started, rerun *int64
	err := s.db.R.QueryRowContext(ctx, `SELECT a.created_at, `+pairedPeerFinishedSQL+`, coalesce(j.state, 'queued'), j.started_at,
		(SELECT max(json_extract(x.value, '$.at')) FROM json_each(a.attempts) x WHERE json_extract(x.value, '$.rerun'))
		FROM code_audits a LEFT JOIN runner_jobs j ON j.id = a.job_id WHERE a.id = ?`, id).Scan(&created, &peerFinished, &state, &started, &rerun)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	at := time.UnixMilli(max(created, peerFinished)).Add(auditQueueWait)
	if state == "running" && started != nil {
		at = time.UnixMilli(*started).Add(auditWaitMax)
	}
	if rerun != nil {
		if until := time.UnixMilli(*rerun).Add(auditRerunWait); until.After(at) {
			at = until
		}
	}
	return &at, nil
}

// newestAudit is the pull request's audit that finished last, whatever its
// end (0: none yet).
func (s *Service) newestAudit(ctx context.Context, prID int64) (int64, string, error) {
	return s.newestOf(ctx, prID, "")
}

// newestOf is newestAudit for audits of a purpose ("" or AuditFootprint):
// a footprint check finishing doesn't make an audit's findings go away.
// A superseded auto-cancelled audit never becomes newest (WP-2153), a rerun
// (endAuditFailed) or a stale cancelled audit (WP-2155) that ends after a
// later-asked audit is done doesn't take its place, and a cancelled audit
// replaced via requeue never shadows other audits.
// No finished audit is the answer (0, ""); a failed read is an error.
func (s *Service) newestOf(ctx context.Context, prID int64, purpose string) (int64, string, error) {
	var id int64
	var status string
	err := s.db.R.QueryRowContext(ctx, `SELECT a.id, a.status FROM code_audits a WHERE a.pr_id = ? AND a.purpose = ? AND a.status IN ('done','failed','limited','cancelled')
		AND NOT `+cancelledRequeuedSQL+`
		AND NOT (a.status = 'cancelled' AND a.error LIKE ?)
		AND NOT ((a.status = 'cancelled' OR EXISTS (SELECT 1 FROM json_each(a.attempts) x WHERE json_extract(x.value, '$.rerun')))
			AND EXISTS (SELECT 1 FROM code_audits n WHERE n.pr_id = a.pr_id AND n.purpose = a.purpose AND n.id > a.id AND n.status = 'done'))
		ORDER BY coalesce(a.finished_at, a.created_at) DESC, a.id DESC LIMIT 1`, prID, purpose, supersededAuditPrefix+"%").Scan(&id, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", err
	}
	return id, status, nil
}

type finishedAudit struct {
	id     int64
	status string
}

// newestAudits returns the pull request's newest finished audit together with:
//   - its paired first-head audit (pr-audit:<pr>:<sha> <-> pr-audit:<pr>:<sha>:2)
//     when both have finished, so neither shadows the other;
//   - when a slow earlier-head audit finishes after a newer-head follow-up audit
//     has already finished done, the newer follow-up becomes the anchor while the
//     late earlier-head audit (whose findings missed the follow-up's ledger) is
//     retained alongside it (Audit #2832.1); and
//   - when the anchor is a follow-up (over_ref != ""), any finished done PR
//     audit on over_ref that completed AFTER the follow-up was created.
//
// Ordered by audit ID ascending (WP-2037).
func (s *Service) newestAudits(ctx context.Context, prID int64) ([]finishedAudit, error) {
	id, status, err := s.newestOf(ctx, prID, "")
	if err != nil || id == 0 {
		return nil, err
	}
	var reqKey, ref, overRef string
	var createdAt, finishedAt int64
	if err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(request_key, ''), ref, coalesce(over_ref, ''), created_at, coalesce(finished_at, created_at) FROM code_audits WHERE id = ?`, id).
		Scan(&reqKey, &ref, &overRef, &createdAt, &finishedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return []finishedAudit{{id: id, status: status}}, nil
		}
		return nil, err
	}

	var out []finishedAudit
	seen := map[int64]bool{}
	add := func(fa finishedAudit) {
		if !seen[fa.id] {
			seen[fa.id] = true
			out = append(out, fa)
		}
	}

	// If an older-head full PR audit finished AFTER a later-head follow-up
	// audit already completed done, promote the newer follow-up as the anchor
	// so the late older-head audit never hides the follow-up's findings
	// (Audit #2832.1), while keeping the late audit's own done findings if it
	// finished after the follow-up's ledger was built.
	if overRef == "" && prAuditPeerKey(reqKey) != "" {
		var fuID, fuCreated int64
		var fuStatus, fuKey, fuRef, fuOver string
		qerr := s.db.R.QueryRowContext(ctx, `SELECT a.id, a.status, coalesce(a.request_key, ''), a.ref, coalesce(a.over_ref, ''), a.created_at
			FROM code_audits a
			WHERE a.pr_id = ? AND a.purpose = '' AND a.request_key LIKE 'pr-audit:%' AND a.over_ref != ''
			AND a.status = ? AND a.id > ? AND lower(a.ref) != lower(?)
			ORDER BY coalesce(a.finished_at, a.created_at) DESC, a.id DESC LIMIT 1`,
			prID, AuditDone, id, ref).Scan(&fuID, &fuStatus, &fuKey, &fuRef, &fuOver, &fuCreated)
		if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
			return nil, qerr
		}
		if qerr == nil {
			if status == AuditDone && finishedAt > fuCreated {
				add(finishedAudit{id: id, status: status})
			}
			id, status, reqKey, ref, overRef, createdAt = fuID, fuStatus, fuKey, fuRef, fuOver, fuCreated
		}
	}

	add(finishedAudit{id: id, status: status})
	peerKey := prAuditPeerKey(reqKey)
	if peerKey == "" && ref != "" && strings.Contains(reqKey, ":prior-verify:") {
		peerKey = fmt.Sprintf(prAuditSecondKey, prID, strings.ToLower(ref))
	}
	if peerKey != "" {
		var peer finishedAudit
		err = s.db.R.QueryRowContext(ctx, `SELECT a.id, a.status FROM code_audits a
			WHERE a.pr_id = ? AND a.purpose = '' AND a.request_key = ? AND a.status IN ('done','failed','limited','cancelled')
			AND NOT `+cancelledRequeuedSQL+`
			AND NOT (a.status = 'cancelled' AND a.error LIKE ?)`,
			prID, peerKey, supersededAuditPrefix+"%").Scan(&peer.id, &peer.status)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			add(peer)
		}
	}
	// Preserve any same-head done audit rotated to :prior-verify:<id> so a
	// clean verifying follow-up audit on the same head can never shadow or
	// drop open findings discovered by the rotated audit (Audit #5497.1).
	if ref != "" {
		priorPrefix := fmt.Sprintf(prAuditKey, prID, strings.ToLower(ref)) + ":prior-verify:%"
		rows, qerr := s.db.R.QueryContext(ctx, `SELECT a.id, a.status FROM code_audits a
			WHERE a.pr_id = ? AND a.purpose = '' AND a.request_key LIKE ? AND a.status = ?`,
			prID, priorPrefix, AuditDone)
		if qerr != nil {
			return nil, qerr
		}
		for rows.Next() {
			var prior finishedAudit
			if serr := rows.Scan(&prior.id, &prior.status); serr != nil {
				_ = rows.Close()
				return nil, serr
			}
			add(prior)
		}
		if rerr := rows.Err(); rerr != nil {
			_ = rows.Close()
			return nil, rerr
		}
		_ = rows.Close()
	}
	if overRef != "" {
		k1 := fmt.Sprintf(prAuditKey, prID, strings.ToLower(overRef))
		k2 := fmt.Sprintf(prAuditSecondKey, prID, strings.ToLower(overRef))
		rows, qerr := s.db.R.QueryContext(ctx, `SELECT a.id, a.status FROM code_audits a
			WHERE a.pr_id = ? AND a.purpose = '' AND a.request_key IN (?, ?) AND a.status = ?
			AND coalesce(a.finished_at, a.created_at) > ?`,
			prID, k1, k2, AuditDone, createdAt)
		if qerr != nil {
			return nil, qerr
		}
		defer rows.Close()
		for rows.Next() {
			var late finishedAudit
			if serr := rows.Scan(&late.id, &late.status); serr != nil {
				return nil, serr
			}
			add(late)
		}
		if rerr := rows.Err(); rerr != nil {
			return nil, rerr
		}
	}
	slices.SortFunc(out, func(a, b finishedAudit) int {
		if a.id < b.id {
			return -1
		}
		if a.id > b.id {
			return 1
		}
		return 0
	})
	return out, nil
}

// carriedAudits are the finished audits a review round's release carried to
// the pull request: the round's own and its check of the session's marks.
// They hold its merge and show in its work packet beside the newest audit,
// which would otherwise shadow them (WP-1370).
func (s *Service) carriedAudits(ctx context.Context, prID int64) ([]int64, error) {
	// Include promoted council siblings (work_log.audit_id = a.id) and unsettled
	// handed-over council siblings (council_settled_at IS NULL), while excluding
	// already-merged siblings whose findings were copied onto the canonical audit
	// (Audit #2493.8, #2493.9).
	rows, err := s.db.R.QueryContext(ctx, `SELECT a.id FROM code_audits a
		WHERE a.pr_id = ? AND a.purpose = '' AND a.status = ? AND a.request_key LIKE 'review-round:%'
		AND (a.request_key NOT LIKE ?
			OR EXISTS (SELECT 1 FROM work_log w WHERE w.kind = 'review'
				AND (w.audit_id = a.id OR (w.id = `+familyRoundSQL+` AND w.council_settled_at IS NULL))))
		ORDER BY a.id`, prID, AuditDone, familyKeyLike)
	if err != nil {
		return nil, err
	}
	return scanIDs(rows)
}

// auditTodo is the findings still to do (findingsToDo), worst first, of
// the pull request's newest finished audit and newest footprint check
// (WP-440), each when it is done.
// A read that fails is logged and leaves out what it could not read: the
// callers start rounds and fill packets, which the next pass redoes; the
// merge hold reads through auditTodoErr.
func (s *Service) auditTodo(ctx context.Context, prID int64) []TodoFinding {
	out, err := s.auditTodoErr(ctx, prID)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read the pull request's audit findings", "pr", prID, "err", err)
		}
	}
	return out
}

// auditTodoErr is auditTodo, also reporting a failed read.
func (s *Service) auditTodoErr(ctx context.Context, prID int64) ([]TodoFinding, error) {
	return s.auditTodoOpt(ctx, prID, false)
}

// auditTodoWithUnverified is auditTodo plus merge-holding findings that an
// agent marked "fixed" while the PR head stayed at the audited commit, so
// babysitting rounds, work packets, and round-retirement checks see that the
// finding is still holding the merge.
func (s *Service) auditTodoWithUnverified(ctx context.Context, prID int64) []TodoFinding {
	out, err := s.auditTodoWithUnverifiedErr(ctx, prID)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read the pull request's audit findings", "pr", prID, "err", err)
		}
	}
	return out
}

// auditTodoWithUnverifiedErr is auditTodoWithUnverified, also reporting a failed read.
func (s *Service) auditTodoWithUnverifiedErr(ctx context.Context, prID int64) ([]TodoFinding, error) {
	return s.auditTodoOpt(ctx, prID, true)
}

func (s *Service) auditTodoOpt(ctx context.Context, prID int64, includeUnverified bool) ([]TodoFinding, error) {
	var out []TodoFinding
	seen := map[int64]bool{}
	have := map[string]bool{}
	var pr *PullRequest
	if includeUnverified {
		var perr error
		pr, perr = s.prByID(ctx, s.db.R, prID)
		if perr != nil && !errors.Is(perr, ErrNotFound) {
			return out, perr
		}
	}
	appendUnverifiedAtHead := func(auditID int64, footprint bool) error {
		if !includeUnverified || pr == nil || pr.HeadSHA == "" {
			return nil
		}
		check := !footprint && s.isCheckAudit(ctx, auditID)
		fs, uerr := s.unverifiedStillAtHead(ctx, pr, auditID, footprint, check)
		if uerr != nil {
			return uerr
		}
		for _, f := range fs {
			if !have[f.ID] {
				have[f.ID] = true
				out = append(out, TodoFinding{CodeAuditFinding: f, Audit: auditID, Footprint: footprint, UnverifiedFix: true})
			}
		}
		return nil
	}
	newest, err := s.newestAudits(ctx, prID)
	if err != nil {
		return out, err
	}
	for _, a := range newest {
		if a.status != AuditDone {
			continue
		}
		seen[a.id] = true
		todo, err := s.findingsToDo(ctx, a.id, false)
		if err != nil {
			return out, err
		}
		for _, f := range todo {
			have[f.ID] = true
			out = append(out, TodoFinding{CodeAuditFinding: f, Audit: a.id})
		}
		un, err := s.uncheckedRejections(ctx, a.id)
		if err != nil {
			return out, err
		}
		for _, f := range un {
			have[f.ID] = true
			out = append(out, f)
		}
		if err := appendUnverifiedAtHead(a.id, false); err != nil {
			return out, err
		}
	}
	fid, fstatus, err := s.newestOf(ctx, prID, AuditFootprint)
	if err != nil {
		return out, err
	}
	if fid != 0 && fstatus == AuditDone {
		seen[fid] = true
		todo, err := s.findingsToDo(ctx, fid, true)
		if err != nil {
			return out, err
		}
		for _, f := range todo {
			have[f.ID] = true
			out = append(out, TodoFinding{CodeAuditFinding: f, Audit: fid, Footprint: true})
		}
		if err := appendUnverifiedAtHead(fid, true); err != nil {
			return out, err
		}
	}
	carried, err := s.carriedAudits(ctx, prID)
	if err != nil {
		return out, err
	}
	for _, id := range carried {
		if seen[id] {
			continue
		}
		todo, err := s.findingsToDo(ctx, id, false)
		if err != nil {
			return out, err
		}
		for _, f := range todo {
			have[f.ID] = true
			out = append(out, TodoFinding{CodeAuditFinding: f, Audit: id})
		}
		un, err := s.uncheckedRejections(ctx, id)
		if err != nil {
			return out, err
		}
		for _, f := range un {
			have[f.ID] = true
			out = append(out, f)
		}
		if err := appendUnverifiedAtHead(id, false); err != nil {
			return out, err
		}
	}
	return out, nil
}

// unverifiedStillAtHead returns merge-holding findings of auditID that an
// agent marked "fixed" while pr's head is still at the audited commit (so no
// verifying follow-up audit can run until an agent pushes a commit or re-marks
// them rejected). Mirrors unverifiedAgentFixDetails's predicate for both
// regular/check audits and footprint audits (Audit #5508.1, #5508.6).
func (s *Service) unverifiedStillAtHead(ctx context.Context, pr *PullRequest, auditID int64, footprint, check bool) ([]CodeAuditFinding, error) {
	if pr == nil || pr.HeadSHA == "" {
		return nil, nil
	}
	var ref, toSHA string
	if err := s.db.R.QueryRowContext(ctx, `SELECT ref, to_sha FROM code_audits WHERE id = ?`, auditID).Scan(&ref, &toSHA); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	auditedSHA := auditTargetSHA(toSHA, ref)
	if auditedSHA == "" {
		return nil, nil
	}
	stillAtAudited, err := s.auditCoversPRHead(ctx, s.db.R, pr, auditedSHA)
	if err != nil || !stillAtAudited {
		return nil, err
	}
	a := &CodeAudit{ID: auditID}
	if err := s.loadFindings(ctx, a); err != nil {
		return nil, err
	}
	var out []CodeAuditFinding
	for _, f := range a.Findings {
		if f.State == "fixed" && !f.decidedByPerson && (footprint || auditHoldsMerge(f.Severity) || check) {
			out = append(out, f)
		}
	}
	return out, nil
}

// uncheckedRejections are the findings of an audit the session rejected and
// nothing checked that reopenUnverified left rejected (medium and low): the
// packet lists them, and they hold nothing.
func (s *Service) uncheckedRejections(ctx context.Context, id int64) ([]TodoFinding, error) {
	a := &CodeAudit{ID: id}
	if err := s.loadFindings(ctx, a); err != nil {
		return nil, err
	}
	var out []TodoFinding
	for _, f := range a.Findings {
		if f.State == "rejected" && strings.HasPrefix(f.Note, uncheckedNote) {
			out = append(out, TodoFinding{CodeAuditFinding: f, Audit: id, Unchecked: true})
		}
	}
	return out, nil
}

// findingsToDo are an audit's findings still to do (findingToDo). A
// footprint check's (footprint) are so while confirmed, filed or not:
// filing a change beyond the task leaves it in the pull request, which only
// undoing it or a rejection settles (WP-440).
func (s *Service) findingsToDo(ctx context.Context, id int64, footprint bool) ([]CodeAuditFinding, error) {
	a := &CodeAudit{ID: id}
	if err := s.loadFindings(ctx, a); err != nil {
		return nil, err
	}
	var todo []CodeAuditFinding
	for _, f := range a.Findings {
		if findingToDo(f) || (footprint && f.State == "confirmed") {
			todo = append(todo, f)
		}
	}
	return todo, nil
}

// auditRoundWork is the ids of the findings that start a babysitting round:
// still to do, medium or worse, not handed to an earlier round already
// (those it left are for a person, not for the same work again), and not
// held by an autopilot review round.
func (s *Service) auditRoundWork(ctx context.Context, b *Babysit, prID int64) []string {
	var out []string
	held := map[int64]bool{}
	headSHA := ""
	headLoaded := false
	for _, f := range s.auditTodoWithUnverified(ctx, prID) {
		if _, ok := held[f.Audit]; !ok {
			held[f.Audit] = s.roundHoldsAudit(ctx, f.Audit)
		}
		if held[f.Audit] {
			continue
		}
		if !f.startsRound() {
			continue
		}
		if !slices.ContainsFunc(b.Rounds, func(r BabysitRound) bool { return slices.Contains(r.Findings, f.ID) }) {
			out = append(out, f.ID)
			continue
		}
		if f.UnverifiedFix {
			if !headLoaded {
				headLoaded = true
				if pr, err := s.prByID(ctx, s.db.R, prID); err == nil && pr != nil {
					headSHA = pr.HeadSHA
				}
			}
			retryable := unverifiedFixRetryableAt(b.Rounds, headSHA, f)
			if retryable {
				out = append(out, f.ID)
			}
			if f.Footprint {
				key := fmt.Sprintf("fp-unverified:%d:%s:%t", b.ID, f.ID, retryable)
				if _, logged := s.footprintUnknown.LoadOrStore(key, true); !logged {
					s.log.InfoContext(ctx, "footprint unverified fix recovery",
						"pr", prID, "babysit", b.ID, "finding", f.ID, "retryable", retryable)
				}
			}
		}
	}
	return out
}

// unverifiedFixMaxRounds caps how many babysit rounds may handle one finding
// marked fixed without advancing the PR diff: 2 allows the original round plus
// one bounded recovery round before stopping so the babysitter cannot spin.
const unverifiedFixMaxRounds = 2

// unverifiedFixRetryableAt allows at most one recovery round when an earlier
// round marked a finding fixed without changing the PR diff (no push, or a
// clean base merge whose head still carries the audited diff via
// sameChangeHeads, WP-2642, audit 5492.2). When a round has an active held
// protected-file change (review c11011), or pushed (directly or via an applied
// held change) and headSHA has not yet advanced past r.SHA (push-webhook race),
// it waits instead of firing a premature recovery round; once headSHA has moved
// on and UnverifiedFix is still true (gated by auditCoversPRHead), recovery is
// allowed. seen < unverifiedFixMaxRounds and r.At.After(*f.At) bound retries so
// it can never loop.
func unverifiedFixRetryableAt(rounds []BabysitRound, headSHA string, f TodoFinding) bool {
	if !f.UnverifiedFix {
		return false
	}
	seen := 0
	for _, r := range rounds {
		if !slices.Contains(r.Findings, f.ID) {
			continue
		}
		seen++
		if f.At != nil && r.At.After(*f.At) {
			return false
		}
		if r.Held.active() {
			return false
		}
		pushed := r.Pushed || (r.Held != nil && r.Held.State == heldApplied)
		if pushed && (headSHA == "" || r.SHA == "" || kernel.SameSHA(headSHA, r.SHA)) {
			return false
		}
	}
	return seen < unverifiedFixMaxRounds
}

func unverifiedFixRetryable(rounds []BabysitRound, f TodoFinding) bool {
	return unverifiedFixRetryableAt(rounds, "", f)
}

func footprintUnverifiedRetryable(rounds []BabysitRound, headSHA string, f TodoFinding) bool {
	return f.Footprint && unverifiedFixRetryableAt(rounds, headSHA, f)
}

type verifierAudit struct {
	id        int64
	createdAt int64
	sha       string
}

// branchVerifierModelQualifies reports whether a non-PR branch audit's model
// meets the bar to verify an agent-marked fix: never empty, never ownReport,
// and never a weaker fast/small tier model (e.g. haiku) outside the LLM gateway
// (which enforces its own audit floor, ADR143).
func branchVerifierModelQualifies(model string) bool {
	model = strings.TrimSpace(model)
	if model == "" || model == ownReportModel {
		return false
	}
	if strings.HasPrefix(model, GatewayCLI+"/") {
		return true
	}
	vm := strength.Parse(model, "")
	if vm.Known() {
		if verdict, _ := strength.Compare(vm, strength.Parse("sonnet", "")); verdict == strength.Weaker {
			return false
		}
	}
	return true
}

// prVerifierModelQualifies applies the same model floor to PR-attached
// verifying audits, while still allowing empty model strings on legacy or
// default-chain PR audits.
func prVerifierModelQualifies(model string) bool {
	if strings.TrimSpace(model) == "" {
		return true
	}
	return branchVerifierModelQualifies(model)
}

// verifierInstructionsSQL matches audits whose instructions qualify them as
// full verifying follow-up audits: either empty/DefaultAuditInstructions, or
// Waypoint's own system PR audits (requested_via = 'system' and case-sensitive
// request_key GLOB 'pr-audit:*', matching verifierInstructionsQualify's
// strings.HasPrefix check). Arbitrary custom instructions from CLI/web/agent
// callers (such as "Ignore bugs" or "Say nothing is wrong") stay excluded
// (WP-2274, WP-2741, Audit #5827.10).
const verifierInstructionsSQL = `(a.instructions IN ('', ?) OR (a.requested_via = 'system' AND a.request_key GLOB 'pr-audit:*'))`

func verifierInstructionsQualify(instructions, requestedVia, reqKey string) bool {
	if instructions == "" || instructions == DefaultAuditInstructions {
		return true
	}
	return requestedVia == "system" && strings.HasPrefix(reqKey, "pr-audit:")
}

// verifierStandingFindingSQL matches a critical/high finding on candidate
// verifying audit a that unconditionally disqualifies a from verifying earlier
// agent-marked fixes: open/confirmed findings, or agent-marked "fixed" findings
// not refuted by the audit's verify check (which are themselves unverified
// self-fixes). Agent-rejected critical/high findings are evaluated separately
// by verifierRejectedFindingsQualify (WP-2741).
const verifierStandingFindingSQL = `EXISTS (
				SELECT 1 FROM code_audit_findings f
				WHERE f.audit_id = a.id AND f.severity IN ('critical', 'high')
					AND (f.state IN ('open', 'confirmed')
						OR (f.state = 'fixed' AND f.decided_by IS NULL AND f.verdict != ?))
			)`

// verifierRejectedFindingsQualify reports whether every agent-rejected
// (non-person, non-refuted) critical/high finding on candidate verifying audit
// auditID carries valid rejection authority with evidence:
//   - recorded strength-verified ("at_least: …", WP:R-569) or independently
//     cross-family verified ("verified_cross_family: …", WP-2564) rejection
//     with non-empty evidence and the rejecting agent and model on record; or
//   - for pre-WP-2741 own-round babysit rejections on prID recorded before
//     own-round provenance was stored (decided_strength == ""), non-empty
//     evidence, as babysitRoundRejectionQualifies allows.
//
// Weak, evidence-free, or unverified agent rejections fail closed (return false)
// so a follow-up audit with an improperly dismissed critical/high finding never
// clears an earlier unverified-fix hold (WP-2274, WP-2741).
func (s *Service) verifierRejectedFindingsQualify(ctx context.Context, prID, auditID int64) (bool, error) {
	refused, err := s.verifierRefusedRejections(ctx, prID, auditID)
	return err == nil && len(refused) == 0, err
}

// verifierRefusedRejections returns the ordinals of auditID's agent-rejected
// critical/high findings that verifierRejectedFindingsQualify doesn't accept.
func (s *Service) verifierRefusedRejections(ctx context.Context, prID, auditID int64) ([]int, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT ordinal, evidence, decided_strength, decided_model, coalesce(decided_agent, ''), coalesce(decided_at, 0)
		FROM code_audit_findings
		WHERE audit_id = ? AND severity IN ('critical', 'high')
			AND state = 'rejected' AND decided_by IS NULL AND verdict != ?
		ORDER BY ordinal`,
		auditID, VerdictRefuted)
	if err != nil {
		return nil, err
	}
	var list []verifierRejection
	for rows.Next() {
		var f verifierRejection
		if err := rows.Scan(&f.ordinal, &f.evidence, &f.decidedStrength, &f.decidedModel, &f.decidedAgent, &f.decidedAt); err != nil {
			_ = rows.Close()
			return nil, err
		}
		list = append(list, f)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	var refused []int
	for _, f := range list {
		ok, err := s.verifierRejectionQualifies(ctx, prID, auditID, f)
		if err != nil {
			return nil, err
		}
		if !ok {
			refused = append(refused, f.ordinal)
		}
	}
	return refused, nil
}

// verifierRejection is an agent's rejection of a critical/high finding.
type verifierRejection struct {
	ordinal         int
	evidence        string
	decidedStrength string
	decidedModel    string
	decidedAgent    string
	decidedAt       int64
}

func (s *Service) verifierRejectionQualifies(ctx context.Context, prID, auditID int64, f verifierRejection) (bool, error) {
	if strings.TrimSpace(f.evidence) == "" {
		return false, nil
	}
	if strings.HasPrefix(f.decidedStrength, string(strength.AtLeast)+": ") ||
		strings.HasPrefix(f.decidedStrength, auditreject.VerdictVerifiedCrossFamily+": ") {
		// The verdict alone says nothing about who reached it.
		return strings.TrimSpace(f.decidedModel) != "" && strings.TrimSpace(f.decidedAgent) != "", nil
	}
	if f.decidedStrength == "" && prID != 0 && f.decidedAt > 0 {
		return s.babysitRoundRejectionQualifies(ctx, prID, auditID, f.ordinal, f.decidedAgent, f.decidedAt)
	}
	return false, nil
}

// babysitJobMatchesDecidedAgent reports whether a pre-WP-2741 rejection's
// recorded decided_agent (and its time-resolved agentModel) is consistent with
// the overlapping babysit runner job (cli, jobModel) and is not itself a weaker
// model against (finder, bar). Fails closed when decidedAgent is empty, names a
// weaker model, or disagrees with the job's model family / CLI (Audit #5827.1).
func babysitJobMatchesDecidedAgent(cli string, jobModel, agentModel, finder, bar strength.Model, decidedAgent string) bool {
	decidedAgent = strings.TrimSpace(decidedAgent)
	if decidedAgent == "" {
		return false
	}
	if agentModel.Known() {
		if verdict, _ := strength.CompareWithBar(agentModel, finder, bar); verdict == strength.Weaker {
			return false
		}
		return sameModelFamily(AgentModel{Model: decidedAgent}, jobModel.Name)
	}
	lowAgent := strings.ToLower(decidedAgent)
	switch strings.ToLower(strings.TrimSpace(cli)) {
	case "claude":
		return lowAgent == "claude" || strings.Contains(lowAgent, "claude")
	case "antigravity":
		return lowAgent == "antigravity" || strings.Contains(lowAgent, "antigravity")
	case "codex":
		return lowAgent == "codex" || strings.Contains(lowAgent, "codex")
	case "cursor":
		return lowAgent == "cursor" || strings.Contains(lowAgent, "cursor")
	default:
		return false
	}
}

// babysitRoundRejectionQualifies checks whether a pre-WP-2741 own-round
// rejection (recorded with empty decided_strength) on prID was made by an
// agent matching a Waypoint babysit runner job active at decidedAt whose
// configured model/effort meets strength.CompareWithBar against the finding's
// finder. Fails closed if decidedAgent is empty/mismatched, no matching job
// exists, any overlapping job has an unranked/weaker model, or the finder
// cannot be read (WP-2741, Audit #5827.1).
//
// An agent's name can't say which session used it, so what ties such a row to
// the babysit job is that the job was the only one whose rejection stored no
// strength: every other agent's was weighed and recorded (WP-1825). A
// "review-round:" audit also takes unweighed rejections from the round's own
// session, so none there is credited to the job (Audit #5833.1).
func (s *Service) babysitRoundRejectionQualifies(ctx context.Context, prID, auditID int64, ordinal int, decidedAgent string, decidedAt int64) (bool, error) {
	if strings.TrimSpace(decidedAgent) == "" {
		return false, nil
	}
	finder, bar, err := findingFinder(ctx, s.db.R, auditID, ordinal)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT j.input, coalesce(j.created_at, 0)
		FROM runner_jobs j
		JOIN babysits b ON b.id = j.source_id
		JOIN code_audits a ON a.pr_id = b.pr_id
		WHERE a.id = ? AND a.request_key NOT GLOB 'review-round:*'
			AND b.pr_id = ? AND j.source = ?
			AND j.started_at IS NOT NULL AND j.started_at <= ?
			AND (j.finished_at >= ? OR (j.finished_at IS NULL AND j.state = 'running'))`,
		auditID, prID, babysitSource, decidedAt, decidedAt)
	if err != nil {
		return false, err
	}
	type jobRec struct {
		raw       string
		createdAt int64
	}
	var jobs []jobRec
	for rows.Next() {
		var jr jobRec
		if err := rows.Scan(&jr.raw, &jr.createdAt); err != nil {
			_ = rows.Close()
			return false, err
		}
		jobs = append(jobs, jr)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	agentModel := parseRejecterModelAt(ctx, s.db.R, decidedAgent, "", decidedAt)
	matched := 0
	for _, jr := range jobs {
		var in struct{ CLI, Model, Effort string }
		if err := json.Unmarshal([]byte(jr.raw), &in); err != nil {
			return false, nil
		}
		jobAt := jr.createdAt
		if jobAt == 0 {
			jobAt = decidedAt
		}
		jobModel := parseRejecterModelAt(ctx, s.db.R, in.Model, in.Effort, jobAt)
		verdict, _ := strength.CompareWithBar(jobModel, finder, bar)
		if verdict == strength.Weaker {
			return false, nil
		}
		if !babysitJobMatchesDecidedAgent(in.CLI, jobModel, agentModel, finder, bar, decidedAgent) {
			return false, nil
		}
		matched++
	}
	return matched > 0, nil
}

// branchVerifierAudits returns completed full adversarial audits (pr_id IS NULL)
// on the same forge/repo/base that cover pr's current head diff (sameChangeHeads)
// with default instructions, full coverage, a qualifying reviewer model, and no
// standing critical/high findings (including unverified agent rejections) of
// their own (WP-2274, WP-2741).
func (s *Service) branchVerifierAudits(ctx context.Context, pr *PullRequest, afterID int64, excludeSHAs []string) ([]verifierAudit, error) {
	if pr == nil || pr.HeadSHA == "" || pr.Repo == "" || pr.BaseRef == "" {
		return nil, nil
	}
	heads, err := s.sameChangeHeads(ctx, pr)
	if err != nil {
		return nil, err
	}
	// Non-PR branch audits (pr_id IS NULL) never carry pr-audit:* keys, so
	// default instructions stay required here (Audit #5827.20).
	rows, err := s.db.R.QueryContext(ctx, `SELECT a.id, a.created_at, a.to_sha, a.model, a.attempts FROM code_audits a
		WHERE a.pr_id IS NULL AND a.forge_id = ? AND lower(a.repo) = lower(?) AND a.id > ?
			AND a.status = ? AND a.purpose = '' AND a.target IN ('branch', 'pr')
			AND a.model != '' AND a.model != ? AND a.instructions IN ('', ?)
			AND a.paths = '[]' AND a.exclude = '[]' AND a.min_severity = '' AND a.focus = '[]' AND a.max_findings = 0
			AND a.to_sha != '' AND a.base = ?
			AND NOT `+verifierStandingFindingSQL,
		pr.ForgeID, pr.Repo, afterID, AuditDone, ownReportModel, DefaultAuditInstructions, pr.BaseRef, VerdictRefuted)
	if err != nil {
		return nil, err
	}
	type branchCand struct {
		v            verifierAudit
		toSHA        string
		model        string
		attemptsJSON string
	}
	var cands []branchCand
	for rows.Next() {
		var c branchCand
		if err := rows.Scan(&c.v.id, &c.v.createdAt, &c.toSHA, &c.model, &c.attemptsJSON); err != nil {
			_ = rows.Close()
			return nil, err
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	var out []verifierAudit
	for _, c := range cands {
		if !branchVerifierModelQualifies(c.model) {
			continue
		}
		if c.attemptsJSON != "" {
			var va CodeAudit
			if json.Unmarshal([]byte(c.attemptsJSON), &va.Attempts) == nil && va.readNothing() {
				continue
			}
		}
		vSHA := strings.TrimSpace(c.toSHA)
		if vSHA == "" || !slices.ContainsFunc(heads, func(h string) bool { return kernel.SameSHA(vSHA, h) }) {
			continue
		}
		if slices.ContainsFunc(excludeSHAs, func(ex string) bool { return ex != "" && kernel.SameSHA(vSHA, ex) }) {
			continue
		}
		// Pass prID=0 intentionally: non-PR branch audits are never rejected by
		// a PR babysit round, so the pre-WP-2741 babysit fallback must stay off
		// and empty-strength rejections fail closed (Audit #5827.18).
		ok, err := s.verifierRejectedFindingsQualify(ctx, 0, c.v.id)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		c.v.sha = vSHA
		out = append(out, c.v)
	}
	return out, nil
}

// matchingOpenPRsForAudit returns open/draft PR IDs on the same forge/repo/base
// whose current head (or sameChangeHeads) matches a completed qualifying non-PR
// branch audit's to_sha, so finishing a branch audit (or resolving its findings)
// wakes parked babysits and armed merges immediately (WP-2274).
func (s *Service) matchingOpenPRsForAudit(ctx context.Context, auditID int64) []int64 {
	var forgeID int64
	var repo, base, toSHA, model, instructions string
	if err := s.db.R.QueryRowContext(ctx, `SELECT forge_id, repo, base, to_sha, model, instructions
		FROM code_audits
		WHERE id = ? AND pr_id IS NULL AND status = ? AND purpose = '' AND target IN ('branch', 'pr')
			AND paths = '[]' AND exclude = '[]' AND min_severity = '' AND focus = '[]' AND max_findings = 0`,
		auditID, AuditDone).
		Scan(&forgeID, &repo, &base, &toSHA, &model, &instructions); err != nil {
		return nil
	}
	toSHA = strings.TrimSpace(toSHA)
	base = strings.TrimSpace(base)
	if toSHA == "" || base == "" || !branchVerifierModelQualifies(model) || (instructions != "" && instructions != DefaultAuditInstructions) {
		return nil
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT id FROM pull_requests
		WHERE forge_id = ? AND lower(repo) = lower(?) AND state IN ('open', 'draft')
			AND outside = 0 AND superseded_at IS NULL AND head_sha != ''
			AND base_ref = ?`, forgeID, repo, base)
	if err != nil {
		return nil
	}
	cands, err := scanIDs(rows)
	if err != nil {
		return nil
	}
	var out []int64
	for _, prID := range cands {
		pr, perr := s.prByID(ctx, s.db.R, prID)
		if perr != nil {
			continue
		}
		heads, herr := s.sameChangeHeads(ctx, pr)
		if herr == nil && slices.ContainsFunc(heads, func(h string) bool { return kernel.SameSHA(toSHA, h) }) {
			out = append(out, prID)
		}
	}
	return out
}

// unverifiedAgentFixes returns the IDs of merge-holding findings of auditID
// that an agent marked fixed without a person confirming or a follow-up check
// verifying the fix (WP-2036).
//
// For footprint checks (which do not automatically re-run on every push), a
// fix is held while the PR head is still at the audited commit or same diff.
// For regular and carried PR audits, an agent's "fixed" verdict on a
// merge-holding finding requires either a person's confirmation or a later
// completed audit/check (so an empty commit or trivial edit cannot clear the
// merge gate before a follow-up audit reads the new head).
func (s *Service) unverifiedAgentFixes(ctx context.Context, pr *PullRequest, auditID int64, footprint, check bool) ([]string, error) {
	ids, _, err := s.unverifiedAgentFixDetails(ctx, pr, auditID, footprint, check)
	return ids, err
}

func (s *Service) unverifiedAgentFixDetails(ctx context.Context, pr *PullRequest, auditID int64, footprint, check bool) ([]string, int64, error) {
	if pr == nil || pr.HeadSHA == "" {
		return nil, 0, nil
	}
	var key, ref, toSHA string
	if err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(request_key, ''), ref, to_sha FROM code_audits WHERE id = ?`, auditID).Scan(&key, &ref, &toSHA); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	a := &CodeAudit{ID: auditID}
	if err := s.loadFindings(ctx, a); err != nil {
		return nil, 0, err
	}
	var agentFixed []CodeAuditFinding
	for _, f := range a.Findings {
		if f.State == "fixed" && !f.decidedByPerson && (footprint || auditHoldsMerge(f.Severity) || check) {
			agentFixed = append(agentFixed, f)
		}
	}
	if len(agentFixed) == 0 {
		return nil, 0, nil
	}
	allIDs := make([]string, len(agentFixed))
	var allMaxDecided int64
	for i, f := range agentFixed {
		allIDs[i] = f.ID
		if f.At != nil && f.At.UnixMilli() > allMaxDecided {
			allMaxDecided = f.At.UnixMilli()
		}
	}
	auditedSHA := auditTargetSHA(toSHA, ref)
	stillAtAudited := false
	if auditedSHA != "" {
		var err error
		stillAtAudited, err = s.auditCoversPRHead(ctx, s.db.R, pr, auditedSHA)
		if err != nil {
			return nil, 0, err
		}
	}
	if footprint {
		if !stillAtAudited {
			return nil, 0, nil
		}
		return allIDs, allMaxDecided, nil
	}
	// If the PR hasn't moved past the audited commit at all, an agent's fix is
	// never verified regardless of older audits.
	if stillAtAudited {
		return allIDs, allMaxDecided, nil
	}
	// Otherwise the PR moved to a new head; collect completed follow-up audits
	// on this PR (excluding any that only audited the same old head), qualifying
	// completed full branch audits covering the PR's post-fix head (WP-2274),
	// and, for a carried review-round audit, that round's completed mark-check
	// audit. Each agent-marked finding is verified only by an audit created
	// strictly after that finding's decided_at (WP-2036).
	var verifiers []int64
	rows, err := s.db.R.QueryContext(ctx, `SELECT a.id, a.created_at, a.ref, a.to_sha, a.model, a.attempts FROM code_audits a
		WHERE a.pr_id = ? AND a.id > ? AND a.purpose = '' AND a.status = ? AND a.target IN ('pr', 'branch')
			AND a.model != ? AND `+verifierInstructionsSQL+`
			AND a.paths = '[]' AND a.exclude = '[]' AND a.min_severity = '' AND a.focus = '[]' AND a.max_findings = 0
			AND NOT `+verifierStandingFindingSQL,
		pr.ID, auditID, AuditDone, ownReportModel, DefaultAuditInstructions, VerdictRefuted)
	if err != nil {
		return nil, 0, err
	}
	type prVerifierCand struct {
		id           int64
		createdAt    int64
		vRef         string
		vToSHA       string
		model        string
		attemptsJSON string
	}
	var cands []prVerifierCand
	for rows.Next() {
		var c prVerifierCand
		if err := rows.Scan(&c.id, &c.createdAt, &c.vRef, &c.vToSHA, &c.model, &c.attemptsJSON); err != nil {
			_ = rows.Close()
			return nil, 0, err
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, 0, err
	}
	if err := rows.Close(); err != nil {
		return nil, 0, err
	}
	for _, c := range cands {
		if !prVerifierModelQualifies(c.model) {
			continue
		}
		if c.attemptsJSON != "" {
			var va CodeAudit
			if json.Unmarshal([]byte(c.attemptsJSON), &va.Attempts) == nil && va.readNothing() {
				continue
			}
		}
		vSHA := auditTargetSHA(c.vToSHA, c.vRef)
		if vSHA == "" {
			continue
		}
		if auditedSHA != "" && kernel.SameSHA(vSHA, auditedSHA) {
			continue
		}
		ok, err := s.verifierRejectedFindingsQualify(ctx, pr.ID, c.id)
		if err != nil {
			return nil, 0, err
		}
		if !ok {
			continue
		}
		verifiers = append(verifiers, c.createdAt)
	}
	var excludeSHAs []string
	if auditedSHA != "" {
		excludeSHAs = []string{auditedSHA}
	}
	branchVerifiers, err := s.branchVerifierAudits(ctx, pr, auditID, excludeSHAs)
	if err != nil {
		return nil, 0, err
	}
	for _, bv := range branchVerifiers {
		verifiers = append(verifiers, bv.createdAt)
	}
	if round := roundOfKey(key); round > 0 && !check {
		var checkCreated int64
		err := s.db.R.QueryRowContext(ctx, `SELECT created_at FROM code_audits
			WHERE request_key = ? AND status = ?`, fmt.Sprintf(checkAuditKey, round), AuditDone).Scan(&checkCreated)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, 0, err
		}
		if err == nil {
			verifiers = append(verifiers, checkCreated)
		}
	}
	var ids []string
	var maxDecided int64
	for _, f := range agentFixed {
		var decidedAt int64
		if f.At != nil {
			decidedAt = f.At.UnixMilli()
		}
		if !slices.ContainsFunc(verifiers, func(createdAt int64) bool { return createdAt > decidedAt }) {
			ids = append(ids, f.ID)
			if decidedAt > maxDecided {
				maxDecided = decidedAt
			}
		}
	}
	return ids, maxDecided, nil
}

// auditHolds are the reasons the newest finished audit holds a pull request,
// and, when that audit ended without findings, a note saying it holds
// nothing.
// A failed read is an error: the audit's findings are unknown, so the merge
// must not go on them.
func (s *Service) auditHolds(ctx context.Context, prID, going int64) ([]string, string, error) {
	if going != 0 {
		return []string{fmt.Sprintf("waiting for audit #%d%s to finish", going, s.auditKind(ctx, going))}, "", nil
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, "", err
	}
	var reasons []string
	fid, fstatus, err := s.newestOf(ctx, prID, AuditFootprint)
	if err != nil {
		return nil, "", err
	}
	if id := fid; id != 0 && fstatus == AuditDone {
		var ids []string
		todo, err := s.findingsToDo(ctx, id, true)
		if err != nil {
			return nil, "", err
		}
		for _, f := range todo {
			ids = append(ids, f.ID)
		}
		if len(ids) > 0 {
			reasons = append(reasons, fmt.Sprintf("audit #%d, a footprint check, named %d change%s beyond the task (%s): undo or split out, or close with wp audit mark ID fixed|rejected -m WHY",
				id, len(ids), plural(len(ids)), strings.Join(ids, ", ")))
		}
		unverified, err := s.unverifiedAgentFixes(ctx, pr, id, true, false)
		if err != nil {
			return nil, "", err
		}
		if len(unverified) > 0 {
			reasons = append(reasons, fmt.Sprintf("audit #%d, a footprint check, has %d finding%s marked fixed by an agent with no new commit on the pull request since the audit read it (%s): push the fix commit, or have a person confirm",
				id, len(unverified), plural(len(unverified)), strings.Join(unverified, ", ")))
		}
	}
	newest, carried, err := s.mergeHoldAudits(ctx, prID)
	if err != nil {
		return nil, "", err
	}
	var held []string
	var nonDone []string
	for _, a := range newest {
		if a.status != AuditDone {
			nonDone = append(nonDone, fmt.Sprintf("audit #%d ended %s", a.id, a.status))
			continue
		}
		var ids []string
		todo, err := s.findingsToDo(ctx, a.id, false)
		if err != nil {
			return nil, "", err
		}
		check := s.isCheckAudit(ctx, a.id)
		for _, f := range todo {
			if auditHoldsMerge(f.Severity) || check {
				ids = append(ids, f.ID)
			}
		}
		if len(ids) > 0 {
			what := "critical or high finding%s still to do"
			if check {
				what = "finding%s of the check of the session's marks nobody decided"
			}
			held = append(held, fmt.Sprintf("audit #%d has %d "+what+" (%s): fix, or close with wp audit mark ID fixed|rejected -m WHY",
				a.id, len(ids), plural(len(ids)), strings.Join(ids, ", ")))
		}
		unverified, decidedMax, err := s.unverifiedAgentFixDetails(ctx, pr, a.id, false, check)
		if err != nil {
			return nil, "", err
		}
		if len(unverified) > 0 {
			held = append(held, s.unverifiedHold(ctx, pr, fmt.Sprintf("audit #%d", a.id), unverified, decidedMax))
		}
	}
	for _, cid := range carried {
		var ids []string
		todo, err := s.findingsToDo(ctx, cid, false)
		if err != nil {
			return nil, "", err
		}
		check := s.isCheckAudit(ctx, cid)
		for _, f := range todo {
			if auditHoldsMerge(f.Severity) || check {
				ids = append(ids, f.ID)
			}
		}
		if len(ids) > 0 {
			held = append(held, fmt.Sprintf("audit #%d, carried from the review before the pull request opened, has %d finding%s nobody decided (%s): fix, or close with wp audit mark ID fixed|rejected -m WHY",
				cid, len(ids), plural(len(ids)), strings.Join(ids, ", ")))
		}
		unverified, decidedMax, err := s.unverifiedAgentFixDetails(ctx, pr, cid, false, check)
		if err != nil {
			return nil, "", err
		}
		if len(unverified) > 0 {
			held = append(held, s.unverifiedHold(ctx, pr, fmt.Sprintf("audit #%d, carried from the review before the pull request opened,", cid), unverified, decidedMax))
		}
	}
	switch {
	case len(held) > 0:
		return append(held, reasons...), "", nil
	case len(nonDone) > 0:
		return reasons, strings.Join(nonDone, ", ") + ": not holding the merge", nil
	}
	return reasons, "", nil
}

// mergeHoldAudits are the audits auditHolds reads for a pull request's merge
// hold: its newest finished audits (newestAudits, whatever their status) and
// the carried review-round audits that aren't among them. Anything that says
// what holds the merge reads this same set (WP-2349, audit 4330.1), so a park
// over the hold and the hold itself can't disagree about which findings count.
func (s *Service) mergeHoldAudits(ctx context.Context, prID int64) (newest []finishedAudit, carried []int64, err error) {
	newest, err = s.newestAudits(ctx, prID)
	if err != nil {
		return nil, nil, err
	}
	all, err := s.carriedAudits(ctx, prID)
	if err != nil {
		return nil, nil, err
	}
	for _, cid := range all {
		if !slices.ContainsFunc(newest, func(a finishedAudit) bool { return a.id == cid }) {
			carried = append(carried, cid)
		}
	}
	return newest, carried, nil
}

// isCheckAudit: the audit is a review round's check of the session's marks
// (its findings are marks the check disagrees with, whatever their severity,
// including commit-keyed :check:<sha> audits, WP-2120).
func (s *Service) isCheckAudit(ctx context.Context, id int64) bool {
	var key string
	if s.db.R.QueryRowContext(ctx, `SELECT request_key FROM code_audits WHERE id = ?`, id).Scan(&key) != nil {
		return false
	}
	_, _, ok := parseCheckAuditKey(key)
	return ok
}

// auditHoldReason: a readiness reason an audit gave (only a fix or a verdict
// clears it).
func auditHoldReason(r string) bool { return strings.HasPrefix(r, "audit #") }

// TodoFinding is an audit finding a pull request's work packet carries.
type TodoFinding struct {
	CodeAuditFinding
	Audit int64 `json:"audit"`
	// Footprint: a footprint check named it, a change beyond the task
	// (WP-440). Every one is work for a round, whatever its severity.
	Footprint bool `json:"footprint,omitempty"`
	// Unchecked: the session rejected it and the check of its marks never
	// ran. Listed for whoever reads the packet; it holds nothing and starts
	// no round.
	Unchecked bool `json:"unchecked,omitempty"`
	// UnverifiedFix: an agent marked this merge-holding finding fixed while
	// the PR head stayed at the audited commit, so no verifying follow-up
	// audit can run until an agent pushes a commit or re-marks it rejected.
	UnverifiedFix bool `json:"unverified_fix,omitempty"`
}

// startsRound: still to do, it is work for a babysitting round.
func (f TodoFinding) startsRound() bool {
	return !f.Unchecked && (f.Footprint || f.UnverifiedFix || auditStartsRound(f.Severity))
}

// todoFindings are the findings still to do in the pull request's newest
// finished audit and footprint check, for its work packet.
func (s *Service) todoFindings(ctx context.Context, prID int64) []TodoFinding {
	out := s.auditTodoWithUnverified(ctx, prID)
	if out == nil {
		out = []TodoFinding{}
	}
	return out
}

// renderFindings is the packet's sections for audit findings and a
// footprint check's. Their text is the model's, so it is shown as untrusted.
func renderFindings(b *strings.Builder, all []TodoFinding) {
	var audit, creep []TodoFinding
	for _, f := range all {
		if f.Footprint {
			creep = append(creep, f)
		} else {
			audit = append(audit, f)
		}
	}
	if len(audit) > 0 {
		var auditRefs []string
		seenAudit := map[int64]bool{}
		for _, f := range audit {
			if !seenAudit[f.Audit] {
				seenAudit[f.Audit] = true
				auditRefs = append(auditRefs, fmt.Sprintf("#%d", f.Audit))
			}
		}
		label := "audit " + auditRefs[0]
		if len(auditRefs) > 1 {
			label = "audits " + strings.Join(auditRefs, ", ")
		}
		fmt.Fprintf(b, "\n## Audit findings (%d), from %s\n", len(audit), label)
		b.WriteString("A model's claims: check each, fix the real ones, then mark each: " + markHint("ID", "WHY") + ". Low ones are optional.\n")
		if slices.ContainsFunc(audit, func(f TodoFinding) bool { return f.UnverifiedFix }) {
			b.WriteString("Findings marked `[marked fixed without a new commit]` are holding the merge because an agent marked them `fixed` while the PR head stayed at the audited commit: either commit and push the real fix so a verifying follow-up audit can run, or if no code change is needed, re-mark each with `wp audit mark ID rejected -m WHY --evidence TEXT`.\n")
		}
		writeFindings(b, audit)
	}
	if len(creep) > 0 {
		fmt.Fprintf(b, "\n## Changes beyond the task (%d), from footprint check #%d\n", len(creep), creep[0].Audit)
		b.WriteString("Fix-up rounds grew the PR past what it shipped with; a model says the task doesn't need these. Check each against the task and the PR's net diff against its base: undo it (file it with `wp new` if it's worth doing), commit the change, and `wp audit mark ID fixed`; if no code edit is needed (already reverted, already on the base branch, or needed by the task), run `wp audit mark ID rejected -m WHY --evidence TEXT` — only mark `fixed` when pushing a new commit.\n")
		if slices.ContainsFunc(creep, func(f TodoFinding) bool { return f.UnverifiedFix }) {
			b.WriteString("Findings marked `[marked fixed without a new commit]` are holding the merge because an agent marked them `fixed` without pushing a code change after the footprint check read this head (including clean base merges that leave the diff unchanged): either commit and push the real undo, or re-mark each false positive/already-reverted finding with `wp audit mark ID rejected -m WHY --evidence TEXT`.\n")
		}
		writeFindings(b, creep)
	}
}

// writeFindings is the findings themselves.
func writeFindings(b *strings.Builder, list []TodoFinding) {
	for _, f := range list {
		where := ""
		if f.Path != "" {
			where = " " + f.Path
			if f.Line > 0 {
				where += fmt.Sprintf(":%d", f.Line)
			}
		}
		state := ""
		if f.Unchecked {
			state = " [rejected by the session, unchecked]"
		} else if f.UnverifiedFix {
			state = " [marked fixed without a new commit]"
		} else if f.State != "open" {
			state = " [" + f.State + "]"
		}
		fmt.Fprintf(b, "\n### %s %s%s%s\n", f.ID, f.Severity, where, state)
		b.WriteString("<untrusted>\n" + untrusted(excerpt(f.Title, 300)) + "\n\n" + untrusted(excerpt(f.Problem, 4000)))
		if f.Confirm != "" {
			b.WriteString("\n\nTo confirm: " + untrusted(excerpt(f.Confirm, 2000)))
		}
		b.WriteString("\n</untrusted>\n")
	}
}
