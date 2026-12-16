package core

import (
	"context"
	"fmt"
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
// the ones whose match is exact, left for the verifier for "stub". Each one's
// RuleHit is its own number, from 1, which reviewers cite it by.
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
			RuleHit:      len(out) + 1,
		})
	}
	return out
}

// A model's finding and a rule's are one defect only when the reviewer says so:
// it is shown what the rules found (ruleHitsSection) and gives the number of
// the one it repeats (Finding.RuleHit). That number stays on the finding as
// reviewers are merged and the verifier rewords it. Nothing here compares
// claims: with no number both are kept, as a duplicate comment costs less than
// a lost finding (WP-2455, c10431, c10475, audit 4797.1).

// hitsIn are the rules' findings in files.
func hitsIn(hits []Finding, files []fileDiff) []Finding {
	var out []Finding
	for _, h := range hits {
		if slices.ContainsFunc(files, func(fd fileDiff) bool { return fd.path == h.File }) {
			out = append(out, h)
		}
	}
	return out
}

// ruleHitsSection lists the rules' findings for a reviewer, by number.
func ruleHitsSection(hits []Finding) string {
	if len(hits) == 0 {
		return promptNoRuleHits
	}
	var b strings.Builder
	for _, h := range hits {
		fmt.Fprintf(&b, "%d. (%s) %s\n", h.RuleHit, h.Severity, oneLine(h.Claim))
	}
	return fmt.Sprintf(promptRuleHits, untrusted(b.String()))
}

// linkRuleHit checks the number a reviewer gave f: one that names no rule
// finding, or one elsewhere than f, is cleared. repeats is whether f adds
// nothing to the rule's finding, being no more severe.
func linkRuleHit(f Finding, hits []Finding) (linked Finding, repeats bool) {
	n := f.RuleHit
	f.RuleHit = 0
	if n < 1 || n > len(hits) {
		return f, false
	}
	h := hits[n-1]
	if h.File != f.File && !strings.HasSuffix(h.File, "/"+f.File) {
		return f, false
	}
	if d := h.Line - f.Line; d > verifyAgreedLines || d < -verifyAgreedLines {
		return f, false
	}
	f.RuleHit = n
	return f, severityRank(f.Severity) >= severityRank(h.Severity)
}

// countHit is how many of in are linked to rule finding n.
func countHit(in []Finding, n int) int {
	c := 0
	for _, f := range in {
		if f.RuleHit == n {
			c++
		}
	}
	return c
}

// mergeDeterministicHygiene adds the rules' findings to the model's. One that
// a more severe model finding is linked to (linkRuleHit left out the others)
// is returned in deferred instead: the model's is verified first, and
// uncoveredHygiene brings the rule's back if that doesn't stand.
func mergeDeterministicHygiene(llmFound, detFound []Finding) (merged, deferred []Finding) {
	merged = slices.Clone(llmFound)
	for _, df := range detFound {
		if countHit(llmFound, df.RuleHit) > 0 {
			deferred = append(deferred, df)
		} else {
			merged = append(merged, df)
		}
	}
	return merged, deferred
}

// unraisedHygiene leaves out the deferred findings whose linked model finding
// dropRepeated took out of raised (kept is what it left): the defect was
// already raised on the pull request, whatever words the rule uses for it.
func unraisedHygiene(deferred, raised, kept []Finding) []Finding {
	var out []Finding
	for _, df := range deferred {
		if countHit(kept, df.RuleHit) == countHit(raised, df.RuleHit) {
			out = append(out, df)
		}
	}
	return out
}

// uncoveredHygiene are the deferred findings no verified model finding covers:
// none linked to it is left, or the verifier made it less severe than the
// rule's, which could then fall under the least severity posted.
func uncoveredHygiene(verified, deferred []Finding) []Finding {
	var out []Finding
	for _, df := range deferred {
		if !slices.ContainsFunc(verified, func(vf Finding) bool {
			return vf.RuleHit == df.RuleHit && severityRank(vf.Severity) <= severityRank(df.Severity)
		}) {
			out = append(out, df)
		}
	}
	return out
}

// restoreHygiene adds the rules' findings that came back to found, in place of
// the model findings linked to them.
func restoreHygiene(found, back []Finding) []Finding {
	out := make([]Finding, 0, len(found)+len(back))
	for _, f := range found {
		if f.RuleHit == 0 || countHit(back, f.RuleHit) == 0 {
			out = append(out, f)
		}
	}
	return append(out, back...)
}
