// Package pipeline owns Waypoint's sparse 3-tier quality pipeline configuration
// (system defaults -> user opt-in defaults -> project overrides -> per-repo
// overrides with compare-and-swap versioning), deterministic pre-ship gates,
// 8-domain WP-2064 diff profiling & test taxonomy, tiered WP-2068 LLM check
// prompts & finding aggregation, and server-derived efficacy telemetry
// (WP-2063, WP-2077, WP-2069, WP-2064, WP-2068, WP-2066, WP-ADR167).
//
// It imports only the standard library, internal/lazyre, and internal/core/kernel
// (WP-ADR151).
package pipeline

import "time"

// Check phases, categories, tiers, diff types, modes, and verdicts.
const (
	PhasePreTask = "pre_task"
	PhasePreShip = "pre_ship"

	CategoryLLMCheck      = "llm_check"
	CategoryDeterministic = "deterministic"
	CategoryMultiModel    = "multi_model"
	CategoryPreTask       = "pre_task"
	CategoryPreTaskCustom = "pre_task_custom"

	TierMechanical   = "mechanical"
	TierJudgment     = "judgment"
	TierTwoStage     = "two_stage"
	TierProposeJudge = "propose_judge"

	ModeOff   = "off"
	ModeWarn  = "warn"
	ModeBlock = "block"

	DiffCode       = "code"
	DiffDocsOnly   = "docs_only"
	DiffConfigOnly = "config_only"
	DiffTestsOnly  = "tests_only"
	DiffMixed      = "mixed"

	VerdictPass    = "pass"
	VerdictWarn    = "warn"
	VerdictFail    = "fail"
	VerdictSkipped = "skipped"
	VerdictError   = "error"
)

// Pre-task execution phases and built-in block kinds (WP-2075).
const (
	PreTaskPhasePreLaunch    = "pre_launch"
	PreTaskPhasePostWorktree = "post_worktree"

	PreTaskGitSync        = "git_sync"
	PreTaskStackBase      = "stack_base_detect"
	PreTaskPrepRefresh    = "prep_refresh"
	PreTaskContextMetrics = "context_metrics_refresh"
	PreTaskCustomCommand  = "custom_command"
)

// TrustStatus values for custom pre-task commands (WP-2075, C2).
const (
	TrustOwnerAuthorized  = "owner_authorized"
	TrustRevokedAuthor    = "revoked_author"
	TrustViewerNotAllowed = "viewer_not_allowed"
	TrustRepoNotAttached  = "repo_not_attached"
	TrustLocalTrusted     = "local_trusted"
	TrustLocalUntrusted   = "local_untrusted"
)

// Inheritance layer names reported in Provenance.
const (
	SourceSystem  = "system"
	SourceUser    = "user"
	SourceProject = "project"
	SourceRepo    = "repo"
)

// CheckMeta describes one built-in LLM quality check supported by the runtime.
type CheckMeta struct {
	ID                string   `json:"id"`
	Label             string   `json:"label"`
	EveryRound        bool     `json:"every_round"`
	Expanded          bool     `json:"expanded,omitempty"`
	Tier              string   `json:"tier"`
	DefaultModel      string   `json:"default_model"`
	DefaultJudgeModel string   `json:"default_judge_model,omitempty"`
	DiffTypes         []string `json:"diff_types,omitempty"`   // empty = applies to all diff types
	HumanOnly         bool     `json:"human_only,omitempty"`   // runs only on human-filed tasks
	ServerSide        bool     `json:"server_side,omitempty"`  // runs on the Waypoint server rather than the Claude runner panel
	CrossFamily       bool     `json:"cross_family,omitempty"` // enforces a separate model family from the authoring session
	Description       string   `json:"description"`
}

// DeterministicMeta describes one built-in zero-token deterministic pre-ship check.
type DeterministicMeta struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	DefaultMode string `json:"default_mode"` // off | warn | block
	Description string `json:"description"`
}

// CheckConfig is the resolved effective setting for one LLM check.
type CheckConfig struct {
	Enabled    bool   `json:"enabled"`
	Runs       bool   `json:"runs"`
	Model      string `json:"model,omitempty"`
	JudgeModel string `json:"judge_model,omitempty"`
}

// CheckOverride is a sparse override for one LLM check. Nil fields inherit from
// the layer above so partial saves never zero unrelated settings.
type CheckOverride struct {
	Enabled    *bool   `json:"enabled,omitempty"`
	Model      *string `json:"model,omitempty"`
	JudgeModel *string `json:"judge_model,omitempty"`
}

// DeterministicConfig is the resolved setting for one deterministic pre-ship gate.
type DeterministicConfig struct {
	Mode    string   `json:"mode"`               // off | warn | block
	UIGlobs []string `json:"ui_globs,omitempty"` // optional custom path globs for ui_screenshots
}

