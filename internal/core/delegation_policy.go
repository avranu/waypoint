package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/harness"
)

const (
	delegArmNone    = "none"
	delegArmScouts  = "scouts"
	delegArmManager = "manager"

	// delegPolicyAge: the estimate is worked out again when older.
	delegPolicyAge = time.Hour
	// delegPolicyRetry: after a failed compute the last estimate (or the
	// error) stands this long; delegPolicyTimeout bounds one compute,
	// whatever the request that asked for it does.
	delegPolicyRetry   = 10 * time.Minute
	delegPolicyTimeout = 2 * time.Minute
	// delegClaimFresh: a task is drawn an arm only this soon after its claim
	// began, so the arm is the take's, not told mid-work.
	delegClaimFresh = 10 * time.Minute
	// delegWithin: a task not done this long after its draw counts as
	// undone, and its cost so far as its cost; follow-up fixes are counted
	// this long after it was done.
	delegWithin = 14 * 24 * time.Hour
	// delegEscapesWithin: escapes are counted this long after it was done.
	delegEscapesWithin = 30 * 24 * time.Hour
	// delegUsageWithin: an agent's usage is seen when its person's machines
	// sent some this recently.
	delegUsageWithin = 14 * 24 * time.Hour
)

// delegArmDef is a delegation strategy. Changing an arm's strategy is a new
// key (scouts-2), tested as new; a key no longer here stays in the history
// and the estimate, and is never drawn. Translating the same strategy into a
// non-Claude harness's native subagent primitives keeps the strategy key so
// Claude's trial history stays continuous, and records the harness column on
// delegation_assignments so estimates can adjust for harness differences
// (WP-2260).
type delegArmDef struct {
	Key, Label, Text, Round string
}

const (
	delegAgySonnet = "claudeAgent/claude-sonnet-5-5"
	delegAgyHaiku  = "claudeAgent/claude-haiku-5-5"
	delegAgyNeon   = "antigravity/gemini-4-neon"
)

const delegClaims = "A worker's findings and claims are leads, not facts: check each before you act on it, and decide each one: fixed, rejected (say why in your summary), or filed (`wp new`). " +
	"Waypoint measures the task's cost by model and how its work holds up by itself; no report is needed."

var delegArmDefs = []delegArmDef{
	{Key: delegArmNone, Label: "nothing said"},
	{Key: delegArmScouts, Label: "Haiku scouts",
		Text: "Delegation (Waypoint's delegation trial, arm scouts): hand the reading to Haiku subagents (the haiku-worker agent type, or the Agent tool with model haiku): " +
			"finding where things are, reading files, logs and run output and summarizing them, running tests and reporting what failed, and a first review of slices of your diff. " +
			"Brief each with the paths and the question and ask for file:line evidence; run independent ones in parallel. You design, edit and fix yourself. " + delegClaims,
		Round: "Delegation (arm scouts): Haiku workers may check findings for you (one finding each, file:line evidence asked); you decide each verdict and make the fixes."},
	{Key: delegArmManager, Label: "Haiku scouts, Sonnet implements",
		Text: "Delegation (Waypoint's delegation trial, arm manager): work as the manager. Haiku subagents (the haiku-worker agent type, or the Agent tool with model haiku) do the searching, reading and summarizing of files, logs and test output, and review slices of the diff. " +
			"One Sonnet subagent (sonnet-worker, or the Agent tool with model sonnet) implements: give it the plan, the files, and the tests to write first, and send what tests and reviews find back to the same worker (SendMessage) rather than fixing it yourself. " +
			"You decide what to do, write the briefs, check what workers claim, and read the final diff before you ship. Take the work back only when the worker fails twice on the same thing, or the change is a few lines. " + delegClaims,
		Round: "Delegation (arm manager): hand the findings you judge real to your Sonnet worker (or a new sonnet-worker) to write the failing test and the fix, read its diff, and record each verdict yourself."},
}

func delegArmDef0(key string) (delegArmDef, bool) {
	for _, d := range delegArmDefs {
		if d.Key == key {
			return d, true
		}
	}
	return delegArmDef{}, false
}

// classifyDelegCLI maps an agent_sessions.cli value to a delegation harness
// key, reusing internal/harness's adapter registry for canonical names and
// aliases (so "gemini" maps to "gemini-cli" and "agy"/"t3"/"t3code" map to
// "antigravity"). Any unknown non-empty CLI string is preserved as a generic
// non-Claude harness.
func classifyDelegCLI(cli string) string {
	s := strings.ToLower(strings.TrimSpace(cli))
	if s == "" || s == "unknown" {
		return ""
	}
	if a := harness.ByName(s); a != nil {
		return a.Name()
	}
	return s
}

// classifyDelegAgent maps an actor.Agent or actor.AgentEnv string to a
// delegation harness key. Returns "" when unrecognized so callers can fall
// back to another source or default to Claude Code. Note: unlike
// classifyDelegCLI (where CLI "gemini" is Gemini CLI), an agent/model identity
// containing "gemini" without "gemini-cli" (e.g. MCP Gemini sessions in T3
// Code) maps to "antigravity"; Gemini CLI shells always send AgentEnv
// "google/gemini-cli", which matches the "gemini-cli" branch first.
func classifyDelegAgent(agent string) string {
	s := strings.ToLower(strings.TrimSpace(agent))
	switch {
	case s == "":
		return ""
	case s == "agy" || strings.Contains(s, "antigravity") || strings.Contains(s, "t3code") || strings.Contains(s, "t3-code"):
		return "antigravity"
	case strings.Contains(s, "gemini-cli"):
		return "gemini-cli"
	case strings.Contains(s, "gemini"):
		return "antigravity"
	case strings.Contains(s, "codex"):
		return "codex"
	case strings.Contains(s, "opencode"):
		return "opencode"
	case strings.Contains(s, "cursor"):
		return "cursor"
	case strings.Contains(s, "claude") || strings.Contains(s, "anthropic"):
		return "claude"
	default:
		return ""
	}
}

func delegGenericArmText(arm, subagentTool string) string {
	switch arm {
	case delegArmScouts:
		return "Delegation (Waypoint's delegation trial, arm scouts): hand the reading to lightweight read-only subagents (" + subagentTool + "): " +
			"finding where things are, reading files, logs and run output and summarizing them, running tests and reporting what failed, and a first review of slices of your diff. " +
			"Brief each with the paths and the question and ask for file:line evidence; run independent ones in parallel. You design, edit and fix yourself. " + delegClaims
	case delegArmManager:
		return "Delegation (Waypoint's delegation trial, arm manager): work as the manager. Use lightweight read-only subagents (" + subagentTool + ") for searching, reading and summarizing files, logs and test output, and reviewing slices of the diff. " +
			"Use a dedicated implementation subagent (" + subagentTool + ") for code changes: give it the plan, the files, and the tests to write first, and hand test failures and review findings back to an implementation subagent rather than fixing them yourself. " +
			"You decide what to do, write the briefs, check what workers claim, and read the final diff before you ship. Take the work back only when the worker fails twice on the same thing, or the change is a few lines. " + delegClaims
	}
	return ""
}

