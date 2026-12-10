package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestParseAgyUsageQuota(t *testing.T) {
	raw := []byte(`{
		"status": "SUCCESS",
		"command": {
			"name": "usage",
			"data": {
				"groups": [
					{
						"name": "Gemini Models",
						"buckets": [
							{"id": "gemini-weekly", "window": "weekly", "remaining_fraction": 0.57176, "reset_time": "2026-12-12T22:10:56Z"},
							{"id": "gemini-5h", "window": "5h", "remaining_fraction": 0.54122, "reset_time": "2026-12-08T13:17:18Z"}
						]
					},
					{
						"name": "Claude and GPT models",
						"buckets": [
							{"id": "3p-weekly", "window": "weekly", "remaining_fraction": 1, "reset_time": "1970-01-01T00:00:00Z"},
							{"id": "3p-5h", "window": "5h", "remaining_fraction": 1, "reset_time": "1970-01-01T00:00:00Z"}
						]
					}
				]
			}
		}
	}`)
	pools, err := parseAgyUsageQuota(raw)
	if err != nil {
		t.Fatalf("parseAgyUsageQuota: %v", err)
	}
	if len(pools) != 1 {
		t.Fatalf("pools = %d, want 1 (epoch-0 3p bucket skipped)", len(pools))
	}
	p := pools[0]
	if p.Pool != core.QuotaPoolAntigravityGemini {
		t.Fatalf("pool = %q, want %q", p.Pool, core.QuotaPoolAntigravityGemini)
	}
	if p.SevenDay == nil || p.SevenDay.Percent != 42.8 {
		t.Fatalf("seven_day = %+v, want percent 42.8", p.SevenDay)
	}
	wantWeekReset, _ := time.Parse(time.RFC3339, "2026-12-12T22:10:56Z")
	if p.SevenDay.ResetsAt != wantWeekReset.UnixMilli() {
		t.Fatalf("seven_day resets_at = %d, want %d", p.SevenDay.ResetsAt, wantWeekReset.UnixMilli())
	}
	if p.FiveHour == nil || p.FiveHour.Percent != 45.9 {
		t.Fatalf("five_hour = %+v, want percent 45.9", p.FiveHour)
	}
}

func TestSyncAntigravityQuotaAndThrottle(t *testing.T) {
	var posted []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/usage/quota" && r.Method == "POST" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			posted = append(posted, body)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	origRun := runAgyUsage
	calls := 0
	runAgyUsage = func(context.Context) ([]byte, error) {
		calls++
		return []byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.6,"reset_time":"2026-12-12T22:00:00Z"},{"id":"gemini-5h","window":"5h","remaining_fraction":0.7,"reset_time":"2026-12-08T17:00:00Z"}]}]}}}`), nil
	}
	defer func() { runAgyUsage = origRun }()

	c := &cli{
		dir: t.TempDir(),
		cfg: Config{Server: srv.URL, Token: "tok"},
	}
	if n := syncAntigravityQuota(context.Background(), c, 5*time.Minute); n != 1 {
		t.Fatalf("first sync sent = %d, want 1", n)
	}
	if len(posted) != 1 || posted[0]["pool"] != core.QuotaPoolAntigravityGemini {
		t.Fatalf("posted = %+v, want 1 post for %s", posted, core.QuotaPoolAntigravityGemini)
	}
	// Second call within minInterval is throttled and doesn't invoke agy again.
	if n := syncAntigravityQuota(context.Background(), c, 5*time.Minute); n != 0 {
		t.Fatalf("throttled sync sent = %d, want 0", n)
	}
	if calls != 1 {
		t.Fatalf("runAgyUsage calls = %d, want 1", calls)
	}
}

// An Antigravity hook whose transcript path isn't a .jsonl file (or is
// missing) still refreshes the quota pools.
func TestUsageHookSyncsAntigravityQuotaWithoutJSONL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	origRun := runAgyUsage
	defer func() { runAgyUsage = origRun }()
	for _, in := range []string{
		`{"conversationId":"abc"}`,
		`{"conversationId":"abc","transcriptPath":"/tmp/abc/transcript.txt"}`,
	} {
		calls := 0
		runAgyUsage = func(context.Context) ([]byte, error) {
			calls++
			return []byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[]}}}`), nil
		}
		c := &cli{dir: t.TempDir(), cfg: Config{Server: srv.URL, Token: "tok"}}
		usageHook(c, strings.NewReader(in), t.TempDir())
		if calls != 1 {
			t.Errorf("hook %s: runAgyUsage calls = %d, want 1", in, calls)
		}
	}
}
