// Package bugreports implements Waypoint's first-class Bug Reports (B-N)
// domain: unverified sightings and anomaly leads separated from human-only
// requests (R-N) and authoritative work issues (WP-ADR172, WP-ADR151).
//
// It imports only the standard library, internal/core/kernel,
// internal/core/strength, internal/redact, and internal/lazyre.
package bugreports

import (
	"context"
	"errors"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/strength"
)

// ErrRateLimited is returned when an actor exceeds the daily new distinct
// bug-report rate limit for a project.
var ErrRateLimited = errors.New("bug report rate limit exceeded")

// Field length limits (in Unicode runes, matching SQLite length() checks) and
// operational bounds (WP-ADR172 §2, §5).
const (
	MaxTitle              = 160
	MaxSymptom            = 2000
	MaxExpected           = 500
	MaxEvidence           = 4000
	MaxRepro              = 1000
	MaxHypothesis         = 800
	MaxResolutionNote     = 2000
	MaxResolutionEvidence = 4000
	MaxSightingEvidence   = 1500
	MaxPaths              = 10
	MaxCommitSHA          = 64
	MaxBranch             = 200
	MaxReleaseVersion     = 100
	MaxRepo               = 200
	MaxAgent              = 120
	MaxModel              = 120
	MaxEffort             = 20
	MaxSystemDedupeKey    = 200

	// Bounded sighting retention (WP-ADR172 §2): keep the first 3 sightings
	// (preserving earliest reproduction context) plus the latest 7 sightings
	// while keeping sighting_count and distinct_sighters monotonic.
	SightingKeepFirst  = 3
	SightingKeepLatest = 7
	// SightingCooldown suppresses repeat sightings from the same
	// (user_id, session_id, report_id) so an agent loop cannot inflate ranking
	// (WP-ADR172 §5; matches requests.go's 10m permissionDedupe window).
	SightingCooldown = 10 * time.Minute

	// Daily new distinct report caps per (user_id, project_id, UTC day)
	// (WP-ADR172 §5): non-person callers without a verified agent session get
	// the strictest bucket to prevent unattributed report floods.
	DailyReportLimitSession   = 20
	DailyReportLimitNoSession = 5

	DefaultListLimit  = 50
	MaxListLimit      = 200
	DefaultMatchLimit = 4
	MaxMatchLimit     = 20
)

// Bug report kinds (CHECK-constrained in SQLite).
const (
	KindLogic    = "logic"
	KindCrash    = "crash"
	KindFlaky    = "flaky"
	KindPerf     = "perf"
	KindSecurity = "security"
	KindData     = "data"
	KindInfra    = "infra"
	KindUX       = "ux"
	KindUnknown  = "unknown"
)

// Bug report severities (reporter estimate, never a merge gate).
const (
	SeverityLow      = "low"
	SeverityMedium   = "medium"
	SeverityHigh     = "high"
	SeverityCritical = "critical"
)

// Bug report reporter confidence levels.
const (
	ConfidenceLow    = "low"
	ConfidenceMedium = "medium"
	ConfidenceHigh   = "high"
)

// Bug report environments.
const (
	EnvLocal      = "local"
	EnvCI         = "ci"
	EnvProduction = "production"
	EnvStaging    = "staging"
	EnvUnknown    = "unknown"
)

// Bug report lifecycle states.
const (
	StateOpen          = "open"
	StateInvestigating = "investigating"
	StateConfirmed     = "confirmed"
	StateFixed         = "fixed"
	StateDuplicate     = "duplicate"
	StateInvalid       = "invalid"
	StateStale         = "stale"
	StateWithdrawn     = "withdrawn"
)

// Safety screening verdicts (WP-ADR10 / WP-ADR11).
const (
	SafetyPending  = "pending"
	SafetyClear    = "clear"
	SafetyHold     = "hold"
	SafetyReleased = "released"
)

// RoleChecker is supplied by package core to enforce project membership and
// cross-domain lookups without circular dependencies (WP-ADR151).
type RoleChecker struct {
	ProjectIDByKey         func(ctx context.Context, key string) (int64, error)
	ProjectKeyByID         func(ctx context.Context, projectID int64) (string, error)
	RequireRead            func(ctx context.Context, actor *kernel.Actor, projectID int64) error
	RequireEdit            func(ctx context.Context, actor *kernel.Actor, projectID int64) error
	RequireOwner           func(ctx context.Context, actor *kernel.Actor, projectID int64) error
	VerifyIssueInProject   func(ctx context.Context, projectID, issueID int64) error
	VerifyPRInProject      func(ctx context.Context, projectID, prID int64) error
	VerifyRequestInProject func(ctx context.Context, projectID, requestID int64) error
	// ActorModel is the model and effort the server has on record for a
	// non-person actor: its runner job's, else its session's. It is the only
	// source of an agent's model here, since what a client says of itself (an
	// input field, the X-Waypoint-Agent header) is free for it to choose. Nil,
	// or a zero Model, means the server can't place the actor.
	ActorModel func(ctx context.Context, q kernel.Queryer, actor *kernel.Actor) (strength.Model, error)
	// SessionStamp is the agent session behind actor and the task it held,
	// for the session_id and session_issue_id columns of a row the actor
	// writes (WP-ADR145 point 6); both nil when there is none.
	SessionStamp func(ctx context.Context, q kernel.Queryer, actor *kernel.Actor) (session, task any)
}

