package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestQuotaResetNotificationAndGotify(t *testing.T) {
	e := newAnalyticsEnv(t)
	e.s.http = EgressPolicy{AllowLoopback: true}.Client(0)
	uid := e.me.User.ID

	type gotifyMsg struct {
		Title   string `json:"title"`
		Message string `json:"message"`
	}
	var mu sync.Mutex
	var pushed []gotifyMsg
	gotify := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m gotifyMsg
		if err := json.NewDecoder(r.Body).Decode(&m); err == nil {
			mu.Lock()
			pushed = append(pushed, m)
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer gotify.Close()

	prefs := UserPrefs{GotifyURL: gotify.URL, GotifyToken: "Asecret-token"}
	if _, err := e.s.UpdateUser(e.ctx, e.me, uid, UserPatch{Prefs: &prefs}); err != nil {
		t.Fatal(err)
	}

	step := func(d time.Duration) { e.setClock(e.clockNow().Add(d)) }
	post := func(pool, session string, five, seven, monthly *QuotaWindow) {
		t.Helper()
		if err := e.s.RecordQuota(e.ctx, e.me, UsageQuotaInput{
			Machine:  "chiron",
			Pool:     pool,
			Session:  session,
			FiveHour: five,
			SevenDay: seven,
			Monthly:  monthly,
		}); err != nil {
			t.Fatal(err)
		}
		e.s.Wait()
	}
	resetNotices := func() []Notification {
		list, _, err := e.s.ListNotifications(e.ctx, e.me, false, 50)
		if err != nil {
			t.Fatal(err)
		}
		var out []Notification
		for _, n := range list {
			if n.Kind == NotifyQuotaReset {
				out = append(out, n)
			}
		}
		return out
	}
	gotifyCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(pushed)
	}

	weekEnd := e.clockNow().Add(4 * 24 * time.Hour).UnixMilli()
	fiveEnd := e.clockNow().Add(3 * time.Hour).UnixMilli()

	// Normal rising Gemini usage produces no reset notice.
	post(QuotaPoolAntigravityGemini, "agy-usage", &QuotaWindow{Percent: 40, ResetsAt: fiveEnd}, &QuotaWindow{Percent: 38, ResetsAt: weekEnd}, nil)
	step(10 * time.Minute)
	post(QuotaPoolAntigravityGemini, "agy-usage", &QuotaWindow{Percent: 5, ResetsAt: fiveEnd}, &QuotaWindow{Percent: 34, ResetsAt: weekEnd}, nil)
	// Five-hour drop and small (<10pt) weekly wobble do not fire reset alerts.
	if got := len(resetNotices()); got != 0 {
		t.Fatalf("reset notices after 5h drop and <10pt weekly wobble = %d, want 0", got)
	}

	// Unexpected mid-week Gemini reset: 38% -> 0% while weekEnd stays unchanged.
	step(10 * time.Minute)
	post(QuotaPoolAntigravityGemini, "agy-usage", nil, &QuotaWindow{Percent: 0, ResetsAt: weekEnd}, nil)

	notices := resetNotices()
	if len(notices) != 1 {
		t.Fatalf("reset notices = %d, want 1", len(notices))
	}
	if notices[0].Title != "Antigravity · Gemini weekly quota reset early" {
		t.Errorf("title = %q", notices[0].Title)
	}
	if !strings.Contains(notices[0].Body, "Dropped from 38% to 0%") || !strings.Contains(notices[0].Body, "Pacing and routing now measure from this reset") {
		t.Errorf("body = %q", notices[0].Body)
	}
	if notices[0].URL != "/agents?tab=autopilot" {
		t.Errorf("url = %q, want /agents?tab=autopilot", notices[0].URL)
	}
	if gotifyCount() != 1 {
		t.Fatalf("gotify pushes = %d, want 1", gotifyCount())
	}

	// Verify Inbox classifies quota_reset in live Alert tier.
	inbox, err := e.s.Inbox(e.ctx, e.me)
	if err != nil {
		t.Fatal(err)
	}
	if inbox.Summary.ByKind[NotifyQuotaReset] != 1 {
		t.Errorf("inbox by_kind[%s] = %d, want 1", NotifyQuotaReset, inbox.Summary.ByKind[NotifyQuotaReset])
	}

	// Subsequent rising readings after the reset must NOT fire a duplicate notice.
	step(20 * time.Minute)
	post(QuotaPoolAntigravityGemini, "agy-usage", nil, &QuotaWindow{Percent: 5, ResetsAt: weekEnd}, nil)
	step(20 * time.Minute)
	post(QuotaPoolAntigravityGemini, "agy-usage", nil, &QuotaWindow{Percent: 9, ResetsAt: weekEnd}, nil)
	if got := len(resetNotices()); got != 1 || gotifyCount() != 1 {
		t.Fatalf("duplicate notice after post-reset rises: notices=%d gotify=%d", got, gotifyCount())
	}

	// Normal scheduled rollover (new resets_at +7d) must NOT trigger an early reset alert.
	nextWeek := weekEnd + quotaWeek.Milliseconds()
	step(20 * time.Minute)
	post(QuotaPoolAntigravityGemini, "agy-usage", nil, &QuotaWindow{Percent: 0, ResetsAt: nextWeek}, nil)
	if got := len(resetNotices()); got != 1 || gotifyCount() != 1 {
		t.Fatalf("normal rollover triggered early reset alert: notices=%d gotify=%d", got, gotifyCount())
	}

	// Cursor monthly mid-period reset notifies too.
	monthEnd := e.clockNow().Add(15 * 24 * time.Hour).UnixMilli()
	post(QuotaPoolCursor, "cursor-usage", nil, nil, &QuotaWindow{Percent: 72, ResetsAt: monthEnd})
	step(10 * time.Minute)
	post(QuotaPoolCursor, "cursor-usage", nil, nil, &QuotaWindow{Percent: 2, ResetsAt: monthEnd})
	if got := len(resetNotices()); got != 2 || gotifyCount() != 2 {
		t.Fatalf("after cursor monthly reset: notices=%d gotify=%d, want 2/2", got, gotifyCount())
	}
	if notices := resetNotices(); notices[0].Title != "Cursor · Auto / Grok monthly quota reset early" {
		t.Errorf("cursor title = %q", notices[0].Title)
	}

	// Muting quota_reset on Gotify keeps the Waypoint notification while skipping Gotify push.
	prefs.GotifyMuted = []string{NotifyQuotaReset}
	if _, err := e.s.UpdateUser(e.ctx, e.me, uid, UserPatch{Prefs: &prefs}); err != nil {
		t.Fatal(err)
	}
	claudeEnd := e.clockNow().Add(3 * 24 * time.Hour).UnixMilli()
	post(QuotaPoolClaude, "claude-cache", nil, &QuotaWindow{Percent: 85, ResetsAt: claudeEnd}, nil)
	step(10 * time.Minute)
	post(QuotaPoolClaude, "claude-cache", nil, &QuotaWindow{Percent: 2, ResetsAt: claudeEnd}, nil)
	if got := len(resetNotices()); got != 3 {
		t.Fatalf("claude weekly reset notices = %d, want 3", got)
	}
	if gotifyCount() != 2 {
		mu.Lock()
		t.Fatalf("gotify pushed despite gotify_muted: %d (%+v), want 2", len(pushed), pushed)
		mu.Unlock()
	}
}