// DeterministicOverride is a sparse override for one deterministic pre-ship gate.
type DeterministicOverride struct {
	Mode    *string   `json:"mode,omitempty"`
	UIGlobs *[]string `json:"ui_globs,omitempty"`
}

// LoopPolicy controls pre-PR adversarial review loop limits and stop thresholds
// enforced by reviewAgain (WP-2068, WP-2066).
type LoopPolicy struct {
	MaxRounds     int     `json:"max_rounds"`
	YieldFloor    float64 `json:"yield_floor"`
	NeedBase      int     `json:"need_base"`
	NeedGrowth    int     `json:"need_growth"`
	DisableProbes bool    `json:"disable_probes"`
}

// LoopPolicyOverride is a sparse override for LoopPolicy.
type LoopPolicyOverride struct {
	MaxRounds     *int     `json:"max_rounds,omitempty"`
	YieldFloor    *float64 `json:"yield_floor,omitempty"`
	NeedBase      *int     `json:"need_base,omitempty"`
	NeedGrowth    *int     `json:"need_growth,omitempty"`
	DisableProbes *bool    `json:"disable_probes,omitempty"`
}

// IsEmpty reports whether the loop override sets no fields.
func (o *LoopPolicyOverride) IsEmpty() bool {
	if o == nil {
		return true
	}
	return o.MaxRounds == nil && o.YieldFloor == nil && o.NeedBase == nil && o.NeedGrowth == nil && o.DisableProbes == nil
}

// AggregatorConfig controls panel finding deduplication, ranking, and cap
// enforced before findings reach the main agent (WP-2068).
type AggregatorConfig struct {
	MaxFindings int `json:"max_findings"`
}

// AggregatorOverride is a sparse override for AggregatorConfig.
type AggregatorOverride struct {
	MaxFindings *int `json:"max_findings,omitempty"`
}

// IsEmpty reports whether the aggregator override sets no fields.
func (o *AggregatorOverride) IsEmpty() bool {
	return o == nil || o.MaxFindings == nil
}

// MultiModelConfig controls multi-model adversarial reviews across model
// families (grok, claude, gemini, mistral, deepseek) and OpenLLMs /feedback
// reporting (WP-2067, WP-ADR167).
type MultiModelConfig struct {
	Enabled              bool              `json:"enabled"`
	Families             []string          `json:"families"`
	FamilyTargets        map[string]string `json:"family_targets,omitempty"`
	TriggerStakes        []string          `json:"trigger_stakes"`
	FirstRoundOnly       bool              `json:"first_round_only"`
	MaxConcurrentGateway int               `json:"max_concurrent_gateway"`
	ReportOpenLLMs       bool              `json:"report_openllms"`
}

// MultiModelOverride is a sparse override for MultiModelConfig.
type MultiModelOverride struct {
	Enabled              *bool              `json:"enabled,omitempty"`
	Families             *[]string          `json:"families,omitempty"`
	FamilyTargets        map[string]*string `json:"family_targets,omitempty"`
	TriggerStakes        *[]string          `json:"trigger_stakes,omitempty"`
	FirstRoundOnly       *bool              `json:"first_round_only,omitempty"`
	MaxConcurrentGateway *int               `json:"max_concurrent_gateway,omitempty"`
	ReportOpenLLMs       *bool              `json:"report_openllms,omitempty"`
}

// IsEmpty reports whether the multi-model override sets no fields.
func (o *MultiModelOverride) IsEmpty() bool {
	if o == nil {
		return true
	}
	if o.Enabled != nil || o.Families != nil || o.TriggerStakes != nil || o.FirstRoundOnly != nil || o.MaxConcurrentGateway != nil || o.ReportOpenLLMs != nil {
		return false
	}
	for _, v := range o.FamilyTargets {
		if v != nil {
			return false
		}
	}
	return true
}

// PreTaskBlockMeta describes one built-in pre-task step supported by the runtime.
type PreTaskBlockMeta struct {
	ID                string `json:"id"`
	Kind              string `json:"kind"`
	Label             string `json:"label"`
	DefaultPhase      string `json:"default_phase"`
	DefaultEnabled    bool   `json:"default_enabled"`
	DefaultStaleHours int    `json:"default_stale_hours,omitempty"`
	DefaultTimeoutSec int    `json:"default_timeout_sec"`
	Description       string `json:"description"`
}