// Path anchors a bug report to a repository file and optional symbol.
// Both Path and Symbol are validated against plainNameRE on write.
type Path struct {
	Repo   string `json:"repo,omitempty"`
	Path   string `json:"path"`
	Symbol string `json:"symbol,omitempty"`
}

// Sighting is one append-only corroboration attached to a bug report.
type Sighting struct {
	ID              int64     `json:"id"`
	ReportID        int64     `json:"report_id"`
	SeenAt          time.Time `json:"seen_at"`
	CommitSHA       string    `json:"commit_sha,omitempty"`
	Branch          string    `json:"branch,omitempty"`
	Environment     string    `json:"environment"`
	ReporterUserID  *int64    `json:"reporter_user_id,omitempty"`
	ReporterAgent   string    `json:"reporter_agent,omitempty"`
	ReporterModel   string    `json:"reporter_model,omitempty"`
	ReporterEffort  string    `json:"reporter_effort,omitempty"`
	SourceSessionID *int64    `json:"source_session_id,omitempty"`
	SourceIssueID   *int64    `json:"source_issue_id,omitempty"`
	SourcePRID      *int64    `json:"source_pr_id,omitempty"`
	EvidenceExcerpt string    `json:"evidence_excerpt,omitempty"`
	SafetyVerdict   string    `json:"safety_verdict"`
	SafetyFlags     []string  `json:"safety_flags,omitempty"`
	SafetyHash      string    `json:"safety_hash,omitempty"`
}

