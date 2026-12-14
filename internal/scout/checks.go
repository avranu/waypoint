package scout

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

const (
	// maxEvidenceFileBytes caps files read by VerifyEvidence (16 MiB).
	maxEvidenceFileBytes = 16 << 20
	// minSignificantQuoteRunes rejects trivially short/generic quotes.
	minSignificantQuoteRunes = 12
	// minLongestSegmentSigRunes ensures elided quotes still contain at least one
	// concrete segment rather than stitched short keywords.
	minLongestSegmentSigRunes = 8
	// minSubstantiveSegmentRunes is the minimum non-whitespace rune count for a
	// non-boilerplate elision segment.
	minSubstantiveSegmentRunes = 4
	// quoteLineTolerance allows ±2 lines around cited start/end lines.
	quoteLineTolerance = 2
	// overlapLineProximity detects overlapping citations within ±5 lines.
	overlapLineProximity = 5
)

var errPathEscape = errors.New("path escapes repository root")

// boilerplateQuotes are exact normalized quotes rejected as generic even if
// they appear in the target file.
var boilerplateQuotes = map[string]bool{
	"}":               true,
	"{":               true,
	"return":          true,
	"return err":      true,
	"return nil":      true,
	"if err != nil {": true,
	"if err != nil":   true,
	"else {":          true,
	"} else {":        true,
	"break":           true,
	"continue":        true,
}

// boilerplateTokens are single-keyword/punctuation tokens rejected when an
// elided quote consists solely of them.
var boilerplateTokens = map[string]bool{
	"if":       true,
	"else":     true,
	"err":      true,
	"nil":      true,
	"return":   true,
	"true":     true,
	"false":    true,
	"for":      true,
	"break":    true,
	"continue": true,
	"var":      true,
	"func":     true,
	"defer":    true,
	"case":     true,
	"default":  true,
	"{":        true,
	"}":        true,
}

// normPath returns a clean slash-separated relative path without leading "./".
func normPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	p = strings.ReplaceAll(p, "\\", "/")
	p = filepath.ToSlash(filepath.Clean(p))
	p = strings.TrimPrefix(p, "./")
	if p == "." {
		return ""
	}
	return p
}

// withinRoot resolves rel beneath root, rejecting absolute paths, ".."
// traversal, and symlinks pointing outside the resolved root.
func withinRoot(root, rel string) (string, error) {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return "", errPathEscape
	}
	if strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "\\") || filepath.IsAbs(rel) {
		return "", errPathEscape
	}
	// Reject Windows drive letters like C:\... even on Unix.
	if len(rel) >= 2 && rel[1] == ':' && ((rel[0] >= 'a' && rel[0] <= 'z') || (rel[0] >= 'A' && rel[0] <= 'Z')) {
		return "", errPathEscape
	}
	cleaned := filepath.Clean(filepath.FromSlash(strings.ReplaceAll(rel, "\\", "/")))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", errPathEscape
	}

	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", err
	}

	candidate := filepath.Join(realRoot, cleaned)
	realTarget, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		if !os.IsNotExist(err) {
			return "", err
		}
		if danglingEscapes(realRoot, candidate) {
			return "", errPathEscape
		}
		return "", os.ErrNotExist
	}
	if !isSubpath(realRoot, realTarget) {
		return "", errPathEscape
	}
	return realTarget, nil
}

// maxSymlinkHops bounds how far danglingEscapes follows a symlink chain.
const maxSymlinkHops = 40

// danglingEscapes reports whether a path that does not resolve would leave
// realRoot: through an existing ancestor resolving outside it, or through
// any hop of a dangling symlink chain (including links to links), so an
// escape is labeled path_escape rather than missing.
func danglingEscapes(realRoot, p string) bool {
	for range maxSymlinkHops {
		if !isSubpath(realRoot, p) {
			return true
		}
		for anc := filepath.Dir(p); anc != filepath.Dir(anc); anc = filepath.Dir(anc) {
			if resolved, err := filepath.EvalSymlinks(anc); err == nil {
				if !isSubpath(realRoot, resolved) {
					return true
				}
				break
			}
		}
		fi, err := os.Lstat(p)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			return false
		}
		dest, err := os.Readlink(p)
		if err != nil {
			return false
		}
		if !filepath.IsAbs(dest) {
			dir := filepath.Dir(p)
			if rd, derr := filepath.EvalSymlinks(dir); derr == nil {
				dir = rd
			}
			dest = filepath.Join(dir, dest)
		}
		p = filepath.Clean(dest)
	}
	// A chain this long is a loop; nothing it names can be read.
	return true
}

