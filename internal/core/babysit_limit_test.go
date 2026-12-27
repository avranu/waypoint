package core

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"
)

// failWith ends a round's job as failed with the runner's message.
func (be *bsEnv) failWith(id int64, msg string) {
	be.t.Helper()
	if err := be.s.write(be.ctx, SystemActor(), func(t *tx) error { return t.finishRunnerJob(be.ctx, id, "failed", nil, nil, msg) }); err != nil {
		be.t.Fatal(err)
	}
	be.s.Wait()
	be.s.Wait()
}

// toAssessor fails the check and lets rounds 1 and 2 end without a fix, so
// the assessor's round 3 is running; it returns that babysit.
func (be *bsEnv) toAssessor() *Babysit {
	be.t.Helper()
	be.sg.sm.Lock()
	be.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\nFAIL\tapp\n"
	be.sg.sm.Unlock()
	be.ci("7777777aaaa", CheckFailed)
	for i := 0; i < 2; i++ {
		b := be.babysit()
		if b.JobID == 0 {
			be.t.Fatalf("round %d has no job: %+v", i+1, b)
		}
		be.finish(b.JobID, false)
	}
	b := be.babysit()
	if b.Round != 3 || b.JobID == 0 || !b.Rounds[2].Assessor {
		be.t.Fatalf("not at the assessor: %+v", b)
	}
	return b
}

// An assessor round that hits its owner's weekly limit isn't a round: the
// pull request isn't parked for a person, leaves the merge line, and the
// same rung runs again once the limit lifts (WP-683, 2026-11-07).
func TestBabysitRoundAtUsageLimit(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	b := be.toAssessor()
	if _, err := be.s.db.W.Exec(`UPDATE pull_requests SET armed_at = 1, queued_at = 1 WHERE id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	msg := "claude reported an error: You've hit your weekly limit · resets 5pm (UTC)"
	reset, ok := limitResetIn(msg, be.clockNow())
	if !ok {
		t.Fatal("no reset read")
	}
	before := map[string]int{"lint": 2, "test": 1}
	if _, err := be.s.db.W.Exec(`UPDATE babysits SET prev_streaks = '{"lint":2,"test":1}' WHERE id = ?`, b.ID); err != nil {
		t.Fatal(err)
	}
	be.failWith(b.JobID, msg)
	b = be.babysit()
	if !maps.Equal(b.streaks, before) {
		t.Errorf("streaks %v, want those before the round %v", b.streaks, before)
	}
	if b.Round != 2 || len(b.Rounds) != 2 || b.JobID != 0 || b.limits[assessorCLI].Until != reset.UnixMilli() {
		t.Fatalf("after the limit: round %d, %d rounds, job %d, until %v (want %v)", b.Round, len(b.Rounds), b.JobID, msTime(b.limits[assessorCLI].Until), reset)
	}
	if b.State != BabysitWatching || !strings.Contains(b.Wait, "Antigravity usage limit stopped a round") || !strings.Contains(b.Wait, "17:00 UTC") {
		t.Fatalf("state %s, wait %q", b.State, b.Wait)
	}
	if parkedOn(b, pr.HeadSHA) {
		t.Fatal("parked for a person")
	}
	var asked int
	_ = be.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE tool_use_id LIKE ?`, parkRequestKey+"%").Scan(&asked)
	if asked != 0 {
		t.Fatalf("%d park questions", asked)
	}
	if p := be.pr(7); p.QueuedAt != nil {
		t.Error("it holds its place in the merge line while it waits")
	}
	be.setClock(reset.Add(-time.Minute))
	be.runnerOnline()
	be.step()
	if n := len(be.jobs()); n != 3 {
		t.Fatalf("%d jobs before the reset", n)
	}
	be.setClock(reset.Add(time.Minute))
	be.runnerOnline()
	be.step()
	b = be.babysit()
	if len(be.jobs()) != 4 || b.Round != 3 || b.JobID == 0 || !b.Rounds[2].Assessor {
		t.Fatalf("after the reset: %d jobs, %+v", len(be.jobs()), b)
	}
}

// A Claude quota reset before the time a Claude round waits for ends the wait
// on a Claude-only runner (where no Antigravity fallback is available).
func TestBabysitLimitEndsAtQuotaReset(t *testing.T) {
	be := newBabysitEnv(t)
	yes := true
	claudeOnly := func() {
		be.online = true
		be.runner(be.admin, "laptop", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: "claude", Version: "2.1", SignedIn: &yes}}
		})
	}
	claudeOnly()
	be.start(be.open())
	be.sg.sm.Lock()
	be.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\nFAIL\tapp\n"
	be.sg.sm.Unlock()
	be.ci("7777777aaaa", CheckFailed)
	claudeOnly()
	b := be.babysit()
	msg := "claude reported an error: You've hit your weekly limit · resets 5pm (UTC)"
	until, ok := limitResetIn(msg, be.clockNow())
	if !ok {
		t.Fatal("no reset read")
	}
	be.failWith(b.JobID, msg)
	read := func(pct float64) {
		t.Helper()
		be.setClock(be.clockNow().Add(time.Minute))
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, session) VALUES (?, ?, 'seven_day', ?, ?, 's')`,
			be.admin.User.ID, be.clockNow().UnixMilli(), pct, until.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		claudeOnly()
		be.step()
	}
	read(100)
	if n := len(be.jobs()); n != 1 {
		t.Fatalf("%d jobs at the limit", n)
	}
	read(3)
	if b = be.babysit(); len(be.jobs()) != 2 || b.JobID == 0 {
		t.Fatalf("after the quota reset: %d jobs, %+v", len(be.jobs()), b)
	}
}

// A limit with no reset in its message waits for the quota window the
// owner's status line last read as full, else limitRetry.
func TestLimitLifts(t *testing.T) {
	be := newBabysitEnv(t)
	uid := be.admin.User.ID
	now := be.clockNow()
	if got, known := be.s.limitLifts(be.ctx, uid, "rate limit", true); known || !got.Equal(now.Add(limitRetry)) {
		t.Errorf("no reset known: %v, %v", got, known)
	}
	week := now.Add(30 * time.Hour).Truncate(time.Millisecond)
	if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at) VALUES (?, ?, 'seven_day', 100, ?), (?, ?, 'five_hour', 40, ?)`,
		uid, now.UnixMilli(), week.UnixMilli(), uid, now.UnixMilli(), now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if got, known := be.s.limitLifts(be.ctx, uid, "usage limit", true); !known || !got.Equal(week) {
		t.Errorf("the full week: %v, want %v", got, week)
	}
	want, _ := limitResetIn("You've hit your weekly limit · resets 5pm (UTC)", now)
	if got, known := be.s.limitLifts(be.ctx, uid, "You've hit your weekly limit · resets 5pm (UTC)", true); !known || !got.Equal(want) {
		t.Error("the message's reset doesn't come first")
	}
}

