package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestSyncClaudeQuotaFromClaudeAndT3Caches(t *testing.T) {
	now := time.Date(2026, 12, 25, 19, 45, 0, 0, time.UTC)
	origNow := claudeQuotaNow
	origT3 := t3ClaudeCachePathFunc
	claudeQuotaNow = func() time.Time { return now }
	t.Cleanup(func() {
		claudeQuotaNow = origNow
		t3ClaudeCachePathFunc = origT3
	})

	tmp := t.TempDir()
	claudeDirPath := filepath.Join(tmp, ".claude")
	if err := os.MkdirAll(claudeDirPath, 0o700); err != nil {
		t.Fatal(err)
	}
	claudeJSONPath := filepath.Join(tmp, ".claude.json")
	t3CachePath := filepath.Join(tmp, "claudeAgent.json")
	t3ClaudeCachePathFunc = func() string { return t3CachePath }

	fetchedAt := now.Add(-15 * time.Minute)
	sevenReset := now.Add(21 * time.Hour).UTC().Format(time.RFC3339)
	fiveReset := now.Add(3 * time.Hour).UTC().Format(time.RFC3339)

	// Write ~/.claude.json with 100% seven_day and null five_hour resets_at (matching live Claude Code output).
	ccRaw := map[string]any{
		"oauthAccount": map[string]any{"accountUuid": "acct-uuid-1"},
		"cachedUsageUtilization": map[string]any{
			"fetchedAtMs": fetchedAt.UnixMilli(),
			"accountUuid": "acct-uuid-1",
			"utilization": map[string]any{
				"five_hour": map[string]any{"utilization": 0, "utilization_precise": 0, "resets_at": nil},
				"seven_day": map[string]any{"utilization": 100, "utilization_precise": 100, "resets_at": sevenReset},
			},
		},
	}
	b, _ := json.Marshal(ccRaw)
	if err := os.WriteFile(claudeJSONPath, b, 0o600); err != nil {
		t.Fatal(err)
	}

	// Write a slightly newer T3 cache (5m ago) that ALSO has a five_hour window.
	t3Checked := now.Add(-5 * time.Minute)
	t3Raw := map[string]any{
		"usageLimits": map[string]any{
			"checkedAt": t3Checked.UTC().Format(time.RFC3339Nano),
			"windows": []map[string]any{
				{"id": "five_hour", "kind": "session", "usedPercent": 42.5, "resetsAt": fiveReset},
				{"id": "seven_day", "kind": "weekly", "usedPercent": 100, "resetsAt": sevenReset},
			},
		},
	}
	tb, _ := json.Marshal(t3Raw)
	if err := os.WriteFile(t3CachePath, tb, 0o600); err != nil {
		t.Fatal(err)
	}

	var posted []map[string]any
	var failNext atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failNext.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == "/api/v1/usage/quota" && r.Method == "POST" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			posted = append(posted, body)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := &cli{
		dir: t.TempDir(),
		cfg: Config{Server: srv.URL, Token: "tok"},
	}

	// First attempt fails HTTP with minInterval=0 -> stamp must NOT record uploaded_sig, so retry succeeds.
	failNext.Store(true)
	if n := syncClaudeQuota(context.Background(), c, claudeDirPath, 0); n != 0 {
		t.Fatalf("failed HTTP returned %d, want 0", n)
	}
	// On hook-throttled failure (minInterval > 0), CheckedMS is stamped so repeated
	// hook invocations within minInterval do not hammer an unreachable server.
	cHook := &cli{dir: t.TempDir(), cfg: Config{Server: srv.URL, Token: "tok"}}
	if n := syncClaudeQuota(context.Background(), cHook, claudeDirPath, 5*time.Minute); n != 0 {
		t.Fatalf("failed hook HTTP returned %d, want 0", n)
	}
	failNext.Store(false)
	if n := syncClaudeQuota(context.Background(), cHook, claudeDirPath, 5*time.Minute); n != 0 {
		t.Fatalf("throttled hook within minInterval should skip, got %d", n)
	}
	now = now.Add(6 * time.Minute)
	if n := syncClaudeQuota(context.Background(), cHook, claudeDirPath, 5*time.Minute); n != 1 {
		t.Fatalf("hook after minInterval elapsed should retry failed upload, got %d", n)
	}
	now = now.Add(-6 * time.Minute)
	posted = nil

	if n := syncClaudeQuota(context.Background(), c, claudeDirPath, 0); n != 1 {
		t.Fatalf("first sync sent = %d, want 1", n)
	}
	if len(posted) != 1 {
		t.Fatalf("posted = %d, want 1", len(posted))
	}
	got := posted[0]
	if got["pool"] != core.QuotaPoolClaude || got["account"] != "acct-uuid-1" || got["session"] != "claude-cache" {
		t.Fatalf("post metadata = %+v", got)
	}
	if int64(got["at"].(float64)) != t3Checked.UnixMilli() {
		t.Fatalf("post at = %.0f, want %d (newer T3 cache timestamp)", got["at"].(float64), t3Checked.UnixMilli())
	}
	seven := got["seven_day"].(map[string]any)
	five := got["five_hour"].(map[string]any)
	if seven["percent"] != 100.0 || five["percent"] != 42.5 {
		t.Fatalf("windows = 7d:%+v 5h:%+v, want 100 and 42.5", seven, five)
	}

	// Unchanged cache is deduped even with minInterval == 0.
	if n := syncClaudeQuota(context.Background(), c, claudeDirPath, 0); n != 0 {
		t.Fatalf("duplicate sync sent = %d, want 0", n)
	}

	// Stale cache (> quota.Fresh) is ignored and never uploaded.
	now = now.Add(7 * time.Hour)
	if n := syncClaudeQuota(context.Background(), c, claudeDirPath, 0); n != 0 {
		t.Fatalf("stale cache sync sent = %d, want 0", n)
	}
}

