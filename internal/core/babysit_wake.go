package core

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

// Structured babysit wait_kind values (WP-2238).
//
// Only the non-person transient kinds (WaitKindRunner, WaitKindAudit,
// WaitKindCooldown) may be deterministically woken when their matching
// underlying event clears. Human, parked, protected-file, and review-gate waits
// MUST NEVER be auto-woken (WP-ADR138, WP-ADR169).
const (
	WaitKindNone       = ""
	WaitKindRunner     = "runner"
	WaitKindAudit      = "audit"
	WaitKindCooldown   = "cooldown"
	WaitKindPerson     = "person"
	WaitKindProtected  = "protected"
	WaitKindPark       = "park"
	WaitKindReviewGate = "review_gate"
)

// Verifying follow-up audit wait strings referenced by classification and
// deterministic cooldown waking (WP-2238, WP-2337).
const (
	verifyAuditCooldownWait = "verifying follow-up audit failed; retrying after cooldown"
	verifyAuditWaitingWait  = "waiting for verifying follow-up audit to finish"
)

// babysitWakeMeta carries wake attribution through ctx into babysitStepHeld so
// the real state transition emitted by setStateKind includes woke_from and
// wake_event in one EvBabysit without writing a fake intermediate state.
type babysitWakeMeta struct {
	from  string
	event string
	used  bool
}

type babysitWakeKey struct{}

func withBabysitWake(ctx context.Context, from, event string) (context.Context, *babysitWakeMeta) {
	m := &babysitWakeMeta{from: from, event: event}
	return context.WithValue(ctx, babysitWakeKey{}, m), m
}

func babysitWakeFrom(ctx context.Context) *babysitWakeMeta {
	m, _ := ctx.Value(babysitWakeKey{}).(*babysitWakeMeta)
	return m
}

// isNonWakeableWaitKind reports whether kind is a human, parked, protected, or
// review-gate wait that must NEVER be auto-woken (WP-ADR138, WP-ADR169, WP-2238).
func isNonWakeableWaitKind(kind string) bool {
	switch kind {
	case WaitKindPerson, WaitKindPark, WaitKindProtected, WaitKindReviewGate:
		return true
	}
	return false
}

// isTransientWakeableWaitKind reports whether kind is one of the non-person
// transient wait kinds eligible for deterministic event-driven waking.
func isTransientWakeableWaitKind(kind string) bool {
	switch kind {
	case WaitKindRunner, WaitKindAudit, WaitKindCooldown:
		return true
	}
	return false
}

// waitForbidsAutoWake is a defense-in-depth textual check: even if wait_kind is
// empty or stale (e.g. a legacy row or direct SQL update), any wait text naming
// a person, park, review gate, change request, outside approval, or protected
// files must NEVER be auto-woken (WP-ADR138, WP-ADR169).
func waitForbidsAutoWake(wait string) bool {
	return strings.HasPrefix(wait, parkWait) ||
		strings.HasPrefix(wait, restWait) ||
		strings.HasPrefix(wait, "review gate: ") ||
		strings.HasSuffix(wait, " asked for changes") ||
		strings.Contains(wait, personCommentsWait) ||
		strings.HasPrefix(wait, "waiting for a person") ||
		strings.HasPrefix(wait, "from outside;") ||
		strings.Contains(wait, "protected files")
}

// isRunnerUnavailableWhy reports whether why describes runner unavailability or
// a transient gate-read failure that can clear when a runner comes online.
func isRunnerUnavailableWhy(why string) bool {
	return strings.Contains(why, "no runner of ") ||
		strings.Contains(why, "no online runner of ") ||
		strings.Contains(why, "no runner available") ||
		strings.Contains(why, "to check who wrote it")
}

// isVerifyAuditCooldownWait reports whether wait is a verifying follow-up audit
// retry cooldown message (either the legacy fallback or WP-2337's scheduledNote).
func isVerifyAuditCooldownWait(wait string) bool {
	return wait == verifyAuditCooldownWait ||
		(strings.HasPrefix(wait, "its follow-up audit ") && strings.Contains(wait, "; Waypoint retries it "))
}

