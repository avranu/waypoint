package core

// The identity types and the permission catalogue live in internal/core/kernel
// (WP-ADR151). These aliases and re-exports are the names the API and the CLI
// use; they stay for good.

import (
	"context"

	"git.jmann.me/claude/waypoint/internal/core/bugreports"
	"git.jmann.me/claude/waypoint/internal/core/egress"
	"git.jmann.me/claude/waypoint/internal/core/email"
	"git.jmann.me/claude/waypoint/internal/core/escape"
	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/meaning"
	"git.jmann.me/claude/waypoint/internal/core/periodicreview"
	"git.jmann.me/claude/waypoint/internal/core/pipeline"
	"git.jmann.me/claude/waypoint/internal/core/project"
	"git.jmann.me/claude/waypoint/internal/core/proverlap"
	"git.jmann.me/claude/waypoint/internal/core/slot"
	"git.jmann.me/claude/waypoint/internal/core/stages"
	"git.jmann.me/claude/waypoint/internal/core/users"
	"git.jmann.me/claude/waypoint/internal/core/views"
)

// MeaningHealth is the meaning service's health snapshot, re-exported so
// internal/api imports only internal/core (WP-ADR151).
type MeaningHealth = meaning.Health

// Periodic project health review types re-exported from internal/core/periodicreview (WP-2355, WP-ADR151).
type (
	PeriodicReviewConfig                = periodicreview.Config
	PeriodicReviewIncidentTriggerConfig = periodicreview.IncidentTriggerConfig
	PeriodicReviewModelChoice           = periodicreview.ModelChoice
	PeriodicReviewCheckConfig           = periodicreview.CheckConfig
	PeriodicReviewCadenceSchedule       = periodicreview.CadenceSchedule
	PeriodicReviewCadenceHeartbeat      = periodicreview.CadenceHeartbeat
	PeriodicReviewSnapshot              = periodicreview.Snapshot
	PeriodicReviewMergeLineStatus       = periodicreview.MergeLineStatus
	PeriodicReviewUrgentPRStall         = periodicreview.UrgentPRStall
	PeriodicReviewBabysitterHealth      = periodicreview.BabysitterHealth
	PeriodicReviewNeedsPersonTrigger    = periodicreview.NeedsPersonTrigger
	PeriodicReviewIncidentAssessment    = periodicreview.IncidentAssessment
	PeriodicReviewIncidentSignal        = periodicreview.IncidentSignal
	PeriodicReviewDelta                 = periodicreview.Delta
	PeriodicReviewMetricDelta           = periodicreview.MetricDelta
	PeriodicReviewAnomaly               = periodicreview.Anomaly
	PeriodicReviewReport                = periodicreview.ReviewReport
	PeriodicReviewFinding               = periodicreview.Finding
	PeriodicReviewFiledItem             = periodicreview.FiledItem
	PeriodicReviewGraduation            = periodicreview.DeterministicRecommendation
	PeriodicReviewVerification          = periodicreview.VerificationReport
	PeriodicReviewCheckVerification     = periodicreview.CheckVerification
)

const (
	PeriodicCadenceDaily   = periodicreview.CadenceDaily
	PeriodicCadenceWeekly  = periodicreview.CadenceWeekly
	PeriodicCadenceMonthly = periodicreview.CadenceMonthly

	PeriodicStatusQueued    = periodicreview.StatusQueued
	PeriodicStatusRunning   = periodicreview.StatusRunning
	PeriodicStatusVerifying = periodicreview.StatusVerifying
	PeriodicStatusDone      = periodicreview.StatusDone
	PeriodicStatusQuiet     = periodicreview.StatusQuiet
	PeriodicStatusFailed    = periodicreview.StatusFailed
	PeriodicStatusCancelled = periodicreview.StatusCancelled

	PeriodicTriggerScheduled = periodicreview.TriggerScheduled
	PeriodicTriggerManual    = periodicreview.TriggerManual
	PeriodicTriggerIncident  = periodicreview.TriggerIncident
)

// DefaultPeriodicReviewConfig returns the default periodic review configuration.
func DefaultPeriodicReviewConfig() PeriodicReviewConfig { return periodicreview.DefaultConfig() }

// DefaultPeriodicReviewIncidentTriggerConfig returns the default incident trigger config.
func DefaultPeriodicReviewIncidentTriggerConfig() PeriodicReviewIncidentTriggerConfig {
	return periodicreview.DefaultIncidentTriggerConfig()
}

