package core

import (
	"fmt"
	"testing"
	"time"
)

func (g *guardEnv) usedOn(machine, cli string, d time.Duration, output int) {
	g.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		g.me.User.ID, g.h(d), machine, cli, "acme/app", "claude-opus-5-5", output)
}

// A check's split by source adds up to its list price, names each machine,
// calls a row with no machine unknown, and shows a stored check's drift as
// a remainder instead of hiding it.
func TestQuotaGuardSplit(t *testing.T) {
	g := newGuardEnv(t)
	g.lay(50)
	g.usedOn("runner2", "far", 5*time.Hour, 50_000)
	g.usedOn("", "old", 6*time.Hour, 10_000)
	g.s.RunQuotaGuard(g.ctx)
	rep, err := g.s.QuotaGuard(g.ctx, g.me, UsageQuery{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Now == nil || rep.Now.Path != GuardPathNow || len(rep.Checks) != 1 || rep.Checks[0].Path != GuardPathStored {
		t.Fatalf("paths %+v", rep)
	}
	for _, c := range []*QuotaGuardCheck{rep.Checks[0], rep.Now} {
		sp := c.Split
		if sp == nil {
			t.Fatalf("%s: no split", c.Path)
		}
		got := map[string]float64{}
		for _, p := range sp.Parts {
			got[p.Source+"/"+p.Machine] = p.CostUSD
		}
		if got["cli/box"] != 6 || got["cli/runner2"] != 1 || got["cli/"] != 0.2 || got["runner/"] != 1.5 || len(got) != 4 {
			t.Errorf("%s: parts %v", c.Path, got)
		}
		if sp.PartsUSD != 8.7 || sp.PartsUSD+sp.RemainderUSD != c.CostUSD || sp.RemainderUSD != 0 {
			t.Errorf("%s: parts %v + remainder %v != %v", c.Path, sp.PartsUSD, sp.RemainderUSD, c.CostUSD)
		}
	}
	// Usage that arrived after the check was stored is a remainder of the
	// stored figure, not a silent difference.
	g.usedOn("runner2", "late", 7*time.Hour, 100_000)
	rep, err = g.s.QuotaGuard(g.ctx, g.me, UsageQuery{}, false)
	if err != nil {
		t.Fatal(err)
	}
	sp := rep.Checks[0].Split
	if sp.RemainderUSD != -2 || round2(sp.PartsUSD+sp.RemainderUSD) != rep.Checks[0].CostUSD {
		t.Errorf("late usage: remainder %v parts %v of %v", sp.RemainderUSD, sp.PartsUSD, rep.Checks[0].CostUSD)
	}
	var hourParts int
	for _, h := range rep.Checks[0].Hours {
		hourParts += len(h.Split)
	}
	if hourParts == 0 {
		t.Error("no hourly split")
	}
}

// An agent token reads its own person's guard and split; another person's,
// or everyone's, stays a person's.
func TestQuotaGuardSplitAgentAccess(t *testing.T) {
	g := newGuardEnv(t)
	g.lay(50)
	agent := agentActor(g.me, "anthropic/claude-code")
	rep, err := g.s.QuotaGuard(g.ctx, agent, UsageQuery{}, true)
	if err != nil || rep.Now == nil || rep.Now.Split == nil || len(rep.Now.Split.Parts) == 0 {
		t.Fatalf("own: %v %+v", err, rep)
	}
	if _, err := g.s.QuotaGuard(g.ctx, agent, UsageQuery{User: "pat"}, true); err != nil {
		t.Errorf("own, named: %v", err)
	}
	other := g.user("sam", false)
	if _, err := g.s.QuotaGuard(g.ctx, agentActor(other, "anthropic/claude-code"), UsageQuery{User: "pat"}, true); err == nil {
		t.Error("an agent read another person's guard")
	}
	if _, err := g.s.QuotaGuard(g.ctx, agent, UsageQuery{User: "all"}, true); err == nil {
		t.Error("an agent read everyone's guard")
	}
}

// A runner job whose session reported its hours counts once, as the job's;
// a job whose session reported none still counts by its own cost_usd; and
// the split parts still add up to the total.
func TestQuotaGuardJobCountedOnce(t *testing.T) {
	g := newGuardEnv(t)
	g.lay(50) // 6 of sessions, 1.5 of a job with no session id
	job := func(sid string, cost float64, at time.Duration) {
		g.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			g.me.User.ID, JobAgent, "agent job", "claude", "{}", "done", 600, "babysit",
			fmt.Sprintf(`{"session_id":%q,"tokens":{"cost_usd":%v}}`, sid, cost), g.h(at), g.h(at), g.h(at+30*time.Minute))
	}
	job("uploaded", 2, 14*time.Hour)
	g.usedOn("runner2", "uploaded", 14*time.Hour, 100_000) // $2, the same dollars
	job("never-uploaded", 1, 16*time.Hour)
	c := g.check()
	if c.CostUSD != 10.5 || c.AutomationUSD != 10.5-2 {
		t.Fatalf("cost %v automation %v (the uploaded job counted twice?)", c.CostUSD, c.AutomationUSD)
	}
	got := map[string]float64{}
	sum := 0.0
	for _, p := range func() []QuotaGuardPart {
		if err := g.s.guardSplitInto(g.ctx, g.me.User.ID, c); err != nil {
			t.Fatal(err)
		}
		return c.Split.Parts
	}() {
		got[p.Source+"/"+p.Machine] = p.CostUSD
		sum += p.CostUSD
	}
	if got["runner/"] != 4.5 || got["cli/box"] != 6 || len(got) != 2 || round2(sum) != c.CostUSD || c.Split.RemainderUSD != 0 {
		t.Errorf("parts %v sum %v remainder %v of %v", got, sum, c.Split.RemainderUSD, c.CostUSD)
	}
}

// A runner job whose session has usage only in the hour before the window is
// seen in the check, so the split must not add it again (audit 1907.19).
func TestQuotaGuardSplitJobSessionBeforeWindow(t *testing.T) {
	g := newGuardEnv(t)
	g.reading(-time.Hour, 20)
	g.reading(13*time.Hour, 22)
	g.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		g.me.User.ID, JobReview, "review", "claude", "{}", "done", 600, "automation_step", `{"session_id":"jsess","tokens":{"cost_usd":1.5}}`,
		g.h(-10*time.Minute), g.h(-10*time.Minute), g.h(5*time.Minute))
	g.used("jsess", -time.Hour)
	c := g.check()
	if err := g.s.guardSplitInto(g.ctx, g.me.User.ID, c); err != nil {
		t.Fatal(err)
	}
	if c.Split.RemainderUSD != 0 {
		t.Errorf("split %+v, cost %v: remainder must be 0", c.Split, c.CostUSD)
	}
}

