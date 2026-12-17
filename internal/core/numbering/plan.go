// Package numbering is the rule for files whose names start with a number that
// gives their order, and how a file's new name is written where text mentions
// the old (WP-1815). It reads no database and no forge.
package numbering

// Files whose names start with a number that gives their order (migrations)
// are numbered so that what an open pull request adds comes after what is on
// the base and after what pull requests ahead of it add. Plan is the only
// place that decides.

import (
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// PR is an open pull request as the rule sees it.
type PR struct {
	ID     int64
	Number int
	Place  int      // its place in the merge line, -1 for none
	Fixed  bool     // immutable (fork/outside/too large): keep its numbers in taken without moving them
	Adds   []string // the numbered files it adds (paths)
}

// Move renames one file of a pull request.
type Move struct {
	PR       int64
	From, To string
	Why      Reason
	By       int // the pull request whose number it clashes with (WhyPR, WhyLine)
}

// Duplicate is a numbered file whose (directory, non-numeric suffix) already
// exists on the base branch or in an earlier open pull request (WP-2512).
// Plan does not emit a Move for it so identically-suffixed migrations across
// duplicate PRs are surfaced rather than silently renumbered.
type Duplicate struct {
	PR       int64
	File     string // clashing file path in PR
	Existing string // matching file path on base or in the earlier pull request
	Why      Reason // WhyBase or WhyPR
	By       int    // conflicting pull request number (0 when Why == WhyBase)
}

type Reason int

const (
	WhyBase  Reason = iota // the number is not above the base's
	WhyPR                  // another pull request ahead adds it
	WhyLine                // a line member ahead adds a higher one
	WhyAfter               // an earlier file of the same pull request moved
)

// FileNumber is the digits a file's name starts with.
func FileNumber(p string) (n, width int, ok bool) {
	b := path.Base(p)
	for width < len(b) && b[width] >= '0' && b[width] <= '9' {
		width++
	}
	if width == 0 || width > 9 {
		return 0, 0, false
	}
	n, _ = strconv.Atoi(b[:width])
	return n, width, true
}

// FileSuffix returns the cleaned directory and lower-cased non-numeric suffix
// of a numbered file (e.g. "internal/db/migrations", "_periodic_reviews.sql").
// It returns ok=false when p is not a numbered file or has no descriptive stem
// beyond its leading digits and file extension (e.g. "0007.sql").
func FileSuffix(p string) (dir, suffix string, ok bool) {
	_, width, numOK := FileNumber(p)
	if !numOK {
		return "", "", false
	}
	b := path.Base(p)
	rest := b[width:]
	stem := strings.TrimSuffix(rest, path.Ext(b))
	hasWord := false
	for _, r := range stem {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasWord = true
			break
		}
	}
	if !hasWord {
		return "", "", false
	}
	return path.Dir(p), strings.ToLower(rest), true
}

// withNumber is p with its number replaced by n, in the width it had; false
// when n needs more digits, which would put the file after others in the
// sort that names give.
func withNumber(p string, n int) (string, bool) {
	_, w, _ := FileNumber(p)
	if len(strconv.Itoa(n)) > w {
		return "", false
	}
	b := path.Base(p)
	return path.Join(path.Dir(p), fmt.Sprintf("%0*d", w, n)+b[w:]), true
}

