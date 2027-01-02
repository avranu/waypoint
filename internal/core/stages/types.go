// Package stages implements Waypoint's adaptive, blind structured multi-stage
// workflow engine (WP-2076): strategy selection (one-shot vs structured),
// per-project & per-repo strategy configuration, Reflexion ledger persistence,
// blind stage prompt construction, and strategy outcome measurement.
//
// Per WP-ADR151, this package imports only the standard library,
// internal/lazyre, and internal/core/kernel.
package stages

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

// Strategy selection modes.
const (
	StrategyAdaptive   = "adaptive"
	StrategyOneshot    = "oneshot"
	StrategyStructured = "structured"
)

// Stage execution states.
const (
	StatePending   = "pending"
	StateWorking   = "working"
	StateReviewing = "reviewing"
	StateRevising  = "revising"
	StateDone      = "done"
	StateSkipped   = "skipped"
	StateFallback  = "fallback"
	StateFailed    = "failed"
	StateAborted   = "aborted"
)

// IsActive reports whether state is an in-flight stage execution state.
func IsActive(state string) bool {
	return state == StatePending || state == StateWorking || state == StateReviewing || state == StateRevising
}

// AutoRecoveredStageReasonPrefix marks structured stage batches that were
// autonomously archived when a fresh session reclaimed a stale failed stage (WP-2353).
const AutoRecoveredStageReasonPrefix = "auto-recovered stale failed stage"

// Strategy decision outcomes recorded for evidence-based efficacy tracking.
const (
	OutcomeShipped  = "shipped"
	OutcomeAborted  = "aborted"
	OutcomeFailed   = "failed"
	OutcomeReleased = "released"
)

// Configuration provenance sources.
const (
	SourceSystem  = "system"
	SourceProject = "project"
	SourceRepo    = "repo"
)

// Event kinds emitted on mutations.
const (
	EvConfigUpdated = "structured.config_updated"
	EvStageUpdated  = "structured.stage_updated"

	// DefaultMaxReviewRounds and DefaultFirstReviewModel are the shared default
	// stage review settings used across config defaults, validation, and runtime (2465.41).
	DefaultMaxReviewRounds  = 3
	DefaultFirstReviewModel = "cursor/grok-4.7-high"
)

// StageSpec defines one configurable stage in a structured workflow.
type StageSpec struct {
	ID                  string `json:"id"`
	Name                string `json:"name"`
	Enabled             bool   `json:"enabled"`
	FreshSession        bool   `json:"fresh_session"`
	Blind               bool   `json:"blind"`
	AllowRedTests       bool   `json:"allow_red_tests,omitempty"`
	NonDiffReview       bool   `json:"non_diff_review,omitempty"`
	FromWorkflow        bool   `json:"from_workflow,omitempty"`
	StageAgent          string `json:"stage_agent,omitempty"`
	Instructions        string `json:"instructions"`
	DoneCondition       string `json:"done_condition,omitempty"`
	ReviewEnabled       bool   `json:"review_enabled"`
	FirstReviewModel    string `json:"first_review_model,omitempty"`
	FollowupReviewModel string `json:"followup_review_model,omitempty"`
	MaxReviewRounds     int    `json:"max_review_rounds"`
}

// StrategyConfig controls adaptive selection between autonomous one-shot
// execution and a blind structured multi-stage workflow.
type StrategyConfig struct {
	Mode                   string      `json:"mode"` // adaptive | oneshot | structured
	RiskThreshold          float64     `json:"risk_threshold"`
	EscalateOnPriorFailure bool        `json:"escalate_on_prior_failure"`
	EscalateOnSubtasks     bool        `json:"escalate_on_subtasks"`
	EscalateOnHighRisk     bool        `json:"escalate_on_high_risk"`
	MatchQuery             string      `json:"match_query,omitempty"`
	Stages                 []StageSpec `json:"stages"`
}

// SaveConfigInput saves a project-level or per-repo StrategyConfig with optional CAS.
type SaveConfigInput struct {
	ExpectedVersion *int           `json:"expected_version,omitempty"`
	Config          StrategyConfig `json:"config"`
}

// ResolvedConfig reports the active StrategyConfig for a (project, repo) pair.
type ResolvedConfig struct {
	ProjectID     int64          `json:"project_id"`
	Repo          string         `json:"repo"`
	Source        string         `json:"source"` // system | project | repo
	Version       int            `json:"version"`
	Config        StrategyConfig `json:"config"`
	RepoOverrides []string       `json:"repo_overrides"`
	UpdatedAt     *time.Time     `json:"updated_at,omitempty"`
}

