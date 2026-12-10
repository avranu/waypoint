package transcriptreview

import (
	"fmt"
	"strings"
	"unicode"
)

const (
	DefaultReviewDigestMaxBytes = 24000
	DefaultAuditDigestMaxBytes  = 9000
)

// signalCues prioritize assistant reasoning turns that surface assumptions,
// deferrals, architectural trade-offs, workarounds, or TDD reasoning.
var signalCues = []string{
	"assume", "assuming", "assumption", "probably", "presumably", "should be fine",
	"defer", "deferred", "later", "follow-up", "follow up", "followup", "todo", "fixme", "skip", "out of scope", "sonnet",
	"workaround", "work around", "hack", "existing pattern", "existing code", "leave as is", "keep existing", "copy the", "mirror the", "tech debt", "poor", "messy",
	"fail without", "without the fix", "does it fail", "what would make", "red phase", "tdd", "untested", "didn't test", "not tested",
	"trade-off", "tradeoff", "instead of", "decided to", "architecture", "design",
}

// BuildDigest constructs a budgeted, prompt-injection-safe summary of the
// session transcript for the dedicated cross-family transcript reviewer.
func BuildDigest(events []Event, tdd TDDAnalysis, maxBytes int) Digest {
	if maxBytes <= 0 {
		maxBytes = DefaultReviewDigestMaxBytes
	}
	if len(events) == 0 {
		return Digest{TDD: tdd}
	}

	full := renderDigest(events, tdd, maxBytes)
	auditMax := min(maxBytes, DefaultAuditDigestMaxBytes)
	auditText := full
	if len(auditText) > auditMax {
		auditText = renderDigest(events, tdd, auditMax)
	}
	return Digest{
		TDD:        tdd,
		EventCount: len(events),
		Text:       full,
		AuditText:  auditText,
	}
}

// renderDigest reserves explicit byte budgets for (a) TDD summary/timeline,
// (b) opening & closing reasoning turns, and (c) recent command errors, then
// fills the remaining middle budget with cue-matched reasoning turns so final
// wrap-up deferrals and command errors are never starved by middle turns.
func renderDigest(events []Event, tdd TDDAnalysis, maxBytes int) string {
	// 1. Header + timeline section.
	var headSec strings.Builder
	fmt.Fprintf(&headSec, "TDD status: %s\nSummary: %s\nCounts: code_edits=%d, test_edits=%d, test_runs=%d (failed=%d, passed=%d, no_result=%d), test_edited_before_code=%t, red_before_green=%t, considered_failure_mode=%t\n",
		tdd.Status, sanitizeText(tdd.Summary),
		tdd.CodeEdits, tdd.TestEdits, tdd.TestRuns, tdd.FailedTestRuns, tdd.PassedTestRuns, tdd.UnsettledTestRuns,
		tdd.TestEditedBeforeCode, tdd.RedBeforeGreen, tdd.ConsideredFailureMode)
	if len(tdd.Timeline) > 0 {
		headSec.WriteString("\nEdit & test timeline:\n")
		for _, item := range tdd.Timeline {
			headSec.WriteString("- " + sanitizeText(item) + "\n")
		}
	}

	var reasoning []Event
	var errorsList []Event
	for _, ev := range events {
		switch ev.Kind {
		case KindReasoning:
			if strings.TrimSpace(ev.Text) != "" {
				reasoning = append(reasoning, ev)
			}
		case KindToolError:
			errorsList = append(errorsList, ev)
		}
	}

	// 2. Command errors: the latest 8, in order.
	var errLines []string
	for _, ev := range errorsList[max(len(errorsList)-8, 0):] {
		errLines = append(errLines, fmt.Sprintf("- [%d] %s -> %s\n", ev.Seq, sanitizeText(ev.Command), sanitizeText(firstNonEmpty(ev.FailedBy, ev.Text))))
	}

	// 3. Split reasoning into opening (first 3), closing (last 3), and cue-matched middle.
	var openLines, midLines, closeLines []string
	formatTurn := func(ev Event) string {
		return fmt.Sprintf("- [%d] %s\n", ev.Seq, sanitizeText(clipRunes(ev.Text, 900)))
	}
	if len(reasoning) <= 6 {
		for _, ev := range reasoning {
			openLines = append(openLines, formatTurn(ev))
		}
	} else {
		for i := 0; i < 3; i++ {
			openLines = append(openLines, formatTurn(reasoning[i]))
		}
		for i := 3; i < len(reasoning)-3; i++ {
			if hasSignalCue(reasoning[i].Text) {
				midLines = append(midLines, formatTurn(reasoning[i]))
			}
		}
		for i := len(reasoning) - 3; i < len(reasoning); i++ {
			closeLines = append(closeLines, formatTurn(reasoning[i]))
		}
	}

	// Assemble with explicit reservation so closing turns and errors always fit.
	headStr := headSec.String()
	const reasonHeader = "\nAgent reasoning, decisions, assumptions & deferrals:\n"

	if len(headStr) >= maxBytes {
		return clipBytesUTF8(headStr, maxBytes-3) + "..."
	}
	rem := maxBytes - len(headStr)

	// The red runs take up to 30% of what is left (min 900B), ahead of the
	// rest: they are what the reviewer judges the red phase from.
	redStr := redRunsSection(tdd.RedRuns, min(max(rem*3/10, 900), rem))
	rem -= len(redStr)

	// Errors take at most 20% of what is left (min 600B), the newest kept.
	errStr := ""
	if len(errLines) > 0 {
		const errHeader = "\nNon-test command errors observed:\n"
		budget := min(max(rem/5, 600), rem) - len(errHeader)
		kept := 0
		for i := len(errLines) - 1; i >= 0 && len(errLines[i]) <= budget; i-- {
			budget -= len(errLines[i])
			kept++
		}
		if kept == 0 && budget > 4 {
			// One error longer than the budget: its start says what failed.
			errLines, kept = []string{clipBytesUTF8(errLines[len(errLines)-1], budget-4) + "...\n"}, 1
		}
		if kept > 0 {
			errStr = errHeader + strings.Join(errLines[len(errLines)-kept:], "")
		}
	}
	reasonBudget := rem - len(errStr)

	var reasonSec strings.Builder
	if len(openLines)+len(midLines)+len(closeLines) > 0 && reasonBudget > len(reasonHeader)+20 {
		reasonSec.WriteString(reasonHeader)
		reasonBudget -= len(reasonHeader)

		// Reserve space for closing turns first (up to 40% of reasoning budget).
		var keptClose []string
		closeUsed := 0
		closeCap := max(reasonBudget*2/5, 400)
		for i := len(closeLines) - 1; i >= 0; i-- {
			l := closeLines[i]
			if closeUsed+len(l) <= closeCap && closeUsed+len(l) <= reasonBudget {
				keptClose = append([]string{l}, keptClose...)
				closeUsed += len(l)
			}
		}
		avail := reasonBudget - closeUsed

		// Add opening turns.
		for _, l := range openLines {
			if len(l) <= avail {
				reasonSec.WriteString(l)
				avail -= len(l)
			}
		}
		// Fill remaining middle budget with cue-matched middle turns.
		for _, l := range midLines {
			if len(l) <= avail {
				reasonSec.WriteString(l)
				avail -= len(l)
			}
		}
		// Append reserved closing turns.
		for _, l := range keptClose {
			reasonSec.WriteString(l)
		}
	}

	out := headStr + redStr + reasonSec.String() + errStr
	if len(out) > maxBytes {
		return clipBytesUTF8(out, max(maxBytes-3, 0)) + "..."
	}
	return out
}

