package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

var reportHealthCmd = &command{
	name:    "health",
	args:    "[-p PROJECT] [--days 7]",
	summary: "deterministic project health snapshot, baseline deltas, anomalies, and collector errors",
	about: `Captures a deterministic point-in-time health snapshot for a project: CI backlog
and latency, unacknowledged problems and stalled collectors, duplicate dispatch/PRs,
stranded work, adversarial review liveness, open/stale requests, disk/DB/memory
headroom, usage/compactions, backlog staleness, and periodic reviewer heartbeats,
compared against the most recent completed periodic review baseline.`,
	examples: []string{
		"wp report health",
		"wp report health -p WP --days 14",
		"wp report health --json",
	},
	run: cmdReportHealth,
}

var healthReviewCmd = &command{
	name:    "health-review",
	aliases: []string{"periodic-review", "health-reviews"},
	group:   "Reports",
	args:    "SUBCOMMAND [FLAGS]",
	summary: "configure, trigger, and inspect scheduled periodic project health reviews",
	about: `Manage Waypoint's daily, weekly, and monthly periodic health reviews: inspect
schedules and heartbeats, toggle or customize checks and cadences, trigger a
manual review run, list past runs, and inspect findings and coverage verification.`,
	examples: []string{
		"wp health-review status",
		"wp health-review config --enable --cadence daily --at 07:00",
		"wp health-review run --cadence daily",
		"wp health-review ls -n 10",
		"wp health-review show 42",
	},
	subs: []*command{
		{
			name:     "status",
			args:     "[-p PROJECT]",
			summary:  "show periodic review status, model chain, schedules, next runs, and heartbeats",
			examples: []string{"wp health-review status", "wp health-review status -p WP --json"},
			run:      cmdHealthReviewStatus,
		},
		{
			name:    "config",
			args:    "[-p PROJECT] [--enable|--disable] [--cadence C ...] [--check ID ...] [--add-check ID ...] [--remove-check ID] [--model CLI/MODEL] ...",
			summary: "view or update periodic review schedules, checks, models, and filing settings",
			about: `Without edit flags, prints the project's current periodic review configuration
and all configured checks. With edit flags, reads the current config, applies
the requested changes, and saves it via PUT. --on/--off act on the check
named by --check or --add-check when there is one, and otherwise on the
--cadence schedule.`,
			examples: []string{
				"wp health-review config",
				"wp health-review config --enable --timezone America/Chicago",
				"wp health-review config --cadence daily --on --at 07:30 --wake-on-change",
				"wp health-review config --check ci_backlog --off",
				`wp health-review config --add-check dep_drift --title "Dependency drift" --cadence weekly --check-prompt "Check outdated deps"`,
				"wp health-review config --remove-check dep_drift",
			},
			run: cmdHealthReviewConfig,
		},
		{
			name:     "run",
			args:     "[-p PROJECT] [--cadence daily|weekly|monthly]",
			summary:  "trigger an immediate manual periodic health review run",
			examples: []string{"wp health-review run", "wp health-review run --cadence weekly", "wp health-review run -p WP --json"},
			run:      cmdHealthReviewRun,
		},
		{
			name:     "ls",
			aliases:  []string{"list"},
			args:     "[-p PROJECT] [--cadence daily|weekly|monthly] [-n 20]",
			summary:  "list recent periodic health review runs",
			examples: []string{"wp health-review ls", "wp health-review ls --cadence daily -n 10"},
			run:      cmdHealthReviewLs,
		},
		{
			name:     "show",
			aliases:  []string{"view"},
			args:     "ID",
			summary:  "show full details, ranked findings, coverage verification, and deltas for one run",
			examples: []string{"wp health-review show 42", "wp health-review show #42 --json"},
			run:      cmdHealthReviewShow,
		},
		{
			name:     "cancel",
			args:     "ID",
			summary:  "cancel an active periodic health review run",
			examples: []string{"wp health-review cancel 42"},
			run:      cmdHealthReviewCancel,
		},
	},
}

func (c *cli) resolveHealthReviewProject(project string) (string, error) {
	p := strings.TrimSpace(project)
	sc, err := c.scopeFor(scopeFlags{project: &p})
	if err != nil {
		return "", err
	}
	return sc.home()
}

func parseRunIDArg(c *cli, pos []string) (int64, error) {
	if len(pos) != 1 {
		return 0, c.usage("give one run ID (from wp health-review ls)")
	}
	raw := strings.TrimPrefix(strings.TrimSpace(pos[0]), "#")
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, c.usage("%q is not a valid run ID", pos[0])
	}
	return id, nil
}

func cmdReportHealth(c *cli, args []string) error {
	fs := c.flags()
	project := fs.String("project", "", "in `PROJECT` (key, name or repo; default this repo's)")
	short(fs, "p", "project")
	days := fs.Int("days", 7, "`N`: look-back window in days (1..90)")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("unexpected %q", joinArgs(pos))
	}
	if *days < 1 || *days > 90 {
		return c.usage("--days must be between 1 and 90")
	}
	home, err := c.resolveHealthReviewProject(*project)
	if err != nil {
		return err
	}
	q := url.Values{"days": {strconv.Itoa(*days)}}
	if !c.asJSON {
		q.Set("format", "text")
	}
	raw, err := c.call("GET", "/api/v1/projects/"+esc(home)+"/periodic-reviews/snapshot?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	return c.emit(raw, func() string { return string(raw) })
}

