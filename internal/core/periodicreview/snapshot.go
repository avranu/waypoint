package periodicreview

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// Category and thresholds for flagging recurring needs_person automation
	// gaps (WP-2734). Kept in periodicreview so this package stays free of
	// sibling internal/core imports (WP-ADR151); pinned in core tests.
	NeedsPersonCategoryAutomationGap = "automation_gap"
	NeedsPersonCategoryHumanGate     = "human_gate"
	needsPersonGapMinCount24h        = 3
	needsPersonGapMinDistinctPRs     = 2
	needsPersonGapHighDistinctPRs    = 3
	needsPersonGapHighActivePRs      = 2
)

// Snapshot is the deterministic point-in-time health snapshot captured for a
// project before invoking the periodic reviewer (and returned by wp report health).
type Snapshot struct {
	ProjectKey string    `json:"project_key"`
	Cadence    string    `json:"cadence,omitempty"`
	CapturedAt time.Time `json:"captured_at"`
	WindowDays int       `json:"window_days,omitempty"`
	// ServerWide: collected with the admin-only server-wide telemetry, so the
	// reviewer's report may quote it. StripServerWide leaves it set.
	ServerWide bool               `json:"server_wide,omitempty"`
	CI         CISnapshot         `json:"ci"`
	Problems   ProblemsSnapshot   `json:"problems"`
	Duplicates DuplicatesSnapshot `json:"duplicates"`
	Stranded   StrandedSnapshot   `json:"stranded"`
	ForgeSync  ForgeSyncSnapshot  `json:"forge_sync"`
	Reviews    ReviewsSnapshot    `json:"reviews"`
	Requests   RequestsSnapshot   `json:"requests"`
	Resources  ResourcesSnapshot  `json:"resources"`
	Usage      UsageSnapshot      `json:"usage"`
	Backlog    BacklogSnapshot    `json:"backlog"`
	Heartbeats []CadenceHeartbeat `json:"heartbeats,omitempty"`
	Anomalies  []Anomaly          `json:"anomalies,omitempty"`
	Errors     []CheckError       `json:"errors,omitempty"`
	// Incident holds deterministic critical stall signals when active (WP-2568).
	Incident *IncidentAssessment `json:"incident,omitempty"`
	// Triage is what the free model said of a clean snapshot (triage_on_quiet),
	// whether or not it woke a reviewer.
	Triage *CheckResult `json:"triage,omitempty"`
}

// MergeLineStatus captures deterministic merge-line health for one repo/base,
// mirroring ci_doctor's merge-line stall analysis (WP-2568).
type MergeLineStatus struct {
	ProjectKey            string     `json:"project_key,omitempty"`
	Repo                  string     `json:"repo"`
	Base                  string     `json:"base"`
	Armed                 int        `json:"armed"`
	Moving                int        `json:"moving"`
	Resting               int        `json:"resting,omitempty"`
	Unwatched             int        `json:"unwatched,omitempty"`
	NeedsPersonCount      int        `json:"needs_person_count,omitempty"`
	GaveUpCount           int        `json:"gave_up_count,omitempty"`
	NoBabysitterCount     int        `json:"no_babysitter_count,omitempty"`
	NoBabysitterOldestSec int64      `json:"no_babysitter_oldest_sec,omitempty"`
	Stalled               bool       `json:"stalled,omitempty"`
	FrontWaiting          bool       `json:"front_waiting,omitempty"`
	LineFrozen            bool       `json:"line_frozen,omitempty"`
	AtFrontSec            int64      `json:"at_front_sec,omitempty"`
	StallThresholdSec     int64      `json:"stall_threshold_sec,omitempty"`
	FrontPR               int        `json:"front_pr,omitempty"`
	FrontTitle            string     `json:"front_title,omitempty"`
	FrontDraft            bool       `json:"front_draft,omitempty"`
	FrontState            string     `json:"front_state,omitempty"`
	FrontWait             string     `json:"front_wait,omitempty"`
	FrontWaitSec          int64      `json:"front_wait_sec,omitempty"`
	FrontRound            int        `json:"front_round,omitempty"`
	NeedsPersonPRs        []int      `json:"needs_person_prs,omitempty"`
	GaveUpPRs             []int      `json:"gave_up_prs,omitempty"`
	NoBabysitterPRs       []int      `json:"no_babysitter_prs,omitempty"`
	LastMergeAt           *time.Time `json:"last_merge_at,omitempty"`
	Merges24h             int        `json:"merges_24h,omitempty"`
}

// UrgentPRStall captures an armed ci-urgent pull request that is stalled
// outside (or ahead of) normal merge-line progression (WP-2568).
type UrgentPRStall struct {
	ProjectKey   string `json:"project_key,omitempty"`
	Repo         string `json:"repo"`
	Number       int    `json:"number"`
	Title        string `json:"title,omitempty"`
	URL          string `json:"url,omitempty"`
	Base         string `json:"base,omitempty"`
	Draft        bool   `json:"draft,omitempty"`
	CIState      string `json:"ci_state,omitempty"`
	GateOpen     int    `json:"gate_open,omitempty"`
	BabysitState string `json:"babysit_state,omitempty"`
	Reason       string `json:"reason"` // usage_limit_wait, audit_retry_loop, unaddressed_comment, failed_check, no_babysitter, babysitter_stalled
	Detail       string `json:"detail,omitempty"`
	WaitSec      int64  `json:"wait_sec"`
	AuditRetries int    `json:"audit_retries,omitempty"`
}

// CISnapshot captures CI backlog, queue waits, run durations, merge lag, merge
// line health, and slow tests.
type CISnapshot struct {
	QueuedRuns        int               `json:"queued_runs"`
	RunningRuns       int               `json:"running_runs"`
	StalledMerges     int               `json:"stalled_merges"`
	FailedRuns24h     int               `json:"failed_runs_24h"`
	TotalRuns24h      int               `json:"total_runs_24h"`
	QueueWaitP50Sec   float64           `json:"queue_wait_p50_sec"`
	QueueWaitP90Sec   float64           `json:"queue_wait_p90_sec"`
	RunDurationP50Sec float64           `json:"run_duration_p50_sec"`
	RunDurationP90Sec float64           `json:"run_duration_p90_sec"`
	OpenToMergeP50Min float64           `json:"open_to_merge_p50_min"`
	OpenToMergeP90Min float64           `json:"open_to_merge_p90_min"`
	SlowestTests      []SlowTest        `json:"slowest_tests,omitempty"`
	MergeLines        []MergeLineStatus `json:"merge_lines,omitempty"`
	// FleetMergeLines holds stalled/abnormal merge lines across other
	// repositories when collected with admin/server-wide telemetry.
	FleetMergeLines []MergeLineStatus `json:"fleet_merge_lines,omitempty"`
	// UrgentPRStalls captures armed ci-urgent PRs stalled outside normal
	// merge-line progression (e.g. usage-limit wait, audit retry loop,
	// unaddressed comments, or failed checks with no active round).
	UrgentPRStalls      []UrgentPRStall `json:"urgent_pr_stalls,omitempty"`
	FleetUrgentPRStalls []UrgentPRStall `json:"fleet_urgent_pr_stalls,omitempty"`
	// GreenUnarmedDrafts captures open draft PRs whose checks passed with zero
	// open findings/comments while remaining unarmed past the idle threshold
	// (WP-2853, reusing ci_doctor's pure-SQLite doctorGreenDrafts).
	GreenUnarmedDrafts      []GreenUnarmedDraft `json:"green_unarmed_drafts,omitempty"`
	FleetGreenUnarmedDrafts []GreenUnarmedDraft `json:"fleet_green_unarmed_drafts,omitempty"`
	// BrokenDefaultBranches captures repositories whose latest finished push run
	// on their default/tracked base branch failed or was cancelled (WP-2853).
	BrokenDefaultBranches      []BrokenDefaultBranch `json:"broken_default_branches,omitempty"`
	FleetBrokenDefaultBranches []BrokenDefaultBranch `json:"fleet_broken_default_branches,omitempty"`
}

// GreenUnarmedDraft describes an open draft PR whose checks passed with zero
// unresolved findings/comments while remaining unarmed past the idle threshold.
type GreenUnarmedDraft struct {
	ProjectKey string `json:"project_key,omitempty"`
	ForgeID    int64  `json:"forge_id,omitempty"`
	Repo       string `json:"repo"`
	Number     int    `json:"number"`
	Title      string `json:"title,omitempty"`
	URL        string `json:"url,omitempty"`
}

// BrokenDefaultBranch describes a repository whose latest finished push run on
// its default/tracked base branch failed or was cancelled.
type BrokenDefaultBranch struct {
	ProjectKey string `json:"project_key,omitempty"`
	ForgeID    int64  `json:"forge_id,omitempty"`
	Repo       string `json:"repo"`
	Branch     string `json:"branch"`
	RunNumber  int    `json:"run_number"`
	Status     string `json:"status"`
	SHA        string `json:"sha,omitempty"`
	AgeSec     int64  `json:"age_sec,omitempty"`
}

// SlowTest describes one slow test observed in CI/test runs.
type SlowTest struct {
	Name        string  `json:"name"`
	Package     string  `json:"package,omitempty"`
	DurationSec float64 `json:"duration_sec"`
	Count       int     `json:"count,omitempty"`
}

// NeedsPersonTrigger summarizes recurring needs_person transitions grouped by
// structured reason_kind and trigger_site so repeated hits highlight
// automation gaps to close (WP-2734).
type NeedsPersonTrigger struct {
	ReasonKind  string   `json:"reason_kind"`
	TriggerSite string   `json:"trigger_site,omitempty"`
	Category    string   `json:"category"` // "automation_gap" or "human_gate"
	Count24h    int      `json:"count_24h"`
	DistinctPRs int      `json:"distinct_prs"`
	ActivePRs   int      `json:"active_prs,omitempty"`
	SamplePRs   []string `json:"sample_prs,omitempty"`
	SampleWait  string   `json:"sample_wait,omitempty"`
}

// BabysitterHealth summarizes active babysitter liveness and quota/fault pause
// clustering across open and draft pull requests (WP-2568).
type BabysitterHealth struct {
	ActiveTotal         int                  `json:"active_total"`
	ArmedActive         int                  `json:"armed_active"`
	QuotaPaused         int                  `json:"quota_paused"`
	Resting             int                  `json:"resting"`
	NeedsPerson         int                  `json:"needs_person"`
	NeedsPerson24h      int                  `json:"needs_person_24h,omitempty"`
	NeedsPersonGap24h   int                  `json:"needs_person_gap_24h,omitempty"`
	FaultBackoff        int                  `json:"fault_backoff"`
	GaveUp24h           int                  `json:"gave_up_24h"`
	NoBabysitterArmed   int                  `json:"no_babysitter_armed"`
	OldestPausedSec     int64                `json:"oldest_paused_sec,omitempty"`
	PausedCLIs          []string             `json:"paused_clis,omitempty"`
	SampleWait          string               `json:"sample_wait,omitempty"`
	NeedsPersonTriggers []NeedsPersonTrigger `json:"needs_person_triggers,omitempty"`
}

// ProblemsSnapshot summarizes active operational alerts, stalled jobs, collectors,
// AI task failures, and stuck sessions/babysits.
type ProblemsSnapshot struct {
	UnackedProblems   int               `json:"unacked_problems"`
	StalledJobs       int               `json:"stalled_jobs"`
	StalledCollectors int               `json:"stalled_collectors"`
	FailingAITasks    int               `json:"failing_ai_tasks"`
	DroppedSessions   int               `json:"dropped_sessions"`
	StaleBabysits     int               `json:"stale_babysits"`
	StuckSessions     int               `json:"stuck_sessions"`
	Babysitters       BabysitterHealth  `json:"babysitters"`
	FleetBabysitters  *BabysitterHealth `json:"fleet_babysitters,omitempty"`
	Problems          []ProblemItem     `json:"problems,omitempty"`
	Jobs              []JobHealthItem   `json:"jobs,omitempty"`
	Collectors        []CollectorItem   `json:"collectors,omitempty"`
	AITaskFailures    []AITaskFailure   `json:"ai_task_failures,omitempty"`
}

// ProblemItem is one unacknowledged job_problems record.
type ProblemItem struct {
	ID        string    `json:"id,omitempty"`
	Kind      string    `json:"kind"`
	Subject   string    `json:"subject,omitempty"`
	Severity  string    `json:"severity,omitempty"`
	Summary   string    `json:"summary"`
	Count     int       `json:"count,omitempty"`
	FirstSeen time.Time `json:"first_seen,omitempty"`
	LastSeen  time.Time `json:"last_seen,omitempty"`
}