func TestQuotaResetClearsRoutingAndBabysitLimits(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	b := be.babysit()
	uid := be.admin.User.ID
	now := be.clockNow()
	weekEnd := now.Add(4 * 24 * time.Hour)

	// Record 100% Antigravity Gemini usage and active babysit + auditSpent holds until weekEnd.
	if err := be.s.RecordQuota(be.ctx, be.admin, UsageQuotaInput{
		Machine:  "chiron",
		Pool:     QuotaPoolAntigravityGemini,
		Session:  "agy-usage",
		SevenDay: &QuotaWindow{Percent: 100, ResetsAt: weekEnd.UnixMilli()},
	}); err != nil {
		t.Fatal(err)
	}
	limitsJSON, _ := json.Marshal(map[string]cliLimit{
		QuotaPoolAntigravityGemini: {Until: weekEnd.UnixMilli(), At: now.UnixMilli()},
	})
	if _, err := be.s.db.W.Exec(`UPDATE babysits SET cli_limits = ? WHERE id = ?`, string(limitsJSON), b.ID); err != nil {
		t.Fatal(err)
	}
	be.s.auditSpent.noteUntil(now, weekEnd, uid, assessorCLI, assessorModel)

	// Before reset: ResolveModelSelect must exclude antigravity:gemini and auditModelSpent must be true.
	res, err := be.s.ResolveModelSelect(be.ctx, be.admin, ModelSelectRequest{Role: "reasoning", Surface: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(res.Candidates, func(c ModelSelectCandidate) bool { return c.Pool == QuotaPoolAntigravityGemini }) {
		t.Fatalf("before reset, gemini should be held out of ResolveModelSelect: %+v", res.Candidates)
	}
	if !be.s.auditModelSpent(be.ctx, uid, antigravityAuditModel, now) {
		t.Fatal("before reset, auditModelSpent(gemini) should be true")
	}

	// Unexpected mid-week reset: Gemini drops 100% -> 1% while weekEnd is unchanged.
	be.setClock(now.Add(15 * time.Minute))
	if err := be.s.RecordQuota(be.ctx, be.admin, UsageQuotaInput{
		Machine:  "chiron",
		Pool:     QuotaPoolAntigravityGemini,
		Session:  "agy-usage",
		SevenDay: &QuotaWindow{Percent: 1, ResetsAt: weekEnd.UnixMilli()},
	}); err != nil {
		t.Fatal(err)
	}

	// After reset: ResolveModelSelect must immediately offer antigravity:gemini first,
	// and auditModelSpent must clear even though the babysit's cli_limits row still stores weekEnd.
	res, err = be.s.ResolveModelSelect(be.ctx, be.admin, ModelSelectRequest{Role: "reasoning", Surface: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candidates) == 0 || res.Candidates[0].Pool != QuotaPoolAntigravityGemini {
		t.Fatalf("after reset, want antigravity:gemini first in ResolveModelSelect, got %+v", res.Candidates)
	}
	if be.s.auditModelSpent(be.ctx, uid, antigravityAuditModel, be.clockNow()) {
		t.Fatal("after reset, auditModelSpent(gemini) should be false")
	}

	// Generic 1h auditSpent cooldown (not matching weekEnd) also clears on a
	// mid-window reset when no active window in the pool is >= 99%, but does
	// NOT clear if the 5h window is still at 100%.
	be.setClock(be.clockNow().Add(10 * time.Minute))
	t5 := be.clockNow()
	fiveEnd := t5.Add(3 * time.Hour)
	if err := be.s.RecordQuota(be.ctx, be.admin, UsageQuotaInput{
		Machine:  "chiron",
		Pool:     QuotaPoolAntigravity3P,
		Session:  "agy-usage",
		FiveHour: &QuotaWindow{Percent: 100, ResetsAt: fiveEnd.UnixMilli()},
		SevenDay: &QuotaWindow{Percent: 80, ResetsAt: weekEnd.UnixMilli()},
	}); err != nil {
		t.Fatal(err)
	}
	be.s.auditSpent.note(t5, uid, assessorCLI, antigravitySonnetAuditModel.Model)
	be.setClock(t5.Add(5 * time.Minute))
	if err := be.s.RecordQuota(be.ctx, be.admin, UsageQuotaInput{
		Machine:  "chiron",
		Pool:     QuotaPoolAntigravity3P,
		Session:  "agy-usage",
		FiveHour: &QuotaWindow{Percent: 100, ResetsAt: fiveEnd.UnixMilli()},
		SevenDay: &QuotaWindow{Percent: 0, ResetsAt: weekEnd.UnixMilli()},
	}); err != nil {
		t.Fatal(err)
	}
	// Five-hour is still 100%, so 3P must stay spent.
	if !be.s.auditModelSpent(be.ctx, uid, antigravitySonnetAuditModel, be.clockNow()) {
		t.Fatal("3P should remain spent while 5h window is still 100%")
	}
}

func TestBabysitAntigravityLimitEndsAtQuotaReset(t *testing.T) {
	be := newBabysitEnv(t)
	be.runnerOnline()
	pr := be.open()
	be.start(pr)
	b := be.toAssessor()

	// Assessor (Antigravity Gemini) hits a weekly usage limit resetting in 3 days.
	now := be.clockNow()
	weekEnd := now.Add(3 * 24 * time.Hour).Truncate(time.Minute)
	if err := be.s.RecordQuota(be.ctx, be.admin, UsageQuotaInput{
		Machine:  "chiron",
		Pool:     QuotaPoolAntigravityGemini,
		Session:  "agy-usage",
		SevenDay: &QuotaWindow{Percent: 100, ResetsAt: weekEnd.UnixMilli()},
	}); err != nil {
		t.Fatal(err)
	}
	be.failWith(b.JobID, "antigravity reported an error: You've hit your usage limit")
	b = be.babysit()
	if b.JobID != 0 || b.limits[assessorCLI].Until != weekEnd.UnixMilli() {
		t.Fatalf("after assessor limit: job=%d until=%v want=%v", b.JobID, msTime(b.limits[assessorCLI].Until), weekEnd)
	}
	if got := len(be.jobs()); got != 3 {
		t.Fatalf("jobs before reset = %d, want 3", got)
	}

	// Unexpected mid-week reset arrives via RecordQuota: 100% -> 2% with same weekEnd.
	be.setClock(now.Add(10 * time.Minute))
	if err := be.s.RecordQuota(be.ctx, be.admin, UsageQuotaInput{
		Machine:  "chiron",
		Pool:     QuotaPoolAntigravityGemini,
		Session:  "agy-usage",
		SevenDay: &QuotaWindow{Percent: 2, ResetsAt: weekEnd.UnixMilli()},
	}); err != nil {
		t.Fatal(err)
	}
	be.runnerOnline()
	be.step()
	b = be.babysit()
	if len(be.jobs()) != 4 || b.JobID == 0 || !b.Rounds[len(b.Rounds)-1].Assessor {
		t.Fatalf("after antigravity quota reset: jobs=%d jobID=%d state=%s wait=%q", len(be.jobs()), b.JobID, b.State, b.Wait)
	}
}

func TestJobEscalationClearsLimitRefusalOnQuotaReset(t *testing.T) {
	be := newBabysitEnv(t)
	uid := be.admin.User.ID
	now := be.clockNow()
	weekEnd := now.Add(4 * 24 * time.Hour).Truncate(time.Minute)

	// Record 100% Gemini quota before a failed Antigravity job hits the weekly limit.
	if err := be.s.RecordQuota(be.ctx, be.admin, UsageQuotaInput{
		Machine:  "chiron",
		Pool:     QuotaPoolAntigravityGemini,
		Session:  "agy-usage",
		SevenDay: &QuotaWindow{Percent: 100, ResetsAt: weekEnd.UnixMilli()},
	}); err != nil {
		t.Fatal(err)
	}

	// Insert a failed Antigravity job whose error names the weekly reset time.
	resetStr := weekEnd.UTC().Format("Jan 2, 15:04 (UTC)")
	msg := "antigravity reported an error: You've hit your weekly limit · resets " + resetStr
	if _, err := be.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, cli, state, input, error, timeout, created_at, started_at, finished_at)
		VALUES (?, 'audit', 'antigravity', 'failed', ?, ?, 60, ?, ?, ?)`,
		uid, `{"cli":"antigravity","model":"gemini-4-neon-high"}`, msg,
		now.UnixMilli(), now.UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatal(err)
	}

	// Before reset: escalationRefusedUntil suppresses escalation until weekEnd.
	until, err := be.s.escalationRefusedUntil(be.ctx, be.s.db.R, uid, assessorCLI, "gemini-4-neon-high")
	if err != nil {
		t.Fatal(err)
	}
	if !until.Equal(weekEnd) {
		t.Fatalf("before reset: escalationRefusedUntil = %v, want %v", until, weekEnd)
	}

	// Mid-period Gemini quota reset arrives: 100% -> 2% with same weekEnd.
	be.setClock(now.Add(15 * time.Minute))
	if err := be.s.RecordQuota(be.ctx, be.admin, UsageQuotaInput{
		Machine:  "chiron",
		Pool:     QuotaPoolAntigravityGemini,
		Session:  "agy-usage",
		SevenDay: &QuotaWindow{Percent: 2, ResetsAt: weekEnd.UnixMilli()},
	}); err != nil {
		t.Fatal(err)
	}

	// After reset: limit refusal is cleared so upgrades/escalations resume immediately.
	until, err = be.s.escalationRefusedUntil(be.ctx, be.s.db.R, uid, assessorCLI, "gemini-4-neon-high")
	if err != nil {
		t.Fatal(err)
	}
	if !until.IsZero() {
		t.Fatalf("after reset: escalationRefusedUntil = %v, want zero", until)
	}

	// Non-limit refusal (model unavailable) must NOT be cleared by a quota reset.
	t2 := be.clockNow().Add(time.Minute)
	be.setClock(t2)
	if _, err := be.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, cli, state, input, error, timeout, created_at, started_at, finished_at)
		VALUES (?, 'audit', 'antigravity', 'failed', ?, ?, 60, ?, ?, ?)`,
		uid, `{"cli":"antigravity","model":"gemini-4-neon-high"}`,
		"antigravity reported an error: model gemini-4-neon-high not found",
		t2.UnixMilli(), t2.UnixMilli(), t2.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	until, err = be.s.escalationRefusedUntil(be.ctx, be.s.db.R, uid, assessorCLI, "gemini-4-neon-high")
	if err != nil {
		t.Fatal(err)
	}
	if !until.After(t2) {
		t.Fatalf("model-not-found refusal should stay active after reset, got %v", until)
	}
}
