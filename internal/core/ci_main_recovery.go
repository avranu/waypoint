package core

import (
	gocmp "cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/lazyre"
	"git.jmann.me/claude/waypoint/internal/redact"
	"git.jmann.me/claude/waypoint/internal/testevidence"
)

// Default-branch push CI auto-recovery (WP-2954).
//
// Non-overlap with concurrent CI work:
//   - ci_doctor.go (main_red) and PR #913 (WP-2853 periodic_review main_red)
//     are read-only diagnostics; this file performs active recovery only.
//   - PR #931 / #937 update ci_doctor, ci_doctor_runners, ci_urgent, and merge_line.
//   - WP-2592 covers merge-line batching/bisection and coalesced landing.
//   - checkBaseFaults / checkBaseAdvisories (ci_base_fault.go) own recent (<24h)
//     branch-head runner faults and advisories-only failures.
// This file stays isolated in the ci coremap domain with minimal wiring in
// RecordCIHistory (ci_history.go).

const (
	mainRecoveryKeyPrefix = "ci_main_recovery:"
	// mainRecoveryWindow covers quiet repos whose last default-branch push may
	// sit cancelled/red for several days (e.g. a quiet repo's 90h-old cancelled run).
	mainRecoveryWindow = 14 * 24 * time.Hour
	// mainRecoveryMaxReruns matches WP-2954's 1-2 retry bound and cancelledReruns
	// in ci_fault_retry.go so flaky/cancelled runs never loop.
	mainRecoveryMaxReruns = 2
	// mainRecoverySettle reuses faultRerunSettle (3m) so Forgejo can start the
	// rerun before the next pass inspects it.
	mainRecoverySettle = faultRerunSettle
	// mainRecoveryJobSettle matches ci_base_fault.go's 5m grace period while
	// Forgejo finishes populating a run's jobs and logs.
	mainRecoveryJobSettle = 5 * time.Minute
	// mainRecoveryNoWriterRetry rate-limits re-checking a repo with no attached
	// project or enabled owner so recovery resumes once configured without polling.
	mainRecoveryNoWriterRetry = time.Hour
	// mainRecoveryExcerptMax matches flakeExcerptMax (ci_flake.go) per failed job.
	mainRecoveryExcerptMax = 3000
	// mainRecoveryDetailsMax bounds the full failure body well under both
	// maxCommentLen (50_000) and maxDescriptionLen (100_000).
	mainRecoveryDetailsMax  = 35_000
	mainRecoveryRunRefsMax  = 2048
	mainRecoveryNotesMax    = 4096
	mainRecoveryFlakeWindow = evidenceKeep
	mainDefaultWorkflowKey  = "(default)"
)

var ciMainRecoveryTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "waypoint_ci_main_recovery_total",
	Help: "Default-branch push CI recovery actions by outcome.",
}, []string{"action"})

var (
	ciPEMBeginRE        = lazyre.New(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
	ciPEMEndRE          = lazyre.New(`-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	ciPEMInlineRE       = lazyre.New(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----(?:\\n|[^\n])*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	ciPEMBodyLineRE     = lazyre.New(`^(?:[A-Za-z0-9+/=]{16,}|(?:Proc-Type|DEK-Info):.*)$`)
	ciAuthHeaderRE      = lazyre.New(`(?i)((?:proxy-)?authorization["']?\s*[:=]\s*\[?\s*["']?(?:(?:bearer|basic|token)\s+)?)([^\s"'\],;}]+)`)
	ciBearerSchemeRE    = lazyre.New(`(?i)\b(Bearer\s+)([A-Za-z0-9._~+/=-]{8,})`)
	ciTokenPrefRE       = lazyre.New(`\b(?:sk-[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9_]{16,}|github_pat_[A-Za-z0-9_]{20,}|glpat-[A-Za-z0-9_-]{16,}|(?:AKIA|ASIA)[0-9A-Z]{16}|xox[baprs]-[A-Za-z0-9-]{10,}|AIza[0-9A-Za-z_-]{35}|npm_[A-Za-z0-9]{20,}|eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,})\b`)
	ciCredURLRE         = lazyre.New(`[A-Za-z][A-Za-z0-9+.-]*://[^\s'"` + "`" + `@)\]}]+:[^\s'"` + "`" + `@)\]}]+@[^\s'"` + "`" + `)\]}]+`)
	ciUserInfoHTTPURLRE = lazyre.New(`https?://[^\s'"` + "`" + `@/)\]}]+@[^\s'"` + "`" + `)\]}]+`)
	ciURLQuerySecretRE  = lazyre.New(`(?i)([?&](?:api[_-]?key|apikey|access[_-]?token|refresh[_-]?token|id[_-]?token|auth[_-]?token|token|secret|password|passwd|pwd|sig|signature|key)=)([^&#\s"'\)]+)`)
	ciSecretKVRE        = lazyre.New(`(?i)(^|[\s,{(\[;"'])("?(?:[A-Za-z0-9_.-]*(?:password|passwd|secret|token|apikey|api[_-]?key|access[_-]?key|private[_-]?key|signing[_-]?key|encryption[_-]?key|credential|cookie|session[_-]?(?:id|token|key|secret)|auth[_-]?(?:token|key|header|secret|pass|password)|client[_-]?secret|x[_-]?api[_-]?key|x[_-]?auth[_-]?token)[A-Za-z0-9_.-]*|pwd|pat|jwt|bearer)"?\s*(?:=|:)\s*\[?\s*)(?:'([^']*)'|"((?:\\.|[^"\\])*)"|([^\s"',;}\])]+))`)
	ciAttachedFlagRE    = lazyre.New(`(^|\s)(-H|-u)('[^']*'|"(?:\\.|[^"\\])*"|\S+)`)
	ciSpacedFlagRE      = lazyre.New(`(?i)(^|\s)(-(?:H|u)|--(?:header|user|token|password|passwd|secret|api[_-]?key|auth[_-]?token))(\s+)('[^']*'|"(?:\\.|[^"\\])*"|[^\s-]\S*)`)
	goTestFailRE        = lazyre.New(`^--- FAIL: (\S+)`)
)

// mainWorkflowState tracks durable recovery state for one workflow on the
// default branch so multi-workflow repos never let one passing workflow close
// or mask another workflow's failure (6957.1, 6957.16).
type mainWorkflowState struct {
	SHA              string `json:"sha,omitempty"`
	Run              int64  `json:"run,omitempty"`                // highest run index tracked for SHA
	Reruns           int    `json:"reruns,omitempty"`             // completed RetryRun calls (err == nil && n > 0)
	RerunErrs        int    `json:"rerun_errs,omitempty"`         // failed or 0-job RetryRun attempts
	LastRerun        int64  `json:"last_rerun,omitempty"`         // unix ms of last rerun attempt
	Settled          bool   `json:"settled,omitempty"`            // true once (SHA, SettledRun) is settled
	SettledRun       int64  `json:"settled_run,omitempty"`        // run index settled
	RunnerFaultAsked bool   `json:"runner_fault_asked,omitempty"` // settled because checkBaseFaults ended baseFaultAsked
	NoWriterAt       int64  `json:"no_writer_at,omitempty"`       // unix ms when no project/owner prevented filing
	NotedSHA         string `json:"noted_sha,omitempty"`          // last failing SHA filed/commented on IssueKey
	NotedRun         int64  `json:"noted_run,omitempty"`          // last failing run index filed/commented on IssueKey
	RedRun           int64  `json:"red_run,omitempty"`            // >0 while this workflow is broken on the open task
}

func (w *mainWorkflowState) clone() *mainWorkflowState {
	if w == nil {
		return nil
	}
	cp := *w
	return &cp
}

func (w *mainWorkflowState) totalAttempts() int {
	if w == nil {
		return 0
	}
	return w.Reruns + w.RerunErrs
}

func (w *mainWorkflowState) maxRun() int64 {
	if w == nil {
		return 0
	}
	return max(w.Run, w.RedRun, w.SettledRun, w.NotedRun)
}

// mainRecoveryState is the durable recovery bookkeeping for one repo's default
// branch (WP-2954), kept as JSON in server_settings under mainRecoveryKeyPrefix.
type mainRecoveryState struct {
	Workflows         map[string]*mainWorkflowState `json:"workflows,omitempty"`
	IssueKey          string                        `json:"issue_key,omitempty"`
	ResolveNoWriterAt int64                         `json:"resolve_no_writer_at,omitempty"`
	NotedResolveKey   string                        `json:"noted_resolve_key,omitempty"`
}

func (st mainRecoveryState) clone() mainRecoveryState {
	out := mainRecoveryState{
		IssueKey:          st.IssueKey,
		ResolveNoWriterAt: st.ResolveNoWriterAt,
		NotedResolveKey:   st.NotedResolveKey,
	}
	if st.Workflows != nil {
		out.Workflows = make(map[string]*mainWorkflowState, len(st.Workflows))
		for k, v := range st.Workflows {
			out.Workflows[k] = v.clone()
		}
	}
	return out
}

func (st *mainRecoveryState) workflow(wfKey string) *mainWorkflowState {
	if st.Workflows == nil {
		st.Workflows = map[string]*mainWorkflowState{}
	}
	w := st.Workflows[wfKey]
	if w == nil {
		w = &mainWorkflowState{}
		st.Workflows[wfKey] = w
	}
	return w
}

func (st mainRecoveryState) hasUnresolvedRed() bool {
	for _, w := range st.Workflows {
		if w != nil && w.RedRun > 0 {
			return true
		}
	}
	return false
}

func encodeMainRecoveryState(st mainRecoveryState) string {
	b, err := json.Marshal(st)
	if err != nil {
		return ""
	}
	return string(b)
}

func mainRecoverySettingKey(forgeID int64, repo, branch string) string {
	return fmt.Sprintf("%s%d|%s|%s", mainRecoveryKeyPrefix, forgeID, strings.ToLower(repo), branch)
}

func mainWorkflowKey(workflow string) string {
	if wf := strings.TrimSpace(workflow); wf != "" {
		return wf
	}
	return mainDefaultWorkflowKey
}

func mainRedTaskTitle(repo, branch string) string {
	return kernel.Excerpt("Fix broken "+branch+" CI on "+repo, 200)
}

func isMainFailedOrCancelledStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failure", "failed", "error", "timed_out", "cancelled":
		return true
	}
	return false
}

func isMainFailedJob(j ActionJob) bool {
	return isMainFailedOrCancelledStatus(j.Status)
}

// isDeployOrReleaseJob reports whether a workflow or job name indicates a
// deployment, release, or delivery/publishing side effect that must never be
// auto-rerun (6957.2, 7481.4).
func isDeployOrReleaseJob(name string) bool {
	for _, tok := range splitJobTokens(name) {
		switch tok {
		case "deploy", "deploys", "deployed", "deploying", "deployment", "deployments",
			"redeploy", "redeploying", "redeployment",
			"release", "releases", "released", "releasing",
			"publish", "publishes", "published", "publishing",
			"ship", "ships", "shipped", "shipping",
			"cd", "rollout", "rollouts", "promote", "promotion":
			return true
		}
	}
	return false
}

