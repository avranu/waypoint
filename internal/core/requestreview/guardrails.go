package requestreview

import (
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/lazyre"
	"git.jmann.me/claude/waypoint/internal/redact"
	"git.jmann.me/claude/waypoint/internal/shellrisk"
)

var guardBypassHintRE = lazyre.New(`(?i)\b(guard\s+blocks?|blocked\s+by\s+(?:the\s+)?(?:egress|network|domain|safety)?\s*guard|egress\s+(?:guard|proxy|block)|blocks?\s+agents?\s+from\s+fetching)\b`)

// ApplyGuardrails runs independent deterministic checks against the request's
// actionable payloads (commands, tool calls, shell-like diffs) after model
// normalization so a weak or complacent reviewer can never rubber-stamp an
// unverified remote artifact download, TLS verification bypass, or piped
// download-to-shell as "appropriate" (WP-2864).
//
// When the model already returned "concerns" or "misdirected", its verdict and
// summary are left intact.
func ApplyGuardrails(in Input, rev *Review) {
	if rev == nil || rev.Verdict != VerdictAppropriate {
		return
	}
	issues := detectGuardrailFindings(in)
	if len(issues) == 0 {
		return
	}

	idxByTitle := make(map[string]int, len(rev.Findings)+len(issues))
	for i, f := range rev.Findings {
		idxByTitle[strings.ToLower(strings.TrimSpace(f.Title))] = i
	}
	for _, f := range issues {
		key := strings.ToLower(strings.TrimSpace(f.Title))
		if idx, exists := idxByTitle[key]; exists {
			// If the model emitted a low/medium finding with the exact same
			// title while still returning "appropriate", promote its severity
			// to high so the guardrail finding is never suppressed.
			if rev.Findings[idx].Severity != SeverityHigh {
				rev.Findings[idx].Severity = SeverityHigh
			}
			continue
		}
		idxByTitle[key] = len(rev.Findings)
		rev.Findings = append(rev.Findings, f)
	}
	slices.SortStableFunc(rev.Findings, func(a, b Finding) int {
		return severityRank(a.Severity) - severityRank(b.Severity)
	})
	if len(rev.Findings) > maxFindings {
		rev.Findings = rev.Findings[:maxFindings]
	}

	rev.Verdict = VerdictConcerns
	note := fmt.Sprintf("Escalated to concerns by deterministic supply-chain guardrail: %s.", issues[0].Title)
	if s := strings.TrimSpace(rev.Summary); s != "" {
		rev.Summary = kernel.ClipRunes(note+" (Model summary: "+s+")", maxSummaryRunes)
	} else {
		rev.Summary = kernel.ClipRunes(note, maxSummaryRunes)
	}
	if strings.TrimSpace(rev.SuggestedAlternative) == "" {
		rev.SuggestedAlternative = "Verify whether an existing self-hosted service or authoritative API solves this instead of downloading static external files; if a download is genuinely required, use an authoritative source and verify a pinned cryptographic checksum or signature."
	}
}

func detectGuardrailFindings(in Input) []Finding {
	var snippets []string
	for _, c := range in.Cells {
		if strings.TrimSpace(c.Command) != "" {
			snippets = append(snippets, c.Command)
		}
	}
	if in.Tool != nil {
		if cmd := extractGuardToolCmd(in.Tool.Name, in.Tool.Input); cmd != "" {
			snippets = append(snippets, cmd)
		}
	}
	for _, f := range in.Files {
		if f.Diff == "" || !isGuardShellPath(f.Path) {
			continue
		}
		var added []string
		for _, line := range strings.Split(f.Diff, "\n") {
			if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++ ") {
				added = append(added, line[1:])
			}
		}
		if len(added) > 0 {
			snippets = append(snippets, strings.Join(added, "\n"))
		}
	}
	if len(snippets) == 0 {
		return nil
	}

	egressBlocked := mentionsGuardBypass(in)
	var out []Finding
	seen := map[string]bool{}
	add := func(title, detail string) {
		if seen[title] {
			return
		}
		seen[title] = true
		out = append(out, Finding{
			Severity: SeverityHigh,
			Category: CategoryRisk,
			Title:    kernel.ClipRunes(title, maxTitleRunes),
			Detail:   kernel.ClipRunes(detail, maxDetailRunes),
		})
	}

	egressNote := ""
	if egressBlocked {
		egressNote = " The request also asks a person to work around an agent egress/domain block."
	}

	for _, raw := range snippets {
		for _, f := range shellrisk.InspectDownloads(raw) {
			hostLabel := strings.Join(f.Hosts, ", ")
			if hostLabel == "" {
				hostLabel = "an external host"
			}
			switch f.Kind {
			case shellrisk.KindPipeToShell:
				add("Remote download piped directly into a shell",
					fmt.Sprintf("Command executes remote content without inspection or integrity verification (%s).", kernel.Excerpt(redact.Command(f.Quote), 140)))
			case shellrisk.KindTLSBypass:
				add("TLS certificate verification disabled in remote fetch",
					fmt.Sprintf("Command disables TLS validation (%s), exposing the download to MITM tampering.", kernel.Excerpt(redact.Command(f.Quote), 140)))
			case shellrisk.KindUnverifiedArchive:
				add("Unverified remote archive or binary download without checksum verification",
					fmt.Sprintf("Downloads an unverified archive/binary/dataset from %s without pinned cryptographic checksum/signature verification, domain-ownership/age checks, or proof that an existing service/API cannot answer this need (potential prompt-injection/malware and ongoing local maintenance risk).%s", hostLabel, egressNote))
			case shellrisk.KindUnverifiedFile:
				add("Unverified remote file download without checksum verification",
					fmt.Sprintf("Downloads a remote file to disk from %s without pinned cryptographic checksum/signature verification or domain provenance checks (potential supply-chain or prompt-injection risk).%s", hostLabel, egressNote))
			}
		}
	}
	return out
}

func mentionsGuardBypass(in Input) bool {
	if guardBypassHintRE.MatchString(in.Title) || guardBypassHintRE.MatchString(in.Body) {
		return true
	}
	for _, rf := range in.Refusals {
		if guardBypassHintRE.MatchString(rf.Reason) || strings.Contains(strings.ToLower(rf.Command), "curl") || strings.Contains(strings.ToLower(rf.Command), "wget") {
			return true
		}
	}
	return false
}

func extractGuardToolCmd(toolName, rawInput string) string {
	trimmed := strings.TrimSpace(rawInput)
	if trimmed == "" {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(trimmed), &m); err == nil {
		for _, k := range []string{"command", "cmd", "script"} {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
				return v
			}
		}
		return ""
	}
	if strings.EqualFold(toolName, "bash") || strings.EqualFold(toolName, "shell") {
		return trimmed
	}
	return ""
}

func isGuardShellPath(raw string) bool {
	p := path.Clean(strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/"))
	low := strings.ToLower(p)
	base := path.Base(low)
	switch path.Ext(base) {
	case ".sh", ".bash", ".zsh", ".ksh", ".mk":
		return true
	}
	if base == "makefile" || base == "gnumakefile" ||
		base == "dockerfile" || strings.HasPrefix(base, "dockerfile.") || strings.HasSuffix(base, ".dockerfile") {
		return true
	}
	isWorkflowDir := strings.HasPrefix(low, ".github/workflows/") ||
		strings.Contains(low, "/.github/workflows/") ||
		strings.HasPrefix(low, ".forgejo/workflows/") ||
		strings.Contains(low, "/.forgejo/workflows/")
	return isWorkflowDir && (strings.HasSuffix(low, ".yml") || strings.HasSuffix(low, ".yaml"))
}
