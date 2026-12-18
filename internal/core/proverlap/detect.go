package proverlap

import (
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
)

// hunkProximity is how close two modified hunks in the same file must be (in
// base-file lines) to count as a likely merge conflict.
const hunkProximity = 3

var lockfileNames = map[string]bool{
	"go.sum":            true,
	"package-lock.json": true,
	"pnpm-lock.yaml":    true,
	"yarn.lock":         true,
	"cargo.lock":        true,
	"poetry.lock":       true,
	"uv.lock":           true,
	"gemfile.lock":      true,
	"composer.lock":     true,
}

// IsLockfile reports whether p is a dependency lockfile whose overlap alone
// (without other files or relations) shouldn't trigger architectural
// reconciliation.
func IsLockfile(p string) bool {
	base := strings.ToLower(path.Base(strings.TrimSpace(p)))
	return lockfileNames[base]
}

// isExplicitStackRelation reports whether an issue relation kind implies the
// two PRs should not develop independently unstacked against the same base.
func isExplicitStackRelation(kind string) bool {
	switch kind {
	case "blocks", "follows", "parent", "duplicates", "supersedes":
		return true
	default:
		return false
	}
}

// DetectOverlap deterministically analyzes whether two unstacked open/draft PRs
// targeting the same base branch overlap or conflict. Returns nil when there is
// no actionable overlap signal.
func DetectOverlap(a, b PRSummary, relations []RelationSignal, diffA, diffB string) *OverlapSignal {
	if a.ID == 0 || b.ID == 0 || a.ID == b.ID {
		return nil
	}
	// Already stacked on each other: nothing to detect.
	if (a.HeadRef != "" && b.BaseRef == a.HeadRef) || (b.HeadRef != "" && a.BaseRef == b.HeadRef) {
		return nil
	}
	// Only compare PRs targeting the same base branch.
	if a.BaseRef == "" || b.BaseRef == "" || a.BaseRef != b.BaseRef {
		return nil
	}

	shared := sharedPaths(a.Files, b.Files)
	nonLockShared := 0
	for _, p := range shared {
		if !IsLockfile(p) {
			nonLockShared++
		}
	}

	var explicitRels []RelationSignal
	hasRelates := false
	for _, r := range relations {
		if isExplicitStackRelation(r.Kind) {
			explicitRels = append(explicitRels, r)
		} else if r.Kind == "relates" {
			hasRelates = true
		}
	}

	var hunkConflicts []HunkConflict
	var conflictFiles []string
	if len(shared) > 0 && diffA != "" && diffB != "" {
		hunkConflicts = DetectHunkConflicts(diffA, diffB)
		for _, hc := range hunkConflicts {
			if !slices.Contains(conflictFiles, hc.Path) {
				conflictFiles = append(conflictFiles, hc.Path)
			}
		}
		slices.Sort(conflictFiles)
	}

	var reasons []string
	if len(explicitRels) > 0 {
		reasons = append(reasons, ReasonExplicitRelation)
	}
	if len(conflictFiles) > 0 {
		reasons = append(reasons, ReasonHunkConflict)
	}
	if nonLockShared > 0 || len(shared) >= 2 {
		reasons = append(reasons, ReasonFileOverlap)
	} else if len(shared) > 0 && hasRelates {
		reasons = append(reasons, ReasonRelatesOverlap)
	}
	forgeConflict := (a.Mergeable != nil && !*a.Mergeable) || (b.Mergeable != nil && !*b.Mergeable)
	if forgeConflict && (len(shared) > 0 || len(explicitRels) > 0) {
		reasons = append(reasons, ReasonForgeConflict)
	}

	if len(reasons) == 0 {
		return nil
	}

	sev := SeverityLow
	switch {
	case len(conflictFiles) > 0 || (len(explicitRels) > 0 && len(shared) > 0) || nonLockShared >= 3:
		sev = SeverityHigh
	case len(explicitRels) > 0 || nonLockShared >= 1 || forgeConflict:
		sev = SeverityMedium
	}

	parentID, childID, orderNote := SuggestStackOrder(a, b, relations)

	return &OverlapSignal{
		Severity:           sev,
		Reasons:            reasons,
		SharedFiles:        shared,
		ConflictFiles:      conflictFiles,
		HunkConflicts:      hunkConflicts,
		Relations:          relations,
		SuggestedParentID:  parentID,
		SuggestedChildID:   childID,
		SuggestedOrderNote: orderNote,
	}
}

