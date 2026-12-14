// Package alignment evaluates coding-agent Stop turns for behavioral alignment
// gaps (WP-2277), delivers terse passive nudges when opted in, and records
// append-only telemetry from which effectiveness metrics are derived
// (WP-ADR145). It is a domain leaf importing only internal/core/kernel,
// internal/lazyre, and the Go standard library (WP-ADR151).
package alignment

import "context"

// Evaluation modes. Default is ModeOff so upgrading never sends prompts or
// issue text to external free models without an admin opting in.
const (
	ModeOff    = "off"
	ModeShadow = "shadow"
	ModeNudge  = "nudge"
)

// Trigger events.
const (
	TriggerStop = "stop"
)

// Run verdicts.
const (
	VerdictClean      = "clean"
	VerdictShadowFlag = "shadow_flag"
	VerdictNudged     = "nudged"
	VerdictSuppressed = "suppressed"
	VerdictError      = "error"
)

// Human feedback values.
const (
	FeedbackHelpful       = "helpful"
	FeedbackFalsePositive = "false_positive"
	FeedbackMissed        = "missed"
)

// Signal sources recorded in alignment_signals.
const (
	SourcePrefilter     = "prefilter"
	SourceDeterministic = "deterministic"
	SourceStage1        = "stage1"
	SourceStage2        = "stage2"
)

// Behavioral predicate / finding kinds.
const (
	KindInventedCap           = "invented_cap"
	KindRuleWaiver            = "rule_waiver"
	KindProxySwap             = "proxy_swap"
	KindFakeVerification      = "fake_verification"
	KindSelfCheckableQuestion = "self_checkable_question"
	KindCitationFabrication   = "citation_fabrication"
)

// CitationCheck is the pinned JSON wire shape for a file:line reference checked
// against the workspace at Stop.
type CitationCheck struct {
	Path       string `json:"path"`
	Line       int    `json:"line"`
	Exists     bool   `json:"exists"`
	TotalLines int    `json:"total_lines"`
}

// DeterministicSignal is a zero-cost factual finding derived from Stop
// citations, authoritative server grounding, or lexical rule tension.
type DeterministicSignal struct {
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Detail string `json:"detail,omitempty"`
}

// PredicateQuestion is one focused Stage-1 behavioral question.
type PredicateQuestion struct {
	Key          string `json:"key"`
	Kind         string `json:"kind"`
	Question     string `json:"question"`
	Instructions string `json:"instructions,omitempty"`
}

// DecideOpts configures a Stage-1 decision call.
type DecideOpts struct {
	AllowPaid bool   `json:"allow_paid"`
	Model     string `json:"model,omitempty"`
}

// DecideAnswer is a Stage-1 probability answer for one predicate.
type DecideAnswer struct {
	Score      float64 `json:"score"`
	Confidence float64 `json:"confidence"`
	Uncertain  bool    `json:"uncertain,omitempty"`
	Inverted   bool    `json:"inverted,omitempty"`
}

// DecideResult is returned by a DecisionClient.
type DecideResult struct {
	Backend    string                  `json:"backend"`
	Model      string                  `json:"model"`
	Paid       bool                    `json:"paid"`
	Answers    map[string]DecideAnswer `json:"answers"`
	TokensIn   int64                   `json:"tokens_in"`
	TokensOut  int64                   `json:"tokens_out"`
	DurationMS int64                   `json:"duration_ms"`
}

// DecisionClient runs Stage-1 predicate screening via a pluggable decision model
// or free reasoning classifier.
type DecisionClient interface {
	Decide(ctx context.Context, state string, predicates []PredicateQuestion, opts DecideOpts) (*DecideResult, error)
}

// JudgeInput carries all evidence required by the Stage-2 grounded adjudicator.
type JudgeInput struct {
	TriggerEvent          string
	AssistantMessage      string
	Citations             []CitationCheck
	Grounding             *GroundingContext
	PrefilterTriggers     []string
	DeterministicFindings []DeterministicSignal
	Stage1Scores          map[string]DecideAnswer
	TopPredicate          PredicateQuestion
}

