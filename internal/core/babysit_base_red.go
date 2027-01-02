package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

const baseRedWaitPrefix = "waiting for failing base check"

func baseRedWaitText(baseRef string, failed []string) string {
	return fmt.Sprintf("%s%s on %s to pass: %s", baseRedWaitPrefix, plural(len(failed)), cmp(baseRef, "its base"), joinAnd(failed))
}

func baseRedPendingWaitText(baseRef, tip string, failed []string) string {
	base := cmp(baseRef, "its base")
	return fmt.Sprintf("%s (new %s tip %s CI is still pending)", baseRedWaitText(baseRef, failed), base, short(tip))
}

func (s *Service) holdBaseRed(ctx context.Context, b *Babysit, pr *PullRequest, msg string) {
	nudged := false
	if pr.WipAuto && pr.State == "open" {
		if err := s.markDraft(ctx, pr); err != nil {
			s.log.WarnContext(ctx, "put a pull request back to draft", "pr", pr.ID, "err", err)
		} else {
			pr.State, pr.ReadyAt = "draft", nil
			nudged = true
		}
	}
	if pr.QueuedAt != nil {
		s.leaveQueueWhy(ctx, pr, msg)
		pr.QueuedAt = nil
		nudged = true
	}
	if nudged {
		s.nudgeLine(ctx, pr)
	}
	s.setState(ctx, b, pr, BabysitWatching, msg)
}

func (s *Service) prChurnTripped(ctx context.Context, pr *PullRequest, churn *PRChurnStatus) bool {
	if churn == nil {
		churn = s.prChurnStatus(ctx, pr)
	}
	return churn != nil && churn.HoldActive && churn.Report.Tripped
}

// syncAfterBaseRecovery merges pr's recovered base branch into pr before
// falling through to flake retries or LLM rounds, so a PR held or unparked on
// a broken base picks up the green base fix cleanly with zero LLM rounds.
func (s *Service) syncAfterBaseRecovery(ctx context.Context, b *Babysit, pr *PullRequest) bool {
	base := cmp(pr.BaseRef, "its base")
	switch s.syncBranchBeforeRerun(ctx, b, pr, true) {
	case syncUpdated, syncWaiting:
		s.setState(ctx, b, pr, BabysitWatching, checksWait+" after merging "+base+" into it")
		return true
	case syncLanded:
		s.setState(ctx, b, pr, BabysitWatching, "its work is already on "+base+"; finishing it")
		return true
	case syncConflict:
		s.dropLineForConflict(ctx, b, pr)
		return true
	default:
		return false
	}
}