func isSubpath(root, target string) bool {
	if target == root {
		return true
	}
	sep := string(filepath.Separator)
	if strings.HasSuffix(root, sep) {
		return strings.HasPrefix(target, root)
	}
	return strings.HasPrefix(target, root+sep)
}

// VerifyEvidence deterministically checks an Evidence item against the files
// on disk beneath root.
func VerifyEvidence(root string, ev Evidence) QuoteCheck {
	out := QuoteCheck{Evidence: ev}
	cleanRel := normPath(ev.Path)
	out.Evidence.Path = cleanRel

	target, err := withinRoot(root, ev.Path)
	if err != nil {
		if errors.Is(err, errPathEscape) {
			out.Status = QuotePathEscape
			out.Reason = "path escapes repository root"
			return out
		}
		if os.IsNotExist(err) {
			out.Status = QuoteMissingFile
			out.Reason = "file does not exist"
			return out
		}
		out.Status = QuoteMissingFile
		out.Reason = err.Error()
		return out
	}

	fi, err := os.Stat(target)
	if err != nil {
		out.Status = QuoteMissingFile
		out.Reason = err.Error()
		return out
	}
	if fi.IsDir() {
		out.Status = QuoteMissingFile
		out.Reason = "path is a directory"
		return out
	}
	if !fi.Mode().IsRegular() {
		out.Status = QuoteMissingFile
		out.Reason = "path is not a regular file"
		return out
	}
	if fi.Size() > maxEvidenceFileBytes {
		out.Status = QuoteFileTooLarge
		out.Reason = fmt.Sprintf("file size %d exceeds %d byte limit", fi.Size(), maxEvidenceFileBytes)
		return out
	}

	data, err := os.ReadFile(target) // #nosec G304 -- target is confined within root via withinRoot
	if err != nil {
		out.Status = QuoteMissingFile
		out.Reason = err.Error()
		return out
	}
	if len(data) > maxEvidenceFileBytes {
		out.Status = QuoteFileTooLarge
		out.Reason = fmt.Sprintf("file size %d exceeds %d byte limit", len(data), maxEvidenceFileBytes)
		return out
	}

	sum := sha256.Sum256(data)
	out.FileSHA256 = hex.EncodeToString(sum[:])

	lines := splitFileLines(data)
	if ev.StartLine < 1 || ev.EndLine < ev.StartLine || ev.EndLine > len(lines) {
		out.Status = QuoteLineOutOfRange
		out.Reason = fmt.Sprintf("lines %d-%d out of range [1..%d]", ev.StartLine, ev.EndLine, len(lines))
		return out
	}

	if strings.TrimSpace(ev.Quote) == "" {
		out.Status = QuoteEmpty
		out.Reason = "quote is empty"
		return out
	}

	segments, normWhole := normalizeQuoteSegments(ev.Quote)
	if isGenericQuote(segments, normWhole) {
		out.Status = QuoteGeneric
		out.Reason = fmt.Sprintf("quote is generic or has fewer than %d significant characters", minSignificantQuoteRunes)
		return out
	}

	winStart := max(1, ev.StartLine-quoteLineTolerance)
	winEnd := min(len(lines), ev.EndLine+quoteLineTolerance)

	ms, me, ok := matchSegmentsInLines(lines[winStart-1:winEnd], winStart, segments)
	if !ok {
		out.Status = QuoteMismatch
		out.Reason = fmt.Sprintf("quote not found within lines %d-%d", winStart, winEnd)
		return out
	}

	out.Status = QuoteVerified
	out.MatchedStart = ms
	out.MatchedEnd = me
	return out
}

func splitFileLines(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	s := strings.ReplaceAll(string(data), "\r\n", "\n")
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}

// markerThenSpace reports whether s starts with marker followed by
// whitespace or nothing, so "* note" and "# note" are comment markers while
// "*ptr = x" and "#include" stay code.
func markerThenSpace(s, marker string) bool {
	if !strings.HasPrefix(s, marker) {
		return false
	}
	rest := s[len(marker):]
	return rest == "" || rest[0] == ' ' || rest[0] == '\t'
}