// NormalizePeriodicReviewConfig normalizes and validates a periodic review config.
func NormalizePeriodicReviewConfig(in PeriodicReviewConfig) (PeriodicReviewConfig, error) {
	return periodicreview.NormalizeConfig(in)
}

// ValidPeriodicReviewCadence reports whether c is daily, weekly, or monthly.
func ValidPeriodicReviewCadence(c string) bool { return periodicreview.ValidCadence(c) }

// Proactive PR overlap/conflict detection and goal-aware architectural
// reconciliation types re-exported from internal/core/proverlap (WP-2565).
type (
	PROverlap         = proverlap.Record
	PROverlapDecision = proverlap.ReconcileDecision
	PROverlapRelation = proverlap.RelationSignal
	PROverlapSignal   = proverlap.OverlapSignal
	PROverlapContext  = proverlap.ReconcileContext
)

const (
	PROverlapStatusDetected    = proverlap.StatusDetected
	PROverlapStatusQueued      = proverlap.StatusQueued
	PROverlapStatusRunning     = proverlap.StatusRunning
	PROverlapStatusApplying    = proverlap.StatusApplying
	PROverlapStatusReconciled  = proverlap.StatusReconciled
	PROverlapStatusResolved    = proverlap.StatusResolved
	PROverlapStatusNeedsPerson = proverlap.StatusNeedsPerson
	PROverlapStatusFailed      = proverlap.StatusFailed
	PROverlapStatusDismissed   = proverlap.StatusDismissed

	PROverlapActionStack        = proverlap.ActionStack
	PROverlapActionConsolidate  = proverlap.ActionConsolidate
	PROverlapActionKeepSeparate = proverlap.ActionKeepSeparate
	PROverlapActionEscalate     = proverlap.ActionEscalate
)

// Structured multi-stage workflow types re-exported from internal/core/stages (WP-2076).
type (
	StructuredStageSpec      = stages.StageSpec
	StructuredStrategyConfig = stages.StrategyConfig
	SaveStructuredConfigIn   = stages.SaveConfigInput
	ResolvedStructuredConfig = stages.ResolvedConfig
	StrategySignals          = stages.StrategySignals
	StrategyDecision         = stages.StrategyDecision
	StageReflexionEntry      = stages.ReflexionEntry
	StructuredStageRun       = stages.StageRun
	ActiveStageWorktree      = stages.ActiveWorktree
	StrategyOutcomeBucket    = stages.StrategyBucket
	StrategyOutcomeReport    = stages.OutcomeReport
)

const (
	StrategyAdaptive   = stages.StrategyAdaptive
	StrategyOneshot    = stages.StrategyOneshot
	StrategyStructured = stages.StrategyStructured

	StructuredStagePending   = stages.StatePending
	StructuredStageWorking   = stages.StateWorking
	StructuredStageReviewing = stages.StateReviewing
	StructuredStageRevising  = stages.StateRevising
	StructuredStageDone      = stages.StateDone
	StructuredStageSkipped   = stages.StateSkipped
	StructuredStageFallback  = stages.StateFallback
	StructuredStageFailed    = stages.StateFailed
	StructuredStageAborted   = stages.StateAborted

	EvStructuredConfig = stages.EvConfigUpdated
	EvStructuredStage  = stages.EvStageUpdated
)

// Kernel error sentinels and validation error helpers, re-exported so
// internal/api and cmd/wp import only internal/core (WP-ADR151).
var (
	ErrNotFound     = kernel.ErrNotFound
	ErrForbidden    = kernel.ErrForbidden
	ErrUnauthorized = kernel.ErrUnauthorized
	ErrConflict     = kernel.ErrConflict
	ErrUnavailable  = kernel.ErrUnavailable
)

type InvalidError = kernel.InvalidError

// IsInvalid reports whether err is a validation error.
func IsInvalid(err error) bool { return kernel.IsInvalid(err) }

type (
	Actor           = kernel.Actor
	AutomationRef   = kernel.AutomationRef
	User            = kernel.User
	UserRef         = kernel.UserRef
	UserPrefs       = kernel.UserPrefs
	SessionPrefs    = kernel.SessionPrefs
	SessionSettings = kernel.SessionSettings

	Permission      = kernel.Permission
	Risk            = kernel.Risk
	PermissionInfo  = kernel.PermissionInfo
	PermissionGroup = kernel.PermissionGroup
	PermissionSet   = kernel.PermissionSet
	PermissionError = kernel.PermissionError
)

