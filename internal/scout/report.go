package scout

import (
	"fmt"
	"sort"
	"strings"
)

// RenderMarkdown formats a compiled, low-token Markdown report for a Bundle.
func RenderMarkdown(b *Bundle) string {
	if b == nil {
		return ""
	}
	var out strings.Builder

	sliceVerdictByKey := map[string]string{}
	ranCount := len(b.Slices)
	cleanCount := 0
	uncheckedSlices := 0
	var cleanSlices []SliceResult
	var problemSlices []SliceResult
	var unverifiedSlices []SliceResult

	for _, sr := range b.Slices {
		sliceVerdictByKey[sr.SliceID+"\x00"+sr.Model] = sr.EffectiveVerdict
		if sr.Status != StatusOK {
			uncheckedSlices++
			problemSlices = append(problemSlices, sr)
			continue
		}
		switch sr.EffectiveVerdict {
		case VerdictClean:
			cleanCount++
			cleanSlices = append(cleanSlices, sr)
		case VerdictUnverified:
			unverifiedSlices = append(unverifiedSlices, sr)
		}
	}

	claimByID := make(map[string]ClaimRecord, len(b.Claims))
	var findings []ClaimRecord
	var contested []ClaimRecord
	var unverifiedClaims []ClaimRecord

	totalQuotes, verifiedQuotes := 0, 0
	for _, sr := range b.Slices {
		for _, qc := range sr.CheckedChecks {
			totalQuotes++
			if qc.Status == QuoteVerified {
				verifiedQuotes++
			}
		}
	}

	verifyConfirmed, verifyContested, verifyInconclusive, verifyFailed, verifyTotal := 0, 0, 0, 0, 0
	for _, cl := range b.Claims {
		claimByID[cl.ID] = cl
		for _, qc := range cl.Checks {
			totalQuotes++
			if qc.Status == QuoteVerified {
				verifiedQuotes++
			}
		}
		if cl.Verify != nil {
			verifyTotal++
			if cl.Verify.Status != "" && cl.Verify.Status != StatusOK {
				verifyFailed++
			} else {
				switch cl.Verify.EffectiveVerdict {
				case VerifyConfirmed:
					verifyConfirmed++
				case VerifyContested:
					verifyContested++
				case VerifyInconclusive:
					verifyInconclusive++
				default:
					verifyFailed++
				}
			}
		}
		if !cl.EvidenceVerified {
			unverifiedClaims = append(unverifiedClaims, cl)
			continue
		}
		verdict := cl.SliceVerdict
		if verdict == "" {
			verdict = sliceVerdictByKey[cl.SliceID+"\x00"+cl.Model]
		}
		if verdict != VerdictFinding {
			unverifiedClaims = append(unverifiedClaims, cl)
			continue
		}
		if cl.Verify != nil && cl.Verify.EffectiveVerdict == VerifyContested {
			contested = append(contested, cl)
			continue
		}
		findings = append(findings, cl)
	}

	sort.SliceStable(findings, func(i, j int) bool {
		return severityRank(findings[i].Severity) > severityRank(findings[j].Severity)
	})

	// Header
	title := fmt.Sprintf("# Scout Report: %s", mdLine(b.Meta.ID))
	if b.Meta.Partial {
		title += " (PARTIAL)"
	}
	out.WriteString(title + "\n\n")

	repo := b.Meta.RepoSlug
	if repo == "" {
		repo = b.Meta.RepoRoot
	}
	shortHead := b.Meta.HeadSHA
	if len(shortHead) > 12 {
		shortHead = shortHead[:12]
	}
	if shortHead == "" {
		shortHead = "no-git"
	}
	dirtyStr := "clean"
	if b.Meta.Dirty {
		dirtyStr = "dirty"
	}
	baseStr := "diff-scope: unknown"
	if b.Meta.ScopeKnown && b.Meta.BaseRef != "" {
		baseStr = "base: " + b.Meta.BaseRef
	}
	fmt.Fprintf(&out, "Repo: %s | HEAD: %s (%s) | %s\n", mdCodeSpan(repo), mdCodeSpan(shortHead), dirtyStr, mdLine(baseStr))

	findingDisplayCount := len(findings)
	if len(b.DedupGroups) > 0 {
		findingDisplayCount = len(b.DedupGroups)
	}
	fmt.Fprintf(&out, "RAN: %d | CLEAN: %d | FINDINGS: %d | CONFLICTS: %d | CONTESTED: %d | UNCHECKED: %d\n",
		ranCount, cleanCount, findingDisplayCount, len(b.Conflicts), len(contested), uncheckedSlices+len(unverifiedSlices))

	costLabel := fmt.Sprintf("$%.4f", b.Meta.TotalUsage.CostUSD)
	if b.Meta.TotalUsage.Estimated {
		costLabel += " (est.)"
	}
	unknown := ""
	switch u := b.Meta.TotalUsage; {
	case u.Unpriced && u.Unmeasured:
		unknown = "unpriced tokens and unreported calls' spend"
	case u.Unpriced:
		unknown = "unpriced tokens"
	case u.Unmeasured:
		unknown = "unreported calls' spend"
	}
	if unknown != "" {
		costLabel += fmt.Sprintf(" (+ %s, charged to --budget at an estimated $%.4f)", unknown, b.Meta.TotalUsage.BudgetEstimateUSD)
	}
	verifySummary := ""
	if verifyTotal > 0 {
		verifySummary = fmt.Sprintf(" | LLM Verify: %d confirmed, %d contested, %d inconclusive, %d failed",
			verifyConfirmed, verifyContested, verifyInconclusive, verifyFailed)
	}
	fmt.Fprintf(&out, "Deterministic quotes: %d/%d verified%s | Cost: %s\n",
		verifiedQuotes, totalQuotes, verifySummary, costLabel)
	fmt.Fprintf(&out, "Inspect raw slice: %s\n", mdCodeSpan("wp scout show "+b.Meta.ID+" --slice <slice_id>"))

	// FINDINGS
	out.WriteString("\n## FINDINGS\n\n")
	if len(b.DedupGroups) > 0 {
		for _, g := range b.DedupGroups {
			restoredTag := ""
			if g.Restored {
				restoredTag = " *(restored singleton)*"
			}
			fmt.Fprintf(&out, "- **[%s] %s** (%s)%s\n", strings.ToUpper(normalizeSeverity(g.Severity)), mdLine(g.Title), mdLine(strings.Join(g.ClaimIDs, ", ")), restoredTag)
			if strings.TrimSpace(g.Scenario) != "" {
				fmt.Fprintf(&out, "  - Scenario: %s\n", mdLine(g.Scenario))
			}
			if g.Note != nil && strings.TrimSpace(*g.Note) != "" {
				fmt.Fprintf(&out, "  - Note: %s\n", mdLine(*g.Note))
			}
			for _, id := range g.ClaimIDs {
				cl, ok := claimByID[id]
				if !ok {
					continue
				}
				writeClaimEvidenceLines(&out, cl, "  ")
			}
		}
	} else if len(findings) > 0 {
		for _, cl := range findings {
			vBadge := formatVerifyBadge(cl.Verify, cl.Model)
			fmt.Fprintf(&out, "- **[%s] %s: %s**%s\n", strings.ToUpper(normalizeSeverity(cl.Severity)), cl.ID, mdLine(cl.Statement), vBadge)
			if strings.TrimSpace(cl.Scenario) != "" {
				fmt.Fprintf(&out, "  - Scenario: %s\n", mdLine(cl.Scenario))
			}
			writeClaimEvidenceLines(&out, cl, "  ")
		}
	} else {
		out.WriteString("None.\n")
	}

	// CONFLICTS
	if len(b.Conflicts) > 0 {
		out.WriteString("\n## CONFLICTS\n\n")
		for _, cf := range b.Conflicts {
			loc := ""
			if cf.Path != "" {
				loc = fmt.Sprintf(" (%s %s)", mdCodeSpan(cf.Path), mdLine(cf.LineSpan))
			}
			fmt.Fprintf(&out, "- **[%s]**%s: %s\n", mdLine(cf.Kind), loc, mdLine(cf.Summary))
		}
	}

	// CONTESTED BY VERIFIER
	if len(contested) > 0 {
		out.WriteString("\n## CONTESTED BY VERIFIER\n\n")
		for _, cl := range contested {
			fmt.Fprintf(&out, "- **[%s] %s: %s** *(slice %s, model %s)*\n",
				strings.ToUpper(normalizeSeverity(cl.Severity)), cl.ID, mdLine(cl.Statement), mdCodeSpan(cl.SliceID), mdCodeSpan(cl.Model))
			out.WriteString("  - Original evidence:\n")
			writeVerifiedQuotes(&out, cl.Checks, "    ")
			if cl.Verify != nil {
				fmt.Fprintf(&out, "  - Verifier (%s) reason: %s\n", mdCodeSpan(cl.Verify.Model), mdLine(cl.Verify.Reason))
				out.WriteString("  - Counter-evidence:\n")
				writeVerifiedQuotes(&out, cl.Verify.Checks, "    ")
			}
		}
	}

	// FAILED EVIDENCE / UNVERIFIED CLAIMS
	if len(unverifiedClaims) > 0 || len(unverifiedSlices) > 0 {
		out.WriteString("\n## FAILED EVIDENCE / UNVERIFIED CLAIMS\n\n")
		for _, cl := range unverifiedClaims {
			fmt.Fprintf(&out, "- **%s** *(slice %s, model %s)*: %s\n", cl.ID, mdCodeSpan(cl.SliceID), mdCodeSpan(cl.Model), mdLine(cl.Statement))
			if len(cl.Checks) == 0 {
				out.WriteString("  - No evidence citations provided.\n")
			}
			for _, qc := range cl.Checks {
				fmt.Fprintf(&out, "  - %s — %s (%s)\n", mdCodeSpan(fmt.Sprintf("%s:%d-%d", qc.Evidence.Path, qc.Evidence.StartLine, qc.Evidence.EndLine)), mdCodeSpan(qc.Status), mdLine(qc.Reason))
			}
		}
		for _, sr := range unverifiedSlices {
			flags := ""
			if len(sr.Flags) > 0 {
				flags = " [" + mdLine(strings.Join(sr.Flags, ", ")) + "]"
			}
			sum := ""
			if sr.Output != nil {
				sum = mdLine(sr.Output.Summary)
			}
			fmt.Fprintf(&out, "- Slice %s (%s) -> `UNVERIFIED`%s: %s\n", mdCodeSpan(sr.SliceID), mdCodeSpan(sr.Model), flags, sum)
		}
	}

	// LEADS (deduplicated)
	var leads []string
	seenLeads := map[string]bool{}
	for _, sr := range b.Slices {
		if sr.Output == nil {
			continue
		}
		for _, l := range sr.Output.Leads {
			l = mdLine(l)
			if l == "" || seenLeads[l] {
				continue
			}
			seenLeads[l] = true
			leads = append(leads, l)
		}
	}
	if len(leads) > 0 {
		out.WriteString("\n## LEADS\n\n")
		for _, l := range leads {
			fmt.Fprintf(&out, "- %s\n", l)
		}
	}

	// UNCHECKED
	var uncheckedLines []string
	for _, sr := range problemSlices {
		fb := ""
		if sr.FallbackFrom != "" {
			fb = fmt.Sprintf(" (fallback from %s)", mdCodeSpan(sr.FallbackFrom))
		}
		uncheckedLines = append(uncheckedLines, fmt.Sprintf("- Slice %s (%s%s): %s — %s", mdCodeSpan(sr.SliceID), mdCodeSpan(sr.Model), fb, mdCodeSpan(sr.Status), mdLine(sr.Error)))
	}
	for _, sr := range b.Slices {
		if sr.Status == StatusOK && sr.FallbackFrom != "" {
			why := "hit rate/plan limit"
			if sr.FallbackReason == StatusSetupError {
				why = "failed setup/auth"
			}
			uncheckedLines = append(uncheckedLines, fmt.Sprintf("- Slice %s: ran on fallback %s after %s %s", mdCodeSpan(sr.SliceID), mdCodeSpan(sr.Model), mdCodeSpan(sr.FallbackFrom), why))
		}
		if sr.Output != nil {
			for _, nc := range sr.Output.NotChecked {
				nc = mdLine(nc)
				if nc != "" {
					uncheckedLines = append(uncheckedLines, fmt.Sprintf("- [%s] not checked: %s", mdLine(sr.SliceID), nc))
				}
			}
		}
	}
	if b.DedupError != "" {
		uncheckedLines = append(uncheckedLines, fmt.Sprintf("- Dedup pass failed (showing ungrouped verified findings): %s", mdLine(b.DedupError)))
	}
	for _, ce := range b.Meta.CheckpointErrors {
		uncheckedLines = append(uncheckedLines, fmt.Sprintf("- Checkpoint write failed (result kept only in bundle.json): %s", mdLine(ce)))
	}
	if len(uncheckedLines) > 0 {
		out.WriteString("\n## UNCHECKED\n\n")
		for _, l := range uncheckedLines {
			out.WriteString(l + "\n")
		}
	}

	// CHECKED & CLEAN
	if len(cleanSlices) > 0 {
		out.WriteString("\n## CHECKED & CLEAN\n\n")
		for _, sr := range cleanSlices {
			var refs []string
			for _, qc := range sr.CheckedChecks {
				if qc.Status == QuoteVerified {
					refs = append(refs, mdCodeSpan(fmt.Sprintf("%s:%d-%d", qc.Evidence.Path, qc.MatchedStart, qc.MatchedEnd)))
				}
			}
			sum := ""
			if sr.Output != nil {
				sum = mdLine(sr.Output.Summary)
			}
			fmt.Fprintf(&out, "- %s (%s): %s [%s]\n", mdCodeSpan(sr.SliceID), mdCodeSpan(sr.Model), sum, strings.Join(refs, ", "))
		}
	}

	return out.String()
}