func cmdHealthReviewStatus(c *cli, args []string) error {
	fs := c.flags()
	project := fs.String("project", "", "in `PROJECT` (key, name or repo; default this repo's)")
	short(fs, "p", "project")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("unexpected %q", joinArgs(pos))
	}
	home, err := c.resolveHealthReviewProject(*project)
	if err != nil {
		return err
	}
	raw, err := c.call("GET", "/api/v1/projects/"+esc(home)+"/periodic-reviews/config", nil)
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var view core.PeriodicReviewConfigView
		if err := json.Unmarshal(raw, &view); err != nil {
			return string(raw)
		}
		return formatHealthReviewStatus(view, false)
	})
}

func cmdHealthReviewConfig(c *cli, args []string) error {
	fs := c.flags()
	project := fs.String("project", "", "in `PROJECT` (key, name or repo; default this repo's)")
	short(fs, "p", "project")

	enable := fs.Bool("enable", false, "enable scheduled periodic reviews for this project")
	disable := fs.Bool("disable", false, "disable scheduled periodic reviews for this project")

	cadence := fs.String("cadence", "", "`CADENCE`: daily, weekly, or monthly")
	on := fs.Bool("on", false, "turn on the check named by --check or --add-check, else the --cadence schedule")
	off := fs.Bool("off", false, "turn off the check named by --check or --add-check (adding it disabled), else the --cadence schedule")
	at := fs.String("at", "", "`HH:MM`: schedule time for --cadence (00:00..23:59)")
	weekday := fs.Int("weekday", -1, "`0-6`: day of week for --cadence weekly (0=Sun..6=Sat)")
	monthDay := fs.Int("month-day", 0, "`1-28`: day of month for --cadence monthly")
	wakeOnChange := fs.Bool("wake-on-change", false, "skip LLM run when snapshot has no anomalies or significant deltas")
	alwaysRun := fs.Bool("always-run", false, "always invoke the reviewer LLM for --cadence")
	triageOnQuiet := fs.Bool("triage-on-quiet", false, "run a free gateway model to check quiet snapshots for subtle anomalies for --cadence")
	noTriageOnQuiet := fs.Bool("no-triage-on-quiet", false, "do not call a free triage model on quiet snapshots for --cadence")
	extraPrompt := fs.String("extra-prompt", "", "`TEXT`: extra focus instructions for --cadence")

	checkID := fs.String("check", "", "`ID`: edit an existing check by ID")
	checkCadence := fs.String("check-cadence", "", "`CADENCE`: set cadence for --check or --add-check (daily|weekly|monthly)")
	checkPrompt := fs.String("check-prompt", "", "`TEXT`: set prompt for --check or --add-check")
	addCheckID := fs.String("add-check", "", "`ID`: add a new custom check")
	title := fs.String("title", "", "`TEXT`: title for --add-check or --check")
	removeCheckID := fs.String("remove-check", "", "`ID`: remove a custom check")

	model := fs.String("model", "", "`CLI/MODEL`: primary reviewer model (e.g. antigravity/gemini-4-neon)")
	effort := fs.String("effort", "", "`LEVEL`: primary reviewer reasoning effort (e.g. high)")
	verifyCov := fs.Bool("verify-coverage", false, "enable Haiku coverage verification after each run")
	noVerifyCov := fs.Bool("no-verify-coverage", false, "disable coverage verification")
	autoTasks := fs.Bool("auto-tasks", false, "allow periodic reviewer to auto-file Waypoint tasks")
	noAutoTasks := fs.Bool("no-auto-tasks", false, "disallow auto-filing Waypoint tasks")
	autoReqs := fs.Bool("auto-requests", false, "allow periodic reviewer to auto-file human requests")
	noAutoReqs := fs.Bool("no-auto-requests", false, "disallow auto-filing human requests")
	autoFix := fs.Bool("auto-fix", false, "allow waking supervisor to auto-fix safely reversible operational issues")
	noAutoFix := fs.Bool("no-auto-fix", false, "disallow automatic remediation by the waking supervisor")
	allowSWAutoFile := fs.Bool("allow-server-wide-auto-file", false, "let reviews that read admin-only server-wide telemetry file items anyone in the project can read (an admin's choice)")
	noSWAutoFile := fs.Bool("no-server-wide-auto-file", false, "keep reviews that read server-wide telemetry read-only: they report to admins and file nothing")
	incidentTrigger := fs.Bool("incident-trigger", false, "automatically wake an out-of-band review when merge-line, babysitter, or audit stalls occur")
	noIncidentTrigger := fs.Bool("no-incident-trigger", false, "disable automatic out-of-band incident reviews on operational stalls")
	incidentCooldown := fs.Int("incident-cooldown", 0, "`MINUTES`: base cooldown before re-triggering an unchanged stall fingerprint (5-1440)")
	timezone := fs.String("timezone", "", "`TZ`: IANA time zone (e.g. UTC, America/Chicago)")

	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("unexpected %q", joinArgs(pos))
	}

	visited := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })

	if *enable && *disable {
		return c.usage("--enable and --disable cannot be used together")
	}
	if *on && *off {
		return c.usage("--on and --off cannot be used together")
	}
	if *wakeOnChange && *alwaysRun {
		return c.usage("--wake-on-change and --always-run cannot be used together")
	}
	if *triageOnQuiet && *noTriageOnQuiet {
		return c.usage("--triage-on-quiet and --no-triage-on-quiet cannot be used together")
	}
	if *verifyCov && *noVerifyCov {
		return c.usage("--verify-coverage and --no-verify-coverage cannot be used together")
	}
	if *autoTasks && *noAutoTasks {
		return c.usage("--auto-tasks and --no-auto-tasks cannot be used together")
	}
	if *autoReqs && *noAutoReqs {
		return c.usage("--auto-requests and --no-auto-requests cannot be used together")
	}
	if *autoFix && *noAutoFix {
		return c.usage("--auto-fix and --no-auto-fix cannot be used together")
	}
	if *allowSWAutoFile && *noSWAutoFile {
		return c.usage("--allow-server-wide-auto-file and --no-server-wide-auto-file cannot be used together")
	}
	if *incidentTrigger && *noIncidentTrigger {
		return c.usage("--incident-trigger and --no-incident-trigger cannot be used together")
	}
	if *checkID != "" && *addCheckID != "" {
		return c.usage("--check and --add-check cannot be used together")
	}
	if *addCheckID != "" && *removeCheckID != "" {
		return c.usage("--add-check and --remove-check cannot be used together")
	}

	home, err := c.resolveHealthReviewProject(*project)
	if err != nil {
		return err
	}

	raw, err := c.call("GET", "/api/v1/projects/"+esc(home)+"/periodic-reviews/config", nil)
	if err != nil {
		return err
	}
	var view core.PeriodicReviewConfigView
	if err := json.Unmarshal(raw, &view); err != nil {
		return fmt.Errorf("decode config: %w", err)
	}
	cfg := view.Config
	modified := false

	if *enable {
		cfg.Enabled = true
		modified = true
	}
	if *disable {
		cfg.Enabled = false
		modified = true
	}
	if visited["timezone"] {
		cfg.TimeZone = strings.TrimSpace(*timezone)
		modified = true
	}
	if visited["model"] {
		cliName, modelName, ok := strings.Cut(strings.TrimSpace(*model), "/")
		cliName = strings.TrimSpace(cliName)
		modelName = strings.TrimSpace(modelName)
		if !ok || cliName == "" || modelName == "" {
			return c.usage("--model must be CLI/MODEL (for example antigravity/gemini-4-neon)")
		}
		cfg.Model.CLI = cliName
		cfg.Model.Model = modelName
		modified = true
	}
	if visited["effort"] {
		cfg.Model.Effort = strings.TrimSpace(*effort)
		modified = true
	}
	if *verifyCov {
		cfg.VerifyCoverage = true
		modified = true
	}
	if *noVerifyCov {
		cfg.VerifyCoverage = false
		modified = true
	}
	if *autoTasks {
		cfg.AutoFileTasks = true
		modified = true
	}
	if *noAutoTasks {
		cfg.AutoFileTasks = false
		modified = true
	}
	if *autoReqs {
		cfg.AutoFileRequests = true
		modified = true
	}
	if *noAutoReqs {
		cfg.AutoFileRequests = false
		modified = true
	}
	if *autoFix {
		cfg.AutoFixSafe = true
		modified = true
	}
	if *noAutoFix {
		cfg.AutoFixSafe = false
		modified = true
	}
	if *allowSWAutoFile {
		cfg.AllowServerWideAutoFile = true
		modified = true
	}
	if *noSWAutoFile {
		cfg.AllowServerWideAutoFile = false
		modified = true
	}
	if *incidentTrigger {
		cfg.IncidentTrigger.Enabled = true
		modified = true
	}
	if *noIncidentTrigger {
		cfg.IncidentTrigger.Enabled = false
		modified = true
	}
	if visited["incident-cooldown"] {
		if *incidentCooldown < 5 || *incidentCooldown > 1440 {
			return c.usage("--incident-cooldown must be between 5 and 1440 minutes")
		}
		cfg.IncidentTrigger.CooldownMinutes = *incidentCooldown
		modified = true
	}

	if *addCheckID != "" {
		id := strings.TrimSpace(*addCheckID)
		cad := strings.ToLower(strings.TrimSpace(*checkCadence))
		if cad == "" {
			cad = strings.ToLower(strings.TrimSpace(*cadence))
		}
		if !core.ValidPeriodicReviewCadence(cad) {
			return c.usage("--add-check requires --cadence (or --check-cadence) set to daily, weekly, or monthly")
		}
		t := strings.TrimSpace(*title)
		if t == "" {
			return c.usage("--add-check requires --title")
		}
		pr := strings.TrimSpace(*checkPrompt)
		if pr == "" {
			return c.usage("--add-check requires --check-prompt")
		}
		for _, ch := range cfg.Checks {
			if ch.ID == id {
				return fmt.Errorf("check %q already exists; use --check %s to edit it", id, id)
			}
		}
		// --on/--off name the check being added, never a schedule.
		cfg.Checks = append(cfg.Checks, core.PeriodicReviewCheckConfig{
			ID:      id,
			Title:   t,
			Cadence: cad,
			Enabled: !*off,
			Prompt:  pr,
			Builtin: false,
		})
		modified = true
	}

	if *removeCheckID != "" {
		id := strings.TrimSpace(*removeCheckID)
		idx := slices.IndexFunc(cfg.Checks, func(ch core.PeriodicReviewCheckConfig) bool { return ch.ID == id })
		if idx < 0 {
			return fmt.Errorf("no check with id %q", id)
		}
		if cfg.Checks[idx].Builtin {
			return fmt.Errorf("check %q is built-in and cannot be removed; disable it with --check %s --off", id, id)
		}
		cfg.Checks = slices.Delete(cfg.Checks, idx, idx+1)
		modified = true
	}

	if *checkID != "" {
		id := strings.TrimSpace(*checkID)
		idx := slices.IndexFunc(cfg.Checks, func(ch core.PeriodicReviewCheckConfig) bool { return ch.ID == id })
		if idx < 0 {
			return fmt.Errorf("no check with id %q", id)
		}
		// --on/--off name this check, never a schedule (as with --add-check).
		if *on {
			cfg.Checks[idx].Enabled = true
			modified = true
		}
		if *off {
			cfg.Checks[idx].Enabled = false
			modified = true
		}
		if visited["check-cadence"] {
			cad := strings.ToLower(strings.TrimSpace(*checkCadence))
			if !core.ValidPeriodicReviewCadence(cad) {
				return c.usage("--check-cadence must be daily, weekly, or monthly")
			}
			cfg.Checks[idx].Cadence = cad
			modified = true
		}
		if visited["check-prompt"] {
			cfg.Checks[idx].Prompt = strings.TrimSpace(*checkPrompt)
			modified = true
		}
		if visited["title"] {
			cfg.Checks[idx].Title = strings.TrimSpace(*title)
			modified = true
		}
	} else if *addCheckID == "" {
		if visited["check-cadence"] || visited["check-prompt"] || visited["title"] {
			return c.usage("--check-cadence, --check-prompt, and --title require --check or --add-check")
		}
	}

	hasSchedFlags := visited["at"] || visited["weekday"] || visited["month-day"] || *wakeOnChange || *alwaysRun || *triageOnQuiet || *noTriageOnQuiet || visited["extra-prompt"]
	if hasSchedFlags && strings.TrimSpace(*cadence) == "" {
		return c.usage("schedule flags (--at, --weekday, --month-day, --wake-on-change, --always-run, --triage-on-quiet, --no-triage-on-quiet, --extra-prompt) require --cadence")
	}
	if (*on || *off) && *checkID == "" && *addCheckID == "" && strings.TrimSpace(*cadence) == "" {
		return c.usage("--on/--off requires --cadence or --check")
	}

	// --on/--off turn a schedule on or off only when no check is named: with
	// --check or --add-check they are the check's, and --cadence then only
	// carries schedule flags (or, for --add-check, the check's cadence).
	checkNamed := *checkID != "" || *addCheckID != ""
	if cad := strings.ToLower(strings.TrimSpace(*cadence)); cad != "" && !core.ValidPeriodicReviewCadence(cad) {
		return c.usage("--cadence must be daily, weekly, or monthly")
	}
	if strings.TrimSpace(*cadence) != "" && (!checkNamed || hasSchedFlags) {
		cad := strings.ToLower(strings.TrimSpace(*cadence))
		var sched *core.PeriodicReviewCadenceSchedule
		switch cad {
		case core.PeriodicCadenceDaily:
			sched = &cfg.Daily
		case core.PeriodicCadenceWeekly:
			sched = &cfg.Weekly
		case core.PeriodicCadenceMonthly:
			sched = &cfg.Monthly
		}
		if !checkNamed {
			if *on {
				sched.Enabled = true
				modified = true
			}
			if *off {
				sched.Enabled = false
				modified = true
			}
		}
		if visited["at"] {
			sched.At = strings.TrimSpace(*at)
			modified = true
		}
		if visited["weekday"] {
			if cad != core.PeriodicCadenceWeekly {
				return c.usage("--weekday only applies to --cadence weekly")
			}
			if *weekday < 0 || *weekday > 6 {
				return c.usage("--weekday must be between 0 (Sunday) and 6 (Saturday)")
			}
			sched.Weekday = *weekday
			modified = true
		}
		if visited["month-day"] {
			if cad != core.PeriodicCadenceMonthly {
				return c.usage("--month-day only applies to --cadence monthly")
			}
			if *monthDay < 1 || *monthDay > 28 {
				return c.usage("--month-day must be between 1 and 28")
			}
			sched.MonthDay = *monthDay
			modified = true
		}
		if *wakeOnChange {
			sched.WakeOnlyOnChange = true
			modified = true
		}
		if *alwaysRun {
			sched.WakeOnlyOnChange = false
			modified = true
		}
		if *triageOnQuiet {
			sched.TriageOnQuiet = true
			modified = true
		}
		if *noTriageOnQuiet {
			sched.TriageOnQuiet = false
			modified = true
		}
		if visited["extra-prompt"] {
			sched.ExtraPrompt = *extraPrompt
			modified = true
		}
	}

	if !modified {
		return c.emit(raw, func() string { return formatHealthReviewStatus(view, true) })
	}

	updatedRaw, err := c.call("PUT", "/api/v1/projects/"+esc(home)+"/periodic-reviews/config", cfg)
	if err != nil {
		return err
	}
	return c.emit(updatedRaw, func() string {
		var updated core.PeriodicReviewConfigView
		if err := json.Unmarshal(updatedRaw, &updated); err != nil {
			return string(updatedRaw)
		}
		return formatHealthReviewStatus(updated, true)
	})
}