func delegGenericArmRound(arm, subagentHint string) string {
	via := ""
	if subagentHint != "" {
		via = " (" + subagentHint + ")"
	}
	switch arm {
	case delegArmScouts:
		return "Delegation (arm scouts): lightweight read-only subagents" + via + " may check findings for you (one finding each, file:line evidence asked); you decide each verdict and make the fixes."
	case delegArmManager:
		return "Delegation (arm manager): hand the findings you judge real to an implementation subagent" + via + " to write the failing test and the fix, read its diff, and record each verdict yourself."
	}
	return ""
}

// delegArmText returns the initial take delegation instructions for arm,
// adapted to harness while preserving Claude Code's exact text and arm keys
// (WP-2260).
func delegArmText(arm, h string) string {
	d, ok := delegArmDef0(arm)
	if !ok || arm == delegArmNone {
		return ""
	}
	if h == "" || h == "claude" || h == "unknown" {
		return d.Text
	}
	switch h {
	case "antigravity":
		switch arm {
		case delegArmScouts:
			return "Delegation (Waypoint's delegation trial, arm scouts): hand the reading to scouts instead of reading everything into your main context: " +
				"use delegate_task to " + delegAgySonnet + " explicitly instructing it to run fanout-coordinator (spawning parallel Haiku subagents, overriding the default single-agent child rule) " +
				"for multi-file searching, reading, log/test summarization, claim verification, and diff-slice checks, " +
				"or use direct delegate_task to " + delegAgyHaiku + " for focused read-only checks (or native invoke_subagent for same-provider checks). " +
				"Brief each with the paths and the question and ask for file:line evidence; run independent ones in parallel. You design, edit and fix yourself. " + delegClaims
		case delegArmManager:
			return "Delegation (Waypoint's delegation trial, arm manager): work as the manager. " +
				"Delegate searching, reading, log/test summarization, claim verification, and diff-slice checks via delegate_task to " + delegAgySonnet + " explicitly instructing it to run fanout-coordinator (spawning parallel Haiku subagents, overriding the default single-agent child rule), " +
				"or direct delegate_task to " + delegAgyHaiku + " (or native invoke_subagent for same-provider checks); reserve " + delegAgySonnet + " strictly for fanout-coordinator research/verification and adversarial reviews. " +
				"Delegate code changes to a Gemini 4 Neon implementer (native invoke_subagent with model: \"inherit\", or a fresh delegate_task to " + delegAgyNeon + "): give it the plan, the files, and the tests to write first, and send test failures and review findings back via native invoke_subagent or a fresh delegate_task to " + delegAgyNeon + " (not t3_thread_send) rather than fixing them yourself. " +
				"You decide what to do, write the briefs, check what workers claim, and read the final diff before you ship. Take the work back only when the worker fails twice on the same thing, or the change is a few lines. " + delegClaims
		}
	case "codex":
		if s := delegGenericArmText(arm, "via spawn_agent"); s != "" {
			return s
		}
	default:
		if s := delegGenericArmText(arm, "using your harness's subagent tool"); s != "" {
			return s
		}
	}
	return d.Text
}

// delegArmRound returns the review-round delegation line for arm, adapted to
// harness while preserving Claude Code's exact text (WP-2260).
func delegArmRound(arm, h string) string {
	d, ok := delegArmDef0(arm)
	if !ok || arm == delegArmNone {
		return ""
	}
	if h == "" || h == "claude" || h == "unknown" {
		return d.Round
	}
	switch h {
	case "antigravity":
		switch arm {
		case delegArmScouts:
			return "Delegation (arm scouts): delegate finding checks to scouts — use delegate_task to " + delegAgySonnet + " running fanout-coordinator (spawning parallel Haiku subagents), direct delegate_task to " + delegAgyHaiku + ", or native invoke_subagent (one finding each, file:line evidence asked); you decide each verdict and make the fixes."
		case delegArmManager:
			return "Delegation (arm manager): hand the findings you judge real to a Gemini 4 Neon implementer (native invoke_subagent with model: \"inherit\", or a fresh delegate_task to " + delegAgyNeon + ", not t3_thread_send) to write the failing test and the fix, read its diff, and record each verdict yourself."
		}
	case "codex":
		if s := delegGenericArmRound(arm, "via spawn_agent"); s != "" {
			return s
		}
	default:
		if s := delegGenericArmRound(arm, ""); s != "" {
			return s
		}
	}
	return d.Round
}

func delegArmLabel(key string) string {
	if d, ok := delegArmDef0(key); ok {
		return d.Label
	}
	return key + " (no longer drawn)"
}

var (
	// The primary outcome is the task's Claude cost at API prices. Its
	// spread is that of 153 autopilot tasks measured before this was built
	// (sd of log cost 0.93; page X21).
	delegPrimary = prepOutcome{Key: "cost", Label: "the task's Claude cost (API prices)", Log: true, Spread: 0.9}
	delegGuards  = []prepOutcome{
		{Key: "undone", Label: "tasks not done in 14 days", Spread: 0.45, Margin: 0.05},
		{Key: "findings", Label: "review findings on the task's pull requests", Log: true, Spread: 0.9, Margin: 0.10},
		{Key: "rounds", Label: "audit findings fixed or confirmed in its review rounds", Log: true, Spread: 0.9, Margin: 0.10},
		{Key: "fixes", Label: "follow-up fix tasks filed against it", Log: true, Spread: 0.5, Margin: 0.10},
		{Key: "escapes", Label: "bugs its pull requests shipped, found later", Log: true, Spread: 0.3, Margin: 0.05},
		{Key: "findings_weighted", Label: "severity-weighted review findings (critical×3, high×2, medium×1)", Log: true, Spread: 0.9, Margin: 0.10},
	}
)

// delegRow is one task given an arm, and what came of it.
type delegRow struct {
	issue        int64
	key          string
	arm, policy  string
	harness      string
	risk         string
	textLen      int
	assigned     int64
	project      int64
	typ          string
	resolved     int64
	done         bool
	measured     bool
	usage        UsageTrendTask
	prs          int
	findings     float64
	severity     map[string]int
	audit        map[string]int
	fixes, filed float64
	escapes      float64
	tier         string
}

func (r *delegRow) cost() float64 { return r.usage.CostUSD }

// delegGuardFit is one guard's estimate.
type delegGuardFit struct {
	prepOutcome
	fit   *prepMix
	tasks int
}

// delegPolicy is the estimate as last worked out. Claude Code's estimate is
// the root policy; non-Claude harnesses with rows are fitted separately under
// byHarness so different harness treatments are never pooled (WP-2260).
type delegPolicy struct {
	at        time.Time
	arms      []string
	primary   *prepMix
	guards    []delegGuardFit
	blocked   map[string]string
	rows      []*delegRow
	measured  int
	byArm     map[string]int
	byHarness map[string]*delegPolicy
}

// delegStoredHarness normalizes a stored delegation_assignments.harness value:
// legacy empty strings represent pre-migration Claude rows, while "unknown"
// remains unattributed (WP-2260).
func delegStoredHarness(stored string) string {
	return cmp(stored, "claude")
}

// delegRenderHarness chooses the harness whose guidance text should be
// rendered for a task: positive caller evidence wins, then the task's
// attributed stored draw harness, defaulting unattributed ("", "unknown") to
// Claude Code so legacy and evidence-free rows keep Claude's exact text.
func delegRenderHarness(callerHarness, storedHarness string) string {
	if callerHarness != "" && callerHarness != "unknown" {
		return callerHarness
	}
	if storedHarness != "" && storedHarness != "unknown" {
		return storedHarness
	}
	return "claude"
}

