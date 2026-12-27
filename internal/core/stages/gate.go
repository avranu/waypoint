package stages

import (
	"fmt"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

// ReflexionKindArbiterWait marks internal transient arbiter backoff metadata
// persisted on a reviewing stage while waiting for a gateway cooldown or
// transient provider outage to clear (WP-2521).
// ReflexionKindSessionOwner records private submitting-session attribution so
// anti-self-reset survives unbinding during StateReviewing (WP-2679).
const (
	ReflexionKindArbiterWait  = "arbiter_wait"
	ReflexionKindSessionOwner = "session_owner"
)

// IsInternalReflexionKind reports whether kind is private internal stage
// metadata that must never be injected into agent or reviewer prompts.
func IsInternalReflexionKind(kind string) bool {
	return kind == ReflexionKindArbiterWait || kind == ReflexionKindSessionOwner
}

// Computed ActionHint values populated on sanitized blind stage views.
const (
	ActionHintStageDone  = "stage_done"
	ActionHintShip       = "ship"
	ActionHintShipReview = "ship_review"
	ActionHintPersonStop = "person_stop"
)

func hasDeliverableReflexion(entries []ReflexionEntry) bool {
	for _, e := range entries {
		if IsInternalReflexionKind(e.Kind) || len(e.Notes) == 0 {
			continue
		}
		for _, n := range e.Notes {
			if strings.TrimSpace(n) != "" {
				return true
			}
		}
	}
	return false
}

// HasReviewReflexionForAudit reports whether reflexion already recorded a
// review-round findings entry for auditID so deferred arbiter retries do not
// duplicate round findings.
func HasReviewReflexionForAudit(reflexion []ReflexionEntry, auditID int64) bool {
	if auditID <= 0 {
		return false
	}
	for _, e := range reflexion {
		if e.Kind == "" && e.AuditID == auditID {
			return true
		}
	}
	return false
}

// CountArbiterWaits returns how many transient arbiter backoff entries were
// recorded for auditID (or across all entries when auditID == 0), along with
// the latest RetryAfter unix-ms timestamp among them.
func CountArbiterWaits(reflexion []ReflexionEntry, auditID int64) (count int, retryAfter int64) {
	for _, e := range reflexion {
		if e.Kind != ReflexionKindArbiterWait {
			continue
		}
		if auditID > 0 && e.AuditID != auditID {
			continue
		}
		count++
		if e.RetryAfter > retryAfter {
			retryAfter = e.RetryAfter
		}
	}
	return count, retryAfter
}

// isFallbackShipped reports whether a fallback_ship batch has already finished
// shipping (a later stage reached StateDone and no active/failed/pending stage
// remains).
func isFallbackShipped(runs []StageRun) bool {
	fbIdx := -1
	for i, r := range runs {
		if IsActiveState(r.State) || r.State == StateFailed || r.State == StatePending {
			return false
		}
		if r.State == StateFallback && fbIdx < 0 {
			fbIdx = i
		}
	}
	if fbIdx < 0 {
		return false
	}
	for i := fbIdx + 1; i < len(runs); i++ {
		if runs[i].State == StateDone {
			return true
		}
	}
	return false
}

// SelectVisibleStage chooses the single stage an agent caller should see for a
// blind structured workflow (WP-2521). Prioritizes active stages first, then
// the earliest failed/fallback/aborted/pending stage so a failed early stage
// (e.g. Plan) is never hidden behind a trailing skipped Verify & Ship stage,
// while a fallback workflow that already finished shipping surfaces its done
// terminal stage.
func SelectVisibleStage(runs []StageRun) (StageRun, bool) {
	if len(runs) == 0 {
		return StageRun{}, false
	}
	for _, r := range runs {
		if IsActiveState(r.State) {
			return r, true
		}
	}
	if isFallbackShipped(runs) {
		for i := len(runs) - 1; i >= 0; i-- {
			if runs[i].State == StateDone {
				return runs[i], true
			}
		}
	}
	for _, target := range []string{StateFailed, StateFallback, StateAborted, StatePending} {
		for _, r := range runs {
			if r.State == target {
				return r, true
			}
		}
	}
	for i := len(runs) - 1; i >= 0; i-- {
		if runs[i].State == StateDone {
			return runs[i], true
		}
	}
	return runs[len(runs)-1], true
}

func stageRunIndex(runs []StageRun, target StageRun) int {
	if target.ID != 0 {
		for i := range runs {
			if runs[i].ID == target.ID {
				return i
			}
		}
	}
	for i := range runs {
		if runs[i].StageIndex == target.StageIndex && runs[i].StageID == target.StageID && runs[i].State == target.State {
			return i
		}
	}
	for i := range runs {
		if runs[i].StageID == target.StageID && runs[i].State == target.State {
			return i
		}
	}
	return -1
}

// ComputeActionHint derives the exact CLI action hint for visible from the
// full unsanitized batch runs before SanitizeBlindStage clears StageIndex and
// ReviewEnabled (WP-2521).
func ComputeActionHint(runs []StageRun, visible StageRun) string {
	if visible.State == StateFailed {
		if idx := stageRunIndex(runs, visible); idx >= 0 {
			if RequiresPersonOnFailure(runs, idx) {
				return ActionHintPersonStop
			}
		} else if visible.StageID == "ship" || IsPersonStageFailure(visible) {
			return ActionHintPersonStop
		}
		return ActionHintShipReview
	}
	if visible.State != StateWorking && visible.State != StateRevising {
		return ""
	}
	hasFallback := false
	for _, r := range runs {
		if r.State == StateFallback {
			hasFallback = true
			break
		}
	}
	lastIdx := len(runs) - 1
	isFinalShip := (visible.StageID == "ship" || (lastIdx >= 0 && visible.StageIndex == lastIdx)) && !visible.ReviewEnabled
	if isFinalShip {
		if hasFallback {
			return ActionHintShipReview
		}
		return ActionHintShip
	}
	return ActionHintStageDone
}

func stageDoneCommand(r StageRun, issueKey string) string {
	switch {
	case r.NonDiffReview:
		return fmt.Sprintf(`wp stage done %s --plan FILE -m "summary"`, issueKey)
	case r.AllowRedTests:
		return fmt.Sprintf(`wp stage done %s --red-tests -m "summary"`, issueKey)
	default:
		return fmt.Sprintf(`wp stage done %s -m "summary"`, issueKey)
	}
}

func isFinalShipStage(r StageRun, totalStages int) bool {
	switch r.ActionHint {
	case ActionHintShip, ActionHintShipReview:
		return true
	case ActionHintStageDone:
		return false
	}
	if r.StageID == "ship" && !r.ReviewEnabled {
		return true
	}
	// Blind single-stage views from older servers without ActionHint have
	// StageIndex zeroed and ReviewEnabled cleared by SanitizeBlindStage, so
	// only match StageIndex == last when either non-blind or an unsanitized
	// multi-stage batch (e.g. a direct human viewing a blind workflow).
	if (!r.Blind || totalStages > 1) && totalStages > 0 && r.StageIndex == totalStages-1 && !r.ReviewEnabled {
		return true
	}
	return false
}

const (
	// PersonReviewerDefault and PersonReviewerPrefix encode direct-human stage
	// verdicts in ReflexionEntry.Model so both writers and gate checks share
	// one format.
	PersonReviewerDefault = "person"
	PersonReviewerPrefix  = "person:"
)

// PersonReviewer formats the ReflexionEntry.Model label for a direct human.
func PersonReviewer(username string) string {
	if username != "" {
		return PersonReviewerPrefix + username
	}
	return PersonReviewerDefault
}

// IsPersonStageFailure reports whether r was explicitly failed by a direct
// human verdict (`wp stage settle` with findings) rather than an automated
// review/arbiter stop.
func IsPersonStageFailure(r StageRun) bool {
	if r.State != StateFailed {
		return false
	}
	for i := len(r.Reflexion) - 1; i >= 0; i-- {
		e := r.Reflexion[i]
		if e.Kind == "" && (e.Model == PersonReviewerDefault || strings.HasPrefix(e.Model, PersonReviewerPrefix)) {
			return true
		}
		if e.Kind == "" || e.Kind == "arbiter" {
			break
		}
	}
	return false
}

// IsFinalStage reports whether the stage at index idx in runs is a final stage
// (either explicitly named "ship" or the last stage in the batch).
func IsFinalStage(runs []StageRun, idx int) bool {
	if idx < 0 || idx >= len(runs) {
		return false
	}
	return runs[idx].StageID == "ship" || idx == len(runs)-1
}

// RequiresPersonOnFailure reports whether the failed stage at index idx in
// runs must stay human-gated (either an explicit direct-person rejection or a
// failed final stage).
func RequiresPersonOnFailure(runs []StageRun, idx int) bool {
	if idx < 0 || idx >= len(runs) {
		return false
	}
	return IsFinalStage(runs, idx) || IsPersonStageFailure(runs[idx])
}

// EvaluateShipGate returns a refusal message when runs block `wp ship` or
// `wp done`, or "" when shipping is permitted (WP-2076, WP-2353, WP-2521).
// A skipped terminal stage without any active, failed, or pending stage never
// blocks shipping. When blindCaller is false (e.g. a direct human), person-
// actionable recovery commands are shown even for blind stages.
func EvaluateShipGate(runs []StageRun, issueKey string, blindCaller bool) string {
	if len(runs) == 0 {
		return ""
	}
	lastIdx := len(runs) - 1
	var pending *StageRun
	for i := range runs {
		r := runs[i]
		switch r.State {
		case StateWorking, StateRevising:
			// Allow shipping only on the final stage when stage review is disabled (2507.12).
			if (r.StageID == "ship" || r.StageIndex == lastIdx) && !r.ReviewEnabled {
				return ""
			}
			cmd := stageDoneCommand(r, issueKey)
			if r.Blind && blindCaller {
				return fmt.Sprintf("Cannot ship %s yet: complete deliverable %q and run `%s` first.", issueKey, r.StageName, cmd)
			}
			return fmt.Sprintf("Cannot ship %s yet: active structured stage %q (%s) must be completed with `%s` first.", issueKey, r.StageName, r.State, cmd)
		case StateReviewing:
			if r.Blind && blindCaller {
				return fmt.Sprintf("Cannot ship %s yet: deliverable %q is still processing. End your turn and wait (check `wp stage status %s`).", issueKey, r.StageName, issueKey)
			}
			return fmt.Sprintf("Cannot ship %s yet: independent adversarial review for stage %q is still running (round %d/%d). Wait for the review to settle or have a person run `wp stage settle %s`.", issueKey, r.StageName, r.ReviewRound, r.MaxRounds, issueKey)
		case StateFailed:
			if r.Blind && blindCaller {
				if RequiresPersonOnFailure(runs, i) {
					return fmt.Sprintf("Cannot ship %s: deliverable %q was not accepted and the workflow is stopped. Run `wp stage status %s`; if human direction is needed, use `wp request ask` with concrete options (ship branch, revise approach, or drop) and include branch and test status.", issueKey, r.StageName, issueKey)
				}
				return fmt.Sprintf("Cannot ship %s yet: deliverable %q stopped with unresolved review findings. Resolve any open findings, verify tests pass, and ship via `wp ship --review %s -m \"what you did\" --summary \"your reply\"`.", issueKey, r.StageName, issueKey)
			}
			return fmt.Sprintf("Cannot ship %s: structured stage %q failed adversarial review (%s). A person must review or abort the workflow (`wp stage abort %s -m \"reason\"`) or restart (`wp stage start %s`).", issueKey, r.StageName, kernel.FirstNonEmpty(r.LastSummary, "max rounds reached"), issueKey, issueKey)
		case StatePending:
			if pending == nil {
				p := r
				pending = &p
			}
		}
	}
	if pending != nil {
		if pending.Blind && blindCaller {
			return fmt.Sprintf("Cannot ship %s yet: structured workflow still has unfinished stages (check `wp stage status %s`).", issueKey, issueKey)
		}
		return fmt.Sprintf("Cannot ship %s yet: structured stage %q is still pending (check `wp stage status %s`).", issueKey, pending.StageName, issueKey)
	}
	return ""
}

// FinishStageRefusal returns exact state-specific recovery guidance when
// `wp stage done` is called with no stage currently in working or revising
// state (WP-2521).
func FinishStageRefusal(runs []StageRun, issueKey string, blindCaller bool) string {
	if len(runs) == 0 {
		return fmt.Sprintf("issue %s has no active structured workflow; start one with `wp stage start %s` or ship directly with `wp ship %s`", issueKey, issueKey, issueKey)
	}
	for _, r := range runs {
		if r.State == StateReviewing {
			if r.Blind && blindCaller {
				return fmt.Sprintf("issue %s deliverable %q is still processing; end your turn and wait (check `wp stage status %s`)", issueKey, r.StageName, issueKey)
			}
			return fmt.Sprintf("issue %s stage %q is currently awaiting review (round %d/%d); wait for it to settle or have a person run `wp stage settle %s`", issueKey, r.StageName, r.ReviewRound, r.MaxRounds, issueKey)
		}
	}
	for i, r := range runs {
		if r.State == StateFailed {
			if r.Blind && blindCaller {
				if RequiresPersonOnFailure(runs, i) {
					return fmt.Sprintf("issue %s deliverable %q was not accepted and the workflow is stopped; run `wp stage status %s` and, if human direction is needed, use `wp request ask` with concrete options (ship branch, revise approach, or drop) and branch/test status", issueKey, r.StageName, issueKey)
				}
				return fmt.Sprintf("issue %s deliverable %q stopped; resolve any open review findings, finish verification, and ship via `wp ship --review %s -m \"what you did\" --summary \"your reply\"`", issueKey, r.StageName, issueKey)
			}
			return fmt.Sprintf("issue %s stage %q failed (%s); a person must abort (`wp stage abort %s -m \"reason\"`) or restart (`wp stage start %s`)", issueKey, r.StageName, kernel.FirstNonEmpty(r.LastSummary, "max rounds reached"), issueKey, issueKey)
		}
	}
	if isFallbackShipped(runs) {
		return fmt.Sprintf("issue %s structured stages are already complete", issueKey)
	}
	for _, r := range runs {
		if r.State == StateFallback {
			return fmt.Sprintf("issue %s has no active deliverable stage remaining; complete verification and ship via `wp ship --review %s -m \"what you did\" --summary \"your reply\"`", issueKey, issueKey)
		}
	}
	for _, r := range runs {
		if r.State == StatePending {
			if r.Blind && blindCaller {
				return fmt.Sprintf("issue %s has no active stage waiting for completion (unfinished stage pending); check `wp stage status %s`", issueKey, issueKey)
			}
			return fmt.Sprintf("issue %s stage %q is pending with no active stage; check `wp stage status %s` or have a person abort (`wp stage abort %s`)", issueKey, r.StageName, issueKey, issueKey)
		}
	}
	for _, r := range runs {
		if r.State == StateAborted {
			return fmt.Sprintf("issue %s structured workflow was aborted; ship directly with `wp ship %s` or start a new workflow with `wp stage start %s`", issueKey, issueKey, issueKey)
		}
	}
	return fmt.Sprintf("issue %s structured stages are already complete; ship via `wp ship %s -m \"what you did\" --summary \"your reply\"`", issueKey, issueKey)
}

// StatusGuidance returns a single actionable Next-step line for `wp stage status`
// based on the visible stages, preserving blind-stage privacy and avoiding
// generic unblock asks (WP-2521).
func StatusGuidance(runs []StageRun, issueKey string) string {
	if len(runs) == 0 {
		return ""
	}
	hasFallback := false
	for _, r := range runs {
		if r.State == StateFallback {
			hasFallback = true
			break
		}
	}
	for _, r := range runs {
		if r.State == StateWorking || r.State == StateRevising {
			if isFinalShipStage(r, len(runs)) {
				if hasFallback || r.ActionHint == ActionHintShipReview {
					return fmt.Sprintf(`Next: run `+"`"+`wp ship --review %s -m "what you did" --summary "your reply"`+"`"+` (pre-PR review required).`, issueKey)
				}
				return fmt.Sprintf(`Next: verify checks and run `+"`"+`wp ship %s -m "what you did" --summary "your reply"`+"`"+`.`, issueKey)
			}
			if r.State == StateRevising {
				if r.AuditID != nil && *r.AuditID > 0 {
					return fmt.Sprintf("Next: review findings with `wp audit show %d`, revise %q, and run `%s`.", *r.AuditID, r.StageName, stageDoneCommand(r, issueKey))
				}
				if hasDeliverableReflexion(r.Reflexion) {
					return fmt.Sprintf("Next: address the revision feedback for %q and run `%s`.", r.StageName, stageDoneCommand(r, issueKey))
				}
			}
			return fmt.Sprintf("Next: complete %q and run `%s`.", r.StageName, stageDoneCommand(r, issueKey))
		}
	}
	for _, r := range runs {
		if r.State == StateReviewing {
			if r.Blind {
				return "Next: end your turn and wait for processing to finish."
			}
			return fmt.Sprintf("Next: wait for review audit to finish, or a person may settle it with `wp stage settle %s`.", issueKey)
		}
	}
	for i, r := range runs {
		if r.State == StateFailed {
			// A hint on a blind stage marks an agent's sanitized view (where runs
			// may be a single-stage slice, so ActionHint carries the server's
			// full-batch final-stage decision); a direct person gets unsanitized
			// runs, can't recover by shipping, and is shown their own commands below.
			if r.Blind && r.ActionHint != "" {
				if r.ActionHint == ActionHintPersonStop || r.StageID == "ship" || IsPersonStageFailure(r) {
					return fmt.Sprintf("Next: deliverable %q stopped; if human direction is needed, use `wp request ask` with concrete options (ship branch, revise approach, or drop) and include branch and test status.", r.StageName)
				}
				return fmt.Sprintf(`Next: deliverable %q stopped; resolve any open review findings, finish verification, and ship via `+"`"+`wp ship --review %s -m "what you did" --summary "your reply"`+"`"+` (pre-PR review required).`, r.StageName, issueKey)
			}
			if RequiresPersonOnFailure(runs, i) {
				return fmt.Sprintf("Next: a person may abort with `wp stage abort %s -m \"reason\"` or restart with `wp stage start %s`.", issueKey, issueKey)
			}
			return fmt.Sprintf("Next: a person may abort with `wp stage abort %s -m \"reason\"` or restart with `wp stage start %s`, or an agent can resolve open findings and ship via `wp ship --review %s`.", issueKey, issueKey, issueKey)
		}
	}
	if isFallbackShipped(runs) {
		return "Next: all structured stages are complete."
	}
	if hasFallback {
		return fmt.Sprintf(`Next: complete verification and ship via `+"`"+`wp ship --review %s -m "what you did" --summary "your reply"`+"`"+`.`, issueKey)
	}
	for _, r := range runs {
		if r.State == StatePending {
			if r.Blind {
				return "Next: unfinished stages remain; wait for the active stage or contact a person if stalled."
			}
			return fmt.Sprintf("Next: stage %q is pending with no active stage; a person may abort (`wp stage abort %s`) or restart (`wp stage start %s`).", r.StageName, issueKey, issueKey)
		}
	}
	for _, r := range runs {
		if r.State == StateAborted {
			return fmt.Sprintf("Next: workflow was aborted; ship directly with `wp ship %s` or start a new workflow with `wp stage start %s`.", issueKey, issueKey)
		}
	}
	allDone := true
	for _, r := range runs {
		if r.State != StateDone {
			allDone = false
			break
		}
	}
	if allDone && len(runs) > 0 && isFinalShipStage(runs[len(runs)-1], len(runs)) {
		return "Next: all structured stages are complete."
	}
	return fmt.Sprintf(`Next: no blocking stages remain; ship via `+"`"+`wp ship %s -m "what you did" --summary "your reply"`+"`"+`.`, issueKey)
}
