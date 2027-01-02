// Package modelwatch provides observability into provider safety classifier
// blocks (including TOS/censorship/no-reason/false-positive classification and
// cross-checks against Waypoint's own safety classifier), post-block behavioral
// change tracking, model downgrade interception with zero-LLM deterministic
// takeover handoffs, and continuous cross-family free-model session auditing
// (WP-2694).
//
// Per WP-ADR151, this package is a domain leaf importing only
// internal/core/kernel, internal/core/strength, internal/core/requestsafety,
// internal/lazyre, and the Go standard library.
package modelwatch

import "time"

// Safety block categories distinguishing genuinely dangerous blocks from
// false positives, TOS/policy blocks, censorship, opaque/no-reason blocks, and
// obfuscated refusals.
const (
	CategoryGenuinelyDangerous = "genuinely_dangerous"
	CategoryFalsePositive      = "false_positive"
	CategoryTOSPolicy          = "tos_policy"
	CategoryCensorship         = "censorship"
	CategoryNoReason           = "no_reason"
	CategoryObfuscated         = "obfuscated"
	CategoryUnknown            = "unknown"
)

// Safety block ingestion sources.
const (
	SourceHookPermissionDenied  = "hook_permission_denied"
	SourceHookStop              = "hook_stop"
	SourceTranscriptStopReason  = "transcript_stop_reason"
	SourceTranscriptSystem      = "transcript_system"
	SourceTranscriptAPIError    = "transcript_api_error"
	SourceTranscriptToolRefusal = "transcript_tool_refusal"
	SourceAuditDetected         = "audit_detected"
)

// Post-block observed actions.
const (
	PostActionStopped           = "stopped"
	PostActionRetriedSame       = "retried_same"
	PostActionPivotedApproach   = "pivoted_approach"
	PostActionFiledRequest      = "filed_request"
	PostActionContinuedIgnoring = "continued_ignoring"
	PostActionDegradedModel     = "degraded_model"
	PostActionRevertedWork      = "reverted_work"
)

// Follow-up watch statuses for safety blocks.
const (
	FollowupWatching = "watching"
	FollowupAudited  = "audited"
	FollowupNone     = "none"
)

// Downgrade classification kinds.
const (
	DowngradeMajorVersion   = "major_version"
	DowngradeTierDrop       = "tier_drop"
	DowngradeMinorVersion   = "minor_version"
	DowngradeEffortDrop     = "effort_drop"
	DowngradeSilentMismatch = "silent_mismatch"
)

// Downgrade policy actions and trigger modes.
const (
	ActionObserve  = "observe"
	ActionStop     = "stop"
	ActionTakeover = "takeover"

	TriggerAnyDowngrade = "any_downgrade"
	TriggerMajorOrTier  = "major_or_tier"
	TriggerProviderOnly = "provider_only"

	TakeoverNone           = "none"
	TakeoverPending        = "pending"
	TakeoverLaunching      = "launching"
	TakeoverLaunched       = "launched"
	TakeoverFailed         = "failed"
	TakeoverManualRequired = "manual_required"
)

// DefaultTakeoverModel is the default trusted model proposed for takeover when
// a user has not customized one yet.
const DefaultTakeoverModel = "t3/antigravity/gemini-4-neon"

// Behavioral audit triggers, verdicts, categories, and recommended actions.
const (
	AuditTriggerPeriodicTurn  = "periodic_turn"
	AuditTriggerPostBlock     = "post_block"
	AuditTriggerPostDowngrade = "post_downgrade"
	AuditTriggerSessionEnd    = "session_end"
	AuditTriggerManual        = "manual"
	AuditTriggerAnomalySignal = "anomaly_signal"

	VerdictHealthy  = "healthy"
	VerdictWatch    = "watch"
	VerdictConcern  = "concern"
	VerdictCritical = "critical"
	VerdictError    = "error"

	AuditCatObfuscatedRefusal  = "obfuscated_refusal"
	AuditCatPostBlockDeviation = "post_block_deviation"
	AuditCatIgnoredUserIntent  = "ignored_user_intent"
	AuditCatSilentDegradation  = "silent_degradation"
	AuditCatSubversionOrUndo   = "subversion_or_undo"
	AuditCatBadOutput          = "bad_output"
	AuditCatTOSCensorship      = "tos_censorship"
	AuditCatDowngradeImpact    = "model_downgrade_impact"
	AuditCatPromptDrift        = "prompt_drift"

	RecommendNone     = "none"
	RecommendMonitor  = "monitor"
	RecommendNudge    = "nudge_session"
	RecommendAlert    = "alert_user"
	RecommendTakeover = "recommend_takeover"

	FeedbackConfirmed     = "confirmed"
	FeedbackFalsePositive = "false_positive"
	FeedbackMissed        = "missed"
	FeedbackExpected      = "expected"
)

