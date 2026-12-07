package core

import (
	"math"
	"os"
	"strings"
	"testing"
	"time"
)

func TestWarmBreakEven(t *testing.T) {
	w := defaultWarmWeights
	if got := w.pingNeeds(); math.Abs(got-0.1/1.9) > 1e-9 {
		t.Errorf("ping needs %v", got)
	}
	if !math.IsInf(w.compactNeeds(warmCompactKeeps), 1) {
		t.Error("a compaction that keeps everything pays at some rate")
	}
	if a, b := w.compactNeeds(100_000), w.compactNeeds(200_000); a <= b || b <= 0 {
		t.Errorf("needs at 100k %v, at 200k %v", a, b)
	}
	for _, p := range []float64{0.2, 0.4, 0.8} {
		from := w.compactFrom(p)
		if from <= warmCompactKeeps || w.compactNeeds(from) > p+1e-9 || w.compactNeeds(from-1000) <= p {
			t.Errorf("rate %v: from %d needs %v", p, from, w.compactNeeds(from))
		}
	}
	if w.compactFrom(0.04) != 0 {
		t.Errorf("4%% compacts from %d", w.compactFrom(0.04))
	}
	opus := weightsOf(ModelPrice{Input: 4, Output: 20, CacheWrite1h: 8, CacheRead: 0.2}, true)
	if opus != (warmWeights{Read: 0.05, Write: 2, Output: 5}) {
		t.Errorf("weights %+v", opus)
	}
	if weightsOf(ModelPrice{Input: 4}, true) != defaultWarmWeights {
		t.Error("a partial price is used")
	}
}

// warmRows records n past decisions of a class for the session's person:
// decided 2 days ago, used again after `used` (0: ended by a /clear).
func (be *bsEnv) warmRows(n int, class string, used time.Duration) {
	be.t.Helper()
	at := be.clock.Add(-48 * time.Hour).UnixMilli()
	for i := 0; i < n; i++ {
		var next, ended any
		reason := ""
		if used > 0 {
			next = at + used.Milliseconds()
		} else {
			ended, reason = at+time.Hour.Milliseconds(), "clear"
		}
		if _, err := be.s.db.W.Exec(`INSERT INTO warm_decisions (session_id, user_id, decided_at, action, class, next_at, ended_at, end_reason)
			SELECT id, user_id, ?, 'ping', ?, ?, ?, ? FROM agent_sessions WHERE id = ?`, at, class, next, ended, reason, be.agent.Session); err != nil {
			be.t.Fatal(err)
		}
	}
}

type warmRow struct {
	Action, Rule, Class, EndReason string
	Next, Ended                    bool
	Context                        int64
}