func TestClaudeCachePathAndCrossProfileIsolation(t *testing.T) {
	now := time.Date(2026, 12, 25, 19, 45, 0, 0, time.UTC)
	origNow := claudeQuotaNow
	origT3 := t3ClaudeCachePathFunc
	claudeQuotaNow = func() time.Time { return now }
	t.Cleanup(func() {
		claudeQuotaNow = origNow
		t3ClaudeCachePathFunc = origT3
	})

	// T3CODE_HOME is respected by defaultT3ClaudeCachePath.
	t3Home := t.TempDir()
	t.Setenv("T3CODE_HOME", t3Home)
	if got, want := defaultT3ClaudeCachePath(), filepath.Join(t3Home, "caches", "claudeAgent.json"); got != want {
		t.Fatalf("defaultT3ClaudeCachePath = %q, want %q", got, want)
	}

	// CLAUDE_CONFIG_DIR ending in ".claude" resolves .claude.json inside it
	// (matching hook_snapshot.go), not in the parent directory.
	parent := t.TempDir()
	cfgDir := filepath.Join(parent, ".claude")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", cfgDir)
	if got, want := claudeConfigJSONPath(""), filepath.Join(cfgDir, ".claude.json"); got != want {
		t.Fatalf("claudeConfigJSONPath with CLAUDE_CONFIG_DIR=.../.claude = %q, want %q", got, want)
	}

	// claudeAccountUUID prefers oauthAccount over stale cachedUsageUtilization.
	if err := os.WriteFile(filepath.Join(cfgDir, ".claude.json"), []byte(`{
		"oauthAccount":{"accountUuid":"new-acct"},
		"cachedUsageUtilization":{"accountUuid":"old-acct","fetchedAtMs":1000,"utilization":{}}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := claudeAccountUUID(""); got != "new-acct" {
		t.Fatalf("claudeAccountUUID = %q, want new-acct (oauthAccount takes precedence)", got)
	}

	// Cross-profile isolation: when ~/.claude.json has no fresh sample (stale/nil)
	// and T3 cache has a fresh sample, do NOT mis-attribute Claude's oauthAccount UUID.
	t3Cache := filepath.Join(t3Home, "caches", "claudeAgent.json")
	if err := os.MkdirAll(filepath.Dir(t3Cache), 0o700); err != nil {
		t.Fatal(err)
	}
	t3Raw, _ := json.Marshal(map[string]any{
		"usageLimits": map[string]any{
			"checkedAt": now.Add(-5 * time.Minute).UTC().Format(time.RFC3339),
			"windows": []map[string]any{
				{"id": "seven_day", "kind": "weekly", "usedPercent": 88, "resetsAt": now.Add(24 * time.Hour).UTC().Format(time.RFC3339)},
			},
		},
	})
	if err := os.WriteFile(t3Cache, t3Raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t3ClaudeCachePathFunc = defaultT3ClaudeCachePath
	s := readLocalClaudeQuota("", now)
	if s == nil || s.SevenDay == nil || s.SevenDay.Percent != 88 {
		t.Fatalf("readLocalClaudeQuota = %+v, want 88%% seven_day from T3 cache", s)
	}
	if s.Account != "" {
		t.Fatalf("T3-only sample mis-attributed to Claude account %q, want empty", s.Account)
	}
}

func TestClaudeDriverCapturesRateLimitEvents(t *testing.T) {
	d, err := claudeDriver(agentJob{CLI: "claude", Model: "sonnet", Permission: "read"}, "hello", t.TempDir())
	if err != nil {
		t.Fatalf("claudeDriver: %v", err)
	}
	out := &logSink{}

	// Real CLI stream-json emits one window per rate_limit_event with 0..1 utilization.
	sevenLine := `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":1798304400,"rateLimitType":"seven_day","unifiedWindows":{"seven_day":{"utilization":0.74,"resetsAt":1798304400}}},"session_id":"sess-headless-1"}`
	fiveLine := `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1798236000,"rateLimitType":"five_hour"},"session_id":"sess-headless-1"}`

	d.line([]byte(sevenLine), out)
	d.line([]byte(fiveLine), out)

	if d.sessionID != "sess-headless-1" {
		t.Fatalf("sessionID = %q, want sess-headless-1", d.sessionID)
	}
	f5, f7 := d.quota()
	if f7 == nil || f7.Percent != 74.0 || f7.ResetsAt != 1798304400*1000 {
		t.Fatalf("seven_day = %+v, want 74.0 @ %d", f7, 1798304400*1000)
	}
	if f5 == nil || f5.Percent != 100.0 || f5.ResetsAt != 1798236000*1000 {
		t.Fatalf("five_hour = %+v, want 100.0 (rejected) @ %d", f5, 1798236000*1000)
	}
}

func TestStatuslineSkipsIdleRepeatsAndSendsAccount(t *testing.T) {
	cfgRoot := t.TempDir()
	claudeDirPath := filepath.Join(cfgRoot, ".claude")
	if err := os.MkdirAll(claudeDirPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDirPath, ".claude.json"), []byte(`{"oauthAccount":{"accountUuid":"acct-tui-42"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDirPath)

	var posts []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		posts = append(posts, body)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "wpt_x")
	t.Setenv("WAYPOINT_MACHINE", "box")

	stateDir := t.TempDir()
	c := &cli{dir: stateDir}
	var spawned int
	origSpawn := statuslineSpawn
	statuslineSpawn = func(payload []byte) {
		spawned++
		statusPost(c, payload)
	}
	t.Cleanup(func() {
		statuslineSpawn = origSpawn
		statuslineStdin = os.Stdin
	})

	ageStamp := func() {
		oldTime := time.Now().Add(-2 * time.Minute)
		_ = os.Chtimes(filepath.Join(stateDir, "statusline.stamp"), oldTime, oldTime)
	}

	payloadA := `{"session_id":"s-idle-a","model":{"id":"claude-opus-5-5"},"context_window":{"total_input_tokens":50000},"rate_limits":{"seven_day":{"used_percentage":10,"resets_at":1798304400}}}`
	payloadB := `{"session_id":"s-idle-b","model":{"id":"claude-opus-5-5"},"context_window":{"current_usage":{"input_tokens":1200,"cache_read_input_tokens":10000}},"rate_limits":{"seven_day":{"used_percentage":10,"resets_at":1798304400}}}`

	runStatusline(t, c, payloadA)
	if spawned != 1 || len(posts) != 1 {
		t.Fatalf("initial statusline post A: spawned=%d posts=%d, want 1, 1", spawned, len(posts))
	}
	if posts[0]["account"] != "acct-tui-42" {
		t.Fatalf("statusline account = %v, want acct-tui-42", posts[0]["account"])
	}

	// Second distinct session B (with current_usage instead of total_input_tokens) posts once.
	ageStamp()
	runStatusline(t, c, payloadB)
	if spawned != 2 || len(posts) != 2 {
		t.Fatalf("initial statusline post B: spawned=%d posts=%d, want 2, 2", spawned, len(posts))
	}

	// Both idle sessions alternating redraws past 1 minute must NOT ping-pong stale posts.
	ageStamp()
	runStatusline(t, c, payloadA)
	ageStamp()
	runStatusline(t, c, payloadB)
	if spawned != 2 {
		t.Fatalf("alternating idle TUI redraws ping-ponged: spawned=%d, want 2", spawned)
	}

	// Once a new turn completes in session A (total_input_tokens advances), statusline posts again even if seven_day is still 10%.
	ageStamp()
	payloadA2 := `{"session_id":"s-idle-a","model":{"id":"claude-opus-5-5"},"context_window":{"total_input_tokens":62000},"rate_limits":{"seven_day":{"used_percentage":10,"resets_at":1798304400}}}`
	runStatusline(t, c, payloadA2)
	if spawned != 3 || len(posts) != 3 {
		t.Fatalf("after new turn in A: spawned=%d posts=%d, want 3, 3", spawned, len(posts))
	}

	// Zero-token / post-/clear session suppresses identical idle redraws, yet still posts when rate_limits changes.
	ageStamp()
	payloadZero1 := `{"session_id":"s-zero","model":{"id":"claude-opus-5-5"},"rate_limits":{"seven_day":{"used_percentage":10,"resets_at":1798304400}}}`
	runStatusline(t, c, payloadZero1)
	if spawned != 4 {
		t.Fatalf("zero-token initial post: spawned=%d, want 4", spawned)
	}
	ageStamp()
	runStatusline(t, c, payloadZero1)
	if spawned != 4 {
		t.Fatalf("zero-token idle redraw re-posted: spawned=%d, want 4", spawned)
	}
	ageStamp()
	payloadZero2 := `{"session_id":"s-zero","model":{"id":"claude-opus-5-5"},"rate_limits":{"seven_day":{"used_percentage":15,"resets_at":1798304400}}}`
	runStatusline(t, c, payloadZero2)
	if spawned != 5 {
		t.Fatalf("zero-token quota change did not post: spawned=%d, want 5", spawned)
	}
}

func TestUsageHookSyncsT3ClaudeCacheOnAntigravityHook(t *testing.T) {
	now := time.Date(2026, 12, 25, 19, 45, 0, 0, time.UTC)
	origNow := claudeQuotaNow
	origT3 := t3ClaudeCachePathFunc
	origAgy := runAgyUsage
	claudeQuotaNow = func() time.Time { return now }
	runAgyUsage = func(context.Context) ([]byte, error) { return nil, nil }
	t.Cleanup(func() {
		claudeQuotaNow = origNow
		t3ClaudeCachePathFunc = origT3
		runAgyUsage = origAgy
	})

	t3Home := t.TempDir()
	t3Cache := filepath.Join(t3Home, "caches", "claudeAgent.json")
	if err := os.MkdirAll(filepath.Dir(t3Cache), 0o700); err != nil {
		t.Fatal(err)
	}
	t3Raw, _ := json.Marshal(map[string]any{
		"usageLimits": map[string]any{
			"checkedAt": now.Add(-5 * time.Minute).UTC().Format(time.RFC3339),
			"windows": []map[string]any{
				{"id": "seven_day", "kind": "weekly", "usedPercent": 100, "resetsAt": now.Add(24 * time.Hour).UTC().Format(time.RFC3339)},
			},
		},
	})
	if err := os.WriteFile(t3Cache, t3Raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t3ClaudeCachePathFunc = func() string { return t3Cache }

	var posted []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/usage/quota" && r.Method == "POST" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			posted = append(posted, body)
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := &cli{dir: t.TempDir(), cfg: Config{Server: srv.URL, Token: "tok"}}
	usageHook(c, strings.NewReader(`{"conversationId":"agy-conv-1"}`), t.TempDir())
	if len(posted) != 1 || posted[0]["pool"] != core.QuotaPoolClaude {
		t.Fatalf("Antigravity/T3 hook did not sync T3 Claude cache: posted=%+v", posted)
	}
}

func TestAutopilotTextSurfacesStaleQuotaReading(t *testing.T) {
	now := time.Date(2026, 12, 25, 19, 45, 0, 0, time.UTC)
	staleSampled := now.Add(-50 * time.Hour)
	freshSampled := now.Add(-5 * time.Minute)
	p10, p25, e87, e44, cap90 := 10.0, 25.0, 87.0, 44.0, 90.0

	var o apOverview
	o.Meter.MeasuredAt = now
	o.Meter.HourlyUSD = 12.50
	o.Meter.ActivePool = core.QuotaPoolClaude
	o.Meter.WeekPercent = &p10
	o.Meter.WeekEven = &e87
	o.Meter.WeekCap = &cap90
	o.Meter.QuotaSampled = &staleSampled
	o.Meter.QuotaStale = true
	o.Meter.Pools = []struct {
		Pool         string     `json:"pool"`
		Label        string     `json:"label"`
		Active       bool       `json:"active"`
		WeekPercent  *float64   `json:"week_percent"`
		WeekEven     *float64   `json:"week_even"`
		WeekCap      *float64   `json:"week_cap"`
		FiveHour     *float64   `json:"five_hour_percent"`
		QuotaSampled *time.Time `json:"quota_sampled_at"`
		FiveSampled  *time.Time `json:"five_hour_sampled_at"`
		QuotaStale   bool       `json:"quota_stale"`
	}{
		{
			Pool: core.QuotaPoolClaude, Label: "Claude Code", Active: true,
			WeekPercent: &p10, WeekEven: &e87, WeekCap: &cap90,
			QuotaSampled: &staleSampled, QuotaStale: true,
		},
		{
			Pool: core.QuotaPoolAntigravityGemini, Label: "Antigravity · Gemini",
			WeekPercent: &p25, WeekEven: &e44, WeekCap: &cap90,
			QuotaSampled: &freshSampled, QuotaStale: false,
		},
	}

	got := autopilotText(&o)
	if !strings.Contains(got, "week 10% (stale 2d 2h; even pace 87%, pauses at 90%)") {
		t.Fatalf("top line missing explicit staleness:\n%s", got)
	}
	if !strings.Contains(got, "* Claude Code: week 10% (stale 2d 2h; even 87%, cap 90%)") {
		t.Fatalf("Claude pool line missing explicit staleness:\n%s", got)
	}
	if !strings.Contains(got, "  Antigravity · Gemini: week 25% (even 44%, cap 90%)") {
		t.Fatalf("fresh Gemini pool line should not be marked stale:\n%s", got)
	}
}
