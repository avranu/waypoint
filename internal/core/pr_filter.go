package core

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"regexp"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/udiff"
)

// PRFilter narrows a pull request automation. The zero value acts on every
// ready (non-draft) pull request by a person.
type PRFilter struct {
	Drafts bool `json:"drafts,omitempty"` // drafts too
	Bots   bool `json:"bots,omitempty"`   // pull requests opened by bots too
	// Bases: target branches (globs); empty is any.
	Bases []string `json:"bases,omitempty"`
	// Authors: only pull requests by these forge accounts; * stands for any
	// run of characters (`*[bot]` is every GitHub app, `renovate*`), the
	// rest is literal and case doesn't matter. Naming authors lets bots in
	// (Bots then doesn't apply). SkipAuthors leaves theirs out.
	Authors     []string `json:"authors,omitempty"`
	SkipAuthors []string `json:"skip_authors,omitempty"`
	// Labels: only pull requests with every one of these.
	Labels []string `json:"labels,omitempty"`
	// SkipLabels and SkipHeads (head branch globs) leave pull requests out.
	SkipLabels []string `json:"skip_labels,omitempty"`
	SkipHeads  []string `json:"skip_heads,omitempty"`
	// Paths: only pull requests that touch a file matching one of these
	// globs. SkipPaths leaves out those whose every file matches one (a
	// docs-only change).
	Paths     []string `json:"paths,omitempty"`
	SkipPaths []string `json:"skip_paths,omitempty"`
	// MinChangedLines and MaxChangedLines bound the size: lines added plus
	// lines deleted (0: no bound).
	MinChangedLines int `json:"min_changed_lines,omitempty"`
	MaxChangedLines int `json:"max_changed_lines,omitempty"`
	// Repos: only these of the project's repositories (owner/name, globs).
	Repos []string `json:"repos,omitempty"`
}

// skip says why the filter leaves pr out, or "". Paths and, when the forge
// didn't say, size need the pull request's files (loadPRFiles).
func (f *PRFilter) skip(pr *PullRequest, kind string) string {
	return f.skipWith(pr, kind, false)
}

// skipExpect is skip for deciding whether a review rule is expected on pr
// (reviewRulesFor, WP-2185): unread files or an unknown size that wasn't
// caused by a too-large diff fail closed (returns ""), so a transient diff
// read failure cannot let a PR merge, enter the merge line, start a round,
// or carry a review without waiting for the rule.
func (f *PRFilter) skipExpect(pr *PullRequest, kind string) string {
	return f.skipWith(pr, kind, true)
}

// skipWithoutFiles checks every condition of f that does not need pr's diff
// (files or size), so callers can skip rules for other repos, bases, authors,
// labels, or states before loading PR files.
func (f *PRFilter) skipWithoutFiles(pr *PullRequest, kind string) string {
	var flt PRFilter
	if f != nil {
		flt = *f
	}
	switch {
	case pr.State == "closed" || pr.State == "merged":
		return "closed"
	case pr.SupersededAt != nil:
		return "superseded"
	case kind == EvPRUpdated && pr.BotsPaused:
		return "paused with @waypoint pause"
	case kind == EvPRUpdated && pr.State == "draft" && !flt.Drafts && !pr.WipAuto:
		return "a draft"
	case kind == EvPRUpdated && !flt.Bots && len(flt.Authors) == 0 && isBotLogin(pr.Author):
		return "opened by a bot (" + pr.Author + ")"
	}
	if len(flt.Authors) > 0 && !matchAuthor(flt.Authors, pr.Author) {
		return "by " + cmp(pr.Author, "someone unknown")
	}
	if matchAuthor(flt.SkipAuthors, pr.Author) {
		return "by " + pr.Author
	}
	if len(flt.Repos) > 0 {
		if gs, err := newGlobSet(lowerAll(flt.Repos)); err == nil && !gs.match(strings.ToLower(pr.Repo)) {
			return "in " + pr.Repo
		}
	}
	if len(flt.Bases) > 0 {
		if gs, err := newGlobSet(flt.Bases); err == nil && !gs.match(pr.BaseRef) {
			return "into " + pr.BaseRef
		}
	}
	hasLabel := func(l string) bool {
		return slices.ContainsFunc(pr.Labels, func(x string) bool { return strings.EqualFold(x, strings.TrimSpace(l)) })
	}
	for _, l := range flt.Labels {
		if !hasLabel(l) {
			return "not labelled " + l
		}
	}
	for _, l := range flt.SkipLabels {
		if hasLabel(l) {
			return "labelled " + l
		}
	}
	if gs, err := newGlobSet(flt.SkipHeads); err == nil && gs.match(pr.HeadRef) {
		return "from " + pr.HeadRef
	}
	return ""
}