// A job counts as the larger of its cost_usd and its session's priced hours:
// hours of a model with no price cover nothing, and part-uploaded hours cover
// only what they price (audit 1985.5).
func TestQuotaGuardJobCostBeyondItsHours(t *testing.T) {
	run := func(t *testing.T, hours func(g *guardEnv)) *QuotaGuardCheck {
		g := newGuardEnv(t)
		g.lay(50)
		g.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			g.me.User.ID, JobAgent, "agent job", "claude", "{}", "done", 600, "babysit",
			`{"session_id":"jx","tokens":{"cost_usd":5}}`, g.h(14*time.Hour), g.h(14*time.Hour), g.h(14*time.Hour+30*time.Minute))
		hours(g)
		return g.check()
	}
	base, auto := 7.5, 5.5 // what lay alone costs, and the part of it that is automation
	t.Run("unpriced model", func(t *testing.T) {
		c := run(t, func(g *guardEnv) {
			g.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
				g.me.User.ID, g.h(14*time.Hour), "runner2", "jx", "acme/app", "no-such-model", 100_000)
		})
		if c.CostUSD != base+5 || c.AutomationUSD != auto+5 {
			t.Errorf("cost %v automation %v, want %v and %v", c.CostUSD, c.AutomationUSD, base+5, auto+5)
		}
	})
	t.Run("hours cover part", func(t *testing.T) {
		c := run(t, func(g *guardEnv) { g.usedOn("runner2", "jx", 14*time.Hour, 100_000) }) // $2
		if c.CostUSD != base+5 || c.AutomationUSD != auto+5 {
			t.Errorf("cost %v automation %v, want %v and %v", c.CostUSD, c.AutomationUSD, base+5, auto+5)
		}
	})
	t.Run("hours cover all", func(t *testing.T) {
		c := run(t, func(g *guardEnv) { g.usedOn("runner2", "jx", 14*time.Hour, 250_000) }) // $5
		if c.CostUSD != base+5 || c.AutomationUSD != auto+5 {
			t.Errorf("cost %v automation %v, want %v and %v", c.CostUSD, c.AutomationUSD, base+5, auto+5)
		}
	})
}

// Two runner jobs that ran one CLI session (the second resumed it) count
// once together: the larger of their cost_usd and the session's priced
// hours, not the first job's cost_usd on top of the hours (c7373).
func TestQuotaGuardJobsSharingASession(t *testing.T) {
	g := newGuardEnv(t)
	g.lay(50)
	job := func(cost float64, at time.Duration) {
		g.exec(`INSERT INTO runner_jobs(owner_id, kind, title, cli, input, state, timeout, source, result, created_at, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			g.me.User.ID, JobAgent, "agent job", "claude", "{}", "done", 600, "babysit",
			fmt.Sprintf(`{"session_id":"resumed","tokens":{"cost_usd":%v}}`, cost), g.h(at), g.h(at), g.h(at+30*time.Minute))
	}
	job(1, 13*time.Hour)
	job(1.5, 14*time.Hour)
	g.usedOn("runner2", "resumed", 13*time.Hour, 50_000) // $1
	g.usedOn("runner2", "resumed", 14*time.Hour, 50_000) // $1
	c := g.check()
	base, auto := 7.5, 5.5 // what lay alone costs, and the part of it that is automation
	if c.CostUSD != base+2.5 || c.AutomationUSD != auto+2.5 {
		t.Errorf("cost %v automation %v, want %v and %v", c.CostUSD, c.AutomationUSD, base+2.5, auto+2.5)
	}
	if err := g.s.guardSplitInto(g.ctx, g.me.User.ID, c); err != nil {
		t.Fatal(err)
	}
	sum := 0.0
	for _, p := range c.Split.Parts {
		sum += p.CostUSD
	}
	if round2(sum) != c.CostUSD || c.Split.RemainderUSD != 0 {
		t.Errorf("parts %+v sum %v remainder %v of %v", c.Split.Parts, sum, c.Split.RemainderUSD, c.CostUSD)
	}
}
