package core

import (
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/pipeline"
)

// hygieneRuleSeverity maps the near-zero-false-positive diff-hygiene defect
// rules that surface directly in PR reviews without LLM verification (WP-2455).
// Heuristic/policy rules (unlinked_todo, debug_log, unjustified_suppression,
// skipped_test, deleted_assertion) are omitted so PR reviews stay signal-only.
var hygieneRuleSeverity = map[string]string{
	"focused_test":            "high",
	"stub":                    "high",
	"commented_out_assertion": "medium",
	"silent_error_swallow":    "medium",
}

// hygieneFindings runs the deterministic diff-hygiene scanner over the
// reviewable diff files (already filtered by noisePaths and opts.SkipFiles)
// and converts the high-signal defect rules into VerifyTrusted Findings.
func hygieneFindings(files []fileDiff) []Finding {
	if len(files) == 0 {
		return nil
	}
	var b strings.Builder
	for _, fd := range files {
		b.WriteString(fd.text)
		if !strings.HasSuffix(fd.text, "\n") {
			b.WriteByte('\n')
		}
	}
	raw := pipeline.ScanDiffHygiene(b.String())
	if len(raw) == 0 {
		return nil
	}
	var out []Finding
	for _, f := range raw {
		sev, ok := hygieneRuleSeverity[f.Rule]
		if !ok {
			continue
		}
		evidence := ""
		if fd, ok := resolvePath(f.Path, files); ok {
			evidence = strings.TrimSpace(fd.lines[f.Line])
		}
		out = append(out, Finding{
			File:         f.Path,
			Line:         f.Line,
			Severity:     sev,
			Claim:        f.Message,
			Evidence:     evidence,
			Model:        "deterministic",
			Models:       []string{"deterministic"},
			Agreed:       1,
			Verify:       VerifyTrusted,
			VerifyReason: "deterministic diff hygiene (" + f.Rule + ")",
		})
	}
	return out
}

func sameFindingFile(a, b string) bool {
	a = strings.TrimPrefix(strings.TrimPrefix(strings.Trim(strings.TrimSpace(a), "`"), "a/"), "b/")
	b = strings.TrimPrefix(strings.TrimPrefix(strings.Trim(strings.TrimSpace(b), "`"), "a/"), "b/")
	if a == "" || b == "" {
		return false
	}
	return a == b || strings.HasSuffix(a, "/"+b) || strings.HasSuffix(b, "/"+a)
}

// mergeDeterministicHygiene merges deterministic diff-hygiene findings into the
// LLM findings, dropping any equal-or-lower-severity LLM finding that targets
// the same file and line (or matches sameProblem) and keeping the VerifyTrusted
// deterministic finding so verifyNewIn does not spend a verifier LLM call on it.
// If an LLM finding on that line has strictly higher severity (e.g. a critical
// security flaw on an empty error check), the LLM finding is preserved instead
// of being downgraded by the lower-severity deterministic finding (WP-2455).
func mergeDeterministicHygiene(llmFound, detFound []Finding) []Finding {
	if len(detFound) == 0 {
		return llmFound
	}
	supersededDet := make([]bool, len(detFound))
	out := make([]Finding, 0, len(llmFound)+len(detFound))
	for _, lf := range llmFound {
		dropLLM := false
		for i, df := range detFound {
			sameLine := df.Line > 0 && lf.Line == df.Line
			if !sameFindingFile(lf.File, df.File) || (!sameLine && !sameProblem(lf, df)) {
				continue
			}
			if severityRank(lf.Severity) < severityRank(df.Severity) {
				supersededDet[i] = true
			} else {
				dropLLM = true
			}
		}
		if !dropLLM {
			out = append(out, lf)
		}
	}
	for i, df := range detFound {
		if !supersededDet[i] {
			out = append(out, df)
		}
	}
	return out
}
