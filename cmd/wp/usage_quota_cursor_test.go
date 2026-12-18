package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestCursorUsageParseQuota(t *testing.T) {
	t.Run("planUsage with autoPercentUsed and RFC3339 billingCycleEnd", func(t *testing.T) {
		raw := []byte(`{
			"billingCycleStart": "2026-11-22T16:25:00Z",
			"billingCycleEnd": "2026-12-22T16:25:00Z",
			"planUsage": {
				"autoPercentUsed": 30.85,
				"apiPercentUsed": 100.0,
				"totalPercentUsed": 37.2
			}
		}`)
		s, err := parseCursorUsageQuota(raw)
		if err != nil {
			t.Fatalf("parseCursorUsageQuota: %v", err)
		}
		if s == nil || s.Monthly == nil {
			t.Fatalf("got nil sample/monthly")
		}
		if s.Pool != core.QuotaPoolCursor {
			t.Fatalf("pool = %q, want %q", s.Pool, core.QuotaPoolCursor)
		}
		if s.Monthly.Percent != 30.9 {
			t.Fatalf("percent = %v, want 30.9 (autoPercentUsed rounded)", s.Monthly.Percent)
		}
		wantReset, _ := time.Parse(time.RFC3339, "2026-12-22T16:25:00Z")
		if s.Monthly.ResetsAt != wantReset.UnixMilli() {
			t.Fatalf("resets_at = %d, want %d", s.Monthly.ResetsAt, wantReset.UnixMilli())
		}
	})

	t.Run("zero autoPercentUsed is preserved and not overridden by totalPercentUsed", func(t *testing.T) {
		raw := []byte(`{
			"billing_cycle_end": 1797956700,
			"plan_usage": {
				"auto_percent_used": 0,
				"total_percent_used": 45
			}
		}`)
		s, err := parseCursorUsageQuota(raw)
		if err != nil || s == nil || s.Monthly == nil {
			t.Fatalf("parseCursorUsageQuota: s=%+v err=%v", s, err)
		}
		if s.Monthly.Percent != 0 {
			t.Fatalf("percent = %v, want 0", s.Monthly.Percent)
		}
		if s.Monthly.ResetsAt != 1797956700*1000 {
			t.Fatalf("resets_at = %d, want %d", s.Monthly.ResetsAt, 1797956700*1000)
		}
	})

	t.Run("remaining_fraction and epoch ms", func(t *testing.T) {
		resetMS := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC).UnixMilli()
		raw := []byte(`{"usage":{"remaining_fraction":0.375,"resets_at":1797897600000}}`)
		s, err := parseCursorUsageQuota(raw)
		if err != nil || s == nil || s.Monthly == nil {
			t.Fatalf("parseCursorUsageQuota: s=%+v err=%v", s, err)
		}
		if s.Monthly.Percent != 62.5 || s.Monthly.ResetsAt != resetMS {
			t.Fatalf("got %+v, want percent=62.5 resets_at=%d", s.Monthly, resetMS)
		}
	})

	t.Run("about json without usage fields returns nil without error", func(t *testing.T) {
		raw := []byte(`{
			"cliVersion": "2026.12.15-99da7c2",
			"model": "Grok 4.7 256K High",
			"subscriptionTier": "Pro"
		}`)
		s, err := parseCursorUsageQuota(raw)
		if err != nil || s != nil {
			t.Fatalf("got s=%+v err=%v, want nil, nil", s, err)
		}
	})

	t.Run("epoch-0 reset is skipped", func(t *testing.T) {
		raw := []byte(`{"autoPercentUsed": 25, "resetsAt": "1970-01-01T00:00:00Z"}`)
		s, err := parseCursorUsageQuota(raw)
		if err != nil || s != nil {
			t.Fatalf("got s=%+v err=%v, want nil, nil", s, err)
		}
	})

	t.Run("invalid json returns error", func(t *testing.T) {
		if _, err := parseCursorUsageQuota([]byte(`{bad json`)); err == nil {
			t.Fatalf("expected error for invalid JSON")
		}
	})
}

func TestCursorUsageHelpSubcommand(t *testing.T) {
	noUsage := []byte(`Usage: agent [options] [command] [prompt...]

Commands:
  status|whoami [options]      View authentication status
  about [options]              Display version, system, and account information
  help [command]               Display help for command
`)
	if cursorHelpHasUsageSubcommand(noUsage) {
		t.Fatalf("should be false when usage subcommand is absent")
	}

	withUsage := []byte(`Usage: agent [options] [command] [prompt...]

Commands:
  status|whoami [options]      View authentication status
  usage [options]              Show current billing period usage
  about [options]              Display version, system, and account information
`)
	if !cursorHelpHasUsageSubcommand(withUsage) {
		t.Fatalf("should be true when usage subcommand is listed")
	}
}

func TestCursorUsageSyncAndThrottle(t *testing.T) {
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

	origRun := runCursorUsage
	calls := 0
	runCursorUsage = func(context.Context) ([]byte, error) {
		calls++
		return []byte(`{"billingCycleEnd":"2026-12-22T16:25:00Z","planUsage":{"autoPercentUsed":42.4}}`), nil
	}
	defer func() { runCursorUsage = origRun }()

	c := &cli{
		dir: t.TempDir(),
		cfg: Config{Server: srv.URL, Token: "tok"},
	}
	if n := syncCursorQuota(context.Background(), c, 5*time.Minute); n != 1 {
		t.Fatalf("first sync sent = %d, want 1", n)
	}
	if len(posted) != 1 || posted[0]["pool"] != core.QuotaPoolCursor {
		t.Fatalf("posted = %+v, want 1 post for %s", posted, core.QuotaPoolCursor)
	}
	monthly, _ := posted[0]["monthly"].(map[string]any)
	if monthly == nil || monthly["percent"] != 42.4 {
		t.Fatalf("monthly payload = %+v, want percent 42.4", monthly)
	}

	// Second call within minInterval is throttled and does not re-run probe.
	if n := syncCursorQuota(context.Background(), c, 5*time.Minute); n != 0 {
		t.Fatalf("throttled sync sent = %d, want 0", n)
	}
	if calls != 1 {
		t.Fatalf("runCursorUsage calls = %d, want 1", calls)
	}
}

func TestCursorUsageHandlesMissingBinaryAndMetadataOnly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected HTTP request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	origRun := runCursorUsage
	defer func() { runCursorUsage = origRun }()

	c := &cli{dir: t.TempDir(), cfg: Config{Server: srv.URL, Token: "tok"}}

	runCursorUsage = func(context.Context) ([]byte, error) {
		return nil, errors.New("executable file not found")
	}
	if n := syncCursorQuota(context.Background(), c, 0); n != 0 {
		t.Fatalf("missing binary sent = %d, want 0", n)
	}

	runCursorUsage = func(context.Context) ([]byte, error) {
		return []byte(`{"cliVersion":"2026.12.15-99da7c2","subscriptionTier":"Pro"}`), nil
	}
	if n := syncCursorQuota(context.Background(), c, 0); n != 0 {
		t.Fatalf("metadata-only about output sent = %d, want 0", n)
	}
}
