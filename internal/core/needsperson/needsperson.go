// Package needsperson defines the structured taxonomy, classification, and
// metadata for needs_person holds so recurring automation gaps can be surfaced
// distinctly from genuine human approvals, safety gates, and design decisions
// (WP-2734).
package needsperson

import "strings"

// Categories distinguish genuine human/safety/design gates from mechanical or
// pipeline fallbacks that highlight automation gaps.
const (
	CategoryHumanGate     = "human_gate"
	CategoryAutomationGap = "automation_gap"
)

// Canonical reason_kind values recorded when a babysit enters needs_person.
const (
	// Genuine human approval, safety, or design gates.
	ReasonOutsidePR              = "outside_pr"
	ReasonReviewComment          = "review_comment_needs_person"
	ReasonChangesRequested       = "changes_requested"
	ReasonProtectedFilesApproval = "protected_files_approval"
	ReasonProtectedFilesHandoff  = "protected_files_handoff"
	ReasonGoalDriftStop          = "goal_drift_stop"
	ReasonArmedDraft             = "armed_draft"
	ReasonParkedQuestion         = "parked_question"
	ReasonParkedWaitsOnRequest   = "parked_waits_on_request"
	ReasonStackParentClosed      = "stack_parent_closed"
	ReasonInvalidJobInput        = "invalid_job_input"
	ReasonAuditVerifyDisputed    = "audit_verify_disputed"

	// Automation-gap / mechanical / infrastructure fallback signals.
	ReasonAuditUnverifiedFix      = "audit_unverified_fix"
	ReasonAuditVerifyOutage       = "audit_verify_outage"
	ReasonAuditOpenFindings       = "audit_open_findings"
	ReasonAuditFootprint          = "audit_footprint"
	ReasonReviewGate              = "review_gate"
	ReasonCIFullRunStalled        = "ci_full_run_stalled"
	ReasonCINoRun                 = "ci_no_run"
	ReasonCICancelledChecks       = "ci_cancelled_checks"
	ReasonRunnerUnavailable       = "runner_unavailable_recoverable"
	ReasonSessionHandover         = "session_handover"
	ReasonSessionHandoverStranded = "session_handover_stranded"
	ReasonMergeRefused            = "merge_refused"
	ReasonProtectedFilesReqFailed = "protected_files_request_failed"
	ReasonParkedNoRound           = "parked_no_round"
	ReasonUnknown                 = "unknown"
)

// Canonical trigger_site values identifying the code path that set needs_person.
const (
	SiteBabysitMarkInvalidJob     = "babysit.markInvalidJob"
	SiteBabysitOutsidePR          = "babysit.outsidePR"
	SiteBabysitParkedRepair       = "babysit.parkedRepair"
	SiteBabysitFullRunStalled     = "babysit.fullRunStalled"
	SiteBabysitPersonComments     = "babysit.personComments"
	SiteBabysitMergeRefused       = "babysit.mergeRefused"
	SiteBabysitPersonal           = "babysit.personal"
	SiteBabysitStrandedSession    = "babysit.strandedSession"
	SiteBabysitRoundHandover      = "babysit.roundHandover"
	SiteBabysitWaitForCancelled   = "babysit.waitForCancelled"
	SiteParkNoRound               = "babysit_assess.parkBabysit.noRound"
	SiteParkWaitsOn               = "babysit_assess.parkBabysit.waitsOn"
	SiteParkQuestion              = "babysit_assess.parkBabysit.question"
	SiteProtectedHandoff          = "babysit_protected.protectedHandoff"
	SiteHeldWaitUnasked           = "babysit_held.heldWait.unasked"
	SiteHeldWaitAsked             = "babysit_held.heldWait.asked"
	SiteWatchdogCheckMissingCIRun = "babysit_watchdog.checkMissingCIRun"
	SiteBabysitSetState           = "babysit.setState"
)

// Meta describes why and where a transition to needs_person occurred.
type Meta struct {
	ReasonKind  string `json:"reason_kind,omitempty"`
	TriggerSite string `json:"trigger_site,omitempty"`
	Category    string `json:"category,omitempty"`
	PRID        int64  `json:"pr_id,omitempty"`
	IssueID     int64  `json:"issue_id,omitempty"`
}

