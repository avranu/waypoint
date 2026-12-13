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
	title := fmt.Sprintf("# Scout Report: %s", b.Meta.ID)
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
	fmt.Fprintf(&out, "Repo: `%s` | HEAD: `%s` (%s) | %s\n", repo, shortHead, dirtyStr, baseStr)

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
	if b.Meta.TotalUsage.Unpriced {
		costLabel += " (+ unpriced tokens)"
	}
	verifySummary := ""
	if verifyTotal > 0 {
		verifySummary = fmt.Sprintf(" | LLM Verify: %d confirmed, %d contested, %d inconclusive, %d failed",
			verifyConfirmed, verifyContested, verifyInconclusive, verifyFailed)
	}
	fmt.Fprintf(&out, "Deterministic quotes: %d/%d verified%s | Cost: %s\n",
		verifiedQuotes, totalQuotes, verifySummary, costLabel)
	fmt.Fprintf(&out, "Inspect raw slice: `wp scout show %s --slice <slice_id>`\n", b.Meta.ID)

	// FINDINGS
	out.WriteString("\n## FINDINGS\n\n")
	if len(b.DedupGroups) > 0 {
		for _, g := range b.DedupGroups {
			restoredTag := ""
			if g.Restored {
				restoredTag = " *(restored singleton)*"
			}
			fmt.Fprintf(&out, "- **[%s] %s** (%s)%s\n", strings.ToUpper(normalizeSeverity(g.Severity)), g.Title, strings.Join(g.ClaimIDs, ", "), restoredTag)
			if strings.TrimSpace(g.Scenario) != "" {
				fmt.Fprintf(&out, "  - Scenario: %s\n", strings.TrimSpace(g.Scenario))
			}
			if g.Note != nil && strings.TrimSpace(*g.Note) != "" {
				fmt.Fprintf(&out, "  - Note: %s\n", strings.TrimSpace(*g.Note))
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
			fmt.Fprintf(&out, "- **[%s] %s: %s**%s\n", strings.ToUpper(normalizeSeverity(cl.Severity)), cl.ID, cl.Statement, vBadge)
			if strings.TrimSpace(cl.Scenario) != "" {
				fmt.Fprintf(&out, "  - Scenario: %s\n", strings.TrimSpace(cl.Scenario))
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
				loc = fmt.Sprintf(" (`%s` %s)", cf.Path, cf.LineSpan)
			}
			fmt.Fprintf(&out, "- **[%s]**%s: %s\n", cf.Kind, loc, cf.Summary)
		}
	}

	// CONTESTED BY VERIFIER
	if len(contested) > 0 {
		out.WriteString("\n## CONTESTED BY VERIFIER\n\n")
		for _, cl := range contested {
			fmt.Fprintf(&out, "- **[%s] %s: %s** *(slice `%s`, model `%s`)*\n",
				strings.ToUpper(normalizeSeverity(cl.Severity)), cl.ID, cl.Statement, cl.SliceID, cl.Model)
			out.WriteString("  - Original evidence:\n")
			writeVerifiedQuotes(&out, cl.Checks, "    ")
			if cl.Verify != nil {
				fmt.Fprintf(&out, "  - Verifier (`%s`) reason: %s\n", cl.Verify.Model, strings.TrimSpace(cl.Verify.Reason))
				out.WriteString("  - Counter-evidence:\n")
				writeVerifiedQuotes(&out, cl.Verify.Checks, "    ")
			}
		}
	}

	// FAILED EVIDENCE / UNVERIFIED CLAIMS
	if len(unverifiedClaims) > 0 || len(unverifiedSlices) > 0 {
		out.WriteString("\n## FAILED EVIDENCE / UNVERIFIED CLAIMS\n\n")
		for _, cl := range unverifiedClaims {
			fmt.Fprintf(&out, "- **%s** *(slice `%s`, model `%s`)*: %s\n", cl.ID, cl.SliceID, cl.Model, cl.Statement)
			if len(cl.Checks) == 0 {
				out.WriteString("  - No evidence citations provided.\n")
			}
			for _, qc := range cl.Checks {
				fmt.Fprintf(&out, "  - `%s:%d-%d` — `%s` (%s)\n", qc.Evidence.Path, qc.Evidence.StartLine, qc.Evidence.EndLine, qc.Status, qc.Reason)
			}
		}
		for _, sr := range unverifiedSlices {
			flags := ""
			if len(sr.Flags) > 0 {
				flags = " [" + strings.Join(sr.Flags, ", ") + "]"
			}
			sum := ""
			if sr.Output != nil {
				sum = strings.TrimSpace(sr.Output.Summary)
			}
			fmt.Fprintf(&out, "- Slice `%s` (`%s`) -> `UNVERIFIED`%s: %s\n", sr.SliceID, sr.Model, flags, sum)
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
			l = strings.TrimSpace(l)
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
			fb = fmt.Sprintf(" (fallback from `%s`)", sr.FallbackFrom)
		}
		uncheckedLines = append(uncheckedLines, fmt.Sprintf("- Slice `%s` (`%s`%s): `%s` — %s", sr.SliceID, sr.Model, fb, sr.Status, sr.Error))
	}
	for _, sr := range b.Slices {
		if sr.Status == StatusOK && sr.FallbackFrom != "" {
			uncheckedLines = append(uncheckedLines, fmt.Sprintf("- Slice `%s`: ran on fallback `%s` after `%s` hit rate/plan limit", sr.SliceID, sr.Model, sr.FallbackFrom))
		}
		if sr.Output != nil {
			for _, nc := range sr.Output.NotChecked {
				nc = strings.TrimSpace(nc)
				if nc != "" {
					uncheckedLines = append(uncheckedLines, fmt.Sprintf("- [%s] not checked: %s", sr.SliceID, nc))
				}
			}
		}
	}
	if b.DedupError != "" {
		uncheckedLines = append(uncheckedLines, fmt.Sprintf("- Dedup pass failed (showing ungrouped verified findings): %s", b.DedupError))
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
					refs = append(refs, fmt.Sprintf("`%s:%d-%d`", qc.Evidence.Path, qc.MatchedStart, qc.MatchedEnd))
				}
			}
			sum := ""
			if sr.Output != nil {
				sum = strings.TrimSpace(sr.Output.Summary)
			}
			fmt.Fprintf(&out, "- `%s` (`%s`): %s [%s]\n", sr.SliceID, sr.Model, sum, strings.Join(refs, ", "))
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
			return fmt.Sprintf(" [VERIFY FAILED: %s, same-model]", v.Status)
		}
		return fmt.Sprintf(" [VERIFY FAILED: %s]", v.Status)
	}
	if v.EffectiveVerdict == "" {
		return ""
	}
	head := v.EffectiveVerdict
	if sameModel {
		head += ", same-model"
	}
	if len(v.Flags) > 0 {
		return fmt.Sprintf(" [%s: %s]", head, strings.Join(v.Flags, ","))
	}
	return fmt.Sprintf(" [%s]", head)
}