// JobHealthItem describes one background job's liveness state.
type JobHealthItem struct {
	Name         string    `json:"name"`
	Status       string    `json:"status"`
	LastRunAt    time.Time `json:"last_run_at,omitempty"`
	LastError    string    `json:"last_error,omitempty"`
	StalledSince time.Time `json:"stalled_since,omitempty"`
}

// CollectorItem describes one telemetry collector's health state.
type CollectorItem struct {
	Name      string    `json:"name"`
	Status    string    `json:"status"`
	LastOKAt  time.Time `json:"last_ok_at,omitempty"`
	LastError string    `json:"last_error,omitempty"`
	LagSec    float64   `json:"lag_sec,omitempty"`
}

// AITaskFailure aggregates failures for a background AI task kind/model.
type AITaskFailure struct {
	Kind      string    `json:"kind"`
	Model     string    `json:"model,omitempty"`
	Count     int       `json:"count"`
	LastError string    `json:"last_error,omitempty"`
	LastAt    time.Time `json:"last_at,omitempty"`
}

// DuplicatesSnapshot tracks duplicate session dispatches and duplicate open PRs (WP-2334).
type DuplicatesSnapshot struct {
	DuplicateDispatchCount int              `json:"duplicate_dispatch_count"`
	DuplicatePRCount       int              `json:"duplicate_pr_count"`
	Issues                 []DuplicateIssue `json:"issues,omitempty"`
}

// DuplicateIssue identifies an issue key with duplicate sessions or open PRs.
type DuplicateIssue struct {
	IssueKey     string   `json:"issue_key"`
	SessionCount int      `json:"session_count,omitempty"`
	OpenPRCount  int      `json:"open_pr_count,omitempty"`
	PRNumbers    []int    `json:"pr_numbers,omitempty"`
	SessionIDs   []string `json:"session_ids,omitempty"`
	Detail       string   `json:"detail,omitempty"`
}

// StrandedSnapshot summarizes unshipped or orphaned work across branches, worktrees, and tasks.
type StrandedSnapshot struct {
	TotalStranded      int              `json:"total_stranded"`
	UnpushedBranches   int              `json:"unpushed_branches"`
	DirtyIdleWorktrees int              `json:"dirty_idle_worktrees"`
	BranchesWithoutPR  int              `json:"branches_without_pr"`
	KilledShips        int              `json:"killed_ships"`
	DoneWithOpenChild  int              `json:"done_with_open_child"`
	Samples            []StrandedSample `json:"samples,omitempty"`
}

// EffectiveTotal returns TotalStranded when set, or the sum of stranded sub-counters.
func (s StrandedSnapshot) EffectiveTotal() int {
	sum := s.UnpushedBranches + s.DirtyIdleWorktrees + s.BranchesWithoutPR + s.KilledShips + s.DoneWithOpenChild
	if s.TotalStranded > sum {
		return s.TotalStranded
	}
	return sum
}

// StrandedSample gives one concrete example of stranded work.
type StrandedSample struct {
	Kind     string `json:"kind"`
	IssueKey string `json:"issue_key,omitempty"`
	Branch   string `json:"branch,omitempty"`
	Path     string `json:"path,omitempty"`
	Detail   string `json:"detail"`
}

// ForgeSyncSnapshot captures both Waypoint's forge sync freshness and external
// ForgeSync mirror/PR health (including gitleaks/secret-scan false-positive
// halts and optional /healthz daemon probe).
type ForgeSyncSnapshot struct {
	StaleWaypointRepos int                 `json:"stale_waypoint_repos"`
	HaltedPRCount      int                 `json:"halted_pr_count"`
	SecretBlockPRCount int                 `json:"secret_block_pr_count"`
	HaltedPRs          []ForgeSyncHaltedPR `json:"halted_prs,omitempty"`
	// DaemonProbe* are populated only for admin/server-wide snapshots when a
	// server-level forge-sync health URL is configured.
	DaemonProbeStatus string `json:"daemon_probe_status,omitempty"` // "", "ok", "stalled", "auth_error", "error"
	DaemonVersion     string `json:"daemon_version,omitempty"`
	DaemonProbeError  string `json:"daemon_probe_error,omitempty"`
}

// ForgeSyncHaltedPR identifies an open PR whose forge-sync mirror status or
// bot notice reports a halt (such as a gitleaks false-positive secret scan).
type ForgeSyncHaltedPR struct {
	Number      int    `json:"number"`
	Repo        string `json:"repo,omitempty"`
	Title       string `json:"title,omitempty"`
	Reason      string `json:"reason"`
	SecretBlock bool   `json:"secret_block,omitempty"`
}

// CodeRabbitSnapshot captures CodeRabbit firing liveness and relative quota
// fairness across PRs without hardcoding a fixed per-PR fire cap.
type CodeRabbitSnapshot struct {
	Enabled             bool    `json:"enabled"`
	EligiblePRs         int     `json:"eligible_prs"`
	ReviewedPRs         int     `json:"reviewed_prs"`
	MissingPRs          int     `json:"missing_prs"`
	AsksPosted          int     `json:"asks_posted"`
	RateLimitedAsks     int     `json:"rate_limited_asks"`
	DeferredPRs         int     `json:"deferred_prs"`
	OldestDeferredHours float64 `json:"oldest_deferred_hours,omitempty"`
	MaxDeferredFails    int     `json:"max_deferred_fails,omitempty"`
	TopPRNumber         int     `json:"top_pr_number,omitempty"`
	TopPRFires          int     `json:"top_pr_fires,omitempty"`
	TopPRSharePct       float64 `json:"top_pr_share_pct,omitempty"`
	QuotaStarved        bool    `json:"quota_starved,omitempty"`
	SilentNonFiring     bool    `json:"silent_non_firing,omitempty"`
}

// AdversarialReviewSnapshot captures adversarial review triggering coverage and
// loop completion health across tasks, PRs, and audits.
type AdversarialReviewSnapshot struct {
	TotalRounds             int     `json:"total_rounds"`
	FinishedRounds          int     `json:"finished_rounds"`
	UncountedRounds         int     `json:"uncounted_rounds"`
	NotFinishedRounds       int     `json:"not_finished_rounds"`
	CompletionRatePct       float64 `json:"completion_rate_pct,omitempty"`
	MergedPRs               int     `json:"merged_prs"`
	MergedPRsReviewed       int     `json:"merged_prs_reviewed"`
	TriggerCoveragePct      float64 `json:"trigger_coverage_pct,omitempty"`
	ActiveTasksNoReview     int     `json:"active_tasks_no_review"`
	QuotaDeferredRounds     int     `json:"quota_deferred_rounds"`
	AuditsTotal             int     `json:"audits_total"`
	AuditsFailedOrLimited   int     `json:"audits_failed_or_limited"`
	RecentAuditsTotal       int     `json:"recent_audits_total,omitempty"`
	RecentAuditsFailed      int     `json:"recent_audits_failed,omitempty"`
	FleetRecentAuditsTotal  int     `json:"fleet_recent_audits_total,omitempty"`
	FleetRecentAuditsFailed int     `json:"fleet_recent_audits_failed,omitempty"`
}

// ReviewsSnapshot captures adversarial review liveness, bypasses, churn, and test-proof rates.
type ReviewsSnapshot struct {
	UnfinishedRounds    int                       `json:"unfinished_rounds"`
	SkipReviewCount     int                       `json:"skip_review_count"`
	SkipMissingRetro    int                       `json:"skip_missing_retro"`
	ZeroGateMerges      int                       `json:"zero_gate_merges"`
	CodeRabbitMissing   int                       `json:"coderabbit_missing"`
	ForgeSyncLagging    int                       `json:"forge_sync_lagging"`
	ChurnPRCount        int                       `json:"churn_pr_count"`
	RejectedUnexplained int                       `json:"rejected_unexplained"`
	FixProofRatePct     float64                   `json:"fix_proof_rate_pct"`
	HasFixProofRate     bool                      `json:"has_fix_proof_rate,omitempty"`
	FixesOfFixesCount   int                       `json:"fixes_of_fixes_count"`
	ChurnPRs            []ChurnPR                 `json:"churn_prs,omitempty"`
	CodeRabbit          CodeRabbitSnapshot        `json:"coderabbit"`
	Adversarial         AdversarialReviewSnapshot `json:"adversarial"`
}

// ChurnPR identifies a PR experiencing repeated review rounds or high commit churn.
type ChurnPR struct {
	Number   int    `json:"number"`
	IssueKey string `json:"issue_key,omitempty"`
	Title    string `json:"title,omitempty"`
	Rounds   int    `json:"rounds"`
	Commits  int    `json:"commits,omitempty"`
	State    string `json:"state,omitempty"`
}

// RequestsSnapshot summarizes open/stale human requests and unhandled guard blocks.
type RequestsSnapshot struct {
	OpenCount         int              `json:"open_count"`
	StaleOver14dCount int              `json:"stale_over_14d_count"`
	GuardBlocksNoReq  int              `json:"guard_blocks_no_req"`
	QuestionableCount int              `json:"questionable_count"`
	Flagged           []FlaggedRequest `json:"flagged,omitempty"`
}

// FlaggedRequest highlights a specific wp request needing hygiene attention.
type FlaggedRequest struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind,omitempty"`
	Title     string    `json:"title"`
	Reason    string    `json:"reason"`
	AgeDays   int       `json:"age_days,omitempty"`
	CreatedAt time.Time `json:"created_at,omitempty"`
}

// ResourcesSnapshot tracks disk, database, transcript archive, memory, and tidy headroom.
type ResourcesSnapshot struct {
	DiskFreeMB          float64   `json:"disk_free_mb"`
	DiskTotalMB         float64   `json:"disk_total_mb,omitempty"`
	DiskUsedPct         float64   `json:"disk_used_pct,omitempty"`
	DBSizeMB            float64   `json:"db_size_mb,omitempty"`
	TranscriptSizeMB    float64   `json:"transcript_size_mb,omitempty"`
	MemFreeMB           float64   `json:"mem_free_mb,omitempty"`
	MemTotalMB          float64   `json:"mem_total_mb,omitempty"`
	LastTidyReclaimedMB float64   `json:"last_tidy_reclaimed_mb,omitempty"`
	LastTidyAt          time.Time `json:"last_tidy_at,omitempty"`
}

