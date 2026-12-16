package core

import (
	"context"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/pipeline"
)

// hygieneRuleSeverity maps the near-zero-false-positive diff-hygiene defect
// rules that surface in PR reviews (WP-2455). Heuristic/policy rules
// (unlinked_todo, debug_log, unjustified_suppression, skipped_test,
// deleted_assertion) are omitted so PR reviews stay signal-only.
var hygieneRuleSeverity = map[string]string{
	"focused_test":            "high",
	"stub":                    "high",
	"commented_out_assertion": "medium",
	"silent_error_swallow":    "medium",
}

const hygieneVerifyReasonPrefix = "deterministic diff hygiene ("

func hygieneRuleOf(df Finding) string {
	rest, ok := strings.CutPrefix(df.VerifyReason, hygieneVerifyReasonPrefix)
	if !ok {
		return ""
	}
	return strings.TrimSuffix(rest, ")")
}

// hygieneEnabledForPR reports whether deterministic diff-hygiene findings are
// active for PR reviews in projectID/repo, respecting a project or repo
// pipeline override that sets diff_hygiene mode to off (WP-2455).
func (s *Service) hygieneEnabledForPR(ctx context.Context, projectID int64, repo string) bool {
	if s.pipelines == nil || projectID <= 0 {
		return true
	}
	resolved, err := s.pipelines.Resolve(ctx, 0, projectID, repo)
	if err != nil {
		s.log.WarnContext(ctx, "resolve pipeline for diff hygiene", "project", projectID, "repo", repo, "err", err)
		return true
	}
	if gate, ok := resolved.Effective.Deterministic["diff_hygiene"]; ok && gate.Mode == pipeline.ModeOff {
		return false
	}
	return true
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
			VerifyReason: hygieneVerifyReasonPrefix + f.Rule + ")",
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

// hygieneRuleKeywords are the phrases a differently-worded LLM claim uses when
// it reports the very defect a deterministic hygiene rule found. They are
// deliberately specific to the defect (not bare "err", "test", "only", "pass",
// "panic", "todo", which match nearly any claim): a missed match only leaves a
// duplicate comment, while a loose one drops a different real finding on the
// same line (WP-2455, comment c10431).
var hygieneRuleKeywords = map[string][]string{
	"focused_test":            {".only", "fdescribe", "fit(", "focused test", "focuses the test", "skips every other test", "skips all other test", "other tests are skipped"},
	"stub":                    {"not implemented", "unimplemented", "stub", "placeholder"},
	"commented_out_assertion": {"commented out", "commented-out", "comments out", "commenting out", "disabled assert"},
	"silent_error_swallow":    {"swallow", "silently ignor", "silently discard", "ignores the error", "ignored error", "discards the error", "empty catch", "empty except", "empty error"},
}

func hygieneClaimMatchesRule(df Finding, claim string) bool {
	low := strings.ToLower(claim)
	for _, kw := range hygieneRuleKeywords[hygieneRuleOf(df)] {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func hygieneFindingMatches(lf, df Finding) bool {
	if !sameFindingFile(lf.File, df.File) {
		return false
	}
	if sameProblem(lf, df) {
		return true
	}
	return df.Line > 0 && lf.Line == df.Line && hygieneClaimMatchesRule(df, lf.Claim)
}

// mergeDeterministicHygiene merges deterministic diff-hygiene findings into the
// LLM findings, dropping any equal-or-lower-severity LLM finding that targets
// the same defect (via hygieneFindingMatches) and keeping the deterministic
// finding so verifyNewIn does not spend a verifier LLM call on VerifyTrusted
// rules. If a matching LLM finding has strictly higher severity (e.g. a
// critical security flaw on an empty error check), the LLM finding is kept to
// be verified and the deterministic finding is returned in deferred so
// uncoveredHygiene can bring it back if the verifier drops the LLM finding.
// Unrelated LLM findings on the same line are preserved untouched (WP-2455).
func mergeDeterministicHygiene(llmFound, detFound []Finding) (merged, deferred []Finding) {
	if len(detFound) == 0 {
		return llmFound, nil
	}
	deferredDet := make([]bool, len(detFound))
	merged = make([]Finding, 0, len(llmFound)+len(detFound))
	for _, lf := range llmFound {
		dropLLM := false
		for i, df := range detFound {
			if !hygieneFindingMatches(lf, df) {
				continue
			}
			if severityRank(lf.Severity) < severityRank(df.Severity) {
				deferredDet[i] = true
			} else {
				dropLLM = true
			}
		}
		if !dropLLM {
			merged = append(merged, lf)
		}
	}
	for i, df := range detFound {
		if deferredDet[i] {
			deferred = append(deferred, df)
		} else {
			merged = append(merged, df)
		}
	}
	return merged, deferred
}

// unraisedHygiene leaves out the deferred findings whose matching LLM finding
// dropRepeated took out of raised (kept is what it left): the defect was
// already raised on the pull request, whatever words the rule uses for it.
func unraisedHygiene(deferred, raised, kept []Finding) []Finding {
	matches := func(in []Finding, df Finding) int {
		n := 0
		for _, f := range in {
			if hygieneFindingMatches(f, df) {
				n++
			}
		}
		return n
	}
	var out []Finding
	for _, df := range deferred {
		if matches(kept, df) == matches(raised, df) {
			out = append(out, df)
		}
	}
	return out
}

// uncoveredHygiene are the deferred deterministic findings that no surviving
// verified LLM finding covers.
func uncoveredHygiene(verified, deferred []Finding) []Finding {
	var out []Finding
	for _, df := range deferred {
		if !slices.ContainsFunc(verified, func(vf Finding) bool { return hygieneFindingMatches(vf, df) }) {
			out = append(out, df)
		}
	}
	return out
}
