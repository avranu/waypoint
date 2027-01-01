// Package prfleet implements the local-first, zero-Claude/Gemini-quota PR fleet
// and merge-line assessment adapter for verifyloop (WP-3121, WP-3126).
package prfleet

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/verifyloop"
)

const (
	BucketVerifiedManualMerge  = "verified_manual_merge"
	BucketNudgeVerified        = "nudge_verified"
	BucketNeedsRearchitect     = "needs_rearchitect"
	BucketOverlapSuperseded    = "overlap_superseded"
	BucketBlockedWaiting       = "blocked_waiting"
	BucketStackedWaitingParent = "stacked_waiting_parent"
	BucketHealthyMoving        = "healthy_moving"
	BucketPendingCrossVerify   = "pending_cross_verify"
	BucketEscalated            = "escalated"
)

// AllBuckets lists every bucket used by the pr-fleet adapter.
var AllBuckets = []string{
	verifyloop.BucketPending,
	verifyloop.BucketDeferred,
	verifyloop.BucketClosedExternal,
	BucketVerifiedManualMerge,
	BucketNudgeVerified,
	BucketNeedsRearchitect,
	BucketOverlapSuperseded,
	BucketBlockedWaiting,
	BucketStackedWaitingParent,
	BucketHealthyMoving,
	BucketPendingCrossVerify,
	BucketEscalated,
}

var (
	Stage1Verdicts = []string{
		"manual_merge_candidate",
		"nudge_actionable",
		"needs_architectural_diagnosis",
		"overlap_or_superseded",
		"blocked_waiting_external",
		"healthy_moving",
		"stacked_waiting_parent",
		"unsure_escalate",
	}
	Stage2Verdicts = []string{
		"APPROVE",
		"REJECT_DOWNGRADE",
		"RECLASSIFY_NUDGE",
		"ESCALATE",
	}
	Stage3Verdicts = []string{
		"APPROVE_VERDICT",
		"DOWNGRADE_TO_NUDGE",
		"REJECT_ESCALATE",
	}
	CITiers    = []string{"full_green", "draft_green", "pending", "failed", "none"}
	NudgeKinds = []string{
		"arm_or_undraft",
		"resume_babysit",
		"merge_base",
		"resolve_conflicts",
		"fix_ci",
		"address_reviews",
		"unstick_audit",
		"consolidate_overlap",
		"other",
		"none",
	}
	highImpactStage1Verdicts = map[string]bool{
		"manual_merge_candidate":        true,
		"nudge_actionable":              true,
		"needs_architectural_diagnosis": true,
		"overlap_or_superseded":         true,
	}
)

var (
	validSingleRepoSlugRe = regexp.MustCompile(`^[a-z0-9_.-]+/[a-z0-9_.-]+$`)
	unsafeSlugCharsRe     = regexp.MustCompile(`[^a-z0-9_.-]+`)
)

// StateDirSlug computes the deterministic scope slug for pr-fleet state dirs
// (WP-3123: lives on the adapter instead of generic config).
func StateDirSlug(opts verifyloop.AdapterOpts) string {
	seen := map[string]bool{}
	var repos []string
	for _, r := range opts.Repos {
		s := strings.ToLower(strings.TrimSpace(r))
		if s != "" && !seen[s] {
			seen[s] = true
			repos = append(repos, s)
		}
	}
	slices.Sort(repos)
	if len(repos) == 1 && validSingleRepoSlugRe.MatchString(repos[0]) {
		return strings.ReplaceAll(repos[0], "/", "_")
	}
	if len(repos) > 0 {
		raw, _ := json.Marshal(repos)
		sum := sha256.Sum256(raw)
		h := hex.EncodeToString(sum[:])[:8]
		lead := unsafeSlugCharsRe.ReplaceAllString(repos[0], "_")
		if len(lead) > 32 {
			lead = lead[:32]
		}
		return fmt.Sprintf("%s_n%d_%s", lead, len(repos), h)
	}
	if opts.Project != "" && !opts.AllRepos {
		proj := strings.ToLower(strings.TrimSpace(opts.Project))
		return "project_" + unsafeSlugCharsRe.ReplaceAllString(proj, "_")
	}
	return "all"
}

// MergeAfterRef mirrors Waypoint's pull merge_after entries.
type MergeAfterRef struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	State  string `json:"state"`
}

