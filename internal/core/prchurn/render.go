package prchurn

import (
	"fmt"
	"slices"
	"strings"
)

// BannerHeading is the prominent heading shown on wp pr todo and wp pr status
// when a PR is under a deterministic churn hold (WP-2232, WP-ADR170).
const BannerHeading = "CHURN HOLD — ARCHITECTURAL DIAGNOSIS REQUIRED"

// RenderBanner renders the Layer 2 banner for wp pr todo and wp pr status.
// Returns "" when holdActive is false.
func RenderBanner(repo string, number int, r Report, holdActive bool) string {
	if !holdActive || !r.Tripped {
		return ""
	}
	var b strings.Builder
	b.WriteString("======================================================================\n")
	b.WriteString(BannerHeading + "\n")
	b.WriteString("======================================================================\n")
	fmt.Fprintf(&b, "PR %s#%d tripped deterministic review-churn detection (%d findings across %d review round(s)):\n",
		repo, number, r.TotalFindings, r.PushesWithFindings)
	for _, reason := range r.Reasons {
		fmt.Fprintf(&b, "  - %s\n", reason)
	}
	if len(r.HotFiles) > 0 {
		b.WriteString("Hot files:\n")
		for _, hf := range r.HotFiles {
			fmt.Fprintf(&b, "  - %s\n", formatHotFileLine(hf))
		}
	}
	b.WriteString("Routine symptom-patching pushes are gated until an architectural diagnosis verdict is recorded.\n")
	fmt.Fprintf(&b, "Next: inspect the full finding history, decide whether to re-architect, simplify, narrow, or defer,\n"+
		"and record your verdict before shipping:\n"+
		"  wp pr diagnose %d --verdict rearchitect|simplify|narrow|defer|proceed -m \"root cause and plan\"\n", number)
	b.WriteString("======================================================================\n")
	return b.String()
}

// RenderReviewerSection builds the Layer 3 churn-awareness section injected into
// Waypoint's automated PR review and PR audit prompts. It quotes paths and
// regexes from review comments and diffs, so callers put it in an untrusted
// fence (promptChurn). diffPaths optionally
// restricts the hot-file summary to files touched in the current review chunk;
// when nil/empty, all hot files on the PR are included.
func RenderReviewerSection(r Report, diffPaths []string) string {
	if !r.Tripped {
		return ""
	}
	var files []FileChurn
	if len(diffPaths) > 0 {
		inDiff := map[string]bool{}
		for _, p := range diffPaths {
			if np := NormalizePath(p); np != "" {
				inDiff[np] = true
			}
		}
		for _, hf := range r.HotFiles {
			if inDiff[hf.Path] {
				files = append(files, hf)
			}
		}
		if len(files) == 0 && r.PushesWithFindings < r.Thresholds.withDefaults().PushChurnRounds {
			return ""
		}
	} else {
		files = r.HotFiles
	}

	var b strings.Builder
	fmt.Fprintf(&b, "PR review churn alert (deterministic history across %d review rounds, %d findings):\n",
		r.PushesWithFindings, r.TotalFindings)
	for _, hf := range files {
		fmt.Fprintf(&b, "- %s\n", formatHotFileLine(hf))
	}
	if len(files) == 0 {
		for _, reason := range r.Reasons {
			fmt.Fprintf(&b, "- %s\n", reason)
		}
	}
	b.WriteString("Churn review policy (follow strictly for the churning files/heuristics listed above):\n")
	b.WriteString("- STOP posting incremental P3 / low-severity counterexample edge cases against an already-churning heuristic, parser, or regex.\n")
	b.WriteString("- Either emit ONE P1/P2 (high or medium) architectural finding naming the root design flaw (for example: parsing natural-language prose with regexes, brittle heuristic matching, or re-verifying LLM output with ad-hoc rules) and recommending structural redesign/simplification, OR stay silent on minor heuristic counterexamples.\n")
	return b.String()
}