// delegHarnessMismatch reports whether positive caller harness evidence
// disagrees with an attributed stored draw harness. Evidence-free callers
// ("", "unknown") and unattributed rows ("unknown") never trigger a
// cross-harness 'mixed' transition.
func delegHarnessMismatch(storedHarness, callerHarness string) (stored string, mismatch bool) {
	if callerHarness == "" || callerHarness == "unknown" {
		return "", false
	}
	stored = delegStoredHarness(storedHarness)
	if stored == "unknown" || stored == callerHarness {
		return stored, false
	}
	return stored, true
}

func delegRowHarness(r *delegRow) string {
	return delegStoredHarness(r.harness)
}

// forHarness returns the isolated estimate for harness h (a prior-only policy
// when h has no drawn tasks yet).
func (p *delegPolicy) forHarness(h string) *delegPolicy {
	h = delegStoredHarness(h)
	if p != nil && p.byHarness != nil {
		if sub := p.byHarness[h]; sub != nil {
			return sub
		}
	}
	if h == "claude" && p != nil {
		return p
	}
	at := time.Time{}
	if p != nil {
		at = p.at
	}
	return delegPolicyFit(nil, at)
}

// delegPolicyNow is the estimate, worked out again when older than
// delegPolicyAge. One compute runs at a time, under its own deadline rather
// than the asking request's; while it runs, or for delegPolicyRetry after
// one failed, takes get the last estimate (or, with none, the failure)
// instead of waiting or computing again.
func (s *Service) delegPolicyNow(ctx context.Context) (*delegPolicy, error) {
	if pol, ok, err := s.delegPolicyCached(false); ok {
		return pol, err
	}
	s.delegPolComp.Lock()
	defer s.delegPolComp.Unlock()
	if pol, ok, err := s.delegPolicyCached(true); ok {
		return pol, err
	}
	now := s.now()
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), delegPolicyTimeout)
	defer cancel()
	pol, err := s.delegPolicyCompute(cctx, now)
	s.delegPolMu.Lock()
	defer s.delegPolMu.Unlock()
	s.delegPolBusy = false
	if err != nil {
		s.delegPolRetry, s.delegPolErr = now.Add(delegPolicyRetry), err
		if s.delegPol != nil {
			s.log.WarnContext(ctx, "delegation policy: the last estimate stands", "err", err)
			return s.delegPol, nil
		}
		return nil, err
	}
	s.delegPol, s.delegPolRetry, s.delegPolErr = pol, time.Time{}, nil
	return pol, nil
}

// delegPolicyCached is the estimate to use without computing, if there is
// one (ok); claim marks a compute as running when there isn't.
func (s *Service) delegPolicyCached(claim bool) (*delegPolicy, bool, error) {
	s.delegPolMu.Lock()
	defer s.delegPolMu.Unlock()
	now, pol := s.now(), s.delegPol
	switch {
	case pol != nil && now.Sub(pol.at) < delegPolicyAge && !now.Before(pol.at):
		return pol, true, nil
	case now.Before(s.delegPolRetry):
		if pol != nil {
			return pol, true, nil
		}
		return nil, true, s.delegPolErr
	case pol != nil && s.delegPolBusy:
		return pol, true, nil
	}
	if claim {
		s.delegPolBusy = true
	}
	return nil, false, nil
}

// delegIn is SQL's IN list of the assigned tasks.
const delegIn = `(SELECT issue_id FROM delegation_assignments)`

