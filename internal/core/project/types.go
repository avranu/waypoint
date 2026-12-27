// Package project is projects, their workflow statuses, labels, memberships,
// looks, settings and project-scoped configuration types (Sprint, StallPolicy).
// It imports only kernel, users and leaf utility packages (lazyre); what it
// needs from domains above it arrives as Hooks (WP-ADR151).
package project

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// Event kinds emitted by the project domain.
const (
	EvCreated  = "project.created"
	EvUpdated  = "project.updated"
	EvMember   = "project.member_changed"
	EvRepoHook = "project.repo_hook"
)

// RoleNames maps numeric project roles to their wire/database names.
var RoleNames = map[int]string{
	kernel.RoleNone:   "",
	kernel.RoleViewer: "viewer",
	kernel.RoleEditor: "editor",
	kernel.RoleOwner:  "owner",
}

// RoleFromName resolves a project role name ("viewer", "editor", "owner") to
// its numeric constant.
func RoleFromName(n string) (int, bool) {
	for k, v := range RoleNames {
		if v == n && k != kernel.RoleNone {
			return k, true
		}
	}
	return 0, false
}

// Status categories. Every status belongs to one; categories drive the
// board, the backlog, reports and "is this done?" logic.
const (
	CatBacklog    = "backlog"
	CatTodo       = "todo"
	CatInProgress = "in_progress"
	CatDone       = "done"
	CatCanceled   = "canceled"
)

// Categories lists every valid status category in workflow order.
var Categories = []string{CatBacklog, CatTodo, CatInProgress, CatDone, CatCanceled}

// ValidCategory reports whether c is a recognised status category.
func ValidCategory(c string) bool {
	return slices.Contains(Categories, c)
}

// IsClosed reports whether a category counts as finished work.
func IsClosed(cat string) bool { return cat == CatDone || cat == CatCanceled }

// Sprint is a time-boxed set of issues.
type Sprint struct {
	ID              int64      `json:"id"`
	ProjectID       int64      `json:"project_id"`
	Name            string     `json:"name"`
	Goal            string     `json:"goal"`
	State           string     `json:"state"` // planned, active, closed
	StartDate       *string    `json:"start_date"`
	EndDate         *string    `json:"end_date"`
	StartedAt       *time.Time `json:"started_at"`
	ClosedAt        *time.Time `json:"closed_at"`
	CommittedPoints *float64   `json:"committed_points"`
	CompletedPoints *float64   `json:"completed_points"`
	IssueCount      int        `json:"issue_count"`
	OpenCount       int        `json:"open_count"`
	Points          float64    `json:"points"`
	DonePoints      float64    `json:"done_points"`
}

// StallPolicy is when a session is told that its background job has made
// no progress. Times are minutes.
type StallPolicy struct {
	// Off: sessions aren't told; runners still report, so the spells are
	// kept for the figures.
	Off bool `json:"off"`
	// MinAge: jobs younger than this aren't told about.
	MinAge int `json:"min_age"`
	// Quiet: no progress this long is a stall. The person's floor: the
	// evidence may make it longer for a kind of job (Fixed turns that off),
	// never shorter.
	Quiet int `json:"quiet"`
	// SkipTimeout: a job whose whole command runs under a timeout shorter
	// than this ends soon enough by itself; 0 skips none.
	SkipTimeout int `json:"skip_timeout"`
	// Early: when the session is about to be kept warm anyway (a keep-warm
	// ping is due), a job quiet this long is told about then, in place of
	// the ping, rather than after its cache cools. 0: never early.
	Early int `json:"early"`
	// ColdWake: a session whose cache is cold is woken once its job has made
	// no progress this long; until then the notice waits for its next turn.
	// 0: a cold session is never woken for it.
	ColdWake int `json:"cold_wake"`
	// Fixed: use these times as they are; the evidence doesn't lengthen the
	// quiet time or stop cold wakes.
	Fixed bool `json:"fixed"`
}

