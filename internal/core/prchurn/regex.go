package prchurn

import (
	stdcmp "cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

type parsedFileDiff struct {
	path  string
	hunks []parsedHunk
}

type parsedHunk struct {
	oldStart int
	newStart int
	newCount int
	symbol   string
	removed  []diffLine
	added    []diffLine
}

type diffLine struct {
	line int
	text string
}

var (
	diffHunkHeaderRE = lazyre.New(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@(?:\s*(.*))?$`)
	symbolNameRE     = lazyre.New(`(?i)\b(?:func|def|function|fn|class|method|async\s+def|async\s+function)\s+(?:\([^)]*\)\s+)?([A-Za-z_][A-Za-z0-9_]*)\b`)

	// Regex literal constructor patterns across Go, Python, JS/TS, Rust, Java, C#, Ruby.
	regexConstructors = []struct {
		kind string
		re   *lazyre.Regexp
	}{
		{"regexp.MustCompile", lazyre.New(`\bregexp\.MustCompile(?:POSIX)?\s*\((.+)\)`)},
		{"regexp.Compile", lazyre.New(`\bregexp\.Compile(?:POSIX)?\s*\((.+)\)`)},
		{"lazyre.New", lazyre.New(`\blazyre\.New\s*\((.+)\)`)},
		{"re.compile", lazyre.New(`\b(?:re|regex)\.compile\s*\((.+)\)`)},
		{"new RegExp", lazyre.New(`\bnew\s+RegExp\s*\((.+)\)`)},
		{"Regex::new", lazyre.New(`\bRegex(?:Builder|Set)?::new\s*\((.+)\)`)},
		{"Pattern.compile", lazyre.New(`\bPattern\.compile\s*\((.+)\)`)},
		{"Regexp.new", lazyre.New(`\bRegexp\.new\s*\((.+)\)`)},
		{"new Regex", lazyre.New(`\bnew\s+Regex\s*\((.+)\)`)},
	}

	// JS/TS/Ruby regex literal assignment: const fooRe = /pattern/gi;
	jsRegexLiteralRE = lazyre.New(`(?:(?:const|let|var)\s+|[\w.]+\s*[:=]\s*)/((?:\\/|[^/\n])+)/[gimsuydvx]*\s*(?:[;,)\]]|$)`)

	// Left-hand side identifier assignment on a regex declaration line.
	lhsAssignRE = lazyre.New(`^\s*(?:(?:export\s+)?(?:const|let|var|final|static|private|public|pub|readonly|val)\s+)*([A-Za-z_][A-Za-z0-9_]*)\s*(?::?=|:)`)
)

func parseUnifiedDiff(diff string) []parsedFileDiff {
	var files []parsedFileDiff
	var curFile *parsedFileDiff
	var curHunk *parsedHunk
	var oldPath string
	oldLine, newLine := 0, 0
	oldRem, newRem := 0, 0

	flushHunk := func() {
		if curFile != nil && curHunk != nil {
			curFile.hunks = append(curFile.hunks, *curHunk)
		}
		curHunk = nil
	}
	flushFile := func() {
		flushHunk()
		if curFile != nil && curFile.path != "" {
			files = append(files, *curFile)
		}
		curFile = nil
	}

	for raw := range strings.SplitSeq(diff, "\n") {
		l := strings.TrimRight(raw, "\r")
		switch {
		case strings.HasPrefix(l, "diff --git "):
			flushFile()
			curFile = &parsedFileDiff{}
			if _, b, ok := strings.Cut(l, " b/"); ok {
				curFile.path = NormalizePath(b)
			}
			oldPath = ""
		case strings.HasPrefix(l, "--- ") && curHunk == nil:
			if curFile == nil || len(curFile.hunks) > 0 {
				flushFile()
				curFile = &parsedFileDiff{}
			}
			p := strings.TrimRight(strings.TrimPrefix(l, "--- "), "\t")
			if p != "/dev/null" {
				oldPath = NormalizePath(p)
			}
		case strings.HasPrefix(l, "+++ ") && curHunk == nil:
			if curFile == nil {
				curFile = &parsedFileDiff{}
			}
			p := strings.TrimRight(strings.TrimPrefix(l, "+++ "), "\t")
			if p == "/dev/null" {
				curFile.path = oldPath
			} else {
				curFile.path = NormalizePath(p)
			}
		case strings.HasPrefix(l, "rename to ") && curHunk == nil:
			if curFile != nil {
				curFile.path = NormalizePath(strings.TrimPrefix(l, "rename to "))
			}
		case strings.HasPrefix(l, "@@ "):
			if curFile == nil {
				continue
			}
			flushHunk()
			if m := diffHunkHeaderRE.FindStringSubmatch(l); m != nil {
				os, _ := strconv.Atoi(m[1])
				oc := 1
				if m[2] != "" {
					oc, _ = strconv.Atoi(m[2])
				}
				ns, _ := strconv.Atoi(m[3])
				nc := 1
				if m[4] != "" {
					nc, _ = strconv.Atoi(m[4])
				}
				sym := strings.TrimSpace(CleanText(extractHunkSymbol(m[5])))
				curHunk = &parsedHunk{oldStart: os, newStart: ns, newCount: nc, symbol: sym}
				oldLine, newLine = os, ns
				oldRem, newRem = oc, nc
			}
		case curHunk != nil && strings.HasPrefix(l, "-"):
			curHunk.removed = append(curHunk.removed, diffLine{line: oldLine, text: l[1:]})
			oldLine++
			oldRem--
		case curHunk != nil && strings.HasPrefix(l, "+"):
			curHunk.added = append(curHunk.added, diffLine{line: newLine, text: l[1:]})
			newLine++
			newRem--
		case curHunk != nil && (strings.HasPrefix(l, " ") || l == ""):
			oldLine++
			newLine++
			oldRem--
			newRem--
		}
		// A hunk header says how many lines it holds, so a "--- " or "+++ "
		// after the last of them is the next file's header, not a changed line.
		if curHunk != nil && oldRem <= 0 && newRem <= 0 {
			flushHunk()
		}
	}
	flushFile()
	return files
}

func extractHunkSymbol(header string) string {
	header = strings.TrimSpace(header)
	if header == "" {
		return ""
	}
	if m := symbolNameRE.FindStringSubmatch(header); m != nil {
		return m[1]
	}
	return ""
}

type regexHit struct {
	identity string
	kind     string
	expr     string
	line     int
	// anon: neither a name it is assigned to nor an enclosing symbol says
	// which regex it is. Its identity is only its kind; where it is (its
	// place in the hunk, then how near the streak's last line it is) says
	// the rest, since a line number moves as lines above it change.
	anon bool
}

// anonRegexWindow is how near (in lines) an unnamed regex mutated in one
// push must be to where an unnamed one of the same kind was last mutated to
// continue its streak: the +/-30-line hunk window of the file and hunk rules.
const anonRegexWindow = 30

func extractRegexHit(line int, text, enclosingSymbol string) (regexHit, bool) {
	trimmed := strings.TrimSpace(text)
	// Skip pure comment lines.
	if trimmed == "" || strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "/*") || strings.HasPrefix(trimmed, "*") {
		return regexHit{}, false
	}
	kind, expr := "", ""
	for _, c := range regexConstructors {
		if m := c.re.FindStringSubmatch(trimmed); m != nil {
			kind, expr = c.kind, strings.TrimSpace(m[1])
			break
		}
	}
	if kind == "" {
		if m := jsRegexLiteralRE.FindStringSubmatch(trimmed); m != nil {
			kind, expr = "regex-literal", strings.TrimSpace(m[1])
		}
	}
	if kind == "" {
		return regexHit{}, false
	}
	identity := ""
	if m := lhsAssignRE.FindStringSubmatch(trimmed); m != nil {
		id := m[1]
		if !isIgnoredLHS(id) {
			identity = id
		}
	}
	anon := false
	if identity == "" {
		if enclosingSymbol != "" {
			identity = enclosingSymbol + ":" + kind
		} else {
			identity, anon = kind, true
		}
	}
	return regexHit{identity: identity, kind: kind, expr: expr, line: line, anon: anon}, true
}

func isIgnoredLHS(id string) bool {
	switch strings.ToLower(id) {
	case "return", "if", "for", "switch", "case", "var", "const", "let", "type":
		return true
	}
	return false
}

type regexMutation struct {
	path     string
	identity string
	kind     string
	line     int
	// anon: an unnamed regex (regexHit.anon); oldLine is where it was
	// before this push, which is where its streak last left it.
	anon    bool
	oldLine int
}

// extractCommitRegexMutations extracts regex literals that were modified
// (removed and re-added with a different pattern) or deleted in a single
// commit diff. Named ones pair by name across the file's diff; unnamed ones
// pair within their hunk, the k-th removed of a kind with the k-th added of
// that kind, so a hunk that shifts lines doesn't split one regex into two.
// deleted holds named deletions by path and identity, anonDeleted the
// unnamed ones with the line they were removed from.
func extractCommitRegexMutations(diff string) (mutated []regexMutation, deleted map[string]bool, anonDeleted []regexMutation) {
	deleted = map[string]bool{}
	for _, fd := range parseUnifiedDiff(diff) {
		remByID := map[string]regexHit{}
		addByID := map[string]regexHit{}
		for _, h := range fd.hunks {
			remAnon := map[string][]regexHit{}
			addAnon := map[string][]regexHit{}
			var kinds []string
			for _, dl := range h.removed {
				if hit, ok := extractRegexHit(dl.line, dl.text, h.symbol); ok {
					if hit.anon {
						if remAnon[hit.kind] == nil && addAnon[hit.kind] == nil {
							kinds = append(kinds, hit.kind)
						}
						remAnon[hit.kind] = append(remAnon[hit.kind], hit)
						continue
					}
					remByID[hit.identity] = hit
				}
			}
			for _, dl := range h.added {
				if hit, ok := extractRegexHit(dl.line, dl.text, h.symbol); ok {
					if hit.anon {
						if remAnon[hit.kind] == nil && addAnon[hit.kind] == nil {
							kinds = append(kinds, hit.kind)
						}
						addAnon[hit.kind] = append(addAnon[hit.kind], hit)
						continue
					}
					addByID[hit.identity] = hit
				}
			}
			for _, kind := range kinds {
				rems, adds := remAnon[kind], addAnon[kind]
				for i, rem := range rems {
					if i >= len(adds) {
						anonDeleted = append(anonDeleted, regexMutation{path: fd.path, identity: kind, kind: kind, anon: true, line: rem.line, oldLine: rem.line})
						continue
					}
					if add := adds[i]; rem.expr != add.expr {
						mutated = append(mutated, regexMutation{path: fd.path, identity: kind, kind: kind, line: add.line, anon: true, oldLine: rem.line})
					}
				}
			}
		}
		for id, rem := range remByID {
			add, ok := addByID[id]
			key := fd.path + "\x00" + id
			if !ok {
				deleted[key] = true
				continue
			}
			if rem.expr != add.expr {
				mutated = append(mutated, regexMutation{
					path:     fd.path,
					identity: id,
					kind:     add.kind,
					line:     add.line,
					oldLine:  rem.line,
				})
			}
		}
	}
	slices.SortStableFunc(mutated, func(a, b regexMutation) int {
		if c := strings.Compare(a.path, b.path); c != 0 {
			return c
		}
		if c := strings.Compare(a.identity, b.identity); c != 0 {
			return c
		}
		return stdcmp.Compare(a.oldLine, b.oldLine)
	})
	return mutated, deleted, anonDeleted
}

// detectHeuristicChurn checks for consecutive review-fix commits mutating the
// same regex literal across >= HeuristicChurnRounds review rounds.
func detectHeuristicChurn(pushes []Push, findings []Finding, th Thresholds) []RegexChurn {
	if len(pushes) == 0 {
		return nil
	}

	// Map each round key to whether it had findings (PR-level and per-file).
	roundHasFindings := map[string]bool{}
	fileRoundFindings := map[string]map[string]bool{}
	for _, f := range findings {
		if f.RoundKey == "" {
			continue
		}
		roundHasFindings[f.RoundKey] = true
		if f.Path != "" {
			if fileRoundFindings[f.Path] == nil {
				fileRoundFindings[f.Path] = map[string]bool{}
			}
			fileRoundFindings[f.Path][f.RoundKey] = true
		}
	}

	type streakState struct {
		path      string
		identity  string
		kind      string
		rounds    map[string]bool
		commits   []string
		lastLine  int
		bestCount int
		best      RegexChurn
	}
	streaks := map[string]*streakState{}
	// anonStreaks are the unnamed regexes' streaks in the order they began,
	// so the nearest one is picked the same way every time.
	var anonStreaks []*streakState
	// nearestAnon is the streak of the unnamed regex of kind in path that
	// was last left within anonRegexWindow lines of line, nearest first.
	nearestAnon := func(path, kind string, line int) *streakState {
		var best *streakState
		bestDist := anonRegexWindow + 1
		for _, st := range anonStreaks {
			if st.path != path || st.kind != kind {
				continue
			}
			if d := max(st.lastLine-line, line-st.lastLine); d < bestDist {
				best, bestDist = st, d
			}
		}
		return best
	}
	reset := func(st *streakState) {
		st.rounds = map[string]bool{}
		st.commits = nil
		st.bestCount = 0
		st.best = RegexChurn{}
	}

	// Walk pushes chronologically. A push P is considered a review-fix commit
	// responding to the latest prior review round that had findings (or P.PrevSHA
	// if that had findings, or the babysit trigger round).
	latestPRFindingRound := ""
	latestFileFindingRound := map[string]string{}

	// If findings existed on a SHA before the first push in pushes (e.g., initial
	// PR open commit not listed in pushes), seed latest finding rounds from those
	// findings.
	pushSHAs := map[string]bool{}
	for _, p := range pushes {
		if p.SHA != "" {
			pushSHAs[p.SHA] = true
		}
	}
	for _, f := range findings {
		if f.RoundKey != "" && !pushSHAs[f.RoundKey] {
			latestPRFindingRound = f.RoundKey
			if f.Path != "" {
				latestFileFindingRound[f.Path] = f.RoundKey
			}
		}
	}

	for idx, p := range pushes {
		if strings.TrimSpace(p.Diff) != "" {
			mutated, deleted, anonDeleted := extractCommitRegexMutations(p.Diff)
			// A regex removed or replaced rather than tweaked ends its streak.
			for key := range deleted {
				if st := streaks[key]; st != nil {
					reset(st)
				}
			}
			for _, d := range anonDeleted {
				if st := nearestAnon(d.path, d.kind, d.oldLine); st != nil {
					reset(st)
				}
			}
			for _, m := range mutated {
				triggerRound := latestFileFindingRound[m.path]
				if triggerRound == "" {
					triggerRound = latestPRFindingRound
				}
				if triggerRound == "" && p.PrevSHA != "" && roundHasFindings[p.PrevSHA] {
					triggerRound = p.PrevSHA
				}
				if triggerRound == "" && p.Source == "babysit" {
					triggerRound = fmt.Sprintf("babysit:%d", idx)
				}
				if triggerRound == "" {
					// Initial authoring commit before any review findings: not a review-fix commit.
					continue
				}
				var st *streakState
				if m.anon {
					if st = nearestAnon(m.path, m.kind, m.oldLine); st == nil {
						st = &streakState{
							path:     m.path,
							identity: fmt.Sprintf("L%d:%s", m.line, m.kind),
							kind:     m.kind,
							rounds:   map[string]bool{},
						}
						anonStreaks = append(anonStreaks, st)
					}
				} else {
					key := m.path + "\x00" + m.identity
					if st = streaks[key]; st == nil {
						st = &streakState{
							path:     m.path,
							identity: m.identity,
							kind:     m.kind,
							rounds:   map[string]bool{},
						}
						streaks[key] = st
					}
				}
				st.kind = m.kind
				st.lastLine = m.line
				st.rounds[triggerRound] = true
				shaLabel := shortSHA(p.SHA)
				if shaLabel == "" {
					shaLabel = fmt.Sprintf("push-%d", idx+1)
				}
				if len(st.commits) == 0 || st.commits[len(st.commits)-1] != shaLabel {
					st.commits = append(st.commits, shaLabel)
				}
				if len(st.rounds) >= th.HeuristicChurnRounds && len(st.rounds) >= st.bestCount {
					st.bestCount = len(st.rounds)
					st.best = RegexChurn{
						Path:     st.path,
						Identity: st.identity,
						Kind:     st.kind,
						Rounds:   len(st.rounds),
						Commits:  slices.Clone(st.commits),
						LastLine: st.lastLine,
					}
				}
			}
		}
		// Advance finding round markers after processing this push so findings
		// posted ON push p become the trigger round for subsequent fix pushes.
		if p.SHA != "" && roundHasFindings[p.SHA] {
			latestPRFindingRound = p.SHA
			for fp, rmap := range fileRoundFindings {
				if rmap[p.SHA] {
					latestFileFindingRound[fp] = p.SHA
				}
			}
		}
	}

	var out []RegexChurn
	for _, st := range streaks {
		if st.bestCount >= th.HeuristicChurnRounds {
			out = append(out, st.best)
		}
	}
	for _, st := range anonStreaks {
		if st.bestCount >= th.HeuristicChurnRounds {
			out = append(out, st.best)
		}
	}
	slices.SortStableFunc(out, func(a, b RegexChurn) int {
		if c := stdcmp.Compare(b.Rounds, a.Rounds); c != 0 {
			return c
		}
		if c := strings.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return strings.Compare(a.Identity, b.Identity)
	})
	return out
}