// redRunsSection lists the counted red runs with their output within
// budget bytes, each run's output clipped from its middle to an equal share
// so every run keeps its head (a build or collection error) and its tail
// (the runner's verdict). It is empty when not even the run lines fit.
func redRunsSection(runs []RedRun, budget int) string {
	if len(runs) == 0 {
		return ""
	}
	const header = "\nRed-phase runs (failed test runs after a test edit, with a code edit after) and their output:\n"
	lines := make([]string, len(runs))
	bodies := make([]string, len(runs))
	used := len(header)
	for i, r := range runs {
		lines[i] = fmt.Sprintf("- [%d] %s -> FAIL (%s)\n", r.Seq, sanitizeText(r.Command), sanitizeText(r.FailedBy))
		used += len(lines[i])
		if out := strings.TrimSpace(r.Output); out != "" {
			bodies[i] = "    " + strings.ReplaceAll(sanitizeText(out), "\n", "\n    ") + "\n"
		}
	}
	if used > budget {
		return ""
	}
	share := (budget - used) / len(runs)
	var b strings.Builder
	b.WriteString(header)
	for i := range runs {
		b.WriteString(lines[i])
		b.WriteString(clipMiddleBytes(bodies[i], share))
	}
	return b.String()
}

// clipMiddleBytes keeps s's first third and last two thirds of maxBytes,
// whole lines, with a marker where the middle was.
func clipMiddleBytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const mark = "    …\n"
	if maxBytes < len(mark) {
		return ""
	}
	lines := strings.SplitAfter(s, "\n")
	headBudget := (maxBytes - len(mark)) / 3
	tailBudget := maxBytes - len(mark) - headBudget
	var head, tail []string
	for _, l := range lines {
		if len(l) > headBudget {
			break
		}
		headBudget -= len(l)
		head = append(head, l)
	}
	for i := len(lines) - 1; i >= len(head); i-- {
		if len(lines[i]) > tailBudget {
			break
		}
		tailBudget -= len(lines[i])
		tail = append([]string{lines[i]}, tail...)
	}
	return strings.Join(head, "") + mark + strings.Join(tail, "")
}

func hasSignalCue(text string) bool {
	low := strings.ToLower(text)
	for _, cue := range signalCues {
		if strings.Contains(low, cue) {
			return true
		}
	}
	return false
}

// sanitizeText neutralizes angle brackets and non-newline control characters so
// untrusted transcript content cannot break out of XML prompt fences.
func sanitizeText(s string) string {
	s = strings.NewReplacer("<", "‹", ">", "›").Replace(s)
	return strings.Map(func(r rune) rune {
		if r != '\n' && unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

func clipBytesUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	out := s[:maxBytes]
	for len(out) > 0 && (out[len(out)-1]&0xC0) == 0x80 {
		out = out[:len(out)-1]
	}
	if len(out) > 0 && out[len(out)-1] >= 0xC0 {
		out = out[:len(out)-1]
	}
	return out
}