// DefaultStallPolicy is the policy until someone sets one: WP-605's times
// (30 minutes old, 15 quiet, timeouts under an hour skipped), told early in
// place of a keep-warm ping from 10 quiet minutes, and a cold session woken
// after an hour without progress.
var DefaultStallPolicy = StallPolicy{MinAge: 30, Quiet: 15, SkipTimeout: 60, Early: 10, ColdWake: 60}

// stallFloorMin is the least time a runner waits before it reports a quiet job
// (cmd/wp stallFloor): no setting can be shorter.
const (
	stallFloorMin = 5
	stallMaxMin   = 24 * 60
)

// Validate checks that a StallPolicy's minute bounds are valid.
func (p *StallPolicy) Validate() error {
	in := func(v, lo int) bool { return v >= lo && v <= stallMaxMin }
	switch {
	case !in(p.MinAge, stallFloorMin):
		return kernel.Invalid("a job's age before it is looked at must be %d-%d minutes", stallFloorMin, stallMaxMin)
	case !in(p.Quiet, stallFloorMin):
		return kernel.Invalid("the time without progress must be %d-%d minutes", stallFloorMin, stallMaxMin)
	case !in(p.SkipTimeout, 0):
		return kernel.Invalid("the timeout that skips a job must be 0-%d minutes", stallMaxMin)
	case p.Early != 0 && (p.Early < stallFloorMin || p.Early > p.Quiet):
		return kernel.Invalid("telling early needs %d minutes without progress at least, and no more than the stall time (%d); 0 turns it off", stallFloorMin, p.Quiet)
	case p.ColdWake != 0 && (p.ColdWake < p.Quiet || p.ColdWake > stallMaxMin):
		return kernel.Invalid("waking a cold session needs at least the stall time (%d minutes), at most %d; 0 turns it off", p.Quiet, stallMaxMin)
	}
	return nil
}

// Describe says a policy in a few words, for the audit log.
func (p *StallPolicy) Describe() string {
	if p.Off {
		return "off"
	}
	parts := []string{
		"jobs " + MinText(p.MinAge) + " old",
		MinText(p.Quiet) + " without progress",
	}
	if p.SkipTimeout > 0 {
		parts = append(parts, "timeouts under "+MinText(p.SkipTimeout)+" skipped")
	}
	if p.Early > 0 {
		parts = append(parts, "early from "+MinText(p.Early)+" in place of a keep-warm ping")
	}
	if p.ColdWake > 0 {
		parts = append(parts, "cold sessions woken after "+MinText(p.ColdWake))
	} else {
		parts = append(parts, "cold sessions never woken")
	}
	if p.Fixed {
		parts = append(parts, "times fixed")
	}
	return strings.Join(parts, ", ")
}

// MinText formats a duration in minutes as "N min" or whole hours ("1 h", "2 h").
func MinText(m int) string {
	if m%60 == 0 && m >= 60 {
		if m == 60 {
			return "1 h"
		}
		return strconv.Itoa(m/60) + " h"
	}
	return strconv.Itoa(m) + " min"
}

const maxAutopilotText = 4000

// cleanAutopilotText tidies one part of autopilot's wording and checks it
// (matching autopilot_text.go:cleanAutopilotText).
func cleanAutopilotText(v, what, def string) (string, error) {
	v = strings.TrimSpace(strings.ReplaceAll(v, "\r\n", "\n"))
	switch {
	case len(v) > maxAutopilotText:
		return "", kernel.Invalid("autopilot's %s can be at most %d characters", what, maxAutopilotText)
	case v == def:
		return "", nil
	case what == "prompt" && v != "" && !strings.Contains(v, "{key}") && !strings.Contains(v, "{next}"):
		return "", kernel.Invalid("autopilot's prompt needs {key} or {next}, or the session isn't told its task")
	}
	return v, nil
}

// validEnvURL accepts "" or an http(s) URL with a host
// (matching environments.go:validEnvURL).
func validEnvURL(what, raw string) error {
	if raw == "" {
		return nil
	}
	if len(raw) > 2000 {
		return kernel.Invalid("%s is too long", what)
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return kernel.Invalid("%s must be an http or https address", what)
	}
	return nil
}