func cmdHealthReviewRun(c *cli, args []string) error {
	fs := c.flags()
	project := fs.String("project", "", "in `PROJECT` (key, name or repo; default this repo's)")
	short(fs, "p", "project")
	cadence := fs.String("cadence", core.PeriodicCadenceDaily, "`CADENCE`: daily, weekly, or monthly")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("unexpected %q", joinArgs(pos))
	}
	cad := strings.ToLower(strings.TrimSpace(*cadence))
	if !core.ValidPeriodicReviewCadence(cad) {
		return c.usage("--cadence must be daily, weekly, or monthly")
	}
	home, err := c.resolveHealthReviewProject(*project)
	if err != nil {
		return err
	}
	raw, err := c.call("POST", "/api/v1/projects/"+esc(home)+"/periodic-reviews/runs", map[string]string{"cadence": cad})
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var run core.PeriodicReviewRun
		if err := json.Unmarshal(raw, &run); err != nil {
			return string(raw)
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Triggered periodic health review #%d (%s %s %s)\n", run.ID, run.ProjectKey, run.Cadence, run.PeriodKey)
		fmt.Fprintf(&b, "  status: %s\n", run.Status)
		if run.Model != "" {
			fmt.Fprintf(&b, "  model:  %s\n", run.Model)
		}
		anomalies := 0
		if run.Snapshot != nil {
			anomalies = len(run.Snapshot.Anomalies)
		}
		fmt.Fprintf(&b, "  anomalies: %d\n", anomalies)
		if run.Error != "" {
			fmt.Fprintf(&b, "  error:  %s\n", run.Error)
		}
		return b.String()
	})
}