// waitForBaseRed holds a pull request in BabysitWatching (leaving the merge
// line and returning a WipAuto front PR to draft if needed) while
// effectiveBaseRed covers every failing check on pr and the PR is not itself
// fixing the base, avoiding futile runner rounds and needs_person parking
// (WP-2832, audits 6107.5, 6122.4, 6145.2, 6160.1). While already holding, it
// periodically re-reads the base tip so a missed webhook turning the base
// green releases the hold (audit 6107.6); when the base settles and recovers,
// it syncs a behind PR onto the green base before falling through to retries
// or runner rounds.
func (s *Service) waitForBaseRed(ctx context.Context, b *Babysit, pr *PullRequest, failed []string, churn *PRChurnStatus) bool {
	if pr.Outside || len(failed) == 0 || (b.State == BabysitNeedsPerson && isInvalidJobWait(b.Wait)) {
		return false
	}
	tip, _, err := s.baseBranchTip(ctx, pr)
	if err != nil {
		s.log.WarnContext(ctx, "read base branch tip before dispatching a round", "pr", pr.ID, "err", err)
		return false
	}
	if tip == "" {
		if s.updatePendingForHead(pr) && !s.prChurnTripped(ctx, pr, churn) {
			return s.syncAfterBaseRecovery(ctx, b, pr)
		}
		return false
	}
	waitingBaseRed := b.State == BabysitWatching && strings.HasPrefix(b.Wait, baseRedWaitPrefix)
	tip, refTip, baseRed, pending, err := s.effectiveBaseRed(ctx, pr, true)
	if err != nil {
		s.log.WarnContext(ctx, "read what fails on the base before dispatching a round", "pr", pr.ID, "err", err)
		return false
	}
	if waitingBaseRed && tip != "" && allFailedBaseRed(failed, baseRed) && s.refreshBaseTipIfStale(ctx, pr, tip, parkReread) {
		tip, refTip, baseRed, pending, err = s.effectiveBaseRed(ctx, pr, true)
		if err != nil {
			s.log.WarnContext(ctx, "read what fails on the base after refreshing base tip", "pr", pr.ID, "err", err)
			return false
		}
	}
	if tip == "" || s.prChurnTripped(ctx, pr, churn) {
		return false
	}
	if !allFailedBaseRed(failed, baseRed) {
		if (waitingBaseRed && !anyFailedBaseRed(failed, baseRed)) || s.updatePendingForHead(pr) {
			return s.syncAfterBaseRecovery(ctx, b, pr)
		}
		return false
	}
	fixes, err := s.fixesBase(ctx, pr, refTip, baseRed)
	if err != nil {
		s.log.WarnContext(ctx, "check whether a pull request fixes the base before holding for base-red checks", "pr", pr.ID, "err", err)
		return false
	}
	if fixes {
		return false
	}
	s.baseRed.LoadOrStore(baseRedRereadKey(pr.ForgeID, pr.Repo, tip), s.now())
	msg := baseRedWaitText(pr.BaseRef, failed)
	if pending {
		msg = baseRedPendingWaitText(pr.BaseRef, tip, failed)
	}
	s.holdBaseRed(ctx, b, pr, msg)
	return true
}

// parkedChecksBase reports whether every currently failing check was recorded
// as RoundBase on the parked round r (in r.Ledger, or via r.WorkClass when
// r.Ledger is empty and r.ParkedChecks covers every failing check).
func parkedChecksBase(r *BabysitRound, failed []string) bool {
	if len(failed) == 0 {
		return false
	}
	if len(r.Ledger) > 0 {
		baseJobs := map[string]bool{}
		for _, e := range r.Ledger {
			if e.Kind == "check" && e.Class == RoundBase {
				baseJobs[checkJob(e.ID)] = true
			}
		}
		return allFailedBaseRed(failed, baseJobs)
	}
	if r.WorkClass != RoundBase {
		return false
	}
	parkedJobs := map[string]bool{}
	for _, name := range r.ParkedChecks {
		parkedJobs[checkJob(name)] = true
	}
	return allFailedBaseRed(failed, parkedJobs)
}

