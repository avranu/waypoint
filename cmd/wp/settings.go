package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"strconv"
	"strings"
)

var cliStallPolicyKeys = []string{"off", "min_age", "quiet", "skip_timeout", "early", "cold_wake", "fixed"}

type cliStallPolicy struct {
	Off         bool `json:"off"`
	MinAge      int  `json:"min_age"`
	Quiet       int  `json:"quiet"`
	SkipTimeout int  `json:"skip_timeout"`
	Early       int  `json:"early"`
	ColdWake    int  `json:"cold_wake"`
	Fixed       bool `json:"fixed"`
}

type cliProjectSettings struct {
	Mode                 string          `json:"mode"`
	SprintDays           int             `json:"sprint_days"`
	VelocityWeeks        int             `json:"velocity_weeks"`
	DefaultPoints        float64         `json:"default_points"`
	DoneVisibleDays      int             `json:"done_visible_days"`
	DefaultStatusID      int64           `json:"default_status_id"`
	AutoEstimate         bool            `json:"auto_estimate"`
	AutoTitle            bool            `json:"auto_title"`
	AutoPrep             bool            `json:"auto_prep"`
	AutoRelate           bool            `json:"auto_relate"`
	AuditPRs             bool            `json:"audit_prs"`
	CIRunners            bool            `json:"ci_runners,omitempty"`
	NoSharedSetup        bool            `json:"no_shared_setup,omitempty"`
	NoAgentInstructions  bool            `json:"no_agent_instructions,omitempty"`
	NoRecurringChecks    bool            `json:"no_recurring_checks,omitempty"`
	NoPROverlapReconcile bool            `json:"no_pr_overlap_reconcile,omitempty"`
	AgentsPaused         bool            `json:"agents_paused"`
	DevEnvURL            string          `json:"dev_env_url,omitempty"`
	AutopilotPrompt      string          `json:"autopilot_prompt,omitempty"`
	AutopilotDone        string          `json:"autopilot_done,omitempty"`
	StalledJobs          *cliStallPolicy `json:"stalled_jobs,omitempty"`
}

type settingsStatus struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Category string `json:"category"`
}

type settingsProjectResp struct {
	ID       int64              `json:"id"`
	Key      string             `json:"key"`
	Name     string             `json:"name"`
	Role     string             `json:"role"`
	Statuses []settingsStatus   `json:"statuses"`
	Settings cliProjectSettings `json:"settings"`
}

// settingItem is one row in `wp settings --json` and `wp settings get --json`.
type settingItem struct {
	Key         string `json:"key"`
	APIKey      string `json:"api_key"`
	Value       any    `json:"value"`
	Default     any    `json:"default"`
	IsDefault   bool   `json:"is_default"`
	Type        string `json:"type"`
	Description string `json:"description"`
	Inverted    bool   `json:"inverted,omitempty"`
}

type projectSettingDef struct {
	key         string // canonical CLI key (always positive, never no_*)
	jsonKey     string // JSON field name on project.Settings
	kind        string // bool, enum, int, float, status, string, json
	inverted    bool   // true when jsonKey is a no_* boolean stored inverted
	clearable   bool   // true when `wp settings set KEY` with no value clears it
	description string
	read        func(p *settingsProjectResp) (val any, def any, isDef bool, display string)
	parse       func(c *cli, projectKey string, raw string, hasVal bool) (apiVal any, err error)
	effect      func(projectKey string, p *settingsProjectResp) string
}