// PullSummary mirrors one row of GET /api/v1/pulls.
type PullSummary struct {
	ID               int64           `json:"id"`
	Repo             string          `json:"repo"`
	Number           int             `json:"number"`
	Title            string          `json:"title"`
	URL              string          `json:"url"`
	State            string          `json:"state"`
	Armed            bool            `json:"armed"`
	Urgent           bool            `json:"urgent"`
	CIUrgent         bool            `json:"ci_urgent"`
	CI               string          `json:"ci"`
	BaseRef          string          `json:"base_ref"`
	HeadRef          string          `json:"head_ref"`
	HeadSHA          string          `json:"head_sha"`
	OpenedAt         string          `json:"opened_at"`
	LastActivity     string          `json:"last_activity"`
	HoursOpen        float64         `json:"hours_open"`
	Pushes           int             `json:"pushes"`
	ChangesRequested int             `json:"changes_requested"`
	SupersededAt     string          `json:"superseded_at"`
	SupersededBy     []string        `json:"superseded_by"`
	Comments         *PullComments   `json:"comments"`
	Findings         map[string]int  `json:"findings"`
	MergeAfter       []MergeAfterRef `json:"merge_after"`
}

type PullComments struct {
	Bots   int `json:"bots"`
	People int `json:"people"`
}

// PullDetail mirrors GET /api/v1/pulls/{id}.
type PullDetail struct {
	ID               int64           `json:"id"`
	Repo             string          `json:"repo"`
	Number           int             `json:"number"`
	Title            string          `json:"title"`
	URL              string          `json:"url"`
	State            string          `json:"state"`
	WipAuto          bool            `json:"wip_auto"`
	Armed            bool            `json:"armed"`
	Urgent           bool            `json:"urgent"`
	CIUrgent         bool            `json:"ci_urgent"`
	CI               string          `json:"ci"`
	BaseRef          string          `json:"base_ref"`
	HeadRef          string          `json:"head_ref"`
	HeadSHA          string          `json:"head_sha"`
	MergedAt         string          `json:"merged_at"`
	ClosedAt         string          `json:"closed_at"`
	LastActivity     string          `json:"last_activity"`
	HoursOpen        *float64        `json:"hours_open"`
	Pushes           int             `json:"pushes"`
	Additions        int             `json:"additions"`
	Deletions        int             `json:"deletions"`
	ChangedFiles     int             `json:"changed_files"`
	Approvals        []any           `json:"approvals"`
	ChangesRequested int             `json:"changes_requested"`
	SupersededAt     string          `json:"superseded_at"`
	SupersededBy     []string        `json:"superseded_by"`
	MergeAfter       []MergeAfterRef `json:"merge_after"`
	Issues           []PullIssueRef  `json:"issues"`
	Shipping         *PullShipping   `json:"shipping"`
	Churn            *PullChurn      `json:"churn"`
}

type PullIssueRef struct {
	Key    string `json:"key"`
	Status string `json:"status"`
	Title  string `json:"title"`
}

type PullShipping struct {
	Mergeable *bool             `json:"mergeable"`
	Checks    []ShippingCheck   `json:"checks"`
	Findings  []ShippingFinding `json:"findings"`
	Holds     []ShippingHold    `json:"holds"`
	Gate      *ShippingGate     `json:"gate"`
	Readiness *PullReadiness    `json:"readiness"`
}

type ShippingCheck struct {
	Name        string `json:"name"`
	State       string `json:"state"`
	Description string `json:"description"`
	URL         string `json:"url"`
}

type ShippingFinding struct {
	ID       any    `json:"id"`
	State    string `json:"state"`
	Severity string `json:"severity"`
	Path     string `json:"path"`
	Line     int    `json:"line"`
	HeadSHA  string `json:"head_sha"`
	Claim    string `json:"claim"`
}

type ShippingHold struct {
	What  string `json:"what"`
	Until string `json:"until,omitempty"`
}

type ShippingGate struct {
	Enabled bool   `json:"enabled"`
	State   string `json:"state"`
	SHA     string `json:"sha"`
	Open    int    `json:"open"`
	Note    string `json:"note"`
}

type PullReadiness struct {
	Ready   bool     `json:"ready"`
	Reasons []string `json:"reasons"`
	Notes   []string `json:"notes"`
}

type PullTodo struct {
	Conflict bool          `json:"conflict"`
	Checks   []TodoCheck   `json:"checks"`
	Comments []TodoComment `json:"comments"`
	Findings []TodoFinding `json:"findings"`
}

type TodoCheck struct {
	Name        string `json:"name"`
	Check       string `json:"check"`
	State       string `json:"state"`
	Summary     string `json:"summary"`
	Description string `json:"description"`
	Excerpt     string `json:"excerpt"`
	URL         string `json:"url"`
}