// validDevEnvURL checks a project's dev environment pattern.
func validDevEnvURL(pattern string) error {
	if pattern == "" {
		return nil
	}
	if !strings.Contains(pattern, "{name}") {
		return kernel.Invalid("the dev environment address needs {name} in it, like https://{name}.dev.example.com")
	}
	return validEnvURL("the dev environment address", strings.ReplaceAll(pattern, "{name}", "x"))
}

// repoNamespace splits group/sub/name into the namespace and the name
// (matching forge_gitlab.go:repoNamespace).
func repoNamespace(repo string) (ns, name string) {
	i := strings.LastIndexByte(repo, '/')
	if i < 0 {
		return "", repo
	}
	return repo[:i], repo[i+1:]
}

// Settings are per-project behaviors with sensible defaults.
type Settings struct {
	// Mode is "kanban" (continuous flow) or "sprints".
	Mode string `json:"mode"`
	// SprintDays is the default length of a new sprint.
	SprintDays int `json:"sprint_days"`
	// VelocityWeeks is how many recent weeks forecasts average over.
	VelocityWeeks int `json:"velocity_weeks"`
	// DefaultPoints is assumed for unestimated issues in forecasts; 0 means
	// use the average of estimated issues.
	DefaultPoints float64 `json:"default_points"`
	// DoneVisibleDays keeps recently finished issues on the kanban board.
	DoneVisibleDays int `json:"done_visible_days"`
	// DefaultStatusID is where new issues start when no status is given.
	DefaultStatusID int64 `json:"default_status_id"`
	// AutoEstimate asks the AI estimate model for points on new issues.
	AutoEstimate bool `json:"auto_estimate"`
	// AutoTitle has the AI title model write a short title for a new issue
	// whose title is long text, and keeps the text as the description (WP-67).
	AutoTitle bool `json:"auto_title"`
	// AutoPrep has runners and a free model prepare the tasks at the front
	// of the agent queue before an agent takes them (WP-212, WP-ADR8).
	AutoPrep bool `json:"auto_prep"`
	// AutoRelate links new issues to clearly related ones: the same title,
	// much the same words, or a dependency the text states (WP-296).
	AutoRelate bool `json:"auto_relate"`
	// AuditPRs has an audit (WP-ADR20) asked for when an agent's or an
	// editor's pull request opens and when it is marked ready at a head no
	// audit has read; its findings become the babysitter's work and the
	// worst hold the merge (WP-355). Even when AuditPRs is off, active
	// projects still auto-queue verifying follow-up audits for agent-marked
	// fixes on earlier heads and unchecked post-fix review blocks (WP-2274).
	AuditPRs bool `json:"audit_prs"`
	// CIRunners: this project owns the CI runners (of the forges its repos
	// are on): a runner fault Waypoint can't re-run away is filed here as a
	// task for agents (WP-589).
	CIRunners bool `json:"ci_runners,omitempty"`
	// NoSharedSetup turns off Agent setup's automatic pull requests on the
	// project's repos (WP-ADR44 §6): the shared instructions aren't
	// published to them. Its repos are still read and shown.
	NoSharedSetup bool `json:"no_shared_setup,omitempty"`
	// NoAgentInstructions turns off agent instructions for the project's
	// sessions (ADR146): neither its own nor the ones for every project are
	// added to their context.
	NoAgentInstructions bool `json:"no_agent_instructions,omitempty"`
	// NoRecurringChecks stops Waypoint filing a task when a kind of mistake
	// keeps coming up here (WP-710).
	NoRecurringChecks bool `json:"no_recurring_checks,omitempty"`
	// NoPROverlapReconcile turns off proactive PR overlap/conflict detection
	// and goal-aware architectural reconciliation for this project's repos (WP-2565).
	NoPROverlapReconcile bool `json:"no_pr_overlap_reconcile,omitempty"`
	// AgentsPaused stops agents taking new work in the project (WP-D15);
	// work they hold stays theirs.
	AgentsPaused bool `json:"agents_paused"`
	// DevEnvURL is where this project's dev environments live, with {name}
	// for the environment's name: https://{name}.dev.example.com (WP-D19).
	DevEnvURL string `json:"dev_env_url,omitempty"`
	// AutopilotPrompt and AutopilotDone word autopilot in this project
	// (WP-308): the prompt it pastes into a session it starts on a task, and
	// the note at the Stop that finished one. Empty: the admins' wording
	// (Admin → AI), else the default.
	AutopilotPrompt string `json:"autopilot_prompt,omitempty"`
	AutopilotDone   string `json:"autopilot_done,omitempty"`
	// StalledJobs is when sessions in this project are told that a
	// background job stopped making progress (WP-1045); nil: the admins'
	// policy, else the default.
	StalledJobs *StallPolicy `json:"stalled_jobs,omitempty"`
}