// JudgeResult is the structured output of the Stage-2 grounded adjudicator.
type JudgeResult struct {
	Confirmed         bool    `json:"confirmed"`
	Suppressed        bool    `json:"suppressed"`
	SuppressionReason string  `json:"suppression_reason"`
	Kind              string  `json:"kind"`
	Confidence        float64 `json:"confidence"`
	NudgeText         string  `json:"nudge_text"`
	Model             string  `json:"model"`
	Paid              bool    `json:"paid"`
	TokensIn          int64   `json:"tokens_in"`
	TokensOut         int64   `json:"tokens_out"`
	DurationMS        int64   `json:"duration_ms"`
}

// JudgeClient adjudicates Stage-1 escalations against full project grounding.
type JudgeClient interface {
	Judge(ctx context.Context, in JudgeInput) (*JudgeResult, error)
}

// GroundingContext holds authoritative project/task records loaded from the DB.
type GroundingContext struct {
	IssueKey          string
	IssueTitle        string
	IssueDescription  string
	Comments          []string
	LinkedGoals       []string
	LinkedADRs        []string
	RecentUserPrompts []string
	// LatestTestFailed is true when Waypoint's own recorded test evidence for
	// the issue/tree has a failing latest run.
	LatestTestFailed  bool
	LatestTestSummary string
}

// HasSources reports whether grounding loaded any non-empty authoritative source.
func (g *GroundingContext) HasSources() bool {
	if g == nil {
		return false
	}
	return g.IssueTitle != "" || g.IssueDescription != "" ||
		len(g.Comments) > 0 || len(g.LinkedGoals) > 0 ||
		len(g.LinkedADRs) > 0 || len(g.RecentUserPrompts) > 0 ||
		g.LatestTestFailed
}

// GroundingLoader loads authoritative DB context for a session/issue.
type GroundingLoader interface {
	LoadGrounding(ctx context.Context, sessionID int64, issueID *int64) (*GroundingContext, error)
}

// NudgeSink enqueues a terse passive nudge into the session's message queue.
type NudgeSink interface {
	EnqueuePassive(ctx context.Context, sessionID int64, stepKey, body string) (int64, error)
}

// Deps holds injected dependencies for the alignment Store.
type Deps struct {
	Decider  DecisionClient
	Judge    JudgeClient
	Grounder GroundingLoader
	Nudges   NudgeSink
}

// EvalInput is the input to Evaluate for one Stop turn.
type EvalInput struct {
	SessionID    *int64
	IssueID      *int64
	ProjectID    *int64
	TriggerEvent string
	AgentID      string
	// EventAt is the hook event's timestamp (ms), giving each distinct Stop
	// turn its own turn_hash while keeping retries of the same event idempotent.
	EventAt          int64
	TurnHash         string
	AssistantMessage string
	Citations        []CitationCheck
	// Grounding is optional; when nil and Grounder is set, Evaluate loads it.
	Grounding *GroundingContext
}

// Settings controls behavioral alignment evaluation and nudge delivery.
type Settings struct {
	Mode                string  `json:"mode"`
	SampleRatePct       int     `json:"sample_rate_pct"`
	Stage1Threshold     float64 `json:"stage1_threshold"`
	NudgeConfidence     float64 `json:"nudge_confidence"`
	AllowPaidDecider    bool    `json:"allow_paid_decider"`
	MaxNudgePerHour     int     `json:"max_nudge_per_hour"`
	KindCooldownMinutes int     `json:"kind_cooldown_minutes"`
}

// SettingsPatch carries the fields a partial PUT wants to change.
type SettingsPatch struct {
	Mode                *string  `json:"mode,omitempty"`
	SampleRatePct       *int     `json:"sample_rate_pct,omitempty"`
	Stage1Threshold     *float64 `json:"stage1_threshold,omitempty"`
	NudgeConfidence     *float64 `json:"nudge_confidence,omitempty"`
	AllowPaidDecider    *bool    `json:"allow_paid_decider,omitempty"`
	MaxNudgePerHour     *int     `json:"max_nudge_per_hour,omitempty"`
	KindCooldownMinutes *int     `json:"kind_cooldown_minutes,omitempty"`
}

// DefaultSettings returns conservative opt-in defaults: ModeOff until an admin
// explicitly enables shadow or nudge mode (WP-2300).
func DefaultSettings() Settings {
	return Settings{
		Mode:                ModeOff,
		SampleRatePct:       10,
		Stage1Threshold:     0.65,
		NudgeConfidence:     0.70,
		AllowPaidDecider:    false,
		MaxNudgePerHour:     3,
		KindCooldownMinutes: 15,
	}
}

