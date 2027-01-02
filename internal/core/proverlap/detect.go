package proverlap

import (
	"crypto/sha256"
	"encoding/hex"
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
	"go.sum":              true,
	"package-lock.json":   true,
	"npm-shrinkwrap.json": true,
	"pnpm-lock.yaml":      true,
	"yarn.lock":           true,
	"cargo.lock":          true,
	"poetry.lock":         true,
	"uv.lock":             true,
	"gemfile.lock":        true,
	"composer.lock":       true,
}

var noiseSuffixes = []string{
	".min.js", ".min.mjs", ".min.css", ".map", ".svg", ".snap",
	"_generated.go", ".pb.go", "_pb2.py", ".pb.ts",
}

var testFileSuffixes = []string{
	"_test.go",
	".test.ts", ".test.tsx", ".test.js", ".test.jsx",
	".spec.ts", ".spec.tsx", ".spec.js", ".spec.jsx",
	"_test.py",
}

// IsLockfile reports whether p is a dependency lockfile whose overlap alone
// (without other files or relations) shouldn't trigger architectural
// reconciliation or hunk-conflict detection.
func IsLockfile(p string) bool {
	norm := strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	if norm == "" {
		return false
	}
	base := strings.ToLower(path.Base(norm))
	return lockfileNames[base] || strings.HasSuffix(base, ".lock") || strings.HasSuffix(base, ".lockb")
}

// IsNoisePath reports whether p is a lockfile or generated/compiled/asset file
// that should not count toward disjoint multi-file overlap signals on its own
// (WP-2674 / WP-2730). Real hunk conflicts are checked on every non-lockfile
// path (never dropped by IsNoisePath), and migrations, secrets (*.sops.*), and
// vendored code are intentionally excluded so edits to them are never hidden.
func IsNoisePath(p string) bool {
	norm := strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	if norm == "" {
		return false
	}
	if IsLockfile(norm) {
		return true
	}
	lower := strings.ToLower(norm)
	base := path.Base(lower)
	for _, suffix := range noiseSuffixes {
		if strings.HasSuffix(base, suffix) {
			return true
		}
	}
	if strings.Contains(base, ".generated.") || strings.HasPrefix(base, "zz_generated") {
		return true
	}
	dir := path.Dir(lower)
	if dir != "." && dir != "/" {
		for seg := range strings.SplitSeq(dir, "/") {
			switch seg {
			case "generated", "__generated__", "dist":
				return true
			}
		}
	}
	return false
}

// IsTestFile reports whether p is a recognized test file by basename convention.
func IsTestFile(p string) bool {
	norm := strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	if norm == "" {
		return false
	}
	base := strings.ToLower(path.Base(norm))
	for _, suffix := range testFileSuffixes {
		if strings.HasSuffix(base, suffix) {
			return true
		}
	}
	return strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py")
}

