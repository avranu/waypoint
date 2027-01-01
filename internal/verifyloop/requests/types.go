// Package requests implements the Waypoint request-inbox triage adapter for
// verifyloop (WP-3100, WP-3126).
package requests

import "git.jmann.me/claude/waypoint/internal/verifyloop"

const (
	BucketDeterministicDismiss = "deterministic_dismiss"
	BucketVerifiedDismiss      = "verified_dismiss"
	BucketPendingCrossVerify   = "pending_cross_verify"
	BucketNeedsHumanRewrite    = "needs_human_rewrite"
	BucketAgentCanHandle       = "agent_can_handle"
	BucketKeepNeedsHuman       = "keep_needs_human"
	BucketEscalated            = "escalated"
	BucketAppliedDismiss       = "applied_dismiss"
)

// AdapterBuckets lists adapter-specific buckets (excluding core pending/deferred/closed_external).
var AdapterBuckets = []string{
	BucketDeterministicDismiss,
	BucketVerifiedDismiss,
	BucketPendingCrossVerify,
	BucketNeedsHumanRewrite,
	BucketAgentCanHandle,
	BucketKeepNeedsHuman,
	BucketEscalated,
	BucketAppliedDismiss,
}

// AllBuckets lists every bucket used by the waypoint-requests adapter.
var AllBuckets = []string{
	verifyloop.BucketPending,
	verifyloop.BucketDeferred,
	verifyloop.BucketClosedExternal,
	BucketDeterministicDismiss,
	BucketVerifiedDismiss,
	BucketPendingCrossVerify,
	BucketNeedsHumanRewrite,
	BucketAgentCanHandle,
	BucketKeepNeedsHuman,
	BucketEscalated,
	BucketAppliedDismiss,
}

// Payload truncation limits used when normalizing request payloads.
const (
	MaxBodyChars          = 16000
	MaxListBodyChars      = 12000
	MaxDiffChars          = 4000
	MaxToolInputChars     = 4000
	MaxNoteChars          = 4000
	MaxCommandChars       = 4000
	MaxContentChars       = 4000
	MaxCellChars          = 4000
	MaxCellRunOutputChars = 4000
	MaxCellRuns           = 5
	MaxCells              = 10
	MaxFiles              = 10
)

var (
	Stage1Verdicts = []string{
		"propose_dismiss",
		"needs_human_rewrite",
		"agent_can_handle",
		"keep_needs_human",
		"unsure_keep",
	}
	DismissReasons = []string{
		"stale_merged_or_closed",
		"stale_origin_task_closed",
		"already_handled",
		"answered_by_precedent",
		"duplicate",
		"superseded",
		"conflicts_with_goals_or_intent",
		"regresses_or_conflicts_with_other_task",
		"unsafe_or_bad_idea",
		"low_value_noise",
	}
	SafetyAssessments = []string{
		"safe",
		"flagged_needs_guards",
		"unsafe_reject",
		"unknown",
	}
	Stage2Verdicts = []string{
		"APPROVE",
		"REJECT",
		"DOWNGRADE_TO_REWRITE",
		"ESCALATE",
	}
	Stage3Verdicts = []string{
		"APPROVE_DISMISS",
		"REJECT_KEEP",
		"REWRITE_FOR_HUMAN",
		"NEEDS_STRONGER_REVIEW",
	}
	staleDismissReasons = map[string]bool{
		"stale_merged_or_closed":   true,
		"stale_origin_task_closed": true,
	}
)
