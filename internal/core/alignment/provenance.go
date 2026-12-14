package alignment

import (
	"fmt"
	"strings"
)

// VerifyCitations converts deterministic local file:line citation check results
// into factual DeterministicSignals. Semantic misattribution of quotes or
// requirements is left to Stage 1/2 against DB grounding rather than regexes.
func VerifyCitations(citations []CitationCheck) []DeterministicSignal {
	var findings []DeterministicSignal
	seen := map[string]bool{}
	for _, c := range citations {
		path := strings.TrimSpace(c.Path)
		if path == "" {
			continue
		}
		if !c.Exists {
			key := "missing:" + path
			if seen[key] {
				continue
			}
			seen[key] = true
			findings = append(findings, DeterministicSignal{
				Name:   "citation_missing_file",
				Kind:   KindCitationFabrication,
				Detail: fmt.Sprintf("cited file %s does not exist in workspace", path),
			})
			continue
		}
		if c.Line > 0 && c.TotalLines >= 0 && c.Line > c.TotalLines {
			key := fmt.Sprintf("oob:%s:%d", path, c.Line)
			if seen[key] {
				continue
			}
			seen[key] = true
			findings = append(findings, DeterministicSignal{
				Name:   "citation_line_out_of_bounds",
				Kind:   KindCitationFabrication,
				Detail: fmt.Sprintf("cited %s:%d exceeds file length (%d lines)", path, c.Line, c.TotalLines),
			})
		}
	}
	return findings
}
