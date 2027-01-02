// Package periodicreview implements the pure domain model for Waypoint's
// periodic project health and improvement review system (WP-2355).
//
// Following WP-ADR151, this package imports only the Go standard library and
// has zero imports from internal/core.
package periodicreview

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Review cadences.
const (
	CadenceDaily   = "daily"
	CadenceWeekly  = "weekly"
	CadenceMonthly = "monthly"
)

// Run lifecycle statuses.
const (
	StatusQueued    = "queued"
	StatusRunning   = "running"
	StatusVerifying = "verifying"
	StatusDone      = "done"
	StatusQuiet     = "quiet"
	StatusFailed    = "failed"
	StatusCancelled = "cancelled"
)

// Run trigger sources.
const (
	TriggerScheduled = "scheduled"
	TriggerManual    = "manual"
	TriggerIncident  = "incident"
)

// Default reactive incident-trigger anti-storm safeguards (WP-2568).
const (
	DefaultIncidentCooldownMin = 120
	DefaultIncidentMinGapMin   = 30
	DefaultIncidentMaxPerDay   = 6
)

// Coverage verification statuses for individual checks.
const (
	VerifyVerified = "verified"
	VerifyPartial  = "partial"
	VerifyMissed   = "missed"
)

// Default primary reviewer and coverage verifier model settings.
const (
	DefaultModelCLI    = "antigravity"
	DefaultModelName   = "gemini-4-neon"
	DefaultModelEffort = "high"
	DefaultVerifyCLI   = "claude"
	DefaultVerifyModel = "haiku"
)

// Default schedule times (HH:MM in configured TimeZone).
const (
	DefaultDailyAt   = "07:00"
	DefaultWeeklyAt  = "09:00"
	DefaultMonthlyAt = "10:00"
)

const (
	maxCheckIDLen     = 64
	maxCheckTitleLen  = 120
	maxCheckPromptLen = 4000
	maxExtraPromptLen = 4000
	maxChecksTotal    = 100
)

var allowedCLIs = []string{
	"antigravity",
	"claude",
	"codex",
	"opencode",
	"cursor",
}

var allowedEfforts = []string{
	"",
	"low",
	"medium",
	"high",
	"xhigh",
	"max",
}

