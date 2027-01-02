package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/opencode"
)

// reviewCLIs are the coding-agent CLIs a review may run, because they are the
// ones the runner can confine to the checkout (tested with a planted file:
// claude with --tools Read,Grep,Glob and path rules, opencode with a deny
// permission for outside directories). A pull request's text goes into the
// prompt, so a CLI that can read the whole disk (codex's read-only sandbox)
// or can't be limited to one folder (cursor-agent's rules only deny paths)
// stays out until it can be confined.
var reviewCLIs = []string{"claude", "opencode"}

func reviewCLIError(cli string) string {
	return fmt.Sprintf("%s can't be confined to the checkout yet, so it isn't used to read pull requests; use one of %s or a provider model", cli, strings.Join(reviewCLIs, ", "))
}

// botRunSource is the runner_jobs.source for PR bot review/reply runs
// enqueued from ai_runner.go.
const botRunSource = "bot_run"

// runnerCallMin is the least a runner entry may take: a checkout plus a CLI
// reading it is slower than a model call. The run's own limit still bounds it.
var runnerCallMin = 15 * time.Minute

// runnerPollEvery is how often a waiting call looks at its job.
var runnerPollEvery = 2 * time.Second

// runnerScope says where a bot run's runner entries run: whose runners
// (the automation's owner, 0: nobody's), and what they check out.
type runnerScope struct {
	owner      int64
	projectID  int64
	forgeID    int64
	prID       int64
	author     string
	repo       string
	base       string
	runID      int64
	attempt    int
	denied     string
	systemRule bool
	fallback   bool
	seq        atomic.Int64
}

type runnerScopeKey struct{}

func withRunnerScope(ctx context.Context, sc *runnerScope) context.Context {
	return context.WithValue(ctx, runnerScopeKey{}, sc)
}

func runnerScopeOf(ctx context.Context) *runnerScope {
	sc, _ := ctx.Value(runnerScopeKey{}).(*runnerScope)
	return sc
}

type runnerNoToolsKey struct{}

// withRunnerNoTools marks a runner-backed chain call as a guaranteed
// single-turn no-tools job (such as replyRun, whose system prompt states
// "You have no tools"). Callers must opt in explicitly rather than inferring
// from llmToolsOf(ctx) == nil so fallback/error paths in tool-capable callers
// (like held checks or stage arbiters) never silently lose checkout tools, and
// multi-turn tool-using PR reviews keep Read/Grep/Glob + 5m caching (WP-2488).
// Apply it only to the runChain call itself, not to a ctx shared with other
// runner-backed calls; a ctx that also carries withLLMTools never loses tools.
func withRunnerNoTools(ctx context.Context) context.Context {
	return context.WithValue(ctx, runnerNoToolsKey{}, true)
}

func runnerNoToolsOf(ctx context.Context) bool {
	v, _ := ctx.Value(runnerNoToolsKey{}).(bool)
	return v
}

type runnerReviewDiffKey struct{}

// withRunnerReviewDiff attaches per-file annotated PR diffs to a runner review
// call so runnerAttempt populates AgentJob.ReviewDiff (WP-2862).
func withRunnerReviewDiff(ctx context.Context, files []ReviewDiffFile) context.Context {
	return context.WithValue(ctx, runnerReviewDiffKey{}, files)
}

func runnerReviewDiffOf(ctx context.Context) []ReviewDiffFile {
	v, _ := ctx.Value(runnerReviewDiffKey{}).([]ReviewDiffFile)
	return v
}

// runnerSupportsReviewDiff reports whether every runnable CLI in chain
// (online, non-draining, confined, and not Claude-quota-held) has at least one
// runner advertising FeatureReviewDiff (WP-2862). Requiring every runnable CLI
// in chain to support it ensures a transient failure on the primary CLI can
// still fail over to a fallback CLI without being rejected for lacking
// FeatureReviewDiff.
func (s *Service) runnerSupportsReviewDiff(ctx context.Context, chain []ChainModel) bool {
	sc := runnerScopeOf(ctx)
	if sc == nil || sc.denied != "" || sc.owner == 0 {
		return false
	}
	if _, denied := s.runnerOwnerCheck(ctx, sc.owner, sc.projectID); denied != "" {
		return false
	}
	runners, err := s.ownerRunners(ctx, sc.owner)
	if err != nil {
		return false
	}
	runnable := 0
	for _, cm := range chain {
		if cm.CLI == "" || !slices.Contains(reviewCLIs, cm.CLI) {
			continue
		}
		if strings.EqualFold(cm.CLI, "claude") {
			if hold, qerr := s.claudeQuotaHoldFor(ctx, s.db.R, sc.owner, sc.projectID); qerr == nil && hold != nil {
				continue
			}
		}
		baseNeeds := jobNeeds{kind: JobReview, cli: cm.CLI}
		diffNeeds := jobNeeds{kind: JobReview, cli: cm.CLI, feature: FeatureReviewDiff}
		if cm.CLI == "opencode" && opencode.IsOpenLLMs(cm.Model) {
			addJobFeature(&baseNeeds.feature, FeatureOpenLLMs)
			addJobFeature(&diffNeeds.feature, FeatureOpenLLMs)
		}
		var hasAny, hasDiff bool
		for _, r := range runners {
			if !r.Online || s.runnerDraining(r) {
				continue
			}
			if runnerCanTake(r, baseNeeds) {
				hasAny = true
			}
			if runnerCanTake(r, diffNeeds) {
				hasDiff = true
			}
		}
		if hasAny {
			runnable++
			if !hasDiff {
				return false
			}
		}
	}
	return runnable > 0
}

