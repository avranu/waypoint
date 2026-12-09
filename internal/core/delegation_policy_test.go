package core

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

func (e *polEnv) delegation(a *Actor, i *IssueDetail, ask bool) *DelegationArm {
	e.t.Helper()
	e.exec(`UPDATE issues SET claimed_by = ?, claimed_at = coalesce(claimed_at, ?) WHERE id = ?`, a.AgentName(), e.s.nowMS(), i.ID)
	got, err := e.s.IssueArms(e.ctx, a, i.Key, IssueArmsInput{Via: "next", Delegation: ask})
	if err != nil {
		e.t.Fatal(err)
	}
	return got.Delegation
}

// usageSeen has pat's machine send usage, so pat's agents' tasks are drawn.
func (e *polEnv) usageSeen() {
	e.t.Helper()
	e.ingest(e.me, "seen", "m1", UsageChunk{Messages: []UsageMessageRow{msg(e.hour(-1), "warm", "", "claude-opus-5-5", "main", 1, 10, 10, 0, 0, 0)}})
}

// An agent's take is given an arm once, and keeps it; with no evidence an
// agent whose usage isn't seen is told nothing, a person and a wp that
// prints no text draw nothing, and a high-risk task is told nothing.
func TestDelegationDraws(t *testing.T) {
	e := newPolEnv(t)
	first := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Unseen"})
	if d := e.delegation(e.ag, first, true); d == nil || d.Arm != delegArmNone || d.Policy != "best" || d.Text != "" {
		t.Fatalf("usage not seen: %+v", d)
	}
	plain := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Not asked"})
	if d := e.delegation(e.ag, plain, false); d != nil {
		t.Errorf("not asked: %+v", d)
	}
	if d := e.delegation(e.admin, plain, true); d != nil {
		t.Errorf("a person: %+v", d)
	}
	var n int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM delegation_assignments WHERE issue_id = ?`, plain.ID).Scan(&n); err != nil || n != 0 {
		t.Errorf("drawn for nobody: %d %v", n, err)
	}

	other := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Someone else's"})
	e.exec(`UPDATE issues SET claimed_by = 'another-agent' WHERE id = ?`, other.ID)
	if got, err := e.s.IssueArms(e.ctx, e.ag, other.Key, IssueArmsInput{Via: "next", Delegation: true}); err != nil || got.Delegation != nil {
		t.Errorf("not the holder's: %+v %v", got, err)
	}

	e.usageSeen()
	resumed := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Resumed"})
	e.exec(`UPDATE issues SET claimed_at = ? WHERE id = ?`, e.s.now().Add(-2*time.Hour).UnixMilli(), resumed.ID)
	if d := e.delegation(e.ag, resumed, true); d != nil {
		t.Errorf("drawn mid-work: %+v", d)
	}
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM delegation_assignments WHERE issue_id = ?`, resumed.ID).Scan(&n); err != nil || n != 0 {
		t.Errorf("a row mid-work: %d %v", n, err)
	}
	counts := map[string]int{}
	for k := range 45 {
		i := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: fmt.Sprintf("Task %d", k)})
		d := e.delegation(e.ag, i, true)
		if d == nil || d.Policy != "thompson" {
			t.Fatalf("drawn: %+v", d)
		}
		counts[d.Arm]++
		if (d.Arm == delegArmNone) != (d.Text == "") {
			t.Errorf("%s's text: %q", d.Arm, d.Text)
		}
		if again := e.delegation(e.ag, i, true); again == nil || again.Arm != d.Arm || again.Policy != "thompson" {
			t.Errorf("kept: %+v then %+v", d, again)
		}
		if k == 0 {
			var shares, storedPolicy, storedHarness string
			if err := e.s.db.R.QueryRow(`SELECT shares, policy, harness FROM delegation_assignments WHERE issue_id = ?`, i.ID).Scan(&shares, &storedPolicy, &storedHarness); err != nil {
				t.Fatal(err)
			}
			if storedPolicy != "thompson" || storedHarness != "claude" {
				t.Errorf("same-harness repeat mutated row: policy=%q harness=%q, want (thompson, claude)", storedPolicy, storedHarness)
			}
			var m map[string]float64
			if json.Unmarshal([]byte(shares), &m) != nil || len(m) != 3 || math.Abs(m[delegArmNone]+m[delegArmScouts]+m[delegArmManager]-1) > 0.01 {
				t.Errorf("shares: %s", shares)
			}
		}
	}
	if counts[delegArmNone] == 0 || counts[delegArmScouts] == 0 || counts[delegArmManager] == 0 {
		t.Errorf("every arm is drawn with nothing known: %v", counts)
	}

	risky := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "From a stranger"})
	e.exec(`UPDATE issues SET outside = 1, outside_by = 'eve' WHERE id = ?`, risky.ID)
	if r, err := e.s.issueRiskByID(e.ctx, e.s.db.R, SystemActor(), risky.ID); err != nil || r.Level != RiskHigh {
		t.Fatalf("risk: %+v %v", r, err)
	}
	if d := e.delegation(e.ag, risky, true); d == nil || d.Arm != delegArmNone || d.Policy != "excluded" {
		t.Errorf("high risk: %+v", d)
	}
}

// The estimate is worked out whole even when the request that asked for it
// is gone; one that fails keeps the last estimate and isn't tried again
// before delegPolicyRetry, so takes don't queue behind a failing compute.
func TestDelegationPolicyCache(t *testing.T) {
	e := newPolEnv(t)
	// The env's clock: goal events read it from other goroutines.
	e.setClock(time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC))
	gone, cancel := context.WithCancel(e.ctx)
	cancel()
	pol, err := e.s.delegPolicyNow(gone)
	if err != nil || pol == nil || e.s.delegPol != pol {
		t.Fatalf("a cancelled request's estimate: %v %v", pol, err)
	}

	e.setClock(e.clockNow().Add(delegPolicyAge + time.Minute))
	e.exec(`ALTER TABLE delegation_assignments RENAME TO delegation_off`)
	if got, err := e.s.delegPolicyNow(e.ctx); err != nil || got != pol {
		t.Errorf("failed compute: %v %v, want the last estimate", got, err)
	}
	e.exec(`ALTER TABLE delegation_off RENAME TO delegation_assignments`)
	e.setClock(e.clockNow().Add(delegPolicyRetry / 2))
	if got, _ := e.s.delegPolicyNow(e.ctx); got != pol {
		t.Error("tried again before delegPolicyRetry")
	}
	e.setClock(e.clockNow().Add(delegPolicyRetry))
	if got, err := e.s.delegPolicyNow(e.ctx); err != nil || got == pol {
		t.Errorf("not worked out again after delegPolicyRetry: %v", err)
	}

	e.s.delegPol = nil
	e.setClock(e.clockNow().Add(delegPolicyAge + time.Minute))
	e.exec(`ALTER TABLE delegation_assignments RENAME TO delegation_off`)
	if _, err := e.s.delegPolicyNow(e.ctx); err == nil {
		t.Error("no estimate and a failed compute: no error")
	}
	e.exec(`ALTER TABLE delegation_off RENAME TO delegation_assignments`)
	if _, err := e.s.delegPolicyNow(e.ctx); err == nil {
		t.Error("tried again before delegPolicyRetry with no estimate")
	}
}