// ProductionDiffHash computes a deterministic SHA-256 hex digest over ALL
// non-test, non-noise, non-lockfile file diff sections AND all sharedFiles
// (including shared test files) in both diffA and diffB. Both oldPath and
// newPath of renames are checked so renaming a production file to a test/noise
// file is never skipped. Returns "" when either diff is empty, contains
// unparsed sections, or has a collapsed non-skipped section lacking hunks and
// blob hashes (fail-closed, e.g. GitLab collapsed diffs).
func ProductionDiffHash(sharedFiles []string, diffA, diffB string) string {
	if strings.TrimSpace(diffA) == "" || strings.TrimSpace(diffB) == "" {
		return ""
	}
	sharedSet := make(map[string]bool, len(sharedFiles))
	for _, sf := range sharedFiles {
		if sf = strings.TrimSpace(sf); sf != "" {
			sharedSet[sf] = true
		}
	}
	isIgnorable := func(p string) bool {
		if p == "" {
			return true
		}
		if sharedSet[p] {
			return false
		}
		return IsTestFile(p) || IsNoisePath(p) || IsLockfile(p)
	}
	hasBodyOrBlob := func(text string) bool {
		return strings.Contains(text, "\n@@ ") || strings.Contains(text, "\nindex ")
	}
	collectProd := func(diff string) (map[string]string, bool) {
		sections := splitDiffSections(diff)
		if len(sections) == 0 {
			return nil, false
		}
		out := map[string]string{}
		for _, sec := range sections {
			t := strings.TrimRight(sec.text, "\n")
			if t == "" {
				continue
			}
			// Fail closed on unparsed sections (pure renames/binary/mode-only
			// without ---/+++ headers) so we never silently ignore a file change.
			if sec.path == "" {
				return nil, false
			}
			// Skip only when EVERY non-empty side (oldPath and newPath) is a
			// non-shared test/noise/lockfile.
			if isIgnorable(sec.oldPath) && isIgnorable(sec.newPath) && isIgnorable(sec.path) {
				continue
			}
			// Fail closed on collapsed diffs (e.g. GitLab empty d.Diff) that
			// emit only file headers with neither hunks nor git index blobs.
			if !hasBodyOrBlob(t) {
				return nil, false
			}
			key := sec.path
			if sec.oldPath != "" && sec.newPath != "" && sec.oldPath != sec.newPath {
				key = sec.oldPath + "->" + sec.newPath
			}
			if prev, ok := out[key]; ok {
				out[key] = prev + "\n" + t
			} else {
				out[key] = t
			}
		}
		return out, true
	}
	secA, okA := collectProd(diffA)
	secB, okB := collectProd(diffB)
	if !okA || !okB || (len(secA) == 0 && len(secB) == 0) {
		return ""
	}
	writeSide := func(h interface{ Write([]byte) (int, error) }, label string, m map[string]string) {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		fmt.Fprintf(h, "%s:%d\n", label, len(keys))
		for _, k := range keys {
			v := m[k]
			fmt.Fprintf(h, "file:%d:%s:%d:%s\n", len(k), k, len(v), v)
		}
	}
	h := sha256.New()
	writeSide(h, "A", secA)
	writeSide(h, "B", secB)
	return hex.EncodeToString(h.Sum(nil))
}

