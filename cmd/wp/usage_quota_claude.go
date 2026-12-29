package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/core/quota"
)

const (
	claudeQuotaHookEvery     = 5 * time.Minute
	claudeRunnerQuotaTimeout = 5 * time.Second
)

// Swappable in tests so local cache probes stay hermetic.
var (
	claudeQuotaNow        = time.Now
	t3ClaudeCachePathFunc = defaultT3ClaudeCachePath
)

func defaultT3ClaudeCachePath() string {
	if base := strings.TrimSpace(os.Getenv("T3CODE_HOME")); base != "" {
		return filepath.Join(base, "caches", "claudeAgent.json")
	}
	if base := strings.TrimSpace(os.Getenv("T3_HOME")); base != "" {
		return filepath.Join(base, "caches", "claudeAgent.json")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".t3", "caches", "claudeAgent.json")
}

// claudeConfigJSONPath locates Claude Code's config file (.claude.json) for a
// config directory dir. Matches hook_snapshot.go: inside CLAUDE_CONFIG_DIR when
// that env var is set, ~/.claude.json for the default ~/.claude directory, and
// preferring <dir>/.claude.json for an explicit non-default dir override.
func claudeConfigJSONPath(dir string) string {
	root := claudeDir(dir)
	if root == "" {
		return ""
	}
	inside := filepath.Join(root, ".claude.json")
	if envDir := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); envDir != "" && (dir == "" || filepath.Clean(root) == filepath.Clean(envDir)) {
		return inside
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" && filepath.Clean(root) == filepath.Join(home, ".claude") {
		return filepath.Join(home, ".claude.json")
	}
	if _, err := os.Stat(inside); err == nil {
		return inside
	}
	if filepath.Base(root) == ".claude" {
		return filepath.Join(filepath.Dir(root), ".claude.json")
	}
	return inside
}

type claudeQuotaSample struct {
	Account     string
	SampledAtMS int64
	FiveHour    *core.QuotaWindow
	FiveHourAt  int64
	SevenDay    *core.QuotaWindow
	SevenDayAt  int64
}

type claudeConfigQuotaFile struct {
	OAuthAccount *struct {
		AccountUUID string `json:"accountUuid"`
	} `json:"oauthAccount"`
	CachedUsageUtilization *struct {
		FetchedAtMs int64  `json:"fetchedAtMs"`
		AccountUUID string `json:"accountUuid"`
		Utilization *struct {
			FiveHour *claudeCacheWindow `json:"five_hour"`
			SevenDay *claudeCacheWindow `json:"seven_day"`
			Limits   []struct {
				Kind           string          `json:"kind"`
				Group          string          `json:"group"`
				Percent        *float64        `json:"percent"`
				PercentPrecise *float64        `json:"percent_precise"`
				ResetsAt       json.RawMessage `json:"resets_at"`
			} `json:"limits"`
			SevenDayBreakdown *struct {
				AsOf string `json:"as_of"`
			} `json:"seven_day_breakdown"`
		} `json:"utilization"`
	} `json:"cachedUsageUtilization"`
}

type claudeCacheWindow struct {
	Utilization        *float64        `json:"utilization"`
	UtilizationPrecise *float64        `json:"utilization_precise"`
	ResetsAt           json.RawMessage `json:"resets_at"`
}

func (w *claudeCacheWindow) toQuotaWindow() *core.QuotaWindow {
	if w == nil {
		return nil
	}
	pct := w.UtilizationPrecise
	if pct == nil {
		pct = w.Utilization
	}
	return makeClaudeQuotaWindow(pct, w.ResetsAt)
}

func makeClaudeQuotaWindow(pct *float64, rawReset json.RawMessage) *core.QuotaWindow {
	if pct == nil || math.IsNaN(*pct) || math.IsInf(*pct, 0) || *pct < 0 || *pct > 1000 {
		return nil
	}
	resetsAt := resetMS(rawReset)
	if resetsAt <= 0 {
		return nil
	}
	return &core.QuotaWindow{
		Percent:  math.Round(*pct*10) / 10,
		ResetsAt: resetsAt,
	}
}