// PreTaskBlock is a resolved effective pre-task step (built-in or custom command).
type PreTaskBlock struct {
	ID            string `json:"id"`
	Kind          string `json:"kind"`
	Label         string `json:"label"`
	Phase         string `json:"phase"`
	Enabled       bool   `json:"enabled"`
	Blocking      bool   `json:"blocking,omitempty"`
	StaleHours    int    `json:"stale_hours,omitempty"`
	TimeoutSec    int    `json:"timeout_sec,omitempty"`
	Command       string `json:"command,omitempty"`
	CommandSHA256 string `json:"command_sha256,omitempty"`
	Source        string `json:"source,omitempty"`
	// Trust metadata populated by GetPreTaskPlan for custom_command blocks (C2).
	AuthorID     int64  `json:"-"`
	Authorized   bool   `json:"authorized,omitempty"`
	TrustStatus  string `json:"trust_status,omitempty"`
	TrustReason  string `json:"trust_reason,omitempty"`
	ConfiguredBy string `json:"configured_by,omitempty"`
}

// EffectivePhase returns the canonical phase for b so default-phase custom
// commands always run in post_worktree and never fall through (WP-2075, H10).
func (b PreTaskBlock) EffectivePhase() string {
	switch b.Phase {
	case PreTaskPhasePreLaunch, PreTaskPhasePostWorktree:
		return b.Phase
	}
	if b.Kind == PreTaskCustomCommand {
		return PreTaskPhasePostWorktree
	}
	return PreTaskPhasePreLaunch
}

// PreTaskBlockOverride is a sparse override for one built-in pre-task block.
type PreTaskBlockOverride struct {
	Enabled    *bool `json:"enabled,omitempty"`
	Blocking   *bool `json:"blocking,omitempty"`
	StaleHours *int  `json:"stale_hours,omitempty"`
	TimeoutSec *int  `json:"timeout_sec,omitempty"`
}

// CustomPreTaskCommand is an owner-configured shell command run during pre-task
// preparation once authorized by an active project owner and trusted locally on
// the runner (WP-2075, C2).
type CustomPreTaskCommand struct {
	ID         string `json:"id"`
	Label      string `json:"label,omitempty"`
	Phase      string `json:"phase,omitempty"` // "" or "post_worktree" (default) | "pre_launch"
	Command    string `json:"command"`
	Enabled    bool   `json:"enabled"`
	Blocking   bool   `json:"blocking,omitempty"`
	TimeoutSec int    `json:"timeout_sec,omitempty"`
	// AuthorID is server-managed: the user ID of the project owner who authored
	// or last modified this specific command (audit 2455.10). Unrelated saves
	// by another owner preserve AuthorID so a demoted owner's command is never
	// silently re-authorized.
	AuthorID int64 `json:"author_id,omitempty"`
}

// PreTaskPlan is returned by GET /api/v1/projects/{key}/pipeline/pre-task/{issueKey}.
type PreTaskPlan struct {
	ProjectKey      string         `json:"project_key"`
	IssueKey        string         `json:"issue_key"`
	Repo            string         `json:"repo,omitempty"`
	Blocks          []PreTaskBlock `json:"blocks"`
	RecommendedBase string         `json:"recommended_base,omitempty"`
	StackPRNumber   int            `json:"stack_pr_number,omitempty"`
	StackPRTitle    string         `json:"stack_pr_title,omitempty"`
	StackReason     string         `json:"stack_reason,omitempty"`
	PrepMissing     bool           `json:"prep_missing,omitempty"`
	PrepStale       bool           `json:"prep_stale,omitempty"`
	PrepReason      string         `json:"prep_reason,omitempty"`
	BaselineNotes   []string       `json:"baseline_notes"`
}

// RecordPreTaskRunInput is posted by a runner to record and audit one pre-task
// step execution against an issue (WP-2075).
type RecordPreTaskRunInput struct {
	Repo          string `json:"repo,omitempty"`
	BlockID       string `json:"block_id"`
	Phase         string `json:"phase,omitempty"`
	Verdict       string `json:"verdict"`
	DurationMS    int64  `json:"duration_ms"`
	Summary       string `json:"summary,omitempty"`
	CommandSHA256 string `json:"command_sha256,omitempty"`
	RunnerName    string `json:"runner_name,omitempty"`
	TrustStatus   string `json:"trust_status,omitempty"`
}

// Config is the fully resolved effective pipeline configuration for a
// (user, project, repo) tuple.
type Config struct {
	ExpandedChecks bool                           `json:"expanded_checks"`
	Checks         map[string]CheckConfig         `json:"checks"`
	Deterministic  map[string]DeterministicConfig `json:"deterministic"`
	Loop           LoopPolicy                     `json:"loop"`
	Aggregator     AggregatorConfig               `json:"aggregator"`
	MultiModel     MultiModelConfig               `json:"multi_model"`
	PreTask        []PreTaskBlock                 `json:"pre_task"`
}