// withRunnerFallback clones ctx's runnerScope for automatic failover to owner's
// confined runner, using a distinct stepKey namespace so fallback jobs never
// collide with explicit runner entries in the same run (WP-2137).
func withRunnerFallback(ctx context.Context, owner int64) context.Context {
	sc := runnerScopeOf(ctx)
	if sc == nil {
		return ctx
	}
	cp := &runnerScope{
		owner:      owner,
		projectID:  sc.projectID,
		forgeID:    sc.forgeID,
		prID:       sc.prID,
		author:     sc.author,
		repo:       sc.repo,
		base:       sc.base,
		runID:      sc.runID,
		attempt:    sc.attempt,
		denied:     sc.denied,
		systemRule: sc.systemRule,
		fallback:   true,
	}
	return withRunnerScope(ctx, cp)
}

// localReviewFallbackCLIs lists the confined coding-agent CLIs tried when a
// review or reply chain has no explicit CLI entry and every configured
// provider model failed (WP-2137). OpenLLMs uses the barred openllms/review
// route (never unbarred openllms/free) so capability floors stay enforced.
var localReviewFallbackCLIs = []ChainModel{
	{CLI: "claude", Model: "sonnet"},
	{CLI: "opencode", Model: opencode.OpenLLMsReview},
}

// fallbackRunnerOwner chooses whose confined runner a system-seeded review or
// reply rule may fail over to (0: nobody). It checks only project_members of
// projectID (active owner/editor): the user who armed pr if any, else the
// forge-reported author (never pr.Author, which can come from a PR body; D14).
func (s *Service) fallbackRunnerOwner(ctx context.Context, projectID int64, pr *PullRequest, forgeAuthor string) int64 {
	if projectID == 0 {
		return 0
	}
	if pr != nil && pr.armedBy != nil {
		var id int64
		err := s.db.R.QueryRowContext(ctx, `SELECT u.id FROM project_members m JOIN users u ON u.id = m.user_id
			WHERE m.project_id = ? AND m.role IN ('owner','editor') AND u.disabled = 0 AND u.id = ?`, projectID, *pr.armedBy).Scan(&id)
		if err == nil {
			return id
		}
		if readFault(err) {
			s.log.WarnContext(ctx, "read fallback runner owner (armed_by)", "project", projectID, "err", err)
		}
	}
	if forgeAuthor == "" {
		return 0
	}
	var id int64
	err := s.db.R.QueryRowContext(ctx, `SELECT u.id FROM project_members m JOIN users u ON u.id = m.user_id
		WHERE m.project_id = ? AND m.role IN ('owner','editor') AND u.disabled = 0 AND u.username = ? COLLATE NOCASE`, projectID, forgeAuthor).Scan(&id)
	if err == nil {
		return id
	}
	if readFault(err) {
		s.log.WarnContext(ctx, "read fallback runner owner (author)", "project", projectID, "err", err)
	}
	return 0
}

// runnerDraining reports whether runner r's latest fresh capacity report says
// it is draining for an upgrade and has closed the light lane, which carries
// reviews, replies, audits and messages (WP-2159, WP-2415). A draining runner
// that keeps the light lane open while waiting on long agent jobs reports
// DrainingLight and is not draining in this sense.
func (s *Service) runnerDraining(r *Runner) bool {
	c := s.capacityOf(r.ID)
	return c != nil && c.DrainingFor != "" && !c.DrainingLight
}