// SuggestStackOrder picks a natural (parent, child) stacking order for two
// overlapping PRs using explicit directional issue relations first, then PR
// progress (approved gate > open over draft > green CI > earlier opened > lower
// PR number).
func SuggestStackOrder(a, b PRSummary, relations []RelationSignal) (parentID, childID int64, reason string) {
	// 1. Directional issue relations:
	//    - A blocks B   => A is parent, B stacks on A
	//    - B follows A  => A is parent, B stacks on A (SourcePR=B, TargetPR=A)
	//    - A is parent of B => A is parent, B stacks on A (SourcePR=B, TargetPR=A for parent? We normalize on Kind)
	// Convention in RelationSignal:
	//   blocks: SourceIssue blocks TargetIssue  => SourcePRID should land first (parent)
	//   follows: SourceIssue follows TargetIssue => TargetPRID should land first (parent)
	//   parent: SourceIssue has parent TargetIssue => TargetPRID should land first (parent)
	//   supersedes: SourceIssue supersedes TargetIssue => SourcePRID takes precedence
	aFirstVotes, bFirstVotes := 0, 0
	var aWhy, bWhy string
	for _, r := range relations {
		var wantParent int64
		switch r.Kind {
		case "blocks":
			wantParent = r.SourcePRID
		case "follows", "parent":
			wantParent = r.TargetPRID
		}
		switch wantParent {
		case a.ID:
			aFirstVotes++
			if aWhy == "" {
				aWhy = r.Summary
			}
		case b.ID:
			bFirstVotes++
			if bWhy == "" {
				bWhy = r.Summary
			}
		}
	}
	if aFirstVotes > bFirstVotes {
		return a.ID, b.ID, aWhy
	}
	if bFirstVotes > aFirstVotes {
		return b.ID, a.ID, bWhy
	}

	// 2. Review gate approved wins.
	aApproved := a.GateState == "approved"
	bApproved := b.GateState == "approved"
	if aApproved != bApproved {
		if aApproved {
			return a.ID, b.ID, fmt.Sprintf("#%d already passed review gate", a.Number)
		}
		return b.ID, a.ID, fmt.Sprintf("#%d already passed review gate", b.Number)
	}

	// 3. Ready (open) PR precedes draft PR.
	aReady := a.State == "open"
	bReady := b.State == "open"
	if aReady != bReady {
		if aReady {
			return a.ID, b.ID, fmt.Sprintf("#%d is open while #%d is draft", a.Number, b.Number)
		}
		return b.ID, a.ID, fmt.Sprintf("#%d is open while #%d is draft", b.Number, a.Number)
	}

	// 4. Passing CI precedes failing/pending CI.
	aGreen := a.CIState == "success"
	bGreen := b.CIState == "success"
	if aGreen != bGreen {
		if aGreen {
			return a.ID, b.ID, fmt.Sprintf("#%d has green CI", a.Number)
		}
		return b.ID, a.ID, fmt.Sprintf("#%d has green CI", b.Number)
	}

	// 5. Earlier opened PR precedes later opened PR.
	if a.OpenedAt != nil && b.OpenedAt != nil && !a.OpenedAt.Equal(*b.OpenedAt) {
		if a.OpenedAt.Before(*b.OpenedAt) {
			return a.ID, b.ID, fmt.Sprintf("#%d was opened earlier", a.Number)
		}
		return b.ID, a.ID, fmt.Sprintf("#%d was opened earlier", b.Number)
	}

	// 6. Lower PR number tie-breaker.
	if a.Number <= b.Number {
		return a.ID, b.ID, fmt.Sprintf("#%d has the earlier PR number", a.Number)
	}
	return b.ID, a.ID, fmt.Sprintf("#%d has the earlier PR number", b.Number)
}