// RenderPrePRReviewerSection builds the Layer 3 churn-awareness section injected
// into pre-PR adversarial review prompts when deterministic churn or round-4+
// loop signals have tripped (WP-2392, mirroring WP-ADR170 Layer 3). Callers must
// place the returned text inside an <untrusted> fence because it quotes file
// paths, symbols, and regex identities from earlier findings.
func RenderPrePRReviewerSection(roundIndex int, r Report, diffPaths []string) string {
	if !r.Tripped {
		return ""
	}
	var files []FileChurn
	if len(diffPaths) > 0 {
		inDiff := map[string]bool{}
		for _, p := range diffPaths {
			if np := NormalizePath(p); np != "" {
				inDiff[np] = true
			}
		}
		for _, hf := range r.HotFiles {
			if inDiff[hf.Path] {
				files = append(files, hf)
			}
		}
	} else {
		files = r.HotFiles
	}

	var b strings.Builder
	rounds := max(roundIndex, r.PushesWithFindings)
	fmt.Fprintf(&b, "Pre-PR review loop churn alert (round %d; deterministic history across %d review round(s), %d findings):\n",
		rounds, r.PushesWithFindings, r.TotalFindings)
	for _, hf := range files {
		fmt.Fprintf(&b, "- %s\n", formatHotFileLine(hf))
	}
	for _, rc := range r.RecurringClasses {
		line := fmt.Sprintf("- recurring defect class: %s (%d rounds, %d findings", rc.Class, rc.Rounds, rc.Findings)
		if len(rc.Paths) > 0 {
			shown := rc.Paths
			if len(shown) > 3 {
				shown = shown[:3]
			}
			line += " in " + strings.Join(shown, ", ")
		}
		line += ")\n"
		b.WriteString(line)
	}
	if len(files) == 0 && len(r.RecurringClasses) == 0 {
		for _, reason := range r.Reasons {
			fmt.Fprintf(&b, "- %s\n", reason)
		}
	}
	b.WriteString("Churn review policy (follow strictly for this looping pre-PR change):\n")
	b.WriteString("- STOP emitting incremental low-severity / P3 nit counterexamples against an already-churning file, heuristic, regex, or abstraction.\n")
	b.WriteString("- Step back and inspect the root design across rounds: either emit ONE high/medium architectural finding naming the structural flaw and a concrete redesign/simplification direction, OR confirm the architecture is sound and stay silent on minor counterexamples so the loop can converge.\n")
	return b.String()
}

// RenderPrePRDiagnosisSection renders the architectural diagnosis and
// cross-family escalation block injected into the author session's pre-PR
// review round prompt when the loop crosses round 4+ or trips deterministic
// churn signals (WP-2392, mirroring WP-ADR170 Layer 2).
func RenderPrePRDiagnosisSection(label string, roundIndex int, r Report, findings []Finding, crossFamilyHint string, maxTimelineChars int, fence func(string) string) string {
	if !r.Tripped {
		return ""
	}
	if fence == nil {
		fence = func(s string) string { return s }
	}
	if maxTimelineChars <= 0 {
		maxTimelineChars = 8000
	}
	var b strings.Builder
	rounds := max(roundIndex, r.PushesWithFindings)
	fmt.Fprintf(&b, "## PRE-PR LOOP DIAGNOSIS & ARCHITECTURAL ESCALATION (Round %d)\n\n", rounds)
	fmt.Fprintf(&b, "This pre-PR review loop for %s tripped early loop-breaking signals (%d findings across %d review round(s)). "+
		"Do NOT keep applying incremental symptom patches or regex/edge-case whack-a-mole.\n",
		CleanText(label), r.TotalFindings, r.PushesWithFindings)

	var sig strings.Builder
	sig.WriteString("Tripped signals:\n")
	for _, reason := range r.Reasons {
		fmt.Fprintf(&sig, "- %s\n", reason)
	}
	if len(r.HotFiles) > 0 {
		sig.WriteString("\nHot files:\n")
		for _, hf := range r.HotFiles {
			fmt.Fprintf(&sig, "- %s\n", formatHotFileLine(hf))
		}
	}
	if len(r.RecurringClasses) > 0 {
		sig.WriteString("\nRecurring defect classes:\n")
		for _, rc := range r.RecurringClasses {
			fmt.Fprintf(&sig, "- %s (%d rounds, %d findings)\n", rc.Class, rc.Rounds, rc.Findings)
		}
	}
	fmt.Fprintf(&b, "What tripped (deterministic data computed by Waypoint from earlier findings, which quote untrusted text):\n<untrusted>\n%s</untrusted>\n", fence(sig.String()))

	b.WriteString("\nArchitectural diagnosis mandate:\n")
	b.WriteString("- Step back from the latest finding and read the chronological history below as a whole.\n")
	b.WriteString("- Identify the underlying structural/architectural flaw causing repeated findings (e.g., wrong abstraction, regex-on-prose/heuristic matching, split state ownership, missing invariant, or racy/non-transactional update) and fix THAT root cause cleanly rather than patching one more edge case.\n")
	b.WriteString("- Prove the structural fix with a behavioral test that reproduces the recurring failure mode.\n")
	if strings.TrimSpace(crossFamilyHint) != "" {
		fmt.Fprintf(&b, "- Cross-family escalation: %s\n", fence(strings.TrimSpace(CleanText(crossFamilyHint))))
	}
	b.WriteString("- If the right architectural fix changes task scope or requires a product/design trade-off a person must decide, escalate cleanly via `wp request ask` instead of looping.\n")

	if tl, total := renderFindingTimeline(r, findings, maxTimelineChars); tl != "" {
		fmt.Fprintf(&b, "\nChronological finding timeline for churning area(s) (%d total):\n<untrusted>\n%s</untrusted>\n\n",
			total, fence(tl))
	} else {
		b.WriteString("\n")
	}
	return b.String()
}