// A review round of a task with a delegation arm says the arm's way, adapted
// to the session's harness.
func TestDelegationRoundLine(t *testing.T) {
	e := newPolEnv(t)
	i := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Managed"})
	if got := e.s.delegationRoundLine(e.ctx, i.ID, 0); got != "" {
		t.Errorf("no arm: %q", got)
	}
	e.exec(`INSERT INTO delegation_assignments(issue_id, arm, policy, assigned_at) VALUES (?, 'scouts', 'thompson', 1)`, i.ID)
	wantClaudeScouts := "Delegation (arm scouts): Haiku workers may check findings for you (one finding each, file:line evidence asked); you decide each verdict and make the fixes."
	if got := e.s.delegationRoundLine(e.ctx, i.ID, 0); got != wantClaudeScouts {
		t.Errorf("claude scouts =\n%q\nwant:\n%q", got, wantClaudeScouts)
	}
	e.exec(`UPDATE delegation_assignments SET arm = 'manager' WHERE issue_id = ?`, i.ID)
	wantClaudeManager := "Delegation (arm manager): hand the findings you judge real to your Sonnet worker (or a new sonnet-worker) to write the failing test and the fix, read its diff, and record each verdict yourself."
	if got := e.s.delegationRoundLine(e.ctx, i.ID, 0); got != wantClaudeManager {
		t.Errorf("claude manager =\n%q\nwant:\n%q", got, wantClaudeManager)
	}
	// Session-less review round after ship clears claimed_by: must NOT guess
	// "claude", must keep policy='thompson', and must render Antigravity text
	// directing fixes to Gemini 4 Neon (not Claude Sonnet) both via agent_runs
	// fallback and via stored draw harness when no run exists.
	const wantAgyMgrRound = `Gemini 4 Neon implementer (native invoke_subagent with model: "inherit", or a fresh delegate_task to antigravity/gemini-4-neon, not t3_thread_send)`
	e.exec(`UPDATE issues SET claimed_by = '' WHERE id = ?`, i.ID)
	e.exec(`UPDATE delegation_assignments SET harness = 'antigravity', policy = 'thompson' WHERE issue_id = ?`, i.ID)
	if got := e.s.delegationRoundLine(e.ctx, i.ID, 0); !strings.Contains(got, wantAgyMgrRound) || strings.Contains(got, "claudeAgent/claude-sonnet-5-5") || strings.Contains(got, "Sonnet worker") {
		t.Errorf("cleared-claim session-less antigravity round (no run) = %q", got)
	}
	var polAfterCleared string
	if err := e.s.db.R.QueryRow(`SELECT policy FROM delegation_assignments WHERE issue_id = ?`, i.ID).Scan(&polAfterCleared); err != nil || polAfterCleared != "thompson" {
		t.Errorf("cleared-claim session-less round mutated policy = %q (%v), want thompson", polAfterCleared, err)
	}
	e.exec(`INSERT INTO agent_runs(issue_id, agent, user_id, started_at, ended_at, outcome) VALUES (?, 'google/antigravity', ?, 1, 2, 'done')`, i.ID, e.me.User.ID)
	if got := e.s.delegationRoundLine(e.ctx, i.ID, 0); !strings.Contains(got, wantAgyMgrRound) || strings.Contains(got, "claudeAgent/claude-sonnet-5-5") || strings.Contains(got, "Sonnet worker") {
		t.Errorf("cleared-claim session-less antigravity round (with run) = %q", got)
	}
	if err := e.s.db.R.QueryRow(`SELECT policy FROM delegation_assignments WHERE issue_id = ?`, i.ID).Scan(&polAfterCleared); err != nil || polAfterCleared != "thompson" {
		t.Errorf("cleared-claim session-less round (with run) mutated policy = %q (%v), want thompson", polAfterCleared, err)
	}
	// Transient DB read failure (cancelled context) on a nonzero session must
	// not fall through to "claude" or flip a non-Claude thompson row to 'mixed'.
	gone, cancel := context.WithCancel(e.ctx)
	cancel()
	if got := e.s.delegationRoundLine(gone, i.ID, 999); got != "" {
		t.Errorf("cancelled round line = %q, want empty", got)
	}
	if err := e.s.db.R.QueryRow(`SELECT policy FROM delegation_assignments WHERE issue_id = ?`, i.ID).Scan(&polAfterCleared); err != nil || polAfterCleared != "thompson" {
		t.Errorf("cancelled round mutated policy = %q (%v), want thompson", polAfterCleared, err)
	}
	if _, err := e.s.delegationArm(gone, &Actor{User: e.me.User, Agent: "google/antigravity", Session: 999}, i.Issue, "next"); err == nil {
		t.Error("delegationArm with cancelled context on nonzero session should return error, not fall through to claude")
	}
	e.exec(`DELETE FROM agent_runs WHERE issue_id = ?`, i.ID)

	// Evidence-free backfilled row (harness='unknown') with no reviewing harness
	// evidence must default to Claude text rather than generic non-Claude text.
	e.exec(`UPDATE delegation_assignments SET harness = 'unknown', policy = 'thompson' WHERE issue_id = ?`, i.ID)
	if got := e.s.delegationRoundLine(e.ctx, i.ID, 0); got != wantClaudeManager {
		t.Errorf("unknown row with no harness evidence =\n%q\nwant:\n%q", got, wantClaudeManager)
	}

	// When sessionID is 0, delegHarnessForSession falls back to issues.claimed_by.
	e.exec(`UPDATE issues SET claimed_by = 'google/antigravity' WHERE id = ?`, i.ID)
	e.exec(`UPDATE delegation_assignments SET harness = 'antigravity' WHERE issue_id = ?`, i.ID)
	if got := e.s.delegationRoundLine(e.ctx, i.ID, 0); !strings.Contains(got, wantAgyMgrRound) || strings.Contains(got, "claudeAgent/claude-sonnet-5-5") {
		t.Errorf("claimed_by fallback antigravity manager: %q", got)
	}
	// delegationRoundLine is a pure read (does not mutate policy); calling
	// recordDelegationRoundHarness marks a mismatched thompson row 'mixed' via
	// Service.write while still rendering the reviewing session's round line.
	e.exec(`UPDATE delegation_assignments SET harness = '', policy = 'thompson' WHERE issue_id = ?`, i.ID)
	if got := e.s.delegationRoundLine(e.ctx, i.ID, 0); !strings.Contains(got, wantAgyMgrRound) || strings.Contains(got, "claudeAgent/claude-sonnet-5-5") {
		t.Errorf("legacy '' row in antigravity round = %q, want antigravity round line", got)
	}
	var polAfterRead string
	if err := e.s.db.R.QueryRow(`SELECT policy FROM delegation_assignments WHERE issue_id = ?`, i.ID).Scan(&polAfterRead); err != nil || polAfterRead != "thompson" {
		t.Errorf("pure-read delegationRoundLine mutated policy = %q (%v), want thompson", polAfterRead, err)
	}
	if err := e.s.recordDelegationRoundHarness(e.ctx, i.ID, 0); err != nil {
		t.Fatalf("recordDelegationRoundHarness: %v", err)
	}
	var polAfterMismatch string
	if err := e.s.db.R.QueryRow(`SELECT policy FROM delegation_assignments WHERE issue_id = ?`, i.ID).Scan(&polAfterMismatch); err != nil || polAfterMismatch != "mixed" {
		t.Errorf("mismatched round policy = %q (%v), want mixed", polAfterMismatch, err)
	}
	e.exec(`UPDATE delegation_assignments SET policy = 'thompson' WHERE issue_id = ?`, i.ID)
	e.exec(`UPDATE issues SET claimed_by = '' WHERE id = ?`, i.ID)
	for _, tc := range []struct {
		cli, agent, want string
	}{
		{"antigravity", "google/antigravity", wantAgyMgrRound},
		{"codex", "openai/codex", "spawn_agent"},
		{"gemini-cli", "google/gemini-cli", "implementation subagent"},
		{"opencode", "opencode", "implementation subagent"},
	} {
		ag := &Actor{User: e.me.User, Agent: tc.agent}
		sid := e.s.EnsureCLISession(e.ctx, ag, "round-"+tc.cli, "box", tc.cli, "/work/app")
		e.exec(`UPDATE delegation_assignments SET harness = ? WHERE issue_id = ?`, tc.cli, i.ID)
		got := e.s.delegationRoundLine(e.ctx, i.ID, sid)
		if !strings.Contains(got, tc.want) {
			t.Errorf("%s manager round line missing %q: %q", tc.cli, tc.want, got)
		}
		for _, bad := range []string{"sonnet-worker", "Sonnet worker", "haiku-worker", "SendMessage", "claudeAgent/claude-sonnet-5-5"} {
			if strings.Contains(got, bad) {
				t.Errorf("%s manager round line must not contain %q: %q", tc.cli, bad, got)
			}
		}
	}
	// A live Antigravity session on an 'unknown' row still renders Antigravity text.
	agLive := &Actor{User: e.me.User, Agent: "google/antigravity"}
	agLiveSID := e.s.EnsureCLISession(e.ctx, agLive, "round-unknown-ag", "box", "antigravity", "/work/app")
	e.exec(`UPDATE delegation_assignments SET harness = 'unknown', policy = 'thompson' WHERE issue_id = ?`, i.ID)
	if got := e.s.delegationRoundLine(e.ctx, i.ID, agLiveSID); !strings.Contains(got, wantAgyMgrRound) || strings.Contains(got, "claudeAgent/claude-sonnet-5-5") {
		t.Errorf("unknown row with antigravity session = %q", got)
	}

	// Session-less review round when claimed_by matches latest agent_runs.agent:
	// session CLI (s.cli) takes precedence over claimed_by's model/agent name,
	// so gemini-cli+gemini-2.5-pro and antigravity+claude-code keep their draw
	// harness and are not falsely flipped to 'mixed'.
	gcliRunSID := e.s.EnsureCLISession(e.ctx, &Actor{User: e.me.User, Agent: "google/gemini-2.5-pro"}, "round-gcli-run", "box", "gemini-cli", "/work/app")
	e.exec(`DELETE FROM agent_runs WHERE issue_id = ?`, i.ID)
	e.exec(`INSERT INTO agent_runs(issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (?, 'google/gemini-2.5-pro', ?, 1, 2, 'done', ?)`, i.ID, e.me.User.ID, gcliRunSID)
	e.exec(`UPDATE issues SET claimed_by = 'google/gemini-2.5-pro' WHERE id = ?`, i.ID)
	e.exec(`UPDATE delegation_assignments SET harness = 'gemini-cli', policy = 'thompson' WHERE issue_id = ?`, i.ID)
	if got := e.s.delegationRoundLine(e.ctx, i.ID, 0); !strings.Contains(got, "implementation subagent") || strings.Contains(got, "delegate_task") {
		t.Errorf("session-less gemini-cli round with gemini-2.5-pro claim = %q, want generic gemini-cli round", got)
	}
	if err := e.s.recordDelegationRoundHarness(e.ctx, i.ID, 0); err != nil {
		t.Fatalf("recordDelegationRoundHarness gemini-cli: %v", err)
	}
	if err := e.s.db.R.QueryRow(`SELECT policy FROM delegation_assignments WHERE issue_id = ?`, i.ID).Scan(&polAfterRead); err != nil || polAfterRead != "thompson" {
		t.Errorf("gemini-cli session-less round mutated policy = %q (%v), want thompson", polAfterRead, err)
	}

	// Antigravity session running anthropic/claude-code keeps 'antigravity'.
	agClRunSID := e.s.EnsureCLISession(e.ctx, &Actor{User: e.me.User, Agent: "anthropic/claude-code"}, "round-ag-cl-run", "box", "antigravity", "/work/app")
	e.exec(`INSERT INTO agent_runs(issue_id, agent, user_id, started_at, ended_at, outcome, session_id) VALUES (?, 'anthropic/claude-code', ?, 3, 4, 'done', ?)`, i.ID, e.me.User.ID, agClRunSID)
	e.exec(`UPDATE issues SET claimed_by = 'anthropic/claude-code' WHERE id = ?`, i.ID)
	e.exec(`UPDATE delegation_assignments SET harness = 'antigravity', policy = 'thompson' WHERE issue_id = ?`, i.ID)
	if got := e.s.delegationRoundLine(e.ctx, i.ID, 0); !strings.Contains(got, wantAgyMgrRound) || strings.Contains(got, "Sonnet worker") {
		t.Errorf("session-less antigravity round with claude-code claim = %q, want antigravity round", got)
	}
	if err := e.s.recordDelegationRoundHarness(e.ctx, i.ID, 0); err != nil {
		t.Fatalf("recordDelegationRoundHarness antigravity: %v", err)
	}
	if err := e.s.db.R.QueryRow(`SELECT policy FROM delegation_assignments WHERE issue_id = ?`, i.ID).Scan(&polAfterRead); err != nil || polAfterRead != "thompson" {
		t.Errorf("antigravity session-less round mutated policy = %q (%v), want thompson", polAfterRead, err)
	}

	// Contrast: when claimed_by is a newer claim by a DIFFERENT agent without a
	// matching run yet, claimed_by still wins over the stale run's CLI.
	e.exec(`UPDATE issues SET claimed_by = 'openai/codex' WHERE id = ?`, i.ID)
	if got := e.s.delegationRoundLine(e.ctx, i.ID, 0); !strings.Contains(got, "spawn_agent") {
		t.Errorf("newer codex claim without run = %q, want codex spawn_agent round", got)
	}
	if err := e.s.recordDelegationRoundHarness(e.ctx, i.ID, 0); err != nil {
		t.Fatalf("recordDelegationRoundHarness newer codex claim: %v", err)
	}
	if err := e.s.db.R.QueryRow(`SELECT policy FROM delegation_assignments WHERE issue_id = ?`, i.ID).Scan(&polAfterRead); err != nil || polAfterRead != "mixed" {
		t.Errorf("newer codex claim policy = %q (%v), want mixed", polAfterRead, err)
	}
	e.exec(`DELETE FROM agent_runs WHERE issue_id = ?`, i.ID)
	e.exec(`UPDATE issues SET claimed_by = '' WHERE id = ?`, i.ID)

	// Session with cli="unknown" must not short-circuit agent fallback.
	if got := classifyDelegCLI("unknown"); got != "" {
		t.Errorf("classifyDelegCLI(\"unknown\") = %q, want empty", got)
	}
	unkCLISID := e.s.EnsureCLISession(e.ctx, &Actor{User: e.me.User, Agent: "openai/codex"}, "round-unk-cli", "box", "unknown", "/work/app")
	e.exec(`UPDATE delegation_assignments SET harness = 'codex', policy = 'thompson' WHERE issue_id = ?`, i.ID)
	if got := e.s.delegationRoundLine(e.ctx, i.ID, unkCLISID); !strings.Contains(got, "spawn_agent") {
		t.Errorf("session with cli=unknown should fall through to session agent codex: %q", got)
	}

	e.exec(`UPDATE delegation_assignments SET arm = 'none', harness = '' WHERE issue_id = ?`, i.ID)
	if got := e.s.delegationRoundLine(e.ctx, i.ID, 0); got != "" {
		t.Errorf("none: %q", got)
	}
}

