package scout

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// BuildLeafPrompt constructs a concise, evidence-first prompt for a Stage 1
// leaf scout slice.
func BuildLeafPrompt(goal string, s Slice) string {
	kind := s.Kind
	if kind == "" {
		kind = "probe"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "You are a read-only code scout running a %s slice (ID: %s).\n", kind, s.ID)
	if strings.TrimSpace(goal) != "" {
		fmt.Fprintf(&b, "Overall goal: %s\n", strings.TrimSpace(goal))
	}
	fmt.Fprintf(&b, "\nQuestion to answer:\n%s\n", strings.TrimSpace(s.Question))
	if len(s.Paths) > 0 {
		fmt.Fprintf(&b, "\nFocus paths:\n")
		for _, p := range s.Paths {
			fmt.Fprintf(&b, "- %s\n", p)
		}
	}
	if strings.TrimSpace(s.Context) != "" {
		fmt.Fprintf(&b, "\nAdditional context:\n%s\n", strings.TrimSpace(s.Context))
	}

	switch kind {
	case "verify-claims":
		b.WriteString("\nTask mode: verify each stated claim directly against the source code and tests; report discrepancies as claims with exact citations.\n")
	case "explore":
		b.WriteString("\nTask mode: map the relevant symbols, call paths, and invariants; report concrete issues or gaps as claims and follow-up areas in leads.\n")
	default:
		b.WriteString("\nTask mode: inspect the relevant code carefully for real defects, edge cases, or broken invariants.\n")
	}

	b.WriteString(`
Rules:
1. Read files directly; never guess or fabricate code or line numbers.
2. Every citation in BOTH checked[] and claims[].evidence[] MUST have a repo-relative path, 1-based start_line <= end_line, and a concrete verbatim code quote (>= 12 non-whitespace characters; NEVER generic boilerplate like "}", "return nil", or "if err != nil {").
3. Even when verdict is CLEAN, populate checked[] with >= 1 verified verbatim quote from the code you inspected; CLEAN without a verified checked[] quote will be downgraded to UNVERIFIED.
4. Set verdict to FINDING if claims[] is non-empty, CLEAN if you verified no defect exists, or UNVERIFIED if you could not inspect the relevant code.
5. Keep summary, statements, and scenarios concise and factual. Put follow-up pointers in leads[] and uninspected areas in not_checked[].
6. Reply with ONLY a valid JSON object matching the required schema (no markdown fences or extra prose).
`)
	return b.String()
}

// BuildVerifyPrompt constructs an anti-sycophancy Stage 3 verification prompt.
// It strips the scout's summary and model identity while passing the claim's
// statement, scenario, and deterministically verified citations.
func BuildVerifyPrompt(claim ClaimRecord) string {
	var b strings.Builder
	b.WriteString("You are an independent read-only verifier. Your job is to TEST AND TRY TO REFUTE the claim below.\n")
	b.WriteString("Do not defer to the claim. Read callers, guards, error handling, invariants, and tests in the repository to see whether the claim is actually false, mitigated, or holds.\n\n")
	fmt.Fprintf(&b, "Claim ID: %s\n", claim.ID)
	fmt.Fprintf(&b, "Statement: %s\n", claim.Statement)
	if strings.TrimSpace(claim.Scenario) != "" {
		fmt.Fprintf(&b, "Scenario: %s\n", claim.Scenario)
	}
	b.WriteString("\nVerified citations:\n")
	for _, qc := range claim.Checks {
		if qc.Status != QuoteVerified {
			continue
		}
		fmt.Fprintf(&b, "- %s:%d-%d\n  %s\n", qc.Evidence.Path, qc.MatchedStart, qc.MatchedEnd, qc.Evidence.Quote)
	}
	b.WriteString(`
Verdict rules:
- CONFIRMED: the claim holds after checking callers, guards, and tests; you MUST include >= 1 concrete, non-generic supporting verbatim quote (>= 12 non-whitespace characters) in evidence[], or your verdict will be downgraded to INCONCLUSIVE.
- CONTESTED: the claim is false or prevented by real code; you MUST include >= 1 concrete, non-generic verbatim counter-quote (>= 12 non-whitespace characters) in evidence[] proving the refutation, or your verdict will be downgraded to INCONCLUSIVE.
- INCONCLUSIVE: the repository does not provide enough evidence to confirm or refute the claim.

Reply with ONLY a valid JSON object matching the required schema.
`)
	return b.String()
}

// BuildDedupPrompt constructs the Stage 4 deduplication prompt over surviving
// verified claims.
func BuildDedupPrompt(claims []ClaimRecord) string {
	var b strings.Builder
	b.WriteString("Group the following verified findings that describe the same underlying defect or root cause.\n")
	b.WriteString("Rules:\n")
	b.WriteString("1. Every input claim_id MUST appear in exactly one group.\n")
	b.WriteString("2. Never invent, alter, or omit any claim_id.\n")
	b.WriteString("3. Use concise titles and scenarios. Put optional merge notes in note (or null).\n")
	b.WriteString("4. Reply with ONLY a valid JSON object matching the required schema.\n\n")
	b.WriteString("Claims:\n")
	for _, cl := range claims {
		fmt.Fprintf(&b, "- %s [%s]: %s\n", cl.ID, cl.Severity, cl.Statement)
		if cl.Scenario != "" {
			fmt.Fprintf(&b, "  Scenario: %s\n", cl.Scenario)
		}
		for _, qc := range cl.Checks {
			if qc.Status != QuoteVerified {
				continue
			}
			fmt.Fprintf(&b, "  Evidence: %s:%d-%d — %s\n", qc.Evidence.Path, qc.MatchedStart, qc.MatchedEnd, qc.Evidence.Quote)
		}
	}
	return b.String()
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	count := 0
	for idx := range s {
		if count == maxRunes {
			return s[:idx] + "...[truncated]"
		}
		count++
	}
	return s
}

// BuildRepairPrompt asks a worker to fix a single schema/JSON parse failure.
func BuildRepairPrompt(origPrompt, rawResponse, parseErr, schemaJSON string) string {
	snippet := truncateRunes(strings.TrimSpace(rawResponse), 1500)
	var b strings.Builder
	b.WriteString("Your previous response was not valid JSON matching the required schema.\n")
	fmt.Fprintf(&b, "Validation error: %s\n", parseErr)
	if snippet != "" {
		fmt.Fprintf(&b, "\nPrevious response excerpt:\n%s\n", snippet)
	}
	fmt.Fprintf(&b, "\nRequired JSON Schema:\n%s\n", CompactSchema(schemaJSON))
	b.WriteString("\nOriginal instructions (for reference):\n")
	b.WriteString(truncateRunes(origPrompt, 2000))
	b.WriteString("\n\nReply now with ONLY a valid JSON object that strictly satisfies the schema (all required properties present, no extra properties, no markdown fences).\n")
	return b.String()
}