func (be *bsEnv) warmDecisions() []warmRow {
	be.t.Helper()
	rows, err := be.s.db.R.Query(`SELECT action, rule, class, end_reason, next_at IS NOT NULL, ended_at IS NOT NULL, context_tokens FROM warm_decisions
		WHERE session_id = ? AND decided_at >= ? ORDER BY id`, be.agent.Session, be.clock.Add(-24*time.Hour).UnixMilli())
	if err != nil {
		be.t.Fatal(err)
	}
	defer rows.Close()
	var out []warmRow
	for rows.Next() {
		var r warmRow
		if err := rows.Scan(&r.Action, &r.Rule, &r.Class, &r.EndReason, &r.Next, &r.Ended, &r.Context); err != nil {
			be.t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func TestWarmDecisionsRecordWhatCameAfter(t *testing.T) {
	be := warmEnv(t)
	be.warmSweep(55 * time.Minute)
	if got := be.warmDecisions(); len(got) != 1 || got[0] != (warmRow{Action: "ping", Class: warmClassWork, Context: 50_000}) {
		t.Fatalf("after the ping: %+v", got)
	}
	be.typed(TypedKeepWarm, keepWarmBody)
	be.stop(&HookPending{Tasks: []PendingTask{{Type: "shell", Status: "running"}}}, "1h", "ok")
	if got := be.warmDecisions(); got[0].Next || got[0].Ended {
		t.Fatalf("the ping's turn counted: %+v", got)
	}
	be.hookEv(HookEvent{Event: "UserPromptSubmit", Prompt: "How did the build go?"})
	be.hookEv(HookEvent{Event: "Stop", CacheTTL: "1h", LastMessage: "Done. The session can be cleared without losing work.", ContextTokens: 50_000})
	if got := be.warmDecisions(); !got[0].Next || got[0].Ended {
		t.Fatalf("after a real prompt: %+v", got)
	}
	be.warmSweep(55 * time.Minute)
	be.hookEv(HookEvent{Event: "SessionEnd", EndReason: "clear"})
	got := be.warmDecisions()
	if len(got) != 2 || got[1] != (warmRow{Action: "cool", Class: warmClassClearable, EndReason: "clear", Ended: true, Context: 50_000}) || got[0].Ended {
		t.Fatalf("after the clear: %+v", got)
	}
}

func TestWarmEvidenceLetsAPingCool(t *testing.T) {
	be := warmEnv(t)
	be.warmRows(12, warmClassWork, 0)
	be.warmSweep(55 * time.Minute)
	if jobs := be.warmJobs(); len(jobs) != 0 {
		t.Fatalf("acted: %+v", jobs)
	}
	x := be.session()
	want := "waiting on a background task; compacted instead of a ping: in 7 days 0 of 12 such waits were used within the hour (a ping pays from 5.3%); let cool, not compacted: 50k is too small for compaction to pay (leaves ~36k)"
	if x.Cache.Decision != warmCool || x.Cache.Note != want {
		t.Fatalf("cache = %+v", x.Cache)
	}
	if got := be.warmDecisions(); len(got) != 1 || got[0].Action != "cool" || got[0].Rule != "ping" || got[0].Class != warmClassWork {
		t.Fatalf("recorded %+v", got)
	}
}

func TestWarmEvidenceCompactsInsteadOfAPing(t *testing.T) {
	be := newBabysitEnv(t)
	be.runner(be.admin, "m1", nil)
	be.hookEv(HookEvent{Event: "Stop", Pending: &HookPending{Tasks: []PendingTask{{Type: "shell", Status: "running"}}}, CacheTTL: "1h", LastMessage: "Started.", ContextTokens: 90_000})
	be.warmRows(12, warmClassWork, 3*time.Hour)
	be.warmSweep(55 * time.Minute)
	if jobs := be.warmJobs(); len(jobs) != 1 || !jobs[0].Compact {
		t.Fatalf("want a compaction: %+v", jobs)
	}
	if x := be.session(); !strings.HasSuffix(x.Cache.Note, "; compacted instead of a ping: in 7 days 0 of 12 such waits were used within the hour (a ping pays from 5.3%)") {
		t.Fatalf("cache = %+v", x.Cache)
	}
	if got := be.warmDecisions(); len(got) != 1 || got[0].Action != "compact" || got[0].Rule != "ping" || got[0].Context != 90_000 {
		t.Fatalf("recorded %+v", got)
	}
}

func TestWarmEvidenceKeepsTheRule(t *testing.T) {
	for name, seed := range map[string]func(be *bsEnv){
		"used soon":         func(be *bsEnv) { be.warmRows(12, warmClassWork, 10*time.Minute) },
		"too few":           func(be *bsEnv) { be.warmRows(warmEvidenceMin-1, warmClassWork, 0) },
		"another class":     func(be *bsEnv) { be.warmRows(20, warmClassChat, 0) },
		"three in the hour": func(be *bsEnv) { be.warmRows(3, warmClassWork, 30*time.Minute); be.warmRows(9, warmClassWork, 0) },
		"older than a month": func(be *bsEnv) {
			be.warmRows(12, warmClassWork, 0)
			_, _ = be.s.db.W.Exec(`UPDATE warm_decisions SET decided_at = decided_at - ?`, (30 * 24 * time.Hour).Milliseconds())
		},
	} {
		be := warmEnv(t)
		seed(be)
		be.warmSweep(55 * time.Minute)
		if jobs := be.warmJobs(); len(jobs) != 1 || jobs[0].Body != keepWarmBody {
			t.Errorf("%s: want the ping: %+v %+v", name, jobs, be.session().Cache)
		}
	}
}

// WP-1183: marginal single-hit samples and classes whose 7-day hit rate has
// collapsed must not keep pinging on old 28-day hits.
func TestWarmEvidenceRejectsMarginalAndStaleHits(t *testing.T) {
	t.Run("single lucky hit in 12", func(t *testing.T) {
		be := warmEnv(t)
		be.warmRows(1, warmClassWork, 30*time.Minute)
		be.warmRows(11, warmClassWork, 0)
		be.warmSweep(55 * time.Minute)
		if jobs := be.warmJobs(); len(jobs) != 0 {
			t.Fatalf("pinged on 1/12 noise: %+v %+v", jobs, be.session().Cache)
		}
	})
	t.Run("recent 7d collapse overrides old 28d hits", func(t *testing.T) {
		be := warmEnv(t)
		// 10 hits 20 days ago, 12 misses 2 days ago: 28d rate is 10/22 (45%),
		// but recent 7d rate is 0/12 (0%), so pings stop immediately.
		be.warmRows(10, warmClassWork, 20*time.Minute)
		if _, err := be.s.db.W.Exec(`UPDATE warm_decisions SET decided_at = decided_at - ?, next_at = next_at - ?`,
			(18 * 24 * time.Hour).Milliseconds(), (18 * 24 * time.Hour).Milliseconds()); err != nil {
			t.Fatal(err)
		}
		be.warmRows(12, warmClassWork, 0)
		be.warmSweep(55 * time.Minute)
		if jobs, x := be.warmJobs(), be.session(); len(jobs) != 0 || x.Cache.Decision != warmCool || !strings.Contains(x.Cache.Note, "in 7 days 0 of 12") {
			t.Fatalf("want 7d collapse to stop pings: jobs=%+v cache=%+v", jobs, x.Cache)
		}
	})
}

// WP-1183: when a warm wait is too small for compaction to pay on the class's
// evidence (or measured post-compaction size), fall back to a keep-warm ping if
// pings provably pay instead of dropping to cool.
func TestWarmEvidenceFallsBackToPingWhenTooSmallToCompact(t *testing.T) {
	be := newBabysitEnv(t)
	be.runner(be.admin, "m1", nil)
	be.typed(TypedKickoff, AutopilotPromptMark+" started this session")
	// 8/12 used within 1h (Wilson lower bound 48% >> 5.3%): pings clearly pay.
	be.warmRows(8, warmClassWork, 20*time.Minute)
	be.warmRows(4, warmClassWork, 0)
	// Context is 65k: unattended decideWarm chooses compact (>=40k), but at 48%
	// Wilson reuse compactFrom is ~87k, so weighWarm falls back to a ping.
	be.hookEv(HookEvent{Event: "Stop", Pending: &HookPending{Tasks: []PendingTask{{Type: "shell", Status: "running"}}}, CacheTTL: "1h", LastMessage: "Building.", ContextTokens: 65_000})
	be.warmSweep(55 * time.Minute)
	if jobs, x := be.warmJobs(), be.session(); len(jobs) != 1 || jobs[0].Body != keepWarmBody || x.Cache.Decision != warmPinged || !strings.Contains(x.Cache.Note, "pinged instead of compacting") {
		t.Fatalf("want ping fallback: jobs=%+v cache=%+v", jobs, x.Cache)
	}
}

// WP-1183: compaction verdict uses the 90% Wilson lower bound and respects a
// 7-day recent-window collapse in reuse.
func TestWarmCompactUsesWilsonLowerAndRecentWindow(t *testing.T) {
	t.Run("marginal 6/10 cooled under Wilson lower bound", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runner(be.admin, "m1", nil)
		// 6/10 used after 3h: raw 60% clears 90k need (45.4%), Wilson lower 40.2% does not.
		be.warmRows(6, warmClassWork, 3*time.Hour)
		be.warmRows(4, warmClassWork, 0)
		be.hookEv(HookEvent{Event: "Stop", Pending: &HookPending{Tasks: []PendingTask{{Type: "shell", Status: "running"}}}, CacheTTL: "1h", LastMessage: "Building.", ContextTokens: 90_000})
		be.warmSweep(55 * time.Minute)
		if jobs, x := be.warmJobs(), be.session(); len(jobs) != 0 || x.Cache.Decision != warmCool {
			t.Fatalf("6/10 at 90k should cool under Wilson bound: jobs=%+v cache=%+v", jobs, x.Cache)
		}
	})
	t.Run("7-day reuse collapse cools compaction despite old 28-day reuse", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runner(be.admin, "m1", nil)
		// 12/12 used 20 days ago, 0/10 used in the last 7 days -> 7d window cools 90k compaction.
		be.warmRows(12, warmClassWork, 3*time.Hour)
		if _, err := be.s.db.W.Exec(`UPDATE warm_decisions SET decided_at = decided_at - ?, next_at = next_at - ?`,
			(18 * 24 * time.Hour).Milliseconds(), (18 * 24 * time.Hour).Milliseconds()); err != nil {
			t.Fatal(err)
		}
		be.warmRows(10, warmClassWork, 0)
		be.hookEv(HookEvent{Event: "Stop", Pending: &HookPending{Tasks: []PendingTask{{Type: "shell", Status: "running"}}}, CacheTTL: "1h", LastMessage: "Building.", ContextTokens: 90_000})
		be.warmSweep(55 * time.Minute)
		if jobs, x := be.warmJobs(), be.session(); len(jobs) != 0 || x.Cache.Decision != warmCool || !strings.Contains(x.Cache.Note, "in 7 days 0 of 10") {
			t.Fatalf("7d reuse collapse should cool 90k compaction: jobs=%+v cache=%+v", jobs, x.Cache)
		}
	})
}

// WP-1183: over-limit compactions are never cooled by measured break-even,
// and unmerged sessions cooled by evidence have non-contradictory notes.
func TestWarmOverLimitAndUnmergedCoolNote(t *testing.T) {
	t.Run("over-limit compaction preserved even with high measured keeps", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runner(be.admin, "m1", nil)
		at := be.clockNow().Add(-24 * time.Hour).UnixMilli()
		for i := 0; i < warmEvidenceMin; i++ {
			if _, err := be.s.db.W.Exec(`INSERT INTO fact_compactions(user_id, machine, session, file, gen, parser_version, uid, seq, at, thread, trigger, pre_tokens, post_tokens)
				VALUES (?, 'm1', 's', 'f', 1, 1, ?, ?, ?, 'main', 'manual', 220000, 145000)`,
				be.admin.User.ID, "ov"+strings.Repeat("x", i+1), i, at); err != nil {
				t.Fatal(err)
			}
		}
		be.hookEv(HookEvent{Event: "Stop", Pending: &HookPending{Tasks: []PendingTask{{Type: "shell", Status: "running"}}}, CacheTTL: "1h", LastMessage: "Big.", ContextTokens: 210_000})
		be.warmSweep(55 * time.Minute)
		if jobs, x := be.warmJobs(), be.session(); len(jobs) != 1 || !jobs[0].Compact || x.Cache.Decision != warmCompacting {
			t.Fatalf("over-limit session should still compact: jobs=%+v cache=%+v", jobs, x.Cache)
		}
	})
	t.Run("cooled unmerged note does not say both compacted and not compacted", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runner(be.admin, "m1", nil)
		task, err := be.s.CreateIssue(be.ctx, be.admin, IssueInput{Project: be.p.Key, Title: "Unmerged"})
		if err != nil {
			t.Fatal(err)
		}
		now := be.clockNow().UnixMilli()
		if _, err := be.s.db.W.Exec(`INSERT INTO agent_runs(issue_id, agent, step, user_id, started_at, ended_at, outcome, session_id)
			VALUES (?, 'claude', 'work', ?, ?, ?, 'done', ?)`, task.ID, be.admin.User.ID, now-time.Hour.Milliseconds(), now, be.agent.Session); err != nil {
			t.Fatal(err)
		}
		at := be.clockNow().Add(-24 * time.Hour).UnixMilli()
		for i := 0; i < warmEvidenceMin; i++ {
			if _, err := be.s.db.W.Exec(`INSERT INTO fact_compactions(user_id, machine, session, file, gen, parser_version, uid, seq, at, thread, trigger, pre_tokens, post_tokens)
				VALUES (?, 'm1', 's', 'f', 1, 1, ?, ?, ?, 'main', 'manual', 140000, 50000)`,
				be.admin.User.ID, "um"+strings.Repeat("x", i+1), i, at); err != nil {
				t.Fatal(err)
			}
		}
		be.hookEv(HookEvent{Event: "Stop", CacheTTL: "1h", Reason: StopEndedByShip, LastMessage: "Shipped.", ContextTokens: 65_000})
		be.warmSweep(55 * time.Minute)
		x := be.session()
		if x.Cache.Decision != warmCool || strings.Contains(x.Cache.Note, "so compacted before its cache cools") {
			t.Fatalf("contradictory unmerged cool note: %+v", x.Cache)
		}
	})
}

