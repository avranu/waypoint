// Package proverlap implements proactive pull-request overlap/conflict
// detection, goal-aware reconciliation context rendering, and structured
// architectural decision parsing/validation (WP-2565).
package proverlap

import (
	"encoding/json"
	"time"
)

// Overlap reconciliation lifecycle statuses.
const (
	StatusDetected    = "detected"
	StatusQueued      = "queued"
	StatusRunning     = "running"
	StatusApplying    = "applying"
	StatusReconciled  = "reconciled"
	StatusResolved    = "resolved"
	StatusNeedsPerson = "needs_person"
	StatusFailed      = "failed"
	StatusDismissed   = "dismissed"
)

// Stages of the reconciliation pipeline.
const (
	StageAssess       = "assess"
	StageApply        = "apply"
	StageRetarget     = "retarget"
	StageHeldRetarget = "retarget_held"
)

// Overlap severity levels.
const (
	SeverityLow    = "low"
	SeverityMedium = "medium"
	SeverityHigh   = "high"
)

// Detection reason codes explaining why two PRs were flagged as overlapping.
const (
	ReasonExplicitRelation = "explicit_relation_unstacked"
	ReasonHunkConflict     = "hunk_conflict"
	ReasonFileOverlap      = "file_overlap"
	ReasonForgeConflict    = "forge_conflict"
	ReasonRelatesOverlap   = "relates_with_file_overlap"
)

// Architectural reconciliation actions decided by the reconciliation agent.
const (
	ActionStack        = "stack"
	ActionConsolidate  = "consolidate"
	ActionKeepSeparate = "keep_separate"
	ActionEscalate     = "escalate"
)

// PromptMode controls whether the reconciliation prompt asks the agent to both
// assess & apply on the checked-out branch, or execute a previously decided
// architectural plan on a specific branch.
type PromptMode string

const (
	ModeAssessAndApply PromptMode = "assess_and_apply"
	ModeExecutePlan    PromptMode = "execute_plan"
)

// PRSummary carries the pull-request fields needed for overlap detection,
// stack ordering, and prompt context rendering.
type PRSummary struct {
	ID          int64      `json:"id"`
	Repo        string     `json:"repo"`
	Number      int        `json:"number"`
	Title       string     `json:"title"`
	State       string     `json:"state"` // open, draft
	BaseRef     string     `json:"base_ref"`
	HeadRef     string     `json:"head_ref"`
	HeadSHA     string     `json:"head_sha"`
	URL         string     `json:"url,omitempty"`
	Author      string     `json:"author,omitempty"`
	Agent       string     `json:"agent,omitempty"`
	CIState     string     `json:"ci_state,omitempty"`
	GateState   string     `json:"gate_state,omitempty"`
	Mergeable   *bool      `json:"mergeable,omitempty"`
	OpenedAt    *time.Time `json:"opened_at,omitempty"`
	Files       []string   `json:"files,omitempty"`
	Description string     `json:"description,omitempty"`
}

// IssueContext carries a linked issue's original task prompt/description and
// human prompt provenance for automatic context injection into reconciliation.
type IssueContext struct {
	ID            int64  `json:"id"`
	Key           string `json:"key"`
	Type          string `json:"type,omitempty"`
	Status        string `json:"status,omitempty"`
	Title         string `json:"title"`
	Description   string `json:"description,omitempty"`
	Intent        string `json:"intent,omitempty"`
	HumanPrompt   string `json:"human_prompt,omitempty"`
	Outside       bool   `json:"outside,omitempty"`
	GoalID        int64  `json:"goal_id,omitempty"`
	GoalTitle     string `json:"goal_title,omitempty"`
	GoalGrounding string `json:"goal_grounding,omitempty"`
}

// GoalContext carries full project goal text (and parent hierarchy) so the
// reconciliation agent can judge which implementation best serves long-term goals.
type GoalContext struct {
	ID           int64    `json:"id"`
	Code         string   `json:"code,omitempty"`
	Title        string   `json:"title"`
	Body         string   `json:"body,omitempty"`
	ProjectKey   string   `json:"project_key,omitempty"`
	LinkedIssues []string `json:"linked_issues,omitempty"`
	ParentChain  []string `json:"parent_chain,omitempty"`
}

// DecisionContext carries an approved architectural decision (ADR) linked to
// either PR's tasks.
type DecisionContext struct {
	ID    int64  `json:"id"`
	Code  string `json:"code"`
	Title string `json:"title"`
	Body  string `json:"body,omitempty"`
}

// RelationSignal describes an issue relation between a task on PR A and a task
// on PR B.
type RelationSignal struct {
	Kind        string `json:"kind"` // blocks, follows, parent, duplicates, supersedes, relates
	Subkind     string `json:"subkind,omitempty"`
	SourcePRID  int64  `json:"source_pr_id"`
	TargetPRID  int64  `json:"target_pr_id"`
	SourceIssue string `json:"source_issue"`
	TargetIssue string `json:"target_issue"`
	Summary     string `json:"summary"`
}

// HunkConflict records overlapping or adjacent modified line ranges in one file
// across two PR diffs.
type HunkConflict struct {
	Path    string `json:"path"`
	RangeA  string `json:"range_a"`
	RangeB  string `json:"range_b"`
	Overlap bool   `json:"overlap"`
}

// OverlapSignal is the deterministic result of comparing two open/draft PRs.
type OverlapSignal struct {
	Severity           string           `json:"severity"`
	Reasons            []string         `json:"reasons"`
	SharedFiles        []string         `json:"shared_files,omitempty"`
	ConflictFiles      []string         `json:"conflict_files,omitempty"`
	HunkConflicts      []HunkConflict   `json:"hunk_conflicts,omitempty"`
	Relations          []RelationSignal `json:"relations,omitempty"`
	SuggestedParentID  int64            `json:"suggested_parent_id,omitempty"`
	SuggestedChildID   int64            `json:"suggested_child_id,omitempty"`
	SuggestedOrderNote string           `json:"suggested_order_note,omitempty"`
}