// delegRows reads every task given an arm, and what came of it.
func (s *Service) delegRows(ctx context.Context, now time.Time) ([]*delegRow, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT a.issue_id, p.key || '-' || i.number, a.arm, a.policy, a.harness, a.risk, a.text_len, a.assigned_at,
			i.project_id, i.type, coalesce(i.resolved_at, 0), coalesce(st.category = 'done', 0)
		FROM delegation_assignments a JOIN issues i ON i.id = a.issue_id JOIN projects p ON p.id = i.project_id JOIN statuses st ON st.id = i.status_id
		ORDER BY a.assigned_at, a.issue_id`)
	if err != nil {
		return nil, err
	}
	var out []*delegRow
	by := map[int64]*delegRow{}
	byKey := map[string]*delegRow{}
	oldest := now.UnixMilli()
	for rows.Next() {
		r := &delegRow{severity: map[string]int{}, audit: map[string]int{}}
		if err := rows.Scan(&r.issue, &r.key, &r.arm, &r.policy, &r.harness, &r.risk, &r.textLen, &r.assigned, &r.project, &r.typ, &r.resolved, &r.done); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, r)
		by[r.issue], byKey[r.key] = r, r
		oldest = min(oldest, r.assigned)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(out) == 0 {
		return out, err
	}
	days := int((now.UnixMilli()-oldest)/(24*time.Hour).Milliseconds()) + 2
	tr, err := s.UsageTrends(ctx, SystemActor(), UsageQuery{Days: min(days, 365), User: "all", allTasks: true})
	if err != nil {
		return nil, err
	}
	for _, t := range tr.Tasks {
		if r := byKey[t.Key]; r != nil {
			r.usage, r.measured = t, t.CostUSD > 0
		}
	}
	rows, err = s.db.R.QueryContext(ctx, `WITH x AS (SELECT DISTINCT el.issue_id, p.id AS pid
				FROM external_links el JOIN pull_requests p ON el.kind = 'pull' AND (el.url = p.url OR (el.repo = p.repo COLLATE NOCASE AND el.number = p.number))
				WHERE el.issue_id IN `+delegIn+`)
		SELECT x.issue_id, x.pid, coalesce(f.severity, ''), count(f.id), (SELECT count(*) FROM escapes e WHERE e.intro_pr_id = x.pid)
		FROM x LEFT JOIN bot_findings f ON f.pr_id = x.pid AND f.state != 'withdrawn'
		GROUP BY x.issue_id, x.pid, f.severity`)
	if err != nil {
		return nil, err
	}
	seen := map[[2]int64]bool{}
	for rows.Next() {
		var id, pid int64
		var sev string
		var n, esc int
		if err := rows.Scan(&id, &pid, &sev, &n, &esc); err != nil {
			rows.Close()
			return nil, err
		}
		r := by[id]
		if r == nil {
			continue
		}
		if k := [2]int64{id, pid}; !seen[k] {
			seen[k] = true
			r.prs++
			r.escapes += float64(esc)
		}
		if n > 0 {
			r.findings += float64(n)
			r.severity[sev] += n
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.delegCount(ctx, `SELECT issue_id, state, count(*) FROM (SELECT DISTINCT w.issue_id, f.id, f.state
			FROM work_log w JOIN code_audit_findings f ON f.audit_id = w.audit_id
			WHERE w.kind = 'review' AND w.issue_id IN `+delegIn+`) GROUP BY issue_id, state`, func(id int64, k string, n int) {
		if r := by[id]; r != nil {
			r.audit[k] += n
		}
	}); err != nil {
		return nil, err
	}
	if err := s.delegCount(ctx, `SELECT target_id, 'fix', count(*) FROM issue_relations
		WHERE kind = 'follows' AND subkind = 'fix' AND target_id IN `+delegIn+` GROUP BY target_id
		UNION ALL SELECT origin_issue_id, 'filed', count(*) FROM issues WHERE origin_issue_id IN `+delegIn+` GROUP BY origin_issue_id`,
		func(id int64, k string, n int) {
			if r := by[id]; r != nil {
				if k == "fix" {
					r.fixes += float64(n)
				} else {
					r.filed += float64(n)
				}
			}
		}); err != nil {
		return nil, err
	}
	if err := s.delegCount(ctx, `SELECT issue_id, tier, count(*) FROM review_stakes WHERE issue_id IN `+delegIn+` GROUP BY issue_id, tier`,
		func(id int64, k string, _ int) {
			if r := by[id]; r != nil && delegTierRank(k) > delegTierRank(r.tier) {
				r.tier = k
			}
		}); err != nil {
		return nil, err
	}
	return out, nil
}

// delegCount reads rows of (issue id, label, count).
func (s *Service) delegCount(ctx context.Context, query string, f func(id int64, label string, n int)) error {
	rows, err := s.db.R.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id sql.NullInt64
		var k string
		var n int
		if err := rows.Scan(&id, &k, &n); err != nil {
			return err
		}
		if id.Valid {
			f(id.Int64, k, n)
		}
	}
	return rows.Err()
}

func delegTierRank(t string) int {
	switch t {
	case "high":
		return 4
	case "elevated":
		return 3
	case "normal":
		return 2
	case "":
		return 0
	}
	return 1
}

// delegValue is a row's value of an outcome, when it has one yet. Only a
// task whose usage Waypoint saw (an agent worked it) has any.
func delegValue(o *prepOutcome, r *delegRow, now time.Time) (float64, bool) {
	if !r.measured {
		return 0, false
	}
	age := now.UnixMilli() - r.assigned
	since := now.UnixMilli() - r.resolved
	switch o.Key {
	case "cost":
		return math.Log(r.cost()), r.done || age > delegWithin.Milliseconds()
	case "undone":
		if r.done && r.resolved > 0 && r.resolved-r.assigned <= delegWithin.Milliseconds() {
			return 0, true
		}
		return 1, age > delegWithin.Milliseconds()
	case "findings":
		return math.Log1p(r.findings), r.done && r.prs > 0
	case "findings_weighted":
		w := float64(3*r.severity["critical"] + 2*r.severity["high"] + r.severity["medium"])
		return math.Log1p(w), r.done && r.prs > 0
	case "rounds":
		return math.Log1p(float64(r.audit["fixed"] + r.audit["confirmed"])), r.done
	case "fixes":
		return math.Log1p(r.fixes), r.done && r.resolved > 0 && since > delegWithin.Milliseconds()
	case "escapes":
		return math.Log1p(r.escapes), r.done && r.prs > 0 && r.resolved > 0 && since > delegEscapesWithin.Milliseconds()
	}
	return 0, false
}

// delegObservations turns the drawn rows that have the outcome into
// observations, with what was known of each task before its draw as
// covariates (project, type, risk, the text's length, when).
func delegObservations(o *prepOutcome, arms []string, rows []*delegRow, now time.Time) ([]prepObs, []*delegRow) {
	var use []*delegRow
	var ys []float64
	for _, r := range rows {
		if r.policy != "thompson" {
			continue
		}
		if y, ok := delegValue(o, r, now); ok {
			use = append(use, r)
			ys = append(ys, y)
		}
	}
	n := len(use)
	label := func(f func(*delegRow) string) [][]float64 {
		v := make([]string, n)
		for i, r := range use {
			v[i] = f(r)
		}
		return prepDummies(v, prepLabelMin)
	}
	num := func(f func(*delegRow) float64) []float64 {
		v := make([]float64, n)
		for i, r := range use {
			v[i] = f(r)
		}
		return prepStandard(v)
	}
	projects := label(func(r *delegRow) string { return fmt.Sprint(r.project) })
	types := label(func(r *delegRow) string { return r.typ })
	risks := label(func(r *delegRow) string { return r.risk })
	text := num(func(r *delegRow) float64 { return math.Log1p(float64(r.textLen)) })
	when := num(func(r *delegRow) float64 { return float64(r.assigned) })
	obs := make([]prepObs, n)
	for i, r := range use {
		x := []float64{1}
		x = append(x, projects[i]...)
		x = append(x, types[i]...)
		x = append(x, risks[i]...)
		x = append(x, text[i], when[i])
		load := make([]float64, len(arms))
		if j := slices.Index(arms, r.arm); j >= 0 {
			load[j] = 1
		}
		age := max(float64(now.UnixMilli()-r.assigned)/float64((24*time.Hour).Milliseconds()), 0)
		obs[i] = prepObs{Y: ys[i], X: x, Arm: load, Age: age, W: 1}
	}
	return obs, use
}

// delegPolicyCompute works the estimate out from every row.
func (s *Service) delegPolicyCompute(ctx context.Context, now time.Time) (*delegPolicy, error) {
	rows, err := s.delegRows(ctx, now)
	if err != nil {
		return nil, err
	}
	return delegPolicyFrom(rows, now), nil
}

// delegPolicyFrom builds isolated per-harness estimates from rows (apart, for
// tests). Claude Code's estimate is returned at the root, and any non-Claude
// harness with drawn rows gets its own entry in byHarness so per-arm effects,
// guards, counts and Thompson draws never pool different harness instructions.
func delegPolicyFrom(rows []*delegRow, now time.Time) *delegPolicy {
	groups := map[string][]*delegRow{}
	for _, r := range rows {
		h := delegRowHarness(r)
		groups[h] = append(groups[h], r)
	}
	pol := delegPolicyFit(groups["claude"], now)
	pol.byHarness = map[string]*delegPolicy{"claude": pol}
	for h, hrows := range groups {
		if h == "claude" {
			continue
		}
		pol.byHarness[h] = delegPolicyFit(hrows, now)
	}
	return pol
}

// delegPolicyFit fits one harness's rows on their own.
func delegPolicyFit(rows []*delegRow, now time.Time) *delegPolicy {
	pol := &delegPolicy{at: now, blocked: map[string]string{}, rows: rows, byArm: map[string]int{}}
	for _, d := range delegArmDefs {
		if d.Key != delegArmNone {
			pol.arms = append(pol.arms, d.Key)
		}
	}
	for _, r := range rows {
		if r.policy == "thompson" && r.arm != delegArmNone && !slices.Contains(pol.arms, r.arm) {
			pol.arms = append(pol.arms, r.arm)
		}
	}
	obs, used := delegObservations(&delegPrimary, pol.arms, rows, now)
	pol.primary = fitPrepMix(pol.arms, obs, delegPrimary.Spread, nil)
	pol.measured = len(used)
	for _, r := range used {
		pol.byArm[r.arm]++
	}
	for i := range delegGuards {
		g := delegGuards[i]
		obs, used := delegObservations(&g, pol.arms, rows, now)
		gf := delegGuardFit{prepOutcome: g, fit: fitPrepMix(pol.arms, obs, g.Spread, pol.primary.W), tasks: len(used)}
		pol.guards = append(pol.guards, gf)
		for j, arm := range pol.arms {
			if _, out := pol.blocked[arm]; out || gf.fit.armN(j) < prepGuardMin {
				continue
			}
			if gf.fit.pWorse(j, g.Margin) > prepGuardP {
				mean, _ := gf.fit.effect(j)
				lo, hi := gf.fit.interval(j)
				pol.blocked[arm] = fmt.Sprintf("worse than nothing said on %s: %s", g.Label, prepEffectText(&g, mean, lo, hi))
			}
		}
	}
	fits := slices.Clone(pol.primary.Fits)
	for _, g := range pol.guards {
		fits = append(fits, g.fit.Fits...)
	}
	for _, f := range fits {
		f.sample()
	}
	return pol
}

// candidates are what a task may be given: nothing said, and every arm
// still drawn that isn't out. Their loads are on pol.arms.
func (p *delegPolicy) candidates(withBlocked bool) ([]string, [][]float64) {
	names := []string{delegArmNone}
	loads := [][]float64{make([]float64, len(p.arms))}
	for _, d := range delegArmDefs {
		j := slices.Index(p.arms, d.Key)
		if d.Key == delegArmNone || j < 0 || (!withBlocked && p.blocked[d.Key] != "") {
			continue
		}
		l := make([]float64, len(p.arms))
		l[j] = 1
		names, loads = append(names, d.Key), append(loads, l)
	}
	return names, loads
}

// best is the arm for a task that is no evidence: the likeliest best of
// those with prepGuardMin measured tasks, else nothing said.
func (p *delegPolicy) best(names []string, pbest []float64) int {
	at := 0
	for i, name := range names {
		j := slices.Index(p.arms, name)
		if i == 0 || j < 0 || p.primary.armN(j) < prepGuardMin {
			continue
		}
		if pbest[i] > pbest[at] {
			at = i
		}
	}
	return at
}

// delegDraw is a task's place in [0, 1) for this policy: fixed for the
// task, apart from the prep policy's, and nothing an agent can steer.
func delegDraw(issueID int64) float64 {
	h := sha256.Sum256(fmt.Appendf(nil, "delegation-policy/%d", issueID))
	return float64(binary.BigEndian.Uint64(h[:8])>>11) / (1 << 53)
}

// DelegationArm is the way of working a task was given.
type DelegationArm struct {
	Arm    string `json:"arm"`
	Policy string `json:"policy"` // thompson, best, excluded, mixed
	Text   string `json:"text,omitempty"`
}

func delegationArmOut(arm, policy, h string) *DelegationArm {
	return &DelegationArm{Arm: arm, Policy: policy, Text: delegArmText(arm, h)}
}

// delegHarnessOfSessionRow resolves the harness from an agent_sessions row
// (cli first, then agent). Both actor and review-round resolvers share this so
// their session-level precedence always agrees. Non-ErrNoRows read errors are
// returned so callers never misclassify a transient DB failure as "claude".
func (s *Service) delegHarnessOfSessionRow(ctx context.Context, q queryer, sessionID int64) (string, error) {
	if sessionID == 0 {
		return "", nil
	}
	var cli, agent string
	err := q.QueryRowContext(ctx, `SELECT coalesce(cli, ''), coalesce(agent, '') FROM agent_sessions WHERE id = ?`, sessionID).Scan(&cli, &agent)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if h := classifyDelegCLI(cli); h != "" {
		return h, nil
	}
	return classifyDelegAgent(agent), nil
}

// delegHarnessForActor resolves positive harness evidence for an actor from
// its session row (cli, then agent), falling back to AgentEnv and Agent
// identity. An unrecognized non-empty Agent or AgentEnv (other than the bare
// "mcp" transport label) resolves to "other" so unknown non-Claude vendors get
// generic non-Claude guidance. Returns "" when the actor carries no harness
// evidence, matching delegHarnessForSession so evidence-free callers never
// mark another harness's row 'mixed'.
func (s *Service) delegHarnessForActor(ctx context.Context, q queryer, a *Actor) (string, error) {
	if a == nil {
		return "", nil
	}
	h, err := s.delegHarnessOfSessionRow(ctx, q, a.Session)
	if err != nil {
		return "", err
	}
	if h != "" {
		return h, nil
	}
	if h := classifyDelegAgent(a.AgentEnv); h != "" {
		return h, nil
	}
	if h := classifyDelegAgent(a.Agent); h != "" {
		return h, nil
	}
	// A named agent or agent-shell environment we do not recognize counts as a
	// generic non-Claude harness rather than Claude Code; exclude the bare
	// "mcp" transport label, which carries no harness identity.
	if ag := strings.TrimSpace(a.Agent); ag != "" && !strings.EqualFold(ag, "mcp") {
		return "other", nil
	}
	if env := strings.TrimSpace(a.AgentEnv); env != "" && !strings.EqualFold(env, "mcp") {
		return "other", nil
	}
	return "", nil
}

// delegHarnessForSession resolves the harness for a review round from its
// session row, falling back to the issue's claimed_by identity and then to the
// latest agent_runs row (for session-less rounds after shipping clears
// claimed_by). Returns "" when no positive evidence identifies the caller's
// harness, so callers can fall back to the task's stored draw harness without
// mislabeling non-Claude rows as 'mixed'.
func (s *Service) delegHarnessForSession(ctx context.Context, q queryer, sessionID, issueID int64) (string, error) {
	h, err := s.delegHarnessOfSessionRow(ctx, q, sessionID)
	if err != nil {
		return "", err
	}
	if h != "" {
		return h, nil
	}
	if issueID != 0 {
		var claimedBy string
		err := q.QueryRowContext(ctx, `SELECT coalesce(claimed_by, '') FROM issues WHERE id = ?`, issueID).Scan(&claimedBy)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		if err != nil {
			claimedBy = ""
		}
		var runCLI, runAgent string
		runErr := q.QueryRowContext(ctx, `SELECT coalesce(s.cli, ''), coalesce(r.agent, '')
			FROM agent_runs r LEFT JOIN agent_sessions s ON s.id = r.session_id
			WHERE r.issue_id = ? ORDER BY r.id DESC LIMIT 1`, issueID).Scan(&runCLI, &runAgent)
		if runErr != nil && !errors.Is(runErr, sql.ErrNoRows) {
			return "", runErr
		}
		// When the latest run matches the active claim, prefer its session CLI
		// over the raw claimed_by agent/model name so CLI-over-agent precedence
		// (e.g. gemini-cli running google/gemini-2.5-pro, or antigravity with
		// anthropic/claude-code) agrees with delegHarnessForActor.
		if trimmedClaim := strings.TrimSpace(claimedBy); trimmedClaim != "" {
			if runErr == nil && strings.EqualFold(strings.TrimSpace(runAgent), trimmedClaim) {
				if h := classifyDelegCLI(runCLI); h != "" {
					return h, nil
				}
			}
			if h := classifyDelegAgent(trimmedClaim); h != "" {
				return h, nil
			}
		}
		if runErr == nil {
			if h := classifyDelegCLI(runCLI); h != "" {
				return h, nil
			}
			if h := classifyDelegAgent(runAgent); h != "" {
				return h, nil
			}
		}
	}
	return "", nil
}

type delegAssignmentRow struct {
	arm     string
	policy  string
	harness string
}

// delegAssignmentOf reads the task's stored delegation_assignments row, nil when it has none.
func (s *Service) delegAssignmentOf(ctx context.Context, q queryer, issueID int64) (*delegAssignmentRow, error) {
	var row delegAssignmentRow
	err := q.QueryRowContext(ctx, `SELECT arm, policy, harness FROM delegation_assignments WHERE issue_id = ?`, issueID).Scan(&row.arm, &row.policy, &row.harness)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// delegUsageSeen says whether Waypoint sees the agent's usage: its
// person's machines sent some lately. Another's work tells nothing.
func (s *Service) delegUsageSeen(ctx context.Context, a *Actor) bool {
	if a == nil || a.User == nil {
		return false
	}
	var ok bool
	if err := s.db.R.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM usage_hours WHERE user_id = ? AND hour >= ?)`,
		a.User.ID, s.now().Add(-delegUsageWithin).UnixMilli()).Scan(&ok); err != nil {
		return false
	}
	return ok
}

