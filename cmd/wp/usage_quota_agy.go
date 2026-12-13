package main

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

const (
	agyQuotaTimeout   = 15 * time.Second
	agyQuotaHookEvery = 5 * time.Minute
)

// runAgyUsage invokes `agy usage --json`; swapped in tests.
var runAgyUsage = func(ctx context.Context) ([]byte, error) {
	bin, err := exec.LookPath(cliBinaries["antigravity"])
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, agyQuotaTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "usage", "--json") // #nosec G204 -- fixed status command of agy
	cmd.Env = jobEnv(os.Environ(), nil, false)
	return cmd.Output()
}

type agyUsagePayload struct {
	Status  string `json:"status"`
	Command struct {
		Name string `json:"name"`
		Data struct {
			Groups []struct {
				Name    string `json:"name"`
				Buckets []struct {
					ID                string  `json:"id"`
					Window            string  `json:"window"`
					RemainingFraction float64 `json:"remaining_fraction"`
					ResetTime         string  `json:"reset_time"`
				} `json:"buckets"`
			} `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

// agyQuotaPool is one parsed Antigravity quota pool ready to POST to /api/v1/usage/quota.
type agyQuotaPool struct {
	Pool     string
	FiveHour *core.QuotaWindow
	SevenDay *core.QuotaWindow
}

// parseAgyUsageQuota extracts per-pool quota windows from `agy usage --json`.
// Buckets with an epoch-0 reset_time (1970-01-01T00:00:00Z, unused window) are skipped.
func parseAgyUsageQuota(raw []byte) ([]agyQuotaPool, error) {
	var p agyUsagePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	byPool := map[string]*agyQuotaPool{}
	var order []string
	for _, g := range p.Command.Data.Groups {
		for _, b := range g.Buckets {
			pool := agyBucketPool(b.ID, g.Name)
			if pool == "" {
				continue
			}
			t, err := time.Parse(time.RFC3339, strings.TrimSpace(b.ResetTime))
			if err != nil || t.Unix() <= 0 {
				continue
			}
			used := math.Round(min(100, max(0, (1-b.RemainingFraction)*100))*10) / 10
			win := &core.QuotaWindow{Percent: used, ResetsAt: t.UnixMilli()}
			entry := byPool[pool]
			if entry == nil {
				entry = &agyQuotaPool{Pool: pool}
				byPool[pool] = entry
				order = append(order, pool)
			}
			switch strings.ToLower(strings.TrimSpace(b.Window)) {
			case "weekly", "seven_day", "7d":
				entry.SevenDay = win
			case "5h", "five_hour":
				entry.FiveHour = win
			}
		}
	}
	out := make([]agyQuotaPool, 0, len(order))
	for _, k := range order {
		e := byPool[k]
		if e.FiveHour != nil || e.SevenDay != nil {
			out = append(out, *e)
		}
	}
	return out, nil
}

func agyBucketPool(id, groupName string) string {
	lowID := strings.ToLower(strings.TrimSpace(id))
	lowGroup := strings.ToLower(strings.TrimSpace(groupName))
	switch {
	case strings.HasPrefix(lowID, "gemini-") || strings.Contains(lowGroup, "gemini"):
		return core.QuotaPoolAntigravityGemini
	case strings.HasPrefix(lowID, "3p-") || strings.Contains(lowGroup, "claude") || strings.Contains(lowGroup, "gpt"):
		return core.QuotaPoolAntigravity3P
	}
	return ""
}

// syncAntigravityQuota reads `agy usage --json` and uploads each active pool's
// quota windows to Waypoint. If minInterval > 0, skips when a stamp file in
// c.dir is newer than minInterval. Best effort: never fails the caller.
func syncAntigravityQuota(ctx context.Context, c *cli, minInterval time.Duration) int {
	if c == nil || c.server() == "" || c.token() == "" {
		return 0
	}
	if minInterval > 0 && c.dir != "" {
		stamp := filepath.Join(c.dir, "agy-quota.stamp")
		if fi, err := os.Stat(stamp); err == nil && time.Since(fi.ModTime()) < minInterval {
			return 0
		}
		if err := os.MkdirAll(c.dir, 0o700); err == nil {
			_ = os.WriteFile(stamp, []byte(strconv.FormatInt(time.Now().UnixMilli(), 10)), 0o600)
		}
	}
	raw, err := runAgyUsage(ctx)
	if err != nil || len(raw) == 0 {
		return 0
	}
	pools, err := parseAgyUsageQuota(raw)
	if err != nil || len(pools) == 0 {
		return 0
	}
	sent := 0
	machine := machineName()
	for _, p := range pools {
		body := map[string]any{
			"machine": machine,
			"pool":    p.Pool,
			"session": "agy-usage",
		}
		if p.FiveHour != nil {
			body["five_hour"] = p.FiveHour
		}
		if p.SevenDay != nil {
			body["seven_day"] = p.SevenDay
		}
		if err := c.callInto(ctx, "POST", "/api/v1/usage/quota", body, nil); err == nil {
			sent++
		}
	}
	return sent
}