// localReviewFallback picks all online, non-draining confined runner CLIs (in
// priority order) to save a review or reply whose provider chain failed. When
// matching online runners exist but are all draining, candidates is nil and
// draining is true so callers defer cleanly instead of blocking bot workers on
// doomed runner timeouts (WP-2159). It preserves every runner security gate
// (D14 / WP-6): fork and non-member pull requests (sc.denied != "") and
// untrusted thread commenters never fail over; explicit CLI chains are left
// alone; a rule saved by a person (sc.owner != 0) uses only that person's
// runners; and agent-authored rules or unreadable rules (!sc.systemRule) never
// fall back to someone else's runner.
func (s *Service) localReviewFallback(ctx context.Context, pr *PullRequest, chains [][]ChainModel) (candidates []ChainModel, owner int64, draining bool) {
	if ctx.Err() != nil {
		return nil, 0, false
	}
	for _, ch := range chains {
		for _, cm := range ch {
			if cm.CLI != "" {
				return nil, 0, false
			}
		}
	}
	sc := runnerScopeOf(ctx)
	if sc == nil || sc.denied != "" {
		return nil, 0, false
	}
	owner = sc.owner
	if owner != 0 {
		if _, denied := s.runnerOwnerCheck(ctx, owner, sc.projectID); denied != "" {
			return nil, 0, false
		}
	} else {
		if !sc.systemRule {
			return nil, 0, false
		}
		owner = s.fallbackRunnerOwner(ctx, sc.projectID, pr, sc.author)
	}
	if owner == 0 {
		return nil, 0, false
	}
	runners, err := s.ownerRunners(ctx, owner)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "list runners for review fallback", "owner", owner, "err", err)
		}
		return nil, 0, false
	}
	now := s.now()
	var heldClaude bool
	for _, candidate := range localReviewFallbackCLIs {
		needs := jobNeeds{kind: JobReview, cli: candidate.CLI}
		if candidate.CLI == "opencode" && opencode.IsOpenLLMs(candidate.Model) {
			needs.feature = FeatureOpenLLMs
		}
		if candidate.CLI == claudeCLI {
			if s.auditModelSpent(ctx, owner, AgentModel{CLI: claudeCLI}, now) {
				continue
			}
			if hold, qerr := s.claudeQuotaHoldFor(ctx, s.db.R, owner, sc.projectID); qerr == nil && hold != nil {
				// Only signal deferral when owner actually has an online
				// Claude-capable runner that could take the job once unheld.
				if slices.ContainsFunc(runners, func(r *Runner) bool {
					return r.Online && runnerCanTake(r, needs)
				}) {
					heldClaude = true
				}
				continue
			}
		}
		var ready, sawDraining bool
		for _, r := range runners {
			if !r.Online || !runnerCanTake(r, needs) {
				continue
			}
			if s.runnerDraining(r) {
				sawDraining = true
				continue
			}
			ready = true
			break
		}
		if ready {
			candidates = append(candidates, candidate)
		} else if sawDraining {
			draining = true
		}
	}
	if len(candidates) == 0 {
		return nil, owner, draining || heldClaude
	}
	return candidates, owner, false
}

// runnerEntryName is how an attempt names a runner entry: "claude sonnet
// (runner)".
func runnerEntryName(cm ChainModel) string {
	return strings.TrimSpace(cm.CLI+" "+cm.Model) + " (runner)"
}

// prRunnerBase is what a runner checks out to see the pull request: its head
// commit, which the checkout's branch fetch brings; for a fork, whose branches
// the clone doesn't have, the forge's ref for the pull request (it is the head
// the run was told about unless a push has just moved it, and the run
// already checked the head hasn't changed).
func prRunnerBase(f *Forge, repo string, number int, fp *ForgePR) string {
	if isForkPR(fp, repo) {
		if f.Kind == "gitlab" {
			return fmt.Sprintf("refs/merge-requests/%d/head", number)
		}
		return fmt.Sprintf("refs/pull/%d/head", number)
	}
	return fp.HeadSHA
}

// botRunnerScope gives ctx the runner scope of a bot run, and stops jobs an
// earlier attempt of the run left behind.
func (s *Service) botRunnerScope(ctx context.Context, r *BotRun, f *Forge, fp *ForgePR) context.Context {
	var prID int64
	if r.PR != nil {
		prID = r.PR.ID
	}
	sc := &runnerScope{projectID: r.ProjectID, forgeID: forgeLogID(f), prID: prID, author: fp.Author, runID: r.ID, attempt: r.Attempts, repo: (&stepRepo{Forge: f, Repo: r.PR.Repo}).cloneURL(),
		base: prRunnerBase(f, r.PR.Repo, r.PR.Number, fp)}
	if r.AutomationID != nil {
		if a, err := s.automationByID(ctx, *r.AutomationID); err == nil {
			sc.owner = automationRunnerOwner(a)
			sc.systemRule = a.createdBy == 0 && a.savedBy == 0 && a.RuleAgent == ""
		}
	}
	sc.denied = s.runnerGateFor(ctx, sc.forgeID, r.ProjectID, r.PR.Repo, fp)
	s.cancelBotRunJobs(ctx, r.ID)
	return withRunnerScope(ctx, sc)
}