// classifyWaitKind infers a structured wait_kind from state and wait text when
// a caller does not pass one explicitly. Non-wakeable kinds always take
// precedence over transient kinds so ambiguous text never becomes wakeable.
func classifyWaitKind(state, wait string) string {
	switch state {
	case BabysitWorking, BabysitReady, BabysitMerged, BabysitStopped, BabysitGaveUp:
		return WaitKindNone
	}
	if state == BabysitResting {
		return WaitKindPark
	}
	if wait == "" {
		return WaitKindNone
	}
	// Hard non-wakeable precedence first (WP-ADR138, WP-ADR169, WP-2238).
	switch {
	case strings.HasPrefix(wait, parkWait) || strings.HasPrefix(wait, restWait):
		return WaitKindPark
	case strings.Contains(wait, "protected files"):
		return WaitKindProtected
	case strings.HasPrefix(wait, "review gate: "):
		return WaitKindReviewGate
	case strings.HasSuffix(wait, " asked for changes") ||
		strings.Contains(wait, personCommentsWait) ||
		strings.HasPrefix(wait, "waiting for a person") ||
		strings.HasPrefix(wait, "from outside;") ||
		strings.HasPrefix(wait, noCIRunWait) ||
		strings.HasPrefix(wait, driftStopReason) ||
		strings.HasPrefix(wait, stackClosedPrefix) ||
		strings.HasPrefix(wait, mergeFailedNote) ||
		wait == reasonDraft:
		return WaitKindPerson
	}
	// Transient wakeable kinds.
	switch {
	case isVerifyAuditCooldownWait(wait) ||
		strings.Contains(wait, "usage limit stopped the last round") ||
		strings.HasPrefix(wait, "the last round didn't start, so it isn't counted"):
		return WaitKindCooldown
	case auditHoldReason(wait) ||
		strings.HasPrefix(wait, "waiting for audit #") ||
		wait == verifyAuditWaitingWait ||
		strings.HasPrefix(wait, "footprint check #"):
		return WaitKindAudit
	case isRunnerWait(wait):
		return WaitKindRunner
	case state == BabysitNeedsPerson && isRunnerUnavailableWhy(wait):
		return WaitKindRunner
	}
	return WaitKindNone
}

// personalWaitKind classifies a readiness personal() reason into its exact
// structured wait_kind.
func personalWaitKind(why string) string {
	switch {
	case strings.HasPrefix(why, "review gate: "):
		return WaitKindReviewGate
	case auditHoldReason(why):
		return WaitKindAudit
	default:
		return WaitKindPerson
	}
}

// effectiveWaitKind returns b's structured wait_kind, falling back to
// classifyWaitKind for legacy rows where wait_kind is empty. If b.Wait carries
// a forbidden non-wakeable wait text, the non-wakeable classification wins.
func effectiveWaitKind(b *Babysit) string {
	if b == nil {
		return WaitKindNone
	}
	if waitForbidsAutoWake(b.Wait) && !isNonWakeableWaitKind(b.WaitKind) {
		return classifyWaitKind(b.State, b.Wait)
	}
	if b.WaitKind != "" {
		return b.WaitKind
	}
	return classifyWaitKind(b.State, b.Wait)
}

// wakeProgressFP extracts the progress fingerprint prefix from a stored
// wake_event ("<progressFP>|<eventKey>").
func wakeProgressFP(stored string) string {
	fp, _, ok := strings.Cut(stored, "|")
	if !ok {
		return ""
	}
	return fp
}

// wakeEventKey extracts the underlying event key from a stored wake_event.
func wakeEventKey(stored string) string {
	_, key, ok := strings.Cut(stored, "|")
	if !ok {
		return stored
	}
	return key
}