// HasCandidateSharedFiles reports whether a and b share at least one
// non-lockfile path whose diffs should be checked for real hunk conflicts.
func HasCandidateSharedFiles(a, b []string) bool {
	for _, p := range sharedPaths(a, b) {
		if !IsLockfile(p) {
			return true
		}
	}
	return false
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
	nonNoiseShared := 0
	nonTestNonNoiseShared := 0
	for _, p := range shared {
		if !IsLockfile(p) {
			nonLockShared++
		}
		if !IsNoisePath(p) {
			nonNoiseShared++
			if !IsTestFile(p) {
				nonTestNonNoiseShared++
			}
		}
	}
	isMultiFileOverlap := nonNoiseShared >= 3 || (nonNoiseShared >= 2 && nonTestNonNoiseShared >= 2)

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
	hasUnprovenShared := false
	if nonLockShared > 0 && diffA != "" && diffB != "" {
		filesA := parseDiffFiles(diffA)
		filesB := parseDiffFiles(diffB)
		for _, hc := range detectHunkConflictsParsed(filesA, filesB) {
			if IsLockfile(hc.Path) {
				continue
			}
			hunkConflicts = append(hunkConflicts, hc)
			if !slices.Contains(conflictFiles, hc.Path) {
				conflictFiles = append(conflictFiles, hc.Path)
			}
		}
		slices.Sort(conflictFiles)
		// Pure unified diffs cannot prove two hunks are disjoint when the two
		// PRs branched from different base versions of the same file (an
		// intervening base commit may have shifted line numbers or edited a
		// context line, or the hunks may have only short lines — 5981.2). Never
		// suppress a single shared non-noise file unless both diffs name the
		// same base blob (GitLab's may name none — 5990.1) or both PRs leave the
		// file with identical final content. A diff that doesn't show the file's
		// change (GitLab leaves out collapsed and too-large ones) proves nothing.
		for _, p := range shared {
			if IsNoisePath(p) {
				continue
			}
			fa, okA := filesA[p]
			fb, okB := filesB[p]
			if fa.noContent || fb.noContent || (okA && okB && filesHaveIdenticalResult(fa, fb)) {
				continue
			}
			if !okA || !okB || !sameKnownBase(fa.oldBlob, fb.oldBlob) {
				hasUnprovenShared = true
				break
			}
		}
	}

	forgeConflict := (a.Mergeable != nil && !*a.Mergeable) || (b.Mergeable != nil && !*b.Mergeable)
	var reasons []string
	if len(explicitRels) > 0 {
		reasons = append(reasons, ReasonExplicitRelation)
	}
	if len(conflictFiles) > 0 {
		reasons = append(reasons, ReasonHunkConflict)
	}
	if len(conflictFiles) > 0 || (nonNoiseShared > 0 && (len(explicitRels) > 0 || forgeConflict || isMultiFileOverlap || hasUnprovenShared)) {
		reasons = append(reasons, ReasonFileOverlap)
	} else if len(shared) > 0 && hasRelates {
		reasons = append(reasons, ReasonRelatesOverlap)
	}
	if forgeConflict && (nonNoiseShared > 0 || len(explicitRels) > 0) {
		reasons = append(reasons, ReasonForgeConflict)
	}

	if len(reasons) == 0 {
		return nil
	}

	sev := SeverityLow
	switch {
	case len(conflictFiles) > 0 || (len(explicitRels) > 0 && nonNoiseShared > 0) || nonNoiseShared >= 3:
		sev = SeverityHigh
	case len(explicitRels) > 0 || isMultiFileOverlap || hasUnprovenShared || (forgeConflict && nonNoiseShared > 0):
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
	//   supersedes: SourceIssue supersedes TargetIssue => SourcePRID takes precedence (parent)
	aFirstVotes, bFirstVotes := 0, 0
	var aWhy, bWhy string
	for _, r := range relations {
		var wantParent int64
		switch r.Kind {
		case "blocks", "supersedes":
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

// sharedPaths is the files both pull requests change. The lists are plain
// repo-relative paths (PRSummary.Files), so nothing is stripped from them: a
// diff's a/ and b/ prefixes belong to diff headers only, and a real top-level
// a/ or b/ directory keeps its name.
func sharedPaths(a, b []string) []string {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	set := make(map[string]bool, len(a))
	for _, p := range a {
		if p = strings.TrimSpace(p); p != "" {
			set[p] = true
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, p := range b {
		p = strings.TrimSpace(p)
		if p != "" && set[p] && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

// diffSidePath is the repo-relative path a "--- a/P" or "+++ b/P" header
// names, given what follows the marker and that side's prefix ("a/" or "b/").
// Only that one prefix comes off, once, so a/b/foo.go under "--- " stays
// b/foo.go. It returns "" for /dev/null, the side a created or deleted file
// doesn't have.
func diffSidePath(rest, prefix string) string {
	p := strings.TrimRight(rest, "\r")
	if strings.HasPrefix(p, `"`) {
		// git quotes a name holding a tab, newline, quote or non-ASCII byte.
		if end := strings.LastIndexByte(p, '"'); end > 0 {
			if un, err := strconv.Unquote(p[:end+1]); err == nil {
				p = un
			}
		}
	} else if i := strings.IndexByte(p, '\t'); i >= 0 {
		// A tab ends an unquoted name: git adds one after a name with a space
		// in it, and plain diff puts the file's timestamp after one.
		p = p[:i]
	}
	if p == "/dev/null" {
		return ""
	}
	return strings.TrimPrefix(p, prefix)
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

// DetectHunkConflicts parses two unified diffs and reports files where both
// PRs change overlapping or near-adjacent lines (within hunkProximity lines).
// When both diffs include git "index <old>..<new>" headers with matching base
// blobs (or when index headers are omitted, or both diffs add the same new
// file), old-side base-file line ranges are compared directly. When the two
// PRs' diffs were taken against different base blobs (the base branch moved
// earlier in the file between their merge bases), raw line numbers are offset
// and cannot be trusted directly; in that case two hunks are compared only if
// their base-file text lines up (see alignedSpans), which gives the offset.
// Files both PRs leave with the same content never conflict.
// Pure Go, zero external git exec.
func DetectHunkConflicts(diffA, diffB string) []HunkConflict {
	return detectHunkConflictsParsed(parseDiffFiles(diffA), parseDiffFiles(diffB))
}

func detectHunkConflictsParsed(filesA, filesB map[string]parsedDiffFile) []HunkConflict {
	if len(filesA) == 0 || len(filesB) == 0 {
		return nil
	}
	var paths []string
	for p := range filesA {
		if _, ok := filesB[p]; ok {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)

	var out []HunkConflict
	for _, p := range paths {
		fa := filesA[p]
		fb := filesB[p]
		if fa.noContent || fb.noContent {
			continue
		}
		if hc, ok := detectFileHunkConflict(p, fa, fb); ok {
			out = append(out, hc)
		}
	}
	return out
}

// filesHaveIdenticalResult reports whether both PRs provably leave the file in
// the same final state (exact matching new blob hash, or both deleting it), in
// which case git merges the file cleanly without conflict (c11810, 5980.2).
func filesHaveIdenticalResult(fa, fb parsedDiffFile) bool {
	if fa.deleted && fb.deleted {
		return true
	}
	if fa.newBlob == "" || fb.newBlob == "" {
		return false
	}
	if isZeroBlob(fa.newBlob) && isZeroBlob(fb.newBlob) {
		return true
	}
	// Require exact equality (not prefix matching) for final blobs: git lengthens
	// an abbreviated hash specifically to disambiguate a prefix collision with a
	// different object (5980.2).
	return fa.newBlob == fb.newBlob
}

func detectFileHunkConflict(path string, fa, fb parsedDiffFile) (HunkConflict, bool) {
	// Both sides leaving the same content (or both deleting the file) merges
	// cleanly, binary or not (c11810).
	if filesHaveIdenticalResult(fa, fb) {
		return HunkConflict{}, false
	}
	// Binary files cannot be 3-way merged by git, so different changes to the
	// same binary file (or converting between binary and text) always conflict
	// even though unified diffs emit no @@ hunks for binary payloads (c11695).
	if fa.binary || fb.binary {
		return HunkConflict{
			Path:    path,
			RangeA:  "binary",
			RangeB:  "binary",
			Overlap: true,
		}, true
	}
	if lineNumbersComparable(fa, fb) {
		for _, ha := range fa.hunks {
			for _, sa := range ha.spans {
				for _, hb := range fb.hunks {
					for _, sb := range hb.spans {
						if spansConflict(sa, sb) {
							return HunkConflict{
								Path:    path,
								RangeA:  sa.label(),
								RangeB:  sb.label(),
								Overlap: spansIntersect(sa, sb),
							}, true
						}
					}
				}
			}
		}
		return HunkConflict{}, false
	}
	// Different base blobs: line numbers may be shifted by intervening commits
	// on the base branch.
	for _, ha := range fa.hunks {
		for _, hb := range fb.hunks {
			sa, sb, offset, ok := alignedSpans(ha, hb)
			if ok {
				return HunkConflict{
					Path:    path,
					RangeA:  sa.label(),
					RangeB:  sb.label(),
					Overlap: spansIntersect(sa, sb.shift(offset)),
				}, true
			}
		}
	}
	return HunkConflict{}, false
}

// lineNumbersComparable reports whether two diffs of one file may be compared by
// line number. When either names no base blob, the text both quote decides: a
// line that differs between them at the same number shows two bases (6000.2).
func lineNumbersComparable(fa, fb parsedDiffFile) bool {
	if fa.oldBlob != "" && fb.oldBlob != "" {
		return blobsCompatible(fa.oldBlob, fb.oldBlob)
	}
	for _, ha := range fa.hunks {
		for _, hb := range fb.hunks {
			for n := max(ha.first, hb.first); n < min(ha.first+len(ha.old), hb.first+len(hb.old)); n++ {
				if ha.old[n-ha.first] != hb.old[n-hb.first] {
					return false
				}
			}
		}
	}
	return true
}

func spansIntersect(a, b lineSpan) bool {
	return a.start <= b.end && b.start <= a.end
}

func (s lineSpan) shift(by int) lineSpan {
	return lineSpan{start: s.start + by, end: s.end + by}
}

// sameKnownBase reports whether both diffs name their base blob and it is the
// same one, so their line numbers count in the same file.
func sameKnownBase(a, b string) bool {
	return a != "" && b != "" && blobsCompatible(a, b)
}

// blobsCompatible reports whether two base blobs may be the same: a diff that
// names none (GitLab's) could be of any base.
func blobsCompatible(a, b string) bool {
	if a == "" || b == "" {
		return true
	}
	za, zb := isZeroBlob(a), isZeroBlob(b)
	if za || zb {
		return za && zb
	}
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

func isZeroBlob(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r != '0' {
			return false
		}
	}
	return true
}

// parseIndexBlobs reads "index <old>..<new>[ <mode>]"; a side that isn't a hex
// hash comes back as "".
func parseIndexBlobs(line string) (oldBlob, newBlob string) {
	rest := strings.TrimPrefix(strings.TrimRight(line, "\r"), "index ")
	if sp := strings.IndexByte(rest, ' '); sp >= 0 {
		rest = rest[:sp]
	}
	oldBlob, newBlob, ok := strings.Cut(rest, "..")
	if !ok {
		return "", ""
	}
	blob := func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		if !isHex(s) {
			return ""
		}
		return s
	}
	return blob(oldBlob), blob(newBlob)
}

// distinctiveAnchor returns a normalized non-trivial source line suitable for
// telling one place in a file from another, or "" for boilerplate/short lines
// (braces, blank lines, bare returns).
func distinctiveAnchor(line string) string {
	s := normalizeLine(line)
	if len(s) < 10 {
		return ""
	}
	switch s {
	case "if err != nil {", "return nil", "return err", "return nil, err", "return nil, nil":
		return ""
	}
	return s
}

func normalizeLine(line string) string {
	return strings.Join(strings.Fields(line), " ")
}

// alignedSpans places two hunks taken from different base blobs against each
// other and reports a pair of changes that meet. No single line, or few lines
// around a change, identify a place: similar functions repeat them (c10949,
// 5934.1, 5978.1). So the hunks' whole base-side texts must agree wherever
// they cover each other, over at least hunkProximity lines. offset is what to
// add to b's line numbers to get a's.
//
// alignedSpans is intentionally high-precision (used to classify SeverityHigh
// hunk_conflict and focus Stage-1 prompt diff trimming without false positives
// on copy-pasted code). It cannot prove disjointness when base blobs differ
// (e.g. an intervening base commit edited a context line or the hunk has only
// short lines), so DetectOverlap never suppresses a shared non-noise file unless
// both diffs name the same base blob (5981.2, 5990.1).
func alignedSpans(a, b parsedHunk) (sa, sb lineSpan, offset int, ok bool) {
	minCover := max(min(hunkProximity, len(a.old), len(b.old)), 1)
	// a.old[i] lies against b.old[i-k].
	for k := minCover - len(b.old); k <= len(a.old)-minCover; k++ {
		lo, hi := max(k, 0), min(len(a.old), len(b.old)+k)
		if !slices.Equal(a.old[lo:hi], b.old[lo-k:hi-k]) {
			continue
		}
		// Hunks inside different enclosing functions/sections (git's "@@ ... @@
		// heading") cannot be the same place even when context windows shift
		// (k != 0, 5981.3), unless one hunk's prefix before the overlap actually
		// crosses into the other hunk's section heading.
		if a.section != "" && b.section != "" && a.section != b.section &&
			!sectionCrossed(a.old[:lo], b.section) && !sectionCrossed(b.old[:lo-k], a.section) {
			continue
		}
		// The top of a file is one place whatever it holds. Elsewhere the
		// shared text needs two distinctive lines, or one that both remove.
		distinctive := 0
		if k == 0 && a.first == 1 && b.first == 1 {
			distinctive = 2
		}
		for i := lo; i < hi; i++ {
			if distinctiveAnchor(a.old[i]) != "" {
				distinctive++
				if a.removed[i] && b.removed[i-k] {
					distinctive++
				}
			}
		}
		if distinctive < 2 {
			continue
		}
		offset = a.first + k - b.first
		for _, sa := range a.spans {
			for _, sb := range b.spans {
				if spansConflict(sa, sb.shift(offset)) {
					return sa, sb, offset, true
				}
			}
		}
	}
	return lineSpan{}, lineSpan{}, 0, false
}

func sectionCrossed(prefix []string, section string) bool {
	if section == "" {
		return false
	}
	for _, line := range prefix {
		if line == section || strings.HasPrefix(line, section) {
			return true
		}
	}
	return false
}

// parsedHunk is one hunk seen from the base file.
type parsedHunk struct {
	spans   []lineSpan // what it changes
	first   int        // base-file number of old[0]
	old     []string   // its context and removed lines, whitespace-normalized
	removed []bool     // which of old it removes
	section string     // the heading after the closing "@@"
}

type parsedDiffFile struct {
	oldBlob string
	newBlob string
	binary  bool
	deleted bool
	// noContent: the diff says the file's text is unchanged (a mode change or a
	// pure rename), so there is nothing for another change to meet.
	noContent bool
	hunks     []parsedHunk
}

// hunkScan follows one hunk's body and collects the base-file line spans it
// changes: each run of removed and added lines between context lines is one
// span. A run that removes lines spans them; a run that only adds spans the base
// line it adds after (0 at the top of a file, or in a new one). It also keeps
// the hunk's base-side text for cross-base matching.
type hunkScan struct {
	open       bool
	header     lineSpan // the hunk's whole old-side range, context included
	first      int      // base-file number of the first body line
	next       int      // base-file number of the next context or removed line
	section    string
	inRun      bool
	runRemoves bool
	run        lineSpan
	found      []lineSpan
	old        []string
	gone       []bool
}

// newHunkScan starts a scan of the hunk whose header line is given.
func newHunkScan(header string) (hunkScan, bool) {
	sp, ok := parseHunkOldSpan(header)
	if !ok {
		return hunkScan{}, false
	}
	// "-N,0" adds after base line N; otherwise N is the first body line.
	first := sp.start
	if oldCount, _ := hunkBodyCounts(header); oldCount == 0 {
		first++
	}
	_, section, _ := strings.Cut(strings.TrimPrefix(header, "@@"), "@@")
	return hunkScan{open: true, header: sp, first: first, next: first, section: normalizeLine(section)}, true
}

// endRun closes the current change run.
func (h *hunkScan) endRun() {
	if h.inRun {
		h.found = append(h.found, h.run)
	}
	h.inRun, h.runRemoves = false, false
}

func (h *hunkScan) keep(text string, removed bool) {
	h.old = append(h.old, normalizeLine(text))
	h.gone = append(h.gone, removed)
	h.next++
}

func (h *hunkScan) context(text string) {
	h.endRun()
	h.keep(text, false)
}

func (h *hunkScan) removed(text string) {
	switch {
	case !h.inRun || !h.runRemoves:
		h.run = lineSpan{start: h.next, end: h.next}
	default:
		h.run.end = h.next
	}
	h.inRun, h.runRemoves = true, true
	h.keep(text, true)
}

func (h *hunkScan) added() {
	if !h.inRun {
		at := max(h.next-1, 0)
		h.inRun, h.run = true, lineSpan{start: at, end: at}
	}
}

// hunk is what the scan found. A hunk whose body never came (a diff cut off
// at its header) is taken to change its whole range: missing a real conflict is
// worse than reporting a near one.
func (h *hunkScan) hunk() parsedHunk {
	h.endRun()
	spans := h.found
	if len(spans) == 0 {
		spans = []lineSpan{h.header}
	}
	return parsedHunk{spans: spans, first: h.first, old: h.old, removed: h.gone, section: h.section}
}

// scanHunkText parses a single unified-diff hunk (starting with "@@ ...") using
// the exact same hunkScan rules as parseDiffFiles, so diff trimming and conflict
// detection agree on both line spans and cross-base matching (c11098).
func scanHunkText(text string) parsedHunk {
	head, body, hasBody := strings.Cut(text, "\n")
	hs, ok := newHunkScan(head)
	if !ok {
		return parsedHunk{}
	}
	oldLeft, newLeft := hunkBodyCounts(head)
	if hasBody {
		for line := range strings.SplitSeq(body, "\n") {
			if oldLeft <= 0 && newLeft <= 0 {
				break
			}
			switch {
			case line == "" || line[0] == ' ':
				oldLeft--
				newLeft--
				bodyText := ""
				if len(line) > 1 {
					bodyText = line[1:]
				}
				hs.context(bodyText)
			case line[0] == '-':
				oldLeft--
				hs.removed(line[1:])
			case line[0] == '+':
				newLeft--
				hs.added()
			case line[0] == '\\':
			default:
				oldLeft, newLeft = 0, 0
			}
		}
	}
	return hs.hunk()
}

// parseDiffHunks maps each file of a unified diff to the base-file line spans
// its hunks change.
func parseDiffHunks(diff string) map[string][]lineSpan {
	files := parseDiffFiles(diff)
	out := make(map[string][]lineSpan, len(files))
	for p, f := range files {
		for _, h := range f.hunks {
			out[p] = append(out[p], h.spans...)
		}
	}
	return out
}

// parseDiffFiles parses each file of a unified diff into its optional blob
// hashes (from git "index" headers), binary flag, and changed hunks. It counts
// every hunk's body off against its header, so a changed line that itself
// starts "--- " or "+++ " (a removed SQL comment, an added "++ ..." line) is
// never read as the header of another file.
func parseDiffFiles(diff string) map[string]parsedDiffFile {
	out := map[string]parsedDiffFile{}
	var curFile, curDiffPath, curOldBlob, curNewBlob string
	curDeleted := false
	oldLeft, newLeft := 0, 0 // lines of the current hunk's body still to come
	var hunk hunkScan
	closeHunk := func() {
		if hunk.open && curFile != "" {
			f := out[curFile]
			if f.oldBlob == "" {
				f.oldBlob, f.newBlob = curOldBlob, curNewBlob
			}
			if curDeleted {
				f.deleted = true
			}
			f.noContent = false
			f.hunks = append(f.hunks, hunk.hunk())
			out[curFile] = f
		}
		hunk = hunkScan{}
	}
	recordBinary := func(p string, deleted bool) {
		if p == "" {
			p = curDiffPath
		}
		if p == "" {
			return
		}
		f := out[p]
		if f.oldBlob == "" {
			f.oldBlob, f.newBlob = curOldBlob, curNewBlob
		}
		if deleted || curDeleted {
			f.deleted = true
		}
		f.noContent = false
		f.binary = true
		out[p] = f
	}
	for line := range strings.SplitSeq(diff, "\n") {
		if oldLeft > 0 || newLeft > 0 {
			body := true
			switch {
			case line == "" || line[0] == ' ':
				oldLeft--
				newLeft--
				bodyText := ""
				if len(line) > 1 {
					bodyText = line[1:]
				}
				hunk.context(bodyText)
			case line[0] == '-':
				oldLeft--
				hunk.removed(line[1:])
			case line[0] == '+':
				newLeft--
				hunk.added()
			case line[0] == '\\': // "\ No newline at end of file"
			default:
				// Not a body line: the hunk was cut short, and this is a header.
				body = false
				oldLeft, newLeft = 0, 0
			}
			if body {
				oldLeft, newLeft = max(oldLeft, 0), max(newLeft, 0)
				if oldLeft == 0 && newLeft == 0 {
					closeHunk()
				}
				continue
			}
			closeHunk()
		}
		switch {
		case strings.HasPrefix(line, "diff --git "):
			// The "--- " and "+++ " lines that precede any hunk name text files;
			// curDiffPath serves as the fallback path for binary patches.
			curFile = ""
			curDiffPath = parseDiffGitHeaderPath(line)
			curOldBlob, curNewBlob = "", ""
			curDeleted = false
		case strings.HasPrefix(line, "new mode "), strings.TrimRight(line, "\r") == "similarity index 100%":
			// Hunks or a binary marker, if any follow, clear this.
			if curFile == "" && curDiffPath != "" {
				out[curDiffPath] = parsedDiffFile{noContent: true}
			}
		case strings.HasPrefix(line, "rename to "):
			if curFile == "" {
				if p := diffSidePath(line[len("rename to "):], ""); p != "" {
					curDiffPath = p
				}
			}
		case strings.HasPrefix(line, "index "):
			if curFile == "" {
				curOldBlob, curNewBlob = parseIndexBlobs(line)
			}
		case strings.HasPrefix(line, "Binary files "):
			if p, deleted, ok := parseBinaryFilesLine(line); ok {
				recordBinary(p, deleted)
			}
		case strings.TrimRight(line, "\r") == "GIT binary patch":
			recordBinary("", false)
		case strings.HasPrefix(line, "--- "):
			curFile = diffSidePath(line[4:], "a/")
			curDeleted = false
		case strings.HasPrefix(line, "+++ "):
			// A deleted file has no new side, and keeps the name of its old one.
			if p := diffSidePath(line[4:], "b/"); p != "" {
				curFile = p
				curDeleted = false
			} else if curFile != "" {
				curDeleted = true
			}
		case strings.HasPrefix(line, "@@ "):
			hs, ok := newHunkScan(line)
			if !ok {
				continue
			}
			oldLeft, newLeft = hunkBodyCounts(line)
			hunk = hs
			if oldLeft == 0 && newLeft == 0 {
				closeHunk()
			}
		}
	}
	closeHunk()
	return out
}

// quotedTokenEnd returns the index after a leading double-quoted git path token
// (handling backslash escapes), or -1 if s does not hold a closed quote.
func quotedTokenEnd(s string) int {
	if len(s) < 2 || s[0] != '"' {
		return -1
	}
	escaped := false
	for i := 1; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		if s[i] == '\\' {
			escaped = true
			continue
		}
		if s[i] == '"' {
			return i + 1
		}
	}
	return -1
}

// parseDiffGitHeaderPath extracts the destination path from a "diff --git "
// header line, handling quoted paths, spaces, and top-level a/ or b/ dirs.
func parseDiffGitHeaderPath(line string) string {
	rest := strings.TrimRight(strings.TrimPrefix(line, "diff --git "), "\r")
	if rest == "" {
		return ""
	}
	if rest[0] == '"' {
		end := quotedTokenEnd(rest)
		if end <= 0 || end >= len(rest) || rest[end] != ' ' {
			return ""
		}
		return diffSidePath(strings.TrimSpace(rest[end+1:]), "b/")
	}
	const sep = " b/"
	fallback := ""
	for off := 0; off < len(rest); {
		i := strings.Index(rest[off:], sep)
		if i < 0 {
			break
		}
		pos := off + i
		left := rest[:pos]
		right := rest[pos+1:] // keeps leading "b/"
		pRight := diffSidePath(right, "b/")
		if pRight != "" {
			fallback = pRight
			if diffSidePath(left, "a/") == pRight {
				return pRight
			}
		}
		off = pos + len(sep)
	}
	return fallback
}

// parseBinaryFilesLine parses "Binary files <left> and <right> differ" and
// returns the repo-relative file path (preferring the destination side unless
// the file was deleted) and whether the file was deleted.
func parseBinaryFilesLine(line string) (path string, deleted, ok bool) {
	trimmed := strings.TrimRight(line, "\r")
	rest, ok := strings.CutPrefix(trimmed, "Binary files ")
	if !ok {
		return "", false, false
	}
	rest, ok = strings.CutSuffix(rest, " differ")
	if !ok {
		return "", false, false
	}
	left, right, ok := splitBinarySides(rest)
	if !ok {
		return "", false, false
	}
	if p := diffSidePath(right, "b/"); p != "" {
		return p, false, true
	}
	if p := diffSidePath(left, "a/"); p != "" {
		return p, true, true
	}
	return "", false, false
}

func splitBinarySides(rest string) (left, right string, ok bool) {
	const sep = " and "
	if strings.HasPrefix(rest, `"`) {
		end := quotedTokenEnd(rest)
		if end > 0 && strings.HasPrefix(rest[end:], sep) {
			return rest[:end], rest[end+len(sep):], true
		}
		return "", "", false
	}
	if strings.HasPrefix(rest, "/dev/null"+sep) {
		return "/dev/null", rest[len("/dev/null"+sep):], true
	}
	if strings.HasSuffix(rest, sep+"/dev/null") {
		return rest[:len(rest)-len(sep+"/dev/null")], "/dev/null", true
	}
	var fallbackL, fallbackR string
	for off := 0; off < len(rest); {
		i := strings.Index(rest[off:], sep)
		if i < 0 {
			break
		}
		pos := off + i
		l := rest[:pos]
		r := rest[pos+len(sep):]
		if strings.HasPrefix(r, "b/") || strings.HasPrefix(r, `"b/`) {
			fallbackL, fallbackR = l, r
			if diffSidePath(l, "a/") == diffSidePath(r, "b/") {
				return l, r, true
			}
		}
		off = pos + len(sep)
	}
	if fallbackL != "" && fallbackR != "" {
		return fallbackL, fallbackR, true
	}
	return "", "", false
}

// hunkBodyCounts is how many old-side and new-side lines follow a hunk header
// "@@ -oldStart[,oldCount] +newStart[,newCount] @@"; an omitted count is 1.
func hunkBodyCounts(header string) (oldCount, newCount int) {
	fields := strings.Fields(header)
	if len(fields) < 3 {
		return 0, 0
	}
	count := func(side string) int {
		_, c, has := strings.Cut(side, ",")
		if !has {
			return 1
		}
		n, err := strconv.Atoi(c)
		if err != nil || n < 0 {
			return 0
		}
		return n
	}
	return count(fields[1]), count(fields[2])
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