func cmdHealthReviewLs(c *cli, args []string) error {
	fs := c.flags()
	project := fs.String("project", "", "in `PROJECT` (key, name or repo; default this repo's)")
	short(fs, "p", "project")
	cadence := fs.String("cadence", "", "`CADENCE`: filter by daily, weekly, or monthly")
	limit := fs.Int("limit", 20, "`N`: maximum runs to list (1..200)")
	short(fs, "n", "limit")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("unexpected %q", joinArgs(pos))
	}
	if *limit < 1 || *limit > 200 {
		return c.usage("--limit must be between 1 and 200")
	}
	cad := strings.ToLower(strings.TrimSpace(*cadence))
	if cad != "" && !core.ValidPeriodicReviewCadence(cad) {
		return c.usage("--cadence must be daily, weekly, or monthly")
	}
	home, err := c.resolveHealthReviewProject(*project)
	if err != nil {
		return err
	}
	q := url.Values{"limit": {strconv.Itoa(*limit)}}
	setIf(q, "cadence", cad)
	raw, err := c.call("GET", "/api/v1/projects/"+esc(home)+"/periodic-reviews/runs?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var runs []core.PeriodicReviewRunSummary
		if err := json.Unmarshal(raw, &runs); err != nil {
			return string(raw)
		}
		return formatHealthReviewRunsTable(runs)
	})
}