// wakeAndStepLocked deterministically wakes a babysit held on a non-person
// transient wait kind (runner, audit, cooldown) at most once per underlying
// event and runs babysitStepHeld under the already-held lock, while enforcing
// hard safety guardrails against waking human, parked, protected, or
// review-gate waits (WP-ADR138, WP-ADR169) and against park/wake oscillation
// loops (WP-1013, WP-2057).
//
// It records wake_event via compare-and-set without writing a fake intermediate
// watching state, so babysitStepHeld remains the single source of truth: if the
// underlying blocker cleared, setStateKind emits one clean EvBabysit carrying
// woke_from/wake_event; if the blocker still holds, no state flip-flop or
// spurious EvBabysit occurs. Caller must hold s.babysitLocks.lock(pr.ID).
func (s *Service) wakeAndStepLocked(ctx context.Context, b *Babysit, pr *PullRequest, wantKind, progressFP, eventKey string, syncComments bool) bool {
	if b == nil || !b.Active || b.JobID != 0 || pr == nil {
		return false
	}
	if (pr.State != "open" && pr.State != "draft") || pr.Outside || pr.SupersededAt != nil {
		return false
	}
	if !isTransientWakeableWaitKind(wantKind) || eventKey == "" {
		return false
	}
	switch b.State {
	case BabysitNeedsPerson, BabysitWatching, BabysitWaitingReview:
	default:
		return false
	}
	// Hard safety guardrails: NEVER wake person, park, protected, or review_gate.
	if isNonWakeableWaitKind(b.WaitKind) || waitForbidsAutoWake(b.Wait) {
		return false
	}
	if effectiveWaitKind(b) != wantKind {
		return false
	}
	if parkedOn(b, pr.HeadSHA) || hasActiveHeldEdit(b, pr.HeadSHA) {
		return false
	}
	if r := lastRound(b); r != nil && kernel.SameSHA(r.SHA, pr.HeadSHA) {
		if _, refused := protectedRefusal(*r); refused {
			return false
		}
	}

	stored := progressFP + "|" + eventKey
	// At most once per underlying event.
	if b.wakeEvent == stored || (b.wakeEvent != "" && wakeEventKey(b.wakeEvent) == eventKey) {
		return false
	}
	// Prevent park/wake oscillation loops (WP-1013, WP-2057): if this babysit
	// already woke on the same progress fingerprint and stayed/re-entered
	// needs_person without making progress, do not oscillate.
	if b.State == BabysitNeedsPerson && progressFP != "" && wakeProgressFP(b.wakeEvent) == progressFP {
		return false
	}

	oldState := b.State
	recorded := false
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		recorded = false
		var res sql.Result
		var err error
		if b.WaitKind != "" {
			res, err = t.ExecContext(ctx, `UPDATE babysits
				SET wake_event = ?
				WHERE id = ? AND ended_at IS NULL AND coalesce(job_id, 0) = 0 AND wait_kind = ? AND wake_event != ?`,
				stored, b.ID, wantKind, stored)
		} else {
			res, err = t.ExecContext(ctx, `UPDATE babysits
				SET wake_event = ?
				WHERE id = ? AND ended_at IS NULL AND coalesce(job_id, 0) = 0 AND wait_kind = '' AND wait = ? AND wake_event != ?`,
				stored, b.ID, b.Wait, stored)
		}
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		recorded = true
		return nil
	})
	if err != nil {
		s.log.WarnContext(ctx, "record babysit transient wake", "babysit", b.ID, "pr", pr.ID, "kind", wantKind, "event", eventKey, "err", err)
		return false
	}
	if !recorded {
		return false
	}
	b.wakeEvent = stored

	wctx, meta := withBabysitWake(ctx, wantKind, eventKey)
	s.babysitStepHeld(wctx, pr.ID, syncComments, false)
	if meta.used {
		s.log.InfoContext(ctx, "babysit woken from transient wait", "repo", pr.Repo, "number", pr.Number, "babysit", b.ID, "from_state", oldState, "wait_kind", wantKind, "event", eventKey)
	}
	return true
}