// runnerGate says why a pull request may not be handed to a coding agent on
// a runner ("" when it may). A diff is text anyone can write, and the agent
// runs on its owner's machine with its owner's files, so only the work of
// people with a say in the project goes there: the head branch must live in
// the repository itself (pushing one takes write access; a fork, or a head
// the forge didn't name, is refused) and its author, as the forge reports
// it, must be a member of the project who can edit it. A mirror's copies
// of GitHub pull requests are authored by its own account, so they never
// pass. (D14: the same rule fix_ci follows.)
func (s *Service) runnerGate(ctx context.Context, projectID int64, repo string, fp *ForgePR) string {
	return s.runnerGateFor(ctx, 0, projectID, repo, fp)
}

// runnerGateFor is runnerGate that also rejects logins listed on forgeID as
// agent accounts (user_id IS NULL), even when their login matches a project
// member's Waypoint username (WP-2183).
func (s *Service) runnerGateFor(ctx context.Context, forgeID, projectID int64, repo string, fp *ForgePR) string {
	headRepo := headRepoOf(fp, repo)
	if fp.fromFork || headRepo == "" || !strings.EqualFold(headRepo, repo) {
		return "this pull request comes from a fork (or its source repository isn't known), and a fork's text isn't handed to a coding agent on a runner; use a provider model for it"
	}
	if forgeID != 0 {
		isAgent, err := s.isForgeAgentLoginErr(ctx, s.db.R, &Forge{ID: forgeID}, fp.Author)
		if err != nil {
			if readFault(err) {
				s.log.WarnContext(ctx, "read whether a pull request's author is a forge agent account", "forge", forgeID, "project", projectID, "repo", repo, "err", err)
			}
			return "whether its author is a member of this project couldn't be read, so it isn't handed to a coding agent on a runner now"
		}
		if isAgent {
			return fmt.Sprintf("%s is an agent account on this forge (isn't a member of this project), and only a member's pull request is handed to a coding agent on a runner", fp.Author)
		}
	}
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM project_members m JOIN users u ON u.id = m.user_id
		WHERE m.project_id = ? AND m.role IN ('owner','editor') AND u.disabled = 0 AND u.username = ? COLLATE NOCASE`, projectID, fp.Author).Scan(&n)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read whether a pull request's author is a project member", "project", projectID, "repo", repo, "err", err)
		}
		return "whether its author is a member of this project couldn't be read, so it isn't handed to a coding agent on a runner now"
	}
	if fp.Author == "" || n == 0 {
		return fmt.Sprintf("%s isn't a member of this project, and only a member's pull request is handed to a coding agent on a runner", cmp(fp.Author, "its author"))
	}
	return ""
}

// cancelBotRunJobs stops the runner jobs of a bot run that are still
// waiting or running: a retried run (after a failure or a restart) starts
// its own, and the old ones must not keep a person's machine busy.
func (s *Service) cancelBotRunJobs(ctx context.Context, runID int64) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT id FROM runner_jobs WHERE source = 'bot_run' AND source_id = ? AND state IN ('queued','running')`, runID)
	if err != nil {
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		s.cancelStepJob(context.WithoutCancel(ctx), id, "The bot run was started again.")
	}
}

// runnerOwnerCheck verifies that ownerID is an active (non-disabled) user who
// still has access to projectID (when projectID != 0). Returns the user on
// success or a human-readable denial reason otherwise (WP-2190).
func (s *Service) runnerOwnerCheck(ctx context.Context, ownerID, projectID int64) (*User, string) {
	u, denied, _ := s.runnerOwnerAccess(ctx, ownerID, projectID)
	return u, denied
}

