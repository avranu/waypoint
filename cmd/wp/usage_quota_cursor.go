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
	cursorQuotaTimeout   = 15 * time.Second
	cursorQuotaHookEvery = 5 * time.Minute
)

// runCursorUsage probes the local `cursor-agent` CLI headlessly for plan usage
// without starting a model turn or touching credentials directly (WP-2572,
// OPEN-726). Swapped in tests.
var runCursorUsage = func(ctx context.Context) ([]byte, error) {
	bin, err := exec.LookPath(cliBinaries["cursor"])
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, cursorQuotaTimeout)
	defer cancel()
	env := jobEnv(os.Environ(), nil, false)

	// Check `--help` first so we never pass an unknown subcommand that a CLI
	// version might interpret as a prompt (OPEN-726).
	helpCmd := exec.CommandContext(ctx, bin, "--help") // #nosec G204 -- fixed help probe of cursor-agent
	helpCmd.Env = env
	if helpOut, err := helpCmd.Output(); err == nil && cursorHelpHasUsageSubcommand(helpOut) {
		for _, args := range [][]string{{"usage", "--format", "json"}, {"usage", "--json"}} {
			cmd := exec.CommandContext(ctx, bin, args...) // #nosec G204 -- fixed usage command of cursor-agent
			cmd.Env = env
			// Only a report this probe can read ends the search: a CLI that
			// ignores the flag and prints text (or JSON with no usage in it)
			// must not stop the next form or the `about` fallback from running.
			if out, err := cmd.Output(); err == nil && cursorOutputHasQuota(out) {
				return out, nil
			}
		}
	}

	// Safe headless metadata probe: returns account/plan JSON on current
	// cursor-agent versions without starting a turn, and lights up
	// automatically if cursor-agent adds usage fields to `about --format json`.
	aboutCmd := exec.CommandContext(ctx, bin, "about", "--format", "json") // #nosec G204 -- fixed metadata command of cursor-agent
	aboutCmd.Env = env
	return aboutCmd.Output()
}

// cursorOutputHasQuota reports whether out is JSON carrying a usage percent
// and reset time that parseCursorUsageQuota can read.
func cursorOutputHasQuota(out []byte) bool {
	sample, err := parseCursorUsageQuota(out)
	return err == nil && sample != nil
}

// cursorHelpHasUsageSubcommand reports whether `cursor-agent --help` lists a
// dedicated `usage` command under its Commands section.
func cursorHelpHasUsageSubcommand(help []byte) bool {
	inCommands := false
	for _, line := range strings.Split(string(help), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.EqualFold(trimmed, "Commands:") {
			inCommands = true
			continue
		}
		if !inCommands {
			continue
		}
		if trimmed == "" {
			continue
		}
		// A new top-level section (non-indented header ending with ':') ends Commands.
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") && strings.HasSuffix(trimmed, ":") {
			break
		}
		fields := strings.Fields(trimmed)
		if len(fields) == 0 {
			continue
		}
		for _, alias := range strings.Split(fields[0], "|") {
			if strings.EqualFold(alias, "usage") {
				return true
			}
		}
	}
	return false
}

// cursorQuotaSample is one parsed Cursor quota report ready to POST to
// /api/v1/usage/quota under pool "cursor".
type cursorQuotaSample struct {
	Pool     string
	Monthly  *core.QuotaWindow
	SevenDay *core.QuotaWindow
	FiveHour *core.QuotaWindow
}

type cursorUsageNode struct {
	AutoPercentUsed   *float64        `json:"autoPercentUsed"`
	AutoPercentSnake  *float64        `json:"auto_percent_used"`
	TotalPercentUsed  *float64        `json:"totalPercentUsed"`
	TotalPercentSnake *float64        `json:"total_percent_used"`
	PercentUsed       *float64        `json:"percentUsed"`
	PercentUsedSnake  *float64        `json:"percent_used"`
	Percent           *float64        `json:"percent"`
	RemainingFraction *float64        `json:"remainingFraction"`
	RemainingSnake    *float64        `json:"remaining_fraction"`
	BillingCycleEnd   json.RawMessage `json:"billingCycleEnd"`
	BillingCycleSnake json.RawMessage `json:"billing_cycle_end"`
	ResetsAt          json.RawMessage `json:"resetsAt"`
	ResetsAtSnake     json.RawMessage `json:"resets_at"`
	ResetTime         json.RawMessage `json:"resetTime"`
	ResetTimeSnake    json.RawMessage `json:"reset_time"`
	PeriodEnd         json.RawMessage `json:"periodEnd"`
	PeriodEndSnake    json.RawMessage `json:"period_end"`

	PlanUsage      *cursorUsageNode `json:"planUsage"`
	PlanUsageSnake *cursorUsageNode `json:"plan_usage"`
	Usage          *cursorUsageNode `json:"usage"`
	Quota          *cursorUsageNode `json:"quota"`
	Data           *cursorUsageNode `json:"data"`
}