// CategoryFor returns CategoryHumanGate or CategoryAutomationGap for a
// canonical reasonKind. Unknown or empty values default to CategoryAutomationGap
// so uncategorized holds are surfaced as signals to inspect.
func CategoryFor(reasonKind string) string {
	switch strings.TrimSpace(reasonKind) {
	case ReasonOutsidePR,
		ReasonReviewComment,
		ReasonChangesRequested,
		ReasonProtectedFilesApproval,
		ReasonProtectedFilesHandoff,
		ReasonGoalDriftStop,
		ReasonArmedDraft,
		ReasonParkedQuestion,
		ReasonParkedWaitsOnRequest,
		ReasonStackParentClosed,
		ReasonInvalidJobInput,
		ReasonAuditVerifyDisputed:
		return CategoryHumanGate
	default:
		return CategoryAutomationGap
	}
}

// ClassifyBabysitWait derives a best-effort (reasonKind, category) pair from a
// babysit wait string when structured metadata was not recorded (e.g. legacy
// rows written before migration 0402).
func ClassifyBabysitWait(wait string) (reasonKind, category string) {
	w := strings.TrimSpace(wait)
	switch {
	case strings.HasPrefix(w, "from outside;"):
		reasonKind = ReasonOutsidePR
	case strings.HasPrefix(w, "waiting for a person: can't start a runner job: "):
		reasonKind = ReasonInvalidJobInput
	case strings.Contains(w, " review comment") && strings.Contains(w, " for a person: "):
		reasonKind = ReasonReviewComment
	case strings.HasSuffix(w, " asked for changes"):
		reasonKind = ReasonChangesRequested
	case strings.Contains(w, "change to protected files (") && strings.Contains(w, "couldn't be filed yet"):
		reasonKind = ReasonProtectedFilesReqFailed
	case strings.Contains(w, "change to protected files (") && strings.Contains(w, "waits for your approval"):
		reasonKind = ReasonProtectedFilesApproval
	case strings.Contains(w, "changes protected files ("):
		reasonKind = ReasonProtectedFilesHandoff
	case strings.HasPrefix(w, "a person said to stop this:"):
		reasonKind = ReasonGoalDriftStop
	case strings.HasPrefix(w, "stacked on a pull request closed without merging"):
		reasonKind = ReasonStackParentClosed
	case w == "still a draft" || strings.HasPrefix(w, "still a draft") || strings.HasPrefix(w, "it is a draft"):
		reasonKind = ReasonArmedDraft
	case (strings.HasPrefix(w, "waiting for a person's answer: ") || strings.HasPrefix(w, "asked a person: ")) && strings.HasSuffix(w, ", asked already"):
		reasonKind = ReasonParkedWaitsOnRequest
	case strings.HasPrefix(w, "waiting for a person's answer: ") || strings.HasPrefix(w, "asked a person: "):
		reasonKind = ReasonParkedQuestion
	case strings.HasPrefix(w, "couldn't merge: "):
		reasonKind = ReasonMergeRefused
	case strings.HasPrefix(w, "no CI run started on "):
		reasonKind = ReasonCINoRun
	case strings.HasPrefix(w, "every failed check was cancelled ("):
		reasonKind = ReasonCICancelledChecks
	case strings.HasPrefix(w, "full run hasn't finished"):
		reasonKind = ReasonCIFullRunStalled
	case strings.HasPrefix(w, "review gate: "):
		reasonKind = ReasonReviewGate
	case strings.HasPrefix(w, "audit #") && strings.Contains(w, "a footprint check"):
		reasonKind = ReasonAuditFootprint
	case strings.HasPrefix(w, "audit #") && strings.Contains(w, "marked fixed by an agent without a verifying follow-up audit"):
		switch {
		case strings.Contains(w, "rejected by an agent without confirmation"):
			reasonKind = ReasonAuditVerifyDisputed
		case strings.Contains(w, "Waypoint retries it automatically") || strings.Contains(w, "ran out of model quota") || strings.Contains(w, "found no model or runner available"):
			reasonKind = ReasonAuditVerifyOutage
		default:
			reasonKind = ReasonAuditUnverifiedFix
		}
	case strings.HasPrefix(w, "audit #"):
		reasonKind = ReasonAuditOpenFindings
	case strings.Contains(w, " needs a person (no live session): "):
		reasonKind = ReasonSessionHandoverStranded
	case strings.Contains(w, " handed over: "):
		reasonKind = ReasonSessionHandover
	default:
		reasonKind = ReasonUnknown
	}
	return reasonKind, CategoryFor(reasonKind)
}