var projectSettingDefs = []projectSettingDef{
	{
		key:         "mode",
		jsonKey:     "mode",
		kind:        "enum",
		description: "Workflow style: kanban (continuous flow) or sprints",
		read: func(p *settingsProjectResp) (any, any, bool, string) {
			v := p.Settings.Mode
			if v == "" {
				v = "kanban"
			}
			return v, "kanban", v == "kanban", v
		},
		parse: func(c *cli, _ string, raw string, hasVal bool) (any, error) {
			v := strings.ToLower(strings.TrimSpace(raw))
			if !hasVal || (v != "kanban" && v != "sprints") {
				return nil, c.usage("mode must be kanban or sprints")
			}
			return v, nil
		},
		effect: func(k string, p *settingsProjectResp) string {
			return fmt.Sprintf("Workflow mode for %s is now %s.", k, p.Settings.Mode)
		},
	},
	{
		key:         "sprint_days",
		jsonKey:     "sprint_days",
		kind:        "int",
		description: "Default length of a new sprint in days (1-90)",
		read: func(p *settingsProjectResp) (any, any, bool, string) {
			v := p.Settings.SprintDays
			if v <= 0 {
				v = 14
			}
			return v, 14, v == 14, strconv.Itoa(v)
		},
		parse: func(c *cli, _ string, raw string, hasVal bool) (any, error) {
			return c.parseIntRange(raw, hasVal, 1, 90, "sprint_days")
		},
		effect: func(k string, p *settingsProjectResp) string {
			return fmt.Sprintf("Default sprint length for %s is now %d days.", k, p.Settings.SprintDays)
		},
	},
	{
		key:         "velocity_weeks",
		jsonKey:     "velocity_weeks",
		kind:        "int",
		description: "Recent weeks averaged for velocity forecasts (1-52)",
		read: func(p *settingsProjectResp) (any, any, bool, string) {
			v := p.Settings.VelocityWeeks
			if v <= 0 {
				v = 6
			}
			return v, 6, v == 6, strconv.Itoa(v)
		},
		parse: func(c *cli, _ string, raw string, hasVal bool) (any, error) {
			return c.parseIntRange(raw, hasVal, 1, 52, "velocity_weeks")
		},
		effect: func(k string, p *settingsProjectResp) string {
			return fmt.Sprintf("Velocity window for %s is now %d weeks.", k, p.Settings.VelocityWeeks)
		},
	},
	{
		key:         "default_points",
		jsonKey:     "default_points",
		kind:        "float",
		description: "Assumed points for unestimated issues in forecasts (0 = average of estimated)",
		read: func(p *settingsProjectResp) (any, any, bool, string) {
			v := p.Settings.DefaultPoints
			disp := strconv.FormatFloat(v, 'f', -1, 64)
			if v == 0 {
				disp = "0 (average)"
			}
			return v, float64(0), v == 0, disp
		},
		parse: func(c *cli, _ string, raw string, hasVal bool) (any, error) {
			if !hasVal {
				return nil, c.usage("default_points must be a number from 0 to 1000")
			}
			v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1000 {
				return nil, c.usage("default_points must be a number from 0 to 1000")
			}
			return v, nil
		},
		effect: func(k string, p *settingsProjectResp) string {
			if p.Settings.DefaultPoints == 0 {
				return fmt.Sprintf("Unestimated issues in %s will use the average of estimated issues in forecasts.", k)
			}
			return fmt.Sprintf("Default points for unestimated issues in %s is now %s.", k, strconv.FormatFloat(p.Settings.DefaultPoints, 'f', -1, 64))
		},
	},
	{
		key:         "done_visible_days",
		jsonKey:     "done_visible_days",
		kind:        "int",
		description: "Days finished issues stay visible on the kanban board (1-365)",
		read: func(p *settingsProjectResp) (any, any, bool, string) {
			v := p.Settings.DoneVisibleDays
			if v <= 0 {
				v = 14
			}
			return v, 14, v == 14, strconv.Itoa(v)
		},
		parse: func(c *cli, _ string, raw string, hasVal bool) (any, error) {
			return c.parseIntRange(raw, hasVal, 1, 365, "done_visible_days")
		},
		effect: func(k string, p *settingsProjectResp) string {
			return fmt.Sprintf("Finished issues in %s will stay visible on the kanban board for %d days.", k, p.Settings.DoneVisibleDays)
		},
	},
	{
		key:         "default_status_id",
		jsonKey:     "default_status_id",
		kind:        "status",
		description: "Status where new issues start when none is given (ID or status name)",
		read: func(p *settingsProjectResp) (any, any, bool, string) {
			id := p.Settings.DefaultStatusID
			defID := defaultProjectStatusID(p)
			name := statusNameByID(p.Statuses, id)
			disp := strconv.FormatInt(id, 10)
			if name != "" {
				disp = fmt.Sprintf("%d (%s)", id, name)
			}
			return id, defID, defID != 0 && id == defID, disp
		},
		parse: func(c *cli, projectKey string, raw string, hasVal bool) (any, error) {
			raw = strings.TrimSpace(raw)
			if !hasVal || raw == "" {
				return nil, c.usage("default_status_id requires a status ID or status name")
			}
			if id, err := strconv.ParseInt(raw, 10, 64); err == nil {
				if id <= 0 {
					return nil, c.usage("default_status_id must be a positive status ID")
				}
				return id, nil
			}
			p, err := c.fetchProjectForSettings(projectKey)
			if err != nil {
				return nil, err
			}
			var matches []settingsStatus
			for _, st := range p.Statuses {
				if strings.EqualFold(st.Name, raw) {
					matches = append(matches, st)
				}
			}
			if len(matches) == 1 {
				return matches[0].ID, nil
			}
			var names []string
			for _, st := range p.Statuses {
				names = append(names, fmt.Sprintf("%s (%d)", st.Name, st.ID))
			}
			return nil, c.usage("unknown status %q in %s (available: %s)", raw, projectKey, strings.Join(names, ", "))
		},
		effect: func(k string, p *settingsProjectResp) string {
			id := p.Settings.DefaultStatusID
			if name := statusNameByID(p.Statuses, id); name != "" {
				return fmt.Sprintf("New issues in %s now start in %s (status %d).", k, name, id)
			}
			return fmt.Sprintf("Default status for %s is now %d.", k, id)
		},
	},
	{
		key:         "auto_estimate",
		jsonKey:     "auto_estimate",
		kind:        "bool",
		description: "Ask the AI estimate model for points on new issues",
		read:        boolReader(false, func(s *cliProjectSettings) bool { return s.AutoEstimate }),
		parse:       boolParser("auto_estimate", false),
		effect: func(k string, p *settingsProjectResp) string {
			if p.Settings.AutoEstimate {
				return fmt.Sprintf("Auto-estimate is on for %s: new issues will be estimated and unestimated issues will be backfilled.", k)
			}
			return fmt.Sprintf("Auto-estimate is off for %s: new issues will not be automatically estimated.", k)
		},
	},
	{
		key:         "auto_title",
		jsonKey:     "auto_title",
		kind:        "bool",
		description: "Have the AI title model shorten long titles on new issues",
		read:        boolReader(true, func(s *cliProjectSettings) bool { return s.AutoTitle }),
		parse:       boolParser("auto_title", false),
		effect: func(k string, p *settingsProjectResp) string {
			if p.Settings.AutoTitle {
				return fmt.Sprintf("Auto-title is on for %s: long new issue titles will be shortened into a title + description.", k)
			}
			return fmt.Sprintf("Auto-title is off for %s: new issue titles will be kept as written.", k)
		},
	},
	{
		key:         "auto_prep",
		jsonKey:     "auto_prep",
		kind:        "bool",
		description: "Prepare tasks at the front of the agent queue before an agent takes them",
		read:        boolReader(true, func(s *cliProjectSettings) bool { return s.AutoPrep }),
		parse:       boolParser("auto_prep", false),
		effect: func(k string, p *settingsProjectResp) string {
			if p.Settings.AutoPrep {
				return fmt.Sprintf("Auto-prep is on for %s: runners will prepare front-of-queue tasks before agents claim them.", k)
			}
			return fmt.Sprintf("Auto-prep is off for %s: tasks will not be pre-prepared before agents claim them.", k)
		},
	},
	{
		key:         "auto_relate",
		jsonKey:     "auto_relate",
		kind:        "bool",
		description: "Automatically link new issues to clearly related or blocking issues",
		read:        boolReader(false, func(s *cliProjectSettings) bool { return s.AutoRelate }),
		parse:       boolParser("auto_relate", false),
		effect: func(k string, p *settingsProjectResp) string {
			if p.Settings.AutoRelate {
				return fmt.Sprintf("Auto-relate is on for %s: new issues will be linked to matching or blocking issues.", k)
			}
			return fmt.Sprintf("Auto-relate is off for %s: new issues will not be automatically linked.", k)
		},
	},
	{
		key:         "audit_prs",
		jsonKey:     "audit_prs",
		kind:        "bool",
		description: "Queue model audits on opened and ready pull requests (critical/high findings hold merge)",
		read:        boolReader(false, func(s *cliProjectSettings) bool { return s.AuditPRs }),
		parse:       boolParser("audit_prs", false),
		effect: func(k string, p *settingsProjectResp) string {
			if p.Settings.AuditPRs {
				return fmt.Sprintf("PR audits are on for %s: opened and ready pull requests will be audited; critical and high findings hold merge.", k)
			}
			return fmt.Sprintf("PR audits are off for %s: new pull requests will not get initial audits (post-fix verification audits still run).", k)
		},
	},
	{
		key:         "ci_runners",
		jsonKey:     "ci_runners",
		kind:        "bool",
		description: "This project owns CI runners: file runner faults here as agent tasks",
		read:        boolReader(false, func(s *cliProjectSettings) bool { return s.CIRunners }),
		parse:       boolParser("ci_runners", false),
		effect: func(k string, p *settingsProjectResp) string {
			if p.Settings.CIRunners {
				return fmt.Sprintf("CI runner ownership is on for %s: unrecoverable runner faults on its forges will be filed here.", k)
			}
			return fmt.Sprintf("CI runner ownership is off for %s: runner faults will fall back to the failing repo's project.", k)
		},
	},
	{
		key:         "shared_setup",
		jsonKey:     "no_shared_setup",
		kind:        "bool",
		inverted:    true,
		description: "Publish shared agent setup instructions to this project's repos via auto-merging PRs",
		read:        boolReader(true, func(s *cliProjectSettings) bool { return !s.NoSharedSetup }),
		parse:       boolParser("shared_setup", true),
		effect: func(k string, p *settingsProjectResp) string {
			if p.Settings.NoSharedSetup {
				return fmt.Sprintf("Shared setup is off for %s: Agent setup will stop opening shared-instructions PRs on its repos (repos are still read).", k)
			}
			return fmt.Sprintf("Shared setup is on for %s: Agent setup will publish shared instructions to its repos.", k)
		},
	},
	{
		key:         "agent_instructions",
		jsonKey:     "no_agent_instructions",
		kind:        "bool",
		inverted:    true,
		description: "Deliver project and global agent instructions to sessions in this project's repos",
		read:        boolReader(true, func(s *cliProjectSettings) bool { return !s.NoAgentInstructions }),
		parse:       boolParser("agent_instructions", true),
		effect: func(k string, p *settingsProjectResp) string {
			if p.Settings.NoAgentInstructions {
				return fmt.Sprintf("Agent instructions are off for %s: its sessions receive no instructions (global or project); instructions are kept.", k)
			}
			return fmt.Sprintf("Agent instructions are on for %s: matching instructions will be delivered to new sessions and sub-agents.", k)
		},
	},
	{
		key:         "recurring_checks",
		jsonKey:     "no_recurring_checks",
		kind:        "bool",
		inverted:    true,
		description: "File a check task when the same kind of mistake recurs (3 times in 2 weeks)",
		read:        boolReader(true, func(s *cliProjectSettings) bool { return !s.NoRecurringChecks }),
		parse:       boolParser("recurring_checks", true),
		effect: func(k string, p *settingsProjectResp) string {
			if p.Settings.NoRecurringChecks {
				return fmt.Sprintf("Recurring mistake checks are off for %s: Waypoint will stop filing recurring-mistake tasks here.", k)
			}
			return fmt.Sprintf("Recurring mistake checks are on for %s: repeated mistakes here will be filed as check tasks.", k)
		},
	},
	{
		key:         "pr_overlap_reconcile",
		jsonKey:     "no_pr_overlap_reconcile",
		kind:        "bool",
		inverted:    true,
		description: "Detect overlapping/conflicting open PRs and run goal-aware reconciliation",
		read:        boolReader(true, func(s *cliProjectSettings) bool { return !s.NoPROverlapReconcile }),
		parse:       boolParser("pr_overlap_reconcile", true),
		effect: func(k string, p *settingsProjectResp) string {
			if p.Settings.NoPROverlapReconcile {
				return fmt.Sprintf("PR overlap reconciliation is off for %s: new overlap checks and reconciliation dispatches are skipped, and pre-push merge holds are released (post-push safety holds remain until resolved).", k)
			}
			return fmt.Sprintf("PR overlap reconciliation is on for %s: open PRs will be rechecked on PR events and the next 5-minute sweep, and existing pre-push holds resume.", k)
		},
	},
	{
		key:         "agents_paused",
		jsonKey:     "agents_paused",
		kind:        "bool",
		description: "Stop agents from taking new work in this project (existing claims stay theirs)",
		read:        boolReader(false, func(s *cliProjectSettings) bool { return s.AgentsPaused }),
		parse:       boolParser("agents_paused", false),
		effect: func(k string, p *settingsProjectResp) string {
			if p.Settings.AgentsPaused {
				return fmt.Sprintf("Agents are paused in %s: they take no new work here (work they already hold stays theirs).", k)
			}
			return fmt.Sprintf("Agents are resumed in %s: they can take new work here again.", k)
		},
	},
	{
		key:         "dev_env_url",
		jsonKey:     "dev_env_url",
		kind:        "string",
		clearable:   true,
		description: "Dev environment URL template with {name} (e.g. https://{name}.dev.example.com)",
		read: func(p *settingsProjectResp) (any, any, bool, string) {
			v := p.Settings.DevEnvURL
			return v, "", v == "", orDash(v)
		},
		parse: func(_ *cli, _ string, raw string, hasVal bool) (any, error) {
			if !hasVal {
				return "", nil
			}
			return strings.TrimSpace(raw), nil
		},
		effect: func(k string, p *settingsProjectResp) string {
			if p.Settings.DevEnvURL == "" {
				return fmt.Sprintf("Cleared dev_env_url for %s.", k)
			}
			return fmt.Sprintf("Dev environment URL template for %s is now %s.", k, p.Settings.DevEnvURL)
		},
	},
	{
		key:         "autopilot_prompt",
		jsonKey:     "autopilot_prompt",
		kind:        "string",
		clearable:   true,
		description: "Custom autopilot start prompt (empty inherits admin/default wording)",
		read: func(p *settingsProjectResp) (any, any, bool, string) {
			v := p.Settings.AutopilotPrompt
			if v == "" {
				return "", "", true, "(inherited)"
			}
			return v, "", false, v
		},
		parse: func(_ *cli, _ string, raw string, hasVal bool) (any, error) {
			if !hasVal {
				return "", nil
			}
			return raw, nil
		},
		effect: func(k string, p *settingsProjectResp) string {
			if p.Settings.AutopilotPrompt == "" {
				return fmt.Sprintf("Cleared autopilot_prompt for %s: it now inherits the admin/default wording.", k)
			}
			return fmt.Sprintf("Updated autopilot_prompt for %s.", k)
		},
	},
	{
		key:         "autopilot_done",
		jsonKey:     "autopilot_done",
		kind:        "string",
		clearable:   true,
		description: "Custom autopilot completion note (empty inherits admin/default wording)",
		read: func(p *settingsProjectResp) (any, any, bool, string) {
			v := p.Settings.AutopilotDone
			if v == "" {
				return "", "", true, "(inherited)"
			}
			return v, "", false, v
		},
		parse: func(_ *cli, _ string, raw string, hasVal bool) (any, error) {
			if !hasVal {
				return "", nil
			}
			return raw, nil
		},
		effect: func(k string, p *settingsProjectResp) string {
			if p.Settings.AutopilotDone == "" {
				return fmt.Sprintf("Cleared autopilot_done for %s: it now inherits the admin/default wording.", k)
			}
			return fmt.Sprintf("Updated autopilot_done for %s.", k)
		},
	},
	{
		key:         "stalled_jobs",
		jsonKey:     "stalled_jobs",
		kind:        "json",
		clearable:   true,
		description: "Override stalled-job timings as JSON (partial overlay on current/default policy, or \"default\" to inherit)",
		read: func(p *settingsProjectResp) (any, any, bool, string) {
			if p.Settings.StalledJobs == nil {
				return nil, nil, true, "(inherited)"
			}
			b, _ := json.Marshal(p.Settings.StalledJobs)
			return p.Settings.StalledJobs, nil, false, string(b)
		},
		parse: func(c *cli, projectKey string, raw string, hasVal bool) (any, error) {
			v := strings.TrimSpace(raw)
			if !hasVal || v == "" || strings.EqualFold(v, "default") || strings.EqualFold(v, "clear") || strings.EqualFold(v, "null") {
				return nil, nil
			}
			// Validate JSON syntax, trailing content, field names, and types
			// before making any network call.
			rawDec := json.NewDecoder(bytes.NewReader([]byte(v)))
			var rawFields map[string]json.RawMessage
			if err := rawDec.Decode(&rawFields); err != nil {
				return nil, c.usage("stalled_jobs must be a JSON object (e.g. '{\"min_age\":30,\"quiet\":15}') or \"default\": %v", err)
			}
			var extra any
			if err := rawDec.Decode(&extra); !errors.Is(err, io.EOF) {
				return nil, c.usage("stalled_jobs must be a single JSON object with no trailing content")
			}
			if rawFields == nil {
				return nil, nil
			}
			var parsed cliStallPolicy
			checkDec := json.NewDecoder(bytes.NewReader([]byte(v)))
			checkDec.DisallowUnknownFields()
			if err := checkDec.Decode(&parsed); err != nil {
				return nil, c.usage("stalled_jobs must be a JSON object (e.g. '{\"min_age\":30,\"quiet\":15}') or \"default\": %v", err)
			}
			// When the caller supplies all policy fields explicitly, send them
			// directly without a GET /stalled-jobs round-trip.
			provided := make(map[string]bool, len(rawFields))
			for k, val := range rawFields {
				if !bytes.Equal(bytes.TrimSpace(val), []byte("null")) {
					provided[strings.ToLower(k)] = true
				}
			}
			allProvided := true
			for _, fk := range cliStallPolicyKeys {
				if !provided[fk] {
					allProvided = false
					break
				}
			}
			if allProvided {
				return &parsed, nil
			}
			// Seed partial overlays from the project's effective stalled-jobs
			// policy (project override -> admin global policy -> built-in default)
			// so omitted fields inherit current/admin settings instead of zeroing.
			var eff struct {
				Policy cliStallPolicy `json:"policy"`
			}
			if err := c.do("GET", "/api/v1/projects/"+esc(projectKey)+"/stalled-jobs", nil, &eff); err != nil {
				return nil, fmt.Errorf("read current stalled_jobs policy: %w", err)
			}
			sp := eff.Policy
			dec := json.NewDecoder(bytes.NewReader([]byte(v)))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&sp); err != nil {
				return nil, c.usage("stalled_jobs must be a JSON object (e.g. '{\"min_age\":30,\"quiet\":15}') or \"default\": %v", err)
			}
			return &sp, nil
		},
		effect: func(k string, p *settingsProjectResp) string {
			if p.Settings.StalledJobs == nil {
				return fmt.Sprintf("Cleared stalled_jobs for %s: it now inherits the admin/default stall policy.", k)
			}
			b, _ := json.Marshal(p.Settings.StalledJobs)
			return fmt.Sprintf("Updated stalled_jobs policy for %s: %s", k, string(b))
		},
	},
}

