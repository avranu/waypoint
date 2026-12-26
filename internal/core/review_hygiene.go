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
// the ones whose match is exact, left for the verifier for "stub".
//
// They are raised next to what the models find, and nothing decides that a
// model's finding and a rule's are one defect: position, wording and the
// model's own word for it were each tried, and each lost real findings
// (WP-2455). Reviewers are told what the rules found instead (ruleHitsSection);
// one that repeats it anyway costs a second comment.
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

// ruleHitsSection tells a reviewer what the rules found, so it doesn't repeat it.
func ruleHitsSection(hits []Finding) string {
	return ruleHitsSectionBounded(hits, 0)
}

func ruleHitsSectionBounded(hits []Finding, maxBytes int) string {
	if len(hits) == 0 {
		return ""
	}
	var b strings.Builder
	for i, h := range hits {
		line := fmt.Sprintf("- (%s) %s\n", h.Severity, oneLine(h.Claim))
		if maxBytes > 0 && b.Len()+len(line) > maxBytes {
			fmt.Fprintf(&b, "… (%d more rule findings omitted)\n", len(hits)-i)
			break
		}
		b.WriteString(line)
	}
	return fmt.Sprintf(promptRuleHits, untrusted(b.String()))
}
