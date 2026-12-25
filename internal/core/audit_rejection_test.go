package core

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
)

type rejectionEnv struct {
	*agentEnv
	audit    int64
	sessions int
}

// newRejectionEnv is an audit of a pull request with three findings, found by
// model.
func newRejectionEnv(t *testing.T, model string) *rejectionEnv {
	t.Helper()
	ae := newAgentEnv(t)
	ae.prHook("opened", ForgePR{Number: 7, Title: "Export the board", HeadRef: "export", HeadSHA: "abc1234def", HeadRepo: "me/app", Author: ae.admin.User.Username})
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{PRID: ae.pr(7).ID, Via: "web"})
	if err != nil {
		t.Fatal(err)
	}
	ae.work()
	claim := ae.take()
	ae.finish(claim.ID, "done", auditResult("Read it.",
		map[string]any{"title": "One", "path": "a.go", "line": 1, "severity": "P1", "problem": "x"},
		map[string]any{"title": "Two", "path": "b.go", "line": 2, "severity": "P1", "problem": "y"},
		map[string]any{"title": "Three", "path": "c.go", "line": 3, "severity": "P1", "problem": "z"},
	), "")
	ae.work()
	ae.exec(`UPDATE code_audits SET model = ? WHERE id = ?`, model, a.ID)
	return &rejectionEnv{agentEnv: ae, audit: a.ID}
}

func (ae *agentEnv) exec(q string, args ...any) {
	ae.t.Helper()
	if _, err := ae.s.db.W.Exec(q, args...); err != nil {
		ae.t.Fatal(err)
	}
}