// delegRowsOf are n settled tasks of an arm whose cost is base times a
// spread that repeats.
func delegRowsOf(arm string, n int, base float64, now time.Time, done bool) []*delegRow {
	var out []*delegRow
	at := now.Add(-20 * 24 * time.Hour).UnixMilli()
	for k := range n {
		r := &delegRow{issue: int64(len(arm)*1000 + k), arm: arm, policy: "thompson", risk: RiskLow, textLen: 400, assigned: at + int64(k)*1000,
			project: 1, typ: "task", measured: true, done: done, severity: map[string]int{}, audit: map[string]int{}}
		r.usage.CostUSD = base * math.Exp(0.6*math.Sin(float64(k)))
		if done {
			r.resolved = r.assigned + 3*time.Hour.Milliseconds()
		}
		out = append(out, r)
	}
	return out
}

// The arm that costs least gets the most new tasks; an arm whose tasks
// aren't done gets none, whatever it costs.
func TestDelegationPolicyLearns(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	var rows []*delegRow
	rows = append(rows, delegRowsOf(delegArmNone, 40, 4, now, true)...)
	rows = append(rows, delegRowsOf(delegArmScouts, 40, 2, now, true)...)
	rows = append(rows, delegRowsOf(delegArmManager, 40, 1, now, false)...)
	pol := delegPolicyFrom(rows, now)
	if !strings.Contains(pol.blocked[delegArmManager], "not done in 14 days") {
		t.Fatalf("manager not blocked: %v", pol.blocked)
	}
	rep := pol.report(now)
	byArm := map[string]DelegationArmReport{}
	for _, a := range rep.Arms {
		byArm[a.Arm] = a
	}
	s := byArm[delegArmScouts]
	if s.Share < 0.9 || byArm[delegArmManager].Share != 0 || s.Measured != 40 {
		t.Errorf("shares: %+v", rep.Arms)
	}
	if s.Effect > -0.3 || s.Lo > math.Log(0.5) || s.Hi < math.Log(0.5) {
		t.Errorf("scouts' effect %v [%v, %v], want about %v", s.Effect, s.Lo, s.Hi, math.Log(0.5))
	}
	if s.Done != 40 || s.DoneIn14 != 40 || s.CostMedian <= 0 || byArm[delegArmManager].Done != 0 {
		t.Errorf("figures: %+v", s.DelegationFigures)
	}
	if out := rep.String(); !strings.Contains(out, "scouts (Haiku scouts)") || !strings.Contains(out, "out: worse than nothing said") {
		t.Errorf("report text:\n%s", out)
	}
}

// WP-2260: per-harness delegation policies never pool arm effects,
// drawn/measured counts, guard blocks, or Thompson shares across harnesses
// while keeping scouts/manager strategy keys intact.
func TestDelegationPolicyIsolatesHarnesses(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	withHarness := func(rows []*delegRow, h string) []*delegRow {
		for _, r := range rows {
			r.harness = h
		}
		return rows
	}
	var rows []*delegRow
	// Claude: manager is cheap and finishes cleanly -> wins share, never blocked.
	rows = append(rows, withHarness(delegRowsOf(delegArmNone, 40, 4, now, true), "")...)
	rows = append(rows, withHarness(delegRowsOf(delegArmManager, 40, 1, now, true), "claude")...)
	// Antigravity: manager never finishes -> blocked on Antigravity ONLY.
	rows = append(rows, withHarness(delegRowsOf(delegArmNone, 40, 4, now, true), "antigravity")...)
	rows = append(rows, withHarness(delegRowsOf(delegArmManager, 40, 1, now, false), "antigravity")...)

	pol := delegPolicyFrom(rows, now)
	clPol := pol.forHarness("claude")
	agPol := pol.forHarness("antigravity")
	cxPol := pol.forHarness("codex")

	if clPol.blocked[delegArmManager] != "" {
		t.Fatalf("claude manager wrongly blocked by antigravity rows: %q", clPol.blocked[delegArmManager])
	}
	if !strings.Contains(agPol.blocked[delegArmManager], "not done in 14 days") {
		t.Fatalf("antigravity manager should be blocked: %v", agPol.blocked)
	}
	if cxPol.blocked[delegArmManager] != "" || cxPol.measured != 0 {
		t.Fatalf("codex prior policy contaminated: blocked=%v measured=%d", cxPol.blocked, cxPol.measured)
	}

	rep := pol.report(now)
	armMap := func(r *DelegationReport) map[string]DelegationArmReport {
		m := map[string]DelegationArmReport{}
		for _, a := range r.Arms {
			m[a.Arm] = a
		}
		return m
	}
	clArms := armMap(rep)
	if clArms[delegArmManager].Share < 0.9 || clArms[delegArmManager].Measured != 40 || clArms[delegArmManager].Done != 40 {
		t.Errorf("claude report contaminated: %+v", clArms[delegArmManager])
	}
	agRep := rep.ByHarness["antigravity"]
	if agRep == nil {
		t.Fatalf("missing antigravity ByHarness report: %+v", rep.ByHarness)
	}
	agArms := armMap(agRep)
	if agArms[delegArmManager].Share != 0 || agArms[delegArmManager].Measured != 40 || agArms[delegArmManager].Done != 0 {
		t.Errorf("antigravity report wrong: %+v", agArms[delegArmManager])
	}
	if txt := rep.String(); !strings.Contains(txt, "--- Harness: antigravity ---") {
		t.Errorf("report String() missing antigravity section:\n%s", txt)
	}
}

