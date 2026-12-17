package core

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

const (
	// sharedTimeoutWindow is how recent the other timeouts must be.
	sharedTimeoutWindow = 6 * time.Hour
	// sharedTimeoutOthers is how many other commits must have timed out the
	// same jobs.
	sharedTimeoutOthers = 2
	// sharedTimeoutRetries: a pull request is tried on a moved base this
	// many times before its timeouts go the usual way.
	sharedTimeoutRetries = 3
)

// The kinds of shared failure: go test's -timeout stopped a package, or
// the toolchain was killed for want of memory (WP-ADR169).
const (
	sharedTimeout = "timeout"
	sharedOOM     = "oom"
)

// sharedTimeoutEvidence is why a head's timeouts or OOM kills are taken as
// the suite's, or the runner's.
type sharedTimeoutEvidence struct {
	kind   string // sharedTimeout or sharedOOM
	checks []string
	others []string
}

// sharedTimeoutOf reads whether every failed check of pr's head is a go
// test timeout, on jobs that timed out on at least sharedTimeoutOthers other
// commits in the last sharedTimeoutWindow; or every one an OOM kill of the
// build (onlyOOMFailures) seen on the base branch, or on at least
// sharedTimeoutOthers other commits, in that window. nil when not.
func (s *Service) sharedTimeoutOf(ctx context.Context, pr *PullRequest) *sharedTimeoutEvidence {
	rows, err := s.db.R.QueryContext(ctx, `SELECT c.name, c.log FROM ci_checks c JOIN ci_heads h ON h.id = c.head_id
		WHERE h.forge_id = ? AND h.repo = ? COLLATE NOCASE AND h.sha = ? AND c.state = 'failed'`, pr.ForgeID, pr.Repo, pr.HeadSHA)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read failed checks for shared CI failure", "pr", pr.ID, "err", err)
		}
		return nil
	}
	ev := &sharedTimeoutEvidence{}
	kinds := map[string]bool{}
	for rows.Next() {
		var name, log string
		if err := rows.Scan(&name, &log); err != nil {
			rows.Close()
			return nil
		}
		kind := ""
		switch {
		case goTimeoutRE.MatchString(log):
			if onlyGoTimeouts(cleanLog(log)) {
				kind = sharedTimeout
			}
		case derivedFailure(log):
			continue
		case onlyOOMFailures(cleanLog(log)):
			kind = sharedOOM
		}
		if kind == "" || ev.kind != "" && ev.kind != kind {
			rows.Close()
			return nil
		}
		ev.kind = kind
		ev.checks = append(ev.checks, name)
		kinds[evidenceKind(checkJobName(name))] = true
	}
	rerr := rows.Err()
	rows.Close()
	if rerr != nil {
		if readFault(rerr) {
			s.log.WarnContext(ctx, "read failed checks for shared CI failure", "pr", pr.ID, "err", rerr)
		}
		return nil
	}
	if len(ev.checks) == 0 {
		return nil
	}
	slices.Sort(ev.checks)
	since := s.now().Add(-sharedTimeoutWindow).UnixMilli()
	seen := map[string]bool{}
	note := func(sha, label string) {
		if sha == "" || sameSHA(sha, pr.HeadSHA) || seen[short(sha)] {
			return
		}
		seen[short(sha)] = true
		ev.others = append(ev.others, label)
	}
	onBase := false
	if ev.kind == sharedOOM {
		onBase = s.oomCorroboration(ctx, pr, kinds, since, note)
	} else {
		s.timeoutCorroboration(ctx, pr, kinds, since, note)
	}
	if len(ev.others) < sharedTimeoutOthers && !onBase {
		return nil
	}
	return ev
}