func (f *PRFilter) skipWith(pr *PullRequest, kind string, failClosed bool) string {
	if why := f.skipWithoutFiles(pr, kind); why != "" {
		return why
	}
	var flt PRFilter
	if f != nil {
		flt = *f
	}
	if flt.MinChangedLines > 0 || flt.MaxChangedLines > 0 {
		n, known := pr.changedLines()
		switch {
		case !known && pr.tooLarge && flt.MaxChangedLines > 0:
			return "too large to read"
		case !known && flt.MaxChangedLines > 0 && !failClosed:
			return "its size is unknown"
		case known && flt.MinChangedLines > 0 && n < flt.MinChangedLines:
			return fmt.Sprintf("only %d changed line%s", n, plural(n))
		case known && flt.MaxChangedLines > 0 && n > flt.MaxChangedLines:
			return fmt.Sprintf("%d changed lines", n)
		}
	}
	if len(flt.Paths) > 0 {
		gs, err := newGlobSet(flt.Paths)
		switch {
		case !pr.filesKnown:
			if !failClosed || pr.tooLarge {
				return "its files couldn't be read"
			}
		case err != nil || !slices.ContainsFunc(pr.files, gs.match):
			return "touches none of " + strings.Join(flt.Paths, ", ")
		}
	}
	if len(flt.SkipPaths) > 0 && pr.filesKnown && len(pr.files) > 0 {
		if gs, err := newGlobSet(flt.SkipPaths); err == nil && !slices.ContainsFunc(pr.files, func(p string) bool { return !gs.match(p) }) {
			return "only touches " + strings.Join(flt.SkipPaths, ", ")
		}
	}
	return ""
}

// needsFiles: checking the filter needs the files pr touches, or its size
// when the forge didn't report it.
func (f *PRFilter) needsFiles(pr *PullRequest) bool {
	if f == nil || pr.filesKnown || pr.tooLarge {
		return false
	}
	if len(f.Paths) > 0 || len(f.SkipPaths) > 0 {
		return true
	}
	_, known := pr.changedLines()
	return (f.MinChangedLines > 0 || f.MaxChangedLines > 0) && !known
}

func (f *PRFilter) validate() error {
	if f == nil {
		return nil
	}
	for _, list := range [][]string{f.Bases, f.SkipHeads} {
		if _, err := newGlobSet(list); err != nil {
			return invalid("branch pattern: %v", err)
		}
	}
	for _, list := range [][]string{f.Paths, f.SkipPaths} {
		if _, err := newGlobSet(list); err != nil {
			return invalid("path pattern: %v", err)
		}
	}
	if _, err := newGlobSet(f.Repos); err != nil {
		return invalid("repository pattern: %v", err)
	}
	for _, list := range [][]string{f.Authors, f.SkipAuthors, f.Labels, f.SkipLabels, f.Bases, f.SkipHeads, f.Paths, f.SkipPaths, f.Repos} {
		if len(list) > 50 {
			return invalid("a pull request condition can list at most 50 values")
		}
		for _, v := range list {
			if strings.TrimSpace(v) == "" || len(v) > 200 {
				return invalid("an empty or overlong value in a pull request condition")
			}
		}
	}
	switch {
	case f.MinChangedLines < 0 || f.MaxChangedLines < 0:
		return invalid("changed lines can't be negative")
	case f.MaxChangedLines > 0 && f.MinChangedLines > f.MaxChangedLines:
		return invalid("at least %d and at most %d changed lines can't both hold", f.MinChangedLines, f.MaxChangedLines)
	}
	return nil
}