// markDelegationMixed transitions a thompson assignment to 'mixed' through
// Service.write and emits an event when the row actually changes, so
// cross-harness takeovers never mutate outside Service.write. A resolved task's
// trial window is closed (its outcome is measured up to resolved_at), so a
// later access from another harness (a follow-up claim, a post-resolution
// review round) is not a takeover and leaves the row alone; reopening clears
// resolved_at. It reports whether the row changed.
func (s *Service) markDelegationMixed(ctx context.Context, actor *Actor, issueID int64, storedHarness, callerHarness string) (bool, error) {
	if actor == nil {
		actor = SystemActor()
	}
	changed := false
	err := s.write(ctx, actor, func(t *tx) error {
		res, err := t.ExecContext(ctx, `UPDATE delegation_assignments SET policy = 'mixed' WHERE issue_id = ? AND policy = 'thompson'
			AND NOT EXISTS (SELECT 1 FROM issues WHERE id = delegation_assignments.issue_id AND resolved_at IS NOT NULL)`, issueID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			changed = true
			var projectID int64
			_ = t.QueryRowContext(ctx, `SELECT project_id FROM issues WHERE id = ?`, issueID).Scan(&projectID)
			t.emit(&Event{
				Kind:      "delegation.mixed",
				ProjectID: projectID,
				IssueID:   issueID,
				Field:     "policy",
				Old:       "thompson",
				New:       "mixed",
				Data:      map[string]any{"stored_harness": storedHarness, "caller_harness": callerHarness},
			})
		}
		return nil
	})
	return changed, err
}