// Only drawn tasks are evidence, and only once their outcome is final.
func TestDelegationValues(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	fresh := &delegRow{policy: "thompson", measured: true, assigned: now.Add(-time.Hour).UnixMilli()}
	fresh.usage.CostUSD = 3
	if _, ok := delegValue(&delegPrimary, fresh, now); ok {
		t.Error("an open task's cost isn't final")
	}
	fresh.done, fresh.resolved = true, now.UnixMilli()
	if v, ok := delegValue(&delegPrimary, fresh, now); !ok || math.Abs(v-math.Log(3)) > 1e-9 {
		t.Errorf("done: %v %v", v, ok)
	}
	if _, ok := delegValue(&delegGuards[3], fresh, now); ok {
		t.Error("follow-up fixes are counted 14 days after it was done")
	}
	unseen := *fresh
	unseen.measured = false
	if _, ok := delegValue(&delegPrimary, &unseen, now); ok {
		t.Error("a task whose usage wasn't seen has no outcome")
	}
	best := *fresh
	best.policy = "best"
	if obs, _ := delegObservations(&delegPrimary, []string{delegArmScouts, delegArmManager}, []*delegRow{fresh, &best}, now); len(obs) != 1 {
		t.Errorf("observations: %d, want only the drawn task", len(obs))
	}
}

func TestDelegationInconclusiveAndSeverityWeighted(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	var rows []*delegRow
	rows = append(rows, delegRowsOf(delegArmNone, 10, 4, now, true)...)
	rows = append(rows, delegRowsOf(delegArmManager, 10, 4.2, now, true)...)
	for _, r := range rows {
		r.prs = 1
		if r.arm == delegArmManager {
			r.findings = 6
			r.severity = map[string]int{"low": 5, "high": 1}
		} else {
			r.findings = 3
			r.severity = map[string]int{"low": 2, "high": 1}
		}
	}
	pol := delegPolicyFrom(rows, now)
	rep := pol.report(now)
	var sawWeighted, sawInconclusive bool
	for _, g := range rep.Guards {
		if g.Guard == "findings_weighted" {
			sawWeighted = true
		}
		if g.Guard == "findings" && g.Inconclusive {
			sawInconclusive = true
		}
	}
	if !sawWeighted {
		t.Fatalf("missing severity-weighted guard in %+v", rep.Guards)
	}
	if !sawInconclusive {
		t.Fatalf("expected small-sample guard to be marked inconclusive: %+v", rep.Guards)
	}
	text := rep.String()
	if !strings.Contains(text, "inconclusive (") || !strings.Contains(text, "severity-weighted review findings") {
		t.Errorf("report text missing inconclusive guard or severity-weighted line:\n%s", text)
	}
	if note := delegInconclusiveNote(19.6, -0.1, 0.2); strings.Contains(note, "n=20 < 20") || !strings.Contains(note, "n=19.6 < 20") {
		t.Errorf("delegInconclusiveNote(19.6) = %q, want n=19.6 < 20", note)
	}
}