func renderFindingTimeline(r Report, findings []Finding, maxTimelineChars int) (string, int) {
	hotSet := map[string]bool{}
	for _, hf := range r.HotFiles {
		hotSet[hf.Path] = true
	}
	var timeline []Finding
	for _, f := range findings {
		np := NormalizePath(f.Path)
		if len(hotSet) == 0 || hotSet[np] {
			nf := f
			nf.Path = np
			timeline = append(timeline, nf)
		}
	}
	slices.SortStableFunc(timeline, timelineOrder)
	if len(timeline) == 0 {
		return "", 0
	}
	var tl strings.Builder
	shown := 0
	for _, f := range timeline {
		loc := f.Path
		if loc == "" {
			loc = "(change)"
		}
		if f.Line > 0 {
			loc = fmt.Sprintf("%s:%d", loc, f.Line)
		}
		text := strings.TrimSpace(f.Title)
		if text == "" {
			text = firstLineExcerpt(f.Body, 220)
		} else {
			text = firstLineExcerpt(text, 220)
		}
		sev := f.Severity
		if sev == "" {
			sev = "unrated"
		}
		rk := strings.TrimSpace(CleanText(f.RoundKey))
		if isHexSHA(strings.ToLower(rk)) {
			rk = shortSHA(strings.ToLower(rk))
		}
		if rk == "" {
			rk = "?"
		}
		line := fmt.Sprintf("- [%s] %s | %s | %s (%s): %s\n", rk, loc, sev, f.State, f.Source, text)
		if tl.Len()+len(line) > maxTimelineChars {
			fmt.Fprintf(&tl, "... (%d more findings truncated)\n", len(timeline)-shown)
			break
		}
		tl.WriteString(line)
		shown++
	}
	return tl.String(), len(timeline)
}