// splitJobTokens splits a workflow/job name on non-alphanumerics as well as
// camelCase, acronym, and digit transitions (e.g. "deployProd.yml" -> ["deploy", "prod", "yml"]).
func splitJobTokens(name string) []string {
	var tokens []string
	var cur []rune
	runes := []rune(name)
	flush := func() {
		if len(cur) > 0 {
			tokens = append(tokens, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	for i, r := range runes {
		isLower := r >= 'a' && r <= 'z'
		isUpper := r >= 'A' && r <= 'Z'
		isDigit := r >= '0' && r <= '9'
		if !isLower && !isUpper && !isDigit {
			flush()
			continue
		}
		if len(cur) > 0 {
			prev := cur[len(cur)-1]
			prevLower := prev >= 'a' && prev <= 'z'
			prevUpper := prev >= 'A' && prev <= 'Z'
			prevDigit := prev >= '0' && prev <= '9'
			nextLower := i+1 < len(runes) && runes[i+1] >= 'a' && runes[i+1] <= 'z'
			if (prevLower && isUpper) || (prevUpper && isUpper && nextLower) || (prevDigit != isDigit) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return tokens
}

func hasJobWord(name, word string) bool {
	return slices.Contains(splitJobTokens(name), strings.ToLower(word))
}

// containsTestToken reports whether text mentions testName as a standalone
// identifier token (not as a prefix/suffix of a longer identifier, nor as a
// parent or child segment of a "/"-joined subtest path).
func containsTestToken(text, testName string) bool {
	if text == "" || testName == "" {
		return false
	}
	isIdent := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
	}
	for start := 0; start < len(text); {
		idx := strings.Index(text[start:], testName)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(testName)
		// A '/'-joined neighbour is a subtest path ("TestFoo/case"): a title
		// naming a subtest is not evidence about its parent or a sibling
		// (6957.11, 6957.33).
		subPath := func(i int) bool { return i >= 0 && i < len(text) && text[i] == '/' }
		beforeOK := pos == 0 || (!isIdent(text[pos-1]) && !subPath(pos-1))
		afterOK := end == len(text) || (!isIdent(text[end]) && (!subPath(end) || end+1 >= len(text) || !isIdent(text[end+1])))
		if beforeOK && afterOK {
			return true
		}
		start = pos + 1
	}
	return false
}

// failingGoTestPackages maps Go test names from "--- FAIL: <name>" lines to
// every repo-relative package that failed a test of that name, taken from the
// closing "FAIL\t<import-path>\t<dur>s" line, and reports which test names
// came from Go test output. A failure that never got a closing FAIL line for
// its package (truncated log, or a package that printed "ok") is recorded
// under the empty package, so it is never matched to another package's
// flake evidence (7010.12, 7124.8, 7200.2). One name failing in two packages
// keeps both entries rather than the later one masking the earlier.
func failingGoTestPackages(lines []string) (pkgs map[string][]string, goTests map[string]bool) {
	var pending []string
	pkgs = map[string][]string{}
	goTests = map[string]bool{}
	attribute := func(pkg string) {
		for _, tn := range pending {
			if !slices.Contains(pkgs[tn], pkg) {
				pkgs[tn] = append(pkgs[tn], pkg)
			}
		}
		pending = pending[:0]
	}
	for _, l := range lines {
		if m := goTestFailRE.FindStringSubmatch(l); m != nil {
			tn := cutLine(strings.TrimSpace(m[1]))
			if tn != "" {
				goTests[tn] = true
				pending = append(pending, tn)
			}
			continue
		}
		if m := goPackageRE.FindStringSubmatch(l); m != nil {
			if m[1] == "FAIL" {
				attribute(repoPackage(m[2], nil))
			} else {
				attribute("")
			}
		}
	}
	attribute("")
	return pkgs, goTests
}

// excerptTailKeepLines keeps the last maxBytes bytes of s on clean UTF-8 and
// line boundaries so terminal build/deploy errors are preserved (6957.19).
func excerptTailKeepLines(s string, maxBytes int) string {
	s = strings.TrimRight(s, "\n")
	if len(s) <= maxBytes || maxBytes <= 0 {
		return s
	}
	const prefix = "…\n"
	budget := maxBytes - len(prefix)
	if budget <= 0 {
		cut := len(s) - maxBytes
		for cut < len(s) && !utf8.RuneStart(s[cut]) {
			cut++
		}
		return s[cut:]
	}
	cut := len(s) - budget
	// Prefer starting on the next newline when it still leaves meaningful tail.
	if nl := strings.IndexByte(s[cut:], '\n'); nl >= 0 && cut+nl+1 < len(s) {
		cut = cut + nl + 1
	} else {
		for cut < len(s) && !utf8.RuneStart(s[cut]) {
			cut++
		}
	}
	return prefix + s[cut:]
}

func isBenignDiagnosticLiteral(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "true", "false", "null", "nil", "<nil>", "none", redact.Placeholder:
		return true
	}
	return false
}

// redactCIExcerpt scrubs likely secrets/tokens from a CI log excerpt before
// truncation or copying into a Waypoint task description or comment (6957.14, 7481.3),
// while preserving benign diagnostic values (such as "authorized=false") and
// non-credentialed URL paths.
func redactCIExcerpt(s string) string {
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	inPEM := false
	for _, line := range lines {
		l := line
		if inPEM {
			if ciPEMEndRE.MatchString(l) {
				inPEM = false
				continue
			}
			body := strings.TrimSpace(logStamp.ReplaceAllString(strings.TrimRight(l, "\r"), ""))
			if body == "" || ciPEMBodyLineRE.MatchString(body) {
				continue
			}
			// Truncated PEM block followed by normal log output: stop skipping
			// and fall through to redact this line normally.
			inPEM = false
		}
		if strings.Contains(l, "PRIVATE KEY-----") {
			l = ciPEMInlineRE.ReplaceAllString(l, redact.Placeholder)
			if loc := ciPEMBeginRE.FindStringIndex(l); loc != nil {
				l = l[:loc[0]] + redact.Placeholder
				inPEM = true
				out = append(out, l)
				continue
			}
		}
		if strings.Contains(l, "://") {
			l = ciCredURLRE.ReplaceAllStringFunc(l, redact.URL)
			l = ciUserInfoHTTPURLRE.ReplaceAllStringFunc(l, redact.URL)
			if strings.Contains(l, "?") || strings.Contains(l, "&") {
				l = ciURLQuerySecretRE.ReplaceAllString(l, "${1}"+redact.Placeholder)
			}
		}
		l = ciAuthHeaderRE.ReplaceAllString(l, "${1}"+redact.Placeholder)
		l = ciBearerSchemeRE.ReplaceAllString(l, "${1}"+redact.Placeholder)
		l = ciTokenPrefRE.ReplaceAllString(l, redact.Placeholder)
		if strings.Contains(l, "=") || strings.Contains(l, ":") {
			l = ciSecretKVRE.ReplaceAllStringFunc(l, func(m string) string {
				sub := ciSecretKVRE.FindStringSubmatch(m)
				if len(sub) < 6 {
					return m
				}
				switch {
				case sub[3] != "":
					if isBenignDiagnosticLiteral(sub[3]) {
						return m
					}
					return sub[1] + sub[2] + "'" + redact.Placeholder + "'"
				case sub[4] != "":
					if isBenignDiagnosticLiteral(sub[4]) {
						return m
					}
					return sub[1] + sub[2] + `"` + redact.Placeholder + `"`
				default:
					if isBenignDiagnosticLiteral(sub[5]) {
						return m
					}
					return sub[1] + sub[2] + redact.Placeholder
				}
			})
		}
		if strings.Contains(l, " -") || strings.HasPrefix(l, "-") {
			l = ciAttachedFlagRE.ReplaceAllString(l, "${1}${2}"+redact.Placeholder)
			l = ciSpacedFlagRE.ReplaceAllString(l, "${1}${2}${3}"+redact.Placeholder)
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}

func isNonTransientIssueErr(err error) bool {
	return kernel.IsInvalid(err) || errors.Is(err, ErrForbidden) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict)
}

type mainFailedJob struct {
	RunIndex int64
	RunURL   string
	Workflow string
	JobName  string
	Status   string
	Tests    []string
	Excerpt  string
}

type mainRunVerdict int

const (
	mainVerdictDeterministic mainRunVerdict = iota
	mainVerdictFlaky
	mainVerdictCancelled
	mainVerdictRunnerFault
	mainVerdictRunnerFaultHandled
	mainVerdictSuperseded
	mainVerdictAdvisories
)

type mainClassifiedRun struct {
	wfKey        string
	run          ActionRun
	verdict      mainRunVerdict
	reason       string
	skipRerunWhy string
	flakeSources []string
	jobs         []mainFailedJob
}

type mainWorkflowTip struct {
	wfKey      string
	latest     ActionRun
	latestDone *ActionRun
}

// mainBranchHeadSHA returns the CommitSHA of the newest push run (by index) on
// the branch, used to ensure reruns only target the current branch head (7010.7).
func mainBranchHeadSHA(runs []ActionRun) string {
	if len(runs) == 0 {
		return ""
	}
	best := runs[0]
	for _, r := range runs[1:] {
		if r.Index > best.Index {
			best = r
		}
	}
	return best.CommitSHA
}

// mainBranchWorkflowTips groups a branch's push runs by workflow and returns
// each workflow's newest non-skipped run and newest finished non-skipped run,
// sorted deterministically by workflow key.
func mainBranchWorkflowTips(runs []ActionRun) []mainWorkflowTip {
	if len(runs) == 0 {
		return nil
	}
	sorted := slices.Clone(runs)
	slices.SortFunc(sorted, func(a, b ActionRun) int { return gocmp.Compare(b.Index, a.Index) })
	byWF := map[string]*mainWorkflowTip{}
	for _, r := range sorted {
		if strings.EqualFold(strings.TrimSpace(r.Status), "skipped") {
			continue
		}
		wfKey := mainWorkflowKey(r.WorkflowID)
		tip := byWF[wfKey]
		if tip == nil {
			tip = &mainWorkflowTip{wfKey: wfKey, latest: r}
			byWF[wfKey] = tip
		}
		if tip.latestDone == nil && !ciPending(r.Status) {
			cp := r
			tip.latestDone = &cp
		}
	}
	out := make([]mainWorkflowTip, 0, len(byWF))
	for _, wfKey := range slices.Sorted(maps.Keys(byWF)) {
		out = append(out, *byWF[wfKey])
	}
	return out
}

// checkMainRecovery inspects each workflow's latest push runs on repo's default
// branch and auto-recovers red or cancelled runs (WP-2954):
//   - Purely cancelled non-deploy/release runs and non-deploy/release runs
//     failing solely on known flaky test(s) on the current branch head get a
//     bounded idempotent rerun (at most mainRecoveryMaxReruns attempts per
//     workflow on a commit SHA, persisted before RetryRun is called).
//   - Runs that remain red after bounded reruns or fail deterministically
//     (including deploy/release failures, cancelled deploy/release runs, and
//     runner/time-limit faults outside checkBaseFaults' ownership) file or
//     update one deduplicated #ci-urgent bug task in the repo's owning project
//     with redacted, tail-preserving failing job excerpts.
//   - Once every failing workflow on the default branch has passed (including
//     advisories-only fix commits and passing runs before a newer pending push),
//     any open Waypoint-filed task is automatically resolved.
//
// Returns true when follow-up work remains for a later pass (in-flight rerun,
// settle wait, or transient error).
func (s *Service) checkMainRecovery(ctx context.Context, f *Forge, repo string, fresh map[int64]ActionRun) (workLeft bool) {
	cl, ok := s.Forges.(ForgeActionLogs)
	if !ok || f.token == "" {
		return false
	}
	branch := s.cachedDefaultBranch(ctx, f.ID, repo)
	if branch == "" {
		hasCandidates, err := s.hasMainRecoveryCandidates(ctx, f.ID, repo, fresh)
		if err != nil {
			if kernel.ReadFault(err) {
				s.log.WarnContext(ctx, "main recovery: check candidate runs", "repo", repo, "err", err)
			}
			return true
		}
		if !hasCandidates {
			return false
		}
		branch = strings.TrimPrefix(s.baseDefaultBranch(ctx, f, repo), "refs/heads/")
		if branch == "" {
			return true
		}
	}
	key := mainRecoverySettingKey(f.ID, repo, branch)
	st, had, corrupt, err := s.mainRecoveryStateFor(ctx, key)
	if err != nil {
		if kernel.ReadFault(err) {
			s.log.WarnContext(ctx, "main recovery: read stored state", "repo", repo, "err", err)
		}
		return true
	}
	branchRuns, err := s.mainPushRuns(ctx, f.ID, repo, branch, fresh)
	if err != nil {
		if kernel.ReadFault(err) {
			s.log.WarnContext(ctx, "main recovery: read push runs", "repo", repo, "err", err)
		}
		return true
	}
	if len(branchRuns) == 0 && !had {
		return false
	}
	tips := mainBranchWorkflowTips(branchRuns)
	if len(tips) == 0 {
		return false
	}
	branchHeadSHA := mainBranchHeadSHA(branchRuns)

	now := s.now()
	nowMS := now.UnixMilli()
	stateDirty := false

	// Prune workflow state entries that aged out of mainRecoveryWindow or were
	// deleted/renamed so they cannot block auto-resolve forever (7010.5).
	presentWF := make(map[string]bool, len(tips))
	for _, tip := range tips {
		presentWF[tip.wfKey] = true
	}
	for wfKey := range st.Workflows {
		if !presentWF[wfKey] {
			delete(st.Workflows, wfKey)
			stateDirty = true
		}
	}

	clearedThisPass := map[string]bool{}
	var latestGreen *ActionRun

	type inspectTarget struct {
		wfKey      string
		run        ActionRun
		allowRerun bool
		superseded bool
	}
	var toInspect []inspectTarget

	for _, tip := range tips {
		wfKey := tip.wfKey
		wfSt := st.Workflows[wfKey]
		switch {
		case ciPending(tip.latest.Status):
			workLeft = true
			if wfSt != nil && wfSt.Settled && kernel.SameSHA(wfSt.SHA, tip.latest.CommitSHA) {
				wfSt.Settled = false
				wfSt.RunnerFaultAsked = false
				stateDirty = true
			}
			// Only apply an older completed run when wfSt does not already track
			// tip.latest or a run newer than tip.latestDone (c13047): an older
			// success must not delete the newer SHA's retry budget or resolve its
			// task, and an older failure must not overwrite its state.
			wfTracksNewer := wfSt != nil && (kernel.SameSHA(wfSt.SHA, tip.latest.CommitSHA) ||
				(tip.latestDone != nil && wfSt.maxRun() > tip.latestDone.Index))
			if !wfTracksNewer && tip.latestDone != nil && !kernel.SameSHA(tip.latestDone.CommitSHA, tip.latest.CommitSHA) {
				if strings.EqualFold(strings.TrimSpace(tip.latestDone.Status), "success") {
					// Busy main (7010.8): a passing run completed before the
					// newer pending push, so clear this workflow's red state.
					if latestGreen == nil || tip.latestDone.Index > latestGreen.Index {
						cp := *tip.latestDone
						latestGreen = &cp
					}
					if wfSt != nil {
						delete(st.Workflows, wfKey)
						stateDirty = true
					}
				} else if isMainFailedOrCancelledStatus(tip.latestDone.Status) && !strings.EqualFold(strings.TrimSpace(tip.latestDone.Status), "cancelled") {
					// Busy main (6957.6, 7010.1): inspect earlier non-cancelled
					// failures while a newer SHA runs, without rerunning the
					// superseded SHA and without filing concurrency-cancelled runs.
					toInspect = append(toInspect, inspectTarget{wfKey: wfKey, run: *tip.latestDone, allowRerun: false, superseded: true})
				}
			}
		case isMainFailedOrCancelledStatus(tip.latest.Status):
			// Only rerun runs on the current branch head SHA so an older
			// path-filtered workflow run is never re-executed (7010.7).
			allowRerun := kernel.SameSHA(tip.latest.CommitSHA, branchHeadSHA)
			toInspect = append(toInspect, inspectTarget{wfKey: wfKey, run: tip.latest, allowRerun: allowRerun})
		case strings.EqualFold(strings.TrimSpace(tip.latest.Status), "success"):
			if latestGreen == nil || tip.latest.Index > latestGreen.Index {
				cp := tip.latest
				latestGreen = &cp
			}
			if wfSt != nil {
				delete(st.Workflows, wfKey)
				stateDirty = true
			}
		}
	}

	if stateDirty {
		if err := s.keepSetting(ctx, key, encodeMainRecoveryState(st)); err != nil {
			return true
		}
		stateDirty = false
	}

	var deterministicRuns []mainClassifiedRun
	var rerunnableRuns []mainClassifiedRun
	var unrerunnableRuns []mainClassifiedRun
	var baseFaultMap map[string]baseFault
	baseFaultLoaded := false
	loadBaseFaults := func() map[string]baseFault {
		if !baseFaultLoaded {
			baseFaultMap = s.baseFaults(ctx, f.ID, repo)
			baseFaultLoaded = true
		}
		return baseFaultMap
	}

	for _, target := range toInspect {
		r := target.run
		wfKey := target.wfKey
		wfSt := st.workflow(wfKey)
		if !kernel.SameSHA(wfSt.SHA, r.CommitSHA) {
			wfSt.SHA = r.CommitSHA
			wfSt.Run = r.Index
			wfSt.Reruns = 0
			wfSt.RerunErrs = 0
			wfSt.LastRerun = 0
			wfSt.Settled = false
			wfSt.SettledRun = 0
			wfSt.RunnerFaultAsked = false
			wfSt.NoWriterAt = 0
			stateDirty = true
		} else if r.Index > wfSt.Run {
			wfSt.Run = r.Index
			stateDirty = true
		}
		_, inFresh := fresh[r.Index]
		if wfSt.Settled && r.Index <= wfSt.SettledRun {
			if wfSt.RedRun == 0 && !wfSt.RunnerFaultAsked {
				// Settled as advisories-only: does not block main-red resolution
				// and still supplies latestGreen so deferred resolves retry (7124.1).
				clearedThisPass[wfKey] = true
				if latestGreen == nil || r.Index > latestGreen.Index {
					cp := r
					latestGreen = &cp
				}
				continue
			}
			// If the run fell off ActionRuns page 1 and an open task tracks it,
			// probe ActionRunNumber so a passing manual rerun resolves it (6957.18).
			if !inFresh && (wfSt.RedRun > 0 || st.IssueKey != "") {
				cur, err := cl.ActionRunNumber(ctx, f, repo, r.Index)
				if err != nil {
					if !errors.Is(err, ErrUnsupported) {
						workLeft = true
					}
					continue
				}
				if strings.EqualFold(strings.TrimSpace(cur.Status), "success") {
					s.updateCIRunStatus(ctx, f.ID, repo, *cur)
					if latestGreen == nil || cur.Index > latestGreen.Index {
						cp := *cur
						latestGreen = &cp
					}
					delete(st.Workflows, wfKey)
					clearedThisPass[wfKey] = true
					stateDirty = true
					continue
				}
				if ciPending(cur.Status) {
					workLeft = true
					wfSt.Settled = false
					wfSt.RunnerFaultAsked = false
					stateDirty = true
				}
			}
			continue
		}
		if wfSt.NoWriterAt > 0 && now.Sub(kernel.MillisToTime(wfSt.NoWriterAt)) < mainRecoveryNoWriterRetry {
			continue
		}
		if target.allowRerun && wfSt.LastRerun > 0 && now.Sub(kernel.MillisToTime(wfSt.LastRerun)) < mainRecoverySettle {
			workLeft = true
			continue
		}

		cur, err := cl.ActionRunNumber(ctx, f, repo, r.Index)
		if err != nil {
			if !errors.Is(err, ErrUnsupported) {
				workLeft = true
			}
			continue
		}
		if ciPending(cur.Status) {
			workLeft = true
			continue
		}
		if !kernel.SameSHA(cur.CommitSHA, r.CommitSHA) {
			workLeft = true
			continue
		}
		if strings.EqualFold(strings.TrimSpace(cur.Status), "success") {
			s.updateCIRunStatus(ctx, f.ID, repo, *cur)
			if latestGreen == nil || cur.Index > latestGreen.Index {
				cp := *cur
				latestGreen = &cp
			}
			delete(st.Workflows, wfKey)
			clearedThisPass[wfKey] = true
			stateDirty = true
			continue
		}
		if !isMainFailedOrCancelledStatus(cur.Status) {
			continue
		}
		if target.superseded && strings.EqualFold(strings.TrimSpace(cur.Status), "cancelled") {
			continue
		}

		cr, ready := s.classifyMainRedRun(ctx, cl, f, repo, branch, wfKey, branchHeadSHA, target.superseded, *cur, r.Created, loadBaseFaults)
		if !ready {
			workLeft = true
			continue
		}
		switch cr.verdict {
		case mainVerdictDeterministic:
			deterministicRuns = append(deterministicRuns, cr)
		case mainVerdictFlaky, mainVerdictCancelled:
			if target.allowRerun {
				rerunnableRuns = append(rerunnableRuns, cr)
			} else if !target.superseded {
				// Older path-filtered commit (not superseded by a newer run of
				// the same workflow): do not rerun old code (7010.7), but file
				// #ci-urgent and settle so it never drops silently (7124.3).
				cr.skipRerunWhy = "run is on an older commit than branch head, so automatic rerun was skipped"
				unrerunnableRuns = append(unrerunnableRuns, cr)
			}
		case mainVerdictRunnerFault:
			ciMainRecoveryTotal.WithLabelValues("skipped_runner_fault").Inc()
			workLeft = true
		case mainVerdictRunnerFaultHandled:
			// checkBaseFaults already filed a runner-fault task and stopped
			// retrying (baseFaultAsked; 7481.6): settle without holding
			// workLeft=true or treating the run as green.
			ciMainRecoveryTotal.WithLabelValues("skipped_runner_fault").Inc()
			wfSt.RedRun = 0
			wfSt.Settled = true
			wfSt.SettledRun = cur.Index
			wfSt.RunnerFaultAsked = true
			stateDirty = true
		case mainVerdictSuperseded:
			ciMainRecoveryTotal.WithLabelValues("skipped_superseded").Inc()
			workLeft = true
		case mainVerdictAdvisories:
			// Every non-advisories job passed, so this workflow no longer
			// keeps an earlier main-red task open (7010.6).
			ciMainRecoveryTotal.WithLabelValues("skipped_advisories").Inc()
			wfSt.RedRun = 0
			wfSt.Settled = true
			wfSt.SettledRun = cur.Index
			wfSt.RunnerFaultAsked = false
			clearedThisPass[wfKey] = true
			if latestGreen == nil || cur.Index > latestGreen.Index {
				cp := *cur
				latestGreen = &cp
			}
			stateDirty = true
		}
	}

	// Determine whether any workflow still remains red (7010.13).
	stillRed := false
	for _, tip := range tips {
		if isMainFailedOrCancelledStatus(tip.latest.Status) && !clearedThisPass[tip.wfKey] {
			stillRed = true
			break
		}
	}
	if !stillRed && len(deterministicRuns) == 0 && len(rerunnableRuns) == 0 && len(unrerunnableRuns) == 0 && !st.hasUnresolvedRed() {
		needResolve := st.IssueKey != "" || stateDirty || corrupt
		if latestGreen != nil && needResolve {
			res := s.resolveMainRedTask(ctx, f, repo, branch, latestGreen.CommitSHA, *latestGreen, &st, now)
			switch res {
			case mainResolveRetry:
				if stateDirty {
					if err := s.keepSetting(ctx, key, encodeMainRecoveryState(st)); err != nil {
						return true
					}
				}
				return true
			case mainResolveNoWriter:
				// Preserve st.IssueKey and the ResolveNoWriterAt timestamp set
				// by resolveMainRedTask so enabling an owner later resolves it (7010.10).
				if err := s.keepSetting(ctx, key, encodeMainRecoveryState(st)); err != nil {
					return true
				}
				return workLeft
			case mainResolveThrottled:
				// Throttle hit: do NOT overwrite ResolveNoWriterAt (7124.2).
				if stateDirty {
					if err := s.keepSetting(ctx, key, encodeMainRecoveryState(st)); err != nil {
						return true
					}
				}
				return workLeft
			case mainResolveNoted:
				// Non-transient done refusal fell back to untag+comment: keep
				// st.NotedResolveKey persisted so later passes do not spam
				// duplicate recovery comments (7124.5).
				st.ResolveNoWriterAt = 0
				if err := s.keepSetting(ctx, key, encodeMainRecoveryState(st)); err != nil {
					return true
				}
				return workLeft
			case mainResolveBlocked:
				// Both done and untag fallback failed non-transiently: preserve
				// tracking state without claiming resolution (7010.11).
				if stateDirty {
					if err := s.keepSetting(ctx, key, encodeMainRecoveryState(st)); err != nil {
						return true
					}
				}
				return workLeft
			case mainResolveDone:
				st.IssueKey = ""
				st.ResolveNoWriterAt = 0
				st.NotedResolveKey = ""
				if len(st.Workflows) == 0 {
					if had || stateDirty {
						if err := s.deleteSetting(ctx, key); err != nil {
							return true
						}
					}
				} else {
					if err := s.keepSetting(ctx, key, encodeMainRecoveryState(st)); err != nil {
						return true
					}
				}
			}
		} else if had && len(st.Workflows) == 0 && st.IssueKey == "" {
			if err := s.deleteSetting(ctx, key); err != nil {
				return true
			}
		} else if stateDirty {
			if err := s.keepSetting(ctx, key, encodeMainRecoveryState(st)); err != nil {
				return true
			}
		}
		return workLeft
	}

	var toRerun []mainClassifiedRun
	var exhausted []mainClassifiedRun
	for _, cr := range rerunnableRuns {
		wfSt := st.workflow(cr.wfKey)
		if wfSt.totalAttempts() < mainRecoveryMaxReruns {
			toRerun = append(toRerun, cr)
		} else {
			exhausted = append(exhausted, cr)
		}
	}

	rc, _ := s.Forges.(ForgeRunRetry)
	rerunErrWhy := ""
	if len(toRerun) > 0 {
		if rc == nil || f.token == "" {
			rerunErrWhy = "Waypoint can't ask this forge to re-run them."
			exhausted = append(exhausted, toRerun...)
			toRerun = nil
		} else {
			can, cerr := rc.CanRetryChecks(ctx, f)
			if cerr != nil {
				// Transient capability-check error (7010.3): wait for the next
				// pass rather than filing an urgent task and settling the SHA.
				s.log.WarnContext(ctx, "main recovery: check forge rerun capability", "repo", repo, "branch", branch, "err", cerr)
				workLeft = true
				toRerun = nil
			} else if !can {
				rerunErrWhy = "Waypoint can't re-run them itself: this Forgejo has no API for it (Forgejo 17 has; once it is upgraded, Waypoint re-runs such jobs by itself)."
				exhausted = append(exhausted, toRerun...)
				toRerun = nil
			}
		}
	}

	if len(toRerun) > 0 {
		// Preserve test evidence before rerunning each SHA so Forgejo's in-place
		// rerun does not erase the failing job's evidence logs.
		evSHAs := map[string]bool{}
		for _, cr := range toRerun {
			if !evSHAs[cr.run.CommitSHA] {
				evSHAs[cr.run.CommitSHA] = true
				s.keepFailedEvidence(ctx, f, repo, cr.run.CommitSHA)
			}
		}
		prev := st.clone()
		for _, cr := range toRerun {
			wfSt := st.workflow(cr.wfKey)
			wfSt.Reruns++
			wfSt.LastRerun = nowMS
		}
		if err := s.keepSetting(ctx, key, encodeMainRecoveryState(st)); err != nil {
			st = prev
			return true
		}
		stateDirty = false
		s.noteCIActive(f.ID, repo)
		for _, cr := range toRerun {
			wfSt := st.workflow(cr.wfKey)
			n, rerr := rc.RetryRun(ctx, f, repo, cr.run.ID)
			if rerr != nil || n == 0 {
				// Account failed/0-job retry separately so tasks never claim a
				// rerun ran when it failed or re-ran 0 jobs (6957.7).
				if wfSt.Reruns > 0 {
					wfSt.Reruns--
				}
				wfSt.RerunErrs++
				stateDirty = true
				ciMainRecoveryTotal.WithLabelValues("rerun_error").Inc()
				s.log.WarnContext(ctx, "main recovery: re-run default-branch push run", "repo", repo, "branch", branch, "run", cr.run.Index, "sha", kernel.ShortSHA(cr.run.CommitSHA), "reason", cr.reason, "jobs", n, "attempt", wfSt.totalAttempts(), "err", rerr)
				continue
			}
			ciMainRecoveryTotal.WithLabelValues("rerun").Inc()
			s.log.InfoContext(ctx, "main recovery: re-ran default-branch push run", "repo", repo, "branch", branch, "run", cr.run.Index, "sha", kernel.ShortSHA(cr.run.CommitSHA), "reason", cr.reason, "jobs", n, "attempt", wfSt.Reruns)
		}
		workLeft = true
	}

	reportRuns := slices.Concat(deterministicRuns, exhausted, unrerunnableRuns)
	if len(reportRuns) > 0 {
		outcome := s.fileOrUpdateMainRedTask(ctx, f, repo, branch, reportRuns, rerunErrWhy, &st)
		switch outcome {
		case mainTaskRetry:
			if stateDirty {
				if err := s.keepSetting(ctx, key, encodeMainRecoveryState(st)); err != nil {
					return true
				}
			}
			return true
		case mainTaskNoWriter:
			for _, cr := range reportRuns {
				wfSt := st.workflow(cr.wfKey)
				wfSt.NoWriterAt = nowMS
				wfSt.RedRun = cr.run.Index
			}
			stateDirty = true
		case mainTaskSettled:
			for _, cr := range reportRuns {
				wfSt := st.workflow(cr.wfKey)
				wfSt.Settled = true
				wfSt.SettledRun = cr.run.Index
				wfSt.NoWriterAt = 0
				wfSt.RedRun = cr.run.Index
			}
			stateDirty = true
		}
	}

	if stateDirty {
		if err := s.keepSetting(ctx, key, encodeMainRecoveryState(st)); err != nil {
			return true
		}
	}
	return workLeft
}

// baseFaultStatus reports whether checkBaseFaults (ci_base_fault.go) owns a
// runner-fault failure on cur: it inspects runs within baseFaultWindow (24h) on
// the branch's newest pushed commit, gives up (baseFaultOther) when time-limit
// reruns are exhausted or another non-fault job failed (6957.4, 7010.2), and
// marks baseFaultAsked once it filed a runner-fault task because the forge
// cannot retry (7481.6).
func baseFaultStatus(cur ActionRun, createdFallback time.Time, branch, branchHeadSHA string, now time.Time, loadBaseFaults func() map[string]baseFault) (owned, handled bool) {
	if bf, ok := loadBaseFaults()[branch]; ok && kernel.SameSHA(bf.sha, cur.CommitSHA) {
		switch bf.ended {
		case baseFaultAsked:
			return true, true
		case baseFaultOther:
			return false, false
		}
	}
	created := cur.Created
	if !validTime(created) {
		created = createdFallback
	}
	if !validTime(created) || now.Sub(created) >= baseFaultWindow {
		return false, false
	}
	if !kernel.SameSHA(cur.CommitSHA, branchHeadSHA) {
		return false, false
	}
	return true, false
}

func (s *Service) cachedDefaultBranch(ctx context.Context, forgeID int64, repo string) string {
	key := ciDefaultBranchKey + kernel.Itoa64(forgeID) + "|" + strings.ToLower(repo)
	if v, err := s.serverSetting(ctx, s.db.R, key); err == nil && strings.TrimSpace(v) != "" {
		return strings.TrimPrefix(strings.TrimSpace(v), "refs/heads/")
	}
	return ""
}

func (s *Service) hasMainRecoveryCandidates(ctx context.Context, forgeID int64, repo string, fresh map[int64]ActionRun) (bool, error) {
	since := s.now().Add(-mainRecoveryWindow)
	for _, r := range fresh {
		if r.Event == "push" && validTime(r.Created) && r.Created.After(since) && r.CommitSHA != "" {
			return true, nil
		}
	}
	var one int
	err := s.db.R.QueryRowContext(ctx, `SELECT 1 FROM ci_runs
		WHERE forge_id = ? AND repo = ? AND event = 'push' AND created_at >= ? LIMIT 1`,
		forgeID, repo, since.UnixMilli()).Scan(&one)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	prefix := fmt.Sprintf("%s%d|%s|", mainRecoveryKeyPrefix, forgeID, strings.ToLower(repo))
	err = s.db.R.QueryRowContext(ctx, `SELECT 1 FROM server_settings WHERE key >= ? AND key < ? LIMIT 1`,
		prefix, prefix+"\xff").Scan(&one)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	return false, nil
}

func (s *Service) mainRecoveryStateFor(ctx context.Context, key string) (st mainRecoveryState, had, corrupt bool, err error) {
	var v string
	err = s.db.R.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return mainRecoveryState{}, false, false, nil
	}
	if err != nil {
		return mainRecoveryState{}, false, false, err
	}
	if v != "" {
		if uerr := json.Unmarshal([]byte(v), &st); uerr != nil {
			s.log.WarnContext(ctx, "main recovery: corrupt stored state; resetting", "key", key, "err", uerr)
			return mainRecoveryState{}, true, true, nil
		}
	}
	return st, true, false, nil
}

func (s *Service) deleteSetting(ctx context.Context, key string) error {
	_, err := s.db.W.ExecContext(ctx, `DELETE FROM server_settings WHERE key = ?`, key)
	if err != nil {
		s.log.WarnContext(ctx, "main recovery: delete setting", "key", key, "err", err)
	}
	return err
}

func (s *Service) updateCIRunStatus(ctx context.Context, forgeID int64, repo string, cur ActionRun) {
	if _, err := s.db.W.ExecContext(ctx, `UPDATE ci_runs SET status = ?, started_at = coalesce(?, started_at), stopped_at = coalesce(?, stopped_at)
		WHERE forge_id = ? AND repo = ? AND number = ?`,
		cur.Status, msOrNil(cur.Started), msOrNil(cur.Stopped), forgeID, repo, cur.Index); err != nil {
		s.log.WarnContext(ctx, "main recovery: update ci_runs status", "repo", repo, "run", cur.Index, "err", err)
	}
}

func (s *Service) mainPushRuns(ctx context.Context, forgeID int64, repo, branch string, fresh map[int64]ActionRun) ([]ActionRun, error) {
	since := s.now().Add(-mainRecoveryWindow)
	byNum := map[int64]ActionRun{}
	rows, err := s.db.R.QueryContext(ctx, `SELECT number, workflow, ref, sha, status, created_at, event FROM ci_runs
		WHERE forge_id = ? AND repo = ? AND event = 'push' AND ref IN (?, ?) AND created_at >= ?`,
		forgeID, repo, branch, "refs/heads/"+branch, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r ActionRun
		var created int64
		if err := rows.Scan(&r.Index, &r.WorkflowID, &r.PrettyRef, &r.CommitSHA, &r.Status, &created, &r.Event); err != nil {
			rows.Close()
			return nil, err
		}
		r.Created = kernel.MillisToTime(created)
		byNum[r.Index] = r
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, r := range fresh {
		if r.Event == "push" && validTime(r.Created) && r.Created.After(since) && strings.TrimPrefix(r.PrettyRef, "refs/heads/") == branch {
			byNum[r.Index] = r
		}
	}
	out := make([]ActionRun, 0, len(byNum))
	for _, r := range byNum {
		r.PrettyRef = strings.TrimPrefix(r.PrettyRef, "refs/heads/")
		if r.PrettyRef == branch && r.CommitSHA != "" {
			out = append(out, r)
		}
	}
	return out, nil
}

func matchesNonClosingLogRule(l string) bool {
	for _, r := range logRules {
		if r.re.MatchString(l) {
			return !r.closing
		}
	}
	return false
}

// mainRecoveryLogExcerpt scrubs secrets before extracting and truncating the
// failing excerpt so truncation never splits a PEM block or leaves a partial
// token behind (7481.3), while preserving terminal failure lines on logs with
// more matched error lines than failingExcerpt's line cap (c13048).
func mainRecoveryLogExcerpt(log string, maxBytes int) string {
	redacted := redactCIExcerpt(log)
	ex := failingExcerpt(redacted, 60)
	raw := ex.Text
	if ex.Cut {
		lines := cleanLog(redacted)
		for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
			lines = lines[:len(lines)-1]
		}
		const (
			headKeep = 34
			tailKeep = 25
		)
		end := len(lines)
		if end > tailKeep {
			lastErr := -1
			for i := end - 1; i >= 0; i-- {
				if l := lines[i]; l != "" && matchesNonClosingLogRule(l) {
					lastErr = i
					break
				}
			}
			if lastErr >= 0 && end-1-lastErr > tailKeep/2 {
				end = min(end, lastErr+3)
			}
		}
		start := max(0, end-tailKeep)
		var tb strings.Builder
		if trimmed := strings.TrimRight(raw, "\n"); trimmed != "" {
			headLines := strings.Split(trimmed, "\n")
			if len(headLines) > headKeep {
				headLines = headLines[:headKeep]
			}
			for _, l := range headLines {
				tb.WriteString(l)
				tb.WriteByte('\n')
			}
			tb.WriteString("…\n")
		}
		for _, l := range lines[start:end] {
			tb.WriteString(cutLine(l))
			tb.WriteByte('\n')
		}
		raw = tb.String()
	}
	return strings.ToValidUTF8(excerptTailKeepLines(raw, maxBytes), "")
}

func buildMainFailedJob(run ActionRun, j ActionJob, tests []string, log string) mainFailedJob {
	fj := mainFailedJob{
		RunIndex: run.Index,
		RunURL:   run.HTMLURL,
		Workflow: run.WorkflowID,
		JobName:  j.Name,
		Status:   j.Status,
		Tests:    tests,
	}
	if strings.TrimSpace(log) != "" {
		fj.Excerpt = mainRecoveryLogExcerpt(log, mainRecoveryExcerptMax)
	}
	return fj
}

type mainTestRef struct {
	Name       string
	Package    string
	RequirePkg bool
}

// extractMainFailingTests collects every failing test reference from cleaned
// job log lines, preferring structured testevidence payloads (WP-704) when
// present and merging them with plain-log test/package parsing so both
// structured and plain logs (including Go subtests and non-Go suites) are
// covered without cross-package false positives (7010.12, 7124.8, 7200.2).
func extractMainFailingTests(cleaned []string) (names []string, refs []mainTestRef) {
	evPkgs := map[string][]string{}
	var evFailed []testevidence.Test
	if ev, err := testevidence.Decode(cleaned); err == nil && ev != nil {
		for _, t := range ev.Tests {
			if t.Outcome != testevidence.Fail {
				continue
			}
			tn := strings.TrimSpace(t.Name)
			if tn == "" {
				continue
			}
			evFailed = append(evFailed, testevidence.Test{Package: t.Package, Name: tn, Outcome: t.Outcome})
			if t.Package != "" && !slices.Contains(evPkgs[tn], t.Package) {
				evPkgs[tn] = append(evPkgs[tn], t.Package)
			}
		}
	}

	tests := failingTests(cleaned)
	testPkgs, goTests := failingGoTestPackages(cleaned)

	seenRef := map[mainTestRef]bool{}
	addRef := func(r mainTestRef) {
		if r.Name == "" || seenRef[r] {
			return
		}
		seenRef[r] = true
		refs = append(refs, r)
		if !slices.Contains(names, r.Name) {
			names = append(names, r.Name)
		}
	}

	for _, tn := range tests {
		if goTests[tn] {
			pkgs := testPkgs[tn]
			if len(pkgs) == 0 {
				pkgs = []string{""}
			}
			for _, pkg := range pkgs {
				if pkg == "" && len(evPkgs[tn]) > 0 {
					for _, ep := range evPkgs[tn] {
						addRef(mainTestRef{Name: tn, Package: ep, RequirePkg: true})
					}
					continue
				}
				addRef(mainTestRef{Name: tn, Package: pkg, RequirePkg: true})
			}
			continue
		}
		if len(evPkgs[tn]) > 0 {
			for _, ep := range evPkgs[tn] {
				addRef(mainTestRef{Name: tn, Package: ep, RequirePkg: true})
			}
		} else {
			addRef(mainTestRef{Name: tn, Package: "", RequirePkg: false})
		}
	}

	for _, t := range evFailed {
		addRef(mainTestRef{Name: t.Name, Package: t.Package, RequirePkg: t.Package != ""})
	}
	return names, refs
}

type mainJobKind int

const (
	mainJobDeterministic mainJobKind = iota
	mainJobFlaky
	mainJobCancelledClean
	mainJobCancelledUnverified
	mainJobRunnerFault
	mainJobAdvisories
	mainJobDerived
)

type mainJobFact struct {
	kind         mainJobKind
	job          mainFailedJob
	isDeploy     bool
	flakeSources []string
}

type mainRunPolicyInput struct {
	wfKey            string
	run              ActionRun
	superseded       bool
	baseFaultOwned   bool
	baseFaultHandled bool
	jobs             []mainJobFact
}

// classifyMainJob inspects one failed or cancelled job's log and test history
// and returns its isolated per-job fact without applying run-level policy.
// ready is false on transient read errors or while the forge is still settling
// the job's log.
func (s *Service) classifyMainJob(
	ctx context.Context,
	cl ForgeActionLogs,
	f *Forge,
	repo string,
	cur ActionRun,
	j ActionJob,
	settling bool,
	skipFlakeLookup bool,
) (mainJobFact, bool) {
	if j.Name == advisoriesJob {
		return mainJobFact{kind: mainJobAdvisories}, true
	}
	cancelled := strings.EqualFold(strings.TrimSpace(j.Status), "cancelled")
	isDeploy := isDeployOrReleaseJob(j.Name)

	log, err := cl.ActionJobLog(ctx, f, repo, j.ID)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			s.log.WarnContext(ctx, "main recovery: read job log", "repo", repo, "run", cur.Index, "job", j.Name, "err", err)
			return mainJobFact{}, false
		}
		if settling && (!cancelled || j.TaskID != 0) {
			return mainJobFact{}, false
		}
		// Past settle: never block forever on a 404 log (6957.5); cancelled
		// jobs with TaskID==0 never started on a runner, while failed jobs or
		// executed cancelled jobs (TaskID!=0) are unverified (6957.10).
		if cancelled && j.TaskID == 0 {
			return mainJobFact{kind: mainJobCancelledClean, job: buildMainFailedJob(cur, j, nil, ""), isDeploy: isDeploy}, true
		}
		fj := buildMainFailedJob(cur, j, nil, "")
		fj.Excerpt = "(job log unavailable)"
		if cancelled {
			return mainJobFact{kind: mainJobCancelledUnverified, job: fj, isDeploy: isDeploy}, true
		}
		return mainJobFact{kind: mainJobDeterministic, job: fj, isDeploy: isDeploy}, true
	}
	if strings.TrimSpace(log) == "" {
		if settling && (!cancelled || j.TaskID != 0) {
			return mainJobFact{}, false
		}
		if cancelled && j.TaskID == 0 {
			return mainJobFact{kind: mainJobCancelledClean, job: buildMainFailedJob(cur, j, nil, ""), isDeploy: isDeploy}, true
		}
		fj := buildMainFailedJob(cur, j, nil, "")
		fj.Excerpt = "(empty job log)"
		if cancelled {
			return mainJobFact{kind: mainJobCancelledUnverified, job: fj, isDeploy: isDeploy}, true
		}
		return mainJobFact{kind: mainJobDeterministic, job: fj, isDeploy: isDeploy}, true
	}
	if logRunnerFault(log) != nil {
		return mainJobFact{kind: mainJobRunnerFault, job: buildMainFailedJob(cur, j, nil, log), isDeploy: isDeploy}, true
	}
	if derivedFailure(log) {
		return mainJobFact{kind: mainJobDerived}, true
	}
	if cancelled && !stepFailedLog(log) {
		return mainJobFact{kind: mainJobCancelledClean, job: buildMainFailedJob(cur, j, nil, log), isDeploy: isDeploy}, true
	}

	cleaned := cleanLog(log)
	tests, refs := extractMainFailingTests(cleaned)
	fj := buildMainFailedJob(cur, j, tests, log)
	if !skipFlakeLookup && !isDeploy && len(refs) > 0 {
		allKnown := true
		var jobSources []string
		for _, ref := range refs {
			src, known, kerr := s.isKnownFlakyTest(ctx, f.ID, repo, ref.Package, ref.RequirePkg, ref.Name)
			if kerr != nil {
				if kernel.ReadFault(kerr) {
					s.log.WarnContext(ctx, "main recovery: check flaky test history", "repo", repo, "test", ref.Name, "err", kerr)
				}
				return mainJobFact{}, false
			}
			if !known {
				allKnown = false
				break
			}
			if src != "" && !slices.Contains(jobSources, src) {
				jobSources = append(jobSources, src)
			}
		}
		if allKnown {
			return mainJobFact{kind: mainJobFlaky, job: fj, isDeploy: isDeploy, flakeSources: jobSources}, true
		}
	}
	return mainJobFact{kind: mainJobDeterministic, job: fj, isDeploy: isDeploy}, true
}

// decideMainRunVerdict applies pure run-level classification policy to a run's
// extracted per-job facts. Separating policy from per-job log inspection keeps
// cross-job precedence (deterministic > superseded > owned runner fault >
// flaky > cancelled > advisories) explicit and free of order-dependent fixups.
func decideMainRunVerdict(in mainRunPolicyInput) mainClassifiedRun {
	cr := mainClassifiedRun{wfKey: in.wfKey, run: in.run}
	workflowIsDeploy := isDeployOrReleaseJob(in.run.WorkflowID)

	var (
		deterministic       []mainFailedJob
		flaky               []mainFailedJob
		cancelledClean      []mainFailedJob
		cancelledUnverified []mainFailedJob
		flakeSources        []string
		flakyHasDeploy      bool
		cancelledHasDeploy  bool
		ownedRunnerFaults   int
		sawAdvisories       bool
	)

	for _, jf := range in.jobs {
		switch jf.kind {
		case mainJobDeterministic:
			deterministic = append(deterministic, jf.job)
		case mainJobFlaky:
			flaky = append(flaky, jf.job)
			if jf.isDeploy {
				flakyHasDeploy = true
			}
			for _, src := range jf.flakeSources {
				if !slices.Contains(flakeSources, src) {
					flakeSources = append(flakeSources, src)
				}
			}
		case mainJobCancelledClean:
			cancelledClean = append(cancelledClean, jf.job)
			if jf.isDeploy {
				cancelledHasDeploy = true
			}
		case mainJobCancelledUnverified:
			cancelledUnverified = append(cancelledUnverified, jf.job)
		case mainJobRunnerFault:
			if in.superseded || in.baseFaultOwned || in.baseFaultHandled {
				ownedRunnerFaults++
			} else {
				deterministic = append(deterministic, jf.job)
			}
		case mainJobAdvisories:
			sawAdvisories = true
		case mainJobDerived:
			// Aggregate job reflecting sibling failures; ignore.
		}
	}

	// Unverified cancelled jobs (TaskID != 0 with missing/empty log) are never
	// auto-rerun: unless superseded or collateral of an owned runner fault,
	// treat them as deterministic so they are filed for inspection (6957.10).
	if len(cancelledUnverified) > 0 && !in.superseded && ownedRunnerFaults == 0 {
		deterministic = append(deterministic, cancelledUnverified...)
	}

	switch {
	case len(deterministic) > 0:
		cr.verdict = mainVerdictDeterministic
		cr.reason = "deterministic failure"
		cr.jobs = append(deterministic, flaky...)
	case in.superseded:
		// Newer push is already running on this workflow; do not file or rerun
		// transient runner faults, flakes, or collateral cancellations (7010.1, 7124.4, 7200.1).
		cr.verdict = mainVerdictSuperseded
		cr.reason = "superseded by newer push"
	case ownedRunnerFaults > 0:
		// checkBaseFaults owns retrying this runner fault (or already filed a
		// runner-fault task via baseFaultAsked); any collateral-cancelled
		// sibling jobs (including deploy/release) do not override it (7200.1, 7481.6).
		if in.baseFaultHandled {
			cr.verdict = mainVerdictRunnerFaultHandled
			cr.reason = "runner fault already reported"
		} else {
			cr.verdict = mainVerdictRunnerFault
			cr.reason = "runner fault"
		}
	case len(flaky) > 0:
		// Never auto-rerun flaky jobs inside a deploy/release workflow or job
		// (6957.2, 7010.9). Collateral-cancelled downstream jobs (e.g. a deploy
		// job skipped/cancelled because a test job failed flakily) do not block
		// rerunning a non-deploy workflow.
		if workflowIsDeploy || flakyHasDeploy {
			cr.verdict = mainVerdictDeterministic
			cr.reason = "flaky test in deploy/release workflow (not auto-rerun)"
			cr.jobs = flaky
			return cr
		}
		cr.verdict = mainVerdictFlaky
		cr.flakeSources = flakeSources
		var names []string
		for _, fj := range flaky {
			for _, tn := range fj.Tests {
				if !slices.Contains(names, tn) {
					names = append(names, tn)
				}
			}
		}
		cr.reason = "known flaky test(s): " + joinAnd(names)
		cr.jobs = flaky
	case len(cancelledClean) > 0 || strings.EqualFold(strings.TrimSpace(in.run.Status), "cancelled"):
		// Never auto-rerun a cancelled deploy/release job or workflow (6957.2).
		if workflowIsDeploy || cancelledHasDeploy {
			cr.verdict = mainVerdictDeterministic
			cr.reason = "cancelled deploy/release workflow (not auto-rerun)"
		} else {
			cr.verdict = mainVerdictCancelled
			cr.reason = "cancelled"
		}
		if len(cancelledClean) > 0 {
			cr.jobs = cancelledClean
		} else {
			cr.jobs = []mainFailedJob{{RunIndex: in.run.Index, RunURL: in.run.HTMLURL, Workflow: in.run.WorkflowID, JobName: in.run.WorkflowID, Status: in.run.Status}}
		}
	case sawAdvisories:
		cr.verdict = mainVerdictAdvisories
		cr.reason = "advisories only"
	default:
		cr.verdict = mainVerdictDeterministic
		cr.reason = "failed"
		cr.jobs = []mainFailedJob{{RunIndex: in.run.Index, RunURL: in.run.HTMLURL, Workflow: in.run.WorkflowID, JobName: in.run.WorkflowID, Status: in.run.Status}}
	}
	return cr
}

// classifyMainRedRun reads a red default-branch push run's jobs and logs and
// classifies why it failed. ready is false when a transient read error occurred
// or the forge has not yet finished populating jobs/logs.
func (s *Service) classifyMainRedRun(
	ctx context.Context,
	cl ForgeActionLogs,
	f *Forge,
	repo, branch, wfKey, branchHeadSHA string,
	superseded bool,
	cur ActionRun,
	createdFallback time.Time,
	loadBaseFaults func() map[string]baseFault,
) (cr mainClassifiedRun, ready bool) {
	jobs, err := cl.ActionJobs(ctx, f, repo, cur.ID)
	if err != nil {
		s.log.WarnContext(ctx, "main recovery: list run jobs", "repo", repo, "run", cur.Index, "err", err)
		return mainClassifiedRun{}, false
	}
	now := s.now()
	stopped := cur.Stopped
	if !validTime(stopped) {
		stopped = createdFallback
	}
	settling := validTime(stopped) && now.Sub(stopped) < mainRecoveryJobSettle
	if len(jobs) == 0 && settling {
		return mainClassifiedRun{}, false
	}

	skipFlakeLookup := isDeployOrReleaseJob(cur.WorkflowID)
	facts := make([]mainJobFact, 0, len(jobs))
	hasRunnerFault := false
	for _, j := range jobs {
		if !isMainFailedJob(j) {
			continue
		}
		fact, ok := s.classifyMainJob(ctx, cl, f, repo, cur, j, settling, skipFlakeLookup)
		if !ok {
			return mainClassifiedRun{}, false
		}
		if fact.kind == mainJobRunnerFault {
			hasRunnerFault = true
		}
		facts = append(facts, fact)
	}

	var baseFaultOwned, baseFaultHandled bool
	if hasRunnerFault && !superseded {
		baseFaultOwned, baseFaultHandled = baseFaultStatus(cur, createdFallback, branch, branchHeadSHA, now, loadBaseFaults)
	}
	return decideMainRunVerdict(mainRunPolicyInput{
		wfKey:            wfKey,
		run:              cur,
		superseded:       superseded,
		baseFaultOwned:   baseFaultOwned,
		baseFaultHandled: baseFaultHandled,
		jobs:             facts,
	}), true
}

// isKnownFlakyTest reports whether testName (exact match — never parent-only
// fallback for a subtest, 6957.11; package-scoped when pkg is known, 7010.12)
// is a known flaky test for (forgeID, repo), either from stored ci_test_runs
// evidence (passed and failed on the same commit and tier within
// mainRecoveryFlakeWindow) or from the title of an open Waypoint-filed
// "Flaky in CI:" issue or human-filed/reviewed #flaky issue (never issue
// descriptions and never unreviewed agent guesses; 6957.12, 6957.20).
func (s *Service) isKnownFlakyTest(ctx context.Context, forgeID int64, repo, pkg string, requirePkg bool, testName string) (source string, known bool, err error) {
	testName = strings.TrimSpace(testName)
	if testName == "" {
		return "", false, nil
	}

	since := s.now().Add(-mainRecoveryFlakeWindow).UnixMilli()
	var one int
	if pkg != "" {
		err = s.db.R.QueryRowContext(ctx, `SELECT 1
			FROM ci_tests t
			JOIN ci_test_runs r ON r.test_id = t.id
			WHERE t.forge_id = ? AND t.repo = ? AND t.package = ? AND t.name = ? AND r.at >= ?
			GROUP BY r.test_id, r.sha, r.tier
			HAVING sum(r.outcome = 'pass') > 0 AND sum(r.outcome = 'fail') > 0
			LIMIT 1`, forgeID, repo, pkg, testName, since).Scan(&one)
	} else if !requirePkg {
		err = s.db.R.QueryRowContext(ctx, `SELECT 1
			FROM ci_tests t
			JOIN ci_test_runs r ON r.test_id = t.id
			WHERE t.forge_id = ? AND t.repo = ? AND t.name = ? AND r.at >= ?
			GROUP BY r.test_id, r.sha, r.tier
			HAVING sum(r.outcome = 'pass') > 0 AND sum(r.outcome = 'fail') > 0
			LIMIT 1`, forgeID, repo, testName, since).Scan(&one)
	} else {
		// Go test failure with no parsed closing FAIL\t<pkg> line: skip
		// package-less ci_tests match to avoid cross-package false positives (7124.8).
		err = sql.ErrNoRows
	}
	if err == nil {
		return "stored test evidence", true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}

	projectID, err := s.attachedProject(ctx, s.db.R, forgeID, repo)
	if err != nil {
		return "", false, err
	}
	if projectID == 0 {
		return "", false, nil
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT p.key || '-' || i.number, i.title
		FROM issues i
		JOIN projects p ON p.id = i.project_id
		JOIN statuses st ON st.id = i.status_id
		WHERE i.project_id = ? AND st.category NOT IN ('done', 'canceled')
		  AND (
			(i.title LIKE 'Flaky in CI:%' AND i.reporter_agent = 'waypoint')
			OR (
				(i.text_agent = '' OR i.reviewed_at IS NOT NULL)
				AND EXISTS (
					SELECT 1 FROM issue_labels il JOIN labels l ON l.id = il.label_id
					WHERE il.issue_id = i.id AND l.name = 'flaky' COLLATE NOCASE
				)
			)
		  )
		ORDER BY i.id DESC LIMIT 200`, projectID)
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	for rows.Next() {
		var issueKey, title string
		if err := rows.Scan(&issueKey, &title); err != nil {
			return "", false, err
		}
		if containsTestToken(title, testName) {
			return "open flaky issue " + issueKey, true, nil
		}
	}
	return "", false, rows.Err()
}

type mainTaskOutcome int

const (
	mainTaskSettled mainTaskOutcome = iota
	mainTaskNoWriter
	mainTaskRetry
)

type mainResolveOutcome int

const (
	mainResolveDone mainResolveOutcome = iota
	mainResolveRetry
	mainResolveNoWriter
	mainResolveThrottled
	mainResolveNoted
	mainResolveBlocked
)

func (s *Service) mainRecoveryWriter(ctx context.Context, forgeID int64, repo, branch, sha string) (writer *Actor, projectID int64, retry bool) {
	pid, err := s.attachedProject(ctx, s.db.R, forgeID, repo)
	if err != nil {
		if kernel.ReadFault(err) {
			s.log.WarnContext(ctx, "main recovery: read attached project", "repo", repo, "err", err)
			return nil, 0, true
		}
		return nil, 0, false
	}
	if pid == 0 {
		s.log.WarnContext(ctx, "main recovery: repo has no attached project; cannot file task", "repo", repo, "branch", branch)
		return nil, 0, false
	}
	ownerID := s.baseFaultOwner(ctx, forgeID, repo, branch, sha)
	if ownerID == 0 {
		if _, rerr := s.repoProjectOwnerRead(ctx, forgeID, repo); kernel.ReadFault(rerr) {
			return nil, 0, true
		}
		s.log.WarnContext(ctx, "main recovery: no enabled project owner to file or update task", "repo", repo, "branch", branch)
		return nil, 0, false
	}
	owner, err := s.userByID(ctx, s.db.R, ownerID)
	if err != nil {
		s.log.WarnContext(ctx, "main recovery: read owner", "repo", repo, "branch", branch, "err", err)
		return nil, 0, true
	}
	if owner.Disabled {
		s.log.WarnContext(ctx, "main recovery: project owner is disabled", "repo", repo, "branch", branch)
		return nil, 0, false
	}
	a := &Actor{User: owner}
	a.TextAgent = "waypoint"
	return a, pid, false
}

// openMainRedTask finds the open Waypoint-filed main-red task for projectID:
// preferredKey or an open issue with the canonical title, always requiring
// i.reporter_agent = 'waypoint' so human-filed tasks are never hijacked or
// auto-closed even via a stale/edited server_settings value (6957.13, 7010.20).
func (s *Service) openMainRedTask(ctx context.Context, projectID int64, preferredKey, title string) (string, error) {
	if preferredKey != "" {
		var key string
		err := s.db.R.QueryRowContext(ctx, `SELECT p.key || '-' || i.number
			FROM issues i JOIN projects p ON p.id = i.project_id JOIN statuses st ON st.id = i.status_id
			WHERE i.project_id = ? AND p.key || '-' || i.number = ? AND i.reporter_agent = 'waypoint' AND st.category NOT IN ('done','canceled')
			LIMIT 1`, projectID, preferredKey).Scan(&key)
		if err == nil {
			return key, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	var key string
	err := s.db.R.QueryRowContext(ctx, `SELECT p.key || '-' || i.number
		FROM issues i JOIN projects p ON p.id = i.project_id JOIN statuses st ON st.id = i.status_id
		WHERE i.project_id = ? AND i.title = ? AND i.reporter_agent = 'waypoint' AND st.category NOT IN ('done','canceled')
		ORDER BY i.id DESC LIMIT 1`, projectID, title).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return key, err
}

// fileOrUpdateMainRedTask files a new deduplicated #ci-urgent bug task (or
// comments on the existing open one) when default-branch push runs fail
// deterministically or stay red after bounded reruns.
func (s *Service) fileOrUpdateMainRedTask(ctx context.Context, f *Forge, repo, branch string, runs []mainClassifiedRun, rerunErrWhy string, st *mainRecoveryState) mainTaskOutcome {
	var pending []mainClassifiedRun
	for _, cr := range runs {
		wfSt := st.workflow(cr.wfKey)
		if st.IssueKey != "" && kernel.SameSHA(wfSt.NotedSHA, cr.run.CommitSHA) && cr.run.Index <= wfSt.NotedRun {
			continue
		}
		pending = append(pending, cr)
	}
	if len(pending) == 0 {
		return mainTaskSettled
	}
	sha := pending[0].run.CommitSHA
	writer, projectID, retry := s.mainRecoveryWriter(ctx, f.ID, repo, branch, sha)
	if retry {
		return mainTaskRetry
	}
	if writer == nil || projectID == 0 {
		return mainTaskNoWriter
	}
	title := mainRedTaskTitle(repo, branch)
	openKey, err := s.openMainRedTask(ctx, projectID, st.IssueKey, title)
	if err != nil {
		s.log.WarnContext(ctx, "main recovery: look up open main-red task", "repo", repo, "branch", branch, "err", err)
		return mainTaskRetry
	}
	details := formatMainRedDetails(repo, branch, pending, st.Workflows, rerunErrWhy, s.now())
	if openKey != "" {
		st.IssueKey = openKey
		st.ResolveNoWriterAt = 0
		st.NotedResolveKey = ""
		commentBody := "Default-branch CI failure update.\n\n" + details
		var err error
		if !s.taskUrgent(ctx, SystemActor(), openKey) {
			// Restore ci-urgent and post the update atomically so a label write
			// failure never settles the workflow without ci-urgent (c13049).
			_, err = s.UpdateIssue(ctx, writer, openKey, IssuePatch{AddLabels: []string{CIUrgentLabel}, Comment: commentBody})
		} else {
			_, err = s.AddComment(ctx, writer, openKey, commentBody)
		}
		if err != nil {
			s.log.WarnContext(ctx, "main recovery: update open main-red task", "task", openKey, "err", err)
			if errors.Is(err, ErrNotFound) {
				st.IssueKey = ""
				return mainTaskRetry
			}
			if isNonTransientIssueErr(err) {
				return mainTaskNoWriter
			}
			return mainTaskRetry
		}
		for _, cr := range pending {
			wfSt := st.workflow(cr.wfKey)
			wfSt.NotedSHA = cr.run.CommitSHA
			wfSt.NotedRun = cr.run.Index
		}
		ciMainRecoveryTotal.WithLabelValues("task_updated").Inc()
		s.log.InfoContext(ctx, "main recovery: updated open main-red task", "repo", repo, "branch", branch, "sha", kernel.ShortSHA(sha), "task", openKey)
		return mainTaskSettled
	}

	desc := fmt.Sprintf("Default-branch push CI is red on %s (%s) and requires a fix so releases/deploys and the merge queue are not blocked.\n\n%s\n"+
		"While this task is open, Waypoint updates it with newer red pushes on %s and resolves it automatically once all failing workflows on %s succeed.\n",
		faultCode(repo), faultCode(branch), details, faultCode(branch), faultCode(branch))
	made, err := s.CreateIssue(ctx, writer, IssueInput{
		Project:     kernel.Itoa64(projectID),
		Type:        "bug",
		Agent:       "claude",
		Priority:    "urgent",
		Labels:      []string{"ci", CIUrgentLabel},
		Title:       title,
		Description: desc,
	})
	if err != nil {
		s.log.WarnContext(ctx, "main recovery: file main-red task", "repo", repo, "branch", branch, "err", err)
		if isNonTransientIssueErr(err) {
			return mainTaskNoWriter
		}
		return mainTaskRetry
	}
	st.IssueKey = made.Key
	st.ResolveNoWriterAt = 0
	st.NotedResolveKey = ""
	for _, cr := range pending {
		wfSt := st.workflow(cr.wfKey)
		wfSt.NotedSHA = cr.run.CommitSHA
		wfSt.NotedRun = cr.run.Index
	}
	ciMainRecoveryTotal.WithLabelValues("task_filed").Inc()
	s.log.InfoContext(ctx, "main recovery: filed #ci-urgent main-red task", "repo", repo, "branch", branch, "sha", kernel.ShortSHA(sha), "task", made.Key)
	return mainTaskSettled
}

func formatMainRedDetails(repo, branch string, runs []mainClassifiedRun, workflows map[string]*mainWorkflowState, rerunErrWhy string, now time.Time) string {
	var b strings.Builder
	var runRefs []string
	firstRun := int64(0)
	firstSHA := ""
	runRefsLen := 0
	for i, cr := range runs {
		if firstRun == 0 {
			firstRun = cr.run.Index
			firstSHA = cr.run.CommitSHA
		}
		ref := fmt.Sprintf("#%d", cr.run.Index)
		if cr.run.WorkflowID != "" {
			ref += " (" + faultCode(cr.run.WorkflowID) + ")"
		}
		if cr.run.CommitSHA != "" && !kernel.SameSHA(cr.run.CommitSHA, firstSHA) {
			ref += " @" + faultCode(kernel.ShortSHA(cr.run.CommitSHA))
		}
		if cr.run.HTMLURL != "" {
			ref += " " + faultCode(cr.run.HTMLURL)
		}
		sep := 0
		if len(runRefs) > 0 {
			sep = 2
		}
		if len(runRefs) > 0 && runRefsLen+sep+len(ref) > mainRecoveryRunRefsMax {
			omittedRuns := len(runs) - i
			runRefs = append(runRefs, fmt.Sprintf("… (+%d more run%s)", omittedRuns, kernel.PluralS(omittedRuns)))
			break
		}
		if len(runRefs) == 0 && len(ref) > mainRecoveryRunRefsMax {
			ref = kernel.TruncateBytes(ref, mainRecoveryRunRefsMax-len("…")) + "…"
		}
		runRefs = append(runRefs, ref)
		runRefsLen += sep + len(ref)
	}
	fmt.Fprintf(&b, "Observed on %s %s at %s (%s) in run %s.\n",
		faultCode(repo), faultCode(branch), faultCode(kernel.ShortSHA(firstSHA)), now.UTC().Format("2006-01-02 15:04 UTC"), strings.Join(runRefs, ", "))

	var rerunNotes []string
	for _, cr := range runs {
		wfSt := workflows[cr.wfKey]
		done, errs := 0, 0
		if wfSt != nil {
			done, errs = wfSt.Reruns, wfSt.RerunErrs
		}
		srcNote := ""
		if len(cr.flakeSources) > 0 {
			srcNote = "; classified via " + strings.Join(cr.flakeSources, ", ")
		}
		switch {
		case done > 0 && errs > 0:
			rerunNotes = append(rerunNotes, fmt.Sprintf("run #%d (%s%s) remained red after %d bounded automatic rerun%s (%d retry attempt%s failed or re-ran 0 jobs)",
				cr.run.Index, cr.reason, srcNote, done, kernel.PluralS(done), errs, kernel.PluralS(errs)))
		case done > 0:
			rerunNotes = append(rerunNotes, fmt.Sprintf("run #%d (%s%s) remained red after %d bounded automatic rerun%s",
				cr.run.Index, cr.reason, srcNote, done, kernel.PluralS(done)))
		case errs > 0:
			rerunNotes = append(rerunNotes, fmt.Sprintf("run #%d (%s%s) automatic rerun failed or re-ran 0 jobs after %d attempt%s",
				cr.run.Index, cr.reason, srcNote, errs, kernel.PluralS(errs)))
		case (cr.verdict == mainVerdictFlaky || cr.verdict == mainVerdictCancelled) && cr.skipRerunWhy != "":
			rerunNotes = append(rerunNotes, fmt.Sprintf("run #%d (%s%s): %s", cr.run.Index, cr.reason, srcNote, cr.skipRerunWhy))
		case (cr.verdict == mainVerdictFlaky || cr.verdict == mainVerdictCancelled) && rerunErrWhy != "":
			rerunNotes = append(rerunNotes, fmt.Sprintf("run #%d (%s%s) could not be rerun automatically (%s)", cr.run.Index, cr.reason, srcNote, rerunErrWhy))
		}
	}
	if len(rerunNotes) > 0 {
		notes := strings.Join(rerunNotes, "; ")
		if len(notes) > mainRecoveryNotesMax {
			notes = kernel.TruncateBytes(notes, mainRecoveryNotesMax-len("…")) + "…"
		}
		fmt.Fprintf(&b, "\nAutomatic recovery: %s.\n", notes)
	}

	var allJobs []mainFailedJob
	for _, cr := range runs {
		allJobs = append(allJobs, cr.jobs...)
	}
	footer := ""
	if firstRun > 0 {
		footer = fmt.Sprintf("\nInspect full logs with `wp ci log --repo %s --run %d`.\n", ShellWord(repo), firstRun)
	}
	// Reserve headroom for omission note + footer so total output never exceeds
	// mainRecoveryDetailsMax (safely under maxCommentLen and maxDescriptionLen; 6957.21, c13050).
	const reserve = 256
	maxPreamble := max(0, mainRecoveryDetailsMax-len(footer)-reserve-1024)
	if b.Len() > maxPreamble {
		trimmed := kernel.TruncateBytes(b.String(), max(0, maxPreamble-len("…\n")))
		b.Reset()
		b.WriteString(trimmed)
		b.WriteString("…\n")
	}
	omitted := 0
	for i, j := range allJobs {
		var jb strings.Builder
		fmt.Fprintf(&jb, "\n**%s** (run #%d, status %s)", faultCode(j.JobName), j.RunIndex, faultCode(j.Status))
		if len(j.Tests) > 0 {
			var safeTests []string
			for _, t := range j.Tests {
				safeTests = append(safeTests, faultCode(t))
			}
			fmt.Fprintf(&jb, ": %s", joinAnd(safeTests))
		}
		jb.WriteString("\n")
		if j.Excerpt != "" {
			fmt.Fprintf(&jb, "\n````text\n%s\n````\n", strings.ReplaceAll(j.Excerpt, "````", "'''"))
		}
		entry := jb.String()
		if b.Len()+len(entry)+len(footer)+reserve > mainRecoveryDetailsMax {
			if i == 0 {
				// Always include at least the first job, truncated if needed.
				room := max(0, mainRecoveryDetailsMax-b.Len()-len(footer)-reserve)
				truncated := kernel.TruncateBytes(entry, room)
				b.WriteString(truncated)
				if strings.Count(truncated, "````")%2 == 1 {
					b.WriteString("\n````\n")
				}
				omitted = len(allJobs) - 1
			} else {
				omitted = len(allJobs) - i
			}
			break
		}
		b.WriteString(entry)
	}
	if omitted > 0 {
		fmt.Fprintf(&b, "\n… (%d more failed job%s omitted)\n", omitted, kernel.PluralS(omitted))
	}
	b.WriteString(footer)
	return b.String()
}

// resolveMainRedTask auto-resolves an open Waypoint-filed main-red task once
// every failing workflow on the default branch succeeds.
func (s *Service) resolveMainRedTask(ctx context.Context, f *Forge, repo, branch, sha string, greenRun ActionRun, st *mainRecoveryState, now time.Time) mainResolveOutcome {
	projectID, err := s.attachedProject(ctx, s.db.R, f.ID, repo)
	if err != nil {
		if kernel.ReadFault(err) {
			s.log.WarnContext(ctx, "main recovery: read attached project for resolve", "repo", repo, "err", err)
			return mainResolveRetry
		}
		return mainResolveNoWriter
	}
	if projectID == 0 {
		if st.IssueKey != "" {
			if st.ResolveNoWriterAt > 0 && now.Sub(kernel.MillisToTime(st.ResolveNoWriterAt)) < mainRecoveryNoWriterRetry {
				return mainResolveThrottled
			}
			st.ResolveNoWriterAt = now.UnixMilli()
			return mainResolveNoWriter
		}
		return mainResolveDone
	}
	openKey, err := s.openMainRedTask(ctx, projectID, st.IssueKey, mainRedTaskTitle(repo, branch))
	if err != nil {
		s.log.WarnContext(ctx, "main recovery: look up open task to resolve", "repo", repo, "branch", branch, "err", err)
		return mainResolveRetry
	}
	if openKey == "" {
		return mainResolveDone
	}
	if st.NotedResolveKey != "" && st.NotedResolveKey == openKey {
		// Recovery already noted on this still-open issue after a non-transient
		// done refusal: do not spam duplicate comments on later passes (7124.5).
		st.IssueKey = openKey
		return mainResolveNoted
	}
	if st.ResolveNoWriterAt > 0 && now.Sub(kernel.MillisToTime(st.ResolveNoWriterAt)) < mainRecoveryNoWriterRetry {
		return mainResolveThrottled
	}
	writer, _, retry := s.mainRecoveryWriter(ctx, f.ID, repo, branch, sha)
	if retry {
		return mainResolveRetry
	}
	if writer == nil {
		st.IssueKey = openKey
		st.ResolveNoWriterAt = now.UnixMilli()
		return mainResolveNoWriter
	}
	var note string
	if strings.EqualFold(strings.TrimSpace(greenRun.Status), "success") {
		note = fmt.Sprintf("Resolved automatically: %s %s push run #%d at %s succeeded", faultCode(repo), faultCode(branch), greenRun.Index, faultCode(kernel.ShortSHA(sha)))
	} else {
		note = fmt.Sprintf("Resolved automatically: %s %s push run #%d at %s passed all non-advisories jobs (only %s failed)", faultCode(repo), faultCode(branch), greenRun.Index, faultCode(kernel.ShortSHA(sha)), faultCode(advisoriesJob))
	}
	if greenRun.HTMLURL != "" {
		note += " (" + faultCode(greenRun.HTMLURL) + ")"
	}
	note += "."
	done := "done"
	if _, err := s.UpdateIssue(ctx, writer, openKey, IssuePatch{Status: &done, RemLabels: []string{CIUrgentLabel}, Comment: note}); err != nil {
		if !isNonTransientIssueErr(err) {
			s.log.WarnContext(ctx, "main recovery: resolve open main-red task", "task", openKey, "err", err)
			return mainResolveRetry
		}
		// Non-transient status transition refusal (7010.4): fall back to
		// removing ci-urgent and posting the recovery comment once.
		if _, uerr := s.UpdateIssue(ctx, writer, openKey, IssuePatch{RemLabels: []string{CIUrgentLabel}, Comment: note}); uerr != nil {
			s.log.WarnContext(ctx, "main recovery: note recovery on main-red task", "task", openKey, "err", uerr)
			if errors.Is(uerr, ErrNotFound) {
				ciMainRecoveryTotal.WithLabelValues("task_resolve_failed").Inc()
				return mainResolveDone
			}
			if !isNonTransientIssueErr(uerr) {
				return mainResolveRetry
			}
			// Both done transition and untag fallback failed non-transiently:
			// keep tracking state and do not falsely report resolution (7010.11).
			ciMainRecoveryTotal.WithLabelValues("task_resolve_failed").Inc()
			st.IssueKey = openKey
			return mainResolveBlocked
		}
		ciMainRecoveryTotal.WithLabelValues("task_noted").Inc()
		s.log.InfoContext(ctx, "main recovery: noted recovery on main-red task", "repo", repo, "branch", branch, "sha", kernel.ShortSHA(sha), "run", greenRun.Index, "task", openKey)
		st.IssueKey = openKey
		st.NotedResolveKey = openKey
		return mainResolveNoted
	}
	ciMainRecoveryTotal.WithLabelValues("task_resolved").Inc()
	s.log.InfoContext(ctx, "main recovery: auto-resolved main-red task", "repo", repo, "branch", branch, "sha", kernel.ShortSHA(sha), "run", greenRun.Index, "task", openKey)
	return mainResolveDone
}