// StrategySignals holds real, project-scoped signals gathered for an issue.
type StrategySignals struct {
	IssueKey         string `json:"issue_key"`
	IssueType        string `json:"issue_type"`
	Category         string `json:"category,omitempty"`
	Priority         string `json:"priority"`
	DescriptionLen   int    `json:"description_len"`
	SubtaskCount     int    `json:"subtask_count"`
	ProvenanceRisk   string `json:"provenance_risk"` // low | medium | high
	PriorFailedRuns  int    `json:"prior_failed_runs"`
	PriorReleases    int    `json:"prior_releases"`
	PriorReopens     int    `json:"prior_reopens"`
	PrepHotspots     int    `json:"prep_hotspots"`
	PrepMaxImporters int    `json:"prep_max_importers"`
	PrepEscapes      int    `json:"prep_escapes"`
	HasSensitiveArea bool   `json:"has_sensitive_area"`
	QueryMatched     bool   `json:"query_matched,omitempty"`
	ExplicitOverride string `json:"explicit_override,omitempty"` // oneshot | structured | ""
	OverrideSource   string `json:"override_source,omitempty"`   // person | agent:<id> | automation | rule | system
}

// StrategyDecision is the recorded result of evaluating an issue's strategy.
type StrategyDecision struct {
	ID            int64           `json:"id,omitempty"`
	ProjectID     int64           `json:"project_id,omitempty"`
	IssueID       int64           `json:"issue_id,omitempty"`
	IssueKey      string          `json:"issue_key"`
	Repo          string          `json:"repo,omitempty"`
	Strategy      string          `json:"strategy"` // oneshot | structured
	RiskScore     float64         `json:"risk_score"`
	Reasons       []string        `json:"reasons"`
	OverrideBy    string          `json:"override_by,omitempty"`
	Signals       StrategySignals `json:"signals"`
	Stages        []StageSpec     `json:"stages,omitempty"`
	Outcome       string          `json:"outcome,omitempty"`
	ReviewRounds  int             `json:"review_rounds,omitempty"`
	FindingsTotal int             `json:"findings_total,omitempty"`
	DecidedAt     time.Time       `json:"decided_at,omitempty"`
	CompletedAt   *time.Time      `json:"completed_at,omitempty"`
}

// ReflexionEntry is one private review-round record persisted on a stage run
// and injected back into the revision prompt when the stage loops.
type ReflexionEntry struct {
	Round      int      `json:"round"`
	Kind       string   `json:"kind,omitempty"`     // "", "arbiter", or "arbiter_wait" (transient backoff metadata)
	Decision   string   `json:"decision,omitempty"` // "pass", "retry", "fallback_ship", "fail"
	Model      string   `json:"model,omitempty"`
	AuditID    int64    `json:"audit_id,omitempty"`
	Findings   int      `json:"findings"`
	Notes      []string `json:"notes,omitempty"`
	At         int64    `json:"at"`
	RetryAfter int64    `json:"retry_after,omitempty"` // unix ms before retrying an arbiter_wait entry
}