// RenderAssessorSection renders the Layer 2 architectural diagnosis prompt block
// and chronological finding timeline for the hot file(s). fence escapes any
// untrusted text (e.g. closing </untrusted> tags).
func RenderAssessorSection(r Report, findings []Finding, number int, maxTimelineChars int, fence func(string) string) string {
	if !r.Tripped {
		return ""
	}
	if fence == nil {
		fence = func(s string) string { return s }
	}
	if maxTimelineChars <= 0 {
		maxTimelineChars = 12000
	}
	var b strings.Builder
	b.WriteString("## ARCHITECTURAL CHURN ESCALATION\n\n")
	fmt.Fprintf(&b, "Deterministic churn detection tripped on PR #%d (%d findings across %d review rounds). Routine symptom-patching rounds have been halted.\n",
		number, r.TotalFindings, r.PushesWithFindings)
	// The signals and hot files name paths, symbols and regexes taken from
	// review comments and diffs, so they are fenced like the timeline below.
	var sig strings.Builder
	sig.WriteString("Tripped signals:\n")
	for _, reason := range r.Reasons {
		fmt.Fprintf(&sig, "- %s\n", reason)
	}
	if len(r.HotFiles) > 0 {
		sig.WriteString("\nHot files:\n")
		for _, hf := range r.HotFiles {
			fmt.Fprintf(&sig, "- %s\n", formatHotFileLine(hf))
		}
	}
	fmt.Fprintf(&b, "What tripped (data computed by Waypoint from earlier findings and diffs, which quote untrusted text):\n<untrusted>\n%s</untrusted>\n", fence(sig.String()))
	b.WriteString("\nArchitectural diagnosis mandate:\n")
	b.WriteString("- Do NOT apply another incremental symptom patch or add one more regex branch/counterexample to a churning heuristic.\n")
	b.WriteString("- Explicitly evaluate whether this subsystem is using the wrong tool or abstraction (e.g., regex parsing natural-language prose, brittle keyword lists, or re-verifying LLM output with ad-hoc regexes).\n")
	b.WriteString("- Resolve the root cause structurally: re-architect, simplify, narrow scope, or defer — and record your architectural verdict with:\n")
	fmt.Fprintf(&b, "  `wp pr diagnose %d --verdict rearchitect|simplify|narrow|defer|proceed -m \"root cause and architectural decision\"`\n", number)
	b.WriteString("- If the right architectural tradeoff changes task requirements or requires a product/scope decision a person must make, end with `Question:` and `Because:` instead of patching further.\n")

	hotSet := map[string]bool{}
	for _, hf := range r.HotFiles {
		hotSet[hf.Path] = true
	}
	var timeline []Finding
	for _, f := range findings {
		np := NormalizePath(f.Path)
		if len(hotSet) == 0 || hotSet[np] {
			nf := f
			nf.Path = np
			timeline = append(timeline, nf)
		}
	}
	slices.SortStableFunc(timeline, timelineOrder)
	if len(timeline) > 0 {
		lines := make([]string, len(timeline))
		totalLen := 0
		for i, f := range timeline {
			loc := f.Path
			if loc == "" {
				loc = "(PR)"
			}
			if f.Line > 0 {
				loc = fmt.Sprintf("%s:%d", loc, f.Line)
			}
			text := strings.TrimSpace(f.Title)
			if text == "" {
				text = firstLineExcerpt(f.Body, 220)
			} else {
				text = firstLineExcerpt(text, 220)
			}
			sev := f.Severity
			if sev == "" {
				sev = "unrated"
			}
			rk := shortSHA(f.RoundKey)
			if rk == "" {
				rk = "?"
			}
			lines[i] = fmt.Sprintf("- [%s] %s | %s | %s (%s): %s\n", rk, loc, sev, f.State, f.Source, text)
			totalLen += len(lines[i])
		}
		var tl strings.Builder
		if totalLen <= maxTimelineChars {
			for _, line := range lines {
				tl.WriteString(line)
			}
		} else {
			// Retain the newest findings in chronological order when the
			// timeline exceeds maxTimelineChars so active recent findings are
			// never dropped (audit 7012.5).
			start := len(lines)
			used := 0
			for i := len(lines) - 1; i >= 0; i-- {
				notice := fmt.Sprintf("... (%d earlier findings truncated)\n", i)
				if start < len(lines) && used+len(lines[i])+len(notice) > maxTimelineChars {
					break
				}
				used += len(lines[i])
				start = i
			}
			if start > 0 {
				fmt.Fprintf(&tl, "... (%d earlier findings truncated)\n", start)
			}
			for _, line := range lines[start:] {
				tl.WriteString(line)
			}
		}
		if omitted := len(findings) - len(timeline); omitted > 0 {
			fmt.Fprintf(&b, "\nChronological finding timeline for hot file(s) (%d shown; %d in non-hot files omitted):\n<untrusted>\n%s</untrusted>\n\n",
				len(timeline), omitted, fence(tl.String()))
		} else {
			fmt.Fprintf(&b, "\nChronological finding timeline for hot file(s) (%d total):\n<untrusted>\n%s</untrusted>\n\n",
				len(timeline), fence(tl.String()))
		}
	} else {
		b.WriteString("\n")
	}
	return b.String()
}

// timelineOrder orders findings oldest first, then by ID. A zero (unknown)
// time sorts before every real one, as time.Time.Compare has it, so this is
// a strict weak ordering.
func timelineOrder(a, b Finding) int {
	if c := a.At.Compare(b.At); c != 0 {
		return c
	}
	return strings.Compare(a.ID, b.ID)
}