// runnerOwnerAccess is runnerOwnerCheck that also says whether a denial is
// only a failed read (transient), worth trying again. Work queued for an
// automation's saver after the rule ran (its babysit's rounds, its audit's
// jobs) asks it again before each job, as people leave projects in between
// (WP-2190).
func (s *Service) runnerOwnerAccess(ctx context.Context, ownerID, projectID int64) (*User, string, bool) {
	u, err := s.userByID(ctx, s.db.R, ownerID)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read runner owner", "owner", ownerID, "project", projectID, "err", err)
			return nil, "its runner owner couldn't be read, so it isn't handed to a coding agent on a runner", true
		}
		return nil, "its runner owner is gone, so it isn't handed to a coding agent on a runner", false
	}
	if u.Disabled {
		return nil, fmt.Sprintf("%s's account is disabled, so their runners aren't used for it", u.DisplayName), false
	}
	if projectID != 0 {
		role, err := s.projectRole(ctx, s.db.R, &Actor{User: u}, projectID)
		if err != nil {
			if readFault(err) {
				s.log.WarnContext(ctx, "read runner owner project role", "owner", ownerID, "project", projectID, "err", err)
				return nil, "whether its runner owner is a member of this project couldn't be read, so it isn't handed to a coding agent on a runner", true
			}
			return nil, "its project is gone, so it isn't handed to a coding agent on a runner", false
		}
		if role == RoleNone {
			return nil, fmt.Sprintf("%s isn't a member of this project anymore, so their runners aren't used for it", u.DisplayName), false
		}
	}
	return u, "", false
}