// claudeAccountUUID returns the non-secret OAuth accountUuid recorded in
// Claude Code's local .claude.json, or "" when absent. Prefers oauthAccount
// (the currently signed-in account) over cachedUsageUtilization so an account
// switch is reflected immediately on live statusline and runner events.
func claudeAccountUUID(dir string) string {
	path := claudeConfigJSONPath(dir)
	if path == "" {
		return ""
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- local Claude Code config path
	if err != nil {
		return ""
	}
	var cfg claudeConfigQuotaFile
	if json.Unmarshal(raw, &cfg) != nil {
		return ""
	}
	if cfg.OAuthAccount != nil && strings.TrimSpace(cfg.OAuthAccount.AccountUUID) != "" {
		return strings.TrimSpace(cfg.OAuthAccount.AccountUUID)
	}
	if cfg.CachedUsageUtilization != nil {
		return strings.TrimSpace(cfg.CachedUsageUtilization.AccountUUID)
	}
	return ""
}

// parseClaudeCacheQuota parses Claude Code's ~/.claude.json cachedUsageUtilization.
func parseClaudeCacheQuota(raw []byte) (*claudeQuotaSample, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, nil
	}
	var cfg claudeConfigQuotaFile
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, err
	}
	cu := cfg.CachedUsageUtilization
	if cu == nil || cu.Utilization == nil {
		return nil, nil
	}
	sampledMS := cu.FetchedAtMs
	if sampledMS <= 0 && cu.Utilization.SevenDayBreakdown != nil {
		if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(cu.Utilization.SevenDayBreakdown.AsOf)); err == nil && t.Unix() > 0 {
			sampledMS = t.UnixMilli()
		}
	}
	if sampledMS <= 0 {
		return nil, nil
	}
	account := strings.TrimSpace(cu.AccountUUID)
	if account == "" && cfg.OAuthAccount != nil {
		account = strings.TrimSpace(cfg.OAuthAccount.AccountUUID)
	}
	five := cu.Utilization.FiveHour.toQuotaWindow()
	seven := cu.Utilization.SevenDay.toQuotaWindow()
	for _, lim := range cu.Utilization.Limits {
		pct := lim.PercentPrecise
		if pct == nil {
			pct = lim.Percent
		}
		w := makeClaudeQuotaWindow(pct, lim.ResetsAt)
		if w == nil {
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(lim.Kind))
		group := strings.ToLower(strings.TrimSpace(lim.Group))
		switch {
		case five == nil && (kind == "session" || kind == "five_hour" || group == "session"):
			five = w
		case seven == nil && (kind == "weekly_all" || kind == "seven_day" || group == "weekly"):
			seven = w
		}
	}
	if five == nil && seven == nil {
		return nil, nil
	}
	var fiveAt, sevenAt int64
	if five != nil {
		fiveAt = sampledMS
	}
	if seven != nil {
		sevenAt = sampledMS
	}
	return &claudeQuotaSample{
		Account:     account,
		SampledAtMS: sampledMS,
		FiveHour:    five,
		FiveHourAt:  fiveAt,
		SevenDay:    seven,
		SevenDayAt:  sevenAt,
	}, nil
}

type t3ClaudeCacheFile struct {
	UsageLimits *struct {
		CheckedAt string `json:"checkedAt"`
		Windows   []struct {
			ID          string          `json:"id"`
			Kind        string          `json:"kind"`
			UsedPercent *float64        `json:"usedPercent"`
			ResetsAt    json.RawMessage `json:"resetsAt"`
		} `json:"windows"`
	} `json:"usageLimits"`
}