func cmdHealthReviewShow(c *cli, args []string) error {
	fs := c.flags()
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	id, err := parseRunIDArg(c, pos)
	if err != nil {
		return err
	}
	raw, err := c.call("GET", fmt.Sprintf("/api/v1/periodic-reviews/runs/%d", id), nil)
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var run core.PeriodicReviewRun
		if err := json.Unmarshal(raw, &run); err != nil {
			return string(raw)
		}
		return formatHealthReviewRunDetail(run)
	})
}

func cmdHealthReviewCancel(c *cli, args []string) error {
	fs := c.flags()
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	id, err := parseRunIDArg(c, pos)
	if err != nil {
		return err
	}
	raw, err := c.call("POST", fmt.Sprintf("/api/v1/periodic-reviews/runs/%d/cancel", id), nil)
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		var run core.PeriodicReviewRun
		if err := json.Unmarshal(raw, &run); err != nil {
			return string(raw)
		}
		return fmt.Sprintf("Run #%d (%s %s): %s", run.ID, run.ProjectKey, run.Cadence, run.Status)
	})
}

func formatPeriodicModelDisplay(m core.PeriodicReviewModelChoice) string {
	cli := strings.ToLower(strings.TrimSpace(m.CLI))
	model := strings.TrimSpace(m.Model)
	eff := strings.ToLower(strings.TrimSpace(m.Effort))
	var base string
	switch {
	case cli != "" && model != "":
		base = cli + "/" + model
	case cli != "":
		base = cli
	case model != "":
		base = model
	default:
		def := core.DefaultPeriodicReviewConfig().Model
		base = def.CLI + "/" + def.Model
		if eff == "" {
			eff = def.Effort
		}
	}
	if eff != "" {
		return base + " (effort=" + eff + ")"
	}
	return base
}