func boolReader(def bool, get func(*cliProjectSettings) bool) func(*settingsProjectResp) (any, any, bool, string) {
	return func(p *settingsProjectResp) (any, any, bool, string) {
		v := get(&p.Settings)
		return v, def, v == def, fmtOnOff(v)
	}
}

func boolParser(name string, inverted bool) func(*cli, string, string, bool) (any, error) {
	return func(c *cli, _ string, raw string, hasVal bool) (any, error) {
		if !hasVal {
			return nil, c.usage("%s requires on or off", name)
		}
		v, ok := parseOnOff(raw)
		if !ok {
			return nil, c.usage("%s must be on or off (got %q)", name, raw)
		}
		if inverted {
			return !v, nil
		}
		return v, nil
	}
}

func parseOnOff(s string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "on", "true", "yes", "1":
		return true, true
	case "off", "false", "no", "0":
		return false, true
	default:
		return false, false
	}
}

func fmtOnOff(v bool) string {
	if v {
		return "on"
	}
	return "off"
}

func (c *cli) parseIntRange(raw string, hasVal bool, lo, hi int, name string) (any, error) {
	if !hasVal {
		return nil, c.usage("%s must be an integer from %d to %d", name, lo, hi)
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < lo || n > hi {
		return nil, c.usage("%s must be an integer from %d to %d", name, lo, hi)
	}
	return n, nil
}

func statusNameByID(statuses []settingsStatus, id int64) string {
	for _, st := range statuses {
		if st.ID == id {
			return st.Name
		}
	}
	return ""
}

func defaultProjectStatusID(p *settingsProjectResp) int64 {
	wantCat := "todo"
	if p.Settings.Mode == "sprints" {
		wantCat = "backlog"
	}
	for _, st := range p.Statuses {
		if st.Category == wantCat {
			return st.ID
		}
	}
	if len(p.Statuses) > 0 {
		return p.Statuses[0].ID
	}
	return 0
}

func clipOneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}