// parseT3ClaudeCacheQuota parses T3 Code's ~/.t3/caches/claudeAgent.json usageLimits.
func parseT3ClaudeCacheQuota(raw []byte) (*claudeQuotaSample, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, nil
	}
	var f t3ClaudeCacheFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, err
	}
	ul := f.UsageLimits
	if ul == nil || len(ul.Windows) == 0 {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(ul.CheckedAt))
	if err != nil || t.Unix() <= 0 {
		return nil, nil
	}
	var five, seven *core.QuotaWindow
	for _, win := range ul.Windows {
		w := makeClaudeQuotaWindow(win.UsedPercent, win.ResetsAt)
		if w == nil {
			continue
		}
		id := strings.ToLower(strings.TrimSpace(win.ID))
		kind := strings.ToLower(strings.TrimSpace(win.Kind))
		switch {
		case id == "five_hour" || kind == "session":
			five = w
		case id == "seven_day" || kind == "weekly":
			seven = w
		}
	}
	if five == nil && seven == nil {
		return nil, nil
	}
	sampledMS := t.UnixMilli()
	var fiveAt, sevenAt int64
	if five != nil {
		fiveAt = sampledMS
	}
	if seven != nil {
		sevenAt = sampledMS
	}
	return &claudeQuotaSample{
		SampledAtMS: sampledMS,
		FiveHour:    five,
		FiveHourAt:  fiveAt,
		SevenDay:    seven,
		SevenDayAt:  sevenAt,
	}, nil
}

func pruneExpiredClaudeSample(s *claudeQuotaSample, now time.Time) *claudeQuotaSample {
	if s == nil || s.SampledAtMS <= 0 {
		return nil
	}
	nowMS := now.UnixMilli()
	// Reject stale caches (>= quota.Fresh) or future clocks (> 60s ahead,
	// matching RecordQuota's clock-skew bound in usage_ingest.go).
	if s.SampledAtMS > nowMS+60_000 || nowMS-s.SampledAtMS >= quota.Fresh.Milliseconds() {
		return nil
	}
	out := *s
	if out.FiveHour != nil {
		if out.FiveHourAt <= 0 {
			out.FiveHourAt = out.SampledAtMS
		}
		if out.FiveHour.ResetsAt <= nowMS || out.FiveHourAt > nowMS+60_000 || nowMS-out.FiveHourAt >= quota.Fresh.Milliseconds() {
			out.FiveHour = nil
			out.FiveHourAt = 0
		}
	}
	if out.SevenDay != nil {
		if out.SevenDayAt <= 0 {
			out.SevenDayAt = out.SampledAtMS
		}
		if out.SevenDay.ResetsAt <= nowMS || out.SevenDayAt > nowMS+60_000 || nowMS-out.SevenDayAt >= quota.Fresh.Milliseconds() {
			out.SevenDay = nil
			out.SevenDayAt = 0
		}
	}
	if out.FiveHour == nil && out.SevenDay == nil {
		return nil
	}
	return &out
}

func resetsMatchWithinHour(a, b *core.QuotaWindow) bool {
	if a == nil || b == nil {
		return false
	}
	diff := a.ResetsAt - b.ResetsAt
	if diff < 0 {
		diff = -diff
	}
	return diff <= time.Hour.Milliseconds()
}

// claudeSamplesCompatible reports whether two local quota caches share at least
// one active window reset (within 1h), indicating they describe the same
// account so missing windows or accountUuid can be safely merged.
func claudeSamplesCompatible(a, b *claudeQuotaSample) bool {
	if a == nil || b == nil {
		return false
	}
	if a.Account != "" && b.Account != "" && a.Account != b.Account {
		return false
	}
	if a.SevenDay != nil && b.SevenDay != nil {
		return resetsMatchWithinHour(a.SevenDay, b.SevenDay)
	}
	if a.FiveHour != nil && b.FiveHour != nil {
		return resetsMatchWithinHour(a.FiveHour, b.FiveHour)
	}
	return false
}