// timeoutCorroboration notes the other commits whose go test timed out in
// the jobs of kinds in the window: other pull requests' heads, and the
// forge's job packages.
func (s *Service) timeoutCorroboration(ctx context.Context, pr *PullRequest, kinds map[string]bool, since int64, note func(sha, label string)) {
	other, err := s.db.R.QueryContext(ctx, `SELECT p.number, h.sha, c.name FROM pull_requests p
		JOIN ci_heads h ON h.forge_id = p.forge_id AND h.repo = p.repo COLLATE NOCASE AND h.sha = p.head_sha
		JOIN ci_checks c ON c.head_id = h.id
		WHERE p.forge_id = ? AND p.repo = ? COLLATE NOCASE AND p.id != ? AND p.state IN ('open','draft')
		  AND c.state = 'failed' AND c.updated_at >= ? AND c.log LIKE '%panic: test timed out after%'`,
		pr.ForgeID, pr.Repo, pr.ID, since)
	if err == nil {
		for other.Next() {
			var n int
			var sha, name string
			if other.Scan(&n, &sha, &name) == nil && kinds[evidenceKind(checkJobName(name))] {
				note(sha, fmt.Sprintf("#%d", n))
			}
		}
		other.Close()
	}
	jobs, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT j.sha, j.event, j.ref, j.name FROM ci_job_packages p
		JOIN ci_jobs j ON j.forge_id = p.forge_id AND j.repo = p.repo AND j.task_id = p.task_id
		WHERE p.forge_id = ? AND p.repo = ? AND p.outcome = 'timeout' AND p.at >= ? ORDER BY p.at DESC`,
		pr.ForgeID, pr.Repo, since)
	if err == nil {
		own := fmt.Sprintf("#%d", pr.Number)
		for jobs.Next() {
			var sha, event, ref, name string
			if jobs.Scan(&sha, &event, &ref, &name) != nil || !kinds[evidenceKind(name)] {
				continue
			}
			if ref == own || strings.Contains(ref, fmt.Sprintf("pull/%d/", pr.Number)) {
				continue
			}
			if strings.Contains(ref, stackPrefix) {
				continue
			}
			label := short(sha)
			if ref != "" {
				label = ref + " " + short(sha)
			}
			note(sha, label)
		}
		jobs.Close()
	}
}

// oomCorroboration notes the other commits that a job of kinds was
// OOM-killed on in the window: other pull requests' heads, and the base
// branch's (its tip, and the commits its pushes ran). It says whether the
// base branch's was among them.
func (s *Service) oomCorroboration(ctx context.Context, pr *PullRequest, kinds map[string]bool, since int64, note func(sha, label string)) (onBase bool) {
	const mayBeKilled = `(c.log LIKE '%killed%' OR c.log LIKE '%out of memory%' OR c.log LIKE '%exit status 137%' OR c.log LIKE '%exit code 137%' OR c.log LIKE '%failed (exit 137)%')`
	read := func(query string, args []any, label func(n int, sha string) string) bool {
		rows, err := s.db.R.QueryContext(ctx, query, args...)
		if err != nil {
			if readFault(err) {
				s.log.WarnContext(ctx, "read the OOM kills of other commits", "pr", pr.ID, "err", err)
			}
			return false
		}
		defer rows.Close()
		found := false
		for rows.Next() {
			var n int
			var sha, name, log string
			if rows.Scan(&n, &sha, &name, &log) != nil || !kinds[evidenceKind(checkJobName(name))] || !onlyOOMFailures(cleanLog(log)) {
				continue
			}
			note(sha, label(n, sha))
			found = found || !sameSHA(sha, pr.HeadSHA)
		}
		if err := rows.Err(); err != nil && readFault(err) {
			s.log.WarnContext(ctx, "read the OOM kills of other commits", "pr", pr.ID, "err", err)
		}
		return found
	}
	read(`SELECT p.number, h.sha, c.name, c.log FROM pull_requests p
		JOIN ci_heads h ON h.forge_id = p.forge_id AND h.repo = p.repo COLLATE NOCASE AND h.sha = p.head_sha
		JOIN ci_checks c ON c.head_id = h.id
		WHERE p.forge_id = ? AND p.repo = ? COLLATE NOCASE AND p.id != ? AND p.state IN ('open','draft')
		  AND c.state = 'failed' AND c.updated_at >= ? AND `+mayBeKilled,
		[]any{pr.ForgeID, pr.Repo, pr.ID, since}, func(n int, _ string) string { return fmt.Sprintf("#%d", n) })
	base := cmp(pr.BaseRef, "main")
	return read(`SELECT 0, h.sha, c.name, c.log FROM ci_heads h JOIN ci_checks c ON c.head_id = h.id
		WHERE h.forge_id = ? AND h.repo = ? COLLATE NOCASE AND c.state = 'failed' AND c.updated_at >= ? AND `+mayBeKilled+`
		  AND (h.sha IN (SELECT head_sha FROM branch_activity WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND branch = ?)
		    OR h.sha IN (SELECT sha FROM ci_jobs WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND ref IN (?, ?) AND sha != '' AND started_at >= ?))`,
		[]any{pr.ForgeID, pr.Repo, since, pr.ForgeID, pr.Repo, pr.BaseRef, pr.ForgeID, pr.Repo, pr.BaseRef, "refs/heads/" + pr.BaseRef, since},
		func(_ int, sha string) string { return base + " " + short(sha) })
}

// goToolchainKillRE matches an OOM kill reported by the Go toolchain or
// runtime inside a failed step that itself exited with a non-137 status.
var goToolchainKillRE = lazyre.New(`(?i)\b(?:compile|link|asm|cgo|vet|go build)(?:\.exe)?: signal: killed\b|fatal error: (?:runtime: )?out of memory`)

// oomKillRE is what says a build or job without per-step exit reports was
// killed for want of memory: the Go toolchain's "compile: signal: killed"
// (the kernel's OOM killer), the runtime's own "out of memory", a container's
// OOMKilled, or a process killed with 137.
var oomKillRE = lazyre.New(`(?i)\b(?:compile|link|asm|cgo|vet|go build)(?:\.exe)?: signal: killed\b|fatal error: (?:runtime: )?out of memory|\bOOMKilled\b|\bout of memory: kill(?:ed)? process|^(?:exit status|(?:error: )?process completed with exit code) 137\b|^killed$`)

// goSourceErrorRE is a compiler's or Go linter's diagnostic in a source file:
// "x.go:12:3: undefined: y".
var goSourceErrorRE = lazyre.New(`^\S+\.go:\d+(?::\d+)?: `)

// stepFailedStartRE and stepFailedEndRE match the CI wrapper's fixed per-step
// failure markers in .forgejo/workflows/ci.yml:
//
//	=== NAME failed (exit N) ===
//	<step output>
//	::error title=NAME::failed (exit N)
var (
	stepFailedStartRE = lazyre.New(`^=== (.+?) failed \(exit (\d+)\) ===$`)
	stepFailedEndRE   = lazyre.New(`^::error(?: [^:]*)?\btitle=([^,:]+)(?:,[^:]*)?::failed \(exit (\d+)\)$`)
)

type failedStepReport struct {
	name  string
	code  string
	lines []string
}

// failedStepReports extracts the CI wrapper's per-step failure reports from a
// cleaned log, or nil when the log contains none.
func failedStepReports(lines []string) []failedStepReport {
	var reports []failedStepReport
	var cur *failedStepReport
	flush := func() {
		if cur != nil {
			reports = append(reports, *cur)
			cur = nil
		}
	}
	for _, l := range lines {
		if passedTestRE.MatchString(l) {
			continue
		}
		if m := stepFailedStartRE.FindStringSubmatch(l); m != nil {
			flush()
			cur = &failedStepReport{name: m[1], code: m[2]}
			continue
		}
		if m := stepFailedEndRE.FindStringSubmatch(l); m != nil {
			if cur != nil && cur.name == m[1] && cur.code == m[2] {
				flush()
			} else {
				flush()
				reports = append(reports, failedStepReport{name: m[1], code: m[2]})
			}
			continue
		}
		if cur != nil {
			cur.lines = append(cur.lines, l)
		}
	}
	flush()
	return reports
}

func isGoFailureLine(t string) bool {
	if strings.HasPrefix(t, "--- FAIL:") || goSourceErrorRE.MatchString(t) {
		return true
	}
	if strings.HasPrefix(t, "FAIL\t") || strings.HasPrefix(t, "FAIL ") {
		return !goBuildFailedRE.MatchString(t)
	}
	return false
}

func hasGoFailure(lines []string) bool {
	for _, l := range lines {
		if passedTestRE.MatchString(l) {
			continue
		}
		if isGoFailureLine(strings.TrimSpace(l)) {
			return true
		}
	}
	return false
}

func onlyOOMByPattern(lines []string, killRE *lazyre.Regexp) bool {
	killed := false
	for _, l := range lines {
		if passedTestRE.MatchString(l) {
			continue
		}
		t := strings.TrimSpace(l)
		switch {
		case isGoFailureLine(t):
			return false
		case killRE.MatchString(t):
			killed = true
		}
	}
	return killed
}

// onlyOOMFailures: a check's cleaned log says the toolchain or a step was
// killed for want of memory, and nothing else failed. When the log carries the
// CI wrapper's per-step reports ("=== NAME failed (exit N) ===" /
// "::error title=NAME::failed (exit N)"), each failed step is judged by its
// exit status: 137 is a kill unless the step's own output contains a Go
// failure, and any other non-zero exit is the change's unless that step's own
// output is a Go toolchain kill. Logs without step reports keep the line-based
// rule: a kill line with no failed test, package failure, or compile error.
// A line a test passed on says what the test printed, not what happened.
func onlyOOMFailures(lines []string) bool {
	if steps := failedStepReports(lines); len(steps) > 0 {
		killed := false
		for _, st := range steps {
			switch st.code {
			case "0":
				continue
			case "137":
				if hasGoFailure(st.lines) {
					return false
				}
				killed = true
			default:
				if !onlyOOMByPattern(st.lines, goToolchainKillRE) {
					return false
				}
				killed = true
			}
		}
		return killed
	}
	return onlyOOMByPattern(lines, oomKillRE)
}

// onlyGoTimeouts: every failure in a check's cleaned log is a package go
// test's -timeout stopped. A test that failed, a package that failed without
// running into its limit, or a build that failed is the change's, even in a
// job that also timed out.
func onlyGoTimeouts(lines []string) bool {
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "--- FAIL:") || goBuildFailedRE.MatchString(t) {
			return false
		}
	}
	timedOut := false
	for _, p := range goPackages(lines, nil) {
		switch p.outcome {
		case "fail":
			return false
		case "timeout":
			timedOut = true
		}
	}
	return timedOut
}

// goBuildFailedRE is go test's line for a package that didn't build:
// "FAIL\tgit.example.com/me/app/x [build failed]".
var goBuildFailedRE = lazyre.New(`^FAIL\s+\S+\s+\[(?:build|setup) failed\]`)

// sharedTimeoutState is a babysit's waits on shared timeouts, kept as a
// server setting while it runs.
type sharedTimeoutState struct {
	SHA   string `json:"sha"`             // the head last held by one
	Tip   string `json:"tip"`             // the base tip it was held at, or last tried on
	Retry bool   `json:"retry,omitempty"` // back in the line to be tried on a moved base
	Tries int    `json:"tries,omitempty"` // updates made to try it on a moved base
}

const sharedTimeoutPrefix = "ci_shared_timeout:"

func sharedTimeoutKey(babysitID int64) string {
	return sharedTimeoutPrefix + strconv.FormatInt(babysitID, 10)
}

func (s *Service) sharedTimeoutState(ctx context.Context, b *Babysit) sharedTimeoutState {
	var st sharedTimeoutState
	if v, err := s.serverSetting(ctx, s.db.R, sharedTimeoutKey(b.ID)); err == nil && v != "" {
		_ = json.Unmarshal([]byte(v), &st)
	}
	return st
}

func (s *Service) saveSharedTimeout(ctx context.Context, b *Babysit, st sharedTimeoutState) {
	if v, err := json.Marshal(st); err == nil {
		s.putSetting(ctx, sharedTimeoutKey(b.ID), string(v))
	}
}

// sharedTimeoutOver forgets a babysit's shared timeouts once its checks pass.
func (s *Service) sharedTimeoutOver(ctx context.Context, b *Babysit) {
	if st := s.sharedTimeoutState(ctx, b); st.SHA != "" || st.Tries > 0 {
		s.dropSetting(ctx, sharedTimeoutKey(b.ID))
	}
}

// waitOnSharedTimeout is the step of a pull request whose head failed only
// on go test timeouts, or OOM kills of the build, that CI shares
// (sharedTimeoutOf). An armed one is out of the merge line while its base
// stays, back in it to be tried again when the base moves. One not armed (a
// draft in work) just waits, with no round and no merge of the base into it,
// and goes the usual way once the base has moved, where a fix may have
// landed. false when its failure goes the usual way.
func (s *Service) waitOnSharedTimeout(ctx context.Context, b *Babysit, pr *PullRequest) bool {
	if pr.Outside {
		return false
	}
	st := s.sharedTimeoutState(ctx, b)
	if st.Tries >= sharedTimeoutRetries {
		return false
	}
	ev := s.sharedTimeoutOf(ctx, pr)
	if ev == nil {
		return false
	}
	base := cmp(pr.BaseRef, "its base")
	tip, behind, stale := s.behindBase(ctx, pr)
	armed := pr.ArmedAt != nil
	what := ev.what()
	if !armed && behind && !stale && tip != "" && st.Tip != "" && !sameSHA(tip, st.Tip) {
		// The base moved on while it waited: what broke the suite may be
		// fixed there, so it goes the usual way again (tried, like an armed
		// one's retry, only so often).
		st.Tip, st.Tries = tip, st.Tries+1
		s.saveSharedTimeout(ctx, b, st)
		return false
	}
	if armed && behind && !stale && tip != "" && (st.Retry || st.Tip != "" && !sameSHA(tip, st.Tip)) {
		if !st.Retry {
			st.Retry = true
			s.saveSharedTimeout(ctx, b, st)
		}
		if waits, _ := s.mergeWaitReasons(ctx, pr); len(waits) > 0 {
			s.setState(ctx, b, pr, BabysitWatching, what+"; "+waits[0])
			return true
		}
		var unlock func()
		ctx, unlock = s.queueLockCtx(ctx, pr)
		defer unlock()
		asked := pr
		if pr.QueuedAt == nil {
			c := *pr
			now := s.now()
			c.QueuedAt, c.ReadyAt = &now, nil
			asked = &c
		}
		ahead, err := s.queueAhead(ctx, asked)
		if err != nil {
			s.log.WarnContext(ctx, "read the merge line for a shared timeout's retry", "pr", pr.ID, "err", err)
			s.setState(ctx, b, pr, BabysitWatching, fmt.Sprintf("%s; %s moved on, so it is tried again on it at its turn (its place in the merge line couldn't be read; looking again)", what, base))
			return true
		}
		if len(ahead) > 0 {
			s.setState(ctx, b, pr, BabysitWatching, fmt.Sprintf("%s; %s moved on, so it is tried again on it at its turn, behind #%d", what, base, ahead[0].Number))
			return true
		}
		switch s.updateIfBehindThen(ctx, pr, func() { s.readyForUpdate(ctx, pr) }) {
		case upUpdated:
			st.Retry, st.Tip, st.Tries = false, tip, st.Tries+1
			s.saveSharedTimeout(ctx, b, st)
			fallthrough
		case upWaiting:
			if pr.QueuedAt == nil {
				s.setState(ctx, b, pr, BabysitWatching, what+"; tried again on the new "+base+": merged "+base+" into it")
				return true
			}
			s.setState(ctx, b, pr, BabysitWatching, what+"; front of the merge queue again: merged "+base+" into it to try it on the new base")
			return true
		case upToDate:
		default:
			return false
		}
	}
	newTip := tip != "" && (st.Tip == "" || !behind && !sameSHA(st.Tip, tip))
	if !sameSHA(st.SHA, pr.HeadSHA) || st.Retry || newTip {
		st.SHA, st.Retry = pr.HeadSHA, false
		if newTip {
			st.Tip = tip
		}
		s.saveSharedTimeout(ctx, b, st)
	}
	if pr.QueuedAt != nil {
		s.leaveQueueWhy(ctx, pr, ev.leaveWhy())
		pr.QueuedAt = nil
		s.log.Info("a pull request whose CI failed like the others' gave up its turn in the merge queue", "pr", pr.ID, "head", pr.HeadSHA, "kind", ev.kind)
		s.nudgeLine(ctx, pr)
	}
	key := ev.kind + "@" + pr.HeadSHA
	task := s.sharedTask(ctx, ev, pr)
	if b.told != key {
		if err := s.setBabysit(ctx, b, map[string]any{"told": key}); err != nil {
			if readFault(err) {
				s.log.WarnContext(ctx, "set babysit failed", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "err", err)
			}
		}
		seen := fmt.Sprintf("%s held by it: %s %s on %s (%s), as on %s; it waits %s for %s to move on.\n",
			faultCode(fmt.Sprintf("%s#%d", pr.Repo, pr.Number)), faultCode(joinAnd(ev.checks)), ev.failed(), short(pr.HeadSHA), faultCode(pr.URL), faultCode(joinAnd(ev.others)), waitsWhere(armed), base)
		var rerr error
		if ev.kind == sharedOOM {
			task, rerr = s.fileSharedOOM(ctx, pr.ForgeID, pr.Repo, seen)
		} else {
			ls, err := s.ciLimitsForPR(ctx, pr)
			if err != nil {
				s.log.Debug("CI limits for a shared timeout", "pr", pr.ID, "err", err)
			}
			task, rerr = s.fileCILimits(ctx, pr.ForgeID, pr.Repo, "problem", ls, seen)
		}
		if rerr != nil {
			if readFault(rerr) {
				s.log.WarnContext(ctx, "file the task of a shared CI failure failed", "forgeid", pr.ForgeID, "kind", ev.kind, "err", rerr)
			}
			// Filing failed: leave it untold so the next step files again.
			b.told = ""
			if err := s.setBabysit(ctx, b, map[string]any{"told": ""}); err != nil {
				s.log.WarnContext(ctx, "forget a shared CI failure's report", "babysit", b.ID, "err", err)
			}
		} else {
			b.told = key
		}
		if b.sessionID != 0 {
			tracked := ""
			if task != "" {
				tracked = " " + task + " tracks " + ev.tracks() + "."
			}
			text := fmt.Sprintf("%s#%d: %s in %s, as it %s lately on %s: %s. Waypoint starts no round for it and it waits %s until %s moves on; don't push to re-run it.%s",
				pr.Repo, pr.Number, ev.failedPhrase(), faultCode(joinAnd(ev.checks)), ev.asBefore(), faultCode(joinAnd(ev.others)), ev.blame(), waitsWhere(armed), base, tracked)
			if _, err := s.queueMessage(ctx, b.sessionID, text, "babysit:"+strconv.FormatInt(b.ID, 10)+":"+key, messageFrom{}, true); err != nil {
				s.log.WarnContext(ctx, "tell a session about its babysit", "babysit", b.ID, "err", err)
			}
		}
	}
	wait := what + "; " + waitsWhere(armed) + " until " + base + " moves on"
	if task != "" {
		wait += " (" + task + " tracks " + ev.tracks() + ")"
	}
	s.setState(ctx, b, pr, BabysitWatching, wait)
	return true
}

func (ev *sharedTimeoutEvidence) oom() bool { return ev.kind == sharedOOM }

// failedPhrase is what happened, as a clause.
func (ev *sharedTimeoutEvidence) failedPhrase() string {
	if ev.oom() {
		return "the build was killed for want of memory (OOM)"
	}
	return "go test timed out"
}

// failed is what happened to the checks.
func (ev *sharedTimeoutEvidence) failed() string {
	if ev.oom() {
		return "was killed for want of memory"
	}
	return "timed out"
}

// blame is whose fault it is.
func (ev *sharedTimeoutEvidence) blame() string {
	if ev.oom() {
		return "CI is short of memory, not this change"
	}
	return "the suite is slow, not this change"
}

// tracks is what the CI task is about.
func (ev *sharedTimeoutEvidence) tracks() string {
	if ev.oom() {
		return "the memory kills"
	}
	return "the slow suite"
}

func (ev *sharedTimeoutEvidence) leaveWhy() string {
	if ev.oom() {
		return "its build was killed for want of memory like the others'"
	}
	return "its tests timed out like the others'"
}

// what is the wait's first words.
func (ev *sharedTimeoutEvidence) what() string {
	return fmt.Sprintf("%s in %s, as it %s lately on %s: %s", ev.failedPhrase(), joinAnd(ev.checks), ev.asBefore(), joinAnd(ev.others), ev.blame())
}

// asBefore is "did" or "was" for what happened to the others too.
func (ev *sharedTimeoutEvidence) asBefore() string {
	if ev.oom() {
		return "was"
	}
	return "did"
}

// waitsWhere is where a held pull request waits: an armed one out of the
// merge line, one in work with no round started for it.
func waitsWhere(armed bool) string {
	if armed {
		return "out of the merge line"
	}
	return "with no round started"
}

// sharedTask is the open CI task of what ev found, or "".
func (s *Service) sharedTask(ctx context.Context, ev *sharedTimeoutEvidence, pr *PullRequest) string {
	if ev.oom() {
		return s.repoTask(ctx, pr.ForgeID, pr.Repo, sharedOOMTitle(pr.Repo))
	}
	return s.ciLimitsTask(ctx, pr.ForgeID, pr.Repo)
}

// sharedOOMTitle is the one task per repo about its CI being killed for
// want of memory.
func sharedOOMTitle(repo string) string {
	return excerpt("CI jobs of "+repo+" are OOM-killed (signal: killed)", 200)
}

// sharedOOMTaskText is what the task is for, and what an agent could do.
func sharedOOMTaskText(repo string) string {
	return "Jobs of " + repo + "'s CI are killed for want of memory (`compile: signal: killed`, `fatal error: runtime: out of memory`, exit 137), " +
		"on more than one pull request or on the base branch, so the cause is CI's, not a change's (WP-ADR169). " +
		"Waypoint holds the pull requests it hits and starts no round for them; they wait for the base branch to move on.\n\n" +
		"What would help, for whoever takes this to weigh:\n\n" +
		"1. **Read the failing jobs' logs** (`wp ci log --run N`, the sightings below) and find what ran at the time: how many packages compile or link at once, `go test -p`, `GOMAXPROCS`, `GOFLAGS`, the jobs sharing the runner's memory.\n" +
		"2. **Lower the memory**: fewer concurrent compiles in the shard scripts (`.forgejo/scripts/`), a different shard split for the package that is large to compile, a runner with more memory, or the runner's job concurrency in `.forgejo/workflows/`.\n" +
		"3. **Ship it as its own pull request against the base branch**, never on an unrelated change. Files under `.forgejo/` are protected: send changes to them as `wp request change`.\n\n" +
		"Each pull request held by it is added here as a comment.\n\n"
}

// fileSharedOOM files repo's OOM kills as a task for an agent, or adds the
// sighting to the open one (one per repo, however many pull requests it
// hits). It returns the task's key, "" when there is no project or owner to
// file it; err when filing failed or what it needs couldn't be read, so the
// caller files again later.
func (s *Service) fileSharedOOM(ctx context.Context, forgeID int64, repo, seen string) (string, error) {
	defer forgeLocks.lock(fmt.Sprintf("sharedoom:%d:%s", forgeID, strings.ToLower(repo)))()
	writer, project, err := s.repoTaskWriter(ctx, forgeID, repo)
	if err != nil || project == 0 {
		return "", err
	}
	open, err := s.repoTaskRead(ctx, forgeID, repo, sharedOOMTitle(repo))
	if err != nil {
		return "", err
	}
	if open != "" {
		if _, err := s.AddComment(ctx, &writer, open, seen); err != nil {
			s.log.WarnContext(ctx, "add to the shared OOM task", "task", open, "err", err)
			return open, err
		}
		return open, nil
	}
	made, err := s.CreateIssue(ctx, &writer, IssueInput{Project: itoa64(project), Type: "bug", Agent: "claude", Priority: "high", Labels: []string{"ci"},
		Title: sharedOOMTitle(repo), Description: sharedOOMTaskText(repo) + seen})
	if err != nil {
		s.log.WarnContext(ctx, "file the shared OOM task", "repo", repo, "err", err)
		return "", err
	}
	return made.Key, nil
}

// ciLimitsForPR is the limits of pr's repo, for the task's comment.
func (s *Service) ciLimitsForPR(ctx context.Context, pr *PullRequest) ([]ciLimit, error) {
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return nil, err
	}
	return s.ciLimitsOf(ctx, f, pr.Repo)
}