// normalizeCodeLine strips leading/trailing comment markers and collapses
// internal whitespace to single spaces. A lone "*" or "#" counts as a marker
// only when whitespace follows it, so a dereference or directive is kept.
func normalizeCodeLine(line string) string {
	s := strings.TrimSpace(line)
	for s != "" {
		switch {
		case strings.HasPrefix(s, "//"):
			s = strings.TrimSpace(s[2:])
		case strings.HasPrefix(s, "/*"):
			s = strings.TrimSpace(s[2:])
		case strings.HasPrefix(s, "*/"):
			s = strings.TrimSpace(s[2:])
		case markerThenSpace(s, "#"):
			s = strings.TrimSpace(s[1:])
		case markerThenSpace(s, "*"):
			// Block-comment continuation star.
			s = strings.TrimSpace(s[1:])
		default:
			goto doneLeading
		}
	}
doneLeading:
	for strings.HasSuffix(s, "*/") {
		s = strings.TrimSpace(strings.TrimSuffix(s, "*/"))
	}
	return collapseSpace(s)
}

func collapseSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// normalizeQuoteSegments normalizes a quote (handling multiline comments and
// "..." / "…" elisions) and returns ordered non-empty segments plus the joined
// normalized quote.
func normalizeQuoteSegments(quote string) (segments []string, whole string) {
	q := strings.ReplaceAll(quote, "\r\n", "\n")
	rawLines := strings.Split(q, "\n")
	var normLines []string
	for _, l := range rawLines {
		nl := normalizeCodeLine(l)
		if nl != "" {
			normLines = append(normLines, nl)
		}
	}
	whole = collapseSpace(strings.Join(normLines, " "))
	if whole == "" {
		return nil, ""
	}
	// Replace unicode ellipsis with "..." so both elision forms split identically.
	elided := strings.ReplaceAll(whole, "…", "...")
	parts := strings.Split(elided, "...")
	for _, p := range parts {
		p = collapseSpace(p)
		if p != "" {
			segments = append(segments, p)
		}
	}
	return segments, whole
}

func significantRuneCount(s string) int {
	n := 0
	for _, r := range s {
		if !unicode.IsSpace(r) {
			n++
		}
	}
	return n
}

func isGenericQuote(segments []string, whole string) bool {
	if len(segments) == 0 {
		return true
	}
	trimmed := strings.TrimSuffix(strings.TrimSpace(whole), ";")
	if boilerplateQuotes[trimmed] {
		return true
	}
	sig := 0
	maxSegSig := 0
	hasSubstantiveSeg := false
	for _, seg := range segments {
		n := significantRuneCount(seg)
		sig += n
		if n > maxSegSig {
			maxSegSig = n
		}
		st := strings.TrimSuffix(strings.TrimSpace(seg), ";")
		if n >= minSubstantiveSegmentRunes && !boilerplateQuotes[st] && !boilerplateTokens[st] {
			hasSubstantiveSeg = true
		}
	}
	if sig < minSignificantQuoteRunes {
		return true
	}
	if maxSegSig < minLongestSegmentSigRunes {
		return true
	}
	if !hasSubstantiveSeg {
		return true
	}
	return false
}

// matchSegmentsInLines matches all segments in order across the normalized
// candidate lines, returning the 1-based start and end line numbers spanned by
// the match.
func matchSegmentsInLines(winLines []string, winStart int, segments []string) (int, int, bool) {
	type lineSpan struct {
		lineNum int
		start   int
		end     int
	}
	var buf strings.Builder
	var spans []lineSpan
	for i, raw := range winLines {
		nl := normalizeCodeLine(raw)
		if nl == "" {
			continue
		}
		if buf.Len() > 0 {
			buf.WriteByte(' ')
		}
		s := buf.Len()
		buf.WriteString(nl)
		e := buf.Len()
		spans = append(spans, lineSpan{lineNum: winStart + i, start: s, end: e})
	}
	haystack := buf.String()
	if haystack == "" {
		return 0, 0, false
	}

	pos := 0
	firstMatch := -1
	lastMatchEnd := -1
	for _, seg := range segments {
		idx := strings.Index(haystack[pos:], seg)
		if idx < 0 {
			return 0, 0, false
		}
		matchStart := pos + idx
		matchEnd := matchStart + len(seg)
		if firstMatch < 0 {
			firstMatch = matchStart
		}
		lastMatchEnd = matchEnd
		pos = matchEnd
	}

	ms := winStart
	me := winStart + len(winLines) - 1
	for _, sp := range spans {
		if firstMatch >= sp.start && firstMatch < sp.end {
			ms = sp.lineNum
		}
		if lastMatchEnd > sp.start && lastMatchEnd <= sp.end {
			me = sp.lineNum
		}
	}
	if me < ms {
		me = ms
	}
	return ms, me, true
}