// validModelRe is compiled on first use: its bounded repeats make a large
// program that every wp start would otherwise build (WP-1398). sync.OnceValue
// rather than lazyre keeps this package standard-library only (WP-ADR151).
var validModelRe = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,99}(\[[A-Za-z0-9._:=,-]{1,100}\])?$`)
})

// ModelChoice identifies an AI CLI harness, model, and optional reasoning effort.
type ModelChoice struct {
	CLI    string `json:"cli"`
	Model  string `json:"model"`
	Effort string `json:"effort,omitempty"`
}

// Label returns a human-readable identifier such as "antigravity/gemini-4-neon:high"
// (or "claude/haiku" when Effort is empty).
func (m ModelChoice) Label() string {
	cli := strings.ToLower(strings.TrimSpace(m.CLI))
	model := strings.TrimSpace(m.Model)
	effort := strings.ToLower(strings.TrimSpace(m.Effort))
	var base string
	switch {
	case cli != "" && model != "":
		base = cli + "/" + model
	case cli != "":
		base = cli
	case model != "":
		base = model
	default:
		base = DefaultModelCLI + "/" + DefaultModelName
		if effort == "" {
			effort = DefaultModelEffort
		}
	}
	if effort != "" {
		return base + ":" + effort
	}
	return base
}

// CheckConfig defines one review check evaluated on a specific cadence.
type CheckConfig struct {
	ID                   string   `json:"id"`
	Title                string   `json:"title"`
	Cadence              string   `json:"cadence"`
	Enabled              bool     `json:"enabled"`
	Prompt               string   `json:"prompt"`
	Builtin              bool     `json:"builtin"`
	Category             string   `json:"category,omitempty"`
	DeterministicSources []string `json:"deterministic_sources,omitempty"`
}

// CadenceSchedule configures when and how one cadence runs.
type CadenceSchedule struct {
	Enabled          bool   `json:"enabled"`
	At               string `json:"at"`
	Weekday          int    `json:"weekday"` // 0 (Sunday) to 6; omitted: Monday
	MonthDay         int    `json:"month_day,omitempty"`
	ExtraPrompt      string `json:"extra_prompt,omitempty"`
	WakeOnlyOnChange bool   `json:"wake_only_on_change"`
	TriageOnQuiet    bool   `json:"triage_on_quiet,omitempty"`
}

// weekdayUnset marks a schedule decoded without a weekday, which 0 can't:
// that is Sunday.
const weekdayUnset = math.MinInt

// UnmarshalJSON tells an omitted (or null) weekday from Sunday and defaults an
// omitted wake_only_on_change to true (deterministic-first, zero LLM burn when
// healthy), while preserving an explicit false.
func (c *CadenceSchedule) UnmarshalJSON(b []byte) error {
	type plain CadenceSchedule
	p := plain{Weekday: weekdayUnset, WakeOnlyOnChange: true}
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*c = CadenceSchedule(p)
	return nil
}

// IncidentTriggerConfig configures deterministic reactive admin review triggers
// when merge lines, babysitters, or audits experience critical stalls (WP-2568).
type IncidentTriggerConfig struct {
	Enabled         bool `json:"enabled"`
	CooldownMinutes int  `json:"cooldown_minutes,omitempty"`
	MinGapMinutes   int  `json:"min_gap_minutes,omitempty"`
	MaxPerDay       int  `json:"max_per_day,omitempty"`
}

// DefaultIncidentTriggerConfig returns the default anti-storm incident trigger
// configuration: enabled with a 2h per-fingerprint cooldown, 30m minimum gap
// between triggers, and a 6/24h hard cap.
func DefaultIncidentTriggerConfig() IncidentTriggerConfig {
	return IncidentTriggerConfig{
		Enabled:         true,
		CooldownMinutes: DefaultIncidentCooldownMin,
		MinGapMinutes:   DefaultIncidentMinGapMin,
		MaxPerDay:       DefaultIncidentMaxPerDay,
	}
}

// Config stores the per-project periodic review configuration.
type Config struct {
	Enabled          bool          `json:"enabled"`
	TimeZone         string        `json:"time_zone"`
	Repo             string        `json:"repo,omitempty"`
	Model            ModelChoice   `json:"model"`
	FallbackModels   []ModelChoice `json:"fallback_models,omitempty"`
	VerifyCoverage   bool          `json:"verify_coverage"`
	VerifyModel      ModelChoice   `json:"verify_model"`
	AutoFileTasks    bool          `json:"auto_file_tasks"`
	AutoFileRequests bool          `json:"auto_file_requests"`
	AutoFixSafe      bool          `json:"auto_fix_safe"`
	// AllowServerWideAutoFile lets a run collected with admin-only server-wide
	// telemetry file tasks, comments and requests, which whoever joins the
	// project later can read. Off, such a run's agent gets a read-only token
	// and reports in its findings alone, which only admins read.
	AllowServerWideAutoFile bool                  `json:"allow_server_wide_auto_file,omitempty"`
	IncidentTrigger         IncidentTriggerConfig `json:"incident_trigger"`
	Daily                   CadenceSchedule       `json:"daily"`
	Weekly                  CadenceSchedule       `json:"weekly"`
	Monthly                 CadenceSchedule       `json:"monthly"`
	Checks                  []CheckConfig         `json:"checks"`
}

// ServerWideReadOnly reports whether a run's reviewer must not write to
// Waypoint: what it files is readable by the project, and a server-wide run's
// telemetry isn't. Its prompt, its token and the check of what it filed all ask
// this.
func (c Config) ServerWideReadOnly(serverWide bool) bool {
	return serverWide && !c.AllowServerWideAutoFile
}

// DefaultConfig returns the default periodic review configuration.
// Master Enabled is false until a project opts in; individual cadences default
// to deterministic-first (WakeOnlyOnChange=true) so healthy ticks burn zero
// LLM quota, and built-in checks are pre-populated with sensible defaults.
func DefaultConfig() Config {
	return Config{
		Enabled:  false,
		TimeZone: "UTC",
		Model: ModelChoice{
			CLI:    DefaultModelCLI,
			Model:  DefaultModelName,
			Effort: DefaultModelEffort,
		},
		FallbackModels: []ModelChoice{
			{
				CLI:    "claude",
				Model:  "opus",
				Effort: "high",
			},
			{
				CLI:    "antigravity",
				Model:  "claude-sonnet-5-5",
				Effort: "high",
			},
		},
		VerifyCoverage: true,
		VerifyModel: ModelChoice{
			CLI:   DefaultVerifyCLI,
			Model: DefaultVerifyModel,
		},
		AutoFileTasks:           true,
		AutoFileRequests:        true,
		AutoFixSafe:             true,
		AllowServerWideAutoFile: false,
		IncidentTrigger:         DefaultIncidentTriggerConfig(),
		Daily: CadenceSchedule{
			Enabled:          true,
			At:               DefaultDailyAt,
			WakeOnlyOnChange: true,
		},
		Weekly: CadenceSchedule{
			Enabled:          true,
			At:               DefaultWeeklyAt,
			Weekday:          int(time.Monday),
			WakeOnlyOnChange: true,
		},
		Monthly: CadenceSchedule{
			Enabled:          true,
			At:               DefaultMonthlyAt,
			MonthDay:         1,
			WakeOnlyOnChange: true,
		},
		Checks: DefaultChecks(),
	}
}

// ValidCadence reports whether c is one of daily, weekly, or monthly.
func ValidCadence(c string) bool {
	switch c {
	case CadenceDaily, CadenceWeekly, CadenceMonthly:
		return true
	default:
		return false
	}
}

// ScheduleFor returns the schedule for the given cadence, or a zero value for
// unknown cadences.
func (c Config) ScheduleFor(cadence string) CadenceSchedule {
	switch cadence {
	case CadenceDaily:
		return c.Daily
	case CadenceWeekly:
		return c.Weekly
	case CadenceMonthly:
		return c.Monthly
	default:
		return CadenceSchedule{}
	}
}

// EnabledChecks returns all enabled checks matching cadence in configured order.
func (c Config) EnabledChecks(cadence string) []CheckConfig {
	var out []CheckConfig
	for _, ch := range c.Checks {
		if ch.Cadence == cadence && ch.Enabled {
			out = append(out, ch)
		}
	}
	return out
}

// ModelLabel returns the primary reviewer model label (e.g. "antigravity/gemini-4-neon:high").
func (c Config) ModelLabel() string {
	return c.Model.Label()
}

// NormalizeConfig fills defaults for omitted fields, merges any newly added
// built-in checks while preserving user overrides and custom checks, and
// validates all fields.
func NormalizeConfig(in Config) (Config, error) {
	out := in

	out.TimeZone = strings.TrimSpace(out.TimeZone)
	if out.TimeZone == "" {
		out.TimeZone = "UTC"
	}
	if _, err := time.LoadLocation(out.TimeZone); err != nil {
		return Config{}, fmt.Errorf("invalid time_zone %q: %w", out.TimeZone, err)
	}

	out.Repo = strings.TrimSpace(out.Repo)

	// Primary model defaults & validation.
	out.Model.CLI = strings.ToLower(strings.TrimSpace(out.Model.CLI))
	out.Model.Model = strings.TrimSpace(out.Model.Model)
	out.Model.Effort = strings.ToLower(strings.TrimSpace(out.Model.Effort))
	if out.Model.CLI == "" {
		out.Model.CLI = DefaultModelCLI
		if out.Model.Model == "" {
			out.Model.Model = DefaultModelName
		}
		if out.Model.Effort == "" {
			out.Model.Effort = DefaultModelEffort
		}
	}
	if err := validateModelChoice("model", out.Model); err != nil {
		return Config{}, err
	}

	// Fallback models validation.
	if len(out.FallbackModels) > 0 {
		fallbacks := make([]ModelChoice, len(out.FallbackModels))
		for i, fb := range out.FallbackModels {
			fb.CLI = strings.ToLower(strings.TrimSpace(fb.CLI))
			fb.Model = strings.TrimSpace(fb.Model)
			fb.Effort = strings.ToLower(strings.TrimSpace(fb.Effort))
			if err := validateModelChoice(fmt.Sprintf("fallback_models[%d]", i), fb); err != nil {
				return Config{}, err
			}
			fallbacks[i] = fb
		}
		out.FallbackModels = fallbacks
	}

	// Verification model defaults & validation.
	out.VerifyModel.CLI = strings.ToLower(strings.TrimSpace(out.VerifyModel.CLI))
	out.VerifyModel.Model = strings.TrimSpace(out.VerifyModel.Model)
	out.VerifyModel.Effort = strings.ToLower(strings.TrimSpace(out.VerifyModel.Effort))
	if out.VerifyModel.CLI == "" {
		out.VerifyModel.CLI = DefaultVerifyCLI
		if out.VerifyModel.Model == "" {
			out.VerifyModel.Model = DefaultVerifyModel
		}
	}
	if err := validateModelChoice("verify_model", out.VerifyModel); err != nil {
		return Config{}, err
	}

	// Schedules.
	var err error
	if out.IncidentTrigger, err = normalizeIncidentTrigger(out.IncidentTrigger); err != nil {
		return Config{}, err
	}
	if out.Daily, err = normalizeSchedule(CadenceDaily, out.Daily, DefaultDailyAt); err != nil {
		return Config{}, err
	}
	if out.Weekly, err = normalizeSchedule(CadenceWeekly, out.Weekly, DefaultWeeklyAt); err != nil {
		return Config{}, err
	}
	if out.Monthly, err = normalizeSchedule(CadenceMonthly, out.Monthly, DefaultMonthlyAt); err != nil {
		return Config{}, err
	}

	// Checks: validate user entries, preserve overrides, merge missing built-ins.
	builtins := DefaultChecks()
	builtinByID := make(map[string]CheckConfig, len(builtins))
	for _, b := range builtins {
		builtinByID[b.ID] = b
	}

	seen := make(map[string]bool, len(in.Checks)+len(builtins))
	merged := make([]CheckConfig, 0, max(len(in.Checks), len(builtins)))

	for i, ch := range in.Checks {
		ch.ID = strings.TrimSpace(ch.ID)
		ch.Title = strings.TrimSpace(ch.Title)
		ch.Cadence = strings.ToLower(strings.TrimSpace(ch.Cadence))
		ch.Prompt = strings.TrimSpace(ch.Prompt)
		ch.Category = strings.TrimSpace(ch.Category)

		if err := validateCheckID(ch.ID); err != nil {
			return Config{}, fmt.Errorf("checks[%d]: %w", i, err)
		}
		if seen[ch.ID] {
			return Config{}, fmt.Errorf("duplicate check id %q", ch.ID)
		}
		if !ValidCadence(ch.Cadence) {
			return Config{}, fmt.Errorf("check %q: invalid cadence %q", ch.ID, ch.Cadence)
		}
		if ch.Title == "" {
			return Config{}, fmt.Errorf("check %q: title must not be empty", ch.ID)
		}
		if utf8.RuneCountInString(ch.Title) > maxCheckTitleLen {
			return Config{}, fmt.Errorf("check %q: title exceeds %d characters", ch.ID, maxCheckTitleLen)
		}
		if ch.Prompt == "" {
			return Config{}, fmt.Errorf("check %q: prompt must not be empty", ch.ID)
		}
		if utf8.RuneCountInString(ch.Prompt) > maxCheckPromptLen {
			return Config{}, fmt.Errorf("check %q: prompt exceeds %d characters", ch.ID, maxCheckPromptLen)
		}

		if def, ok := builtinByID[ch.ID]; ok {
			ch.Builtin = true
			if ch.Category == "" {
				ch.Category = def.Category
			}
			if len(ch.DeterministicSources) == 0 && len(def.DeterministicSources) > 0 {
				ch.DeterministicSources = slices.Clone(def.DeterministicSources)
			} else if len(ch.DeterministicSources) > 0 {
				ch.DeterministicSources = slices.Clone(ch.DeterministicSources)
			}
		} else {
			ch.Builtin = false
			if len(ch.DeterministicSources) > 0 {
				ch.DeterministicSources = slices.Clone(ch.DeterministicSources)
			}
		}

		seen[ch.ID] = true
		merged = append(merged, ch)
	}

	for _, b := range builtins {
		if !seen[b.ID] {
			merged = append(merged, b)
		}
	}

	if len(merged) > maxChecksTotal {
		return Config{}, fmt.Errorf("too many checks: %d exceeds maximum of %d", len(merged), maxChecksTotal)
	}
	out.Checks = merged

	return out, nil
}

func normalizeIncidentTrigger(in IncidentTriggerConfig) (IncidentTriggerConfig, error) {
	out := in
	if out.CooldownMinutes == 0 {
		out.CooldownMinutes = DefaultIncidentCooldownMin
	}
	if out.CooldownMinutes < 5 || out.CooldownMinutes > 1440 {
		return IncidentTriggerConfig{}, fmt.Errorf("incident_trigger.cooldown_minutes %d: must be between 5 and 1440", out.CooldownMinutes)
	}
	if out.MinGapMinutes == 0 {
		out.MinGapMinutes = DefaultIncidentMinGapMin
	}
	if out.MinGapMinutes < 5 || out.MinGapMinutes > 1440 {
		return IncidentTriggerConfig{}, fmt.Errorf("incident_trigger.min_gap_minutes %d: must be between 5 and 1440", out.MinGapMinutes)
	}
	if out.MaxPerDay == 0 {
		out.MaxPerDay = DefaultIncidentMaxPerDay
	}
	if out.MaxPerDay < 1 || out.MaxPerDay > 48 {
		return IncidentTriggerConfig{}, fmt.Errorf("incident_trigger.max_per_day %d: must be between 1 and 48", out.MaxPerDay)
	}
	return out, nil
}

func normalizeSchedule(cadence string, in CadenceSchedule, defaultAt string) (CadenceSchedule, error) {
	out := in
	out.At = strings.TrimSpace(out.At)
	if out.At == "" {
		out.At = defaultAt
	}
	if _, _, ok := parseHHMM(out.At); !ok {
		return CadenceSchedule{}, fmt.Errorf("%s.at %q: must be HH:MM (00:00..23:59)", cadence, out.At)
	}

	out.ExtraPrompt = strings.TrimSpace(out.ExtraPrompt)
	if utf8.RuneCountInString(out.ExtraPrompt) > maxExtraPromptLen {
		return CadenceSchedule{}, fmt.Errorf("%s.extra_prompt exceeds %d characters", cadence, maxExtraPromptLen)
	}

	if out.Weekday == weekdayUnset {
		out.Weekday = 0
		if cadence == CadenceWeekly {
			out.Weekday = int(time.Monday)
		}
	}
	if cadence == CadenceWeekly {
		if out.Weekday < 0 || out.Weekday > 6 {
			return CadenceSchedule{}, fmt.Errorf("weekly.weekday %d: must be between 0 (Sunday) and 6 (Saturday)", out.Weekday)
		}
	}
	if cadence == CadenceMonthly {
		if out.MonthDay == 0 {
			out.MonthDay = 1
		}
		if out.MonthDay < 1 || out.MonthDay > 28 {
			return CadenceSchedule{}, fmt.Errorf("monthly.month_day %d: must be between 1 and 28", out.MonthDay)
		}
	}
	return out, nil
}

func isAllowedCLI(cli string) bool {
	return slices.Contains(allowedCLIs, cli)
}

func validateModelChoice(field string, m ModelChoice) error {
	if !isAllowedCLI(m.CLI) {
		return fmt.Errorf("invalid %s.cli %q: must be one of %s", field, m.CLI, strings.Join(allowedCLIs, ", "))
	}
	if m.Model != "" && !validModelRe().MatchString(m.Model) {
		return fmt.Errorf("invalid %s.model %q: must start with an alphanumeric character and contain only model identifier characters", field, m.Model)
	}
	if !slices.Contains(allowedEfforts, m.Effort) {
		return fmt.Errorf("invalid %s.effort %q: must be one of low, medium, high, xhigh, max (or empty)", field, m.Effort)
	}
	return nil
}

func validateCheckID(id string) error {
	if id == "" {
		return fmt.Errorf("check id must not be empty")
	}
	if len(id) > maxCheckIDLen {
		return fmt.Errorf("check id %q exceeds %d characters", id, maxCheckIDLen)
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '_' && c != '-' {
			return fmt.Errorf("check id %q contains invalid character %q (allowed: alphanumeric, '_', '-')", id, c)
		}
	}
	return nil
}

func parseHHMM(s string) (int, int, bool) {
	if len(s) != 5 || s[2] != ':' {
		return 0, 0, false
	}
	h1, h2 := s[0], s[1]
	m1, m2 := s[3], s[4]
	if h1 < '0' || h1 > '9' || h2 < '0' || h2 > '9' || m1 < '0' || m1 > '9' || m2 < '0' || m2 > '9' {
		return 0, 0, false
	}
	hour := int(h1-'0')*10 + int(h2-'0')
	min := int(m1-'0')*10 + int(m2-'0')
	if hour < 0 || hour > 23 || min < 0 || min > 59 {
		return 0, 0, false
	}
	return hour, min, true
}
