// Package pipeline owns Waypoint's sparse 3-tier quality pipeline configuration
// (system defaults -> user opt-in defaults -> project overrides -> per-repo
// overrides with compare-and-swap versioning) and server-derived check efficacy
// telemetry (WP-2063, WP-2077, WP-ADR167).
//
// It imports only the standard library, internal/lazyre, and internal/core/kernel
// (WP-ADR151).
package pipeline

import "time"

// Check phases and categories recorded in quality_check_runs.
const (
	PhasePreShip = "pre_ship"

	CategoryLLMCheck = "llm_check"

	VerdictPass    = "pass"
	VerdictWarn    = "warn"
	VerdictFail    = "fail"
	VerdictSkipped = "skipped"
	VerdictError   = "error"
)

// Inheritance layer names reported in Provenance.
const (
	SourceSystem  = "system"
	SourceUser    = "user"
	SourceProject = "project"
	SourceRepo    = "repo"
)

// CheckMeta describes one built-in quality check supported by the runtime.
type CheckMeta struct {
	ID           string `json:"id"`
	Label        string `json:"label"`
	EveryRound   bool   `json:"every_round"`
	Expanded     bool   `json:"expanded,omitempty"`
	DefaultModel string `json:"default_model"`
	Description  string `json:"description"`
}

// CheckConfig is the resolved effective setting for one check.
type CheckConfig struct {
	Enabled bool   `json:"enabled"`
	Runs    bool   `json:"runs"`
	Model   string `json:"model,omitempty"`
}

// CheckOverride is a sparse override for one check. Nil fields inherit from the
// layer above so partial saves never zero unrelated settings.
type CheckOverride struct {
	Enabled *bool   `json:"enabled,omitempty"`
	Model   *string `json:"model,omitempty"`
}

// Config is the fully resolved effective pipeline configuration for a
// (user, project, repo) tuple.
type Config struct {
	ExpandedChecks bool                   `json:"expanded_checks"`
	Checks         map[string]CheckConfig `json:"checks"`
}

// ConfigOverride is a sparse patch stored at the user, project, or repo layer.
// Nil fields inherit; explicit non-nil values override (including false to opt out).
type ConfigOverride struct {
	ExpandedChecks *bool                    `json:"expanded_checks,omitempty"`
	Checks         map[string]CheckOverride `json:"checks,omitempty"`
}

// IsEmpty reports whether the override contains no explicit fields.
func (o ConfigOverride) IsEmpty() bool {
	if o.ExpandedChecks != nil {
		return false
	}
	for _, c := range o.Checks {
		if c.Enabled != nil || c.Model != nil {
			return false
		}
	}
	return true
}

// UserDefaults is a person's account-wide opt-in default that applies to all of
// their projects and repositories unless overridden at project or repo scope.
type UserDefaults struct {
	UserID         int64          `json:"user_id"`
	ExpandedChecks bool           `json:"expanded_checks"`
	Overrides      ConfigOverride `json:"overrides"`
	Version        int            `json:"version"`
	UpdatedAt      *time.Time     `json:"updated_at,omitempty"`
}

// SaveUserDefaultsInput updates a user's account-wide defaults with optional CAS.
type SaveUserDefaultsInput struct {
	ExpectedVersion *int            `json:"expected_version,omitempty"`
	ExpandedChecks  *bool           `json:"expanded_checks,omitempty"`
	Overrides       *ConfigOverride `json:"overrides,omitempty"`
}

// SaveOverrideInput updates a project or per-repo sparse override with optional CAS.
type SaveOverrideInput struct {
	ExpectedVersion *int           `json:"expected_version,omitempty"`
	Overrides       ConfigOverride `json:"overrides"`
}

// LayerProvenance reports which tier supplied each effective setting.
type LayerProvenance struct {
	ExpandedChecks string            `json:"expanded_checks"` // system | user | project | repo
	Checks         map[string]string `json:"checks"`          // check_id -> system | user | project | repo
}

