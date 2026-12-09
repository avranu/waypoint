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

	// 2. Command errors section (reserved budget).
	var errSec strings.Builder
	if len(errorsList) > 0 {
		errSec.WriteString("\nNon-test command errors observed:\n")
		start := max(len(errorsList)-8, 0)
		for _, ev := range errorsList[start:] {
			fmt.Fprintf(&errSec, "- [%d] %s -> %s\n", ev.Seq, sanitizeText(ev.Command), sanitizeText(firstNonEmpty(ev.FailedBy, ev.Text)))
		}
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
	errStr := errSec.String()
	const reasonHeader = "\nAgent reasoning, decisions, assumptions & deferrals:\n"

	if len(headStr) >= maxBytes {
		return clipBytesUTF8(headStr, maxBytes-3) + "..."
	}
	rem := maxBytes - len(headStr)

	// Cap error section to at most 20% of remaining budget (min 600B when non-empty).
	if len(errStr) > 0 {
		errCap := max(rem/5, 600)
		if len(errStr) > errCap {
			errStr = clipBytesUTF8(errStr, max(errCap-4, 0)) + "...\n"
		}
		if len(errStr) > rem {
			errStr = ""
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

	out := headStr + reasonSec.String() + errStr
	if len(out) > maxBytes {
		return clipBytesUTF8(out, max(maxBytes-3, 0)) + "..."
	}
	return out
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