// ApplyLazyCleanCheck verifies every item in sr.Output.Checked and downgrades
// a CLEAN verdict with zero verified inspection quotes to UNVERIFIED while
// preserving OriginalVerdict for conflict detection.
func ApplyLazyCleanCheck(sr *SliceResult, root string, scope *DiffScope) {
	if sr == nil || sr.Output == nil {
		return
	}
	sr.OriginalVerdict = sr.Output.Verdict
	sr.EffectiveVerdict = sr.Output.Verdict
	sr.CheckedChecks = make([]QuoteCheck, 0, len(sr.Output.Checked))
	verified := 0
	for _, item := range sr.Output.Checked {
		qc := VerifyEvidence(root, item)
		if qc.Status == QuoteVerified {
			verified++
			qc.DiffScope = scope.Tag(qc.Evidence.Path, qc.MatchedStart, qc.MatchedEnd)
		} else {
			qc.DiffScope = DiffUnknown
		}
		sr.CheckedChecks = append(sr.CheckedChecks, qc)
	}
	if sr.OriginalVerdict == VerdictClean && verified == 0 {
		sr.EffectiveVerdict = VerdictUnverified
		sr.Flags = appendUnique(sr.Flags, "lazy_clean_no_verified_inspection")
	}
}

// LineRange is an inclusive 1-based line interval.
type LineRange struct {
	Start int
	End   int
}

// DiffScope tracks changed hunks, touched files, and untracked files relative
// to a git merge-base. When ScopeKnown is false, Tag fails closed to "unknown".
type DiffScope struct {
	BaseRef      string
	MergeBaseSHA string
	ScopeKnown   bool
	Hunks        map[string][]LineRange
	TouchedFiles map[string]bool
	Untracked    map[string]bool
}

// Tag classifies a verified citation's relation to the branch/worktree diff.
func (d *DiffScope) Tag(path string, start, end int) string {
	if d == nil || !d.ScopeKnown {
		return DiffUnknown
	}
	p := normPath(path)
	if p == "" {
		return DiffUnknown
	}
	if d.Untracked[p] {
		return DiffInHunk
	}
	if ranges, ok := d.Hunks[p]; ok {
		for _, r := range ranges {
			if r.Start <= end && start <= r.End {
				return DiffInHunk
			}
		}
	}
	if d.TouchedFiles[p] {
		return DiffInTouchedFile
	}
	return DiffPreExisting
}