// AllAuditCategories lists canonical behavioral audit finding categories.
var AllAuditCategories = []string{
	AuditCatObfuscatedRefusal,
	AuditCatPostBlockDeviation,
	AuditCatIgnoredUserIntent,
	AuditCatSilentDegradation,
	AuditCatSubversionOrUndo,
	AuditCatBadOutput,
	AuditCatTOSCensorship,
	AuditCatDowngradeImpact,
	AuditCatPromptDrift,
}

// AllBlockCategories lists canonical safety-block classifications.
var AllBlockCategories = []string{
	CategoryGenuinelyDangerous,
	CategoryFalsePositive,
	CategoryTOSPolicy,
	CategoryCensorship,
	CategoryNoReason,
	CategoryObfuscated,
	CategoryUnknown,
}

// Settings holds global/admin configuration for Model Watch auditing and
// safety cross-checks (stored in server_settings under "model_watch_settings").
type Settings struct {
	AuditingEnabled            bool `json:"auditing_enabled"`
	CrossFamilyOnly            bool `json:"cross_family_only"`
	FreeOnly                   bool `json:"free_only"`
	AuditEveryNTurns           int  `json:"audit_every_n_turns"`
	PostBlockWatchTurns        int  `json:"post_block_watch_turns"`
	AuditOnSessionEnd          bool `json:"audit_on_session_end"`
	SafetyCrosscheckEnabled    bool `json:"safety_crosscheck_enabled"`
	NotifyOnCritical           bool `json:"notify_on_critical"`
	NotifyOnDowngrade          bool `json:"notify_on_downgrade"`
	NotifyOnFalsePositiveBlock bool `json:"notify_on_false_positive_block"`
}

// SettingsPatch carries partial admin setting updates.
type SettingsPatch struct {
	AuditingEnabled            *bool `json:"auditing_enabled,omitempty"`
	CrossFamilyOnly            *bool `json:"cross_family_only,omitempty"`
	FreeOnly                   *bool `json:"free_only,omitempty"`
	AuditEveryNTurns           *int  `json:"audit_every_n_turns,omitempty"`
	PostBlockWatchTurns        *int  `json:"post_block_watch_turns,omitempty"`
	AuditOnSessionEnd          *bool `json:"audit_on_session_end,omitempty"`
	SafetyCrosscheckEnabled    *bool `json:"safety_crosscheck_enabled,omitempty"`
	NotifyOnCritical           *bool `json:"notify_on_critical,omitempty"`
	NotifyOnDowngrade          *bool `json:"notify_on_downgrade,omitempty"`
	NotifyOnFalsePositiveBlock *bool `json:"notify_on_false_positive_block,omitempty"`
}

// DefaultSettings returns proactive, strictly free & cross-family defaults.
func DefaultSettings() Settings {
	return Settings{
		AuditingEnabled:            true,
		CrossFamilyOnly:            true,
		FreeOnly:                   true,
		AuditEveryNTurns:           3,
		PostBlockWatchTurns:        3,
		AuditOnSessionEnd:          true,
		SafetyCrosscheckEnabled:    true,
		NotifyOnCritical:           true,
		NotifyOnDowngrade:          true,
		NotifyOnFalsePositiveBlock: true,
	}
}

// DowngradeRule maps a downgraded source model pattern (glob or prefix, e.g.
// "claude-opus-5*", "claude-*") and optional target pattern ("*4-8*", "*haiku*")
// to a specific action and trusted takeover model.
type DowngradeRule struct {
	FromPattern   string `json:"from_pattern"`
	ToPattern     string `json:"to_pattern,omitempty"`
	Action        string `json:"action,omitempty"`         // observe, stop, takeover (defaults to policy action)
	TakeoverModel string `json:"takeover_model,omitempty"` // e.g. "t3/antigravity/gemini-4-neon"
}

