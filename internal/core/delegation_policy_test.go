package core

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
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
			if json.Unmarshal([]byte(shares), &m) != nil || len(m) != 3 || math.Abs(m[delegArmNone]+m[delegArmScouts2]+m[delegArmManager2]-1) > 0.01 {
				t.Errorf("shares: %s", shares)
			}
		}
	}
	if len(counts) != 3 || counts[delegArmNone] == 0 || counts[delegArmScouts2] == 0 || counts[delegArmManager2] == 0 {
		t.Errorf("want only none, scouts-2 and manager-2 drawn with nothing known: %v", counts)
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

// A review round of a task with a delegation arm says the arm's way, in the
// words of the reviewing session's harness, else of the harness the arm was
// drawn for, else Claude Code's.
func TestDelegationRoundLine(t *testing.T) {
	e := newPolEnv(t)
	i := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Managed"})
	if got := e.s.delegationRoundLine(e.ctx, i.ID, 0); got != "" {
		t.Errorf("no arm: %q", got)
	}
	// A row drawn before the harness was recorded ('') is Claude Code's.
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

	// A session-less round (shipping cleared the claim) speaks to the harness
	// the arm was drawn for; the claim and old runs are not consulted.
	const wantAgyMgrRound = `Gemini 4 Neon implementer (native invoke_subagent with model: "inherit", or a fresh delegate_task to antigravity/gemini-4-neon, not t3_thread_send)`
	e.exec(`UPDATE delegation_assignments SET harness = 'antigravity' WHERE issue_id = ?`, i.ID)
	e.exec(`UPDATE issues SET claimed_by = 'openai/codex' WHERE id = ?`, i.ID)
	if got := e.s.delegationRoundLine(e.ctx, i.ID, 0); !strings.Contains(got, wantAgyMgrRound) || strings.Contains(got, "Sonnet worker") {
		t.Errorf("session-less round on an antigravity draw = %q", got)
	}

	// The reviewing session's harness wins over the draw's, and the row is
	// never changed by a round.
	e.exec(`UPDATE delegation_assignments SET harness = 'claude' WHERE issue_id = ?`, i.ID)
	for _, tc := range []struct {
		cli, agent, want string
	}{
		{"antigravity", "google/antigravity", wantAgyMgrRound},
		{"codex", "openai/codex", "spawn_agent"},
		{"gemini-cli", "google/gemini-cli", "implementation subagent"},
		{"opencode", "opencode", "implementation subagent"},
		// cli "unknown" names no harness: the session's agent does.
		{"unknown", "openai/codex", "spawn_agent"},
	} {
		sid := e.s.EnsureCLISession(e.ctx, &Actor{User: e.me.User, Agent: tc.agent}, "round-"+tc.cli, "box", tc.cli, "/work/app")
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
	var policy, harness string
	if err := e.s.db.R.QueryRow(`SELECT policy, harness FROM delegation_assignments WHERE issue_id = ?`, i.ID).Scan(&policy, &harness); err != nil || policy != "thompson" || harness != "claude" {
		t.Errorf("rounds changed the row: (%q, %q) %v, want (thompson, claude)", policy, harness, err)
	}

	// A failed read is no line, never another harness's.
	gone, cancel := context.WithCancel(e.ctx)
	cancel()
	if got := e.s.delegationRoundLine(gone, i.ID, 999); got != "" {
		t.Errorf("cancelled round line = %q, want empty", got)
	}
	if _, err := e.s.delegationArm(gone, &Actor{User: e.me.User, Agent: "google/antigravity", Session: 999}, i.Issue, "next"); err == nil {
		t.Error("delegationArm with a cancelled context on a session: no error")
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
	rows = append(rows, delegRowsOf(delegArmScouts2, 40, 2, now, true)...)
	rows = append(rows, delegRowsOf(delegArmManager2, 40, 1, now, false)...)
	pol := delegPolicyFrom(rows, now)
	if !strings.Contains(pol.blocked[delegArmManager2], "not done in 14 days") {
		t.Fatalf("manager not blocked: %v", pol.blocked)
	}
	rep := pol.report(now)
	byArm := map[string]DelegationArmReport{}
	for _, a := range rep.Arms {
		byArm[a.Arm] = a
	}
	s := byArm[delegArmScouts2]
	if s.Share < 0.9 || byArm[delegArmManager2].Share != 0 || s.Measured != 40 {
		t.Errorf("shares: %+v", rep.Arms)
	}
	if s.Effect > -0.3 || s.Lo > math.Log(0.5) || s.Hi < math.Log(0.5) {
		t.Errorf("scouts' effect %v [%v, %v], want about %v", s.Effect, s.Lo, s.Hi, math.Log(0.5))
	}
	if s.Done != 40 || s.DoneIn14 != 40 || s.CostMedian <= 0 || byArm[delegArmManager2].Done != 0 {
		t.Errorf("figures: %+v", s.DelegationFigures)
	}
	if out := rep.String(); !strings.Contains(out, delegArmScouts2) || !strings.Contains(out, "out: worse than nothing said") {
		t.Errorf("report text:\n%s", out)
	}
}

// WP-2260: per-harness delegation policies never pool arm effects,
// drawn/measured counts, guard blocks, or Thompson shares across harnesses
// while keeping the strategy keys intact.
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
	rows = append(rows, withHarness(delegRowsOf(delegArmManager2, 40, 1, now, true), "claude")...)
	// Antigravity: manager never finishes -> blocked on Antigravity ONLY.
	rows = append(rows, withHarness(delegRowsOf(delegArmNone, 40, 4, now, true), "antigravity")...)
	rows = append(rows, withHarness(delegRowsOf(delegArmManager2, 40, 1, now, false), "antigravity")...)

	pol := delegPolicyFrom(rows, now)
	clPol := pol.forHarness("claude")
	agPol := pol.forHarness("antigravity")
	cxPol := pol.forHarness("codex")

	if clPol.blocked[delegArmManager2] != "" {
		t.Fatalf("claude manager wrongly blocked by antigravity rows: %q", clPol.blocked[delegArmManager2])
	}
	if !strings.Contains(agPol.blocked[delegArmManager2], "not done in 14 days") {
		t.Fatalf("antigravity manager should be blocked by the 14-day done gate: %v", agPol.blocked)
	}
	if cxPol.blocked[delegArmManager2] != "" || cxPol.measured != 0 {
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
	if clArms[delegArmManager2].Share < 0.9 || clArms[delegArmManager2].Measured != 40 || clArms[delegArmManager2].Done != 40 {
		t.Errorf("claude report contaminated: %+v", clArms[delegArmManager2])
	}
	agRep := rep.ByHarness["antigravity"]
	if agRep == nil {
		t.Fatalf("missing antigravity ByHarness report: %+v", rep.ByHarness)
	}
	agArms := armMap(agRep)
	if agArms[delegArmManager2].Share != 0 || agArms[delegArmManager2].Measured != 40 || agArms[delegArmManager2].Done != 0 {
		t.Errorf("antigravity report wrong: %+v", agArms[delegArmManager2])
	}
	if txt := rep.String(); !strings.Contains(txt, "Harness: antigravity") {
		t.Errorf("report String() missing antigravity section:\n%s", txt)
	}
}

// Retired arms' rows stay in the estimate and the report, labelled so, and
// get no new tasks however cheap they were.
func TestDelegationRetiredArms(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	var rows []*delegRow
	rows = append(rows, delegRowsOf(delegArmNone, 30, 4, now, true)...)
	rows = append(rows, delegRowsOf(delegArmScouts, 30, 1, now, true)...)
	rows = append(rows, delegRowsOf(delegArmManager, 30, 1, now, true)...)
	pol := delegPolicyFrom(rows, now)
	if names, _ := pol.candidates(true); strings.Join(names, " ") != "none scouts-2 manager-2" {
		t.Errorf("candidates = %v", names)
	}
	rep := pol.report(now)
	byArm := map[string]DelegationArmReport{}
	for _, a := range rep.Arms {
		byArm[a.Arm] = a
	}
	for _, arm := range []string{delegArmScouts, delegArmManager} {
		a := byArm[arm]
		if a.Label != arm+" (no longer drawn)" || a.Out != "no longer drawn" || a.Share != 0 || a.Drawn != 30 || a.Measured != 30 || a.Effect >= 0 {
			t.Errorf("%s: %+v", arm, a)
		}
	}
	out := rep.String()
	for _, want := range []string{"\n  scouts (no longer drawn): ", "\n  manager (no longer drawn): ", "may not report API-priced Claude usage into usage_hours"} {
		if !strings.Contains(out, want) {
			t.Errorf("report text missing %q:\n%s", want, out)
		}
	}
}

// The current arms say the same strategy in each harness's tools, with no
// quota figures; delegate_task is only Antigravity's manager-2.
func TestDelegationCurrentArmText(t *testing.T) {
	figures := regexp.MustCompile(`(?i)[0-9]+(\.[0-9]+)? ?%|\b(quota|percent|pace|pacing|threshold|resets?|remaining|headroom)\b|\d{4}-\d\d-\d\d|\d\d:\d\d`)
	for _, h := range []string{"", "claude", "unknown", "antigravity", "codex", "gemini-cli", "opencode", "other"} {
		for _, arm := range []string{delegArmScouts2, delegArmManager2} {
			text, round := delegArmText(arm, h), delegArmRound(arm, h)
			for _, got := range []string{text, round} {
				if !strings.Contains(got, "wp scout") || !strings.Contains(got, "arm "+arm) {
					t.Errorf("%q %s: %q", h, arm, got)
				}
				if m := figures.FindString(got); m != "" {
					t.Errorf("%q %s: quota figure or word %q in %q", h, arm, m, got)
				}
				for _, bad := range []string{"haiku", "sonnet", "claudeAgent/", "gemini-4-neon", "Gemini 4 Neon", "inherit", "SendMessage"} {
					if strings.Contains(strings.ToLower(got), strings.ToLower(bad)) {
						t.Errorf("%q %s: %q in %q", h, arm, bad, got)
					}
				}
				if want := h == "antigravity" && arm == delegArmManager2; strings.Contains(got, "delegate_task") != want {
					t.Errorf("%q %s: delegate_task present = %v, want %v: %q", h, arm, !want, want, got)
				}
			}
		}
	}
	for h, want := range map[string]string{
		"claude": "the Agent tool", "antigravity": `target: { routing: "auto" }`, "codex": "via spawn_agent", "other": "using your harness's subagent tool",
	} {
		if got := delegArmText(delegArmManager2, h); !strings.Contains(got, want) {
			t.Errorf("%s manager-2 missing %q: %q", h, want, got)
		}
	}
	const wantRound = "Delegation (arm manager-2): use wp scout (omit --models) to check findings, and hand findings you judge real to a scoped worker subagent to write the failing test and the fix; read its diff and record each verdict yourself."
	if got := delegArmRound(delegArmManager2, "claude"); got != wantRound {
		t.Errorf("claude manager-2 round = %q", got)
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
// arm keys, and a task already given a retired arm (scouts, manager) is still
// told it in Claude Code's exact text.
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
	// constants so edits to legacyDelegArmDefs cannot slip past the test).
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
		switch d.Arm {
		case delegArmNone:
		case delegArmScouts2:
			sawScouts = true
			if !strings.Contains(d.Text, "wp scout") || strings.Contains(d.Text, "delegate_task") {
				t.Errorf("first-draw scouts-2 text wrong:\n%s", d.Text)
			}
		case delegArmManager2:
			sawManager = true
			if !strings.Contains(d.Text, "delegate_task") || !strings.Contains(d.Text, "not `t3_thread_send`") ||
				strings.Contains(d.Text, "SendMessage") || strings.Contains(d.Text, "gemini-4-neon") {
				t.Errorf("first-draw manager-2 text wrong:\n%s", d.Text)
			}
		default:
			t.Fatalf("first draw %d: retired or unknown arm %q", k, d.Arm)
		}
		if sawScouts && sawManager {
			break
		}
	}
	if !sawScouts || !sawManager {
		t.Fatalf("first-draw antigravity did not draw both arms: scouts-2=%v manager-2=%v", sawScouts, sawManager)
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
	// every non-none arm, drawn now or retired, renders without Claude-only
	// primitives.
	for _, def := range slices.Concat(delegArmDefs, legacyDelegArmDefs) {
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
		{delegArmScouts2, []string{"arm scouts-2", "use wp scout"}, []string{"claudeAgent/", "gemini-4-neon"}},
		{delegArmManager2, []string{"arm manager-2", "use wp scout", `delegate_task (role: "implementation", target: { routing: "auto" }`}, []string{"claudeAgent/", "gemini-4-neon"}},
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

// WP-2260: the harness an arm was drawn for is kept with it and never
// changed. Another harness taking the task over is told the same arm in its
// own tools; the task's outcome stays in the drawing harness's estimate. A
// caller with no harness evidence draws from, and is counted in, Claude
// Code's estimate, as every caller was before.
func TestDelegationHarnessKeptFromTheDraw(t *testing.T) {
	e := newPolEnv(t)
	e.usageSeen()
	cl := agentActor(e.me, "anthropic/claude-code")
	ag := &Actor{User: e.me.User, Agent: "google/antigravity"}
	ag.Session = e.s.EnsureCLISession(e.ctx, ag, "ag-takeover-1", "box", "antigravity", "/work/app")
	clSID := e.s.EnsureCLISession(e.ctx, cl, "cl-takeover-1", "box", "claude", "/work/app")
	stored := func(id int64) (policy, harness string) {
		t.Helper()
		if err := e.s.db.R.QueryRow(`SELECT policy, harness FROM delegation_assignments WHERE issue_id = ?`, id).Scan(&policy, &harness); err != nil {
			t.Fatal(err)
		}
		return
	}

	var i *IssueDetail
	var drawn *DelegationArm
	for k := range 30 {
		cand := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: fmt.Sprintf("Takeover %d", k)})
		if d := e.delegation(cl, cand, true); d != nil && d.Arm != delegArmNone {
			i, drawn = cand, d
			break
		}
	}
	if i == nil || drawn.Policy != "thompson" {
		t.Fatalf("no thompson non-none arm drawn on Claude: %+v", drawn)
	}

	taken := e.delegation(ag, i, true)
	if taken == nil || taken.Arm != drawn.Arm || taken.Policy != "thompson" || taken.Text != delegArmText(drawn.Arm, "antigravity") {
		t.Fatalf("antigravity takeover = %+v, want arm %s, thompson, Antigravity text", taken, drawn.Arm)
	}
	if back := e.delegation(cl, i, true); back == nil || back.Text != drawn.Text {
		t.Fatalf("claude again = %+v, want Claude's text", back)
	}
	if line := e.s.delegationRoundLine(e.ctx, i.ID, ag.Session); line != delegArmRound(drawn.Arm, "antigravity") {
		t.Errorf("antigravity round line = %q", line)
	}
	if line := e.s.delegationRoundLine(e.ctx, i.ID, clSID); line != delegArmRound(drawn.Arm, "claude") {
		t.Errorf("claude round line = %q", line)
	}
	if p, h := stored(i.ID); p != "thompson" || h != "claude" {
		t.Fatalf("row after takeover = (%q, %q), want (thompson, claude)", p, h)
	}

	// An evidence-free caller (a bare MCP client, or the "mcp" label) is
	// told the drawing harness's words on an existing row, and its own first
	// draw stores '' and is Claude Code's.
	bareMCP := &Actor{User: e.me.User, MCP: true}
	mcpNamed := &Actor{User: e.me.User, Agent: "mcp"}
	cx := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Codex draw"})
	e.exec(`INSERT INTO delegation_assignments(issue_id, arm, policy, assigned_at, harness) VALUES (?, 'scouts', 'thompson', 1, 'codex')`, cx.ID)
	for _, caller := range []*Actor{bareMCP, mcpNamed} {
		if d := e.delegation(caller, cx, true); d == nil || d.Text != delegArmText(delegArmScouts, "codex") {
			t.Errorf("evidence-free caller %+v on a codex row = %+v, want Codex text", caller, d)
		}
	}
	var mcpDrawn *IssueDetail
	for k := range 45 {
		iss := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: fmt.Sprintf("Bare MCP draw %d", k)})
		d := e.delegation(bareMCP, iss, true)
		if d == nil || d.Policy != "thompson" {
			t.Fatalf("bare MCP draw %d: %+v", k, d)
		}
		if _, h := stored(iss.ID); h != "" {
			t.Fatalf("bare MCP draw stored harness %q, want ''", h)
		}
		if d.Arm != delegArmNone {
			if d.Text != delegArmText(d.Arm, "claude") {
				t.Errorf("bare MCP %s text is not Claude's:\n%s", d.Arm, d.Text)
			}
			mcpDrawn = iss
			break
		}
	}
	if mcpDrawn == nil {
		t.Fatal("bare MCP drew no non-none arm")
	}

	// An unrecognized AgentEnv names a generic non-Claude harness.
	envIss := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Unknown AgentEnv only"})
	e.exec(`INSERT INTO delegation_assignments(issue_id, arm, policy, assigned_at) VALUES (?, 'scouts', 'thompson', 1)`, envIss.ID)
	if d := e.delegation(&Actor{User: e.me.User, MCP: true, AgentEnv: "windsurf/cascade"}, envIss, true); d == nil || d.Text != delegArmText(delegArmScouts, "other") {
		t.Errorf("unknown AgentEnv caller = %+v, want generic non-Claude text", d)
	}

	// The estimate, read back from the database: Claude's holds the taken-over
	// task, the bare MCP draws, the legacy-'' row and its own draws; the
	// Antigravity draw and the Codex row are fitted apart.
	agClean := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Clean AG draw"})
	if d := e.delegation(ag, agClean, true); d == nil || d.Policy != "thompson" {
		t.Fatalf("clean AG draw = %+v", d)
	}
	var claudeRows, agRows int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FILTER (WHERE harness IN ('', 'claude')), count(*) FILTER (WHERE harness = 'antigravity') FROM delegation_assignments`).Scan(&claudeRows, &agRows); err != nil {
		t.Fatal(err)
	}
	e.s.delegPol = nil
	rep, err := e.s.DelegationPolicy(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Given != claudeRows || agRows != 1 {
		t.Errorf("claude report Given = %d, want %d (antigravity rows %d)", rep.Given, claudeRows, agRows)
	}
	if rep.ByHarness["antigravity"] == nil || rep.ByHarness["antigravity"].Given != 1 || rep.ByHarness["codex"] == nil || rep.ByHarness["codex"].Given != 1 {
		t.Fatalf("by harness = %+v, want antigravity and codex with one task each", rep.ByHarness)
	}
	if _, ok := rep.ByHarness["claude"]; ok {
		t.Error("Claude's estimate is the root, not a by-harness entry")
	}
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	var repJSON map[string]any
	if err := json.Unmarshal(raw, &repJSON); err != nil {
		t.Fatal(err)
	}
	if bh, ok := repJSON["by_harness"].(map[string]any); !ok || bh["antigravity"] == nil {
		t.Errorf("JSON by_harness missing antigravity: %s", raw)
	}
	claudeOnly, err := json.Marshal(delegPolicyFrom(delegRowsOf(delegArmScouts, 3, 2, e.clockNow(), true), e.clockNow()).report(e.clockNow()))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(claudeOnly), "by_harness") {
		t.Errorf("Claude-only JSON must omit by_harness: %s", claudeOnly)
	}
}

// WP-2677 + WP-2722: once newer model versions are observed in the alias
// timeline, legacy Antigravity arms (scouts, manager) resolve to the updated
// aliases while active arms (scouts-2, manager-2) stay static and slug-free.
func TestDelegationLegacyAliasResolutionAndStaticCurrentArms(t *testing.T) {
	e := newPolEnv(t)
	now := e.clockNow()
	e.s.observeModel(e.ctx, "claude-sonnet-5-6", "t3", now)
	e.s.observeModel(e.ctx, "claude-haiku-5-6", "t3", now)
	e.s.observeModel(e.ctx, "gemini-5-neon", "t3", now)

	ag := &Actor{User: e.me.User, Agent: "google/antigravity"}
	ag.Session = e.s.EnsureCLISession(e.ctx, ag, "ag-alias-1", "box", "antigravity", "/work/app")

	withArm := func(arm string) *IssueDetail {
		i := e.issue(e.admin, IssueInput{Project: e.p.Key, Title: "Alias " + arm})
		e.exec(`INSERT INTO delegation_assignments(issue_id, arm, policy, assigned_at, harness) VALUES (?, ?, 'thompson', 1, 'antigravity')`, i.ID, arm)
		return i
	}

	// Legacy Antigravity scouts & manager resolve live aliases.
	legacyScouts := withArm(delegArmScouts)
	ds := e.delegation(ag, legacyScouts, true)
	if ds == nil || !strings.Contains(ds.Text, "claudeAgent/claude-sonnet-5-6") || !strings.Contains(ds.Text, "claudeAgent/claude-haiku-5-6") {
		t.Errorf("legacy antigravity scouts did not resolve live aliases: %+v", ds)
	}
	if round := e.s.delegationRoundLine(e.ctx, legacyScouts.ID, ag.Session); !strings.Contains(round, "claudeAgent/claude-sonnet-5-6") || !strings.Contains(round, "claudeAgent/claude-haiku-5-6") {
		t.Errorf("legacy antigravity scouts round did not resolve live aliases: %q", round)
	}

	legacyMgr := withArm(delegArmManager)
	dm := e.delegation(ag, legacyMgr, true)
	if dm == nil || !strings.Contains(dm.Text, "claudeAgent/claude-sonnet-5-6") || !strings.Contains(dm.Text, "antigravity/gemini-5-neon") {
		t.Errorf("legacy antigravity manager did not resolve live aliases: %+v", dm)
	}
	if round := e.s.delegationRoundLine(e.ctx, legacyMgr.ID, ag.Session); !strings.Contains(round, "antigravity/gemini-5-neon") {
		t.Errorf("legacy antigravity manager round did not resolve live alias: %q", round)
	}

	// Active arms (scouts-2, manager-2) stay completely static and slug-free.
	for _, arm := range []string{delegArmScouts2, delegArmManager2} {
		iss := withArm(arm)
		d := e.delegation(ag, iss, true)
		round := e.s.delegationRoundLine(e.ctx, iss.ID, ag.Session)
		if d == nil || !strings.Contains(d.Text, "wp scout") || !strings.Contains(round, "wp scout") {
			t.Fatalf("%s missing wp scout: d=%+v round=%q", arm, d, round)
		}
		for _, bad := range []string{"claude-sonnet-5-6", "claude-haiku-5-6", "gemini-5-neon", "claudeAgent/", "%"} {
			if strings.Contains(d.Text, bad) || strings.Contains(round, bad) {
				t.Errorf("%s leaked %q into text=%q or round=%q", arm, bad, d.Text, round)
			}
		}
	}
}