func (p *Settings) validate() error {
	switch {
	case p.Mode != "" && p.Mode != "kanban" && p.Mode != "sprints":
		return kernel.Invalid("mode must be kanban or sprints")
	case p.SprintDays < 0 || p.SprintDays > 90:
		return kernel.Invalid("sprint length must be 1-90 days")
	case p.VelocityWeeks < 0 || p.VelocityWeeks > 52:
		return kernel.Invalid("velocity window must be 1-52 weeks")
	case p.DoneVisibleDays < 0 || p.DoneVisibleDays > 365:
		return kernel.Invalid("done issues can stay visible for 1-365 days")
	case math.IsNaN(p.DefaultPoints) || math.IsInf(p.DefaultPoints, 0) || p.DefaultPoints < 0 || p.DefaultPoints > 1000:
		return kernel.Invalid("default points must be 0-1000")
	}
	for _, part := range []struct {
		v    *string
		what string
	}{{&p.AutopilotPrompt, "prompt"}, {&p.AutopilotDone, "note"}} {
		v, err := cleanAutopilotText(*part.v, part.what, "")
		if err != nil {
			return err
		}
		*part.v = v
	}
	if p.StalledJobs != nil {
		if err := p.StalledJobs.Validate(); err != nil {
			return err
		}
	}
	return validDevEnvURL(p.DevEnvURL)
}

func (p *Settings) fill() {
	if p.Mode != "sprints" {
		p.Mode = "kanban"
	}
	if p.SprintDays <= 0 {
		p.SprintDays = 14
	}
	if p.VelocityWeeks <= 0 {
		p.VelocityWeeks = 6
	}
	if p.DoneVisibleDays <= 0 {
		p.DoneVisibleDays = 14
	}
}

// Project is a collection of issues with its own statuses, labels and style.
type Project struct {
	ID          int64    `json:"id"`
	Key         string   `json:"key"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Color       string   `json:"color"`
	Icon        string   `json:"icon"`
	Background  string   `json:"background"`
	Archived    bool     `json:"archived"`
	Settings    Settings `json:"settings"`
	// Look says who chose the icon, colour and background: auto (nobody yet),
	// generated (an AI model), custom (a person) or plain (reset to default).
	Look string `json:"look"`
	// ParentID nests projects (an organisation's repos under it, say).
	ParentID  *int64    `json:"parent_id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// Role is the actor's role: owner, editor, viewer, or "guest" when they
	// only see issues shared with them.
	Role       string `json:"role"`
	OpenIssues int    `json:"open_issues"`
	// ActiveAt is the last change to the project or any of its issues
	// (project lists only), for sorting by recent use.
	ActiveAt *time.Time `json:"active_at,omitempty"`
	// MatchedBy says how FindProjects matched it: key, name, repo,
	// repo_name, or sub-project (under a project that matched).
	MatchedBy string    `json:"matched_by,omitempty"`
	Statuses  []Status  `json:"statuses,omitempty"`
	Labels    []Label   `json:"labels,omitempty"`
	Members   []Member  `json:"members,omitempty"`
	Sprints   []*Sprint `json:"sprints,omitempty"`
}

