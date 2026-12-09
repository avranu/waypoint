package main

import (
	"errors"
	"flag"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// shipCmd is wp ship, wp done and wp finish: one command finishes a task,
// and what the checkout holds decides how, not which name the agent picked
// (WP-608). Picking wp done where code should ship left the code on a
// branch nobody looked at again.
var shipCmd = &command{
	name: "ship", aliases: []string{"done", "finish"}, group: "Tasks", args: "[KEY...] [-m SUMMARY] [--check CMD] [--summary REPLY]",
	summary: "finish a task: ship its code in a pull request, or move it on",
	about: `Finishes the task you hold (or KEY...; up to 6 in one project for a single PR).

With code to ship (staged changes, unpushed commits, or a branch with commits
for the task): runs wp test (or --check CMD; --no-check skips), commits staged
changes with -m, pushes, opens the PR (with Waypoint's auto-generated body),
arms auto-merge and babysitting, and moves the task to In Review.
A person merges (not armed) where the repo's Merge automatically is off or
covers only other base branches, and where the head is outside the repo. A pull
request already open from the branch for another task is pushed to but not armed
or babysat: your task is linked to it and stays In Review until it merges.
With nothing to ship: moves the task to its next step or Done. Uncommitted files
with nothing else to ship are refused unless you stage them or pass --no-ship.

Pre-PR adversarial review (when enabled in autopilot): --review schedules it,
--skip-review WHY opens the PR directly, or omit both to do whichever fits.
When held for review or waiting on first CI checks, wp ship waits up to
--wait-timeout (default 90m) and prints findings or failures (--no-wait returns
immediately). Run in background and end your turn to be woken when done.

--summary sets your final reply so Waypoint can end your turn on a clean ship,
or when a review round it waited on ends with the server sending the round's
pull request and nothing else needing you.`,
	examples: []string{
		`wp ship -m "Fix the redirect"`,
		`wp ship WP-12 --skip-review "docs only" -m "Update deploy docs"`,
		`wp done APP-12 -m "Reviewed: looks good"`,
		`wp ship -m "Add the page" --shot /live`,
		`wp ship -m "Fix the redirect" --check "make check" --summary "{task} shipped in PR #{pr}: keeps query string."`,
	},
	run: cmdFinish,
}

func cmdFinish(c *cli, args []string) error {
	fs := c.flags()
	f := addPROpenFlags(fs)
	msg := fs.String("message", "", "what you did: the commit message for staged changes, and the task's comment (`MARKDOWN`)")
	short(fs, "m", "message")
	so := addShipFlags(fs)
	check := fs.String("check", "", "run `CMD` first, in the tests slot (as wp testsum does), and ship only if it passes")
	noCheck := fs.Bool("no-check", false, "ship without running wp test first (CI still runs the whole suite on the pull request)")
	var shots multiFlag
	fs.Var(&shots, "shot", "first screenshot this page `URL` (or /PATH of this checkout's preview), as wp shot does (repeatable)")
	shotOpts := addShotFlags(fs)
	noShip := fs.Bool("no-ship", false, "finish without shipping what the checkout holds (it isn't this task's)")
	u := addUsageFlags(fs)
	hideFlags(fs, "caption", "delay", "out", "size", "timeout", "wait-for", "no-try", "tokens-in", "tokens-out", "cost", "model")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if err := f.checkBase(); err != nil {
		return c.usage("%s", err)
	}
	msgGiven := false
	checkGiven := false
	fs.Visit(func(fl *flag.Flag) {
		msgGiven = msgGiven || fl.Name == "message" || fl.Name == "m"
		so.summaryGiven = so.summaryGiven || fl.Name == "summary"
		checkGiven = checkGiven || fl.Name == "check"
	})
	keys, rest, keyErr := c.currentKeys(pos)
	given := keyErr == nil && len(rest) < len(pos)
	if keyErr != nil {
		if len(pos) > 0 && codeShape(pos[0]) != "" {
			return keyErr
		}
		keys, rest = nil, pos
	}
	if len(rest) > 0 {
		if len(shots) == 0 && looksLikeURL(rest[0]) {
			return c.usage("unexpected %q: to screenshot a page, give it with --shot URL", rest[0])
		}
		return c.usage("unexpected %q (the summary goes in -m)", joinArgs(rest))
	}
	if len(keys) > 1 && u.set() {
		return c.usage("usage is one task's: give one KEY")
	}
	if !given && len(keys) == 1 && !*noShip && c.finished(keys[0]) {
		keys = nil
	}
	shipping := false
	if !*noShip {
		if shipping, err = c.codeToShip(f, keys); err != nil {
			return err
		}
	}
	if shipping {
		if err := c.checkShipKeys(f, keys); err != nil {
			return err
		}
	}
	if shipping {
		if err := c.refuseDiagnoseRound(keys); err != nil {
			return err
		}
	}
	if !shipping && keyErr != nil {
		return keyErr
	}
	if intent, err := f.reviewIntent(); err != nil {
		return c.usage("%s", err)
	} else if !shipping && intent == "review" {
		_, _ = fmt.Fprintln(c.err, "Notice: there is no code here to ship, so no adversarial review; finishing the task.")
	} else if !shipping && intent != "auto" {
		return c.usage("there is no code here to ship, so no review or pull request either (wp ship without --review or --skip-review finishes the task)")
	}
	if !shipping && !*noShip {
		what, err := c.unshippedWork(keys)
		if err != nil {
			return err
		}
		if what != "" {
			return unshippedError(what)
		}
	}
	keepSummary := func() {
		if !so.summaryGiven {
			return
		}
		switch {
		case len(keys) > 0:
			for _, k := range upperKeys(keys) {
				c.keepSummary(k, *so.summary)
			}
		default:
			if branch, err := localGit("rev-parse", "--abbrev-ref", "HEAD"); err == nil {
				if m := branchKeyRE.FindStringSubmatch(branch); m != nil {
					c.keepSummary(m[1], *so.summary)
				}
			}
		}
	}
	if shipping {
		if held, compact, err := c.offerDeferred(f, so, keys); err != nil {
			return err
		} else if held {
			if !compact {
				keepSummary()
			}
			return nil
		}
	}
	c.clearShipEnd()
	switch {
	case !shipping && (checkGiven || so.summaryGiven):
		if !c.asJSON {
			_, _ = fmt.Fprintln(c.err, "Notice: there is no code here to ship, so --check didn't run and --summary doesn't end the turn; reply as usual.")
		}
	case checkGiven:
		if err := c.runShipCheck(*check); err != nil {
			keepSummary()
			return err
		}
	case shipping && !*noCheck:
		if err := c.runDefaultShipCheck(); err != nil {
			keepSummary()
			return err
		}
	}
	for _, k := range keys {
		c.objectiveShipNote(k)
	}
	if shipping {
		if len(keys) == 0 {
			c.noteRewrites(shipKey(nil), *f.base)
		}
		for _, k := range upperKeys(keys) {
			c.noteRewrites(k, *f.base)
		}
	}
	if len(shots) > 0 {
		if len(keys) == 0 {
			return c.usage("--shot goes on a task: give a KEY, or run wp shot KEY URL")
		}
		o, err := shotOpts()
		if err != nil {
			return c.usage("%s", err)
		}
		for _, k := range keys {
			if err := c.shoot(k, shots, o); err != nil {
				keepSummary()
				return fmt.Errorf("%w (%s is still open: fix the page or drop --shot, then run this again)", err, k)
			}
		}
	}
	if shipping {
		other, err := c.shipWork(f, so, *msg, msgGiven, keys, given)
		if err != nil {
			keepSummary()
		}
		if err != nil || !other || len(keys) == 0 {
			return err
		}
	}
	if err := c.finishDone(keys, *msg, u); err != nil {
		if len(shots) > 0 {
			return fmt.Errorf("%w (the pictures from --shot are already on the task: run this again without --shot)", err)
		}
		return err
	}
	if !shipping && !*noShip {
		if s := c.commitsLeftNotice(f, keys); s != "" {
			_, _ = fmt.Fprintln(c.err, "Notice: "+s)
		}
	}
	return nil
}

// codeToShip says whether the checkout here holds code for this finish to
// ship: staged changes, commits no remote has, or a branch with commits of
// its own beyond the base that has a pull request open, is named for the
// task, or (with at least one task open and no unmatched commit naming another
// task; WP-665, WP-2259) either:
//   - has commits belonging to every key being finished (every commit on a
//     branch named for another task; at least one commit per key on a generic
//     branch, allowing unkeyed follow-up commits),
//   - is a generic branch (not named for another task) that was held for a
//     pre-PR review for this exact set of keys in this checkout,
//   - or is a generic branch (not named for another task) in a checkout whose
//     claim matches this exact set of keys,
//
// or (with no task held) is simply the branch being worked on. Any other
// branch with no pull request open is left alone: its work may have merged
// already (squashed), or be another's. The error is a task whose commits or
// ownership decide it but which can't be read: open, its commits would ship;
// finished, they have landed. Either guess does harm (a pull request for
// merged work, or a task finished with its commits left behind), so neither
// happens.
func (c *cli) codeToShip(f prOpenFlags, keys []string) (bool, error) {
	top := cwdCheckout()
	if top == "" {
		return false, nil
	}
	if _, err := localGit("diff", "--cached", "--quiet"); err != nil && isExit(err, 1) {
		return true, nil
	}
	if unpushedCommits(top) > 0 {
		return true, nil
	}
	branch, err := localGit("rev-parse", "--abbrev-ref", "HEAD")
	if err != nil || branch == "" || branch == "HEAD" {
		return false, nil
	}
	base := baseRef(*f.base)
	if base == "" || strings.TrimPrefix(base, "origin/") == branch || len(commitsSince(base)) == 0 {
		return false, nil
	}
	if len(keys) == 0 {
		return true, nil
	}
	for _, k := range keys {
		if namesKey(branch, k) {
			return true, nil
		}
	}
	// Every key must be some commit's, held from an earlier pre-PR review on a
	// generic branch, or claimed in this checkout on a generic branch — and no
	// unmatched commit may name another task.
	subjects := ownCommitSubjects(base, branch)
	if len(subjects) > 0 {
		foreignCache := map[string]bool{}
		isForeign := func(cand string) (bool, error) {
			if v, ok := foreignCache[cand]; ok {
				return v, nil
			}
			v, err := c.isRealTask(cand)
			if err != nil {
				return false, err
			}
			foreignCache[cand] = v
			return v, nil
		}
		otherBranch, err := branchNamesOtherTaskWith(branch, keys, isForeign)
		if err != nil {
			return false, err
		}
		matched, ok, err := matchCommitSubjectsWith(subjects, branch, keys, isForeign)
		if err != nil {
			return false, err
		}
		allMatched := ok && !slices.ContainsFunc(keys, func(k string) bool { return !slices.Contains(matched, k) })
		otherTask := false
		if !allMatched && !otherBranch {
			otherTask, err = subjectsNameOtherKeyWith(subjects, keys, branch, isForeign)
			if err != nil {
				return false, err
			}
		}
		held := !allMatched && !otherBranch && !otherTask && c.hasHeldShip(top, branch, keys)
		claimed := !allMatched && !held && !otherBranch && !otherTask && c.checkoutClaimsKeys(top, branch, keys)
		if allMatched || held || claimed {
			seen := map[string]bool{}
			for _, k := range keys {
				uk := strings.ToUpper(strings.TrimSpace(k))
				if seen[uk] {
					continue
				}
				seen[uk] = true
				closed, err := c.taskClosed(k)
				if err != nil {
					return false, fmt.Errorf("can't tell whether %s is finished, so nothing was shipped or finished (%w); run this again, or --no-ship finishes it without its commits", k, err)
				}
				if !closed {
					return true, nil
				}
			}
		}
	}
	return c.prOpenFrom(f, branch), nil
}

// isRealTask reports whether cand exists as a task visible to this caller on
// the server, so visible foreign-project task keys (e.g. JH-12) disqualify a
// branch while technical dash-number tokens (e.g. UTF-8, HTTP-2, SHA-256) do
// not (WP-2259). Tasks in projects where the caller has RoleNone return 404 by
// design (internal/core/issues.go) and cannot be distinguished from absent
// keys client-side. Any non-404 error (including 403 when a token lacks
// issues:read) fails closed rather than guessing.
func (c *cli) isRealTask(cand string) (bool, error) {
	if c == nil || c.server() == "" {
		return false, nil
	}
	if _, err := c.call("GET", "/api/v1/issues/"+esc(cand), nil); err != nil {
		if isNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("can't tell whether %s is another task, so nothing was shipped or finished (%w); run this again, or --no-ship finishes without these commits", cand, err)
	}
	return true, nil
}

// ownCommitSubjects lists the subjects of non-merge commits on HEAD beyond
// base that do not belong to any branch HEAD is stacked on (matching openPR's
// stackedOn exclusion in cmd/wp/pr_open.go, where stacked parent branches
// become the pull request's base instead of shipping into main). Merge commits
// are excluded (--no-merges) while unpushed merged-in side-branch commits
// remain visible so they cannot bypass the other-task check (WP-665, WP-2259).
func ownCommitSubjects(base, branch string) []string {
	args := []string{"log", "--no-merges", "--format=%s", base + "..HEAD"}
	if not := stackedOn(base, branch); len(not) > 0 {
		args = append(append(args, "--not"), not...)
	}
	out, err := localGit(args...)
	if err != nil || strings.TrimSpace(out) == "" {
		return nil
	}
	return strings.Split(strings.TrimSpace(out), "\n")
}

// branchNamesOtherTaskWith says whether branch carries a task key outside
// keys. Any key sharing a project prefix with keys counts immediately; a token
// with another prefix counts when isForeign confirms it is a real task (so
// cross-project branch names like jh-12-work stay strict while technical
// branch names like t3/fix-utf-8 remain generic). When isForeign is nil, any
// extracted key outside keys counts.
func branchNamesOtherTaskWith(branch string, keys []string, isForeign func(string) (bool, error)) (bool, error) {
	prefixes := map[string]bool{}
	for _, k := range keys {
		if p := keyPrefix(k); p != "" {
			prefixes[p] = true
		}
	}
	for _, bk := range extractKeys(branch) {
		if slices.ContainsFunc(keys, func(k string) bool { return sameKey(k, bk) }) {
			continue
		}
		if prefixes[keyPrefix(bk)] || isForeign == nil {
			return true, nil
		}
		other, err := isForeign(bk)
		if err != nil || other {
			return other, err
		}
	}
	return false, nil
}

// commitsAllName says whether the commits this branch would ship, not ones it
// was stacked on, belong to key.
func commitsAllName(base, branch, key string) bool {
	_, ok := commitsAllNameAny(base, branch, []string{key})
	return ok
}

// commitsAllNameAny says whether the commits this branch would ship, not ones
// it was stacked on, belong to keys:
//   - On a branch named for another task (WP-665), every own commit subject
//     must name at least one key in keys.
//   - On a generic branch (WP-2259), at least one own commit subject must name
//     a key in keys, unkeyed follow-up commits (e.g. "Fix Audit #2772.1") are
//     allowed, and no unmatched commit subject may name a different task key.
//
// A commit body or merge subject only mentions a task.
func commitsAllNameAny(base, branch string, keys []string) ([]string, bool) {
	if len(keys) == 0 {
		return nil, false
	}
	subjects := ownCommitSubjects(base, branch)
	if len(subjects) == 0 {
		return nil, false
	}
	matched, ok, _ := matchCommitSubjectsWith(subjects, branch, keys, nil)
	return matched, ok
}

func matchCommitSubjectsWith(subjects []string, branch string, keys []string, isForeign func(string) (bool, error)) ([]string, bool, error) {
	if len(keys) == 0 || len(subjects) == 0 {
		return nil, false, nil
	}
	strict, err := branchNamesOtherTaskWith(branch, keys, isForeign)
	if err != nil {
		return nil, false, err
	}
	seen := map[string]bool{}
	var matched []string
	for _, subject := range subjects {
		commitMatched := false
		for _, k := range keys {
			if namesKey(subject, k) {
				commitMatched = true
				if !seen[k] {
					seen[k] = true
					matched = append(matched, k)
				}
			}
		}
		if !commitMatched {
			if strict {
				return nil, false, nil
			}
			other, err := namesOtherKeyWith(subject, keys, branch, isForeign)
			if err != nil {
				return nil, false, err
			}
			if other {
				return nil, false, nil
			}
		}
	}
	if len(matched) == 0 {
		return nil, false, nil
	}
	return matched, true, nil
}

func subjectsNameOtherKeyWith(subjects []string, keys []string, branch string, isForeign func(string) (bool, error)) (bool, error) {
	for _, subject := range subjects {
		commitMatched := false
		for _, k := range keys {
			if namesKey(subject, k) {
				commitMatched = true
				break
			}
		}
		if !commitMatched {
			other, err := namesOtherKeyWith(subject, keys, branch, isForeign)
			if err != nil || other {
				return other, err
			}
		}
	}
	return false, nil
}

// checkoutClaimsKeys reports whether this git checkout (including claims taken
// in any subdirectory of top) holds fresh claims (within claimMaxAge) recorded
// on this exact branch whose combined keys equal keys. Claims recorded on
// other branches or without a recorded branch are ignored.
func (c *cli) checkoutClaimsKeys(top, branch string, keys []string) bool {
	if top == "" || branch == "" || len(keys) == 0 {
		return false
	}
	var claimed []string
	for dir, cl := range c.state.Claims {
		if cl == nil || cl.top(dir) != top {
			continue
		}
		if !cl.ClaimedAt.IsZero() && time.Since(cl.ClaimedAt) > claimMaxAge {
			continue
		}
		if cl.Branch != branch {
			continue
		}
		claimed = addKeys(claimed, cl.keys()...)
	}
	return sameKeySet(claimed, keys)
}

// keyTokenRE matches the same 2..10-char ASCII project prefix + issue number
// shape as branchKeyRE (cmd/wp/pr_open.go) and internal/core/projects.go
// keyRE, without (?i) so Unicode case-folding (e.g. U+017F ſ, U+212A K) never
// matches.
var keyTokenRE = lazyre.New(`[A-Za-z][A-Za-z0-9]{1,9}-[0-9]+`)

// hasUnicodeWordBounds reports whether s[start:end] is bounded on both sides
// by non-letter, non-digit Unicode runes.
func hasUnicodeWordBounds(s string, start, end int) bool {
	before := start == 0
	if !before {
		r, _ := utf8.DecodeLastRuneInString(s[:start])
		before = !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}
	after := end == len(s)
	if !after {
		r, _ := utf8.DecodeRuneInString(s[end:])
		after = !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}
	return before && after
}

// extractKeys returns all task-key-shaped tokens (PREFIX-NUM) in text bounded
// by non-letter, non-digit Unicode runes, upper-cased.
func extractKeys(text string) []string {
	var out []string
	for _, loc := range keyTokenRE.FindAllStringIndex(text, -1) {
		if hasUnicodeWordBounds(text, loc[0], loc[1]) {
			out = append(out, strings.ToUpper(text[loc[0]:loc[1]]))
		}
	}
	return out
}

func keyPrefix(k string) string {
	k = strings.ToUpper(strings.TrimSpace(k))
	if p, _, ok := strings.Cut(k, "-"); ok {
		return p
	}
	return strings.TrimRight(k, "0123456789")
}

// namesOtherKeyWith checks whether subject names a task key outside keys: any
// key sharing a project prefix with keys or branch always counts; a token with
// another prefix counts when isForeign confirms it is a real task on the
// server (so foreign-project tasks like JH-12 disqualify the branch without
// mistaking technical tokens like UTF-8 or HTTP-2 for tasks).
func namesOtherKeyWith(subject string, keys []string, branch string, isForeign func(string) (bool, error)) (bool, error) {
	prefixes := map[string]bool{}
	for _, k := range keys {
		if p := keyPrefix(k); p != "" {
			prefixes[p] = true
		}
	}
	if isForeign == nil {
		for _, bk := range extractKeys(branch) {
			if p := keyPrefix(bk); p != "" {
				prefixes[p] = true
			}
		}
	}
	for _, cand := range extractKeys(subject) {
		if slices.ContainsFunc(keys, func(k string) bool { return sameKey(k, cand) }) {
			continue
		}
		if prefixes[keyPrefix(cand)] {
			return true, nil
		}
		if isForeign != nil {
			other, err := isForeign(cand)
			if err != nil || other {
				return other, err
			}
		}
	}
	return false, nil
}

// commitsOverBranch says whether the commits here belong to key while the
// branch is named for a different task: the commits are what ships, so they
// say whose it is, whatever the branch was first made for (WP-665).
func commitsOverBranch(baseFlag, key string) bool {
	branch, err := localGit("rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return false
	}
	return branchKeyRE.MatchString(branch) && !namesKey(branch, key) && commitsAllName(baseRef(baseFlag), branch, key)
}

// commitsLeftNotice is what a finish with nothing to ship tells the agent
// when the branch here (or a detached HEAD) does have commits of its own: they
// might be the task's under a subject that doesn't say so. They can't be
// shipped unasked, since they may be another task's (or detached). "" when
// there are none to mention.
func (c *cli) commitsLeftNotice(f prOpenFlags, keys []string) string {
	branch, err := localGit("rev-parse", "--abbrev-ref", "HEAD")
	base := baseRef(*f.base)
	if err != nil || branch == "" || base == "" || strings.TrimPrefix(base, "origin/") == branch || len(keys) == 0 {
		return ""
	}
	if branch == "HEAD" {
		own := commitsSince(base)
		if len(own) == 0 {
			return ""
		}
		return fmt.Sprintf("detached HEAD has %s beyond %s with no branch or pull request, not shipped because HEAD is detached. If they are %s's work: git switch -c <branch> && wp pr open --issue %s", plural1(len(own), "commit"), base, keys[0], keys[0])
	}
	own := commitsSince(base, stackedOn(base, branch)...)
	if len(own) == 0 {
		return ""
	}
	left := fmt.Sprintf("%s has %s of its own with no pull request, not shipped because ", branch, plural1(len(own), "commit"))
	if len(keys) > 1 {
		cmds := make([]string, len(keys))
		for i, k := range keys {
			cmds[i] = "wp pr open --issue " + k
		}
		return left + "neither the branch name nor the commits cleanly cover these tasks without naming another. If they are one of these tasks' work: " + strings.Join(cmds, " or ") + " (then wp ship " + strings.Join(keys, " ") + " finishes them all)"
	}
	subjects := ownCommitSubjects(base, branch)
	if _, ok, err := matchCommitSubjectsWith(subjects, branch, keys[:1], c.isRealTask); err == nil && ok {
		return ""
	}
	return left + fmt.Sprintf("neither the branch name nor the commits cleanly name %s without another task. If they are that task's work: wp pr open --issue %s", keys[0], keys[0])
}

// finished says whether a task is Done or canceled (false when it can't
// be looked up).
func (c *cli) finished(key string) bool {
	closed, err := c.taskClosed(key)
	return err == nil && closed
}

// taskClosed says whether a task is Done or canceled, for a caller that can't
// take a failed lookup to mean either.
func (c *cli) taskClosed(key string) (bool, error) {
	var i struct {
		Status struct {
			Category string `json:"category"`
		} `json:"status"`
	}
	if err := c.do("GET", "/api/v1/issues/"+esc(key), nil, &i); err != nil {
		return false, err
	}
	return isClosedCategory(i.Status.Category), nil
}

// asciiLower lowercases only ASCII A-Z so Unicode case-folding characters such
// as U+212A (Kelvin sign K) never match ASCII issue keys (WP-2259).
func asciiLower(s string) string {
	b := make([]byte, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b[i] = c
	}
	return string(b)
}

// namesKey says whether a branch name or commit subject names an issue:
// wp-608-x, wp-608b, feature/WP-608 and "Fix it (WP-608)" do; wp-6080,
// xwp-608, Éwp-608, WP-608é, and KP-608 do not.
func namesKey(text, key string) bool {
	b, k := asciiLower(text), asciiLower(key)
	for i := strings.Index(b, k); i >= 0; {
		end := i + len(k)
		before := i == 0
		if !before {
			r, _ := utf8.DecodeLastRuneInString(b[:i])
			before = !unicode.IsLetter(r) && !unicode.IsDigit(r)
		}
		after := end == len(b)
		if !after {
			r, _ := utf8.DecodeRuneInString(b[end:])
			// Preserve historical ASCII-letter suffix support (e.g. wp-608b)
			// while rejecting trailing digits (wp-6080) and non-ASCII letters (WP-10é).
			after = !unicode.IsDigit(r) && (r < utf8.RuneSelf || !unicode.IsLetter(r))
		}
		if before && after {
			return true
		}
		j := strings.Index(b[end:], k)
		if j < 0 {
			break
		}
		i = end + j
	}
	return false
}

// prOpenFrom says whether a pull request is open from the branch here in
// this repo's project. A failed lookup says no: finishing then leaves the
// branch as it is, and wp ship -m with a staged change still ships.
func (c *cli) prOpenFrom(f prOpenFlags, branch string) bool {
	sc, err := c.scopeFor(f.sf)
	if err != nil {
		return false
	}
	project, err := sc.home()
	if err != nil || project == "" {
		return false
	}
	raw, err := c.call("GET", "/api/v1/pulls?"+url.Values{"project": {project}, "state": {"open"}, "days": {"3650"}}.Encode(), nil)
	if err != nil {
		return false
	}
	var list struct {
		Pulls []struct {
			Repo    string `json:"repo"`
			HeadRef string `json:"head_ref"`
		} `json:"pulls"`
	}
	if jsonInto(raw, &list) != nil {
		return false
	}
	repo := *f.repo
	if repo == "" {
		repo, _ = gitRepoHere()
	}
	for _, p := range list.Pulls {
		if p.HeadRef == branch && (repo == "" || strings.EqualFold(p.Repo, repo)) {
			return true
		}
	}
	return false
}

// refuseDiagnoseRound stops a ship of a task whose round is a diagnose round,
// which ships no code: before the branch is committed to or pushed, not after
// the server refuses the pull request. The task is the one named, else the
// one the branch names. Anything the server can't say is left to it.
func (c *cli) refuseDiagnoseRound(keys []string) error {
	key := ""
	switch {
	case len(keys) == 1:
		key = keys[0]
	case len(keys) == 0:
		if branch, err := localGit("rev-parse", "--abbrev-ref", "HEAD"); err == nil {
			if m := branchKeyRE.FindStringSubmatch(branch); m != nil {
				key = m[1]
			}
		}
	}
	if key == "" {
		return nil
	}
	var o objective
	if err := c.do("GET", "/api/v1/issues/"+esc(key)+"/objective", nil, &o); err != nil {
		if isNotFound(err) {
			return nil
		}
		return err
	}
	if o.State != "active" || o.Phase != "" || o.RoundKind != "diagnose" {
		return nil
	}
	return fmt.Errorf("%s's round %d is a diagnose round: it ships no code, so there is nothing to ship yet. Record what you found with wp objective diagnose %s -f FILE; the same round then opens again as a work round, and that is the round to ship in (a person can skip the diagnosis with wp objective next %s)", key, o.Round, key, key)
}

// offerDeferred is the stop an Opus or Fable agent's wp ship makes once for
// the tasks its session filed meanwhile (WP-1858): Waypoint lists those it
// could do with the change, and the ship runs again to ship as it is. true:
// the offer was printed and nothing is to be shipped now. Nothing here may
// block a ship, so a server that doesn't know the route, or fails, is
// ignored.
func (c *cli) offerDeferred(f prOpenFlags, so shipOpts, keys []string) (held, compactOffer bool, err error) {
	if c.agentHeader() == "" || c.thisSession() == "" {
		return false, false, nil
	}
	task := keys
	if len(task) == 0 {
		if branch, err := localGit("rev-parse", "--abbrev-ref", "HEAD"); err == nil {
			if m := branchKeyRE.FindStringSubmatch(branch); m != nil {
				task = []string{m[1]}
			}
		}
	}
	project := c.shipHome(f)
	if project == "" {
		return false, false, nil
	}
	raw, err := c.call("POST", "/api/v1/agent/deferred", map[string]any{"project": project, "keys": task, "via": "ship"})
	if err != nil {
		return false, false, nil
	}
	var o struct {
		Text    string `json:"text"`
		Compact bool   `json:"compact"`
	}
	if jsonInto(raw, &o) != nil || strings.TrimSpace(o.Text) == "" && !o.Compact {
		return false, false, nil
	}
	if o.Compact {
		// The session is large: Waypoint compacts it once it idles, and then
		// lists the tasks. The turn ends here, as a held ship's does, with the
		// summary kept for the ship that follows.
		text := "Not shipped yet: Waypoint will compact this session and then list the tasks it filed meanwhile. Stop now; nothing else is needed from you."
		if err := c.emit(raw, func() string { return text }); err != nil {
			return false, false, err
		}
		// The summary waits for the ship after the offer, through the prompt
		// the offer arrives as, and the marker has no key: the Stop it ends
		// the turn with must not drop what was kept.
		if so.summaryGiven {
			for _, k := range task {
				c.keepSummaryFor(k, *so.summary, "")
			}
		}
		c.endTurnAfterShip("", "Not shipped yet: Waypoint is compacting the session, then lists the tasks it filed.")
		return true, true, nil
	}
	c.clearShipEnd()
	return true, false, c.emit(raw, func() string { return o.Text })
}

func upperKeys(keys []string) []string {
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = strings.ToUpper(strings.TrimSpace(k))
	}
	return out
}

