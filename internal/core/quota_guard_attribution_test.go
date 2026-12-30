package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// Antigravity/Gemini usage and Antigravity 3P Claude sessions do not draw from
// the Claude Code subscription quota and must not inflate cli,<machine> or
// skew person vs automation points in QuotaGuard or GuardBaseline (WP-2403).
func TestQuotaGuardExcludesNonClaudeUsage(t *testing.T) {
	g := newGuardEnv(t)
	g.lay(50) // 6 of Claude CLI sessions (4 auto + 2 person) + 1.5 Claude review job

	// Huge Gemini usage in the person's hour (hour 10) and automation's hour (hour 2).
	// gemini-4-neon output is $15/M; 20,000,000 tokens = $300.
	g.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		g.me.User.ID, g.h(2*time.Hour), "devbox", "agy-gemini-1", "acme/app", "gemini-4-neon", 20_000_000)
	g.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		g.me.User.ID, g.h(10*time.Hour), "devbox", "agy-gemini-2", "acme/app", "gemini-4-carbon", 20_000_000)
	g.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		g.me.User.ID, g.h(10*time.Hour), "devbox", "agy-gpt-1", "acme/app", "gpt-oss-120b", 100_000_000)

	// An Antigravity 3P session running Claude draws from antigravity:3p, not Claude Code.
	g.exec(`INSERT INTO agent_sessions(user_id, machine, cli, cli_id, model, title, repo, started_at, last_seen_at) VALUES (?,?,?,?,?,?,?,?,?)`,
		g.me.User.ID, "devbox", "antigravity", "agy-3p-claude", "claude-sonnet-5-5", "agy 3p", "acme/app", g.h(0), g.h(2*time.Hour))
	g.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		g.me.User.ID, g.h(2*time.Hour), "devbox", "agy-3p-claude", "acme/app", "claude-sonnet-5-5", 10_000_000)

	rep, err := g.s.QuotaGuard(g.ctx, g.me, UsageQuery{}, true)
	if err != nil {
		t.Fatal(err)
	}
	c := rep.Now
	if c.Points != 11 || c.Automation != 7 || c.Person != 4 || c.Unexplained != 0 {
		t.Fatalf("points=%v automation=%v person=%v unexplained=%v; want 11, 7, 4, 0", c.Points, c.Automation, c.Person, c.Unexplained)
	}
	if c.CostUSD != 7.5 || c.AutomationUSD != 5.5 {
		t.Fatalf("cost=%v automation_usd=%v; want 7.5, 5.5", c.CostUSD, c.AutomationUSD)
	}
	for _, p := range c.Split.Parts {
		if p.Machine == "devbox" {
			t.Errorf("non-Claude / Antigravity usage leaked into split: %+v", c.Split.Parts)
		}
	}
	if c.Split.RemainderUSD != 0 {
		t.Errorf("split remainder = %v, want 0", c.Split.RemainderUSD)
	}

	// GuardBaseline must include Claude usage and ignore non-Claude models.
	b, err := g.s.guardBaseline(g.ctx, g.me.User.ID, g.clockNow())
	if err != nil {
		t.Fatal(err)
	}
	if b.Models["claude-opus-5-5"] <= 0 {
		t.Fatalf("expected claude-opus-5-5 in baseline models, got %+v", b.Models)
	}
	for m := range b.Models {
		if !isClaudeModel(m) {
			t.Errorf("non-Claude model %q leaked into baseline: %+v", m, b.Models)
		}
	}
}

// Claude mythos models count toward Claude quota, empty-CLI legacy sessions
// and sessions absent from agent_sessions remain Claude Code sessions, and
// non-Claude models with tricky names are excluded (WP-2403, 4589.6, 4589.9).
func TestQuotaGuardMythosAndEmptyCLIFallback(t *testing.T) {
	g := newGuardEnv(t)
	g.reading(-time.Hour, 40)
	g.reading(2*time.Hour, 40)
	g.reading(3*time.Hour, 44) // 4 points in hour 2

	// Legacy session with empty cli in agent_sessions (should still count as Claude).
	g.exec(`INSERT INTO agent_sessions(user_id, machine, cli, cli_id, title, repo, started_at, last_seen_at) VALUES (?,?,?,?,?,?,?,?)`,
		g.me.User.ID, "box", "", "legacy-empty-cli", "legacy", "acme/app", g.h(0), g.h(2*time.Hour))
	// Mythos output price is $50/M -> 40,000 tokens = $2.
	g.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		g.me.User.ID, g.h(2*time.Hour), "box", "legacy-empty-cli", "acme/app", "claude-mythos-5-1", 40_000)

	// Session with no agent_sessions row at all (unregistered local CLI session).
	g.usedOn("laptop", "unregistered-cli", 2*time.Hour, 100_000) // $2 Opus

	rep, err := g.s.QuotaGuard(g.ctx, g.me, UsageQuery{}, true)
	if err != nil {
		t.Fatal(err)
	}
	c := rep.Now
	if c.CostUSD != 4 || c.Person != 4 || c.Unexplained != 0 {
		t.Fatalf("cost=%v person=%v unexplained=%v; want 4, 4, 0", c.CostUSD, c.Person, c.Unexplained)
	}
}

// Runner helper Claude sessions (panel checks, second reads, verifiers, combine)
// recorded in session_ids / helper_session_ids — on both claude and gateway
// audit jobs — must be attributed to runner jobs (automation), never cli,<machine>
// (person), and gateway's own tokens.cost_usd must not count as Claude spend (WP-2403).
func TestQuotaGuardAttributesRunnerHelperSessions(t *testing.T) {
	g := newGuardEnv(t)
	g.reading(-time.Hour, 40)
	g.reading(2*time.Hour, 40)
	g.reading(4*time.Hour, 50) // 10 points over hours 2..3

	// 1. A Claude audit job in hour 2 with main session + 2 Haiku helpers.
	// Main: $2 (uploaded), helpers: $0.50 + $0.50 (h1 uploaded, h2 not uploaded yet).
	g.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		g.me.User.ID, JobAudit, "audit PR #10", "claude",
		`{"helpers":{"cli":"claude","model":"haiku"}}`,
		"done", 600, "automation_step",
		`{"session_id":"main-1","session_ids":["main-1","helper-1","helper-2"],"helper_session_ids":["helper-1","helper-2"],"tokens":{"cost_usd":2},"helpers":[{"check":"quality","cost_usd":0.5},{"check":"verify","cost_usd":0.5},{"check":"reused","reused":true}]}`,
		g.h(2*time.Hour), g.h(2*time.Hour), g.h(2*time.Hour+30*time.Minute))
	g.usedOn("devbox", "main-1", 2*time.Hour, 100_000)  // $2 Opus
	g.usedOn("devbox", "helper-1", 2*time.Hour, 25_000) // $0.50 Opus (arbitrary Claude model for exact $0.50)

	// 2. A Gateway audit job in hour 3 whose main model is non-Claude ($99 gateway cost),
	// with 2 Claude Haiku helper sessions ($1 each, both uploaded).
	g.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		g.me.User.ID, JobAudit, "gateway audit PR #11", "gateway",
		`{"helpers":{"cli":"claude","model":"haiku"}}`,
		"done", 600, "automation_step",
		`{"session_ids":["gw-h1","gw-h2"],"helper_session_ids":["gw-h1","gw-h2"],"tokens":{"cost_usd":99},"helpers":[{"check":"quality","cost_usd":1},{"check":"verify","cost_usd":1}]}`,
		g.h(3*time.Hour), g.h(3*time.Hour), g.h(3*time.Hour+30*time.Minute))
	g.usedOn("devbox", "gw-h1", 3*time.Hour, 50_000) // $1
	g.usedOn("devbox", "gw-h2", 3*time.Hour, 50_000) // $1

	// 3. A non-Claude job with non-Claude helpers (helpers.cli = "codex") must
	// NOT contribute helper cost or link sessions to Claude automation (4589.17).
	g.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		g.me.User.ID, JobAudit, "codex helper audit", "codex",
		`{"helpers":{"cli":"codex","model":"gpt-5"}}`,
		"done", 600, "automation_step",
		`{"session_ids":["codex-h1"],"helper_session_ids":["codex-h1"],"tokens":{"cost_usd":50},"helpers":[{"check":"quality","cost_usd":12}]}`,
		g.h(3*time.Hour), g.h(3*time.Hour), g.h(3*time.Hour+30*time.Minute))

	// 4. A person's own interactive Claude session in hour 3 ($2).
	g.session("person-1", 3*time.Hour, "help me debug")
	g.usedOn("devbox", "person-1", 3*time.Hour, 100_000) // $2

	rep, err := g.s.QuotaGuard(g.ctx, g.me, UsageQuery{}, true)
	if err != nil {
		t.Fatal(err)
	}
	c := rep.Now
	// Hour 2: $3 automation (main $2 + helper-1 $0.50 + unuploaded helper-2 fallback $0.50).
	// Hour 3: $2 automation (gw-h1 $1 + gw-h2 $1; gateway $99 ignored!) + $2 person.
	// Total Claude spend: $7 ($5 automation, $2 person).
	// Points: 10 split by spend ($7): hour 2 gets 3/7*10 = 4.286 (all auto),
	// hour 3 gets 4/7*10 = 5.714 (half auto = 2.857, half person = 2.857).
	// Auto points = 7.143 -> 7.1, Person points = 2.857 -> 2.9.
	if c.CostUSD != 7 || c.AutomationUSD != 5 {
		t.Fatalf("cost=%v automation_usd=%v; want 7 and 5 (split=%+v)", c.CostUSD, c.AutomationUSD, c.Split)
	}
	if c.Automation != 7.1 || c.Person != 2.9 {
		t.Fatalf("automation=%v person=%v; want 7.1 and 2.9", c.Automation, c.Person)
	}
	gotParts := map[string]float64{}
	for _, p := range c.Split.Parts {
		gotParts[p.Source+"/"+p.Machine] = p.CostUSD
	}
	if gotParts["runner/"] != 5 || gotParts["cli/devbox"] != 2 || len(gotParts) != 2 {
		t.Errorf("split parts = %v, want runner/=5 and cli/devbox=2", gotParts)
	}
	if c.Split.RemainderUSD != 0 {
		t.Errorf("remainder = %v, want 0", c.Split.RemainderUSD)
	}
}