// parseCursorUsageQuota extracts Cursor's Auto/Grok billing-period quota
// window from JSON reported by `cursor-agent`. Valid JSON without usage fields
// (such as `cursor-agent about --format json` when the CLI does not expose
// usage) returns (nil, nil).
func parseCursorUsageQuota(raw []byte) (*cursorQuotaSample, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, nil
	}
	var root cursorUsageNode
	if err := json.Unmarshal([]byte(trimmed), &root); err != nil {
		return nil, err
	}

	pct, hasPct := extractCursorPercent(&root)
	resetMS, hasReset := extractCursorReset(&root)
	if !hasPct || !hasReset || resetMS <= 0 {
		return nil, nil
	}
	if math.IsNaN(pct) || math.IsInf(pct, 0) || pct < 0 || pct > 1000 {
		return nil, nil
	}
	pct = math.Round(pct*10) / 10
	return &cursorQuotaSample{
		Pool: core.QuotaPoolCursor,
		Monthly: &core.QuotaWindow{
			Percent:  pct,
			ResetsAt: resetMS,
		},
	}, nil
}

func extractCursorPercent(n *cursorUsageNode) (float64, bool) {
	if n == nil {
		return 0, false
	}
	// Prefer nested planUsage / usage / quota / data nodes when they carry the
	// specific auto-pool percent, falling back to top-level fields.
	for _, child := range []*cursorUsageNode{n.PlanUsage, n.PlanUsageSnake, n.Usage, n.Quota, n.Data} {
		if v, ok := extractCursorPercent(child); ok {
			return v, true
		}
	}
	for _, p := range []*float64{
		n.AutoPercentUsed,
		n.AutoPercentSnake,
		n.PercentUsed,
		n.PercentUsedSnake,
		n.Percent,
		n.TotalPercentUsed,
		n.TotalPercentSnake,
	} {
		if p != nil {
			return *p, true
		}
	}
	for _, rem := range []*float64{n.RemainingFraction, n.RemainingSnake} {
		if rem != nil && !math.IsNaN(*rem) && !math.IsInf(*rem, 0) {
			return min(100, max(0, (1-*rem)*100)), true
		}
	}
	return 0, false
}

func extractCursorReset(n *cursorUsageNode) (int64, bool) {
	if n == nil {
		return 0, false
	}
	for _, raw := range []json.RawMessage{
		n.BillingCycleEnd,
		n.BillingCycleSnake,
		n.ResetsAt,
		n.ResetsAtSnake,
		n.ResetTime,
		n.ResetTimeSnake,
		n.PeriodEnd,
		n.PeriodEndSnake,
	} {
		if ms, ok := parseCursorResetTime(raw); ok {
			return ms, true
		}
	}
	for _, child := range []*cursorUsageNode{n.PlanUsage, n.PlanUsageSnake, n.Usage, n.Quota, n.Data} {
		if ms, ok := extractCursorReset(child); ok {
			return ms, true
		}
	}
	return 0, false
}

func parseCursorResetTime(raw json.RawMessage) (int64, bool) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0, false
	}
	var str string
	if json.Unmarshal(raw, &str) == nil {
		str = strings.TrimSpace(str)
		if str == "" {
			return 0, false
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
			if t, err := time.Parse(layout, str); err == nil && t.Unix() > 0 {
				return t.UnixMilli(), true
			}
		}
		if n, err := strconv.ParseInt(str, 10, 64); err == nil && n > 0 {
			return normalizeEpochMS(n), true
		}
		return 0, false
	}
	var num float64
	if json.Unmarshal(raw, &num) == nil && !math.IsNaN(num) && !math.IsInf(num, 0) && num > 0 {
		return normalizeEpochMS(int64(num)), true
	}
	return 0, false
}

func normalizeEpochMS(v int64) int64 {
	// Treat values < 1e12 as Unix seconds, >= 1e12 as Unix milliseconds.
	if v < 1_000_000_000_000 {
		return v * 1000
	}
	return v
}

// syncCursorQuota probes the local `cursor-agent` CLI and uploads Cursor's
// billing-period quota window to Waypoint when available. If minInterval > 0,
// skips when a stamp file in c.dir is newer than minInterval. Best effort:
// never fails the caller.
func syncCursorQuota(ctx context.Context, c *cli, minInterval time.Duration) int {
	if c == nil || c.server() == "" || c.token() == "" {
		return 0
	}
	if minInterval > 0 && c.dir != "" {
		stamp := filepath.Join(c.dir, "cursor-quota.stamp")
		if fi, err := os.Stat(stamp); err == nil && time.Since(fi.ModTime()) < minInterval {
			return 0
		}
		if err := os.MkdirAll(c.dir, 0o700); err == nil {
			_ = os.WriteFile(stamp, []byte(strconv.FormatInt(time.Now().UnixMilli(), 10)), 0o600)
		}
	}
	raw, err := runCursorUsage(ctx)
	if err != nil || len(raw) == 0 {
		return 0
	}
	sample, err := parseCursorUsageQuota(raw)
	if err != nil || sample == nil {
		return 0
	}
	if sample.Monthly == nil && sample.SevenDay == nil && sample.FiveHour == nil {
		return 0
	}
	body := map[string]any{
		"machine": machineName(),
		"pool":    sample.Pool,
		"session": "cursor-usage",
	}
	if sample.Monthly != nil {
		body["monthly"] = sample.Monthly
	}
	if sample.SevenDay != nil {
		body["seven_day"] = sample.SevenDay
	}
	if sample.FiveHour != nil {
		body["five_hour"] = sample.FiveHour
	}
	if err := c.callInto(ctx, "POST", "/api/v1/usage/quota", body, nil); err == nil {
		return 1
	}
	return 0
}
