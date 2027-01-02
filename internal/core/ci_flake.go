package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// flakeRerun is a head's flake re-run: when, and the failed checks' logs
// from before it (a re-run replaces them).
type flakeRerun struct {
	SHA    string       `json:"sha"`
	At     int64        `json:"at"` // ms
	Checks []flakeCheck `json:"checks"`
	// Read: the head's checks were read again once the re-run settled.
	Read bool `json:"read,omitempty"`
	// Filed: the re-run passed and the flake was filed.
	Filed bool `json:"filed,omitempty"`
	// Cannot: the forge re-ran nothing for the head while it rested, so the
	// resting sweeps don't ask again (WP-1853). Not a re-run: it files nothing.
	Cannot bool `json:"cannot,omitempty"`
}

type flakeCheck struct {
	Name    string   `json:"name"`
	URL     string   `json:"url,omitempty"`
	Tests   []string `json:"tests,omitempty"` // the failing tests the log names
	Excerpt string   `json:"excerpt,omitempty"`
}

func parseFlakeRerun(v string) flakeRerun {
	var r flakeRerun
	if v != "" {
		_ = json.Unmarshal([]byte(v), &r)
	}
	return r
}

func (s *Service) saveFlakeRerun(ctx context.Context, b *Babysit, r flakeRerun) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := s.setBabysit(ctx, b, map[string]any{"flake_rerun": string(raw)}); err != nil {
		return err
	}
	b.flakeRerun = string(raw)
	return nil
}

// flakeExcerptMax bounds the log kept for each check.
const flakeExcerptMax = 3000

