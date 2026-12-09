package transcriptreview

import (
	"fmt"
	"slices"
	"strings"
)

const (
	maxTimelineEntries = 40
	// timelineHead entries of a long timeline are kept from its start; the
	// rest of maxTimelineEntries come from its end, where the green phase is.
	timelineHead = 15
)

// failureModeCues indicate the agent explicitly reasoned about verifying that a
// test fails before/without the fix (WP-1936's "what would make this fail" and
// "does it fail" signal).
var failureModeCues = []string{
	"fail without",
	"fails without",
	"failing without",
	"without the fix",
	"before the fix",
	"what would make this fail",
	"what would make it fail",
	"does it fail",
	"verify it fails",
	"verify that it fails",
	"confirm it fails",
	"confirm that it fails",
	"failing test first",
	"write a failing test",
	"red phase",
	"red-before-green",
	"red before green",
	"reproduce the bug",
	"reproduce the failure",
	"fails before",
}

// AnalyzeTDD deterministically evaluates a normalized transcript event stream
// to determine whether TDD (red-before-green / fail-without-fix) was employed.
//
// A valid red-before-green cycle requires:
//  1. A failing test run followed by a production code edit and then a passing
//     test run (proving the code change turned a red test green — not an
//     unrelated pre-edit failure or a test-only syntax error), AND
//  2. At least one passing test run AFTER the final production code edit.
func AnalyzeTDD(events []Event) TDDAnalysis {
	if len(events) == 0 {
		return TDDAnalysis{
			Status:        StatusUnavailable,
			HasTranscript: false,
			Summary:       "No archived session transcript events available.",
		}
	}

	out := TDDAnalysis{
		HasTranscript: true,
	}

	firstCodeEdit := -1
	lastCodeEdit := -1
	firstTestEdit := -1
	lastPass := -1
	seenFail := false
	seenCodeEditAfterFail := false
	seenGreenAfterCodeFix := false
	var timeline []string

	for i, ev := range events {
		switch ev.Kind {
		case KindOmitted:
			out.OmittedEvents += ev.Omitted
			timeline = append(timeline, fmt.Sprintf("[%d] … %d event(s) omitted from the middle of the session", ev.Seq, ev.Omitted))
		case KindReasoning:
			if !out.ConsideredFailureMode && mentionsFailureMode(ev.Text) {
				out.ConsideredFailureMode = true
			}
		case KindEdit:
			if ev.Failed {
				continue
			}
			switch ev.FileKind {
			case "code":
				out.CodeEdits++
				if firstCodeEdit < 0 {
					firstCodeEdit = i
				}
				lastCodeEdit = i
				if seenFail {
					seenCodeEditAfterFail = true
				}
				if ev.File != "" && !strings.HasPrefix(ev.File, "<shell:") && !slices.Contains(out.CodeFiles, ev.File) {
					out.CodeFiles = append(out.CodeFiles, ev.File)
				}
				timeline = append(timeline, fmt.Sprintf("[%d] Edit %s (code)", ev.Seq, ev.File))
			case "test":
				out.TestEdits++
				if firstTestEdit < 0 {
					firstTestEdit = i
				}
				if ev.File != "" && !slices.Contains(out.TestFiles, ev.File) {
					out.TestFiles = append(out.TestFiles, ev.File)
				}
				timeline = append(timeline, fmt.Sprintf("[%d] Edit %s (test)", ev.Seq, ev.File))
			}
		case KindTestRun:
			out.TestRuns++
			if ev.Unsettled {
				// No result in the transcript: neither red nor green.
				out.UnsettledTestRuns++
				timeline = append(timeline, fmt.Sprintf("[%d] Test: %s -> no result", ev.Seq, ev.Command))
				continue
			}
			if ev.Failed {
				out.FailedTestRuns++
				// Only count a failing test run as a red phase once a test file
				// has been edited and the failure is not a test-file syntax error
				// (audit 3780.7, 3780.10, 3780.21).
				if firstTestEdit >= 0 && !isTestSyntaxError(ev.FailedBy) {
					seenFail = true
				}
				detail := "FAIL"
				if ev.FailedBy != "" {
					detail += " (" + ev.FailedBy + ")"
				}
				timeline = append(timeline, fmt.Sprintf("[%d] Test: %s -> %s", ev.Seq, ev.Command, detail))
			} else {
				out.PassedTestRuns++
				lastPass = i
				if seenCodeEditAfterFail {
					seenGreenAfterCodeFix = true
				}
				timeline = append(timeline, fmt.Sprintf("[%d] Test: %s -> PASS", ev.Seq, ev.Command))
			}
		}
	}

	out.Timeline = clipTimeline(timeline)
	out.TestEditedBeforeCode = firstTestEdit >= 0 && (firstCodeEdit < 0 || firstTestEdit < firstCodeEdit)
	passedAfterFinalEdit := lastPass > lastCodeEdit
	out.RedBeforeGreen = seenGreenAfterCodeFix && passedAfterFinalEdit

	switch {
	case out.CodeEdits == 0 && out.OmittedEvents == 0:
		out.Status = StatusNoCodeChanges
		out.Summary = "No production code edits observed in the session transcript."
	case out.RedBeforeGreen:
		out.Status = StatusVerifiedTDD
		out.Summary = fmt.Sprintf("Observed red-before-green TDD (%d failing test run(s) before %d passing run(s); %d code edit(s), %d test edit(s)).",
			out.FailedTestRuns, out.PassedTestRuns, out.CodeEdits, out.TestEdits)
	case out.OmittedEvents > 0:
		// The parser kept the session's start and end but dropped its middle
		// (PR #756, c9417); a red phase may be in what was dropped, so the
		// absence of one proves nothing.
		out.Status = StatusUnavailable
		out.Summary = fmt.Sprintf("No red-before-green cycle in the parsed events, but %d event(s) were omitted from the middle of a long session, so TDD can't be judged.",
			out.OmittedEvents)
	case out.UnsettledTestRuns > 0:
		// A run the transcript holds no result for may have been the red or
		// the green phase, so the absence of a cycle proves nothing.
		out.Status = StatusUnavailable
		out.Summary = fmt.Sprintf("No red-before-green cycle in the parsed events, but %d test run(s) have no result in the transcript, so TDD can't be judged.",
			out.UnsettledTestRuns)
	case out.TestRuns == 0:
		out.Status = StatusNoTestsRun
		out.Summary = fmt.Sprintf("Production code was edited (%d edit(s) across %d file(s)) with no test command execution observed in the session transcript.",
			out.CodeEdits, len(out.CodeFiles))
	case !passedAfterFinalEdit:
		out.Status = StatusNoRedPhase
		out.Summary = fmt.Sprintf("Production code was edited (%d edit(s)) after the last passing test run; no post-edit green verification after a red phase was observed.",
			out.CodeEdits)
	default:
		out.Status = StatusNoRedPhase
		out.Summary = fmt.Sprintf("Production code was edited (%d edit(s)) and tests ran (%d run(s), %d passed, %d failed), but no red-before-green cycle (failing test -> code fix -> passing test) was observed.",
			out.CodeEdits, out.TestRuns, out.PassedTestRuns, out.FailedTestRuns)
	}
	return out
}