// wakeRunnerBabysits wakes active babysits waiting on WaitKindRunner whose
// owner (or project fallback owner when the current owner has 0 runners) now
// has an online Claude-ready runner (WP-2238).
func (s *Service) wakeRunnerBabysits(ctx context.Context, ownerID, runnerID int64, eventKey string) {
	if ownerID == 0 || eventKey == "" {
		return
	}
	runners, err := s.ownerRunners(ctx, ownerID)
	if err != nil {
		if kernel.ReadFault(err) {
			s.log.WarnContext(ctx, "read owner runners for babysit wake", "owner", ownerID, "runner", runnerID, "err", err)
		}
		return
	}
	if !slices.ContainsFunc(runners, claudeReady) {
		return
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT b.pr_id FROM babysits b
		WHERE b.ended_at IS NULL AND coalesce(b.job_id, 0) = 0 AND b.wait_kind = ?
		  AND (b.owner_id = ?
		       OR (NOT EXISTS (SELECT 1 FROM runners r WHERE r.owner_id = b.owner_id)
		           AND EXISTS (SELECT 1 FROM pull_requests p
		                       JOIN project_repos pr ON pr.forge_id = p.forge_id AND pr.repo = p.repo COLLATE NOCASE
		                       JOIN project_members pm ON pm.project_id = pr.project_id AND pm.user_id = ? AND pm.role = 'owner'
		                       WHERE p.id = b.pr_id)))
		ORDER BY coalesce(b.wait_at, b.updated_at) LIMIT 100`,
		WaitKindRunner, ownerID, ownerID)
	if err != nil {
		if kernel.ReadFault(err) {
			s.log.WarnContext(ctx, "list runner-waiting babysits to wake", "owner", ownerID, "runner", runnerID, "err", err)
		}
		return
	}
	ids, err := scanIDs(rows)
	if err != nil {
		if kernel.ReadFault(err) {
			s.log.WarnContext(ctx, "scan runner-waiting babysits to wake", "owner", ownerID, "runner", runnerID, "err", err)
		}
		return
	}
	for _, prID := range ids {
		if ctx.Err() != nil {
			return
		}
		s.wakeRunnerBabysitForPR(ctx, prID, ownerID, eventKey)
	}
}

func (s *Service) wakeRunnerBabysitForPR(ctx context.Context, prID, readyOwnerID int64, eventKey string) {
	unlock := s.babysitLocks.lock(prID)
	defer unlock()
	b, err := s.activeBabysit(ctx, s.db.R, prID)
	if err != nil || b == nil || !b.Active || b.JobID != 0 {
		return
	}
	if effectiveWaitKind(b) != WaitKindRunner {
		return
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil || pr == nil || (pr.State != "open" && pr.State != "draft") || pr.Outside || pr.SupersededAt != nil {
		return
	}
	// Never race a live session that owns the handed-over round.
	last := lastRound(b)
	sessionHandover := last != nil && last.To == "session" && kernel.SameSHA(b.RoundSHA, pr.HeadSHA)
	if sessionHandover && s.babysitSessionActive(ctx, b.sessionID) {
		return
	}
	// If b is owned by a 0-runner user and not pinned to a user-defined
	// automation (D17), recover onto the project fallback owner first.
	recoveredOwner := false
	if b.ownerID != readyOwnerID {
		if b.Via == "automation" && b.StartedBy != "" {
			return
		}
		recoveredOwner = s.maybeRecoverBabysitOwner(ctx, b, pr)
	}
	if sessionHandover {
		ok, err := s.canRecoverSessionRound(ctx, b, pr, *last, recoveredOwner)
		if err != nil || !ok {
			return
		}
	} else {
		if why, _ := s.babysitGateFor(ctx, b, pr); why != "" {
			return
		}
		ownRunners, err := s.ownerRunners(ctx, b.ownerID)
		if err != nil || !slices.ContainsFunc(ownRunners, claudeReady) {
			return
		}
	}
	progressFP := fmt.Sprintf("runner:%s:%d", strings.ToLower(pr.HeadSHA), b.Round)
	s.wakeAndStepLocked(ctx, b, pr, WaitKindRunner, progressFP, eventKey, false)
}

// auditWakeEventTag reports whether e is an EvCodeAudit transition that settles
// an audit or updates its findings, returning a stable tag for eventKey dedupe.
func auditWakeEventTag(e *Event) (string, bool) {
	if e == nil || e.Kind != EvCodeAudit {
		return "", false
	}
	if e.Field == "" && e.Old != e.New && slices.Contains([]string{AuditDone, AuditFailed, AuditLimited, AuditCancelled}, e.New) {
		return e.New, true
	}
	if e.Field == "settled" {
		return "settled", true
	}
	if e.Field == "findings" {
		return "findings", true
	}
	return "", false
}

// wakeAuditBabysit handles a settling EvCodeAudit event for a PR whose active
// babysit is held on WaitKindAudit (WP-2238). It returns handled=true whenever
// the babysit is in WaitKindAudit (whether it stepped or deliberately suppressed
// a duplicate, exhausted, or oscillating event) so onBabysitEvent does not fall
// through to an unguarded babysitStep.
func (s *Service) wakeAuditBabysit(ctx context.Context, prID, auditID int64, tag string) (handled bool) {
	if prID == 0 || auditID == 0 || tag == "" {
		return false
	}
	unlock := s.babysitLocks.lock(prID)
	defer unlock()
	b, err := s.activeBabysit(ctx, s.db.R, prID)
	if err != nil || b == nil || !b.Active || b.JobID != 0 {
		return false
	}
	if effectiveWaitKind(b) != WaitKindAudit {
		return false
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil || pr == nil || (pr.State != "open" && pr.State != "draft") || pr.Outside || pr.SupersededAt != nil {
		return true
	}
	// Do not re-step a needs_person audit hold when an audit fails/limits and
	// automatic verifying retries are already exhausted.
	if b.State == BabysitNeedsPerson && (tag == AuditFailed || tag == AuditLimited) {
		if _, _, exhausted := s.verifyingAuditRetriesExhausted(ctx, pr); exhausted {
			return true
		}
	}
	progressFP := fmt.Sprintf("audit:%s:%d:%d", strings.ToLower(pr.HeadSHA), b.Round, auditID)
	if tag == "settled" {
		progressFP += ":settled"
	}
	eventKey := fmt.Sprintf("audit:%d:%s", auditID, tag)
	s.wakeAndStepLocked(ctx, b, pr, WaitKindAudit, progressFP, eventKey, true)
	return true
}

// wakeExpiredCooldowns wakes active babysits waiting on WaitKindCooldown whose
// cooldown timer (usage limit, round fault backoff, or verifying audit retry
// cooldown) has expired (WP-2238).
func (s *Service) wakeExpiredCooldowns(ctx context.Context) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT pr_id FROM babysits
		WHERE ended_at IS NULL AND coalesce(job_id, 0) = 0 AND wait_kind = ?
		ORDER BY coalesce(wait_at, updated_at) LIMIT 100`, WaitKindCooldown)
	if err != nil {
		if kernel.ReadFault(err) {
			s.log.WarnContext(ctx, "list cooldown babysits to wake", "err", err)
		}
		return
	}
	ids, err := scanIDs(rows)
	if err != nil {
		if kernel.ReadFault(err) {
			s.log.WarnContext(ctx, "scan cooldown babysits to wake", "err", err)
		}
		return
	}
	for _, prID := range ids {
		if ctx.Err() != nil {
			return
		}
		s.wakeExpiredCooldownForPR(ctx, prID)
	}
}