func formatVerifyBadge(v *VerifyResult, claimModel string) string {
	if v == nil {
		return ""
	}
	sameModel := claimModel != "" && v.Model != "" && v.Model == claimModel
	if v.Status != "" && v.Status != StatusOK {
		if sameModel {
			return fmt.Sprintf(" [VERIFY FAILED: %s, same-model]", mdLine(v.Status))
		}
		return fmt.Sprintf(" [VERIFY FAILED: %s]", mdLine(v.Status))
	}
	if v.EffectiveVerdict == "" {
		// A verify record with no verdict never finished; say so rather
		// than leave the finding looking unverified-by-choice.
		return " [VERIFY FAILED: no verdict]"
	}
	head := v.EffectiveVerdict
	if sameModel {
		head += ", same-model"
	}
	if len(v.Flags) > 0 {
		return fmt.Sprintf(" [%s: %s]", mdLine(head), mdLine(strings.Join(v.Flags, ",")))
	}
	return fmt.Sprintf(" [%s]", mdLine(head))
}

func writeClaimEvidenceLines(out *strings.Builder, cl ClaimRecord, indent string) {
	vBadge := formatVerifyBadge(cl.Verify, cl.Model)
	fmt.Fprintf(out, "%s- Source: %s / slice %s / model %s (%s)%s\n", indent, mdCodeSpan(cl.ID), mdCodeSpan(cl.SliceID), mdCodeSpan(cl.Model), mdCodeSpan(cl.DiffScope), vBadge)
	writeVerifiedQuotes(out, cl.Checks, indent+"  ")
	if cl.Verify != nil {
		if cl.Verify.Status != "" && cl.Verify.Status != StatusOK {
			errText := mdLine(cl.Verify.Error)
			if errText == "" {
				errText = mdLine(cl.Verify.Status)
			}
			fmt.Fprintf(out, "%s  - Verifier (%s) failed (%s): %s\n", indent, mdCodeSpan(cl.Verify.Model), mdLine(cl.Verify.Status), errText)
		} else if cl.Verify.EffectiveVerdict == "" {
			fmt.Fprintf(out, "%s  - Verifier (%s) failed: no verdict recorded\n", indent, mdCodeSpan(cl.Verify.Model))
		} else if cl.Verify.Reason != "" {
			fmt.Fprintf(out, "%s  - Verifier (%s): %s\n", indent, mdCodeSpan(cl.Verify.Model), mdLine(cl.Verify.Reason))
		}
	}
}