// shipHome is the project this checkout (or -p) belongs to, "" when it
// can't be told.
func (c *cli) shipHome(f prOpenFlags) string {
	sc, err := c.scopeFor(f.sf)
	if err != nil {
		return ""
	}
	project, err := sc.home()
	if err != nil {
		return ""
	}
	return project
}

// checkShipKeys refuses a wp ship A B that can't go along before anything is
// committed or pushed. Waypoint's open makes the checks (how many tasks, each
// one existing, editable, open, in the project and not on a diagnose round);
// this asks it to make them now, so there is one copy of them (WP-1426). A
// refusal names the key and what to run instead.
func (c *cli) checkShipKeys(f prOpenFlags, keys []string) error {
	if len(keys) < 2 {
		return nil
	}
	keys = upperKeys(keys)
	project := c.shipHome(f)
	if project == "" {
		var i struct {
			ProjectKey string `json:"project_key"`
		}
		if err := c.do("GET", "/api/v1/issues/"+esc(keys[0]), nil, &i); err != nil {
			return c.shipKeysRefused(keys[0], err)
		}
		project = i.ProjectKey
	}
	err := c.do("POST", "/api/v1/projects/"+esc(project)+"/pulls/tasks", map[string]any{"keys": keys}, nil)
	return c.shipKeysRefused("", err)
}

// shipKeysRefused is a refused key as a usage error (exit 2), with what to
// run; a server that can't answer is an error of its own.
func (c *cli) shipKeysRefused(key string, err error) error {
	var ae *apiError
	if err == nil || !errors.As(err, &ae) || ae.status >= 500 {
		return err
	}
	if key != "" {
		return c.usage("%s: %s (check the key with wp show %s, or leave it out of wp ship and run wp ship %s later)", key, ae.msg, key, key)
	}
	return c.usage("%s", ae.msg)
}