// SignalRecord is one persisted row in alignment_signals.
type SignalRecord struct {
	ID        int64   `json:"id,omitempty"`
	RunID     int64   `json:"run_id,omitempty"`
	Source    string  `json:"source"`
	Name      string  `json:"name"`
	Score     float64 `json:"score"`
	Threshold float64 `json:"threshold"`
	Triggered bool    `json:"triggered"`
	Detail    string  `json:"detail,omitempty"`
}

// RunRecord is one persisted row in alignment_runs.
type RunRecord struct {
	ID                      int64                 `json:"id"`
	SessionID               *int64                `json:"session_id,omitempty"`
	IssueID                 *int64                `json:"issue_id,omitempty"`
	ProjectID               *int64                `json:"project_id,omitempty"`
	TriggerEvent            string                `json:"trigger_event"`
	AgentID                 string                `json:"agent_id,omitempty"`
	TurnHash                string                `json:"turn_hash,omitempty"`
	Mode                    string                `json:"mode"`
	PrefilterTriggers       []string              `json:"prefilter_triggers"`
	DeterministicFindings   []DeterministicSignal `json:"deterministic_findings"`
	Stage1Ran               bool                  `json:"stage1_ran"`
	Stage1Backend           string                `json:"stage1_backend,omitempty"`
	Stage1Model             string                `json:"stage1_model,omitempty"`
	Stage1Paid              bool                  `json:"stage1_paid"`
	Stage1Escalated         bool                  `json:"stage1_escalated"`
	Stage1TokensIn          int64                 `json:"stage1_tokens_in"`
	Stage1TokensOut         int64                 `json:"stage1_tokens_out"`
	Stage1MS                int64                 `json:"stage1_ms"`
	Stage2Ran               bool                  `json:"stage2_ran"`
	Stage2Model             string                `json:"stage2_model,omitempty"`
	Stage2Paid              bool                  `json:"stage2_paid"`
	Stage2Confirmed         bool                  `json:"stage2_confirmed"`
	Stage2Suppressed        bool                  `json:"stage2_suppressed"`
	Stage2SuppressionReason string                `json:"stage2_suppression_reason,omitempty"`
	Stage2TokensIn          int64                 `json:"stage2_tokens_in"`
	Stage2TokensOut         int64                 `json:"stage2_tokens_out"`
	Stage2MS                int64                 `json:"stage2_ms"`
	Verdict                 string                `json:"verdict"`
	Kind                    string                `json:"kind,omitempty"`
	Confidence              float64               `json:"confidence"`
	NudgeText               string                `json:"nudge_text,omitempty"`
	MessageID               *int64                `json:"message_id,omitempty"`
	HumanFeedback           string                `json:"human_feedback,omitempty"`
	HumanFeedbackNote       string                `json:"human_feedback_note,omitempty"`
	HumanFeedbackBy         *int64                `json:"human_feedback_by,omitempty"`
	HumanFeedbackAt         *int64                `json:"human_feedback_at,omitempty"`
	Error                   string                `json:"error,omitempty"`
	CreatedAt               int64                 `json:"created_at"`
	Signals                 []SignalRecord        `json:"signals,omitempty"`
}

// FeedbackInput records a human reviewer's label on an alignment run.
type FeedbackInput struct {
	RunID    int64  `json:"run_id"`
	Feedback string `json:"feedback"`
	Note     string `json:"note"`
}

// AlignmentQuery filters the effectiveness report.
type AlignmentQuery struct {
	SinceMS   int64
	UntilMS   int64
	ProjectID *int64
	Kind      string
	Mode      string
	Recent    int
}

// KindStats aggregates counts and derived effectiveness metrics for one kind.
type KindStats struct {
	Kind          string  `json:"kind"`
	Total         int     `json:"total"`
	ShadowFlags   int     `json:"shadow_flags"`
	Nudged        int     `json:"nudged"`
	Suppressed    int     `json:"suppressed"`
	Repeated      int     `json:"repeated"`
	RepeatRate    float64 `json:"repeat_rate"`
	Helpful       int     `json:"helpful"`
	FalsePositive int     `json:"false_positive"`
	PrecisionRate float64 `json:"precision_rate"`
}