func formatHealthReviewStatus(view core.PeriodicReviewConfigView, includeChecks bool) string {
	var b strings.Builder
	cfg := view.Config
	state := "disabled"
	if cfg.Enabled {
		state = "enabled"
	}
	fmt.Fprintf(&b, "Periodic health reviews for %s: %s (timezone: %s)\n", view.ProjectKey, state, cfg.TimeZone)
	if cfg.Repo != "" {
		fmt.Fprintf(&b, "  repo:            %s\n", cfg.Repo)
	}
	fmt.Fprintf(&b, "  primary model:   %s\n", formatPeriodicModelDisplay(cfg.Model))
	if len(cfg.FallbackModels) > 0 {
		fbs := make([]string, 0, len(cfg.FallbackModels))
		for _, fb := range cfg.FallbackModels {
			fbs = append(fbs, formatPeriodicModelDisplay(fb))
		}
		fmt.Fprintf(&b, "  fallback models: %s\n", strings.Join(fbs, ", "))
	} else {
		b.WriteString("  fallback models: none\n")
	}
	if cfg.VerifyCoverage {
		fmt.Fprintf(&b, "  coverage verify: enabled (%s)\n", formatPeriodicModelDisplay(cfg.VerifyModel))
	} else {
		b.WriteString("  coverage verify: disabled\n")
	}
	fmt.Fprintf(&b, "  auto-filing:     tasks=%s, requests=%s, auto-fix=%s, server-wide-file=%s\n",
		periodicOnOff(cfg.AutoFileTasks), periodicOnOff(cfg.AutoFileRequests),
		periodicOnOff(cfg.AutoFixSafe), periodicOnOff(cfg.AllowServerWideAutoFile))
	fmt.Fprintf(&b, "  incident wake:   %s (cooldown=%dm, min-gap=%dm, max-per-day=%d)\n",
		periodicOnOff(cfg.IncidentTrigger.Enabled), cfg.IncidentTrigger.CooldownMinutes,
		cfg.IncidentTrigger.MinGapMinutes, cfg.IncidentTrigger.MaxPerDay)

	b.WriteString("\nSchedules:\n")
	tw := tabwriter.NewWriter(&b, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "  CADENCE\tSTATE\tWHEN\tMODE\tCHECKS\tNEXT RUN")
	for _, cad := range []string{core.PeriodicCadenceDaily, core.PeriodicCadenceWeekly, core.PeriodicCadenceMonthly} {
		sched := cfg.ScheduleFor(cad)
		enabledCnt, totalCnt := countCadenceChecks(cfg.Checks, cad)
		when := formatScheduleWhen(cad, sched)
		mode := "always-run"
		if sched.WakeOnlyOnChange {
			mode = "wake-on-change"
			if sched.TriageOnQuiet {
				mode = "wake-on-change+triage"
			}
		}
		nextStr := "-"
		if view.NextRuns != nil {
			if nt := view.NextRuns[cad]; nt != nil && !nt.IsZero() {
				nextStr = nt.UTC().Format("2006-01-02 15:04Z")
			}
		}
		_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%d/%d\t%s\n", cad, periodicOnOff(sched.Enabled), when, mode, enabledCnt, totalCnt, nextStr)
	}
	_ = tw.Flush()

	for _, cad := range []string{core.PeriodicCadenceDaily, core.PeriodicCadenceWeekly, core.PeriodicCadenceMonthly} {
		if extra := strings.TrimSpace(cfg.ScheduleFor(cad).ExtraPrompt); extra != "" {
			fmt.Fprintf(&b, "  %s extra prompt: %s\n", cad, extra)
		}
	}

	if len(view.Heartbeat) > 0 {
		b.WriteString("\nHeartbeats:\n")
		htw := tabwriter.NewWriter(&b, 0, 2, 2, ' ', 0)
		_, _ = fmt.Fprintln(htw, "  CADENCE\tHEALTH\tLAST STATUS\tLAST RUN\tLAST SUCCESS")
		for _, hb := range view.Heartbeat {
			health := "ok"
			switch {
			case !hb.Enabled:
				health = "disabled"
			case hb.Overdue:
				health = "OVERDUE"
			case hb.LastRunAt == nil:
				health = "never-run"
			}
			lastStatus := hb.LastStatus
			if lastStatus == "" {
				lastStatus = "-"
			}
			lastRun := "-"
			if hb.LastRunAt != nil && !hb.LastRunAt.IsZero() {
				lastRun = hb.LastRunAt.UTC().Format("2006-01-02 15:04Z")
			}
			lastSucc := "-"
			if hb.LastSuccessAt != nil && !hb.LastSuccessAt.IsZero() {
				lastSucc = hb.LastSuccessAt.UTC().Format("2006-01-02 15:04Z")
			}
			_, _ = fmt.Fprintf(htw, "  %s\t%s\t%s\t%s\t%s\n", hb.Cadence, health, lastStatus, lastRun, lastSucc)
		}
		_ = htw.Flush()
	}

	if includeChecks && len(cfg.Checks) > 0 {
		b.WriteString("\nChecks:\n")
		ctw := tabwriter.NewWriter(&b, 0, 2, 2, ' ', 0)
		_, _ = fmt.Fprintln(ctw, "  ID\tCADENCE\tSTATE\tKIND\tTITLE")
		for _, ch := range cfg.Checks {
			kind := "custom"
			if ch.Builtin {
				kind = "builtin"
			}
			_, _ = fmt.Fprintf(ctw, "  %s\t%s\t%s\t%s\t%s\n", ch.ID, ch.Cadence, periodicOnOff(ch.Enabled), kind, ch.Title)
		}
		_ = ctw.Flush()
	}

	return b.String()
}