// Roles, ordered so a higher value includes everything below it.
const (
	RoleNone   = kernel.RoleNone
	RoleViewer = kernel.RoleViewer
	RoleEditor = kernel.RoleEditor
	RoleOwner  = kernel.RoleOwner
)

const (
	RiskSafe      = kernel.RiskSafe
	RiskCareful   = kernel.RiskCareful
	RiskDangerous = kernel.RiskDangerous
)

const (
	PermIssuesRead            = kernel.PermIssuesRead
	PermIssuesCreate          = kernel.PermIssuesCreate
	PermIssuesEdit            = kernel.PermIssuesEdit
	PermIssuesComment         = kernel.PermIssuesComment
	PermIssuesDelete          = kernel.PermIssuesDelete
	PermIssuesShare           = kernel.PermIssuesShare
	PermIssuesPublish         = kernel.PermIssuesPublish
	PermTimeTrack             = kernel.PermTimeTrack
	PermSearch                = kernel.PermSearch
	PermPagesRead             = kernel.PermPagesRead
	PermPagesWrite            = kernel.PermPagesWrite
	PermPagesDelete           = kernel.PermPagesDelete
	PermGlossaryRead          = kernel.PermGlossaryRead
	PermGlossaryWrite         = kernel.PermGlossaryWrite
	PermGlossaryDelete        = kernel.PermGlossaryDelete
	PermDesignRead            = kernel.PermDesignRead
	PermDesignWrite           = kernel.PermDesignWrite
	PermDesignDelete          = kernel.PermDesignDelete
	PermKnowledgeApprove      = kernel.PermKnowledgeApprove
	PermLinksWrite            = kernel.PermLinksWrite
	PermAttachmentsRead       = kernel.PermAttachmentsRead
	PermAttachmentsWrite      = kernel.PermAttachmentsWrite
	PermRequestsRead          = kernel.PermRequestsRead
	PermRequestsCreate        = kernel.PermRequestsCreate
	PermRequestsAnswer        = kernel.PermRequestsAnswer
	PermRequestsRun           = kernel.PermRequestsRun
	PermBugReportsRead        = kernel.PermBugReportsRead
	PermBugReportsCreate      = kernel.PermBugReportsCreate
	PermBugReportsSettle      = kernel.PermBugReportsSettle
	PermBugReportsInvestigate = kernel.PermBugReportsInvestigate
	PermNotifications         = kernel.PermNotifications
	PermViewsWrite            = kernel.PermViewsWrite
	PermProfile               = kernel.PermProfile
	PermSprintsManage         = kernel.PermSprintsManage
	PermProjectsManage        = kernel.PermProjectsManage
	PermReposManage           = kernel.PermReposManage
	PermWebhooksManage        = kernel.PermWebhooksManage
	PermTasksWork             = kernel.PermTasksWork
	PermAgentsRead            = kernel.PermAgentsRead
	PermAgentsManage          = kernel.PermAgentsManage
	PermSessionsRead          = kernel.PermSessionsRead
	PermSessionsReport        = kernel.PermSessionsReport
	PermSessionsStart         = kernel.PermSessionsStart
	PermRunnersRead           = kernel.PermRunnersRead
	PermRunnersRun            = kernel.PermRunnersRun
	PermRunnersHost           = kernel.PermRunnersHost
	PermCIReport              = kernel.PermCIReport
	PermPullsRead             = kernel.PermPullsRead
	PermPullsWrite            = kernel.PermPullsWrite
	PermPullsMerge            = kernel.PermPullsMerge
	PermAuditsRun             = kernel.PermAuditsRun
	PermEnvironmentsRead      = kernel.PermEnvironmentsRead
	PermEnvironmentsWrite     = kernel.PermEnvironmentsWrite
	PermAutomationsRead       = kernel.PermAutomationsRead
	PermAutomationsManage     = kernel.PermAutomationsManage
	PermAIUse                 = kernel.PermAIUse
	PermAIManage              = kernel.PermAIManage
	PermUsageRead             = kernel.PermUsageRead
	PermTranscriptsRead       = kernel.PermTranscriptsRead
	PermAuditRead             = kernel.PermAuditRead
	PermServerRead            = kernel.PermServerRead
	PermForgesManage          = kernel.PermForgesManage
	PermAdmin                 = kernel.PermAdmin
)