// rerunForFlake re-runs a head's failed checks once before their round;
// true when it did, or is waiting for that re-run's results. Not for a
// check that failed in the round before (it fails in a row: that is the
// code), nor when the forge can't re-run jobs.
func (s *Service) rerunForFlake(ctx context.Context, b *Babysit, pr *PullRequest, failed []string) bool {
	if pr.Outside {
		return false
	}
	fr := parseFlakeRerun(b.flakeRerun)
	now := s.now()
	if fr.Cannot && sameSHA(fr.SHA, pr.HeadSHA) && !restingOn(b, pr) {
		// The rest's "can't" spared its sweeps: before a round the forge is
		// asked once more, since what it couldn't re-run then it may now.
		fr = flakeRerun{}
	}
	if sameSHA(fr.SHA, pr.HeadSHA) {
		if fr.Cannot {
			return false
		}
		if now.Sub(msTime(fr.At)) < faultRerunSettle {
			s.flakeState(ctx, b, pr, fmt.Sprintf("re-ran %s on %s to rule out a flaky test; waiting for the results", joinAnd(failed), short(pr.HeadSHA)))
			return true
		}
		if !fr.Read {
			fr.Read = true
			if err := s.saveFlakeRerun(ctx, b, fr); err != nil {
				s.log.WarnContext(ctx, "save a flake re-run", "pr", pr.ID, "err", err)
			}
			if f, err := s.forgeByID(ctx, pr.ForgeID); err == nil && s.refreshHead(ctx, f, pr.Repo, pr.HeadSHA) == nil {
				if fresh, err := s.prByID(ctx, s.db.R, pr.ID); err == nil && (fresh.CIState != CIFailed || !sameSHA(fresh.HeadSHA, pr.HeadSHA)) {
					return true
				}
			}
		}
		return false
	}
	if !slices.ContainsFunc(failed, func(c string) bool { return b.streaks[c] == 0 }) {
		return false
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	cl, ok := s.Forges.(ForgeCIRetry)
	if err != nil || !ok || f.token == "" {
		return false
	}
	if can, err := cl.CanRetryChecks(ctx, f); err != nil || !can {
		return false
	}
	resting := restingOn(b, pr)
	base := cmp(pr.BaseRef, "its base")
	switch s.syncBranchBeforeRerun(ctx, b, pr, false) {
	case syncUpdated, syncWaiting:
		s.flakeState(ctx, b, pr, checksWait+" after merging "+base+" into it")
		return true
	case syncLanded:
		s.flakeState(ctx, b, pr, "its work is already on "+base+"; finishing it")
		return true
	case syncConflict:
		if !resting {
			s.dropLineForConflict(ctx, b, pr)
			return true
		}
		return false
	}
	checks, err := s.flakeChecks(ctx, pr)
	if err != nil {
		s.log.WarnContext(ctx, "read the failed checks before a flake re-run", "pr", pr.ID, "err", err)
		return false
	}
	marker := flakeRerun{SHA: pr.HeadSHA, At: now.UnixMilli(), Checks: checks}
	if err := s.saveFlakeRerun(ctx, b, marker); err != nil {
		s.log.WarnContext(ctx, "save a flake re-run", "pr", pr.ID, "err", err)
		return false
	}
	s.keepFailedEvidence(ctx, f, pr.Repo, pr.HeadSHA)
	s.noteCIActive(f.ID, pr.Repo)
	n, err := cl.RetryChecks(ctx, f, pr.Repo, pr.HeadSHA)
	if err != nil {
		s.log.WarnContext(ctx, "re-run failed checks to rule out a flake", "pr", pr.ID, "asked", n, "err", err)
	}
	// A forge that failed part way has still taken the first n: those are
	// out, so the marker stays and their results are waited for.
	if n == 0 {
		// A resting babysit is swept every minute with no round to end it:
		// remember for the head that the forge can't, so it isn't asked again.
		cleared := flakeRerun{}
		// A forge that errored may only have failed this once.
		if resting && err == nil {
			cleared = flakeRerun{SHA: pr.HeadSHA, At: now.UnixMilli(), Cannot: true}
		}
		if err := s.saveFlakeRerun(ctx, b, cleared); err != nil {
			s.log.WarnContext(ctx, "clear a flake re-run", "pr", pr.ID, "err", err)
		}
		return false
	}
	s.log.InfoContext(ctx, "re-ran failed checks to rule out a flake", "repo", pr.Repo, "number", pr.Number, "head", short(pr.HeadSHA), "checks", joinAnd(failed), "resting", resting)
	text := fmt.Sprintf("%s failed on %s; Waypoint re-ran %d job%s once to rule out a flaky test", joinAnd(failed), short(pr.HeadSHA), n, plural(n))
	if !resting {
		text += " before a round"
	}
	s.flakeState(ctx, b, pr, text)
	return true
}

// flakeState is what a babysit says while its flake re-run is out. A resting
// babysit stays resting, with the re-run added to its wait: the rest's round,
// end time and rules are the park's, and a re-run's result changes none of
// them (WP-1853).
func (s *Service) flakeState(ctx context.Context, b *Babysit, pr *PullRequest, text string) {
	if restingOn(b, pr) {
		r := lastRound(b)
		s.setState(ctx, b, pr, BabysitResting, restWaitText(r)+"; "+text)
		return
	}
	s.setState(ctx, b, pr, BabysitWatching, text)
}

// restingOn says whether the babysit rests out of the merge line on this head.
func restingOn(b *Babysit, pr *PullRequest) bool {
	return resting(lastRound(b)) && parkedOn(b, pr.HeadSHA)
}

// restFlakeRerun is the flake re-run of a resting babysit's head (WP-1853):
// the head's failed checks, re-run once before anything else is made of them,
// whether or not a round could run. True when it re-ran them or waits for
// that re-run's results. The same rules as a round's re-run: a check that
// failed in a round before it is the code's, a runner fault is not a flake,
// and failures already covered by effectiveBaseRed are not flake-rerun
// (WP-2953, audit 7012.11). Not when the rest's own re-run (restOver) already
// happened here.
func (s *Service) restFlakeRerun(ctx context.Context, b *Babysit, pr *PullRequest) bool {
	if r := lastRound(b); r != nil && !r.RerunAt.IsZero() {
		return false
	}
	if pr.HeadSHA == "" || !sameSHA(pr.ciSHA, pr.HeadSHA) || pr.CIState != CIFailed {
		return false
	}
	checks, err := s.prChecks(ctx, pr)
	if err != nil {
		return false
	}
	var failed []string
	for _, c := range checks {
		if c.State == CheckFailed && !cancelledCheck(c.Description) {
			failed = append(failed, c.Name)
		}
	}
	if len(failed) == 0 || s.headRunnerFaults(ctx, pr) != nil {
		return false
	}
	if _, _, baseRed, _, err := s.effectiveBaseRed(ctx, pr, false); err == nil && allFailedBaseRed(failed, baseRed) {
		return false
	}
	return s.rerunForFlake(ctx, b, pr, failed)
}

// flakeChecks reads the head's failed checks' kept logs: the failing part,
// and the tests it names. A check that only reports others' failure is left
// out.
func (s *Service) flakeChecks(ctx context.Context, pr *PullRequest) ([]flakeCheck, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT c.name, c.url, c.log FROM ci_checks c JOIN ci_heads h ON h.id = c.head_id
		WHERE h.forge_id = ? AND h.repo = ? COLLATE NOCASE AND h.sha = ? AND c.state = 'failed' ORDER BY c.name`, pr.ForgeID, pr.Repo, pr.HeadSHA)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []flakeCheck
	for rows.Next() {
		var c flakeCheck
		var log string
		if err := rows.Scan(&c.Name, &c.URL, &log); err != nil {
			return nil, fmt.Errorf("scan a failed check: %w", err)
		}
		if derivedFailure(log) {
			continue
		}
		if log != "" {
			c.Tests = failingTests(cleanLog(log))
			c.Excerpt = strings.ToValidUTF8(excerptKeepLines(failingExcerpt(log, 60).Text, flakeExcerptMax), "")
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// failingTestRules find the failing tests a log names: Go, the e2e harness
// ("FAIL 1280 the verifier checked …"), Playwright, Jest, pytest.
var failingTestRules = []*lazyre.Regexp{
	lazyre.New(`^--- FAIL: (\S+)`),
	lazyre.New(`^FAIL \d+ (.+)$`),
	lazyre.New(`^\s+\d+\) \[[^\]]+\] › (.+)$`),
	lazyre.New(`^\s*● (.+)$`),
	lazyre.New(`^FAILED (\S+)`),
}

// Waypoint's e2e/run.sh: "== 62-audits.mjs" starts a suite, which prints
// "FAIL <what>" for each failed check, and "FAILED: 62-audits.mjs" follows
// a suite that failed, whether or not it printed one (a throw); "-- 62-audits.mjs
// took 40s" ends it.
var (
	e2eSuiteRE  = lazyre.New(`^== (\S+\.m?js)$`)
	e2eFailRE   = lazyre.New(`^FAIL (.+)$`)
	e2eFailedRE = lazyre.New(`^FAILED: (\S+\.m?js)$`)
	e2eTookRE   = lazyre.New(`^-- (\S+\.m?js) took `)
	goPkgFailRE = lazyre.New(`^FAIL\s+\S+\s+\d[\d.]*s$`)
)

// failingTests are the tests a cleaned log says failed, in order, once each:
// top-level Go tests only (a subtest's failure fails its parent); in an e2e
// suite, "suite: what failed", or the suite alone when it names nothing.
func failingTests(lines []string) []string {
	var out []string
	add := func(name string) {
		if name = cutLine(strings.TrimSpace(name)); name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	suite, named := "", false
	for _, l := range lines {
		if m := e2eSuiteRE.FindStringSubmatch(l); m != nil {
			suite, named = m[1], false
			continue
		}
		if m := e2eFailedRE.FindStringSubmatch(l); m != nil {
			if !named || m[1] != suite {
				add(m[1])
			}
			continue
		}
		if m := e2eTookRE.FindStringSubmatch(l); m != nil && m[1] == suite {
			suite = ""
			continue
		}
		if m := e2eFailRE.FindStringSubmatch(l); suite != "" && m != nil && !goPkgFailRE.MatchString(l) {
			add(suite + ": " + m[1])
			named = true
			continue
		}
		for _, re := range failingTestRules {
			if m := re.FindStringSubmatch(l); m != nil {
				add(m[1])
				break
			}
		}
	}
	return out
}

// flakeTitle names the flaky tests, or else the checks: the bug's title,
// and how a sighting finds the open bug it adds to.
func flakeTitle(checks []flakeCheck) string {
	var names []string
	for _, c := range checks {
		for _, t := range c.Tests {
			if !slices.Contains(names, t) {
				names = append(names, t)
			}
		}
	}
	if len(names) == 0 {
		for _, c := range checks {
			names = append(names, checkBaseName(c.Name))
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	if len(names) > 3 {
		names = append(names[:3], fmt.Sprintf("%d more", len(names)-3))
	}
	return excerpt("Flaky in CI: "+joinAnd(names), 200)
}

// checkBaseName drops the event a check's name ends with: "ci / lint
// (pull_request)" is "ci / lint".
func checkBaseName(name string) string {
	if i := strings.LastIndex(name, " ("); i > 0 && strings.HasSuffix(name, ")") {
		return name[:i]
	}
	return name
}

// flakeProven: the head whose failed checks were re-run has passed, so they
// were flaky. Files the bug (or adds to the open one) once, and tells the
// babysit's session not to fix it in the pull request.
func (s *Service) flakeProven(ctx context.Context, b *Babysit, pr *PullRequest) {
	fr := parseFlakeRerun(b.flakeRerun)
	if fr.Filed || fr.Cannot || fr.SHA == "" || !sameSHA(fr.SHA, pr.HeadSHA) || pr.CIState != CIPassed || !sameSHA(pr.ciSHA, pr.HeadSHA) {
		return
	}
	key, err := s.fileFlake(ctx, b, pr, fr)
	if err != nil {
		s.log.WarnContext(ctx, "file a flaky check", "pr", pr.ID, "err", err)
		return
	}
	if key == "" {
		return
	}
	fr.Filed = true
	if err := s.saveFlakeRerun(ctx, b, fr); err != nil {
		s.log.WarnContext(ctx, "save a filed flake", "pr", pr.ID, "err", err)
	}
	var names []string
	for _, c := range fr.Checks {
		names = append(names, c.Name)
	}
	s.babysitTell(ctx, b, pr, "flake@"+pr.HeadSHA, fmt.Sprintf("%s#%d: %s failed on %s and passed when Waypoint re-ran it, so the failure wasn't this pull request's. It is filed as %s, to be fixed on main; don't fix it in this pull request.",
		pr.Repo, pr.Number, joinAnd(names), short(pr.HeadSHA), key))
}

// fileFlake files a flake in the project the repo is attached to: a new bug,
// or a comment on the open one with the same title. It returns the bug's key.
func (s *Service) fileFlake(ctx context.Context, b *Babysit, pr *PullRequest, fr flakeRerun) (string, error) {
	return s.fileFlakeAt(ctx, b.ownerID, pr.ForgeID, pr.Repo, fr, flakeSighting(pr, fr, s.now()), nil)
}

// fileFlakeAt files or appends a flake sighting in the project attached to
// (forgeID, repo) on behalf of ownerID, deduplicating against any open bug
// with the same title. When claim is non-nil, claim and the issue/comment
// write run inside one Service.write transaction so they commit or roll back
// together (never leaving Filed set without a sighting or a sighting without
// Filed).
func (s *Service) fileFlakeAt(ctx context.Context, ownerID, forgeID int64, repo string, fr flakeRerun, seen string, claim func(*tx) (bool, error)) (string, error) {
	if len(fr.Checks) == 0 || ownerID == 0 {
		return "", nil
	}
	projectID, err := s.attachedProject(ctx, s.db.R, forgeID, repo)
	if err != nil {
		return "", err
	}
	if projectID == 0 {
		return "", nil
	}
	owner, err := s.userByID(ctx, s.db.R, ownerID)
	if err != nil {
		return "", err
	}
	if owner.Disabled {
		return "", nil
	}
	writer := Actor{User: owner}
	writer.TextAgent = "waypoint"
	if err := writer.CanWrite(); err != nil {
		return "", err
	}
	title := flakeTitle(fr.Checks)
	commentBody := strings.TrimSpace("Flaky again. " + seen)
	var key string
	err = s.write(ctx, &writer, func(t *tx) error {
		if claim != nil {
			ok, err := claim(t)
			if err != nil || !ok {
				return err
			}
		}
		var open string
		err := t.QueryRowContext(ctx, `SELECT p.key || '-' || i.number FROM issues i JOIN projects p ON p.id = i.project_id JOIN statuses st ON st.id = i.status_id
			WHERE i.project_id = ? AND i.title = ? AND st.category NOT IN ('done','canceled') ORDER BY i.id DESC LIMIT 1`, projectID, title).Scan(&open)
		if err == nil {
			i, _, err := s.getIssueFor(ctx, t, &writer, open, RoleViewer, false)
			if err != nil {
				return err
			}
			if _, err := s.addComment(ctx, t, &writer, i, commentBody); err != nil {
				return err
			}
			key = open
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		in := IssueInput{Project: itoa64(projectID), Type: "bug", Agent: "claude", Priority: "high", Labels: []string{"flaky"},
			Title: title,
			Description: "A check failed and then passed when Waypoint re-ran it on the same commit, so the failure isn't the pull request's: the test is flaky. " +
				"While it is, every merge-queue front it hits loses a full run and its place in the queue.\n\n" +
				"Fix it on main, in its own pull request. A fix inside another pull request's branch reaches nobody else until that one merges, " +
				"so the next front fails the same way. Each sighting is added here as a comment.\n\n" + flakeRepro(fr.Checks) + seen}
		_, key, err = s.createIssueIn(ctx, t, &writer, in)
		return err
	})
	if err != nil {
		return "", err
	}
	return key, nil
}

// flakeRepro is the command that reproduces the flaky Go tests here, and
// tells whether a fix held, with their real names; "" when none is a Go test.
func flakeRepro(checks []flakeCheck) string {
	var names []string
	for _, c := range checks {
		for _, t := range c.Tests {
			top, _, _ := strings.Cut(t, "/")
			if q := regexp.QuoteMeta(top); strings.HasPrefix(top, "Test") && !slices.Contains(names, q) {
				names = append(names, q)
			}
		}
	}
	if len(names) == 0 {
		return ""
	}
	run := names[0]
	if len(names) > 1 {
		run = "(" + strings.Join(names, "|") + ")"
	}
	return fmt.Sprintf("Reproduce it, and check a fix held, with `wp testsum --repeat 30 -- go test -run %s ./...` (add -race if the log shows a data race): "+
		"it counts the failing runs, and 0 in 30 puts the failure rate under about 11%%.\n\n", ShellWord("^"+run+"$"))
}

// ShellWord quotes s as one word for sh, bash and zsh, unless it is plain
// path characters and needs none.
func ShellWord(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-./=:,@%+") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// flakeSighting is one sighting of a flake: where, when, and the failing
// part of each check's log.
func flakeSighting(pr *PullRequest, fr flakeRerun, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Seen on %s#%d (%s) at %s, head %s; the re-run passed.\n", pr.Repo, pr.Number, pr.URL, now.UTC().Format("2006-01-02 15:04 UTC"), short(fr.SHA))
	appendFlakeChecks(&b, fr.Checks)
	return b.String()
}

// candFlakeSighting is one sighting of a flake on a merge-line candidate
// whose failed jobs passed on candRerun (WP-2520).
func candFlakeSighting(st *queueStack, fr flakeRerun, now time.Time) string {
	var b strings.Builder
	where := fmt.Sprintf("merge-line candidate %s on %s", st.name(), st.Repo)
	if st.RunURL != "" {
		where += " (" + st.RunURL + ")"
	}
	fmt.Fprintf(&b, "Seen on %s at %s, commit %s; the re-run passed.\n", where, now.UTC().Format("2006-01-02 15:04 UTC"), short(fr.SHA))
	appendFlakeChecks(&b, fr.Checks)
	return b.String()
}

func appendFlakeChecks(b *strings.Builder, checks []flakeCheck) {
	for _, c := range checks {
		fmt.Fprintf(b, "\n**%s**", c.Name)
		if c.URL != "" {
			fmt.Fprintf(b, " (%s)", c.URL)
		}
		if len(c.Tests) > 0 {
			fmt.Fprintf(b, ": %s", joinAnd(c.Tests))
		}
		b.WriteString("\n")
		if c.Excerpt != "" {
			fmt.Fprintf(b, "\n````text\n%s\n````\n", strings.ReplaceAll(c.Excerpt, "````", "'''"))
		}
	}
}

// candFlakeChecks reads a merge-line candidate's failed checks and their logs
// before candRerun replaces them on the forge. Cancelled checks without a step
// failure in their log, derived aggregate failures, and runner faults are
// excluded so only real test/check flakes (including fail-fast jobs whose own
// step failed, WP-424) are recorded (WP-2520).
func (s *Service) candFlakeChecks(ctx context.Context, f *Forge, st *queueStack, poll candPoll) []flakeCheck {
	var failed []CommitCheck
	if cl, ok := s.Forges.(ForgeChecks); ok && st.CommitSHA != "" {
		if all, err := cl.CommitChecks(ctx, f, st.Repo, st.CommitSHA); err == nil {
			for _, c := range dropSuperseded(all) {
				if ownCheck(c.Name) || c.State != CheckFailed {
					continue
				}
				failed = append(failed, c)
			}
		}
	}
	slices.SortFunc(failed, func(a, b CommitCheck) int { return strings.Compare(a.Name, b.Name) })
	jl, hasLogs := s.Forges.(ForgeJobLogs)
	buildCheck := func(c CommitCheck) (flakeCheck, bool) {
		fc := flakeCheck{Name: c.Name, URL: c.URL}
		var log string
		if hasLogs {
			if l, err := jl.JobLog(ctx, f, st.Repo, st.CommitSHA, c); err == nil {
				log = l
			}
		}
		if cancelledCheck(c.Description) && !stepFailedLog(log) {
			// Only its log tells a job that failed first from one that was
			// only stopped. With none to read it is left out all the same (a
			// flake filed on a job that was only stopped sends someone after
			// a test that isn't flaky), but said: nothing proved it stopped.
			if log == "" {
				s.log.InfoContext(ctx, "a candidate's cancelled check has no log to read: left out of its flake, unverified",
					"repo", st.Repo, "candidate", st.ID, "sha", short(st.CommitSHA), "check", c.Name)
			}
			return flakeCheck{}, false
		}
		if log != "" {
			if derivedFailure(log) {
				return flakeCheck{}, false
			}
			lines := cleanLog(log)
			if findRunnerFault(lines) != nil {
				return flakeCheck{}, false
			}
			fc.Tests = failingTests(lines)
			fc.Excerpt = strings.ToValidUTF8(excerptKeepLines(failingExcerpt(log, 60).Text, flakeExcerptMax), "")
		}
		return fc, true
	}
	hadFiltered := false
	var out []flakeCheck
	for _, c := range failed {
		fc, ok := buildCheck(c)
		if !ok {
			hadFiltered = true
			continue
		}
		out = append(out, fc)
	}
	if len(out) == 0 && !hadFiltered && poll.check.Name != "" && !ownCheck(poll.check.Name) {
		if fc, ok := buildCheck(poll.check); ok {
			out = append(out, fc)
		}
	}
	return out
}

// candFlakeOwner picks the user on whose behalf a merge-line candidate's
// proven flake is filed: an active babysit's owner for one of its heads, else
// the repo's project owner.
func (s *Service) candFlakeOwner(ctx context.Context, st *queueStack) int64 {
	for _, h := range st.Heads {
		if b, err := s.activeBabysit(ctx, s.db.R, h.PRID); err == nil && b != nil && b.ownerID != 0 {
			return b.ownerID
		}
	}
	return s.repoProjectOwner(ctx, st.ForgeID, st.Repo)
}

// candFlakeProven files a flake once when a merge-line candidate whose failed
// jobs were re-run by candRerun subsequently passes (WP-2520).
//
// The conditional Filed = true UPDATE on queue_stacks and the issue/comment
// write run inside one Service.write transaction (fileFlakeAt), so concurrent
// callers file at most once and any failure rolls back both atomically.
func (s *Service) candFlakeProven(ctx context.Context, st *queueStack) {
	if st == nil || st.RerunAt == 0 || st.FlakeRerun == "" {
		return
	}
	orig := st.FlakeRerun
	fr := parseFlakeRerun(orig)
	if fr.Filed || fr.Cannot || fr.SHA == "" || !sameSHA(fr.SHA, st.CommitSHA) || len(fr.Checks) == 0 {
		return
	}
	ownerID := s.candFlakeOwner(ctx, st)
	if ownerID == 0 {
		return
	}
	claimed := fr
	claimed.Filed = true
	raw, err := json.Marshal(claimed)
	if err != nil {
		return
	}
	claimedRaw := string(raw)
	key, err := s.fileFlakeAt(ctx, ownerID, st.ForgeID, st.Repo, fr, candFlakeSighting(st, fr, s.now()), func(t *tx) (bool, error) {
		res, err := t.ExecContext(ctx, `UPDATE queue_stacks SET flake_rerun = ? WHERE id = ? AND flake_rerun = ?`, claimedRaw, st.ID, orig)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		return err == nil && n > 0, err
	})
	if err != nil {
		s.log.WarnContext(ctx, "file a merge-line candidate flake", "candidate", st.ID, "err", err)
		return
	}
	if key == "" {
		return
	}
	st.FlakeRerun = claimedRaw
	s.log.InfoContext(ctx, "filed flaky check from merge-line rerun", "repo", st.Repo, "candidate", st.ID, "issue", key)
}