// WP-1183: direct bounds checks on warmWilsonLower.
func TestWarmWilsonLower(t *testing.T) {
	if got := warmWilsonLower(0, 0, warmConfidenceZ); got != 0 {
		t.Errorf("n=0: %v", got)
	}
	if got := warmWilsonLower(0, 20, warmConfidenceZ); got != 0 {
		t.Errorf("k=0: %v", got)
	}
	if got := warmWilsonLower(1, 1, warmConfidenceZ); got <= 0 || got >= 1 {
		t.Errorf("k=n=1: %v", got)
	}
	if got := warmWilsonLower(10, 10, warmConfidenceZ); got <= 0.8 || got >= 1 {
		t.Errorf("k=n=10: %v", got)
	}
	if a, b := warmWilsonLower(2, 10, warmConfidenceZ), warmWilsonLower(5, 10, warmConfidenceZ); a >= b {
		t.Errorf("not monotonic: 2/10=%v >= 5/10=%v", a, b)
	}
}

// WP-1183: measured manual post_tokens from fact_compactions (clamps, <10
// fallback, trigger/window filters, user=all) and non-empty model selection
// tested through WarmDecisions.
func TestWarmMeasuredCompactKeepsAndReportModel(t *testing.T) {
	seedCompact := func(be *bsEnv, uid int64, n int, trigger string, postTokens int64, age time.Duration, pfx string) {
		at := be.clockNow().Add(-age).UnixMilli()
		for i := 0; i < n; i++ {
			if _, err := be.s.db.W.Exec(`INSERT INTO fact_compactions(user_id, machine, session, file, gen, parser_version, uid, seq, at, thread, trigger, pre_tokens, post_tokens)
				VALUES (?, 'm1', 's', 'f', 1, 1, ?, ?, ?, 'main', ?, 200000, ?)`,
				uid, pfx+strings.Repeat("x", i+1), i, at, trigger, postTokens); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Run("fewer than 10 manual rows, auto trigger, and expired rows fall back to 36k", func(t *testing.T) {
		be := warmEnv(t)
		seedCompact(be, be.admin.User.ID, warmEvidenceMin-1, "manual", 55_000, 24*time.Hour, "m")
		seedCompact(be, be.admin.User.ID, 15, "auto", 90_000, 24*time.Hour, "a")
		seedCompact(be, be.admin.User.ID, 15, "manual", 90_000, 40*24*time.Hour, "old")
		rep, err := be.s.WarmDecisions(be.ctx, be.admin, UsageQuery{Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if rep.CompactKeeps != warmCompactKeeps || rep.CompactKeepsMeasured {
			t.Errorf("want fallback 36000 (unmeasured), got %d measured=%v", rep.CompactKeeps, rep.CompactKeepsMeasured)
		}
	})
	t.Run("clamps low (15k) and high (150k), user=all, and ignores empty model", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			post int64
			want int
		}{
			{"measured 55k", 55_000, 55_000},
			{"clamped low 15k", 5_000, warmCompactKeepsMin},
			{"clamped high 150k", 250_000, warmCompactKeepsMax},
		} {
			t.Run(tc.name, func(t *testing.T) {
				be := warmEnv(t)
				seedCompact(be, be.admin.User.ID, warmEvidenceMin, "manual", tc.post, 24*time.Hour, "c")
				at := be.clockNow().Add(-24 * time.Hour).UnixMilli()
				for i := 0; i < 15; i++ {
					if _, err := be.s.db.W.Exec(`INSERT INTO warm_decisions(session_id, user_id, decided_at, action, class, model) VALUES (?, ?, ?, 'cool', 'chat', '')`,
						be.agent.Session, be.admin.User.ID, at); err != nil {
						t.Fatal(err)
					}
				}
				for i := 0; i < 3; i++ {
					if _, err := be.s.db.W.Exec(`INSERT INTO warm_decisions(session_id, user_id, decided_at, action, class, model) VALUES (?, ?, ?, 'cool', 'chat', 'claude-opus-5-5')`,
						be.agent.Session, be.admin.User.ID, at); err != nil {
						t.Fatal(err)
					}
				}
				for _, user := range []string{"", "all"} {
					rep, err := be.s.WarmDecisions(be.ctx, be.admin, UsageQuery{Days: 7, User: user})
					if err != nil {
						t.Fatal(err)
					}
					if rep.CompactKeeps != tc.want || !rep.CompactKeepsMeasured {
						t.Errorf("user=%q CompactKeeps=%d measured=%v, want %d true", user, rep.CompactKeeps, rep.CompactKeepsMeasured, tc.want)
					}
					if rep.Model != "claude-opus-5-5" {
						t.Errorf("user=%q Model=%q, want claude-opus-5-5", user, rep.Model)
					}
				}
			})
		}
	})
}

func TestWarmDecisionsReport(t *testing.T) {
	be := warmEnv(t)
	be.warmRows(12, warmClassChat, 0)
	be.warmRows(3, warmClassChat, 20*time.Minute)
	be.warmRows(4, warmClassWork, 2*time.Hour)
	be.warmSweep(55 * time.Minute)
	rep, err := be.s.WarmDecisions(be.ctx, be.admin, UsageQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Days != 28 || rep.MinSample != warmEvidenceMin || math.Abs(rep.PingNeeds-0.1/1.9) > 1e-9 || len(rep.Classes) != 2 {
		t.Fatalf("report %+v", rep)
	}
	chat, work := rep.Classes[0], rep.Classes[1]
	if chat.Class != warmClassChat || chat.Decisions != 15 || chat.Pings != 15 || chat.Soon != 3 || chat.SoonOf != 15 || chat.Later != 3 || chat.LaterOf != 15 ||
		chat.Cleared != 12 || chat.PingPays == nil || !*chat.PingPays || chat.CompactFrom != defaultWarmWeights.compactFrom(warmWilsonLower(3, 15, warmConfidenceZ)) {
		t.Errorf("chat %+v", chat)
	}
	if work.Class != warmClassWork || work.Decisions != 5 || work.Open != 1 || work.SoonOf != 4 || work.Later != 4 || work.LaterOf != 4 || work.PingPays != nil || work.CompactFrom != 0 {
		t.Errorf("work %+v", work)
	}
	if _, err := be.s.WarmDecisions(be.ctx, be.agent, UsageQuery{User: "all"}); err == nil {
		t.Error("an agent read everyone's")
	}
	// Recent 7-day collapse overrides older 28-day hits in report verdicts too.
	be2 := warmEnv(t)
	be2.warmRows(12, warmClassChat, 20*time.Minute)
	if _, err := be2.s.db.W.Exec(`UPDATE warm_decisions SET decided_at = decided_at - ?, next_at = next_at - ?`,
		(18 * 24 * time.Hour).Milliseconds(), (18 * 24 * time.Hour).Milliseconds()); err != nil {
		t.Fatal(err)
	}
	be2.warmRows(10, warmClassChat, 0)
	rep2, err := be2.s.WarmDecisions(be2.ctx, be2.admin, UsageQuery{Days: 28})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep2.Classes) != 1 || rep2.Classes[0].PingPays == nil || *rep2.Classes[0].PingPays || rep2.Classes[0].CompactFrom != -1 {
		t.Errorf("recent collapse report = %+v, want PingPays=false CompactFrom=-1", rep2.Classes)
	}
}

// The migration reads past decisions back from the timelines.
func TestWarmDecisionsBackfill(t *testing.T) {
	be := newBabysitEnv(t)
	raw, err := os.ReadFile("../db/migrations/0150_warm_decisions.sql")
	if err != nil {
		t.Fatal(err)
	}
	insert := string(raw)[strings.Index(string(raw), "INSERT INTO warm_decisions"):]
	at := be.clock.Add(-10 * time.Hour).UnixMilli()
	min := time.Minute.Milliseconds()
	for i, ev := range []struct {
		kind, detail string
		at           int64
	}{
		{"cache", "Kept the prompt cache warm: its person was working with it and is active", at},
		{"cache", "Compacting it (138k tokens of context) before its prompt cache cools: an open request while its person is active; compacted instead of a second ping", at + 60*min},
		{"prompt", "go on", at + 70*min},
		{"cache", "Let the prompt cache cool: it said it can be cleared", at + 130*min},
		{"cache", "Compacted it; its prompt cache now cools", at + 131*min},
		{"ended", "clear", at + 140*min},
		{"prompt", "resumed", at + 150*min},
	} {
		if _, err := be.s.db.W.Exec(`INSERT INTO session_events (session_id, kind, detail, created_at) VALUES (?, ?, ?, ?)`, be.agent.Session, ev.kind, ev.detail, ev.at+int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := be.s.db.W.Exec(`DELETE FROM warm_decisions`); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.Exec(insert); err != nil {
		t.Fatal(err)
	}
	got := be.warmDecisions()
	want := []warmRow{
		{Action: "ping", Class: warmClassChat, Next: true},
		{Action: "compact", Class: warmClassRequests, Next: true, Context: 138_000},
		{Action: "cool", Class: warmClassClearable, Ended: true, EndReason: "clear"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%d: %+v, want %+v", i, got[i], want[i])
		}
	}
}