// Legacy runner jobs (stored before session_ids existed) still attribute their
// helper sessions run in the job's worktree (.../work/job<ID>-<n>) on the
// machine of the runner that took it, while manual runner jobs stay
// attributed to the person.
func TestQuotaGuardLinksLegacyRunnerWorktreeSessions(t *testing.T) {
	g := newGuardEnv(t)
	g.reading(-time.Hour, 40)
	g.reading(2*time.Hour, 40)
	g.reading(4*time.Hour, 44) // 4 points

	runner := g.exec(`INSERT INTO runners(owner_id, name, hostname, created_at) VALUES (?,?,?,?)`, g.me.User.ID, "devbox", "devbox", g.h(0))
	autoJobID := g.exec(`INSERT INTO runner_jobs(owner_id, runner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		g.me.User.ID, runner, JobAudit, "legacy gateway audit", "gateway",
		`{"helpers":{"cli":"claude","model":"haiku"}}`,
		"done", 600, "automation_step",
		`{"tokens":{"cost_usd":50},"helpers":[{"check":"quality","cost_usd":2}]}`,
		g.h(2*time.Hour), g.h(2*time.Hour), g.h(2*time.Hour+20*time.Minute))

	// Legacy helper session recorded only via usage_sessions.cwd (not in result JSON).
	g.exec(`INSERT INTO usage_sessions(user_id, machine, session, cwd, last_at) VALUES (?,?,?,?,?)`,
		g.me.User.ID, "devbox", "legacy-h1", fmt.Sprintf("/home/claude/.cache/waypoint/runner/work/job%d-98765", autoJobID), g.h(2*time.Hour))
	g.usedOn("devbox", "legacy-h1", 2*time.Hour, 100_000) // $2

	// Unrelated personal directory containing /work/job<ID>-notes (NOT under
	// waypoint-runner) must NOT be stolen from the person (4589.11).
	g.exec(`INSERT INTO usage_sessions(user_id, machine, session, cwd, last_at) VALUES (?,?,?,?,?)`,
		g.me.User.ID, "devbox", "personal-notes", fmt.Sprintf("/home/pat/work/job%d-notes", autoJobID), g.h(3*time.Hour))
	g.usedOn("devbox", "personal-notes", 3*time.Hour, 50_000) // $1

	// Manual runner job must NOT be treated as automation.
	manJobID := g.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		g.me.User.ID, JobAudit, "manual audit", "claude",
		`{}`,
		"done", 600, "manual",
		`{"session_id":"manual-s1","tokens":{"cost_usd":2}}`,
		g.h(3*time.Hour), g.h(3*time.Hour), g.h(3*time.Hour+20*time.Minute))
	g.exec(`INSERT INTO usage_sessions(user_id, machine, session, cwd, last_at) VALUES (?,?,?,?,?)`,
		g.me.User.ID, "devbox", "manual-s1", fmt.Sprintf("/home/claude/.cache/waypoint/runner/work/job%d-11111", manJobID), g.h(3*time.Hour))
	g.usedOn("devbox", "manual-s1", 3*time.Hour, 100_000) // $2

	rep, err := g.s.QuotaGuard(g.ctx, g.me, UsageQuery{}, true)
	if err != nil {
		t.Fatal(err)
	}
	c := rep.Now
	// $2 automation (legacy-h1) + $3 person ($2 manual-s1 + $1 personal-notes) = $5 total.
	if c.CostUSD != 5 || c.AutomationUSD != 2 {
		t.Fatalf("cost=%v automation_usd=%v; want 5 and 2", c.CostUSD, c.AutomationUSD)
	}
	if c.Automation != 1.6 || c.Person != 2.4 {
		t.Fatalf("automation=%v person=%v; want 1.6 and 2.4", c.Automation, c.Person)
	}
}

// A legacy job's worktree is found by the job's own runner and id, not a path
// prefix: under any cache dir (4674.1), through a resolved path (/private/var
// for /var, 4689.1), on the machine whose name or host name the runner has;
// the same path on another machine is that machine's (4689.2).
func TestQuotaGuardLinksLegacySessionsOnTheJobsRunner(t *testing.T) {
	g := newGuardEnv(t)
	g.reading(-time.Hour, 40)
	g.reading(2*time.Hour, 40)
	g.reading(4*time.Hour, 44)
	runner := g.exec(`INSERT INTO runners(owner_id, name, hostname, work_dir, created_at) VALUES (?,?,?,?,?)`,
		g.me.User.ID, "wp-devbox", "devbox", "/var/wp/work", g.h(0))
	autoJobID := g.exec(`INSERT INTO runner_jobs(owner_id, runner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		g.me.User.ID, runner, JobAudit, "custom cache audit", "gateway",
		`{"helpers":{"cli":"claude","model":"haiku"}}`,
		"done", 600, "automation_step",
		`{"tokens":{"cost_usd":50},"helpers":[{"check":"quality","cost_usd":2}]}`,
		g.h(2*time.Hour), g.h(2*time.Hour), g.h(2*time.Hour+20*time.Minute))
	session := func(machine, sess, cwd string, toks int) {
		g.exec(`INSERT INTO usage_sessions(user_id, machine, session, cwd, last_at) VALUES (?,?,?,?,?)`,
			g.me.User.ID, machine, sess, cwd, g.h(2*time.Hour))
		g.usedOn(machine, sess, 2*time.Hour, toks)
	}
	work := fmt.Sprintf("/var/wp/work/job%d-345", autoJobID)
	session("devbox", "custom-h1", work, 100_000)                                            // $2, automation's
	session("DEVBOX", "resolved-h2", "/private"+work+"/cmd", 50_000)                         // $1, automation's
	session("laptop", "other-machine", work, 100_000)                                        // $2, the person's
	session("devbox", "not-a-worktree", fmt.Sprintf("/var/wp/job%d-345", autoJobID), 50_000) // $1, the person's
	// A job<ID>-<n> directory outside the runner's work dir on its own
	// machine is the person's (4745.1).
	session("devbox", "home-lookalike", fmt.Sprintf("/home/pat/work/job%d-1", autoJobID), 50_000) // $1, the person's

	rep, err := g.s.QuotaGuard(g.ctx, g.me, UsageQuery{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if c := rep.Now; c.CostUSD != 7 || c.AutomationUSD != 3 {
		t.Fatalf("cost=%v automation_usd=%v; want 7 and 3", c.CostUSD, c.AutomationUSD)
	}
}

// A session's machine is what WAYPOINT_MACHINE or the host name said where
// its usage was read, which need not be the runner's name or host name: the
// machine the job's own main session was read on is the runner's too, for a
// job whose runner is gone as well (4745.2).
func TestQuotaGuardLinksLegacySessionsOnTheMainSessionsMachine(t *testing.T) {
	g := newGuardEnv(t)
	g.reading(-time.Hour, 40)
	g.reading(2*time.Hour, 40)
	g.reading(4*time.Hour, 44)
	runner := g.exec(`INSERT INTO runners(owner_id, name, hostname, created_at) VALUES (?,?,?,?)`,
		g.me.User.ID, "wp-a", "hostB", g.h(0))
	job := func(runner any, main string) int64 {
		return g.exec(`INSERT INTO runner_jobs(owner_id, runner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			g.me.User.ID, runner, JobAudit, "legacy audit", "gateway",
			`{"helpers":{"cli":"claude","model":"haiku"}}`,
			"done", 600, "automation_step",
			fmt.Sprintf(`{"session_id":%q,"tokens":{"cost_usd":50},"helpers":[{"check":"quality","cost_usd":1}]}`, main),
			g.h(2*time.Hour), g.h(2*time.Hour), g.h(2*time.Hour+20*time.Minute))
	}
	onRunner := job(runner, "main-1")
	orphan := job(nil, "main-2")
	session := func(machine, sess, cwd string, toks int) {
		g.exec(`INSERT INTO usage_sessions(user_id, machine, session, cwd, last_at) VALUES (?,?,?,?,?)`,
			g.me.User.ID, machine, sess, cwd, g.h(2*time.Hour))
		if toks > 0 {
			g.usedOn(machine, sess, 2*time.Hour, toks)
		}
	}
	work := "/home/u/.cache/waypoint/runner/work"
	session("custom-env", "main-1", fmt.Sprintf("%s/job%d-1", work, onRunner), 0)
	session("custom-env", "main-2", fmt.Sprintf("%s/job%d-1", work, orphan), 0)
	session("custom-env", "h1", fmt.Sprintf("%s/job%d-1/src", work, onRunner), 100_000) // $2, automation's
	session("custom-env", "h2", fmt.Sprintf("%s/job%d-1", work, orphan), 100_000)       // $2, automation's
	session("laptop", "elsewhere", fmt.Sprintf("%s/job%d-1", work, onRunner), 50_000)   // $1, the person's

	rep, err := g.s.QuotaGuard(g.ctx, g.me, UsageQuery{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if c := rep.Now; c.CostUSD != 5 || c.AutomationUSD != 4 {
		t.Fatalf("cost=%v automation_usd=%v; want 5 and 4", c.CostUSD, c.AutomationUSD)
	}
}

// guardSpending batches session hour lookups in chunks of 500; verify >500
// linked sessions are all counted accurately across chunk boundaries (4589.21).
func TestQuotaGuardManyLinkedSessionsChunking(t *testing.T) {
	g := newGuardEnv(t)
	g.reading(-time.Hour, 40)
	g.reading(2*time.Hour, 40)
	g.reading(3*time.Hour, 45)
	const n = 505
	ids := make([]string, n)
	for i := range n {
		ids[i] = fmt.Sprintf("chunk-h-%03d", i)
		// 500 output tokens of Opus ($20/M) = $0.01 per session -> $5.05 total.
		g.usedOn("devbox", ids[i], 2*time.Hour, 500)
	}
	var quoted []string
	for _, id := range ids {
		quoted = append(quoted, fmt.Sprintf("%q", id))
	}
	result := fmt.Sprintf(`{"session_ids":[%s],"tokens":{"cost_usd":50},"helpers":[{"check":"panel","cost_usd":5.05}]}`, strings.Join(quoted, ","))
	g.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		g.me.User.ID, JobAudit, "big panel", "gateway",
		`{"helpers":{"cli":"claude","model":"haiku"}}`,
		"done", 600, "automation_step", result,
		g.h(2*time.Hour), g.h(2*time.Hour), g.h(2*time.Hour+30*time.Minute))

	rep, err := g.s.QuotaGuard(g.ctx, g.me, UsageQuery{}, true)
	if err != nil {
		t.Fatal(err)
	}
	c := rep.Now
	if c.CostUSD != 5.05 || c.AutomationUSD != 5.05 || c.Automation != 5 || c.Person != 0 {
		t.Fatalf("chunked 505 sessions: cost=%v auto_usd=%v auto=%v person=%v; want 5.05, 5.05, 5, 0",
			c.CostUSD, c.AutomationUSD, c.Automation, c.Person)
	}
}

// Live guard spend (guardSpend / RunGuardWatch / QuotaGuardLiveState) ignores
// non-Claude model pulses and Antigravity 3P pulses, and counts Claude helper
// costs on gateway audit jobs (WP-2403).
func TestGuardLiveSpendFiltersNonClaudeAndCountsHelpers(t *testing.T) {
	l := newLiveEnv(t)

	// Antigravity 3P session running Claude on Antigravity.
	l.exec(`INSERT INTO agent_sessions(user_id, machine, cli, cli_id, model, title, repo, started_at, last_seen_at) VALUES (?,?,?,?,?,?,?,?,?)`,
		l.me.User.ID, "box", "antigravity", "agy-3p", "claude-sonnet-5-5", "agy 3p", "acme/app", l.clockNow().UnixMilli(), l.clockNow().UnixMilli())

	l.pulse(nil,
		SessionPulse{Session: "claude-auto", Cost: 10, Auto: true, Model: "claude-sonnet-5-5"},
		SessionPulse{Session: "gemini-auto", Cost: 10, Auto: true, Model: "gemini-4-neon"},
		SessionPulse{Session: "agy-3p", Cost: 10, Auto: true, Model: "claude-sonnet-5-5"},
	)
	l.tick(15 * time.Minute)
	l.pulse(nil,
		SessionPulse{Session: "claude-auto", Cost: 20, Auto: true, Model: "claude-sonnet-5-5"},
		SessionPulse{Session: "gemini-auto", Cost: 500, Auto: true, Model: "gemini-4-neon"},
		SessionPulse{Session: "agy-3p", Cost: 400, Auto: true, Model: "claude-sonnet-5-5"},
	)
	now := l.clockNow()
	// Gateway audit job: $80 gateway cost (not Claude) + $5 Claude helpers.
	l.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		l.me.User.ID, JobAudit, "gw audit", "gateway",
		`{"helpers":{"cli":"claude","model":"haiku"}}`,
		"done", 600, "automation_step",
		`{"tokens":{"cost_usd":80},"helpers":[{"check":"quality","cost_usd":3},{"check":"verify","cost_usd":2},{"check":"old","cost_usd":1,"reused":true}]}`,
		now.Add(-10*time.Minute).UnixMilli(), now.Add(-10*time.Minute).UnixMilli(), now.UnixMilli())

	live, err := l.s.QuotaGuardLiveState(l.ctx, l.me, "", 7)
	if err != nil {
		t.Fatal(err)
	}
	// Expect $10 (claude-auto rise) + $6 (gateway Claude helpers, including the
	// $1 of second reads this job ran on its reused run) = $16 (4588.7).
	if live.HourUSD != 16 {
		t.Fatalf("live HourUSD = %v, want 16 (gemini/agy-3p/gateway leaked, or reused run's new reads dropped?)", live.HourUSD)
	}
	// Burst floor is $60; must NOT hold despite $490 Gemini + $390 Antigravity 3P spend.
	if w := l.watch(); w.Hold != nil {
		t.Fatalf("non-Claude spend triggered a Claude burst hold: %+v", w.Hold)
	}
}

// Claude weekly quota jump alert attributes busiest machine/repo to Claude Code
// usage, not busier Antigravity/Gemini or Antigravity 3P Claude usage (WP-2403, 4589.5).
func TestQuotaTripwireIgnoresNonClaudeUsage(t *testing.T) {
	e := newAnalyticsEnv(t)
	uid := e.me.User.ID
	reset := e.clockNow().Add(3 * 24 * time.Hour).UnixMilli()
	// Antigravity 3P session running Claude on agy3p-box/3p-repo.
	if _, err := e.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli, cli_id, model, title, repo, started_at, last_seen_at) VALUES (?,?,?,?,?,?,?,?,?)`,
		uid, "agy3p-box", "antigravity", "s3p", "claude-sonnet-5-5", "3p", "3p-repo", e.hour(0), e.hour(0)); err != nil {
		t.Fatal(err)
	}
	// Huge Gemini usage on gemini-box/other-repo, huge Antigravity 3P Claude usage
	// on agy3p-box/3p-repo, and smaller Claude Code usage on claude-box/target-repo.
	if _, err := e.s.db.W.Exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES
		(?,?,?,?,?,?,?),
		(?,?,?,?,?,?,?),
		(?,?,?,?,?,?,?)`,
		uid, e.hour(0), "gemini-box", "sg", "other-repo", "gemini-4-neon", 50_000_000,
		uid, e.hour(0), "agy3p-box", "s3p", "3p-repo", "claude-sonnet-5-5", 25_000_000,
		uid, e.hour(0), "claude-box", "sc", "target-repo", "claude-sonnet-5-5", 10_000); err != nil {
		t.Fatal(err)
	}
	send := func(pct float64) {
		if err := e.s.RecordQuota(e.ctx, e.me, UsageQuotaInput{
			Machine: "claude-box", Session: "sc",
			SevenDay: &QuotaWindow{Percent: pct, ResetsAt: reset},
		}); err != nil {
			t.Fatal(err)
		}
	}
	send(30)
	e.setClock(e.clockNow().Add(20 * time.Minute))
	send(38)

	var body string
	if err := e.s.db.R.QueryRow(`SELECT body FROM notifications WHERE kind = ? AND user_id = ?`, NotifyQuota, uid).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "claude-box, target-repo") || strings.Contains(body, "gemini-box") || strings.Contains(body, "agy3p-box") {
		t.Fatalf("tripwire blamed wrong provider/pool: %q", body)
	}
}

// tableFailingQueryer fails every query that reads table, and passes the rest on.
type tableFailingQueryer struct {
	queryer
	table string
}

func (f tableFailingQueryer) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	if strings.Contains(q, f.table) {
		return nil, errors.New("read failed")
	}
	return f.queryer.QueryContext(ctx, q, args...)
}

// The quota-jump alert names a machine only when every read it needs worked:
// without the non-Claude session list an Antigravity session running Claude
// would look like the busiest Claude Code machine (c10381), and without the
// hours there is nothing to name.
func TestQuotaJumpBusiestNamesNoneWhenAReadFails(t *testing.T) {
	e := newAnalyticsEnv(t)
	uid := e.me.User.ID
	if _, err := e.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli, cli_id, model, title, repo, started_at, last_seen_at) VALUES (?,?,?,?,?,?,?,?,?)`,
		uid, "agy3p-box", "antigravity", "s3p", "claude-sonnet-5-5", "3p", "3p-repo", e.hour(0), e.hour(0)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.Exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?), (?,?,?,?,?,?,?)`,
		uid, e.hour(0), "agy3p-box", "s3p", "3p-repo", "claude-sonnet-5-5", 25_000_000,
		uid, e.hour(0), "claude-box", "sc", "target-repo", "claude-sonnet-5-5", 10_000); err != nil {
		t.Fatal(err)
	}
	m, r, err := quotaJumpBusiest(e.ctx, e.s.db.R, uid, e.hour(0))
	if err != nil || m != "claude-box" || r != "target-repo" {
		t.Fatalf("all reads work: %q, %q, %v; want claude-box, target-repo", m, r, err)
	}
	for _, table := range []string{"agent_sessions", "usage_hours"} {
		m, r, err := quotaJumpBusiest(e.ctx, tableFailingQueryer{e.s.db.R, table}, uid, e.hour(0))
		if err == nil || m != "" || r != "" {
			t.Errorf("%s read fails: %q, %q, %v; want no machine and the error", table, m, r, err)
		}
	}
}

// UsageOverview --agent anthropic must not match Gemini models, and Claude
// quota advice must name the top Claude model rather than a Gemini model (WP-2403).
func TestUsageQueryAgentFilterAndQuotaAdvicePoolIsolation(t *testing.T) {
	e := newAnalyticsEnv(t)
	uid := e.me.User.ID
	if _, err := e.s.db.W.Exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, messages, input, output) VALUES
		(?,?,?,?,?,?,?,?,?),
		(?,?,?,?,?,?,?,?,?)`,
		uid, e.hour(0), "devbox", "sg", "acme/app", "gemini-4-neon", 50, 5_000_000, 1_000_000,
		uid, e.hour(0), "devbox", "sc", "acme/app", "claude-sonnet-5-5", 10, 100_000, 50_000); err != nil {
		t.Fatal(err)
	}
	ov, err := e.s.UsageOverview(e.ctx, e.me, UsageQuery{Days: 7, Agent: "anthropic"})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ov.Models {
		if m.Key == "gemini-4-neon" {
			t.Fatalf("UsageQuery{Agent: anthropic} matched %q: %+v", m.Key, ov.Models)
		}
	}
	if len(ov.Models) != 1 || ov.Models[0].Key != "claude-sonnet-5-5" {
		t.Fatalf("models = %+v, want only claude-sonnet-5-5", ov.Models)
	}
	// Non-Claude agent spec ("gemini") must still match Gemini models (4589.12).
	gemOv, err := e.s.UsageOverview(e.ctx, e.me, UsageQuery{Days: 7, Agent: "gemini"})
	if err != nil {
		t.Fatal(err)
	}
	if len(gemOv.Models) != 1 || gemOv.Models[0].Key != "gemini-4-neon" {
		t.Fatalf("gemini models = %+v, want only gemini-4-neon", gemOv.Models)
	}

	// Verify Claude quota advice blames Claude models, not Gemini.
	now := e.clockNow()
	reset := now.Add(4 * 24 * time.Hour).UnixMilli()
	if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES
		(?,?,?,?,?,?,?),
		(?,?,?,?,?,?,?)`,
		uid, now.Add(-24*time.Hour).UnixMilli(), QuotaPoolClaude, "seven_day", 20, reset, "devbox",
		uid, now.Add(-1*time.Hour).UnixMilli(), QuotaPoolClaude, "seven_day", 70, reset, "devbox"); err != nil {
		t.Fatal(err)
	}
	allOv, err := e.s.UsageOverview(e.ctx, e.me, UsageQuery{Days: 7})
	if err != nil {
		t.Fatal(err)
	}
	var qAdv *UsageAdvice
	for i := range allOv.Advice {
		if allOv.Advice[i].Kind == "quota" {
			qAdv = &allOv.Advice[i]
			break
		}
	}
	if qAdv == nil {
		t.Fatalf("expected quota advice, got %+v", allOv.Advice)
	}
	joined := strings.Join(qAdv.Evidence, "\n")
	if strings.Contains(joined, "gemini-4-neon") || !strings.Contains(joined, "claude-sonnet-5-5") {
		t.Fatalf("Claude quota advice blamed wrong model: %q", joined)
	}
}

// Fan-out $/1%-of-week estimation must only count Claude Code spend against the
// Claude seven_day quota window, excluding Gemini and Antigravity 3P Claude
// sessions (WP-2403, 4589.4).
func TestUsdPerWeekPctExcludesNonClaudeModels(t *testing.T) {
	e := newAnalyticsEnv(t)
	uid := e.me.User.ID
	now := e.clockNow()
	reset := now.Add(4 * 24 * time.Hour).UnixMilli()
	if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES
		(?,?,?,?,?,?,?),
		(?,?,?,?,?,?,?)`,
		uid, now.Add(-10*time.Hour).UnixMilli(), QuotaPoolClaude, "seven_day", 10, reset, "devbox",
		uid, now.Add(-1*time.Hour).UnixMilli(), QuotaPoolClaude, "seven_day", 20, reset, "devbox"); err != nil {
		t.Fatal(err)
	}
	// Antigravity 3P session running Claude Opus ($200) must not count against Claude Code quota.
	if _, err := e.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli, cli_id, model, title, repo, started_at, last_seen_at) VALUES (?,?,?,?,?,?,?,?,?)`,
		uid, "devbox", "antigravity", "s3p", "claude-opus-5-5", "3p", "acme/app", e.hour(-2), e.hour(-2)); err != nil {
		t.Fatal(err)
	}
	// $20 of Claude Code Opus + $200 of Antigravity 3P Opus + $300 of Gemini Neon.
	if _, err := e.s.db.W.Exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES
		(?,?,?,?,?,?,?),
		(?,?,?,?,?,?,?),
		(?,?,?,?,?,?,?)`,
		uid, e.hour(-2), "devbox", "sc", "acme/app", "claude-opus-5-5", 1_000_000, // $20
		uid, e.hour(-2), "devbox", "s3p", "acme/app", "claude-opus-5-5", 10_000_000, // $200 (antigravity:3p)
		uid, e.hour(-2), "devbox", "sg", "acme/app", "gemini-4-neon", 20_000_000); err != nil { // $300
		t.Fatal(err)
	}
	book, _, err := e.s.loadPrices(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := e.s.usdPerWeekPct(e.ctx, book, uid, now.UnixMilli())
	if !ok {
		t.Fatal("expected usdPerWeekPct ok=true")
	}
	// Used() = 20% (from 0 to 20), Claude spend = $20 -> $1/pct (not $16/pct!).
	if got < 0.9 || got > 1.1 {
		t.Fatalf("usdPerWeekPct = %v, want ~1.0 (Gemini spend inflated it?)", got)
	}
}