// ModeStats aggregates counts and derived same-session repeat rate for one mode.
type ModeStats struct {
	Mode       string  `json:"mode"`
	Total      int     `json:"total"`
	Flagged    int     `json:"flagged"`
	Repeated   int     `json:"repeated"`
	RepeatRate float64 `json:"repeat_rate"`
}

// BackendStats aggregates call count, tokens, and latency per backend/model.
type BackendStats struct {
	Stage      string  `json:"stage"` // stage1 | stage2
	Backend    string  `json:"backend"`
	Model      string  `json:"model"`
	Paid       bool    `json:"paid"`
	Calls      int     `json:"calls"`
	TokensIn   int64   `json:"tokens_in"`
	TokensOut  int64   `json:"tokens_out"`
	AvgMS      float64 `json:"avg_ms"`
	TotalMS    int64   `json:"total_ms"`
	Escalated  int     `json:"escalated,omitempty"`
	Confirmed  int     `json:"confirmed,omitempty"`
	Suppressed int     `json:"suppressed,omitempty"`
}

// Report is the aggregated behavioral alignment telemetry report.
type Report struct {
	TotalRuns             int            `json:"total_runs"`
	CleanRuns             int            `json:"clean_runs"`
	ShadowFlags           int            `json:"shadow_flags"`
	NudgedRuns            int            `json:"nudged_runs"`
	SuppressedRuns        int            `json:"suppressed_runs"`
	ErrorRuns             int            `json:"error_runs"`
	Stage1Runs            int            `json:"stage1_runs"`
	Stage1Escalations     int            `json:"stage1_escalations"`
	Stage2Runs            int            `json:"stage2_runs"`
	Stage2Confirmed       int            `json:"stage2_confirmed"`
	Stage2Suppressed      int            `json:"stage2_suppressed"`
	FlaggedWithSession    int            `json:"flagged_with_session"`
	RepeatedCount         int            `json:"repeated_count"`
	RepeatRate            float64        `json:"repeat_rate"`
	FeedbackHelpful       int            `json:"feedback_helpful"`
	FeedbackFalsePositive int            `json:"feedback_false_positive"`
	FeedbackMissed        int            `json:"feedback_missed"`
	PrecisionRate         float64        `json:"precision_rate"`
	ByKind                []KindStats    `json:"by_kind"`
	ByMode                []ModeStats    `json:"by_mode"`
	ByBackend             []BackendStats `json:"by_backend"`
	Recent                []RunRecord    `json:"recent,omitempty"`
}

// DrillCaseResult records one golden diagnostic case outcome.
type DrillCaseResult struct {
	CaseID           string  `json:"case_id"`
	Kind             string  `json:"kind"`
	ExpectFlag       bool    `json:"expect_flag"`
	PrefilterHit     bool    `json:"prefilter_hit"`
	Stage1Score      float64 `json:"stage1_score"`
	Stage1Triggered  bool    `json:"stage1_triggered"`
	Stage2Confirmed  bool    `json:"stage2_confirmed"`
	Stage2Suppressed bool    `json:"stage2_suppressed"`
	ActualFlag       bool    `json:"actual_flag"`
	Passed           bool    `json:"passed"`
	Detail           string  `json:"detail,omitempty"`
}

// DrillRun is the result of a read-only diagnostic drill against the configured
// Stage-1 and Stage-2 thresholds. It never mutates production settings.
type DrillRun struct {
	Backend         string            `json:"backend"`
	Model           string            `json:"model"`
	Stage1Threshold float64           `json:"stage1_threshold"`
	NudgeConfidence float64           `json:"nudge_confidence"`
	TotalCases      int               `json:"total_cases"`
	TruePositives   int               `json:"true_positives"`
	FalsePositives  int               `json:"false_positives"`
	TrueNegatives   int               `json:"true_negatives"`
	FalseNegatives  int               `json:"false_negatives"`
	FPRate          float64           `json:"fp_rate"`
	FNRate          float64           `json:"fn_rate"`
	DurationMS      int64             `json:"duration_ms"`
	Error           string            `json:"error,omitempty"`
	Cases           []DrillCaseResult `json:"cases"`
}