// Report is a first-class unverified bug sighting record (B-N / KEY:B-N).
type Report struct {
	ID          int64  `json:"id"`
	ProjectID   int64  `json:"project_id"`
	ProjectKey  string `json:"project_key,omitempty"`
	Number      int    `json:"number"`
	Code        string `json:"code"` // B-12
	Ref         string `json:"ref"`  // WP:B-12
	Fingerprint string `json:"fingerprint,omitempty"`

	Title      string `json:"title"`
	Symptom    string `json:"symptom"`
	Expected   string `json:"expected,omitempty"`
	Evidence   string `json:"evidence,omitempty"`
	Repro      string `json:"repro,omitempty"`
	Hypothesis string `json:"hypothesis,omitempty"`

	Kind        string `json:"kind"`
	Severity    string `json:"severity"`
	Confidence  string `json:"confidence"`
	Environment string `json:"environment"`

	CommitSHA       string `json:"commit_sha,omitempty"`
	Branch          string `json:"branch,omitempty"`
	ReleaseVersion  string `json:"release_version,omitempty"`
	ReporterUserID  *int64 `json:"reporter_user_id,omitempty"`
	ReporterAgent   string `json:"reporter_agent,omitempty"`
	ReporterModel   string `json:"reporter_model,omitempty"`
	ReporterEffort  string `json:"reporter_effort,omitempty"`
	SourceSessionID *int64 `json:"source_session_id,omitempty"`
	SourceIssueID   *int64 `json:"source_issue_id,omitempty"`
	SourcePRID      *int64 `json:"source_pr_id,omitempty"`
	SourceRequestID *int64 `json:"source_request_id,omitempty"`
	OriginIssueID   *int64 `json:"origin_issue_id,omitempty"`
	OriginDepth     int    `json:"origin_depth,omitempty"`

	SafetyVerdict    string     `json:"safety_verdict"`
	SafetyFlags      []string   `json:"safety_flags,omitempty"`
	SafetyHash       string     `json:"safety_hash,omitempty"`
	SafetyReleasedBy *int64     `json:"safety_released_by,omitempty"`
	SafetyReleasedAt *time.Time `json:"safety_released_at,omitempty"`

	State                 string     `json:"state"`
	InvestigationIssueID  *int64     `json:"investigation_issue_id,omitempty"`
	InvestigationAttempts int        `json:"investigation_attempts,omitempty"`
	InvestigatingSince    *time.Time `json:"investigating_since,omitempty"`
	ResolutionIssueID     *int64     `json:"resolution_issue_id,omitempty"`
	DuplicateOfID         *int64     `json:"duplicate_of_id,omitempty"`
	RelatedReportID       *int64     `json:"related_report_id,omitempty"`
	FixedCommitSHA        string     `json:"fixed_commit_sha,omitempty"`
	FixedPRID             *int64     `json:"fixed_pr_id,omitempty"`
	DecidedBy             *int64     `json:"decided_by,omitempty"`
	DecidedAgent          string     `json:"decided_agent,omitempty"`
	DecidedModel          string     `json:"decided_model,omitempty"`
	DecidedEffort         string     `json:"decided_effort,omitempty"`
	DecidedAt             *time.Time `json:"decided_at,omitempty"`
	ResolutionNote        string     `json:"resolution_note,omitempty"`
	ResolutionEvidence    string     `json:"resolution_evidence,omitempty"`

	SightingCount      int        `json:"sighting_count"`
	DistinctSighters   int        `json:"distinct_sighters"`
	FirstSeenAt        time.Time  `json:"first_seen_at"`
	LastSeenAt         time.Time  `json:"last_seen_at"`
	LastSeenCommit     string     `json:"last_seen_commit,omitempty"`
	StaleReason        string     `json:"stale_reason,omitempty"`
	StalenessCheckedAt *time.Time `json:"staleness_checked_at,omitempty"`

	Paths     []Path     `json:"paths,omitempty"`
	Sightings []Sighting `json:"sightings,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// CreateInput holds fields for filing a new bug report.
type CreateInput struct {
	ProjectKey      string
	Title           string
	Symptom         string
	Expected        string
	Evidence        string
	Repro           string
	Hypothesis      string
	Kind            string
	Severity        string
	Confidence      string
	Environment     string
	CommitSHA       string
	Branch          string
	ReleaseVersion  string
	ReporterModel   string
	ReporterEffort  string
	SourceSessionID *int64
	SourceIssueID   *int64
	SourcePRID      *int64
	SourceRequestID *int64
	OriginIssueID   *int64
	OriginDepth     int
	// SystemDedupeKey may ONLY be supplied by internal system actors and must
	// begin with "sys:". Non-system callers supplying it are rejected.
	SystemDedupeKey string
	// InitialSafetyVerdict may only be set to SafetyReleased by direct person
	// or system callers (e.g. person-only Request->Bug conversion).
	InitialSafetyVerdict string
	Paths                []Path
}

// PriorInvalidWarning cites a previously rejected bug report with the same
// server-derived fingerprint without blocking the new filing.
type PriorInvalidWarning struct {
	Ref                string `json:"ref"`
	Code               string `json:"code"`
	ResolutionNote     string `json:"resolution_note,omitempty"`
	ResolutionEvidence string `json:"resolution_evidence,omitempty"`
}

// CreateResult is returned by CreateBugReport.
type CreateResult struct {
	Report       *Report              `json:"report"`
	Deduplicated bool                 `json:"deduplicated,omitempty"`
	Reopened     bool                 `json:"reopened,omitempty"`
	CooldownHit  bool                 `json:"cooldown_hit,omitempty"`
	SightingID   int64                `json:"sighting_id,omitempty"`
	PriorInvalid *PriorInvalidWarning `json:"prior_invalid,omitempty"`
	RegressionOf string               `json:"regression_of,omitempty"`
}

// SightingInput adds a corroborating sighting to an existing bug report.
type SightingInput struct {
	CommitSHA       string
	Branch          string
	Environment     string
	ReporterModel   string
	ReporterEffort  string
	SourceSessionID *int64
	SourceIssueID   *int64
	SourcePRID      *int64
	EvidenceExcerpt string
}

// SightingResult is returned by AddBugReportSighting.
type SightingResult struct {
	Report      *Report   `json:"report"`
	Sighting    *Sighting `json:"sighting,omitempty"`
	CooldownHit bool      `json:"cooldown_hit,omitempty"`
	Reopened    bool      `json:"reopened,omitempty"`
}

// ListFilter filters ListBugReports.
type ListFilter struct {
	ProjectKey    string
	States        []string
	Kind          string
	Severity      string
	SafetyVerdict string
	Query         string
	Limit         int
	Offset        int
}

// MatchPathsInput queries open cleared bug reports touching specific files.
type MatchPathsInput struct {
	ProjectKey string
	Repo       string
	Paths      []string
	Limit      int
}

// PathMatch carries ONLY structural metadata (validated enum values and
// plainNameRE-checked repo/path/symbol) for safe brief surfacing with zero
// untrusted free text (WP-ADR172 §4).
type PathMatch struct {
	ID            int64     `json:"id"`
	Code          string    `json:"code"`
	Ref           string    `json:"ref"`
	Repo          string    `json:"repo,omitempty"`
	Path          string    `json:"path"`
	Symbol        string    `json:"symbol,omitempty"`
	Kind          string    `json:"kind"`
	Severity      string    `json:"severity"`
	Confidence    string    `json:"confidence"`
	SightingCount int       `json:"sighting_count"`
	FirstSeenAt   time.Time `json:"first_seen_at"`
	LastSeenAt    time.Time `json:"last_seen_at"`
}

// SettleInput transitions an active bug report to a terminal outcome
// (confirmed, fixed, duplicate, or invalid).
type SettleInput struct {
	State             string
	ResolutionIssueID *int64
	DuplicateOfID     *int64
	DuplicateOfRef    string
	FixedCommitSHA    string
	FixedPRID         *int64
	Note              string
	Evidence          string
	DecidedModel      string
	DecidedEffort     string
}