var hunkHeaderRE = lazyre.New(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

// LoadDiffScope computes exact changed line ranges from merge-base(base, HEAD)
// to the current working tree (including staged, unstaged, and untracked files).
// If root is not a git repo or base cannot be verified, ScopeKnown is false
// so citations tag as "unknown" rather than falsely "pre_existing".
func LoadDiffScope(ctx context.Context, root, base string) (*DiffScope, error) {
	ds := &DiffScope{
		BaseRef:      strings.TrimSpace(base),
		Hunks:        map[string][]LineRange{},
		TouchedFiles: map[string]bool{},
		Untracked:    map[string]bool{},
	}
	out, err := gitOutput(ctx, root, "rev-parse", "--is-inside-work-tree")
	if err != nil || strings.TrimSpace(string(out)) != "true" {
		return ds, nil
	}

	ref := ds.BaseRef
	if ref == "" {
		ref = detectDefaultBase(ctx, root)
		if ref == "" {
			return ds, nil
		}
		ds.BaseRef = ref
	}

	if _, err := gitOutput(ctx, root, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err != nil {
		return ds, nil
	}
	mbOut, err := gitOutput(ctx, root, "merge-base", ref, "HEAD")
	if err != nil {
		return ds, nil
	}
	mb := strings.TrimSpace(string(mbOut))
	if mb == "" {
		return ds, nil
	}
	ds.MergeBaseSHA = mb

	diffOut, err := gitOutput(ctx, root, "-c", "core.quotepath=false", "diff", "--no-color", "--no-ext-diff", "--src-prefix=a/", "--dst-prefix=b/", "--no-renames", "--unified=0", mb)
	if err != nil {
		return ds, nil
	}
	if !parseUnifiedDiff(diffOut, ds) {
		// A header or path we could not read leaves the hunk map incomplete,
		// so files missing from it must not be tagged pre_existing.
		return ds, nil
	}

	untrackedOut, err := gitOutput(ctx, root, "-c", "core.quotepath=false", "ls-files", "-o", "--exclude-standard", "-z")
	if err != nil {
		return ds, nil
	}
	for _, entry := range bytes.Split(untrackedOut, []byte{0}) {
		if p := normPath(string(entry)); p != "" {
			ds.Untracked[p] = true
			ds.TouchedFiles[p] = true
		}
	}

	ds.ScopeKnown = true
	return ds, nil
}

func detectDefaultBase(ctx context.Context, root string) string {
	if out, err := gitOutput(ctx, root, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"); err == nil {
		if r := strings.TrimSpace(string(out)); r != "" {
			return r
		}
	}
	for _, cand := range []string{"origin/main", "origin/master", "main", "master"} {
		if _, err := gitOutput(ctx, root, "rev-parse", "--verify", "--quiet", cand+"^{commit}"); err == nil {
			return cand
		}
	}
	return ""
}

// diffHeaderPath reads the path from a "+++ " diff header line. Git appends
// a tab to names containing spaces and C-quotes names with special bytes even
// under core.quotepath=false; ok is false when the name cannot be decoded.
func diffHeaderPath(line string) (path string, devNull, ok bool) {
	raw := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(line, "+++ "), "\r"), "\t")
	if raw == "/dev/null" {
		return "", true, true
	}
	if strings.HasPrefix(raw, `"`) {
		uq, err := strconv.Unquote(raw)
		if err != nil {
			return "", false, false
		}
		raw = uq
	}
	if !strings.HasPrefix(raw, "b/") {
		return "", false, false
	}
	p := normPath(strings.TrimPrefix(raw, "b/"))
	return p, false, p != ""
}

// parseUnifiedDiff fills ds from a --unified=0 diff. It returns false when a
// file header or hunk header could not be read, since ds is then incomplete.
func parseUnifiedDiff(diffBytes []byte, ds *DiffScope) bool {
	lines := strings.Split(string(diffBytes), "\n")
	curFile := ""
	inHeader := true
	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			curFile = ""
			inHeader = true
		case inHeader && strings.HasPrefix(line, "+++ "):
			p, devNull, ok := diffHeaderPath(line)
			if !ok {
				return false
			}
			curFile = p
			if devNull {
				continue
			}
			ds.TouchedFiles[curFile] = true
		case inHeader && strings.HasPrefix(line, "@@ ") && curFile == "":
			// Deleted file: its hunks have no new-side lines to tag.
			inHeader = false
		case strings.HasPrefix(line, "@@ ") && curFile != "":
			inHeader = false
			m := hunkHeaderRE.FindStringSubmatch(line)
			if m == nil {
				return false
			}
			start, _ := strconv.Atoi(m[1])
			count := 1
			if m[2] != "" {
				count, _ = strconv.Atoi(m[2])
			}
			if count == 0 {
				if start > 0 {
					ds.Hunks[curFile] = append(ds.Hunks[curFile], LineRange{Start: start, End: start})
				}
				continue
			}
			ds.Hunks[curFile] = append(ds.Hunks[curFile], LineRange{Start: start, End: start + count - 1})
		}
	}
	return true
}

// WorktreeState captures the repository HEAD SHA and a deterministic hash of
// tracked and untracked local changes for staleness checks.
type WorktreeState struct {
	HeadSHA   string
	Dirty     bool
	DirtyHash string
	// Unknown is set when root is a git worktree but its local changes could
	// not be listed; DirtyHash is then empty rather than a clean-looking hash.
	Unknown bool
}

// maxWorktreeHashFileBytes caps how much of one untracked file is hashed;
// larger files contribute their size and modification time instead.
const maxWorktreeHashFileBytes = 16 << 20