func sharedPaths(a, b []string) []string {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	set := make(map[string]bool, len(a))
	for _, p := range a {
		if p = cleanPath(p); p != "" {
			set[p] = true
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, p := range b {
		p = cleanPath(p)
		if p != "" && set[p] && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

func cleanPath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.TrimPrefix(p, "a/")
	p = strings.TrimPrefix(p, "b/")
	return p
}

type lineSpan struct {
	start int
	end   int
}

func (s lineSpan) label() string {
	if s.end <= s.start {
		return fmt.Sprintf("L%d", s.start)
	}
	return fmt.Sprintf("L%d-L%d", s.start, s.end)
}

func spansConflict(a, b lineSpan) bool {
	return a.start <= b.end+hunkProximity && b.start <= a.end+hunkProximity
}

// DetectHunkConflicts parses two unified diffs against a common base and
// reports files where both PRs modify overlapping or near-adjacent base-file
// line ranges (within hunkProximity lines). Pure Go, zero external git exec.
func DetectHunkConflicts(diffA, diffB string) []HunkConflict {
	hunksA := parseDiffHunks(diffA)
	hunksB := parseDiffHunks(diffB)
	if len(hunksA) == 0 || len(hunksB) == 0 {
		return nil
	}
	var paths []string
	for p := range hunksA {
		if _, ok := hunksB[p]; ok {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)

	var out []HunkConflict
	for _, p := range paths {
		spansA := hunksA[p]
		spansB := hunksB[p]
		matched := false
		for _, sa := range spansA {
			for _, sb := range spansB {
				if spansConflict(sa, sb) {
					out = append(out, HunkConflict{
						Path:    p,
						RangeA:  sa.label(),
						RangeB:  sb.label(),
						Overlap: sa.start <= sb.end && sb.start <= sa.end,
					})
					matched = true
					break
				}
			}
			if matched {
				break
			}
		}
	}
	return out
}

func parseDiffHunks(diff string) map[string][]lineSpan {
	out := map[string][]lineSpan{}
	var curFile string
	for line := range strings.SplitSeq(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			curFile = parseGitDiffPath(line)
		case strings.HasPrefix(line, "+++ "):
			p := strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
			if p != "/dev/null" {
				curFile = cleanPath(p)
			}
		case strings.HasPrefix(line, "--- "):
			if curFile == "" {
				p := strings.TrimSpace(strings.TrimPrefix(line, "--- "))
				if p != "/dev/null" {
					curFile = cleanPath(p)
				}
			}
		case strings.HasPrefix(line, "@@ ") && curFile != "":
			if sp, ok := parseHunkOldSpan(line); ok {
				out[curFile] = append(out[curFile], sp)
			}
		}
	}
	return out
}

func parseGitDiffPath(header string) string {
	// diff --git a/foo/bar.go b/foo/bar.go
	rest := strings.TrimPrefix(header, "diff --git ")
	idx := strings.Index(rest, " b/")
	if idx < 0 {
		return ""
	}
	return cleanPath(rest[idx+3:])
}

func parseHunkOldSpan(line string) (lineSpan, bool) {
	// @@ -oldStart,oldCount +newStart,newCount @@ ...
	if !strings.HasPrefix(line, "@@ -") {
		return lineSpan{}, false
	}
	rest := line[4:]
	spIdx := strings.IndexByte(rest, ' ')
	if spIdx <= 0 {
		return lineSpan{}, false
	}
	oldPart := rest[:spIdx]
	startStr, countStr, hasComma := strings.Cut(oldPart, ",")
	start, err := strconv.Atoi(startStr)
	if err != nil {
		return lineSpan{}, false
	}
	count := 1
	if hasComma {
		count, err = strconv.Atoi(countStr)
		if err != nil {
			return lineSpan{}, false
		}
	}
	if start == 0 && count == 0 {
		// Both PRs creating the same new file at line 0 is an exact add/add conflict.
		return lineSpan{start: 0, end: 0}, true
	}
	end := start
	if count > 1 {
		end = start + count - 1
	}
	return lineSpan{start: start, end: end}, true
}