// delegationArm is the task's way of working for an agent taking it,
// drawn the first time and kept. A task whose risk is high is given
// nothing said; an agent whose usage isn't seen, the best arm. If a task
// drawn on one harness is later accessed by another harness, the stored row
// keeps its original draw harness (never flipping on alternating calls) and
// marks a thompson row 'mixed' so per-harness estimates never mix treatments
// without inflating high-risk exclusions (WP-2260).
func (s *Service) delegationArm(ctx context.Context, a *Actor, i *Issue, via string) (*DelegationArm, error) {
	h, err := s.delegHarnessForActor(ctx, s.db.R, a)
	if err != nil {
		return nil, err
	}
	if row, err := s.delegAssignmentOf(ctx, s.db.R, i.ID); err != nil || row != nil {
		if err != nil {
			return nil, err
		}
		if stored, mismatch := delegHarnessMismatch(row.harness, h); mismatch && row.policy == "thompson" {
			changed, uerr := s.markDelegationMixed(ctx, a, i.ID, stored, h)
			if uerr != nil {
				return nil, uerr
			}
			if changed {
				row.policy = "mixed"
			} else if row, err = s.delegAssignmentOf(ctx, s.db.R, i.ID); err != nil {
				return nil, err
			} else if row == nil {
				return nil, nil
			}
		}
		return delegationArmOut(row.arm, row.policy, delegRenderHarness(h, row.harness)), nil
	}
	if i.ClaimedAt == nil || s.now().Sub(*i.ClaimedAt) > delegClaimFresh {
		return nil, nil
	}
	r, err := s.issueRiskByID(ctx, s.db.R, SystemActor(), i.ID)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, errors.New("no risk for the task")
	}
	storeHarness := cmp(h, "unknown")
	risk := r.Level
	arm, policy, propensity := delegArmNone, "excluded", 1.0
	shares := map[string]float64{}
	if risk != "high" {
		pol, err := s.delegPolicyNow(ctx)
		if err != nil {
			return nil, err
		}
		hpol := pol.forHarness(storeHarness)
		names, loads := hpol.candidates(false)
		pb := hpol.primary.pBest(loads)
		sh := prepShares(pb, nil)
		for n, name := range names {
			shares[name] = math.Round(sh[n]*1e4) / 1e4
		}
		if s.delegUsageSeen(ctx, a) {
			at := prepPick(sh, delegDraw(i.ID))
			arm, policy, propensity = names[at], "thompson", sh[at]
		} else {
			arm, policy = names[hpol.best(names, pb)], "best"
		}
	}
	raw, _ := json.Marshal(shares)
	writeActor := a
	if writeActor == nil {
		writeActor = SystemActor()
	}
	var got *DelegationArm
	if err := s.write(ctx, writeActor, func(t *tx) error {
		prev, err := s.delegAssignmentOf(ctx, t, i.ID)
		if err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO delegation_assignments(issue_id, arm, policy, propensity, shares, risk, text_len, via, assigned_at, harness)
			VALUES (?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(issue_id) DO UPDATE SET
				policy = CASE WHEN delegation_assignments.policy = 'thompson'
					AND delegation_assignments.harness != 'unknown'
					AND excluded.harness != 'unknown'
					AND coalesce(nullif(delegation_assignments.harness, ''), 'claude') != excluded.harness
					AND NOT EXISTS (SELECT 1 FROM issues WHERE id = delegation_assignments.issue_id AND resolved_at IS NOT NULL)
				THEN 'mixed' ELSE delegation_assignments.policy END`,
			i.ID, arm, policy, propensity, string(raw), risk, prepTextLen(i), via, s.nowMS(), storeHarness); err != nil {
			return err
		}
		row, err := s.delegAssignmentOf(ctx, t, i.ID)
		if err != nil {
			return err
		}
		if prev != nil && prev.policy == "thompson" && row != nil && row.policy == "mixed" {
			if stored, mismatch := delegHarnessMismatch(prev.harness, h); mismatch {
				t.emit(&Event{
					Kind:      "delegation.mixed",
					ProjectID: i.ProjectID,
					IssueID:   i.ID,
					Field:     "policy",
					Old:       "thompson",
					New:       "mixed",
					Data:      map[string]any{"stored_harness": stored, "caller_harness": h},
				})
			}
		}
		if row != nil {
			got = delegationArmOut(row.arm, row.policy, delegRenderHarness(h, row.harness))
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return got, nil
}

// delegationRoundLine is a pure read of what a review round's prompt adds for
// the task's arm ("" for none or no arm), adapted to the reviewing session's
// harness via delegRenderHarness (positive session evidence, else the task's
// stored draw harness, defaulting unattributed rows to Claude Code).
func (s *Service) delegationRoundLine(ctx context.Context, issueID, sessionID int64) string {
	h, err := s.delegHarnessForSession(ctx, s.db.R, sessionID, issueID)
	if err != nil {
		s.log.WarnContext(ctx, "delegation: resolve review-round harness", "issue", issueID, "session", sessionID, "err", err)
		h = ""
	}
	row, err := s.delegAssignmentOf(ctx, s.db.R, issueID)
	if err != nil || row == nil {
		return ""
	}
	return delegArmRound(row.arm, delegRenderHarness(h, row.harness))
}

// recordDelegationRoundHarness marks a thompson assignment 'mixed' via
// Service.write when positive evidence shows a review round is running on a
// different harness than the original draw. Called from planFromFindings
// alongside setRoundPrompt so prompt reads stay side-effect free.
func (s *Service) recordDelegationRoundHarness(ctx context.Context, issueID, sessionID int64) error {
	h, err := s.delegHarnessForSession(ctx, s.db.R, sessionID, issueID)
	if err != nil || h == "" {
		return err
	}
	row, err := s.delegAssignmentOf(ctx, s.db.R, issueID)
	if err != nil || row == nil {
		return err
	}
	if stored, mismatch := delegHarnessMismatch(row.harness, h); mismatch && row.policy == "thompson" {
		_, err := s.markDelegationMixed(ctx, SystemActor(), issueID, stored, h)
		return err
	}
	return nil
}

// DelegationArmReport is one arm's figures.
type DelegationArmReport struct {
	Arm   string `json:"arm"`
	Label string `json:"label"`
	// Share of new tasks; PBest before guards took any out.
	Share float64 `json:"share"`
	PBest float64 `json:"p_best"`
	// Drawn: tasks given it at random; Measured: of them, with the primary
	// outcome; N what they count for now, aged.
	Drawn    int     `json:"drawn"`
	Measured int     `json:"measured"`
	N        float64 `json:"n"`
	// Effect on cost against nothing said (log; -0.1 is about 10% less),
	// its 90% interval, and as text.
	Effect       float64 `json:"effect"`
	Lo           float64 `json:"lo"`
	Hi           float64 `json:"hi"`
	Text         string  `json:"text,omitempty"`
	Inconclusive bool    `json:"inconclusive,omitempty"`
	Out          string  `json:"out,omitempty"`
	DelegationFigures
}

// DelegationFigures describe tasks of an arm as they came out (drawn ones
// with usage seen): no covariates taken out.
type DelegationFigures struct {
	CostMedian float64 `json:"cost_median"`
	CostMean   float64 `json:"cost_mean"`
	// CostShare: of their cost, the share by model family and main thread
	// or subagents ("opus", "haiku/sub").
	CostShare   map[string]float64 `json:"cost_share"`
	Subagents   float64            `json:"subagents_median"`
	ToolCalls   float64            `json:"tool_calls_median"`
	Compactions float64            `json:"compactions_mean"`
	AvgContext  float64            `json:"avg_context_median"`
	Done        int                `json:"done"`
	DoneIn14    int                `json:"done_in_14_days"`
	HoursToDone float64            `json:"hours_to_done_median"`
	PRs         int                `json:"prs"`
	Findings    map[string]int     `json:"findings"` // review findings by severity
	Audit       map[string]int     `json:"audit"`    // review rounds' audit findings by verdict
	Fixes       int                `json:"fix_tasks"`
	Filed       int                `json:"filed"`
	Escapes     int                `json:"escapes"`
	Tiers       map[string]int     `json:"stakes"` // tasks by their rounds' highest stakes tier
}

// DelegationGuard is one guard's figures for one arm.
type DelegationGuard struct {
	Guard        string  `json:"guard"`
	Label        string  `json:"label"`
	Arm          string  `json:"arm"`
	N            float64 `json:"n"`
	Lo           float64 `json:"lo"`
	Hi           float64 `json:"hi"`
	Text         string  `json:"text"`
	Worse        float64 `json:"p_worse"`
	Inconclusive bool    `json:"inconclusive,omitempty"`
}

// DelegationReport is the delegation policy and what came of it.
type DelegationReport struct {
	At        time.Time                    `json:"at"`
	Outcome   string                       `json:"outcome"`
	Given     int                          `json:"given"`           // tasks given an arm
	Excluded  int                          `json:"excluded"`        // high risk: nothing said
	Best      int                          `json:"best"`            // usage not seen: the best arm
	Mixed     int                          `json:"mixed,omitempty"` // cross-harness takeover: kept out of estimates
	Spread    float64                      `json:"spread"`
	Arms      []DelegationArmReport        `json:"arms"`
	Guards    []DelegationGuard            `json:"guards"`
	ByHarness map[string]*DelegationReport `json:"by_harness,omitempty"`
}

// DelegationPolicy reports the policy (wp report behavior delegation): every
// person's tasks, in sums, so admins only.
func (s *Service) DelegationPolicy(ctx context.Context, actor *Actor) (*DelegationReport, error) {
	if err := actor.Need(PermUsageRead); err != nil {
		return nil, err
	}
	if !actor.IsAdmin() {
		return nil, forbidden("the delegation policy sums every person's usage: admins only")
	}
	p, err := s.delegPolicyNow(ctx)
	if err != nil {
		return nil, err
	}
	return p.report(s.now()), nil
}

func (p *delegPolicy) report(now time.Time) *DelegationReport {
	rep := &DelegationReport{At: p.at, Outcome: delegPrimary.Label, Spread: p.primary.sigma(), Arms: []DelegationArmReport{}, Guards: []DelegationGuard{}}
	drawn := map[string][]*delegRow{}
	for _, r := range p.rows {
		rep.Given++
		switch r.policy {
		case "excluded":
			rep.Excluded++
		case "best":
			rep.Best++
		case "mixed":
			rep.Mixed++
		case "thompson":
			drawn[r.arm] = append(drawn[r.arm], r)
		}
	}
	allNames, allLoads := p.candidates(true)
	pb := p.primary.pBest(allLoads)
	names, loads := p.candidates(false)
	shares := prepShares(p.primary.pBest(loads), nil)
	k := len(p.arms)
	add := func(arm string, j int) {
		a := DelegationArmReport{Arm: arm, Label: delegArmLabel(arm), Drawn: len(drawn[arm]), Measured: p.byArm[arm], N: p.primary.armN(j),
			Out: p.blocked[arm], DelegationFigures: delegFigures(drawn[arm], now)}
		if arm != delegArmNone {
			a.Effect, _ = p.primary.effect(j)
			a.Lo, a.Hi = p.primary.interval(j)
			a.Text = prepEffectText(&delegPrimary, a.Effect, a.Lo, a.Hi)
			a.Inconclusive = delegInconclusiveNote(a.N, a.Lo, a.Hi) != ""
			if _, ok := delegArmDef0(arm); !ok && a.Out == "" {
				a.Out = "no longer drawn"
			}
		}
		if n := slices.Index(allNames, arm); n >= 0 {
			a.PBest = pb[n]
		}
		if n := slices.Index(names, arm); n >= 0 {
			a.Share = shares[n]
		}
		rep.Arms = append(rep.Arms, a)
	}
	add(delegArmNone, k)
	for j, arm := range p.arms {
		add(arm, j)
	}
	for _, g := range p.guards {
		for j, arm := range p.arms {
			if g.fit.armN(j) == 0 {
				continue
			}
			mean, _ := g.fit.effect(j)
			lo, hi := g.fit.interval(j)
			o := g.prepOutcome
			n := g.fit.armN(j)
			worse := g.fit.pWorse(j, g.Margin)
			inconclusive := n < prepGuardMin || (lo <= 0 && hi >= 0 && worse < prepGuardP)
			rep.Guards = append(rep.Guards, DelegationGuard{Guard: g.Key, Label: g.Label, Arm: arm, N: n,
				Lo: lo, Hi: hi, Text: prepEffectText(&o, mean, lo, hi), Worse: worse, Inconclusive: inconclusive})
		}
	}
	for h, sub := range p.byHarness {
		if h == "claude" || sub == nil || sub == p {
			continue
		}
		if rep.ByHarness == nil {
			rep.ByHarness = map[string]*DelegationReport{}
		}
		rep.ByHarness[h] = sub.report(now)
	}
	return rep
}

// delegFigures sums an arm's tasks as they came out.
func delegFigures(rows []*delegRow, now time.Time) DelegationFigures {
	f := DelegationFigures{CostShare: map[string]float64{}, Findings: map[string]int{}, Audit: map[string]int{}, Tiers: map[string]int{}}
	var costs, subs, tools, comps, ctxs, hours []float64
	var total float64
	for _, r := range rows {
		if r.done {
			f.Done++
			if r.resolved > 0 && r.resolved-r.assigned <= delegWithin.Milliseconds() {
				f.DoneIn14++
			}
			if r.resolved >= r.assigned {
				hours = append(hours, float64(r.resolved-r.assigned)/float64(time.Hour.Milliseconds()))
			}
		}
		f.PRs += r.prs
		for k, n := range r.severity {
			f.Findings[k] += n
		}
		for k, n := range r.audit {
			f.Audit[k] += n
		}
		f.Fixes += int(r.fixes)
		f.Filed += int(r.filed)
		f.Escapes += int(r.escapes)
		if r.tier != "" {
			f.Tiers[r.tier]++
		}
		if !r.measured {
			continue
		}
		costs = append(costs, r.cost())
		subs = append(subs, float64(r.usage.Subagents))
		tools = append(tools, float64(r.usage.ToolCalls))
		comps = append(comps, float64(r.usage.Compactions))
		if r.usage.AvgContext != nil {
			ctxs = append(ctxs, *r.usage.AvgContext)
		}
		for k, c := range r.usage.CostBy {
			f.CostShare[k] += c
			total += c
		}
	}
	if total > 0 {
		for k := range f.CostShare {
			f.CostShare[k] = math.Round(f.CostShare[k]/total*1e4) / 1e4
		}
	}
	if len(costs) > 0 {
		f.CostMedian, f.CostMean = median(costs), mean(costs)
		f.Subagents, f.ToolCalls, f.Compactions = median(subs), median(tools), mean(comps)
	}
	if len(ctxs) > 0 {
		f.AvgContext = median(ctxs)
	}
	if len(hours) > 0 {
		f.HoursToDone = median(hours)
	}
	return f
}

// String is the report as wp report behavior delegation prints it: figures, no
// verdict.
func (r *DelegationReport) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "How agents are told to delegate (WP-1262), decided on %s, as of %s:\n", r.Outcome, r.At.Format("2006-01-02 15:04"))
	mixed := ""
	if r.Mixed > 0 {
		mixed = fmt.Sprintf(", %d mixed-harness", r.Mixed)
	}
	fmt.Fprintf(&b, "  %d tasks given an arm: %d excluded (high risk: nothing said), %d the best arm (usage not seen)%s; the rest drawn.\n", r.Given, r.Excluded, r.Best, mixed)
	if r.Spread > 0 {
		fmt.Fprintf(&b, "  One task's cost varies by a factor of %.1f once covariates are out.\n", math.Exp(r.Spread))
	}
	for _, a := range r.Arms {
		fmt.Fprintf(&b, "\n  %s (%s): %.0f%% of new tasks, best with probability %.2f; %d drawn, %d measured (count as %.0f)\n",
			a.Arm, a.Label, a.Share*100, a.PBest, a.Drawn, a.Measured, a.N)
		if a.Text != "" {
			if note := delegInconclusiveNote(a.N, a.Lo, a.Hi); note != "" {
				fmt.Fprintf(&b, "    cost against nothing said: %s — inconclusive (%s)\n", a.Text, note)
			} else {
				fmt.Fprintf(&b, "    cost against nothing said: %s\n", a.Text)
			}
		}
		if a.Out != "" {
			fmt.Fprintf(&b, "    out: %s\n", a.Out)
		}
		f := a.DelegationFigures
		if a.Measured > 0 || f.CostMedian > 0 {
			fmt.Fprintf(&b, "    cost median $%.2f, mean $%.2f; by model: %s\n", f.CostMedian, f.CostMean, delegShareText(f.CostShare))
			fmt.Fprintf(&b, "    medians: %.0f subagents, %.0f tool calls, %.0fk context; compactions %.1f per task\n",
				f.Subagents, f.ToolCalls, f.AvgContext/1000, f.Compactions)
		}
		if a.Drawn > 0 {
			fmt.Fprintf(&b, "    %d done (%d within 14 days, median %.1f h); %d pull requests, review findings %s; audit findings %s\n",
				f.Done, f.DoneIn14, f.HoursToDone, f.PRs, delegCountText(f.Findings), delegCountText(f.Audit))
			fmt.Fprintf(&b, "    %d follow-up fix tasks, %d tasks filed from them, %d escapes; stakes %s\n", f.Fixes, f.Filed, f.Escapes, delegCountText(f.Tiers))
		}
	}
	if len(r.Guards) > 0 {
		b.WriteString("\n  Guards, against nothing said (an arm is out at 0.975 on 20 tasks):\n")
		for _, g := range r.Guards {
			if g.Inconclusive {
				note := delegInconclusiveNote(g.N, g.Lo, g.Hi)
				if note == "" {
					note = fmt.Sprintf("n=%.0f", g.N)
				}
				fmt.Fprintf(&b, "    %-8s %-65s %s — inconclusive (%s; p_worse=%.2f)\n", g.Arm, g.Label, g.Text, note, g.Worse)
				continue
			}
			fmt.Fprintf(&b, "    %-8s %-65s %s, worse with probability %.2f (%.0f tasks)\n", g.Arm, g.Label, g.Text, g.Worse, g.N)
		}
	}
	if len(r.ByHarness) > 0 {
		harnesses := make([]string, 0, len(r.ByHarness))
		for h := range r.ByHarness {
			harnesses = append(harnesses, h)
		}
		slices.Sort(harnesses)
		for _, h := range harnesses {
			fmt.Fprintf(&b, "\n--- Harness: %s ---\n%s", h, r.ByHarness[h].String())
		}
	}
	return b.String()
}

func delegInconclusiveNote(n, lo, hi float64) string {
	small := n < prepGuardMin
	crosses := lo <= 0 && hi >= 0
	nText := fmt.Sprintf("%.0f", n)
	if small && math.Round(n) >= prepGuardMin {
		nText = fmt.Sprintf("%.1f", math.Floor(n*10)/10)
	}
	switch {
	case small && crosses:
		return fmt.Sprintf("n=%s < %.0f, CI crosses 0", nText, prepGuardMin)
	case small:
		return fmt.Sprintf("n=%s < %.0f", nText, prepGuardMin)
	case crosses:
		return "CI crosses 0"
	default:
		return ""
	}
}

func delegShareText(m map[string]float64) string {
	if len(m) == 0 {
		return "none seen"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(x, y string) int {
		if m[x] != m[y] {
			if m[x] > m[y] {
				return -1
			}
			return 1
		}
		return strings.Compare(x, y)
	})
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s %.1f%%", k, m[k]*100)
	}
	return strings.Join(parts, ", ")
}

func delegCountText(m map[string]int) string {
	if len(m) == 0 {
		return "none"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s %d", k, m[k])
	}
	return strings.Join(parts, ", ")
}