// Plan says which files to rename. base lists the numbered files on
// the base's tip. Pull requests are taken in the merge line's order, then those
// outside it, the Fixed ones first, each group by number. A file whose
// (directory, non-numeric suffix) already exists on the base or in an earlier
// open pull request is never renumbered and is reported in dups instead
// (WP-2512). Otherwise a file breaks the rule when its number is not above the
// base's highest, is one an earlier pull request adds, or (in the line) is not
// above the highest a line member ahead adds. It and the pull request's later
// non-duplicate files move to numbers above everything on the base and in open
// pull requests, so a rename never makes a pull request outside the line break
// the rule. A file whose new number would not fit its width is not moved, nor
// are the pull request's later files: stuck lists them.
func Plan(base []string, prs []PR) (moves []Move, stuck []string, dups []Duplicate) {
	type suffixKey struct {
		dir, suffix string
	}
	type suffixOwner struct {
		path string
		why  Reason
		by   int
	}
	seenSuffix := map[suffixKey]suffixOwner{}
	maxBase := 0
	for _, p := range base {
		if n, _, ok := FileNumber(p); ok {
			maxBase = max(maxBase, n)
			if dir, suf, sok := FileSuffix(p); sok {
				k := suffixKey{dir, suf}
				if _, exists := seenSuffix[k]; !exists {
					seenSuffix[k] = suffixOwner{path: p, why: WhyBase}
				}
			}
		}
	}
	top := maxBase
	type add struct {
		path string
		n    int
	}
	adds := map[int64][]add{}
	for _, pr := range prs {
		for _, p := range pr.Adds {
			if n, _, ok := FileNumber(p); ok {
				adds[pr.ID] = append(adds[pr.ID], add{p, n})
				top = max(top, n)
			}
		}
		slices.SortFunc(adds[pr.ID], func(a, b add) int {
			if a.n != b.n {
				return a.n - b.n
			}
			return strings.Compare(a.path, b.path)
		})
	}
	order := slices.Clone(prs)
	slices.SortStableFunc(order, func(a, b PR) int {
		switch {
		case a.Place >= 0 && b.Place >= 0:
			return a.Place - b.Place
		case a.Place >= 0:
			return -1
		case b.Place >= 0:
			return 1
		case a.Fixed != b.Fixed:
			// One that can't move claims its numbers before any that can.
			if a.Fixed {
				return -1
			}
			return 1
		}
		return a.Number - b.Number
	})
	taken := map[int]int{} // number → the pull request (number) of the earlier one that adds it
	lineMax, lineBy := 0, 0
	type suffixClaim struct {
		k    suffixKey
		path string
	}
	for _, pr := range order {
		fs := adds[pr.ID]
		var prSuffixes []suffixClaim
		inPRSuffix := map[suffixKey]string{}
		if pr.Fixed {
			for _, f := range fs {
				if dir, suf, sok := FileSuffix(f.path); sok {
					k := suffixKey{dir, suf}
					if owner, exists := seenSuffix[k]; exists {
						dups = append(dups, Duplicate{PR: pr.ID, File: f.path, Existing: owner.path, Why: owner.why, By: owner.by})
					} else if prev, dupInPR := inPRSuffix[k]; dupInPR {
						dups = append(dups, Duplicate{PR: pr.ID, File: f.path, Existing: prev, Why: WhyPR, By: pr.Number})
					} else {
						inPRSuffix[k] = f.path
						prSuffixes = append(prSuffixes, suffixClaim{k: k, path: f.path})
					}
				}
				if _, ok := taken[f.n]; !ok {
					taken[f.n] = pr.Number
				}
				if pr.Place >= 0 && f.n > lineMax {
					lineMax, lineBy = f.n, pr.Number
				}
			}
			for _, sc := range prSuffixes {
				if _, exists := seenSuffix[sc.k]; !exists {
					seenSuffix[sc.k] = suffixOwner{path: sc.path, why: WhyPR, by: pr.Number}
				}
			}
			continue
		}
		moved, blocked := false, false
		var final []int
		for _, f := range fs {
			if dir, suf, sok := FileSuffix(f.path); sok {
				k := suffixKey{dir, suf}
				if owner, exists := seenSuffix[k]; exists {
					dups = append(dups, Duplicate{PR: pr.ID, File: f.path, Existing: owner.path, Why: owner.why, By: owner.by})
					final = append(final, f.n) // keep its number unmoved
					continue
				}
				if prev, dupInPR := inPRSuffix[k]; dupInPR {
					dups = append(dups, Duplicate{PR: pr.ID, File: f.path, Existing: prev, Why: WhyPR, By: pr.Number})
					final = append(final, f.n) // keep its number unmoved
					continue
				}
				inPRSuffix[k] = f.path
				prSuffixes = append(prSuffixes, suffixClaim{k: k, path: f.path})
			}
			n, why, by := f.n, WhyAfter, 0
			if !moved {
				t, dup := taken[n]
				switch {
				case n <= maxBase:
					moved, why = true, WhyBase
				case dup:
					moved, why, by = true, WhyPR, t
				case pr.Place >= 0 && n <= lineMax:
					moved, why, by = true, WhyLine, lineBy
				}
			}
			if moved {
				to, ok := withNumber(f.path, top+1)
				if blocked || !ok {
					blocked = true
					stuck = append(stuck, f.path)
					final = append(final, f.n) // it keeps its number
					continue
				}
				top++
				moves = append(moves, Move{PR: pr.ID, From: f.path, To: to, Why: why, By: by})
				n = top
			}
			final = append(final, n)
		}
		for _, n := range final {
			if _, ok := taken[n]; !ok {
				taken[n] = pr.Number
			}
			if pr.Place >= 0 && n > lineMax {
				lineMax, lineBy = n, pr.Number
			}
		}
		for _, sc := range prSuffixes {
			if _, exists := seenSuffix[sc.k]; !exists {
				seenSuffix[sc.k] = suffixOwner{path: sc.path, why: WhyPR, by: pr.Number}
			}
		}
	}
	return moves, stuck, dups
}