// runnerAttempt asks one runner entry. It returns the attempt for the run's
// log and, when it answered, the entry that did.
func (s *Service) runnerAttempt(ctx context.Context, cm ChainModel, system, prompt string, schema map[string]any, out any, perCall time.Duration) (ChainModel, ModelAttempt, error) {
	name := runnerEntryName(cm)
	start := time.Now()
	fail := func(outcome, msg string, cause error) (ChainModel, ModelAttempt, error) {
		if cause == nil {
			cause = errors.New(msg)
		}
		return ChainModel{}, ModelAttempt{Model: name, Outcome: outcome, Error: excerpt(msg, 300), MS: time.Since(start).Milliseconds()}, cause
	}
	sc := runnerScopeOf(ctx)
	switch {
	case !slices.Contains(reviewCLIs, cm.CLI):
		return fail("unavailable", reviewCLIError(cm.CLI), nil)
	case sc == nil:
		return fail("unavailable", "coding agents on a runner work only in review and reply rules", nil)
	case sc.denied != "":
		return fail("unavailable", sc.denied, nil)
	case sc.owner == 0:
		return fail("unavailable", "this rule has no owner for runners: save it yourself to use your runners", nil)
	}
	ownerUser, denied := s.runnerOwnerCheck(ctx, sc.owner, sc.projectID)
	if denied != "" {
		return fail("unavailable", denied, nil)
	}
	if strings.EqualFold(cm.CLI, "claude") {
		// Deliberate fail-open on transient DB read faults (matching claudeGateFor).
		if hold, qerr := s.claudeQuotaHoldFor(ctx, s.db.R, sc.owner, sc.projectID); qerr != nil {
			if readFault(qerr) {
				s.log.WarnContext(ctx, "read Claude quota for bot runner attempt", "owner", sc.owner, "project", sc.projectID, "err", qerr)
			}
		} else if hold != nil {
			return fail("unavailable", "Claude quota is held: "+hold.Reason, nil)
		}
	}
	owner := ownerUser.DisplayName
	runners, err := s.ownerRunners(ctx, sc.owner)
	if err != nil {
		s.log.WarnContext(ctx, "list runners for a bot run", "err", err)
		return fail("error", "couldn't look up the runners", err)
	}
	openLLMs := cm.CLI == "opencode" && opencode.IsOpenLLMs(cm.Model)
	cliNeeds := jobNeeds{cli: cm.CLI}
	reviewNeeds := jobNeeds{kind: JobReview, cli: cm.CLI}
	if openLLMs {
		cliNeeds.feature = FeatureOpenLLMs
		reviewNeeds.feature = FeatureOpenLLMs
	}
	noRunnerMsg := fmt.Sprintf("%s has no runner with %s signed in: connect one under Settings → Runners", owner, cm.CLI)
	if openLLMs {
		noRunnerMsg = fmt.Sprintf("%s has no runner with opencode and OpenLLMs configured: configure OpenLLMs on a runner under Settings → Runners", owner)
	}
	if !slices.ContainsFunc(runners, func(r *Runner) bool {
		return r.Online && runnerCanTake(r, cliNeeds)
	}) {
		return fail("unavailable", noRunnerMsg, nil)
	}
	var online []*Runner
	for _, r := range runners {
		if r.Online {
			online = append(online, r)
		}
	}
	reviewDiff := runnerReviewDiffOf(ctx)
	if len(reviewDiff) > 0 {
		addJobFeature(&reviewNeeds.feature, FeatureReviewDiff)
	}
	if !slices.ContainsFunc(online, func(r *Runner) bool { return runnerCanTake(r, reviewNeeds) }) {
		return fail("unavailable", oldRunnerWhy(online, reviewNeeds), nil)
	}
	call := max(perCall, runnerCallMin)
	in := AgentJob{CLI: cm.CLI, Model: cm.Model, Prompt: strings.TrimSpace(system + "\n\n" + prompt), Repo: sc.repo, Base: sc.base, ReadOnly: true, Permission: AgentRead, NoTools: runnerNoToolsOf(ctx) && llmToolsOf(ctx) == nil, ReviewDiff: reviewDiff}
	if openLLMs {
		if gr := gatewayRoutingOf(ctx); gr != nil && gr.weakest != "" {
			in.GatewayWeakest = gr.weakest
		}
		if in.GatewayWeakest == "" {
			in.GatewayWeakest = ReviewFloorBar
		}
		// Local opencode/openllms runner failover always stays free-only
		// (matching babysit and helper OpenLLMs paths) rather than inheriting
		// paid="allowed" from server-side gateway reviewRouting.
		in.GatewayPaid = "never"
		if excl := sanitizeRunnerGatewayExclude(gatewayExcludeOf(ctx)); len(excl) > 0 {
			in.GatewayExclude = excl
		}
	}
	if schema != nil {
		b, _ := json.Marshal(schema)
		in.JSONSchema = string(b)
	}
	raw, _ := json.Marshal(in)
	key := fmt.Sprintf("botrun#%d#%d#%d", sc.runID, sc.attempt, sc.seq.Add(1))
	if sc.fallback {
		key = fmt.Sprintf("botrun#%d#%d#fb#%d", sc.runID, sc.attempt, sc.seq.Add(1))
	}
	queued, err := s.EnqueueRunnerJob(ctx, SystemActor(), RunnerJobInput{Kind: JobReview, OwnerID: sc.owner, ProjectID: sc.projectID, Input: raw,
		Source: botRunSource, SourceID: sc.runID, StepKey: key, Timeout: int(call.Seconds())})
	switch {
	case errors.Is(err, ErrNoRunner):
		return fail("unavailable", noRunnerMsg, nil)
	case err != nil:
		return fail("error", "couldn't queue the runner job: "+cmp(PublicError(err), "failed"), err)
	}
	job, timedOut, err := s.waitRunnerJob(ctx, queued.ID, call)
	if err != nil {
		s.cancelStepJob(context.WithoutCancel(ctx), queued.ID, "The bot run couldn't read this job.")
		return fail("error", "couldn't read the runner job", err)
	}
	if timedOut || ctx.Err() != nil {
		why := "The bot run stopped waiting for this job."
		s.cancelStepJob(context.WithoutCancel(ctx), queued.ID, why)
		if ctx.Err() != nil {
			return ChainModel{}, ModelAttempt{Model: name, Outcome: "cancelled", MS: time.Since(start).Milliseconds()}, ctx.Err()
		}
		return fail("timeout", fmt.Sprintf("the runner job didn't finish within %s and was cancelled", call.Round(time.Second)), nil)
	}
	if job.State != "done" {
		msg := cmp(strings.TrimSpace(job.Error), "the runner job "+job.State)
		return fail(classifyRunnerJob(job), msg, nil)
	}
	if err := decodeRunnerAnswer(job.Result, out); err != nil {
		return fail("bad_output", (&badOutputError{err}).Error(), &badOutputError{err})
	}
	// For OpenLLMs virtual routes (e.g. openllms/review), surface the actual
	// upstream served_model reported by the runner (X-OpenLLMs-Model) so
	// anti-self-verification (WP-363) and reviewerTrust track real model
	// weights. Keep runnerEntryName ("claude sonnet (runner)") for direct CLIs
	// so runner provenance stays explicit in comments and bot_runs.
	reported := name
	if openLLMs {
		if sm, _ := job.Result["served_model"].(string); sm != "" {
			if cleaned := sanitizeServedModelName(sm); cleaned != "" {
				reported = cleaned
			}
		}
	}
	a := ModelAttempt{Model: reported, Outcome: "ok", MS: time.Since(start).Milliseconds()}
	return ChainModel{CLI: cm.CLI, Model: reported}, a, nil
}

