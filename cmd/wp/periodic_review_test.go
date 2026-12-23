package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func newMockPeriodicReviewServer(t *testing.T) (*httptest.Server, *core.PeriodicReviewConfig, *[]string) {
	t.Helper()
	cfg := core.DefaultPeriodicReviewConfig()
	cfg.Enabled = true
	cfg.TimeZone = "UTC"
	var requests []string

	now := time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC)
	nextDaily := now.Add(13 * time.Hour)
	nextWeekly := now.Add(37 * time.Hour)
	lastRun := now.Add(-11 * time.Hour)
	prevSnap := now.Add(-24 * time.Hour)
	covOK := true
	covMiss := false
	covPct100 := 100.0
	covPct75 := 75.0

	makeView := func() core.PeriodicReviewConfigView {
		return core.PeriodicReviewConfigView{
			ProjectKey:  "WP",
			OwnerUserID: 1,
			Config:      cfg,
			NextRuns: map[string]*time.Time{
				core.PeriodicCadenceDaily:   &nextDaily,
				core.PeriodicCadenceWeekly:  &nextWeekly,
				core.PeriodicCadenceMonthly: nil,
			},
			Heartbeat: []core.PeriodicReviewCadenceHeartbeat{
				{Cadence: core.PeriodicCadenceDaily, Enabled: cfg.Daily.Enabled, LastRunAt: &lastRun, LastSuccessAt: &lastRun, LastStatus: "done", Overdue: false},
				{Cadence: core.PeriodicCadenceWeekly, Enabled: cfg.Weekly.Enabled, LastStatus: "", Overdue: true},
				{Cadence: core.PeriodicCadenceMonthly, Enabled: cfg.Monthly.Enabled, LastStatus: "", Overdue: false},
			},
		}
	}

	fullRun := core.PeriodicReviewRun{
		ID:            42,
		ProjectKey:    "WP",
		Cadence:       core.PeriodicCadenceDaily,
		PeriodKey:     "2026-12-13",
		TriggerKind:   core.PeriodicTriggerManual,
		Status:        core.PeriodicStatusDone,
		Model:         "antigravity/gemini-4-neon",
		PageCode:      "WP-RV12",
		StartedAt:     now.Add(-5 * time.Minute),
		FinishedAt:    &now,
		FindingsCount: 2,
		FiledIssues: []core.PeriodicReviewFiledItem{
			{Kind: "task", Key: "WP-2401", Title: "Fix CI queue buildup", Reason: "Sustained queue wait regression", CheckID: "ci_backlog"},
		},
		FiledRequests: []core.PeriodicReviewFiledItem{
			{Kind: "request", Key: "R-19", Title: "Approve runner scaling", Reason: "Needs human quota call", CheckID: "alerts_and_problems"},
		},
		CoverageVerified: &covOK,
		Snapshot: &core.PeriodicReviewSnapshot{
			ProjectKey: "WP",
			CapturedAt: now,
			Anomalies: []core.PeriodicReviewAnomaly{
				{Code: "ci_backlog_high", Category: "operations", Severity: "high", Summary: "CI queue wait p90 is 900s"},
			},
		},
		Delta: &core.PeriodicReviewDelta{
			HasBaseline:          true,
			PrevCapturedAt:       &prevSnap,
			HasSignificantChange: true,
			Metrics: []core.PeriodicReviewMetricDelta{
				{Key: "ci.queued_runs", Label: "CI queued runs", Previous: 2, Current: 9, Delta: 7, Worse: true},
				{Key: "stranded.total", Label: "Stranded work", Previous: 4, Current: 1, Delta: -3, Improved: true},
			},
			NewAnomalies: []core.PeriodicReviewAnomaly{
				{Code: "ci_backlog_high", Category: "operations", Severity: "high", Summary: "CI queue wait p90 is 900s"},
			},
			ResolvedAnomalies: []string{"duplicate_dispatch"},
		},
		Report: &core.PeriodicReviewReport{
			Summary:       "CI queue wait spiked while stranded work improved.",
			OverallStatus: "attention",
			Findings: []core.PeriodicReviewFinding{
				{
					CheckID:           "request_hygiene",
					Title:             "Stale request R-4",
					Severity:          "medium",
					Confidence:        "medium",
					Recurrence:        "recurring",
					Summary:           "Request R-4 has been open for 19 days.",
					Evidence:          "wp request ls shows R-4 created 19d ago",
					RecommendedAction: "Close or convert to a task.",
				},
				{
					CheckID:            "ci_backlog",
					Title:              "CI queue wait p90 reached 900s",
					Severity:           "high",
					Confidence:         "high",
					Recurrence:         "new",
					Summary:            "Runner pool saturated during afternoon merge burst.",
					Evidence:           "ci_runs queued=9, queue_wait_p90=900s",
					RecommendedAction:  "Add runner concurrency.",
					FiledKey:           "WP-2401",
					NeedsHumanDecision: true,
				},
			},
			DeterministicGraduations: []core.PeriodicReviewGraduation{
				{
					Title:       "Alert on runner saturation",
					CheckID:     "ci_backlog",
					Source:      "ci_jobs",
					Description: "Emit a job_problem whenever p90 queue wait exceeds 600s for 3 consecutive ticks.",
				},
			},
			CreativeObservations: []string{"Two nightly builds overlap at 07:00 UTC and contend for the same runner."},
		},
		Verification: &core.PeriodicReviewVerification{
			Summary:      "All 2 daily checks were verified with concrete command evidence.",
			CheckedCount: 2,
			PartialCount: 0,
			MissedCount:  0,
			CoveragePct:  100,
			AllChecked:   true,
			Checks: []core.PeriodicReviewCheckVerification{
				{CheckID: "ci_backlog", Status: "verified", Evidence: "Cited ci_runs metrics and queue_wait_p90."},
				{CheckID: "request_hygiene", Status: "verified", Evidence: "Inspected R-4 age and filed R-19."},
			},
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.RequestURI())
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/v1/projects":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]scopeProject{
				{ID: 1, Key: "WP", Name: "Waypoint", MatchedBy: "key"},
			})

		case r.Method == "GET" && r.URL.Path == "/api/v1/projects/WP/periodic-reviews/snapshot":
			if r.URL.Query().Get("format") == "text" {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = w.Write([]byte("# Health Snapshot: WP (window: " + r.URL.Query().Get("days") + "d)\n- CI queued: 9\n- Anomalies: 1\n"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(core.PeriodicHealthSnapshot{
				Snapshot: core.PeriodicReviewSnapshot{ProjectKey: "WP", WindowDays: 14, CapturedAt: now},
				Markdown: "# Health Snapshot: WP\n",
			})

		case r.Method == "GET" && r.URL.Path == "/api/v1/projects/WP/periodic-reviews/config":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(makeView())

		case r.Method == "PUT" && r.URL.Path == "/api/v1/projects/WP/periodic-reviews/config":
			var incoming core.PeriodicReviewConfig
			if err := json.NewDecoder(r.Body).Decode(&incoming); err != nil {
				http.Error(w, `{"error":"bad json"}`, http.StatusBadRequest)
				return
			}
			norm, err := core.NormalizePeriodicReviewConfig(incoming)
			if err != nil {
				http.Error(w, `{"error":"`+err.Error()+`"}`, http.StatusBadRequest)
				return
			}
			cfg = norm
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(makeView())

		case r.Method == "POST" && r.URL.Path == "/api/v1/projects/WP/periodic-reviews/runs":
			var in struct {
				Cadence string `json:"cadence"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			triggered := fullRun
			triggered.ID = 43
			triggered.Cadence = in.Cadence
			triggered.Status = core.PeriodicStatusRunning
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(triggered)

		case r.Method == "GET" && r.URL.Path == "/api/v1/projects/WP/periodic-reviews/runs":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]core.PeriodicReviewRunSummary{
				{
					ID: 42, ProjectKey: "WP", Cadence: "daily", PeriodKey: "2026-12-13", Status: "done",
					Model: "antigravity/gemini-4-neon", FindingsCount: 2,
					FiledIssues:      []core.PeriodicReviewFiledItem{{Kind: "task", Key: "WP-2401", Title: "Fix CI"}},
					FiledRequests:    []core.PeriodicReviewFiledItem{{Kind: "request", Key: "R-19", Title: "Scale"}},
					CoverageVerified: &covOK, CoveragePct: &covPct100, CoverageChecked: 8, CoverageTotal: 8,
					PageCode: "WP-RV12", StartedAt: now.Add(-5 * time.Minute),
				},
				{
					ID: 41, ProjectKey: "WP", Cadence: "daily", PeriodKey: "2026-12-12", Status: "done",
					Model: "claude/opus", FindingsCount: 1,
					CoverageVerified: &covMiss, CoveragePct: &covPct75, CoverageChecked: 6, CoverageTotal: 8,
					PageCode: "WP-RV11", StartedAt: now.Add(-24 * time.Hour),
				},
				{
					ID: 40, ProjectKey: "WP", Cadence: "daily", PeriodKey: "2026-12-11", Status: "quiet",
					FindingsCount: 0, StartedAt: now.Add(-48 * time.Hour),
				},
			})

		case r.Method == "GET" && r.URL.Path == "/api/v1/periodic-reviews/runs/42":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(fullRun)

		case r.Method == "POST" && r.URL.Path == "/api/v1/periodic-reviews/runs/42/cancel":
			cancelled := fullRun
			cancelled.Status = core.PeriodicStatusCancelled
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(cancelled)

		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &cfg, &requests
}

func runCLIWithMock(t *testing.T, srv *httptest.Server, defaultProject string, args ...string) (string, string, int) {
	t.Helper()
	linkCommands()
	var out, errb bytes.Buffer
	c := &cli{
		out: &out,
		err: &errb,
		cfg: Config{Server: srv.URL, Token: "tok", Project: defaultProject},
	}
	cmd := findCommand(args[0])
	if cmd == nil {
		t.Fatalf("unknown command %q", args[0])
	}
	err := c.dispatch(cmd, args[1:])
	code := 0
	if err != nil {
		code = 1
		_, _ = errb.WriteString(err.Error())
	}
	return out.String(), errb.String(), code
}

func TestReportHealthCLI(t *testing.T) {
	t.Chdir(t.TempDir())
	srv, _, reqs := newMockPeriodicReviewServer(t)

	// Text mode with explicit -p WP --days 14.
	out, errb, code := runCLIWithMock(t, srv, "", "report", "health", "-p", "WP", "--days", "14")
	if code != 0 {
		t.Fatalf("wp report health failed: code=%d err=%s", code, errb)
	}
	if !strings.Contains(out, "Health Snapshot") || !strings.Contains(out, "WP") || !strings.Contains(out, "14d") {
		t.Errorf("unexpected text snapshot output:\n%s", out)
	}

	// Default project from config + --json mode.
	out, errb, code = runCLIWithMock(t, srv, "WP", "report", "health", "--json")
	if code != 0 {
		t.Fatalf("wp report health --json failed: code=%d err=%s", code, errb)
	}
	var snap struct {
		Snapshot struct {
			ProjectKey string `json:"project_key"`
		} `json:"snapshot"`
	}
	if err := json.Unmarshal([]byte(out), &snap); err != nil || snap.Snapshot.ProjectKey != "WP" {
		t.Errorf("expected JSON with snapshot.project_key=WP, err=%v:\n%s", err, out)
	}
	if !strings.Contains(strings.Join(*reqs, "\n"), "GET /api/v1/projects/WP/periodic-reviews/snapshot?days=7") {
		t.Errorf("expected default days=7 JSON request, got %v", *reqs)
	}
}

func TestHealthReviewStatusAndConfigCLI(t *testing.T) {
	t.Chdir(t.TempDir())
	srv, cfg, _ := newMockPeriodicReviewServer(t)

	// Status (also via alias periodic-review).
	out, errb, code := runCLIWithMock(t, srv, "WP", "periodic-review", "status")
	if code != 0 {
		t.Fatalf("status failed: code=%d err=%s", code, errb)
	}
	dailyEn, dailyTot := countCadenceChecks(cfg.Checks, core.PeriodicCadenceDaily)
	weeklyEn, weeklyTot := countCadenceChecks(cfg.Checks, core.PeriodicCadenceWeekly)
	monthlyEn, monthlyTot := countCadenceChecks(cfg.Checks, core.PeriodicCadenceMonthly)
	for _, want := range []string{
		"Periodic health reviews for WP: enabled",
		"antigravity/gemini-4-neon (effort=high)",
		"claude/opus (effort=high)",
		"coverage verify: enabled (claude/haiku)",
		"auto-fix=on",
		"server-wide-file=off",
		"daily", "weekly", "monthly",
		"wake-on-change",
		fmt.Sprintf("%d/%d", dailyEn, dailyTot),
		fmt.Sprintf("%d/%d", weeklyEn, weeklyTot),
		fmt.Sprintf("%d/%d", monthlyEn, monthlyTot),
		"OVERDUE",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("status output missing %q:\n%s", want, out)
		}
	}

	// Config: exercise --triage-on-quiet, --no-auto-fix, --allow-server-wide-auto-file and status mode label.
	out, errb, code = runCLIWithMock(t, srv, "WP", "health-review", "config",
		"--cadence", "daily", "--triage-on-quiet",
		"--no-auto-fix", "--allow-server-wide-auto-file",
	)
	if code != 0 {
		t.Fatalf("new flags config update failed: code=%d err=%s", code, errb)
	}
	if !cfg.Daily.TriageOnQuiet || cfg.AutoFixSafe || !cfg.AllowServerWideAutoFile {
		t.Fatalf("new flags not persisted: daily=%+v auto_fix=%t sw_file=%t", cfg.Daily, cfg.AutoFixSafe, cfg.AllowServerWideAutoFile)
	}
	for _, want := range []string{"wake-on-change+triage", "auto-fix=off", "server-wide-file=on", "incident wake:   on"} {
		if !strings.Contains(out, want) {
			t.Errorf("updated status output missing %q:\n%s", want, out)
		}
	}

	// Config: exercise --no-incident-trigger and --incident-cooldown.
	out, errb, code = runCLIWithMock(t, srv, "WP", "health-review", "config",
		"--no-incident-trigger", "--incident-cooldown", "60",
	)
	if code != 0 {
		t.Fatalf("incident config update failed: code=%d err=%s", code, errb)
	}
	if cfg.IncidentTrigger.Enabled || cfg.IncidentTrigger.CooldownMinutes != 60 {
		t.Fatalf("incident trigger flags not persisted: %+v", cfg.IncidentTrigger)
	}
	if !strings.Contains(out, "incident wake:   off (cooldown=60m") {
		t.Errorf("expected updated incident wake line:\n%s", out)
	}

	// Config: flip them back via --no-triage-on-quiet, --auto-fix, --no-server-wide-auto-file.
	_, errb, code = runCLIWithMock(t, srv, "WP", "health-review", "config",
		"--cadence", "daily", "--no-triage-on-quiet",
		"--auto-fix", "--no-server-wide-auto-file",
	)
	if code != 0 {
		t.Fatalf("reverse flags config update failed: code=%d err=%s", code, errb)
	}
	if cfg.Daily.TriageOnQuiet || !cfg.AutoFixSafe || cfg.AllowServerWideAutoFile {
		t.Fatalf("reverse flags not persisted: daily=%+v auto_fix=%t sw_file=%t", cfg.Daily, cfg.AutoFixSafe, cfg.AllowServerWideAutoFile)
	}

	// Mutual-exclusion and missing --cadence usage errors for new flags.
	for _, badArgs := range [][]string{
		{"health-review", "config", "--cadence", "daily", "--triage-on-quiet", "--no-triage-on-quiet"},
		{"health-review", "config", "--auto-fix", "--no-auto-fix"},
		{"health-review", "config", "--allow-server-wide-auto-file", "--no-server-wide-auto-file"},
		{"health-review", "config", "--triage-on-quiet"},
	} {
		_, _, badCode := runCLIWithMock(t, srv, "WP", badArgs...)
		if badCode == 0 {
			t.Errorf("expected usage error for %v, got code 0", badArgs)
		}
	}

	// Config: update cadence schedule, model, effort, flags, timezone.
	out, errb, code = runCLIWithMock(t, srv, "WP", "health-review", "config",
		"--disable",
		"--cadence", "daily", "--off", "--at", "06:30", "--wake-on-change", "--extra-prompt", "Focus on CI flakes",
		"--model", "claude/opus", "--effort", "medium",
		"--no-verify-coverage", "--no-auto-tasks", "--no-auto-requests", "--allow-server-wide-auto-file",
		"--timezone", "America/Chicago",
	)
	if code != 0 {
		t.Fatalf("config update failed: code=%d err=%s", code, errb)
	}
	if cfg.Enabled {
		t.Errorf("expected Enabled=false")
	}
	if cfg.Daily.Enabled || cfg.Daily.At != "06:30" || !cfg.Daily.WakeOnlyOnChange || cfg.Daily.ExtraPrompt != "Focus on CI flakes" {
		t.Errorf("daily schedule mismatch: %+v", cfg.Daily)
	}
	if cfg.Model.CLI != "claude" || cfg.Model.Model != "opus" || cfg.Model.Effort != "medium" {
		t.Errorf("model mismatch: %+v", cfg.Model)
	}
	if cfg.VerifyCoverage || cfg.AutoFileTasks || cfg.AutoFileRequests || !cfg.AllowServerWideAutoFile || cfg.TimeZone != "America/Chicago" {
		t.Errorf("global flags mismatch: %+v", cfg)
	}
	if _, errb, code := runCLIWithMock(t, srv, "WP", "health-review", "config", "--no-server-wide-auto-file"); code != 0 || cfg.AllowServerWideAutoFile {
		t.Errorf("--no-server-wide-auto-file: code=%d err=%s on=%v", code, errb, cfg.AllowServerWideAutoFile)
	}
	if !strings.Contains(out, "disabled (timezone: America/Chicago)") {
		t.Errorf("unexpected updated status output:\n%s", out)
	}

	// Config: toggle existing check off & edit prompt/cadence.
	_, errb, code = runCLIWithMock(t, srv, "WP", "health-review", "config",
		"--check", "ci_backlog", "--off", "--check-cadence", "weekly", "--check-prompt", "Inspect slow CI jobs",
	)
	if code != 0 {
		t.Fatalf("config --check failed: code=%d err=%s", code, errb)
	}
	foundCI := false
	for _, ch := range cfg.Checks {
		if ch.ID == "ci_backlog" {
			foundCI = true
			if ch.Enabled || ch.Cadence != "weekly" || ch.Prompt != "Inspect slow CI jobs" {
				t.Errorf("ci_backlog check mismatch: %+v", ch)
			}
		}
	}
	if !foundCI {
		t.Fatalf("ci_backlog check missing after edit")
	}

	// Config: add custom check combined with schedule flags applies BOTH the
	// check and the schedule flags; --on is the new check's, so it leaves the
	// monthly schedule off (c10279, c10060).
	if _, errb, code := runCLIWithMock(t, srv, "WP", "health-review", "config", "--cadence", "monthly", "--off"); code != 0 || cfg.Monthly.Enabled {
		t.Fatalf("config --cadence monthly --off: code=%d err=%s monthly=%+v", code, errb, cfg.Monthly)
	}
	_, errb, code = runCLIWithMock(t, srv, "WP", "health-review", "config",
		"--add-check", "dep_drift", "--title", "Dependency drift", "--cadence", "monthly", "--check-prompt", "Audit outdated Go deps",
		"--on", "--at", "08:30", "--month-day", "15", "--wake-on-change", "--extra-prompt", "Check Go security advisories",
	)
	if code != 0 {
		t.Fatalf("config --add-check + schedule flags failed: code=%d err=%s", code, errb)
	}
	hasCustom := false
	for _, ch := range cfg.Checks {
		if ch.ID == "dep_drift" && !ch.Builtin && ch.Cadence == "monthly" && ch.Enabled {
			hasCustom = true
		}
	}
	if !hasCustom {
		t.Fatalf("custom check dep_drift not persisted: %+v", cfg.Checks)
	}
	if cfg.Monthly.At != "08:30" || cfg.Monthly.MonthDay != 15 || !cfg.Monthly.WakeOnlyOnChange || cfg.Monthly.ExtraPrompt != "Check Go security advisories" {
		t.Fatalf("schedule flags alongside --add-check were not applied: %+v", cfg.Monthly)
	}
	if cfg.Monthly.Enabled {
		t.Fatalf("--on with --add-check turned the monthly schedule on: %+v", cfg.Monthly)
	}
	if _, errb, code := runCLIWithMock(t, srv, "WP", "health-review", "config", "--cadence", "monthly", "--on"); code != 0 || !cfg.Monthly.Enabled {
		t.Fatalf("config --cadence monthly --on: code=%d err=%s monthly=%+v", code, errb, cfg.Monthly)
	}

	// --add-check --off disables only the new check, whichever cadence flags
	// accompany it; the cadence schedule is left as it was, as with --on.
	for _, tc := range []struct {
		id   string
		args []string
	}{
		{"off_cadence", []string{"--cadence", "monthly"}},
		{"off_check_cadence", []string{"--check-cadence", "monthly"}},
		{"off_both", []string{"--cadence", "monthly", "--check-cadence", "weekly"}},
		{"off_both_sched", []string{"--cadence", "monthly", "--check-cadence", "weekly", "--at", "09:15"}},
	} {
		args := append([]string{"health-review", "config", "--add-check", tc.id, "--title", "T", "--check-prompt", "P", "--off"}, tc.args...)
		if _, errb, code := runCLIWithMock(t, srv, "WP", args...); code != 0 {
			t.Fatalf("%s: config --add-check --off failed: code=%d err=%s", tc.id, code, errb)
		}
		idx := slices.IndexFunc(cfg.Checks, func(ch core.PeriodicReviewCheckConfig) bool { return ch.ID == tc.id })
		if idx < 0 {
			t.Fatalf("%s: check not added: %+v", tc.id, cfg.Checks)
		}
		if cfg.Checks[idx].Enabled {
			t.Errorf("%s: --off with --add-check left the new check enabled", tc.id)
		}
		if !cfg.Monthly.Enabled {
			t.Errorf("%s: --off with --add-check disabled the monthly schedule", tc.id)
		}
	}
	if cfg.Monthly.At != "09:15" {
		t.Errorf("schedule flag alongside --add-check --off not applied: %+v", cfg.Monthly)
	}

	// --check takes --on/--off the same way: they are the check's, and the
	// --cadence schedule beside them is left as it was (4670.2).
	ciBacklog := func() core.PeriodicReviewCheckConfig {
		idx := slices.IndexFunc(cfg.Checks, func(ch core.PeriodicReviewCheckConfig) bool { return ch.ID == "ci_backlog" })
		if idx < 0 {
			t.Fatalf("ci_backlog check missing: %+v", cfg.Checks)
		}
		return cfg.Checks[idx]
	}
	for _, flag := range []string{"--on", "--off"} {
		if _, errb, code := runCLIWithMock(t, srv, "WP", "health-review", "config", "--check", "ci_backlog", "--cadence", "monthly", flag); code != 0 {
			t.Fatalf("config --check ci_backlog --cadence monthly %s: code=%d err=%s", flag, code, errb)
		}
		if got := ciBacklog().Enabled; got != (flag == "--on") {
			t.Errorf("--check ci_backlog %s left the check enabled=%v", flag, got)
		}
		if !cfg.Monthly.Enabled {
			t.Errorf("--check ci_backlog --cadence monthly %s turned the monthly schedule off", flag)
		}
	}
	if _, errb, code := runCLIWithMock(t, srv, "WP", "health-review", "config", "--check", "ci_backlog", "--cadence", "hourly", "--on"); code == 0 || !strings.Contains(errb, "--cadence must be") {
		t.Errorf("config --check with a bad --cadence: code=%d err=%s", code, errb)
	}

	// Refusing to remove a built-in check.
	if _, errb, code := runCLIWithMock(t, srv, "WP", "health-review", "config", "--remove-check", "ci_backlog"); code == 0 || !strings.Contains(errb, "built-in") {
		t.Errorf("expected error removing built-in check, got code=%d err=%s", code, errb)
	}

	// Removing custom check succeeds.
	_, errb, code = runCLIWithMock(t, srv, "WP", "health-review", "config", "--remove-check", "dep_drift")
	if code != 0 {
		t.Fatalf("config --remove-check failed: code=%d err=%s", code, errb)
	}
	for _, ch := range cfg.Checks {
		if ch.ID == "dep_drift" {
			t.Fatalf("dep_drift should have been removed")
		}
	}
}

func TestHealthReviewRunLsShowCancelCLI(t *testing.T) {
	t.Chdir(t.TempDir())
	srv, _, reqs := newMockPeriodicReviewServer(t)

	// Trigger manual run.
	out, errb, code := runCLIWithMock(t, srv, "WP", "health-review", "run", "--cadence", "weekly")
	if code != 0 {
		t.Fatalf("run failed: code=%d err=%s", code, errb)
	}
	for _, want := range []string{"#43", "WP", "weekly", "running", "antigravity/gemini-4-neon", "anomalies: 1"} {
		if !strings.Contains(out, want) {
			t.Errorf("run output missing %q:\n%s", want, out)
		}
	}

	// List runs.
	out, errb, code = runCLIWithMock(t, srv, "WP", "health-review", "ls", "--cadence", "daily", "-n", "10")
	if code != 0 {
		t.Fatalf("ls failed: code=%d err=%s", code, errb)
	}
	for _, want := range []string{"#42", "#41", "#40", "2026-12-13", "8/8", "6/8", "WP-RV12", "2 (1t,1r)", "quiet"} {
		if !strings.Contains(out, want) {
			t.Errorf("ls output missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(strings.Join(*reqs, "\n"), "GET /api/v1/projects/WP/periodic-reviews/runs?cadence=daily&limit=10") {
		t.Errorf("expected filtered runs request, got %v", *reqs)
	}

	// Show run detail (accepts #42).
	out, errb, code = runCLIWithMock(t, srv, "WP", "health-review", "show", "#42")
	if code != 0 {
		t.Fatalf("show failed: code=%d err=%s", code, errb)
	}
	for _, want := range []string{
		"Periodic Health Review #42",
		"WP-RV12",
		"CI queue wait spiked while stranded work improved.",
		"HIGH | conf=high | new | filed=WP-2401 | needs-human",
		"MEDIUM | conf=medium | recurring",
		"[task] WP-2401",
		"[request] R-19",
		"Alert on runner saturation",
		"Coverage Verification (2/2 verified, 0 partial, 0 missed — 100%)",
		"Deterministic Deltas",
		"CI queued runs",
		"Resolved anomalies: duplicate_dispatch",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("show output missing %q:\n%s", want, out)
		}
	}
	// Verify high-severity finding is ranked before medium-severity finding.
	highIdx := strings.Index(out, "CI queue wait p90 reached 900s")
	medIdx := strings.Index(out, "Stale request R-4")
	if highIdx < 0 || medIdx < 0 || highIdx > medIdx {
		t.Errorf("expected HIGH finding ranked before MEDIUM finding (highIdx=%d, medIdx=%d)", highIdx, medIdx)
	}

	// Verify critical severity ranks before high, medium, low, and unknown.
	if periodicSeverityRank("critical") >= periodicSeverityRank("high") ||
		periodicSeverityRank("high") >= periodicSeverityRank("medium") ||
		periodicSeverityRank("medium") >= periodicSeverityRank("low") ||
		periodicSeverityRank("low") >= periodicSeverityRank("other") {
		t.Fatalf("unexpected severity rank ordering: critical=%d high=%d medium=%d low=%d other=%d",
			periodicSeverityRank("critical"), periodicSeverityRank("high"),
			periodicSeverityRank("medium"), periodicSeverityRank("low"), periodicSeverityRank("other"))
	}

	// Cancel run.
	out, errb, code = runCLIWithMock(t, srv, "WP", "health-review", "cancel", "42")
	if code != 0 {
		t.Fatalf("cancel failed: code=%d err=%s", code, errb)
	}
	if !strings.Contains(out, "Run #42 (WP daily): cancelled") {
		t.Errorf("unexpected cancel output:\n%s", out)
	}
}