func TestLimitText(t *testing.T) {
	for text, want := range map[string]bool{
		"claude reported an error: You've hit your weekly limit · resets 5pm (UTC)": true,
		"You've hit your limit · resets 3am":                                        true,
		"5-hour limit reached ∙ resets 3pm":                                         true,
		"Claude AI usage limit reached|1762534800":                                  true,
		"Session limit reached":                                                     true,
		"API Error: 429 Too Many Requests":                                          true,
		`API Error: 429 {"type":"error","error":{"type":"rate_limit_error"}}`:       true,
		"fatal: The requested URL returned error: 429":                              true,
		"API Error: 500 Internal server error (request_id req_01A429bc)":            false,
		"push of 3f4290ab rejected":                                                 false,
		"the round for PR #429 ended":                                               false,
		"Context limit reached · /compact or /clear to continue":                    false,
		"claude reported an error: tests failed":                                    false,
		"pushing the branch failed: protected files":                                false,
	} {
		if got := limitText(text); got != want {
			t.Errorf("limitText(%q) = %v", text, got)
		}
	}
}

func TestLimitResetIn(t *testing.T) {
	now := time.Date(2026, 11, 7, 13, 34, 0, 0, time.UTC)
	for text, want := range map[string]time.Time{
		"You've hit your weekly limit · resets 5pm (UTC)": time.Date(2026, 11, 7, 17, 0, 0, 0, time.UTC),
		"resets 1pm (UTC)":                                  time.Date(2026, 11, 8, 13, 0, 0, 0, time.UTC),
		"resets 12am":                                       time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC),
		"resets 5:30pm":                                     time.Date(2026, 11, 7, 17, 30, 0, 0, time.UTC),
		"resets 18:15 (UTC)":                                time.Date(2026, 11, 7, 18, 15, 0, 0, time.UTC),
		"resets Nov 9, 5pm (UTC)":                           time.Date(2026, 11, 9, 17, 0, 0, 0, time.UTC),
		"resets Jan 2 at 9am (UTC)":                         time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC),
		"resets 5pm (America/New_York)":                     time.Date(2026, 11, 7, 22, 0, 0, 0, time.UTC),
		"Claude AI usage limit reached|1794100000":          time.Unix(1794100000, 0).UTC(),
		"5-hour limit reached ∙ resets 3pm (Europe/London)": time.Date(2026, 11, 7, 15, 0, 0, 0, time.UTC),
	} {
		got, ok := limitResetIn(text, now)
		if !ok || !got.Equal(want) {
			t.Errorf("limitResetIn(%q) = %v, %v; want %v", text, got, ok, want)
		}
	}
	for _, text := range []string{"usage limit", "resets 5", "resets 25:00", "resets 5pm (Nowhere/Land)", "resets Nov 7, 1pm (UTC)"} {
		if got, ok := limitResetIn(text, now); ok {
			t.Errorf("limitResetIn(%q) = %v", text, got)
		}
	}
}

// Only the agent's own failure can be a limit: the runner's (a push, a
// protected file) names branches and paths that a limit's words turn up in.
func TestRoundLimited(t *testing.T) {
	for msg, want := range map[string]bool{
		"claude reported an error: You've hit your weekly limit · resets 5pm (UTC)":            true,
		"claude exited with an error: exit status 1. API Error: 429 Too Many Requests":         true,
		"pushing wp-412-quota-rate-limit failed: exit status 1":                                false,
		"The agent changed protected files (internal/quota/limits.go), so nothing was pushed.": false,
		"claude reported an error: tests failed":                                               false,
	} {
		if got := roundLimited(&RunnerJob{State: "failed", Error: msg}); got != want {
			t.Errorf("roundLimited(%q) = %v", msg, got)
		}
	}
	if roundLimited(&RunnerJob{State: "done", Error: "claude reported an error: rate limit"}) {
		t.Error("a done job")
	}
}

// A limit with no reset anywhere is retried limitTries times, then counted:
// words that only looked like a limit can't hold the pull request off the
// ladder for good, and the assessor's counted failure parks it for a person.
func TestBabysitLimitWithoutResetCounts(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	b := be.toAssessor()
	msg := "claude reported an error: rate limit"
	for i := 1; i <= limitTries; i++ {
		be.failWith(b.JobID, msg)
		b = be.babysit()
		if b.JobID != 0 || b.limits[assessorCLI].Tries != i || len(b.Rounds) != 2 {
			t.Fatalf("try %d: job %d, tries %d, %d rounds", i, b.JobID, b.limits[assessorCLI].Tries, len(b.Rounds))
		}
		be.setClock(be.clockNow().Add(limitRetry + time.Minute))
		be.runnerOnline()
		be.step()
		if b = be.babysit(); b.JobID == 0 || !b.Rounds[len(b.Rounds)-1].Assessor {
			t.Fatalf("try %d: the assessor didn't go again: %+v", i, b)
		}
	}
	be.failWith(b.JobID, msg)
	b = be.babysit()
	if len(b.Rounds) != 3 || b.limits[assessorCLI].Tries != 0 {
		t.Fatalf("the last try wasn't counted: %d rounds, tries %d", len(b.Rounds), b.limits[assessorCLI].Tries)
	}
	be.step()
	if !parkedOn(be.babysit(), pr.HeadSHA) {
		t.Fatal("not parked for a person")
	}
}