func (s *Service) wakeExpiredCooldownForPR(ctx context.Context, prID int64) {
	unlock, free := s.babysitLocks.tryLock(prID)
	if !free {
		return
	}
	defer unlock()
	b, err := s.activeBabysit(ctx, s.db.R, prID)
	if err != nil || b == nil || !b.Active || b.JobID != 0 {
		return
	}
	if effectiveWaitKind(b) != WaitKindCooldown {
		return
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil || pr == nil || (pr.State != "open" && pr.State != "draft") || pr.Outside || pr.SupersededAt != nil {
		return
	}
	eventKey, expired := s.cooldownExpiryKey(ctx, b, pr)
	if !expired {
		return
	}
	progressFP := fmt.Sprintf("cooldown:%s:%d:%s", strings.ToLower(pr.HeadSHA), b.Round, eventKey)
	s.wakeAndStepLocked(ctx, b, pr, WaitKindCooldown, progressFP, eventKey, false)
}

// cooldownExpiryKey reports whether b's WaitKindCooldown has expired and
// returns a deterministic event key for that cooldown expiry.
func (s *Service) cooldownExpiryKey(ctx context.Context, b *Babysit, pr *PullRequest) (string, bool) {
	if b.limitedUntil > 0 {
		if b.limitedUntil <= s.nowMS() || s.limitWasReset(ctx, b) {
			return fmt.Sprintf("cooldown:limit:%d", b.limitedUntil), true
		}
		return "", false
	}
	if isVerifyAuditCooldownWait(b.Wait) {
		if pr.HeadSHA == "" {
			return "", false
		}
		p, found := s.verifyRetryPlanFor(ctx, pr)
		if !found {
			return fmt.Sprintf("cooldown:verify:cleared:%s", strings.ToLower(pr.HeadSHA)), true
		}
		if p.exhausted {
			return "", false
		}
		if s.nowMS() >= p.notBeforeMS {
			return fmt.Sprintf("cooldown:verify:%d:%d", p.auditID, p.notBeforeMS), true
		}
		return "", false
	}
	return "", false
}