func formatHealthReviewRunsTable(runs []core.PeriodicReviewRunSummary) string {
	if len(runs) == 0 {
		return "No periodic health review runs found.\n"
	}
	var b strings.Builder
	tw := tabwriter.NewWriter(&b, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ID\tCADENCE\tPERIOD\tSTATUS\tMODEL\tFINDINGS\tFILED\tCOVERAGE\tPAGE\tSTARTED")
	for _, r := range runs {
		model := r.Model
		if model == "" {
			model = "-"
		}
		filed := formatFiledCounts(len(r.FiledIssues), len(r.FiledRequests))
		cov := formatCoverageBadge(r)
		findings := strconv.Itoa(r.FindingsCount)
		if r.ReportWithheld {
			findings, filed, cov = "withheld", "-", "-"
		}
		page := r.PageCode
		if page == "" {
			page = "-"
		}
		started := r.StartedAt.UTC().Format("2006-01-02 15:04Z")
		_, _ = fmt.Fprintf(tw, "#%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			r.ID, r.Cadence, r.PeriodKey, r.Status, model, findings, filed, cov, page, started)
	}
	_ = tw.Flush()
	return b.String()
}

func formatCoverageBadge(r core.PeriodicReviewRunSummary) string {
	if r.CoverageTotal > 0 {
		return fmt.Sprintf("%d/%d", r.CoverageChecked, r.CoverageTotal)
	}
	if r.CoveragePct != nil {
		return fmt.Sprintf("%.0f%%", *r.CoveragePct)
	}
	if r.CoverageVerified != nil {
		if *r.CoverageVerified {
			return "ok"
		}
		return "miss"
	}
	return "-"
}

func formatFiledCounts(issues, requests int) string {
	total := issues + requests
	if total == 0 {
		return "0"
	}
	var parts []string
	if issues > 0 {
		parts = append(parts, fmt.Sprintf("%dt", issues))
	}
	if requests > 0 {
		parts = append(parts, fmt.Sprintf("%dr", requests))
	}
	return fmt.Sprintf("%d (%s)", total, strings.Join(parts, ","))
}

func formatHealthReviewRunDetail(run core.PeriodicReviewRun) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Periodic Health Review #%d — %s (%s, %s)\n", run.ID, run.ProjectKey, run.Cadence, run.PeriodKey)
	fmt.Fprintf(&b, "  status:  %s (trigger: %s)\n", run.Status, run.TriggerKind)
	if run.Model != "" {
		fmt.Fprintf(&b, "  model:   %s\n", run.Model)
	}
	if run.PageCode != "" {
		fmt.Fprintf(&b, "  page:    %s\n", run.PageCode)
	}
	fmt.Fprintf(&b, "  started: %s\n", run.StartedAt.UTC().Format("2006-01-02 15:04:05Z"))
	if run.FinishedAt != nil && !run.FinishedAt.IsZero() {
		dur := run.FinishedAt.Sub(run.StartedAt).Round(time.Second)
		fmt.Fprintf(&b, "  ended:   %s (%s)\n", run.FinishedAt.UTC().Format("2006-01-02 15:04:05Z"), dur)
	}
	if run.Error != "" {
		fmt.Fprintf(&b, "  error:   %s\n", run.Error)
	}

	// Executive summary.
	switch {
	case run.Report != nil && strings.TrimSpace(run.Report.Summary) != "":
		b.WriteString("\nSummary")
		if run.Report.OverallStatus != "" {
			fmt.Fprintf(&b, " [%s]", run.Report.OverallStatus)
		}
		b.WriteString(":\n")
		b.WriteString("  " + strings.TrimSpace(run.Report.Summary) + "\n")
	case run.ReportWithheld:
		b.WriteString("\nThis review used server-wide telemetry: only instance admins can read its report.\n")
	case strings.TrimSpace(run.ReportText) != "":
		b.WriteString("\nSummary:\n")
		b.WriteString("  " + strings.TrimSpace(run.ReportText) + "\n")
	}

	// Ranked findings.
	if run.Report != nil && len(run.Report.Findings) > 0 {
		findings := slices.Clone(run.Report.Findings)
		slices.SortStableFunc(findings, func(a, c core.PeriodicReviewFinding) int {
			if d := periodicSeverityRank(a.Severity) - periodicSeverityRank(c.Severity); d != 0 {
				return d
			}
			return strings.Compare(a.CheckID, c.CheckID)
		})
		fmt.Fprintf(&b, "\nFindings (%d):\n", len(findings))
		for i, f := range findings {
			tags := []string{strings.ToUpper(f.Severity), "conf=" + f.Confidence, f.Recurrence}
			if f.FiledKey != "" {
				tags = append(tags, "filed="+f.FiledKey)
			}
			if f.NeedsHumanDecision {
				tags = append(tags, "needs-human")
			}
			fmt.Fprintf(&b, "  %d. [%s] (%s) %s\n", i+1, strings.Join(tags, " | "), f.CheckID, f.Title)
			if strings.TrimSpace(f.Summary) != "" {
				fmt.Fprintf(&b, "     %s\n", strings.TrimSpace(f.Summary))
			}
			if strings.TrimSpace(f.Evidence) != "" {
				fmt.Fprintf(&b, "     evidence: %s\n", strings.TrimSpace(f.Evidence))
			}
			if strings.TrimSpace(f.RecommendedAction) != "" {
				fmt.Fprintf(&b, "     action:   %s\n", strings.TrimSpace(f.RecommendedAction))
			}
		}
	}

	// Filed items.
	filed := collectUniqueFiledItems(run)
	if len(filed) > 0 {
		fmt.Fprintf(&b, "\nFiled Items (%d):\n", len(filed))
		for _, fi := range filed {
			line := fmt.Sprintf("  - [%s] %s: %s", fi.Kind, fi.Key, fi.Title)
			if fi.Reason != "" {
				line += " (" + fi.Reason + ")"
			}
			b.WriteString(line + "\n")
		}
	}

	// Fixes the reviewer made itself.
	if run.Report != nil && len(run.Report.AutoFixes) > 0 {
		fmt.Fprintf(&b, "\nAutomatic Fixes (%d):\n", len(run.Report.AutoFixes))
		for _, fx := range run.Report.AutoFixes {
			line := fmt.Sprintf("  - [%s] %s %s", fx.Outcome, fx.Action, fx.Target)
			if fx.Detail != "" {
				line += ": " + fx.Detail
			}
			b.WriteString(line + "\n")
		}
	}

	// Deterministic graduations.
	if run.Report != nil && len(run.Report.DeterministicGraduations) > 0 {
		fmt.Fprintf(&b, "\nDeterministic Graduation Ideas (%d):\n", len(run.Report.DeterministicGraduations))
		for _, g := range run.Report.DeterministicGraduations {
			meta := ""
			if g.CheckID != "" && g.Source != "" {
				meta = fmt.Sprintf(" (%s / %s)", g.CheckID, g.Source)
			} else if g.CheckID != "" {
				meta = fmt.Sprintf(" (%s)", g.CheckID)
			} else if g.Source != "" {
				meta = fmt.Sprintf(" (%s)", g.Source)
			}
			fmt.Fprintf(&b, "  - %s%s: %s\n", g.Title, meta, g.Description)
		}
	}

	// Creative observations.
	if run.Report != nil && len(run.Report.CreativeObservations) > 0 {
		fmt.Fprintf(&b, "\nCreative Observations (%d):\n", len(run.Report.CreativeObservations))
		for _, obs := range run.Report.CreativeObservations {
			fmt.Fprintf(&b, "  - %s\n", obs)
		}
	}

	// Haiku coverage verification table.
	if run.Verification != nil {
		v := run.Verification
		total := len(v.Checks)
		if sum := v.CheckedCount + v.PartialCount + v.MissedCount; sum > total {
			total = sum
		}
		fmt.Fprintf(&b, "\nCoverage Verification (%d/%d verified, %d partial, %d missed — %.0f%%):\n",
			v.CheckedCount, total, v.PartialCount, v.MissedCount, v.CoveragePct)
		if strings.TrimSpace(v.Summary) != "" {
			fmt.Fprintf(&b, "  %s\n", strings.TrimSpace(v.Summary))
		}
		if len(v.Checks) > 0 {
			vtw := tabwriter.NewWriter(&b, 0, 2, 2, ' ', 0)
			_, _ = fmt.Fprintln(vtw, "  CHECK\tSTATUS\tEVIDENCE")
			for _, ch := range v.Checks {
				_, _ = fmt.Fprintf(vtw, "  %s\t%s\t%s\n", ch.CheckID, ch.Status, ch.Evidence)
			}
			_ = vtw.Flush()
		}
	}

	// Deterministic deltas.
	if run.Delta != nil && (run.Delta.HasBaseline || len(run.Delta.Metrics) > 0 || len(run.Delta.NewAnomalies) > 0 || len(run.Delta.ResolvedAnomalies) > 0) {
		b.WriteString("\nDeterministic Deltas")
		if run.Delta.PrevCapturedAt != nil && !run.Delta.PrevCapturedAt.IsZero() {
			fmt.Fprintf(&b, " (vs %s)", run.Delta.PrevCapturedAt.UTC().Format("2006-01-02 15:04Z"))
		}
		b.WriteString(":\n")
		if len(run.Delta.Metrics) > 0 {
			dtw := tabwriter.NewWriter(&b, 0, 2, 2, ' ', 0)
			_, _ = fmt.Fprintln(dtw, "  METRIC\tPREV\tCURR\tDELTA\tTREND")
			for _, m := range run.Delta.Metrics {
				trend := "steady"
				if m.Worse {
					trend = "worse"
				} else if m.Improved {
					trend = "improved"
				}
				unit := m.Unit
				_, _ = fmt.Fprintf(dtw, "  %s\t%g%s\t%g%s\t%+g%s\t%s\n",
					m.Label, m.Previous, unit, m.Current, unit, m.Delta, unit, trend)
			}
			_ = dtw.Flush()
		}
		if len(run.Delta.NewAnomalies) > 0 {
			b.WriteString("  New anomalies:\n")
			for _, an := range run.Delta.NewAnomalies {
				fmt.Fprintf(&b, "    - [%s] %s: %s\n", strings.ToUpper(an.Severity), an.Code, an.Summary)
			}
		}
		if len(run.Delta.ResolvedAnomalies) > 0 {
			fmt.Fprintf(&b, "  Resolved anomalies: %s\n", strings.Join(run.Delta.ResolvedAnomalies, ", "))
		}
	}

	return b.String()
}

func collectUniqueFiledItems(run core.PeriodicReviewRun) []core.PeriodicReviewFiledItem {
	seen := map[string]bool{}
	var out []core.PeriodicReviewFiledItem
	add := func(items []core.PeriodicReviewFiledItem) {
		for _, it := range items {
			k := it.Kind + ":" + it.Key
			if seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, it)
		}
	}
	add(run.FiledIssues)
	add(run.FiledRequests)
	if run.Report != nil {
		add(run.Report.FiledItems)
	}
	return out
}

func periodicSeverityRank(sev string) int {
	switch strings.ToLower(strings.TrimSpace(sev)) {
	case "critical":
		return 0
	case "high":
		return 1
	case "medium":
		return 2
	case "low":
		return 3
	default:
		return 4
	}
}

func countCadenceChecks(checks []core.PeriodicReviewCheckConfig, cadence string) (enabled, total int) {
	for _, ch := range checks {
		if ch.Cadence == cadence {
			total++
			if ch.Enabled {
				enabled++
			}
		}
	}
	return enabled, total
}

func formatScheduleWhen(cadence string, sched core.PeriodicReviewCadenceSchedule) string {
	switch cadence {
	case core.PeriodicCadenceWeekly:
		days := []string{"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"}
		day := fmt.Sprintf("day %d", sched.Weekday)
		if sched.Weekday >= 0 && sched.Weekday < len(days) {
			day = days[sched.Weekday]
		}
		return fmt.Sprintf("%s %s", day, sched.At)
	case core.PeriodicCadenceMonthly:
		return fmt.Sprintf("day %d %s", sched.MonthDay, sched.At)
	default:
		return "daily " + sched.At
	}
}

func periodicOnOff(v bool) string {
	if v {
		return "on"
	}
	return "off"
}