// sanitizeRunnerGatewayExclude converts context exclude patterns (which may
// contain runner display labels like "claude sonnet (runner)" or
// "*/claude sonnet (runner)") into valid OpenLLMs gateway exclude globs
// preserving family wildcards (e.g. "*claude*") so second-model / verifier
// exclusion actually matches served upstream weights.
func sanitizeRunnerGatewayExclude(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	add := func(cand []string) {
		if len(out) >= maxExcludes {
			return
		}
		cleaned, err := cleanGatewayExclude(cand)
		if err != nil {
			return
		}
		for _, c := range cleaned {
			if !seen[c] {
				seen[c] = true
				out = append(out, c)
				if len(out) >= maxExcludes {
					return
				}
			}
		}
	}
	for _, p := range raw {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		// Runner display labels ("claude sonnet (runner)", "*/claude sonnet (runner)"):
		// expand to canonical family globs (*claude*, *gemini*, etc.) rather than
		// bare aliases that fail exact OpenLLMs glob matching.
		if strings.HasSuffix(p, " (runner)") {
			base := strings.TrimSpace(strings.TrimSuffix(p, " (runner)"))
			base = strings.TrimPrefix(base, "*/")
			if famExcl := gatewayExcludeFor(base); len(famExcl) > 0 {
				add(famExcl)
				continue
			}
			if _, after, ok := strings.Cut(base, " "); ok {
				if famExcl := gatewayExcludeFor(strings.TrimSpace(after)); len(famExcl) > 0 {
					add(famExcl)
					continue
				}
				add(excludePatterns(strings.TrimSpace(after)))
				continue
			}
			add(excludePatterns(base))
			continue
		}
		add([]string{p})
	}
	return out
}

func sanitizeServedModelName(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '`' {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if len(s) > 100 {
		s = s[:100]
	}
	return s
}

// waitRunnerJob waits for a job to finish: until ctx ends or it has taken
// limit (queue time included).
func (s *Service) waitRunnerJob(ctx context.Context, id int64, limit time.Duration) (job *stepJob, timedOut bool, err error) {
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	tick := time.NewTicker(runnerPollEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, false, nil
		case <-deadline.C:
			return nil, true, nil
		case <-tick.C:
		}
		j, err := s.stepJobByID(ctx, id)
		if err != nil {
			if ctx.Err() != nil {
				return nil, false, nil
			}
			return nil, false, err
		}
		if j == nil {
			return nil, false, errors.New("the runner job is gone")
		}
		if j.finished() {
			return j, false, nil
		}
	}
}

// classifyRunnerJob names why a finished job gave no answer, in the terms of
// a model attempt.
func classifyRunnerJob(j *stepJob) string {
	text := strings.ToLower(j.Error + "\n" + lastBytes(j.Tail, 1500))
	has := func(words ...string) bool {
		return slices.ContainsFunc(words, func(w string) bool { return strings.Contains(text, w) })
	}
	switch {
	case j.State == "expired":
		return "unavailable"
	case has("rate limit", "rate-limit", "quota", "usage limit", "too many requests", "429"):
		return "rate_limit"
	case has("not signed in", "isn't signed in"):
		return "auth"
	case has("model not found", "unknown model", "model_not_found"):
		return "unavailable"
	case has("overloaded", "capacity", "529", "temporarily unavailable"):
		return "server"
	case has("timed out"):
		return "timeout"
	}
	return "error"
}

// decodeRunnerAnswer reads a job's answer into out: the CLI's structured
// output, else JSON in its text (a fence or prose around it is dropped).
func decodeRunnerAnswer(result map[string]any, out any) error {
	return decodeRunnerAnswerFit(result, out, nil)
}

// decodeRunnerAnswerFit is decodeRunnerAnswer for a caller that can distinguish
// a complete answer from a fragment: when the text contains multiple JSON
// objects (e.g. repeated turns or prose braces), out is populated from the last
// top-level object for which fits returns true, falling back to the last
// decodable object when none fits (WP-2566, WP-2617).
func decodeRunnerAnswerFit(result map[string]any, out any, fits func() bool) error {
	if st, ok := result["structured"]; ok && st != nil {
		if b, err := json.Marshal(st); err == nil && json.Unmarshal(b, out) == nil {
			return nil
		}
	}
	text := strings.TrimSpace(anyString(result["answer"]))
	if text == "" {
		return errors.New("the agent ended without an answer")
	}
	if i, j := strings.Index(text, "{"), strings.LastIndex(text, "}"); i >= 0 && j > i {
		if err := json.Unmarshal([]byte(text[i:j+1]), out); err == nil && (fits == nil || fits()) {
			return nil
		}
	}
	all := kernel.JSONObjects(text)
	zero := func() {
		if v := reflect.ValueOf(out); v.Kind() == reflect.Pointer && !v.IsNil() {
			v.Elem().SetZero()
		}
	}
	var decodes []byte
	for i := len(all) - 1; i >= 0; i-- {
		zero()
		if json.Unmarshal(all[i], out) != nil {
			continue
		}
		if fits == nil || fits() {
			return nil
		}
		if decodes == nil {
			decodes = all[i]
		}
	}
	zero()
	if decodes != nil {
		return json.Unmarshal(decodes, out)
	}
	return errors.New("its answer isn't the JSON asked for")
}