// matchAuthor: login matches one of the patterns, where * is any run of
// characters and everything else is literal ("[bot]" too), ignoring case.
func matchAuthor(patterns []string, login string) bool {
	if login == "" {
		return false
	}
	for _, p := range patterns {
		parts := strings.Split(strings.ToLower(strings.TrimSpace(p)), "*")
		for n := range parts {
			parts[n] = regexp.QuoteMeta(parts[n])
		}
		if re, err := regexp.Compile("^" + strings.Join(parts, ".*") + "$"); err == nil && re.MatchString(strings.ToLower(login)) {
			return true
		}
	}
	return false
}

// changedLines is lines added plus deleted, as the forge or the diff said.
func (pr *PullRequest) changedLines() (int, bool) {
	if pr.Additions == nil || pr.Deletions == nil {
		return 0, false
	}
	return *pr.Additions + *pr.Deletions, true
}

// prFiles is what a pull request's diff said at one head.
type prFiles struct {
	Paths     []string       `json:"paths"`
	Additions int            `json:"additions"`
	Deletions int            `json:"deletions"`
	FileLines map[string]int `json:"file_lines,omitempty"`
	// FileHashes is a fixed-size 16-hex-char normalized diff digest per file
	// (O(num_files), immune to clean base-merge hunk shifts) used by footprint
	// scoping to spot files reverted back to their shipped/checked diff.
	FileHashes map[string]string `json:"file_hashes,omitempty"`
	// FileChanges holds base64-encoded sorted 4-byte FNV-1a hashes of each
	// file's added/deleted lines, capped at fileChangesMaxLines total across
	// the PR (smallest files first) so large lockfiles never bloat SQLite rows
	// while normal code files support exact changedSince line diffing
	// (WP-2642, audits 5492.3 and 5528.1).
	FileChanges map[string]string `json:"file_changes,omitempty"`
	TooLarge    bool              `json:"too_large,omitempty"`
}

// loadCachedPRFiles populates pr's files from the head-keyed cache stored in
// pull_requests without calling the forge. Returns true when a cached entry
// matching pr.HeadSHA was found and applied.
func (s *Service) loadCachedPRFiles(ctx context.Context, pr *PullRequest) bool {
	if pr.HeadSHA == "" {
		return false
	}
	var raw, sha string
	if err := s.db.R.QueryRowContext(ctx, `SELECT files, files_sha FROM pull_requests WHERE id = ?`, pr.ID).Scan(&raw, &sha); err != nil {
		s.log.WarnContext(ctx, "read a pull request's files", "pr", pr.ID, "err", err)
		return false
	}
	var pf prFiles
	if sha != pr.HeadSHA || json.Unmarshal([]byte(raw), &pf) != nil {
		return false
	}
	pr.applyFiles(pf)
	return true
}