// A transient HTTP 429 is still "busy" for audits; only a spent plan is "spent".
func TestAuditFailureKindKeeps429Busy(t *testing.T) {
	for text, want := range map[string]string{
		"API Error: 429 too many requests":                                                                       "busy",
		"You've hit your weekly limit · resets 5pm (UTC)":                                                        "spent",
		"opencode's model refused: Free usage limit reached. Free models work in OpenCode (https://opencode.ai)": "spent",
	} {
		if got := auditFailureKind(&stepJob{Error: text}); got != want {
			t.Errorf("auditFailureKind(%q) = %q, want %q", text, got, want)
		}
	}
}

// When Claude Code quota is exhausted (either recorded in b.limits["claude"]
// after a limit error or proactively via >=99% quota_samples), babysit rounds
// fall back to Antigravity instead of freezing for days (WP-2514): rungBase
// prefers Antigravity Claude Sonnet 5.5 (antigravity:3p pool) and falls through
// to Antigravity Gemini 4 Neon (antigravity:gemini pool) if 3P is full, while
// rungStrong uses Antigravity Gemini 4 Neon directly. If Antigravity is also
// limited, the babysit waits cleanly.
func TestBabysitFallsBackToAntigravityWhenClaudeQuotaExhausted(t *testing.T) {
	t.Run("reactive fallback after claude weekly limit uses antigravity sonnet on rungBase", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		be.start(be.open())
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\nFAIL\tapp\n"
		be.sg.sm.Unlock()
		be.ci("7777777aaaa", CheckFailed)
		b := be.babysit()
		if in := be.jobInput(b.JobID); in.CLI != claudeCLI {
			t.Fatalf("initial job cli = %q, want %q", in.CLI, claudeCLI)
		}
		be.failWith(b.JobID, "claude reported an error: You've hit your weekly limit · resets Dec 19, 5pm (UTC)")
		b = be.babysit()
		if b.JobID == 0 || len(be.jobs()) != 2 {
			t.Fatalf("after claude limit with antigravity online: job=%d jobs=%d state=%s wait=%q", b.JobID, len(be.jobs()), b.State, b.Wait)
		}
		in := be.jobInput(b.JobID)
		if in.CLI != assessorCLI || in.Model != antigravitySonnetAuditModel.Model || in.Effort != assessorEffort {
			t.Fatalf("fallback job = %s/%s (%s), want %s/%s (%s)", in.CLI, in.Model, in.Effort, assessorCLI, antigravitySonnetAuditModel.Model, assessorEffort)
		}
		if len(b.Rounds) != 1 || b.Rounds[0].Assessor || b.Rounds[0].CLI != assessorCLI || b.Rounds[0].Ran != antigravitySonnetAuditModel.Model {
			t.Fatalf("fallback round = %+v, want non-assessor CLI=%q Ran=%q", b.Rounds, assessorCLI, antigravitySonnetAuditModel.Model)
		}
		// If Antigravity 3P (Sonnet) hits a usage limit, per-pool tracking
		// falls straight through to Antigravity Gemini 4 Neon (WP-2514); only
		// when Gemini also hits a limit does the babysit wait cleanly.
		be.failWith(b.JobID, "antigravity reported an error: You've hit your usage limit")
		b = be.babysit()
		if b.JobID == 0 || len(be.jobs()) != 3 {
			t.Fatalf("after 3p limit with gemini healthy: job=%d jobs=%d state=%s wait=%q", b.JobID, len(be.jobs()), b.State, b.Wait)
		}
		if inNeon := be.jobInput(b.JobID); inNeon.CLI != assessorCLI || inNeon.Model != assessorModel {
			t.Fatalf("after 3p limit fallback = %s/%s, want %s/%s", inNeon.CLI, inNeon.Model, assessorCLI, assessorModel)
		}
		be.failWith(b.JobID, "antigravity reported an error: You've hit your usage limit")
		b = be.babysit()
		if b.JobID != 0 || b.State != BabysitWatching {
			t.Fatalf("when both Claude and all Antigravity pools limited: job=%d state=%s wait=%q", b.JobID, b.State, b.Wait)
		}
	})

	t.Run("proactive fallback uses neon when antigravity 3p pool is full and on rungStrong", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		now := be.clockNow()
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, session) VALUES (?, ?, ?, 'seven_day', 100, ?, 's'), (?, ?, ?, 'seven_day', 100, ?, 's2')`,
			be.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, now.Add(48*time.Hour).UnixMilli(),
			be.admin.User.ID, now.UnixMilli(), QuotaPoolAntigravity3P, now.Add(24*time.Hour).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		be.start(be.open())
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\nFAIL\tapp\n"
		be.sg.sm.Unlock()
		be.ci("7777777aaaa", CheckFailed)
		b := be.babysit()
		if b.JobID == 0 || len(be.jobs()) != 1 {
			t.Fatalf("proactive fallback: job=%d jobs=%d wait=%q", b.JobID, len(be.jobs()), b.Wait)
		}
		in := be.jobInput(b.JobID)
		if in.CLI != assessorCLI || in.Model != assessorModel {
			t.Fatalf("proactive fallback job = %s/%s, want %s/%s", in.CLI, in.Model, assessorCLI, assessorModel)
		}
		// Finish round 1 without fix -> round 2 (rungStrong) also uses Antigravity Neon directly.
		be.finish(b.JobID, false)
		b = be.babysit()
		if b.JobID == 0 || !b.Rounds[1].Strong || b.Rounds[1].Assessor {
			t.Fatalf("round 2 = %+v, want strong non-assessor", b.Rounds)
		}
		in2 := be.jobInput(b.JobID)
		if in2.CLI != assessorCLI || in2.Model != assessorModel {
			t.Fatalf("rungStrong fallback job = %s/%s, want %s/%s", in2.CLI, in2.Model, assessorCLI, assessorModel)
		}
	})

	t.Run("proactive claude exhaustion waits cleanly when antigravity is limited without dispatching claude or handing over", func(t *testing.T) {
		be := newBabysitEnv(t)
		yes := true
		// Antigravity-only runner (no Claude runner) + proactive 100% Claude quota.
		be.online = true
		be.runner(be.admin, "agonly", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: assessorCLI, Version: "1.0", SignedIn: &yes}}
		})
		now := be.clockNow()
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, session) VALUES (?, ?, ?, 'seven_day', 100, ?, 's')`,
			be.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, now.Add(48*time.Hour).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		be.start(be.open())
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\nFAIL\tapp\n"
		be.sg.sm.Unlock()
		be.ci("7777777aaaa", CheckFailed)
		b := be.babysit()
		if b.JobID == 0 || be.jobInput(b.JobID).CLI != assessorCLI {
			t.Fatalf("expected proactive antigravity fallback job, got job=%d state=%s wait=%q", b.JobID, b.State, b.Wait)
		}
		// Antigravity 3P hits a usage limit -> falls through to Gemini Neon;
		// then Gemini hits a usage limit -> must wait cleanly in BabysitWatching
		// (NOT hand over to BabysitNeedsPerson and NOT enqueue a Claude job).
		be.failWith(b.JobID, "antigravity reported an error: You've hit your usage limit")
		b = be.babysit()
		if b.JobID == 0 || be.jobInput(b.JobID).Model != assessorModel {
			t.Fatalf("after 3p limit expected neon fallback, got job=%d state=%s wait=%q", b.JobID, b.State, b.Wait)
		}
		be.failWith(b.JobID, "antigravity reported an error: You've hit your usage limit")
		b = be.babysit()
		if b.JobID != 0 || b.State != BabysitWatching || !strings.Contains(b.Wait, "Antigravity usage limit") {
			t.Fatalf("after all antigravity pools limited under proactive claude exhaustion: job=%d state=%s wait=%q", b.JobID, b.State, b.Wait)
		}
		// Even with an online Claude runner, proactive 100% Claude quota + limited Antigravity
		// must wait rather than dispatching a doomed Claude job.
		be.runnerOnline()
		be.step()
		b = be.babysit()
		if b.JobID != 0 || len(be.jobs()) != 2 || b.State != BabysitWatching {
			t.Fatalf("with claude runner online while claude=100%% and ag limited: job=%d jobs=%d state=%s wait=%q", b.JobID, len(be.jobs()), b.State, b.Wait)
		}
	})

	t.Run("held-edit verification treats antigravity sonnet round as claude maker", func(t *testing.T) {
		sonnetRound := BabysitRound{CLI: assessorCLI, Ran: antigravitySonnetAuditModel.Model}
		if got := heldMakerForRound(sonnetRound); got.name != heldMakerClaude.name {
			t.Fatalf("heldMakerForRound(antigravity/claude-sonnet-5-5-high) = %q, want %q", got.name, heldMakerClaude.name)
		}
		neonRound := BabysitRound{CLI: assessorCLI, Ran: assessorModel}
		if got := heldMakerForRound(neonRound); got.name != heldMakerGemini.name {
			t.Fatalf("heldMakerForRound(antigravity/gemini-4-neon-high) = %q, want %q", got.name, heldMakerGemini.name)
		}
	})

	// WP-2514 narrows Antigravity fallback strictly to exhausted Claude quota:
	// when Claude quota lifts (below 99%), resolveRoundFallback returns Claude
	// without interfering with WP-2460 pace/burst holds (see TestQuotaReviewAuditFindingsTDD).
	t.Run("non-exhausted claude quota returns claude untouched", func(t *testing.T) {
		be := newBabysitEnv(t)
		yes := true
		be.runner(be.admin, "agonly", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{{Name: assessorCLI, Version: "1.0", SignedIn: &yes}}
		})
		now := be.clockNow()
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, session) VALUES (?, ?, ?, 'seven_day', 5, ?, 's')`,
			be.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, now.Add(7*24*time.Hour).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		pr := be.open()
		be.start(pr)
		cli, model, fbWait, fellBack := be.s.resolveRoundFallback(be.ctx, be.babysit(), pr, rungBase)
		if cli != claudeCLI || model != "" || fbWait != "" || fellBack {
			t.Fatalf("resolveRoundFallback(healthy claude) = (%q, %q, %q, %v), want (%q, \"\", \"\", false)", cli, model, fbWait, fellBack, claudeCLI)
		}
	})

	// 5086.3: Claude-exhausted babysit with only a Claude runner online must not dispatch a doomed Claude job.
	t.Run("claude-only runner waits instead of dispatching doomed claude job at 100% quota", func(t *testing.T) {
		be := newBabysitEnv(t)
		yes := true
		claudeOnly := func() {
			be.runner(be.admin, "laptop", func(r *RunnerRegistration) {
				r.CLIs = []RunnerCLI{{Name: claudeCLI, Version: "2.1", SignedIn: &yes}}
			})
		}
		claudeOnly()
		now := be.clockNow()
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, session) VALUES (?, ?, ?, 'seven_day', 100, ?, 's')`,
			be.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, now.Add(24*time.Hour).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		be.start(be.open())
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\nFAIL\tapp\n"
		be.sg.sm.Unlock()
		be.ci("7777777aaaa", CheckFailed)
		claudeOnly()
		be.step()
		b := be.babysit()
		if b.JobID != 0 || len(be.jobs()) != 0 {
			t.Fatalf("doomed claude job was enqueued at 100%% quota: job=%d jobs=%d state=%s wait=%q", b.JobID, len(be.jobs()), b.State, b.Wait)
		}
		if b.State != BabysitResting || !isBabysitQuotaWait(b.Wait) {
			t.Fatalf("expected resting quota wait with default policy, got state=%s wait=%q", b.State, b.Wait)
		}
		// Also verify when WP-2460 quota limits are off (babysitHeld == nil)
		// and a runtime Claude usage limit is recorded in auditSpent,
		// resolveRoundFallback still holds instead of dispatching Claude
		// (whereas QuotaOffUntil alone overrides quota_samples per WP-2538).
		offUntil := be.clockNow().Add(2 * time.Hour)
		if _, err := be.s.SetAutopilot(be.ctx, be.admin, "", AutopilotSettingInput{QuotaOffUntil: &offUntil}); err != nil {
			t.Fatal(err)
		}
		be.s.auditSpent.noteUntil(be.clockNow(), now.Add(24*time.Hour), be.admin.User.ID, claudeCLI, "sonnet")
		be.s.Wait()
		claudeOnly()
		be.step()
		b = be.babysit()
		if b.JobID != 0 || len(be.jobs()) != 0 {
			t.Fatalf("doomed claude job enqueued with active runtime Claude limit: job=%d jobs=%d state=%s wait=%q", b.JobID, len(be.jobs()), b.State, b.Wait)
		}
		if b.State != BabysitWatching || !strings.Contains(b.Wait, "usage limit is active") {
			t.Fatalf("expected watching usage-limit wait with policy off and runtime limit active, got state=%s wait=%q", b.State, b.Wait)
		}
	})

	// 5086.6: Unclaimed queued Claude round is withdrawn when quota becomes exhausted and falls back to Antigravity.
	t.Run("queued claude round withdrawn when quota becomes exhausted", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		be.start(be.open())
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = "--- FAIL: TestExport (0.01s)\nFAIL\tapp\n"
		be.sg.sm.Unlock()
		be.ci("7777777aaaa", CheckFailed)
		b := be.babysit()
		firstJob := b.JobID
		if firstJob == 0 || be.jobInput(firstJob).CLI != claudeCLI {
			t.Fatalf("initial queued job = %d (%q), want claude", firstJob, be.jobInput(firstJob).CLI)
		}
		// Leave job unclaimed; Claude quota now reads 100%.
		now := be.clockNow()
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, session) VALUES (?, ?, ?, 'seven_day', 100, ?, 's')`,
			be.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, now.Add(24*time.Hour).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		be.runnerOnline()
		be.step()
		var oldState string
		if err := be.s.db.R.QueryRow(`SELECT state FROM runner_jobs WHERE id = ?`, firstJob).Scan(&oldState); err != nil {
			t.Fatal(err)
		}
		if oldState != "cancelled" {
			t.Fatalf("queued claude job %d state = %q, want cancelled", firstJob, oldState)
		}
		b = be.babysit()
		if b.JobID == 0 || b.JobID == firstJob || be.jobInput(b.JobID).CLI != assessorCLI {
			t.Fatalf("expected antigravity replacement job, got job=%d state=%s wait=%q", b.JobID, b.State, b.Wait)
		}
	})

	// 5086.10 & 5086.11: Assessor Antigravity Gemini limit uses antigravity:gemini pool reset
	// time AND does not block 3P Sonnet fallback on rungBase.
	t.Run("assessor gemini limit uses pool reset and does not block 3p sonnet fallback", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		b := be.toAssessor()
		if in := be.jobInput(b.JobID); in.CLI != assessorCLI || in.Model != assessorModel {
			t.Fatalf("expected assessor round, got %s/%s", in.CLI, in.Model)
		}
		// Insert antigravity:gemini sample at 100% resetting 8h out.
		now := be.clockNow()
		gemReset := now.Add(8 * time.Hour).Truncate(time.Millisecond)
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, session) VALUES (?, ?, ?, 'seven_day', 100, ?, 's')`,
			be.admin.User.ID, now.UnixMilli(), QuotaPoolAntigravityGemini, gemReset.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		// Fail assessor round with a usage-limit error that has no reset timestamp.
		be.failWith(b.JobID, "antigravity reported an error: You've hit your usage limit")
		b = be.babysit()
		if got := b.limits[assessorCLI].Until; got != gemReset.UnixMilli() {
			t.Fatalf("assessor b.limits[antigravity].Until = %v, want pool reset %v (not 30m limitRetry)", msTime(got), gemReset)
		}
		// Now exhaust Claude quota and ask resolveRoundFallback + roundRunnerWaitFor
		// for rungBase: 3P Sonnet must NOT be blocked by the assessor Gemini limit.
		if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, session) VALUES (?, ?, ?, 'seven_day', 100, ?, 's')`,
			be.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, now.Add(48*time.Hour).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		be.runnerOnline()
		cli, model, fbWait, fellBack := be.s.resolveRoundFallback(be.ctx, b, pr, rungBase)
		if !fellBack || cli != assessorCLI || model != antigravitySonnetAuditModel.Model || fbWait != "" {
			t.Fatalf("resolveRoundFallback(rungBase) = (%q, %q, %q, %v); want (%q, %q, \"\", true)",
				cli, model, fbWait, fellBack, assessorCLI, antigravitySonnetAuditModel.Model)
		}
		if rw := be.s.roundRunnerWaitFor(be.ctx, b, pr, cli, model); rw != "" {
			t.Fatalf("roundRunnerWaitFor(antigravity 3p) = %q, want empty (assessor gemini limit must not block 3p)", rw)
		}
	})

	// c10667: When Claude is exhausted, Antigravity runner is ready, and every
	// Antigravity candidate is unavailable (including auditSpent or boundary
	// timestamps), resolveRoundFallback must hold/wait on Antigravity and never
	// fall through to Claude with an empty wait.
	t.Run("exhausted claude with all antigravity candidates unavailable never falls through to claude", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		b := be.babysit()
		base := be.clockNow()
		// Mark Claude exhausted via auditSpent (and quota_samples) and mark both
		// Antigravity pools unavailable via auditSpent and boundary b.limits.
		be.s.auditSpent.noteUntil(base, base.Add(2*time.Hour), be.admin.User.ID, claudeCLI, "sonnet")
		be.s.auditSpent.noteUntil(base, base.Add(time.Hour), be.admin.User.ID, assessorCLI, antigravitySonnetAuditModel.Model)
		be.s.auditSpent.noteUntil(base, base.Add(90*time.Minute), be.admin.User.ID, assessorCLI, assessorModel)
		cli, model, fbWait, fellBack := be.s.resolveRoundFallback(be.ctx, b, pr, rungBase)
		if cli != assessorCLI || model != "" || fbWait == "" || fellBack {
			t.Fatalf("resolveRoundFallback(all AG spent in auditSpent) = (%q, %q, %q, %v); want (%q, \"\", non-empty wait, false)",
				cli, model, fbWait, fellBack, assessorCLI)
		}

		// Boundary clock-tick test (c10667): clock ticks between calls while
		// limits sit right on the boundary; resolveRoundFallback must still wait
		// and never return (claude, "", "", false).
		be.s.auditSpent.clear(be.admin.User.ID, assessorCLI, antigravitySonnetAuditModel.Model)
		be.s.auditSpent.clear(be.admin.User.ID, assessorCLI, assessorModel)
		b.limits = map[string]cliLimit{
			claudeCLI:                  {Until: base.Add(2 * time.Hour).UnixMilli(), At: base.UnixMilli()},
			QuotaPoolAntigravity3P:     {Until: base.Add(2 * time.Millisecond).UnixMilli(), At: base.UnixMilli()},
			QuotaPoolAntigravityGemini: {Until: base.Add(2 * time.Millisecond).UnixMilli(), At: base.UnixMilli()},
		}
		var tick int64
		be.s.SetClock(func() time.Time {
			tick++
			return base.Add(time.Duration(tick) * time.Millisecond)
		})
		cli, model, fbWait, fellBack = be.s.resolveRoundFallback(be.ctx, b, pr, rungBase)
		if cli == claudeCLI && fbWait == "" {
			t.Fatalf("boundary tick fell through to claude with empty wait: (%q, %q, %q, %v)", cli, model, fbWait, fellBack)
		}
		if cli == assessorCLI && !fellBack && fbWait == "" {
			t.Fatalf("boundary tick returned antigravity without fallback or wait: (%q, %q, %q, %v)", cli, model, fbWait, fellBack)
		}
	})

	// 5092.4: A transient ownerRunners read error during resolveRoundFallback
	// while Claude quota is exhausted must wait/retry rather than treating the
	// error as "no runners" and letting dispatchRound enqueue Claude.
	t.Run("ownerRunners error under exhausted claude waits instead of returning claude", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		b := be.babysit()
		now := be.clockNow()
		be.s.auditSpent.noteUntil(now, now.Add(2*time.Hour), be.admin.User.ID, claudeCLI, "sonnet")
		// Simulate a transient DB error reading runners.
		if _, err := be.s.db.W.Exec(`ALTER TABLE runners RENAME TO runners_tmp_err`); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = be.s.db.W.Exec(`ALTER TABLE runners_tmp_err RENAME TO runners`)
		})
		cli, model, fbWait, fellBack := be.s.resolveRoundFallback(be.ctx, b, pr, rungBase)
		if fbWait == "" || !strings.HasPrefix(fbWait, gateRetryPrefix) || fellBack {
			t.Fatalf("resolveRoundFallback(ownerRunners err, grace fresh) = (%q, %q, %q, %v); want gateRetryWait", cli, model, fbWait, fellBack)
		}
		if d := be.s.dispatchRound(be.ctx, b, pr, &BabysitRound{N: 1}, &roundPlan{rung: rungBase}, nil); d.job != 0 || d.wait == "" {
			t.Fatalf("dispatchRound(ownerRunners err, grace fresh) = %+v; want wait with no job", d)
		}
		// Even after runner grace is spent, exhausted Claude must still hold on
		// Claude quota wait rather than returning empty wait.
		b.State = BabysitWatching
		b.Wait = fbWait
		b.WaitSince = now.Add(-babysitRunnerGrace - time.Minute)
		cli, model, fbWait, fellBack = be.s.resolveRoundFallback(be.ctx, b, pr, rungBase)
		if fbWait == "" || fellBack {
			t.Fatalf("resolveRoundFallback(ownerRunners err, grace spent) = (%q, %q, %q, %v); want non-empty Claude quota wait", cli, model, fbWait, fellBack)
		}
		if d := be.s.dispatchRound(be.ctx, b, pr, &BabysitRound{N: 1}, &roundPlan{rung: rungBase}, nil); d.job != 0 || d.wait == "" {
			t.Fatalf("dispatchRound(ownerRunners err, grace spent) = %+v; want wait with no job", d)
		}
	})

	// c10668: When dispatchRound targets an Antigravity fallback and
	// EnqueueRunnerJob fails (e.g. ErrNoRunner or DB fault), the round handed
	// over to a session must leave round.Ran empty (since no job started) while
	// marking round.Fallback=true so dead-session recovery does not misclassify
	// it as an assessor round.
	t.Run("failed fallback enqueue leaves round.Ran empty and preserves non-assessor recovery", func(t *testing.T) {
		be := newBabysitEnv(t)
		yes := true
		be.runner(be.admin, "ag-fail-enq", func(r *RunnerRegistration) {
			r.CLIs = []RunnerCLI{
				{Name: claudeCLI, Version: "2.1", SignedIn: &yes},
				{Name: assessorCLI, Version: "1.0", SignedIn: &yes},
			}
		})
		pr := be.open()
		be.start(pr)
		now := be.clockNow()
		be.s.auditSpent.noteUntil(now, now.Add(4*time.Hour), be.admin.User.ID, claudeCLI, "sonnet")
		// Fail only INSERT into runner_jobs so EnqueueRunnerJob fails after fallback selection.
		if _, err := be.s.db.W.Exec(`CREATE TRIGGER fail_enq_c10668 BEFORE INSERT ON runner_jobs BEGIN SELECT RAISE(ABORT, 'simulated enqueue failure'); END`); err != nil {
			t.Fatal(err)
		}
		restoreJobs := func() {
			_, _ = be.s.db.W.Exec(`DROP TRIGGER IF EXISTS fail_enq_c10668`)
		}
		t.Cleanup(restoreJobs)
		be.sg.sm.Lock()
		be.sg.logs["ci / test"] = "--- FAIL: TestEnqFail (0.01s)\nFAIL\tapp\n"
		be.sg.sm.Unlock()
		be.ci("7777777aaaa", CheckFailed)
		b := be.babysit()
		if len(b.Rounds) != 1 || b.Rounds[0].To != "session" {
			t.Fatalf("expected session handover after failed enqueue, got rounds=%+v", b.Rounds)
		}
		r0 := b.Rounds[0]
		if r0.Ran != "" {
			t.Fatalf("failed fallback enqueue must not set round.Ran, got %q", r0.Ran)
		}
		if !r0.Fallback || r0.CLI != assessorCLI || r0.Assessor {
			t.Fatalf("failed fallback handover = {Fallback:%v CLI:%q Assessor:%v}, want {true %q false}", r0.Fallback, r0.CLI, r0.Assessor, assessorCLI)
		}
		// Restore runner_jobs, mark the handover recoverable (as an ErrNoRunner
		// failure from EnqueueRunnerJob produces), and end the shipping session:
		// recovery must launch a normal (non-assessor) fallback round.
		restoreJobs()
		b.Rounds[0].Recoverable = true
		rawRounds, _ := json.Marshal(b.Rounds)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET rounds = ? WHERE id = ?`, string(rawRounds), b.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE agent_sessions SET ended_at = ? WHERE id = ?`, now.UnixMilli(), be.agent.Session); err != nil {
			t.Fatal(err)
		}
		be.step()
		b = be.babysit()
		if b.State != BabysitWorking || len(b.Rounds) != 2 || b.Rounds[1].Assessor || !b.Rounds[1].Fallback || b.Rounds[1].Ran != antigravitySonnetAuditModel.Model {
			t.Fatalf("recovered fallback round misclassified: state=%s rounds=%+v", b.State, b.Rounds)
		}
	})

	// 6460.2: OpenCode Go babysit limits must round-trip under b.limits["opencode-go"]:
	// uncountLimitedRound writes it (including for claim-time escalations) and
	// mirrors plan limits to auditSpent, limitWaitUntilFor reads it without
	// blocking opencode/openllms/*, and recordRoundOutcome clears it on a
	// subsequent counted/done opencode-go round.
	t.Run("opencode-go limit wait, escalation, auditSpent mirror, and outcome clearing", func(t *testing.T) {
		be := newBabysitEnv(t)
		pr := be.open()
		be.start(pr)
		b := be.babysit()
		now := be.clockNow()

		// 1. Direct opencode-go round hits a plan limit.
		jobID := int64(9001)
		if _, err := be.s.db.W.ExecContext(be.ctx,
			`INSERT INTO runner_jobs(id, owner_id, kind, cli, state, input, timeout, created_at) VALUES (?, ?, 'agent', 'opencode', 'failed', '{}', 60, ?)`,
			jobID, be.admin.User.ID, now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		b.Rounds = []BabysitRound{{N: 1, Job: jobID, CLI: "opencode", Model: "opencode-go/deepseek-v4.1-flash"}}
		if !be.s.uncountLimitedRound(be.ctx, b, jobID, "usage limit reached", json.RawMessage(`{}`)) {
			t.Fatalf("expected opencode-go round to be uncounted")
		}
		if _, ok := b.limits["opencode-go"]; !ok {
			t.Fatalf("b.limits = %+v, want opencode-go entry", b.limits)
		}
		if _, ok := b.limits["opencode"]; ok {
			t.Fatalf("b.limits unexpectedly polluted opencode key: %+v", b.limits)
		}
		wait, until := be.s.limitWaitUntilFor(be.ctx, b, "opencode", "opencode-go/deepseek-v4.1-flash")
		if wait == "" || until <= now.UnixMilli() || !strings.Contains(wait, "OpenCode Go") {
			t.Fatalf("limitWaitUntilFor(opencode-go) = (%q, %d), want active OpenCode Go wait", wait, until)
		}
		if olWait, olUntil := be.s.limitWaitUntilFor(be.ctx, b, "opencode", "openllms/free"); olWait != "" || olUntil != 0 {
			t.Fatalf("limitWaitUntilFor(openllms) = (%q, %d), want empty", olWait, olUntil)
		}
		if !be.s.auditSpent.poolUntil(now, be.admin.User.ID, "opencode-go").After(now) {
			t.Fatalf("expected opencode-go plan limit to mirror to auditSpent")
		}

		// 2. Claim-time escalation to opencode/opencode-go/* also keys under opencode-go.
		escJobID := int64(9002)
		escInput := json.RawMessage(`{"cli":"opencode","model":"opencode-go/muse-ember-1.1","escalated_from":"sonnet","escalated_reason":"fallback"}`)
		if _, err := be.s.db.W.ExecContext(be.ctx,
			`INSERT INTO runner_jobs(id, owner_id, kind, cli, state, input, timeout, created_at) VALUES (?, ?, 'agent', 'opencode', 'failed', ?, 60, ?)`,
			escJobID, be.admin.User.ID, string(escInput), now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		b.Rounds = []BabysitRound{{N: 1, Job: escJobID, CLI: claudeCLI, Model: "sonnet"}}
		if !be.s.uncountLimitedRound(be.ctx, b, escJobID, "usage limit reached", escInput) {
			t.Fatalf("expected escalated opencode-go round to be uncounted")
		}
		if _, ok := b.limits["opencode"]; ok {
			t.Fatalf("escalated opencode-go round polluted b.limits[opencode]: %+v", b.limits)
		}

		// 3. A done opencode-go round that STARTED BEFORE a newer auditSpent hold
		// must preserve that newer shared hold (c12289).
		olderDoneJobID := int64(9003)
		startedBefore := now.Add(-2 * time.Minute)
		if _, err := be.s.db.W.ExecContext(be.ctx,
			`INSERT INTO runner_jobs(id, owner_id, kind, cli, state, input, result, timeout, created_at, started_at, finished_at) VALUES (?, ?, 'agent', 'opencode', 'done', ?, '{"pushed":false}', 60, ?, ?, ?)`,
			olderDoneJobID, be.admin.User.ID, string(escInput), startedBefore.UnixMilli(), startedBefore.UnixMilli(), now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		b.Rounds = []BabysitRound{{N: 1, Job: olderDoneJobID, CLI: claudeCLI, Model: "sonnet"}}
		rawRounds, _ := json.Marshal(b.Rounds)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET job_id = ?, rounds = ? WHERE id = ?`, olderDoneJobID, string(rawRounds), b.ID); err != nil {
			t.Fatal(err)
		}
		be.s.recordRoundOutcome(be.ctx, b.ID, olderDoneJobID)
		if !be.s.auditSpent.poolUntil(now, be.admin.User.ID, "opencode-go").After(now) {
			t.Fatalf("recordRoundOutcome(done) cleared a newer opencode-go auditSpent hold recorded after job started")
		}

		// 4. Subsequent done opencode-go round started AFTER the hold clears
		// both b.limits["opencode-go"] and auditSpent.
		doneJobID := int64(9004)
		startedAfter := now.Add(time.Minute)
		be.setClock(startedAfter)
		if _, err := be.s.db.W.ExecContext(be.ctx,
			`INSERT INTO runner_jobs(id, owner_id, kind, cli, state, input, result, timeout, created_at, started_at, finished_at) VALUES (?, ?, 'agent', 'opencode', 'done', ?, '{"pushed":false}', 60, ?, ?, ?)`,
			doneJobID, be.admin.User.ID, string(escInput), startedAfter.UnixMilli(), startedAfter.UnixMilli(), startedAfter.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		b.Rounds = []BabysitRound{{N: 1, Job: doneJobID, CLI: claudeCLI, Model: "sonnet"}}
		rawRounds, _ = json.Marshal(b.Rounds)
		if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET job_id = ?, rounds = ? WHERE id = ?`, doneJobID, string(rawRounds), b.ID); err != nil {
			t.Fatal(err)
		}
		be.s.recordRoundOutcome(be.ctx, b.ID, doneJobID)
		after := be.babysit()
		if _, ok := after.limits["opencode-go"]; ok {
			t.Fatalf("recordRoundOutcome left opencode-go limit uncleared: %+v", after.limits)
		}
		if be.s.auditSpent.poolUntil(startedAfter, be.admin.User.ID, "opencode-go").After(startedAfter) {
			t.Fatalf("recordRoundOutcome(done) left opencode-go auditSpent hold uncleared")
		}

		// 5. The same older-start preservation applies to Claude and Antigravity
		// done rounds in recordRoundOutcome (not only opencode-go).
		for _, tc := range []struct {
			jobID int64
			cli   string
			model string
			pool  string
		}{
			{9005, claudeCLI, "sonnet", QuotaPoolClaude},
			{9006, assessorCLI, assessorModel, QuotaPoolAntigravityGemini},
		} {
			be.s.auditSpent.noteUntil(startedAfter, startedAfter.Add(time.Hour), be.admin.User.ID, tc.cli, tc.model)
			olderStart := startedAfter.Add(-5 * time.Minute)
			if _, err := be.s.db.W.ExecContext(be.ctx,
				`INSERT INTO runner_jobs(id, owner_id, kind, cli, state, input, result, timeout, created_at, started_at, finished_at) VALUES (?, ?, 'agent', ?, 'done', '{}', '{"pushed":false}', 60, ?, ?, ?)`,
				tc.jobID, be.admin.User.ID, tc.cli, olderStart.UnixMilli(), olderStart.UnixMilli(), startedAfter.UnixMilli()); err != nil {
				t.Fatal(err)
			}
			b.Rounds = []BabysitRound{{N: 1, Job: tc.jobID, CLI: tc.cli, Model: tc.model}}
			rawRounds, _ = json.Marshal(b.Rounds)
			if _, err := be.s.db.W.ExecContext(be.ctx, `UPDATE babysits SET job_id = ?, rounds = ? WHERE id = ?`, tc.jobID, string(rawRounds), b.ID); err != nil {
				t.Fatal(err)
			}
			be.s.recordRoundOutcome(be.ctx, b.ID, tc.jobID)
			if !be.s.auditSpent.poolUntil(startedAfter, be.admin.User.ID, tc.pool).After(startedAfter) {
				t.Fatalf("recordRoundOutcome(done) cleared a newer %s auditSpent hold recorded after job started", tc.pool)
			}
		}
	})
}