type TodoComment struct {
	ID     any    `json:"id"`
	Author string `json:"author"`
	Bot    bool   `json:"bot"`
	Path   string `json:"path"`
	Line   int    `json:"line"`
	Body   string `json:"body"`
}

type TodoFinding struct {
	ID       any    `json:"id"`
	Title    string `json:"title"`
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Severity string `json:"severity"`
	Problem  string `json:"problem"`
}

type PullBabysitEnvelope struct {
	Babysit *PullBabysit `json:"babysit"`
	// Direct fields when endpoint returns object without wrapper.
	Active    bool           `json:"active"`
	State     string         `json:"state"`
	Wait      string         `json:"wait"`
	Round     int            `json:"round"`
	MaxRounds int            `json:"max_rounds"`
	JobID     any            `json:"job_id"`
	Rounds    []BabysitRound `json:"rounds"`
}

type PullBabysit struct {
	Active    bool           `json:"active"`
	State     string         `json:"state"`
	Wait      string         `json:"wait"`
	Round     int            `json:"round"`
	MaxRounds int            `json:"max_rounds"`
	JobID     any            `json:"job_id"`
	Rounds    []BabysitRound `json:"rounds"`
}

type BabysitRound struct {
	N       int    `json:"n"`
	SHA     string `json:"sha"`
	Class   string `json:"class"`
	At      string `json:"at"`
	EndedAt string `json:"ended_at"`
}

type PullOverlap struct {
	ID            int64                `json:"id"`
	LowPRNumber   int                  `json:"low_pr_number"`
	HighPRNumber  int                  `json:"high_pr_number"`
	Status        string               `json:"status"`
	Severity      string               `json:"severity"`
	Action        string               `json:"action"`
	ConflictFiles []string             `json:"conflict_files"`
	Decision      *PullOverlapDecision `json:"decision"`
}

type PullOverlapDecision struct {
	ParentPRNumber int `json:"parent_pr_number"`
}

type PullChurn struct {
	HoldActive bool             `json:"hold_active"`
	Report     *PullChurnReport `json:"report"`
}

type PullChurnReport struct {
	Tripped            bool     `json:"tripped"`
	TotalFindings      int      `json:"total_findings"`
	PushesWithFindings int      `json:"pushes_with_findings"`
	MaxFileRounds      int      `json:"max_file_rounds"`
	Reasons            []string `json:"reasons"`
}

// MergeLineInfo tracks one armed PR's position and wait state on its merge line.
type MergeLineInfo struct {
	Position         int      `json:"position"`
	TotalInLine      int      `json:"totalInLine"`
	IsFrontOfLine    bool     `json:"isFrontOfLine"`
	WaitingBehind    int      `json:"waitingBehind"`
	LineStalled      bool     `json:"lineStalled"`
	Babysit          string   `json:"babysit"`
	Wait             string   `json:"wait"`
	WaitSince        string   `json:"waitSince,omitempty"`
	WaitAgeHours     *float64 `json:"waitAgeHours,omitempty"`
	Queued           bool     `json:"queued"`
	ReadinessReasons []string `json:"-"`
}

// MergeTreeResult is the parsed outcome of `git merge-tree --write-tree --name-only`.
type MergeTreeResult struct {
	Status        string   `json:"status"` // clean | up_to_date | conflict | unknown
	ConflictFiles []string `json:"conflictFiles"`
	Error         string   `json:"error,omitempty"`
}

// GitPREntry captures read-only git plumbing facts for one PR.
type GitPREntry struct {
	Number                     int             `json:"number"`
	DefaultBranch              string          `json:"defaultBranch"`
	OriginDefaultSHA           string          `json:"originDefaultSha"`
	BaseRef                    string          `json:"baseRef"`
	HeadRef                    string          `json:"headRef"`
	ExpectedHeadSHA            string          `json:"expectedHeadSha"`
	RefAvailable               bool            `json:"refAvailable"`
	ResolvedSHA                string          `json:"resolvedSha"`
	RefMatchesHeadSHA          bool            `json:"refMatchesHeadSha"`
	AheadDefault               *int            `json:"aheadDefault"`
	BehindDefault              *int            `json:"behindDefault"`
	AheadBase                  *int            `json:"aheadBase"`
	BehindBase                 *int            `json:"behindBase"`
	MergeDefault               MergeTreeResult `json:"mergeDefault"`
	MergeBase                  MergeTreeResult `json:"mergeBase"`
	ChangedFiles               []string        `json:"changedFiles"`
	ChangedFilesTotal          int             `json:"changedFilesTotal"`
	NonLockChangedFiles        []string        `json:"-"`
	EmptyDiffVsDefault         bool            `json:"emptyDiffVsDefault"`
	AllCommitsAlreadyOnDefault bool            `json:"allCommitsAlreadyOnDefault"`
	GitAncestryParents         []int           `json:"gitAncestryParents"`
}