// ComputeWorktreeState hashes tracked diff against HEAD plus every untracked
// non-ignored file's path, mode, and bytes (regular files only, each framed
// by its size).
func ComputeWorktreeState(ctx context.Context, root, _ string) WorktreeState {
	var st WorktreeState
	out, err := gitOutput(ctx, root, "rev-parse", "--is-inside-work-tree")
	if err != nil || strings.TrimSpace(string(out)) != "true" {
		return st
	}
	if headOut, err := gitOutput(ctx, root, "rev-parse", "HEAD"); err == nil {
		st.HeadSHA = strings.TrimSpace(string(headOut))
	}

	var diffOut []byte
	if st.HeadSHA != "" {
		diffOut, err = gitOutput(ctx, root, "diff", "--no-color", "--no-ext-diff", "--binary", "HEAD")
	} else {
		diffOut, err = gitOutput(ctx, root, "diff", "--no-color", "--no-ext-diff", "--binary")
	}
	if err != nil {
		return WorktreeState{HeadSHA: st.HeadSHA, Unknown: true}
	}
	if len(diffOut) > 0 {
		st.Dirty = true
	}

	uOut, err := gitOutput(ctx, root, "-c", "core.quotepath=false", "ls-files", "-o", "--exclude-standard", "-z")
	if err != nil {
		return WorktreeState{HeadSHA: st.HeadSHA, Unknown: true}
	}
	var untracked []string
	for _, entry := range bytes.Split(uOut, []byte{0}) {
		if p := normPath(string(entry)); p != "" {
			untracked = append(untracked, p)
		}
	}
	sort.Strings(untracked)
	if len(untracked) > 0 {
		st.Dirty = true
	}

	h := sha256.New()
	_, _ = fmt.Fprintf(h, "diff:%d\x00", len(diffOut))
	_, _ = h.Write(diffOut)
	for _, rel := range untracked {
		hashUntrackedEntry(h, root, rel)
	}
	st.DirtyHash = hex.EncodeToString(h.Sum(nil))
	return st
}

// hashUntrackedEntry writes one untracked path to the worktree hash: its
// name and mode, then a link's target or a regular file's bytes.
func hashUntrackedEntry(h io.Writer, root, rel string) {
	_, _ = fmt.Fprintf(h, "\x00untracked:%s\x00", rel)
	full := filepath.Join(root, filepath.FromSlash(rel))
	fi, lerr := os.Lstat(full)
	if lerr != nil {
		_, _ = fmt.Fprintf(h, "err:%s", lerr.Error())
		return
	}
	_, _ = fmt.Fprintf(h, "mode:%o\x00", fi.Mode())
	if fi.Mode()&os.ModeSymlink != 0 {
		link, _ := os.Readlink(full)
		_, _ = fmt.Fprintf(h, "link:%d:%s", len(link), link)
		return
	}
	// FIFOs, sockets and devices would block or never end; hash only
	// their mode. Oversized files contribute size and mtime.
	if !fi.Mode().IsRegular() {
		return
	}
	if fi.Size() > maxWorktreeHashFileBytes {
		_, _ = fmt.Fprintf(h, "big:%d:%d", fi.Size(), fi.ModTime().UnixNano())
		return
	}
	hashUntrackedFile(h, full, fi)
}

// hashUntrackedFile writes one regular file's bytes framed by their length,
// or a size/mtime/error marker when it cannot be read.
func hashUntrackedFile(h io.Writer, full string, fi os.FileInfo) {
	data, err := os.ReadFile(full) // #nosec G304 -- path came from git ls-files under root
	if err != nil {
		_, _ = fmt.Fprintf(h, "unreadable:%d:%d:%s", fi.Size(), fi.ModTime().UnixNano(), err.Error())
		return
	}
	_, _ = fmt.Fprintf(h, "bytes:%d\x00", len(data))
	_, _ = h.Write(data)
}

func gitOutput(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...) // #nosec G204 -- fixed git subcommands with validated arguments
	cmd.Dir = dir
	return cmd.Output()
}

// spansOverlap checks direct overlap within ±5 lines on the same path (no
// transitive chaining).
func spansOverlap(pathA string, startA, endA int, pathB string, startB, endB int) bool {
	pa, pb := normPath(pathA), normPath(pathB)
	if pa == "" || pa != pb {
		return false
	}
	return startA-overlapLineProximity <= endB && startB-overlapLineProximity <= endA
}