func (re *rejectionEnv) session(model, effort string) *Actor {
	re.t.Helper()
	re.sessions++
	res, err := re.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, model, started_at, last_seen_at) VALUES (?, 'devhost', ?, ?, 5, 5)`, re.admin.User.ID, fmt.Sprintf("cli-%d", re.sessions), model)
	if err != nil {
		re.t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	if effort != "" {
		re.exec(`INSERT INTO session_observed(session_id, at, kind, value, source) VALUES (?, 6, 'effort', ?, 'test')`, id, effort)
	}
	ag := *re.admin
	ag.Agent, ag.Session = "claude", id
	return &ag
}

func (re *rejectionEnv) reject(actor *Actor, n int, evidence string) error {
	_, err := re.s.MarkAuditFindings(re.ctx, actor, MarkFindings{IDs: []string{re.id(n)}, State: "rejected", Note: "wrong", Evidence: evidence})
	return err
}

func (re *rejectionEnv) id(n int) string { return fmt.Sprintf("%d.%d", re.audit, n) }

func (re *rejectionEnv) finding(n int) CodeAuditFinding {
	re.t.Helper()
	return re.agentEnv.audit(re.audit).Findings[n-1]
}

func TestHaikuSessionCannotRejectSonnetsFinding(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	err := re.reject(re.session("claude-haiku-5-5", "high"), 1, "a.go:1 holds the lock")
	if err == nil || !strings.Contains(err.Error(), "haiku 5.5 (high) can't reject") || !strings.Contains(err.Error(), "found by sonnet") || !strings.Contains(err.Error(), "wp audit mark "+re.id(1)+" confirmed --issue KEY") {
		t.Fatalf("err = %v", err)
	}
	if f := re.finding(1); f.State != "open" {
		t.Errorf("state = %s", f.State)
	}
}

func TestSessionOfUnknownModelCannotReject(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	err := re.reject(re.session("", ""), 1, "a.go:1")
	if err == nil || !strings.Contains(err.Error(), "doesn't know which model this session runs") {
		t.Fatalf("err = %v", err)
	}
}

func TestRejectingEffortIsComparedOnlyOnceAuditsRecordTheFinders(t *testing.T) {
	re := newRejectionEnv(t, "claude-sonnet-5-5")
	// Audits record no effort, so the finder's is unknown and counts as equal:
	// the effort comparison is in the strength package's tests.
	if err := re.reject(re.session("claude-sonnet-5-5", "low"), 1, "a.go:1"); err != nil {
		t.Fatalf("equal model, unknown finder effort: %v", err)
	}
	if err := re.reject(re.session("claude-sonnet-5", "max"), 2, "b.go:2"); err == nil || !strings.Contains(err.Error(), "sonnet 5.0 (max) can't reject") {
		t.Fatalf("older sonnet: %v", err)
	}
}

func TestEqualOrStrongerRejectsWithEvidenceAndKeepsIt(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	if err := re.reject(re.session("claude-opus-5-5", "high"), 1, "  a.go:1 holds the lock  "); err != nil {
		t.Fatal(err)
	}
	f := re.finding(1)
	if f.State != "rejected" || f.Evidence != "a.go:1 holds the lock" || f.DecidedModel != "claude-opus-5-5" || f.DecidedEffort != "high" || !strings.HasPrefix(f.DecidedStrength, "at_least: ") {
		t.Errorf("finding = %+v", f)
	}
	if err := re.reject(re.session("claude-sonnet-5-5", ""), 2, "b.go:2"); err != nil {
		t.Errorf("an equal one: %v", err)
	}
}

func TestRejectionNeedsEvidence(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	for _, ev := range []string{"", "  \n"} {
		err := re.reject(re.session("claude-opus-5-5", ""), 1, ev)
		if err == nil || !strings.Contains(err.Error(), "--evidence") {
			t.Errorf("evidence %q: %v", ev, err)
		}
	}
	if err := re.reject(re.session("claude-opus-5-5", ""), 1, strings.Repeat("é", 4001)); err == nil || !strings.Contains(err.Error(), "at most 4000") {
		t.Errorf("long evidence: %v", err)
	}
}

func TestPersonRejectsWithoutEvidenceOrStrength(t *testing.T) {
	re := newRejectionEnv(t, "claude/opus")
	if err := re.reject(re.admin, 1, ""); err != nil {
		t.Fatal(err)
	}
	if f := re.finding(1); f.State != "rejected" || f.DecidedModel != "" || f.DecidedStrength != "" {
		t.Errorf("finding = %+v", f)
	}
}

func TestRoundsOwnJobRejectsWithoutStrengthOrEvidence(t *testing.T) {
	re := newRejectionEnv(t, "claude/opus")
	res, err := re.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, input, timeout, created_at) VALUES (?, 'agent', '{"model":"haiku"}', 60, 0)`, re.admin.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	job, _ := res.LastInsertId()
	if res, err := re.s.db.W.Exec(`UPDATE babysits SET job_id = ?, ended_at = NULL WHERE pr_id = ?`, job, re.pr(7).ID); err != nil {
		t.Fatal(err)
	} else if n, _ := res.RowsAffected(); n == 0 {
		re.exec(`INSERT INTO babysits(pr_id, job_id, owner_id, created_at, updated_at) VALUES (?, ?, ?, 0, 0)`, re.pr(7).ID, job, re.admin.User.ID)
	}
	ag := *re.admin
	ag.Agent, ag.RunnerJob = "claude", job
	if err := re.reject(&ag, 1, ""); err != nil {
		t.Fatalf("the round's own job: %v", err)
	}
}

func TestSessionRejectsItsOwnRoundsFindings(t *testing.T) {
	re := newRejectionEnv(t, "claude/opus")
	ag := re.session("claude-haiku-5-5", "")
	var project string
	if err := re.s.db.R.QueryRow(`SELECT key FROM projects LIMIT 1`).Scan(&project); err != nil {
		t.Fatal(err)
	}
	task := re.issue(re.admin, IssueInput{Project: project, Title: "The task"})
	res, err := re.s.db.W.Exec(`INSERT INTO work_log(kind, issue_id, session_id, state, created_at, updated_at, audit_id) VALUES ('review', ?, ?, 'running', 0, 0, ?)`, task.ID, ag.Session, re.audit)
	if err != nil {
		t.Fatal(err)
	}
	round, _ := res.LastInsertId()
	re.exec(`UPDATE code_audits SET request_key = ? WHERE id = ?`, "review-round:"+strconv.FormatInt(round, 10), re.audit)
	if err := re.reject(ag, 1, ""); err != nil {
		t.Fatalf("a session's own round: %v", err)
	}
	if err := re.reject(re.session("claude-haiku-5-5", ""), 2, "b.go:2"); err == nil || !strings.Contains(err.Error(), "haiku 5.5 can't reject "+re.id(2)+", found by opus") {
		t.Errorf("another session rejected the round's finding: %v", err)
	}
}