var (
	SessionEfforts         = kernel.SessionEfforts
	SessionPermissionModes = kernel.SessionPermissionModes
)

// SystemActor acts with full access, for CLI bootstrap and background jobs.
func SystemActor() *Actor { return kernel.SystemActor() }

// KnownPermission reports whether p is in the catalog.
func KnownPermission(p Permission) bool { return kernel.KnownPermission(p) }

// PermissionLabel is p's label in the catalog, or p itself.
func PermissionLabel(p Permission) string { return kernel.PermissionLabel(p) }

// Event is something that happened; see kernel.Event.
type Event = kernel.Event

// Audit entries and their categories are the kernel's (it writes audit_log).
type AuditEntry = kernel.AuditEntry

const (
	AuditApproval   = kernel.AuditApproval
	AuditDelegation = kernel.AuditDelegation
	AuditControl    = kernel.AuditControl
	AuditSettings   = kernel.AuditSettings
	AuditAccess     = kernel.AuditAccess
)

// The email domain's types (internal/core/email).
type (
	EmailSettings      = email.Settings
	EmailSettingsInput = email.SettingsInput
)

const (
	SMTPStartTLS = email.StartTLS
	SMTPTLS      = email.TLS
	SMTPNone     = email.None
)

// EmailConfigured says whether email can be sent. It takes no actor, so it is
// not on the email domain's Service.
func (s *Service) EmailConfigured(ctx context.Context) bool { return s.mailer.Configured(ctx) }

// The users domain's types and functions (internal/core/users).
type (
	APIToken          = users.APIToken
	TokenSpec         = users.TokenSpec
	TokenPatch        = users.TokenPatch
	TokenRefusal      = users.TokenRefusal
	UserLink          = users.UserLink
	PendingInvite     = users.PendingInvite
	AcceptInviteInput = users.AcceptInviteInput
	Session           = users.Session
	CreateUserInput   = users.CreateUserInput
	UserPatch         = users.UserPatch

	PermissionPreset  = users.PermissionPreset
	PermissionCatalog = users.PermissionCatalog
)

const CacheWarmCompact = users.CacheWarmCompact

// PipelinePreTaskStackBase is the stack_base_detect step's ID.
const PipelinePreTaskStackBase = pipeline.PreTaskStackBase

// The bounds of a pre-task step's timeout, in seconds, and its default.
const (
	PipelinePreTaskTimeoutDefault = pipeline.DefaultPreTaskTimeoutSec
	PipelinePreTaskTimeoutMin     = pipeline.MinPreTaskTimeoutSec
	PipelinePreTaskTimeoutMax     = pipeline.MaxPreTaskTimeoutSec
)

// PipelineTrustRevokedAuthor is a custom pre-task command's trust status when
// its author can no longer authorize it.
const PipelineTrustRevokedAuthor = pipeline.TrustRevokedAuthor

func HashPassword(pw string) string      { return users.HashPassword(pw) }
func CheckPassword(hash, pw string) bool { return users.CheckPassword(hash, pw) }
func WarmLogin()                         { users.WarmLogin() }
func CanonicalIP(ip string) string       { return users.CanonicalIP(ip) }