// WP-2260: delegation arm text adapts to the acting harness while preserving
// arm keys (scouts, manager) and Claude Code's exact text.
func TestDelegationArmTextByHarness(t *testing.T) {
	e := newPolEnv(t)

	agClaude := agentActor(e.me, "anthropic/claude-code")
	agAntigravity := &Actor{User: e.me.User, Agent: "google/antigravity"}
	agAntigravity.Session = e.s.EnsureCLISession(e.ctx, agAntigravity, "ag-conv-1", "box", "antigravity", "/work/app")
	agGeminiMCP := &Actor{User: e.me.User, Agent: "google/gemini-4-neon", MCP: true}
	agCodex := &Actor{User: e.me.User, Agent: "openai/codex"}
	agCodex.Session = e.s.EnsureCLISession(e.ctx, agCodex, "codex-1", "box", "codex", "/work/app")
	agGeminiCLI := &Actor{User: e.me.User, Agent: "google/gemini-cli"}
	agGeminiCLI.Session = e.s.EnsureCLISession(e.ctx, agGeminiCLI, "gcli-1", "box", "gemini-cli", "/work/app")
	agOpenCode := &Actor{User: e.me.User, Agent: "opencode"}
	agOpenCode.Session = e.s.EnsureCLISession(e.ctx, agOpenCode, "oc-1", "box", "opencode", "/work/app")

	issueWithArm := func(arm string) *IssueDetail {
		i := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Harness arm " + arm})
		e.exec(`INSERT INTO delegation_assignments(issue_id, arm, policy, assigned_at) VALUES (?, ?, 'thompson', 1)`, i.ID, arm)
		return i
	}

	// Claude Code keeps exact existing text and arm keys (independent literal
	// constants so edits to delegArmDefs cannot slip past the test).
	const (
		wantClaudeScouts = "Delegation (Waypoint's delegation trial, arm scouts): hand the reading to Haiku subagents (the haiku-worker agent type, or the Agent tool with model haiku): " +
			"finding where things are, reading files, logs and run output and summarizing them, running tests and reporting what failed, and a first review of slices of your diff. " +
			"Brief each with the paths and the question and ask for file:line evidence; run independent ones in parallel. You design, edit and fix yourself. " +
			"A worker's findings and claims are leads, not facts: check each before you act on it, and decide each one: fixed, rejected (say why in your summary), or filed (`wp new`). " +
			"Waypoint measures the task's cost by model and how its work holds up by itself; no report is needed."
		wantClaudeManager = "Delegation (Waypoint's delegation trial, arm manager): work as the manager. Haiku subagents (the haiku-worker agent type, or the Agent tool with model haiku) do the searching, reading and summarizing of files, logs and test output, and review slices of the diff. " +
			"One Sonnet subagent (sonnet-worker, or the Agent tool with model sonnet) implements: give it the plan, the files, and the tests to write first, and send what tests and reviews find back to the same worker (SendMessage) rather than fixing it yourself. " +
			"You decide what to do, write the briefs, check what workers claim, and read the final diff before you ship. Take the work back only when the worker fails twice on the same thing, or the change is a few lines. " +
			"A worker's findings and claims are leads, not facts: check each before you act on it, and decide each one: fixed, rejected (say why in your summary), or filed (`wp new`). " +
			"Waypoint measures the task's cost by model and how its work holds up by itself; no report is needed."
	)
	for _, tc := range []struct {
		arm  string
		want string
	}{
		{delegArmScouts, wantClaudeScouts},
		{delegArmManager, wantClaudeManager},
	} {
		i := issueWithArm(tc.arm)
		d := e.delegation(agClaude, i, true)
		if d == nil || d.Arm != tc.arm || d.Text != tc.want {
			t.Errorf("claude %s: got %+v, want exact Claude text", tc.arm, d)
		}
	}

	// Antigravity (session cli=antigravity) and Gemini MCP actor (agent contains gemini).
	for _, actor := range []*Actor{agAntigravity, agGeminiMCP} {
		scoutsIssue := issueWithArm(delegArmScouts)
		ds := e.delegation(actor, scoutsIssue, true)
		if ds == nil || ds.Arm != delegArmScouts {
			t.Fatalf("%s scouts: got %+v", actor.Agent, ds)
		}
		for _, want := range []string{"arm scouts", "delegate_task", "claudeAgent/claude-sonnet-5-5", "fanout-coordinator", "claudeAgent/claude-haiku-5-5", "invoke_subagent"} {
			if !strings.Contains(ds.Text, want) {
				t.Errorf("%s scouts text missing %q:\n%s", actor.Agent, want, ds.Text)
			}
		}
		for _, bad := range []string{"haiku-worker", "sonnet-worker", "Agent tool", "SendMessage"} {
			if strings.Contains(ds.Text, bad) {
				t.Errorf("%s scouts text must not contain %q:\n%s", actor.Agent, bad, ds.Text)
			}
		}

		mgrIssue := issueWithArm(delegArmManager)
		dm := e.delegation(actor, mgrIssue, true)
		if dm == nil || dm.Arm != delegArmManager {
			t.Fatalf("%s manager: got %+v", actor.Agent, dm)
		}
		for _, want := range []string{
			"arm manager",
			"delegate_task",
			"claudeAgent/claude-sonnet-5-5",
			"fanout-coordinator",
			"antigravity/gemini-4-neon",
			`native invoke_subagent with model: "inherit"`,
			"fresh delegate_task to antigravity/gemini-4-neon (not t3_thread_send)",
		} {
			if !strings.Contains(dm.Text, want) {
				t.Errorf("%s manager text missing %q:\n%s", actor.Agent, want, dm.Text)
			}
		}
		_, implSection, hasImpl := strings.Cut(dm.Text, "Delegate code changes")
		if !hasImpl {
			t.Errorf("%s manager text missing code-changes directive:\n%s", actor.Agent, dm.Text)
		} else {
			if !strings.Contains(implSection, "antigravity/gemini-4-neon") || !strings.Contains(implSection, `model: "inherit"`) {
				t.Errorf("%s manager code-changes section must direct implementation to Gemini 4 Neon:\n%s", actor.Agent, implSection)
			}
			if strings.Contains(implSection, "claudeAgent/claude-sonnet-5-5") {
				t.Errorf("%s manager code-changes section must not direct code changes to claudeAgent/claude-sonnet-5-5:\n%s", actor.Agent, implSection)
			}
		}
		for _, bad := range []string{"haiku-worker", "sonnet-worker", "Agent tool", "SendMessage"} {
			if strings.Contains(dm.Text, bad) {
				t.Errorf("%s manager text must not contain %q:\n%s", actor.Agent, bad, dm.Text)
			}
		}
	}

	// Other non-Claude harnesses (Codex, Gemini CLI, OpenCode) must name their
	// own subagent mechanism, never leak Claude primitives, and keep arm keys intact.
	for _, tc := range []struct {
		actor   *Actor
		wantSub string
	}{
		{agCodex, "via spawn_agent"},
		{agGeminiCLI, "using your harness's subagent tool"},
		{agOpenCode, "using your harness's subagent tool"},
	} {
		for _, arm := range []string{delegArmScouts, delegArmManager} {
			i := issueWithArm(arm)
			d := e.delegation(tc.actor, i, true)
			if d == nil || d.Arm != arm || !strings.Contains(d.Text, tc.wantSub) {
				t.Fatalf("%s %s: got %+v, want %q", tc.actor.Agent, arm, d, tc.wantSub)
			}
			for _, bad := range []string{"haiku-worker", "sonnet-worker", "Agent tool", "SendMessage", "delegate_task", "t3_thread_send"} {
				if strings.Contains(d.Text, bad) {
					t.Errorf("%s %s text must not contain %q:\n%s", tc.actor.Agent, arm, bad, d.Text)
				}
			}
		}
	}

	// Alias, unknown-vendor, and session-less AgentEnv/Agent classification paths.
	for _, tc := range []struct {
		name      string
		actor     *Actor
		wantSub   string
		forbidSub string
	}{
		{"gemini-cli agent-only no session", &Actor{User: e.me.User, Agent: "google/gemini-cli"}, "using your harness's subagent tool", "delegate_task"},
		{"gemini-cli AgentEnv beats model Agent", &Actor{User: e.me.User, Agent: "google/gemini-2.5-pro", AgentEnv: "google/gemini-cli"}, "using your harness's subagent tool", "delegate_task"},
		{"unknown vendor gets generic non-claude text", &Actor{User: e.me.User, Agent: "windsurf/cascade"}, "using your harness's subagent tool", "haiku-worker"},
		{"openai gpt model gets generic non-claude text", &Actor{User: e.me.User, Agent: "openai/gpt-5"}, "using your harness's subagent tool", "haiku-worker"},
		{"agy agent alias", &Actor{User: e.me.User, Agent: "agy"}, "delegate_task", "haiku-worker"},
		{"t3-code agent alias", &Actor{User: e.me.User, Agent: "t3-code/gemini"}, "delegate_task", "haiku-worker"},
		{"t3code agent alias", &Actor{User: e.me.User, Agent: "t3code"}, "delegate_task", "haiku-worker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := issueWithArm(delegArmScouts)
			d := e.delegation(tc.actor, i, true)
			if d == nil || !strings.Contains(d.Text, tc.wantSub) || strings.Contains(d.Text, tc.forbidSub) {
				t.Errorf("%s: got %+v, want %q and not %q", tc.name, d, tc.wantSub, tc.forbidSub)
			}
		})
	}
	for _, tc := range []struct {
		cli, want string
	}{
		{"agy", "antigravity"},
		{"t3", "antigravity"},
		{"t3code", "antigravity"},
		{"gemini", "gemini-cli"},
		{"openai-codex", "codex"},
	} {
		if got := classifyDelegCLI(tc.cli); got != tc.want {
			t.Errorf("classifyDelegCLI(%q) = %q, want %q", tc.cli, got, tc.want)
		}
	}

	// First-draw path for a non-Claude actor (no pre-inserted row): must return
	// adapted text on first draw AND persist harness on delegation_assignments.
	e.usageSeen()
	var sawScouts, sawManager bool
	for k := range 45 {
		i := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: fmt.Sprintf("AG Draw %d", k)})
		d := e.delegation(agAntigravity, i, true)
		if d == nil || d.Policy != "thompson" {
			t.Fatalf("first draw %d: %+v", k, d)
		}
		var storedHarness string
		if err := e.s.db.R.QueryRow(`SELECT harness FROM delegation_assignments WHERE issue_id = ?`, i.ID).Scan(&storedHarness); err != nil {
			t.Fatal(err)
		}
		if storedHarness != "antigravity" {
			t.Fatalf("stored harness = %q, want antigravity", storedHarness)
		}
		if d.Arm == delegArmScouts {
			sawScouts = true
			if !strings.Contains(d.Text, "delegate_task") || strings.Contains(d.Text, "haiku-worker") {
				t.Errorf("first-draw scouts text wrong:\n%s", d.Text)
			}
		}
		if d.Arm == delegArmManager {
			sawManager = true
			if !strings.Contains(d.Text, "fresh delegate_task to antigravity/gemini-4-neon (not t3_thread_send)") || !strings.Contains(d.Text, `native invoke_subagent with model: "inherit"`) || strings.Contains(d.Text, "SendMessage") {
				t.Errorf("first-draw manager text wrong:\n%s", d.Text)
			}
		}
		if sawScouts && sawManager {
			break
		}
	}
	if !sawScouts || !sawManager {
		t.Fatalf("first-draw antigravity did not draw both arms: scouts=%v manager=%v", sawScouts, sawManager)
	}

	// First-draw storage checks for unknown vendor ('other') and unknown CLI
	// ('other-cli' derived from the session row, not pre-inserted).
	agOther := &Actor{User: e.me.User, Agent: "other/agent"}
	agOther.Session = e.s.EnsureCLISession(e.ctx, agOther, "other-1", "box", "other-cli", "/work/app")
	for _, tc := range []struct {
		name        string
		actor       *Actor
		wantHarness string
	}{
		{"unknown vendor windsurf", &Actor{User: e.me.User, Agent: "windsurf/cascade"}, "other"},
		{"unknown vendor openai gpt-5", &Actor{User: e.me.User, Agent: "openai/gpt-5"}, "other"},
		{"unknown cli session", agOther, "other-cli"},
	} {
		t.Run("stored_"+tc.name, func(t *testing.T) {
			i := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Store " + tc.name})
			d := e.delegation(tc.actor, i, true)
			if d == nil || d.Policy != "thompson" {
				t.Fatalf("%s: got %+v", tc.name, d)
			}
			var gotHarness string
			if err := e.s.db.R.QueryRow(`SELECT harness FROM delegation_assignments WHERE issue_id = ?`, i.ID).Scan(&gotHarness); err != nil {
				t.Fatal(err)
			}
			if gotHarness != tc.wantHarness {
				t.Errorf("%s stored harness = %q, want %q", tc.name, gotHarness, tc.wantHarness)
			}
		})
	}

	// Invariant through the public IssueArms and delegationRoundLine surfaces:
	// delegArmNone returns empty Text and Round on every non-Claude harness, and
	// every non-none arm in delegArmDefs renders without Claude-only primitives.
	for _, def := range delegArmDefs {
		for _, tc := range []struct {
			harness string
			actor   *Actor
		}{
			{"antigravity", agAntigravity},
			{"codex", agCodex},
			{"gemini-cli", agGeminiCLI},
			{"opencode", agOpenCode},
			{"other-cli", agOther},
		} {
			i := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: tc.harness + " " + def.Key})
			e.exec(`INSERT INTO delegation_assignments(issue_id, arm, policy, assigned_at, harness) VALUES (?, ?, 'thompson', 1, ?)`, i.ID, def.Key, tc.harness)
			d := e.delegation(tc.actor, i, true)
			round := e.s.delegationRoundLine(e.ctx, i.ID, tc.actor.Session)
			if def.Key == delegArmNone {
				if d == nil || d.Text != "" || round != "" {
					t.Errorf("%s none arm: delegation=%+v Round=%q, want both empty", tc.harness, d, round)
				}
				continue
			}
			if d == nil {
				t.Errorf("%s %s: no delegation returned", tc.harness, def.Key)
				continue
			}
			for _, pair := range []struct {
				kind, text string
			}{
				{"Text", d.Text},
				{"Round", round},
			} {
				if pair.text == "" {
					t.Errorf("%s %s %s is empty", tc.harness, def.Key, pair.kind)
				}
				for _, bad := range []string{"haiku-worker", "sonnet-worker", "Sonnet worker", "Agent tool", "SendMessage"} {
					if strings.Contains(pair.text, bad) {
						t.Errorf("%s %s %s leaked Claude primitive %q:\n%s", tc.harness, def.Key, pair.kind, bad, pair.text)
					}
				}
			}
		}
	}
}

