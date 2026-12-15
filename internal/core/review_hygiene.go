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
// and converts the high-signal defect rules into Findings: VerifyTrusted for
// the ones whose match is exact, left for the verifier for "stub".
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
	raw := pipeline.ScanDiffHygieneRules(b.String(), func(rule string) bool {
		_, ok := hygieneRuleSeverity[rule]
		return ok
	})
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
		verify := VerifyTrusted
		if f.Rule == "stub" {
			// The stub rule is a line regex that can't tell a deliberate
			// unreachable-branch panic or a fixture string from a placeholder:
			// the verifier reads the code before it posts.
			verify = ""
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
			Verify:       verify,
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
// LLM findings. An LLM finding that describes the same problem as a
// deterministic one in the same file (sameProblem: nearby line and an
// overlapping claim) is a duplicate: when it is equal or lower in severity it
// is dropped, and the VerifyTrusted deterministic finding stays so verifyNewIn
// spends no verifier call on it. When the LLM finding is strictly higher in
// severity (e.g. a critical security flaw on an empty error check) it is kept
// instead, and the deterministic finding is returned as superseded so the
// caller can restore it should verification drop the LLM one. An LLM finding on
// the same line about something else is never touched (WP-2455).
func mergeDeterministicHygiene(llmFound, detFound []Finding) (merged, superseded []Finding) {
	if len(detFound) == 0 {
		return llmFound, nil
	}
	supersededDet := make([]bool, len(detFound))
	out := make([]Finding, 0, len(llmFound)+len(detFound))
	for _, lf := range llmFound {
		dropLLM := false
		for i, df := range detFound {
			if !sameFindingFile(lf.File, df.File) || !sameProblem(lf, df) {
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
		if supersededDet[i] {
			superseded = append(superseded, df)
		} else {
			out = append(out, df)
		}
	}
	return out, superseded
}

// restoreSuperseded puts back each superseded deterministic finding that no
// finding left in found covers any more (verification dropped the stricter LLM
// finding that had replaced it).
func restoreSuperseded(found, superseded []Finding) []Finding {
	for _, df := range superseded {
		covered := false
		for _, f := range found {
			if sameFindingFile(f.File, df.File) && sameProblem(f, df) {
				covered = true
				break
			}
		}
		if !covered {
			found = append(found, df)
		}
	}
	return found
}