// The users domain's operations that take no actor: sign-in has none yet, and
// public reads need none. The rest are on its Service, embedded in Service.
func (s *Service) UserByID(ctx context.Context, id int64) (*User, error) {
	return s.users.UserByID(ctx, id)
}
func (s *Service) Login(ctx context.Context, login, password, userAgent, ip string) (string, *User, error) {
	return s.users.Login(ctx, login, password, userAgent, ip)
}
func (s *Service) LoginAccountID(ctx context.Context, login string) (int64, error) {
	return s.users.LoginAccountID(ctx, login)
}
func (s *Service) SignedInFrom(ctx context.Context, userID int64, ip string) (bool, error) {
	return s.users.SignedInFrom(ctx, userID, ip)
}
func (s *Service) SessionActor(ctx context.Context, tok string) (*Actor, error) {
	return s.users.SessionActor(ctx, tok)
}
func (s *Service) SessionUser(ctx context.Context, tok string) (*User, error) {
	return s.users.SessionUser(ctx, tok)
}
func (s *Service) Logout(ctx context.Context, tok string) error { return s.users.Logout(ctx, tok) }
func (s *Service) TokenActor(ctx context.Context, tok string) (*Actor, error) {
	return s.users.TokenActor(ctx, tok)
}
func (s *Service) GetLink(ctx context.Context, tok string) (*UserLink, error) {
	return s.users.GetLink(ctx, tok)
}
func (s *Service) AcceptInvite(ctx context.Context, tok string, in AcceptInviteInput, userAgent, ip string) (string, *User, error) {
	return s.users.AcceptInvite(ctx, tok, in, userAgent, ip)
}
func (s *Service) ResetPassword(ctx context.Context, tok, password string) error {
	return s.users.ResetPassword(ctx, tok, password)
}
func (s *Service) Avatar(ctx context.Context, id int64) ([]byte, string, error) {
	return s.users.Avatar(ctx, id)
}
func (s *Service) UserCount(ctx context.Context) (int, error) { return s.users.UserCount(ctx) }
func (s *Service) BootstrapInvite(ctx context.Context) (*UserLink, error) {
	return s.users.BootstrapInvite(ctx)
}
func (s *Service) Permissions() PermissionCatalog { return s.users.Permissions() }

// Quality pipeline types re-exported so internal/api and cmd/wp import only
// internal/core (WP-ADR151, WP-2077, WP-2069, WP-2068, WP-2067, WP-2075).
type (
	PipelineCheckMeta             = pipeline.CheckMeta
	PipelineDeterministicMeta     = pipeline.DeterministicMeta
	PipelineCheckConfig           = pipeline.CheckConfig
	PipelineCheckOverride         = pipeline.CheckOverride
	PipelineDeterministicConfig   = pipeline.DeterministicConfig
	PipelineDeterministicOverride = pipeline.DeterministicOverride
	PipelineLoopPolicy            = pipeline.LoopPolicy
	PipelineLoopPolicyOverride    = pipeline.LoopPolicyOverride
	PipelineAggregatorConfig      = pipeline.AggregatorConfig
	PipelineAggregatorOverride    = pipeline.AggregatorOverride
	PipelineMultiModelConfig      = pipeline.MultiModelConfig
	PipelineMultiModelOverride    = pipeline.MultiModelOverride
	PipelinePreTaskBlockMeta      = pipeline.PreTaskBlockMeta
	PipelinePreTaskBlock          = pipeline.PreTaskBlock
	PipelinePreTaskBlockOverride  = pipeline.PreTaskBlockOverride
	PipelineCustomPreTaskCommand  = pipeline.CustomPreTaskCommand
	PipelinePreTaskPlan           = pipeline.PreTaskPlan
	RecordPreTaskRunInput         = pipeline.RecordPreTaskRunInput
	PipelineConfig                = pipeline.Config
	PipelineConfigOverride        = pipeline.ConfigOverride
	UserPipelineDefaults          = pipeline.UserDefaults
	SaveUserPipelineDefaultsInput = pipeline.SaveUserDefaultsInput
	SavePipelineOverrideInput     = pipeline.SaveOverrideInput
	PipelineLayerProvenance       = pipeline.LayerProvenance
	ResolvedPipeline              = pipeline.ResolvedPipeline
	PipelineCheckRunRecord        = pipeline.CheckRunRecord
	PipelineListCheckRunsFilter   = pipeline.ListCheckRunsFilter
	PipelineCheckEfficacyStat     = pipeline.CheckEfficacyStat
	PipelineEfficacyAlarm         = pipeline.EfficacyAlarm
	PipelineEfficacyReport        = pipeline.EfficacyReport
	PipelineDiffProfile           = pipeline.DiffProfile
	PipelineDeterministicFinding  = pipeline.DeterministicFinding
	PipelineDeterministicResult   = pipeline.DeterministicResult
	PipelineDeterministicReport   = pipeline.DeterministicReport
	PipelineAggregatedFinding     = pipeline.AggregatedFinding
	PipelineSimulateInput         = pipeline.SimulateInput
	PipelineSimulateResult        = pipeline.SimulateResult
	PipelineSimulatedPreTaskStep  = pipeline.SimulatedPreTaskStep
	PipelineSimulatedGate         = pipeline.SimulatedDeterministicGate
	PipelineSimulatedCheck        = pipeline.SimulatedCheck
	PipelineSimulatedCouncil      = pipeline.SimulatedCouncil
	PipelineSimulateCounts        = pipeline.SimulateCounts
)