func normalizeSettingKey(raw string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(raw)), "-", "_")
}

// lookupCLISettingKey checks whether raw names a local CLI config key
// (either bare server|token|project|agent or prefixed with cli. / local.).
func lookupCLISettingKey(raw string) (string, bool) {
	k := strings.ToLower(strings.TrimSpace(raw))
	k = strings.TrimPrefix(k, "cli.")
	k = strings.TrimPrefix(k, "local.")
	for _, ck := range configKeys {
		if k == ck {
			return ck, true
		}
	}
	return "", false
}

// lookupProjectSetting finds a project setting by canonical name or API key.
// usedNegativeAPIKey is true when the caller passed a raw inverted `no_*` key.
func lookupProjectSetting(raw string) (def *projectSettingDef, usedNegativeAPIKey bool) {
	k := normalizeSettingKey(raw)
	for i := range projectSettingDefs {
		d := &projectSettingDefs[i]
		if k == d.key {
			return d, false
		}
		if d.inverted && k == d.jsonKey {
			return d, true
		}
	}
	return nil, false
}

func allSettingKeys() []string {
	keys := make([]string, 0, len(projectSettingDefs)+len(configKeys))
	for _, d := range projectSettingDefs {
		keys = append(keys, d.key)
	}
	keys = append(keys, configKeys...)
	return keys
}