// ResolvedPipeline is returned by GET/PUT/DELETE /api/v1/projects/{key}/pipeline.
type ResolvedPipeline struct {
	ProjectID       int64           `json:"project_id"`
	Repo            string          `json:"repo"`
	Source          string          `json:"source"`  // system | user | project | repo
	Version         int             `json:"version"` // version of the active scope (project or repo; 0 if no row)
	Effective       Config          `json:"effective"`
	UserDefaults    UserDefaults    `json:"user_defaults"`
	ProjectOverride ConfigOverride  `json:"project_override"`
	RepoOverride    ConfigOverride  `json:"repo_override"`
	Provenance      LayerProvenance `json:"provenance"`
	RepoOverrides   []string        `json:"repo_overrides"`
	Catalog         []CheckMeta     `json:"catalog"`
	UpdatedAt       *time.Time      `json:"updated_at,omitempty"`
}

// CheckRunRecord is one server-derived row in quality_check_runs.
type CheckRunRecord struct {
	ID             int64     `json:"id"`
	ProjectID      int64     `json:"project_id"`
	Repo           string    `json:"repo,omitempty"`
	IssueID        *int64    `json:"issue_id,omitempty"`
	IssueKey       string    `json:"issue_key,omitempty"`
	AuditID        *int64    `json:"audit_id,omitempty"`
	HelperRunID    *int64    `json:"helper_run_id,omitempty"`
	Phase          string    `json:"phase"`
	Category       string    `json:"category"`
	CheckName      string    `json:"check_name"`
	Model          string    `json:"model,omitempty"`
	Verdict        string    `json:"verdict"`
	FindingsCount  int       `json:"findings_count"`
	ConfirmedCount int       `json:"confirmed_count"`
	FixedCount     int       `json:"fixed_count"`
	RejectedCount  int       `json:"rejected_count"`
	CostUSD        float64   `json:"cost_usd"`
	DurationMS     int64     `json:"duration_ms"`
	Summary        string    `json:"summary,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// AuditCheckMarkCounts holds recomputed author-settled counts per check name for an audit.
type AuditCheckMarkCounts struct {
	Fixed    int
	Rejected int
}

// CheckEfficacyStat summarizes server-derived performance for one (check_name, model) slice.
type CheckEfficacyStat struct {
	CheckName        string  `json:"check_name"`
	Phase            string  `json:"phase"`
	Category         string  `json:"category"`
	Model            string  `json:"model"`
	Runs             int     `json:"runs"`
	Passed           int     `json:"passed"`
	Warned           int     `json:"warned"`
	Failed           int     `json:"failed"`
	Skipped          int     `json:"skipped"`
	Errors           int     `json:"errors"`
	Findings         int     `json:"findings"`
	Confirmed        int     `json:"confirmed"`
	Fixed            int     `json:"fixed"`
	Rejected         int     `json:"rejected"`
	ConfirmationRate float64 `json:"confirmation_rate"` // confirmed / findings (verifier precision)
	SettledPrecision float64 `json:"settled_precision"` // fixed / (fixed + rejected) (author-settled precision)
	PriorWeight      float64 `json:"prior_weight"`      // Beta(1+held, 1+miss) Bayesian prior
	AvgMS            float64 `json:"avg_ms"`
	TotalCostUSD     float64 `json:"total_cost_usd"`
}

// EfficacyAlarm flags a check with high error rate or low settled precision.
type EfficacyAlarm struct {
	Severity string `json:"severity"` // high | medium
	Kind     string `json:"kind"`     // check_errors | low_precision
	Target   string `json:"target"`
	Message  string `json:"message"`
}

// EfficacyReport is returned by GET /api/v1/projects/{key}/pipeline/efficacy.
type EfficacyReport struct {
	Days         int                 `json:"days"`
	Repo         string              `json:"repo,omitempty"`
	TotalRuns    int                 `json:"total_runs"`
	TotalCostUSD float64             `json:"total_cost_usd"`
	ByCheck      []CheckEfficacyStat `json:"by_check"`
	Alarms       []EfficacyAlarm     `json:"alarms"`
}