// PairwiseOverlap records shared files and pairwise merge-tree result for two non-stacked PRs.
type PairwiseOverlap struct {
	Low           int      `json:"low"`
	High          int      `json:"high"`
	SharedFiles   []string `json:"sharedFiles"`
	SharedCount   int      `json:"sharedCount"`
	MergeStatus   string   `json:"mergeStatus"` // clean | conflict | unchecked | unknown
	ConflictFiles []string `json:"conflictFiles"`
}

// RepoGitPlumbing holds per-repo git plumbing results across all open PRs.
type RepoGitPlumbing struct {
	RepoPath         string             `json:"repoPath"`
	Available        bool               `json:"available"`
	DefaultBranch    string             `json:"defaultBranch"`
	OriginDefaultSHA string             `json:"originDefaultSha"`
	GitFetched       bool               `json:"gitFetched"`
	GitFetchError    string             `json:"gitFetchError"`
	ByPRNumber       map[int]GitPREntry `json:"byPrNumber"`
	PairwiseOverlaps []PairwiseOverlap  `json:"pairwiseOverlaps"`
}

// StackInfo holds computed stacking DAG info for one PR.
type StackInfo struct {
	DefaultBranch      string   `json:"defaultBranch"`
	BaseRef            string   `json:"baseRef"`
	BaseIsDefault      bool     `json:"baseIsDefault"`
	BaseParent         *int     `json:"baseParent"`
	MergesAfterParents []int    `json:"mergesAfterParents"`
	GitAncestryParents []int    `json:"gitAncestryParents"`
	AllParents         []int    `json:"allParents"`
	ExternalParents    []string `json:"externalParents,omitempty"`
	BlocksPRs          []int    `json:"blocksPRs"`
	StackDepth         int      `json:"stackDepth"`
	IsStacked          bool     `json:"isStacked"`
}

// OverlapCluster groups transitively overlapping PRs within one repo.
type OverlapCluster struct {
	PRs                []int             `json:"prs"`
	SharedFiles        []string          `json:"sharedFiles"`
	PairCount          int               `json:"pairCount"`
	ConflictPairCount  int               `json:"conflictPairCount"`
	UncheckedPairCount int               `json:"uncheckedPairCount"`
	Pairs              []PairwiseOverlap `json:"pairs"`
}

// CheckClassification summarizes CI tier and check lists.
type CheckClassification struct {
	CITier          string          `json:"ciTier"`
	SummaryCI       string          `json:"summaryCi"`
	IsDraft         bool            `json:"isDraft"`
	TotalChecks     int             `json:"totalChecks"`
	PassedCount     int             `json:"passedCount"`
	SkippedCount    int             `json:"skippedCount"`
	FailedCount     int             `json:"failedCount"`
	PendingCount    int             `json:"pendingCount"`
	FullTierSkipped bool            `json:"fullTierSkipped"`
	FailedChecks    []CheckItemView `json:"failedChecks"`
	PendingChecks   []CheckItemView `json:"pendingChecks"`
	SkippedChecks   []CheckItemView `json:"skippedChecks"`
	PassedChecks    []string        `json:"passedChecks"`
}

type CheckItemView struct {
	Name        string `json:"name"`
	State       string `json:"state"`
	Description string `json:"description"`
	URL         string `json:"url,omitempty"`
}

// OpenItemsClassification separates actionable comments and current-head vs stale findings.
type OpenItemsClassification struct {
	TodoCommentsCount             int               `json:"todoCommentsCount"`
	TodoComments                  []TodoCommentView `json:"todoComments"`
	TodoFindingsCount             int               `json:"todoFindingsCount"`
	TodoFindings                  []TodoFindingView `json:"todoFindings"`
	CurrentHeadOpenFindingsCount  int               `json:"currentHeadOpenFindingsCount"`
	CurrentHeadOpenFindings       []OpenFindingView `json:"currentHeadOpenFindings"`
	StalePreHeadOpenFindingsCount int               `json:"stalePreHeadOpenFindingsCount"`
	StalePreHeadOpenFindings      []OpenFindingView `json:"stalePreHeadOpenFindings"`
	BlockingOpenFindingsCount     int               `json:"blockingOpenFindingsCount"`
}