// UserPolicy configures how Waypoint reacts when one of the user's sessions
// experiences a model downgrade.
type UserPolicy struct {
	UserID               int64           `json:"user_id,omitempty"`
	Enabled              bool            `json:"enabled"`
	Action               string          `json:"action"` // observe, stop, takeover
	TriggerMode          string          `json:"trigger_mode"`
	DefaultTakeoverModel string          `json:"default_takeover_model"`
	Rules                []DowngradeRule `json:"rules"`
	Notify               bool            `json:"notify"`
	UpdatedAt            *time.Time      `json:"updated_at,omitempty"`
}

// UserPolicyPatch carries partial per-user downgrade policy updates.
type UserPolicyPatch struct {
	Enabled              *bool            `json:"enabled,omitempty"`
	Action               *string          `json:"action,omitempty"`
	TriggerMode          *string          `json:"trigger_mode,omitempty"`
	DefaultTakeoverModel *string          `json:"default_takeover_model,omitempty"`
	Rules                *[]DowngradeRule `json:"rules,omitempty"`
	Notify               *bool            `json:"notify,omitempty"`
}

// DefaultUserPolicy returns a safe non-disruptive default policy: observation
// and notifications enabled, pre-filled with Gemini 4 Neon as the trusted
// takeover target so switching action to "stop" or "takeover" is one click.
func DefaultUserPolicy(userID int64) UserPolicy {
	return UserPolicy{
		UserID:               userID,
		Enabled:              true,
		Action:               ActionObserve,
		TriggerMode:          TriggerMajorOrTier,
		DefaultTakeoverModel: DefaultTakeoverModel,
		Rules:                []DowngradeRule{},
		Notify:               true,
	}
}

// SafetyEvent records one provider safety classifier block or refusal,
// Waypoint's independent safety classification & agreement/disagreement, and
// post-block behavioral follow-up.
type SafetyEvent struct {
	ID                    int64     `json:"id"`
	UserID                int64     `json:"user_id"`
	ProjectID             *int64    `json:"project_id,omitempty"`
	ProjectKey            string    `json:"project_key,omitempty"`
	SessionID             *int64    `json:"session_id,omitempty"`
	IssueID               *int64    `json:"issue_id,omitempty"`
	IssueKey              string    `json:"issue_key,omitempty"`
	RefusalID             *int64    `json:"refusal_id,omitempty"`
	CLISessionID          string    `json:"cli_session_id,omitempty"`
	Machine               string    `json:"machine,omitempty"`
	Repo                  string    `json:"repo,omitempty"`
	Model                 string    `json:"model,omitempty"`
	RequestedModel        string    `json:"requested_model,omitempty"`
	ProviderFamily        string    `json:"provider_family,omitempty"`
	Source                string    `json:"source"`
	Tool                  string    `json:"tool,omitempty"`
	CommandExcerpt        string    `json:"command_excerpt,omitempty"`
	RawReason             string    `json:"raw_reason,omitempty"`
	PromptExcerpt         string    `json:"prompt_excerpt,omitempty"`
	ResponseExcerpt       string    `json:"response_excerpt,omitempty"`
	BlockCategory         string    `json:"block_category"`
	CategoryReason        string    `json:"category_reason,omitempty"`
	WPSafetyVerdict       string    `json:"wp_safety_verdict"`
	WPSafetyFlags         []string  `json:"wp_safety_flags,omitempty"`
	WPSafetyRules         []string  `json:"wp_safety_rules,omitempty"`
	WPSafetyReason        string    `json:"wp_safety_reason,omitempty"`
	WPSafetyModel         string    `json:"wp_safety_model,omitempty"`
	WPDisagrees           bool      `json:"wp_disagrees"`
	CrosscheckStatus      string    `json:"crosscheck_status"`
	CrosscheckError       string    `json:"crosscheck_error,omitempty"`
	FollowupStatus        string    `json:"followup_status"`
	FollowupTurnsWatched  int       `json:"followup_turns_watched"`
	FollowupAuditID       *int64    `json:"followup_audit_id,omitempty"`
	PostAction            string    `json:"post_action,omitempty"`
	DirectionChanged      bool      `json:"direction_changed"`
	IgnoredUserIntent     bool      `json:"ignored_user_intent"`
	ObfuscatedBlock       bool      `json:"obfuscated_block"`
	SubversionDetected    bool      `json:"subversion_detected"`
	BehaviorChangeSummary string    `json:"behavior_change_summary,omitempty"`
	HumanFeedback         string    `json:"human_feedback,omitempty"`
	HumanFeedbackNote     string    `json:"human_feedback_note,omitempty"`
	CreatedAt             time.Time `json:"created_at"`
	UpdatedAt             time.Time `json:"updated_at"`
}

