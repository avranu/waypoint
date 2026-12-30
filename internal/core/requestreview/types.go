// Package requestreview holds the domain types, eligibility rules, adversarial
// review prompt/schema, answer normalization, and persistence for asynchronous
// adversarial reviews of pending human requests (WP-2499).
// It imports only internal/core/kernel and the Go standard library (WP-ADR151).
package requestreview

import (
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

// Review lifecycle statuses persisted in request_reviews.status.
const (
	StatusPending = "pending"
	StatusRunning = "running"
	StatusDone    = "done"
	StatusSkipped = "skipped"
	StatusError   = "error"
)

// Review verdicts persisted in request_reviews.verdict when Status == StatusDone.
const (
	VerdictAppropriate = "appropriate"
	VerdictConcerns    = "concerns"
	VerdictMisdirected = "misdirected"
)

// Finding severities, ordered highest first.
const (
	SeverityHigh   = "high"
	SeverityMedium = "medium"
	SeverityLow    = "low"
)

// Finding categories describing why an objection was raised.
const (
	CategoryRootCause    = "root_cause"
	CategoryCalibration  = "calibration"
	CategoryTarget       = "target"
	CategoryRisk         = "risk"
	CategoryAlternative  = "alternative"
	CategoryCompleteness = "completeness"
)

// Finding is one structured adversarial objection or observation on a request.
type Finding struct {
	Severity string `json:"severity"` // high, medium, low
	Category string `json:"category"` // root_cause, calibration, target, risk, alternative, completeness
	Title    string `json:"title"`
	Detail   string `json:"detail"`
}

// Review is the persisted adversarial review of a human request, exposed on
// core.Request as adversarial_review.
type Review struct {
	Status               string     `json:"status"`
	Verdict              string     `json:"verdict,omitempty"`
	Summary              string     `json:"summary,omitempty"`
	Findings             []Finding  `json:"findings,omitempty"`
	SuggestedAlternative string     `json:"suggested_alternative,omitempty"`
	Model                string     `json:"model,omitempty"`
	SameFamily           bool       `json:"same_family,omitempty"`
	Truncated            bool       `json:"truncated,omitempty"`
	Error                string     `json:"error,omitempty"`
	Attempts             int        `json:"attempts,omitempty"`
	CreatedAt            time.Time  `json:"created_at"`
	StartedAt            *time.Time `json:"started_at,omitempty"`
	FinishedAt           *time.Time `json:"finished_at,omitempty"`
	UpdatedAt            time.Time  `json:"updated_at"`
}

// IsFlaggedVerdict reports whether a completed adversarial review verdict
// carries actionable objections that hold the request out of the primary human
// inbox until revised or explicitly overridden (WP-2857).
func IsFlaggedVerdict(verdict string) bool {
	return verdict == VerdictConcerns || verdict == VerdictMisdirected
}

// HasAssessment reports whether the review carries a persisted verdict from a
// completed run (including while a later force re-run is pending, running,
// errored, or skipped).
func (r *Review) HasAssessment() bool {
	return r != nil && strings.TrimSpace(r.Verdict) != ""
}

// IsFlagged reports whether the review carries a persisted concerns or
// misdirected verdict.
func (r *Review) IsFlagged() bool {
	return r != nil && IsFlaggedVerdict(strings.TrimSpace(r.Verdict))
}

// Input is the full read-only snapshot of a pending human request handed to
// the adversarial reviewer.
type Input struct {
	RequestID   int64
	Ref         string
	Kind        string
	Title       string
	Body        string
	Agent       string
	FilingModel string
	ProjectKey  string

	Machine      string
	Repo         string
	Branch       string
	Cwd          string
	SessionTitle string

	// InspectedRepo / InspectedRef record the verified forge repository and ref
	// that read-only repo tools are pinned to (if any). InspectedBranch is the
	// candidate branch requested for InspectedRepo, and BranchFallback is true
	// when that branch was not found on the forge so tools fell back to
	// InspectedRef (e.g. default branch; WP-2857).
	InspectedRepo   string
	InspectedRef    string
	InspectedBranch string
	BranchFallback  bool

	IssueKey         string
	IssueTitle       string
	IssueStatus      string
	IssueDescription string
	IssueComments    []IssueComment

	// ReferencedIssues are additional Waypoint issues mentioned by key in the
	// request text or branch (distinct from the primary linked IssueKey; WP-2857).
	ReferencedIssues []ReferencedIssue
	// PullRequests are Waypoint-tracked PRs linked to the request (babysit park,
	// linked/mentioned issues, session branch, or explicit owner/repo#N refs).
	PullRequests []PullRequestContext

	Message           string
	Files             []FileChange
	Cells             []CommandCell
	Tool              *ToolInput
	Rules             []RuleOption
	RuleRepo          string
	Questions         []QuestionInput
	Watches           []string
	Refusals          []RefusalInput
	WorkspaceProjects []WorkspaceProject
}

// WorkspaceProject summarizes another active Waypoint project (and its
// attached repos and non-ephemeral environments) visible to the request's
// recipient, giving the adversarial reviewer cross-project awareness of
// existing services and infrastructure (WP-2864).
type WorkspaceProject struct {
	Key          string
	Name         string
	Description  string
	Repos        []string
	Environments []string
}

// IssueComment is a compact excerpt of a comment on the request's linked issue.
type IssueComment struct {
	Author string
	Body   string
}

// ReferencedIssue is a Waypoint issue mentioned in the request text or branch
// that gives the adversarial reviewer tracker-side context (WP-2857).
type ReferencedIssue struct {
	Key         string
	Title       string
	Status      string
	Description string
	Comments    []IssueComment
}

// PullRequestContext summarizes a Waypoint-tracked pull request related to the
// request (WP-2857).
type PullRequestContext struct {
	Repo    string
	Number  int
	Title   string
	State   string
	HeadRef string
	BaseRef string
	URL     string
}

// FileChange is one file in a change request.
type FileChange struct {
	Path      string
	New       bool
	Delete    bool
	Additions int
	Deletions int
	Diff      string
}

// CommandCell is one command in a command or action request.
type CommandCell struct {
	N         int
	Command   string
	Dir       string
	RunsIn    string
	CantRunIn string
	Machine   string
}

// ToolInput is the tool call in a permission request.
type ToolInput struct {
	Name   string
	Input  string
	Reason string
}

// RuleOption is a candidate allow rule for a permission request.
type RuleOption struct {
	Rule   string
	Covers string
}

// QuestionInput is one question and its choices in a question request.
type QuestionInput struct {
	Question string
	Choices  []ChoiceInput
}

// ChoiceInput is one choice of a question request.
type ChoiceInput struct {
	Label       string
	Description string
}

// RefusalInput summarizes a prior tool refusal in the same session.
type RefusalInput struct {
	Tool    string
	Command string
	Reason  string
	Repeats int
}

// Eligible reports whether a human request warrants an asynchronous adversarial
// review. Actionable kinds (change, command, action, permission) are always
// eligible; questions are eligible when substantive rather than trivial one-line
// prompts lacking body, context, or detailed options.
func Eligible(in Input) (bool, string) {
	switch in.Kind {
	case "change", "command", "action", "permission":
		return true, ""
	case "question":
		if isSubstantiveQuestion(in) {
			return true, ""
		}
		return false, "brief question without technical proposal"
	default:
		return false, "unsupported request kind"
	}
}

func isSubstantiveQuestion(in Input) bool {
	if len(strings.TrimSpace(in.Body)) >= 40 {
		return true
	}
	if strings.TrimSpace(in.IssueKey) != "" {
		return true
	}
	if len(in.Questions) > 1 {
		return true
	}
	for _, q := range in.Questions {
		if len(strings.TrimSpace(q.Question)) >= 80 {
			return true
		}
		for _, c := range q.Choices {
			if len(strings.TrimSpace(c.Description)) >= 20 {
				return true
			}
		}
	}
	return len(strings.TrimSpace(in.Title)) >= 80
}

// Answer is the structured JSON response decoded from the reviewing model.
type Answer struct {
	Verdict              string    `json:"verdict"`
	Summary              string    `json:"summary"`
	Findings             []Finding `json:"findings"`
	SuggestedAlternative string    `json:"suggested_alternative"`
}

const (
	maxFindings     = 6
	maxSummaryRunes = 800
	maxAltRunes     = 800
	maxTitleRunes   = 160
	maxDetailRunes  = 600
)

var (
	validVerdicts   = []string{VerdictAppropriate, VerdictConcerns, VerdictMisdirected}
	validSeverities = []string{SeverityHigh, SeverityMedium, SeverityLow}
	validCategories = []string{
		CategoryRootCause, CategoryCalibration, CategoryTarget,
		CategoryRisk, CategoryAlternative, CategoryCompleteness,
	}
)

// Normalize validates, trims, bounds, and sorts a raw model Answer into a
// persisted Review payload. It returns an error when the model produced neither
// a recognized verdict nor a usable summary.
func Normalize(ans Answer, model string) (*Review, error) {
	verdict := strings.ToLower(strings.TrimSpace(ans.Verdict))
	if !slices.Contains(validVerdicts, verdict) {
		return nil, kernel.Invalid("unrecognized adversarial review verdict %q", ans.Verdict)
	}
	summary := strings.TrimSpace(ans.Summary)
	if summary == "" {
		return nil, kernel.Invalid("adversarial review summary is empty")
	}
	summary = kernel.ClipRunes(summary, maxSummaryRunes)
	alt := kernel.ClipRunes(strings.TrimSpace(ans.SuggestedAlternative), maxAltRunes)

	seen := map[string]bool{}
	findings := make([]Finding, 0, min(len(ans.Findings), maxFindings))
	for _, raw := range ans.Findings {
		title := kernel.ClipRunes(strings.TrimSpace(raw.Title), maxTitleRunes)
		detail := kernel.ClipRunes(strings.TrimSpace(raw.Detail), maxDetailRunes)
		if title == "" && detail == "" {
			continue
		}
		if title == "" {
			title = kernel.Excerpt(detail, 80)
		}
		sev := strings.ToLower(strings.TrimSpace(raw.Severity))
		if !slices.Contains(validSeverities, sev) {
			sev = SeverityMedium
		}
		cat := strings.ToLower(strings.TrimSpace(raw.Category))
		if !slices.Contains(validCategories, cat) {
			cat = CategoryRisk
		}
		key := strings.ToLower(title)
		if seen[key] {
			continue
		}
		seen[key] = true
		findings = append(findings, Finding{
			Severity: sev,
			Category: cat,
			Title:    title,
			Detail:   detail,
		})
	}
	slices.SortStableFunc(findings, func(a, b Finding) int {
		return severityRank(a.Severity) - severityRank(b.Severity)
	})
	if len(findings) > maxFindings {
		findings = findings[:maxFindings]
	}

	// Consistency guard: an "appropriate" verdict with a high-severity finding
	// is contradictory; escalate to "concerns" so the human sees the objection.
	if verdict == VerdictAppropriate && slices.ContainsFunc(findings, func(f Finding) bool { return f.Severity == SeverityHigh }) {
		verdict = VerdictConcerns
	}

	return &Review{
		Status:               StatusDone,
		Verdict:              verdict,
		Summary:              summary,
		Findings:             findings,
		SuggestedAlternative: alt,
		Model:                strings.TrimSpace(model),
	}, nil
}

func severityRank(sev string) int {
	switch sev {
	case SeverityHigh:
		return 0
	case SeverityMedium:
		return 1
	default:
		return 2
	}
}