// ConfigOverride is a sparse patch stored at the user, project, or repo layer.
// Nil fields inherit; explicit non-nil values override (including false to opt out).
type ConfigOverride struct {
	ExpandedChecks *bool                            `json:"expanded_checks,omitempty"`
	Checks         map[string]CheckOverride         `json:"checks,omitempty"`
	Deterministic  map[string]DeterministicOverride `json:"deterministic,omitempty"`
	Loop           *LoopPolicyOverride              `json:"loop,omitempty"`
	Aggregator     *AggregatorOverride              `json:"aggregator,omitempty"`
	MultiModel     *MultiModelOverride              `json:"multi_model,omitempty"`
	PreTask        map[string]PreTaskBlockOverride  `json:"pre_task,omitempty"`
	CustomPreTask  []CustomPreTaskCommand           `json:"custom_pre_task,omitempty"`
}

// IsEmpty reports whether the override contains no explicit fields.
func (o ConfigOverride) IsEmpty() bool {
	if o.ExpandedChecks != nil || len(o.CustomPreTask) > 0 {
		return false
	}
	for _, c := range o.Checks {
		if c.Enabled != nil || c.Model != nil || c.JudgeModel != nil {
			return false
		}
	}
	for _, d := range o.Deterministic {
		if d.Mode != nil || d.UIGlobs != nil {
			return false
		}
	}
	if !o.Loop.IsEmpty() || !o.Aggregator.IsEmpty() || !o.MultiModel.IsEmpty() {
		return false
	}
	for _, p := range o.PreTask {
		if p.Enabled != nil || p.Blocking != nil || p.StaleHours != nil || p.TimeoutSec != nil {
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
	Deterministic  map[string]string `json:"deterministic"`   // det_id -> system | user | project | repo
	Loop           string            `json:"loop"`            // system | user | project | repo
	Aggregator     string            `json:"aggregator"`      // system | user | project | repo
	MultiModel     string            `json:"multi_model"`     // system | user | project | repo
	PreTask        map[string]string `json:"pre_task"`        // block_id -> system | user | project | repo
}

// ResolvedPipeline is returned by GET/PUT/DELETE /api/v1/projects/{key}/pipeline.
type ResolvedPipeline struct {
	ProjectID            int64               `json:"project_id"`
	Repo                 string              `json:"repo"`
	Source               string              `json:"source"`  // system | user | project | repo
	Version              int                 `json:"version"` // version of the active scope (project or repo; 0 if no row)
	Effective            Config              `json:"effective"`
	UserDefaults         UserDefaults        `json:"user_defaults"`
	ProjectOverride      ConfigOverride      `json:"project_override"`
	RepoOverride         ConfigOverride      `json:"repo_override"`
	Provenance           LayerProvenance     `json:"provenance"`
	RepoOverrides        []string            `json:"repo_overrides"`
	Catalog              []CheckMeta         `json:"catalog"`
	DeterministicCatalog []DeterministicMeta `json:"deterministic_catalog"`
	PreTaskCatalog       []PreTaskBlockMeta  `json:"pre_task_catalog"`
	UpdatedAt            *time.Time          `json:"updated_at,omitempty"`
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
	JudgeModel     string    `json:"judge_model,omitempty"`
	DiffType       string    `json:"diff_type,omitempty"`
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

// ListCheckRunsFilter narrows server-side quality_check_runs queries so repo
// scopes, efficacy drill-down slices, and search filters never truncate behind
// unrelated rows (WP-2078).
type ListCheckRunsFilter struct {
	IssueID    int64
	IssueKey   string // resolved & project-scoped by Service.ListCheckRunsFiltered
	Repo       string
	Phase      string
	Category   string
	CheckName  string
	Verdict    string
	Model      *string // nil = any; non-nil = exact match (including "")
	JudgeModel *string // nil = any; non-nil = exact match (including "")
	DiffType   *string // nil = any; non-nil = exact match (including "")
	Query      string  // case-insensitive substring on issue_key, check_name, model, summary
	Days       int     // >0 restricts created_at >= now - days*24h
	Limit      int     // default 50; max 200 (or 500 when IssueID > 0)
}

// AuditCheckMarkCounts holds recomputed author-settled counts per check name for an audit.
type AuditCheckMarkCounts struct {
	Fixed    int
	Rejected int
}

// CheckEfficacyStat summarizes server-derived performance for one
// (check_name, phase, category, model, judge_model, diff_type) slice.
type CheckEfficacyStat struct {
	CheckName        string  `json:"check_name"`
	Phase            string  `json:"phase"`
	Category         string  `json:"category"`
	Model            string  `json:"model"`
	JudgeModel       string  `json:"judge_model,omitempty"`
	DiffType         string  `json:"diff_type,omitempty"`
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