// StageRun is one persisted stage row for an issue's structured workflow.
type StageRun struct {
	ID                  int64            `json:"id"`
	ProjectID           int64            `json:"project_id"`
	IssueID             int64            `json:"issue_id"`
	DecisionID          *int64           `json:"decision_id,omitempty"`
	Repo                string           `json:"repo,omitempty"`
	StageIndex          int              `json:"stage_index"`
	StageID             string           `json:"stage_id"`
	StageName           string           `json:"stage_name"`
	State               string           `json:"state"`
	FreshSession        bool             `json:"fresh_session"`
	Blind               bool             `json:"blind"`
	AllowRedTests       bool             `json:"allow_red_tests,omitempty"`
	NonDiffReview       bool             `json:"non_diff_review,omitempty"`
	FromWorkflow        bool             `json:"from_workflow,omitempty"`
	StageAgent          string           `json:"stage_agent,omitempty"`
	ReviewEnabled       bool             `json:"review_enabled"`
	FirstReviewModel    string           `json:"first_review_model,omitempty"`
	FollowupReviewModel string           `json:"followup_review_model,omitempty"`
	DoneCondition       string           `json:"done_condition,omitempty"`
	Instructions        string           `json:"instructions,omitempty"`
	ReviewRound         int              `json:"review_round"`
	MaxRounds           int              `json:"max_rounds"`
	AuditID             *int64           `json:"audit_id,omitempty"`
	SessionID           *int64           `json:"session_id,omitempty"`
	AuthorSessionID     *int64           `json:"author_session_id,omitempty"`
	Branch              string           `json:"branch,omitempty"`
	Worktree            string           `json:"worktree,omitempty"`
	ArtifactRef         string           `json:"artifact_ref,omitempty"`
	LastSummary         string           `json:"last_summary,omitempty"`
	Reflexion           []ReflexionEntry `json:"reflexion,omitempty"`
	// ActionHint is a computed, non-persisted CLI guidance hint ("stage_done",
	// "ship", or "ship_review") populated on sanitized blind stage views so
	// `wp stage status` matches the server gate without leaking blind metadata.
	ActionHint string     `json:"action_hint,omitempty"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

// EffectiveAuthorSessionID returns the session ID that authored or submitted
// this stage: AuthorSessionID when recorded (surviving unbind during reviewing
// or failed states), falling back to SessionID (WP-2679).
func (r StageRun) EffectiveAuthorSessionID() int64 {
	if r.AuthorSessionID != nil && *r.AuthorSessionID > 0 {
		return *r.AuthorSessionID
	}
	if r.SessionID != nil && *r.SessionID > 0 {
		return *r.SessionID
	}
	return 0
}

// ActiveWorktree identifies a worktree/branch currently owned by an active
// structured workflow stage so sweep/tidy preserves it between clean sessions.
type ActiveWorktree struct {
	IssueID   int64  `json:"issue_id"`
	IssueKey  string `json:"issue_key"`
	StageID   string `json:"stage_id"`
	State     string `json:"state"`
	Branch    string `json:"branch,omitempty"`
	Worktree  string `json:"worktree,omitempty"`
	ProjectID int64  `json:"project_id"`
}

// StrategyBucket summarizes measured outcomes for one strategy ("oneshot" or "structured").
type StrategyBucket struct {
	Strategy        string  `json:"strategy"`
	Total           int     `json:"total"`
	Shipped         int     `json:"shipped"`
	Failed          int     `json:"failed"`
	Aborted         int     `json:"aborted"`
	Released        int     `json:"released"`
	InFlight        int     `json:"in_flight"`
	ShipRate        float64 `json:"ship_rate"`
	AvgRiskScore    float64 `json:"avg_risk_score"`
	AvgReviewRounds float64 `json:"avg_review_rounds"`
	TotalFindings   int     `json:"total_findings"`
}

// OutcomeReport compares evidence-based outcomes across strategies over a window.
type OutcomeReport struct {
	Days    int              `json:"days"`
	Repo    string           `json:"repo,omitempty"`
	Total   int              `json:"total"`
	Buckets []StrategyBucket `json:"buckets"`
}

// WorkflowStepSpec mirrors the structured-execution fields on core.WorkflowStep
// without importing internal/core (WP-ADR151).
type WorkflowStepSpec struct {
	Name                string
	Agent               string
	Instructions        string
	FreshSession        bool
	Blind               bool
	ReviewEnabled       bool
	FirstReviewModel    string
	FollowupReviewModel string
	MaxReviewRounds     int
	DoneCondition       string
}

// DefaultConfig returns Waypoint's sensible default adaptive 5-stage configuration:
// routine tasks stay autonomous one-shot, while high-risk / complex / previously-failed
// tasks run through 5 blind stages with a competent Round 1 reviewer.
func DefaultConfig() StrategyConfig {
	return StrategyConfig{
		Mode:                   StrategyAdaptive,
		RiskThreshold:          4.0,
		EscalateOnPriorFailure: true,
		EscalateOnSubtasks:     true,
		EscalateOnHighRisk:     true,
		Stages: []StageSpec{
			{
				ID:               "plan",
				Name:             "Plan",
				Enabled:          true,
				FreshSession:     true,
				Blind:            true,
				NonDiffReview:    true,
				ReviewEnabled:    true,
				FirstReviewModel: DefaultFirstReviewModel,
				MaxReviewRounds:  DefaultMaxReviewRounds,
				Instructions:     "Analyze the issue, read the relevant files, and produce a complete, concrete implementation plan covering architecture, edge cases, risks, files to change, and explicit verification criteria. Record the plan in a linked plan page or pass it via `--plan FILE`. Do not implement production code yet.",
				DoneCondition:    "A thorough, verified plan covering scope, edge cases, risks, and explicit acceptance checks is recorded and ready to execute.",
			},
			{
				ID:               "tdd_tests",
				Name:             "Failing TDD Tests",
				Enabled:          true,
				FreshSession:     true,
				Blind:            true,
				AllowRedTests:    true,
				ReviewEnabled:    true,
				FirstReviewModel: DefaultFirstReviewModel,
				MaxReviewRounds:  DefaultMaxReviewRounds,
				Instructions:     "Following the plan, write behavioral tests against the public/package surface that specify the required behavior and fail cleanly on the current code before implementation. Commit and push the failing tests on a feature branch without implementing the fix yet.",
				DoneCondition:    "Behavioral tests compile cleanly, fail for the exact missing behavior (not syntax or setup errors), and are committed and pushed on the branch.",
			},
			{
				ID:               "implement",
				Name:             "Implement",
				Enabled:          true,
				FreshSession:     true,
				Blind:            true,
				ReviewEnabled:    true,
				FirstReviewModel: DefaultFirstReviewModel,
				MaxReviewRounds:  DefaultMaxReviewRounds,
				Instructions:     "Implement the full solution completely against the plan and make all tests and quality checks pass without shortcuts, placeholders, or partial work. Commit and push the complete implementation on the branch.",
				DoneCondition:    "All plan requirements are implemented cleanly, all existing and new tests pass, scoped checks succeed, and commits are pushed on the branch.",
			},
			{
				ID:               "test_coverage",
				Name:             "Full Test Coverage",
				Enabled:          true,
				FreshSession:     true,
				Blind:            true,
				ReviewEnabled:    true,
				FirstReviewModel: DefaultFirstReviewModel,
				MaxReviewRounds:  DefaultMaxReviewRounds,
				Instructions:     "Audit the implementation and add complete test coverage for edge cases, error paths, authorization boundaries, concurrency, and regressions. Verify all tests pass and commit and push them on the branch.",
				DoneCondition:    "Every new code path, boundary condition, and error case has passing behavioral test coverage pushed on the branch.",
			},
			{
				ID:              "ship",
				Name:            "Verify & Ship",
				Enabled:         true,
				FreshSession:    true,
				Blind:           true,
				ReviewEnabled:   false,
				MaxReviewRounds: 1,
				Instructions:    "Verify the branch completely against the issue's acceptance criteria, run the full required checks, and ship via `wp ship`.",
				DoneCondition:   "All checks pass cleanly and the pull request is opened via `wp ship`.",
			},
		},
	}
}

// NormalizeRepo canonicalizes a repository slug ("Owner/Repo" -> "owner/repo").
func NormalizeRepo(repo string) string {
	return strings.ToLower(strings.TrimSpace(repo))
}

// EnabledStages returns the enabled StageSpecs in order.
func EnabledStages(stages []StageSpec) []StageSpec {
	out := make([]StageSpec, 0, len(stages))
	for _, st := range stages {
		if st.Enabled {
			out = append(out, st)
		}
	}
	return out
}

// ValidateConfig checks and normalizes a StrategyConfig before persisting.
func ValidateConfig(in StrategyConfig) (StrategyConfig, error) {
	cfg := in
	cfg.Mode = strings.ToLower(strings.TrimSpace(cfg.Mode))
	if cfg.Mode == "" {
		cfg.Mode = StrategyAdaptive
	}
	if !slices.Contains([]string{StrategyAdaptive, StrategyOneshot, StrategyStructured}, cfg.Mode) {
		return cfg, kernel.Invalid("strategy mode must be one of adaptive, oneshot, structured")
	}
	if cfg.RiskThreshold < 0 || cfg.RiskThreshold > 50 {
		return cfg, kernel.Invalid("risk_threshold must be between 0 and 50")
	}
	if cfg.RiskThreshold == 0 {
		cfg.RiskThreshold = 4.0
	}
	cfg.MatchQuery = strings.TrimSpace(cfg.MatchQuery)
	if len(cfg.MatchQuery) > 500 {
		return cfg, kernel.Invalid("match_query can be at most 500 characters")
	}
	if len(cfg.Stages) == 0 {
		cfg.Stages = DefaultConfig().Stages
	}
	if len(cfg.Stages) > 12 {
		return cfg, kernel.Invalid("a structured workflow can have at most 12 stages")
	}
	seen := map[string]bool{}
	for i := range cfg.Stages {
		st := &cfg.Stages[i]
		st.ID = strings.ToLower(strings.TrimSpace(st.ID))
		st.Name = strings.TrimSpace(st.Name)
		st.Instructions = strings.TrimSpace(st.Instructions)
		st.DoneCondition = strings.TrimSpace(st.DoneCondition)
		st.FirstReviewModel = strings.TrimSpace(st.FirstReviewModel)
		st.FollowupReviewModel = strings.TrimSpace(st.FollowupReviewModel)
		if st.ID == "" {
			st.ID = slugStageID(st.Name)
		}
		if st.ID == "" {
			return cfg, kernel.Invalid("stage %d needs an id or name", i+1)
		}
		if len(st.ID) > 40 {
			return cfg, kernel.Invalid("stage id %q can be at most 40 characters", st.ID)
		}
		if seen[st.ID] {
			return cfg, kernel.Invalid("duplicate stage id %q", st.ID)
		}
		seen[st.ID] = true
		if st.Name == "" {
			st.Name = st.ID
		}
		if len(st.Name) > 80 {
			return cfg, kernel.Invalid("stage name %q can be at most 80 characters", st.Name)
		}
		if len(st.Instructions) > 4000 {
			return cfg, kernel.Invalid("stage %q instructions can be at most 4000 characters", st.ID)
		}
		if len(st.DoneCondition) > 2000 {
			return cfg, kernel.Invalid("stage %q done_condition can be at most 2000 characters", st.ID)
		}
		if len(st.FirstReviewModel) > 100 || len(st.FollowupReviewModel) > 100 {
			return cfg, kernel.Invalid("stage %q review model can be at most 100 characters", st.ID)
		}
		if st.MaxReviewRounds < 0 || st.MaxReviewRounds > 10 {
			return cfg, kernel.Invalid("stage %q max_review_rounds must be between 0 and 10", st.ID)
		}
		if st.ReviewEnabled && st.MaxReviewRounds == 0 {
			st.MaxReviewRounds = DefaultMaxReviewRounds
		}
	}
	return cfg, nil
}

// FromWorkflowSteps converts an issue's Workflow steps into StageSpecs when
// those steps configure structured execution (H15, 2465.10, 2465.12, 2465.25).
func FromWorkflowSteps(steps []WorkflowStepSpec) []StageSpec {
	out := make([]StageSpec, 0, len(steps))
	seen := map[string]bool{}
	for idx, s := range steps {
		base := slugStageID(s.Name)
		if base == "" {
			base = fmt.Sprintf("step_%d", idx+1)
		}
		id := base
		for n := 2; seen[id]; n++ {
			id = fmt.Sprintf("%s_%d", base, n)
		}
		seen[id] = true
		maxRounds := s.MaxReviewRounds
		if s.ReviewEnabled && maxRounds <= 0 {
			maxRounds = DefaultMaxReviewRounds
		}
		isPlan := base == "plan" || strings.HasPrefix(base, "plan_") || strings.HasSuffix(base, "_plan") || strings.Contains(base, "design")
		isRedTDD := strings.Contains(base, "tdd") || strings.Contains(base, "failing_test")
		name := strings.TrimSpace(s.Name)
		if name == "" {
			name = id
		}
		out = append(out, StageSpec{
			ID:                  id,
			Name:                name,
			Enabled:             true,
			FreshSession:        s.FreshSession,
			Blind:               s.Blind,
			NonDiffReview:       isPlan,
			AllowRedTests:       isRedTDD,
			FromWorkflow:        true,
			StageAgent:          strings.TrimSpace(s.Agent),
			Instructions:        strings.TrimSpace(s.Instructions),
			DoneCondition:       strings.TrimSpace(s.DoneCondition),
			ReviewEnabled:       s.ReviewEnabled,
			FirstReviewModel:    strings.TrimSpace(s.FirstReviewModel),
			FollowupReviewModel: strings.TrimSpace(s.FollowupReviewModel),
			MaxReviewRounds:     maxRounds,
		})
	}
	return out
}

// WorkflowHasStructuredOptions reports whether any WorkflowStep explicitly
// enables structured multi-stage execution (FreshSession, Blind, or Review).
// DoneCondition alone stays advisory on ordinary workflows so filling it does
// not unexpectedly switch a workflow onto the stage engine (2525.9).
func WorkflowHasStructuredOptions(steps []WorkflowStepSpec) bool {
	for _, s := range steps {
		if s.FreshSession || s.Blind || s.ReviewEnabled || s.FirstReviewModel != "" || s.FollowupReviewModel != "" || s.MaxReviewRounds > 0 {
			return true
		}
	}
	return false
}

// IsActiveState reports whether a stage run is currently in-flight.
func IsActiveState(state string) bool {
	return state == StateWorking || state == StateReviewing || state == StateRevising
}

func slugStageID(name string) string {
	var b strings.Builder
	prevSep := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevSep = false
		case r == '_' || r == '-' || r == ' ':
			if b.Len() > 0 && !prevSep {
				b.WriteByte('_')
				prevSep = true
			}
		}
	}
	return strings.Trim(b.String(), "_")
}
