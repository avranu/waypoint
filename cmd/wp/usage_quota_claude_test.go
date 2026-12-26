package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

	// Stale cache (> quota.Fresh) is ignored and never uploaded even on a fresh
	// cli without a prior dedupe stamp.
	now = now.Add(7 * time.Hour)
	if n := syncClaudeQuota(context.Background(), &cli{dir: t.TempDir(), cfg: Config{Server: srv.URL, Token: "tok"}}, claudeDirPath, 0); n != 0 {
		t.Fatalf("stale cache sync sent = %d, want 0", n)
	}
}

func TestSyncClaudeQuotaPreservesSecondaryWindowTimestamp(t *testing.T) {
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

	sevenReset := now.Add(24 * time.Hour).UTC().Format(time.RFC3339)
	fiveReset := now.Add(3 * time.Hour).UTC().Format(time.RFC3339)

	// Older secondary T3 cache (3h ago) carries five_hour + seven_day.
	t3Checked := now.Add(-3 * time.Hour)
	t3Raw, _ := json.Marshal(map[string]any{
		"usageLimits": map[string]any{
			"checkedAt": t3Checked.UTC().Format(time.RFC3339Nano),
			"windows": []map[string]any{
				{"id": "five_hour", "kind": "session", "usedPercent": 35, "resetsAt": fiveReset},
				{"id": "seven_day", "kind": "weekly", "usedPercent": 80, "resetsAt": sevenReset},
			},
		},
	})
	if err := os.WriteFile(t3CachePath, t3Raw, 0o600); err != nil {
		t.Fatal(err)
	}

	// Newer primary Claude Code cache (5m ago) carries only seven_day (five_hour resets_at null).
	ccFetched := now.Add(-5 * time.Minute)
	writeCC := func(fetched time.Time, sevenPct float64) {
		ccRaw, _ := json.Marshal(map[string]any{
			"oauthAccount": map[string]any{"accountUuid": "acct-uuid-1"},
			"cachedUsageUtilization": map[string]any{
				"fetchedAtMs": fetched.UnixMilli(),
				"accountUuid": "acct-uuid-1",
				"utilization": map[string]any{
					"five_hour": map[string]any{"utilization": 0, "resets_at": nil},
					"seven_day": map[string]any{"utilization": sevenPct, "resets_at": sevenReset},
				},
			},
		})
		if err := os.WriteFile(claudeJSONPath, ccRaw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeCC(ccFetched, 85)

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
	if n := syncClaudeQuota(context.Background(), c, claudeDirPath, 0); n != 2 {
		t.Fatalf("merged split-timestamp sync sent = %d, want 2", n)
	}
	if len(posted) != 2 {
		t.Fatalf("posted = %d, want 2: %+v", len(posted), posted)
	}
	var fiveAt, sevenAt int64
	for _, body := range posted {
		at := int64(body["at"].(float64))
		if _, ok := body["five_hour"]; ok {
			if _, alsoSeven := body["seven_day"]; alsoSeven {
				t.Fatalf("five_hour and seven_day with distinct timestamps must not share a POST: %+v", body)
			}
			fiveAt = at
		}
		if _, ok := body["seven_day"]; ok {
			sevenAt = at
		}
	}
	if fiveAt != t3Checked.UnixMilli() {
		t.Fatalf("merged five_hour at = %d, want %d (older secondary fetch time)", fiveAt, t3Checked.UnixMilli())
	}
	if sevenAt != ccFetched.UnixMilli() {
		t.Fatalf("primary seven_day at = %d, want %d (primary fetch time)", sevenAt, ccFetched.UnixMilli())
	}

	// A later primary refresh must still preserve the older secondary five_hour timestamp.
	posted = nil
	now = now.Add(30 * time.Minute)
	ccFetched2 := now.Add(-1 * time.Minute)
	writeCC(ccFetched2, 90)
	if n := syncClaudeQuota(context.Background(), c, claudeDirPath, 0); n != 2 {
		t.Fatalf("refreshed primary sync sent = %d, want 2", n)
	}
	for _, body := range posted {
		if _, ok := body["five_hour"]; ok {
			if got := int64(body["at"].(float64)); got != t3Checked.UnixMilli() {
				t.Fatalf("five_hour re-stamped on primary refresh: got %d, want %d", got, t3Checked.UnixMilli())
			}
		}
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

	// Default ~/.claude resolves ~/.claude.json even when ~/.claude/.claude.json also exists.
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	if err := os.MkdirAll(filepath.Join(homeDir, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".claude", ".claude.json"), []byte(`{"oauthAccount":{"accountUuid":"stale-inside"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".claude.json"), []byte(`{"oauthAccount":{"accountUuid":"real-home"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, want := claudeConfigJSONPath(""), filepath.Join(homeDir, ".claude.json"); got != want {
		t.Fatalf("claudeConfigJSONPath(\"\") with both files = %q, want %q", got, want)
	}
	if got := claudeAccountUUID(""); got != "real-home" {
		t.Fatalf("claudeAccountUUID(\"\") = %q, want real-home", got)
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
	obs1 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	obs2 := obs1.Add(4 * time.Hour)
	curNow := obs1
	origNow := claudeQuotaNow
	claudeQuotaNow = func() time.Time { return curNow }
	t.Cleanup(func() { claudeQuotaNow = origNow })

	d, err := claudeDriver(agentJob{CLI: "claude", Model: "sonnet", Permission: "read"}, "hello", t.TempDir())
	if err != nil {
		t.Fatalf("claudeDriver: %v", err)
	}
	out := &logSink{}

	// Real CLI stream-json emits one window per rate_limit_event with 0..1 utilization.
	sevenReset := obs1.Add(24 * time.Hour).Unix()
	fiveReset := obs1.Add(2 * time.Hour).Unix() // expires before obs2 (+4h)
	sevenLine := `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":` + jsonInt(sevenReset) + `,"rateLimitType":"seven_day","unifiedWindows":{"seven_day":{"utilization":0.74,"resetsAt":` + jsonInt(sevenReset) + `}}},"session_id":"sess-headless-1"}`
	fiveLine := `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":` + jsonInt(fiveReset) + `,"rateLimitType":"five_hour"},"session_id":"sess-headless-1"}`

	d.line([]byte(sevenLine), out)
	d.line([]byte(fiveLine), out)

	if d.sessionID != "sess-headless-1" {
		t.Fatalf("sessionID = %q, want sess-headless-1", d.sessionID)
	}
	rq := d.quota()
	if rq.SevenDay == nil || rq.SevenDay.Percent != 74.0 || rq.SevenDay.ResetsAt != sevenReset*1000 || rq.SevenDayAt != obs1.UnixMilli() {
		t.Fatalf("seven_day = %+v (at=%d), want 74.0 @ %d (at=%d)", rq.SevenDay, rq.SevenDayAt, sevenReset*1000, obs1.UnixMilli())
	}
	if rq.FiveHour == nil || rq.FiveHour.Percent != 100.0 || rq.FiveHour.ResetsAt != fiveReset*1000 || rq.FiveHourAt != obs1.UnixMilli() {
		t.Fatalf("five_hour = %+v (at=%d), want 100.0 @ %d (at=%d)", rq.FiveHour, rq.FiveHourAt, fiveReset*1000, obs1.UnixMilli())
	}

	// Simulate a long job finishing 4 hours later: postClaudeRunnerQuota must
	// preserve obs1 as "at" and drop the expired five_hour window.
	curNow = obs2
	var posted []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		posted = append(posted, body)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := &cli{dir: t.TempDir(), cfg: Config{Server: srv.URL, Token: "tok"}}
	postClaudeRunnerQuota(context.Background(), c, t.TempDir(), d.sessionID, "claude-sonnet-5-6", rq)
	if len(posted) != 1 {
		t.Fatalf("posted = %d, want 1", len(posted))
	}
	if got := int64(posted[0]["at"].(float64)); got != obs1.UnixMilli() {
		t.Fatalf("posted at = %d, want %d (observation time, not job exit time)", got, obs1.UnixMilli())
	}
	if _, hasFive := posted[0]["five_hour"]; hasFive {
		t.Fatalf("expired five_hour window should have been dropped at job exit: %+v", posted[0])
	}
	if _, hasSeven := posted[0]["seven_day"]; !hasSeven {
		t.Fatalf("active seven_day window missing: %+v", posted[0])
	}

	// Simulate a job exceeding quota.Fresh (7h after obs1): postClaudeRunnerQuota
	// must drop the stale observation instead of sending it to the server.
	posted = nil
	curNow = obs1.Add(7 * time.Hour)
	postClaudeRunnerQuota(context.Background(), c, t.TempDir(), d.sessionID, "claude-sonnet-5-6", rq)
	if len(posted) != 0 {
		t.Fatalf("stale runner quota (> quota.Fresh) should be dropped, got %d posts", len(posted))
	}
}

func jsonInt(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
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

	// Idle Session A redrawing after stamp expiry must NOT refresh the shared
	// statusline.stamp and throttle active Session B immediately afterward.
	ageStamp()
	runStatusline(t, c, payloadA)
	payloadB2 := `{"session_id":"s-idle-b","model":{"id":"claude-opus-5-5"},"context_window":{"current_usage":{"input_tokens":5000,"cache_read_input_tokens":20000}},"rate_limits":{"seven_day":{"used_percentage":100,"resets_at":1798304400}}}`
	runStatusline(t, c, payloadB2)
	if spawned != 3 || len(posts) != 3 {
		t.Fatalf("idle Session A throttled active Session B: spawned=%d posts=%d, want 3, 3", spawned, len(posts))
	}

	// Once a new turn completes in session A (total_input_tokens advances), statusline posts again even if seven_day is still 10%.
	ageStamp()
	payloadA2 := `{"session_id":"s-idle-a","model":{"id":"claude-opus-5-5"},"context_window":{"total_input_tokens":62000},"rate_limits":{"seven_day":{"used_percentage":10,"resets_at":1798304400}}}`
	runStatusline(t, c, payloadA2)
	if spawned != 4 || len(posts) != 4 {
		t.Fatalf("after new turn in A: spawned=%d posts=%d, want 4, 4", spawned, len(posts))
	}

	// Zero-token / post-/clear session suppresses identical idle redraws, yet still posts when rate_limits changes.
	ageStamp()
	payloadZero1 := `{"session_id":"s-zero","model":{"id":"claude-opus-5-5"},"rate_limits":{"seven_day":{"used_percentage":10,"resets_at":1798304400}}}`
	runStatusline(t, c, payloadZero1)
	if spawned != 5 {
		t.Fatalf("zero-token initial post: spawned=%d, want 5", spawned)
	}
	ageStamp()
	runStatusline(t, c, payloadZero1)
	if spawned != 5 {
		t.Fatalf("zero-token idle redraw re-posted: spawned=%d, want 5", spawned)
	}
	ageStamp()
	payloadZero2 := `{"session_id":"s-zero","model":{"id":"claude-opus-5-5"},"rate_limits":{"seven_day":{"used_percentage":15,"resets_at":1798304400}}}`
	runStatusline(t, c, payloadZero2)
	if spawned != 6 {
		t.Fatalf("zero-token quota change did not post: spawned=%d, want 6", spawned)
	}

	// Switching signed-in OAuth account with identical tokens and rate_limits must post under the new account.
	if err := os.WriteFile(filepath.Join(claudeDirPath, ".claude.json"), []byte(`{"oauthAccount":{"accountUuid":"acct-tui-99"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ageStamp()
	runStatusline(t, c, payloadZero2)
	if spawned != 7 || len(posts) != 7 {
		t.Fatalf("account switch with identical payload was skipped: spawned=%d posts=%d, want 7, 7", spawned, len(posts))
	}
	if got := posts[len(posts)-1]["account"]; got != "acct-tui-99" {
		t.Fatalf("post after account switch attributed to %v, want acct-tui-99", got)
	}

	// Concurrent detached posts for distinct sessions must not lose entries.
	concDir := t.TempDir()
	var wg sync.WaitGroup
	for _, sess := range []string{"conc-1", "conc-2", "conc-3", "conc-4"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			recordStatusPostedSig(concDir, statusPostedSig{Session: id, SevenPct: 10, SevenReset: 1798304400000})
		}(sess)
	}
	wg.Wait()
	for _, sess := range []string{"conc-1", "conc-2", "conc-3", "conc-4"} {
		if got, ok := readStatusPostedSig(concDir, sess); !ok || got.Session != sess {
			t.Fatalf("concurrent recordStatusPostedSig lost entry for %q: ok=%v got=%+v", sess, ok, got)
		}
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