// readLocalClaudeQuota reads the freshest active Claude quota sample from
// Claude Code's ~/.claude.json and T3 Code's ~/.t3/caches/claudeAgent.json
// without starting a model turn or touching credentials.
func readLocalClaudeQuota(dir string, now time.Time) *claudeQuotaSample {
	var ccSample *claudeQuotaSample
	if cfgPath := claudeConfigJSONPath(dir); cfgPath != "" {
		if raw, err := os.ReadFile(cfgPath); err == nil { // #nosec G304 -- local Claude Code config path
			if s, err := parseClaudeCacheQuota(raw); err == nil && s != nil {
				ccSample = pruneExpiredClaudeSample(s, now)
			}
		}
	}

	var t3Sample *claudeQuotaSample
	if t3Path := t3ClaudeCachePathFunc(); t3Path != "" {
		if raw, err := os.ReadFile(t3Path); err == nil { // #nosec G304 -- local T3 cache path
			if s, err := parseT3ClaudeCacheQuota(raw); err == nil && s != nil {
				t3Sample = pruneExpiredClaudeSample(s, now)
			}
		}
	}

	if ccSample == nil && t3Sample == nil {
		return nil
	}
	var primary, secondary *claudeQuotaSample
	switch {
	case ccSample == nil:
		primary = t3Sample
	case t3Sample == nil:
		primary = ccSample
	case t3Sample.SampledAtMS > ccSample.SampledAtMS:
		primary, secondary = t3Sample, ccSample
	default:
		primary, secondary = ccSample, t3Sample
	}

	res := *primary
	if claudeSamplesCompatible(&res, secondary) {
		if res.FiveHour == nil && secondary.FiveHour != nil {
			res.FiveHour = secondary.FiveHour
			res.FiveHourAt = secondary.FiveHourAt
		}
		if res.SevenDay == nil && secondary.SevenDay != nil {
			res.SevenDay = secondary.SevenDay
			res.SevenDayAt = secondary.SevenDayAt
		}
		if res.Account == "" && secondary.Account != "" {
			res.Account = secondary.Account
		}
	}
	return &res
}

type claudeQuotaStamp struct {
	CheckedMS   int64  `json:"checked_ms"`
	UploadedSig string `json:"uploaded_sig"`
}

func claudeQuotaSig(s *claudeQuotaSample) string {
	var f5, f7 string
	if s.FiveHour != nil {
		at5 := s.FiveHourAt
		if at5 <= 0 {
			at5 = s.SampledAtMS
		}
		f5 = fmt.Sprintf("%.1f@%d#%d", s.FiveHour.Percent, s.FiveHour.ResetsAt, at5)
	}
	if s.SevenDay != nil {
		at7 := s.SevenDayAt
		if at7 <= 0 {
			at7 = s.SampledAtMS
		}
		f7 = fmt.Sprintf("%.1f@%d#%d", s.SevenDay.Percent, s.SevenDay.ResetsAt, at7)
	}
	return fmt.Sprintf("%s|%s|%s", s.Account, f5, f7)
}