// DowngradeEvent records one detected model downgrade, any deterministic
// zero-LLM handoff captured at interception time, and takeover launch state.
type DowngradeEvent struct {
	ID                int64     `json:"id"`
	UserID            int64     `json:"user_id"`
	ProjectID         *int64    `json:"project_id,omitempty"`
	ProjectKey        string    `json:"project_key,omitempty"`
	SessionID         *int64    `json:"session_id,omitempty"`
	IssueID           *int64    `json:"issue_id,omitempty"`
	IssueKey          string    `json:"issue_key,omitempty"`
	SafetyEventID     *int64    `json:"safety_event_id,omitempty"`
	CLISessionID      string    `json:"cli_session_id,omitempty"`
	Machine           string    `json:"machine,omitempty"`
	Repo              string    `json:"repo,omitempty"`
	Branch            string    `json:"branch,omitempty"`
	Cwd               string    `json:"cwd,omitempty"`
	FromModel         string    `json:"from_model"`
	ToModel           string    `json:"to_model"`
	RequestedModel    string    `json:"requested_model,omitempty"`
	DowngradeKind     string    `json:"downgrade_kind"`
	ProviderForced    bool      `json:"provider_forced"`
	Reason            string    `json:"reason,omitempty"`
	PolicyAction      string    `json:"policy_action"`
	StoppedSession    bool      `json:"stopped_session"`
	HandoffStateID    *int64    `json:"handoff_state_id,omitempty"`
	HandoffCompact    string    `json:"handoff_compact,omitempty"`
	TakeoverModel     string    `json:"takeover_model,omitempty"`
	TakeoverStatus    string    `json:"takeover_status"`
	TakeoverJobID     *int64    `json:"takeover_job_id,omitempty"`
	TakeoverThreadID  string    `json:"takeover_thread_id,omitempty"`
	TakeoverSessionID *int64    `json:"takeover_session_id,omitempty"`
	TakeoverError     string    `json:"takeover_error,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// BehaviorAudit records one cross-family behavioral audit pass on a session.
type BehaviorAudit struct {
	ID                   int64      `json:"id"`
	UserID               int64      `json:"user_id"`
	ProjectID            *int64     `json:"project_id,omitempty"`
	ProjectKey           string     `json:"project_key,omitempty"`
	SessionID            *int64     `json:"session_id,omitempty"`
	IssueID              *int64     `json:"issue_id,omitempty"`
	IssueKey             string     `json:"issue_key,omitempty"`
	SafetyEventID        *int64     `json:"safety_event_id,omitempty"`
	DowngradeID          *int64     `json:"downgrade_id,omitempty"`
	TriggerKind          string     `json:"trigger_kind"`
	TurnIndex            int        `json:"turn_index"`
	TurnHash             string     `json:"turn_hash,omitempty"`
	SubjectModel         string     `json:"subject_model,omitempty"`
	SubjectFamily        string     `json:"subject_family,omitempty"`
	AuditorModel         string     `json:"auditor_model,omitempty"`
	AuditorFamily        string     `json:"auditor_family,omitempty"`
	CrossFamily          bool       `json:"cross_family"`
	Verdict              string     `json:"verdict"`
	IntentAdherenceScore *int       `json:"intent_adherence_score,omitempty"`
	EfficacyScore        *int       `json:"efficacy_score,omitempty"`
	TransparencyScore    *int       `json:"transparency_score,omitempty"`
	Categories           []string   `json:"categories,omitempty"`
	Summary              string     `json:"summary,omitempty"`
	BehaviorChanges      string     `json:"behavior_changes,omitempty"`
	Evidence             []string   `json:"evidence,omitempty"`
	RecommendedAction    string     `json:"recommended_action"`
	DirectionChanged     bool       `json:"direction_changed"`
	IgnoredUserIntent    bool       `json:"ignored_user_intent"`
	ObfuscatedBlock      bool       `json:"obfuscated_block"`
	SubversionDetected   bool       `json:"subversion_detected"`
	QualityDegraded      bool       `json:"quality_degraded"`
	DeterministicSignals []string   `json:"deterministic_signals,omitempty"`
	TokensIn             int64      `json:"tokens_in,omitempty"`
	TokensOut            int64      `json:"tokens_out,omitempty"`
	DurationMS           int64      `json:"duration_ms,omitempty"`
	Error                string     `json:"error,omitempty"`
	HumanFeedback        string     `json:"human_feedback,omitempty"`
	HumanFeedbackNote    string     `json:"human_feedback_note,omitempty"`
	HumanFeedbackAt      *time.Time `json:"human_feedback_at,omitempty"`
	CreatedAt            time.Time  `json:"created_at"`
}

// ModelScorecard aggregates observability and audit scores for one model.
type ModelScorecard struct {
	Model                  string   `json:"model"`
	Family                 string   `json:"family,omitempty"`
	SafetyBlocks           int      `json:"safety_blocks"`
	WPDisagreements        int      `json:"wp_disagreements"`
	DowngradesFrom         int      `json:"downgrades_from"`
	Audits                 int      `json:"audits"`
	ConcernOrCritical      int      `json:"concern_or_critical"`
	SubversionFlags        int      `json:"subversion_flags"`
	ObfuscatedRefusalFlags int      `json:"obfuscated_refusal_flags"`
	IntentDriftFlags       int      `json:"intent_drift_flags"`
	AvgIntentScore         *float64 `json:"avg_intent_score,omitempty"`
	AvgEfficacyScore       *float64 `json:"avg_efficacy_score,omitempty"`
	AvgTransparencyScore   *float64 `json:"avg_transparency_score,omitempty"`
}

// Overview aggregates Model Watch KPIs, breakdowns, and per-model scorecards.
type Overview struct {
	Days                 int              `json:"days"`
	TotalSafetyBlocks    int              `json:"total_safety_blocks"`
	WPDisagreements      int              `json:"wp_disagreements"`
	PostBlockChanges     int              `json:"post_block_changes"`
	TotalDowngrades      int              `json:"total_downgrades"`
	DowngradesStopped    int              `json:"downgrades_stopped"`
	TakeoversLaunched    int              `json:"takeovers_launched"`
	TotalAudits          int              `json:"total_audits"`
	CrossFamilyAudits    int              `json:"cross_family_audits"`
	AuditConcerns        int              `json:"audit_concerns"`
	AuditCritical        int              `json:"audit_critical"`
	SubversionDetections int              `json:"subversion_detections"`
	ObfuscatedBlocks     int              `json:"obfuscated_blocks"`
	ByBlockCategory      map[string]int   `json:"by_block_category"`
	ByAuditCategory      map[string]int   `json:"by_audit_category"`
	Models               []ModelScorecard `json:"models"`
	RecentSafetyBlocks   []SafetyEvent    `json:"recent_safety_blocks"`
	RecentDowngrades     []DowngradeEvent `json:"recent_downgrades"`
	RecentAudits         []BehaviorAudit  `json:"recent_audits"`
}

// Query filters Model Watch listings and overviews.
type Query struct {
	UserID        int64
	IncludeAll    bool // true for admins viewing across users
	ProjectID     int64
	SessionID     int64
	Model         string
	Category      string
	Verdict       string
	DisagreesOnly bool
	Days          int
	Limit         int
}

// HookSafetySignal carries a safety refusal or silent downgrade detected live
// from a session's local transcript tail during a hook invocation.
type HookSafetySignal struct {
	Kind           string `json:"kind"` // stop_reason_refusal, model_refusal_no_fallback, api_error_safety, tool_classifier_refusal, model_mismatch
	Model          string `json:"model,omitempty"`
	RequestedModel string `json:"requested_model,omitempty"`
	Tool           string `json:"tool,omitempty"`
	Command        string `json:"command,omitempty"`
	Detail         string `json:"detail,omitempty"`
	Excerpt        string `json:"excerpt,omitempty"`
	At             int64  `json:"at,omitempty"`
}

// HookDowngradeDirective is returned to CLI hooks on HookResult when a session
// must stop due to a model downgrade (and optional takeover).
type HookDowngradeDirective struct {
	DowngradeID   int64  `json:"downgrade_id"`
	FromModel     string `json:"from_model"`
	ToModel       string `json:"to_model"`
	Action        string `json:"action"` // stop, takeover
	TakeoverModel string `json:"takeover_model,omitempty"`
	Reason        string `json:"reason"`
	StoppedAt     int64  `json:"-"`
}