type TodoCommentView struct {
	ID      string `json:"id"`
	Author  string `json:"author"`
	Bot     bool   `json:"bot"`
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Excerpt string `json:"excerpt"`
}

type TodoFindingView struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Severity string `json:"severity"`
	Problem  string `json:"problem"`
}

type OpenFindingView struct {
	ID       string `json:"id"`
	Severity string `json:"severity"`
	Path     string `json:"path"`
	Line     int    `json:"line"`
	HeadSHA  string `json:"headSha"`
	Claim    string `json:"claim"`
}

// ManualMergeEligibility is the deterministic fail-closed hard-gate verdict.
type ManualMergeEligibility struct {
	Eligible      bool     `json:"eligible"`
	CITier        string   `json:"ciTier"`
	HardBlockers  []string `json:"hardBlockers"`
	Cautions      []string `json:"cautions"`
	ImpactScore   int      `json:"impactScore"`
	ImpactSignals []string `json:"impactSignals"`
}

// FleetSnapshot is persisted to fleet-snapshot.json during Stage 0 listItems.
type FleetSnapshot struct {
	CollectedAt           string                      `json:"collectedAt"`
	Scope                 map[string]any              `json:"scope"`
	OpenPullCount         int                         `json:"openPullCount"`
	CIDoctor              *CIDoctorSnap               `json:"ciDoctor"`
	MergeLines            []MergeLineSnap             `json:"mergeLines"`
	RunnerPool            *RunnerPoolSnap             `json:"runnerPool"`
	BabysitRounds         *BabysitRoundsSnap          `json:"babysitRounds"`
	QuotaGuard            *QuotaGuardSnap             `json:"quotaGuard"`
	ServerStatus          *ServerStatusSnap           `json:"serverStatus"`
	OverlapClustersByRepo map[string][]OverlapCluster `json:"overlapClustersByRepo"`
}

type CIDoctorSnap struct {
	Verdict    string             `json:"verdict,omitempty"`
	Bottleneck map[string]any     `json:"bottleneck,omitempty"`
	UrgentLane any                `json:"urgentLane,omitempty"`
	Warnings   []CIDoctorWarnSnap `json:"warnings"`
}

type CIDoctorWarnSnap struct {
	Level   string `json:"level"`
	Summary string `json:"summary"`
	Detail  string `json:"detail"`
	Next    string `json:"next"`
}

type MergeLineSnap struct {
	Repo        string `json:"repo"`
	Base        string `json:"base"`
	ArmedCount  int    `json:"armedCount"`
	FrontNumber *int   `json:"frontNumber"`
	FrontState  string `json:"frontState"`
	FrontWait   string `json:"frontWait"`
	Stalled     bool   `json:"stalled"`
	Merges6h    *int   `json:"merges6h"`
	Merges24h   *int   `json:"merges24h"`
	Merges7d    *int   `json:"merges7d"`
}

type RunnerPoolSnap struct {
	Busy     int            `json:"busy"`
	Capacity int            `json:"capacity"`
	Queued   int            `json:"queued"`
	Blocked  int            `json:"blocked"`
	Hosts    []HostPoolSnap `json:"hosts"`
}

type HostPoolSnap struct {
	Name       string   `json:"name"`
	Running    int      `json:"running"`
	Capacity   int      `json:"capacity"`
	Load1      any      `json:"load1"`
	DiskFreeGB *int64   `json:"diskFreeGb"`
	Health     string   `json:"health"`
	Labels     []string `json:"labels"`
}

type BabysitRoundsSnap struct {
	Days          int `json:"days"`
	Classed       int `json:"classed"`
	Merged        int `json:"merged"`
	NothingPushed int `json:"nothingPushed"`
	Repeat        int `json:"repeat"`
	Caused        int `json:"caused"`
	CIOrConflict  int `json:"ciOrConflict"`
	New           int `json:"new"`
}

type QuotaGuardSnap struct {
	HoldActive  bool     `json:"holdActive"`
	HoldRule    string   `json:"holdRule"`
	HoldReason  string   `json:"holdReason"`
	WeekPercent *float64 `json:"weekPercent"`
	WeekEven    *float64 `json:"weekEven"`
	ResetsAt    string   `json:"resetsAt,omitempty"`
	Breach      bool     `json:"breach"`
}

type ServerStatusSnap struct {
	Version           string           `json:"version,omitempty"`
	StalledCollectors []map[string]any `json:"stalledCollectors"`
	Problems          []any            `json:"problems"`
}