// syncClaudeQuota reads Claude Code's and T3 Code's local quota caches and
// uploads any fresh, previously un-uploaded Claude quota reading to Waypoint.
// If minInterval > 0, skips reading caches when a stamp file in c.dir was
// checked more recently than minInterval. Best effort: never fails the caller.
func syncClaudeQuota(ctx context.Context, c *cli, dir string, minInterval time.Duration) int {
	if c == nil || c.server() == "" || c.token() == "" {
		return 0
	}
	now := claudeQuotaNow()
	nowMS := now.UnixMilli()
	var stampPath string
	var prev claudeQuotaStamp
	if c.dir != "" {
		stampPath = filepath.Join(c.dir, "claude-quota.stamp")
		if raw, err := os.ReadFile(stampPath); err == nil { // #nosec G304 -- wp state dir
			_ = json.Unmarshal(raw, &prev)
		}
		if minInterval > 0 && prev.CheckedMS > 0 && nowMS-prev.CheckedMS < minInterval.Milliseconds() {
			return 0
		}
	}

	writeStamp := func(st claudeQuotaStamp) {
		if stampPath == "" {
			return
		}
		if err := os.MkdirAll(c.dir, 0o700); err != nil {
			return
		}
		if b, err := json.Marshal(st); err == nil {
			_ = os.WriteFile(stampPath, b, 0o600)
		}
	}

	sample := readLocalClaudeQuota(dir, now)
	if sample == nil {
		if minInterval > 0 {
			prev.CheckedMS = nowMS
			writeStamp(prev)
		}
		return 0
	}
	sig := claudeQuotaSig(sample)
	if sig == prev.UploadedSig {
		if minInterval > 0 {
			prev.CheckedMS = nowMS
			writeStamp(prev)
		}
		return 0
	}

	send := func(f5, f7 *core.QuotaWindow, atMS int64) error {
		body := map[string]any{
			"machine": machineName(),
			"pool":    core.QuotaPoolClaude,
			"session": "claude-cache",
			"at":      atMS,
		}
		if sample.Account != "" {
			body["account"] = sample.Account
		}
		if f5 != nil {
			body["five_hour"] = f5
		}
		if f7 != nil {
			body["seven_day"] = f7
		}
		return c.callInto(ctx, "POST", "/api/v1/usage/quota", body, nil)
	}

	fail := func() {
		// Record CheckedMS on hook-throttled failures so an unreachable server
		// does not defeat minInterval, while leaving UploadedSig unchanged so
		// the reading is retried once the interval elapses or on unthrottled sync.
		if minInterval > 0 {
			prev.CheckedMS = nowMS
			writeStamp(prev)
		}
	}

	at5 := sample.FiveHourAt
	if at5 <= 0 {
		at5 = sample.SampledAtMS
	}
	at7 := sample.SevenDayAt
	if at7 <= 0 {
		at7 = sample.SampledAtMS
	}

	sent := 0
	switch {
	case sample.FiveHour != nil && sample.SevenDay != nil && at5 != at7:
		if err := send(sample.FiveHour, nil, at5); err != nil {
			fail()
			return 0
		}
		sent++
		if err := send(nil, sample.SevenDay, at7); err != nil {
			fail()
			return sent
		}
		sent++
	case sample.FiveHour != nil && sample.SevenDay != nil:
		if err := send(sample.FiveHour, sample.SevenDay, at5); err != nil {
			fail()
			return 0
		}
		sent = 1
	case sample.FiveHour != nil:
		if err := send(sample.FiveHour, nil, at5); err != nil {
			fail()
			return 0
		}
		sent = 1
	default:
		if err := send(nil, sample.SevenDay, at7); err != nil {
			fail()
			return 0
		}
		sent = 1
	}
	writeStamp(claudeQuotaStamp{CheckedMS: nowMS, UploadedSig: sig})
	return sent
}

type claudeRateLimitWindow struct {
	Utilization *float64        `json:"utilization"`
	ResetsAt    json.RawMessage `json:"resetsAt"`
	Status      string          `json:"status"`
}

type claudeRateLimitInfo struct {
	Status         string                           `json:"status"`
	RateLimitType  string                           `json:"rateLimitType"`
	ResetsAt       json.RawMessage                  `json:"resetsAt"`
	Utilization    *float64                         `json:"utilization"`
	UnifiedWindows map[string]claudeRateLimitWindow `json:"unifiedWindows"`
}

// parseClaudeRateLimitEvent extracts five_hour and seven_day quota windows from
// a headless Claude Code stream-json `rate_limit_event` payload (WP-2683).
// Claude CLI reports unifiedWindows.*.utilization as a 0..1 ratio; rejected
// windows without a utilization (or < 100%) report 100%.
func parseClaudeRateLimitEvent(info *claudeRateLimitInfo) (fiveHour, sevenDay *core.QuotaWindow) {
	if info == nil {
		return nil, nil
	}
	windowFrom := func(util *float64, rawReset json.RawMessage, status string) *core.QuotaWindow {
		resetsAt := resetMS(rawReset)
		if resetsAt <= 0 {
			return nil
		}
		rejected := strings.EqualFold(strings.TrimSpace(status), "rejected")
		var pct float64
		switch {
		case util != nil && !math.IsNaN(*util) && !math.IsInf(*util, 0) && *util >= 0:
			v := *util
			// Claude CLI reports utilization as a 0..1 ratio (e.g. 0.42 = 42%).
			// Guard against any future format that emits percentages > 1 directly.
			if v <= 1.0 {
				v *= 100
			}
			if v > 1000 {
				return nil
			}
			pct = math.Round(v*10) / 10
			if rejected && pct < 100 {
				pct = 100
			}
		case rejected:
			pct = 100
		default:
			return nil
		}
		return &core.QuotaWindow{Percent: pct, ResetsAt: resetsAt}
	}

	for name, w := range info.UnifiedWindows {
		winStatus := w.Status
		if winStatus == "" && strings.EqualFold(strings.TrimSpace(info.RateLimitType), strings.TrimSpace(name)) {
			winStatus = info.Status
		}
		rawReset := w.ResetsAt
		if len(rawReset) == 0 && strings.EqualFold(strings.TrimSpace(info.RateLimitType), strings.TrimSpace(name)) {
			rawReset = info.ResetsAt
		}
		q := windowFrom(w.Utilization, rawReset, winStatus)
		if q == nil {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(name)) {
		case core.QuotaSpanFiveHour:
			fiveHour = q
		case core.QuotaSpanSevenDay:
			sevenDay = q
		}
	}

	switch strings.ToLower(strings.TrimSpace(info.RateLimitType)) {
	case core.QuotaSpanFiveHour:
		if fiveHour == nil {
			fiveHour = windowFrom(info.Utilization, info.ResetsAt, info.Status)
		}
	case core.QuotaSpanSevenDay:
		if sevenDay == nil {
			sevenDay = windowFrom(info.Utilization, info.ResetsAt, info.Status)
		}
	}
	return fiveHour, sevenDay
}

