// Package transcriptreview parses archived multi-harness session transcripts
// (Claude Code, Antigravity, Codex, OpenCode), deterministically evaluates
// whether TDD (red-before-green / fail-without-fix) was practiced, and builds
// budgeted, prompt-injection-safe digests and cross-family LLM review prompts
// for Waypoint's adversarial review loop (WP-1936).
//
// It imports the Go standard library and internal/transcript, whose shell
// recognizer finds the files a shell command writes (WP-ADR151 forbids only
// importing internal/core).
package transcriptreview

// Deterministic TDD statuses produced by AnalyzeTDD.
const (
	StatusUnavailable   = "unavailable"
	StatusNoCodeChanges = "no_code_changes"
	StatusVerifiedTDD   = "verified_tdd"
	StatusNoRedPhase    = "no_red_phase"
	StatusNoTestsRun    = "no_tests_run"
)

// Feedback categories aligned with WP-1936.
const (
	CatTDD                 = "tdd"
	CatDeferredWork        = "deferred_work"
	CatUntestedAssumptions = "untested_assumptions"
	CatReasoningGaps       = "reasoning_gaps"
	CatPoorArchitecture    = "poor_architecture"
)

// EventKind categorizes normalized events extracted from any harness transcript.
type EventKind string

const (
	KindEdit      EventKind = "edit"
	KindTestRun   EventKind = "test_run"
	KindCommand   EventKind = "command"
	KindReasoning EventKind = "reasoning"
	KindToolError EventKind = "tool_error"
	// KindOmitted stands where edit/test events were left out of a session
	// too long to keep whole; Text says how many (see maxEditTestEvents).
	KindOmitted EventKind = "omitted"
)

// Event is one normalized chronological event parsed from a raw transcript stream.
type Event struct {
	Seq      int
	AtMS     int64     // Unix ms; 0 when unknown
	Kind     EventKind // edit, test_run, command, reasoning, tool_error, omitted
	File     string    // file path for edits (repo-relative or basename)
	FileKind string    // "code", "test", "docs", "config"
	Command  string    // shell command for test_run/command/tool_error
	Failed   bool      // true when a test run or tool command failed
	// Unsettled marks a test run whose result the transcript never showed
	// (none arrived, or the call gave way in the bounded pending table): its
	// outcome is unknown, so it is neither red nor green.
	Unsettled bool
	Omitted   int    // for KindOmitted: how many edit/test events are left out here
	FailedBy  string // brief reason/marker when Failed is true
	// Output is a failed test run's own output, its head and tail (see
	// runExcerpt): what the reviewer reads to judge why the run failed.
	Output string
	Text   string // reasoning/assistant excerpt or error excerpt
	Source string // harness format ("claude", "antigravity", "codex", "opencode")
}

// ParseOptions scopes streaming transcript parsing to an optional time window.
type ParseOptions struct {
	FromMS     int64 // inclusive Unix ms lower bound (0 = unbounded)
	ToMS       int64 // exclusive Unix ms upper bound (0 = unbounded)
	SourceHint string
}

// TDDAnalysis is the deterministic result of inspecting the chronological
// edit and test-execution timeline in a session transcript.
type TDDAnalysis struct {
	Status         string `json:"status"`
	HasTranscript  bool   `json:"has_transcript"`
	CodeEdits      int    `json:"code_edits"`
	TestEdits      int    `json:"test_edits"`
	TestRuns       int    `json:"test_runs"`
	FailedTestRuns int    `json:"failed_test_runs"`
	PassedTestRuns int    `json:"passed_test_runs"`
	// UnsettledTestRuns counts test runs with no result in the transcript.
	UnsettledTestRuns     int  `json:"unsettled_test_runs,omitempty"`
	RedBeforeGreen        bool `json:"red_before_green"`
	TestEditedBeforeCode  bool `json:"test_edited_before_code"`
	ConsideredFailureMode bool `json:"considered_failure_mode"`
	// OmittedEvents counts the edit/test events of a session too long to keep
	// whole: its start and end are kept, and this many from the middle are not.
	OmittedEvents int      `json:"omitted_events,omitempty"`
	CodeFiles     []string `json:"code_files,omitempty"`
	TestFiles     []string `json:"test_files,omitempty"`
	Timeline      []string `json:"timeline,omitempty"`
	// RedRuns are the failed test runs the deterministic check counts as a
	// red phase (failed after a test edit, with a code edit after), with
	// their output: the clipped timeline never drops them, and the reviewer
	// judges from them whether the tests ran and failed for the behaviour
	// being fixed.
	RedRuns []RedRun `json:"red_runs,omitempty"`
	Summary string   `json:"summary"`
}

// RedRun is one failed test run counted as a red phase.
type RedRun struct {
	Seq      int    `json:"seq"`
	Command  string `json:"command"`
	FailedBy string `json:"failed_by,omitempty"`
	Output   string `json:"output,omitempty"`
}

// Digest holds the structured, sanitized transcript summary passed to a
// separate-model-family reviewer and/or the round's adversarial audit context.
type Digest struct {
	TDD        TDDAnalysis
	EventCount int
	Text       string // full sanitized digest for cross-family transcript review
	AuditText  string // compact sanitized digest for main adversarial audit context
}

// Finding is one issue raised by the cross-family transcript review.
type Finding struct {
	Category           string `json:"category"`
	Title              string `json:"title"`
	Path               string `json:"path"`
	Line               int    `json:"line"`
	Severity           string `json:"severity"`
	Problem            string `json:"problem"`
	Evidence           string `json:"evidence"`
	Confirm            string `json:"confirm"`
	ActionableBySonnet bool   `json:"actionable_by_sonnet,omitempty"`
}

// ReviewResult is the structured JSON response from the cross-family LLM reviewer.
type ReviewResult struct {
	Summary  string    `json:"summary"`
	Findings []Finding `json:"findings"`
}

// IsJudgmentCategory reports whether cat contends with reasoning or judgement
// (WP-1936 bullets 3, 4, 5), which MUST be judged by a separate model family.
func IsJudgmentCategory(cat string) bool {
	switch cat {
	case CatUntestedAssumptions, CatReasoningGaps, CatPoorArchitecture:
		return true
	}
	return false
}