// gateThreads adds to the runner gate what the review threads say: people's
// comments in them go into a review's or reply's prompt, so a comment by
// someone who isn't a member of the project keeps the pull request off the
// runners too.
func (s *Service) gateThreads(ctx context.Context, projectID int64, threads []ReviewThread) {
	sc := runnerScopeOf(ctx)
	if sc == nil || sc.denied != "" {
		return
	}
	var ours posters
	if sc.forgeID != 0 {
		if f, err := s.forgeByID(ctx, sc.forgeID); err == nil {
			ours = s.waypointPosters(ctx, f)
		}
	}
	var findingRoots map[string]bool
	if sc.prID != 0 {
		ours = ours.withOwnIDs(s.ownReplyIDs(ctx, sc.prID))
		if rows, err := s.db.R.QueryContext(ctx, `SELECT comment_id FROM bot_findings WHERE pr_id = ? AND comment_id != '' AND state != 'dropped'`, sc.prID); err == nil {
			findingRoots = map[string]bool{}
			for rows.Next() {
				var cid string
				if rows.Scan(&cid) == nil && cid != "" {
					findingRoots[cid] = true
				}
			}
			rows.Close()
		}
	}
	for _, th := range threads {
		thOurs := ours
		if len(th.Comments) > 0 && th.Comments[0].ID != "" && findingRoots[th.Comments[0].ID] {
			thOurs = ours.withLogin(th.Comments[0].Author)
		}
		for _, c := range th.Comments {
			if !isPersonComment(c, thOurs) {
				continue
			}
			if sc.forgeID != 0 {
				kind, _, ferr := s.forgeAccountErr(ctx, s.db.R, &Forge{ID: sc.forgeID}, c.Author)
				if ferr != nil {
					sc.denied = fmt.Sprintf("whether %s is a member of this project couldn't be read, so it isn't handed to a coding agent on a runner now", cmp(c.Author, "someone"))
					return
				}
				if kind != forgeLoginPerson {
					if kind == forgeLoginAgentAcct {
						sc.denied = fmt.Sprintf("%s is an agent account on this forge (isn't a member of this project) and commented in a review thread, and only members' text is handed to a coding agent on a runner", c.Author)
					} else {
						sc.denied = fmt.Sprintf("%s isn't a member of this project and commented in a review thread, and only members' text is handed to a coding agent on a runner", cmp(c.Author, "someone"))
					}
					return
				}
			}
			var n int
			err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM project_members m JOIN users u ON u.id = m.user_id
				WHERE m.project_id = ? AND m.role IN ('owner','editor') AND u.disabled = 0 AND u.username = ? COLLATE NOCASE`, projectID, c.Author).Scan(&n)
			if err != nil || c.Author == "" || n == 0 {
				sc.denied = fmt.Sprintf("%s isn't a member of this project and commented in a review thread, and only members' text is handed to a coding agent on a runner", cmp(c.Author, "someone"))
				return
			}
		}
	}
}

// oldRunnerWhy names a runner that has the CLI but whose wp predates
// confining a review's CLI to its checkout (or writing review diff files).
func oldRunnerWhy(runners []*Runner, n jobNeeds) string {
	wantOpenLLMs := n.cli == "opencode" && slices.Contains(strings.Split(n.feature, ","), FeatureOpenLLMs)
	bare := jobNeeds{cli: n.cli}
	if wantOpenLLMs {
		bare.feature = FeatureOpenLLMs
	}
	for _, r := range runners {
		if runnerCanTake(r, bare) && !slices.Contains(r.Features, FeatureConfine) {
			return fmt.Sprintf("%s runs an older wp that can't confine a review: it updates itself, or run wp upgrade", r.Name)
		}
	}
	if n.feature != "" {
		base := jobNeeds{kind: JobReview, cli: n.cli}
		if wantOpenLLMs {
			base.feature = FeatureOpenLLMs
		}
		for _, r := range runners {
			if !runnerCanTake(r, base) {
				continue
			}
			var missing []string
			for feat := range strings.SplitSeq(n.feature, ",") {
				if feat != "" && !slices.Contains(r.Features, feat) {
					missing = append(missing, feat)
				}
			}
			if len(missing) > 0 {
				return fmt.Sprintf("%s runs an older wp that doesn't support %s yet: it updates itself, or run wp upgrade", r.Name, strings.Join(missing, ", "))
			}
		}
	}
	return "no runner can confine a review"
}