// WP-2260: review rounds for an Antigravity session render Antigravity-adapted
// delegation Round guidance in delivered findings, without Claude-only terms.
func TestCLIPolledSessionReviewRoundUsesHarnessDelegationText(t *testing.T) {
	for _, tc := range []struct {
		arm       string
		wantParts []string
		forbid    []string
	}{
		{delegArmScouts, []string{"arm scouts", "delegate_task", "fanout-coordinator", "claudeAgent/claude-haiku-5-5"}, nil},
		{delegArmManager, []string{"arm manager", `native invoke_subagent with model: "inherit"`, "fresh delegate_task to antigravity/gemini-4-neon, not t3_thread_send"}, []string{"claudeAgent/claude-sonnet-5-5"}},
	} {
		t.Run(tc.arm, func(t *testing.T) {
			a, _, _ := firstEnv(t)
			_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

			ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
			sid := a.s.EnsureCLISession(a.ctx, ag, "antigravity-deleg-"+tc.arm, "laptop", "antigravity", "/work/app")
			if sid == 0 {
				t.Fatal("EnsureCLISession returned 0")
			}
			ag.Session = sid

			task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Delegation round " + tc.arm, Agent: "google/antigravity"})
			if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`INSERT INTO delegation_assignments(issue_id, arm, policy, assigned_at, harness) VALUES (?, ?, 'thompson', 1, 'antigravity')`, task.ID, tc.arm); err != nil {
				t.Fatal(err)
			}

			res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: "wp-ag-deleg-" + tc.arm, Title: task.Title, Body: "Changes.",
				Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
			})
			if err != nil || res.Held == "" {
				t.Fatalf("OpenPullRequest: res=%+v err=%v", res, err)
			}

			a.tick(time.Second)
			var auditID int64
			if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE 'review-round:%' ORDER BY id DESC LIMIT 1`).Scan(&auditID); err != nil {
				t.Fatalf("review audit not queued: %v", err)
			}
			if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1 issue', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
				VALUES (?, 1, 'Missing nil check', 'internal/core/foo.go', 42, 'high', 'Nil dereference.')`, auditID); err != nil {
				t.Fatal(err)
			}
			a.tick(reviewAuditRecheck + time.Second)

			news, err := a.s.AwaitShipNews(a.ctx, ag, "antigravity-deleg-"+tc.arm, "laptop", task.Key, 50*time.Millisecond)
			if err != nil {
				t.Fatal(err)
			}
			if news.Outcome != ShipNewsFindings {
				t.Fatalf("AwaitShipNews = %+v, want findings", news)
			}
			for _, want := range tc.wantParts {
				if !strings.Contains(news.Text, want) {
					t.Errorf("round prompt missing %q:\n%s", want, news.Text)
				}
			}
			for _, bad := range append([]string{"haiku-worker", "sonnet-worker", "Sonnet worker", "Agent tool", "SendMessage"}, tc.forbid...) {
				if strings.Contains(news.Text, bad) {
					t.Errorf("round prompt must not contain %q:\n%s", bad, news.Text)
				}
			}
		})
	}
}