// PipelineScanDiffLeaks scans every added line in a unified diff for leaked
// credentials (re-exported for cmd/wp pre-push commit-history checks; WP-2069).
func PipelineScanDiffLeaks(diff string) []PipelineDeterministicFinding {
	return pipeline.ScanSecrets(diff)
}

// PipelineAggregateFindings deduplicates, boosts consensus, ranks, and caps
// panel findings (re-exported for cmd/wp runner combine).
func PipelineAggregateFindings(in []PipelineAggregatedFinding, maxFindings int) ([]PipelineAggregatedFinding, []PipelineAggregatedFinding) {
	return pipeline.AggregateFindings(in, maxFindings)
}

// PipelineNormalizeRepo normalizes a repository slug ("Owner/Repo.git" -> "owner/repo").
func PipelineNormalizeRepo(repo string) string { return pipeline.NormalizeRepo(repo) }

// PipelineValidModelSlug reports whether s is a safe, non-empty model slug
// (matching pipeline override validation; WP-2104).
func PipelineValidModelSlug(s string) bool { return pipeline.ValidModelSlug(s) }

// PipelineSimulate and efficacy window limits re-exported so cmd/wp and
// internal/api stay in sync with internal/core/pipeline (WP-2078, WP-2104).
const (
	PipelineMaxSimulateDiffBytes = pipeline.MaxSimulateDiffBytes
	PipelineMaxSimulateRound     = pipeline.MaxSimulateRound
	PipelineDefaultEfficacyDays  = pipeline.DefaultEfficacyDays
	PipelineMaxEfficacyDays      = pipeline.MaxEfficacyDays
	PipelineDefaultJudgmentModel = pipeline.DefaultJudgmentModel
)

// PipelineCommandDigest returns the canonical SHA-256 hex digest of a custom
// pre-task command (WP-2075, C2).
func PipelineCommandDigest(cmd string) string { return pipeline.CommandDigest(cmd) }

// Opt and its constructors live in internal/core/kernel (WP-2497).
type Opt[T any] = kernel.Opt[T]

func Some[T any](v T) Opt[T] { return kernel.Some(v) }
func Null[T any]() Opt[T]    { return kernel.Null[T]() }

// Outbound egress policy and error types live in internal/core/egress (WP-2497).
type (
	EgressPolicy    = egress.Policy
	HTTPStatusError = egress.HTTPStatusError
)

var ErrEgressBlocked = egress.ErrBlocked

func PublicError(err error) string { return egress.PublicError(err) }

// The project domain's types, constants and helpers (internal/core/project, WP-2497).
type (
	Project         = project.Project
	ProjectSettings = project.Settings
	ProjectInput    = project.Input
	Status          = project.Status
	StatusInput     = project.StatusInput
	Label           = project.Label
	LabelInput      = project.LabelInput
	Member          = project.Member
	TagUse          = project.TagUse
	Sprint          = project.Sprint
	StallPolicy     = project.StallPolicy
)

const (
	CatBacklog    = project.CatBacklog
	CatTodo       = project.CatTodo
	CatInProgress = project.CatInProgress
	CatDone       = project.CatDone
	CatCanceled   = project.CatCanceled

	LookAuto      = project.LookAuto
	LookGenerated = project.LookGenerated
	LookCustom    = project.LookCustom
	LookPlain     = project.LookPlain
)

var (
	DefaultTags        = project.DefaultTags
	DefaultStallPolicy = project.DefaultStallPolicy
)

func SuggestKey(name string) string { return project.SuggestKey(name) }

// The views domain's types (internal/core/views, WP-2497).
type (
	View      = views.View
	ViewInput = views.Input
)

// The escape domain's types and functions (internal/core/escape, WP-2497).
type (
	EscapeDue          = escape.EscapeDue
	FixIntroducerInput = escape.FixIntroducerInput
	FixFileInput       = escape.FixFileInput
	FixTraceInput      = escape.FixTraceInput
	EscapeIntroducer   = escape.EscapeIntroducer
	Escape             = escape.Escape
	EscapeQuery        = escape.EscapeQuery
	EscapeWeek         = escape.EscapeWeek
	EscapeGroup        = escape.EscapeGroup
	EscapeStats        = escape.EscapeStats
	EscapeFile         = escape.EscapeFile
	EscapeFiles        = escape.EscapeFiles
	ProofDue           = escape.ProofDue
	FixProofInput      = escape.FixProofInput
	EscapeProof        = escape.EscapeProof
)