// quotaDeltaInInterval must isolate QuotaPoolClaude five_hour samples from
// Antigravity five_hour samples, and isClaudeModel must recognize mythos (WP-2403).
func TestReviewQuotaDeltaPoolIsolationAndMythos(t *testing.T) {
	e := newAnalyticsEnv(t)
	uid := e.me.User.ID
	now := e.clockNow()
	startMS := now.Add(-20 * time.Minute).UnixMilli()
	endMS := now.Add(-5 * time.Minute).UnixMilli()
	claudeReset := now.Add(3 * time.Hour).UnixMilli()
	agyReset := now.Add(4 * time.Hour).UnixMilli()

	// Claude rose from 20% to 25% (+5 pts). Antigravity has a sample right after start at 80%.
	if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES
		(?,?,?,?,?,?,?),
		(?,?,?,?,?,?,?),
		(?,?,?,?,?,?,?)`,
		uid, startMS-2*60_000, QuotaPoolClaude, "five_hour", 20, claudeReset, "devbox",
		uid, startMS, QuotaPoolAntigravityGemini, "five_hour", 80, agyReset, "devbox",
		uid, endMS, QuotaPoolClaude, "five_hour", 25, claudeReset, "devbox"); err != nil {
		t.Fatal(err)
	}
	pts, ok := e.s.quotaDeltaInInterval(e.ctx, uid, startMS, endMS)
	if !ok || pts != 5 {
		t.Fatalf("quotaDeltaInInterval = (%v, %v), want (5, true)", pts, ok)
	}
	if !isClaudeModel("claude-mythos-5-2") || !isClaudeModel("mythos") {
		t.Errorf("isClaudeModel must recognize mythos")
	}
	if isClaudeModel("gemini-4-neon") || isClaudeModel("gpt-oss-120b") {
		t.Errorf("isClaudeModel falsely matched non-Claude model")
	}
	// Antigravity 3P pool only covers Claude and GPT models, not grok/deepseek/muse (4600.6).
	if !modelInQuotaPool("claude-sonnet-5-5", QuotaPoolAntigravity3P) || !modelInQuotaPool("gpt-5.4", QuotaPoolAntigravity3P) {
		t.Errorf("modelInQuotaPool must include claude and gpt in antigravity:3p")
	}
	if modelInQuotaPool("grok-4", QuotaPoolAntigravity3P) || modelInQuotaPool("deepseek-v4.1-flash", QuotaPoolAntigravity3P) || modelInQuotaPool("gemini-4-neon", QuotaPoolAntigravity3P) {
		t.Errorf("modelInQuotaPool falsely included non-3P model in antigravity:3p")
	}
}

// A non-Claude runner job (e.g. antigravity) with Claude helpers must NOT have
// its non-Claude main driver session attributed to Claude Code automation even
// when session_ids includes the main driver session, and malformed/empty JSON
// in non-Claude runner_jobs rows must not break guardJobs, guardSpend, or
// RunGuardWatch (WP-2403, PR #798 #10220, Audit #4600.1).
func TestQuotaGuardNonClaudeMainWithClaudeHelpersAndMalformedJSON(t *testing.T) {
	g := newGuardEnv(t)
	uid := g.me.User.ID
	h0 := g.h(2 * time.Hour)
	g.reading(-time.Hour, 20)
	g.reading(2*time.Hour, 20)
	g.reading(3*time.Hour, 30)
	// Seed non-Claude jobs with empty/malformed result & input JSON — SQLite
	// json_extract without json_valid fails with "malformed JSON".
	g.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES
		(?, 'agent', 'codex fail', 'codex', '', 'failed', 600, 'automation_step', '', ?, ?, ?),
		(?, 'agent', 'agy fail', 'antigravity', 'not-json', 'failed', 600, 'automation_step', 'plain text error', ?, ?, ?),
		(?, 'audit', 'agy audit', 'antigravity', ?, 'done', 600, 'automation_step', ?, ?, ?, ?)`,
		uid, h0, h0+10_000, h0+20_000,
		uid, h0, h0+10_000, h0+20_000,
		uid,
		`{"helpers":{"cli":"claude","model":"haiku"}}`,
		`{"tokens":{"cost_usd":20.0},"session_id":"agy-main-303","session_ids":["agy-main-303","helper-cl-303"],"helper_session_ids":["helper-cl-303"],"helpers":[{"cost_usd":1.5}]}`,
		h0, h0+30_000, h0+90_000)
	// Register agy-main-303 under cli='antigravity' (Antigravity 3P pool).
	g.exec(`INSERT INTO agent_sessions(user_id, machine, cli, cli_id, model, title, repo, started_at, last_seen_at) VALUES (?,?,?,?,?,?,?,?,?)`,
		uid, "devbox", "antigravity", "agy-main-303", "claude-sonnet-5-5", "agy audit", "acme/app", h0, h0)
	// Usage hours: $20 of Antigravity 3P Claude on agy-main-303 (must be excluded)
	// + $1.5 of Claude Haiku helper on helper-cl-303 (must be automation)
	// + $10 of person's Claude Sonnet.
	g.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES
		(?,?,?,?,?,?,?),
		(?,?,?,?,?,?,?),
		(?,?,?,?,?,?,?)`,
		uid, h0, "devbox", "agy-main-303", "acme/app", "claude-sonnet-5-5", 2_000_000, // $20 (Antigravity 3P)
		uid, h0, "devbox", "helper-cl-303", "acme/app", "claude-haiku-5-5", 300_000, // $1.5 (Claude helper)
		uid, h0, "devbox", "person-s1", "acme/app", "claude-sonnet-5-5", 1_000_000) // $10 (person)

	rep, err := g.s.QuotaGuard(g.ctx, g.me, UsageQuery{}, true)
	if err != nil {
		t.Fatalf("QuotaGuard failed (malformed JSON?): %v", err)
	}
	c := rep.Now
	// Total Claude Code spend should be ~$11.5 ($1.5 helper + $10 person), NOT ~$31.5!
	if c.CostUSD < 11.0 || c.CostUSD > 12.0 {
		t.Fatalf("CostUSD = %.2f, want ~11.50 (Antigravity 3P main leaked into Claude quota?)", c.CostUSD)
	}
	if c.AutomationUSD < 1.4 || c.AutomationUSD > 1.6 {
		t.Fatalf("AutomationUSD = %.2f, want ~1.50", c.AutomationUSD)
	}
	// Live guardSpend and RunGuardWatch must also succeed with malformed JSON rows present.
	autoLive, allLive, err := g.s.guardSpend(g.ctx, uid, time.UnixMilli(h0), time.UnixMilli(h0).Add(time.Hour))
	if err != nil {
		t.Fatalf("guardSpend failed on malformed JSON rows: %v", err)
	}
	if autoLive < 1.4 || autoLive > 1.6 || allLive < 1.4 || allLive > 1.6 {
		t.Fatalf("guardSpend = (%.2f, %.2f), want (~1.50, ~1.50)", autoLive, allLive)
	}
	g.s.RunGuardWatch(g.ctx)

	// Finding 61603: a non-Claude job with NO helpers in input and bare session_ids
	// must NOT attribute non-Claude sub-sessions to Claude automation.
	// Finding 61604: sessHours must skip non-Claude CLI rows just like the main
	// loop so a non-Claude session colliding on session ID does not cancel out a
	// job's remaining Claude cost_usd.
	t.Run("non-claude bare session_ids and sessHours nonClaude skip", func(t *testing.T) {
		g2 := newGuardEnv(t)
		uid2 := g2.me.User.ID
		h := g2.h(2 * time.Hour)
		g2.reading(-time.Hour, 20)
		g2.reading(2*time.Hour, 20)
		g2.reading(3*time.Hour, 30)
		// Codex job with empty input (no helpers) and extra session_ids entry cx-sub.
		g2.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES
			(?, 'agent', 'codex multi', 'codex', '{}', 'done', 600, 'automation_step', ?, ?, ?, ?),
			(?, 'audit', 'claude job', 'claude', '{}', 'done', 600, 'automation_step', ?, ?, ?, ?)`,
			uid2, `{"session_id":"cx-main","session_ids":["cx-main","cx-sub"]}`, h, h+10_000, h+20_000,
			uid2, `{"session_id":"cl-main","session_ids":["cl-main","non-cl-coll"],"tokens":{"cost_usd":3.0}}`, h, h+10_000, h+20_000)
		// non-cl-coll is registered as an Antigravity 3P session with $3 of Claude hours
		// (must NOT zero out cl-main's $3.0 job cost via sessHours!).
		g2.exec(`INSERT INTO agent_sessions(user_id, machine, cli, cli_id, model, title, repo, started_at, last_seen_at) VALUES (?,?,?,?,?,?,?,?,?)`,
			uid2, "devbox", "antigravity", "non-cl-coll", "claude-sonnet-5-5", "agy 3p", "acme/app", h, h)
		g2.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES
			(?,?,?,?,?,?,?),
			(?,?,?,?,?,?,?)`,
			uid2, h, "devbox", "non-cl-coll", "acme/app", "claude-sonnet-5-5", 300_000, // $3 (antigravity:3p -> ignored)
			uid2, h, "devbox", "cx-sub", "acme/app", "claude-sonnet-5-5", 500_000) // $5 (person/unlinked, NOT codex automation)

		rep2, err := g2.s.QuotaGuard(g2.ctx, g2.me, UsageQuery{}, true)
		if err != nil {
			t.Fatal(err)
		}
		// Automation should be exactly $3.0 (cl-main's job cost, not zeroed by non-cl-coll
		// and not inflated by cx-sub's $5). Total Claude cost = $3 + $5 = $8.
		if rep2.Now.AutomationUSD != 3.0 {
			t.Fatalf("AutomationUSD = %.2f, want 3.00 (cost=%.2f)", rep2.Now.AutomationUSD, rep2.Now.CostUSD)
		}
		if rep2.Now.CostUSD != 8.0 {
			t.Fatalf("CostUSD = %.2f, want 8.00", rep2.Now.CostUSD)
		}
	})
}

// jobWorktreeOf reads the job id from a work/job<ID>-<n> directory, a runner's
// worktree under any cache dir, and nothing else (4588.15, 4589.11, 4674.1).
func TestJobWorktreeOf(t *testing.T) {
	for cwd, want := range map[string]int64{
		"/home/u/.cache/waypoint/runner/work/job12-345":         12,
		"/home/u/.cache/waypoint/runner/work/job12-345/cmd/wp":  12,
		"/var/wp/work/job12-345":                                12,
		"/private/var/wp/work/job12-345":                        12,
		`C:\Users\u\AppData\Local\waypoint\runner\work\job9-55`: 9,
		`D:\wp\work\job8-1\src`:                                 8,
		"/x/runner/work/jobs/runner/work/job3-4":                3,
		"/home/u/.cache/waypoint/runner/work/job12":             0,
		"/home/u/.cache/waypoint/runner/work/job12-":            0,
		"/home/u/.cache/waypoint/runner/work/job12-/x":          0,
		"/home/u/.cache/waypoint/runner/work/job12-notes":       0,
		"/home/u/.cache/waypoint/runner/work/job0-1":            0,
		"/var/wp/work/job12-345x":                               0,
		"/var/wp/workjob12-345":                                 0,
		"/var/wp/job12-345":                                     0,
		"/var/wp/work/jobs/job12-345":                           0,
		"":                                                      0,
	} {
		if got, _ := jobWorktreeOf(cwd); got != want {
			t.Errorf("jobWorktreeOf(%q) = %d, want %d", cwd, got, want)
		}
	}
}

// inJobWorkDir takes the default cache layout, or the runner's reported work
// dir also through a symlink or resolved path, and nothing else (4689.1,
// 4745.1).
func TestInJobWorkDir(t *testing.T) {
	for _, tc := range []struct {
		cwd, reported string
		want          bool
	}{
		{"/home/u/.cache/waypoint/runner/work/job12-345/cmd", "", true},
		{`C:\Users\u\AppData\Local\waypoint\runner\work\job9-55`, "", true},
		{"/var/wp/work/job12-345", "/var/wp/work", true},
		{"/var/wp/work/job12-345", "/var/wp/work/", true},
		{"/private/var/wp/work/job12-345", "/var/wp/work", true},
		{"/mnt/big/wp/work/job12-345", "/home/u/wp/work", true},
		{`D:\wp\work\job8-1\src`, "D:/wp/work", true},
		{"/var/wp/work/job12-345", "", false},
		{"/home/pat/work/job12-1", "/var/wp/work", false},
		{"/home/pat/work/job12-1", "", false},
		{"/home/pat/work/job12-1", "/work", false},
		{"/work/job12-1", "/work", true},
	} {
		_, dir := jobWorktreeOf(tc.cwd)
		if got := inJobWorkDir(dir, tc.reported); got != tc.want {
			t.Errorf("inJobWorkDir(%q, %q) = %v, want %v", dir, tc.reported, got, tc.want)
		}
	}
}

// The 7-day advice for an Antigravity pool names the pool in its title and
// blames only that pool's models: Gemini for antigravity:gemini, Claude and
// GPT for antigravity:3p (4588.13).
func TestQuotaAdviceNamesThePoolAndItsModels(t *testing.T) {
	runsOut := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	models := []UsageBreakdown{
		{Key: "claude-sonnet-5-5", Label: "claude-sonnet-5-5", UsageTotals: UsageTotals{Output: 900}},
		{Key: "gemini-4-neon", Label: "gemini-4-neon", UsageTotals: UsageTotals{Output: 300}},
		{Key: "gpt-5.4", Label: "gpt-5.4", UsageTotals: UsageTotals{Output: 100}},
	}
	for _, tc := range []struct{ pool, label, title, blamed, notBlamed string }{
		{QuotaPoolClaude, "Claude Code", "On pace to run out of the 7-day quota", "claude-sonnet-5-5 did 100%", "gemini"},
		{QuotaPoolAntigravityGemini, "Antigravity · Gemini", "On pace to run out of the Antigravity · Gemini 7-day quota", "gemini-4-neon did 100%", "claude"},
		{QuotaPoolAntigravity3P, "Antigravity · 3P", "On pace to run out of the Antigravity · 3P 7-day quota", "claude-sonnet-5-5 did 90%", "gemini"},
	} {
		a := adviceQuota(&UsageOverview{Models: models, Quota: &UsageQuota{Windows: []UsageQuotaWindow{{
			Pool: tc.pool, PoolLabel: tc.label, Span: "seven_day", Status: "will_run_out", RunsOutAt: &runsOut, ResetsAt: runsOut,
		}}}})
		if a == nil {
			t.Fatalf("%s: no advice", tc.pool)
		}
		ev := strings.Join(a.Evidence, "\n")
		if a.Title != tc.title || !strings.Contains(ev, tc.blamed) || strings.Contains(ev, tc.notBlamed) {
			t.Errorf("%s: title %q, evidence %q; want title %q blaming %q", tc.pool, a.Title, ev, tc.title, tc.blamed)
		}
	}
	if !modelInQuotaPool("gemini-4-neon", QuotaPoolAntigravityGemini) || modelInQuotaPool("claude-sonnet-5-5", QuotaPoolAntigravityGemini) {
		t.Errorf("antigravity:gemini must hold Gemini models only")
	}
}

// With no Claude rows in the jump hour, the quota-jump alert falls back to an
// unlabelled model's machine, never a known non-Claude family's; equal Claude
// totals pick the smallest machine, then repo, so the alert is stable (4588.14).
func TestQuotaTripwireFallbackAndTieBreak(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rows  [][4]any // machine, repo, model, output
		blame string
	}{
		{"unlabelled fallback", [][4]any{
			{"gemini-box", "g-repo", "gemini-4-neon", 50_000_000},
			{"legacy-box", "l-repo", "", 10_000},
		}, "legacy-box, l-repo"},
		{"tie break", [][4]any{
			{"box-b", "r", "claude-sonnet-5-5", 10_000},
			{"box-a", "z", "claude-sonnet-5-5", 10_000},
			{"box-a", "y", "claude-sonnet-5-5", 10_000},
		}, "box-a, y"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newAnalyticsEnv(t)
			uid := e.me.User.ID
			for i, r := range tc.rows {
				if _, err := e.s.db.W.Exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
					uid, e.hour(0), r[0], fmt.Sprintf("s%d", i), r[1], r[2], r[3]); err != nil {
					t.Fatal(err)
				}
			}
			reset := e.clockNow().Add(3 * 24 * time.Hour).UnixMilli()
			send := func(pct float64) {
				if err := e.s.RecordQuota(e.ctx, e.me, UsageQuotaInput{Machine: "box-a", Session: "s0", SevenDay: &QuotaWindow{Percent: pct, ResetsAt: reset}}); err != nil {
					t.Fatal(err)
				}
			}
			send(30)
			e.setClock(e.clockNow().Add(20 * time.Minute))
			send(38)
			var body string
			if err := e.s.db.R.QueryRow(`SELECT body FROM notifications WHERE kind = ? AND user_id = ?`, NotifyQuota, uid).Scan(&body); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(body, tc.blame) {
				t.Fatalf("alert %q, want it to name %q", body, tc.blame)
			}
		})
	}
}

// RunGuardWatch, guardSpend, guardJobs, and escalationRefusedUntil must use the
// partial finished_at index runner_jobs_prune on runner_jobs
// (0297_sqlite_contention_and_doctor_indexes.sql) instead of scanning
// runner_jobs or runner_jobs_owner(owner_id, id) (WP-2500).
func TestGuardQueriesUseFinishedIndex(t *testing.T) {
	e := newAnalyticsEnv(t)
	now := e.clockNow()
	hourAgo := now.Add(-time.Hour).UnixMilli()
	uid := e.me.User.ID

	queries := map[string]struct {
		sql  string
		args []any
	}{
		"RunGuardWatch": {
			sql:  sqlGuardWatchQuery,
			args: []any{hourAgo, hourAgo, now.Add(-guardTripsSpan).UnixMilli()},
		},
		"guardSpend": {
			sql:  sqlGuardSpendQuery,
			args: []any{hourAgo, uid, JobAgent, JobReview, JobAudit, now.UnixMilli()},
		},
		"guardJobs": {
			sql:  sqlGuardJobsQuery,
			args: []any{hourAgo, now.Add(24 * time.Hour).UnixMilli(), uid, JobAgent, JobReview, JobAudit, now.UnixMilli()},
		},
		"escalationRefusedUntil_claude": {
			sql:  sqlEscalationRefusedQuery,
			args: []any{hourAgo, uid, claudeCLI},
		},
		"escalationRefusedUntil_antigravity": {
			sql:  sqlEscalationRefusedQuery,
			args: []any{hourAgo, uid, assessorCLI},
		},
	}

	for name, q := range queries {
		t.Run(name, func(t *testing.T) {
			rows, err := e.s.db.R.QueryContext(e.ctx, "EXPLAIN QUERY PLAN "+q.sql, q.args...)
			if err != nil {
				t.Fatalf("explain %s: %v", name, err)
			}
			defer rows.Close()
			var plans []string
			for rows.Next() {
				var id, parent, notused int
				var detail string
				if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
					t.Fatal(err)
				}
				plans = append(plans, detail)
			}
			joined := strings.Join(plans, "\n")
			usesPrune := strings.Contains(joined, "SEARCH runner_jobs USING INDEX runner_jobs_prune") ||
				strings.Contains(joined, "SEARCH runner_jobs USING COVERING INDEX runner_jobs_prune") ||
				strings.Contains(joined, "SEARCH runner_jobs USING INDEX runner_jobs_guard_window") ||
				strings.Contains(joined, "SEARCH runner_jobs USING COVERING INDEX runner_jobs_guard_window")
			if strings.Contains(joined, "SCAN runner_jobs") || strings.Contains(joined, "runner_jobs_owner") || !usesPrune {
				t.Fatalf("%s did not search runner_jobs via runner_jobs_prune/runner_jobs_guard_window:\n%s", name, joined)
			}
		})
	}
}

// TestQuotaGuardUsesAllFiveIndexesAndFastOnLargeDataset verifies that all five
// 0421 covering indexes are selected by SQLite's query planner for the
// GET /api/v1/usage/guard hot paths and that QuotaGuard(days=14) completes fast
// on a realistic multi-month dataset without O(days^2) blowup (WP-2999).
func TestQuotaGuardUsesAllFiveIndexesAndFastOnLargeDataset(t *testing.T) {
	e := newAnalyticsEnv(t)
	now := e.clockNow()
	uid := e.me.User.ID
	histStartMS := now.Add(-180 * 24 * time.Hour).UnixMilli()
	recentFromMS := now.Add(-14 * 24 * time.Hour).UnixMilli()
	toMS := now.UnixMilli()

	// Seed a realistic 180-day dataset (600 finished runner jobs + 400 usage & agent sessions + 300 quota samples).
	tx, err := e.s.db.W.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range 600 {
		ts := histStartMS + int64(i)*7*3600*1000
		if ts > toMS {
			ts = recentFromMS + int64(i%200)*3600*1000
		}
		if _, err := tx.Exec(`INSERT INTO runner_jobs(owner_id, kind, source, cli, state, input, result, timeout, created_at, started_at, finished_at)
			VALUES (?, ?, 'babysit', 'claude', 'done', '{}', '{}', 600, ?, ?, ?)`,
			uid, JobAgent, ts-60000, ts-30000, ts); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 400 {
		ts := histStartMS + int64(i)*10*3600*1000
		if ts > toMS {
			ts = recentFromMS + int64(i%100)*3600*1000
		}
		sess := fmt.Sprintf("sess-%d", i)
		var lastAt any = ts
		var endedAt any = ts
		if i < 5 {
			lastAt = nil
			endedAt = nil
		}
		cliName := "claude"
		if i%3 == 0 {
			cliName = "antigravity"
		}
		if _, err := tx.Exec(`INSERT INTO usage_sessions(user_id, session, machine, repo, first_at, last_at) VALUES (?, ?, 'box', 'org/app', ?, ?)`,
			uid, sess, ts-60000, lastAt); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO agent_sessions(user_id, machine, cli, cli_id, repo, started_at, last_seen_at, ended_at) VALUES (?, 'box', ?, ?, 'org/app', ?, ?, ?)`,
			uid, cliName, sess, ts-60000, ts, endedAt); err != nil {
			t.Fatal(err)
		}
		if i < 300 {
			qts := recentFromMS + int64(i)*3600*1000
			if _, err := tx.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?, ?, ?, 'seven_day', ?, ?, 'box')`,
				uid, qts, QuotaPoolClaude, float64(i%90), qts+4*24*3600*1000); err != nil {
				t.Fatal(err)
			}
			hourTS := (qts / 3600000) * 3600000
			if _, err := tx.Exec(`INSERT OR IGNORE INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?, ?, 'box', ?, 'org/app', 'claude-sonnet-5-5', 100000)`,
				uid, hourTS, sess); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Seed 14 stored quota_guard_checks rows so QuotaGuard(days=14, fresh=true)
	// genuinely exercises batched guardSpending across all 14 days plus Now.
	for d := range 14 {
		dayTo := now.Truncate(time.Hour).Add(-time.Duration(d) * 24 * time.Hour)
		dayFrom := dayTo.Add(-24 * time.Hour)
		chk := QuotaGuardCheck{
			At:      dayTo,
			From:    dayFrom,
			To:      dayTo,
			CostUSD: 1.5,
			Hours:   []QuotaGuardHour{{Hour: dayFrom, CostUSD: 1.5}},
		}
		repJSON, err := json.Marshal(chk)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO quota_guard_checks(user_id, at, from_at, to_at, breach, report) VALUES (?, ?, ?, ?, 0, ?)`,
			uid, dayTo.UnixMilli(), dayFrom.UnixMilli(), dayTo.UnixMilli(), string(repJSON)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	_, _ = e.s.db.W.Exec(`ANALYZE`)

	// Verify all 5 hot-path queries (using exact production SQL predicates) use
	// covering/selective index SEARCH (never SCAN).
	planChecks := []struct {
		name        string
		sql         string
		args        []any
		wantIndexes []string
	}{
		{
			name:        "usage_sessions_user_session",
			sql:         `SELECT DISTINCT session, machine FROM usage_sessions WHERE user_id = ? AND machine != '' AND session IN (?, ?)`,
			args:        []any{uid, "sess-1", "sess-2"},
			wantIndexes: []string{"usage_sessions_user_session"},
		},
		{
			name:        "usage_sessions_user_null_last",
			sql:         `SELECT session FROM usage_sessions WHERE user_id = ? AND last_at IS NULL`,
			args:        []any{uid},
			wantIndexes: []string{"usage_sessions_user_null_last", "usage_sessions_last"},
		},
		{
			name:        "agent_sessions_user_nonclaude_seen",
			sql:         `SELECT machine, cli_id FROM agent_sessions WHERE user_id = ? AND cli != '' AND cli != 'claude' AND last_seen_at >= ?`,
			args:        []any{uid, recentFromMS},
			wantIndexes: []string{"agent_sessions_user_nonclaude_seen"},
		},
		{
			name:        "agent_sessions_user_nonclaude_open",
			sql:         `SELECT machine, cli_id FROM agent_sessions WHERE user_id = ? AND cli != '' AND cli != 'claude' AND ended_at IS NULL`,
			args:        []any{uid},
			wantIndexes: []string{"agent_sessions_user_nonclaude_open"},
		},
		{
			name:        "runner_jobs_guard_window",
			sql:         `SELECT id FROM runner_jobs WHERE owner_id = ? AND state NOT IN ('queued', 'running') AND finished_at IS NOT NULL AND finished_at >= ? AND finished_at <= ?`,
			args:        []any{uid, recentFromMS, toMS},
			wantIndexes: []string{"runner_jobs_guard_window", "runner_jobs_prune"},
		},
	}
	for _, tc := range planChecks {
		rows, err := e.s.db.R.QueryContext(e.ctx, "EXPLAIN QUERY PLAN "+tc.sql, tc.args...)
		if err != nil {
			t.Fatalf("EXPLAIN %s: %v", tc.name, err)
		}
		var plans []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			plans = append(plans, detail)
		}
		_ = rows.Close()
		joined := strings.Join(plans, "\n")
		if strings.Contains(joined, "SCAN ") {
			t.Errorf("%s fell back to full table SCAN:\n%s", tc.name, joined)
		}
		matched := false
		for _, want := range tc.wantIndexes {
			if strings.Contains(joined, want) {
				matched = true
				break
			}
		}
		if !matched {
			t.Errorf("%s did not use any expected index %v:\n%s", tc.name, tc.wantIndexes, joined)
		}
	}

	// Benchmark QuotaGuard(days=14, fresh=true) with 14 stored checks so
	// batched guardSpending genuinely runs across the full 14-day window + Now.
	start := time.Now()
	got, err := e.s.QuotaGuard(e.ctx, e.me, UsageQuery{Days: 14}, true)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("QuotaGuard(14, fresh=true): %v", err)
	}
	if got == nil || len(got.Checks) < 14 {
		t.Fatalf("QuotaGuard(14, fresh=true) returned %+v, want >=14 checks", got)
	}
	if got.Checks[0].Split == nil {
		t.Fatalf("QuotaGuard(14, fresh=true) did not populate Split via guardSpending")
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("QuotaGuard(14, fresh=true) took %s on 14-day/600-job/400-session dataset, want <500ms", elapsed)
	}
}
