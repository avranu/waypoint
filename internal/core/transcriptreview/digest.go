package transcriptreview

import (
	"fmt"
	"slices"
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

// renderDigest lays the digest out in sections, each given a share of
// maxBytes up front and fitted to it by fitLines, which keeps as many of its
// entries as fit, clips one too long for what is left rather than drop it,
// and says how many it left out. The TDD status always comes first; then, in
// this order, the red-phase runs, the edit/test timeline and the command
// errors each take up to their share, or more when the sections after them
// need less than is left, and the agent's reasoning takes the rest. Every entry is one line (see oneLine), so nothing an agent wrote can
// pass for an entry, a header or a status line; only a red run's output is
// several lines, each indented under its run.
func renderDigest(events []Event, tdd TDDAnalysis, maxBytes int) string {
	status := fmt.Sprintf("TDD status: %s\nSummary: %s\nCounts: code_edits=%d, test_edits=%d, test_runs=%d (failed=%d, passed=%d, no_result=%d), test_edited_before_code=%t, red_before_green=%t, considered_failure_mode=%t\n",
		tdd.Status, clipBytesUTF8(oneLine(tdd.Summary), 600),
		tdd.CodeEdits, tdd.TestEdits, tdd.TestRuns, tdd.FailedTestRuns, tdd.PassedTestRuns, tdd.UnsettledTestRuns,
		tdd.TestEditedBeforeCode, tdd.RedBeforeGreen, tdd.ConsideredFailureMode)
	if len(status) >= maxBytes {
		return clipBytesUTF8(status, max(maxBytes-3, 0)) + "..."
	}
	var timeline []string
	for _, item := range tdd.Timeline {
		timeline = append(timeline, "- "+oneLine(item)+"\n")
	}
	var turns []Event
	var errs, reasoning []string
	for _, ev := range events {
		switch ev.Kind {
		case KindReasoning:
			if strings.TrimSpace(ev.Text) != "" {
				turns = append(turns, ev)
			}
		case KindToolError:
			errs = append(errs, fmt.Sprintf("- [%d] %s -> %s\n", ev.Seq, oneLine(ev.Command), oneLine(firstNonEmpty(ev.FailedBy, ev.Text))))
		}
	}
	// Reasoning: the opening turns, the cue-matched middle, the closing
	// turns. fitLines keeps the opening ones its head share holds and fills
	// the rest from the end, so the wrap-up, where deferrals are stated, is
	// kept first and clipped rather than dropped.
	open := min(len(turns), 3)
	for i, ev := range turns {
		if i < open || i >= len(turns)-3 || hasSignalCue(ev.Text) {
			reasoning = append(reasoning, fmt.Sprintf("- [%d] %s\n", ev.Seq, oneLine(clipRunes(ev.Text, 900))))
		}
	}

	sections := []struct {
		pct    int // share of maxBytes it may take while later sections want room
		render func(budget int) string
	}{
		{30, func(b int) string { return redRunsSection(tdd.RedRuns, b) }},
		{35, func(b int) string {
			return fitLines("\nEdit & test timeline:\n", timeline, timelineHead, b, "timeline entries")
		}},
		{10, func(b int) string {
			return fitLines("\nNon-test command errors observed:\n", errs, 0, b, "command errors")
		}},
		{100, func(b int) string {
			return fitLines("\nAgent reasoning, decisions, assumptions & deferrals:\n", reasoning, open, b, "reasoning turns")
		}},
	}
	// Each section takes up to its share, and more when the sections after it
	// need less than what is left: so a share none of them uses passes on.
	want := make([]int, len(sections))
	for i, sec := range sections {
		want[i] = len(sec.render(maxBytes))
	}
	rem := maxBytes - len(status)
	out := make([]string, len(sections))
	for i, sec := range sections {
		later := 0
		for _, w := range want[i+1:] {
			later += w
		}
		out[i] = sec.render(min(rem, max(maxBytes*sec.pct/100, rem-later)))
		rem -= len(out[i])
	}
	red, tl, errSec, rs := out[0], out[1], out[2], out[3]
	return status + tl + red + rs + errSec
}

// fitLines renders header and lines within budget bytes: every line when
// they fit; otherwise the first of the first head lines that fit in a third
// of the budget, a line saying how many were left out, and the latest lines
// that fit in the rest. When a side would keep no line, its nearest one is
// clipped to fit instead. It is "" when lines is empty or not even the
// header, the note and a short clipped line fit.
func fitLines(header string, lines []string, head, budget int, noun string) string {
	if len(lines) == 0 {
		return ""
	}
	total := len(header)
	for _, l := range lines {
		total += len(l)
	}
	if total <= budget {
		return header + strings.Join(lines, "")
	}
	note := func(n int) string {
		return fmt.Sprintf("- … %d %s not shown for length …\n", n, noun)
	}
	avail := budget - len(header) - len(note(len(lines)))
	const minClip = 40
	if avail < minClip {
		return ""
	}
	clip := func(l string, n int) string {
		return clipBytesUTF8(strings.TrimSuffix(l, "\n"), n-len("…\n")) + "…\n"
	}
	var kept []string
	headBudget := 0
	if head > 0 {
		headBudget = avail / 3
	}
	for i := 0; i < min(head, len(lines)) && len(lines[i]) <= headBudget; i++ {
		kept = append(kept, lines[i])
		headBudget -= len(lines[i])
	}
	if head > 0 && len(kept) == 0 && headBudget >= minClip {
		kept = append(kept, clip(lines[0], headBudget))
		headBudget = 0
	}
	nHead, tailBudget := len(kept), avail
	for _, l := range kept {
		tailBudget -= len(l)
	}
	var tail []string
	for i := len(lines) - 1; i >= nHead && len(lines[i]) <= tailBudget; i-- {
		tail = append(tail, lines[i])
		tailBudget -= len(lines[i])
	}
	if len(tail) == 0 && len(lines) > nHead && tailBudget >= minClip {
		tail = append(tail, clip(lines[len(lines)-1], tailBudget))
	}
	slices.Reverse(tail)
	var b strings.Builder
	b.WriteString(header)
	for _, l := range kept {
		b.WriteString(l)
	}
	if left := len(lines) - nHead - len(tail); left > 0 {
		b.WriteString(note(left))
	}
	for _, l := range tail {
		b.WriteString(l)
	}
	return b.String()
}

// redRunsSection lists the counted red runs within budget bytes, each with
// its output, as fitLines fits them: the first ones and the latest, with a
// note saying how many are not shown (so a list that is partial says so,
// and the reviewer can't take a run's absence as no red phase). Each run's
// output is clipped from its middle to an equal share of the budget, so it
// keeps its head (a build or collection error) and its tail (the runner's
// verdict).
func redRunsSection(runs []RedRun, budget int) string {
	if len(runs) == 0 {
		return ""
	}
	const header = "\nRed-phase runs (failed test runs after a test edit, with a code edit after) and their output:\n"
	per := (budget - len(header)) / min(len(runs), redRunsHead+redRunsTail)
	entries := make([]string, len(runs))
	for i, r := range runs {
		line := fmt.Sprintf("- [%d] %s -> FAIL (%s)\n", r.Seq, oneLine(r.Command), oneLine(r.FailedBy))
		body := ""
		if out := strings.TrimSpace(r.Output); out != "" {
			body = "    " + strings.ReplaceAll(sanitizeText(out), "\n", "\n    ") + "\n"
		}
		entries[i] = line + clipMiddleBytes(body, max(per-len(line), 0))
	}
	return fitLines(header, entries, redRunsHead, budget, "red-phase runs")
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

// oneLine is sanitizeText with each line break shown as " ⏎ ": a field
// interpolated into a digest entry (a command with a heredoc, a multi-line
// failure or turn) stays on its entry's line.
func oneLine(s string) string {
	return strings.ReplaceAll(sanitizeText(strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))), "\n", " ⏎ ")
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