func suggestSettingKey(raw string) string {
	k := normalizeSettingKey(raw)
	best, bestDist := "", 4
	for _, cand := range allSettingKeys() {
		if d := damerauLevenshtein(k, cand); d < bestDist {
			best, bestDist = cand, d
		}
	}
	return best
}

func addProjectFlag(fs *flag.FlagSet) *string {
	p := fs.String("project", "", "work in `PROJECT` (key, name or repo; wp help scope)")
	short(fs, "p", "project")
	return p
}

func (c *cli) resolveSettingsProject(projectFlag *string) (string, error) {
	sc, err := c.scopeFor(scopeFlags{project: projectFlag})
	if err != nil {
		return "", err
	}
	return sc.home()
}

func (c *cli) fetchProjectForSettings(key string) (*settingsProjectResp, error) {
	var p settingsProjectResp
	if err := c.do("GET", "/api/v1/projects/"+esc(key), nil, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

func buildSettingItem(d *projectSettingDef, p *settingsProjectResp) (settingItem, string) {
	val, def, isDef, disp := d.read(p)
	return settingItem{
		Key:         d.key,
		APIKey:      d.jsonKey,
		Value:       val,
		Default:     def,
		IsDefault:   isDef,
		Type:        d.kind,
		Description: d.description,
		Inverted:    d.inverted,
	}, disp
}

var settingsCmd = &command{
	name:    "settings",
	aliases: []string{"setting"},
	group:   "Setup",
	args:    "[ls | get KEY | set KEY [VALUE] | cli ...] [-p PROJECT]",
	summary: "show or change project and local CLI settings",
	about: `Show or change settings for a project (server-side, audited) or this local CLI.

Without a subcommand, lists all settings for the project in scope (including ones
at their default value), with a short description of each.

Negative API settings (no_*) use positive names here so on/off never reads
backwards (for example, pr_overlap_reconcile off sets no_pr_overlap_reconcile=true).
Changing one project setting leaves all others untouched and writes an audit entry.

Local CLI keys (server, token, project, agent in config.json) work both via
"wp settings cli" and directly via "wp settings get|set KEY".`,
	examples: []string{
		"wp settings",
		"wp settings -p WP --json",
		"wp settings get pr_overlap_reconcile",
		"wp settings set pr_overlap_reconcile off -p WP",
		"wp settings set agent_instructions off -p WP",
		"wp settings cli",
		"wp settings set project WP",
	},
}

var settingsCLICmd = &command{
	name:    "cli",
	aliases: []string{"local", "config"},
	args:    "[get KEY | set KEY [VALUE]]",
	summary: "show or change local CLI settings (config.json)",
	about: `Local CLI settings live in config.json in your config directory (WAYPOINT_CONFIG_DIR).
Keys:
  server   the Waypoint URL (changing it forgets the token)
  token    the API token (wp auth login sets it)
  project  default project outside git repos
  agent    provider/model sent with every request; defaults to the agent
           you run inside; "none" means you're a person
No arguments shows them all.`,
	examples: []string{"wp settings cli", "wp settings cli set project WP", "wp settings cli get server"},
	run:      configShow,
}

func init() {
	settingsCmd.run = settingsLs
	settingsCLICmd.subs = []*command{
		{name: "get", aliases: []string{"show", "view"}, args: "KEY", summary: "print one local CLI setting", examples: []string{"wp settings cli get project"}, run: configGet},
		{name: "set", aliases: []string{"edit"}, args: "KEY [VALUE]", summary: "change a local CLI setting (no VALUE clears it)", examples: []string{"wp settings cli set project WP"}, run: configSet},
		{name: "server", args: "URL", summary: "set the server (same as set server URL)", hidden: true,
			run: func(c *cli, args []string) error { return configSet(c, append([]string{"server"}, args...)) }},
	}
	settingsCmd.subs = []*command{
		{name: "ls", aliases: []string{"list", "show"}, args: "[-p PROJECT]", summary: "list all settings for a project with defaults and descriptions",
			examples: []string{"wp settings ls", "wp settings ls -p WP --json"}, run: settingsLs},
		{name: "get", aliases: []string{"read", "view"}, args: "KEY [-p PROJECT]", summary: "show one project or local CLI setting",
			examples: []string{"wp settings get pr_overlap_reconcile", "wp settings get server"}, run: settingsGet},
		{name: "set", aliases: []string{"edit", "update"}, args: "KEY [VALUE] [-p PROJECT]", summary: "change one project or local CLI setting",
			examples: []string{"wp settings set pr_overlap_reconcile off", "wp settings set sprint_days 7 -p WP", "wp settings set project WP"}, run: settingsSet},
		settingsCLICmd,
	}
}

func settingsLs(c *cli, args []string) error {
	fs := c.flags()
	projFlag := addProjectFlag(fs)
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 1 {
		if _, ok := lookupCLISettingKey(pos[0]); ok {
			return settingsGet(c, args)
		}
		if d, _ := lookupProjectSetting(pos[0]); d != nil {
			return settingsGet(c, args)
		}
		if hint := suggestSettingKey(pos[0]); hint != "" {
			return c.usage("unknown settings command or key %q; did you mean %q?", pos[0], hint)
		}
		return c.unknownSubcommand(settingsCmd, pos[0], "")
	}
	if len(pos) > 1 {
		return c.usage("unexpected arguments %q (use: wp settings [ls | get KEY | set KEY VALUE | cli])", strings.Join(pos, " "))
	}

	key, err := c.resolveSettingsProject(projFlag)
	if err != nil {
		return err
	}
	p, err := c.fetchProjectForSettings(key)
	if err != nil {
		return err
	}

	items := make([]settingItem, 0, len(projectSettingDefs))
	displays := make([]string, 0, len(projectSettingDefs))
	keyWidth, valWidth := 0, 0
	for i := range projectSettingDefs {
		d := &projectSettingDefs[i]
		item, disp := buildSettingItem(d, p)
		items = append(items, item)
		valStr := clipOneLine(disp, 48)
		if item.IsDefault {
			valStr += " (default)"
		}
		displays = append(displays, valStr)
		if len(item.Key) > keyWidth {
			keyWidth = len(item.Key)
		}
		if len(valStr) > valWidth {
			valWidth = len(valStr)
		}
	}

	if c.asJSON {
		return c.emitValue(map[string]any{
			"project":  p.Key,
			"name":     p.Name,
			"settings": items,
			"cli":      c.cliConfigPayload(),
		})
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Settings for %s (%s):\n\n", p.Key, p.Name)
	for i, item := range items {
		fmt.Fprintf(&b, "  %-*s  %-*s  %s\n", keyWidth, item.Key, valWidth, displays[i], item.Description)
	}
	fmt.Fprintf(&b, "\nLocal CLI settings (wp settings cli): server=%s  project=%s  agent=%s\n",
		orDash(c.server()), orDash(c.cfg.Project), orDash(c.agentHeader()))
	c.print(b.String())
	return nil
}

func settingsGet(c *cli, args []string) error {
	fs := c.flags()
	projFlag := addProjectFlag(fs)
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return c.usage("expected one setting KEY (run wp settings to list them)")
	}
	rawKey := pos[0]
	if cliKey, ok := lookupCLISettingKey(rawKey); ok {
		if projFlag != nil && *projFlag != "" {
			return c.usage("%q is a local CLI setting, not a project setting (omit -p)", cliKey)
		}
		return c.emitCLIGet(cliKey)
	}

	def, usedNeg := lookupProjectSetting(rawKey)
	if def == nil {
		if hint := suggestSettingKey(rawKey); hint != "" {
			return c.usage("unknown setting %q; did you mean %q? (run wp settings to list all)", rawKey, hint)
		}
		return c.usage("unknown setting %q (run wp settings to list all)", rawKey)
	}

	key, err := c.resolveSettingsProject(projFlag)
	if err != nil {
		return err
	}
	p, err := c.fetchProjectForSettings(key)
	if err != nil {
		return err
	}
	item, disp := buildSettingItem(def, p)
	if c.asJSON {
		return c.emitValue(struct {
			Scope   string `json:"scope"`
			Project string `json:"project"`
			settingItem
		}{
			Scope:       "project",
			Project:     p.Key,
			settingItem: item,
		})
	}

	var b strings.Builder
	defNote := ""
	if item.IsDefault {
		defNote = " (default)"
	}
	fmt.Fprintf(&b, "%s = %s%s\n", item.Key, disp, defNote)
	fmt.Fprintf(&b, "  %s\n", item.Description)
	if usedNeg {
		rawBool, _ := item.Value.(bool)
		fmt.Fprintf(&b, "  (stored in API as %s=%t; use %q with on/off to change it)\n", item.APIKey, !rawBool, item.Key)
	}
	c.print(b.String())
	return nil
}

func settingsSet(c *cli, args []string) error {
	fs := c.flags()
	projFlag := addProjectFlag(fs)
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	var rawKey, rawVal string
	hasVal := false
	switch len(pos) {
	case 1:
		if k, v, ok := strings.Cut(pos[0], "="); ok {
			rawKey, rawVal, hasVal = k, v, true
		} else {
			rawKey = pos[0]
		}
	case 2:
		rawKey, rawVal, hasVal = pos[0], pos[1], true
	default:
		return c.usage("expected KEY [VALUE] (e.g. wp settings set pr_overlap_reconcile off)")
	}

	if cliKey, ok := lookupCLISettingKey(rawKey); ok {
		if projFlag != nil && *projFlag != "" {
			return c.usage("%q is a local CLI setting, not a project setting (omit -p)", cliKey)
		}
		return c.setConfig(cliKey, rawVal)
	}

	def, usedNeg := lookupProjectSetting(rawKey)
	if def == nil {
		if hint := suggestSettingKey(rawKey); hint != "" {
			return c.usage("unknown setting %q; did you mean %q? (run wp settings to list all)", rawKey, hint)
		}
		return c.usage("unknown setting %q (run wp settings to list all)", rawKey)
	}
	if usedNeg {
		return c.usage("%q is stored inverted in the API; use \"wp settings set %s off\" to disable or \"wp settings set %s on\" to enable", def.jsonKey, def.key, def.key)
	}
	if !hasVal && !def.clearable {
		return c.usage("%s requires a value", def.key)
	}

	projectKey, err := c.resolveSettingsProject(projFlag)
	if err != nil {
		return err
	}
	apiVal, err := def.parse(c, projectKey, rawVal, hasVal)
	if err != nil {
		return err
	}

	raw, err := c.call("PATCH", "/api/v1/projects/"+esc(projectKey), map[string]any{
		"settings": map[string]any{def.jsonKey: apiVal},
	})
	if err != nil {
		return err
	}
	var updated settingsProjectResp
	if err := json.Unmarshal(raw, &updated); err != nil {
		return err
	}
	item, _ := buildSettingItem(def, &updated)
	effect := def.effect(updated.Key, &updated)

	if c.asJSON {
		return c.emitValue(struct {
			Scope   string `json:"scope"`
			Project string `json:"project"`
			settingItem
			Effect   string             `json:"effect"`
			Settings cliProjectSettings `json:"settings"`
		}{
			Scope:       "project",
			Project:     updated.Key,
			settingItem: item,
			Effect:      effect,
			Settings:    updated.Settings,
		})
	}
	c.println(effect)
	return nil
}

func (c *cli) cliConfigPayload() map[string]any {
	return map[string]any{
		"config_path": filepath.Join(c.dir, "config.json"),
		"server":      c.server(),
		"token":       maskTokenJSON(c.token()),
		"token_set":   c.token() != "",
		"project":     c.cfg.Project,
		"agent":       c.agentHeader(),
	}
}

func (c *cli) emitCLIGet(key string) error {
	v, err := c.getConfig(key)
	if err != nil {
		return err
	}
	if c.asJSON {
		out := map[string]any{
			"scope":       "cli",
			"key":         key,
			"value":       v,
			"config_path": filepath.Join(c.dir, "config.json"),
		}
		if key == "token" {
			out["value"] = maskTokenJSON(v)
			out["token_set"] = v != ""
		}
		return c.emitValue(out)
	}
	c.println(v)
	return nil
}