func writeClaimEvidenceLines(out *strings.Builder, cl ClaimRecord, indent string) {
	vBadge := formatVerifyBadge(cl.Verify, cl.Model)
	fmt.Fprintf(out, "%s- Source: `%s` / slice `%s` / model `%s` (`%s`)%s\n", indent, cl.ID, cl.SliceID, cl.Model, cl.DiffScope, vBadge)
	writeVerifiedQuotes(out, cl.Checks, indent+"  ")
	if cl.Verify != nil {
		if cl.Verify.Status != "" && cl.Verify.Status != StatusOK {
			errText := strings.TrimSpace(cl.Verify.Error)
			if errText == "" {
				errText = cl.Verify.Status
			}
			fmt.Fprintf(out, "%s  - Verifier (`%s`) failed (%s): %s\n", indent, cl.Verify.Model, cl.Verify.Status, errText)
		} else if cl.Verify.Reason != "" {
			fmt.Fprintf(out, "%s  - Verifier (`%s`): %s\n", indent, cl.Verify.Model, strings.TrimSpace(cl.Verify.Reason))
		}
	}
}

func mdCodeSpan(s string) string {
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
		q := strings.ReplaceAll(strings.TrimSpace(qc.Evidence.Quote), "\n", " ⏎ ")
		fmt.Fprintf(out, "%s- `%s:%d-%d` (%s): %s\n", indent, qc.Evidence.Path, qc.MatchedStart, qc.MatchedEnd, qc.DiffScope, mdCodeSpan(q))
	}
}
