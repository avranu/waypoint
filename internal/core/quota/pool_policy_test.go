package quota

import (
	"testing"
	"time"
)

func TestSelectAvailablePool(t *testing.T) {
	now := time.Date(2026, 12, 29, 13, 0, 0, 0, time.UTC)
	primary := PoolCandidate{CLI: "claude", Model: "sonnet", Pool: "claude", Family: "claude"}
	opencode := PoolCandidate{CLI: "opencode", Model: "openllms/code", Pool: "opencode", Family: ""}
	ag3p := PoolCandidate{CLI: "antigravity", Model: "claude-sonnet-5-5-high", Pool: "antigravity:3p", Family: "claude"}
	agGem := PoolCandidate{CLI: "antigravity", Model: "gemini-4-neon-high", Pool: "antigravity:gemini", Family: "gemini"}

	t.Run("pace-held primary with unavailable opencode fails over to healthy antigravity", func(t *testing.T) {
		avail := map[string]PoolAvailability{
			"claude":             {Pool: "claude", State: PoolPaceHeld, HoldKind: "week_pace", Reason: "claude week +16", Until: now.Add(4 * time.Hour), RunnerReady: true},
			"opencode":           {Pool: "opencode", State: PoolExhausted, HoldKind: "fleet_no_bar", Reason: "openllms 503", Until: now.Add(5 * time.Minute), RunnerReady: true},
			"antigravity:3p":     {Pool: "antigravity:3p", State: PoolAvailable, RunnerReady: true},
			"antigravity:gemini": {Pool: "antigravity:gemini", State: PoolAvailable, RunnerReady: true},
		}
		got := SelectAvailablePool(now, primary, []PoolCandidate{opencode, ag3p, agGem}, avail, FallbackOptions{})
		if got.Chosen == nil || !got.FellBack || got.Chosen.Pool != "antigravity:3p" {
			t.Fatalf("got %+v, want failover to antigravity:3p", got)
		}
	})

	t.Run("respects cross-family exclusion during failover", func(t *testing.T) {
		avail := map[string]PoolAvailability{
			"claude":             {Pool: "claude", State: PoolPaceHeld, Reason: "claude week +16", Until: now.Add(4 * time.Hour), RunnerReady: true},
			"antigravity:3p":     {Pool: "antigravity:3p", State: PoolAvailable, RunnerReady: true},
			"antigravity:gemini": {Pool: "antigravity:gemini", State: PoolAvailable, RunnerReady: true},
		}
		got := SelectAvailablePool(now, primary, []PoolCandidate{ag3p, agGem}, avail, FallbackOptions{ExcludeFamilies: []string{"claude"}})
		if got.Chosen == nil || !got.FellBack || got.Chosen.Pool != "antigravity:gemini" {
			t.Fatalf("got %+v, want cross-family failover to antigravity:gemini", got)
		}
	})

	t.Run("returns earliest lift when all pools blocked", func(t *testing.T) {
		avail := map[string]PoolAvailability{
			"claude":             {Pool: "claude", State: PoolPaceHeld, Reason: "claude 4h", Until: now.Add(4 * time.Hour), RunnerReady: true},
			"antigravity:3p":     {Pool: "antigravity:3p", State: PoolPaceHeld, Reason: "3p 1h", Until: now.Add(1 * time.Hour), RunnerReady: true},
			"antigravity:gemini": {Pool: "antigravity:gemini", State: PoolExhausted, Reason: "gemini 2h", Until: now.Add(2 * time.Hour), RunnerReady: true},
		}
		got := SelectAvailablePool(now, primary, []PoolCandidate{ag3p, agGem}, avail, FallbackOptions{})
		if !got.AllBlocked || got.Chosen != nil || !got.WaitUntil.Equal(now.Add(1*time.Hour)) || got.WaitReason != "3p 1h" {
			t.Fatalf("got %+v, want AllBlocked with earliest lift 3p 1h", got)
		}
	})
}