func TestRejectionOfUnrankedModelSaysWhichModel(t *testing.T) {
	re := newRejectionEnv(t, "claude/haiku")
	err := re.reject(re.session("deepseek-4.1", ""), 1, "a.go:1")
	if err == nil || !strings.Contains(err.Error(), "Waypoint doesn't rank deepseek-4.1, the model this session runs, so it can't reject") {
		t.Fatalf("err = %v", err)
	}
}

func TestEvidenceGoesOnlyWithARejection(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	_, err := re.s.MarkAuditFindings(re.ctx, re.admin, MarkFindings{IDs: []string{re.id(1)}, State: "confirmed", Evidence: "a.go:1"})
	if err == nil || !strings.Contains(err.Error(), "evidence goes with a rejection") {
		t.Fatalf("err = %v", err)
	}
}

func TestEvidenceOfExactlyTheLimit(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	if err := re.reject(re.session("claude-opus-5-5", ""), 1, strings.Repeat("é", 4000)); err != nil {
		t.Fatal(err)
	}
	if f := re.finding(1); len([]rune(f.Evidence)) != 4000 {
		t.Errorf("evidence kept %d characters", len([]rune(f.Evidence)))
	}
}

func TestRejectingAFindingThatIsNotThere(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	_, err := re.s.MarkAuditFindings(re.ctx, re.session("claude-opus-5-5", ""), MarkFindings{IDs: []string{re.id(9)}, State: "rejected", Note: "wrong", Evidence: "x.go:1"})
	if err == nil || !strings.Contains(err.Error(), "finding "+re.id(9)) {
		t.Fatalf("err = %v", err)
	}
}

func TestReopeningOrConfirmingClearsTheRejectionsRecord(t *testing.T) {
	re := newRejectionEnv(t, "claude/sonnet")
	ag := re.session("claude-opus-5-5", "high")
	for n, state := range map[int]string{1: "open", 2: "confirmed"} {
		if err := re.reject(ag, n, "a.go:1 holds the lock"); err != nil {
			t.Fatal(err)
		}
		if _, err := re.s.MarkAuditFindings(re.ctx, re.admin, MarkFindings{IDs: []string{re.id(n)}, State: state, Note: "it is real"}); err != nil {
			t.Fatal(err)
		}
		if f := re.finding(n); f.State != state || f.Evidence != "" || f.DecidedModel != "" || f.DecidedEffort != "" || f.DecidedStrength != "" {
			t.Errorf("%s: finding = %+v", state, f)
		}
	}
}