// DoctorSummary formats a deterministic Layer 4 finding for wp ci doctor.
func DoctorSummary(repo string, number int, prTitle string, r Report) (level, title, detail, next string) {
	th := r.Thresholds.withDefaults()
	level = "warn"
	if len(r.HeuristicChurn) > 0 || r.PushesWithFindings >= th.PushChurnRounds || r.MaxFileRounds >= th.FileChurnRounds+2 || countSignalKinds(r.Signals) >= 2 {
		level = "problem"
	}
	kinds := uniqueSignalKinds(r.Signals)
	title = fmt.Sprintf("%s#%d is in review churn (%s)", repo, number, strings.Join(kinds, ", "))

	var parts []string
	if prTitle != "" {
		parts = append(parts, fmt.Sprintf("#%d %s: %d findings across %d review rounds.", number, firstLineExcerpt(prTitle, 100), r.TotalFindings, r.PushesWithFindings))
	} else {
		parts = append(parts, fmt.Sprintf("#%d: %d findings across %d review rounds.", number, r.TotalFindings, r.PushesWithFindings))
	}
	for i, hf := range r.HotFiles {
		if i >= 4 {
			parts = append(parts, fmt.Sprintf("... and %d more hot file(s).", len(r.HotFiles)-i))
			break
		}
		parts = append(parts, "hot file: "+formatHotFileLine(hf))
	}
	if len(r.HotFiles) == 0 {
		parts = append(parts, r.Reasons...)
	}
	detail = strings.Join(parts, "\n")
	next = fmt.Sprintf("wp pr todo %d (diagnose root cause, then wp pr diagnose %d --verdict rearchitect|simplify|narrow|defer -m \"...\")", number, number)
	return level, title, detail, next
}

func formatHotFileLine(hf FileChurn) string {
	var tags []string
	if hf.Rounds > 0 || hf.Findings > 0 {
		tags = append(tags, fmt.Sprintf("%d review rounds, %d findings", hf.Rounds, hf.Findings))
	}
	if len(hf.HotHunks) > 0 {
		var hlocs []string
		for _, h := range hf.HotHunks {
			switch {
			case h.Symbol != "":
				hlocs = append(hlocs, fmt.Sprintf("%s (%d rounds)", h.Symbol, h.Rounds))
			case h.StartLine > 0 && h.EndLine > h.StartLine:
				hlocs = append(hlocs, fmt.Sprintf("L%d-%d (%d rounds)", h.StartLine, h.EndLine, h.Rounds))
			case h.StartLine > 0:
				hlocs = append(hlocs, fmt.Sprintf("L%d (%d rounds)", h.StartLine, h.Rounds))
			}
		}
		if len(hlocs) > 0 {
			tags = append(tags, "hot hunk: "+strings.Join(hlocs, ", "))
		}
	}
	if len(hf.HeuristicChurn) > 0 {
		var rxs []string
		for _, rc := range hf.HeuristicChurn {
			rxs = append(rxs, fmt.Sprintf("%s [%s, %d rounds]", rc.Identity, rc.Kind, rc.Rounds))
		}
		tags = append(tags, "heuristic-churn: "+strings.Join(rxs, ", "))
	}
	return fmt.Sprintf("%s (%s)", hf.Path, strings.Join(tags, "; "))
}

// SignalKinds returns the deduplicated, fixed-vocabulary signal kind names
// present in signals (safe for operator-facing status and held messages without
// quoting untrusted paths or regex literals).
func SignalKinds(signals []Signal) []string {
	return uniqueSignalKinds(signals)
}

func uniqueSignalKinds(signals []Signal) []string {
	seen := map[SignalKind]bool{}
	var out []string
	for _, s := range signals {
		if !seen[s.Kind] {
			seen[s.Kind] = true
			out = append(out, string(s.Kind))
		}
	}
	return out
}

func countSignalKinds(signals []Signal) int {
	return len(uniqueSignalKinds(signals))
}

func firstLineExcerpt(s string, maxLen int) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		line = strings.Join(strings.Fields(CleanText(line)), " ")
		if r := []rune(line); len(r) > maxLen {
			return string(r[:maxLen-1]) + "…"
		}
		return line
	}
	return ""
}