// ReconcileContext holds all context automatically injected into the
// goal-aware architectural reconciliation agent prompt.
type ReconcileContext struct {
	Repo             string             `json:"repo"`
	BaseRef          string             `json:"base_ref"`
	PRA              PRSummary          `json:"pr_a"`
	PRB              PRSummary          `json:"pr_b"`
	IssuesA          []IssueContext     `json:"issues_a,omitempty"`
	IssuesB          []IssueContext     `json:"issues_b,omitempty"`
	Goals            []GoalContext      `json:"goals,omitempty"`
	Decisions        []DecisionContext  `json:"decisions,omitempty"`
	Signal           OverlapSignal      `json:"signal"`
	CheckedOutPR     int                `json:"checked_out_pr"`
	CheckedOutBranch string             `json:"checked_out_branch"`
	OtherPR          int                `json:"other_pr"`
	OtherBranch      string             `json:"other_branch"`
	DiffA            string             `json:"diff_a,omitempty"`
	DiffB            string             `json:"diff_b,omitempty"`
	PriorDecision    *ReconcileDecision `json:"prior_decision,omitempty"`
}

// ReconcileDecision is the structured JSON decision returned by the
// goal-aware architectural reconciliation agent.
type ReconcileDecision struct {
	Action              string `json:"action"`
	ParentPRNumber      int    `json:"parent_pr_number"`
	ChildPRNumber       int    `json:"child_pr_number"`
	KeepPRNumber        int    `json:"keep_pr_number"`
	ClosePRNumber       int    `json:"close_pr_number"`
	GoalAlignment       string `json:"goal_alignment"`
	ArchitecturePlan    string `json:"architecture_plan"`
	Summary             string `json:"summary"`
	ImplementedOnBranch string `json:"implemented_on_branch"`
	ConflictsResolved   bool   `json:"conflicts_resolved"`
	NeedsHumanReason    string `json:"needs_human_reason"`
}

// Record is the public view of a persisted PR overlap and reconciliation record.
type Record struct {
	ID                  int64              `json:"id"`
	ForgeID             int64              `json:"forge_id"`
	Repo                string             `json:"repo"`
	BaseRef             string             `json:"base_ref"`
	LowPRID             int64              `json:"low_pr_id"`
	HighPRID            int64              `json:"high_pr_id"`
	LowPRNumber         int                `json:"low_pr_number,omitempty"`
	HighPRNumber        int                `json:"high_pr_number,omitempty"`
	LowHeadSHA          string             `json:"low_head_sha"`
	HighHeadSHA         string             `json:"high_head_sha"`
	Status              string             `json:"status"`
	Stage               string             `json:"stage"`
	Severity            string             `json:"severity"`
	Reasons             []string           `json:"reasons"`
	SharedFiles         []string           `json:"shared_files,omitempty"`
	ConflictFiles       []string           `json:"conflict_files,omitempty"`
	Relations           []RelationSignal   `json:"relations,omitempty"`
	SuggestedParentPRID int64              `json:"suggested_parent_pr_id,omitempty"`
	TargetPRID          int64              `json:"target_pr_id,omitempty"`
	RunnerJobID         int64              `json:"runner_job_id,omitempty"`
	Action              string             `json:"action,omitempty"`
	ParentPRID          int64              `json:"parent_pr_id,omitempty"`
	ChildPRID           int64              `json:"child_pr_id,omitempty"`
	KeepPRID            int64              `json:"keep_pr_id,omitempty"`
	ClosePRID           int64              `json:"close_pr_id,omitempty"`
	Decision            *ReconcileDecision `json:"decision,omitempty"`
	ContextSummary      string             `json:"context_summary,omitempty"`
	OutcomeNote         string             `json:"outcome_note,omitempty"`
	RequestID           int64              `json:"request_id,omitempty"`
	Attempts            int                `json:"attempts"`
	DeferCount          int                `json:"defer_count,omitempty"`
	NextRetryAt         *time.Time         `json:"next_retry_at,omitempty"`
	StageStartedAt      time.Time          `json:"stage_started_at,omitempty"`
	CreatedAt           time.Time          `json:"created_at"`
	UpdatedAt           time.Time          `json:"updated_at"`
	ResolvedAt          *time.Time         `json:"resolved_at,omitempty"`
}

// IsActive reports whether a reconciliation job is currently queued or running.
func IsActive(status string) bool {
	return status == StatusQueued || status == StatusRunning || status == StatusApplying
}

// IsRoutineHold reports a Stage-1 hold nobody was asked about: not finished,
// escalated or at Stage 2. An agent may clear one that has no conflict files.
func IsRoutineHold(r *Record) bool {
	switch r.Status {
	case StatusDetected, StatusQueued, StatusRunning:
		return r.Stage == StageAssess && r.RequestID == 0
	default:
		return false
	}
}

// IsTerminal reports whether an overlap record has reached a final state for
// its current head pair.
func IsTerminal(status string) bool {
	switch status {
	case StatusReconciled, StatusResolved, StatusDismissed, StatusNeedsPerson, StatusFailed:
		return true
	default:
		return false
	}
}

// RawDecision returns a marshaled JSON string for persistence.
func RawDecision(d *ReconcileDecision) string {
	if d == nil {
		return ""
	}
	b, err := json.Marshal(d)
	if err != nil {
		return ""
	}
	return string(b)
}