// claudeRunnerQuota holds the latest rate_limit_event windows captured during a
// headless Claude run along with the exact observation timestamps (ms) so long
// jobs never stamp stale readings as fresh at job exit (WP-2683).
type claudeRunnerQuota struct {
	FiveHour   *core.QuotaWindow
	FiveHourAt int64
	SevenDay   *core.QuotaWindow
	SevenDayAt int64
}

func (q claudeRunnerQuota) empty() bool { return q.FiveHour == nil && q.SevenDay == nil }

// postClaudeRunnerQuota uploads Claude quota windows captured from a headless
// runner job's stream-json rate_limit_event output. Best effort, bounded wait.
// Preserves each window's observation timestamp (`at`) and skips windows that
// already expired before upload.
func postClaudeRunnerQuota(ctx context.Context, c *cli, dir, session, model string, q claudeRunnerQuota) {
	if c == nil || c.server() == "" || c.token() == "" || q.empty() {
		return
	}
	nowMS := claudeQuotaNow().UnixMilli()
	freshMS := quota.Fresh.Milliseconds()
	five := q.FiveHour
	if five != nil && (five.ResetsAt <= nowMS || (q.FiveHourAt > 0 && nowMS-q.FiveHourAt >= freshMS)) {
		five = nil
	}
	seven := q.SevenDay
	if seven != nil && (seven.ResetsAt <= nowMS || (q.SevenDayAt > 0 && nowMS-q.SevenDayAt >= freshMS)) {
		seven = nil
	}
	if five == nil && seven == nil {
		return
	}
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claudeRunnerQuotaTimeout)
	defer cancel()
	sess := usageOr(strings.TrimSpace(session), "claude-runner")
	mod := strings.TrimSpace(model)
	acct := claudeAccountUUID(dir)
	machine := machineName()

	send := func(f5, f7 *core.QuotaWindow, atMS int64) {
		body := map[string]any{
			"machine": machine,
			"pool":    core.QuotaPoolClaude,
			"session": sess,
		}
		if atMS > 0 {
			body["at"] = atMS
		}
		if mod != "" {
			body["model"] = mod
		}
		if acct != "" {
			body["account"] = acct
		}
		if f5 != nil {
			body["five_hour"] = f5
		}
		if f7 != nil {
			body["seven_day"] = f7
		}
		_ = c.callInto(pctx, "POST", "/api/v1/usage/quota", body, nil)
	}

	diff := q.FiveHourAt - q.SevenDayAt
	if diff < 0 {
		diff = -diff
	}
	if five != nil && seven != nil && diff > 60_000 {
		send(five, nil, q.FiveHourAt)
		send(nil, seven, q.SevenDayAt)
		return
	}
	atMS := q.SevenDayAt
	if seven == nil || (five != nil && q.FiveHourAt > atMS) {
		atMS = q.FiveHourAt
	}
	send(five, seven, atMS)
}