// TokenBurnSnapshot tracks token burn, spend spikes vs trailing baselines,
// prompt-cache regressions, AI failure storms, and review loop storms.
type TokenBurnSnapshot struct {
	// Server-wide automatic PR review & audit AI calls (ai_calls).
	ReviewCalls             int     `json:"review_calls,omitempty"`
	ReviewFailedCalls       int     `json:"review_failed_calls,omitempty"`
	ReviewFailureRatePct    float64 `json:"review_failure_rate_pct,omitempty"`
	ReviewTokensIn          int64   `json:"review_tokens_in,omitempty"`
	ReviewTokensOut         int64   `json:"review_tokens_out,omitempty"`
	BaselineReviewTokensDay float64 `json:"baseline_review_tokens_day,omitempty"`
	ReviewTokenSpikeRatio   float64 `json:"review_token_spike_ratio,omitempty"`
	// Decision/safety AI tasks (e.g., task_safety/decision).
	DecisionCalls       int `json:"decision_calls,omitempty"`
	DecisionFailedCalls int `json:"decision_failed_calls,omitempty"`
	// Session spend & cache health (usage_hours; server-wide).
	SessionCostUSD        float64 `json:"session_cost_usd,omitempty"`
	BaselineCostPerDayUSD float64 `json:"baseline_cost_per_day_usd,omitempty"`
	CostSpikeRatio        float64 `json:"cost_spike_ratio,omitempty"`
	CacheReadTokens       int64   `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens      int64   `json:"cache_write_tokens,omitempty"`
	UncachedInputTokens   int64   `json:"uncached_input_tokens,omitempty"`
	CacheHitRatioPct      float64 `json:"cache_hit_ratio_pct,omitempty"`
	BaselineCacheHitPct   float64 `json:"baseline_cache_hit_pct,omitempty"`
	CacheHitDropPct       float64 `json:"cache_hit_drop_pct,omitempty"`
	// Project-scoped audit loop storm detection (code_audits).
	TopAuditPRNumber   int     `json:"top_audit_pr_number,omitempty"`
	TopAuditPRCount    int     `json:"top_audit_pr_count,omitempty"`
	TopAuditPRSharePct float64 `json:"top_audit_pr_share_pct,omitempty"`
	LoopStormDetected  bool    `json:"loop_storm_detected,omitempty"`
}

// UsageSnapshot summarizes agent sessions, compaction churn, CLI errors, and quota usage.
type UsageSnapshot struct {
	SessionsCount           int                `json:"sessions_count"`
	MultiCompactionSessions int                `json:"multi_compaction_sessions"`
	TotalCompactions        int                `json:"total_compactions,omitempty"`
	WPErrorRatePct          float64            `json:"wp_error_rate_pct"`
	WPCommandCount          int                `json:"wp_command_count,omitempty"`
	EmptyModelSessions      int                `json:"empty_model_sessions"`
	HeavyModelBabysits      int                `json:"heavy_model_babysits"`
	RateLimit429Count       int                `json:"rate_limit_429_count"`
	OpenLLMsSharePct        float64            `json:"openllms_share_pct,omitempty"`
	TotalCostUSD            float64            `json:"total_cost_usd,omitempty"`
	QuotaUtilizationPct     map[string]float64 `json:"quota_utilization_pct,omitempty"`
	ModelSessions           map[string]int     `json:"model_sessions,omitempty"`
	TokenBurn               TokenBurnSnapshot  `json:"token_burn"`
}

// BacklogSnapshot summarizes backlog staleness, goal alignment, and mistake classes.
type BacklogSnapshot struct {
	OpenIssues           int `json:"open_issues"`
	StaleTodoOver30d     int `json:"stale_todo_over_30d"`
	UngroundedOpenIssues int `json:"ungrounded_open_issues"`
	ZeroWorkGoals        int `json:"zero_work_goals"`
	OpenMistakeClasses   int `json:"open_mistake_classes"`
	MistakesNoDetCheck   int `json:"mistakes_no_det_check"`
}

// CadenceHeartbeat records self-monitoring liveness for each periodic review cadence.
type CadenceHeartbeat struct {
	Cadence       string     `json:"cadence"`
	Enabled       bool       `json:"enabled"`
	LastRunAt     *time.Time `json:"last_run_at,omitempty"`
	LastSuccessAt *time.Time `json:"last_success_at,omitempty"`
	LastStatus    string     `json:"last_status,omitempty"`
	Overdue       bool       `json:"overdue"`
}

// Anomaly is one deterministically detected signal in a Snapshot.
type Anomaly struct {
	Code     string `json:"code"`
	Category string `json:"category"`
	Severity string `json:"severity"` // "high", "medium", "low"
	Summary  string `json:"summary"`
	Value    string `json:"value,omitempty"`
}

// CheckError records a failure in one deterministic snapshot collector.
// Per WP-ADR139, collector errors must never be silently swallowed as zeros.
type CheckError struct {
	Source string `json:"source"`
	Error  string `json:"error"`
}

// MetricDelta captures the change in one numeric metric between two snapshots.
type MetricDelta struct {
	Key      string  `json:"key"`
	Label    string  `json:"label"`
	Previous float64 `json:"previous"`
	Current  float64 `json:"current"`
	Delta    float64 `json:"delta"`
	Unit     string  `json:"unit,omitempty"`
	Worse    bool    `json:"worse"`
	Improved bool    `json:"improved"`
	// Significant is set when this worsening alone makes the delta significant.
	Significant bool `json:"significant,omitempty"`
}

// Delta summarizes metric and anomaly changes from a previous baseline snapshot.
type Delta struct {
	HasBaseline          bool          `json:"has_baseline"`
	PrevCapturedAt       *time.Time    `json:"prev_captured_at,omitempty"`
	Metrics              []MetricDelta `json:"metrics,omitempty"`
	NewAnomalies         []Anomaly     `json:"new_anomalies,omitempty"`
	ResolvedAnomalies    []string      `json:"resolved_anomalies,omitempty"`
	HasSignificantChange bool          `json:"has_significant_change"`
}

// DetectAnomalies deterministically inspects s and populates s.Anomalies.
// Any collector errors in s.Errors are always surfaced as high-severity anomalies
// so broken data collection is never mistaken for a clean bill of health (WP-ADR139).
func DetectAnomalies(s *Snapshot) {
	if s == nil {
		return
	}
	var anomalies []Anomaly
	add := func(code, category, severity, summary, value string) {
		anomalies = append(anomalies, Anomaly{
			Code:     code,
			Category: category,
			Severity: severity,
			// Summaries embed forge- and babysitter-supplied text (repo and
			// branch names, stall reasons, collector errors) and are rendered
			// one per line in the reviewer snapshot.
			Summary: sanitizeUntrustedLine(summary),
			Value:   value,
		})
	}

	// Collector errors are always high-severity anomalies (WP-ADR139).
	for _, ce := range s.Errors {
		src := strings.TrimSpace(ce.Source)
		if src == "" {
			src = "unknown"
		}
		add(
			"collector_error:"+src,
			"operations",
			"high",
			fmt.Sprintf("Snapshot collector %q failed: %s", src, strings.TrimSpace(ce.Error)),
			src,
		)
	}

	// CI signals.
	if s.CI.StalledMerges > 0 {
		add("ci_stalled_merges", "operations", "high",
			fmt.Sprintf("%d stalled PR merge(s) detected", s.CI.StalledMerges),
			fmt.Sprintf("%d", s.CI.StalledMerges))
	}
	var stalledLines, frozenLines, waitingLines, noBabysitterLines []string
	waitingHigh := false
	inspectLines := func(lines []MergeLineStatus) {
		for _, l := range lines {
			where := l.Repo
			if l.Base != "" && l.Base != "main" {
				where += ":" + l.Base
			}
			if l.Stalled && l.FrontPR > 0 {
				stalledLines = append(stalledLines, fmt.Sprintf("%s#%d (%s, %d armed)", where, l.FrontPR, formatStallDuration(l.AtFrontSec), l.Armed))
			} else if l.LineFrozen && l.Armed > 0 {
				frozenLines = append(frozenLines, fmt.Sprintf("%s (%d armed, 0 moving, resting=%d)", where, l.Armed, l.Resting))
			} else if l.FrontWaiting && l.FrontPR > 0 {
				waitingLines = append(waitingLines, fmt.Sprintf("%s#%d (%s, %d moving)", where, l.FrontPR, formatStallDuration(l.FrontWaitSec), l.Moving))
				if l.Moving >= 2 {
					waitingHigh = true
				}
			}
			if l.NoBabysitterCount > 0 {
				noBabysitterLines = append(noBabysitterLines, fmt.Sprintf("%s (%d)", where, l.NoBabysitterCount))
			}
		}
	}
	inspectLines(s.CI.MergeLines)
	inspectLines(s.CI.FleetMergeLines)
	if len(stalledLines) > 0 {
		add("merge_line_stalled", "operations", "high",
			fmt.Sprintf("%d stalled merge line(s): %s", len(stalledLines), strings.Join(stalledLines, "; ")),
			fmt.Sprintf("%d", len(stalledLines)))
	}
	if len(frozenLines) > 0 {
		add("merge_line_frozen", "operations", "high",
			fmt.Sprintf("%d frozen merge line(s) with 0 moving PRs: %s", len(frozenLines), strings.Join(frozenLines, "; ")),
			fmt.Sprintf("%d", len(frozenLines)))
	}
	if len(waitingLines) > 0 {
		sev := "medium"
		if waitingHigh {
			sev = "high"
		}
		add("merge_line_front_waiting", "operations", sev,
			fmt.Sprintf("%d merge line front(s) waiting abnormally long: %s", len(waitingLines), strings.Join(waitingLines, "; ")),
			fmt.Sprintf("%d", len(waitingLines)))
	}
	if len(noBabysitterLines) > 0 {
		add("merge_line_no_babysitter", "operations", "high",
			fmt.Sprintf("Armed PR(s) with no eligible babysitter/runner: %s", strings.Join(noBabysitterLines, "; ")),
			fmt.Sprintf("%d", len(noBabysitterLines)))
	}
	var stalledUrgent []string
	seenUrgent := map[string]bool{}
	inspectUrgent := func(list []UrgentPRStall) {
		for _, u := range list {
			if !hasUrgentPRStall(u) {
				continue
			}
			k := fmt.Sprintf("%s#%d", strings.ToLower(strings.TrimSpace(u.Repo)), u.Number)
			if seenUrgent[k] {
				continue
			}
			seenUrgent[k] = true
			stalledUrgent = append(stalledUrgent, fmt.Sprintf("%s#%d (%s, %s)", u.Repo, u.Number, u.Reason, formatStallDuration(u.WaitSec)))
		}
	}
	inspectUrgent(s.CI.UrgentPRStalls)
	inspectUrgent(s.CI.FleetUrgentPRStalls)
	if len(stalledUrgent) > 0 {
		add("urgent_pr_stalled", "operations", "high",
			fmt.Sprintf("%d stalled ci-urgent PR(s): %s", len(stalledUrgent), strings.Join(stalledUrgent, "; ")),
			fmt.Sprintf("%d", len(stalledUrgent)))
	}
	var brokenMains []string
	seenMain := map[string]bool{}
	inspectMains := func(list []BrokenDefaultBranch) {
		for _, m := range list {
			if strings.TrimSpace(m.Repo) == "" || strings.TrimSpace(m.Branch) == "" {
				continue
			}
			k := fmt.Sprintf("%d:%s:%s", m.ForgeID, strings.ToLower(strings.TrimSpace(m.Repo)), strings.TrimSpace(m.Branch))
			if seenMain[k] {
				continue
			}
			seenMain[k] = true
			brokenMains = append(brokenMains, fmt.Sprintf("%s %s (run #%d %s, %s ago)", m.Repo, m.Branch, m.RunNumber, m.Status, formatStallDuration(m.AgeSec)))
		}
	}
	inspectMains(s.CI.BrokenDefaultBranches)
	inspectMains(s.CI.FleetBrokenDefaultBranches)
	if len(brokenMains) > 0 {
		add("main_red", "operations", "high",
			fmt.Sprintf("%d broken default branch(es): %s", len(brokenMains), strings.Join(brokenMains, "; ")),
			fmt.Sprintf("%d", len(brokenMains)))
	}
	var greenDrafts []string
	seenGreen := map[string]bool{}
	inspectGreen := func(list []GreenUnarmedDraft) {
		for _, g := range list {
			if strings.TrimSpace(g.Repo) == "" || g.Number <= 0 {
				continue
			}
			k := fmt.Sprintf("%d:%s#%d", g.ForgeID, strings.ToLower(strings.TrimSpace(g.Repo)), g.Number)
			if seenGreen[k] {
				continue
			}
			seenGreen[k] = true
			greenDrafts = append(greenDrafts, fmt.Sprintf("%s#%d", g.Repo, g.Number))
		}
	}
	inspectGreen(s.CI.GreenUnarmedDrafts)
	inspectGreen(s.CI.FleetGreenUnarmedDrafts)
	if len(greenDrafts) > 0 {
		add("green_unarmed_draft", "operations", "medium",
			fmt.Sprintf("%d green unarmed draft PR(s) ready to arm or park: %s", len(greenDrafts), strings.Join(greenDrafts, ", ")),
			fmt.Sprintf("%d", len(greenDrafts)))
	}
	if s.CI.QueuedRuns >= 5 || s.CI.QueueWaitP90Sec >= 600 {
		sev := "medium"
		if s.CI.QueuedRuns >= 15 || s.CI.QueueWaitP90Sec >= 1800 {
			sev = "high"
		}
		add("ci_backlog_high", "operations", sev,
			fmt.Sprintf("CI backlog elevated (queued=%d, queue_wait_p90=%.0fs)", s.CI.QueuedRuns, s.CI.QueueWaitP90Sec),
			fmt.Sprintf("queued=%d,p90=%.0fs", s.CI.QueuedRuns, s.CI.QueueWaitP90Sec))
	}
	if s.CI.RunDurationP90Sec >= 900 {
		add("ci_run_duration_high", "operations", "medium",
			fmt.Sprintf("CI run duration p90 is %.0fs", s.CI.RunDurationP90Sec),
			fmt.Sprintf("%.0fs", s.CI.RunDurationP90Sec))
	}
	if s.CI.OpenToMergeP90Min >= 240 {
		add("ci_open_to_merge_lag", "operations", "medium",
			fmt.Sprintf("PR open-to-merge p90 lag is %.0fm", s.CI.OpenToMergeP90Min),
			fmt.Sprintf("%.0fm", s.CI.OpenToMergeP90Min))
	}

	// Operational problems & background jobs.
	if s.Problems.UnackedProblems > 0 {
		add("unacked_problems", "operations", "high",
			fmt.Sprintf("%d unacknowledged job_problems", s.Problems.UnackedProblems),
			fmt.Sprintf("%d", s.Problems.UnackedProblems))
	}
	if s.Problems.StalledCollectors > 0 {
		add("stalled_collectors", "operations", "high",
			fmt.Sprintf("%d stalled collector(s)", s.Problems.StalledCollectors),
			fmt.Sprintf("%d", s.Problems.StalledCollectors))
	}
	if s.Problems.StalledJobs > 0 {
		summary, value := stalledJobsText(s.Problems.StalledJobs)
		add("stalled_jobs", "operations", "high", summary, value)
	}
	if s.Problems.FailingAITasks > 0 {
		sev := "medium"
		if s.Problems.FailingAITasks >= 5 {
			sev = "high"
		}
		add("failing_ai_tasks", "operations", sev,
			fmt.Sprintf("%d failing AI task(s)", s.Problems.FailingAITasks),
			fmt.Sprintf("%d", s.Problems.FailingAITasks))
	}
	if s.Problems.DroppedSessions > 0 {
		add("dropped_sessions", "operations", "medium",
			fmt.Sprintf("%d dropped session record(s)", s.Problems.DroppedSessions),
			fmt.Sprintf("%d", s.Problems.DroppedSessions))
	}
	if s.Problems.StaleBabysits > 0 || s.Problems.StuckSessions > 0 {
		add("stuck_sessions_or_babysits", "operations", "medium",
			fmt.Sprintf("Stuck items: %d stale babysit(s), %d stuck session(s)", s.Problems.StaleBabysits, s.Problems.StuckSessions),
			fmt.Sprintf("babysits=%d,sessions=%d", s.Problems.StaleBabysits, s.Problems.StuckSessions))
	}
	if s.Problems.FleetBabysitters != nil && hasBabysitterQuotaStall(*s.Problems.FleetBabysitters) {
		bh := *s.Problems.FleetBabysitters
		clis := cmpStr(strings.Join(bh.PausedCLIs, ","), "unknown")
		add("babysitter_quota_stall", "operations", "high",
			fmt.Sprintf("Fleet babysitters paused on quota (%s): %d/%d active (%d armed) paused up to %s",
				clis, bh.QuotaPaused, bh.ActiveTotal, bh.ArmedActive, formatStallDuration(bh.OldestPausedSec)),
			fmt.Sprintf("paused=%d,clis=%s", bh.QuotaPaused, clis))
	} else if hasBabysitterQuotaStall(s.Problems.Babysitters) {
		bh := s.Problems.Babysitters
		clis := cmpStr(strings.Join(bh.PausedCLIs, ","), "unknown")
		add("babysitter_quota_stall", "operations", "high",
			fmt.Sprintf("Project babysitters paused on quota (%s): %d/%d active (%d armed) paused up to %s",
				clis, bh.QuotaPaused, bh.ActiveTotal, bh.ArmedActive, formatStallDuration(bh.OldestPausedSec)),
			fmt.Sprintf("paused=%d,clis=%s", bh.QuotaPaused, clis))
	}
	// Recurring needs_person automation-gap triggers (WP-2734).
	npSource := s.Problems.Babysitters
	npScope := "Project"
	if s.Problems.FleetBabysitters != nil && len(s.Problems.FleetBabysitters.NeedsPersonTriggers) > 0 {
		npSource = *s.Problems.FleetBabysitters
		npScope = "Fleet"
	}
	var recurringGaps []string
	gapHigh := false
	for _, tr := range npSource.NeedsPersonTriggers {
		if tr.Category != NeedsPersonCategoryAutomationGap {
			continue
		}
		if tr.Count24h >= needsPersonGapMinCount24h || tr.DistinctPRs >= needsPersonGapMinDistinctPRs {
			recurringGaps = append(recurringGaps, fmt.Sprintf("%s (%d×, %d PRs, active=%d)", tr.ReasonKind, tr.Count24h, tr.DistinctPRs, tr.ActivePRs))
			if tr.DistinctPRs >= needsPersonGapHighDistinctPRs || tr.ActivePRs >= needsPersonGapHighActivePRs {
				gapHigh = true
			}
		}
	}
	if len(recurringGaps) > 0 {
		sev := "medium"
		if gapHigh {
			sev = "high"
		}
		add("needs_person_automation_gap", "operations", sev,
			fmt.Sprintf("%s recurring needs_person automation gaps (24h): %s", npScope, strings.Join(recurringGaps, "; ")),
			fmt.Sprintf("gaps=%d,hits_24h=%d", len(recurringGaps), npSource.NeedsPersonGap24h))
	}

	// Duplicate dispatch & PRs (WP-2334).
	if s.Duplicates.DuplicateDispatchCount > 0 {
		add("duplicate_dispatch", "operations", "high",
			fmt.Sprintf("%d issue(s) had duplicate session dispatches within 24h", s.Duplicates.DuplicateDispatchCount),
			fmt.Sprintf("%d", s.Duplicates.DuplicateDispatchCount))
	}
	if s.Duplicates.DuplicatePRCount > 0 {
		add("duplicate_prs", "operations", "high",
			fmt.Sprintf("%d issue(s) have multiple open PRs", s.Duplicates.DuplicatePRCount),
			fmt.Sprintf("%d", s.Duplicates.DuplicatePRCount))
	}

	// Stranded work.
	if totalStranded := s.Stranded.EffectiveTotal(); totalStranded > 0 {
		sev := "medium"
		if totalStranded >= 5 || s.Stranded.KilledShips > 0 {
			sev = "high"
		}
		add("stranded_work", "operations", sev,
			fmt.Sprintf("%d stranded work item(s) (unpushed=%d, dirty_worktrees=%d, no_pr=%d, killed_ships=%d, done_open_child=%d)",
				totalStranded, s.Stranded.UnpushedBranches, s.Stranded.DirtyIdleWorktrees,
				s.Stranded.BranchesWithoutPR, s.Stranded.KilledShips, s.Stranded.DoneWithOpenChild),
			fmt.Sprintf("%d", totalStranded))
	}

	// Reviews & bypasses.
	if s.Reviews.UnfinishedRounds > 0 {
		add("unfinished_review_rounds", "reviews", "medium",
			fmt.Sprintf("%d unfinished/stalled adversarial review round(s)", s.Reviews.UnfinishedRounds),
			fmt.Sprintf("%d", s.Reviews.UnfinishedRounds))
	}
	if s.Reviews.SkipMissingRetro > 0 {
		add("skip_review_missing_retro", "reviews", "medium",
			fmt.Sprintf("%d --skip-review bypass(es) missing retro", s.Reviews.SkipMissingRetro),
			fmt.Sprintf("%d", s.Reviews.SkipMissingRetro))
	}
	if s.Reviews.ZeroGateMerges > 0 {
		add("zero_gate_merges", "reviews", "high",
			fmt.Sprintf("%d PR(s) merged with review_gate=0", s.Reviews.ZeroGateMerges),
			fmt.Sprintf("%d", s.Reviews.ZeroGateMerges))
	}
	// CodeRabbit health & relative quota fairness (no fixed per-PR fire cap).
	cr := s.Reviews.CodeRabbit
	if cr.QuotaStarved {
		add("coderabbit_quota_starvation", "reviews", "high",
			fmt.Sprintf("CodeRabbit quota starved: PR #%d consumed %d fire(s) (%.0f%%) while %d PR(s) missing reviews and %d deferred / %d rate-limited",
				cr.TopPRNumber, cr.TopPRFires, cr.TopPRSharePct, cr.MissingPRs, cr.DeferredPRs, cr.RateLimitedAsks),
			fmt.Sprintf("pr=#%d,share=%.0f%%,deferred=%d", cr.TopPRNumber, cr.TopPRSharePct, cr.DeferredPRs))
	}
	if cr.SilentNonFiring {
		add("coderabbit_silent_non_firing", "reviews", "high",
			fmt.Sprintf("CodeRabbit silent non-firing: 0/%d eligible PR(s) reviewed (%d ask(s), %d rate-limited)",
				cr.EligiblePRs, cr.AsksPosted, cr.RateLimitedAsks),
			fmt.Sprintf("0/%d", cr.EligiblePRs))
	}
	if cr.DeferredPRs > 0 && (cr.OldestDeferredHours >= 6 || cr.MaxDeferredFails >= 3) {
		add("coderabbit_deferral_stalled", "reviews", "medium",
			fmt.Sprintf("%d CodeRabbit deferred PR(s) stuck (oldest=%.1fh, max_fails=%d)",
				cr.DeferredPRs, cr.OldestDeferredHours, cr.MaxDeferredFails),
			fmt.Sprintf("deferred=%d,oldest=%.1fh", cr.DeferredPRs, cr.OldestDeferredHours))
	}
	if s.Reviews.CodeRabbitMissing > 0 && !cr.SilentNonFiring && !cr.QuotaStarved {
		add("coderabbit_missing", "reviews", "low",
			fmt.Sprintf("%d recent PR(s) missing CodeRabbit comments", s.Reviews.CodeRabbitMissing),
			fmt.Sprintf("%d", s.Reviews.CodeRabbitMissing))
	}

	// ForgeSync health (gitleaks/secret blocks, sync halts, daemon probe, and repo sync lag).
	fs := s.ForgeSync
	if fs.SecretBlockPRCount > 0 {
		add("forge_sync_secret_block", "reviews", "high",
			fmt.Sprintf("ForgeSync halted on %d PR(s) due to gitleaks/secret scan block (check for false positives)", fs.SecretBlockPRCount),
			fmt.Sprintf("%d", fs.SecretBlockPRCount))
	}
	if nonSecretHalts := fs.HaltedPRCount - fs.SecretBlockPRCount; nonSecretHalts > 0 {
		add("forge_sync_halted", "reviews", "high",
			fmt.Sprintf("ForgeSync halted on %d PR(s) due to sync errors", nonSecretHalts),
			fmt.Sprintf("%d", nonSecretHalts))
	}
	if fs.DaemonProbeStatus != "" && fs.DaemonProbeStatus != "ok" {
		add("forge_sync_daemon_unhealthy", "operations", "high",
			fmt.Sprintf("ForgeSync daemon /healthz unhealthy (%s): %s", fs.DaemonProbeStatus, cmpStr(fs.DaemonProbeError, fs.DaemonProbeStatus)),
			fs.DaemonProbeStatus)
	}
	if s.Reviews.ForgeSyncLagging > 0 || fs.StaleWaypointRepos > 0 {
		lagging := max(s.Reviews.ForgeSyncLagging, fs.StaleWaypointRepos)
		add("forge_sync_lagging", "reviews", "high",
			fmt.Sprintf("%d forge-sync mirror(s) lagging or unhealthy", lagging),
			fmt.Sprintf("%d", lagging))
	}

	// Adversarial review triggering & loop completion health.
	adv := s.Reviews.Adversarial
	if (adv.MergedPRs >= 2 && adv.TriggerCoveragePct < 80) || adv.ActiveTasksNoReview >= 2 {
		add("adversarial_trigger_gap", "reviews", "high",
			fmt.Sprintf("Adversarial review trigger gap: %d/%d merged PR(s) reviewed (%.0f%%), %d completed task(s) without review",
				adv.MergedPRsReviewed, adv.MergedPRs, adv.TriggerCoveragePct, adv.ActiveTasksNoReview),
			fmt.Sprintf("coverage=%.0f%%,tasks=%d", adv.TriggerCoveragePct, adv.ActiveTasksNoReview))
	}
	if adv.TotalRounds >= 5 && adv.CompletionRatePct < 70 {
		sev := "medium"
		if adv.CompletionRatePct < 50 {
			sev = "high"
		}
		add("adversarial_completion_drop", "reviews", sev,
			fmt.Sprintf("Adversarial review completion dropped to %.0f%% (%d/%d finished, %d not finished)",
				adv.CompletionRatePct, adv.FinishedRounds, adv.TotalRounds, adv.NotFinishedRounds),
			fmt.Sprintf("%.0f%%", adv.CompletionRatePct))
	}
	if adv.FinishedRounds >= 5 && adv.UncountedRounds*100/adv.FinishedRounds >= 40 {
		add("adversarial_uncounted_rounds", "reviews", "medium",
			fmt.Sprintf("%d/%d finished adversarial review round(s) were never counted", adv.UncountedRounds, adv.FinishedRounds),
			fmt.Sprintf("%d/%d", adv.UncountedRounds, adv.FinishedRounds))
	}
	if adv.AuditsTotal >= 5 && adv.AuditsFailedOrLimited*100/adv.AuditsTotal >= 40 {
		add("audit_failure_spike", "reviews", "high",
			fmt.Sprintf("%d/%d code audit(s) failed or hit usage limits", adv.AuditsFailedOrLimited, adv.AuditsTotal),
			fmt.Sprintf("%d/%d", adv.AuditsFailedOrLimited, adv.AuditsTotal))
	}
	if adv.FleetRecentAuditsTotal > 0 && hasRecentAuditOutage(adv.FleetRecentAuditsTotal, adv.FleetRecentAuditsFailed) {
		add("recent_audit_outage", "reviews", "high",
			fmt.Sprintf("Fleet-wide code audit outage in last 2h: %d/%d recent audit(s) failed or hit usage limits", adv.FleetRecentAuditsFailed, adv.FleetRecentAuditsTotal),
			fmt.Sprintf("%d/%d", adv.FleetRecentAuditsFailed, adv.FleetRecentAuditsTotal))
	} else if hasRecentAuditOutage(adv.RecentAuditsTotal, adv.RecentAuditsFailed) {
		add("recent_audit_outage", "reviews", "high",
			fmt.Sprintf("Code audit outage in last 2h: %d/%d recent audit(s) failed or hit usage limits", adv.RecentAuditsFailed, adv.RecentAuditsTotal),
			fmt.Sprintf("%d/%d", adv.RecentAuditsFailed, adv.RecentAuditsTotal))
	}
	if s.Reviews.ChurnPRCount > 0 {
		add("pr_churn", "reviews", "medium",
			fmt.Sprintf("%d PR(s) showing review whack-a-mole churn", s.Reviews.ChurnPRCount),
			fmt.Sprintf("%d", s.Reviews.ChurnPRCount))
	}
	if s.Reviews.RejectedUnexplained > 0 {
		add("rejected_unexplained", "reviews", "medium",
			fmt.Sprintf("%d rejected audit verdict(s) lacking explanation", s.Reviews.RejectedUnexplained),
			fmt.Sprintf("%d", s.Reviews.RejectedUnexplained))
	}
	if s.Reviews.HasFixProofRate && s.Reviews.FixProofRatePct < 80 {
		add("low_fix_proof_rate", "quality", "medium",
			fmt.Sprintf("Bug-fix test-proof rate is %.1f%% (below 80%%)", s.Reviews.FixProofRatePct),
			fmt.Sprintf("%.1f%%", s.Reviews.FixProofRatePct))
	}

	// Human requests.
	if s.Requests.StaleOver14dCount > 0 {
		add("stale_requests", "operations", "medium",
			fmt.Sprintf("%d open wp request(s) stale for >14 days", s.Requests.StaleOver14dCount),
			fmt.Sprintf("%d", s.Requests.StaleOver14dCount))
	}
	if s.Requests.GuardBlocksNoReq > 0 {
		add("guard_blocks_no_request", "operations", "medium",
			fmt.Sprintf("%d unattended guard block(s) with no wp request filed", s.Requests.GuardBlocksNoReq),
			fmt.Sprintf("%d", s.Requests.GuardBlocksNoReq))
	}
	if s.Requests.QuestionableCount > 0 {
		add("questionable_requests", "operations", "low",
			fmt.Sprintf("%d open wp request(s) may not require a human", s.Requests.QuestionableCount),
			fmt.Sprintf("%d", s.Requests.QuestionableCount))
	}

	// Resources.
	if s.Resources.DiskFreeMB > 0 && s.Resources.DiskFreeMB < 2048 {
		add("low_disk_space", "operations", "high",
			fmt.Sprintf("Disk free space critically low: %.0f MB", s.Resources.DiskFreeMB),
			fmt.Sprintf("%.0fMB", s.Resources.DiskFreeMB))
	} else if (s.Resources.DiskFreeMB > 0 && s.Resources.DiskFreeMB < 10240) || s.Resources.DiskUsedPct >= 85 {
		add("disk_headroom_shrinking", "operations", "medium",
			fmt.Sprintf("Disk headroom shrinking (free=%.0f MB, used=%.1f%%)", s.Resources.DiskFreeMB, s.Resources.DiskUsedPct),
			fmt.Sprintf("%.0fMB", s.Resources.DiskFreeMB))
	}
	if s.Resources.MemFreeMB > 0 && s.Resources.MemFreeMB < 512 {
		add("low_memory", "operations", "high",
			fmt.Sprintf("Free memory critically low: %.0f MB", s.Resources.MemFreeMB),
			fmt.Sprintf("%.0fMB", s.Resources.MemFreeMB))
	}

	// Usage & harness health.
	if s.Usage.WPErrorRatePct >= 10 {
		add("high_wp_error_rate", "sessions", "medium",
			fmt.Sprintf("wp CLI error rate is %.1f%%", s.Usage.WPErrorRatePct),
			fmt.Sprintf("%.1f%%", s.Usage.WPErrorRatePct))
	}
	if s.Usage.MultiCompactionSessions >= 3 {
		add("high_compaction_sessions", "quota", "medium",
			fmt.Sprintf("%d session(s) triggered multiple compactions", s.Usage.MultiCompactionSessions),
			fmt.Sprintf("%d", s.Usage.MultiCompactionSessions))
	}
	if s.Usage.EmptyModelSessions > 0 {
		add("empty_model_sessions", "quota", "low",
			fmt.Sprintf("%d session(s) recorded with an empty model name", s.Usage.EmptyModelSessions),
			fmt.Sprintf("%d", s.Usage.EmptyModelSessions))
	}
	if s.Usage.RateLimit429Count >= 5 {
		add("rate_limit_429s", "quota", "medium",
			fmt.Sprintf("%d HTTP 429 rate-limit events recorded", s.Usage.RateLimit429Count),
			fmt.Sprintf("%d", s.Usage.RateLimit429Count))
	}
	if s.Usage.HeavyModelBabysits > 0 {
		add("heavy_model_babysits", "quota", "low",
			fmt.Sprintf("%d babysit session(s) ran on heavy frontier models", s.Usage.HeavyModelBabysits),
			fmt.Sprintf("%d", s.Usage.HeavyModelBabysits))
	}

	// Token usage, cache regressions, AI failure storms, and review loop storms.
	tb := s.Usage.TokenBurn
	if tb.ReviewTokenSpikeRatio >= 2.5 && (tb.ReviewTokensIn+tb.ReviewTokensOut) >= 2_000_000 {
		add("review_token_burn_spike", "quota", "high",
			fmt.Sprintf("Automated review token burn spiked %.1f× above baseline (%d in / %d out)",
				tb.ReviewTokenSpikeRatio, tb.ReviewTokensIn, tb.ReviewTokensOut),
			fmt.Sprintf("%.1fx", tb.ReviewTokenSpikeRatio))
	}
	if tb.ReviewCalls >= 10 && tb.ReviewFailureRatePct >= 30 {
		add("review_ai_failure_spike", "quota", "high",
			fmt.Sprintf("Automated review AI failure rate is %.0f%% (%d/%d calls failed)",
				tb.ReviewFailureRatePct, tb.ReviewFailedCalls, tb.ReviewCalls),
			fmt.Sprintf("%.0f%%", tb.ReviewFailureRatePct))
	}
	if tb.DecisionCalls >= 5 && tb.DecisionFailedCalls*100/tb.DecisionCalls >= 50 {
		add("decision_ai_failure_spike", "quota", "high",
			fmt.Sprintf("Decision AI task failure rate is %d/%d (check model credits/routing)",
				tb.DecisionFailedCalls, tb.DecisionCalls),
			fmt.Sprintf("%d/%d", tb.DecisionFailedCalls, tb.DecisionCalls))
	}
	if tb.CostSpikeRatio >= 2.5 && tb.SessionCostUSD >= 20 {
		add("session_cost_spike", "quota", "high",
			fmt.Sprintf("Session spend spiked %.1f× above trailing baseline ($%.2f vs $%.2f/day)",
				tb.CostSpikeRatio, tb.SessionCostUSD, tb.BaselineCostPerDayUSD),
			fmt.Sprintf("%.1fx", tb.CostSpikeRatio))
	}
	totalCacheDenom := tb.CacheReadTokens + tb.CacheWriteTokens + tb.UncachedInputTokens
	if (tb.CacheHitDropPct >= 15 && totalCacheDenom >= 500_000) || (tb.CacheWriteTokens > 0 && tb.CacheHitRatioPct < 50 && totalCacheDenom >= 1_000_000) {
		add("cache_hit_regression", "quota", "high",
			fmt.Sprintf("Prompt cache hit ratio degraded to %.1f%% (baseline %.1f%%, drop %.1fpp; read=%d, write=%d)",
				tb.CacheHitRatioPct, tb.BaselineCacheHitPct, tb.CacheHitDropPct, tb.CacheReadTokens, tb.CacheWriteTokens),
			fmt.Sprintf("%.1f%%", tb.CacheHitRatioPct))
	}
	if tb.LoopStormDetected {
		add("review_loop_storm", "quota", "high",
			fmt.Sprintf("Audit/review loop storm on PR #%d (%d audits, %.0f%% of project audits)",
				tb.TopAuditPRNumber, tb.TopAuditPRCount, tb.TopAuditPRSharePct),
			fmt.Sprintf("pr=#%d,audits=%d", tb.TopAuditPRNumber, tb.TopAuditPRCount))
	}

	// Backlog & strategy.
	if s.Backlog.StaleTodoOver30d >= 5 {
		add("stale_todos", "quality", "low",
			fmt.Sprintf("%d To Do issue(s) stale for >30 days", s.Backlog.StaleTodoOver30d),
			fmt.Sprintf("%d", s.Backlog.StaleTodoOver30d))
	}
	if s.Backlog.UngroundedOpenIssues >= 5 {
		add("ungrounded_issues", "strategy", "low",
			fmt.Sprintf("%d open issue(s) untraceable to any project goal", s.Backlog.UngroundedOpenIssues),
			fmt.Sprintf("%d", s.Backlog.UngroundedOpenIssues))
	}
	if s.Backlog.ZeroWorkGoals > 0 {
		add("zero_work_goals", "strategy", "low",
			fmt.Sprintf("%d project goal(s) have zero traced work", s.Backlog.ZeroWorkGoals),
			fmt.Sprintf("%d", s.Backlog.ZeroWorkGoals))
	}
	if s.Backlog.MistakesNoDetCheck > 0 {
		add("mistakes_without_det_check", "quality", "medium",
			fmt.Sprintf("%d recurring mistake class(es) have 0 deterministic checks landed", s.Backlog.MistakesNoDetCheck),
			fmt.Sprintf("%d", s.Backlog.MistakesNoDetCheck))
	}

	// Reviewer self-heartbeats.
	for _, hb := range s.Heartbeats {
		if hb.Enabled && hb.Overdue {
			add("reviewer_heartbeat_overdue:"+hb.Cadence, "operations", "high",
				fmt.Sprintf("Periodic reviewer %s cadence is overdue", hb.Cadence),
				hb.Cadence)
		}
	}

	s.Anomalies = anomalies
	s.Incident = EvaluateIncident(s)
}

// ComputeDelta compares curr against an optional previous baseline snapshot.
func ComputeDelta(prev *Snapshot, curr Snapshot) Delta {
	if prev == nil {
		d := Delta{
			HasBaseline:          false,
			NewAnomalies:         slices.Clone(curr.Anomalies),
			HasSignificantChange: len(curr.Anomalies) > 0 || len(curr.Errors) > 0,
		}
		return d
	}

	prevAt := prev.CapturedAt
	d := Delta{
		HasBaseline:    true,
		PrevCapturedAt: &prevAt,
	}

	type metricSpec struct {
		key          string
		label        string
		prevVal      float64
		currVal      float64
		unit         string
		lowerIsWorse bool
		sigAbsDelta  float64
		sigRelPct    float64
		sigMinBase   float64
		skip         bool
	}

	specs := []metricSpec{
		{key: "ci_stalled_merges", label: "Stalled PR merges", prevVal: float64(prev.CI.StalledMerges), currVal: float64(curr.CI.StalledMerges), sigAbsDelta: 1},
		{key: "babysitter_quota_paused", label: "Quota-paused babysitters", prevVal: float64(prev.Problems.Babysitters.QuotaPaused), currVal: float64(curr.Problems.Babysitters.QuotaPaused), sigAbsDelta: 2},
		{key: "ci_queue_wait_p50_sec", label: "CI queue wait p50", prevVal: prev.CI.QueueWaitP50Sec, currVal: curr.CI.QueueWaitP50Sec, unit: "s", sigAbsDelta: 30, sigRelPct: 25, sigMinBase: 30},
		{key: "ci_queue_wait_p90_sec", label: "CI queue wait p90", prevVal: prev.CI.QueueWaitP90Sec, currVal: curr.CI.QueueWaitP90Sec, unit: "s", sigAbsDelta: 60, sigRelPct: 25, sigMinBase: 60},
		{key: "ci_run_duration_p50_sec", label: "CI run duration p50", prevVal: prev.CI.RunDurationP50Sec, currVal: curr.CI.RunDurationP50Sec, unit: "s", sigAbsDelta: 30, sigRelPct: 20, sigMinBase: 60},
		{key: "ci_run_duration_p90_sec", label: "CI run duration p90", prevVal: prev.CI.RunDurationP90Sec, currVal: curr.CI.RunDurationP90Sec, unit: "s", sigAbsDelta: 60, sigRelPct: 20, sigMinBase: 120},
		{key: "ci_open_to_merge_p50_min", label: "PR open-to-merge p50", prevVal: prev.CI.OpenToMergeP50Min, currVal: curr.CI.OpenToMergeP50Min, unit: "m", sigAbsDelta: 15, sigRelPct: 25, sigMinBase: 30},
		{key: "ci_open_to_merge_p90_min", label: "PR open-to-merge p90", prevVal: prev.CI.OpenToMergeP90Min, currVal: curr.CI.OpenToMergeP90Min, unit: "m", sigAbsDelta: 30, sigRelPct: 25, sigMinBase: 60},
		{key: "unacked_problems", label: "Unacked problems", prevVal: float64(prev.Problems.UnackedProblems), currVal: float64(curr.Problems.UnackedProblems), sigAbsDelta: 1},
		{key: "stalled_collectors", label: "Stalled collectors", prevVal: float64(prev.Problems.StalledCollectors), currVal: float64(curr.Problems.StalledCollectors), sigAbsDelta: 1},
		{key: "failing_ai_tasks", label: "Failing AI tasks", prevVal: float64(prev.Problems.FailingAITasks), currVal: float64(curr.Problems.FailingAITasks), sigAbsDelta: 1},
		{key: "duplicate_dispatch", label: "Duplicate dispatches", prevVal: float64(prev.Duplicates.DuplicateDispatchCount), currVal: float64(curr.Duplicates.DuplicateDispatchCount), sigAbsDelta: 1},
		{key: "duplicate_prs", label: "Duplicate open PRs", prevVal: float64(prev.Duplicates.DuplicatePRCount), currVal: float64(curr.Duplicates.DuplicatePRCount), sigAbsDelta: 1},
		{key: "stranded_work", label: "Stranded work items", prevVal: float64(prev.Stranded.EffectiveTotal()), currVal: float64(curr.Stranded.EffectiveTotal()), sigAbsDelta: 1},
		{key: "unfinished_review_rounds", label: "Unfinished review rounds", prevVal: float64(prev.Reviews.UnfinishedRounds), currVal: float64(curr.Reviews.UnfinishedRounds), sigAbsDelta: 1},
		{key: "skip_review_count", label: "--skip-review count", prevVal: float64(prev.Reviews.SkipReviewCount), currVal: float64(curr.Reviews.SkipReviewCount), sigAbsDelta: 1},
		{key: "coderabbit_missing", label: "CodeRabbit missing PRs", prevVal: float64(prev.Reviews.CodeRabbitMissing), currVal: float64(curr.Reviews.CodeRabbitMissing), sigAbsDelta: 1},
		{key: "forge_sync_halted_prs", label: "ForgeSync halted PRs", prevVal: float64(prev.ForgeSync.HaltedPRCount), currVal: float64(curr.ForgeSync.HaltedPRCount), sigAbsDelta: 1},
		{
			key:          "adversarial_completion_rate_pct",
			label:        "Adversarial review completion rate",
			prevVal:      prev.Reviews.Adversarial.CompletionRatePct,
			currVal:      curr.Reviews.Adversarial.CompletionRatePct,
			unit:         "%",
			lowerIsWorse: true,
			sigAbsDelta:  10,
			skip:         prev.Reviews.Adversarial.TotalRounds < 3 || curr.Reviews.Adversarial.TotalRounds < 3,
		},
		{
			key:          "cache_hit_ratio_pct",
			label:        "Prompt cache hit ratio",
			prevVal:      prev.Usage.TokenBurn.CacheHitRatioPct,
			currVal:      curr.Usage.TokenBurn.CacheHitRatioPct,
			unit:         "%",
			lowerIsWorse: true,
			sigAbsDelta:  10,
			skip:         prev.Usage.TokenBurn.CacheHitRatioPct == 0 || curr.Usage.TokenBurn.CacheHitRatioPct == 0,
		},
		{key: "churn_prs", label: "High-churn PRs", prevVal: float64(prev.Reviews.ChurnPRCount), currVal: float64(curr.Reviews.ChurnPRCount), sigAbsDelta: 1},
		{
			key:          "fix_proof_rate_pct",
			label:        "Bug-fix test-proof rate",
			prevVal:      prev.Reviews.FixProofRatePct,
			currVal:      curr.Reviews.FixProofRatePct,
			unit:         "%",
			lowerIsWorse: true,
			sigAbsDelta:  5,
			skip:         !prev.Reviews.HasFixProofRate || !curr.Reviews.HasFixProofRate,
		},
		{key: "open_requests", label: "Open wp requests", prevVal: float64(prev.Requests.OpenCount), currVal: float64(curr.Requests.OpenCount), sigAbsDelta: 2},
		{key: "stale_requests", label: "Stale (>14d) requests", prevVal: float64(prev.Requests.StaleOver14dCount), currVal: float64(curr.Requests.StaleOver14dCount), sigAbsDelta: 1},
		{key: "disk_free_mb", label: "Disk free space", prevVal: prev.Resources.DiskFreeMB, currVal: curr.Resources.DiskFreeMB, unit: "MB", lowerIsWorse: true, sigAbsDelta: 1024, sigRelPct: 15, sigMinBase: 1024},
		{key: "multi_compaction_sessions", label: "Multi-compaction sessions", prevVal: float64(prev.Usage.MultiCompactionSessions), currVal: float64(curr.Usage.MultiCompactionSessions), sigAbsDelta: 2},
		{key: "wp_error_rate_pct", label: "wp CLI error rate", prevVal: prev.Usage.WPErrorRatePct, currVal: curr.Usage.WPErrorRatePct, unit: "%", sigAbsDelta: 2},
		{key: "stale_todo_over_30d", label: "Stale (>30d) To Do items", prevVal: float64(prev.Backlog.StaleTodoOver30d), currVal: float64(curr.Backlog.StaleTodoOver30d), sigAbsDelta: 3},
		{key: "ungrounded_open_issues", label: "Ungrounded open issues", prevVal: float64(prev.Backlog.UngroundedOpenIssues), currVal: float64(curr.Backlog.UngroundedOpenIssues), sigAbsDelta: 3},
		{key: "open_mistake_classes", label: "Open mistake classes", prevVal: float64(prev.Backlog.OpenMistakeClasses), currVal: float64(curr.Backlog.OpenMistakeClasses), sigAbsDelta: 1},
	}

	const eps = 1e-9
	for _, sp := range specs {
		if sp.skip {
			continue
		}
		diff := sp.currVal - sp.prevVal
		if math.Abs(diff) < eps {
			continue
		}
		worse := diff > 0
		if sp.lowerIsWorse {
			worse = diff < 0
		}
		md := MetricDelta{
			Key:      sp.key,
			Label:    sp.label,
			Previous: sp.prevVal,
			Current:  sp.currVal,
			Delta:    diff,
			Unit:     sp.unit,
			Worse:    worse,
			Improved: !worse,
		}
		if worse {
			absDiff := math.Abs(diff)
			if sp.sigAbsDelta > 0 && absDiff >= sp.sigAbsDelta {
				md.Significant = true
			} else if sp.sigRelPct > 0 && sp.prevVal >= sp.sigMinBase && (absDiff/sp.prevVal)*100 >= sp.sigRelPct {
				md.Significant = true
			}
		}
		if md.Significant {
			d.HasSignificantChange = true
		}
		d.Metrics = append(d.Metrics, md)
	}

	prevCodes := make(map[string]bool, len(prev.Anomalies))
	for _, a := range prev.Anomalies {
		prevCodes[a.Code] = true
	}
	currCodes := make(map[string]bool, len(curr.Anomalies))
	for _, a := range curr.Anomalies {
		currCodes[a.Code] = true
		if !prevCodes[a.Code] {
			d.NewAnomalies = append(d.NewAnomalies, a)
		}
	}
	for _, a := range prev.Anomalies {
		if !currCodes[a.Code] {
			d.ResolvedAnomalies = append(d.ResolvedAnomalies, a.Code)
		}
	}

	if len(d.NewAnomalies) > 0 || len(d.ResolvedAnomalies) > 0 || len(curr.Errors) > 0 {
		d.HasSignificantChange = true
	}

	return d
}

// StripServerWide removes instance-wide operational, host resource, and
// cross-user usage telemetry from s so non-admin project viewers and
// viewer-readable project pages never see server-wide data.
// Project-scoped problem signals (StalledJobs, StaleBabysits, StuckSessions)
// are preserved. Its anomalies are detected again from what is left, so none
// of them, nor its count or summary, can carry server-wide data.
func StripServerWide(s *Snapshot) {
	if s == nil {
		return
	}
	// StalledJobs counts the server-wide job_health entries that are stalled
	// or stuck (those with StalledSince); take them out to leave the project's.
	projectStalledJobs := s.Problems.StalledJobs
	for _, j := range s.Problems.Jobs {
		if !j.StalledSince.IsZero() {
			projectStalledJobs--
		}
	}
	projectStalledJobs = max(0, projectStalledJobs)
	s.CI.FleetMergeLines = nil
	s.CI.FleetUrgentPRStalls = nil
	s.CI.FleetGreenUnarmedDrafts = nil
	s.CI.FleetBrokenDefaultBranches = nil
	s.Problems = ProblemsSnapshot{
		StalledJobs:   projectStalledJobs,
		StaleBabysits: s.Problems.StaleBabysits,
		StuckSessions: s.Problems.StuckSessions,
		Babysitters:   s.Problems.Babysitters,
	}
	s.Reviews.Adversarial.FleetRecentAuditsTotal = 0
	s.Reviews.Adversarial.FleetRecentAuditsFailed = 0
	s.Resources = ResourcesSnapshot{}
	s.Triage = nil
	s.ForgeSync.DaemonProbeStatus = ""
	s.ForgeSync.DaemonVersion = ""
	s.ForgeSync.DaemonProbeError = ""
	s.Usage.MultiCompactionSessions = 0
	s.Usage.TotalCompactions = 0
	s.Usage.WPErrorRatePct = 0
	s.Usage.WPCommandCount = 0
	s.Usage.RateLimit429Count = 0
	s.Usage.OpenLLMsSharePct = 0
	s.Usage.TotalCostUSD = 0
	s.Usage.QuotaUtilizationPct = nil
	// Keep only project-scoped audit loop storm metrics in TokenBurn.
	s.Usage.TokenBurn = TokenBurnSnapshot{
		TopAuditPRNumber:   s.Usage.TokenBurn.TopAuditPRNumber,
		TopAuditPRCount:    s.Usage.TokenBurn.TopAuditPRCount,
		TopAuditPRSharePct: s.Usage.TokenBurn.TopAuditPRSharePct,
		LoopStormDetected:  s.Usage.TokenBurn.LoopStormDetected,
	}

	if len(s.Errors) > 0 {
		filtered := make([]CheckError, 0, len(s.Errors))
		for _, ce := range s.Errors {
			if !isServerWideErrorSource(ce.Source) {
				filtered = append(filtered, ce)
			}
		}
		s.Errors = filtered
	}
	DetectAnomalies(s)
}

// stalledJobsText is the stalled_jobs anomaly's summary and value for n jobs.
func stalledJobsText(n int) (summary, value string) {
	return fmt.Sprintf("%d stalled background job(s)", n), strconv.Itoa(n)
}

func isServerWideErrorSource(src string) bool {
	s := strings.ToLower(strings.TrimSpace(src))
	if s == "problems.stalled_jobs" || s == "problems.stale_babysits" || s == "problems.stuck_sessions" || s == "problems.babysitters" {
		return false
	}
	return s == "problems" || strings.HasPrefix(s, "problems.") ||
		s == "ci.fleet_merge_lines" ||
		s == "ci.fleet_urgent_pr_stalls" ||
		s == "ci.fleet_green_unarmed_drafts" ||
		s == "ci.fleet_broken_default_branches" ||
		s == "reviews.fleet_recent_audits" ||
		s == "resources" || strings.HasPrefix(s, "resources.") ||
		s == "forge_sync.daemon" ||
		strings.Contains(s, "ai_calls") ||
		s == "usage.compactions" ||
		s == "usage.fact_tool_calls" ||
		s == "usage.cli_hours" ||
		s == "usage.token_burn" ||
		s == "usage.cache_health"
}

// FormatSnapshotMarkdown renders a compact, deterministic Markdown summary of
// snap and delta for CLI output (`wp report health`) and LLM prompt injection.
func FormatSnapshotMarkdown(snap Snapshot, delta Delta) string {
	var b strings.Builder

	header := "Project Health Snapshot"
	if snap.ProjectKey != "" {
		header += " (" + snap.ProjectKey + ")"
	}
	fmt.Fprintf(&b, "### %s\n", header)

	meta := make([]string, 0, 3)
	if snap.Cadence != "" {
		meta = append(meta, "Cadence: "+snap.Cadence)
	}
	if !snap.CapturedAt.IsZero() {
		meta = append(meta, "Captured: "+snap.CapturedAt.UTC().Format(time.RFC3339))
	}
	if snap.WindowDays > 0 {
		meta = append(meta, fmt.Sprintf("Window: %dd", snap.WindowDays))
	}
	if len(meta) > 0 {
		b.WriteString(strings.Join(meta, " | ") + "\n")
	}

	// Collector errors (ADR139).
	if len(snap.Errors) > 0 {
		b.WriteString("\n#### Collector Errors (Incomplete Telemetry)\n")
		for _, ce := range snap.Errors {
			fmt.Fprintf(&b, "- **%s**: %s\n", ce.Source, ce.Error)
		}
	}

	// Anomalies & baseline diff.
	newCodes := make(map[string]bool, len(delta.NewAnomalies))
	for _, a := range delta.NewAnomalies {
		newCodes[a.Code] = true
	}
	if len(snap.Anomalies) > 0 || len(delta.ResolvedAnomalies) > 0 {
		b.WriteString("\n#### Deterministic Anomalies\n")
		for _, a := range snap.Anomalies {
			tag := ""
			if delta.HasBaseline && newCodes[a.Code] {
				tag = " [NEW]"
			}
			fmt.Fprintf(&b, "- [%s] `%s` (%s)%s: %s\n", strings.ToUpper(a.Severity), a.Code, a.Category, tag, a.Summary)
		}
		if len(delta.ResolvedAnomalies) > 0 {
			fmt.Fprintf(&b, "- Resolved since baseline: %s\n", strings.Join(delta.ResolvedAnomalies, ", "))
		}
	} else {
		b.WriteString("\n#### Deterministic Anomalies\n- None detected.\n")
	}

	// Baseline metric deltas.
	if delta.HasBaseline {
		b.WriteString("\n#### Delta Since Baseline")
		if delta.PrevCapturedAt != nil && !delta.PrevCapturedAt.IsZero() {
			fmt.Fprintf(&b, " (%s)", delta.PrevCapturedAt.UTC().Format(time.RFC3339))
		}
		b.WriteString("\n")
		if len(delta.Metrics) == 0 {
			b.WriteString("- No numeric metric changes.\n")
		} else {
			b.WriteString("| Metric | Previous | Current | Delta | Direction |\n")
			b.WriteString("| --- | ---: | ---: | ---: | --- |\n")
			for _, m := range delta.Metrics {
				dir := "improved"
				if m.Worse {
					dir = "WORSE"
				}
				fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n",
					m.Label,
					formatMetricValue(m.Previous, m.Unit),
					formatMetricValue(m.Current, m.Unit),
					formatSignedDelta(m.Delta, m.Unit),
					dir,
				)
			}
		}
	}

	// CI & Merge Latency.
	b.WriteString("\n#### CI & Merge Latency\n")
	fmt.Fprintf(&b, "- Runs: queued=%d, running=%d, failed_24h=%d/%d, stalled_merges=%d\n",
		snap.CI.QueuedRuns, snap.CI.RunningRuns, snap.CI.FailedRuns24h, snap.CI.TotalRuns24h, snap.CI.StalledMerges)
	fmt.Fprintf(&b, "- Queue wait: p50=%.0fs, p90=%.0fs | Run duration: p50=%.0fs, p90=%.0fs | Open-to-merge: p50=%.0fm, p90=%.0fm\n",
		snap.CI.QueueWaitP50Sec, snap.CI.QueueWaitP90Sec,
		snap.CI.RunDurationP50Sec, snap.CI.RunDurationP90Sec,
		snap.CI.OpenToMergeP50Min, snap.CI.OpenToMergeP90Min)
	if len(snap.CI.MergeLines) > 0 || len(snap.CI.FleetMergeLines) > 0 {
		writeLines := func(label string, lines []MergeLineStatus) {
			if len(lines) == 0 {
				return
			}
			fmt.Fprintf(&b, "- %s:\n", label)
			for _, l := range lines {
				status := "ok"
				switch {
				case l.Stalled:
					status = "STALLED"
				case l.LineFrozen:
					status = "FROZEN"
				case l.FrontWaiting:
					status = "FRONT_WAITING"
				}
				where := l.Repo
				if l.Base != "" && l.Base != "main" {
					where += " (" + l.Base + ")"
				}
				where = sanitizeUntrustedLine(where)
				fmt.Fprintf(&b, "  - `%s` [%s]: armed=%d, moving=%d, resting=%d, needs_person=%d, gave_up=%d, no_babysitter=%d, merges_24h=%d",
					where, status, l.Armed, l.Moving, l.Resting, l.NeedsPersonCount, l.GaveUpCount, l.NoBabysitterCount, l.Merges24h)
				if l.FrontPR > 0 {
					draftTag := ""
					if l.FrontDraft {
						draftTag = " [draft]"
					}
					fmt.Fprintf(&b, " | front=#%d%s (%s, at_front=%s, wait=%s: %s)",
						l.FrontPR, draftTag, sanitizeUntrustedLine(l.FrontState), formatStallDuration(l.AtFrontSec), formatStallDuration(l.FrontWaitSec), cmpStr(sanitizeUntrustedLine(l.FrontWait), "none"))
				}
				b.WriteByte('\n')
			}
		}
		writeLines("Merge lines", snap.CI.MergeLines)
		writeLines("Fleet stalled merge lines (other repos)", snap.CI.FleetMergeLines)
	}
	if len(snap.CI.UrgentPRStalls) > 0 || len(snap.CI.FleetUrgentPRStalls) > 0 {
		writeUrgent := func(label string, list []UrgentPRStall) {
			if len(list) == 0 {
				return
			}
			fmt.Fprintf(&b, "- %s:\n", label)
			for _, u := range list {
				draftTag := ""
				if u.Draft {
					draftTag = " [draft]"
				}
				fmt.Fprintf(&b, "  - `%s#%d`%s [%s] wait=%s, babysit=%s, ci=%s, gate_open=%d: %s\n",
					sanitizeUntrustedLine(u.Repo), u.Number, draftTag, sanitizeUntrustedLine(u.Reason),
					formatStallDuration(u.WaitSec), cmpStr(sanitizeUntrustedLine(u.BabysitState), "none"),
					cmpStr(sanitizeUntrustedLine(u.CIState), "none"), u.GateOpen,
					cmpStr(sanitizeUntrustedLine(u.Detail), "stalled outside merge line"))
			}
		}
		writeUrgent("Stalled ci-urgent PRs", snap.CI.UrgentPRStalls)
		writeUrgent("Fleet stalled ci-urgent PRs (other repos)", snap.CI.FleetUrgentPRStalls)
	}
	if len(snap.CI.BrokenDefaultBranches) > 0 || len(snap.CI.FleetBrokenDefaultBranches) > 0 {
		writeMains := func(label string, list []BrokenDefaultBranch) {
			if len(list) == 0 {
				return
			}
			fmt.Fprintf(&b, "- %s:\n", label)
			for _, m := range list {
				fmt.Fprintf(&b, "  - `%s %s`: run #%d %s (%s ago)\n",
					sanitizeUntrustedLine(m.Repo), sanitizeUntrustedLine(m.Branch),
					m.RunNumber, sanitizeUntrustedLine(m.Status), formatStallDuration(m.AgeSec))
			}
		}
		writeMains("Broken default branches", snap.CI.BrokenDefaultBranches)
		writeMains("Fleet broken default branches (other repos)", snap.CI.FleetBrokenDefaultBranches)
	}
	if len(snap.CI.GreenUnarmedDrafts) > 0 || len(snap.CI.FleetGreenUnarmedDrafts) > 0 {
		writeGreen := func(label string, list []GreenUnarmedDraft) {
			if len(list) == 0 {
				return
			}
			fmt.Fprintf(&b, "- %s:\n", label)
			for _, g := range list {
				fmt.Fprintf(&b, "  - `%s#%d`: %s\n",
					sanitizeUntrustedLine(g.Repo), g.Number, cmpStr(sanitizeUntrustedLine(g.Title), "green unarmed draft"))
			}
		}
		writeGreen("Green unarmed draft PRs", snap.CI.GreenUnarmedDrafts)
		writeGreen("Fleet green unarmed draft PRs (other repos)", snap.CI.FleetGreenUnarmedDrafts)
	}
	if len(snap.CI.SlowestTests) > 0 {
		b.WriteString("- Slowest tests:\n")
		for _, st := range snap.CI.SlowestTests {
			pkg := ""
			if st.Package != "" {
				pkg = " (" + st.Package + ")"
			}
			fmt.Fprintf(&b, "  - `%s`%s: %.1fs\n", st.Name, pkg, st.DurationSec)
		}
	}

	// Problems, jobs, collectors.
	b.WriteString("\n#### Operations & Problems\n")
	fmt.Fprintf(&b, "- Unacked problems=%d, stalled_jobs=%d, stalled_collectors=%d, failing_ai_tasks=%d, dropped_sessions=%d, stale_babysits=%d, stuck_sessions=%d\n",
		snap.Problems.UnackedProblems, snap.Problems.StalledJobs, snap.Problems.StalledCollectors,
		snap.Problems.FailingAITasks, snap.Problems.DroppedSessions, snap.Problems.StaleBabysits, snap.Problems.StuckSessions)
	writeBabysitters := func(label string, bh BabysitterHealth) {
		if bh.ActiveTotal == 0 && bh.GaveUp24h == 0 && bh.NoBabysitterArmed == 0 && bh.NeedsPerson24h == 0 {
			return
		}
		fmt.Fprintf(&b, "- %s: active=%d (armed=%d), quota_paused=%d, resting=%d, needs_person=%d (24h=%d, automation_gaps=%d), fault_backoff=%d, gave_up_24h=%d, no_babysitter_armed=%d",
			label, bh.ActiveTotal, bh.ArmedActive, bh.QuotaPaused, bh.Resting, bh.NeedsPerson, bh.NeedsPerson24h, bh.NeedsPersonGap24h, bh.FaultBackoff, bh.GaveUp24h, bh.NoBabysitterArmed)
		if bh.OldestPausedSec > 0 {
			fmt.Fprintf(&b, ", oldest_paused=%s", formatStallDuration(bh.OldestPausedSec))
		}
		if len(bh.PausedCLIs) > 0 {
			fmt.Fprintf(&b, ", paused_clis=%s", sanitizeUntrustedLine(strings.Join(bh.PausedCLIs, ",")))
		}
		b.WriteByte('\n')
		for _, tr := range bh.NeedsPersonTriggers {
			site := ""
			if tr.TriggerSite != "" {
				site = " @" + sanitizeUntrustedLine(tr.TriggerSite)
			}
			samples := ""
			if len(tr.SamplePRs) > 0 {
				samples = " [" + sanitizeUntrustedLine(strings.Join(tr.SamplePRs, ", ")) + "]"
			}
			fmt.Fprintf(&b, "  - needs_person `%s` (%s%s): 24h=%d, distinct_prs=%d, active=%d%s\n",
				sanitizeUntrustedLine(tr.ReasonKind), sanitizeUntrustedLine(tr.Category), site,
				tr.Count24h, tr.DistinctPRs, tr.ActivePRs, samples)
		}
	}
	writeBabysitters("Babysitters (project)", snap.Problems.Babysitters)
	if snap.Problems.FleetBabysitters != nil {
		writeBabysitters("Babysitters (fleet)", *snap.Problems.FleetBabysitters)
	}
	for _, p := range snap.Problems.Problems {
		fmt.Fprintf(&b, "  - Problem `%s` (%s): %s\n", p.Kind, p.Subject, p.Summary)
	}
	for _, af := range snap.Problems.AITaskFailures {
		fmt.Fprintf(&b, "  - AI failure `%s` (%s): count=%d %s\n", af.Kind, af.Model, af.Count, af.LastError)
	}

	// Duplicates & Stranded Work.
	b.WriteString("\n#### Duplicates & Stranded Work\n")
	fmt.Fprintf(&b, "- Duplicates: dispatch_24h=%d, open_prs=%d\n",
		snap.Duplicates.DuplicateDispatchCount, snap.Duplicates.DuplicatePRCount)
	for _, di := range snap.Duplicates.Issues {
		fmt.Fprintf(&b, "  - `%s`: sessions=%d, open_prs=%d %s\n", di.IssueKey, di.SessionCount, di.OpenPRCount, di.Detail)
	}
	fmt.Fprintf(&b, "- Stranded: total=%d (unpushed=%d, dirty_worktrees=%d, branches_without_pr=%d, killed_ships=%d, done_with_open_child=%d)\n",
		snap.Stranded.EffectiveTotal(), snap.Stranded.UnpushedBranches, snap.Stranded.DirtyIdleWorktrees,
		snap.Stranded.BranchesWithoutPR, snap.Stranded.KilledShips, snap.Stranded.DoneWithOpenChild)
	for _, ss := range snap.Stranded.Samples {
		fmt.Fprintf(&b, "  - [%s] %s %s\n", ss.Kind, ss.IssueKey, ss.Detail)
	}

	// ForgeSync health.
	if snap.ForgeSync.StaleWaypointRepos > 0 || snap.ForgeSync.HaltedPRCount > 0 || snap.ForgeSync.DaemonProbeStatus != "" {
		b.WriteString("\n#### ForgeSync Health\n")
		fmt.Fprintf(&b, "- Stale waypoint repos=%d, halted PRs=%d (secret/gitleaks blocks=%d)",
			snap.ForgeSync.StaleWaypointRepos, snap.ForgeSync.HaltedPRCount, snap.ForgeSync.SecretBlockPRCount)
		if snap.ForgeSync.DaemonProbeStatus != "" {
			fmt.Fprintf(&b, ", daemon /healthz=%s", snap.ForgeSync.DaemonProbeStatus)
			if snap.ForgeSync.DaemonVersion != "" {
				fmt.Fprintf(&b, " (%s)", snap.ForgeSync.DaemonVersion)
			}
		}
		b.WriteByte('\n')
		for _, hp := range snap.ForgeSync.HaltedPRs {
			kind := "sync-halt"
			if hp.SecretBlock {
				kind = "gitleaks/secret-block"
			}
			fmt.Fprintf(&b, "  - PR #%d [%s]: %s\n", hp.Number, kind, hp.Reason)
		}
	}

	// Reviews & Quality.
	b.WriteString("\n#### Reviews & Quality\n")
	fmt.Fprintf(&b, "- Unfinished rounds=%d, skip_review=%d (missing_retro=%d), zero_gate_merges=%d, coderabbit_missing=%d, forge_sync_lagging=%d, churn_prs=%d, rejected_unexplained=%d, fixes_of_fixes=%d\n",
		snap.Reviews.UnfinishedRounds, snap.Reviews.SkipReviewCount, snap.Reviews.SkipMissingRetro,
		snap.Reviews.ZeroGateMerges, snap.Reviews.CodeRabbitMissing, snap.Reviews.ForgeSyncLagging,
		snap.Reviews.ChurnPRCount, snap.Reviews.RejectedUnexplained, snap.Reviews.FixesOfFixesCount)
	if snap.Reviews.CodeRabbit.Enabled {
		cr := snap.Reviews.CodeRabbit
		fmt.Fprintf(&b, "- CodeRabbit: reviewed=%d/%d eligible PRs, asks=%d, rate_limited=%d, deferred=%d (oldest=%.1fh), top_pr=#%d (%d fires, %.0f%%), starved=%t, silent=%t\n",
			cr.ReviewedPRs, cr.EligiblePRs, cr.AsksPosted, cr.RateLimitedAsks, cr.DeferredPRs,
			cr.OldestDeferredHours, cr.TopPRNumber, cr.TopPRFires, cr.TopPRSharePct, cr.QuotaStarved, cr.SilentNonFiring)
	}
	if snap.Reviews.Adversarial.TotalRounds > 0 || snap.Reviews.Adversarial.MergedPRs > 0 || snap.Reviews.Adversarial.AuditsTotal > 0 || snap.Reviews.Adversarial.RecentAuditsTotal > 0 || snap.Reviews.Adversarial.FleetRecentAuditsTotal > 0 {
		adv := snap.Reviews.Adversarial
		fmt.Fprintf(&b, "- Adversarial reviews: rounds=%d (finished=%d/%.0f%%, uncounted=%d, not_finished=%d), merged_prs_reviewed=%d/%d (%.0f%%), tasks_no_review=%d, quota_deferred=%d, audits=%d (failed/limited=%d)",
			adv.TotalRounds, adv.FinishedRounds, adv.CompletionRatePct, adv.UncountedRounds, adv.NotFinishedRounds,
			adv.MergedPRsReviewed, adv.MergedPRs, adv.TriggerCoveragePct, adv.ActiveTasksNoReview,
			adv.QuotaDeferredRounds, adv.AuditsTotal, adv.AuditsFailedOrLimited)
		if adv.RecentAuditsTotal > 0 {
			fmt.Fprintf(&b, ", recent_2h_audits=%d/%d failed", adv.RecentAuditsFailed, adv.RecentAuditsTotal)
		}
		if adv.FleetRecentAuditsTotal > 0 {
			fmt.Fprintf(&b, ", fleet_2h_audits=%d/%d failed", adv.FleetRecentAuditsFailed, adv.FleetRecentAuditsTotal)
		}
		b.WriteByte('\n')
	}
	if snap.Reviews.HasFixProofRate {
		fmt.Fprintf(&b, "- Bug-fix test-proof rate: %.1f%%\n", snap.Reviews.FixProofRatePct)
	}
	for _, cp := range snap.Reviews.ChurnPRs {
		fmt.Fprintf(&b, "  - Churn PR #%d (%s): rounds=%d, commits=%d %s\n", cp.Number, cp.IssueKey, cp.Rounds, cp.Commits, cp.Title)
	}

	// Requests.
	b.WriteString("\n#### Human Requests\n")
	fmt.Fprintf(&b, "- Open=%d, stale_over_14d=%d, guard_blocks_no_req=%d, questionable=%d\n",
		snap.Requests.OpenCount, snap.Requests.StaleOver14dCount, snap.Requests.GuardBlocksNoReq, snap.Requests.QuestionableCount)
	for _, fr := range snap.Requests.Flagged {
		fmt.Fprintf(&b, "  - Request `%s` (%dd): %s — %s\n", fr.ID, fr.AgeDays, fr.Title, fr.Reason)
	}

	// Resources.
	b.WriteString("\n#### Host Resources\n")
	fmt.Fprintf(&b, "- Disk free=%.0f MB (used=%.1f%%), DB=%.1f MB, transcripts=%.1f MB, mem_free=%.0f MB, last_tidy_reclaimed=%.1f MB\n",
		snap.Resources.DiskFreeMB, snap.Resources.DiskUsedPct, snap.Resources.DBSizeMB,
		snap.Resources.TranscriptSizeMB, snap.Resources.MemFreeMB, snap.Resources.LastTidyReclaimedMB)

	// Usage & Quota.
	b.WriteString("\n#### Usage, Harnesses & Quota\n")
	fmt.Fprintf(&b, "- Sessions=%d, multi_compaction=%d, wp_error_rate=%.1f%%, empty_model=%d, heavy_babysits=%d, 429s=%d, openllms_share=%.1f%%, cost=$%.2f\n",
		snap.Usage.SessionsCount, snap.Usage.MultiCompactionSessions, snap.Usage.WPErrorRatePct,
		snap.Usage.EmptyModelSessions, snap.Usage.HeavyModelBabysits, snap.Usage.RateLimit429Count,
		snap.Usage.OpenLLMsSharePct, snap.Usage.TotalCostUSD)
	tb := snap.Usage.TokenBurn
	if tb.ReviewCalls > 0 || tb.DecisionCalls > 0 || tb.CacheReadTokens+tb.CacheWriteTokens > 0 || tb.LoopStormDetected {
		fmt.Fprintf(&b, "- Token burn guard: review_ai=%d calls (%d failed, %.0f%%, in=%d, out=%d, spike=%.1f×), decision_ai=%d (%d failed), cache_hit=%.1f%% (baseline=%.1f%%, drop=%.1fpp), cost_spike=%.1f×, loop_storm=%t\n",
			tb.ReviewCalls, tb.ReviewFailedCalls, tb.ReviewFailureRatePct, tb.ReviewTokensIn, tb.ReviewTokensOut, tb.ReviewTokenSpikeRatio,
			tb.DecisionCalls, tb.DecisionFailedCalls, tb.CacheHitRatioPct, tb.BaselineCacheHitPct, tb.CacheHitDropPct,
			tb.CostSpikeRatio, tb.LoopStormDetected)
	}
	if len(snap.Usage.QuotaUtilizationPct) > 0 {
		keys := make([]string, 0, len(snap.Usage.QuotaUtilizationPct))
		for k := range snap.Usage.QuotaUtilizationPct {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%.1f%%", k, snap.Usage.QuotaUtilizationPct[k]))
		}
		fmt.Fprintf(&b, "- Quota utilization: %s\n", strings.Join(parts, ", "))
	}

	// Backlog & Strategy.
	b.WriteString("\n#### Backlog & Strategy\n")
	fmt.Fprintf(&b, "- Open issues=%d, stale_todo_30d=%d, ungrounded_open=%d, zero_work_goals=%d, open_mistake_classes=%d (no_det_check=%d)\n",
		snap.Backlog.OpenIssues, snap.Backlog.StaleTodoOver30d, snap.Backlog.UngroundedOpenIssues,
		snap.Backlog.ZeroWorkGoals, snap.Backlog.OpenMistakeClasses, snap.Backlog.MistakesNoDetCheck)

	// Heartbeats.
	if len(snap.Heartbeats) > 0 {
		b.WriteString("\n#### Periodic Reviewer Heartbeats\n")
		for _, hb := range snap.Heartbeats {
			lastOK := "never"
			if hb.LastSuccessAt != nil && !hb.LastSuccessAt.IsZero() {
				lastOK = hb.LastSuccessAt.UTC().Format(time.RFC3339)
			}
			overdueTag := ""
			if hb.Overdue {
				overdueTag = " [OVERDUE]"
			}
			fmt.Fprintf(&b, "- %s: enabled=%t, last_status=%s, last_success=%s%s\n",
				hb.Cadence, hb.Enabled, hb.LastStatus, lastOK, overdueTag)
		}
	}

	return b.String()
}

func formatMetricValue(v float64, unit string) string {
	if math.Abs(v-math.Round(v)) < 1e-6 {
		return fmt.Sprintf("%.0f%s", v, unit)
	}
	return fmt.Sprintf("%.1f%s", v, unit)
}

func formatSignedDelta(v float64, unit string) string {
	sign := "+"
	if v < 0 {
		sign = ""
	}
	if math.Abs(v-math.Round(v)) < 1e-6 {
		return fmt.Sprintf("%s%.0f%s", sign, v, unit)
	}
	return fmt.Sprintf("%s%.1f%s", sign, v, unit)
}