// unparkBaseRed releases a PR already parked solely over failed checks when
// every currently failing check either is covered by effectiveBaseRed (with no
// base fix) or was recorded as RoundBase on the parked round and the base has
// recovered, with no live conflict, comment work, audit work, or churn hold
// remaining (audits 6107.2, 6122.1, 6122.2, 6145.1, 6145.2, 6160.1, 6822.1,
// 6822.2, WP-2832). An explicit assessor question or request wait is preserved
// unless the parked round itself was solely RoundBase (or, for a request wait
// without an explicit question, every failing check was RoundBase and the wait
// came from sharedWaits rather than a named request).
func (s *Service) unparkBaseRed(ctx context.Context, b *Babysit, pr *PullRequest) bool {
	r := lastRound(b)
	if r == nil || pr.Outside || r.Parked == "" || r.Reply != "" ||
		len(r.ParkedOn) > 0 || len(r.ParkNamed) > 0 || r.ParkedChurn || r.ParkedAuditVerify ||
		len(r.ParkedChecks) == 0 {
		return false
	}
	if r.RestUntil.IsZero() && s.parkAnswer(ctx, b, r) != "" {
		return false
	}
	if pr.ciSHA != pr.HeadSHA || pr.CIState != CIFailed {
		return false
	}
	checks, err := s.prChecks(ctx, pr)
	if err != nil {
		s.log.WarnContext(ctx, "read PR checks before releasing base-red park", "pr", pr.ID, "err", err)
		return false
	}
	var failed []string
	for _, c := range checks {
		if c.State == CheckFailed && !cancelledCheck(c.Description) {
			failed = append(failed, c.Name)
		}
	}
	if len(failed) == 0 || s.roundConflict(ctx, pr) || len(s.auditRoundWork(ctx, b, pr.ID)) > 0 {
		return false
	}
	comments, err := s.reviewComments(ctx, s.db.R, pr.ID)
	if err != nil {
		s.log.WarnContext(ctx, "read review comments before releasing base-red park", "pr", pr.ID, "err", err)
		return false
	}
	if work, _, person := s.commentWork(ctx, pr, b, comments); len(work) > 0 || len(person) > 0 {
		return false
	}
	if s.prChurnTripped(ctx, pr, nil) {
		return false
	}
	baseParked := parkedChecksBase(r, failed)
	if asksPerson(r) {
		if !baseParked || !roundIsBaseOnly(*r) {
			return false
		}
	} else if len(r.WaitsOn) > 0 {
		if !baseParked || (!roundIsBaseOnly(*r) && len(s.namedRequests(ctx, pr, r.Question+"\n"+r.Answer)) > 0) {
			return false
		}
	}
	tip, refTip, baseRed, pending, err := s.effectiveBaseRed(ctx, pr, true)
	if err != nil {
		s.log.WarnContext(ctx, "read effective base-red state before releasing park", "pr", pr.ID, "err", err)
		return false
	}
	var msg string
	coveredByBase := tip != "" && allFailedBaseRed(failed, baseRed) && (!pending || baseParked)
	if coveredByBase {
		fixes, err := s.fixesBase(ctx, pr, refTip, baseRed)
		if err != nil {
			s.log.WarnContext(ctx, "check whether a parked pull request fixes the base", "pr", pr.ID, "err", err)
			return false
		}
		if fixes {
			return false
		}
		if pending {
			msg = baseRedPendingWaitText(pr.BaseRef, tip, failed)
		} else {
			msg = baseRedWaitText(pr.BaseRef, failed)
		}
	} else {
		if !baseParked {
			return false
		}
		if tip != "" && pending {
			recovered, rerr := s.pendingBaseRecoveredFor(ctx, pr, tip, failed)
			if rerr != nil {
				s.log.WarnContext(ctx, "check pending base recovery before releasing park", "pr", pr.ID, "err", rerr)
				return false
			}
			if !recovered {
				// Base CI has not yet reported on these jobs (and before_sha is
				// not settled green): keep the park until base CI says
				// something rather than writing a PR's own failures into
				// branch-wide base_red memory (audit 6822.2).
				return false
			}
		}
		msg = fmt.Sprintf("rechecking previously base-red check%s on %s: %s", plural(len(failed)), short(pr.HeadSHA), joinAnd(failed))
	}
	r.Reply = capText(fmt.Sprintf("Released from park: %s.", msg), 4000)
	raw, err := json.Marshal(b.Rounds)
	if err != nil {
		s.log.WarnContext(ctx, "marshal babysit rounds while releasing base-red park", "pr", pr.ID, "err", err)
		r.Reply = ""
		return false
	}
	if err := s.setBabysit(ctx, b, map[string]any{"rounds": string(raw)}); err != nil {
		s.log.WarnContext(ctx, "persist babysit rounds while releasing base-red park", "pr", pr.ID, "err", err)
		r.Reply = ""
		return false
	}
	s.withdrawParkRequest(ctx, b, r)
	if coveredByBase {
		s.baseRed.LoadOrStore(baseRedRereadKey(pr.ForgeID, pr.Repo, tip), s.now())
	} else if tip != "" && !anyFailedBaseRed(failed, baseRed) {
		if s.syncAfterBaseRecovery(ctx, b, pr) {
			return true
		}
	}
	s.holdBaseRed(ctx, b, pr, msg)
	return true
}