// loadPRFiles fills in the files pr touches (and its size, when the forge
// didn't report one) from its diff at the head, read once per head and
// kept with the pull request. A diff that can't be read leaves them
// unknown: a paths condition then leaves the pull request out.
func (s *Service) loadPRFiles(ctx context.Context, pr *PullRequest) {
	if pr.HeadSHA == "" || s.loadCachedPRFiles(ctx, pr) {
		return
	}
	pf, ok := s.readPRFiles(ctx, pr)
	if !ok {
		return
	}
	b, _ := json.Marshal(pf)
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE pull_requests SET files = ?, files_sha = ? WHERE id = ? AND head_sha = ?`, string(b), pr.HeadSHA, pr.ID, pr.HeadSHA)
		return err
	})
	if err != nil {
		s.log.WarnContext(ctx, "keep a pull request's files", "pr", pr.ID, "err", err)
	}
	pr.applyFiles(pf)
}

func (pr *PullRequest) applyFiles(pf prFiles) {
	pr.tooLarge = pf.TooLarge
	if pf.TooLarge {
		return
	}
	pr.files, pr.filesKnown = pf.Paths, true
	pr.fileLines = pf.FileLines
	pr.fileHashes = pf.FileHashes
	pr.fileChanges = pf.FileChanges
	pr.diffLines = pf.Additions + pf.Deletions
	if pr.Additions == nil || pr.Deletions == nil {
		pr.Additions, pr.Deletions = ptr(pf.Additions), ptr(pf.Deletions)
	}
}

// readPRFiles asks the forge for the diff; false when it couldn't or the
// forge's head does not match pr.HeadSHA before and after the read (WP-2185:
// PRDiff reads by pull request number, so a stale or moved head must never be
// cached under pr.HeadSHA).
func (s *Service) readPRFiles(ctx context.Context, pr *PullRequest) (prFiles, bool) {
	cl, ok := s.Forges.(ForgePRs)
	if !ok {
		return prFiles{}, false
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return prFiles{}, false
	}
	if cur, err := cl.GetPR(ctx, f, pr.Repo, pr.Number); err != nil || cur == nil || !sameSHA(cur.HeadSHA, pr.HeadSHA) {
		return prFiles{}, false
	}
	diff, err := cl.PRDiff(ctx, f, pr.Repo, &ForgePR{Number: pr.Number, HeadSHA: pr.HeadSHA, BaseRef: pr.BaseRef, HeadRef: pr.HeadRef})
	if errors.Is(err, errDiffTooLarge) {
		if cur, cerr := cl.GetPR(ctx, f, pr.Repo, pr.Number); cerr != nil || cur == nil || !sameSHA(cur.HeadSHA, pr.HeadSHA) {
			return prFiles{}, false
		}
		return prFiles{TooLarge: true}, true
	} else if err != nil {
		s.log.WarnContext(ctx, "read a pull request's diff for its files", "repo", pr.Repo, "number", pr.Number, "err", err)
		return prFiles{}, false
	}
	if cur, err := cl.GetPR(ctx, f, pr.Repo, pr.Number); err != nil || cur == nil || !sameSHA(cur.HeadSHA, pr.HeadSHA) {
		return prFiles{}, false
	}
	return diffFiles(diff), true
}

// fileChangesMaxLines caps total per-line hashes stored in prFiles.FileChanges
// (4 raw bytes/line, base64-encoded => <= ~5.4 KiB across the entire map) so
// large lockfile or generated diffs never bloat pull_requests.files or
// pull_requests.footprint JSON rows (audit 5492.3). A renamed file's two paths
// share one charge (audit 5542.1), so the map holds at most twice that.
const fileChangesMaxLines = 1000

// diffFiles lists the files a unified diff touches and counts its added and
// deleted lines, both total and per file, along with a fixed-size normalized
// digest per file and bounded per-line change hashes for exact changedSince.
func diffFiles(diff string) prFiles {
	pf := prFiles{Paths: []string{}}
	fds := splitDiff(diff)
	if len(fds) == 0 {
		pf.Additions, pf.Deletions = diffAddDel(diff)
		return pf
	}
	changes := map[string][]uint32{}
	skippedChanges := map[string]bool{}
	// twin is the other side of each rename: its two paths hold the same
	// change ids, which spend the line budget once (audit 5542.1).
	twin := map[string]string{}
	for _, fd := range fds {
		adds, dels := diffAddDel(fd.text)
		pf.Additions += adds
		pf.Deletions += dels
		n := adds + dels
		h := udiff.ChangeHash(fd.text)[:16]
		var ids []uint32
		if n > 0 && n <= fileChangesMaxLines {
			ids = changedLineIDs(fd.text)
		}
		if fd.oldPath != "" && fd.path != "" && fd.oldPath != fd.path {
			twin[fd.oldPath], twin[fd.path] = fd.path, fd.oldPath
		}
		var seen []string
		for _, p := range []string{fd.oldPath, fd.path} {
			if p == "" || slices.Contains(seen, p) {
				continue
			}
			seen = append(seen, p)
			if !slices.Contains(pf.Paths, p) {
				pf.Paths = append(pf.Paths, p)
			}
			if n > 0 {
				if pf.FileLines == nil {
					pf.FileLines = map[string]int{}
				}
				pf.FileLines[p] += n
			}
			if pf.FileHashes == nil {
				pf.FileHashes = map[string]string{}
			}
			if prev := pf.FileHashes[p]; prev != "" {
				sum := sha256.Sum256([]byte(prev + "\n" + h))
				pf.FileHashes[p] = hex.EncodeToString(sum[:8])
			} else {
				pf.FileHashes[p] = h
			}
			if n > fileChangesMaxLines || len(changes[p])+len(ids) > fileChangesMaxLines {
				skippedChanges[p] = true
				delete(changes, p)
			} else if len(ids) > 0 && !skippedChanges[p] {
				changes[p] = append(changes[p], ids...)
			}
		}
	}
	if len(changes) > 0 {
		// Admit smallest files first so a large lockfile or generated diff
		// never starves normal code files out of the total line budget.
		order := make([]string, 0, len(changes))
		for p := range changes {
			order = append(order, p)
		}
		slices.SortFunc(order, func(a, b string) int {
			if d := len(changes[a]) - len(changes[b]); d != 0 {
				return d
			}
			return strings.Compare(a, b)
		})
		used := 0
		for _, p := range order {
			ids := changes[p]
			enc := encodeChangedLineIDs(ids)
			// A rename's second path repeats the first's ids: store both, charge once.
			free := false
			if t, ok := twin[p]; ok {
				free = pf.FileChanges[t] != "" && pf.FileChanges[t] == enc
			}
			if !free && used+len(ids) > fileChangesMaxLines {
				continue
			}
			if pf.FileChanges == nil {
				pf.FileChanges = map[string]string{}
			}
			pf.FileChanges[p] = enc
			if !free {
				used += len(ids)
			}
		}
	}
	return pf
}

// changedLineIDs hashes each added or deleted line inside a unified diff's
// hunks (sign included) into a 32-bit FNV-1a digest.
func changedLineIDs(diff string) []uint32 {
	var ids []uint32
	inHunk := false
	for l := range strings.SplitSeq(diff, "\n") {
		switch {
		case strings.HasPrefix(l, "diff --git "):
			inHunk = false
		case strings.HasPrefix(l, "@@"):
			inHunk = true
		case inHunk && (strings.HasPrefix(l, "+") || strings.HasPrefix(l, "-")):
			h := fnv.New32a()
			_, _ = h.Write([]byte(l))
			ids = append(ids, h.Sum32())
		}
	}
	return ids
}

func encodeChangedLineIDs(ids []uint32) string {
	slices.Sort(ids)
	buf := make([]byte, len(ids)*4)
	for i, id := range ids {
		binary.BigEndian.PutUint32(buf[i*4:], id)
	}
	return base64.RawStdEncoding.EncodeToString(buf)
}

// changedSince counts the symmetric difference between two files' encoded
// FileChanges multisets (changed lines present in one head's diff against base
// but not the other). Returns ok=false if either value is malformed.
func changedSince(wasB64, isB64 string) (int, bool) {
	was, err1 := base64.RawStdEncoding.DecodeString(wasB64)
	is, err2 := base64.RawStdEncoding.DecodeString(isB64)
	if err1 != nil || err2 != nil || len(was)%4 != 0 || len(is)%4 != 0 {
		return 0, false
	}
	n, i, j := 0, 0, 0
	for i < len(was) && j < len(is) {
		a := binary.BigEndian.Uint32(was[i : i+4])
		b := binary.BigEndian.Uint32(is[j : j+4])
		switch {
		case a == b:
			i += 4
			j += 4
		case a < b:
			i += 4
			n++
		default:
			j += 4
			n++
		}
	}
	return n + (len(was)-i)/4 + (len(is)-j)/4, true
}

// diffAddDel counts the added and deleted lines inside hunks of a unified diff.
func diffAddDel(diff string) (adds, dels int) {
	inHunk := false
	for l := range strings.SplitSeq(diff, "\n") {
		switch {
		case strings.HasPrefix(l, "diff --git "):
			inHunk = false
		case strings.HasPrefix(l, "@@"):
			inHunk = true
		case !inHunk:
		case strings.HasPrefix(l, "+"):
			adds++
		case strings.HasPrefix(l, "-"):
			dels++
		}
	}
	return adds, dels
}