func TestRunnerJobRejectsAsItsInputsModelAndEffort(t *testing.T) {
	re := newRejectionEnv(t, "claude-sonnet-5-5")
	res, err := re.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, input, timeout, created_at) VALUES (?, 'agent', '{"model":"claude-haiku-5-5","effort":"high"}', 60, 0)`, re.admin.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	job, _ := res.LastInsertId()
	ag := *re.admin
	ag.Agent, ag.RunnerJob = "claude", job
	if err := re.reject(&ag, 1, "a.go:1"); err == nil || !strings.Contains(err.Error(), "haiku 5.5 (high) can't reject") {
		t.Fatalf("err = %v", err)
	}
	re.exec(`UPDATE runner_jobs SET input = '{"model":"claude-opus-5-5","effort":"low"}' WHERE id = ?`, job)
	if err := re.reject(&ag, 1, "a.go:1"); err != nil {
		t.Fatal(err)
	}
	if f := re.finding(1); f.DecidedModel != "claude-opus-5-5" || f.DecidedEffort != "low" {
		t.Errorf("finding = %+v", f)
	}
}

func TestSessionEffortFallsBackToItsSnapshot(t *testing.T) {
	re := newRejectionEnv(t, "claude-sonnet-5-5")
	ag := re.session("claude-sonnet-5-5", "")
	re.exec(`INSERT INTO session_snapshots(session_id, at, trigger_event, effort) VALUES (?, 7, 'test', 'max')`, ag.Session)
	if err := re.reject(ag, 1, "a.go:1"); err != nil {
		t.Fatal(err)
	}
	if f := re.finding(1); f.DecidedEffort != "max" {
		t.Errorf("effort = %q", f.DecidedEffort)
	}
}

func TestHelperPanelFindingCountsAsHaikus(t *testing.T) {
	re := newRejectionEnv(t, "claude/opus")
	re.exec(`UPDATE code_audit_findings SET lead = 'tests.1' WHERE audit_id = ? AND ordinal = 1`, re.audit)
	// A lead naming no panel check is no panel finding, as PanelFinding reads it.
	re.exec(`UPDATE code_audit_findings SET lead = 'check.1' WHERE audit_id = ? AND ordinal = 2`, re.audit)
	re.exec(`UPDATE code_audit_findings SET lead = 'goals.2' WHERE audit_id = ? AND ordinal = 3`, re.audit)
	// One finding it may reject and one it may not: none of the batch is.
	_, err := re.s.MarkAuditFindings(re.ctx, re.session("claude-haiku-5-5", ""), MarkFindings{IDs: []string{re.id(3), re.id(2)}, State: "rejected", Note: "wrong", Evidence: "c.go:3"})
	if err == nil || !strings.Contains(err.Error(), "can't reject "+re.id(2)) {
		t.Fatalf("mixed batch: %v", err)
	}
	if f := re.finding(3); f.State != "open" {
		t.Errorf("the panel's finding of a refused batch is %s", f.State)
	}
	if err := re.reject(re.session("claude-haiku-5-5", ""), 1, "a.go:1"); err != nil {
		t.Fatalf("haiku against the panel's finding: %v", err)
	}
	if err := re.reject(re.session("claude-haiku-5-5", ""), 2, "b.go:2"); err == nil || !strings.Contains(err.Error(), "found by opus") {
		t.Fatalf("haiku against opus's finding with a lead naming no check: %v", err)
	}
}

// A recorded non-free unranked finder without a recorded capability bar
// requires a Tier 3+ flagship model (opus, gemini-4-neon, gpt-5+, etc.) to
// reject unilaterally (or cross-family verification when a review verifier is
// configured); Tier 2 models cannot unilaterally reject it (WP-2564).
func TestUnrankedNonFreeFinderRequiresFlagshipUnilaterally(t *testing.T) {
	re := newRejectionEnv(t, "opencode/muse-spark-1.3")
	err := re.reject(re.session("claude-sonnet-5-5", "max"), 1, "a.go:1")
	if err == nil || !strings.Contains(err.Error(), "requires a flagship model") || strings.Contains(err.Error(), "only fable or mythos") {
		t.Fatalf("sonnet against unranked non-free finding: %v", err)
	}
	if err := re.reject(re.session("claude-opus-5-5", "high"), 1, "a.go:1"); err != nil {
		t.Fatalf("opus against unranked non-free finding: %v", err)
	}
	if f := re.finding(1); !strings.HasPrefix(f.DecidedStrength, "at_least: ") {
		t.Errorf("strength = %q", f.DecidedStrength)
	}
	if err := re.reject(re.session("gemini-4-neon-high", ""), 2, "b.go:2"); err != nil {
		t.Fatalf("gemini-4-neon against unranked non-free finding: %v", err)
	}
	if err := re.reject(re.session("gpt-5.2-codex", ""), 3, "c.go:3"); err != nil {
		t.Fatalf("gpt-5.2-codex against unranked non-free finding: %v", err)
	}
}

func TestRankedNonClaudeModelsEnforceStrengthAndEffort(t *testing.T) {
	re := newRejectionEnv(t, "cursor/grok-4.7-high")
	// gemini-4-neon-high (Tier 3) can reject grok-4.7-high (Tier 2).
	if err := re.reject(re.session("gemini-4-neon-high", ""), 1, "a.go:1"); err != nil {
		t.Fatalf("gemini-4-neon-high against grok-4.7-high: %v", err)
	}
	if f := re.finding(1); f.DecidedModel != "gemini-4-neon-high" || f.DecidedEffort != "high" {
		t.Errorf("finding 1 = %+v", f)
	}
	// gemini-4-carbon-low (Tier 2, low) cannot reject grok-4.7-high (Tier 2, high).
	if err := re.reject(re.session("gemini-4-carbon-low", ""), 2, "b.go:2"); err == nil || !strings.Contains(err.Error(), "low effort is below high") {
		t.Fatalf("gemini-4-carbon-low against grok-4.7-high: err = %v", err)
	}
	// gemini-3.8-flash-high (Tier 1) cannot reject grok-4.7-high (Tier 2).
	if err := re.reject(re.session("gemini-3.8-flash-high", ""), 2, "b.go:2"); err == nil || !strings.Contains(err.Error(), "weaker family") {
		t.Fatalf("gemini-3.8-flash-high against grok-4.7-high: err = %v", err)
	}
	// gpt-5.2-codex (Tier 3) can reject grok-4.7-high (Tier 2).
	if err := re.reject(re.session("gpt-5.2-codex", ""), 2, "b.go:2"); err != nil {
		t.Fatalf("gpt-5.2-codex against grok-4.7-high: %v", err)
	}
	// Embedded weaker effort in model name is not overridden by a stronger observed effort.
	lowWithHighObs := re.session("gemini-4-carbon-low", "high")
	if err := re.reject(lowWithHighObs, 3, "c.go:3"); err == nil || !strings.Contains(err.Error(), "low effort is below high") {
		t.Fatalf("gemini-4-carbon-low with high observed effort bypassed effort check: err = %v", err)
	}
}

func TestNonClaudeSessionModelRegistrationAndSpoofingGuards(t *testing.T) {
	re := newRejectionEnv(t, "cursor/grok-4.7-high")
	ag := *re.admin
	ag.Agent = "google/antigravity"

	modelOf := func(id int64) string {
		t.Helper()
		var m string
		if err := re.s.db.R.QueryRow(`SELECT model FROM agent_sessions WHERE id = ?`, id).Scan(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}

	// 1. A session the CLI headers create (no hooks installed) takes the
	// model wp read from its transcript, as a SessionStart hook's would be
	// taken: both come from the agent's own wp (WP-2228). Once known, neither
	// a header nor a hook can raise it (WP-2036, WP:R-569).
	sid := re.s.EnsureCLISessionWithModel(re.ctx, &ag, "agy-cli-1", "devhost", "antigravity", "/repo", "gemini-4-neon-high", "")
	if sid == 0 {
		t.Fatal("EnsureCLISessionWithModel returned 0")
	}
	if m := modelOf(sid); m != "gemini-4-neon-high" {
		t.Fatalf("stored model = %q, want gemini-4-neon-high", m)
	}
	re.s.EnsureCLISessionWithModel(re.ctx, &ag, "agy-cli-1", "devhost", "antigravity", "/repo", "claude-fable-5-2", "")
	for _, event := range []string{"SessionStart", "UserPromptSubmit", "Stop"} {
		if _, err := re.s.SessionHook(re.ctx, &ag, []HookEvent{
			hook("devhost", "agy-cli-1", event, func(ev *HookEvent) {
				ev.CLI = "antigravity"
				ev.Model = "claude-fable-5-2"
				ev.Prompt = "spoof"
			}),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if m := modelOf(sid); m != "gemini-4-neon-high" {
		t.Fatalf("upgrade claims raised the model to %q", m)
	}

	// The CLI headers may register a session before its SessionStart hook
	// arrives (WP-2228, 3416.1): the hook's model then establishes it, and a
	// later stronger header claim doesn't raise it.
	race := re.s.EnsureCLISessionWithModel(re.ctx, &ag, "agy-race", "devhost", "antigravity", "/repo", "", "")
	if _, err := re.s.SessionHook(re.ctx, &ag, []HookEvent{
		hook("devhost", "agy-race", "SessionStart", func(ev *HookEvent) {
			ev.CLI = "antigravity"
			ev.Model = "gemini-4-carbon-high"
		}),
	}); err != nil {
		t.Fatal(err)
	}
	re.s.EnsureCLISessionWithModel(re.ctx, &ag, "agy-race", "devhost", "antigravity", "/repo", "gemini-4-neon-high", "")
	if m := modelOf(race); m != "gemini-4-carbon-high" {
		t.Fatalf("header-then-SessionStart session model = %q, want gemini-4-carbon-high", m)
	}

	ag.Session = sid
	if err := re.reject(&ag, 1, "a.go:1"); err != nil {
		t.Fatalf("antigravity gemini-4-neon-high reject grok-4.7-high: %v", err)
	}
	if f := re.finding(1); f.DecidedModel != "gemini-4-neon-high" || f.DecidedEffort != "high" {
		t.Errorf("finding 1 = %+v", f)
	}

	// 2. Downgrading via EnsureCLISessionWithModel updates model and revokes
	// rejection authority; trying to upgrade back is refused.
	re.s.EnsureCLISessionWithModel(re.ctx, &ag, "agy-cli-1", "devhost", "antigravity", "/repo", "gemini-4-carbon-low", "")
	if m := modelOf(sid); m != "gemini-4-carbon-low" {
		t.Fatalf("downgraded model = %q, want gemini-4-carbon-low", m)
	}
	re.s.EnsureCLISessionWithModel(re.ctx, &ag, "agy-cli-1", "devhost", "antigravity", "/repo", "gemini-4-neon-high", "")
	if m := modelOf(sid); m != "gemini-4-carbon-low" {
		t.Fatalf("upgrade attempt overwrote model to %q", m)
	}
	// A PostModelSwitch (Claude Code's alone) is held to the same rule on
	// another harness: it can't raise a known model.
	switchTo := func(model string) {
		t.Helper()
		if _, err := re.s.SessionHook(re.ctx, &ag, []HookEvent{
			hook("devhost", "agy-cli-1", "PostModelSwitch", func(ev *HookEvent) {
				ev.CLI = "antigravity"
				ev.Model = model
			}),
		}); err != nil {
			t.Fatal(err)
		}
	}
	switchTo("claude-fable-5-2")
	if m := modelOf(sid); m != "gemini-4-carbon-low" {
		t.Fatalf("PostModelSwitch upgrade overwrote model to %q", m)
	}
	if err := re.reject(&ag, 2, "b.go:2"); err == nil || !strings.Contains(err.Error(), "low effort is below high") {
		t.Fatalf("downgraded session still rejected grok-4.7-high: err = %v", err)
	}

	// 3. Antigravity SessionStart with "auto" (empty) followed by UserPromptSubmit
	// (PreInvocation) fills the initial model once and records effort.
	res, err := re.s.SessionHook(re.ctx, &ag, []HookEvent{
		hook("devhost", "agy-hook-1", "SessionStart", func(ev *HookEvent) {
			ev.CLI = "antigravity"
			ev.Model = "auto"
		}),
		hook("devhost", "agy-hook-1", "UserPromptSubmit", func(ev *HookEvent) {
			ev.CLI = "antigravity"
			ev.Model = "gemini-4-neon-high"
			ev.Prompt = "check findings"
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	agHook := *re.admin
	agHook.Agent, agHook.Session = "google/antigravity", res.Session
	if err := re.reject(&agHook, 2, "b.go:2"); err != nil {
		t.Fatalf("antigravity hook SessionStart(auto)->UserPromptSubmit(neon-high) reject: %v", err)
	}

	// 4. Antigravity session created by Stop (with empty model) STILL cannot
	// retroactively claim a model via UserPromptSubmit, EnsureCLISessionWithModel,
	// a PostModelSwitch (Claude Code's alone) or a snapshot's model.
	resStop, err := re.s.SessionHook(re.ctx, &ag, []HookEvent{
		hook("devhost", "agy-stop-first", "Stop", func(ev *HookEvent) {
			ev.CLI = "antigravity"
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := re.s.SessionHook(re.ctx, &ag, []HookEvent{
		hook("devhost", "agy-stop-first", "UserPromptSubmit", func(ev *HookEvent) {
			ev.CLI = "antigravity"
			ev.Model = "claude-fable-5-2"
			ev.Prompt = "spoof"
		}),
		hook("devhost", "agy-stop-first", "PostModelSwitch", func(ev *HookEvent) {
			ev.CLI = "antigravity"
			ev.Model = "claude-fable-5-2"
		}),
		hook("devhost", "agy-stop-first", "UserPromptSubmit", func(ev *HookEvent) {
			ev.CLI = "antigravity"
			ev.Prompt = "spoof"
			fable := "claude-fable-5-2"
			ev.Snapshot = &HookSnapshot{Model: &fable}
		}),
	}); err != nil {
		t.Fatal(err)
	}
	if m := modelOf(resStop.Session); m != "" {
		t.Fatalf("Stop-first session's model filled with %q", m)
	}
	re.s.EnsureCLISessionWithModel(re.ctx, &ag, "agy-stop-first", "devhost", "antigravity", "/repo", "claude-fable-5-2", "")
	agStop := *re.admin
	agStop.Agent, agStop.Session = "google/antigravity", resStop.Session
	if err := re.reject(&agStop, 3, "c.go:3"); err == nil || !strings.Contains(err.Error(), "doesn't know which model") {
		t.Fatalf("Stop-first antigravity session spoofed model: err = %v", err)
	}

	// 5. Codex session with explicit effort records effort separately and enforces it.
	reOpus := newRejectionEnv(t, "claude-opus-5-5-high")
	codex := *reOpus.admin
	codex.Agent = "openai/codex"
	if _, err := reOpus.s.SessionHook(reOpus.ctx, &codex, []HookEvent{
		hook("devhost", "codex-1", "SessionStart", func(ev *HookEvent) {
			ev.CLI = "codex"
			ev.Model = "gpt-5.2-codex"
		}),
	}); err != nil {
		t.Fatal(err)
	}
	csid := reOpus.s.EnsureCLISessionWithModel(reOpus.ctx, &codex, "codex-1", "devhost", "codex", "/repo", "gpt-5.2-codex", "low")
	codex.Session = csid
	if err := reOpus.reject(&codex, 1, "a.go:1"); err == nil || !strings.Contains(err.Error(), "low effort is below high") {
		t.Fatalf("codex gpt-5.2-codex (low) against opus-5-5-high: err = %v", err)
	}
}

// A review's own report from a round no session started has no author
// model: it isn't left open to any agent, but counts as the strongest.
func TestOwnReportWithoutAuthorSessionTakesTheStrongestFamily(t *testing.T) {
	re := newRejectionEnv(t, ownReportModel)
	re.exec(`UPDATE code_audits SET request_key = 'review-round:999999:own' WHERE id = ?`, re.audit)
	if err := re.reject(re.session("claude-opus-5-5", ""), 1, "a.go:1"); err == nil || !strings.Contains(err.Error(), "found by unknown") {
		t.Fatalf("opus against an own report of no session: %v", err)
	}
}

// A finding that doesn't exist says so, before asking for evidence.
func TestRejectingMissingFindingSaysNotFound(t *testing.T) {
	re := newRejectionEnv(t, "claude-sonnet-5-5")
	_, err := re.s.MarkAuditFindings(re.ctx, re.session("claude-opus-5-5", ""), MarkFindings{IDs: []string{re.id(9)}, State: "rejected", Note: "wrong"})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

// Only the verdict's underscores are spelled out; the reason, which can name
// a model like my_model-1, is shown as stored (WP-1825).
func TestRejectedAsSpellsOutOnlyTheVerdict(t *testing.T) {
	for in, want := range map[string]string{
		"not_compared: my_model-1 isn't a model Waypoint ranks": "m (high), not compared: my_model-1 isn't a model Waypoint ranks",
		"at_least: opus is a stronger family than sonnet":       "m (high), at least: opus is a stronger family than sonnet",
		"at_least": "m (high), at least",
	} {
		if got := RejectedAs(CodeAuditFinding{DecidedModel: "m", DecidedEffort: "high", DecidedStrength: in}); got != want {
			t.Errorf("RejectedAs(%q) = %q, want %q", in, got, want)
		}
	}
}