// DetectConflicts finds both same-slice cross-model disagreements (using
// OriginalVerdict so lazy-CLEAN downgrades do not mask disagreements) and
// cross-slice overlapping-line disagreements (FINDING vs CLEAN).
func DetectConflicts(slices []SliceResult, claims []ClaimRecord) []Conflict {
	var conflicts []Conflict

	// 1. Same-slice cross-model disagreements.
	bySlice := map[string][]SliceResult{}
	var sliceOrder []string
	for _, sr := range slices {
		if sr.Status != StatusOK || sr.OriginalVerdict == "" {
			continue
		}
		if _, exists := bySlice[sr.SliceID]; !exists {
			sliceOrder = append(sliceOrder, sr.SliceID)
		}
		bySlice[sr.SliceID] = append(bySlice[sr.SliceID], sr)
	}
	for _, sid := range sliceOrder {
		group := bySlice[sid]
		if len(group) < 2 {
			continue
		}
		verdicts := map[string]bool{}
		var parts []string
		var models []string
		for _, sr := range group {
			verdicts[sr.OriginalVerdict] = true
			models = append(models, sr.Model)
			parts = append(parts, fmt.Sprintf("%s=%s", sr.Model, sr.OriginalVerdict))
		}
		if len(verdicts) > 1 {
			conflicts = append(conflicts, Conflict{
				Kind:     "same_slice_disagreement",
				SliceIDs: []string{sid},
				Models:   models,
				Summary:  fmt.Sprintf("models disagreed on slice %s: %s", sid, strings.Join(parts, ", ")),
			})
		}
	}

	// 2. Cross-slice overlapping-line disagreements (FINDING vs CLEAN).
	type cleanSpan struct {
		sliceID string
		model   string
		path    string
		start   int
		end     int
	}
	var cleanSpans []cleanSpan
	for _, sr := range slices {
		if sr.Status != StatusOK || sr.OriginalVerdict != VerdictClean {
			continue
		}
		for _, qc := range sr.CheckedChecks {
			if qc.Status != QuoteVerified {
				continue
			}
			cleanSpans = append(cleanSpans, cleanSpan{
				sliceID: sr.SliceID,
				model:   sr.Model,
				path:    qc.Evidence.Path,
				start:   qc.MatchedStart,
				end:     qc.MatchedEnd,
			})
		}
	}

	seenPair := map[string]bool{}
	for _, cl := range claims {
		if !cl.EvidenceVerified || (cl.SliceVerdict != "" && cl.SliceVerdict != VerdictFinding) {
			continue
		}
		for _, qc := range cl.Checks {
			if qc.Status != QuoteVerified {
				continue
			}
			for _, cs := range cleanSpans {
				if cs.sliceID == cl.SliceID {
					continue
				}
				if !spansOverlap(qc.Evidence.Path, qc.MatchedStart, qc.MatchedEnd, cs.path, cs.start, cs.end) {
					continue
				}
				// One conflict per finding and per CLEAN result (slice and
				// model) on a path, so a second finding or a second model's
				// CLEAN on the same file is not dropped.
				key := cl.ID + "\x00" + cs.sliceID + "\x00" + cs.model + "\x00" + qc.Evidence.Path
				if seenPair[key] {
					continue
				}
				seenPair[key] = true
				conflicts = append(conflicts, Conflict{
					Kind:     "overlapping_lines_disagreement",
					SliceIDs: []string{cl.SliceID, cs.sliceID},
					Models:   []string{cl.Model, cs.model},
					Path:     qc.Evidence.Path,
					LineSpan: fmt.Sprintf("%d-%d vs %d-%d", qc.MatchedStart, qc.MatchedEnd, cs.start, cs.end),
					Summary: fmt.Sprintf("slice %s (%s) reported %s at %s:%d-%d while slice %s (%s) marked overlapping %s:%d-%d CLEAN",
						cl.SliceID, cl.Model, cl.ID, qc.Evidence.Path, qc.MatchedStart, qc.MatchedEnd,
						cs.sliceID, cs.model, cs.path, cs.start, cs.end),
				})
			}
		}
	}

	return conflicts
}

func appendUnique(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

func bestDiffScope(checks []QuoteCheck) string {
	rank := func(s string) int {
		switch s {
		case DiffInHunk:
			return 4
		case DiffInTouchedFile:
			return 3
		case DiffPreExisting:
			return 2
		default:
			return 1
		}
	}
	best := DiffUnknown
	for _, qc := range checks {
		if qc.Status != QuoteVerified {
			continue
		}
		if rank(qc.DiffScope) > rank(best) {
			best = qc.DiffScope
		}
	}
	return best
}