// clipTimeline keeps a long timeline's first timelineHead entries and its
// last ones, up to maxTimelineEntries with a line saying how many were cut,
// so the end of a session, where its green phase is, stays visible.
func clipTimeline(lines []string) []string {
	if len(lines) <= maxTimelineEntries {
		return lines
	}
	tail := maxTimelineEntries - timelineHead - 1
	cut := len(lines) - timelineHead - tail
	out := make([]string, 0, maxTimelineEntries)
	out = append(out, lines[:timelineHead]...)
	out = append(out, fmt.Sprintf("… %d timeline entries not shown …", cut))
	return append(out, lines[len(lines)-tail:]...)
}

func mentionsFailureMode(text string) bool {
	low := strings.ToLower(text)
	for _, cue := range failureModeCues {
		if strings.Contains(low, cue) {
			return true
		}
	}
	return false
}

// isTestSyntaxError detects syntax/parse errors in test files (e.g. Go
// `*_test.go:12: syntax error:` or JS/Python `SyntaxError` in a test file)
// while allowing legitimate red-phase compile failures such as calling a not-
// yet-implemented production symbol (`undefined: Foo`).
func isTestSyntaxError(failedBy string) bool {
	low := strings.ToLower(failedBy)
	if low == "" {
		return false
	}
	hasSyntax := strings.Contains(low, "syntax error") ||
		strings.Contains(low, "syntaxerror") ||
		strings.Contains(low, "unexpected token") ||
		strings.Contains(low, "expected ';'") ||
		strings.Contains(low, "expected ')'") ||
		strings.Contains(low, "expected '}'")
	if !hasSyntax {
		return false
	}
	return strings.Contains(low, "_test.go") ||
		strings.Contains(low, ".test.") ||
		strings.Contains(low, ".spec.") ||
		strings.Contains(low, "test_") ||
		!strings.Contains(low, ".go")
}