func EscapeShortDays(d *float64) string      { return escape.EscapeShortDays(d) }
func ClassifyNoBuildNote(note string) string { return escape.ClassifyNoBuildNote(note) }
func ProofText(outcome string, failed []string, intro, check, note string) string {
	return escape.ProofText(outcome, failed, intro, check, note)
}

// The slot domain's types and constants (internal/core/slot, WP-2497).
const (
	SlotHoldsMax        = slot.HoldsMax
	SlotHoldsReadMax    = slot.HoldsReadMax
	EvSlotHoldsRecorded = slot.EvHoldsRecorded
)

type (
	SlotHolder      = slot.Holder
	SlotWaiter      = slot.Waiter
	SlotHold        = slot.Hold
	SlotHoldsIn     = slot.HoldsIn
	SlotHoldsResult = slot.HoldsResult
	SlotHoldsFilter = slot.HoldsFilter
)

// The bug-reports domain's types, constants, and helpers (internal/core/bugreports, WP-ADR172).
type (
	BugReport                    = bugreports.Report
	BugReportPath                = bugreports.Path
	BugReportSighting            = bugreports.Sighting
	CreateBugReportInput         = bugreports.CreateInput
	CreateBugReportResult        = bugreports.CreateResult
	PriorInvalidBugReportWarning = bugreports.PriorInvalidWarning
	BugReportSightingInput       = bugreports.SightingInput
	BugReportSightingResult      = bugreports.SightingResult
	BugReportListFilter          = bugreports.ListFilter
	BugReportMatchPathsInput     = bugreports.MatchPathsInput
	BugReportPathMatch           = bugreports.PathMatch
	SettleBugReportInput         = bugreports.SettleInput
)

var ErrBugReportRateLimited = bugreports.ErrRateLimited

const (
	BugReportKindLogic    = bugreports.KindLogic
	BugReportKindCrash    = bugreports.KindCrash
	BugReportKindFlaky    = bugreports.KindFlaky
	BugReportKindPerf     = bugreports.KindPerf
	BugReportKindSecurity = bugreports.KindSecurity
	BugReportKindData     = bugreports.KindData
	BugReportKindInfra    = bugreports.KindInfra
	BugReportKindUX       = bugreports.KindUX
	BugReportKindUnknown  = bugreports.KindUnknown

	BugReportSeverityLow      = bugreports.SeverityLow
	BugReportSeverityMedium   = bugreports.SeverityMedium
	BugReportSeverityHigh     = bugreports.SeverityHigh
	BugReportSeverityCritical = bugreports.SeverityCritical

	BugReportConfidenceLow    = bugreports.ConfidenceLow
	BugReportConfidenceMedium = bugreports.ConfidenceMedium
	BugReportConfidenceHigh   = bugreports.ConfidenceHigh

	BugReportEnvLocal      = bugreports.EnvLocal
	BugReportEnvCI         = bugreports.EnvCI
	BugReportEnvProduction = bugreports.EnvProduction
	BugReportEnvStaging    = bugreports.EnvStaging
	BugReportEnvUnknown    = bugreports.EnvUnknown

	BugReportStateOpen          = bugreports.StateOpen
	BugReportStateInvestigating = bugreports.StateInvestigating
	BugReportStateConfirmed     = bugreports.StateConfirmed
	BugReportStateFixed         = bugreports.StateFixed
	BugReportStateDuplicate     = bugreports.StateDuplicate
	BugReportStateInvalid       = bugreports.StateInvalid
	BugReportStateStale         = bugreports.StateStale
	BugReportStateWithdrawn     = bugreports.StateWithdrawn
)

func FormatBugReportCode(number int) string { return bugreports.FormatCode(number) }
func FormatBugReportRef(projectKey string, number int) string {
	return bugreports.FormatRef(projectKey, number)
}
func ParseBugReportRef(ref string) (projectKey string, number int, ok bool) {
	return bugreports.ParseRef(ref)
}
func IsPlainBugReportName(s string) bool { return bugreports.IsPlainName(s) }
func ComputeBugReportFingerprint(kind string, paths []BugReportPath, title, symptom, evidence string) string {
	return bugreports.ComputeFingerprint(kind, paths, title, symptom, evidence)
}