// Status is a workflow state within a project.
type Status struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Category string `json:"category"`
	Color    string `json:"color"`
	Position int    `json:"position"`
}

// Label tags issues within a project.
type Label struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Color string `json:"color"`
}

// Member is a user's role in a project.
type Member struct {
	User kernel.UserRef `json:"user"`
	Role string         `json:"role"`
}

// TagUse is a tag name and how many issues (open or closed) carry it.
type TagUse struct {
	Name  string `json:"name"`
	Color string `json:"color"`
	Count int    `json:"count"`
}

// Input creates or edits a project.
type Input struct {
	Key         *string   `json:"key"`
	Name        *string   `json:"name"`
	Description *string   `json:"description"`
	Color       *string   `json:"color"`
	Icon        *string   `json:"icon"`
	Background  *string   `json:"background"`
	Archived    *bool     `json:"archived"`
	Settings    *Settings `json:"settings"`
	// Parent nests the project under another (a key); null or "" un-nests.
	Parent       kernel.Opt[string] `json:"parent"`
	settingsJSON json.RawMessage
}

func (in *Input) UnmarshalJSON(b []byte) error {
	type plain Input
	var raw struct {
		plain
		Settings json.RawMessage `json:"settings"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return err
	}
	*in = Input(raw.plain)
	if len(raw.Settings) > 0 && string(raw.Settings) != "null" {
		var st Settings
		if err := strictUnmarshal(raw.Settings, &st); err != nil {
			return fmt.Errorf("settings: %w", err)
		}
		in.Settings, in.settingsJSON = &st, raw.Settings
	}
	return nil
}

func strictUnmarshal(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// StatusInput creates or edits a status.
type StatusInput struct {
	Name     *string `json:"name"`
	Category *string `json:"category"`
	Color    *string `json:"color"`
	Position *int    `json:"position"`
}

// LabelInput creates or edits a label.
type LabelInput struct {
	Name  *string `json:"name"`
	Color *string `json:"color"`
}

// DefaultTags are created in every new project (migration 0011 gave them
// to projects made before this existed).
var DefaultTags = []Label{{Name: "ui", Color: "#0ea5e9"}, {Name: "backend", Color: "#64748b"}}

// DefaultStatuses are what every new project starts with.
var DefaultStatuses = []Status{
	{Name: "Backlog", Category: CatBacklog, Color: "#94a3b8"},
	{Name: "To Do", Category: CatTodo, Color: "#64748b"},
	{Name: "In Progress", Category: CatInProgress, Color: "#3b82f6"},
	{Name: "In Review", Category: CatInProgress, Color: "#a855f7"},
	{Name: "Done", Category: CatDone, Color: "#22c55e"},
	{Name: "Won't Do", Category: CatCanceled, Color: "#78716c"},
}

var (
	keyRE   = lazyre.New(`^[A-Z][A-Z0-9]{1,9}$`)
	colorRE = lazyre.New(`^#[0-9a-fA-F]{6}$`)
)

// SuggestKey derives a project key from a name: initials for multi-word
// names, otherwise the first letters.
func SuggestKey(name string) string {
	words := strings.FieldsFunc(name, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	var b strings.Builder
	if len(words) >= 2 {
		for _, w := range words {
			if r := []rune(w)[0]; r < 128 {
				b.WriteRune(unicode.ToUpper(r))
			}
			if b.Len() >= 5 {
				break
			}
		}
	} else if len(words) == 1 {
		for _, r := range words[0] {
			if r < 128 {
				b.WriteRune(unicode.ToUpper(r))
			}
			if b.Len() >= 4 {
				break
			}
		}
	}
	k := b.String()
	for len(k) > 0 && !unicode.IsLetter(rune(k[0])) {
		k = k[1:]
	}
	if len(k) < 2 {
		k = (k + "PRJ")[:3]
	}
	return k
}