// mdLine flattens model- or manifest-supplied text onto one Markdown line so
// a newline in it cannot start a heading, list item or fence in the report.
func mdLine(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.ReplaceAll(s, "\n", " ⏎ ")
}

// OneLine flattens model-supplied text onto one line for plain-text views.
func OneLine(s string) string { return mdLine(s) }

// mdCodeSpan wraps s in a code span whose fence is longer than any backtick
// run inside it, after flattening it to one line.
func mdCodeSpan(s string) string {
	s = mdLine(s)
	maxRun, cur := 0, 0
	for i := 0; i < len(s); i++ {
		if s[i] == '`' {
			cur++
			if cur > maxRun {
				maxRun = cur
			}
		} else {
			cur = 0
		}
	}
	fence := strings.Repeat("`", maxRun+1)
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") || (len(s) > 0 && strings.Trim(s, " ") == "") {
		return fence + " " + s + " " + fence
	}
	return fence + s + fence
}

func writeVerifiedQuotes(out *strings.Builder, checks []QuoteCheck, indent string) {
	for _, qc := range checks {
		if qc.Status != QuoteVerified {
			continue
		}
		fmt.Fprintf(out, "%s- %s (%s): %s\n", indent, mdCodeSpan(fmt.Sprintf("%s:%d-%d", qc.Evidence.Path, qc.MatchedStart, qc.MatchedEnd)), mdLine(qc.DiffScope), mdCodeSpan(qc.Evidence.Quote))
	}
}