// WP-2260: when a task drawn on one harness is taken over by another harness,
// delegationArm updates the recorded harness and marks thompson rows 'mixed'
// (not high-risk 'excluded') so per-harness estimates never mix treatments.
// Also verifies DB-backed DelegationPolicy partitioning and reverse / best-row
// takeovers.
func TestDelegationCrossHarnessTakeoverExcludesEstimate(t *testing.T) {
	e := newPolEnv(t)
	e.usageSeen()
	cl := agentActor(e.me, "anthropic/claude-code")
	ag := &Actor{User: e.me.User, Agent: "google/antigravity"}
	ag.Session = e.s.EnsureCLISession(e.ctx, ag, "ag-takeover-1", "box", "antigravity", "/work/app")

	// Find a task drawn as scouts or manager on Claude first, plus one clean Antigravity draw.
	var i *IssueDetail
	var drawn *DelegationArm
	for k := range 30 {
		cand := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: fmt.Sprintf("Takeover %d", k)})
		d := e.delegation(cl, cand, true)
		if d != nil && d.Arm != delegArmNone {
			i, drawn = cand, d
			break
		}
	}
	if i == nil {
		t.Fatal("failed to draw a non-none arm on Claude")
	}
	if drawn.Policy != "thompson" {
		t.Fatalf("initial draw policy = %q, want thompson", drawn.Policy)
	}

	// Antigravity takes over the same task: marks policy='mixed', keeps the
	// original draw harness ('claude') without flipping, and renders Antigravity text.
	taken := e.delegation(ag, i, true)
	if taken == nil || taken.Arm != drawn.Arm || taken.Policy != "mixed" {
		t.Fatalf("cross-harness takeover = %+v, want arm=%s policy=mixed", taken, drawn.Arm)
	}
	if !strings.Contains(taken.Text, "delegate_task") || strings.Contains(taken.Text, "haiku-worker") {
		t.Fatalf("takeover text not adapted for antigravity:\n%s", taken.Text)
	}
	var storedPolicy, storedHarness string
	if err := e.s.db.R.QueryRow(`SELECT policy, harness FROM delegation_assignments WHERE issue_id = ?`, i.ID).Scan(&storedPolicy, &storedHarness); err != nil {
		t.Fatal(err)
	}
	if storedPolicy != "mixed" || storedHarness != "claude" {
		t.Fatalf("stored row = (policy=%q, harness=%q), want (mixed, claude)", storedPolicy, storedHarness)
	}
	// DB-backed DelegationPolicy keeps the mixed row out of Drawn and Excluded
	// while reporting Mixed=1, and routes a clean Antigravity draw into ByHarness.
	agClean := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Clean AG draw"})
	if d := e.delegation(ag, agClean, true); d == nil || d.Policy != "thompson" {
		t.Fatalf("clean AG draw = %+v", d)
	}
	e.s.delegPol = nil
	rep, err := e.s.DelegationPolicy(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Mixed != 1 || rep.Excluded != 0 {
		t.Errorf("claude report Mixed=%d Excluded=%d, want Mixed=1 Excluded=0", rep.Mixed, rep.Excluded)
	}
	var drawnSum int
	for _, a := range rep.Arms {
		drawnSum += a.Drawn
		if a.Arm == drawn.Arm && a.Drawn != 0 {
			t.Errorf("mixed row for %s should not count as Drawn: %+v", drawn.Arm, a)
		}
	}
	if wantDrawn := rep.Given - rep.Excluded - rep.Best - rep.Mixed; drawnSum != wantDrawn {
		t.Errorf("claude Drawn sum = %d, want %d (Given=%d Mixed=%d)", drawnSum, wantDrawn, rep.Given, rep.Mixed)
	}
	if rep.ByHarness["antigravity"] == nil || rep.ByHarness["antigravity"].Given != 1 {
		t.Fatalf("expected DB-backed ByHarness[antigravity] with 1 clean draw: %+v", rep.ByHarness)
	}
	if !strings.Contains(rep.String(), "1 mixed-harness") {
		t.Errorf("report String() missing mixed-harness count:\n%s", rep.String())
	}
	// JSON serialization of mixed and by_harness (present when populated, omitted on Claude-only clean report).
	rawRep, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	var repJSON map[string]any
	if err := json.Unmarshal(rawRep, &repJSON); err != nil {
		t.Fatal(err)
	}
	if repJSON["mixed"] != float64(1) {
		t.Errorf("JSON mixed = %v, want 1 (%s)", repJSON["mixed"], string(rawRep))
	}
	if bh, ok := repJSON["by_harness"].(map[string]any); !ok || bh["antigravity"] == nil {
		t.Errorf("JSON by_harness missing antigravity: %s", string(rawRep))
	}
	claudeOnlyRep := delegPolicyFrom(delegRowsOf(delegArmScouts, 3, 2, e.clockNow(), true), e.clockNow()).report(e.clockNow())
	rawClaudeOnly, err := json.Marshal(claudeOnlyRep)
	if err != nil {
		t.Fatal(err)
	}
	var claudeOnlyJSON map[string]any
	if err := json.Unmarshal(rawClaudeOnly, &claudeOnlyJSON); err != nil {
		t.Fatal(err)
	}
	if _, hasBH := claudeOnlyJSON["by_harness"]; hasBH {
		t.Errorf("Claude-only JSON must omit by_harness: %s", string(rawClaudeOnly))
	}
	if _, hasMixed := claudeOnlyJSON["mixed"]; hasMixed {
		t.Errorf("Claude-only JSON with 0 mixed must omit mixed: %s", string(rawClaudeOnly))
	}

	// Resolved mixed row with extreme cost is excluded from pol.measured,
	// per-arm Measured, and fitted Effect (fails if policy != 'thompson' filter is removed).
	now := e.clockNow()
	baseRows := append(delegRowsOf(delegArmNone, 12, 4, now, true), delegRowsOf(delegArmScouts, 12, 4, now, true)...)
	basePol := delegPolicyFrom(baseRows, now)
	baseRep := basePol.report(now)
	mixedOutlier := delegRowsOf(delegArmScouts, 1, 5000, now, true)[0]
	mixedOutlier.policy = "mixed"
	withMixedPol := delegPolicyFrom(append(slices.Clone(baseRows), mixedOutlier), now)
	withMixedRep := withMixedPol.report(now)
	if withMixedPol.measured != basePol.measured || withMixedRep.Mixed != 1 {
		t.Errorf("resolved mixed row changed measured=%d (base %d) or Mixed=%d", withMixedPol.measured, basePol.measured, withMixedRep.Mixed)
	}
	var baseScouts, mixedScouts, thompScouts DelegationArmReport
	for _, a := range baseRep.Arms {
		if a.Arm == delegArmScouts {
			baseScouts = a
		}
	}
	for _, a := range withMixedRep.Arms {
		if a.Arm == delegArmScouts {
			mixedScouts = a
		}
	}
	if mixedScouts.Measured != baseScouts.Measured || math.Abs(mixedScouts.Effect-baseScouts.Effect) > 1e-9 {
		t.Errorf("resolved mixed row contaminated scouts estimate: got %+v, base %+v", mixedScouts, baseScouts)
	}
	thompOutlier := *mixedOutlier
	thompOutlier.policy = "thompson"
	withThompPol := delegPolicyFrom(append(slices.Clone(baseRows), &thompOutlier), now)
	for _, a := range withThompPol.report(now).Arms {
		if a.Arm == delegArmScouts {
			thompScouts = a
		}
	}
	if thompScouts.Measured != baseScouts.Measured+1 || math.Abs(thompScouts.Effect-baseScouts.Effect) < 0.05 {
		t.Errorf("control thompson outlier should shift Measured/Effect: got %+v, base %+v", thompScouts, baseScouts)
	}

	// Alternating harnesses under the same task keep original harness='claude'
	// and neither session loses its own harness's review-round line.
	res, err := e.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, state, started_at, last_seen_at) VALUES (?, 'box', 'cl-alt-1', 'claude', 'anthropic/claude-code', 'working', 1, 1)`, e.me.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	clSID, _ := res.LastInsertId()
	if line := e.s.delegationRoundLine(e.ctx, i.ID, ag.Session); line != delegArmRound(drawn.Arm, "antigravity") {
		t.Errorf("antigravity round line after takeover =\n%q\nwant:\n%q", line, delegArmRound(drawn.Arm, "antigravity"))
	}
	if line := e.s.delegationRoundLine(e.ctx, i.ID, clSID); line != delegArmRound(drawn.Arm, "claude") {
		t.Errorf("claude round line after alternating harness =\n%q\nwant:\n%q", line, delegArmRound(drawn.Arm, "claude"))
	}

	// Reverse takeover (antigravity back to claude) stays 'mixed' and keeps original harness.
	back := e.delegation(cl, i, true)
	if back == nil || back.Policy != "mixed" || !strings.Contains(back.Text, "haiku-worker") {
		t.Fatalf("reverse takeover = %+v, want mixed with Claude text", back)
	}
	if err := e.s.db.R.QueryRow(`SELECT policy, harness FROM delegation_assignments WHERE issue_id = ?`, i.ID).Scan(&storedPolicy, &storedHarness); err != nil {
		t.Fatal(err)
	}
	if storedPolicy != "mixed" || storedHarness != "claude" {
		t.Fatalf("after reverse takeover = (policy=%q, harness=%q), want (mixed, claude)", storedPolicy, storedHarness)
	}

	// Repeated and concurrent cross-harness reads on an existing row stay idempotent
	// (policy='mixed', harness unchanged, each caller gets its own harness text).
	readStart := make(chan struct{})
	readErrs := make(chan error, 6)
	for n := range 3 {
		go func(k int) {
			<-readStart
			d, err := e.s.delegationArm(e.ctx, ag, i.Issue, "next")
			if err != nil {
				readErrs <- err
				return
			}
			if d == nil || d.Arm != drawn.Arm || d.Policy != "mixed" || !strings.Contains(d.Text, "delegate_task") {
				readErrs <- fmt.Errorf("ag concurrent read %d: %+v", k, d)
				return
			}
			if line := e.s.delegationRoundLine(e.ctx, i.ID, ag.Session); line != delegArmRound(drawn.Arm, "antigravity") {
				readErrs <- fmt.Errorf("ag concurrent round %d: %q", k, line)
				return
			}
			readErrs <- nil
		}(n)
		go func(k int) {
			<-readStart
			d, err := e.s.delegationArm(e.ctx, cl, i.Issue, "next")
			if err != nil {
				readErrs <- err
				return
			}
			if d == nil || d.Arm != drawn.Arm || d.Policy != "mixed" || !strings.Contains(d.Text, "haiku-worker") {
				readErrs <- fmt.Errorf("cl concurrent read %d: %+v", k, d)
				return
			}
			if line := e.s.delegationRoundLine(e.ctx, i.ID, clSID); line != delegArmRound(drawn.Arm, "claude") {
				readErrs <- fmt.Errorf("cl concurrent round %d: %q", k, line)
				return
			}
			readErrs <- nil
		}(n)
	}
	close(readStart)
	for range 6 {
		if err := <-readErrs; err != nil {
			t.Fatal(err)
		}
	}
	if err := e.s.db.R.QueryRow(`SELECT policy, harness FROM delegation_assignments WHERE issue_id = ?`, i.ID).Scan(&storedPolicy, &storedHarness); err != nil {
		t.Fatal(err)
	}
	if storedPolicy != "mixed" || storedHarness != "claude" {
		t.Fatalf("after concurrent cross-harness reads = (policy=%q, harness=%q), want (mixed, claude)", storedPolicy, storedHarness)
	}

	// Takeover of a 'best' row preserves policy 'best' and adapts text.
	bestIss := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Best row takeover"})
	e.exec(`INSERT INTO delegation_assignments(issue_id, arm, policy, assigned_at, harness) VALUES (?, 'scouts', 'best', 1, 'claude')`, bestIss.ID)
	bestTaken := e.delegation(ag, bestIss, true)
	if bestTaken == nil || bestTaken.Policy != "best" || !strings.Contains(bestTaken.Text, "delegate_task") {
		t.Fatalf("best row takeover = %+v, want policy=best with antigravity text", bestTaken)
	}

	// Evidence-free backfilled row (harness='unknown') is NOT misrecorded as a
	// cross-harness takeover when Claude or Antigravity touches it via IssueArms
	// or recordDelegationRoundHarness; it stays ('thompson', 'unknown'), still
	// renders the caller's harness text, and stays out of Claude's partition.
	unkIss := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Unknown harness row"})
	e.exec(`INSERT INTO delegation_assignments(issue_id, arm, policy, assigned_at, harness) VALUES (?, 'scouts', 'thompson', 1, 'unknown')`, unkIss.ID)
	if d := e.delegation(cl, unkIss, true); d == nil || d.Policy != "thompson" || !strings.Contains(d.Text, "haiku-worker") {
		t.Fatalf("claude access to unknown row = %+v, want policy=thompson with Claude text", d)
	}
	if err := e.s.recordDelegationRoundHarness(e.ctx, unkIss.ID, clSID); err != nil {
		t.Fatal(err)
	}
	if d := e.delegation(ag, unkIss, true); d == nil || d.Policy != "thompson" || !strings.Contains(d.Text, "delegate_task") {
		t.Fatalf("antigravity access to unknown row = %+v, want policy=thompson with Antigravity text", d)
	}
	if err := e.s.recordDelegationRoundHarness(e.ctx, unkIss.ID, ag.Session); err != nil {
		t.Fatal(err)
	}
	if err := e.s.db.R.QueryRow(`SELECT policy, harness FROM delegation_assignments WHERE issue_id = ?`, unkIss.ID).Scan(&storedPolicy, &storedHarness); err != nil {
		t.Fatal(err)
	}
	if storedPolicy != "thompson" || storedHarness != "unknown" {
		t.Fatalf("unknown row after accesses = (policy=%q, harness=%q), want (thompson, unknown)", storedPolicy, storedHarness)
	}

	// A resolved task's trial window is closed: a later claim or review round
	// from another harness is not a takeover and keeps the Claude row
	// ('thompson', 'claude'); once reopened, the same access marks it 'mixed'.
	doneIss := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Resolved Claude row"})
	e.exec(`INSERT INTO delegation_assignments(issue_id, arm, policy, assigned_at, harness) VALUES (?, 'scouts', 'thompson', 1, 'claude')`, doneIss.ID)
	e.exec(`UPDATE issues SET resolved_at = ? WHERE id = ?`, e.s.nowMS(), doneIss.ID)
	if d := e.delegation(ag, doneIss, true); d == nil || d.Policy != "thompson" || !strings.Contains(d.Text, "delegate_task") {
		t.Fatalf("antigravity access to resolved claude row = %+v, want policy=thompson with Antigravity text", d)
	}
	if err := e.s.recordDelegationRoundHarness(e.ctx, doneIss.ID, ag.Session); err != nil {
		t.Fatal(err)
	}
	if err := e.s.db.R.QueryRow(`SELECT policy, harness FROM delegation_assignments WHERE issue_id = ?`, doneIss.ID).Scan(&storedPolicy, &storedHarness); err != nil {
		t.Fatal(err)
	}
	if storedPolicy != "thompson" || storedHarness != "claude" {
		t.Fatalf("resolved claude row after antigravity accesses = (policy=%q, harness=%q), want (thompson, claude)", storedPolicy, storedHarness)
	}
	e.exec(`UPDATE issues SET resolved_at = NULL WHERE id = ?`, doneIss.ID)
	if d := e.delegation(ag, doneIss, true); d == nil || d.Policy != "mixed" {
		t.Fatalf("antigravity access to reopened claude row = %+v, want policy=mixed", d)
	}

	// Concurrent first-draw conflict across harnesses: atomic ON CONFLICT DO UPDATE
	// marks a thompson row 'mixed' when a second harness loses the INSERT race, and
	// both callers receive non-nil results for the same arm adapted to their harness.
	a1 := &Actor{User: e.me.User, Agent: "google/gemini-2.5-pro", AgentEnv: "google/gemini-cli"}
	a2 := &Actor{User: e.me.User, Agent: "google/gemini-2.5-pro"}
	type raceRes struct {
		who string
		out *IssueArms
		err error
	}
	for iter := range 5 {
		raceIss := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: fmt.Sprintf("Concurrent harness draw %d", iter)})
		e.exec(`UPDATE issues SET claimed_by = 'google/gemini-2.5-pro', claimed_at = ? WHERE id = ?`, e.s.nowMS(), raceIss.ID)
		e.s.delegPol = nil
		raceStart := make(chan struct{})
		raceCh := make(chan raceRes, 2)
		go func() {
			<-raceStart
			out, err := e.s.IssueArms(e.ctx, a1, raceIss.Key, IssueArmsInput{Via: "next", Delegation: true})
			raceCh <- raceRes{"gemini-cli", out, err}
		}()
		go func() {
			<-raceStart
			out, err := e.s.IssueArms(e.ctx, a2, raceIss.Key, IssueArmsInput{Via: "next", Delegation: true})
			raceCh <- raceRes{"antigravity", out, err}
		}()
		close(raceStart)
		gotRace := map[string]*DelegationArm{}
		for range 2 {
			r := <-raceCh
			if r.err != nil {
				t.Fatalf("iter %d %s concurrent IssueArms: %v", iter, r.who, r.err)
			}
			if r.out == nil || r.out.Delegation == nil {
				t.Fatalf("iter %d %s concurrent IssueArms returned nil Delegation: %+v", iter, r.who, r.out)
			}
			gotRace[r.who] = r.out.Delegation
		}
		if gotRace["gemini-cli"].Arm != gotRace["antigravity"].Arm {
			t.Fatalf("iter %d concurrent draw returned mismatched arms: %+v vs %+v", iter, gotRace["gemini-cli"], gotRace["antigravity"])
		}
		if gotRace["gemini-cli"].Arm != delegArmNone {
			if strings.Contains(gotRace["gemini-cli"].Text, "delegate_task") {
				t.Errorf("iter %d gemini-cli got antigravity text:\n%s", iter, gotRace["gemini-cli"].Text)
			}
			if !strings.Contains(gotRace["antigravity"].Text, "delegate_task") {
				t.Errorf("iter %d antigravity missing delegate_task:\n%s", iter, gotRace["antigravity"].Text)
			}
		}
		if err := e.s.db.R.QueryRow(`SELECT policy FROM delegation_assignments WHERE issue_id = ?`, raceIss.ID).Scan(&storedPolicy); err != nil {
			t.Fatal(err)
		}
		if storedPolicy != "mixed" {
			t.Fatalf("iter %d concurrent cross-harness draw policy = %q, want mixed", iter, storedPolicy)
		}
	}
}

// WP-2260 (c9441): an evidence-free caller (no session row, no AgentEnv, no
// harness-identifying Agent — e.g. a bare MCP caller or "mcp" transport label)
// must never mark an attributed non-Claude thompson row 'mixed', must render
// the stored draw harness's guidance (matching delegationRoundLine), and on a
// first draw must record harness='unknown' rather than polluting Claude's
// partition.
func TestDelegationEvidenceFreeActorDoesNotMarkMixed(t *testing.T) {
	e := newPolEnv(t)
	e.usageSeen()

	bareMCP := &Actor{User: e.me.User, MCP: true}
	mcpNamed := &Actor{User: e.me.User, Agent: "mcp"}

	// 1. Existing codex/cursor thompson rows accessed by evidence-free callers
	// stay ('thompson', storedHarness) and render the stored harness's text.
	for _, tc := range []struct {
		harness string
		wantSub string
	}{
		{"codex", "via spawn_agent"},
		{"cursor", "using your harness's subagent tool"},
	} {
		for _, caller := range []*Actor{bareMCP, mcpNamed} {
			iss := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "No-id caller on " + tc.harness})
			e.exec(`INSERT INTO delegation_assignments(issue_id, arm, policy, assigned_at, harness) VALUES (?, 'scouts', 'thompson', 1, ?)`, iss.ID, tc.harness)
			got := e.delegation(caller, iss, true)
			if got == nil || got.Arm != delegArmScouts || got.Policy != "thompson" {
				t.Fatalf("caller %+v on %s row: got %+v, want arm=scouts policy=thompson", caller, tc.harness, got)
			}
			if !strings.Contains(got.Text, tc.wantSub) || strings.Contains(got.Text, "haiku-worker") {
				t.Errorf("caller %+v on %s row text = %q, want %q and no haiku-worker", caller, tc.harness, got.Text, tc.wantSub)
			}
			var storedPolicy, storedHarness string
			if err := e.s.db.R.QueryRow(`SELECT policy, harness FROM delegation_assignments WHERE issue_id = ?`, iss.ID).Scan(&storedPolicy, &storedHarness); err != nil {
				t.Fatal(err)
			}
			if storedPolicy != "thompson" || storedHarness != tc.harness {
				t.Fatalf("caller %+v mutated %s row to (%q, %q), want (thompson, %q)", caller, tc.harness, storedPolicy, storedHarness, tc.harness)
			}
		}
	}

	// 2. First draw by an evidence-free MCP caller stores harness='unknown',
	// stays out of Claude's partition, renders Claude default text for non-none
	// arms, and is not marked 'mixed' when a known harness later accesses it.
	var firstUnk *IssueDetail
	for k := range 45 {
		iss := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: fmt.Sprintf("Bare MCP draw %d", k)})
		d := e.delegation(bareMCP, iss, true)
		if d == nil || d.Policy != "thompson" {
			t.Fatalf("bare MCP draw %d: %+v", k, d)
		}
		var storedHarness string
		if err := e.s.db.R.QueryRow(`SELECT harness FROM delegation_assignments WHERE issue_id = ?`, iss.ID).Scan(&storedHarness); err != nil {
			t.Fatal(err)
		}
		if storedHarness != "unknown" {
			t.Fatalf("bare MCP draw %d stored harness = %q, want unknown", k, storedHarness)
		}
		if d.Arm != delegArmNone {
			if !strings.Contains(d.Text, "haiku-worker") {
				t.Errorf("bare MCP draw %d non-none arm should default to Claude text:\n%s", k, d.Text)
			}
			firstUnk = iss
			break
		}
	}
	if firstUnk == nil {
		t.Fatal("bare MCP did not draw a non-none arm")
	}
	e.s.delegPol = nil
	rep, err := e.s.DelegationPolicy(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Given != 0 {
		t.Errorf("claude report should not include evidence-free 'unknown' draws: Given=%d", rep.Given)
	}
	if rep.ByHarness["unknown"] == nil || rep.ByHarness["unknown"].Given == 0 {
		t.Errorf("expected ByHarness[unknown] to hold evidence-free draws: %+v", rep.ByHarness)
	}
	ag := &Actor{User: e.me.User, Agent: "google/antigravity"}
	if d := e.delegation(ag, firstUnk, true); d == nil || d.Policy != "thompson" || !strings.Contains(d.Text, "delegate_task") {
		t.Fatalf("antigravity access to bare-MCP-drawn row = %+v, want policy=thompson with antigravity text", d)
	}

	// 3. Concurrent first-draw race between a positive-harness caller (codex)
	// and an evidence-free caller (bare MCP) through public IssueArms must never
	// mark the row 'mixed', regardless of who wins the INSERT.
	codexMCP := &Actor{User: e.me.User, MCP: true, AgentEnv: "openai/codex"}
	type raceOut struct {
		who string
		out *IssueArms
		err error
	}
	for iter := range 5 {
		raceIss := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: fmt.Sprintf("Race codex vs bare MCP %d", iter)})
		e.exec(`UPDATE issues SET claimed_by = 'mcp', claimed_at = ? WHERE id = ?`, e.s.nowMS(), raceIss.ID)
		e.s.delegPol = nil
		start := make(chan struct{})
		ch := make(chan raceOut, 2)
		go func() {
			<-start
			out, err := e.s.IssueArms(e.ctx, codexMCP, raceIss.Key, IssueArmsInput{Via: "next", Delegation: true})
			ch <- raceOut{"codex", out, err}
		}()
		go func() {
			<-start
			out, err := e.s.IssueArms(e.ctx, bareMCP, raceIss.Key, IssueArmsInput{Via: "next", Delegation: true})
			ch <- raceOut{"bare-mcp", out, err}
		}()
		close(start)
		for range 2 {
			r := <-ch
			if r.err != nil || r.out == nil || r.out.Delegation == nil {
				t.Fatalf("iter %d %s IssueArms: out=%+v err=%v", iter, r.who, r.out, r.err)
			}
		}
		var storedPolicy string
		if err := e.s.db.R.QueryRow(`SELECT policy FROM delegation_assignments WHERE issue_id = ?`, raceIss.ID).Scan(&storedPolicy); err != nil {
			t.Fatal(err)
		}
		if storedPolicy != "thompson" {
			t.Fatalf("iter %d codex vs bare-MCP race policy = %q, want thompson", iter, storedPolicy)
		}
	}

	// 4. Unrecognized AgentEnv-only caller (without Agent) resolves to "other"
	// and renders generic non-Claude text rather than Claude-only tool names.
	unknownEnv := &Actor{User: e.me.User, MCP: true, AgentEnv: "windsurf/cascade"}
	envIss := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Unknown AgentEnv only"})
	e.exec(`INSERT INTO delegation_assignments(issue_id, arm, policy, assigned_at, harness) VALUES (?, 'scouts', 'thompson', 1, 'other')`, envIss.ID)
	if d := e.delegation(unknownEnv, envIss, true); d == nil || d.Policy != "thompson" || !strings.Contains(d.Text, "using your harness's subagent tool") || strings.Contains(d.Text, "haiku-worker") {
		t.Fatalf("unknown AgentEnv-only caller = %+v, want generic non-Claude text", d)
	}
}
